// Port of mj-cli/tests/import_e2e.rs: host-only tests for importing and
// natively resuming a vanilla harness session.
//
// Rust ignores all of them: each needs a signed-in harness, a container
// runtime, and a session image. MJ_TEST_INCLUDE_IGNORED=1 is Rust's
// `--ignored`. Run them with MJ_IMPORT_E2E_IMPLEMENTATION=go
// scripts/test-import-e2e.sh (or the Codex, Kimi and Grok scripts), which
// build bin/mj-worker from this same commit first: the test's own `mj` is
// stamped with this checkout's worker inputs and refuses a worker of another
// commit. By hand, from go/:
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
// As in Rust, the daemon owns the store's writer and `mj import` needs the
// daemon, so every lifecycle step (import, resume, prompt, suspend, destroy)
// goes through the stamped `mj` and the daemon it starts for the fixture's
// own instance. The test reads the fixture's store files directly.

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

// latestSeq is the newest sequence of the session's transcript.
func (f *importFixture) latestSeq(sessionID string) uint64 {
	f.t.Helper()
	var page struct {
		LatestSeq uint64 `json:"latest_seq"`
	}
	if err := json.Unmarshal([]byte(runChecked(f.t, f.mj("transcript", "--session", sessionID, "--limit", "1", "--json"))), &page); err != nil {
		f.t.Fatalf("read the transcript page: %v", err)
	}
	return page.LatestSeq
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
	timeoutSecs             int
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

	// A completed suspend removes the session's container, and a test that
	// fails before then would leave it running once the fixture's daemon
	// stops. So the test destroys the session as it ends, whatever happened;
	// destroy stops a running worker too.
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
	// `mj resume` answers once the daemon has accepted the resume.
	waitForResumedSession(t, fixture, sessionID)
	spec := exercise(archive.Manifest.Session.NativeSessionID, canonical.EventFrontier)
	exerciseResumedSession(t, fixture, sessionID, spec)
	runChecked(t, fixture.mj("suspend", "--session", sessionID, "--json"))
	// `mj suspend` answers once the daemon has accepted the suspend.
	final := waitForSuspendedSession(t, fixture, sessionID)
	if _, err := checkpoint.ReadArchiveVerified(final.Checkpoint.ArchivePath); err != nil {
		t.Fatal(err)
	}
}

// waitForResumedSession waits until the resumed session runs, and fails
// with the session's own error when its resume failed instead: back to
// Stopped once it had left it, or in Error or Lost.
func waitForResumedSession(t *testing.T, fixture *importFixture, sessionID string) {
	t.Helper()
	// A first resume can pull the session image and install the harness in
	// the new container, which takes minutes.
	deadline := time.Now().Add(15 * time.Minute)
	started := false
	for {
		session, ok := fixture.loadState().Sessions.Get(sessionID)
		if !ok {
			t.Fatal("the resumed session is missing from the store")
		}
		reason := "no error recorded"
		if session.LastError != nil {
			reason = *session.LastError
		}
		switch session.State {
		case core.SessionStateRunning:
			return
		case core.SessionStateError, core.SessionStateLost:
			t.Fatalf("the resume ended %s: %s", session.State, reason)
		case core.SessionStateStopped:
			if started {
				t.Fatalf("the resume failed: %s", reason)
			}
		default:
			started = true
		}
		if time.Now().After(deadline) {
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
			timeoutSecs:             60,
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
			timeoutSecs:             120,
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
	// The daemon records the native session the resumed harness reported (a
	// started session always reports one); a fresh session would have
	// replaced the imported id.
	resumed, ok := fixture.loadState().Sessions.Get(sessionID)
	if !ok {
		t.Fatal("the resumed session is missing from the store")
	}
	if resumed.NativeSessionID == nil || *resumed.NativeSessionID != exercise.expectedNativeSessionID {
		t.Fatalf("native session = %v, want %q", resumed.NativeSessionID, exercise.expectedNativeSessionID)
	}
	beforePrompt := fixture.latestSeq(sessionID)
	// `mj prompt` waits for the turn to end.
	runChecked(t, fixture.mj("prompt", "--session", sessionID, "--timeout", strconv.Itoa(exercise.timeoutSecs), "--json", exercise.prompt))
	// The reply reaches the transcript as the daemon projects the turn's
	// events, a moment after the turn ends.
	reply := ""
	matched := false
	for range 10 {
		agent, _ := fixture.transcriptAfter(sessionID, beforePrompt, "agent")
		var text strings.Builder
		for _, item := range agent {
			text.WriteString(item.Text)
		}
		reply = text.String()
		if exercise.caseSensitive {
			matched = strings.Contains(reply, exercise.expectedReply)
		} else {
			matched = strings.Contains(strings.ToLower(reply), strings.ToLower(exercise.expectedReply))
		}
		if matched {
			break
		}
		time.Sleep(time.Second)
	}
	if !matched {
		t.Fatalf("reply did not contain %q: %s", exercise.expectedReply, reply)
	}
	// The resume's own notes, read once the reply is in so every earlier
	// event is projected. A harness that could not load the native session
	// starts a fresh one, which the worker reports as not resumed: the note
	// "harness session started", and a new native id, checked above. Other
	// notes, such as a harness's own warnings, say nothing about the resume.
	system, _ := fixture.transcriptAfter(sessionID, exercise.archivedFrontier, "system")
	for _, item := range system {
		if item.Text == "harness session started" {
			var messages []string
			for _, item := range system {
				messages = append(messages, item.Text)
			}
			t.Fatalf("resume messages: %q", messages)
		}
	}
}
