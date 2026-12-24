// Port of the `cfg(unix)` parts of
// mj-worker/src/worker_runtime/unix/supervisor.rs: the ACP supervisor owns
// the bridge's process group.

//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// RunACPSupervisor owns the ACP bridge's process group. The daemon
// communicates only with this supervisor; if the daemon is killed, stdin
// reaches EOF and the complete bridge process tree is terminated and reaped.
func RunACPSupervisor(ctx context.Context, spec AcpSupervisorSpec) error {
	// This hidden subcommand exclusively owns its stdio.
	return runACPSupervisorWithStreams(ctx, spec, os.Stdin, os.Stdout)
}

// startSupervisedBridge launches the bridge in its own process group, under
// the leases the spec names, in the account's login environment.
func startSupervisedBridge(ctx context.Context, spec *AcpSupervisorSpec) (*supervisedBridge, error) {
	var leases []func()
	release := func() {
		for _, drop := range slices.Backward(leases) {
			drop()
		}
	}
	if spec.HarnessLease != nil {
		lease, err := harnessinstall.AcquireSupervisorLease(*spec.HarnessLease)
		if err != nil {
			release()
			return nil, err
		}
		leases = append(leases, lease.Drop)
	}
	if spec.NodeLease != nil {
		lease, err := harnessinstall.AcquireSupervisorLease(*spec.NodeLease)
		if err != nil {
			release()
			return nil, err
		}
		leases = append(leases, lease.Drop)
	}
	inherited, err := resolveLoginEnvironment(ctx)
	if err != nil {
		release()
		return nil, err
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
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdinRead, childStdin, err := os.Pipe()
	if err != nil {
		release()
		return nil, fmt.Errorf("launch supervised ACP bridge %s: %w", spec.Command, err)
	}
	childStdout, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdinRead.Close()
		_ = childStdin.Close()
		release()
		return nil, fmt.Errorf("launch supervised ACP bridge %s: %w", spec.Command, err)
	}
	command.Stdin, command.Stdout = stdinRead, stdoutWrite
	err = core.SpawnChildInDirectory(ctx, command)
	_ = stdinRead.Close()
	_ = stdoutWrite.Close()
	if err != nil {
		_ = childStdin.Close()
		_ = childStdout.Close()
		release()
		return nil, fmt.Errorf("launch supervised ACP bridge %s: %w", spec.Command, err)
	}
	pid := command.Process.Pid
	group := core.NewProcessGroupGuard(pid)
	return &supervisedBridge{
		command:             command,
		stdin:               childStdin,
		stdout:              childStdout,
		requestGracefulStop: func() { core.TerminateProcessGroup(pid, syscall.SIGTERM) },
		forceTerminate:      func() { core.TerminateProcessGroup(pid, syscall.SIGKILL) },
		waitTreeGone:        func() error { return waitForBridgeGroupExit(pid) },
		reapsAfterForce:     true,
		release: func() {
			group.Close()
			release()
		},
	}, nil
}

// waitForBridgeGroupExit: SIGKILL delivery is asynchronous. Only a vanished
// group acknowledges that the retired bridge can no longer write into its
// staged home.
func waitForBridgeGroupExit(pid int) error {
	// The leader already had its grace period; this wait covers remaining
	// KILLs.
	deadline := time.Now().Add(bridgeCleanupWait)
	for {
		for {
			// The negative pid selects only the bridge group we own. Its
			// leader was already awaited; only adopted descendants remain.
			// Never reap unrelated children or steal another wait owner.
			reaped, err := syscall.Wait4(-pid, nil, syscall.WNOHANG, nil)
			if err == nil && reaped > 0 {
				continue
			}
			if err != nil && !errors.Is(err, syscall.ECHILD) && !errors.Is(err, syscall.EINTR) {
				return fmt.Errorf("reap retired ACP bridge descendants: %w", err)
			}
			break
		}
		// Signal zero probes existence without changing the owned group.
		if err := syscall.Kill(-pid, 0); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EINTR) {
				return fmt.Errorf("probe retired ACP bridge process group: %w", err)
			}
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("ACP bridge process group %d did not terminate", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// LeadProcessGroup makes this process lead its own session, so session
// teardown can stop the whole worker tree with a single process-group
// signal. Failing means the process already leads its group, which is the
// state we wanted.
//
// Only the real daemon entry point may call this: it detaches the caller
// from its controlling terminal.
func LeadProcessGroup() {
	_, _ = syscall.Setsid()
}
