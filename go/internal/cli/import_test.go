// Port of the tests of mj-cli/src/import.rs that exercise the `mj import`
// command: the import review notice, choosing where a session is read from,
// the argument parsing and a raw import's worktree choice. The tests of the
// dashboard's discovery are in import_dashboard_test.go.

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestExplicitImportReviewWithoutReviewersReportsSessionReviewOff(t *testing.T) {
	config := core.DefaultConfig()
	review, notice := importReview(&config, core.SessionReviewPush{Reviewers: nil})
	if want := (core.SessionReviewPush{Reviewers: nil}); !reflect.DeepEqual(review, want) {
		t.Fatalf("review = %#v, want %#v", review, want)
	}
	if notice == nil || *notice != core.NoReviewersReviewOff().English() {
		t.Fatalf("notice = %v, want %q", notice, core.NoReviewersReviewOff().English())
	}
	var output bytes.Buffer
	if err := writeStartNotice(&output, *notice); err != nil {
		t.Fatal(err)
	}
	if want := core.NoReviewersReviewOff().English() + "\n"; output.String() != want {
		t.Fatalf("output = %q, want %q", output.String(), want)
	}
}

func TestIndexedDshImportUsesStandaloneHomeOnTheSameMachine(t *testing.T) {
	directory := t.TempDir()
	defaultHome := filepath.Join(directory, "this-workspace/.dsh-acp")
	otherHome := filepath.Join(directory, "other-workspace/.dsh-acp")
	indexedRecord := filepath.Join(otherHome, "sessions/id.json")
	config := core.DefaultConfig()
	resolve := func(sharesMachine bool) importSourceChoice {
		return indexedImportSource(&config, core.HarnessKindDsh, indexedRecord, defaultHome, sharesMachine)
	}
	if got, want := resolve(true), (importSourceChoice{profileID: nil, home: otherHome}); !reflect.DeepEqual(got, want) {
		t.Fatalf("on the same machine: %#v, want %#v", got, want)
	}
	if got, want := resolve(false), (importSourceChoice{profileID: nil, home: defaultHome}); !reflect.DeepEqual(got, want) {
		t.Fatalf("on another machine: %#v, want %#v", got, want)
	}
}

// parseImport parses an `mj import` command line into the harness its
// subcommand names and the arguments it took.
func parseImport(t *testing.T, arguments ...string) (core.HarnessKind, nativeImportArgs) {
	t.Helper()
	parsed, err := parseCommandLine(arguments)
	if err != nil {
		t.Fatalf("import subcommand parses: %v", err)
	}
	imported, ok := parsed.command.(commandImport)
	if !ok {
		t.Fatalf("%q did not parse as an import command", arguments)
	}
	return imported.args.harness, imported.args.args
}

// All harnesses share one implementation, so each subcommand must still name
// its own harness and take the same selection arguments.
func TestAnImportUsesClientHistoryWithDaemonProfileSelection(t *testing.T) {
	profile := func(kind core.HarnessKind, home string) core.HarnessProfile {
		return core.NewHarnessProfile(kind, home)
	}
	config := core.DefaultConfig()
	config.Profiles["fake"] = profile(core.HarnessKindCodex, "/lab/profile")
	config.Profiles["claude"] = profile(core.HarnessKindClaude, "/lab/claude")

	codexHome, err := harnessConfigHome(core.HarnessKindCodex)
	if err != nil {
		t.Fatal(err)
	}
	fake := "fake"
	got, err := importSource(&config, core.HarnessKindCodex, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := (importSourceChoice{profileID: &fake, home: codexHome}); !reflect.DeepEqual(got, want) {
		t.Fatalf("one candidate: %#v, want %#v", got, want)
	}

	config.Profiles["work"] = profile(core.HarnessKindCodex, "/lab/work")
	_, err = importSource(&config, core.HarnessKindCodex, nil)
	if err == nil || !strings.Contains(err.Error(), "--profile") || !strings.Contains(err.Error(), "work") {
		t.Fatalf("two candidate homes are not guessed between: %v", err)
	}
	work := "work"
	chosen, err := importSource(&config, core.HarnessKindCodex, &work)
	if err != nil {
		t.Fatal(err)
	}
	if chosen.home != codexHome {
		t.Fatalf("home = %q, want %q", chosen.home, codexHome)
	}
	claude := "claude"
	if _, err := importSource(&config, core.HarnessKindCodex, &claude); err == nil {
		t.Fatal("a profile for another harness holds none of its sessions")
	}
}

// An imported session can choose its own review settings, with the flags
// `mj new` takes, and they build the same stored choice.
// Hard-won: 06cfc1cfe: reviewer-only flags replaced before-push review with end-of-turn.
func TestAnImportCanChooseTheSessionsReview(t *testing.T) {
	_, args := parseImport(t, "import", "codex", "--session", "native-1", "--reviewer", "gpt-6-terra:xhigh")
	inherited, err := sessionReview(args.review, args.reviewers)
	if err != nil {
		t.Fatal(err)
	}
	effort := "xhigh"
	choice := core.SubagentChoice{Model: "gpt-6-terra", Effort: &effort}
	if want := (core.SessionReviewInherit{Reviewers: &[]core.SubagentChoice{choice}}); !reflect.DeepEqual(inherited, want) {
		t.Fatalf("review = %#v, want %#v", inherited, want)
	}
	for _, globalReviewers := range [][]core.SubagentChoice{nil, {choice}} {
		global := core.ReviewConfig{Reviewers: globalReviewers}
		effective := global.ForSession(inherited)
		if effective.Trigger() != core.ReviewTriggerPush {
			t.Fatalf("trigger with global reviewers %v = %v, want push", globalReviewers, effective.Trigger())
		}
		if want := []core.SubagentChoice{choice}; !reflect.DeepEqual(effective.Reviewers, want) {
			t.Fatalf("reviewers = %v, want %v", effective.Reviewers, want)
		}
	}
	_, turn := parseImport(t, "import", "codex", "--session", "native-1", "--review", "turn")
	_, err = sessionReview(turn.review, turn.reviewers)
	if err == nil || !strings.Contains(err.Error(), "--review push") {
		t.Fatalf("the removed per-turn review was not refused with its replacement: %v", err)
	}
	if !refused("import", "codex", "--session", "native-1", "--review-count", "2") {
		t.Fatal("--review-count parsed")
	}
}

func TestInvalidReviewFlagsStopImportBeforeArchiveCreation(t *testing.T) {
	temp := t.TempDir()
	_, args := parseImport(t, "import", "codex", "--session", "native-1",
		"--reviewer", "a", "--reviewer", "b", "--reviewer", "c", "--reviewer", "d")
	source := importSourceChoice{profileID: nil, home: temp}
	config := core.DefaultConfig()
	_, err := importNative(core.HarnessKindCodex, args, &source, "workspace", &config)
	if err == nil || !strings.Contains(err.Error(), "at most three --reviewer") {
		t.Fatalf("error = %v", err)
	}
	entries, err := os.ReadDir(temp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("the import created %d files before refusing its review flags", len(entries))
	}
}

func TestRawImportsOfferWorktreeChoiceAndReportDirtySourceChanges(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_IMPORT_WORKTREE_CHOICE") {
		return
	}
	// This process runs this test alone. With the fixtures on, the store
	// closes a connection it read through instead of keeping it idle, as in
	// every package that tests against a store; Windows cannot remove a store
	// that is still open with the test's directory.
	core.EnableTestFixtures()
	directory := t.TempDir()
	root := filepath.Join(directory, "project")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		output, err := core.RunWithInput(exec.Command("git", append([]string{"-C", root}, args...)...), nil)
		if err != nil {
			t.Fatal(err)
		}
		if !output.Status.Success() {
			t.Fatalf("git %v: %s", args, output.Stderr)
		}
	}
	git("init", "-b", "main")
	git("config", "user.name", "Import Test")
	git("config", "user.email", "test@example.invalid")
	git("commit", "--allow-empty", "-m", "base")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked.txt")
	git("commit", "-m", "tracked file")
	home := filepath.Join(directory, "codex")
	nativeID := "11111111-2222-4333-8444-555555555555"
	rollout := filepath.Join(home, "sessions/2026/09/13", "rollout-"+nativeID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(rollout), 0o755); err != nil {
		t.Fatal(err)
	}
	var records []string
	for _, record := range []map[string]any{
		{"timestamp": "2026-09-13T12:00:00Z", "type": "session_meta", "payload": map[string]any{"id": nativeID, "cwd": root, "history_mode": "paginated"}},
		{"timestamp": "2026-09-13T12:00:01Z", "type": "event_msg", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "UserMessage", "content": []any{map[string]any{"type": "text", "text": "import this"}}}}},
	} {
		encoded, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, string(encoded))
	}
	if err := os.WriteFile(rollout, []byte(strings.Join(records, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	// This test runs alone in an isolated child; native history belongs to the client.
	t.Setenv("CODEX_HOME", home)
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	// A local Windows target offers and defaults to a managed clone for a
	// primary checkout like any other controller.
	offered := true
	defaultCreate := true
	choices := []bool{false}
	if offered {
		choices = append(choices, true)
	}
	pending := func() *pendingDashboardImport {
		return &pendingDashboardImport{profileID: "codex", nativeSessionID: nativeID, displayTitle: "Imported"}
	}
	// Each import has a controller of its own, as `config.clone()` and
	// `State::default()` give it.
	importWith := func(safety dashboardImportSafety) dashboardImportTaskResult {
		t.Helper()
		ctrl := controller.Controller{Config: cloneImportConfig(&config), State: core.NewStateState()}
		var cancelled atomic.Bool
		result, err := importSessionFromProfile(&ctrl, pending(), safety, false, nil, &cancelled,
			func(int, *int, string, bool) {})
		if err != nil {
			t.Fatal(err)
		}
		if imported, ok := result.(dashboardImportTaskResultImported); ok {
			t.Cleanup(func() { _ = os.RemoveAll(imported.success.archiveDirectory) })
		}
		return result
	}
	needsBundle, ok := importWith(dashboardImportSafety{projectRoot: nil, accepted: false, createManagedWorktree: nil}).(dashboardImportTaskResultNeedsBundle)
	if !ok {
		t.Fatal("clean import must offer worktree choice")
	}
	prompt := needsBundle.prompt
	if len(prompt.dirtyGitRoots) != 0 {
		t.Fatalf("dirty roots %v, want none", prompt.dirtyGitRoots)
	}
	if prompt.managedWorktree.Available != offered {
		t.Fatalf("a managed worktree is offered = %v, want %v", prompt.managedWorktree.Available, offered)
	}
	if prompt.managedWorktree.DefaultCreate != defaultCreate {
		t.Fatalf("a managed worktree is the default = %v, want %v", prompt.managedWorktree.DefaultCreate, defaultCreate)
	}
	canonicalRoot, err := core.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	for i, choice := range choices {
		choice := choice
		imported, ok := importWith(dashboardImportSafety{projectRoot: nil, accepted: true, createManagedWorktree: &choice}).(dashboardImportTaskResultImported)
		if !ok {
			t.Fatal("accepted import must complete")
		}
		record, found := imported.success.controller.State.Sessions.Get(imported.success.sessionID)
		if !found {
			t.Fatalf("session %s is not in the controller state", imported.success.sessionID)
		}
		metadata := imported.success.bundle
		if i > 0 {
			if _, configured := config.Bundles[record.BundleID]; !configured {
				t.Fatalf("expected to reuse project %q", record.BundleID)
			}
			if metadata != nil {
				t.Fatalf("configured project %q sent metadata %+v", record.BundleID, metadata)
			}
		} else {
			definition := imported.success.controller.Config.Bundles[record.BundleID]
			if metadata == nil || metadata.BundleID != record.BundleID || !reflect.DeepEqual(metadata.Bundle, definition) {
				t.Fatalf("metadata = %+v, want synthesized project %q %+v", metadata, record.BundleID, definition)
			}
			// The next import should reuse this project.
			config.ReplaceBundle(record.BundleID, definition)
		}
		if record.CreateManagedWorktree == nil || *record.CreateManagedWorktree != choice {
			t.Fatalf("create_managed_worktree = %v, want %v", record.CreateManagedWorktree, choice)
		}
		if record.ProjectDirectory == nil || *record.ProjectDirectory != canonicalRoot {
			t.Fatalf("project_directory = %v, want %q", record.ProjectDirectory, canonicalRoot)
		}
		if record.ManagedWorktree != nil {
			t.Fatalf("managed_worktree = %v, want none", record.ManagedWorktree)
		}
		database := filepath.Join(directory, "import-"+map[bool]string{false: "false", true: "true"}[choice]+".sqlite3")
		if err := store.SaveStateTo(database, &imported.success.controller.State); err != nil {
			t.Fatal(err)
		}
		loaded, err := store.LoadStateFrom(database)
		if err != nil {
			t.Fatal(err)
		}
		saved, found := loaded.Sessions.Get(record.ID)
		if !found {
			t.Fatalf("session %s was not saved", record.ID)
		}
		if saved.CreateManagedWorktree == nil || *saved.CreateManagedWorktree != choice {
			t.Fatalf("saved create_managed_worktree = %v, want %v", saved.CreateManagedWorktree, choice)
		}
	}

	destination := filepath.Join(directory, "relocated")
	relocated, ok := importWith(dashboardImportSafety{projectRoot: &destination, accepted: true}).(dashboardImportTaskResultImported)
	if !ok {
		t.Fatal("relocated import must complete")
	}
	success := relocated.success
	record, found := success.controller.State.Sessions.Get(success.sessionID)
	if !found || record.Project == nil || success.bundle == nil || success.bundle.BundleID != record.BundleID || !reflect.DeepEqual(success.bundle.Bundle, record.Project.Bundle) {
		t.Fatalf("expected metadata for relocated session %s, got %+v", success.sessionID, success.bundle)
	}

	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "untracked.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirty, ok := importWith(dashboardImportSafety{projectRoot: nil, accepted: false, createManagedWorktree: nil}).(dashboardImportTaskResultNeedsBundle)
	if !ok {
		t.Fatal("dirty import must report changes and offer worktree choice")
	}
	if len(dirty.prompt.dirtyGitRoots) != 1 {
		t.Fatalf("dirty roots %v, want one", dirty.prompt.dirtyGitRoots)
	}
	if !strings.Contains(dirty.prompt.dirtyGitRoots[0], "1 tracked change") {
		t.Fatalf("dirty root %q does not count the tracked change", dirty.prompt.dirtyGitRoots[0])
	}
	if !strings.Contains(dirty.prompt.dirtyGitRoots[0], "1 untracked path") {
		t.Fatalf("dirty root %q does not count the untracked path", dirty.prompt.dirtyGitRoots[0])
	}

	acceptedDirty := false
	if _, ok := importWith(dashboardImportSafety{projectRoot: nil, accepted: true, createManagedWorktree: &acceptedDirty}).(dashboardImportTaskResultImported); !ok {
		t.Fatal("an accepted dirty import must complete")
	}
	for name, want := range map[string]string{"tracked.txt": "modified\n", "untracked.txt": "untracked\n"} {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
}
