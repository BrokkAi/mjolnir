// Port of mj-worker/src/work_facts.rs.
//
// Worker-owned observation of what a session's agent left running and of
// its working tree, captured when a managed child's turn ends and journaled
// with the turn's outcome. WatchLiveness then republishes how many of those
// processes are still alive.
//
// The processes of a session are those that a stop of this worker ends, which
// are its descendants (the harness and everything its tools start) and the
// process groups they are in, plus any process anywhere that carries the
// session's MJ_SESSION_ID. The last set matters: a process started with
// setsid, or whose launching shell exited, has been handed to PID 1 and no
// walk of parent links finds it. The controller exports the variable to every
// harness, and tool shells pass it on. The groups matter where the variable
// cannot be read, as for the programs that come with macOS.
//
// Helpers the harness needs are not work, and they are identified by which
// processes they are, never by which program they run: the harness's bridge
// and its helper processes (an MCP server, a language runtime the bridge
// runs on) are the descendants of this worker that existed before the
// harness session was configured, and Mjolnir's own commands are processes
// of its own executable. A restart of the harness
// inside a running worker ends the bridge's process group and nothing else,
// so what the agent detached under an earlier launch is still a descendant
// of the worker, outside the tree of the bridge that runs now, and it is work.
// A descendant that started after the session was configured was
// started by the agent, even when it runs the very node the bridge runs on
// — with one exception the scan proves per process, parent first from the
// worker: a process whose parent is harness-owned is the harness's own when
// its executable is one of the harness's declared lazy helpers from this
// launch's managed install root (a helper the harness spawns lazily, on
// its first tool call — never any other installed binary, which an agent
// shell can itself exec; the proof needs the kernel's own executable
// path, so it is inactive where the reader has none — macOS, whose ps
// word is a hint the shell can rewrite). Ownership is per process, never a
// subtree: a child of a harness-owned process matching neither proof
// — the agent's shell under the harness — is work, and so are its
// descendants. Uncertainty (the install root unknown, no declared helper
// set, a start within the resolution) always
// reports the process. The worker itself owns nothing this way: processes
// orphaned onto it stay reported. A process whose exit is confirmed when
// its identity is re-read for the survivors has exited since the table was
// read and is not running, so it is dropped rather than reported with an
// empty command; any other unreadable identity keeps it reported.
//
// Names that collide with other mj-worker modules carry this module's
// prefix: WorkFactsCapture (Rust capture) and WorkFactsMarker (Rust
// Marker). The platform readers are readTable in work_facts_linux.go,
// work_facts_macos_darwin.go and work_facts_windows.go.

package worker

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// WorkObserver is everything the worker knows that the observation needs.
// Copied into each relay connection; the timestamp and the children
// registry are shared by pointer, as Rust shares them through Arc.
type WorkObserver struct {
	// SessionID is the session whose MJ_SESSION_ID marks its processes.
	SessionID string
	// WorkerPID is the worker's own process: its descendants are the
	// harness tree.
	WorkerPID uint32
	// Directory is the agent's working directory.
	Directory string
	// Git is the Git program. Only a test names another than "git".
	Git string
	// HarnessLaunch is the current harness launch — when its session was
	// configured and, for a managed launch, its install root and declared
	// lazy helpers — or nil while no harness is configured. One immutable
	// record behind one atomic: the relay stores a new one on every
	// (re)configuration, and the scan loads it once, so readiness and
	// provenance always judge the same launch.
	HarnessLaunch *atomic.Pointer[harnessLaunchRecord]
	// Children are the processes this worker has started for Mjolnir itself
	// (its Git reads and the guardian's reviewer), whichever request started
	// them, while they run.
	// Shared by every connection's copy of the observer, so a scan for one
	// request never reports the subprocess of another as the agent's work.
	Children *ObserverChildren
}

// ObserverChildren is the registry of Mjolnir's own subprocesses; the
// core owns it, because the sub-agent spawn reads the worktree through it too.
type ObserverChildren = core.ObserverChildren

// harnessLaunchRecord is one harness launch: ReadyMs is epoch
// milliseconds at which its session was configured, bridgeStart when and as
// which process its bridge started, Root its managed
// install root ("" for a launch Mjolnir did not manage, which leaves the
// provenance proof inactive) and Helpers the declared lazy helpers inside
// Root (see core.HarnessPin.LazyHelpers).
// Stored immutably behind one atomic in the relay; a scan loads the one
// record current when it starts and derives readiness, root and helpers
// from it, so a restart mid-scan cannot pair two launches' state.
type harnessLaunchRecord struct {
	ReadyMs int64
	bridgeStart
	Root    string
	Helpers []core.LazyHelper
}

// bridgeStart is the start of a launch's bridge process. The zero value is a
// launch whose start nobody recorded: nothing is then known to be its own, so
// every process under the worker is reported.
type bridgeStart struct {
	// BeganMs is epoch milliseconds just before the bridge was started.
	BeganMs int64
	// FirstBeganMs is BeganMs of the first bridge this worker started. No
	// agent ran under this worker before it, so what is older was started by
	// the worker's own preparation (a daemon left by the login shell, an
	// install).
	FirstBeganMs int64
	// BridgePID is the bridge process. A process an earlier launch left is
	// never its descendant: an orphan is adopted by the worker.
	BridgePID uint32
}

// ProcRow is one process as the platform reader sees it. Cheap fields only;
// the text of the command line and the start identity are read for the
// survivors.
type ProcRow struct {
	Pid  uint32
	Ppid uint32
	// Pgid is the process group; zero on Windows, which has none.
	Pgid uint32
	// AgeMs is the milliseconds the process has existed, on the host's
	// monotonic clock, rounded down to the table's resolution.
	AgeMs  int64
	Zombie bool
	Marker WorkFactsMarker
}

// WorkFactsMarker is Rust's work_facts::Marker (prefixed: review/hook's
// MARKER keeps the name): whether a process's environment carries this
// session's MJ_SESSION_ID.
type WorkFactsMarker int

const (
	WorkFactsMarkerPresent WorkFactsMarker = iota
	WorkFactsMarkerAbsent
	// WorkFactsMarkerUnreadable: the environment could not be read although
	// the process is the same user's (a process that forbids it, such as
	// one that is not dumpable), so whether it is this session's cannot be
	// known.
	WorkFactsMarkerUnreadable
)

type Described struct {
	// Command is the raw command line; arguments separated by one space.
	Command string
	Exe     *string
	// ExeAuthoritative is whether Exe is the OS-reported executable path
	// (Linux /proc exe link), as opposed to a path guessed from listing
	// text. Provenance requires it: the proof needs a kernel-owned path,
	// which macOS has none of without libproc, so there it is always
	// false and the provenance exception never applies.
	ExeAuthoritative bool
	Identity         string
	// Gone is whether the reader confirmed the process exited after the
	// table read (Linux: stat unreadable with ENOENT/ESRCH, or now a
	// zombie; macOS: kill(pid, 0) reports ESRCH). An identity that fails
	// to re-read for any other reason leaves Gone false: the process is
	// kept reported rather than guessed gone.
	Gone bool
}

type ScanContext struct {
	WorkerPID uint32
	// HarnessAgeMs is the age of the harness's configured session in ms.
	HarnessAgeMs int64
	// Launch is the launch's bridge and its start, on the clock of SampledMs.
	Launch bridgeStart
	// SampledMs is the instant the ages in the table were measured at.
	SampledMs int64
	// HarnessRoot is this launch's managed harness install root; "" while
	// the launch names none, which leaves the provenance exception
	// inactive.
	HarnessRoot string
	// HarnessHelpers are the declared lazy helpers for this launch's
	// harness; a process joins the provenance proof only when its
	// executable's base name is one of them and, for a helper that names a
	// parent, its parent's is that.
	HarnessHelpers []core.LazyHelper
	// ResolutionMs is the resolution of the ages in the table
	// (ProcessTable.ResolutionMs).
	ResolutionMs int64
	// OwnExe is Mjolnir's own executable: its commands are never the
	// agent's work.
	OwnExe *string
	// ObserverChildren are Mjolnir's own subprocesses; they and their
	// descendants are never the agent's work.
	ObserverChildren map[uint32]struct{}
}

// selectProcesses decides which rows are the agent's work. Pure: the
// platform readers feed it.
func selectProcesses(rows []ProcRow, scan *ScanContext, describe func(*ProcRow) Described) core.ProcessFacts {
	children, groups := map[uint32][]uint32{}, map[uint32][]uint32{}
	rowByPid := make(map[uint32]*ProcRow, len(rows))
	for index := range rows {
		row := &rows[index]
		rowByPid[row.Pid] = row
		children[row.Ppid] = append(children[row.Ppid], row.Pid)
		if row.Pgid > 1 {
			groups[row.Pgid] = append(groups[row.Pgid], row.Pid)
		}
	}
	workerGroup := uint32(0)
	if worker := rowByPid[scan.WorkerPID]; worker != nil {
		workerGroup = worker.Pgid
	}
	// reached is what stopSignalTree would signal from the seeds: them, their
	// descendants and the groups of those. The worker's own group is no sign
	// of who started a process, so it is not followed.
	reached := func(seeds ...uint32) map[uint32]struct{} {
		set, expanded := map[uint32]struct{}{}, map[uint32]struct{}{workerGroup: {}}
		for pending := seeds; len(pending) > 0; {
			pid := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			if _, seen := set[pid]; seen {
				continue
			}
			set[pid] = struct{}{}
			pending = append(pending, children[pid]...)
			if row := rowByPid[pid]; row != nil {
				// Once for each group, or a group of n would add n*n entries.
				if _, seen := expanded[row.Pgid]; !seen {
					expanded[row.Pgid] = struct{}{}
					pending = append(pending, groups[row.Pgid]...)
				}
			}
		}
		return set
	}
	seeds := []uint32{scan.WorkerPID}
	if workerGroup == scan.WorkerPID {
		// A worker that leads its group is stopped with all of it.
		seeds = append(seeds, groups[workerGroup]...)
	}
	tree := reached(seeds...)
	// Mjolnir's own subprocesses, with everything they started.
	own := reached(slices.Collect(maps.Keys(scan.ObserverChildren))...)
	// One describe per survivor: the ownership closure below and the work
	// loop both read a process, and a second read could disagree with the
	// first about one that is exiting.
	describedByPid := map[uint32]Described{}
	describeCached := func(row *ProcRow) Described {
		if described, seen := describedByPid[row.Pid]; seen {
			return described
		}
		described := describe(row)
		describedByPid[row.Pid] = described
		return described
	}
	bridge := map[uint32]struct{}{}
	if scan.Launch.BridgePID != 0 {
		bridge = reached(scan.Launch.BridgePID)
	}
	harnessOwned := workFactsHarnessOwned(rows, rowByPid, children, tree, own, bridge, scan, describeCached)
	type workItem struct {
		row       *ProcRow
		described Described
		detached  bool
	}
	var work []workItem
	unattributed := uint32(0)
	for index := range rows {
		row := &rows[index]
		if _, mine := own[row.Pid]; row.Pid == scan.WorkerPID || row.Zombie || mine {
			continue
		}
		_, inTree := tree[row.Pid]
		if !inTree && row.Marker == WorkFactsMarkerUnreadable {
			// Out of the worker's reach and not readable: it may be work the
			// agent detached, and it is counted rather than left out.
			if unattributed < math.MaxUint32 {
				unattributed++
			}
			continue
		}
		if !inTree && row.Marker != WorkFactsMarkerPresent {
			continue
		}
		// Harness-owned processes are not the agent's work, by either
		// proof in workFactsHarnessOwned. Processes out of the worker's reach
		// are never harness-owned.
		if _, owned := harnessOwned[row.Pid]; owned {
			continue
		}
		described := describeCached(row)
		if described.Gone {
			// The reader confirmed the process exited between the table
			// read and this re-read: it is not running, so it is dropped,
			// not reported with the empty command its unreadable identity
			// would have carried. An identity that merely fails to
			// re-read keeps the process reported.
			continue
		}
		if scan.OwnExe != nil && described.Exe != nil &&
			slices.Equal(workFactsPathComponents(*described.Exe), workFactsPathComponents(*scan.OwnExe)) {
			continue
		}
		_, parentInTree := tree[row.Ppid]
		work = append(work, workItem{row: row, described: described, detached: !parentInTree})
	}
	// Longest running first; the process ID makes the order total.
	slices.SortStableFunc(work, func(a, b workItem) int {
		if order := cmp.Compare(b.row.AgeMs, a.row.AgeMs); order != 0 {
			return order
		}
		return cmp.Compare(a.row.Pid, b.row.Pid)
	})
	running := uint32(min(len(work), math.MaxUint32))
	shown := []core.RunningProcess{}
	for _, item := range work[:min(len(work), core.ShownProcesses)] {
		shown = append(shown, core.RunningProcess{
			Pid:         item.row.Pid,
			ElapsedSecs: uint64(max(item.row.AgeMs/1000, 0)),
			Command:     commandText(item.described.Command),
			Detached:    item.detached,
		})
	}
	identities := []core.ProcessIdentity{}
	for _, item := range work {
		identities = append(identities, core.ProcessIdentity{Pid: item.row.Pid, Start: item.described.Identity})
	}
	return core.ProcessFacts{
		Unattributed: unattributed,
		Running:      running,
		Omitted:      running - uint32(len(shown)),
		Shown:        shown,
		Identities:   identities,
	}
}

// workFactsHarnessOwned is the set of tree processes that are the
// harness's own, computed parent first from the worker. Two proofs, each
// per process and never a subtree:
//
//   - part of this launch before readiness: the descendant already ran
//     when the harness session was configured, and no earlier launch can
//     have left it (workFactsNotLeftBehind), or it is the bridge itself;
//   - provenance: the parent is harness-owned and the executable is one
//     of the harness's declared lazy helpers inside this launch's managed
//     harness install root (and started by the parent executable the
//     helper names, if it names one).
//
// The worker itself never seeds ownership: the only seeds are processes
// of the first proof, so a process the agent orphaned onto the worker (its
// subreaper) stays the agent's work, across a restart of the harness too.
func workFactsHarnessOwned(rows []ProcRow, rowByPid map[uint32]*ProcRow, children map[uint32][]uint32, tree, own, bridge map[uint32]struct{}, scan *ScanContext, describe func(*ProcRow) Described) map[uint32]struct{} {
	owned := map[uint32]struct{}{}
	var queue []uint32
	for index := range rows {
		row := &rows[index]
		if row.Pid == scan.WorkerPID {
			continue
		}
		if _, mine := own[row.Pid]; mine {
			continue
		}
		if _, inTree := tree[row.Pid]; !inTree {
			continue
		}
		// A descendant that existed when the harness session was configured
		// is part of the harness.
		// A process is taken to be a helper only when its age puts its start
		// before readiness by more than the ages' resolution: one that may
		// have started on either side of it is reported as work, so
		// uncertainty shows a process and never hides one.
		_, underBridge := bridge[row.Pid]
		if row.Pid == scan.Launch.BridgePID ||
			row.AgeMs >= core.SaturatingAddInt64(scan.HarnessAgeMs, scan.ResolutionMs) &&
				(underBridge || workFactsNotLeftBehind(row, scan)) {
			owned[row.Pid] = struct{}{}
			queue = append(queue, row.Pid)
		}
	}
	// Parent first: a process is judged only once its parent's ownership
	// is settled, and a process the harness owns extends the proof to its
	// own children, each judged on its own birth and executable.
	for head := 0; head < len(queue); head++ {
		for _, childPid := range children[queue[head]] {
			if childPid == scan.WorkerPID {
				continue
			}
			if _, seen := owned[childPid]; seen {
				continue
			}
			if _, mine := own[childPid]; mine {
				continue
			}
			child, ok := rowByPid[childPid]
			if !ok {
				continue
			}
			if workFactsUnderHarnessRoot(child, rowByPid[queue[head]], scan, describe) {
				owned[childPid] = struct{}{}
				queue = append(queue, childPid)
			}
		}
	}
	return owned
}

// workFactsNotLeftBehind is whether row, which is not under the bridge, can
// still not be something an earlier launch of the harness left: this launch is
// the worker's first, or row ran before the first one began. As at readiness, a
// start within the ages' resolution of that instant proves nothing. A process
// younger than this launch proves nothing either, because what an earlier
// launch left can start another one at any time.
func workFactsNotLeftBehind(row *ProcRow, scan *ScanContext) bool {
	launch := scan.Launch
	if launch.BeganMs == 0 {
		return false
	}
	firstAge := core.SaturatingSubInt64(scan.SampledMs, launch.FirstBeganMs)
	return launch.BeganMs == launch.FirstBeganMs ||
		row.AgeMs >= core.SaturatingAddInt64(firstAge, scan.ResolutionMs)
}

// workFactsUnderHarnessRoot is the provenance proof: the process is still
// there to describe, its authoritatively reported executable is one of
// this harness's declared lazy helpers, and it lies inside this launch's
// managed harness install root. A helper that names its parent executable
// also needs the owned parent's authoritatively reported executable to be
// that one. An agent shell can exec any other installed binary (a nested
// `codex exec` keeps its harness-owned parent and an in-root exe), so
// install-root membership alone proves nothing, and an exe path guessed
// from listing text proves nothing either. An unknown root or an empty
// helper set proves nothing.
func workFactsUnderHarnessRoot(row, parent *ProcRow, scan *ScanContext, describe func(*ProcRow) Described) bool {
	if scan.HarnessRoot == "" || len(scan.HarnessHelpers) == 0 {
		return false
	}
	described := describe(row)
	if described.Gone || described.Exe == nil || !described.ExeAuthoritative {
		return false
	}
	var parentExe *string
	if parent != nil {
		if parentDescribed := describe(parent); !parentDescribed.Gone && parentDescribed.ExeAuthoritative {
			parentExe = parentDescribed.Exe
		}
	}
	return workFactsProvenance(*described.Exe, parentExe, scan.HarnessRoot, scan.HarnessHelpers, runtime.GOOS == "windows")
}

// workFactsProvenance is whether exe is one of helpers, by base name, lies
// strictly inside root, and, when the helper names a parent, was started by an
// executable of that name (parentExe is nil when that is not known). windows
// is the operating system's naming rule, a parameter so that every platform's
// rule can be tested.
func workFactsProvenance(exe string, parentExe *string, root string, helpers []core.LazyHelper, windows bool) bool {
	components := workFactsPathComponentsOn(exe, windows)
	if len(components) == 0 {
		return false
	}
	name := workFactsExecutableName(components[len(components)-1], windows)
	parentName := ""
	if parentExe != nil {
		if parentComponents := workFactsPathComponentsOn(*parentExe, windows); len(parentComponents) > 0 {
			parentName = workFactsExecutableName(parentComponents[len(parentComponents)-1], windows)
		}
	}
	declared := slices.ContainsFunc(helpers, func(helper core.LazyHelper) bool {
		return workFactsExecutableName(helper.Exe, windows) == name &&
			(helper.Parent == "" || parentName != "" && workFactsExecutableName(helper.Parent, windows) == parentName)
	})
	return declared && workFactsPathInside(exe, root, windows)
}

// workFactsExecutableName is the name an executable is compared by: on
// Windows the image path carries the extension ("codex-code-mode-host.exe")
// while a declared helper does not, and file names there are case-insensitive;
// elsewhere the name is exact.
func workFactsExecutableName(name string, windows bool) string {
	if !windows {
		return name
	}
	name = strings.ToLower(name)
	return strings.TrimSuffix(name, ".exe")
}

// workFactsPathInside is whether path lies strictly inside root, compared
// by path components exactly as the own-executable comparison compares.
func workFactsPathInside(path, root string, windows bool) bool {
	inside := workFactsPathComponentsOn(path, windows)
	outer := workFactsPathComponentsOn(root, windows)
	if len(inside) <= len(outer) {
		return false
	}
	return slices.Equal(inside[:len(outer)], outer)
}

// workFactsBlocking runs blocking work as Rust's spawn_blocking does: a
// panic in it becomes an error instead of ending the worker.
func workFactsBlocking[T any](work func() T) (result T, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = async.PanicAsError(recovered)
		}
	}()
	return work(), nil
}

// commandText is one line, free of terminal controls and secrets, cut for
// reading.
func commandText(raw string) string {
	clean := core.SanitizeTerminalText(raw)
	clean = strings.Join(strings.Fields(clean), " ")
	clean = core.RedactSecrets(clean)
	if utf8.RuneCountInString(clean) <= core.CommandChars {
		return clean
	}
	runes := []rune(clean)
	return string(runes[:core.CommandChars]) + "…"
}

// ProcessTable is what a platform reader returns for one scan.
type ProcessTable struct {
	Rows   []ProcRow
	Reader ProcessReader
	// SampledMs is the wall-clock instant the ages in Rows were measured at.
	// The harness's age is taken at this instant too: the scan after it can
	// take as long as it likes without moving the line between a helper and
	// work.
	SampledMs int64
	// ResolutionMs is the resolution of the ages in Rows, in milliseconds:
	// the true age of a process is somewhere within it of the age given. Linux
	// gives the clock tick; macOS and Windows give the start time itself.
	ResolutionMs int64
}

func scanProcesses(observer *WorkObserver) core.Observed[core.ProcessFacts] {
	return scanProcessesFrom(observer, readTable)
}

func scanProcessesFrom(observer *WorkObserver, readTable func(sessionID string) (ProcessTable, error)) core.Observed[core.ProcessFacts] {
	// Held for the whole scan: a Git read that starts meanwhile waits to be
	// recorded, and one already running is in the registry.
	// A background context never ends, so the registry is always taken.
	if err := observer.Children.Lock(context.Background()); err != nil {
		panic(fmt.Sprintf("lock the observer registry: %v", err))
	}
	defer observer.Children.Unlock()
	ownExe := ownExecutablePath()
	// The launch is loaded once, before the table: a harness restart
	// during the scan stores a new record, and mixing two launches'
	// readiness and root would judge provenance against neither.
	var launch *harnessLaunchRecord
	if observer.HarnessLaunch != nil {
		launch = observer.HarnessLaunch.Load()
	}
	if launch == nil {
		// Before the first session is configured, and after a bridge died.
		return core.ObservedUnavailable[core.ProcessFacts]("the agent is not ready, so its processes cannot be told from its work")
	}
	table, err := readTable(observer.SessionID)
	if err != nil {
		return core.ObservedUnavailable[core.ProcessFacts](err.Error())
	}
	scan := ScanContext{
		WorkerPID:        observer.WorkerPID,
		ResolutionMs:     table.ResolutionMs,
		SampledMs:        table.SampledMs,
		OwnExe:           ownExe,
		ObserverChildren: observer.Children.PIDs(),
		// The configured moment is wall-clock; ages are monotonic, so convert
		// through the instant the ages were sampled at, not the present.
		HarnessAgeMs:   core.SaturatingSubInt64(table.SampledMs, launch.ReadyMs),
		Launch:         launch.bridgeStart,
		HarnessRoot:    launch.Root,
		HarnessHelpers: launch.Helpers,
	}
	return core.ObservedKnown(selectProcesses(table.Rows, &scan, table.Reader.describe))
}

// ProcessReader reads the text and identity of a process the scan kept.
type ProcessReader struct {
	describeRow func(*ProcRow) Described
}

func newProcessReader(describe func(*ProcRow) Described) ProcessReader {
	return ProcessReader{describeRow: describe}
}

func (r ProcessReader) describe(row *ProcRow) Described {
	return r.describeRow(row)
}

// WorkFactsCapture is Rust's work_facts::capture (prefixed: move_workspace's
// capture keeps Capture): what a sub-agent's worker observes of its agent's
// work when a turn ends: the processes under the worker or carrying the
// session's marker, and the working tree. The two are read together. A scan
// never reports the observer's own Git children (they are registered as
// they start). The Git reads have no fixed duration; the caller that waits
// for them cancels by ending ctx, which kills them.
func WorkFactsCapture(ctx context.Context, observer *WorkObserver) core.WorkFacts {
	scan := func() core.Observed[core.ProcessFacts] {
		facts, err := workFactsBlocking(func() core.Observed[core.ProcessFacts] { return scanProcesses(observer) })
		if err != nil {
			return core.ObservedUnavailable[core.ProcessFacts](fmt.Sprintf("process scan failed: %v", err))
		}
		return facts
	}
	// Read here, not handed to another goroutine to own: the Git children
	// belong to this call and are killed when ctx ends.
	return captureFrom(scan, func() core.Observed[core.WorktreeFacts] {
		return core.ReadWorktree(ctx, observer.Children, observer.Git, observer.Directory)
	})
}

// captureFrom runs the two observations of a capture together: the scan of
// the processes beside the Git reads. The time added to a turn's end is the
// slower of the two, not their sum.
func captureFrom(processes func() core.Observed[core.ProcessFacts], worktree func() core.Observed[core.WorktreeFacts]) core.WorkFacts {
	var scanned core.Observed[core.ProcessFacts]
	var done sync.WaitGroup
	done.Go(func() { scanned = processes() })
	tree := worktree()
	done.Wait()
	return core.WorkFacts{
		ObservedAtMs: uint64(max(core.EpochMillis(), 0)),
		Processes:    scanned,
		Worktree:     tree,
	}
}

// LivenessInterval is how often the watcher recounts live work processes.
// This is the latency with which the daemon learns that the last process
// exited, not a limit on anything: a recount reads the process table once.
const LivenessInterval = 5 * time.Second

// countAlive is how many of identities are still alive: the ones the process
// table holds with the same pid and start identity, so a reused pid does not
// count. The turn's scan decided that they are work. That is not judged
// again: while the harness restarts no launch is there to judge by, and the
// processes would read as gone.
func countAlive(observer *WorkObserver, identities []core.ProcessIdentity) core.Observed[uint32] {
	table, err := readTable(observer.SessionID)
	if err != nil {
		return core.ObservedUnavailable[uint32](err.Error())
	}
	rows := make(map[uint32]*ProcRow, len(table.Rows))
	for index := range table.Rows {
		rows[table.Rows[index].Pid] = &table.Rows[index]
	}
	alive := uint32(0)
	for _, wanted := range identities {
		row, running := rows[wanted.Pid]
		if !running || row.Zombie {
			continue
		}
		if described := table.Reader.describe(row); !described.Gone && described.Identity == wanted.Start {
			alive++
		}
	}
	return core.ObservedKnown(alive)
}

// WatchLiveness keeps work_liveness in the relay snapshot true while the
// last finished turn's work processes run. It follows the snapshot, so it
// resumes after a worker restart and stops by itself when the count reaches
// zero or the next prompt replaces the turn. A scan that fails leaves the
// published count as it was, and the failure is logged once until a scan
// succeeds. Returns only on a durable relay failure, which it reports, or
// when ctx ends (Rust: the task is dropped).
func WatchLiveness(ctx context.Context, relay *RelayCell, observer WorkObserver, interval time.Duration) error {
	releases := relay.Releases()
	failing := false
	for {
		type watchedWork struct {
			liveness   core.WorkLiveness
			identities []core.ProcessIdentity
			watched    bool
		}
		current, err := RelayTryReadValue(relay, func(guard *DurableRelay) watchedWork {
			liveness, identities, watched := guard.watchedWork()
			return watchedWork{liveness, identities, watched}
		})
		if err != nil {
			return err
		}
		liveness, identities := current.liveness, current.identities
		if !current.watched {
			// Nothing to watch until a turn leaves processes running.
			if err := releases.Changed(ctx); err != nil {
				return err
			}
			continue
		}
		pause := time.NewTimer(interval)
		select {
		case <-pause.C:
		case <-ctx.Done():
			pause.Stop()
			return ctx.Err()
		}
		counted, err := workFactsBlocking(func() core.Observed[uint32] { return countAlive(&observer, identities) })
		if err != nil {
			if !failing {
				slog.Warn("work liveness scan task failed", "session_id", observer.SessionID, "error", err)
			}
			failing = true
			continue
		}
		if counted.Value == nil {
			if !failing {
				slog.Warn("work liveness scan failed", "session_id", observer.SessionID, "reason", counted.Reason)
			}
			failing = true
			continue
		}
		failing = false
		alive := *counted.Value
		recorded, err := RelayTryWriteValue(relay, func(locked *DurableRelay) error {
			_, err := locked.recordWorkLiveness(core.WorkLiveness{
				CompletedOrdinal: liveness.CompletedOrdinal,
				Alive:            alive,
				CheckedAtMs:      uint64(max(core.EpochMillis(), 0)),
			})
			return err
		})
		if err != nil {
			return err
		}
		if recorded != nil {
			return fmt.Errorf("recording work liveness: %w", recorded)
		}
	}
}

// workFactsExitStatus formats a process exit as Rust's ExitStatus Display
// does: "exit status: N", or "signal: N (name)" for a signal. Go names the
// signal by its description ("killed") where Rust prints "SIGKILL".
func workFactsExitStatus(state *os.ProcessState) string {
	if state == nil {
		return "unknown status"
	}
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return fmt.Sprintf("signal: %d (%s)", int(status.Signal()), status.Signal())
	}
	return fmt.Sprintf("exit status: %d", state.ExitCode())
}

// workFactsPathComponents is a path's components as Rust's Path::components
// yields them, for comparing paths as Rust's PathBuf equality does: the root
// as "/", "." dropped except at the start, ".." kept. On Windows the
// separator may also be a backslash and the components are lower-cased,
// because file names there are case-insensitive: the image path the kernel
// reports and the install root the worker built may differ in case.
func workFactsPathComponents(path string) []string {
	return workFactsPathComponentsOn(path, runtime.GOOS == "windows")
}

func workFactsPathComponentsOn(path string, windows bool) []string {
	separator := func(r rune) bool { return r == '/' || (windows && r == '\\') }
	var components []string
	if path != "" && separator(rune(path[0])) {
		components = append(components, "/")
	}
	for index, part := range strings.FieldsFunc(path, separator) {
		if part == "." && !(index == 0 && components == nil && strings.HasPrefix(path, ".")) {
			continue
		}
		if windows {
			part = strings.ToLower(part)
		}
		components = append(components, part)
	}
	return components
}
