import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart' show PlatformException;

import 'auth_keys.dart';
import 'backend.dart';
import 'config.dart';
import 'method_channel_backend.dart';
import 'status.dart';

/// Singleton facade over the embedded Tailscale node.
///
/// Call [configure] once at startup with a config provider that reads your
/// app's settings, then use [ensure]/[start]/[stop]. The current proxy port
/// is cached here and read per-request by the routing layer (see
/// `tailscale_embed_io.dart`), so clients created before the node started —
/// or across an iOS socket rebind — always use the live port.
class TailscaleEmbed {
  TailscaleEmbed._();
  static final TailscaleEmbed instance = TailscaleEmbed._();

  TailscaleBackend _backend = const MethodChannelTailscaleBackend();
  TailscaleConfigProvider _config = () =>
      const TailscaleConfig(enabled: false, authKey: '');

  final ValueNotifier<int?> _proxyPort = ValueNotifier<int?>(null);
  bool _webViewProxy = false;
  void Function(String identity)? _onKeyConsumed;

  /// The last identity switch that failed and was rolled back, while the
  /// provider may still be asking for it. See [ensure].
  _FailedSwitch? _failedSwitch;

  /// Clock for the failed-switch cooldown; replaceable in tests.
  @visibleForTesting
  DateTime Function() now = DateTime.now;

  /// Serializes start/ensure/stop/deleteIdentity so an identity switch is
  /// atomic from callers' point of view: an `ensure()` arriving while a
  /// switch is in flight (e.g. TailscaleGuard on app resume) waits for it,
  /// then health-checks whichever identity won.
  ///
  /// Null when idle — an op arriving then runs immediately in the caller's
  /// zone, and the chain resets to null once it drains. Holding a permanent
  /// completed future here would pin every op to the zone that first
  /// touched the singleton (Dart runs a future's listeners on the future's
  /// own zone): under `testWidgets` FakeAsync that strands the whole chain
  /// outside the fake zone whenever `configure` ran in `setUp`, and `pump`
  /// can never complete a `start()`.
  Future<void>? _serial;
  int _serialDepth = 0;
  Future<T> _serialized<T>(Future<T> Function() op) {
    _serialDepth++;
    final prev = _serial;
    final run = prev == null ? Future<T>.sync(op) : prev.then((_) => op());
    _serial = run.then((_) {}, onError: (_) {}).whenComplete(() {
      if (--_serialDepth == 0) _serial = null;
    });
    return run;
  }

  /// The local proxy port, or null when the node is not running.
  int? get proxyPort => _proxyPort.value;

  /// The local proxy port as a listenable, firing whenever it changes: on
  /// start, on an iOS socket rebind (the port can move), and back to null on
  /// stop. `findProxy`/[tailscaleFindProxy] read [proxyPort] live per-request
  /// so `dart:io` clients never need this — but anything that *bakes the port
  /// in* at construction (a native `URLSession`/OkHttp proxy config, a loaded
  /// libmpv `http-proxy`, an `ExoPlayer`/`AVPlayer` data source) is otherwise
  /// blind to a rebind. Subscribe here to reconfigure those long-lived sinks:
  ///
  /// ```dart
  /// TailscaleEmbed.instance.proxyPortListenable.addListener(() {
  ///   final port = TailscaleEmbed.instance.proxyPort;
  ///   if (port != null) player.setProperty('http-proxy', 'http://127.0.0.1:$port');
  /// });
  /// ```
  ValueListenable<int?> get proxyPortListenable => _proxyPort;

  TailscaleBackend get backend => _backend;
  TailscaleConfig get config => _config();

  bool get isSupported => _backend.isSupported;
  bool get isEnabled => isSupported && config.enabled;

  /// [webViewProxy]: also point the platform's system webview (WKWebView)
  /// at the local proxy whenever the node (re)starts or rebinds, so webview
  /// traffic reaches the tailnet too. Requires iOS 17+.
  ///
  /// [onKeyConsumed]: fired after a start succeeded while an auth key was
  /// configured — the key has served its purpose (the node identity now
  /// persists on disk) and can be deleted from your settings store, so a
  /// plaintext `tskey-auth-…` doesn't linger where it could leak. The
  /// argument is the identity the key enrolled — taken from the config that
  /// start actually used, so it stays correct even if the provider switched
  /// identities while the start was in flight.
  void configure({
    required TailscaleConfigProvider config,
    TailscaleBackend? backend,
    bool webViewProxy = false,
    void Function(String identity)? onKeyConsumed,
  }) {
    _config = config;
    _webViewProxy = webViewProxy;
    _onKeyConsumed = onKeyConsumed;
    if (backend != null) _backend = backend;
  }

  /// Start the node with the configured auth key. Blocks until the node is
  /// authenticated (tsnet `Up()`), so auth failures surface here.
  ///
  /// A start on a new identity that fails rolls back to the previously
  /// running identity's node (tunnel-up beats consistency); the error's
  /// `details` map carries `rolledBack` and `activeIdentity` saying which
  /// identity is actually running.
  Future<int> start() => _serialized(_start);

  Future<int> _start() async {
    final cfg = config;
    final int port;
    try {
      port = await _backend.start(cfg);
    } on PlatformException catch (e) {
      // A failed start that rolled back to the previously-running identity
      // rebinds the proxy on a NEW port (native binds 127.0.0.1:0). The
      // pre-switch port we're still advertising is now dead, so adopt the
      // rollback port before rethrowing — otherwise every findProxy consumer
      // gets connection-refused until the next ensure() re-syncs.
      final details = e.details;
      _failedSwitch = null;
      if (details is Map && details['rolledBack'] == false) {
        // The old node was torn down and nothing replaced it, so the port we
        // are advertising is dead. (Errors without these details, such as an
        // invalid identity name, are raised before teardown: the node still
        // runs and its port stays valid.)
        await _dropPort();
      }
      if (details is Map && details['rolledBack'] == true) {
        _failedSwitch = _FailedSwitch(cfg, e, now());
        final p = details['proxyPort'];
        if (p is int) {
          _proxyPort.value = p;
          if (_webViewProxy) {
            // Best-effort: don't let a webview re-point failure mask the
            // original start error we're about to rethrow.
            try {
              await _backend.installWebViewProxy(p);
            } catch (_) {}
          }
        }
      }
      rethrow;
    }
    _failedSwitch = null;
    await _adoptPort(port);
    // The node is up, so its persisted identity exists — the auth key (if
    // one was set) has been consumed or is no longer needed. Ephemeral
    // nodes keep needing the key on every start.
    if (cfg.authKey.isNotEmpty && !cfg.ephemeral) {
      _onKeyConsumed?.call(cfg.identity);
    }
    return port;
  }

  /// Apply the provider's current config: stop whatever node is running and
  /// start one from the config. This is the one call an "Apply" button needs
  /// — it covers both a settings change on the same identity (which
  /// [ensure] would ignore, since the node is already healthy) and an
  /// identity switch. The native start already stops the running node before
  /// bringing up the new one, and rolls back to it if the new config fails
  /// (see [start]), so this is [start] under a name that reads correctly at
  /// apply-settings call sites.
  Future<int> restart() => _serialized(_start);

  /// Ensure the node is up and its local listener is healthy, starting or
  /// rebinding as needed (iOS reclaims sockets during suspension). When the
  /// config provider now names a different identity than the running node,
  /// this switches: the running node stops and the new identity's node
  /// starts (fresh enroll if it has no state yet).
  ///
  /// If that switch already failed and rolled back, repeating it would tear
  /// down the restored, working node on every app resume just to fail again.
  /// So while the config is unchanged, ensure() keeps the restored node healthy
  /// and rethrows the original error. It tries the switch again when the config
  /// changes, or after [switchRetryCooldown] if the failure could be temporary
  /// (a timeout, not a rejected key). [start]/[restart] always try immediately.
  ///
  /// Throws `NEEDS_LOGIN` when the running node's sign-in has expired and the
  /// config has no auth key to renew it with.
  Future<int> ensure() => _serialized(() async {
        final cfg = config;
        final active = await _backend.activeIdentity();
        if (active != null && active != cfg.identity) {
          final failed = _failedSwitch;
          if (failed != null && failed.blocks(cfg, now())) {
            final port = await _backend.ensure();
            if (port != null) {
              await _adoptPort(port);
              throw failed.errorWith(port, active);
            }
          }
          // Identity switch — the backend's start stops the running node
          // before bringing up the new identity's state.
          return _start();
        }
        // The provider no longer asks for the failed identity; asking for it
        // again later is a new request.
        if (active != null) _failedSwitch = null;
        final port = await _backend.ensure();
        if (port != null) {
          await _adoptPort(port);
          if (await _runningNodeNeedsLogin()) {
            if (cfg.authKey.isNotEmpty) return _start();
            throw PlatformException(
              code: TailscaleErrorCodes.needsLogin,
              message: 'This device must sign in to Tailscale again '
                  '(its node key expired).',
            );
          }
          return port;
        }
        return _start();
      });

  /// How long [ensure] waits before retrying an identity switch that failed
  /// for a possibly temporary reason and was rolled back.
  static const switchRetryCooldown = Duration(minutes: 2);

  Future<bool> _runningNodeNeedsLogin() async {
    try {
      return (await _backend.status())?.needsLogin ?? false;
    } catch (_) {
      return false; // status is momentarily unavailable; not a verdict
    }
  }

  /// Stop advertising a proxy that no longer exists, to Dart clients and to
  /// webviews alike.
  Future<void> _dropPort() async {
    _proxyPort.value = null;
    if (_webViewProxy) {
      try {
        await _backend.clearWebViewProxy();
      } catch (e) {
        debugPrint('tailscale_embed: WebView proxy clear failed: $e');
      }
    }
  }

  Future<void> _adoptPort(int port) async {
    _proxyPort.value = port;
    if (_webViewProxy) {
      // The node and proxy are up and the port is published; a webview-proxy
      // install failure (notably iOS < 17, which returns UNSUPPORTED) must not
      // fail the whole start — that would strand onKeyConsumed and leave a
      // healthy tunnel looking dead. Consumers that require webview routing can
      // call installWebViewProxy directly and handle the error.
      try {
        await _backend.installWebViewProxy(port);
      } catch (e) {
        debugPrint('tailscale_embed: WebView proxy install failed (port $port): $e');
      }
    }
  }

  Future<void> stop() => _serialized(() async {
        try {
          await _backend.stop();
        } finally {
          // Even if native stop reported an error, the node is not left
          // running — stop advertising a port that no longer accepts.
          _failedSwitch = null;
          await _dropPort();
        }
      });

  Future<bool> isRunning() => _backend.isRunning();

  /// A snapshot of the node's state (IPs, DNS name, backend state, peers)
  /// for settings pages and connection indicators. Null when the backend
  /// doesn't support status.
  Future<TailscaleStatus?> status() => _backend.status();

  /// The identity name of the currently running node, or null when stopped.
  Future<String?> activeIdentity() => _backend.activeIdentity();

  /// Identity names with on-disk node state, for cleanup UIs.
  Future<List<String>> listIdentities() => _backend.listIdentities();

  /// Whether [identity] has enrolled — its node identity persists on disk,
  /// so it can start without an auth key. Lets an app with a baked-in
  /// default key decide "still need the key?" without inventing a
  /// key-was-consumed sentinel of its own.
  Future<bool> isEnrolled(String identity) => _backend.isEnrolled(identity);

  /// Delete the on-disk node state for [identity] (e.g. when the profile it
  /// belonged to is deleted, so orphaned identities don't accumulate).
  /// Throws with code `IDENTITY_ACTIVE` if it is currently running.
  Future<void> deleteIdentity(String identity) =>
      _serialized(() => _backend.deleteIdentity(identity));
}

class _FailedSwitch {
  _FailedSwitch(this.config, this.error, this.at);

  final TailscaleConfig config;
  final PlatformException error;
  final DateTime at;

  /// Failures that the same config will always reproduce.
  static const _permanent = {
    TailscaleErrorCodes.authKeyInvalid,
    TailscaleErrorCodes.authKeyWrongType,
    TailscaleErrorCodes.needsLogin,
  };

  bool blocks(TailscaleConfig c, DateTime now) =>
      c.identity == config.identity &&
      c.authKey == config.authKey &&
      c.hostname == config.hostname &&
      c.ephemeral == config.ephemeral &&
      c.upTimeout == config.upTimeout &&
      c.acceptRoutes == config.acceptRoutes &&
      (_permanent.contains(error.code) ||
          now.difference(at) < TailscaleEmbed.switchRetryCooldown);

  /// The original error, with details describing the node running now.
  PlatformException errorWith(int port, String active) => PlatformException(
        code: error.code,
        message: error.message,
        details: {
          'rolledBack': true,
          'activeIdentity': active,
          'proxyPort': port,
        },
      );
}
