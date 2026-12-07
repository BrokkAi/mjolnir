// Port of mj-daemon/src/daemon/verdicts.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type children = map[string][]struct {
	V0 string
	V1 *core.SubagentKind
}

func isActiveMember(record *core.SessionRecord) bool {
	panic("unported: mj-daemon/src/daemon/verdicts.rs is_active_member")
}

func verdictsChildren(runtimeArg *client.RuntimeProjection) children {
	panic("unported: mj-daemon/src/daemon/verdicts.rs children")
}

// The sub-agents a suspend would stop before they hand back: the unfinished
// members of each branch under `parent`, not the branch roots that hold them.
// A branch root that has handed back is not named for its busy descendants.
func unfinishedSuspendChildren(runtimeArg *client.RuntimeProjection, parent string) []string {
	panic("unported: mj-daemon/src/daemon/verdicts.rs unfinished_suspend_children")
}

func interruptTargets(root string, runtimeArg *client.RuntimeProjection, children children, verdict func(string) (client.SessionVerdict, bool)) []string {
	panic("unported: mj-daemon/src/daemon/verdicts.rs interrupt_targets")
}

func lifecycleTransition(kind client.RuntimeLifecycleKind) core.SessionTransitionKind {
	panic("unported: mj-daemon/src/daemon/verdicts.rs lifecycle_transition")
}

func transitionKind(record *core.SessionRecord, lifecycle *client.RuntimeLifecycleKind, moveOp *core.MoveOperation) (core.SessionTransitionKind, bool) {
	panic("unported: mj-daemon/src/daemon/verdicts.rs transition_kind")
}

func needsPerson(attention *core.SessionAttention) bool {
	panic("unported: mj-daemon/src/daemon/verdicts.rs needs_person")
}

func hasWaitingForm(view *client.RuntimeSessionView) bool {
	panic("unported: mj-daemon/src/daemon/verdicts.rs has_waiting_form")
}

func turnInterruptCommand(live *core.RelayOperationalState) (core.RelayCommand, error) {
	panic("unported: mj-daemon/src/daemon/verdicts.rs turn_interrupt_command")
}

func subagentWaitingForBackground(runtimeArg *client.RuntimeProjection, committed *store.CommittedState, id string, live *core.RelayOperationalState) bool {
	panic("unported: mj-daemon/src/daemon/verdicts.rs subagent_waiting_for_background")
}

func projectedActivity(view *client.RuntimeSessionView) core.ActivityState {
	panic("unported: mj-daemon/src/daemon/verdicts.rs projected_activity")
}

func reviewWorking(runtimeArg *client.RuntimeProjection, id string) bool {
	panic("unported: mj-daemon/src/daemon/verdicts.rs review_working")
}

func ownVerdict(runtimeArg *client.RuntimeProjection, committed *store.CommittedState, id string, record *core.SessionRecord, lifecycle *client.RuntimeLifecycleKind) client.SessionVerdict {
	panic("unported: mj-daemon/src/daemon/verdicts.rs own_verdict")
}

func stampNeedsPerson(runtimeArg *client.RuntimeProjection, previous *client.RuntimeProjection) {
	panic("unported: mj-daemon/src/daemon/verdicts.rs stamp_needs_person")
}

// Revisit only changed inputs and their ancestors in both snapshots.
func projectActivity(runtimeArg *client.RuntimeProjection, previous *client.RuntimeProjection, committed *store.CommittedState, previousCommitted *store.CommittedState) {
	panic("unported: mj-daemon/src/daemon/verdicts.rs project_activity")
}

// Nested in `project_activity` in Rust.
func projectActivityReviewsBySession(reviews []client.RuntimeReviewView) map[string][]*client.RuntimeReviewView {
	panic("unported: mj-daemon/src/daemon/verdicts.rs project_activity::reviews_by_session")
}

type interruptTargetKey interface{ isInterruptTargetKey() }

type interruptTargetKeyActivePrompt struct {
	promptID string
}

type interruptTargetKeyHarnessTurn struct {
	startedAtMs int64
}

type interruptTargetKeyTurnTarget struct {
	value core.TurnInterruptTarget
}

type interruptTargetKeyDismissQuestion struct {
	command core.RelayCommand
}

type interruptTargetKeySnapshot struct {
	projectionOrdinal uint64
	projectionDigest  string
	command           core.RelayCommand
}

func (interruptTargetKeyActivePrompt) isInterruptTargetKey()    {}
func (interruptTargetKeyHarnessTurn) isInterruptTargetKey()     {}
func (interruptTargetKeyTurnTarget) isInterruptTargetKey()      {}
func (interruptTargetKeyDismissQuestion) isInterruptTargetKey() {}
func (interruptTargetKeySnapshot) isInterruptTargetKey()        {}

// Rust: `InterruptTargetKey::from_projection`.
func interruptTargetKeyFromProjection(view *client.RuntimeSessionView, live *core.RelayOperationalState, command core.RelayCommand) interruptTargetKey {
	panic("unported: mj-daemon/src/daemon/verdicts.rs InterruptTargetKey::from_projection")
}

type interruptAdmissionEntry struct {
	key   interruptTargetKey
	state interruptAdmissionState
}

type interruptAdmissionState interface{ isInterruptAdmissionState() }

type interruptAdmissionStateInFlight struct {
	value *sessionruntime.WatchReceiver[*sessionruntime.Result[struct{}]]
}

type interruptAdmissionStateAccepted struct{}

func (interruptAdmissionStateInFlight) isInterruptAdmissionState() {}
func (interruptAdmissionStateAccepted) isInterruptAdmissionState() {}

type interruptAdmission interface{ isInterruptAdmission() }

type interruptAdmissionLeader struct {
	value *interruptAdmissionGuard
}

type interruptAdmissionWaitInFlight struct {
	value *sessionruntime.WatchReceiver[*sessionruntime.Result[struct{}]]
}

type interruptAdmissionAlreadyAccepted struct{}

func (interruptAdmissionLeader) isInterruptAdmission()          {}
func (interruptAdmissionWaitInFlight) isInterruptAdmission()    {}
func (interruptAdmissionAlreadyAccepted) isInterruptAdmission() {}

type interruptAdmissionGuard struct {
	admissions *controller.Mutex[map[string][]interruptAdmissionEntry]
	sessionID  string
	key        interruptTargetKey
	resultTx   *sessionruntime.WatchSender[*sessionruntime.Result[struct{}]]
	settled    bool
}

func (i *interruptAdmissionGuard) finish(result sessionruntime.Result[struct{}]) error {
	panic("unported: mj-daemon/src/daemon/verdicts.rs InterruptAdmissionGuard::finish")
}

// Rust: `Drop::drop`.
func (i *interruptAdmissionGuard) Drop() {
	panic("unported: mj-daemon/src/daemon/verdicts.rs InterruptAdmissionGuard::drop")
}

func (r *RuntimeState) admitTurnInterrupt(runtimeArg *client.RuntimeProjection, id string, key interruptTargetKey) interruptAdmission {
	panic("unported: mj-daemon/src/daemon/verdicts.rs RuntimeState::admit_turn_interrupt")
}

func (r *RuntimeState) interruptTurn(ctx context.Context, id string) error {
	panic("unported: mj-daemon/src/daemon/verdicts.rs RuntimeState::interrupt_turn")
}

func (r *RuntimeState) submitTurnInterrupt(ctx context.Context, runtimeArg *client.RuntimeProjection, id string, includeQuestion bool) error {
	panic("unported: mj-daemon/src/daemon/verdicts.rs RuntimeState::submit_turn_interrupt")
}

func (r *RuntimeState) interruptAll(ctx context.Context, root string) (client.InterruptAllResult, error) {
	panic("unported: mj-daemon/src/daemon/verdicts.rs RuntimeState::interrupt_all")
}

func (r *RuntimeState) interruptAllInCapture(ctx context.Context, runtimeArg *client.RuntimeProjection, root string) (client.InterruptAllResult, error) {
	panic("unported: mj-daemon/src/daemon/verdicts.rs RuntimeState::interrupt_all_in_capture")
}
