package controller

import (
	"bytes"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// fenceFixtureExecutor models the target fence while leaving other commands to
// the real test executor. The published bytes are the worker's boot snapshot.
type fenceFixtureExecutor struct {
	core.CommandExecutor
	fence    *wakeTarget
	settings []byte
	occupied bool
}

func newFenceFixtureExecutor(t *testing.T, executor core.CommandExecutor) *fenceFixtureExecutor {
	return &fenceFixtureExecutor{CommandExecutor: executor, fence: &wakeTarget{t: t}}
}

func (e *fenceFixtureExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if slices.Contains(command.Args, "build-id") || slices.Contains(command.Args, "read-launch") {
		return e.fence.Execute(command)
	}
	if slices.Contains(command.Args, "revoke-launch") {
		if e.occupied {
			return core.CommandOutput{Stdout: []byte(worker.LaunchOccupied)}, nil
		}
		var result worker.LaunchResult
		e.fence.launch.With(func(record *worker.LaunchRecord) {
			arg := func(name string) string {
				i := slices.Index(command.Args, name)
				if i < 0 || i+1 >= len(command.Args) {
					return ""
				}
				return command.Args[i+1]
			}
			if strconv.FormatUint(record.Revision, 10) != arg("--expected-revision") || string(record.State) != arg("--expected-state") || record.OperationID != arg("--operation-id") {
				result = worker.LaunchUnexpectedRevision
				return
			}
			switch record.State {
			case worker.LaunchPending:
				record.State = worker.LaunchRevoked
				result = worker.LaunchDidRevoke
			case worker.LaunchAccepted:
				result = worker.LaunchAlreadyAccepted
			default:
				result = worker.LaunchAlreadyRevoked
			}
			record.Revision++
		})
		return core.CommandOutput{Stdout: []byte(result)}, nil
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
	}
	return output, err
}
