// Port of mj-daemon/src/pollers/runtime_feed.rs.

package daemonfeed

import (
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// AlertBatch is one delivery of the alert stream: the daemon's alert
// sequence it reaches and the events it adds (Rust's
// `(u64, Vec<AlertEvent>)`).
type AlertBatch struct {
	Sequence uint64
	Events   []wiretypes.AlertEvent
}

// RemoteDashboardWorkerPoller is every feed a dashboard follows from the
// daemon's runtime publication.
type RemoteDashboardWorkerPoller struct {
	Alerts   *async.Unbounded[AlertBatch]
	Updates  *sessionruntime.SessionManagerUpdates
	Control  sessionruntime.SessionManagerControl
	Shutdown *sessionruntime.SessionManagerShutdown
	State    *async.WatchCell[RuntimeStateUpdate]
	// SubagentParents is the sending side: the dashboard says which
	// sessions' sub-agents it shows.
	SubagentParents *async.WatchCell[map[string]struct{}]
	// Reviews the daemon is running for this workspace's sessions.
	Reviews *async.WatchCell[[]wiretypes.RuntimeReviewView]
	// Notices carries one-time events and the current staging warning.
	Notices       *async.WatchCell[NoticePublication]
	DecisionCards *async.WatchCell[[]core.DecisionCard]
	// UIRequests are dashboard requests made on the person's behalf
	// (`mj ui`), oldest first.
	UIRequests *async.WatchCell[[]wiretypes.UiRequest]
	// Quotas is what the daemon knows about quota. The daemon is the only
	// prober.
	Quotas              *async.WatchCell[QuotaPublication]
	ProfileCapabilities *async.WatchCell[core.ProfileCapabilitiesSnapshot]
	Config              *async.WatchCell[RuntimeLaunchConfig]
	Health              *async.WatchCell[RuntimeFeedHealth]
}

// QuotaPublication is the quota snapshot one daemon published.
type QuotaPublication struct {
	// Incarnation is the daemon that published Snapshot.
	Incarnation string
	Snapshot    wiretypes.QuotaSnapshot
}

// NoticePublication is the background notices one daemon published.
type NoticePublication struct {
	// Incarnation is the daemon that published Notices. Every daemon numbers
	// its notices from one (wiretypes.RuntimeNoticeCursor).
	Incarnation       string
	Notices           []wiretypes.RuntimeNotice
	CreationNoticeIDs []uint64
	// StagingWarning remains visible until a publication clears it.
	StagingWarning string
	// StartupDiagnostics is what the daemon found wrong while it started;
	// a surface reports each once (RuntimeNoticeCursor).
	StartupDiagnostics []wiretypes.StartupDiagnostic
}

// QuotaCycles is how many quota cycles one daemon has finished. Every daemon
// counts from zero, so two counts compare only within one incarnation: a
// replacement's first cycle can carry the number its predecessor stopped at.
type QuotaCycles struct {
	Incarnation string
	Finished    uint64
}

// Cycles is the finished-cycle count of the daemon that published p.
func (p QuotaPublication) Cycles() QuotaCycles {
	return QuotaCycles{Incarnation: p.Incarnation, Finished: p.Snapshot.Cycles}
}

// RuntimeLaunchConfig is the configuration and launch verdicts from the
// same capture.
type RuntimeLaunchConfig struct {
	Incarnation           string
	Revision              uint64
	ProfileCapabilityKeys map[string]string
	Config                core.Config
	Availability          core.SharedSnapshot[wiretypes.RuntimeAvailability]
}

// RuntimeStateUpdate carries records and lifecycle ownership, which must
// reach the surface in the same frame.
type RuntimeStateUpdate struct {
	PriorityNotifications *core.PriorityNotifications
	PriorityActivity      *core.PriorityActivity
	Verdicts              core.SnapshotMap[string, wiretypes.SessionVerdict]
	SubagentParents       map[string]struct{}
	OperatorPresence      core.OperatorPresence
	SessionCPU            core.SnapshotMap[string, wiretypes.SessionCpuView]
	LaunchPreferences     core.LaunchPreferences
	// ContainerSizes is the container size remembered for each host. The
	// feed is the dashboard's only source for it, so a failed read of the
	// stored metadata cannot leave it stale.
	ContainerSizes         core.SnapshotMap[string, core.HostContainerSize]
	NativeAgents           core.SnapshotMap[string, core.NativeAgentView]
	WorkspaceNames         map[string]string
	DefaultWorkspaceExists bool
	Revision               uint64
	Records                core.SnapshotMap[string, core.SessionRecord]
	EnvironmentOwners      core.SnapshotMap[string, string]
	// Sessions are the live worker views, including the controller-owned
	// session config policy.
	Sessions       core.SnapshotMap[string, wiretypes.RuntimeSessionView]
	WakingSessions wiretypes.SortedStringSet
	Lifecycles     []wiretypes.RuntimeLifecycleView
	Moves          core.SnapshotMap[string, core.MoveOperation]
	// Subagents are the parent/child relations for the sessions in Records,
	// so a surface can keep a daemon-created child out of the real workspace
	// without a full state reload.
	Subagents core.SnapshotMap[string, core.SubagentMetadata]
	// LaunchRecency is the session creation history for project-list
	// ordering and the legacy fallback.
	LaunchRecency          []wiretypes.LaunchRecency
	NotificationCards      *core.SnapshotMap[string, wiretypes.NotificationCard]
	UnreadFrontiers        core.SnapshotMap[string, uint64]
	NotificationDismissals core.SnapshotMap[string, core.NotificationDismissal]
	FormHolders            core.SnapshotMap[string, string]
	SessionAttention       core.SnapshotMap[string, core.SessionAttention]
	RecentLaunch           *core.RecentLaunch
	// ContainerUpgradeSessions and FailedLaunchRetries are sets of session
	// ids.
	ContainerUpgradeSessions map[string]struct{}
	FailedLaunchRetries      map[string]struct{}
	HostCapacities           []wiretypes.RuntimeHostCapacity
	// Storage is the daemon storage owner's verdict per target host.
	Storage []core.TargetStorageView
	// ContainerCapacities is the daemon's reservation-adjusted container
	// headroom per deployment host. Terminal surfaces consume this instead
	// of recalculating it.
	ContainerCapacities map[string]wiretypes.RuntimeContainerCapacity
}
