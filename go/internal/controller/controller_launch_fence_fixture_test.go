package controller

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// fenceFixtureExecutor models the target fence while leaving other commands to
// the real test executor. The published bytes are the worker's boot snapshot.
type fenceFixtureExecutor struct {
	core.CommandExecutor
	fence        *wakeTarget
	settings     []byte
	occupied     bool
	publishFiles bool
}

func newFenceFixtureExecutor(t *testing.T, executor core.CommandExecutor) *fenceFixtureExecutor {
	return &fenceFixtureExecutor{CommandExecutor: executor, fence: &wakeTarget{t: t}}
}

func (e *fenceFixtureExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if slices.Contains(command.Args, "finish-cutover") {
		return core.CommandOutput{Stdout: []byte(worker.LaunchPublished)}, nil
	}
	if command.Purpose == "read worker launch state" {
		synthetic := core.NewCommandSpec("hel", []string{"read-launch"})
		return e.fence.Execute(&synthetic)
	}
	if slices.Contains(command.Args, "build-id") || slices.Contains(command.Args, "read-launch") {
		return e.fence.Execute(command)
	}
	if slices.Contains(command.Args, "revoke-launch") {
		if e.occupied {
			return core.CommandOutput{Stdout: []byte(worker.LaunchOccupied)}, nil
		}
		return e.fence.Execute(command)
	}
	if command.Purpose == "start detached Mjolnir worker" {
		e.fence.launch.With(func(record *worker.LaunchRecord) {
			args := strings.Join(command.Args, " ")
			for _, part := range []string{"--launch-id", record.OperationID, "--launch-revision", strconv.FormatUint(record.Revision, 10), record.BootInputs} {
				if part == "" || !strings.Contains(args, part) {
					e.fence.t.Errorf("fenced start missing %q: %s", part, args)
				}
			}
		})
	}
	return e.CommandExecutor.Execute(command)
}

func (e *fenceFixtureExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if !slices.Contains(command.Args, "publish-launch") {
		return e.CommandExecutor.ExecuteWithStdin(command, input)
	}
	data, err := io.ReadAll(input)
	if err != nil {
		return core.CommandOutput{}, err
	}
	output, err := e.fence.ExecuteWithStdin(command, bytes.NewReader(data))
	if err == nil && string(output.Stdout) == "published" {
		e.settings = data
		if e.publishFiles {
			i := slices.Index(command.Args, "--root")
			if i < 0 || i+1 >= len(command.Args) {
				return core.CommandOutput{}, fmt.Errorf("missing launch root")
			}
			root := command.Args[i+1]
			if err := os.WriteFile(filepath.Join(root, core.FencedWorkerSettingsFile), data, 0600); err != nil {
				return core.CommandOutput{}, err
			}
		}
	}
	return output, err
}

// requireDetachedWorkerStarted waits for the marker a fake worker writes when
// it runs. A local worker is started with `nohup ... &`, so the start command
// returns before the worker has run, and these fixtures' relays answer without
// it.
func requireDetachedWorkerStarted(t *testing.T, marker string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		_, err := os.Stat(marker)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worker was not started again: %v", err)
		}
	}
}
