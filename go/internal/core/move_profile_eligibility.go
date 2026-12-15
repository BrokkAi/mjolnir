package core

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
	return hasDirectory || bundle == nil || len(bundle.Repositories) == 1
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
