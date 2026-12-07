// Port of mj-sessionwiki/src/sessionwiki.rs.
//
// Publishing Mjolnir's own checkpointed sessions into the user's SessionWiki
// index, and the daemon-side job that keeps that index current.
//
// SessionWiki keeps one searchable index of AI coding sessions across every
// tool a user runs. Mjolnir links it as a library and registers MjolnirAdapter
// beside SessionWiki's built-in adapters, so a Mjolnir session is searchable
// next to a Claude Code or Codex one. The adapter is a "shared store" adapter:
// the indexer enumerates recorded sessions and asks this adapter to parse
// transcripts whose stored activity has changed.
//
// Rust re-exports mj_core::state::ArchiveSpacePreview here; Go has no
// re-exports, so callers use core.ArchiveSpacePreview.

package sessionwiki

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// mjolnirTool is Rust's TOOL: the tool name every Mjolnir instance publishes
// under. One name means one search partition; reconciliation is scoped per
// instance instead (see MjolnirAdapter.ReconcileScope).
const mjolnirTool = "mjolnir"

// sessionParseFormatVersion: the low token slot identifies the Session
// projection format. Raising it makes rows indexed by older parse rules
// stale exactly once.
const sessionParseFormatVersion int64 = 3
const changeTokenSlotBits uint32 = 10

// sessionChangeToken packs a session's change token with the summary and
// parse format versions, saturating as Rust does.
func sessionChangeToken(token int64) int64 {
	return core.SaturatingAddInt64(
		core.SaturatingAddInt64(
			core.SaturatingMulInt64(token, int64(1)<<(changeTokenSlotBits*2)),
			core.SaturatingMulInt64(int64(transcript.SummaryVersion), int64(1)<<changeTokenSlotBits),
		),
		sessionParseFormatVersion,
	)
}

// archiveFile is one checkpoint archive on disk, reduced to what indexing
// needs.
type archiveFile struct {
	path     string
	frontier uint64
	// token is the modification time in epoch seconds, SessionWiki's change
	// token.
	token int64
}

// indexedProjectDirectoryResult is one session's entry of
// indexedSessions.projectDirectories (Rust's `Result<Option<PathBuf>,
// String>`): err when it could not be resolved, otherwise path, nil for
// none.
type indexedProjectDirectoryResult struct {
	path *string
	err  *string
}

// indexedSessions is Rust's `Sessions`: what indexing needs from controller
// state: which sessions exist, which of them are sub-agent children, and
// which have a stored conversation.
type indexedSessions struct {
	records   core.SnapshotMap[string, core.SessionRecord]
	ownership topLevelSnapshot
	// projectDirectories is the effective agent working directory derived
	// through State.Checkout. Errors are retained so a malformed bundle
	// cannot silently index with an empty project.
	projectDirectories map[string]indexedProjectDirectoryResult
	// live is session id to change token, for sessions indexed from the
	// projection.
	live          map[string]int64
	activityError bool
}

// indexedSessionsOf is Rust's Sessions::of.
func indexedSessionsOf(state *core.StateState, config *core.Config) indexedSessions {
	activity, err := liveTokens(state)
	activityError := err != nil
	live := activity
	if err != nil {
		slog.Warn("could not read session activity for SessionWiki", "error", err)
		live = map[string]int64{}
	}
	logged, err := store.SessionNativeConversations()
	if err != nil {
		slog.Warn("could not read the native conversation log for SessionWiki", "error", err)
		logged = store.NativeConversations{}
	}
	return indexedSessions{
		records:            state.Sessions,
		ownership:          topLevelSnapshotFromState(state, logged),
		projectDirectories: projectDirectoriesOf(state, config),
		live:               live,
		activityError:      activityError,
	}
}

func projectDirectoriesOf(state *core.StateState, config *core.Config) map[string]indexedProjectDirectoryResult {
	directories := map[string]indexedProjectDirectoryResult{}
	for sessionID, record := range state.Sessions.All() {
		directory, ok, err := IndexedProjectDirectory(state, config, sessionID, record)
		switch {
		case err != nil:
			// Rust's `{error:#}`: the error and its causes.
			message := err.Error()
			directories[sessionID] = indexedProjectDirectoryResult{err: &message}
		case ok:
			directories[sessionID] = indexedProjectDirectoryResult{path: &directory}
		default:
			directories[sessionID] = indexedProjectDirectoryResult{}
		}
	}
	return directories
}

// IndexedProjectDirectory is the project path SessionWiki should search for
// this session: the attached or managed raw checkout, or the primary
// repository in a managed workspace. false when there is none.
func IndexedProjectDirectory(state *core.StateState, config *core.Config, sessionID string, record *core.SessionRecord) (string, bool, error) {
	checkout, err := state.Checkout(sessionID)
	if err != nil {
		return "", false, err
	}
	switch effective := checkout.Effective().(type) {
	case core.CheckoutAttached:
		return effective.Path, true, nil
	case core.CheckoutManagedWorktree:
		directory, ok := effective.ProjectDirectory()
		return directory, ok, nil
	case core.CheckoutManagedWorkspace:
		if config == nil {
			return "", false, nil
		}
		bundle := record.ProjectBundle(config)
		if bundle == nil {
			return "", false, nil
		}
		var primary *core.ProjectRepository
		for i := range bundle.Repositories {
			if bundle.Repositories[i].ID == bundle.PrimaryRepo {
				primary = &bundle.Repositories[i]
				break
			}
		}
		if primary == nil {
			return "", false, fmt.Errorf("session bundle has no primary repository %s", core.RustDebugString(bundle.PrimaryRepo))
		}
		var workspaceRoot string
		if record.Target != nil {
			backend, err := targets.BackendLocator(record.Target, record, config)
			if err != nil {
				return "", false, fmt.Errorf("resolve the session target for SessionWiki: %w", err)
			}
			workspaceRoot = targets.WorkspaceRoot(&backend, record.ContainerWorkspace, record.ID)
		} else {
			workspaceRoot = core.ContainerWorkspaceRoot(record.ContainerWorkspace)
		}
		return targets.AgentWorkingDirectoryAt(workspaceRoot, primary.Destination), true, nil
	}
	// CheckoutBorrowed: State.Checkout resolves borrowed sessions.
	panic("State::checkout resolves borrowed sessions")
}

// liveTokens is the change token of every session with a stored transcript,
// including stopped sessions. The activity query reads only session headers
// and indexed existence checks.
func liveTokens(state *core.StateState) (map[string]int64, error) {
	activity, err := store.LoadTranscribedSessionActivity()
	if err != nil {
		return nil, err
	}
	tokens := map[string]int64{}
	for sessionID := range state.Sessions.Keys() {
		watermark, ok := activity[sessionID]
		if !ok {
			continue
		}
		var value int64
		if watermark != nil {
			value = *watermark
		}
		tokens[sessionID] = value / 1000
	}
	return tokens, nil
}

// MjolnirAdapter is Mjolnir's sessions, as SessionWiki sees them.
//
// Rust hands the indexer a SharedMjolnirAdapter wrapping an Arc so the sync
// can keep its own handle on the adapter the indexer consumes; a
// *MjolnirAdapter is shared as it is, so Go has no wrapper.
type MjolnirAdapter struct {
	// AdapterDefaults supplies NativeID, ModifiedAt and PathKeyDepth.
	brokksessionwiki.AdapterDefaults
	sessionsDir string
	// mu guards sessions (Rust's Mutex<Sessions>).
	mu       sync.Mutex
	sessions indexedSessions
	// reload re-reads controller state when the indexer reaches this
	// adapter.
	reload bool
	// databasePath is Rust's `#[cfg(test)] database_path`: when set, the
	// stored transcripts are read from this database instead of the
	// instance's own. Only tests set it.
	databasePath *string
}

var (
	_ brokksessionwiki.Adapter = (*MjolnirAdapter)(nil)
	_ brokksessionwiki.Adapter = (*capturedAdapter)(nil)
	_ brokksessionwiki.Adapter = (*preparedFiles)(nil)
)

// MjolnirAdapterFromState is a fixed view of the given state, which is what
// a caller with a state in hand wants.
func MjolnirAdapterFromState(state *core.StateState) *MjolnirAdapter {
	return &MjolnirAdapter{sessionsDir: core.CurrentDataLayout().SessionsDir(), sessions: indexedSessionsOf(state, nil)}
}

// MjolnirAdapterFromStateWithConfig is a fixed view that can resolve
// bundle-backed session directories from the configuration snapshot paired
// with the state.
func MjolnirAdapterFromStateWithConfig(state *core.StateState, config *core.Config) *MjolnirAdapter {
	return &MjolnirAdapter{sessionsDir: core.CurrentDataLayout().SessionsDir(), sessions: indexedSessionsOf(state, config)}
}

// MjolnirAdapterReloading is the same, but re-reading controller state when
// the indexer reaches this adapter.
//
// One sync pass walks every other tool's store first, which can take minutes
// on a large corpus. Without the reload, sessions that closed during that
// walk would be indexed with no record: no project, no start time, and the
// title guessed from the first prompt. Their checkpoints do not change
// afterwards, so nothing would ever correct them.
func MjolnirAdapterReloading(state *core.StateState) *MjolnirAdapter {
	adapter := MjolnirAdapterFromState(state)
	adapter.reload = true
	return adapter
}

// IndexedTags is Mjolnir's own metadata for every session this adapter knows
// about, to be stored in the index beside the transcripts.
//
// Read from the adapter's own snapshot rather than from the controller state
// the sync loaded, because MjolnirAdapterReloading replaces that snapshot
// when the indexer reaches this adapter. A session that closed during a long
// first pass is indexed from the reloaded state, so its metadata has to come
// from the same state that produced its row.
func (a *MjolnirAdapter) IndexedTags() map[string]MjTags {
	a.mu.Lock()
	defer a.mu.Unlock()
	tags := map[string]MjTags{}
	for sessionID, record := range a.sessions.records.All() {
		if a.sessions.ownership.ownsSession(sessionID) {
			continue
		}
		var tag MjTags
		if record.TargetTemplateID != "" {
			target := record.TargetTemplateID
			tag.Target = &target
		}
		if record.LastProfile != "" {
			profile := record.LastProfile
			tag.Profile = &profile
		}
		harness := record.HarnessKind.ID()
		tag.Harness = &harness
		tags[sessionID] = tag
	}
	return tags
}

// reloadSessions is Rust's MjolnirAdapter::reload (renamed because the
// struct has a reload field).
func (a *MjolnirAdapter) reloadSessions() {
	if !a.reload {
		return
	}
	config, state, err := store.LoadConfigAndState()
	if err != nil {
		slog.Warn("could not refresh session records for SessionWiki", "error", err)
		return
	}
	reloaded := indexedSessionsOf(&state, &config)
	a.mu.Lock()
	a.sessions = reloaded
	a.mu.Unlock()
}

// checkpointedTranscript is the conversation of a stopped session, read from
// its newest checkpoint, with the title the checkpoint recorded.
func (a *MjolnirAdapter) checkpointedTranscript(sessionID string) (indexedTranscript, error) {
	newest, _ := a.newestArchives()
	archive, ok := newest[sessionID]
	if !ok {
		return indexedTranscript{}, fmt.Errorf("no checkpoint archive for session %s", sessionID)
	}
	verified, err := checkpoint.VerifyArchiveStreaming(archive.path)
	if err != nil {
		return indexedTranscript{}, fmt.Errorf("read checkpoint %s: %w", archive.path, err)
	}
	snapshot := verified.CanonicalSession
	index := newTranscriptIndex[core.CanonicalTerminalOutput]()
	for i := range snapshot.Transcript {
		item := &snapshot.Transcript[i]
		index.observeBoundary(item.StableID, item.Position)
		var role brokksessionwiki.Role
		var text string
		switch body := item.Body.(type) {
		case core.CanonicalTranscriptBodyUser:
			role, text = userMessage(body.Content)
		case core.CanonicalTranscriptBodyAgent:
			role, text = agentMessage(body.Chunks)
		case core.CanonicalTranscriptBodyMessage:
			role, text = brokksessionwiki.RoleTool, core.RenderMailboxEvent(body.Event)
		case core.CanonicalTranscriptBodyTool:
			index.tool(item.StableID, item.Position, item.CreatedAtMs, body.Call, body.Presentation, body.TerminalOutputs, body.TerminalRefs)
			continue
		case core.CanonicalTranscriptBodyTerminalOutput:
			index.terminals.Standalone(body.Record)
			continue
		case core.CanonicalTranscriptBodyPlan, core.CanonicalTranscriptBodyPlanProposal,
			core.CanonicalTranscriptBodyThought, core.CanonicalTranscriptBodySystem:
			// The transcript body is the reader's own text for these
			// events; reuse the flatteners every other surface uses.
			materialized := transcript.MaterializedTranscriptItemFromCanonical(item)
			role = brokksessionwiki.RoleAssistant
			if _, system := item.Body.(core.CanonicalTranscriptBodySystem); system {
				// Failure and recovery notices are not dialogue.
				role = brokksessionwiki.RoleTool
			}
			text = transcript.TranscriptItemText(&materialized)
		default:
			panic(fmt.Sprintf("unknown canonical transcript body %T", item.Body))
		}
		index.plain(item.Position, item.CreatedAtMs, role, text)
	}
	return index.finish(snapshot.Session.SessionTitle, func(records []core.CanonicalTerminalOutput, call *acp.ToolCall) (string, bool) {
		terminals := make([]core.TerminalOutputRecord, len(records))
		for i := range records {
			terminals[i] = core.TerminalOutputRecordFromCanonical(&records[i])
		}
		return fillToolOutput(call, terminals)
	}), nil
}

// projectedTranscript is the conversation of a session, read from the
// daemon's own projection. It is the same conversation the checkpoint would
// hold, minus whatever has not happened yet.
func (a *MjolnirAdapter) projectedTranscript(sessionID string) (indexedTranscript, error) {
	var projection *core.MaterializedSession
	var err error
	if a.databasePath != nil {
		projection, err = store.LoadMaterializedSessionFrom(*a.databasePath, sessionID)
	} else {
		projection, err = store.LoadMaterializedSession(sessionID)
	}
	if err != nil {
		return indexedTranscript{}, fmt.Errorf("read the stored transcript of session %s: %w", sessionID, err)
	}
	if projection == nil {
		return indexedTranscript{}, fmt.Errorf("no stored transcript for session %s", sessionID)
	}
	return projectedTranscriptOf(projection), nil
}

// keyFor is the stable key for one session: its checkpoint directory and
// id. The directory is per instance, which is what scopes reconciliation.
func (a *MjolnirAdapter) keyFor(sessionID string) string {
	return a.sessionsDir + "/" + sessionID
}

// newestArchives is the newest checkpoint of every session in the
// directory, by session id.
//
// The second result is true when the directory exists but could not be read
// in full; the indexer then skips deletion reconciliation rather than
// archiving every Mjolnir session off a partial listing.
func (a *MjolnirAdapter) newestArchives() (map[string]archiveFile, bool) {
	newest := map[string]archiveFile{}
	hadError := false
	directory, err := os.Open(a.sessionsDir)
	if err != nil {
		if _, statErr := os.Stat(a.sessionsDir); statErr == nil {
			slog.Debug("could not list the checkpoint directory for SessionWiki", "directory", a.sessionsDir, "error", err)
			hadError = true
		}
		return newest, hadError
	}
	defer directory.Close()
	// A listing that fails part way still yields the entries read before the
	// failure, as Rust's iterator does; the failure is the had-error flag.
	entries, err := directory.ReadDir(-1)
	if err != nil {
		hadError = true
	}
	for _, entry := range entries {
		sessionID, frontier, ok := checkpointArchiveSession(entry.Name())
		if !ok {
			continue
		}
		var token int64
		if info, err := entry.Info(); err == nil {
			if modified := info.ModTime(); !modified.Before(time.Unix(0, 0)) {
				token = modified.Unix()
			}
		}
		candidate := archiveFile{path: filepath.Join(a.sessionsDir, entry.Name()), frontier: frontier, token: token}
		if existing, held := newest[sessionID]; held && existing.frontier >= candidate.frontier {
			continue
		}
		newest[sessionID] = candidate
	}
	return newest, hadError
}

type indexedTranscript struct {
	messages []brokksessionwiki.Message
	title    *string
}

// checkpointArchiveSession is the session a checkpoint file name belongs to,
// with its generation.
//
// Managed checkpoints carry a frontier and a nonce; an imported archive is
// named for its session alone and counts as generation zero.
func checkpointArchiveSession(name string) (string, uint64, bool) {
	if parsed := store.ParseManagedCheckpointArchiveName(name); parsed != nil {
		return parsed.SessionID, parsed.Frontier, true
	}
	stem, ok := strings.CutSuffix(name, ".hel.zip")
	if !ok || !utf8.ValidString(name) || core.ValidateID("session", stem) != nil {
		return "", 0, false
	}
	return stem, 0, true
}

// NewestCheckpointArchive is the newest full checkpoint for one session, if
// Mjolnir still has one. Observe uses this after SessionWiki discovers a
// session whose operational record has been removed but whose canonical
// archive has not.
func NewestCheckpointArchive(sessionID string) (string, bool, error) {
	directory := core.CurrentDataLayout().SessionsDir()
	entries, err := os.ReadDir(directory)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("list checkpoint directory %s: %w", directory, err)
	}
	var newest string
	var newestFrontier uint64
	found := false
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		session, frontier, ok := checkpointArchiveSession(entry.Name())
		if !ok {
			continue
		}
		if session == sessionID && (!found || frontier > newestFrontier) {
			newest, newestFrontier, found = filepath.Join(directory, entry.Name()), frontier, true
		}
	}
	return newest, found, nil
}

// projectedTranscriptOf is Rust's free function `projected_transcript`: a
// running session's conversation and evidence, as SessionWiki stores them.
func projectedTranscriptOf(projection *core.MaterializedSession) indexedTranscript {
	index := newTranscriptIndex[core.TerminalOutputRecord]()
	for _, item := range projection.Transcript {
		index.observeBoundary(item.StableID, item.Position)
		var role brokksessionwiki.Role
		var text string
		switch body := item.Body.(type) {
		case core.TranscriptBodyUser:
			role, text = userMessage(body.Content)
		case core.TranscriptBodyAgent:
			role, text = agentMessage(body.Chunks)
		case core.TranscriptBodyMessage:
			role, text = brokksessionwiki.RoleTool, core.RenderMailboxEvent(body.Event)
		case core.TranscriptBodyTool:
			index.tool(item.StableID, item.Position, item.CreatedAtMs, body.Call.Value(), body.Presentation, body.TerminalOutputs, body.TerminalRefs)
			continue
		case core.TranscriptBodyTerminalOutput:
			index.terminals.Standalone(body.Record)
			continue
		case core.TranscriptBodyPlan, core.TranscriptBodyPlanProposal, core.TranscriptBodyThought:
			role, text = brokksessionwiki.RoleAssistant, transcript.TranscriptItemText(item)
		case core.TranscriptBodySystem:
			// Failure and recovery notices are not dialogue.
			role, text = brokksessionwiki.RoleTool, transcript.TranscriptItemText(item)
		default:
			panic(fmt.Sprintf("unknown transcript body %T", item.Body))
		}
		index.plain(item.Position, item.CreatedAtMs, role, text)
	}
	return index.finish(projection.SessionTitle, func(records []core.TerminalOutputRecord, call *acp.ToolCall) (string, bool) {
		return fillToolOutput(call, records)
	})
}

func userMessage(content []json.RawMessage) (brokksessionwiki.Role, string) {
	return brokksessionwiki.RoleUser, transcript.UserText(core.MaterializedContentText(content))
}

func agentMessage(chunks []json.RawMessage) (brokksessionwiki.Role, string) {
	return brokksessionwiki.RoleAssistant, core.MaterializedChunksText(chunks)
}

// positionedMessage is one indexed message with its transcript position.
type positionedMessage struct {
	position uint64
	message  brokksessionwiki.Message
}

// legacyTool is a settled tool whose output is resolved after the last item:
// its index in transcriptIndex.messages, its stable id and its call.
type legacyTool struct {
	index    int
	stableID string
	call     acp.ToolCall
}

// transcriptIndex visits each item once. Legacy tools with terminal links
// are resolved after visiting the last item because standalone close-time
// output can follow the call it belongs to. Modern summaries are complete at
// the tool row.
type transcriptIndex[R core.TerminalRecord] struct {
	messages     []positionedMessage
	contextStart uint64
	terminals    *core.TerminalOutputs[R]
	legacyTools  []legacyTool
}

// newTranscriptIndex is Rust's TranscriptIndex::default.
func newTranscriptIndex[R core.TerminalRecord]() *transcriptIndex[R] {
	return &transcriptIndex[R]{terminals: core.NewTerminalOutputs[R]()}
}

func (x *transcriptIndex[R]) observeBoundary(stableID string, position uint64) {
	if core.IsContextBoundary(stableID) {
		x.contextStart = max(x.contextStart, position)
	}
}

func (x *transcriptIndex[R]) plain(position uint64, createdAtMs int64, role brokksessionwiki.Role, text string) {
	if indexed, ok := message(role, text, createdAtMs); ok {
		x.messages = append(x.messages, positionedMessage{position: position, message: indexed})
	}
}

// tool indexes one tool item. value is the stored ACP tool call.
func (x *transcriptIndex[R]) tool(stableID string, position uint64, createdAtMs int64, value json.RawMessage, presentation *core.ToolCallPresentation, terminalOutputs []R, terminalRefs []string) {
	// The stored call is JSON the store or an archive already validated;
	// serde_json::Value has no failing parse here.
	parsed, err := jsonvalue.Parse(value)
	if err != nil {
		panic(fmt.Sprintf("stored tool call is not JSON: %v", err))
	}
	member := func(key string) any {
		object, ok := parsed.(jsonvalue.Object)
		if !ok {
			return nil
		}
		found, _ := object.Get(key)
		return found
	}
	var title *string
	if text, ok := member("title").(string); ok && strings.TrimSpace(text) != "" {
		title = &text
	}
	status, hasStatus := member("status").(string)
	settled := hasStatus && (status == "completed" || status == "failed")
	// The line count, error flag and first error line a trimmed row keeps.
	compact := presentation != nil && presentation.OutputLineCount != nil && presentation.OutputIsError != nil
	var call *acp.ToolCall
	if title == nil || (settled && !compact) {
		var decoded acp.ToolCall
		if json.Unmarshal(value, &decoded) == nil {
			call = &decoded
		}
	}
	var description string
	if title != nil {
		description = *title
	} else {
		summary := "[invalid tool call]"
		if call != nil {
			summary = transcript.MaterializedToolCallPresentation(presentation, call).Summary
		}
		description = core.ToolTitle(summary)
	}
	name := "other"
	if kind, ok := member("kind").(string); ok {
		name = kind
	}
	summary := brokksessionwiki.ToolSummary{
		Name: name,
		Args: jsonvalue.Object{{Key: "description", Value: description}},
	}
	if settled {
		switch {
		case compact:
			if presentation.FirstErrorLine != nil {
				output := *presentation.FirstErrorLine
				summary.Output = &output
			}
			lines := int(*presentation.OutputLineCount)
			isError := *presentation.OutputIsError
			summary.Lines = &lines
			summary.IsError = &isError
		case call != nil:
			if len(terminalOutputs) == 0 && len(terminalRefs) == 0 {
				output, isError := fillToolOutput(call, nil)
				setToolOutput(&summary, output, isError)
			} else {
				x.terminals.Tool(stableID, terminalOutputs, terminalRefs)
				x.legacyTools = append(x.legacyTools, legacyTool{index: len(x.messages), stableID: stableID, call: *call})
			}
		default:
			outcome := transcript.ToolOutcomeFromRawOutput(member("rawOutput"))
			setToolOutput(&summary, "", status == "failed" || outcome.IsError())
		}
	}
	x.messages = append(x.messages, positionedMessage{
		position: position,
		message: brokksessionwiki.Message{
			Role: brokksessionwiki.RoleTool,
			Text: brokksessionwiki.RenderSummary(&summary),
			Ts:   dateTimeFromMillis(createdAtMs),
			Tool: &brokksessionwiki.ToolEventSummary{Summary: summary},
		},
	})
}

// finish resolves the legacy tools with legacyOutput and keeps the messages
// after the last context boundary.
func (x *transcriptIndex[R]) finish(title *string, legacyOutput func(records []R, call *acp.ToolCall) (string, bool)) indexedTranscript {
	inContext := func(position uint64) bool { return x.contextStart == 0 || position > x.contextStart }
	for i := range x.legacyTools {
		legacy := &x.legacyTools[i]
		entry := &x.messages[legacy.index]
		if !inContext(entry.position) {
			continue
		}
		if event, ok := entry.message.Tool.(*brokksessionwiki.ToolEventSummary); ok {
			output, isError := legacyOutput(x.terminals.ForTool(legacy.stableID), &legacy.call)
			setToolOutput(&event.Summary, output, isError)
			entry.message.Text = brokksessionwiki.RenderSummary(&event.Summary)
		}
	}
	var messages []brokksessionwiki.Message
	for _, entry := range x.messages {
		if inContext(entry.position) {
			messages = append(messages, entry.message)
		}
	}
	return indexedTranscript{messages: messages, title: title}
}

func fillToolOutput(call *acp.ToolCall, terminals []core.TerminalOutputRecord) (string, bool) {
	return transcript.ToolOutput(call, terminals), transcript.ToolOutputIsError(call, terminals)
}

func setToolOutput(summary *brokksessionwiki.ToolSummary, output string, isError bool) {
	// Rust's str::lines: a final line ending does not start another line.
	lines := strings.Count(output, "\n")
	if output != "" && !strings.HasSuffix(output, "\n") {
		lines++
	}
	summary.Lines = &lines
	summary.IsError = &isError
	summary.Output = &output
}

// message is one indexed message, or false when the item carried no text.
func message(role brokksessionwiki.Role, text string, createdAtMs int64) (brokksessionwiki.Message, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return brokksessionwiki.Message{}, false
	}
	return brokksessionwiki.Message{Role: role, Text: text, Ts: dateTimeFromMillis(createdAtMs)}, true
}

// dateTimeFromMillis is chrono's DateTime::from_timestamp_millis: nil
// outside the range chrono represents.
func dateTimeFromMillis(millis int64) *time.Time {
	// chrono's DateTime<Utc> spans the years -262143 to 262142.
	const minMillis, maxMillis = -8_334_601_228_800_000, 8_210_266_876_799_999
	if millis < minMillis || millis > maxMillis {
		return nil
	}
	at := time.UnixMilli(millis).UTC()
	return &at
}

func parseTime(value string) (time.Time, bool) {
	parsed, ok := core.ParseChronoRFC3339(value)
	return parsed.UTC(), ok
}

func (a *MjolnirAdapter) Name() string { return mjolnirTool }

func (a *MjolnirAdapter) Root() (string, bool) { return a.sessionsDir, true }

// Discover is unused: this is a shared-store adapter, so the indexer
// enumerates sessions through Store instead of walking files.
func (a *MjolnirAdapter) Discover() brokksessionwiki.Discovered {
	return brokksessionwiki.Discovered{}
}

func (a *MjolnirAdapter) Parse(string) (*brokksessionwiki.Session, error) {
	return nil, errors.New("Mjolnir sessions are parsed by key, not by file")
}

func (a *MjolnirAdapter) Store() *brokksessionwiki.Store {
	a.reloadSessions()
	newest, hadError := a.newestArchives()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sessions.activityError {
		return &brokksessionwiki.Store{HadError: true}
	}
	var files []string
	tokens := map[string]int64{}
	for _, sessionID := range slices.Sorted(maps.Keys(newest)) {
		if !a.sessions.records.ContainsKey(sessionID) || a.sessions.ownership.ownsSession(sessionID) {
			continue
		}
		tokens[sessionID] = newest[sessionID].token
		files = append(files, newest[sessionID].path)
	}
	// A stored projection is authoritative for both running and stopped
	// sessions; archives remain a source for older records without one.
	for sessionID, token := range a.sessions.live {
		if a.sessions.records.ContainsKey(sessionID) && !a.sessions.ownership.ownsSession(sessionID) {
			tokens[sessionID] = token
		}
	}
	// A rename changes the record and not the conversation, so the
	// record's own last update is part of the change token. Without it a
	// renamed session would keep its old title in the index for as long as
	// its transcript stood still.
	for sessionID, token := range tokens {
		record := a.sessions.records.GetShared(sessionID)
		if record == nil {
			continue
		}
		if updated, ok := parseTime(record.UpdatedAt); ok {
			tokens[sessionID] = max(token, updated.Unix())
		}
	}
	keys := make([]brokksessionwiki.StoreKey, 0, len(tokens))
	for _, sessionID := range slices.Sorted(maps.Keys(tokens)) {
		keys = append(keys, brokksessionwiki.StoreKey{Key: a.keyFor(sessionID), Token: sessionChangeToken(tokens[sessionID])})
	}
	return &brokksessionwiki.Store{Keys: keys, Files: files, HadError: hadError || a.sessions.activityError}
}

// ReconcileScope: every Mjolnir instance publishes under one tool name, so
// this instance speaks only for keys under its own checkpoint directory.
// Without the scope, two instances would archive each other's rows on every
// sync.
func (a *MjolnirAdapter) ReconcileScope() (string, bool) {
	return a.sessionsDir + "/", true
}

func (a *MjolnirAdapter) ParseKey(key string) (*brokksessionwiki.Session, error) {
	sessionID := key[strings.LastIndexByte(key, '/')+1:]
	if sessionID == "" {
		return nil, fmt.Errorf("no session id in key %s", core.RustDebugString(key))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.sessions.records.ContainsKey(sessionID) {
		return nil, errors.New("session record is missing")
	}
	if a.sessions.ownership.ownsSession(sessionID) {
		return nil, errors.New("sub-agent sessions are not indexed")
	}
	var transcribed indexedTranscript
	var err error
	if _, live := a.sessions.live[sessionID]; live {
		transcribed, err = a.projectedTranscript(sessionID)
	} else {
		transcribed, err = a.checkpointedTranscript(sessionID)
	}
	if err != nil {
		return nil, err
	}
	record := a.sessions.records.GetShared(sessionID)
	var project string
	if resolved, known := a.sessions.projectDirectories[sessionID]; known {
		switch {
		case resolved.err != nil:
			return nil, fmt.Errorf("resolve the session project directory: %s", *resolved.err)
		case resolved.path != nil:
			project = *resolved.path
		}
	} else if record != nil {
		if directory, ok := record.RecordCheckout().ProjectDirectory(); ok {
			project = directory
		}
	}

	// A manual name, harness title, or first-prompt provisional title, as
	// the session list shows it. Without one the index prefers the
	// transcript's title over the creation title.
	var title string
	switch {
	case record != nil && record.HasGivenName():
		title = record.ListedTitle()
	case transcribed.title != nil:
		title = *transcribed.title
	default:
		for _, message := range transcribed.messages {
			if message.Role == brokksessionwiki.RoleUser {
				title = truncateChars(message.Text, 80)
				break
			}
		}
	}

	session := &brokksessionwiki.Session{
		ID:       sessionID,
		Tool:     mjolnirTool,
		Path:     key,
		Project:  project,
		Title:    title,
		Subagent: a.sessions.ownership.ownsSession(sessionID),
		Messages: transcribed.messages,
	}
	if record != nil {
		if started, ok := parseTime(record.CreatedAt); ok {
			session.Started = &started
		}
		if ended, ok := parseTime(record.UpdatedAt); ok {
			session.Ended = &ended
		}
	}
	return session, nil
}

// truncateChars is the first count characters of text (Rust's
// `text.chars().take(count).collect()`).
func truncateChars(text string, count int) string {
	for index := range text {
		if count == 0 {
			return text[:index]
		}
		count--
	}
	return text
}

// WikiIndexer is the daemon's SessionWiki sync job.
//
// Triggers coalesce: a request while a sync is running marks a rerun instead
// of queueing a second one, so a burst of closing sessions costs one extra
// pass. Syncs are single-flight because SessionWiki holds a write transaction
// per adapter batch, and two writers only produce a busy error.
type WikiIndexer struct {
	inner *indexer
}

// WikiSyncState is the complete externally observable generation state.
type WikiSyncState = client.WikiSyncStatus

type indexer struct {
	// mu guards state (Rust's Mutex<SyncState>).
	mu      sync.Mutex
	state   syncState
	updates *core.Watch[WikiSyncState]
	// notify is tokio's Notify: one stored permit wakes run.
	notify          chan struct{}
	nativeScanCache *mjimport.NativeScanCache
	completed       *core.Watch[uint64]
}

// syncCountKey is a phase and adapter index, the key of syncState.counts.
type syncCountKey struct {
	phase   string
	adapter int
}

type syncState struct {
	// view is the published state. Copies handed out by State and the watch
	// share its Running pointer and Outcome, so a transition replaces them
	// and never changes them in place.
	view          WikiSyncState
	fullRequested bool
	// lastSuccess is the epoch second the last successful pass started; nil
	// before one.
	lastSuccess *int64
	counts      map[syncCountKey]int
}

// finishPass records how pass generation ended and returns its outcome.
func (s *syncState) finishPass(generation uint64, full bool, startedEpoch int64, result error) client.WikiSyncOutcome {
	var outcome client.WikiSyncOutcome
	if result == nil {
		s.lastSuccess = &startedEpoch
		s.view.Successful = generation
		outcome = client.WikiSyncOutcomeSucceeded{}
	} else {
		// Preserve the demand, without requesting any retry. A queued
		// or later explicit request must cover the failed full pass.
		s.fullRequested = s.fullRequested || full
		outcome = client.WikiSyncOutcomeFailed{Reason: result.Error()}
	}
	s.view.Finished = generation
	s.view.Outcome = outcome
	s.view.Running = nil
	return outcome
}

// newIndexer is Rust's Indexer::default.
func newIndexer() *indexer {
	epoch, err := core.NewSessionID()
	if err != nil {
		panic(fmt.Sprintf("generate SessionWiki indexer epoch: %v", err))
	}
	view := WikiSyncState{Epoch: epoch}
	return &indexer{
		state:           syncState{view: view, counts: map[syncCountKey]int{}},
		updates:         core.NewWatch(view),
		notify:          make(chan struct{}, 1),
		nativeScanCache: mjimport.NewNativeScanCache(),
		completed:       core.NewWatch[uint64](0),
	}
}

// SpawnWikiIndexer is Rust's WikiIndexer::spawn: the indexer with its sync
// loop running.
func SpawnWikiIndexer() WikiIndexer {
	inner := newIndexer()
	inner.nativeScanCache = mjimport.NativeScanCacheShared()
	go inner.run()
	return WikiIndexer{inner: inner}
}

// RequestSync requests the next pass. Requests during a pass coalesce into
// its successor. It returns the generation that will cover the request.
func (w WikiIndexer) RequestSync(full bool) uint64 {
	state := w.inner.lock()
	target := w.inner.request(state, full)
	w.inner.mu.Unlock()
	select {
	case w.inner.notify <- struct{}{}:
	default:
	}
	return target
}

// InertWikiIndexer is Rust's WikiIndexer::inert: an indexer whose sync loop
// never runs.
func InertWikiIndexer() WikiIndexer {
	return WikiIndexer{inner: newIndexer()}
}

func (w WikiIndexer) State() WikiSyncState {
	state := w.inner.lock()
	defer w.inner.mu.Unlock()
	return state.view
}

func (w WikiIndexer) Watch() *core.Watch[WikiSyncState] { return w.inner.updates }

// WatchAfter waits for the next publication, or answers immediately for
// another epoch.
func (w WikiIndexer) WatchAfter(ctx context.Context, epoch string, after uint64) (WikiSyncState, error) {
	for {
		changed, stop := w.inner.updates.Subscribe()
		state := w.inner.updates.Borrow()
		if state.Epoch != epoch || state.Version > after {
			stop()
			return state, nil
		}
		select {
		case <-changed:
			stop()
		case <-ctx.Done():
			stop()
			return WikiSyncState{}, ctx.Err()
		}
	}
}

// SyncNow requests a pass and waits for one that covers it. A later
// successful pass also covers everything this request needed.
func (w WikiIndexer) SyncNow(ctx context.Context, full bool) error {
	target := w.RequestSync(full)
	for {
		changed, stop := w.inner.updates.Subscribe()
		state := w.inner.updates.Borrow()
		if state.Finished >= target {
			stop()
			if state.Successful >= target {
				return nil
			}
			if failed, ok := state.Outcome.(client.WikiSyncOutcomeFailed); ok {
				return errors.New(failed.Reason)
			}
			return fmt.Errorf("SessionWiki generation %d finished without covering target %d", state.Finished, target)
		}
		select {
		case <-changed:
			stop()
		case <-ctx.Done():
			stop()
			return ctx.Err()
		}
	}
}

func (w WikiIndexer) Status() client.WikiStatus {
	return client.WikiStatus{State: IndexState()}
}

func (w WikiIndexer) Changes() *core.Watch[uint64] { return w.inner.completed }

// lock takes i.mu and returns the state it guards; release it with
// i.mu.Unlock().
func (i *indexer) lock() *syncState {
	i.mu.Lock()
	return &i.state
}

// publish publishes the view. All publications happen under the owner's
// lock, preserving transition order.
func (i *indexer) publish(state *syncState) {
	state.view.Version++
	i.updates.SendReplace(state.view)
}

// request asks for the pass after the one started last. The caller holds
// i.mu.
func (i *indexer) request(state *syncState, full bool) uint64 {
	target := state.view.Started + 1
	if state.view.Requested < target || (full && !state.fullRequested) {
		state.view.Requested = target
		state.fullRequested = state.fullRequested || full
		i.publish(state)
	}
	return target
}

// startNextPass starts the requested pass, if any: its generation, whether
// it is full, and the epoch second an incremental pass starts from (nil for
// all).
func (i *indexer) startNextPass() (generation uint64, full bool, since *int64, ok bool) {
	state := i.lock()
	defer i.mu.Unlock()
	if state.view.Requested <= state.view.Started {
		return 0, false, nil, false
	}
	state.view.Started++
	clear(state.counts)
	state.view.Running = &client.WikiSyncProgress{}
	full = state.fullRequested
	state.fullRequested = false
	if !full && state.lastSuccess != nil {
		from := *state.lastSuccess - 60
		since = &from
	}
	i.publish(state)
	return state.view.Started, full, since, true
}

// run is the sync loop. Like Rust's task it runs until the process exits.
func (i *indexer) run() {
	for range i.notify {
		for {
			generation, full, since, ok := i.startNextPass()
			if !ok {
				break
			}
			i.runPass(generation, full, since)
		}
	}
}

// runPass runs the pass of one generation and publishes how it ended.
func (i *indexer) runPass(generation uint64, full bool, since *int64) {
	started := time.Now()
	startedEpoch := time.Now().Unix()
	sinceText := "None"
	if since != nil {
		sinceText = fmt.Sprintf("Some(%d)", *since)
	}
	slog.Info("SessionWiki sync started", "generation", generation, "full", full, "since", sinceText)
	cache := i.nativeScanCache
	_, err := runAbandonable(func() (struct{}, error) {
		return struct{}{}, syncBlocking(since, cache, i)
	})
	state := i.lock()
	defer i.mu.Unlock()
	outcome := state.finishPass(generation, full, startedEpoch, err)
	if failed, ok := outcome.(client.WikiSyncOutcomeFailed); ok {
		slog.Warn("SessionWiki sync failed", "generation", generation, "error", failed.Reason)
	}
	mjolnirSessions, nativeSessions := 0, 0
	for key, done := range state.counts {
		switch key.phase {
		case "Mjolnir":
			mjolnirSessions += done
		case "Native":
			nativeSessions += done
		}
	}
	outcomeText := "Succeeded"
	if failed, ok := outcome.(client.WikiSyncOutcomeFailed); ok {
		outcomeText = "Failed(" + core.RustDebugString(failed.Reason) + ")"
	}
	slog.Info("SessionWiki sync finished",
		"generation", generation,
		"duration_ms", time.Since(started).Milliseconds(),
		"mjolnir_sessions", mjolnirSessions,
		"native_sessions", nativeSessions,
		"outcome", outcomeText,
	)
	i.publish(state)
	i.completed.SendReplace(generation)
}

func (i *indexer) progress(phase string, progress *brokksessionwiki.SyncProgress) {
	next := client.WikiSyncProgress{
		Phase:    phase,
		Tool:     progress.Tool,
		Adapter:  progress.Adapter,
		Adapters: progress.Adapters,
		Done:     progress.Done,
		Total:    progress.Total,
	}
	// visible is what a watcher can tell apart: the phase, the tool, the
	// adapter and the whole percent done.
	type visible struct {
		phase, tool       string
		adapter, adapters int
		hasPercent        bool
		percent           int
	}
	visibleOf := func(p *client.WikiSyncProgress) visible {
		result := visible{phase: p.Phase, tool: p.Tool, adapter: p.Adapter, adapters: p.Adapters}
		if p.Total != nil {
			result.hasPercent = true
			if *p.Total == 0 {
				result.percent = 100
			} else {
				result.percent = int(core.SaturatingMulUint64(uint64(p.Done), 100) / uint64(*p.Total))
			}
		}
		return result
	}
	state := i.lock()
	defer i.mu.Unlock()
	state.counts[syncCountKey{phase: phase, adapter: progress.Adapter}] = progress.Done
	if state.view.Running == nil || visibleOf(state.view.Running) != visibleOf(&next) {
		state.view.Running = &next
		i.publish(state)
	}
}

// runAbandonable runs one sync pass on a goroutine of its own, outside
// daemon upgrade admission and outside the runtime's blocking work.
//
// A pass walks every native session store and can take minutes. It is safe
// to stop at any point: SessionWiki writes its index in SQLite transactions,
// which roll back when the process exits, and every daemon syncs again when
// it starts. So a daemon handoff must not wait for it. Holding admission made
// the handoff wait for the whole pass, and the daemon process waits for its
// blocking work when it exits, so a pass there would hold up the exit
// instead. On its own goroutine the exiting process abandons the pass.
func runAbandonable[T any](pass func() (T, error)) (T, error) {
	type answer struct {
		value T
		err   error
	}
	// Buffered: the pass has nobody left to report to once the caller is
	// gone, and must still be able to finish.
	answers := make(chan answer, 1)
	go func() {
		// A panicking pass is reported, with its stack, as the failure of the
		// pass: Rust's thread drops its sender and the caller sees "stopped
		// without an answer".
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("the SessionWiki sync thread panicked", "panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
				close(answers)
			}
		}()
		value, err := pass()
		answers <- answer{value, err}
	}()
	result, ok := <-answers
	if !ok {
		var zero T
		return zero, errors.New("the SessionWiki sync thread stopped without an answer")
	}
	return result.value, result.err
}

// openForSync opens the index for writing, with tool output kept as
// summaries.
//
// Mjolnir keeps only SessionWiki's one-line tool summaries: full output
// would greatly enlarge an index that holds every session on the machine and
// is shared with the `sessionwiki` command. The mode is set on every open
// rather than once, so an index whose setting is absent stays on summaries if
// SessionWiki's default changes. Setting the mode starts its own transaction,
// so it must run before any sync does.
//
// Opening an index an older SessionWiki built rebuilds its cache. That is
// said out loud: it costs a full pass, and an older `sessionwiki` command
// still in use rebuilds it back the next time it runs.
func openForSync() (*store.Connection, error) {
	if version := currentIndexVersion(); version.kind == indexVersionOlder {
		slog.Warn("an older SessionWiki wrote the session index; rebuilding it at this build's schema. "+
			"If a sessionwiki command did this, install the version the Mjolnir docs name "+
			"so the two stop rebuilding each other",
			"found", version.found, "expected", brokksessionwiki.SchemaVersion)
	}
	connection, err := brokksessionwiki.Open()
	if err != nil {
		return nil, fmt.Errorf("open the SessionWiki index: %w", err)
	}
	if _, err := brokksessionwiki.SetToolOutputMode(connection, brokksessionwiki.ToolOutputModeSummary); err != nil {
		connection.Close()
		return nil, fmt.Errorf("keep tool output as summaries in the SessionWiki index: %w", err)
	}
	return connection, nil
}

// syncBlocking is one synchronous sync pass. It refuses writes when this
// process must not touch the index, so a refused run never records a
// success it did not have. since nil is a full pass.
func syncBlocking(since *int64, cache *mjimport.NativeScanCache, owner *indexer) error {
	if refusal, refused := checkIndexWrite(); refused {
		return errors.New(refusal.String())
	}
	// Isolated tests park a pass here to stand for one that takes minutes.
	if err := core.ReachTestHook("sessionwiki_sync_pass"); err != nil {
		return err
	}
	config, state, err := store.LoadConfigAndState()
	if err != nil {
		return fmt.Errorf("load controller state for the SessionWiki sync: %w", err)
	}
	// Mjolnir's own sessions go first: a cold index walks every other tool's
	// store for many minutes, and a just-closed session should not wait on it.
	// Cleanup and enumeration use one ownership snapshot. Native discovery
	// happens afterwards, so it cannot make this snapshot stale before use.
	mjolnir := MjolnirAdapterFromStateWithConfig(&state, &config)
	owned := []brokksessionwiki.Adapter{mjolnir}
	mjolnir.mu.Lock()
	ownership := mjolnir.sessions.ownership
	mjolnir.mu.Unlock()
	connection, err := openForSync()
	if err != nil {
		return err
	}
	defer connection.Close()
	if err := migrateTokenizer(connection); err != nil {
		return err
	}
	// An incremental pass skips sessions older than `since` that the cache
	// does not hold, so it is only sound on the cache the last full pass
	// filled. Opening may itself have rebuilt the cache, and so may another
	// program at any time; the stamp read here, after opening, is what
	// decides.
	marker := fullPassMarker()
	generation, err := indexStampOf(connection)
	if err != nil {
		return fmt.Errorf("read the SessionWiki index header: %w", err)
	}
	if since != nil && !fullPassHolds(marker, generation) {
		since = nil
	}
	if _, err := topLevelPrune(connection, map[string]struct{}{}, &ownership); err != nil {
		return err
	}
	if err := brokksessionwiki.SyncWithProgress(connection, owned, since, func(p *brokksessionwiki.SyncProgress) {
		owner.progress("Mjolnir", p)
	}); err != nil {
		return fmt.Errorf("sync Mjolnir sessions into SessionWiki: %w", err)
	}
	adapters := nativeAdapters(&config)
	owner.progress("Native", &brokksessionwiki.SyncProgress{
		Tool:     "native sessions",
		Adapter:  0,
		Adapters: len(adapters),
		Done:     0,
	})
	native, excluded := topLevelPrepare(adapters, cache)
	if _, err := topLevelPrune(connection, excluded, &ownership); err != nil {
		return err
	}
	if err := brokksessionwiki.SyncWithProgress(connection, native, since, func(p *brokksessionwiki.SyncProgress) {
		owner.progress("Native", p)
	}); err != nil {
		return fmt.Errorf("sync native sessions into SessionWiki: %w", err)
	}
	if _, err := topLevelPrune(connection, excluded, &ownership); err != nil {
		return err
	}
	if err := writeSessionTags(connection, mjolnir.IndexedTags()); err != nil {
		return fmt.Errorf("store Mjolnir's session metadata in the SessionWiki index: %w", err)
	}
	// A full pass has walked every store, so the index is complete enough for
	// a search to be trusted. The marker is what a later daemon reads instead
	// of walking the corpus again to find out. A cache rebuilt during the pass
	// lost what the pass wrote before the rebuild, so it is not recorded.
	if since == nil {
		after, err := indexStampOf(connection)
		if err != nil {
			return fmt.Errorf("read the SessionWiki index header: %w", err)
		}
		if after == generation {
			recordFullPass(marker, generation)
		}
	}
	return nil
}

// writeSessionTags stores each session's target, profile and harness in the
// index, in one transaction.
//
// Every session is written on every sync rather than only the changed ones:
// the write is a delete and three inserts, which is nothing beside the
// transcript indexing in the same pass, and it is what makes a Move or a
// profile switch show up without tracking which records changed. It is also
// what gives sessions indexed before this existed their metadata, with no
// migration and no re-index.
func writeSessionTags(conn *store.Connection, sessionTags map[string]MjTags) error {
	if len(sessionTags) == 0 {
		return nil
	}
	transaction, err := conn.Begin()
	if err != nil {
		return fmt.Errorf("open a transaction for the session metadata: %w", err)
	}
	// Dropping a Rust transaction rolls it back; Rollback does nothing after
	// Commit.
	defer transaction.Rollback()
	for _, sessionID := range slices.Sorted(maps.Keys(sessionTags)) {
		tags := sessionTags[sessionID]
		if tags.IsEmpty() {
			continue
		}
		if err := TagsWrite(transaction, sessionID, &tags); err != nil {
			return err
		}
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("commit the session metadata: %w", err)
	}
	return nil
}

// nativeAdapters is the non-Mjolnir adapters this install indexes.
//
// Mjolnir's configured harness profiles decide which harness homes are
// indexed, not the stock `~/.codex` and `~/.claude` locations. A user who
// runs several profile homes expects every session Mjolnir can start to be
// searchable, and a home no profile names is not Mjolnir's to walk. So the
// stock adapters are replaced with one adapter per enabled profile home,
// except OpenCode, which still uses its stock SQLite adapter. Adapters for
// unsupported harnesses (aider, gemini, cline, ...) are dropped, so they can
// neither trigger a home-directory walk nor add unrelated search results.
//
// Kimi Code, Grok Build, Muse, DSH and Antigravity CLI use SessionWiki's
// public adapters directly, one per enabled profile home.
//
// Each per-home adapter reports a reconcile scope covering only its own
// root, so a sync of one install never archives the rows of another.
func nativeAdapters(config *core.Config) []brokksessionwiki.Adapter {
	// Two profiles may share one home, and two harnesses may share one home
	// path without sharing sessions. Both Muse adapters read the same native
	// session root, so they share one identity. A home is compared by its path
	// components, as Rust's Path is.
	type identity struct {
		kind core.HarnessKind
		home string
	}
	seen := map[identity]struct{}{}
	var adapters []brokksessionwiki.Adapter
	for _, profile := range config.EnabledProfiles() {
		kind := profile.Kind
		if kind.IsMuse() {
			kind = core.HarnessKindMuse
		}
		// A second adapter for the same home would only walk it twice.
		key := identity{kind: kind, home: strings.Join(core.PathComponents(profile.Home), "\x00")}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		home := profile.Home
		switch profile.Kind {
		// Codex moves an archived thread's rollout to `archived_sessions`,
		// and may keep a thread only in its history database after the
		// rollout is gone. Each place needs its own adapter.
		case core.HarnessKindCodex:
			adapters = append(adapters,
				brokksessionwiki.CodexInHome(home),
				brokksessionwiki.CodexArchivedIn(home),
				brokksessionwiki.CodexHistoryInHome(home),
			)
		case core.HarnessKindClaude:
			adapters = append(adapters, brokksessionwiki.ClaudeCodeInHome(home))
		case core.HarnessKindKimi:
			adapters = append(adapters, brokksessionwiki.KimiCodeInHome(home))
		// Earlier mj Grok/Muse keys used the configured home spelling,
		// including symlinks. Keep those IDs and reconciliation scopes.
		case core.HarnessKindGrok:
			adapters = append(adapters, brokksessionwiki.GrokBuildInHome(home).KeepConfiguredPaths())
		case core.HarnessKindMuse, core.HarnessKindMuseNative:
			// Share the import root, including native Windows separators.
			root, err := checkpoint.MuseSessionsRoot(home)
			if err != nil {
				panic("Muse always has a nested data directory: " + err.Error())
			}
			adapters = append(adapters, brokksessionwiki.MuseInSessionsRoot(root).KeepConfiguredPaths())
		case core.HarnessKindDsh:
			adapters = append(adapters, brokksessionwiki.DshInHome(home))
		case core.HarnessKindOpenCode, core.HarnessKindMcode:
		case core.HarnessKindAntigravity:
			adapters = append(adapters, brokksessionwiki.AntigravityCLIInHome(home))
		default:
			panic(fmt.Sprintf("unknown harness kind %q", string(profile.Kind)))
		}
	}
	for _, adapter := range brokksessionwiki.All() {
		if kind, ok := harnessForTool(adapter.Name()); ok && kind == core.HarnessKindOpenCode {
			adapters = append(adapters, adapter)
		}
	}
	return adapters
}

// ---------------------------------------------------------------------------
// Which index, and whether it may be touched
// ---------------------------------------------------------------------------

// indexIsIsolatedSaid is index_is_isolated's static SAID.
var indexIsIsolatedSaid atomic.Bool

// indexIsIsolated reports whether this process may open the index at all.
//
// Indexing is always on, so a process that never resolved where its index
// belongs must not reach for one: it would walk the user's real session
// stores and write the user's real index. Only Mjolnir's own startup resolves
// it (see core's apply_instance_flag), so this refuses every unit test that
// builds a daemon runtime directly and every other embedder, unless it names
// an index of its own with `SESSIONWIKI_DATA`.
func indexIsIsolated() bool {
	if _, named := os.LookupEnv(core.SessionIndexEnv); core.SessionIndexIsResolved() || named {
		return true
	}
	if !indexIsIsolatedSaid.Swap(true) {
		slog.Debug("this process did not resolve a session index location; SessionWiki is not used")
	}
	return false
}

// indexStamp is the two numbers in an index file's header that say what its
// cache is.
type indexStamp struct {
	// schema is the schema SessionWiki built the cache at (`user_version`).
	// Zero is an index SessionWiki has not finished creating.
	schema int64
	// cookie is SQLite's schema cookie, which moves whenever a table is
	// created or dropped. A cache rebuilt at the same schema keeps schema and
	// moves this, so together they name one generation of the cache.
	cookie int64
}

// indexStampOf is Rust's IndexStamp::of.
func indexStampOf(conn store.Queryer) (indexStamp, error) {
	var stamp indexStamp
	if err := conn.QueryRow("PRAGMA user_version").Scan(&stamp.schema); err != nil {
		return indexStamp{}, err
	}
	if err := conn.QueryRow("PRAGMA schema_version").Scan(&stamp.cookie); err != nil {
		return indexStamp{}, err
	}
	return stamp, nil
}

func (s indexStamp) version() indexVersion {
	switch {
	case s.schema == 0:
		return indexVersion{kind: indexVersionCurrent}
	case s.schema < brokksessionwiki.SchemaVersion:
		return indexVersion{kind: indexVersionOlder, found: s.schema}
	case s.schema > brokksessionwiki.SchemaVersion:
		return indexVersion{kind: indexVersionNewer, found: s.schema}
	}
	return indexVersion{kind: indexVersionCurrent}
}

// indexVersion is how the cache on disk relates to the SessionWiki this
// build links (Rust's enum IndexVersion, as a comparable kind and value).
type indexVersion struct {
	kind indexVersionKind
	// found is the schema an older or newer SessionWiki built the cache at.
	found int64
}

type indexVersionKind int

const (
	// indexVersionCurrent: this build's schema, or an index not yet stamped
	// with one.
	indexVersionCurrent indexVersionKind = iota
	// indexVersionOlder: an older SessionWiki built it. This build cannot
	// read it, and the next write rebuilds the cache at this build's schema;
	// SessionWiki keeps the durable tables (tags, notes, summaries, archive)
	// across the rebuild.
	indexVersionOlder
	// indexVersionNewer: a newer SessionWiki built it. Rebuilding it down
	// would only make the newer program rebuild it back, so Mjolnir neither
	// reads nor writes it.
	indexVersionNewer
)

// onDiskStamp is the stamp of the index file, or false when there is no file
// yet or its header cannot be read. It opens nothing through SessionWiki,
// whose Open would rebuild the cache and whose DBPath creates directories.
func onDiskStamp() (indexStamp, bool) {
	path, ok := brokksessionwiki.ExistingDBPath()
	if !ok {
		return indexStamp{}, false
	}
	stamp, err := func() (indexStamp, error) {
		connection, err := store.OpenConnectionReadOnly(path)
		if err != nil {
			return indexStamp{}, err
		}
		defer connection.Close()
		return indexStampOf(connection)
	}()
	if err != nil {
		slog.Debug("could not read the SessionWiki index header", "error", err, "path", path)
		return indexStamp{}, false
	}
	return stamp, true
}

// currentIndexVersionSaid is index_version's static SAID.
var currentIndexVersionSaid atomic.Bool

// currentIndexVersion is Rust's `index_version` (renamed because Go cannot
// give the function and the indexVersion type one name).
func currentIndexVersion() indexVersion {
	version := indexVersion{kind: indexVersionCurrent}
	if stamp, ok := onDiskStamp(); ok {
		version = stamp.version()
	}
	if version.kind == indexVersionNewer && !currentIndexVersionSaid.Swap(true) {
		slog.Warn("a newer SessionWiki wrote the session index; Mjolnir leaves it alone until Mjolnir is upgraded",
			"found", version.found, "expected", brokksessionwiki.SchemaVersion)
	}
	return version
}

// indexIsWritable reports whether this process may write the index. Only a
// newer index is refused: writing an older one is what brings it to this
// build's schema.
func indexIsWritable() bool {
	_, refused := checkIndexWrite()
	return !refused
}

// readableIndex opens the index for reading, or nil when this process has no
// index of its own or the cache is at another schema. The schema is read on
// the connection the caller then queries, not beside it; a rebuild that
// lands after that read fails the query instead of answering from it.
// unreadableReason says which case it was. The caller closes the connection.
func readableIndex() (*store.Connection, error) {
	if !indexIsIsolated() {
		return nil, nil
	}
	connection, err := openReadonly()
	if err != nil {
		return nil, err
	}
	stamp, err := indexStampOf(connection)
	if err != nil {
		connection.Close()
		return nil, fmt.Errorf("read the SessionWiki index header: %w", err)
	}
	if stamp.version().kind != indexVersionCurrent {
		connection.Close()
		return nil, nil
	}
	return connection, nil
}

// unreadableReason is why readableIndex answered nil, in words an agent can
// act on.
func unreadableReason() string {
	if !indexIsIsolated() {
		return "session index location has not been configured"
	}
	switch currentIndexVersion().kind {
	case indexVersionNewer:
		return "a newer SessionWiki wrote the session index; upgrade Mjolnir to search it"
	case indexVersionOlder:
		return "the session index is being rebuilt for this SessionWiki version; retry in a few minutes"
	}
	return "the session index changed while it was opened; retry"
}

// fullPassMarker is the file recording the cache generation the last
// complete full pass indexed into. A cache rebuilt since, by this process or
// another program, has another generation, so the marker no longer holds and
// the next pass is a full one.
func fullPassMarker() string {
	return core.CurrentDataLayout().SessionwikiBuilt()
}

func markerText(stamp indexStamp) string {
	return fmt.Sprintf("%d %d", stamp.schema, stamp.cookie)
}

func fullPassHolds(marker string, stamp indexStamp) bool {
	if stamp.schema != brokksessionwiki.SchemaVersion {
		return false
	}
	held, err := os.ReadFile(marker)
	return err == nil && utf8.Valid(held) && strings.TrimSpace(string(held)) == markerText(stamp)
}

func recordFullPass(marker string, stamp indexStamp) {
	if fullPassHolds(marker, stamp) {
		return
	}
	// std::fs::write creates the file with mode 0o666 before the umask.
	if err := os.WriteFile(marker, []byte(markerText(stamp)), 0o666); err != nil {
		slog.Warn("could not record the full SessionWiki pass", "error", err, "path", marker)
	}
}

// IndexState is what a surface should say about this index right now.
func IndexState() client.WikiIndexState {
	if !indexIsIsolated() {
		return client.WikiIndexStateIndexing
	}
	stamp, ok := onDiskStamp()
	if !ok {
		return client.WikiIndexStateIndexing
	}
	return indexStateFor(stamp)
}

func indexStateFor(stamp indexStamp) client.WikiIndexState {
	switch stamp.version().kind {
	case indexVersionNewer:
		return client.WikiIndexStateVersionMismatch
	case indexVersionOlder:
		return client.WikiIndexStateIndexing
	}
	if fullPassHolds(fullPassMarker(), stamp) {
		return client.WikiIndexStateReady
	}
	return client.WikiIndexStateIndexing
}

// ---------------------------------------------------------------------------
// Indexing a session before it is destroyed
// ---------------------------------------------------------------------------

// DestroySyncWait is how long a destroy waits for a sync pass before it
// indexes the session on its own. A first build can run for many minutes,
// and a destroy must not wait for it.
const DestroySyncWait = 20 * time.Second

// How often rows the index was too busy to take are offered again, and for
// how long. A first build holds the index while it parses one tool's
// sessions and frees it between tools.
const (
	deferredWriteRetry = 5 * time.Second
	deferredWriteLimit = 60 * 60 * time.Second
)

// IndexedBeforeDestroy is how a session about to be destroyed, with its
// sub-agents, reached the index.
type IndexedBeforeDestroy interface {
	isIndexedBeforeDestroy()
}

// IndexedBeforeDestroyCurrent: the index already held every one of them as
// they are now, or none of them had a conversation to index.
type IndexedBeforeDestroyCurrent struct{}

// IndexedBeforeDestroySynced: a sync pass that began after the request
// finished in time.
type IndexedBeforeDestroySynced struct{}

// IndexedBeforeDestroyWrittenDirectly: the sync pass did not finish in time,
// so their rows were written on their own.
type IndexedBeforeDestroyWrittenDirectly struct{}

// IndexedBeforeDestroyDeferred: the index was busy. Their rows were read
// before the destroy and are written in the background once the index is
// free.
type IndexedBeforeDestroyDeferred struct{}

// IndexedBeforeDestroyUnavailable: this process may not write the index, and
// why.
type IndexedBeforeDestroyUnavailable struct {
	Reason string
}

// IndexedBeforeDestroyFailed: indexing failed, and why. The destroy goes
// ahead.
type IndexedBeforeDestroyFailed struct {
	Reason string
}

func (IndexedBeforeDestroyCurrent) isIndexedBeforeDestroy()         {}
func (IndexedBeforeDestroySynced) isIndexedBeforeDestroy()          {}
func (IndexedBeforeDestroyWrittenDirectly) isIndexedBeforeDestroy() {}
func (IndexedBeforeDestroyDeferred) isIndexedBeforeDestroy()        {}
func (IndexedBeforeDestroyUnavailable) isIndexedBeforeDestroy()     {}
func (IndexedBeforeDestroyFailed) isIndexedBeforeDestroy()          {}

// IndexBeforeDestroy puts a top-level session into the index while its
// record and stored conversation still exist. Child cleanup never requires
// an index copy.
//
// Sessions enter the index only on a sync pass, and destroy deletes the
// record and the conversation, so a session created and destroyed between
// two passes was never findable (R2-11). This asks for an incremental pass
// and waits `wait` for it. A pass that does not finish in time, such as a
// first build, is left running, and the sessions are indexed on their own
// from the same rows the pass would write.
func (w WikiIndexer) IndexBeforeDestroy(ctx context.Context, sessionID string, wait time.Duration) IndexedBeforeDestroy {
	if reason, refused := unwritableReason(); refused {
		return IndexedBeforeDestroyUnavailable{Reason: reason}
	}
	type checked struct {
		pending []string
		err     error
	}
	root := sessionID
	result, err := core.SpawnBlocking(func() checked {
		pending, err := unindexedSession(root)
		return checked{pending: pending, err: err}
	}).Join(ctx)
	if err != nil {
		return IndexedBeforeDestroyFailed{Reason: fmt.Sprintf("checking the index for the session stopped: %v", err)}
	}
	if result.err != nil {
		return IndexedBeforeDestroyFailed{Reason: fmt.Sprintf("could not tell whether the index holds the session: %v", result.err)}
	}
	pending := result.pending
	if len(pending) == 0 {
		return IndexedBeforeDestroyCurrent{}
	}
	// The pass is left with the indexer when the wait ends first, so the
	// waiter outlives the caller.
	waiter := context.WithoutCancel(ctx)
	return indexBeforeDestroyWith(
		ctx,
		func() error { return w.SyncNow(waiter, false) },
		wait,
		func() ([]capturedSession, error) { return captureSessions(pending) },
		deferredWriteRetry,
	)
}

// indexWriteRefusal is why this process may not write the index, if it may
// not (Rust's enum IndexWriteRefusal: NotIsolated, or NewerSchema(found)).
type indexWriteRefusal struct {
	// newerSchema is false for NotIsolated.
	newerSchema bool
	found       int64
}

func (r indexWriteRefusal) summary() string {
	if r.newerSchema {
		return "a newer SessionWiki wrote the SessionWiki index"
	}
	return "this process did not resolve a SessionWiki index of its own"
}

// String is Rust's Display.
func (r indexWriteRefusal) String() string {
	if !r.newerSchema {
		return r.summary()
	}
	return fmt.Sprintf(
		"a newer SessionWiki wrote index schema %d; this build supports schema %d; upgrade Mjolnir to sync it",
		r.found, brokksessionwiki.SchemaVersion,
	)
}

// checkIndexWrite is Rust's `index_write_refusal` (renamed because Go cannot
// give the function and the indexWriteRefusal type one name): why this
// process may not write the index, and true, if it may not.
func checkIndexWrite() (indexWriteRefusal, bool) {
	if !indexIsIsolated() {
		return indexWriteRefusal{}, true
	}
	if version := currentIndexVersion(); version.kind == indexVersionNewer {
		return indexWriteRefusal{newerSchema: true, found: version.found}, true
	}
	return indexWriteRefusal{}, false
}

func unwritableReason() (string, bool) {
	refusal, refused := checkIndexWrite()
	if !refused {
		return "", false
	}
	return refusal.summary(), true
}

// indexBeforeDestroyWith is the bounded wait and its fallback, with the sync
// pass and the reading of the sessions passed in so a test can stand in for
// either. sync runs on its own task and is left running when the wait ends
// first.
func indexBeforeDestroyWith(ctx context.Context, sync func() error, wait time.Duration, capture func() ([]capturedSession, error), retry time.Duration) IndexedBeforeDestroy {
	// A timed-out caller leaves its generation with the owner; the pass
	// finishes even when destroy proceeds with its captured session copy.
	pass := core.Spawn(sync)
	timer := time.NewTimer(wait)
	select {
	case <-pass.Done():
		timer.Stop()
		synced, err := pass.Join(ctx)
		switch {
		case err != nil:
			slog.Warn("the SessionWiki sync before a destroy stopped; indexing the session on its own", "error", err)
		case synced != nil:
			slog.Warn("the SessionWiki sync before a destroy failed; indexing the session on its own", "error", synced.Error())
		default:
			return IndexedBeforeDestroySynced{}
		}
	case <-timer.C:
		slog.Info("the SessionWiki sync did not finish in time; indexing the session on its own", "wait_seconds", wait.Seconds())
	case <-ctx.Done():
		timer.Stop()
		return IndexedBeforeDestroyFailed{Reason: fmt.Sprintf("waiting for the SessionWiki sync stopped: %v", ctx.Err())}
	}
	type read struct {
		captured []capturedSession
		err      error
	}
	reading, err := core.SpawnBlocking(func() read {
		captured, err := capture()
		return read{captured: captured, err: err}
	}).Join(ctx)
	if err != nil {
		return IndexedBeforeDestroyFailed{Reason: fmt.Sprintf("reading the session to index it stopped: %v", err)}
	}
	if reading.err != nil {
		return IndexedBeforeDestroyFailed{Reason: fmt.Sprintf("could not read the session to index it: %v", reading.err)}
	}
	captured := reading.captured
	if len(captured) == 0 {
		return IndexedBeforeDestroyCurrent{}
	}
	written, err := core.SpawnBlocking(func() error { return writeCaptured(captured) }).Join(ctx)
	switch {
	case err != nil:
		return IndexedBeforeDestroyFailed{Reason: fmt.Sprintf("writing the session into the index stopped: %v", err)}
	case written == nil:
		return IndexedBeforeDestroyWrittenDirectly{}
	case store.IsBusyError(written):
		writeCapturedLater(captured, retry)
		return IndexedBeforeDestroyDeferred{}
	}
	return IndexedBeforeDestroyFailed{Reason: fmt.Sprintf("could not write the session into the index: %v", written)}
}

// unindexedSession is the top-level session root when the index does not
// hold its current conversation.
func unindexedSession(root string) ([]string, error) {
	config, state, err := store.LoadConfigAndState()
	if err != nil {
		return nil, fmt.Errorf("load controller state to index a destroyed session: %w", err)
	}
	if !state.Sessions.ContainsKey(root) {
		return nil, nil
	}
	return unindexed(MjolnirAdapterFromStateWithConfig(&state, &config), []string{root})
}

// unindexed is those of sessionIDs that have a conversation the index does
// not hold as it is now: no row, an archived row, or a row with an older
// change token than the adapter lists.
func unindexed(adapter *MjolnirAdapter, sessionIDs []string) ([]string, error) {
	tokens := map[string]int64{}
	if listed := adapter.Store(); listed != nil {
		for _, listing := range listed.Keys {
			tokens[listing.Key] = listing.Token
		}
	}
	// No index yet holds nothing, and neither does an older cache: writing
	// these rows is what rebuilds it, so a row it holds now is about to go.
	connection, err := readableIndex()
	if err != nil {
		connection = nil
	}
	if connection != nil {
		defer connection.Close()
	}
	pending := []string{}
	for _, sessionID := range sessionIDs {
		key := adapter.keyFor(sessionID)
		// Only a session with a stored or checkpointed conversation is listed.
		token, listed := tokens[key]
		if !listed {
			continue
		}
		current := false
		if connection != nil {
			held, ok, err := indexedToken(connection, key)
			if err != nil {
				return nil, err
			}
			current = ok && held == token
		}
		if !current {
			pending = append(pending, sessionID)
		}
	}
	return pending, nil
}

// indexedToken is the change token the index holds for a live row, and
// whether it holds one. SessionWiki stores a shared-store token in the
// `mtime` column.
func indexedToken(conn store.Queryer, key string) (int64, bool, error) {
	var token int64
	err := conn.QueryRow("SELECT mtime FROM files WHERE path = ?1 AND archived_at IS NULL", key).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read a session's change token from the SessionWiki index: %w", err)
	}
	return token, true, nil
}

// capturedSession is one session's index row and metadata, read while its
// record and conversation still exist, so they can be written after both are
// gone.
type capturedSession struct {
	key     string
	token   int64
	session *brokksessionwiki.Session
	tags    MjTags
}

func captureSessions(sessionIDs []string) ([]capturedSession, error) {
	config, state, err := store.LoadConfigAndState()
	if err != nil {
		return nil, fmt.Errorf("load controller state to index a destroyed session: %w", err)
	}
	return captureSessionsFrom(MjolnirAdapterFromStateWithConfig(&state, &config), sessionIDs)
}

// captureSessionsFrom is the rows a sync pass would write for these
// sessions, built by the same adapter. A session with no conversation to
// index is left out.
func captureSessionsFrom(adapter *MjolnirAdapter, sessionIDs []string) ([]capturedSession, error) {
	tokens := map[string]int64{}
	if listed := adapter.Store(); listed != nil {
		for _, listing := range listed.Keys {
			tokens[listing.Key] = listing.Token
		}
	}
	sessionTags := adapter.IndexedTags()
	var captured []capturedSession
	for _, sessionID := range sessionIDs {
		key := adapter.keyFor(sessionID)
		token, listed := tokens[key]
		if !listed {
			continue
		}
		session, err := adapter.ParseKey(key)
		if err != nil {
			return nil, err
		}
		tags := sessionTags[sessionID]
		delete(sessionTags, sessionID)
		captured = append(captured, capturedSession{key: key, token: token, session: session, tags: tags})
	}
	return captured, nil
}

// writeCaptured writes captured rows through SessionWiki's own indexing,
// one session at a time, and their metadata beside them. captured is shared
// with retries and not changed.
func writeCaptured(captured []capturedSession) error {
	if !indexIsWritable() {
		return errors.New("this process may not write the SessionWiki index")
	}
	connection, err := openForSync()
	if err != nil {
		return err
	}
	defer connection.Close()
	for index := range captured {
		adapter := &capturedAdapter{captured: captured, index: index}
		if err := brokksessionwiki.SyncWith(connection, []brokksessionwiki.Adapter{adapter}, nil); err != nil {
			return fmt.Errorf("index a session before it is destroyed: %w", err)
		}
	}
	sessionTags := map[string]MjTags{}
	for i := range captured {
		sessionTags[captured[i].session.ID] = captured[i].tags
	}
	if err := writeSessionTags(connection, sessionTags); err != nil {
		return fmt.Errorf("store Mjolnir's session metadata in the SessionWiki index: %w", err)
	}
	return nil
}

// writeCapturedLater offers rows the index was too busy to take until it
// takes them, or until deferredWriteLimit passes. The rows live only in this
// task: a daemon that stops before the index is free loses them, and the
// sessions logged here are then not found by id.
func writeCapturedLater(captured []capturedSession, retry time.Duration) {
	sessions := make([]string, len(captured))
	for i := range captured {
		sessions[i] = captured[i].session.ID
	}
	slog.Info("the SessionWiki index is busy; indexing the destroyed sessions once it is free", "sessions", sessions)
	core.Spawn(func() struct{} {
		started := time.Now()
		for {
			time.Sleep(retry)
			attempt, err := core.SpawnBlocking(func() error { return writeCaptured(captured) }).Join(context.Background())
			if err == nil {
				err = attempt
			}
			if err == nil {
				slog.Info("indexed the destroyed sessions", "sessions", sessions)
				return struct{}{}
			}
			if !store.IsBusyError(err) || time.Since(started) >= deferredWriteLimit {
				slog.Warn("gave up indexing destroyed sessions in SessionWiki", "sessions", sessions, "error", err.Error())
				return struct{}{}
			}
		}
	})
}

// capturedAdapter is one captured session, offered to SessionWiki as a
// shared store that lists only it.
type capturedAdapter struct {
	// AdapterDefaults supplies NativeID, ModifiedAt and PathKeyDepth.
	brokksessionwiki.AdapterDefaults
	captured []capturedSession
	index    int
}

// current is Rust's CapturedAdapter::captured (renamed because the struct
// has a captured field): the one session this adapter lists.
func (a *capturedAdapter) current() *capturedSession {
	return &a.captured[a.index]
}

func (a *capturedAdapter) Name() string { return mjolnirTool }

func (a *capturedAdapter) Root() (string, bool) {
	// Path::parent: none for the root or an empty path, an empty parent for a
	// single relative component.
	key := a.current().key
	if key == "" || key == "/" {
		return "", false
	}
	if !strings.Contains(strings.TrimRight(key, "/"), "/") && key[0] != '/' {
		return "", true
	}
	return filepath.Dir(key), true
}

func (a *capturedAdapter) Discover() brokksessionwiki.Discovered {
	return brokksessionwiki.Discovered{}
}

func (a *capturedAdapter) Parse(string) (*brokksessionwiki.Session, error) {
	return nil, errors.New("Mjolnir sessions are parsed by key, not by file")
}

func (a *capturedAdapter) Store() *brokksessionwiki.Store {
	captured := a.current()
	return &brokksessionwiki.Store{
		Keys: []brokksessionwiki.StoreKey{{Key: captured.key, Token: captured.token}},
	}
}

func (a *capturedAdapter) ParseKey(key string) (*brokksessionwiki.Session, error) {
	captured := a.current()
	if key != captured.key {
		return nil, fmt.Errorf("no captured session for key %s", core.RustDebugString(key))
	}
	return copySession(captured.session), nil
}

// ReconcileScope is a prefix no key starts with, since keys hold no NUL.
// This store lists one session, not every session of this instance, so
// reconciliation must not archive the rows it does not list.
func (a *capturedAdapter) ReconcileScope() (string, bool) {
	return a.current().key + "\x00", true
}

// copySession is a copy of an indexed session, for a write that may be
// retried.
func copySession(session *brokksessionwiki.Session) *brokksessionwiki.Session {
	messages := make([]brokksessionwiki.Message, len(session.Messages))
	for i := range session.Messages {
		message := &session.Messages[i]
		copied := brokksessionwiki.Message{Role: message.Role, Text: message.Text, IsThought: message.IsThought}
		if message.Ts != nil {
			ts := *message.Ts
			copied.Ts = &ts
		}
		if event, ok := message.Tool.(*brokksessionwiki.ToolEventSummary); ok {
			// The summary is changed in place by the transcript index, so a
			// retry gets a summary of its own.
			summary := event.Summary
			summary.Output = cloneOptional(summary.Output)
			summary.IsError = cloneOptional(summary.IsError)
			summary.Lines = cloneOptional(summary.Lines)
			copied.Tool = &brokksessionwiki.ToolEventSummary{Summary: summary}
		} else {
			copied.Tool = message.Tool
		}
		messages[i] = copied
	}
	copied := &brokksessionwiki.Session{
		ID:                     session.ID,
		Tool:                   session.Tool,
		Path:                   session.Path,
		Project:                session.Project,
		RawCwd:                 cloneOptional(session.RawCwd),
		OperationalEditedPaths: slices.Clone(session.OperationalEditedPaths),
		CompactedPrefix:        session.CompactedPrefix,
		Title:                  session.Title,
		Subagent:               session.Subagent,
		Messages:               messages,
	}
	if session.Started != nil {
		started := *session.Started
		copied.Started = &started
	}
	if session.Ended != nil {
		ended := *session.Ended
		copied.Ended = &ended
	}
	return copied
}

// cloneOptional is a copy of an optional value.
func cloneOptional[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// ---------------------------------------------------------------------------
// Queries and restore
// ---------------------------------------------------------------------------

// MaxWikiLimit is the largest page a caller may ask a wiki query for.
const MaxWikiLimit = 200

// DefaultWikiLimit is the page size a caller that names none gets.
const DefaultWikiLimit = 50

// targetTokenizer is the FTS5 tokenizer Mjolnir's searches are written for.
const targetTokenizer = "porter unicode61"

// isTrigramTokenizer is whether spec names SQLite's trigram tokenizer.
func isTrigramTokenizer(spec string) bool {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs is_trigram_tokenizer")
}

// ensureSearchTokenizer refuses a search while the index still uses the
// trigram tokenizer.
func ensureSearchTokenizer(conn store.Queryer) error {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs ensure_search_tokenizer")
}

// tokenizerIsMigrating is whether the readable index still uses the
// trigram tokenizer.
func tokenizerIsMigrating() (bool, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs tokenizer_is_migrating")
}

// migrateTokenizer moves a trigram index to targetTokenizer, leaving a
// custom tokenizer unchanged.
func migrateTokenizer(conn store.Queryer) error {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs migrate_tokenizer")
}

// QueryRows is one page of the index, newest first or best match first.
//
// live is the set of session ids this daemon still holds, which is what
// decides whether a Mjolnir row names a session the user can simply resume.
// Only top-level sessions are answered. includeToolMatches keeps tool-only
// hits for agent history; the resume list requires conversational matches.
// Runs SQLite work, so callers on an event loop run it as blocking work.
func QueryRows(query string, limit int, live map[string]struct{}, includeToolMatches bool) ([]client.WikiRow, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs query_rows")
}

// MjolnirSessionIDs is the session ids SessionWiki has indexed under
// Mjolnir's tool name. This is a discovery supplement: the daemon's durable
// session table remains the authority, while the index can reveal a
// checkpointed session that has not been materialized into controller state
// in this daemon run.
func MjolnirSessionIDs() (map[string]struct{}, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs mjolnir_session_ids")
}

func queryRowsFrom(conn store.Queryer, query string, limit int, live map[string]struct{}, includeToolMatches bool, visibility *queryVisibility) ([]client.WikiRow, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs query_rows_from")
}

// textSearchMessageLimit is how many message rows one text search reads
// before it stops. A term common enough to pass this can miss sessions whose
// only match ranks past it; the person narrows the query, as with the resume
// dialog's own search.
const textSearchMessageLimit int64 = 20_000

// SessionTextMatches is the live Mjolnir sessions whose user or agent
// messages contain every query term, ignoring case; quotes group phrases.
// User matches take precedence over agent matches. Tool messages never
// match. Runs SQLite work, so callers on an event loop run it as blocking
// work.
func SessionTextMatches(query string, live map[string]struct{}) ([]client.SessionTextMatch, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs session_text_matches")
}

func textMatchesIn(conn store.Queryer, query string, live map[string]struct{}, ownership *topLevelSnapshot) ([]client.SessionTextMatch, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs text_matches_in")
}

// fillSessionTags fills in the target, profile and harness of every Mjolnir
// row on this page from the index's own tags, in one query.
//
// Only Mjolnir writes those tags, so a row from another tool keeps nil and is
// not even asked about.
func fillSessionTags(conn store.Queryer, rows []client.WikiRow) error {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs fill_session_tags")
}

// nameScanLimit is how far back a title or project match looks. Those
// columns have no index of their own, so this is a scan of the most recent
// sessions rather than of the whole corpus. Fetch only metadata here: the
// regular recent-session query also loads a preview, summary and tags for
// every row, none of which title matching needs.
const nameScanLimit = 2_000

// idLike is the indexed sessions whose id starts with the query, when the
// query reads as a pasted id: hexadecimal digits and dashes only (dashes for
// a harness's own UUID), and at least as long as the id prefix Mjolnir
// shows. The length keeps short hex words such as "face" or "added" from
// reading as ids. SessionWiki's Resolve matches Mjolnir and other tools'
// short ids as well as Codex and Claude native ids.
func idLike(conn store.Queryer, query string) ([]brokksessionwiki.SessionRow, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs id_like")
}

// namedLike is the indexed sessions whose title or project contains the
// query, ignoring case.
func namedLike(conn store.Queryer, query string) ([]brokksessionwiki.SessionRow, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs named_like")
}

// ChildSessionOwningNativeConversation is the sub-agent whose ownership view
// includes nativeSessionID, read from the store: each record's native
// identity plus every identity its row has been overwritten from. False when
// a top-level session owns it or no Mjolnir session does. This is the
// classification every wiki listing applies to a standalone transcript, asked
// without an index.
func ChildSessionOwningNativeConversation(nativeSessionID string) (string, bool, error) {
	ownership, err := currentSnapshot()
	if err != nil {
		return "", false, err
	}
	pointer, ok := ownership.exactChildPointer(nativeSessionID)
	if !ok {
		return "", false, nil
	}
	return pointer.childSessionID, true, nil
}

// Brief is the briefing for one indexed session, or false when the id names
// none.
func Brief(id string, maxChars int) (string, bool, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs brief")
}

// TranscriptHits is the passages of one indexed session that match query,
// or nil when the id names no indexed session.
//
// Every matching message is returned with contextMessages neighbours on each
// side; overlapping groups are merged and each group's first block says how
// many messages were skipped before it. Each block's text is capped at
// perMessageChars characters, keeping the window around its first match.
func TranscriptHits(id string, query string, contextMessages int, perMessageChars int) (*client.WikiHitTranscript, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs transcript_hits")
}

func ftsHitTranscript(conn store.Queryer, id string, query string, contextMessages int, perMessageChars int) (client.WikiHitTranscript, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs fts_hit_transcript")
}

// ArchivedSession is what a restore needs from the index: the transcript as
// a snapshot the compaction pipeline accepts, plus the title and project of
// the session it came from.
type ArchivedSession struct {
	Title string
	// ProjectDirectory is the project directory the session ran in, when the
	// row names one that still exists.
	ProjectDirectory *string
	Snapshot         core.CanonicalSessionSnapshot
}

// LoadArchivedSession is Rust's `archived_session` (renamed because Go
// cannot give the function and the ArchivedSession type one name): one
// indexed session for restore, or nil when the id names none.
func LoadArchivedSession(id string) (*ArchivedSession, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs archived_session")
}

func archivedSessionFromRow(conn store.Queryer, row *brokksessionwiki.SessionRow) (*ArchivedSession, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs archived_session_from_row")
}

// ---------------------------------------------------------------------------
// The archive job
// ---------------------------------------------------------------------------

// SessionsReadyToArchive is the stopped sessions that `archive_after_days =
// olderThanDays` has caught, children before their parents.
//
// A session qualifies when its record is Stopped, its last update is at least
// that many days old, and every sub-agent child it still has is being
// archived in the same pass. The child rule is what keeps the pass from
// destroying a session it did not choose: archiving a parent tears its
// children down with it, so a child that is still running, or stopped but not
// yet old enough, holds its parent back until the next pass.
//
// Pure over controller state, so the rule can be tested without a daemon.
func SessionsReadyToArchive(sessions core.SnapshotMap[string, core.SessionRecord], subagents core.SnapshotMap[string, core.SubagentMetadata], now time.Time, olderThanDays uint32) []string {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs sessions_ready_to_archive")
}

func checkpointMayBeOriginDelta(checkpoint *core.CheckpointMetadata) bool {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs checkpoint_may_be_origin_delta")
}

func ArchiveProtectsOwnedSessions(state *core.StateState, sessionID string) (bool, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs archive_protects_owned_sessions")
}

// eligibleSessionsToArchiveFromState applies the archive job's ownership
// protections to the age-based candidates.
func eligibleSessionsToArchiveFromState(state *core.StateState, now time.Time, olderThanDays uint32) ([]string, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs eligible_sessions_to_archive_from_state")
}

// ArchiveSelection is what the archive job may remove: Ready are the
// sessions to archive, BorrowedChildren the candidates that borrow their
// parent's environment, and Unindexed the top-level candidates the history
// index holds no conversation for.
type ArchiveSelection struct {
	Ready            []string
	BorrowedChildren map[string]struct{}
	Unindexed        []string
}

// SelectSessionsToArchiveFromState selects the sessions the archive job may
// remove, including its history-index gate.
func SelectSessionsToArchiveFromState(state *core.StateState, now time.Time, olderThanDays uint32) (ArchiveSelection, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs select_sessions_to_archive_from_state")
}

func selectSessionsToArchiveWith(state *core.StateState, candidates []string, checkIndexed func([]string) (map[string]struct{}, error)) (ArchiveSelection, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs select_sessions_to_archive_with")
}

func SessionsReadyToArchiveFromState(state *core.StateState, now time.Time, olderThanDays uint32) []string {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs sessions_ready_to_archive_from_state")
}

// ancestorDepth is how many sub-agent parents a session has above it. Deeper
// sessions are archived first so a parent never tears down a child the pass
// still has to visit.
func ancestorDepth(sessionID string, subagents core.SnapshotMap[string, core.SubagentMetadata]) int {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs ancestor_depth")
}

// ArchiveSpacePreview is the space every session uses now and, when
// olderThanDays is set, the space archiving after that many days would
// reclaim.
//
// "Mjolnir's own copy" of a session is the checkpoint archive plus the
// session's image attachments; the conversation itself lives in the
// SessionWiki index and is not counted, because archiving keeps it.
//
// The reclaim figure uses the archive job's exact selection rule, including
// ownership protection and the history-index check for sessions that own
// their environment. Borrowed-environment children are exempt from that
// check.
//
// Walks the filesystem, so callers on an event loop run it as blocking work.
//
// eligible is the archive job's selection rule, given the configuration, the
// state, the time and the age in days.
func ArchiveSpacePreview(olderThanDays *uint32, eligible func(*core.Config, *core.StateState, time.Time, uint32) ([]string, error)) (core.ArchiveSpacePreview, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs archive_space_preview")
}

// archiveSpaceOverStateWith is archiveSpaceOverState with the archive job's
// selection rule passed in, so a test can size archives over a fixed set.
func archiveSpaceOverStateWith(sessionsRoot string, state *core.StateState, now time.Time, olderThanDays *uint32, eligible func(*core.StateState, time.Time, uint32) ([]string, error)) (core.ArchiveSpacePreview, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs archive_space_over_state_with")
}

// sessionBytes is what archiving one session would free: its checkpoint
// archive and its attachments. Anything already missing counts as zero.
func sessionBytes(sessionsRoot string, sessionID string, record *core.SessionRecord) uint64 {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs session_bytes")
}

// IndexedWithMessages is which of sessionIDs the index holds under this
// instance's own key, with at least one message and not already archived.
//
// This is the gate the archive job will not cross: Mjolnir only deletes its
// own copy of a conversation SessionWiki has actually stored. Runs SQLite
// work, so callers on an event loop run it as blocking work.
func IndexedWithMessages(sessionIDs []string) (map[string]struct{}, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs indexed_with_messages")
}

func openReadonly() (*store.Connection, error) {
	connection, err := brokksessionwiki.OpenReadonly()
	if err != nil {
		return nil, fmt.Errorf("open the SessionWiki index: %w", err)
	}
	return connection, nil
}

// rowByID is the one row an id names exactly, or nil. Resolve matches
// prefixes, which is right for a person typing and wrong for a client
// passing an id back.
func rowByID(conn store.Queryer, id string) (*brokksessionwiki.SessionRow, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs row_by_id")
}

// visibleRowByID: explicit IDs obey the same visibility rule as search
// results; a child found by standalone SessionWiki sync is hidden as though
// it were absent.
func visibleRowByID(conn store.Queryer, id string, ownership *topLevelSnapshot, cache *mjimport.NativeScanCache) (*brokksessionwiki.SessionRow, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs visible_row_by_id")
}

func wikiRow(row brokksessionwiki.SessionRow, snippet *string, live map[string]struct{}) client.WikiRow {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs wiki_row")
}

// projectDirectoryOf is the project a restored session should open.
//
// A Mjolnir session runs in a managed worktree under the repository it was
// started from, and that worktree is gone once the session is archived. The
// repository above it is what the user still has, so a worktree path is
// reduced to it. Any other path is used as it stands, and a path that no
// longer exists is left for the caller to replace.
func projectDirectoryOf(project string) (string, bool) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs project_directory_of")
}

// snapshotOf rebuilds an indexed transcript as a canonical snapshot.
//
// The snapshot is only ever read by the compaction pipeline, which wants
// turns: a user message opens a turn and assistant and tool items attach to
// it. Messages before the first user message therefore have nowhere to go
// and are dropped, and a session with no user message at all cannot be
// restored.
func snapshotOf(session *brokksessionwiki.Session) (core.CanonicalSessionSnapshot, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs snapshot_of")
}

// ---------------------------------------------------------------------------
// Continuing an indexed session
// ---------------------------------------------------------------------------

// WikiContinuation is what continuing one indexed session means.
//
// An agent that found a session with SessionWiki should not have to know
// whose session it was, so the branch lives here and `mj resume --wiki` takes
// it on the agent's behalf.
type WikiContinuation interface {
	isWikiContinuation()
}

// WikiContinuationResume: a Mjolnir session this daemon still has a record
// of; resume it.
type WikiContinuationResume struct {
	SessionID string
}

// WikiContinuationRestore: a Mjolnir session whose record the archive job
// destroyed; start a new session seeded with a compacted hand-off.
type WikiContinuationRestore struct {
	WikiID string
}

// WikiContinuationImport: another tool's session; import it, then resume
// what the import made.
type WikiContinuationImport struct {
	Harness         core.HarnessKind
	NativeSessionID string
}

func (WikiContinuationResume) isWikiContinuation()  {}
func (WikiContinuationRestore) isWikiContinuation() {}
func (WikiContinuationImport) isWikiContinuation()  {}

// WikiContinuationOf is Rust's `wiki_continuation` (renamed because Go
// cannot give the function and the WikiContinuation type one name): how to
// continue the indexed session a row describes.
//
// Pure over the row so the branch can be tested without an index: path is
// the row's stored path and hasRecord says whether controller state still
// holds a session with this id.
func WikiContinuationOf(wikiID string, tool string, path string, hasRecord bool) (WikiContinuation, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs wiki_continuation")
}

// WikiSession is what one indexed session is, as far as continuing it is
// concerned, or nil when the id names none. The daemon serves it for `mj
// resume --wiki` and for `mj sessions --session` when the id names no
// Mjolnir session.
func WikiSession(wikiID string, knownSessions map[string]struct{}) (*client.WikiSessionInfo, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs wiki_session")
}

func wikiSessionFrom(conn store.Queryer, wikiID string, knownSessions map[string]struct{}, ownership *topLevelSnapshot, cache *mjimport.NativeScanCache) (*client.WikiSessionInfo, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki.rs wiki_session_from")
}

// hasPrompt reports whether an indexed transcript holds a prompt, which is
// what snapshotOf needs to open a turn.
func hasPrompt(session *brokksessionwiki.Session) bool {
	for _, message := range session.Messages {
		if message.Role == brokksessionwiki.RoleUser && strings.TrimSpace(message.Text) != "" {
			return true
		}
	}
	return false
}
