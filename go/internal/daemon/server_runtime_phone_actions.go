// Port of mj-daemon/src/server_runtime/phone_actions.rs.

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const maxConcurrentBundleCreations int = 4

const maxConcurrentPreflights int = 4

// How one phone action ended when it did not succeed.
//
// The session records the whole error chain in detail. A refusal gives
// the caller specific guidance. Only an ERROR from the lifecycle can
// supply a reference in place of the phone's own.
type phoneActionFailure struct {
	unavailable     *l10n.Message
	cause           error
	detail          string
	refusal         *core.Refusal
	loggedReference string
}

// Rust: `PhoneActionFailure::of`.
func phoneActionFailureOf(errorArg error) phoneActionFailure {
	failure := phoneActionFailure{cause: errorArg, detail: errorChainText(errorArg)}
	var selection *sessionruntime.GithubBundleSelectionError
	if worded, ok := errorArg.(l10n.Worded); ok && errors.As(errorArg, &selection) && selection.Kind == sessionruntime.GithubBundleSelectionErrorKindProvider {
		words := worded.Words()
		failure.unavailable = &words
		return failure
	}
	if rebuilt, ok := errors.AsType[*rebuiltLifecycleFailure](errorArg); ok {
		failure.loggedReference = rebuilt.loggedReference
		if rebuilt.loggedReference == "" && rebuilt.viewerRefusal != nil {
			failure.refusal = rebuilt.viewerRefusal
			return failure
		}
	} else if logged, ok := errors.AsType[*lifecycleLoggedError](errorArg); ok && logged.reference != "" {
		failure.loggedReference = logged.reference
	}
	if created, ok := errors.AsType[store.CreateEndFailed](errorArg); ok {
		// The store reports current session state. Its diagnostic belongs
		// in the launch alert, not in the HTTP refusal.
		refusal := core.RefusalPreconditionf("The session could not start.")
		if created.Missing {
			refusal = core.RefusalPreconditionf("That session no longer exists.")
		} else if created.FailedLaunch {
			refusal = refusal.WithCode(core.CreateRecordKeptCode)
		}
		failure.refusal = &refusal
	} else if refusal, ok := server.ExpectedFailureRefusal(errorArg); ok {
		failure.refusal = &refusal
	}
	return failure
}

func (p *phoneActionFailure) log(actionID uint64, sessionID *string) {
	if p.unavailable != nil || p.refusal != nil || p.loggedReference != "" {
		return
	}
	cause := p.cause
	if rebuilt, ok := errors.AsType[*rebuiltLifecycleFailure](cause); ok {
		cause = rebuilt.logError()
	}
	attributes := []any{"action_id", actionID, "reference", actionReference(actionID), "error", cause}
	if sessionID != nil {
		attributes = append(attributes, "session_id", *sessionID)
	}
	slog.Error("phone action failed", attributes...)
}

// phoneNoticeAction is an action whose failure the conversation records.
type phoneNoticeAction int

const (
	phoneNoticeNone phoneNoticeAction = iota
	phoneNoticeConfigurationChange
	phoneNoticeCancellation
	phoneNoticeShellCancellation
	phoneNoticeQueuedPromptRemoval
	phoneNoticeAnswer
)

// conversationNotice is the line a failed action leaves in its session's
// conversation. Each action and each way of failing is a whole sentence, so a
// translation can reorder it; the refusal's own sentence is an argument, worded
// with it.
func (p *phoneActionFailure) conversationNotice(action phoneNoticeAction, actionID uint64) l10n.Message {
	if p.refusal != nil {
		// The refusal's own sentence is worded with the notice that reports
		// it; a refusal made from plain text has no words and stays as written.
		var detail any = p.refusal.Message()
		if words := p.refusal.Words(); !words.IsZero() {
			detail = words
		}
		switch action {
		case phoneNoticeConfigurationChange:
			return l10n.Msg("Configuration change failed: %s", detail)
		case phoneNoticeCancellation:
			return l10n.Msg("Cancellation failed: %s", detail)
		case phoneNoticeShellCancellation:
			return l10n.Msg("Shell cancellation failed: %s", detail)
		case phoneNoticeQueuedPromptRemoval:
			return l10n.Msg("Queued prompt removal failed: %s", detail)
		case phoneNoticeAnswer:
			return l10n.Msg("Answer failed: %s", detail)
		case phoneNoticeNone:
			// An action that records no notice.
		}
		return l10n.Message{}
	}
	reference := cmp.Or(p.loggedReference, actionReference(actionID))
	switch action {
	case phoneNoticeConfigurationChange:
		return l10n.Msg("Configuration change failed: see daemon log reference %s", reference)
	case phoneNoticeCancellation:
		return l10n.Msg("Cancellation failed: see daemon log reference %s", reference)
	case phoneNoticeShellCancellation:
		return l10n.Msg("Shell cancellation failed: see daemon log reference %s", reference)
	case phoneNoticeQueuedPromptRemoval:
		return l10n.Msg("Queued prompt removal failed: see daemon log reference %s", reference)
	case phoneNoticeAnswer:
		return l10n.Msg("Answer failed: see daemon log reference %s", reference)
	case phoneNoticeNone:
		// An action that records no notice.
	}
	return l10n.Message{}
}

// The answer this failure owes the caller. `reference` identifies the log
// entry that carries `detail`, and is used only when there is no refusal.
func (p *phoneActionFailure) outcome(reference string) server.ActionOutcome {
	if p.unavailable != nil {
		return server.ActionOutcomeUnavailable{Words: *p.unavailable}
	}
	if p.refusal != nil {
		return server.ActionOutcomeRefused{Refusal: *p.refusal}
	}
	return server.ActionOutcomeFailed{Reference: cmp.Or(p.loggedReference, reference)}
}

func nextPhoneActionID() uint64 {
	// The counter wraps, as Rust's `wrapping_add` does.
	return nextPhoneActionIDLastID.Add(1)
}

// Nested in `next_phone_action_id` in Rust.
var nextPhoneActionIDLastID atomic.Uint64

// Identify one action's log entry, so a caller holding a 500 can find the
// daemon-log line that says what actually failed.
func actionReference(actionID uint64) string {
	return fmt.Sprintf("%d-%d", os.Getpid(), actionID)
}

type phoneActionStarted struct {
	actionID  uint64
	sessionID string
	// Registration turned review off for this session; the request that
	// asked for it words why.
	reviewNotice *l10n.Message
	// createNotices are the delegation, container-size and oracle notices
	// creation reported, worded the same way.
	createNotices []l10n.Message
	published     *async.OneshotSender[async.Result[struct{}]]
}

// The phone replies the control loop still owes.
//
// A phone is answered as soon as its action is admitted, because provisioning,
// resume and close run for minutes and a request held open that long dies on a
// mobile network. `new` is the one action whose acceptance means more than
// admission: the phone has no session id until the provisional session is
// published. Prompts and shell commands wait for relay acceptance, with or
// without a command id: until then a wake they need can still end with the
// handoff refusal, and a client told "accepted" would never send them again.
// Mode changes wait for completion so a follow-up prompt cannot race the change.
// Review starts and resolutions also wait for completion: the review host
// decides whether they apply, and the API promises 202 only once the review
// has opened (or the resolution applied) and 409 with the reason otherwise.
// Their callers show pending content immediately while awaiting this reply.
//
// Each pending reply keeps a handle on its action's handoff admission until it
// is sent: the action releases its own when it ends, before this loop answers,
// and a handoff that closed in between would stop the loop with the client
// still waiting (#2560).
//
// Rust derives: Default
type pendingActionReplies struct {
	value map[uint64]pendingActionReply
}

type pendingActionReply struct {
	reply     *async.OneshotSender[server.ActionOutcome]
	admission *core.UpgradeWork
}

func (p *pendingActionReplies) accept(actionID uint64, action server.ControllerAction, reply *async.OneshotSender[server.ActionOutcome], admission *core.UpgradeWork) {
	waits := false
	switch action.(type) {
	case server.ControllerActionNew, server.ControllerActionSetPlanMode, server.ControllerActionStartReview,
		server.ControllerActionPrompt, server.ControllerActionRunShell:
		waits = true
	default:
	}
	if waits {
		if p.value == nil {
			p.value = map[uint64]pendingActionReply{}
		}
		p.value[actionID] = pendingActionReply{reply: reply, admission: cloneUpgradeWork(admission)}
		return
	}
	if !reply.Send(server.AcceptedOutcome()) {
		slog.Debug("phone action acceptance reply dropped after client disconnect", "action_id", actionID)
	}
}

func (p *pendingActionReplies) resolve(actionID uint64, outcome server.ActionOutcome) {
	pending, ok := p.value[actionID]
	if !ok {
		return
	}
	delete(p.value, actionID)
	if !pending.reply.Send(outcome) {
		slog.Debug("phone action completion reply dropped after client disconnect", "action_id", actionID)
	}
	pending.admission.Release()
}

// releaseAll gives up the replies the loop still owes when it stops, and the
// admission each held.
func (p *pendingActionReplies) releaseAll() {
	for actionID, pending := range p.value {
		delete(p.value, actionID)
		pending.reply.Drop()
		pending.admission.Release()
	}
}

// The loop chooses the target, including the fallback to the current phone
// action. It must stay free to answer other actions and release their holds
// while a cancelled Restart waits for handoff (#2762).
func (r *RuntimeState) cancelPhoneAction(ctx context.Context, id string, reply *async.OneshotSender[server.ActionOutcome], sessions map[uint64]string, controls map[uint64]phoneActionControl) {
	cancelled, cancel, err := r.requestLifecycleOrDormantMoveCancel(ctx, id)
	if err == nil && cancelled == cancelLifecycleOutcomeNotRunning && requestPhoneActionCancellation(id, sessions, controls) {
		cancelled = cancelLifecycleOutcomeCancelledActive
	}
	answer := func(err error) {
		var outcome server.ActionOutcome = server.AcceptedOutcome()
		if err != nil {
			outcome = server.ActionOutcomeRefused{Refusal: core.RefusalPrecondition(errorChainText(err))}
		} else if cancelled == cancelLifecycleOutcomeNotRunning {
			outcome = server.ActionOutcomeNotCancellable{}
		}
		if !reply.Send(outcome) {
			slog.Debug("phone cancellation reply dropped after client disconnect", "session_id", id)
		}
	}
	if cancel == nil {
		answer(err)
		return
	}
	// Keep the durable write's admission through the reply. A result
	// wait has no hold to transfer.
	hold := cancel.hold
	cancel.hold = nil
	goLogged("web lifecycle cancellation", func() {
		defer hold.Release()
		defer reply.Drop()
		answer(r.persistLifecycleCancellation(context.WithoutCancel(ctx), id, cancel))
	})
}

// Admission control for one phone action, run before any work starts so the
// answer to the phone never waits on the operation itself. Reports the session
// the action occupies, or the outcome that refuses it.
//
// Rust's `Err(ActionOutcome)` is the third result: nil admits the action. The
// declaration returned an `error`, which an outcome is not.
func admitPhoneAction(action server.ControllerAction, activeSessions map[string]struct{}, actionSessions map[uint64]string, actionCancellations map[uint64]phoneActionControl) (string, bool, server.ActionOutcome) {
	if upgrade, ok := action.(server.ControllerActionUpgradeContainer); ok && upgrade.Request.Selection.Settings != nil {
		// The upgrade owner must be able to join a retry as soon as it has acknowledged it.
		return "", false, nil
	}
	closing := false
	switch action.(type) {
	case server.ControllerActionSuspend, server.ControllerActionDestroy:
		closing = true
	default:
	}
	sessionID, hasSession := controllerActionSessionID(action)
	if hasSession {
		_, alreadyActive := activeSessions[sessionID]
		activeSessions[sessionID] = struct{}{}
		if alreadyActive && !closing {
			// Let Interrupt All reach independent workers during a Move. A
			// second Interrupt All must wait: two raw cancellations could span
			// the end of the old turn and interrupt its queued successor.
			var active []uint64
			for id, owner := range actionSessions {
				if owner == sessionID {
					active = append(active, id)
				}
			}
			slices.Sort(active)
			_, interruptAll := action.(server.ControllerActionInterruptAll)
			moveOnly := false
			if interruptAll && len(active) == 1 {
				control, found := actionCancellations[active[0]]
				moveOnly = found && control.kind != nil && *control.kind == lifecycleKindMove
			}
			if !moveOnly {
				return "", false, server.ActionOutcomeSessionBusy{}
			}
		}
	}
	return sessionID, hasSession, nil
}

// How often the housekeeping tick runs: hourly, unless the test-only
// environment variable `MJ_PRUNE_TICK_SECONDS` names something shorter.
//
// Test-only: it exists so a live check of the SessionWiki archive job does not
// have to wait an hour, and it is read once per daemon.
func pruneTickInterval() time.Duration {
	if interval, ok := pruneTickIntervalInterval.Get(); ok {
		return interval
	}
	interval := time.Hour
	if value, found := os.LookupEnv("MJ_PRUNE_TICK_SECONDS"); found {
		// Rust's `u64::from_str` accepts one leading `+`.
		text := strings.TrimPrefix(strings.TrimSpace(value), "+")
		if seconds, err := strconv.ParseUint(text, 10, 64); err == nil && seconds > 0 {
			if seconds > math.MaxInt64/uint64(time.Second) {
				interval = time.Duration(math.MaxInt64)
			} else {
				interval = time.Duration(seconds) * time.Second
			}
		}
	}
	pruneTickIntervalInterval.Set(interval)
	interval, _ = pruneTickIntervalInterval.Get()
	return interval
}

// Nested in `prune_tick_interval` in Rust.
var pruneTickIntervalInterval async.OnceLock[time.Duration]

func requestDaemonControllerReload(daemonRuntime *RuntimeState, reason string) {
	goLogged("phone controller reload", func() {
		if err := daemonRuntime.ReloadController(context.Background()); err != nil {
			slog.Warn("phone operation could not refresh dashboard controller state", "error", errorChainText(err), "reason", reason)
		}
	})
}

type phoneActionControl struct {
	cancelled *atomic.Bool
	lifecycle *LifecycleControl
	// The requested lifecycle kind. A Resume can be admitted as a Create.
	kind *lifecycleKind
}

// Rust: `PhoneActionControl::for_action`.
func phoneActionControlForAction(action server.ControllerAction) phoneActionControl {
	var kind *lifecycleKind
	set := func(value lifecycleKind) { kind = &value }
	switch action.(type) {
	case server.ControllerActionNew:
		set(lifecycleKindCreate)
	case server.ControllerActionSuspend:
		set(lifecycleKindSuspend)
	case server.ControllerActionResume:
		set(lifecycleKindResume)
	case server.ControllerActionRestart:
		set(lifecycleKindRestart)
	case server.ControllerActionMove:
		set(lifecycleKindMove)
	case server.ControllerActionDestroy:
		set(lifecycleKindForceDestroy)
	default:
	}
	if kind == nil {
		return phoneActionControl{cancelled: new(atomic.Bool)}
	}
	lifecycle := NewLifecycleControl()
	return phoneActionControl{cancelled: lifecycle.Cancelled, lifecycle: &lifecycle, kind: kind}
}

// Preserve a resumable create intent across shutdown, including when
// the daemon chose Create to retry a failed phone Resume. An accepted destroy
// already holds its "session destroy" admission, so shutdown waits for it
// under that hold instead of cancelling the phone action before dispatch.
func (p *phoneActionControl) stopForServerShutdown() {
	if p.lifecycle != nil && p.kind != nil {
		switch *p.kind {
		case lifecycleKindCreate, lifecycleKindResume:
			p.lifecycle.cancelForShutdown()
			return
		case lifecycleKindForceDestroy:
			return
		default:
		}
	}
	p.requestCancel("server shutdown")
}

func (p *phoneActionControl) requestCancelForFailure(cause string) bool {
	if p.lifecycle != nil {
		return p.lifecycle.RequestCancelForFailure(cause)
	}
	return p.cancelled.CompareAndSwap(false, true)
}

func (p *phoneActionControl) requestCancel(cause string) bool {
	var accepted bool
	if p.lifecycle != nil {
		accepted = p.lifecycle.RequestCancel(cause)
	} else {
		accepted = p.cancelled.CompareAndSwap(false, true)
	}
	if accepted {
		p.cancelled.Store(true)
	}
	return accepted
}
