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
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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

// WorkerSourceCheck answers, for a target id and an optional second argument
// (the profile's harness kind), why no worker binary could serve a session
// there; nil when one could. It blocks (a bare SSH host is asked its
// platform), so callers run it off the request goroutine.
type WorkerSourceCheck func(targetID string, harness *string) *string

// ServerRequests are the action requests forwarded to the daemon admission
// supervisor.
type ServerRequests struct {
	ActionTx sessionruntime.MpscSender[ControllerRequest]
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
	SnapshotRx     *sessionruntime.WatchReceiver[ViewerSnapshot]
	ConversationRx *sessionruntime.WatchReceiver[core.SnapshotMap[string, client.WebBrowserTranscript]]
	ActionTx       sessionruntime.MpscSender[ControllerRequest]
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
	browser           BrowserSource
	apiToken          string
	loopbackToken     string
	subagent          SubagentBackend
	// preferencesPath is where the remembered fast-start preferences live.
	// Injected rather than resolved from the process environment inside a
	// handler, so the documented API answers from its own state and tests
	// never read the developer's real configuration.
	preferencesPath string
	// workerSourceCheck checks the engine behind each local container target
	// for the launch options route. Tests replace it so the answer does not
	// depend on the engines the test host has.
	workerSourceCheck WorkerSourceCheck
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
	snapshotRx *sessionruntime.WatchReceiver[ViewerSnapshot],
	conversationRx *sessionruntime.WatchReceiver[core.SnapshotMap[string, client.WebBrowserTranscript]],
	requests ServerRequests,
	browser BrowserSource,
) (ServerOptions, error) {
	panic("unported: mj-server/src/server.rs ServerOptions::new")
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
	panic("unported: mj-server/src/server.rs ServerOptions::set_cookie_key")
}

// LoadCookieCredentials loads the signing key and durable logout records off
// the request path (a blocking read and write of the key file).
func (o *ServerOptions) LoadCookieCredentials(ctx context.Context, path string) error {
	panic("unported: mj-server/src/server.rs ServerOptions::load_cookie_credentials")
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

// SetWorkerSourceCheck refuses launches, resumes and moves onto a target the
// check reports as having no worker binary. Without it every target is
// admitted.
func (o *ServerOptions) SetWorkerSourceCheck(check WorkerSourceCheck) { o.workerSourceCheck = check }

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
	panic("unported: mj-server/src/server.rs run_server")
}

// RunServerOnListener serves a reserved socket so readiness and advertised
// ports reflect a real listener. On shutdown it stops accepting, gives
// in-flight requests two seconds (axum_server's graceful shutdown), then
// finishes the image builds unless they were delegated.
func RunServerOnListener(ctx context.Context, options ServerOptions, listener net.Listener) error {
	panic("unported: mj-server/src/server.rs run_server_on_listener")
}
