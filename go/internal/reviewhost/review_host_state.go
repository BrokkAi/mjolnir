// Port of mj-review-host/src/review_host/state.rs.

// The one owner of each session's review state.
//
// A session's stored row holds its declined findings, its outstanding
// findings verdicts and the reviews it has open. The host's task is the only
// writer: it keeps the first two here, takes the third from its slots, and
// composes the whole row at the moment it queues a save. The persistence lane
// is first in, first out, so the stored row always equals a state this task
// held, in order. Nothing else loads a row, changes it and saves it back, so
// one review's save cannot undo another's change.
//
// The same task decides which repository roots may change: a review owns the
// roots its capture returned from the moment it opens until it closes, and an
// operation that is about to change refs reserves its roots first. Two
// reviews of a session never share a root, and an override or baseline move
// never runs against a root a review owns.

package reviewhost

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Overlap is what owns a root another request asked for. Sealed:
// OverlapReview and OverlapOperation.
type Overlap interface{ isOverlap() }

// OverlapReview is an open review, by the roots it covers.
type OverlapReview struct {
	Root        string
	ReviewRoots []string
}

// OverlapOperation is an operation that is changing refs. Root is nil when
// the operation holds every root of the session.
type OverlapOperation struct {
	Label string
	Root  *string
}

func (OverlapReview) isOverlap()    {}
func (OverlapOperation) isOverlap() {}

// ConcurrentReviews is whether a session's worker takes part in concurrent
// reviews: it can resolve a path to a root without a capture, and its tool
// selects a verdict by path. A session below it keeps one open review at a
// time.
func ConcurrentReviews(protocol uint32) bool {
	return protocol >= core.RelayConcurrentReviewProtocol
}

// list is the roots, comma separated, as the refusals name them.
func list(roots []string) string {
	panic("unported: mj-review-host/src/review_host/state.rs list")
}

// ---- lookups -------------------------------------------------------------

// KeysOf is the session's open reviews, oldest key first.
func (s *HostState) KeysOf(sessionID string) []ReviewKey {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::keys_of")
}

func (s *HostState) HasSlot(sessionID string) bool {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::has_slot")
}

// KeyForEpoch is the review a result belongs to: the session's review with
// this epoch. A result whose review was cancelled, resolved or replaced finds
// none.
func (s *HostState) KeyForEpoch(sessionID string, epoch uint64) (ReviewKey, bool) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::key_for_epoch")
}

// KeyForChild is the session's review that has a reviewer child registered.
func (s *HostState) KeyForChild(sessionID, child string) (ReviewKey, bool) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::key_for_child")
}

// HasOpenWork is whether the session has a review open, being opened, being
// prepared or being changed by an operation.
func (s *HostState) HasOpenWork(sessionID string) bool {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::has_open_work")
}

// ---- the stored row ------------------------------------------------------

// Adopt takes a session's stored state as the host's own, unless the host
// already holds it. What the host holds is newer than any read: every save of
// the row came from here.
func (s *HostState) Adopt(sessionID string, loaded *core.TurnReviewState) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::adopt")
}

// Compose is the row to save: the session part and every review the row
// should list, in the order they opened. A review whose removal was queued is
// left out, and one being opened is in, so a save never undoes another.
func (s *HostState) Compose(sessionID string) (core.TurnReviewState, error) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::compose")
}

// CheckinRefusal is why a review of roots may not start while a check-in is
// due; nil when none is. The error is a StartRefusal.
func (s *HostState) CheckinRefusal(sessionID string, roots []string) error {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::checkin_refusal")
}

// Persist queues a save of the composed row. completion (nil for none) says
// what the host does when it finishes.
func (s *HostState) Persist(sessionID string, completion PersistenceCompletion) error {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::persist")
}

// PersistAcknowledged queues a save of the composed row whose acknowledgement
// the receiver reports, for an operation that must not go on before the row
// is durable.
func (s *HostState) PersistAcknowledged(operation string, sessionID string) (*sessionruntime.OneshotReceiver[error], error) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::persist_acknowledged")
}

// DropSlot ends a review: removes its slot and counts the close, which can
// have moved a base. nil when the review had no slot.
func (s *HostState) DropSlot(key ReviewKey) *ReviewSlot {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::drop_slot")
}

// MovedBase counts a change that can have moved one of the session's review
// bases.
func (s *HostState) MovedBase(sessionID string) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::moved_base")
}

func (s *HostState) BaseGeneration(sessionID string) uint64 {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::base_generation")
}

// ReleaseIdleState forgets the state of sessions that have nothing open.
// Anything read again later equals what was saved, because the lane is in
// order.
func (s *HostState) ReleaseIdleState(live map[string]struct{}) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::release_idle_state")
}

// ---- loading ---------------------------------------------------------------

// WhenLoaded hands the event back when the session's state is held, and
// otherwise keeps it until the state is read (and returns nil).
func (s *HostState) WhenLoaded(sessionID string, event HostEvent) HostEvent {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::when_loaded")
}

func (s *HostState) loadSession(sessionID string) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::load_session")
}

func (s *HostState) SessionLoaded(ctx context.Context, sessionID string, result Result[core.TurnReviewState]) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::session_loaded")
}

// ---- who may change which root ---------------------------------------------

// FirstOverlap is which open review, pending review or reservation owns the
// first of roots, in the order they were asked for, that is owned; nil when
// none does.
func (s *HostState) FirstOverlap(sessionID string, roots []string) Overlap {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::first_overlap")
}

// ownsAnyRoot is whether anything at all of the session's owns a root: a
// review, one being opened, or a reservation.
func (s *HostState) ownsAnyRoot(sessionID string) bool {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::owns_any_root")
}

// OpenRefusal is the decision to open a prepared review, made once and in the
// actor, where nothing else can run between it and the open: the refusal (a
// StartRefusal), or nil when the review may open.
func (s *HostState) OpenRefusal(sessionID string, protocol uint32, roots []string) error {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::open_refusal")
}

// Reserve reserves roots for an operation about to change refs, or refuses
// (with a StartRefusal) because a review, a review being opened or another
// operation owns one.
func (s *HostState) Reserve(operation uint64, sessionID string, label string, protocol uint32, roots []string, findings *string) error {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::reserve")
}

// Release releases what an operation reserved and returns the reservation;
// nil when it reserved nothing.
func (s *HostState) Release(operation uint64, sessionID string) *Reservation {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::release")
}

// SelectFindings is the outstanding findings verdict an override answers,
// selected by the roots of its `path` or, with no path (roots nil), by being
// the only one. The error is a StartRefusal.
func (s *HostState) SelectFindings(sessionID string, protocol uint32, roots *[]string) (core.PushFindingsRecord, error) {
	panic("unported: mj-review-host/src/review_host/state.rs HostState::select_findings")
}

func outstandingRoots(records []core.PushFindingsRecord) []string {
	panic("unported: mj-review-host/src/review_host/state.rs outstanding_roots")
}

// refuse answers an event that cannot run, when it has a caller waiting.
func refuse(event HostEvent, reason string) {
	panic("unported: mj-review-host/src/review_host/state.rs refuse")
}
