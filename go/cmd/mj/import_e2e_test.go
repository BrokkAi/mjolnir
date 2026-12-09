// Port of mj-cli/tests/import_e2e.rs: host-only tests for importing and
// natively resuming a vanilla harness session.
//
// Rust ignores all of them: each needs a signed-in harness, a container
// runtime, and a session image. Run them through scripts/test-import-e2e.sh
// on the host, with MJ_TEST_INCLUDE_IGNORED=1 as Rust's `--ignored`.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// sessionAdmission is the owner capability the daemon hands the controller
// for a lifecycle operation. These cases drive the controller without a
// daemon, as its own fixtures do, so each close takes it from a gate of its
// own.
func sessionAdmission(ctx context.Context, sessionID string) (*core.SessionAdmission, error) {
	gate := core.NewRecoveryGate()
	var cancelled atomic.Bool
	foreground, err := gate.EnterForeground(ctx, sessionID, "import test close", core.LifecycleOriginPerson, &cancelled, core.ProcessExecutor{})
	if err != nil {
		return nil, err
	}
	admission := foreground.Admission()
	foreground.Release()
	return &admission, nil
}

func requireIgnoredTests(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip(reason + " (Rust: #[ignore]); set " + targets.IncludeIgnoredEnv + "=1")
	}
}

// isolateImportStore points this process, and the `mj import` child that
// inherits its environment, at configuration and data directories this test
// owns, so saving the fixture's config and state can never overwrite the
// host's own. The imported archive lives in the data directory.
func isolateImportStore(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("MJ_DATA_DIR", filepath.Join(root, "data"))
	// The rest of a session's identity would redirect or taint the fixture's
	// store; t.Setenv restores each when the test ends.
	for _, name := range []string{"MJ_INSTANCE", "MJ_SESSION_ID", "MJ_SESSION_BASH_ENV", "MJ_NO_SPLASH"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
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

// importE2EConfig is the configuration the host test saves: one profile, one
// local Podman target and the bundles.
func importE2EConfig(image, profileID string, profile core.HarnessProfile, bundles map[string]core.ProjectBundle) core.Config {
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
	return config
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
func importAndResume(ctx context.Context, t *testing.T, importCommand *exec.Cmd, profileID string, exercise func(archivedNative string, frontier uint64) resumeExercise, requireTranscript bool) {
	t.Helper()
	output, err := core.RunWithInput(importCommand, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("mj import failed: %s", output.Stderr)
	}

	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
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

	controllerState, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	materialized, err := controllerState.ResumeSessionWithOptions(ctx, sessionID, profileID, "podman", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The resumed session holds a worker: an assertion that fails inside the
	// exercise must not leave it running.
	suspended := false
	suspend := func() error {
		admission, err := sessionAdmission(ctx, sessionID)
		if err != nil {
			return err
		}
		return controllerState.SuspendSession(ctx, admission, sessionID)
	}
	t.Cleanup(func() {
		if !suspended {
			if err := suspend(); err != nil {
				t.Errorf("suspend the resumed session after a failure: %v", err)
			}
		}
	})
	spec := exercise(archive.Manifest.Session.NativeSessionID, canonical.EventFrontier)
	exerciseResumedSession(ctx, t, &controllerState, sessionID, &materialized, spec)
	suspended = true
	if err := suspend(); err != nil {
		t.Fatal(err)
	}
	finalState, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	final, ok := finalState.Sessions.Get(sessionID)
	if !ok || final.Checkpoint == nil {
		t.Fatal("the suspended session has no checkpoint")
	}
	if _, err := checkpoint.ReadArchiveVerified(final.Checkpoint.ArchivePath); err != nil {
		t.Fatal(err)
	}
}

func TestImportedClaudeSessionResumesNatively(t *testing.T) {
	requireIgnoredTests(t, "requires a signed-in Claude, Podman, and a session image set by MJ_IMPORT_E2E_IMAGE")
	ctx := context.Background()
	root := requiredPath(t, "MJ_IMPORT_E2E_ROOT")
	claudeHome := requiredPath(t, "CLAUDE_CONFIG_DIR")
	repository := requiredEnv(t, "MJ_IMPORT_E2E_REPOSITORY")
	image := requiredEnv(t, "MJ_IMPORT_E2E_IMAGE")
	scratch := filepath.Join(root, "scratch")
	if exists(scratch) {
		if err := os.RemoveAll(scratch); err != nil {
			t.Fatal(err)
		}
	}
	mustMkdirAll(t, root)
	clone := exec.Command("git", "clone", fmt.Sprintf("https://github.com/%s.git", repository), "scratch")
	clone.Dir = root
	runChecked(t, clone)
	claude := exec.Command("claude", "-p", "append a line to notes.md and remember the word zanzibar")
	claude.Dir = scratch
	claude.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+claudeHome)
	runChecked(t, claude)

	isolateImportStore(t)
	config := importE2EConfig(image, "claude-e2e", core.NewHarnessProfile(core.HarnessKindClaude, claudeHome), map[string]core.ProjectBundle{})
	config.Bundles["scratch"] = githubBundle("scratch", repository)
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	empty := core.NewStateState()
	if err := store.SaveState(&empty); err != nil {
		t.Fatal(err)
	}

	command := exec.Command(mjExecutable(t).executable, "import", "claude", "--latest", "--bundle", "scratch")
	command.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+config.Profiles["claude-e2e"].Home)
	importAndResume(ctx, t, command, "claude-e2e", func(native string, frontier uint64) resumeExercise {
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
	ctx := context.Background()
	home := requiredPath(t, homeEnv)
	nativeSessionID := requiredEnv(t, sessionEnv)
	repository := requiredEnv(t, repositoryEnv)
	image := requiredEnv(t, "MJ_IMPORT_E2E_IMAGE")
	profileID := name + "-e2e"
	bundleID := name + "-source"
	isolateImportStore(t)
	config := importE2EConfig(image, profileID, core.NewHarnessProfile(kind, home), map[string]core.ProjectBundle{bundleID: githubBundle(bundleID, repository)})
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	empty := core.NewStateState()
	if err := store.SaveState(&empty); err != nil {
		t.Fatal(err)
	}

	command := exec.Command(mjExecutable(t).executable, "import", name, "--session", nativeSessionID, "--bundle", bundleID)
	command.Env = append(os.Environ(), homeEnv+"="+home)
	importAndResume(ctx, t, command, profileID, func(native string, frontier uint64) resumeExercise {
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

func exerciseResumedSession(ctx context.Context, t *testing.T, c *controller.Controller, sessionID string, materialized *core.MaterializedSession, exercise resumeExercise) {
	t.Helper()
	var messages []string
	for _, item := range materialized.Transcript {
		if item.Position <= exercise.archivedFrontier {
			continue
		}
		system, ok := item.Body.(core.TranscriptBodySystem)
		if !ok {
			continue
		}
		messages = append(messages, system.Text)
	}
	found := false
	for _, message := range messages {
		if message == "harness session resumed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("resume messages: %q", messages)
	}
	for _, message := range messages {
		if strings.HasPrefix(message, "warning:") {
			t.Fatalf("resume messages: %q", messages)
		}
	}

	command, err := c.ReconnectCommand(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	relay, err := sessionruntime.ConnectCommand(ctx, &command, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	// Rust drops the connection when this function returns, whether it
	// passed or failed; the resumed session is suspended only after that.
	defer relay.Close()
	snapshot, err := relay.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	native := snapshot.Operational.Get().NativeSessionID
	if native == nil || *native != exercise.expectedNativeSessionID {
		t.Fatalf("native session = %v, want %q", native, exercise.expectedNativeSessionID)
	}
	beforePrompt := snapshot.Materialized.AppliedEventOrdinal
	commandID, err := core.NewCommandID("import-e2e-prompt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relay.Submit(ctx, commandID, core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: exercise.prompt}}}}); err != nil {
		t.Fatal(err)
	}

	reply := ""
	for range exercise.attempts {
		time.Sleep(time.Second)
		snapshot, err := relay.Sync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		reply = agentTextAfter(t, &snapshot.Materialized, beforePrompt)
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

func agentTextAfter(t testing.TB, materialized *core.MaterializedSession, afterOrdinal uint64) string {
	t.Helper()
	var text strings.Builder
	for _, item := range materialized.Transcript {
		if item.Position <= afterOrdinal {
			continue
		}
		agent, ok := item.Body.(core.TranscriptBodyAgent)
		if !ok {
			continue
		}
		for _, chunk := range agent.Chunks {
			var parsed struct {
				Content struct {
					Text *string `json:"text"`
				} `json:"content"`
			}
			if err := json.Unmarshal(chunk, &parsed); err != nil {
				t.Fatal(err)
			}
			if parsed.Content.Text != nil {
				text.WriteString(*parsed.Content.Text)
				break
			}
		}
	}
	return text.String()
}
