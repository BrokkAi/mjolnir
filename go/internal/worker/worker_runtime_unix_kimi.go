// Port of mj-worker/src/worker_runtime/unix/kimi.rs.
//
// Kimi's background tasks, native agents, turn usage and turn failures are
// read from its wire journal, which trails the ACP prompt response.

package worker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const kimiTaskPollInterval = 500 * time.Millisecond

const kimiTaskMaxRetryDelay = 8 * time.Second

// kimiTurnEndPollInterval and kimiTurnEndPolls bound the wait for the wire
// record that closes a finished turn.
const kimiTurnEndPollInterval = 100 * time.Millisecond

const kimiTurnEndPolls uint32 = 5

// KimiTaskMonitor follows the wire journal of the Kimi session the harness
// opened.
type KimiTaskMonitor struct {
	home                kimiHome
	nativeSessionID     *string
	leftOpen            *kimiOpenWork
	follower            *KimiWireFollower
	consecutiveFailures uint32
	retryAt             time.Time
	lastWarning         *string
	// startupScan is the native turn changes, fresh task terminations, and
	// the latest actual task level observed before the relay recorded
	// SessionOpened. Feeding turns earlier lets sessionSetup refuse the start
	// and lose the turn, so the journal changes wait for the first event
	// after the session opens. Nil is Rust's None.
	startupScan *startupScan
	// promptTracking is the native turn the active prompt owns and the final
	// usage/diagnostic observed for it, retained after a successor replaces
	// it.
	promptTracking *promptNativeTurn
}

// startupScan is one follower scan held back until the relay records
// SessionOpened.
type startupScan struct {
	turns []KimiNativeTurn
	// terminations are `task.terminated` ids, including tasks that started
	// and ended between scans and therefore appear in no task-level
	// snapshot.
	terminations []string
	// snapshot is the latest actual native task level. Published immediately
	// while it waits, and re-applied with the held turns so the relay's
	// level-diff reconciliation sees the notification turns that answer
	// terminations.
	snapshot *KimiTaskSnapshot
}

// applyKimiScan publishes one Kimi scan in the order the relay reconciles
// it.
//
// The native turns come first so a notification turn records which settled
// task it answers; then the follower's fresh terminations; then the actual
// native agent and task levels, whose diff merges both. It runs on the relay
// writer, so the whole scan is one serialized decision.
func applyKimiScan(state *DurableRelay, turns []KimiNativeTurn, terminations []string, snapshot KimiTaskSnapshot) error {
	if err := state.KimiNativeTurnsChanged(turns); err != nil {
		return err
	}
	if err := state.KimiNativeTasksTerminated(terminations); err != nil {
		return err
	}
	agents := make(map[string]KimiNativeAgentEntry, len(snapshot.NativeAgents))
	for id, agent := range snapshot.NativeAgents {
		agents[id] = KimiNativeAgentEntry{Task: agent.Task, State: agent.State}
	}
	if err := state.KimiNativeAgentsChanged(agents); err != nil {
		return err
	}
	return state.KimiBackgroundTasksChanged(snapshot.Tasks, snapshot.Turn)
}

// promptNativeTurn is the prompt-owned native turn while a prompt runs or
// its boundary is decided.
type promptNativeTurn struct {
	commandID   string
	startedAtMs int64
	turn        *KimiNativeTurn
	usage       *core.TokenUsage
	diagnostic  *core.TurnDiagnostic
}

func newKimiTaskMonitor(home kimiHome) *KimiTaskMonitor {
	return &KimiTaskMonitor{home: home, retryAt: time.Now()}
}

// ensurePromptTracking starts (or keeps) tracking the native turn the
// active prompt owns.
func (m *KimiTaskMonitor) ensurePromptTracking(commandID string, startedAtMs int64) {
	same := m.promptTracking != nil && m.promptTracking.commandID == commandID && m.promptTracking.startedAtMs == startedAtMs
	if !same {
		m.promptTracking = &promptNativeTurn{commandID: commandID, startedAtMs: startedAtMs}
	}
}

// capturePromptTurnData stores the relay-owned prompt identity and its
// final usage/diagnostic.
//
// identity is the relay's attribution decision, queried under the same lock
// that applied this scan; no timestamp heuristic participates. A
// reclassification (nil, or a different owned turn) clears the data so a
// deferred or notification turn can never donate its quota failure.
func (m *KimiTaskMonitor) capturePromptTurnData(owned *KimiNativeTurn) {
	follower := m.follower
	tracking := m.promptTracking
	if follower == nil || tracking == nil {
		return
	}
	if owned == nil {
		tracking.turn = nil
		tracking.usage = nil
		tracking.diagnostic = nil
		return
	}
	identity := owned.clone()
	if tracking.turn == nil || !tracking.turn.IsSameTurn(&identity) {
		cloned := identity.clone()
		tracking.turn = &cloned
		tracking.usage = nil
		tracking.diagnostic = nil
	}
	// A still-current turn has the freshest state; a turn a successor
	// replaced in this scan only survives in the follower's retained final
	// view, which carries the diagnostic the stale open view lacks.
	if turn := follower.TurnFor(&identity); turn != nil {
		tracking.turn = turn
	}
	if usage := follower.TurnUsageFor(&identity); usage != nil {
		tracking.usage = usage
	}
	if tracking.turn != nil && tracking.turn.Diagnostic != nil {
		diagnostic := *tracking.turn.Diagnostic
		tracking.diagnostic = &diagnostic
	}
}

func (m *KimiTaskMonitor) promptTurn() *KimiNativeTurn {
	if m.promptTracking == nil || m.promptTracking.turn == nil {
		return nil
	}
	turn := m.promptTracking.turn.clone()
	return &turn
}

func (m *KimiTaskMonitor) promptDiagnostic() *core.TurnDiagnostic {
	if m.promptTracking == nil || m.promptTracking.diagnostic == nil {
		return nil
	}
	diagnostic := *m.promptTracking.diagnostic
	return &diagnostic
}

// takePromptTurnData takes the prompt's final native data, but only for the
// prompt that just reached its boundary.
func (m *KimiTaskMonitor) takePromptTurnData(commandID string) *promptNativeTurn {
	if m.promptTracking != nil && m.promptTracking.commandID == commandID {
		tracking := m.promptTracking
		m.promptTracking = nil
		return tracking
	}
	return nil
}

// flushStartupScan publishes native turns held back until the relay had
// recorded the opened session. Called before the event that records
// readiness and releases queued prompts, so a startup notification turn is
// open first.
func (m *KimiTaskMonitor) flushStartupScan(relay *RelayCell) error {
	held := m.startupScan
	if held == nil {
		return nil
	}
	m.startupScan = nil
	if len(held.turns) == 0 && len(held.terminations) == 0 {
		return nil
	}
	return RelayWriteValue(relay, func(guard *DurableRelay) error {
		if held.snapshot != nil {
			return applyKimiScan(guard, held.turns, held.terminations, *held.snapshot)
		}
		// Every successful scan records its snapshot; keep the journal
		// changes even if an impossible older state has none.
		if err := guard.KimiNativeTurnsChanged(held.turns); err != nil {
			return err
		}
		return guard.KimiNativeTasksTerminated(held.terminations)
	})
}

func (m *KimiTaskMonitor) detach() {
	m.nativeSessionID = nil
	m.follower = nil
	m.consecutiveFailures = 0
	m.retryAt = time.Now()
	m.lastWarning = nil
	m.startupScan = nil
	m.promptTracking = nil
}

// attach follows the journal of the native session Kimi has open, in which an
// earlier process left leftOpen unfinished.
func (m *KimiTaskMonitor) attach(ctx context.Context, nativeSessionID string, leftOpen *kimiOpenWork, relay *RelayCell) error {
	m.nativeSessionID = &nativeSessionID
	m.leftOpen = leftOpen
	m.follower = nil
	m.consecutiveFailures = 0
	m.retryAt = time.Now()
	m.startupScan = &startupScan{}
	m.promptTracking = nil
	return m.refresh(ctx, relay, true)
}

// refresh rescans the wire journal when it is due, or at once when force,
// and publishes its tasks and native agents to the relay.
func (m *KimiTaskMonitor) refresh(ctx context.Context, relay *RelayCell, force bool) error {
	if m.nativeSessionID == nil || (!force && time.Now().Before(m.retryAt)) {
		return nil
	}
	if m.home.err != nil {
		return m.recordFailure(relay, fmt.Errorf("cannot locate Kimi home: %s", m.home.err))
	}
	home := m.home.path
	nativeSessionID, leftOpen := *m.nativeSessionID, m.leftOpen
	follower := m.follower
	m.follower = nil
	type scan struct {
		follower *KimiWireFollower
		snapshot KimiTaskSnapshot
		err      error
	}
	scanned, stopped := fileReadOffRuntime(ctx, "Kimi task scan", func() (scan, error) {
		sessionDir, err := ResolveSessionDir(home, nativeSessionID)
		if err != nil {
			// Resolving or reading the journal can fail transiently. Return
			// the follower so its cursor survives the failure; the next
			// successful scan still sees the records written while access
			// was broken.
			return scan{follower: follower, err: err}, nil
		}
		wirePath := kimiMainWirePath(sessionDir)
		if follower == nil || follower.WirePath() != wirePath {
			opened, err := KimiWireFollowerOpen(wirePath, leftOpen)
			if err != nil {
				return scan{follower: follower, err: err}, nil
			}
			follower = opened
		}
		refreshed, err := follower.Refresh()
		if err != nil {
			return scan{follower: follower, err: err}, nil
		}
		var snapshot KimiTaskSnapshot
		switch refreshed := refreshed.(type) {
		case KimiWireRefreshUpdated:
			snapshot = refreshed.Value
		default:
			if snapshot, err = follower.Rescan(); err != nil {
				return scan{follower: follower, err: err}, nil
			}
		}
		return scan{follower: follower, snapshot: snapshot}, nil
	})
	switch {
	case ctx.Err() != nil:
		// The coordinator is ending: an abandoned scan did not fail.
		return ctx.Err()
	case stopped != nil:
		// The scan panicked and its owned follower is gone.
		m.follower = nil
		return m.recordFailure(relay, fmt.Errorf("Kimi background task scan stopped: %s", stopped))
	case scanned.err != nil:
		// A transient resolve/read failure keeps the last good cursor, so a
		// turn that ends, or opens and ends, while access is broken is still
		// reported by the next successful scan. Rotation still takes the
		// follower's own rescan path, and a malformed record still fails
		// closed.
		m.follower = scanned.follower
		return m.recordFailure(relay, scanned.err)
	case scanned.follower == nil:
		m.follower = nil
		return errors.New("Kimi scan finished without a follower to keep")
	}
	// One scan can replace a turn and open the next one (Kimi journals
	// `turn.ended` and the deferred prompt's `turn.prompt` together). The
	// batch is what proves the new turn opened even when it has already
	// ended by the time this scan runs.
	nativeTurns := scanned.follower.TakeTurnBatch()
	taskTerminations := scanned.follower.TakeTaskTerminations()
	m.follower = scanned.follower
	m.consecutiveFailures = 0
	m.retryAt = time.Now().Add(kimiTaskPollInterval)
	m.lastWarning = nil
	// Published under one relay lock, turn changes before the task level: a
	// driverless opener and the task termination that caused it can be in
	// one snapshot, and no reader may observe "background tasks empty, no
	// turn" between them.
	turns, terminations := nativeTurns, taskTerminations
	if held := m.startupScan; held != nil {
		// The relay has not recorded SessionOpened yet, so its sessionSetup
		// gate would refuse a harness turn and the scan's opener would be
		// lost. Hold the journal changes with the actual level; publishing
		// the level now keeps background work visible while it waits, and the
		// flush re-applies the same level after the turns so the relay
		// reconciles answered terminations.
		held.turns = append(held.turns, nativeTurns...)
		held.terminations = append(held.terminations, taskTerminations...)
		snapshot := scanned.snapshot.clone()
		held.snapshot = &snapshot
		turns, terminations = nil, nil
	}
	type scanOutcome struct {
		activePrompt   *core.ActiveRelayPrompt
		promptIdentity *KimiNativeTurn
	}
	outcome, err := RelayWriteResult(relay, func(guard *DurableRelay) (scanOutcome, error) {
		if err := applyKimiScan(guard, turns, terminations, scanned.snapshot); err != nil {
			return scanOutcome{}, err
		}
		return scanOutcome{guard.OperationalState().ActivePrompt, guard.KimiPromptNativeTurn()}, nil
	})
	if err != nil {
		return err
	}
	if outcome.activePrompt != nil {
		m.ensurePromptTracking(outcome.activePrompt.CommandID, outcome.activePrompt.StartedAtMs)
		m.capturePromptTurnData(outcome.promptIdentity)
	}
	return nil
}

// recordFailure backs off and reports, once per distinct message, that
// background task tracking is unavailable.
//
// The caller decides whether the follower survives the failure: a transient
// journal error keeps it, a scan that panicked cannot.
func (m *KimiTaskMonitor) recordFailure(relay *RelayCell, err error) error {
	if m.consecutiveFailures < math.MaxUint32 {
		m.consecutiveFailures++
	}
	exponent := min(max(m.consecutiveFailures, 1)-1, 4)
	delay := min(kimiTaskPollInterval*time.Duration(uint32(1)<<exponent), kimiTaskMaxRetryDelay)
	m.retryAt = time.Now().Add(delay)
	words := l10n.Msg("Kimi background task tracking is unavailable; worker replacement is blocked: %s", err.Error())
	message := words.English()
	warn := m.lastWarning == nil || *m.lastWarning != message
	if err := RelayWriteValue(relay, func(guard *DurableRelay) error {
		if err := guard.KimiBackgroundTasksUnavailable(); err != nil {
			return err
		}
		if warn {
			if _, err := guard.RecordObservation(core.RelayWarningOf(words)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	m.lastWarning = &message
	return nil
}

// awaitTurnEnd waits, briefly, for the journal record that closes the turn
// of a prompt started at started.
//
// The wait is for the turn's usage and failure only. Whether its background
// work is known does not depend on it: kimiTurnToRead decides that.
//
// Kimi flushes its records asynchronously, so they can trail the ACP prompt
// response. Normally the wait lasts only while Kimi is journalling the turn,
// so a build that journals no turns costs nothing. A prompt that ended with
// no session updates also waits for a turn not journalled yet: an early
// failure, such as a refused login, is exactly when the whole turn can still
// be in flight (#1132).
//
// The tracked prompt turn is the relay's own attribution for this prompt,
// refreshed under the relay lock on every scan. It is deliberately not
// recovered from journal timestamps: a notification or deferred turn must
// never be mistaken for this prompt's own turn. Once the relay reclassifies
// it away from the prompt its boundary is no longer ours to wait for, and
// no successor time window is invented.
func awaitTurnEnd(ctx context.Context, monitor *KimiTaskMonitor, relay *RelayCell, evenIfUnjournalled bool) error {
	trackedSeen := monitor.promptTurn() != nil
	for range kimiTurnEndPolls {
		turn := monitor.promptTurn()
		if turn != nil && turn.Ended {
			break
		}
		if turn == nil && (trackedSeen || !evenIfUnjournalled) {
			break
		}
		timer := time.NewTimer(kimiTurnEndPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if err := monitor.refresh(ctx, relay, true); err != nil {
			return err
		}
		trackedSeen = trackedSeen || monitor.promptTurn() != nil
	}
	// Ingest records that are already visible at the boundary (a held
	// successor opener, a replacement batch, a failure). This reads only; it
	// never waits for a successor turn to be written.
	return monitor.refresh(ctx, relay, true)
}

// prepareKimiRuntimeEvent brings a runtime event up to date with Kimi's
// journal before it is recorded: the session to follow, the turn's native
// usage and its failure. monitor is nil when the harness is not Kimi; event
// may be replaced.
func prepareKimiRuntimeEvent(ctx context.Context, monitor *KimiTaskMonitor, relay *RelayCell, event *core.RuntimeEvent) error {
	if monitor == nil {
		return nil
	}
	activePrompt := func() *core.ActiveRelayPrompt {
		return RelayReadValue(relay, func(guard *DurableRelay) *core.ActiveRelayPrompt {
			return guard.OperationalState().ActivePrompt
		})
	}
	// A turn batch observed before SessionOpened is held back. The next
	// event is prepared after the relay recorded SessionOpened, and before
	// that event can release queued prompts, so flush it now.
	switch (*event).(type) {
	case core.RuntimeEventSessionStarted, core.RuntimeEventContextCleared,
		core.RuntimeEventHarnessRestarting, core.RuntimeEventContextClearing, core.RuntimeEventStopped:
	default:
		if err := monitor.flushStartupScan(relay); err != nil {
			return err
		}
	}
	switch current := (*event).(type) {
	case core.RuntimeEventSessionStarted:
		leftOpen, _ := current.WorkLeftOpen.(*kimiOpenWork)
		return monitor.attach(ctx, current.NativeSessionID, leftOpen, relay)
	case core.RuntimeEventContextCleared:
		// /clear opens a new native session, with a journal of its own.
		return monitor.attach(ctx, current.NativeSessionID, nil, relay)
	case core.RuntimeEventSessionConfigured:
		return monitor.refresh(ctx, relay, true)
	case core.RuntimeEventWarning:
		// The ACP runtime says this before it finishes a prompt that ended
		// with no session updates. When Kimi journalled a failure for that
		// turn, the failure is what happened, and it is what the person and
		// the credential sync need to read (#1132).
		if !strings.Contains(current.Message, core.PromptEmptyResponseMarker) {
			return nil
		}
		prompt := activePrompt()
		if prompt == nil {
			return nil
		}
		monitor.ensurePromptTracking(prompt.CommandID, prompt.StartedAtMs)
		if err := monitor.refresh(ctx, relay, true); err != nil {
			return err
		}
		if err := awaitTurnEnd(ctx, monitor, relay, true); err != nil {
			return err
		}
		if native := monitor.promptDiagnostic(); native != nil {
			*event = core.RuntimeWarningOf(l10n.Msg("prompt failed: %s", native.Message))
		}
		return nil
	case core.RuntimeEventPromptFinished:
		tracked := false
		if prompt := activePrompt(); prompt != nil && prompt.CommandID == current.RequestID {
			tracked = true
			monitor.ensurePromptTracking(prompt.CommandID, prompt.StartedAtMs)
		}
		if err := monitor.refresh(ctx, relay, true); err != nil {
			return err
		}
		// The last step's usage can still be in flight when the prompt
		// response arrives; the turn end follows every record of the turn.
		if tracked {
			unanswered := current.StopReason == core.PromptUnansweredStopReason
			if err := awaitTurnEnd(ctx, monitor, relay, unanswered); err != nil {
				return err
			}
		}
		// Usage and a provider failure belong to the native turn this prompt
		// owned, never to the notification successor that may have replaced
		// it before the boundary refresh.
		native := monitor.takePromptTurnData(current.RequestID)
		// The ACP prompt response carries no usage, so the native records are
		// the only report of what the turn spent (#1064).
		if current.Usage == nil && native != nil && native.usage != nil {
			current.Usage = native.usage
		}
		if native != nil && native.diagnostic != nil {
			if native.diagnostic.IsUsageLimit() {
				current.StopReason = core.QuotaStopReason
			} else {
				current.StopReason = "error"
			}
			current.Diagnostic = native.diagnostic
		}
		*event = current
		return nil
	case core.RuntimeEventHarnessRestarting, core.RuntimeEventContextClearing, core.RuntimeEventStopped:
		monitor.detach()
		return nil
	default:
	}
	return nil
}
