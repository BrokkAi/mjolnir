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

// Only publication calls this rule. Raw owner views are compared before attention
// is overlaid, so the overlay cannot make an unchanged input appear dirty.
func update(previous *wiretypes.RuntimeProjection, next *wiretypes.RuntimeProjection, committed *store.CommittedState) {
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
		type busy struct {
			working            bool
			workingDescendants int
			reviewWorking      bool
		}
		busyOf := func(verdict *wiretypes.SessionVerdict) (busy, bool) {
			if verdict == nil {
				return busy{}, false
			}
			return busy{verdict.Working, verdict.WorkingDescendants, verdict.ReviewWorking}, true
		}
		for id, nextVerdict := range previous.Verdicts.Changes(next.Verdicts, sessionVerdictsEqual) {
			beforeBusy, beforeOK := busyOf(previous.Verdicts.GetShared(id))
			afterBusy, afterOK := busyOf(nextVerdict)
			if beforeOK != afterOK || beforeBusy != afterBusy {
				ids[id] = struct{}{}
			}
		}
	}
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
	projected := projectStates(next, ids, committed)
	next.Metadata.FormHolders = previous.Metadata.FormHolders
	next.Metadata.SessionAttention = previous.Metadata.SessionAttention
	next.Metadata.NotificationDismissals = previous.Metadata.NotificationDismissals
	next.Metadata.UnreadFrontiers = previous.Metadata.UnreadFrontiers
	var publishedCards core.SnapshotMap[string, wiretypes.NotificationCard]
	if previous.Metadata.NotificationCards != nil {
		publishedCards = *previous.Metadata.NotificationCards
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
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
				viewed := record.ViewedThroughEventOrdinal
				hasReadEntry := slices.ContainsFunc(live.NotificationStack.Entries, func(entry core.NotificationStackEntry) bool {
					return entry.Kind == core.NotificationKindImportant && entry.CompletedOrdinal <= viewed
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
	activity := live.ActivityState()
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

func dismissal(runtimeArg *wiretypes.RuntimeProjection, id string, attention core.SessionAttention) core.NotificationDismissal {
	if attention == core.SessionAttentionUnread {
		if frontier, ok := unreadFrontier(runtimeArg, id); ok {
			return core.NotificationDismissalReadThrough{Value: frontier}
		}
		return nil
	}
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
	view := runtimeArg.Sessions.GetShared(id)
	if view == nil || view.Operational == nil {
		return nil
	}
	live := view.Operational.Get()
	switch attention {
	case core.SessionAttentionImportant:
		if live.Assessment == nil {
			return nil
		}
		return core.NotificationDismissalReadThrough{Value: live.Assessment.CompletedOrdinal}
	case core.SessionAttentionNeedsInput:
		tail := runtimeArg.Transcripts.GetShared(id)
		if tail == nil {
			return nil
		}
		if len(tail.Header.PendingElicitations) > 0 {
			return nil
		}
		for _, review := range reviewsOf(runtimeArg, id) {
			if _, resolved := review.Phase.(core.TurnReviewPhaseResolved); !resolved {
				return nil
			}
		}
		question, ok := semanticQuestion(runtimeArg, id)
		if !ok || !supportsQuestionDismissal(live, &question) {
			return nil
		}
		return core.NotificationDismissalQuestion{Value: question}
	default:
		return nil
	}
}

type attentionProjection struct {
	states  map[string]core.SessionAttention
	targets map[string]core.NotificationDismissal
	holders map[string]string
	cards   map[string]wiretypes.NotificationCard
}

func projectStates(runtimeArg *wiretypes.RuntimeProjection, ids map[string]struct{}, committed *store.CommittedState) attentionProjection {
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
	type nativeForm = struct {
		V0 string
		V1 *core.NativeAgentSummary
	}
	nativeForms := map[string]nativeForm{}
	// Native children never receive semantic assessments. A harness form
	// marks their owner and its managed ancestors as waiting, but publishes
	// only on the first unmuted session in that chain.
	for source, native := range runtimeArg.NativeAgents.All() {
		if !native.PendingInput || native.Agent.State != core.NativeAgentStateRunning {
			continue
		}
		current := native.Agent.OwnerSessionID
		visited := map[string]struct{}{}
		needsPublicationOwner := true
		for {
			if _, seen := visited[current]; seen {
				break
			}
			visited[current] = struct{}{}
			record := runtimeArg.Records.GetShared(current)
			if record == nil || !record.State.IsActive() {
				break
			}
			questions[current] = struct{}{}
			if needsPublicationOwner && !record.NotificationsIgnored {
				// A session's own request takes precedence over any descendant.
				selected, held := nativeForms[current]
				if !held || (current == native.Agent.OwnerSessionID && selected.V1.Agent.OwnerSessionID != current) {
					nativeForms[current] = nativeForm{V0: source, V1: native}
				}
				needsPublicationOwner = false
			}
			parent := runtimeArg.Subagents.GetShared(current)
			if parent == nil {
				break
			}
			current = parent.ParentSessionID
		}
	}
	holders := map[string]string{}
	waitingHolders := map[string]string{}
	type formSource struct {
		id          string
		personOwned bool
	}
	var sources []formSource
	for id, tail := range runtimeArg.Transcripts.All() {
		if len(tail.Header.PendingElicitations) == 0 {
			continue
		}
		personOwned := false
		for i := range tail.Header.PendingElicitations {
			if !tail.Header.PendingElicitations[i].GoesToParent() {
				personOwned = true
				break
			}
		}
		sources = append(sources, formSource{id, personOwned})
	}
	// Every review's questions count, whichever review stands for the
	// session in its status.
	for i := range runtimeArg.Metadata.Reviews {
		review := &runtimeArg.Metadata.Reviews[i]
		for j := range review.Questions {
			question := &review.Questions[j]
			// A reviewer is a managed child: its ordinary questions belong
			// to the reviewed session's agent, like any child's.
			sources = append(sources, formSource{question.Role, !question.Request.GoesToParent()})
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
			if !record.NotificationsIgnored {
				holders[id] = id
			}
		}
		if !personOwned {
			continue
		}
		needsPublicationOwner := record.NotificationsIgnored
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
			if needsPublicationOwner && !ancestor.NotificationsIgnored {
				if _, held := holders[current]; !held {
					holders[current] = id
				}
				needsPublicationOwner = false
			}
		}
	}
	cards := map[string]wiretypes.NotificationCard{}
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
			if hasQuestion {
				state = core.SessionAttentionNeedsInput
			} else if !runtimeArg.Subagents.ContainsKey(id) {
				state = core.SessionAttentionIdle
				if question, ok := semanticQuestion(runtimeArg, id); ok {
					raisedQuestion = &question
					state = core.SessionAttentionNeedsInput
				} else if live == nil {
					if tail := runtimeArg.Transcripts.GetShared(id); tail != nil {
						stack := tail.Header.Configuration.NotificationStack
						if stack != nil && len(stack.Entries) > 0 {
							for _, entry := range stack.Entries {
								if !entry.IsUnread(record.ViewedThroughEventOrdinal) {
									continue
								}
								if entry.Kind == core.NotificationKindNeedsInput {
									state = core.SessionAttentionNeedsInput
									if outcome := tail.Header.LastTurnOutcome; outcome != nil && outcome.CompletedOrdinal == entry.CompletedOrdinal {
										raisedQuestion = &core.InferredQuestion{TurnID: outcome.CommandID, CompletedOrdinal: entry.CompletedOrdinal}
									}
									break
								}
								if entry.Kind == core.NotificationKindImportant {
									state = core.SessionAttentionImportant
								}
							}
						} else if outcome := tail.Header.UnansweredInputOutcome(nil, tail.LatestUserPosition); outcome != nil {
							raisedQuestion = &core.InferredQuestion{TurnID: outcome.CommandID, CompletedOrdinal: outcome.CompletedOrdinal}
							state = core.SessionAttentionNeedsInput
						} else if outcome := tail.Header.LastTurnOutcome; outcome != nil && outcome.AssessmentAttention != nil && *outcome.AssessmentAttention == core.AssessmentAttentionImportant && !outcome.QuestionDismissed && record.ViewedThroughEventOrdinal < outcome.CompletedOrdinal {
							state = core.SessionAttentionImportant
						}
					}
				} else if !live.SupportsNotificationStack() && live.Assessment != nil {
					tail := runtimeArg.Transcripts.GetShared(id)
					if tail != nil && tail.Header.LastTurnOutcome != nil && live.Assessment.AppliesTo(tail.Header.LastTurnOutcome) && live.Assessment.Attention != nil && *live.Assessment.Attention == core.AssessmentAttentionImportant && record.ViewedThroughEventOrdinal < live.Assessment.CompletedOrdinal {
						state = core.SessionAttentionImportant
					}
				}
			} else {
				state = core.SessionAttentionIdle
			}
		case record.State == core.SessionStateDisconnected || view == nil || !view.Connected ||
			(view.Error != nil && view.Error.Kind == wiretypes.ViewErrorKindUnreachable):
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
				if _, clean := phase.Verdict.(core.ReviewVerdictClean); clean {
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
			}
			activity := live.ActivityState()
			if raised {
				raisedQuestion = &question
				state = core.SessionAttentionNeedsInput
			} else if activity.IsIdle() {
				tail := runtimeArg.Transcripts.GetShared(id)
				important := false
				if !live.SupportsNotificationStack() && live.Assessment != nil && tail != nil &&
					tail.Header.LastTurnOutcome != nil &&
					live.Assessment.AppliesTo(tail.Header.LastTurnOutcome) &&
					live.Assessment.Attention != nil && *live.Assessment.Attention == core.AssessmentAttentionImportant &&
					record.ViewedThroughEventOrdinal < live.Assessment.CompletedOrdinal {
					important = true
				}
				if important {
					state = core.SessionAttentionImportant
				} else {
					state = core.SessionAttentionIdle
				}
			} else {
				state = core.SessionAttentionWorking
			}
		default:
			state = core.SessionAttentionUnknown
		}
		if state == core.SessionAttentionIdle && verdictWorking {
			state = core.SessionAttentionWorking
		}
		var holder *string
		if held, ok := holders[id]; ok && state == core.SessionAttentionNeedsInput {
			holder = &held
		}
		var card *wiretypes.NotificationCard
		switch state {
		case core.SessionAttentionNeedsInput, core.SessionAttentionImportant, core.SessionAttentionIdle, core.SessionAttentionWorking:
			if !transitioning && record.State != core.SessionStateCheckpointing {
				var native *nativeForm
				if form, ok := nativeForms[id]; ok {
					native = &form
				}
				if built, ok := notificationCard(runtimeArg, id, state, raisedQuestion, holder, native, committed); ok {
					card = &built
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
			allImportant := true
			for _, entry := range card.Entries {
				if entry.Kind != core.NotificationKindImportant {
					allImportant = false
					break
				}
			}
			if hasQuestion && card.Form == nil && allImportant {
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
		var target core.NotificationDismissal
		_, hasQuestion := questions[id]
		if state == core.SessionAttentionNeedsInput || state == core.SessionAttentionImportant {
			if card, ok := cards[id]; ok && card.Dismissal != nil {
				target = card.Dismissal
			} else {
				supportsStack := false
				if view := runtimeArg.Sessions.GetShared(id); view != nil && view.Operational != nil {
					supportsStack = view.Operational.Get().SupportsNotificationStack()
				}
				if !supportsStack && !hasQuestion {
					target = dismissal(runtimeArg, id, state)
				}
			}
		} else if !hasQuestion {
			target = dismissal(runtimeArg, id, state)
		}
		if target != nil {
			targets[id] = target
		}
	}
	// Muting suppresses publication, but acknowledgement still clears the
	// visible attention state using the computed card's exact target.
	for id := range cards {
		if record := runtimeArg.Records.GetShared(id); record == nil {
			panic("card for a session without a record: " + id)
		} else if record.NotificationsIgnored {
			delete(cards, id)
		}
	}
	for id := range waitingHolders {
		_, inIDs := ids[id]
		if !inIDs || attention[id] != core.SessionAttentionNeedsInput {
			delete(waitingHolders, id)
		}
	}
	return attentionProjection{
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

func notificationCard(runtimeArg *wiretypes.RuntimeProjection, id string, attention core.SessionAttention, raisedQuestion *core.InferredQuestion, holder *string, native *struct {
	V0 string
	V1 *core.NativeAgentSummary
}, committed *store.CommittedState) (wiretypes.NotificationCard, bool) {
	record := runtimeArg.Records.GetShared(id)
	if record == nil {
		return wiretypes.NotificationCard{}, false
	}
	var live *core.RelayOperationalState
	// A parked parent can still own a child's form.
	if view := runtimeArg.Sessions.GetShared(id); view != nil && view.Operational != nil && (record.State != core.SessionStateParked || !runtimeArg.Subagents.ContainsKey(id)) {
		live = view.Operational.Get()
	}
	var entries []core.NotificationStackEntry
	var cardDismissal core.NotificationDismissal
	var stack *core.NotificationStack
	if live != nil && live.SupportsNotificationStack() {
		stack = &live.NotificationStack
	} else if live == nil && record.State == core.SessionStateParked && !runtimeArg.Subagents.ContainsKey(id) {
		if tail := runtimeArg.Transcripts.GetShared(id); tail != nil && tail.Header.Configuration.NotificationStack != nil && len(tail.Header.Configuration.NotificationStack.Entries) > 0 {
			stack = tail.Header.Configuration.NotificationStack
		}
	}
	if stack != nil {
		entries = []core.NotificationStackEntry{}
		for i := range stack.Entries {
			if stack.Entries[i].IsUnread(record.ViewedThroughEventOrdinal) {
				entries = append(entries, stack.Entries[i])
			}
		}
		if slices.ContainsFunc(entries, func(entry core.NotificationStackEntry) bool {
			return entry.Kind == core.NotificationKindNeedsInput
		}) {
			cardDismissal = core.NotificationDismissalStack{Revision: stack.Revision}
		} else if len(entries) > 0 {
			cardDismissal = core.NotificationDismissalReadThrough{Value: entries[len(entries)-1].CompletedOrdinal}
		}
	} else {
		var entry *core.NotificationStackEntry
		if raisedQuestion != nil {
			var message core.EntryMessage
			if target, ok := liveQuestionMessage(live); ok {
				message = core.EntryMessageFound{Value: target}
			} else if live != nil && live.SupportsOpenRequest() {
				message = core.EntryMessageNone{}
			} else if tail := runtimeArg.Transcripts.GetShared(id); live == nil && tail != nil && tail.Header.LastTurnOutcome != nil && tail.Header.LastTurnOutcome.QuestionMessage != nil {
				message = core.EntryMessageFound{Value: *tail.Header.LastTurnOutcome.QuestionMessage}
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
				Kind:             core.NotificationKindNeedsInput,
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
		} else if attention == core.SessionAttentionImportant && live == nil {
			if tail := runtimeArg.Transcripts.GetShared(id); tail != nil && tail.Header.LastTurnOutcome != nil {
				outcome := tail.Header.LastTurnOutcome
				entry = &core.NotificationStackEntry{CompletedAtMs: outcome.CompletedAtMs, CompletedOrdinal: outcome.CompletedOrdinal, Kind: core.NotificationKindImportant, Message: legacyCompletedReply(runtimeArg, id, outcome.CompletedOrdinal)}
			}
		}
		entries = []core.NotificationStackEntry{}
		if entry != nil {
			cardDismissal = dismissal(runtimeArg, id, attention)
			entries = append(entries, *entry)
		}
	}
	var badge core.NotificationKind
	switch {
	case attention == core.SessionAttentionNeedsInput || slices.ContainsFunc(entries, func(entry core.NotificationStackEntry) bool {
		return entry.Kind == core.NotificationKindNeedsInput
	}):
		badge = core.NotificationKindNeedsInput
	case len(entries) == 0:
		return wiretypes.NotificationCard{}, false
	default:
		badge = core.NotificationKindImportant
	}
	var directForm *wiretypes.CardForm
	if holder != nil {
		holderID := *holder
		raisedAt := func(request string) int64 {
			if committed == nil {
				return 0
			}
			turn := committed.Turns.GetShared(holderID)
			if turn == nil {
				return 0
			}
			return turn.PendingFormTimes[request]
		}
		if tail := runtimeArg.Transcripts.GetShared(holderID); tail != nil {
			pending := tail.Header.PendingElicitations
			for i := len(pending) - 1; i >= 0; i-- {
				request := &pending[i]
				if !runtimeArg.Subagents.ContainsKey(holderID) || !request.GoesToParent() {
					form := wiretypes.CardFormElicitation(request, raisedAt(request.ID))
					directForm = &form
					break
				}
			}
		}
		if directForm == nil {
			var questions []*wiretypes.ReviewerQuestion
			for i := range runtimeArg.Metadata.Reviews {
				review := &runtimeArg.Metadata.Reviews[i]
				for j := range review.Questions {
					questions = append(questions, &review.Questions[j])
				}
			}
			for i := len(questions) - 1; i >= 0; i-- {
				question := questions[i]
				if question.Role == holderID && !question.Request.GoesToParent() {
					raisedAtMs := raisedAt(question.Request.ID)
					request := question.SessionRequest()
					form := wiretypes.CardFormElicitation(&request, raisedAtMs)
					directForm = &form
					break
				}
			}
		}
	}
	var nativeRequest *string
	if native != nil && badge == core.NotificationKindNeedsInput {
		nativeRequest = native.V1.PendingInputRequestID
	}
	nativeIsOwn := nativeRequest != nil && native.V1.Agent.OwnerSessionID == id
	var cardHolder *string
	var form *wiretypes.CardForm
	switch {
	case directForm != nil && ((holder != nil && *holder == id) || !nativeIsOwn):
		if holder != nil {
			held := *holder
			cardHolder = &held
		}
		form = directForm
	case nativeRequest != nil:
		owner := native.V1.Agent.OwnerSessionID
		cardHolder = &owner
		var raisedAtMs int64
		if native.V1.PendingInputRaisedAtMs != nil {
			raisedAtMs = *native.V1.PendingInputRaisedAtMs
		}
		var message string
		if native.V1.PendingInputMessage != nil {
			message = *native.V1.PendingInputMessage
		}
		built := wiretypes.CardFormNative(native.V0, native.V1.GenerationOrdinal, *nativeRequest, raisedAtMs, message)
		form = &built
	default:
		if holder != nil {
			held := *holder
			cardHolder = &held
		}
	}
	return wiretypes.NotificationCard{
		SinceMs:   0,
		Badge:     badge,
		Entries:   entries,
		Dismissal: cardDismissal,
		Holder:    cardHolder,
		Form:      form,
	}, true
}

// liveQuestionMessage is `live.and_then(|live| live.question_message())`.
func liveQuestionMessage(live *core.RelayOperationalState) (string, bool) {
	if live == nil {
		return "", false
	}
	return live.QuestionMessage()
}
