// Port of the tests in mj-worker/src/work_facts.rs that run on every
// platform. The Unix and Linux ones are in work_facts_unix_test.go and
// work_facts_linux_test.go.

package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const workFactsWorker uint32 = 100

func workFactsRow(pid, ppid uint32, ageMs int64, marked bool) ProcRow {
	marker := WorkFactsMarkerAbsent
	if marked {
		marker = WorkFactsMarkerPresent
	}
	return ProcRow{Pid: pid, Ppid: ppid, AgeMs: ageMs, Marker: marker}
}

func workFactsDescribe(row *ProcRow) Described {
	var command, exe string
	switch {
	// The harness's own helpers, present when it was configured.
	case row.Pid >= 101 && row.Pid <= 104:
		command, exe = "hel worker acp-supervisor", "/bin/hel"
	case row.Pid == 105:
		command, exe = "node bridge.js", "/usr/bin/node"
	case row.Pid == 106:
		command, exe = "claude --output-format stream-json", "/usr/bin/claude"
	// The agent's own node: the very program the bridge runs on.
	case row.Pid == 107:
		command, exe = "node server.js", "/usr/bin/node"
	default:
		command, exe = fmt.Sprintf("cargo test --job %d", row.Pid), "/usr/bin/cargo"
	}
	return Described{Command: command, Exe: &exe, Identity: fmt.Sprintf("boot:%d", row.Pid)}
}

// workFactsBusyTable is a busy host: 300 unrelated processes, the harness
// helpers started before the session was configured, and the agent's own
// work: a still-parented build, the agent's own node, and a setsid process
// that has been handed to PID 1.
func workFactsBusyTable() []ProcRow {
	var rows []ProcRow
	for pid := uint32(1000); pid < 1300; pid++ {
		rows = append(rows, workFactsRow(pid, 1, 500_000, false))
	}
	rows = append(rows, workFactsRow(workFactsWorker, 1, 900_000, false))
	for pid := uint32(101); pid <= 104; pid++ {
		rows = append(rows, workFactsRow(pid, workFactsWorker, 800_000, true))
	}
	rows = append(rows, workFactsRow(105, 101, 800_000, true))
	rows = append(rows, workFactsRow(106, 105, 800_000, true))
	rows = append(rows, workFactsRow(107, 105, 30_000, true))
	for pid := uint32(200); pid < 210; pid++ {
		rows = append(rows, workFactsRow(pid, 105, 10_000+int64(pid), true))
	}
	rows = append(rows, workFactsRow(300, 1, 20_000, true))
	return rows
}

func workFactsContext(own string) ScanContext {
	return ScanContext{
		WorkerPID:        workFactsWorker,
		HarnessAgeMs:     700_000,
		Launch:           workFactsFirstLaunch,
		ResolutionMs:     0,
		OwnExe:           &own,
		ObserverChildren: map[uint32]struct{}{},
	}
}

func TestProcessesExcludeHelpersAndKeepExactCountsBeyondWhatIsShown(t *testing.T) {
	scan := workFactsContext("/bin/hel")
	facts := selectProcesses(workFactsBusyTable(), &scan, workFactsDescribe)
	// The agent's node is reported beside ten builds and the reparented
	// process; the bridge, which runs the same node, is not, nor is any
	// other helper or unrelated process among the 300.
	if facts.Running != 12 || len(facts.Identities) != 12 {
		t.Fatalf("%+v", facts)
	}
	if len(facts.Shown) != core.ShownProcesses || facts.Omitted != 7 {
		t.Fatalf("%+v", facts)
	}
	// Longest running first: the node is 30 s old, the detached process
	// 20 s, the builds 10 s; only the detached one is marked so.
	if facts.Shown[0].Pid != 107 || facts.Shown[0].Command != "node server.js" {
		t.Fatalf("%+v", facts.Shown[0])
	}
	if facts.Shown[1].Pid != 300 || !facts.Shown[1].Detached {
		t.Fatalf("%+v", facts.Shown[1])
	}
	detached := 0
	for _, process := range facts.Shown {
		if process.Detached {
			detached++
		}
	}
	if detached != 1 {
		t.Fatal(detached)
	}
	for _, identity := range facts.Identities {
		if identity.Start != fmt.Sprintf("boot:%d", identity.Pid) {
			t.Fatalf("%+v", identity)
		}
		if identity.Pid == 105 {
			t.Fatal("the bridge was reported as work")
		}
	}
}

// "Unknown" is not "none": without a configured agent program nothing tells
// its own processes from its work, whether none was configured yet or its
// bridge died and left a job running.
func TestProcessesAreUnknownWhileNoAgentProgramIsConfigured(t *testing.T) {
	relay := rtMust(openRelay(t, t.TempDir(), session, "1.0.0"))
	observer := workFactsTestObserver("no-agent-program", workFactsWorker)
	observer.HarnessLaunch = relay.HarnessLaunchClock()
	render := func() string {
		facts := core.WorkFacts{
			Processes: scanProcessesFrom(&observer, func(string) (ProcessTable, error) {
				return ProcessTable{
					Rows:      []ProcRow{workFactsRow(107, workFactsWorker, 30_000, true)},
					Reader:    newProcessReader(workFactsDescribe),
					SampledMs: core.EpochMillis() + 60_000,
				}, nil
			}),
			Worktree: core.ObservedUnavailable[core.WorktreeFacts]("not read"),
		}
		return facts.RenderLines()[0]
	}
	const unknown = "Running processes: unavailable (the agent is not ready, so its processes cannot be told from its work)"
	rtEqual(t, render(), unknown)
	relay.setAcpReady(true)
	rtEqual(t, render(), "Running processes found in the worker's process tree or carrying this session's marker: 1")
	relay.ClearAcpReadiness()
	rtEqual(t, render(), unknown)
}

func TestLongCommandsAreRedactedAndCut(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a1B2", 12)
	text := commandText(fmt.Sprintf("curl -H token:%s\n  --data %s", secret, strings.Repeat("word ", 100)))
	if strings.Contains(text, secret) || strings.Contains(text, "\n") {
		t.Fatal(text)
	}
	if utf8.RuneCountInString(text) != core.CommandChars+1 || !strings.HasSuffix(text, "…") {
		t.Fatal(text)
	}
}

// workFactsGit runs Git in directory with a fixed identity.
func workFactsGit(t *testing.T, directory string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	output, err := core.RunWithInput(command, nil)
	if err != nil || !output.Status.Success() {
		t.Fatalf("git %v: %v %s", args, err, output.Stderr)
	}
}

func workFactsKnownTree(t *testing.T, observed core.Observed[core.WorktreeFacts]) core.WorktreeFacts {
	t.Helper()
	if observed.Value == nil {
		t.Fatalf("worktree unavailable: %s", observed.Reason)
	}
	return *observed.Value
}

func workFactsWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o666); err != nil {
		t.Fatal(err)
	}
}

// Git writes more than a pipe holds when thousands of paths are dirty, so
// a collector that writes before it reads, or that stops at the first
// buffer, shows up here.
func TestWorktreeCountsThousandsOfDirtyPathsExactlyAndShowsEight(t *testing.T) {
	directory := t.TempDir()
	workFactsGit(t, directory, "init", "-q", "-b", "task")
	workFactsWrite(t, filepath.Join(directory, "tracked.txt"), "one\n")
	workFactsGit(t, directory, "add", "tracked.txt")
	workFactsGit(t, directory, "commit", "-qm", "Fix parser, with unicode: naïve")
	workFactsWrite(t, filepath.Join(directory, "tracked.txt"), "two\n")
	for index := 0; index < 5000; index++ {
		workFactsWrite(t, filepath.Join(directory, fmt.Sprintf("untracked-file-with-a-long-name-%05d.txt", index)), "")
	}
	facts := workFactsKnownTree(t, core.ReadWorktree(context.Background(), &ObserverChildren{}, "git", directory))
	if facts.Changed != 5001 || facts.Modified != 1 || facts.Untracked != 5000 {
		t.Fatalf("%+v", facts)
	}
	if len(facts.Shown) != core.ShownPaths || facts.Omitted != 5001-8 {
		t.Fatalf("%+v", facts)
	}
	if facts.Branch == nil || *facts.Branch != "task" {
		t.Fatal(facts.Branch)
	}
	head := facts.Head
	if head == nil || len(head.Sha) != 40 {
		t.Fatalf("%+v", head)
	}
}

func TestADirectoryThatIsNotARepositoryIsUnavailableNotClean(t *testing.T) {
	// The reason is Git's own message, which Git translates; the assertion
	// below is about the English one, so ask Git for English whatever the
	// host's locale is. the observer's Git read keeps the user's locale, as in Rust.
	t.Setenv("LC_ALL", "C")
	t.Setenv("LANGUAGE", "en")
	observed := core.ReadWorktree(context.Background(), &ObserverChildren{}, "git", t.TempDir())
	if observed.Value != nil {
		t.Fatalf("reported %+v for a directory outside any repository", *observed.Value)
	}
	if !strings.Contains(observed.Reason, "not a git repository") {
		t.Fatal(observed.Reason)
	}
}

func TestRenamesAndPathsWithSpacesAreOneChangeEach(t *testing.T) {
	directory := t.TempDir()
	workFactsGit(t, directory, "init", "-q")
	workFactsWrite(t, filepath.Join(directory, "old name.txt"), "content that is long enough to be a rename\n")
	workFactsGit(t, directory, "add", ".")
	workFactsGit(t, directory, "commit", "-qm", "first")
	workFactsGit(t, directory, "mv", "old name.txt", "new name.txt")
	facts := workFactsKnownTree(t, core.ReadWorktree(context.Background(), &ObserverChildren{}, "git", directory))
	if facts.Changed != 1 || facts.Shown[0].Status != "R" || facts.Shown[0].Path != "new name.txt" {
		t.Fatalf("%+v", facts)
	}
}

// workFactsTestObserver is an observer whose Git must never run.
func workFactsTestObserver(session string, worker uint32) WorkObserver {
	observer := WorkObserver{
		SessionID:     session,
		WorkerPID:     worker,
		Directory:     "/nonexistent",
		Git:           "/nonexistent/git-must-not-run",
		HarnessLaunch: new(atomic.Pointer[harnessLaunchRecord]),
		Children:      &ObserverChildren{},
	}
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: core.EpochMillis(), bridgeStart: workFactsFirstLaunch})
	return observer
}

func workFactsShownPids(processes *core.ProcessFacts) []uint32 {
	var pids []uint32
	for _, process := range processes.Shown {
		pids = append(pids, process.Pid)
	}
	return pids
}

func workFactsNumberedReader() ProcessReader {
	return newProcessReader(func(row *ProcRow) Described {
		return Described{Command: fmt.Sprintf("process %d", row.Pid), Identity: fmt.Sprintf("boot:%d", row.Pid)}
	})
}

// workFactsFirstLaunch is a worker's first bridge, started long before the
// processes of a table.
var workFactsFirstLaunch = bridgeStart{BeganMs: 1, FirstBeganMs: 1}

// Process ages and the harness's age are measured at one instant. A helper
// that started just before the harness was configured stays a helper
// however long the rest of the scan takes; the slow scan used to age the
// harness past the helper and report it as the agent's work.
func TestASlowScanDoesNotTurnAHelperIntoTheAgentsWork(t *testing.T) {
	worker := uint32(4_000_000)
	observer := workFactsTestObserver("one-sampling-instant", worker)
	sampledMs := core.EpochMillis()
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: sampledMs - 1_000, bridgeStart: workFactsFirstLaunch})
	row := func(pid uint32, ageMs int64) ProcRow {
		return ProcRow{Pid: pid, Ppid: worker, AgeMs: ageMs, Marker: WorkFactsMarkerAbsent}
	}
	facts := scanProcessesFrom(&observer, func(string) (ProcessTable, error) {
		// 11 started 50 ms before the harness was configured, 12 after.
		rows := []ProcRow{row(11, 1_050), row(12, 500)}
		// The rest of the scan: reading what the survivors are.
		time.Sleep(300 * time.Millisecond)
		return ProcessTable{Rows: rows, Reader: workFactsNumberedReader(), SampledMs: sampledMs, ResolutionMs: 0}, nil
	})
	if facts.Value == nil {
		t.Fatal(facts.Reason)
	}
	if pids := workFactsShownPids(facts.Value); !slices.Equal(pids, []uint32{12}) {
		t.Fatalf("%v %+v", pids, *facts.Value)
	}
}

func TestUntrackedDirectoriesAreExpandedWhateverTheRepositoryConfigures(t *testing.T) {
	directory := t.TempDir()
	workFactsGit(t, directory, "init", "-q")
	workFactsGit(t, directory, "config", "status.showUntrackedFiles", "no")
	if err := os.Mkdir(filepath.Join(directory, "newdir"), 0o777); err != nil {
		t.Fatal(err)
	}
	workFactsWrite(t, filepath.Join(directory, "newdir/a.txt"), "a\n")
	workFactsWrite(t, filepath.Join(directory, "newdir/b.txt"), "b\n")
	facts := workFactsKnownTree(t, core.ReadWorktree(context.Background(), &ObserverChildren{}, "git", directory))
	if facts.Changed != 2 || facts.Untracked != 2 {
		t.Fatalf("%+v", facts)
	}
	var paths []string
	for _, path := range facts.Shown {
		paths = append(paths, path.Path)
	}
	if !slices.Equal(paths, []string{"newdir/a.txt", "newdir/b.txt"}) {
		t.Fatal(paths)
	}
}

func TestAProcessWhoseEnvironmentCannotBeReadIsCountedNotOmitted(t *testing.T) {
	rows := workFactsBusyTable()
	unreadable := workFactsRow(400, 1, 15_000, false)
	unreadable.Marker = WorkFactsMarkerUnreadable
	rows = append(rows, unreadable)
	// One inside the harness's tree needs no marker to be attributed.
	inTree := workFactsRow(401, 105, 15_000, false)
	inTree.Marker = WorkFactsMarkerUnreadable
	rows = append(rows, inTree)
	scan := workFactsContext("/bin/hel")
	facts := selectProcesses(rows, &scan, workFactsDescribe)
	if facts.Unattributed != 1 || facts.Running != 13 {
		t.Fatalf("%+v", facts)
	}
	for _, identity := range facts.Identities {
		if identity.Pid == 400 {
			t.Fatal("the unreadable process outside the tree was attributed")
		}
	}
}

func TestARealLongPathIsStoredExactlyAsGitReportedIt(t *testing.T) {
	directory := t.TempDir()
	workFactsGit(t, directory, "init", "-q")
	long := "src/a-very-long-ordinary-file-name-with-more-than-twenty-four-characters.rs"
	spaced := "docs/notes  with   spaces.md"
	for _, dir := range []string{"src", "docs"} {
		if err := os.MkdirAll(filepath.Join(directory, dir), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	workFactsWrite(t, filepath.Join(directory, long), "")
	workFactsWrite(t, filepath.Join(directory, spaced), "")
	facts := workFactsKnownTree(t, core.ReadWorktree(context.Background(), &ObserverChildren{}, "git", directory))
	var paths []string
	for _, path := range facts.Shown {
		paths = append(paths, path.Path)
	}
	if !slices.Equal(paths, []string{spaced, long}) {
		t.Fatal(paths)
	}
}

// The scan and the Git reads of a capture overlap: each waits on a barrier
// that only the other side releases, so the capture finishes only if both
// run at once. (The outer deadline only turns a regression into a failure
// instead of a hang.)
func TestACaptureRunsTheScanAndTheTreeReadTogether(t *testing.T) {
	var barrier sync.WaitGroup
	barrier.Add(2)
	meet := func() {
		barrier.Done()
		barrier.Wait()
	}
	finished := make(chan core.WorkFacts, 1)
	go func() {
		finished <- captureFrom(
			func() core.Observed[core.ProcessFacts] {
				meet()
				return core.ObservedUnavailable[core.ProcessFacts]("a fake scan")
			},
			func() core.Observed[core.WorktreeFacts] {
				meet()
				return core.ObservedUnavailable[core.WorktreeFacts]("a fake tree read")
			},
		)
	}()
	select {
	case facts := <-finished:
		if facts.Processes.Known() != nil || facts.Worktree.Known() != nil {
			t.Fatalf("%+v", facts)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the two reads did not run together")
	}
}

// The ages of a table can be coarser than the harness's readiness age, here
// whole seconds, so a process that started near readiness reads younger or
// older than it is. Uncertainty reports the process: one that started within
// the resolution of readiness counts as the agent's work, and only one that
// started clearly before it is a helper.
//
// After a restart of the harness, its helpers are also under the new bridge.
// Anything else may have been left by the earlier launch, or started by what
// that launch left, unless it ran clearly before the worker's first launch.
// The bridge can start within the resolution of its own readiness and is known
// by its process ID.
func TestAProcessNearReadinessCountsAsWorkAtWholeSecondResolution(t *testing.T) {
	worker := uint32(4_000_000)
	observer := workFactsTestObserver("whole-second-ages", worker)
	sampledMs := core.EpochMillis()
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: sampledMs - 10_000, bridgeStart: bridgeStart{BeganMs: sampledMs - 20_000, FirstBeganMs: sampledMs - 60_000, BridgePID: 30}})
	row := func(pid, parent uint32, ageMs int64) ProcRow {
		return ProcRow{Pid: pid, Ppid: parent, AgeMs: ageMs, Marker: WorkFactsMarkerAbsent}
	}
	facts := scanProcessesFrom(&observer, func(string) (ProcessTable, error) {
		return ProcessTable{
			// Readiness was 10 s ago. 11, 12 and 13 are under the bridge 30:
			// 11 started 3 s before readiness, 12 started 0.5 s after it
			// (9.5 s old, shown as 9 s), 13 started 0.3 s before it (10.3 s
			// old, shown as 10 s). The launch began 20 s ago and the
			// worker's first 60 s ago: 21 was left by the earlier launch, 22
			// was started by something it left while the new bridge was
			// getting ready, 23 may have been left, and 24 ran before any
			// agent did.
			Rows: []ProcRow{
				row(30, worker, 20_000), row(11, 30, 13_000), row(12, 30, 9_000), row(13, 30, 10_000),
				row(21, worker, 40_000), row(22, worker, 13_000), row(23, worker, 60_000), row(24, worker, 61_000),
			},
			Reader:       workFactsNumberedReader(),
			SampledMs:    sampledMs,
			ResolutionMs: 1_000,
		}, nil
	})
	if facts.Value == nil {
		t.Fatal(facts.Reason)
	}
	pids := workFactsShownPids(facts.Value)
	slices.Sort(pids)
	if !slices.Equal(pids, []uint32{12, 13, 21, 22, 23}) {
		t.Fatalf("%v %+v", pids, *facts.Value)
	}

	// A bridge that was ready within a second of its start.
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: sampledMs - 10_000, bridgeStart: bridgeStart{BeganMs: sampledMs - 10_400, FirstBeganMs: sampledMs - 10_400, BridgePID: 30}})
	facts = scanProcessesFrom(&observer, func(string) (ProcessTable, error) {
		return ProcessTable{Rows: []ProcRow{row(30, worker, 10_000)}, Reader: workFactsNumberedReader(), SampledMs: sampledMs, ResolutionMs: 1_000}, nil
	})
	if facts.Value == nil || facts.Value.Running != 0 {
		t.Fatalf("the bridge counts as the agent's work: %+v", facts)
	}
}

// A busy Codex-like tree: the harness timeline (ready 700 s ago,
// whole-second resolution) against the agent's work in one table.
// Ownership is per process: the declared lazy helper stays out, the
// agent's shell under the harness stays in, and so does everything under
// that shell.
func TestHarnessOwnedHelpersAreNotTheAgentsWork(t *testing.T) {
	const root = "/harness/root"
	described := map[uint32]Described{
		101: {Command: "supervisor", Exe: workFactsPtr("/bin/supervisor"), Identity: "boot:101"},
		105: {Command: "codex app-server", Exe: workFactsPtr(root + "/node_modules/.bin/codex"), Identity: "boot:105"},
		// Lazily spawned by codex on its first exec tool call: born after
		// readiness, during a tool, running the install's declared helper.
		110: {Command: root + "/codex-code-mode-host --listen grpc+stdio://", Exe: workFactsPtr(root + "/node_modules/@openai/codex-linux-x64/vendor/linux-x64/bin/codex-code-mode-host"), ExeAuthoritative: true, Identity: "boot:110"},
		// A post-turn-looking cluster that is no declared helper: with no
		// quiet rule left, processes like these are reported (the rename
		// at session open stops the real ones arising at all).
		111: {Command: "bash -lc snapshot", Exe: workFactsPtr("/bin/bash"), Identity: "boot:111"},
		112: {Command: "sh git-wrapper", Exe: workFactsPtr("/bin/sh"), Identity: "boot:112"},
		113: {Command: "git rev-parse HEAD", Exe: workFactsPtr("/usr/bin/git"), Identity: "boot:113"},
		// Exit confirmed between the table read and the re-read.
		114: {Command: "", Exe: nil, Identity: "", Gone: true},
		120: {Command: "bash -lc cargo build", Exe: workFactsPtr("/bin/bash"), Identity: "boot:120"},
		121: {Command: "cargo build", Exe: workFactsPtr("/usr/bin/cargo"), Identity: "boot:121"},
		122: {Command: root + "/bin/tool", Exe: workFactsPtr(root + "/bin/tool"), Identity: "boot:122"},
		123: {Command: "sleep 60", Exe: workFactsPtr("/usr/bin/sleep"), Identity: "boot:123"},
		124: {Command: "sleep 61", Exe: workFactsPtr("/usr/bin/sleep"), Identity: "boot:124"},
		126: {Command: "bash -lc late", Exe: workFactsPtr("/bin/bash"), Identity: "boot:126"},
		127: {Command: "bash -lc during-capture", Exe: workFactsPtr("/bin/bash"), Identity: "boot:127"},
		// The agent's own shell exec'd the managed harness binary: an
		// in-root exe under a harness parent, but not a declared lazy
		// helper — the agent's work even with its tool in flight.
		128: {Command: root + "/node_modules/.bin/codex exec build", Exe: workFactsPtr(root + "/node_modules/.bin/codex"), ExeAuthoritative: true, Identity: "boot:128"},
		// Identity unreadable for a reason that does not confirm exit:
		// the process is live and stays reported.
		129: {Command: "sleep 63", Exe: workFactsPtr("/usr/bin/sleep"), Identity: ""},
		300: {Command: "sleep 62", Exe: workFactsPtr("/usr/bin/sleep"), Identity: "boot:300"},
	}
	rows := []ProcRow{
		workFactsRow(101, workFactsWorker, 800_000, true),
		workFactsRow(105, 101, 800_000, true),
		workFactsRow(110, 105, 300_000, true),
		workFactsRow(111, 105, 3_000, true),
		workFactsRow(112, 111, 2_900, true),
		workFactsRow(113, 112, 2_800, true),
		workFactsRow(114, 105, 20_000, true),
		workFactsRow(120, 105, 30_000, true),
		workFactsRow(121, 120, 29_000, true),
		workFactsRow(122, 120, 28_000, true),
		// Orphaned onto the worker, the subreaper: the worker owns
		// nothing, however it was born.
		workFactsRow(123, workFactsWorker, 100, true),
		workFactsRow(124, 120, 100, true),
		workFactsRow(126, 105, 4_500, true),
		workFactsRow(127, 105, 100, true),
		// Born during a tool, running the managed harness binary itself.
		workFactsRow(128, 105, 30_000, true),
		// Live, but its identity would not re-read.
		workFactsRow(129, 105, 25_000, true),
		workFactsRow(300, 1, 20_000, true),
	}
	describe := func(row *ProcRow) Described { return described[row.Pid] }
	scan := ScanContext{
		WorkerPID:        workFactsWorker,
		HarnessAgeMs:     700_000,
		Launch:           workFactsFirstLaunch,
		HarnessRoot:      root,
		HarnessHelpers:   []core.LazyHelper{{Exe: "codex-code-mode-host"}},
		ResolutionMs:     1_000,
		OwnExe:           workFactsPtr("/bin/mj-worker"),
		ObserverChildren: map[uint32]struct{}{},
	}
	reported := func(scan *ScanContext) []uint32 {
		facts := selectProcesses(rows, scan, describe)
		pids := make([]uint32, 0, len(facts.Identities))
		for _, identity := range facts.Identities {
			pids = append(pids, identity.Pid)
		}
		slices.Sort(pids)
		return pids
	}
	// The declared helper and the confirmed-gone process out; the
	// agent's shell and its cargo, the install-root executable it ran
	// itself, the orphan, the exec'd harness binary, the live process
	// whose identity would not re-read and the detached process in.
	if got, want := reported(&scan), []uint32{111, 112, 113, 120, 121, 122, 123, 124, 126, 127, 128, 129, 300}; !slices.Equal(got, want) {
		t.Fatalf("with root: got %v, want %v", got, want)
	}
	// An unknown install root proves no provenance: the lazy helper is
	// reported too.
	noRoot := scan
	noRoot.HarnessRoot = ""
	if got, want := reported(&noRoot), []uint32{110, 111, 112, 113, 120, 121, 122, 123, 124, 126, 127, 128, 129, 300}; !slices.Equal(got, want) {
		t.Fatalf("no root: got %v, want %v", got, want)
	}
}

// Muse's reviewer host is another `muse serve`, started by the muse-acp
// binary after readiness; the same binary is the sandbox wrapper of every tool
// command and the agent can run it. Only a `muse` that muse-acp itself started
// is the harness's own: wrappers, the command inside them and a muse the agent
// ran (as a shell's last command it replaces the shell, so it keeps the
// shell's harness-owned parent) stay the agent's work.
func TestMuseHostsStartedByTheBridgeAreNotTheAgentsWork(t *testing.T) {
	const root = "/harness/muse"
	const bridge = "/cache/npx/node_modules/@brokkai/muse-acp/native/x86_64-unknown-linux-gnu/muse-acp"
	museExe := workFactsPtr(root + "/bin/muse")
	described := map[uint32]Described{
		101: {Command: "supervisor", Exe: workFactsPtr("/bin/supervisor"), Identity: "boot:101"},
		105: {Command: bridge, Exe: workFactsPtr(bridge), ExeAuthoritative: true, Identity: "boot:105"},
		// The main host, before readiness.
		106: {Command: root + "/bin/muse serve --trust-workspace", Exe: museExe, ExeAuthoritative: true, Identity: "boot:106"},
		// The reviewer host, started at a session's first turn, and a main
		// host the bridge restarted.
		110: {Command: root + `/bin/muse serve -c reasoning_effort="low" --no-session-log --disable-write --disable-shell`, Exe: museExe, ExeAuthoritative: true, Identity: "boot:110"},
		111: {Command: root + "/bin/muse serve --trust-workspace", Exe: museExe, ExeAuthoritative: true, Identity: "boot:111"},
		// A tool command: the shell, the sandbox wrapper chain (the muse
		// binary again) and the command inside it.
		120: {Command: "/bin/sh -c cargo build", Exe: workFactsPtr("/bin/sh"), ExeAuthoritative: true, Identity: "boot:120"},
		121: {Command: "/proc/self/exe --tbh-bwrap-kind embedded", Exe: museExe, ExeAuthoritative: true, Identity: "boot:121"},
		122: {Command: "/proc/self/exe __tbh_internal_bwrap --new-session", Exe: museExe, ExeAuthoritative: true, Identity: "boot:122"},
		123: {Command: "cargo build", Exe: workFactsPtr("/usr/bin/cargo"), ExeAuthoritative: true, Identity: "boot:123"},
		// The agent ran the managed binary: as the shell's last command it
		// took the shell's place under the main host, or it runs under the
		// shell.
		124: {Command: root + "/bin/muse serve --port 9", Exe: museExe, ExeAuthoritative: true, Identity: "boot:124"},
		125: {Command: root + "/bin/muse serve --port 9", Exe: museExe, ExeAuthoritative: true, Identity: "boot:125"},
		// Not proven: an executable read from listing text, and one outside
		// the install.
		126: {Command: root + "/bin/muse serve", Exe: museExe, Identity: "boot:126"},
		127: {Command: "/usr/local/bin/muse serve", Exe: workFactsPtr("/usr/local/bin/muse"), ExeAuthoritative: true, Identity: "boot:127"},
	}
	rows := []ProcRow{
		workFactsRow(101, workFactsWorker, 800_000, true),
		workFactsRow(105, 101, 800_000, true),
		workFactsRow(106, 105, 799_000, true),
		workFactsRow(110, 105, 300_000, true),
		workFactsRow(111, 105, 5_000, true),
		workFactsRow(120, 106, 30_000, true),
		workFactsRow(121, 106, 29_000, true),
		workFactsRow(122, 121, 28_000, true),
		workFactsRow(123, 122, 27_000, true),
		workFactsRow(124, 106, 20_000, true),
		workFactsRow(125, 120, 20_000, true),
		workFactsRow(126, 105, 20_000, true),
		workFactsRow(127, 105, 20_000, true),
	}
	describe := func(row *ProcRow) Described { return described[row.Pid] }
	scan := ScanContext{
		WorkerPID:        workFactsWorker,
		HarnessAgeMs:     700_000,
		Launch:           workFactsFirstLaunch,
		HarnessRoot:      root,
		HarnessHelpers:   core.HarnessKindMuse.LazyHelpers(),
		ResolutionMs:     1_000,
		OwnExe:           workFactsPtr("/bin/mj-worker"),
		ObserverChildren: map[uint32]struct{}{},
	}
	reported := func(scan *ScanContext) []uint32 {
		facts := selectProcesses(rows, scan, describe)
		pids := make([]uint32, 0, len(facts.Identities))
		for _, identity := range facts.Identities {
			pids = append(pids, identity.Pid)
		}
		slices.Sort(pids)
		return pids
	}
	if got, want := reported(&scan), []uint32{120, 121, 122, 123, 124, 125, 126, 127}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	// A parent whose executable is not authoritatively known proves nothing.
	unproven := described[105]
	unproven.ExeAuthoritative = false
	described[105] = unproven
	if got, want := reported(&scan), []uint32{110, 111, 120, 121, 122, 123, 124, 125, 126, 127}; !slices.Equal(got, want) {
		t.Fatalf("unproven parent: got %v, want %v", got, want)
	}
}

// The Windows reader reports the image path, with its extension and the case
// the file has; a declared helper has neither, and Linux file names are exact.
func TestHelperProvenanceFollowsTheNamingRuleOfThePlatform(t *testing.T) {
	codex := []core.LazyHelper{{Exe: "codex-code-mode-host"}}
	muse := []core.LazyHelper{{Exe: "muse", Parent: "muse-acp"}}
	for _, test := range []struct {
		name    string
		exe     string
		parent  string
		root    string
		helpers []core.LazyHelper
		windows bool
		want    bool
	}{
		{"extension on Windows", `C:\cache\codex\bin\codex-code-mode-host.exe`, "", `C:\cache\codex`, codex, true, true},
		{"upper case on Windows", `C:\CACHE\CODEX\BIN\CODEX-CODE-MODE-HOST.EXE`, "", `c:\cache\codex`, codex, true, true},
		{"no extension on Windows", `C:\cache\codex\bin\codex-code-mode-host`, "", `C:\cache\codex`, codex, true, true},
		{"other helper on Windows", `C:\cache\codex\bin\codex.exe`, "", `C:\cache\codex`, codex, true, false},
		{"outside the root on Windows", `C:\other\codex-code-mode-host.exe`, "", `C:\cache\codex`, codex, true, false},
		{"parent on Windows", `C:\cache\muse\bin\muse.exe`, `C:\npx\MUSE-ACP.EXE`, `C:\cache\muse`, muse, true, true},
		{"other parent on Windows", `C:\cache\muse\bin\muse.exe`, `C:\cache\muse\bin\muse.exe`, `C:\cache\muse`, muse, true, false},
		{"extension is not stripped elsewhere", "/cache/codex/bin/codex-code-mode-host.exe", "", "/cache/codex", codex, false, false},
		{"case is exact elsewhere", "/cache/codex/bin/CODEX-CODE-MODE-HOST", "", "/cache/codex", codex, false, false},
		{"case of the root is exact elsewhere", "/Cache/codex/bin/codex-code-mode-host", "", "/cache/codex", codex, false, false},
		{"exact name elsewhere", "/cache/codex/bin/codex-code-mode-host", "", "/cache/codex", codex, false, true},
		{"parent elsewhere", "/cache/muse/bin/muse", "/npx/muse-acp", "/cache/muse", muse, false, true},
		{"parent extension elsewhere", "/cache/muse/bin/muse", "/npx/muse-acp.exe", "/cache/muse", muse, false, false},
	} {
		var parent *string
		if test.parent != "" {
			parent = &test.parent
		}
		if got := workFactsProvenance(test.exe, parent, test.root, test.helpers, test.windows); got != test.want {
			t.Errorf("%s: got %v, want %v", test.name, got, test.want)
		}
	}
	// A helper that names a parent is not proven without one.
	if workFactsProvenance("/cache/muse/bin/muse", nil, "/cache/muse", muse, false) {
		t.Error("a helper that names its parent is proven without it")
	}
}

func workFactsPtr(s string) *string { return &s }

// The scan reads readiness, the install root and its declared helpers
// from the one launch record the relay writes.
func TestAScanReadsTheInstallRootFromTheSharedOwner(t *testing.T) {
	worker := uint32(4_000_000)
	observer := workFactsTestObserver("shared-owner", worker)
	sampledMs := core.EpochMillis()
	root := "/harness/root"
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: sampledMs - 700_000, bridgeStart: workFactsFirstLaunch, Root: root, Helpers: []core.LazyHelper{{Exe: "codex-code-mode-host"}}})
	described := map[uint32]Described{
		11: {Command: "codex app-server", Exe: workFactsPtr(root + "/bin/codex"), Identity: "boot:11"},
		12: {Command: "code-mode-host", Exe: workFactsPtr(root + "/bin/codex-code-mode-host"), ExeAuthoritative: true, Identity: "boot:12"},
		13: {Command: "bash -lc snapshot", Exe: workFactsPtr("/bin/bash"), Identity: "boot:13"},
		14: {Command: "bash -lc cargo build", Exe: workFactsPtr("/bin/bash"), Identity: "boot:14"},
	}
	row := func(pid, ppid uint32, ageMs int64) ProcRow {
		return ProcRow{Pid: pid, Ppid: ppid, AgeMs: ageMs, Marker: WorkFactsMarkerAbsent}
	}
	facts := scanProcessesFrom(&observer, func(string) (ProcessTable, error) {
		return ProcessTable{
			Rows: []ProcRow{
				row(11, worker, 800_000),
				row(12, 11, 300_000),
				row(13, 11, 3_000),
				row(14, 11, 30_000),
			},
			Reader:       newProcessReader(func(row *ProcRow) Described { return described[row.Pid] }),
			SampledMs:    sampledMs,
			ResolutionMs: 1_000,
		}, nil
	})
	if facts.Value == nil {
		t.Fatal(facts.Reason)
	}
	// Longest running first: the agent's cargo build, then the snapshot
	// shell; the declared helper under codex is the harness's own.
	if pids := workFactsShownPids(facts.Value); !slices.Equal(pids, []uint32{14, 13}) {
		t.Fatalf("%v %+v", pids, *facts.Value)
	}
}

// The scan loads the launch record once, before the table: a harness
// restart that stores a new launch while the table is read cannot pair
// the old launch's readiness with the new one's root. Under the new
// launch (readiness 1 s ago, another root) process 14 — started after
// the first launch's readiness, long before the second's — would read
// as a helper, and the declared helper 12 as unproven work. Under the
// one record the scan loaded, 12 is the harness's own and 14 is work.
func TestAScanCannotMixTwoLaunchesReadinessAndRoot(t *testing.T) {
	worker := uint32(4_000_000)
	observer := workFactsTestObserver("one-launch", worker)
	sampledMs := core.EpochMillis()
	root := "/harness/root"
	observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: sampledMs - 700_000, bridgeStart: workFactsFirstLaunch, Root: root, Helpers: []core.LazyHelper{{Exe: "codex-code-mode-host"}}})
	described := map[uint32]Described{
		11: {Command: "codex app-server", Exe: workFactsPtr(root + "/bin/codex"), Identity: "boot:11"},
		12: {Command: "code-mode-host", Exe: workFactsPtr(root + "/bin/codex-code-mode-host"), ExeAuthoritative: true, Identity: "boot:12"},
		13: {Command: "bash -lc cargo build", Exe: workFactsPtr("/bin/bash"), Identity: "boot:13"},
		14: {Command: "codex app-server", Exe: workFactsPtr(root + "/bin/codex"), Identity: "boot:14"},
	}
	row := func(pid, ppid uint32, ageMs int64) ProcRow {
		return ProcRow{Pid: pid, Ppid: ppid, AgeMs: ageMs, Marker: WorkFactsMarkerAbsent}
	}
	facts := scanProcessesFrom(&observer, func(string) (ProcessTable, error) {
		// The restart stores its launch while the table is being read.
		observer.HarnessLaunch.Store(&harnessLaunchRecord{ReadyMs: sampledMs - 1_000, bridgeStart: workFactsFirstLaunch, Root: "/other/root", Helpers: []core.LazyHelper{{Exe: "codex-code-mode-host"}}})
		return ProcessTable{
			Rows: []ProcRow{
				row(11, worker, 800_000),
				row(12, 11, 100),
				row(13, 11, 100),
				// Started after the first launch's readiness, before
				// the second launch's: only the loaded record
				// reports it.
				row(14, worker, 500_000),
			},
			Reader:       newProcessReader(func(row *ProcRow) Described { return described[row.Pid] }),
			SampledMs:    sampledMs,
			ResolutionMs: 0,
		}, nil
	})
	if facts.Value == nil {
		t.Fatal(facts.Reason)
	}
	if pids := workFactsShownPids(facts.Value); !slices.Equal(pids, []uint32{14, 13}) {
		t.Fatalf("%v %+v", pids, *facts.Value)
	}
}
