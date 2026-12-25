// Port of mj-server/src/server/routes.rs.
//
// The viewer's router: the middleware stack, the viewer routes and the nested
// `/api/v1` router (server_api_routes.go).

package server

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// serverState is the state every handler reads. Rust clones it per request
// (every field is an Arc or a cheap copy); Go shares one pointer, and a
// handler that waits on a watch receiver clones that receiver first
// (`state.snapshotRx.Clone()`), because a receiver carries its own seen
// version.
type serverState struct {
	snapshotRx        *async.WatchReceiver[ViewerSnapshot]
	browser           BrowserSource
	conversationRx    *async.WatchReceiver[core.SnapshotMap[string, client.WebBrowserTranscript]]
	actionTx          async.MpscSender[ControllerRequest]
	shutdown          context.Context
	imageBuilds       *ImageBuilds
	viewerCode        string
	loginToken        string
	cookieKey         []byte
	viewerRevocations *viewerRevocations
	sessionTTL        time.Duration
	secureCookie      bool
	codeGuard         *codeGuardCell
	apiToken          string
	loopbackToken     string
	subagent          SubagentBackend
	// preferencesPath is where the remembered fast-start preferences live, so
	// a handler can report the saved default without reading the process
	// environment.
	preferencesPath string
	// workerSourceCheck is why a target has no installable worker binary, if
	// it has none (local container engine checks for the launch options
	// route).
	workerSourceCheck WorkerSourceCheck
	// heldPrompts are the prompts held until startup or lifecycle work lets
	// their session take them.
	heldPrompts *HeldPrompts
	upgradeGate *core.Gate
	// publicationFailureKey is the last browser publication failure reported,
	// keyed by publication and error so reconnecting viewers do not repeat it.
	publicationFailureMu  sync.Mutex
	publicationFailureKey string
}

// handingOff reports whether the shutdown now under way is an automatic
// upgrade handoff: the gate closes only for one, never for an explicit stop. A
// long request the shutdown ends answers so that its client follows the next
// daemon.
func (s *serverState) handingOff() bool {
	return !s.upgradeGate.IsOpen()
}

// codeGuardState is the online-guessing defence for the deliberately small viewer
// code.
//
// Five wrong codes lock the endpoint, and each further lockout lasts twice as
// long as the one before it, up to an hour. The escalation count survives an
// expired lockout, so a script cannot recover its full allowance by waiting; a
// correct code clears the whole history, so one mistyped digit still costs at
// most a single short wait.
type codeGuardState struct {
	failures    uint32
	lockouts    uint32
	lockedUntil *time.Time
}

func (g *codeGuardState) lockedAt(now time.Time) bool {
	if g.lockedUntil == nil {
		return false
	}
	if now.Before(*g.lockedUntil) {
		return true
	}
	// The wait is served: allow a fresh run of attempts, but keep the
	// escalation history that makes the next wait longer.
	g.lockedUntil = nil
	g.failures = 0
	return false
}

func (g *codeGuardState) recordFailureAt(now time.Time) {
	if g.failures < ^uint32(0) {
		g.failures++
	}
	if g.failures < maxCodeFailures {
		return
	}
	g.failures = 0
	if g.lockouts < ^uint32(0) {
		g.lockouts++
	}
	until := now.Add(codeLockout(g.lockouts))
	g.lockedUntil = &until
}

// codeLockout is the doubling backoff, capped so the owner of a locked-out
// server is never shut out for longer than it takes to notice.
func codeLockout(lockouts uint32) time.Duration {
	shift := uint32(0)
	if lockouts > 0 {
		shift = lockouts - 1
	}
	// `1_u32.checked_shl(shift)` is None from a shift of 32, and the
	// multiplier is then u32::MAX.
	multiplier := uint64(^uint32(0))
	if shift < 32 {
		multiplier = uint64(1) << shift
	}
	// The product saturates at the cap: base * multiplier is at least the cap
	// from a multiplier of cap / base.
	if multiplier >= uint64(codeLockoutCap/codeLockoutBase) {
		return codeLockoutCap
	}
	return codeLockoutBase * time.Duration(multiplier)
}

// newServerState is the state a router reads, taken from the options.
func newServerState(options ServerOptions) *serverState {
	return &serverState{
		snapshotRx:        options.SnapshotRx,
		browser:           options.browser,
		conversationRx:    options.ConversationRx,
		actionTx:          options.ActionTx,
		shutdown:          options.Shutdown,
		imageBuilds:       options.ImageBuilds,
		viewerCode:        options.viewerCode,
		loginToken:        options.loginToken,
		cookieKey:         options.cookieKey,
		viewerRevocations: options.viewerRevocations,
		sessionTTL:        options.SessionTTL,
		secureCookie:      options.SecureCookie,
		codeGuard:         options.codeGuard,
		apiToken:          options.apiToken,
		loopbackToken:     options.loopbackToken,
		subagent:          options.subagent,
		preferencesPath:   options.preferencesPath,
		workerSourceCheck: options.workerSourceCheck,
		heldPrompts:       options.heldPrompts,
		upgradeGate:       options.upgradeGate,
	}
}

// routesRouter builds the viewer's router: the static and sign-in routes, with
// the `/api/v1` router nested under them, wrapped in (innermost first)
// namedBodyLimit(maxBodyBytes), a fastest-level response compression layer,
// finalizeStaticETag, securityHeaders and upgradeAdmission, as Rust's
// `Router::layer` calls order them. It returns the http.Handler and the state
// its handlers read.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/ => GET viewer
//	/login => GET viewer
//	/login-terminal => GET login_terminal_viewer
//	/login-terminal.html => GET login_terminal_viewer
//	/assets/{*path} => GET hashed_asset
//	/push-sync.js => GET push_sync_js
//	/manifest.webmanifest => GET manifest
//	/service-worker.js => GET service_worker
//	/icon.svg => GET icon
//	/icon-192.png => GET icon_192
//	/icon-512.png => GET icon_512
//	/maskable-512.png => GET maskable_512
//	/apple-touch-icon.png => GET apple_touch_icon
//	/auth/session => GET session_status, POST create_session, DELETE clear_session
//	/auth/login => GET create_session_from_query
func routesRouter(options ServerOptions) http.Handler {
	state := newServerState(options)
	return limitUnauthenticated(state, routesRoutes(state).Serve(state))
}

// limitUnauthenticated bounds how long a request without a valid credential can
// hold its connection when the peer stops taking part.
//
// The peer has unauthenticatedTimeout to send the body. Refusing the request is
// not enough: net/http reads the rest of a short body before it sends the
// refusal. The peer has keepAliveTimeout to take each piece of the response, so
// a slow download that still moves is not cut off.
//
// A request with a credential can take any time to upload or to stream. It can
// follow one without on the same connection, so it starts without a write
// deadline. (net/http ends the previous request's deadlines too: an HTTP/2
// deadline belongs to one stream, and between HTTP/1.1 requests it clears them.)
//
// Setting a deadline fails only on a connection that is already closed, or for
// a test's recorder, which has none.
func limitUnauthenticated(state *serverState, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		controller := http.NewResponseController(w)
		if hasCredential(state, r.Header) {
			_ = controller.SetWriteDeadline(time.Time{})
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength != 0 {
			_ = controller.SetReadDeadline(time.Now().Add(unauthenticatedTimeout))
		}
		// A response without a body never reaches stallLimitedWriter.Write.
		_ = controller.SetWriteDeadline(time.Now().Add(keepAliveTimeout))
		next.ServeHTTP(&stallLimitedWriter{ResponseWriter: w, controller: controller}, r)
	})
}

// stallLimitedWriter gives the peer keepAliveTimeout to take each piece of the
// response. It has no ReadFrom, so that io.Copy writes through Write.
type stallLimitedWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
}

// stallLimitedPiece is the size of the pieces: a peer that takes less than this
// in keepAliveTimeout, about 180 bytes a second, counts as stalled.
const stallLimitedPiece = 32 << 10

func (w *stallLimitedWriter) Write(p []byte) (int, error) {
	written := 0
	for {
		piece := p[written:min(len(p), written+stallLimitedPiece)]
		_ = w.controller.SetWriteDeadline(time.Now().Add(keepAliveTimeout))
		n, err := w.ResponseWriter.Write(piece)
		written += n
		if err != nil || written == len(p) {
			return written, err
		}
	}
}

// Unwrap lets http.ResponseController reach the connection.
func (w *stallLimitedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// routesRoutes is the route table routesRouter serves, so a test can serve it
// with a state of its own.
func routesRoutes(state *serverState) *Router {
	return NewRouter().
		Route(http.MethodGet, "/", viewer).
		Route(http.MethodGet, "/login", viewer).
		Route(http.MethodGet, "/login-terminal", loginTerminalViewer).
		Route(http.MethodGet, "/login-terminal.html", loginTerminalViewer).
		Route(http.MethodGet, "/assets/{*path}", hashedAsset).
		Route(http.MethodGet, "/push-sync.js", pushSyncJS).
		Route(http.MethodGet, "/manifest.webmanifest", manifest).
		Route(http.MethodGet, "/service-worker.js", serviceWorker).
		Route(http.MethodGet, "/icon.svg", icon).
		Route(http.MethodGet, "/icon-192.png", icon192).
		Route(http.MethodGet, "/icon-512.png", icon512).
		Route(http.MethodGet, "/maskable-512.png", maskable512).
		Route(http.MethodGet, "/apple-touch-icon.png", appleTouchIcon).
		Route(http.MethodGet, "/auth/session", sessionStatus).
		Route(http.MethodPost, "/auth/session", createSession).
		Route(http.MethodDelete, "/auth/session", clearSession).
		Route(http.MethodGet, "/auth/login", createSessionFromQuery).
		Nest("/api/v1", router(state)).
		Layer(namedBodyLimit(maxBodyBytes)).
		Layer(compressionLayer).
		Layer(finalizeStaticETag).
		Layer(securityHeaders).
		Layer(upgradeAdmission(state.upgradeGate)).
		Layer(requestLanguage).
		Layer(requestTraceLayer)
}

// requestTrace is Rust's `http_request` span: the request's method and path,
// and the session its typed body names once a handler has read it.
type requestTrace struct {
	method string
	path   string

	mu        sync.Mutex
	sessionID *string
	waited    time.Duration
}

type requestTraceKey struct{}

// requestTraceLayer is Rust's `request_trace`: it opens the request's span so
// everything inside it, and the failures it logs, carry the request context.
func requestTraceLayer(_ *serverState, r *http.Request, next Next) (*Response, error) {
	trace := &requestTrace{method: r.Method, path: r.URL.EscapedPath()}
	started := time.Now()
	response := next(r.WithContext(context.WithValue(r.Context(), requestTraceKey{}, trace)))
	logRequest(trace, response.Status, time.Since(started))
	return response, nil
}

// slowRequest is how long a request takes to be answered before it is logged
// at Info, as slowWrite does for database writes (internal/store).
const slowRequest = 250 * time.Millisecond

// logRequest is the one line a request leaves in the daemon log: method, path,
// status and active time to the response (to its headers, for a streamed body).
// wall_duration_ms includes time deliberately spent waiting for changes.
// The path holds identifiers only; the query and body, which can carry
// prompts and file text, are not logged. The viewer and the terminal poll this
// API continuously, so every request is logged at Debug and only a slow one at
// Info. A handler that fails internally is already logged at Warn
// (logInternalFailure).
func logRequest(trace *requestTrace, status int, took time.Duration) {
	wall := took
	attributes := []any{"method", trace.method, "path", trace.path, "status", status}
	trace.mu.Lock()
	if trace.sessionID != nil {
		attributes = append(attributes, "session_id", *trace.sessionID)
	}
	waited := trace.waited
	trace.mu.Unlock()
	took -= waited
	attributes = append(attributes, "duration_ms", took.Milliseconds(), "wall_duration_ms", wall.Milliseconds())
	if took >= slowRequest {
		slog.Info("slow HTTP API request", attributes...)
	} else {
		slog.Debug("HTTP API request", attributes...)
	}
}

// RecordRequestWait records time spent waiting for an expected change.
func RecordRequestWait(ctx context.Context, duration time.Duration) {
	trace, ok := ctx.Value(requestTraceKey{}).(*requestTrace)
	if !ok {
		return
	}
	trace.mu.Lock()
	trace.waited += duration
	trace.mu.Unlock()
}

// recordRequestSession is Rust's `record_request_session`: a handler that has
// read a typed body names the request's session for the failures it logs.
func recordRequestSession(ctx context.Context, sessionID string) {
	trace, ok := ctx.Value(requestTraceKey{}).(*requestTrace)
	if !ok {
		return
	}
	trace.mu.Lock()
	trace.sessionID = &sessionID
	trace.mu.Unlock()
}

// logInternalFailure is the WARN Rust's `ApiFailure::internal` writes inside
// the request's span: the span's method, path and (when recorded) session ID
// are attributes of the record.
func logInternalFailure(ctx context.Context, status int, message string) {
	attrs := []any{"status", status, "error", message}
	if ctx == nil {
		slog.Warn("HTTP API internal error", attrs...)
		return
	}
	if trace, ok := ctx.Value(requestTraceKey{}).(*requestTrace); ok {
		trace.mu.Lock()
		sessionID := trace.sessionID
		trace.mu.Unlock()
		attrs = append(attrs, "method", trace.method, "path", trace.path)
		if sessionID != nil {
			attrs = append(attrs, "session_id", *sessionID)
		}
	}
	slog.Warn("HTTP API internal error", attrs...)
}

// upgradeAdmission rejects new HTTP work after handoff admission closes. An
// open request or unread response does not own the daemon; accepted
// operations hold their own upgrade permits in the server runtime.
func upgradeAdmission(gate *core.Gate) Middleware {
	return func(_ *serverState, r *http.Request, next Next) (*Response, error) {
		if !gate.IsOpen() {
			return upgradePendingResponse(), nil
		}
		return next(r), nil
	}
}

// upgradePendingResponse is the refusal a viewer request gets when handoff
// admission is closed. The browser keeps the request and sends it again to the
// next daemon.
func upgradePendingResponse() *Response {
	response := TextResponse(http.StatusServiceUnavailable, "Mjolnir is completing an upgrade")
	response.Header.Set("Retry-After", "1")
	response.Header.Set(UpgradeHeader, "pending")
	return response
}

// requireSession refuses a request that carries no valid viewer cookie, and
// renews the cookie on the response of one that does.
func requireSession(state *serverState, r *http.Request, next Next) (*Response, error) {
	cookie, err := authenticatedViewer(state, r.Header)
	if err != nil {
		return nil, err
	}
	response := next(r)
	if err := renewViewerResponse(state, &cookie, response); err != nil {
		return nil, err
	}
	return response, nil
}
