// Port of mj-daemon/src/daemon/attention.rs.

// The sole person-facing classification, applied at the common runtime publication.

package daemon

import (
	"context"
	"encoding/json"
	"iter"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// The Activity window owns a parked root's badge. Answers have a
// separate dismissal lifetime and can outlive both reading and eviction.
func unreadParkedCompletions(p *wiretypes.RuntimeProjection, feed *core.ActivityFeed) map[string][]core.NotificationStackEntry {
	if feed == nil {
		return nil
	}
	entries := make(map[string][]core.NotificationStackEntry)
	for i := range feed.Entries {
		e := &feed.Entries[i]
		if e.Seq > feed.ReadThroughSeq && e.Completion != nil && parkedRoot(p.Records.GetShared(e.SessionID), &p.Subagents) {
			entries[e.SessionID] = append(entries[e.SessionID], *e.Completion)
		}
	}
	return entries
}

// keepFormOccurrences fills in what forms no longer say about when each request
// was raised, from the previous publication. The store forgets that as it
// records the answer, before the worker stops showing the request. A request's
// identity includes it, so it lasts until the request leaves the list.
func keepFormOccurrences(previous, forms []core.ActivityFeedEntry) {
	for i := range forms {
		form := &forms[i]
		if form.OccurrenceSeq != 0 && form.CreatedAtMs != 0 {
			continue
		}
		slot := core.FormSlotKey(form.Holder, form.Native, form.RequestID)
		for _, held := range previous {
			if core.FormSlotKey(held.Holder, held.Native, held.RequestID) != slot || core.FormOccurrenceChanged(held, *form) {
				continue
			}
			if form.OccurrenceSeq == 0 {
				form.OccurrenceSeq = held.OccurrenceSeq
			}
			if form.CreatedAtMs == 0 {
				form.CreatedAtMs = held.CreatedAtMs
			}
			break
		}
	}
}

// Only publication calls this rule. Raw owner views are compared before attention
// is overlaid, so the overlay cannot make an unchanged input appear dirty.
func updateAttention(previous, next *wiretypes.RuntimeProjection, committed *store.CommittedState, before, feed *core.ActivityFeed) {
	global := !previous.Metadata.Config.Equal(next.Metadata.Config, deepEqualValues[core.Config])
	ids := map[string]struct{}{}
	if global {
		for _, keys := range []iter.Seq[string]{
			previous.Records.Keys(), next.Records.Keys(),
			previous.NativeAgents.Keys(), next.NativeAgents.Keys(),
		} {
			for id := range keys {
				ids[id] = struct{}{}
			}
		}
	} else {
		for _, changes := range []iter.Seq[string]{
			changedKeys(previous.Records.Changes(next.Records, deepEqualValues[core.SessionRecord])),
			changedKeys(previous.Subagents.Changes(next.Subagents, deepEqualValues[core.SubagentMetadata])),
			changedKeys(previous.Sessions.Changes(next.Sessions, wiretypes.RuntimeSessionViewEqual)),
			changedKeys(previous.Transcripts.Changes(next.Transcripts, sessionTailsEqual)),
			changedKeys(previous.NativeAgents.Changes(next.NativeAgents, deepEqualValues[core.NativeAgentSummary])),
			changedKeys(previous.Moves.Changes(next.Moves, deepEqualValues[core.MoveOperation])),
		} {
			for id := range changes {
				ids[id] = struct{}{}
			}
		}
		if !reflect.DeepEqual(previous.Metadata.Lifecycles, next.Metadata.Lifecycles) {
			for _, operations := range [][]wiretypes.RuntimeLifecycleView{previous.Metadata.Lifecycles, next.Metadata.Lifecycles} {
				for _, operation := range operations {
					ids[operation.SessionID] = struct{}{}
				}
			}
		}
		if !reflect.DeepEqual(previous.Metadata.Reviews, next.Metadata.Reviews) {
			before := projectActivityReviewsBySession(previous.Metadata.Reviews)
			after := projectActivityReviewsBySession(next.Metadata.Reviews)
			for _, group := range []map[string][]*wiretypes.RuntimeReviewView{before, after} {
				for id, reviews := range group {
					if reflect.DeepEqual(before[id], after[id]) {
						continue
					}
					ids[id] = struct{}{}
					for _, review := range reviews {
						for _, question := range review.Questions {
							ids[question.Role] = struct{}{}
						}
					}
				}
			}
		}
		for id, card := range previous.DecisionCards.Changes(next.DecisionCards, deepEqualValues[core.DecisionCard]) {
			if old := previous.DecisionCards.GetShared(id); old != nil {
				ids[old.SessionID] = struct{}{}
			}
			if card != nil {
				ids[card.SessionID] = struct{}{}
			}
		}
		type busy struct {
			working            bool
			idle               bool
			subtreeIdle        bool
			descendantsBusy    bool
			workingDescendants int
			reviewWorking      bool
		}
		busyOf := func(verdict *wiretypes.SessionVerdict) (busy, bool) {
			if verdict == nil {
				return busy{}, false
			}
			return busy{verdict.Working, verdict.OwnIdle, verdict.SubtreeIdle, verdict.DescendantsBusy, verdict.WorkingDescendants, verdict.ReviewWorking}, true
		}
		for id, nextVerdict := range previous.Verdicts.Changes(next.Verdicts, sessionVerdictsEqual) {
			beforeBusy, beforeOK := busyOf(previous.Verdicts.GetShared(id))
			afterBusy, afterOK := busyOf(nextVerdict)
			if beforeOK != afterOK || beforeBusy != afterBusy {
				ids[id] = struct{}{}
			}
		}
	}
	for id, ordinal := range next.ActivityCutoffs {
		if previous.ActivityCutoffs[id] != ordinal {
			ids[id] = struct{}{}
		}
	}
	// Include parked ancestors even if only a child changed. Publication
	// can also arrive after retirement or evict an item without a new cutoff.
	var parked map[string][]core.NotificationStackEntry
	if before != feed || len(ids) > 0 {
		parked = unreadParkedCompletions(next, feed)
	}
	if before != feed {
		for id := range unreadParkedCompletions(next, before) {
			ids[id] = struct{}{}
		}
		for id := range parked {
			ids[id] = struct{}{}
		}
	}
	next.ActivityMutedCards = previous.ActivityMutedCards
	next.ActivityForms = previous.ActivityForms
	next.LiveFormSessions = previous.LiveFormSessions
	if len(ids) == 0 {
		next.Metadata.UnreadFrontiers = previous.Metadata.UnreadFrontiers
		next.Metadata.NotificationDismissals = previous.Metadata.NotificationDismissals
		next.Metadata.SessionAttention = previous.Metadata.SessionAttention
		next.Metadata.FormHolders = previous.Metadata.FormHolders
		var cards core.SnapshotMap[string, wiretypes.NotificationCard]
		if previous.Metadata.NotificationCards != nil {
			cards = *previous.Metadata.NotificationCards
		}
		next.Metadata.NotificationCards = &cards
		return
	}
	for id := range maps.Clone(ids) {
		for _, projection := range []*wiretypes.RuntimeProjection{previous, next} {
			current := id
			if native := projection.NativeAgents.GetShared(id); native != nil {
				current = native.Agent.OwnerSessionID
			}
			seen := map[string]struct{}{}
			for {
				if _, visited := seen[current]; visited {
					break
				}
				seen[current] = struct{}{}
				ids[current] = struct{}{}
				parent := projection.Subagents.GetShared(current)
				if parent == nil {
					break
				}
				current = parent.ParentSessionID
			}
		}
	}
	projected := projectStates(next, ids, committed, parked)
	next.ActivityForms = projected.forms
	keepFormOccurrences(previous.ActivityForms, next.ActivityForms)
	next.Metadata.FormHolders = previous.Metadata.FormHolders
	next.Metadata.SessionAttention = previous.Metadata.SessionAttention
	next.Metadata.NotificationDismissals = previous.Metadata.NotificationDismissals
	next.Metadata.UnreadFrontiers = previous.Metadata.UnreadFrontiers
	var publishedCards core.SnapshotMap[string, wiretypes.NotificationCard]
	if previous.Metadata.NotificationCards != nil {
		publishedCards = *previous.Metadata.NotificationCards
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if projected.liveFormSessions[id] {
			next.LiveFormSessions.Insert(id, struct{}{})
		} else {
			next.LiveFormSessions.Remove(id)
		}
		if card, ok := projected.muted[id]; ok {
			next.ActivityMutedCards.Insert(id, card)
		} else {
			next.ActivityMutedCards.Remove(id)
		}
		if card, ok := projected.cards[id]; ok {
			if held := publishedCards.GetShared(id); held == nil || !reflect.DeepEqual(*held, card) {
				publishedCards.Insert(id, card)
			}
		} else {
			publishedCards.Remove(id)
		}
		if holder, ok := projected.holders[id]; ok {
			if held := next.Metadata.FormHolders.GetShared(id); held == nil || *held != holder {
				next.Metadata.FormHolders.Insert(id, holder)
			}
		} else {
			next.Metadata.FormHolders.Remove(id)
		}
		if frontier, ok := unreadFrontier(next, id); ok {
			if held := next.Metadata.UnreadFrontiers.GetShared(id); held == nil || *held != frontier {
				next.Metadata.UnreadFrontiers.Insert(id, frontier)
			}
		} else {
			next.Metadata.UnreadFrontiers.Remove(id)
		}
		if target, ok := projected.targets[id]; ok && target != nil {
			if held := next.Metadata.NotificationDismissals.GetShared(id); held == nil || !reflect.DeepEqual(*held, target) {
				next.Metadata.NotificationDismissals.Insert(id, target)
			}
		} else {
			next.Metadata.NotificationDismissals.Remove(id)
		}
		if state, ok := projected.states[id]; ok {
			if held := next.Metadata.SessionAttention.GetShared(id); held == nil || *held != state {
				next.Metadata.SessionAttention.Insert(id, state)
			}
		} else {
			next.Metadata.SessionAttention.Remove(id)
		}
	}
	next.Metadata.NotificationCards = &publishedCards
}

// Read receipts are durable before the worker reclaims any entries. The
// publication filters them immediately; losing a prune only delays cleanup.
// pruneSubmitCount counts the prune submissions started. Rust's
// `PRUNE_SUBMIT_COUNT` exists under `cfg(test)` only; Go has no such switch,
// so the counter is always kept and only a test reads it.
var pruneSubmitCount atomic.Int64

// fencedPrune is a prune whose submission was fenced: the session and the
// frontier it was read through.
type fencedPrune struct {
	id      string
	through uint64
}

func pruneReadNotifications(ctx context.Context, state *RuntimeState, cancellation context.Context) error {
	// Either end stops the loop; Rust has only the cancellation token.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(cancellation, cancel)()
	revisions := state.revisions.subscribe()
	defer revisions.Close()
	var previousActivity *activityPublication
	var previousRecords core.SnapshotMap[string, core.SessionRecord]
	var previousViews core.SnapshotMap[string, wiretypes.RuntimeSessionView]
	previousClosing := map[string]struct{}{}
	retryIDs := map[string]struct{}{}
	// fencedUntilEligible are sessions whose prune was fenced while they
	// took no live submission. They are reconsidered on every revision
	// until they take one again: a close hold that is taken and released
	// between two revisions leaves no change to notice (#1818).
	fencedUntilEligible := map[string]struct{}{}
	retriedFenced := map[string]uint64{}
	attempted := map[string]uint64{}
	tasks := async.NewJoinSet[*fencedPrune]()
	for {
		revisions.BorrowAndUpdate()
		activity := state.activity.current.Load()
		var cutoffs map[string]uint64
		if activity != nil {
			cutoffs = activity.state.Cutoffs
		}
		type held struct {
			records  core.SnapshotMap[string, core.SessionRecord]
			views    core.SnapshotMap[string, wiretypes.RuntimeSessionView]
			closing  map[string]struct{}
			changed  map[string]struct{}
			eligible map[string]struct{}
		}
		current := withOwner(state, func(owner *runtimeStateOwner) held {
			records := owner.controller().State.Sessions
			views := owner.sessions
			snapshot := owner.closingSessions()
			closing := map[string]struct{}{}
			for id := range snapshot.effective {
				closing[id] = struct{}{}
			}
			changedByState := map[string]struct{}{}
			if previousActivity != activity {
				for id, ordinal := range cutoffs {
					if previousActivity == nil || previousActivity.state.Cutoffs[id] != ordinal {
						changedByState[id] = struct{}{}
					}
				}
				previousActivity = activity
			}
			for id := range previousRecords.Changes(records, deepEqualValues[core.SessionRecord]) {
				changedByState[id] = struct{}{}
			}
			for id := range previousViews.Changes(views, wiretypes.RuntimeSessionViewEqual) {
				changedByState[id] = struct{}{}
			}
			for id := range closing {
				if _, was := previousClosing[id]; !was {
					changedByState[id] = struct{}{}
				}
			}
			for id := range previousClosing {
				if _, is := closing[id]; !is {
					changedByState[id] = struct{}{}
				}
			}
			for id := range changedByState {
				delete(retriedFenced, id)
			}
			changed := changedByState
			for id := range retryIDs {
				changed[id] = struct{}{}
			}
			retryIDs = map[string]struct{}{}
			for id := range fencedUntilEligible {
				changed[id] = struct{}{}
			}
			eligible := map[string]struct{}{}
			for id := range changed {
				var active *core.CloseKind
				if kind, ok := snapshot.gate[id]; ok {
					active = &kind
				}
				if owner.allowsLiveSubmissionWithClose(id, active) {
					eligible[id] = struct{}{}
				}
			}
			return held{records, views, closing, changed, eligible}
		})
		records, views, closing := current.records, current.views, current.closing

		for _, id := range slices.Sorted(maps.Keys(current.changed)) {
			var commandID string
			var command core.RelayCommand
			var through uint64
			candidate := false
			waitsForEligibility := false
			record, view := records.GetShared(id), views.GetShared(id)
			if record != nil && view != nil && view.Operational != nil {
				live := view.Operational.Get()
				viewed := cutoffs[id]
				if activity != nil {
					viewed = max(viewed, activity.state.LegacyImportant[id])
				}
				hasReadEntry := slices.ContainsFunc(live.NotificationStack.Entries, func(entry core.NotificationStackEntry) bool {
					return entry.Kind == core.NotificationKindImportant && entry.ReadOrdinal() <= viewed
				})
				_, eligible := current.eligible[id]
				if view.Connected && hasReadEntry && eligible {
					commandID, command, through, candidate = sessionruntime.NotificationsRead(live, viewed)
				}
				waitsForEligibility = view.Connected && hasReadEntry && !eligible
			}
			if !waitsForEligibility {
				delete(fencedUntilEligible, id)
			}
			if !candidate {
				delete(attempted, id)
				continue
			}
			if previous, ok := attempted[id]; ok && previous == through {
				continue
			}
			attempted[id] = through
			pruneSubmitCount.Add(1)
			tasks.Spawn(ctx, func(ctx context.Context) *fencedPrune {
				result := func() error {
					worker, err := state.sessionManager.Session(ctx, id)
					if err != nil {
						return err
					}
					_, err = worker.Submit(ctx, commandID, command)
					return err
				}()
				if result != nil {
					if sessionruntime.IsSubmissionFenced(result) {
						slog.Debug("notification pruning fenced", "session_id", id, "error", result)
						return &fencedPrune{id: id, through: through}
					}
					slog.Warn("could not prune read notification entries", "session_id", id, "error", result)
				}
				return nil
			})
		}
		previousRecords = records
		previousViews = views
		previousClosing = closing
	wait:
		for {
			select {
			case <-ctx.Done():
				tasks.AbortAll()
				for {
					if _, ok := tasks.JoinNext(context.Background()); !ok {
						break
					}
				}
				return nil
			case <-revisions.ChangedReady():
				if err := revisions.Changed(ctx); err != nil {
					return err
				}
				break wait
			case <-tasks.Ready():
				joined, ok := tasks.JoinNext(ctx)
				if ok && joined.Err != nil {
					return joined.Err
				}
				if ok && joined.Value != nil {
					fenced := joined.Value
					if through, found := attempted[fenced.id]; found && through == fenced.through {
						delete(attempted, fenced.id)
					}
					allowed := withOwner(state, func(owner *runtimeStateOwner) bool { return owner.allowsLiveSubmission(fenced.id) })
					if !allowed {
						fencedUntilEligible[fenced.id] = struct{}{}
					}
					if allowed {
						previous, retried := retriedFenced[fenced.id]
						retriedFenced[fenced.id] = fenced.through
						if !retried || previous != fenced.through {
							retryIDs[fenced.id] = struct{}{}
							break wait
						}
					}
				}
			}
		}
	}
}

func unreadFrontier(runtimeArg *wiretypes.RuntimeProjection, id string) (uint64, bool) {
	tail := runtimeArg.Transcripts.GetShared(id)
	if tail == nil || tail.Window.LatestUnreadEventOrdinal == nil {
		return 0, false
	}
	frontier := *tail.Window.LatestUnreadEventOrdinal
	record := runtimeArg.Records.GetShared(id)
	if record == nil || frontier <= record.ViewedThroughEventOrdinal {
		return 0, false
	}
	return frontier, true
}

// The request owner is the worker. Pre-64 workers retain the latest-turn rule;
// remove that compatibility branch when relay protocols below 64 are retired.
func semanticQuestion(runtimeArg *wiretypes.RuntimeProjection, id string) (core.InferredQuestion, bool) {
	view := runtimeArg.Sessions.GetShared(id)
	if view == nil || view.Operational == nil {
		return core.InferredQuestion{}, false
	}
	live := view.Operational.Get()
	tail := runtimeArg.Transcripts.GetShared(id)
	if tail == nil {
		return core.InferredQuestion{}, false
	}
	activity := live.WithoutParkQuestion().ActivityState()
	if !activity.IsIdle() {
		return core.InferredQuestion{}, false
	}
	if live.RelayProtocolVersion != nil && *live.RelayProtocolVersion >= core.RelayOpenRequestProtocol {
		request := live.OpenRequest
		if request == nil {
			return core.InferredQuestion{}, false
		}
		if tail.Header.ActiveTurn != nil || len(tail.Header.QueuedPrompts) > 0 ||
			(tail.LatestUserPosition != nil && *tail.LatestUserPosition > request.Question.CompletedOrdinal) {
			return core.InferredQuestion{}, false
		}
		return request.Question, true
	}
	outcome := tail.Header.UnansweredInputOutcome(live.Assessment, tail.LatestUserPosition)
	if outcome == nil {
		return core.InferredQuestion{}, false
	}
	return core.InferredQuestion{TurnID: outcome.CommandID, CompletedOrdinal: outcome.CompletedOrdinal}, true
}

// Workers before open-request projection can dismiss only their current
// inferred assessment. Older workers may be unable to dismiss prose at all.
func supportsQuestionDismissal(live *core.RelayOperationalState, question *core.InferredQuestion) bool {
	if live.RelayProtocolVersion == nil {
		return false
	}
	version := *live.RelayProtocolVersion
	if version >= core.RelayOpenRequestProtocol {
		return true
	}
	if version >= core.RelayDismissQuestionProtocol && live.Assessment != nil {
		current := live.Assessment.InferredQuestion()
		return current != nil && *current == *question
	}
	return false
}

func currentConditionFailure(runtimeArg *wiretypes.RuntimeProjection, id string) bool {
	if record := runtimeArg.Records.GetShared(id); record != nil {
		// A sub-agent is judged by the checkout it borrows, which only its
		// owner's record names.
		var checkout core.Checkout
		var owner *core.SessionRecord
		if ownerID := runtimeArg.EnvironmentOwners.GetShared(id); ownerID != nil && *ownerID != id {
			owner = runtimeArg.Records.GetShared(*ownerID)
		}
		if owner != nil {
			checkout = core.CheckoutBorrowed{OwnerRecord: owner, Checkout: owner.RecordCheckout()}
		} else {
			checkout = record.RecordCheckout()
		}
		if _, issue := record.ConfigurationIssueIn(checkout, runtimeArg.Metadata.Config.Get()); issue {
			return true
		}
	}
	view := runtimeArg.Sessions.GetShared(id)
	if view == nil || view.Error == nil {
		return false
	}
	return view.Error.Kind == wiretypes.ViewErrorKindTargetMissing || view.Error.Kind == wiretypes.ViewErrorKindProjectionIntegrity ||
		view.Error.Kind == wiretypes.ViewErrorKindUnverifiedEvents
}

func failedReview(reviews []*wiretypes.RuntimeReviewView) bool {
	for _, review := range reviews {
		if verdict, ok := review.Phase.(core.TurnReviewPhaseVerdict); ok {
			if _, failed := verdict.Verdict.(core.ReviewVerdictFailed); failed {
				return true
			}
		}
	}
	return false
}

// reviewsOf is the reviews of one session, in publication order.
func reviewsOf(runtimeArg *wiretypes.RuntimeProjection, id string) []*wiretypes.RuntimeReviewView {
	var reviews []*wiretypes.RuntimeReviewView
	for i := range runtimeArg.Metadata.Reviews {
		if runtimeArg.Metadata.Reviews[i].SessionID == id {
			reviews = append(reviews, &runtimeArg.Metadata.Reviews[i])
		}
	}
	return reviews
}

// failureIdentitiesEqual is `Option<FailureIdentity>` equality.
func failureIdentitiesEqual(a, b *core.FailureIdentity) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Generation == b.Generation && a.State == b.State && reflect.DeepEqual(a.LastError, b.LastError)
}

// subtreeSettled is whether the session's own worker is idle and nothing under
// it is busy. A descendant that is only unreachable or in transition leaves
// SubtreeIdle false, so work-complete tracking and waits stay cautious, but
// it is not work: that descendant's own row says what is wrong with it, and
// this session's status says a sub-agent is disconnected.
func subtreeSettled(verdict *wiretypes.SessionVerdict) bool {
	if verdict == nil || !verdict.OwnIdle {
		return false
	}
	return verdict.SubtreeIdle || (!verdict.DescendantsBusy && !verdict.ReviewWorking && !verdict.Working)
}

func dismissal(runtimeArg *wiretypes.RuntimeProjection, id string, attention core.SessionAttention) core.NotificationDismissal {
	if attention == core.SessionAttentionFailed {
		// Configuration, view and review failures are current conditions, not
		// recorded lifecycle failures. Their owners resolve them.
		record := runtimeArg.Records.GetShared(id)
		if record == nil {
			return nil
		}
		if currentConditionFailure(runtimeArg, id) || failedReview(reviewsOf(runtimeArg, id)) {
			return nil
		}
		if failure := core.FailureIdentityOf(record); failure != nil {
			return core.NotificationDismissalFailure{Value: *failure}
		}
		return nil
	}
	return nil
}

type attentionProjection struct {
	liveFormSessions map[string]bool
	forms            []core.ActivityFeedEntry
	muted            map[string]wiretypes.NotificationCard
	states           map[string]core.SessionAttention
	targets          map[string]core.NotificationDismissal
	holders          map[string]string
	cards            map[string]wiretypes.NotificationCard
}

func projectStates(runtimeArg *wiretypes.RuntimeProjection, ids map[string]struct{}, committed *store.CommittedState, parked map[string][]core.NotificationStackEntry) attentionProjection {
	// A session's reviews stand for it through the most notable one: a
	// question, then work in progress, then the most severe settled state.
	reviews := map[string]*wiretypes.RuntimeReviewView{}
	for i := range runtimeArg.Metadata.Reviews {
		sessionID := runtimeArg.Metadata.Reviews[i].SessionID
		if _, done := reviews[sessionID]; done {
			continue
		}
		ofSession := reviewsOf(runtimeArg, sessionID)
		review := wiretypes.MostNotable(slices.Values(ofSession))
		if review == nil {
			review = ofSession[0]
		}
		reviews[sessionID] = review
	}
	lifecycles := map[string]wiretypes.RuntimeLifecycleKind{}
	for i := range runtimeArg.Metadata.Lifecycles {
		operation := &runtimeArg.Metadata.Lifecycles[i]
		lifecycles[operation.SessionID] = operation.Kind
	}
	questions := map[string]struct{}{}
	// Each pending request is an independent Activity event. Only the
	// session summary chooses a single representative request.
	var forms []core.ActivityFeedEntry
	addForm := func(id, holder string, form wiretypes.CardForm, occurrence uint64) {
		forms = append(forms, core.ActivityFeedEntry{OccurrenceSeq: occurrence, Kind: core.ActivityForm, SessionID: id, Holder: holder, RequestID: form.RequestID, CreatedAtMs: form.RaisedAtMs, Native: form.IsNative(), FormMessage: &form.Message, FormWords: form.Words})
	}
	type nativeForm struct {
		owner string
		form  wiretypes.CardForm
	}
	nativeForms := map[string]nativeForm{}
	// Native children never receive semantic assessments. A harness form
	// marks their owner and its managed ancestors as waiting, but publishes
	// only on the first unmuted session in that chain.
	for source, native := range runtimeArg.NativeAgents.All() {
		if !native.PendingInput || native.Agent.State != core.NativeAgentStateRunning {
			continue
		}
		owner := native.Agent.OwnerSessionID
		var form wiretypes.CardForm
		if req := native.PendingInputRequestID; req != nil {
			var raised int64
			if native.PendingInputRaisedAtMs != nil {
				raised = *native.PendingInputRaisedAtMs
			}
			var message string
			if native.PendingInputMessage != nil {
				message = *native.PendingInputMessage
			}
			form = wiretypes.CardFormNative(source, native.GenerationOrdinal, *req, raised, message)
		}
		display := nativeFormRoute(runtimeArg, owner, func(current string, eligible bool) {
			questions[current] = struct{}{}
			if eligible && native.PendingInputRequestID != nil {
				selected, held := nativeForms[current]
				if !held || (current == owner && selected.owner != current) {
					nativeForms[current] = nativeForm{owner: owner, form: form}
				}
			}
		})
		for _, input := range native.PendingInputs {
			if native.PendingInputRequestID == nil || input.ID != *native.PendingInputRequestID {
				addForm(display, owner, wiretypes.CardFormNative(source, native.GenerationOrdinal, input.ID, input.RaisedAtMs, input.Message), input.OccurrenceSeq)
			}
		}
		if native.PendingInputRequestID != nil {
			var occurrence uint64
			for _, input := range native.PendingInputs {
				if input.ID == *native.PendingInputRequestID {
					occurrence = input.OccurrenceSeq
					break
				}
			}
			addForm(display, owner, form, occurrence)
		}
	}
	holders := map[string]string{}
	waitingHolders := map[string]string{}
	type formSource struct {
		id          string
		personOwned bool
		form        wiretypes.CardForm
		occurrence  uint64
	}
	var sources []formSource
	// A review host mirrors the child's own pending elicitations. Prefer
	// the child's selector while connected and keep the host's as a fallback.
	type requestKey struct{ holder, id string }
	seenRequests := map[requestKey]bool{}
	direct := map[string]wiretypes.CardForm{}
	collect := func(id string, request core.ElicitationRequest, key string, personOwned bool) {
		identity := requestKey{id, key}
		if seenRequests[identity] {
			return
		}
		seenRequests[identity] = true
		var raised int64
		var occurrence uint64
		if committed != nil {
			if turn := committed.Turns.GetShared(id); turn != nil {
				raised = turn.PendingFormTimes[key]
				occurrence = turn.PendingFormSeqs[key]
			}
		}
		form := wiretypes.CardFormElicitation(&request, raised)
		sources = append(sources, formSource{id, personOwned, form, occurrence})
	}
	for id, tail := range runtimeArg.Transcripts.All() {
		for _, request := range tail.Header.PendingElicitations {
			collect(id, request, request.ID, !request.GoesToParent())
		}
	}
	for _, review := range runtimeArg.Metadata.Reviews {
		for _, q := range review.Questions {
			collect(q.Role, q.SessionRequest(), q.Request.ID, !q.Request.GoesToParent())
		}
	}
	for _, source := range sources {
		id, personOwned := source.id, source.personOwned
		record := runtimeArg.Records.GetShared(id)
		if record == nil || !record.State.IsActive() {
			continue
		}
		questions[id] = struct{}{}
		ownsForm := personOwned || !runtimeArg.Subagents.ContainsKey(id)
		if ownsForm {
			// A form answered here takes precedence over any descendant.
			waitingHolders[id] = id
			holders[id] = id
			direct[id] = source.form
		}
		if !personOwned {
			if ownsForm {
				addForm(id, id, source.form, source.occurrence)
			}
			continue
		}
		display := id
		current := id
		visited := map[string]struct{}{current: {}}
		for {
			parent := runtimeArg.Subagents.GetShared(current)
			if parent == nil {
				break
			}
			current = parent.ParentSessionID
			if _, seen := visited[current]; seen {
				break
			}
			visited[current] = struct{}{}
			ancestor := runtimeArg.Records.GetShared(current)
			if ancestor == nil || !ancestor.State.IsActive() {
				continue
			}
			// Every active ancestor still shows what it is waiting for.
			questions[current] = struct{}{}
			if _, held := waitingHolders[current]; !held {
				waitingHolders[current] = id
			}
			if display == id && record.NotificationsIgnored && !ancestor.NotificationsIgnored {
				display = current
				if _, held := holders[current]; !held {
					holders[current] = id
				}
			}
		}
		addForm(display, id, source.form, source.occurrence)
	}
	cards := map[string]wiretypes.NotificationCard{}
	liveFormSessions := map[string]bool{}
	muted := map[string]wiretypes.NotificationCard{}
	attention := map[string]core.SessionAttention{}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		record := runtimeArg.Records.GetShared(id)
		if record == nil {
			continue
		}
		view := runtimeArg.Sessions.GetShared(id)
		var live *core.RelayOperationalState
		if view != nil && view.Operational != nil {
			live = view.Operational.Get()
		}
		review := reviews[id]
		verdict := runtimeArg.Verdicts.GetShared(id)
		verdictWorking := verdict != nil && verdict.Working
		var lifecycle *wiretypes.RuntimeLifecycleKind
		if kind, ok := lifecycles[id]; ok {
			lifecycle = &kind
		}
		_, transitioning := transitionKind(record, lifecycle, runtimeArg.Moves.GetShared(id))
		failure := core.FailureIdentityOf(record)
		dismissed := failure != nil && failureIdentitiesEqual(record.DismissedFailure, failure)
		// Archiving removes the session from the dashboard; nothing about
		// it needs a person any more.
		var raisedQuestion *core.InferredQuestion
		_, hasQuestion := questions[id]
		var state core.SessionAttention
		switch {
		case record.Archived:
			state = core.SessionAttentionInactive
		case currentConditionFailure(runtimeArg, id) || (failure != nil && !dismissed):
			state = core.SessionAttentionFailed
		case dismissed && (!record.State.IsActive() || record.State == core.SessionStateError):
			state = core.SessionAttentionInactive
		case transitioning || record.State == core.SessionStateCheckpointing:
			state = core.SessionAttentionWorking
		case !record.State.IsActive():
			if verdict != nil && verdict.ReviewWorking {
				state = core.SessionAttentionWorking
			} else {
				state = core.SessionAttentionInactive
			}
		case record.State == core.SessionStateParked:
			if failedReview(reviewsOf(runtimeArg, id)) {
				state = core.SessionAttentionFailed
			} else if hasQuestion {
				state = core.SessionAttentionNeedsInput
			} else if verdict != nil && !subtreeSettled(verdict) {
				state = core.SessionAttentionWorking
			} else {
				state = core.SessionAttentionIdle
			}
		case sessionUnreachable(record, view, transitioning):
			state = core.SessionAttentionUnreachable
		case failedReview(reviewsOf(runtimeArg, id)):
			state = core.SessionAttentionFailed
		case hasQuestion:
			state = core.SessionAttentionNeedsInput
		case review != nil && !isResolvedPhase(review.Phase):
			switch phase := review.Phase.(type) {
			case core.TurnReviewPhaseVerdict:
				// Findings deliver themselves to the agent's mailbox. They
				// do not wait for a person. A real reviewer question is
				// already `NeedsInput` above, via `questions.contains(id)`.
				if _, clean := phase.Verdict.(core.ReviewVerdictClean); clean && subtreeSettled(verdict) {
					state = core.SessionAttentionIdle
				} else {
					state = core.SessionAttentionWorking
				}
			default:
				state = core.SessionAttentionWorking
			}
		case live != nil:
			var question core.InferredQuestion
			raised := false
			if !live.SupportsNotificationStack() {
				question, raised = semanticQuestion(runtimeArg, id)
				raised = raised && question.CompletedOrdinal > runtimeArg.ActivityCutoffs[id]
			}
			activity := live.WithoutParkQuestion().ActivityState()
			legacyImportant := false
			if !raised && !live.SupportsNotificationStack() && activity.IsIdle() && live.Assessment != nil {
				if tail := runtimeArg.Transcripts.GetShared(id); tail != nil &&
					tail.Header.LastTurnOutcome != nil &&
					live.Assessment.AppliesTo(tail.Header.LastTurnOutcome) &&
					live.Assessment.Attention != nil && *live.Assessment.Attention == core.AssessmentAttentionImportant &&
					max(runtimeArg.ActivityCutoffs[id], runtimeArg.LegacyImportant[id]) < live.Assessment.CompletedOrdinal {
					legacyImportant = true
				}
			}
			if raised {
				raisedQuestion = &question
				state = core.SessionAttentionImportant
			} else if legacyImportant {
				state = core.SessionAttentionImportant
			} else if subtreeSettled(verdict) {
				state = core.SessionAttentionIdle
			} else {
				state = core.SessionAttentionWorking
			}
		default:
			state = core.SessionAttentionUnknown
		}
		if state == core.SessionAttentionIdle && verdictWorking {
			state = core.SessionAttentionWorking
		}
		if state == core.SessionAttentionNeedsInput && !transitioning && record.State != core.SessionStateCheckpointing {
			liveFormSessions[id] = true
		}
		var card *wiretypes.NotificationCard
		switch state {
		case core.SessionAttentionNeedsInput, core.SessionAttentionImportant, core.SessionAttentionIdle, core.SessionAttentionWorking:
			if !transitioning && record.State != core.SessionStateCheckpointing {
				var holder *string
				var form *wiretypes.CardForm
				if state == core.SessionAttentionNeedsInput {
					held, ok := holders[id]
					native, hasNative := nativeForms[id]
					if ok && (held == id || !hasNative || native.owner != id) {
						f := direct[held]
						holder, form = &held, &f
					} else if hasNative {
						holder, form = &native.owner, &native.form
					}
				}
				if built, ok := notificationCard(runtimeArg, id, state, raisedQuestion, holder, form, parked[id]); ok {
					all := built
					built.Entries = slices.DeleteFunc(slices.Clone(all.Entries), func(entry core.NotificationStackEntry) bool { return record.CompletionDiscarded(&entry) })
					if len(built.Entries) != len(all.Entries) {
						muted[id] = all
					}
					if len(built.Entries) > 0 || built.Form != nil {
						card = &built
					}
				}
			}
		default:
		}
		if card != nil {
			card.SinceMs = card.OldestItemMs()
			switch card.Badge {
			case core.NotificationKindNeedsInput:
				state = core.SessionAttentionNeedsInput
			case core.NotificationKindImportant:
				state = core.SessionAttentionImportant
			}
		}
		// Waiting state can propagate through several rows. A row with
		// only inherited state has no notification to publish.
		if card != nil {
			if hasQuestion && card.Form == nil {
				if len(card.Entries) == 0 {
					attention[id] = state
					continue
				}
				card.Badge = core.NotificationKindImportant
			}
			cards[id] = *card
		}
		if state == core.SessionAttentionIdle {
			if _, unread := unreadFrontier(runtimeArg, id); unread {
				state = core.SessionAttentionUnread
			}
		}
		attention[id] = state
	}
	for id := range ids {
		native := runtimeArg.NativeAgents.GetShared(id)
		if native == nil {
			continue
		}
		var state core.SessionAttention
		switch {
		case native.Agent.State == core.NativeAgentStateFailed:
			state = core.SessionAttentionFailed
		case native.Agent.State == core.NativeAgentStateDisconnected:
			state = core.SessionAttentionUnreachable
		case native.Agent.State == core.NativeAgentStateCompleted || native.Agent.State == core.NativeAgentStateCancelled:
			state = core.SessionAttentionIdle
		case native.Agent.State == core.NativeAgentStateRunning && native.PendingInput:
			state = core.SessionAttentionNeedsInput
		default:
			state = core.SessionAttentionWorking
		}
		attention[id] = state
	}
	targets := map[string]core.NotificationDismissal{}
	for id, state := range attention {
		target := dismissal(runtimeArg, id, state)
		if target != nil {
			targets[id] = target
		}
	}
	// Decision cards lift attention only after notification and dismissal projection.
	for _, card := range runtimeArg.DecisionCards.All() {
		if card.HiddenInPriority {
			continue
		}
		id := card.SessionID
		if _, included := ids[id]; !included {
			continue
		}
		record := runtimeArg.Records.GetShared(id)
		if record == nil || record.Archived {
			continue
		}
		switch record.State {
		case core.SessionStateDestroying, core.SessionStateDestroyedWithDataLoss, core.SessionStateLost, core.SessionStateError, core.SessionStateStartupCleanup:
			continue
		default:
		}
		state := attention[id]
		if state == core.SessionAttentionFailed || state == core.SessionAttentionUnreachable || state == core.SessionAttentionUnknown {
			continue
		}
		if failedReview(reviewsOf(runtimeArg, id)) {
			continue
		}
		attention[id] = core.SessionAttentionNeedsInput
	}
	for id := range cards {
		if record := runtimeArg.Records.GetShared(id); record == nil {
			panic("card for a session without a record: " + id)
		} else if record.NotificationsIgnored {
			if _, exists := muted[id]; !exists {
				muted[id] = cards[id]
			}
			delete(cards, id)
		}
	}
	for id := range waitingHolders {
		_, inIDs := ids[id]
		if !inIDs || attention[id] != core.SessionAttentionNeedsInput {
			delete(waitingHolders, id)
		}
	}
	return attentionProjection{muted: muted, forms: forms, liveFormSessions: liveFormSessions,
		states:  attention,
		targets: targets,
		holders: waitingHolders,
		cards:   cards,
	}
}

// isResolvedPhase is `matches!(phase, TurnReviewPhase::Resolved(_))`.
func isResolvedPhase(phase core.TurnReviewPhase) bool {
	_, resolved := phase.(core.TurnReviewPhaseResolved)
	return resolved
}

// Older workers did not publish their completed reply id. The current
// turn's last text item can name its native id when it is in the projection.
func legacyCompletedReply(runtimeArg *wiretypes.RuntimeProjection, id string, completed uint64) core.EntryMessage {
	tail := runtimeArg.Transcripts.GetShared(id)
	if tail == nil {
		return core.EntryMessageNone{}
	}
	turn := tail.Header.LastTurnOutcome
	if turn == nil || turn.CompletedOrdinal != completed {
		return core.EntryMessageNone{}
	}
	var start uint64
	switch {
	case turn.TurnStartPosition != nil:
		start = *turn.TurnStartPosition
	case turn.AcceptedOrdinal != nil:
		start = *turn.AcceptedOrdinal
	default:
		return core.EntryMessageNone{}
	}
	var lastLatest uint64
	var lastMessageID *string
	found := false
	for item := range tail.Items.Values() {
		latest := (*item).LatestContentEventOrdinal
		if latest == nil || *latest <= start || *latest > completed {
			continue
		}
		agent, ok := (*item).Body.(core.TranscriptBodyAgent)
		if !ok {
			continue
		}
		var messageID *string
		textChunk := false
		for i := len(agent.Chunks) - 1; i >= 0; i-- {
			var chunk struct {
				Content   struct{ Type json.RawMessage } `json:"content"`
				MessageID json.RawMessage                `json:"messageId"`
			}
			if json.Unmarshal(agent.Chunks[i], &chunk) != nil {
				continue
			}
			if kind, isString := jsonString(chunk.Content.Type); isString && kind == "text" {
				textChunk = true
				if text, isText := jsonString(chunk.MessageID); isText {
					messageID = &text
				}
				break
			}
		}
		if !textChunk {
			continue
		}
		// `max_by_key` keeps the last of equal maxima.
		if !found || *latest >= lastLatest {
			found = true
			lastLatest = *latest
			lastMessageID = messageID
		}
	}
	if !found || lastMessageID == nil {
		return core.EntryMessageNone{}
	}
	stable, ok := core.TranscriptStableID(*lastMessageID)
	if !ok {
		return core.EntryMessageNone{}
	}
	return core.EntryMessageFound{Value: stable}
}

// jsonString is serde_json's `as_str` on a raw value.
func jsonString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return "", false
	}
	return text, true
}

func notificationCard(runtimeArg *wiretypes.RuntimeProjection, id string, attention core.SessionAttention, raisedQuestion *core.InferredQuestion, holder *string, form *wiretypes.CardForm, entries []core.NotificationStackEntry) (wiretypes.NotificationCard, bool) {
	record := runtimeArg.Records.GetShared(id)
	if record == nil {
		return wiretypes.NotificationCard{}, false
	}
	var live *core.RelayOperationalState
	// A parked parent can still own a child's form.
	if view := runtimeArg.Sessions.GetShared(id); view != nil && view.Operational != nil && record.State != core.SessionStateParked {
		live = view.Operational.Get()
	}
	if live != nil && live.SupportsNotificationStack() {
		for _, entry := range live.NotificationStack.Entries {
			if unreadNotice(&entry, runtimeArg.ActivityCutoffs[id], runtimeArg.LegacyImportant[id]) {
				entry.Kind = core.NotificationKindImportant
				entries = append(entries, entry)
			}
		}
	} else if len(entries) == 0 {
		var entry *core.NotificationStackEntry
		if raisedQuestion != nil {
			var message core.EntryMessage
			if target, ok := liveQuestionMessage(live); ok {
				message = core.EntryMessageFound{Value: target}
			} else if live != nil && live.SupportsOpenRequest() {
				message = core.EntryMessageNone{}
			} else {
				message = legacyCompletedReply(runtimeArg, id, raisedQuestion.CompletedOrdinal)
			}
			var completedAtMs int64
			if live != nil && live.Assessment != nil && live.Assessment.CompletedOrdinal == raisedQuestion.CompletedOrdinal {
				completedAtMs = live.Assessment.CompletedAtMs
			} else if tail := runtimeArg.Transcripts.GetShared(id); tail != nil &&
				tail.Header.LastTurnOutcome != nil && tail.Header.LastTurnOutcome.CompletedOrdinal == raisedQuestion.CompletedOrdinal {
				completedAtMs = tail.Header.LastTurnOutcome.CompletedAtMs
			}
			entry = &core.NotificationStackEntry{
				CompletedAtMs:    completedAtMs,
				CompletedOrdinal: raisedQuestion.CompletedOrdinal,
				Kind:             core.NotificationKindImportant,
				Message:          message,
			}
		} else if attention == core.SessionAttentionImportant && live != nil && live.Assessment != nil {
			assessment := live.Assessment
			entry = &core.NotificationStackEntry{
				CompletedAtMs:    assessment.CompletedAtMs,
				CompletedOrdinal: assessment.CompletedOrdinal,
				Kind:             core.NotificationKindImportant,
				Message:          legacyCompletedReply(runtimeArg, id, assessment.CompletedOrdinal),
			}
		}
		entries = []core.NotificationStackEntry{}
		if entry != nil {

			entries = append(entries, *entry)
		}
	}
	var badge core.NotificationKind
	switch {
	case attention == core.SessionAttentionNeedsInput:
		badge = core.NotificationKindNeedsInput
	case len(entries) == 0:
		return wiretypes.NotificationCard{}, false
	default:
		badge = core.NotificationKindImportant
	}
	return wiretypes.NotificationCard{
		SinceMs: 0,
		Badge:   badge,
		Entries: entries,

		Holder: holder,
		Form:   form,
	}, true
}

// liveQuestionMessage is `live.and_then(|live| live.question_message())`.
func liveQuestionMessage(live *core.RelayOperationalState) (string, bool) {
	if live == nil {
		return "", false
	}
	return live.QuestionMessage()
}

// Native requests are displayed at the first unmuted active ancestor.
// Every ancestor still inherits the waiting state while the request is live.
func nativeFormRoute(p *wiretypes.RuntimeProjection, owner string, visit func(string, bool)) string {
	current := owner
	visited := map[string]struct{}{}
	display := ""
	for {
		if _, seen := visited[current]; seen {
			break
		}
		visited[current] = struct{}{}
		record := p.Records.GetShared(current)
		if record == nil || !record.State.IsActive() {
			break
		}
		if visit != nil {
			visit(current, display == "")
		}
		if display == "" && !record.NotificationsIgnored {
			display = current
		}
		parent := p.Subagents.GetShared(current)
		if parent == nil {
			break
		}
		current = parent.ParentSessionID
	}
	if display == "" {
		return owner
	}
	return display
}
