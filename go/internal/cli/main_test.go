// Tests of main.go, ported from the tests module of mj-cli/src/main.rs.

package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// rootHelp is `mj --help` as the command tree renders it.
func rootHelp(t *testing.T) string {
	t.Helper()
	unsetHelpEnvironment(t)
	var stdout, stderr bytes.Buffer
	if code := Main([]string{"--help"}, &stdout, &stderr, DaemonHooks{}); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	return stdout.String()
}

// Hard-won: #1659: Move dry-run discarded the inventory's outside-worktree blocker.
func TestGoldenMoveDryRunReportsSnapshotBlockers(t *testing.T) {
	preflight := core.SuspendPreflight{
		Blockers: []core.SuspendBlocker{{
			Kind:   "unrepresented_git_state",
			Paths:  []string{"/workspace/outside"},
			Remedy: "unrepresented worktree /workspace/outside; push or copy out anything wanted, then run `git -C /workspace/clone worktree remove --force /workspace/outside` or move it inside the clone before suspending",
		}},
		KeepDirs: []core.KeepDir{{
			Checkout: core.DefaultCheckoutKey(),
			Title:    "This session", Path: "/workspace/.mj/keep/session-1",
		}},
	}
	preflight.DryRun = &core.DryRunEstimate{KeepDirBytes: 8}
	route := core.RoutePreviewDirectOrDaemonStream
	dryRun := func(skipKeepSizes []core.SkipKeepSize, preflight *core.SuspendPreflight) string {
		return formatMoveDryRun(&core.MovePreparation{RoutePreview: &route, SkipKeepSizes: skipKeepSizes, SuspendPreflight: preflight}, workingSubagents{})
	}
	output := dryRun(nil, &preflight)
	preflight.Blockers = nil
	preflight.DryRun.KeepDirBytes = 12_099_999
	preflight.KeepSizeGaps = core.KeepSizeGaps{KeepDirBytesIncomplete: true, IncompleteSkipKeepPaths: []string{"build", "cache", "logs", "models", "sealed"}}
	output += "\n=== part of the keep directory unreadable ===\n" + dryRun([]core.SkipKeepSize{
		{Path: "build", Bytes: 1_999}, {Path: "cache", Bytes: 1_100}, {Path: "logs", Bytes: 1_000},
		{Path: "models", Bytes: 1_999_999_999}, {Path: "open", Bytes: 1_999}, {Path: "sealed"},
	}, &preflight)
	output += "\n=== the Move cannot copy a keep file ===\n" + dryRun(nil, &core.SuspendPreflight{
		Blockers: []core.SuspendBlocker{{
			Kind:   core.SuspendBlockerUncopyableKeepFiles,
			Paths:  []string{"/workspace/.mj/keep/session-1/sealed"},
			Remedy: "let the session's user read each file, and list and search each directory, or leave it out of the Move with `mj move --skip <path>` (Skip path on the web Move page), where <path> is relative to /workspace/.mj/keep/session-1",
		}},
	})
	rebase := core.SuspendPreflight{Operations: []core.GitOperation{
		{Checkout: core.DefaultCheckoutKey(), Kind: core.GitOperationKindRebase},
		{Checkout: core.CheckoutKey{RepositoryID: core.DefaultCheckoutKey().RepositoryID, CheckoutPath: "linked"}, Kind: core.GitOperationKindMerge},
	}}
	output += "\n=== Git operations in progress ===\n" + dryRun(nil, &rebase)
	rebase.Raw = true
	output += "\n=== Git operations in progress in a raw checkout ===\n" + dryRun(nil, &rebase)
	path := func(name string) core.UntrackedPath {
		return core.UntrackedPath{Checkout: core.DefaultCheckoutKey(), Path: name}
	}
	untracked := core.SuspendPreflight{
		Untracked:          []core.UntrackedPath{path("scratch.txt"), path("evil\x1b[2K\rname.txt")},
		NestedRepositories: []core.UntrackedPath{path("vendor/tool")},
		UntrackedStashes:   []core.SuspendUntrackedStash{{Checkout: core.DefaultCheckoutKey(), Commit: "0123456789abcdef", Message: "WIP"}},
	}
	stopping := core.MovePreparation{RoutePreview: &route, SuspendPreflight: &untracked, StopsSubagents: true}
	output += "\n=== untracked items, and two working sub-agents ===\n" + formatMoveDryRun(&stopping, workingSubagents{count: 2})
	output += "\n=== the count of working sub-agents cannot be read ===\n" + formatMoveDryRun(&core.MovePreparation{RoutePreview: &route, StopsSubagents: true},
		workingSubagents{unreadable: errors.New("HTTP 500 Internal Server Error: capture runtime:\n\x1b[2Jnotices unavailable")})
	untracked.Raw = true
	output += "\n=== untracked items in a raw checkout ===\n" + dryRun(nil, &untracked)
	core.AssertGolden(t, "testdata", "move-dry-run", output)
}

// Hard-won: 0475c51230: Launch finding C-7 found the refusal say “1 queued command require”; this checks singular and plural counts agree.
func TestQueuedCommandRefusalAgreesInNumber(t *testing.T) {
	if got, want := queuedCommandsNeedChoice(1), "1 queued command requires an explicit --queue discard|start with --yes"; got != want {
		t.Errorf("queuedCommandsNeedChoice(1) = %q, want %q", got, want)
	}
	if got, want := queuedCommandsNeedChoice(2), "2 queued commands require an explicit --queue discard|start with --yes"; got != want {
		t.Errorf("queuedCommandsNeedChoice(2) = %q, want %q", got, want)
	}
}

// F-16: `--session`, `--json`, and other flags had no description in
// `--help`. Every visible argument of every command now says what it is.
// Hard-won: 820ba5c7eb: Finding F-16 found dozens of visible flags without help text; the recursive command-tree check rejects every undescribed argument.
func TestEveryVisibleArgumentIsDescribedInHelp(t *testing.T) {
	var undescribed func(command *cobra.Command, path string, missing *[]string)
	undescribed = func(command *cobra.Command, path string, missing *[]string) {
		for _, arg := range clapOf(command).args {
			if arg.hidden {
				continue
			}
			if arg.help == "" {
				*missing = append(*missing, path+" --"+arg.id)
			}
		}
		for _, sub := range command.Commands() {
			if sub.Hidden {
				continue
			}
			undescribed(sub, path+" "+sub.Name(), missing)
		}
	}
	var missing []string
	undescribed(newCommandTree(func(cli) error { return nil }), "mj", &missing)
	if len(missing) != 0 {
		t.Errorf("undescribed arguments: %q", missing)
	}
}

// R2-5: `mj new --workspace nosuch` said only `unknown workspace
// "nosuch"`. It now lists what exists and how to make one, in the shape the
// missing-flag refusal uses.
// Hard-won: f0e899a4bf: Launch finding R2-5 found unknown workspace errors omitted available workspaces and creation guidance; the test checks the repaired refusal text.
func TestAnUnknownWorkspaceIsRefusedWithTheWorkspacesAndHowToMakeOne(t *testing.T) {
	listed := []workspaceSessions{{name: "beta", sessions: 0}, {name: "alpha", sessions: 1}}
	message := unknownWorkspaceMessage("nosuch", &listed)
	if want := "unknown workspace \"nosuch\". Workspaces:\n  beta  (0 sessions)\n  alpha  (1 session)\nCreate one with `mj workspaces create NAME`."; message != want {
		t.Errorf("message = %q, want %q", message, want)
	}

	none := []workspaceSessions{}
	message = unknownWorkspaceMessage("nosuch", &none)
	if want := "unknown workspace \"nosuch\"; this instance has none yet\nCreate one with `mj workspaces create NAME`."; message != want {
		t.Errorf("message = %q, want %q", message, want)
	}
}

// F-16: `--workspace` was global, so every command's help offered it.
// Hard-won: 820ba5c7eb: Finding F-16 found `--workspace` exposed globally on commands that ignore it; this checks acceptance only on commands that use it.
func TestWorkspaceIsOfferedOnlyWhereItSelectsSomething(t *testing.T) {
	for _, argv := range [][]string{
		{"new", "--workspace", "w", "--project-directory", "/p"},
		{"sessions", "--workspace", "w"},
		{"events", "--workspace", "w"},
		{"resume", "--history", "x", "--workspace", "w"},
		{"import", "codex", "--latest", "--workspace", "w"},
		{"acp", "--workspace", "w"},
		{"--workspace", "w", "new", "--project-directory", "/p"},
		{"--workspace", "w"},
	} {
		if _, err := parseCommandLine(argv); err != nil {
			t.Errorf("%q: %v", argv, err)
		}
	}
	for _, argv := range [][]string{
		{"prompt", "--session", "s", "hi", "--workspace", "w"},
		{"wait", "--session", "s", "--workspace", "w"},
		{"doctor", "--workspace", "w"},
	} {
		if _, err := parseCommandLine(argv); err == nil {
			t.Errorf("%q parsed", argv)
		}
	}
	parsed, err := parseCommandLine([]string{"sessions", "--workspace", "w"})
	if err != nil {
		t.Fatal(err)
	}
	sessions, ok := parsed.command.(commandSessions)
	if !ok {
		t.Fatalf("expected the sessions command, got %T", parsed.command)
	}
	if name := sessions.args.workspace.or(nil); name == nil || *name != "w" {
		t.Errorf("workspace = %v, want w", name)
	}
}

// R2-10: the help said commands other than `mj new` and `mj acp` "need it
// when the instance has more than one", but with two workspaces
// `mj sessions` without it lists every session.
// Hard-won: 12dc56b2e8: Launch finding R2-10 found help falsely saying `mj sessions` needs a workspace; the test checks required-command and filter descriptions.
func TestWorkspaceHelpSaysWhichCommandsRequireItAndWhichFilter(t *testing.T) {
	root := newCommandTree(func(cli) error { return nil })
	sessions, _, err := root.Find([]string{"sessions"})
	if err != nil || sessions == root {
		t.Fatalf("the sessions command: %v", err)
	}
	argument := clapOf(sessions).find("workspace_name")
	if argument == nil {
		t.Fatal("the --workspace option")
	}
	help := string(argument.help)
	if help == "" {
		t.Fatal("the --workspace help")
	}
	if strings.Contains(help, "other commands need it") {
		t.Errorf("%s", help)
	}
	if !strings.Contains(help, "`mj new` and `mj acp` require it") {
		t.Errorf("%s", help)
	}
	if !strings.Contains(help, "`mj sessions` and `mj events` show only that workspace") {
		t.Errorf("%s", help)
	}
}

// F-16: `mj acp` is documented, so `mj --help` lists it.
// Hard-won: 820ba5c7eb: Finding F-16 found `mj acp` hidden from `mj --help`; this checks the public command list includes it.
func TestAcpIsListedInHelp(t *testing.T) {
	help := rootHelp(t)
	if !strings.Contains(help, "acp") {
		t.Errorf("%s", help)
	}
}

// F-10: the removed names got clap's generic "unrecognized subcommand".
// Hard-won: e5db6edb36: Finding F-10 found removed `close` and `cancel-turn` names yielded generic clap errors; the test checks replacement guidance for both spellings and keeps them hidden from help.
func TestARemovedCommandNamesItsReplacementWhateverItWasGiven(t *testing.T) {
	for _, entry := range []struct {
		argv        []string
		replacement string
	}{
		{[]string{"checkpoint", "--session", "s1"}, "`mj suspend` saves the session"},
		{[]string{"close", "--session", "s1"}, "`mj suspend` and `mj destroy`"},
		{[]string{"close"}, "`mj suspend` and `mj destroy`"},
		{[]string{"cancel-turn", "--session", "s1"}, "`mj interrupt-turn`"},
	} {
		parsed, err := parseCommandLine(entry.argv)
		if err != nil {
			t.Fatalf("%q: the old name still parses: %v", entry.argv, err)
		}
		notice, ok := replacementNotice(parsed.command)
		if !ok {
			t.Fatalf("%q: a notice", entry.argv)
		}
		if !strings.Contains(notice, entry.replacement) {
			t.Errorf("%q: %s", entry.argv, notice)
		}
	}
	help := rootHelp(t)
	startsWithCheckpoint := false
	for _, line := range strings.Split(help, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "checkpoint ") {
			startsWithCheckpoint = true
		}
	}
	if strings.Contains(help, "cancel-turn") || startsWithCheckpoint {
		t.Errorf("the old names stay out of --help:\n%s", help)
	}
}

// The human report already prints every fix, so its closing line must point
// at them rather than send the user to `--json` for the same text.
// Hard-won: 36382afd92: Launch finding J-5 found human doctor output printed fixes then pointed users to JSON; the test checks the closing guidance refers to the printed remediations.
func TestHumanDoctorFailurePointsAtThePrintedFixes(t *testing.T) {
	human := doctorFailure(false).Error()
	if strings.Contains(human, "--json") {
		t.Errorf("%s", human)
	}
	if !strings.Contains(human, "remediation") {
		t.Errorf("%s", human)
	}
	if !strings.Contains(doctorFailure(true).Error(), "remediation") {
		t.Errorf("%s", doctorFailure(true))
	}
}

func TestFailedArchiveRemovalRetainsSessionMetadataForRetry(t *testing.T) {
	// Rust runs this against whatever default data directory its test binary
	// resolves; the Go test keeps the store and configuration in its own.
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	archivePath := filepath.Join(t.TempDir(), "checkpoint.hel.zip")
	if err := os.Mkdir(archivePath, 0o777); err != nil {
		t.Fatal(err)
	}
	const sessionID = "1123456789abcdef0123456789abcdef"
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, core.SessionRecord{

		WorkspaceID:      core.DefaultWorkspaceID,
		ID:               sessionID,
		Title:            "stopped",
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex",
		BundleID:         "project",
		TargetTemplateID: "podman",
		AdditionalMounts: []core.AdditionalMount{},
		State:            core.SessionStateStopped,
		NativeSessionID:  stringPointer("native-session"),
		CreatedAt:        "2026-08-12T00:00:00Z",
		UpdatedAt:        "2026-08-12T00:00:00Z",
		Checkpoint: &core.CheckpointMetadata{
			ArchivePath:   archivePath,
			Sha256:        strings.Repeat("a", 64),
			CreatedAt:     "2026-08-12T00:00:00Z",
			EventFrontier: 7,
		},
	})
	ctl := controller.Controller{Config: core.DefaultConfig(), State: state}

	if err := ctl.DestroySessionControlled(context.Background(), sessionID, core.ProcessExecutor{}); err == nil {
		t.Fatal("destroying a session whose archive cannot be removed succeeded")
	}
	if !ctl.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the failed destroy dropped the session record")
	}
}

func TestSuspendFixBlockersConflictsWithDryRun(t *testing.T) {
	_, err := parseCommandLine([]string{"suspend", "--fix-blockers", "--dry-run"})
	var usage *UsageError
	if !errors.As(err, &usage) {
		t.Fatalf("expected a usage error, got %v", err)
	}
	if usage.Kind != ErrorKindArgumentConflict {
		t.Fatalf("%s, want %s: %s", usage.Kind, ErrorKindArgumentConflict, usage.Message)
	}
}

// A launch can outlast the daemon it started under. The replacement numbers
// its notices from one, and its notices about the launched session are still
// printed, each once.
func TestLaunchWarningsReportNoticesFromAReplacementDaemon(t *testing.T) {
	snapshot := func(incarnation string, notices ...wiretypes.RuntimeNotice) wiretypes.RuntimeFrame {
		return wiretypes.RuntimeFrame{
			Kind:       wiretypes.RuntimeFrameSnapshot,
			Cursor:     wiretypes.RuntimeCursor{Incarnation: incarnation, Sequence: 1},
			Projection: &wiretypes.RuntimeProjection{Metadata: wiretypes.RuntimeMetadata{Notices: notices}},
		}
	}
	delta := func(incarnation string, notices ...wiretypes.RuntimeNotice) wiretypes.RuntimeFrame {
		return wiretypes.RuntimeFrame{
			Kind:    wiretypes.RuntimeFrameDelta,
			Cursor:  wiretypes.RuntimeCursor{Incarnation: incarnation, Sequence: 2},
			Changes: &wiretypes.RuntimeDelta{Metadata: &wiretypes.RuntimeMetadata{Notices: notices}},
		}
	}
	texts := func(notices []wiretypes.RuntimeNotice) []string {
		var texts []string
		for _, notice := range notices {
			texts = append(texts, notice.Text)
		}
		return texts
	}
	old := []wiretypes.RuntimeNotice{
		{ID: 1, SessionID: "launched", Text: "first 1"},
		{ID: 2, SessionID: "launched", Text: "first 2"},
		{ID: 3, SessionID: "other", Text: "first 3"},
	}
	w := &launchWarnings{notices: wiretypes.RuntimeNoticeCursorAfter("first", old)}
	if got := w.take(delta("first", old...), "launched"); len(got) != 0 {
		t.Fatalf("notices present at connect were printed: %q", texts(got))
	}
	second := []wiretypes.RuntimeNotice{
		{ID: 1, SessionID: "launched", Text: "second 1"},
		{ID: 2, SessionID: "other", Text: "second 2"},
	}
	if got := texts(w.take(snapshot("second", second...), "launched")); !slices.Equal(got, []string{"second 1"}) {
		t.Fatalf("after the replacement printed %q, want [second 1]", got)
	}
	if w.cursor == nil || w.cursor.Incarnation != "second" {
		t.Fatalf("runtime cursor %+v, want the replacement's", w.cursor)
	}
	second = append(second, wiretypes.RuntimeNotice{ID: 3, SessionID: "launched", Text: "second 3"})
	if got := texts(w.take(delta("second", second...), "launched")); !slices.Equal(got, []string{"second 3"}) {
		t.Fatalf("the replacement's next delta printed %q, want [second 3]", got)
	}
}

func TestRecoveryDestroyReport(t *testing.T) {
	for _, tc := range []struct {
		retained *core.RetainedRecoveryEnvironment
		want     string
	}{
		{nil, "destroyed orphan worker resource abc"},
		{&core.RetainedRecoveryEnvironment{InstanceID: "i-123"}, "Stopped the worker for session abc but kept EC2 instance i-123 on target local, because this Mjolnir instance cannot confirm that the session alone uses it. Terminate the instance yourself after checking that no other session uses it."},
		{&core.RetainedRecoveryEnvironment{ContainerID: "mj-abc"}, "Stopped the worker for session abc but kept container mj-abc on target local, because this Mjolnir instance cannot confirm that the session alone uses it. Remove the container yourself after checking that no other session uses it."},
		{&core.RetainedRecoveryEnvironment{WorkerRoot: "/worker root", Workspace: "/old/abc"}, "Stopped the worker for session abc but kept its worker directory /worker root and its workspace /old/abc on target local, because this Mjolnir instance cannot confirm that the session alone uses them. Remove them yourself after checking that no other session uses them."},
		{&core.RetainedRecoveryEnvironment{WorkerRoot: "/worker root", Workspace: "/srv/abc", WorkspaceGuessed: true}, "Stopped the worker for session abc but kept its worker directory /worker root on target local because this Mjolnir instance cannot confirm that only this session uses it. The workspace was also kept, but its location is unconfirmed. Before removing the directory, look for the workspace path in it and check that no other session uses the directory."},
		{&core.RetainedRecoveryEnvironment{WorkerRoot: "/worker root"}, "Stopped the worker for session abc but kept its worker directory /worker root on target local because this Mjolnir instance cannot confirm that only this session uses it. The workspace was also kept, but its location is unconfirmed. Before removing the directory, look for the workspace path in it and check that no other session uses the directory."},
	} {
		if got := recoveryDestroyReport("abc", "local", core.RecoveryDestroyOutcome{Retained: tc.retained}); got != tc.want {
			t.Errorf("retained %+v: got %q, want %q", tc.retained, got, tc.want)
		}
	}
}
