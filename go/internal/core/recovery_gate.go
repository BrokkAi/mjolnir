// Port of mj-core/src/recovery_gate.rs.

// Per-session coordination between foreground operations and background
// recovery.
//
// Rust's Arc-and-Drop ownership becomes explicit handles: every admission,
// reservation, drain and lease is released with Release (or Close), and
// Clone hands out another handle on the same admission, which ends when its
// last handle is released. Dropping a Rust future becomes cancelling the
// context.Context the Go call was given.

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// recoveryCancellationPoll is how often a wait checks an admission's
// cancellation flag; the flag is a plain atomic its setters do not signal.
// The same interval as Rust's.
const recoveryCancellationPoll = 25 * time.Millisecond

// WaitUntilCancelled returns once an admission's cancellation flag is set,
// or with ctx's error. Admitted work that cannot be cancelled by being
// abandoned polls this instead.
func WaitUntilCancelled(ctx context.Context, flag *atomic.Bool) error {
	ticker := time.NewTicker(recoveryCancellationPoll)
	defer ticker.Stop()
	for !flag.Load() {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// RecoveryReservation is a per-session reservation held by a foreground
// lifecycle operation. The gate cannot admit conflicting background work
// until it is released.
type RecoveryReservation struct {
	admission *ForegroundAdmission
}

// Release ends the reservation.
func (r *RecoveryReservation) Release() {
	if r != nil {
		r.admission.Release()
	}
}

type LifecycleOrigin int

const (
	LifecycleOriginPerson LifecycleOrigin = iota
	LifecycleOriginAutomatic
)

// ForegroundAdmission is a foreground lifecycle's hold on a session. Clones
// share it; it ends when the last handle is released.
type ForegroundAdmission struct {
	holder   *foregroundHolder
	released atomic.Bool
}

// foregroundHolder is the shared admission; its address is the reservation's
// identity (Rust's Arc<()>).
type foregroundHolder struct {
	label     l10n.Text
	sessionID string
	gate      *RecoveryGate
	handles   atomic.Int64
}

func (a *ForegroundAdmission) Clone() *ForegroundAdmission {
	a.holder.handles.Add(1)
	return &ForegroundAdmission{holder: a.holder}
}

// Release gives this handle up; releasing it twice does nothing.
func (a *ForegroundAdmission) Release() {
	if a == nil || !a.released.CompareAndSwap(false, true) {
		return
	}
	if a.holder.handles.Add(-1) == 0 {
		a.holder.gate.release(a.holder.sessionID, a.holder)
	}
}

// Admission is HoldsSession: a new handle on this admission.
func (a *ForegroundAdmission) Admission() SessionAdmission {
	return SessionAdmission{foreground: a.Clone()}
}

// BackgroundWork is what a background admission is for. Background
// operations exclude each other and every connection lease, except
// worker preparation, which leaves the running worker alone;
// foreground lifecycle operations preempt each background holder.
type BackgroundWork int

const (
	// BackgroundWorkWorkerReplacement stops and replaces the worker, so it
	// shares the session with nothing.
	BackgroundWorkWorkerReplacement BackgroundWork = iota
	// BackgroundWorkWorkerPreparation prepares a worker upgrade (managed
	// harness, worker binary) without touching the running worker or its
	// connection, so other background work runs beside it. The swap widens
	// the same admission to BackgroundWorkWorkerReplacement with
	// RecoveryAttempt.WidenForSwap.
	BackgroundWorkWorkerPreparation
	// BackgroundWorkWakePreparation prepares the worker of a parked session
	// for the foreground lifecycle that starts it. It leaves the worker alone
	// as an upgrade's preparation does, and like that lifecycle it shares the
	// session with a review.
	BackgroundWorkWakePreparation
	BackgroundWorkRelayRecovery
	BackgroundWorkWorkerObservation
	BackgroundWorkDelegationDelivery
	BackgroundWorkQuotaScheduling
	// BackgroundWorkTargetObservation looks for the managed target of a
	// failed session after a read of its checkout failed, and records it
	// missing. A lifecycle preempts it, so neither the lifecycle nor a daemon
	// handoff waits for a host that does not answer.
	BackgroundWorkTargetObservation
	// BackgroundWorkRelayPreparation stages only the control worker that
	// relay recovery needs to probe a session, including during a review.
	BackgroundWorkRelayPreparation
)

// Label is the operation named in admission wait notices.
func (w BackgroundWork) Label() string {
	if label := w.labelText(); label != "" {
		return string(label)
	}
	return fmt.Sprintf("background work %d", int(w)) //l10n:ignore numeric diagnostic for an unknown work kind in daemon logs
}

func (w BackgroundWork) labelText() l10n.Text {
	switch w {
	case BackgroundWorkWorkerReplacement:
		return "worker upgrade"
	case BackgroundWorkWorkerPreparation:
		return "worker upgrade preparation"
	case BackgroundWorkWakePreparation:
		return "parked worker preparation"
	case BackgroundWorkRelayRecovery, BackgroundWorkRelayPreparation:
		return "relay recovery"
	case BackgroundWorkWorkerObservation:
		return "worker readiness observation"
	case BackgroundWorkDelegationDelivery:
		return "delegation delivery"
	case BackgroundWorkQuotaScheduling:
		return "quota scheduling"
	case BackgroundWorkTargetObservation:
		return "missing target observation"
	}
	return ""
}

// ActsOnWorker is whether an admission of this kind may take the relay or a
// worker permit. Preparation shares the session, so it may not.
func (w BackgroundWork) ActsOnWorker() bool {
	return !w.prepares()
}

func (w BackgroundWork) prepares() bool {
	return w == BackgroundWorkWorkerPreparation || w.preparesDuringReview()
}

func (w BackgroundWork) preparesDuringReview() bool {
	return w == BackgroundWorkWakePreparation || w == BackgroundWorkRelayPreparation
}

// runsBeside is whether two kinds may hold one session at once. Only
// preparation shares it, and never with a replacement or other preparation.
func (w BackgroundWork) runsBeside(other BackgroundWork) bool {
	upgrade := func(work BackgroundWork) bool {
		return work.prepares() || work == BackgroundWorkWorkerReplacement
	}
	return (w.prepares() && !upgrade(other)) || (other.prepares() && !upgrade(w))
}

// RecoveryRefusal (Rust's recovery_gate::Refusal) says why an admission was
// refused and who holds the session.
//
// Admission for the background work that acts on a session's live worker is
// shared rather than per-coordinator so that one place decides which kinds
// of work may run together on a session, and a foreground lifecycle
// operation preempts all of them.
type RecoveryRefusal struct {
	Cause   RefusalCause
	Holders []l10n.Text
	// WorkerOwned: a holder that starts or replaces this session's worker (a
	// foreground lifecycle or a worker replacement) is among the holders, so
	// that holder observes the worker's boot and reports its failure.
	WorkerOwned bool
}

// EnglishHolders preserves the gate labels used in logs and diagnostics.
func (r *RecoveryRefusal) EnglishHolders() []string {
	names := make([]string, len(r.Holders))
	for i, label := range r.Holders {
		names[i] = string(label)
	}
	return names
}

// HolderWords names the operations present when admission was refused.
func (r *RecoveryRefusal) HolderWords() l10n.Message {
	return holderWords(r.Holders)
}

func holderWords(holders []l10n.Text) l10n.Message {
	var first []any
	var last l10n.Message
	for _, label := range holders {
		if label == "" {
			continue
		}
		if !last.IsZero() {
			first = append(first, last)
		}
		last = l10n.Msg(label)
	}
	if last.IsZero() {
		return l10n.Msg("the current operation")
	}
	if len(first) == 0 {
		return last
	}
	return l10n.Msg("%s and %s", listWords("%s, %s", first), last)
}

type RefusalCause int

const (
	RefusalCauseClosed RefusalCause = iota
	RefusalCauseDaemonDraining
	RefusalCauseSessionHeld
)

func daemonDrainingRefusal() *RecoveryRefusal {
	return &RecoveryRefusal{Cause: RefusalCauseDaemonDraining, Holders: []l10n.Text{"daemon handoff"}}
}

// RecoveryGate is the per-session admission. Build one with NewRecoveryGate.
type RecoveryGate struct {
	mu    sync.Mutex
	state recoveryGateState
	// closed is closed by Close.
	closed    chan struct{}
	closeOnce sync.Once
	// busy is which sessions are busy, for waiters. Published from inside
	// the gate so every holder updates it, whatever started the work.
	busy *async.WatchCell[recoveryBusy]
}

// recoveryBusy is one publication of the busy sessions; version counts
// publications so a receiver can tell it has missed one.
type recoveryBusy struct {
	version  uint64
	sessions []string
}

func NewRecoveryGate() *RecoveryGate {
	return &RecoveryGate{
		state: recoveryGateState{
			busy:         map[string][]backgroundHolder{},
			reservations: map[string][]*reservation{},
			leases:       map[string]l10n.Text{},
		},
		closed: make(chan struct{}),
		busy:   async.NewWatchCell(recoveryBusy{sessions: []string{}}),
	}
}

type recoveryGateState struct {
	closed         bool
	nextCloseToken uint64
	closeHolds     map[string][]closeHold
	// busy is the in-flight work per session, each holder with the cancel
	// flag its executor watches, so a foreground lifecycle operation can
	// preempt it instead of waiting. A session's entry is never empty.
	busy         map[string][]backgroundHolder
	reservations map[string][]*reservation
	leases       map[string]l10n.Text
	version      uint64
	memorySync   map[string]weak.Pointer[ProjectMemorySyncSlot]
}

// ProjectMemorySyncSlot is one session's turn sync or checkpoint capture. A
// checkpoint cancels the turn holding this slot and owns it until capture
// finishes. The zero value is ready to use.
type ProjectMemorySyncSlot struct {
	mu sync.Mutex
	// active is set while a turn or a checkpoint holds the slot; cancel is
	// the holding turn's, nil while a checkpoint holds it (Rust's
	// Option<Option<CancellationToken>>).
	active             bool
	cancel             context.CancelFunc
	checkpointsWaiting int
	// changed is closed and replaced on every change, waking every waiter
	// (Rust's Notify::notify_waiters).
	changed chan struct{}
}

// ProjectMemorySyncGuard is the holder of a ProjectMemorySyncSlot. Release
// gives the slot up (Rust's Drop).
type ProjectMemorySyncGuard struct {
	slot *ProjectMemorySyncSlot
	// released is guarded by slot.mu, so the first of concurrent Release
	// calls frees the slot and the others do nothing, as Rust's Drop runs
	// once.
	released bool
}

// Release frees the slot and wakes its waiters. Rust leaves a turn's token
// uncancelled when its guard drops; Go cancels the turn's context here so it
// is not leaked, after the turn has stopped using it.
func (g *ProjectMemorySyncGuard) Release() {
	if g == nil {
		return
	}
	slot := g.slot
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if g.released {
		return
	}
	g.released = true
	if slot.cancel != nil {
		slot.cancel()
	}
	slot.active, slot.cancel = false, nil
	slot.notifyLocked()
}

// changedLocked is the channel the next change closes. The caller holds mu.
func (s *ProjectMemorySyncSlot) changedLocked() chan struct{} {
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

// notifyLocked wakes every waiter. The caller holds mu.
func (s *ProjectMemorySyncSlot) notifyLocked() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

func (s *ProjectMemorySyncSlot) availableLocked() bool {
	return !s.active && s.checkpointsWaiting == 0
}

// TryExclusive claims the slot without cancelling or waiting for an existing
// sync; false when a turn or a checkpoint holds it or a checkpoint waits.
func (s *ProjectMemorySyncSlot) TryExclusive() (*ProjectMemorySyncGuard, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.availableLocked() {
		return nil, false
	}
	s.active, s.cancel = true, nil
	s.notifyLocked()
	return &ProjectMemorySyncGuard{slot: s}, true
}

// ObserveAvailability reports whether StartTurn could proceed and wakes
// the observer on the next change, including a competing acquisition.
func (s *ProjectMemorySyncSlot) ObserveAvailability() (bool, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.availableLocked(), s.changedLocked()
}

// WaitAvailable returns once neither a turn nor a checkpoint holds the slot
// and no checkpoint waits for it, or with ctx's error.
func (s *ProjectMemorySyncSlot) WaitAvailable(ctx context.Context) error {
	for {
		available, changed := s.ObserveAvailability()
		if available {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// StartTurn takes the slot for a turn sync, with the context a checkpoint
// cancels to preempt it; false when the slot is held or a checkpoint waits.
func (s *ProjectMemorySyncSlot) StartTurn() (*ProjectMemorySyncGuard, context.Context, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.availableLocked() {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.active, s.cancel = true, cancel
	s.notifyLocked()
	return &ProjectMemorySyncGuard{slot: s}, ctx, true
}

// Checkpoint cancels the turn holding the slot and takes the slot once it is
// free, ahead of any new turn; it returns ctx's error if ctx ends first.
func (s *ProjectMemorySyncSlot) Checkpoint(ctx context.Context) (*ProjectMemorySyncGuard, error) {
	s.mu.Lock()
	s.checkpointsWaiting++
	if s.active && s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	for {
		s.mu.Lock()
		if !s.active {
			s.active, s.cancel = true, nil
			s.checkpointsWaiting--
			s.notifyLocked()
			s.mu.Unlock()
			return &ProjectMemorySyncGuard{slot: s}, nil
		}
		changed := s.changedLocked()
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			s.mu.Lock()
			s.checkpointsWaiting--
			s.notifyLocked()
			s.mu.Unlock()
			return nil, ctx.Err()
		}
	}
}

// closeHold is one operation's close intent on a session, under its own token.
type closeHold struct {
	token uint64
	kind  CloseKind
}

// CloseKindGuard holds one operation's close intent on a session until it is
// released (Rust: dropped).
type CloseKindGuard struct {
	gate      *RecoveryGate
	sessionID string
	token     uint64
	once      sync.Once
}

// Release ends the hold; a second call does nothing.
func (g *CloseKindGuard) Release() {
	g.once.Do(func() {
		g.gate.mu.Lock()
		defer g.gate.mu.Unlock()
		state := &g.gate.state
		holds, ok := state.closeHolds[g.sessionID]
		if !ok {
			panic("close hold exists")
		}
		holds = slices.DeleteFunc(holds, func(hold closeHold) bool { return hold.token == g.token })
		if len(holds) == 0 {
			delete(state.closeHolds, g.sessionID)
		} else {
			state.closeHolds[g.sessionID] = holds
		}
	})
}

// closeKindLocked is the dominant close intent held on a session.
func (s *recoveryGateState) closeKindLocked(sessionID string) (CloseKind, bool) {
	kinds := make([]CloseKind, 0, len(s.closeHolds[sessionID]))
	for _, hold := range s.closeHolds[sessionID] {
		kinds = append(kinds, hold.kind)
	}
	return ActiveCloseKind(kinds...)
}

// AcquireCloseKind records an operation's close intent on a session under a
// token of its own.
func (g *RecoveryGate) AcquireCloseKind(sessionID string, kind CloseKind) *CloseKindGuard {
	g.mu.Lock()
	defer g.mu.Unlock()
	state := &g.state
	token := state.nextCloseToken
	if token == ^uint64(0) {
		panic("close token overflow")
	}
	state.nextCloseToken = token + 1
	if state.closeHolds == nil {
		state.closeHolds = map[string][]closeHold{}
	}
	state.closeHolds[sessionID] = append(state.closeHolds[sessionID], closeHold{token: token, kind: kind})
	return &CloseKindGuard{gate: g, sessionID: sessionID, token: token}
}

// CloseKind is the dominant close intent held on a session, if any.
func (g *RecoveryGate) CloseKind(sessionID string) (CloseKind, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state.closeKindLocked(sessionID)
}

// CloseSnapshot is the dominant close intent of every session that holds one.
func (g *RecoveryGate) CloseSnapshot() map[string]CloseKind {
	g.mu.Lock()
	defer g.mu.Unlock()
	snapshot := map[string]CloseKind{}
	for id := range g.state.closeHolds {
		if kind, ok := g.state.closeKindLocked(id); ok {
			snapshot[id] = kind
		}
	}
	return snapshot
}

// ProjectMemorySyncSlot is the session's slot, shared by everyone who holds
// it; a new one once nobody does.
func (g *RecoveryGate) ProjectMemorySyncSlot(sessionID string) *ProjectMemorySyncSlot {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state.memorySync == nil {
		g.state.memorySync = map[string]weak.Pointer[ProjectMemorySyncSlot]{}
	}
	if slot := g.state.memorySync[sessionID].Value(); slot != nil {
		return slot
	}
	slot := &ProjectMemorySyncSlot{}
	g.state.memorySync[sessionID] = weak.Make(slot)
	return slot
}

// reservationKind: reviews exclude automatic work except accepted replies,
// but cannot hold up a person's lifecycle or daemon handoff. Their worker
// work survives it.
type reservationKind int

const (
	reservationForeground reservationKind = iota
	reservationForegroundDelegationDrain
	reservationReview
)

func (k reservationKind) runsBeside(other reservationKind) bool {
	return k == reservationReview || other == reservationReview
}

type reservation struct {
	identity *foregroundHolder
	kind     reservationKind
}

type backgroundHolder struct {
	work BackgroundWork
	// widening: upgrade preparation widening for its swap: work that cannot
	// run beside a swap is refused at once, while work already beside it
	// finishes.
	widening bool
	// cancelled is also the holder's identity.
	cancelled *atomic.Bool
}

// claim is what newcomers must be able to run beside, and what refusals
// name.
func (h *backgroundHolder) claim() BackgroundWork {
	if h.widening {
		return BackgroundWorkWorkerReplacement
	}
	return h.work
}

// recoveryNotices is what a foreground admission asks of its executor while
// it waits: whether to give up, and where to say what it is waiting for.
// Every CommandExecutor provides both.
type recoveryNotices interface {
	CancellationRequested() bool
	NotifyNotice(notice l10n.Message)
}

// RecoveryRunBackground runs disposable background work under the session's
// background admission. Lifecycle reservations preempt it before they touch
// the worker; work must return once its context is cancelled. Cancelling ctx
// also releases admission. false when the work was refused or preempted.
func RecoveryRunBackground[T any](g *RecoveryGate, ctx context.Context, sessionID string, kind BackgroundWork, work func(ctx context.Context) T) (T, bool) {
	return RecoveryRunBackgroundOwned(g, ctx, sessionID, kind, func(ctx context.Context, attempt *RecoveryAttempt) T {
		attempt.Release()
		return work(ctx)
	})
}

// RecoveryRunBackgroundOwned is RecoveryRunBackground for work that outlives
// the call awaiting it, such as a job queued on a session actor: work
// receives a handle on the admission and may hand it to that job, which
// then holds the slot until it has finished and released it, whether or not
// this call is still waiting. work must release the handle it is given.
func RecoveryRunBackgroundOwned[T any](g *RecoveryGate, ctx context.Context, sessionID string, kind BackgroundWork, work func(ctx context.Context, attempt *RecoveryAttempt) T) (T, bool) {
	var zero T
	admission, refusal := g.TryStart(sessionID, kind)
	if refusal != nil {
		slog.Debug("background work deferred", "session_id", sessionID, "holders", refusal.Holders)
		return zero, false
	}
	cancelled := admission.Cancellation()
	// Held here as well, so work that ignores the admission still runs
	// under it for as long as this call lives.
	defer admission.Release()
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()
	handed := admission.Clone()
	type outcome struct {
		value    T
		panicked *async.TaskPanic
	}
	done := make(chan outcome, 1)
	go func() {
		var result outcome
		defer func() {
			result.panicked = async.CapturePanic(recover())
			done <- result
		}()
		result.value = work(workCtx, handed)
	}()
	ticker := time.NewTicker(recoveryCancellationPoll)
	defer ticker.Stop()
	for {
		// Cancellation wins a tie, as Rust's biased select does.
		if cancelled.Load() || ctx.Err() != nil {
			// Rust drops the work future before the admission; here the work
			// is cancelled and waited for.
			cancelWork()
			<-done
			return zero, false
		}
		select {
		case result := <-done:
			if result.panicked != nil {
				panic(result.panicked)
			}
			if cancelled.Load() {
				return zero, false
			}
			return result.value, true
		case <-ticker.C:
		case <-ctx.Done():
		}
	}
}

// Reserve holds the session for a foreground operation at once, without
// waiting for background holders.
func (g *RecoveryGate) Reserve(sessionID string) *RecoveryReservation {
	return &RecoveryReservation{admission: g.reserveLabelled(sessionID, "foreground operation")}
}

func (g *RecoveryGate) reserveLabelled(sessionID string, label l10n.Text) *ForegroundAdmission {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reserveLocked(sessionID, label, reservationForeground)
}

// reserveLocked records a reservation. Call it with the gate locked.
func (g *RecoveryGate) reserveLocked(sessionID string, label l10n.Text, kind reservationKind) *ForegroundAdmission {
	holder := &foregroundHolder{label: label, sessionID: sessionID, gate: g}
	holder.handles.Store(1)
	g.state.reservations[sessionID] = append(g.state.reservations[sessionID], &reservation{identity: holder, kind: kind})
	return &ForegroundAdmission{holder: holder}
}

// EnterForeground waits for the session's background holders to stop,
// preempting them, and holds the session for a foreground lifecycle.
func (g *RecoveryGate) EnterForeground(ctx context.Context, sessionID string, label l10n.Text, _ LifecycleOrigin, cancelled *atomic.Bool, notices recoveryNotices) (*ForegroundAdmission, error) {
	return g.EnterForegroundWithProgress(ctx, sessionID, label, func() bool {
		return cancelled.Load() || notices.CancellationRequested()
	}, func(blocker l10n.Message) {
		notices.NotifyNotice(l10n.Msg("Waiting for %s", blocker))
	})
}

// EnterForegroundWithProgress reports the blocker separately for surfaces
// that supply their own waiting message.
func (g *RecoveryGate) EnterForegroundWithProgress(ctx context.Context, sessionID string, label l10n.Text, cancelled func() bool, waiting func(l10n.Message)) (*ForegroundAdmission, error) {
	return g.enter(ctx, sessionID, label, cancelled, waiting, reservationForeground)
}

// TryEnterForeground claims a foreground admission without waiting or
// preempting anyone.
//
// A review reservation shares the session. A foreground reservation, a
// delegation drain, background holders, a relay lease, a closed gate, or a
// daemon handoff refuse at once. Background work keeps running.
func (g *RecoveryGate) TryEnterForeground(sessionID string, label l10n.Text, _ LifecycleOrigin) (*ForegroundAdmission, *RecoveryRefusal) {
	if UpgradeIsDraining() {
		return nil, daemonDrainingRefusal()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if refusal := g.state.foregroundTryRefusal(sessionID); refusal != nil {
		return nil, refusal
	}
	return g.reserveLocked(sessionID, label, reservationForeground), nil
}

// ReserveWhenIdle holds the session for a review. Reviews exclude
// background work except delegation replies without preempting it. They
// share the session with foreground lifecycles, whose worker actions already
// cancel or refuse overlapping review capture/selection requests. Fails
// only when ctx ends.
func (g *RecoveryGate) ReserveWhenIdle(ctx context.Context, sessionID string, waiting func(l10n.Message)) (*RecoveryReservation, error) {
	admission, err := g.enter(ctx, sessionID, "turn review", nil, waiting, reservationReview)
	if err != nil {
		return nil, err
	}
	return &RecoveryReservation{admission: admission}, nil
}

func (g *RecoveryGate) enter(ctx context.Context, sessionID string, label l10n.Text, cancelled func() bool, waiting func(l10n.Message), kind reservationKind) (*ForegroundAdmission, error) {
	var admission *ForegroundAdmission
	var previous []l10n.Text
	ticker := time.NewTicker(recoveryCancellationPoll)
	defer ticker.Stop()
	for {
		if cancelled != nil && cancelled() {
			admission.Release()
			return nil, fmt.Errorf("%w while waiting for session admission", ErrOperationCancelled)
		}
		if err := ctx.Err(); err != nil {
			admission.Release()
			return nil, err
		}
		changed := g.busy.Changed()
		g.mu.Lock()
		state := &g.state
		if admission == nil &&
			// A waiting review does not preempt background work, so
			// compatible work must remain admissible until the review can
			// start.
			(kind == reservationForeground || len(state.busy[sessionID]) == 0) &&
			!slices.ContainsFunc(state.reservations[sessionID], func(holder *reservation) bool {
				return !kind.runsBeside(holder.kind)
			}) {
			admission = g.reserveLocked(sessionID, label, kind)
			if kind == reservationForeground {
				for _, holder := range state.busy[sessionID] {
					holder.cancelled.Store(true)
				}
			}
		}
		var holders []l10n.Text
		for _, holder := range state.busy[sessionID] {
			holders = append(holders, holder.claim().labelText())
		}
		if admission == nil {
			for _, holder := range state.reservations[sessionID] {
				if !kind.runsBeside(holder.kind) {
					holders = append(holders, holder.identity.label)
				}
			}
		}
		g.mu.Unlock()
		if len(holders) == 0 && admission != nil {
			return admission, nil
		}
		if waiting != nil && !slices.Equal(holders, previous) {
			waiting(l10n.Msg("%s to stop", holderWords(holders)))
			previous = holders
		}
		select {
		case <-changed:
		case <-ticker.C:
		case <-ctx.Done():
		}
	}
}

func (g *RecoveryGate) release(sessionID string, identity *foregroundHolder) {
	g.mu.Lock()
	defer g.mu.Unlock()
	holders, ok := g.state.reservations[sessionID]
	if !ok {
		return
	}
	holders = slices.DeleteFunc(holders, func(holder *reservation) bool { return holder.identity == identity })
	if len(holders) == 0 {
		delete(g.state.reservations, sessionID)
	} else {
		g.state.reservations[sessionID] = holders
	}
	g.publishBusyLocked()
}

// BackgroundRefusal observes whether background work would currently be
// refused, without admitting it. This snapshot must not be used to authorize
// work.
func (g *RecoveryGate) BackgroundRefusal(sessionID string, kind BackgroundWork) *RecoveryRefusal {
	if UpgradeIsDraining() {
		return daemonDrainingRefusal()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state.sessionRefusal(sessionID, kind, nil)
}

// TryStart claims the session for kind with an identity-bearing handle
// whose cancellation flag the executor watches, or a labelled refusal when
// work that kind cannot run beside or a reservation already holds it, or a
// daemon upgrade is waiting.
//
// The work does not hold up a daemon upgrade: it is cancelled when the
// daemon exits, and the next daemon starts it again. Starting it while a
// handoff waits would only waste it.
func (g *RecoveryGate) TryStart(sessionID string, kind BackgroundWork) (*RecoveryAttempt, *RecoveryRefusal) {
	if UpgradeIsDraining() {
		return nil, daemonDrainingRefusal()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if refusal := g.state.sessionRefusal(sessionID, kind, nil); refusal != nil {
		return nil, refusal
	}
	cancelled := new(atomic.Bool)
	g.state.busy[sessionID] = append(g.state.busy[sessionID], backgroundHolder{work: kind, cancelled: cancelled})
	g.publishBusyLocked()
	admission := &recoveryAdmission{gate: g, sessionID: sessionID, cancelled: cancelled}
	admission.handles.Store(1)
	return &RecoveryAttempt{admission: admission}, nil
}

func (g *RecoveryGate) finish(sessionID string, identity *atomic.Bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	holders, ok := g.state.busy[sessionID]
	if !ok {
		return
	}
	before := len(holders)
	holders = slices.DeleteFunc(holders, func(holder backgroundHolder) bool { return holder.cancelled == identity })
	if len(holders) == before {
		return
	}
	if len(holders) == 0 {
		delete(g.state.busy, sessionID)
	} else {
		g.state.busy[sessionID] = holders
	}
	g.publishBusyLocked()
}

// publishBusyLocked publishes the busy sessions. Call it with the gate
// locked.
func (g *RecoveryGate) publishBusyLocked() {
	g.state.version++
	g.busy.SendReplace(recoveryBusy{version: g.state.version, sessions: g.state.busySessions()})
}

func (s *recoveryGateState) busySessions() []string {
	sessions := make([]string, 0, len(s.busy))
	for session := range s.busy {
		sessions = append(sessions, session)
	}
	slices.Sort(sessions)
	return sessions
}

func (g *RecoveryGate) IsClosed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state.closed
}

// Closed returns once the gate is closed, or with ctx's error.
func (g *RecoveryGate) Closed(ctx context.Context) error {
	select {
	case <-g.closed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Subscribe is a receiver of the busy sessions that has seen the current
// publication.
func (g *RecoveryGate) Subscribe() *RecoveryBusyReceiver {
	return &RecoveryBusyReceiver{watch: g.busy, seen: g.busy.Borrow().version}
}

func (g *RecoveryGate) IsBusy(sessionID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, busy := g.state.busy[sessionID]
	return busy
}

// ForegroundReservationLabels is the foreground reservation labels for
// sessionID.
//
// TryEnterForeground reports daemon handoff before it looks at this session,
// so a test that has closed the upgrade gate cannot use that call to see
// whether the session admission was released.
func (g *RecoveryGate) ForegroundReservationLabels(sessionID string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	labels := []string{}
	for _, holder := range g.state.reservations[sessionID] {
		if holder.kind == reservationForeground {
			labels = append(labels, string(holder.identity.label))
		}
	}
	return labels
}

// sessionRefusal is why kind cannot hold sessionID now. except is an
// admission that already holds the session and is being widened. It never
// refuses itself. Only name holders that actually block the requested work.
func (s *recoveryGateState) sessionRefusal(sessionID string, kind BackgroundWork, except *atomic.Bool) *RecoveryRefusal {
	var holders []l10n.Text
	workerOwned := false
	for _, holder := range s.busy[sessionID] {
		if except != nil && holder.cancelled == except {
			continue
		}
		claim := holder.claim()
		if !kind.runsBeside(claim) {
			holders = append(holders, claim.labelText())
			// A pending swap blocks newcomers before it owns the worker.
			workerOwned = workerOwned || holder.work == BackgroundWorkWorkerReplacement
		}
	}
	for _, holder := range s.reservations[sessionID] {
		switch holder.kind {
		case reservationForeground:
			workerOwned = true
		case reservationReview:
			// A review needs its replies and a working relay to finish.
			if kind == BackgroundWorkDelegationDelivery || kind == BackgroundWorkRelayRecovery ||
				kind == BackgroundWorkWorkerObservation || kind.preparesDuringReview() {
				continue
			}
		case reservationForegroundDelegationDrain:
			// Move yields to the deliveries it is draining.
			if kind == BackgroundWorkDelegationDelivery {
				continue
			}
		default:
			continue
		}
		holders = append(holders, holder.identity.label)
	}
	if lease, leased := s.leases[sessionID]; leased && kind.ActsOnWorker() && !slices.Contains(holders, lease) {
		holders = append(holders, lease)
	}
	if s.closed {
		holders = append(holders, "daemon shutdown")
	}
	if len(holders) == 0 {
		return nil
	}
	return &RecoveryRefusal{Cause: s.refusalCause(), Holders: holders, WorkerOwned: workerOwned}
}

func (s *recoveryGateState) refusalCause() RefusalCause {
	if s.closed {
		return RefusalCauseClosed
	}
	return RefusalCauseSessionHeld
}

// foregroundReserved is whether a foreground lifecycle holds sessionID.
func (s *recoveryGateState) foregroundReserved(sessionID string) bool {
	return slices.ContainsFunc(s.reservations[sessionID], func(holder *reservation) bool {
		return holder.kind == reservationForeground
	})
}

func (s *recoveryGateState) workerOwned(sessionID string) bool {
	return s.foregroundReserved(sessionID) || slices.ContainsFunc(s.busy[sessionID], func(holder backgroundHolder) bool {
		return holder.work == BackgroundWorkWorkerReplacement
	})
}

// foregroundTryRefusal reports whether a non-waiting foreground admission
// can start. Reviews do not count: they share the session with a person's
// lifecycle.
func (s *recoveryGateState) foregroundTryRefusal(sessionID string) *RecoveryRefusal {
	reservations := s.reservations[sessionID]
	blockingReservation := slices.ContainsFunc(reservations, func(holder *reservation) bool {
		return !reservationForeground.runsBeside(holder.kind)
	})
	busy := len(s.busy[sessionID]) > 0
	lease, leased := s.leases[sessionID]
	if !(s.closed || leased || blockingReservation || busy) {
		return nil
	}
	holders := []l10n.Text{}
	for _, holder := range s.busy[sessionID] {
		holders = append(holders, holder.claim().labelText())
	}
	for _, holder := range reservations {
		if !reservationForeground.runsBeside(holder.kind) {
			holders = append(holders, holder.identity.label)
		}
	}
	if leased {
		holders = append(holders, lease)
	}
	if s.closed {
		holders = append(holders, "daemon shutdown")
	}
	return &RecoveryRefusal{Cause: s.refusalCause(), Holders: holders, WorkerOwned: s.workerOwned(sessionID)}
}

// WaitForBackgroundRelease observes the same admission decision as TryStart
// without claiming resources. A global publication can wake this; only this
// session's release returns true. false when the gate closed or ctx ended.
func (g *RecoveryGate) WaitForBackgroundRelease(ctx context.Context, sessionID string, kind BackgroundWork, changed *RecoveryBusyReceiver) bool {
	for {
		g.mu.Lock()
		refusal := g.state.sessionRefusal(sessionID, kind, nil)
		g.mu.Unlock()
		switch {
		case refusal == nil:
			return true
		case refusal.Cause == RefusalCauseClosed:
			return false
		}
		if changed.Changed(ctx) != nil {
			return false
		}
	}
}

// WaitForLeaseReturn: reviews coexist with foreground lifecycles, so their
// exchanges wait for the owner's physical lease return before trying the
// worker again.
func (g *RecoveryGate) WaitForLeaseReturn(ctx context.Context, sessionID string, changed *RecoveryBusyReceiver) error {
	g.mu.Lock()
	held := g.state.sessionRefusal(sessionID, BackgroundWorkWorkerObservation, nil) != nil
	g.mu.Unlock()
	if !held && !changed.HasChanged() {
		return fmt.Errorf("worker reported lifecycle contention without an owner for session %s", sessionID)
	}
	if !g.WaitForBackgroundRelease(ctx, sessionID, BackgroundWorkWorkerObservation, changed) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("session owner is closed")
	}
	return nil
}

// CancelBusy asks all in-flight work for this session, if any, to stop.
func (g *RecoveryGate) CancelBusy(sessionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, holder := range g.state.busy[sessionID] {
		holder.cancelled.Store(true)
	}
}

// Close closes background admission and cancels every admitted attempt in
// one transition. Existing handles retain ownership until their executors
// have settled.
func (g *RecoveryGate) Close() {
	g.mu.Lock()
	g.state.closed = true
	for _, holders := range g.state.busy {
		for _, holder := range holders {
			holder.cancelled.Store(true)
		}
	}
	g.publishBusyLocked()
	g.mu.Unlock()
	g.closeOnce.Do(func() { close(g.closed) })
}

func (g *RecoveryGate) BusySessions() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state.busySessions()
}

// RecoveryBusyReceiver follows the gate's busy sessions (Rust's
// watch::Receiver): it remembers the last publication it saw.
type RecoveryBusyReceiver struct {
	watch *async.WatchCell[recoveryBusy]
	seen  uint64
}

// Borrow is the current busy sessions, without marking them seen.
func (r *RecoveryBusyReceiver) Borrow() []string { return r.watch.Borrow().sessions }

// HasChanged reports whether a publication arrived since this receiver last
// saw one.
func (r *RecoveryBusyReceiver) HasChanged() bool { return r.watch.Borrow().version != r.seen }

// Changed waits for a publication this receiver has not seen and marks it
// seen, or returns ctx's error.
func (r *RecoveryBusyReceiver) Changed(ctx context.Context) error {
	for {
		changed := r.watch.Changed()
		if current := r.watch.Borrow(); current.version != r.seen {
			r.seen = current.version
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// WaitFor waits until predicate accepts the busy sessions, marking what it
// read seen, and returns them.
func (r *RecoveryBusyReceiver) WaitFor(ctx context.Context, predicate func(sessions []string) bool) ([]string, error) {
	for {
		changed := r.watch.Changed()
		current := r.watch.Borrow()
		r.seen = current.version
		if predicate(current.sessions) {
			return current.sessions, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// RecoveryAttempt is a background admission. The cancel flag also
// identifies this particular admission. Only its owner can release the
// slot, including when an executor or coordinator unwinds. Clones share it;
// it ends when the last handle is released.
type RecoveryAttempt struct {
	admission *recoveryAdmission
	released  atomic.Bool
}

type recoveryAdmission struct {
	gate      *RecoveryGate
	sessionID string
	cancelled *atomic.Bool
	handles   atomic.Int64
}

func (a *RecoveryAttempt) Clone() *RecoveryAttempt {
	a.admission.handles.Add(1)
	return &RecoveryAttempt{admission: a.admission}
}

// Release gives this handle up; releasing it twice does nothing.
func (a *RecoveryAttempt) Release() {
	if a == nil || !a.released.CompareAndSwap(false, true) {
		return
	}
	if a.admission.handles.Add(-1) == 0 {
		a.admission.gate.finish(a.admission.sessionID, a.admission.cancelled)
	}
}

func (a *RecoveryAttempt) Cancellation() *atomic.Bool { return a.admission.cancelled }

// Cancelled reads the cancellation flag (Rust: Deref to AtomicBool).
func (a *RecoveryAttempt) Cancelled() bool { return a.admission.cancelled.Load() }

// holderLocked is this admission's holder in the gate's state, which exists
// for as long as the admission lives. Call it with the gate locked; the
// pointer is good until the gate is unlocked.
func (a *RecoveryAttempt) holderLocked() *backgroundHolder {
	holders := a.admission.gate.state.busy[a.admission.sessionID]
	for index := range holders {
		if holders[index].cancelled == a.admission.cancelled {
			return &holders[index]
		}
	}
	return nil
}

// Work is the kind this admission holds the session for now.
func (a *RecoveryAttempt) Work() BackgroundWork {
	gate := a.admission.gate
	gate.mu.Lock()
	defer gate.mu.Unlock()
	holder := a.holderLocked()
	if holder == nil {
		panic("an admission holds its session slot for as long as it lives")
	}
	return holder.work
}

// MayActOnWorker is whether this admission may take the relay or a worker
// permit.
func (a *RecoveryAttempt) MayActOnWorker() bool {
	return a.Work().ActsOnWorker()
}

// WidenForSwap widens this upgrade-preparation admission for its worker
// swap, which shares the session with nothing, by the same identity.
//
// From the first call, work that cannot run beside a swap is refused, so the
// wait only shrinks; work already beside it finishes and is never cancelled.
// It ends with a refusal when a lifecycle operation cancels this admission,
// the gate closes, or a daemon handoff starts. Only preparation widens: any
// other kind is refused, naming itself. The error is ctx's, when ctx ends
// the wait (Rust: the future is dropped).
func (a *RecoveryAttempt) WidenForSwap(ctx context.Context) (*RecoveryRefusal, error) {
	const swap = BackgroundWorkWorkerReplacement
	gate := a.admission.gate
	sessionID := a.admission.sessionID
	cancelled := a.admission.cancelled
	// Newcomers are refused only while this wait lives.
	defer func() {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		if holder := a.holderLocked(); holder != nil && holder.widening {
			holder.widening = false
			gate.publishBusyLocked()
		}
	}()
	ticker := time.NewTicker(recoveryCancellationPoll)
	defer ticker.Stop()
	for {
		changed := gate.busy.Changed()
		gate.mu.Lock()
		state := &gate.state
		// Only work admitted beside preparation is waited for; a reservation
		// or a closed gate ends the widening.
		var ends *RecoveryRefusal
		_, reserved := state.reservations[sessionID]
		switch {
		case UpgradeIsDraining():
			ends = daemonDrainingRefusal()
		case cancelled.Load():
			ends = &RecoveryRefusal{Cause: RefusalCauseSessionHeld, Holders: []l10n.Text{"cancellation"}}
		case state.closed || reserved:
			ends = state.sessionRefusal(sessionID, swap, cancelled)
		}
		if ends != nil {
			gate.mu.Unlock()
			return ends, nil
		}
		waiting := state.sessionRefusal(sessionID, swap, cancelled) != nil
		holder := a.holderLocked()
		if holder == nil {
			gate.mu.Unlock()
			panic("an admission holds its session slot for as long as it lives")
		}
		switch {
		case holder.work == swap:
			gate.mu.Unlock()
			return nil, nil
		case holder.work == BackgroundWorkWorkerPreparation && !waiting:
			holder.work = swap
			holder.widening = false
			gate.publishBusyLocked()
			gate.mu.Unlock()
			return nil, nil
		case holder.work == BackgroundWorkWorkerPreparation:
			if !holder.widening {
				holder.widening = true
				gate.publishBusyLocked()
			}
		default:
			other := holder.work
			gate.mu.Unlock()
			return &RecoveryRefusal{Cause: RefusalCauseSessionHeld, Holders: []l10n.Text{other.labelText()}}, nil
		}
		gate.mu.Unlock()
		// The cancellation flag is a plain atomic its setters do not signal,
		// so the tick stands in for Rust's wait_until_cancelled.
		select {
		case <-changed:
		case <-ticker.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Admission is HoldsSession: a new handle on this admission.
func (a *RecoveryAttempt) Admission() SessionAdmission {
	return SessionAdmission{background: a.Clone()}
}

// RecoveryRunBlocking runs work on its own goroutine with a handle on the
// admission. Both the waiter and the executor own admission: cancelling ctx
// releases the waiter's handle and cannot release a running executor; a
// panicking executor cannot release its slot before the supervisor applies
// the failure outcome. The returned handle is attempt, for the caller to
// release once it has settled; nil when ctx ended first.
func RecoveryRunBlocking[T any](attempt *RecoveryAttempt, ctx context.Context, work func(attempt *RecoveryAttempt) T) (T, *RecoveryAttempt, error) {
	executing := attempt.Clone()
	handle := SpawnBlocking(func() T {
		defer executing.Release()
		return work(executing)
	})
	value, err := handle.Join(ctx)
	if ctx.Err() != nil && err == ctx.Err() {
		attempt.Release()
		return value, nil, err
	}
	return value, attempt, err
}

// SessionAdmission is an admitted operation, explicitly carried across
// executor boundaries: one of a foreground or a background admission.
type SessionAdmission struct {
	foreground *ForegroundAdmission
	background *RecoveryAttempt
}

// HoldsSession hands out a new handle on the admission it holds.
type HoldsSession interface {
	Admission() SessionAdmission
}

// Admission is HoldsSession: a new handle on the same admission.
func (s SessionAdmission) Admission() SessionAdmission { return s.Clone() }

func (s SessionAdmission) Clone() SessionAdmission {
	if s.foreground != nil {
		return SessionAdmission{foreground: s.foreground.Clone()}
	}
	return SessionAdmission{background: s.background.Clone()}
}

// Release gives this handle up.
func (s SessionAdmission) Release() {
	s.foreground.Release()
	s.background.Release()
}

// Foreground is the foreground admission, if this is one.
func (s SessionAdmission) Foreground() (*ForegroundAdmission, bool) {
	return s.foreground, s.foreground != nil
}

// Background is the background admission, if this is one.
func (s SessionAdmission) Background() (*RecoveryAttempt, bool) {
	return s.background, s.background != nil
}

func (s SessionAdmission) GateAndSession() (*RecoveryGate, string) {
	if s.foreground != nil {
		return s.foreground.holder.gate, s.foreground.holder.sessionID
	}
	return s.background.admission.gate, s.background.admission.sessionID
}

func (s SessionAdmission) SessionID() string {
	_, session := s.GateAndSession()
	return session
}

// DrainDelegation turns this foreground admission into a delegation drain
// until the drain is closed.
func (s SessionAdmission) DrainDelegation() (*ForegroundDelegationDrain, error) {
	admission := s.foreground
	if admission == nil {
		return nil, errors.New("delegation drain requires foreground ownership")
	}
	gate := admission.holder.gate
	gate.mu.Lock()
	defer gate.mu.Unlock()
	index := slices.IndexFunc(gate.state.reservations[admission.holder.sessionID], func(holder *reservation) bool {
		return holder.identity == admission.holder
	})
	if index < 0 {
		return nil, errors.New("foreground admission has ended")
	}
	holder := gate.state.reservations[admission.holder.sessionID][index]
	if holder.kind != reservationForeground {
		return nil, errors.New("foreground is already draining delegation")
	}
	holder.kind = reservationForegroundDelegationDrain
	gate.publishBusyLocked()
	return &ForegroundDelegationDrain{admission: admission.Clone()}, nil
}

// Lease waits for the session's relay lease and takes it for this
// admission, or returns ctx's error.
func (s SessionAdmission) Lease(ctx context.Context, sessionID string) (*RelayLeaseAdmission, error) {
	gate, admitted := s.GateAndSession()
	if sessionID != admitted {
		return nil, errors.New("relay lease admission belongs to another session")
	}
	for {
		changed := gate.busy.Changed()
		gate.mu.Lock()
		state := &gate.state
		var label l10n.Text
		if s.foreground != nil {
			index := slices.IndexFunc(state.reservations[sessionID], func(holder *reservation) bool {
				return holder.identity == s.foreground.holder
			})
			if index < 0 {
				gate.mu.Unlock()
				return nil, errors.New("foreground admission has ended")
			}
			if state.reservations[sessionID][index].kind != reservationForeground {
				gate.mu.Unlock()
				return nil, errors.New("foreground relay ownership is yielded to delegation drain")
			}
			label = s.foreground.holder.label
		} else {
			holder := s.background.holderLocked()
			if holder == nil {
				gate.mu.Unlock()
				return nil, errors.New("relay lease admission has ended")
			}
			if holder.cancelled.Load() {
				gate.mu.Unlock()
				return nil, fmt.Errorf("%s was cancelled before taking its relay lease", holder.work.Label())
			}
			if !holder.work.ActsOnWorker() {
				gate.mu.Unlock()
				return nil, fmt.Errorf("%s shares the session and cannot take its relay", holder.work.Label())
			}
			label = holder.work.labelText()
		}
		_, leased := state.leases[sessionID]
		if !leased && (s.foreground == nil || len(state.busy[sessionID]) == 0) {
			state.leases[sessionID] = label
			gate.mu.Unlock()
			return &RelayLeaseAdmission{admission: s.Clone(), Label: string(label)}, nil
		}
		gate.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// ForegroundDelegationDrain is a temporary phase of the same foreground
// identity. Closing the phase refuses new delivery and preempts admitted
// delivery; source reacquisition waits for its holders and leases to
// return. Close it on every path, cancellation and unwinding included.
type ForegroundDelegationDrain struct {
	admission *ForegroundAdmission
	closed    atomic.Bool
}

// Close ends the drain (Rust's Drop): the reservation is foreground again
// and admitted background work is cancelled.
func (d *ForegroundDelegationDrain) Close() {
	if d == nil || !d.closed.CompareAndSwap(false, true) {
		return
	}
	holder := d.admission.holder
	gate := holder.gate
	gate.mu.Lock()
	for _, reservation := range gate.state.reservations[holder.sessionID] {
		if reservation.identity == holder {
			reservation.kind = reservationForeground
			break
		}
	}
	for _, background := range gate.state.busy[holder.sessionID] {
		background.cancelled.Store(true)
	}
	gate.publishBusyLocked()
	gate.mu.Unlock()
	d.admission.Release()
}

// RelayLeaseAdmission is retained by the actor until it has applied the
// lease return. Admission cannot end before the relay is available.
type RelayLeaseAdmission struct {
	admission SessionAdmission
	Label     string
	released  atomic.Bool
}

// Release returns the lease (Rust's Drop), then the admission it held.
func (l *RelayLeaseAdmission) Release() {
	if l == nil || !l.released.CompareAndSwap(false, true) {
		return
	}
	gate, session := l.admission.GateAndSession()
	gate.mu.Lock()
	delete(gate.state.leases, session)
	gate.publishBusyLocked()
	gate.mu.Unlock()
	l.admission.Release()
}

// ObservationSender is the sending side of a per-session latest-state
// mailbox shared by the two background policies. A capacity-one wake
// channel never queues an observation history. Clones share it; the
// receiver sees the end once every sender is closed.
type ObservationSender[T any] struct {
	channel *observationChannel[T]
	closed  atomic.Bool
}

// ObservationReceiver is the receiving side of an observation channel.
type ObservationReceiver[T any] struct {
	channel *observationChannel[T]
}

type observationChannel[T any] struct {
	mu      sync.Mutex
	values  map[string]T
	ready   []string
	wake    chan struct{}
	senders int
	// receiverClosed: closure discards disposable observations.
	receiverClosed bool
}

func NewObservationChannel[T any]() (*ObservationSender[T], *ObservationReceiver[T]) {
	channel := &observationChannel[T]{values: map[string]T{}, wake: make(chan struct{}, 1), senders: 1}
	return &ObservationSender[T]{channel: channel}, &ObservationReceiver[T]{channel: channel}
}

func (s *ObservationSender[T]) Clone() *ObservationSender[T] {
	s.channel.mu.Lock()
	s.channel.senders++
	s.channel.mu.Unlock()
	return &ObservationSender[T]{channel: s.channel}
}

// Close gives this sender up; the receiver sees the end after the last.
func (s *ObservationSender[T]) Close() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	s.channel.mu.Lock()
	defer s.channel.mu.Unlock()
	s.channel.senders--
	if s.channel.senders == 0 {
		close(s.channel.wake)
	}
}

// Send stores observation as the session's latest, merging the one still
// pending into it.
func (s *ObservationSender[T]) Send(sessionID string, observation T, merge func(previous T, observation *T)) {
	if s.closed.Load() {
		return
	}
	channel := s.channel
	channel.mu.Lock()
	defer channel.mu.Unlock()
	if channel.receiverClosed {
		return
	}
	if previous, ok := channel.values[sessionID]; ok {
		merge(previous, &observation)
	} else {
		channel.ready = append(channel.ready, sessionID)
	}
	channel.values[sessionID] = observation
	// Full means a wake is already pending.
	select {
	case channel.wake <- struct{}{}:
	default:
	}
}

func (r *ObservationReceiver[T]) TryRecv() (T, bool) {
	channel := r.channel
	channel.mu.Lock()
	defer channel.mu.Unlock()
	var zero T
	if len(channel.ready) == 0 {
		return zero, false
	}
	session := channel.ready[0]
	channel.ready = channel.ready[1:]
	value, ok := channel.values[session]
	delete(channel.values, session)
	return value, ok
}

// Recv waits for the next session's latest observation; false once every
// sender is closed and nothing is pending, or when ctx ends.
func (r *ObservationReceiver[T]) Recv(ctx context.Context) (T, bool) {
	for {
		if observation, ok := r.TryRecv(); ok {
			return observation, true
		}
		select {
		case _, open := <-r.channel.wake:
			if !open {
				return r.TryRecv()
			}
		case <-ctx.Done():
			var zero T
			return zero, false
		}
	}
}

// Close drops the receiver: later observations are discarded.
func (r *ObservationReceiver[T]) Close() {
	r.channel.mu.Lock()
	r.channel.receiverClosed = true
	r.channel.mu.Unlock()
}
