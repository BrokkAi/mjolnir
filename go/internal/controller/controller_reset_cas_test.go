package controller

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type changedResetExecutor struct {
	core.ProcessExecutor
	reads, resets int
	resetArgs     []string
}

func (e *changedResetExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	for _, arg := range command.Args {
		switch arg {
		case "read-launch":
			e.reads++
			if e.reads == 1 {
				return core.CommandOutput{Stdout: []byte(`{"revision":1,"state":"cutover"}`)}, nil
			}
			return core.CommandOutput{Stdout: []byte(`{"revision":2,"state":"pending"}`)}, nil
		case "reset-root":
			e.resets++
			e.resetArgs = append([]string(nil), command.Args...)
			return core.CommandOutput{Stdout: []byte("unexpected-revision")}, nil
		}
	}
	return e.ProcessExecutor.Execute(command)
}

func TestRestoreResetRereadsChangedLaunchWithoutRetry(t *testing.T) {
	root := t.TempDir()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	executor := &changedResetExecutor{}
	err := resetWorkerRoot(locator, "session", root, workerRootResetFreshTarget{}, executor)
	if err == nil || !strings.Contains(err.Error(), "revision 1 (cutover) to 2 (pending)") {
		t.Fatalf("reset error: %v", err)
	}
	if executor.reads != 2 || executor.resets != 1 {
		t.Fatalf("reads=%d resets=%d", executor.reads, executor.resets)
	}
	args := strings.Join(executor.resetArgs, " ")
	if !strings.Contains(args, "--expected-revision 1") || !strings.Contains(args, "--expected-state cutover") {
		t.Fatalf("reset arguments: %s", args)
	}
}
