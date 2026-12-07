// Port of mj-server/src/server/routes.rs.
//
// The viewer's router: the middleware stack, the viewer routes and the nested
// `/api/v1` router (server_api_routes.go).

package server

import (
	"context"
	"net/http"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// serverState is the state every handler reads. Rust clones it per request
// (every field is an Arc or a cheap copy); Go shares one pointer, and a
// handler that waits on a watch receiver clones that receiver first
// (`state.snapshotRx.Clone()`), because a receiver carries its own seen
// version.
type serverState struct {
	snapshotRx        *sessionruntime.WatchReceiver[ViewerSnapshot]
	browser           BrowserSource
	conversationRx    *sessionruntime.WatchReceiver[core.SnapshotMap[string, client.WebBrowserTranscript]]
	actionTx          sessionruntime.MpscSender[ControllerRequest]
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
}

// handingOff reports whether the shutdown now under way is an automatic
// upgrade handoff: the gate closes only for one, never for an explicit stop. A
// long request the shutdown ends answers so that its client follows the next
// daemon.
func (s *serverState) handingOff() bool {
	panic("unported: mj-server/src/server/routes.rs ServerState::handing_off")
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
	panic("unported: mj-server/src/server/routes.rs codeGuardState::locked_at")
}

func (g *codeGuardState) recordFailureAt(now time.Time) {
	panic("unported: mj-server/src/server/routes.rs codeGuardState::record_failure_at")
}

// codeLockout is the doubling backoff, capped so the owner of a locked-out
// server is never shut out for longer than it takes to notice.
func codeLockout(lockouts uint32) time.Duration {
	panic("unported: mj-server/src/server/routes.rs code_lockout")
}

// routesRouter builds the viewer's router: the static and sign-in routes, with
// the `/api/v1` router nested under them, wrapped in (innermost first)
// namedBodyLimit(maxBodyBytes), a fastest-level response compression layer,
// finalizeStaticETag, securityHeaders and upgradeAdmission, as Rust's
// `Router::layer` calls order them.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/ => GET viewer
//	/login => GET viewer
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
	panic("unported: mj-server/src/server/routes.rs router")
}

// upgradeAdmission rejects new HTTP work after handoff admission closes. An
// open request or unread response does not own the daemon; accepted
// operations hold their own upgrade permits in the server runtime.
func upgradeAdmission(gate *core.Gate) Middleware {
	panic("unported: mj-server/src/server/routes.rs upgrade_admission")
}

// upgradePendingResponse is the refusal a viewer request gets when handoff
// admission is closed. The browser keeps the request and sends it again to the
// next daemon.
func upgradePendingResponse() *Response {
	panic("unported: mj-server/src/server/routes.rs upgrade_pending_response")
}

// requireSession refuses a request that carries no valid viewer cookie, and
// renews the cookie on the response of one that does.
func requireSession(state *serverState, r *http.Request, next Next) (*Response, error) {
	panic("unported: mj-server/src/server/routes.rs require_session")
}
