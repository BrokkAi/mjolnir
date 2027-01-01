package core

import "github.com/BrokkAi/mjolnir/go/internal/l10n"

// singleWorkspaceRoot reports whether a session working in bundle, with or
// without attached directories, gives its agent one workspace root. bundle is
// nil for a session that works in a folder (a bare target).
func singleWorkspaceRoot(bundle *ProjectBundle, hasAttached bool) bool {
	return !hasAttached && (bundle == nil || len(bundle.Repositories) <= 1)
}

// WorkspaceLaunchRefusedCode identifies a WorkspaceLaunchRefusal. The harness
// cannot open the workspace, so a client may offer to remove attached directories.
const WorkspaceLaunchRefusedCode = "workspace_launch_refused"

// WorkspaceLaunchRefusal is why harness cannot start a session working in
// bundle (nil for a folder on a bare target) with or without attached
// directories. Muse Code and River Pilot each open one workspace root. Registration
// and automatic profile selection both decide by it.
func WorkspaceLaunchRefusal(harness HarnessKind, bundle *ProjectBundle, hasAttached bool) (l10n.Message, bool) {
	if (harness == HarnessKindMuse || harness == HarnessKindRiver) && !singleWorkspaceRoot(bundle, hasAttached) {
		return l10n.Msg("%s ACP supports one workspace root; use a single-repository bundle without attached directories", harness.DisplayName()), true
	}
	return l10n.Message{}, false
}

// MoveProfileRestrictions describes harnesses that cannot carry this session.
type MoveProfileRestrictions struct {
	reviewerHarness HarnessKind
	limitReviewer   bool
	bundle          *ProjectBundle
}

// MoveProfileEligibility derives profile restrictions from the source checkout
// and durable reviewer role, without consulting individual profiles.
func MoveProfileEligibility(source *SessionRecord, checkout Checkout, config *Config, reviewer bool) MoveProfileRestrictions {
	return MoveProfileRestrictions{
		reviewerHarness: source.HarnessKind,
		limitReviewer:   reviewer,
		bundle:          sessionWorkspaceBundle(source, checkout, config),
	}
}

func sessionWorkspaceBundle(source *SessionRecord, checkout Checkout, config *Config) *ProjectBundle {
	if _, ok := checkout.ProjectDirectory(); ok {
		return nil
	}
	return source.ProjectBundle(config)
}

// Allows reports whether a Move without attached directories can use harness.
func (r MoveProfileRestrictions) Allows(harness HarnessKind) bool {
	_, refused := r.WorkspaceRefusal(harness, false)
	return !r.RejectsReviewerHarness(harness) && !refused
}

// RejectsReviewerHarness reports whether a reviewer session would leave its
// harness for harness.
func (r MoveProfileRestrictions) RejectsReviewerHarness(harness HarnessKind) bool {
	return r.limitReviewer && harness != r.reviewerHarness
}

// WorkspaceRefusal is why harness cannot open this session's workspace after a
// Move whose destination opens attached directories (keepsAttached) or none. Move
// preparation, the Move's automatic draw and its pinned check all decide by it.
func (r MoveProfileRestrictions) WorkspaceRefusal(harness HarnessKind, keepsAttached bool) (l10n.Message, bool) {
	return WorkspaceLaunchRefusal(harness, r.bundle, keepsAttached)
}

// ExcludedHarnesses returns the wire IDs of excluded harnesses.
func (r MoveProfileRestrictions) ExcludedHarnesses() []string {
	var excluded []string
	for _, harness := range HarnessKindAll {
		if !r.Allows(harness) {
			excluded = append(excluded, harness.ID())
		}
	}
	return excluded
}
