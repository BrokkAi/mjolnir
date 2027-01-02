// Port of mj-server/src/server.rs.
//
// Daemon-owned, phone-oriented control surface for Hel.
//
// The server deliberately owns no controller business logic. It publishes a
// redacted projection of controller state and forwards validated, typed
// actions through a channel supplied by the controller.
//
// Rust re-exports from here (`pub use api::{ApiFailure, ..}`, the
// `mj_client::web` types, `ResumeQueueDisposition`, `mj_targets::signing_key`'s
// cookie key helpers, `ViewerLifecycleCategory`): Go has one package, so the
// api items are in it already and the others are used from their owning
// packages.

package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// UpgradeHeader is the header, valued `pending`, that marks a 503 as "this
// daemon is being replaced by an automatic upgrade; ask the next one". The
// request was not accepted, or was a read the shutdown ended, so asking
// again repeats nothing.
const UpgradeHeader = "x-mj-upgrade"

// CookieName is the viewer session cookie's name.
const CookieName = "hel_viewer_session"

const (
	defaultSessionTTL   = 30 * 24 * time.Hour
	ephemeralSessionTTL = 24 * time.Hour
	maxBodyBytes        = 128 * 1024
	maxCodeFailures     = uint32(5)
	codeLockoutBase     = 30 * time.Second
	codeLockoutCap      = time.Hour
	maxTitleChars       = 120
	// maxPromptTextBodyBytes is the largest body of an API request that
	// carries prompt or message text: the ordinary allowance plus the largest
	// prompt the worker's relay accepts (core.RelayCommandByteBudget, measured
	// as serde_json writes it). JSON lets a client spell any character as a
	// `\u` escape, six bytes for a one-byte ASCII character, so a client's
	// body can be six times what serde_json writes. Any prompt the worker
	// could take therefore reaches the validator, and one it could not is
	// refused with the validator's reason rather than a bare 413 (#1556).
	maxPromptTextBodyBytes = maxBodyBytes + 6*core.RelayCommandByteBudget
	// maxDirtyAcknowledgements is how many repositories one dirty-worktree
	// acknowledgement may name. A bundle with more repositories than this
	// than has bigger problems than the phone.
	maxDirtyAcknowledgements = 32
	// maxDraftBytes is the largest draft a phone may store: as large as the
	// largest prompt the worker's relay takes, so any prompt being composed
	// can be saved (#1556). The bound exists so one viewer cannot fill the
	// daemon's database with text it never sent.
	maxDraftBytes = core.RelayCommandByteBudget
	// maxShellCommandChars is the longest shell command a phone may run,
	// unchanged by #1556.
	maxShellCommandChars = 64 * 1024
	// MaxHistoryMatches is how many prompt-history matches one search
	// returns. Public because the controller loop performs the search and
	// must use the same bound the phone was promised.
	MaxHistoryMatches = 40
	// maxPromptBodyBytes: image prompts need far more room than any other
	// phone request. Browser uploads are base64-encoded, so two ordinary
	// photographs already exceed the general body limit even when each one
	// fits it. The larger bound therefore stays scoped to the action route
	// that carries prompts.
	maxPromptBodyBytes = 32 * 1024 * 1024
	// maxAttachmentUploadBytes: a browser uploads one source image at a time.
	// The image optimizer has its own decoded-allocation bound; this is the
	// HTTP envelope bound before that work starts.
	maxAttachmentUploadBytes = 64 * 1024 * 1024
	// MaxPromptImages: keep this in sync with the prompt admission bound and
	// the browser composer.
	MaxPromptImages = core.MaxImages
)

// DefaultSessionTTL is how long stored viewer state outlives its last use.
//
// It matches the session cookie's own lifetime: state keyed to an identity
// that can no longer authenticate has nothing left to belong to.
func DefaultSessionTTL() time.Duration { return defaultSessionTTL }

// WorkerSourceCheck reports why a target cannot supply a worker for a bundle.
// The check may probe a bare SSH host, so callers
// run it off the request goroutine.
type WorkerSourceCheck func(targetID, bundleID string) error

// ServerRequests are the action requests forwarded to the daemon admission
// supervisor.
type ServerRequests struct {
	ActionTx async.MpscSender[ControllerRequest]
}

// ServerOptions are the options for the daemon's phone service.
//
// NewServerOptions generates both the six-digit viewer code and an ephemeral
// cookie key. A caller that wants cookies to survive server restarts loads
// its key and logout records with LoadCookieCredentials. SetCookieKey
// installs a key for callers managing storage themselves. The key and viewer
// code are intentionally omitted from the String output. Copy a ServerOptions
// by value as Rust clones it: every shared field is a handle.
type ServerOptions struct {
	Bind           netip.AddrPort
	SnapshotRx     *async.WatchReceiver[ViewerSnapshot]
	ConversationRx *async.WatchReceiver[core.SnapshotMap[string, client.WebBrowserTranscript]]
	ActionTx       async.MpscSender[ControllerRequest]
	// Shutdown ends the server when it is cancelled; ShutdownCancel is the
	// cancel function of the context a daemon keeps (Rust's token clone).
	Shutdown       context.Context
	ShutdownCancel context.CancelFunc
	ImageBuilds    *ImageBuilds
	// finishImageBuildsOnStop is cleared by DelegateImageBuildShutdown.
	finishImageBuildsOnStop bool
	SessionTTL              time.Duration
	// SecureCookie: keep this enabled for direct HTTPS or an HTTPS reverse
	// proxy. It may be disabled only for an explicitly trusted HTTP
	// development endpoint.
	SecureCookie      bool
	tlsConfig         *tls.Config
	viewerCode        string
	loginToken        string
	cookieKey         []byte
	viewerRevocations *viewerRevocations
	codeGuard         *codeGuardCell
	heldPrompts       *HeldPrompts
	creating          *sync.Map // shared by the viewer and loopback listeners
	browser           BrowserSource
	apiToken          string
	loopbackToken     string
	subagent          SubagentBackend
	// preferencesPath is where the remembered fast-start preferences live.
	// Injected rather than resolved from the process environment inside a
	// handler, so the documented API answers from its own state and tests
	// never read the developer's real configuration.
	preferencesPath string
	prepareLaunch   func(context.Context, *serverState) (SessionLaunch, error)
	// upgradeGate is the daemon's upgrade admission. A closed gate refuses
	// new requests, and tells the long requests a shutdown ends that the
	// daemon is being replaced, so their clients follow it. Tests give the
	// server its own.
	upgradeGate *core.Gate
}

// codeGuardCell is Rust's `Arc<Mutex<codeGuardState>>`.
type codeGuardCell struct {
	mu    sync.Mutex
	guard codeGuardState
}

// NewServerOptions is `ServerOptions::new`: a fresh viewer code, an
// ephemeral cookie key, the process upgrade gate (core.UpgradeGate) and the
// preferences path the daemon's `mj go` workflow saves to.
func NewServerOptions(
	bind netip.AddrPort,
	snapshotRx *async.WatchReceiver[ViewerSnapshot],
	conversationRx *async.WatchReceiver[core.SnapshotMap[string, client.WebBrowserTranscript]],
	requests ServerRequests,
	browser BrowserSource,
) (ServerOptions, error) {
	generated, err := targets.GenerateCookieKey()
	if err != nil {
		return ServerOptions{}, err
	}
	cookieKey := generated[:]
	viewerCode, err := generateViewerCode()
	if err != nil {
		return ServerOptions{}, err
	}
	shutdown, shutdownCancel := context.WithCancel(context.Background())
	return ServerOptions{
		Bind:                    bind,
		SnapshotRx:              snapshotRx,
		ConversationRx:          conversationRx,
		ActionTx:                requests.ActionTx,
		Shutdown:                shutdown,
		ShutdownCancel:          shutdownCancel,
		ImageBuilds:             NewImageBuilds(),
		finishImageBuildsOnStop: true,
		SessionTTL:              defaultSessionTTL,
		SecureCookie:            true,
		viewerCode:              viewerCode,
		loginToken:              deriveLoginToken(cookieKey),
		cookieKey:               cookieKey,
		viewerRevocations:       &viewerRevocations{},
		codeGuard:               &codeGuardCell{},
		heldPrompts:             NewHeldPrompts(),
		creating:                &sync.Map{},
		browser:                 browser,
		// An empty token authenticates nothing: the daemon installs the
		// persisted one, and a server without it serves the viewer only.
		apiToken:        "",
		loopbackToken:   "",
		subagent:        nil,
		preferencesPath: core.GoPreferencesPath(),
		upgradeGate:     core.UpgradeGate(),
	}, nil
}

// ViewerCode is the six-digit code a phone types to sign in.
func (o *ServerOptions) ViewerCode() string { return o.viewerCode }

// LoginToken is the stable credential QR login URLs carry.
func (o *ServerOptions) LoginToken() string { return o.loginToken }

// SetTLSConfig serves HTTPS directly using the supplied configuration. Hel's
// CLI can load its persisted certificate (including a Tailscale-issued
// certificate) and pass it here without coupling this module to disk.
func (o *ServerOptions) SetTLSConfig(config *tls.Config) {
	o.tlsConfig = config
	o.SecureCookie = true
}

// SetCookieKey installs a persisted signing key. Rotating this value signs
// every phone out and revokes QR login URLs. This does not load durable
// logout records; use LoadCookieCredentials for the daemon's persisted
// credentials.
func (o *ServerOptions) SetCookieKey(key []byte) error {
	if len(key) < targets.CookieKeyBytes {
		return fmt.Errorf("cookie signing key must be at least %d bytes", targets.CookieKeyBytes)
	}
	o.loginToken = deriveLoginToken(key)
	o.cookieKey = key
	return nil
}

// LoadCookieCredentials loads the signing key and durable logout records off
// the request path (a blocking read and write of the key file).
func (o *ServerOptions) LoadCookieCredentials(ctx context.Context, path string) error {
	type credentials struct {
		key         []byte
		revocations *viewerRevocations
		err         error
	}
	loaded := make(chan credentials, 1)
	go func() {
		key, err := targets.LoadOrCreateCookieKey(path)
		if err != nil {
			loaded <- credentials{err: err}
			return
		}
		besideKey := filepath.Dir(path)
		revocations, err := loadViewerRevocations(core.DataLayoutAt(besideKey).PhoneCookieRevocations())
		loaded <- credentials{key: key, revocations: revocations, err: err}
	}()
	select {
	case result := <-loaded:
		if result.err != nil {
			return result.err
		}
		if err := o.SetCookieKey(result.key); err != nil {
			return err
		}
		o.viewerRevocations = result.revocations
		return nil
	case <-ctx.Done():
		return fmt.Errorf("load viewer credentials task: %w", ctx.Err())
	}
}

// DelegateImageBuildShutdown: the shared control loop will finish image
// builds when it shuts down.
func (o *ServerOptions) DelegateImageBuildShutdown() { o.finishImageBuildsOnStop = false }

// SetLoopbackToken installs the credential the daemon's own terminal clients
// present on the terminal operation routes.
func (o *ServerOptions) SetLoopbackToken(token string) { o.loopbackToken = token }

// SetAPIToken installs the persisted bearer token for the `/api/v1` routes.
// Rotating it revokes every client that still holds the old one.
func (o *ServerOptions) SetAPIToken(token string) { o.apiToken = token }

// SetSubagentBackend installs the daemon-side backend the `/api/v1` routes
// drive sessions through. Without it those routes answer 503.
func (o *ServerOptions) SetSubagentBackend(backend SubagentBackend) { o.subagent = backend }

// SessionLaunch binds selection, validation and registration to one config.
type SessionLaunch struct {
	Config            *core.Config
	View              *ViewerSnapshot
	Backend           SubagentBackend
	HostLimits        func(string) *core.HostContainerSize
	WorkerSourceCheck WorkerSourceCheck
}

func (o *ServerOptions) SetLaunchSource(source func(context.Context) (SessionLaunch, error)) {
	o.prepareLaunch = func(ctx context.Context, _ *serverState) (SessionLaunch, error) { return source(ctx) }
}

func (state *serverState) sessionLaunch(ctx context.Context) (SessionLaunch, error) {
	if state.prepareLaunch == nil {
		return SessionLaunch{}, apiErrorControllerUnavailable()
	}
	launch, err := state.prepareLaunch(ctx, state)
	if err == nil {
		return launch, nil
	}
	if public, ok := errors.AsType[*apiError](err); ok {
		return SessionLaunch{}, public
	}
	// ConfigLoadRefusal includes the file path and parser diagnostics.
	slog.Error("could not prepare session launch", "error", err)
	if _, ok := core.RefusalOf(err); ok {
		return SessionLaunch{}, ApiFailureConflictf("Could not read the saved configuration.")
	}
	return SessionLaunch{}, apiErrorControllerUnavailable()
}

// SetPreferencesPath reads the remembered default from a specific
// preferences file instead of the user's own. Tests point this at a
// temporary path.
func (o *ServerOptions) SetPreferencesPath(path string) { o.preferencesPath = path }

// RunServer runs the phone server until its shutdown context is cancelled.
//
// This binds only the requested listener. It does not daemonize, provision a
// target, or keep sessions alive: controller availability is required, just
// like MJ's explicit remote-viewer model.
func RunServer(ctx context.Context, options ServerOptions) error {
	listener, err := net.Listen("tcp", options.Bind.String())
	if err != nil {
		return fmt.Errorf("bind web viewer to %s: %w", options.Bind, err)
	}
	return RunServerOnListener(ctx, options, listener)
}

const (
	// headerTimeout is how long a peer has for its TLS handshake and for the
	// headers of a request it has started. It is what net/http gives a client
	// to send its HTTP/2 preface.
	headerTimeout = 10 * time.Second
	// strangerTimeout is how long a connection that has shown no valid
	// credential may go without a byte in either direction. It is twice the 90
	// seconds after which Go's HTTP transport, and so `mj`, drops an idle
	// connection itself: the client closes first, and never sends a request on
	// a connection that the daemon is closing.
	strangerTimeout = 2 * 90 * time.Second
)

// strangerListener closes connections that show no credential and fall silent.
// The peer can be anything that reaches the port, such as another container on
// the daemon's network, and silent ones would use up the daemon's file
// descriptors (#2606).
//
// One guard on the socket covers every way to fall silent: a body that is never
// sent, a response that is never read, an HTTP/2 window that is never opened,
// and requests that net/http answers without calling the handler. net/http's own
// timeouts cover some of them each, and also apply to authenticated requests.
type strangerListener struct{ net.Listener }

func (l strangerListener) Accept() (net.Conn, error) {
	connection, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	guarded := &strangerConn{Conn: connection, moved: time.Now()}
	guarded.mu.Lock() // expire reads the timer.
	defer guarded.mu.Unlock()
	guarded.silence = time.AfterFunc(strangerTimeout, guarded.expire)
	return guarded, nil
}

// strangerConn is one such connection, until a request on it has a credential.
type strangerConn struct {
	net.Conn
	// mu orders the events that decide what happens to the connection: a byte
	// moves, a credential arrives, the timer fires.
	mu sync.Mutex
	// settled is set once the guard has nothing left to decide, because the peer
	// is known or the connection is closed. Read and Write load it without mu,
	// and then use the socket directly.
	settled atomic.Bool
	moved   time.Time // when a byte last went either way
	silence *time.Timer
}

// expire runs when the timer fires, and closes the connection if it has been
// silent for the whole limit. Otherwise it waits for the rest of the limit:
// bytes do not reset the timer.
func (c *strangerConn) expire() {
	if c.silent() {
		_ = c.Conn.Close()
	}
}

// silent decides whether the connection must close now.
func (c *strangerConn) silent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Stopping the timer does not recall a call that has already started.
	if c.settled.Load() {
		return false
	}
	if remaining := strangerTimeout - time.Since(c.moved); remaining > 0 {
		c.silence.Reset(remaining)
		return false
	}
	c.settled.Store(true)
	return true
}

// count records that n bytes went either way.
func (c *strangerConn) count(n int) {
	if n == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.moved = time.Now()
}

// recognize ends the limit for good. Later requests are still authenticated one
// by one; only the connection may now stay silent.
func (c *strangerConn) recognize() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settled.Store(true)
	c.silence.Stop()
}

func (c *strangerConn) Read(p []byte) (int, error) {
	if c.settled.Load() {
		return c.Conn.Read(p)
	}
	n, err := c.Conn.Read(p)
	c.count(n)
	return n, err
}

// Write goes in small pieces, so that a peer on a slow link shows progress.
func (c *strangerConn) Write(p []byte) (int, error) {
	if c.settled.Load() {
		return c.Conn.Write(p)
	}
	written := 0
	for {
		n, err := c.Conn.Write(p[written:min(len(p), written+4<<10)])
		written += n
		c.count(n)
		if err != nil || written == len(p) {
			return written, err
		}
	}
}

func (c *strangerConn) Close() error {
	c.recognize()
	return c.Conn.Close()
}

// CloseWrite is what net/http uses to let a refusal arrive before it closes.
func (c *strangerConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return errors.ErrUnsupported
}

type strangerConnKey struct{}

// strangerContext lets a handler reach its request's connection.
func strangerContext(ctx context.Context, connection net.Conn) context.Context {
	if secure, ok := connection.(*tls.Conn); ok {
		connection = secure.NetConn()
	}
	return context.WithValue(ctx, strangerConnKey{}, connection)
}

// RunServerOnListener serves a reserved socket so readiness and advertised
// ports reflect a real listener. On shutdown it stops accepting, gives
// in-flight requests two seconds (axum_server's graceful shutdown), then
// finishes the image builds unless they were delegated.
func RunServerOnListener(ctx context.Context, options ServerOptions, listener net.Listener) error {
	bind := listener.Addr().String()
	listener = strangerListener{listener}
	shutdown := options.Shutdown
	if shutdown == nil {
		shutdown = context.Background()
	}
	tlsConfig := options.tlsConfig
	var imageBuilds *ImageBuilds
	if options.finishImageBuildsOnStop {
		imageBuilds = options.ImageBuilds
	}
	viewerCode := options.viewerCode
	app := routesRouter(options)
	core.DiagnosticStdout("Mjolnir viewer code: %s", viewerCode)

	server := &http.Server{
		Handler: app,
		// ReadTimeout and WriteTimeout would end uploads and event streams.
		ReadHeaderTimeout: headerTimeout,
		ConnContext:       strangerContext,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	if tlsConfig != nil {
		server.TLSConfig = tlsConfig.Clone()
	} else {
		// Plain HTTP serves HTTP/1.1 and HTTP/2 with prior knowledge, as the
		// Rust server's auto-negotiating connection builder does.
		server.Protocols = new(http.Protocols)
		server.Protocols.SetHTTP1(true)
		server.Protocols.SetUnencryptedHTTP2(true)
	}
	served := make(chan error, 1)
	go func() {
		if tlsConfig != nil {
			// The certificate comes from TLSConfig, not from files.
			served <- server.ServeTLS(listener, "", "")
		} else {
			served <- server.Serve(listener)
		}
	}()

	var result error
	select {
	case err := <-served:
		result = err
	case <-shutdown.Done():
		result = gracefulStop(server, served)
	case <-ctx.Done():
		result = gracefulStop(server, served)
	}
	if result != nil && !errors.Is(result, http.ErrServerClosed) {
		result = fmt.Errorf("serve web viewer on %s: %w", bind, result)
	} else {
		result = nil
	}
	if imageBuilds != nil {
		imageBuilds.Finish(context.WithoutCancel(ctx))
	}
	return result
}

// gracefulStop is axum_server's `graceful_shutdown(Some(2s))`: the listener
// closes at once, requests in flight get two seconds, then their connections
// are dropped. It returns what Serve returned.
func gracefulStop(server *http.Server, served <-chan error) error {
	grace, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := server.Shutdown(grace); err != nil {
		if closeErr := server.Close(); closeErr != nil {
			slog.Warn("close web viewer connections", "error", closeErr)
		}
	}
	return <-served
}
