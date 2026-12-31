// Port of mj-daemon/src/pollers/remote.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// SpawnRemoteDashboardWorkerPoller starts the remote session manager and the
// tasks that follow the daemon's runtime feed for workspaceID, starting from
// bootstrap, and hands back every feed they publish.
//
// The poller's task ends when the session manager's does: the owner calls
// the returned Shutdown, as Rust's dropping the poller drops it.
func SpawnRemoteDashboardWorkerPoller(workspaceID string, bootstrap wiretypes.RuntimeReplica) (daemonfeed.RemoteDashboardWorkerPoller, error) {
	channels, err := sessionruntime.SpawnRemoteSessionManager(context.Background())
	if err != nil {
		return daemonfeed.RemoteDashboardWorkerPoller{}, err
	}
	channels.Control.NameHistoryMessages = nameStoredMessages
	metadata := &bootstrap.Projection.Metadata
	alerts := async.NewUnbounded[daemonfeed.AlertBatch]()
	if err := alerts.Send(daemonfeed.AlertBatch{Sequence: metadata.AlertHighSequence, Events: nil}); err != nil {
		return daemonfeed.RemoteDashboardWorkerPoller{}, fmt.Errorf("initialize alert stream: %w", err)
	}
	alertSequence := metadata.AlertHighSequence
	reviews := async.NewWatchCell(metadata.Reviews)
	// heldDecisionCards is the deck the watch below was last given, kept as a
	// map so that an update that left the deck alone is told apart from one
	// that changed it without copying and sorting it.
	heldDecisionCards := bootstrap.Projection.DecisionCards
	decisionCards := async.NewWatchCell(core.SortedDecisionCards(heldDecisionCards))
	uiRequests := async.NewWatchCell(metadata.UIRequests)
	incarnation := bootstrap.Projection.Incarnation
	if bootstrap.Cursor != nil {
		incarnation = bootstrap.Cursor.Incarnation
	}
	notices := async.NewWatchCell(noticePublication(incarnation, metadata))
	quotas := async.NewWatchCell(daemonfeed.QuotaPublication{Incarnation: incarnation, Snapshot: metadata.Quotas.IntoInner()})
	capabilities := async.NewWatchCell(metadata.ProfileCapabilities.IntoInner())
	initialConfig := RuntimeLaunchConfigFrom(&bootstrap.Projection)
	initialConfig.Incarnation = incarnation
	config := async.NewWatchCell(initialConfig)
	initialNativeAgents := bootstrap.Projection.NativeAgents
	state := async.NewWatchCell(runtimeStateUpdate(bootstrap.Projection, core.SnapshotMap[string, core.NativeAgentView]{}))
	health := async.NewWatchCell(daemonfeed.RuntimeFeedHealth{})
	var initialScope map[string]struct{}
	if bootstrap.Cursor != nil {
		initialScope = maps.Clone(map[string]struct{}(bootstrap.Cursor.SubagentParents))
	}
	if initialScope == nil {
		initialScope = map[string]struct{}{}
	}
	scopes := async.NewWatchCell(initialScope)
	managerTask := channels.Shutdown.Task
	requests := channels.Requests
	targets := channels.Targets
	publisher := channels.Publisher
	poller := daemonfeed.RemoteDashboardWorkerPoller{
		Alerts:              alerts,
		Updates:             channels.Updates,
		Control:             channels.Control,
		Shutdown:            channels.Shutdown,
		State:               state,
		SubagentParents:     scopes,
		Reviews:             reviews,
		Notices:             notices,
		DecisionCards:       decisionCards,
		UIRequests:          uiRequests,
		Quotas:              quotas,
		ProfileCapabilities: capabilities,
		Config:              config,
		Health:              health,
	}
	goLogged("remote dashboard worker poller", func() {
		// The feeds end with this task, as Rust's senders drop with it: a
		// consumer waiting on one sees the sending side gone.
		defer func() {
			alerts.Close()
			reviews.Close()
			notices.Close()
			uiRequests.Close()
			quotas.Close()
			capabilities.Close()
			config.Close()
			state.Close()
			health.Close()
		}()
		ensurePublishedAlertSequence(&bootstrap)
		replica := async.NewMutex(bootstrap)
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		mirror := remoteSessionMirror{}
		if err := mirror.update(ctx, targets, publisher, &bootstrap.Projection); err != nil {
			return
		}
		// The feed finishes a snapshot's readers before the next poll.
		// Reuse the connection that fetched that snapshot for all its tails.
		var source runtimeSource
		feed := spawnRuntimeFeedWith(workspaceID,
			func(ctx context.Context, _ string, revision uint64) (wiretypes.RuntimeProjection, error) {
				return source.poll(ctx, replica, revision, scopes)
			},
			func(ctx context.Context, sessionID string) (storedProjection, error) {
				return source.loadTail(ctx, replica, sessionID)
			})
		defer feed.Drop()
		native := &nativeAgentLoader{}
		defer native.Close()
		native.UpdateSnapshot(initialNativeAgents)
		order := sessionruntime.NewSessionRequestOrder()
		defer order.Close()
		// The requests and the feed's updates are waited on by the goroutines
		// that forward them, so this loop is the one place that decides on
		// each, one at a time.
		type update struct {
			value RuntimeFeedUpdate
			ok    bool
		}
		requestEvents := make(chan sessionruntime.RemoteSessionRequest)
		updateEvents := make(chan update)
		var feeders sync.WaitGroup
		defer feeders.Wait()
		defer stop()
		feeders.Add(2)
		go func() {
			defer feeders.Done()
			for {
				request, ok := requests.Recv(ctx)
				if !ok {
					return
				}
				select {
				case requestEvents <- request:
				case <-ctx.Done():
					return
				}
			}
		}()
		go func() {
			defer feeders.Done()
			for {
				next, ok := feed.Updates.Recv(ctx)
				select {
				case updateEvents <- update{value: next, ok: ok}:
				case <-ctx.Done():
					return
				}
				if !ok {
					return
				}
			}
		}()
		for {
			native.StartReads()
			var nativeReady <-chan struct{}
			if native.HasWork() {
				nativeReady = native.Ready()
			}
			select {
			case <-managerTask.Done():
				return
			case <-nativeReady:
				native.Settle()
				views := native.ViewsSnapshot()
				state.SendIfModified(func(current *daemonfeed.RuntimeStateUpdate) bool {
					if current.NativeAgents.Equal(views, deepEqualValues[core.NativeAgentView]) {
						return false
					}
					current.NativeAgents = views
					return true
				})
				health.SendIfModified(func(current *daemonfeed.RuntimeFeedHealth) bool {
					message, failed := native.Error()
					var nativeError *string
					if failed {
						nativeError = &message
					}
					if optionalStringEqual(current.NativeError, nativeError) {
						return false
					}
					current.NativeError = nativeError
					return true
				})
			case request := <-requestEvents:
				order.Dispatch(request, forwardRemoteSessionRequest)
			case next := <-updateEvents:
				if !next.ok {
					message := "Session updates stopped; reconnect to the controller."
					health.SendModify(func(current *daemonfeed.RuntimeFeedHealth) { current.RefreshError = &message })
					return
				}
				switch update := next.value.(type) {
				case RuntimeFeedUpdateSnapshot:
					snapshot := update.Value
					if err := mirror.update(ctx, targets, publisher, snapshot); err != nil {
						return
					}
					metadata := &snapshot.Metadata
					if err := publishAlerts(alerts, &alertSequence, metadata); err != nil {
						return
					}
					publishRuntimeLaunchConfig(config, RuntimeLaunchConfigFrom(snapshot))
					native.UpdateSnapshot(snapshot.NativeAgents)
					health.SendIfModified(func(current *daemonfeed.RuntimeFeedHealth) bool {
						recovered := current.RefreshError != nil
						current.RefreshError = nil
						message, failed := native.Error()
						var nativeError *string
						if failed {
							nativeError = &message
						}
						changed := !optionalStringEqual(current.NativeError, nativeError)
						current.NativeError = nativeError
						return recovered || changed
					})
					publishRuntimeState(state, runtimeStateUpdate(*snapshot, native.ViewsSnapshot()))
					sendIfChanged(reviews, metadata.Reviews)
					sendIfChanged(capabilities, metadata.ProfileCapabilities.IntoInner())
					sendIfChanged(notices, noticePublication(snapshot.Incarnation, metadata))
					publishDecisionCards(&heldDecisionCards, snapshot.DecisionCards, decisionCards)
					sendIfChanged(uiRequests, metadata.UIRequests)
					sendIfChanged(quotas, daemonfeed.QuotaPublication{Incarnation: snapshot.Incarnation, Snapshot: metadata.Quotas.IntoInner()})
				case RuntimeFeedUpdateSession:
					if err := publisher.Publish(ctx, update.SessionID, *update.View); err != nil {
						return
					}
				case RuntimeFeedUpdateError:
					health.SendIfModified(func(current *daemonfeed.RuntimeFeedHealth) bool {
						if current.RefreshError != nil && *current.RefreshError == update.Value {
							return false
						}
						slog.Warn("could not refresh sessions from controller daemon", "error", update.Value)
						message := update.Value
						current.RefreshError = &message
						return true
					})
				}
			}
		}
	})
	return poller, nil
}

func noticePublication(incarnation string, metadata *wiretypes.RuntimeMetadata) daemonfeed.NoticePublication {
	return daemonfeed.NoticePublication{
		Incarnation:        incarnation,
		Notices:            metadata.Notices,
		CreationNoticeIDs:  metadata.CreationNoticeIDs,
		StagingWarning:     metadata.StagingWarning,
		StartupDiagnostics: metadata.StartupDiagnostics,
	}
}

func optionalStringEqual(a, b *string) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// Only a new frontier or a nonempty batch can wake the alert consumer.
func publishAlerts(tx *async.Unbounded[daemonfeed.AlertBatch], previous *uint64, metadata *wiretypes.RuntimeMetadata) error {
	if *previous == metadata.AlertHighSequence && len(metadata.AlertEvents) == 0 {
		return nil
	}
	events := slices.Clone(metadata.AlertEvents)
	if err := tx.Send(daemonfeed.AlertBatch{Sequence: metadata.AlertHighSequence, Events: events}); err != nil {
		return fmt.Errorf("publish alert stream: %w", err)
	}
	*previous = metadata.AlertHighSequence
	return nil
}

// Every send on these watches wakes the dashboard loop, and the daemon
// republishes the whole snapshot whenever any session moves. Sending only
// what changed keeps a streaming session from waking the surface for
// reviews, notices, or quotas it already has.
// publishDecisionCards gives target the deck next, in display order, when it
// differs from the deck held. An unchanged deck is not copied or sorted: one
// that shares its tree with the held deck is equal at once, and one that does
// not but holds the same cards is adopted, so the updates after it share its
// tree.
func publishDecisionCards(held *core.SnapshotMap[string, core.DecisionCard], next core.SnapshotMap[string, core.DecisionCard], target *async.WatchCell[[]core.DecisionCard]) bool {
	changed := !held.Equal(next, server.DecisionCardWireEqual)
	if changed {
		sendIfChanged(target, core.SortedDecisionCards(next))
	}
	*held = next
	return changed
}

func sendIfChanged[T any](tx *async.WatchCell[T], value T) bool {
	return tx.SendIfModified(func(current *T) bool {
		if reflect.DeepEqual(*current, value) {
			return false
		}
		*current = value
		return true
	})
}

func runtimeStateUpdate(snapshot wiretypes.RuntimeProjection, nativeAgents core.SnapshotMap[string, core.NativeAgentView]) daemonfeed.RuntimeStateUpdate {
	metadata := snapshot.Metadata
	return daemonfeed.RuntimeStateUpdate{
		SubagentParents:          maps.Clone(map[string]struct{}(snapshot.SubagentParents)),
		LaunchPreferences:        metadata.LaunchPreferences,
		ContainerSizes:           metadata.ContainerSizes,
		OperatorPresence:         metadata.OperatorPresence,
		NativeAgents:             nativeAgents,
		SessionCPU:               snapshot.SessionCPU,
		WorkspaceNames:           metadata.WorkspaceNames,
		DefaultWorkspaceExists:   metadata.DefaultWorkspaceExists,
		Revision:                 snapshot.Revision,
		Records:                  snapshot.Records,
		Sessions:                 snapshot.Sessions,
		Verdicts:                 snapshot.Verdicts,
		Lifecycles:               metadata.Lifecycles,
		WakingSessions:           metadata.WakingSessions,
		Moves:                    snapshot.Moves,
		Subagents:                snapshot.Subagents,
		EnvironmentOwners:        snapshot.EnvironmentOwners,
		LaunchRecency:            metadata.LaunchRecency.IntoInner(),
		FormHolders:              metadata.FormHolders,
		SessionAttention:         metadata.SessionAttention,
		PriorityNotifications:    snapshot.PriorityNotifications,
		PriorityActivity:         snapshot.PriorityActivity,
		NotificationCards:        metadata.NotificationCards,
		UnreadFrontiers:          metadata.UnreadFrontiers,
		NotificationDismissals:   metadata.NotificationDismissals,
		RecentLaunch:             metadata.RecentLaunch,
		ContainerUpgradeSessions: maps.Clone(map[string]struct{}(metadata.ContainerUpgradeSessions)),
		FailedLaunchRetries:      maps.Clone(map[string]struct{}(metadata.FailedLaunchRetries)),
		HostCapacities:           metadata.HostCapacities.IntoInner(),
		Storage:                  metadata.Storage.IntoInner(),
		ContainerCapacities:      metadata.ContainerCapacities.IntoInner(),
	}
}

// runtimeStateUpdateEqual is daemonfeed.RuntimeStateUpdate's derived PartialEq.
func runtimeStateUpdateEqual(a, b *daemonfeed.RuntimeStateUpdate) bool {
	return a.Verdicts.Equal(b.Verdicts, func(x, y *wiretypes.SessionVerdict) bool { return x.Equal(*y) }) &&
		maps.Equal(a.SubagentParents, b.SubagentParents) &&
		reflect.DeepEqual(a.OperatorPresence, b.OperatorPresence) &&
		a.SessionCPU.Equal(b.SessionCPU, serdeEqualValues[wiretypes.SessionCpuView]) &&
		reflect.DeepEqual(a.LaunchPreferences, b.LaunchPreferences) &&
		a.ContainerSizes.Equal(b.ContainerSizes, func(x, y *core.HostContainerSize) bool { return *x == *y }) &&
		a.NativeAgents.Equal(b.NativeAgents, deepEqualValues[core.NativeAgentView]) &&
		maps.Equal(a.WorkspaceNames, b.WorkspaceNames) &&
		a.DefaultWorkspaceExists == b.DefaultWorkspaceExists &&
		a.Revision == b.Revision &&
		a.Records.Equal(b.Records, serdeEqualValues[core.SessionRecord]) &&
		a.EnvironmentOwners.Equal(b.EnvironmentOwners, func(x, y *string) bool { return *x == *y }) &&
		a.Sessions.Equal(b.Sessions, wiretypes.RuntimeSessionViewEqual) &&
		maps.Equal(a.WakingSessions, b.WakingSessions) &&
		runtimeLifecyclesEqual(a.Lifecycles, b.Lifecycles) &&
		a.Moves.Equal(b.Moves, serdeEqualValues[core.MoveOperation]) &&
		a.Subagents.Equal(b.Subagents, serdeEqualValues[core.SubagentMetadata]) &&
		slices.EqualFunc(a.LaunchRecency, b.LaunchRecency, func(x, y wiretypes.LaunchRecency) bool { return serdeEqualValues(&x, &y) }) &&
		a.PriorityNotifications == b.PriorityNotifications &&
		a.PriorityActivity == b.PriorityActivity && optionalCardsEqual(a.NotificationCards, b.NotificationCards) &&
		a.UnreadFrontiers.Equal(b.UnreadFrontiers, func(x, y *uint64) bool { return *x == *y }) &&
		a.NotificationDismissals.Equal(b.NotificationDismissals, serdeEqualValues[core.NotificationDismissal]) &&
		a.FormHolders.Equal(b.FormHolders, func(x, y *string) bool { return *x == *y }) &&
		a.SessionAttention.Equal(b.SessionAttention, func(x, y *core.SessionAttention) bool { return *x == *y }) &&
		serdeEqualValues(&a.RecentLaunch, &b.RecentLaunch) &&
		maps.Equal(a.ContainerUpgradeSessions, b.ContainerUpgradeSessions) &&
		maps.Equal(a.FailedLaunchRetries, b.FailedLaunchRetries) &&
		serdeEqualValues(&a.HostCapacities, &b.HostCapacities) &&
		serdeEqualValues(&a.Storage, &b.Storage) &&
		serdeEqualValues(&a.ContainerCapacities, &b.ContainerCapacities)
}

func runtimeLifecyclesEqual(a, b []wiretypes.RuntimeLifecycleView) bool {
	return slices.EqualFunc(a, b, func(x, y wiretypes.RuntimeLifecycleView) bool { return serdeEqualValues(&x, &y) })
}

func optionalCardsEqual(a, b *core.SnapshotMap[string, wiretypes.NotificationCard]) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || a.Equal(*b, serdeEqualValues[wiretypes.NotificationCard])
}

// Latest must see a completed reload even if the configuration stayed
// identical. A daemon change always wakes readers because revisions reset.
func publishRuntimeLaunchConfig(tx *async.WatchCell[daemonfeed.RuntimeLaunchConfig], next daemonfeed.RuntimeLaunchConfig) {
	tx.SendIfModified(func(current *daemonfeed.RuntimeLaunchConfig) bool {
		current.Revision = next.Revision
		if reflect.DeepEqual(*current, next) {
			return false
		}
		*current = next
		return true
	})
}

// The same for the records snapshot, whose revision moves with every
// daemon publication even when nothing the surface shows did. The revision
// is still kept current for the next reader, without a wakeup.
func publishRuntimeState(tx *async.WatchCell[daemonfeed.RuntimeStateUpdate], next daemonfeed.RuntimeStateUpdate) bool {
	return tx.SendIfModified(func(current *daemonfeed.RuntimeStateUpdate) bool {
		current.Revision = next.Revision
		if runtimeStateUpdateEqual(current, &next) {
			return false
		}
		*current = next
		return true
	})
}

// A dashboard handle forwards HTTP commands. A parked root still needs
// one, including while a send is waiting for the first view after wake.
// The value distinguishes a live view from an input-only handle.
type remoteSessionMirror map[string]bool

func (m *remoteSessionMirror) update(ctx context.Context, targets *async.WatchSender[[]WorkerPollTarget], publisher sessionruntime.RemoteSessionPublisher, p *wiretypes.RuntimeProjection) error {
	next := make(remoteSessionMirror, p.Sessions.Len())
	for id := range p.Sessions.Keys() {
		next[id] = true
	}
	for id, record := range p.Records.All() {
		if next[id] || p.Subagents.ContainsKey(id) {
			continue
		}
		// The first view arrives a moment after the wake is over. A running
		// session that loses a live view has lost its actor, and its handle
		// goes with it.
		wasLive, held := (*m)[id]
		_, waking := p.Metadata.WakingSessions[id]
		if record.State == core.SessionStateParked || (record.State == core.SessionStateRunning && (waking || held && !wasLive)) {
			next[id] = false
		}
	}
	if maps.Equal(*m, next) {
		return nil
	}
	desired := make([]WorkerPollTarget, 0, len(next))
	for id := range next {
		desired = append(desired, WorkerPollTarget{SessionID: id, Spec: core.NewCommandSpec("daemon-owned", nil)})
	}
	if err := targets.Send(desired); err != nil {
		return err
	}
	for id, live := range next {
		if wasLive, held := (*m)[id]; held && (!wasLive || live) {
			continue
		}
		// Drop obsolete worker controls on park without closing the actor
		// or inventing an operational snapshot.
		view := client.ManagedSessionView{}
		if live {
			view.Attention = p.Sessions.Index(id).Attention
		}
		if err := publisher.Publish(ctx, id, view); err != nil {
			return err
		}
	}
	*m = next
	return nil
}

type runtimeSource struct {
	api *client.HttpDaemonClient
}

func connectRuntimeAPI(ctx context.Context) (*client.HttpDaemonClient, error) {
	daemon, err := client.ConnectExisting(ctx)
	if err != nil {
		return nil, err
	}
	defer daemon.Close()
	return daemon.HTTP(ctx)
}

// A live session's projection, from the transcript tail the replica holds.
//
// Deltas keep a held tail at the replica's cursor, so it is current. A tail
// not held yet is fetched from the daemon as it was at that same cursor, so
// the deltas that follow apply to it. Nothing here reads the store.
func (source *runtimeSource) loadTail(ctx context.Context, replica *async.Mutex[wiretypes.RuntimeReplica], sessionID string) (storedProjection, error) {
	held, ok := lockUnlessDone(ctx, replica)
	if !ok {
		return nil, ctx.Err()
	}
	if tail := held.Projection.Transcripts.GetShared(sessionID); tail != nil {
		replica.Unlock()
		return tail, nil
	}
	if held.Cursor == nil {
		// Another reader invalidated the shared cursor. Retry both tails
		// after the feed takes a fresh snapshot.
		replica.Unlock()
		return nil, &tailCursorExpired{}
	}
	cursor := *held.Cursor
	replica.Unlock()
	reply, err := source.api.SessionTail(ctx, sessionID, cursor)
	if err != nil {
		return nil, err
	}
	held, ok = lockUnlessDone(ctx, replica)
	if !ok {
		return nil, ctx.Err()
	}
	defer replica.Unlock()
	switch reply.Kind {
	case wiretypes.SessionTailReplyTail:
		if reply.Header == nil {
			return nil, errors.New("a tail reply has no header")
		}
		tail := wiretypes.SessionTailFromParts(*reply.Header, reply.Window, reply.Items)
		// Only a tail for the cursor the replica still holds can follow
		// its deltas.
		if held.Cursor != nil && held.Cursor.Equal(cursor) {
			held.Projection.Transcripts.Insert(sessionID, tail)
		}
		return &tail, nil
	case wiretypes.SessionTailReplyNoTail:
		return nil, nil
	default:
		if held.Cursor != nil && held.Cursor.Equal(cursor) {
			held.Cursor = nil
			held.DecisionCardsDeltaFrom = nil
		}
		return nil, &tailCursorExpired{}
	}
}

// ensurePublishedAlertSequence gives a replica that was not made from a
// bootstrap the frontier it has published: what it holds.
func ensurePublishedAlertSequence(replica *wiretypes.RuntimeReplica) {
	if replica.PublishedAlertSequence != nil {
		return
	}
	published := replica.Projection.Metadata.AlertHighSequence
	if replica.Cursor != nil {
		published = max(published, replica.Cursor.AlertSequence)
	}
	replica.PublishedAlertSequence = &published
}

func (source *runtimeSource) poll(ctx context.Context, replica *async.Mutex[wiretypes.RuntimeReplica], afterRevision uint64, scopes *async.WatchCell[map[string]struct{}]) (wiretypes.RuntimeProjection, error) {
	for {
		// Subscribing before the read marks the current scope seen: a
		// change after it ends this long poll, as `borrow_and_update` then
		// `changed()` does.
		changed, forget := scopes.Subscribe()
		parents := scopes.Borrow()
		held, ok := lockUnlessDone(ctx, replica)
		if !ok {
			forget()
			return wiretypes.RuntimeProjection{}, ctx.Err()
		}
		ensurePublishedAlertSequence(held)
		// Invalidated history and scope changes keep the durable alert frontier.
		var heldCursor *wiretypes.RuntimeCursor
		if held.Cursor != nil {
			copied := *held.Cursor
			heldCursor = &copied
		}
		cursor := wiretypes.RuntimeCursor{
			AlertSequence:   held.AlertFrontier(),
			Incarnation:     "",
			Sequence:        0,
			SubagentParents: parents,
		}
		if heldCursor != nil {
			cursor = *heldCursor
		}
		revision := held.Projection.Revision
		cardsSynced := held.DecisionCardsSynced
		cardsFrom := cloneCursor(held.DecisionCardsDeltaFrom)
		replica.Unlock()
		api, err := connectRuntimeAPI(ctx)
		if err != nil {
			forget()
			return wiretypes.RuntimeProjection{}, err
		}
		source.api = api
		// The open Decision Cards are not part of a snapshot: they are read
		// at the cursor the replica holds before its deltas are followed.
		if heldCursor != nil && !cardsSynced {
			projection, ready, err := catchUpDecisionCards(ctx, api, replica, cardsFrom, cursor)
			forget()
			if err != nil {
				return wiretypes.RuntimeProjection{}, err
			}
			if ready {
				return projection, nil
			}
			continue
		}
		wait := cursor.Incarnation != "" && maps.Equal(map[string]struct{}(cursor.SubagentParents), parents) &&
			afterRevision != 0 && afterRevision == revision
		// A pending read never owns the replica: transcript-tail requests must
		// be able to use its current cursor while the daemon waits for changes.
		type answer struct {
			frame wiretypes.RuntimeFrame
			err   error
		}
		pollCtx, cancelPoll := context.WithCancel(ctx)
		answered := make(chan answer, 1)
		sortedParents := slices.Sorted(maps.Keys(parents))
		go func() {
			frame, err := api.RuntimeChangesForSubagentParents(pollCtx, &cursor, wait, sortedParents)
			answered <- answer{frame: frame, err: err}
		}()
		var frame wiretypes.RuntimeFrame
		select {
		case <-changed:
			cancelPoll()
			<-answered
			forget()
			continue
		case result := <-answered:
			cancelPoll()
			forget()
			if result.err != nil {
				return wiretypes.RuntimeProjection{}, result.err
			}
			frame = result.frame
		}
		if !maps.Equal(scopes.Borrow(), parents) {
			continue
		}
		held, ok = lockUnlessDone(ctx, replica)
		if !ok {
			return wiretypes.RuntimeProjection{}, ctx.Err()
		}
		// An expired tail can invalidate a cursor while this request waits.
		if (held.Cursor == nil) != (heldCursor == nil) || (heldCursor != nil && !held.Cursor.Equal(*heldCursor)) {
			replica.Unlock()
			continue
		}
		// A snapshot can replace an expired base while preserving alerts.
		if _, err := held.Apply(frame); err != nil {
			held.Cursor = nil
			held.DecisionCardsDeltaFrom = nil
			replica.Unlock()
			return wiretypes.RuntimeProjection{}, err
		}
		if held.Cursor == nil {
			replica.Unlock()
			continue
		}
		// A snapshot or a reset leaves the cards behind: read them at its
		// cursor before publishing, so they never flash empty.
		if !held.DecisionCardsSynced {
			snapshotCursor := *held.Cursor
			snapshotFrom := cloneCursor(held.DecisionCardsDeltaFrom)
			replica.Unlock()
			projection, ready, err := catchUpDecisionCards(ctx, api, replica, snapshotFrom, snapshotCursor)
			if err != nil {
				return wiretypes.RuntimeProjection{}, err
			}
			if ready {
				return projection, nil
			}
			continue
		}
		projection := held.TakePublication()
		replica.Unlock()
		return projection, nil
	}
}

func cloneCursor(cursor *wiretypes.RuntimeCursor) *wiretypes.RuntimeCursor {
	if cursor == nil {
		return nil
	}
	copied := *cursor
	copied.SubagentParents = maps.Clone(cursor.SubagentParents)
	return &copied
}

// catchUpDecisionCards reads the open Decision Cards at cursor into the
// replica: the changes since from when the replica holds the cards at from,
// else every card. It publishes the replica's projection when the cards are
// held at the replica's cursor; false means the cursor moved or the daemon no
// longer holds a cursor, and the caller starts again, from a snapshot when
// the daemon dropped one. A failed stream leaves the replica as it was, to
// read the same changes again.
func catchUpDecisionCards(ctx context.Context, api *client.HttpDaemonClient, replica *async.Mutex[wiretypes.RuntimeReplica], from *wiretypes.RuntimeCursor, cursor wiretypes.RuntimeCursor) (wiretypes.RuntimeProjection, bool, error) {
	var changes wiretypes.KeyChanges[core.DecisionCard]
	resetRequired, err := api.StreamDecisionCards(ctx, from, cursor, func(change wiretypes.KeyChange[core.DecisionCard]) error {
		changes = append(changes, change)
		return nil
	})
	if err != nil {
		return wiretypes.RuntimeProjection{}, false, err
	}
	held, ok := lockUnlessDone(ctx, replica)
	if !ok {
		return wiretypes.RuntimeProjection{}, false, ctx.Err()
	}
	defer replica.Unlock()
	if held.Cursor == nil || !held.Cursor.Equal(cursor) {
		return wiretypes.RuntimeProjection{}, false, nil
	}
	if resetRequired {
		held.Cursor = nil
		held.DecisionCardsSynced = false
		held.DecisionCardsDeltaFrom = nil
		return wiretypes.RuntimeProjection{}, false, nil
	}
	cards := held.Projection.DecisionCards
	if from == nil {
		cards = core.SnapshotMap[string, core.DecisionCard]{}
	}
	for _, change := range changes {
		if change.Value != nil {
			cards.Insert(change.ID, *change.Value)
		} else {
			cards.Remove(change.ID)
		}
	}
	held.Projection.DecisionCards = cards
	held.DecisionCardsSynced = true
	held.DecisionCardsDeltaFrom = nil
	return held.TakePublication(), true, nil
}

// A submit the daemon answered with an error was refused, not lost, unless
// the daemon itself says delivery is unconfirmed. Only a failed exchange with
// the daemon leaves delivery unknown (I1-12).
func remoteSubmitFailure(errorArg error) client.SubmitFailure {
	unconfirmed := true
	var refusal client.DaemonRefusal
	if errors.As(errorArg, &refusal) {
		unconfirmed = refusal.DeliveryUnconfirmed()
	}
	// The daemon's refusal text does not say whether the worker itself
	// rejected the command, so never claim it did.
	return client.SubmitFailure{
		Unconfirmed: unconfirmed,
		Refused:     false,
		Message:     strings.Join(core.ErrorChain(errorArg), ": "),
	}
}

func forwardRemoteSessionRequest(ctx context.Context, request sessionruntime.RemoteSessionRequest) {
	switch request := request.(type) {
	case sessionruntime.RemoteSessionRequestSubmit:
		ordinal, err := func() (uint64, error) {
			daemon, err := client.ConnectExisting(ctx)
			if err != nil {
				return 0, err
			}
			return daemon.SubmitSessionCommand(ctx, request.SessionID, request.CommandID, request.Command, nil)
		}()
		var reply sessionruntime.ClientSubmitReply
		if err != nil {
			failure := remoteSubmitFailure(err)
			reply.Failure = &failure
		} else {
			reply.Ordinal = ordinal
		}
		request.Reply.Send(reply)
	case sessionruntime.RemoteSessionRequestSync:
		err := func() error {
			daemon, err := client.ConnectExisting(ctx)
			if err != nil {
				return err
			}
			return daemon.SyncSession(ctx, request.SessionID)
		}()
		request.Reply.Send(err)
	case sessionruntime.RemoteSessionRequestRespondElicitation:
		err := func() error {
			daemon, err := client.ConnectExisting(ctx)
			if err != nil {
				return err
			}
			return daemon.RespondElicitation(ctx, request.SessionID, request.ElicitationID, request.Response)
		}()
		request.Reply.Send(err)
	case sessionruntime.RemoteSessionRequestStopBackgroundTask:
		if request.IfIdle != nil {
			request.Reply.Send(errors.New("conditional background stops are owned by the daemon"))
			return
		}
		err := func() error {
			daemon, err := client.ConnectExisting(ctx)
			if err != nil {
				return err
			}
			api, err := daemon.HTTP(ctx)
			if err != nil {
				return err
			}
			return api.StopBackgroundTask(ctx, request.SessionID, request.BackgroundTaskID)
		}()
		request.Reply.Send(err)
	case sessionruntime.RemoteSessionRequestReviewer:
		request.Reply.Send(async.Result[client.ReviewerOutcome]{Err: errors.New("review capture is owned by the daemon")})
	}
}

func QueuedPromptProjection(session *core.MaterializedSession) []core.QueuedPrompt {
	return queuedPromptEntries(session.QueuedPrompts)
}

func queuedPromptEntries(prompts []core.MaterializedQueuedPrompt) []core.QueuedPrompt {
	entries := make([]core.QueuedPrompt, 0, len(prompts))
	for _, prompt := range prompts {
		if !core.IsUserVisibleQueuedPrompt(prompt.CommandID) {
			continue
		}
		content := make([]json.RawMessage, 0, len(prompt.Content))
		for _, value := range prompt.Content {
			encoded, err := json.Marshal(value)
			if err != nil {
				encoded = []byte("null")
			}
			content = append(content, encoded)
		}
		entries = append(entries, core.QueuedPrompt{
			ID:          prompt.CommandID,
			Kind:        prompt.Kind,
			Text:        core.MaterializedContentText(content),
			Attachments: []core.Attachment{},
			CreatedAtMs: prompt.QueuedAtMs,
		})
	}
	return entries
}
