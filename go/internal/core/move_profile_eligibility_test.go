package core

import (
	"slices"
	"testing"
)

func TestMoveProfileEligibilityUsesReviewerAndActualCheckout(t *testing.T) {
	config := DefaultConfig()
	config.Bundles["project"] = ProjectBundle{Repositories: []ProjectRepository{{}, {}}}
	source := &SessionRecord{HarnessKind: HarnessKindCodex, BundleID: "project"}
	workspace := CheckoutManagedWorkspace{}
	ordinary := MoveProfileEligibility(source, workspace, &config, false)
	if ordinary.Allows(HarnessKindMuse) || !ordinary.Allows(HarnessKindMuseNative) || !ordinary.Allows(HarnessKindOpenCode) {
		t.Fatalf("multi-root Move restrictions: %+v", ordinary.ExcludedHarnesses())
	}
	if !slices.Contains(ordinary.ExcludedHarnesses(), HarnessKindMuse.ID()) {
		t.Fatal("Muse ACP is missing from excluded harness IDs")
	}
	reviewer := MoveProfileEligibility(source, workspace, &config, true)
	if !reviewer.Allows(HarnessKindCodex) || reviewer.Allows(HarnessKindOpenCode) {
		t.Fatalf("reviewer restrictions: %+v", reviewer.ExcludedHarnesses())
	}
	attached := MoveProfileEligibility(source, CheckoutAttached{Path: "/project"}, &config, false)
	if len(attached.ExcludedHarnesses()) != 0 {
		t.Fatalf("attached checkout is unrestricted: %+v", attached.ExcludedHarnesses())
	}
}
