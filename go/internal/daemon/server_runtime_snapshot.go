// Port of mj-daemon/src/server_runtime/snapshot.rs.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// The live, per-session projections the phone snapshot layers on top of the
// controller's durable state. They arrive from relay snapshots rather than
// from disk, so they travel together instead of as separate arguments.
type phoneSessionViews struct {
	nativeAgents   map[string][]core.NativeAgent
	conversations  *core.SnapshotMap[string, conversationPreview]
	sessions       *core.SnapshotMap[string, client.RuntimeSessionView]
	projectSources *core.SnapshotMap[string, resolvedProjectSource]
	// Lifecycle operations running now, keyed by session.
	operations map[string]server.ViewerOperation
	// Durable Move records, projected without diagnostics or checkpoint paths.
	moveRecoveries map[string]sessiontypes.ViewerMoveRecovery
	// The most recent capacity reading per probe target.
	capacity       []server.ViewerTargetCapacity
	launchFailures []server.ViewerLaunchFailure
	// Reviews the daemon is running, by session. The phone shows the most
	// notable review of a session and every review's questions.
	reviews map[string][]client.RuntimeReviewView
}

// The open reviews of each session that has any.
func viewerReviews(reviews []client.RuntimeReviewView) map[string][]client.RuntimeReviewView {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs viewer_reviews")
}

// Project the capacity service's readings and refresh status for the phone.
func viewerCapacity(metadata *client.RuntimeMetadata, now uint64) []server.ViewerTargetCapacity {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs viewer_capacity")
}

func hostCapacityForTarget(metadata *client.RuntimeMetadata, targetID string) *client.RuntimeHostCapacity {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs host_capacity_for_target")
}

type targetContainerSizing struct {
	remembered *core.HostContainerSize
	capacity   *core.HostContainerCapacity
	def        core.HostContainerSize
}

func snapshotTargetContainerSizing(template core.TargetTemplate, metadata *client.RuntimeMetadata, host *client.RuntimeHostCapacity) (targetContainerSizing, bool) {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs target_container_sizing")
}

// Turn one lifecycle operation into the projection a phone follows.
func viewerOperation(view *client.RuntimeLifecycleView) server.ViewerOperation {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs viewer_operation")
}

// What the phone may do with one session.
//
// Everything here is a fact the controller holds and the browser cannot:
// whether the session manager is driving this session, what the agent said it
// supports, and whether a lifecycle operation already owns it.
func viewerCapabilities(session *server.ViewerSession, operational *core.RelayOperationalState, operation *server.ViewerOperation, facts *core.AcpSessionFacts) server.ViewerSessionCapabilities {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs viewer_capabilities")
}

// The Mjolnir commands a phone may offer for one session.
//
// The list is built here, from what this session can actually do, and
// published: the browser used to keep its own copy, which is how `/review`
// was missing from the phone while the terminal had it.
func phoneCommands(session *server.ViewerSession, operational *core.RelayOperationalState) []server.ViewerMjCommand {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs phone_commands")
}

// Nested in `phone_commands` in Rust.
var phoneCommandsBaseCommands sessionruntime.OnceLock[[]server.ViewerMjCommand]

// The open reviews, keyed by session, for one snapshot.
type viewerMoveRecoveries = map[string]sessiontypes.ViewerMoveRecovery

type viewerRecordSelection struct {
	ids                 map[string]struct{}
	children            server.ViewerChildren
	failedLaunchRetries *map[string]struct{}
}

// Rust notes: param 4 pattern `(revision, now)`
func viewerSnapshotSelected(controllerArg *controller.Controller, workspaces []core.WorkspaceRecord, quotas map[string]client.ProfileQuota, views *phoneSessionViews, revisionNow struct {
	V0 uint64
	V1 uint64
}, selection viewerRecordSelection, capture *client.RuntimeProjection) server.ViewerSnapshot {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs viewer_snapshot_selected")
}

func browserAvailability(verdict *client.AvailabilityVerdict, publicReason *string) client.AvailabilityVerdict {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs browser_availability")
}

func questionMessage(live *core.RelayOperationalState, attention core.SessionAttention) (string, bool) {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs question_message")
}

func viewerActivityDetails(details *client.SessionActivityDetails) server.ViewerActivityDetails {
	panic("unported: mj-daemon/src/server_runtime/snapshot.rs viewer_activity_details")
}
