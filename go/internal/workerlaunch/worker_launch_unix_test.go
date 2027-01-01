//go:build unix

// Port of the `#[cfg(all(test, unix))] mod tests` in
// mj-worker-launch/src/worker_launch.rs.

package workerlaunch

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// workerLaunchMust fails the test on an error that Rust unwraps.
func workerLaunchMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func workerLaunchValue[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(value T, err error) T {
		t.Helper()
		workerLaunchMust(t, err)
		return value
	}
}

func workerLaunchReadFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func workerLaunchWriteFile(t *testing.T, path string, body string) {
	t.Helper()
	workerLaunchMust(t, os.WriteFile(path, []byte(body), 0o666))
}

func workerLaunchMkdirAll(t *testing.T, path string) {
	t.Helper()
	workerLaunchMust(t, os.MkdirAll(path, 0o777))
}

func TestGithubSubscribeIsLimitedToEnabledOwners(t *testing.T) {
	config := core.DefaultConfig()
	config.Github.Watch.Enabled = true
	session := store.CheckpointTestSession("session")
	record := core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ChildSessionID:   "child",
		ParentSessionID:  "parent",
		TaskName:         "task",
		ProfileID:        "profile",
		WorkingDirectory: "",
		RequestKey:       "key",
		CreatedAt:        session.CreatedAt,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		Model:            nil,
		Effort:           nil,
		InitialPrompt:    "task",
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     true,
		Orchestrator:     false,
		ResumeWithParent: false,
	}
	child := core.SubagentMetadataFrom(&record)
	if !githubSubscribeEnabled(&config, &session, nil) {
		t.Fatal("a primary session is offered the tool")
	}
	if githubSubscribeEnabled(&config, &session, &child) {
		t.Fatal("a plain worker child is offered the tool")
	}
	child.Orchestrator = true
	if !githubSubscribeEnabled(&config, &session, &child) {
		t.Fatal("an orchestrator is not offered the tool")
	}
	child.Kind = core.SubagentKindReviewer
	if githubSubscribeEnabled(&config, &session, &child) {
		t.Fatal("a reviewer is offered the tool")
	}
	session.NoGithubEvents = true
	if githubSubscribeEnabled(&config, &session, nil) {
		t.Fatal("a session without GitHub events is offered the tool")
	}
	session.NoGithubEvents = false
	config.Github.Watch.Enabled = false
	if githubSubscribeEnabled(&config, &session, nil) {
		t.Fatal("the tool is offered while GitHub events are off")
	}
}

// A sub-agent records no checkout of its own, so its configuration must be
// judged by its owner's: a plain project directory needs no bundle.
func TestReconnectAcceptsABorrowedSubAgentOfABareRawSession(t *testing.T) {
	config := core.DefaultConfig()
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/profile")
	session := func(id string, directory *string) core.SessionRecord {
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateRunning
		session.TargetTemplateID = "localhost"
		session.BundleID = "no-such-bundle"
		session.Project = nil
		session.ProjectDirectory = directory
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers", id))}
		return session
	}
	rawDirectory := "/work/raw"
	parent := session("11111111111111111111111111111111", &rawDirectory)
	child := session("22222222222222222222222222222222", nil)
	state := core.NewStateState()
	for _, record := range []*core.SessionRecord{&parent, &child} {
		state.Sessions.Insert(record.ID, *record)
	}
	state.EnvironmentOwners.Insert(parent.ID, parent.ID)
	state.EnvironmentOwners.Insert(child.ID, parent.ID)
	if _, err := ReconnectCommand(&config, &state, child.ID); err != nil {
		t.Fatal(err)
	}
}

// A worker launch (a resume, an unpark, a restart) asks RefusalAt, as
// candidate selection and Move preparation do: a Codex profile that signs in
// with its own login, has no auth.json and no key standing in for it, is
// refused before anything is staged, rather than started without a login.
func TestAWorkerLaunchRefusesACodexProfileWithoutItsLogin(t *testing.T) {
	const test = "TestAWorkerLaunchRefusesACodexProfileWithoutItsLogin"
	const marker = "MJ_TEST_LAUNCH_WITHOUT_LOGIN"
	if _, ok := os.LookupEnv(marker); !ok {
		dir := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", test)).
			Env(marker, "1").
			IsolatedStore(dir).
			Run(t)
		return
	}
	for _, name := range core.CodexCredentialEnvironment {
		t.Setenv(name, "")
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	workerLaunchMkdirAll(t, source)
	workerLaunchWriteFile(t, filepath.Join(source, "config.toml"), "model = \"gpt-5\"\n")
	config := core.DefaultConfig().WithLocalTargets()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, source)
	id := "66666666666666666666666666666666"
	root := filepath.Join(dir, id)
	workerLaunchMkdirAll(t, root)
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	session := store.CheckpointTestSession(id)
	session.LastProfile = "codex"
	session.HarnessKind = core.HarnessKindCodex
	session.ProjectDirectory = &dir
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	session.TargetTemplateID = "localhost"
	workerLaunchMust(t, store.SaveSession(&session))
	state := workerLaunchValue[core.StateState](t)(store.LoadState())
	err := store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
		_, err := PrepareWorkerFiles(ctx, &config, &state, id, &backend, root, core.ProcessExecutor{}, workerstaging.LaunchHistoryStored{})
		return err
	})
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Kind() != core.RefusalKindPrecondition {
		t.Fatalf("expected a precondition refusal, got %v", err)
	}
	if got, want := refusal.Words().In(l10n.For("fr")), "profil \"codex\" : Le fichier de connexion Codex auth.json est absent"; !strings.HasPrefix(got, want) {
		t.Fatalf("refusal = %q, want it to start with %q", got, want)
	}
	codex := config.Profiles["codex"]
	if _, err := os.Stat(targets.TargetProfileHome(&backend, id, &codex)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the profile was staged before the refusal: %v", err)
	}
}

func TestStageCandidatePreservesLiveFiles(t *testing.T) {
	const test = "TestStageCandidatePreservesLiveFiles"
	const marker = "MJ_TEST_PRIVATE_RELOAD"
	if _, ok := os.LookupEnv(marker); !ok {
		dir := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", test)).
			Env(marker, "1").
			IsolatedStore(dir).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	ctx := context.Background()
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	workerLaunchMkdirAll(t, source)
	workerLaunchWriteFile(t, filepath.Join(source, "config.toml"), "model = \"candidate\"\n[permissions.personal.filesystem]\n\"/home/user/cache\" = \"write\"\n")
	workerLaunchWriteFile(t, filepath.Join(source, "auth.json"), `{"OPENAI_API_KEY":"test-key"}`)
	config := core.DefaultConfig().WithLocalTargets()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, source)
	config.Targets["localhost"] = core.TargetTemplateLocalBare{WritablePaths: []string{"~/cache/tool"}}
	id := "55555555555555555555555555555555"
	root := filepath.Join(dir, id)
	workerLaunchMkdirAll(t, root)
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	session := store.CheckpointTestSession(id)
	session.BuildCache = &core.SessionBuildCache{
		Host:       "localhost",
		Directory:  filepath.Join(dir, "cache"),
		MaxSize:    nil,
		TargetRoot: nil,
	}
	session.LastProfile = "codex"
	session.HarnessKind = core.HarnessKindCodex
	session.NativeSessionID = nil
	session.ProjectDirectory = &dir
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	session.TargetTemplateID = "localhost"
	workerLaunchMust(t, store.SaveSession(&session))
	codex := config.Profiles["codex"]
	home := targets.TargetProfileHome(&backend, id, &codex)
	workerLaunchMkdirAll(t, home)
	workerLaunchWriteFile(t, filepath.Join(home, "config.toml"), "live profile")
	for _, name := range []string{"launch.json", "ownership.json"} {
		workerLaunchWriteFile(t, filepath.Join(root, name), "live")
	}
	workerLaunchMkdirAll(t, filepath.Join(root, "bin"))
	for _, name := range []string{"cargo", "mbx"} {
		workerLaunchWriteFile(t, filepath.Join(root, "bin", name), "live shim")
	}
	state := workerLaunchValue[core.StateState](t)(store.LoadState())
	// Candidate staging must not consult host mbx or alter live cache shims.
	noHostMbx := filepath.Join(dir, "no-host-mbx")
	workerLaunchMust(t, os.Mkdir(noHostMbx, 0o777))
	// `perl` is the seed transfer's lock tool when the target has no `flock`
	// utility, which keeps the test portable to macOS.
	for _, utility := range []string{
		"mkdir", "cp", "chmod", "sh", "rm", "ln", "mv", "find", "dirname", "cat", "tar", "perl",
	} {
		var executable string
		for _, directory := range []string{"/usr/bin", "/bin"} {
			candidate := filepath.Join(directory, utility)
			if _, err := os.Stat(candidate); err == nil {
				executable = candidate
				break
			}
		}
		if executable == "" {
			t.Fatalf("system filesystem utility %s", utility)
		}
		workerLaunchMust(t, os.Symlink(executable, filepath.Join(noHostMbx, utility)))
	}
	t.Setenv("PATH", noHostMbx)
	stageCandidate := func(candidateID string, protocol uint32) {
		t.Helper()
		store.WorkerTestScope(ctx, id, func(ctx context.Context) struct{} {
			staged, err := PrepareWorkerFilesFor(
				ctx,
				&config,
				&state,
				id,
				&backend,
				root,
				core.ProcessExecutor{},
				workerstaging.WorkerFilePreparation{
					Kind:            workerstaging.WorkerFilePreparationStageCandidate,
					OperationID:     "move",
					ExpectedStoreID: "store",
					CandidateID:     candidateID,
					WorkerProtocol:  protocol,
				},
				workerstaging.LaunchHistoryStored{},
			)
			workerLaunchMust(t, err)
			candidateSettings := workerLaunchReadFile(t, filepath.Join(root, core.ReloadCandidatesDir, candidateID, "launch.json"))
			if !bytes.Equal(staged.Settings, candidateSettings) {
				t.Fatal("returned settings differ from the staged candidate")
			}
			return struct{}{}
		})
	}
	stageCandidate("candidate", core.RelayProtocolVersion)
	for _, name := range []string{"cargo", "mbx"} {
		if got := workerLaunchReadFile(t, filepath.Join(root, "bin", name)); string(got) != "live shim" {
			t.Fatalf("bin/%s = %q, want the live shim", name, got)
		}
	}
	candidate := filepath.Join(root, core.ReloadCandidatesDir, "candidate")
	launch := workerLaunchValue[core.WorkerLaunchConfig](t)(core.WorkerLaunchConfigRead(filepath.Join(candidate, "launch.json")))
	// This machine's own paths apply to a session on it, a moved one included.
	if staged := string(workerLaunchReadFile(t, filepath.Join(candidate, "profile", "config.toml"))); !strings.Contains(staged, "/home/user/cache") {
		t.Fatalf("a local session lost its profile's path grant: %s", staged)
	}
	if want := workerLaunchValue[string](t)(core.ExpandLocal("~/cache/tool")); !slices.Equal(launch.WritableDirectories, []string{want}) {
		t.Fatalf("writable directories = %q, want %q", launch.WritableDirectories, want)
	}
	memory := launch.ProjectMemory
	if memory == nil {
		t.Fatal("the candidate's launch has no project memory")
	}
	canonical := workerstaging.CanonicalMemoryRoot(memory.ProjectKey)
	current := workerLaunchValue[core.CanonicalMemory](t)(core.ReadCanonicalState(canonical))
	tree := core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": "staged memory"}}
	_, err := core.CommitCanonical(canonical, &current, id, &tree, nil)
	workerLaunchMust(t, err)
	// Seed installation was introduced at this protocol boundary.
	for _, step := range []struct {
		candidateID string
		protocol    uint32
		legacy      bool
	}{
		{"old-worker", core.RelayProjectMemorySeedProtocol - 1, true},
		{"seed-worker", core.RelayProjectMemorySeedProtocol, false},
		{"new-worker", core.RelayProtocolVersion, false},
	} {
		stageCandidate(step.candidateID, step.protocol)
		overlay := filepath.Join(root, core.ReloadCandidatesDir, step.candidateID, "profile")
		for _, path := range []string{memory.Root, memory.BaselineRoot} {
			relative, ok := core.PathStripPrefix(path, home)
			if !ok {
				t.Fatalf("%s is not below the profile home %s", path, home)
			}
			stagedTree := core.PathPush(overlay, relative)
			if step.legacy {
				if got := string(workerLaunchReadFile(t, filepath.Join(stagedTree, "MEMORY.md"))); got != "staged memory" {
					t.Fatalf("%s: MEMORY.md = %q, want %q", step.candidateID, got, "staged memory")
				}
			} else if _, err := os.Lstat(stagedTree); err == nil {
				t.Fatalf("%s: %s was staged", step.candidateID, stagedTree)
			}
		}
	}
	if launch.AcceptedReloadOperationID == nil || *launch.AcceptedReloadOperationID != "move" {
		t.Fatalf("accepted reload operation = %v, want move", launch.AcceptedReloadOperationID)
	}
	for _, name := range []string{
		"launch.json",
		"ownership.json",
		"peer.json",
		"manifest.json",
		"profile/config.toml",
	} {
		if _, err := os.Stat(filepath.Join(candidate, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var peer core.WorkerPeerInfo
	workerLaunchMust(t, json.Unmarshal(workerLaunchReadFile(t, filepath.Join(candidate, "peer.json")), &peer))
	if peer.SessionID != id {
		t.Fatalf("peer session = %q, want %q", peer.SessionID, id)
	}
	if peer.ParentSessionID != nil {
		t.Fatalf("peer parent = %q, want none", *peer.ParentSessionID)
	}
	if peer.Oracle {
		t.Fatal("peer is an oracle")
	}
	info, err := os.Stat(filepath.Join(candidate, "peer.json"))
	workerLaunchMust(t, err)
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("peer.json mode = %o, want 600", mode)
	}
	for _, name := range []string{"launch.json", "ownership.json"} {
		if got := workerLaunchReadFile(t, filepath.Join(root, name)); string(got) != "live" {
			t.Fatalf("%s = %q, want the live file", name, got)
		}
	}
	if got := workerLaunchReadFile(t, filepath.Join(home, "config.toml")); string(got) != "live profile" {
		t.Fatalf("profile config.toml = %q, want the live profile", got)
	}
	pending, err := json.Marshal(core.PendingInPlaceReload{OperationID: "move", ExpectedStoreID: "store", CandidateID: "candidate"})
	workerLaunchMust(t, err)
	workerLaunchMust(t, os.WriteFile(filepath.Join(root, core.PendingReloadFile), pending, 0600))
	if previous := os.Getenv("MJ_FENCE_PREVIOUS_WORKER"); previous != "" {
		// A missing working directory makes the old worker exit after replay
		// without starting a harness.
		var settings map[string]any
		workerLaunchMust(t, json.Unmarshal(workerLaunchReadFile(t, filepath.Join(candidate, "launch.json")), &settings))
		settings["cwd"] = filepath.Join(root, "missing-working-directory")
		body, err := json.Marshal(settings)
		workerLaunchMust(t, err)
		workerLaunchMust(t, os.WriteFile(filepath.Join(candidate, "launch.json"), body, 0600))
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		output, err := core.RunWithInput(exec.CommandContext(ctx, previous, "worker", "run", "--root", root, "--config", filepath.Join(root, "launch.json")), nil)
		workerLaunchMust(t, err)
		if ctx.Err() != nil {
			t.Fatalf("previous worker did not exit: %s", output.Stderr)
		}
		if _, err := os.Stat(filepath.Join(root, core.PendingReloadFile)); !os.IsNotExist(err) {
			log, _ := os.ReadFile(filepath.Join(root, "worker.log"))
			startup, _ := os.ReadFile(filepath.Join(root, core.WorkerStartupFile))
			t.Fatalf("previous worker did not roll forward: pending=%v status=%v stdout=%s stderr=%s log=%s startup=%s", err, output.Status, output.Stdout, output.Stderr, log, startup)
		}
		if got := workerLaunchReadFile(t, filepath.Join(root, "launch.json")); !bytes.Equal(got, body) {
			t.Fatalf("previous worker published settings %q, want %q", got, body)
		}
	} else {
		operation, err := worker.RollForwardPendingReloadIfAny(root)
		workerLaunchMust(t, err)
		if operation == nil || *operation != "move" {
			t.Fatalf("rolled forward operation = %v", operation)
		}
	}
}

func TestCurrentWorkerLaunchConfigPreservesStagedAwsProfile(t *testing.T) {
	const test = "TestCurrentWorkerLaunchConfigPreservesStagedAwsProfile"
	const marker = "MJ_TEST_STAGED_AWS_PROFILE"
	if _, ok := os.LookupEnv(marker); !ok {
		dir := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", test)).
			Env(marker, "1").
			IsolatedStore(dir).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	dir := t.TempDir()
	config := core.DefaultConfig().WithLocalTargets()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, dir)
	id := "33333333333333333333333333333333"
	session := store.CheckpointTestSession(id)
	session.NativeSessionID = nil
	session.ProjectDirectory = &dir
	workspace := workerLaunchValue[string](t)(core.NewContainerWorkspace(id))
	session.ContainerWorkspace = &workspace
	session.TargetTemplateID = "docker"
	locator := core.TargetLocatorLocalDocker{ContainerID: strings.Repeat("c", 64), BorrowedFrom: nil}
	backend := workerLaunchValue[core.TargetsTargetLocator](t)(targets.BackendLocator(locator, &session, &config))
	session.Target = locator
	stagedAwsProfile := "original"
	session.StagedAwsProfile = &stagedAwsProfile
	workerLaunchMust(t, store.SaveSession(&session))
	state := workerLaunchValue[core.StateState](t)(store.LoadState())
	for _, editedProfile := range []string{"original", "changed"} {
		workerLaunchWriteFile(t, filepath.Join(dir, "config.toml"),
			"model_provider = \"amazon-bedrock-runtime\"\n[model_providers.amazon-bedrock-runtime.aws]\nprofile = \""+editedProfile+"\"")
		launch := workerLaunchValue[core.WorkerLaunchConfig](t)(CurrentWorkerLaunchConfig(&config, &state, id, &backend))
		if got := launch.Environment["AWS_PROFILE"]; got != "original" {
			t.Fatalf("AWS_PROFILE = %q after editing the profile to %q, want original", got, editedProfile)
		}
		if got := launch.Environment["AWS_CONFIG_FILE"]; !strings.HasSuffix(got, "/aws-config") {
			t.Fatalf("AWS_CONFIG_FILE = %q, want a path ending in /aws-config", got)
		}
	}
}

// The reviewer record holds the launch script generated when the review
// started. After a harness pin bump the worker must still start the current
// built-in launcher, not the saved one.
func TestReviewerLaunchRegeneratesASavedBuiltInScriptAfterAPinBump(t *testing.T) {
	const test = "TestReviewerLaunchRegeneratesASavedBuiltInScriptAfterAPinBump"
	const marker = "MJ_TEST_REVIEWER_LAUNCH_REGENERATES"
	// The launcher v2.76.0 generated for dsh-acp 0.8.0, byte for byte.
	shipped := string(workerLaunchReadFile(t, "testdata/tests/fixtures/dsh_acp_0_8_0_launch_v2_76_0.sh"))
	if _, ok := os.LookupEnv(marker); !ok {
		dir := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", test)).
			Env(marker, "1").
			IsolatedStore(dir).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	layout := core.CurrentDataLayout()
	config := core.DefaultConfig()
	config.Targets["podman"] = core.TargetTemplateLocalBare{}
	config.Profiles["dsh"] = core.NewHarnessProfile(core.HarnessKindDsh, filepath.Join(layout.Root(), "profile"))
	policy := core.ExecutionPolicyConfiguredApprovals
	currentCommand, currentArgs := core.FallbackLaunch(core.HarnessKindDsh, policy)
	if slices.Equal(currentArgs, []string{"-c", shipped}) {
		t.Fatal("the fixture must be an earlier release's script")
	}
	parentID := "11111111111111111111111111111111"
	childID := "22222222222222222222222222222222"
	parent := store.CheckpointTestSession(parentID)
	parent.LastProfile = "dsh"
	parent.HarnessKind = core.HarnessKindDsh
	workerLaunchMust(t, store.SaveSession(&parent))
	child := store.CheckpointTestSession(childID)
	child.LastProfile = "dsh"
	child.HarnessKind = core.HarnessKindDsh
	childWorkspace := filepath.Join(layout.Root(), "child-workspace")
	child.ProjectDirectory = &childWorkspace
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: layout.WorkerRoot(childID)}
	relation := core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ChildSessionID:   childID,
		ParentSessionID:  parentID,
		TaskName:         "review",
		ProfileID:        "dsh",
		WorkingDirectory: "",
		RequestKey:       "saved-reviewer",
		CreatedAt:        child.CreatedAt,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch: &core.ReviewerLaunchConfig{
			Role:                core.ReviewChildRoleReviewer,
			ProfileID:           "dsh",
			Harness:             core.HarnessKindDsh,
			BridgeCommand:       "sh",
			BridgeArgs:          []string{"-c", shipped},
			Environment:         map[string]string{},
			ExcludedEnvironment: []string{},
			ExecutionPolicy:     policy,
			Model:               nil,
			Effort:              nil,
			FastMode:            nil,
			Generation:          0,
			MCPServers:          []core.ReviewMcpServer{},
		},
		Model:            nil,
		Effort:           nil,
		InitialPrompt:    "review",
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     true,
		Orchestrator:     false,
		ResumeWithParent: false,
	}
	workerLaunchMust(t, store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{}, nil, nil, true))
	parent.State = core.SessionStateStopped
	workerLaunchMust(t, store.SaveLifecycleSession(&parent))
	state := workerLaunchValue[core.StateState](t)(store.LoadState())
	backend, _, err := WorkerPlacement(context.Background(), &config, &state, childID)
	workerLaunchMust(t, err)
	launch, _, _, err := SessionLaunchConfig(&config, &state, childID, &backend, workerstaging.LaunchHistoryStored{})
	workerLaunchMust(t, err)
	if launch.ReviewerLaunch == nil {
		t.Fatal("the launch lost its reviewer record")
	}
	if launch.BridgeCommand != currentCommand {
		t.Fatalf("bridge command = %q, want %q", launch.BridgeCommand, currentCommand)
	}
	if !slices.Equal(launch.BridgeArgs, currentArgs) {
		t.Fatalf("bridge args = %q, want %q", launch.BridgeArgs, currentArgs)
	}
	if !core.IsFallbackLaunch(core.HarnessKindDsh, policy, launch.BridgeCommand, launch.BridgeArgs) {
		t.Fatal("the launch is not the built-in fallback")
	}
}

func TestOwnedChildLaunchUsesItsCheckoutAndReportWithoutParentPlacement(t *testing.T) {
	const test = "TestOwnedChildLaunchUsesItsCheckoutAndReportWithoutParentPlacement"
	const marker = "MJ_TEST_OWNED_CHILD_LAUNCH"
	if _, ok := os.LookupEnv(marker); !ok {
		dir := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", test)).
			Env(marker, "1").
			IsolatedStore(dir).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	layout := core.CurrentDataLayout()
	config := core.DefaultConfig()
	config.Targets["podman"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(layout.Root(), "profile"))
	choice := core.SubagentChoice{Model: "test-model", Effort: nil}
	config.Review.Reviewers = []core.SubagentChoice{choice}
	parentID := "11111111111111111111111111111111"
	childID := "22222222222222222222222222222222"
	parent := store.CheckpointTestSession(parentID)
	parent.LastProfile = "missing-profile"
	workerLaunchMust(t, store.SaveSession(&parent))
	child := store.CheckpointTestSession(childID)
	oracleChoice := choice
	child.OracleChoice = &oracleChoice
	var review core.SessionReview = core.SessionReviewPush{Reviewers: nil}
	child.Review = &review
	child.Subagents = &core.SubagentPolicy{
		Mode:            core.SubagentPolicyMjolnir,
		Orchestrators:   false,
		Straightforward: nil,
		Subtle:          nil,
	}
	workspace := filepath.Join(layout.Root(), "child-workspace")
	child.ProjectDirectory = &workspace
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: layout.WorkerRoot(childID)}
	spawnModel := "codex-spawn-model"
	relation := core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ChildSessionID:   childID,
		ParentSessionID:  parentID,
		TaskName:         "isolated assignment",
		ProfileID:        "codex",
		WorkingDirectory: "relative-to-parent",
		RequestKey:       "owned-child-launch",
		CreatedAt:        child.CreatedAt,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		Model:            &spawnModel,
		Effort:           nil,
		InitialPrompt:    "inspect",
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     true,
		Orchestrator:     true,
		ResumeWithParent: false,
	}
	group := core.GeneratedPromptSubagentSpawnID(relation.Kind.StartupRequestKey(relation.RequestKey))
	var startup []store.StartupDelivery
	for _, step := range []struct {
		suffix string
		step   store.StartupStep
	}{
		{"model", store.StartupStepConfigure{Key: "model", Value: "codex-spawn-model", Optional: false}},
		{"effort", store.StartupStepConfigure{Key: "effort", Value: "high", Optional: false}},
		{"thought", store.StartupStepConfigure{Key: "thought_level", Value: "high", Optional: true}},
		{"approval", store.StartupStepConfigure{Key: "approval-policy", Value: "never", Optional: true}},
		{"prompt", store.StartupStepApiPrompt{Text: "inspect"}},
	} {
		stepJSON, err := core.SerdeJSON(step.step)
		workerLaunchMust(t, err)
		startup = append(startup, store.StartupDelivery{
			SessionID:       childID,
			CommandID:       store.StartupStepID(group, step.suffix),
			StepJSON:        string(stepJSON),
			Phase:           "pending",
			GroupID:         &group,
			AcceptedOrdinal: nil,
			Error:           nil,
		})
	}
	workerLaunchMust(t, store.RegisterSubagentWithStartup(&child, &relation, startup, nil, nil, true))
	parent.State = core.SessionStateStopped
	workerLaunchMust(t, store.SaveLifecycleSession(&parent))
	report := filepath.Join(workspace, ".mj/agents", childID)
	workerLaunchMust(t, store.RecordSubagentReportDir(childID, report))
	ownerKey := strings.Repeat("c", 64)
	workerLaunchMust(t, store.PinSessionMemoryKey(parentID, ownerKey))
	pinned, err := pinnedLegacyMemoryKey(&child, &parent)
	workerLaunchMust(t, err)
	if pinned == nil || *pinned != ownerKey {
		t.Fatalf("pinned legacy memory key = %v, want %q", pinned, ownerKey)
	}
	pinnedKey := strings.Repeat("a", 64)
	workerLaunchMust(t, store.PinSessionMemoryKey(childID, pinnedKey))
	state := workerLaunchValue[core.StateState](t)(store.LoadState())
	backend, _, err := WorkerPlacement(context.Background(), &config, &state, childID)
	workerLaunchMust(t, err)
	launch, memory, _, err := SessionLaunchConfig(&config, &state, childID, &backend, workerstaging.LaunchHistoryStored{})
	workerLaunchMust(t, err)
	if memory == nil || memory.ProjectKey != pinnedKey {
		t.Fatalf("project memory = %v, want the key %q", memory, pinnedKey)
	}
	if launch.Cwd != workspace {
		t.Fatalf("cwd = %q, want %q", launch.Cwd, workspace)
	}
	if got := launch.Environment[core.ChildReportDirEnv]; got != report {
		t.Fatalf("%s = %q, want %q", core.ChildReportDirEnv, got, report)
	}
	if !launch.Oracle {
		t.Fatal("the owning child has no oracle")
	}
	if !(launch.ReviewTools() && launch.ReviewGate() && launch.PreparesReview()) {
		t.Fatalf("review tools %v, gate %v, prepares %v",
			launch.ReviewTools(), launch.ReviewGate(), launch.PreparesReview())
	}
	if role, ok := launch.SubagentMCPRole(); !ok || role != core.SubagentMcpRoleOrchestrator {
		t.Fatalf("sub-agent MCP role = %q, %v; want orchestrator", role, ok)
	}
	saved, err := core.SerdeJSON(&launch)
	workerLaunchMust(t, err)
	var fields map[string]any
	workerLaunchMust(t, json.Unmarshal(saved, &fields))
	if _, ok := fields["owns_environment"]; ok {
		t.Fatalf("launch saved owns_environment: %s", saved)
	}
	var restored core.WorkerLaunchConfig
	workerLaunchMust(t, json.Unmarshal(saved, &restored))
	if !(restored.Oracle && restored.ReviewGate()) {
		t.Fatalf("restored oracle %v, review gate %v", restored.Oracle, restored.ReviewGate())
	}
	if restored.SubagentKind == nil || *restored.SubagentKind != core.SubagentKindWorker {
		t.Fatalf("restored sub-agent kind = %v, want worker", restored.SubagentKind)
	}
	state.Sessions.GetMut(childID).Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoWorkers: true}
	oracleOnly, _, _, err := SessionLaunchConfig(&config, &state, childID, &backend, workerstaging.LaunchHistoryStored{})
	workerLaunchMust(t, err)
	role, _ := oracleOnly.SubagentMCPRole()
	tools := role.ToolNames(oracleOnly.Oracle, false)
	if oracleOnly.Orchestrator || !slices.Contains(tools, "handback") || !slices.Contains(tools, "ask_oracle") || slices.Contains(tools, "spawn_worker") {
		t.Fatalf("owning child with only Oracle enabled got %v", tools)
	}
	state = workerLaunchValue[core.StateState](t)(store.LoadState())
	launch, _, _, err = SessionLaunchConfig(&config, &state, childID, &backend, workerstaging.LaunchHistoryStored{})
	workerLaunchMust(t, err)
	if launch.InitialModel == nil || *launch.InitialModel != "codex-spawn-model" {
		t.Fatalf("initial model = %v, want codex-spawn-model", launch.InitialModel)
	}
	started, err := workerstaging.PromptStarted(childID, workerstaging.LaunchHistoryStored{}, store.StartupStepID(group, "prompt"))
	workerLaunchMust(t, err)
	if started {
		t.Fatal("the assignment prompt has started")
	}
	originalCommands := slices.Clone(launch.InitialCommands)
	config.Profiles["same-service"] = config.Profiles["codex"]
	sameService := state
	sameService.Sessions.GetMut(childID).LastProfile = "same-service"
	sameLaunch, _, _, err := SessionLaunchConfig(&config, &sameService, childID, &backend, workerstaging.LaunchHistoryStored{})
	workerLaunchMust(t, err)
	if sameLaunch.InitialModel == nil || *sameLaunch.InitialModel != "codex-spawn-model" {
		t.Fatalf("same-service initial model = %v, want codex-spawn-model", sameLaunch.InitialModel)
	}
	if !reflect.DeepEqual(sameLaunch.InitialCommands, originalCommands) {
		t.Fatalf("same-service initial commands = %v, want %v", sameLaunch.InitialCommands, originalCommands)
	}

	deepseekHome := filepath.Join(layout.Root(), "deepseek-profile")
	workerLaunchMkdirAll(t, deepseekHome)
	workerLaunchWriteFile(t, filepath.Join(deepseekHome, "config.toml"), `model_provider = "deepseek"
[model_providers.deepseek]
base_url = "https://api.deepseek.com/v1"
env_key = "DEEPSEEK_API_KEY"
wire_api = "responses"
`)
	config.Profiles["deepseek"] = core.NewHarnessProfile(core.HarnessKindCodex, deepseekHome)
	continuity, err := config.NativeContinuity(core.HarnessKindCodex, "codex", "deepseek")
	workerLaunchMust(t, err)
	if continuity {
		t.Fatal("the DeepSeek profile continues the Codex profile's native sessions")
	}
	differentService := state
	differentService.Sessions.GetMut(childID).LastProfile = "deepseek"
	differentLaunch, _, _, err := SessionLaunchConfig(&config, &differentService, childID, &backend, workerstaging.LaunchHistoryStored{})
	workerLaunchMust(t, err)
	if differentLaunch.InitialModel != nil {
		t.Fatalf("different-service initial model = %q, want none", *differentLaunch.InitialModel)
	}
	var commands []core.RelayCommand
	for _, input := range differentLaunch.InitialCommands {
		commands = append(commands, input.Command)
	}
	wantCommands := []core.RelayCommand{
		core.RelayCommandSetConfig{Key: "approval-policy", Value: "never"},
		core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{
			Kind: acpschema.ContentBlockKindText,
			Text: &acpschema.TextContent{Text: "inspect"},
		}}},
	}
	if !reflect.DeepEqual(commands, wantCommands) {
		t.Fatalf("different-service commands = %#v, want %#v", commands, wantCommands)
	}

	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(layout.Root(), "claude"))
	moved := state
	movedChild := moved.Sessions.GetMut(childID)
	movedChild.LastProfile = "claude"
	movedChild.HarnessKind = core.HarnessKindClaude
	movedLaunch, _, _, err := SessionLaunchConfig(&config, &moved, childID, &backend, workerstaging.LaunchHistoryStored{})
	workerLaunchMust(t, err)
	if movedLaunch.InitialModel != nil {
		t.Fatalf("moved initial model = %q, want none", *movedLaunch.InitialModel)
	}
}

// windowsLaunchHost is a Windows host that answers the platform probe,
// accepts every command, and keeps the profile archive `tar.exe` would
// unpack (Rust's WindowsHost).
type windowsLaunchHost struct {
	core.CommandExecutorDefaults
	mu      sync.Mutex
	archive []byte
	launch  []byte
	peer    []byte
	notices []string
	// Called under mu, in command order.
	reply func(*core.CommandSpec) (core.CommandOutput, bool)
}

func (host *windowsLaunchHost) unpackProfile(t *testing.T) map[string]string {
	t.Helper()
	// The profile arrives as one archive, unpacked into the session's
	// profile home.
	if host.archive == nil {
		t.Fatal("a profile archive")
	}
	unpacked := map[string]string{}
	gz, err := gzip.NewReader(bytes.NewReader(host.archive))
	workerLaunchMust(t, err)
	defer gz.Close()
	entries := tar.NewReader(gz)
	for {
		header, err := entries.Next()
		if err == io.EOF {
			break
		}
		workerLaunchMust(t, err)
		body, err := io.ReadAll(entries)
		workerLaunchMust(t, err)
		unpacked[strings.TrimSuffix(strings.TrimPrefix(header.Name, "./"), "/")] = string(body)
	}
	return unpacked
}

// ownedWorkspace is the workspace the written peer metadata names, "" when it
// has none.
func (h *windowsLaunchHost) ownedWorkspace(t *testing.T) string {
	t.Helper()
	var peer core.WorkerPeerInfo
	workerLaunchMust(t, json.Unmarshal(h.peer, &peer))
	if peer.Workspace == nil {
		return ""
	}
	return *peer.Workspace
}

func (h *windowsLaunchHost) NotifyNotice(message l10n.Message) {
	h.notices = append(h.notices, message.English())
}

func (h *windowsLaunchHost) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if h.reply != nil {
		h.mu.Lock()
		output, ok := h.reply(command)
		h.mu.Unlock()
		if ok {
			return output, nil
		}
	}
	if command.Purpose == "inspect worker launch state" {
		return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
	}
	// The controller host's Keychain is not the fake target. Answer a login
	// read as an absent item (security's exit status 44) so staging takes the
	// no-login path instead of failing on whatever the machine running the
	// tests holds.
	if command.Program == "security" {
		return core.CommandOutput{Status: 44}, nil
	}
	line := ""
	if len(command.Args) > 0 {
		line = command.Args[len(command.Args)-1]
	}
	stdout := []byte{}
	if line == "echo %PROCESSOR_ARCHITECTURE%" {
		stdout = []byte("AMD64\r\n")
	}
	stderr := []byte{}
	if strings.Contains(line, "--hel-run") {
		stderr = []byte("hel-run-start\n\nhel-run-exit: 0\n")
	}
	return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: stderr}, nil
}

func (h *windowsLaunchHost) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	bytes, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	line := ""
	if len(command.Args) > 0 {
		line = command.Args[len(command.Args)-1]
	}
	// The profile is a tar; private configuration arrives through the worker.
	script := line
	h.mu.Lock()
	switch {
	case strings.Contains(script, "write-private-file") && strings.Contains(script, "launch.json"):
		h.launch = bytes
	case strings.Contains(script, "write-private-file") && strings.Contains(script, "peer.json"):
		h.peer = bytes
	case strings.Contains(script, `\System32\tar.exe" "-xzf" "-" "-C"`):
		// The profile, as a gzipped tar (a worker upload is `-C $up`).
		h.archive = bytes
	}
	h.mu.Unlock()
	return h.Execute(command)
}

func (h *windowsLaunchHost) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return h.Execute(command)
}

func (h *windowsLaunchHost) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return h.Execute(command)
}

func (h *windowsLaunchHost) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return h.Execute(command)
}

func (h *windowsLaunchHost) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return h.ExecuteWithStdin(command, input)
}

func (*windowsLaunchHost) CancellationRequestedWithoutDeadline() bool { return false }

func (*windowsLaunchHost) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

// A Windows worker binds no helper sockets, so a staged profile must not name
// the Claude mailbox hook and Windows launch integration grants. Kimi history
// registration remains gated until its live validation.
//
// Every harness is given the runtime's writable paths, with one below the home
// directory left for the worker to resolve there. A Codex profile's grants on
// this machine are left out, and the person is told.
func TestAWindowsSessionStagesMjolnirIntegrationsAndItsOwnPaths(t *testing.T) {
	const test = "TestAWindowsSessionStagesMjolnirIntegrationsAndItsOwnPaths"
	const marker = "MJ_TEST_WINDOWS_STAGING"
	if _, ok := os.LookupEnv(marker); !ok {
		dir := t.TempDir()
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", test)).
			Env(marker, "1").
			IsolatedStore(dir).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	ctx := context.Background()
	for index, kind := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindKimi, core.HarnessKindCodex} {
		dir := t.TempDir()
		profileHome := filepath.Join(dir, "profile")
		workerLaunchMkdirAll(t, profileHome)
		// The user's own settings and server list, which staging keeps.
		workerLaunchWriteFile(t, filepath.Join(profileHome, "settings.json"), `{"model":"mine"}`)
		workerLaunchWriteFile(t, filepath.Join(profileHome, "mcp.json"), `{"mcpServers":{"mine":{}}}`)
		if kind == core.HarnessKindCodex {
			workerLaunchWriteFile(t, filepath.Join(profileHome, "auth.json"), `{"OPENAI_API_KEY":"test-key"}`)
			workerLaunchWriteFile(t, filepath.Join(profileHome, "config.toml"),
				"model = \"mine\"\n[permissions.personal.filesystem]\n\"/home/user/cache\" = \"write\"\n")
		}
		config := core.DefaultConfig().WithLocalTargets()
		config.Profiles["agent"] = core.NewHarnessProfile(kind, profileHome)
		ssh := core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}
		template := core.TargetTemplateSshBare{
			SSH:             ssh,
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: ".local/share/hel/workspaces",
			WritablePaths:   []string{"~//cache/tool", `D:\data`},
		}
		config.Targets["winbox"] = template
		id := fmt.Sprintf("%02d666666666666666666666666666666", index)
		sshTarget := core.SshTargetFromSshConnection(&ssh)
		workspace := workerLaunchValue[string](t)(core.WorkspaceFor(&core.TargetsTargetTemplate{
			Kind:            core.TargetsTargetTemplateSshBare,
			SSH:             &sshTarget,
			WorkspacePrefix: ".local/share/hel/workspaces",
		}, id))
		session := store.CheckpointTestSession(id)
		// Memory seeding is exercised separately; this fixture has no store runner.
		session.NoProjectMemory = true
		session.LastProfile = "agent"
		session.HarnessKind = kind
		session.NativeSessionID = nil
		project := `C:\Users\dev\repo`
		session.ProjectDirectory = &project
		session.TargetTemplateID = "winbox"
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		session.TargetRuntime = &runtime
		session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: workspace, WorkerID: nil}
		workerLaunchMust(t, store.SaveSession(&session))
		state := workerLaunchValue[core.StateState](t)(store.LoadState())
		backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &sshTarget, Workspace: workspace}
		root := workerLaunchValue[string](t)(core.WorkerRoot(&backend, id))
		host := &windowsLaunchHost{}
		store.WorkerTestScope(ctx, id, func(ctx context.Context) struct{} {
			staged, err := PrepareWorkerFiles(ctx, &config, &state, id, &backend, root, host, workerstaging.LaunchHistoryStored{})
			workerLaunchMust(t, err)
			var settings core.WorkerLaunchConfig
			workerLaunchMust(t, json.Unmarshal(staged.Settings, &settings))
			if settings.SessionID != id {
				t.Fatalf("staged settings session = %q, want %q", settings.SessionID, id)
			}
			return struct{}{}
		})

		if got := host.ownedWorkspace(t); got != workspace {
			t.Fatalf("%v: the peer metadata names workspace %q, want %q", kind, got, workspace)
		}
		unpacked := host.unpackProfile(t)
		if kind == core.HarnessKindClaude {
			settings := unpacked["settings.json"]
			if !strings.Contains(settings, "mailbox-hook") || !strings.Contains(settings, "hel.exe") {
				t.Fatalf("Claude mailbox hook missing from staged settings: %s", settings)
			}
		}
		own := unpacked["mcp.json"]
		if kind == core.HarnessKindClaude {
			own = unpacked["settings.json"]
		}
		if kind == core.HarnessKindCodex {
			own = unpacked["config.toml"]
			if strings.Contains(own, "/home/user/cache") {
				t.Fatalf("the staged Codex config kept this machine's path: %s", own)
			}
			if len(host.notices) != 1 || !strings.Contains(host.notices[0], "/home/user/cache") {
				t.Fatalf("notices = %q, want one naming the omitted path", host.notices)
			}
		}
		if !strings.Contains(own, "mine") {
			t.Fatalf("%v lost the user's own settings: %q", kind, own)
		}
		// The launch file says the same, in Windows spelling.
		if host.launch == nil {
			t.Fatal("a launch file")
		}
		launchBody := host.launch
		launchPath := filepath.Join(dir, "launch.json")
		workerLaunchMust(t, os.WriteFile(launchPath, launchBody, 0o666))
		launch := workerLaunchValue[core.WorkerLaunchConfig](t)(core.WorkerLaunchConfigRead(launchPath))
		if !launch.AgentMailboxesEnabled || launch.ReviewerLaunch != nil {
			t.Fatalf("%v: mailboxes=%v reviewer=%v", kind, launch.AgentMailboxesEnabled, launch.ReviewerLaunch)
		}
		if launch.ProjectMemory != nil {
			t.Fatalf("%v: project memory", kind)
		}
		// The worker resolves the normal launch through the managed runtime.
		command, args := workerstaging.BridgeLaunch(kind, launch.ExecutionPolicy)
		if launch.BridgeCommand != command {
			t.Fatalf("%v: bridge command %q", kind, launch.BridgeCommand)
		}
		if !slices.Equal(launch.BridgeArgs, args) {
			t.Fatalf("%v: bridge args %q", kind, launch.BridgeArgs)
		}
		if launch.Environment[core.SessionMessageMCPEnv] != "1" {
			t.Fatal("message MCP grant missing")
		}
		if launch.Environment[core.SessionRawLaunchRecordEnv] != "1" {
			t.Fatal("raw launch baseline is not enabled")
		}
		if launch.HarnessRuntime != core.HarnessRuntimePolicyManaged {
			t.Fatalf("%v: harness runtime %v", kind, launch.HarnessRuntime)
		}
		if want := []string{`cache\tool`, `D:\data`}; !slices.Equal(launch.WritableDirectories, want) {
			t.Fatalf("%v: writable directories %q, want %q", kind, launch.WritableDirectories, want)
		}
		if launch.Cwd != `C:\Users\dev\repo` {
			t.Fatalf("%v: cwd %q", kind, launch.Cwd)
		}
		if want := `.local\share\hel\profiles\` + id; launch.HarnessHome != want {
			t.Fatalf("%v: harness home %q, want %q", kind, launch.HarnessHome, want)
		}
	}
}

func TestWindowsBorrowedChildCapturedLaunchUsesTargetDirectory(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_CAPTURED_CHILD"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const parentID, childID = "11111111111111111111111111111111", "22222222222222222222222222222222"
	ssh := core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}
	template := core.TargetTemplateSshBare{SSH: ssh, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	config := core.DefaultConfig()
	config.Targets["winbox"] = template
	profileHome := t.TempDir()
	workerLaunchWriteFile(t, filepath.Join(profileHome, "auth.json"), `{"OPENAI_API_KEY":"test-key"}`)
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
	target := core.SshTargetFromSshConnection(&ssh)
	workerID := childID
	workspace := "workspace/" + parentID
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &target, Workspace: workspace, WorkerID: &workerID}
	project := `C:\work\repo`
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	parent := store.CheckpointTestSession(parentID)
	parent.LastProfile, parent.HarnessKind = "codex", core.HarnessKindCodex
	parent.TargetTemplateID, parent.ProjectDirectory = "winbox", &project
	parent.TargetRuntime = &runtime
	parent.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: workspace}
	parent.NoProjectMemory = true
	workerLaunchMust(t, store.SaveSession(&parent))
	child := store.CheckpointTestSession(childID)
	child.LastProfile, child.HarnessKind = "codex", core.HarnessKindCodex
	child.TargetTemplateID, child.ProjectDirectory = "winbox", nil
	child.TargetRuntime = &runtime
	child.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: workspace, WorkerID: &workerID}
	child.NoProjectMemory = true
	relation := core.SubagentRecord{ChildSessionID: childID, ParentSessionID: parentID, TaskName: "test", ProfileID: "codex", WorkingDirectory: `C:\work\repo`, RequestKey: "cwd-test", CreatedAt: child.CreatedAt, Kind: core.SubagentKindWorker, InitialPrompt: "test"}
	workerLaunchMust(t, store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, false))
	state := workerLaunchValue[core.StateState](t)(store.LoadState())
	launch, _, _, err := sessionLaunchConfigWithSource(&config, &state, childID, backend, workerstaging.LaunchHistoryStored{}, nil, nil)
	workerLaunchMust(t, err)
	if launch.Cwd != `C:\work\repo` {
		t.Fatalf("captured child cwd = %q", launch.Cwd)
	}
	// The workspace is the parent's, so recovery must not take it for the
	// child's own.
	root := workerLaunchValue[string](t)(core.WorkerRoot(backend, childID))
	host := &windowsLaunchHost{}
	store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) struct{} {
		_, err := PrepareWorkerFiles(ctx, &config, &state, childID, backend, root, host, workerstaging.LaunchHistoryStored{})
		workerLaunchMust(t, err)
		return struct{}{}
	})
	if got := host.ownedWorkspace(t); got != "" {
		t.Fatalf("a sub-agent's peer metadata names its parent's workspace %q", got)
	}
}

func TestWindowsRefreshAndCandidateRequirePreparedSeedHelper(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_UNPREPARED_SEED"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const id = "66666666666666666666666666666666"
	ssh := core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}
	template := core.TargetTemplateSshBare{SSH: ssh, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	config := core.DefaultConfig()
	config.Targets["winbox"] = template
	profileHome := t.TempDir()
	workerLaunchWriteFile(t, filepath.Join(profileHome, "auth.json"), `{"OPENAI_API_KEY":"test-key"}`)
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
	target := core.SshTargetFromSshConnection(&ssh)
	workspace := "workspace/" + id
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &target, Workspace: workspace}
	root := workerLaunchValue[string](t)(core.WorkerRoot(backend, id))
	project := `C:\work\repo`
	session := store.CheckpointTestSession(id)
	session.LastProfile, session.HarnessKind = "codex", core.HarnessKindCodex
	session.TargetTemplateID, session.ProjectDirectory = "winbox", &project
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: workspace}
	session.NoProjectMemory = false
	workerLaunchMust(t, store.SaveSession(&session))
	state := workerLaunchValue[core.StateState](t)(store.LoadState())
	for _, preparation := range []workerstaging.WorkerFilePreparation{
		{Kind: workerstaging.WorkerFilePreparationRefreshProfile},
		{Kind: workerstaging.WorkerFilePreparationStageCandidate, OperationID: "move", ExpectedStoreID: "store", CandidateID: "candidate", WorkerProtocol: core.RelayProtocolVersion},
	} {
		host := &windowsLaunchHost{}
		store.WorkerTestScope(context.Background(), id, func(ctx context.Context) struct{} {
			_, _, err := StageWorkerFilesFor(ctx, &config, &state, id, backend, root, host, preparation, workerstaging.LaunchHistoryStored{}, nil)
			if !errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) {
				t.Fatalf("preparation %v: %v", preparation.Kind, err)
			}
			return struct{}{}
		})
		if host.archive != nil || host.launch != nil {
			t.Fatal("unprepared refresh transferred profile files")
		}
	}
}

func TestRefreshProfileMemorySeed(t *testing.T) {
	const marker = "MJ_TEST_REFRESH_SEED"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("mj_worker_launch::worker_launch::tests", t.Name())).
			Env(marker, "1").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	workerLaunchMkdirAll(t, source)
	workerLaunchWriteFile(t, filepath.Join(source, "auth.json"), `{"OPENAI_API_KEY":"test-key"}`)
	config := core.DefaultConfig().WithLocalTargets()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, source)
	id := "55555555555555555555555555555555"
	root := filepath.Join(dir, id)
	workerLaunchMkdirAll(t, root)
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	session := store.CheckpointTestSession(id)
	session.LastProfile = "codex"
	session.HarnessKind = core.HarnessKindCodex
	session.NativeSessionID = nil
	session.ProjectDirectory = &dir
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	session.TargetTemplateID = "localhost"
	workerLaunchMust(t, store.SaveSession(&session))
	stage := func(kind workerstaging.WorkerFilePreparationKind) {
		t.Helper()
		state := workerLaunchValue[core.StateState](t)(store.LoadState())
		store.WorkerTestScope(context.Background(), id, func(ctx context.Context) struct{} {
			preparation := workerstaging.WorkerFilePreparation{Kind: kind, CheckMemoryReplica: true}
			_, _, err := StageWorkerFilesFor(ctx, &config, &state, id, &backend, root, core.ProcessExecutor{}, preparation, workerstaging.LaunchHistoryStored{}, nil)
			workerLaunchMust(t, err)
			return struct{}{}
		})
	}
	// Publish the previous launch and ownership using the initial install path.
	stage(workerstaging.WorkerFilePreparationInstall)
	settings := workerLaunchValue[string](t)(core.CurrentLocalWorkerSettingsPath(root))
	originalSettings := string(workerLaunchReadFile(t, settings))
	memory := workerLaunchValue[core.WorkerLaunchConfig](t)(core.WorkerLaunchConfigRead(settings)).ProjectMemory
	seed := core.ProjectMemorySeedRoot(memory.BaselineRoot)
	workerLaunchMust(t, os.RemoveAll(seed))
	canonical := workerstaging.CanonicalMemoryRoot(memory.ProjectKey)
	current := workerLaunchValue[core.CanonicalMemory](t)(core.ReadCanonicalState(canonical))
	tree := core.ProjectMemorySnapshot{Files: map[string]string{"/MEMORY.md": "current"}}
	_, err := core.CommitCanonical(canonical, &current, id, &tree, nil)
	workerLaunchMust(t, err)
	workerLaunchMkdirAll(t, memory.BaselineRoot)
	record := filepath.Join(memory.BaselineRoot, ".hel-memory-record.json")
	data := workerLaunchValue[[]byte](t)(json.Marshal(map[string]any{"base": tree, "base_version": tree.Version()}))
	for _, scenario := range []string{
		"intact", "missing record", "corrupt record", "wrong version", "stale base",
		"missing replica", "changed replica", "corrupt replica", "stale seed",
		"different project", "different root", "profile swap",
	} {
		workerLaunchWriteFile(t, settings, originalSettings)
		workerLaunchMust(t, os.RemoveAll(seed))
		workerLaunchMust(t, core.RenderMemoryTree(memory.Root, &tree, false))
		workerLaunchWriteFile(t, record, string(data))
		switch scenario {
		case "missing record":
			workerLaunchMust(t, os.Remove(record))
		case "corrupt record":
			workerLaunchWriteFile(t, record, "{")
		case "wrong version":
			workerLaunchWriteFile(t, record, strings.Replace(string(data), string(tree.Version()), "stale", 1))
		case "stale base":
			workerLaunchWriteFile(t, record, strings.Replace(string(data), "current", "old", 1))
			workerLaunchWriteFile(t, filepath.Join(memory.Root, "MEMORY.md"), "old")
		case "different project", "different root":
			previous := workerLaunchValue[core.WorkerLaunchConfig](t)(core.WorkerLaunchConfigRead(settings))
			if scenario == "different project" {
				previous.ProjectMemory.ProjectKey += "-other"
			} else {
				previous.ProjectMemory.Root += "-other"
			}
			workerLaunchMust(t, previous.Write(settings))
		case "missing replica":
			workerLaunchMust(t, os.RemoveAll(memory.Root))
		case "changed replica":
			workerLaunchWriteFile(t, filepath.Join(memory.Root, "MEMORY.md"), "different")
		case "corrupt replica":
			workerLaunchWriteFile(t, filepath.Join(memory.Root, "MEMORY.md"), "\xff")
		case "stale seed":
			workerLaunchMkdirAll(t, seed)
			workerLaunchWriteFile(t, filepath.Join(seed, "MEMORY.md"), "stale")
		case "profile swap":
			config.Profiles["other"] = config.Profiles["codex"]
			session.LastProfile = "other"
			workerLaunchMust(t, store.SaveSession(&session))
		}
		stage(workerstaging.WorkerFilePreparationRefreshProfile)
		if scenario == "intact" {
			if _, err := os.Lstat(seed); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("intact refresh should omit seed, lstat returned %v", err)
			}
		} else if got := string(workerLaunchReadFile(t, filepath.Join(seed, "MEMORY.md"))); got != "current" {
			t.Errorf("%s: seed = %q", scenario, got)
		}
	}
}
