// Port of mj-review-host/src/review_host/reviewer_child.rs.

package reviewhost

import (
	"context"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

const handbackInstruction = "\n\nReturn your plain-text findings, or exactly `No findings.` when there are none, as the complete text of a single handback call. Do not edit files or push. After calling handback, stop."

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
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs CloseAttempts::failed")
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
	events  *core.Unbounded[HostEvent]
}

// NewChildClosures is an empty set whose tasks report to events.
func NewChildClosures(events *core.Unbounded[HostEvent]) *ChildClosures {
	return &ChildClosures{running: map[uint64]context.CancelFunc{}, events: events}
}

// Spawn starts the close of child after delay and returns the task's ID. The
// task panics are reported as the close's Stopped error.
func (c *ChildClosures) Spawn(environment ReviewEnvironment, child string, delay time.Duration) uint64 {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs ChildClosures::spawn")
}

// IsEmpty reports whether no close is in flight.
func (c *ChildClosures) IsEmpty() bool {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs ChildClosures::is_empty")
}

// Finished forgets the task id that reported its end.
func (c *ChildClosures) finished(id uint64) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs ChildClosures::finished")
}

// Shutdown aborts every close in flight and waits for the tasks to end
// (`JoinSet::shutdown`). Their results are discarded.
func (c *ChildClosures) Shutdown() {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs ChildClosures::shutdown")
}

// reviewerStanding reads one reviewer child's standing off the host's task.
func reviewerStanding(ctx context.Context, environment ReviewEnvironment, child string) (ChildStanding, error) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs reviewer_standing")
}

// settleEndedReviewer is the one rule for a reviewer child whose session has
// ended: a handback it recorded is its outcome, and only without one (handback
// nil) does its role fail. Both go to the host as a report, the way a finished
// turn's does, so the host decides them one at a time. Both are idempotent in
// the host.
func settleEndedReviewer(events *core.Unbounded[HostEvent], sessionID string, child string, reason string, handback *string) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs settle_ended_reviewer")
}

func (s *HostState) RegisterReviewerChild(key ReviewKey, role string, prompt string) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::register_reviewer_child")
}

func (s *HostState) ChildRegistered(sessionID string, epoch uint64, role string, result Result[string]) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::child_registered")
}

func (s *HostState) LaunchReviewerChild(key ReviewKey, role string, fresh bool) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::launch_reviewer_child")
}

// ReviewerStandingUnread reads a reviewer's standing again after the delay the
// review uses for its other retries, until a read answers. The role is not
// settled in between: a failed read says nothing about whether it saved a
// handback.
func (s *HostState) ReviewerStandingUnread(sessionID string, epoch uint64, role string, origin StandingRead, errorText string) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::reviewer_standing_unread")
}

// ReviewerEndNotSaved: an ended reviewer's report did not save. Report it
// again after the review's retry delay; the host holds no other record that it
// ended.
func (s *HostState) ReviewerEndNotSaved(child string, reason string, errorText string) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::reviewer_end_not_saved")
}

func (s *HostState) CloseReviewerChild(key ReviewKey) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::close_reviewer_child")
}

func (s *HostState) CloseReviewerRole(key ReviewKey, role string) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::close_reviewer_role")
}

// CloseNextSweptChild starts the close of the next child the restart sweep
// queued, if any.
func (s *HostState) CloseNextSweptChild() {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::close_next_swept_child")
}

func (s *HostState) CloseChild(child string) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::close_child")
}

func (s *HostState) spawnChildClose(child string, delay time.Duration, attempts CloseAttempts) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::spawn_child_close")
}

// ChildClosed handles the end of a close task: result is the close's own
// result and stopped is why the task ended without one.
func (s *HostState) ChildClosed(id uint64, result error, stopped error) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::child_closed")
}

func (s *HostState) RoleFailed(sessionID string, epoch uint64, role string, child *string, reason string) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::role_failed")
}

// ChildEnded handles a reviewer child's session ending. A handback it recorded
// is its outcome; without one its role fails, through ReviewerFinished like
// every other reviewer outcome, so the group resolves like any other reviewer
// failure.
func (s *HostState) ChildEnded(child string, reason string) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::child_ended")
}

func (s *HostState) ReviewerFinished(sessionID string, childSessionID string, report ReviewerReport, reply *sessionruntime.OneshotSender[error]) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::reviewer_finished")
}

func (s *HostState) ReviewerOutcomeSaved(sessionID string, epoch uint64, requests []core.ReviewRequest, result error) {
	panic("unported: mj-review-host/src/review_host/reviewer_child.rs HostState::reviewer_outcome_saved")
}
