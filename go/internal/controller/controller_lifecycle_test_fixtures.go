// Port of mj-controller/src/controller/lifecycle/test_fixtures.rs.

// Fixtures shared by the lifecycle tests here and in mj-daemon, which reaches
// them through the `test-support` feature.

package controller

import (
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// An executor whose commands succeed or fail with the statuses a test queued:
// each command takes the last queued status, and 0 once none is left.
//
// Changed from the generated declaration: it embeds
// `core.CommandExecutorDefaults` and its methods take the types of
// `core.CommandExecutor`, so it implements that interface.
type DeferredCleanupExecutor struct {
	core.CommandExecutorDefaults
	Statuses async.Mutex[[]int32]
}

// Rust: `CommandExecutor::pause_deadline`.
func (d *DeferredCleanupExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (d *DeferredCleanupExecutor) CancellationRequestedWithoutDeadline() bool {
	return d.CancellationRequested()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (d *DeferredCleanupExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return d.Execute(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (d *DeferredCleanupExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return d.ExecuteWithStdin(command, input)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup`.
func (d *DeferredCleanupExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return d.Execute(command)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup_with_timeout`.
func (d *DeferredCleanupExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return d.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::execute`.
func (d *DeferredCleanupExecutor) Execute(_ *core.CommandSpec) (core.CommandOutput, error) {
	var status int32
	d.Statuses.With(func(statuses *[]int32) {
		if last := len(*statuses) - 1; last >= 0 {
			status = (*statuses)[last]
			*statuses = (*statuses)[:last]
		}
	})
	output := core.CommandOutput{Status: int(status), Stdout: []byte{}, Stderr: []byte{}}
	if status != 0 {
		output.Stderr = []byte("cleanup failed")
	}
	return output, nil
}

func StoppedPodmanCleanupController(sessionID string) Controller {
	containerID, err := core.ResourceName(sessionID)
	fixturePanic(err)
	volume := fmt.Sprintf("%s-workspace", containerID)
	session := store.CheckpointTestSession(sessionID)
	session.TargetTemplateID = "podman"
	session.State = core.SessionStateStopped
	session.Target = core.TargetLocatorLocalPodman{
		BorrowedFrom:     nil,
		ContainerID:      containerID,
		WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: volume},
	}
	config := core.DefaultConfig()
	config.ReplaceBundle(session.BundleID, store.LocalBundle("/project"))
	if config.Targets == nil {
		config.Targets = map[string]core.TargetTemplate{}
	}
	config.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			Image:            "test:latest",
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(sessionID, sessionID)
	state.Sessions.Insert(sessionID, session)
	return Controller{Config: config, State: state}
}

const IsolatedStoreChild = "MJ_LIFECYCLE_ISOLATED_STORE_CHILD"

// Resource fixtures publish the same durable ownership as real provisioning.
func PersistControllerFixture(controller *Controller) {
	for _, session := range controller.State.Sessions.All() {
		fixturePanic(store.SaveSession(session))
	}
	state, err := store.LoadState()
	fixturePanic(err)
	controller.State.EnvironmentOwners = state.EnvironmentOwners
}

// Run `test` alone in a child with its own store; true in that child.
// `module_path` is the calling test module's `module_path`.
func InIsolatedStoreAt(t testing.TB, modulePath string, test string) bool {
	t.Helper()
	if _, ok := os.LookupEnv(IsolatedStoreChild); ok {
		return true
	}
	directory, err := os.MkdirTemp("", "mj-lifecycle-isolated-store-")
	fixturePanic(err)
	defer os.RemoveAll(directory) //nolint:errcheck // a test fixture: the isolated child has exited, and the directory is under the system temporary directory
	targets.NewIsolatedTest(targets.TestName(modulePath, test)).
		Env(IsolatedStoreChild, "1").
		IsolatedStore(directory).
		Run(t)
	return false
}
