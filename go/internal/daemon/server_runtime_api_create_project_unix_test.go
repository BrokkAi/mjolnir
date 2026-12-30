//go:build unix

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// failingSaveExports has a daemon publication and fails every project save
// with err.
type failingSaveExports struct {
	ExportRuntime
	err error
}

func (failingSaveExports) RuntimeProjection() (wiretypes.RuntimeProjection, bool, error) {
	return wiretypes.RuntimeProjection{}, true, nil
}

func (e failingSaveExports) CreateBundleFromSources(context.Context, []string, bool, *core.UpgradeWork) (controller.QuickBundleCreation, error) {
	return controller.QuickBundleCreation{}, e.err
}

// installProjectCreationGH installs a gh that answers `repo <verb>` by
// echoing output, which may name the repository argument as $3.
func installProjectCreationGH(t *testing.T, verb, output string) {
	t.Helper()
	programs := t.TempDir()
	gh := "#!/bin/sh\n[ \"$1 $2\" = \"repo " + verb + "\" ] || exit 2\necho \"" + output + "\"\n"
	if err := os.WriteFile(filepath.Join(programs, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
}

type drainBeforeProjectSaveExports struct {
	delegationExports
	t *testing.T
}

func (e drainBeforeProjectSaveExports) CreateBundleFromSources(ctx context.Context, sources []string, discovered bool, creation *core.UpgradeWork) (controller.QuickBundleCreation, error) {
	// gh has returned the repository URL, but the catalog hasn't inspected it yet.
	core.UpgradeGate().BeginDraining()
	saved, err := e.delegationExports.CreateBundleFromSources(ctx, sources, discovered, creation)
	if labels := core.UpgradeActiveLabels(); !slices.Contains(labels, "project creation") {
		e.t.Errorf("project creation released before publication finished: %v", labels)
	}
	return saved, err
}

func TestCreatedRepositoryIsSavedWhenUpgradeDrainsAfterCreation(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	installProjectCreationGH(t, "create", "https://github.com/me/$3")
	state := testRuntimeStateLoadingTheStore(t)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, drainBeforeProjectSaveExports{delegationExports{state}, t})
	defer core.UpgradeGate().ExpireDrainForTest()
	admission, err := core.UpgradeActivity("project creation")
	if err != nil {
		t.Fatal(err)
	}
	result, err := backend.CreateProject(t.Context(), core.CreateProjectRequest{Repository: "fresh"}, admission)
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed {
		t.Fatal(result.Err.Message())
	}
	if !core.UpgradeIsDraining() || result.Value.Repository != "me/fresh" || result.Value.Project == nil {
		t.Fatalf("draining = %v, created = %#v", core.UpgradeIsDraining(), result.Value)
	}
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	id := result.Value.Project.BundleID
	repos := config.Bundles[id].Repositories
	if len(repos) != 1 || repos[0].Github == nil || *repos[0].Github != "https://github.com/me/fresh" {
		t.Fatalf("saved project %q = %#v", id, repos)
	}
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("admission leaked after project creation: %v", labels)
	}
	canonical, snapshot, hidden, found, err := store.CatalogProject(id)
	if err != nil || !found || hidden || canonical != id {
		t.Fatalf("catalog entry for %q = %q, hidden=%v, found=%v, err=%v", id, canonical, hidden, found, err)
	}
	if _, err := store.StoreCatalogProject(id, &snapshot, true); !isUpgradeHandoffRefusal(err) {
		t.Fatalf("background catalog save during drain = %v, want handoff refusal", err)
	}
}

// Looking up an existing repository leaves the import safe to retry
// when handoff interrupts it before the save.
func TestExistingRepositoryIsRefusedWhenUpgradeDrainsBeforeSave(t *testing.T) {
	if !resumeInIsolatedLiveParentTest(t) {
		return
	}
	installIsolatedWriter(t)
	installProjectCreationGH(t, "view", "me/fresh")
	state := testRuntimeStateLoadingTheStore(t)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, drainBeforeProjectSaveExports{delegationExports{state}, t})
	defer core.UpgradeGate().ExpireDrainForTest()
	beforeConfig, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	beforeCatalog, err := store.ReadProjectCatalog()
	if err != nil {
		t.Fatal(err)
	}
	admission, err := core.UpgradeActivity("project creation")
	if err != nil {
		t.Fatal(err)
	}
	result, err := backend.CreateProject(t.Context(), core.CreateProjectRequest{Repository: "fresh", UseExisting: true}, admission)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Failed {
		t.Fatalf("existing repository was saved while draining: %#v", result.Value)
	}
	if !isUpgradeHandoffRefusal(result.Err) {
		t.Fatalf("result refusal = %v, want typed handoff refusal", result.Err)
	}
	if !core.UpgradeIsDraining() {
		t.Fatal("upgrade is not draining after the refused save")
	}
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("admission leaked after the refused save: %v", labels)
	}
	afterConfig, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeConfig.Bundles, afterConfig.Bundles) {
		t.Fatalf("refused save changed the config bundles: before %#v, after %#v", beforeConfig.Bundles, afterConfig.Bundles)
	}
	afterCatalog, err := store.ReadProjectCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeCatalog.Projects, afterCatalog.Projects) {
		t.Fatalf("refused save changed the catalog: before %#v, after %#v", beforeCatalog.Projects, afterCatalog.Projects)
	}
}

func TestExistingRepositoryImportDisconnectStopsConfiguredCheckoutRead(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installProjectCreationGH(t, "view", "me/fresh")
	checkout, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, _, state := restoreFixture(t, func(config *core.Config, _ string) {
		config.ReplaceBundle("saved", store.LocalBundle(checkout))
	})
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	before := restoreConfigContents(t)
	admission, err := core.UpgradeActivity("project creation")
	if err != nil {
		t.Fatal(err)
	}
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	err = interruptBlockedGit(t, checkout, func() error {
		result, err := backend.CreateProject(ctx, core.CreateProjectRequest{Repository: "fresh", UseExisting: true}, admission)
		if err == nil && result.Failed {
			return result.Err
		}
		return err
	}, disconnect)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the import ended with %v, want the caller's cancellation", err)
	}
	if labels := core.UpgradeActiveLabels(); len(labels) != 0 {
		t.Fatalf("the disconnected import still holds upgrade admission: %v", labels)
	}
	assertNoRestoreRegistration(t, before)
}

// When the repository is on GitHub but the project save fails, the refusal
// the viewer shows names the repository and offers to use it, and keeps the
// save's own error, which can name host paths, in the daemon log only: one
// WARN line. A save the daemon refused keeps that refusal's text, in the
// reader's language when it has one, and logs no WARN.
func TestCreatedRepositoryWhoseSaveFailsIsRefusedWithoutTheSaveError(t *testing.T) {
	installProjectCreationGH(t, "create", "https://github.com/me/$3")
	secret := "/secret/host/path/config.toml"
	cases := []struct {
		name      string
		err       error
		want      string
		french    string
		wantError bool
	}{
		{
			name:      "save error",
			err:       &fs.PathError{Op: "open", Path: secret, Err: syscall.EACCES},
			want:      "me/fresh is on GitHub, but it could not be saved as a project. Check the daemon log, then use the existing repository.",
			french:    "me/fresh est sur GitHub, mais n'a pas pu être enregistré comme projet. Consultez le journal du démon, puis utilisez le dépôt existant.",
			wantError: true,
		},
		{
			name:   "refusal",
			err:    core.RefusalPreconditionf("GitHub's API rate limit was reached. Wait a few minutes and retry."),
			want:   "me/fresh is on GitHub, but it could not be saved as a project: GitHub's API rate limit was reached. Wait a few minutes and retry.",
			french: "me/fresh est sur GitHub, mais n'a pas pu être enregistré comme projet : La limite de requêtes de l'API GitHub est atteinte. Attendez quelques minutes et réessayez.",
		},
		{
			name:   "handoff after creation",
			err:    core.UpgradeHandoffWaitingRefusal(),
			want:   "me/fresh is on GitHub, but it could not be saved as a project: a daemon upgrade handoff is waiting",
			french: "me/fresh est sur GitHub, mais n'a pas pu être enregistré comme projet : un transfert de mise à niveau du démon est en attente",
		},
		{
			name:   "refusal without words",
			err:    core.RefusalPrecondition("The saved projects changed meanwhile."),
			want:   "me/fresh is on GitHub, but it could not be saved as a project: The saved projects changed meanwhile.",
			french: "me/fresh est sur GitHub, mais n'a pas pu être enregistré comme projet : The saved projects changed meanwhile.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLifecycleLogs(t)
			backend := NewApiBackend(client.SessionControl{}, noSessionStates, failingSaveExports{err: tc.err})
			result, err := backend.CreateProject(t.Context(), core.CreateProjectRequest{Repository: "fresh"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !result.Failed {
				t.Fatalf("creation succeeded: %#v", result.Value)
			}
			if got := result.Err.Message(); got != tc.want {
				t.Errorf("refusal = %q, want %q", got, tc.want)
			}
			if got := result.Err.Words().In(l10n.For("fr")); got != tc.french {
				t.Errorf("French refusal = %q, want %q", got, tc.french)
			}
			if code, ok := result.Err.Code(); !ok || code != core.GithubRepositoryExistsCode {
				t.Errorf("refusal code = %q, %v; want %q", code, ok, core.GithubRepositoryExistsCode)
			}
			var failures []string
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") {
					failures = append(failures, line)
				}
			}
			switch {
			case !tc.wantError && len(failures) != 0:
				t.Errorf("a refused save logged\n%s", strings.Join(failures, "\n"))
			case tc.wantError && (len(failures) != 1 || !strings.Contains(failures[0], "level=ERROR") || !strings.Contains(failures[0], secret)):
				t.Errorf("daemon log does not keep the save error in one line:\n%s", logs.String())
			}
		})
	}
}

func withBlockedProjectGH(t *testing.T, verb string, run func() error, blocked func(<-chan error)) {
	t.Helper()
	programs := t.TempDir()
	gate := filepath.Join(programs, "release")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := os.OpenFile(gate, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The release waits in the FIFO only while the FIFO is open, and gh may
	// open it later than the release is written.
	t.Cleanup(func() { release.Close() }) //nolint:errcheck // the FIFO holds nothing by then
	const gh = `#!/bin/sh
set -eu
if [ "$1 $2" = "repo $BLOCK_VERB" ]; then
	touch "$GH_CONTROL/started"
	read -r _ < "$GH_CONTROL/release"
fi
case "$1 $2" in
"repo view") echo me/fresh ;;
"repo clone")
	[ "$3" = me/fresh ]
	mkdir -p "$4/.git"
	echo fresh > "$4/README" ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(programs, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BLOCK_VERB", verb)
	t.Setenv("GH_CONTROL", programs)
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))

	defer func() {
		if _, err := release.WriteString("finish\n"); err != nil {
			t.Fatal(err)
		}
	}()
	done := make(chan error, 1)
	go func() { done <- run() }()
	eventually(t, "gh starts repo "+verb, func() bool {
		select {
		case err := <-done:
			t.Fatalf("project creation returned before repo %s: %v", verb, err)
		default:
		}
		_, err := os.Stat(filepath.Join(programs, "started"))
		return err == nil
	})
	blocked(done)
}

func TestExistingRepositoryLookupStopsWhenUpgradeDrains(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	_, _, state := restoreFixture(t, func(*core.Config, string) {})
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	before := restoreConfigContents(t)
	gate := core.UpgradeGate()
	defer gate.ExpireDrainForTest()
	admission, err := core.UpgradeActivity("project creation")
	if err != nil {
		t.Fatal(err)
	}
	withBlockedProjectGH(t, "view", func() error {
		result, err := backend.CreateProject(t.Context(), core.CreateProjectRequest{Repository: "fresh", UseExisting: true}, admission)
		if err != nil {
			return fmt.Errorf("connected request failed: %w", err)
		}
		if !result.Failed || !isUpgradeHandoffRefusal(result.Err) {
			return fmt.Errorf("want typed handoff refusal, got %#v", result)
		}
		return nil
	}, func(done <-chan error) {
		if gate.TryClose() || !gate.IsDraining() {
			t.Fatal("upgrade did not enter drain during repository lookup")
		}
		if err := waitForResult(t, done, "draining repository lookup"); err != nil {
			t.Fatal(err)
		}
		if labels := core.UpgradeActiveLabels(); slices.Contains(labels, "project creation") {
			t.Fatalf("admission leaked after refused lookup: %v", labels)
		}
		assertNoRestoreRegistration(t, before)
	})
}

func TestExistingRepositoryCloneKeepsAdmissionAfterDisconnect(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	_, _, state := restoreFixture(t, func(config *core.Config, _ string) {
		config.Targets["here"] = core.TargetTemplateLocalBare{}
	})
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	admission, err := core.UpgradeActivity("project creation")
	if err != nil {
		t.Fatal(err)
	}
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	dir := filepath.Join(t.TempDir(), "fresh")
	withBlockedProjectGH(t, "clone", func() error {
		result, err := backend.CreateProject(ctx, core.CreateProjectRequest{
			Repository: "fresh", UseExisting: true, TargetID: "here", Directory: dir,
		}, admission)
		if err == nil && result.Failed {
			err = result.Err
		}
		return err
	}, func(done <-chan error) {
		disconnect()
		if err := waitForResult(t, done, "disconnected project creation"); err == nil {
			t.Error("disconnected request succeeded while clone was blocked")
		}
		if labels := core.UpgradeActiveLabels(); !slices.Contains(labels, "project creation") {
			t.Errorf("admission released during clone: %v", labels)
		}
	})
	eventually(t, "project creation releases admission", func() bool {
		return !slices.Contains(core.UpgradeActiveLabels(), "project creation")
	})
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 || entries[0].Name() != ".git" || !entries[0].IsDir() || entries[1].Name() != "README" {
		t.Fatalf("published checkout = %v, err = %v", entries, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "README")); err != nil || string(data) != "fresh\n" {
		t.Fatalf("published README = %q, err = %v", data, err)
	}
}
