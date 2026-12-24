//go:build unix

package core

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
)

// childGuardVariable marks the guard process of spawnChildUntilOwnerExits: a
// copy of this program that never reaches main, as spawnDetached's
// intermediate is.
const childGuardVariable = "MJ_GO_CHILD_GUARD"

func init() {
	if os.Getenv(childGuardVariable) == "1" {
		runChildGuard()
	}
}

// runChildGuard is the guard: it waits until its input closes, which means
// that the owner ended the command or died, and kills the group it leads.
func runChildGuard() {
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = syscall.Kill(-os.Getpid(), syscall.SIGKILL)
	// Only a guard that leads no group gets here.
	os.Exit(1)
}

// childJob owns the process group of a command that has a guard. It is nil for
// a command that leads its own group, which a ProcessGroupGuard owns instead.
type childJob struct {
	guard *exec.Cmd
	// lifeline is the only write end of the guard's input.
	lifeline *os.File
}

// ownedGroup is the process group that the caller must kill for a command
// with process ID pid: its own, or none when the guard leads the group.
func (j *childJob) ownedGroup(pid int) int {
	if j == nil {
		return pid
	}
	return 0
}

// close kills the guard's group and reaps the guard. The guard is not reaped
// before, so its process ID cannot name another group yet.
func (j *childJob) close() {
	if j == nil || j.guard == nil {
		return
	}
	killProcessGroup(j.guard.Process.Pid)
	_ = j.lifeline.Close()
	_ = j.guard.Wait()
	j.guard = nil
}

// spawnChildUntilOwnerExits starts command in the process group of a guard
// that kills the group once this process is gone.
//
// This process holds the only write end of the guard's input, so the input
// closes however this process ends. A command that is being started when this
// process dies is covered too: the forked child holds a copy of the write end
// until it execs, and it joins the group before that.
//
// The guard's arguments name command's working directory, so the process list
// shows that the directory is in use until the group is killed.
func spawnChildUntilOwnerExits(command *exec.Cmd) (*childJob, error) {
	input, lifeline, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create the guard's input: %w", err)
	}
	guard := exec.Command(spawnDetachedProgram())
	guard.Args = []string{"mj-child-guard", command.Dir}
	// Nothing of command's environment, which can hold credentials.
	guard.Env = []string{childGuardVariable + "=1"}
	guard.Stdin = input
	prepareOwnedGroup(guard)
	err = SpawnChild(guard)
	_ = input.Close()
	if err != nil {
		_ = lifeline.Close()
		return nil, fmt.Errorf("start the subprocess guard: %w", err)
	}
	job := &childJob{guard: guard, lifeline: lifeline}
	prepareOwnedGroup(command)
	command.SysProcAttr.Pgid = guard.Process.Pid
	if err := SpawnChild(command); err != nil {
		job.close()
		return nil, err
	}
	return job, nil
}
