// Port of mj-worker/src/worker_runtime/unix/antigravity.rs.
//
// Antigravity's Stop hook and its native task state, read from the
// databases the harness keeps in its home.

//go:build unix

package worker

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// handleAntigravityStop answers an Antigravity Stop hook, sampling the
// committed summary row of the live Antigravity home first when the hook
// does not say the conversation is fully idle. It holds the credential read
// guard until the sample is applied, so an in-place reload, which swaps the
// endpoint before retiring harness state, waits for this hook.
//
// An abort during the sample returns ctx.Err() and leaves the relay alone,
// as Rust's dropped future does.
func handleAntigravityStop(ctx context.Context, relay *RelayCell, envelope core.RelayRequestEnvelope, credentials *sharedCredentials) (core.RelayResponseEnvelope, error) {
	endpoint, release := credentials.read()
	// Keep reload waiting until this hook has applied the sampled baseline.
	defer release()
	var home *string
	if endpoint.err == nil && endpoint.endpoint.Harness == core.HarnessKindAntigravity {
		path := endpoint.endpoint.Home
		home = &path
	}
	stop, ok := envelope.Request.(core.RelayRequestAntigravityStop)
	if !ok {
		panic("unreachable: handleAntigravityStop only serves Antigravity Stop hooks")
	}

	var baseline **[32]byte
	if (stop.FullyIdle == nil || !*stop.FullyIdle) && home != nil && stop.ConversationID != nil {
		guard := relay.Lock()
		matches := guard.matchesAntigravityConversation(stop.ConversationID)
		guard.Unlock()
		if matches {
			homePath, id := *home, *stop.ConversationID
			type sample struct {
				digest *[32]byte
				err    error
			}
			// Antigravity waits for the hook before publishing its deferred
			// Idle transition. Read the committed row now, even if the
			// monitor missed it.
			sampled, joinErr := core.SpawnBlocking(func() sample {
				digest, err := ReadSummaryRowDigest(homePath, id)
				return sample{digest: digest, err: err}
			}).Join(ctx)
			switch {
			case joinErr != nil && ctx.Err() != nil:
				return core.RelayResponseEnvelope{}, ctx.Err()
			case joinErr != nil:
				slog.Warn("could not read Antigravity Stop baseline",
					"error", fmt.Sprintf("sample Antigravity Stop baseline: %s", joinErr))
			case sampled.err != nil:
				slog.Warn("could not read Antigravity Stop baseline", "error", sampled.err)
			default:
				digest := sampled.digest
				baseline = &digest
			}
		}
	}

	guard := relay.Lock()
	defer guard.Unlock()
	return guard.handleWithAntigravityStopBaseline(envelope, baseline), nil
}

// antigravityRefreshCapacity is how many idle reservations may queue for a
// refresh before their senders wait, Rust's mpsc::channel(16).
const antigravityRefreshCapacity = 16

// antigravityRefreshChannel carries idle reservations' refresh requests from
// relay connections to the relay coordinator, the single owner of the
// Antigravity task monitor (Rust: an mpsc channel of oneshot senders). Each
// request is a reply channel the coordinator answers once.
type antigravityRefreshChannel struct {
	requests  chan chan bool
	closed    chan struct{}
	closeOnce sync.Once
}

func newAntigravityRefreshChannel() *antigravityRefreshChannel {
	return &antigravityRefreshChannel{
		requests: make(chan chan bool, antigravityRefreshCapacity),
		closed:   make(chan struct{}),
	}
}

// closeReceiver ends the coordinator's side, as dropping Rust's receiver
// does: a request then fails, and one queued but never taken goes
// unanswered.
func (c *antigravityRefreshChannel) closeReceiver() {
	c.closeOnce.Do(func() { close(c.closed) })
}

// request asks the coordinator for a fresh scan and waits for its answer:
// false when the coordinator is gone or ctx ends first.
func (c *antigravityRefreshChannel) request(ctx context.Context) bool {
	reply := make(chan bool, 1)
	select {
	case c.requests <- reply:
	case <-c.closed:
		return false
	case <-ctx.Done():
		return false
	}
	select {
	case ok := <-reply:
		return ok
	case <-c.closed:
		// An answer sent before the coordinator stopped still counts.
		select {
		case ok := <-reply:
			return ok
		default:
			return false
		}
	case <-ctx.Done():
		return false
	}
}

const antigravityTaskPollInterval = 500 * time.Millisecond

const antigravityTaskMaxRetryDelay = 8 * time.Second

const antigravityTaskIdlePollInterval = 10 * time.Second

const antigravityBusyWarnAfter = 15 * time.Second

// AntigravityTaskMonitor follows the native task state of the Antigravity
// conversation the harness opened.
type AntigravityTaskMonitor struct {
	// home is the Antigravity home, or why it cannot be located.
	home                kimiHome
	nativeSessionID     *string
	follower            *AntigravityStateFollower
	nextErrorRetryAt    *time.Time
	busySince           *time.Time
	lastSuccessAt       *time.Time
	lastSyncedHookEpoch *uint64
	retryDelay          time.Duration
	lastWarning         *string
	// busyWarnAfter is how long a locked database is tolerated before the
	// warning: always antigravityBusyWarnAfter outside tests (Rust: a
	// cfg(test) field).
	busyWarnAfter time.Duration
}

func newAntigravityTaskMonitor(home kimiHome) *AntigravityTaskMonitor {
	return &AntigravityTaskMonitor{home: home, retryDelay: antigravityTaskPollInterval, busyWarnAfter: antigravityBusyWarnAfter}
}

func (m *AntigravityTaskMonitor) detach() {
	m.nativeSessionID = nil
	m.follower = nil
	m.nextErrorRetryAt = nil
	m.busySince = nil
	m.lastSuccessAt = nil
	m.lastSyncedHookEpoch = nil
	m.retryDelay = antigravityTaskPollInterval
	m.lastWarning = nil
}

func (m *AntigravityTaskMonitor) attach(ctx context.Context, nativeSessionID string, relay *RelayCell) error {
	if m.nativeSessionID != nil && *m.nativeSessionID == nativeSessionID {
		return nil
	}
	m.detach()
	m.nativeSessionID = &nativeSessionID
	return m.refresh(ctx, relay, true)
}

// refresh scans the databases when due, or at once when force, and applies
// the snapshot.
func (m *AntigravityTaskMonitor) refresh(ctx context.Context, relay *RelayCell, force bool) error {
	_, err := m.refreshOutcome(ctx, relay, force)
	return err
}

// refreshForIdleReservation scans at once for an idle reservation and
// reports whether the relay accepted the scan.
func (m *AntigravityTaskMonitor) refreshForIdleReservation(ctx context.Context, relay *RelayCell) (bool, error) {
	return m.refreshOutcome(ctx, relay, true)
}

// refreshOutcome scans and reports whether the relay applied the snapshot.
// A periodic scan waits out an error's backoff, and while the task state is
// settled idle it scans only every antigravityTaskIdlePollInterval. A scan
// the relay rejects because a hook arrived meanwhile is retried once when
// forced; its cursor is never committed.
func (m *AntigravityTaskMonitor) refreshOutcome(ctx context.Context, relay *RelayCell, force bool) (bool, error) {
	if m.nativeSessionID == nil {
		return false, nil
	}
	now := time.Now()
	if !force {
		if m.nextErrorRetryAt != nil && now.Before(*m.nextErrorRetryAt) {
			return false, nil
		}
		if m.nextErrorRetryAt == nil && m.lastSuccessAt != nil && now.Sub(*m.lastSuccessAt) < antigravityTaskIdlePollInterval {
			guard := relay.Lock()
			fast := guard.antigravityNeedsFastPoll(m.lastSyncedHookEpoch)
			guard.Unlock()
			if !fast {
				return false, nil
			}
		}
	}
	follower := m.follower
	m.follower = nil
	if follower == nil {
		if m.home.err != nil {
			return false, m.recordFailure(relay, fmt.Errorf("cannot locate Antigravity home: %s", m.home.err))
		}
		follower = NewAntigravityStateFollower(m.home.path, *m.nativeSessionID)
	}
	attempts := 1
	if force {
		attempts = 2
	}
	for attempt := range attempts {
		guard := relay.Lock()
		scanHookEpoch := guard.AntigravityHookEpoch()
		guard.Unlock()
		type scan struct {
			snapshot AntigravitySnapshot
			cursor   AntigravityRefreshCursor
			err      error
		}
		scanFollower := follower
		scanned, joinErr := core.SpawnBlocking(func() scan {
			snapshot, cursor, err := scanFollower.RefreshPendingWithForce(force)
			return scan{snapshot: snapshot, cursor: cursor, err: err}
		}).Join(ctx)
		if joinErr != nil {
			return false, m.recordFailure(relay, fmt.Errorf("Antigravity background task scan stopped: %s", joinErr))
		}
		if scanned.err != nil {
			m.follower = scanFollower
			return false, m.recordFailure(relay, scanned.err)
		}
		m.retryDelay = antigravityTaskPollInterval
		m.nextErrorRetryAt = nil
		m.busySince = nil
		m.lastWarning = nil
		guard = relay.Lock()
		applied, err := guard.AntigravitySnapshotChanged(scanned.snapshot, scanHookEpoch)
		guard.Unlock()
		if err != nil {
			return false, err
		}
		if applied {
			scanFollower.CommitRefresh(scanned.cursor)
			m.follower = scanFollower
			succeeded := time.Now()
			m.lastSuccessAt = &succeeded
			m.lastSyncedHookEpoch = &scanHookEpoch
			return true, nil
		}
		if attempt == 1 || !force {
			m.nextErrorRetryAt = nil
			m.follower = scanFollower
			return false, nil
		}
		follower = scanFollower
	}
	return false, nil
}

// recordFailure backs the next periodic scan off and reports the failure. A
// database briefly locked by Antigravity's own writes is tolerated for
// busyWarnAfter before tracking is marked unavailable.
func (m *AntigravityTaskMonitor) recordFailure(relay *RelayCell, cause error) error {
	now := time.Now()
	retryAt := now.Add(m.retryDelay)
	m.nextErrorRetryAt = &retryAt
	m.retryDelay = min(m.retryDelay*2, antigravityTaskMaxRetryDelay)
	if isSqliteBusy(cause) {
		if m.busySince == nil {
			m.busySince = &now
		}
		if now.Sub(*m.busySince) < m.busyWarnAfter {
			slog.Debug("Antigravity task database temporarily locked", "error", cause)
			return nil
		}
	} else {
		m.busySince = nil
	}
	message := fmt.Sprintf("Antigravity background task tracking is unavailable; worker replacement is blocked: %v", cause)
	guard := relay.Lock()
	defer guard.Unlock()
	if err := guard.AntigravityTasksUnavailable(); err != nil {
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

// prepareAntigravityRuntimeEvent keeps the monitor attached to the
// conversation the harness is in, before the coordinator applies event.
func prepareAntigravityRuntimeEvent(ctx context.Context, monitor *AntigravityTaskMonitor, relay *RelayCell, event core.RuntimeEvent) error {
	if monitor == nil {
		return nil
	}
	switch event := event.(type) {
	case core.RuntimeEventSessionStarted:
		if monitor.nativeSessionID == nil || *monitor.nativeSessionID != event.NativeSessionID {
			// Polls between session open and configuration must not
			// publish state from the previous conversation.
			monitor.detach()
		}
		return nil
	case core.RuntimeEventContextCleared:
		if monitor.nativeSessionID == nil || *monitor.nativeSessionID != event.NativeSessionID {
			monitor.detach()
		}
		return nil
	// The preceding SessionStarted or ContextCleared records the ID.
	// SessionConfigured is also emitted for later config changes, so attach
	// keeps the existing follower when that ID has not changed.
	case core.RuntimeEventSessionConfigured:
		guard := relay.Lock()
		id := guard.OperationalState().NativeSessionID
		guard.Unlock()
		if id != nil {
			return monitor.attach(ctx, *id, relay)
		}
		return nil
	case core.RuntimeEventHarnessRestarting, core.RuntimeEventContextClearing:
		monitor.detach()
		guard := relay.Lock()
		defer guard.Unlock()
		return guard.resetAntigravityState()
	case core.RuntimeEventPromptFinished:
		return monitor.refresh(ctx, relay, true)
	}
	return nil
}
