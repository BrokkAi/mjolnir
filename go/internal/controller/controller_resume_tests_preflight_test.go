// Port of the repository-source preflight tests of
// mj-controller/src/controller/resume/tests.rs.

package controller

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// preflightIsolatedRestoreSource is `isolated_restore_source_test` of the
// Rust tests: the test runs alone in a child with its own store and the
// parent returns once the child passed.
func preflightIsolatedRestoreSource(t *testing.T) bool {
	t.Helper()
	const child = "MJ_RESTORE_SOURCE_ISOLATED_TEST"
	if _, ok := os.LookupEnv(child); ok {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
		Env(child, "1").
		IsolatedStore(t.TempDir()))
	return false
}

const preflightSessionID = "0123456789abcdef0123456789abcdef"

func preflightController(config core.Config, sessions ...core.SessionRecord) *Controller {
	state := core.NewStateState()
	for _, session := range sessions {
		state.Sessions.Insert(session.ID, session)
		state.EnvironmentOwners.Insert(session.ID, session.ID)
	}
	return &Controller{State: state, Config: config}
}

func preflightReady(t *testing.T, preflight core.ResumeRepositorySourcePreflight) core.ResumeRepositorySourceReceipt {
	t.Helper()
	ready, ok := preflight.(core.ResumeRepositorySourcePreflightReady)
	if !ok {
		t.Fatalf("preflight = %#v, want ready", preflight)
	}
	return ready.Value
}

func TestRawInPlacePreflightDoesNotRequireItsSyntheticBundle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rust: #[cfg(unix)]")
	}
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	skipWhenUnported(t, func() {
		directory := t.TempDir()
		session := store.CheckpointTestSession(preflightSessionID)
		checkpointMetadata := WriteCheckpointGateArchive(directory, preflightSessionID, 3)
		session.Checkpoint = &checkpointMetadata
		session.BundleID = "remote-project-a66373eef659f856"
		session.TargetTemplateID = "localhost"
		projectDirectory := "/mnt/optane/bifrost-fird"
		session.ProjectDirectory = &projectDirectory
		config := core.DefaultConfig()
		config.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
		// The raw checkout is still usable even though its synthetic
		// grouping bundle has disappeared from the config.
		config.Bundles = map[string]core.ProjectBundle{}
		controller := preflightController(config, session)

		preflight, err := controller.PreflightResumeRepositorySources(
			context.Background(),
			preflightSessionID,
			"localhost",
			&RefusingExecutor{Value: "raw in-place preflight"},
		)
		requireNoError(t, err)
		ready, ok := preflight.(core.ResumeRepositorySourcePreflightReady)
		if !ok {
			t.Fatal("raw in-place resume unexpectedly needs a repository replacement")
		}
		if !controller.repositorySourceReceiptIsCurrent(preflightSessionID, &ready.Value, nil) {
			t.Fatal("the receipt is not current")
		}
	})
}

func TestNetworkResumeIgnoresHostHistoryButAnExplicitRawMoveChecksIt(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	skipWhenUnported(t, func() {
		directory := t.TempDir()
		repository := CommittedRepository(t)
		session := store.CheckpointTestSession(preflightSessionID)
		session.State = core.SessionStateStopped
		checkpointMetadata := WriteNetworkCheckpointArchive(directory, preflightSessionID, 0)
		session.Checkpoint = &checkpointMetadata
		config := ResumeCompatibilityConfig()
		config.Bundles["project"] = store.LocalBundle(repository)
		controller := preflightController(config, session)
		ctx := context.Background()

		preflight, err := controller.PreflightResumeRepositorySources(ctx, preflightSessionID, "podman", core.ProcessExecutor{})
		requireNoError(t, err)
		preflightReady(t, preflight)

		preflight, err = controller.PreflightResumeRepositorySources(ctx, preflightSessionID, "local-bare", core.ProcessExecutor{})
		requireNoError(t, err)
		moved, ok := preflight.(core.ResumeRepositorySourcePreflightRepositoryMoved)
		if !ok {
			t.Fatal("moving into a host checkout must detect its missing archive base")
		}
		if want := strings.Repeat("a", 40); moved.Value.MissingCommit != want {
			t.Fatalf("missing commit = %q, want %q", moved.Value.MissingCommit, want)
		}
		if _, err := os.Stat(filepath.Join(repository, ".mj", "worktrees")); err == nil {
			t.Fatal("the preflight created a managed worktree")
		}

		// Hard-won: 055d8a772 review: a stale locator hid source confirmation.
		missingTarget := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "check for Mjolnir session container" {
				return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte{}}, nil
			}
			return core.ProcessExecutor{}.Execute(command)
		}}
		row := controller.State.Sessions.GetMut(preflightSessionID)
		row.State = core.SessionStateError
		container, err := core.ResourceName(preflightSessionID)
		requireNoError(t, err)
		row.Target = core.TargetLocatorLocalPodman{ContainerID: container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		preflight, err = controller.PreflightResumeRepositorySourcesWithToken(preflightSessionID, "local-bare", nil, missingTarget)
		requireNoError(t, err)
		if _, ok := preflight.(core.ResumeRepositorySourcePreflightRepositoryMoved); !ok {
			t.Fatalf("preflight = %#v, want repository moved", preflight)
		}
	})
}

func preflightMetadata(repository core.ProjectRepository, head string) core.RepositoryMetadata {
	branch := "main"
	return core.RepositoryMetadata{
		OriginDelta:            nil,
		ReviewBaselineRef:      nil,
		ReviewRefsMetadataOnly: false,
		SavedRefs:              nil,
		StashStack:             nil,
		GitOperation:           nil,
		PushURLs:               nil,
		RemoteWorkspace:        false,
		PlainDirectory:         false,
		ID:                     repository.ID,
		RelativeDestination:    repository.Destination,
		CheckoutSubdirectory:   nil,
		Origin:                 repository.SourceLabel(),
		BaseCommit:             "",
		HeadCommit:             head,
		Branch:                 &branch,
	}
}

func TestRepositoryPreflightChecksIndependentSourcesConcurrentlyAndReceiptsAreScoped(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	skipWhenUnported(t, func() {
		barrier := newTestBarrier(2)
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "check checkpoint base commit" {
				barrier.wait()
			}
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		}}

		directory := t.TempDir()
		checkpointMetadata := WriteCheckpointGateArchive(directory, preflightSessionID, 3)
		var repositories []core.ProjectRepository
		for _, id := range []string{"one", "two"} {
			local := "/origin/" + id
			repositories = append(repositories, core.ProjectRepository{
				ID:          id,
				Github:      nil,
				Local:       &local,
				Destination: id,
				GitRef:      nil,
			})
		}
		session := store.CheckpointTestSession(preflightSessionID)
		session.Checkpoint = &checkpointMetadata
		config := core.DefaultConfig()
		config.Bundles = map[string]core.ProjectBundle{
			session.BundleID: {PrimaryRepo: "one", Repositories: slices.Clone(repositories)},
		}
		controller := preflightController(config, session)
		verified := resumeRepositoryBundles{
			checkpointSHA256: restoreSourceIdReceiptKey(restoreSourceIdLegacyArchive{
				sha256:    checkpointMetadata.Sha256,
				createdAt: checkpointMetadata.CreatedAt,
			}),
		}
		for _, repository := range repositories {
			head := strings.Repeat("b", 40)
			if repository.ID == "one" {
				head = strings.Repeat("a", 40)
			}
			verified.repositories = append(verified.repositories, checkpoint.CheckpointRepositoryBundle{
				Metadata:        preflightMetadata(repository, head),
				CommittedBundle: []byte{},
			})
		}

		preflight, err := controller.preflightVerifiedRepositorySources(preflightSessionID, verified, nil, false, nil, executor)
		requireNoError(t, err)
		receipt, ok := preflight.(core.ResumeRepositorySourcePreflightReady)
		if !ok {
			t.Fatal("expected repository source receipt")
		}
		if !controller.repositorySourceReceiptIsCurrent(preflightSessionID, &receipt.Value, nil) {
			t.Fatal("the receipt is not current")
		}

		for id, bundle := range controller.Config.Bundles {
			different := "/different-origin"
			bundle.Repositories[0].Local = &different
			controller.Config.Bundles[id] = bundle
			break
		}
		if controller.repositorySourceReceiptIsCurrent(preflightSessionID, &receipt.Value, nil) {
			t.Fatal("a receipt for another source is current")
		}
	})
}

// A command executor that records every command it is given and succeeds.
type preflightRecordingExecutor struct {
	ctlTestExecutor
	mu       sync.Mutex
	commands []core.CommandSpec
}

func newPreflightRecordingExecutor() *preflightRecordingExecutor {
	recorder := &preflightRecordingExecutor{}
	recorder.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		recorder.commands = append(recorder.commands, *command)
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	return recorder
}

func TestRepositoryPreflightChecksDeclaredBoundaryWithoutImportingDeltaBundle(t *testing.T) {
	skipWhenUnported(t, func() {
		prerequisite := strings.Repeat("a", 40)
		head := strings.Repeat("b", 40)
		branch := "main"
		archived := checkpoint.CheckpointRepositoryBundle{
			Metadata: core.RepositoryMetadata{
				ID:                  "project",
				RelativeDestination: "project",
				Origin:              "https://github.com/archived/should-not-be-contacted.git",
				BaseCommit:          prerequisite,
				HeadCommit:          head,
				Branch:              &branch,
			},
			CommittedBundle: []byte("# v2 git bundle\n-" + prerequisite + " base\n" + head + " HEAD\n\nPACKnot-read"),
		}
		github := "configured/project"
		configured := core.ProjectRepository{ID: "project", Github: &github, Destination: "project"}
		executor := newPreflightRecordingExecutor()

		token := "secret-token"
		missing, found, err := checkpointSourceMissingCommit(&configured, nil, &archived, executor, &token)
		requireNoError(t, err)
		if found {
			t.Fatalf("missing commit = %q, want none", missing)
		}

		commands := executor.commands
		if len(commands) != 2 {
			t.Fatalf("commands: %v", commands)
		}
		purposes := []string{commands[0].Purpose, commands[1].Purpose}
		if !slices.Equal(purposes, []string{"initialize repository source preflight", "check checkpoint base commit"}) {
			t.Fatalf("purposes = %v", purposes)
		}
		sourceCheck := commands[1]
		// Ask real Git which helper answers under the check's own configuration.
		// A host that rewrites github.com to a mirror makes Git ask about the
		// mirror; the token must reach only GitHub, and the host's helper must
		// still answer for the mirror.
		directory := t.TempDir()
		config := filepath.Join(directory, ".gitconfig")
		requireNoError(t, os.WriteFile(config, []byte("[credential]\n\thelper = \"!f() { echo username=host; echo password=host-helper; }; f\"\n"), 0o666))
		var configArguments []string
		for _, argument := range sourceCheck.Args {
			if argument == "-C" {
				break
			}
			configArguments = append(configArguments, argument)
		}
		fill := func(host string) string {
			command := core.NewCommandSpec("git", append(slices.Clone(configArguments), "credential", "fill"))
			command = command.WithSensitiveStdin([]byte("protocol=https\nhost=" + host + "\n\n"))
			command.ClearEnv = true
			if command.Env == nil {
				command.Env = map[string]string{}
			}
			for name, value := range sourceCheck.Env {
				command.Env[name] = value
			}
			command.Env["PATH"] = os.Getenv("PATH")
			command.Env["HOME"] = directory
			command.Env["GIT_CONFIG_GLOBAL"] = config
			command.Env["GIT_CONFIG_NOSYSTEM"] = "1"
			output, err := core.ProcessExecutor{}.Execute(&command)
			requireNoError(t, err)
			if output.Status != 0 {
				t.Fatalf("status %d: %s", output.Status, output.Stderr)
			}
			return string(output.Stdout)
		}
		// Hard-won: #1460: the base-commit check handed the GitHub token to any host Git asked about.
		githubFill := fill("github.com")
		if !strings.Contains(githubFill, "password=secret-token\n") {
			t.Fatal(githubFill)
		}
		mirror := fill("mirror.example")
		if !strings.Contains(mirror, "password=host-helper\n") {
			t.Fatal(mirror)
		}
		if strings.Contains(mirror, "secret-token") {
			t.Fatal(mirror)
		}
		if got := sourceCheck.Env["GIT_NO_LAZY_FETCH"]; got != "1" {
			t.Fatalf("GIT_NO_LAZY_FETCH = %q", got)
		}
		if got := sourceCheck.Env["GIT_TERMINAL_PROMPT"]; got != "0" {
			t.Fatalf("GIT_TERMINAL_PROMPT = %q", got)
		}
		if sourceCheck.Args[len(sourceCheck.Args)-1] != prerequisite {
			t.Fatalf("last argument = %q, want %q", sourceCheck.Args[len(sourceCheck.Args)-1], prerequisite)
		}
		for _, argument := range sourceCheck.Args {
			if strings.Contains(argument, "archived") {
				t.Fatalf("the check names the archived origin: %q", argument)
			}
		}
	})
}

func TestRepositoryPreflightDistinguishesTheOriginalSourceFromAReusedName(t *testing.T) {
	skipWhenUnported(t, func() {
		git := func(repository string, arguments ...string) {
			t.Helper()
			output, err := checkpoint.SystemGit{}.Run(repository, &checkpoint.GitCommand{Arguments: arguments})
			requireNoError(t, err)
			if output.Status != 0 {
				t.Fatalf("git %v: %s", arguments, output.Stderr)
			}
		}
		directory := t.TempDir()
		origin := filepath.Join(directory, "original")
		requireNoError(t, os.Mkdir(origin, 0o777))
		git(origin, "init", "-q", "-b", "main")
		git(origin, "config", "user.name", "Hel Test")
		git(origin, "config", "user.email", "hel@example.test")
		git(origin, "commit", "--allow-empty", "-qm", "base")
		source := filepath.Join(directory, "source")
		git(directory, "clone", "-q", origin, "source")
		git(source, "config", "user.name", "Hel Test")
		git(source, "config", "user.email", "hel@example.test")
		git(source, "commit", "--allow-empty", "-qm", "session")
		snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, source, &checkpoint.GitCollectionSpec{
			ID:                  "project",
			RelativeDestination: "project",
			History:             checkpoint.GitHistoryModeSessionDelta{},
			OriginOverride:      nil,
		})
		requireNoError(t, err)
		configured := core.ProjectRepository{ID: "project", Local: &origin, Destination: "project"}
		archived := checkpoint.CheckpointRepositoryBundle{
			Metadata:        snapshot.Metadata,
			CommittedBundle: snapshot.CommittedBundle,
		}
		missing, found, err := checkpointSourceMissingCommit(&configured, nil, &archived, core.ProcessExecutor{}, nil)
		requireNoError(t, err)
		if found {
			t.Fatalf("missing commit = %q, want none", missing)
		}

		replacement := filepath.Join(directory, "replacement")
		requireNoError(t, os.Mkdir(replacement, 0o777))
		git(replacement, "init", "-q", "-b", "main")
		git(replacement, "config", "user.name", "Hel Test")
		git(replacement, "config", "user.email", "hel@example.test")
		git(replacement, "commit", "--allow-empty", "-qm", "different history")
		configured.Local = &replacement
		_, found, err = checkpointSourceMissingCommit(&configured, nil, &archived, core.ProcessExecutor{}, nil)
		requireNoError(t, err)
		if !found {
			t.Fatal("a reused name must report the missing commit")
		}
	})
}
