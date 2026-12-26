// Tests of the quota placements reserved for reviewers while a review is
// prepared. Rust gives a placement back when its reservation drops, which a
// refused or abandoned preparation does; Go has no destructor, so the
// preparation must release the placements of reviewers and brief writers that
// never become children.

package reviewhost

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// trackedReservation is a placement a test can count: how often it was
// committed to a child and how often it was given back.
type trackedReservation struct {
	committed atomic.Int32
	released  atomic.Int32
}

func (r *trackedReservation) Commit(string) { r.committed.Add(1) }
func (r *trackedReservation) Release()      { r.released.Add(1) }

// reservingEnvironment is the fake environment whose reviewers and writers
// carry a tracked reservation, in the order they were resolved. A profile
// named in failingCheck fails the check the host makes before it starts a
// review on it.
type reservingEnvironment struct {
	*fakeEnvironment
	failingCheck string

	mu       sync.Mutex
	reserved []*trackedReservation
}

func newReservingEnvironment(failingCheck string) *reservingEnvironment {
	return &reservingEnvironment{fakeEnvironment: newFakeEnvironment(), failingCheck: failingCheck}
}

func (e *reservingEnvironment) track(settings core.ResolvedReviewSettings) core.ResolvedReviewSettings {
	tracked := &trackedReservation{}
	e.mu.Lock()
	e.reserved = append(e.reserved, tracked)
	e.mu.Unlock()
	settings.Reservation = core.NewReviewReservation(tracked)
	return settings
}

func (e *reservingEnvironment) Resolve(ctx context.Context, handle *sessionruntime.ManagedSessionHandle, config core.ReviewConfig) ([]core.ResolvedReviewSettings, error) {
	resolved, err := e.fakeEnvironment.Resolve(ctx, handle, config)
	for index := range resolved {
		resolved[index] = e.track(resolved[index])
	}
	return resolved, err
}

func (e *reservingEnvironment) ResolveChoice(ctx context.Context, sessionID string, choice core.SubagentChoice) (core.ResolvedReviewSettings, error) {
	resolved, err := e.fakeEnvironment.ResolveChoice(ctx, sessionID, choice)
	if err != nil {
		return resolved, err
	}
	return e.track(resolved), nil
}

func (e *reservingEnvironment) Check(session, profile string) error {
	if profile == e.failingCheck {
		return core.RefusalPreconditionf("Settings")
	}
	return e.fakeEnvironment.Check(session, profile)
}

// reservations is every placement resolved so far.
func (e *reservingEnvironment) reservations() []*trackedReservation {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*trackedReservation(nil), e.reserved...)
}

// requireOnlyReleased fails unless reservation was given back once and never
// committed.
func requireOnlyReleased(t *testing.T, what string, reservation *trackedReservation) {
	t.Helper()
	waitUntil(t, what+" gives its placement back", func() bool { return reservation.released.Load() == 1 })
	if got := reservation.committed.Load(); got != 0 {
		t.Errorf("%s was committed %d times", what, got)
	}
	if got := reservation.released.Load(); got != 1 {
		t.Errorf("%s was released %d times, want once", what, got)
	}
}

// requireCommitted fails unless reservation was committed once to a child
// and never given back.
func requireCommitted(t *testing.T, what string, reservation *trackedReservation) {
	t.Helper()
	waitUntil(t, what+" commits its placement", func() bool { return reservation.committed.Load() == 1 })
	if got := reservation.released.Load(); got != 0 {
		t.Errorf("%s was released %d times, want never", what, got)
	}
}

// requireHeld fails unless reservation was neither committed nor given back.
func requireHeld(t *testing.T, what string, reservation *trackedReservation) {
	t.Helper()
	if committed, released := reservation.committed.Load(), reservation.released.Load(); committed != 0 || released != 0 {
		t.Errorf("%s was committed %d and released %d times, want neither", what, committed, released)
	}
}

// A reviewer resolved to a profile that then fails its check is never
// registered, so the review that cannot start gives its placement back.
func TestAReviewWhoseReviewerProfileFailsItsCheckReleasesThePlacement(t *testing.T) {
	session := testSessionID("check-refused-reservation")
	manager := newFakeManager(t, session)
	environment := newReservingEnvironment("reviewer")
	host := SpawnIn(manager.control, armed(), environment)
	finishATurn(t, manager, host)
	_, _, capture := manager.nextReviewer(gaIsCapture)
	capture.Send(gaOneLineChange("base", "new"))

	waitUntil(t, "the reviewer is resolved", func() bool { return len(environment.reservations()) == 1 })
	requireOnlyReleased(t, "the reviewer that failed its check", environment.reservations()[0])
	gaShutdown(t, host)
}

// A brief writer that fails its check does not stop the review, and it is
// never registered: its placement goes back while the reviewer, which is
// registered, keeps its own.
func TestABriefWriterThatFailsItsCheckReleasesItsPlacementAndTheReviewRuns(t *testing.T) {
	session := testSessionID("writer-check-reservation")
	manager := newFakeManager(t, session)
	environment := newReservingEnvironment("writer")
	host := SpawnIn(manager.control, armedWithWriter(), environment)

	openAReviewToItsFirstPoll(t, manager, host, environment.fakeEnvironment)

	reserved := environment.reservations()
	if len(reserved) != 2 {
		t.Fatalf("%d placements were reserved, want the reviewer's and the writer's", len(reserved))
	}
	notice := nextRecordedNotice(t, manager)
	if notice.Words == nil || notice.Words.In(l10n.For("fr")) != "Relecture lancée sans note de relations : Paramètres" {
		t.Fatalf("lost the translated reason for skipping the brief: %+v", notice)
	}
	requireOnlyReleased(t, "the brief writer that failed its check", reserved[1])
	requireCommitted(t, "the reviewer that was registered", reserved[0])
	gaShutdown(t, host)
}

// A review that is prepared but cannot open, because another review holds
// the session's repositories, never registers its reviewers, so their
// placements go back; the open review keeps its own.
func TestAPreparedReviewThatCannotOpenReleasesItsReviewersPlacements(t *testing.T) {
	session := testSessionID("refused-open-reservation")
	manager := newFakeManager(t, session)
	environment := newReservingEnvironment("")
	host := SpawnIn(manager.control, pushConfig(), environment)
	openAReviewToItsFirstPoll(t, manager, host, environment.fakeEnvironment)

	refusedOverlappingReview(t, manager, host, session, "/workspace/app")

	reserved := environment.reservations()
	if len(reserved) != 2 {
		t.Fatalf("%d placements were reserved, want the open review's and the refused one's", len(reserved))
	}
	requireCommitted(t, "the open review's reviewer", reserved[0])
	requireOnlyReleased(t, "the refused review's reviewer", reserved[1])
	gaShutdown(t, host)
}

// A slot that ends before a reviewer registers gives that reviewer's
// placement back, and so does the brief writer's when it never registered.
// Registration commits the reservation out of the shared cell (the slot's
// copy and the stored group's copy share it), so the registered reviewer's
// placement stays committed and is not released by the slot's end.
func TestASlotThatEndsBeforeARegistrationGivesThePlacementsBack(t *testing.T) {
	registered := &trackedReservation{}
	pending := &trackedReservation{}
	writer := &trackedReservation{}
	registeredSettings := core.ResolvedReviewSettings{Reservation: core.NewReviewReservation(registered)}
	pendingSettings := core.ResolvedReviewSettings{Reservation: core.NewReviewReservation(pending)}
	writerSettings := core.ResolvedReviewSettings{Reservation: core.NewReviewReservation(writer)}
	slot := &ReviewSlot{
		Reviewers: []ReviewerIdentity{registeredSettings, pendingSettings},
		Open: core.OpenReview{ActiveGroup: &core.ActiveReviewGroup{
			Reviewers:   []core.ResolvedReviewSettings{registeredSettings, pendingSettings},
			BriefWriter: &writerSettings,
		}},
	}
	// Registration commits the first reviewer's placement to its child,
	// taking it out of the shared cell every copy holds.
	registeredSettings.Reservation.Commit("child")

	slot.release()
	if got := registered.committed.Load(); got != 1 {
		t.Errorf("the registered reviewer was committed %d times, want once", got)
	}
	if got := registered.released.Load(); got != 0 {
		t.Errorf("the registered reviewer was released %d times, want never", got)
	}
	requireOnlyReleased(t, "the reviewer that never registered", pending)
	requireOnlyReleased(t, "the brief writer that never registered", writer)

	// Releasing the slot again gives nothing back twice.
	slot.release()
	requireOnlyReleased(t, "the reviewer that never registered", pending)
	requireOnlyReleased(t, "the brief writer that never registered", writer)
}

// The host's own drop of a still-open slot (its shutdown) does not give
// back placements registration already committed to children: both
// reviewers registered (the fake commits, as production registration
// does), so the slot's drop finds their cells empty.
func TestAHostDroppedWithAReviewOpenKeepsCommittedPlacements(t *testing.T) {
	session := testSessionID("slot-drop-reservation")
	manager := newFakeManager(t, session)
	environment := newReservingEnvironment("")
	host := SpawnIn(manager.control, armedCount(2), environment)
	openAReviewToItsFirstPoll(t, manager, host, environment.fakeEnvironment)

	reserved := environment.reservations()
	if len(reserved) != 2 {
		t.Fatalf("%d placements were reserved, want two reviewers'", len(reserved))
	}
	requireCommitted(t, "the first reviewer", reserved[0])
	requireCommitted(t, "the second reviewer", reserved[1])

	gaShutdown(t, host)
	requireCommitted(t, "the first reviewer", reserved[0])
	requireCommitted(t, "the second reviewer", reserved[1])
}

// blockingRegisterEnvironment blocks every RegisterChild call on release
// (closed to let them proceed), then either fails with err or delegates to
// the fake environment, which commits the reservation on success as
// production registration does.
type blockingRegisterEnvironment struct {
	*reservingEnvironment
	release chan struct{}
	err     error
	entered atomic.Int32
}

func (e *blockingRegisterEnvironment) RegisterChild(session string, reviewer *ReviewerIdentity, role core.ReviewChildRole, prompt string, requestKey string, workingDirectory *string) (string, error) {
	e.entered.Add(1)
	<-e.release
	if e.err != nil {
		return "", e.err
	}
	return e.fakeEnvironment.RegisterChild(session, reviewer, role, prompt, requestKey, workingDirectory)
}

// registrationSlotState builds a host state holding one slot with two
// reviewers carrying the tracked reservations, registered under role-a and
// role-b, against the given environment, plus its host shutdown cancel func.
func registrationSlotState(first, second *trackedReservation, environment ReviewEnvironment) (*HostState, *ReviewSlot, ReviewKey, context.CancelFunc) {
	firstSettings := core.ResolvedReviewSettings{Reservation: core.NewReviewReservation(first)}
	secondSettings := core.ResolvedReviewSettings{Reservation: core.NewReviewReservation(second)}
	slot := &ReviewSlot{
		Reviewers: []ReviewerIdentity{firstSettings, secondSettings},
		Open: core.OpenReview{ActiveGroup: &core.ActiveReviewGroup{
			Reviewers: []core.ResolvedReviewSettings{firstSettings, secondSettings},
			Registrations: []core.ReviewerRegistration{
				{Role: "role-a", RequestKey: "key-a"},
				{Role: "role-b", RequestKey: "key-b"},
			},
		}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	key := ReviewKey{SessionID: "session", ReviewID: "review"}
	state := &HostState{
		ctx:         ctx,
		Reviews:     map[ReviewKey]*ReviewSlot{key: slot},
		Environment: environment,
		Events:      async.NewUnbounded[HostEvent](),
	}
	return state, slot, key, cancel
}

// Registration owns its reviewer's reservation from the moment
// RegisterReviewerChild starts it: cancelling the host task context and
// dropping the slot while RegisterChild is still blocked releases the
// reviewer that never started, leaves the in-flight registration's
// reservation held even after blockingResult returns, and the registration
// commits it cleanly once RegisterChild returns.
func TestARegistrationInFlightAtShutdownStillCommitsAfterTheSlotIsDropped(t *testing.T) {
	environment := &blockingRegisterEnvironment{
		reservingEnvironment: newReservingEnvironment(""),
		release:              make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(environment.release) }) }
	t.Cleanup(release)
	first, second := &trackedReservation{}, &trackedReservation{}
	state, slot, key, cancel := registrationSlotState(first, second, environment)
	defer cancel()
	state.RegisterReviewerChild(key, "role-a", "prompt")
	waitUntil(t, "the registration to block in RegisterChild", func() bool { return environment.entered.Load() == 1 })

	cancel()
	waitUntil(t, "the cancelled registration task to exit", func() bool {
		_, ok, _ := state.Events.TryRecv()
		return ok
	})
	slot.release()
	requireOnlyReleased(t, "the reviewer that never started registering", second)
	requireHeld(t, "the reviewer whose registration is in flight", first)

	release()
	waitUntil(t, "the in-flight registration to commit its reservation", func() bool { return first.committed.Load() == 1 })
	requireCommitted(t, "the reviewer whose registration was in flight", first)
}

// The same ownership transfer the other way: a registration that fails
// after the host context was cancelled and the slot dropped releases its own
// reservation (the blocking call's deferred Release), exactly once.
func TestARegistrationFailingAfterShutdownReleasesItsOwnReservation(t *testing.T) {
	environment := &blockingRegisterEnvironment{
		reservingEnvironment: newReservingEnvironment(""),
		release:              make(chan struct{}),
		err:                  errors.New("registration refused"),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(environment.release) }) }
	t.Cleanup(release)
	first, second := &trackedReservation{}, &trackedReservation{}
	state, slot, key, cancel := registrationSlotState(first, second, environment)
	defer cancel()
	state.RegisterReviewerChild(key, "role-a", "prompt")
	waitUntil(t, "the registration to block in RegisterChild", func() bool { return environment.entered.Load() == 1 })

	cancel()
	waitUntil(t, "the cancelled registration task to exit", func() bool {
		_, ok, _ := state.Events.TryRecv()
		return ok
	})
	slot.release()
	requireOnlyReleased(t, "the reviewer that never started registering", second)
	requireHeld(t, "the reviewer whose registration is in flight", first)

	release()
	waitUntil(t, "the failed registration to release its reservation", func() bool { return first.released.Load() == 1 })
	requireOnlyReleased(t, "the reviewer whose registration failed", first)
}

// Closing a review before its brief writer starts clears slot.Open.ActiveGroup
// before DropSlot runs: the brief writer's reservation lives only on the active
// group and must still be released on the close path.
func TestClosingBeforeBriefWriterStartsReleasesBriefWriterReservation(t *testing.T) {
	brief := &trackedReservation{}
	briefSettings := core.ResolvedReviewSettings{Reservation: core.NewReviewReservation(brief)}
	driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{}, "review", 1)
	slot := &ReviewSlot{
		Driver: driver,
		Open: core.OpenReview{ActiveGroup: &core.ActiveReviewGroup{
			BriefWriter: &briefSettings,
		}},
	}
	key := ReviewKey{SessionID: "session", ReviewID: "review"}
	state := &HostState{
		Reviews: map[ReviewKey]*ReviewSlot{key: slot},
		Closing: map[ReviewKey]struct{}{},
	}

	state.RunOne(key, core.ReviewRequestClose{})
	requireOnlyReleased(t, "the brief writer whose review closed before it started", brief)
}
