// Port of the Linux-only tests in mj-worker/src/work_facts.rs.
//
// Linux only: they read the process table in /proc. A Windows worker's
// process work facts are #1797.

package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// workFactsLaunchOrphan starts `sleep <seconds>` with setsid from a shell
// that exits, carrying session's marker.
func workFactsLaunchOrphan(t *testing.T, session string, seconds int) {
	t.Helper()
	command := exec.Command("sh", "-c", fmt.Sprintf("setsid sleep %d >/dev/null 2>&1 &", seconds))
	command.Env = append(os.Environ(), "MJ_SESSION_ID="+session)
	output, err := core.RunWithInput(command, nil)
	if err != nil || !output.Status.Success() {
		t.Fatalf("launch: %v", err)
	}
}

func workFactsKill(pid uint32) {
	_ = syscall.Kill(int(pid), syscall.SIGKILL)
}

func workFactsRealObserver(session string) WorkObserver {
	return WorkObserver{
		SessionID:     session,
		WorkerPID:     uint32(os.Getpid()),
		Directory:     os.TempDir(),
		Git:           "git",
		HarnessLaunch: new(atomic.Pointer[harnessLaunchRecord]),
		Children:      &ObserverChildren{},
	}
}

// The case issue 1350 turned on: the agent's process has no parent in the
// harness tree. A real process started with setsid from a shell that has
// exited is found through its environment alone.
func TestARealSetsidOrphanIsFoundByItsSessionMarkerAndIdentifiedLikeTheParkScript(t *testing.T) {
	session := fmt.Sprintf("work-facts-test-%d", os.Getpid())
	workFactsLaunchOrphan(t, session, 61)
	// No process has this worker's ID, so only the marker finds the orphan.
	observer := workFactsTestObserver(session, 4_000_000)
	// The orphan carries the marker from the moment the shell forks it, but
	// it is sleep only after sh and then setsid have exec'd. A scan between
	// the fork and the last exec rightly reports the forked shell.
	var found *core.ProcessFacts
	last := "<none>"
	for range 100 {
		if facts := scanProcesses(&observer); facts.Value != nil && facts.Value.Running == 1 {
			if facts.Value.Shown[0].Command == "sleep 61" {
				found = facts.Value
				break
			}
			last = facts.Value.Shown[0].Command
		}
		time.Sleep(50 * time.Millisecond)
	}
	if found == nil {
		t.Fatalf("the orphan was not found as `sleep 61`; last seen as %s", last)
	}
	process := found.Shown[0]
	identity, err := core.ProcessBirthIdentity(process.Pid)
	// Stop it before asserting so a failure leaves nothing behind.
	workFactsKill(process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if !process.Detached {
		t.Fatal("the orphan is not marked detached")
	}
	if found.Identities[0].Start != identity {
		t.Fatalf("%s != %s", found.Identities[0].Start, identity)
	}
}

// The watcher recounts real processes: a killed one stops counting, and an
// identity whose pid is alive but whose start differs (a reused pid) never
// counts.
func TestTheWatcherCountsRealProcessesAndIgnoresAReusedPid(t *testing.T) {
	session := fmt.Sprintf("liveness-test-%d", os.Getpid())
	for range 2 {
		workFactsLaunchOrphan(t, session, 62)
	}
	observer := workFactsTestObserver(session, 4_000_000)
	var facts *core.ProcessFacts
	for range 100 {
		if scanned := scanProcesses(&observer); scanned.Value != nil && scanned.Value.Running == 2 {
			facts = scanned.Value
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if facts == nil {
		t.Fatal("both orphans were not found")
	}
	var pids []uint32
	for _, identity := range facts.Identities {
		pids = append(pids, identity.Pid)
	}
	defer func() {
		for _, pid := range pids {
			workFactsKill(pid)
		}
	}()
	// The third identity names a live pid with a start it never had.
	facts.Identities = append(facts.Identities, core.ProcessIdentity{Pid: pids[0], Start: "not-the-start-of-that-process"})
	relay, err := openRelay(t, t.TempDir(), session, "test")
	if err != nil {
		t.Fatal(err)
	}
	submitRelay(relay, "subagent-spawn-task", prompt("work"))
	if _, err := relay.ClaimPendingCommands(true); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordCommandCompleted("subagent-spawn-task", core.RelayCommandOutcomePrompt{
		WorkFacts: &core.WorkFacts{
			ObservedAtMs: 1,
			Processes:    core.ObservedKnown(*facts),
			Worktree:     core.ObservedUnavailable[core.WorktreeFacts]("not read"),
		},
		StopReason: "end_turn",
	}); err != nil {
		t.Fatal(err)
	}
	completed := relay.OperationalState().WorkLiveness
	if completed == nil || completed.Alive != 3 {
		t.Fatalf("%+v", completed)
	}
	cell := NewRelayCell(relay)
	ctx, cancel := context.WithCancel(context.Background())
	watcher := make(chan error, 1)
	go func() { watcher <- WatchLiveness(ctx, cell, observer, 50*time.Millisecond) }()
	defer func() {
		cancel()
		if err := <-watcher; !errors.Is(err, context.Canceled) {
			t.Errorf("liveness watcher: %v", err)
		}
	}()
	alive := func() core.WorkLiveness {
		return RelayReadValue(cell, func(guard *DurableRelay) core.WorkLiveness {
			return *guard.OperationalState().WorkLiveness
		})
	}
	waitFor := func(want uint32) {
		t.Helper()
		for range 200 {
			if alive().Alive == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("alive never reached %d: %d", want, alive().Alive)
	}
	waitFor(2)
	workFactsKill(pids[0])
	waitFor(1)
	workFactsKill(pids[1])
	waitFor(0)
	if got := alive().CompletedOrdinal; got != completed.CompletedOrdinal {
		t.Fatalf("%d != %d", got, completed.CompletedOrdinal)
	}
}

func TestTheObserversOwnGitIsNotReportedAsTheAgentsWork(t *testing.T) {
	directory := t.TempDir()
	slowGit := filepath.Join(directory, "fake-git-for-the-observer-test")
	core.InstallScriptOnlyFake(directory, "fake-git-for-the-observer-test", "sleep 1\nexit 1\n")
	observer := WorkObserver{
		SessionID: fmt.Sprintf("observer-git-%d", os.Getpid()),
		// This test process stands in for the worker, so a git the collector
		// starts is one of its descendants, as in a real worker, and it
		// started after the harness was configured.
		WorkerPID:     uint32(os.Getpid()),
		Directory:     directory,
		Git:           slowGit,
		HarnessLaunch: new(atomic.Pointer[harnessLaunchRecord]),
		Children:      &ObserverChildren{},
	}
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: core.EpochMillis() - 1, bridgeStart: workFactsFirstLaunch})
	facts := WorkFactsCapture(context.Background(), &observer)
	if facts.Processes.Value == nil {
		t.Fatal(facts.Processes.Reason)
	}
	for _, process := range facts.Processes.Value.Shown {
		if strings.Contains(process.Command, "fake-git-for-the-observer-test") {
			t.Fatalf("%+v", *facts.Processes.Value)
		}
	}
	// The Git read ran, and failed, and says so; it is not an empty tree.
	if facts.Worktree.Known() != nil {
		t.Fatalf("%+v", *facts.Worktree.Value)
	}
}

// The guardian's reviewer starts after the harness is ready and stays between
// reviews. It and what it starts are Mjolnir's own, by process ID; the same
// scan without that record reports both.
func TestARunningGuardianReviewerIsNotTheAgentsWork(t *testing.T) {
	observer := workFactsRealObserver(fmt.Sprintf("guardian-reviewer-%d", os.Getpid()))
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: core.EpochMillis() - 1, bridgeStart: workFactsFirstLaunch})
	pids := filepath.Join(t.TempDir(), "pids")
	spec := silentBridgeSpec(core.StallPolicy{})
	spec.Harness = core.HarnessKindKimi
	spec.Command = core.TestPython()
	spec.Args = []string{"-u", "-c", `
import json, os, subprocess, sys
child = subprocess.Popen(["sleep", "305"], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
with open(sys.argv[1], "w") as out: out.write(f"{os.getpid()} {child.pid}")
for line in sys.stdin:
    print(json.dumps({"jsonrpc": "2.0", "id": json.loads(line)["id"], "result": {"protocolVersion": 1}}), flush=True)
child.kill()
child.wait()
`, pids}
	guardianSupervised(t, &spec, t.TempDir())
	spec.OwnChildren = observer.Children
	host, err := reviewerHostStart(context.Background(), &spec)
	if err != nil {
		t.Fatal(err)
	}
	defer host.shutdown(context.Background())
	text, err := os.ReadFile(pids)
	if err != nil {
		t.Fatal(err)
	}
	var reviewer, child uint32
	if _, err := fmt.Sscan(string(text), &reviewer, &child); err != nil {
		t.Fatal(err)
	}
	reported := func(observer WorkObserver) int {
		t.Helper()
		facts := scanProcesses(&observer)
		if facts.Value == nil {
			t.Fatal(facts.Reason)
		}
		count := 0
		for _, identity := range facts.Value.Identities {
			if identity.Pid == reviewer || identity.Pid == child {
				count++
			}
		}
		return count
	}
	if count := reported(observer); count != 0 {
		t.Fatalf("%d reviewer processes are reported as the agent's", count)
	}
	unrecorded := observer
	unrecorded.Children = &ObserverChildren{}
	if count := reported(unrecorded); count != 2 {
		t.Fatalf("%d of 2 reviewer processes are visible without the record", count)
	}
}

// A same-user process that forbids reading its environment (a process that
// is not dumpable), found by the real reader.
func TestTheLinuxReaderTellsUnreadableFromAbsent(t *testing.T) {
	child := exec.Command("python3", "-I", "-c", "import ctypes, time; ctypes.CDLL(None).prctl(4, 0); time.sleep(30)")
	child.Env = append(os.Environ(), "MJ_SESSION_ID=unreadable-test")
	if err := child.Start(); err != nil {
		t.Fatalf("start a process that is not dumpable: %v", err)
	}
	wanted := []byte("MJ_SESSION_ID=unreadable-test")
	seen := WorkFactsMarkerAbsent
	for range 100 {
		seen = sessionMarker(&processEntry{pid: uint32(child.Process.Pid)}, wanted)
		if seen == WorkFactsMarkerUnreadable {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	own := sessionMarker(&processEntry{pid: uint32(os.Getpid())}, []byte("MJ_NO_SUCH_VARIABLE=1"))
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	if seen != WorkFactsMarkerUnreadable {
		t.Fatalf("seen %d", seen)
	}
	if own != WorkFactsMarkerAbsent {
		t.Fatalf("own %d", own)
	}
}

// The provenance proof compares the kernel's executable path
// (/proc/<pid>/exe, with symlinks resolved) against the recorded
// install root: a helper started through a symlinked cache path is the
// harness's own under the resolved root and reported under the
// unresolved one. The parent row is fabricated harness-owned (a real
// process's age cannot be backdated); the helper is real — a copy of
// sleep started through the symlink and read back from /proc.
func TestAHelperStartedThroughASymlinkedCacheMatchesTheResolvedInstallRoot(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	bin := filepath.Join(real, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sleep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "codex-code-mode-host"), data, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "cache")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(filepath.Join(link, "bin", "codex-code-mode-host"), "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	}()
	pid := uint32(child.Process.Pid)
	resolvedReal, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	wantExe := filepath.Join(resolvedReal, "bin", "codex-code-mode-host")
	var exe string
	for range 200 {
		exe, err = os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if err == nil && exe == wantExe {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if exe != wantExe {
		t.Fatalf("helper exe %q, want %q", exe, wantExe)
	}
	worker, parent := uint32(4_000_000), uint32(4_000_001)
	rows := []ProcRow{
		{Pid: parent, Ppid: worker, AgeMs: 800_000, Marker: WorkFactsMarkerAbsent},
		{Pid: pid, Ppid: parent, AgeMs: 100, Marker: WorkFactsMarkerAbsent},
	}
	described := map[uint32]Described{
		parent: {Command: "codex app-server", Identity: "boot:parent"},
		pid:    {Command: "code-mode-host", Exe: &exe, ExeAuthoritative: true, Identity: fmt.Sprintf("boot:%d", pid)},
	}
	describe := func(row *ProcRow) Described { return described[row.Pid] }
	scanWith := func(installRoot string) []uint32 {
		facts := selectProcesses(rows, &ScanContext{
			WorkerPID:      worker,
			HarnessAgeMs:   700_000,
			Launch:         workFactsFirstLaunch,
			HarnessRoot:    installRoot,
			HarnessHelpers: []string{"codex-code-mode-host"},
			ResolutionMs:   0,
		}, describe)
		return workFactsShownPids(&facts)
	}
	if got := scanWith(resolvedReal); len(got) != 0 {
		t.Fatalf("resolved root: shown %v, want the helper excluded", got)
	}
	if got := scanWith(link); len(got) != 1 || got[0] != pid {
		t.Fatalf("unresolved root: shown %v, want the helper reported", got)
	}
}
