// Go-only support for the part A tests of
// mj-controller/src/controller/lifecycle/tests.rs.
//
// Rust declares a `struct RecordingExecutor` and its `impl CommandExecutor`
// inside several test bodies. Go cannot put methods on a function-local type,
// so each of those becomes a package-level type named after its test. Each one
// embeds `ctlTestExecutor` for the five forwarding methods Rust writes out and
// sets the function that plays `execute`.

package controller

import (
	"context"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// lifecycleAIgnoredOnWindows is `#[cfg_attr(windows, ignore = "<reason>")]`.
func lifecycleAIgnoredOnWindows(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skipf("Rust: #[cfg_attr(windows, ignore = %q)]", reason)
	}
}

// lifecycleARequireUnix is `#[cfg(unix)]` on a test.
func lifecycleARequireUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Rust: #[cfg(unix)]")
	}
}

// lifecycleAScope is `worker_test_scope(id, || ...)` for a body that returns a
// value and a failure.
func lifecycleAScope[T any](t *testing.T, id string, work func(ctx context.Context) (T, error)) (T, error) {
	t.Helper()
	type outcome struct {
		value T
		err   error
	}
	result := store.WorkerTestScope(t.Context(), id, func(ctx context.Context) outcome {
		value, err := work(ctx)
		return outcome{value, err}
	})
	return result.value, result.err
}

// lifecycleAController is the `Controller { config, state: State { sessions:
// [(id, session)], ..State::default() } }` the tests build around one session.
func lifecycleAController(config core.Config, session core.SessionRecord) Controller {
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	return Controller{Config: config, State: state}
}

// lifecycleALocalBareConfig is `Config::default()` with `TargetTemplate::LocalBare`
// inserted under `targetID`.
func lifecycleALocalBareConfig(targetID string) core.Config {
	config := core.DefaultConfig()
	config.Targets[targetID] = core.TargetTemplateLocalBare{}
	return config
}

// lifecycleAStageIs is `command.stage == Some(kind)` for the stages without
// fields.
func lifecycleAStageIs(command *core.CommandSpec, kind core.ProvisionStageKind) bool {
	return command.Stage != nil && *command.Stage == (core.ProvisionStage{Kind: kind})
}

// lifecycleAArg is `command.args[index]`, which fails the test where Rust
// panics on an index out of bounds.
func lifecycleAArg(t *testing.T, command *core.CommandSpec, index int) string {
	t.Helper()
	if index >= len(command.Args) {
		t.Fatalf("index out of bounds: the len is %d but the index is %d: %q", len(command.Args), index, command.Args)
	}
	return command.Args[index]
}

// lifecycleAAnyArgContains is `command.args.iter().any(|arg| arg.contains(needle))`.
func lifecycleAAnyArgContains(command *core.CommandSpec, needle string) bool {
	return slices.ContainsFunc(command.Args, func(argument string) bool { return strings.Contains(argument, needle) })
}

// A `RecordingExecutor` that answers every command with success and records
// the commands in order.
//
// Rust: `RecordingExecutor` of `target_cleanup_persists_destroying_and_rechecks_the_installed_archive`.
type targetCleanupRecordingExecutor struct {
	ctlTestExecutor
	commands async.Mutex[[]core.CommandSpec]
}

func newTargetCleanupRecordingExecutor() *targetCleanupRecordingExecutor {
	executor := &targetCleanupRecordingExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.commands.With(func(recorded *[]core.CommandSpec) { *recorded = append(*recorded, command.Clone()) })
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	return executor
}

// recorded is `executor.commands.lock().unwrap().clone()`.
func (e *targetCleanupRecordingExecutor) recorded() []core.CommandSpec {
	commands := []core.CommandSpec{}
	e.commands.With(func(recorded *[]core.CommandSpec) { commands = append(commands, *recorded...) })
	return commands
}

// Rust: `RecordingExecutor` of `podman_close_persists_stopped_before_deferred_storage_cleanup`.
type podmanCloseRecordingExecutor struct {
	ctlTestExecutor
	commands async.Mutex[[]core.CommandSpec]
}

func newPodmanCloseRecordingExecutor() *podmanCloseRecordingExecutor {
	executor := &podmanCloseRecordingExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.commands.With(func(recorded *[]core.CommandSpec) { *recorded = append(*recorded, command.Clone()) })
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	return executor
}

// recorded is `executor.commands.lock().unwrap().clone()`.
func (e *podmanCloseRecordingExecutor) recorded() []core.CommandSpec {
	commands := []core.CommandSpec{}
	e.commands.With(func(recorded *[]core.CommandSpec) { commands = append(commands, *recorded...) })
	return commands
}

// Rust: `RecordingExecutor` of `force_stop_without_a_recovery_archive_does_not_touch_the_target`.
// It counts the commands it is asked to run.
type forceStopRecordingExecutor struct {
	ctlTestExecutor
	calls async.Mutex[int]
}

func newForceStopRecordingExecutor() *forceStopRecordingExecutor {
	executor := &forceStopRecordingExecutor{}
	executor.execute = func(*core.CommandSpec) (core.CommandOutput, error) {
		executor.calls.With(func(calls *int) { *calls++ })
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	return executor
}

// Rust: `RecordingExecutor` of `destroying_retry_blocks_cleanup_when_the_archive_gate_changed`.
// It counts the commands it is asked to run.
type destroyingRetryRecordingExecutor struct {
	ctlTestExecutor
	calls async.Mutex[int]
}

func newDestroyingRetryRecordingExecutor() *destroyingRetryRecordingExecutor {
	executor := &destroyingRetryRecordingExecutor{}
	executor.execute = func(*core.CommandSpec) (core.CommandOutput, error) {
		executor.calls.With(func(calls *int) { *calls++ })
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	return executor
}

// Rust: `AlreadyRemovedExecutor` of
// `destroying_retry_finalizes_when_apple_container_is_confirmed_absent`. It
// records every command and answers the container removal as if the container
// were gone already.
type appleAbsentAlreadyRemovedExecutor struct {
	ctlTestExecutor
	commands async.Mutex[[]core.CommandSpec]
}

func newAppleAbsentAlreadyRemovedExecutor() *appleAbsentAlreadyRemovedExecutor {
	executor := &appleAbsentAlreadyRemovedExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.commands.With(func(recorded *[]core.CommandSpec) { *recorded = append(*recorded, command.Clone()) })
		if command.Program == "sh" && len(command.Args) > 1 && strings.Contains(command.Args[1], "container rm --force") {
			return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte("container not found")}, nil
		}
		return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	return executor
}

// recorded is `executor.commands.lock().unwrap().clone()`.
func (e *appleAbsentAlreadyRemovedExecutor) recorded() []core.CommandSpec {
	commands := []core.CommandSpec{}
	e.commands.With(func(recorded *[]core.CommandSpec) { commands = append(commands, *recorded...) })
	return commands
}

// lifecycleAExists is `path.exists()`.
func lifecycleAExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// lifecycleAIsDir is `path.is_dir()`.
func lifecycleAIsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// lifecycleAIsFile is `path.is_file()`.
func lifecycleAIsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
