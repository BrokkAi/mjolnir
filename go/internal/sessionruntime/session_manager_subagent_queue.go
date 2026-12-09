// Port of mj-session-runtime/src/session_manager/subagent_queue.rs.

// Delegation replication owns its transport, so reports cannot take control
// down.

package sessionruntime

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// subagentQueueObservation is what the observer's task last read off the
// worker's queue. It is comparable: the task publishes only on a change.
type subagentQueueObservation struct {
	Requests     core.SharedSnapshot[[]core.SubagentToolRequest]
	Completions  core.SharedSnapshot[[]core.SubagentCompletion]
	PeerAccepted core.SharedSnapshot[map[string]struct{}]
	Error        *string
}

// ObservationSnapshot is the observer's latest requests, completions, peer
// accepted ids and error.
type ObservationSnapshot struct {
	Requests     core.SharedSnapshot[[]core.SubagentToolRequest]
	Completions  core.SharedSnapshot[[]core.SubagentCompletion]
	PeerAccepted core.SharedSnapshot[map[string]struct{}]
	Error        *string
}

// SubagentQueueObserver replicates a worker's sub-agent queue and relay
// changes on a connection of its own. The actor owns it; its task owns the
// connection.
type SubagentQueueObserver struct {
	view *async.WatchReceiver[subagentQueueObservation]
	task *core.JoinHandle[struct{}]
	// cancel stops the task.
	cancel context.CancelFunc
	active *async.WatchSender[bool]
	// relayChanges counts relay and delegation updates, with a separate
	// counter for guardian requests that should interrupt even the busy sync
	// cadence: (relay, guardian, refs).
	relayChanges *async.WatchReceiver[[3]uint64]
	guardianSeen uint64
	refsSeen     uint64
	// waiting is whether this connection is waiting for changes on a worker
	// that supports it, so the actor need not poll.
	waiting *async.WatchReceiver[bool]
	// synced is the worker ordinal and state digest the actor last synced,
	// where a new connection's first wait starts.
	synced *async.WatchSender[*syncedPosition]
}

// syncedPosition is a worker ordinal and its state digest.
type syncedPosition struct {
	Ordinal uint64
	Digest  string
}

// Close is Rust's Drop: it aborts the task.
func (o *SubagentQueueObserver) Close() {
	o.cancel()
}

// Stop ends the task and waits for it.
func (o *SubagentQueueObserver) Stop(ctx context.Context) {
	o.cancel()
	// An abort is the normal end; only a task that failed reports.
	if _, err := o.task.Join(ctx); err != nil && ctx.Err() == nil {
		slog.Error("delegation observer failed during retirement", "error", err)
	}
}

// SpawnSubagentQueueObserver starts the observer's task under ctx; Close or
// Stop ends it.
func SpawnSubagentQueueObserver(ctx context.Context, target *sessiontypes.RelaySessionTarget) *SubagentQueueObserver {
	connecting := core.DelegationQueueConnecting
	tx, view := async.NewWatch(subagentQueueObservation{Error: &connecting})
	active, activity := async.NewWatch(true)
	relayChanged, relayChanges := async.NewWatch([3]uint64{})
	waitingTx, waiting := async.NewWatch(false)
	synced, syncedRx := async.NewWatch[*syncedPosition](nil)
	target = cloneRelaySessionTarget(target)
	ctx, cancel := context.WithCancel(ctx)
	// The task connects to the worker on its own, so it counts as relay
	// proxy work until it has ended and can start no further proxy.
	taskEnded := relayProxyWork.begin()
	task := core.Spawn(func() struct{} {
		defer taskEnded()
		// The watch senders close with the task, as Rust drops them: a
		// reader of relayChanges then waits for ever instead of failing.
		defer relayChanged.Close()
		defer waitingTx.Close()
		defer tx.Close()
		runSubagentQueueObserver(ctx, target, tx, activity, relayChanged, waitingTx, syncedRx)
		return struct{}{}
	})
	return &SubagentQueueObserver{
		view:         view,
		task:         task,
		cancel:       cancel,
		active:       active,
		relayChanges: relayChanges,
		waiting:      waiting,
		synced:       synced,
	}
}

// cloneRelaySessionTarget is Rust's `target.clone()`.
func cloneRelaySessionTarget(target *sessiontypes.RelaySessionTarget) *sessiontypes.RelaySessionTarget {
	copied := *target
	return &copied
}

// runSubagentQueueObserver is the observer's task: it keeps one relay
// connection of its own, reads the worker's sub-agent queue and follows its
// changes, until ctx ends.
func runSubagentQueueObserver(
	ctx context.Context,
	target *sessiontypes.RelaySessionTarget,
	tx *async.WatchSender[subagentQueueObservation],
	activity *async.WatchReceiver[bool],
	relayChanged *async.WatchSender[[3]uint64],
	waitingTx *async.WatchSender[bool],
	synced *async.WatchReceiver[*syncedPosition],
) {
	var relay *RelayClient
	defer func() {
		if relay != nil {
			relay.Close()
		}
	}()
	delay := reconnectInterval
	// What the last change wait reported (on a new connection, what the
	// actor last synced), and whether the queue must be read before the next
	// wait (always first on a new connection).
	var observed *syncedPosition
	queueDue := true
	for {
		change, err := func() (*ObservedChange, error) {
			if relay == nil {
				connected, err := ConnectRelayClient(ctx, &target.Spec, target.SessionID)
				if err != nil {
					return nil, err
				}
				relay = connected
				observed = synced.Borrow()
				queueDue = true
				// A disconnected observer may have missed ref changes.
				relayChanged.SendModify(func(counts *[3]uint64) { counts[2]++ })
			}
			waits := relay.ProtocolVersion() >= core.RelayChangeWaitProtocol
			if queueDue || !waits {
				queue, err := relay.SubagentRequests(ctx)
				if err != nil {
					return nil, err
				}
				// Wake the actor now. The following change wait can
				// hold for its full bound while this request needs a reply.
				published := tx.SendIfModified(func(current *subagentQueueObservation) bool {
					next := subagentQueueObservation{
						Requests:     queue.Requests,
						Completions:  queue.Completions,
						PeerAccepted: queue.PeerAccepted,
					}
					if reflect.DeepEqual(*current, next) {
						return false
					}
					*current = next
					return true
				})
				// The actor reads the queue on its next sync, which
				// a quiet session no longer runs on a short timer.
				if published {
					relayChanged.SendModify(func(counts *[3]uint64) { counts[0]++ })
				}
			}
			if !waits {
				return nil, nil
			}
			queueDue = false
			waitingTx.SendIfModified(func(waiting *bool) bool {
				wasWaiting := *waiting
				*waiting = true
				return !wasWaiting
			})
			var afterOrdinal uint64
			var stateDigest *string
			if observed != nil {
				afterOrdinal = observed.Ordinal
				digest := observed.Digest
				stateDigest = &digest
			}
			observedChange, err := relay.WaitForChange(ctx, afterOrdinal, stateDigest)
			if err != nil {
				return nil, err
			}
			return &observedChange, nil
		}()
		var pause time.Duration
		if err == nil {
			delay = reconnectInterval
			switch {
			case change != nil:
				// A worker that waits for changes answers as they
				// happen; following a busy one no more often than
				// the polling cadence keeps the daemon's work per
				// session where it was.
				now := syncedPosition{Ordinal: change.LatestOrdinal, Digest: change.StateDigest}
				relayMoved := observed == nil || *observed != now
				if relayMoved {
					observed = &now
				}
				if relayMoved || change.GuardianQueueChanged || change.GitRefsChanged {
					relayChanged.SendModify(func(counts *[3]uint64) {
						if relayMoved {
							counts[0]++
						}
						if change.GuardianQueueChanged {
							counts[1]++
						}
						if change.GitRefsChanged {
							counts[2]++
						}
					})
				}
				queueDue = change.SubagentQueueChanged
				if relayMoved || queueDue {
					pause = sessionSyncInterval
				}
			case activity.Borrow():
				pause = sessionSyncInterval
			default:
				pause = quietSessionSyncInterval
			}
		} else {
			if ctx.Err() != nil {
				return
			}
			if relay != nil {
				relay.Close()
				relay = nil
			}
			waitingTx.SendIfModified(func(waiting *bool) bool {
				wasWaiting := *waiting
				*waiting = false
				return wasWaiting
			})
			// The actor polls again until a wait works, so it
			// must not miss whatever the lost wait would have seen.
			relayChanged.SendModify(func(counts *[3]uint64) { counts[0]++ })
			// Reachability belongs to the control actor. A lost wait
			// is also normal when its lifecycle owner stops a worker.
			transportDead := RelayTransportDeadMarks(err)
			failure := fmt.Sprintf("delegation queue synchronization failed: %v", err)
			tx.SendIfModified(func(current *subagentQueueObservation) bool {
				if current.Error != nil && *current.Error == failure {
					return false
				}
				if !transportDead && (current.Error == nil || *current.Error == core.DelegationQueueConnecting) {
					slog.Warn("delegation is unavailable; worker controls remain attached", "session_id", target.SessionID, "error", failure)
				} else {
					slog.Debug("delegation synchronization retry", "session_id", target.SessionID, "error", failure)
				}
				current.Error = &failure
				return true
			})
			pause = delay
			delay = min(delay*2, reconnectBackoffCeiling)
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
	}
}

// NoteSynced records what the actor's sync saw, for a new connection's first
// wait.
func (o *SubagentQueueObserver) NoteSynced(latestOrdinal uint64, stateDigest string) {
	o.synced.SendIfModified(func(synced **syncedPosition) bool {
		next := &syncedPosition{Ordinal: latestOrdinal, Digest: stateDigest}
		if *synced != nil && **synced == *next {
			return false
		}
		*synced = next
		return true
	})
}

// WaitsForChanges is whether the actor can rely on this connection's waits
// instead of polling its worker.
func (o *SubagentQueueObserver) WaitsForChanges() bool {
	return o.waiting.Borrow() && !o.taskFinished()
}

func (o *SubagentQueueObserver) taskFinished() bool {
	select {
	case <-o.task.Done():
		return true
	default:
		return false
	}
}

// RelayChanged resolves when a wait observed a relay change, the queue
// changed, or the waits failed. guardian and refs say which kind it was. It
// never resolves once the observer's task is gone, until ctx ends (false,
// false).
func (o *SubagentQueueObserver) RelayChanged(ctx context.Context) (guardian bool, refs bool) {
	if err := o.relayChanges.Changed(ctx); err != nil {
		<-ctx.Done()
		return false, false
	}
	counts := o.relayChanges.BorrowAndUpdate()
	guardian = counts[1] != o.guardianSeen
	o.guardianSeen = counts[1]
	refs = counts[2] != o.refsSeen
	o.refsSeen = counts[2]
	return guardian, refs
}

func (o *SubagentQueueObserver) Observe(active bool) ObservationSnapshot {
	o.active.SendIfModified(func(previous *bool) bool {
		if *previous == active {
			return false
		}
		*previous = active
		return true
	})
	observation := o.view.Borrow()
	failure := observation.Error
	if o.taskFinished() {
		stopped := "delegation queue supervisor stopped unexpectedly"
		failure = &stopped
	}
	return ObservationSnapshot{
		Requests:     observation.Requests,
		Completions:  observation.Completions,
		PeerAccepted: observation.PeerAccepted,
		Error:        failure,
	}
}
