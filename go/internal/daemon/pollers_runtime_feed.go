// Port of mj-daemon/src/pollers/runtime_feed.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// AlertBatch is one delivery of the alert stream: the daemon's alert
// sequence it reaches and the events it adds (Rust's
// `(u64, Vec<AlertEvent>)`).
type AlertBatch struct {
	Sequence uint64
	Events   []client.AlertEvent
}

// RemoteDashboardWorkerPoller is every feed a dashboard follows from the
// daemon's runtime publication.
type RemoteDashboardWorkerPoller struct {
	Alerts   *core.Unbounded[AlertBatch]
	Updates  *sessionruntime.SessionManagerUpdates
	Control  sessionruntime.SessionManagerControl
	Shutdown *sessionruntime.SessionManagerShutdown
	State    *core.Watch[RuntimeStateUpdate]
	// SubagentParents is the sending side: the dashboard says which
	// sessions' sub-agents it shows.
	SubagentParents *core.Watch[map[string]struct{}]
	// Reviews the daemon is running for this workspace's sessions.
	Reviews *core.Watch[[]client.RuntimeReviewView]
	// Notices are background events the daemon wants reported once, oldest
	// first.
	Notices *core.Watch[[]client.RuntimeNotice]
	// UIRequests are dashboard requests made on the person's behalf
	// (`mj ui`), oldest first.
	UIRequests *core.Watch[[]client.UiRequest]
	// Quotas is what the daemon knows about quota. The daemon is the only
	// prober.
	Quotas              *core.Watch[client.QuotaSnapshot]
	ProfileCapabilities *core.Watch[core.ProfileCapabilitiesSnapshot]
	Config              *core.Watch[RuntimeLaunchConfig]
	Health              *core.Watch[RuntimeFeedHealth]
}

// RuntimeLaunchConfig is the configuration and launch verdicts from the
// same capture.
type RuntimeLaunchConfig struct {
	Config       core.Config
	Availability core.SharedSnapshot[client.RuntimeAvailability]
}

// RuntimeLaunchConfigFrom is Rust's `From<&RuntimeMetadata>`.
func RuntimeLaunchConfigFrom(metadata *client.RuntimeMetadata) RuntimeLaunchConfig {
	return RuntimeLaunchConfig{
		Config:       metadata.InstalledConfig(),
		Availability: metadata.Availability,
	}
}

// RuntimeStateUpdate carries records and lifecycle ownership, which must
// reach the surface in the same frame.
type RuntimeStateUpdate struct {
	Verdicts          core.SnapshotMap[string, client.SessionVerdict]
	SubagentParents   map[string]struct{}
	OperatorPresence  core.OperatorPresence
	SessionCPU        core.SnapshotMap[string, client.SessionCpuView]
	LaunchPreferences core.LaunchPreferences
	NativeAgents      core.SnapshotMap[string, core.NativeAgentView]
	WorkspaceNames    map[string]string
	Revision          uint64
	Records           core.SnapshotMap[string, core.SessionRecord]
	EnvironmentOwners core.SnapshotMap[string, string]
	// Sessions are the live worker views, including the controller-owned
	// session config policy.
	Sessions   core.SnapshotMap[string, client.RuntimeSessionView]
	Lifecycles []client.RuntimeLifecycleView
	Moves      core.SnapshotMap[string, core.MoveOperation]
	// Subagents are the parent/child relations for the sessions in Records,
	// so a surface can keep a daemon-created child out of the real workspace
	// without a full state reload.
	Subagents core.SnapshotMap[string, core.SubagentMetadata]
	// LaunchRecency is the session creation history for project-list
	// ordering and the legacy fallback.
	LaunchRecency          []client.LaunchRecency
	NotificationCards      *core.SnapshotMap[string, client.NotificationCard]
	UnreadFrontiers        core.SnapshotMap[string, uint64]
	NotificationDismissals core.SnapshotMap[string, core.NotificationDismissal]
	FormHolders            core.SnapshotMap[string, string]
	SessionAttention       core.SnapshotMap[string, core.SessionAttention]
	RecentLaunch           *core.RecentLaunch
	// ContainerUpgradeSessions and FailedLaunchRetries are sets of session
	// ids.
	ContainerUpgradeSessions map[string]struct{}
	FailedLaunchRetries      map[string]struct{}
	HostCapacities           []client.RuntimeHostCapacity
	// Storage is the daemon storage owner's verdict per target host.
	Storage []core.TargetStorageView
	// ContainerCapacities is the daemon's reservation-adjusted container
	// headroom per deployment host. Terminal surfaces consume this instead
	// of recalculating it.
	ContainerCapacities map[string]client.RuntimeContainerCapacity
}

// What a session looked like the last time a view was published for it.
//
// The poller compares this before reading anything, so a session that has not
// moved costs one comparison rather than a full transcript load. Nothing here
// grows with the transcript: the projection is identified by its ordinal and
// digest, and the operational state is bounded by the relay's own command and
// configuration surface.
type publishedView struct {
	attention         core.SessionAttention
	projectionOrdinal uint64
	projectionDigest  string
	operational       *core.SharedSnapshot[core.RelayOperationalState]
	connected         bool
	error             *string
}

// Rust: `PublishedView::of`.
func publishedViewOf(runtimeArg *client.RuntimeSessionView) publishedView {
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
func viewErrorDebug(err *client.ViewError) string {
	var variant string
	switch err.Kind {
	case client.ViewErrorKindUnreachable:
		variant = "Unreachable"
	case client.ViewErrorKindTargetMissing:
		variant = "TargetMissing"
	case client.ViewErrorKindProjectionIntegrity:
		variant = "ProjectionIntegrity"
	default:
		panic(fmt.Sprintf("unclassified view error kind %v", err.Kind))
	}
	return fmt.Sprintf("%s(%s)", variant, core.RustDebugString(err.Message))
}

func (p *publishedView) matches(runtimeArg *client.RuntimeSessionView) bool {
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

// runtimeFeedReaders is how many session projections are read at once (Rust's
// `while tasks.len() < 4`).
const runtimeFeedReaders = 4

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
	Value *client.RuntimeProjection
}

type RuntimeFeedUpdateSession struct {
	SessionID string
	View      *client.ManagedSessionView
}

// The daemon no longer runs an actor for this session, so it has no view.
type RuntimeFeedUpdateSessionRemoved struct {
	Value string
}

type RuntimeFeedUpdateError struct {
	Value string
}

func (RuntimeFeedUpdateSnapshot) isRuntimeFeedUpdate()       {}
func (RuntimeFeedUpdateSession) isRuntimeFeedUpdate()        {}
func (RuntimeFeedUpdateSessionRemoved) isRuntimeFeedUpdate() {}
func (RuntimeFeedUpdateError) isRuntimeFeedUpdate()          {}

// Dropping a subscription cancels even a pending daemon long poll. The task
// owns no writer or relay connection; blocking projection reads are bounded.
type RuntimeFeed struct {
	Updates *sessionruntime.MpscReceiver[RuntimeFeedUpdate]
	task    *core.JoinHandle[struct{}]
	// stop ends the context every poll and read of the task runs under.
	stop context.CancelFunc
}

// Rust: `Drop::drop`.
func (r *RuntimeFeed) Drop() {
	r.stop()
}

type storedProjection = *struct {
	V0 core.MaterializedSession
	V1 core.ProjectionWindow
}

var projectionReaders = controller.NewSemaphore(4)

// A tail fetched at a cursor the daemon no longer holds. The feed takes a
// new snapshot and fetches again; nothing about the session is wrong.
type tailCursorExpired struct{}

// Rust: `Display::fmt`.
func (t *tailCursorExpired) Error() string {
	return "the daemon no longer holds this runtime cursor"
}

func spawnRuntimeFeedWith(workspaceID string, poll func(context.Context, string, uint64) (client.RuntimeProjection, error), load func(context.Context, string) (storedProjection, error)) RuntimeFeed {
	tx, updates := sessionruntime.NewMpsc[RuntimeFeedUpdate](32)
	ctx, stop := context.WithCancel(context.Background())
	task := core.Spawn(func() struct{} {
		// The consumer's receive ends once the task has: Rust's receiver
		// sees its only sender dropped.
		defer updates.Close()
		if err := runRuntimeFeed(ctx, workspaceID, poll, load, tx); err != nil {
			message := "Runtime feed stopped: " + strings.Join(core.ErrorChain(err), ": ")
			slog.Error(message)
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
	runtime client.RuntimeSessionView
	stored  sessionruntime.Result[storedProjection]
}

// runRuntimeFeed follows the daemon's runtime publication: each snapshot,
// then the views of the sessions whose published state moved, read from the
// store by a bounded number of readers. It ends quietly when ctx ends or the
// consumer is gone, and with an error when a reader task fails.
func runRuntimeFeed(ctx context.Context, workspaceID string, poll func(context.Context, string, uint64) (client.RuntimeProjection, error), load func(context.Context, string) (storedProjection, error), tx sessionruntime.MpscSender[RuntimeFeedUpdate]) error {
	revision := uint64(0)
	var convergence projectionConvergence
	published := map[string]publishedView{}
	var previousSessions core.SnapshotMap[string, client.RuntimeSessionView]
	var previousTranscripts core.SnapshotMap[string, client.SessionTail]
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
		snapshot.Sessions = core.SnapshotMap[string, client.RuntimeSessionView]{}
		var removed []string
		for id, runtimeArg := range previousSessions.Changes(sessions, client.RuntimeSessionViewEqual) {
			if runtimeArg != nil {
				if last, held := published[id]; !held || !last.matches(runtimeArg) {
					pendingIDs[id] = struct{}{}
				}
				continue
			}
			delete(published, id)
			delete(pendingIDs, id)
			delete(convergence.attempts, id)
			removed = append(removed, id)
		}
		previousSessions = sessions
		// A tail can change without its session's ordinal moving: a relay
		// actor reloaded from the store reports compacted content this way.
		for id, tail := range previousTranscripts.Changes(snapshot.Transcripts, client.SessionTailEqual) {
			if tail != nil && sessions.ContainsKey(id) {
				delete(published, id)
				pendingIDs[id] = struct{}{}
			}
		}
		previousTranscripts = snapshot.Transcripts
		// The snapshot keeps its live views: the dashboard reads each
		// session's policy-owned settings from them.
		snapshot.Sessions = sessions
		if tx.Send(ctx, RuntimeFeedUpdateSnapshot{Value: &snapshot}) != nil {
			return nil
		}
		// Forgetting a view here is announced, so a consumer never keeps a
		// copy this loop will not send again.
		for _, sessionID := range removed {
			if tx.Send(ctx, RuntimeFeedUpdateSessionRemoved{Value: sessionID}) != nil {
				return nil
			}
		}
		var pending []client.RuntimeSessionView
		for _, id := range slices.Sorted(maps.Keys(pendingIDs)) {
			if runtimeArg := sessions.GetShared(id); runtimeArg != nil {
				pending = append(pending, *runtimeArg)
			}
		}
		// Independent session reads overlap, without flooding SQLite or
		// leaving an unbounded number of blocking reads after cancellation.
		tasks := sessionruntime.NewJoinSet[runtimeProjectionRead]()
		retry := false
		ended, err := func() (bool, error) {
			defer tasks.AbortAll()
			for len(pending) > 0 || !tasks.IsEmpty() {
				for tasks.Len() < runtimeFeedReaders && len(pending) > 0 {
					runtimeArg := pending[0]
					pending = pending[1:]
					tasks.Spawn(ctx, func(taskCtx context.Context) runtimeProjectionRead {
						var stored sessionruntime.Result[storedProjection]
						if runtimeArg.Operational != nil {
							stored.Value, stored.Err = load(taskCtx, runtimeArg.SessionID)
						}
						return runtimeProjectionRead{runtime: runtimeArg, stored: stored}
					})
				}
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

func runtimeProjectionView(runtimeArg client.RuntimeSessionView, stored sessionruntime.Result[storedProjection], convergence *projectionConvergence) (client.ManagedSessionView, bool) {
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
		materialized, window := stored.Value.V0, stored.Value.V1
		if materialized.AppliedEventOrdinal > runtimeArg.ProjectionOrdinal ||
			(materialized.AppliedEventOrdinal == runtimeArg.ProjectionOrdinal &&
				materialized.AppliedEventDigest == runtimeArg.ProjectionDigest) {
			convergence.converged(runtimeArg.SessionID)
			return client.ManagedSessionView{
				Attention: runtimeArg.Attention,
				Snapshot: &core.ManagedSessionSnapshot{
					Materialized:               materialized,
					Window:                     window,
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
		Error:                &client.ViewError{Kind: client.ViewErrorKindProjectionIntegrity, Message: detail},
	}, true
}
