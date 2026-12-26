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
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Overlap is what owns a root another request asked for. Sealed:
// OverlapReview and OverlapOperation.
//
//sumtype:decl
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
	return strings.Join(roots, ", ")
}

// sortedKeys is the keys of a map keyed by review, in Rust's BTreeMap order.
func sortedKeys[V any](reviews map[ReviewKey]V) []ReviewKey {
	keys := make([]ReviewKey, 0, len(reviews))
	for key := range reviews {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, ReviewKey.Compare)
	return keys
}

// sortedRoots is the roots a tree map covers, in Rust's BTreeMap<PathBuf, _>
// order.
func sortedRoots[V any](trees map[string]V) []string {
	roots := make([]string, 0, len(trees))
	for root := range trees {
		roots = append(roots, root)
	}
	slices.SortFunc(roots, core.ComparePaths)
	return roots
}

// ---- lookups -------------------------------------------------------------

// KeysOf is the session's open reviews, oldest key first.
func (s *HostState) KeysOf(sessionID string) []ReviewKey {
	var keys []ReviewKey
	for _, key := range sortedKeys(s.Reviews) {
		if key.SessionID == sessionID {
			keys = append(keys, key)
		}
	}
	return keys
}

func (s *HostState) HasSlot(sessionID string) bool {
	for key := range s.Reviews {
		if key.SessionID == sessionID {
			return true
		}
	}
	return false
}

// KeyForEpoch is the review a result belongs to: the session's review with
// this epoch. A result whose review was cancelled, resolved or replaced finds
// none.
func (s *HostState) KeyForEpoch(sessionID string, epoch uint64) (ReviewKey, bool) {
	for _, key := range sortedKeys(s.Reviews) {
		if key.SessionID == sessionID && s.Reviews[key].Epoch == epoch {
			return key, true
		}
	}
	return ReviewKey{}, false
}

// registeredChild is whether the open review has a reviewer child registered
// as child.
func registeredChild(open *core.OpenReview, child string) bool {
	if open.ActiveGroup == nil {
		return false
	}
	return slices.ContainsFunc(open.ActiveGroup.Registrations, func(item core.ReviewerRegistration) bool {
		return item.ChildSessionID != nil && *item.ChildSessionID == child
	})
}

// KeyForChild is the session's review that has a reviewer child registered.
func (s *HostState) KeyForChild(sessionID, child string) (ReviewKey, bool) {
	for _, key := range sortedKeys(s.Reviews) {
		if key.SessionID == sessionID && registeredChild(&s.Reviews[key].Open, child) {
			return key, true
		}
	}
	return ReviewKey{}, false
}

// HasOpenWork is whether the session has a review open, being opened, being
// prepared or being changed by an operation.
func (s *HostState) HasOpenWork(sessionID string) bool {
	if s.HasSlot(sessionID) {
		return true
	}
	for key := range s.PendingOpen {
		if key.SessionID == sessionID {
			return true
		}
	}
	for _, preparation := range s.Preparations {
		if preparation.SessionID == sessionID {
			return true
		}
	}
	for _, operation := range s.Operations {
		if operation.SessionID == sessionID {
			return true
		}
	}
	return false
}

// ---- the stored row ------------------------------------------------------

// cloneReviewChain is Rust's `ReviewChainState::clone`: the string pointers
// are copied too, so nothing returned can alias the chain it came from.
func cloneReviewChain(chain core.ReviewChainState) core.ReviewChainState {
	if chain.CheckinDecisionID != nil {
		id := *chain.CheckinDecisionID
		chain.CheckinDecisionID = &id
	}
	if chain.CheckinTarget != nil {
		target := *chain.CheckinTarget
		chain.CheckinTarget = &target
	}
	if chain.LastCountedReviewID != nil {
		id := *chain.LastCountedReviewID
		chain.LastCountedReviewID = &id
	}
	if chain.LastHeadCommit != nil {
		head := *chain.LastHeadCommit
		chain.LastHeadCommit = &head
	}
	return chain
}

// cloneReviewChains is Rust's `BTreeMap<PathBuf, ReviewChainState>::clone`.
func cloneReviewChains(chains map[string]core.ReviewChainState) map[string]core.ReviewChainState {
	if chains == nil {
		return nil
	}
	cloned := make(map[string]core.ReviewChainState, len(chains))
	for root, chain := range chains {
		cloned[root] = cloneReviewChain(chain)
	}
	return cloned
}

// chainHeads is the commit each of the session's review chains last reported
// at HEAD. A chain without one, such as a row saved before workers reported
// heads, is left out.
func (s *HostState) chainHeads(sessionID string) map[string]string {
	owner, held := s.ReviewState[sessionID]
	if !held {
		return nil
	}
	var heads map[string]string
	for root, chain := range owner.Part.ReviewChains {
		if chain.LastHeadCommit == nil || *chain.LastHeadCommit == "" {
			continue
		}
		if heads == nil {
			heads = map[string]string{}
		}
		heads[root] = *chain.LastHeadCommit
	}
	return heads
}

// landedReviewRoots is the captured roots whose tracked head commit the
// worker found on the remote default branch, and which no other review,
// pending open or reservation owns. Those roots have their review chains and
// declined findings cleared once this review's open marker is durable.
func (s *HostState) landedReviewRoots(sessionID string, ready Prepared) []string {
	owner, held := s.ReviewState[sessionID]
	if !held {
		return nil
	}
	var landed []string
	for _, delta := range ready.Captured {
		root := delta.Root
		head := ready.Landed[root]
		if head == "" {
			continue
		}
		chain, tracked := owner.Part.ReviewChains[root]
		if !tracked || chain.LastHeadCommit == nil || *chain.LastHeadCommit != head {
			continue
		}
		if s.OpenRefusal(sessionID, ready.Protocol, []string{root}) != nil {
			continue
		}
		landed = append(landed, root)
	}
	slices.SortFunc(landed, core.ComparePaths)
	return slices.Compact(landed)
}

// cloneDeclined is Rust's `Vec<DeclinedFinding>::clone`: nothing it returns
// shares a slice with the original, which is edited in place later.
func cloneDeclined(entries []core.DeclinedFinding) []core.DeclinedFinding {
	if entries == nil {
		return nil
	}
	cloned := make([]core.DeclinedFinding, len(entries))
	for index, entry := range entries {
		entry.Repositories = slices.Clone(entry.Repositories)
		cloned[index] = entry
	}
	return cloned
}

// clonePushFindingsRecord is Rust's `PushFindingsRecord::clone`.
func clonePushFindingsRecord(record core.PushFindingsRecord) core.PushFindingsRecord {
	record.BaseCommits = maps.Clone(record.BaseCommits)
	record.Trees = maps.Clone(record.Trees)
	record.Stacked = maps.Clone(record.Stacked)
	return record
}

// clonePushFindings is Rust's `Vec<PushFindingsRecord>::clone`.
func clonePushFindings(records []core.PushFindingsRecord) []core.PushFindingsRecord {
	if records == nil {
		return nil
	}
	cloned := make([]core.PushFindingsRecord, len(records))
	for index, record := range records {
		cloned[index] = clonePushFindingsRecord(record)
	}
	return cloned
}

// cloneOpenReview is Rust's `OpenReview::clone`. The group's driver snapshot
// is built fresh at each sync and never edited afterwards, so only what the
// host edits in place (the registrations and the reviewer list) is copied.
func cloneOpenReview(open core.OpenReview) core.OpenReview {
	if open.ActiveGroup != nil {
		group := *open.ActiveGroup
		group.Reviewers = slices.Clone(group.Reviewers)
		group.Registrations = slices.Clone(group.Registrations)
		open.ActiveGroup = &group
	}
	return open
}

// Adopt takes a session's stored state as the host's own, unless the host
// already holds it. What the host holds is newer than any read: every save of
// the row came from here.
func (s *HostState) Adopt(sessionID string, loaded *core.TurnReviewState) {
	if _, held := s.ReviewState[sessionID]; held {
		return
	}
	s.ReviewState[sessionID] = &SessionReviews{
		Part: core.TurnReviewState{
			ReviewChains:     cloneReviewChains(loaded.ReviewChains),
			DeclinedFindings: cloneDeclined(loaded.DeclinedFindings),
			PushFindings:     clonePushFindings(loaded.PushFindings),
			OpenReviews:      nil,
		},
	}
}

// Compose is the row to save: the session part and every review the row
// should list, in the order they opened. A review whose removal was queued is
// left out, and one being opened is in, so a save never undoes another.
func (s *HostState) Compose(sessionID string) (core.TurnReviewState, error) {
	owner, loaded := s.ReviewState[sessionID]
	if !loaded {
		return core.TurnReviewState{}, fmt.Errorf("the review state of session %s is not loaded", sessionID)
	}
	type listed struct {
		epoch uint64
		open  core.OpenReview
	}
	var open []listed
	for _, key := range sortedKeys(s.Reviews) {
		slot := s.Reviews[key]
		if key.SessionID == sessionID && !slot.LeavingRow && slot.Open.IsStored() {
			open = append(open, listed{slot.Epoch, cloneOpenReview(slot.Open)})
		}
	}
	var pendingLanded []string
	for _, key := range sortedKeys(s.PendingOpen) {
		if key.SessionID == sessionID {
			pending := s.PendingOpen[key]
			open = append(open, listed{pending.Epoch, cloneOpenReview(pending.Open)})
			pendingLanded = append(pendingLanded, pending.Landed...)
		}
	}
	slices.SortStableFunc(open, func(a, b listed) int {
		switch {
		case a.epoch < b.epoch:
			return -1
		case a.epoch > b.epoch:
			return 1
		}
		return 0
	})
	state := core.TurnReviewState{
		ReviewChains:     cloneReviewChains(owner.Part.ReviewChains),
		DeclinedFindings: cloneDeclined(owner.Part.DeclinedFindings),
		PushFindings:     clonePushFindings(owner.Part.PushFindings),
	}
	state.AdvanceReviewBases(pendingLanded)
	for _, review := range open {
		state.OpenReviews = append(state.OpenReviews, review.open)
	}
	return state, nil
}

// CheckinRefusal is why a review of roots may not start while a check-in is
// due; nil when none is. The error is a core.Refusal.
func (s *HostState) CheckinRefusal(sessionID string, roots []string) error {
	if err := s.healCheckins(sessionID); err != nil {
		return StartRefusal("could not reconcile review check-ins: " + err.Error())
	}
	owner, loaded := s.ReviewState[sessionID]
	if !loaded {
		return nil
	}
	blocked := owner.Part.ArmedRoots(roots)
	if len(blocked) == 0 {
		return nil
	}
	var cards, parent, needsCard, direct, legacy []string
	for _, armed := range blocked {
		chain := owner.Part.ReviewChains[armed.Root]
		name := fmt.Sprintf("%s (round %d)", armed.Root, armed.Round)
		switch {
		case chain.CheckinDecisionID != nil:
			cards = append(cards, fmt.Sprintf("%s (round %d, card %s)", armed.Root, armed.Round, *chain.CheckinDecisionID))
		case chain.CheckinTarget == nil:
			legacy = append(legacy, name)
		case *chain.CheckinTarget == core.ReviewCheckinTargetParent:
			parent = append(parent, name)
		case *chain.CheckinTarget == core.ReviewCheckinTargetCard:
			needsCard = append(needsCard, name)
		default:
			direct = append(direct, name)
		}
	}
	var clauses []string
	if len(cards) > 0 {
		clauses = append(clauses, fmt.Sprintf("Review paused for %s; freeze edits to paused roots and wait for the user to answer the open card; use `append_decision_context` only for concise late evidence or Q&A, or `withdraw_decision` and `propose_decision` with `review_checkin: true` if the problem, root cause, options, or recommendation changed. Continue independent work while waiting.", strings.Join(cards, ", ")))
	}
	if len(parent) > 0 {
		clauses = append(clauses, fmt.Sprintf("Review paused for %s; wait for or close running workers, summarize the current open problem, its root cause, concrete options and your recommendation, and call `handback` to check in with your parent for approval.", strings.Join(parent, ", ")))
	}
	if len(needsCard) > 0 {
		clauses = append(clauses, fmt.Sprintf("Review paused for %s; freeze edits to paused roots and call `propose_decision` with `review_checkin: true`, `review_root` when multiple roots are paused, a summary of the current open problem and its root cause, concrete situation-specific options and your recommendation. Continue independent work while waiting for the user to answer the card.", strings.Join(needsCard, ", ")))
	}
	if len(direct) > 0 {
		clauses = append(clauses, fmt.Sprintf("Review paused for %s; report the current open problem, its root cause, concrete options and your recommendation to the user, ask for approval on how to proceed, and end your turn (an answer to a question tool does not resume reviews).", strings.Join(direct, ", ")))
	}
	if len(legacy) > 0 {
		clauses = append(clauses, fmt.Sprintf("Review paused for %s; report to the user and end your turn (an answer to a question tool does not resume reviews), or hand back to your parent if you are a sub-agent with `handback`.", strings.Join(legacy, ", ")))
	}
	return StartRefusal(strings.Join(clauses, " "))
}

// Persist queues a save of the composed row. completion (nil for none) says
// what the host does when it finishes.
func (s *HostState) Persist(sessionID string, completion PersistenceCompletion) error {
	state, err := s.Compose(sessionID)
	if err != nil {
		return err
	}
	if s.Persistence == nil {
		return errPersistenceStopped
	}
	if err := s.Persistence.Send(PersistenceRequestSave{
		SessionID:  sessionID,
		State:      &state,
		Completion: completion,
	}); err != nil {
		return errPersistenceStopped
	}
	return nil
}

// PersistAcknowledged queues a save of the composed row whose acknowledgement
// the receiver reports, for an operation that must not go on before the row
// is durable.
func (s *HostState) PersistAcknowledged(operation string, sessionID string, update *core.ReviewRunOverrideUpdate) (*async.OneshotReceiver[error], error) {
	state, err := s.Compose(sessionID)
	if err != nil {
		return nil, err
	}
	reply, saved := async.NewOneshot[error]()
	if s.Persistence == nil {
		return nil, errPersistenceStopped
	}
	if err := s.Persistence.Send(PersistenceRequestSaveAcknowledged{Override: update,
		Operation: operation,
		SessionID: sessionID,
		State:     &state,
		Reply:     reply,
	}); err != nil {
		return nil, errPersistenceStopped
	}
	return saved, nil
}

// DropSlot ends a review: removes its slot and counts the close, which can
// have moved a base. nil when the review had no slot. Rust drops the slot as
// its caller lets go of it, which releases its background hold and its
// waiting replies; the returned slot has been released already.
func (s *HostState) DropSlot(key ReviewKey) *ReviewSlot {
	slot, found := s.Reviews[key]
	if !found {
		return nil
	}
	delete(s.Reviews, key)
	s.MovedBase(key.SessionID)
	slot.release()
	return slot
}

// MovedBase counts a change that can have moved one of the session's review
// bases.
func (s *HostState) MovedBase(sessionID string) {
	if owner, held := s.ReviewState[sessionID]; held && owner.BaseGeneration < math.MaxUint64 {
		owner.BaseGeneration++
	}
}

func (s *HostState) BaseGeneration(sessionID string) uint64 {
	if owner, held := s.ReviewState[sessionID]; held {
		return owner.BaseGeneration
	}
	return 0
}

// ReleaseIdleState forgets the state of sessions that have nothing open.
// Anything read again later equals what was saved, because the lane is in
// order.
func (s *HostState) ReleaseIdleState(live map[string]struct{}) {
	for sessionID := range s.ReviewState {
		if _, isLive := live[sessionID]; !isLive {
			s.releaseIdleSession(sessionID)
		}
	}
}

func (s *HostState) releaseIdleSession(sessionID string) {
	_, loading := s.Loading[sessionID]
	if !s.HasOpenWork(sessionID) && !loading {
		delete(s.ReviewState, sessionID)
	}
}

// ---- loading ---------------------------------------------------------------

// WhenLoaded hands the event back when the session's state is held, and
// otherwise keeps it until the state is read (and returns nil).
func (s *HostState) WhenLoaded(sessionID string, event HostEvent) HostEvent {
	if _, held := s.ReviewState[sessionID]; held {
		return event
	}
	waiting := s.Loading[sessionID]
	first := len(waiting) == 0
	s.Loading[sessionID] = append(waiting, event)
	if first {
		s.loadSession(sessionID)
	}
	return nil
}

func (s *HostState) loadSession(sessionID string) {
	reply, loaded := async.NewOneshot[async.Result[core.TurnReviewState]]()
	var queued error
	if s.Persistence == nil {
		queued = errPersistenceStopped
	} else if err := s.Persistence.Send(PersistenceRequestLoad{SessionID: sessionID, Reply: reply}); err != nil {
		queued = errPersistenceStopped
	}
	events := s.Events
	ctx := s.taskContext()
	spawnTask("review state load", func() {
		var result async.Result[core.TurnReviewState]
		if queued == nil {
			value, err := loaded.Recv(ctx)
			if err != nil {
				result = async.Result[core.TurnReviewState]{Err: errPersistenceStopped}
			} else {
				result = value
			}
		} else {
			result = async.Result[core.TurnReviewState]{Err: queued}
		}
		_ = events.Send(HostEventSessionLoaded{SessionID: sessionID, Result: result})
	})
}

func (s *HostState) SessionLoaded(ctx context.Context, sessionID string, result async.Result[core.TurnReviewState]) {
	waiting := s.Loading[sessionID]
	delete(s.Loading, sessionID)
	if result.Err == nil {
		s.Adopt(sessionID, &result.Value)
		if err := s.healCheckins(sessionID); err != nil {
			for _, event := range waiting {
				refuse(event, "could not reconcile review check-ins: "+err.Error())
			}
			return
		}
		for _, event := range waiting {
			s.Handle(ctx, event)
		}
		return
	}
	for _, event := range waiting {
		refuse(event, "could not read the review state: "+result.Err.Error())
	}
}

// ---- who may change which root ---------------------------------------------

// FirstOverlap is which open review, pending review or reservation owns the
// first of roots, in the order they were asked for, that is owned; nil when
// none does.
func (s *HostState) FirstOverlap(sessionID string, roots []string) Overlap {
	owner := s.ReviewState[sessionID]
	var reservations []Reservation
	if owner != nil {
		reservations = owner.Reservations
	}
	// The roots of each of the session's reviews, then of each one being
	// opened, as Rust chains them.
	var reviews [][]string
	for _, key := range sortedKeys(s.Reviews) {
		if key.SessionID == sessionID {
			reviews = append(reviews, s.Reviews[key].Roots())
		}
	}
	for _, key := range sortedKeys(s.PendingOpen) {
		if key.SessionID == sessionID {
			deltas := s.PendingOpen[key].Driver.Deltas()
			roots := make([]string, len(deltas))
			for index, delta := range deltas {
				roots[index] = delta.Root
			}
			reviews = append(reviews, roots)
		}
	}
	for _, root := range roots {
		for _, reviewRoots := range reviews {
			if slices.Contains(reviewRoots, root) {
				return OverlapReview{Root: root, ReviewRoots: reviewRoots}
			}
		}
		for _, reservation := range reservations {
			switch held := reservation.Roots.(type) {
			case ReservedRootsEverything:
				return OverlapOperation{Label: reservation.Label}
			case ReservedRootsRoots:
				if slices.Contains(held.Roots, root) {
					root := root
					return OverlapOperation{Label: reservation.Label, Root: &root}
				}
			}
		}
	}
	// A reservation that covers everything owns a session with no roots
	// asked for, too.
	for _, reservation := range reservations {
		if _, everything := reservation.Roots.(ReservedRootsEverything); everything {
			return OverlapOperation{Label: reservation.Label}
		}
	}
	return nil
}

// ownsAnyRoot is whether anything at all of the session's owns a root: a
// review, one being opened, or a reservation.
func (s *HostState) ownsAnyRoot(sessionID string) bool {
	if s.HasSlot(sessionID) {
		return true
	}
	for key := range s.PendingOpen {
		if key.SessionID == sessionID {
			return true
		}
	}
	owner := s.ReviewState[sessionID]
	return owner != nil && len(owner.Reservations) > 0
}

// OpenRefusal is the decision to open a prepared review, made once and in the
// actor, where nothing else can run between it and the open: the refusal (a
// core.Refusal), or nil when the review may open.
func (s *HostState) OpenRefusal(sessionID string, protocol uint32, roots []string) error {
	if !ConcurrentReviews(protocol) {
		if s.ownsAnyRoot(sessionID) {
			return StartRefusal("a review is already open; wait for its verdict or cancel it before starting another")
		}
		return nil
	}
	var refusal string
	switch overlap := s.FirstOverlap(sessionID, roots).(type) {
	case nil:
		return nil
	case OverlapReview:
		var free []string
		for _, candidate := range roots {
			if s.FirstOverlap(sessionID, []string{candidate}) == nil {
				free = append(free, candidate)
			}
		}
		var next string
		if len(free) == 0 {
			next = fmt.Sprintf("Wait for that verdict and then request %s together.", list(roots))
		} else {
			next = fmt.Sprintf("Request a review of %s now, or wait for that verdict and then request %s together.", list(free), list(roots))
		}
		refusal = fmt.Sprintf("%s is already in the open review of %s. %s", overlap.Root, list(overlap.ReviewRoots), next)
	case OverlapOperation:
		what := "this session's repositories"
		if overlap.Root != nil {
			what = *overlap.Root
		}
		refusal = fmt.Sprintf("%s is being changed by the %s that is still running; request the review again when it finishes.", what, overlap.Label)
	}
	return StartRefusal(refusal)
}

// Reserve reserves roots for an operation about to change refs, or refuses
// (with a core.Refusal) because a review, a review being opened or another
// operation owns one.
func (s *HostState) Reserve(operation uint64, sessionID string, label string, protocol uint32, roots []string, findings *string) error {
	var held ReservedRoots
	if ConcurrentReviews(protocol) {
		switch overlap := s.FirstOverlap(sessionID, roots).(type) {
		case OverlapReview:
			return StartRefusal(fmt.Sprintf("a review of %s is still open and covers %s; wait for its verdict or cancel it, then try again", list(overlap.ReviewRoots), overlap.Root))
		case OverlapOperation:
			return StartRefusal(fmt.Sprintf("the %s is still running on this session; try again when it finishes", overlap.Label))
		}
		held = ReservedRootsRoots{Roots: roots}
	} else {
		// The worker cannot say which roots the operation touches, so it
		// runs alone, as it always has.
		preparing := false
		for _, preparation := range s.Preparations {
			if preparation.SessionID == sessionID {
				preparing = true
			}
		}
		if s.ownsAnyRoot(sessionID) || preparing {
			return StartRefusal("a review is open; wait for its verdict or cancel it, then try again")
		}
		held = ReservedRootsEverything{}
	}
	owner, loaded := s.ReviewState[sessionID]
	if !loaded {
		return StartRefusal(fmt.Sprintf("the review state of session %s is not loaded", sessionID))
	}
	owner.Reservations = append(owner.Reservations, Reservation{
		Operation: operation,
		Label:     label,
		Roots:     held,
		Findings:  findings,
	})
	return nil
}

// Release releases what an operation reserved and returns the reservation;
// nil when it reserved nothing.
func (s *HostState) Release(operation uint64, sessionID string) *Reservation {
	owner, loaded := s.ReviewState[sessionID]
	if !loaded {
		return nil
	}
	position := slices.IndexFunc(owner.Reservations, func(reservation Reservation) bool {
		return reservation.Operation == operation
	})
	if position < 0 {
		return nil
	}
	reservation := owner.Reservations[position]
	owner.Reservations = slices.Delete(owner.Reservations, position, position+1)
	return &reservation
}

// SelectFindings is the outstanding findings verdict an override answers,
// selected by the roots of its `path` or, with no path (roots nil), by being
// the only one. The error is a core.Refusal.
func (s *HostState) SelectFindings(sessionID string, protocol uint32, roots *[]string) (core.PushFindingsRecord, error) {
	var records []core.PushFindingsRecord
	if owner, loaded := s.ReviewState[sessionID]; loaded {
		records = owner.Part.PushFindings
	}
	var selected []core.PushFindingsRecord
	for _, record := range records {
		if roots == nil || slices.ContainsFunc(*roots, func(root string) bool { return record.Covers(root) }) {
			selected = append(selected, record)
		}
	}
	switch {
	case len(selected) == 1:
		return clonePushFindingsRecord(selected[0]), nil
	case len(selected) == 0 && len(records) == 0:
		return core.PushFindingsRecord{}, StartRefusal("no findings verdict is pending; call request_review")
	case len(selected) == 0:
		return core.PushFindingsRecord{}, StartRefusal(fmt.Sprintf("no findings verdict is pending for that path; the outstanding verdicts cover %s", list(outstandingRoots(records))))
	}
	how := "restart the session so override_review can name a path"
	if ConcurrentReviews(protocol) {
		how = "pass the path of the one to override"
	}
	return core.PushFindingsRecord{}, StartRefusal(fmt.Sprintf("more than one findings verdict is outstanding, covering %s; %s", list(outstandingRoots(records)), how))
}

func outstandingRoots(records []core.PushFindingsRecord) []string {
	var roots []string
	for _, record := range records {
		roots = append(roots, sortedRoots(record.Trees)...)
	}
	return roots
}

// refuse answers an event that cannot run, when it has a caller waiting.
func refuse(event HostEvent, reason string) {
	switch event := event.(type) {
	case HostEventSessionSuspended:
		event.Reply.Send(fmt.Errorf("%s", reason))
	case HostEventStartPush:
		event.Reply.Send(async.Result[any]{Err: StartRefusal(reason)})
	case HostEventOverridePush:
		event.Reply.Send(async.Result[any]{Err: StartRefusal(reason)})
	case HostEventSetPushBase:
		event.Reply.Send(async.Result[any]{Err: StartRefusal(reason)})
	case HostEventProposeReviewCheckin:
		event.Reply.Send(async.Result[store.ProposeDecisionOutcome]{Err: fmt.Errorf("%s", reason)})
	case HostEventWithdrawReviewCheckin:
		event.Reply.Send(async.Result[store.WithdrawDecisionOutcome]{Err: fmt.Errorf("%s", reason)})
	case HostEventRespondReviewCheckin:
		event.Reply.Send(async.Result[store.RespondDecisionOutcome]{Err: fmt.Errorf("%s", reason)})
	case HostEventRecordRootCheckin:
		event.Reply.Send(fmt.Errorf("%s", reason))
	case HostEventRecordSupervisorCheckin:
		slog.Warn("dropping review check-in", "session_id", event.SessionID, "reason", reason)
	default:
		dropHostEvent(event)
	}
}

// healCheckins keeps the gate armed when a lifecycle transaction withdrew its card.
func (s *HostState) healCheckins(sessionID string) error {
	owner := s.ReviewState[sessionID]
	if owner == nil {
		return nil
	}
	var withdrawn []string
	for root, chain := range owner.Part.ReviewChains {
		if !chain.IsArmed() || chain.CheckinDecisionID == nil {
			continue
		}
		card, found, err := s.Environment.LoadDecisionCard(sessionID, *chain.CheckinDecisionID)
		if err != nil {
			return err
		}
		if found && card.Status == core.DecisionCardStatusOpen {
			continue
		}
		withdrawn = append(withdrawn, root)
	}
	for _, root := range withdrawn {
		chain := owner.Part.ReviewChains[root]
		chain.CheckinDecisionID = nil
		target := core.ReviewCheckinTargetCard
		chain.CheckinTarget = &target
		owner.Part.ReviewChains[root] = chain
	}
	if len(withdrawn) > 0 {
		return s.Persist(sessionID, nil)
	}
	return nil
}
