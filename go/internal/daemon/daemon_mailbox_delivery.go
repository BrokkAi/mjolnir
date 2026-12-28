// Port of mj-daemon/src/daemon/mailbox_delivery.rs.

// Single daemon owner for durable mailbox delivery to relay workers.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const pendingBatchPerSession int = 256

const sessionConcurrency int = 8

const deliveryTimeout time.Duration = 15 * time.Second

const workerSweep time.Duration = 5 * time.Second

// parentRetryCeiling is the longest wait between attempts at reconciling one
// parent's reports. It is the ceiling the session manager gives its reconnects
// to the same workers (sessionruntime.reconnectBackoffCeiling).
const parentRetryCeiling time.Duration = 30 * time.Second

type reportTarget struct {
	full     bool
	children map[string]struct{}
}
type reportTargets map[string]reportTarget

func (targets reportTargets) addFull(parent string) {
	if parent != "" {
		targets[parent] = reportTarget{full: true}
	}
}
func (targets reportTargets) addChild(parent, child string) {
	if parent == "" || child == "" {
		return
	}
	target := targets[parent]
	if target.full {
		return
	}
	if target.children == nil {
		target.children = make(map[string]struct{})
	}
	target.children[child] = struct{}{}
	targets[parent] = target
}

type reportRetryKey struct{ parent, child string }

// mailboxReconcileWake coalesces durable and memory-owned report inputs.
// Its mutex is a leaf: no other lock is taken and no callback runs under it.
type mailboxReconcileWake struct {
	mu                   sync.Mutex
	ch                   chan struct{}
	questions, unchecked bool
	parents              reportTargets
	startupAt            time.Time
	retryQuestionsAt     time.Time
	retryUncheckedAt     time.Time
	retryParents         map[reportRetryKey]time.Time
	// parentFailures counts each parent's consecutive failed reconciles. The
	// wake owns the retry deadlines, so it owns how far apart they are.
	parentFailures map[string]uint32
}

// parentBackoff counts one more failed reconcile of parent's reports and
// returns how long to wait before the next attempt.
func (w *mailboxReconcileWake) parentBackoff(parent string) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.parentFailures == nil {
		w.parentFailures = make(map[string]uint32)
	}
	w.parentFailures[parent] = saturatingIncrement(w.parentFailures[parent])
	return core.BackoffDelay(workerSweep, parentRetryCeiling, w.parentFailures[parent])
}

// parentReconciled ends parent's run of failed reconciles.
func (w *mailboxReconcileWake) parentReconciled(parent string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.parentFailures, parent)
}

func normalizeDeadline(at time.Time) time.Time {
	if at.IsZero() {
		return time.Unix(0, 1)
	}
	return at
}

func earlierDeadline(current, candidate time.Time) time.Time {
	if candidate.IsZero() {
		return current
	}
	if current.IsZero() || candidate.Before(current) {
		return candidate
	}
	return current
}

func (w *mailboxReconcileWake) nextDeadlineLocked() (time.Time, bool) {
	earliest := earlierDeadline(earlierDeadline(w.startupAt, w.retryQuestionsAt), w.retryUncheckedAt)
	for _, at := range w.retryParents {
		earliest = earlierDeadline(earliest, at)
	}
	return earliest, !earliest.IsZero()
}

func (w *mailboxReconcileWake) channelLocked() chan struct{} {
	if w.ch == nil {
		w.ch = make(chan struct{}, 1)
	}
	return w.ch
}
func (w *mailboxReconcileWake) notifyChannel() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.channelLocked()
}
func (w *mailboxReconcileWake) signalLocked() {
	select {
	case w.channelLocked() <- struct{}{}:
	default:
	}
}
func (w *mailboxReconcileWake) wakeQuestions() {
	w.mu.Lock()
	w.questions = true
	w.signalLocked()
	w.mu.Unlock()
}
func (w *mailboxReconcileWake) wakeUnchecked() {
	w.mu.Lock()
	w.unchecked = true
	w.signalLocked()
	w.mu.Unlock()
}
func (w *mailboxReconcileWake) wakeParents(ids ...string) {
	if len(ids) == 0 {
		return
	}
	w.mu.Lock()
	if w.parents == nil {
		w.parents = make(reportTargets)
	}
	for _, id := range ids {
		if id != "" {
			w.parents.addFull(id)
		}
	}
	w.signalLocked()
	w.mu.Unlock()
}
func (w *mailboxReconcileWake) scheduleRetryAt(at time.Time, questions, unchecked bool, parents ...string) {
	at = normalizeDeadline(at)
	w.mu.Lock()
	prev, hadPrev := w.nextDeadlineLocked()
	if questions {
		w.retryQuestionsAt = earlierDeadline(w.retryQuestionsAt, at)
	}
	if unchecked {
		w.retryUncheckedAt = earlierDeadline(w.retryUncheckedAt, at)
	}
	for _, id := range parents {
		if id == "" {
			continue
		}
		if w.retryParents == nil {
			w.retryParents = make(map[reportRetryKey]time.Time)
		}
		key := reportRetryKey{parent: id}
		w.retryParents[key] = earlierDeadline(w.retryParents[key], at)
	}
	if next, hasNext := w.nextDeadlineLocked(); hasNext && (!hadPrev || next.Before(prev)) {
		w.signalLocked()
	}
	w.mu.Unlock()
}
func (w *mailboxReconcileWake) scheduleRetry(after time.Duration, questions, unchecked bool, parents ...string) {
	w.scheduleRetryAt(time.Now().Add(after), questions, unchecked, parents...)
}
func (w *mailboxReconcileWake) scheduleStartupRetry(after time.Duration) {
	at := normalizeDeadline(time.Now().Add(after))
	w.mu.Lock()
	prev, hadPrev := w.nextDeadlineLocked()
	w.startupAt = earlierDeadline(w.startupAt, at)
	if next, hasNext := w.nextDeadlineLocked(); hasNext && (!hadPrev || next.Before(prev)) {
		w.signalLocked()
	}
	w.mu.Unlock()
}
func (w *mailboxReconcileWake) nextDeadline() (time.Time, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nextDeadlineLocked()
}
func (w *mailboxReconcileWake) drainScopes(now time.Time) (bool, bool, reportTargets, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	startup := !w.startupAt.IsZero() && !now.Before(w.startupAt)
	if startup {
		w.startupAt = time.Time{}
	}
	if !w.retryQuestionsAt.IsZero() && !now.Before(w.retryQuestionsAt) {
		w.questions = true
	}
	if w.questions {
		w.retryQuestionsAt = time.Time{}
	}
	if !w.retryUncheckedAt.IsZero() && !now.Before(w.retryUncheckedAt) {
		w.unchecked = true
	}
	if w.unchecked {
		w.retryUncheckedAt = time.Time{}
	}
	for key, at := range w.retryParents {
		if !now.Before(at) {
			if w.parents == nil {
				w.parents = make(reportTargets)
			}
			if key.child == "" {
				w.parents.addFull(key.parent)
			} else {
				w.parents.addChild(key.parent, key.child)
			}
			delete(w.retryParents, key)
		}
	}
	if len(w.retryParents) == 0 {
		w.retryParents = nil
	}
	questions, unchecked := w.questions, w.unchecked
	parents := w.parents
	w.questions, w.unchecked, w.parents = false, false, nil
	return questions, unchecked, parents, startup
}

func (w *mailboxReconcileWake) wakeChild(parent, child string) {
	w.mu.Lock()
	if w.parents == nil {
		w.parents = make(reportTargets)
	}
	w.parents.addChild(parent, child)
	w.signalLocked()
	w.mu.Unlock()
}
func (w *mailboxReconcileWake) scheduleChildAt(at time.Time, parent, child string) {
	if parent == "" || child == "" {
		return
	}
	w.mu.Lock()
	prev, hadPrev := w.nextDeadlineLocked()
	if w.retryParents == nil {
		w.retryParents = make(map[reportRetryKey]time.Time)
	}
	key := reportRetryKey{parent, child}
	w.retryParents[key] = earlierDeadline(w.retryParents[key], normalizeDeadline(at))
	if next, ok := w.nextDeadlineLocked(); ok && (!hadPrev || next.Before(prev)) {
		w.signalLocked()
	}
	w.mu.Unlock()
}

func (r *RuntimeState) wakeMailboxSessionLocked(owner *runtimeStateOwner, id string) {
	if _, ok := owner.indexes.reportParents.Get(id); ok {
		r.mailboxWake.wakeParents(id)
	}
	if relation := owner.controller().State.Subagents.GetShared(id); relation != nil {
		r.mailboxWake.wakeChild(relation.ParentSessionID, id)
	}
}

func (r *RuntimeState) wakeMailboxChildParent(id string) {
	if r == nil || r.ownerField == nil {
		return
	}
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		r.wakeMailboxSessionLocked(owner, id)
		return struct{}{}
	})
}

func (r *RuntimeState) ScheduleMailboxRecheck(at time.Time, parent, child string) {
	if r != nil {
		r.mailboxWake.scheduleChildAt(at, parent, child)
	}
}

// What delivery asks of the daemon besides the session manager: a session's
// durable record, and a parked child started again. Rust passes the whole
// `ExportRuntime`; the two methods are all the delivery reads, so a test
// fake is two methods, and the daemon's runtime satisfies it before the
// rest of that trait is complete.
type mailboxRecipients interface {
	SessionRecord(sessionID string) (core.SessionRecord, bool)
	// ChildParkSnapshot is the recipient's record, whether it is parked or
	// parking, and whether a close is requested, read together.
	ChildParkSnapshot(sessionID string) (core.SessionRecord, core.ChildLife, bool, bool)
	UnparkSession(ctx context.Context, sessionID string) error
}

type mailboxWakeBackoff struct {
	next     time.Time
	failures uint32
	// unreadable: the last wake could not use this daemon's store.
	unreadable bool
}

type mailboxWakeRunner struct {
	ctx      context.Context
	now      func() time.Time
	mu       sync.Mutex
	inFlight map[string]struct{}
	backoff  map[string]mailboxWakeBackoff
	ready    map[string]struct{}
	wg       sync.WaitGroup
}

func newMailboxWakeRunner(ctx context.Context, now func() time.Time) *mailboxWakeRunner {
	return &mailboxWakeRunner{
		ctx:      ctx,
		now:      now,
		inFlight: make(map[string]struct{}),
		backoff:  make(map[string]mailboxWakeBackoff),
		ready:    make(map[string]struct{}),
	}
}

func (w *mailboxWakeRunner) schedule(sessionID string, state mailboxRecipients) (string, bool) {
	w.mu.Lock()
	if _, ok := w.inFlight[sessionID]; ok {
		w.mu.Unlock()
		return "recipient wake is already in progress", false
	}
	if b, ok := w.backoff[sessionID]; ok && w.now().Before(b.next) {
		w.mu.Unlock()
		return "recipient wake is backing off after failure", false
	}
	delete(w.ready, sessionID)
	w.inFlight[sessionID] = struct{}{}
	w.wg.Add(1)
	w.mu.Unlock()
	go func() {
		defer w.wg.Done()
		notify := false
		defer func() {
			w.mu.Lock()
			delete(w.inFlight, sessionID)
			w.mu.Unlock()
			if notify {
				store.NotifyMailboxDeliveryTargetChanged(sessionID)
			}
		}()
		err := state.UnparkSession(w.ctx, sessionID)
		if w.ctx.Err() != nil {
			return
		}
		_, life, _, found := state.ChildParkSnapshot(sessionID)
		done := err == nil || !found || !life.WantsWake()
		w.mu.Lock()
		if done {
			delete(w.backoff, sessionID)
			w.ready[sessionID] = struct{}{}
		} else if w.ctx.Err() == nil {
			b := w.backoff[sessionID]
			b.failures++
			b.next = w.now().Add(core.BackoffDelay(workerSweep, parentRetryCeiling, b.failures))
			// The wake itself reports every other failure.
			level, unreadable := slog.LevelDebug, store.IsLocalFailure(err)
			if unreadable && !b.unreadable {
				level = slog.LevelWarn
			}
			b.unreadable = unreadable
			w.backoff[sessionID] = b
			slog.Log(w.ctx, level, "mailbox recipient wake failed; retrying", "session_id", sessionID, "next_retry_at", b.next, "error", err)
		}
		w.mu.Unlock()
		notify = done
	}()
	return "waking recipient session", true
}

func (w *mailboxWakeRunner) takeReady(sessionID string) bool {
	w.mu.Lock()
	_, ok := w.ready[sessionID]
	if ok {
		delete(w.ready, sessionID)
	}
	w.mu.Unlock()
	return ok
}

func (w *mailboxWakeRunner) clearBackoff(sessionID string) {
	w.mu.Lock()
	delete(w.backoff, sessionID)
	w.mu.Unlock()
}

func (w *mailboxWakeRunner) prune(targets []string, bySession map[string][]store.MailboxOutboxEntry) {
	w.mu.Lock()
	defer w.mu.Unlock()
	prune := func(id string) {
		if _, pending := bySession[id]; !pending {
			if _, active := w.inFlight[id]; !active {
				delete(w.backoff, id)
				delete(w.ready, id)
			}
		}
	}
	if targets == nil {
		for id := range w.backoff {
			prune(id)
		}
		for id := range w.ready {
			prune(id)
		}
	} else {
		for _, id := range targets {
			prune(id)
		}
	}
}

func (w *mailboxWakeRunner) wait() { w.wg.Wait() }

// The reason each event is waiting. This only keeps a held event from being
// logged on every sweep; a new daemon logs each waiting event once more.
type waitingNotice struct {
	sessionID string
	eventKey  string
}

func waitingNotices() *async.Mutex[map[waitingNotice]string] {
	return waitingNoticesNotices()
}

// Nested in `waiting_notices` in Rust.
var waitingNoticesNotices = sync.OnceValue(func() *async.Mutex[map[waitingNotice]string] {
	return async.NewMutex(map[waitingNotice]string{})
})

func waitedMs(createdAtMs uint64) int64 {
	created := int64(math.MaxInt64)
	if createdAtMs <= math.MaxInt64 {
		created = int64(createdAtMs)
	}
	return core.SaturatingSubInt64(core.EpochMillis(), created)
}

// Log when a session's delivery starts waiting on an event or the reason
// changes. The outbox retries every few seconds, so repeating an unchanged
// reason would bury the log.
func noteWaiting(sessionID string, eventKey string, createdAtMs uint64, reason string, errorArg *string) {
	notice := waitingNotice{sessionID: sessionID, eventKey: eventKey}
	notices := waitingNotices().Lock()
	if current, ok := (*notices)[notice]; ok && current == reason {
		waitingNotices().Unlock()
		return
	}
	(*notices)[notice] = reason
	waitingNotices().Unlock()
	waited := waitedMs(createdAtMs)
	if errorArg != nil {
		slog.Info("mailbox event is waiting for delivery",
			"session_id", sessionID,
			"event_key", eventKey,
			"reason", reason,
			"error", *errorArg,
			"waited_ms", waited,
		)
		return
	}
	slog.Info("mailbox event is waiting for delivery",
		"session_id", sessionID,
		"event_key", eventKey,
		"reason", reason,
		"waited_ms", waited,
	)
}

// Forget a session's waiting notice once its event leaves the outbox, and
// say how long an event that had been logged as waiting was held.
func noteSettled(sessionID string, eventKey string, createdAtMs uint64, outcome string) {
	notice := waitingNotice{sessionID: sessionID, eventKey: eventKey}
	notices := waitingNotices().Lock()
	if _, ok := (*notices)[notice]; !ok {
		waitingNotices().Unlock()
		return
	}
	delete(*notices, notice)
	waitingNotices().Unlock()
	slog.Info("mailbox event stopped waiting",
		"session_id", sessionID,
		"event_key", eventKey,
		"outcome", outcome,
		"waited_ms", waitedMs(createdAtMs),
	)
}

// waitingNoticeSessions snapshots the sessions whose notices this delivery
// pass may prune: every session for a full sweep, or only the queried targets
// for a targeted pass.
func waitingNoticeSessions(queriedTargets []string) []string {
	notices := waitingNotices().Lock()
	defer waitingNotices().Unlock()
	if len(*notices) == 0 {
		return nil
	}
	var queried map[string]bool
	if queriedTargets != nil {
		queried = make(map[string]bool, len(queriedTargets))
		for _, sessionID := range queriedTargets {
			queried[sessionID] = true
		}
	}
	seen := make(map[string]struct{})
	var sessions []string
	for notice := range *notices {
		if queried != nil && !queried[notice.sessionID] {
			continue
		}
		if _, ok := seen[notice.sessionID]; ok {
			continue
		}
		seen[notice.sessionID] = struct{}{}
		sessions = append(sessions, notice.sessionID)
	}
	slices.Sort(sessions)
	return sessions
}

// Drop notices for sessions with nothing left in the outbox, such as after a
// `/clear` discarded their events or destruction. An event missing from a
// capped or filtered delivery batch is still pending, so its notice stays
// until the event settles or the session has no pending entries at all.
func retainWaitingNotices(checkedSessions []string, pendingSessions map[string]struct{}) {
	notices := waitingNotices().Lock()
	defer waitingNotices().Unlock()
	if len(checkedSessions) == 0 {
		return
	}
	checked := make(map[string]struct{}, len(checkedSessions))
	for _, sessionID := range checkedSessions {
		checked[sessionID] = struct{}{}
	}
	for notice := range *notices {
		if _, ok := checked[notice.sessionID]; !ok {
			continue
		}
		if _, pending := pendingSessions[notice.sessionID]; !pending {
			delete(*notices, notice)
		}
	}
}

// sweepInterval is tokio's `Interval` with `MissedTickBehavior::Delay`: the
// first tick is due at once, and a tick that fires late (more than 5 ms after
// its deadline) schedules the next one a full period after it fired, so
// missed sweeps coalesce instead of replaying.
type sweepInterval struct {
	period   time.Duration
	deadline time.Time
}

func newSweepInterval(period time.Duration) *sweepInterval {
	return &sweepInterval{period: period, deadline: time.Now()}
}

// fired records that the tick due at the deadline completed.
func (s *sweepInterval) fired() {
	now := time.Now()
	if now.After(s.deadline.Add(5 * time.Millisecond)) {
		s.deadline = now.Add(s.period)
	} else {
		s.deadline = s.deadline.Add(s.period)
	}
}

// Retry durable events when they are enqueued and periodically after workers
// attach. This service holds no upgrade admission: every accepted command has
// a stable id and stays pending until the worker acknowledges it.
func mailboxDeliveryRun(ctx context.Context, state *RuntimeState, sessions sessionruntime.SessionManagerControl, stop context.Context) error {
	wakeCtx, wakeCancel := context.WithCancel(ctx)
	stopWake := context.AfterFunc(stop, wakeCancel)
	wakes := newMailboxWakeRunner(wakeCtx, time.Now)
	defer wakes.wait()
	defer wakeCancel()
	defer stopWake()
	retries := map[string]core.RecipientDelivery{}
	sweep := newSweepInterval(workerSweep)
	_ = store.DrainChangedMailboxTargets()
	_, _ = store.DrainMailboxDeliveryWake()
	_ = store.DrainSubagentQuestionsChanged()
	startup := func() {
		err := reconcileDurableState(ctx, state, stop)
		if err != nil && ctx.Err() == nil && stop.Err() == nil {
			slog.Warn("mailbox startup reconciliation failed; retrying", "error", errorChainText(err))
			state.mailboxWake.scheduleStartupRetry(workerSweep)
		}
	}
	startup()
	lastProcessErr := processPending(ctx, state, sessions, stop, retries, nil, true, wakes)
	if lastProcessErr != nil {
		slog.Warn("mailbox outbox sweep failed; pending rows remain durable", "error", lastProcessErr)
	}
	deliveryArmed := false

	retirementCtx, cancelRetirements := context.WithCancel(ctx)
	stopRetirements := context.AfterFunc(stop, cancelRetirements)
	defer stopRetirements()
	defer cancelRetirements()
	retirements := &finishedKeyRetirements{
		inFlight: map[string]struct{}{},
		panicked: map[string]*core.RelayOperationalState{},
	}
	retirementTicker := time.NewTicker(workerSweep)
	defer retirementTicker.Stop()
	retireSettledFinishedKeys(retirementCtx, state, sessions, retirements)
	for {
		if stop.Err() != nil || ctx.Err() != nil {
			return nil
		}
		needDelivery := len(retries) > 0 || lastProcessErr != nil
		if needDelivery && !deliveryArmed {
			sweep.deadline = time.Now().Add(workerSweep)
		}
		deliveryArmed = needDelivery
		var deliveryTimer, reconcileTimer *time.Timer
		var deliveryC, reconcileC <-chan time.Time
		if deliveryArmed {
			deliveryTimer = time.NewTimer(max(time.Until(sweep.deadline), 0))
			deliveryC = deliveryTimer.C
		}
		if at, ok := state.mailboxWake.nextDeadline(); ok {
			reconcileTimer = time.NewTimer(max(time.Until(at), 0))
			reconcileC = reconcileTimer.C
		}
		delivery, outbox, maintenance := false, false, false
		select {
		case <-stop.Done():
		case <-ctx.Done():
		case <-store.OutboxNotify():
			outbox = true
		case <-state.mailboxWake.notifyChannel():
		case <-reconcileC:
		case <-deliveryC:
			delivery = true
		case <-retirementTicker.C:
			maintenance = true
		}
		if deliveryTimer != nil {
			deliveryTimer.Stop()
		}
		if reconcileTimer != nil {
			reconcileTimer.Stop()
		}
		if stop.Err() != nil || ctx.Err() != nil {
			return nil
		}

		var changedTargets []string
		var deliveryTargets []string
		fullDelivery := false
		if outbox {
			changedTargets = store.DrainChangedMailboxTargets()
			deliveryTargets, fullDelivery = store.DrainMailboxDeliveryWake()
			if store.DrainSubagentQuestionsChanged() {
				state.mailboxWake.wakeQuestions()
			}
		}
		questions, unchecked, parents, retryStartup := state.mailboxWake.drainScopes(time.Now())
		if retryStartup {
			startup()
		}
		if questions {
			if err := reconcileSubagentQuestions(ctx); err != nil && ctx.Err() == nil && stop.Err() == nil {
				slog.Warn("child question reconciliation failed", "error", err)
				state.mailboxWake.scheduleRetry(workerSweep, true, false)
			}
		}
		if unchecked {
			changed, workErr, taskErr := mailboxBlocking(ctx, store.UncheckedSubagentReportParents)
			if err := errors.Join(workErr, taskErr); err != nil && ctx.Err() == nil && stop.Err() == nil {
				slog.Warn("report reconciliation listing failed", "error", err)
				state.mailboxWake.scheduleRetry(workerSweep, false, true)
			} else {
				if parents == nil {
					parents = make(reportTargets)
				}
				for _, parent := range changed {
					parents.addFull(parent)
				}
			}
		}
		parents = addChangedMailboxReportTargets(state, parents, changedTargets)
		reconcileMailboxParents(ctx, state, stop, parents)
		if delivery {
			sweep.fired()
		}
		if queryTargets, runFull, shouldRun := nextDeliveryQuery(delivery, fullDelivery, lastProcessErr != nil, deliveryTargets, retries); shouldRun {
			if err := processPending(ctx, state, sessions, stop, retries, queryTargets, delivery, wakes); err != nil {
				lastProcessErr = err
				slog.Warn("mailbox outbox sweep failed; pending rows remain durable", "error", err)
			} else if runFull {
				lastProcessErr = nil
			}
		}
		// Retirement only frees memory; the periodic sweep is soon enough,
		// and publication wakes from unrelated sessions must not drive it.
		if maintenance {
			retireSettledFinishedKeys(retirementCtx, state, sessions, retirements)
		}
	}
}

// nextDeliveryQuery keeps routine retry timer ticks scoped to recipients with
// retained retries, reserving the unscoped scan for global wakes and recovery
// after a failed read.
func nextDeliveryQuery(delivery, fullWake, hadErr bool, wakeTargets []string, retries map[string]core.RecipientDelivery) ([]string, bool, bool) {
	if fullWake || (delivery && hadErr) {
		return nil, true, true
	}
	targets := slices.Clone(wakeTargets)
	if delivery {
		for sessionID := range retries {
			targets = append(targets, sessionID)
		}
	}
	if len(targets) == 0 {
		return nil, false, false
	}
	return slices.Compact(slices.Sorted(slices.Values(targets))), false, true
}

func reconcileMailboxParents(ctx context.Context, state *RuntimeState, stop context.Context, parents reportTargets) {
	for _, parent := range slices.Sorted(maps.Keys(parents)) {
		target := parents[parent]
		if stop.Err() != nil {
			return
		}
		var err error
		if target.full {
			err = state.reconcileParentReports(ctx, parent)
		} else {
			if backend := state.quotaReportBackend(); backend != nil {
				_, err = backend.reconcileChildrenScope(ctx, parent, true, slices.Collect(maps.Keys(target.children))...)
			}
		}
		if err != nil {
			var connecting *delegationQueueConnecting
			if !errors.As(err, &connecting) {
				delay := state.mailboxWake.parentBackoff(parent)
				slog.Warn("parent report reconciliation failed; retrying with backoff",
					"parent_session_id", parent, "error", errorChainText(err), "retry_in_seconds", uint64(delay/time.Second))
				if target.full {
					state.mailboxWake.scheduleRetry(delay, false, false, parent)
				} else {
					for child := range target.children {
						state.mailboxWake.scheduleChildAt(time.Now().Add(delay), parent, child)
					}
				}
			}
		} else {
			state.mailboxWake.parentReconciled(parent)
		}
	}
}

// Mailbox and report-source notifications name the session whose own rows
// changed. Report reconciliation reads a child's rows (and, for an orchestrator
// child, its children and pending sub-agent reports), so a parent's own inbox
// or turn updates never require rechecking all of its children; close-hold and
// worker delegation-queue changes wake the parent directly.
func addChangedMailboxReportTargets(state *RuntimeState, parents reportTargets, targets []string) reportTargets {
	if len(targets) == 0 || state == nil || state.ownerField == nil {
		return parents
	}
	committed, _ := store.WriterCommittedState()
	return withOwner(state, func(owner *runtimeStateOwner) reportTargets {
		subagents := owner.controller().State.Subagents
		if committed != nil {
			subagents = committed.State.Subagents
		}
		for _, id := range targets {
			if relation := subagents.GetShared(id); relation != nil {
				if parents == nil {
					parents = make(reportTargets)
				}
				parents.addChild(relation.ParentSessionID, id)
				if grandparent := subagents.GetShared(relation.ParentSessionID); grandparent != nil {
					parents.addChild(grandparent.ParentSessionID, relation.ParentSessionID)
				}
			}
		}
		return parents
	})
}

// mailboxBlocking runs work on a blocking task. The first error is the work's
// own; the second is a task that panicked or was abandoned, which Rust reports
// with the task's context before it unwraps the work's result.
func mailboxBlocking[T any](ctx context.Context, work func() (T, error)) (T, error, error) {
	type outcome struct {
		value T
		err   error
	}
	result, joinErr := core.SpawnBlocking(func() outcome {
		value, err := work()
		return outcome{value: value, err: err}
	}).Join(ctx)
	return result.value, result.err, joinErr
}

func reconcileSubagentQuestions(ctx context.Context) error {
	var errs []error
	prunedStoppedChildren, workErr, taskErr := mailboxBlocking(ctx, store.PrunePendingMessagesForStoppedChildren)
	if taskErr != nil {
		errs = append(errs, fmt.Errorf("stopped child message cleanup task failed: %w", taskErr))
	} else if workErr != nil {
		errs = append(errs, workErr)
	} else if prunedStoppedChildren > 0 {
		slog.Info("removed pending mailbox messages for stopped children", "count", prunedStoppedChildren)
	}
	prunedStaleQuestions, workErr, taskErr := mailboxBlocking(ctx, store.PruneStaleSubagentQuestions)
	if taskErr != nil {
		errs = append(errs, fmt.Errorf("stale child question cleanup task failed: %w", taskErr))
	} else if workErr != nil {
		errs = append(errs, workErr)
	} else if prunedStaleQuestions > 0 {
		slog.Info("removed pending questions whose child can no longer receive an answer", "count", prunedStaleQuestions)
	}
	if _, workErr, taskErr := mailboxBlocking(ctx, store.ReconcilePendingSubagentQuestions); taskErr != nil {
		errs = append(errs, fmt.Errorf("child question reconciliation task failed: %w", taskErr))
	} else if workErr != nil {
		errs = append(errs, workErr)
	}
	return errors.Join(errs...)
}

func reconcileDurableState(ctx context.Context, state *RuntimeState, stop context.Context) error {
	if _, workErr, taskErr := mailboxBlocking(ctx, store.PrunePendingGithubNoticesForArchivedPrimaries); taskErr != nil {
		return fmt.Errorf("archived primary notice cleanup task failed: %w", taskErr)
	} else if workErr != nil {
		return workErr
	}
	if err := reconcileSubagentQuestions(ctx); err != nil {
		return err
	}
	// Rebuild reports left by the previous daemon before processing wakes.
	// A parent needs a look when a child's stored inputs changed since the
	// child was last checked, or when its own worker may hold a queue the
	// store does not show.
	changed, workErr, taskErr := mailboxBlocking(ctx, store.UncheckedSubagentReportParents)
	if taskErr != nil {
		return fmt.Errorf("unchecked sub-agent report listing task failed: %w", taskErr)
	}
	if workErr != nil {
		return workErr
	}
	parents := slices.Compact(slices.Sorted(slices.Values(append(changed, state.subagentReportLiveParentIDs()...))))
	for _, parent := range parents {
		if stop.Err() != nil {
			return nil
		}
		if err := state.reconcileParentReports(ctx, parent); err != nil {
			var connecting *delegationQueueConnecting
			if errors.As(err, &connecting) {
				slog.Debug("parent report reconciliation deferred while delegation queue connects", "parent_session_id", parent)
			} else {
				delay := state.mailboxWake.parentBackoff(parent)
				slog.Warn("parent report reconciliation failed; retrying with backoff",
					"parent_session_id", parent, "error", errorChainText(err), "retry_in_seconds", uint64(delay/time.Second))
				state.mailboxWake.scheduleRetry(delay, false, false, parent)
			}
		} else {
			state.mailboxWake.parentReconciled(parent)
		}
	}
	return nil
}

func processPending(ctx context.Context, state mailboxRecipients, sessions sessionruntime.SessionManagerControl, stop context.Context, retries map[string]core.RecipientDelivery, targets []string, sweep bool, wakes *mailboxWakeRunner) error {
	entries, workErr, taskErr := mailboxBlocking(ctx, func() ([]store.MailboxOutboxEntry, error) {
		if targets == nil {
			return store.DeliverableMailboxEvents(pendingBatchPerSession)
		}
		return store.DeliverableMailboxEventsForTargets(targets, pendingBatchPerSession)
	})
	if taskErr != nil {
		return fmt.Errorf("mailbox outbox read task failed: %w", taskErr)
	}
	if workErr != nil {
		return workErr
	}
	bySession := map[string][]store.MailboxOutboxEntry{}
	for _, entry := range entries {
		bySession[entry.TargetSessionID] = append(bySession[entry.TargetSessionID], entry)
	}
	// A BTreeMap visits its sessions in order.
	sessionIDs := make([]string, 0, len(bySession))
	for sessionID := range bySession {
		sessionIDs = append(sessionIDs, sessionID)
	}
	slices.Sort(sessionIDs)
	checkedWaitingSessions := waitingNoticeSessions(targets)
	pendingWaitingSessions := make(map[string]struct{}, len(bySession))
	for sessionID := range bySession {
		pendingWaitingSessions[sessionID] = struct{}{}
	}
	var unmatchedWaitingSessions []string
	for _, sessionID := range checkedWaitingSessions {
		if _, present := pendingWaitingSessions[sessionID]; !present {
			unmatchedWaitingSessions = append(unmatchedWaitingSessions, sessionID)
		}
	}
	if len(unmatchedWaitingSessions) > 0 {
		pending, workErr, taskErr := mailboxBlocking(ctx, func() (map[string]struct{}, error) {
			return store.MailboxSessionsWithPendingEvents(unmatchedWaitingSessions)
		})
		if taskErr != nil {
			return fmt.Errorf("mailbox pending-session read task failed: %w", taskErr)
		}
		if workErr != nil {
			return workErr
		}
		for sessionID := range pending {
			pendingWaitingSessions[sessionID] = struct{}{}
		}
	}
	retainWaitingNotices(checkedWaitingSessions, pendingWaitingSessions)
	if targets == nil {
		for sessionID := range retries {
			if _, pending := bySession[sessionID]; !pending {
				delete(retries, sessionID)
			}
		}
	} else {
		for _, sessionID := range targets {
			if _, pending := bySession[sessionID]; !pending {
				delete(retries, sessionID)
			}
		}
	}

	if wakes != nil {
		wakes.prune(targets, bySession)
	}

	type sessionDelivery struct {
		sessionID string
		machine   core.RecipientDelivery
		pending   *string
	}
	active := async.NewJoinSet[sessionDelivery]()
	next := 0
	var panicErr error
	for {
		for active.Len() < sessionConcurrency && next < len(sessionIDs) {
			sessionID := sessionIDs[next]
			events := bySession[sessionID]
			next++
			rows := make([]core.DeliveryRow, 0, len(events))
			for _, event := range events {
				rows = append(rows, core.DeliveryRow{Key: event.EventKey})
			}
			machine, retained := retries[sessionID]
			delete(retries, sessionID)
			if !retained {
				machine = core.DeliveryRecover(sessionID, rows)
			}
			core.DeliveryStep(&machine, core.DeliveryEventRefresh{Rows: rows})
			sessionSweep := sweep || (wakes != nil && wakes.takeReady(sessionID))
			if paced := core.DeliveryStep(&machine, core.DeliveryEventPace{Sweep: sessionSweep}); len(paced) == 1 {
				if _, deferred := paced[0].(core.DeliveryEffectDeferred); deferred {
					retries[sessionID] = machine
					continue
				}
			}
			active.Spawn(ctx, func(taskCtx context.Context) sessionDelivery {
				pending, hasPending := deliverSessionEventsWithWakeRunner(taskCtx, state, sessions, stop, sessionID, events, &machine, wakes)
				delivery := sessionDelivery{sessionID: sessionID, machine: machine}
				if hasPending {
					delivery.pending = &pending
				}
				return delivery
			})
		}
		if active.IsEmpty() {
			return panicErr
		}
		result, ok := active.JoinNext(stop)
		if !ok {
			if stop.Err() == nil {
				continue
			}
			active.AbortAll()
			for {
				aborted, joined := active.JoinNext(context.Background())
				if !joined {
					return nil
				}
				if aborted.Err != nil && !errors.Is(aborted.Err, async.ErrAborted) {
					slog.Warn("mailbox delivery task failed during shutdown", "error", aborted.Err)
				}
			}
		}
		if result.Err != nil {
			slog.Warn("mailbox delivery task panicked", "error", result.Err)
			panicErr = errors.Join(panicErr, result.Err)
			continue
		}
		if result.Value.pending != nil {
			retries[result.Value.sessionID] = result.Value.machine
		}
	}
}

// lastEffect is `Vec::pop` of the effects a delivery step answered.
func lastEffect(effects []core.DeliveryEffect) core.DeliveryEffect {
	if len(effects) == 0 {
		return nil
	}
	return effects[len(effects)-1]
}

func deliverSessionEventsWithMachine(ctx context.Context, state mailboxRecipients, sessions sessionruntime.SessionManagerControl, stop context.Context, sessionID string, events []store.MailboxOutboxEntry, machine *core.RecipientDelivery) (string, bool) {
	return deliverSessionEventsWithWakeRunner(ctx, state, sessions, stop, sessionID, events, machine, nil)
}

func deliverSessionEventsWithWakeRunner(ctx context.Context, state mailboxRecipients, sessions sessionruntime.SessionManagerControl, stop context.Context, sessionID string, events []store.MailboxOutboxEntry, machine *core.RecipientDelivery, wakes *mailboxWakeRunner) (string, bool) {
	for _, entry := range events {
		if stop.Err() != nil {
			return "", false
		}
		attemptID, err := core.NewCommandID("mailbox-attempt")
		if err != nil {
			slog.Warn("could not create mailbox attempt identifier", "session_id", sessionID, "event_key", entry.EventKey, "error", err)
			return entry.EventKey, true
		}
		prepared, ok := lastEffect(core.DeliveryStep(machine, core.DeliveryEventSweep{AttemptID: attemptID})).(core.DeliveryEffectPersistRow)
		if !ok {
			panic("delivery machine must prepare the next row")
		}
		begin, ok := prepared.Event.(core.RowEventBeginAttempt)
		if !ok {
			panic("delivery machine must prepare the next row")
		}
		commandID := begin.CommandID
		if prepared.Key != entry.EventKey {
			panic(fmt.Sprintf("the machine selected %s, not %s", prepared.Key, entry.EventKey))
		}
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(entry.EventJSON), &event); err != nil {
			// A row whose event cannot be decoded can never be delivered.
			// Persist a terminal failure before logging, so neither this
			// error nor the row is retried on every wake. The row keeps its
			// key and raw JSON for inspection.
			reason := "This queued mailbox event was unreadable and could not be delivered."
			persist, ok := lastEffect(core.DeliveryStep(machine, core.DeliveryEventAttemptResult{Result: core.AttemptResultFailed{Reason: reason}})).(core.DeliveryEffectPersistRow)
			if !ok {
				panic("invalid event failure must be persisted")
			}
			failed, ok := persist.Event.(core.RowEventFailed)
			if !ok {
				panic("invalid event failure must be persisted")
			}
			_, workErr, taskErr := mailboxBlocking(ctx, func() (struct{}, error) {
				return struct{}{}, store.MarkMailboxEventFailed(persist.Key, failed.Reason)
			})
			switch {
			case taskErr != nil:
				slog.Warn("mailbox invalid-event disposition task failed; event remains pending",
					"session_id", sessionID, "event_key", entry.EventKey, "error", taskErr)
				core.DeliveryStep(machine, core.DeliveryEventRowCommitFailed{})
				return entry.EventKey, true
			case workErr != nil:
				slog.Warn("failed to persist invalid mailbox event disposition; event remains pending",
					"session_id", sessionID, "event_key", entry.EventKey, "error", workErr)
				core.DeliveryStep(machine, core.DeliveryEventRowCommitFailed{})
				return entry.EventKey, true
			}
			core.DeliveryStep(machine, core.DeliveryEventRowCommitted{})
			slog.Error("mailbox outbox row contains an invalid event",
				"session_id", sessionID, "event_key", entry.EventKey, "error", err)
			continue
		}
		createdAtMs := event.CreatedAtMs
		delivery, deliveryErr := deliverMailboxEventWithWakeRunner(ctx, state, &sessions, sessionID, event, entry.Unpark, machine,
			struct {
				V0 string
				V1 string
			}{commandID, attemptID}, wakes)
		if deliveryErr != nil {
			text := errorChainText(deliveryErr)
			slog.Debug("mailbox delivery is pending and will retry with the same command id",
				"session_id", sessionID, "event_key", entry.EventKey, "command_id", commandID, "error", text)
			noteWaiting(sessionID, entry.EventKey, createdAtMs,
				"the delivery attempt did not finish; it will retry with the same command id", &text)
			wait, ok := lastEffect(core.DeliveryStep(machine, core.DeliveryEventAttemptResult{Result: core.AttemptResultRetry{}})).(core.DeliveryEffectWait)
			if !ok {
				panic("retry must wait")
			}
			return wait.Key, true
		}
		sweep, isSweep := delivery.(sweepDeliveryDelivery)
		if closed, isClosed := delivery.(sweepDeliveryClosed); isClosed {
			committed, err := commitClosedRefusal(ctx, machine, sessionID, closed.reason)
			switch {
			case err != nil:
				slog.Warn("closed recipient settlement failed; delivery will retry",
					"session_id", sessionID, "event_key", entry.EventKey, "error", errorChainText(err))
				return entry.EventKey, true
			case committed:
				noteSettled(sessionID, entry.EventKey, createdAtMs, "settled")
			default:
				noteWaiting(sessionID, entry.EventKey, createdAtMs, "recipient reopened; delivery will retry", nil)
				return entry.EventKey, true
			}
			continue
		}
		if !isSweep {
			panic(fmt.Sprintf("unknown sweep delivery %T", delivery))
		}
		switch outcome := sweep.value.(type) {
		case store.MailboxEventDeliveryAccepted:
			persist, ok := lastEffect(core.DeliveryStep(machine, core.DeliveryEventAttemptResult{Result: core.AttemptResultAccepted{Ordinal: outcome.Value}})).(core.DeliveryEffectPersistRow)
			if !ok {
				panic("accepted row requires a receipt")
			}
			accepted, ok := persist.Event.(core.RowEventAccepted)
			if !ok {
				panic("accepted row effect")
			}
			_, workErr, taskErr := mailboxBlocking(ctx, func() (struct{}, error) {
				return struct{}{}, store.MarkMailboxEventAcceptedForAttempt(persist.Key, accepted.CommandID, accepted.Ordinal, accepted.AttemptID)
			})
			switch {
			case taskErr != nil:
				slog.Warn("mailbox acknowledgement task failed; it will retry with the same command id",
					"session_id", sessionID, "event_key", entry.EventKey, "error", taskErr)
				core.DeliveryStep(machine, core.DeliveryEventRowCommitFailed{})
				return entry.EventKey, true
			case workErr != nil:
				slog.Warn("mailbox command was accepted but its outbox acknowledgement was not recorded; it will retry with the same command id",
					"session_id", sessionID, "event_key", entry.EventKey, "error", workErr)
				core.DeliveryStep(machine, core.DeliveryEventRowCommitFailed{})
				return entry.EventKey, true
			}
			core.DeliveryStep(machine, core.DeliveryEventRowCommitted{})
			noteSettled(sessionID, entry.EventKey, createdAtMs, "accepted")
		case store.MailboxEventDeliveryPending:
			noteWaiting(sessionID, entry.EventKey, createdAtMs, outcome.Value, nil)
			wait, ok := lastEffect(core.DeliveryStep(machine, core.DeliveryEventAttemptResult{Result: core.AttemptResultRetry{}})).(core.DeliveryEffectWait)
			if !ok {
				panic("retry must wait")
			}
			return wait.Key, true
		case store.MailboxEventDeliveryDiscarded:
			core.DeliveryStep(machine, core.DeliveryEventAttemptResult{Result: core.AttemptResultDiscarded{}})
			slog.Debug("mailbox event was discarded by /clear", "session_id", sessionID, "event_key", entry.EventKey)
			noteSettled(sessionID, entry.EventKey, createdAtMs, "discarded")
		case store.MailboxEventDeliveryFailed:
			persist, ok := lastEffect(core.DeliveryStep(machine, core.DeliveryEventAttemptResult{Result: core.AttemptResultFailed{Reason: outcome.Value}})).(core.DeliveryEffectPersistRow)
			if !ok {
				panic("failure must be persisted")
			}
			failed, ok := persist.Event.(core.RowEventFailed)
			if !ok {
				panic("failure effect")
			}
			_, workErr, taskErr := mailboxBlocking(ctx, func() (struct{}, error) {
				if failed.AttemptID != nil {
					return struct{}{}, store.MarkMailboxEventFailedForAttempt(persist.Key, failed.Reason, *failed.AttemptID)
				}
				return struct{}{}, store.MarkMailboxEventFailed(persist.Key, failed.Reason)
			})
			switch {
			case taskErr != nil:
				slog.Warn("mailbox failure persistence task failed; event remains pending",
					"session_id", sessionID, "event_key", entry.EventKey, "error", taskErr)
				core.DeliveryStep(machine, core.DeliveryEventRowCommitFailed{})
				return entry.EventKey, true
			case workErr != nil:
				slog.Warn("failed to persist mailbox delivery failure; event remains pending",
					"session_id", sessionID, "event_key", entry.EventKey, "error", workErr)
				core.DeliveryStep(machine, core.DeliveryEventRowCommitFailed{})
				return entry.EventKey, true
			}
			core.DeliveryStep(machine, core.DeliveryEventRowCommitted{})
			slog.Warn("mailbox delivery disposition was recorded",
				"session_id", sessionID, "event_key", entry.EventKey, "reason", outcome.Value)
			noteSettled(sessionID, entry.EventKey, createdAtMs, "settled")
		default:
			panic(fmt.Sprintf("unknown mailbox event delivery %T", sweep.value))
		}
	}
	return "", false
}

// commitClosedRefusal persists the refusal of a closed recipient, once the
// row still says the recipient is closed. It answers whether the row settled:
// false means the recipient reopened, and the delivery retries.
func commitClosedRefusal(ctx context.Context, machine *core.RecipientDelivery, sessionID string, reason string) (bool, error) {
	persist, ok := lastEffect(core.DeliveryStep(machine, core.DeliveryEventAttemptResult{Result: core.AttemptResultFailed{Reason: reason}})).(core.DeliveryEffectPersistRow)
	if !ok {
		panic("closed refusal must persist a row")
	}
	failed, ok := persist.Event.(core.RowEventFailed)
	if !ok {
		panic("closed refusal must persist a row")
	}
	settled, workErr, taskErr := mailboxBlocking(ctx, func() (bool, error) {
		return store.SettleMailboxEventIfClosed(sessionID, persist.Key, failed.Reason)
	})
	var err error
	switch {
	case taskErr != nil:
		err = fmt.Errorf("closed mailbox settlement task failed: %w", taskErr)
	case workErr != nil:
		err = workErr
	}
	if err == nil && settled {
		core.DeliveryStep(machine, core.DeliveryEventRowCommitted{})
	} else {
		core.DeliveryStep(machine, core.DeliveryEventRowCommitFailed{})
	}
	return settled && err == nil, err
}

// sweepDelivery is how one delivery attempt of a sweep ended: as the store
// reports it, or because the recipient is closed for good.
//
//sumtype:decl
type sweepDelivery interface{ isSweepDelivery() }

type sweepDeliveryDelivery struct{ value store.MailboxEventDelivery }

type sweepDeliveryClosed struct{ reason string }

func (sweepDeliveryDelivery) isSweepDelivery() {}
func (sweepDeliveryClosed) isSweepDelivery()   {}

func sweepOf(delivery store.MailboxEventDelivery) sweepDelivery {
	return sweepDeliveryDelivery{value: delivery}
}

// Rust notes: param 6 pattern `(command_id, attempt_id)`
func deliverMailboxEventWithMachine(ctx context.Context, state mailboxRecipients, sessions *sessionruntime.SessionManagerControl, sessionID string, event core.MailboxEvent, unparkParked bool, machine *core.RecipientDelivery, commandIDAttemptID struct {
	V0 string
	V1 string
}) (sweepDelivery, error) {
	return deliverMailboxEventWithWakeRunner(ctx, state, sessions, sessionID, event, unparkParked, machine, commandIDAttemptID, nil)
}

func deliverMailboxEventWithWakeRunner(ctx context.Context, state mailboxRecipients, sessions *sessionruntime.SessionManagerControl, sessionID string, event core.MailboxEvent, unparkParked bool, machine *core.RecipientDelivery, commandIDAttemptID struct {
	V0 string
	V1 string
}, wakes *mailboxWakeRunner) (sweepDelivery, error) {
	commandID, attemptID := commandIDAttemptID.V0, commandIDAttemptID.V1
	moving := false
	switch event.Body.(type) {
	case core.MailboxEventBodySessionMessage, core.MailboxEventBodyParentMessage:
		active, workErr, taskErr := mailboxBlocking(ctx, func() (bool, error) {
			operation, err := store.LoadMoveOperation(sessionID)
			if err != nil {
				return false, err
			}
			return operation != nil && operation.IsActive(), nil
		})
		if taskErr != nil {
			return nil, fmt.Errorf("move status check task failed: %w", taskErr)
		}
		if workErr != nil {
			return nil, workErr
		}
		moving = active
	default:
	}
	// Classified after the Move lookup, in one owner read, so a park that
	// finished meanwhile is not mistaken for a running child.
	record, life, _, known := state.ChildParkSnapshot(sessionID)
	if !known {
		return sweepOf(mailboxDeliveryPending("the daemon has no record of the session")), nil
	}
	if life == core.ChildLifeAutoSuspending {
		return sweepOf(mailboxDeliveryPending("the session is finishing idle auto-suspend")), nil
	}
	if wakes != nil && !life.WantsWake() {
		wakes.clearBackoff(sessionID)
	}
	observation := core.DeliveryEventRecipientObserved{
		Moving: moving,
		Parked: life.WantsWake(),
		Unpark: unparkParked,
	}
	var wake error
	observed := core.DeliveryStep(machine, observation)
	if len(observed) != 1 {
		panic("recipient observation has one effect")
	}
	switch observed[0].(type) {
	case core.DeliveryEffectHoldMoving:
		return sweepOf(mailboxDeliveryPending("the session is moving")), nil
	case core.DeliveryEffectHoldParked:
		return sweepOf(mailboxDeliveryPending("the session is parked")), nil
	case core.DeliveryEffectUnpark:
		if wakes != nil {
			reason, _ := wakes.schedule(sessionID, state)
			return sweepOf(mailboxDeliveryPending(reason)), nil
		}
		wake = state.UnparkSession(ctx, sessionID)
		refreshed, found := state.SessionRecord(sessionID)
		if !found {
			return sweepOf(mailboxDeliveryPending("the daemon has no record of the session")), nil
		}
		record = refreshed
	case core.DeliveryEffectProceed:
	case core.DeliveryEffectSubmit, core.DeliveryEffectPersistRow, core.DeliveryEffectWait, core.DeliveryEffectReady,
		core.DeliveryEffectDeferred, core.DeliveryEffectHold, core.DeliveryEffectRefuse:
		panic("recipient observation has one effect")
	}
	snapshot, workErr, taskErr := mailboxBlocking(ctx, func() (store.ActorSubmissionSnapshot, error) {
		return store.ActorSubmissionCheck(sessionID, nil)
	})
	if taskErr != nil {
		return nil, fmt.Errorf("recipient disposition check task failed: %w", taskErr)
	}
	if workErr != nil {
		return nil, workErr
	}
	if wake != nil {
		effectiveRecord := record
		if snapshot.State != nil {
			effectiveRecord.State = *snapshot.State
		}
		if core.IsAutoSuspendedChild(&effectiveRecord, snapshot.CloseKind, snapshot.AutoSuspended) {
			return nil, wake
		}
	}
	var disposition core.RecipientDisposition
	if snapshot.State != nil {
		disposition = core.RecipientDispositionOf(snapshot.State, snapshot.CloseKind, nil, snapshot.Archived, snapshot.IsSubagent, snapshot.ResumeWithParent)
	} else {
		current := record.State
		disposition = core.RecipientDispositionOf(&current, nil, nil, record.Archived, false, false)
	}
	effectiveState := record.State
	if snapshot.State != nil {
		effectiveState = *snapshot.State
	}
	var detail string
	if effectiveState == core.SessionStateError || effectiveState == core.SessionStateStartupCleanup {
		cause := "Child startup failed"
		if record.LastError != nil {
			cause = *record.LastError
		}
		detail = cause
		if _, parentMessage := event.Body.(core.MailboxEventBodyParentMessage); parentMessage {
			version := record.UpdatedAt
			if effectiveState == core.SessionStateError && record.State != effectiveState {
				durable, workErr, taskErr := mailboxBlocking(ctx, func() (*core.SessionRecord, error) {
					return store.ReadDurableSessionRecord(record.ID)
				})
				if taskErr != nil {
					return nil, fmt.Errorf("load durable recipient version failed: %w", taskErr)
				}
				if workErr != nil {
					return nil, workErr
				}
				if durable != nil {
					version = durable.UpdatedAt
				}
			}
			guidance, err := childFailureGuidance(ctx, effectiveState, record.ID, version)
			if err != nil {
				return nil, err
			}
			detail = fmt.Sprintf("%s. %s", cause, guidance)
		}
	} else {
		detail = "recipient closed before delivery was confirmed"
	}
	// As in store.DeliverableMailboxEvents: other mail to a top-level session
	// waits, because the session can still be resumed.
	refuseClosed := unparkParked && snapshot.IsSubagent
	switch event.Body.(type) {
	case core.MailboxEventBodyParentMessage, core.MailboxEventBodySessionMessage:
		refuseClosed = true
	default:
	}
	readiness := core.DeliveryStep(machine, core.DeliveryEventRecipientReady{
		State:        effectiveState,
		Disposition:  disposition,
		RefuseClosed: refuseClosed,
		Failure:      detail,
	})
	if len(readiness) == 1 {
		if refuse, ok := readiness[0].(core.DeliveryEffectRefuse); ok {
			return sweepDeliveryClosed{reason: refuse.Reason}, nil
		}
	}
	if wake != nil {
		return nil, wake
	}
	if len(readiness) != 1 {
		panic("recipient readiness has one effect")
	}
	switch effect := readiness[0].(type) {
	case core.DeliveryEffectHold:
		return sweepOf(store.MailboxEventDeliveryPending{Value: effect.Reason}), nil
	case core.DeliveryEffectProceed:
	case core.DeliveryEffectSubmit, core.DeliveryEffectPersistRow, core.DeliveryEffectWait, core.DeliveryEffectReady,
		core.DeliveryEffectDeferred, core.DeliveryEffectRefuse, core.DeliveryEffectHoldMoving, core.DeliveryEffectHoldParked,
		core.DeliveryEffectUnpark:
		panic("recipient readiness has one effect")
	}

	handle, err := sessions.FindSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if handle == nil {
		return sweepOf(mailboxDeliveryPending("the session manager does not hold the session")), nil
	}
	view := handle.View.Borrow()
	protocol := store.PublishedWorkerRelayProtocol(view.Snapshot)
	var protocolError *string
	switch event.Body.(type) {
	case core.MailboxEventBodyParentMessage:
		if text, found := store.TrustedParentMessageProtocolError(protocol); found {
			protocolError = &text
		}
	case core.MailboxEventBodySessionMessage:
		if text, found := store.SessionMessageProtocolError(protocol); found {
			protocolError = &text
		}
	default:
	}
	quotaCommand, quota := core.QuotaPromptID(sessionID, event.Key)
	workerObserved := core.DeliveryStep(machine, core.DeliveryEventWorkerObserved{
		Connected:     view.Connected,
		Protocol:      protocol,
		ProtocolError: protocolError,
		Quota:         quota,
	})
	if len(workerObserved) != 1 {
		panic("worker observation has one effect")
	}
	switch effect := workerObserved[0].(type) {
	case core.DeliveryEffectRefuse:
		return sweepOf(store.MailboxEventDeliveryFailed{Value: effect.Reason}), nil
	case core.DeliveryEffectHold:
		return sweepOf(store.MailboxEventDeliveryPending{Value: effect.Reason}), nil
	case core.DeliveryEffectProceed:
	case core.DeliveryEffectSubmit, core.DeliveryEffectPersistRow, core.DeliveryEffectWait, core.DeliveryEffectReady,
		core.DeliveryEffectDeferred, core.DeliveryEffectHoldMoving, core.DeliveryEffectHoldParked, core.DeliveryEffectUnpark:
		panic("worker observation has one effect")
	}
	key := event.Key
	started, workErr, taskErr := mailboxBlocking(ctx, func() (bool, error) {
		return store.BeginMailboxAttempt(key, commandID, attemptID)
	})
	if taskErr != nil {
		return nil, fmt.Errorf("mailbox attempt task failed: %w", taskErr)
	}
	if workErr != nil {
		return nil, workErr
	}
	if !started {
		return sweepOf(store.MailboxEventDeliveryDiscarded{}), nil
	}
	recorded := core.DeliveryStep(machine, core.DeliveryEventAttemptRecorded{})
	if len(recorded) != 1 {
		panic("recorded attempt must submit")
	}
	if _, submit := recorded[0].(core.DeliveryEffectSubmit); !submit {
		panic("recorded attempt must submit")
	}
	timeout, stopTimeout := context.WithTimeout(ctx, deliveryTimeout)
	defer stopTimeout()
	if quota {
		ordinal, err := handle.Submit(timeout, quotaCommand, core.RelayCommandPrompt{Prompt: core.PromptBlocks()})
		if err != nil {
			if timedOut(timeout, ctx, err) {
				return nil, fmt.Errorf("quota continuation acknowledgement timed out: %w", errors.New("deadline has elapsed"))
			}
			var refusal sessionruntime.SubmitRefusalCode
			if errors.As(err, &refusal) && refusal.Code == core.RelayErrorCodeInvalidRequest {
				return sweepOf(store.MailboxEventDeliveryFailed{Value: "The child's quota stop was superseded by newer work."}), nil
			}
			return nil, err
		}
		return sweepOf(store.MailboxEventDeliveryAccepted{Value: ordinal}), nil
	}
	if protocol == nil {
		panic("worker protocol was checked")
	}
	prepareReviewOrReport(&event, *protocol)
	result, err := handle.DeliverMailboxEvent(timeout, event)
	if err != nil && timedOut(timeout, ctx, err) {
		return nil, errors.New("mailbox command acknowledgement timed out")
	}
	if err != nil {
		return nil, err
	}
	return sweepOf(result), nil
}

// timedOut reports whether err is the delivery timeout expiring, not the
// caller giving up.
func timedOut(timeout, caller context.Context, err error) bool {
	return errors.Is(err, context.DeadlineExceeded) && timeout.Err() != nil && caller.Err() == nil
}

func mailboxDeliveryPending(reason string) store.MailboxEventDelivery {
	return store.MailboxEventDeliveryPending{Value: reason}
}

func prepareReviewOrReport(event *core.MailboxEvent, protocol uint32) {
	var render bool
	if _, verdict := event.Body.(core.MailboxEventBodyReviewVerdict); verdict {
		// Active workers can predate this daemon without a protocol change.
		// Render here so their final result includes this daemon's closeout;
		// keep the structured durable row and its retry identity unchanged.
		render = true
	} else {
		render = protocol < event.Body.MinimumRelayProtocol()
	}
	if render {
		event.Body = core.MailboxEventBodyPlainText{Text: core.RenderMailboxEvent(event)}
	}
}

// finishedKeyRetirements owns admission for each parent's retirement task.
// Tasks remove their own slot on every exit, including a panic. A panic
// moves the parent to panicked for the operational snapshot that was
// current when its task started: later sweeps do not rerun it (and do not
// repeat the ERROR) while the worker keeps publishing that snapshot, and
// the next published snapshot admits it again.
type finishedKeyRetirements struct {
	mu       sync.Mutex
	inFlight map[string]struct{}
	// panicked is the operational snapshot each panicked parent's last
	// retirement ran against, keyed by parent session id. Holding the
	// snapshot pointer also keeps its identity from being reused.
	panicked map[string]*core.RelayOperationalState
}

func (r *finishedKeyRetirements) start(ctx context.Context, id string, state *core.RelayOperationalState, work func(context.Context) error) {
	r.mu.Lock()
	if _, exists := r.inFlight[id]; exists {
		r.mu.Unlock()
		return
	}
	if failed, ok := r.panicked[id]; ok && failed == state {
		r.mu.Unlock()
		return
	}
	r.inFlight[id] = struct{}{}
	r.mu.Unlock()
	go func() {
		defer func() {
			p := async.CapturePanic(recover())
			r.mu.Lock()
			delete(r.inFlight, id)
			if p != nil {
				if r.panicked == nil {
					r.panicked = map[string]*core.RelayOperationalState{}
				}
				r.panicked[id] = state
				r.mu.Unlock()
				slog.Error("finished key retirement task panicked", "session_id", id, "panic", p.Error(), "stack", p.Stack)
				return
			}
			delete(r.panicked, id)
			r.mu.Unlock()
		}()
		if err := work(ctx); err != nil {
			slog.Warn("finished key retirement failed; the next sweep will retry", "session_id", id, "error", err)
		}
	}()
}

// Retirement starts after submissions join, including for parents with no
// pending rows. Slow parents never hold up the mailbox owner.
func retireSettledFinishedKeys(ctx context.Context, state *RuntimeState, sessions sessionruntime.SessionManagerControl, retirements *finishedKeyRetirements) {
	type candidate struct {
		id string
		// state is the worker's current operational snapshot, whose
		// identity decides whether a panicked retirement may run again.
		state *core.RelayOperationalState
	}
	candidates := withOwner(state, func(owner *runtimeStateOwner) []candidate {
		var candidates []candidate
		for id := range owner.relaySessions {
			view := owner.sessions.GetShared(id)
			if view == nil || !view.Connected || view.Operational == nil {
				continue
			}
			operational := view.Operational.Get()
			if !operational.HasPinnedFinishedKeys || operational.RelayProtocolVersion == nil || *operational.RelayProtocolVersion < core.RelayRetireFinishedKeysProtocol {
				continue
			}
			candidates = append(candidates, candidate{id: id, state: operational})
		}
		return candidates
	})
	for _, candidate := range candidates {
		retirements.start(ctx, candidate.id, candidate.state, func(ctx context.Context) error {
			handle, err := sessions.FindSession(ctx, candidate.id)
			if err != nil {
				return fmt.Errorf("find session: %w", err)
			}
			if handle == nil {
				return nil
			}
			return retireFinishedPages(ctx, handle, func(pins []core.FinishedKeyPin) ([]core.FinishedKeyPin, error) {
				settled, workErr, taskErr := mailboxBlocking(ctx, func() ([]core.FinishedKeyPin, error) { return store.SettledFinishedKeys(candidate.id, pins) })
				if taskErr != nil {
					return nil, fmt.Errorf("query task: %w", taskErr)
				}
				if workErr != nil {
					return nil, fmt.Errorf("query: %w", workErr)
				}
				return settled, nil
			})

		})
	}
}

// A page may contain only unsettled pins. Advance regardless so they cannot
// starve settled pins later in key order.
type finishedPinPager interface {
	ListPinnedFinishedKeys(context.Context, string) (core.RelayResponsePayloadPinnedFinishedKeys, error)
	RetireFinishedKeys(context.Context, []core.FinishedKeyPin) error
}

func retireFinishedPages(ctx context.Context, handle finishedPinPager, settle func([]core.FinishedKeyPin) ([]core.FinishedKeyPin, error)) error {
	after := ""
	for {
		page, err := handle.ListPinnedFinishedKeys(ctx, after)
		if err != nil {
			return err
		}
		if len(page.Pins) == 0 {
			return nil
		}
		if page.NextAfter <= after {
			return errors.New("finished pin page did not advance")
		}
		settled, err := settle(page.Pins)
		if err != nil {
			return err
		}
		if len(settled) > 0 {
			if err := handle.RetireFinishedKeys(ctx, settled); err != nil {
				return err
			}
		}
		after = page.NextAfter
	}
}
