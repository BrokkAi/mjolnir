//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A probe must not outlive the daemon that started it, however the daemon
// ends. The harness answers nothing, ignores the end of its input and has a
// child of its own, so only the worker can end it.
// Hard-won: #2194: a daemon crash left the discovery worker and its harness running.
func TestDiscoveryEndsWhenTheProcessThatStartedItIsKilled(t *testing.T) {
	root := t.TempDir()
	kind := core.HarnessKindKimi
	environment := map[string]string{"XDG_CACHE_HOME": filepath.Join(root, "cache")}
	cache, err := core.ManagedHarnessCacheRoot(environment)
	if err != nil {
		t.Fatal(err)
	}
	selected := core.Pin(kind)
	install := core.ManagedHarnessInstallDir(cache, kind)
	pids := filepath.Join(root, "harness.pids")
	entrypoint := filepath.Join(install, selected.Entrypoint)
	home, cwd := filepath.Join(root, "profile"), filepath.Join(root, "workspace")
	for _, directory := range []string{filepath.Dir(entrypoint), home, cwd} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	installExecutable(t, entrypoint, hangingScript(pids))
	writeJSON(t, filepath.Join(install, core.ManifestFile), core.ManagedHarnessManifestForInstall(kind, selected.InstallID))
	if err := os.WriteFile(filepath.Join(install, core.LeaseFile), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(root, "probe.json")
	writeJSON(t, spec, core.ProfileProbeSpec{
		Harness: kind, ProfileHome: home, Environment: environment, Cwd: cwd,
		HarnessRuntime: core.LocalHarnessRuntime(),
	})

	owner := startOwner(t, root, pids, discoveryOwnerVariable+"="+spec)
	// The discovery worker is the supervisor's parent.
	started := owner.started(t)
	owner.killAndExpectGone(t, map[string]int{
		"supervisor": started[0], "harness": started[1], "harness child": started[2],
		"discovery worker": parentPid(t, started[0]),
	})
}

// A harness preparation must not outlive the daemon that started it, on either
// path, and its private configuration must not outlive the preparation. The
// Node.js it checks first never answers and has a child of its own, so only the
// worker can end it.
func TestPreparationEndsWhenTheProcessThatStartedItIsKilled(t *testing.T) {
	for _, path := range []string{preparationForUpgrade, preparationInstalled} {
		t.Run(path, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "prepared-session")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			installed := filepath.Join(root, "hel")
			if err := os.Symlink(workerExecutable, installed); err != nil {
				t.Fatal(err)
			}
			pids := filepath.Join(root, "node.pids")
			tools := filepath.Join(root, "bin")
			for _, name := range []string{"node", "npm", "npx"} {
				installExecutable(t, filepath.Join(tools, name), hangingScript(pids))
			}
			launch := core.WorkerLaunchConfig{
				InitialCommands: []core.InitialWorkerCommand{},
				Subagents:       core.SubagentPolicy{Mode: core.SubagentPolicyNative},
				ReviewTrigger:   core.ReviewTriggerOff,
				SessionID:       filepath.Base(root),
				Harness:         core.HarnessKindCodex,
				BridgeCommand:   "ignored",
				BridgeArgs:      []string{},
				HarnessRuntime:  core.HarnessRuntimePolicyManaged,
				HarnessHome:     filepath.Join(root, "profile"),
				TargetEnvironment: map[string]string{
					"XDG_CACHE_HOME": filepath.Join(root, "cache"),
					"PATH":           tools + ":/usr/bin:/bin",
				},
				Environment:           map[string]string{},
				ExcludedEnvironment:   []string{},
				Cwd:                   root,
				AdditionalDirectories: []string{},
				ExecutionPolicy:       core.ExecutionPolicyConfiguredApprovals,
				ClaudePermissionMode:  core.ClaudePermissionModeAuto,
			}
			if err := launch.Write(filepath.Join(root, "launch.json")); err != nil {
				t.Fatal(err)
			}

			owner := startOwner(t, root, pids, preparationOwnerVariable+"="+root, path)
			started := owner.started(t)
			// Everything between the owner and node must end, whatever
			// helpers run in between: the outermost process removes the
			// private configuration.
			processes := map[string]int{"node": started[1], "node child": started[2]}
			for pid := started[0]; pid != owner.command.Process.Pid; pid = parentPid(t, pid) {
				if pid <= 1 {
					t.Fatalf("node does not descend from the owner: %v", processes)
				}
				processes[fmt.Sprintf("ancestor %d of node", len(processes)-1)] = pid
			}
			configs := func() []string {
				found, err := filepath.Glob(filepath.Join(root, "harness-config.*"))
				if err != nil {
					t.Fatal(err)
				}
				return found
			}
			if path == preparationInstalled {
				if len(configs()) != 1 {
					t.Fatalf("the running preparation has no configuration of its own: %q", configs())
				}
			}
			owner.killAndExpectGone(t, processes)
			if left := configs(); len(left) != 0 {
				t.Fatalf("the preparation left its configuration behind: %q", left)
			}
		})
	}
}

// hangingScript is a program that writes its parent's, its own and its
// child's process IDs to pids, then answers nothing.
func hangingScript(pids string) []byte {
	return fmt.Appendf(nil, "#!/bin/sh\nsleep 300 &\necho \"$PPID $$ $!\" > '%[1]s.new'\nmv '%[1]s.new' '%[1]s'\nwait\n", pids)
}

func parentPid(t *testing.T, pid int) int {
	t.Helper()
	parent, err := strconv.Atoi(token(run(t, exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)))))
	if err != nil {
		t.Fatal(err)
	}
	return parent
}

// workOwner is this test binary in the daemon's place: the process that
// starts a worker command and is then killed.
type workOwner struct {
	command *exec.Cmd
	child   *reapedChild
	log     string
	pids    string
}

// startOwner runs this test binary as the owner environment selects. pids is
// where the hangingScript its work reaches reports itself.
func startOwner(t *testing.T, root, pids, environment string, arguments ...string) *workOwner {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(root, "owner.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	command := exec.Command(self, append([]string{workerExecutable}, arguments...)...)
	command.Env = append(os.Environ(), environment, "MJ_DATA_DIR="+t.TempDir())
	command.Stderr = log
	return &workOwner{command: command, child: startReaped(t, command), log: log.Name(), pids: pids}
}

// started waits for the hangingScript and returns the IDs it reports.
func (o *workOwner) started(t *testing.T) []int {
	t.Helper()
	deadline := time.Now().Add(ioTimeout)
	for {
		if _, err := os.Stat(o.pids); err == nil {
			break
		}
		select {
		case <-o.child.done:
			log, _ := os.ReadFile(o.log)
			t.Fatalf("the work ended before it was running: %v: %s", o.child.err, log)
		case <-time.After(10 * time.Millisecond):
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the work never started")
		}
	}
	text, err := os.ReadFile(o.pids)
	if err != nil {
		t.Fatal(err)
	}
	var started []int
	for _, field := range strings.Fields(string(text)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		started = append(started, pid)
	}
	return started
}

// killAndExpectGone kills the owner and waits until every named process,
// each running before the kill, has ended.
func (o *workOwner) killAndExpectGone(t *testing.T, processes map[string]int) {
	t.Helper()
	t.Cleanup(func() {
		for _, pid := range processes {
			if process, err := os.FindProcess(pid); err == nil {
				_ = process.Kill()
			}
		}
	})
	for name, pid := range processes {
		if !client.ProcessIsAlive(uint32(pid)) {
			t.Fatalf("%s %d is not running before the kill", name, pid)
		}
	}
	if err := o.command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-o.child.done
	deadline := time.Now().Add(ioTimeout)
	for name, pid := range processes {
		for client.ProcessIsAlive(uint32(pid)) {
			if !time.Now().Before(deadline) {
				t.Fatalf("%s %d outlived the process that started it: %v", name, pid, processes)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
