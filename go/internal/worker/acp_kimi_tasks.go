// Port of mj-worker/src/acp/kimi_tasks.rs.

// Native Kimi background-task tracking.
//
// Kimi does not report its detached background work through ACP. The
// durable task lifecycle records in the native session's main wire stream
// are the source of truth instead. Both detached agents (`kind: "agent"`)
// and detached shell processes (`kind: "process"`) are tracked. This module
// deliberately contains only file parsing and state tracking; the caller
// decides where a snapshot is published.

package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

const (
	sessionIndexFile  = "session_index.jsonl"
	stateFile         = "state.json"
	maxWireLineBytes  = 1024 * 1024
	fileIDSampleBytes = 4096

	usageRecord          = "usage.record"
	taskStarted          = "task.started"
	taskTerminated       = "task.terminated"
	legacyTaskStarted    = "background.task.started"
	legacyTaskTerminated = "background.task.terminated"
)

// KimiBackgroundTask is a detached Kimi agent or process which is active
// according to the durable wire log.
type KimiBackgroundTask struct {
	IsAgent          bool    `json:"is_agent"`
	TaskID           string  `json:"task_id"`
	Description      string  `json:"description"`
	StartedAtMs      int64   `json:"started_at_ms"`
	ParentToolCallID *string `json:"parent_tool_call_id"`
}

func (t KimiBackgroundTask) MarshalJSON() ([]byte, error) {
	type plain KimiBackgroundTask
	return acpFeaturesMarshalJSON(plain(t))
}

func (t *KimiBackgroundTask) UnmarshalJSON(data []byte) error {
	if err := serdejson.RequireFields(data, "task_id", "description", "started_at_ms"); err != nil {
		return err
	}
	type plain KimiBackgroundTask
	return json.Unmarshal(data, (*plain)(t))
}

// KimiNativeAgent is a detached Kimi agent and its native state (Rust
// `(KimiBackgroundTask, NativeAgentState)`).
type KimiNativeAgent struct {
	Task  KimiBackgroundTask
	State core.NativeAgentState
}

// KimiTaskSnapshot is the materialized native task level.
type KimiTaskSnapshot struct {
	NativeAgents map[string]KimiNativeAgent
	Tasks        []KimiBackgroundTask
	// Turn is the latest turn the scan has read.
	Turn *KimiNativeTurn
}

// clone is Rust's derived Clone: no slice or map is shared.
func (s *KimiTaskSnapshot) clone() KimiTaskSnapshot {
	snapshot := KimiTaskSnapshot{
		NativeAgents: maps.Clone(s.NativeAgents),
		Tasks:        slices.Clone(s.Tasks),
	}
	if s.Turn != nil {
		turn := s.Turn.clone()
		snapshot.Turn = &turn
	}
	return snapshot
}

func (s *KimiTaskSnapshot) IsEmpty() bool {
	return len(s.Tasks) == 0
}

func (s *KimiTaskSnapshot) Task(taskID string) *KimiBackgroundTask {
	for i := range s.Tasks {
		if s.Tasks[i].TaskID == taskID {
			return &s.Tasks[i]
		}
	}
	return nil
}

// KimiWireRefresh is the result of an append catch-up. A replacement or
// truncation invalidates the incremental offset and previously materialized
// level; the caller should invoke KimiWireFollower.Rescan before accepting
// another update.
//
//sumtype:decl
type KimiWireRefresh interface {
	isKimiWireRefresh()
}

type KimiWireRefreshUpdated struct{ Value KimiTaskSnapshot }

type KimiWireRefreshRescanRequired struct{}

func (KimiWireRefreshUpdated) isKimiWireRefresh()        {}
func (KimiWireRefreshRescanRequired) isKimiWireRefresh() {}

// KimiNativeTurnID is the identity of one main-agent turn in Kimi's native
// journal.
//
// Kimi writes a `turnId` on turns it starts itself, as a number or a string.
// An earlier build wrote none on the prompt record, so the journal time that
// opened the turn identifies those turns instead. IsText false is Rust's
// `Number`.
type KimiNativeTurnID struct {
	Number uint64
	Text   string
	IsText bool
}

// KimiNativeTurnNumber is a numeric `turnId`.
func KimiNativeTurnNumber(number uint64) *KimiNativeTurnID {
	return &KimiNativeTurnID{Number: number}
}

// KimiNativeTurnText is a `turnId` written as a string.
func KimiNativeTurnText(text string) *KimiNativeTurnID {
	return &KimiNativeTurnID{Text: text, IsText: true}
}

// KimiNativeTurn is one main-agent turn as the native journal states it.
type KimiNativeTurn struct {
	// ID is the `turnId` the opener carried, when it carried one.
	ID *KimiNativeTurnID
	// StartedAtMs is the opening record's journal time in epoch
	// milliseconds. Also the identity when ID is nil.
	StartedAtMs int64
	// Ended: Kimi journalled this turn's closing record.
	Ended bool
	// Failed: the closing record said `reason: "failed"`, even when no error
	// parsed.
	Failed bool
	// Diagnostic is the provider failure the closing record carried.
	Diagnostic *core.TurnDiagnostic
	// Baseline: the opener was materialized by a complete scan
	// (`open`/`rescan`) rather than parsed from an incremental append.
	Baseline bool
	// Notification: the opener was Kimi's own notification turn: `trigger:
	// "notify"` or `origin.kind: "task"`.
	Notification bool
	// NotificationTaskID is the native task this notification turn answers,
	// when the opener names one: `origin.taskId`, else the task id in
	// `origin.notificationId` or `promptId` shaped `task:<id>:<status>`.
	NotificationTaskID *string
}

// kimiSameTurnID is Rust's match on two optional turn ids: equal `turnId`s
// identify the turn, otherwise the opener times do.
func kimiSameTurnID(left, right *KimiNativeTurnID, leftStarted, rightStarted int64) bool {
	if left != nil && right != nil {
		return *left == *right
	}
	return leftStarted == rightStarted
}

// IsSameTurn is whether two observations describe the same journalled turn.
//
// Equal `turnId`s identify the turn. A turn Kimi opened without writing one
// is identified by the journal time of its opener.
func (t *KimiNativeTurn) IsSameTurn(other *KimiNativeTurn) bool {
	return kimiSameTurnID(t.ID, other.ID, t.StartedAtMs, other.StartedAtMs)
}

// clone is Rust's derived Clone: no pointer is shared.
func (t KimiNativeTurn) clone() KimiNativeTurn {
	if t.ID != nil {
		id := *t.ID
		t.ID = &id
	}
	if t.Diagnostic != nil {
		diagnostic := *t.Diagnostic
		t.Diagnostic = &diagnostic
	}
	if t.NotificationTaskID != nil {
		taskID := *t.NotificationTaskID
		t.NotificationTaskID = &taskID
	}
	return t
}

// KimiWireFollower incrementally follows one Kimi main-agent wire stream.
type KimiWireFollower struct {
	wirePath string
	// leftOpen is the work an earlier Kimi process left unfinished here.
	leftOpen       *kimiOpenWork
	offset         uint64
	nextLineNumber uint64
	partial        []byte
	tracker        TaskTracker
	turnChanges    []KimiNativeTurn
	// lastScanTurns is the full turns materialized by the most recent
	// successful scan, including a turn that scan replaced. Retained with
	// the usage and diagnostic that KimiNativeTurn does not carry, so a
	// caller can still read the final data of a turn after CurrentTurn has
	// moved on to its successor.
	lastScanTurns []NativeTurn
	// taskTerminations are the native task terminations observed by
	// incremental appends, waiting for the caller to drain them.
	taskTerminations []string
	stamp            *FileStamp
}

// NewKimiWireFollower constructs an unopened follower for a journal in which
// an earlier process left leftOpen unfinished. The first Refresh performs an
// initial scan; KimiWireFollowerOpen is convenient when the caller wants that
// initial scan to be explicit. A live trailing line without a newline is
// retained as partial input.
func NewKimiWireFollower(wirePath string, leftOpen *kimiOpenWork) *KimiWireFollower {
	return &KimiWireFollower{wirePath: wirePath, leftOpen: leftOpen}
}

// KimiWireFollowerOpen opens and fully scans a wire stream into a follower.
func KimiWireFollowerOpen(wirePath string, leftOpen *kimiOpenWork) (*KimiWireFollower, error) {
	follower := NewKimiWireFollower(wirePath, leftOpen)
	if _, err := follower.Rescan(); err != nil {
		return nil, err
	}
	return follower, nil
}

func (f *KimiWireFollower) WirePath() string {
	return f.wirePath
}

// Snapshot returns the latest materialized level without touching the
// filesystem.
func (f *KimiWireFollower) Snapshot() KimiTaskSnapshot {
	return f.tracker.snapshot()
}

// CurrentTurn is the main-agent turn the latest scan reports.
func (f *KimiWireFollower) CurrentTurn() *KimiNativeTurn {
	if f.tracker.turn == nil {
		return nil
	}
	view := f.tracker.turn.view()
	return &view
}

// LastScanPromptTurnSince is the newest prompt-owned turn at or after
// startedAtMs that the most recent successful scan materialized.
//
// Unlike CurrentTurn, this still finds a turn the scan replaced with a
// successor, which is how a prompt's own final state survives the
// notification turn that opened after it. Kimi's own notification turns are
// never prompt-owned.
func (f *KimiWireFollower) LastScanPromptTurnSince(startedAtMs int64) *KimiNativeTurn {
	candidates := slices.Clone(f.lastScanTurns)
	if f.tracker.turn != nil {
		candidates = append(candidates, *f.tracker.turn)
	}
	var newest *NativeTurn
	for index := range candidates {
		turn := &candidates[index]
		if turn.startedAtMs < startedAtMs || turn.notification {
			continue
		}
		// Iterator::max_by_key keeps the last of equal maxima.
		if newest == nil || turn.startedAtMs >= newest.startedAtMs {
			newest = turn
		}
	}
	if newest == nil {
		return nil
	}
	view := newest.view()
	return &view
}

// TurnUsageFor is the token usage Kimi journalled for a turn the latest scan
// materialized.
//
// A still-current turn reports its accumulated usage; a turn a successor
// replaced reports the final usage retained by the scan that replaced it.
func (f *KimiWireFollower) TurnUsageFor(turn *KimiNativeTurn) *core.TokenUsage {
	scanned := f.scanTurn(turn)
	if scanned == nil || len(scanned.usage) == 0 {
		return nil
	}
	usage := turnTokenUsage(scanned.usage, scanned.usageUnreadable)
	return &usage
}

// TurnFor is the latest known state of one turn identity.
//
// When the turn is still current this is the current turn. Once a successor
// replaced it, this is the final state the last turn-changing scan retained,
// including a diagnostic the replacement scan carried and the retained view
// otherwise loses.
func (f *KimiWireFollower) TurnFor(turn *KimiNativeTurn) *KimiNativeTurn {
	scanned := f.scanTurn(turn)
	if scanned == nil {
		return nil
	}
	view := scanned.view()
	return &view
}

func (f *KimiWireFollower) scanTurn(identity *KimiNativeTurn) *NativeTurn {
	if f.tracker.turn != nil && f.tracker.turn.matchesView(identity) {
		return f.tracker.turn
	}
	for index := range f.lastScanTurns {
		if f.lastScanTurns[index].matchesView(identity) {
			return &f.lastScanTurns[index]
		}
	}
	return nil
}

// TakeTurnBatch drains the main-agent turn changes materialized since the
// previous call.
//
// Oldest first, in journal order. A replacement in one append batch reports
// the superseded turn with its final state followed by the turn that
// replaced it, so a relay can settle and restart in one locked step. A
// failed refresh reports nothing, and a scan that changed no turn state
// (usage-only appends included) reports nothing.
func (f *KimiWireFollower) TakeTurnBatch() []KimiNativeTurn {
	batch := f.turnChanges
	f.turnChanges = nil
	return batch
}

// TakeTaskTerminations drains the native `task.terminated` ids observed by
// incremental appends since the previous call, in journal order.
//
// A complete scan (`open`/`rescan`) is history and reports nothing. A task
// that starts and terminates between two polls is included even though no
// task-level snapshot ever contains it. Duplicate ids are not repeated.
func (f *KimiWireFollower) TakeTaskTerminations() []string {
	terminations := f.taskTerminations
	f.taskTerminations = nil
	return terminations
}

// TurnDiagnosticSince is the current main-agent turn's failure only; older
// failures cannot describe a new prompt.
func (f *KimiWireFollower) TurnDiagnosticSince(startedAtMs int64) *core.TurnDiagnostic {
	turn := f.turnSince(startedAtMs)
	if turn == nil || turn.diagnostic == nil {
		return nil
	}
	diagnostic := *turn.diagnostic
	return &diagnostic
}

// TurnUsageSince is the token consumption Kimi journalled for the current
// main-agent turn.
//
// Kimi's ACP server never puts a `usage` on its prompt response, so the
// durable wire records are the only place a turn's consumption is stated
// (#1064). One `usage.record` is written per model request; the ones scoped
// to the turn are exactly what Kimi itself sums into its own "current turn"
// figure. Session-scoped records (compaction, title generation) and work a
// detached background agent does in its own wire stream belong to no turn
// and are left out.
func (f *KimiWireFollower) TurnUsageSince(startedAtMs int64) *core.TokenUsage {
	turn := f.turnSince(startedAtMs)
	if turn == nil || len(turn.usage) == 0 {
		return nil
	}
	usage := turnTokenUsage(turn.usage, turn.usageUnreadable)
	return &usage
}

// TurnSettledSince reports whether Kimi has written the end of the current
// main-agent turn.
//
// known is false when no journalled turn belongs to a prompt started at or
// after startedAtMs, so a caller can tell "not written yet" from "this wire
// stream does not journal turns at all".
func (f *KimiWireFollower) TurnSettledSince(startedAtMs int64) (settled bool, known bool) {
	turn := f.turnSince(startedAtMs)
	if turn == nil {
		return false, false
	}
	return turn.ended, true
}

func (f *KimiWireFollower) turnSince(startedAtMs int64) *NativeTurn {
	if f.tracker.turn == nil || f.tracker.turn.startedAtMs < startedAtMs {
		return nil
	}
	return f.tracker.turn
}

// Refresh reads complete appended lines, retaining a trailing partial line.
//
// A malformed complete line is an error. The follower commits no state from
// that refresh when parsing fails, so a caller can fail closed.
func (f *KimiWireFollower) Refresh() (KimiWireRefresh, error) {
	current, err := fileStamp(f.wirePath)
	if err != nil {
		return nil, err
	}
	if f.stamp != nil {
		if current.requiresRescan(f.stamp, f.offset) {
			return KimiWireRefreshRescanRequired{}, nil
		}
	} else {
		if _, err := f.Rescan(); err != nil {
			return nil, err
		}
		return KimiWireRefreshUpdated{Value: f.Snapshot()}, nil
	}

	file, err := openWireFile(f.wirePath)
	if err != nil {
		return nil, err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	metadata, err := file.Stat()
	if err != nil {
		return nil, err
	}
	opened, err := fileStampFromMetadata(f.wirePath, metadata)
	if err != nil {
		return nil, err
	}
	if opened.requiresRescan(&current, f.offset) || opened.requiresRescan(f.stamp, f.offset) {
		return KimiWireRefreshRescanRequired{}, nil
	}
	if _, err := file.Seek(int64(f.offset), io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek Kimi wire stream %s: %w", f.wirePath, err)
	}
	appended, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read Kimi wire stream %s: %w", f.wirePath, err)
	}

	candidate := f.tracker.clone()
	candidatePartial := slices.Clone(f.partial)
	candidateLineNumber := f.nextLineNumber
	changes := turnChanges{}
	if f.tracker.turn != nil && f.tracker.turn.ended {
		reported := f.tracker.turn.clone()
		changes.reportedEnded = &reported
	}
	var freshTerminations []string
	if err := parseAppend(&candidate, &candidatePartial, &candidateLineNumber, appended, f.wirePath, &changes, &freshTerminations); err != nil {
		return nil, err
	}

	offset := f.offset + uint64(len(appended))
	if offset < f.offset {
		return nil, errors.New("Kimi wire stream offset overflow")
	}
	updatedStamp, err := fileStamp(f.wirePath)
	if err != nil {
		return nil, err
	}
	// The writer can append while the read is in progress. Keeping the
	// current offset, rather than the metadata length, lets the next refresh
	// catch up with those bytes.
	f.tracker = candidate
	f.partial = candidatePartial
	f.nextLineNumber = candidateLineNumber
	f.offset = offset
	f.stamp = &updatedStamp
	finishChanges(&f.tracker, &changes)
	for index := range changes.turns {
		f.turnChanges = append(f.turnChanges, changes.turns[index].view())
	}
	for _, taskID := range freshTerminations {
		if !slices.Contains(f.taskTerminations, taskID) {
			f.taskTerminations = append(f.taskTerminations, taskID)
		}
	}
	// A scan that reports no turn change must not erase the final data of
	// the prompt turn the boundary scan just reported.
	if len(changes.turns) > 0 {
		f.lastScanTurns = changes.turns
	}
	return KimiWireRefreshUpdated{Value: f.Snapshot()}, nil
}

// Rescan discards incremental state and parses the complete stream again.
//
// A complete scan cannot report history: when the stream still contains the
// turn this follower last observed, the scan reports that turn's final state
// and every later boundary, in order, because the relay may already
// attribute the observed turn and must see how it ended. When continuity
// cannot be proven (the observed turn is gone, or the stream was truncated
// or replaced), the scan only baselines the current turn.
func (f *KimiWireFollower) Rescan() (KimiTaskSnapshot, error) {
	bytes, err := os.ReadFile(f.wirePath)
	if err != nil {
		return KimiTaskSnapshot{}, fmt.Errorf("read Kimi wire stream for full scan %s: %w", f.wirePath, err)
	}
	var previous *NativeTurn
	if f.tracker.turn != nil {
		cloned := f.tracker.turn.clone()
		previous = &cloned
	}
	var tracker TaskTracker
	var partial []byte
	var lineCount uint64
	var changes turnChanges
	if err := parseAppend(&tracker, &partial, &lineCount, bytes, f.wirePath, &changes, &[]string{}); err != nil {
		return KimiTaskSnapshot{}, err
	}
	tracker.endLeftOpen(f.leftOpen)
	finishChanges(&tracker, &changes)
	stamp, err := fileStamp(f.wirePath)
	if err != nil {
		return KimiTaskSnapshot{}, err
	}
	// Truncation or replacement breaks continuity even when an old identity
	// happens to be present: the stream is a different journal.
	continuous := f.stamp == nil || !stamp.requiresRescan(f.stamp, f.offset)
	var reconciled []NativeTurn
	reconciledOK := false
	if continuous {
		reconciled, reconciledOK = reconcileScanTurns(previous, changes.turns)
	}
	var retained, emitted []NativeTurn
	if reconciledOK {
		retained = reconciled
		// A turn already reported ended has no new boundary to publish;
		// only the boundaries after it do.
		if previous != nil && previous.ended && len(retained) > 0 && retained[0].ended {
			emitted = slices.Clone(retained[1:])
		} else {
			emitted = slices.Clone(retained)
		}
		if current := tracker.turn; current != nil {
			for index := range retained {
				if retained[index].sameTurn(current) {
					current.baseline = retained[index].baseline
					break
				}
			}
		}
	} else {
		// No continuity: everything in this stream is history.
		if turn := tracker.turn; turn != nil {
			turn.baseline = true
			retained = []NativeTurn{turn.clone()}
			emitted = []NativeTurn{turn.clone()}
		}
	}
	f.tracker = tracker
	f.nextLineNumber = lineCount
	f.partial = partial
	f.offset = uint64(len(bytes))
	f.stamp = &stamp
	for index := range emitted {
		f.turnChanges = append(f.turnChanges, emitted[index].view())
	}
	f.lastScanTurns = retained
	return f.Snapshot(), nil
}

// finishChanges completes a scan's turn history with the turn that is
// still current.
func finishChanges(tracker *TaskTracker, changes *turnChanges) {
	if turn := tracker.turn; changes.changed && turn != nil &&
		(len(changes.turns) == 0 || !changes.turns[len(changes.turns)-1].sameTurn(turn)) {
		changes.turns = append(changes.turns, turn.clone())
	}
}

// reconcileScanTurns returns the turns a complete scan must report after
// the turn the follower last observed, in journal order.
//
// ok is false (Rust's None) when continuity cannot be proven: the previous
// turn is absent from the new stream, so the caller baselines the current
// turn instead of replaying history.
func reconcileScanTurns(previous *NativeTurn, history []NativeTurn) ([]NativeTurn, bool) {
	if previous == nil {
		return nil, false
	}
	index := slices.IndexFunc(history, func(turn NativeTurn) bool { return turn.sameTurn(previous) })
	if index < 0 {
		return nil, false
	}
	turns := make([]NativeTurn, 0, len(history)-index)
	for position := index; position < len(history); position++ {
		turns = append(turns, history[position].clone())
	}
	if len(turns) > 0 {
		// The turn a relay may already attribute keeps the provenance it had
		// when this follower last observed it.
		turns[0].baseline = previous.baseline
	}
	// These boundaries happened after the last observation even though this
	// complete scan is the first thing to materialize them.
	for position := 1; position < len(turns); position++ {
		turns[position].baseline = false
	}
	return turns, true
}

// ResolveSessionDir resolves the final index entry for sessionID, then
// validates its native directory and state identity before returning its
// canonical path. (acp.rs re-exports it as resolve_kimi_session_dir.)
func ResolveSessionDir(kimiHome string, sessionID string) (string, error) {
	if sessionID == "" {
		return "", errors.New("Kimi session id must not be empty")
	}
	canonicalHome, err := core.Canonicalize(kimiHome)
	if err != nil {
		return "", fmt.Errorf("canonicalize Kimi home while resolving session %s: %s: %w",
			sessionConfigDebugString(sessionID), kimiHome, err)
	}
	if info, err := os.Stat(canonicalHome); err != nil || !info.IsDir() {
		return "", errors.New("Kimi home is not a directory")
	}

	indexPath := filepath.Join(canonicalHome, sessionIndexFile)
	index, err := os.ReadFile(indexPath)
	if err != nil {
		return "", fmt.Errorf("read Kimi session index %s: %w", indexPath, err)
	}
	var selectedSessionDir *string
	lines, err := completeLines(index, indexPath)
	if err != nil {
		return "", err
	}
	for _, line := range lines {
		if kimiAllASCIIWhitespace(line.line) {
			continue
		}
		entry, err := jsonvalue.Parse(line.line)
		if err != nil {
			return "", fmt.Errorf("parse Kimi session index %s line %d: %w", indexPath, line.number+1, err)
		}
		object, ok := entry.(jsonvalue.Object)
		if !ok {
			return "", fmt.Errorf("Kimi session index %s line %d is not an object", indexPath, line.number+1)
		}
		if id, isText := acpFeaturesString(object, "sessionId"); !isText || id != sessionID {
			continue
		}
		sessionDir, ok := acpFeaturesString(object, "sessionDir")
		if !ok {
			return "", fmt.Errorf("Kimi session index %s line %d matching %s lacks string sessionDir",
				indexPath, line.number+1, sessionConfigDebugString(sessionID))
		}
		selectedSessionDir = &sessionDir
	}

	if selectedSessionDir == nil {
		return "", fmt.Errorf("Kimi session index %s has no session %s", indexPath, sessionConfigDebugString(sessionID))
	}
	sessionDir := *selectedSessionDir
	if !filepath.IsAbs(sessionDir) {
		return "", fmt.Errorf("Kimi session directory is not absolute: %s", sessionDir)
	}
	canonicalSession, err := core.Canonicalize(sessionDir)
	if err != nil {
		return "", fmt.Errorf("canonicalize Kimi session directory %s: %w", sessionDir, err)
	}
	if canonicalSession == canonicalHome || !kimiPathStartsWith(canonicalSession, canonicalHome) {
		return "", fmt.Errorf("Kimi session directory escapes Kimi home: %s", canonicalSession)
	}
	if info, err := os.Stat(canonicalSession); err != nil || !info.IsDir() {
		return "", fmt.Errorf("Kimi session directory is not a directory: %s", canonicalSession)
	}

	statePath := filepath.Join(canonicalSession, stateFile)
	canonicalState, err := core.Canonicalize(statePath)
	if err != nil {
		return "", fmt.Errorf("canonicalize Kimi session state %s: %w", statePath, err)
	}
	if !kimiPathStartsWith(canonicalState, canonicalSession) {
		return "", fmt.Errorf("Kimi session state escapes session directory: %s", canonicalState)
	}
	stateBytes, err := os.ReadFile(canonicalState)
	if err != nil {
		return "", fmt.Errorf("read Kimi session state %s: %w", canonicalState, err)
	}
	state, err := jsonvalue.Parse(stateBytes)
	if err != nil {
		return "", fmt.Errorf("parse Kimi session state %s: %w", canonicalState, err)
	}
	idValue, ok := acpFeaturesGet(state, "id")
	if !ok {
		idValue, ok = acpFeaturesGet(state, "sessionId")
	}
	stateID, isText := idValue.(string)
	if !ok || !isText {
		return "", fmt.Errorf("Kimi session state %s lacks string id", canonicalState)
	}
	if stateID != sessionID {
		return "", fmt.Errorf("Kimi session state id %s does not match requested session %s",
			sessionConfigDebugString(stateID), sessionConfigDebugString(sessionID))
	}
	return canonicalSession, nil
}

type TaskTracker struct {
	nativeAgents map[string]KimiNativeAgent
	turn         *NativeTurn
	// active is ordered by task id when snapshotted (Rust BTreeMap).
	active map[string]KimiBackgroundTask
}

// clone is a deep copy, so a failed refresh commits nothing.
func (t *TaskTracker) clone() TaskTracker {
	clone := TaskTracker{
		nativeAgents: maps.Clone(t.nativeAgents),
		active:       maps.Clone(t.active),
	}
	if t.turn != nil {
		turn := t.turn.clone()
		clone.turn = &turn
	}
	return clone
}

type NativeTurn struct {
	// id is the turn's `turnId`, when the record that opened it had one.
	id          *KimiNativeTurnID
	startedAtMs int64
	ended       bool
	// failed: the closing record said `reason: "failed"`.
	failed     bool
	diagnostic *core.TurnDiagnostic
	// baseline: this turn's opener was materialized by a complete scan.
	baseline bool
	// notification: this turn's opener was Kimi's own notification turn.
	notification bool
	// notificationTaskID is the native task a notification turn answers.
	notificationTaskID *string
	// usage is the turn-scoped consumption per model, as Kimi journalled it.
	usage map[string]NativeUsage
	// usageUnreadable: a usage record this build cannot read; the turn total
	// is then a floor, not a whole-turn report, and must not enter session
	// totals.
	usageUnreadable bool
}

// clone is Rust's derived Clone: no map or pointer is shared.
func (t *NativeTurn) clone() NativeTurn {
	turn := *t
	turn.usage = maps.Clone(t.usage)
	if t.id != nil {
		id := *t.id
		turn.id = &id
	}
	if t.diagnostic != nil {
		diagnostic := *t.diagnostic
		turn.diagnostic = &diagnostic
	}
	if t.notificationTaskID != nil {
		taskID := *t.notificationTaskID
		turn.notificationTaskID = &taskID
	}
	return turn
}

func (t *NativeTurn) view() KimiNativeTurn {
	turn := KimiNativeTurn{
		ID:                 t.id,
		StartedAtMs:        t.startedAtMs,
		Ended:              t.ended,
		Failed:             t.failed,
		Diagnostic:         t.diagnostic,
		Baseline:           t.baseline,
		Notification:       t.notification,
		NotificationTaskID: t.notificationTaskID,
	}
	return turn.clone()
}

func (t *NativeTurn) sameTurn(other *NativeTurn) bool {
	return kimiSameTurnID(t.id, other.id, t.startedAtMs, other.startedAtMs)
}

func (t *NativeTurn) matchesView(turn *KimiNativeTurn) bool {
	return kimiSameTurnID(t.id, turn.ID, t.startedAtMs, turn.StartedAtMs)
}

// NativeUsage is one Kimi `usage.record` payload.
type NativeUsage struct {
	inputOther    uint64
	output        uint64
	cacheRead     uint64
	cacheCreation uint64
}

func (u *NativeUsage) add(other NativeUsage) {
	u.inputOther = core.SaturatingAddUint64(u.inputOther, other.inputOther)
	u.output = core.SaturatingAddUint64(u.output, other.output)
	u.cacheRead = core.SaturatingAddUint64(u.cacheRead, other.cacheRead)
	u.cacheCreation = core.SaturatingAddUint64(u.cacheCreation, other.cacheCreation)
}

// tokenUsage converts the payload: Kimi counts cache reads and cache writes
// outside `inputOther`; every other harness reports one input figure that
// contains them.
func (u NativeUsage) tokenUsage() core.TokenUsage {
	input := core.SaturatingAddUint64(core.SaturatingAddUint64(u.inputOther, u.cacheRead), u.cacheCreation)
	cacheRead, cacheCreation := u.cacheRead, u.cacheCreation
	return core.TokenUsage{
		Scope:        core.UsageScopeTurn,
		TotalTokens:  core.SaturatingAddUint64(input, u.output),
		InputTokens:  input,
		OutputTokens: u.output,
		// Kimi counts thinking inside its output tokens and reports no
		// separate figure.
		CachedReadTokens:  &cacheRead,
		CachedWriteTokens: &cacheCreation,
	}
}

func turnTokenUsage(byModel map[string]NativeUsage, unreadable bool) core.TokenUsage {
	var total NativeUsage
	modelUsage := map[string]core.TokenUsage{}
	models := slices.Sorted(maps.Keys(byModel))
	for _, model := range models {
		usage := byModel[model]
		total.add(usage)
		modelUsage[model] = usage.tokenUsage()
	}
	usage := total.tokenUsage()
	if unreadable {
		usage.Scope = core.UsageScopeUnspecified
		for model, tokens := range modelUsage {
			tokens.Scope = core.UsageScopeUnspecified
			modelUsage[model] = tokens
		}
	}
	usage.ProviderDetails = &core.ProviderTurnUsage{ModelUsage: modelUsage}
	return usage
}

// parseUsageRecord reads one `usage.record` payload; ok is false when this
// build cannot read it.
func parseUsageRecord(record any) (model string, usage NativeUsage, ok bool) {
	model, ok = acpFeaturesString(record, "model")
	if !ok {
		return "", NativeUsage{}, false
	}
	value, _ := acpFeaturesGet(record, "usage")
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return "", NativeUsage{}, false
	}
	var counters NativeUsage
	for _, field := range []struct {
		name    string
		counter *uint64
	}{
		{"inputOther", &counters.inputOther},
		{"output", &counters.output},
		{"inputCacheRead", &counters.cacheRead},
		{"inputCacheCreation", &counters.cacheCreation},
	} {
		value, present := object.Get(field.name)
		if !present || value == nil {
			*field.counter = 0
			continue
		}
		number, ok := acpFeaturesAsU64(value)
		if !ok {
			return "", NativeUsage{}, false
		}
		*field.counter = number
	}
	return model, counters, true
}

func (t *TaskTracker) snapshot() KimiTaskSnapshot {
	tasks := []KimiBackgroundTask{}
	for _, id := range slices.Sorted(maps.Keys(t.active)) {
		tasks = append(tasks, t.active[id])
	}
	snapshot := KimiTaskSnapshot{
		NativeAgents: maps.Clone(t.nativeAgents),
		Tasks:        tasks,
	}
	if snapshot.NativeAgents == nil {
		snapshot.NativeAgents = map[string]KimiNativeAgent{}
	}
	if t.turn != nil {
		turn := t.turn.view()
		snapshot.Turn = &turn
	}
	return snapshot
}

func (t *TaskTracker) apply(event TaskEvent) {
	if t.nativeAgents == nil {
		t.nativeAgents = map[string]KimiNativeAgent{}
	}
	if t.active == nil {
		t.active = map[string]KimiBackgroundTask{}
	}
	switch kind := event.kind.(type) {
	case TaskEventKindStarted:
		task := kind.Value
		if task.IsAgent {
			t.nativeAgents[task.TaskID] = KimiNativeAgent{Task: task, State: core.NativeAgentStateRunning}
		}
		t.active[task.TaskID] = task
	case TaskEventKindTerminated:
		if agent, ok := t.nativeAgents[kind.TaskID]; ok {
			agent.State = kind.State
			t.nativeAgents[kind.TaskID] = agent
		}
		delete(t.active, kind.TaskID)
	}
}

// kimiOpenWork is the turn and the tasks a Kimi journal shows unfinished.
type kimiOpenWork struct {
	turn  *NativeTurn
	tasks map[string]KimiBackgroundTask
}

// readKimiOpenWork reads what the session that spec resumes has unfinished.
// Called while no Kimi process runs, that is what dead processes left behind.
func readKimiOpenWork(spec *LaunchSpec) (*kimiOpenWork, error) {
	key := spec.Harness.HomeEnv()
	home, ok := core.LookupEnvironment(spec.Environment, key)
	if !ok {
		return nil, fmt.Errorf("the Kimi launch has no %s", key)
	}
	sessionDir, err := ResolveSessionDir(spec.Harness.HomeFromEnvironment(home), *spec.ResumeSession)
	if err != nil {
		return nil, err
	}
	follower, err := KimiWireFollowerOpen(kimiMainWirePath(sessionDir), nil)
	if err != nil {
		return nil, err
	}
	work := &kimiOpenWork{tasks: follower.tracker.active}
	if turn := follower.tracker.turn; turn != nil && !turn.ended {
		work.turn = turn
	}
	return work, nil
}

// kimiMainWirePath is the main agent's journal in a Kimi session directory.
func kimiMainWirePath(sessionDir string) string {
	return filepath.Join(sessionDir, "agents/main/wire.jsonl")
}

// endLeftOpen ends the turn and the tasks an earlier Kimi process left open.
// That process can no longer end them, and Kimi neither resumes them nor
// journals their end when it loads the session (#2221). They are recognized by
// ID and opening record, not by their place in the file or their age: Kimi can
// rewrite the journal when it loads it, and the clock can be set back.
func (t *TaskTracker) endLeftOpen(left *kimiOpenWork) {
	if left == nil {
		return
	}
	if t.turn != nil && left.turn != nil && t.turn.startedAtMs == left.turn.startedAtMs && t.turn.sameTurn(left.turn) {
		t.turn.ended = true
	}
	for id, task := range left.tasks {
		if active, ok := t.active[id]; ok && active.StartedAtMs == task.StartedAtMs {
			t.apply(TaskEvent{kind: TaskEventKindTerminated{TaskID: id, State: core.NativeAgentStateDisconnected}})
		}
	}
}

type TaskEvent struct {
	kind TaskEventKind
}

//sumtype:decl
type TaskEventKind interface {
	isTaskEventKind()
}

type TaskEventKindStarted struct{ Value KimiBackgroundTask }

type TaskEventKindTerminated struct {
	TaskID string
	State  core.NativeAgentState
}

func (TaskEventKindStarted) isTaskEventKind()    {}
func (TaskEventKindTerminated) isTaskEventKind() {}

type FileStamp struct {
	len uint64
	// modified is nil where the platform reports no modification time.
	modified *time.Time
	prefix   []byte
	// device and inode are the file identity, compared only where
	// kimiFileIdentityKnown (Rust reads them on Unix only).
	device uint64
	inode  uint64
}

func (s *FileStamp) requiresRescan(previous *FileStamp, offset uint64) bool {
	if s.len < offset {
		return true
	}
	if kimiFileIdentityKnown && (s.device != previous.device || s.inode != previous.inode) {
		return true
	}
	common := min(len(s.prefix), len(previous.prefix))
	if string(s.prefix[:common]) != string(previous.prefix[:common]) {
		return true
	}
	// On platforms without a file identity API, a same-length rewrite is
	// still detectable when its modification time changes.
	return s.len == offset && !kimiSameTime(s.modified, previous.modified)
}

// kimiSameTime compares two optional modification times.
func kimiSameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func openWireFile(path string) (*os.File, error) {
	metadata, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("stat Kimi wire stream %s: %w", path, err)
	}
	if err := ensureRegularFile(metadata, path, "Kimi wire stream"); err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open Kimi wire stream %s: %w", path, err)
	}
	return file, nil
}

func ensureRegularFile(metadata os.FileInfo, path string, label string) error {
	if core.ModeIsLink(metadata.Mode()) || !metadata.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file: %s", label, path)
	}
	return nil
}

func fileStamp(path string) (FileStamp, error) {
	metadata, err := os.Lstat(path)
	if err != nil {
		return FileStamp{}, fmt.Errorf("stat Kimi wire stream %s: %w", path, err)
	}
	if err := ensureRegularFile(metadata, path, "Kimi wire stream"); err != nil {
		return FileStamp{}, err
	}
	return fileStampFromMetadata(path, metadata)
}

func fileStampFromMetadata(path string, metadata os.FileInfo) (FileStamp, error) {
	file, err := os.Open(path)
	if err != nil {
		return FileStamp{}, fmt.Errorf("open Kimi wire stream for fingerprint %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	prefix := make([]byte, min(fileIDSampleBytes, int(max(metadata.Size(), 0))))
	read := 0
	for read < len(prefix) {
		count, err := file.Read(prefix[read:])
		if count == 0 {
			if err != nil && !errors.Is(err, io.EOF) {
				return FileStamp{}, fmt.Errorf("read Kimi wire stream fingerprint %s: %w", path, err)
			}
			prefix = prefix[:read]
			break
		}
		read += count
	}
	modified := metadata.ModTime()
	device, inode := kimiFileIdentity(metadata)
	return FileStamp{
		len:      uint64(max(metadata.Size(), 0)),
		modified: &modified,
		prefix:   prefix,
		device:   device,
		inode:    inode,
	}, nil
}

// kimiWireLine is one line of a wire stream and its zero-based number (Rust
// `(u64, &[u8])`).
type kimiWireLine struct {
	number uint64
	line   []byte
}

func completeLines(bytes []byte, path string) ([]kimiWireLine, error) {
	var lines []kimiWireLine
	start := 0
	var lineNumber uint64
	for index, b := range bytes {
		if b != '\n' {
			continue
		}
		line := bytes[start:index]
		if err := ensureLineSize(line, path, lineNumber); err != nil {
			return nil, err
		}
		lines = append(lines, kimiWireLine{number: lineNumber, line: trimCR(line)})
		lineNumber++
		start = index + 1
	}
	if start < len(bytes) {
		line := bytes[start:]
		if err := ensureLineSize(line, path, lineNumber); err != nil {
			return nil, err
		}
		lines = append(lines, kimiWireLine{number: lineNumber, line: trimCR(line)})
	}
	return lines, nil
}

// turnChanges is the main-agent turn changes one append materialized.
//
// Kept as NativeTurn (rather than the public view) until the scan commits,
// so a turn's final state is the one reported even when it ends later in
// the same append.
type turnChanges struct {
	turns   []NativeTurn
	changed bool
	// reportedEnded is the turn already reported as current ended by an
	// earlier scan.
	reportedEnded *NativeTurn
}

func (c *turnChanges) push(turn *NativeTurn) {
	if len(c.turns) == 0 || !c.turns[len(c.turns)-1].sameTurn(turn) {
		c.turns = append(c.turns, turn.clone())
	}
}

func (c *turnChanges) wasReportedEnded(turn *NativeTurn) bool {
	return c.reportedEnded != nil && c.reportedEnded.sameTurn(turn)
}

func parseAppend(tracker *TaskTracker, partial *[]byte, nextLineNumber *uint64, appended []byte, path string, changes *turnChanges, taskTerminations *[]string) error {
	*partial = append(*partial, appended...)
	start := 0
	lineNumber := *nextLineNumber
	for index, b := range *partial {
		if b != '\n' {
			continue
		}
		line := (*partial)[start:index]
		if err := ensureLineSize(line, path, lineNumber); err != nil {
			return err
		}
		if err := parseLine(tracker, trimCR(line), lineNumber, path, changes, taskTerminations); err != nil {
			return err
		}
		lineNumber++
		start = index + 1
	}
	if start == 0 {
		if err := ensureLineSize(*partial, path, lineNumber); err != nil {
			return err
		}
	} else {
		tail := slices.Clone((*partial)[start:])
		if err := ensureLineSize(tail, path, lineNumber); err != nil {
			return err
		}
		*partial = tail
	}
	*nextLineNumber = lineNumber
	return nil
}

func ensureLineSize(line []byte, path string, lineNumber uint64) error {
	if len(line) > maxWireLineBytes {
		return fmt.Errorf("Kimi wire stream %s line %d exceeds %d bytes", path, lineNumber+1, maxWireLineBytes)
	}
	return nil
}

func trimCR(line []byte) []byte {
	if len(line) > 0 && line[len(line)-1] == '\r' {
		return line[:len(line)-1]
	}
	return line
}

func nativeTurnID(value any) *KimiNativeTurnID {
	if text, ok := value.(string); ok {
		return KimiNativeTurnText(text)
	}
	if number, ok := acpFeaturesAsU64(value); ok {
		return KimiNativeTurnNumber(number)
	}
	return nil
}

// isNotificationTurn: Kimi marks a turn it started for a task notification
// instead of a prompt.
func isNotificationTurn(record any) bool {
	if trigger, ok := acpFeaturesString(record, "trigger"); ok && trigger == "notify" {
		return true
	}
	origin, present := acpFeaturesGet(record, "origin")
	if !present {
		return false
	}
	kind, ok := acpFeaturesString(origin, "kind")
	return ok && kind == "task"
}

// notificationTaskID is the native task a notification turn answers.
func notificationTaskID(record any) *string {
	if !isNotificationTurn(record) {
		return nil
	}
	origin, hasOrigin := acpFeaturesGet(record, "origin")
	if hasOrigin {
		if taskID, ok := acpFeaturesString(origin, "taskId"); ok && taskID != "" {
			return &taskID
		}
		if notification, ok := acpFeaturesString(origin, "notificationId"); ok {
			if taskID, ok := taskIDFromNotification(notification); ok {
				return &taskID
			}
		}
	}
	if promptID, ok := acpFeaturesString(record, "promptId"); ok {
		if taskID, ok := taskIDFromNotification(promptID); ok {
			return &taskID
		}
	}
	return nil
}

// taskIDFromNotification is `task:<id>:<status>` -> `<id>`.
func taskIDFromNotification(text string) (string, bool) {
	rest, ok := strings.CutPrefix(text, "task:")
	if !ok {
		return "", false
	}
	index := strings.LastIndexByte(rest, ':')
	if index < 0 {
		return "", false
	}
	taskID, status := rest[:index], rest[index+1:]
	if taskID == "" || status == "" {
		return "", false
	}
	return taskID, true
}

func parseLine(tracker *TaskTracker, line []byte, lineNumber uint64, path string, changes *turnChanges, taskTerminations *[]string) error {
	if kimiAllASCIIWhitespace(line) {
		return nil
	}
	record, err := jsonvalue.Parse(line)
	if err != nil {
		return fmt.Errorf("parse Kimi wire stream %s line %d: %w", path, lineNumber+1, err)
	}
	eventType, ok := acpFeaturesString(record, "type")
	if !ok {
		return nil
	}
	// Kimi Code 2.0.2 opens a main-agent turn in its journal with
	// `turn.prompt`: its `turn.started` event is observable only and never
	// written to `wire.jsonl` (#1132). `turn.started` is still read in case a
	// build journals it.
	if eventType == "turn.prompt" || eventType == "turn.started" || eventType == "turn.ended" {
		// The main agent's records say `agentId: "main"`; an earlier Kimi
		// wrote no `agentId` into the main agent's own stream at all.
		if agent, present := acpFeaturesGet(record, "agentId"); present {
			if text, isText := agent.(string); !isText || text != "main" {
				return nil
			}
		}
		// An earlier Kimi wrote no `turnId` on the prompt record either.
		var id *KimiNativeTurnID
		if value, present := acpFeaturesGet(record, "turnId"); present {
			id = nativeTurnID(value)
		}
		notification := isNotificationTurn(record)
		taskID := notificationTaskID(record)
		if eventType != "turn.ended" {
			// A second opener of the turn already open adds nothing, but a
			// later record may carry the notification origin the first one
			// lacked. The turn stays current, so the scan's end reports its
			// final state.
			if id != nil && tracker.turn != nil && !tracker.turn.ended && tracker.turn.id != nil && *tracker.turn.id == *id {
				if notification && !tracker.turn.notification {
					tracker.turn.notification = true
					changes.changed = true
				}
				if tracker.turn.notificationTaskID == nil && taskID != nil {
					taskID := *taskID
					tracker.turn.notificationTaskID = &taskID
					changes.changed = true
				}
				return nil
			}
			changes.changed = true
			// An opener always invalidates the preceding failure, even if
			// malformed. Retain an ended or replaced predecessor for this scan
			// so a relay can settle it before starting its successor. A turn
			// already reported as current ended by an earlier scan is not
			// repeated.
			if previous := tracker.turn; previous != nil && !changes.wasReportedEnded(previous) {
				changes.push(previous)
			}
			tracker.turn = nil
			if value, present := acpFeaturesGet(record, "time"); present {
				if time, ok := acpFeaturesAsI64(value); ok {
					tracker.turn = &NativeTurn{
						id:                 id,
						startedAtMs:        time,
						notification:       notification,
						notificationTaskID: taskID,
						usage:              map[string]NativeUsage{},
					}
				}
			}
		} else if turn := tracker.turn; turn != nil &&
			(turn.id == nil || id == nil || *turn.id == *id) && !turn.ended {
			turn.ended = true
			reason, _ := acpFeaturesString(record, "reason")
			turn.failed = reason == "failed"
			turn.diagnostic = nil
			if turn.failed {
				if failure, present := acpFeaturesGet(record, "error"); present {
					turn.diagnostic = core.TurnDiagnosticFromProvider(failure)
				}
			}
			changes.changed = true
			changes.push(turn)
		}
		return nil
	}
	if eventType == usageRecord {
		// The main agent's own stream; a record written for another agent, or
		// one Kimi scoped to the session rather than the turn, is not this
		// turn's consumption.
		agentID, isText := acpFeaturesString(record, "agentId")
		scope, _ := acpFeaturesString(record, "usageScope")
		if (isText && agentID != "main") || scope != "turn" {
			return nil
		}
		// A malformed counter must not fail the follower: background-task
		// tracking blocks worker replacement, and losing that over an
		// accounting field would be a worse outcome than an unreadable total.
		if turn := tracker.turn; turn != nil && !turn.ended {
			if model, usage, ok := parseUsageRecord(record); ok {
				if turn.usage == nil {
					turn.usage = map[string]NativeUsage{}
				}
				total := turn.usage[model]
				total.add(usage)
				turn.usage[model] = total
			} else {
				turn.usageUnreadable = true
			}
		}
		return nil
	}
	eventKind, ok := taskEventKind(eventType)
	if !ok {
		return nil
	}
	event, err := parseTaskEvent(record, eventKind)
	if err != nil {
		return fmt.Errorf("parse Kimi task lifecycle record in %s line %d: %w", path, lineNumber+1, err)
	}
	if event != nil {
		// A task can start and terminate between two scans, so its id never
		// appears in a task-level snapshot. The termination record itself is
		// then the only evidence the caller gets.
		if terminated, ok := event.kind.(TaskEventKindTerminated); ok {
			*taskTerminations = append(*taskTerminations, terminated.TaskID)
		}
		tracker.apply(*event)
	}
	return nil
}

type TaskEventType int

const (
	TaskEventTypeStarted TaskEventType = iota
	TaskEventTypeTerminated
)

func taskEventKind(eventType string) (TaskEventType, bool) {
	switch eventType {
	case taskStarted, legacyTaskStarted:
		return TaskEventTypeStarted, true
	case taskTerminated, legacyTaskTerminated:
		return TaskEventTypeTerminated, true
	}
	return 0, false
}

// parseTaskEvent reads one task lifecycle record; nil when the record is not
// a detached main-agent task.
func parseTaskEvent(record any, eventKind TaskEventType) (*TaskEvent, error) {
	recordAgent, recordHasAgent := acpFeaturesGet(record, "agentId")
	if recordHasAgent {
		agentID, ok := recordAgent.(string)
		if !ok {
			return nil, errors.New("lifecycle record agentId is not a string")
		}
		if agentID != "main" {
			return nil, nil
		}
	}
	infoValue, _ := acpFeaturesGet(record, "info")
	info, ok := infoValue.(jsonvalue.Object)
	if !ok {
		return nil, errors.New("lifecycle record lacks object info")
	}
	if infoAgent, present := info.Get("agentId"); present {
		if _, ok := infoAgent.(string); !ok {
			return nil, errors.New("lifecycle record info.agentId is not a string")
		}
	} else if !recordHasAgent {
		return nil, errors.New("lifecycle record lacks agentId")
	}

	// Kimi journals detached agents and detached shell processes the same
	// way; both are background work a turn is no longer waiting on.
	if kindValue, present := info.Get("kind"); present {
		kind, ok := kindValue.(string)
		if !ok {
			return nil, errors.New("lifecycle record kind is not a string")
		}
		if kind != "agent" && kind != "process" {
			return nil, nil
		}
	} else if eventKind == TaskEventTypeStarted {
		return nil, errors.New("task lifecycle record lacks kind")
	}
	if detachedValue, present := info.Get("detached"); present {
		detached, ok := detachedValue.(bool)
		if !ok {
			return nil, errors.New("lifecycle record detached is not a boolean")
		}
		if !detached {
			return nil, nil
		}
	} else if eventKind == TaskEventTypeStarted {
		return nil, errors.New("task lifecycle record lacks detached")
	}

	taskID, ok := acpFeaturesString(info, "taskId")
	if !ok || taskID == "" {
		return nil, errors.New("task lifecycle record lacks non-empty taskId")
	}
	checkStatus := func() error {
		if status, present := info.Get("status"); present {
			if _, ok := status.(string); !ok {
				return errors.New("task lifecycle record status is not a string")
			}
		}
		return nil
	}
	switch eventKind {
	case TaskEventTypeStarted:
		description, ok := acpFeaturesString(info, "description")
		if !ok {
			return nil, errors.New("task start record lacks string description")
		}
		startedValue, _ := info.Get("startedAt")
		startedAtMs, ok := acpFeaturesAsI64(startedValue)
		if !ok {
			return nil, errors.New("task start record lacks integer startedAt")
		}
		if err := checkStatus(); err != nil {
			return nil, err
		}
		kind, _ := acpFeaturesString(info, "kind")
		parentToolCallID, err := optionalString(info, "parentToolCallId")
		if err != nil {
			return nil, err
		}
		return &TaskEvent{
			kind: TaskEventKindStarted{Value: KimiBackgroundTask{
				IsAgent:          kind == "agent",
				TaskID:           taskID,
				Description:      description,
				StartedAtMs:      startedAtMs,
				ParentToolCallID: parentToolCallID,
			}},
		}, nil
	default:
		if err := checkStatus(); err != nil {
			return nil, err
		}
		state := core.NativeAgentStateDisconnected
		switch status, _ := acpFeaturesString(info, "status"); status {
		case "completed", "done":
			state = core.NativeAgentStateCompleted
		case "failed", "error":
			state = core.NativeAgentStateFailed
		case "cancelled", "canceled", "stopped":
			state = core.NativeAgentStateCancelled
		}
		return &TaskEvent{
			kind: TaskEventKindTerminated{TaskID: taskID, State: state},
		}, nil
	}
}

func optionalString(object jsonvalue.Object, field string) (*string, error) {
	value, ok := object.Get(field)
	if !ok || value == nil {
		return nil, nil
	}
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("lifecycle record %s is not a string", field)
	}
	return &text, nil
}

// kimiAllASCIIWhitespace is `line.iter().all(u8::is_ascii_whitespace)`.
func kimiAllASCIIWhitespace(line []byte) bool {
	for _, b := range line {
		switch b {
		case ' ', '\t', '\n', '\x0c', '\r':
		default:
			return false
		}
	}
	return true
}

// kimiPathStartsWith is Rust's Path::starts_with for two canonical paths:
// whether base is a component prefix of path.
func kimiPathStartsWith(path, base string) bool {
	relative, err := filepath.Rel(base, path)
	if err != nil {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}
