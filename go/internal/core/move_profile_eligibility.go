package core

import "github.com/BrokkAi/mjolnir/go/internal/l10n"

// singleWorkspaceRoot reports whether a session working in bundle, with or
// without attached directories, gives its agent one workspace root. bundle is
// nil for a session that works in a folder (a bare target).
func singleWorkspaceRoot(bundle *ProjectBundle, hasAttached bool) bool {
	return !hasAttached && (bundle == nil || len(bundle.Repositories) <= 1)
}

// WorkspaceLaunchRefusal is why harness cannot start a session working in
// bundle (nil for a folder on a bare target) with or without attached
// directories: Muse Code's ACP bridge opens one workspace root. Registration
// and automatic profile selection both decide by it.
func WorkspaceLaunchRefusal(harness HarnessKind, bundle *ProjectBundle, hasAttached bool) (l10n.Message, bool) {
	if harness == HarnessKindMuse && !singleWorkspaceRoot(bundle, hasAttached) {
		return l10n.Msg("%s ACP supports one workspace root; use a single-repository bundle without attached directories", harness.DisplayName()), true
	}
	return l10n.Message{}, false
}

// MoveProfileRestrictions describes harnesses that cannot carry this session.
type MoveProfileRestrictions struct {
	reviewerHarness HarnessKind
	limitReviewer   bool
	noMuseACP       bool
}

// MoveProfileRejection identifies the reason a harness cannot be used.
type MoveProfileRejection uint8

const (
	MoveProfileAllowed MoveProfileRejection = iota
	MoveProfileReviewerHarness
	MoveProfileMuseWorkspace
)

// MoveProfileEligibility derives profile restrictions from the source checkout
// and durable reviewer role, without consulting individual profiles.
func MoveProfileEligibility(source *SessionRecord, checkout Checkout, config *Config, reviewer bool) MoveProfileRestrictions {
	return MoveProfileRestrictions{
		reviewerHarness: source.HarnessKind,
		limitReviewer:   reviewer,
		noMuseACP:       !SessionSupportsMuseACP(source, checkout, config),
	}
}

// SessionSupportsMuseACP reports whether the session has one workspace root.
func SessionSupportsMuseACP(source *SessionRecord, checkout Checkout, config *Config) bool {
	_, hasDirectory := checkout.ProjectDirectory()
	bundle := source.ProjectBundle(config)
	if hasDirectory {
		bundle = nil
	}
	return singleWorkspaceRoot(bundle, false)
}

// Allows reports whether this harness can be selected for the Move.
func (r MoveProfileRestrictions) Allows(harness HarnessKind) bool {
	return r.Rejection(harness) == MoveProfileAllowed
}

// Rejection returns the first restriction that excludes a harness.
func (r MoveProfileRestrictions) Rejection(harness HarnessKind) MoveProfileRejection {
	if r.limitReviewer && harness != r.reviewerHarness {
		return MoveProfileReviewerHarness
	}
	if r.noMuseACP && harness == HarnessKindMuse {
		return MoveProfileMuseWorkspace
	}
	return MoveProfileAllowed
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
