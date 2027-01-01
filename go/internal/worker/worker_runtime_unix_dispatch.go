// Port of mj-worker/src/worker_runtime/unix/dispatch.rs.
//
// The relay coordinator: it records the ACP runtime's events into the
// durable relay and dispatches claimed commands to the runtime.

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	acpunstable "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// sessionConfiguration is where the harness is in configuring its session.
type sessionConfiguration int

const (
	sessionConfigurationOpening sessionConfiguration = iota
	// sessionConfigurationOpeningReload: a committed reload's replacement
	// harness is opening; any failure is a failure after commit.
	sessionConfigurationOpeningReload
	sessionConfigurationReady
	sessionConfigurationReopening
)

func (c sessionConfiguration) isReady() bool { return c == sessionConfigurationReady }

// coordinatorClock is the clock the harness startup deadline runs on: the
// system clock, or a test's manual clock (Rust's tests pause tokio's).
//
//sumtype:decl
type coordinatorClock interface {
	now() time.Time
	// at fires once now() reaches deadline; stop releases it unfired.
	at(deadline time.Time) (fired <-chan time.Time, stop func())
}

// systemCoordinatorClock is the real clock.
type systemCoordinatorClock struct{}

func (systemCoordinatorClock) now() time.Time { return time.Now() }

func (systemCoordinatorClock) at(deadline time.Time) (<-chan time.Time, func()) {
	timer := time.NewTimer(time.Until(deadline))
	return timer.C, func() { timer.Stop() }
}

// harnessStartup is the harness's startup deadline. Only the coordinator
// accepts readiness or expiry. A ready bridge removes its timer; a restart
// arms a new one, and expiry ends the worker with a typed startup failure.
type harnessStartup struct {
	// deadline is zero when no startup is pending.
	deadline time.Time
	phase    startupPhase
	clock    coordinatorClock
}

// startupPhase is how far the harness has come opening its session; the
// phases are ordered.
type startupPhase int

const (
	startupPhaseLaunching startupPhase = iota
	startupPhaseInitialized
	startupPhaseOpened
)

func newHarnessStartup() harnessStartup {
	return newHarnessStartupOn(systemCoordinatorClock{})
}

func newHarnessStartupOn(clock coordinatorClock) harnessStartup {
	return harnessStartup{
		deadline: clock.now().Add(core.NativeSessionStartupTimeout),
		phase:    startupPhaseLaunching,
		clock:    clock,
	}
}

// observeEvent takes one recorded event: a restart, the startup milestone
// it reached (nil for none), and whether the session is now ready.
func (s *harnessStartup) observeEvent(restarting bool, phase *startupPhase, ready bool) {
	// The ACP runtime serializes bridge retirement, restart, and milestones
	// on one event stream. A restart begins the next launch's sequence.
	if restarting {
		*s = newHarnessStartupOn(s.clock)
	} else if !s.deadline.IsZero() && phase != nil && *phase > s.phase {
		s.phase = *phase
		s.deadline = s.clock.now().Add(core.NativeSessionStartupTimeout)
	}
	if ready {
		s.deadline = time.Time{}
	}
}

// runRelayCoordinatorWithShells runs the coordinator of a started harness,
// with the completed-turn classifier this worker resolves for itself. It
// returns the suspend request a quiescence accepted, if one did.
func runRelayCoordinatorWithShells(ctx context.Context, relay *RelayCell, events *runtimeEventReceiver, dispatchWakes *dispatchWakeChannel, commands *commandChannel, userShells *UserShellRegistry, monitors *taskMonitors, capture *WorkObserver, startup harnessStartup, antigravityRefresh *antigravityRefreshChannel, subagents *SubagentEndpoint, quiesce *quiesceQueue, acpExited *cancellationToken) (*core.SuspendRequest, error) {
	verdict := verdictClientResolve(ctx, nil)
	return runRelayCoordinatorWithQuiesce(ctx, relay, events, dispatchWakes, commands, userShells,
		monitors, verdict, capture, &startup, antigravityRefresh, subagents, quiesce, acpExited)
}

// runRelayCoordinatorWithVerdict runs the coordinator with the given
// classifier and no startup deadline (Rust: cfg(test)). The coordinator owns
// one handle to each thing it serves; a struct of them would only rename the
// arguments.
func runRelayCoordinatorWithVerdict(ctx context.Context, relay *RelayCell, events *runtimeEventReceiver, dispatchWakes *dispatchWakeChannel, commands *commandChannel, userShells *UserShellRegistry, kimiTasks *KimiTaskMonitor, verdict *VerdictClient, capture *WorkObserver) error {
	_, err := runRelayCoordinatorWithQuiesce(ctx, relay, events, dispatchWakes, commands, userShells,
		&taskMonitors{kimi: kimiTasks}, verdict, capture, nil, nil, nil, nil, newCancellationToken())
	return err
}

// runRelayCoordinator runs the coordinator without a quiescence request
// source (Rust: cfg(test)).
func runRelayCoordinator(ctx context.Context, relay *RelayCell, events *runtimeEventReceiver, dispatchWakes *dispatchWakeChannel, commands *commandChannel, userShells *UserShellRegistry, monitors *taskMonitors, verdict *VerdictClient, capture *WorkObserver, startup *harnessStartup, antigravityRefresh *antigravityRefreshChannel, subagents *SubagentEndpoint) error {
	_, err := runRelayCoordinatorWithQuiesce(ctx, relay, events, dispatchWakes, commands, userShells,
		monitors, verdict, capture, startup, antigravityRefresh, subagents, nil, newCancellationToken())
	return err
}

// refMonitor serializes cheap Git ref probes and coalesces tool completions
// while one is running. Its output is connection-only and never enters the
// journal.
type refMonitor struct {
	// trigger counts tool completions; the loop probes once per change it has
	// not yet seen, however many completions that is.
	trigger *async.WatchCell[uint64]
	stop    context.CancelFunc
	// done is closed when the loop has ended.
	done chan struct{}
	// killWait is how long close waits for a probe it cancelled.
	killWait time.Duration
}

// gitRefProbe is the exit status and output of one of git_refs's commands.
type gitRefProbe struct {
	status int
	stdout []byte
}

func gitRefsEqual(left, right []gitRefProbe) bool {
	return slices.EqualFunc(left, right, func(a, b gitRefProbe) bool {
		return a.status == b.status && bytes.Equal(a.stdout, b.stdout)
	})
}

// startRefMonitor probes root's refs now and after every tool completion
// reported to it, and bumps the relay's ref-change count when they differ
// from the previous probe. close ends it.
func startRefMonitor(root string, relay *RelayCell) *refMonitor {
	probe := func(ctx context.Context) ([]gitRefProbe, error) { return gitRefs(ctx, root) }
	return startRefMonitorWith(relay, probe, workerStopKillWait)
}

// startRefMonitorWith is startRefMonitor with its probe and killWait given.
func startRefMonitorWith(relay *RelayCell, probe func(ctx context.Context) ([]gitRefProbe, error), killWait time.Duration) *refMonitor {
	ctx, cancel := context.WithCancel(context.Background())
	monitor := &refMonitor{trigger: async.NewWatchCell[uint64](0), stop: cancel, done: make(chan struct{}), killWait: killWait}
	changes := relay.gitRefChanges
	go func() {
		defer close(monitor.done)
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("git ref monitor stopped unexpectedly", "panic", p.Error(), "stack", p.Stack)
			}
		}()
		var previous []gitRefProbe
		havePrevious := false
		first := true
		reportedFirstCompletion := false
		// seen is the last trigger value this loop took: the receiver's mark.
		var seen uint64
		for {
			if !first {
				for {
					changed := monitor.trigger.Changed()
					if monitor.trigger.Borrow() != seen {
						break
					}
					select {
					case <-changed:
					case <-ctx.Done():
						return
					}
				}
			}
			seen = monitor.trigger.Borrow()
			requested := seen
			current, stopped, err := probeGitRefs(ctx, probe)
			if ctx.Err() != nil {
				// The monitor is closed: a cancelled probe did not fail, and
				// nobody waits for a late one's answer.
				return
			}
			first = false
			if stopped {
				continue
			}
			if err != nil {
				slog.Warn("git ref observation failed", "error", err)
			} else {
				// The initial probe can overlap the first tool call. Report
				// that boundary once even when the probe saw the new refs
				// before the tool completed.
				completionSeen := requested != 0 || monitor.trigger.Borrow() != 0
				if (havePrevious && !gitRefsEqual(previous, current)) || (completionSeen && !reportedFirstCompletion) {
					changes.SendModify(func(value *uint64) { *value++ })
				}
				reportedFirstCompletion = reportedFirstCompletion || completionSeen
				previous, havePrevious = current, true
			}
		}
	}()
	return monitor
}

// probeGitRefs is one probe as Rust's spawn_blocking runs it: a panic inside
// it is returned as stopped and the monitor loops on.
func probeGitRefs(ctx context.Context, probe func(ctx context.Context) ([]gitRefProbe, error)) (refs []gitRefProbe, stopped bool, err error) {
	defer func() {
		if p := async.CapturePanic(recover()); p != nil {
			slog.Error("git ref observation task stopped", "panic", p.Error(), "stack", p.Stack)
			stopped = true
		}
	}()
	refs, err = probe(ctx)
	return refs, false, err
}

// toolFinished reports a completed tool call.
func (m *refMonitor) toolFinished() {
	m.trigger.SendModify(func(value *uint64) { *value++ })
}

// close stops the monitor. It kills a probe's Git and waits for its loop to
// end, but not for a Git that the kernel holds in a file system that does not
// answer: such a process ends only when the file system does. A probe only
// reads, so that one is left behind and must not hold up the worker's exit.
func (m *refMonitor) close() {
	m.stop()
	timer := time.NewTimer(m.killWait)
	defer timer.Stop()
	select {
	case <-m.done:
	case <-timer.C:
		slog.Warn("git ref probe is still running after it was killed; it is left behind", "waited", m.killWait)
	}
}

// gitRefs reads root's HEAD and refs. Ending ctx kills the Git command in
// progress.
func gitRefs(ctx context.Context, root string) ([]gitRefProbe, error) {
	git := checkpoint.SystemGit{Context: ctx}
	result := []gitRefProbe{}
	for _, args := range [][]string{
		{"symbolic-ref", "-q", "HEAD"},
		{"rev-parse", "--verify", "-q", "HEAD"},
		{"for-each-ref", "--format=%(refname) %(objectname)"},
	} {
		output, err := git.Run(root, &checkpoint.GitCommand{Arguments: args})
		if err != nil {
			return nil, err
		}
		if output.Status != 0 && !(args[0] != "for-each-ref" && output.Status == 1) {
			return nil, fmt.Errorf("git %s failed: %s", args[0], fromUTF8Lossy(output.Stderr))
		}
		result = append(result, gitRefProbe{status: output.Status, stdout: output.Stdout})
	}
	return result, nil
}

// toolCallFinished is whether event reports a tool call that completed or
// failed.
func toolCallFinished(event core.RuntimeEvent) bool {
	sessionUpdate, ok := event.(core.RuntimeEventSessionUpdate)
	if !ok {
		return false
	}
	var tag struct {
		SessionUpdate *string `json:"sessionUpdate"`
	}
	if json.Unmarshal(sessionUpdate.Update, &tag) != nil || tag.SessionUpdate == nil ||
		(*tag.SessionUpdate != "tool_call" && *tag.SessionUpdate != "tool_call_update") {
		return false
	}
	var update acpschema.SessionUpdate
	if json.Unmarshal(sessionUpdate.Update, &update) != nil {
		return false
	}
	finished := func(status *acpschema.ToolCallStatus) bool {
		return status != nil && (*status == acpschema.ToolCallStatusCompleted || *status == acpschema.ToolCallStatusFailed)
	}
	switch {
	case update.ToolCall != nil:
		return finished(update.ToolCall.Status)
	case update.ToolCallUpdate != nil:
		return finished(update.ToolCallUpdate.Status)
	}
	return false
}

// recordedRuntimeEvent is what recording one runtime event decided: whether
// the worker must stop, and the turn (if any) that may report itself to a
// colocated parent.
type recordedRuntimeEvent struct {
	stopped    bool
	reportable *ReportableLocalFinish
}

// taskMonitors are the native task trackers the coordinator serves.
type taskMonitors struct {
	// utilMCP is the utility service's controller, kept across reloads.
	utilMCP *UtilMCPController
	// projectMemory is the session's project memory endpoint, kept across
	// reloads; a live reload applies under its I/O permit. Use
	// projectMemoryEndpoint, which supplies Rust's default endpoint when the
	// field was never set.
	projectMemory *projectMemoryEndpoint
	// refMonitor reports Git ref changes after tool calls, kept across
	// reloads.
	refMonitor  *refMonitor
	kimi        *KimiTaskMonitor
	antigravity *AntigravityTaskMonitor
}

// watchGitRefs starts reporting root's Git ref changes, in place of any
// earlier root's.
func (m *taskMonitors) watchGitRefs(root string, relay *RelayCell) {
	if m.refMonitor != nil {
		m.refMonitor.close()
	}
	m.refMonitor = startRefMonitor(root, relay)
}

// newTaskMonitors are the monitors a harness needs, reading the home of its
// credential endpoint.
func newTaskMonitors(harness core.HarnessKind, credentials credentialEndpointResult) *taskMonitors {
	home := kimiHome{path: credentials.endpoint.Home, err: credentials.err}
	if credentials.err != nil {
		home.path = ""
	}
	switch harness {
	case core.HarnessKindKimi:
		return &taskMonitors{kimi: newKimiTaskMonitor(home)}
	case core.HarnessKindAntigravity:
		return &taskMonitors{antigravity: newAntigravityTaskMonitor(home)}
	default:
	}
	return &taskMonitors{}
}

// close stops the monitors when the worker exits. It waits for what they
// still read, but not without a limit. A second close does nothing.
func (m *taskMonitors) close() {
	if m.refMonitor != nil {
		m.refMonitor.close()
		m.refMonitor = nil
	}
	if m.antigravity != nil {
		m.antigravity.close()
		m.antigravity = nil
	}
}

// replace installs next in place of the current monitors without waiting
// for them, as Rust drops its monitors: the replaced Antigravity monitor is
// detached, and closes its connections by itself once its scan has ended.
func (m *taskMonitors) replace(next *taskMonitors) {
	if m.antigravity != nil {
		m.antigravity.detach()
	}
	utilMCP := m.utilMCP
	projectMemory := m.projectMemory
	refMonitor := m.refMonitor
	*m = *next
	m.utilMCP = utilMCP
	m.projectMemory = projectMemory
	m.refMonitor = refMonitor
}

// projectMemoryEndpoint is the monitors' project memory endpoint; a
// zero-valued taskMonitors gets Rust's Default endpoint (no configuration,
// its own permit) the first time it is asked, and keeps it.
func (m *taskMonitors) projectMemoryEndpoint() projectMemoryEndpoint {
	if m.projectMemory == nil {
		endpoint := defaultProjectMemoryEndpoint()
		m.projectMemory = &endpoint
	}
	return *m.projectMemory
}

func (m *taskMonitors) prepareEvent(ctx context.Context, relay *RelayCell, event *core.RuntimeEvent) error {
	if err := prepareKimiRuntimeEvent(ctx, m.kimi, relay, event); err != nil {
		return err
	}
	return prepareAntigravityRuntimeEvent(ctx, m.antigravity, relay, *event)
}

// coordinatorTimer is a persisted wall deadline and the monotonic instant
// the coordinator wakes for it.
type coordinatorTimer struct {
	deadline int64
	wake     time.Time
}

// coordinatorStopTimer is a stop applied to a turn Claude Code started on
// its own, keyed by that turn's first ordinal, and when to end the turn if
// nothing answers it.
type coordinatorStopTimer struct {
	turn uint64
	wake time.Time
}

// verdictTaskResult is one finished completed-turn classification task.
type verdictTaskResult struct {
	generation uint64
	attempt    *VerdictAttempt
	answer     core.Probabilities
	err        error
	// cancelled is a task the coordinator aborted before it finished.
	cancelled bool
	// panicked marks a task that panicked (Rust: a JoinError that is not a
	// cancellation).
	panicked bool
}

// locatorTaskResult is one finished question locator task.
type locatorTaskResult struct {
	id      uint64
	ids     []string
	index   int
	located bool
	err     error
}

// loginReadResult is the initial Claude login read.
type loginReadResult struct {
	revision uint64
	login    *string
	err      error
	failure  error
}

// coordinatorRemainingUntil is the monotonic instant at which the wall deadline
// deadlineMs falls, measured now.
func coordinatorRemainingUntil(deadlineMs int64) time.Time {
	remaining := max(deadlineMs-core.EpochMillis(), 0)
	return time.Now().Add(time.Duration(remaining) * time.Millisecond)
}

// coordinatorTimerAt fires at the monotonic instant at.
func coordinatorTimerAt(at time.Time) (<-chan time.Time, func()) {
	timer := time.NewTimer(time.Until(at))
	return timer.C, func() { timer.Stop() }
}

// runRelayCoordinatorWithQuiesce records runtime events and dispatches
// commands until the ACP runtime stops, the harness fails to start, or ctx is
// cancelled (Rust: the task is aborted). It also serves quiesce requests from
// quiesce: a request that stops the worker ends the coordinator with the
// suspend request it left durable. acpExited is cancelled once the ACP
// runtime has stopped, so the coordinator records the events that are left.
func runRelayCoordinatorWithQuiesce(ctx context.Context, relay *RelayCell, events *runtimeEventReceiver, dispatchWakes *dispatchWakeChannel, commands *commandChannel, userShells *UserShellRegistry, monitors *taskMonitors, verdict *VerdictClient, capture *WorkObserver, startup *harnessStartup, antigravityRefresh *antigravityRefreshChannel, subagents *SubagentEndpoint, quiesce *quiesceQueue, acpExited *cancellationToken) (*core.SuspendRequest, error) {
	mutationGate := relay.mutationGate
	// The coordinator owns the receiving side of the dispatch wakes: once it
	// stops, a sender sees the closed channel.
	defer dispatchWakes.closeReceiver()
	// The monitors are the coordinator's: it closes them on return.
	defer monitors.close()
	// It owns the idle reservations' refresh requests the same way.
	var antigravityRefreshes <-chan chan *uint64
	if antigravityRefresh != nil {
		defer antigravityRefresh.closeReceiver()
		antigravityRefreshes = antigravityRefresh.requests
	}
	// Rust moves the user shell registry into the coordinator, so it drops
	// (cancels the shells still running) when the coordinator returns.
	if userShells != nil {
		defer userShells.Close()
	}
	if verdict != nil {
		type decisionLog struct {
			log core.DecisionLog
			ok  bool
		}
		current := RelayReadValue(relay, func(guard *DurableRelay) decisionLog {
			log, ok := guard.TurnContext().DecisionLog()
			return decisionLog{log, ok}
		})
		log, ok := current.log, current.ok
		var logged VerdictClient
		if ok {
			logged = verdict.withLog(&log)
		} else {
			logged = verdict.withLog(nil)
		}
		verdict = &logged
	}
	classifies := RelayWriteValue(relay, func(guard *DurableRelay) bool {
		guard.verdictClient = verdict
		return guard.classifiesTurns()
	})
	// Owned by this coordinator: cancelling it stops HTTP requests on every
	// exit path, and joining reports panics instead of losing background
	// errors.
	if !classifies {
		verdict = nil
	}

	// done tells background tasks nobody will collect their result.
	done := make(chan struct{})
	defer close(done)

	verdictResults := make(chan verdictTaskResult)
	// New input retires a control decision without cancelling message ratings.
	verdictCtx, abortVerdicts := context.WithCancel(ctx)
	verdictPending := 0
	// shutdownVerdicts aborts the classifier tasks and waits for them, so
	// their cancellation is reported before the coordinator returns.
	shutdownVerdicts := func() {
		abortVerdicts()
		for ; verdictPending > 0; verdictPending-- {
			if result := <-verdictResults; result.attempt != nil {
				result.attempt.Close()
			}
		}
	}
	defer abortVerdicts()
	locatorResults := make(chan locatorTaskResult)
	locatorCompletions := map[uint64]uint64{}
	var locatorCancels []context.CancelFunc
	locatorPending := 0
	nextLocatorID := uint64(0)
	defer func() {
		for _, cancel := range locatorCancels {
			cancel()
		}
	}()
	var verdictPoll <-chan time.Time
	if verdict != nil {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		verdictPoll = ticker.C
	}
	inFlight := map[string]core.RelayCommand{}
	configuration := sessionConfigurationOpening
	var publication rawLaunchPublication
	defer publication.stop()
	// An in-place harness reload can replace the monitors, so both tickers
	// run and each arm waits only while its monitor exists.
	kimiTicker := time.NewTicker(kimiTaskPollInterval)
	defer kimiTicker.Stop()
	antigravityTicker := time.NewTicker(antigravityTaskPollInterval)
	defer antigravityTicker.Stop()
	loginReads := make(chan loginReadResult, 1)
	loginPending := false
	type initialLogin struct {
		path     *string
		revision uint64
	}
	initial := RelayReadValue(relay, func(guard *DurableRelay) initialLogin {
		var login initialLogin
		if guard.authenticationLoginPath != nil {
			path := *guard.authenticationLoginPath
			login.path = &path
			login.revision, _ = guard.loginIdentity.snapshot()
		}
		return login
	})
	initialLoginPath, initialRevision := initial.path, initial.revision
	if initialLoginPath != nil {
		loginPending = true
		readCtx, cancelRead := context.WithCancel(ctx)
		defer cancelRead()
		go func(path string, revision uint64) {
			result := loginReadResult{revision: revision}
			func() {
				defer func() {
					if recovered := recover(); recovered != nil {
						result.failure = async.PanicAsError(recovered)
					}
				}()
				result.login, result.err = readClaudeLoginFingerprint(readCtx, path)
			}()
			loginReads <- result
		}(*initialLoginPath, initialRevision)
	}
	if err := recoverAuthentication(relay); err != nil {
		return nil, err
	}
	// The highest relay ordinal whose preceding runtime events have already
	// been drained into the relay. It is kept monotonic across coordinator
	// iterations so a checkpoint whose wake already drained its prefix claims
	// as soon as blocking work finishes, even under a live event flood.
	var checkpointWatermark uint64
	// A dispatch wake consumed during work capture, kept so the wake arm
	// still runs and advances checkpointWatermark.
	var wakePending bool
	// acceptedStop is the suspend request a quiescence left durable; the
	// coordinator ends with it. It also ends when the worker agreed to a park,
	// which leaves no request.
	var acceptedStop *core.SuspendRequest
	if err := dispatchPendingAsync(&checkpointWatermark, events.receiver(), relay, commands, inFlight, configuration.isReady(), userShells); err != nil {
		return nil, err
	}
	capturing := func() *DispatchCapture {
		if capture == nil {
			return nil
		}
		return &DispatchCapture{observer: capture, wakes: dispatchWakes, wakePending: &wakePending}
	}
	dispatch := func() error {
		return dispatchPendingAsync(&checkpointWatermark, events.receiver(), relay, commands, inFlight, configuration.isReady(), userShells)
	}
	// A monotonic deadline keeps unrelated events and wall-clock changes from
	// restarting the wait. Only the persisted wall deadline crosses restarts.
	var capacityTimer, mailboxLeaseTimer *coordinatorTimer
	var stopTimer *coordinatorStopTimer
	for {
		var startupDeadline time.Time
		if startup != nil {
			startupDeadline = startup.deadline
		}
		// While a checkpoint barrier holds its cut, or a Close has sealed
		// the relay at one, the worker writes nothing of its own: the
		// classifier's answer, its assessment bookkeeping and the retry and
		// stop timers all wait. A barrier ends through a relay request or a
		// disconnect, and both wake this loop, so the branches below open
		// again then. The open deadline waits only for a held cut: a pending
		// Close is claimed only once the session is configured, so waiting
		// for it would wait forever on a harness that never opens.
		type holds struct {
			cutHeld, held bool
			write         func(context.Context) error
		}
		current := RelayReadValue(relay, func(guard *DurableRelay) holds {
			cutHeld := guard.WorkerWritesHeld()
			h := holds{cutHeld: cutHeld, held: cutHeld || guard.ClosePending()}
			if configuration.isReady() && guard.deferReadyForRawLaunch() {
				h.write = guard.rawLaunch
			}
			return h
		})
		if publication.done == nil && current.write != nil {
			publication = beginRawLaunchPublication(ctx, current.write)
		} else if publication.done != nil && current.write == nil {
			// Close or a bridge restart overtook the write.
			publication.stop()
		}
		cutHeld, held := current.cutHeld, current.held
		if held && monitors.antigravity != nil {
			monitors.antigravity.failIdleWaiters()
		}
		if !cutHeld {
			pendingSettle := RelayReadValue(relay, func(guard *DurableRelay) bool {
				return guard.HasPendingAntigravityTurnSettle()
			})
			if pendingSettle {
				stopped, err := settleAntigravityTurn(ctx, relay, inFlight, events, &configuration, userShells, monitors, capturing(), startup, subagents)
				if err != nil {
					return nil, err
				}
				if stopped {
					shutdownVerdicts()
					return nil, nil
				}
				if err := recoverAuthentication(relay); err != nil {
					return nil, err
				}
				if err := dispatch(); err != nil {
					return nil, err
				}
				continue
			}
		}
		if !held {
			if err := RelayWriteValue(relay, func(guard *DurableRelay) error {
				if guard.classifiesTurns() {
					return guard.preparePendingAssessment()
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
		type repliedVerdict struct {
			pending    PendingRepliedVerdict
			hasPending bool
			facts      core.ActivityFacts
			native     int
		}
		replied := RelayWriteValue(relay, func(guard *DurableRelay) repliedVerdict {
			var result repliedVerdict
			if !held && guard.classifiesTurns() {
				result.pending, result.hasPending = guard.PendingRepliedVerdict()
				if !result.hasPending {
					result.pending, result.hasPending = guard.pendingMessageRating()
				}
				if result.hasPending {
					result.facts, result.native = guard.glideRuntime()
				}
			}
			return result
		})
		pending, hasPending, facts, native := replied.pending, replied.hasPending, replied.facts, replied.native
		if hasPending {
			generation := pending.Generation
			if verdict != nil {
				session := RelayReadValue(relay, func(guard *DurableRelay) string {
					return guard.TurnContext().SessionID()
				})
				client := *verdict
				evidence := pending.Evidence
				verdictPending++
				go func() {
					result := verdictTaskResult{generation: generation}
					func() {
						defer func() {
							if p := async.CapturePanic(recover()); p != nil {
								slog.Error("completed-turn classifier task failed", "target", "mj_jev", "panic", p.Error(), "stack", p.Stack)
								result.panicked = true
							}
						}()
						result.attempt, result.answer, result.err = client.askGlideLogged(verdictCtx, session, generation, &evidence, &facts, native)
					}()
					if !result.panicked && result.err != nil && verdictCtx.Err() != nil {
						// An aborted request ends its attempt as cancelled. An
						// answer that arrived first is still delivered, as a
						// finished task's output is, and the coordinator
						// discards it when it is no longer current.
						if result.attempt != nil {
							result.attempt.Close()
						}
						result.cancelled = true
					}
					select {
					case verdictResults <- result:
					case <-done:
						if result.attempt != nil {
							result.attempt.Close()
						}
					}
				}()
			} else {
				var err error
				var session string
				relay.Write(func(guard *DurableRelay) {
					err = guard.failTurnAssessment(generation, "classifier_unavailable")
					session = guard.TurnContext().SessionID()
				})
				if err != nil {
					return nil, err
				}
				slog.Info("Jev classification skipped", "target", "mj_jev", "generation", generation,
					"phase", "replied", "outcome", "skipped", "session_id", session,
					"reason", "classifier_unavailable")
			}
		}
		var capacityDeadline int64
		var hasCapacityDeadline bool
		var mailboxLeaseDeadline int64
		var hasMailboxLeaseDeadline bool
		var textDeadline time.Time
		var hasTextDeadline bool
		var unansweredStop uint64
		var hasUnansweredStop bool
		relay.Read(func(guard *DurableRelay) {
			capacityDeadline, hasCapacityDeadline = guard.CapacityRetryDeadline()
			mailboxLeaseDeadline, hasMailboxLeaseDeadline = guard.MailboxHookLeaseDeadline()
			textDeadline, hasTextDeadline = guard.pendingTextChunkDeadline()
			unansweredStop, hasUnansweredStop = guard.UnansweredHarnessTurnStop()
		})
		if !hasCapacityDeadline {
			capacityTimer = nil
		} else if capacityTimer == nil || capacityTimer.deadline != capacityDeadline {
			capacityTimer = &coordinatorTimer{deadline: capacityDeadline, wake: coordinatorRemainingUntil(capacityDeadline)}
		}
		if !hasMailboxLeaseDeadline {
			mailboxLeaseTimer = nil
		} else if mailboxLeaseTimer == nil || mailboxLeaseTimer.deadline != mailboxLeaseDeadline {
			mailboxLeaseTimer = &coordinatorTimer{deadline: mailboxLeaseDeadline, wake: coordinatorRemainingUntil(mailboxLeaseDeadline)}
		}
		if !hasUnansweredStop {
			stopTimer = nil
		} else if stopTimer == nil || stopTimer.turn != unansweredStop {
			stopTimer = &coordinatorStopTimer{turn: unansweredStop, wake: time.Now().Add(HarnessTurnStopGrace)}
		}

		var stops []func()
		var startupC, textC, mailboxC, capacityC, stopC <-chan time.Time
		if !startupDeadline.IsZero() && !cutHeld {
			fired, stop := startup.clock.at(startupDeadline)
			startupC, stops = fired, append(stops, stop)
		}
		if hasTextDeadline {
			fired, stop := coordinatorTimerAt(textDeadline)
			textC, stops = fired, append(stops, stop)
		}
		if mailboxLeaseTimer != nil && !held {
			fired, stop := coordinatorTimerAt(mailboxLeaseTimer.wake)
			mailboxC, stops = fired, append(stops, stop)
		}
		if capacityTimer != nil && !held {
			fired, stop := coordinatorTimerAt(capacityTimer.wake)
			capacityC, stops = fired, append(stops, stop)
		}
		if stopTimer != nil && !held {
			fired, stop := coordinatorTimerAt(stopTimer.wake)
			stopC, stops = fired, append(stops, stop)
		}
		var kimiC, antigravityC <-chan time.Time
		var antigravityScanC <-chan struct{}
		if !held {
			if monitors.kimi != nil {
				kimiC = kimiTicker.C
			}
			if monitors.antigravity != nil {
				antigravityC = antigravityTicker.C
				antigravityScanC = monitors.antigravity.scanDone()
			}
		}
		var verdictC <-chan verdictTaskResult
		if verdictPending > 0 && !held {
			verdictC = verdictResults
		}
		var locatorC <-chan locatorTaskResult
		if locatorPending > 0 && !held {
			locatorC = locatorResults
		}
		var loginC <-chan loginReadResult
		if loginPending {
			loginC = loginReads
		}

		onStartup := func() (bool, error) {
			// Already received readiness precedes an uncommitted expiry.
			// Bound the prefix by the actual queue so fresh chatter cannot
			// starve the startup decision.
			stopped, err := recordQueuedRuntimeEvents(ctx, relay, inFlight, events, &configuration, userShells, monitors, events.len(), capturing(), startup, subagents)
			if err != nil || stopped {
				return stopped, err
			}
			if startup.deadline.IsZero() || startup.clock.now().Before(startup.deadline) {
				if err := recoverAuthentication(relay); err != nil {
					return false, err
				}
				return false, dispatch()
			}
			stalled := l10n.Msg("the harness made no session startup progress for %ds",
				int64(core.NativeSessionStartupTimeout/time.Second))
			cause := stalled.English()
			proceed, err := RelayWriteResult(relay, func(guard *DurableRelay) (bool, error) {
				// A control request may have acquired a cut since cutHeld was
				// observed. Decide and journal on the relay writer.
				if guard.WorkerWritesHeld() {
					return false, nil
				}
				guard.setAcpReady(false)
				// A Close sealed the relay at its cut: nothing is journaled
				// behind the seal, and the next worker settles what is left,
				// as after any worker death.
				if !guard.ClosePending() {
					if err := interruptInFlightLocked(guard, inFlight, stalled); err != nil {
						return false, err
					}
					// As when the bridge faults before opening, clear any
					// question it asked while opening, so no invisible
					// question outlives this harness. Accepted lifecycle work
					// stays queued for the next worker.
					if _, err := guard.RecordObservation(core.RelayObservationElicitationsCleared{}); err != nil {
						return false, err
					}
				}
				return true, nil
			})
			if err != nil {
				return false, err
			}
			if !proceed {
				return false, nil
			}
			// The worker ends here: the runtime owner stops ACP and the exit
			// record carries the typed failure, so the daemon stops
			// restarting this harness and reports why.
			if _, err := reloadFailureResolution(relay, cause); err != nil {
				return false, err
			}
			shutdownVerdicts()
			return false, core.WorkerHarnessStartupFailure{Message: cause, NoSpace: new(false)}
		}
		onWake := func() (bool, error) {
			wakePending = false
			// A wake only says durable work may now be available. Runtime
			// events already in the channel always belong before any newly
			// admitted checkpoint cut. Sample the relay ordinal before taking
			// the queued event count so a later BeginCheckpoint submitted after
			// newer events arrive cannot reuse this wake's drained prefix.
			wakeWatermark := RelayReadValue(relay, func(guard *DurableRelay) uint64 { return guard.LatestOrdinal() })
			stopped, err := recordQueuedRuntimeEvents(ctx, relay, inFlight, events, &configuration, userShells, monitors, events.len(), capturing(), startup, subagents)
			if err != nil || stopped {
				return stopped, err
			}
			checkpointWatermark = max(checkpointWatermark, wakeWatermark)
			if err := recoverAuthentication(relay); err != nil {
				return false, err
			}
			return false, dispatch()
		}
		onEvent := func(event core.RuntimeEvent, open bool) (bool, error) {
			if !open {
				if err := interruptInFlight(relay, inFlight); err != nil {
					return false, err
				}
				return true, nil
			}
			stopped, err := recordRuntimeEventBatch(ctx, relay, inFlight, event, events, &configuration, userShells, monitors, capturing(), startup, subagents)
			if err != nil || stopped {
				return stopped, err
			}
			if err := recoverAuthentication(relay); err != nil {
				return false, err
			}
			return false, dispatch()
		}
		takeEvent := func() (bool, error) {
			event, ok, closed := events.receiver().TryRecv()
			if !ok && !closed {
				return false, nil
			}
			return onEvent(event, ok)
		}
		onPendingText := func() (bool, error) {
			return RelayWriteResult(relay, func(guard *DurableRelay) (bool, error) {

				return false, guard.flushPendingTextChunk()
			})
		}
		onMailboxLease := func() (bool, error) {
			deadline := mailboxLeaseTimer.deadline
			var expired bool
			var err error
			relay.Write(func(guard *DurableRelay) {
				expired, err = guard.ExpireMailboxHookLeaseAndPromote(core.EpochMillis())
			})
			if err != nil {
				return false, err
			}
			if expired {
				return false, dispatch()
			}
			// A wall-clock adjustment can make a monotonic timer fire before
			// the persisted deadline. Retry with a bounded delay, not a spin.
			mailboxLeaseTimer = &coordinatorTimer{deadline: deadline, wake: time.Now().Add(time.Second)}
			return false, nil
		}
		onCapacity := func() (bool, error) {
			var admitted bool
			var err error
			relay.Write(func(guard *DurableRelay) {
				admitted, err = guard.SubmitDueCapacityRetry(capacityDeadline)
			})
			if err != nil {
				return false, err
			}
			if !admitted {
				// Wait for readiness/control changes without spinning on an
				// overdue timer.
				capacityTimer = &coordinatorTimer{deadline: capacityDeadline, wake: time.Now().Add(time.Second)}
			}
			return false, dispatch()
		}
		onStop := func() (bool, error) {
			turn := stopTimer.turn
			stopTimer = nil
			// Ending the turn is a managed child's turn ending like any
			// other: observe its work first, then replay what arrived.
			var deferred []core.RuntimeEvent
			var observed *core.WorkFacts
			if capture != nil {
				if err := flushPendingTextChunkOnWriter(relay); err != nil {
					return false, err
				}
				facts := captureWhileOpen(ctx, capturing(), relay, events, &deferred)
				if err := ctx.Err(); err != nil {
					return false, err
				}
				observed = &facts
			}
			var ended error
			relay.Write(func(guard *DurableRelay) {
				guard.OfferSettleFacts(observed)
				_, ended = guard.EndUnansweredHarnessTurnStop(turn)
				guard.OfferSettleFacts(nil)
			})
			if ended != nil {
				return false, ended
			}
			stopped, err := recordEventsInOrder(ctx, relay, inFlight, deferred, events, &configuration, userShells, monitors, capturing(), startup, subagents)
			if err != nil || stopped {
				return stopped, err
			}
			// A checkpoint barrier may have been waiting for this turn.
			return false, dispatch()
		}
		onKimiPoll := func() (bool, error) {
			if err := monitors.kimi.refresh(ctx, relay, false); err != nil {
				return false, err
			}
			// A harness turn Kimi started or settled is visible only in its
			// native journal; a driverless turn sends no ACP event that would
			// otherwise run this after the refresh.
			return false, dispatch()
		}
		onAntigravityPoll := func() (bool, error) {
			return false, monitors.antigravity.startPeriodicPoll(relay)
		}
		onAntigravityScan := func() (bool, error) {
			return false, monitors.antigravity.finishInFlightScan(relay)
		}
		onAntigravityRefresh := func(reply chan *uint64) (bool, error) {
			switch {
			case held:
				reply <- nil
			case monitors.antigravity != nil:
				return false, monitors.antigravity.requestIdleReservationRefresh(relay, reply)
			default:
				epoch := RelayReadValue(relay, func(guard *DurableRelay) uint64 { return guard.AntigravityHookEpoch() })
				reply <- &epoch
			}
			return false, nil
		}
		onLoginRead := func(result loginReadResult) (bool, error) {
			loginPending = false
			switch {
			case result.failure != nil:
				return false, fmt.Errorf("Claude login reader failed: %w", result.failure)
			case result.err != nil:
				slog.Warn("could not initialize the Claude login identity", "error", result.err)
				return false, nil
			}
			relay.Write(func(guard *DurableRelay) {
				guard.loginIdentity.observe(result.revision, result.login)
			})
			if err := recoverAuthentication(relay); err != nil {
				return false, err
			}
			return false, dispatch()
		}
		onVerdict := func(result verdictTaskResult) (bool, error) {
			verdictPending--
			switch {
			case result.panicked:
				if err := RelayWriteValue(relay, func(guard *DurableRelay) error {
					return guard.failTurnAssessment(result.generation, "classifier_task_failed")
				}); err != nil {
					return false, err
				}
			case result.cancelled:
			default:
				if err := applyVerdictResult(ctx, relay, verdict, result, locatorResults, done, &locatorCancels, &locatorPending, &nextLocatorID, locatorCompletions); err != nil {
					return false, err
				}
			}
			return false, recoverAuthentication(relay)
		}
		onLocator := func(result locatorTaskResult) (bool, error) {
			locatorPending--
			var target *string
			switch {
			case result.err != nil:
				slog.Warn("question locator failed", "target", "mj_jev", "error", result.err)
			case result.located && result.index >= 0 && result.index < len(result.ids):
				if id, ok := core.TranscriptStableID(result.ids[result.index]); ok {
					target = &id
				}
			}
			completed, ok := locatorCompletions[result.id]
			if !ok {
				return false, nil
			}
			delete(locatorCompletions, result.id)
			var err error
			relay.Write(func(guard *DurableRelay) {
				_, err = guard.finishQuestionLocator(completed, target)
			})
			return false, err
		}

		// The ACP runtime has stopped: record what it left and end.
		onACPExited := func() (bool, error) {
			stopped, err := recordQueuedRuntimeEvents(ctx, relay, inFlight, events, &configuration, userShells, monitors, events.len(), capturing(), startup, subagents)
			if err != nil {
				return false, err
			}
			if !stopped {
				if err := interruptInFlight(relay, inFlight); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		// A quiesce request: drain the runtime events that are queued, then
		// ask the relay writer to accept the request, and repeat while events
		// or mutations are still in flight. Runtime-event admission stays
		// paused between rounds.
		onQuiesce := func(request *quiesceRequest) (bool, error) {
			// A request dropped without an answer tells its connection the
			// coordinator stopped.
			defer request.reply.abandon()
			if request.reply.isClosed() {
				return false, nil
			}
			gate := events.gate
			if gate == nil {
				panic("quiescence requires a tracked runtime-event channel")
			}
			drain := newRuntimeEventDrainGuard(gate)
			defer drain.release()
			for {
				stopped, err := recordQueuedRuntimeEvents(ctx, relay, inFlight, events, &configuration, userShells, monitors, events.len(), capturing(), startup, subagents)
				if err != nil {
					return false, err
				}
				if stopped {
					return true, nil
				}
				if request.reply.isClosed() || acpExited.isCancelled() {
					return false, nil
				}
				changed := gate.changedCh()
				mutationChanged := mutationGate.changedCh()
				shutdown := relay.quiesceShutdown
				type admission struct {
					attempt *quiesceAttempt
					guard   *quiesceReplyGuard
				}
				outcome := RelayWriteValue(relay, func(guard *DurableRelay) admission {
					if request.reply.isClosed() || acpExited.isCancelled() {
						return admission{}
					}
					replyGuard := shutdown.tryBeginReply()
					if replyGuard == nil {
						attempt := quiesceAttempt{answer: compactionError(core.RelayErrorCodeInvalidState, "worker is shutting down")}
						return admission{attempt: &attempt}
					}
					attempt := tryAcceptQuiesceBounded(guard, drain, mutationGate, request.request)
					if !attempt.drainMore && attempt.accepted != nil {
						shutdown.recordAccepted(*attempt.accepted)
					}
					return admission{attempt: &attempt, guard: replyGuard}
				})
				switch {
				case outcome.attempt == nil:
					return false, nil
				case !outcome.attempt.drainMore:
					if outcome.attempt.accepted != nil || outcome.attempt.parked {
						publication.stop()
					}
					request.reply.send(quiesceAnswer{body: outcome.attempt.answer, guard: outcome.guard})
					// Either way the relay is sealed, and nothing is journaled
					// behind the seal.
					acceptedStop = outcome.attempt.accepted
					return acceptedStop != nil || outcome.attempt.parked, nil
				}
				releaseQuiesceReply(outcome.guard)
				// Wait for the next thing that can change the decision, in
				// Rust's biased order.
				select {
				case <-acpExited.cancelled():
					return false, nil
				case <-request.reply.receiverGone():
					return false, nil
				default:
				}
				select {
				case <-acpExited.cancelled():
					return false, nil
				case <-request.reply.receiverGone():
					return false, nil
				case reply := <-antigravityRefreshes:
					// A ready cut already holds dispatch; a reservation
					// waiting on this coordinator cannot start another scan.
					reply <- nil
				case <-events.receiver().Ready():
					event, open, _ := events.receiver().TryRecv()
					if open {
						stopped, err := recordOneRuntimeEvent(ctx, relay, inFlight, event, events, &configuration, userShells, monitors, capturing(), startup, subagents)
						if err != nil {
							return false, err
						}
						if stopped {
							return true, nil
						}
						continue
					}
					select {
					case <-acpExited.cancelled():
						return false, nil
					case <-request.reply.receiverGone():
						return false, nil
					case <-changed:
					case <-mutationChanged:
					case <-ctx.Done():
						return false, ctx.Err()
					}
				case <-changed:
				case <-mutationChanged:
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
		}

		onPublished := func(err error) (bool, error) {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			publication.finish(relay, configuration, startup, err)
			return false, dispatch()
		}

		// Rust's select is biased: the ACP exit and quiesce requests, then
		// launch completion, the startup deadline, wakes, an expired text flush and
		// events come first when several are ready.
		var action func() (bool, error)
		select {
		case <-acpExited.cancelled():
			action = onACPExited
		default:
		}
		var quiesceReady <-chan struct{}
		if quiesce != nil && !acpExited.isCancelled() {
			quiesceReady = quiesce.ready()
		}
		takeQuiesce := func() (bool, error) {
			request, ok := quiesce.tryReceive()
			if !ok {
				return false, nil
			}
			return onQuiesce(request)
		}
		if action == nil && quiesceReady != nil {
			select {
			case <-quiesceReady:
				action = takeQuiesce
			default:
			}
		}
		if action == nil && publication.done != nil {
			select {
			case err := <-publication.done:
				action = func() (bool, error) { return onPublished(err) }
			default:
			}
		}
		if action == nil && startupC != nil {
			select {
			case <-startupC:
				action = onStartup
			default:
			}
		}
		if action == nil && wakePending {
			action = onWake
		}
		if action == nil {
			select {
			case <-dispatchWakes.receive():
				action = onWake
			default:
			}
		}
		if action == nil && textC != nil {
			select {
			case <-textC:
				action = onPendingText
			default:
			}
		}
		if action == nil {
			// A closed, drained queue is an event too: onEvent ends the
			// coordinator on it, so it is never polled again.
			if event, ok, closed := events.receiver().TryRecv(); ok || closed {
				action = func() (bool, error) { return onEvent(event, ok) }
			}
		}
		if action == nil {
			select {
			case <-ctx.Done():
				action = func() (bool, error) { return false, ctx.Err() }
			case <-acpExited.cancelled():
				action = onACPExited
			case <-quiesceReady:
				action = takeQuiesce
			case err := <-publication.done:
				action = func() (bool, error) { return onPublished(err) }
			case <-startupC:
				action = onStartup
			case <-dispatchWakes.receive():
				action = onWake
			case <-events.receiver().Ready():
				// Only this goroutine takes events, so Ready means a queued
				// event or a closed queue, which onEvent ends the
				// coordinator on.
				action = takeEvent
			case <-textC:
				action = onPendingText
			case <-mailboxC:
				action = onMailboxLease
			case <-capacityC:
				action = onCapacity
			case <-stopC:
				action = onStop
			case <-kimiC:
				action = onKimiPoll
			case reply := <-antigravityRefreshes:
				action = func() (bool, error) { return onAntigravityRefresh(reply) }
			case <-antigravityScanC:
				action = onAntigravityScan
			case <-antigravityC:
				action = onAntigravityPoll
			case <-verdictPoll:
				action = func() (bool, error) { return false, nil }
			case result := <-loginC:
				action = func() (bool, error) { return onLoginRead(result) }
			case result := <-verdictC:
				action = func() (bool, error) { return onVerdict(result) }
			case result := <-locatorC:
				action = func() (bool, error) { return onLocator(result) }
			}
		}
		for _, stop := range stops {
			stop()
		}
		exit, err := action()
		if err != nil {
			return nil, err
		}
		if exit {
			shutdownVerdicts()
			return acceptedStop, nil
		}
	}
}

// applyVerdictResult applies one finished classification, starting a
// question locator when the answer asks the person for input.
func applyVerdictResult(ctx context.Context, relay *RelayCell, verdict *VerdictClient, result verdictTaskResult, locatorResults chan<- locatorTaskResult, done <-chan struct{}, locatorCancels *[]context.CancelFunc, locatorPending *int, nextLocatorID *uint64, locatorCompletions map[uint64]uint64) error {
	generation := result.generation
	attempt := result.attempt
	if attempt == nil {
		attempt = &VerdictAttempt{finished: true}
	}
	defer attempt.Close()
	return RelayWriteValue(relay, func(guard *DurableRelay) error {

		if !guard.repliedVerdictIsCurrent(generation) {
			delete(guard.repliedVerdict.inFlight, generation)
			attempt.finish("discarded", "activity_or_generation_changed")
			return nil
		}
		if result.err != nil {
			reason := "request_failed"
			if finalGlideRefusal(result.err) != nil {
				reason = "classifier_rejected"
			}
			if err := guard.failTurnAssessment(generation, reason); err != nil {
				return err
			}
			attempt.finish("unchanged", reason)
			return nil
		}
		reason, appliedRating, err := guard.applyGlideAssessmentWithRating(generation, result.answer)
		if err != nil {
			return err
		}
		if appliedRating != nil {
			attempt.recordAppliedRating(*appliedRating)
		}
		attempt.finish("applied", reason)
		if reason != "user_input_required" {
			return nil
		}
		completed, ok := guard.questionLocatorCompletion(generation)
		if !ok {
			return nil
		}
		request := guard.questionLocatorRequest(generation)
		switch {
		case request != nil && len(request.MessageIDs) == 1:
			var target *string
			if id, ok := core.TranscriptStableID(request.MessageIDs[0]); ok {
				target = &id
				if verdict != nil {
					verdict.logSingleQuestion(guard.TurnContext().SessionID(), request, id)
				}
			}
			_, err := guard.finishQuestionLocator(completed, target)
			return err
		case request != nil && verdict != nil:
			client := *verdict
			session := guard.TurnContext().SessionID()
			located := *request
			*nextLocatorID++
			id := *nextLocatorID
			locatorCompletions[id] = completed
			taskCtx, cancel := context.WithCancel(ctx)
			*locatorCancels = append(*locatorCancels, cancel)
			*locatorPending++
			go func() {
				outcome := locatorTaskResult{id: id, ids: located.MessageIDs}
				func() {
					defer func() {
						if p := async.CapturePanic(recover()); p != nil {
							slog.Error("question locator task failed", "target", "mj_jev", "panic", p.Error(), "stack", p.Stack)
						}
					}()
					outcome.index, outcome.located, outcome.err = client.locateQuestion(taskCtx, session, &located)
				}()
				select {
				case locatorResults <- outcome:
				case <-done:
				}
			}()
			return nil
		default:
			_, err := guard.finishQuestionLocator(completed, nil)
			return err
		}
	})
}

// recoverAuthentication consults the same identity that credential
// installation publishes. This is supplemental evidence; neither dispatch
// nor recovery waits on filesystem I/O.
func recoverAuthentication(relay *RelayCell) error {
	return RelayWriteValue(relay, func(guard *DurableRelay) error {

		ordinal, _, ok := guard.authenticationRetryIntent()
		if !ok {
			return nil
		}
		if login := guard.loginIdentity.heldFingerprint(); login != nil {
			_, err := guard.submitAuthenticationRetry(ordinal, *login)
			return err
		}
		return nil
	})
}

// DispatchCapture is what observing a sub-agent's finishing prompt needs
// from its coordinator: the observer, and the channel that says a command
// has been accepted. (Rust: Capture, renamed because work_facts and
// move_workspace also declare a Capture.)
type DispatchCapture struct {
	observer *WorkObserver
	wakes    *dispatchWakeChannel
	// wakePending is set when the capture consumed a dispatch wake, so the
	// coordinator's wake arm still runs afterwards, advances its checkpoint
	// watermark and claims a BeginCheckpoint accepted during the capture.
	wakePending *bool
}

// captureWhileOpen observes a sub-agent's work for the prompt that is
// finishing, together with whatever else must happen before its outcome is
// published (for Kimi, waiting for the turn's native records to settle): the
// time added is the slowest of them, not their sum. The next turn cannot
// start meanwhile: the next prompt is dispatched by this task after the
// outcome is recorded.
//
// There is no timeout of ours. The observation ends by itself, or is
// cancelled by what really ends a turn early: the harness stopping or
// restarting, its event channel closing, or the relay holding a cancellation
// or a Close it has not yet delivered (this task is what dispatches those,
// so they would otherwise wait behind a Git read that does not return;
// dropping the observation kills its Git children). A park waits for the
// report, which waits for the outcome. The outcome is then published with
// the facts unavailable and the reason. Events that arrive while it runs
// belong after the outcome, and are kept, in order, in deferred. Wakes
// consumed here need no replay: the caller dispatches pending commands once
// the outcome is recorded.
func captureWhileOpen(ctx context.Context, capture *DispatchCapture, relay *RelayCell, events *runtimeEventReceiver, deferred *[]core.RuntimeEvent) core.WorkFacts {
	// The relay is asked on entry and on every wake, never only on a wake:
	// the wake of a command accepted just before this prompt's event was
	// drained is already consumed, and the command is still waiting for this
	// task.
	endsForCommand := func() bool {
		return RelayReadValue(relay, func(guard *DurableRelay) bool {
			return guard.UndeliveredCancellationOrClosePending()
		})
	}
	const commandAccepted = "a cancellation or close was accepted while the turn's observation was being taken"
	if endsForCommand() {
		return core.WorkFactsUnavailable(commandAccepted)
	}
	observationCtx, stopObservation := context.WithCancel(ctx)
	defer stopObservation()
	observation := make(chan core.WorkFacts, 1)
	go func() { observation <- WorkFactsCapture(observationCtx, capture.observer) }()
	for {
		// The observation is biased first, as in Rust.
		select {
		case facts := <-observation:
			return facts
		default:
		}
		select {
		case facts := <-observation:
			return facts
		case <-ctx.Done():
			return core.WorkFactsUnavailable("the worker stopped while the turn's observation was being taken")
		case <-capture.wakes.receive():
			*capture.wakePending = true
			if endsForCommand() {
				return core.WorkFactsUnavailable(commandAccepted)
			}
		case <-events.receiver().Ready():
			event, ok, _ := events.receiver().TryRecv()
			if !ok {
				// Closed and drained: nothing more can arrive.
				return core.WorkFactsUnavailable("the harness exited while the turn's observation was being taken")
			}
			ends := false
			switch event.(type) {
			case core.RuntimeEventStopped, core.RuntimeEventHarnessRestarting:
				ends = true
			default:
			}
			*deferred = append(*deferred, event)
			if ends {
				return core.WorkFactsUnavailable("the harness stopped while the turn's observation was being taken")
			}
		}
	}
}

// recordOneRuntimeEvent prepares, observes (for a sub-agent's finishing
// prompt) and records one runtime event, then the events that arrived while
// it was observed.
func recordOneRuntimeEvent(ctx context.Context, relay *RelayCell, inFlight map[string]core.RelayCommand, event core.RuntimeEvent, events *runtimeEventReceiver, sessionConfiguration *sessionConfiguration, userShells *UserShellRegistry, monitors *taskMonitors, capture *DispatchCapture, startup *harnessStartup, subagents *SubagentEndpoint) (bool, error) {
	return recordEventsInOrder(ctx, relay, inFlight, []core.RuntimeEvent{event}, events, sessionConfiguration, userShells, monitors, capture, startup, subagents)
}

// recordEventsInOrder records queue in order. What arrives while one event
// is observed belongs after it, and is itself a later event of the same
// kind: it is judged by the same rule, so an autonomous turn that ends
// inside an observation is observed too.
func recordEventsInOrder(ctx context.Context, relay *RelayCell, inFlight map[string]core.RelayCommand, queue []core.RuntimeEvent, events *runtimeEventReceiver, sessionConfiguration *sessionConfiguration, userShells *UserShellRegistry, monitors *taskMonitors, capture *DispatchCapture, startup *harnessStartup, subagents *SubagentEndpoint) (bool, error) {
	for len(queue) > 0 {
		event := queue[0]
		queue = queue[1:]
		var deferred []core.RuntimeEvent
		stopped, err := observeAndRecord(ctx, relay, inFlight, event, events, &deferred, sessionConfiguration, userShells, monitors, capture, startup, subagents)
		events.applied()
		if err != nil {
			return false, err
		}
		if stopped {
			return true, nil
		}
		queue = append(queue, deferred...)
	}
	return false, nil
}

// settleAntigravityTurn records the queued ACP output ahead of the Stop's
// durable turn boundary, then settles the turn the Stop ended.
func settleAntigravityTurn(ctx context.Context, relay *RelayCell, inFlight map[string]core.RelayCommand, events *runtimeEventReceiver, sessionConfiguration *sessionConfiguration, userShells *UserShellRegistry, monitors *taskMonitors, capture *DispatchCapture, startup *harnessStartup, subagents *SubagentEndpoint) (bool, error) {
	stopped, err := recordQueuedRuntimeEvents(ctx, relay, inFlight, events, sessionConfiguration, userShells, monitors, events.len(), capture, startup, subagents)
	if err != nil || stopped {
		return stopped, err
	}
	pending := RelayReadValue(relay, func(guard *DurableRelay) bool { return guard.HasPendingAntigravityTurnSettle() })
	if !pending {
		return false, nil
	}
	if monitors.antigravity != nil {
		if err := monitors.antigravity.refresh(ctx, relay, true); err != nil {
			return false, err
		}
	}
	var deferred []core.RuntimeEvent
	var facts *core.WorkFacts
	if capture != nil {
		if err := flushPendingTextChunkOnWriter(relay); err != nil {
			return false, err
		}
		observed := captureWhileOpen(ctx, capture, relay, events, &deferred)
		facts = &observed
	}
	reportable, settleErr := RelayWriteResult(relay, func(guard *DurableRelay) (*ReportableLocalFinish, error) {
		guard.OfferSettleFacts(facts)
		_, settleErr := guard.SettlePendingAntigravityHarnessTurn()
		guard.OfferSettleFacts(nil)
		if settleErr != nil {
			return nil, settleErr
		}
		// This settlement does not pass through recordRuntimeEventWithFacts,
		// so take its reportability here and deliver it.
		return guard.takeReportableLocalFinish(), nil
	})
	if settleErr != nil {
		return false, settleErr
	}
	deliverLocalFinish(subagents, recordedRuntimeEvent{reportable: reportable})
	return recordEventsInOrder(ctx, relay, inFlight, deferred, events, sessionConfiguration, userShells, monitors, capture, startup, subagents)
}

func observeAndRecord(ctx context.Context, relay *RelayCell, inFlight map[string]core.RelayCommand, event core.RuntimeEvent, events *runtimeEventReceiver, deferred *[]core.RuntimeEvent, sessionConfiguration *sessionConfiguration, userShells *UserShellRegistry, monitors *taskMonitors, capture *DispatchCapture, startup *harnessStartup, subagents *SubagentEndpoint) (bool, error) {
	if toolCallFinished(event) && monitors.refMonitor != nil {
		monitors.refMonitor.toolFinished()
	}
	_, observe := event.(core.RuntimeEventPromptFinished)
	if capture != nil && !observe {
		observe = RelayReadValue(relay, func(guard *DurableRelay) bool {
			return guard.needsAutonomousTurnCapture(event)
		})
	}
	var workFacts *core.WorkFacts
	if capture != nil && observe {
		// The coordinator cannot service its text timer while capturing facts.
		if err := flushPendingTextChunkOnWriter(relay); err != nil {
			return false, err
		}
		prepared := make(chan error, 1)
		go func() { prepared <- monitors.prepareEvent(ctx, relay, &event) }()
		facts := captureWhileOpen(ctx, capture, relay, events, deferred)
		if err := <-prepared; err != nil {
			return false, err
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		workFacts = &facts
	} else if err := monitors.prepareEvent(ctx, relay, &event); err != nil {
		return false, err
	}
	var reload *HarnessReload
	if restarting, ok := event.(core.RuntimeEventHarnessRestarting); ok && restarting.Reload != nil {
		reload, _ = restarting.Reload.(*HarnessReload)
		restarting.Reload = nil
		event = restarting
	}
	trackUserShellCompletion(userShells, event)
	recorded, err := recordRuntimeEventWithStartup(relay, inFlight, event, sessionConfiguration, workFacts, startup)
	if reload != nil {
		if transition, applied, ok := reload.take(); ok {
			var runtime *AppliedReloadRuntime
			if transition != nil && err == nil {
				runtime, err = applyHarnessReloadTransition(ctx, relay, monitors, transition)
			}
			if err == nil {
				if runtime != nil {
					*sessionConfiguration = sessionConfigurationOpeningReload
					// Overlay and configurators belong to preparation; only
					// the replacement bridge's startup consumes this
					// deadline.
					if startup != nil {
						*startup = newHarnessStartupOn(startup.clock)
					}
				}
				restorePlan := RelayReadValue(relay, func(guard *DurableRelay) core.PlanRequirement {
					return guard.savedPlan(reload.harness)
				})
				applied <- reloadOutcome{runtime: runtime, restorePlan: restorePlan}
				deliverLocalFinish(subagents, recorded)
				return recorded.stopped, nil
			}
			if transition == nil {
				return false, err
			}
			resolution, resolveErr := reloadFailureResolution(relay, err.Error())
			if resolveErr != nil {
				return false, resolveErr
			}
			committed := resolution.Kind == ReloadResolutionFailedAfterCommit
			applied <- reloadOutcome{failure: &resolution}
			if committed {
				return false, core.WorkerHarnessStartupFailure{Message: err.Error(), NoSpace: new(core.IsNoSpace(err))}
			}
			return false, err
		}
	}
	if err != nil {
		return false, err
	}
	deliverLocalFinish(subagents, recorded)
	return recorded.stopped, nil
}

// rawLaunchPublication belongs to the coordinator. The relay keeps the
// pending write until completion, gating readiness and dispatch even when a
// second configuration arrives in the same batch.
type rawLaunchPublication struct {
	done   <-chan error
	cancel context.CancelFunc
}

func beginRawLaunchPublication(ctx context.Context, write func(context.Context) error) rawLaunchPublication {
	writeCtx, cancel := context.WithTimeout(ctx, localPreparationStepTimeout)
	done := make(chan error, 1)
	go func() {
		// A stalled syscall may outlive the worker. It owns only the
		// immutable record and its scratch, never the relay or its writer.
		_, err := fileReadOffRuntime(writeCtx, "publish raw launch baseline", func() (struct{}, error) {
			return struct{}{}, write(writeCtx)
		})
		done <- err
	}()
	return rawLaunchPublication{done: done, cancel: cancel}
}

func (p *rawLaunchPublication) stop() {
	if p.cancel != nil {
		p.cancel()
	}
}

func (p *rawLaunchPublication) finish(relay *RelayCell, configuration sessionConfiguration, startup *harnessStartup, err error) {
	p.stop()
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("could not publish raw launch baseline; continuing without baseline", "session_id", relay.sessionID, "error", err)
	}
	relay.Write(func(guard *DurableRelay) {
		promote := configuration.isReady() && guard.deferReadyForRawLaunch()
		guard.rawLaunch = nil
		if !promote {
			return
		}
		guard.promoteHarnessLaunch(guard.harnessLaunchPending.ReadyMs)
		if startup != nil {
			state := guard.OperationalState()
			startup.observeEvent(false, nil, state.NativeSessionIsReady())
		}
	})
	*p = rawLaunchPublication{}
}

// deliverLocalFinish hands off a completed turn's local report without
// blocking the coordinator.
func deliverLocalFinish(subagents *SubagentEndpoint, recorded recordedRuntimeEvent) {
	if recorded.stopped {
		return
	}
	if subagents != nil && recorded.reportable != nil {
		subagents.spawnLocalFinish(*recorded.reportable)
	}
}

// reloadFailureResolution classifies a reload failure: after the candidate
// was committed it is recorded on the hold as FailedAfterCommit, before it
// it is a refusal that leaves the old state standing.
//
// The write-ahead record on disk is the commit boundary: once it exists the
// reload is committed even if the relay never recorded it (a failure
// persisting Committed, or syncing the record's directory), and recording the
// failure on the hold is best effort.
func reloadFailureResolution(relay *RelayCell, message string) (ReloadResolution, error) {
	return RelayWriteResult(relay, func(guard *DurableRelay) (ReloadResolution, error) {
		return reloadFailureResolutionLocked(guard, message)
	})
}

// reloadFailureResolutionLocked is reloadFailureResolution on the relay
// writer.
func reloadFailureResolutionLocked(guard *DurableRelay, message string) (ReloadResolution, error) {
	if existing, ok := guard.failedAfterCommitReloadMessage(); ok {
		return ReloadResolution{Kind: ReloadResolutionFailedAfterCommit, Message: existing}, nil
	}
	_, statErr := os.Stat(filepath.Join(guard.Root(), runtimeReloadLayout().pending))
	pendingExists := statErr == nil
	operation, store, committed := guard.committedReloadOperation()
	if pendingExists || committed {
		identified := committed
		if !committed {
			state := guard.OperationalState()
			if state.InPlaceMoveHold != nil && state.StoreID != nil {
				operation, store, identified = state.InPlaceMoveHold.OperationID, *state.StoreID, true
			}
		}
		if identified {
			if err := guard.markInPlaceHarnessFailedAfterCommit(operation, store, message); err != nil {
				slog.Warn("could not persist post-commit reload failure", "error", err)
			}
		}
		return ReloadResolution{Kind: ReloadResolutionFailedAfterCommit, Message: message}, nil
	}
	return ReloadResolution{Kind: ReloadResolutionRefusedBeforeCommit, Message: message}, nil
}

// applyHarnessReloadTransition installs an in-place reload's harness state
// at its HarnessRestarting. With a commit action it first commits and applies
// a staged candidate (the write-ahead record, then the hold's Committed
// phase, then the overlay) or publishes a legacy launch, runs the profile
// configurators and writes the supervisor spec. It then swaps the shared
// credential endpoint, which drains in-flight Stop hooks, sets the relay
// policies, retires the old harness's process state, reads the committed
// login, and replaces the task monitors. The replacement bridge starts only
// after this returns; the runtime it returns is what that bridge runs with,
// nil without a commit action.
func applyHarnessReloadTransition(ctx context.Context, relay *RelayCell, monitors *taskMonitors, transition *HarnessReloadTransition) (*AppliedReloadRuntime, error) {
	var nextRefRoot *string
	var runtime *AppliedReloadRuntime
	if action := transition.commit; action != nil {
		transition.commit = nil
		setup, ok := action.claim()
		if !ok {
			return nil, errors.New("the in-place harness reload was abandoned before it applied")
		}
		root := action.root
		pending := action.pending
		launchConfig := action.launchConfig
		environment := action.environment
		supervisorSpec := action.supervisorSpec
		staged := pending.CandidateID != ""
		if staged {
			// The setup is kept: the committed reload publishes it by name.
			name := filepath.Base(setup.path)
			pending.GitSetupName = &name
			committed, err := core.SpawnBlocking(func() error {
				if relay.rootOwner != nil && evidenceLaunchID != "" {
					if err := relay.rootOwner.AdvanceSettingsRevision(); err != nil {
						return err
					}
				}
				return commitPendingReload(root, &pending)
			}).Join(ctx)
			if err == nil {
				err = committed
			}
			if err != nil {
				return nil, err
			}
			relay.Write(func(guard *DurableRelay) {
				err = guard.markInPlaceHarnessCommitted(pending.OperationID, pending.ExpectedStoreID)
			})
			if err != nil {
				return nil, err
			}
			if err := applyReloadWithProjectMemory(ctx, monitors.projectMemoryEndpoint(), root, pending, launchConfig.ProjectMemory, relay.rootOwner); err != nil {
				return nil, err
			}
		} else if err := publishGitSetup(root, setup); err != nil {
			// Rust keeps the setup before it publishes, so a failure leaves it.
			return nil, err
		}
		before := maps.Clone(launchConfig.Environment)
		// Rust runs the configurators under a fresh cancellation token.
		registered, boundary, mailbox, err := applyProfileConfiguration(context.WithoutCancel(ctx), root, &launchConfig,
			action.capabilities, environment, action.sandbox, nil)
		if err != nil {
			return nil, err
		}
		applyProfileEnvironmentDelta(&launchConfig, before, environment, &supervisorSpec)
		if !staged {
			if launchConfig.NoGithubCredentials {
				if err := core.RemoveGithubToken(filepath.Join(root, "github-token")); err != nil {
					return nil, err
				}
			}
			if relay.rootOwner != nil && evidenceLaunchID != "" {
				if err := relay.rootOwner.AdvanceSettingsRevision(); err != nil {
					return nil, err
				}
			}
			if err := action.diskLaunch.Write(filepath.Join(root, runtimeReloadLayout().settings)); err != nil {
				return nil, err
			}
		}
		// The listener follows the committed launch; a refused reload leaves
		// the previous harness's socket unchanged.
		var subagents *SubagentEndpoint
		if action.capabilities.subagentRole != nil || launchConfig.GithubSubscribe {
			subagents, err = action.sharedSubagents.ensureEndpoint(core.CurrentRuntime(), root, relay,
				launchConfig.SubagentKind, launchConfig.HandbackTool, action.capabilities.subagentRole != nil, nil)
			if err != nil {
				return nil, err
			}
		} else if err := action.sharedSubagents.closeSocket(root); err != nil {
			return nil, err
		}
		// Both paths have committed the launch. A crash before this line is
		// settled when the next worker start adopts the same launch.
		if err := func() error {
			return RelayWriteValue(relay, func(guard *DurableRelay) error {

				return guard.AdoptLaunch(&launchConfig)
			})
		}(); err != nil {
			return nil, err
		}
		supervisorPath := filepath.Join(root, "acp-supervisor.json")
		written, err := core.SpawnBlocking(func() error {
			data, err := core.SerdeJSON(&supervisorSpec)
			if err != nil {
				return err
			}
			return atomicPrivateWrite(supervisorPath, data)
		}).Join(ctx)
		if err == nil {
			err = written
		}
		if err != nil {
			return nil, err
		}
		nextRefRoot = &launchConfig.Cwd
		transition.boundaryMailboxHookAvailable = boundary
		transition.mailboxDeliveryMode = mailbox
		var utilSocket *UtilMcpSocket
		if monitors.utilMCP != nil {
			if err := monitors.utilMCP.reconcile(launchConfig.Harness, environment, launchConfig.GithubSubscribe, subagents); err != nil {
				return nil, err
			}
			utilSocket = launchUtilMcpSocket(root, launchConfig.GithubSubscribe, registered)
		}
		socket := launchSubagentMcpSocket(root, &launchConfig, action.capabilities.subagentRole, registered)
		reviewTools := socket.givesReviewTools(launchConfig.Harness)
		transition.reviewTools = &reviewTools
		runtime = &AppliedReloadRuntime{
			committed:         staged,
			environment:       environment,
			subagentMCPSocket: socket,
			utilMCPSocket:     utilSocket,
			managedSubagent:   action.capabilities.managedSubagent,
		}
	}
	// Stop holds the endpoint read guard until it applies its SQLite sample.
	// Drain those hooks before retiring state they may have just written.
	transition.sharedCredentials.set(transition.credentials)
	var err error
	var loginIdentity *ClaudeLoginIdentity
	relay.Write(func(guard *DurableRelay) {
		guard.SetTurnVerdictHarness(transition.harness)
		guard.authenticationLoginPath = transition.claudeLoginPath
		guard.SetSteeringDeliveryMode(transition.harness, transition.boundaryMailboxHookAvailable)
		guard.updateMailboxDeliveryMode(transition.mailboxDeliveryMode)
		if transition.reviewTools != nil {
			guard.SetReviewTools(*transition.reviewTools)
		}
		guard.SetHarnessTurnPolicy(harnessTurnPolicyFor(transition.harness))
		guard.SetBackgroundWorkPolicy(backgroundWorkPolicyFor(transition.harness))
		err = guard.retireHarnessProcessState()
		loginIdentity = guard.loginIdentity
	})
	if err != nil {
		return nil, err
	}
	if transition.credentials.err == nil {
		endpoint := transition.credentials.endpoint
		if err := observeInitialLogin(ctx, &endpoint, loginIdentity); err != nil {
			slog.Warn("could not read committed login before harness restart", "error", err)
		}
	} else {
		loginIdentity.installed(nil)
	}
	monitors.replace(newTaskMonitors(transition.harness, transition.credentials))
	if nextRefRoot != nil {
		monitors.watchGitRefs(*nextRefRoot, relay)
	}
	return runtime, nil
}

// applyReloadWithProjectMemory applies a committed reload while it holds the
// project memory I/O permit, and publishes the next project memory
// configuration under the same permit, so a relay memory request can never
// see the replica or baseline mid-reload.
func applyReloadWithProjectMemory(ctx context.Context, memory projectMemoryEndpoint, root string, pending core.PendingInPlaceReload, nextMemory *core.ProjectMemoryLaunchConfig, owner *WorkerRootOwner) error {
	// The semaphore is never closed; only the caller's cancellation ends the
	// wait, as dropping Rust's future does. The test notification fires once
	// the reload is in line, which Rust's single-threaded test runtime
	// guarantees by the time the notified test runs.
	if err := memory.io.acquire(ctx, func() { unixNotifyOne(memory.reloadIoRequested) }); err != nil {
		return err
	}
	applied, err := core.SpawnBlocking(func() error {
		defer memory.io.release()
		if err := syncPendingReloadDir(root); err != nil {
			return err
		}
		if owner != nil && evidenceLaunchID != "" {
			if _, err := applyCommittedReloadIn(root, &pending, retireAppliedCandidate, fencedReloadLayout, false); err != nil {
				return err
			}
			if err := owner.advanceSettingsRevision(pending.OperationID); err != nil {
				return err
			}
			if err := removeIncludedReload(root, pending.OperationID); err != nil {
				return err
			}
		} else if _, err := applyCommittedReload(root, &pending); err != nil {
			return err
		}
		memory.config.set(nextMemory)
		return nil
	}).Join(ctx)
	if err != nil {
		return err
	}
	return applied
}

// recordRuntimeEventWithStartup is one writer operation: the decision to
// record the event, the reload and startup bookkeeping around it and the
// startup progress they imply share one view of the relay.
func recordRuntimeEventWithStartup(relay *RelayCell, inFlight map[string]core.RelayCommand, event core.RuntimeEvent, sessionConfiguration *sessionConfiguration, workFacts *core.WorkFacts, startup *harnessStartup) (recordedRuntimeEvent, error) {
	return RelayWriteResult(relay, func(guard *DurableRelay) (recordedRuntimeEvent, error) {
		return recordRuntimeEventWithStartupLocked(guard, inFlight, event, sessionConfiguration, workFacts, startup)
	})
}

// The bridge's retained stderr can signal a full disk to the storage owner,
// but only the startup cause can tell us whether to retry after space returns.
func sessionFaultStartupFailure(fault core.RuntimeEventSessionFault) error {
	cause, diagnostics, _ := strings.Cut(fault.Message, "\n")
	failure := core.WorkerHarnessStartupFailure{Message: cause, NoSpace: fault.NativeNoSpace}
	if diagnostics != "" {
		return fmt.Errorf("%s: %w", diagnostics, failure)
	}
	return failure
}

func recordRuntimeEventWithStartupLocked(relay *DurableRelay, inFlight map[string]core.RelayCommand, event core.RuntimeEvent, sessionConfiguration *sessionConfiguration, workFacts *core.WorkFacts, startup *harnessStartup) (recordedRuntimeEvent, error) {
	restarting, configured := false, false
	switch event.(type) {
	case core.RuntimeEventHarnessRestarting, core.RuntimeEventContextClearing:
		restarting = true
	case core.RuntimeEventSessionConfigured:
		configured = true
	default:
	}
	_, promptFinished := event.(core.RuntimeEventPromptFinished)
	var milestone *startupPhase
	switch event := event.(type) {
	case core.RuntimeEventConnected:
		if event.ProtocolVersion != nil && event.Capabilities != nil {
			initialized := startupPhaseInitialized
			milestone = &initialized
		}
	case core.RuntimeEventSessionStarted, core.RuntimeEventContextCleared:
		opened := startupPhaseOpened
		milestone = &opened
	default:
	}
	reloadOpening := *sessionConfiguration == sessionConfigurationOpeningReload
	if !reloadOpening && !sessionConfiguration.isReady() {
		_, _, reloadOpening = relay.committedReloadOperation()
	}
	var failure error
	switch event := event.(type) {
	case core.RuntimeEventSessionFault:
		if reloadOpening || (startup != nil && *sessionConfiguration == sessionConfigurationOpening) {
			failure = sessionFaultStartupFailure(event)
		}
	case core.RuntimeEventStopped:
		if reloadOpening {
			failure = core.WorkerHarnessStartupFailure{
				Message: "ACP runtime stopped before replacement harness opened", NoSpace: new(false),
			}
		}
	default:
	}
	if reloadOpening && failure != nil {
		if _, err := reloadFailureResolutionLocked(relay, WorkerExitCause(failure)); err != nil {
			return recordedRuntimeEvent{}, err
		}
		return recordedRuntimeEvent{}, failure
	}
	recorded, err := recordRuntimeEventWithFactsLocked(relay, inFlight, event, workFacts)
	if err != nil {
		return recordedRuntimeEvent{}, err
	}
	if failure != nil {
		// The worker exits before the runtime's Stopped is recorded. Clear
		// any question the bridge asked while opening, as Stopped would, so
		// no invisible question outlives this harness. In-flight commands
		// are left for the next boot's recovery.
		if _, err := relay.RecordObservation(core.RelayObservationElicitationsCleared{}); err != nil {
			return recordedRuntimeEvent{}, err
		}
		return recordedRuntimeEvent{}, failure
	}
	if configured {
		if err := relay.finishCommittedReload(); err != nil {
			return recordedRuntimeEvent{}, err
		}
		*sessionConfiguration = sessionConfigurationReady
		// The process scan needs the first configuration instant, even
		// when another event in this batch delays publication.
		if relay.deferReadyForRawLaunch() && relay.harnessLaunchPending.ReadyMs == 0 {
			relay.harnessLaunchPending.ReadyMs = max(core.EpochMillis(), 1)
		}
	} else if (restarting || (promptFinished && !relay.isAcpReady())) && sessionConfiguration.isReady() {
		// Allow dispatch again only after the fresh bridge configures
		// itself. Its failure is no longer a failure to open this worker's
		// session.
		*sessionConfiguration = sessionConfigurationReopening
	}
	if startup != nil {
		ready := false
		if sessionConfiguration.isReady() {
			state := relay.OperationalState()
			// Configuration ends the harness deadline. Publication has
			// its own budget and withholds externally visible readiness.
			ready = state.NativeSessionIsReady() || relay.deferReadyForRawLaunch()
		}
		startup.observeEvent(restarting, milestone, ready)
	}
	return recorded, nil
}

// recordRuntimeEventBatch records the complete batch already emitted by the
// ACP runtime before admitting a checkpoint barrier. A command event may
// itself materialize several durable observations, and queued notification
// events belong to the cut ahead of any waiting barrier.
func recordRuntimeEventBatch(ctx context.Context, relay *RelayCell, inFlight map[string]core.RelayCommand, first core.RuntimeEvent, events *runtimeEventReceiver, sessionConfiguration *sessionConfiguration, userShells *UserShellRegistry, monitors *taskMonitors, capture *DispatchCapture, startup *harnessStartup, subagents *SubagentEndpoint) (bool, error) {
	stopped, err := recordOneRuntimeEvent(ctx, relay, inFlight, first, events, sessionConfiguration, userShells, monitors, capture, startup, subagents)
	if err != nil || stopped {
		return stopped, err
	}
	return recordQueuedRuntimeEvents(ctx, relay, inFlight, events, sessionConfiguration, userShells, monitors, events.len(), capture, startup, subagents)
}

// recordQueuedRuntimeEvents records at most maximum events already queued,
// without waiting for more. A closed event channel interrupts the commands
// in flight and stops the coordinator.
func recordQueuedRuntimeEvents(ctx context.Context, relay *RelayCell, inFlight map[string]core.RelayCommand, events *runtimeEventReceiver, sessionConfiguration *sessionConfiguration, userShells *UserShellRegistry, monitors *taskMonitors, maximum int, capture *DispatchCapture, startup *harnessStartup, subagents *SubagentEndpoint) (bool, error) {
	for recorded := 0; recorded < maximum; recorded++ {
		event, ok, closed := events.receiver().TryRecv()
		switch {
		case ok:
			stopped, err := recordOneRuntimeEvent(ctx, relay, inFlight, event, events, sessionConfiguration, userShells, monitors, capture, startup, subagents)
			if err != nil || stopped {
				return stopped, err
			}
			if (recorded+1)%256 == 0 {
				runtime.Gosched()
			}
		case closed:
			if err := interruptInFlight(relay, inFlight); err != nil {
				return false, err
			}
			return true, nil
		default:
			return false, nil
		}
	}
	return false, nil
}

func trackUserShellCompletion(userShells *UserShellRegistry, event core.RuntimeEvent) {
	if finished, ok := event.(core.RuntimeEventUserShellFinished); ok {
		userShells.Completed(finished.RequestID)
	}
}

// recordRuntimeEvent records one runtime event with no work facts (Rust:
// cfg(test)).
func recordRuntimeEvent(relay *RelayCell, inFlight map[string]core.RelayCommand, event core.RuntimeEvent) (bool, error) {
	recorded, err := recordRuntimeEventWithFacts(relay, inFlight, event, nil)
	return recorded.stopped, err
}

// recordRuntimeEventWithFacts records one runtime event. workFacts is what
// the worker observed of its agent's work for a finishing prompt, published
// with that prompt's outcome. Reports whether the runtime stopped.
func recordRuntimeEventWithFacts(relay *RelayCell, inFlight map[string]core.RelayCommand, event core.RuntimeEvent, workFacts *core.WorkFacts) (recordedRuntimeEvent, error) {
	return RelayWriteResult(relay, func(guard *DurableRelay) (recordedRuntimeEvent, error) {
		return recordRuntimeEventWithFactsLocked(guard, inFlight, event, workFacts)
	})
}

// recordRuntimeEventWithFactsLocked is recordRuntimeEventWithFacts on the
// relay writer (Rust's `record_runtime_event_locked`).
func recordRuntimeEventWithFactsLocked(guard *DurableRelay, inFlight map[string]core.RelayCommand, event core.RuntimeEvent, workFacts *core.WorkFacts) (recordedRuntimeEvent, error) {
	_, stopped := event.(core.RuntimeEventStopped)
	// A prompt's facts ride in its own outcome below; for any other event
	// they are what a settlement of an autonomous turn takes. Every event
	// replaces them, so none outlives the event it was observed for.
	if _, prompt := event.(core.RuntimeEventPromptFinished); prompt {
		guard.OfferSettleFacts(nil)
	} else {
		guard.OfferSettleFacts(workFacts)
		workFacts = nil
	}
	if err := recordRuntimeEventLocked(guard, inFlight, event, workFacts); err != nil {
		return recordedRuntimeEvent{}, err
	}
	// An event that settled nothing leaves the observation unused.
	guard.OfferSettleFacts(nil)
	return recordedRuntimeEvent{stopped: stopped, reportable: guard.takeReportableLocalFinish()}, nil
}

// recordRuntimeEventLocked journals one runtime event on the relay writer.
// Whether this event can wait behind a ready checkpoint barrier is the
// relay's decision, made where it journals (appendRelayEvent). An event that
// journals nothing leaves the cut held.
func recordRuntimeEventLocked(relay *DurableRelay, inFlight map[string]core.RelayCommand, event core.RuntimeEvent, workFacts *core.WorkFacts) error {
	observe := func(observations ...core.RelayObservation) error {
		for _, observation := range observations {
			if _, err := relay.RecordObservation(observation); err != nil {
				return err
			}
		}
		return nil
	}
	complete := func(requestID string, outcome core.RelayCommandOutcome) error {
		_, err := relay.RecordCommandCompleted(requestID, outcome)
		return err
	}
	switch event := event.(type) {
	case core.RuntimeEventConnected:
		if event.ProtocolVersion == nil || event.Capabilities == nil {
			return observe(core.RelayObservationWarning{Message: "ACP initialized without capability metadata"})
		}
		RecordStartupStep(relay.Root(), "acp-initialized")
		if err := observe(core.RelayObservationAgentInitialized{
			ProtocolVersion: *event.ProtocolVersion,
			Capabilities:    *event.Capabilities,
			AgentInfo:       event.AgentInfo,
		}); err != nil {
			return err
		}
		relay.SetSteeringSupported(event.SteeringSupported)
		relay.parkToolBlocker = event.ParkToolBlocker
		// Every bridge that advertises the steering extension queues the
		// steer until the running turn can take it, at its next tool
		// boundary. Hook-based harnesses (Claude, Antigravity) also steer
		// automatically when their boundary hook is installed.
		automatic := relay.EffectiveSteeringSupported()
		relay.SetAutomaticSteering(automatic != nil && *automatic)
	case core.RuntimeEventBridgeRetired:
		return relay.retireAgentTerminalConnection(event.TerminalConnectionID)
	case core.RuntimeEventContextClearing:
		// The previous bridge has exited, including when opening the new
		// conversation fails and /clear rolls back to its native session.
		return relay.retireHarnessProcessState()
	case core.RuntimeEventContextCleared:
		if err := complete(event.RequestID, core.RelayCommandOutcomeContextCleared{
			NativeSessionID: event.NativeSessionID,
			Memory:          event.Memory,
		}); err != nil {
			return err
		}
		delete(inFlight, event.RequestID)
	case core.RuntimeEventSessionStarted:
		RecordStartupStep(relay.Root(), "acp-session-open")
		if err := relay.BeginPendingParkedMove(); err != nil {
			return err
		}
		// A carried Plan must survive a stop before the catalogue arrives.
		if event.Plan.DecisionPending() {
			if err := relay.holdForPlanDecision(event.Plan); err != nil {
				return err
			}
		}
		if event.Plan == core.RestorePlan && relay.snapshot.Config[core.PlanRecoveryID] != "" {
			// A new harness may have no catalogue (Grok). Record the actual
			// selection before retiring the portable requirement.
			h := relay.snapshot.AcceptedLaunch.Harness
			if err := observe(core.RelayObservationConfigurationUpdated{Key: h.PlanSelectorKey(), Value: h.PlanModeID()}); err != nil {
				return err
			}
			if err := relay.commitWithRetirement([]string{core.PlanRecoveryID}, nil); err != nil {
				return err
			}
		}
		if !event.Resumed && event.Plan != core.RestorePlan {
			if err := relay.commitWithRetirement(core.SessionModeKeys[:], nil); err != nil {
				return err
			}
		}
		if err := observe(core.RelayObservationSessionOpened{
			NativeSessionID:               event.NativeSessionID,
			Resumed:                       event.Resumed,
			NativeContinuityLost:          event.NativeContinuityLost,
			ReplacedUnusedNativeSessionID: event.ReplacedUnusedNativeSessionID,
		}); err != nil {
			return err
		}
		return relay.completeStartupPrefixes()
	case core.RuntimeEventSessionConfigured:
		return observe(core.RelayObservationSessionConfigured{ConfigOptions: event.ConfigOptions})
	case core.RuntimeEventNativeSessionUsed:
		return relay.MarkNativeSessionUsed()
	case core.RuntimeEventSessionModesConfigured:
		return observe(core.RelayObservationSessionModesConfigured{Modes: event.Modes})
	case core.RuntimeEventNativeAgent:
		return observe(core.RelayObservationNativeAgent{Event: event.Event})
	case core.RuntimeEventNativeGoalResumeSent:
		if err := relay.nativeGoalResumeSent(event.ResumeID, event.Goal); err != nil {
			return err
		}
		event.Applied.Acknowledge()
	case core.RuntimeEventNativeGoalResumeRejected:
		relay.nativeGoalResumeRejected(event.ResumeID)
	case core.RuntimeEventSessionUpdate:
		var update acpschema.SessionUpdate
		if err := json.Unmarshal(event.Update, &update); err != nil {
			decode := fmt.Errorf("decode ACP session update for relay journal: %w", err)
			if err := observe(core.RelayObservationWarning{Message: decode.Error()}); err != nil {
				return err
			}
			return decode
		}
		_, err := relay.RecordSessionUpdate(update)
		return err
	case core.RuntimeEventClaudeBackgroundTasksChanged, core.RuntimeEventClaudeAsyncTaskControlChanged:
		// Historical runtime payloads can still appear in old transcripts.
	case core.RuntimeEventAirTaskChanged:
		return relay.AirTaskChanged(event.SessionID, event.Update)
	case core.RuntimeEventClaudeTurnResult:
		return relay.ClaudeTurnResult(&event.ClaudeTurnResult)
	case core.RuntimeEventElicitationRequested:
		requested := core.RelayObservationElicitationRequested{Request: event.Request, Words: event.Words}
		if event.DelegatedToParent {
			return observe(requested, core.RelayObservationElicitationResolved{ElicitationID: event.Request.ID, Action: "cancel"})
		}
		return observe(requested)
	case core.RuntimeEventGuardianReviewed:
		return observe(core.RelayObservationGuardianReviewed{Review: event.Review})
	case core.RuntimeEventElicitationResolved:
		return observe(core.RelayObservationElicitationResolved{
			ElicitationID:      event.ElicitationID,
			Action:             event.Action,
			Reply:              event.Reply,
			Words:              event.Words,
			Answers:            event.Answers,
			PermissionDecision: event.PermissionDecision,
		})
	case core.RuntimeEventPromptFinished:
		if relay.operatorAway.takeRestartAfterPrompt(event.RequestID) {
			relay.ClearAcpReadiness()
			if event.Diagnostic != nil && event.Diagnostic.Code != nil && *event.Diagnostic.Code == "local_session_busy" {
				relay.recordMcodeStaleTurn(event.RequestID)
			}
		}
		delete(inFlight, event.RequestID)
		return complete(event.RequestID, core.RelayCommandOutcomePrompt{
			StopReason:      event.StopReason,
			Usage:           event.Usage,
			Diagnostic:      event.Diagnostic,
			DiagnosticWords: event.DiagnosticWords,
			WorkFacts:       workFacts,
		})
	case core.RuntimeEventConfigApplied:
		if event.RequestID == "" {
			// Hel applied this selector for itself, recovering a session
			// whose saved value the harness dropped, so no relay command is
			// waiting to be completed. Publish the catalogue the value came
			// from first: the accepted pair is normalized against whatever
			// options are current when the value lands.
			return observe(
				core.RelayObservationSessionConfigured{ConfigOptions: event.ConfigOptions},
				core.RelayObservationConfigurationUpdated{Key: event.Key, Value: event.Value},
			)
		}
		// A SetConfig of a mode selector is reported by its catalogue alone.
		// The applied value can be the request's resolution even when the
		// harness reported another value or dropped the selector, and on its
		// own it would read as a mode no catalogue carries.
		observations := []core.RelayObservation{core.RelayObservationSessionConfigured{ConfigOptions: event.ConfigOptions}}
		if set, ok := relay.snapshot.Dispatches[event.RequestID].Command.(core.RelayCommandSetConfig); !ok || !core.IsSessionModeKey(set.Key) {
			observations = slices.Insert(observations, 0, core.RelayObservation(core.RelayObservationConfigurationUpdated{Key: event.Key, Value: event.Value}))
		}
		if err := observe(observations...); err != nil {
			return err
		}
		if err := complete(event.RequestID, core.RelayCommandOutcomeConfigured{}); err != nil {
			return err
		}
		delete(inFlight, event.RequestID)
	case core.RuntimeEventGoalControlApplied:
		if err := complete(event.RequestID, core.RelayCommandOutcomeGoalControlled{}); err != nil {
			return err
		}
		delete(inFlight, event.RequestID)
	case core.RuntimeEventSessionModeApplied:
		// State the applied mode before the completion, as ConfigApplied does
		// for SetConfig: Grok's set_mode reports no mode list to carry it.
		if err := observe(
			core.RelayObservationSessionConfigured{ConfigOptions: event.ConfigOptions},
			core.RelayObservationSessionModesConfigured{Modes: event.Modes},
			core.RelayObservationConfigurationUpdated{Key: "mode", Value: event.ModeID},
		); err != nil {
			return err
		}
		if err := complete(event.RequestID, core.RelayCommandOutcomeSessionModeSet{}); err != nil {
			return err
		}
		delete(inFlight, event.RequestID)
	case core.RuntimeEventCommandRejected:
		delete(inFlight, event.RequestID)
		_, err := relay.recordCommandRejected(event.RequestID, event.Reason, event.Message, event.Words, event.Plan)
		return err
	case core.RuntimeEventCommandInterrupted:
		delete(inFlight, event.RequestID)
		_, err := relay.recordInterruption(core.DispatchEventInterrupt{
			CommandID: event.RequestID, Reason: event.Reason, Message: event.Message, Words: event.Words,
		})
		return err
	case core.RuntimeEventCancelApplied:
		delete(inFlight, event.RequestID)
		return complete(event.RequestID, core.RelayCommandOutcomeCancelled{})
	case core.RuntimeEventMailboxSteerApplied:
		_, err := relay.AckMailboxSteer(event.LeaseID, event.ActivePromptID)
		return err
	case core.RuntimeEventMailboxSteerReleased:
		return relay.ReleaseMailboxSteer(event.LeaseID, event.ActivePromptID)
	case core.RuntimeEventSteeringUnconfirmed:
		return observe(core.RelayObservationSteeringUnconfirmed{CommandID: event.RequestID, Message: event.Message})
	case core.RuntimeEventSteerApplied:
		delete(inFlight, event.RequestID)
		return complete(event.RequestID, core.RelayCommandOutcomeSteered{QueuedCommandID: event.QueuedCommandID})
	case core.RuntimeEventSteerReturned:
		delete(inFlight, event.RequestID)
		return complete(event.RequestID, core.RelayCommandOutcomeSteeringReturned{QueuedCommandID: event.QueuedCommandID})
	case core.RuntimeEventCloseApplied:
		if err := observe(core.RelayObservationNativeAgent{Event: core.NativeAgentEventDisconnected{}}); err != nil {
			return err
		}
		delete(inFlight, event.RequestID)
		if err := complete(event.RequestID, core.RelayCommandOutcomeClosed{}); err != nil {
			return err
		}
		return observe(core.RelayObservationClosed{})
	case core.RuntimeEventNotice:
		return observe(core.RelayObservationNotice{Message: event.Message, Words: event.Words})
	case core.RuntimeEventSessionFault:
		return observe(core.RelayObservationSessionFault{
			Reason:  core.OutcomeReasonRuntimeUnavailable,
			Message: event.Message,
		})
	case core.RuntimeEventWarning:
		return observe(core.RelayObservationWarning{Message: event.Message, Words: event.Words})
	case core.RuntimeEventHarnessRestarting:
		// Close admission before interrupting anything: interruption may
		// otherwise promote a replacement ahead of SessionRestarted.
		relay.ClearAcpReadiness()
		if err := observe(core.RelayObservationNativeAgent{Event: core.NativeAgentEventDisconnected{}}); err != nil {
			return err
		}
		if err := relay.retireHarnessProcessState(); err != nil {
			return err
		}
		if err := observe(core.RelayObservationWarning{Message: event.Message, Words: event.Words}); err != nil {
			return err
		}
		// Record the prompt before its controls: terminating a cancel
		// clears its target, which recovery needs to honor the user's stop.
		interrupted := takeInFlightCommands(inFlight)
		sort.SliceStable(interrupted, func(i, j int) bool {
			return core.RelayCommandKindOf(interrupted[i].command) == core.RelayCommandKindPrompt &&
				core.RelayCommandKindOf(interrupted[j].command) != core.RelayCommandKindPrompt
		})
		var stops []string
		for _, entry := range interrupted {
			if stop, ok := entry.command.(core.RelayCommandCancelTurnTarget); ok {
				// A stop the session has not accepted took no effect.
				if _, autonomous := stop.Target.(core.TurnInterruptTargetAutonomous); autonomous && entry.commandID == relay.acpStopID {
					stops = append(stops, entry.commandID)
					continue
				}
			}
			if _, err := relay.recordInterruption(core.DispatchEventInterrupt{
				CommandID: entry.commandID, Reason: core.OutcomeReasonWorkerRestarted, Message: event.Message, Words: event.Words,
			}); err != nil {
				return err
			}
		}
		if err := observe(core.RelayObservationSessionRestarted{}); err != nil {
			return err
		}
		// The turn ended with the process that ran it, so an accepted stop of
		// it took effect. Until here the stop held every queued prompt back.
		for _, commandID := range stops {
			if err := complete(commandID, core.RelayCommandOutcomeCancelled{}); err != nil {
				return err
			}
		}
	case core.RuntimeEventTerminalClosed:
		// Cap here rather than letting clampObservation fire: that keeps the
		// head of a string, and a terminal's tail is what says how the
		// command ended.
		output := event.Output
		truncated := core.TruncateStartWithMarker(&output, core.TerminalJournalOutputBytes) || event.Truncated
		if err := observe(core.RelayObservationTerminalOutput{
			TerminalID: event.TerminalID,
			Output:     output,
			Truncated:  truncated,
			ExitCode:   event.ExitCode,
			Signal:     event.Signal,
		}); err != nil {
			return err
		}
		return relay.AgentTerminalClosed(event.TerminalID)
	case core.RuntimeEventTerminalStartFailed:
		return relay.agentTerminalStartFailed(event.TerminalID)
	case core.RuntimeEventTerminalStarted:
		return relay.admitAgentTerminal(core.ActiveAgentTerminal{
			TerminalID:  event.TerminalID,
			Command:     event.Command,
			StartedAtMs: event.StartedAtMs,
		})
	case core.RuntimeEventUserShellOutput:
		return observe(core.RelayObservationUserShellOutput{
			CommandID:       event.RequestID,
			Command:         event.Command,
			Stdout:          event.Stdout,
			Stderr:          event.Stderr,
			StdoutTruncated: event.StdoutTruncated,
			StderrTruncated: event.StderrTruncated,
		})
	case core.RuntimeEventUserShellFinished:
		return complete(event.RequestID, core.RelayCommandOutcomeUserShell{Result: event.Result})
	case core.RuntimeEventStopped:
		if err := observe(core.RelayObservationNativeAgent{Event: core.NativeAgentEventDisconnected{}}); err != nil {
			return err
		}
		relay.ClearAcpReadiness()
		if err := relay.retireHarnessProcessState(); err != nil {
			return err
		}
		if err := observe(core.RelayObservationElicitationsCleared{}); err != nil {
			return err
		}
		if relay.OperationalState().Execution != core.RelayExecutionStateClosed {
			if err := observe(core.RelayWarningOf(l10n.Msg("ACP runtime stopped"))); err != nil {
				return err
			}
		}
		for _, entry := range takeInFlightCommands(inFlight) {
			if _, err := relay.recordWordedInterruption(entry.commandID, core.OutcomeReasonRuntimeStopped,
				l10n.Msg(acpRuntimeStoppedMidCommand)); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown runtime event %T", event)
	}
	return nil
}

// inFlightCommand is one entry of the in-flight map, taken in command ID
// order (Rust iterates its BTreeMap).
type inFlightCommand struct {
	commandID string
	command   core.RelayCommand
}

// flushPendingTextChunkOnWriter flushes the buffered reply text on the relay
// writer, before the coordinator spends time capturing a turn's work facts.
func flushPendingTextChunkOnWriter(relay *RelayCell) error {
	return RelayWriteValue(relay, func(guard *DurableRelay) error { return guard.flushPendingTextChunk() })
}

// takeInFlightCommands empties inFlight and returns its entries in command ID order
// (Rust: std::mem::take of the BTreeMap).
func takeInFlightCommands(inFlight map[string]core.RelayCommand) []inFlightCommand {
	entries := make([]inFlightCommand, 0, len(inFlight))
	for commandID, command := range inFlight {
		entries = append(entries, inFlightCommand{commandID: commandID, command: command})
	}
	clear(inFlight)
	sort.Slice(entries, func(i, j int) bool { return entries[i].commandID < entries[j].commandID })
	return entries
}

// acpRuntimeStoppedMidCommand is why the commands in flight were interrupted
// when the ACP runtime ended, whether or not it reported that it stopped.
const acpRuntimeStoppedMidCommand l10n.Text = "ACP runtime stopped before the command completed"

// interruptInFlight interrupts the commands in flight of an ACP runtime that
// ended without reporting it.
func interruptInFlight(relay *RelayCell, inFlight map[string]core.RelayCommand) error {
	return RelayWriteValue(relay, func(guard *DurableRelay) error {
		return interruptInFlightLocked(guard, inFlight, l10n.Msg(acpRuntimeStoppedMidCommand))
	})
}

func interruptInFlightLocked(relay *DurableRelay, inFlight map[string]core.RelayCommand, words l10n.Message) error {
	if _, err := relay.RecordObservation(core.RelayObservationSessionFault{
		Reason:  core.OutcomeReasonRuntimeUnavailable,
		Message: words.English(),
	}); err != nil {
		return err
	}
	for _, entry := range takeInFlightCommands(inFlight) {
		if _, err := relay.recordWordedInterruption(entry.commandID, core.OutcomeReasonRuntimeFailure, words); err != nil {
			return err
		}
	}
	return nil
}

// dispatchPendingAsync hands durable work to the ACP runtime through capacity
// reserved before the claim, so dispatch never waits. The command channel is
// shared with out-of-band senders (compaction, elicitation answers); they
// compete for the same permits instead of stealing capacity a claim already
// counted on. That matters because a coordinator parked on a send stops
// draining ACP's bounded event channel, which stops the runtime that would
// have drained these commands: a cycle nothing breaks.
//
// A reserved permit carries no durable state, so reserve -> durable claim ->
// permit send keeps the claim-before-dispatch contract: a crash between the
// claim and the send leaves the command in flight for restart interruption.
//
// Runtime events already queued come before a checkpoint cut. The relay
// ordinal observed on the writer before the queue is checked bounds the
// checkpoints eligible: if the queue is empty afterwards, every checkpoint
// accepted at or below that ordinal had no queued runtime event ahead of it,
// and the monotonic checkpointWatermark advances to it. A checkpoint
// submitted after the watermark waits until the queue empties or its own wake
// drains its preceding prefix, while an earlier one keeps its eligibility
// across later dispatch attempts even under a continuous event flood. Rust's
// `dispatch_pending_async`.
func dispatchPendingAsync(checkpointWatermark *uint64, events *async.MpscReceiver[core.RuntimeEvent], relay *RelayCell, commands *commandChannel, inFlight map[string]core.RelayCommand, sessionConfigured bool, userShells *UserShellRegistry) error {
	// Full means dispatch what fits now and reserve again on the next
	// runtime event or wake. Closed means the ACP runtime is gone, so claim
	// nothing: leaving the commands pending lets the next run dispatch them
	// instead of interrupting work that never started, and the closing
	// events channel is what ends this coordinator.
	var permits []commandPermit
	for {
		permit, ok := commands.TryReserve()
		if !ok {
			break
		}
		permits = append(permits, permit)
	}
	// Every permit not used for a send goes back, on every exit path (Rust
	// drops them).
	defer func() {
		for _, permit := range permits {
			permit.Drop()
		}
	}()
	observedOrdinal, err := dispatchUserShells(relay, userShells)
	if err != nil {
		return err
	}
	if events.Len() == 0 {
		*checkpointWatermark = max(*checkpointWatermark, observedOrdinal)
	}
	var maxCheckpointOrdinal *uint64
	if *checkpointWatermark > 0 {
		limit := *checkpointWatermark
		maxCheckpointOrdinal = &limit
	}
	claim, err := claimPendingForDispatch(relay, sessionConfigured, len(permits), maxCheckpointOrdinal)
	if err != nil {
		return err
	}
	pending, root := claim.pending, claim.root
	used := len(pending)
	if claim.mailboxSteer != nil {
		used++
	}
	// Hand back capacity the claim did not need before doing anything else.
	for _, permit := range permits[used:] {
		permit.Drop()
	}
	permits = permits[:used]
	for _, claimed := range pending {
		command := claimed.command
		switch request := command.(type) {
		case CommandRequestPrompt:
			if dispatchPromptHasReferences(request.Prompt) {
				command = CommandRequestPromptAttachments{
					RequestID: request.RequestID,
					Prompt:    request.Prompt,
					Root:      root,
				}
			}
		case CommandRequestSteer:
			attachmentRoot := root
			request.SteeringPrompt.AttachmentRoot = &attachmentRoot
			command = request
		default:
		}
		if len(permits) == 0 {
			panic("every claimed command holds a reserved ACP command permit")
		}
		permits[0].Send(command)
		permits = permits[1:]
		inFlight[claimed.relayCommand.CommandID] = claimed.relayCommand.Command
	}
	if steer := claim.mailboxSteer; steer != nil {
		permits[0].Send(CommandRequestSteerMailbox{LeaseID: steer.LeaseID, ActivePromptID: steer.ActivePromptID, Prompt: steer.Prompt})
		permits = permits[1:]
	}
	return nil
}

// dispatchClaim is what one claim of the relay hands the coordinator: the
// ACP commands to send, in the order they were accepted, and the relay root
// attachments resolve under.
type dispatchClaim struct {
	mailboxSteer *ClaimedMailboxSteer
	pending      []claimedACPCommand
	root         string
}

// claimedACPCommand is a claimed relay command and the ACP command it becomes.
type claimedACPCommand struct {
	relayCommand core.ClaimedRelayCommand
	command      CommandRequest
}

// claimPendingForDispatch claims the commands dispatchPending hands on in one
// writer operation. Under that same operation it records the readiness of a
// checkpoint barrier the claim admitted (a barrier never leaves the relay: it
// is ready as soon as it is admitted) and rejects a relay-local command the
// claim should not have returned, so nothing can find the barrier admitted
// but not ready, or a claimed command with no outcome.
func claimPendingForDispatch(relay *RelayCell, sessionConfigured bool, maximum int, maxCheckpointOrdinal *uint64) (dispatchClaim, error) {
	return RelayWriteResult(relay, func(guard *DurableRelay) (dispatchClaim, error) {
		if sessionConfigured && guard.deferReadyForRawLaunch() {
			// Suspend and Close need a checkpoint cut even while the launch
			// write holds back ACP dispatch. Respect the same drained prefix.
			if maxCheckpointOrdinal == nil || guard.snapshot.EffectfulCommandInProgress() || guard.snapshot.TurnInProgress() {
				return dispatchClaim{}, nil
			}
			return dispatchClaim{}, guard.dispatchRelayLocalLifecycle(*maxCheckpointOrdinal)
		}
		claimed, err := guard.ClaimPendingCommandsWithCheckpointLimit(sessionConfigured, maximum, maxCheckpointOrdinal)
		if err != nil {
			return dispatchClaim{}, err
		}
		sort.SliceStable(claimed, func(i, j int) bool { return claimed[i].AcceptedOrdinal < claimed[j].AcceptedOrdinal })
		var pending []claimedACPCommand
		for index := range claimed {
			item := claimed[index]
			if _, checkpoint := item.Command.(core.RelayCommandBeginCheckpoint); checkpoint {
				if _, err := guard.RecordCheckpointReady(item.CommandID); err != nil {
					return dispatchClaim{}, err
				}
			} else if command := acpCommand(&item); command != nil {
				pending = append(pending, claimedACPCommand{relayCommand: item, command: command})
			} else if _, err := guard.RecordCommandRejected(item.CommandID, core.OutcomeReasonAdmissionRejected,
				"relay-local command was unexpectedly claimed for ACP dispatch"); err != nil {
				return dispatchClaim{}, err
			}
		}
		claim := dispatchClaim{pending: pending, root: guard.Root()}
		if len(pending) < maximum {
			claim.mailboxSteer, err = guard.ClaimPendingMailboxSteer(sessionConfigured)
			if err != nil {
				return dispatchClaim{}, err
			}
		}
		return claim, nil
	})
}

// dispatchPromptHasReferences is core.HasReferences for a stable-schema
// prompt. The attachment module reads prompts as the unstable ACP schema;
// the two schemas share the wire form, so the prompt crosses by its JSON.
func dispatchPromptHasReferences(prompt []acpschema.ContentBlock) bool {
	encoded, err := json.Marshal(prompt)
	if err != nil {
		return false
	}
	var unstable []acpunstable.ContentBlock
	if json.Unmarshal(encoded, &unstable) != nil {
		return false
	}
	return core.HasReferences(unstable)
}

// dispatchUserShells claims the user shell commands the registry has room for
// and runs or cancels them. It returns the relay ordinal observed on the
// writer at the end, before the caller looks at the runtime event queue.
func dispatchUserShells(relay *RelayCell, userShells *UserShellRegistry) (uint64, error) {
	slots := userShells.AvailableSlots()
	type userShellClaim struct {
		claimed         []core.ClaimedRelayCommand
		observedOrdinal uint64
	}
	claim, err := RelayWriteResult(relay, func(guard *DurableRelay) (userShellClaim, error) {
		claimed, err := guard.ClaimPendingUserShellCommandsUpTo(slots)
		if err != nil {
			return userShellClaim{}, err
		}
		return userShellClaim{claimed, guard.LatestOrdinal()}, nil
	})
	if err != nil {
		return 0, err
	}
	observedOrdinal := claim.observedOrdinal
	for _, claimed := range claim.claimed {
		switch command := claimed.Command.(type) {
		case core.RelayCommandRunUserShell:
			userShells.Start(claimed.CommandID, command.Command)
		case core.RelayCommandCancelUserShell:
			cancellation := userShells.Cancel(command.ShellCommandID)
			commandID := claimed.CommandID
			observedOrdinal, err = RelayWriteResult(relay, func(guard *DurableRelay) (uint64, error) {
				if interrupt := guard.snapshot.UnstartedShellInterruption(command.ShellCommandID, cancellation == UserShellCancelOutcomeNotRunning); interrupt != nil {
					if _, err := guard.recordInterruption(*interrupt); err != nil {
						return 0, err
					}
				}
				if _, err := guard.RecordCommandCompleted(commandID, core.RelayCommandOutcomeUserShellCancelled{}); err != nil {
					return 0, err
				}
				return guard.LatestOrdinal(), nil
			})
			if err != nil {
				return 0, err
			}
		case core.RelayCommandAdvanceRecoveryFloor,
			core.RelayCommandApplyQueuedFor,
			core.RelayCommandBeginCheckpoint,
			core.RelayCommandCancel,
			core.RelayCommandCancelTurn,
			core.RelayCommandCancelTurnFor,
			core.RelayCommandCancelTurnTarget,
			core.RelayCommandClearContext,
			core.RelayCommandClearNotifications,
			core.RelayCommandClearQueuedPrompts,
			core.RelayCommandClose,
			core.RelayCommandCompleteCheckpoint,
			core.RelayCommandContinueAuthorizedWork,
			core.RelayCommandDeliverMailboxEvent,
			core.RelayCommandDismissQuestion,
			core.RelayCommandGoalControl,
			core.RelayCommandHandbackReminder,
			core.RelayCommandHoldFollowUp,
			core.RelayCommandInstallPromptContext,
			core.RelayCommandMailboxWake,
			core.RelayCommandNotificationsRead,
			core.RelayCommandParkQuestion,
			core.RelayCommandPrompt,
			core.RelayCommandRecordLocalFinish,
			core.RelayCommandRecordLocalHandback,
			core.RelayCommandRecordNotice,
			core.RelayCommandReleaseCheckpoint,
			core.RelayCommandRemoveQueuedPrompt,
			core.RelayCommandResolveSteering,
			core.RelayCommandRestoreExecutionMode,
			core.RelayCommandResumeAfterQuota,
			core.RelayCommandSeedAssessmentContext,
			core.RelayCommandSetConfig,
			core.RelayCommandSetQuotaRecovery,
			core.RelayCommandSetReviewOpen,
			core.RelayCommandSetSessionMode,
			core.RelayCommandSetSubagentWait,
			core.RelayCommandSteer:
			panic("only user shell commands are claimed here")
		}
	}
	return observedOrdinal, nil
}

// acpCommand is the ACP command a claimed relay command becomes; nil for a
// relay-local command.
func acpCommand(claimed *core.ClaimedRelayCommand) CommandRequest {
	requestID := claimed.CommandID
	switch command := claimed.Command.(type) {
	case core.RelayCommandClearContext:
		return CommandRequestClearContext{RequestID: requestID}
	case core.RelayCommandPrompt, core.RelayCommandHandbackReminder, core.RelayCommandParkQuestion, core.RelayCommandHoldFollowUp,
		core.RelayCommandMailboxWake, core.RelayCommandContinueAuthorizedWork, core.RelayCommandResumeAfterQuota:
		blocks, ok := core.RelayCommandPromptBlocksForCommand(command, claimed.CommandID)
		if !ok {
			panic("prompt command")
		}
		prompt := slices.Clone(blocks)
		if claimed.HiddenPromptContext != nil {
			prompt = slices.Insert(prompt, 0, core.HiddenPromptContextBlock(*claimed.HiddenPromptContext))
		}
		if len(claimed.QuotaInterruptedInput) > 0 {
			retained := []acpschema.ContentBlock{relayTextBlock(core.QuotaReplayNote)}
			retained = append(retained, claimed.QuotaInterruptedInput...)
			prompt = append(retained, prompt...)
		}
		return CommandRequestPrompt{RequestID: requestID, Prompt: prompt}
	case core.RelayCommandSetConfig:
		return CommandRequestSetConfig{RequestID: requestID, Key: command.Key, Value: command.Value}
	case core.RelayCommandGoalControl:
		return CommandRequestGoalControl{RequestID: requestID, Action: command.Action}
	case core.RelayCommandSetSessionMode:
		return CommandRequestSetSessionMode{RequestID: requestID, ModeID: command.ModeID}
	case core.RelayCommandRestoreExecutionMode:
		return CommandRequestRestoreExecutionMode{RequestID: requestID}
	case core.RelayCommandSteer:
		if claimed.SteeringPrompt == nil {
			return nil
		}
		return CommandRequestSteer{
			RequestID:      requestID,
			ActivePromptID: command.ActivePromptID,
			SteeringPrompt: *claimed.SteeringPrompt,
		}
	case core.RelayCommandCancelTurnFor:
		return CommandRequestCancelTurnFor{RequestID: requestID, ActivePromptID: command.ActivePromptID}
	case core.RelayCommandCancelTurnTarget:
		switch target := command.Target.(type) {
		case core.TurnInterruptTargetActivePrompt:
			return CommandRequestCancelTurnFor{RequestID: requestID, ActivePromptID: target.CommandID}
		case core.TurnInterruptTargetQueuedRestart:
			return CommandRequestCancelTurnFor{RequestID: requestID, ActivePromptID: target.CommandID}
		case core.TurnInterruptTargetCapacityRetry:
			return CommandRequestCancelTurnFor{RequestID: requestID, ActivePromptID: target.CommandID}
		case core.TurnInterruptTargetAutonomous, core.TurnInterruptTargetGoalResume:
			return CommandRequestCancelUnpromptedTurn{RequestID: requestID, Target: target}
		case core.TurnInterruptTargetQuotaRecovery:
			return nil
		}
		return nil
	case core.RelayCommandApplyQueuedFor:
		return CommandRequestCancelTurnFor{RequestID: requestID, ActivePromptID: command.ActivePromptID}
	case core.RelayCommandCancelTurn:
		return CommandRequestCancel{RequestID: requestID}
	case core.RelayCommandClose:
		return CommandRequestClose{RequestID: requestID}
	// BeginCheckpoint, the user shell commands, queue edits, checkpoint and
	// recovery controls, prompt context, notices, sub-agent waits,
	// assessment context, question and notification controls, quota
	// recovery, steering resolution and mailbox delivery stay in the relay.
	case core.RelayCommandAdvanceRecoveryFloor,
		core.RelayCommandBeginCheckpoint,
		core.RelayCommandCancel,
		core.RelayCommandCancelUserShell,
		core.RelayCommandClearNotifications,
		core.RelayCommandClearQueuedPrompts,
		core.RelayCommandCompleteCheckpoint,
		core.RelayCommandDeliverMailboxEvent,
		core.RelayCommandDismissQuestion,
		core.RelayCommandInstallPromptContext,
		core.RelayCommandNotificationsRead,
		core.RelayCommandRecordLocalFinish,
		core.RelayCommandRecordLocalHandback,
		core.RelayCommandRecordNotice,
		core.RelayCommandReleaseCheckpoint,
		core.RelayCommandRemoveQueuedPrompt,
		core.RelayCommandResolveSteering,
		core.RelayCommandRunUserShell,
		core.RelayCommandSeedAssessmentContext,
		core.RelayCommandSetQuotaRecovery,
		core.RelayCommandSetReviewOpen,
		core.RelayCommandSetSubagentWait:
		return nil
	}
	panic(fmt.Sprintf("unclassified relay command %T", claimed.Command))
}

// parkedMoveDiscardNativeSessionID is the native identity a parked Move
// launch discards, if any.
func parkedMoveDiscardNativeSessionID(config *core.WorkerLaunchConfig) *string {
	if config.ParkedMove == nil {
		return nil
	}
	return config.ParkedMove.DiscardNativeSessionID
}

// The worker can have opened a conversation while the daemon was
// detached. Discard the journal's identity only until this handoff applies.
func (r *DurableRelay) discardNativeForResume(directory *core.ResumeDirectoryLaunch) bool {
	return r.resumeDirectoryPending(directory) && directory.DiscardNative
}

type bootSessionConfig struct {
	core.AcceptedSessionConfig
	restorePlan core.PlanRequirement
}

func acceptedConfigForBoot(config *core.WorkerLaunchConfig, relay *DurableRelay, resumeSession *string) bootSessionConfig {
	boot := bootSessionConfig{restorePlan: relay.savedPlan(config.Harness)}
	if resumeSession == nil && (parkedMoveDiscardNativeSessionID(config) != nil || relay.discardNativeForResume(config.ResumeDirectory)) {
		return boot
	}
	state := relay.OperationalState()
	boot.AcceptedSessionConfig = core.AcceptedSessionConfigFromConfiguration(state.Config, state.ConfigOptions)
	return boot
}

func (r *DurableRelay) savedPlan(harness core.HarnessKind) core.PlanRequirement {
	state := &r.snapshot
	if plan := core.PlanRequirement(state.Config[core.PlanRecoveryID]); plan.DecisionPending() || plan == core.RestorePlan {
		return plan
	}
	key := harness.PlanSelectorKey()
	if selection, ok := state.ConfigInUse(key); ok && harness.IsPlanSelection(key, selection) {
		return core.RestorePlan
	}
	return ""
}

// Prefer the latest identity in the journal over a stale launch identity.
func selectResumeSession(config *core.WorkerLaunchConfig, relay *DurableRelay) *string {
	if relay.discardNativeForResume(config.ResumeDirectory) {
		return nil
	}
	recorded := relay.OperationalState().NativeSessionID
	if discarded := parkedMoveDiscardNativeSessionID(config); recorded != nil && discarded != nil && *recorded == *discarded {
		return nil
	}
	if recorded != nil {
		return recorded
	}
	if config.NativeSessionID != nil {
		launched := *config.NativeSessionID
		return &launched
	}
	return nil
}

// recordImportedNativeIdentity records that a native identity which arrived
// with the launch configuration was created somewhere other than this
// journal, which therefore cannot show what the thread contains. It is
// recorded durably before the thread is used again, so a later resume
// failure can never be answered by replacing it. The one exception is a
// relay restored from a checkpoint with no visible prompt on the thread
// (I2-7). That hint allows the typed missing-session fallback after a reload
// attempt.
func recordImportedNativeIdentity(config *core.WorkerLaunchConfig, relay *DurableRelay) error {
	if config.NativeSessionID != nil &&
		relay.OperationalState().NativeSessionID == nil &&
		!relay.RestoredNativeSessionUnused() {
		return relay.MarkNativeSessionUsed()
	}
	return nil
}

// CheckpointChange is how a request changes the checkpoint barriers a
// connection owns.
//
//sumtype:decl
type CheckpointChange interface{ isCheckpointChange() }

// CheckpointChangeBegin is a barrier this connection now owns.
type CheckpointChangeBegin struct{ Value string }

// CheckpointChangeEnded is a barrier that no longer belongs to this
// connection, whether it ended through a full completion or an early
// dispatch release.
type CheckpointChangeEnded struct{ Value string }

func (CheckpointChangeBegin) isCheckpointChange() {}
func (CheckpointChangeEnded) isCheckpointChange() {}

// checkpointChange is the change request makes, or nil.
func checkpointChange(request core.RelayRequest) CheckpointChange {
	switch request := request.(type) {
	case core.RelayRequestReserveIdle:
		return CheckpointChangeBegin{Value: request.CommandID}
	case core.RelayRequestReserveSuspendIdle:
		return CheckpointChangeBegin{Value: request.CommandID}
	case core.RelayRequestSubmit:
		switch command := request.Command.(type) {
		case core.RelayCommandBeginCheckpoint:
			return CheckpointChangeBegin{Value: request.CommandID}
		case core.RelayCommandCompleteCheckpoint:
			return CheckpointChangeEnded{Value: command.BarrierCommandID}
		case core.RelayCommandReleaseCheckpoint:
			return CheckpointChangeEnded{Value: command.BarrierCommandID}
		default:
		}
	default:
	}
	return nil
}

// reportFatal logs a durable failure and hands it to the daemon, which
// stops.
func reportFatal(fatal chan<- error, err error, sessionID, reason string) {
	slog.Error("relay daemon reported a fatal failure", "session_id", sessionID, "reason", reason, "error", err.Error())
	select {
	case fatal <- err:
	default:
		// The channel holds one failure: a stop is already pending, and the
		// line above recorded this failure.
		slog.Debug("a fatal relay failure is already pending; the worker stops for it", "session_id", sessionID, "reason", reason)
	}
}

// releaseCheckpointBarriers cancels the checkpoint barriers a disconnected
// connection still owned.
func releaseCheckpointBarriers(relay *RelayCell, dispatchWake *dispatchWakeChannel, checkpointBarriers map[string]struct{}) error {
	if len(checkpointBarriers) == 0 {
		return nil
	}
	barriers := make([]string, 0, len(checkpointBarriers))
	for commandID := range checkpointBarriers {
		barriers = append(barriers, commandID)
	}
	sort.Strings(barriers)
	released := false
	if err := func() error {
		return RelayWriteValue(relay, func(guard *DurableRelay) error {

			for _, commandID := range barriers {
				_, ok, err := guard.CancelCheckpointBarrierOnDisconnect(commandID)
				if err != nil {
					return fmt.Errorf("release disconnected checkpoint barrier %s: %w", commandID, err)
				}
				released = released || ok
			}
			return nil
		})
	}(); err != nil {
		return err
	}
	if released {
		if err := wakeDispatch(relay, dispatchWake); err != nil {
			return fmt.Errorf("wake relay after releasing checkpoint barrier: %w", err)
		}
	}
	return nil
}

// wakeDispatch tells the coordinator durable work may be available, or
// dispatches a checkpoint-only relay's work itself.
func wakeDispatch(relay *RelayCell, dispatchWake *dispatchWakeChannel) error {
	checkpointOnly, err := func() (bool, error) {
		return RelayWriteResult(relay, func(guard *DurableRelay) (bool, error) {
			if guard.isQuiesced() {
				return true, nil
			}
			if guard.OperationalState().CheckpointOnly {
				return true, guard.DispatchCheckpointOnly()
			}
			return false, nil
		})
	}()
	if checkpointOnly {
		return err
	}
	if err := dispatchWake.trySend(); err == nil {
		return nil
	}
	closed := RelayReadValue(relay, func(guard *DurableRelay) bool {
		return guard.OperationalState().Execution == core.RelayExecutionStateClosed
	})
	if closed {
		return nil
	}
	return errors.New("relay coordinator stopped")
}
