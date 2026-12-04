// Port of mj-worker/src/worker_runtime/unix/kimi.rs.
//
// Kimi's background tasks, native agents, turn usage and turn failures are
// read from its wire journal, which trails the ACP prompt response.

//go:build unix

package worker

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
// native agent and task levels, whose diff merges both. The caller holds the
// relay lock, so the whole scan is one serialized decision.
func applyKimiScan(state *RelayGuard, turns []KimiNativeTurn, terminations []string, snapshot KimiTaskSnapshot) error {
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
	return state.KimiBackgroundTasksChanged(snapshot.Tasks, snapshot.ProviderToolIDs, snapshot.ObservedTaskIDs)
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

// promptTurnSince is the prompt-owned main-agent turn that started at or
// after startedAtMs. Kimi's own notification turns are never prompt-owned:
// one opening while a prompt waits is a successor, not that prompt's turn.
func (m *KimiTaskMonitor) promptTurnSince(startedAtMs int64) *KimiNativeTurn {
	if m.follower == nil {
		return nil
	}
	turn := m.follower.CurrentTurn()
	if turn == nil || turn.StartedAtMs < startedAtMs || turn.Notification {
		return nil
	}
	return turn
}

// trackPrompt starts (or keeps) tracking the native turn the active prompt
// owns.
func (m *KimiTaskMonitor) trackPrompt(commandID string, startedAtMs int64) {
	same := m.promptTracking != nil && m.promptTracking.commandID == commandID && m.promptTracking.startedAtMs == startedAtMs
	if !same {
		m.promptTracking = &promptNativeTurn{commandID: commandID, startedAtMs: startedAtMs}
	}
	m.capturePromptTurnData()
}

// capturePromptTurnData reads the current or just-replaced prompt turn's
// final data from the follower. Called after every successful scan, so the
// data survives the successor opener that replaces the turn before the
// boundary refresh.
func (m *KimiTaskMonitor) capturePromptTurnData() {
	follower := m.follower
	tracking := m.promptTracking
	if follower == nil || tracking == nil {
		return
	}
	if tracking.turn == nil {
		tracking.turn = follower.LastScanPromptTurnSince(tracking.startedAtMs)
		if tracking.turn == nil {
			if current := follower.CurrentTurn(); current != nil && current.StartedAtMs >= tracking.startedAtMs && !current.Notification {
				tracking.turn = current
			}
		}
	}
	if tracking.turn == nil {
		return
	}
	identity := tracking.turn.clone()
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
	guard := relay.Lock()
	defer guard.Unlock()
	if held.snapshot != nil {
		return applyKimiScan(guard, held.turns, held.terminations, *held.snapshot)
	}
	// Every successful scan records its snapshot; keep the journal changes
	// even if an impossible older state has none.
	if err := guard.KimiNativeTurnsChanged(held.turns); err != nil {
		return err
	}
	return guard.KimiNativeTasksTerminated(held.terminations)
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

func (m *KimiTaskMonitor) attach(ctx context.Context, nativeSessionID string, relay *RelayCell) error {
	m.nativeSessionID = &nativeSessionID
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
	nativeSessionID := *m.nativeSessionID
	follower := m.follower
	m.follower = nil
	type scan struct {
		follower *KimiWireFollower
		snapshot KimiTaskSnapshot
		err      error
	}
	scanned, joinErr := core.SpawnBlocking(func() scan {
		sessionDir, err := ResolveSessionDir(home, nativeSessionID)
		if err != nil {
			return scan{err: err}
		}
		wirePath := filepath.Join(sessionDir, "agents/main/wire.jsonl")
		if follower == nil || follower.WirePath() != wirePath {
			if follower, err = KimiWireFollowerOpen(wirePath); err != nil {
				return scan{err: err}
			}
		}
		refreshed, err := follower.Refresh()
		if err != nil {
			return scan{err: err}
		}
		var snapshot KimiTaskSnapshot
		switch refreshed := refreshed.(type) {
		case KimiWireRefreshUpdated:
			snapshot = refreshed.Value
		default:
			if snapshot, err = follower.Rescan(); err != nil {
				return scan{err: err}
			}
		}
		return scan{follower: follower, snapshot: snapshot}
	}).Join(ctx)
	switch {
	case joinErr != nil:
		return m.recordFailure(relay, fmt.Errorf("Kimi background task scan stopped: %s", joinErr))
	case scanned.err != nil:
		return m.recordFailure(relay, scanned.err)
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
	activePrompt, err := func() (*core.ActiveRelayPrompt, error) {
		guard := relay.Lock()
		defer guard.Unlock()
		if held := m.startupScan; held != nil {
			// The relay has not recorded SessionOpened yet, so its
			// sessionSetup gate would refuse a harness turn and the scan's
			// opener would be lost. Hold the journal changes with the actual
			// level; publishing the level now keeps background work visible
			// while it waits, and the flush re-applies the same level after
			// the turns so the relay reconciles answered terminations.
			held.turns = append(held.turns, nativeTurns...)
			held.terminations = append(held.terminations, taskTerminations...)
			snapshot := scanned.snapshot.clone()
			held.snapshot = &snapshot
			if err := applyKimiScan(guard, nil, nil, scanned.snapshot); err != nil {
				return nil, err
			}
		} else if err := applyKimiScan(guard, nativeTurns, taskTerminations, scanned.snapshot); err != nil {
			return nil, err
		}
		return guard.OperationalState().ActivePrompt, nil
	}()
	if err != nil {
		return err
	}
	if activePrompt != nil {
		m.trackPrompt(activePrompt.CommandID, activePrompt.StartedAtMs)
	}
	return nil
}

// recordFailure backs off and reports, once per distinct message, that
// background task tracking is unavailable.
func (m *KimiTaskMonitor) recordFailure(relay *RelayCell, err error) error {
	m.follower = nil
	if m.consecutiveFailures < math.MaxUint32 {
		m.consecutiveFailures++
	}
	exponent := min(max(m.consecutiveFailures, 1)-1, 4)
	delay := min(kimiTaskPollInterval*time.Duration(uint32(1)<<exponent), kimiTaskMaxRetryDelay)
	m.retryAt = time.Now().Add(delay)
	message := "Kimi background task tracking is unavailable; worker replacement is blocked: " + err.Error()
	guard := relay.Lock()
	defer guard.Unlock()
	if err := guard.KimiBackgroundTasksUnavailable(); err != nil {
		return err
	}
	if m.lastWarning == nil || *m.lastWarning != message {
		if _, err := guard.RecordObservation(core.RelayObservationWarning{Message: message}); err != nil {
			return err
		}
		m.lastWarning = &message
	}
	return nil
}

// awaitTurnEnd waits, briefly, for the journal record that closes the turn
// of a prompt started at started.
//
// Kimi flushes its records asynchronously, so they can trail the ACP prompt
// response. Normally the wait lasts only while Kimi is journalling the turn,
// so a build that journals no turns costs nothing. A prompt that ended with
// no session updates also waits for a turn not journalled yet: an early
// failure, such as a refused login, is exactly when the whole turn can still
// be in flight (#1132).
//
// The tracked prompt turn is the identity an earlier poll (or the boundary
// refresh) already saw this prompt own. Once a different turn replaces it
// the prompt's turn ended, and a successor is already visible; there is
// deliberately no wait for a successor that has not appeared, because Kimi
// opens it only after the background task ends.
func awaitTurnEnd(ctx context.Context, monitor *KimiTaskMonitor, relay *RelayCell, started int64, evenIfUnjournalled bool) error {
	for range kimiTurnEndPolls {
		current := monitor.promptTurnSince(started)
		if tracked := monitor.promptTurn(); tracked != nil && (current == nil || !tracked.IsSameTurn(current)) {
			break
		}
		if (current != nil && current.Ended) || (current == nil && !evenIfUnjournalled) {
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
		guard := relay.Lock()
		defer guard.Unlock()
		return guard.OperationalState().ActivePrompt
	}
	// A turn batch observed before SessionOpened is held back. The next
	// event is prepared after the relay recorded SessionOpened, and before
	// that event can release queued prompts, so flush it now.
	switch (*event).(type) {
	case core.RuntimeEventSessionStarted, core.RuntimeEventHarnessRestarting, core.RuntimeEventStopped:
	default:
		if err := monitor.flushStartupScan(relay); err != nil {
			return err
		}
	}
	switch current := (*event).(type) {
	case core.RuntimeEventSessionStarted:
		return monitor.attach(ctx, current.NativeSessionID, relay)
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
		started := prompt.StartedAtMs
		monitor.trackPrompt(prompt.CommandID, started)
		if err := monitor.refresh(ctx, relay, true); err != nil {
			return err
		}
		if err := awaitTurnEnd(ctx, monitor, relay, started, true); err != nil {
			return err
		}
		if native := monitor.promptDiagnostic(); native != nil {
			current.Message = "prompt failed: " + native.Message
			*event = current
		}
		return nil
	case core.RuntimeEventPromptFinished:
		var started *int64
		if prompt := activePrompt(); prompt != nil && prompt.CommandID == current.RequestID {
			started = &prompt.StartedAtMs
			monitor.trackPrompt(prompt.CommandID, prompt.StartedAtMs)
		}
		if err := monitor.refresh(ctx, relay, true); err != nil {
			return err
		}
		// The last step's usage can still be in flight when the prompt
		// response arrives; the turn end follows every record of the turn.
		if started != nil {
			unanswered := current.StopReason == core.PromptUnansweredStopReason
			if err := awaitTurnEnd(ctx, monitor, relay, *started, unanswered); err != nil {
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
	case core.RuntimeEventHarnessRestarting, core.RuntimeEventStopped:
		monitor.detach()
		return nil
	}
	return nil
}
