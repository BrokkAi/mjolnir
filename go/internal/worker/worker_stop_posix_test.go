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
	next := tree.refreshed(later)
	if got := pids(next); !slices.Equal(got, want) {
		t.Fatalf("refreshed members = %v, want %v", got, want)
	}

	// Every process recorded in the helper's group has exited. A live
	// process now carrying the group's number may be in a new group the
	// system gave the freed number, so it is not taken in, and neither is a
	// zombie left in the group.
	emptied := slices.DeleteFunc(slices.Clone(later), func(entry processEntry) bool { return entry.pgid == leader+1 })
	zombie := entry(leader+15, 1, leader+1)
	zombie.zombie = true
	want = []uint32{leader, leader + 3, leader + 4, leader + 5, leader + 7, leader + 9}
	if got := pids(next.refreshed(append(slices.Clone(emptied), entry(leader+14, 1, leader+1)))); !slices.Equal(got, want) {
		t.Fatalf("members with a newcomer carrying the emptied group's number = %v, want %v", got, want)
	}
	if got := pids(next.refreshed(append(slices.Clone(emptied), zombie))); !slices.Equal(got, want) {
		t.Fatalf("members with only a zombie left in the group = %v, want %v", got, want)
	}
}

func TestAStopTreeDoesNotFollowANonLeaderWorkersGroup(t *testing.T) {
	const (
		parentGroup = 4_200_000 + iota
		sibling
		leader
		child
		helperGroup
		orphan
	)
	table := []processEntry{
		{pid: parentGroup, ppid: 1, pgid: parentGroup, start: 1},
		{pid: sibling, ppid: parentGroup, pgid: parentGroup, start: 1},
		{pid: leader, ppid: parentGroup, pgid: parentGroup, start: 1},
		{pid: child, ppid: leader, pgid: parentGroup, start: 1},
		{pid: helperGroup, ppid: leader, pgid: helperGroup, start: 1},
		{pid: orphan, ppid: 1, pgid: helperGroup, start: 1},
	}
	check := func(stage string, tree stopTree, want []uint32) {
		t.Helper()
		var got []uint32
		for _, member := range tree.members {
			got = append(got, member.pid)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s members = %v, want %v", stage, got, want)
		}
		if !slices.Equal(tree.groups, []uint32{helperGroup}) {
			t.Errorf("%s groups = %v, want [%d]", stage, tree.groups, helperGroup)
		}
	}
	tree := stopTreeSnapshot(table, leader)
	check("snapshot", tree, []uint32{leader, child, helperGroup, orphan})

	// The worker exited, but its child still shares the parent's group.
	later := slices.DeleteFunc(table, func(entry processEntry) bool { return entry.pid == leader })
	check("refreshed", tree.refreshed(later), []uint32{child, helperGroup, orphan})
}

const (
	stopFixtureRootEnv   = "MJ_TEST_STOP_FIXTURE_ROOT"
	stopFixtureScriptEnv = "MJ_TEST_STOP_FIXTURE_SCRIPT"
)

// stopFixture is the test binary run again as a worker: it holds root, starts
// a helper script in a process group of its own, and once the script has
// created "ready", writes the record that names it and waits to be stopped.
// The script records the pids it starts in files of root.
type stopFixture struct {
	root    string
	worker  *exec.Cmd
	exited  chan struct{}
	exitErr error
	output  bytes.Buffer
}

// runStopFixtureWorker is whether this process is a fixture's worker; if so,
// it has run as one.
func runStopFixtureWorker(t *testing.T) bool {
	root := os.Getenv(stopFixtureRootEnv)
	if root == "" {
		return false
	}
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	helper := exec.Command("/bin/sh", "-c", os.Getenv(stopFixtureScriptEnv), "helper", root)
	helper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	stopFixtureAwait(t, filepath.Join(root, "ready"))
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
	return true
}

func stopFixtureAwait(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(workerStopPollInterval) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not appear", path)
		}
	}
}

// startStopFixture starts the calling test's binary as a fixture worker that
// runs script, and returns once the worker is ready. Cleanup kills the
// worker's group, the helper's group and every process the script recorded,
// also when the worker never became ready.
func startStopFixture(t *testing.T, script string) *stopFixture {
	t.Helper()
	f := &stopFixture{root: t.TempDir(), exited: make(chan struct{})}
	f.worker = exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	f.worker.Env = append(os.Environ(), stopFixtureRootEnv+"="+f.root, stopFixtureScriptEnv+"="+script)
	f.worker.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	f.worker.Stdout, f.worker.Stderr = &f.output, &f.output
	if err := f.worker.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		f.exitErr = f.worker.Wait()
		close(f.exited)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-f.worker.Process.Pid, syscall.SIGKILL)
		if helper, ok := f.recorded("helper"); ok {
			_ = syscall.Kill(-int(helper), syscall.SIGKILL)
		}
		if orphan, ok := f.recorded("orphan"); ok {
			_ = syscall.Kill(int(orphan), syscall.SIGKILL)
		}
		<-f.exited
	})
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(workerStopPollInterval) {
		if _, err := os.Stat(filepath.Join(f.root, core.WorkerStartupFile)); err == nil {
			return f
		}
		select {
		case <-f.exited:
			t.Fatalf("the worker exited before it was ready: %v\n%s", f.exitErr, f.output.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker did not become ready")
		}
	}
}

// recorded is the pid the script wrote to name, if it has.
func (f *stopFixture) recorded(name string) (uint32, bool) {
	text, err := os.ReadFile(filepath.Join(f.root, name))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32)
	return uint32(pid), err == nil && pid > 1
}

// helper is the fixture's helper, checked to descend from the worker and
// to lead its own group.
func (f *stopFixture) helper(t *testing.T) processEntry {
	t.Helper()
	pid, ok := f.recorded("helper")
	if !ok {
		t.Fatal("the helper did not record its pid")
	}
	helper, found, err := processTableLookup(pid)
	if err != nil || !found {
		t.Fatalf("look up the helper %d: found %t, %v", pid, found, err)
	}
	if helper.ppid != uint32(f.worker.Process.Pid) || helper.pgid != helper.pid {
		t.Fatalf("unexpected helper: worker %d, helper %+v", f.worker.Process.Pid, helper)
	}
	return helper
}

// stop stops the fixture's worker as `worker stop` does, with a short TERM
// grace, and checks that the worker exited.
func (f *stopFixture) stop(t *testing.T) {
	t.Helper()
	if err := stopWithin(f.root, 100*time.Millisecond, workerStopKillWait, workerStopRecordWait); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.exited:
		var exit *exec.ExitError
		if !errors.As(f.exitErr, &exit) {
			t.Fatalf("worker exit = %v", f.exitErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the worker still runs after the stop")
	}
}

// The stop signals the group of a helper the worker started, and a process
// in that group whose parent exited ignores TERM. The stop must not return
// while that process runs.
func TestAStopWaitsForAnOrphanInTheGroupOfAMember(t *testing.T) {
	if runStopFixtureWorker(t) {
		return
	}
	f := startStopFixture(t, `echo $$ > "$1/helper"
sh -c 'trap "" TERM; sleep 600 & echo $! > "$1"' orphan "$1/orphan"
: > "$1/ready"
exec sleep 600`)
	helper := f.helper(t)
	pid, ok := f.recorded("orphan")
	if !ok {
		t.Fatal("the helper did not record its orphan")
	}
	orphan, found, err := processTableLookup(pid)
	if err != nil || !found {
		t.Fatalf("look up the orphan %d: found %t, %v", pid, found, err)
	}
	// What the test is about: the orphan is in the helper's group and
	// descends from neither the helper nor the worker.
	if orphan.pgid != helper.pid || orphan.ppid == helper.pid || orphan.ppid == uint32(f.worker.Process.Pid) {
		t.Fatalf("unexpected tree: worker %d, helper %+v, orphan %+v", f.worker.Process.Pid, helper, orphan)
	}
	f.stop(t)
	if now, found, err := processTableLookup(orphan.pid); err != nil || (found && now.isLiveInstanceOf(&orphan)) {
		t.Fatalf("the stop returned while process %d, in the group of its member %d, still ran (lookup error %v)", orphan.pid, helper.pid, err)
	}
}
