// Port of mj-review-host/src/review_host/resolve.rs.

package reviewhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Resolve cancels every review of the session, and every preparation of one.
// The error says why nothing was cancelled.
func (s *HostState) Resolve(sessionID string, resolution core.Resolution) error {
	if resolution != core.ResolutionCancelled {
		return errors.New("reviews deliver their verdict automatically; only Cancel is available")
	}
	cancelled := false
	for _, preparation := range s.Preparations {
		if preparation.SessionID == sessionID {
			preparation.Cancel.Cancel()
			cancelled = true
		}
	}
	for _, key := range sortedKeys(s.PendingOpen) {
		if key.SessionID == sessionID {
			s.PendingOpen[key].Cancel.Cancel()
			cancelled = true
		}
	}
	var refusal error
	for _, key := range s.KeysOf(sessionID) {
		if err := s.cancelReview(key); err != nil {
			if refusal == nil {
				refusal = err
			}
		} else {
			cancelled = true
		}
	}
	if cancelled {
		return nil
	}
	if refusal != nil {
		return refusal
	}
	return errors.New("no review is open for that session")
}

func (s *HostState) cancelReview(key ReviewKey) error {
	slot, found := s.Reviews[key]
	if !found {
		return errors.New("no review is open for that session")
	}
	if !slot.Delivery.Cancel() {
		return errors.New("approval recording has finished; the verdict is being saved")
	}
	if s.NextEpoch < math.MaxUint64 {
		s.NextEpoch++
	}
	slot.Epoch = s.NextEpoch
	slot.Finishing = false
	requests := slot.Driver.Cancel()
	slot.SyncGroup()
	s.Run(key, requests)
	return nil
}

// Fail ends a review that cannot continue without advancing its baseline.
func (s *HostState) Fail(key ReviewKey, message string) {
	slot, found := s.Reviews[key]
	if !found {
		return
	}
	Answer(slot.StartReply, StartRefusal(message))
	slot.StartReply = nil
	slot.Open.Active = nil
	requests := slot.Driver.RequestFailed(message)
	slot.SyncGroup()
	if err := s.Persist(key.SessionID, nil); err != nil {
		slog.Warn("could not queue failed review persistence", "session_id", key.SessionID, "error", err)
	}
	s.Run(key, requests)
}

func (s *HostState) Run(key ReviewKey, requests []core.ReviewRequest) {
	// Verdict delivery can discard the group. Transfer its child ownership to
	// supervised cleanup before that asynchronous delivery starts.
	for _, request := range requests {
		if closing, isClose := request.(core.ReviewRequestCloseReviewer); isClose {
			s.CloseReviewerRole(key, closing.Role)
		}
	}
	if s.finishPush(key, requests) {
		s.Publish(key.SessionID)
		return
	}
	for _, request := range requests {
		if _, isClose := request.(core.ReviewRequestCloseReviewer); !isClose {
			s.RunOne(key, request)
		}
	}
	s.Publish(key.SessionID)
}

// finishPush: the host owns verdict delivery; the driver still owns review
// classification. Delivery has two steps. The worker records an approved tree
// in a task; the host then decides what the session's state becomes and
// queues the one durable write that ends the review. It reports whether the
// review is finishing.
func (s *HostState) finishPush(key ReviewKey, requests []core.ReviewRequest) bool {
	slot, found := s.Reviews[key]
	if !found {
		return false
	}
	if slot.Driver.Finished() {
		return false
	}
	if slot.Finishing {
		return true
	}
	verdict := slot.Driver.LastVerdict()
	if verdict == nil {
		return false
	}
	slot.Finishing = true
	completion := &PushCompletion{
		SessionID: key.SessionID,
		Epoch:     slot.Epoch,
		Control:   s.Control,
		Deltas:    slices.Clone(slot.Driver.Deltas()),
		Verdict:   verdict,
		Delivery:  slot.Delivery,
	}
	var queued error = errors.New("review persistence stopped")
	if s.Persistence != nil {
		if err := s.Persistence.Send(PersistenceRequestFinishPush{Completion: completion}); err == nil {
			queued = nil
		}
	}
	if queued != nil {
		s.RetryPushDelivery(key, fmt.Sprintf("Before-push review failed: %s", queued))
	}
	return true
}

// Deliver: the worker answered for a verdict's approval. Decides what the
// session's state becomes and queues the durable write that ends the review:
// its verdict messages and the row without it, in one step.
func (s *HostState) Deliver(key ReviewKey, approval Approval) {
	slot, found := s.Reviews[key]
	if !found {
		return
	}
	// Worker waits are resumable from the terminal snapshot and must not delay
	// handoff. Only the final durable delivery owns daemon admission.
	admission, err := core.UpgradeActivityUnlessDraining("push review verdict")
	if err != nil {
		s.DeliveryFailed(key, fmt.Sprintf("push review delivery deferred for daemon handoff: %s", err))
		return
	}
	// The admission ends with this function unless the delivery commit takes
	// it over.
	handedOn := false
	defer func() {
		if !handedOn {
			admission.Release()
		}
	}()
	if !slot.Delivery.beginCommit() {
		s.DeliveryFailed(key, "approval recording cancelled")
		return
	}
	verdict, recorded := approval.Verdict, approval.Recorded
	deltas := slices.Clone(slot.Driver.Deltas())
	epoch := slot.Epoch
	// The worker's protocol as the latest view reports it: a restored review
	// has none of its own, and a worker can be replaced while a review runs.
	protocol := slot.Protocol
	if watch, watched := s.Sessions[key.SessionID]; watched && watch.Protocol != nil {
		protocol = *watch.Protocol
	}
	delivery := slot.Delivery
	roots := make([]string, len(deltas))
	for index, delta := range deltas {
		roots[index] = delta.Root
	}
	owner, loaded := s.ReviewState[key.SessionID]
	if !loaded {
		s.DeliveryFailed(key, "the review state is not loaded")
		return
	}
	// The latest verdict for a root replaces the outstanding one. A session
	// whose worker cannot choose between verdicts keeps one.
	undo := []core.PushFindingsRecord{}
	for _, record := range owner.Part.PushFindings {
		if !ConcurrentReviews(protocol) || slices.ContainsFunc(roots, func(root string) bool { return record.Covers(root) }) {
			undo = append(undo, clonePushFindingsRecord(record))
		}
	}
	if ConcurrentReviews(protocol) {
		owner.Part.RetireFindings(roots)
	} else {
		owner.Part.PushFindings = nil
	}
	if findings, isFindings := verdict.(core.ReviewVerdictFindings); isFindings && verdict.IsComplete() {
		owner.Part.RecordFindingsRound(roots, key.ReviewID)
		headCommits := map[string]string{}
		for _, delta := range deltas {
			if delta.HeadCommit != nil && *delta.HeadCommit != "" {
				headCommits[delta.Root] = *delta.HeadCommit
			}
		}
		owner.Part.RecordChainHeads(headCommits, &key.ReviewID)
		baseCommits := map[string]string{}
		for _, delta := range deltas {
			if delta.BaseCommit != nil {
				baseCommits[delta.Root] = *delta.BaseCommit
			}
		}
		trees := map[string][2]string{}
		for _, delta := range deltas {
			head := ""
			if delta.HeadCommit != nil {
				head = *delta.HeadCommit
			}
			trees[delta.Root] = [2]string{delta.CurrentTree, head}
		}
		owner.Part.ReplaceFindings(core.PushFindingsRecord{
			ReviewID:    key.ReviewID,
			BaseCommits: baseCommits,
			Trees:       trees,
			Stacked:     stackedByRoot(deltas),
			Synthesis:   findings.Synthesis,
		})
	}
	if recorded {
		owner.Part.AdvanceReviewBases(roots)
	}
	resolution := core.FinishedReviewResolutionCompleted
	if _, failed := verdict.(core.ReviewVerdictFailed); failed {
		resolution = core.FinishedReviewResolutionFailed
	}
	slot.LeavingRow = true
	slot.DeliveryUndo = &undo
	state, err := s.Compose(key.SessionID)
	if err == nil {
		switch {
		case s.Persistence == nil:
			err = errors.New("review persistence stopped")
		default:
			commit := &DeliveryCommit{
				SessionID:  key.SessionID,
				Epoch:      epoch,
				ReviewID:   key.ReviewID,
				Events:     verdictEvents(key.SessionID, key.ReviewID, deltas, verdict, &state),
				State:      state,
				Verdict:    verdict,
				Resolution: resolution,
				Delivery:   delivery,
				Admission:  admission,
			}
			if sendErr := s.Persistence.Send(PersistenceRequestDeliver{Commit: commit}); sendErr != nil {
				err = errors.New("review persistence stopped")
			} else {
				handedOn = true
			}
		}
	}
	if err != nil {
		delivery.retry()
		slot.LeavingRow = false
		s.DeliveryFailed(key, err.Error())
	}
}

// DeliveryFailed: a delivery step did not finish. The review stays open with
// its group stored, and delivery tries again, unless the requester is gone.
func (s *HostState) DeliveryFailed(key ReviewKey, errorText string) {
	var undo *[]core.PushFindingsRecord
	var epoch *uint64
	if slot, held := s.Reviews[key]; held {
		slot.LeavingRow = false
		undo = slot.DeliveryUndo
		slot.DeliveryUndo = nil
		current := slot.Epoch
		epoch = &current
	}
	// The verdict was not delivered, so its findings are not recorded: a save
	// made before the retry must not carry them.
	if owner, held := s.ReviewState[key.SessionID]; undo != nil && held {
		owner.Part.PushFindings = slices.DeleteFunc(owner.Part.PushFindings, func(record core.PushFindingsRecord) bool {
			return record.ReviewID == key.ReviewID
		})
		for _, original := range *undo {
			position := slices.IndexFunc(owner.Part.PushFindings, func(record core.PushFindingsRecord) bool {
				return record.ReviewID == original.ReviewID
			})
			if position >= 0 {
				maps.Copy(owner.Part.PushFindings[position].Trees, original.Trees)
			} else {
				owner.Part.PushFindings = append(owner.Part.PushFindings, original)
			}
		}
	}
	if epoch != nil {
		// A save queued while the delivery was in flight left this review out
		// and carried its tentative findings; the lane runs it after the
		// failed delivery. A save of the restored state follows it.
		if err := s.Persist(key.SessionID, nil); err != nil {
			slog.Warn("could not queue the repair of a failed delivery", "session_id", key.SessionID, "error", err)
		}
	}
	s.CloseReviewerChild(key)
	if epoch != nil {
		s.DropReviewIfOwnerGone(key.SessionID, *epoch, ReviewStepPushRetry{Error: errorText})
	}
}

func (s *HostState) RetryPushDelivery(key ReviewKey, errorText string) {
	slot, found := s.Reviews[key]
	if !found {
		return
	}
	slot.Finishing = false
	delay := slot.TakeRetryDelay()
	epoch := slot.Epoch
	slog.Warn("push review delivery will retry", "session_id", key.SessionID, "error", errorText, "retry_in_seconds", int64(delay/time.Second))
	if delay == time.Second {
		s.RecordNotice(key.SessionID, fmt.Sprintf("Before-push review verdict delivery failed: %s; retrying while the push stays blocked.", errorText))
	}
	events := s.Events
	ctx := s.taskContext()
	sessionID := key.SessionID
	spawnTask("push delivery retry", func() {
		if sleep(ctx, delay) {
			_ = events.Send(HostEventRetryPushDelivery{SessionID: sessionID, Epoch: epoch})
		}
	})
}

// sleep waits for delay and reports whether the wait ran its course, false
// when ctx ended first (`tokio::time::sleep` in a task the runtime drops).
func sleep(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// verdictEvents are the messages that tell the requester what a review
// decided, one per repository.
func verdictEvents(owner string, reviewID string, deltas []core.RepoDelta, verdict core.ReviewVerdict, state *core.TurnReviewState) []core.MailboxEvent {
	events := make([]core.MailboxEvent, 0, len(deltas))
	for _, delta := range deltas {
		verdict := verdict
		if findings, isFindings := verdict.(core.ReviewVerdictFindings); isFindings && verdict.IsComplete() {
			if chain, held := state.ReviewChains[delta.Root]; held {
				round := chain.Round
				findings.Evidence.ChainRound = &round
				armed := chain.IsArmed()
				if chain.LastCountedReviewID != nil && *chain.LastCountedReviewID == reviewID {
					armed = chain.LastCountedArmed
				}
				findings.Evidence.Checkin = nil
				if armed {
					target := core.ReviewCheckinTargetUser
					findings.Evidence.Checkin = &target
				}
				verdict = findings
			}
		}
		baseCommit, headCommit := "", ""
		if delta.BaseCommit != nil {
			baseCommit = *delta.BaseCommit
		}
		if delta.HeadCommit != nil {
			headCommit = *delta.HeadCommit
		}
		events = append(events, core.MailboxEvent{
			Key:         fmt.Sprintf("push-review:%s:%s:%s", owner, reviewID, delta.Root),
			Source:      "review",
			Wake:        true,
			CreatedAtMs: uint64(max(core.EpochMillis(), 0)),
			Body: core.MailboxEventBodyReviewVerdict{
				ReviewID:   reviewID,
				Repository: delta.Root,
				BaseCommit: baseCommit,
				HeadCommit: headCommit,
				Tree:       delta.CurrentTree,
				Verdict:    verdict,
			},
		})
	}
	return events
}

// stackedByRoot maps each repository to the published prerequisite its
// review base was stacked on.
func stackedByRoot(deltas []core.RepoDelta) map[string]string {
	stacked := map[string]string{}
	for _, delta := range deltas {
		if delta.Stacked != nil {
			stacked[delta.Root] = *delta.Stacked
		}
	}
	return stacked
}

// RecordApproval is the worker's part of a verdict: record an approved tree as
// reviewed. A worker that refuses it for good turns the verdict into a
// failure.
func RecordApproval(ctx context.Context, completion PushCompletion) (Approval, error) {
	cancellation := completion.Delivery.cancellation()
	if !completion.Verdict.IsClean() {
		return Approval{Verdict: completion.Verdict, Recorded: false}, nil
	}
	trees := map[string][2]string{}
	for _, delta := range completion.Deltas {
		head := ""
		if delta.HeadCommit != nil {
			head = *delta.HeadCommit
		}
		trees[delta.Root] = [2]string{delta.CurrentTree, head}
	}
	// The recording stops when the delivery is cancelled, which cancels the
	// context the worker request waits under.
	recording, stop := context.WithCancel(ctx)
	defer stop()
	stopOnCancel := context.AfterFunc(cancellation.Context(), stop)
	defer stopOnCancel()
	_, err := PushAction(recording, completion.Control, completion.SessionID, client.ReviewerActionRecordReviewed{Trees: trees, Stacked: stackedByRoot(completion.Deltas)})
	if err == nil {
		return Approval{Verdict: completion.Verdict, Recorded: true}, nil
	}
	if cancellation.IsCancelled() {
		return Approval{}, errors.New("approval recording cancelled")
	}
	var rejected *sessionruntime.RelayRejected
	if errors.As(err, &rejected) && !rejected.IsRetryable() {
		return Approval{
			Verdict:  core.ReviewVerdictFailed{Reason: fmt.Sprintf("approval recording failed: %s", err)},
			Recorded: false,
		}, nil
	}
	return Approval{}, fmt.Errorf("approval recording failed: %s", err)
}

// CommitDelivery is the durable end of a verdict, in one admitted step: the
// messages that carry it, then the row the host composed without this review.
// The host already took the delivery's commit, so a cancellation can no longer
// stop it.
func CommitDelivery(ctx context.Context, environment ReviewEnvironment, commit DeliveryCommit) (core.ReviewVerdict, error) {
	result, err := blockingResult(ctx, "push verdict task stopped", func() (core.ReviewVerdict, error) {
		if commit.Admission != nil {
			defer commit.Admission.Release()
		}
		for index := range commit.Events {
			if err := environment.EnqueueVerdict(commit.SessionID, &commit.Events[index]); err != nil {
				return nil, err
			}
		}
		if err := environment.CloseReview(commit.SessionID, commit.ReviewID, &commit.State, commit.Resolution); err != nil {
			return nil, err
		}
		return commit.Verdict, nil
	})
	if err != nil {
		commit.Delivery.retry()
	}
	return result, err
}

// PushAction sends one reviewer action to the session's worker.
func PushAction(ctx context.Context, control sessionruntime.SessionManagerControl, session string, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	started := time.Now()
	handle, err := control.Session(ctx, session)
	if err != nil {
		return nil, err
	}
	slog.Info("review session lookup completed", "session_id", session, "elapsed_ms", time.Since(started).Milliseconds())
	return handle.Reviewer(ctx, action)
}

// deliveryPhase is where a verdict's delivery is.
type deliveryPhase int

const (
	deliveryPhasePending deliveryPhase = iota
	// deliveryPhaseRecording: the worker is recording the approval; token
	// cancels the wait.
	deliveryPhaseRecording
	deliveryPhaseCommitting
	deliveryPhaseCancelled
)

// Delivery is the transition to committing and user cancellation sharing one
// decision point. Once committing starts there is no worker wait left to
// cancel. The zero value is a delivery in its first phase.
type Delivery struct {
	mu    sync.Mutex
	phase deliveryPhase
	// token is the recording phase's cancellation.
	token *async.CancellationToken
}

func (d *Delivery) cancellation() *async.CancellationToken {
	d.mu.Lock()
	defer d.mu.Unlock()
	token := async.NewCancellationToken()
	if d.phase == deliveryPhaseCancelled {
		token.Cancel()
	} else {
		d.phase = deliveryPhaseRecording
		d.token = token
	}
	return token
}

func (d *Delivery) beginCommit() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.phase == deliveryPhaseCancelled {
		return false
	}
	d.phase = deliveryPhaseCommitting
	d.token = nil
	return true
}

func (d *Delivery) retry() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.phase == deliveryPhaseCommitting {
		d.phase = deliveryPhasePending
	}
}

// Cancel stops the wait for the worker, and reports false when the delivery
// is already committing and cannot be cancelled.
func (d *Delivery) Cancel() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.phase == deliveryPhaseCommitting {
		return false
	}
	if d.phase == deliveryPhaseRecording {
		d.token.Cancel()
	}
	d.phase = deliveryPhaseCancelled
	d.token = nil
	return true
}
