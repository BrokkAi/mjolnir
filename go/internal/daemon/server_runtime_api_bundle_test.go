package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// afterSaveExports runs afterSave once the daemon has saved a bundle and
// before the bundle route builds its answer; its error fails the request.
type afterSaveExports struct {
	delegationExports
	afterSave func() error
}

func (e afterSaveExports) CreateBundleFromSources(ctx context.Context, sources []string, discovered bool, creation *core.UpgradeWork) (controller.QuickBundleCreation, error) {
	created, err := e.delegationExports.CreateBundleFromSources(ctx, sources, discovered, creation)
	if err != nil {
		return created, err
	}
	return created, e.afterSave()
}

// POST /api/v1/bundles with include_project answers with the project the
// daemon saved, exactly as GET /api/v1/projects shows it. The checkout moves
// away right after the save, so any second read of the repository would
// fail the request although the bundle is saved.
func TestCreatedBundleAnswersWithTheSavedProjectAfterTheCheckoutMoves(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	installIsolatedWriter(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkout := func(name string) string {
		t.Helper()
		directory := filepath.Join(root, name)
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"init", "--quiet"}, {"remote", "add", "origin", "https://github.com/example/" + name + ".git"}} {
			command := exec.Command("git", args...)
			command.Dir = directory
			if output, err := core.RunWithInput(command, nil); err != nil || !output.Status.Success() {
				t.Fatalf("git %q: %v %s", args, err, output.Stderr)
			}
		}
		return directory
	}
	state := testRuntimeStateLoadingTheStore(t)
	var move func() error
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, afterSaveExports{delegationExports{state}, func() error {
		if move == nil {
			return nil
		}
		return move()
	}})
	create := func(source string) (string, json.RawMessage) {
		t.Helper()
		result, err := backend.CreateBundle(t.Context(), source, nil, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Failed {
			t.Fatalf("bundle creation failed after the save: %#v", result.Err)
		}
		if result.Value.Project == nil || result.Value.Project.BundleID != result.Value.BundleID {
			t.Fatalf("answer = %#v", result.Value)
		}
		answer, err := json.Marshal(result.Value.Project)
		if err != nil {
			t.Fatal(err)
		}
		return result.Value.BundleID, answer
	}
	movedAway := func(directory string) func() error {
		return func() error { return os.Rename(directory, directory+"-moved") }
	}
	shown := func(bundleID string) json.RawMessage {
		t.Helper()
		catalog, err := state.ProjectCatalog(t.Context(), false, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, project := range catalog.Projects {
			if project.BundleID == bundleID {
				encoded, err := json.Marshal(project)
				if err != nil {
					t.Fatal(err)
				}
				return encoded
			}
		}
		t.Fatalf("project %q is not in the catalog", bundleID)
		return nil
	}

	// A new bundle.
	fresh := checkout("fresh")
	move = movedAway(fresh)
	id, answer := create(fresh)
	if want := shown(id); string(answer) != string(want) {
		t.Fatalf("new bundle answer =\n%s\nwant\n%s", answer, want)
	}

	// The same source again reuses the bundle.
	reused := checkout("reused")
	move = nil
	first, _ := create(reused)
	move = movedAway(reused)
	id, answer = create(reused)
	if id != first {
		t.Fatalf("reused bundle = %q, want %q", id, first)
	}
	if want := shown(id); string(answer) != string(want) {
		t.Fatalf("reused bundle answer =\n%s\nwant\n%s", answer, want)
	}

	// A saved project with the same repositories under another ID answers
	// for the new source.
	known := checkout("known")
	bundle := core.ProjectBundle{PrimaryRepo: "known", Repositories: []core.ProjectRepository{{ID: "known", Local: &known, Destination: "known"}}}
	seeded, err := mjimport.Snapshot(&bundle, core.ProcessExecutor{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreCatalogProject("seeded", &seeded, false); err != nil {
		t.Fatal(err)
	}
	move = movedAway(known)
	id, answer = create(known)
	if id != "seeded" {
		t.Fatalf("canonical bundle = %q, want seeded", id)
	}
	if want := shown(id); string(answer) != string(want) {
		t.Fatalf("canonical bundle answer =\n%s\nwant\n%s", answer, want)
	}

	// A discovered GitHub repository that a configured project already
	// holds, from a checkout that has since moved, leaves that project and
	// its catalog row as they are.
	twin := checkout("twin")
	move = movedAway(twin)
	first, _ = create(twin)
	move = nil
	created, err := state.CreateBundleFromSources(t.Context(), []string{"https://github.com/example/twin.git"}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	id = created.BundleID
	project := mjimport.ShownProject(id, created.Project)
	answer, err = json.Marshal(project)
	if err != nil {
		t.Fatal(err)
	}
	if id != first {
		t.Fatalf("discovered bundle = %q, want %q", id, first)
	}
	if want := shown(id); string(answer) != string(want) {
		t.Fatalf("discovered bundle answer =\n%s\nwant\n%s", answer, want)
	}
	if repositories := project.Project.Bundle.Repositories; len(repositories) != 1 || repositories[0].Local == nil || *repositories[0].Local != twin {
		t.Fatalf("discovered bundle answer %s does not keep %s", answer, twin)
	}
}
