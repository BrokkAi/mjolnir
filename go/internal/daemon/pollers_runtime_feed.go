// Port of mj-daemon/src/pollers/runtime_feed.rs.

package daemon

import (
	"context"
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
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs RuntimeLaunchConfig::from")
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

// Rust: `From::from` for `RuntimeLaunchConfig`.
func RuntimeLaunchConfigFromRuntimeMetadata(metadata *client.RuntimeMetadata) RuntimeLaunchConfig {
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs RuntimeLaunchConfig::from")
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
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs PublishedView::of")
}

func (p *publishedView) matches(runtimeArg *client.RuntimeSessionView) bool {
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs PublishedView::matches")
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
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs ProjectionConvergence::converged")
}

// Give a lifecycle rollback and the daemon's cached relay view a bounded
// window to converge. Repeating the same mismatch eventually reports the
// integrity failure instead of hiding it indefinitely.
func (p *projectionConvergence) shouldRetry(sessionID string, mismatch projectionMismatch) bool {
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs ProjectionConvergence::should_retry")
}

// Read-only updates shared by the dashboard and workspace preview. A snapshot
// precedes its session views, so consumers can establish membership first.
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
}

// Rust: `Drop::drop`.
func (r *RuntimeFeed) Drop() {
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs RuntimeFeed::drop")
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
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs TailCursorExpired::fmt")
}

func spawnRuntimeFeedWith(workspaceID string, poll func(context.Context, string, uint64) (client.RuntimeProjection, error), load func(context.Context, string) (storedProjection, error)) RuntimeFeed {
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs spawn_runtime_feed_with")
}

// A stopped daemon is a state the person can act on, not an I/O error.
func refreshFailureNotice(errorArg error) string {
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs refresh_failure_notice")
}

func runRuntimeFeed(ctx context.Context, workspaceID string, poll func(context.Context, string, uint64) (client.RuntimeProjection, error), load func(context.Context, string) (storedProjection, error), tx sessionruntime.MpscSender[RuntimeFeedUpdate]) error {
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs run_runtime_feed")
}

func runtimeProjectionView(runtimeArg client.RuntimeSessionView, stored sessionruntime.Result[storedProjection], convergence *projectionConvergence) (client.ManagedSessionView, bool) {
	panic("unported: mj-daemon/src/pollers/runtime_feed.rs runtime_projection_view")
}
