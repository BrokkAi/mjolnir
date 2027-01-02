// Port of the tests of mj-cli/src/go.rs.

package cli

import (
	"encoding/json"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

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

func TestDashboardCreateRequestDirectoryLaunch(t *testing.T) {
	directory := "/projects/demo "
	var dashboard tui.DashboardState
	for _, tc := range []struct {
		target  string
		project *string
		want    bool
	}{
		{"podman", nil, true},
		{"bare", &directory, false},
	} {
		t.Run(tc.target, func(t *testing.T) {
			action := dashboard.GoLaunchAction(tui.DashboardActionGoLaunch{
				Directory: directory,
				Recipe:    core.GoRecipe{TargetID: tc.target, ProjectDirectory: tc.project},
			})
			create, ok := action.(tui.DashboardActionCreateSession)
			if !ok {
				t.Fatalf("launch returned %T", action)
			}
			data, err := json.Marshal(dashboardCreateRequest(create))
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			if _, present := fields["directory_launch"]; present != tc.want {
				t.Fatalf("want directory_launch present=%t, got %s", tc.want, data)
			}
			var request client.CreateSessionRequest
			if err := json.Unmarshal(data, &request); err != nil {
				t.Fatal(err)
			}
			if request.DirectoryLaunch != tc.want || request.ProjectDirectory == nil || *request.ProjectDirectory != directory {
				t.Fatalf("want directory_launch=%t and folder %q, got %s", tc.want, directory, data)
			}
		})
	}
}
