// Port of mj-daemon/src/server_runtime/phone_actions.rs.

package daemon

import (
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

const maxConcurrentBundleCreations int = 4

const maxConcurrentPreflights int = 4

// How one phone action ended when it did not succeed.
//
// `detail` is the whole error chain and belongs in the daemon log. `refusal`
// and `reason` are written for the caller at the failure boundary. They may
// be published on the session; failures without either use generic guidance.
type phoneActionFailure struct {
	detail  string
	refusal *core.Refusal
	reason  *sessiontypes.LifecycleFailureReason
}

// Rust: `PhoneActionFailure::of`.
func phoneActionFailureOf(errorArg error) phoneActionFailure {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs PhoneActionFailure::of")
}

// A failure with no safe reason to report, such as a task that died
// before the action could say anything about itself.
// Rust: `PhoneActionFailure::internal`.
func phoneActionFailureInternal(detail string) phoneActionFailure {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs PhoneActionFailure::internal")
}

func (p *phoneActionFailure) conversationNotice(action string, actionID uint64) string {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs PhoneActionFailure::conversation_notice")
}

// The answer this failure owes the caller. `reference` identifies the log
// entry that carries `detail`, and is used only when there is no refusal.
func (p *phoneActionFailure) outcome(reference string) server.ActionOutcome {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs PhoneActionFailure::outcome")
}

func nextPhoneActionID() uint64 {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs next_phone_action_id")
}

// Nested in `next_phone_action_id` in Rust.
var nextPhoneActionIDLastID atomic.Uint64

// Identify one action's log entry, so a caller holding a 500 can find the
// daemon-log line that says what actually failed.
func actionReference(actionID uint64) string {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs action_reference")
}

type phoneActionStarted struct {
	actionID  uint64
	sessionID string
	// Registration turned review off because the folder has no Git commits.
	reviewNotice    *string
	capacityWarning *string
	published       *sessionruntime.OneshotSender[sessionruntime.Result[struct{}]]
}

// The phone replies the control loop still owes.
//
// A phone is answered as soon as its action is admitted, because provisioning,
// resume and close run for minutes and a request held open that long dies on a
// mobile network. `new` is the one action whose acceptance means more than
// admission: the phone has no session id until the provisional session is
// published. Correlated submissions wait for relay acceptance, and mode
// changes wait for completion so a follow-up prompt cannot race the change.
// Review starts and resolutions also wait for completion: the review host
// decides whether they apply, and the API promises 202 only once the review
// has opened (or the resolution applied) and 409 with the reason otherwise.
// Their callers show pending content immediately while awaiting this reply.
//
// Rust derives: Default
type pendingActionReplies struct {
	value map[uint64]*sessionruntime.OneshotSender[server.ActionOutcome]
}

func (p *pendingActionReplies) accept(actionID uint64, action server.ControllerAction, reply *sessionruntime.OneshotSender[server.ActionOutcome]) {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs PendingActionReplies::accept")
}

func (p *pendingActionReplies) resolve(actionID uint64, outcome server.ActionOutcome) {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs PendingActionReplies::resolve")
}

// Admission control for one phone action, run before any work starts so the
// answer to the phone never waits on the operation itself. Reports the session
// the action occupies, or the outcome that refuses it.
func admitPhoneAction(action server.ControllerAction, activeSessions map[string]struct{}, actionSessions map[uint64]string, actionCancellations map[uint64]phoneActionControl) (string, bool, error) {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs admit_phone_action")
}

// How often the housekeeping tick runs: hourly, unless the test-only
// environment variable `MJ_PRUNE_TICK_SECONDS` names something shorter.
//
// Test-only: it exists so a live check of the SessionWiki archive job does not
// have to wait an hour, and it is read once per daemon.
func pruneTickInterval() time.Duration {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs prune_tick_interval")
}

// Nested in `prune_tick_interval` in Rust.
var pruneTickIntervalInterval sessionruntime.OnceLock[time.Duration]

func requestDaemonControllerReload(daemonRuntime *RuntimeState, reason string) {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs request_daemon_controller_reload")
}

type phoneActionControl struct {
	cancelled *atomic.Bool
	lifecycle *LifecycleControl
	// The requested lifecycle kind. A Resume can be admitted as a Create.
	kind *lifecycleKind
}

// Rust: `PhoneActionControl::for_action`.
func phoneActionControlForAction(action server.ControllerAction) phoneActionControl {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs PhoneActionControl::for_action")
}

// Preserve a resumable create intent across shutdown, including when
// the daemon chose Create to retry a failed phone Resume.
func (p *phoneActionControl) stopForServerShutdown() {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs PhoneActionControl::stop_for_server_shutdown")
}

func (p *phoneActionControl) requestCancel(cause string) bool {
	panic("unported: mj-daemon/src/server_runtime/phone_actions.rs PhoneActionControl::request_cancel")
}
