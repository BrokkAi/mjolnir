//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A launch that claims the root, records its refusal and releases the root
// while the probe runs is reported by that probe. The root's `hel` is the
// current build behind a wrapper that runs the whole launch the first time
// the probe asks which command it serves, which is after the probe has
// started and before it learns whether the lock is free. The launch keeps
// the lock protocol: it writes its records only while it holds the lock.
func TestProbingAWorkerThatStartsAndExitsDuringTheProbeReportsItsExit(t *testing.T) {
	for name, launch := range map[string]string{
		"with a launch ID":    `"launch_id":"a",`,
		"without a launch ID": "",
	} {
		t.Run(name, func(t *testing.T) {
			scratch := t.TempDir()
			root := filepath.Join(scratch, stopTestSession)
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			const claim = `
import fcntl, os, sys
root, launch = sys.argv[1], sys.argv[2]
lock = open(os.path.join(root, "worker.lock"), "r+")
fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
for name, body in ((sys.argv[3], '{%s"step":"checkout-quiescence","steps":[{"step":"start"},{"step":"checkout-quiescence"}],"pid":1,"process_birth":"x"}'),
                   (sys.argv[4], '{%s"reason":"refused to quiesce","refusal":"refused"}')):
    path = os.path.join(root, name)
    with open(path + ".new", "w") as f:
        f.write(body % launch)
    os.rename(path + ".new", path)
fcntl.flock(lock, fcntl.LOCK_UN)
`
			marker := filepath.Join(scratch, "launched")
			wrapper := fmt.Sprintf("#!/bin/sh\nif [ \"$3\" = --help ] && [ ! -e %[1]s ]; then\n"+
				"    : > %[1]s\n    python3 -c %[2]s %[3]s %[4]s %[5]s %[6]s || exit 99\nfi\nexec %[7]s \"$@\"\n",
				core.PosixQuote(marker), core.PosixQuote(claim), core.PosixQuote(root), core.PosixQuote(launch),
				core.PosixQuote(core.WorkerStartupFile), core.PosixQuote(core.WorkerExitFile), core.PosixQuote(workerExecutable))
			installExecutable(t, filepath.Join(root, "hel"), []byte(wrapper))
			locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}

			probe, err := workerstaging.ProbeWorker(core.ProcessExecutor{}, &locator, stopTestSession, root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("the launch never ran: %v", err)
			}
			if probe.Alive() || probe.Exit == nil || probe.Exit.Refusal == nil || *probe.Exit.Refusal != "refused" {
				t.Fatalf("want the launch's refusal and no live worker; got %v", probe)
			}
			if step, ok := probe.Step(); !ok || step != "checkout-quiescence" {
				t.Fatalf("want the launch's startup record; got %v", probe)
			}
		})
	}
}

// While a worker holds the root's lock, the probe reports it alive with its
// pid and its startup progress, and an exit record it is still writing is no
// record yet.
func TestProbingAStartingWorkerReportsItsProgress(t *testing.T) {
	root := filepath.Join(t.TempDir(), stopTestSession)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	holder := cooperativeLockHolder(t, root)
	cleanup(t, []int{holder.Process.Pid}, nil)
	waitFor(t, filepath.Join(root, "ready"))
	writeJSON(t, filepath.Join(root, core.WorkerStartupFile), map[string]any{
		"pid": holder.Process.Pid, "process_birth": processBirth(t, holder.Process.Pid),
		"step": "serving", "steps": []map[string]string{{"step": "bind-socket"}, {"step": "serving"}},
	})
	if err := os.WriteFile(filepath.Join(root, core.WorkerExitFile), []byte(`{"reason":"half wri`), 0o600); err != nil {
		t.Fatal(err)
	}
	installHel(t, root, workerExecutable)
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}

	probe, err := workerstaging.ProbeWorker(core.ProcessExecutor{}, &locator, stopTestSession, root)
	if err != nil {
		t.Fatal(err)
	}
	if !probe.Alive() || len(probe.Pids) != 1 || probe.Pids[0] != uint32(holder.Process.Pid) || !probe.Accepting() || probe.Exit != nil {
		t.Fatalf("want the holder alive and serving with no exit record; got %v, pids %v", probe, probe.Pids)
	}
}

// A worker that predates the root lock writes its records without one. A
// binary in the root that serves the probe still reports them.
func TestProbingARootWithoutALockReportsALegacyWorkersRecords(t *testing.T) {
	root := filepath.Join(t.TempDir(), stopTestSession)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(root, core.WorkerStartupFile), map[string]any{"step": "checkout-quiescence"})
	writeJSON(t, filepath.Join(root, core.WorkerExitFile), map[string]any{"reason": "refused to quiesce", "refusal": "refused"})
	installHel(t, root, workerExecutable)
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}

	probe, err := workerstaging.ProbeWorker(core.ProcessExecutor{}, &locator, stopTestSession, root)
	if err != nil {
		t.Fatal(err)
	}
	if probe.Alive() || probe.Exit == nil || probe.Exit.Refusal == nil || *probe.Exit.Refusal != "refused" {
		t.Fatalf("want the legacy worker's refusal; got %v", probe)
	}
	if step, ok := probe.Step(); !ok || step != "checkout-quiescence" {
		t.Fatalf("want the legacy worker's startup record; got %v", probe)
	}
}

// The probe reports a holder's pid with that holder's records only. The
// startup record is a FIFO, so the probe's read of it waits while the test
// replaces the holder: the worker that held the lock when the probe named
// its pid exits, and another takes the lock and writes its records.
func TestProbingARootWhoseHolderChangesDuringTheReadReportsTheNewHolder(t *testing.T) {
	root := filepath.Join(t.TempDir(), stopTestSession)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	first := cooperativeLockHolder(t, root)
	cleanup(t, []int{first.Process.Pid}, nil)
	waitFor(t, filepath.Join(root, "ready"))
	recordWorker(t, root, first.Process.Pid, processBirth(t, first.Process.Pid))
	startup := filepath.Join(root, core.FencedWorkerStartupFile)
	if err := syscall.Mkfifo(startup, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	probe := exec.Command(workerExecutable, "worker", "probe", "--startup-name", core.FencedWorkerStartupFile,
		"--exit-name", core.FencedWorkerExitFile, "--root", root)
	probe.Stdout, probe.Stderr = &stdout, &stderr
	if err := probe.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = probe.Process.Kill() })
	opened := make(chan *os.File, 1)
	go func() {
		// Opening a FIFO to write waits for its reader: the probe.
		if fifo, err := os.OpenFile(startup, os.O_WRONLY, 0); err == nil {
			opened <- fifo
		}
	}()
	var fifo *os.File
	select {
	case fifo = <-opened:
	case <-time.After(10 * time.Second):
		t.Fatalf("the probe never read the startup record: %s", stderr.String())
	}

	_ = syscall.Kill(-first.Process.Pid, syscall.SIGKILL)
	_ = first.Wait()
	if err := os.Remove(filepath.Join(root, "ready")); err != nil {
		t.Fatal(err)
	}
	second := cooperativeLockHolder(t, root)
	cleanup(t, []int{second.Process.Pid}, nil)
	waitFor(t, filepath.Join(root, "ready"))
	recordWorker(t, root, second.Process.Pid, processBirth(t, second.Process.Pid))
	record := []byte(`{"launch_id":"b","step":"serving"}`)
	if err := os.WriteFile(startup+".new", record, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(startup+".new", startup); err != nil {
		t.Fatal(err)
	}
	if _, err := fifo.Write(record); err != nil {
		t.Fatal(err)
	}
	if err := fifo.Close(); err != nil {
		t.Fatal(err)
	}
	if err := probe.Wait(); err != nil {
		t.Fatalf("probe: %v: %s", err, stderr.String())
	}

	var found struct {
		Startup struct {
			LaunchID string `json:"launch_id"`
		} `json:"startup"`
		Pids []int `json:"pids"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &found); err != nil {
		t.Fatalf("%v: %s", err, stdout.String())
	}
	if len(found.Pids) != 1 || found.Pids[0] != second.Process.Pid || found.Startup.LaunchID != "b" {
		t.Fatalf("want launch b with pid %d; got %s", second.Process.Pid, stdout.String())
	}
}
