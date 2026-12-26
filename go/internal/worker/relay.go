// Port of mj-worker/src/relay.rs.
//
// Persistent, transport-neutral protocol core for a Hel target worker.
//
// The worker never listens on a network port. Controllers speak newline-
// delimited JSON through `mj worker proxy`, which can itself be carried over
// SSH or a container exec stream.
//
// This file is the root of the relay implementation. It keeps the
// DurableRelay type itself: opening and recovering a session, the
// operational-state and activity clocks, and recording observations and
// session updates. The rest of the implementation sits in sibling files:
// relay_requests.go answers relay envelopes, relay_commands.go owns the
// command queue and the claim scheduler, relay_background.go tracks
// agent-owned background work and terminals, relay_replay.go serves replay
// pages and cursor validation, and relay_journal.go does durable journal I/O.
// The wire protocol and the deterministic event/snapshot state machine are
// defined in package core and used by both runtime owners.

package worker

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// InPlaceHarnessRestartDecision is whether an in-place harness restart
// still has to run for its operation.
type InPlaceHarnessRestartDecision int

const (
	InPlaceHarnessRestartProceed InPlaceHarnessRestartDecision = iota
	InPlaceHarnessRestartAlreadyRestarted
)

// HarnessTurnPolicy is whether this relay models turns the harness starts on
// its own.
//
// The harness-specific policy chooses which signals open and settle a turn.
// See .agents/docs/claude-autonomous-turns.md.
type HarnessTurnPolicy int

const (
	HarnessTurnPolicyDisabled HarnessTurnPolicy = iota
	HarnessTurnPolicyClaudeAdapter
	HarnessTurnPolicyCodexAdapter
	HarnessTurnPolicyAntigravity
	// HarnessTurnPolicyKimiNative: Kimi journals every main-agent turn in its
	// native wire stream, including the turns it starts on its own. The
	// monitor feeds those boundaries to the relay, which owns the durable
	// turn state like every other harness.
	HarnessTurnPolicyKimiNative
)

// kimiNativeTurnOwner is what owns the native Kimi turn the relay is
// tracking.
type kimiNativeTurnOwner int

const (
	// kimiNativeTurnOwnerPrompt: a prompt of ours still owns the turn
	// boundary.
	kimiNativeTurnOwnerPrompt kimiNativeTurnOwner = iota
	// kimiNativeTurnOwnerHarness: the turn is open as a harness turn.
	kimiNativeTurnOwnerHarness
	// kimiNativeTurnOwnerConsumedAtPromptBoundary: the prompt boundary
	// consumed the turn. Kimi can announce one turn first as a plain
	// `turn.started` and only later as its notification `turn.prompt`; a
	// split origin that arrives after the boundary reveals the turn was
	// Kimi's own work, so it may still be classified as live.
	kimiNativeTurnOwnerConsumedAtPromptBoundary
	// kimiNativeTurnOwnerConsumedSettled: a harness-turn boundary was
	// journaled for this identity. It is never reopened, whatever a later
	// record says.
	kimiNativeTurnOwnerConsumedSettled
	// kimiNativeTurnOwnerConsumedHistory: a complete scan materialized this
	// turn already ended: history from before this worker could observe it.
	kimiNativeTurnOwnerConsumedHistory
)

// kimiTaskSettlement is one Kimi background task that settled without its
// notification turn yet observed.
type kimiTaskSettlement struct {
	// taskID is the task that settled, when the scan named it. A
	// notification turn consumes only its own termination when the journal
	// identifies it.
	taskID *string
	// deadlineMs is when this settlement's covered gap expires. Nil while a
	// turn is still running: the 60 s window starts only when the gap opens,
	// so a termination never has to survive arbitrarily long work.
	deadlineMs *int64
}

type kimiNativeTurnAttribution struct {
	// turn is the last observed state of the native turn.
	turn  KimiNativeTurn
	owner kimiNativeTurnOwner
}

// SteeringDeliveryMode is how this harness receives an accepted steer.
type SteeringDeliveryMode int

const (
	SteeringDeliveryModeAcp SteeringDeliveryMode = iota
	// SteeringDeliveryModeAcpWithMailbox delivers waking events directly over ACP
	// steering without adding them to the prompt queue.
	SteeringDeliveryModeAcpWithMailbox
	SteeringDeliveryModeHookPostToolBatch
	SteeringDeliveryModeHookTurnEnd
)

// steeringDeliveryModeForHarness is SteeringDeliveryMode::for_harness.
func steeringDeliveryModeForHarness(harness core.HarnessKind, boundaryHook bool) SteeringDeliveryMode {
	switch {
	case harness == core.HarnessKindDsh:
		return SteeringDeliveryModeAcpWithMailbox
	case harness == core.HarnessKindClaude && boundaryHook:
		return SteeringDeliveryModeHookPostToolBatch
	case harness == core.HarnessKindClaude:
		return SteeringDeliveryModeHookTurnEnd
	default:
		return SteeringDeliveryModeAcp
	}
}

func (m SteeringDeliveryMode) usesAcp() bool {
	return m == SteeringDeliveryModeAcp || m == SteeringDeliveryModeAcpWithMailbox
}

// HarnessTurnStopGrace is how long a stop sent during a turn Claude Code
// started on its own waits for the result that ends an interrupted cycle
// before the relay ends the turn itself.
const HarnessTurnStopGrace = 5 * time.Second

// BackgroundWorkPolicy is where this relay learns about commands the agent
// left running: the authoritative source of agent-owned background commands.
type BackgroundWorkPolicy int

const (
	// BackgroundWorkPolicyHostedTerminals: live terminals Hel spawned for the
	// agent.
	BackgroundWorkPolicyHostedTerminals BackgroundWorkPolicy = iota
	// BackgroundWorkPolicyAirTasks: AIR tasks announced by Claude or Codex,
	// together with hosted terminals.
	BackgroundWorkPolicyAirTasks
	// BackgroundWorkPolicyKimiTasks: Kimi's native detached-agent set,
	// together with hosted terminals.
	BackgroundWorkPolicyKimiTasks
	BackgroundWorkPolicyAntigravityTasks
)

// LiveBaselineResult is what a live baseline reservation receives: the cut,
// or the error that refused it (Rust's Result<LiveSessionBaseline, String>).
type LiveBaselineResult struct {
	Baseline core.LiveSessionBaseline
	Err      error
}

// liveBaselineReply is the sending half of a reservation: Rust's oneshot
// sender. closed is set when the receiver gives up, as a dropped oneshot
// receiver closes the channel.
type liveBaselineReply struct {
	result chan LiveBaselineResult
	closed atomic.Bool
}

// LiveBaselineReceiver receives the live recovery cut a reservation asked
// for. Close it when the wait ends without one; the relay then drops the
// reservation, as it does for a dropped Rust oneshot receiver.
type LiveBaselineReceiver struct {
	reply *liveBaselineReply
}

// C delivers the cut once the worker is quiescent.
func (r *LiveBaselineReceiver) C() <-chan LiveBaselineResult { return r.reply.result }

// TryRecv returns the cut if it has been sent.
func (r *LiveBaselineReceiver) TryRecv() (LiveBaselineResult, bool) {
	select {
	case result := <-r.reply.result:
		return result, true
	default:
		return LiveBaselineResult{}, false
	}
}

// Close withdraws the reservation.
func (r *LiveBaselineReceiver) Close() { r.reply.closed.Store(true) }

// PendingLiveBaseline is one connection's queue hold until its cut or
// disconnection. reply is nil once the cut was sent.
type PendingLiveBaseline struct {
	reply *liveBaselineReply
}

type PendingNativeResume struct {
	resumeID uint64
	goal     *core.GoalSnapshot
}

// RelayCell is the serialized owner of the durable relay. The relay lives on
// one writer goroutine (relay_writer.go); a change is a Write the writer runs
// in order, and a Read is a view that is not a change. Every write is counted
// as a possible change when it ends: a connection waiting for one (see
// core.RelayRequestWaitForChange) wakes and compares what it is waiting on,
// without the relay listing its mutations. A Read is not counted, so waits
// never wake one another.
type RelayCell struct {
	rootOwner *WorkerRootOwner
	// writer owns the relay; nothing else holds it.
	writer *relayWriter
	// root and sessionID are the relay's identity, fixed when it opens, so a
	// connection learns them without asking the writer.
	root      string
	sessionID string
	released  *async.WatchCell[uint64]
	// drainGate is the lock-free view the mailbox drain gate reads. The
	// writer replaces it after a write when the facts changed, so an
	// unchanged relay keeps the same pointer.
	drainGate *atomic.Pointer[drainGateSnapshot]
	// preparationWriter is the gate a harness preparation holds while it
	// writes the worker's harness files. Rust keeps it on Unix only.
	preparationWriter *preparationGate
	// guardian holds the worker's pending guardian reviews for the daemon,
	// across relay connections. Rust keeps it on Unix only, where the live
	// guardian relay is served.
	guardian *GuardianEndpoint
	// gitRefChanges counts the coalesced Git ref changes the ref monitor
	// observed (connection-only, never journaled). Rust keeps it on Unix
	// only.
	gitRefChanges *async.WatchCell[uint64]
	// liveSync is the lock of the one prepared live sync a relay serves at a
	// time. Rust keeps it on Unix only.
	liveSync sync.Mutex
	// mutationGate admits the mutations of state outside the relay while the
	// worker is not quiesced. Rust keeps it on Unix only.
	mutationGate *quiesceMutationGate
	// quiesceShutdown seals the replies a quiescing worker still owes and
	// holds the suspend request it accepted. Rust keeps it on Unix only.
	quiesceShutdown *quiesceShutdown
	// parkAbandoned ends a worker that agreed to a park when nobody is left to
	// stop it.
	parkAbandoned *parkAbandonment
	// terminals is the session terminal's shells (session_terminal.go), set
	// once by the daemon body before it accepts a connection. Nil where no
	// daemon body runs, which then hosts no terminal.
	terminals *SessionTerminals
}

func NewRelayCell(relay *DurableRelay) *RelayCell {
	cell := &RelayCell{
		root:              relay.Root(),
		sessionID:         relay.OperationalState().SessionID,
		released:          async.NewWatchCell[uint64](0),
		drainGate:         &atomic.Pointer[drainGateSnapshot]{},
		preparationWriter: &preparationGate{},
		guardian:          &GuardianEndpoint{},
		gitRefChanges:     async.NewWatchCell[uint64](0),
		mutationGate:      &quiesceMutationGate{},
		quiesceShutdown:   &quiesceShutdown{},
		parkAbandoned:     &parkAbandonment{cancellationToken: newCancellationToken()},
	}
	gate := relay.drainGateSnapshot()
	cell.drainGate.Store(&gate)
	cell.writer = spawnRelayWriter(relay, cell.drainGate, cell.released)
	// Rust's Drop of the cell drops its sender, so the writer serves what is
	// queued and stops. Go has no destructor to run it at a deterministic
	// point (a finalizer would send on the queue's channels from a goroutine
	// outside a test's synctest bubble), so the owner calls Close. The writer
	// holds only the relay, the published gate and the release count, never the
	// cell, so a dropped cell is still collected.
	return cell
}

// connectionIdentity is the relay root and session ID a connection names in
// its logs and reports.
func (c *RelayCell) connectionIdentity() (string, string) {
	return c.root, c.sessionID
}

// drainGateIsAntigravity is whether the published gate is an Antigravity
// relay's.
func (c *RelayCell) drainGateIsAntigravity() bool {
	return c.drainGate.Load().harnessTurns == HarnessTurnPolicyAntigravity
}

// publishedDrainGate is the published drain gate snapshot.
func (c *RelayCell) publishedDrainGate() *drainGateSnapshot {
	return c.drainGate.Load()
}

// Releases changes after every write.
func (c *RelayCell) Releases() *RelayReleases {
	_, version, _ := c.released.Read()
	return &RelayReleases{watch: c.released, seen: version}
}

// RelayReleases is the receiving side of the release count (Rust's
// tokio::sync::watch::Receiver<u64>).
type RelayReleases struct {
	watch *async.WatchCell[uint64]
	seen  uint64
}

// BorrowAndUpdate marks the current count seen and returns it.
func (r *RelayReleases) BorrowAndUpdate() uint64 {
	count, version, _ := r.watch.Read()
	r.seen = version
	return count
}

// Changed waits for a release after the last one seen, then marks it seen.
func (r *RelayReleases) Changed(ctx context.Context) error {
	for {
		// Subscribe before reading, so a release after the read wakes the wait.
		changed, stop := r.watch.Subscribe()
		_, version, closed := r.watch.Read()
		if version != r.seen {
			stop()
			r.seen = version
			return nil
		}
		if closed {
			stop()
			return async.ErrChannelClosed
		}
		select {
		case <-changed:
			stop()
		case <-ctx.Done():
			stop()
			return ctx.Err()
		}
	}
}

// NativeSessionHistory is relay evidence about the native thread named at
// launch.
type NativeSessionHistory int

const (
	// NativeSessionHistoryMayHaveHistory: the thread may contain history and
	// must not be replaced.
	NativeSessionHistoryMayHaveHistory NativeSessionHistory = iota
	// NativeSessionHistoryLoadBeforeReplace: the thread may be replaced only
	// if the harness reports it missing.
	NativeSessionHistoryLoadBeforeReplace
	// NativeSessionHistoryCreatedHereUnused: durable evidence proves this
	// relay created the thread and never used it.
	NativeSessionHistoryCreatedHereUnused
)

// KimiNativeAgentEntry is one value of the map kimi_native_agents_changed
// takes (Rust's (KimiBackgroundTask, NativeAgentState) tuple).
type KimiNativeAgentEntry struct {
	Task  KimiBackgroundTask
	State core.NativeAgentState
}

// DurableRelay is the durable, session-side ACP store-and-forward relay.
//
// core.RelaySnapshot is the canonical operational state. Journal spans retain
// observations newer than the durable controller acknowledgement.
// Operation-owned command receipts survive separately until their consumers
// finish.
// drainGateAudit turns on the checks Rust makes with debug_assert! while it
// computes the drain gate. The tests turn it on; production leaves it off.
var drainGateAudit bool

type bufferedSessionChunk struct {
	commandID       *string
	update          acpschema.SessionUpdate
	bufferedBytes   int
	firstBufferedAt time.Time
}

// activeMailboxSteer is the process-local lease for direct ACP mailbox
// steering. Like activeHookLease, it is never journaled: only an explicit
// "injected" acknowledgement consumes the events, while refusal, timeout,
// turn end, or restart leaves them pending for the next turn.
type activeMailboxSteer struct {
	leaseID        string
	activePromptID string
	events         []core.MailboxEvent
}

// ClaimedMailboxSteer is a batch to send directly over ACP during ActivePromptID.
type ClaimedMailboxSteer struct {
	LeaseID        string
	ActivePromptID string
	Prompt         []acpschema.ContentBlock
}

type DurableRelay struct {
	activeMailboxSteer          *activeMailboxSteer
	mailboxSteerBlockedPromptID string
	rootOwner                   *WorkerRootOwner
	// quiescedOp is the operation that quiesced this relay; set once
	// a worker's suspension has sealed it against further changes.
	quiescedOp *string
	// activeHookLease is the process-local lease a tool hook holds; it is
	// never journaled, and the acknowledgement is the delivery commit.
	activeHookLease *core.MailboxHookLease
	// timing is process-local measurements; relay mutations are serialized
	// by RelayCell.
	timing relayTiming
	// replayPageAssembly runs as an attach starts assembling its page from
	// the raw rows. Only tests set it, to hold an assembly while they check
	// what the writer is free to do meanwhile.
	replayPageAssembly func()
	// initialCommands is immutable input supplied when this worker was
	// created; execution and completion live exclusively in the ordinary
	// durable command queue.
	initialCommands []core.InitialWorkerCommand
	// operatorAway is updated only by the Unix worker runtime from
	// SetOperatorAway.
	operatorAway *OperatorAway
	root         string
	relayVersion string
	// workerBuild is the content address of the executable serving this
	// relay, reported in hello. The crate version cannot tell two builds of
	// the same release apart, and a controller has to know whether the
	// worker it is talking to is the binary it would install today.
	workerBuild *string
	// harnessLaunch is the current harness launch — when its session was
	// last configured and, for a managed launch, its install root and
	// declared lazy helpers — or nil while no harness is configured: the
	// one owner of ACP process readiness, which is never recovered from
	// the journal. isAcpReady derives the readiness flag from its
	// presence, and the work-facts scan loads the one record to tell the
	// harness's own processes (those existing by its configuration, and
	// its declared lazy helpers from the managed install) from work the
	// agent started, so the two cannot disagree and a scan can never mix
	// two launches. The record is immutable once stored; the pointer is
	// shared with the scan. harnessLaunchPending holds the next launch's
	// root and helpers, written under the relay lock at preparation
	// time, before the bridge configured from it has started, and the start
	// of each bridge, written before that bridge can open a session;
	// promotion at configuration stamps ReadyMs into a new record.
	harnessLaunch        *atomic.Pointer[harnessLaunchRecord]
	harnessLaunchPending harnessLaunchRecord
	// firstBridgeBeganMs is when this worker process began to start its first
	// bridge; 0 before that.
	firstBridgeBeganMs int64
	// ownChildren are the processes this worker runs for Mjolnir itself.
	ownChildren *ObserverChildren
	// sessionSetup: a bridge has connected and its session is not open yet:
	// the load or new-session request and the model and mode applied after
	// it. Output in this window answers no prompt (R8-4). Never recovered
	// from the journal: every bridge start records its own AgentInitialized.
	sessionSetup      bool
	checkpointOnly    bool
	pendingParkedMove *core.ParkedMoveLaunch
	// inPlaceHarnessRestartInFlight is the active in-place harness restart
	// operation ID, serialized with the hold.
	inPlaceHarnessRestartInFlight *string
	// reviewerAdmissions: live reviewer leases share this owner's atomic
	// checkpoint decision.
	reviewerAdmissions map[uint64]string
	// sessionTerminals is the live shells of the session terminal (see
	// session_terminal.go). They share this owner's decision on a
	// replacement nobody asked for, which a shell must not be killed for.
	sessionTerminals      int
	sessionTerminalWrites int
	// sessionTerminalJobs counts writes and foreground jobs in the registry,
	// work a suspend would cut short. Nil where no terminal
	// is hosted. It asks the registry, which never waits for this owner
	// while it answers.
	sessionTerminalJobs func() int
	// parkToolBlocker is why this launch's agent cannot answer the park
	// question by itself, "" when it can. Nil while no agent is connected.
	parkToolBlocker *string
	// parkQuestionGranted is the park question the writer has just found
	// askable, set only while that decision submits it.
	parkQuestionGranted string
	// parkAnswerCalls are the tool calls that only answer the park question
	// parkAnswerCallsOf names.
	parkAnswerCalls   core.ParkToolCalls
	parkAnswerCallsOf string
	// scheduledWakes is the pending wakeups and cron jobs of the utility
	// service. They live only in this process, so a replacement nobody asked
	// for must not end it while one is pending.
	scheduledWakes int
	// unfinishedToolRequests counts the session's tool requests that the
	// daemon has not finished and that have an effect. Their queue owns them
	// (SubagentEndpoint). Nil while no queue is open. It takes the queue's
	// lock, which is taken after this owner, never before.
	unfinishedToolRequests func() int
	// idleFloorMs is the earliest instant from which a park counts idle time:
	// when this worker opened its relay, so a session that was just started or
	// woken is not parked for what it did not do before, and later the end of
	// the last work the journal does not show (endUnjournaledWork).
	idleFloorMs int64
	// unjournaledAdmissions counts every admission of work the journal does
	// not show: a terminal, a scheduled wakeup, a monitor, a reviewer. Such
	// work can start and end, and leave a process behind, without moving the
	// latest ordinal, so a park compares this count as well.
	unjournaledAdmissions uint64
	// activeMonitors are the utility monitors that are running, by task id.
	activeMonitors        map[string]ActiveMonitor
	nextReviewerAdmission uint64
	// steeringSupported is the optional extension advertised by the current
	// ACP process.
	steeringSupported *bool
	// automaticSteering: the connected bridge advertises steering, so the
	// relay may steer queued prompts on its own; the bridge queues them to
	// its next safe boundary. Belongs to the bridge, like readiness.
	automaticSteering bool
	// steeringDeliveryMode is how this harness receives an accepted steer.
	// Claude never uses ACP steering because its bridge can cancel an
	// in-flight tool hook.
	steeringDeliveryMode SteeringDeliveryMode
	// mailboxDeliveryMode is when this worker delivers mailbox messages to a
	// working Codex session, resolved from its staged provider. Nil until
	// preparation resolves it, and for harnesses whose delivery is not
	// classified here; nil never permits a PostToolUse delivery.
	mailboxDeliveryMode *core.MailboxDeliveryMode
	// reviewTools is whether the running harness was given the `mj-review`
	// tools. Nil until preparation decides it.
	reviewTools *bool
	snapshot    core.RelaySnapshot
	db          *relayDB
	// durableAcknowledgedThrough is the acknowledgement the database holds.
	// An Acknowledge request only advances the in-memory cursor; the outbox
	// is pruned up to what is durable.
	durableAcknowledgedThrough uint64
	// acknowledgementGCPending is whether the durable acknowledgement
	// advanced since the outbox was last pruned.
	acknowledgementGCPending bool
	// pendingTextChunk is the streamed text chunk waiting to be joined by the
	// next adjacent chunk or journaled at its deadline.
	pendingTextChunk *bufferedSessionChunk
	// localTurn is the running turn's report span and last assistant
	// message segment. Process-local: a restart reconstructs what it can
	// from hotEvents, and defers a turn whose start is no longer retained.
	localTurn localTurnReport
	// handbackTool is whether this worker's child was given the handback
	// tool. Set from the accepted launch; a child without it reports its
	// last message instead.
	handbackTool bool
	// pendingLocalFinish is the reportability decision computed by the
	// latest completion transition, taken by the dispatcher under the same
	// relay lock.
	pendingLocalFinish *ReportableLocalFinish
	// hotEvents is the recent event bodies used to rebuild the local turn
	// context, oldest first (Rust's VecDeque). It is deliberately fixed-size
	// (core.RelayHotEventCapacity).
	hotEvents []core.RelayEvent
	// fatalSyncError is why every later write is refused: a failed sync
	// leaves what the database holds unknown.
	fatalSyncError       *string
	pendingLiveBaselines []PendingLiveBaseline
	pendingNativeResumes []PendingNativeResume
	acpActivity          core.AcpActivityClock
	stepClock            *core.StepClock
	// harnessTurns is whether harness announcements or output with no prompt
	// open a turn. The runtime sets this from the configured harness right
	// after open.
	harnessTurns HarnessTurnPolicy
	// The last stop the ACP session accepted with no prompt running. Only
	// relevant while that command is in flight on this worker.
	acpStopID string
	// acpStopTurn is the approval turn that stop closed, when it is over
	// once the harness turn settles. nil otherwise.
	acpStopTurn *approvalTurn
	// backgroundWork is where commands the agent left running are read from.
	backgroundWork BackgroundWorkPolicy
	// foregroundTools are tool calls that still report pending or
	// in-progress, with the start of their current status. This is stronger
	// foreground evidence than a harness-neutral step clock, whose prose
	// steps have no portable ending.
	//
	// A shared handle rather than a private map: the turn stall watchdog
	// reads the same tool calls, and when it could not, a turn blocked in a
	// long build was failed as if the harness had died (#1020).
	foregroundTools *core.ToolsInFlight
	turnContext     *transcript.TurnContext
	// decisionLog is the Jev decision log this relay opened in its root and
	// owns; Shutdown closes it. The turn context lends it to classifiers.
	decisionLog    *core.DecisionLog
	verdictHarness *core.HarnessKind
	// acceptedConfig is the accepted model and effort the ACP runtime starts
	// each bridge from. Shared with the runtime, but only this relay retires
	// values from it, in the same step that retires them from the snapshot's
	// durable `config`. A reset held only in memory came back at the next
	// worker start (#1704).
	acceptedConfig *Shared[core.AcceptedSessionConfig]
	jevDisabled    bool
	// authenticationLoginPath is read only by the Unix worker control runtime.
	authenticationLoginPath *string
	loginIdentity           *ClaudeLoginIdentity
	repliedVerdict          RepliedVerdictState
	// announcedRetry is the command id of the armed provider retry whose
	// conversation notice this process has written (noticeArmedRetry).
	announcedRetry     string
	recoversChildQuota bool
	// airTasks are adapter-owned tasks, keyed by their owning session and
	// task identity (airTaskKey).
	airTasks map[string]*AirTaskEntry
	// pendingSettleFacts are work facts the coordinator observed for the
	// runtime event it is about to apply (see needsAutonomousTurnCapture).
	// Only a settlement of a turn the harness started on its own takes them;
	// every event application replaces them, so a stale observation never
	// reaches a later turn.
	pendingSettleFacts *core.WorkFacts
	// claudePendingStops are Claude tasks whose stop this process requested
	// and the adapter has not yet acknowledged, by session then task key. The
	// adapter answers a stop with a plain agent chunk and no model cycle, so
	// no result would settle a harness turn opened for that chunk.
	claudePendingStops map[string]map[string]struct{}
	antigravityWork    antigravityWorkState
	// kimiBackgroundTasks are Kimi detached agents and processes confirmed by
	// its native journal.
	kimiBackgroundTasks map[string]KimiTaskEntry
	// kimiTurnToRead is the latest native turn this Kimi process ran a tool
	// in. Only a tool call can detach a task, and Kimi journals the task
	// before the end of that turn but can answer the prompt first. Background
	// work is unknown until the journal has been read to that end.
	kimiTurnToRead *uint64
	// kimiNativeTurn is the native Kimi turn the active prompt or open
	// harness turn owns. Process-local by design: a restart forgets it, and
	// the first baseline scan reports the journalled turn without replaying
	// an old boundary.
	kimiNativeTurn *kimiNativeTurnAttribution
	// kimiHeldNativeTurns are the successor native turns observed while a
	// prompt still owned the boundary, in journal order. They become harness
	// turns only after the prompt's terminal event, so the projection sees
	// Completion before the starts.
	kimiHeldNativeTurns []KimiNativeTurn
	// kimiTaskSettlementsPending are the Kimi background tasks that settled
	// and whose notification turn this worker has not observed yet. The
	// running turn covers the gap while it lasts; the first settle or prompt
	// boundary after it opens a bounded window (ImminentTurnWindowMs) per
	// settlement, and an unmatched settlement expires instead of re-arming
	// on every later turn.
	kimiTaskSettlementsPending []kimiTaskSettlement
	// kimiNotificationTasksThisScan are the notification task ids observed
	// in the current monitor scan, so a task termination in the same scan is
	// not counted after its successor turn already answered it. The monitor
	// feeds turns before the task level.
	kimiNotificationTasksThisScan map[string]struct{}
	// kimiCountedTaskTerminations are the native task ids already counted as
	// settled by the follower's fresh termination feed, so the active-level
	// diff does not count them twice.
	kimiCountedTaskTerminations map[string]struct{}
	// kimiTaskWindowDeadlineAtMs is the fixed deadline of the current
	// unmatched-termination window, so a later turn ending inside the window
	// cannot reset its expiry. See turnImminent.
	kimiTaskWindowDeadlineAtMs *int64
	// kimiActiveTaskIDs are the native task ids active at the previous scan,
	// so a task that vanished from Kimi's task level is a termination rather
	// than a first level.
	kimiActiveTaskIDs map[string]struct{}
	// backgroundWorkKnown is whether provider-owned background work is
	// synchronized. Other policies leave this nil.
	backgroundWorkKnown *bool
	// The coordinator installs the active client before processing updates.
	// Both message ratings and sub-agent handbacks require one.
	verdictClient *VerdictClient
	// taskSettledAtMs is when a Claude background task last completed or
	// failed, until the harness turn that answers it opens. Claude Code
	// always follows such a settle with a task-notification turn; see
	// turnImminent.
	taskSettledAtMs *int64
	// activeAgentTerminals: ACP terminals are connection-owned and disappear
	// when that connection is torn down, so they belong in memory rather
	// than the durable relay snapshot or transcript journal.
	activeAgentTerminals map[string]core.ActiveAgentTerminal
	// closedAgentTerminals is a short-lived guard against a fast child
	// reporting close before the create handler publishes its started event
	// on the shared channel.
	closedAgentTerminals map[string]struct{}
	// agentTerminalToolCalls is the hosted terminal each agent tool call
	// embedded, keyed by the native tool call id. Kimi runs a detached shell
	// in one of our terminals, so this is what ties its native task record to
	// the terminal doing the work.
	agentTerminalToolCalls map[string]string
	// heldWrites are the worker's own writes waiting for the ready checkpoint
	// barrier to end, in arrival order. See relay_checkpoint_hold.go.
	heldWrites []HeldWrite
	// holdEndedFor is the barrier whose hold something that could not wait
	// already ended.
	holdEndedFor *string
	// cutSpoiledFor is the barrier whose cut background work started after.
	cutSpoiledFor *string
	// checkpointMailboxText is the serialized mailbox read of the ready
	// barrier's cut. See relay_checkpoint_hold.go.
	checkpointMailboxText *checkpointMailboxText
	// knownBackgroundWork is the background work the relay last saw, to tell
	// work that starts from work already running.
	knownBackgroundWork map[string]struct{}
}

// relayTiming is the relay's process-local measurements, in microseconds
// and counts (Rust's RelayTiming). The counts are persistence calls, not
// individual sync syscalls. On Unix each snapshot persist syncs file and
// directory; each fresh journal append also syncs its directory.
type relayTiming struct {
	stageCloneUs                uint64
	budgetSerializeUs           uint64
	journalSyncUs               uint64
	snapshotPersistUs           uint64
	journalAppends              uint64
	snapshotPersists            uint64
	acknowledgeSnapshotPersists uint64
	drainMailboxPersists        uint64
	ackMailboxPersists          uint64
	agentMessageChunkAppends    uint64
}

// ReserveLiveBaseline reserves a live recovery cut. The connection owns this
// queue hold until its cut or disconnection.
func (r *DurableRelay) ReserveLiveBaseline() *LiveBaselineReceiver {
	reply := &liveBaselineReply{result: make(chan LiveBaselineResult, 1)}
	r.pendingLiveBaselines = append(r.pendingLiveBaselines, PendingLiveBaseline{reply: reply})
	r.serviceLiveBaselines()
	return &LiveBaselineReceiver{reply: reply}
}

// quiescedOperation is the operation that quiesced the relay, if any.
func (r *DurableRelay) quiescedOperation() *string {
	return r.quiescedOp
}

// isQuiesced is whether a suspension has sealed the relay.
func (r *DurableRelay) isQuiesced() bool {
	return r.quiescedOp != nil
}

// setQuiescedOperation seals the relay for operation, or unseals it for nil.
func (r *DurableRelay) setQuiescedOperation(operation *string) {
	r.quiescedOp = operation
}

func (r *DurableRelay) resumeAfterAdoptionWait() error {
	if r.isQuiesced() {
		return nil
	}
	_, _, err := r.promoteNextQueuedCommand()
	return err
}

func (r *DurableRelay) liveBaselinePending() bool {
	r.serviceLiveBaselines()
	for _, request := range r.pendingLiveBaselines {
		if request.reply != nil {
			return true
		}
	}
	return false
}

func (r *DurableRelay) serviceLiveBaselines() {
	kept := r.pendingLiveBaselines[:0]
	for _, request := range r.pendingLiveBaselines {
		if request.reply != nil && !request.reply.closed.Load() {
			kept = append(kept, request)
		}
	}
	clear(r.pendingLiveBaselines[len(kept):])
	r.pendingLiveBaselines = kept
	waiting := false
	for _, request := range r.pendingLiveBaselines {
		if request.reply != nil {
			waiting = true
			break
		}
	}
	if !waiting || !r.quiescentForAdoption() {
		return
	}
	baseline, err := r.LiveSessionBaseline()
	cut := LiveBaselineResult{Baseline: baseline, Err: err}
	for i := range r.pendingLiveBaselines {
		reply := r.pendingLiveBaselines[i].reply
		if reply == nil {
			continue
		}
		r.pendingLiveBaselines[i].reply = nil
		// The reply channel holds the one result; a receiver that gave up
		// leaves it unread, as a send to a dropped oneshot is ignored.
		select {
		case reply.result <- cut:
		default:
		}
	}
}

func (r *DurableRelay) nativeGoalResumeSent(resumeID uint64, goal *core.GoalSnapshot) error {
	if r.isQuiesced() {
		return errors.New("relay session is quiescing")
	}
	if goal == nil && r.snapshot.Goal.Snapshot != nil {
		snapshot := *r.snapshot.Goal.Snapshot
		goal = &snapshot
	}
	r.pendingNativeResumes = append(r.pendingNativeResumes, PendingNativeResume{resumeID: resumeID, goal: goal})
	if err := r.spoilCheckpointCut(); err != nil {
		r.pendingNativeResumes = r.pendingNativeResumes[:len(r.pendingNativeResumes)-1]
		return err
	}
	return nil
}

// hasPendingGoalResume is whether an accepted native goal resume has not
// finished: one sent to the harness, or one still pending or in flight.
func (r *DurableRelay) hasPendingGoalResume() bool {
	if len(r.pendingNativeResumes) > 0 {
		return true
	}
	for _, dispatch := range r.snapshot.Dispatches {
		control, ok := dispatch.Command.(core.RelayCommandGoalControl)
		if ok && control.Action == core.GoalControlActionResume &&
			(dispatch.State == core.RelayDispatchStatePending || dispatch.State == core.RelayDispatchStateInFlight) {
			return true
		}
	}
	return false
}

// hasInFlightWorkReservation is whether session work has been accepted that
// no journal event shows yet.
func (r *DurableRelay) hasInFlightWorkReservation() bool {
	return r.sessionTerminalWrites != 0 || r.hasPendingGoalResume() ||
		r.snapshot.ClearContextInProgress() ||
		r.configurationDispatchInProgress()
}

func (r *DurableRelay) nativeGoalResumeRejected(resumeID uint64) {
	kept := r.pendingNativeResumes[:0]
	for _, pending := range r.pendingNativeResumes {
		if pending.resumeID != resumeID {
			kept = append(kept, pending)
		}
	}
	r.pendingNativeResumes = kept
	r.serviceLiveBaselines()
}

func (r *DurableRelay) quiescentForAdoption() bool {
	return len(r.adoptionBlockers()) == 0
}

func englishBlockers(words []l10n.Message) []string {
	texts := make([]string, len(words))
	for i, word := range words {
		texts[i] = word.English()
	}
	return texts
}

func (r *DurableRelay) adoptionBlockers() []l10n.Message {
	var blockers []l10n.Message
	if r.turnInProgress() || r.hasHeldHarnessTurn() {
		if len(r.snapshot.AssessmentQuestions) == 0 {
			blockers = append(blockers, l10n.Msg("the worker's current turn to finish"))
		} else {
			blockers = append(blockers, l10n.Msg("the worker's current turn, blocked on a pending question or approval, to finish"))
		}
	}
	if r.turnCancellationPending() {
		blockers = append(blockers, l10n.Msg("the pending turn cancellation to finish"))
	}
	if r.snapshot.ClearContextInProgress() {
		blockers = append(blockers, l10n.Msg("the worker's context reset (/clear) to finish"))
	}
	if r.hasPendingGoalResume() {
		blockers = append(blockers, l10n.Msg("the accepted native goal resume to finish"))
	}
	if r.configurationDispatchInProgress() {
		blockers = append(blockers, l10n.Msg("the in-flight configuration change to finish"))
	}
	for _, tool := range r.foregroundTools.Snapshot() {
		name := tool.ToolCallID
		if tool.Title != nil {
			name = *tool.Title
		}
		blockers = append(blockers, l10n.Msg("foreground tool %s to finish", name))
	}
	for _, id := range slices.Sorted(maps.Keys(r.snapshot.ActiveUserShells)) {
		shell := r.snapshot.ActiveUserShells[id]
		if shell.StartedAtMs != nil {
			blockers = append(blockers, l10n.Msg("running shell %s to finish", core.RustDebugString(shell.Command)))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(r.activeAgentTerminals)) {
		blockers = append(blockers, l10n.Msg("live harness terminal %s to exit", core.RustDebugString(r.activeAgentTerminals[id].Command)))
	}
	slices.SortFunc(blockers, func(a, b l10n.Message) int { return strings.Compare(a.English(), b.English()) })
	return blockers
}

func (r *DurableRelay) LiveSessionBaseline() (core.LiveSessionBaseline, error) {
	state := r.OperationalState()
	if !r.quiescentForAdoption() {
		return core.LiveSessionBaseline{}, errors.New("live recovery cut requires a quiescent worker")
	}
	state.Execution = core.RelayExecutionStateIdle
	state.ActivityTurnStartedAtMs = nil
	queue := make([]core.LiveQueuedCommand, 0, len(r.snapshot.QueuedPrompts))
	for _, queued := range r.snapshot.QueuedPrompts {
		dispatch, ok := r.snapshot.Dispatches[queued.CommandID]
		if !ok {
			return core.LiveSessionBaseline{}, fmt.Errorf("queued command %s has no dispatch", queued.CommandID)
		}
		var accepted *uint64
		if receipt, ok := r.snapshot.HandledCommands[queued.CommandID]; ok {
			ordinal := receipt.AcceptedOrdinal
			accepted = &ordinal
		}
		queue = append(queue, core.LiveQueuedCommand{
			CommandID:       queued.CommandID,
			Command:         dispatch.Command,
			CreatedAtMs:     queued.CreatedAtMs,
			AcceptedOrdinal: accepted,
		})
	}
	delivered := []core.LiveQueuedCommand{}
	for _, initial := range r.initialCommands {
		if _, prompt := initial.Command.(core.RelayCommandPrompt); !prompt ||
			!relaySortedSetContains(r.snapshot.InitialCommandIDs, initial.CommandID) ||
			slices.ContainsFunc(r.snapshot.QueuedPrompts, func(queued core.QueuedRelayPrompt) bool {
				return queued.CommandID == initial.CommandID
			}) {
			continue
		}
		receipt, received := r.snapshot.HandledCommands[initial.CommandID]
		var wasDelivered bool
		switch {
		case !received:
			// A legacy pin prevents reseeding, but acceptance alone cannot
			// distinguish delivery from removal before dispatch.
			wasDelivered = false
		case receipt.Failure != nil && *receipt.Failure == "queued command was removed":
			wasDelivered = false
		default:
			_, promptOutcome := receipt.Outcome.(core.RelayCommandOutcomePrompt)
			// Receipts do not distinguish failure before/after start.
			// Preserve the delivered interpretation for every failure
			// except queue removal.
			wasDelivered = promptOutcome || receipt.Failure != nil
		}
		if !wasDelivered {
			continue
		}
		var createdAtMs int64
		if active := state.ActivePrompt; active != nil && active.CommandID == initial.CommandID {
			createdAtMs = active.CreatedAtMs
		}
		var accepted *uint64
		if received {
			ordinal := receipt.AcceptedOrdinal
			accepted = &ordinal
		}
		delivered = append(delivered, core.LiveQueuedCommand{
			CommandID: initial.CommandID,
			// Startup owns the original brief even after terminal receipt
			// compaction. Receipts decide delivery, never display content.
			Command:         initial.Command,
			CreatedAtMs:     createdAtMs,
			AcceptedOrdinal: accepted,
		})
	}
	liveQuestions := r.operatorAway.liveQuestions()
	questions := []core.ElicitationRequest{}
	questionWords := map[string]*core.ElicitationWords{}
	unavailable := 0
	for _, id := range slices.Sorted(maps.Keys(r.snapshot.PendingElicitations)) {
		body := r.snapshot.PendingElicitations[id]
		live, isLive := liveQuestions[id]
		if body != nil && isLive && reflect.DeepEqual(live.question, *body) {
			questions = append(questions, *body)
			if live.words != nil {
				questionWords[id] = live.words
			}
		}
		if isLive && body == nil {
			unavailable++
		}
	}
	var nativeAgentReplay *[]core.NativeAgent
	if r.snapshot.NativeAgentReplay != nil {
		replay := *r.snapshot.NativeAgentReplay
		agents := make([]core.NativeAgent, 0, len(replay))
		for _, id := range slices.Sorted(maps.Keys(replay)) {
			agents = append(agents, replay[id])
		}
		nativeAgentReplay = &agents
	}
	var evidence *core.NativeSessionUseEvidence
	if r.snapshot.NativeUseEvidence != nil {
		copied := *r.snapshot.NativeUseEvidence
		evidence = &copied
	}
	return core.LiveSessionBaseline{
		DeliveredInitialPrompts: delivered,
		State:                   state,
		FinishedKeyPins:         r.snapshot.PinnedFinishedKeys(),
		Queue:                   queue,
		Questions:               questions,
		QuestionWords:           questionWords,
		UnavailableQuestions:    unavailable,
		NativeAgentReplay:       nativeAgentReplay,
		NativeUseEvidence:       evidence,
	}, nil
}

// relaySortedSetContains is BTreeSet::contains on a sorted, unique slice.
func relaySortedSetContains(values []string, value string) bool {
	_, found := slices.BinarySearch(values, value)
	return found
}

// relaySortedSetInsert is BTreeSet::insert on a sorted, unique slice.
func relaySortedSetInsert(values []string, value string) []string {
	index, found := slices.BinarySearch(values, value)
	if found {
		return values
	}
	return slices.Insert(values, index, value)
}

// DurableRelayOpen is DurableRelay::open. The Unix worker is the only
// production caller.
func DurableRelayOpen(root, sessionID, relayVersion string) (*DurableRelay, error) {
	return durableRelayOpenWithHarness(root, sessionID, relayVersion, false, nil, nil, nil)
}

// DurableRelayOpenForHarness opens a live relay with its harness delivery
// mode established before restart recovery can settle interrupted turns.
func DurableRelayOpenForHarness(root, sessionID, relayVersion string, harness core.HarnessKind, initialCommands []core.InitialWorkerCommand) (*DurableRelay, error) {
	return durableRelayOpenWithHarness(root, sessionID, relayVersion, false, &harness, initialCommands, nil)
}

// DurableRelayOpenForHarnessWithParkedMove defers queue promotion until the
// destination session commits its Move prefix.
func DurableRelayOpenForHarnessWithParkedMove(root, sessionID, relayVersion string, harness core.HarnessKind, initialCommands []core.InitialWorkerCommand, parkedMove *core.ParkedMoveLaunch) (*DurableRelay, error) {
	return durableRelayOpenWithHarness(root, sessionID, relayVersion, false, &harness, initialCommands, parkedMove)
}

// DurableRelayOpenForCheckpoint opens existing durable state without
// promoting work onto a harness.
func DurableRelayOpenForCheckpoint(root, sessionID, relayVersion string) (*DurableRelay, error) {
	return DurableRelayOpenForCheckpointWithInitialCommands(root, sessionID, relayVersion, nil)
}

// DurableRelayOpenForCheckpointWithInitialCommands preserves launch receipt
// owners during checkpoint-only upgrades without seeding work.
func DurableRelayOpenForCheckpointWithInitialCommands(root, sessionID, relayVersion string, initialCommands []core.InitialWorkerCommand) (*DurableRelay, error) {
	isFile := func(name string) bool {
		info, err := os.Stat(filepath.Join(root, name))
		return err == nil && info.Mode().IsRegular()
	}
	if !isFile(core.RelayStateFile) && !isFile(core.RelayDBFile) {
		return nil, errors.New("checkpoint recovery requires existing relay state")
	}
	return durableRelayOpenWithHarness(root, sessionID, relayVersion, true, nil, initialCommands, nil)
}

func durableRelayDiscardQueuedPromptsBeforeStart(root, sessionID, commandID string) error {
	relay, err := durableRelayOpenWithHarness(root, sessionID, core.PackageVersion, true, nil, nil, nil)
	if err != nil {
		return err
	}
	defer relay.Shutdown()
	_, refusal, err := relay.submitCommand(commandID, core.RelayCommandClearQueuedPrompts{})
	if err != nil {
		return err
	}
	if refusal != nil {
		return fmt.Errorf("discard queued prompts before startup: %s", refusal.Message)
	}
	return nil
}

// readRelaySnapshot reads relay-state.json.
func readRelaySnapshot(statePath string) (core.RelaySnapshot, error) {
	bytes, err := os.ReadFile(statePath)
	if err != nil {
		return core.RelaySnapshot{}, fmt.Errorf("read %s: %w", statePath, err)
	}
	var snapshot core.RelaySnapshot
	if err := json.Unmarshal(bytes, &snapshot); err != nil {
		return core.RelaySnapshot{}, fmt.Errorf("parse %s: %w", statePath, err)
	}
	return snapshot, nil
}

// restoredRelaySnapshot is the first snapshot of a relay restored from a
// checkpoint, or a fresh one when nothing was restored.
func restoredRelaySnapshot(root, sessionID string) (core.RelaySnapshot, error) {
	snapshot := core.NewRelaySnapshot(sessionID)
	restored, err := readRestoredRelaySeed(root)
	if err != nil || restored == nil {
		return snapshot, err
	}
	snapshot.AssessmentContext = nil
	if len(restored.AssessmentState) > 0 && string(restored.AssessmentState) != "null" {
		state, err := core.CheckpointDecode(restored.AssessmentState)
		if err != nil {
			return snapshot, err
		}
		snapshot.LastReplyItemID = state.LastReplyItemID
		snapshot.LastReplyItemOrdinal = state.LastReplyItemOrdinal
		snapshot.LastReplyItemKnown = state.LastReplyItemKnown
		snapshot.ReplyEscapeItem = state.ReplyEscapeItem
		snapshot.ReplyEscape = state.ReplyEscape
		snapshot.AssessmentContext = state.Context
		snapshot.Assessment = state.Assessment
		snapshot.PendingRatings = state.PendingRatings
		snapshot.PublishedRatings = state.PublishedRatings
		snapshot.MessageStream = state.MessageStream
		snapshot.Continuation = state.Continuation
		snapshot.CapacityRetry = state.CapacityRetry
		snapshot.TurnCompletion = state.TurnCompletion
		if open := state.OpenRequest; open != nil {
			snapshot.Request = open.Request
			snapshot.PersonInputThrough = open.PersonInputThrough
		} else {
			seedLegacyOpenRequest(&snapshot)
		}
	}
	snapshot.LatestOrdinal = restored.EventFrontier
	if restored.NotificationStack != nil {
		snapshot.NotificationStack = *restored.NotificationStack
		seedMissingNotificationTime(&snapshot)
	} else {
		seedLegacyNotificationStack(&snapshot)
	}
	snapshot.LatestDigest = restored.EventFrontierDigest
	snapshot.AcknowledgedThrough = restored.EventFrontier
	snapshot.AcknowledgedDigest = restored.EventFrontierDigest
	snapshot.RecoveryFloorOrdinal = restored.EventFrontier
	snapshot.RecoveryFloorDigest = restored.EventFrontierDigest
	// The accepted model and effort the worker pins on its first bridge
	// start, exactly as it does after a restart.
	for key, value := range restored.AcceptedConfig {
		snapshot.Config[key] = value
	}
	// The cut has settled or recovered the old dispatch. Its command
	// attachment is local to that dispatch, not the seed.
	snapshot.PendingPromptContext = nil
	if restored.PendingPromptContext != nil {
		snapshot.PendingPromptContext = &core.PendingPromptContext{Text: *restored.PendingPromptContext, AttachedCommandID: nil}
	}
	snapshot.RestoredNativeSessionUnused = restored.NativeSessionUnused
	if evidence := restored.NativeUseEvidence; evidence != nil {
		snapshot.NativeSessionUsed = evidence.Usage == core.NativeSessionUseUsed
		copied := *evidence
		snapshot.NativeUseEvidence = &copied
	} else if restored.NativeSessionUnused {
		snapshot.RecordNativeUse(core.NativeSessionUseUnused)
	} else {
		snapshot.RecordNativeUse(core.NativeSessionUseUnknown)
	}
	for _, queued := range restored.QueuedPrompts {
		if !core.ValidCommandID(queued.CommandID) {
			return snapshot, errors.New("invalid restored queued command ID")
		}
		if len(queued.Content) == 0 {
			return snapshot, fmt.Errorf("restored queued command %s is empty", queued.CommandID)
		}
		if _, duplicate := snapshot.HandledCommands[queued.CommandID]; duplicate {
			return snapshot, fmt.Errorf("restored canonical session contains duplicate queued command %s", queued.CommandID)
		}
		var command core.RelayCommand
		switch queued.Kind.Kind {
		case core.CanonicalQueuedCommandKindSetConfig:
			command = core.RelayCommandSetConfig{Key: queued.Kind.Key, Value: queued.Kind.Value}
		default:
			prompt := make([]acpschema.ContentBlock, 0, len(queued.Content))
			for _, content := range queued.Content {
				var block acpschema.ContentBlock
				if err := json.Unmarshal(content, &block); err != nil {
					return snapshot, fmt.Errorf("decode ACP content for restored queued command %s: %w", queued.CommandID, err)
				}
				prompt = append(prompt, block)
			}
			command = core.RelayCommandPrompt{Prompt: prompt}
		}
		snapshot.HandledCommands[queued.CommandID] = core.HandledRelayCommand{
			AcceptedOrdinal: restored.EventFrontier,
		}
		snapshot.Dispatches[queued.CommandID] = core.RelayDispatchRecord{
			Command: command,
			State:   core.RelayDispatchStateQueued,
		}
		snapshot.QueuedPrompts = append(snapshot.QueuedPrompts, core.QueuedRelayPrompt{
			CommandID:   queued.CommandID,
			CreatedAtMs: queued.QueuedAtMs,
		})
	}
	snapshot.Steering = nil
	if steering := restored.UncertainSteering; steering != nil {
		snapshot.Steering = &core.SteeringOperation{
			CommandID:      steering.CommandID,
			ActivePromptID: steering.ActivePromptID,
			QueuedPromptID: steering.QueuedPromptID,
			Status:         core.SteeringStatusUnconfirmed,
			Message:        steering.Message,
		}
	}
	// The archived worker's mail, as the restore policy selected it. A
	// claimed context may name a prompt the controller admits later under
	// the same command ID; dispatch finds it there before that prompt starts.
	if mailbox := restored.Mailbox; mailbox != nil {
		snapshot.PendingMailboxEvents = mailbox.PendingEvents
		snapshot.DeliveredMailboxEventKeys = mailbox.DeliveredEventKeys
		snapshot.ReleasedFinishedKeys = mailbox.ReleasedFinishedKeys
		snapshot.FinishedKeyPins = mailbox.FinishedKeyPins
		snapshot.MailboxPromptContexts = mailbox.PromptContexts
		blocks := func(values []json.RawMessage) ([]acpschema.ContentBlock, error) {
			if values == nil {
				return nil, nil
			}
			decoded := make([]acpschema.ContentBlock, 0, len(values))
			for _, value := range values {
				var block acpschema.ContentBlock
				if err := json.Unmarshal(value, &block); err != nil {
					return nil, err
				}
				decoded = append(decoded, block)
			}
			return decoded, nil
		}
		pending, err := blocks(mailbox.QuotaInput.Pending)
		if err != nil {
			return core.RelaySnapshot{}, err
		}
		snapshot.QuotaInterruptedInput = pending
		snapshot.FrozenPromptContexts = mailbox.QuotaInput.FrozenPromptContexts
		if mailbox.QuotaInput.Steered != nil {
			snapshot.SteeredPromptContexts = make(map[string][]acpschema.ContentBlock, len(mailbox.QuotaInput.Steered))
			for _, id := range slices.Sorted(maps.Keys(mailbox.QuotaInput.Steered)) {
				steered, err := blocks(mailbox.QuotaInput.Steered[id])
				if err != nil {
					return core.RelaySnapshot{}, err
				}
				snapshot.SteeredPromptContexts[id] = steered
			}
		}
		if mailbox.QuotaInput.Claimed != nil {
			snapshot.QuotaPromptContexts = make(map[string][]acpschema.ContentBlock, len(mailbox.QuotaInput.Claimed))
			for _, id := range slices.Sorted(maps.Keys(mailbox.QuotaInput.Claimed)) {
				claimed, err := blocks(mailbox.QuotaInput.Claimed[id])
				if err != nil {
					return core.RelaySnapshot{}, err
				}
				snapshot.QuotaPromptContexts[id] = claimed
			}
		}
	}
	return snapshot, nil
}

// ensureStoreID assigns a durable 128-bit hex store identity if the snapshot
// has none, and reports whether it assigned one.
func ensureStoreID(snapshot *core.RelaySnapshot) (bool, error) {
	if snapshot.StoreID != nil {
		return false, nil
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return false, fmt.Errorf("generate worker store identity: %w", err)
	}
	// Rust formats u128::from_le_bytes(random) as 32 hex digits.
	slices.Reverse(random[:])
	storeID := hex.EncodeToString(random[:])
	snapshot.StoreID = &storeID
	return true, nil
}

// migrateLegacyRetryAssessment converts a shipped command-bound retry record
// into the turn-owned assessment state machine once, at upgrade or import
// time, and reports whether it did.
func migrateLegacyRetryAssessment(snapshot *core.RelaySnapshot) bool {
	migrated := snapshot.Assessment == nil && snapshot.RetryAssessment != nil
	if migrated {
		old := snapshot.RetryAssessment
		snapshot.RetryAssessment = nil
		var completion core.CompletionEvidence
		if old.Evidence.Completion != nil {
			completion = *old.Evidence.Completion
		} else {
			completion = core.CompletionEvidenceBounded("legacy_completed_turn", nil)
		}
		assessment := core.TurnAssessmentPending(old.CommandID, old.Ordinal, core.EpochMillis(), completion)
		evidence := old.Evidence
		assessment.Evidence = &evidence
		snapshot.Assessment = &assessment
	}
	return migrated
}

// upgradeRelaySnapshot upgrades an older snapshot in place. The stored
// frontier digests stay valid: each is recomputed with the formula matching
// the record's format. Newly owned state is seeded before the schema marker
// advances; the next persist writes the current version. The answer says
// whether the stored format was older, so the open persists the upgrade.
func upgradeRelaySnapshot(snapshot *core.RelaySnapshot) bool {
	if snapshot.FormatVersion < 23 {
		seedLegacyOpenRequest(snapshot)
	}
	if snapshot.FormatVersion < 24 && snapshot.HarnessTurn != nil {
		started := snapshot.Continuation.AutonomousTurnStarted
		snapshot.HarnessTurn.Autonomous = started != nil && *started == snapshot.HarnessTurn.FirstOrdinal
	}
	// This legacy field is read for the upgrade but is never serialized.
	snapshot.Continuation.AutonomousTurnStarted = nil
	// An older worker recorded a withdrawn continuation only as the quota
	// flag, so a retry stays blocked for a session already in that state at
	// upgrade.
	if snapshot.FormatVersion < 25 && snapshot.Continuation.QuotaSuppressed && snapshot.Continuation.WithdrawnOrdinal == nil {
		withdrawn := snapshot.LatestOrdinal
		snapshot.Continuation.WithdrawnOrdinal = &withdrawn
	}
	if snapshot.FormatVersion < 27 {
		seedLegacyNotificationStack(snapshot)
	}
	if snapshot.FormatVersion < 28 {
		// Old Moves had no explicit pins. Keep their acceptance receipts
		// until the daemon has reconciled its durable operation owner.
		snapshot.LegacyCommandRetention = true
	}
	if snapshot.FormatVersion < 32 {
		core.SeedLegacyDelegatedParentInstructions(snapshot)
	}
	if snapshot.FormatVersion < 35 {
		// These fields were not written before revision 35.
		snapshot.ReviewOpen = false
		snapshot.RecordedHandbacks = nil
		snapshot.LocallyReportedFinishes = nil
	}
	seedMissingNotificationTime(snapshot)
	upgraded := snapshot.FormatVersion < core.RelayStateVersion
	snapshot.FormatVersion = core.RelayStateVersion
	// Older snapshots can still identify a live turn, even though they did
	// not retain its start through subsequent background work.
	switch {
	case snapshot.ActivePrompt != nil:
		started := snapshot.ActivePrompt.StartedAtMs
		snapshot.ActivityTurnStartedAtMs = &started
	case snapshot.HarnessTurn != nil:
		started := snapshot.HarnessTurn.StartedAtMs
		snapshot.ActivityTurnStartedAtMs = &started
	}
	return upgraded
}

// relayPromptText is the text a prompt command carries, its text blocks
// joined by newlines; false for a command without a prompt.
func relayPromptText(command core.RelayCommand) (string, bool) {
	prompt, ok := core.RelayCommandPromptBlocks(command)
	if !ok {
		return "", false
	}
	var texts []string
	for _, block := range prompt {
		if block.Kind == acpschema.ContentBlockKindText && block.Text != nil {
			texts = append(texts, block.Text.Text)
		}
	}
	return strings.Join(texts, "\n"), true
}

func durableRelayOpenWithHarness(root, sessionID, relayVersion string, checkpointOnly bool, harness *core.HarnessKind, initialCommands []core.InitialWorkerCommand, parkedMove *core.ParkedMoveLaunch) (*DurableRelay, error) {
	if err := validateIdentifier(sessionID, "session ID"); err != nil {
		return nil, err
	}
	if err := core.CreateOwnerOnlyDirectory(root); err != nil {
		return nil, fmt.Errorf("create relay state directory %s: %w", root, err)
	}
	db, snapshot, err := relayDBOpenOrMigrate(root, sessionID)
	if err != nil {
		return nil, err
	}
	// Rust drops the database, with the relay it never finished building.
	var relay *DurableRelay
	opened := false
	defer func() {
		if opened {
			return
		}
		if relay != nil {
			relay.Shutdown()
		} else {
			db.close()
		}
	}()
	hotEvents, err := db.recentOutboxEvents(core.RelayHotEventCapacity)
	if err != nil {
		slog.Warn("could not warm relay hot events from outbox; starting with empty turn-context cache",
			"session_id", sessionID, "error", err.Error())
		hotEvents = nil
	}

	// Startup pins live until destroy. Upgrade from the lifetime prompt
	// watermark, which /clear never resets: startup's final brief is the
	// first accepted prompt, so that watermark proves the whole prefix.
	// Pre-watermark states use their legacy native-use proof instead.
	// Without it, retain only accepted receipt IDs and complete a crashed
	// selector prefix normally. Missing selectors are idempotent settings.
	// This also finishes migration first opened without launch arguments.
	for _, initial := range initialCommands {
		_, handled := snapshot.HandledCommands[initial.CommandID]
		if snapshot.LatestPromptAcceptedOrdinal != nil || snapshot.NativeSessionUsed || handled {
			snapshot.InitialCommandIDs = relaySortedSetInsert(snapshot.InitialCommandIDs, initial.CommandID)
		}
	}
	if err := core.EnsureSerializedBudget(snapshot.OperationalState(), core.RelayStateByteBudget, "relay operational state"); err != nil {
		return nil, err
	}

	steeringDeliveryMode := SteeringDeliveryModeAcp
	if harness != nil {
		steeringDeliveryMode = steeringDeliveryModeForHarness(*harness, false)
	}
	var startupCommands []core.InitialWorkerCommand
	if !checkpointOnly {
		startupCommands = slices.Clone(initialCommands)
	}
	var pendingParkedMove *core.ParkedMoveLaunch
	if parkedMove != nil {
		if _, done := snapshot.HandledCommands["parked-move:"+parkedMove.OperationID]; !done {
			pending := *parkedMove
			pendingParkedMove = &pending
		}
	}
	workerBuild := core.WorkerBuildID()
	relay = &DurableRelay{
		operatorAway:                  &OperatorAway{},
		root:                          root,
		relayVersion:                  relayVersion,
		workerBuild:                   &workerBuild,
		harnessLaunch:                 new(atomic.Pointer[harnessLaunchRecord]),
		ownChildren:                   &ObserverChildren{},
		checkpointOnly:                checkpointOnly,
		idleFloorMs:                   core.EpochMillis(),
		pendingParkedMove:             pendingParkedMove,
		reviewerAdmissions:            map[uint64]string{},
		activeMonitors:                map[string]ActiveMonitor{},
		initialCommands:               startupCommands,
		steeringDeliveryMode:          steeringDeliveryMode,
		durableAcknowledgedThrough:    snapshot.AcknowledgedThrough,
		acknowledgementGCPending:      snapshot.AcknowledgedThrough > 0,
		snapshot:                      snapshot,
		db:                            db,
		hotEvents:                     hotEvents,
		acpActivity:                   core.NewAcpActivityClock(),
		stepClock:                     &core.StepClock{},
		foregroundTools:               &core.ToolsInFlight{},
		turnContext:                   &transcript.TurnContext{},
		acceptedConfig:                NewShared(core.AcceptedSessionConfig{}),
		jevDisabled:                   core.DisabledByEnvironment(),
		loginIdentity:                 &ClaudeLoginIdentity{},
		airTasks:                      map[string]*AirTaskEntry{},
		claudePendingStops:            map[string]map[string]struct{}{},
		kimiBackgroundTasks:           map[string]KimiTaskEntry{},
		kimiActiveTaskIDs:             map[string]struct{}{},
		kimiNotificationTasksThisScan: map[string]struct{}{},
		kimiCountedTaskTerminations:   map[string]struct{}{},
		activeAgentTerminals:          map[string]core.ActiveAgentTerminal{},
		closedAgentTerminals:          map[string]struct{}{},
		agentTerminalToolCalls:        map[string]string{},
		knownBackgroundWork:           map[string]struct{}{},
	}
	// Startup already reads the active journal into the bounded hot window.
	// Reuse it: old sealed history must not make worker startup slow or fail.
	if !checkpointOnly {
		relay.restoreTurnContext()
	}
	relay.turnContext.SetAuthorizationContext(relay.snapshot.AuthorizationContext())
	relay.turnContext.SetTrustedUserInputs(relay.snapshot.TrustedUserInputsClone())
	relay.turnContext.SetDelegatedParentInstructions(&relay.snapshot)
	relay.turnContext.SetPriorGuardianReviews(relay.snapshot.PriorGuardianReviewsClone())
	// Live-only work cannot be reconstructed on reopen. Nor can replay prove
	// an idle transition that was not yet saved with the snapshot.
	relay.snapshot.ReopenParked()
	idle := relay.activityIsIdle()
	if relay.snapshot.ActivityWasIdle == nil || *relay.snapshot.ActivityWasIdle != idle {
		relay.snapshot.IdleSinceMs = nil
		relay.snapshot.ActivityWasIdle = &idle
	}
	if idle {
		relay.snapshot.ActivityTurnStartedAtMs = nil
	}
	if !core.ValueEqual(*relay.db.committedSnapshot(), relay.snapshot) {
		if err := relay.persistSnapshot(); err != nil {
			return nil, fmt.Errorf("save recovered worker snapshot: %w", err)
		}
	}
	// Complete an ACK's interrupted file collection before any startup append
	// can try sealing an acknowledged active file with no live span. Evidence
	// upgrades above are durable before their old files disappear.
	if err := relay.garbageCollectRelayHistory(); err != nil {
		return nil, err
	}
	if !checkpointOnly {
		if err := relay.returnMailboxHookLease(core.MailboxHookLeaseReturnReasonWorkerRestart); err != nil {
			return nil, err
		}
	}
	if err := relay.adoptUnqueuedQueueCommands(); err != nil {
		return nil, err
	}
	if err := relay.ensureInitialCommandsSucceeded(); err != nil {
		return nil, err
	}
	if err := relay.seedInitialCommands(); err != nil {
		return nil, err
	}
	if err := relay.recoverNonterminalCommands(); err != nil {
		return nil, err
	}
	if err := relay.ensureInitialCommandsSucceeded(); err != nil {
		return nil, err
	}
	if _, _, err := relay.promoteNextQueuedCommand(); err != nil {
		return nil, err
	}
	relay.rebuildLocalTurn()
	if !checkpointOnly {
		// No locator task survives a worker process. Record the final
		// no-result observation for any request interrupted by the restart.
		var pending []uint64
		for _, entry := range relay.snapshot.NotificationStack.Entries {
			if _, locating := entry.Message.(core.EntryMessageLocating); locating {
				pending = append(pending, entry.CompletedOrdinal)
			}
		}
		for _, completed := range pending {
			if _, err := relay.finishQuestionLocator(completed, nil); err != nil {
				return nil, err
			}
		}
	}
	opened = true
	return relay, nil
}

// restoreTurnContext rebuilds the process-local turn context from the hot
// window of the journal startup already read.
func (r *DurableRelay) restoreTurnContext() {
	// The queue observation may be collected before delivery. The durable
	// dispatch still owns the active prompt and its boundary. A nil value is
	// a prompt whose body is unavailable, distinct from an empty prompt.
	prompts := map[string]*string{}
	for id, dispatch := range r.snapshot.Dispatches {
		if text, ok := relayPromptText(dispatch.Command); ok {
			prompts[id] = &text
		}
	}
	ensurePrompt := func(commandID string) {
		if _, ok := prompts[commandID]; !ok {
			prompts[commandID] = nil
		}
	}
	// The relay owner persists autonomous identity in the open turn and its
	// settled record; native starts inside prompts are not assistant-message
	// boundaries.
	autonomousStarts := map[uint64]struct{}{}
	if turn := r.snapshot.AutonomousHarnessTurn(); turn != nil {
		autonomousStarts[turn.FirstOrdinal] = struct{}{}
	}
	// Terminal records retain command kinds after dispatch bodies are gone.
	// Their starts still establish boundaries; an unavailable body stays
	// distinct from an empty prompt.
	for _, event := range r.hotEvents {
		switch observation := event.Observation.(type) {
		case core.RelayObservationHarnessTurnSettled:
			if observation.Autonomous != nil {
				autonomousStarts[observation.Autonomous.StartOrdinal] = struct{}{}
			}
		case core.RelayObservationCommandCompleted:
			_, promptOutcome := observation.Outcome.(core.RelayCommandOutcomePrompt)
			if (observation.Command != nil && *observation.Command == core.RelayCommandKindPrompt) || promptOutcome {
				ensurePrompt(observation.CommandID)
			}
		case core.RelayObservationCommandRejected:
			if observation.Command == core.RelayCommandKindPrompt {
				ensurePrompt(observation.CommandID)
			}
		case core.RelayObservationCommandInterrupted:
			if observation.Command == core.RelayCommandKindPrompt {
				ensurePrompt(observation.CommandID)
			}
			if observation.ContinuationID != nil {
				ensurePrompt(*observation.ContinuationID)
			}
		default:
		}
	}
	earlierHistoryOmitted := (len(r.hotEvents) == 0 || r.hotEvents[0].Ordinal > 1) && r.snapshot.LatestOrdinal > 0
	if earlierHistoryOmitted {
		r.turnContext.MarkEarlierHistoryOmitted()
	}
	for _, event := range r.hotEvents {
		if _, ok := autonomousStarts[event.Ordinal]; ok {
			r.turnContext.ObserveAutonomousTurnStart()
		}
		if queued, ok := event.Observation.(core.RelayObservationCommandQueued); ok {
			if text, ok := relayPromptText(queued.Command); ok {
				prompts[queued.CommandID] = &text
			}
		}
		var prompt *string
		delivered := false
		if commandID, ok := transcript.DeliveredPromptCommandID(event.Observation); ok {
			prompt, delivered = prompts[commandID]
			delete(prompts, commandID)
		} else if completed, ok := event.Observation.(core.RelayObservationCommandCompleted); ok {
			delete(prompts, completed.CommandID)
		}
		if delivered {
			commandID, _ := transcript.DeliveredPromptCommandID(event.Observation)
			r.turnContext.ObservePromptDelivery(&commandID, prompt)
		} else {
			r.turnContext.ObserveRelay(event.Observation, nil)
		}
	}
	// The latest persisted human instructions govern every turn, including
	// mailbox wakes and restart continuations. Use what remains in that
	// history, without matching an executing request ID.
	if history := r.snapshot.AuthorizationContext(); history != nil {
		r.turnContext.RestoreUserPromptTail(history)
	}
}

// seedInitialCommands completes the creation prefix before publishing any
// control endpoint. The final prompt's receipt proves the entire prefix was
// journaled. Once a turn has run, receipt compaction must never cause
// initialization again.
func (r *DurableRelay) seedInitialCommands() error {
	if len(r.initialCommands) == 0 {
		return nil
	}
	last := r.initialCommands[len(r.initialCommands)-1]
	if relaySortedSetContains(r.snapshot.InitialCommandIDs, last.CommandID) {
		return nil
	}
	if _, prompt := last.Command.(core.RelayCommandPrompt); !prompt || last.Optional {
		return errors.New("initial input must end with the original prompt")
	}
	commands := slices.Clone(r.initialCommands)
	for position, initial := range commands {
		if _, setConfig := initial.Command.(core.RelayCommandSetConfig); position+1 != len(commands) && !setConfig {
			return errors.New("initial input before the brief must be configuration")
		}
		if relaySortedSetContains(r.snapshot.InitialCommandIDs, initial.CommandID) {
			continue
		}
		_, refusal, err := r.submitCommand(initial.CommandID, initial.Command)
		if err != nil {
			return err
		}
		if refusal != nil {
			return fmt.Errorf("initialize worker command %s: %s", initial.CommandID, refusal.Message)
		}
		r.snapshot.InitialCommandIDs = relaySortedSetInsert(r.snapshot.InitialCommandIDs, initial.CommandID)
	}
	// No endpoint is published during seeding. A crash before this write
	// recovers the accepted IDs from their ordinary journal receipts.
	return r.persistSnapshot()
}

// ensureInitialCommandsSucceeded: a failed required creation command cannot
// release the original brief or any follow-up. Its journaled failure also
// stops a restarted worker.
func (r *DurableRelay) ensureInitialCommandsSucceeded() error {
	for _, initial := range r.initialCommands {
		if _, setConfig := initial.Command.(core.RelayCommandSetConfig); initial.Optional || !setConfig {
			continue
		}
		receipt, ok := r.snapshot.HandledCommands[initial.CommandID]
		if ok && receipt.Failure != nil {
			// A typed startup failure: the worker exits with it in
			// worker-exit.json before the brief is released.
			return core.WorkerHarnessStartupFailure{
				Message: fmt.Sprintf("initial worker command %s (%s) failed: %s",
					initial.CommandID, relayCommandKindDebug(core.RelayCommandKindOf(initial.Command)), *receipt.Failure),
			}
		}
	}
	return nil
}

// relayCommandKindDebug renders a command kind as Rust's {:?} does: the
// variant name.
func relayCommandKindDebug(kind core.RelayCommandKind) string {
	var name strings.Builder
	for _, word := range strings.Split(string(kind), "_") {
		if word != "" {
			name.WriteString(strings.ToUpper(word[:1]) + word[1:])
		}
	}
	return name.String()
}

// adoptUnqueuedQueueCommands adopts queueable commands that an earlier relay
// format accepted outside the durable queue. Configuration changes used to
// dispatch through the control path, so a command accepted just before an
// upgrade would otherwise stay accepted forever without ever being promoted.
func (r *DurableRelay) adoptUnqueuedQueueCommands() error {
	type acceptedQueued struct {
		accepted uint64
		queued   core.QueuedRelayPrompt
	}
	var adopted []acceptedQueued
	for _, commandID := range slices.Sorted(maps.Keys(r.snapshot.Dispatches)) {
		dispatch := r.snapshot.Dispatches[commandID]
		if dispatch.State != core.RelayDispatchStateQueued ||
			!core.RelayCommandIsQueueEntry(dispatch.Command) ||
			slices.ContainsFunc(r.snapshot.QueuedPrompts, func(queued core.QueuedRelayPrompt) bool {
				return queued.CommandID == commandID
			}) {
			continue
		}
		handled, ok := r.snapshot.HandledCommands[commandID]
		if !ok {
			continue
		}
		adopted = append(adopted, acceptedQueued{
			accepted: handled.AcceptedOrdinal,
			queued: core.QueuedRelayPrompt{
				CommandID:   commandID,
				CreatedAtMs: core.EpochMillis(),
			},
		})
	}
	if len(adopted) == 0 {
		return nil
	}
	ordered := make([]acceptedQueued, 0, len(r.snapshot.QueuedPrompts)+len(adopted))
	for _, queued := range r.snapshot.QueuedPrompts {
		var accepted uint64
		if handled, ok := r.snapshot.HandledCommands[queued.CommandID]; ok {
			accepted = handled.AcceptedOrdinal
		}
		ordered = append(ordered, acceptedQueued{accepted: accepted, queued: queued})
	}
	ordered = append(ordered, adopted...)
	slices.SortStableFunc(ordered, func(a, b acceptedQueued) int {
		return cmp.Compare(a.accepted, b.accepted)
	})
	queue := make([]core.QueuedRelayPrompt, 0, len(ordered))
	for _, entry := range ordered {
		queue = append(queue, entry.queued)
	}
	r.snapshot.QueuedPrompts = queue
	return r.persistSnapshot()
}

// originatingCommandID is called while the worker owner is held through
// durable tool admission.
func (r *DurableRelay) originatingCommandID() (string, bool) {
	if prompt := r.snapshot.ActivePrompt; prompt != nil {
		return prompt.CommandID, true
	}
	if turn := r.snapshot.AutonomousHarnessTurn(); turn != nil {
		return core.HarnessTurnID(turn.FirstOrdinal), true
	}
	return "", false
}

func (r *DurableRelay) OperationalState() core.RelayOperationalState {
	state := r.snapshot.OperationalState()
	if kind, limited := core.CurrentRateLimit(); limited {
		state.JevRateLimit = &kind
	}
	ready := r.isAcpReady()
	state.ACPReady = &ready
	state.CheckpointOnly = r.checkpointOnly
	state.SteeringSupported = r.EffectiveSteeringSupported()
	if r.mailboxDeliveryMode != nil {
		mode := *r.mailboxDeliveryMode
		state.MailboxDelivery = &mode
	}
	if r.reviewTools != nil {
		offered := *r.reviewTools
		state.ReviewTools = &offered
	}
	controls := r.turnControls()
	state.TurnControls = &controls
	if at, ok := r.acpActivity.LastAtMs(); ok {
		state.LastACPActivityAtMs = &at
	}
	state.CurrentStepStartedAtMs = r.stepClock.StartedAtMs()
	terminals := make([]core.ActiveAgentTerminal, 0, len(r.activeAgentTerminals))
	for _, id := range slices.Sorted(maps.Keys(r.activeAgentTerminals)) {
		terminals = append(terminals, r.activeAgentTerminals[id])
	}
	state.ActiveAgentTerminals = terminals
	state.NativeAgentCount = r.nativeAgentCount()
	state.ClearContext = r.supportsClearContext()
	state.BackgroundCommands = r.backgroundCommands()
	if r.backgroundWorkKnown != nil {
		known := *r.backgroundWorkKnown
		state.BackgroundWorkKnown = &known
	}
	// Answer the activity question once, here, where every fact is in hand.
	// Consumers read this instead of each deriving their own.
	facts := r.ActivityFacts()
	state.ExpectedContinuation = facts.ExpectedContinuation
	state.InferredIdleSinceMs = facts.InferredIdleSinceMs
	state.TurnImminent = facts.TurnImminent
	state.BackgroundNeeded = facts.BackgroundNeeded
	state.WorkLiveness = r.publishedWorkLiveness(core.EpochMillis())
	state.Activity = core.Classify(&facts)
	if count := len(facts.ToolsInFlight); count > 0 {
		started := facts.ToolsInFlight[count-1].StartedAtMs
		state.ForegroundToolStartedAtMs = &started
	}
	state.ToolsInFlight = facts.ToolsInFlight
	// The worker alone decides whether it still owes a retry of a failed
	// turn (the durable intent, apart from its submit gate); the daemon only
	// reads the answer. authentication_retry_waiting is retired.
	if r.verdictHarness != nil && *r.verdictHarness == core.HarnessKindClaude {
		_, state.HeldLoginFingerprint = r.loginIdentity.snapshot()
	} else {
		state.HeldLoginFingerprint = r.loginIdentity.fileFingerprint()
	}
	if _, rejected, ok := r.authenticationRetryIntent(); ok {
		state.AuthenticationRetryIntent = &rejected
	}
	return state
}

// harnessLaunchRecord is the current launch record, or nil while no
// harness is configured.
func (r *DurableRelay) harnessLaunchRecord() *harnessLaunchRecord {
	if r.harnessLaunch == nil {
		return nil
	}
	return r.harnessLaunch.Load()
}

// isAcpReady is whether the ACP process is configured: derived from the
// launch record's presence, never stored beside it.
func (r *DurableRelay) isAcpReady() bool {
	return r.harnessLaunchRecord() != nil
}

func (r *DurableRelay) setAcpReady(ready bool) {
	if r.harnessLaunch == nil {
		return
	}
	if !ready {
		r.harnessLaunch.Store(nil)
		return
	}
	// A second configuration of an open session is not a new harness: the
	// instant stays that of the first, or work started in between would read
	// as part of the harness. The pending root and helpers follow
	// readiness: a reconfiguration promotes what its preparation recorded,
	// and while no harness is configured there is no record at all.
	launch := r.harnessLaunchPending
	launch.ReadyMs = max(core.EpochMillis(), 1)
	if current := r.harnessLaunchRecord(); current != nil {
		launch.ReadyMs, launch.bridgeStart = current.ReadyMs, current.bridgeStart
	}
	r.harnessLaunch.Store(&launch)
}

// recordBridgeStart records a bridge that began to start at beganMs as pid,
// for promotion when its session is configured. The first one this worker
// starts also fixes the instant before which no agent ran under it.
func (r *DurableRelay) recordBridgeStart(beganMs int64, pid uint32) {
	if r.firstBridgeBeganMs == 0 {
		r.firstBridgeBeganMs = beganMs
	}
	r.harnessLaunchPending.bridgeStart = bridgeStart{BeganMs: beganMs, FirstBeganMs: r.firstBridgeBeganMs, BridgePID: pid}
}

// HarnessLaunchClock is the current harness launch record — readiness,
// install root and declared lazy helpers in one immutable value — shared
// with connections that observe work, which load it once per scan.
func (r *DurableRelay) HarnessLaunchClock() *atomic.Pointer[harnessLaunchRecord] {
	return r.harnessLaunch
}

// SetHarnessLaunch records this launch's managed harness install root
// and declared lazy helpers (zero when the launch managed none) for
// promotion when the harness session is configured; the configuration
// instant is stamped at promotion. Written under the relay lock at
// preparation time, so a root is never read before the readiness it
// belongs to. It replaces the start of an earlier bridge: until the new one
// is recorded, the start is unknown.
func (r *DurableRelay) SetHarnessLaunch(launch harnessLaunchRecord) {
	r.harnessLaunchPending = launch
}

// ClearAcpReadiness: a stopped bridge cannot become ready again until its
// replacement configures.
func (r *DurableRelay) ClearAcpReadiness() {
	r.setAcpReady(false)
	r.steeringSupported = nil
	r.automaticSteering = false
	r.parkToolBlocker = nil
}

// SetSteeringSupported publishes the current harness's steering support
// without changing the journal.
func (r *DurableRelay) SetSteeringSupported(supported *bool) {
	r.steeringSupported = supported
}

// EffectiveSteeringSupported is the steering capability combining ACP
// support with hook-based delivery.
func (r *DurableRelay) EffectiveSteeringSupported() *bool {
	if r.steeringSupported == nil {
		return nil
	}
	var supported bool
	switch r.steeringDeliveryMode {
	case SteeringDeliveryModeHookPostToolBatch:
		supported = true
	case SteeringDeliveryModeHookTurnEnd:
		supported = false
	default:
		supported = *r.steeringSupported
	}
	return &supported
}

func (r *DurableRelay) supportsClearContext() bool {
	if r.verdictHarness == nil {
		return false
	}
	switch *r.verdictHarness {
	case core.HarnessKindCodex, core.HarnessKindClaude, core.HarnessKindKimi, core.HarnessKindAntigravity:
		return true
	default:
	}
	return false
}

// SetAutomaticSteering allows the relay to steer queued prompts into the
// running turn itself.
func (r *DurableRelay) SetAutomaticSteering(enabled bool) {
	r.automaticSteering = enabled
}

// SetSteeringDeliveryMode selects steering delivery for the configured
// harness and staged profile. The safe turn-end mode is selected before
// worker admission opens; preparation upgrades it only after verifying a
// usable hook marker.
func (r *DurableRelay) SetSteeringDeliveryMode(harness core.HarnessKind, boundaryHook bool) {
	r.steeringDeliveryMode = steeringDeliveryModeForHarness(harness, boundaryHook)
}

// SetMailboxDeliveryMode sets when a Codex session's mailbox messages may
// reach it, from the provider in its staged configuration. The PostToolUse
// drain and the published operational state both read this one field.
func (r *DurableRelay) SetMailboxDeliveryMode(mode core.MailboxDeliveryMode) {
	r.mailboxDeliveryMode = &mode
}

func (r *DurableRelay) updateMailboxDeliveryMode(mode *core.MailboxDeliveryMode) {
	r.mailboxDeliveryMode = mode
}

// SetReviewTools records whether the harness about to start is given the
// `mj-review` tools.
func (r *DurableRelay) SetReviewTools(offered bool) {
	r.reviewTools = &offered
}

func (r *DurableRelay) inPlaceMoveHoldActive() bool {
	return r.snapshot.InPlaceMoveHold != nil
}

// turnInProgress is the relay-owned turn boundary shared by command
// promotion, checkpoint admission, and background-work accounting. Activity
// classification also presents an in-progress /clear as a turn, but that
// command must be allowed to promote itself when the session is otherwise
// idle.
func (r *DurableRelay) turnInProgress() bool {
	return r.snapshot.ActivePrompt != nil || r.snapshot.HarnessTurn != nil
}

// ActivityFacts is every fact that bears on whether this session is working.
//
// The idle clock runs on every journal append, so this assembles the facts
// directly rather than through a whole operational state, which would clone
// the session's configuration once per streamed chunk. It must stay
// identical to RelayOperationalState.Facts, which is what the daemon reads;
// worker_facts_match_the_published_state pins them together.
func (r *DurableRelay) ActivityFacts() core.ActivityFacts {
	backgroundCommands := r.backgroundCommands()
	backgroundCount := len(backgroundCommands) + r.nativeAgentCount()
	r.turnContext.SetCounts(backgroundCount, len(r.snapshot.QueuedPrompts))
	var promptStartedAtMs *int64
	if prompt := r.snapshot.ActivePrompt; prompt != nil {
		started := prompt.StartedAtMs
		promptStartedAtMs = &started
	} else {
		promptStartedAtMs = r.snapshot.ClearContextStartedAtMs()
	}
	var harnessTurnStartedAtMs *int64
	if turn := r.snapshot.HarnessTurn; turn != nil {
		started := turn.StartedAtMs
		harnessTurnStartedAtMs = &started
	}
	var backgroundStartedAtMs *int64
	noteStart := func(started int64) {
		if backgroundStartedAtMs == nil || started < *backgroundStartedAtMs {
			backgroundStartedAtMs = &started
		}
	}
	for _, command := range backgroundCommands {
		noteStart(command.StartedAtMs)
	}
	for _, shell := range r.snapshot.ActiveUserShells {
		if shell.StartedAtMs != nil {
			noteStart(*shell.StartedAtMs)
		}
	}
	var backgroundWorkKnown *bool
	if r.backgroundWorkKnown != nil {
		known := *r.backgroundWorkKnown
		backgroundWorkKnown = &known
	}
	acpReady := r.isAcpReady()
	var lastACPActivityAtMs *int64
	if at, ok := r.acpActivity.LastAtMs(); ok {
		lastACPActivityAtMs = &at
	}
	facts := core.ActivityFacts{
		Execution:                  r.snapshot.Execution,
		PromptStartedAtMs:          promptStartedAtMs,
		HarnessTurnStartedAtMs:     harnessTurnStartedAtMs,
		TurnStartedAtMs:            r.snapshot.ActivityTurnStartedAtMs,
		QueuedCommands:             core.SteeringOperationQueuedWorkCount(r.snapshot.Steering, core.QueuedRelayPromptIDs(r.snapshot.QueuedPrompts)),
		SteeringSettling:           r.snapshot.Steering != nil && r.snapshot.Steering.IsSettling(),
		ToolsInFlight:              r.foregroundTools.Snapshot(),
		BackgroundStartedAtMs:      backgroundStartedAtMs,
		BackgroundCommands:         backgroundCount,
		AntigravityTaskStartedAtMs: core.BackgroundCommandOldestAntigravityTaskStart(backgroundCommands),
		ActiveUserShells:           len(r.snapshot.ActiveUserShells),
		ActiveAgentTerminals:       len(r.activeAgentTerminals),
		GoalActive:                 r.snapshot.Goal.Active(),
		GoalRunning:                r.snapshot.Goal.Running(),
		GoalPendingResume:          r.snapshot.Goal.PendingResume != nil,
		GoalDecision:               r.snapshot.Goal.Decision != nil,
		GoalSynchronized:           r.snapshot.Goal.Synchronized(),
		BackgroundWorkKnown:        backgroundWorkKnown,
		AcpReady:                   &acpReady,
		CheckpointOnly:             r.checkpointOnly,
		CheckpointBarrier:          r.snapshot.CheckpointBarrier != nil,
		CapacityRetryArmed:         r.snapshot.CapacityRetry != nil && !r.snapshot.CapacityRetry.Submitted,
		LastAcpActivityAtMs:        lastACPActivityAtMs,
		CurrentStepStartedAtMs:     r.stepClock.StartedAtMs(),
		IdleSinceMs:                r.snapshot.IdleSinceMs,
		TurnImminent:               promptStartedAtMs == nil && harnessTurnStartedAtMs == nil && r.turnImminent(core.EpochMillis()),
	}
	runningAgents := []string{}
	for _, id := range slices.Sorted(maps.Keys(r.snapshot.NativeAgents)) {
		if r.snapshot.NativeAgents[id].State == core.NativeAgentStateRunning {
			runningAgents = append(runningAgents, id)
		}
	}
	r.turnContext.SetBackgroundInventory(backgroundCommands, runningAgents)
	facts.ExpectedContinuation, facts.InferredIdleSinceMs, facts.BackgroundNeeded =
		r.repliedVerdict.inference(r.turnContext.Generation(), &facts)
	return facts
}

// turnImminent is whether nowMs falls in the window a settled background task
// opens for the turn that answers it, which ends at a deadline fixed when the
// window opened. Claude's settle only counts until the turn it promised has
// started, so not when a turn has started since. The settle, the deadline and
// nowMs all come from this process's clock; nobody else can judge them.
func (r *DurableRelay) turnImminent(nowMs int64) bool {
	var deadline int64
	switch settled := r.taskSettledAtMs; {
	case r.kimiTaskWindowDeadlineAtMs != nil:
		deadline = *r.kimiTaskWindowDeadlineAtMs
	case settled != nil && (r.snapshot.ActivityTurnStartedAtMs == nil || *settled >= *r.snapshot.ActivityTurnStartedAtMs):
		deadline = core.SaturatingAddInt64(*settled, core.ImminentTurnWindowMs)
	default:
		return false
	}
	// More than a whole window left means the clock was set back.
	remaining := core.SaturatingSubInt64(deadline, nowMs)
	return remaining >= 0 && remaining <= core.ImminentTurnWindowMs
}

// activityIsIdle is whether the session's idle clock should be running: the
// same classification every other part of Mjolnir uses.
func (r *DurableRelay) activityIsIdle() bool {
	facts := r.ActivityFacts()
	state := core.Classify(&facts)
	return state.IsIdle()
}

// refreshIdleClock updates only at activity mutations, never when a viewer
// reads status.
func (r *DurableRelay) refreshIdleClock(nowMs int64) bool {
	idle := r.activityIsIdle()
	previous := r.snapshot.ActivityWasIdle
	if previous != nil && *previous == idle {
		return false
	}
	r.snapshot.IdleSinceMs = nil
	if idle && previous != nil && !*previous {
		r.snapshot.IdleSinceMs = &nowMs
	}
	if idle {
		r.snapshot.ActivityTurnStartedAtMs = nil
	}
	r.snapshot.ActivityWasIdle = &idle
	return true
}

func (r *DurableRelay) persistActivityTransition() error {
	// The one place background work gains members: every change to it ends
	// here, journaled or not.
	if err := r.noteBackgroundWork(); err != nil {
		return err
	}
	if r.refreshIdleClock(core.EpochMillis()) {
		if err := r.persistSnapshot(); err != nil {
			return fmt.Errorf("persist session idle transition: %w", err)
		}
	}
	r.serviceLiveBaselines()
	return nil
}

// SetWorkerBuild sets the worker-input compatibility identity served in
// hello.
func (r *DurableRelay) SetWorkerBuild(build *string) {
	r.workerBuild = build
}

// SetHarnessTurnPolicy chooses whether agent output with no prompt in flight
// opens a turn.
func (r *DurableRelay) SetHarnessTurnPolicy(policy HarnessTurnPolicy) {
	r.harnessTurns = policy
}

func (r *DurableRelay) usesClaudeHarnessTurns() bool {
	return r.harnessTurns == HarnessTurnPolicyClaudeAdapter
}

// setManagedSubagent: launch metadata owns this fact, including older
// environment-only launches.
func (r *DurableRelay) setManagedSubagent(managed bool) error {
	if r.snapshot.ManagedSubagent != managed {
		if _, err := r.RecordObservation(core.RelayObservationManagedSubagentConfigured{Managed: managed}); err != nil {
			return err
		}
	}
	if err := r.settleLocalQuota(); err != nil {
		return err
	}
	return r.suppressChildAssessment()
}

// watchedWork is the latest finished turn's work processes while some may
// still be alive, with the identities the worker's watcher recounts.
func (r *DurableRelay) watchedWork() (core.WorkLiveness, []core.ProcessIdentity, bool) {
	liveness := r.snapshot.WorkLiveness
	if liveness == nil || liveness.Alive == 0 {
		return core.WorkLiveness{}, nil, false
	}
	facts := r.finishedTurnFacts(liveness.CompletedOrdinal)
	if facts == nil {
		return core.WorkLiveness{}, nil, false
	}
	processes := facts.Processes.Known()
	if processes == nil {
		return core.WorkLiveness{}, nil, false
	}
	return *liveness, slices.Clone(processes.Identities), true
}

// finishedTurnFacts is what was observed when the latest finished turn ended,
// or nil when completedOrdinal names another turn. A prompted turn's facts are
// in its handled command; an autonomous harness turn's are on its settlement.
func (r *DurableRelay) finishedTurnFacts(completedOrdinal uint64) *core.WorkFacts {
	completion := r.snapshot.TurnCompletion
	if completion == nil || completion.CompletedOrdinal != completedOrdinal {
		return nil
	}
	handled, ok := r.snapshot.HandledCommands[completion.CommandID]
	if prompt, isPrompt := handled.Outcome.(core.RelayCommandOutcomePrompt); ok && isPrompt {
		return prompt.WorkFacts
	}
	if work := r.snapshot.HarnessTurnWork; work != nil && work.CompletedOrdinal == completedOrdinal {
		return &work.Facts
	}
	return nil
}

// publishedWorkLiveness is the recorded liveness with the worker's word on
// whether the wait for those processes has lasted long enough. Both the end of
// the turn and nowMs come from this host's clock.
func (r *DurableRelay) publishedWorkLiveness(nowMs int64) *core.WorkLiveness {
	if r.snapshot.WorkLiveness == nil {
		return nil
	}
	published := *r.snapshot.WorkLiveness
	facts := r.finishedTurnFacts(published.CompletedOrdinal)
	waitedOut := facts != nil && core.SaturatingSubInt64(nowMs, int64(facts.ObservedAtMs)) >= core.HoldGiveUpMs
	published.WaitedOut = &waitedOut
	return &published
}

// recordWorkLiveness publishes a recount, unless the turn it counts is no
// longer the current one, the count has not changed, or the relay is sealed:
// the stop that follows ends these processes. Returns whether it was recorded.
func (r *DurableRelay) recordWorkLiveness(liveness core.WorkLiveness) (bool, error) {
	current := r.snapshot.WorkLiveness
	changed := current != nil && current.CompletedOrdinal == liveness.CompletedOrdinal && current.Alive != liveness.Alive && !r.isQuiesced()
	if changed {
		if _, err := r.RecordObservation(core.RelayObservationWorkLivenessChanged{Liveness: liveness}); err != nil {
			return false, err
		}
	}
	return changed, nil
}

func (r *DurableRelay) SetTurnVerdictHarness(harness core.HarnessKind) {
	r.verdictHarness = &harness
	if _, ok := r.turnContext.DecisionLog(); !ok {
		log, err := core.DecisionLogOpen(filepath.Join(r.root, "jev-decisions"))
		if err != nil {
			slog.Warn("Jev diagnostic log unavailable", "error", err)
		} else {
			r.decisionLog = &log
			r.turnContext.SetDecisionLog(log)
		}
	}
	r.turnContext.SetSessionID(r.snapshot.SessionID)
	r.publishAssessmentDiagnostic()
}

// Shutdown ends the relay's ownership of what it holds open, as dropping the
// Rust relay does. Every record queued for the Jev decision log is written
// before it returns, and tasks still holding the log can write no more, so
// nothing lands in the root after its owner is done with it. The database
// closes and releases its exclusive lock, so the root can be opened again.
// Calling it again has no further effect.
func (r *DurableRelay) Shutdown() {
	if r.decisionLog != nil {
		r.decisionLog.Close()
	}
	// Rust's drop also closes the database, which releases its exclusive
	// lock.
	r.db.close()
}

func (r *DurableRelay) TurnContext() *transcript.TurnContext {
	return r.turnContext
}

// AcceptedConfig is the accepted model and effort shared with the ACP
// runtime. See AdoptLaunch.
func (r *DurableRelay) AcceptedConfig() *Shared[core.AcceptedSessionConfig] {
	return r.acceptedConfig
}

func (r *DurableRelay) AcpActivityClock() core.AcpActivityClock {
	return r.acpActivity
}

func (r *DurableRelay) StepClock() *core.StepClock {
	return r.stepClock
}

// ToolsInFlight is the tool calls the agent has open. Shared, not copied:
// the ACP driver's stall watchdog reads exactly what this relay records.
func (r *DurableRelay) ToolsInFlight() *core.ToolsInFlight {
	return r.foregroundTools
}

// Root is the directory holding this relay's durable state.
func (r *DurableRelay) Root() string {
	return r.root
}

// NewestAcceptedWorkOrdinal is the journal ordinal of the newest work this
// worker accepted: a prompt, or a turn the harness started on its own. Zero
// before any. The worker's own answer to whether work arrived after a
// finish.
func (r *DurableRelay) NewestAcceptedWorkOrdinal() uint64 {
	var newest uint64
	if ordinal := r.snapshot.LatestPromptAcceptedOrdinal; ordinal != nil {
		newest = *ordinal
	}
	if ordinal := r.snapshot.LastHarnessTurnStartedOrdinal; ordinal != nil {
		newest = max(newest, *ordinal)
	}
	return newest
}

func (r *DurableRelay) LatestOrdinal() uint64 {
	return r.snapshot.LatestOrdinal
}

func (r *DurableRelay) LatestDigest() string {
	return r.snapshot.LatestDigest
}

func (r *DurableRelay) AcknowledgedThrough() uint64 {
	return r.snapshot.AcknowledgedThrough
}

func (r *DurableRelay) AcknowledgedDigest() string {
	return r.snapshot.AcknowledgedDigest
}

func (r *DurableRelay) EventsAfter(afterOrdinal uint64, afterDigest string) ([]core.RelayEvent, error) {
	return r.db.eventsAfter(afterOrdinal, afterDigest, r.snapshot.RetainedThrough(), r.snapshot.RetainedDigest())
}

func (r *DurableRelay) NativeSessionMayHaveHistory() bool {
	return r.NativeSessionHistory() == NativeSessionHistoryMayHaveHistory
}

// NativeSessionHistory classifies native history using the durable evidence,
// including after ACK pruning.
func (r *DurableRelay) NativeSessionHistory() NativeSessionHistory {
	dispatched := false
	for _, dispatch := range r.snapshot.Dispatches {
		if dispatch.PromptMayHaveReachedAgent() {
			dispatched = true
			break
		}
	}
	if evidence := r.snapshot.NativeUseEvidence; evidence != nil {
		// Before the restored worker opens its first harness session,
		// native_session_id is still nil while the seed's archived evidence
		// is already present. Honor RestoredNativeSessionUnused so an unused
		// restored session can still take LoadBeforeReplace.
		if r.snapshot.NativeSessionID == nil {
			if evidence.Version == 1 && evidence.Usage == core.NativeSessionUseUnused &&
				r.snapshot.RestoredNativeSessionUnused && !dispatched {
				return NativeSessionHistoryLoadBeforeReplace
			}
			return NativeSessionHistoryMayHaveHistory
		}
		if evidence.Version != 1 ||
			r.snapshot.NativeSessionID == nil || evidence.NativeSessionID != *r.snapshot.NativeSessionID ||
			evidence.Usage != core.NativeSessionUseUnused ||
			dispatched {
			return NativeSessionHistoryMayHaveHistory
		}
		switch {
		case evidence.OpenedOrdinal != nil:
			return NativeSessionHistoryCreatedHereUnused
		case r.snapshot.RestoredNativeSessionUnused:
			return NativeSessionHistoryLoadBeforeReplace
		default:
			return NativeSessionHistoryMayHaveHistory
		}
	}
	if r.snapshot.NativeSessionUsed || dispatched {
		return NativeSessionHistoryMayHaveHistory
	}
	opened := r.snapshot.NativeSessionOpenedOrdinal
	switch {
	// History below the recovery floor was archived. A thread opened above
	// it could never have contributed to that history.
	case opened != nil && *opened > r.snapshot.RecoveryFloorOrdinal:
		return NativeSessionHistoryCreatedHereUnused
	// The checkpoint hint only reflects visible user prompts. The harness
	// can still have history from a mailbox wake.
	case opened == nil && r.snapshot.RestoredNativeSessionUnused:
		return NativeSessionHistoryLoadBeforeReplace
	default:
		return NativeSessionHistoryMayHaveHistory
	}
}

// RestoredNativeSessionUnused is whether the checkpoint this relay was
// restored from shows that the native session it continues never received a
// prompt, while no session has opened here yet.
func (r *DurableRelay) RestoredNativeSessionUnused() bool {
	return r.snapshot.RestoredNativeSessionUnused && r.snapshot.NativeSessionOpenedOrdinal == nil
}

// MarkNativeSessionUsed records that the native thread has been used and can
// never be replaced. Persisted immediately: the evidence is live ACP
// traffic, and a worker that dies right after it must not come back
// believing the thread empty.
func (r *DurableRelay) MarkNativeSessionUsed() error {
	if evidence := r.snapshot.NativeUseEvidence; evidence != nil &&
		evidence.Version == 1 &&
		r.snapshot.NativeSessionID != nil && evidence.NativeSessionID == *r.snapshot.NativeSessionID &&
		evidence.Usage == core.NativeSessionUseUsed {
		return nil
	}
	next := r.snapshot.Clone()
	next.NativeSessionUsed = true
	next.RecordNativeUse(core.NativeSessionUseUsed)
	// Mark any ready checkpoint cut spoiled before persistence can fail so an
	// already-used native session cannot be archived as unused.
	if !reflect.DeepEqual(next.NativeUseEvidence, r.snapshot.NativeUseEvidence) &&
		r.snapshot.CheckpointReadyThrough != nil && r.snapshot.CheckpointBarrier != nil {
		barrier := *r.snapshot.CheckpointBarrier
		r.cutSpoiledFor = &barrier
	}
	return r.commitSnapshot(next)
}

// RecordObservation journals an observation. While a checkpoint barrier
// holds its cut, one that can wait is held until the barrier ends and the
// current frontier is returned (see relay_checkpoint_hold.go).
func (r *DurableRelay) RecordObservation(observation core.RelayObservation) (uint64, error) {
	if r.isQuiesced() {
		return 0, errors.New("relay session is quiescing")
	}
	return r.recordAdmittedObservation(observation)
}

func (r *DurableRelay) recordAdmittedObservation(observation core.RelayObservation) (uint64, error) {
	observation, err := r.holdObservation(observation)
	if err != nil {
		return 0, err
	}
	if observation == nil {
		return r.snapshot.LatestOrdinal, nil
	}
	if native, ok := observation.(core.RelayObservationNativeAgent); ok {
		if update, ok := native.Event.(core.NativeAgentEventUpdate); ok {
			sessionID := update.SessionID
			r.consumeClaudeStopAcknowledgement(&sessionID, &update.Update)
		}
	}
	if update, ok := observation.(core.RelayObservationSessionUpdate); ok {
		buffered, err := r.bufferSessionText(nil, &update.Update)
		if err != nil {
			return 0, err
		}
		if buffered {
			return r.snapshot.LatestOrdinal, nil
		}
	}
	var acpReady, sessionSetup *bool
	ready, notReady := true, false
	switch observation.(type) {
	case core.RelayObservationSessionConfigured:
		acpReady, sessionSetup = &ready, &notReady
	case core.RelayObservationAgentInitialized:
		acpReady, sessionSetup = &notReady, &ready
	case core.RelayObservationSessionRestarted, core.RelayObservationClosing, core.RelayObservationClosed:
		acpReady, sessionSetup = &notReady, &notReady
	case core.RelayObservationSessionOpened:
		sessionSetup = &notReady
	default:
	}
	ordinal, err := r.appendRelayEvent(nil, observation)
	if err != nil {
		return 0, err
	}
	if acpReady != nil {
		r.setAcpReady(*acpReady)
	}
	if sessionSetup != nil {
		r.sessionSetup = *sessionSetup
	}
	return ordinal, nil
}

// coalesceFlushBytes is the size at which buffered streamed text is
// journaled: a chunk this large, or a buffer grown to it, goes out at once.
const coalesceFlushBytes = 16 * 1024

// coalesceFlushDelay is how long a buffered chunk waits for an adjacent one
// before it is journaled: by the coordinator's timer, or by the next chunk
// that arrives after the deadline, so a stream that never pauses cannot
// hold its first chunk back.
const coalesceFlushDelay = 50 * time.Millisecond

// bufferSessionText holds a streamed text chunk to join the next adjacent
// one, and reports whether it did. A chunk that cannot be joined flushes the
// buffered one first, and a chunk of coalesceFlushBytes or more is never
// buffered.
func (r *DurableRelay) bufferSessionText(commandID *string, update *acpschema.SessionUpdate) (bool, error) {
	var chunk *acpschema.ContentChunk
	switch update.Kind {
	case acpschema.SessionUpdateKindAgentMessageChunk:
		chunk = update.AgentMessageChunk
	case acpschema.SessionUpdateKindAgentThoughtChunk:
		chunk = update.AgentThoughtChunk
	default:
	}
	if chunk == nil || chunk.Content.Kind != acpschema.ContentBlockKindText || chunk.Content.Text == nil {
		return false, nil
	}
	newText := chunk.Content.Text
	bytes := len(newText.Text)
	merged := false
	if pending := r.pendingTextChunk; pending != nil {
		var old *acpschema.ContentChunk
		if pending.update.Kind == update.Kind && relayOptionalStringEqual(pending.commandID, commandID) {
			switch update.Kind {
			case acpschema.SessionUpdateKindAgentMessageChunk:
				old = pending.update.AgentMessageChunk
			case acpschema.SessionUpdateKindAgentThoughtChunk:
				old = pending.update.AgentThoughtChunk
			default:
			}
		}
		if old != nil &&
			core.SaturatingAddUint64(uint64(pending.bufferedBytes), uint64(bytes)) <= coalesceFlushBytes &&
			(old.MessageID == nil) == (chunk.MessageID == nil) &&
			(old.MessageID == nil || *old.MessageID == *chunk.MessageID) &&
			core.TranscriptValuesEqual(old.Meta, chunk.Meta) &&
			old.Content.Kind == acpschema.ContentBlockKindText && old.Content.Text != nil &&
			core.TranscriptValuesEqual(old.Content.Text.Annotations, newText.Annotations) &&
			core.TranscriptValuesEqual(old.Content.Text.Meta, newText.Meta) {
			old.Content.Text.Text += newText.Text
			pending.bufferedBytes += bytes
			merged = true
		}
	}
	if !merged {
		if err := r.flushPendingTextChunk(); err != nil {
			return false, err
		}
		if bytes >= coalesceFlushBytes {
			return false, nil
		}
		r.pendingTextChunk = &bufferedSessionChunk{
			commandID:       core.DeepClone(commandID),
			update:          core.DeepClone(*update),
			bufferedBytes:   bytes,
			firstBufferedAt: time.Now(),
		}
	}
	if pending := r.pendingTextChunk; pending != nil &&
		(pending.bufferedBytes >= coalesceFlushBytes || time.Since(pending.firstBufferedAt) >= coalesceFlushDelay) {
		if err := r.flushPendingTextChunk(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// pendingTextChunkDeadline is when the buffered chunk has waited long
// enough to be journaled by itself.
func (r *DurableRelay) pendingTextChunkDeadline() (time.Time, bool) {
	if r.pendingTextChunk == nil {
		return time.Time{}, false
	}
	return r.pendingTextChunk.firstBufferedAt.Add(coalesceFlushDelay), true
}

// flushPendingTextChunk journals the buffered chunk. A failure that left the
// frontier where it was keeps the chunk buffered for the next attempt.
func (r *DurableRelay) flushPendingTextChunk() error {
	pending := r.pendingTextChunk
	if pending == nil {
		return nil
	}
	r.pendingTextChunk = nil
	before := r.snapshot.LatestOrdinal
	_, err := r.appendRelayEvent(pending.commandID, core.RelayObservationSessionUpdate{Update: core.DeepClone(pending.update)})
	if err != nil && r.snapshot.LatestOrdinal == before {
		r.pendingTextChunk = pending
	}
	return err
}

// flushForCleanShutdown journals what the relay holds in memory only: the
// buffered text, the acknowledgement, and the collection that follows it.
func (r *DurableRelay) flushForCleanShutdown() error {
	if !r.ClosePending() {
		if err := r.EndCheckpointHold(); err != nil {
			return err
		}
		if err := r.settleHeldWrites(); err != nil {
			return err
		}
	}
	if err := r.flushPendingTextChunk(); err != nil {
		return err
	}
	if r.snapshot.AcknowledgedThrough > r.durableAcknowledgedThrough {
		if err := r.persistSnapshot(); err != nil {
			return err
		}
	}
	return r.finishAcknowledgementGC()
}

func (r *DurableRelay) RecordSessionUpdate(update acpschema.SessionUpdate) (uint64, error) {
	if r.isQuiesced() {
		return 0, errors.New("relay session is quiescing")
	}
	return r.recordAdmittedSessionUpdate(update)
}

func (r *DurableRelay) recordAdmittedSessionUpdate(update acpschema.SessionUpdate) (uint64, error) {
	// An ACP file edit arrives as the whole file before and the whole file
	// after. Store the patch between them instead: nothing downstream
	// reconstructs a file from those copies, and the patch is proportional
	// to the edit rather than to the file. See core diff.go.
	switch update.Kind {
	case acpschema.SessionUpdateKindToolCall:
		if update.ToolCall != nil {
			call := *update.ToolCall
			call.Content = slices.Clone(call.Content)
			core.CompactToolCallContent(call.Content)
			update.ToolCall = &call
		}
	case acpschema.SessionUpdateKindToolCallUpdate:
		if update.ToolCallUpdate != nil && update.ToolCallUpdate.Content != nil {
			call := *update.ToolCallUpdate
			call.Content = slices.Clone(call.Content)
			core.CompactToolCallContent(call.Content)
			update.ToolCallUpdate = &call
		}
	default:
	}
	// A notification that changes no agent work waits for a ready checkpoint
	// barrier to end; see relay_checkpoint_hold.go.
	held, err := r.holdSessionUpdate(update)
	if err != nil {
		return 0, err
	}
	if held == nil {
		return r.snapshot.LatestOrdinal, nil
	}
	update = *held
	nativeAfter := r.snapshot.Goal
	if _, err := nativeAfter.Apply(&update); err != nil {
		return 0, err
	}
	resumeRunning := false
	if update.Kind == acpschema.SessionUpdateKindSessionInfoUpdate && update.SessionInfoUpdate != nil &&
		update.SessionInfoUpdate.Meta != nil {
		if value, ok := update.SessionInfoUpdate.Meta.Get("execution"); ok {
			encoded, err := jsonvalue.Marshal(value)
			if err != nil {
				return 0, err
			}
			var execution core.GoalExecution
			if err := json.Unmarshal(encoded, &execution); err != nil {
				return 0, err
			}
			resumeRunning = execution.Status == "running" &&
				nativeAfter.Execution != nil && reflect.DeepEqual(*nativeAfter.Execution, execution)
		}
	}
	resumesGoal := func(pending PendingNativeResume) bool {
		return pending.goal == nil ||
			(nativeAfter.Snapshot != nil && nativeAfter.Snapshot.SameGoal(pending.goal))
	}
	resumedNative := resumeRunning && slices.ContainsFunc(r.pendingNativeResumes, resumesGoal)
	codex := r.harnessTurns == HarnessTurnPolicyCodexAdapter
	codexEnd := codex && r.snapshot.HarnessTurn != nil && r.snapshot.Goal.Running() &&
		!sameRunningCodexTurn(&r.snapshot.Goal, &nativeAfter)
	codexStart := codex && nativeAfter.Running() && (!r.snapshot.Goal.Running() || codexEnd)
	// A successor can arrive before the old idle update. Close the old
	// transcript and interrupt target before recording the new start.
	if codexEnd && codexStart {
		if err := r.settleCodexTurn(); err != nil {
			return 0, err
		}
	}
	if codexStart || (resumedNative && r.snapshot.HarnessTurn == nil) {
		if _, err := r.appendRelayEvent(nil, core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()}); err != nil {
			return 0, err
		}
	}
	// Arrival after the marker does not associate an idle update with this
	// resume. Only running proof or an explicit goal change settles it.
	var goalReport any
	goalReported := false
	if update.Kind == acpschema.SessionUpdateKindSessionInfoUpdate && update.SessionInfoUpdate != nil &&
		update.SessionInfoUpdate.Meta != nil {
		goalReport, goalReported = core.GoalMeta(update.SessionInfoUpdate.Meta)
	}
	explicitlyCleared := goalReported && goalReport == nil
	kept := r.pendingNativeResumes[:0]
	for _, pending := range r.pendingNativeResumes {
		settled := explicitlyCleared ||
			(goalReported && pending.goal != nil &&
				(nativeAfter.Snapshot == nil ||
					!nativeAfter.Snapshot.SameGoal(pending.goal) ||
					(pending.goal.Status != nativeAfter.Snapshot.Status && !nativeAfter.Snapshot.Active())))
		if !(settled || (resumedNative && r.snapshot.HarnessTurn != nil && resumesGoal(pending))) {
			kept = append(kept, pending)
		}
	}
	clear(r.pendingNativeResumes[len(kept):])
	r.pendingNativeResumes = kept
	claude := r.harnessTurns == HarnessTurnPolicyClaudeAdapter
	// A stop we requested is acknowledged with a plain chunk and nothing
	// else: no model cycle runs, so no result would ever settle a turn
	// opened for it. Consume the expectation and keep the line.
	var owner *string
	if r.snapshot.NativeSessionID != nil {
		id := *r.snapshot.NativeSessionID
		owner = &id
	}
	ack := claude && r.consumeClaudeStopAcknowledgement(owner, &update)
	// The adapter publishes notices as agent text at times no model cycle
	// runs. Such text is a notice row of its own, so it neither opens a turn
	// that nothing would end nor joins the previous reply.
	if claude && !ack {
		if message, ok := r.noticeOutsideAnyTurn(&update); ok {
			return r.recordAdmittedObservation(core.RelayObservationNotice{Message: message})
		}
	}
	if claude && !ack && r.opensHarnessTurn(&update) {
		if err := r.openHarnessTurnIfAllowed(); err != nil {
			return 0, err
		}
	}
	ordinal, err := r.recordAdmittedObservation(core.RelayObservationSessionUpdate{Update: update})
	if err != nil {
		return 0, err
	}
	// A Claude turn settles on its SDK result instead, in ClaudeTurnResult:
	// the adapter's origin marker is left out when a cycle produced no
	// assistant usage.
	if codexEnd && !codexStart {
		if err := r.settleCodexTurn(); err != nil {
			return 0, err
		}
	}
	return ordinal, nil
}

func sameRunningCodexTurn(before, after *core.GoalState) bool {
	return before.Running() && after.Running() && relayOptionalStringEqual(before.Execution.TurnID, after.Execution.TurnID)
}

func (r *DurableRelay) settleCodexTurn() error {
	origin := "codex"
	return r.settleHarnessTurn(&origin, "end_turn")
}

// claudeResultSettlesTurn is whether a Claude cycle result ends the open
// harness turn. Since claude-agent-acp 0.101.1 (#1455), an announced task
// owns its boundary: raw results can precede its final output or belong to a
// previous cycle, and only that task's terminal edge may release its turn.
func (r *DurableRelay) claudeResultSettlesTurn() bool {
	return r.harnessTurns == HarnessTurnPolicyClaudeAdapter &&
		r.snapshot.ActivePrompt == nil &&
		r.snapshot.HarnessTurn != nil &&
		!r.announcedHarnessTurn()
}

// Capture work at the end of an autonomous turn. A successor that is
// already running would contribute its own work to the observation.
func (r *DurableRelay) needsAutonomousTurnCapture(event core.RuntimeEvent) bool {
	if r.snapshot.ActivePrompt != nil || r.snapshot.AutonomousHarnessTurn() == nil {
		return false
	}
	switch event := event.(type) {
	case core.RuntimeEventClaudeTurnResult:
		return r.claudeResultSettlesTurn()
	case core.RuntimeEventAirTaskChanged:
		return r.airUpdateSettlesTurn(event.SessionID, event.Update)
	case core.RuntimeEventSessionUpdate:
		if r.harnessTurns != HarnessTurnPolicyCodexAdapter || !r.snapshot.Goal.Running() {
			return false
		}
		var update acpschema.SessionUpdate
		if json.Unmarshal(event.Update, &update) != nil {
			return false
		}
		after := r.snapshot.Goal
		_, err := after.Apply(&update)
		return err == nil && !after.Running()
	default:
	}
	return false
}

// OfferSettleFacts hands the facts observed for the event about to be
// applied to the relay. Replaces whatever an earlier event was given.
func (r *DurableRelay) OfferSettleFacts(facts *core.WorkFacts) {
	r.pendingSettleFacts = facts
}

// ClaudeTurnResult: Claude Code ended a model cycle that did not end one of
// Mjolnir's prompts. If a turn Claude Code started on its own is open, this
// result is its boundary, whatever started the cycle.
func (r *DurableRelay) ClaudeTurnResult(result *core.ClaudeTurnResult) error {
	if !r.claudeResultSettlesTurn() {
		return nil
	}
	origin := "human"
	if result.OriginKind != nil {
		origin = *result.OriginKind
	}
	stopReason := "end_turn"
	if result.IsError {
		stopReason = promptErrorStopReason
	}
	return r.settleHarnessTurn(&origin, stopReason)
}

// announcedHarnessTurn: the announced task owns completion unless an
// unanswered user stop overrides it.
func (r *DurableRelay) announcedHarnessTurn() bool {
	turn := r.snapshot.HarnessTurn
	if turn == nil {
		return false
	}
	for _, entry := range r.airTasks {
		if ordinal, ok := entry.turnOrdinal(); ok && ordinal == turn.FirstOrdinal {
			return true
		}
	}
	return false
}

// UnansweredHarnessTurnStop is the first ordinal of the open Claude harness
// turn a stop was applied to, while nothing has answered that stop yet.
// Claude Code answers a stop of a running cycle with the cycle's result; a
// turn it never ran gets no answer, so the coordinator ends it after
// HarnessTurnStopGrace. The snapshot owns the stop: a journal event records
// it, so it is the same on every path and after a restart.
func (r *DurableRelay) UnansweredHarnessTurnStop() (uint64, bool) {
	if r.harnessTurns != HarnessTurnPolicyClaudeAdapter && r.harnessTurns != HarnessTurnPolicyAntigravity {
		return 0, false
	}
	turn := r.snapshot.AutonomousHarnessTurn()
	if turn == nil {
		return 0, false
	}
	stop := r.snapshot.CancellingHarnessTurn
	if stop == nil || !stop.Applied || stop.FirstOrdinal != turn.FirstOrdinal {
		return 0, false
	}
	return turn.FirstOrdinal, true
}

// EndUnansweredHarnessTurnStop ends the harness turn a stop was applied to,
// if it is still open. A user stop overrides even an announced task that
// never reports its end. Returns whether a turn was ended.
func (r *DurableRelay) EndUnansweredHarnessTurnStop(firstOrdinal uint64) (bool, error) {
	if ordinal, ok := r.UnansweredHarnessTurnStop(); !ok || ordinal != firstOrdinal {
		return false, nil
	}
	slog.Warn("The harness did not answer a stop of its autonomous turn; ending the turn",
		"session_id", r.snapshot.SessionID, "first_ordinal", firstOrdinal)
	origin := "stop_unanswered"
	if err := r.settleHarnessTurn(&origin, "cancelled"); err != nil {
		return false, err
	}
	return true, nil
}

// configurationRequestInFlight is whether a request that configures the
// session, rather than a prompt, is waiting for the harness's answer. The
// Claude adapter publishes some notices as agent text while it answers such
// a request: a switch to a model without Auto mode sends "Auto mode
// unavailable". No model cycle runs for it, so no result would ever end a
// turn opened for that text.
func (r *DurableRelay) configurationRequestInFlight() bool {
	for _, dispatch := range r.snapshot.Dispatches {
		if dispatch.State != core.RelayDispatchStateInFlight {
			continue
		}
		switch dispatch.Command.(type) {
		case core.RelayCommandSetConfig, core.RelayCommandSetSessionMode, core.RelayCommandRestoreExecutionMode:
			return true
		default:
		}
	}
	return false
}

// A result can beat CancelApplied, and a claimed stop can still be rejected
// in the ACP inbox, so a stop in flight counts once the session accepted it.
func (r *DurableRelay) harnessStopStarted(ordinal uint64) bool {
	stop := r.snapshot.CancellingHarnessTurn
	if stop == nil || stop.FirstOrdinal != ordinal {
		return false
	}
	if stop.Applied {
		return true
	}
	dispatch, ok := r.snapshot.Dispatches[r.acpStopID]
	return ok && dispatch.State == core.RelayDispatchStateInFlight
}

func (r *DurableRelay) settleHarnessTurn(origin *string, stopReason string) error {
	var settledOrdinal *uint64
	if turn := r.snapshot.HarnessTurn; turn != nil {
		first := turn.FirstOrdinal
		settledOrdinal = &first
	}
	workFacts := r.pendingSettleFacts
	r.pendingSettleFacts = nil
	var autonomous *core.SettledHarnessTurn
	if turn := r.snapshot.AutonomousHarnessTurn(); turn != nil && r.snapshot.ActivePrompt == nil {
		reason := stopReason
		if r.harnessStopStarted(turn.FirstOrdinal) {
			reason = "cancelled"
		}
		autonomous = &core.SettledHarnessTurn{
			StartOrdinal: turn.FirstOrdinal,
			StopReason:   reason,
			WorkFacts:    workFacts,
		}
	}
	// The reportability decision needs the turn's own reason and facts after
	// the event applies; the event consumes them.
	type settledReport struct {
		startOrdinal uint64
		stopReason   string
		workFacts    *core.WorkFacts
	}
	var settled *settledReport
	if autonomous != nil {
		settled = &settledReport{
			startOrdinal: autonomous.StartOrdinal,
			stopReason:   autonomous.StopReason,
			workFacts:    core.DeepClone(autonomous.WorkFacts),
		}
	}
	ordinal, err := r.appendRelayEvent(nil, core.RelayObservationHarnessTurnSettled{
		Autonomous: autonomous,
		Origin:     origin,
		// The projection cannot see active_prompt, so the event has to carry
		// whether a prompt of ours is still running.
		PromptInFlight: r.snapshot.ActivePrompt != nil,
	})
	if err != nil {
		return err
	}
	if r.acpStopTurn != nil {
		r.acpStopTurn.end()
		r.acpStopTurn = nil
	}
	// Settlement and detachment share the relay owner lock. Keep task IDs as
	// tombstones so late terminal updates cannot claim a successor. Late
	// output may open an unannounced turn after its raw result; a fresh Stop
	// still ends that turn through the same grace fallback.
	for _, entry := range r.airTasks {
		if entry.state.Kind != AirTaskStateKindTurn {
			continue
		}
		ordinal := entry.state.TurnOrdinal
		if (ordinal == nil) == (settledOrdinal == nil) && (ordinal == nil || *ordinal == *settledOrdinal) {
			entry.state.TurnOrdinal = nil
		}
	}
	if err := r.persistActivityTransition(); err != nil {
		return err
	}
	// Strictly after any promotion the append performed: an autonomous turn
	// is reportable only when nothing newer took over the session.
	r.pendingLocalFinish = nil
	if settled != nil {
		r.pendingLocalFinish = r.autonomousLocalFinish(settled.startOrdinal, settled.stopReason, settled.workFacts, ordinal)
	}
	return nil
}

// outputOutsideAnyTurn is whether agent output arriving now belongs to no
// turn: no prompt runs, no harness turn is open, and the session is either
// still being set up or answering a configuration request. The Claude
// adapter reports its Auto mode fallback as agent text at both times: while
// a resumed session loads and its model is applied (R8-4), and while it
// answers a live model change (R4-2, R8-5).
func (r *DurableRelay) outputOutsideAnyTurn() bool {
	return (r.sessionSetup || r.configurationRequestInFlight()) &&
		r.snapshot.ActivePrompt == nil &&
		r.snapshot.HarnessTurn == nil
}

// noticeOutsideAnyTurn is the notice row for agent text that belongs to no
// turn, without the adapter's Markdown emphasis, which a notice row would
// show literally.
func (r *DurableRelay) noticeOutsideAnyTurn(update *acpschema.SessionUpdate) (string, bool) {
	if !r.outputOutsideAnyTurn() {
		return "", false
	}
	text, ok := agentChunkText(update)
	if !ok {
		return "", false
	}
	message := strings.TrimSpace(strings.ReplaceAll(text, "**", ""))
	return message, message != ""
}

// opensHarnessTurn is whether this update reveals the harness working with
// nothing of Hel's in flight, which is what opens a harness-initiated turn.
// Output that arrives while a configuration request waits for its answer
// belongs to that request, and output while the session is set up belongs
// to no turn.
func (r *DurableRelay) opensHarnessTurn(update *acpschema.SessionUpdate) bool {
	// A tool update refines a call the adapter already announced. When a
	// cycle ends, the adapter fails its unfinished calls ("Claude stopped
	// this tool call before it ran.") after the result, and no cycle would
	// end a turn opened for that status. Checked against claude-agent-acp
	// 0.94.0 dist/tool-calls/renderer.js (unfinished) on 2026-10-23; the file
	// is unchanged in 0.97.0. Our terminal inventory/card is not evidence of
	// a parent model cycle: a child may request it while the parent remains
	// idle. Reannouncing a retired call also cannot establish a new cycle.
	return isAgentOutput(update) &&
		update.Kind != acpschema.SessionUpdateKindToolCallUpdate &&
		!(update.Kind == acpschema.SessionUpdateKindToolCall &&
			(core.IsFallbackTerminalToolCall(update.ToolCall) ||
				r.foregroundTools.IsRetired(string(update.ToolCall.ToolCallID)))) &&
		r.canOpenHarnessTurn()
}

// canOpenHarnessTurn is the shared admission decision for Claude output and
// autonomous spawns.
func (r *DurableRelay) canOpenHarnessTurn() bool {
	return r.snapshot.ActivePrompt == nil &&
		r.snapshot.HarnessTurn == nil &&
		!r.sessionSetup &&
		!r.configurationRequestInFlight() &&
		r.snapshot.Execution != core.RelayExecutionStateClosing &&
		r.snapshot.Execution != core.RelayExecutionStateClosed
}

// openHarnessTurnIfAllowed opens the one durable boundary shared by output
// and turn announcements.
func (r *DurableRelay) openHarnessTurnIfAllowed() error {
	if !r.canOpenHarnessTurn() {
		return nil
	}
	// New work invalidates a ready checkpoint cut. Replaying earlier held
	// writes may itself open a turn, so ask the owner again afterwards.
	if err := r.EndCheckpointHold(); err != nil {
		return err
	}
	if r.canOpenHarnessTurn() {
		r.taskSettledAtMs = nil
		// The gap this window described ends when a turn opens.
		r.kimiTaskWindowDeadlineAtMs = nil
		if _, err := r.appendRelayEvent(nil, core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()}); err != nil {
			return err
		}
	}
	return nil
}

// KimiNativeTurnsChanged applies one monitor scan of Kimi's native turn
// changes in journal order.
//
// The monitor holds the relay lock across the whole batch, so a replacement
// (`turn.ended(1)` followed by the next `turn.prompt` in one append,
// including the deferred mailbox-wake turn that opens right after a
// notification turn) settles its predecessor and opens its successor
// without an observable idle gap before queue promotion. The durable journal
// order is therefore settle, start, then any promoted command.
func (r *DurableRelay) KimiNativeTurnsChanged(turns []KimiNativeTurn) error {
	if r.harnessTurns != HarnessTurnPolicyKimiNative ||
		r.snapshot.Execution == core.RelayExecutionStateClosing ||
		r.snapshot.Execution == core.RelayExecutionStateClosed {
		return nil
	}
	for index := range turns {
		if err := r.applyKimiNativeTurn(&turns[index], false); err != nil {
			return err
		}
	}
	return nil
}

func (r *DurableRelay) applyKimiNativeTurn(turn *KimiNativeTurn, heldAlreadyCounted bool) error {
	// A held successor can change state (for example it ends) before the
	// prompt boundary applies it; keep that state for the held start.
	for index := range r.kimiHeldNativeTurns {
		if r.kimiHeldNativeTurns[index].IsSameTurn(turn) {
			// A held successor is live work by definition: the record that
			// updates it (for example its end) may still carry the baseline
			// flag of the complete scan that first materialized it. Keep the
			// live provenance so the boundary opens (and settles) it instead
			// of consuming it as history.
			updated := turn.clone()
			updated.Baseline = false
			r.kimiHeldNativeTurns[index] = updated
			return nil
		}
	}

	reclassifyAsLive := false
	if r.kimiNativeTurn != nil {
		attribution := *r.kimiNativeTurn
		if attribution.turn.IsSameTurn(turn) {
			// Kimi can announce one turn first as a plain `turn.started` and
			// only later as its notification `turn.prompt`. The follower
			// merges the origin onto the same identity.
			originUpgraded := turn.Notification && !attribution.turn.Notification
			switch {
			case attribution.owner == kimiNativeTurnOwnerPrompt && originUpgraded:
				if r.snapshot.ActivePrompt != nil {
					// The prompt still owns the boundary, but the turn is
					// Kimi's own work: hold the successor for the boundary
					// instead of leaving it prompt-owned.
					r.kimiNativeTurn = nil
					r.holdKimiSuccessor(turn)
					return nil
				}
				// The boundary passed between the split records; classify
				// the now-known notification turn as live.
				r.kimiNativeTurn = nil
				reclassifyAsLive = true
			case attribution.owner == kimiNativeTurnOwnerPrompt:
				r.kimiNativeTurn.turn = turn.clone()
				return nil
			case attribution.owner == kimiNativeTurnOwnerHarness:
				if originUpgraded {
					// The turn was already harness work, but its notification
					// origin arrived late (a split `turn.started` ->
					// `turn.prompt`). It is the matching successor: consume
					// exactly one pending termination now. Repetition is a
					// no-op because the stored turn is notification from here
					// on.
					r.noteKimiNotificationTurn(turn)
				}
				if turn.Ended {
					return r.settleKimiNativeTurn(turn)
				}
				r.kimiNativeTurn.turn = turn.clone()
				return nil
			case attribution.owner == kimiNativeTurnOwnerConsumedAtPromptBoundary && originUpgraded:
				// The split origin reveals that the turn the prompt boundary
				// consumed was Kimi's notification turn. The boundary has
				// passed, so treat it as a live opener.
				r.kimiNativeTurn = nil
				reclassifyAsLive = true
			default:
				return nil
			}
		} else {
			switch attribution.owner {
			case kimiNativeTurnOwnerPrompt:
				// The prompt owns the boundary. A newer turn while it runs is
				// a successor: hold it until the prompt's terminal event. A
				// baseline turn is history from a complete scan, not a
				// successor of this prompt.
				if !turn.Baseline {
					r.holdKimiSuccessor(turn)
				}
				return nil
			case kimiNativeTurnOwnerHarness:
				// Never leave a harness turn open past its native end. A batch
				// carries its final record first and settles it with its own
				// reason.
				replaced := attribution.turn
				if err := r.settleKimiNativeTurn(&replaced); err != nil {
					return err
				}
			default:
				r.kimiNativeTurn = nil
			}
		}
	}

	if !reclassifyAsLive {
		// Replayed relay state can hold a harness turn with no native
		// attribution (worker restart): adopt this scan's turn as its
		// identity first, then settle it if the journal says it ended.
		if r.snapshot.HarnessTurn != nil {
			r.kimiNativeTurn = &kimiNativeTurnAttribution{turn: turn.clone(), owner: kimiNativeTurnOwnerHarness}
			if turn.Ended {
				return r.settleKimiNativeTurn(turn)
			}
			return nil
		}

		if turn.Baseline && turn.Ended {
			// A complete scan's ended turn is history: it happened before
			// this worker could observe it, so it must not publish a finish.
			r.kimiNativeTurn = &kimiNativeTurnAttribution{turn: turn.clone(), owner: kimiNativeTurnOwnerConsumedHistory}
			return nil
		}
	}

	// A configuration request owns the boundary exactly like a prompt:
	// every native turn observed meanwhile is a successor in journal order
	// and waits for the request's terminal event. The same queue serves both
	// barriers, so multiple turns cannot overwrite one slot.
	if r.snapshot.ActivePrompt == nil && r.configurationRequestInFlight() {
		r.holdKimiSuccessor(turn)
		return nil
	}

	// An opener that is still open is handled identically whether it came
	// from a complete scan or an incremental append. In particular the first
	// scan after a monitor attach can find Kimi's notification turn already
	// open while a prompt of ours is in flight; that opener must be held for
	// the boundary, not offered to openHarnessTurnIfAllowed, which refuses
	// while the prompt owns the turn.
	if r.snapshot.ActivePrompt != nil {
		// A turn observed after a held successor is itself a successor in
		// journal order, even when it is a normal deferred-wake opener; it
		// must never be attributed to the running prompt.
		if turn.Notification || len(r.kimiHeldNativeTurns) > 0 {
			r.holdKimiSuccessor(turn)
		} else {
			// The prompt's own native turn, even when `turn.ended` trailed
			// the ACP prompt response. The prompt boundary owns it.
			r.kimiNativeTurn = &kimiNativeTurnAttribution{turn: turn.clone(), owner: kimiNativeTurnOwnerPrompt}
		}
		return nil
	}

	if turn.Notification && !heldAlreadyCounted {
		r.noteKimiNotificationTurn(turn)
	}

	if turn.Ended {
		// It opened and ended between scans (or its origin arrived after the
		// prompt boundary): journal the boundary once so its outcome (and a
		// child's finish) is published exactly once.
		if err := r.openKimiHarnessTurn(turn); err != nil {
			return err
		}
		if r.snapshot.HarnessTurn != nil {
			return r.settleKimiNativeTurn(turn)
		}
		return nil
	}

	return r.openKimiHarnessTurn(turn)
}

func (r *DurableRelay) openKimiHarnessTurn(turn *KimiNativeTurn) error {
	if err := r.openHarnessTurnIfAllowed(); err != nil {
		return err
	}
	if r.snapshot.HarnessTurn != nil {
		r.kimiNativeTurn = &kimiNativeTurnAttribution{turn: turn.clone(), owner: kimiNativeTurnOwnerHarness}
	} else if r.configurationRequestInFlight() {
		// Admission refused while a configuration request waits for its
		// answer; keep the ordered successor for that boundary.
		r.holdKimiSuccessor(turn)
	}
	return nil
}

// applyHeldKimiTurns re-evaluates the ordered successor queue once one
// barrier (a prompt or a configuration request) may have cleared. Called on
// every prompt and configuration terminal event, before queued work is
// released, so a whole batch applies in journal order under one lock.
func (r *DurableRelay) applyHeldKimiTurns() error {
	if r.harnessTurns != HarnessTurnPolicyKimiNative {
		return nil
	}
	if r.snapshot.ActivePrompt == nil && !r.configurationRequestInFlight() {
		held := r.kimiHeldNativeTurns
		r.kimiHeldNativeTurns = nil
		for index := range held {
			// A notification successor consumed its termination when it was
			// queued.
			if err := r.applyKimiNativeTurn(&held[index], held[index].Notification); err != nil {
				return err
			}
		}
	}
	if len(r.kimiTaskSettlementsPending) > 0 && r.snapshot.ActivePrompt == nil && r.snapshot.HarnessTurn == nil {
		r.refreshKimiTaskWindow()
		if err := r.persistActivityTransition(); err != nil {
			return err
		}
	}
	return nil
}

// KimiNativeTasksTerminated records fresh `task.terminated` ids from the
// follower, including tasks that started and ended between scans. Each
// matched id becomes a settlement immediately; the notification ids
// observed earlier in this scan answer it, and the next task-level change
// will not count it again.
func (r *DurableRelay) KimiNativeTasksTerminated(ids []string) error {
	if r.harnessTurns != HarnessTurnPolicyKimiNative ||
		r.snapshot.Execution == core.RelayExecutionStateClosing ||
		r.snapshot.Execution == core.RelayExecutionStateClosed {
		return nil
	}
	if r.kimiCountedTaskTerminations == nil {
		r.kimiCountedTaskTerminations = map[string]struct{}{}
	}
	for _, taskID := range ids {
		if _, answered := r.kimiNotificationTasksThisScan[taskID]; answered {
			// Its notification turn already opened in this scan.
			continue
		}
		if _, counted := r.kimiCountedTaskTerminations[taskID]; counted {
			continue
		}
		r.kimiCountedTaskTerminations[taskID] = struct{}{}
		id := taskID
		r.kimiTaskSettlementsPending = append(r.kimiTaskSettlementsPending, kimiTaskSettlement{taskID: &id})
	}
	if r.snapshot.ActivePrompt == nil && r.snapshot.HarnessTurn == nil {
		r.refreshKimiTaskWindow()
	}
	return nil
}

func (r *DurableRelay) settleKimiNativeTurn(turn *KimiNativeTurn) error {
	if r.snapshot.HarnessTurn == nil {
		// Nothing is open for this native turn; remember it so a retained
		// feed cannot open one later.
		r.kimiNativeTurn = &kimiNativeTurnAttribution{turn: turn.clone(), owner: kimiNativeTurnOwnerConsumedSettled}
		return nil
	}
	// The existing stop reasons, chosen by the same native diagnostic the
	// prompt path uses: a usage limit is a quota stop, anything else failed.
	stopReason := "end_turn"
	if turn.Failed {
		if turn.Diagnostic != nil && turn.Diagnostic.IsUsageLimit() {
			stopReason = core.QuotaStopReason
		} else {
			stopReason = promptErrorStopReason
		}
	}
	origin := "kimi"
	if err := r.settleHarnessTurn(&origin, stopReason); err != nil {
		return err
	}
	r.kimiNativeTurn = &kimiNativeTurnAttribution{turn: turn.clone(), owner: kimiNativeTurnOwnerConsumedSettled}
	if len(r.kimiTaskSettlementsPending) > 0 {
		// An unmatched termination remains: its notification turn has not
		// opened yet, so keep the gap covered after this settle. The deadline
		// was fixed when the gap first opened; an expired termination is
		// dropped here instead of re-arming forever.
		r.refreshKimiTaskWindow()
		if err := r.persistActivityTransition(); err != nil {
			return err
		}
	}
	return nil
}

// KimiPromptNativeTurn is the native turn the active prompt currently owns,
// if any.
//
// The monitor reads this identity to attribute a prompt's usage and failure
// to the turn the relay actually assigned to the prompt, rather than
// guessing from timestamps when a scan contains a successor.
func (r *DurableRelay) KimiPromptNativeTurn() *KimiNativeTurn {
	if r.kimiNativeTurn == nil || r.kimiNativeTurn.owner != kimiNativeTurnOwnerPrompt {
		return nil
	}
	turn := r.kimiNativeTurn.turn.clone()
	return &turn
}

// consumeKimiPromptTurn: the prompt boundary consumed its own native turn; a
// retained feed of the same identity must not open a harness turn later.
func (r *DurableRelay) consumeKimiPromptTurn() {
	if r.kimiNativeTurn != nil && r.kimiNativeTurn.owner == kimiNativeTurnOwnerPrompt {
		r.kimiNativeTurn.owner = kimiNativeTurnOwnerConsumedAtPromptBoundary
	}
}

// holdKimiSuccessor queues a successor observed before the prompt boundary,
// keeping journal order and updating a repeated identity in place.
func (r *DurableRelay) holdKimiSuccessor(turn *KimiNativeTurn) {
	for index := range r.kimiHeldNativeTurns {
		if r.kimiHeldNativeTurns[index].IsSameTurn(turn) {
			r.kimiHeldNativeTurns[index] = turn.clone()
			return
		}
	}
	if turn.Notification {
		r.noteKimiNotificationTurn(turn)
	}
	held := turn.clone()
	held.Baseline = false
	r.kimiHeldNativeTurns = append(r.kimiHeldNativeTurns, held)
}

// noteKimiNotificationTurn: one Kimi notification turn now answers one
// settled background task.
//
// When the journal names the task, only that termination is consumed: a
// notification for a task this worker never saw settle must not hide an
// unrelated termination. Older records without the identity fall back to
// consuming the oldest matched settlement.
func (r *DurableRelay) noteKimiNotificationTurn(turn *KimiNativeTurn) {
	if taskID := turn.NotificationTaskID; taskID != nil {
		if r.kimiNotificationTasksThisScan == nil {
			r.kimiNotificationTasksThisScan = map[string]struct{}{}
		}
		r.kimiNotificationTasksThisScan[*taskID] = struct{}{}
		index := slices.IndexFunc(r.kimiTaskSettlementsPending, func(settlement kimiTaskSettlement) bool {
			return settlement.taskID != nil && *settlement.taskID == *taskID
		})
		if index >= 0 {
			r.kimiTaskSettlementsPending = slices.Delete(r.kimiTaskSettlementsPending, index, index+1)
		}
		return
	}
	if len(r.kimiTaskSettlementsPending) > 0 {
		r.kimiTaskSettlementsPending = slices.Delete(r.kimiTaskSettlementsPending, 0, 1)
	}
}

// refreshKimiTaskWindow publishes the unmatched-termination gap window from
// the fixed deadlines of its settlements. A settlement's deadline is chosen
// when its gap first opens; a later settle re-publishes that deadline rather
// than resetting the clock, so a failed or cancelled task whose
// notification turn never arrives cannot extend the guard.
func (r *DurableRelay) refreshKimiTaskWindow() {
	now := core.EpochMillis()
	r.kimiTaskSettlementsPending = slices.DeleteFunc(r.kimiTaskSettlementsPending, func(settlement kimiTaskSettlement) bool {
		return settlement.deadlineMs != nil && *settlement.deadlineMs <= now
	})
	if len(r.kimiTaskSettlementsPending) == 0 {
		r.kimiTaskWindowDeadlineAtMs = nil
		return
	}
	for index := range r.kimiTaskSettlementsPending {
		if r.kimiTaskSettlementsPending[index].deadlineMs == nil {
			deadline := core.SaturatingAddInt64(now, core.ImminentTurnWindowMs)
			r.kimiTaskSettlementsPending[index].deadlineMs = &deadline
		}
	}
	// Stay protected while *any* unmatched settlement is still inside its
	// own window: the public window must end at the latest deadline, not the
	// earliest.
	var latest *int64
	for index := range r.kimiTaskSettlementsPending {
		if deadline := r.kimiTaskSettlementsPending[index].deadlineMs; deadline != nil && (latest == nil || *deadline > *latest) {
			value := *deadline
			latest = &value
		}
	}
	r.kimiTaskWindowDeadlineAtMs = latest
}

func (r *DurableRelay) digestAt(ordinal uint64) (string, bool, error) {
	if ordinal == 0 {
		return core.RelayEventGenesisDigest, true, nil
	}
	if ordinal == r.snapshot.AcknowledgedThrough {
		return r.snapshot.AcknowledgedDigest, true, nil
	}
	if ordinal == r.snapshot.RecoveryFloorOrdinal {
		return r.snapshot.RecoveryFloorDigest, true, nil
	}
	if ordinal == r.snapshot.RetainedThrough() {
		return r.snapshot.RetainedDigest(), true, nil
	}
	if ordinal == r.snapshot.LatestOrdinal {
		return r.snapshot.LatestDigest, true, nil
	}
	return r.db.digestAt(ordinal)
}

// mutateSnapshotForStandIn applies a test's change to a copy of the snapshot
// and commits it through the active storage engine.
func (r *DurableRelay) mutateSnapshotForStandIn(mutate func(*core.RelaySnapshot)) error {
	next := r.snapshot.Clone()
	mutate(&next)
	return r.commitSnapshot(next)
}

// validateDBCursor checks the cursor against the retained history and the
// latest frontier.
func (r *DurableRelay) validateDBCursor(ordinal uint64, digest string) error {
	return r.db.validateCursor(
		ordinal,
		digest,
		r.snapshot.RetainedThrough(),
		r.snapshot.RetainedDigest(),
		r.snapshot.LatestOrdinal,
		r.snapshot.LatestDigest,
	)
}

// dbDesynchronizedDetail is what a refused cursor is told about the history
// this relay can serve from.
func (r *DurableRelay) dbDesynchronizedDetail(ordinal uint64, digest string) core.RelayErrorDetail {
	return core.RelayErrorDetailDesynchronized{
		RequestedAfter:    ordinal,
		RequestedDigest:   digest,
		EarliestAvailable: r.snapshot.RetainedThrough(),
		EarliestDigest:    r.snapshot.RetainedDigest(),
		Latest:            r.snapshot.LatestOrdinal,
		LatestDigest:      r.snapshot.LatestDigest,
	}
}

// seedLegacyOpenRequest seeds once at the legacy persisted-format boundary,
// never during publication.
func seedLegacyOpenRequest(snapshot *core.RelaySnapshot) {
	assessment := snapshot.Assessment
	if assessment == nil || assessment.QuestionDismissed() {
		return
	}
	question := assessment.InferredQuestion()
	if question == nil && core.ClassifyPromptCompletion(assessment.Completion.StopReason) == core.PromptCompletionInputRequired {
		question = &core.InferredQuestion{
			TurnID:           assessment.TurnID,
			CompletedOrdinal: assessment.CompletedOrdinal,
		}
	}
	if question == nil {
		return
	}
	snapshot.PersonInputThrough = 0
	if accepted := snapshot.LatestPromptAcceptedOrdinal; accepted != nil && *accepted > question.CompletedOrdinal {
		snapshot.PersonInputThrough = *accepted
	}
	message := assessment.QuestionMessage
	if message == nil {
		message = snapshot.CompletedReplyMessage
	}
	if message != nil {
		copied := *message
		message = &copied
	}
	snapshot.Request = &core.OpenRequest{Question: *question, QuestionMessage: message}
}

func seedLegacyNotificationStack(snapshot *core.RelaySnapshot) {
	var entries []core.NotificationStackEntry
	if request := snapshot.OpenRequest(); request != nil {
		var completedAtMs int64
		if assessment := snapshot.Assessment; assessment != nil && assessment.CompletedOrdinal == request.Question.CompletedOrdinal {
			completedAtMs = assessment.CompletedAtMs
		}
		var message core.EntryMessage = core.EntryMessageNone{}
		if request.QuestionMessage != nil {
			message = core.EntryMessageFound{Value: *request.QuestionMessage}
		}
		entries = append(entries, core.NotificationStackEntry{
			CompletedAtMs:    completedAtMs,
			CompletedOrdinal: request.Question.CompletedOrdinal,
			Kind:             core.NotificationKindNeedsInput,
			Message:          message,
		})
	}
	if assessment := snapshot.Assessment; assessment != nil &&
		assessment.Current() &&
		assessment.Attention != nil && *assessment.Attention == core.AssessmentAttentionImportant &&
		assessment.CompletedOrdinal > snapshot.PersonInputThrough &&
		(snapshot.TurnCompletion == nil ||
			(snapshot.TurnCompletion.CompletedOrdinal == assessment.CompletedOrdinal &&
				snapshot.TurnCompletion.CommandID == assessment.TurnID)) &&
		!slices.ContainsFunc(entries, func(entry core.NotificationStackEntry) bool {
			return entry.CompletedOrdinal == assessment.CompletedOrdinal
		}) {
		var message core.EntryMessage = core.EntryMessageNone{}
		if snapshot.CompletedReplyMessage != nil {
			message = core.EntryMessageFound{Value: *snapshot.CompletedReplyMessage}
		}
		entries = append(entries, core.NotificationStackEntry{
			CompletedAtMs:    assessment.CompletedAtMs,
			CompletedOrdinal: assessment.CompletedOrdinal,
			Kind:             core.NotificationKindImportant,
			Message:          message,
		})
		slices.SortStableFunc(entries, func(a, b core.NotificationStackEntry) int {
			return cmp.Compare(a.CompletedOrdinal, b.CompletedOrdinal)
		})
	}
	if len(entries) > 0 {
		snapshot.NotificationStack = core.NotificationStack{
			Revision: snapshot.LatestOrdinal,
			Entries:  entries,
		}
	}
}

// seedMissingNotificationTime: older stack snapshots omitted the time. The
// matching assessment retains the original completion event's time even
// when its journal was collected.
func seedMissingNotificationTime(snapshot *core.RelaySnapshot) {
	assessment := snapshot.Assessment
	if assessment == nil {
		return
	}
	index := slices.IndexFunc(snapshot.NotificationStack.Entries, func(entry core.NotificationStackEntry) bool {
		return entry.CompletedAtMs == 0 && entry.CompletedOrdinal == assessment.CompletedOrdinal
	})
	if index < 0 {
		return
	}
	// The stack's entries may be shared with an earlier snapshot copy, so
	// they are copied before the edit (Rust's Arc::make_mut).
	entries := slices.Clone(snapshot.NotificationStack.Entries)
	entries[index].CompletedAtMs = assessment.CompletedAtMs
	snapshot.NotificationStack.Entries = entries
}

// ActiveMonitor is a utility monitor that is running.
type ActiveMonitor struct {
	description string
	startedAtMs int64
	cancelled   bool
}

// MonitorFinishOutcome is how a monitor's wake ended.
type MonitorFinishOutcome int

const (
	MonitorFinishOutcomeDelivered MonitorFinishOutcome = iota
	MonitorFinishOutcomeCancelled
	MonitorFinishOutcomeRetry
)

// registerMonitor records a running monitor; false when a checkpoint barrier
// is held or pending and the monitor cannot start now.
func (r *DurableRelay) registerMonitor(taskID, description string) (bool, error) {
	if r.isQuiesced() {
		return false, errors.New("relay session is quiescing")
	}
	if r.snapshot.CheckpointBarrier != nil || r.pendingCheckpointBarrier() {
		return false, nil
	}
	previousWork := maps.Clone(r.knownBackgroundWork)
	previous, hadPrevious := r.activeMonitors[taskID]
	r.activeMonitors[taskID] = ActiveMonitor{description: description, startedAtMs: core.EpochMillis()}
	if err := r.noteBackgroundWork(); err != nil {
		if hadPrevious {
			r.activeMonitors[taskID] = previous
		} else {
			delete(r.activeMonitors, taskID)
		}
		r.knownBackgroundWork = previousWork
		return false, err
	}
	r.unjournaledAdmissions++
	return true, nil
}

// cancelMonitor marks a monitor cancelled; false when it is not running.
func (r *DurableRelay) cancelMonitor(taskID string) bool {
	monitor, found := r.activeMonitors[taskID]
	if !found {
		return false
	}
	monitor.cancelled = true
	r.activeMonitors[taskID] = monitor
	return true
}

func (r *DurableRelay) unregisterMonitor(taskID string) {
	delete(r.activeMonitors, taskID)
	r.endUnjournaledWork()
}

// endUnjournaledWork restarts the time a park requires, at the end of work
// that unjournaledAdmissions counted. The idle clock does not see it end.
func (r *DurableRelay) endUnjournaledWork() {
	r.idleFloorMs = core.EpochMillis()
}

// deliverMonitorOutputWake wakes the agent with a monitor's output. A wake
// the relay did not take is a retry with the reason, which the caller sorts
// and reports.
func (r *DurableRelay) deliverMonitorOutputWake(taskID, key, text string) (MonitorFinishOutcome, error) {
	if monitor, found := r.activeMonitors[taskID]; !found || monitor.cancelled {
		return MonitorFinishOutcomeCancelled, nil
	}
	if err := r.DeliverAgentWake(core.UtilMCPServer, key, text); err != nil {
		return MonitorFinishOutcomeRetry, err
	}
	return MonitorFinishOutcomeDelivered, nil
}

// finishMonitorWithWake wakes the agent with a monitor's completion and
// forgets the monitor once the wake is accepted. It retries as
// deliverMonitorOutputWake does, and also, without an error, behind a
// checkpoint barrier.
func (r *DurableRelay) finishMonitorWithWake(taskID, text string) (MonitorFinishOutcome, error) {
	monitor, found := r.activeMonitors[taskID]
	if !found {
		return MonitorFinishOutcomeCancelled, nil
	}
	if monitor.cancelled {
		r.unregisterMonitor(taskID)
		return MonitorFinishOutcomeCancelled, nil
	}
	if r.snapshot.CheckpointBarrier != nil || r.pendingCheckpointBarrier() {
		return MonitorFinishOutcomeRetry, nil
	}
	if err := r.DeliverAgentWake(core.UtilMCPServer, "monitor-finish-"+taskID, text); err != nil {
		return MonitorFinishOutcomeRetry, err
	}
	r.unregisterMonitor(taskID)
	return MonitorFinishOutcomeDelivered, nil
}
