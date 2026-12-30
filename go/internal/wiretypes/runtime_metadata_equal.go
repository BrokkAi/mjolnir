package wiretypes

import (
	"maps"
	"reflect"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Equal is Rust's derived PartialEq: the serialized fields and the mount
// history serde skips. Two values are equal when they serialize to the same
// JSON, so an absent list or map equals an empty one, a field that is omitted
// when empty compares as the rule says, and a type with its own MarshalJSON
// compares what it writes.
//
// Serializing the whole metadata on every capture was most of a busy
// daemon's work: the session-keyed maps hold thousands of entries. Every
// field is compared directly here. The fields whose types are large, nested
// and rarely change keep a JSON comparison, after a check that both sides
// publish the same value (SharedSnapshot, SnapshotMap):
//
//   - Config, ProfileCapabilities, Quotas, Availability: rarely republished.
//   - Storage and HostCapacities: a few rows, republished on a probe.
//   - The review phase, roles, verdict and questions of a running review.
//   - The action of a UI request.
//
// A value that cannot be serialized (a CardFormSource out of range) made the
// JSON comparison report a difference even between identical copies; it now
// compares by its fields.
func (m *RuntimeMetadata) Equal(other *RuntimeMetadata) bool {
	if m == other {
		return true
	}
	if !maps.Equal(m.ProfileCapabilityKeys, other.ProfileCapabilityKeys) || m.AlertHighSequence != other.AlertHighSequence ||
		m.OperatorPresence != other.OperatorPresence {
		return false
	}
	// Published values first: an unchanged one is settled by identity.
	if !m.Config.PtrEq(other.Config) && !sharedConfigEqual(m.Config, other.Config) ||
		!m.ProfileCapabilities.Equal(other.ProfileCapabilities, feedJSONEqual[core.ProfileCapabilitiesSnapshot]) ||
		!m.Availability.Equal(other.Availability, func(a, b *RuntimeAvailability) bool {
			return feedJSONEqual(&a.Browser, &b.Browser) && feedJSONEqual(a, b)
		}) ||
		!m.Quotas.Equal(other.Quotas, feedJSONEqual[QuotaSnapshot]) ||
		!m.Storage.Equal(other.Storage, func(a, b *[]core.TargetStorageView) bool {
			return sliceEqual(*a, *b, feedJSONEqual[core.TargetStorageView])
		}) ||
		!m.HostCapacities.Equal(other.HostCapacities, func(a, b *[]RuntimeHostCapacity) bool {
			return sliceEqual(*a, *b, feedJSONEqual[RuntimeHostCapacity])
		}) ||
		!m.ContainerCapacities.Equal(other.ContainerCapacities, containerCapacitiesEqual) ||
		!m.LaunchRecency.Equal(other.LaunchRecency, func(a, b *[]LaunchRecency) bool {
			return slices.Equal(*a, *b)
		}) {
		return false
	}
	if !m.UnreadFrontiers.Equal(other.UnreadFrontiers, feedComparableEqual[uint64]) ||
		!m.NotificationDismissals.Equal(other.NotificationDismissals, notificationDismissalEqual) ||
		!m.FormHolders.Equal(other.FormHolders, feedComparableEqual[string]) ||
		!m.SessionAttention.Equal(other.SessionAttention, feedComparableEqual[core.SessionAttention]) ||
		!m.ContainerSizes.Equal(other.ContainerSizes, feedComparableEqual[core.HostContainerSize]) ||
		!m.MountHistory.Equal(other.MountHistory, func(a, b *[]string) bool { return slices.Equal(*a, *b) }) ||
		!notificationCardsEqual(m.NotificationCards, other.NotificationCards) {
		return false
	}
	return slices.EqualFunc(m.AlertEvents, other.AlertEvents, alertEventEqual) &&
		maps.Equal(m.DefaultTargets, other.DefaultTargets) &&
		launchPreferencesEqual(&m.LaunchPreferences, &other.LaunchPreferences) &&
		maps.Equal(m.WorkspaceNames, other.WorkspaceNames) &&
		slices.Equal(m.Workspaces, other.Workspaces) &&
		m.DefaultWorkspaceExists == other.DefaultWorkspaceExists &&
		maps.Equal(m.WakingSessions, other.WakingSessions) &&
		sliceEqual(m.Lifecycles, other.Lifecycles, runtimeLifecycleEqual) &&
		sliceEqual(m.Reviews, other.Reviews, runtimeReviewEqual) &&
		// What a notice says on the wire; Words is the same sentence in pieces
		// and is not compared.
		slices.EqualFunc(m.Notices, other.Notices, func(a, b RuntimeNotice) bool {
			return a.ID == b.ID && a.SessionID == b.SessionID && a.Text == b.Text
		}) &&
		m.StagingWarning == other.StagingWarning &&
		slices.EqualFunc(m.StartupDiagnostics, other.StartupDiagnostics, func(a, b StartupDiagnostic) bool { return a.Text == b.Text }) &&
		slices.Equal(m.CreationNoticeIDs, other.CreationNoticeIDs) &&
		sliceEqual(m.UIRequests, other.UIRequests, uiRequestEqual) &&
		recentLaunchEqual(m.RecentLaunch, other.RecentLaunch) &&
		maps.Equal(m.ContainerUpgradeSessions, other.ContainerUpgradeSessions) &&
		maps.Equal(m.FailedLaunchRetries, other.FailedLaunchRetries)
}

// sliceEqual compares two lists element by element; an absent list equals an
// empty one.
func sliceEqual[T any](a, b []T, eq func(x, y *T) bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !eq(&a[i], &b[i]) {
			return false
		}
	}
	return true
}

// optionalEqual compares two optional values by what they point at.
func optionalEqual[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func recentLaunchEqual(a, b *core.RecentLaunch) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ProfileID == b.ProfileID && a.TargetID == b.TargetID && a.BundleID == b.BundleID &&
		optionalEqual(a.ProjectDirectory, b.ProjectDirectory)
}

// sharedConfigEqual compares two configurations that are not the same
// publication. An unset one serializes as the default configuration.
func sharedConfigEqual(a, b core.SharedSnapshot[core.Config]) bool {
	unset := core.SharedSnapshot[core.Config]{}
	if a.PtrEq(unset) {
		a = core.NewSharedSnapshot(core.DefaultConfig())
	}
	if b.PtrEq(unset) {
		b = core.NewSharedSnapshot(core.DefaultConfig())
	}
	return feedJSONEqual(a.Get(), b.Get())
}

func containerCapacitiesEqual(a, b *map[string]RuntimeContainerCapacity) bool {
	return maps.EqualFunc(*a, *b, func(x, y RuntimeContainerCapacity) bool {
		return x.Capacity == y.Capacity && slices.Equal(x.TargetIDs, y.TargetIDs)
	})
}

// alertEventEqual compares alerts without their words: an alert never changes
// once it has its sequence number.
func alertEventEqual(a, b AlertEvent) bool {
	a.Words, b.Words = nil, nil
	return a == b
}

// notificationCardsEqual: an absent set of cards is not an empty one, which
// serializes as {}.
func notificationCardsEqual(a, b *core.SnapshotMap[string, NotificationCard]) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b, notificationCardEqual)
}

func notificationCardEqual(a, b *NotificationCard) bool {
	return a.SinceMs == b.SinceMs && a.Badge == b.Badge &&
		sliceEqual(a.Entries, b.Entries, notificationStackEntryEqual) &&
		notificationDismissalEqual(&a.Dismissal, &b.Dismissal) &&
		optionalEqual(a.Holder, b.Holder) &&
		cardFormEqual(a.Form, b.Form)
}

// cardFormEqual compares the words by value: each publication reads them anew.
func cardFormEqual(a, b *CardForm) bool {
	if a == nil || b == nil {
		return a == b
	}
	left, right := *a, *b
	left.Words, right.Words = nil, nil
	return left == right && reflect.DeepEqual(a.Words, b.Words)
}

func notificationStackEntryEqual(a, b *core.NotificationStackEntry) bool {
	return a.CompletedOrdinal == b.CompletedOrdinal && a.PublishedOrdinal == b.PublishedOrdinal && a.MessageRevision == b.MessageRevision && a.CompletedAtMs == b.CompletedAtMs &&
		a.Kind == b.Kind && optionalEqual(a.Relevance, b.Relevance) && entryMessageEqual(a.Message, b.Message)
}

// entryMessageEqual compares messages as they serialize: by variant and text.
func entryMessageEqual(a, b core.EntryMessage) bool {
	switch left := a.(type) {
	case nil:
		return b == nil
	case core.EntryMessageLocating:
		_, ok := b.(core.EntryMessageLocating)
		return ok
	case core.EntryMessageNone:
		_, ok := b.(core.EntryMessageNone)
		return ok
	case core.EntryMessageFound:
		right, ok := b.(core.EntryMessageFound)
		return ok && left == right
	}
	return feedJSONEqual(&a, &b)
}

// notificationDismissalEqual compares dismissals as they serialize: by variant
// and content, with an absent dismissal as null.
func notificationDismissalEqual(a, b *core.NotificationDismissal) bool {
	switch left := (*a).(type) {
	case nil:
		return *b == nil
	case core.NotificationDismissalFailure:
		right, ok := (*b).(core.NotificationDismissalFailure)
		return ok && left.Value.Generation == right.Value.Generation &&
			left.Value.State == right.Value.State &&
			optionalEqual(left.Value.LastError, right.Value.LastError)
	case core.NotificationDismissalQuestion:
		right, ok := (*b).(core.NotificationDismissalQuestion)
		return ok && left == right
	case core.NotificationDismissalReadThrough:
		right, ok := (*b).(core.NotificationDismissalReadThrough)
		return ok && left == right
	case core.NotificationDismissalStack:
		right, ok := (*b).(core.NotificationDismissalStack)
		return ok && left == right
	case core.NotificationDismissalAnswer:
		right, ok := (*b).(core.NotificationDismissalAnswer)
		return ok && left == right
	case core.NotificationDismissalWorkComplete:
		right, ok := (*b).(core.NotificationDismissalWorkComplete)
		return ok && left == right
	}
	return feedJSONEqual(a, b)
}

func launchPreferencesEqual(a, b *core.LaunchPreferences) bool {
	return maps.EqualFunc(a.LastSubagentPolicies, b.LastSubagentPolicies, core.SubagentPolicy.Equal)
}

func runtimeLifecycleEqual(a, b *RuntimeLifecycleView) bool {
	return a.OperationID == b.OperationID && a.Cancellable == b.Cancellable &&
		a.SessionID == b.SessionID && a.Kind == b.Kind &&
		a.StartedAtEpochSeconds == b.StartedAtEpochSeconds &&
		optionalEqual(a.MoveOperationID, b.MoveOperationID) &&
		optionalEqual(a.ResumeDestination, b.ResumeDestination) &&
		optionalEqual(a.Notice, b.Notice) &&
		sliceEqual(a.ActiveStages, b.ActiveStages, func(x, y *DaemonPair[core.ProvisionStage, uint64]) bool {
			return x.Second == y.Second && provisionStageEqual(&x.First, &y.First)
		})
}

// provisionStageEqual compares stages as ProvisionStage.MarshalJSON writes
// them: only the kinds that carry a harness or step write them.
func provisionStageEqual(a, b *core.ProvisionStage) bool {
	if a.Kind != b.Kind {
		return false
	}
	if a.Kind == core.ProvisionStageInstalling {
		return a.Harness == b.Harness
	}
	if a.Kind == core.ProvisionStagePreparingHarness {
		return a.Harness == b.Harness && a.Step == b.Step && a.SinceMs == b.SinceMs
	}
	return true
}

// runtimeReviewEqual compares the identifying fields directly. A running
// review's phase, roles, verdict and questions are deeply nested and exist
// only while a review runs, so they keep the JSON comparison.
func runtimeReviewEqual(a, b *RuntimeReviewView) bool {
	if a.SessionID != b.SessionID || a.ReviewID != b.ReviewID || a.Status != b.Status ||
		!optionalEqual(a.ChildSessionID, b.ChildSessionID) || !slices.Equal(a.Roots, b.Roots) {
		return false
	}
	left, right := *a, *b
	for _, view := range []*RuntimeReviewView{&left, &right} {
		view.ChildSessionID, view.SessionID, view.ReviewID, view.Roots, view.Status = nil, "", "", nil, ""
	}
	return feedJSONEqual(&left, &right)
}

// uiRequestEqual compares the identity directly; the action is a union of
// request bodies and keeps the JSON comparison.
func uiRequestEqual(a, b *UiRequest) bool {
	return a.Incarnation == b.Incarnation && a.ID == b.ID &&
		optionalEqual(a.FromSessionID, b.FromSessionID) &&
		feedJSONEqual(&a.Action, &b.Action)
}
