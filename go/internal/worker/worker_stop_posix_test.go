// Tests of the POSIX stop's process tree: what it signals and waits for.

//go:build linux || darwin

package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A process can be in the group of a member without descending from one: a
// detached helper's child whose parent exited was adopted by launchd, or on
// Linux by init or a subreaper. The stop signals that group, so it must also
// wait for the process, and follow what that process started in turn. The
// stop's own group, and groups 0 and 1, are never followed.
func TestAStopTreeTakesInEveryProcessOfItsMembersGroups(t *testing.T) {
	own, ownGroup := uint32(os.Getpid()), uint32(syscall.Getpgrp())
	// Above any pid Linux or macOS hands out, so none is this process.
	const leader = 4_200_000
	entry := func(pid, ppid, pgid uint32) processEntry {
		return processEntry{pid: pid, ppid: ppid, pgid: pgid, start: 1}
	}
	table := []processEntry{
		entry(leader, 1, leader),              // the worker, leading its group
		entry(leader+1, leader, leader+1),     // a helper leading a group of its own
		entry(leader+2, 1, leader+1),          // its group's orphan, outside the tree
		entry(leader+3, leader+2, leader+3),   // that orphan's child, in a group of its own
		entry(leader+4, 1, leader+3),          // an orphan of that child's group
		entry(leader+5, leader+1, ownGroup),   // a descendant in the stop's own group
		entry(leader+6, 1, ownGroup),          // only shares the stop's group
		entry(leader+7, leader, 1),            // a descendant in group 1
		entry(leader+8, 1, 1),                 // only shares group 1
		entry(leader+9, leader, 0),            // a descendant in group 0
		entry(leader+10, 1, 0),                // only shares group 0
		entry(leader+11, 1, leader+11),        // unrelated
		entry(own, leader, ownGroup),          // the stop, which the worker started
		entry(leader+12, leader+11, leader+1), // joined the helper's group from outside
	}
	pids := func(tree stopTree) []uint32 {
		var pids []uint32
		for _, member := range tree.members {
			pids = append(pids, member.pid)
		}
		slices.Sort(pids)
		return pids
	}
	tree := stopTreeSnapshot(table, leader)
	want := []uint32{leader, leader + 1, leader + 2, leader + 3, leader + 4, leader + 5, leader + 7, leader + 9, leader + 12}
	if got := pids(tree); !slices.Equal(got, want) {
		t.Fatalf("snapshot members = %v, want %v", got, want)
	}

	// The helper that led the group has exited and a process joined the group
	// since: the orphan still in it keeps the group followed.
	later := slices.DeleteFunc(slices.Clone(table), func(entry processEntry) bool { return entry.pid == leader+1 })
	later = append(later, entry(leader+13, 1, leader+1))
	want = []uint32{leader, leader + 2, leader + 3, leader + 4, leader + 5, leader + 7, leader + 9, leader + 12, leader + 13}
	if got := pids(tree.refreshed(later)); !slices.Equal(got, want) {
		t.Fatalf("refreshed members = %v, want %v", got, want)
	}
}

const stopOrphanRootEnv = "MJ_TEST_STOP_ORPHAN_ROOT"

// stopOrphanWorker is the worker of TestAStopWaitsForAnOrphanInTheGroupOfAMember.
// It holds the root, starts a helper in a group of its own, and that helper
// leaves a process in its group that ignores TERM and whose parent has
// exited. Only then does it write the record that names it, and waits to be
// stopped.
func stopOrphanWorker(t *testing.T, root string) {
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	helper := exec.Command("/bin/sh", "-c",
		`sh -c 'trap "" TERM; sleep 600 & echo $! > "$1"' orphan "$1/orphan" && : > "$1/orphaned" && exec sleep 600`,
		"helper", root)
	helper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(workerStopPollInterval) {
		if _, err := os.Stat(filepath.Join(root, "orphaned")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the helper did not leave its orphan")
		}
	}
	pid := uint32(os.Getpid())
	birth, err := core.ProcessBirthIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(map[string]any{"pid": pid, "process_birth": birth})
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWrite(filepath.Join(root, core.WorkerStartupFile), record); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Minute)
}

// The stop signals the group of a helper the worker started, and a process
// in that group whose parent exited ignores TERM. The stop must not return
// while that process runs.
func TestAStopWaitsForAnOrphanInTheGroupOfAMember(t *testing.T) {
	if root := os.Getenv(stopOrphanRootEnv); root != "" {
		stopOrphanWorker(t, root)
		return
	}
	root := t.TempDir()
	worker := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	worker.Env = append(os.Environ(), stopOrphanRootEnv+"="+root)
	worker.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var output bytes.Buffer
	worker.Stdout, worker.Stderr = &output, &output
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	var exitErr error
	exited := make(chan struct{})
	go func() {
		exitErr = worker.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-worker.Process.Pid, syscall.SIGKILL)
		<-exited
	})
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(workerStopPollInterval) {
		if _, err := os.Stat(filepath.Join(root, core.WorkerStartupFile)); err == nil {
			break
		}
		select {
		case <-exited:
			t.Fatalf("the worker exited before it was ready: %v\n%s", exitErr, output.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker did not become ready")
		}
	}
	text, err := os.ReadFile(filepath.Join(root, "orphan"))
	if err != nil {
		t.Fatal(err)
	}
	orphanPID, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	orphan, found, err := processTableLookup(uint32(orphanPID))
	if err != nil || !found {
		t.Fatalf("look up the orphan %d: found %t, %v", orphanPID, found, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(int(orphan.pid), syscall.SIGKILL) })
	helper, found, err := processTableLookup(orphan.pgid)
	if err != nil || !found {
		t.Fatalf("look up the helper %d: found %t, %v", orphan.pgid, found, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-int(helper.pid), syscall.SIGKILL) })
	// What the test is about: the helper descends from the worker and leads
	// the orphan's group, and the orphan descends from neither.
	if helper.ppid != uint32(worker.Process.Pid) || helper.pgid != helper.pid ||
		orphan.ppid == helper.pid || orphan.ppid == uint32(worker.Process.Pid) || orphan.pgid == uint32(syscall.Getpgrp()) {
		t.Fatalf("unexpected tree: worker %d, helper %+v, orphan %+v", worker.Process.Pid, helper, orphan)
	}

	if err := stopWithin(root, 100*time.Millisecond, workerStopKillWait, workerStopRecordWait); err != nil {
		t.Fatal(err)
	}
	if now, found, err := processTableLookup(orphan.pid); err != nil || (found && now.isLiveInstanceOf(&orphan)) {
		t.Fatalf("the stop returned while process %d, in the group of its member %d, still ran (lookup error %v)", orphan.pid, helper.pid, err)
	}
	select {
	case <-exited:
		var exit *exec.ExitError
		if !errors.As(exitErr, &exit) {
			t.Fatalf("worker exit = %v", exitErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the worker still runs after the stop")
	}
}
