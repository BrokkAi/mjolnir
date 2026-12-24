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
	script := fmt.Sprintf("#!/bin/sh\nsleep 300 &\necho \"$PPID $$ $!\" > '%[1]s.new'\nmv '%[1]s.new' '%[1]s'\nwait\n", pids)
	installExecutable(t, entrypoint, []byte(script))
	writeJSON(t, filepath.Join(install, core.ManifestFile), core.ManagedHarnessManifestForInstall(kind, selected.InstallID))
	if err := os.WriteFile(filepath.Join(install, core.LeaseFile), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(root, "probe.json")
	writeJSON(t, spec, core.ProfileProbeSpec{
		Harness: kind, ProfileHome: home, Environment: environment, Cwd: cwd,
		HarnessRuntime: core.LocalHarnessRuntime(),
	})

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ownerLog, err := os.Create(filepath.Join(root, "owner.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer ownerLog.Close() //nolint:errcheck // the test only reads it back by name
	owner := exec.Command(self, workerExecutable)
	owner.Env = append(os.Environ(), discoveryOwnerVariable+"="+spec)
	owner.Stderr = ownerLog
	child := startReaped(t, owner)

	deadline := time.Now().Add(ioTimeout)
	for {
		if _, err := os.Stat(pids); err == nil {
			break
		}
		select {
		case <-child.done:
			log, _ := os.ReadFile(ownerLog.Name())
			t.Fatalf("the probe ended before its harness started: %v: %s", child.err, log)
		case <-time.After(10 * time.Millisecond):
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the harness never started")
		}
	}
	text, err := os.ReadFile(pids)
	if err != nil {
		t.Fatal(err)
	}
	// The discovery worker is the supervisor's parent.
	names := []string{"supervisor", "harness", "harness child", "discovery worker"}
	fields := strings.Fields(string(text))
	parent := run(t, exec.Command("ps", "-o", "ppid=", "-p", fields[0]))
	processes := map[string]int{}
	for index, field := range append(fields, token(parent)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			t.Fatal(err)
		}
		processes[names[index]] = pid
	}
	t.Cleanup(func() {
		for _, pid := range processes {
			if process, err := os.FindProcess(pid); err == nil {
				_ = process.Kill()
			}
		}
	})
	for name, pid := range processes {
		if gone(t, pid) {
			t.Fatalf("%s %d is not running before the kill", name, pid)
		}
	}

	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-child.done
	deadline = time.Now().Add(ioTimeout)
	for name, pid := range processes {
		for !gone(t, pid) {
			if !time.Now().Before(deadline) {
				t.Fatalf("%s %d outlived the process that started the probe: %v", name, pid, processes)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
