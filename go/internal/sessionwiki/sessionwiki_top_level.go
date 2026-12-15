// Port of mj-sessionwiki/src/sessionwiki/top_level.rs.
//
// Select native parents before handing discovered files to SessionWiki.

package sessionwiki

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// preparedFiles is an adapter whose discovery has already run, with its
// sub-agent files removed.
type preparedFiles struct {
	adapter    brokksessionwiki.Adapter
	discovered brokksessionwiki.Discovered
}

// topLevelSnapshot is Rust's `top_level::Snapshot`: one ownership view
// shared by index discovery, cleanup, and every Mjolnir read of the shared
// SessionWiki index. Its sets are not changed after it is built, so copies
// may share them.
type topLevelSnapshot struct {
	importableNative map[core.NativeIdentity]struct{}
	childSessionIDs  map[string]struct{}
	childNativeIDs   map[core.NativeIdentity]struct{}
	// topLevelSessionIDs is the top-level sessions Mjolnir records, whether
	// or not they are indexed.
	topLevelSessionIDs map[string]struct{}
	// activeSessionIDs is the subset of topLevelSessionIDs that are not
	// stopped: their durable state has, or is starting or stopping, a
	// worker (core.SessionState.HasLiveWorker).
	activeSessionIDs map[string]struct{}
	// Child pointers allow lookups by Mjolnir ID or native identity.
	childPointers       map[string]childPointer
	nativeChildPointers map[core.NativeIdentity]childPointer
	// nativeToSession maps each top-level native identity to its Mjolnir ID.
	// A Mjolnir row has a synthetic path, so its native ID resolves here.
	nativeToSession map[core.NativeIdentity]string
	// adoptedNative is keyed like the resume dialog's native ownership set.
	adoptedNative map[core.NativeIdentity]struct{}
	// localCheckoutRoots is the daemon's managed local checkouts. A native
	// session in one belongs to that checkout's Mjolnir session.
	localCheckoutRoots []string
}

// childPointer is where a sub-agent's work can be found when its transcript
// is not indexed.
type childPointer struct {
	childSessionID  string
	parentSessionID string
}

// topLevelSnapshotFromState is Rust's Snapshot::from_state: the ownership
// view of state, widened by every identity each session's row has been
// overwritten from (logged, by session id, as the store's conversation log
// holds it). A record's native session id names the identity as of the last
// lifecycle handoff, so a session that ran `/clear` and has been handed off
// since owns two conversations, and both belong to it: a clear starts the
// agent over, it does not give the conversation away. A running session's
// current post-clear conversation is recognized from its next handoff, which
// writes the row.
//
// Every native id has exactly one owner here, and each map below is derived
// from that one decision, so the maps cannot disagree about who owns a
// conversation.
func topLevelSnapshotFromState(state *core.StateState, logged store.NativeConversations) topLevelSnapshot {
	childSessionIDs := map[string]struct{}{}
	for id := range state.Subagents.Keys() {
		childSessionIDs[id] = struct{}{}
	}
	for id := range state.Sessions.Keys() {
		if state.IsSubagentSession(id) {
			childSessionIDs[id] = struct{}{}
		}
	}
	topLevelSessionIDs := map[string]struct{}{}
	for id := range state.Sessions.Keys() {
		if _, child := childSessionIDs[id]; !child {
			topLevelSessionIDs[id] = struct{}{}
		}
	}
	activeSessionIDs := map[string]struct{}{}
	for id := range topLevelSessionIDs {
		if record, ok := state.Sessions.Get(id); ok && record.State.HasLiveWorker() {
			activeSessionIDs[id] = struct{}{}
		}
	}

	// One owner per harness and literal native id. Ownership is the session that
	// holds the conversation now, and otherwise the session that most
	// recently stopped holding it: the identity a record names beats every
	// logged claim, and among logged claims the highest released sequence
	// wins, so a conversation a session imported and then cleared away from
	// stays that session's rather than flipping back to an earlier holder.
	// The lowest Mjolnir session id only breaks a tie between equal
	// sequences, and between current claims, which nothing in the store
	// keeps unique; either way the owner does not depend on map order.
	type loggedOwner struct {
		releasedSeq int64
		sessionID   string
	}
	qualifiedLogged := map[core.NativeIdentity]loggedOwner{}
	for _, sessionID := range slices.Sorted(maps.Keys(logged)) {
		if !state.Sessions.ContainsKey(sessionID) {
			continue
		}
		conversations := logged[sessionID]
		for _, raw := range slices.SortedFunc(maps.Keys(conversations), func(left, right store.NativeConversationKey) int {
			return cmp.Or(strings.Compare(string(left.Harness), string(right.Harness)), strings.Compare(left.NativeSessionID, right.NativeSessionID))
		}) {
			key := core.NativeIdentityKey(raw.Harness, raw.NativeSessionID)
			releasedSeq := conversations[raw]
			if existing, held := qualifiedLogged[key]; !held || releasedSeq > existing.releasedSeq {
				qualifiedLogged[key] = loggedOwner{releasedSeq, sessionID}
			}
		}
	}
	qualifiedCurrent := map[core.NativeIdentity]string{}
	for sessionID, record := range state.Sessions.All() {
		if record.NativeSessionID == nil {
			continue
		}
		key := core.NativeIdentityKey(record.HarnessKind, *record.NativeSessionID)
		if holder, held := qualifiedCurrent[key]; !held || sessionID < holder {
			qualifiedCurrent[key] = sessionID
		}
	}

	childNativeIDs := map[core.NativeIdentity]struct{}{}
	qualifiedOwners := map[core.NativeIdentity]string{}
	for key, owner := range qualifiedLogged {
		qualifiedOwners[key] = owner.sessionID
	}
	for key, owner := range qualifiedCurrent {
		qualifiedOwners[key] = owner
	}
	for key, owner := range qualifiedOwners {
		if _, child := childSessionIDs[owner]; child {
			childNativeIDs[key] = struct{}{}
		}
	}
	childPointers := map[string]childPointer{}
	nativeChildPointers := map[core.NativeIdentity]childPointer{}
	nativeToSession := map[core.NativeIdentity]string{}
	for key, owner := range qualifiedOwners {
		if _, child := childSessionIDs[owner]; child {
			if metadata, ok := state.Subagents.Get(owner); ok {
				nativeChildPointers[key] = childPointer{childSessionID: owner, parentSessionID: metadata.ParentSessionID}
			}
		} else if _, topLevel := topLevelSessionIDs[owner]; topLevel {
			nativeToSession[key] = owner
		}
	}
	// A sub-agent relation is also found by the child's Mjolnir id.
	for id, metadata := range state.Subagents.All() {
		childPointers[id] = childPointer{childSessionID: id, parentSessionID: metadata.ParentSessionID}
	}
	return topLevelSnapshot{
		childSessionIDs:     childSessionIDs,
		childNativeIDs:      childNativeIDs,
		topLevelSessionIDs:  topLevelSessionIDs,
		activeSessionIDs:    activeSessionIDs,
		childPointers:       childPointers,
		nativeChildPointers: nativeChildPointers,
		nativeToSession:     nativeToSession,
		localCheckoutRoots:  core.LocalCheckoutRoots(state, state.Sessions),
	}
}

// ownsIndexedChild: SessionWiki derives its key from the full path, while
// Mjolnir tracks native IDs. Match the native ID so standalone sync cannot
// expose a child transcript under another tool's partition.
func (s *topLevelSnapshot) ownsIndexedChild(sessionID, path, tool, kind string, nativeID *string) bool {
	if kind != "main" {
		return true
	}
	if _, ok := s.childSessionIDs[sessionID]; tool == mjolnirTool && ok {
		return true
	}
	harness, id, ok := brokksessionwiki.ResolveWikiNative(tool, path, nativeID, nil)
	if !ok {
		return false
	}
	_, ok = s.childNativeIDs[core.NativeIdentityKey(harness, id)]
	return ok
}

func (s *topLevelSnapshot) ownsSession(sessionID string) bool {
	_, ok := s.childSessionIDs[sessionID]
	return ok
}

// sessionActive reports whether this daemon holds sessionID as a top-level
// session and, when it does, whether that session is active: it has a
// worker, or is starting or stopping one, so its transcript may still
// grow. A resuming session is active before its worker exists; stopped
// and closed sessions report false. The fact has one
// owner, core.SessionState.HasLiveWorker, applied when the snapshot is
// built; known is false for sessions this daemon does not hold (another
// instance's row, or a native tool's), where no answer exists.
func (s *topLevelSnapshot) sessionActive(sessionID string) (active, known bool) {
	if _, ok := s.topLevelSessionIDs[sessionID]; !ok {
		return false, false
	}
	_, active = s.activeSessionIDs[sessionID]
	return active, true
}

// childPointer is the child idOrPrefix names: an exact Mjolnir or native
// id first, then a prefix that only one child shares.
func (s *topLevelSnapshot) childPointer(idOrPrefix string) (*childPointer, bool) {
	if pointer, ok := s.exactChildPointer(idOrPrefix); ok {
		return pointer, true
	}
	prefix := core.ASCIILowercase(idOrPrefix)
	var first *childPointer
	add := func(pointer childPointer) bool {
		if first == nil {
			first = &pointer
			return true
		}
		return *first == pointer
	}
	for key, pointer := range s.childPointers {
		if strings.HasPrefix(core.ASCIILowercase(key), prefix) && !add(pointer) {
			return nil, false
		}
	}
	for key, pointer := range s.nativeChildPointers {
		if brokksessionwiki.NativeIDPrefixQuery(idOrPrefix) && strings.HasPrefix(core.ASCIILowercase(key.NativeSessionID), prefix) && !add(pointer) {
			return nil, false
		}
	}
	return first, first != nil
}

func (s *topLevelSnapshot) exactChildPointer(id string) (*childPointer, bool) {
	if pointer, ok := s.childPointers[id]; ok {
		return &pointer, true
	}
	var first *childPointer
	for key, pointer := range s.nativeChildPointers {
		if key.NativeSessionID == id {
			if first != nil && *first != pointer {
				return nil, false
			}
			p := pointer
			first = &p
		}
	}
	return first, first != nil
}

// resolveNativeSessionID is the Mjolnir id of the top-level session whose
// native id is idOrPrefix (or, for a dashed UUID prefix, uniquely starts
// with it). A bare hex prefix is never read as a native id: it may be a
// prefix of a Mjolnir id.
func (s *topLevelSnapshot) resolveNativeSessionID(idOrPrefix string) (string, bool) {
	if exact, ok := s.exactNativeSessionID(idOrPrefix); ok {
		return exact, true
	}
	sessions := s.nativeSessionIDs(idOrPrefix)
	if len(sessions) != 1 {
		return "", false
	}
	return sessions[0], true
}

func (s *topLevelSnapshot) exactNativeSessionID(id string) (string, bool) {
	var found string
	for key, session := range s.nativeToSession {
		if key.NativeSessionID == id {
			if found != "" && found != session {
				return "", false
			}
			found = session
		}
	}
	return found, found != ""
}

func (s *topLevelSnapshot) nativeSessionIDs(id string) []string {
	var exact, prefixes []string
	for key, session := range s.nativeToSession {
		if key.NativeSessionID == id {
			if !slices.Contains(exact, session) {
				exact = append(exact, session)
			}
		} else if (strings.Contains(id, "-") || strings.HasPrefix(core.ASCIILowercase(id), "ses_")) && brokksessionwiki.NativeIDPrefixQuery(id) && strings.HasPrefix(core.ASCIILowercase(key.NativeSessionID), core.ASCIILowercase(id)) {
			if !slices.Contains(prefixes, session) {
				prefixes = append(prefixes, session)
			}
		}
	}
	if len(exact) != 0 {
		slices.Sort(exact)
		return exact
	}
	slices.Sort(prefixes)
	return prefixes
}

// nativeSessionCandidates retains both literal and prefix matches until visibility is known.
func (s *topLevelSnapshot) nativeSessionCandidates(id string) map[string]brokksessionwiki.ResolveMatchKind {
	matches := map[string]brokksessionwiki.ResolveMatchKind{}
	for key, session := range s.nativeToSession {
		var kind brokksessionwiki.ResolveMatchKind
		if key.NativeSessionID == id {
			kind = brokksessionwiki.ResolveNativeLiteral
		} else if (strings.Contains(id, "-") || strings.HasPrefix(core.ASCIILowercase(id), "ses_")) && brokksessionwiki.NativeIDPrefixQuery(id) && strings.HasPrefix(core.ASCIILowercase(key.NativeSessionID), core.ASCIILowercase(id)) {
			kind = brokksessionwiki.ResolveNativePrefix
		}
		if kind > matches[session] {
			matches[session] = kind
		}
	}
	return matches
}

// knownTopLevel is the top-level session Mjolnir records under idOrPrefix
// or a prefix only it has, whether or not SessionWiki has indexed it yet.
func (s *topLevelSnapshot) knownTopLevel(idOrPrefix string) (string, bool) {
	if _, ok := s.topLevelSessionIDs[idOrPrefix]; ok {
		return idOrPrefix, true
	}
	first, found := "", false
	for id := range s.topLevelSessionIDs {
		if !strings.HasPrefix(id, idOrPrefix) {
			continue
		}
		if found {
			return "", false
		}
		first, found = id, true
	}
	return first, found
}

// currentSnapshot loads the ownership snapshot used to classify rows a
// standalone SessionWiki sync may have discovered independently.
func currentSnapshot() (topLevelSnapshot, error) {
	return currentSnapshotContext(context.Background())
}

func currentSnapshotContext(ctx context.Context) (topLevelSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return topLevelSnapshot{}, err
	}
	state, err := store.LoadState()
	if err != nil {
		return topLevelSnapshot{}, fmt.Errorf("load session ownership for SessionWiki: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return topLevelSnapshot{}, err
	}
	logged, err := store.SessionNativeConversations()
	if err != nil {
		return topLevelSnapshot{}, fmt.Errorf("load the native conversation log for SessionWiki: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return topLevelSnapshot{}, err
	}
	return topLevelSnapshotFromState(&state, logged), nil
}

// nativeIsChild reports whether a native Claude or Codex transcript is a
// child, using the same bounded summary parser and cache as sync-side
// discovery.
func nativeIsChild(kind core.HarnessKind, path string, cache *mjimport.NativeScanCache) (bool, error) {
	return nativeIsChildContext(context.Background(), kind, path, cache)
}

func nativeIsChildContext(ctx context.Context, kind core.HarnessKind, path string, cache *mjimport.NativeScanCache) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	eligible, err := cache.IndexEligible(kind, path)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return !eligible, nil
}

// storeKeySeparator is the separator SessionWiki puts between a store's path
// and an entry in it.
const storeKeySeparator = '\x1f'

// isChild classifies one row as a child. SessionWiki's `kind` remains one
// signal, while Mjolnir native-id ownership and the shared native summary
// classifier cover rows a standalone sync may have mislabeled as `main`.
func isChild(row *brokksessionwiki.SessionRow, snapshot *topLevelSnapshot, cache *mjimport.NativeScanCache) (bool, error) {
	child, _, err := childDecision(row, snapshot, cache)
	return child, err
}

func isChildContext(ctx context.Context, row *brokksessionwiki.SessionRow, snapshot *topLevelSnapshot, cache *mjimport.NativeScanCache) (bool, error) {
	child, _, err := childDecisionContext(ctx, row, snapshot, cache)
	return child, err
}

// childDecision reports whether its answer is cacheable as well as the
// decision; an absent live source must be tried again under the same token.
func childDecision(row *brokksessionwiki.SessionRow, snapshot *topLevelSnapshot, cache *mjimport.NativeScanCache) (bool, bool, error) {
	return childDecisionContext(context.Background(), row, snapshot, cache)
}

func childDecisionContext(ctx context.Context, row *brokksessionwiki.SessionRow, snapshot *topLevelSnapshot, cache *mjimport.NativeScanCache) (bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	if snapshot.ownsIndexedChild(row.SessionID, row.Path, row.Tool, row.Kind, row.NativeID) {
		return true, false, nil
	}
	kind, ok := harnessForTool(row.Tool)
	if !ok || (kind != core.HarnessKindCodex && kind != core.HarnessKindClaude) {
		return false, row.Archived, nil
	}
	if kind == core.HarnessKindClaude && slices.Contains(core.PathComponents(row.Path), "subagents") {
		return true, row.Archived, nil
	}
	// Retained rows are classified by their index metadata, even if the
	// original path now names a different file or no file at all.
	if row.Archived {
		return false, true, nil
	}
	// Store keys and retained transcripts need not name a file. Their
	// indexed kind and ownership above remain the classification signals.
	// A store key joins its database path and entry with U+001F, which
	// Windows rejects as a path, so it is never probed as a file.
	if _, named := brokksessionwiki.NativeIDOf(row.Path); !named || strings.ContainsRune(row.Path, storeKeySeparator) {
		return false, false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	exists, err := pathTryExists(row.Path)
	if err != nil {
		return false, false, fmt.Errorf("check indexed source %s: %w", row.Path, err)
	}
	if !exists {
		return false, false, nil
	}
	child, err := nativeIsChildContext(ctx, kind, row.Path, cache)
	if err != nil {
		return false, false, fmt.Errorf("classify indexed %s session %s: %w", row.Tool, row.SessionID, err)
	}
	return child, true, nil
}

// pathTryExists is Path::try_exists: false only for a path that is not
// there, an error for any other failure to inspect it.
func pathTryExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// rootCause is `anyhow::Error::root_cause`: the innermost error of the
// chain.
func rootCause(err error) error {
	for {
		inner := errors.Unwrap(err)
		if inner == nil {
			return err
		}
		err = inner
	}
}

// queryVisibility is one query's view of which indexed rows are visible. A
// row whose source cannot be classified (a moved or deleted native file) is
// hidden for this query with a notice; unlike isChild callers that prune, a
// read must never fail wholesale because one row is unreadable. Each session
// is classified at most once per query.
type queryVisibility struct {
	ctx       context.Context
	ownership *topLevelSnapshot
	cache     *mjimport.NativeScanCache
	hidden    map[string]bool
	notices   []string
}

func newQueryVisibility(ownership *topLevelSnapshot, cache *mjimport.NativeScanCache) *queryVisibility {
	return newQueryVisibilityContext(context.Background(), ownership, cache)
}

func newQueryVisibilityContext(ctx context.Context, ownership *topLevelSnapshot, cache *mjimport.NativeScanCache) *queryVisibility {
	return &queryVisibility{ctx: ctx, ownership: ownership, cache: cache, hidden: map[string]bool{}}
}

func (v *queryVisibility) ownershipSnapshot() *topLevelSnapshot {
	return v.ownership
}

// isChildLenient is whether the query must leave row out: it is a child, or
// it could not be classified (reported once as a notice and at WARN).
func (v *queryVisibility) isChildLenient(row *brokksessionwiki.SessionRow) bool {
	if hidden, ok := v.hidden[row.SessionID]; ok {
		return hidden
	}
	if v.ctx.Err() != nil {
		v.hidden[row.SessionID] = true
		return true
	}
	hidden, err := isChildContext(v.ctx, row, v.ownership, v.cache)
	if err != nil {
		if v.ctx.Err() != nil {
			v.hidden[row.SessionID] = true
			return true
		}
		slog.Warn("skipping an indexed session whose source could not be classified",
			"session_id", row.SessionID, "error", err.Error())
		v.notice(fmt.Sprintf("session %s was skipped: its source could not be classified (%s)",
			row.SessionID, rootCause(err)))
		hidden = true
	}
	v.hidden[row.SessionID] = hidden
	return hidden
}

// notice reports something the answer could not say on its own. Repeats
// collapse.
func (v *queryVisibility) notice(notice string) {
	if !slices.Contains(v.notices, notice) {
		v.notices = append(v.notices, notice)
	}
}

func (v *queryVisibility) takeNotices() []string {
	notices := v.notices
	v.notices = nil
	return notices
}

func (p *preparedFiles) NativeID(key string) (string, bool) { return p.adapter.NativeID(key) }
func (p *preparedFiles) NativeIDDefinitive(key string) (string, bool, bool) {
	return brokksessionwiki.NativeIDDefinitive(p.adapter, key)
}
func (p *preparedFiles) Name() string                   { return p.adapter.Name() }
func (p *preparedFiles) Root() (string, bool)           { return p.adapter.Root() }
func (p *preparedFiles) ReconcileScope() (string, bool) { return p.adapter.ReconcileScope() }
func (p *preparedFiles) Discover() brokksessionwiki.Discovered {
	return brokksessionwiki.Discovered{
		Files:    append([]string(nil), p.discovered.Files...),
		HadError: p.discovered.HadError,
	}
}
func (p *preparedFiles) Parse(path string) (*brokksessionwiki.Session, error) {
	return p.adapter.Parse(path)
}
func (p *preparedFiles) Store() *brokksessionwiki.Store { return p.adapter.Store() }
func (p *preparedFiles) ParseKey(key string) (*brokksessionwiki.Session, error) {
	return p.adapter.ParseKey(key)
}
func (p *preparedFiles) ModifiedAt(key string) (time.Time, bool) { return p.adapter.ModifiedAt(key) }
func (p *preparedFiles) PathKeyDepth() (int, bool)               { return p.adapter.PathKeyDepth() }

// topLevelPrepare is Rust's `prepare`: discovery and removal consume the
// same classification snapshot. An unreadable source is neither indexed nor
// classified for deletion, and prevents reconciliation of its incomplete
// listing. The second result is the excluded paths.
func topLevelPrepare(adapters []brokksessionwiki.Adapter, cache *mjimport.NativeScanCache) ([]brokksessionwiki.Adapter, map[string]struct{}) {
	prepared := make([]brokksessionwiki.Adapter, 0, len(adapters))
	excluded := map[string]struct{}{}
	for _, adapter := range adapters {
		kind, ok := harnessForTool(adapter.Name())
		if !ok || (kind != core.HarnessKindCodex && kind != core.HarnessKindClaude) {
			prepared = append(prepared, adapter)
			continue
		}
		discovered := adapter.Discover()
		hadError := discovered.HadError
		selected := make([]string, 0, len(discovered.Files))
		for _, path := range discovered.Files {
			child, err := nativeIsChild(kind, path, cache)
			switch {
			case err != nil:
				hadError = true
				slog.Warn("could not classify a native session for SessionWiki",
					"tool", adapter.Name(), "path", path, "error", err.Error())
			case child:
				excluded[path] = struct{}{}
			default:
				selected = append(selected, path)
			}
		}
		prepared = append(prepared, &preparedFiles{
			adapter:    adapter,
			discovered: brokksessionwiki.Discovered{Files: selected, HadError: hadError},
		})
	}
	return prepared, excluded
}

// topLevelPrune is Rust's `prune`: excluded rows must be removed before
// reconciliation; otherwise the library archives them and leaves their
// transcripts searchable. Include archive-only copies so a later cache
// rebuild cannot bring a child back. It returns how many sessions it
// removed.
func topLevelPrune(conn *store.Connection, excluded map[string]struct{}, ownership *topLevelSnapshot) (int, error) {
	// Classification of existing rows and deletion share one SQLite snapshot.
	transaction, err := conn.Begin()
	if err != nil {
		return 0, err
	}
	defer transaction.Rollback()
	type indexedRow struct {
		id, path, kind, tool string
		nativeID             *string
	}
	rows, err := transaction.Query(
		`SELECT session_id, path, kind, tool, native_id FROM files
             UNION SELECT a.session_id, a.path, a.kind, a.tool, f.native_id FROM archive a LEFT JOIN files f ON f.session_id = a.session_id`)
	if err != nil {
		return 0, err
	}
	var indexed []indexedRow
	for rows.Next() {
		var row indexedRow
		if err := rows.Scan(&row.id, &row.path, &row.kind, &row.tool, &row.nativeID); err != nil {
			rows.Close()
			return 0, err
		}
		indexed = append(indexed, row)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	idSet := map[string]struct{}{}
	for _, row := range indexed {
		_, excludedPath := excluded[row.path]
		if excludedPath || ownership.ownsIndexedChild(row.id, row.path, row.tool, row.kind, row.nativeID) {
			idSet[row.id] = struct{}{}
		}
	}
	if len(idSet) == 0 {
		return 0, nil
	}
	for _, id := range slices.Sorted(maps.Keys(idSet)) {
		// FTS5 external-content tables need the old text before deleting it.
		if _, err := transaction.Exec(
			`INSERT INTO msgs(msgs, rowid, text)
             SELECT 'delete', id, text FROM messages WHERE session_id = ?1`, id); err != nil {
			return 0, fmt.Errorf("remove a child session from the full-text index: %w", err)
		}
		for _, table := range []string{"messages", "archive", "tags", "notes", "summaries", "files"} {
			if _, err := transaction.Exec(fmt.Sprintf("DELETE FROM %s WHERE session_id = ?1", table), id); err != nil {
				return 0, fmt.Errorf("remove child session %s from %s: %w", id, table, err)
			}
		}
	}
	if err := transaction.Commit(); err != nil {
		return 0, fmt.Errorf("commit top-level-only index cleanup: %w", err)
	}
	slog.Info("removed sub-agent sessions from SessionWiki", "sessions", len(idSet))
	return len(idSet), nil
}
