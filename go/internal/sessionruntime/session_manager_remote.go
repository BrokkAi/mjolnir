// Port of mj-session-runtime/src/session_manager/remote.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func ReconcileActionFor(actor *sessiontypes.RelaySessionTarget, desired *sessiontypes.RelaySessionTarget) ReconcileAction {
	switch {
	case actor == nil && desired == nil:
		return ReconcileActionIdle
	case actor == nil:
		return ReconcileActionSpawn
	case desired != nil && actor.SameActorIdentity(desired):
		return ReconcileActionKeep
	}
	return ReconcileActionRetire
}

func TargetMap(targets []sessiontypes.RelaySessionTarget) map[string]sessiontypes.RelaySessionTarget {
	mapped := make(map[string]sessiontypes.RelaySessionTarget, len(targets))
	for _, target := range targets {
		mapped[target.SessionID] = target
	}
	return mapped
}

// RemoveActorTask removes the registration whose actor task id finished and
// returns its session id, if any.
func RemoveActorTask(actors map[string]ActorRegistration, taskID uint64) (string, bool) {
	// The registrations are searched in session order, as a BTreeMap is.
	for _, sessionID := range sortedKeys(actors) {
		if actors[sessionID].Abort.ID() == taskID {
			delete(actors, sessionID)
			return sessionID, true
		}
	}
	return "", false
}

// sortedKeys are a map's keys in order, the order a BTreeMap iterates in.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// ReconcileActors starts, keeps and retires actors so they match targets. The
// manager task is the only caller: it owns actors and tasks.
func ReconcileActors(ctx context.Context, targets map[string]sessiontypes.RelaySessionTarget, actors map[string]ActorRegistration, tasks *async.JoinSet[string], updates CoalescedUpdateSender) {
	reconcileActors(ctx, targets, actors, tasks, updates, nil)
}

// reconcileActors is ReconcileActors with a map of target identities whose
// actor panicked. A matching target is not respawned until its identity
// changes or disappears from targets.
func reconcileActors(ctx context.Context, targets map[string]sessiontypes.RelaySessionTarget, actors map[string]ActorRegistration, tasks *async.JoinSet[string], updates CoalescedUpdateSender, panicked map[string]sessiontypes.RelaySessionTarget) {
	for _, sessionID := range sortedKeys(panicked) {
		if _, wanted := targets[sessionID]; !wanted {
			delete(panicked, sessionID)
		}
	}
	// A completed or cancelled task closes its command receiver before the
	// JoinSet completion necessarily wins the manager's select. Do not let
	// that dead registration suppress the replacement this reconciliation is
	// responsible for starting. Task-ID-aware completion cleanup keeps the old
	// completion from removing the replacement later.
	for sessionID, actor := range actors {
		if actor.Commands.IsClosed() {
			slog.Warn("replacing stopped session relay actor", "session_id", sessionID)
			delete(actors, sessionID)
		}
	}

	for _, sessionID := range sortedKeys(actors) {
		actor := actors[sessionID]
		desired, wanted := targets[sessionID]
		var desiredTarget *sessiontypes.RelaySessionTarget
		if wanted {
			desiredTarget = &desired
		}
		retiring := ReconcileActionFor(actor.Target, desiredTarget) == ReconcileActionRetire
		if !retiring && desiredTarget != nil && !core.ValueEqual(*actor.Target, *desiredTarget) {
			actor.WorkerRecovery.SendReplace(desired.WorkerRecovery)
			target := desired
			actor.Target = &target
			actors[sessionID] = actor
		}
		actor.Retirement.SendReplace(retiring)
	}

	for _, sessionID := range sortedKeys(targets) {
		target := targets[sessionID]
		var current *sessiontypes.RelaySessionTarget
		if actor, running := actors[sessionID]; running {
			current = actor.Target
		}
		if ReconcileActionFor(current, &target) != ReconcileActionSpawn {
			continue
		}
		if blocked, ok := panicked[sessionID]; ok {
			if blocked.SameActorIdentity(&target) {
				continue
			}
			delete(panicked, sessionID)
		}
		actorTx, actorRx := async.NewMpsc[ActorCommand](32)
		releases := async.NewUnbounded[ReturnedConnection]()
		retirementTx, retirementRx := async.NewWatch(false)
		workerRecoveryTx, workerRecoveryRx := async.NewWatch(target.WorkerRecovery)
		sessionView := async.NewWatchCell(client.ManagedSessionView{})
		actorUpdates := updates.ForActor(sessionID)
		actorUpdates.controlWait = &actorControlWait{}
		if updates.Delegation != nil {
			actorUpdates.Observer = updates.Delegation.Register(sessionID)
		}
		taskTarget := target
		taskID := sessionID
		abort := tasks.Spawn(ctx, func(ctx context.Context) string {
			RunSessionActor(ctx, taskTarget, actorRx, releases, retirementRx, sessionView, actorUpdates, workerRecoveryRx)
			return taskID
		})
		registered := target
		actors[sessionID] = ActorRegistration{
			controlWait:    actorUpdates.controlWait,
			Target:         &registered,
			WorkerRecovery: workerRecoveryTx,
			Commands:       actorTx,
			Releases:       releases,
			Retirement:     retirementTx,
			View:           sessionView,
			Abort:          abort,
		}
	}
}

func RunRemoteSessionActor(ctx context.Context, sessionID string, commands *async.MpscReceiver[ActorCommand], requests async.MpscSender[RemoteSessionRequest]) {
	queue := NewActorCommandQueue(commands, sessionID)
	runRemoteSessionActorInner(ctx, sessionID, queue, requests)
}

func runRemoteSessionActorInner(ctx context.Context, sessionID string, commands *ActorCommandQueue, requests async.MpscSender[RemoteSessionRequest]) {
	// The queue closes and drains when the actor ends, as dropping it does.
	defer commands.Close()
	for {
		// A cancelled actor takes no further command: what is queued stays
		// queued until the queue drains, as it does when Rust drops the
		// actor's future.
		if ctx.Err() != nil {
			return
		}
		command, ok := commands.Receiver().Recv(ctx)
		if !ok {
			return
		}
		var request RemoteSessionRequest
		switch command := command.(type) {
		case ActorCommandSubmit:
			remoteReply, result := async.NewOneshot[ClientSubmitReply]()
			reply := command.Reply
			go func() {
				answer, err := result.Recv(ctx)
				if err != nil {
					failure := client.SubmitFailureFrom("remote submit receiver stopped")
					answer = ClientSubmitReply{Failure: &failure}
				}
				submit := SubmitReply{Ordinal: answer.Ordinal}
				if answer.Failure != nil {
					failure := SubmitFailureFromClient(*answer.Failure)
					submit.Failure = &failure
				}
				reply.Send(submit)
			}()
			request = RemoteSessionRequestSubmit{
				SessionID: sessionID,
				CommandID: command.CommandID,
				Command:   command.Command,
				Reply:     remoteReply,
			}
		case ActorCommandTriggerLiveSync:
			continue
		case ActorCommandFinalLiveSync:
			command.selection.Release()
			command.Reply.Send(async.Result[FinalSyncReceipt]{Err: errors.New("final live sync requires the controller daemon")})
			continue
		case ActorCommandSync:
			request = RemoteSessionRequestSync{SessionID: sessionID, Reply: command.Reply}
		case ActorCommandRespondElicitation:
			request = RemoteSessionRequestRespondElicitation{
				SessionID:     sessionID,
				ElicitationID: command.ElicitationID,
				Response:      command.Response,
				Reply:         command.Reply,
			}
		case ActorCommandStopBackgroundTask:
			request = RemoteSessionRequestStopBackgroundTask{
				IfIdle:           command.IfIdle,
				SessionID:        sessionID,
				BackgroundTaskID: command.BackgroundTaskID,
				Reply:            command.Reply,
			}
		case ActorCommandReviewer:
			request = RemoteSessionRequestReviewer{
				SessionID: sessionID,
				Role:      command.Role,
				Action:    command.Action,
				Reply:     command.Reply,
			}
		case ActorCommandInstallPromptContext:
			// Only the daemon that owns the relay can install context, and
			// only a session it started is ever restored into.
			command.Reply.Send(errors.New("prompt context can be installed only inside the controller daemon"))
			continue
		case ActorCommandLease:
			command.Reply.Send(async.Result[*ManagedSessionLease]{Err: errors.New("relay connection leases are available only inside the controller daemon")})
			continue
		case ActorCommandRelayJob:
			command.Job.Refuse(errors.New("relay connection jobs run only inside the controller daemon"))
			continue
		default:
			slog.Error("remote session actor met an unknown command", "session_id", sessionID, "command", fmt.Sprintf("%T", command))
			continue
		}
		if err := requests.Send(ctx, request); err != nil {
			RemoteSessionRequestReject(request, "controller daemon request bridge stopped")
			return
		}
	}
}

func SpawnRemoteActor(ctx context.Context, sessionID string, view client.ManagedSessionView, requests async.MpscSender[RemoteSessionRequest], actors map[string]RemoteActorRegistration, updates CoalescedUpdateSender) {
	actorTx, actorRx := async.NewMpsc[ActorCommand](32)
	releases := async.NewUnbounded[ReturnedConnection]()
	actorCtx, cancel := context.WithCancel(ctx)
	sessionView := async.NewWatchCell(view)
	go func() {
		RunRemoteSessionActor(actorCtx, sessionID, actorRx, requests)
		// The manager publishes the view until it retires the actor, even
		// when the actor stopped taking commands earlier. Closing here, after
		// the command queue, means whoever wakes on the closed view already
		// finds the handle stopped.
		<-actorCtx.Done()
		sessionView.Close()
	}()
	actors[sessionID] = RemoteActorRegistration{
		Commands: actorTx,
		Releases: releases,
		View:     sessionView,
		Abort:    async.NewAbortHandle(cancel),
	}
	updates.Send(SessionManagerUpdate{SessionID: sessionID, View: view})
}

// remoteManager is the remote manager task: the one owner of the remote actor
// table, the desired targets, the latest published views, the waiters for a
// session's actor and the guarded launches.
type remoteManager struct {
	ctx      context.Context
	starting *StartingSessions
	actors   map[string]RemoteActorRegistration
	// latest holds the reseed view of every live target.
	latest   map[string]client.ManagedSessionView
	desired  map[string]sessiontypes.RelaySessionTarget
	waiters  map[string][]*async.OneshotSender[async.Result[*ManagedSessionHandle]]
	targets  *async.WatchReceiver[[]sessiontypes.RelaySessionTarget]
	commands *async.MpscReceiver[ManagerCommand]
	launches *async.Unbounded[StartingEvent]
	// committed is the durable state feed; nil when this process has no
	// database writer.
	committed *async.WatchCell[store.CommittedPublication]
	updates   CoalescedUpdateSender
	published *async.Unbounded[RemoteManagerUpdate]
	requests  async.MpscSender[RemoteSessionRequest]
	shutdown  *async.OneshotReceiver[struct{}]
	wake      *async.MpscReceiver[struct{}]
}

func remoteHandle(sessionID string, actor RemoteActorRegistration) *ManagedSessionHandle {
	return &ManagedSessionHandle{
		SessionID: sessionID,
		Commands:  actor.Commands,
		Releases:  actor.Releases,
		View:      actor.View.Reader(),
	}
}

// answerWaiters hands the handle of a session's actor to everyone waiting for
// it.
func (m *remoteManager) answerWaiters(sessionID string) {
	actor, running := m.actors[sessionID]
	if !running {
		return
	}
	pending, waiting := m.waiters[sessionID]
	if !waiting {
		return
	}
	delete(m.waiters, sessionID)
	for _, reply := range pending {
		reply.Send(async.Result[*ManagedSessionHandle]{Value: remoteHandle(sessionID, actor)})
	}
}

// reconcile takes latest as the desired targets: waiters of a removed session
// are told so, actors of removed targets stop, and a missing actor of a
// target with a published view is started.
func (m *remoteManager) reconcile(latest []sessiontypes.RelaySessionTarget) {
	previous := m.desired
	m.desired = TargetMap(latest)
	for _, sessionID := range sortedKeys(previous) {
		if _, wanted := m.desired[sessionID]; wanted {
			continue
		}
		if pending, waiting := m.waiters[sessionID]; waiting {
			delete(m.waiters, sessionID)
			for _, reply := range pending {
				reply.Send(async.Result[*ManagedSessionHandle]{Err: fmt.Errorf("session %s was removed before its actor became ready", sessionID)})
			}
		}
	}
	for sessionID, actor := range m.actors {
		if _, wanted := m.desired[sessionID]; !wanted {
			actor.Abort.Abort()
			delete(m.actors, sessionID)
		}
	}
	// Drop the reseed view for every session that is no longer a live
	// target. `latest` is only ever inserted into otherwise, so without this
	// it keeps a full MaterializedSession per session ever seen: a slow
	// memory leak the actor reconciliation above does not cover.
	for sessionID := range m.latest {
		if _, wanted := m.desired[sessionID]; !wanted {
			delete(m.latest, sessionID)
		}
	}
	for _, sessionID := range sortedKeys(m.desired) {
		if _, running := m.actors[sessionID]; !running {
			if view, seen := m.latest[sessionID]; seen {
				SpawnRemoteActor(m.ctx, sessionID, view, m.requests, m.actors, m.updates)
			}
		}
		m.answerWaiters(sessionID)
	}
}

func (m *remoteManager) run() {
	defer m.close()
	var feedChanged <-chan struct{}
	stopFeed := func() {}
	if m.committed != nil {
		feedChanged, stopFeed = m.committed.Subscribe()
	}
	defer func() { stopFeed() }()
	for {
		select {
		case <-m.shutdown.Ready():
			return
		case <-m.ctx.Done():
			return
		case <-m.targets.ChangedReady():
			if err := m.targets.Changed(m.ctx); err != nil {
				return
			}
			m.reconcile(m.targets.Borrow())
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
		case <-m.published.Ready():
			update, ok, closed := m.published.TryRecv()
			if !ok {
				if closed {
					return
				}
				continue
			}
			publish, isPublish := update.(RemoteManagerUpdatePublish)
			if !isPublish {
				return
			}
			m.publish(publish.SessionID, publish.View)
		}
	}
}

// startingEvent hands one launch registration message to the guarded
// launches; false when the durable state feed is lost and the manager must
// stop.
func (m *remoteManager) startingEvent(event StartingEvent) bool {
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
		dropStartingEvent(event)
		return false
	}
	m.starting.Event(event, view, publication.State)
	return true
}

func (m *remoteManager) handleCommand(command ManagerCommand) {
	switch command := command.(type) {
	case ManagerCommandSession:
		var handle *ManagedSessionHandle
		if actor, found := m.actors[command.SessionID]; found {
			handle = remoteHandle(command.SessionID, actor)
		}
		command.Reply.Send(handle)
	case ManagerCommandWaitForSession:
		if changed, _ := m.targets.HasChanged(); changed {
			m.reconcile(m.targets.BorrowAndUpdate())
		}
		if _, wanted := m.desired[command.SessionID]; wanted {
			if actor, found := m.actors[command.SessionID]; found {
				command.Reply.Send(async.Result[*ManagedSessionHandle]{Value: remoteHandle(command.SessionID, actor)})
				return
			}
		}
		m.waiters[command.SessionID] = append(m.waiters[command.SessionID], command.Reply)
	}
}

// publish takes the daemon's latest view of a session.
func (m *remoteManager) publish(sessionID string, view client.ManagedSessionView) {
	m.latest[sessionID] = view
	if _, wanted := m.desired[sessionID]; !wanted {
		return
	}
	if actor, running := m.actors[sessionID]; running {
		PublishView(sessionID, view, actor.View, m.updates)
		return
	}
	SpawnRemoteActor(m.ctx, sessionID, view, m.requests, m.actors, m.updates)
	m.answerWaiters(sessionID)
}

// close ends the manager: its actors stop, then everything that can still be
// waited on is told the manager is gone.
func (m *remoteManager) close() {
	for _, actor := range m.actors {
		actor.Abort.Abort()
	}
	m.actors = nil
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
	m.published.Close()
	for _, replies := range m.waiters {
		for _, reply := range replies {
			reply.Drop()
		}
	}
	m.waiters = nil
	m.shutdown.Drop()
	m.wake.Close()
}

// SpawnRemoteSessionManager builds the read/control facade used by a control
// surface whose relay actors live in another process. Target updates still
// decide which session handles exist, while RemoteSessionPublisher supplies
// their latest views.
func SpawnRemoteSessionManager(ctx context.Context) (*RemoteSessionManagerChannels, error) {
	targetsTx, targetsRx := async.NewWatch([]sessiontypes.RelaySessionTarget{})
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
	sessionGate := updatesTx.SessionGate
	credentialWakes := updatesTx.CredentialWakes
	published := async.NewUnbounded[RemoteManagerUpdate]()
	requestsTx, requestsRx := async.NewMpsc[RemoteSessionRequest](64)
	shutdownTx, shutdownRx := async.NewOneshot[struct{}]()
	modelPolicies, _ := async.NewWatch(map[string]SessionModelPolicy{})
	_, sessionCPU := async.NewWatch(SessionCpuTable{})
	manager := &remoteManager{
		ctx:       ctx,
		starting:  NewStartingSessions(),
		actors:    map[string]RemoteActorRegistration{},
		latest:    map[string]client.ManagedSessionView{},
		desired:   map[string]sessiontypes.RelaySessionTarget{},
		waiters:   map[string][]*async.OneshotSender[async.Result[*ManagedSessionHandle]]{},
		targets:   targetsRx,
		commands:  commands,
		launches:  launches,
		committed: committed,
		updates:   updatesTx,
		published: published,
		requests:  requestsTx,
		shutdown:  shutdownRx,
		wake:      updatesRx.Wake,
	}
	task := core.Spawn(func() struct{} {
		manager.run()
		return struct{}{}
	})
	return &RemoteSessionManagerChannels{
		Targets: targetsTx,
		Control: SessionManagerControl{
			SessionGate:        sessionGate,
			CredentialWakes:    credentialWakes,
			HarnessFailure:     &async.OnceLock[HarnessFailureHandler]{},
			MissingTarget:      &async.OnceLock[MissingTargetHandler]{},
			SessionUnreachable: &async.OnceLock[func(string)]{},
			DeadWorkerPark:     &async.OnceLock[DeadWorkerPark]{},
			GuardianStage1:     &async.OnceLock[GuardianStage1]{},
			GuardianStats:      &async.OnceLock[GuardianStatsRecorder]{},
			SyncRepositories:   &async.OnceLock[SyncRepositoryProvider]{},
			KeepS3Sync:         &async.OnceLock[KeepS3SyncProvider]{},
			ModelPolicies:      modelPolicies,
			SessionCPU:         sessionCPU,
			Commands:           commandsTx,
			Launches:           launches,
		},
		Updates:   updatesRx,
		Shutdown:  &SessionManagerShutdown{Signal: shutdownTx, Task: task},
		Publisher: RemoteSessionPublisher{Updates: published},
		Requests:  &RemoteSessionRequests{Requests: requestsRx},
	}, nil
}
