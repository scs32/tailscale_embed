package tsembed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
)

// Stable error codes carried in error strings as "tsembed:CODE: …" so they
// survive the gomobile→NSError→FlutterError trip intact. The native side
// parses the prefix into a structured error code; message text is for humans.
const (
	ErrCodeAuthTimeout       = "AUTH_TIMEOUT"        // control plane unreachable / Up() deadline
	ErrCodeAuthKeyInvalid    = "AUTH_KEY_INVALID"    // key invalid, expired, or already used
	ErrCodeAuthKeyWrongType  = "AUTH_KEY_WRONG_TYPE" // API token / OAuth secret, not a node auth key
	ErrCodeStartFailed       = "START_FAILED"        // any other tsnet startup failure
	ErrCodeProxyBindFailed   = "PROXY_BIND_FAILED"   // couldn't bind the local proxy listener
	ErrCodeNotRunning        = "NOT_RUNNING"         // operation requires a running node
	ErrCodeStatusUnavailable = "STATUS_UNAVAILABLE"  // node is running but Status() momentarily failed
	ErrCodeNeedsLogin        = "NEEDS_LOGIN"         // node must re-authenticate: no key, or its node key expired
	ErrCodeNeedsApproval     = "NEEDS_APPROVAL"      // node is waiting for a tailnet admin to approve it
)

// codedError pairs an error with its stable code. The text form is only for
// the trip across gomobile; Go callers use codeOf.
type codedError struct {
	code string
	err  error
}

func (e *codedError) Error() string { return "tsembed:" + e.code + ": " + e.err.Error() }
func (e *codedError) Unwrap() error { return e.err }

func codedErr(code string, err error) error {
	return &codedError{code: code, err: err}
}

// codeOf returns the stable code carried by err, or "" if it has none.
func codeOf(err error) string {
	var ce *codedError
	if errors.As(err, &ce) {
		return ce.code
	}
	return ""
}

// classifyUpError maps a tsnet Up() failure to a stable error code. The
// classification happens here, at the source, where the full error chain is
// still available (substring matching after gomobile flattening is fragile).
func classifyUpError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrCodeAuthTimeout
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "cannot be used for node auth"):
		return ErrCodeAuthKeyWrongType
	case strings.Contains(msg, "invalid key"):
		return ErrCodeAuthKeyInvalid
	case strings.Contains(msg, "deadline") || strings.Contains(msg, "timeout"):
		return ErrCodeAuthTimeout
	default:
		return ErrCodeStartFailed
	}
}

// statusCacheTTL bounds how stale routing decisions may be. resolveTailnet
// runs on EVERY proxied dial (a browser fires dozens concurrently), so
// Status() must not be an IPC round-trip each time.
const statusCacheTTL = 3 * time.Second

// selfHealInterval rate-limits watchdog-triggered heal attempts. A heal
// that fixes the receive path clears the health warning within one status
// refresh; one that doesn't shouldn't be retried in a tight loop on every
// proxied dial.
const selfHealInterval = 30 * time.Second

// selfHealRestartInterval would rate-limit a watchdog restart escalation.
// RETAINED for a possible future Option B (restart gated on real
// total-failure): the watchdog no longer auto-restarts — a restart's ~45s
// down window is a hard outage, worse than the benign relay-degradation the
// ReceiveIPv4 warning represents (see maybeSelfHeal). Kept so B can be added
// data-driven if the recovery telemetry ever shows rebind can't recover.
const selfHealRestartInterval = 2 * time.Minute

// Tailscale wraps tsnet.Server and provides an HTTP proxy for routing traffic.
type Tailscale struct {
	server     *tsnet.Server
	proxy      *http.Server
	httpClient *http.Client // shared transport for non-CONNECT requests
	listener   net.Listener
	mu         sync.Mutex // serializes lifecycle ops; StartProxy holds it for all of Up()
	stateDir   string
	identity   string

	// running and proxyPort are written under mu but read WITHOUT it. The
	// native layer calls IsRunning/GetPort on the iOS main thread, and mu is
	// held across Up() (up to upTimeout) — taking it there froze the whole app
	// for the duration of a connect.
	running   atomic.Bool
	proxyPort atomic.Int64

	upTimeout    time.Duration
	acceptRoutes bool

	// tolerateSlowUp keeps a node whose Up() merely timed out (see
	// SetTolerateSlowUp).
	tolerateSlowUp bool

	// Retained so the watchdog can rebuild the tsnet.Server from scratch —
	// a dead magicsock receive goroutine is only respawned by a full
	// device bind cycle, which tsnet exposes solely as Close + new server.
	hostname  string
	authKey   string
	ephemeral bool

	stMu sync.Mutex
	st   *ipnstate.Status
	stAt time.Time

	healMu   sync.Mutex
	lastHeal time.Time
	// lastRestart is retained for a future Option B gated restart; the
	// watchdog no longer auto-restarts (see maybeSelfHeal / selfHealRestartInterval).
	lastRestart  time.Time
	healAttempts int

	// Recovery telemetry, surfaced in StatusJSON. The dead-ReceiveIPv4 state
	// only reproduces on real devices (unit/sim can't), so these counters are
	// how a field occurrence is attributed: whether a rebind and/or a full
	// restart actually fired, when, and why, at the moment the warning cleared.
	// Guarded by telMu.
	telMu             sync.Mutex
	rebindCount       int
	lastRebindAt      time.Time
	lastRebindReason  string
	restartCount      int
	lastRestartAt     time.Time
	lastRestartReason string

	restartMu sync.Mutex   // serializes watchdog restarts
	srvMu     sync.RWMutex // guards the server pointer against a mid-dial swap

	// Live hijacked CONNECT tunnels. http.Server.Shutdown does NOT track or
	// close hijacked connections, and listener.Close() doesn't touch accepted
	// conns — so without this registry a directly-dialed tunnel (and its two
	// relay goroutines + fds) outlives the node it was opened under, leaking
	// across every identity switch's StopProxy. Registered in handleConnect,
	// closed en masse in StopProxy.
	tunMu     sync.Mutex
	tunnels   map[*connPair]struct{}
	tunClosed bool   // set by closeTunnels; rejects tunnels a stop raced past
	tunGen    uint64 // proxy-lifetime generation; a tunnel registers under the
	// generation its handler was built with, so a handler that was descheduled
	// across a full stop→start can't register into the NEW lifetime's registry
	// (its stale generation no longer matches).

	// Test seams; nil means the real rebindMagicsock / restartServer / tsnet.
	rebindFn  func(reason string)
	restartFn func(reason string)
	upFn      func(ctx context.Context) (*ipnstate.Status, error)
	peekFn    func(ctx context.Context) (*ipnstate.Status, error)
}

// NewTailscale creates a new Tailscale instance with the given state
// directory, auth key, and tailnet hostname for the embedded node.
func NewTailscale(stateDir, authKey, hostname string) *Tailscale {
	if hostname == "" {
		hostname = "tailscale-embed"
	}
	// Set environment variables that tsnet needs on iOS where os.Executable() fails
	os.Setenv("HOME", stateDir)
	os.Setenv("TS_LOGS_DIR", stateDir)

	t := &Tailscale{
		stateDir:     stateDir,
		upTimeout:    45 * time.Second,
		acceptRoutes: true,
		hostname:     hostname,
		authKey:      authKey,
	}
	t.server = t.newServer()
	return t
}

// newServer builds a tsnet.Server from the retained config. Used at
// construction and by the watchdog's full restart (a fresh Server is the only
// public path to a wireguard bind cycle; a Closed one can't be reused).
func (t *Tailscale) newServer() *tsnet.Server {
	return &tsnet.Server{
		Dir:       t.stateDir,
		Hostname:  t.hostname,
		AuthKey:   t.authKey,
		Ephemeral: t.ephemeral,
		Logf: func(format string, args ...any) {
			log.Printf("[tsnet] "+format, args...)
		},
	}
}

// srv returns the current tsnet server. The watchdog's full restart swaps
// the pointer while dials and status reads are in flight; they must see
// either the old (closed, errors cleanly) or the new server, never a torn
// read.
func (t *Tailscale) srv() *tsnet.Server {
	t.srvMu.RLock()
	defer t.srvMu.RUnlock()
	return t.server
}

// setSrv swaps the server pointer. Callers hold t.mu.
func (t *Tailscale) setSrv(s *tsnet.Server) {
	t.srvMu.Lock()
	t.server = s
	t.srvMu.Unlock()
}

// SetEphemeral marks the node ephemeral (deregisters when it disconnects).
// Call before StartProxy.
func (t *Tailscale) SetEphemeral(v bool) {
	t.ephemeral = v
	t.server.Ephemeral = v
}

// SetIdentity records the logical identity name this instance's state dir
// belongs to, so StatusJSON can report which identity is active. The name is
// purely informational here — the native layer owns the identity→path
// mapping. Call before StartProxy.
func (t *Tailscale) SetIdentity(name string) {
	t.identity = name
}

// SetUpTimeoutSeconds overrides how long StartProxy waits for the node to
// authenticate and come up (default 45s). Call before StartProxy.
func (t *Tailscale) SetUpTimeoutSeconds(secs int) {
	if secs > 0 {
		t.upTimeout = time.Duration(secs) * time.Second
	}
}

// SetAcceptRoutes controls whether destinations inside peer-advertised
// subnet routes are dialed through the tailnet (default true — always
// correct; at worst a same-LAN destination hairpins through its subnet
// router). Call before StartProxy.
func (t *Tailscale) SetAcceptRoutes(v bool) {
	t.acceptRoutes = v
}

// SetTolerateSlowUp makes StartProxy succeed when the node merely fails to
// come up in time. Up() only watches an already-started backend, so the node
// keeps connecting on its own once the network allows. Used for rollbacks: the
// node was working moments ago, and when a switch failed because the device is
// offline, giving up on the old node too would leave nothing to recover.
// Definitive failures (bad key, login required) still fail. Call before
// StartProxy.
func (t *Tailscale) SetTolerateSlowUp(v bool) {
	t.tolerateSlowUp = v
}

// loginPollInterval is how often bringUp checks for a login demand.
const loginPollInterval = 500 * time.Millisecond

// loginRequired reports whether control has answered with "a human must visit
// this URL". The NeedsLogin state alone isn't enough: tsnet passes through it
// briefly even when a valid auth key is about to be accepted.
func loginRequired(st *ipnstate.Status) bool {
	return st != nil && st.AuthURL != ""
}

// peek reads the live node status, bypassing the dial-path cache.
func (t *Tailscale) peek(ctx context.Context) (*ipnstate.Status, error) {
	if t.peekFn != nil {
		return t.peekFn(ctx)
	}
	lc, err := t.srv().LocalClient()
	if err != nil {
		return nil, err
	}
	return lc.StatusWithoutPeers(ctx)
}

// bringUp runs tsnet's Up(), which never returns on NeedsLogin or
// NeedsMachineAuth — it just waits for ctx. Left alone, an expired node key
// costs the full timeout and then reads as a network problem. So watch for the
// login demand alongside it and fail promptly with a code that says what is
// actually wrong. Returned errors are coded.
func (t *Tailscale) bringUp(ctx context.Context) (*ipnstate.Status, error) {
	up := t.upFn
	if up == nil {
		up = t.server.Up
	}
	upCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var needsLogin atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(loginPollInterval)
		defer tick.Stop()
		for {
			select {
			case <-upCtx.Done():
				return
			case <-tick.C:
			}
			if st, err := t.peek(upCtx); err == nil && loginRequired(st) {
				needsLogin.Store(true)
				cancel()
				return
			}
		}
	}()

	st, err := up(upCtx)
	cancel()
	wg.Wait()
	if err == nil {
		return st, nil
	}

	loginErr := codedErr(ErrCodeNeedsLogin,
		errors.New("this device must sign in to Tailscale again (no auth key, or its node key expired)"))
	if needsLogin.Load() {
		return nil, loginErr
	}
	code := classifyUpError(err)
	if code == ErrCodeAuthTimeout {
		// ctx is spent; ask once more on a fresh one what Up() was stuck on.
		peekCtx, peekCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer peekCancel()
		if st, perr := t.peek(peekCtx); perr == nil {
			if loginRequired(st) {
				return nil, loginErr
			}
			if st != nil && st.BackendState == ipn.NeedsMachineAuth.String() {
				return nil, codedErr(ErrCodeNeedsApproval,
					errors.New("this device is waiting for a tailnet admin to approve it"))
			}
		}
	}
	return nil, codedErr(code, fmt.Errorf("failed to start tsnet: %w", err))
}

// StartProxy starts the tsnet server and HTTP proxy, returning the proxy port.
func (t *Tailscale) StartProxy() (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.running.Load() {
		return t.GetPort(), nil
	}

	// Start tsnet and block until the node is authenticated and running,
	// so auth-key failures surface to the caller instead of silently
	// leaving the node in NeedsLogin.
	ctx, cancel := context.WithTimeout(context.Background(), t.upTimeout)
	defer cancel()
	status, err := t.bringUp(ctx)
	switch {
	case err == nil:
		log.Printf("[tsnet] up: %s (%v)", status.Self.HostName, status.TailscaleIPs)
	case t.tolerateSlowUp && codeOf(err) == ErrCodeAuthTimeout:
		log.Printf("[tsnet] not up yet, keeping node (it connects when the network allows): %v", err)
	default:
		t.server.Close()
		return 0, err
	}

	// tsnet defaults RouteAll (accept-routes) to false; enable it so the
	// embedded netstack routes peer-advertised subnets. This only affects
	// the in-app node — no OS routing tables are touched.
	if t.acceptRoutes {
		// Not ctx: after a tolerated timeout it has already expired.
		prefCtx, prefCancel := context.WithTimeout(context.Background(), 2*time.Second)
		t.applyRouteAll(prefCtx, t.server)
		prefCancel()
	}

	// Create listener on random port
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.server.Close()
		return 0, codedErr(ErrCodeProxyBindFailed, fmt.Errorf("failed to create listener: %w", err))
	}
	t.listener = listener
	t.proxyPort.Store(int64(listener.Addr().(*net.TCPAddr).Port))

	// One shared transport for all plain-HTTP proxying, so connections are
	// reused across requests instead of building a Transport per request.
	t.httpClient = &http.Client{
		Transport: &http.Transport{
			DialContext:         t.dial,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     90 * time.Second,
		},
		// The proxy must relay redirects to the client, not follow them.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Create HTTP proxy server. This is a streaming proxy: CONNECT tunnels
	// are hijacked (deadlines cleared) but plain-HTTP transfers run through
	// handleHTTP, and a whole-request ReadTimeout/WriteTimeout would kill any
	// upload or download lasting longer than the deadline mid-body — a plain
	// http:// media stream, a large offline download — even though the tunnel
	// is healthy. Slow-loris (what those timeouts guard against) isn't in the
	// trust model here: the listener is loopback and reached only in-process.
	// Bound only the header read; let per-request context / client transport
	// deadlines govern bodies, and reap idle keep-alives.
	// Re-arm the tunnel registry for this fresh lifetime (a prior StopProxy
	// latched it closed) and capture its generation so this proxy's handlers
	// register tunnels only into THIS lifetime.
	gen := t.openTunnels()
	t.proxy = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.handleProxy(w, r, gen)
		}),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	// Start proxy in background
	go func() {
		err := t.proxy.Serve(listener)
		log.Printf("[proxy] server exited: %v", err)
	}()
	log.Printf("[proxy] listening on 127.0.0.1:%d", t.GetPort())

	t.running.Store(true)
	return t.GetPort(), nil
}

// EnsureProxy verifies the local proxy listener is still accepting
// connections (iOS reclaims sockets during app suspension) and rebinds it on
// a fresh port if it died. It also rebinds magicsock's UDP sockets, which iOS
// parks independently of the proxy listener. Returns the current (possibly
// new) proxy port.
func (t *Tailscale) EnsureProxy() (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.running.Load() {
		return 0, codedErr(ErrCodeNotRunning, errors.New("tailscale is not running"))
	}

	// The proxy listener surviving suspension says nothing about magicsock's
	// UDP sockets — without a rebind the node can come back with dead receive
	// loops ("the MagicSock function ReceiveIPv4 is not running" health
	// warning) and silently fall back to DERP relay. Rebind unconditionally,
	// as the official iOS client does on wake.
	t.rebindMagicsock("tsembed-resume")

	// Health check: can we reach our own listener?
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", t.GetPort()), 2*time.Second)
	if err == nil {
		conn.Close()
		return t.GetPort(), nil
	}
	log.Printf("[proxy] listener on port %d is dead (%v), rebinding", t.GetPort(), err)

	if t.listener != nil {
		t.listener.Close()
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, codedErr(ErrCodeProxyBindFailed, fmt.Errorf("failed to rebind listener: %w", err))
	}
	t.listener = listener
	t.proxyPort.Store(int64(listener.Addr().(*net.TCPAddr).Port))

	go func() {
		err := t.proxy.Serve(listener)
		log.Printf("[proxy] server exited: %v", err)
	}()
	log.Printf("[proxy] rebound on 127.0.0.1:%d", t.GetPort())
	return t.GetPort(), nil
}

// RebindNetwork re-binds magicsock's UDP sockets and re-runs STUN discovery.
// The native layer calls this on every network path change (NWPathMonitor):
// iOS invalidates UDP sockets on WiFi↔cellular handoffs and radio power
// transitions that can happen while the app is foregrounded, where no resume
// event — and thus no EnsureProxy — ever fires. The official iOS client
// pairs its wake rebind with exactly this path-change rebind. Quiet no-op
// when the node isn't running.
func (t *Tailscale) RebindNetwork() {
	if !t.IsRunning() {
		return
	}
	t.rebindMagicsock("tsembed-pathchange")
}

// rebindMagicsock closes and re-binds magicsock's UDP sockets and re-runs
// STUN endpoint discovery (Rebind's doc requires the follow-up ReSTUN). It
// then drops the cached status so the next StatusJSON re-reads health instead
// of serving the pre-rebind warning. Safe to call on an instance that never
// started (tsnet populates Sys() only during start).
func (t *Tailscale) rebindMagicsock(reason string) {
	s := t.srv()
	if s == nil {
		return
	}
	sys := s.Sys()
	if sys == nil {
		return
	}
	ms, ok := sys.MagicSock.GetOK()
	if !ok {
		return
	}
	ms.Rebind()
	ms.ReSTUN(reason)
	t.recordRebind(reason)
	t.stMu.Lock()
	t.st = nil
	t.stMu.Unlock()
	log.Printf("[tsnet] magicsock rebound (%s)", reason)
}

// recordRebind and recordRestart stamp the recovery telemetry surfaced in
// StatusJSON. Only actual socket operations are counted (nil-guarded early
// returns in rebindMagicsock/restartServer don't reach here), so the counts
// reflect what truly ran on the device, not attempts.
func (t *Tailscale) recordRebind(reason string) {
	t.telMu.Lock()
	t.rebindCount++
	t.lastRebindAt = time.Now()
	t.lastRebindReason = reason
	t.telMu.Unlock()
}

func (t *Tailscale) recordRestart(reason string) {
	t.telMu.Lock()
	t.restartCount++
	t.lastRestartAt = time.Now()
	t.lastRestartReason = reason
	t.telMu.Unlock()
}

// recoverySnapshot is the self-heal telemetry embedded in StatusJSON under
// "recovery". needsRebind is the live health verdict at read time; the counts
// and timestamps are cumulative for the current node's lifetime.
type recoverySnapshot struct {
	NeedsRebind       bool   `json:"needsRebind"`
	HealAttempts      int    `json:"healAttempts"`
	Rebinds           int    `json:"rebinds"`
	LastRebindAt      string `json:"lastRebindAt,omitempty"`
	LastRebindReason  string `json:"lastRebindReason,omitempty"`
	Restarts          int    `json:"restarts"`
	LastRestartAt     string `json:"lastRestartAt,omitempty"`
	LastRestartReason string `json:"lastRestartReason,omitempty"`
}

// recovery assembles the self-heal telemetry for StatusJSON. health is the
// just-fetched health string list so needsRebind reflects the same read the
// consumer sees, not a stale cache.
func (t *Tailscale) recovery(health []string) recoverySnapshot {
	t.telMu.Lock()
	rc, rat, rr := t.rebindCount, t.lastRebindAt, t.lastRebindReason
	sc, sat, sr := t.restartCount, t.lastRestartAt, t.lastRestartReason
	t.telMu.Unlock()
	t.healMu.Lock()
	ha := t.healAttempts
	t.healMu.Unlock()
	fmtTime := func(tm time.Time) string {
		if tm.IsZero() {
			return ""
		}
		return tm.UTC().Format(time.RFC3339)
	}
	return recoverySnapshot{
		NeedsRebind:       healthNeedsRebind(health),
		HealAttempts:      ha,
		Rebinds:           rc,
		LastRebindAt:      fmtTime(rat),
		LastRebindReason:  rr,
		Restarts:          sc,
		LastRestartAt:     fmtTime(sat),
		LastRestartReason: sr,
	}
}

// healthNeedsRebind reports whether any health warning says magicsock's UDP
// receive path is down ("the MagicSock function ReceiveIPv4 is not running",
// tailscale#10976 class) — the state a UDP socket rebind fixes.
//
// Tailscale emits the same "…is not running" template for ReceiveIPv4,
// ReceiveIPv6, AND ReceiveDERP. Only the IPv4/IPv6 cases are UDP-socket
// failures a Rebind()/ReSTUN() addresses; a dead DERP-receive func is a relay
// problem that a UDP rebind won't fix, so matching it would burn a rebind (and
// inflate the recovery telemetry the roadmap gates on) every heal interval for
// nothing. Match the UDP receive funcs explicitly.
func healthNeedsRebind(health []string) bool {
	for _, w := range health {
		lw := strings.ToLower(w)
		if !strings.Contains(lw, "magicsock") || !strings.Contains(lw, "not running") {
			continue
		}
		if strings.Contains(lw, "receiveipv4") || strings.Contains(lw, "receiveipv6") {
			return true
		}
	}
	return false
}

// applyRouteAll enables accept-routes on a running server (see StartProxy).
func (t *Tailscale) applyRouteAll(ctx context.Context, s *tsnet.Server) {
	lc, err := s.LocalClient()
	if err != nil {
		return
	}
	if _, err := lc.EditPrefs(ctx, &ipn.MaskedPrefs{
		Prefs:       ipn.Prefs{RouteAll: true},
		RouteAllSet: true,
	}); err != nil {
		log.Printf("[tsnet] enabling accept-routes failed: %v", err)
	}
}

// restartServer tears down the tsnet server and builds a fresh one on the
// same state directory. This is the watchdog's escalation: the "MagicSock
// function ReceiveIPv4 is not running" warning means wireguard-go's receive
// goroutine has permanently exited (health only flags a func with zero calls
// that isn't blocked mid-call), and nothing short of a full wireguard bind
// cycle respawns it — Rebind() merely swaps the socket under a loop that is
// no longer running (tailscale#10976 class). tsnet exposes that cycle only
// as Close + new Server. The proxy listener and port are untouched, so
// consumers never observe the restart; while the node is down, status()
// errors and proxied dials fall back to the direct path, so non-tailnet
// traffic keeps flowing.
func (t *Tailscale) restartServer(reason string) {
	if !t.restartMu.TryLock() {
		return // a restart is already in flight
	}
	defer t.restartMu.Unlock()

	t.mu.Lock()
	if !t.running.Load() {
		t.mu.Unlock()
		return
	}
	old := t.server
	t.mu.Unlock()

	log.Printf("[tsnet] restarting node (%s)", reason)
	t.recordRestart(reason)
	old.Close()

	ns := t.newServer()
	ctx, cancel := context.WithTimeout(context.Background(), t.upTimeout)
	defer cancel()
	if _, err := ns.Up(ctx); err != nil {
		// Up only watches an already-Started backend: on error the server
		// keeps running and converges once the network allows. Keep it —
		// the old server's receive path is dead either way, so there is
		// nothing better to fall back to.
		log.Printf("[tsnet] restart (%s): Up not confirmed: %v (keeping server; it will converge)", reason, err)
	} else if t.acceptRoutes {
		t.applyRouteAll(ctx, ns)
	}

	t.mu.Lock()
	if !t.running.Load() {
		// StopProxy ran while we were coming up; don't resurrect the node.
		t.mu.Unlock()
		ns.Close()
		return
	}
	t.setSrv(ns)
	t.mu.Unlock()

	t.stMu.Lock()
	t.st = nil
	t.stMu.Unlock()
	log.Printf("[tsnet] node restarted (%s)", reason)
}

// maybeSelfHeal is the watchdog half of the recovery story: whenever a
// freshly fetched status carries the dead-receive-path warning, rebind
// magicsock (rate-limited by selfHealInterval). Recovery is thereby
// observable-state-driven, catching whatever the resume hook and the native
// path monitor miss — status() runs on every proxied dial and every
// StatusJSON, so a degraded node heals as soon as anything looks at it. A
// healthy status resets the attempt counter. The heal runs async: status()
// backs dials and must not block on socket churn (and it still holds stMu,
// which rebindMagicsock takes to drop the cache).
//
// The watchdog does the cheap, non-disruptive rebind ONLY — it deliberately
// never escalates to a full tsnet restart. The "ReceiveIPv4 not running"
// warning is NOT an outage: when it shows, traffic keeps flowing over DERP
// relay (field-confirmed 2026-07-25 — the node answered only via DERP while
// the warning was up, but services stayed reachable). A full restart, by
// contrast, tears the node down for the duration of its Up() (up to
// upTimeout); while it is down, status() throws and tailnet dials fall back
// to a direct path that can't route CGNAT/MagicDNS, so EVERY tailnet host
// fails for ~45s — a hard outage in exchange for clearing a benign
// relay-degradation warning (v0.3.3's mistake; both the plugin's live capture
// and the Tailarr field reports of app-wide failures during restarts agree).
// A rebind, swapping sockets under the still-running node, occasionally wins
// the death-spiral race or nudges re-STUN and costs nothing when it doesn't.
//
// restartServer + its telemetry are kept in the tree for a possible future
// Option B (restart gated on real total-failure — backend not Running AND
// DERP also down), to be added only if the recovery counters ever show a case
// rebind alone can't handle. Today there is zero field evidence of one.
func (t *Tailscale) maybeSelfHeal(st *ipnstate.Status) {
	if st == nil {
		return
	}
	if !healthNeedsRebind(st.Health) {
		t.healMu.Lock()
		t.healAttempts = 0
		t.healMu.Unlock()
		return
	}
	t.healMu.Lock()
	if time.Since(t.lastHeal) < selfHealInterval {
		t.healMu.Unlock()
		return
	}
	t.lastHeal = time.Now()
	t.healAttempts++
	attempt := t.healAttempts
	rebind := t.rebindFn
	t.healMu.Unlock()

	if rebind == nil {
		rebind = t.rebindMagicsock
	}
	log.Printf("[tsnet] health reports dead magicsock receive path; rebinding (attempt %d)", attempt)
	go rebind("tsembed-selfheal")
}

// StopProxy stops the HTTP proxy and tsnet server.
func (t *Tailscale) StopProxy() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.running.Load() {
		return
	}

	// Flip these first: IsRunning no longer waits for mu, so a reader during
	// the teardown below must already see a stopped node, not a running one
	// whose server is closing underneath it.
	t.running.Store(false)
	t.proxyPort.Store(0)

	if t.proxy != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Graceful first (lets short in-flight requests finish). But now that
		// the whole-request WriteTimeout is gone, a long plain-HTTP stream
		// (handleHTTP — NOT hijacked, so closeTunnels can't see it) would keep
		// Shutdown blocked and outlive the node; force-close the remainder so
		// no handler/fd/upstream conn survives the stop.
		if err := t.proxy.Shutdown(ctx); err != nil {
			t.proxy.Close()
		}
	}

	if t.httpClient != nil {
		t.httpClient.CloseIdleConnections()
	}

	if t.listener != nil {
		t.listener.Close()
	}

	// Shutdown/listener.Close leave hijacked CONNECT tunnels open; close them
	// so their relay goroutines and fds don't outlive this node (esp. across
	// an identity switch's stop→start churn).
	t.closeTunnels()

	if t.server != nil {
		t.server.Close()
	}

	t.stMu.Lock()
	t.st = nil
	t.stMu.Unlock()
}

// IsRunning returns whether the proxy is currently running. Never blocks:
// false while a start is still in progress or once a stop has begun.
func (t *Tailscale) IsRunning() bool {
	return t.running.Load()
}

// GetPort returns the current proxy port, or 0 if not running. Never blocks.
func (t *Tailscale) GetPort() int {
	return int(t.proxyPort.Load())
}

// StatusJSON returns a JSON summary of the node's state for consumer UIs:
//
//	{
//	  "running": bool, "identity": "default", "proxyPort": int,
//	  "backendState": "Running",
//	  "health": ["…"],
//	  "tailnet": {"name": "…", "magicDNSSuffix": "…"},
//	  "self": {"hostName": "…", "dnsName": "…", "ips": ["100.x.y.z"], "online": bool},
//	  "peers": [{"hostName": …, "dnsName": …, "ips": […], "online": bool, "routes": ["192.168.1.0/24"]}]
//	}
//
// When the node is not running it returns {"running": false} (plus the
// identity, when one was set).
func (t *Tailscale) StatusJSON() (string, error) {
	if !t.IsRunning() {
		b, err := json.Marshal(struct {
			Running  bool   `json:"running"`
			Identity string `json:"identity,omitempty"`
		}{false, t.identity})
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := t.status(ctx)
	if err != nil {
		// A StopProxy can land between the IsRunning() check above and this
		// status() call, closing the server out from under us — that's a
		// genuinely stopped node, so keep the old NOT_RUNNING coding for it.
		// Only a status() failure on a still-running node is the transient
		// LocalClient/IPC (or mid-rebind) case that must NOT read as
		// "disconnected"; give that its own code.
		if !t.IsRunning() {
			return "", codedErr(ErrCodeNotRunning, fmt.Errorf("node stopped: %w", err))
		}
		return "", codedErr(ErrCodeStatusUnavailable, fmt.Errorf("status unavailable: %w", err))
	}

	type node struct {
		HostName string   `json:"hostName"`
		DNSName  string   `json:"dnsName"`
		IPs      []string `json:"ips"`
		Online   bool     `json:"online"`
		Routes   []string `json:"routes,omitempty"`
	}
	out := struct {
		Running      bool     `json:"running"`
		Identity     string   `json:"identity,omitempty"`
		ProxyPort    int      `json:"proxyPort"`
		BackendState string   `json:"backendState"`
		Health       []string `json:"health,omitempty"`
		Tailnet      *struct {
			Name           string `json:"name"`
			MagicDNSSuffix string `json:"magicDNSSuffix"`
		} `json:"tailnet,omitempty"`
		Self     *node            `json:"self,omitempty"`
		Peers    []node           `json:"peers"`
		Recovery recoverySnapshot `json:"recovery"`
	}{
		Running:      true,
		Identity:     t.identity,
		ProxyPort:    t.GetPort(),
		BackendState: st.BackendState,
		Health:       st.Health,
		Peers:        []node{},
		Recovery:     t.recovery(st.Health),
	}
	if st.CurrentTailnet != nil {
		out.Tailnet = &struct {
			Name           string `json:"name"`
			MagicDNSSuffix string `json:"magicDNSSuffix"`
		}{st.CurrentTailnet.Name, st.CurrentTailnet.MagicDNSSuffix}
	}
	toNode := func(hostName, dnsName string, ips []netip.Addr, online bool, routes []netip.Prefix) node {
		n := node{
			HostName: hostName,
			DNSName:  strings.TrimSuffix(dnsName, "."),
			IPs:      []string{},
			Online:   online,
		}
		for _, ip := range ips {
			n.IPs = append(n.IPs, ip.String())
		}
		for _, r := range routes {
			n.Routes = append(n.Routes, r.String())
		}
		return n
	}
	if st.Self != nil {
		n := toNode(st.Self.HostName, st.Self.DNSName, st.Self.TailscaleIPs, st.Self.Online, nil)
		out.Self = &n
	}
	for _, p := range st.Peer {
		var routes []netip.Prefix
		if p.PrimaryRoutes != nil {
			routes = p.PrimaryRoutes.AsSlice()
		}
		out.Peers = append(out.Peers, toNode(p.HostName, p.DNSName, p.TailscaleIPs, p.Online, routes))
	}

	b, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// status returns the node status, cached for statusCacheTTL — it backs every
// proxied dial, so it must not hit the LocalClient each time.
func (t *Tailscale) status(ctx context.Context) (*ipnstate.Status, error) {
	t.stMu.Lock()
	defer t.stMu.Unlock()
	if t.st != nil && time.Since(t.stAt) < statusCacheTTL {
		return t.st, nil
	}
	lc, err := t.srv().LocalClient()
	if err != nil {
		return nil, err
	}
	st, err := lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	t.st, t.stAt = st, time.Now()
	t.maybeSelfHeal(st)
	return st, nil
}

// tailnetCGNAT / tailnetULA are the address ranges Tailscale assigns to
// nodes; destinations inside them must be dialed through tsnet, anything
// else is dialed directly (the proxy carries ALL traffic when a webview is
// pointed at it, not just tailnet traffic).
var (
	tailnetCGNAT = netip.MustParsePrefix("100.64.0.0/10")
	tailnetULA   = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

func isTailnetIP(host string) bool {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return tailnetCGNAT.Contains(addr) || tailnetULA.Contains(addr.Unmap())
}

// routesCover reports whether addr falls inside any advertised subnet route.
// Default routes (exit nodes) are ignored — sending ALL traffic through an
// exit node is a policy decision, not something to infer from a 0/0 route.
func routesCover(addr netip.Addr, routes []netip.Prefix) bool {
	addr = addr.Unmap()
	for _, r := range routes {
		if r.Bits() == 0 {
			continue
		}
		if r.Contains(addr) {
			return true
		}
	}
	return false
}

// matchNode returns "ip:port" when host names this node — by full DNS name,
// MagicDNS short name (first label), or bare hostname — or "" otherwise.
func matchNode(host, port, dnsName, hostName string, ips []netip.Addr) string {
	if len(ips) == 0 {
		return ""
	}
	want := strings.TrimSuffix(strings.ToLower(host), ".")
	dns := strings.TrimSuffix(strings.ToLower(dnsName), ".")
	if dns == want || strings.HasPrefix(dns, want+".") || strings.EqualFold(hostName, host) {
		return net.JoinHostPort(ips[0].String(), port)
	}
	return ""
}

// subnetRoutes returns all peer-advertised subnet routes from the cached
// status (empty when accept-routes is disabled).
func (t *Tailscale) subnetRoutes(ctx context.Context) []netip.Prefix {
	if !t.acceptRoutes {
		return nil
	}
	st, err := t.status(ctx)
	if err != nil {
		return nil
	}
	var routes []netip.Prefix
	for _, p := range st.Peer {
		if p.PrimaryRoutes != nil {
			routes = append(routes, p.PrimaryRoutes.AsSlice()...)
		}
	}
	return routes
}

// resolveTailnet turns a "host:port" into an "ip:port" that tsnet can dial
// and reports whether the destination belongs to the tailnet.
// The device has no system-wide MagicDNS (that's the whole point of the
// in-app node), so *.ts.net FQDNs and MagicDNS short names won't resolve via
// the OS. We resolve them ourselves from the node's own peer list. IP
// literals inside the tailnet ranges — or inside a peer-advertised subnet
// route — dial via tsnet; everything else via the system dialer.
func (t *Tailscale) resolveTailnet(ctx context.Context, hostport string) (string, bool) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport, false // no port; leave as-is
	}
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if isTailnetIP(addr.String()) {
			return hostport, true
		}
		return hostport, routesCover(addr, t.subnetRoutes(ctx))
	}

	st, err := t.status(ctx)
	if err != nil {
		return hostport, false
	}
	if st.Self != nil {
		if r := matchNode(host, port, st.Self.DNSName, st.Self.HostName, st.Self.TailscaleIPs); r != "" {
			return r, true
		}
	}
	for _, p := range st.Peer {
		if r := matchNode(host, port, p.DNSName, p.HostName, p.TailscaleIPs); r != "" {
			log.Printf("[proxy] resolved %s -> %s", host, r)
			return r, true
		}
	}
	return hostport, false
}

// dial resolves the destination and dials it through tsnet when it belongs
// to the tailnet, or directly via the system dialer otherwise (system DNS
// resolves non-tailnet names).
func (t *Tailscale) dial(ctx context.Context, network, hostport string) (net.Conn, error) {
	dest, viaTailnet := t.resolveTailnet(ctx, hostport)
	if viaTailnet {
		return t.srv().Dial(ctx, network, dest)
	}
	var d net.Dialer
	return d.DialContext(ctx, network, dest)
}

// handleProxy handles HTTP CONNECT requests for proxying through Tailscale.
// gen is the proxy lifetime this handler belongs to (see openTunnels).
func (t *Tailscale) handleProxy(w http.ResponseWriter, r *http.Request, gen uint64) {
	log.Printf("[proxy] %s %s (host=%s)", r.Method, r.URL, r.Host)
	if r.Method == http.MethodConnect {
		t.handleConnect(w, r, gen)
	} else {
		t.handleHTTP(w, r)
	}
}

// connPair is one live hijacked CONNECT tunnel: the client and destination
// conns, tracked so StopProxy can force both closed and unblock the relay.
type connPair struct {
	client net.Conn
	dest   net.Conn
}

// registerTunnel records a live tunnel, returning false if the proxy is
// stopping — a CONNECT whose dial/hijack finished in the window AFTER
// closeTunnels swept the map would otherwise resurrect it with a tunnel no
// stop ever closes (a leak that outlives the node). The caller must close
// both conns and abandon the relay when this returns false.
func (t *Tailscale) registerTunnel(p *connPair, gen uint64) bool {
	t.tunMu.Lock()
	defer t.tunMu.Unlock()
	// Rejected if the registry is latched closed (a stop swept it) OR the
	// caller's generation is stale — a handler from a prior proxy lifetime that
	// resumed after this one re-armed must not join the new lifetime's tunnels.
	if t.tunClosed || gen != t.tunGen {
		return false
	}
	if t.tunnels == nil {
		t.tunnels = make(map[*connPair]struct{})
	}
	t.tunnels[p] = struct{}{}
	return true
}

func (t *Tailscale) unregisterTunnel(p *connPair) {
	t.tunMu.Lock()
	delete(t.tunnels, p) // delete on a nil map (post-closeTunnels) is a no-op
	t.tunMu.Unlock()
}

// openTunnels re-arms the registry for a fresh proxy lifetime (StartProxy):
// clears the closing flag a previous StopProxy set and bumps the generation,
// returning the new one for the handler closure to carry. Only registrations
// stamped with this generation are accepted, so a straggler handler from the
// previous lifetime is rejected even after the latch reopens.
func (t *Tailscale) openTunnels() uint64 {
	t.tunMu.Lock()
	defer t.tunMu.Unlock()
	t.tunClosed = false
	t.tunGen++
	return t.tunGen
}

// closeTunnels force-closes every live hijacked tunnel, unblocking their relay
// goroutines so they exit instead of lingering on a dead node, and latches the
// registry closed so a tunnel registering after this sweep is rejected rather
// than stranded.
func (t *Tailscale) closeTunnels() {
	t.tunMu.Lock()
	for p := range t.tunnels {
		p.client.Close()
		p.dest.Close()
	}
	t.tunnels = nil
	t.tunClosed = true
	t.tunMu.Unlock()
}

// halfClose propagates a one-directional EOF to a conn that supports it
// (TCP/tsnet conns do). Without it, a peer that waits for its input to EOF
// before replying can leave the opposite copy — and this handler — blocked
// forever after the first direction drains.
func halfClose(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
}

// handleConnect handles HTTPS CONNECT tunneling. gen is the proxy lifetime
// this tunnel is registered under (rejected if the proxy stopped/restarted).
func (t *Tailscale) handleConnect(w http.ResponseWriter, r *http.Request, gen uint64) {
	// Dial the destination — through Tailscale for tailnet hosts (resolving
	// MagicDNS names from the peer list; no system-wide MagicDNS on this
	// device), directly for everything else.
	destConn, err := t.dial(r.Context(), "tcp", r.Host)
	if err != nil {
		log.Printf("[proxy] CONNECT dial %s failed: %v", r.Host, err)
		http.Error(w, fmt.Sprintf("failed to dial: %v", err), http.StatusBadGateway)
		return
	}
	log.Printf("[proxy] CONNECT dial %s ok", r.Host)

	// Hijack the client connection
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		destConn.Close()
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	clientConn, bufrw, err := hijacker.Hijack()
	if err != nil {
		destConn.Close()
		http.Error(w, fmt.Sprintf("hijack failed: %v", err), http.StatusInternalServerError)
		return
	}

	pair := &connPair{client: clientConn, dest: destConn}
	if !t.registerTunnel(pair, gen) {
		// The proxy is stopping, or this handler outlived its lifetime across a
		// stop→start — don't open a relay that would outlive its node.
		clientConn.Close()
		destConn.Close()
		return
	}
	defer func() {
		t.unregisterTunnel(pair)
		clientConn.Close()
		destConn.Close()
	}()

	// Send 200 Connection Established
	clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

	// A client that pipelines bytes right after the CONNECT header (some TLS
	// stacks send ClientHello without waiting for the 200) leaves them in the
	// hijacked reader's buffer. The relay below copies from the raw conn, so
	// forward any already-buffered bytes first or that handshake hangs.
	if n := bufrw.Reader.Buffered(); n > 0 {
		io.CopyN(destConn, bufrw, int64(n))
	}

	// Bidirectional copy
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		io.Copy(destConn, clientConn)
		halfClose(destConn)
	}()

	go func() {
		defer wg.Done()
		io.Copy(clientConn, destConn)
		halfClose(clientConn)
	}()

	wg.Wait()
}

// hopByHopHeaders are per-connection headers that a proxy must not forward
// end-to-end (RFC 7230 §6.1). Go's transport/server largely compensate, but
// forwarding them can still confuse an upstream; strip them on both legs.
var hopByHopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive",
	"Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// removeHopHeaders strips the standard hop-by-hop headers plus any listed in
// the Connection header, in place.
func removeHopHeaders(h http.Header) {
	for _, f := range h["Connection"] {
		for _, sf := range strings.Split(f, ",") {
			if sf = strings.TrimSpace(sf); sf != "" {
				h.Del(sf)
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

// handleHTTP handles regular HTTP requests (non-CONNECT).
func (t *Tailscale) handleHTTP(w http.ResponseWriter, r *http.Request) {
	// Create a new request to the destination
	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	removeHopHeaders(outReq.Header)

	// Dial through tsnet for tailnet hosts, directly otherwise. The original
	// Host header is left intact so the destination still sees its own name.
	resp, err := t.httpClient.Do(outReq)
	if err != nil {
		log.Printf("[proxy] HTTP %s %s failed: %v", outReq.Method, outReq.URL, err)
		http.Error(w, fmt.Sprintf("request failed: %v", err), http.StatusBadGateway)
		return
	}
	log.Printf("[proxy] HTTP %s %s -> %d", outReq.Method, outReq.URL, resp.StatusCode)
	defer resp.Body.Close()
	removeHopHeaders(resp.Header)

	// Copy response headers
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)

	// Copy response body
	io.Copy(w, resp.Body)
}

// main is empty as this is a library for gomobile.
func main() {}
