// Port of mj-worker/src/work_facts.rs.
//
// Worker-owned observation of what a session's agent left running and of
// its working tree, captured when a managed child's turn ends and journaled
// with the turn's outcome. WatchLiveness then republishes how many of those
// processes are still alive.
//
// The processes of a session are those that descend from this worker (the
// harness and everything its tools start) plus any process anywhere that
// carries the session's MJ_SESSION_ID. The second set matters: a process
// started with setsid, or whose launching shell exited, has been handed to
// PID 1 and no walk of parent links finds it. The controller exports the
// variable to every harness, and tool shells pass it on.
//
// Helpers the harness needs are not work, and they are identified by which
// processes they are, never by which program they run: the harness's bridge
// and its helper processes (an MCP server, a language runtime the bridge
// runs on) are the descendants of this worker that already existed when the
// harness session was configured, and Mjolnir's own commands are processes
// of its own executable. A descendant that started after that moment was
// started by the agent, even when it runs the very node the bridge runs on
// — with two exceptions the scan proves per process, parent first from the
// worker. A process whose parent is harness-owned is the harness's own when
// its executable is one of the harness's declared lazy helpers from this
// launch's managed install root (a helper the harness spawns lazily, on
// its first tool call — never any other installed binary, which an agent
// shell can itself exec), or when it certainly started after tool activity
// went quiet and certainly before the capture began (no tool call in
// flight and no native child session running, and a start later than the
// moment tool activity went quiet by more than the ages' resolution:
// before the first tool call that moment is readiness itself, and agent
// commands are started by tool calls, so a process the harness starts with
// none running is not the agent's; the capture bound matters because
// events arriving during a capture are deferred, so the committed quiet
// the scan reads can be stale — a tool started during the capture is
// born after it). Ownership is per process, never a
// subtree: a child of a harness-owned process matching neither exception
// — the agent's shell under the harness — is work, and so are its
// descendants. Uncertainty (the install root unknown, no quiet moment
// recorded, a tool still in flight, a native child running, a start
// within the resolution, no capture bound) always
// reports the process. The worker itself owns nothing this way: processes
// orphaned onto it stay reported. A process whose identity cannot be
// re-read for the survivors has exited since the table was read and is not
// running, so it is dropped rather than reported with an empty command.
//
// Names that collide with other mj-worker modules carry this module's
// prefix: WorkFactsCapture (Rust capture) and WorkFactsMarker (Rust
// Marker). The platform readers are readTable in work_facts_linux.go,
// work_facts_macos_darwin.go and work_facts_other.go.

package worker

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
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
	// HarnessReadyMs is epoch milliseconds at which the harness session was
	// last configured, or 0 while no configured harness exists. The relay
	// writes it.
	HarnessReadyMs *atomic.Int64
	// HarnessInstallRoot is this launch's managed harness install root
	// and its declared lazy-helper executables, or nil while the launch
	// does not name one. The relay writes it when the harness is
	// (re)configured, beside HarnessReadyMs.
	HarnessInstallRoot *atomic.Pointer[harnessInstallRoot]
	// Tools is the relay's owner of the agent's open tool calls, shared so
	// the scan reads the same in-flight set the relay reports. Nil in
	// tests that record no tools: tool activity is then never known quiet.
	Tools *core.ToolsInFlight
	// Children are the processes this worker has started to collect facts
	// (its Git reads), whichever request started them, while they run.
	// Shared by every connection's copy of the observer, so a scan for one
	// request never reports the subprocess of another as the agent's work.
	Children *ObserverChildren
}

// ObserverChildren is the registry of the observer's own subprocesses; the
// core owns it, because the sub-agent spawn reads the worktree through it too.
type ObserverChildren = core.ObserverChildren

// harnessInstallRoot is one launch's managed harness install root and the
// declared lazy-helper executable base names inside it (see
// core.HarnessPin.LazyHelpers). The zero value names no install: no
// provenance proof is possible from it.
type harnessInstallRoot struct {
	Root    string
	Helpers []string
}

// ProcRow is one process as the platform reader sees it. Cheap fields only;
// the text of the command line and the start identity are read for the
// survivors.
type ProcRow struct {
	Pid  uint32
	Ppid uint32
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
	Command  string
	Exe      *string
	Identity string
}

type ScanContext struct {
	WorkerPID uint32
	// HarnessAgeMs is the age of the harness's configured session in ms;
	// nil before it exists.
	HarnessAgeMs *int64
	// HarnessRoot is this launch's managed harness install root; "" while
	// the launch names none, which leaves the provenance exception
	// inactive.
	HarnessRoot string
	// HarnessHelpers are the declared lazy-helper executable base names
	// for this launch's harness; a process joins the provenance proof
	// only when its executable's base name is one of them.
	HarnessHelpers []string
	// ToolQuietAgeMs is the age in ms of the moment tool activity last
	// went quiet (no tool call in flight and no native child session
	// running, at the table's sampled instant); nil while anything is in
	// flight or no harness is configured. Before the first recorded
	// finish the floor is harness readiness itself.
	ToolQuietAgeMs *int64
	// CaptureAgeMs is the age in ms of the moment this capture began (the
	// instant from which runtime events are deferred); nil on a rescan
	// with no capture (the liveness watcher's recounts), which leaves
	// the causal exception inactive so a process reported at the finish
	// is never dropped by a later rescan.
	CaptureAgeMs *int64
	// ResolutionMs is the resolution of the ages in the table
	// (ProcessTable.ResolutionMs).
	ResolutionMs int64
	// OwnExe is Mjolnir's own executable: its commands are never the
	// agent's work.
	OwnExe *string
	// ObserverChildren are the observer's own subprocesses; they and their
	// descendants are never the agent's work.
	ObserverChildren map[uint32]struct{}
}

// selectProcesses decides which rows are the agent's work. Pure: the
// platform readers feed it.
func selectProcesses(rows []ProcRow, scan *ScanContext, describe func(*ProcRow) Described) core.ProcessFacts {
	children := map[uint32][]uint32{}
	for _, row := range rows {
		children[row.Ppid] = append(children[row.Ppid], row.Pid)
	}
	// descend adds every descendant of pending to set.
	descend := func(set map[uint32]struct{}, pending []uint32) {
		for len(pending) > 0 {
			pid := pending[len(pending)-1]
			pending = pending[:len(pending)-1]
			for _, child := range children[pid] {
				if _, seen := set[child]; !seen {
					set[child] = struct{}{}
					pending = append(pending, child)
				}
			}
		}
	}
	tree := map[uint32]struct{}{}
	descend(tree, []uint32{scan.WorkerPID})
	// The observer's own subprocesses, with everything they started.
	own := map[uint32]struct{}{}
	pending := make([]uint32, 0, len(scan.ObserverChildren))
	for pid := range scan.ObserverChildren {
		own[pid] = struct{}{}
		pending = append(pending, pid)
	}
	descend(own, pending)
	rowByPid := make(map[uint32]*ProcRow, len(rows))
	for index := range rows {
		rowByPid[rows[index].Pid] = &rows[index]
	}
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
	harnessOwned := workFactsHarnessOwned(rows, rowByPid, children, tree, own, scan, describeCached)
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
			// Not the harness's descendant and not readable: it may be work
			// the agent detached, and it is counted rather than left out.
			if unattributed < math.MaxUint32 {
				unattributed++
			}
			continue
		}
		if !inTree && row.Marker != WorkFactsMarkerPresent {
			continue
		}
		// Harness-owned processes are not the agent's work, by any of the
		// three proofs in workFactsHarnessOwned. Detached processes are
		// never harness-owned: their parent is gone or not the harness's.
		if _, owned := harnessOwned[row.Pid]; owned {
			continue
		}
		described := describeCached(row)
		if described.Identity == "" {
			// The process exited between the table read and this re-read:
			// it is not running, so it is dropped, not reported with the
			// empty command its unreadable identity would have carried.
			continue
		}
		if scan.OwnExe != nil && described.Exe != nil &&
			slices.Equal(workFactsPathComponents(*described.Exe), workFactsPathComponents(*scan.OwnExe)) {
			continue
		}
		work = append(work, workItem{row: row, described: described, detached: !inTree})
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
// harness's own, computed parent first from the worker. Three proofs, each
// per process and never a subtree:
//
//   - existed at readiness: the descendant already ran when the harness
//     session was configured (before that moment every tree process is a
//     helper, so a nil harness age owns the whole tree);
//   - provenance: the parent is harness-owned and the executable is one
//     of the harness's declared lazy helpers inside this launch's managed
//     harness install root;
//   - causal: the parent is harness-owned and the process certainly
//     started after tool activity went quiet and certainly before this
//     capture began.
//
// The worker itself never seeds ownership: the only seeds are processes
// that existed at readiness, so a process orphaned onto the worker (its
// subreaper) stays the agent's work however it was born.
func workFactsHarnessOwned(rows []ProcRow, rowByPid map[uint32]*ProcRow, children map[uint32][]uint32, tree, own map[uint32]struct{}, scan *ScanContext, describe func(*ProcRow) Described) map[uint32]struct{} {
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
		// is part of the harness. Before that moment nothing is the agent's.
		// A process is taken to be a helper only when its age puts its start
		// before readiness by more than the ages' resolution (whole seconds
		// on macOS): one that may have started on either side of it is
		// reported as work, so uncertainty shows a process and never hides
		// one.
		if scan.HarnessAgeMs == nil || row.AgeMs >= core.SaturatingAddInt64(*scan.HarnessAgeMs, scan.ResolutionMs) {
			owned[row.Pid] = struct{}{}
			queue = append(queue, row.Pid)
		}
	}
	if scan.HarnessAgeMs == nil {
		return owned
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
			if workFactsBornAfterQuiet(child, scan) || workFactsUnderHarnessRoot(child, scan, describe) {
				owned[childPid] = struct{}{}
				queue = append(queue, childPid)
			}
		}
	}
	return owned
}

// workFactsBornAfterQuiet is the causal proof: with nothing in flight (a
// nil quiet age means a call or a native child is running, or no harness
// is configured), a process whose start is later than the quiet moment by
// more than the ages' resolution and certainly before this capture began
// (a nil capture age — a rescan with no capture — proves neither). A start
// within the resolution of quiet may have been started by the last tool
// call, and a start after the capture began may have been started by a
// tool whose announcement the capture deferred; both stay reported.
func workFactsBornAfterQuiet(row *ProcRow, scan *ScanContext) bool {
	if scan.ToolQuietAgeMs == nil || scan.CaptureAgeMs == nil {
		return false
	}
	afterQuiet := core.SaturatingAddInt64(row.AgeMs, scan.ResolutionMs) < *scan.ToolQuietAgeMs
	beforeCapture := row.AgeMs > core.SaturatingAddInt64(*scan.CaptureAgeMs, scan.ResolutionMs)
	return afterQuiet && beforeCapture
}

// workFactsUnderHarnessRoot is the provenance proof: the process is still
// there to describe, its executable is one of this harness's declared
// lazy helpers, and it lies inside this launch's managed harness install
// root. An agent shell can exec any other installed binary (a nested
// `codex exec` keeps its harness-owned parent and an in-root exe), so
// install-root membership alone proves nothing. An unknown root or an
// empty helper set proves nothing.
func workFactsUnderHarnessRoot(row *ProcRow, scan *ScanContext, describe func(*ProcRow) Described) bool {
	if scan.HarnessRoot == "" || len(scan.HarnessHelpers) == 0 {
		return false
	}
	described := describe(row)
	if described.Identity == "" || described.Exe == nil {
		return false
	}
	components := workFactsPathComponents(*described.Exe)
	if len(components) == 0 || !slices.Contains(scan.HarnessHelpers, components[len(components)-1]) {
		return false
	}
	return workFactsPathInside(*described.Exe, scan.HarnessRoot)
}

// workFactsPathInside is whether path lies strictly inside root, compared
// by path components exactly as the own-executable comparison compares.
func workFactsPathInside(path, root string) bool {
	inside := workFactsPathComponents(path)
	outer := workFactsPathComponents(root)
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
			err = fmt.Errorf("task panicked: %v", recovered)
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
	// the true age of a process is somewhere within it of the age given. ps
	// on macOS reports whole seconds; Linux gives the clock tick.
	ResolutionMs int64
}

func scanProcesses(observer *WorkObserver) core.Observed[core.ProcessFacts] {
	// A rescan with no capture (the liveness watcher's recounts) passes
	// no capture start: the causal exception is inactive there, so a
	// process reported at the finish can never be dropped by a recount.
	return scanProcessesFrom(observer, readTable, 0)
}

// scanProcessesFrom scans at one sampled instant. captureStartMs is when
// the capture that deferred arriving events began (0 on a rescan with no
// capture); the causal exception only reaches processes certainly born
// before it, because tool state committed after it cannot be read here.
func scanProcessesFrom(observer *WorkObserver, readTable func(sessionID string) (ProcessTable, error), captureStartMs int64) core.Observed[core.ProcessFacts] {
	// Held for the whole scan: a Git read that starts meanwhile waits to be
	// recorded, and one already running is in the registry.
	// A background context never ends, so the registry is always taken.
	if err := observer.Children.Lock(context.Background()); err != nil {
		panic(fmt.Sprintf("lock the observer registry: %v", err))
	}
	defer observer.Children.Unlock()
	var ownExe *string
	if exe, err := os.Executable(); err == nil {
		// A replaced executable reads back with this suffix.
		exe = strings.TrimSuffix(exe, " (deleted)")
		ownExe = &exe
	}
	readyMs := observer.HarnessReadyMs.Load()
	table, err := readTable(observer.SessionID)
	if err != nil {
		return core.ObservedUnavailable[core.ProcessFacts](err.Error())
	}
	scan := ScanContext{
		WorkerPID:        observer.WorkerPID,
		ResolutionMs:     table.ResolutionMs,
		OwnExe:           ownExe,
		ObserverChildren: observer.Children.PIDs(),
	}
	// The configured moment is wall-clock; ages are monotonic, so convert
	// through the instant the ages were sampled at, not the present.
	if readyMs > 0 {
		age := core.SaturatingSubInt64(table.SampledMs, readyMs)
		scan.HarnessAgeMs = &age
	}
	if observer.HarnessInstallRoot != nil {
		if root := observer.HarnessInstallRoot.Load(); root != nil {
			scan.HarnessRoot = root.Root
			scan.HarnessHelpers = root.Helpers
		}
	}
	if captureStartMs > 0 {
		age := core.SaturatingSubInt64(table.SampledMs, captureStartMs)
		scan.CaptureAgeMs = &age
	}
	// The quiet moment is wall-clock too, read from the same owner that
	// reports the in-flight tools, and converted through the sampled
	// instant exactly as the configured moment is. Quiet is the latest of
	// the last recorded tool finish and harness readiness: before any
	// tool call the agent cannot have started anything, so readiness
	// itself is the floor a turn that ran no tools went quiet at (and a
	// stale finish from before this configuration never wins). While any
	// tool call is in flight — the parent's or a native child session's —
	// or no harness is configured, quiet stays unknown and the causal
	// exception is inactive.
	if observer.Tools != nil && readyMs > 0 {
		if finishedMs, quiet := observer.Tools.QuietSinceMs(); quiet {
			quietMs := max(finishedMs, readyMs)
			age := core.SaturatingSubInt64(table.SampledMs, quietMs)
			scan.ToolQuietAgeMs = &age
		}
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
// WorkFactsCapture observes at a capture that began at captureStartMs
// (the instant from which arriving events are deferred, recorded by the
// caller at capture entry); the causal exception reaches only processes
// certainly born before it.
func WorkFactsCapture(ctx context.Context, observer *WorkObserver, captureStartMs int64) core.WorkFacts {
	scan := func() core.Observed[core.ProcessFacts] {
		facts, err := workFactsBlocking(func() core.Observed[core.ProcessFacts] {
			return scanProcessesFrom(observer, readTable, captureStartMs)
		})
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

// countAlive is how many of identities are still alive: the ones a fresh
// scan finds with the same pid and start identity, so a reused pid does not
// count.
func countAlive(observer *WorkObserver, identities []core.ProcessIdentity) core.Observed[uint32] {
	now := scanProcesses(observer)
	if now.Value == nil {
		return core.ObservedUnavailable[uint32](now.Reason)
	}
	alive := uint32(0)
	for _, wanted := range identities {
		if slices.Contains(now.Value.Identities, wanted) {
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
// as "/", "." dropped except at the start, ".." kept.
func workFactsPathComponents(path string) []string {
	separator := func(r rune) bool { return r == '/' || (runtime.GOOS == "windows" && r == '\\') }
	var components []string
	if path != "" && separator(rune(path[0])) {
		components = append(components, "/")
	}
	for index, part := range strings.FieldsFunc(path, separator) {
		if part == "." && !(index == 0 && components == nil && strings.HasPrefix(path, ".")) {
			continue
		}
		components = append(components, part)
	}
	return components
}
