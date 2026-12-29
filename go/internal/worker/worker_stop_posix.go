// Port of the `cfg(any(target_os = "linux", target_os = "macos"))` parts of
// mj-worker/src/worker_stop.rs.

//go:build linux || darwin

package worker

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// WorkerStopStop is worker_stop::stop: stop the worker for root and
// everything it started, then return. termGrace is how long a TERM may take
// before KILL; zero kills at once. A root with no worker returns at once.
func WorkerStopStop(root string, termGrace time.Duration) error {
	return stopWithin(root, termGrace, workerStopKillWait, workerStopRecordWait)
}

// stopThisWorker runs `worker stop` on the root this worker owns, so the worker
// that nobody else will stop ends as every other does, with the processes its
// session detached. The stop has a session of its own: it signals the worker's
// group and must not be in it. Returning means that this worker still runs.
func stopThisWorker(root string) error {
	log, err := os.OpenFile(filepath.Join(root, "worker.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open the log of the stop: %w", err)
	}
	defer log.Close() //nolint:errcheck // the stop writes its own copy; this process writes nothing here
	stop := exec.Command(core.RunningProgram(), "worker", "stop", "--root", root)
	stop.Stdout, stop.Stderr = log, log
	stop.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := core.SpawnChild(stop); err != nil {
		return fmt.Errorf("start the stop: %w", err)
	}
	if err := stop.Wait(); err != nil {
		return fmt.Errorf("the stop left the worker running: %w", err)
	}
	return errors.New("the stop left the worker running and reported no failure")
}

// stopSignalTree sends signal to every member of tree and to every group of
// its members that it follows.
func stopSignalTree(tree *stopTree, signal syscall.Signal, signalErrors *[]string) {
	for _, member := range tree.members {
		stopSignalProcess(member.pid, signal, signalErrors)
	}
	for _, group := range tree.groups {
		stopSignalGroup(group, signal, signalErrors)
	}
}

func stopWithin(root string, termGrace, killWait, recordWait time.Duration) error {
	leader, _, held, err := holderWithin(root, recordWait)
	if err != nil || !held {
		return err
	}
	// The harness and its helpers lead process groups of their own, so the
	// worker's group can empty while they still write into the root. The tree
	// is therefore snapshotted before any signal: the leader, its group, and
	// every process that descends from one of them or shares the group of
	// one (stopTreeCollect). A stop is finished when the lock is free and
	// none of them is left.
	table, err := processTableList()
	if err != nil {
		return fmt.Errorf("list processes: %w", err)
	}
	tree := stopTreeSnapshot(table, leader)
	var signalErrors []string
	done := func(tree *stopTree) (bool, error) {
		held, err := WorkerRootOwnerIsHeld(root)
		if err != nil || held {
			return false, err
		}
		for i := range tree.members {
			member := &tree.members[i]
			now, found, err := processTableLookup(member.pid)
			if err != nil {
				return false, fmt.Errorf("look up process %d: %w", member.pid, err)
			}
			if found && now.isLiveInstanceOf(member) {
				return false, nil
			}
		}
		return true, nil
	}
	wait := func(tree *stopTree, limit time.Duration) (bool, error) {
		deadline := time.Now().Add(limit)
		for {
			finished, err := done(tree)
			if err != nil || finished {
				return finished, err
			}
			if !time.Now().Before(deadline) {
				return false, nil
			}
			time.Sleep(workerStopPollInterval)
		}
	}

	if termGrace != 0 {
		// The worker leads its own group, so TERM takes its agent down too.
		if tree.leaderLeadsGroup {
			stopSignalGroup(leader, syscall.SIGTERM, &signalErrors)
		} else {
			stopSignalProcess(leader, syscall.SIGTERM, &signalErrors)
		}
		finished, err := wait(&tree, termGrace)
		if err != nil || finished {
			return err
		}
		// The worker signals only its bridge's group. A helper that leads a
		// group of its own, such as Codex's sandbox wrapper, has had no TERM
		// yet, and KILL would skip the cleanup it does on TERM (#1914). So
		// whatever is left, and whatever it started since, gets TERM first.
		table, err := processTableList()
		if err != nil {
			return fmt.Errorf("list processes: %w", err)
		}
		tree = tree.refreshed(table)
		stopSignalTree(&tree, syscall.SIGTERM, &signalErrors)
		finished, err = wait(&tree, stopDescendantTermGrace)
		if err != nil || finished {
			return err
		}
		// Whatever ignored TERM, and whatever it started since, goes next.
		table, err = processTableList()
		if err != nil {
			return fmt.Errorf("list processes: %w", err)
		}
		tree = tree.refreshed(table)
	}
	stopSignalTree(&tree, syscall.SIGKILL, &signalErrors)
	finished, err := wait(&tree, killWait)
	if err != nil || finished {
		return err
	}
	var survivors []string
	for i := range tree.members {
		member := &tree.members[i]
		if now, found, err := processTableLookup(member.pid); err == nil && found && now.isLiveInstanceOf(member) {
			survivors = append(survivors, strconv.FormatUint(uint64(member.pid), 10))
		}
	}
	lockHeld, err := WorkerRootOwnerIsHeld(root)
	if err != nil {
		lockHeld = true
	}
	signalReport := ""
	if len(signalErrors) > 0 {
		signalReport = ", signal errors: " + strings.Join(signalErrors, "; ")
	}
	return fmt.Errorf(
		"worker process tree still running after stop: leader %d, lock held: %t, live processes [%s]%s",
		leader, lockHeld, strings.Join(survivors, " "), signalReport)
}

// stopTree is the processes a stop must remove, as they were when it looked.
type stopTree struct {
	leader           uint32
	leaderLeadsGroup bool
	foreignGroup     uint32 // The worker inherited this group. Its children may still share it after it exits.
	members          []processEntry
	// groups are the process groups of members that the stop signals as a
	// whole, in order.
	groups []uint32
}

// stopTreeSnapshot is the leader, its group when it leads one, and what
// stopTreeCollect reaches from them.
func stopTreeSnapshot(table []processEntry, leader uint32) stopTree {
	var leaderLeadsGroup bool
	var foreignGroup uint32
	for _, entry := range table {
		if entry.pid == leader {
			leaderLeadsGroup = entry.pgid == leader
			if !leaderLeadsGroup {
				foreignGroup = entry.pgid
			}
			break
		}
	}
	return stopTreeCollect(table, leader, leaderLeadsGroup, foreignGroup, func(entry *processEntry) bool {
		return entry.pid == leader || (leaderLeadsGroup && entry.pgid == leader)
	})
}

// refreshed is the members of this tree that are still the same processes,
// the leader's group when it leads one, and what stopTreeCollect reaches
// from them now. A helper's group is followed only from a member that is
// still the same process: once every member of a group has exited, a
// process carrying its number may be a late child or a new group the system
// gave the freed number, and the two cannot be told apart, so it is not
// taken in. A process started after the last look into a group whose
// members have all exited is therefore missed, as a descendant started after
// the last look is.
func (t *stopTree) refreshed(table []processEntry) stopTree {
	return stopTreeCollect(table, t.leader, t.leaderLeadsGroup, t.foreignGroup, func(entry *processEntry) bool {
		return slices.ContainsFunc(t.members, func(member processEntry) bool {
			return entry.isLiveInstanceOf(&member)
		}) || (t.leaderLeadsGroup && entry.pgid == t.leader)
	})
}

// stopTreeCollect is every entry of table that isSeed selects, and every
// entry reached from one: its children, and the members of its group, until
// nothing new is reached. A process can share a member's group without
// descending from it, such as the child of a detached helper whose parent
// exited, and it can start processes and groups of its own. Never follow groups 0 and 1,
// the stop's own group, or a group the worker inherited from its parent.
// This process is never a member.
func stopTreeCollect(table []processEntry, leader uint32, leaderLeadsGroup bool, foreignGroup uint32, isSeed func(*processEntry) bool) stopTree {
	own, ownGroup := uint32(os.Getpid()), uint32(syscall.Getpgrp())
	children, groupMembers := map[uint32][]int{}, map[uint32][]int{}
	for index := range table {
		children[table[index].ppid] = append(children[table[index].ppid], index)
		groupMembers[table[index].pgid] = append(groupMembers[table[index].pgid], index)
	}
	included := make([]bool, len(table))
	followed := map[uint32]bool{}
	var pending []int
	include := func(index int) {
		if !included[index] && table[index].pid != own {
			included[index] = true
			pending = append(pending, index)
		}
	}
	for index := range table {
		if isSeed(&table[index]) {
			include(index)
		}
	}
	for len(pending) > 0 {
		entry := &table[pending[len(pending)-1]]
		pending = pending[:len(pending)-1]
		for _, child := range children[entry.pid] {
			include(child)
		}
		// Once for each group, or a group of n would be walked n times.
		if group := entry.pgid; group > 1 && group != ownGroup && group != foreignGroup && !followed[group] {
			followed[group] = true
			for _, member := range groupMembers[group] {
				include(member)
			}
		}
	}
	tree := stopTree{leader: leader, leaderLeadsGroup: leaderLeadsGroup, foreignGroup: foreignGroup, groups: slices.Sorted(maps.Keys(followed))}
	for index, entry := range table {
		if included[index] {
			tree.members = append(tree.members, entry)
		}
	}
	return tree
}

// stopSignalProcess sends signal to pid, recording any failure other than
// the process already being gone.
func stopSignalProcess(pid uint32, signal syscall.Signal, errors *[]string) {
	if err := syscall.Kill(int(int32(pid)), signal); err != nil {
		// A process that is already gone is what the signal was for.
		if err != syscall.ESRCH {
			*errors = append(*errors, fmt.Sprintf("signal %d to %d: %s", int(signal), pid, core.IOErrorDisplay(err)))
		}
	}
}

// stopSignalGroup sends signal to the process group group, recording any
// failure.
func stopSignalGroup(group uint32, signal syscall.Signal, errors *[]string) {
	if err := core.SignalProcessGroup(int(int32(group)), signal); err != nil {
		*errors = append(*errors, fmt.Sprintf("signal %d to group %d: %s", int(signal), group, core.IOErrorDisplay(err)))
	}
}
