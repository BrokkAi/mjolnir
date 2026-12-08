// Port of the `cfg(windows)` parts of
// mj-worker/src/worker_runtime/unix/supervisor.rs: the ACP supervisor owns
// the bridge's job object instead of a process group.

//go:build windows

package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RunACPSupervisor owns the ACP bridge's job. The daemon communicates only
// with this supervisor; if the daemon is killed, stdin reaches EOF and the
// complete bridge process tree is terminated and reaped.
func RunACPSupervisor(ctx context.Context, spec AcpSupervisorSpec) error {
	// This hidden subcommand exclusively owns its stdio. The bridge's output
	// is written straight to it, so the bounded drain is the flush.
	_, err := runACPSupervisorWithStreamsOutcome(ctx, spec, os.Stdin, os.Stdout)
	return err
}

// startSupervisedBridge launches the bridge inside a kill-on-close job, in
// this process's own environment.
func startSupervisedBridge(_ context.Context, spec *AcpSupervisorSpec) (*supervisedBridge, error) {
	inherited := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, found := strings.Cut(entry, "=")
		if found && name != "" {
			inherited[name] = value
		}
	}
	environment := supervisorEnvironment(spec, inherited)
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		removeEnvKey(environment, name)
	}
	command := exec.Command(spec.Command, spec.Args...)
	command.Env = make([]string, 0, len(environment))
	for name, value := range environment {
		command.Env = append(command.Env, name+"="+value)
	}
	command.Dir = spec.Cwd
	command.Stderr = os.Stderr
	stdinRead, childStdin, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("launch supervised ACP bridge %s: %w", spec.Command, err)
	}
	childStdout, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = childStdin.Close()
		return nil, fmt.Errorf("launch supervised ACP bridge %s: %w", spec.Command, err)
	}
	command.Stdin, command.Stdout = stdinRead, stdoutWrite
	job, err := core.SpawnChildInJob(command)
	_ = stdinRead.Close()
	_ = stdoutWrite.Close()
	if err != nil {
		_ = childStdin.Close()
		_ = childStdout.Close()
		return nil, fmt.Errorf("launch supervised ACP bridge %s: %w", spec.Command, err)
	}
	return &supervisedBridge{
		command: command,
		stdin:   childStdin,
		stdout:  childStdout,
		// Windows has no graceful stop signal for a tree; the job is
		// terminated once.
		requestGracefulStop: func() {},
		forceTerminate:      func() {},
		waitTreeGone: func() error {
			return job.TerminateAndWait(1, bridgeCleanupWait)
		},
		reapsAfterForce: false,
		release:         job.Close,
	}, nil
}

// LeadProcessGroup does nothing: Windows has no process groups to lead.
func LeadProcessGroup() {}
