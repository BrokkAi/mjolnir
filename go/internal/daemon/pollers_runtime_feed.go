// Port of mj-daemon/src/pollers/runtime_feed.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func RuntimeLaunchConfigFrom(snapshot *wiretypes.RuntimeProjection) daemonfeed.RuntimeLaunchConfig {
	metadata := &snapshot.Metadata
	return daemonfeed.RuntimeLaunchConfig{
		Incarnation:           snapshot.Incarnation,
		Revision:              snapshot.Revision,
		Config:                metadata.InstalledConfig(),
		ProfileCapabilityKeys: maps.Clone(metadata.ProfileCapabilityKeys),
		Availability:          metadata.Availability,
	}
}

// What a session looked like the last time a view was published for it.
//
// The poller compares this before reading anything, so a session that has not
// moved costs one comparison rather than a full transcript load. Nothing here
// grows with the transcript: the projection is identified by its ordinal and
// digest, and the operational state is bounded by the relay's own command and
// configuration surface.
type publishedView struct {
	// The actual loaded tail can precede its first appearance in a poll.
	tail              *wiretypes.SessionTail
	attention         core.SessionAttention
	projectionOrdinal uint64
	projectionDigest  string
	operational       *core.SharedSnapshot[core.RelayOperationalState]
	connected         bool
	error             *string
}

// Rust: `PublishedView::of`.
func publishedViewOf(runtimeArg *wiretypes.RuntimeSessionView) publishedView {
	view := publishedView{
		attention:         runtimeArg.Attention,
		projectionOrdinal: runtimeArg.ProjectionOrdinal,
		projectionDigest:  runtimeArg.ProjectionDigest,
		operational:       runtimeArg.Operational,
		connected:         runtimeArg.Connected,
	}
	if runtimeArg.Error != nil {
		debug := viewErrorDebug(runtimeArg.Error)
		view.error = &debug
	}
	return view
}

// viewErrorDebug is Rust's `{:?}` of a ViewError: the variant and its detail.
func viewErrorDebug(err *wiretypes.ViewError) string {
	var variant string
	switch err.Kind {
	case wiretypes.ViewErrorKindUnreachable:
		variant = "Unreachable"
	case wiretypes.ViewErrorKindTargetMissing:
		variant = "TargetMissing"
	case wiretypes.ViewErrorKindProjectionIntegrity:
		variant = "ProjectionIntegrity"
	case wiretypes.ViewErrorKindUnverifiedEvents:
		variant = "UnverifiedEvents"
	case wiretypes.ViewErrorKindStoreFailed:
		variant = "StoreFailed"
	default:
		panic(fmt.Sprintf("unclassified view error kind %v", err.Kind))
	}
	return fmt.Sprintf("%s(%s)", variant, core.RustDebugString(err.Message))
}

func (p *publishedView) matches(runtimeArg *wiretypes.RuntimeSessionView) bool {
	other := publishedViewOf(runtimeArg)
	if p.attention != other.attention || p.projectionOrdinal != other.projectionOrdinal ||
		p.projectionDigest != other.projectionDigest || p.connected != other.connected {
		return false
	}
	if (p.error == nil) != (other.error == nil) || (p.error != nil && *p.error != *other.error) {
		return false
	}
	if (p.operational == nil) != (other.operational == nil) {
		return false
	}
	return p.operational == nil ||
		p.operational.Equal(*other.operational, serdeEqualValues[core.RelayOperationalState])
}

// serdeEqualValues is a record type's derived PartialEq, for the types the
// feed only compares: the same value, a deeply equal one, or one that
// serializes alike (which treats an absent list and an empty one as equal, as
// Rust's lists are).
func serdeEqualValues[T any](a, b *T) bool {
	if a == b || reflect.DeepEqual(a, b) {
		return true
	}
	left, leftErr := core.SerdeJSON(a)
	right, rightErr := core.SerdeJSON(b)
	return leftErr == nil && rightErr == nil && string(left) == string(right)
}

const projectionConvergenceRetries uint8 = 20

const projectionConvergenceRetryDelay time.Duration = 50 * time.Millisecond

type projectionMismatch struct {
	publishedOrdinal uint64
	publishedDigest  string
	durableOrdinal   uint64
	durableDigest    string
}

// Rust derives: Default
type projectionConvergence struct {
	attempts map[string]struct {
		V0 projectionMismatch
		V1 uint8
	}
}

func (p *projectionConvergence) converged(sessionID string) {
	delete(p.attempts, sessionID)
}

// Give a lifecycle rollback and the daemon's cached relay view a bounded
// window to converge. Repeating the same mismatch eventually reports the
// integrity failure instead of hiding it indefinitely.
func (p *projectionConvergence) shouldRetry(sessionID string, mismatch projectionMismatch) bool {
	if p.attempts == nil {
		p.attempts = map[string]struct {
			V0 projectionMismatch
			V1 uint8
		}{}
	}
	entry, found := p.attempts[sessionID]
	if !found {
		entry.V0 = mismatch
	}
	if entry.V0 != mismatch {
		entry.V0, entry.V1 = mismatch, 0
	}
	if entry.V1 < ^uint8(0) {
		entry.V1++
	}
	p.attempts[sessionID] = entry
	return entry.V1 <= projectionConvergenceRetries
}

// Read-only updates shared by the dashboard and workspace preview. A snapshot
// precedes its session views, so consumers can establish membership first.
//
//sumtype:decl
type RuntimeFeedUpdate interface{ isRuntimeFeedUpdate() }

type RuntimeFeedUpdateSnapshot struct {
	Value *wiretypes.RuntimeProjection
}

type RuntimeFeedUpdateSession struct {
	SessionID string
	View      *client.ManagedSessionView
}

type RuntimeFeedUpdateError struct {
	Value string
}

func (RuntimeFeedUpdateSnapshot) isRuntimeFeedUpdate() {}
func (RuntimeFeedUpdateSession) isRuntimeFeedUpdate()  {}
func (RuntimeFeedUpdateError) isRuntimeFeedUpdate()    {}

// Dropping a subscription cancels even a pending daemon long poll. The task
// owns no writer or relay connection, and cancels pending HTTP reads.
type RuntimeFeed struct {
	Updates *async.MpscReceiver[RuntimeFeedUpdate]
	task    *core.JoinHandle[struct{}]
	// stop ends the context every poll and read of the task runs under.
	stop context.CancelFunc
}

// Rust: `Drop::drop`.
func (r *RuntimeFeed) Drop() {
	r.stop()
}

type storedProjection = *wiretypes.SessionTail

var projectionReaders = async.NewSemaphore(4)

// A tail fetched at a cursor the daemon no longer holds. The feed takes a
// new snapshot and fetches again; nothing about the session is wrong.
type tailCursorExpired struct{}

// Rust: `Display::fmt`.
func (t *tailCursorExpired) Error() string {
	return "the daemon no longer holds this runtime cursor"
}

func spawnRuntimeFeedWith(workspaceID string, poll func(context.Context, string, uint64) (wiretypes.RuntimeProjection, error), load func(context.Context, string) (storedProjection, error)) RuntimeFeed {
	tx, updates := async.NewMpsc[RuntimeFeedUpdate](32)
	ctx, stop := context.WithCancel(context.Background())
	task := core.Spawn(func() struct{} {
		// The consumer's receive ends once the task has: Rust's receiver
		// sees its only sender dropped.
		defer updates.Close()
		if err := runRuntimeFeed(ctx, workspaceID, poll, load, tx); err != nil {
			message := "Runtime feed stopped: " + strings.Join(core.ErrorChain(err), ": ")
			if errors.Is(err, context.Canceled) {
				slog.Debug("runtime feed stopped", "error", err)
			} else {
				slog.Error("runtime feed stopped", "error", err)
			}
			_ = tx.Send(ctx, RuntimeFeedUpdateError{Value: message})
		}
		return struct{}{}
	})
	return RuntimeFeed{Updates: updates, task: task, stop: stop}
}

// A stopped daemon is a state the person can act on, not an I/O error.
func refreshFailureNotice(errorArg error) string {
	if _, stopped := client.DaemonNotRunningOf(errorArg); stopped {
		return "Mjolnir daemon is stopped; sessions refresh when it starts again."
	}
	return "Could not refresh sessions: " + strings.Join(core.ErrorChain(errorArg), ": ")
}

// runtimeProjectionRead is what one projection reader reports: the session
// it read for and what the store held (Rust's `(RuntimeSessionView, Result)`).
type runtimeProjectionRead struct {
	runtime wiretypes.RuntimeSessionView
	stored  async.Result[storedProjection]
}

// runRuntimeFeed follows the daemon's runtime publication: each snapshot,
// then the views of the sessions whose published state moved, read at the
// published cursor. It ends quietly when ctx ends or the
// consumer is gone, and with an error when a reader task fails.
func runRuntimeFeed(ctx context.Context, workspaceID string, poll func(context.Context, string, uint64) (wiretypes.RuntimeProjection, error), load func(context.Context, string) (storedProjection, error), tx async.MpscSender[RuntimeFeedUpdate]) error {
	revision := uint64(0)
	var convergence projectionConvergence
	published := map[string]publishedView{}
	tailRevisions := map[string]uint64{}
	var previousSessions core.SnapshotMap[string, wiretypes.RuntimeSessionView]
	var previousTranscripts core.SnapshotMap[string, wiretypes.SessionTail]
	pendingIDs := map[string]struct{}{}
	for {
		snapshot, err := poll(ctx, workspaceID, revision)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if tx.Send(ctx, RuntimeFeedUpdateError{Value: refreshFailureNotice(err)}) != nil {
				return nil
			}
			if !sleepUnlessDone(ctx, 250*time.Millisecond) {
				return nil
			}
			continue
		}
		snapshotRevision := snapshot.Revision
		sessions := snapshot.Sessions
		for id, runtimeArg := range previousSessions.Changes(sessions, wiretypes.RuntimeSessionViewEqual) {
			if runtimeArg != nil {
				if last, held := published[id]; !held || !last.matches(runtimeArg) {
					pendingIDs[id] = struct{}{}
				}
				continue
			}
			delete(published, id)
			delete(tailRevisions, id)
			delete(pendingIDs, id)
			delete(convergence.attempts, id)
		}
		previousSessions = sessions
		// Renames and compaction can change rows at the same ordinal.
		// A dropped tail for a live session needs a fresh read too.
		for id := range previousTranscripts.Changes(snapshot.Transcripts, wiretypes.SessionTailEqual) {
			if sessions.ContainsKey(id) {
				pendingIDs[id] = struct{}{}
			}
		}
		previousTranscripts = snapshot.Transcripts
		if tx.Send(ctx, RuntimeFeedUpdateSnapshot{Value: &snapshot}) != nil {
			return nil
		}
		// These reads fetch independent in-memory tails over HTTP. A slow
		// session must not occupy a slot needed to open another chat.
		tasks := async.NewJoinSet[runtimeProjectionRead]()
		retry := false
		ended, err := func() (bool, error) {
			defer tasks.AbortAll()
			for id := range pendingIDs {
				runtimeArg := sessions.GetShared(id)
				if runtimeArg == nil {
					continue
				}
				tasks.Spawn(ctx, func(taskCtx context.Context) runtimeProjectionRead {
					var stored async.Result[storedProjection]
					if runtimeArg.Operational != nil {
						stored.Value, stored.Err = load(taskCtx, runtimeArg.SessionID)
					}
					return runtimeProjectionRead{runtime: *runtimeArg, stored: stored}
				})
			}
			for !tasks.IsEmpty() {
				completed, ok := tasks.JoinNext(ctx)
				if !ok {
					if ctx.Err() != nil {
						return true, nil
					}
					break
				}
				if completed.Err != nil {
					return false, fmt.Errorf("join runtime projection reader: %w", completed.Err)
				}
				read := completed.Value
				sessionID := read.runtime.SessionID
				fingerprint := publishedViewOf(&read.runtime)
				expectsProjection := read.runtime.Operational != nil
				view, ready := runtimeProjectionView(read.runtime, read.stored, &convergence)
				if !ready {
					retry = true
					continue
				}
				if view.Snapshot != nil {
					// Compare what actually reached the watch, including lazily
					// fetched tails. A queue-only update must carry the last
					// revision even if it overtakes a rename before the next read.
					fingerprint.tail = read.stored.Value
					if old := published[sessionID].tail; old == nil || !wiretypes.SessionTailItemsEqual(*old, *fingerprint.tail) {
						tailRevisions[sessionID]++
					}
					view.TailRevision = tailRevisions[sessionID]
				}
				if view.Snapshot != nil || !expectsProjection {
					published[sessionID] = fingerprint
					delete(pendingIDs, sessionID)
				} else {
					delete(published, sessionID)
				}
				if tx.Send(ctx, RuntimeFeedUpdateSession{SessionID: sessionID, View: &view}) != nil {
					return true, nil
				}
			}
			return false, nil
		}()
		if err != nil {
			return err
		}
		if ended {
			return nil
		}
		if retry {
			if !sleepUnlessDone(ctx, projectionConvergenceRetryDelay) {
				return nil
			}
		} else {
			revision = max(revision, snapshotRevision)
		}
	}
}

func runtimeProjectionView(runtimeArg wiretypes.RuntimeSessionView, stored async.Result[storedProjection], convergence *projectionConvergence) (client.ManagedSessionView, bool) {
	if runtimeArg.Operational == nil {
		return client.ManagedSessionView{
			Attention:            runtimeArg.Attention,
			Snapshot:             nil,
			Connected:            runtimeArg.Connected,
			ConnectionGeneration: 0,
			Error:                runtimeArg.Error,
		}, true
	}
	var detail string
	switch {
	case stored.Err == nil && stored.Value != nil:
		materialized := &stored.Value.Header
		if materialized.AppliedEventOrdinal > runtimeArg.ProjectionOrdinal ||
			(materialized.AppliedEventOrdinal == runtimeArg.ProjectionOrdinal &&
				materialized.AppliedEventDigest == runtimeArg.ProjectionDigest) {
			convergence.converged(runtimeArg.SessionID)
			return client.ManagedSessionView{
				Attention: runtimeArg.Attention,
				Snapshot: &core.ManagedSessionSnapshot{
					Materialized:               stored.Value.Materialized(),
					Window:                     stored.Value.Window,
					Operational:                *runtimeArg.Operational,
					LatestCredentialSyncSignal: runtimeArg.LatestCredentialSyncSignal,
					WorkerBuild:                nil,
				},
				Connected:            runtimeArg.Connected,
				ConnectionGeneration: 0,
				Error:                runtimeArg.Error,
			}, true
		}
		mismatch := projectionMismatch{
			publishedOrdinal: runtimeArg.ProjectionOrdinal,
			publishedDigest:  runtimeArg.ProjectionDigest,
			durableOrdinal:   materialized.AppliedEventOrdinal,
			durableDigest:    materialized.AppliedEventDigest,
		}
		if convergence.shouldRetry(runtimeArg.SessionID, mismatch) {
			return client.ManagedSessionView{}, false
		}
		if materialized.AppliedEventOrdinal < runtimeArg.ProjectionOrdinal {
			detail = fmt.Sprintf("daemon published projection %d but SQLite contains only %d after a bounded convergence retry",
				runtimeArg.ProjectionOrdinal, materialized.AppliedEventOrdinal)
		} else {
			detail = fmt.Sprintf("daemon and SQLite projection digests differ at ordinal %d after a bounded convergence retry",
				runtimeArg.ProjectionOrdinal)
		}
	case stored.Err == nil:
		detail = "daemon published a session with no transcript tail"
	default:
		var expired *tailCursorExpired
		if errors.As(stored.Err, &expired) {
			return client.ManagedSessionView{}, false
		}
		detail = "load daemon-owned projection: " + strings.Join(core.ErrorChain(stored.Err), ": ")
	}
	return client.ManagedSessionView{
		Attention:            runtimeArg.Attention,
		Snapshot:             nil,
		Connected:            false,
		ConnectionGeneration: 0,
		Error:                &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindProjectionIntegrity, Message: detail},
	}, true
}
