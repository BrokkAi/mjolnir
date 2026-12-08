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
