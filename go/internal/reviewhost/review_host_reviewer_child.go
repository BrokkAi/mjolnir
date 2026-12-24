// Port of mj-review-host/src/review_host/reviewer_child.rs.

package reviewhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const handbackInstruction = "\n\nReturn your plain-text findings, exactly `No findings.` when there are none, or `Review blocked: <concise reason>` when environment failures prevent inspecting the workspace, as the complete text of a single handback call. Do not edit files or push. After calling handback, stop."

// closeRetryBase is the first retry delay after a reviewer child close fails.
const closeRetryBase = time.Second

// closeRetryCap: a close that keeps failing is retried this rarely. Every
// attempt can queue a worker restart behind the target's other lifecycle work
// (#1456), so a dead child must not be resubmitted every few seconds.
const closeRetryCap = 300 * time.Second

// SweepCloseWidth is how many finished reviewers the restart sweep closes at
// once. Measured on the 120-thread development host, 400 stale reviewers
// destroyed in an isolated store: throughput stopped improving past 32 in
// flight (about 17 closes a second, against 0.8 one at a time; each close
// spends its time in the `ps` scan of the worker-liveness probe), and 8 and
// 16 in flight reached only 4.5 and 5.8 a second. With 2,000 in flight the
// closes saturated tokio's 512-thread blocking pool and an unrelated blocking
// call waited up to 98 seconds; at 128 in flight it waited under 60
// milliseconds. 64 is twice the knee and an eighth of the pool.
const SweepCloseWidth = 64

// CloseAttempts is what the closer has learned about one child's close: how
// many attempts in a row failed and the last failure it reported.
type CloseAttempts struct {
	failures    uint32
	lastFailure *string
	// advancesSweep: the restart sweep started this close, and its first
	// result starts the next swept child.
	advancesSweep bool
}

// failed records one failed attempt. It returns the wait before the next
// attempt and whether the failure is news (the first one, or a different
// cause), so a persistent failure is warned about once rather than at every
// retry.
func (c *CloseAttempts) failed(failure string) (time.Duration, bool) {
	if c.failures < math.MaxUint32 {
		c.failures++
	}
	report := c.lastFailure == nil || *c.lastFailure != failure
	c.lastFailure = &failure
	return core.BackoffDelay(closeRetryBase, closeRetryCap, c.failures), report
}

// ChildClose is one reviewer child close in flight: the child and what its
// attempts have learned (Rust's `(String, CloseAttempts)` owner entry).
type ChildClose struct {
	Child    string
	Attempts CloseAttempts
}

// ChildClosures are the supervised reviewer child close tasks (Rust's
// `tokio::task::JoinSet<Result<(), String>>`). Each task, when it ends, sends
// HostEventChildClosed to the host, which looks its ID up in
// HostState.ChildClosureOwners. The host loop goroutine owns it.
type ChildClosures struct {
	mu      sync.Mutex
	next    uint64
	running map[uint64]context.CancelFunc
	wg      sync.WaitGroup
	events  *async.Unbounded[HostEvent]
}

// NewChildClosures is an empty set whose tasks report to events.
func NewChildClosures(events *async.Unbounded[HostEvent]) *ChildClosures {
	return &ChildClosures{running: map[uint64]context.CancelFunc{}, events: events}
}

// Spawn starts the close of child after delay and returns the task's ID. The
// task panics are reported as the close's Stopped error.
func (c *ChildClosures) Spawn(environment ReviewEnvironment, child string, delay time.Duration) uint64 {
	ctx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	id := c.next
	c.next++
	c.running[id] = cancel
	c.wg.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.wg.Done()
		event := HostEventChildClosed{ID: id}
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					event.Stopped = fmt.Errorf("task panicked: %v", recovered)
				}
			}()
			if delay > 0 && !sleep(ctx, delay) {
				return
			}
			event.Result = environment.CloseChild(ctx, child)
		}()
		if ctx.Err() != nil {
			// A task the shutdown aborted reports nothing.
			return
		}
		_ = c.events.Send(event)
	}()
	return id
}

// IsEmpty reports whether no close is in flight.
func (c *ChildClosures) IsEmpty() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.running) == 0
}

// Finished forgets the task id that reported its end.
func (c *ChildClosures) finished(id uint64) {
	c.mu.Lock()
	cancel, found := c.running[id]
	delete(c.running, id)
	c.mu.Unlock()
	if found {
		cancel()
	}
}

// Shutdown aborts every close in flight and waits for the tasks to end
// (`JoinSet::shutdown`). Their results are discarded.
func (c *ChildClosures) Shutdown() {
	c.abort()
	c.wg.Wait()
}

// abort stops every close in flight without waiting for it: dropping a
// JoinSet.
func (c *ChildClosures) abort() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, cancel := range c.running {
		cancel()
		delete(c.running, id)
	}
}

// reviewerStanding reads one reviewer child's standing off the host's task.
func reviewerStanding(ctx context.Context, environment ReviewEnvironment, child string) (ChildStanding, error) {
	return blockingResult(ctx, "reviewer standing lookup stopped", func() (ChildStanding, error) {
		return environment.ReviewerChildStanding(child)
	})
}

// settleEndedReviewer is the one rule for a reviewer child whose session has
// ended: a handback it recorded is its outcome, and only without one (handback
// nil) does its role fail. Both go to the host as a report, the way a finished
// turn's does, so the host decides them one at a time. Both are idempotent in
// the host.
func settleEndedReviewer(ctx context.Context, events *async.Unbounded[HostEvent], sessionID string, child string, reason l10n.Message, handback *string) {
	var report ReviewerReport = ReviewerReportFailed{Reason: reason}
	if handback != nil {
		report = ReviewerReportAnswer{Text: *handback}
	}
	// No delegation caller waits for this report, so nobody would retry a save
	// that failed: the host does, through `ReviewerEndNotSaved`.
	reply, saved := async.NewOneshot[error]()
	_ = sendHostEvent(events, HostEventReviewerFinished{
		SessionID:      sessionID,
		ChildSessionID: child,
		Report:         report,
		Reply:          reply,
	})
	spawnTask("ended reviewer report", func() {
		if result, err := saved.Recv(ctx); err == nil && result != nil {
			_ = events.Send(HostEventReviewerEndNotSaved{ChildSessionID: child, Reason: reason, Error: result.Error()})
		}
	})
}

func (s *HostState) RegisterReviewerChild(key ReviewKey, role string, prompt string) {
	slot, found := s.Reviews[key]
	if !found {
		return
	}
	group := slot.Open.ActiveGroup
	if group == nil {
		return
	}
	index := slices.IndexFunc(group.Registrations, func(item core.ReviewerRegistration) bool { return item.Role == role })
	if index < 0 {
		return
	}
	registration := group.Registrations[index]
	if registration.ChildSessionID != nil {
		s.LaunchReviewerChild(key, role, false)
		return
	}
	requestKey := registration.RequestKey
	writer := role == core.BriefWriterRole
	// The registration task owns the reviewer's reservation from here on:
	// clear this slot's and the stored group's handles to it, so dropping
	// the slot while RegisterChild is still running cannot release the
	// reservation out from under the commit. The task's copy is the single
	// owner (the driver snapshot holds no ResolvedReviewSettings), and its
	// defer Release below gives the placement back if registration fails.
	var reviewer *ReviewerIdentity
	if writer {
		if group.BriefWriter != nil {
			chosen := *group.BriefWriter
			group.BriefWriter.Reservation = core.ReviewReservation{}
			reviewer = &chosen
		}
	} else if index < len(group.Reviewers) {
		chosen := group.Reviewers[index]
		group.Reviewers[index].Reservation = core.ReviewReservation{}
		if index < len(slot.Reviewers) {
			slot.Reviewers[index].Reservation = core.ReviewReservation{}
		}
		reviewer = &chosen
	}
	if reviewer == nil {
		return
	}
	// A push review covers one repository when it names a worktree, so its
	// reviewer reads context from that checkout, not the session's.
	var workingDirectory *string
	if len(group.Driver.Deltas) == 1 {
		root := group.Driver.Deltas[0].Root
		workingDirectory = &root
	}
	epoch := slot.Epoch
	environment := s.Environment
	events := s.Events
	sessionID := key.SessionID
	ctx := s.taskContext()
	childRole := core.ReviewChildRoleReviewer
	// The writer's prompt carries its own handback instruction.
	startupPrompt := prompt + handbackInstruction
	if writer {
		childRole = core.ReviewChildRoleBriefWriter
		startupPrompt = prompt
	}
	spawnTask("reviewer registration", func() {
		child, err := blockingResult(ctx, "reviewer registration stopped", func() (string, error) {
			// The blocking registration call itself owns the reservation
			// (transferred out of the slot above): if host shutdown cancels
			// ctx while RegisterChild is still running, blockingResult returns
			// early, so releasing here (not in the outer task) keeps the
			// reservation held until RegisterChild either commits it or fails.
			defer reviewer.Reservation.Release()
			return environment.RegisterChild(sessionID, reviewer, childRole, startupPrompt, requestKey, workingDirectory)
		})
		if sendErr := sendHostEvent(events, HostEventChildRegistered{
			SessionID: sessionID,
			Epoch:     epoch,
			Role:      role,
			Result:    async.Result[string]{Value: child, Err: err},
		}); sendErr != nil {
			// A replacement daemon may already have adopted this durable
			// request key. Only that owner may decide whether to close it.
			slog.Warn("reviewer registration finished after host shutdown; startup reconciliation owns the child", "error", sendErr)
		}
	})
}

func (s *HostState) ChildRegistered(sessionID string, epoch uint64, role string, result async.Result[string]) {
	if result.Err != nil {
		s.RoleFailed(sessionID, epoch, role, nil, l10n.Msg("%s", result.Err))
		return
	}
	child := result.Value
	key, found := s.KeyForEpoch(sessionID, epoch)
	if !found {
		s.CloseChild(child)
		return
	}
	slot := s.Reviews[key]
	switch slot.Driver.Phase().(type) {
	case core.TurnReviewPhaseRunning, core.TurnReviewPhaseWritingBrief:
	default:
		s.CloseChild(child)
		return
	}
	var registration *core.ReviewerRegistration
	if group := slot.Open.ActiveGroup; group != nil {
		if index := slices.IndexFunc(group.Registrations, func(item core.ReviewerRegistration) bool { return item.Role == role }); index >= 0 {
			registration = &group.Registrations[index]
		}
	}
	if registration == nil {
		s.CloseChild(child)
		return
	}
	registration.ChildSessionID = &child
	if err := s.Persist(sessionID, PersistenceCompletionLaunchChild{ReviewID: key.ReviewID, Role: role}); err != nil {
		s.Fail(key, l10n.Msg("%s", err))
		s.CloseReviewerChild(key)
	}
	s.Publish(sessionID)
}

func (s *HostState) LaunchReviewerChild(key ReviewKey, role string, fresh bool) {
	slot, found := s.Reviews[key]
	if !found || slot.Open.ActiveGroup == nil {
		return
	}
	group := slot.Open.ActiveGroup
	index := slices.IndexFunc(group.Registrations, func(item core.ReviewerRegistration) bool { return item.Role == role })
	if index < 0 || group.Registrations[index].ChildSessionID == nil {
		return
	}
	child := *group.Registrations[index].ChildSessionID
	if !slices.ContainsFunc(slot.Driver.AwaitedCommands(), func(awaited [2]string) bool { return awaited[0] == role }) {
		return
	}
	// Startup owns the relay command ID; driver role keys only identify
	// logical review work and are not the prompt the child answered.
	requestKey := group.Registrations[index].RequestKey
	epoch := slot.Epoch
	environment := s.Environment
	events := s.Events
	sessionID := key.SessionID
	ctx := s.taskContext()
	spawnTask("reviewer child launch", func() {
		if !fresh {
			// A restored child may still be running its worker turn, and a
			// start error after a restart can be transient, so only the
			// store's record that its session ended settles the role.
			standing, err := reviewerStanding(ctx, environment, child)
			if err != nil {
				// Starting a child that may have ended, or failing one that
				// may be live, would each be a guess. The role stays pending
				// and the read is repeated.
				slog.Warn("could not read a restored reviewer's standing", "child_session_id", child, "error", err)
				_ = sendHostEvent(events, HostEventReviewerStandingUnread{
					SessionID: sessionID,
					Epoch:     epoch,
					Role:      role,
					Origin:    StandingReadRestored{},
					Error:     err.Error(),
				})
				return
			}
			if standing.Ended != nil {
				settleEndedReviewer(ctx, events, sessionID, child,
					l10n.Msg("the reviewer's session ended before the review was restored (%s)", *standing.Ended),
					standing.answerToStartup(requestKey))
				return
			}
		}
		if err := environment.StartChild(ctx, child); err != nil {
			if fresh {
				slog.Warn("reviewer child failed to start", "child_session_id", child, "error", err)
				_ = sendHostEvent(events, HostEventRoleFailed{
					SessionID:      sessionID,
					Epoch:          epoch,
					Role:           role,
					ChildSessionID: &child,
					Reason:         l10n.Msg("the reviewer failed to start: %s", err),
				})
			} else {
				slog.Warn("reviewer child startup reconciliation did not finish", "child_session_id", child, "error", err)
			}
		}
	})
}

// ReviewerStandingUnread reads a reviewer's standing again after the delay the
// review uses for its other retries, until a read answers. The role is not
// settled in between: a failed read says nothing about whether it saved a
// handback.
func (s *HostState) ReviewerStandingUnread(sessionID string, epoch uint64, role string, origin StandingRead, errorText string) {
	key, found := s.KeyForEpoch(sessionID, epoch)
	if !found {
		return
	}
	delay := s.Reviews[key].TakeRetryDelay()
	slog.Warn("reviewer's standing will be read again", "session_id", sessionID, "role", role,
		"origin", origin.String(), "error", errorText, "retry_in_seconds", int64(delay/time.Second))
	events := s.Events
	ctx := s.taskContext()
	spawnTask("reviewer standing retry", func() {
		if sleep(ctx, delay) {
			_ = events.Send(HostEventRetryReviewerStanding{SessionID: sessionID, Epoch: epoch, Role: role, Origin: origin})
		}
	})
}

// ReviewerEndNotSaved: an ended reviewer's report did not save. Report it
// again after the review's retry delay; the host holds no other record that it
// ended.
func (s *HostState) ReviewerEndNotSaved(child string, reason l10n.Message, errorText string) {
	var slot *ReviewSlot
	for _, key := range sortedKeys(s.Reviews) {
		if registeredChild(&s.Reviews[key].Open, child) {
			slot = s.Reviews[key]
			break
		}
	}
	if slot == nil {
		return
	}
	delay := slot.TakeRetryDelay()
	slog.Warn("an ended reviewer's report did not save; it will be reported again", "child_session_id", child, "error", errorText,
		"retry_in_seconds", int64(delay/time.Second))
	events := s.Events
	ctx := s.taskContext()
	spawnTask("ended reviewer report retry", func() {
		if sleep(ctx, delay) {
			_ = events.Send(HostEventChildEnded{ChildSessionID: child, Reason: reason})
		}
	})
}

func (s *HostState) CloseReviewerChild(key ReviewKey) {
	slot, found := s.Reviews[key]
	if !found || slot.Open.ActiveGroup == nil {
		return
	}
	var children []string
	for _, item := range slot.Open.ActiveGroup.Registrations {
		if item.ChildSessionID != nil {
			children = append(children, *item.ChildSessionID)
		}
	}
	for _, child := range children {
		s.CloseChild(child)
	}
}

func (s *HostState) CloseReviewerRole(key ReviewKey, role string) {
	slot, found := s.Reviews[key]
	if !found || slot.Open.ActiveGroup == nil {
		return
	}
	for _, item := range slot.Open.ActiveGroup.Registrations {
		if item.Role == role {
			if item.ChildSessionID != nil {
				s.CloseChild(*item.ChildSessionID)
			}
			return
		}
	}
}

// closeInFlight is whether a close of child is already supervised.
func (s *HostState) closeInFlight(child string) bool {
	for _, owner := range s.ChildClosureOwners {
		if owner.Child == child {
			return true
		}
	}
	return false
}

// CloseNextSweptChild starts the close of the next child the restart sweep
// queued, if any.
func (s *HostState) CloseNextSweptChild() {
	for len(s.SweepQueue) > 0 {
		child := s.SweepQueue[0]
		s.SweepQueue = s.SweepQueue[1:]
		if s.closeInFlight(child) {
			continue
		}
		s.spawnChildClose(child, 0, CloseAttempts{advancesSweep: true})
		return
	}
}

func (s *HostState) CloseChild(child string) {
	if s.closeInFlight(child) {
		return
	}
	s.spawnChildClose(child, 0, CloseAttempts{})
}

func (s *HostState) spawnChildClose(child string, delay time.Duration, attempts CloseAttempts) {
	id := s.ChildClosures.Spawn(s.Environment, child, delay)
	s.ChildClosureOwners[id] = &ChildClose{Child: child, Attempts: attempts}
}

// ChildClosed handles the end of a close task: result is the close's own
// result and stopped is why the task ended without one.
func (s *HostState) ChildClosed(id uint64, result error, stopped error) {
	s.ChildClosures.finished(id)
	owner, found := s.ChildClosureOwners[id]
	if !found {
		slog.Error("a supervised child close has no owner", "task", id)
		return
	}
	delete(s.ChildClosureOwners, id)
	attempts := owner.Attempts
	if attempts.advancesSweep {
		attempts.advancesSweep = false
		s.CloseNextSweptChild()
	}
	var failure string
	switch {
	case stopped != nil:
		failure = fmt.Sprintf("reviewer cleanup task stopped: %s", stopped)
	case result != nil:
		failure = result.Error()
	default:
		if attempts.failures > 0 {
			slog.Info("reviewer child closed after earlier failures", "child_session_id", owner.Child, "failed_attempts", attempts.failures)
		}
		return
	}
	delay, report := attempts.failed(failure)
	if report {
		slog.Warn("could not close reviewer child; its borrowed target remains owned and cleanup will keep retrying with backoff",
			"child_session_id", owner.Child, "error", failure, "retry_in_seconds", int64(delay/time.Second))
	} else {
		slog.Debug("reviewer child close failed again", "child_session_id", owner.Child, "error", failure, "retry_in_seconds", int64(delay/time.Second))
	}
	s.spawnChildClose(owner.Child, delay, attempts)
}

// sameDriverSnapshot is Rust's equality of two driver snapshots: their
// persisted forms hold every member.
func sameDriverSnapshot(left, right core.ReviewDriverSnapshot) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}

func (s *HostState) RoleFailed(sessionID string, epoch uint64, role string, child *string, reason l10n.Message) {
	key, found := s.KeyForEpoch(sessionID, epoch)
	if !found {
		return
	}
	slot := s.Reviews[key]
	prior := slot.Driver.Snapshot()
	// A brief writer that cannot run never fails the review: the reviewers
	// start without a brief.
	var requests []core.ReviewRequest
	if role == core.BriefWriterRole {
		requests = slot.Driver.BriefFailed(reason.English())
	} else {
		requests = slot.Driver.RoleFailed(role, child, reason)
	}
	// A role that already has an outcome, or a review already finished, is not
	// failed again, and a repeated failure persists nothing.
	if sameDriverSnapshot(prior, slot.Driver.Snapshot()) {
		return
	}
	slot.SyncGroup()
	if failed, isFailed := slot.Driver.LastVerdict().(core.ReviewVerdictFailed); isFailed {
		Answer(slot.StartReply, StartRefusal(failed.Reason))
		slot.StartReply = nil
		slot.Open.Active = nil
	}
	if err := s.Persist(sessionID, nil); err != nil {
		s.Fail(key, l10n.Msg("%s", err))
		return
	}
	s.Run(key, requests)
}

// ChildEnded handles a reviewer child's session ending. A handback it recorded
// is its outcome; without one its role fails, through ReviewerFinished like
// every other reviewer outcome, so the group resolves like any other reviewer
// failure.
func (s *HostState) ChildEnded(child string, reason l10n.Message) {
	var (
		key        ReviewKey
		slot       *ReviewSlot
		role       string
		requestKey string
	)
	for _, candidate := range sortedKeys(s.Reviews) {
		group := s.Reviews[candidate].Open.ActiveGroup
		if group == nil {
			continue
		}
		index := slices.IndexFunc(group.Registrations, func(item core.ReviewerRegistration) bool {
			return item.ChildSessionID != nil && *item.ChildSessionID == child
		})
		if index >= 0 {
			key, slot = candidate, s.Reviews[candidate]
			role, requestKey = group.Registrations[index].Role, group.Registrations[index].RequestKey
			break
		}
	}
	if slot == nil {
		return
	}
	sessionID := key.SessionID
	epoch := slot.Epoch
	// A handback that is waiting behind a saving outcome settles the role,
	// unless its save fails: the end is noted so that save's failure reports it
	// again.
	if slices.ContainsFunc(slot.QueuedOutcomes, func(queued ReviewerHandback) bool { return queued.ChildSessionID == child }) {
		if slot.EndedWhileQueued == nil {
			slot.EndedWhileQueued = map[string]l10n.Message{}
		}
		slot.EndedWhileQueued[child] = reason
		return
	}
	environment := s.Environment
	events := s.Events
	ctx := s.taskContext()
	spawnTask("ended reviewer standing", func() {
		// A handback the child recorded before it ended is its outcome.
		standing, err := reviewerStanding(ctx, environment, child)
		if err != nil {
			// Failing the role now could discard a handback the child saved,
			// so the role stays pending and the read is repeated.
			slog.Warn("could not check an ended reviewer for a handback", "child_session_id", child, "error", err)
			_ = sendHostEvent(events, HostEventReviewerStandingUnread{
				SessionID: sessionID,
				Epoch:     epoch,
				Role:      role,
				Origin:    StandingReadEnded{ChildSessionID: child, Reason: reason},
				Error:     err.Error(),
			})
			return
		}
		handback := standing.answerToStartup(requestKey)
		slog.Info("reviewer child ended", "child_session_id", child, "session_id", sessionID, "role", role, "reason", reason.English(), "found_handback", handback != nil)
		settleEndedReviewer(ctx, events, sessionID, child, reason, handback)
	})
}

func (s *HostState) ReviewerFinished(sessionID string, childSessionID string, report ReviewerReport, reply *async.OneshotSender[error]) {
	key, found := s.KeyForChild(sessionID, childSessionID)
	if !found {
		reply.Send(nil)
		return
	}
	slot, held := s.Reviews[key]
	if !held || slot.Open.ActiveGroup == nil {
		reply.Send(nil)
		return
	}
	group := slot.Open.ActiveGroup
	index := slices.IndexFunc(group.Registrations, func(item core.ReviewerRegistration) bool {
		return item.ChildSessionID != nil && *item.ChildSessionID == childSessionID
	})
	if index < 0 {
		reply.Send(nil)
		return
	}
	if slot.PendingOutcome != nil {
		slot.QueuedOutcomes = append(slot.QueuedOutcomes, ReviewerHandback{
			ChildSessionID: childSessionID,
			Report:         report,
			Reply:          reply,
		})
		return
	}
	role := group.Registrations[index].Role
	var ended *ChildEnd
	if reason, noted := slot.EndedWhileQueued[childSessionID]; noted {
		delete(slot.EndedWhileQueued, childSessionID)
		ended = &ChildEnd{ChildSessionID: childSessionID, Reason: reason}
	}
	var commandID string
	if role == core.BriefWriterRole {
		commandID = core.BriefWriterCommandID(group.Driver.ReviewID)
	} else {
		position := slices.IndexFunc(group.Driver.Roles, func(item core.ReviewerOutcomeSlot) bool { return item.Role == role })
		if position < 0 {
			reply.Send(errors.New("review command is missing"))
			return
		}
		commandID = group.Driver.Roles[position].CommandID
	}
	prior := cloneOpenReview(slot.Open)
	priorDriver := slot.Driver.Snapshot()
	var reports []store.AcceptedReport
	var requests []core.ReviewRequest
	switch report := report.(type) {
	case ReviewerReportAnswer:
		if role == core.BriefWriterRole {
			requests = slot.Driver.BriefWritten(report.Text)
			break
		}
		requests = slot.Driver.RoleTurnCompleted(commandID, childSessionID, report.Text)
		// The driver owns whether this answer settled the role. Only a clean
		// or findings outcome used the text, and that text is what the store
		// must record.
		for _, row := range slot.Driver.Roles() {
			if row.Role == role {
				if row.State == core.RoleStateClean || row.State == core.RoleStateFindings {
					reports = append(reports, store.AcceptedReport{ReviewID: key.ReviewID, Role: role, Text: report.Text})
				}
				break
			}
		}
	case ReviewerReportFailed:
		if role == core.BriefWriterRole {
			requests = slot.Driver.BriefFailed(report.Reason.English())
		} else {
			requests = slot.Driver.RoleFailed(role, &childSessionID, report.Reason)
		}
	}
	if sameDriverSnapshot(priorDriver, slot.Driver.Snapshot()) {
		reply.Send(nil)
		return
	}
	slot.SyncGroup()
	if failed, isFailed := slot.Driver.LastVerdict().(core.ReviewVerdictFailed); isFailed {
		Answer(slot.StartReply, StartRefusal(failed.Reason))
		slot.StartReply = nil
		slot.Open.Active = nil
	}
	slot.PendingOutcome = &PendingOutcome{Prior: prior, Ended: ended}
	epoch := slot.Epoch
	state, err := s.Compose(sessionID)
	if err != nil {
		reply.Send(err)
		s.Fail(key, l10n.Msg("review state is not loaded"))
		return
	}
	request := PersistenceRequestSaveReviewerOutcome{
		SessionID: sessionID,
		Epoch:     epoch,
		State:     &state,
		Reports:   reports,
		Requests:  requests,
		Reply:     reply,
	}
	if s.Persistence == nil || s.Persistence.Send(request) != nil {
		reply.Send(errors.New("review persistence stopped"))
		s.Fail(key, l10n.Msg("review persistence stopped"))
	}
}

func (s *HostState) ReviewerOutcomeSaved(sessionID string, epoch uint64, requests []core.ReviewRequest, result error) {
	key, found := s.KeyForEpoch(sessionID, epoch)
	if !found {
		return
	}
	slot := s.Reviews[key]
	pending := slot.PendingOutcome
	slot.PendingOutcome = nil
	var ended *ChildEnd
	rolledBack := false
	if pending != nil && result != nil {
		if group := pending.Prior.ActiveGroup; group != nil {
			if driver, err := review.TurnReviewDriverRestore(group.Driver); err == nil {
				slot.Driver = driver
				slot.Open = pending.Prior
				rolledBack = true
			}
		}
		ended = pending.Ended
	}
	if rolledBack {
		// Another review's save queued while this outcome was being saved
		// listed it as settled. A save of the restored state follows it in the
		// lane and takes that back.
		if err := s.Persist(sessionID, nil); err != nil {
			slog.Warn("could not queue the repair of a failed outcome save", "session_id", sessionID, "error", err)
		}
	}
	if result == nil {
		s.Run(key, requests)
	} else {
		// The delegation that handed this reviewer's report in may be gone
		// with its session, and the end it superseded is on no other record:
		// settle the role from the standing again.
		if ended != nil {
			s.ReviewerEndNotSaved(ended.ChildSessionID, ended.Reason, result.Error())
		}
		// A destroyed requester can never save this outcome, and no retry
		// would change that.
		s.DropReviewIfOwnerGone(sessionID, epoch, nil)
	}
	var queued []ReviewerHandback
	if current, held := s.Reviews[key]; held {
		queued = current.QueuedOutcomes
		current.QueuedOutcomes = nil
	}
	for _, handback := range queued {
		s.ReviewerFinished(sessionID, handback.ChildSessionID, handback.Report, handback.Reply)
	}
}
