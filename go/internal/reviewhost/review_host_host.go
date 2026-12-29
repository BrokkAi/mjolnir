// Port of mj-review-host/src/review_host/host.rs.

package reviewhost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// TurnReviewHost is a handle on the review host. Cheap to copy; every method
// is a message.
type TurnReviewHost struct {
	Events *async.Unbounded[HostEvent]
	Shared *HostShared
}

// ViewKey is a review view's key in HostShared.Views: the session and then
// the review key (Rust's `(String, String)`). A review in preparation or an
// operation in flight has a placeholder view whose key starts with `~`, after
// every review's.
type ViewKey struct {
	SessionID string
	ReviewKey string
}

// HostShared is what surfaces read without waiting for the host's task.
type HostShared struct {
	// Mu guards Views.
	Mu sync.Mutex
	// Views is every open review's view, by session and then review key. Rust
	// keeps a BTreeMap; readers sort by (SessionID, ReviewKey).
	Views   map[ViewKey]wiretypes.RuntimeReviewView
	Changed func()
	// Settled is called when the host's startup recovery ends and when the
	// host stops. They change what the host admits, not any surface view, so
	// it is not `Changed`: a surface republishes on Changed.
	Settled func()
	// Shutdown is the result of the one shutdown (nil is Ok).
	Shutdown async.OnceCell[error]
	// Stopping is set when the daemon asks the host to stop, before the
	// host's task ends. A host gone without it set stopped on its own.
	Stopping atomic.Bool
	nextHold atomic.Uint64
}

// String is Rust's Debug.
func (h TurnReviewHost) String() string { return "TurnReviewHost" }

// NotifySessionSuspended reconciles check-in cards after a committed stop.
func (h TurnReviewHost) NotifySessionSuspended(ctx context.Context, sessionID string) error {
	reply, answer := async.NewOneshot[error]()
	if err := sendHostEvent(h.Events, HostEventSessionSuspended{SessionID: sessionID, Reply: reply}); err != nil {
		return err
	}
	result, err := answer.Recv(ctx)
	if err != nil {
		return err
	}
	return result
}

func (h TurnReviewHost) RecordSupervisorCheckin(sessionID string) {
	_ = h.Events.Send(HostEventRecordSupervisorCheckin{SessionID: sessionID})
}

// RecordRootCheckin persists the exact root and round before returning.
func (h TurnReviewHost) RecordRootCheckin(ctx context.Context, sessionID, root string, round uint32) error {
	reply, answer := async.NewOneshot[error]()
	if err := sendHostEvent(h.Events, HostEventRecordRootCheckin{SessionID: sessionID, Root: root, Round: round, Reply: reply}); err != nil {
		return err
	}
	result, err := answer.Recv(ctx)
	if err != nil {
		return err
	}
	return result
}

// RespondReviewCheckin atomically records the answer and its root unlock.
func (h TurnReviewHost) RespondReviewCheckin(ctx context.Context, in store.RespondDecisionInput, root string, round uint32) (store.RespondDecisionOutcome, error) {
	reply, answer := async.NewOneshot[async.Result[store.RespondDecisionOutcome]]()
	if err := sendHostEvent(h.Events, HostEventRespondReviewCheckin{In: in, Root: root, Round: round, Reply: reply}); err != nil {
		return store.RespondDecisionOutcome{}, err
	}
	result, err := answer.Recv(ctx)
	if err != nil {
		return store.RespondDecisionOutcome{}, err
	}
	return result.Value, result.Err
}

func (h TurnReviewHost) ProposeReviewCheckin(ctx context.Context, in store.ProposeDecisionInput) (store.ProposeDecisionOutcome, error) {
	reply, answer := async.NewOneshot[async.Result[store.ProposeDecisionOutcome]]()
	if err := sendHostEvent(h.Events, HostEventProposeReviewCheckin{In: in, Reply: reply}); err != nil {
		return store.ProposeDecisionOutcome{}, err
	}
	result, err := answer.Recv(ctx)
	if err != nil {
		return store.ProposeDecisionOutcome{}, err
	}
	return result.Value, result.Err
}
func (h TurnReviewHost) WithdrawReviewCheckin(ctx context.Context, sessionID, decisionID, root string, round uint32) (store.WithdrawDecisionOutcome, error) {
	reply, answer := async.NewOneshot[async.Result[store.WithdrawDecisionOutcome]]()
	if err := sendHostEvent(h.Events, HostEventWithdrawReviewCheckin{SessionID: sessionID, DecisionID: decisionID, Root: root, Round: round, Reply: reply}); err != nil {
		return store.WithdrawDecisionOutcome{}, err
	}
	result, err := answer.Recv(ctx)
	if err != nil {
		return store.WithdrawDecisionOutcome{}, err
	}
	return result.Value, result.Err
}

// SpawnIn is the same, against a caller-supplied environment. config is read
// at each trigger decision.
func SpawnIn(control sessionruntime.SessionManagerControl, config ReviewConfigSource, environment ReviewEnvironment) TurnReviewHost {
	return SpawnInNotifying(control, config, environment, func() {}, func() {})
}

// SpawnInNotifying starts the host's task and the persistence lane's, and
// calls changed whenever a surface view is added, changed or removed, and
// settled when its startup recovery ends or it stops.
func SpawnInNotifying(control sessionruntime.SessionManagerControl, config ReviewConfigSource, environment ReviewEnvironment, changed func(), settled func()) TurnReviewHost {
	return spawnInNotifying(control, config, environment, changed, settled, 0)
}

func spawnInNotifying(control sessionruntime.SessionManagerControl, config ReviewConfigSource, environment ReviewEnvironment, changed func(), settled func(), retryDelay time.Duration) TurnReviewHost {
	events := async.NewUnbounded[HostEvent]()
	persistence := async.NewUnbounded[PersistenceRequest]()
	shared := &HostShared{
		Views:   map[ViewKey]wiretypes.RuntimeReviewView{},
		Changed: changed,
		Settled: settled,
	}
	host := TurnReviewHost{Events: events, Shared: shared}
	persistenceTask := core.Spawn(func() struct{} {
		PersistenceLoop(context.Background(), environment, events, persistence)
		return struct{}{}
	})
	// The restart sweep is the first operation in the same FIFO lane that
	// records new active reviews, so it cannot clear a review that opened
	// while the sweep was still running.
	if err := persistence.Send(PersistenceRequestSweepInterrupted{}); err != nil {
		panic("new review persistence lane accepts its initial sweep")
	}
	state := &HostState{
		retryDelay:                 retryDelay,
		Control:                    control,
		Config:                     config,
		Environment:                environment,
		Shared:                     shared,
		Events:                     events,
		Persistence:                persistence,
		PersistenceTask:            persistenceTask,
		ChildClosures:              NewChildClosures(events),
		ChildClosureOwners:         map[uint64]*ChildClose{},
		Reviews:                    map[ReviewKey]*ReviewSlot{},
		Preparations:               map[uint64]*Preparation{},
		Operations:                 map[uint64]*Operation{},
		PendingOpen:                map[ReviewKey]*PendingOpen{},
		Closing:                    map[ReviewKey]struct{}{},
		AwaitingCapturePersistence: map[ReviewKey][]core.ReviewRequest{},
		ReviewState:                map[string]*SessionReviews{},
		Loading:                    map[string][]HostEvent{},
		Sessions:                   map[string]*SessionWatch{},
		ReviewOpen:                 map[string]*ReviewOpenSync{},
	}
	ctx, stop := context.WithCancel(context.Background())
	spawnTask("review host", func() {
		// Whatever the host started stops with it, as the tasks of a stopped
		// Rust host find their channels closed.
		defer state.notifySettled()
		defer stop()
		HostLoop(ctx, state, events)
	})
	return host
}

// RetainSessions prunes the retained last-views to the live session set. The
// daemon calls this from its reconcile so a stopped or destroyed session's
// transcript is released rather than retained in `sessions` forever.
func (h TurnReviewHost) RetainSessions(live map[string]struct{}) {
	_ = h.Events.Send(HostEventRetain{Live: live})
}

// Observe reports one session's latest view. This is the trigger's only
// input.
func (h TurnReviewHost) Observe(sessionID string, view *client.ManagedSessionView) {
	// Retain the latest reviewer questions without blocking the daemon's
	// update loop.
	event := HostEventView{SessionID: sessionID}
	if view.Snapshot != nil {
		operational := view.Snapshot.Operational.Get()
		if operational.RelayProtocolVersion != nil {
			protocol := *operational.RelayProtocolVersion
			event.Protocol = &protocol
		}
		reviewOpen := operational.ReviewOpen
		event.WorkerReviewOpen = &reviewOpen
		event.ReviewTools = operational.ReviewTools
		materialized := view.Snapshot.Materialized
		event.Snapshot = &materialized
	}
	_ = h.Events.Send(event)
}

// ask sends a request that carries a reply to the host and waits for the
// reply. A host that stopped, before or while the caller waited, is a
// core.Refusal; a caller that gave up is told so.
func (h TurnReviewHost) ask(ctx context.Context, request func(reply *async.OneshotSender[async.Result[any]]) HostEvent) (any, error) {
	reply, answer := async.NewOneshot[async.Result[any]]()
	if err := sendHostEvent(h.Events, request(reply)); err != nil {
		return nil, StartRefusal("the review host stopped")
	}
	result, err := answer.Recv(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, StartRefusal("the review host stopped")
	}
	return result.Value, result.Err
}

// BeginPush starts a push review. The host reports refusals as core.Refusal.
func (h TurnReviewHost) BeginPush(ctx context.Context, sessionID string, scope ReviewScope) (any, error) {
	return h.BeginPushWithBase(ctx, sessionID, scope, true)
}

// BeginPushWithBase starts a push review, naming whether it is reviewed
// against the default branch when the session has no stacked base of its own.
// The host reports refusals as core.Refusal.
func (h TurnReviewHost) BeginPushWithBase(ctx context.Context, sessionID string, scope ReviewScope, defaultBase bool) (any, error) {
	return h.ask(ctx, func(reply *async.OneshotSender[async.Result[any]]) HostEvent {
		return HostEventStartPush{SessionID: sessionID, Scope: scope, DefaultBase: defaultBase, Reply: reply}
	})
}

// OverridePush declines findings of a push review. The error is a
// core.Refusal.
func (h TurnReviewHost) OverridePush(ctx context.Context, sessionID string, path *string, overrides []core.ReviewOverride) (any, error) {
	return h.ask(ctx, func(reply *async.OneshotSender[async.Result[any]]) HostEvent {
		return HostEventOverridePush{SessionID: sessionID, Path: path, Overrides: overrides, Reply: reply}
	})
}

// SetPushBase moves a push review base. The host reports refusals as core.Refusal.
func (h TurnReviewHost) SetPushBase(ctx context.Context, sessionID string, commit string, path *string) (any, error) {
	return h.ask(ctx, func(reply *async.OneshotSender[async.Result[any]]) HostEvent {
		return HostEventSetPushBase{SessionID: sessionID, Commit: commit, Path: path, Reply: reply}
	})
}

// Start is a person's review of every workspace repository: `/review`,
// `mj review start` and `POST /review` name no repository. It runs whether or
// not the session is reviewed before push.
func (h TurnReviewHost) Start(ctx context.Context, sessionID string) error {
	_, err := h.BeginPush(ctx, sessionID, ReviewScopeWorkspace{})
	return err
}

// ConfirmReviewOpen waits until the session's worker has journaled that a
// review is open.
//
// The host is the one serialized publisher of `review_open`, so this waits
// through any publication already in flight (including a stale close) and
// resolves only after `SetReviewOpen { open: true }` commits. A failed
// attempt also resolves the caller, so a disconnected worker never blocks a
// `RequestReview`; the next view retries the publication.
func (h TurnReviewHost) ConfirmReviewOpen(ctx context.Context, sessionID string) {
	reply, answer := async.NewOneshot[struct{}]()
	if err := sendHostEvent(h.Events, HostEventConfirmReviewOpen{SessionID: sessionID, Reply: reply}); err != nil {
		return
	}
	_, _ = answer.Recv(ctx)
}

// HasOpenReview is whether sessionID has a review open. The host's own slots
// answer, so callers never infer this from a copy of the review views. A
// session with an open review is waiting for its verdict. The error is an
// OpenReviewUnknown.
func (h TurnReviewHost) HasOpenReview(ctx context.Context, sessionID string) (bool, error) {
	return h.queryReview(ctx, sessionID, 0)
}

// HoldSettlement keeps new pushes waiting if the review is closed.
// Always call release when finished.
func (h TurnReviewHost) HoldSettlement(ctx context.Context, sessionID string) (bool, func(), error) {
	token := h.Shared.nextHold.Add(1)
	release := func() {
		// A stopped host has already discarded its holds.
		_ = sendHostEvent(h.Events, releaseSettlement{token})
	}
	open, err := h.queryReview(ctx, sessionID, token)
	if err != nil || open {
		// Cancellation may have raced a grant whose reply we never read.
		if err != nil {
			release()
		}
		return open, func() {}, err
	}
	return false, release, nil
}

func (h TurnReviewHost) queryReview(ctx context.Context, sessionID string, token uint64) (bool, error) {
	reply, answer := async.NewOneshot[async.Result[bool]]()
	if err := sendHostEvent(h.Events, HostEventHasOpenReview{SessionID: sessionID, hold: token, Reply: reply}); err != nil {
		return false, h.stopped()
	}
	result, err := answer.Recv(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, h.stopped()
	}
	if result.Err != nil {
		return false, result.Err
	}
	return result.Value, nil
}

// stopped is why the host's task no longer answers.
func (h TurnReviewHost) stopped() OpenReviewUnknown {
	if h.Shared.Stopping.Load() {
		return OpenReviewUnknown{Kind: OpenReviewUnknownKindShuttingDown}
	}
	return OpenReviewUnknown{Kind: OpenReviewUnknownKindHostStopped}
}

// FailStartupRecovery puts the host in the state a failed startup recovery
// leaves it in. For tests; compiled always, so that the daemon's tests reach
// it.
func (h TurnReviewHost) FailStartupRecovery(errorText string) {
	_ = h.Events.Send(HostEventStartupRecoveryFailed{Error: errorText})
}

// CloseChild hands a finished reviewer child to the host's closer. The host
// retries the close with backoff until it succeeds; callers must not close the
// child again themselves.
func (h TurnReviewHost) CloseChild(childSessionID string) {
	_ = h.Events.Send(HostEventCloseChild{ChildSessionID: childSessionID})
}

// ChildEnded reports that a reviewer child's session ended (stopped,
// destroyed or failed). The daemon's record owner calls this once per such
// transition. A role that already has an outcome, and a child no open group
// tracks, are left alone.
func (h TurnReviewHost) ChildEnded(childSessionID string, reason l10n.Message) {
	_ = h.Events.Send(HostEventChildEnded{ChildSessionID: childSessionID, Reason: reason})
}

// ReviewerFinished reports a reviewer's handback (answer nil: it finished
// without calling handback).
func (h TurnReviewHost) ReviewerFinished(ctx context.Context, sessionID string, childSessionID string, answer *string) error {
	var report ReviewerReport = ReviewerReportFailed{Reason: l10n.Msg("the reviewer finished without calling handback")}
	if answer != nil {
		report = ReviewerReportAnswer{Text: *answer}
	}
	return h.reportReviewer(ctx, sessionID, childSessionID, report)
}

// ReviewerEndedWithoutHandback reports that a reviewer's turn ended with no
// handback and says how the turn ended. A turn that was interrupted or
// rejected is not a reviewer that forgot to hand back, so the caller words
// the reason from the turn.
func (h TurnReviewHost) ReviewerEndedWithoutHandback(ctx context.Context, sessionID string, childSessionID string, reason l10n.Message) error {
	return h.reportReviewer(ctx, sessionID, childSessionID, ReviewerReportFailed{Reason: reason})
}

func (h TurnReviewHost) reportReviewer(ctx context.Context, sessionID string, childSessionID string, report ReviewerReport) error {
	reply, result := async.NewOneshot[error]()
	if err := sendHostEvent(h.Events, HostEventReviewerFinished{
		SessionID:      sessionID,
		ChildSessionID: childSessionID,
		Report:         report,
		Reply:          reply,
	}); err != nil {
		return errors.New("review host stopped")
	}
	saved, err := result.Recv(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("review host stopped")
	}
	return saved
}

// Resolve handles a legacy serialized resolution request. Only before-push
// cancellation remains valid; ordinary turn reviews resolve themselves.
func (h TurnReviewHost) Resolve(ctx context.Context, sessionID string, resolution core.Resolution) error {
	reply, answer := async.NewOneshot[error]()
	if err := sendHostEvent(h.Events, HostEventResolve{SessionID: sessionID, Resolution: resolution, Reply: reply}); err != nil {
		return errors.New("the review host stopped")
	}
	resolved, err := answer.Recv(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("the review host stopped")
	}
	return resolved
}

// Shutdown stops accepting review work and drains the ordered persistence
// lane before the daemon shuts its database writer down.
func (h TurnReviewHost) Shutdown(ctx context.Context) error {
	h.Shared.Stopping.Store(true)
	result, completed := h.Shared.Shutdown.GetOrInit(ctx, func(ctx context.Context) (error, bool) {
		reply, answer := async.NewOneshot[error]()
		if err := sendHostEvent(h.Events, HostEventShutdown{Reply: reply}); err != nil {
			return errors.New("the review host stopped"), true
		}
		drained, err := answer.Recv(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false
			}
			return errors.New("the review host stopped during shutdown"), true
		}
		return drained, true
	})
	if !completed {
		return ctx.Err()
	}
	return result
}

// sortedViews is the published views of the sessions that match, in the
// order Rust's BTreeMap keeps them: by session, then by review key.
func (h TurnReviewHost) sortedViews(matches func(sessionID string) bool) []wiretypes.RuntimeReviewView {
	h.Shared.Mu.Lock()
	defer h.Shared.Mu.Unlock()
	keys := make([]ViewKey, 0, len(h.Shared.Views))
	for key := range h.Shared.Views {
		if matches(key.SessionID) {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b ViewKey) int {
		return ReviewKey{SessionID: a.SessionID, ReviewID: a.ReviewKey}.Compare(ReviewKey{SessionID: b.SessionID, ReviewID: b.ReviewKey})
	})
	views := make([]wiretypes.RuntimeReviewView, len(keys))
	for index, key := range keys {
		views[index] = h.Shared.Views[key]
	}
	return views
}

// Views is every open review, for a snapshot a surface renders: a session's
// reviews together, each with a placeholder for one still being prepared.
func (h TurnReviewHost) Views() []wiretypes.RuntimeReviewView {
	return h.sortedViews(func(string) bool { return true })
}

// View is one session's review, if it has one: its first, or a placeholder
// when it has only a review in preparation.
func (h TurnReviewHost) View(sessionID string) (wiretypes.RuntimeReviewView, bool) {
	views := h.ViewsOf(sessionID)
	if len(views) == 0 {
		return wiretypes.RuntimeReviewView{}, false
	}
	return views[0], true
}

// ViewsOf is every review of one session that a surface shows.
func (h TurnReviewHost) ViewsOf(sessionID string) []wiretypes.RuntimeReviewView {
	return h.sortedViews(func(session string) bool { return session == sessionID })
}

// QuestionTarget is the reviewer child and question an elicitation id of a
// reviewer's question names, when the session's open review owns that child.
func (h TurnReviewHost) QuestionTarget(ctx context.Context, sessionID string, elicitationID string) (QuestionTarget, bool) {
	child, question, parsed := wiretypes.ParseReviewerQuestionID(elicitationID)
	if !parsed {
		return QuestionTarget{}, false
	}
	reply, result := async.NewOneshot[*QuestionTarget]()
	if err := sendHostEvent(h.Events, HostEventQuestionTarget{
		SessionID:      sessionID,
		ChildSessionID: child,
		QuestionID:     question,
		Reply:          reply,
	}); err != nil {
		return QuestionTarget{}, false
	}
	target, err := result.Recv(ctx)
	if err != nil || target == nil {
		return QuestionTarget{}, false
	}
	return *target, true
}

// OpenReviewUnknownKind is why the host could not say whether a session has
// an open review.
type OpenReviewUnknownKind int

const (
	// OpenReviewUnknownKindRecoveryFailed: its startup recovery failed and it
	// did not restore this session. Reason says why.
	OpenReviewUnknownKindRecoveryFailed OpenReviewUnknownKind = iota
	// OpenReviewUnknownKindNotReady: its startup sweep has not finished
	// restoring reviews yet.
	OpenReviewUnknownKindNotReady
	// OpenReviewUnknownKindShuttingDown: the daemon is stopping; the next
	// daemon restores open reviews.
	OpenReviewUnknownKindShuttingDown
	// OpenReviewUnknownKindHostStopped: the host task ended while the daemon
	// was still running.
	OpenReviewUnknownKindHostStopped
)

// OpenReviewUnknown is why the host could not say whether a session has an
// open review: a kind and, for a failed recovery, its reason. It is an error
// and comparable (Rust's derived PartialEq).
type OpenReviewUnknown struct {
	Kind   OpenReviewUnknownKind
	Reason string
}

// OpenReviewUnknownRecoveryFailed is `OpenReviewUnknown::RecoveryFailed`.
func OpenReviewUnknownRecoveryFailed(reason string) OpenReviewUnknown {
	return OpenReviewUnknown{Kind: OpenReviewUnknownKindRecoveryFailed, Reason: reason}
}

// Error is Rust's Debug, which is all the enum has.
func (u OpenReviewUnknown) Error() string {
	switch u.Kind {
	case OpenReviewUnknownKindRecoveryFailed:
		return "RecoveryFailed(" + core.RustDebugString(u.Reason) + ")"
	case OpenReviewUnknownKindNotReady:
		return "NotReady"
	case OpenReviewUnknownKindShuttingDown:
		return "ShuttingDown"
	case OpenReviewUnknownKindHostStopped:
		return "HostStopped"
	default:
		panic(fmt.Sprintf("unclassified open review unknown kind %d", u.Kind))
	}
}
