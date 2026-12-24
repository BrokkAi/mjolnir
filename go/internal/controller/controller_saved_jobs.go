package controller

import (
	"context"
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// PrepareWindowsHelper puts this build's helper on the session's Windows host,
// where checks such as HasSavedClaudeJobs run it. It can upload the helper, so
// never call it while holding a worker permit or upgrade admission. Other
// targets need no helper.
func (c *Controller) PrepareWindowsHelper(ctx context.Context, id string, executor core.CommandExecutor) error {
	backend, _, err := c.workerPlacement(ctx, id)
	if err != nil {
		return err
	}
	if workerstaging.WindowsHost(&backend) == nil {
		return nil
	}
	return workerstaging.PrepareWindowsCleanupWorker(ctx, executor, &backend)
}

// HasSavedClaudeJobs checks in the harness's working directory, including
// when the target is a remote container. Only a confirmed absence permits
// parking. Never interpret the contents of Claude's schedule. A Windows host
// without this build's helper is targets.ErrWindowsHelperUnavailable: callers
// can hold a worker permit, so it is not uploaded here.
func (c *Controller) HasSavedClaudeJobs(ctx context.Context, id string, executor core.CommandExecutor) (bool, error) {
	backend, _, err := c.workerPlacement(ctx, id)
	if err != nil {
		return false, err
	}
	launch, err := c.currentWorkerLaunchConfig(id, &backend)
	if err != nil {
		return false, err
	}
	var output core.CommandOutput
	if host, windows := targets.WindowsTargetOf(&backend); windows {
		if host.Local() {
			return worker.HasSavedClaudeJobs(launch.Cwd)
		}
		output, err = workerstaging.ControlWorker{}.RunWindowsStoreOperation(executor, &backend, []string{"windows-probe", "--root", core.TextForSSH(core.SshHostOsWindows, launch.Cwd), "--mode", "claude-jobs"})
	} else {
		const probe = `cd "$1" || exit 2
if [ -e .claude ] || [ -L .claude ]; then
 cd .claude || exit 2
 if [ -e scheduled_tasks.json ] || [ -L scheduled_tasks.json ]; then echo present; exit; fi
fi
[ -r . ] && [ -x . ] || exit 2
echo absent`
		command, buildErr := core.CommandOnLocator(core.SshTrafficClassControl, &backend, id, []string{"sh", "-c", probe, "sh", launch.Cwd}, "check saved Claude jobs")
		if buildErr != nil {
			return false, buildErr
		}
		output, err = executor.Execute(&command)
	}
	if err != nil {
		return false, err
	}
	if output.Status == 0 {
		switch strings.TrimSpace(string(output.Stdout)) {
		case "present":
			return true, nil
		case "absent":
			return false, nil
		}
	}
	return false, fmt.Errorf("could not check Claude schedule (status %d): %s", output.Status, output.Stderr)
}
