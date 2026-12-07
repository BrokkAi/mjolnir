// Port of mj-daemon/src/daemon/create.rs.

package daemon

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type createDefaults int

const (
	createDefaultsInteractive createDefaults = iota
	createDefaultsWeb
	createDefaultsHarness
)

// How long creating a parent's report root on its target may take.
const reportRootTimeout time.Duration = 60 * time.Second

func (r *RuntimeState) startCreateSession(ctx context.Context, request client.CreateSessionRequest) (client.RegisteredSession, error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_create_session")
}

func (r *RuntimeState) startCreateSessionWithDefaults(ctx context.Context, request client.CreateSessionRequest, defaults createDefaults) (client.RegisteredSession, error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_create_session_with_defaults")
}

func (r *RuntimeState) startOrchestratorSession(ctx context.Context, parentID string, request core.SubagentToolRequest, prepared *store.PreparedDelegation) (core.SubagentRecord, error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_orchestrator_session")
}

// Register and start a child worker on its parent's existing target.
//
// Once the registration has committed, any failure before the worker's
// own lifecycle takes over leaves a `Provisioning` child that nothing
// owns. One match on that stretch moves such a child to `Error`, so the
// parent sees a failed child and the oracle's one-live-oracle rule frees
// its slot.
func (r *RuntimeState) StartSubagentSession(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_subagent_session")
}

func (r *RuntimeState) finishSubagentRegistration(ctx context.Context, relation *core.SubagentRecord, needsProvisioning bool, registeredHere bool) error {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::finish_subagent_registration")
}

// Everything a registered child needs before its own lifecycle owns it:
// publishing the registration, queueing its first delivery, and admitting
// the lifecycle that provisions it. The lifecycle records its own
// failures.
func (r *RuntimeState) startRegisteredSubagent(ctx context.Context, relation *core.SubagentRecord, needsProvisioning bool) error {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_registered_subagent")
}

// Record, through the ordinary lifecycle write, that a child registered by
// this call failed before its lifecycle started. A child that has already
// left `Provisioning` is not touched.
func (r *RuntimeState) failUnstartedSubagent(ctx context.Context, childSessionID string, errorArg error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::fail_unstarted_subagent")
}

func (r *RuntimeState) startReviewerChild(ctx context.Context, child string) error {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_reviewer_child")
}

func (r *RuntimeState) StartCreateSessionControlled(ctx context.Context, request client.CreateSessionRequest, control LifecycleControl, publication *sessionruntime.OneshotReceiver[sessionruntime.Result[struct{}]]) (client.RegisteredSession, *string, *string, error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_create_session_controlled")
}

func (r *RuntimeState) startCreateSessionInner(ctx context.Context, request client.CreateSessionRequest, control LifecycleControl, publication *sessionruntime.OneshotReceiver[sessionruntime.Result[struct{}]], defaults createDefaults) (client.RegisteredSession, *string, *string, error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_create_session_inner")
}

// Admit the Create lifecycle of a registered session, top-level or
// sub-agent: the one create body. A create is resumable: shutdown
// interrupts it before it commits instead of cancelling it, it holds no
// handoff admission while it provisions, and the next daemon finishes it
// from the durable create intent.
//
// `recovery_operation` is the intent's operation id when a restarted
// daemon re-admits an interrupted create; that run first retires what
// the interrupted attempt built. A sub-agent create is always admitted
// under its own request key, so a replayed spawn joins it instead of
// starting a second one.
func (r *RuntimeState) startCreateLifecycle(ctx context.Context, sessionID string, control LifecycleControl, inputs createInputs, recoveryOperation *string) error {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_create_lifecycle")
}

func (r *RuntimeState) startFailedLaunchRetry(ctx context.Context, record core.SessionRecord, requestKey string, control LifecycleControl) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::start_failed_launch_retry")
}

func (r *RuntimeState) runAdmittedCreate(ctx context.Context, sessionID string, cancelled *atomic.Bool, control LifecycleControl, inputs createInputs, recovering bool, scheduledAt time.Time) (daemonLifecycleResult, error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::run_admitted_create")
}

// Re-admit the creates a previous daemon's shutdown interrupted. Runs at
// startup before clients are served, so a client that reconnects to wait
// for its session finds the create in the lifecycle registry. Returns the
// sessions it owns, which the unowned-lifecycle reconciliation must skip.
//
// An intent whose session is no longer creating (finished or failed by
// something that did not settle the intent, such as an older daemon) is
// discarded. Capacity is not admitted again: the original create passed
// that gate, and refusing here would strand a session the person already
// has.
func (r *RuntimeState) recoverCreates(ctx context.Context, intents []store.SessionCreateIntent) (map[string]struct{}, error) {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::recover_creates")
}

// How a wait for a session's creation ends, answered from durable state
// alone (the create intent row and the session record), so every daemon
// gives the same answer and a client that loses its daemon only asks
// again. While the intent row exists the create is unfinished and the
// wait sleeps until the daemon publishes a change to session records.
func (r *RuntimeState) waitCreateOutcome(ctx context.Context, sessionID string) createWait {
	panic("unported: mj-daemon/src/daemon/create.rs RuntimeState::wait_create_outcome")
}

type createInputs struct {
	publication           publication
	rememberLaunchChoices bool
	child                 *core.SubagentRecord
}

// Tells a create that its phone was told the session exists.
type publication = *sessionruntime.OneshotReceiver[sessionruntime.Result[struct{}]]

// How a wait for a session's creation ended.
type createWait interface{ isCreateWait() }

type createWaitFinished struct{}

type createWaitFailed struct {
	value error
}

func (createWaitFinished) isCreateWait() {}
func (createWaitFailed) isCreateWait()   {}

func validateMinimumContainerAllocation(allocation core.SessionResourceAllocation) error {
	panic("unported: mj-daemon/src/daemon/create.rs validate_minimum_container_allocation")
}
