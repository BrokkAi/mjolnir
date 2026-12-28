// Port of the tests of mj-cli/src/go.rs.

package cli

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

func goTestEntry(id, name string) core.WorkspaceRecord {
	return core.WorkspaceRecord{ID: id, Name: name, SessionCount: 1}
}

// goTestFind is the id of the workspace directoryWorkspace picks, if any.
func goTestFind(workspaces []core.WorkspaceRecord, boundID *string, legacyName, dashboardName string, boundElsewhere map[string]struct{}) *string {
	entry := directoryWorkspace(workspaces, boundID, legacyName, dashboardName, boundElsewhere)
	if entry == nil {
		return nil
	}
	id := entry.ID
	return &id
}

func goTestRequireID(t *testing.T, got *string, want *string) {
	t.Helper()
	switch {
	case got == nil && want == nil:
	case got == nil || want == nil || *got != *want:
		t.Fatalf("workspace %v, want %v", got, want)
	}
}

func TestDirectoryEntryIgnoresRecentWorkspaceAndNameCollisions(t *testing.T) {
	nothingBound := map[string]struct{}{}
	find := func(workspaces []core.WorkspaceRecord, boundID *string) *string {
		return goTestFind(workspaces, boundID, "legacy", "folder", nothingBound)
	}
	workspaces := []core.WorkspaceRecord{
		goTestEntry("recent", "project"),
		goTestEntry("bound", "renamed by user"),
	}
	bound, deleted, original := "bound", "deleted", "original"
	goTestRequireID(t, find(workspaces, &bound), &bound)
	goTestRequireID(t, find(workspaces, nil), nil)
	goTestRequireID(t, find(workspaces, &deleted), nil)
	legacy := []core.WorkspaceRecord{goTestEntry("original", "legacy")}
	goTestRequireID(t, find(legacy, nil), &original)
}

// Plain `mj` in `~/demo` created the workspace "demo"; `mj go` in the same
// folder then created "demo (2)" beside it (launch finding R13-10). `mj go`
// now reuses the workspace the dashboard named after the folder, unless
// another folder's `mj go` already owns it.
//
// Hard-won: f993591af7: Launch finding R13-10 found `mj` and `mj go` creating two workspaces for one folder; the resolver now reuses the dashboard workspace unless another folder owns it.
func TestGoReusesTheWorkspaceTheDashboardNamedAfterTheFolder(t *testing.T) {
	workspaces := []core.WorkspaceRecord{goTestEntry("recent", "other"), goTestEntry("dashboard", "Demo")}
	dashboard := "dashboard"
	goTestRequireID(t, goTestFind(workspaces, nil, "legacy", "demo", map[string]struct{}{}), &dashboard)

	boundElsewhere := map[string]struct{}{"dashboard": {}}
	if got := goTestFind(workspaces, nil, "legacy", "demo", boundElsewhere); got != nil {
		t.Fatalf("a workspace another folder is bound to was borrowed: %q", *got)
	}
}

func TestGoRecipeDefersFolderResolutionUntilRegistration(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"account": core.NewHarnessProfile(core.HarnessKindCodex, "/profiles/codex")}
	config.Targets = map[string]core.TargetTemplate{"podman": core.TargetTemplateLocalPodman{}}
	recipe := core.GoRecipe{ProfileID: "account", TargetID: "podman"}
	const directory = "/projects/new "
	resolved, err := resolveGoRecipe(&config, directory, recipe)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.BundleID != nil || resolved.ProjectDirectory != nil {
		t.Fatalf("folder launch = %+v", resolved)
	}
	id := "saved"
	recipe.BundleID = &id
	resolved, err = resolveGoRecipe(&config, directory, recipe)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.BundleID == nil || *resolved.BundleID != id || resolved.ProjectDirectory != nil {
		t.Fatalf("saved project launch = %+v", resolved)
	}
}

func TestGoFolderRepairUsesTheSubmittedDirectory(t *testing.T) {
	directory := "/work/folder "
	create := tui.DashboardActionCreateSession{ProjectDirectory: &directory, TargetTemplateID: "podman"}
	request := dashboardCreateRequest(create)
	if request.BundleID != "" || request.ProjectDirectory == nil || *request.ProjectDirectory != directory {
		t.Fatalf("registration = %+v", request)
	}
	for _, retry := range []tui.DashboardAction{create, tui.DashboardActionPreflightCreateSession{Launch: create}} {
		if got := repairProjectDirectory(retry); got == nil || *got != directory {
			t.Fatalf("repair for %T lost the folder", retry)
		}
	}
}
