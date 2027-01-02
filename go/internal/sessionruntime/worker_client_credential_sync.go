// Port of mj-session-runtime/src/worker_client/credential_sync.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// DeliveryRegistry is the daemon's one owner of what is delivered to each
// session: the registry of rejected logins a sync pass reads and writes
// (Rust's `Arc<std::sync::Mutex<RejectedLogins>>`), and each session's
// delivery turn. Mu guards Logins.
type DeliveryRegistry struct {
	Mu     sync.Mutex
	Logins core.RejectedLogins
	// deliveries orders every delivery to one session: a sync pass of any
	// profile and a branch push's GitHub token refresh each hold the
	// session's turn from reading what to deliver to the end of delivering
	// it, so no delivery can land after a later one that read a newer source.
	deliveries SessionSteps
}

// DeliverGithubToken gives a session the GitHub token it should hold now,
// resolved inside the session's delivery turn and handed to deliver, which
// installs it, or removes the session's copy when it is nil. readSource gives
// the GitHub settings that say where the token comes from; it is read inside
// the turn too, from the owner that also decides whether a sync pass's target
// is still current, so a push that waited does not use settings replaced
// meanwhile. A failed read or lookup delivers nothing, as in a sync pass.
//
// A sync pass resolves and delivers inside the same turn, so whichever of the
// two runs second resolves afresh and delivers last: a pass that read the
// previous token cannot overwrite this one. A delivery through the session's
// actor is queued there before the turn ends, and the actor runs its jobs in
// order, so that order holds even when a waiter gives up. A root write
// claimed by the actor keeps the turn until the actor reaps the task.
func (r *DeliveryRegistry) DeliverGithubToken(ctx context.Context, sessionID string, readSource func() (core.GithubConfig, error), deliver func(ctx context.Context, token *string) error) error {
	turn, err := r.deliveries.Enter(ctx, sessionID)
	if err != nil {
		return err
	}
	defer turn.Release()
	github, err := readSource()
	if err != nil {
		return err
	}
	token, err := GithubTokenForSession(ctx, sessionID, github)
	if err != nil {
		return err
	}
	return deliver(ctx, token)
}

// SessionRelays is how a reconciliation reaches each session's worker: a
// sealed interface over SessionRelaysActors and SessionRelaysDirect.
//
//sumtype:decl
type SessionRelays interface{ isSessionRelays() }

// SessionRelaysActors is the session actor's own connection. A sync never
// opens a connection of its own to a live worker.
type SessionRelaysActors struct {
	Control SessionManagerControl
}

// SessionRelaysDirect is a connection of its own per session, for tests
// against fixture workers.
type SessionRelaysDirect struct{}

func (SessionRelaysActors) isSessionRelays() {}
func (SessionRelaysDirect) isSessionRelays() {}

// SlopcopLoginSource reads the host's slopcop login. The daemon reads its own
// environment and slopcop's configuration; tests pass their own reader, so a
// test never reads the developer's login.
type SlopcopLoginSource func() (*core.SlopcopLogin, error)

// HostSlopcopLogin is what one reconciliation knows about the host's slopcop
// login: a sealed interface over HostSlopcopLoginUnknown,
// HostSlopcopLoginSignedOut and HostSlopcopLoginSignedIn.
//
//sumtype:decl
type HostSlopcopLogin interface{ isHostSlopcopLogin() }

// HostSlopcopLoginUnknown: it could not be read. Session copies stay as they
// are, because an unreadable login is not a signed-out one.
type HostSlopcopLoginUnknown struct{}

// HostSlopcopLoginSignedOut: the host has no login.
type HostSlopcopLoginSignedOut struct{}

// HostSlopcopLoginSignedIn: the host's login.
type HostSlopcopLoginSignedIn struct {
	Login core.SlopcopLogin
}

func (HostSlopcopLoginUnknown) isHostSlopcopLogin()   {}
func (HostSlopcopLoginSignedOut) isHostSlopcopLogin() {}
func (HostSlopcopLoginSignedIn) isHostSlopcopLogin()  {}

// CredentialSyncSkip is one session a sync leaves out, with the reason.
type CredentialSyncSkip struct {
	SessionID string
	Reason    string
}

// CredentialSyncRuntime is what credential sync asks the daemon. The daemon
// owns its session records and configuration, so sync reads these facts from
// it when it acts and keeps no copy. Tests run sync without a daemon (a nil
// CredentialSyncRuntime is Rust's `None`).
type CredentialSyncRuntime interface {
	PendingRetiredLogins(sessionID string) ([]core.PendingRetiredLogin, error)
	ClearPendingRetiredLogin(sessionID string, operationID string) error
	RetiredLoginMoveActive(sessionID string, operationID string) (bool, error)
	CredentialProfile(profileID string) (*core.HarnessProfile, bool)
	// CredentialTargets is the published list of sessions to keep supplied.
	// It is the very watch the coordinator's handle publishes to, so it is
	// the core watch the handle holds.
	CredentialTargets() *async.WatchCell[[]core.CredentialSyncTarget]
	CredentialSessionIDs() core.SnapshotMap[string, core.SessionRecord]
	CredentialSessionEnded(sessionID string) bool
	CredentialProfileSourceIsCurrent(target *core.CredentialSyncTarget) bool
	CredentialTargetIsCurrent(target *core.CredentialSyncTarget) (bool, error)
	// CredentialSyncSkips are the sessions a sync of profileID leaves out,
	// each with the reason.
	CredentialSyncSkips(profileID string, fanout bool, causedBy *string, present func(sessionID string) bool) []CredentialSyncSkip
}

// unknownSlopcopLogin is a test reader: the host's login is never known, so
// no session copy changes.
func unknownSlopcopLogin() (*core.SlopcopLogin, error) {
	return nil, errors.New("tests do not read the host's slopcop login")
}

// JobHold is what a session's job owns from the moment it is queued on the
// session's actor until it has run or been abandoned: for AWS renewal, its
// install lock. The job holds it, not the task that queued it, so stopping
// that task (its target changed, the session went away) cannot hand the
// session to a newer renewal while the older job is running.
//
// One state machine decides who may release it. While the job is only queued,
// the task awaiting it can abandon it (its context ended), and abandoning
// releases the lock at once. Once the actor starts the job it runs to the end
// under the lock, because it is then using the session's connection. The
// actor finds an abandoned job over and drops it unrun. JobHold is copied
// freely: the state is behind the pointer.
type JobHold struct{ state *holdState }

type holdState struct {
	mu      sync.Mutex
	phase   holdPhase
	runtime CredentialSyncRuntime
}

type holdPhaseKind int

const (
	holdPhaseQueued holdPhaseKind = iota
	holdPhaseRunning
	holdPhaseOver
)

// holdPhase is the job's phase and, while Queued or Running, the install lock
// it owns.
type holdPhase struct {
	kind       holdPhaseKind
	installing *SessionTurn
}

func NewJobHold(installing *SessionTurn, runtime CredentialSyncRuntime) JobHold {
	return JobHold{state: &holdState{
		phase:   holdPhase{kind: holdPhaseQueued, installing: installing},
		runtime: runtime,
	}}
}

// start is the actor's turn to run the job. false when the job was abandoned
// (its lock is already released).
func (h JobHold) start() bool {
	// The lock is released after the mutex is, so a release never runs
	// another lock's code under this one.
	var released holdPhase
	started := func() bool {
		h.state.mu.Lock()
		defer h.state.mu.Unlock()
		phase := h.state.phase
		h.state.phase = holdPhase{kind: holdPhaseOver}
		if phase.kind == holdPhaseQueued {
			h.state.phase = holdPhase{kind: holdPhaseRunning, installing: phase.installing}
			return true
		}
		released = phase
		return false
	}()
	released.release()
	return started
}

// finish: the job is done; release the lock.
func (h JobHold) finish() {
	h.state.mu.Lock()
	released := h.state.phase
	h.state.phase = holdPhase{kind: holdPhaseOver}
	h.state.mu.Unlock()
	released.release()
}

// abandonIfQueued: the task awaiting the job no longer wants it. Releases the
// lock if the actor has not started it; a job already running is not touched.
func (h JobHold) abandonIfQueued() {
	var released holdPhase
	h.state.mu.Lock()
	if h.state.phase.kind == holdPhaseQueued {
		released = h.state.phase
		h.state.phase = holdPhase{kind: holdPhaseOver}
	}
	h.state.mu.Unlock()
	released.release()
}

// release gives up the install lock the phase owns, if any.
func (p holdPhase) release() {
	if p.installing != nil {
		p.installing.Release()
	}
}

// runtime is the daemon the job's sync asks, nil without one.
func (h JobHold) runtime() CredentialSyncRuntime { return h.state.runtime }

// QueuedJob is held by the task awaiting a queued job: if that task stops
// before the actor has started the job, the job's lock is released right
// then.
type QueuedJob struct{ hold JobHold }

// Close is Rust's Drop.
func (q *QueuedJob) Close() {
	q.hold.abandonIfQueued()
}

// CredentialWakes are the sessions whose credentials are owed a sync because
// their actor refused a job while its connection was leased or reconnecting.
// The actor is the one owner of that fact: when its connection is usable
// again it wakes the coordinator, which reconciles the session from the
// host's current login. The wake carries no job, so a long lease cannot hold
// a profile's pass open.
type CredentialWakes struct {
	events         *async.WatchSender[map[string]struct{}]
	profileUpdates *async.WatchSender[uint64]
	mu             sync.Mutex
	profiles       map[string]*profileOwnership
	// probes counts the ownership probes running: the daemon waits for none,
	// but a test sees that a duplicate was not started and that a superseded
	// probe has finished.
	probes atomic.Int32
}

type profileOwnership struct {
	epoch         uint64
	backend       *core.TargetsTargetLocator
	probeAttempts uint32
	nextProbeAt   *time.Time
	inFlight      *profileProbe
	observed      *profileObservation
	// panicked holds this backend's probe after it panicked, until a
	// reconnect or backend change resets the entry.
	panicked bool
}

type profileProbe struct {
	locator core.TargetsTargetLocator
	epoch   uint64
}

type profileObservation struct {
	locator   core.TargetsTargetLocator
	ownership workerlaunch.StagedProfileOwnership
}

func NewCredentialWakes() *CredentialWakes {
	// Rust's `watch::channel(..).0` keeps no receiver: both are read by
	// whoever subscribes. The first receiver is left unclosed rather than
	// dropped: closing the last receiver of a Go watch ends the senders'
	// "no receivers" signal for good, and these are subscribed to later.
	events, _ := async.NewWatch(map[string]struct{}{})
	updates, _ := async.NewWatch(uint64(0))
	return &CredentialWakes{events: events, profileUpdates: updates, profiles: map[string]*profileOwnership{}}
}

// entry is the session's ownership record, made on first use. Call under mu.
func (w *CredentialWakes) entry(sessionID string) *profileOwnership {
	entry, ok := w.profiles[sessionID]
	if !ok {
		entry = &profileOwnership{}
		w.profiles[sessionID] = entry
	}
	return entry
}

// reset forgets what the entry observed and probed.
func (e *profileOwnership) reset() {
	e.epoch++
	e.observed = nil
	e.inFlight = nil
	e.probeAttempts = 0
	e.nextProbeAt = nil
	e.panicked = false
}

// InvalidateProfile invalidates before a connection can be used again, so a
// previous attachment cannot authorize writes after the home changed.
func (w *CredentialWakes) InvalidateProfile(sessionID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.entry(sessionID).reset()
}

func (w *CredentialWakes) SubscribeProfileUpdates() *async.WatchReceiver[uint64] {
	return w.profileUpdates.Subscribe()
}

func (w *CredentialWakes) Wake(sessionID string) {
	w.InvalidateProfile(sessionID)
	w.events.SendIfModified(func(sessions *map[string]struct{}) bool {
		if _, present := (*sessions)[sessionID]; present {
			return false
		}
		// A new map: a receiver that borrowed the old one keeps reading it.
		next := make(map[string]struct{}, len(*sessions)+1)
		for id := range *sessions {
			next[id] = struct{}{}
		}
		next[sessionID] = struct{}{}
		*sessions = next
		return true
	})
}

func (w *CredentialWakes) Subscribe() *async.WatchReceiver[map[string]struct{}] {
	wakes := w.events.Subscribe()
	wakes.MarkChanged()
	return wakes
}

func (w *CredentialWakes) Take() map[string]struct{} {
	var ready map[string]struct{}
	w.events.SendIfModified(func(sessions *map[string]struct{}) bool {
		ready = *sessions
		*sessions = map[string]struct{}{}
		return false
	})
	return ready
}

// profileBackend is where the session's profile home lives, for a session
// whose home is on an SSH host of its own (nil otherwise).
func (w *CredentialWakes) profileBackend(session *core.SessionRecord, config *core.Config) *core.TargetsTargetLocator {
	locator := session.Target
	if _, hostBare := locator.(core.TargetLocatorSshHostBare); !hostBare || session.HarnessKind.NestedHome() {
		return nil
	}
	backend, err := targets.BackendLocator(locator, session, config)
	if err != nil {
		return nil
	}
	return &backend
}

// CachedOrSpawnProfileProbe returns a cached verdict immediately and
// independently starts any needed probe (known false: no verdict yet). ctx
// cancels a probe it starts.
func (w *CredentialWakes) CachedOrSpawnProfileProbe(ctx context.Context, session *core.SessionRecord, config *core.Config, reprobeNonOwned bool) (workerlaunch.StagedProfileOwnership, bool) {
	if _, hostBare := session.Target.(core.TargetLocatorSshHostBare); !hostBare || session.HarnessKind.NestedHome() {
		return workerlaunch.ProbeStagedHomeOnTarget(session, config, core.ProcessExecutor{})
	}
	backend := w.profileBackend(session, config)
	if backend == nil {
		return 0, false
	}
	if ctx.Err() != nil {
		return 0, false
	}
	sessionCopy := *session
	configCopy := *config
	return w.cachedOrSpawnProfileProbeWith(session.ID, *backend, reprobeNonOwned, time.Now(), func() (workerlaunch.StagedProfileOwnership, bool) {
		executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
		return workerlaunch.ProbeStagedHomeOnTarget(&sessionCopy, &configCopy, executor)
	})
}

func (w *CredentialWakes) cachedOrSpawnProfileProbeWith(id string, backend core.TargetsTargetLocator, reprobeNonOwned bool, now time.Time, probe func() (workerlaunch.StagedProfileOwnership, bool)) (workerlaunch.StagedProfileOwnership, bool) {
	epoch, cached, hasCached, spawn := func() (uint64, workerlaunch.StagedProfileOwnership, bool, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		entry := w.entry(id)
		if entry.backend == nil || !core.ValueEqual(*entry.backend, backend) {
			entry.reset()
			entry.backend = &backend
		}
		var cached workerlaunch.StagedProfileOwnership
		hasCached := false
		if entry.observed != nil && core.ValueEqual(entry.observed.locator, backend) {
			cached, hasCached = entry.observed.ownership, true
		}
		if (hasCached && cached == workerlaunch.StagedProfileOwned) || (hasCached && !reprobeNonOwned) {
			return 0, cached, hasCached, false
		}
		if entry.panicked {
			return 0, cached, hasCached, false
		}
		if entry.nextProbeAt != nil && now.Before(*entry.nextProbeAt) {
			return 0, cached, hasCached, false
		}
		epoch := entry.epoch
		if entry.inFlight != nil && entry.inFlight.epoch == epoch && core.ValueEqual(entry.inFlight.locator, backend) {
			return 0, cached, hasCached, false
		}
		entry.inFlight = &profileProbe{locator: backend, epoch: epoch}
		return epoch, cached, hasCached, true
	}()
	if !spawn {
		return cached, hasCached
	}
	w.probes.Add(1)
	go w.finishProfileProbe(id, backend, epoch, probe)
	return cached, hasCached
}

// finishProfileProbe runs one probe off the caller and records its verdict
// unless the entry moved on while it ran.
func (w *CredentialWakes) finishProfileProbe(id string, backend core.TargetsTargetLocator, epoch uint64, probe func() (workerlaunch.StagedProfileOwnership, bool)) {
	defer w.probes.Add(-1)
	type verdict struct {
		ownership workerlaunch.StagedProfileOwnership
		known     bool
	}
	result, err := core.SpawnBlocking(func() verdict {
		ownership, known := probe()
		return verdict{ownership: ownership, known: known}
	}).Join(context.Background())
	shutdown := core.IsRuntimeShuttingDown(err)
	if err != nil {
		if shutdown {
			slog.Debug("remote profile ownership probe stopped", "session_id", id, "error", err)
		} else {
			slog.Error("remote profile ownership probe stopped", "session_id", id, "error", err)
		}
		result = verdict{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	entry := w.entry(id)
	if entry.epoch != epoch || entry.inFlight == nil || entry.inFlight.epoch != epoch || !core.ValueEqual(entry.inFlight.locator, backend) {
		return
	}
	entry.inFlight = nil
	if err != nil {
		if !shutdown {
			entry.panicked = true
			entry.nextProbeAt = nil
		}
		return
	}
	if result.known && result.ownership == workerlaunch.StagedProfileOwned {
		entry.probeAttempts = 0
		entry.nextProbeAt = nil
	} else {
		// 2 s doubling to a 60 s ceiling: the wait before the next probe of a
		// home this one could not prove owned.
		backoff := time.Duration(min(2*(uint64(1)<<min(entry.probeAttempts, 5)), 60)) * time.Second
		if entry.probeAttempts < ^uint32(0) {
			entry.probeAttempts++
		}
		next := time.Now().Add(backoff)
		entry.nextProbeAt = &next
	}
	if result.known {
		changed := entry.observed == nil || !core.ValueEqual(entry.observed.locator, backend) || entry.observed.ownership != result.ownership
		entry.observed = &profileObservation{locator: backend, ownership: result.ownership}
		if changed {
			w.profileUpdates.SendModify(func(n *uint64) { *n++ })
		}
	}
}

// ProfileIsCurrent does no I/O under the daemon owner lock; an absent or stale
// observation fails closed.
func (w *CredentialWakes) ProfileIsCurrent(session *core.SessionRecord, config *core.Config, skipsLoginFileSync bool) bool {
	if _, hostBare := session.Target.(core.TargetLocatorSshHostBare); !hostBare || session.HarnessKind.NestedHome() {
		return true
	}
	backend := w.profileBackend(session, config)
	if backend == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	entry, ok := w.profiles[session.ID]
	if !ok || entry.observed == nil {
		return false
	}
	return core.ValueEqual(entry.observed.locator, *backend) &&
		entry.observed.ownership.OwnsHome() &&
		(entry.observed.ownership != workerlaunch.StagedProfileOwnedSharedLogin || skipsLoginFileSync)
}

// SessionSteps is one holder at a time per session, for a kind of step that
// must not overlap itself (a session's delivery results, its AWS renewals). A
// step waits only for the same session's other step, never another session's.
// The lock is released on every exit path.
//
// The map is keyed by session id and only that session's entry is touched by
// Enter and by a release, so a batch of sessions costs one lookup each.
type SessionSteps struct {
	mu    sync.Mutex
	locks map[string]*sessionLock
}

// sessionLock is one session's lock: a one-slot semaphore and the number of
// holders and waiters, so the entry is forgotten when nobody wants it.
type sessionLock struct {
	slot chan struct{}
	refs int
}

// SessionTurn is a session's turn. Releasing it frees the session's lock and,
// when nobody else holds or waits for that lock, forgets the session's entry.
type SessionTurn struct {
	steps     *SessionSteps
	lock      *sessionLock
	sessionID string
	released  bool
}

// Release is Rust's Drop. It is idempotent.
func (t *SessionTurn) Release() {
	t.steps.mu.Lock()
	defer t.steps.mu.Unlock()
	if t.released {
		return
	}
	t.released = true
	<-t.lock.slot
	t.steps.forget(t.sessionID, t.lock)
}

// forget drops one holder or waiter of the session's lock and, when none is
// left, its map entry. Call under mu.
func (s *SessionSteps) forget(sessionID string, lock *sessionLock) {
	lock.refs--
	if lock.refs == 0 && s.locks[sessionID] == lock {
		delete(s.locks, sessionID)
	}
}

// Enter waits for the session's turn. A context that ends first gives the
// place up (Rust: the dropped future) and returns its error.
func (s *SessionSteps) Enter(ctx context.Context, sessionID string) (*SessionTurn, error) {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[string]*sessionLock{}
	}
	lock, ok := s.locks[sessionID]
	if !ok {
		lock = &sessionLock{slot: make(chan struct{}, 1)}
		s.locks[sessionID] = lock
	}
	// Counted before waiting, so a waiter that stops also forgets an entry
	// nobody is left to use.
	lock.refs++
	s.mu.Unlock()
	select {
	case lock.slot <- struct{}{}:
		return &SessionTurn{steps: s, lock: lock, sessionID: sessionID}, nil
	case <-ctx.Done():
		s.mu.Lock()
		s.forget(sessionID, lock)
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

// SessionAccess is what a reconciliation needs to reach sessions and to know
// which AWS profile each was staged with. Runtime is nil in tests without a
// daemon.
type SessionAccess struct {
	Relays  SessionRelays
	Runtime CredentialSyncRuntime
}

// PassEvent is what a profile pass reports: a sealed interface over
// PassEventPulled and PassEventFinished.
//
//sumtype:decl
type PassEvent interface{ isPassEvent() }

// PassEventPulled: a fresher login was pulled from the session.
type PassEventPulled struct{ ProfileID string }

// PassEventFinished: the pass finished.
type PassEventFinished struct{ Result core.CredentialSyncResult }

func (PassEventPulled) isPassEvent()   {}
func (PassEventFinished) isPassEvent() {}

// CredentialSyncCoordinator owns the credential sync tasks: one coordinator
// task decides which profile passes and AWS renewals run. It runs until the
// context it was started with ends or Close is called (Rust: until every
// handle is dropped).
type CredentialSyncCoordinator struct {
	Handle  core.CredentialSyncHandle
	Results *async.Unbounded[core.CredentialSyncResult]
	cancel  context.CancelFunc
}

// SpawnCredentialSyncCoordinator is a coordinator with no daemon owner, for
// test fixtures only: it admits the sessions a fixture says are current and
// nothing else.
func SpawnCredentialSyncCoordinator(ctx context.Context) *CredentialSyncCoordinator {
	return SpawnOwnerlessCredentialSyncCoordinatorWithRegistry(ctx, SessionRelaysDirect{}, unknownSlopcopLogin, core.SyncInterval, &DeliveryRegistry{})
}

// SpawnOwnerlessCredentialSyncCoordinatorWithRegistry is a coordinator with no
// owner. Only a test fixture may make one: in any other process it is
// refused, because with no owner to ask, no target could be told from one a
// lifecycle has since parked or moved.
func SpawnOwnerlessCredentialSyncCoordinatorWithRegistry(ctx context.Context, relays SessionRelays, slopcopLogin SlopcopLoginSource, renewalRetry time.Duration, rejected *DeliveryRegistry) *CredentialSyncCoordinator {
	if !core.TestFixturesEnabled() {
		panic("a credential sync coordinator needs its daemon owner outside a test fixture")
	}
	return spawnCredentialSyncCoordinator(ctx, relays, nil, slopcopLogin, renewalRetry, rejected)
}

func SpawnGuardedCredentialSyncCoordinator(ctx context.Context, manager SessionManagerControl, runtime CredentialSyncRuntime, rejected *DeliveryRegistry) *CredentialSyncCoordinator {
	return SpawnCredentialSyncCoordinatorWithRegistry(ctx, SessionRelaysActors{Control: manager}, runtime, core.HostLogin, core.SyncInterval, rejected)
}

// coordinatorLoop is the state the coordinator task owns: nothing outside its
// goroutine reads or writes the queue, the renewal tasks or the profile
// owners.
type coordinatorLoop struct {
	skillsCache  CanonicalSkillsCache
	relays       SessionRelays
	runtime      CredentialSyncRuntime
	slopcopLogin SlopcopLoginSource
	rejected     *DeliveryRegistry
	targets      *async.WatchCell[[]core.CredentialSyncTarget]
	completed    *async.Unbounded[PassEvent]
	results      *async.Unbounded[core.CredentialSyncResult]
	renewalEnv   *RenewalEnv
	// wakes is the sessions' wake source, nil without session actors.
	wakes *CredentialWakes

	profiles        map[string]*ProfileLogin
	queue           []core.SyncTrigger
	renewalLogs     map[string]struct{}
	scoped          map[string]map[string]struct{}
	renewals        *RenewalTasks
	previousTargets map[string]core.CredentialSyncTarget
	// seenTargets is the published list the loop last handled.
	seenTargets        []core.CredentialSyncTarget
	seenTargetsVersion uint64
	// publication is the one consumed publication of the targets, owned by the
	// registry: every pass takes its targets and their generation from it, and
	// every change to a delivery entry is judged against it. The watch is read
	// only where a publication is consumed.
	publication syncPublication
}

// SpawnCredentialSyncCoordinatorWithRegistry is a coordinator whose daemon
// owner decides which sessions are current.
func SpawnCredentialSyncCoordinatorWithRegistry(ctx context.Context, relays SessionRelays, runtime CredentialSyncRuntime, slopcopLogin SlopcopLoginSource, renewalRetry time.Duration, rejected *DeliveryRegistry) *CredentialSyncCoordinator {
	if runtime == nil {
		panic("a credential sync coordinator needs its daemon owner")
	}
	return spawnCredentialSyncCoordinator(ctx, relays, runtime, slopcopLogin, renewalRetry, rejected)
}

func spawnCredentialSyncCoordinator(ctx context.Context, relays SessionRelays, runtime CredentialSyncRuntime, slopcopLogin SlopcopLoginSource, renewalRetry time.Duration, rejected *DeliveryRegistry) *CredentialSyncCoordinator {
	var published *async.WatchCell[[]core.CredentialSyncTarget]
	if runtime != nil {
		published = runtime.CredentialTargets()
	} else {
		published = async.NewWatchCell([]core.CredentialSyncTarget{})
	}
	triggers := async.NewUnbounded[core.SyncTrigger]()
	results := async.NewUnbounded[core.CredentialSyncResult]()
	ctx, cancel := context.WithCancel(ctx)
	initialTargets, initialVersion, _ := published.Read()
	loop := &coordinatorLoop{
		relays:       relays,
		runtime:      runtime,
		slopcopLogin: slopcopLogin,
		rejected:     rejected,
		targets:      published,
		completed:    async.NewUnbounded[PassEvent](),
		results:      results,
		renewalEnv: &RenewalEnv{
			Relays:  relays,
			Runtime: runtime,
			// Orders one session's renewals, so a replaced task's cycle
			// finishes before its successor's begins.
			Installs: &SessionSteps{},
			Results:  results,
			Retry:    renewalRetry,
		},
		profiles:           map[string]*ProfileLogin{},
		renewalLogs:        map[string]struct{}{},
		scoped:             map[string]map[string]struct{}{},
		renewals:           &RenewalTasks{tasks: map[string]*renewalTask{}},
		previousTargets:    map[string]core.CredentialSyncTarget{},
		seenTargets:        initialTargets,
		seenTargetsVersion: initialVersion,
	}
	loop.consumeTargets()
	// Sessions whose actor refused a job while leased or reconnecting say so
	// here when they can take one again.
	if actors, ok := relays.(SessionRelaysActors); ok {
		loop.wakes = actors.Control.CredentialWakes
	}
	go loop.run(ctx, triggers)
	return &CredentialSyncCoordinator{
		Handle:  core.CredentialSyncHandle{Targets: published, Triggers: triggers},
		Results: results,
		cancel:  cancel,
	}
}

// Close stops the coordinator task, its renewal tasks and every pass it
// started (Rust: dropping the coordinator and its handles).
func (c *CredentialSyncCoordinator) Close() {
	c.cancel()
}

// forwardUnbounded hands each value of a channel to a select; the returned
// channel closes when the source closes or ctx ends.
func forwardUnbounded[T any](ctx context.Context, source *async.Unbounded[T]) <-chan T {
	out := make(chan T)
	go func() {
		defer close(out)
		for {
			value, ok := source.Recv(ctx)
			if !ok {
				return
			}
			select {
			case out <- value:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// forwardChanged signals a select each time the watch has a value its
// receiver has not seen; signals coalesce.
func forwardChanged[T any](ctx context.Context, receiver *async.WatchReceiver[T]) <-chan struct{} {
	out := make(chan struct{}, 1)
	go func() {
		defer receiver.Close()
		for {
			if err := receiver.Changed(ctx); err != nil {
				return
			}
			select {
			case out <- struct{}{}:
			default:
			}
		}
	}()
	return out
}

func (c *coordinatorLoop) run(ctx context.Context, triggers *async.Unbounded[core.SyncTrigger]) {
	defer func() {
		if p := async.CapturePanic(recover()); p != nil {
			slog.Error("credential sync coordinator stopped", "panic", p.Error(), "stack", p.Stack)
		}
	}()
	defer c.renewals.Close()
	tick := time.NewTicker(core.SyncInterval)
	defer tick.Stop()
	triggersChannel := forwardUnbounded(ctx, triggers)
	completedChannel := forwardUnbounded(ctx, c.completed)
	var owed <-chan struct{}
	if c.wakes != nil {
		owed = forwardChanged(ctx, c.wakes.Subscribe())
	}
	for {
		// Subscribed before the published list is read, so a publication
		// between the two is seen as a difference rather than lost.
		changed, stopWatching := c.targets.Subscribe()
		targetsChanged := c.targetsChanged()
		var wake func()
		if !targetsChanged {
			select {
			case <-ctx.Done():
				stopWatching()
				return
			case <-owed:
				wake = c.onWakes
			case <-tick.C:
				wake = func() { c.onTick(ctx) }
			case <-changed:
				targetsChanged = c.targetsChanged()
			case trigger, open := <-triggersChannel:
				if !open {
					stopWatching()
					return
				}
				wake = func() {
					// Explicit requests without a cause come from quota/login
					// renewal.
					if trigger.Cause == nil {
						delete(c.scoped, trigger.ProfileID)
						c.renewalLogs[trigger.ProfileID] = struct{}{}
					}
					core.Enqueue(&c.queue, trigger)
				}
			case event, open := <-completedChannel:
				if !open {
					stopWatching()
					return
				}
				wake = func() { c.onPassEvent(event) }
			}
		}
		stopWatching()
		// The newest publication is consumed before anything acts on the
		// targets, so a trigger that arrives with a publication sees it.
		if c.targetsChanged() {
			targetsChanged = true
		}
		if targetsChanged {
			c.onTargetsChanged(ctx)
		}
		if wake != nil {
			wake()
		}
		c.drainQueue(ctx)
	}
}

// onWakes queues the sessions whose actor refused a job and can take one now.
func (c *coordinatorLoop) onWakes() {
	sessions := c.wakes.Take()
	for _, target := range c.publication.Targets() {
		if _, woken := sessions[target.SessionID]; woken {
			queueSession(&c.queue, c.scoped, &target)
		}
	}
}

// onTick runs the schedule: the cache sweep, the renewal tasks, and a pass of
// every profile with a target.
func (c *coordinatorLoop) onTick(ctx context.Context) {
	// Whether or not any session is left to sync, the cache of issued
	// credentials drops what has expired.
	targets.AwsCredentialCacheShared().SweepExpired()
	published := c.publication.Targets()
	c.renewals.Sync(ctx, published, c.renewalEnv)
	for _, profileID := range core.ProfilesWithTargets(published) {
		delete(c.scoped, profileID)
		core.Enqueue(&c.queue, core.SyncTrigger{ProfileID: profileID})
	}
}

func (c *coordinatorLoop) onPassEvent(event PassEvent) {
	switch event := event.(type) {
	case PassEventPulled:
		delete(c.scoped, event.ProfileID)
		c.renewalLogs[event.ProfileID] = struct{}{}
		core.Enqueue(&c.queue, core.SyncTrigger{ProfileID: event.ProfileID})
	case PassEventFinished:
		result := event.Result
		if result.Trigger != nil || result.Failure != nil || len(result.Outcomes) > 0 {
			c.sendResult(result)
		}
	}
}

func (c *coordinatorLoop) sendResult(result core.CredentialSyncResult) {
	profileID := result.ProfileID
	if err := c.results.Send(result); err != nil {
		slog.Debug("credential sync result receiver was already closed",
			"profile_id", profileID, "operation", "credential_sync_result")
	}
}

// targetsChanged only compares values after a publication. The version and
// value are read together, after the loop has subscribed to the watch.
func (c *coordinatorLoop) targetsChanged() bool {
	value, version, _ := c.targets.Read()
	if version == c.seenTargetsVersion {
		return false
	}
	c.seenTargetsVersion = version
	if core.ValueEqual(value, c.seenTargets) {
		return false
	}
	c.seenTargets = value
	return true
}

// onTargetsChanged handles a publication. Targets are compared as published,
// not by their order. Removed sessions have nothing left to reconcile.
func (c *coordinatorLoop) onTargetsChanged(ctx context.Context) {
	// Copied out of the borrow: the owner publishes to this watch while it
	// holds the runtime owner lock this handler may take.
	previousPublication := c.publication
	c.consumeTargets()
	published := c.publication.Targets()
	c.skillsCache.retainTargets(published)
	c.renewals.Sync(ctx, published, c.renewalEnv)
	next := make(map[string]core.CredentialSyncTarget, len(published))
	for _, target := range published {
		next[target.SessionID] = target
	}
	for id, old := range c.previousTargets {
		current, stillThere := next[id]
		if stillThere && core.ValueEqual(current, old) {
			continue
		}
		var reason string
		switch {
		case stillThere:
			reason = "credential target changed"
		case c.runtime == nil || c.runtime.CredentialSessionEnded(id):
			reason = "session ended"
		default:
			continue
		}
		if oldPass, found := previousPublication.PassTarget(id); found {
			c.rejected.Mu.Lock()
			c.rejected.Logins.EndDelivery(oldPass, nil, "", reason)
			c.rejected.Mu.Unlock()
		}
	}
	for _, target := range published {
		if previous, known := c.previousTargets[target.SessionID]; !known || !core.ValueEqual(previous, target) {
			queueSession(&c.queue, c.scoped, &target)
		}
	}
	c.previousTargets = next
	if c.runtime != nil {
		owner := c.runtime.CredentialSessionIDs()
		c.rejected.Mu.Lock()
		c.rejected.Logins.RetainDeliveries(func(id string) bool { return owner.ContainsKey(id) })
		c.rejected.Mu.Unlock()
	} else {
		c.rejected.Mu.Lock()
		c.rejected.Logins.RetainDeliveries(func(id string) bool {
			_, known := c.previousTargets[id]
			return known
		})
		c.rejected.Mu.Unlock()
	}
	// Keep the same profile owner across a temporary loss of its last target
	// while an earlier pass can still adopt.
	for profileID, profile := range c.profiles {
		if profile.active.Load() > 0 {
			continue
		}
		if !slices.ContainsFunc(published, func(target core.CredentialSyncTarget) bool { return target.ProfileID == profileID }) {
			delete(c.profiles, profileID)
		}
	}
}

// drainQueue starts a pass for every queued trigger.
func (c *coordinatorLoop) drainQueue(ctx context.Context) {
	for len(c.queue) > 0 {
		trigger := c.queue[0]
		c.queue = c.queue[1:]
		var sessions map[string]struct{}
		if trigger.Cause == nil {
			sessions = c.scoped[trigger.ProfileID]
			delete(c.scoped, trigger.ProfileID)
		}
		var passTargets []core.CredentialSyncTarget
		for _, target := range c.publication.Targets() {
			if target.ProfileID != trigger.ProfileID {
				continue
			}
			if sessions != nil {
				if _, wanted := sessions[target.SessionID]; !wanted {
					continue
				}
			}
			passTargets = append(passTargets, target)
		}
		fullFanout := sessions == nil
		_, renewalLogged := c.renewalLogs[trigger.ProfileID]
		delete(c.renewalLogs, trigger.ProfileID)
		log := newSyncLog(trigger.Cause, renewalLogged)
		log.targeted = !fullFanout
		if len(passTargets) == 0 {
			logMissingTargets(c.runtime, trigger.ProfileID, passTargets, log)
			if trigger.Cause != nil {
				c.sendResult(core.CredentialSyncResult{
					ProfileID: trigger.ProfileID,
					Trigger:   trigger.Cause,
					Outcomes:  []core.CredentialSyncOutcome{},
				})
			}
			continue
		}
		profile, ok := c.profiles[trigger.ProfileID]
		if !ok {
			profile = NewProfileLogin(c.completed, c.rejected)
			c.profiles[trigger.ProfileID] = profile
		}
		var triggeredBy *string
		if trigger.Cause != nil {
			session := trigger.Cause.SessionID
			triggeredBy = &session
		}
		// A session whose request was refused for authentication may hold
		// credentials the provider no longer accepts: its renewal task mints
		// new ones now, and its outcome is part of this trigger's result.
		var awsReport *async.OneshotReceiver[core.CredentialSyncOutcome]
		if triggeredBy != nil {
			awsReport = c.renewals.Wake(*triggeredBy)
		}
		pass := credentialPass{
			skillsCache:  &c.skillsCache,
			relays:       c.relays,
			runtime:      c.runtime,
			slopcopLogin: c.slopcopLogin,
			completed:    c.completed,
			trigger:      trigger,
			targets:      passTargets,
			publication:  c.publication,
			triggeredBy:  triggeredBy,
			log:          log,
			profile:      profile,
			awsReport:    awsReport,
		}
		profile.active.Add(1)
		go func() {
			defer profile.active.Add(-1)
			pass.run(ctx)
		}()
	}
}

// credentialPass is one profile's pass, run on a task of its own.
type credentialPass struct {
	skillsCache  *CanonicalSkillsCache
	relays       SessionRelays
	runtime      CredentialSyncRuntime
	slopcopLogin SlopcopLoginSource
	completed    *async.Unbounded[PassEvent]
	trigger      core.SyncTrigger
	targets      []core.CredentialSyncTarget
	publication  syncPublication
	triggeredBy  *string
	log          syncLog
	profile      *ProfileLogin
	awsReport    *async.OneshotReceiver[core.CredentialSyncOutcome]
}

// run is the pass. The reconcile is awaited so a panicked one is reported. It
// runs as a task of its own so the focused answer can leave before the peers
// are done.
func (p *credentialPass) run(ctx context.Context) {
	var focusSender *async.OneshotSender[*core.CredentialSyncOutcome]
	var focusAnswer *async.OneshotReceiver[*core.CredentialSyncOutcome]
	if p.triggeredBy != nil {
		focusSender, focusAnswer = async.NewOneshot[*core.CredentialSyncOutcome]()
	}
	reconcile := core.Spawn(func() []core.CredentialSyncOutcome {
		return reconcileProfileObserved(ctx, &SessionAccess{Relays: p.relays, Runtime: p.runtime},
			passTargets{skillsCache: p.skillsCache, targets: p.targets, publication: p.publication}, p.triggeredBy, p.slopcopLogin, p.log, p.profile, focusSender)
	})
	focus := p.trigger.Cause
	// The authentication verdict only awaits its session and that session's
	// AWS outcome. Peers report routine successes or failures when their own
	// pass finishes.
	if focusAnswer != nil {
		if outcome, err := focusAnswer.Recv(ctx); err == nil {
			outcomes := []core.CredentialSyncOutcome{}
			if outcome != nil {
				outcomes = append(outcomes, *outcome)
			}
			if p.awsReport != nil {
				report, err := p.awsReport.Recv(ctx)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					sessionID := ""
					if focus != nil {
						sessionID = focus.SessionID
					}
					report = unknownRenewalOutcome(sessionID)
				}
				mergeReport(&outcomes, report)
			}
			finishPass(p.completed, core.CredentialSyncResult{
				ProfileID: p.trigger.ProfileID,
				Trigger:   focus,
				Outcomes:  outcomes,
			})
			focus = nil
		} else if ctx.Err() != nil {
			return
		}
	}
	var failure *string
	outcomes, err := reconcile.Join(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		text := fmt.Sprintf("sync task stopped: %v", err)
		failure = &text
		outcomes = nil
	}
	if outcomes == nil {
		outcomes = []core.CredentialSyncOutcome{}
	}
	finishPass(p.completed, core.CredentialSyncResult{
		ProfileID: p.trigger.ProfileID,
		Trigger:   focus,
		Failure:   failure,
		Outcomes:  outcomes,
	})
}

func (c *CredentialSyncCoordinator) HandleOf() core.CredentialSyncHandle {
	return c.Handle
}

func (c *CredentialSyncCoordinator) TryResult() (core.CredentialSyncResult, bool) {
	result, ok, _ := c.Results.TryRecv()
	return result, ok
}

// Result waits for the next finished sync.
//
// Event-driven loops select on this instead of polling; false means the
// coordinator task has stopped or ctx ended. Cancel-safe, so a lost select
// race keeps the result queued.
func (c *CredentialSyncCoordinator) Result(ctx context.Context) (core.CredentialSyncResult, bool) {
	return c.Results.Recv(ctx)
}

// finishPass reports a finished pass to the coordinator.
func finishPass(completed *async.Unbounded[PassEvent], result core.CredentialSyncResult) {
	profileID := result.ProfileID
	if err := completed.Send(PassEventFinished{Result: result}); err != nil {
		slog.Debug("credential sync coordinator stopped before receiving completion", "profile_id", profileID)
	}
}

// queueSession: a deferral or change wakes only the session that became
// available.
func queueSession(queue *[]core.SyncTrigger, scoped map[string]map[string]struct{}, target *core.CredentialSyncTarget) {
	profileWide := func() bool {
		return slices.ContainsFunc(*queue, func(request core.SyncTrigger) bool {
			return request.ProfileID == target.ProfileID && request.Cause == nil
		})
	}
	if _, narrowed := scoped[target.ProfileID]; profileWide() && !narrowed {
		return // An already-queued profile-wide pass covers this session.
	}
	if scoped[target.ProfileID] == nil {
		scoped[target.ProfileID] = map[string]struct{}{}
	}
	scoped[target.ProfileID][target.SessionID] = struct{}{}
	if !profileWide() {
		*queue = append(*queue, core.SyncTrigger{ProfileID: target.ProfileID})
	}
}

// syncLog is the context a sync log line names.
type syncLog struct {
	cause    *core.CredentialSyncCause
	fanout   bool
	targeted bool
}

func newSyncLog(cause *core.CredentialSyncCause, fanout bool) syncLog {
	if cause != nil && cause.Reason != core.CredentialSyncReasonAuthenticationFailure {
		cause = nil
	}
	return syncLog{cause: cause, fanout: fanout}
}

func (l syncLog) record(profileID string, sessionID string, reason string) {
	attributes := []any{"profile_id", profileID, "session_id", sessionID}
	if l.cause != nil {
		attributes = append(attributes, "cause_ordinal", l.cause.Ordinal)
	}
	attributes = append(attributes, "reason", reason)
	slog.Debug("credential sync session disposition", attributes...)
}

func logMissingTargets(runtime CredentialSyncRuntime, profileID string, targets []core.CredentialSyncTarget, log syncLog) {
	present := func(id string) bool {
		return slices.ContainsFunc(targets, func(target core.CredentialSyncTarget) bool { return target.SessionID == id })
	}
	if runtime != nil {
		var causedBy *string
		if log.cause != nil {
			session := log.cause.SessionID
			causedBy = &session
		}
		for _, skipped := range runtime.CredentialSyncSkips(profileID, log.fanout && !log.targeted, causedBy, present) {
			log.record(profileID, skipped.SessionID, skipped.Reason)
		}
	} else if log.cause != nil && !present(log.cause.SessionID) {
		log.record(profileID, log.cause.SessionID, "not an eligible target: no published credential sync target")
	}
}

// passTargets are the sessions a pass reconciles, with the consumed
// publication it took them from.
type passTargets struct {
	skillsCache *CanonicalSkillsCache
	targets     []core.CredentialSyncTarget
	publication syncPublication
}

// reconcileProfileObserved reconciles one profile with every live session that
// runs it.
//
// The profile's login, skills, GitHub token and slopcop login are reconciled
// one session after another: the canonical login is one fact for the whole
// profile, and a push or pull decided against it must not overlap another. A
// pull makes every other session's copy stale by definition, so the pass runs
// again once with the new canonical bytes. Two passes are enough: the second
// cannot pull anything the first did not already see unless a harness
// refreshed mid-cycle, and that lands in the next cycle.
//
// AWS credentials are handled independently of this pass: each session has a
// renewal task of its own (see RenewalTasks), so a session that does not
// answer stalls this pass and its own renewal, and nothing else.
//
// A session that already agreed is left out of the outcomes, except
// triggeredBy, the session whose failure asked for this sync: that it was
// reached and had nothing to change is what shows the profile's own login is
// the one the provider refused.
func reconcileProfileObserved(ctx context.Context, access *SessionAccess, passTargets passTargets, triggeredBy *string, slopcopLogin SlopcopLoginSource, log syncLog, profile *ProfileLogin, focus *async.OneshotSender[*core.CredentialSyncOutcome]) []core.CredentialSyncOutcome {
	// An answer never given is dropped, which tells whoever awaits it.
	defer func() {
		if focus != nil {
			focus.Drop()
		}
	}()
	relays, runtime := access.Relays, access.Runtime
	targets, publication := passTargets.targets, passTargets.publication
	if len(targets) == 0 {
		return []core.CredentialSyncOutcome{}
	}
	first := targets[0]
	// The reading this pass took, which an authentication failure's session
	// supplies the lock evidence for the failed session's verdict (see
	// SessionCanonical.Pinned).
	var ownLogin *CanonicalLogin
	if index := slices.IndexFunc(targets, func(target core.CredentialSyncTarget) bool { return !target.SkipsLoginFileSync }); index >= 0 {
		target := targets[index]
		changed, published := profile.Refresh(ctx, runtime, &target, log.cause != nil)
		if log.cause != nil {
			ownLogin = published
		}
		if changed && log.targeted {
			profile.send(PassEventPulled{ProfileID: target.ProfileID})
		}
	}
	for index := range targets {
		profile.beginDelivery(runtime, publication.PassTargetOf(&targets[index]))
	}
	// Read once per pass, and only when a session needs a copy: a raw
	// localhost session reads the host's own login.
	var slopcop HostSlopcopLogin = HostSlopcopLoginUnknown{}
	if slices.ContainsFunc(targets, syncsSlopcopLogin) {
		type reading struct {
			login *core.SlopcopLogin
			err   error
		}
		read, err := core.SpawnBlockingIn(ctx, func() reading {
			login, err := slopcopLogin()
			return reading{login: login, err: err}
		}).Join(ctx)
		if err != nil {
			read = reading{err: fmt.Errorf("slopcop login task stopped: %w", err)}
		}
		switch {
		case read.err != nil:
			slog.Warn("could not read the host's slopcop login; session copies stay as they are", "error", read.err,
				"profile_id", first.ProfileID)
		case read.login != nil:
			slopcop = HostSlopcopLoginSignedIn{Login: *read.login}
		default:
			slopcop = HostSlopcopLoginSignedOut{}
		}
	}
	// Targets share a profile but can differ in host CLI access. Share a
	// snapshot built before entering the session loop.
	skillsTarget := first
	skills, err := core.SpawnBlockingIn(ctx, func() *CanonicalSkills {
		return passTargets.skillsCache.collect(&skillsTarget)
	}).Join(ctx)
	if err != nil {
		skills = failedCanonicalSkills(fmt.Sprintf("skills collection task stopped: %v", err))
	}
	if triggeredBy != nil && focus != nil &&
		!slices.ContainsFunc(targets, func(target core.CredentialSyncTarget) bool { return target.SessionID == *triggeredBy }) {
		sender := focus
		focus = nil
		sender.Send(nil)
	}
	pass := &passContext{
		relays:       relays,
		runtime:      runtime,
		skills:       skills,
		slopcopLogin: slopcop,
		login:        PassLoginShared{Profile: profile},
		profile:      profile,
		publication:  publication,
		triggeredBy:  triggeredBy,
		ownLogin:     ownLogin,
	}
	outcomes := map[string]*core.CredentialSyncOutcome{}
	type skippedSession struct{ sessionID, reason string }
	var skipped []skippedSession
	for passNumber := 0; passNumber < 2; passNumber++ {
		pulled := false
		type finishedTarget struct {
			target   *core.CredentialSyncTarget
			result   targetResult
			panicked *async.TaskPanic
		}
		finished := make(chan finishedTarget, len(targets))
		for index := range targets {
			target := &targets[index]
			_, reported := outcomes[target.SessionID]
			go func() {
				done := finishedTarget{target: target}
				defer func() {
					done.panicked = async.CapturePanic(recover())
					finished <- done
				}()
				done.result = reconcileTarget(ctx, pass, target, passNumber, reported)
			}()
		}
		for range targets {
			done := <-finished
			if done.panicked != nil {
				// A panicked target ends the whole pass, as it ends Rust's
				// task: the pass's owner reports it.
				panic(done.panicked)
			}
			target, result := done.target, done.result
			pulled = pulled || result.pulled
			if log.cause != nil || (log.fanout && result.loginSkipped) {
				log.record(target.ProfileID, target.SessionID, result.reason)
			} else if result.loginSkipped {
				skipped = append(skipped, skippedSession{sessionID: target.SessionID, reason: result.reason})
			}
			if triggeredBy != nil && *triggeredBy == target.SessionID && focus != nil {
				sender := focus
				focus = nil
				sender.Send(result.outcome)
				continue
			}
			switch {
			case result.outcome != nil:
				outcomes[target.SessionID] = result.outcome
			// A later pass that reached the session cleanly replaces the
			// failure an earlier pass reported for it.
			case result.clean:
				clearFailure(outcomes, target.SessionID)
			}
		}
		pushed := false
		for _, outcome := range outcomes {
			if outcome.Failure == nil && slices.Contains(outcome.Actions, core.CredentialSyncActionPushed) {
				pushed = true
			}
		}
		log.fanout = log.fanout || pulled || pushed
		if log.fanout && log.cause == nil {
			for _, entry := range skipped {
				log.record(first.ProfileID, entry.sessionID, entry.reason)
			}
			skipped = nil
		}
		if !pulled || passNumber == 1 || profile.events != nil {
			break
		}
	}
	logMissingTargets(runtime, first.ProfileID, targets, log)
	return outcomesInOrder(outcomes)
}

// outcomesInOrder is the outcomes by session id.
func outcomesInOrder(outcomes map[string]*core.CredentialSyncOutcome) []core.CredentialSyncOutcome {
	ids := make([]string, 0, len(outcomes))
	for id := range outcomes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	ordered := make([]core.CredentialSyncOutcome, 0, len(ids))
	for _, id := range ids {
		ordered = append(ordered, *outcomes[id])
	}
	return ordered
}

// MergeStepOutcome folds one more step's result into a session's outcome. A
// session whose whole sync failed keeps that failure (as `SyncStep::Session`,
// which reports without a step), so the other step's actions are recorded
// beside it.
func MergeStepOutcome(outcomes map[string]*core.CredentialSyncOutcome, sessionID string, actions []core.CredentialSyncAction, failures []core.StepFailure) {
	if len(actions) == 0 && len(failures) == 0 {
		return
	}
	outcome, ok := outcomes[sessionID]
	if !ok {
		outcome = &core.CredentialSyncOutcome{
			SessionID:    sessionID,
			Actions:      []core.CredentialSyncAction{},
			StepFailures: []core.StepFailure{},
		}
		outcomes[sessionID] = outcome
	}
	if outcome.Failure == nil {
		outcome.Actions = append(outcome.Actions, actions...)
	} else {
		// The session's whole sync failed (its connection): that is no step's
		// failure, and is kept as such beside the AWS result.
		session := core.StepFailure{Step: core.SyncStepSession, Detail: *outcome.Failure}
		outcome.StepFailures = append([]core.StepFailure{session}, outcome.StepFailures...)
		outcome.Failure = nil
		outcome.Actions = append([]core.CredentialSyncAction{}, actions...)
	}
	outcome.StepFailures = append(outcome.StepFailures, failures...)
}

// unknownRenewalOutcome is the outcome of a woken renewal that never
// answered.
func unknownRenewalOutcome(sessionID string) core.CredentialSyncOutcome {
	return core.CredentialSyncOutcome{
		SessionID: sessionID,
		Actions:   []core.CredentialSyncAction{},
		StepFailures: []core.StepFailure{{
			Step:   core.SyncStepAws,
			Detail: "AWS credentials: the session's renewal stopped before it answered, so whether its credentials are valid is unknown",
		}},
	}
}

// mergeReport folds the outcome of a session's own AWS cycle into the profile
// pass's outcomes.
func mergeReport(outcomes *[]core.CredentialSyncOutcome, report core.CredentialSyncOutcome) {
	bySession := make(map[string]*core.CredentialSyncOutcome, len(*outcomes))
	for index := range *outcomes {
		outcome := (*outcomes)[index]
		bySession[outcome.SessionID] = &outcome
	}
	var actions []core.CredentialSyncAction
	if report.Failure == nil {
		actions = report.Actions
	}
	MergeStepOutcome(bySession, report.SessionID, actions, report.StepFailures)
	*outcomes = outcomesInOrder(bySession)
}

// mergeAwsCycle folds one AWS cycle's result into a session's outcome.
func mergeAwsCycle(outcomes map[string]*core.CredentialSyncOutcome, sessionID string, result async.Result[*SessionSync]) {
	switch {
	case result.Err != nil:
		slog.Warn("AWS credential synchronization failed for relay session",
			"session_id", sessionID, "error", result.Err.Error())
		MergeStepOutcome(outcomes, sessionID, nil, []core.StepFailure{{
			Step:   core.SyncStepAws,
			Detail: "AWS credentials: " + result.Err.Error(),
		}})
	case result.Value != nil:
		sync := result.Value
		if failure, ok := joinedFailures(sync.Failures); ok {
			slog.Warn("AWS credential synchronization step failed for relay session",
				"session_id", sessionID, "error", failure)
		}
		MergeStepOutcome(outcomes, sessionID, sync.Actions, sync.Failures)
	}
}

// clearFailure: a pass that reached the session and found nothing wrong ends
// the failure an earlier pass reported for it; what that pass did stays.
func clearFailure(outcomes map[string]*core.CredentialSyncOutcome, sessionID string) {
	outcome, ok := outcomes[sessionID]
	if !ok {
		return
	}
	if outcome.Failure != nil {
		outcome.Failure = nil
		outcome.Actions = []core.CredentialSyncAction{}
	}
	// The profile's pass checked the login, skills, and tokens.
	kept := []core.StepFailure{}
	for _, failure := range outcome.StepFailures {
		if failure.Step == core.SyncStepAws {
			kept = append(kept, failure)
		}
	}
	outcome.StepFailures = kept
}

// AwsSync is what a sync pass does about one session's AWS credentials: a
// sealed interface over AwsSyncInstall, AwsSyncPending and AwsSyncUnavailable.
//
//sumtype:decl
type AwsSync interface{ isAwsSync() }

// AwsSyncInstall: the session should hold exactly these.
type AwsSyncInstall struct {
	Credentials core.AwsCredentials
}

// AwsSyncPending: new credentials are still being obtained. Before they
// arrive, what the session holds is reconciled against ExpectedScope, exactly
// as for Unavailable, but nothing is reported as failed: matching credentials
// stay, anything else is withdrawn.
type AwsSyncPending struct {
	ExpectedScope *ScopeExpectation
}

// AwsSyncUnavailable: they could not be obtained. Nothing is installed, and
// this step's failure is reported on its own: the session's other sync steps
// still run.
type AwsSyncUnavailable struct {
	Error string
	// ScopedRequired: the profile requires role-scoped credentials. A worker
	// may still hold the host's own credentials, installed before the role was
	// configured; unless it provably holds the scoped ones, they are withdrawn
	// rather than left in place. Static host keys never expire.
	ScopedRequired bool
	// ExpectedScope is what credentials the worker holds must have been
	// issued for to stay (until they expire): the worker records that beside
	// the secret, so this holds across a daemon restart. Anything else it
	// holds is withdrawn.
	ExpectedScope *ScopeExpectation
}

func (AwsSyncInstall) isAwsSync()     {}
func (AwsSyncPending) isAwsSync()     {}
func (AwsSyncUnavailable) isAwsSync() {}

// Removing the configured file withdraws the session copy. Only periodic sync
// interprets a missing file this way. Launch, push and checkout still require it,
// and a missing App key is a lookup failure.
func githubTokenForSync(ctx context.Context, sessionID string, github core.GithubConfig) (*string, error) {
	token, err := GithubTokenForSession(ctx, sessionID, github)
	if read, ok := errors.AsType[*os.PathError](err); ok && github.SessionTokenPath != nil && errors.Is(read, os.ErrNotExist) {
		// Only confirmed absence permits withdrawal. A link anywhere in the path may be broken.
		if present, probeErr := core.DirectoryPresent(read.Path); !present && probeErr == nil {
			return nil, nil
		}
	}
	return token, err
}

// Passes retain this immutable snapshot. Only continuously published
// sources share a FailureLog with passes from earlier publications.
type syncPublication struct {
	*core.TargetPublication
	githubFailures map[string]*core.FailureLog
}

func (c *coordinatorLoop) consumeTargets() {
	c.rejected.Mu.Lock()
	targets := c.rejected.Logins.ConsumeTargets(c.seenTargets)
	c.rejected.Mu.Unlock()
	c.publication = newSyncPublication(targets, c.publication.githubFailures)
}

func newSyncPublication(targets *core.TargetPublication, previous map[string]*core.FailureLog) syncPublication {
	failures := make(map[string]*core.FailureLog)
	for _, target := range targets.Targets() {
		source := githubLookupSource(&target)
		if source == "" || failures[source] != nil {
			continue
		}
		failure := previous[source]
		if failure == nil {
			failure = &core.FailureLog{}
		}
		failures[source] = failure
	}
	return syncPublication{targets, failures}
}

func githubLookupSource(target *core.CredentialSyncTarget) string {
	if !target.SyncGithubToken {
		return ""
	}
	if path := target.Github.SessionTokenPath; path != nil {
		return "file:" + *path
	}
	if target.Github.App != nil {
		// App coverage and permissions depend on the session's repositories.
		return "app:" + target.SessionID + ":" + target.Github.App.IdentityKey()
	}
	return "" // lookupGithubCredential reports host failures across all callers.
}

func (p syncPublication) logGithubLookup(ctx context.Context, target *core.CredentialSyncTarget, err error) {
	source := githubLookupSource(target)
	failure := p.githubFailures[source]
	if failure == nil {
		return
	}
	if err == nil {
		failure.Succeeded()
		return
	}
	level := failure.Level(err)
	slog.Log(ctx, level, "GitHub token lookup failed", "source", source, "error", err)
}

// GithubSync is the controller's GitHub token for a session, or why it could
// not be read: a sealed interface over GithubSyncKnown and
// GithubSyncUnavailable.
//
//sumtype:decl
type GithubSync interface{ isGithubSync() }

// GithubSyncKnown: the token, nil when the session has none.
type GithubSyncKnown struct{ Token *string }

// GithubSyncUnavailable: the lookup failed. The session's copy stays as it
// is, because an unreadable token is not an absent one.
type GithubSyncUnavailable struct{ Reason string }

func (GithubSyncKnown) isGithubSync()       {}
func (GithubSyncUnavailable) isGithubSync() {}

// SessionSync is what reconciling one session did: the actions its steps
// took, and the failure of each step that failed. Every step runs whether or
// not another failed.
type SessionSync struct {
	UnchangedLogin core.LoginFingerprint
	// CurrentAccessToken is the access-token hash of the profile's login as
	// this sync read it.
	CurrentAccessToken *string
	Actions            []core.CredentialSyncAction
	Failures           []core.StepFailure
	// reportsHeldLogin: the login install response arrives before the daemon
	// can publish the worker's operational observation. New workers
	// acknowledge delivery through that observation so a child cannot be held
	// on a stale view.
	reportsHeldLogin bool
	// reconciledLogin is the login this sync selected and delivered
	// (ReconcileOn's effectiveLogin), nil when it selected none. Settlement
	// of the session's delivery entry names this copy.
	reconciledLogin *CanonicalLogin
}

// ScopeExpectation is the role, role session and session policy credentials
// were issued for.
type ScopeExpectation struct {
	RoleArn         string
	RoleSessionName string
	// SessionPolicyFingerprint is the fingerprint of the effective session
	// policy (inline and managed): a narrower policy than the one the
	// credentials were issued under makes them broader than configured, so
	// they do not match.
	SessionPolicyFingerprint string
	// SourceIdentity is the `SourceIdentity` the credentials must have been
	// issued with: the role session name when `source_identity` is on,
	// nothing when it is off.
	SourceIdentity *string
}

func scopeExpectationOf(target *core.CredentialSyncTarget) *ScopeExpectation {
	if target.AwsCredentials == nil || target.AwsCredentials.Role == nil {
		return nil
	}
	role := target.AwsCredentials.Role
	roleSessionName := targets.SessionName(target.SessionID)
	expectation := &ScopeExpectation{
		RoleArn:                  role.RoleARN,
		RoleSessionName:          roleSessionName,
		SessionPolicyFingerprint: role.SessionPolicyFingerprint(),
	}
	if role.SourceIdentity {
		name := roleSessionName
		expectation.SourceIdentity = &name
	}
	return expectation
}

func (e *ScopeExpectation) matches(recorded *core.AwsCredentialScope) bool {
	return recorded.RoleArn == e.RoleArn &&
		recorded.RoleSessionName == e.RoleSessionName &&
		recorded.SessionPolicyFingerprint == e.SessionPolicyFingerprint &&
		core.ValueEqual(recorded.SourceIdentity, e.SourceIdentity) &&
		recorded.ExpiresAtEpochMillis > core.EpochMillis()
}

// passContext is what one reconcile pass shares between its sessions.
type passContext struct {
	relays       SessionRelays
	runtime      CredentialSyncRuntime
	skills       *CanonicalSkills
	slopcopLogin HostSlopcopLogin
	login        PassLogin
	profile      *ProfileLogin
	publication  syncPublication
	triggeredBy  *string
	// ownLogin is the login this pass read, set only for an
	// authentication-triggered pass.
	ownLogin *CanonicalLogin
}

// targetResult is what reconciling one session in one pass found.
type targetResult struct {
	reason       string
	loginSkipped bool
	outcome      *core.CredentialSyncOutcome
	// pulled: a fresher copy of the profile's login was pulled from the
	// session.
	pulled bool
	// clean: the session was reached and every step succeeded, whether or not
	// it has anything to report.
	clean bool
}

// joinedFailures is the failures of a session's sync steps, as one message
// for a log. A lost connection fails every step the same way, so a message is
// said once.
func joinedFailures(failures []core.StepFailure, logged ...core.SyncStep) (string, bool) {
	var unique []string
	for _, failure := range failures {
		if slices.Contains(logged, failure.Step) {
			continue
		}
		if !slices.Contains(unique, failure.Detail) {
			unique = append(unique, failure.Detail)
		}
	}
	if len(unique) == 0 {
		return "", false
	}
	return strings.Join(unique, "; "), true
}

// sessionsAreCurrent is a test hook. With no daemon owner to say which
// sessions are current, nothing is admitted. A test fixture says so for its
// process: every session is current by default under test fixtures, and a test
// sets sessionsAreCurrentNone for a session that is not (sessionsAreNotCurrent)
// or for the production shape (sessionsAreCurrentNone). Rust keeps the flag
// thread-local; the Go flag is process-wide, so a test that sets it does not
// run in parallel with others.
var sessionsAreCurrent atomic.Int32

const (
	// sessionsAreCurrentDefault: Some(true) under test fixtures, None
	// otherwise.
	sessionsAreCurrentDefault int32 = iota
	sessionsAreCurrentYes
	sessionsAreCurrentNo
	sessionsAreCurrentNone
)

// fixtureSessionsAreCurrent is Rust's `Option<bool>` for the thread-local.
func fixtureSessionsAreCurrent() *bool {
	setting := sessionsAreCurrent.Load()
	if setting == sessionsAreCurrentDefault {
		if core.TestFixturesEnabled() {
			setting = sessionsAreCurrentYes
		} else {
			setting = sessionsAreCurrentNone
		}
	}
	switch setting {
	case sessionsAreCurrentYes:
		current := true
		return &current
	case sessionsAreCurrentNo:
		current := false
		return &current
	}
	return nil
}

// targetIsCurrent is whether the session is still the one this target
// describes. A lifecycle may have completed since the dashboard published its
// target list. The daemon answers from one owner read through
// `target_admission`.
func targetIsCurrent(ctx context.Context, runtime CredentialSyncRuntime, target *core.CredentialSyncTarget) (bool, error) {
	if runtime != nil {
		return runtime.CredentialTargetIsCurrent(target)
	}
	return core.OwnerlessAdmission(fixtureSessionsAreCurrent()).IsAdmitted(), nil
}

// reconcileTarget is one session's reconciliation in one pass. reported says
// an earlier pass already recorded an outcome for it.
func reconcileTarget(ctx context.Context, pass *passContext, target *core.CredentialSyncTarget, passNumber int, reported bool) targetResult {
	// Keep the delivery result ordered with the next attempt on this session,
	// including a branch push's token refresh; the actor itself releases the
	// AWS/relay turn before handing us its result. The GitHub token is
	// resolved inside the turn (DeliverGithubToken).
	delivery, err := pass.profile.rejected.deliveries.Enter(ctx, target.SessionID)
	if err != nil {
		return targetResult{reason: err.Error(), loginSkipped: true}
	}
	defer delivery.Release()

	// A failed GitHub token lookup is that step's failure, not the session's:
	// skills and logins are independent of it.
	var logged []core.SyncStep
	var github GithubSync = GithubSyncKnown{}
	if target.SyncGithubToken {
		token, err := githubTokenForSync(ctx, target.SessionID, target.Github)
		pass.publication.logGithubLookup(ctx, target, err)
		if err != nil {
			logged = append(logged, core.SyncStepGithubToken)
			github = GithubSyncUnavailable{Reason: err.Error()}
		} else {
			github = GithubSyncKnown{Token: token}
		}
	}
	// The session whose failure asked for this pass keeps the pass's own
	// reading as refusal evidence only. It is delivered the newest login
	// (SessionCanonical.Pinned), so settlement below names the copy
	// reconciliation used, not this one.
	var pinned *CanonicalLogin
	if pass.triggeredBy != nil && *pass.triggeredBy == target.SessionID {
		pinned = pass.ownLogin
	}
	sync, err := ReconcileSession(ctx, pass.relays, target, pass.skills, github, HostLogins{
		Slopcop:    pass.slopcopLogin,
		Harness:    pass.login,
		Pinned:     pinned,
		Generation: pass.publication.PassTargetOf(target).Generation,
	}, NewJobHold(nil, pass.runtime))
	deferred := err != nil && RelayJobDeferredMarks(err)
	awaitsWorkerObservation := pass.runtime != nil && sync != nil && sync.reportsHeldLogin &&
		(sync.UnchangedLogin != nil || slices.Contains(sync.Actions, core.CredentialSyncActionPushed)) &&
		!slices.ContainsFunc(sync.Failures, func(failure core.StepFailure) bool { return failure.Step == core.SyncStepHarnessLogin })
	// The copy this attempt delivered is the one reconciliation read. Only an
	// attempt that returned no sync (it failed before reading) falls back to
	// the profile's current reading.
	var requested *string
	var requestedCopy string
	if sync != nil && sync.reconciledLogin != nil {
		requested, requestedCopy = loginFingerprints(target, sync.reconciledLogin)
	} else {
		reading, _ := pass.profile.forTarget(target)
		requested, requestedCopy = loginFingerprints(target, reading)
	}
	if !deferred && !awaitsWorkerObservation && !target.SkipsLoginFileSync && requested != nil {
		currentLogin, _ := pass.profile.forTarget(target)
		if current, currentCopy := loginFingerprints(target, currentLogin); current != nil && *current == *requested && currentCopy == requestedCopy {
			var reason string
			switch {
			case err != nil:
				reason = err.Error()
			case sync != nil:
				reason = loginDisposition(target, sync.UnchangedLogin, sync.Actions, sync.Failures)
			default:
				reason = "credential sync did not reach the session"
			}
			pass.profile.rejected.Mu.Lock()
			pass.profile.rejected.Logins.EndDelivery(pass.publication.PassTargetOf(target), requested, requestedCopy, reason)
			pass.profile.rejected.Mu.Unlock()
		}
	}
	switch {
	// Deferral is not a successful credential check: in particular it must not
	// mark an authentication-triggered login refused.
	case deferred:
		return targetResult{reason: err.Error(), loginSkipped: true}
	case err != nil:
		slog.Warn("credential synchronization failed for relay session",
			"session_id", target.SessionID, "profile_id", target.ProfileID, "pass", passNumber+1, "error", err.Error())
		failure := err.Error()
		return targetResult{
			reason:       failure,
			loginSkipped: true,
			outcome: &core.CredentialSyncOutcome{
				SessionID:    target.SessionID,
				Failure:      &failure,
				Actions:      []core.CredentialSyncAction{},
				StepFailures: []core.StepFailure{},
			},
		}
	case sync == nil:
		// A login sync that reached nothing carries a reason (a deferral);
		// this is not a check either.
		return targetResult{reason: "credential sync did not reach the session", loginSkipped: true}
	case len(sync.Actions) == 0 && len(sync.Failures) == 0 &&
		(pass.triggeredBy == nil || *pass.triggeredBy != target.SessionID || reported):
		return targetResult{
			reason:       loginDisposition(target, sync.UnchangedLogin, sync.Actions, sync.Failures),
			loginSkipped: true,
			clean:        true,
		}
	}
	if failure, ok := joinedFailures(sync.Failures, logged...); ok {
		slog.Warn("credential synchronization step failed for relay session",
			"session_id", target.SessionID, "profile_id", target.ProfileID, "pass", passNumber+1, "error", failure)
	}
	return targetResult{
		reason: loginDisposition(target, sync.UnchangedLogin, sync.Actions, sync.Failures),
		loginSkipped: !slices.ContainsFunc(sync.Actions, func(action core.CredentialSyncAction) bool {
			return action == core.CredentialSyncActionPushed || action == core.CredentialSyncActionPulled
		}),
		pulled: slices.Contains(sync.Actions, core.CredentialSyncActionPulled),
		clean:  len(sync.Failures) == 0,
		outcome: &core.CredentialSyncOutcome{
			SessionID:          target.SessionID,
			UnchangedLogin:     sync.UnchangedLogin,
			CurrentAccessToken: sync.CurrentAccessToken,
			Actions:            sync.Actions,
			StepFailures:       sync.Failures,
		},
	}
}

const notALoginTarget = "not an eligible login target: shares the profile login or uses another authentication scheme"

func loginDisposition(target *core.CredentialSyncTarget, unchangedLogin core.LoginFingerprint, actions []core.CredentialSyncAction, failures []core.StepFailure) string {
	if index := slices.IndexFunc(failures, func(failure core.StepFailure) bool { return failure.Step == core.SyncStepHarnessLogin }); index >= 0 {
		return "login sync failed: " + failures[index].Detail
	}
	switch {
	case slices.Contains(actions, core.CredentialSyncActionPulled):
		return "pulled the session's fresher login"
	case slices.Contains(actions, core.CredentialSyncActionPushed):
		return "pushed the current profile login"
	case target.SkipsLoginFileSync:
		return notALoginTarget
	case unchangedLogin != nil:
		return "session already holds the current login"
	}
	return "no eligible credential transfer for the reported copies"
}

// AwsCycleOptions is what distinguishes one AWS cycle from another: one
// session's AWS cycle mints or exports (or takes from the cache), then
// installs on the session's own connection, or withdraws what must not stay.
type AwsCycleOptions struct {
	// Installing is the renewal's install lock, held by the install job.
	Installing *SessionTurn
	// ForceNew drops the cached credentials first: the session's were perhaps
	// refused.
	ForceNew bool
	// Interim is where to report, before the cycle ends, that credentials
	// were withdrawn while the replacement is pending.
	Interim               *async.Unbounded[core.CredentialSyncResult]
	StaticRefreshInterval time.Duration
}

func DefaultAwsCycleOptions() AwsCycleOptions {
	return AwsCycleOptions{StaticRefreshInterval: core.SyncInterval}
}

// AwsCycle runs one session's AWS cycle; the string is the session id the
// cycle ran for.
func AwsCycle(ctx context.Context, access *SessionAccess, target *core.CredentialSyncTarget, options AwsCycleOptions) (string, async.Result[*SessionSync]) {
	installing := options.Installing
	// The install lock belongs to the job that takes it; every other exit
	// releases it here.
	defer func() {
		if installing != nil {
			installing.Release()
		}
	}()
	sessionID := target.SessionID
	// A session that is gone, or replaced, is not given credentials. This is
	// checked before the mint: an AssumeRole call can take seconds.
	current, err := targetIsCurrent(ctx, access.Runtime, target)
	if err != nil {
		return sessionID, async.Result[*SessionSync]{Err: err}
	}
	if !current {
		return sessionID, async.Result[*SessionSync]{}
	}
	source := target.AwsCredentials
	if source == nil {
		return sessionID, async.Result[*SessionSync]{}
	}
	var withdrawn []core.CredentialSyncAction
	if source.Role != nil {
		// A role is configured for the profile, so nothing the session holds
		// may outlast it unless it matches the role: unscoped credentials, or
		// ones for another role or policy, are withdrawn. That depends on the
		// role, the policy and the installed secret alone, never on the
		// profile name or on whether the profile still authenticates with the
		// AWS credential chain (which decides only whether credentials are
		// minted), so it comes first and nothing later in the cycle can stop
		// it. Matching credentials stay until the replacement arrives; a
		// session with obsolete credentials goes without until then, which is
		// the fail-closed choice.
		reconcile := SyncWorkAws{Aws: AwsSyncPending{ExpectedScope: scopeExpectationOf(target)}}
		if !source.Mints {
			turn := installing
			installing = nil
			result, err := awsJob(ctx, access, target, turn, reconcile)
			return sessionID, async.Result[*SessionSync]{Value: result, Err: err}
		}
		held, err := awsJob(ctx, access, target, nil, reconcile)
		if err != nil {
			return sessionID, async.Result[*SessionSync]{Err: err}
		}
		// Not reached this cycle: the next one tries again.
		if held == nil {
			return sessionID, async.Result[*SessionSync]{}
		}
		// What the withdrawal did is said now, not when the cycle ends: the
		// mint may take as long as it takes. Said once: with a sink the final
		// result does not carry it again.
		if len(held.Actions) > 0 || len(held.Failures) > 0 {
			failures := slices.Clone(held.Failures)
			if len(held.Actions) > 0 {
				failures = append(failures, core.StepFailure{
					Step:   core.SyncStepAws,
					Detail: "AWS credentials: the session's previous credentials did not match this profile's role and were withdrawn; it has none until new role-scoped ones are installed",
				})
			}
			if options.Interim != nil {
				_ = options.Interim.Send(core.CredentialSyncResult{
					ProfileID: target.ProfileID,
					Partial:   true,
					Outcomes: []core.CredentialSyncOutcome{{
						SessionID:    sessionID,
						Actions:      slices.Clone(held.Actions),
						StepFailures: failures,
					}},
				})
			} else {
				withdrawn = slices.Clone(held.Actions)
			}
		}
	}
	mint, stopsWithTheTask := startAwsMint(ctx, target, source, options.ForceNew, options.StaticRefreshInterval)
	defer stopsWithTheTask.Cancel()
	var aws AwsSync
	minted, err := mint.Join(ctx)
	if err == nil {
		err = minted.Err
	} else {
		err = fmt.Errorf("AWS credential task stopped: %w", err)
	}
	if err == nil {
		aws = AwsSyncInstall{Credentials: minted.Value}
	} else {
		aws = AwsSyncUnavailable{
			Error:          err.Error(),
			ScopedRequired: source.Role != nil,
			ExpectedScope:  scopeExpectationOf(target),
		}
	}
	turn := installing
	installing = nil
	result, err := awsJob(ctx, access, target, turn, SyncWorkAws{Aws: aws})
	if err == nil && result != nil {
		result.Actions = append(withdrawn, result.Actions...)
	}
	return sessionID, async.Result[*SessionSync]{Value: result, Err: err}
}

// awsJob is one AWS job on the session.
func awsJob(ctx context.Context, access *SessionAccess, target *core.CredentialSyncTarget, installing *SessionTurn, work SyncWork) (*SessionSync, error) {
	hold := NewJobHold(installing, access.Runtime)
	result, err := RunOnSession(ctx, access.Relays, target, work, hold)
	if err != nil && RelayJobDeferredMarks(err) {
		return nil, nil
	}
	return result, err
}

// RenewalEnv is what a session's renewal task needs, shared by all of them.
type RenewalEnv struct {
	Relays  SessionRelays
	Runtime CredentialSyncRuntime
	// Installs orders one session's renewals, so a replaced task's cycle
	// finishes before its successor's begins.
	Installs *SessionSteps
	Results  *async.Unbounded[core.CredentialSyncResult]
	// Retry is how long after a cycle that did not complete cleanly the next
	// is tried.
	Retry time.Duration
}

func (e *RenewalEnv) Access() *SessionAccess {
	return &SessionAccess{Relays: e.Relays, Runtime: e.Runtime}
}

// RenewalWake is a request to renew a session's credentials now, with new
// ones, and to answer with the cycle's outcome.
type RenewalWake struct {
	Reply *async.OneshotSender[core.CredentialSyncOutcome]
}

type renewalTask struct {
	target core.CredentialSyncTarget
	handle *core.JoinHandle[struct{}]
	cancel context.CancelFunc
	wakes  *async.Unbounded[RenewalWake]
}

// RenewalTasks is one renewal task per session with managed AWS credentials,
// started as the published targets change. A session's AWS credentials are
// renewed on their own schedule, at half their lifetime, by a task that is not
// part of any profile pass: a stalled session holds its own renewal and
// nothing else. The coordinator task owns it.
type RenewalTasks struct {
	tasks map[string]*renewalTask
}

func (t *RenewalTasks) Sync(ctx context.Context, published []core.CredentialSyncTarget, env *RenewalEnv) {
	wanted := map[string]*core.CredentialSyncTarget{}
	for index := range published {
		if published[index].AwsCredentials != nil {
			wanted[published[index].SessionID] = &published[index]
		}
	}
	if t.tasks == nil {
		t.tasks = map[string]*renewalTask{}
	}
	// A session that went away, or whose target changed (a role edit, a new
	// worker), has its task replaced; the rest are left alone.
	for sessionID, task := range t.tasks {
		if target, keep := wanted[sessionID]; !keep || !core.ValueEqual(*target, task.target) {
			task.cancel()
			delete(t.tasks, sessionID)
		}
	}
	// A task that has ended on its own (it panicked, or it stopped) is noticed
	// at every sync, reported as the session's failure, and started again
	// below; the sync interval paces the restarts.
	var ended []string
	for sessionID, task := range t.tasks {
		select {
		case <-task.handle.Done():
			ended = append(ended, sessionID)
		default:
		}
	}
	sort.Strings(ended)
	for _, sessionID := range ended {
		task := t.tasks[sessionID]
		delete(t.tasks, sessionID)
		// It has finished, so joining it does not wait.
		how := "it stopped"
		if _, err := task.handle.Join(ctx); err != nil {
			how = err.Error()
		}
		slog.Warn("a credential renewal task ended", "reason", how, "session_id", sessionID)
		sent := env.Results.Send(core.CredentialSyncResult{
			ProfileID: task.target.ProfileID,
			Partial:   true,
			Outcomes: []core.CredentialSyncOutcome{{
				SessionID: sessionID,
				Actions:   []core.CredentialSyncAction{},
				StepFailures: []core.StepFailure{{
					Step:   core.SyncStepAws,
					Detail: fmt.Sprintf("AWS credentials: the session's renewal task stopped (%s) and is being restarted", how),
				}},
			}},
		})
		if sent != nil {
			slog.Debug("credential sync result receiver was already closed", "session_id", sessionID)
		}
	}
	ids := make([]string, 0, len(wanted))
	for sessionID := range wanted {
		ids = append(ids, sessionID)
	}
	sort.Strings(ids)
	for _, sessionID := range ids {
		if _, running := t.tasks[sessionID]; running {
			continue
		}
		target := *wanted[sessionID]
		wakes := async.NewUnbounded[RenewalWake]()
		taskCtx, cancel := context.WithCancel(ctx)
		handle := core.Spawn(func() struct{} {
			RenewSessionAws(taskCtx, *env, target, wakes)
			return struct{}{}
		})
		t.tasks[sessionID] = &renewalTask{target: target, handle: handle, cancel: cancel, wakes: wakes}
	}
}

// Wake asks the session's renewal task to renew now with new credentials. The
// answer is its cycle's outcome; nil when the session has no task.
func (t *RenewalTasks) Wake(sessionID string) *async.OneshotReceiver[core.CredentialSyncOutcome] {
	task, ok := t.tasks[sessionID]
	if !ok {
		return nil
	}
	reply, answer := async.NewOneshot[core.CredentialSyncOutcome]()
	// A task that has ended no longer reads its wakes. The message, and the
	// reply in it, is dropped, so the answer reports the renewal's outcome as
	// unknown, and the next sync restarts the task.
	if err := task.wakes.Send(RenewalWake{Reply: reply}); err != nil {
		reply.Drop()
		slog.Warn("a credential renewal task is not listening", "session_id", sessionID)
	}
	return answer
}

// Close is Rust's Drop: it aborts every renewal task.
func (t *RenewalTasks) Close() {
	for _, task := range t.tasks {
		task.cancel()
	}
}

// RenewSessionAws keeps one session's AWS credentials renewed until ctx
// ends. Each cycle takes the session's install lock first, which orders it
// after any cycle of a replaced task still queued or running, and ends on any
// path by releasing it. A wake renews now, with new credentials, and answers
// with the cycle's outcome.
func RenewSessionAws(ctx context.Context, env RenewalEnv, target core.CredentialSyncTarget, wakes *async.Unbounded[RenewalWake]) {
	// Every trigger waiting for a cycle's outcome: a second wake does not
	// replace the first one's reply.
	var pending []*async.OneshotSender[core.CredentialSyncOutcome]
	// However the task ends, nothing sent to it stays unanswered: a reply
	// dropped unsent tells whoever awaits it that the renewal stopped.
	defer func() {
		wakes.Close()
		for {
			wake, ok, _ := wakes.TryRecv()
			if !ok {
				break
			}
			wake.Reply.Drop()
		}
		for _, reply := range pending {
			reply.Drop()
		}
	}()
	// Cycles in a row that reached the session and failed. A deferred cycle
	// (the actor was busy) is neither a failure nor a success.
	var failuresInARow uint32
	source := target.AwsCredentials
	retryLimit := env.Retry
	if source != nil && source.Role != nil {
		retryLimit = max(targets.CredentialHalfLife(source.Role), env.Retry)
	}
	for {
		delay := env.Retry
		// Triggers that arrived while the last cycle ran are answered by this
		// one, which is forced.
		for {
			wake, ok, _ := wakes.TryRecv()
			if !ok {
				break
			}
			pending = append(pending, wake.Reply)
		}
		installing, err := env.Installs.Enter(ctx, target.SessionID)
		if err != nil {
			return
		}
		_, result := AwsCycle(ctx, env.Access(), &target, AwsCycleOptions{
			Installing:            installing,
			ForceNew:              len(pending) > 0,
			Interim:               env.Results,
			StaticRefreshInterval: env.Retry,
		})
		if ctx.Err() != nil {
			return
		}
		completed := result.Err == nil && result.Value != nil && len(result.Value.Failures) == 0
		// A cycle that reached the session has checked its AWS credentials,
		// whatever it found: clean or failed, its outcome is reported, and the
		// notices decide what that ends. A deferred cycle checked nothing and
		// says nothing.
		checked := result.Err != nil || result.Value != nil
		if completed {
			failuresInARow = 0
		} else if checked {
			if failuresInARow < ^uint32(0) {
				failuresInARow++
			}
			var remaining *time.Duration
			if source != nil {
				if left, ok := targets.AwsCredentialCacheShared().RemainingValidity(target.SessionID, source); ok {
					remaining = &left
				}
			}
			delay = RetryDelay(env.Retry, failuresInARow-1, retryLimit, remaining)
		}
		outcomes := map[string]*core.CredentialSyncOutcome{}
		mergeAwsCycle(outcomes, target.SessionID, result)
		report := outcomes[target.SessionID]
		if report == nil && checked {
			report = &core.CredentialSyncOutcome{
				SessionID:    target.SessionID,
				Actions:      []core.CredentialSyncAction{},
				StepFailures: []core.StepFailure{},
			}
		}
		// The triggers that woke this cycle each receive its full outcome. The
		// task still reports what the cycle checked, without the actions the
		// triggers' results now carry. A deferred cycle (the actor was busy)
		// answers none of them: the next cycle, still forced, does.
		if checked && report != nil {
			answered := false
			for _, reply := range pending {
				full := *report
				full.Actions = slices.Clone(report.Actions)
				full.StepFailures = slices.Clone(report.StepFailures)
				answered = reply.Send(full) || answered
			}
			pending = nil
			if answered {
				kept := *report
				kept.Actions = []core.CredentialSyncAction{}
				report = &kept
			}
		}
		if report != nil {
			if err := env.Results.Send(core.CredentialSyncResult{
				ProfileID: target.ProfileID,
				Partial:   true,
				Outcomes:  []core.CredentialSyncOutcome{*report},
			}); err != nil {
				return
			}
		}
		if completed && source != nil {
			if until, ok := targets.AwsCredentialCacheShared().RenewIn(target.SessionID, source); ok {
				delay = until
			}
		}
		// Waits out the delay, unless a trigger asks for a fresh attempt now.
		waitCtx, stopWaiting := context.WithCancel(ctx)
		timer := time.AfterFunc(delay, stopWaiting)
		next, woken := wakes.Recv(waitCtx)
		timer.Stop()
		stopWaiting()
		if ctx.Err() != nil {
			return
		}
		if woken {
			// A trigger asks for a fresh attempt now, and starts the delays
			// over.
			failuresInARow = 0
			pending = append(pending, next.Reply)
		}
	}
}

// RetryDelay is how long to wait before the next attempt after the
// failures-th consecutive failure (counting from zero): the backoff, and while
// the current credentials are still valid no more than half the time they
// have left (but never less than base). Attempts then come closer as the
// expiry nears, so the last one lands before it; the limit is the expiry
// itself. Once the credentials have expired (remaining is nil) the backoff
// stands: an authentication failure, which wakes the renewal, is how a session
// that has recovered renews promptly.
func RetryDelay(base time.Duration, failures uint32, limit time.Duration, remaining *time.Duration) time.Duration {
	delay := backoff(base, failures, limit)
	if remaining == nil {
		return delay
	}
	return min(delay, max(*remaining/2, base))
}

// backoff is how long to wait after the failures-th consecutive failure
// (counting from zero): base doubled each time, up to limit.
func backoff(base time.Duration, failures uint32, limit time.Duration) time.Duration {
	// 2^min(failures, 31), saturating.
	factor := time.Duration(1) << min(failures, 31)
	delay := base * factor
	if base != 0 && delay/factor != base {
		delay = time.Duration(1<<63 - 1)
	}
	return min(delay, max(limit, base))
}

// startAwsMint: the mint is owned by the task that awaits it: the returned
// guard, cancelled with that task, terminates the AWS helper's process group
// through the shared executor's cancellation, and only then does the cache
// entry's lock (held across the subprocess) come free. A superseded task's
// stuck helper therefore cannot keep its replacement waiting.
func startAwsMint(ctx context.Context, target *core.CredentialSyncTarget, source *core.AwsCredentialSource, forceNew bool, staticRefreshInterval time.Duration) (*core.JoinHandle[async.Result[core.AwsCredentials]], *core.ProcessCancellationGuard) {
	sourceCopy := *source
	sessionID := target.SessionID
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool))
	stopsWithTheTask := executor.CancelOnDrop()
	mint := core.SpawnBlockingIn(ctx, func() async.Result[core.AwsCredentials] {
		cache := targets.AwsCredentialCacheShared()
		if forceNew {
			cache.Forget(sessionID, &sourceCopy)
		}
		credentials, err := cache.CredentialsFor(sessionID, &sourceCopy, executor, staticRefreshInterval)
		return async.Result[core.AwsCredentials]{Value: credentials, Err: err}
	})
	return mint, stopsWithTheTask
}

// CanonicalSessionSkills is the skills tree this session should converge to:
// the profile's own skills plus Mjolnir's managed skills, exactly as launch
// staging writes them into the session's staged home, collected for the
// archive format the session's worker reads.
func CanonicalSessionSkills(target *core.CredentialSyncTarget, format core.SkillsArchiveFormat) (core.SkillsArchive, error) {
	sources := target.SkillSources.ForProfile(target.ProfileHome)
	archive, err := core.SessionSkillsFromSources(target.Harness, sources, format, target.SkillsScope)
	if err != nil {
		return core.SkillsArchive{}, fmt.Errorf("collect canonical skills for profile %s from %s: %w",
			target.ProfileID, sources.Describe(target.Harness), err)
	}
	return archive, nil
}

type skillsCacheKey struct {
	kind                     core.HarnessKind
	profile, shared, harness string
	hasShared, hasHarness    bool
}

// CanonicalSkillsCache belongs to one coordinator. Never hold the lock
// across filesystem work for independent profiles.
type CanonicalSkillsCache struct {
	mu        sync.Mutex
	live      map[skillsCacheKey]bool
	snapshots map[skillsCacheKey][2]*canonicalFormatSnapshot
}

func skillsCacheKeyFor(t *core.CredentialSyncTarget) skillsCacheKey {
	key := skillsCacheKey{kind: t.Harness, profile: t.ProfileHome}
	if p := t.SkillSources.SharedDir; p != nil {
		key.shared, key.hasShared = *p, true
	}
	if p := t.SkillSources.HarnessHome; p != nil {
		key.harness, key.hasHarness = *p, true
	}
	return key
}

func (c *CanonicalSkillsCache) retainTargets(targets []core.CredentialSyncTarget) {
	live := make(map[skillsCacheKey]bool, len(targets))
	for i := range targets {
		live[skillsCacheKeyFor(&targets[i])] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.live = live
	for key := range c.snapshots {
		if !live[key] {
			delete(c.snapshots, key)
		}
	}
}

func (c *CanonicalSkillsCache) collect(t *core.CredentialSyncTarget) *CanonicalSkills {
	sources := t.SkillSources.ForProfile(t.ProfileHome)
	key := skillsCacheKeyFor(t)
	var result CanonicalSkills
	for _, format := range []core.SkillsArchiveFormat{core.SkillsArchiveFormatPlain, core.SkillsArchiveFormatGzip} {
		if c != nil {
			c.mu.Lock()
			prior := c.snapshots[key][format]
			c.mu.Unlock()
			if prior != nil {
				if probe, err := core.ProbeSkillFilesDigest(t.Harness, sources, format); err == nil && probe == prior.digest {
					result.formats[format] = prior
					continue
				}
			}
		}
		fresh, cacheable := buildCanonicalFormatSnapshot(t, sources, format)
		result.formats[format] = fresh
		if c != nil {
			c.store(key, format, fresh, cacheable)
		}
	}
	return &result
}

func (c *CanonicalSkillsCache) store(key skillsCacheKey, format core.SkillsArchiveFormat, fresh *canonicalFormatSnapshot, cacheable bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A pass can finish after its last target has left.
	if c.live != nil && !c.live[key] {
		return
	}
	entry := c.snapshots[key]
	if !cacheable {
		fresh = nil
	}
	entry[format] = fresh
	if entry == [2]*canonicalFormatSnapshot{} {
		delete(c.snapshots, key)
		return
	}
	if c.snapshots == nil {
		c.snapshots = make(map[skillsCacheKey][2]*canonicalFormatSnapshot)
	}
	c.snapshots[key] = entry
}

// CanonicalSkills is immutable when published to the session actors.
type CanonicalSkills struct {
	formats [2]*canonicalFormatSnapshot
	failure error
}

type canonicalFormatSnapshot struct {
	digest [32]byte
	scopes [2]canonicalScopeSlot
}

type canonicalScopeSlot struct {
	archive core.SkillsArchive
	state   core.SkillsSyncState
	err     error
}

func buildCanonicalFormatSnapshot(t *core.CredentialSyncTarget, sources core.SkillSources, format core.SkillsArchiveFormat) (*canonicalFormatSnapshot, bool) {
	files, digest, cacheable, walkErr := core.CollectSessionSkillFilesWithDigest(t.Harness, sources, format)
	snapshot := &canonicalFormatSnapshot{digest: digest}
	for _, scope := range []core.SkillsScope{core.SkillsScopeLocalhost, core.SkillsScopeIsolated} {
		slot := &snapshot.scopes[scope]
		err := walkErr
		if err == nil {
			archive, scopeErr := files.ForSession(t.Harness, scope, format)
			if scopeErr == nil {
				slot.archive = archive
				slot.state = archive.State()
				continue
			}
			err = scopeErr
		}
		slot.err = fmt.Errorf("collect canonical skills for profile %s from %s: %w", t.ProfileID, sources.Describe(t.Harness), err)
	}
	return snapshot, cacheable
}

func CollectCanonicalSkills(t *core.CredentialSyncTarget) *CanonicalSkills {
	return (*CanonicalSkillsCache)(nil).collect(t)
}

func failedCanonicalSkills(reason string) *CanonicalSkills {
	return &CanonicalSkills{failure: errors.New(reason)}
}

func (s *CanonicalSkills) scoped(format core.SkillsArchiveFormat, scope core.SkillsScope) (*canonicalScopeSlot, error) {
	if s.failure != nil {
		return nil, s.failure
	}
	slot := &s.formats[format].scopes[scope]
	return slot, slot.err
}

func (s *CanonicalSkills) forFormat(format core.SkillsArchiveFormat, scope core.SkillsScope) (*core.SkillsArchive, error) {
	slot, err := s.scoped(format, scope)
	if err != nil {
		return nil, err
	}
	return &slot.archive, nil
}

// CanonicalLogin is the profile's login as the controller holds it.
type CanonicalLogin struct {
	profileHome string
	harness     core.HarnessKind
	// Access is how the controller reads and writes it.
	Access     *LoginAccess
	Credential core.CredentialSnapshot
	Bytes      []byte
	// readUnderLock: read while holding the native login lock, so no renewal
	// was in progress: only such a reading can say whether a rejected token
	// was the profile's current one.
	readUnderLock bool
}

// LoginAccess is how the controller reads and writes a profile's login: its
// store (`HarnessKind.LoginStore`) and the bounded `security` tool a macOS
// login needs.
type LoginAccess struct {
	store    core.HarnessLoginStore
	security core.CommandExecutor
	// lockMarker is the credential file whose directory carries the locks a
	// Keychain write takes, when not Claude Code's own `~/.claude` (tests).
	lockMarker *string
}

func NewLoginAccess(store core.HarnessLoginStore, security core.CommandExecutor) *LoginAccess {
	return &LoginAccess{store: store, security: security}
}

// boundedLoginAccess is the daemon's `security` lookup, bounded because it
// can wait on a Keychain prompt.
func boundedLoginAccess(store core.HarnessLoginStore) *LoginAccess {
	return NewLoginAccess(store, core.NewBoundedProcessExecutor(accounts.KeychainReadTimeout))
}

func fileLoginAccess(marker string) *LoginAccess {
	return boundedLoginAccess(core.HarnessLoginStoreFile{Marker: marker})
}

// read is the login as it is now: a file, or the Keychain item. Blocking.
func (a *LoginAccess) read(kind core.HarnessKind) (core.CredentialSnapshot, []byte, error) {
	switch store := a.store.(type) {
	case core.HarnessLoginStoreFile:
		return core.ReadCredentialFile(kind, store.Marker)
	default:
		// A locked Keychain is an error here: treating it as "no login" would
		// let the sync act on a login that merely could not be read.
		login, err := accounts.ReadClaudeKeychainLogin(a.security)
		if err != nil {
			return core.CredentialSnapshot{}, nil, err
		}
		switch login := login.(type) {
		case accounts.KeychainLoginPresent:
			return core.CredentialSnapshotOf(kind, login.Login), login.Login, nil
		case accounts.KeychainLoginMissing:
			return core.CredentialSnapshotAbsent(), []byte{}, nil
		case accounts.KeychainLoginUnreadable:
			return core.CredentialSnapshot{}, nil, fmt.Errorf("the macOS Keychain could not be read (security exited with status %d)", login.Status)
		}
		return core.CredentialSnapshot{}, nil, errors.New("the macOS Keychain login is of an unknown kind")
	}
}

// readBlocking is read off the caller's goroutine.
func (a *LoginAccess) readBlocking(ctx context.Context, kind core.HarnessKind) (core.CredentialSnapshot, []byte, error) {
	type reading struct {
		snapshot core.CredentialSnapshot
		bytes    []byte
		err      error
	}
	read, err := core.SpawnBlockingIn(ctx, func() reading {
		snapshot, bytes, err := a.read(kind)
		return reading{snapshot: snapshot, bytes: bytes, err: err}
	}).Join(ctx)
	if err != nil {
		return core.CredentialSnapshot{}, nil, fmt.Errorf("read profile credentials task stopped: %w", err)
	}
	return read.snapshot, read.bytes, read.err
}

// installIfNewer adopts a session's fresher login as the profile's: into its
// file, or on a Mac into the Keychain. See `core.InstallCredentialsIfNewer`,
// and `accounts.InstallKeychainLoginIfNewer` for the Keychain.
func (a *LoginAccess) installIfNewer(ctx context.Context, kind core.HarnessKind, data []byte) (core.CredentialInstall, error) {
	switch store := a.store.(type) {
	case core.HarnessLoginStoreFile:
		return core.InstallCredentialsIfNewer(ctx, kind, store.Marker, data)
	default:
		var lockMarker string
		if a.lockMarker != nil {
			lockMarker = *a.lockMarker
		} else {
			marker, err := a.store.LockMarker()
			if err != nil {
				return core.CredentialInstall{}, err
			}
			lockMarker = marker
		}
		return accounts.InstallKeychainLoginIfNewer(ctx, lockMarker, a.security, data)
	}
}

// HostLogins are the host's logins a pass reads once for all of a profile's
// sessions.
type HostLogins struct {
	Slopcop HostSlopcopLogin
	Harness PassLogin
	// Pinned: see SessionCanonical.Pinned.
	Pinned *CanonicalLogin
	// Generation is the generation of the session's target in the publication
	// the pass took it from.
	Generation uint64
}

// PassLogin is where a pass finds the profile's login. Decided once per pass,
// from `HarnessKind.LoginStore`, so every session of the profile agrees on
// it: a sealed interface over PassLoginShared and PassLoginPerSession. (The
// Keychain variant exists in tests only; it is a passLoginReader.)
//
//sumtype:decl
type PassLogin interface{ isPassLogin() }

// PassLoginShared: one login for the whole profile.
type PassLoginShared struct{ Profile *ProfileLogin }

// PassLoginPerSession: each session keeps its own login.
type PassLoginPerSession struct{}

func (PassLoginShared) isPassLogin()     {}
func (PassLoginPerSession) isPassLogin() {}

// passLoginReader is a PassLogin that reads the profile's login itself: the
// test-only Keychain variant, which reads the macOS Keychain once for the
// whole pass.
//
//sumtype:decl
type passLoginReader interface {
	PassLogin
	readLogin(target *core.CredentialSyncTarget) (*CanonicalLogin, error)
}

// CurrentClaudeAccessToken is the hash of the access token in the profile's
// Claude login as its store holds it now, or nil when a session on target
// does not sign in with the profile's Claude login or the profile holds none.
// A login that cannot be read (an I/O failure, a locked Keychain) is the
// error, not nil. This is the answer to "is the token that failed still
// current?" for every consumer that is not itself a sync pass (#1547).
//
// A plain read, without the native login lock: only a sync pass, which reads
// under the lock, creates a refusal. This only re-checks whether the login has
// changed since, so during a renewal it can lag but never invent one.
func CurrentClaudeAccessToken(ctx context.Context, profile *core.HarnessProfile, target core.SshHostOs) (*string, error) {
	if profile.Kind != core.HarnessKindClaude ||
		!core.CopiedLoginCustody(profile.Kind, core.LoginSchemeOf(profile.AuthSchemeAt(nil, core.ProfileOnlySite(target)))).HoldsPullableCopy() {
		return nil, nil
	}
	fingerprint, _, found, err := StoredRecoveryAccessToken(ctx, profile)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	return &fingerprint, nil
}

// StoredRecoveryAccessToken is the hash of the access token in the profile's
// stored login as its store holds it now (the same read, without the native
// login lock, as CurrentClaudeAccessToken), for a harness whose session copies
// omit the refresh token (Claude, Codex ChatGPT). found is false when the
// profile holds no login or none with an access token: a signed-out store, or
// a Codex API-key file, which core.LoginIdentity names by its file and a
// recovery cannot use. An unreadable store (an I/O failure, a locked
// Keychain, a stopped task) is the error, so a caller can tell it from
// absence. expiresAtMs is the login's expiry from the same bytes, nil when it
// names none.
func StoredRecoveryAccessToken(ctx context.Context, profile *core.HarnessProfile) (fingerprint string, expiresAtMs *int64, found bool, err error) {
	store := profile.Kind.LoginStore(core.HarnessHostCurrent(), profile.Home)
	_, bytes, err := boundedLoginAccess(store).readBlocking(ctx, profile.Kind)
	if err != nil {
		return "", nil, false, err
	}
	token, found := core.LoginIdentity(profile.Kind, bytes).(core.LoginFingerprintAccessToken)
	if !found {
		return "", nil, false, nil
	}
	if expiry, ok := core.CredentialExpiry(profile.Kind, bytes); ok {
		expiresAtMs = &expiry
	}
	return token.Value, expiresAtMs, true, nil
}

// ProfileLogin serializes reads and adoption of the single profile login.
// Session relay calls never hold this lock: an unreachable worker cannot hold
// up a new canonical decision or delivery to a different worker.
type ProfileLogin struct {
	// decide is held across the file or Keychain read and the adoption: a
	// one-slot semaphore, so a waiter can give up with its context.
	decide chan struct{}
	// current is the last reading: nil before the first.
	current  *async.WatchSender[*async.Result[*CanonicalLogin]]
	rejected *DeliveryRegistry
	events   *async.Unbounded[PassEvent]
	// active counts the passes running with this owner: the coordinator keeps
	// an owner that one still uses.
	active atomic.Int32
}

// NewProfileLogin makes a profile's login owner. events is where it reports
// a pull (nil: nowhere).
func NewProfileLogin(events *async.Unbounded[PassEvent], rejected *DeliveryRegistry) *ProfileLogin {
	current, _ := async.NewWatch[*async.Result[*CanonicalLogin]](nil)
	return &ProfileLogin{
		decide:   make(chan struct{}, 1),
		current:  current,
		rejected: rejected,
		events:   events,
	}
}

// lockDecision waits for the right to decide; the returned function gives it
// up.
func (p *ProfileLogin) lockDecision(ctx context.Context) (func(), error) {
	select {
	case p.decide <- struct{}{}:
		return func() { <-p.decide }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Refresh reads the profile's login and publishes it. Returns whether it
// changed, and the reading this call published, so the pass that took it can
// keep using that very reading however many other passes publish after it.
func (p *ProfileLogin) Refresh(ctx context.Context, runtime CredentialSyncRuntime, target *core.CredentialSyncTarget, underLock bool) (bool, *CanonicalLogin) {
	unlock, err := p.lockDecision(ctx)
	if err != nil {
		return false, nil
	}
	defer unlock()
	before, beforeErr := p.forTarget(target)
	login, loginErr := p.read(ctx, target, underLock)
	if runtime != nil && !runtime.CredentialProfileSourceIsCurrent(target) {
		return false, nil
	}
	changed := false
	switch {
	case beforeErr != nil:
		// No earlier reading to differ from.
	case loginErr != nil:
		changed = true
	default:
		changed = !before.Credential.Equal(login.Credential)
	}
	var published *CanonicalLogin
	if loginErr == nil {
		published = login
	}
	p.current.SendReplace(&async.Result[*CanonicalLogin]{Value: login, Err: loginErr})
	return changed && beforeErr == nil, published
}

// read is the profile's login for this pass, read once: the pass delivers it
// and judges an authentication failure against it, so the two cannot see
// different logins. A pass that follows an authentication failure
// (underLock) reads a Claude login under the native lock, which waits for a
// renewal in progress. If the lock cannot be taken in time the login is read
// plainly (a worker keeps the newer login, so delivering it is safe) and the
// reading is not marked as taken under the lock.
func (p *ProfileLogin) read(ctx context.Context, target *core.CredentialSyncTarget, underLock bool) (*CanonicalLogin, error) {
	plain := func(target core.CredentialSyncTarget) (*CanonicalLogin, error) {
		type reading struct {
			login *CanonicalLogin
			err   error
		}
		read, err := core.SpawnBlockingIn(ctx, func() reading {
			login, err := readCanonicalLogin(&target, PassLoginPerSession{})
			return reading{login: login, err: err}
		}).Join(ctx)
		if err != nil {
			return nil, fmt.Errorf("profile login reader stopped: %w", err)
		}
		return read.login, read.err
	}
	if underLock && target.Harness == core.HarnessKindClaude && !target.SkipsLoginFileSync {
		store := target.Harness.LoginStore(core.HarnessHostCurrent(), target.ProfileHome)
		lockedTarget := *target
		type reading struct {
			login *CanonicalLogin
			err   error
		}
		if read, locked := core.ReadLoginUnderNativeLock(ctx, target.Harness, &store, core.ClaudeRefreshLockWait, func() reading {
			login, err := readCanonicalLogin(&lockedTarget, PassLoginPerSession{})
			return reading{login: login, err: err}
		}); locked {
			if read.err != nil {
				return nil, read.err
			}
			marked := *read.login
			marked.readUnderLock = true
			return &marked, nil
		}
	}
	return plain(*target)
}

func (p *ProfileLogin) forTarget(target *core.CredentialSyncTarget) (*CanonicalLogin, error) {
	current := p.current.Borrow()
	if current == nil {
		return nil, errors.New("profile login has not been read")
	}
	if current.Err != nil {
		return nil, errors.New(current.Err.Error())
	}
	login := current.Value
	if login.profileHome != target.ProfileHome || login.harness != target.Harness {
		return nil, errors.New("profile login location changed")
	}
	return login, nil
}

func loginFingerprints(target *core.CredentialSyncTarget, login *CanonicalLogin) (*string, string) {
	if login == nil || !login.Credential.Present {
		return nil, ""
	}
	identity := core.LoginIdentity(target.Harness, login.Bytes)
	if identity == nil {
		return nil, ""
	}
	value := identity.Hash()
	return &value, core.LoginCopyFingerprint(target.Harness, login.Bytes)
}

func (p *ProfileLogin) beginDelivery(runtime CredentialSyncRuntime, pass core.PassTarget) {
	target := pass.Target
	if runtime != nil && runtime.CredentialSessionEnded(target.SessionID) {
		return
	}
	// A session that does not take the profile's login still has one delivery
	// entry, and it must be this profile's at this generation: a wait on the
	// entry of a profile the session has left would never end.
	if target.SkipsLoginFileSync {
		p.rejected.Mu.Lock()
		defer p.rejected.Mu.Unlock()
		p.rejected.Logins.SettleDelivery(pass, notALoginTarget)
		return
	}
	login, _ := p.forTarget(target)
	fingerprint, copyFingerprint := loginFingerprints(target, login)
	p.rejected.Mu.Lock()
	defer p.rejected.Mu.Unlock()
	if fingerprint == nil {
		// The pass could not read the login. It records that on its own entry
		// and keeps what the entry saved (a rejected install), so the next
		// pass with the same login and worker snapshot does not send it
		// again.
		p.rejected.Logins.UnreadableDelivery(pass, "profile has no current readable login")
		return
	}
	p.rejected.Logins.StartDelivery(pass, *fingerprint, copyFingerprint)
}

func (p *ProfileLogin) send(event PassEvent) {
	if p.events == nil {
		return
	}
	if err := p.events.Send(event); err != nil {
		slog.Debug("credential sync coordinator stopped before receiving delivery state")
	}
}

func (p *ProfileLogin) adopt(ctx context.Context, target *core.CredentialSyncTarget, data []byte) (core.CredentialInstall, error) {
	unlock, err := p.lockDecision(ctx)
	if err != nil {
		return core.CredentialInstall{}, err
	}
	defer unlock()
	login, err := p.forTarget(target)
	if err != nil {
		return core.CredentialInstall{}, err
	}
	installed, err := login.Access.installIfNewer(ctx, target.Harness, data)
	if err != nil {
		return core.CredentialInstall{}, err
	}
	if installed.Installed || !installed.Snapshot.Equal(login.Credential) {
		// A pull and the host's own concurrent renewal both invalidate the
		// deliveries selected against the previous generation.
		reread, rereadErr := p.read(ctx, target, false)
		p.current.SendReplace(&async.Result[*CanonicalLogin]{Value: reread, Err: rereadErr})
		p.send(PassEventPulled{ProfileID: target.ProfileID})
	}
	return installed, nil
}

func readCanonicalLogin(target *core.CredentialSyncTarget, login PassLogin) (*CanonicalLogin, error) {
	kind := target.Harness
	var (
		access     *LoginAccess
		credential core.CredentialSnapshot
		bytes      []byte
	)
	switch login := login.(type) {
	case PassLoginShared:
		return login.Profile.forTarget(target)
	case passLoginReader:
		return login.readLogin(target)
	case PassLoginPerSession:
		if kind.KeepsLoginsInDatabase() {
			access = fileLoginAccess(core.HarnessAuthenticationMarker(kind, target.ProfileHome))
			stored, err := accounts.HomeLogins(target.ProfileHome)
			if err != nil {
				return nil, err
			}
			if stored != nil {
				credential, bytes = core.CredentialSnapshotOf(kind, stored), stored
			} else {
				credential, bytes = core.CredentialSnapshotAbsent(), []byte{}
			}
		} else {
			access = boundedLoginAccess(kind.LoginStore(core.HarnessHostCurrent(), target.ProfileHome))
			var err error
			credential, bytes, err = access.read(kind)
			if err != nil {
				return nil, err
			}
		}
	default:
		return nil, errors.New("the profile's login is read in an unknown way")
	}
	return &CanonicalLogin{
		Access:      access,
		Credential:  credential,
		Bytes:       bytes,
		profileHome: target.ProfileHome,
		harness:     kind,
	}, nil
}

// SessionCanonical is what one session is reconciled against, read on the
// controller before its worker is asked anything. Nothing here fails the
// session as a whole: each part that could not be read is the failure of the
// one step that needs it.
type SessionCanonical struct {
	profile *ProfileLogin
	Login   async.Result[*CanonicalLogin]
	// Pinned is the reading an authentication-triggered pass took at its
	// start, for the session that failed. Only its evidence is used (that it
	// was read under the native lock, after this failure); the session is
	// delivered the newest login. See ReconcileOn.
	Pinned       *CanonicalLogin
	Skills       *CanonicalSkills
	Github       GithubSync
	SlopcopLogin HostSlopcopLogin
	// Generation is the generation of the session's target in the publication
	// the pass took it from; what a change to the session's delivery entry is
	// judged by.
	Generation uint64
}

func ReadSessionCanonical(target *core.CredentialSyncTarget, skills *CanonicalSkills, github GithubSync, login PassLogin) *SessionCanonical {
	canonical := &SessionCanonical{
		Skills:       skills,
		Github:       github,
		SlopcopLogin: HostSlopcopLoginUnknown{},
	}
	// A profile without a login file has nothing to read.
	if target.SkipsLoginFileSync {
		canonical.Login = async.Result[*CanonicalLogin]{Err: errors.New("not synchronized")}
	} else {
		read, err := readCanonicalLogin(target, login)
		canonical.Login = async.Result[*CanonicalLogin]{Value: read, Err: err}
	}
	if shared, ok := login.(PassLoginShared); ok {
		canonical.profile = shared.Profile
	}
	return canonical
}

// SyncWork is what a session's worker connection is asked to do: a sealed
// interface over SyncWorkFull and SyncWorkAws.
//
//sumtype:decl
type SyncWork interface{ isSyncWork() }

// SyncWorkFull: every sync step of the profile's pass.
type SyncWorkFull struct{ Canonical *SessionCanonical }

// SyncWorkAws: only the session's AWS credentials.
type SyncWorkAws struct{ Aws AwsSync }

func (SyncWorkFull) isSyncWork() {}
func (SyncWorkAws) isSyncWork()  {}

// ReconcileSession reconciles one session. Returns every action taken, where
// an empty list means the copies already agree, or nil when the session could
// not be reached this cycle because its actor had no connection to lend.
func ReconcileSession(ctx context.Context, relays SessionRelays, target *core.CredentialSyncTarget, skills *CanonicalSkills, github GithubSync, host HostLogins, hold JobHold) (*SessionSync, error) {
	canonical := ReadSessionCanonical(target, skills, github, host.Harness)
	canonical.Pinned = host.Pinned
	canonical.SlopcopLogin = host.Slopcop
	canonical.Generation = host.Generation
	return RunOnSession(ctx, relays, target, SyncWorkFull{Canonical: canonical}, hold)
}

// RunOnSession runs work on the session's worker connection.
func RunOnSession(ctx context.Context, relays SessionRelays, target *core.CredentialSyncTarget, work SyncWork, hold JobHold) (*SessionSync, error) {
	switch relays := relays.(type) {
	case SessionRelaysActors:
		handle, err := relays.Control.FindSession(ctx, target.SessionID)
		if err != nil {
			return nil, err
		}
		if handle == nil {
			return nil, &RelayJobDeferred{Reason: "credential sync waits for the session's relay actor"}
		}
		job, response, queued := QueueCredentialSyncJob(*target, work, hold)
		defer queued.Close()
		handle.RunOnConnection(ctx, job)
		answer, err := response.Recv(ctx)
		if err != nil {
			return nil, fmt.Errorf("the session actor dropped the credential sync: %w", err)
		}
		if answer.Err != nil {
			return nil, answer.Err
		}
		sync := answer.Value
		return &sync, nil
	default:
		queued := &QueuedJob{hold: hold}
		defer queued.Close()
		relay, err := ConnectRelayClient(ctx, &target.Spec, target.SessionID)
		if err != nil {
			return nil, err
		}
		sync, syncErr := runWork(ctx, relay, target, work, hold.runtime())
		if err := relay.Detach(ctx); err != nil {
			slog.Warn("could not close the credential sync connection", "error", err, "session_id", target.SessionID)
		}
		if syncErr != nil {
			return nil, syncErr
		}
		return &sync, nil
	}
}

func runWork(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, work SyncWork, runtime CredentialSyncRuntime) (SessionSync, error) {
	var adopted map[string]struct{}
	var drained error
	if runtime != nil {
		pending, err := runtime.PendingRetiredLogins(target.SessionID)
		if err == nil {
			adopted, drained = DrainRetiredLogins(ctx, relay, target.HostOS, pending,
				runtime.CredentialProfile,
				func(id string) error { return runtime.ClearPendingRetiredLogin(target.SessionID, id) },
				func(id string) (bool, error) {
					active, err := runtime.RetiredLoginMoveActive(target.SessionID, id)
					return !active, err
				})
		} else {
			drained = err
		}
	}
	if drained != nil {
		slog.Warn("could not adopt retired logins; retained for retry", "session_id", target.SessionID, "error", drained.Error())
	}
	switch work := work.(type) {
	case SyncWorkFull:
		canonical := work.Canonical
		if _, adoptedHere := adopted[target.ProfileID]; adoptedHere {
			if canonical.profile != nil {
				canonical.profile.Refresh(ctx, runtime, target, false)
				login, err := canonical.profile.forTarget(target)
				canonical.Login = async.Result[*CanonicalLogin]{Value: login, Err: err}
			} else {
				type reading struct {
					login *CanonicalLogin
					err   error
				}
				read, err := core.SpawnBlockingIn(ctx, func() reading {
					login, err := readCanonicalLogin(target, PassLoginPerSession{})
					return reading{login: login, err: err}
				}).Join(ctx)
				if err != nil {
					return SessionSync{}, fmt.Errorf("canonical login reader stopped: %w", err)
				}
				canonical.Login = async.Result[*CanonicalLogin]{Value: read.login, Err: read.err}
			}
		}
		return ReconcileOn(ctx, relay, target, canonical)
	case SyncWorkAws:
		sync := SessionSync{Actions: []core.CredentialSyncAction{}, Failures: []core.StepFailure{}}
		reconcileAwsStep(ctx, relay, work.Aws, &sync)
		return sync, nil
	}
	return SessionSync{}, errors.New("credential sync was asked for an unknown kind of work")
}

// ReconcileOn reconciles one session over a connection to its worker.
//
// Every step runs whether or not another failed, and each failure is recorded
// on its own. A failing GitHub lookup must not hold back the harness login,
// skills, or SlopCop login.
func ReconcileOn(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, canonical *SessionCanonical) (SessionSync, error) {
	effectiveLogin := canonical.Login
	if !target.SkipsLoginFileSync && canonical.profile != nil {
		login, err := canonical.profile.forTarget(target)
		effectiveLogin = async.Result[*CanonicalLogin]{Value: login, Err: err}
	}
	var reads []core.RelayRequest
	if _, err := canonical.Skills.forFormat(relay.SkillsArchiveFormat(), target.SkillsScope); err == nil {
		reads = append(reads, core.RelayRequestSkillsState{})
	}
	if !target.SkipsLoginFileSync && effectiveLogin.Err == nil {
		reads = append(reads, core.RelayRequestCredentialState{})
	}
	if _, known := canonical.Github.(GithubSyncKnown); target.SyncGithubToken && known {
		reads = append(reads, core.RelayRequestGithubTokenState{})
	}
	if _, unknown := canonical.SlopcopLogin.(HostSlopcopLoginUnknown); syncsSlopcopLogin(*target) && !unknown {
		reads = append(reads, core.RelayRequestSlopcopLoginState{})
	}
	reads = slices.DeleteFunc(reads, func(request core.RelayRequest) bool {
		return !core.RelayRequestSupportedAt(request, relay.ProtocolVersion())
	})
	observed, err := observeReads(ctx, relay, reads)
	if err != nil {
		return SessionSync{}, err
	}
	sync := SessionSync{
		Actions:          []core.CredentialSyncAction{},
		Failures:         []core.StepFailure{},
		reportsHeldLogin: relay.ProtocolVersion() >= core.RelayHeldLoginProtocol,
	}
	note := func(step core.SyncStep, label string, detail string) {
		sync.Failures = append(sync.Failures, core.StepFailure{Step: step, Detail: label + ": " + detail})
	}
	// Profiles without a harness login file already receive credentials
	// through their environment or target credential chain.
	if !target.SkipsLoginFileSync {
		if effectiveLogin.Err == nil {
			login := effectiveLogin.Value
			sync.reconciledLogin = login
			// The session whose failure asked for this pass is delivered the
			// newest login, like every session. Whether that login is the
			// rejected one is only known from a reading under the native lock
			// (a renewal in progress would otherwise make the old login look
			// refused): either the newest reading itself was read under it,
			// or this pass's own pinned reading was and holds the same bytes.
			// The pinned reading was taken after this failure, so evidence
			// from an earlier failure's pass can never count. Otherwise the
			// verdict is unknown.
			var loginToken *string
			if canonical.Pinned != nil {
				if fingerprint, ok := core.ClaudeAccessTokenFingerprint(login.Bytes); ok {
					loginToken = &fingerprint
				}
			}
			evidence := core.RefusalEvidence{
				LoginToken:     loginToken,
				LoginUnderLock: login.readUnderLock,
			}
			if pinned := canonical.Pinned; pinned != nil {
				evidence.Pinned = &core.PinnedReading{
					UnderLock: pinned.readUnderLock,
					SameBytes: slices.Equal(pinned.Bytes, login.Bytes),
				}
			}
			sync.CurrentAccessToken = core.LockedEvidence(&evidence)
			snapshot, err := reconcileCredentialsObserved(ctx, relay, target, login.Access, &login.Credential, login.Bytes,
				&sync.Actions, deliveryOwner{profile: canonical.profile, generation: canonical.Generation}, observed["credential_state"])
			if err == nil {
				if snapshot != nil && snapshot.Present {
					sync.UnchangedLogin = core.LoginIdentity(target.Harness, login.Bytes)
				}
				// A pull made the session's copy the profile's, so the login
				// read above is no longer the profile's: the verdict is
				// unknown, never "renewed" or "refused".
				if slices.Contains(sync.Actions, core.CredentialSyncActionPulled) {
					sync.CurrentAccessToken = nil
				}
			} else {
				note(core.SyncStepHarnessLogin, "harness login", err.Error())
			}
		} else {
			note(core.SyncStepHarnessLogin, "harness login", effectiveLogin.Err.Error())
		}
	}
	if skills, err := canonical.Skills.scoped(relay.SkillsArchiveFormat(), target.SkillsScope); err == nil {
		pushed, err := reconcileSkillsObserved(ctx, relay, target, &skills.archive, skills.state, observed["skills_state"])
		switch {
		case err != nil:
			note(core.SyncStepSkills, "skills", err.Error())
		case pushed:
			sync.Actions = append(sync.Actions, core.CredentialSyncActionSkillsPushed)
		}
	} else {
		note(core.SyncStepSkills, "skills", err.Error())
	}
	if target.SyncGithubToken {
		switch github := canonical.Github.(type) {
		case GithubSyncKnown:
			action, err := reconcileGithubTokenObserved(ctx, relay, target.SessionID, github.Token, observed["github_token_state"])
			switch {
			case err != nil:
				note(core.SyncStepGithubToken, "GitHub token", err.Error())
			case action != nil:
				sync.Actions = append(sync.Actions, *action)
			}
		case GithubSyncUnavailable:
			note(core.SyncStepGithubToken, "GitHub token", github.Reason)
		}
	}
	action, err := reconcileSlopcopLoginObserved(ctx, relay, target, canonical.SlopcopLogin, observed["slopcop_login_state"])
	switch {
	case err != nil:
		note(core.SyncStepSlopcop, "slopcop login", err.Error())
	case action != nil:
		sync.Actions = append(sync.Actions, *action)
	}
	return sync, nil
}

// observeReads pipelines independent reads and keys each reply by its method.
func observeReads(ctx context.Context, relay *RelayClient, reads []core.RelayRequest) (map[string]*async.Result[core.RelayResponsePayload], error) {
	replies, err := relay.CallMany(ctx, reads)
	if err != nil {
		return nil, err
	}
	observed := make(map[string]*async.Result[core.RelayResponsePayload], len(reads))
	for index, request := range reads {
		observed[core.RelayRequestMethodName(request)] = &replies[index].Result
	}
	return observed, nil
}

// reconcileAwsStep is the AWS step of a session's sync, recorded on sync. It
// fails on its own: the other steps do not depend on STS.
func reconcileAwsStep(ctx context.Context, relay *RelayClient, aws AwsSync, sync *SessionSync) {
	// Named for the branch that failed: installing credentials, or
	// withdrawing the ones that must not stay.
	step := "AWS credentials withdrawal"
	if _, install := aws.(AwsSyncInstall); install {
		step = "AWS credentials install"
	}
	// One failure for the step, saying everything that went wrong: a refused
	// mint and a withdrawal that failed are both the reader's to know, and the
	// withdrawal first, because it says unscoped credentials may remain.
	var messages []string
	action, err := reconcileAws(ctx, relay, aws)
	if err != nil {
		messages = append(messages, step+": "+err.Error())
	} else if action != nil {
		sync.Actions = append(sync.Actions, *action)
	}
	if unavailable, ok := aws.(AwsSyncUnavailable); ok {
		messages = append(messages, "AWS credentials: "+unavailable.Error)
	}
	if len(messages) > 0 {
		sync.Failures = append(sync.Failures, core.StepFailure{
			Step:   core.SyncStepAws,
			Detail: strings.Join(messages, "; "),
		})
	}
}

// reconcileAws converges the session's AWS credentials, or withdraws the
// host's own when the profile requires role-scoped credentials and none can be
// issued.
func reconcileAws(ctx context.Context, relay *RelayClient, aws AwsSync) (*core.CredentialSyncAction, error) {
	needsReads := true
	if unavailable, ok := aws.(AwsSyncUnavailable); ok && !unavailable.ScopedRequired {
		needsReads = false
	}
	var reads []core.RelayRequest
	if needsReads {
		reads = []core.RelayRequest{core.RelayRequestAwsCredentialsState{}, core.RelayRequestAwsCredentialsScope{}}
	}
	reads = slices.DeleteFunc(reads, func(request core.RelayRequest) bool {
		return !core.RelayRequestSupportedAt(request, relay.ProtocolVersion())
	})
	observed, err := observeReads(ctx, relay, reads)
	if err != nil {
		return nil, err
	}
	// scope is the scope the worker recorded beside its AWS credentials, from
	// the observed reply or a request of its own.
	scope := func() (*core.AwsCredentialScope, error) {
		reply, observedScope := observed["aws_credentials_scope"]
		if !observedScope {
			return relay.AwsCredentialsScope(ctx)
		}
		delete(observed, "aws_credentials_scope")
		if reply.Err != nil {
			return nil, reply.Err
		}
		recorded, ok := reply.Value.(core.RelayResponsePayloadAwsCredentialsScope)
		if !ok {
			return nil, errors.New("unexpected AWS scope response")
		}
		return recorded.Scope, nil
	}
	state := func() (core.CredentialSnapshot, error) {
		reply, observedState := observed["aws_credentials_state"]
		if !observedState {
			return relay.AwsCredentialsState(ctx)
		}
		delete(observed, "aws_credentials_state")
		if reply.Err != nil {
			return core.CredentialSnapshot{}, reply.Err
		}
		return credentialSnapshot(reply.Value)
	}
	var expectedScope *ScopeExpectation
	switch aws := aws.(type) {
	case AwsSyncInstall:
		credentials := aws.Credentials
		encoded, err := credentials.Encode()
		if err != nil {
			return nil, err
		}
		expected := core.AwsCredentialsSnapshot(encoded)
		// The secret alone does not say the worker holds what Mjolnir issued:
		// a worker replaced by an upgrade keeps the secret it was given before
		// it could record a scope. Install again until the worker's record
		// matches, so a later outage or restart keeps these credentials
		// instead of withdrawing them.
		scopeCurrent := credentials.Scope() == nil || relay.ProtocolVersion() < core.RelayAwsCredentialsRemovalProtocol
		if !scopeCurrent {
			recorded, err := scope()
			if err != nil {
				return nil, err
			}
			scopeCurrent = core.ValueEqual(recorded, credentials.Scope())
		}
		if scopeCurrent {
			held, err := state()
			if err != nil {
				return nil, err
			}
			if held.Equal(expected) {
				return nil, nil
			}
		}
		installed, err := relay.InstallAwsCredentials(ctx, &credentials)
		if err != nil {
			return nil, err
		}
		if !installed.Equal(expected) {
			return nil, errors.New("session AWS credentials do not match the controller after installation")
		}
		action := core.CredentialSyncActionAwsCredentialsPushed
		return &action, nil
	case AwsSyncUnavailable:
		if !aws.ScopedRequired {
			return nil, nil
		}
		expectedScope = aws.ExpectedScope
	case AwsSyncPending:
		expectedScope = aws.ExpectedScope
	default:
		return nil, errors.New("AWS credentials were asked to sync in an unknown way")
	}
	// A worker before relay protocol 55 can neither withdraw nor say what it
	// holds. It is not a dead end: the worker upgrade coordinator replaces a
	// worker whose build differs from this controller's as soon as its session
	// is idle (a busy one waits for the turn), keeping its home, and the next
	// pass then withdraws on the new worker.
	if relay.ProtocolVersion() < core.RelayAwsCredentialsRemovalProtocol {
		return nil, fmt.Errorf("the session's worker (relay protocol %d) predates withdrawing AWS credentials, so the host's own may still be installed. Mjolnir is replacing that worker automatically as soon as the session is idle and will then withdraw them; nothing needs to be done", relay.ProtocolVersion())
	}
	held, err := state()
	if err != nil {
		return nil, err
	}
	// What the worker recorded when credentials were installed: kept while
	// unexpired and issued for this session's role and session. Anything
	// else, including credentials with no record, may be the host's own from
	// before the role was configured, and static host keys never expire. The
	// record is the worker's, so this holds across a daemon restart.
	if held.Present && expectedScope != nil {
		recorded, err := scope()
		if err != nil {
			return nil, err
		}
		if recorded != nil && expectedScope.matches(recorded) {
			// The record is the session's to write; only one the controller
			// made, for this very secret, counts. If the controller cannot
			// tell (its signing key is unreadable), the session keeps what it
			// has and the step reports why: an error is not evidence that the
			// record was forged.
			authentic, err := targets.ScopeIsAuthentic(ctx, recorded, held.Fingerprint)
			if err != nil {
				return nil, fmt.Errorf("could not verify the session's AWS scope record; its credentials were left as they are: %w", err)
			}
			if authentic {
				return nil, nil
			}
		}
	}
	// Always asked, whatever the reported state: the state is "absent" when a
	// provider file is missing or differs, though the secret file may still
	// exist. Removal is idempotent and deletes the secret file itself.
	removed, err := relay.RemoveAwsCredentials(ctx)
	if err != nil {
		return nil, err
	}
	if removed.Present {
		return nil, errors.New("the session kept its AWS credentials after removal")
	}
	if !held.Present {
		return nil, nil
	}
	action := core.CredentialSyncActionAwsCredentialsRemoved
	return &action, nil
}

// CredentialSyncJob is one session's reconciliation, run by its actor on the
// actor's connection. It owns its Hold until it has run or been dropped. It is
// a RelayConnectionJob.
type CredentialSyncJob struct {
	Target core.CredentialSyncTarget
	Work   SyncWork
	Reply  *async.OneshotSender[async.Result[SessionSync]]
	Hold   JobHold
}

// QueueCredentialSyncJob makes the job, the receiver of its answer, and the
// guard that abandons the job if the awaiting task stops first.
func QueueCredentialSyncJob(target core.CredentialSyncTarget, work SyncWork, hold JobHold) (*CredentialSyncJob, *async.OneshotReceiver[async.Result[SessionSync]], *QueuedJob) {
	reply, response := async.NewOneshot[async.Result[SessionSync]]()
	queued := &QueuedJob{hold: hold}
	return &CredentialSyncJob{Target: target, Work: work, Reply: reply, Hold: hold}, response, queued
}

func (j *CredentialSyncJob) WakeWhenUsable() bool {
	return true
}

func (j *CredentialSyncJob) Run(ctx context.Context, relay *RelayClient) {
	// The actor decides, when it is this job's turn, whether the job is still
	// wanted: the task that queued it may have stopped while it waited (its
	// target changed, the session went away), which already released the hold,
	// and the work is dropped unrun.
	if !j.Hold.start() {
		slog.Debug("credential sync dropped: no longer wanted", "session_id", j.Target.SessionID)
		// Deferred, not failed: the awaiting side, if it is still there, tries
		// again in the next cycle.
		j.Reply.Send(async.Result[SessionSync]{Err: &RelayJobDeferred{Reason: "the credential sync was abandoned before it started"}})
		return
	}
	// A lifecycle may have completed since the target was published.
	current, err := targetIsCurrent(ctx, j.Hold.runtime(), &j.Target)
	if err != nil {
		j.Hold.finish()
		j.Reply.Send(async.Result[SessionSync]{Err: err})
		return
	}
	if !current {
		j.Hold.finish()
		j.Reply.Send(async.Result[SessionSync]{Err: &RelayJobDeferred{Reason: "the session changed before the credential sync ran"}})
		return
	}
	sync, err := runWork(ctx, relay, &j.Target, j.Work, j.Hold.runtime())
	// Released before the answer, so whoever awaits it can take the session's
	// install lock at once.
	j.Hold.finish()
	if !j.Reply.Send(async.Result[SessionSync]{Value: sync, Err: err}) {
		slog.Debug("credential sync result receiver was already closed", "session_id", j.Target.SessionID)
	}
}

func (j *CredentialSyncJob) Refuse(err error) {
	slog.Debug("credential sync job refused by the session actor",
		"session_id", j.Target.SessionID, "reason", err.Error())
	if !j.Reply.Send(async.Result[SessionSync]{Err: err}) {
		slog.Debug("credential sync refusal receiver was already closed", "session_id", j.Target.SessionID)
	}
}

// AdoptCopiedLogin: canonical adoption uses the same locked file/Keychain path
// as ordinary sync. target is the system of the host the copy comes from: its
// name rules decide whether a session there signs in with the login at all.
func AdoptCopiedLogin(ctx context.Context, profile *core.HarnessProfile, target core.SshHostOs, data []byte) (bool, error) {
	if !core.CopiedLoginCustody(profile.Kind, core.LoginSchemeOf(profile.AuthSchemeAt(nil, core.ProfileOnlySite(target)))).HoldsPullableCopy() {
		return false, errors.New("profile no longer uses a native login")
	}
	harvestable, err := core.HarvestableLoginBytes(profile.Kind, data)
	if err != nil {
		return false, err
	}
	if !harvestable {
		return false, errors.New("login is not a harvestable copied grant")
	}
	access := boundedLoginAccess(profile.Kind.LoginStore(core.HarnessHostCurrent(), profile.Home))
	installed, err := access.installIfNewer(ctx, profile.Kind, data)
	if err != nil {
		return false, err
	}
	incoming := core.CredentialSnapshotOf(profile.Kind, data)
	if !installed.Installed &&
		installed.Snapshot.Fingerprint != incoming.Fingerprint &&
		core.Reconcile(&installed.Snapshot, &incoming) != core.SyncActionPush {
		return false, errors.New("canonical login cannot be ordered against the retired grant; retaining the source copy")
	}
	return installed.Installed, nil
}

// DrainRetiredLogins matches receipts against daemon-owned Move authority,
// adopts under the canonical lock, then acknowledges the exact fingerprint
// before clearing authority. Installed profile IDs survive partial failures so
// callers can refresh cached canonical readings. Only complete, non-deferred
// scans may prune absent receipts. No secret enters an event or a checkpoint.
// target is the system of the relay's host. The result is the installed
// profile ids and the first error.
func DrainRetiredLogins(ctx context.Context, relay *RelayClient, target core.SshHostOs, pending []core.PendingRetiredLogin, profile func(profileID string) (*core.HarnessProfile, bool), clear func(operationID string) error, mayPrune func(operationID string) (bool, error)) (map[string]struct{}, error) {
	adopted := map[string]struct{}{}
	if len(pending) == 0 {
		return adopted, nil
	}
	var failure error
	var scan core.ScanEnd
	seen := map[string]struct{}{}
	var cursor *string
	for {
		logins, hasMore, deferred, err := relay.ReadRetiredLoginsAfter(ctx, cursor)
		if err != nil {
			return adopted, err
		}
		// Pre-93 workers cannot prove absence: they have no receipt RPC.
		scan.Deferred = scan.Deferred || deferred || relay.ProtocolVersion() < core.RelayRetiredLoginAndContinuityProtocol
		var lastID *string
		if len(logins) > 0 {
			last := logins[len(logins)-1].ID
			lastID = &last
		}
		if !core.PageAdvances(cursor, lastID, hasMore) {
			return adopted, errors.New("retired login cursor did not advance")
		}
		cursor = lastID
		for _, login := range logins {
			seen[login.ID] = struct{}{}
			authorized := core.Authorize(&core.ReceiptIdentity{
				OperationID: login.ID,
				ProfileID:   login.ProfileID,
				Harness:     login.Harness,
				StoreID:     login.StoreID,
			}, pending)
			var sourceProfile *core.HarnessProfile
			sourceState := core.SourceProfileMissing
			if authorized != nil {
				if found, ok := profile(authorized.SourceProfileID); ok {
					sourceProfile = found
					sourceState = core.SourceProfilePresent
					if found.Kind != authorized.HarnessKind {
						sourceState = core.SourceProfileHarnessDiffers
					}
				}
			}
			plan := core.ReceiptPlanOf(authorized != nil, sourceState)
			if authorized == nil {
				slog.Warn("refusing unauthorized retired login", "operation_id", login.ID)
				failure = errors.New("unauthorized retired login")
				continue
			}
			auth := *authorized
			err := func() error {
				switch plan {
				case core.ReceiptPlanAdopt:
					installed, err := AdoptCopiedLogin(ctx, sourceProfile, target, login.Bytes)
					if err != nil {
						return err
					}
					if installed {
						adopted[auth.SourceProfileID] = struct{}{}
					}
				case core.ReceiptPlanRetain:
					return errors.New("retired login harness differs from source profile")
				case core.ReceiptPlanDiscardWithoutAdopting:
					slog.Info("retired login source profile no longer exists", "profile_id", auth.SourceProfileID)
				default:
					return fmt.Errorf("retired login plan %d cannot proceed", plan)
				}
				if err := relay.AckRetiredLogin(ctx, login.ID, core.CredentialFingerprint(login.Bytes)); err != nil {
					scan.RpcFailed = true
					return err
				}
				return clear(login.ID)
			}()
			if err != nil {
				slog.Warn("retired login retained for retry",
					"profile_id", auth.SourceProfileID, "operation_id", login.ID, "error", err.Error())
				failure = err
			}
		}
		if !hasMore {
			break
		}
	}
	if scan.ProvesAbsence() {
		for _, auth := range pending {
			if _, present := seen[auth.OperationID]; present {
				continue
			}
			err := func() error {
				prune, err := mayPrune(auth.OperationID)
				if err != nil {
					return err
				}
				if prune {
					return clear(auth.OperationID)
				}
				return nil
			}()
			if err != nil {
				failure = err
			}
		}
	}
	return adopted, failure
}

func ReconcileCredentials(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, access *LoginAccess, canonical *core.CredentialSnapshot, canonicalBytes []byte, actions *[]core.CredentialSyncAction, owner *ProfileLogin) (*core.CredentialSnapshot, error) {
	return reconcileCredentialsObserved(ctx, relay, target, access, canonical, canonicalBytes, actions, deliveryOwner{profile: owner}, nil)
}

// deliveryOwner is who a reconciliation delivers for: the profile's owner
// (none without a coordinator) and the generation of the session's target the
// pass took.
type deliveryOwner struct {
	profile    *ProfileLogin
	generation uint64
}

func reconcileCredentialsObserved(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, access *LoginAccess, canonicalLogin *core.CredentialSnapshot, canonicalBytes []byte, actions *[]core.CredentialSyncAction, delivery deliveryOwner, observed *async.Result[core.RelayResponsePayload]) (*core.CredentialSnapshot, error) {
	owner, generation := delivery.profile, delivery.generation
	var session core.CredentialSnapshot
	if observed != nil {
		if observed.Err != nil {
			return nil, observed.Err
		}
		snapshot, err := credentialSnapshot(observed.Value)
		if err != nil {
			return nil, err
		}
		session = snapshot
	} else {
		snapshot, err := relay.CredentialState(ctx)
		if err != nil {
			return nil, err
		}
		session = snapshot
	}
	if owner != nil && canonicalLogin.Present {
		copyFingerprint := core.LoginCopyFingerprint(target.Harness, canonicalBytes)
		owner.rejected.Mu.Lock()
		mismatch := owner.rejected.Logins.DeliveryMismatch(target, copyFingerprint, &session)
		owner.rejected.Mu.Unlock()
		if mismatch {
			return nil, errors.New("worker did not retain the installed profile login")
		}
	}
	canonical := canonicalLogin
	if target.Harness.KeepsLoginsInDatabase() {
		if data, push := StoredLoginsPush(canonical, canonicalBytes, &session); push {
			installed, err := relay.InstallCredentials(ctx, data)
			if err != nil {
				return nil, fmt.Errorf("push profile login: %w", err)
			}
			// An empty export is still a present staged file on the worker.
			if installed.Present && installed.Fingerprint == core.CredentialFingerprint(data) {
				*actions = append(*actions, core.CredentialSyncActionPushed)
			} else {
				return nil, loginInstallMismatch(owner, target, generation, canonicalBytes, installed)
			}
		}
		return nil, nil
	}
	kind := target.Harness
	current := *canonical
	bytes := slices.Clone(canonicalBytes)
	unchanged := true
	for {
		// What the session should hold: the profile's login, as a harness may
		// hold it. For Claude that omits the refresh token, so the copy can
		// never spend the grant the daemon alone refreshes (#1490).
		desiredBytes, desired := core.DesiredLogin(kind, &current, bytes)
		view := core.LoginView{
			Kind:      kind,
			Canonical: &current,
			Desired:   &desired,
			Session:   &session,
			Unchanged: unchanged,
		}
		// Every decision after a reply is LoginStepOf's; this loop only
		// performs the request it asks for.
		step := core.LoginStepOf(&view, core.LoginReplyObserved{})
		var pushed *core.CredentialSnapshot
	steps:
		for {
			switch next := step.(type) {
			case core.LoginStepDone:
				switch end := next.End.(type) {
				case core.LoginEndInSync:
					if end.Unordered {
						slog.Warn("credential copies differ but neither reports a refresh time; leaving both alone",
							"session_id", target.SessionID, "profile_id", target.ProfileID)
					}
					if end.Unchanged {
						// The login the session holds, which is the one
						// the profile's login yields for it.
						held := desired
						return &held, nil
					}
					return nil, nil
				case core.LoginEndPushed:
					return nil, nil
				case core.LoginEndPushMismatch:
					if pushed == nil {
						panic("a push precedes a mismatch")
					}
					return nil, loginInstallMismatch(owner, target, generation, bytes, *pushed)
				case core.LoginEndCopyIgnored:
					slog.Debug("the session's credential copy expires later but holds no refresh token; leaving both alone",
						"session_id", target.SessionID, "profile_id", target.ProfileID)
					return nil, nil
				case core.LoginEndPulled:
					return nil, nil
				case core.LoginEndNoProgress:
					return nil, fmt.Errorf("profile %s retained its credentials without accepting the newer session login or observing a changed snapshot", target.ProfileID)
				}
				panic(fmt.Sprintf("unclassified login end %T", next.End))
			case core.LoginStepPush:
				installed, err := relay.InstallCredentials(ctx, desiredBytes)
				if err != nil {
					return nil, fmt.Errorf("push profile login: %w", err)
				}
				// What is reported comes from LoginStepOf's answer alone.
				step = core.LoginStepOf(&view, core.LoginReplyInstalled{Snapshot: &installed})
				if done, ok := step.(core.LoginStepDone); ok {
					if _, pushedEnd := done.End.(core.LoginEndPushed); pushedEnd {
						logCredentialTransfer("pushed", target, &session, &installed)
						*actions = append(*actions, core.CredentialSyncActionPushed)
					}
				}
				pushed = &installed
			case core.LoginStepPull:
				received, err := relay.ReadCredentials(ctx)
				if err != nil {
					return nil, err
				}
				if err := core.ValidateCredentialPayload(kind, received); err != nil {
					return nil, fmt.Errorf("session %s returned an unusable credential file: %w", target.SessionID, err)
				}
				incoming := core.CredentialSnapshotOf(kind, received)
				step = core.LoginStepOf(&view, core.LoginReplyReceived{
					Incoming:  &incoming,
					Adoptable: core.CredentialAdoptableAsCanonical(kind, received),
				})
				if _, adopt := step.(core.LoginStepAdopt); adopt {
					// Into where the profile's login is kept: its file, or on
					// a Mac the Keychain (#1491 review: a session that
					// refreshed the shared grant holds the only live refresh
					// token).
					var installed core.CredentialInstall
					if owner != nil {
						installed, err = owner.adopt(ctx, target, received)
					} else {
						installed, err = access.installIfNewer(ctx, kind, received)
					}
					if err != nil {
						return nil, fmt.Errorf("install fresher credentials from session %s for profile %s: %w", target.SessionID, target.ProfileID, err)
					}
					if installed.Installed {
						logCredentialTransfer("pulled", target, &current, &installed.Snapshot)
						*actions = append(*actions, core.CredentialSyncActionPulled)
					}
					step = core.LoginStepOf(&view, core.LoginReplyAdopted{
						Incoming:  &incoming,
						Installed: installed.Installed,
						Retained:  &installed.Snapshot,
					})
				}
			case core.LoginStepAdopt:
				panic("an adoption follows a received copy")
			case core.LoginStepReread:
				// A destination retained a different generation. Reconcile
				// that actual state now, rather than turning a stale decision
				// into a clean check. Every repeat follows a changed
				// snapshot; no lock spans relay I/O.
				session = next.Session
				break steps
			default:
				panic(fmt.Sprintf("unclassified login step %T", step))
			}
		}
		unchanged = false
		if owner != nil {
			login, err := owner.forTarget(target)
			if err != nil {
				return nil, err
			}
			current, bytes = login.Credential, slices.Clone(login.Bytes)
		} else {
			snapshot, reread, err := access.readBlocking(ctx, kind)
			if err != nil {
				return nil, err
			}
			current, bytes = snapshot, reread
		}
	}
}

func loginInstallMismatch(owner *ProfileLogin, target *core.CredentialSyncTarget, generation uint64, requested []byte, observed core.CredentialSnapshot) error {
	const reason = "worker did not retain the installed profile login"
	if owner != nil {
		if login, err := owner.forTarget(target); err == nil {
			fingerprint, currentCopy := loginFingerprints(target, login)
			requestedCopy := core.LoginCopyFingerprint(target.Harness, requested)
			if fingerprint != nil && requestedCopy == currentCopy {
				owner.rejected.Mu.Lock()
				owner.rejected.Logins.ConcludeDelivery(core.PassTarget{Target: target, Generation: generation}, *fingerprint, requestedCopy, core.LoginDeliveryStateConcluded{Reason: reason}, &observed)
				owner.rejected.Mu.Unlock()
			}
		}
	}
	return errors.New(reason)
}

// logCredentialTransfer records which way a login moved, never its bytes.
func logCredentialTransfer(direction string, target *core.CredentialSyncTarget, old *core.CredentialSnapshot, new *core.CredentialSnapshot) {
	level := slog.LevelInfo
	if old.Equal(*new) {
		level = slog.LevelDebug
	}
	slog.Log(context.Background(), level, "synchronized a harness login",
		"direction", direction,
		"profile_id", target.ProfileID,
		"session_id", target.SessionID,
		"old_expires_at_ms", old.FreshnessEpochMs,
		"new_expires_at_ms", new.FreshnessEpochMs)
}

// noStoredLogins is the export of a profile with no logins.
var noStoredLogins = []byte("[]")

// StoredLoginsPush is what to push to a session whose staged logins are
// session, when the profile's login database exports canonical (data); ok is
// false when the session already holds them. The database is the profile's
// only copy, so a session's copy is never pulled, and a session staged while
// the profile had no logins holds no export, which is the same as an empty
// one.
func StoredLoginsPush(canonical *core.CredentialSnapshot, data []byte, session *core.CredentialSnapshot) ([]byte, bool) {
	wanted := noStoredLogins
	if canonical.Present {
		wanted = data
	}
	var current bool
	if session.Present {
		current = session.Fingerprint == core.CredentialFingerprint(wanted)
	} else {
		current = !canonical.Present
	}
	if current {
		return nil, false
	}
	return wanted, true
}

func ReconcileGithubToken(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, canonical *string) (*core.CredentialSyncAction, error) {
	return reconcileGithubTokenObserved(ctx, relay, target.SessionID, canonical, nil)
}

// reconcileGithubTokenObserved makes the session hold canonical: it installs
// a token the session does not already hold, and removes the session's copy
// when canonical is nil. observed is the session's prefetched token state,
// nil to read it here. A worker too old to know GitHub token sync is skipped;
// a current worker's refusal is returned.
func reconcileGithubTokenObserved(ctx context.Context, relay *RelayClient, sessionID string, canonical *string, observed *async.Result[core.RelayResponsePayload]) (*core.CredentialSyncAction, error) {
	var session core.GithubTokenSnapshot
	var err error
	if observed != nil {
		if observed.Err != nil {
			err = observed.Err
		} else {
			session, err = githubTokenSnapshot(observed.Value)
		}
	} else {
		session, err = relay.GithubTokenState(ctx)
	}
	if err != nil {
		if syncMethodUnsupported(relay, githubTokenSyncKnownProtocol, err) {
			slog.Debug("worker predates GitHub token sync; skipping until the target is re-provisioned",
				"session_id", sessionID)
			return nil, nil
		}
		return nil, err
	}
	// Nothing to do when the session already holds what it should.
	if (canonical == nil && !session.Present) || (canonical != nil && session == core.GithubTokenSnapshotOf(*canonical)) {
		return nil, nil
	}
	return applyGithubToken(ctx, relay, sessionID, canonical)
}

// applyGithubToken installs canonical on the session, or removes the
// session's copy when it is nil, and checks the state the worker reports
// afterwards. Both are idempotent. A branch push calls it without reading the
// session's state first, so a refusal is the push's error and an unreadable
// copy is replaced.
func applyGithubToken(ctx context.Context, relay *RelayClient, sessionID string, canonical *string) (*core.CredentialSyncAction, error) {
	if canonical == nil {
		removed, err := relay.RemoveGithubToken(ctx)
		if err != nil {
			return nil, err
		}
		if removed.Present {
			return nil, fmt.Errorf("session %s retained its GitHub token after removal", sessionID)
		}
		action := core.CredentialSyncActionGithubTokenRemoved
		return &action, nil
	}
	installed, err := relay.InstallGithubToken(ctx, *canonical)
	if err != nil {
		return nil, err
	}
	if installed != core.GithubTokenSnapshotOf(*canonical) {
		return nil, fmt.Errorf("session %s GitHub token fingerprint does not match the controller after install", sessionID)
	}
	action := core.CredentialSyncActionGithubTokenPushed
	return &action, nil
}

// syncsSlopcopLogin is whether a session gets a copy of the host's slopcop
// login: only one that cannot read the host's own, decided by its target's
// skills scope.
func syncsSlopcopLogin(target core.CredentialSyncTarget) bool {
	return target.SkillsScope == core.SkillsScopeIsolated
}

// ReconcileSlopcopLogin converges an isolated session's copy of the slopcop
// login onto the host's. Sync is the copy's only writer, and it writes only
// isolated sessions; a localhost session's home is staged without one and
// reads the host's own login.
func ReconcileSlopcopLogin(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, host HostSlopcopLogin) (*core.CredentialSyncAction, error) {
	return reconcileSlopcopLoginObserved(ctx, relay, target, host, nil)
}

func reconcileSlopcopLoginObserved(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, host HostSlopcopLogin, observed *async.Result[core.RelayResponsePayload]) (*core.CredentialSyncAction, error) {
	if !syncsSlopcopLogin(*target) {
		return nil, nil
	}
	var wanted *core.SlopcopLogin
	switch host := host.(type) {
	case HostSlopcopLoginUnknown:
		return nil, nil
	case HostSlopcopLoginSignedOut:
	case HostSlopcopLoginSignedIn:
		login := host.Login
		wanted = &login
	default:
		return nil, nil
	}
	if !relay.SupportsSlopcopLoginSync() {
		slog.Debug("worker predates slopcop login sync; it gets the login once the current worker replaces it",
			"session_id", target.SessionID, "protocol", relay.ProtocolVersion())
		return nil, nil
	}
	var session core.CredentialSnapshot
	var err error
	if observed != nil {
		if observed.Err != nil {
			err = observed.Err
		} else {
			session, err = credentialSnapshot(observed.Value)
		}
	} else {
		session, err = relay.SlopcopLoginState(ctx)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case wanted != nil:
		snapshot := wanted.Snapshot()
		if session.Equal(snapshot) {
			return nil, nil
		}
		installed, err := relay.InstallSlopcopLogin(ctx, wanted)
		if err != nil {
			return nil, err
		}
		if !installed.Equal(snapshot) {
			return nil, fmt.Errorf("session %s slopcop login does not match the host's after install", target.SessionID)
		}
		action := core.CredentialSyncActionSlopcopLoginPushed
		return &action, nil
	case session.Present:
		removed, err := relay.RemoveSlopcopLogin(ctx)
		if err != nil {
			return nil, err
		}
		if removed.Present {
			return nil, fmt.Errorf("session %s kept its slopcop login after removal", target.SessionID)
		}
		action := core.CredentialSyncActionSlopcopLoginRemoved
		return &action, nil
	}
	return nil, nil
}

// ReconcileSkills converges the session's synced skills trees onto the
// canonical archive, which was collected for the archive format relay's worker
// reads and is sent in that format. Returns true when a push happened. Workers
// old enough to predate skills sync answer the unknown method with
// `InvalidRequest`; those sessions are skipped quietly until their target is
// re-provisioned. A current worker's refusal is returned.
func ReconcileSkills(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, canonical *core.SkillsArchive) (bool, error) {
	return reconcileSkillsObserved(ctx, relay, target, canonical, canonical.State(), nil)
}

func reconcileSkillsObserved(ctx context.Context, relay *RelayClient, target *core.CredentialSyncTarget, canonical *core.SkillsArchive, canonicalState core.SkillsSyncState, observed *async.Result[core.RelayResponsePayload]) (bool, error) {
	var session core.SkillsSyncState
	var err error
	if observed != nil {
		if observed.Err != nil {
			err = observed.Err
		} else {
			session, err = skillsSyncState(observed.Value)
		}
	} else {
		session, err = relay.SkillsState(ctx)
	}
	if err != nil {
		if syncMethodUnsupported(relay, skillsSyncKnownProtocol, err) {
			slog.Debug("worker predates skills sync; skipping until the target is re-provisioned",
				"session_id", target.SessionID, "profile_id", target.ProfileID)
			return false, nil
		}
		return false, err
	}
	if session == canonicalState {
		return false, nil
	}
	installed, err := relay.InstallSkills(ctx, canonical.Encode(relay.SkillsArchiveFormat()))
	if err != nil {
		return false, err
	}
	if installed != canonicalState {
		return false, fmt.Errorf("session %s skills fingerprint %s does not match the canonical %s after install",
			target.SessionID, installed.Fingerprint, canonicalState.Fingerprint)
	}
	return true, nil
}

// The first relay protocol version whose workers know each sync method. Both
// methods landed while an earlier version was current, and an older worker
// answers an unknown method with `InvalidRequest`, the code a current worker
// uses for a failed read. So the code alone does not tell them apart, but the
// worker's protocol version does. Skills sync (202a92f096) came in at protocol 1
// and the version rose to 2 after it (11997d6dd7); GitHub token sync
// (7300a675b7) came in at protocol 5 and the version rose to 6 after it
// (2ed710a2f2).
const (
	skillsSyncKnownProtocol      uint32 = 2
	githubTokenSyncKnownProtocol uint32 = 6
)

// syncMethodUnsupported is whether the worker predates the method: it speaks a
// protocol older than knownFrom and answered with `InvalidRequest`.
func syncMethodUnsupported(relay *RelayClient, knownFrom uint32, err error) bool {
	var rejected *RelayRejected
	return relay.ProtocolVersion() < knownFrom &&
		errors.As(err, &rejected) && rejected.Err.Code == core.RelayErrorCodeInvalidRequest
}
