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

	acpschema "github.com/BrokkAi/acp-go/schema"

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
	age := int64(700_000)
	return ScanContext{
		WorkerPID:        workFactsWorker,
		HarnessAgeMs:     &age,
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

func TestNothingIsAgentWorkBeforeTheHarnessIsConfigured(t *testing.T) {
	scan := workFactsContext("/bin/hel")
	scan.HarnessAgeMs = nil
	facts := selectProcesses(workFactsBusyTable(), &scan, workFactsDescribe)
	// Only the process outside the harness tree remains.
	if facts.Running != 1 || facts.Shown[0].Pid != 300 {
		t.Fatalf("%+v", facts)
	}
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
	return WorkObserver{
		SessionID:      session,
		WorkerPID:      worker,
		Directory:      "/nonexistent",
		Git:            "/nonexistent/git-must-not-run",
		HarnessReadyMs: new(atomic.Int64),
		Children:       &ObserverChildren{},
	}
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

// Process ages and the harness's age are measured at one instant. A helper
// that started just before the harness was configured stays a helper
// however long the rest of the scan takes; the slow scan used to age the
// harness past the helper and report it as the agent's work.
func TestASlowScanDoesNotTurnAHelperIntoTheAgentsWork(t *testing.T) {
	worker := uint32(4_000_000)
	observer := workFactsTestObserver("one-sampling-instant", worker)
	sampledMs := core.EpochMillis()
	observer.HarnessReadyMs.Store(sampledMs - 1_000)
	row := func(pid uint32, ageMs int64) ProcRow {
		return ProcRow{Pid: pid, Ppid: worker, AgeMs: ageMs, Marker: WorkFactsMarkerAbsent}
	}
	facts := scanProcessesFrom(&observer, func(string) (ProcessTable, error) {
		// 11 started 50 ms before the harness was configured, 12 after.
		rows := []ProcRow{row(11, 1_050), row(12, 500)}
		// The rest of the scan: reading what the survivors are.
		time.Sleep(300 * time.Millisecond)
		return ProcessTable{Rows: rows, Reader: workFactsNumberedReader(), SampledMs: sampledMs, ResolutionMs: 0}, nil
	}, 0)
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

// ps etime is whole seconds while the harness's readiness age is in
// milliseconds, so a process that started near readiness reads younger or
// older than it is. Uncertainty reports the process: one that started within
// the resolution of readiness counts as the agent's work, and only one that
// started clearly before it is a helper.
func TestAProcessNearReadinessCountsAsWorkAtWholeSecondResolution(t *testing.T) {
	worker := uint32(4_000_000)
	observer := workFactsTestObserver("whole-second-ages", worker)
	sampledMs := core.EpochMillis()
	observer.HarnessReadyMs.Store(sampledMs - 10_000)
	row := func(pid uint32, ageMs int64) ProcRow {
		return ProcRow{Pid: pid, Ppid: worker, AgeMs: ageMs, Marker: WorkFactsMarkerAbsent}
	}
	facts := scanProcessesFrom(&observer, func(string) (ProcessTable, error) {
		return ProcessTable{
			// Readiness was 10 s ago. 11 started 3 s before it, 12 started
			// 0.5 s after it (9.5 s old, shown as 9 s), 13 started 0.3 s
			// before it (10.3 s old, shown as 10 s).
			Rows:         []ProcRow{row(11, 13_000), row(12, 9_000), row(13, 10_000)},
			Reader:       workFactsNumberedReader(),
			SampledMs:    sampledMs,
			ResolutionMs: 1_000,
		}, nil
	}, 0)
	if facts.Value == nil {
		t.Fatal(facts.Reason)
	}
	pids := workFactsShownPids(facts.Value)
	slices.Sort(pids)
	if !slices.Equal(pids, []uint32{12, 13}) {
		t.Fatalf("%v %+v", pids, *facts.Value)
	}
}

// A busy Codex-like tree: the harness timeline (ready 700 s ago, tool
// activity quiet 5 s ago, whole-second resolution) against the agent's
// work in one table. Ownership is per process: helpers the harness itself
// started stay out, the agent's shell under the harness stays in, and so
// does everything under that shell.
func TestHarnessOwnedHelpersAreNotTheAgentsWork(t *testing.T) {
	const root = "/harness/root"
	described := map[uint32]Described{
		101: {Command: "supervisor", Exe: workFactsPtr("/bin/supervisor"), Identity: "boot:101"},
		105: {Command: "codex app-server", Exe: workFactsPtr(root + "/node_modules/.bin/codex"), Identity: "boot:105"},
		// Lazily spawned by codex on its first exec tool call: born after
		// readiness, during a tool, running the install's own executable.
		110: {Command: root + "/codex-code-mode-host --listen grpc+stdio://", Exe: workFactsPtr(root + "/node_modules/@openai/codex-linux-x64/vendor/linux-x64/bin/codex-code-mode-host"), Identity: "boot:110"},
		// The post-turn cluster: no tool call was running to start these.
		111: {Command: "bash -lc snapshot", Exe: workFactsPtr("/bin/bash"), Identity: "boot:111"},
		112: {Command: "sh git-wrapper", Exe: workFactsPtr("/bin/sh"), Identity: "boot:112"},
		113: {Command: "git rev-parse HEAD", Exe: workFactsPtr("/usr/bin/git"), Identity: "boot:113"},
		// Exited between the table read and the re-read.
		114: {Command: "", Exe: nil, Identity: ""},
		120: {Command: "bash -lc cargo build", Exe: workFactsPtr("/bin/bash"), Identity: "boot:120"},
		121: {Command: "cargo build", Exe: workFactsPtr("/usr/bin/cargo"), Identity: "boot:121"},
		122: {Command: root + "/bin/tool", Exe: workFactsPtr(root + "/bin/tool"), Identity: "boot:122"},
		123: {Command: "sleep 60", Exe: workFactsPtr("/usr/bin/sleep"), Identity: "boot:123"},
		124: {Command: "sleep 61", Exe: workFactsPtr("/usr/bin/sleep"), Identity: "boot:124"},
		126: {Command: "bash -lc late", Exe: workFactsPtr("/bin/bash"), Identity: "boot:126"},
		// Born during the capture itself: its tool's announcement is
		// deferred, so the committed quiet cannot hide it.
		127: {Command: "bash -lc during-capture", Exe: workFactsPtr("/bin/bash"), Identity: "boot:127"},
		// The agent's own shell exec'd the managed harness binary: an
		// in-root exe under a harness parent, but not a declared lazy
		// helper — the agent's work even with its tool in flight.
		128: {Command: root + "/node_modules/.bin/codex exec build", Exe: workFactsPtr(root + "/node_modules/.bin/codex"), Identity: "boot:128"},
		300: {Command: "sleep 62", Exe: workFactsPtr("/usr/bin/sleep"), Identity: "boot:300"},
	}
	rows := []ProcRow{
		workFactsRow(101, workFactsWorker, 800_000, true),
		workFactsRow(105, 101, 800_000, true),
		workFactsRow(110, 105, 300_000, true),
		// The post-turn cluster: born after quiet (5 s ago) and certainly
		// before the capture began (1 s ago).
		workFactsRow(111, 105, 3_000, true),
		workFactsRow(112, 111, 2_900, true),
		workFactsRow(113, 112, 2_800, true),
		workFactsRow(114, 105, 20_000, true),
		workFactsRow(120, 105, 30_000, true),
		workFactsRow(121, 120, 29_000, true),
		workFactsRow(122, 120, 28_000, true),
		// Orphaned onto the worker, the subreaper: born after quiet, but
		// the worker owns nothing.
		workFactsRow(123, workFactsWorker, 100, true),
		// Spawned after quiet by the agent's own shell.
		workFactsRow(124, 120, 100, true),
		// Within the resolution of the quiet moment: may be the last
		// tool call's own child.
		workFactsRow(126, 105, 4_500, true),
		// Born after the capture began: the causal proof cannot reach it.
		workFactsRow(127, 105, 100, true),
		// Born during a tool, running the managed harness binary itself.
		workFactsRow(128, 105, 30_000, true),
		workFactsRow(300, 1, 20_000, true),
	}
	describe := func(row *ProcRow) Described { return described[row.Pid] }
	harnessAge := int64(700_000)
	quietAge := int64(5_000)
	captureAge := int64(1_000)
	scan := ScanContext{
		WorkerPID:        workFactsWorker,
		HarnessAgeMs:     &harnessAge,
		HarnessRoot:      root,
		HarnessHelpers:   []string{"codex-code-mode-host"},
		ToolQuietAgeMs:   &quietAge,
		CaptureAgeMs:     &captureAge,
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
	// Provenance and causal helpers out; the agent's shell, its cargo, the
	// install-root executable it ran itself, the orphan, the after-quiet
	// grandchild, the within-resolution start, the during-capture start,
	// the exec'd harness binary and the detached process in.
	if got, want := reported(&scan), []uint32{120, 121, 122, 123, 124, 126, 127, 128, 300}; !slices.Equal(got, want) {
		t.Fatalf("quiet with root: got %v, want %v", got, want)
	}
	// A tool call still in flight quiets nothing: the post-turn cluster is
	// reported, the provenance helper still is not, and the gone process
	// is still dropped.
	inFlight := scan
	inFlight.ToolQuietAgeMs = nil
	if got, want := reported(&inFlight), []uint32{111, 112, 113, 120, 121, 122, 123, 124, 126, 127, 128, 300}; !slices.Equal(got, want) {
		t.Fatalf("tool in flight: got %v, want %v", got, want)
	}
	// An unknown install root proves no provenance: the lazy helper is
	// reported, the causal cluster still is not.
	noRoot := scan
	noRoot.HarnessRoot = ""
	if got, want := reported(&noRoot), []uint32{110, 120, 121, 122, 123, 124, 126, 127, 128, 300}; !slices.Equal(got, want) {
		t.Fatalf("no root: got %v, want %v", got, want)
	}
}

func workFactsPtr(s string) *string { return &s }

// The scan reads the root and the quiet moment from the shared owners the
// relay writes, converting both wall-clock instants through the table's
// sampled instant exactly as readiness is converted.
func TestAScanReadsTheRootAndQuietMomentFromTheSharedOwners(t *testing.T) {
	worker := uint32(4_000_000)
	observer := workFactsTestObserver("shared-owners", worker)
	sampledMs := core.EpochMillis()
	observer.HarnessReadyMs.Store(sampledMs - 700_000)
	root := "/harness/root"
	observer.HarnessInstallRoot = new(atomic.Pointer[harnessInstallRoot])
	observer.HarnessInstallRoot.Store(&harnessInstallRoot{Root: root, Helpers: []string{"codex-code-mode-host"}})
	tools := &core.ToolsInFlight{}
	observer.Tools = tools
	pending := acpschema.ToolCallStatusPending
	tools.ObserveForOwnerRecorded(&acpschema.SessionUpdate{
		Kind:     acpschema.SessionUpdateKindToolCall,
		ToolCall: &acpschema.ToolCall{ToolCallID: "t1", Title: "bash", Status: &pending},
	}, sampledMs-20_000, sampledMs-20_000, core.ForegroundOwnerUnowned{})
	completed := acpschema.ToolCallStatusCompleted
	tools.ObserveForOwnerRecorded(&acpschema.SessionUpdate{
		Kind:           acpschema.SessionUpdateKindToolCallUpdate,
		ToolCallUpdate: &acpschema.ToolCallUpdate{ToolCallID: "t1", Status: &completed},
	}, sampledMs-20_000, sampledMs-5_000, core.ForegroundOwnerUnowned{})
	described := map[uint32]Described{
		11: {Command: "codex app-server", Exe: workFactsPtr(root + "/bin/codex"), Identity: "boot:11"},
		12: {Command: "code-mode-host", Exe: workFactsPtr(root + "/bin/codex-code-mode-host"), Identity: "boot:12"},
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
				// Born after quiet (5 s ago), certainly before the
				// capture began (1 s ago): the harness's own.
				row(13, 11, 3_000),
				row(14, 11, 30_000),
			},
			Reader:       newProcessReader(func(row *ProcRow) Described { return described[row.Pid] }),
			SampledMs:    sampledMs,
			ResolutionMs: 1_000,
		}, nil
	}, sampledMs-1_000)
	if facts.Value == nil {
		t.Fatal(facts.Reason)
	}
	if pids := workFactsShownPids(facts.Value); !slices.Equal(pids, []uint32{14}) {
		t.Fatalf("%v %+v", pids, *facts.Value)
	}
}

// Before any tool call finishes, readiness itself is the quiet floor: a
// turn that ran no tools went quiet when the harness was configured, so
// the harness's own post-turn processes (the title-thread cluster) are
// still excluded, while a process from the readiness resolution band and
// one orphaned onto the worker stay reported. A finish recorded before
// this configuration never beats the floor.
func TestAScanWithoutAnyRecordedFinishGoesQuietAtReadiness(t *testing.T) {
	worker := uint32(4_000_000)
	observer := workFactsTestObserver("readiness-floor", worker)
	sampledMs := core.EpochMillis()
	observer.HarnessReadyMs.Store(sampledMs - 700_000)
	tools := &core.ToolsInFlight{}
	observer.Tools = tools
	// A stale finish from a previous connection, long before readiness.
	pending := acpschema.ToolCallStatusPending
	tools.ObserveForOwnerRecorded(&acpschema.SessionUpdate{
		Kind:     acpschema.SessionUpdateKindToolCall,
		ToolCall: &acpschema.ToolCall{ToolCallID: "old", Title: "old", Status: &pending},
	}, sampledMs-900_000, sampledMs-900_000, core.ForegroundOwnerUnowned{})
	completed := acpschema.ToolCallStatusCompleted
	tools.ObserveForOwnerRecorded(&acpschema.SessionUpdate{
		Kind:           acpschema.SessionUpdateKindToolCallUpdate,
		ToolCallUpdate: &acpschema.ToolCallUpdate{ToolCallID: "old", Status: &completed},
	}, sampledMs-900_000, sampledMs-900_000, core.ForegroundOwnerUnowned{})
	described := map[uint32]Described{
		11: {Command: "codex app-server", Exe: workFactsPtr("/bin/codex"), Identity: "boot:11"},
		12: {Command: "bash -lc snapshot", Exe: workFactsPtr("/bin/bash"), Identity: "boot:12"},
		13: {Command: "bash -lc band", Exe: workFactsPtr("/bin/bash"), Identity: "boot:13"},
		14: {Command: "sleep 60", Exe: workFactsPtr("/usr/bin/sleep"), Identity: "boot:14"},
	}
	row := func(pid, ppid uint32, ageMs int64) ProcRow {
		return ProcRow{Pid: pid, Ppid: ppid, AgeMs: ageMs, Marker: WorkFactsMarkerAbsent}
	}
	facts := scanProcessesFrom(&observer, func(string) (ProcessTable, error) {
		return ProcessTable{
			Rows: []ProcRow{
				row(11, worker, 800_000),
				// Born after quiet (readiness) and certainly before
				// the capture began (1 s ago): the harness's own.
				row(12, 11, 3_000),
				// Within the resolution of readiness: uncertainty
				// reports it, never hides it.
				row(13, 11, 700_500),
				// Orphaned onto the worker: reported at any birth.
				row(14, worker, 100),
			},
			Reader:       newProcessReader(func(row *ProcRow) Described { return described[row.Pid] }),
			SampledMs:    sampledMs,
			ResolutionMs: 1_000,
		}, nil
	}, sampledMs-1_000)
	if facts.Value == nil {
		t.Fatal(facts.Reason)
	}
	pids := workFactsShownPids(facts.Value)
	slices.Sort(pids)
	if !slices.Equal(pids, []uint32{13, 14}) {
		t.Fatalf("%v %+v", pids, *facts.Value)
	}
}

// A native child session's updates are journaled as native agent
// events, never as parent session updates — but the child runs in the
// same harness process and can start a tool at any moment, so while it
// runs, activity is not quiet (its lingering commands stay reported) and
// Snapshot stays exactly as if it were never recorded. Its end stamps
// the quiet moment; replay rebuilds liveness from history without
// opening anything live.
func TestNativeChildToolCallsHoldOffQuietThroughTheRelay(t *testing.T) {
	relay, err := DurableRelayOpen(t.TempDir(), "native-quiet-test", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	recordNative := func(event core.NativeAgentEvent) {
		t.Helper()
		if _, err := relay.RecordObservation(core.RelayObservationNativeAgent{Event: event}); err != nil {
			t.Fatal(err)
		}
	}
	quiet := func() bool {
		_, quiet := relay.ToolsInFlight().QuietSinceMs()
		return quiet
	}
	inProgress := acpschema.ToolCallStatusInProgress
	childCall := func(id string) acpschema.SessionUpdate {
		return acpschema.SessionUpdate{
			Kind:     acpschema.SessionUpdateKindToolCall,
			ToolCall: &acpschema.ToolCall{ToolCallID: acpschema.ToolCallId(id), Title: "bash", Status: &inProgress},
		}
	}
	recordNative(core.NativeAgentEventSpawned{SessionID: "child-1", Name: "child", Task: "build"})
	if quiet() {
		t.Fatal("quiet while a native child was running")
	}
	recordNative(core.NativeAgentEventUpdate{SessionID: "child-1", Update: childCall("child-tool")})
	if quiet() {
		t.Fatal("quiet while the native child's tool was in flight")
	}
	if got := relay.ToolsInFlight().Snapshot(); len(got) != 0 {
		t.Fatalf("Snapshot includes the native child's call: %+v", got)
	}
	before := core.EpochMillis()
	recordNative(core.NativeAgentEventState{SessionID: "child-1", State: core.NativeAgentStateCompleted})
	if finished, isQuiet := relay.ToolsInFlight().QuietSinceMs(); !isQuiet || finished < before {
		t.Fatalf("after the child ended: %d, %v; want quiet stamped at its end", finished, isQuiet)
	}
	// Replay rebuilds history: children it replays are not running now.
	recordNative(core.NativeAgentEventReplayBegin{})
	recordNative(core.NativeAgentEventSpawned{SessionID: "child-2", Name: "old", Task: "history"})
	recordNative(core.NativeAgentEventUpdate{SessionID: "child-1", Update: childCall("replayed-tool")})
	if !quiet() || len(relay.ToolsInFlight().Snapshot()) != 0 {
		t.Fatal("replay opened live native state")
	}
	recordNative(core.NativeAgentEventReplayCommit{})
	if !quiet() {
		t.Fatal("not quiet after the replay committed")
	}
	// A child confirmed running again after the replay blocks quiet
	// until it ends.
	recordNative(core.NativeAgentEventState{SessionID: "child-1", State: core.NativeAgentStateRunning})
	if quiet() {
		t.Fatal("quiet while the native child was running again")
	}
	recordNative(core.NativeAgentEventState{SessionID: "child-1", State: core.NativeAgentStateCompleted})
	if !quiet() {
		t.Fatal("not quiet after the native child ended again")
	}
}
