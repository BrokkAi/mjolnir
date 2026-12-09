// Port of mj-cli/tests/import_e2e.rs: host-only tests for importing and
// natively resuming a vanilla harness session.
//
// Rust ignores all of them: each needs a signed-in harness, a container
// runtime, and a session image. MJ_TEST_INCLUDE_IGNORED=1 is Rust's
// `--ignored`. Run one from go/ on the host, after go/scripts/build.sh built
// bin/mj-worker from this same commit (the test's own `mj` is stamped with
// this checkout's worker inputs, so a worker of another commit is refused):
//
//	MJ_TEST_INCLUDE_IGNORED=1 MJ_WORKER_BINARY=$PWD/bin/mj-worker \
//	  MJ_IMPORT_E2E_IMAGE=ghcr.io/brokkai/mjolnir/session-base:latest \
//	  MJ_IMPORT_E2E_REPOSITORY=BrokkAi/mjolnir CLAUDE_CONFIG_DIR=$HOME/.claude \
//	  go test -count=1 -v -run '^TestImportedClaudeSessionResumesNatively$' ./cmd/mj/
//
// The Kimi, Grok and Codex tests take KIMI_CODE_HOME, GROK_HOME or
// CODEX_HOME, MJ_IMPORT_E2E_<HARNESS>_SESSION (the native session to import)
// and MJ_IMPORT_E2E_<HARNESS>_REPOSITORY instead of the Claude variables.
//
// Rust drives the controller inside the test binary, which carries the
// workspace's own build identity. A Go test binary is not stamped, so its
// controller would reject a worker built from this checkout; every lifecycle
// step here (import, resume, prompt, suspend) goes through the stamped `mj`
// and the daemon it starts for the fixture's own instance instead. The test
// reads the fixture's store files directly, as Rust does.

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func requireIgnoredTests(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip(reason + " (Rust: #[ignore]); set " + targets.IncludeIgnoredEnv + "=1")
	}
}

func requiredPath(t testing.TB, name string) string {
	t.Helper()
	value, ok := os.LookupEnv(name)
	if !ok {
		t.Fatalf("%s is required", name)
	}
	return value
}

func requiredEnv(t testing.TB, name string) string {
	t.Helper()
	value, ok := os.LookupEnv(name)
	if !ok {
		t.Fatalf("environment variable %s is not set", name)
	}
	return value
}

// importFixture is the store, configuration and daemon the host test owns.
// Saving its config and state can never reach the host's own: the paths are
// the fixture's, and every `mj` it runs names them.
type importFixture struct {
	t        *testing.T
	config   string
	data     string
	database string
}

// importInstance is the instance the fixture's daemon runs as.
const importInstance = "import-e2e"

// importWorkspace is the workspace the fixture imports into.
const importWorkspace = "import-e2e"

// newImportFixture saves the host test's configuration (one profile, one
// local Podman target and the bundles) and an empty state into fresh storage.
// The storage stops the daemon the fixture's `mj` starts before it removes the
// directory, and keeps the directory when it cannot.
func newImportFixture(t *testing.T, image, profileID string, profile core.HarnessProfile, bundles map[string]core.ProjectBundle) *importFixture {
	t.Helper()
	root := newTempRoot(t, "mj-import-")
	fixture := &importFixture{
		t:        t,
		config:   filepath.Join(root, "config"),
		data:     filepath.Join(root, "data"),
		database: filepath.Join(root, "data", "mj.sqlite3"),
	}
	mustMkdirAll(t, fixture.config, fixture.data)
	newDaemonStorage(t, root, fixture.config, fixture.data)

	config := core.DefaultConfig()
	config.Version = core.ConfigVersion
	config.Profiles = map[string]core.HarnessProfile{profileID: profile}
	config.Bundles = bundles
	config.Targets = map[string]core.TargetTemplate{
		"podman": core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{
			Image:            image,
			PullPolicy:       core.ImagePullPolicyAuto,
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		}},
	}
	if err := config.SaveTo(filepath.Join(fixture.config, "config.toml")); err != nil {
		t.Fatal(err)
	}
	empty := core.NewStateState()
	if err := store.SaveStateTo(fixture.database, &empty); err != nil {
		t.Fatal(err)
	}
	// A fresh store lists no workspace (the default one appears once it holds
	// a session), and `mj import` needs one, as a person's first `mj` makes.
	runChecked(t, fixture.mj("workspaces", "create", importWorkspace))
	return fixture
}

// mj is the stamped `mj` against the fixture's instance and storage, with
// the environment of the host test, which holds the harness's signed-in home.
func (f *importFixture) mj(args ...string) *exec.Cmd {
	command := ownTestDaemons(mjCommand(f.t, append([]string{"--instance", importInstance}, args...)...))
	setEnv(command, "MJ_CONFIG_DIR", f.config)
	setEnv(command, "MJ_DATA_DIR", f.data)
	setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
	return command
}

func (f *importFixture) loadState() core.StateState {
	f.t.Helper()
	state, err := store.LoadStateFrom(f.database)
	if err != nil {
		f.t.Fatal(err)
	}
	return state
}

// transcriptItem is what `mj transcript --json` says of one item.
type transcriptItem struct {
	Seq  uint64 `json:"seq"`
	Role string `json:"role"`
	Text string `json:"text"`
}

// transcriptAfter is every item of the roles after seq, and the newest
// sequence of the transcript, paging as `next_after_seq` directs.
func (f *importFixture) transcriptAfter(sessionID string, afterSeq uint64, roles ...string) ([]transcriptItem, uint64) {
	f.t.Helper()
	var items []transcriptItem
	var latest uint64
	for {
		args := []string{"transcript", "--session", sessionID, "--after-seq", strconv.FormatUint(afterSeq, 10), "--json"}
		for _, role := range roles {
			args = append(args, "--role", role)
		}
		var page struct {
			Items        []transcriptItem `json:"items"`
			NextAfterSeq uint64           `json:"next_after_seq"`
			LatestSeq    uint64           `json:"latest_seq"`
		}
		if err := json.Unmarshal([]byte(runChecked(f.t, f.mj(args...))), &page); err != nil {
			f.t.Fatalf("read the transcript page: %v", err)
		}
		items = append(items, page.Items...)
		latest = page.LatestSeq
		if len(page.Items) == 0 || page.NextAfterSeq <= afterSeq || page.NextAfterSeq >= page.LatestSeq {
			return items, latest
		}
		afterSeq = page.NextAfterSeq
	}
}

// resumeExercise is what a resumed session must do: the prompt it is given,
// the reply that proves the harness resumed natively, and how long to wait.
type resumeExercise struct {
	expectedNativeSessionID string
	archivedFrontier        uint64
	prompt                  string
	expectedReply           string
	attempts                int
	caseSensitive           bool
}

// importAndResume is the part every harness shares: import, resume natively,
// prompt, then suspend.
func importAndResume(t *testing.T, fixture *importFixture, importCommand *exec.Cmd, profileID string, exercise func(archivedNative string, frontier uint64) resumeExercise, requireTranscript bool) {
	t.Helper()
	output, err := core.RunWithInput(importCommand, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("mj import failed: %s", output.Stderr)
	}

	state := fixture.loadState()
	var sessionID string
	var imported *core.SessionRecord
	for id, session := range state.Sessions.All() {
		sessionID, imported = id, session
		break
	}
	if imported == nil {
		t.Fatal("the import created no session")
	}
	if imported.State != core.SessionStateStopped {
		t.Fatalf("imported state = %v, want Stopped", imported.State)
	}
	if imported.Checkpoint == nil {
		t.Fatal("the imported session has no checkpoint")
	}
	archive, err := checkpoint.ReadArchiveVerified(imported.Checkpoint.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	if imported.NativeSessionID == nil {
		t.Fatal("the imported session has no native session id")
	}
	if archive.Manifest.Session.NativeSessionID != *imported.NativeSessionID {
		t.Fatalf("archive native session %q, session %q", archive.Manifest.Session.NativeSessionID, *imported.NativeSessionID)
	}
	canonical, err := archive.CanonicalSession()
	if err != nil {
		t.Fatal(err)
	}
	if requireTranscript && len(canonical.Transcript) == 0 {
		t.Fatal("the archived canonical transcript is empty")
	}

	// A completed suspend removes the session's container, but a test that
	// fails before then leaves it running once the fixture's daemon stops.
	// So the test destroys the session as it ends, whatever happened.
	// Registered first, it runs after the failure suspend below.
	t.Cleanup(func() {
		if output, err := core.RunWithInput(fixture.mj("destroy", "--session", sessionID, "--json"), nil); err != nil {
			t.Errorf("destroy the imported session: %v", err)
			return
		} else if !output.Status.Success() {
			t.Errorf("destroy the imported session: %s", output.Stderr)
			return
		}
		// `mj destroy` answers once the daemon accepted it; the fixture's
		// daemon must not stop before the container is gone.
		deadline := time.Now().Add(5 * time.Minute)
		for {
			if _, exists := fixture.loadState().Sessions.Get(sessionID); !exists {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("the imported session was not destroyed")
				return
			}
			time.Sleep(time.Second)
		}
	})
	runChecked(t, fixture.mj("resume", "--session", sessionID, "--profile", profileID, "--target", "podman", "--json"))
	// The resumed session holds a worker: an assertion that fails inside the
	// exercise must not leave it running.
	suspended := false
	t.Cleanup(func() {
		if suspended {
			return
		}
		if output, err := core.RunWithInput(fixture.mj("suspend", "--session", sessionID, "--interrupt"), nil); err != nil {
			t.Errorf("suspend the resumed session after a failure: %v", err)
		} else if !output.Status.Success() {
			t.Errorf("suspend the resumed session after a failure: %s", output.Stderr)
		}
	})
	// `mj resume` answers once the daemon has accepted the resume; Rust's test
	// resumes in-process and returns once the harness is back.
	waitForResumedSession(t, fixture, sessionID, imported.LastError)
	spec := exercise(archive.Manifest.Session.NativeSessionID, canonical.EventFrontier)
	exerciseResumedSession(t, fixture, sessionID, spec)
	// The cleanup stays armed until the suspend has succeeded: a suspend that
	// fails leaves the worker running.
	runChecked(t, fixture.mj("suspend", "--session", sessionID, "--json"))
	// `mj suspend` answers once the daemon accepted the suspend; Rust's test
	// suspends in-process and returns once it is done.
	final := waitForSuspendedSession(t, fixture, sessionID)
	suspended = true
	if _, err := checkpoint.ReadArchiveVerified(final.Checkpoint.ArchivePath); err != nil {
		t.Fatal(err)
	}
}

// waitForResumedSession waits until the resumed session runs, and fails
// with the session's own error when its resume failed instead. before is the
// error the session held when it was resumed, which is not a new failure.
func waitForResumedSession(t *testing.T, fixture *importFixture, sessionID string, before *string) {
	t.Helper()
	// A first resume can pull the session image and install the harness in
	// the new container, which takes minutes.
	deadline := time.Now().Add(15 * time.Minute)
	for {
		session, ok := fixture.loadState().Sessions.Get(sessionID)
		if !ok {
			t.Fatal("the resumed session is missing from the store")
		}
		switch {
		case session.State == core.SessionStateRunning:
			return
		case session.State == core.SessionStateError || session.State == core.SessionStateLost,
			session.State == core.SessionStateStopped && session.LastError != nil &&
				(before == nil || *session.LastError != *before):
			reason := "no error recorded"
			if session.LastError != nil {
				reason = *session.LastError
			}
			t.Fatalf("the resume ended %s: %s", session.State, reason)
		case time.Now().After(deadline):
			t.Fatalf("the session is still %s after waiting for its resume", session.State)
		}
		time.Sleep(time.Second)
	}
}

// waitForSuspendedSession waits until the suspend has stopped the running
// session, and returns it. The suspend's recovery copy is a sealed session
// mirror; the checkpoint archive stays the import's.
func waitForSuspendedSession(t *testing.T, fixture *importFixture, sessionID string) core.SessionRecord {
	t.Helper()
	deadline := time.Now().Add(15 * time.Minute)
	for {
		session, ok := fixture.loadState().Sessions.Get(sessionID)
		if !ok {
			t.Fatal("the suspended session is missing from the store")
		}
		switch {
		case session.State == core.SessionStateStopped:
			if session.Checkpoint == nil {
				t.Fatal("the suspended session has no checkpoint")
			}
			return session
		case session.State == core.SessionStateError || session.State == core.SessionStateLost:
			reason := "no error recorded"
			if session.LastError != nil {
				reason = *session.LastError
			}
			t.Fatalf("the suspend ended %s: %s", session.State, reason)
		case time.Now().After(deadline):
			t.Fatalf("the session is still %s after waiting for its suspend", session.State)
		}
		time.Sleep(time.Second)
	}
}

func githubBundle(id, repository string) core.ProjectBundle {
	return core.ProjectBundle{
		PrimaryRepo: id,
		Repositories: []core.ProjectRepository{{
			ID:          id,
			Github:      &repository,
			Destination: id,
		}},
	}
}

func TestImportedClaudeSessionResumesNatively(t *testing.T) {
	requireIgnoredTests(t, "requires a signed-in Claude, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE")
	claudeHome := requiredPath(t, "CLAUDE_CONFIG_DIR")
	repository := requiredEnv(t, "MJ_IMPORT_E2E_REPOSITORY")
	image := requiredEnv(t, "MJ_IMPORT_E2E_IMAGE")
	// Rust clones into $MJ_IMPORT_E2E_ROOT/scratch and removes what an earlier
	// run left there; this test owns a fresh directory instead, so no variable
	// can point its removal at anything.
	root := t.TempDir()
	scratch := filepath.Join(root, "scratch")
	clone := newCommand("git", "clone", fmt.Sprintf("https://github.com/%s.git", repository), "scratch")
	clone.Dir = root
	runChecked(t, clone)
	claude := newCommand("claude", "-p", "append a line to notes.md and remember the word zanzibar")
	claude.Dir = scratch
	setEnv(claude, "CLAUDE_CONFIG_DIR", claudeHome)
	runChecked(t, claude)

	profile := core.NewHarnessProfile(core.HarnessKindClaude, claudeHome)
	fixture := newImportFixture(t, image, "claude-e2e", profile, map[string]core.ProjectBundle{"scratch": githubBundle("scratch", repository)})
	command := fixture.mj("import", "claude", "--latest", "--bundle", "scratch")
	setEnv(command, "CLAUDE_CONFIG_DIR", profile.Home)
	importAndResume(t, fixture, command, "claude-e2e", func(native string, frontier uint64) resumeExercise {
		return resumeExercise{
			expectedNativeSessionID: native,
			archivedFrontier:        frontier,
			prompt:                  "what word did I ask you to remember?",
			expectedReply:           "zanzibar",
			attempts:                60,
			caseSensitive:           false,
		}
	}, true)
}

// importHarness is the shared body of the Kimi, Grok and Codex tests: an
// existing native session of the signed-in harness, imported by id.
func importHarness(t *testing.T, kind core.HarnessKind, name, homeEnv, sessionEnv, repositoryEnv, token string) {
	t.Helper()
	home := requiredPath(t, homeEnv)
	nativeSessionID := requiredEnv(t, sessionEnv)
	repository := requiredEnv(t, repositoryEnv)
	image := requiredEnv(t, "MJ_IMPORT_E2E_IMAGE")
	profileID := name + "-e2e"
	bundleID := name + "-source"
	fixture := newImportFixture(t, image, profileID, core.NewHarnessProfile(kind, home), map[string]core.ProjectBundle{bundleID: githubBundle(bundleID, repository)})
	command := fixture.mj("import", name, "--session", nativeSessionID, "--bundle", bundleID)
	setEnv(command, homeEnv, home)
	importAndResume(t, fixture, command, profileID, func(native string, frontier uint64) resumeExercise {
		return resumeExercise{
			expectedNativeSessionID: native,
			archivedFrontier:        frontier,
			prompt:                  "Reply exactly " + token + ".",
			expectedReply:           token,
			attempts:                120,
			caseSensitive:           true,
		}
	}, false)
}

func TestImportedKimiSessionResumesNatively(t *testing.T) {
	requireIgnoredTests(t, "requires a signed-in Kimi Code, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE")
	importHarness(t, core.HarnessKindKimi, "kimi", "KIMI_CODE_HOME", "MJ_IMPORT_E2E_KIMI_SESSION", "MJ_IMPORT_E2E_KIMI_REPOSITORY", "KIMI_NATIVE_RESUME_OK")
}

func TestImportedGrokSessionResumesNatively(t *testing.T) {
	requireIgnoredTests(t, "requires a signed-in Grok Build, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE")
	importHarness(t, core.HarnessKindGrok, "grok", "GROK_HOME", "MJ_IMPORT_E2E_GROK_SESSION", "MJ_IMPORT_E2E_GROK_REPOSITORY", "GROK_NATIVE_RESUME_OK")
}

func TestImportedCodexSessionResumesNatively(t *testing.T) {
	requireIgnoredTests(t, "requires a signed-in Codex, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE")
	importHarness(t, core.HarnessKindCodex, "codex", "CODEX_HOME", "MJ_IMPORT_E2E_CODEX_SESSION", "MJ_IMPORT_E2E_CODEX_REPOSITORY", "CODEX_NATIVE_RESUME_OK")
}

func exerciseResumedSession(t *testing.T, fixture *importFixture, sessionID string, exercise resumeExercise) {
	t.Helper()
	// The resume's own notes: the new system messages after what the archive
	// held.
	system, _ := fixture.transcriptAfter(sessionID, exercise.archivedFrontier, "system")
	var messages []string
	for _, item := range system {
		messages = append(messages, item.Text)
	}
	// A native resume records no note of its own; a harness that started a
	// fresh session instead notes "harness session started", and a failure
	// to resume natively is a warning.
	for _, message := range messages {
		if message == "harness session started" || strings.HasPrefix(message, "warning:") {
			t.Fatalf("resume messages: %q", messages)
		}
	}

	// The daemon records the native session the resumed harness reported.
	resumed, ok := fixture.loadState().Sessions.Get(sessionID)
	if !ok {
		t.Fatal("the resumed session is missing from the store")
	}
	if resumed.NativeSessionID == nil || *resumed.NativeSessionID != exercise.expectedNativeSessionID {
		t.Fatalf("native session = %v, want %q", resumed.NativeSessionID, exercise.expectedNativeSessionID)
	}
	_, beforePrompt := fixture.transcriptAfter(sessionID, 0, "agent")
	runChecked(t, fixture.mj("prompt", "--session", sessionID, "--timeout", strconv.Itoa(exercise.attempts), "--json", exercise.prompt))

	reply := ""
	for range exercise.attempts {
		time.Sleep(time.Second)
		agent, _ := fixture.transcriptAfter(sessionID, beforePrompt, "agent")
		var text strings.Builder
		for _, item := range agent {
			text.WriteString(item.Text)
		}
		reply = text.String()
		var matched bool
		if exercise.caseSensitive {
			matched = strings.Contains(reply, exercise.expectedReply)
		} else {
			matched = strings.Contains(strings.ToLower(reply), strings.ToLower(exercise.expectedReply))
		}
		if matched {
			return
		}
	}
	t.Fatalf("reply did not contain %q: %s", exercise.expectedReply, reply)
}
