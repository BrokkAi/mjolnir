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

// probeDocument is what `worker probe` printed.
type probeDocument struct {
	Startup *struct {
		LaunchID string `json:"launch_id"`
		Step     string `json:"step"`
	} `json:"startup"`
	Exit *struct {
		Reason string `json:"reason"`
	} `json:"exit"`
	Pids []int `json:"pids"`
}

// runningProbe is `worker probe` started on a root with the fenced record
// names, which keeps the records apart from the holder's identity record.
type runningProbe struct {
	command        *exec.Cmd
	stdout, stderr bytes.Buffer
}

func startProbe(t *testing.T, root string) *runningProbe {
	t.Helper()
	probe := &runningProbe{command: exec.Command(workerExecutable, "worker", "probe",
		"--startup-name", core.FencedWorkerStartupFile, "--exit-name", core.FencedWorkerExitFile, "--root", root)}
	probe.command.Stdout, probe.command.Stderr = &probe.stdout, &probe.stderr
	if err := probe.command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = probe.command.Process.Kill() })
	return probe
}

// awaitRead returns the write end of the FIFO at path once the probe opens
// it to read, which it then waits on.
func (p *runningProbe) awaitRead(t *testing.T, path string) *os.File {
	t.Helper()
	opened := make(chan *os.File, 1)
	go func() {
		if fifo, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
			opened <- fifo
		}
	}()
	select {
	case fifo := <-opened:
		return fifo
	case <-time.After(10 * time.Second):
		t.Fatalf("the probe never read %s: %s", path, p.stderr.String())
		return nil
	}
}

// finish waits for the probe: its document, or nil when it failed.
func (p *runningProbe) finish(t *testing.T) *probeDocument {
	t.Helper()
	if err := p.command.Wait(); err != nil {
		return nil
	}
	var found probeDocument
	if err := json.Unmarshal(p.stdout.Bytes(), &found); err != nil {
		t.Fatalf("%v: %s", err, p.stdout.String())
	}
	return &found
}

func probeRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), stopTestSession)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// takeRoot starts a process that holds the root's lock as a worker does and
// records its identity as the worker's.
func takeRoot(t *testing.T, root string) *exec.Cmd {
	t.Helper()
	if err := os.Remove(filepath.Join(root, "ready")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	holder := cooperativeLockHolder(t, root)
	cleanup(t, []int{holder.Process.Pid}, nil)
	waitFor(t, filepath.Join(root, "ready"))
	recordWorker(t, root, holder.Process.Pid, processBirth(t, holder.Process.Pid))
	return holder
}

func leaveRoot(holder *exec.Cmd) {
	_ = syscall.Kill(-holder.Process.Pid, syscall.SIGKILL)
	_ = holder.Wait()
}

// replaceRecord writes a record whole, as a worker does.
func replaceRecord(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path+".new", []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func deliver(t *testing.T, fifo *os.File, body string) {
	t.Helper()
	if _, err := fifo.WriteString(body); err != nil {
		t.Fatal(err)
	}
	if err := fifo.Close(); err != nil {
		t.Fatal(err)
	}
}

// An exit record that is not JSON fails the probe, unless the worker that
// holds the lock may still be writing it in place over its reservation;
// then it is no record yet.
func TestProbingAMalformedExitRecordFailsUnlessItsWorkerIsWritingIt(t *testing.T) {
	for name, held := range map[string]func(t *testing.T, root string) int{
		"free lock": func(t *testing.T, root string) int {
			if err := os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return -1
		},
		"no lock":   func(*testing.T, string) int { return -1 },
		"held lock": func(t *testing.T, root string) int { return takeRoot(t, root).Process.Pid },
	} {
		t.Run(name, func(t *testing.T) {
			root := probeRoot(t)
			pid := held(t, root)
			replaceRecord(t, filepath.Join(root, core.FencedWorkerStartupFile), `{"launch_id":"a","step":"serving"}`)
			replaceRecord(t, filepath.Join(root, core.FencedWorkerExitFile), `{"reason":"half wri`)

			found := startProbe(t, root).finish(t)
			switch {
			case pid < 0 && found != nil:
				t.Fatalf("a settled malformed exit record was reported as %+v", found)
			case pid >= 0 && (found == nil || found.Exit != nil || len(found.Pids) != 1 || found.Pids[0] != pid):
				t.Fatalf("want the holder %d with no exit record yet; got %+v", pid, found)
			}
		})
	}
}

// The probe reports one holder's pid with records that holder had at one
// moment. A record is a FIFO, so the probe's read of it waits while the
// test changes the root, then sees what the FIFO delivers.
func TestProbingARootThatChangesDuringTheReadReportsOneObservation(t *testing.T) {
	startupFile := func(root string) string { return filepath.Join(root, core.FencedWorkerStartupFile) }
	exitFile := func(root string) string { return filepath.Join(root, core.FencedWorkerExitFile) }
	for name, test := range map[string]struct {
		// prepare readies the root; it returns the holder, if any, and the
		// record that is a FIFO.
		prepare func(t *testing.T, root string) (*exec.Cmd, string)
		// during runs while the probe waits on the FIFO, after which the
		// FIFO delivers what it returns.
		during func(t *testing.T, root string, holder *exec.Cmd) (*exec.Cmd, string)
		// fails is whether the probe must fail; else it reports holder,
		// launch and step, and whether it found an exit record.
		fails             bool
		launch, step      string
		exit, reportsHeld bool
	}{
		"the holder is replaced": {
			prepare: func(t *testing.T, root string) (*exec.Cmd, string) { return takeRoot(t, root), startupFile(root) },
			during: func(t *testing.T, root string, holder *exec.Cmd) (*exec.Cmd, string) {
				leaveRoot(holder)
				next := takeRoot(t, root)
				replaceRecord(t, startupFile(root), `{"launch_id":"b","step":"serving"}`)
				return next, `{"launch_id":`
			},
			launch: "b", step: "serving", reportsHeld: true,
		},
		"the holder stays and its startup record is invalid": {
			prepare: func(t *testing.T, root string) (*exec.Cmd, string) { return takeRoot(t, root), startupFile(root) },
			during: func(t *testing.T, root string, holder *exec.Cmd) (*exec.Cmd, string) {
				replaceRecord(t, startupFile(root), `{"launch_id":`)
				return holder, `{"launch_id":`
			},
			fails: true,
		},
		"a lock appears and is free": {
			prepare: func(t *testing.T, root string) (*exec.Cmd, string) { return nil, startupFile(root) },
			during: func(t *testing.T, root string, _ *exec.Cmd) (*exec.Cmd, string) {
				if err := os.WriteFile(filepath.Join(root, "worker.lock"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				replaceRecord(t, startupFile(root), `{"launch_id":"b","step":"serving"}`)
				return nil, `{"launch_id":`
			},
			launch: "b", step: "serving",
		},
		"the holder records a step and its exit": {
			prepare: func(t *testing.T, root string) (*exec.Cmd, string) {
				holder := takeRoot(t, root)
				replaceRecord(t, startupFile(root), `{"launch_id":"a","step":"durable-relay"}`)
				return holder, exitFile(root)
			},
			during: func(t *testing.T, root string, holder *exec.Cmd) (*exec.Cmd, string) {
				replaceRecord(t, startupFile(root), `{"launch_id":"a","step":"checkout-quiescence"}`)
				replaceRecord(t, exitFile(root), `{"launch_id":"a","reason":"refused"}`)
				return holder, `{"launch_id":"a","reason":"refused"}`
			},
			launch: "a", step: "checkout-quiescence", exit: true, reportsHeld: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := probeRoot(t)
			holder, gated := test.prepare(t, root)
			if err := syscall.Mkfifo(gated, 0o600); err != nil {
				t.Fatal(err)
			}
			probe := startProbe(t, root)
			fifo := probe.awaitRead(t, gated)
			holder, delivered := test.during(t, root, holder)
			deliver(t, fifo, delivered)
			found := probe.finish(t)

			if test.fails {
				if found != nil {
					t.Fatalf("a stable invalid record was reported as %+v", found)
				}
				return
			}
			if found == nil || found.Startup == nil {
				t.Fatalf("the probe failed: %s", probe.stderr.String())
			}
			var pids []int
			if test.reportsHeld {
				pids = []int{holder.Process.Pid}
			}
			if found.Startup.LaunchID != test.launch || found.Startup.Step != test.step || (found.Exit != nil) != test.exit ||
				fmt.Sprint(found.Pids) != fmt.Sprint(append([]int{}, pids...)) {
				t.Fatalf("want launch %q at %q, exit %v, pids %v; got %s", test.launch, test.step, test.exit, pids, probe.stdout.String())
			}
		})
	}
}
