// Port of mj-worker/src/worker_runtime/unix/antigravity.rs.
//
// Antigravity's Stop hook and its native task state, read from the
// databases the harness keeps in its home.

package worker

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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
		conversationID := stop.ConversationID
		matches := RelayReadValue(relay, func(guard *DurableRelay) bool {
			return guard.matchesAntigravityConversation(conversationID)
		})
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
			case ctx.Err() != nil:
				// Join picks at random when the sample has finished and the
				// connection was aborted at the same time. Rust's dropped
				// future runs nothing after the await it was dropped at, so
				// an abort wins whatever the sample returned.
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

	return RelayWriteValue(relay, func(guard *DurableRelay) core.RelayResponseEnvelope {
		return guard.handleWithAntigravityStopBaseline(envelope, baseline)
	}), nil
}

// antigravityRefreshCapacity is how many idle reservations may queue for a
// refresh before their senders wait, Rust's mpsc::channel(16).
const antigravityRefreshCapacity = 16

// antigravityRefreshChannel carries idle reservations' refresh requests from
// relay connections to the relay coordinator, the single owner of the
// Antigravity task monitor (Rust: an mpsc channel of oneshot senders). Each
// request is a reply channel the coordinator answers once, with the hook
// epoch a scan the relay accepted was synchronized to, or nil.
type antigravityRefreshChannel struct {
	requests  chan chan *uint64
	closed    chan struct{}
	closeOnce sync.Once
}

func newAntigravityRefreshChannel() *antigravityRefreshChannel {
	return &antigravityRefreshChannel{
		requests: make(chan chan *uint64, antigravityRefreshCapacity),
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
// the hook epoch the accepted scan was synchronized to, or nil when there
// was none, the coordinator is gone, or ctx ends first.
func (c *antigravityRefreshChannel) request(ctx context.Context) *uint64 {
	reply := make(chan *uint64, 1)
	select {
	case c.requests <- reply:
	case <-c.closed:
		return nil
	case <-ctx.Done():
		return nil
	}
	select {
	case epoch := <-reply:
		return epoch
	case <-c.closed:
		// An answer sent before the coordinator stopped still counts.
		select {
		case epoch := <-reply:
			return epoch
		default:
			return nil
		}
	case <-ctx.Done():
		return nil
	}
}

const antigravityTaskPollInterval = 500 * time.Millisecond

const antigravityTaskMaxRetryDelay = 8 * time.Second

const antigravityTaskIdlePollInterval = 10 * time.Second

const antigravityBusyWarnAfter = 15 * time.Second

// antigravityScan is one finished scan: the follower it used and what it
// read.
type antigravityScan struct {
	follower *AntigravityStateFollower
	snapshot AntigravitySnapshot
	cursor   AntigravityRefreshCursor
	err      error
}

// inFlightAntigravityScan is the one scan the monitor has running. Its
// waiters are idle reservations answered when it finishes.
type inFlightAntigravityScan struct {
	task              *core.JoinHandle[antigravityScan]
	force             bool
	hookEpoch         uint64
	attemptsRemaining uint8
	waiters           []chan *uint64
}

// AntigravityTaskMonitor follows the native task state of the Antigravity
// conversation the harness opened. Its scans run on blocking goroutines
// and never stall the coordinator that owns it; close joins them.
type AntigravityTaskMonitor struct {
	// home is the Antigravity home, or why it cannot be located.
	home               kimiHome
	nativeSessionID    *string
	follower           *AntigravityStateFollower
	inFlight           *inFlightAntigravityScan
	pendingIdleWaiters []chan *uint64
	// abandoned are scans a detach left running, as Rust aborts the task
	// and drops its follower. Each is joined and its follower closed once
	// it finishes; close waits for them.
	abandoned           []*core.JoinHandle[antigravityScan]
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
	m.failIdleWaiters()
	if scan := m.inFlight; scan != nil {
		m.inFlight = nil
		m.abandoned = append(m.abandoned, scan.task)
	}
	m.reapAbandoned()
	m.nativeSessionID = nil
	if m.follower != nil {
		m.follower.Close()
		m.follower = nil
	}
	m.nextErrorRetryAt = nil
	m.busySince = nil
	m.lastSuccessAt = nil
	m.lastSyncedHookEpoch = nil
	m.retryDelay = antigravityTaskPollInterval
	m.lastWarning = nil
}

// reapAbandoned closes the followers of abandoned scans that have finished.
func (m *AntigravityTaskMonitor) reapAbandoned() {
	m.abandoned = reapAntigravityScans(m.abandoned)
}

// release detaches the monitor without waiting for its scans and hands over
// the ones still running (Rust's Drop aborts the scan and does not wait). The
// caller owns them from then on and joins them.
func (m *AntigravityTaskMonitor) release() []*core.JoinHandle[antigravityScan] {
	m.detach()
	abandoned := m.abandoned
	m.abandoned = nil
	return abandoned
}

// close detaches the monitor and joins every scan it started (Rust's Drop,
// where the runtime joins the blocking tasks).
func (m *AntigravityTaskMonitor) close() {
	joinAntigravityScans(m.release())
}

// reapAntigravityScans closes the followers of the scans that have
// finished and keeps the ones still running.
func reapAntigravityScans(tasks []*core.JoinHandle[antigravityScan]) []*core.JoinHandle[antigravityScan] {
	kept := tasks[:0]
	for _, task := range tasks {
		select {
		case <-task.Done():
			closeAntigravityScan(task)
		default:
			kept = append(kept, task)
		}
	}
	clear(tasks[len(kept):])
	return kept
}

// joinAntigravityScans waits for every scan and closes its follower.
func joinAntigravityScans(tasks []*core.JoinHandle[antigravityScan]) {
	for _, task := range tasks {
		closeAntigravityScan(task)
	}
}

func closeAntigravityScan(task *core.JoinHandle[antigravityScan]) {
	if scan, err := task.Join(context.Background()); err == nil && scan.follower != nil {
		scan.follower.Close()
	}
}

func (m *AntigravityTaskMonitor) attach(ctx context.Context, nativeSessionID string, relay *RelayCell) error {
	if m.nativeSessionID != nil && *m.nativeSessionID == nativeSessionID {
		return nil
	}
	m.detach()
	m.nativeSessionID = &nativeSessionID
	return m.refresh(ctx, relay, true)
}

// refresh waits for the scan in flight, then scans at once when force, or
// when due otherwise, and waits for that scan. A forced scan also answers
// the idle reservations waiting for a scan after the one in flight. An
// abort (ctx) leaves the scan in flight for the owner to finish or close.
func (m *AntigravityTaskMonitor) refresh(ctx context.Context, relay *RelayCell, force bool) error {
	for m.inFlight != nil {
		if err := m.awaitInFlightScanInner(ctx, relay, !force); err != nil {
			return err
		}
	}
	if force {
		waiters := m.pendingIdleWaiters
		m.pendingIdleWaiters = nil
		if err := m.startScan(relay, true, 1, waiters); err != nil {
			return err
		}
	} else if err := m.startPeriodicPoll(relay); err != nil {
		return err
	}
	for m.inFlight != nil {
		if err := m.awaitInFlightScanInner(ctx, relay, true); err != nil {
			return err
		}
	}
	return nil
}

// startPeriodicPoll starts a scan when one is due: not while one is in
// flight, not before an error's backoff ends, and only every
// antigravityTaskIdlePollInterval while the task state is settled idle.
func (m *AntigravityTaskMonitor) startPeriodicPoll(relay *RelayCell) error {
	// Every poll tick also closes the followers of abandoned scans that have
	// finished, so they hold their connections at most one tick.
	m.reapAbandoned()
	if m.inFlight != nil {
		return nil
	}
	now := time.Now()
	if m.nextErrorRetryAt != nil && now.Before(*m.nextErrorRetryAt) {
		return nil
	}
	if m.nextErrorRetryAt == nil && m.lastSuccessAt != nil && now.Sub(*m.lastSuccessAt) < antigravityTaskIdlePollInterval {
		lastEpoch := m.lastSyncedHookEpoch
		fast := RelayReadValue(relay, func(guard *DurableRelay) bool {
			return guard.antigravityNeedsFastPoll(lastEpoch)
		})
		if !fast {
			return nil
		}
	}
	return m.startScan(relay, false, 0, nil)
}

// requestIdleReservationRefresh answers reply once a forced scan started
// after this request finishes.
func (m *AntigravityTaskMonitor) requestIdleReservationRefresh(relay *RelayCell, reply chan *uint64) error {
	if m.nativeSessionID == nil {
		reply <- nil
		return nil
	}
	// A scan that started before this request may already have read steps.
	// All arrivals during it share a fresh scan after it finishes.
	if m.inFlight != nil {
		m.pendingIdleWaiters = append(m.pendingIdleWaiters, reply)
		return nil
	}
	return m.startScan(relay, true, 1, []chan *uint64{reply})
}

// failIdleWaiters answers every waiting idle reservation with no scan.
func (m *AntigravityTaskMonitor) failIdleWaiters() {
	answerAntigravityWaiters(m.pendingIdleWaiters, nil)
	m.pendingIdleWaiters = nil
	if m.inFlight != nil {
		answerAntigravityWaiters(m.inFlight.waiters, nil)
		m.inFlight.waiters = nil
	}
}

func answerAntigravityWaiters(waiters []chan *uint64, epoch *uint64) {
	for _, reply := range waiters {
		// Each reply has room for its one answer.
		reply <- epoch
	}
}

// scanDone is closed when the scan in flight finishes; nil without one.
func (m *AntigravityTaskMonitor) scanDone() <-chan struct{} {
	if m.inFlight == nil {
		return nil
	}
	return m.inFlight.task.Done()
}

func (m *AntigravityTaskMonitor) startScan(relay *RelayCell, force bool, attemptsRemaining uint8, waiters []chan *uint64) error {
	if m.inFlight != nil {
		panic("an Antigravity scan is already in flight")
	}
	m.reapAbandoned()
	if m.nativeSessionID == nil {
		answerAntigravityWaiters(waiters, nil)
		return nil
	}
	// The epoch is read before the follower is taken out of the monitor, so
	// a wait that is abandoned here never loses the follower.
	hookEpoch := RelayReadValue(relay, func(guard *DurableRelay) uint64 { return guard.AntigravityHookEpoch() })
	follower := m.follower
	m.follower = nil
	if follower == nil {
		if m.home.err != nil {
			answerAntigravityWaiters(waiters, nil)
			return m.recordFailure(relay, fmt.Errorf("cannot locate Antigravity home: %s", m.home.err))
		}
		follower = NewAntigravityStateFollower(m.home.path, *m.nativeSessionID)
	}
	task := core.SpawnBlocking(func() antigravityScan {
		// A panic loses the follower to SpawnBlocking's recovery, so close
		// its connections first, as Rust's unwinding drops it.
		returned := false
		defer func() {
			if !returned {
				follower.Close()
			}
		}()
		snapshot, cursor, err := follower.RefreshPending()
		returned = true
		return antigravityScan{follower: follower, snapshot: snapshot, cursor: cursor, err: err}
	})
	m.inFlight = &inFlightAntigravityScan{
		task:              task,
		force:             force,
		hookEpoch:         hookEpoch,
		attemptsRemaining: attemptsRemaining,
		waiters:           waiters,
	}
	return nil
}

// awaitInFlightScanInner waits for the scan in flight and finishes it. An
// abort (ctx) leaves it in flight.
func (m *AntigravityTaskMonitor) awaitInFlightScanInner(ctx context.Context, relay *RelayCell, startPendingWaiters bool) error {
	select {
	case <-m.inFlight.task.Done():
	case <-ctx.Done():
		return ctx.Err()
	}
	return m.finishInFlightScanInner(relay, startPendingWaiters)
}

// finishInFlightScan applies the finished scan in flight, answers its
// waiters, and retries a forced scan the relay rejected because a hook
// arrived meanwhile; its cursor is never committed. Idle reservations that
// arrived during it share a new forced scan.
func (m *AntigravityTaskMonitor) finishInFlightScan(relay *RelayCell) error {
	return m.finishInFlightScanInner(relay, true)
}

// finishInFlightScanInner is finishInFlightScan; startPendingWaiters false
// leaves the waiting reservations to the caller's own forced scan.
func (m *AntigravityTaskMonitor) finishInFlightScanInner(relay *RelayCell, startPendingWaiters bool) error {
	scan := m.inFlight
	m.inFlight = nil
	result, joinErr := scan.task.Join(context.Background())
	var syncedEpoch *uint64
	// The waiters are answered on every return: an error stops the
	// coordinator, as dropping Rust's oneshot senders answers them.
	defer func() { answerAntigravityWaiters(scan.waiters, syncedEpoch) }()
	switch {
	case joinErr != nil:
		if err := m.recordFailure(relay, fmt.Errorf("Antigravity background task scan stopped: %s", joinErr)); err != nil {
			return err
		}
	case result.err != nil:
		m.follower = result.follower
		if err := m.recordFailure(relay, result.err); err != nil {
			return err
		}
	default:
		m.nextErrorRetryAt = nil
		m.retryDelay = antigravityTaskPollInterval
		m.busySince = nil
		m.lastWarning = nil
		applied, err := RelayWriteResult(relay, func(guard *DurableRelay) (bool, error) {
			return guard.AntigravitySnapshotChanged(result.snapshot, scan.hookEpoch)
		})
		if err != nil {
			result.follower.Close()
			return err
		}
		if applied {
			result.follower.CommitRefresh(result.cursor)
			succeeded := time.Now()
			m.lastSuccessAt = &succeeded
			epoch := scan.hookEpoch
			m.lastSyncedHookEpoch = &epoch
			syncedEpoch = &epoch
		}
		m.follower = result.follower
		if !applied && scan.force && scan.attemptsRemaining > 0 {
			waiters := scan.waiters
			scan.waiters = nil
			return m.startScan(relay, true, scan.attemptsRemaining-1, waiters)
		}
	}
	if startPendingWaiters && len(m.pendingIdleWaiters) != 0 {
		waiters := m.pendingIdleWaiters
		m.pendingIdleWaiters = nil
		return m.startScan(relay, true, 1, waiters)
	}
	return nil
}

// recordFailure backs the next periodic scan off and marks tracking
// unavailable at once, so nothing that needs a settled idle state proceeds.
// A database briefly locked by Antigravity's own writes is tolerated for
// busyWarnAfter before the warning.
func (m *AntigravityTaskMonitor) recordFailure(relay *RelayCell, cause error) error {
	now := time.Now()
	retryAt := now.Add(m.retryDelay)
	m.nextErrorRetryAt = &retryAt
	m.retryDelay = min(m.retryDelay*2, antigravityTaskMaxRetryDelay)
	if err := RelayWriteValue(relay, func(guard *DurableRelay) error { return guard.AntigravityTasksUnavailable() }); err != nil {
		return err
	}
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
	words := l10n.Msg("Antigravity background task tracking is unavailable; worker replacement is blocked: %s", cause.Error())
	message := words.English()
	if m.lastWarning == nil || *m.lastWarning != message {
		if err := RelayWriteValue(relay, func(guard *DurableRelay) error {
			_, err := guard.RecordObservation(core.RelayWarningOf(words))
			return err
		}); err != nil {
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
		id := RelayReadValue(relay, func(guard *DurableRelay) *string { return guard.OperationalState().NativeSessionID })
		if id != nil {
			return monitor.attach(ctx, *id, relay)
		}
		return nil
	case core.RuntimeEventHarnessRestarting, core.RuntimeEventContextClearing:
		monitor.detach()
		return RelayWriteValue(relay, func(guard *DurableRelay) error { return guard.resetAntigravityState() })
	case core.RuntimeEventPromptFinished:
		return monitor.refresh(ctx, relay, true)
	default:
	}
	return nil
}
