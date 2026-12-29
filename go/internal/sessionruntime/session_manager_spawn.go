// Port of mj-session-runtime/src/session_manager/spawn.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// SpawnSessionManager starts the manager task, which owns the actor table and
// every actor task below it. ctx owns the task's lifetime; Shutdown on the
// returned channels ends it.
func SpawnSessionManager(ctx context.Context) (*SessionManagerChannels, error) {
	return SpawnSessionManagerObserved(ctx, nil, nil)
}

// SpawnSessionManagerObserved is SpawnSessionManager with the delegation
// feed and the executor that serves the sessions' history requests (nil
// serves none).
func SpawnSessionManagerObserved(ctx context.Context, delegation *DelegationSender, history HistoryExecutor) (*SessionManagerChannels, error) {
	targets, targetsRx := async.NewWatch([]sessiontypes.RelaySessionTarget{})
	commandsTx, commands := async.NewMpsc[ManagerCommand](32)
	launches := async.NewUnbounded[StartingEvent]()
	var committed *async.WatchCell[store.CommittedPublication]
	if store.DatabaseWriterInstalled() {
		feed, err := store.SubscribeCommittedState()
		if err != nil {
			return nil, err
		}
		committed = feed
	}
	updatesTx, updatesRx := CoalescedUpdateChannel()
	updatesTx.Delegation = delegation
	updatesTx.History = history
	sessionGate := updatesTx.SessionGate
	credentialWakes := updatesTx.CredentialWakes
	sessionCPU := updatesTx.CPU.Subscribe()
	modelPolicies := updatesTx.ModelPolicies
	harnessFailure := updatesTx.HarnessFailure
	guardianStage1 := updatesTx.GuardianStage1
	guardianStats := updatesTx.GuardianStats
	syncRepositories := updatesTx.SyncRepositories
	keepS3Sync := updatesTx.KeepS3Sync
	shutdownTx, shutdownRx := async.NewOneshot[struct{}]()
	manager := &sessionManager{
		ctx:            ctx,
		starting:       NewStartingSessions(),
		actors:         map[string]ActorRegistration{},
		tasks:          async.NewJoinSet[string](),
		desired:        map[string]sessiontypes.RelaySessionTarget{},
		panickedActors: map[string]sessiontypes.RelaySessionTarget{},
		waiters:        map[string][]*async.OneshotSender[async.Result[*ManagedSessionHandle]]{},
		targets:        targetsRx,
		commands:       commands,
		launches:       launches,
		committed:      committed,
		updates:        updatesTx,
		shutdown:       shutdownRx,
		wake:           updatesRx.Wake,
	}
	task := core.Spawn(func() struct{} {
		manager.run()
		return struct{}{}
	})
	return &SessionManagerChannels{
		SessionCPU: sessionCPU,
		Targets:    targets,
		Control: SessionManagerControl{
			SessionGate:        sessionGate,
			CredentialWakes:    credentialWakes,
			HarnessFailure:     harnessFailure,
			MissingTarget:      updatesTx.MissingTarget,
			SessionUnreachable: updatesTx.SessionUnreachable,
			DeadWorkerPark:     updatesTx.DeadWorkerPark,
			GuardianStage1:     guardianStage1,
			GuardianStats:      guardianStats,
			SyncRepositories:   syncRepositories,
			KeepS3Sync:         keepS3Sync,
			ModelPolicies:      modelPolicies,
			SessionCPU:         sessionCPU.Clone(),
			Commands:           commandsTx,
			Launches:           launches,
		},
		Updates:  updatesRx,
		Shutdown: &SessionManagerShutdown{Signal: shutdownTx, Task: task},
	}, nil
}

// sessionManager is the manager task: the one owner of the actor table, the
// join set below it, the desired targets, the waiters for a session's actor
// and the guarded launches. Everything else asks it through a channel.
type sessionManager struct {
	ctx      context.Context
	starting *StartingSessions
	actors   map[string]ActorRegistration
	tasks    *async.JoinSet[string]
	desired  map[string]sessiontypes.RelaySessionTarget
	// panickedActors holds each session's target identity after its actor
	// panicked, until the target changes or leaves the desired set.
	panickedActors map[string]sessiontypes.RelaySessionTarget
	waiters        map[string][]*async.OneshotSender[async.Result[*ManagedSessionHandle]]
	targets        *async.WatchReceiver[[]sessiontypes.RelaySessionTarget]
	commands       *async.MpscReceiver[ManagerCommand]
	launches       *async.Unbounded[StartingEvent]
	// committed is the durable state feed; nil when this process has no
	// database writer.
	committed *async.WatchCell[store.CommittedPublication]
	updates   CoalescedUpdateSender
	shutdown  *async.OneshotReceiver[struct{}]
	// wake is the receiver of the update feed; closing it tells the feed's
	// consumer the manager stopped (Rust drops the last sender).
	wake *async.MpscReceiver[struct{}]
}

// reconcileToLatest reconciles the actors against targets, the newest value
// the watch published, and answers the waiters that this settles.
func (m *sessionManager) reconcileToLatest(latest []sessiontypes.RelaySessionTarget) {
	previous := m.desired
	m.desired = TargetMap(latest)
	reconcileActors(m.ctx, m.desired, m.actors, m.tasks, m.updates, m.panickedActors)
	notifySessionWaiters(m.waiters, m.actors, m.desired, previous)
}

func (m *sessionManager) run() {
	defer m.close()
	var feedChanged <-chan struct{}
	stopFeed := func() {}
	if m.committed != nil {
		// Subscribe before any read, so a publication between the read and
		// the next wait still wakes the loop (`borrow_and_update`).
		feedChanged, stopFeed = m.committed.Subscribe()
	}
	defer func() { stopFeed() }()
	for {
		var tasksReady <-chan struct{}
		if !m.tasks.IsEmpty() {
			tasksReady = m.tasks.Ready()
		}
		select {
		case <-m.shutdown.Ready():
			return
		case <-m.ctx.Done():
			return
		case <-m.targets.ChangedReady():
			if err := m.targets.Changed(m.ctx); err != nil {
				return
			}
			m.reconcileToLatest(m.targets.Borrow())
		case <-m.launches.Ready():
			event, ok, closed := m.launches.TryRecv()
			if !ok {
				if closed {
					return
				}
				continue
			}
			if !m.startingEvent(event) {
				return
			}
		case <-feedChanged:
			stopFeed()
			feedChanged, stopFeed = m.committed.Subscribe()
			publication := m.committed.Borrow()
			if publication.Err != "" {
				slog.Error("launch registration lost its durable state feed", "error", publication.Err)
				return
			}
			m.starting.ReconcileCommitted(&publication.State.State)
			m.starting.ReconcileAttached(func(sessionID string) (uint32, bool) {
				actor, ok := m.actors[sessionID]
				if !ok {
					return 0, false
				}
				view := actor.View.Borrow()
				protocol := store.PublishedWorkerRelayProtocol(view.Snapshot)
				if protocol == nil {
					return 0, false
				}
				return *protocol, true
			})
		case <-m.commands.Ready():
			command, ok, closed := m.commands.TryRecv()
			if !ok {
				if closed {
					return
				}
				continue
			}
			m.handleCommand(command)
		case <-tasksReady:
			joined, ok := m.tasks.TryJoinNext()
			if !ok {
				continue
			}
			m.actorTaskEnded(joined)
		}
	}
}

// startingEvent hands one launch registration message to the guarded
// launches; false when the durable state feed is lost and the manager must
// stop.
func (m *sessionManager) startingEvent(event StartingEvent) bool {
	var view *client.ManagedSessionView
	if route, ok := event.(StartingEventRoute); ok {
		if actor, found := m.actors[route.SessionID]; found {
			borrowed := actor.View.Borrow()
			view = &borrowed
		}
	}
	if m.committed == nil {
		m.starting.Event(event, view, nil)
		return true
	}
	publication := m.committed.Borrow()
	if publication.Err != "" {
		slog.Error("launch registration lost its durable state feed", "error", publication.Err)
		// The event's reply is dropped with it, as Rust drops the event.
		dropStartingEvent(event)
		return false
	}
	m.starting.Event(event, view, publication.State)
	return true
}

func (m *sessionManager) handleCommand(command ManagerCommand) {
	switch command := command.(type) {
	case ManagerCommandSession:
		handle, _ := activeActorHandle(command.SessionID, m.actors, m.desired)
		if !command.Reply.Send(handle) {
			slog.Debug("session lookup receiver was already closed", "session_id", command.SessionID, "operation", "session_lookup")
		}
	case ManagerCommandWaitForSession:
		if changed, _ := m.targets.HasChanged(); changed {
			m.reconcileToLatest(m.targets.BorrowAndUpdate())
		}
		if handle, ok := activeActorHandle(command.SessionID, m.actors, m.desired); ok {
			if !command.Reply.Send(async.Result[*ManagedSessionHandle]{Value: handle}) {
				slog.Debug("session waiter receiver was already closed", "session_id", command.SessionID, "operation", "wait_for_session_ready")
			}
		} else {
			m.waiters[command.SessionID] = append(m.waiters[command.SessionID], command.Reply)
		}
	}
}

// actorTaskEnded handles one finished actor task: it leaves the table, and
// the actors are reconciled against the newest targets, so an intermediate
// replacement is never started.
func (m *sessionManager) actorTaskEnded(joined async.JoinResult[string]) {
	removed, found := RemoveActorTask(m.actors, joined.ID)
	switch {
	case joined.Err == nil:
		if found && removed != joined.Value {
			slog.Error("session relay actor completed under the wrong registration",
				"completed_session_id", joined.Value, "registered_session_id", removed)
		}
		m.reconcileToLatest(m.targets.Borrow())
	case errors.Is(joined.Err, async.ErrAborted):
		m.reconcileToLatest(m.targets.Borrow())
		slog.Warn("cancelled session relay actor was replaced", "session_id", removed)
	default:
		if found {
			if target, wanted := m.desired[removed]; wanted {
				if m.panickedActors == nil {
					m.panickedActors = map[string]sessiontypes.RelaySessionTarget{}
				}
				m.panickedActors[removed] = target
			}
		}
		m.reconcileToLatest(m.targets.Borrow())
		if found {
			slog.Error("session relay actor failed", "session_id", removed, "error", joined.Err)
		} else {
			slog.Error("session relay actor failed", "error", joined.Err)
		}
	}
}

// close ends the manager: its actors retire, then everything that can still
// be waited on is told the manager is gone.
func (m *sessionManager) close() {
	ShutdownSessionActors(m.ctx, m.actors, m.tasks)
	// Dropping the receivers closes the channels: whoever still holds a
	// sender fails its send, and a reply nobody will answer is dropped so its
	// caller stops waiting.
	m.targets.Close()
	m.commands.Close()
	for {
		command, ok, _ := m.commands.TryRecv()
		if !ok {
			break
		}
		switch command := command.(type) {
		case ManagerCommandSession:
			command.Reply.Drop()
		case ManagerCommandWaitForSession:
			command.Reply.Drop()
		}
	}
	m.launches.Close()
	for {
		event, ok, _ := m.launches.TryRecv()
		if !ok {
			break
		}
		dropStartingEvent(event)
	}
	for _, replies := range m.waiters {
		for _, reply := range replies {
			reply.Drop()
		}
	}
	m.waiters = nil
	m.shutdown.Drop()
	m.wake.Close()
	// The manager owns the delegation sender (Rust moves it in): its end,
	// with the actors' publishers already gone, closes the feed.
	if m.updates.Delegation != nil {
		m.updates.Delegation.Close()
	}
}

// dropStartingEvent is Rust dropping a launch message unanswered: its reply
// sender closes, so the sender of the event sees the manager gone.
func dropStartingEvent(event StartingEvent) {
	switch event := event.(type) {
	case StartingEventRestore:
		event.Reply.Drop()
	case StartingEventRegister:
		event.Reply.Drop()
	case StartingEventPublished:
		event.Reply.Drop()
	case StartingEventRoute:
		event.Reply.Drop()
	case StartingEventAborted:
	}
}

// ShutdownSessionActors asks every actor to retire, waits the shutdown grace
// for them to end, and aborts what is left.
func ShutdownSessionActors(ctx context.Context, actors map[string]ActorRegistration, tasks *async.JoinSet[string]) {
	for _, actor := range actors {
		actor.Retirement.SendReplace(true)
	}
	clear(actors)

	// The wait outlives a cancelled ctx: the actors below it are ending too.
	ctx = context.WithoutCancel(ctx)
	graceful, cancel := context.WithTimeout(ctx, sessionManagerShutdownGrace)
	for {
		joined, ok := tasks.JoinNext(graceful)
		if !ok {
			break
		}
		if joined.Err != nil && !errors.Is(joined.Err, async.ErrAborted) {
			slog.Error("session relay actor failed during shutdown", "error", joined.Err)
		}
	}
	cancel()
	if tasks.IsEmpty() {
		return
	}

	slog.Warn("session relay actors did not stop before the shutdown deadline; aborting them",
		"timeout_ms", sessionManagerShutdownGrace.Milliseconds())
	aborted := tasks.Len()
	aborting := time.Now()
	tasks.AbortAll()
	for {
		joined, ok := tasks.JoinNext(ctx)
		if !ok {
			break
		}
		if joined.Err != nil && !errors.Is(joined.Err, async.ErrAborted) {
			slog.Error("session relay actor failed while being aborted", "error", joined.Err)
		}
	}
	// An abort lands only when the actor next checks its context, so a slow
	// one here means an actor was busy without yielding.
	slog.Info("aborted session relay actors stopped",
		"aborted", aborted, "duration_ms", time.Since(aborting).Milliseconds())
}

func activeActorHandle(sessionID string, actors map[string]ActorRegistration, desiredTargets map[string]sessiontypes.RelaySessionTarget) (*ManagedSessionHandle, bool) {
	actor, ok := actors[sessionID]
	if !ok || actor.Commands.IsClosed() {
		return nil, false
	}
	desired, wanted := desiredTargets[sessionID]
	if !wanted || !actor.Target.SameActorIdentity(&desired) {
		return nil, false
	}
	return &ManagedSessionHandle{
		controlWait: actor.controlWait,
		SessionID:   sessionID,
		Commands:    actor.Commands,
		Releases:    actor.Releases,
		View:        actor.View.Reader(),
	}, true
}

func notifySessionWaiters(waiters map[string][]*async.OneshotSender[async.Result[*ManagedSessionHandle]], actors map[string]ActorRegistration, desiredTargets map[string]sessiontypes.RelaySessionTarget, prevDesired map[string]sessiontypes.RelaySessionTarget) {
	for sessionID := range prevDesired {
		if _, wanted := desiredTargets[sessionID]; wanted {
			continue
		}
		pending, waiting := waiters[sessionID]
		if !waiting {
			continue
		}
		delete(waiters, sessionID)
		for _, reply := range pending {
			reply.Send(async.Result[*ManagedSessionHandle]{Err: fmt.Errorf("session %s was removed before its actor became ready", sessionID)})
		}
	}
	type readyWaiter struct {
		sessionID string
		handle    *ManagedSessionHandle
	}
	var ready []readyWaiter
	for sessionID := range waiters {
		if handle, ok := activeActorHandle(sessionID, actors, desiredTargets); ok {
			ready = append(ready, readyWaiter{sessionID: sessionID, handle: handle})
		}
	}
	for _, waiter := range ready {
		pending := waiters[waiter.sessionID]
		delete(waiters, waiter.sessionID)
		for _, reply := range pending {
			reply.Send(async.Result[*ManagedSessionHandle]{Value: waiter.handle.Clone()})
		}
	}
}
