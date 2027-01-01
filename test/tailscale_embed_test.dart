import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tailscale_embed/tailscale_embed.dart';
import 'package:tailscale_embed/tailscale_embed_io.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  final embed = TailscaleEmbed.instance;
  late FakeTailscaleBackend backend;
  late TailscaleConfig config;

  setUp(() {
    backend = FakeTailscaleBackend();
    config = const TailscaleConfig(enabled: true, authKey: 'tskey-auth-x');
    embed.configure(config: () => config, backend: backend);
  });

  tearDown(() => embed.stop());

  test('start returns the proxy port and records the config used', () async {
    final port = await embed.start();
    expect(port, backend.port);
    expect(embed.proxyPort, backend.port);
    expect(backend.startedConfigs.single.authKey, 'tskey-auth-x');
    expect(await embed.isRunning(), isTrue);
  });

  test('proxyPortListenable fires on start and clears on stop', () async {
    final events = <int?>[];
    void listener() => events.add(embed.proxyPort);
    embed.proxyPortListenable.addListener(listener);
    addTearDown(() => embed.proxyPortListenable.removeListener(listener));

    await embed.start();
    await embed.stop();

    expect(events, [backend.port, null]);
  });

  test('onKeyConsumed fires with the identity for persistent nodes',
      () async {
    String? consumed;
    embed.configure(
      config: () => config,
      backend: backend,
      onKeyConsumed: (identity) => consumed = identity,
    );
    config = const TailscaleConfig(
        enabled: true, authKey: 'tskey-auth-x', identity: 'work');
    await embed.start();
    expect(consumed, 'work');
  });

  test('onKeyConsumed does not fire for ephemeral nodes or empty keys',
      () async {
    String? consumed;
    embed.configure(
      config: () => config,
      backend: backend,
      onKeyConsumed: (identity) => consumed = identity,
    );
    config = const TailscaleConfig(
        enabled: true, authKey: 'tskey-auth-x', ephemeral: true);
    await embed.start();
    expect(consumed, isNull);

    config = const TailscaleConfig(enabled: true, authKey: '');
    await embed.start();
    expect(consumed, isNull);
  });

  test('ensure starts when stopped and switches on identity change',
      () async {
    await embed.ensure();
    expect(backend.runningIdentity, 'default');

    // Same identity, already running: ensure health-checks, no new start.
    await embed.ensure();
    expect(backend.startedConfigs, hasLength(1));

    // Provider now names a different identity: ensure switches the node.
    config = const TailscaleConfig(
        enabled: true, authKey: 'tskey-auth-x', identity: 'work');
    await embed.ensure();
    expect(backend.runningIdentity, 'work');
    expect(backend.startedConfigs, hasLength(2));
  });

  test('restart applies a config change on the same identity', () async {
    await embed.start();
    config = const TailscaleConfig(
        enabled: true, authKey: '', hostname: 'renamed');
    await embed.restart();
    expect(backend.startedConfigs.last.hostname, 'renamed');
    expect(backend.runningIdentity, 'default');
  });

  test('isEnrolled reflects persisted identities', () async {
    expect(await embed.isEnrolled('default'), isFalse);
    await embed.start();
    expect(await embed.isEnrolled('default'), isTrue);
    expect(await embed.isEnrolled('work'), isFalse);
  });

  test('deleteIdentity refuses the active identity', () async {
    await embed.start();
    expect(
      () => embed.deleteIdentity('default'),
      throwsA(isA<PlatformException>().having(
          (e) => e.code, 'code', TailscaleErrorCodes.identityActive)),
    );
    await embed.stop();
    await embed.deleteIdentity('default');
    expect(await embed.isEnrolled('default'), isFalse);
  });

  test('start failure surfaces and leaves the backend stopped', () async {
    backend.startError = PlatformException(
        code: TailscaleErrorCodes.authKeyInvalid, message: 'invalid key');
    expect(
      () => embed.start(),
      throwsA(isA<PlatformException>().having(
          (e) => e.code, 'code', TailscaleErrorCodes.authKeyInvalid)),
    );
  });

  test('failed start that rolled back adopts the rollback port', () async {
    // Simulate the native rollback: the new identity failed, the previous one
    // came back up on a fresh port carried in details. The old advertised port
    // is dead; Dart must re-point at the rollback port before the error
    // propagates.
    await embed.start();
    expect(embed.proxyPort, backend.port);

    const rollbackPort = 55555;
    backend.startError = PlatformException(
      code: TailscaleErrorCodes.authKeyInvalid,
      message: 'bad key',
      details: {
        'rolledBack': true,
        'activeIdentity': 'default',
        'proxyPort': rollbackPort,
      },
    );
    await expectLater(
      () => embed.start(),
      throwsA(isA<PlatformException>()),
    );
    expect(embed.proxyPort, rollbackPort,
        reason: 'should advertise the rolled-back node’s new port');
  });

  test('start succeeds even when the WebView proxy install fails', () async {
    final wvBackend = _WebViewFailBackend();
    String? consumed;
    embed.configure(
      config: () => config,
      backend: wvBackend,
      webViewProxy: true,
      onKeyConsumed: (identity) => consumed = identity,
    );

    // A webview-proxy failure (e.g. iOS < 17 UNSUPPORTED) must not fail the
    // whole start: the node is up, the port is published, the key is consumed.
    final port = await embed.start();
    expect(port, wvBackend.port);
    expect(embed.proxyPort, wvBackend.port);
    expect(consumed, 'default');
    expect(await embed.isRunning(), isTrue);
  });

  group('failed identity switch', () {
    late _RollbackBackend rb;
    const good = TailscaleConfig(enabled: true, authKey: '', identity: 'good');
    const bad = TailscaleConfig(enabled: true, authKey: 'k1', identity: 'bad');

    setUp(() async {
      rb = _RollbackBackend();
      embed.configure(config: () => config, backend: rb);
      config = good;
      await embed.start();
      config = bad;
    });
    tearDown(() => embed.now = DateTime.now);

    Future<Object?> ensureError() async {
      try {
        await embed.ensure();
        return null;
      } catch (e) {
        return e;
      }
    }

    test('later ensures keep the restored node instead of tearing it down',
        () async {
      await ensureError();
      expect(rb.switchAttempts, 1);
      for (var i = 0; i < 3; i++) {
        final e = await ensureError();
        expect(e, isA<PlatformException>());
        expect((e as PlatformException).code, TailscaleErrorCodes.authKeyInvalid);
        expect((e.details as Map)['activeIdentity'], 'good');
      }
      expect(rb.switchAttempts, 1);
      expect(embed.proxyPort, isNotNull);
    });

    test('a new auth key retries the switch', () async {
      await ensureError();
      config =
          const TailscaleConfig(enabled: true, authKey: 'k2', identity: 'bad');
      await ensureError();
      expect(rb.switchAttempts, 2);
    });

    test('going back and asking again retries the switch', () async {
      await ensureError();
      config = good;
      expect(await ensureError(), isNull);
      config = bad;
      await ensureError();
      expect(rb.switchAttempts, 2);
    });

    test('an explicit start always retries', () async {
      await ensureError();
      await expectLater(embed.start(), throwsA(isA<PlatformException>()));
      expect(rb.switchAttempts, 2);
    });

    test('a timeout retries after the cooldown, a rejected key does not',
        () async {
      var clock = DateTime(2027);
      embed.now = () => clock;

      await ensureError(); // rejected key
      clock = clock.add(const Duration(hours: 1));
      await ensureError();
      expect(rb.switchAttempts, 1);

      rb.code = TailscaleErrorCodes.authTimeout;
      await expectLater(embed.start(), throwsA(isA<PlatformException>()));
      expect(rb.switchAttempts, 2);
      clock = clock.add(const Duration(minutes: 1));
      await ensureError();
      expect(rb.switchAttempts, 2);
      clock = clock.add(const Duration(minutes: 2));
      await ensureError();
      expect(rb.switchAttempts, 3);
    });

    test('when the rollback fails too, the dead port is dropped', () async {
      rb.rollbackWorks = false;
      embed.configure(config: () => config, backend: rb, webViewProxy: true);
      await expectLater(embed.start(), throwsA(isA<PlatformException>()));
      expect(embed.proxyPort, isNull);
      expect(rb.webViewProxyClears, 1);
      expect(tailscaleFindProxy(Uri.parse('http://a.ts.net/')), 'DIRECT');
    });

    test('an error raised before teardown keeps the live port', () async {
      rb.failBeforeTeardown = true;
      final before = embed.proxyPort;
      await expectLater(embed.start(), throwsA(isA<PlatformException>()));
      expect(embed.proxyPort, before);
    });
  });

  test('stop points webviews away from the dead proxy', () async {
    embed.configure(config: () => config, backend: backend, webViewProxy: true);
    await embed.start();
    await embed.stop();
    expect(backend.webViewProxyClears, 1);
  });

  group('expired sign-in on a running node', () {
    setUp(() async {
      await embed.start();
      backend.statusOverride =
          const TailscaleStatus(running: true, backendState: 'NeedsLogin');
    });

    test('ensure reports NEEDS_LOGIN when there is no key', () async {
      config = const TailscaleConfig(enabled: true, authKey: '');
      await expectLater(
          embed.ensure(),
          throwsA(isA<PlatformException>().having(
              (e) => e.code, 'code', TailscaleErrorCodes.needsLogin)));
      expect(backend.startedConfigs, hasLength(1));
    });

    test('ensure re-enrolls when a key is available', () async {
      config = const TailscaleConfig(enabled: true, authKey: 'fresh');
      await embed.ensure();
      expect(backend.startedConfigs.last.authKey, 'fresh');
      expect(backend.startedConfigs, hasLength(2));
    });
  });

  group('proxy routing (findProxy)', () {
    test('routes tailnet hosts and short names via the proxy when running',
        () async {
      await embed.start();
      final proxy = 'PROXY 127.0.0.1:${backend.port}';
      expect(tailscaleFindProxy(Uri.parse('http://host.tail1234.ts.net/')),
          proxy);
      expect(tailscaleFindProxy(Uri.parse('http://100.108.88.87/')), proxy);
      // Bare MagicDNS short name — only the embedded node can resolve it.
      expect(tailscaleFindProxy(Uri.parse('http://truenas-ts/')), proxy);
      // Public names and non-tailnet IPs go direct.
      expect(tailscaleFindProxy(Uri.parse('https://example.com/')), 'DIRECT');
      expect(tailscaleFindProxy(Uri.parse('http://8.8.8.8/')), 'DIRECT');
    });

    test('everything goes direct when the node is stopped', () async {
      expect(tailscaleFindProxy(Uri.parse('http://host.tail1234.ts.net/')),
          'DIRECT');
      expect(tailscaleFindProxy(Uri.parse('http://truenas-ts/')), 'DIRECT');
    });

    test('short-name detection excludes IPs and dotted names', () {
      expect(isPossibleTailnetShortName('truenas-ts'), isTrue);
      expect(isPossibleTailnetShortName('truenas.local'), isFalse);
      expect(isPossibleTailnetShortName('192.168.1.10'), isFalse);
      expect(isPossibleTailnetShortName('fd7a::1'), isFalse);
      expect(isPossibleTailnetShortName('localhost'), isTrue);
      expect(isPossibleTailnetShortName(''), isFalse);
    });
  });

  group('SingleIdentityTailscaleStore', () {
    test('collapses the per-identity API onto three plain values', () {
      final store = _FakeSingleStore()
        ..enabled = true
        ..authKey = 'tskey-auth-x'
        ..hostname = 'my-app';

      // Identity is pinned and unswitchable.
      expect(store.identity, 'default');
      store.identity = 'ignored';
      expect(store.identity, 'default');

      // Per-identity accessors ignore the identity arg and hit the plain slot.
      expect(store.authKeyFor('whatever'), 'tskey-auth-x');
      expect(store.hostnameFor('whatever'), 'my-app');
      store.setAuthKey('whatever', 'tskey-auth-y');
      store.setHostname('whatever', 'renamed');
      expect(store.authKey, 'tskey-auth-y');
      expect(store.hostname, 'renamed');
    });
  });

  group('unsupported platform (missing native plugin)', () {
    // The default MethodChannel backend has no registered handler in tests, so
    // invokeMethod throws MissingPluginException — exactly the tvOS situation.
    test('latches to unsupported and surfaces a typed UNSUPPORTED error',
        () async {
      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);

      const channelBackend = MethodChannelTailscaleBackend();
      // Optimistic on the iOS-family target until a call proves otherwise.
      expect(channelBackend.isSupported, isTrue);

      // Lifecycle probes degrade to a quiet no-op (no throw) and latch.
      expect(await channelBackend.isRunning(), isFalse);
      expect(channelBackend.isSupported, isFalse);
      expect(await channelBackend.status(), isNull);
      expect(await channelBackend.listIdentities(), isEmpty);

      // An explicit start now fails with the stable UNSUPPORTED code.
      expect(
        () => channelBackend
            .start(const TailscaleConfig(enabled: true, authKey: '')),
        throwsA(isA<PlatformException>().having(
            (e) => e.code, 'code', TailscaleErrorCodes.unsupported)),
      );
      expect(
        TailscaleAuthKeys.friendlyError(
            PlatformException(code: TailscaleErrorCodes.unsupported)),
        contains('not available on this device'),
      );
    });
  });
}

class _FakeSingleStore extends SingleIdentityTailscaleStore {
  @override
  bool enabled = false;
  @override
  String authKey = '';
  @override
  String hostname = '';
}

/// A backend whose WebView-proxy install always fails, to prove a healthy
/// start isn't torpedoed by it (the iOS < 17 UNSUPPORTED case).
class _WebViewFailBackend extends FakeTailscaleBackend {
  @override
  Future<void> installWebViewProxy(int port) async {
    throw PlatformException(
        code: TailscaleErrorCodes.unsupported, message: 'iOS 17 required');
  }
}

/// Mirrors the native contract: starting another identity stops the running
/// node, and when that start fails the old node comes back on a new port.
class _RollbackBackend extends FakeTailscaleBackend {
  int switchAttempts = 0;
  bool rollbackWorks = true;
  bool failBeforeTeardown = false;
  String code = TailscaleErrorCodes.authKeyInvalid;

  @override
  Future<int> start(TailscaleConfig config) async {
    if (config.identity != 'bad') return super.start(config);
    switchAttempts++;
    if (failBeforeTeardown) throw PlatformException(code: 'INVALID_ARGUMENT');
    if (!rollbackWorks) await stop();
    port++;
    throw PlatformException(code: code, details: {
      'rolledBack': rollbackWorks,
      'activeIdentity': runningIdentity,
      'proxyPort': rollbackWorks ? port : null,
    });
  }
}
