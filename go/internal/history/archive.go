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
	state := core.NewStateState()
	state.Sessions = sessions
	state.Subagents = subagents
	return SessionsReadyToArchiveFromState(&state, now, olderThanDays)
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

// ArchiveProtectsOwnedSessions is whether archiving sessionID must wait:
// its environment ownership is unknown, it is a child its parent resumes
// with, or a child outside its environment still depends on its row.
func ArchiveProtectsOwnedSessions(state *core.StateState, sessionID string) (bool, error) {
	owns, known := state.OwnsEnvironment(sessionID)
	if !known {
		return true, nil
	}
	if owns {
		child, err := store.LoadSubagent(sessionID)
		if err != nil {
			return false, err
		}
		if child != nil && child.ResumeWithParent {
			return true, nil
		}
	}
	peers, err := store.BoundEnvironmentMemberIDs(sessionID)
	if err != nil {
		return false, err
	}
	// Any child outside this environment is not deleted by the parent's archive
	// teardown, so its `subagent_sessions.parent_session_id` FK still requires
	// the parent row to remain intact until that child is removed first.
	children, err := store.ListSubagents(sessionID)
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

// eligibleSessionsToArchiveFromState applies the archive job's ownership
// protections to the age-based candidates.
func eligibleSessionsToArchiveFromState(state *core.StateState, now time.Time, olderThanDays uint32) ([]string, error) {
	eligible := []string{}
	for _, id := range SessionsReadyToArchiveFromState(state, now, olderThanDays) {
		protected, err := ArchiveProtectsOwnedSessions(state, id)
		if err != nil {
			return nil, err
		}
		if !protected {
			eligible = append(eligible, id)
		}
	}
	return eligible, nil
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
	candidates, err := eligibleSessionsToArchiveFromState(state, now, olderThanDays)
	if err != nil {
		return ArchiveSelection{}, err
	}
	return selectSessionsToArchiveWith(state, candidates, IndexedWithMessages)
}

func selectSessionsToArchiveWith(state *core.StateState, candidates []string, checkIndexed func([]string) (map[string]struct{}, error)) (ArchiveSelection, error) {
	borrowedChildren := map[string]struct{}{}
	for _, id := range candidates {
		if owns, known := state.OwnsEnvironment(id); known && !owns {
			borrowedChildren[id] = struct{}{}
		}
	}
	topLevel := []string{}
	for _, id := range candidates {
		if _, borrowed := borrowedChildren[id]; !borrowed {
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
		_, borrowed := borrowedChildren[id]
		_, isIndexed := indexed[id]
		if borrowed || isIndexed {
			ready = append(ready, id)
		} else {
			unindexed = append(unindexed, id)
		}
	}
	return ArchiveSelection{Ready: ready, BorrowedChildren: borrowedChildren, Unindexed: unindexed}, nil
}

// SessionsReadyToArchiveFromState is SessionsReadyToArchive over a state.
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
		checkout, err := state.Checkout(sessionID)
		hasCheckout := err == nil
		isManagedWorktree := false
		hasRawPath := false
		if hasCheckout {
			if managed, ok := checkout.Effective().(core.CheckoutManagedWorktree); ok {
				isManagedWorktree = managed.Worktree != nil && managed.Worktree.Kind.Equal(core.ManagedCheckoutKindWorktree)
			}
			// Preserve the historical child rule: its copied raw path counted
			// as a raw checkout, even when the parent owns a managed clone.
			if _, hasProject := checkout.ProjectDirectory(); hasProject {
				switch checkout.(type) {
				case core.CheckoutAttached, core.CheckoutBorrowed:
					hasRawPath = true
				default:
				}
			}
		}
		isLegacyManagedWorktree := isManagedWorktree && !(record.Checkpoint != nil && checkpointMayBeOriginDelta(record.Checkpoint))
		if isLegacyManagedWorktree || hasRawPath {
			return true
		}
		publication := record.Publication
		return record.Checkpoint != nil && publication != nil &&
			publication.CheckpointSha256 == record.Checkpoint.Sha256 &&
			publication.State == core.PublicationStatePublished &&
			!publication.Dirty &&
			!publication.Stashed
	}
	selected := []string{}
	for sessionID := range sessions.Keys() {
		if !aged(sessionID) {
			continue
		}
		childrenAged := true
		for child := range subagents.Values() {
			if child.ParentSessionID != sessionID {
				continue
			}
			// A child whose record is already gone holds nothing open.
			if !sessions.ContainsKey(child.ChildSessionID) {
				continue
			}
			if !aged(child.ChildSessionID) {
				childrenAged = false
				break
			}
		}
		if childrenAged {
			selected = append(selected, sessionID)
		}
	}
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
