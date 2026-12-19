package history

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

const mjolnirTool = "mjolnir"

func IndexedWithMessages(ids []string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if len(ids) == 0 {
		return out, nil
	}
	b, _ := json.Marshal(ids)
	err := store.WithHistoryReadTx(context.Background(), func(q store.Queryer) error {
		rows, err := q.Query(`SELECT session_id FROM history_sessions s WHERE session_id IN (SELECT value FROM json_each(?))
 AND archived_at_ms IS NULL AND backfill_state='complete' AND EXISTS(SELECT 1 FROM history_messages m WHERE m.session_id=s.session_id)`, string(b))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out[id] = struct{}{}
		}
		return rows.Err()
	})
	return out, err
}

type ArchivedSession struct {
	Title string
	// ProjectDirectory is the project directory the session ran in, when the
	// row names one that still exists.
	ProjectDirectory *string
	Snapshot         core.CanonicalSessionSnapshot
}

func checkpointMayBeOriginDelta(metadata *core.CheckpointMetadata) bool {
	usesOriginDelta, err := checkpoint.CheckpointArchiveUsesOriginDelta(metadata.ArchivePath)
	if err == nil {
		return usesOriginDelta
	}
	// Fail closed when an archive file exists on disk and cannot be read;
	// return false only if confirmed absent so synthetic unit tests with
	// non-existent paths continue to work.
	_, statErr := os.Stat(metadata.ArchivePath)
	return statErr == nil || !errors.Is(statErr, fs.ErrNotExist)
}

// A borrowed checkout can have a path through its owner. That path says
// nothing about whether the child can resume or has a ZIP of its own.
func closedBorrower(state *core.StateState, record *core.SessionRecord, ownerID string) bool {
	child := state.Subagents.GetShared(record.ID)
	if child == nil || child.ChildSessionID != record.ID || child.ParentSessionID == record.ID ||
		child.ResumeWithParent || child.AutoSuspended || child.ParkedAt != nil ||
		record.ManagedWorktree != nil || record.Checkpoint != nil || record.LifecycleGenerationPinned {
		return false
	}
	parentOwner, known := state.EnvironmentOwnerID(child.ParentSessionID)
	owns, _ := state.OwnsEnvironment(ownerID)
	if !known || parentOwner != ownerID || !owns {
		return false
	}
	// Older borrowers copied the owner's path into their own record.
	if record.ProjectDirectory != nil {
		path, ok := state.Sessions.GetShared(ownerID).RecordCheckout().ProjectDirectory()
		if !ok || path != *record.ProjectDirectory {
			return false
		}
	}
	_, permanent := core.RecoverySubagentCloseKind(state.CloseKinds.GetShared(record.ID), true, child.ResumeWithParent, child.AutoSuspended)
	return permanent
}

// An unsealed mirror can be the last copy of a closed child's transcript.
// Only an explicitly borrowed capture with no repository payload is safe.
func verifiedBorrowedMirror(record *core.SessionRecord) (bool, error) {
	if record.PublishedMirror == nil || record.PublishedMirrorAtMs == nil {
		return record.PublishedMirror == nil && record.PublishedMirrorAtMs == nil, nil
	}
	mirror, err := store.LoadPublishedGeneration(record.ID)
	if err != nil || mirror == nil || *mirror.Identity() != *record.PublishedMirror {
		return false, err
	}
	var manifest checkpoint.Manifest
	data, _, err := mirror.ReadManifest()
	if err != nil || json.Unmarshal(data, &manifest) != nil {
		return false, nil
	}
	if _, borrowed := manifest.Git.(core.GitCaptureBorrowed); !borrowed ||
		len(manifest.RepositoriesCovered) != 0 || len(manifest.RetainedCheckouts) != 0 {
		return false, nil
	}
	for _, file := range manifest.Files {
		if strings.HasPrefix(file.Path, "git/") {
			return false, nil
		}
	}
	dir := core.CurrentDataLayout().SessionMirrorBuildDir(record.ID, "")
	return checkpoint.ValidatePublishedFiles(dir, &manifest) == nil, nil
}

// ArchiveProtectsOwnedSessions checks ownership and recovery both at
// selection and under the lifecycle and sync guards before deletion.
func ArchiveProtectsOwnedSessions(state *core.StateState, sessionID string) (bool, error) {
	ownerID, known := state.EnvironmentOwnerID(sessionID)
	if !known {
		return true, nil
	}
	if ownerID != sessionID {
		record := state.Sessions.GetShared(sessionID)
		if !closedBorrower(state, record, ownerID) {
			return true, nil
		}
		ok, err := verifiedBorrowedMirror(record)
		return !ok, err
	}
	child, err := store.LoadSubagent(sessionID)
	if err != nil || child != nil && child.ResumeWithParent {
		return true, err
	}
	children, err := store.ListSubagents(sessionID)
	if err != nil || len(children) == 0 {
		return false, err
	}
	peers, err := store.BoundEnvironmentMemberIDs(sessionID)
	if err != nil {
		return false, err
	}
	for _, child := range children {
		if !slices.Contains(peers, child.ChildSessionID) {
			return true, nil
		}
	}
	return false, nil
}

func eligibleSessionsToArchiveFromState(state *core.StateState, now time.Time, olderThanDays uint32) ([]string, error) {
	eligible := []string{}
	blocked := map[string]bool{}
	for _, id := range SessionsReadyToArchiveFromState(state, now, olderThanDays) {
		protected, err := ArchiveProtectsOwnedSessions(state, id)
		if err != nil {
			return nil, err
		}
		if !protected && !blocked[id] {
			eligible = append(eligible, id)
		} else if child := state.Subagents.GetShared(id); child != nil {
			blocked[child.ParentSessionID] = true
		}
	}
	return eligible, nil
}

// ArchiveSelection is what the archive job may remove: Ready are the
// sessions to archive, Children the candidates excluded from history,
// and Unindexed the top-level candidates without a retained conversation.
type ArchiveSelection struct {
	Ready     []string
	Children  map[string]struct{}
	Unindexed []string
}

// SelectSessionsToArchiveFromState selects the sessions the archive job may
// remove, including its history-index gate.
func SelectSessionsToArchiveFromState(state *core.StateState, now time.Time, olderThanDays uint32) (ArchiveSelection, error) {
	candidates, err := eligibleSessionsToArchiveFromState(state, now, olderThanDays)
	if err != nil {
		return ArchiveSelection{}, err
	}
	return selectSessionsToArchiveWith(state, candidates, IndexedWithMessages)
}

func selectSessionsToArchiveWith(state *core.StateState, candidates []string, checkIndexed func([]string) (map[string]struct{}, error)) (ArchiveSelection, error) {
	children := map[string]struct{}{}
	for _, id := range candidates {
		if owns, known := state.OwnsEnvironment(id); state.Subagents.ContainsKey(id) || (known && !owns) {
			children[id] = struct{}{}
		}
	}
	topLevel := []string{}
	for _, id := range candidates {
		if _, child := children[id]; !child {
			topLevel = append(topLevel, id)
		}
	}
	indexed := map[string]struct{}{}
	if len(topLevel) > 0 {
		checked, err := checkIndexed(topLevel)
		if err != nil {
			return ArchiveSelection{}, err
		}
		indexed = checked
	}
	ready := []string{}
	unindexed := []string{}
	for _, id := range candidates {
		_, child := children[id]
		_, isIndexed := indexed[id]
		if child || isIndexed {
			ready = append(ready, id)
		} else {
			unindexed = append(unindexed, id)
		}
	}
	return ArchiveSelection{Ready: ready, Children: children, Unindexed: unindexed}, nil
}

// SessionsReadyToArchiveFromState selects stopped sessions past the cutoff,
// children before parents. Selection still needs the durable recovery and
// history checks before scheduling a teardown.
func SessionsReadyToArchiveFromState(state *core.StateState, now time.Time, olderThanDays uint32) []string {
	sessions := &state.Sessions
	subagents := &state.Subagents
	cutoff := now.AddDate(0, 0, -int(olderThanDays))
	aged := func(sessionID string) bool {
		record := sessions.GetShared(sessionID)
		if record == nil {
			return false
		}
		if record.State != core.SessionStateStopped {
			return false
		}
		updated, ok := core.ParseChronoRFC3339(record.UpdatedAt)
		if !ok || updated.After(cutoff) {
			return false
		}
		checkout, err := state.CheckoutForRecord(sessionID, record)
		if err != nil {
			return false
		}
		switch checkout := checkout.(type) {
		case core.CheckoutBorrowed:
			return closedBorrower(state, record, checkout.OwnerRecord.ID)
		case core.CheckoutManagedWorkspace:
			return record.CanArchivePublishedWork()
		case core.CheckoutAttached:
			return true
		case core.CheckoutManagedWorktree:
			if checkout.Worktree != nil && checkout.Worktree.Kind == core.ManagedCheckoutKindWorktree &&
				(record.Checkpoint == nil || !checkpointMayBeOriginDelta(record.Checkpoint)) {
				return true
			}
		}
		return record.CanArchivePublishedWork()
	}
	// Evaluate each session once. Every ineligible descendant also blocks
	// its ancestors, even when the intermediate child is old enough.
	selected := []string{}
	blocked := map[string]bool{}
	for id := range sessions.Keys() {
		if aged(id) {
			selected = append(selected, id)
			continue
		}
		for child := subagents.GetShared(id); child != nil && !blocked[child.ParentSessionID]; child = subagents.GetShared(child.ParentSessionID) {
			blocked[child.ParentSessionID] = true
		}
	}
	selected = slices.DeleteFunc(selected, func(id string) bool { return blocked[id] })
	slices.Sort(selected)
	slices.SortStableFunc(selected, func(left, right string) int {
		return cmp.Compare(ancestorDepth(right, *subagents), ancestorDepth(left, *subagents))
	})
	return selected
}

// ancestorDepth is how many sub-agent parents a session has above it. Deeper
// sessions are archived first so a parent never tears down a child the pass
// still has to visit.
func ancestorDepth(sessionID string, subagents core.SnapshotMap[string, core.SubagentMetadata]) int {
	depth := 0
	current := sessionID
	// Bounded by the map: a cycle cannot outlive one pass over every entry.
	for {
		child := subagents.GetShared(current)
		if child == nil {
			break
		}
		depth++
		if depth > subagents.Len() {
			break
		}
		current = child.ParentSessionID
	}
	return depth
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
	config, state, err := store.LoadConfigAndState()
	if err != nil {
		return core.ArchiveSpacePreview{}, fmt.Errorf("load the session records to size their storage: %w", err)
	}
	return archiveSpaceOverStateWith(
		core.CurrentDataLayout().SessionsDir(),
		&state,
		time.Now().UTC(),
		olderThanDays,
		func(state *core.StateState, now time.Time, days uint32) ([]string, error) {
			return eligible(&config, state, now, days)
		},
	)
}

// archiveSpaceOverStateWith is archiveSpaceOverState with the archive job's
// selection rule passed in, so a test can size archives over a fixed set.
func archiveSpaceOverStateWith(sessionsRoot string, state *core.StateState, now time.Time, olderThanDays *uint32, eligible func(*core.StateState, time.Time, uint32) ([]string, error)) (core.ArchiveSpacePreview, error) {
	sessions := &state.Sessions
	preview := core.ArchiveSpacePreview{Sessions: sessions.Len()}
	for sessionID, record := range sessions.All() {
		preview.Bytes += sessionBytes(sessionsRoot, sessionID, record)
	}
	if olderThanDays != nil {
		aged, err := eligible(state, now, *olderThanDays)
		if err != nil {
			return core.ArchiveSpacePreview{}, err
		}
		preview.ReclaimableSessions = len(aged)
		for _, sessionID := range aged {
			if record := sessions.GetShared(sessionID); record != nil {
				preview.ReclaimableBytes += sessionBytes(sessionsRoot, sessionID, record)
			}
		}
	}
	return preview, nil
}

// sessionBytes is what archiving one session would free: its checkpoint
// archive and its attachments. Anything already missing counts as zero.
func sessionBytes(sessionsRoot string, sessionID string, record *core.SessionRecord) uint64 {
	var checkpointBytes uint64
	if record.Checkpoint != nil {
		if metadata, err := os.Stat(record.Checkpoint.ArchivePath); err == nil && metadata.Mode().IsRegular() {
			checkpointBytes = uint64(metadata.Size())
		}
	}
	attachments, err := mjimport.DirectorySize(filepath.Join(sessionsRoot, sessionID, core.AttachmentDir))
	if err != nil {
		attachments = 0
	}
	return core.SaturatingAddUint64(checkpointBytes, attachments)
}
func projectDirectoryOf(project string) (string, bool) {
	if strings.TrimSpace(project) == "" {
		return "", false
	}
	repository := project
	for ancestor := project; ; {
		if filepath.Base(ancestor) == ".mj" {
			repository = filepath.Dir(ancestor)
			if repository == "." && !strings.ContainsRune(ancestor, filepath.Separator) {
				// Rust's parent of a bare `.mj` is the empty path, which is no directory.
				return "", false
			}
			break
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			break
		}
		ancestor = parent
	}
	if info, err := os.Stat(repository); err != nil || !info.IsDir() {
		return "", false
	}
	return repository, true
}

// snapshotOf rebuilds an indexed transcript as a canonical snapshot.
//
// The snapshot is only ever read by the compaction pipeline, which wants
// turns: a user message opens a turn and assistant and tool items attach to
// it. Messages before the first user message therefore have nowhere to go
// and are dropped, and a session with no user message at all cannot be
// restored.
func snapshotOf(session *nativeparser.Session) (core.CanonicalSessionSnapshot, error) {
	var startedMs int64
	if session.Started != nil {
		startedMs = session.Started.UnixMilli()
	}
	items := []core.CanonicalTranscriptItem{}
	for _, message := range session.Messages {
		text := strings.TrimSpace(message.Text)
		if text == "" {
			continue
		}
		// Compaction attaches assistant and tool items to the open turn, so an
		// item before the first user message would be dropped anyway.
		if len(items) == 0 && message.Role != nativeparser.RoleUser {
			continue
		}
		position := uint64(len(items)) + 1
		var body core.CanonicalTranscriptBody
		switch message.Role {
		case nativeparser.RoleUser:
			content, err := core.SerdeJSON(map[string]any{"type": "text", "text": text})
			if err != nil {
				return core.CanonicalSessionSnapshot{}, err
			}
			body = core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{content}}
		case nativeparser.RoleAssistant:
			chunk, err := core.SerdeJSON(map[string]any{"content": map[string]any{"type": "text", "text": text}})
			if err != nil {
				return core.CanonicalSessionSnapshot{}, err
			}
			body = core.CanonicalTranscriptBodyAgent{Chunks: []json.RawMessage{chunk}, Streaming: false}
		default:
			// New indexes retain the shared projection; legacy rows contain only a title.
			call, terminalOutputs := transcript.IndexedToolCall(text, fmt.Sprintf("wiki-tool-%d", position))
			body = core.CanonicalTranscriptBodyTool{
				Call:            call,
				TerminalOutputs: terminalOutputs,
				TerminalRefs:    []string{},
				Presentation:    nil,
			}
		}
		createdAtMs := startedMs
		if message.Ts != nil {
			createdAtMs = message.Ts.UnixMilli()
		}
		// The validator wants an ordinal on agent messages and on nothing
		// else; one event per item makes the item's own position right.
		var ordinal *uint64
		if _, agent := body.(core.CanonicalTranscriptBodyAgent); agent {
			ordinal = &position
		}
		items = append(items, core.CanonicalTranscriptItem{
			StableID:                  fmt.Sprintf("wiki-%d", position),
			Position:                  position,
			LatestContentEventOrdinal: ordinal,
			CreatedAtMs:               createdAtMs,
			LastChangedAtMs:           createdAtMs,
			Body:                      body,
		})
	}
	if len(items) == 0 {
		return core.CanonicalSessionSnapshot{}, errors.New("the archived session has no prompt to restore from")
	}

	eventFrontier := uint64(len(items))
	lastActivityAtMs := items[len(items)-1].LastChangedAtMs
	var sessionTitle *string
	if strings.TrimSpace(session.Title) != "" {
		title := session.Title
		sessionTitle = &title
	}
	// Not a relay frontier, so there is no recorded digest to carry. It has
	// to be a well-formed non-genesis digest, and deriving it from the
	// session makes two restores of one session agree.
	digest := sha256.Sum256([]byte("sessionwiki:" + session.ID))
	return core.CanonicalSessionSnapshot{
		EventFrontier:       eventFrontier,
		EventFrontierDigest: core.LowerHex(digest[:]),
		Session: core.CanonicalSessionState{
			Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
			LastActivityAtMs: &lastActivityAtMs,
			SessionTitle:     sessionTitle,
		},
		Transcript:    items,
		QueuedPrompts: []core.CanonicalQueuedPrompt{},
	}, nil
}

// ---------------------------------------------------------------------------
// Continuing an indexed session
// ---------------------------------------------------------------------------

// WikiContinuation is what continuing one indexed session means.
//
// An agent that found a session with SessionWiki should not have to know
// whose session it was, so the branch lives here and `mj resume --wiki` takes
// it on the agent's behalf.
//
//sumtype:decl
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
	if tool == mjolnirTool {
		// `MjolnirAdapter.ParseKey` names the session by its own Mjolnir id,
		// so a Mjolnir row's SessionWiki id is the session id.
		if hasRecord {
			return WikiContinuationResume{SessionID: wikiID}, nil
		}
		return WikiContinuationRestore{WikiID: wikiID}, nil
	}
	harness, ok := harnessForTool(tool)
	if !ok {
		return nil, fmt.Errorf("Mjolnir cannot continue a %s session", tool)
	}
	if reason := mjimport.NativeSourceImportIssue(harness, path); reason != nil {
		return nil, errors.New(*reason)
	}
	nativeSessionID, ok := mjimport.NativeSessionIDFromPath(harness, path)
	if !ok {
		return nil, fmt.Errorf("no %s session id in the indexed path %s", tool, path)
	}
	return WikiContinuationImport{Harness: harness, NativeSessionID: nativeSessionID}, nil
}
