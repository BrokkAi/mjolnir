// Port of mj-sessionwiki/src/sessionwiki/top_level.rs.
//
// Select native parents before handing discovered files to SessionWiki.

package sessionwiki

import (
	"cmp"
	"fmt"
	"maps"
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
	childSessionIDs map[string]struct{}
	childNativeIDs  map[string]struct{}
	// topLevelSessionIDs is the top-level sessions Mjolnir records, whether
	// or not they are indexed.
	topLevelSessionIDs map[string]struct{}
	// childPointers is every sub-agent keyed by its Mjolnir id and
	// lowercased native id, so a query for a child can say where its report
	// lives instead of "absent".
	childPointers map[string]childPointer
	// nativeToSession is the lowercased native id of each top-level session
	// to its Mjolnir id. A Mjolnir row's indexed path is synthetic, so its
	// native UUID resolves here and nowhere else.
	nativeToSession map[string]string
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

	// One owner per native id, lowercased. Ownership is the session that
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
	loggedOwners := map[string]loggedOwner{}
	for _, sessionID := range slices.Sorted(maps.Keys(logged)) {
		if !state.Sessions.ContainsKey(sessionID) {
			continue
		}
		conversations := logged[sessionID]
		for _, key := range slices.SortedFunc(maps.Keys(conversations), func(left, right store.NativeConversationKey) int {
			return cmp.Or(strings.Compare(string(left.Harness), string(right.Harness)), strings.Compare(left.NativeSessionID, right.NativeSessionID))
		}) {
			nativeSessionID := core.ASCIILowercase(key.NativeSessionID)
			releasedSeq := conversations[key]
			if existing, held := loggedOwners[nativeSessionID]; !held || releasedSeq > existing.releasedSeq {
				loggedOwners[nativeSessionID] = loggedOwner{releasedSeq, sessionID}
			}
		}
	}
	current := map[string]string{}
	for sessionID, record := range state.Sessions.All() {
		if record.NativeSessionID == nil {
			continue
		}
		nativeSessionID := core.ASCIILowercase(*record.NativeSessionID)
		if holder, held := current[nativeSessionID]; !held || sessionID < holder {
			current[nativeSessionID] = sessionID
		}
	}
	owners := map[string]string{}
	for nativeSessionID, owner := range loggedOwners {
		owners[nativeSessionID] = owner.sessionID
	}
	for nativeSessionID, sessionID := range current {
		owners[nativeSessionID] = sessionID
	}

	childNativeIDs := map[string]struct{}{}
	childPointers := map[string]childPointer{}
	nativeToSession := map[string]string{}
	for nativeSessionID, owner := range owners {
		if _, child := childSessionIDs[owner]; child {
			childNativeIDs[nativeSessionID] = struct{}{}
			if metadata, ok := state.Subagents.Get(owner); ok {
				childPointers[nativeSessionID] = childPointer{childSessionID: owner, parentSessionID: metadata.ParentSessionID}
			}
		} else if _, topLevel := topLevelSessionIDs[owner]; topLevel {
			nativeToSession[nativeSessionID] = owner
		}
	}
	// A sub-agent relation is also found by the child's Mjolnir id.
	for id, metadata := range state.Subagents.All() {
		childPointers[id] = childPointer{childSessionID: id, parentSessionID: metadata.ParentSessionID}
	}
	return topLevelSnapshot{
		childSessionIDs:    childSessionIDs,
		childNativeIDs:     childNativeIDs,
		topLevelSessionIDs: topLevelSessionIDs,
		childPointers:      childPointers,
		nativeToSession:    nativeToSession,
	}
}

// ownsIndexedChild: SessionWiki derives its key from the full path, while
// Mjolnir tracks native IDs. Match the native ID so standalone sync cannot
// expose a child transcript under another tool's partition.
func (s *topLevelSnapshot) ownsIndexedChild(sessionID, path, tool, kind string) bool {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs Snapshot::owns_indexed_child")
}

func (s *topLevelSnapshot) ownsSession(sessionID string) bool {
	_, ok := s.childSessionIDs[sessionID]
	return ok
}

// childPointer is the child idOrPrefix names: an exact Mjolnir or native
// id first, then a prefix that only one child shares.
func (s *topLevelSnapshot) childPointer(idOrPrefix string) (*childPointer, bool) {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs Snapshot::child_pointer")
}

func (s *topLevelSnapshot) exactChildPointer(id string) (*childPointer, bool) {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs Snapshot::exact_child_pointer")
}

// resolveNativeSessionID is the Mjolnir id of the top-level session whose
// native id is idOrPrefix (or, for a dashed UUID prefix, uniquely starts
// with it). A bare hex prefix is never read as a native id: it may be a
// prefix of a Mjolnir id.
func (s *topLevelSnapshot) resolveNativeSessionID(idOrPrefix string) (string, bool) {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs Snapshot::resolve_native_session_id")
}

func (s *topLevelSnapshot) exactNativeSessionID(id string) (string, bool) {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs Snapshot::exact_native_session_id")
}

// nativeSessionIDs is the Mjolnir ids of the top-level sessions whose native
// id is id or, for a dashed UUID prefix, starts with it.
func (s *topLevelSnapshot) nativeSessionIDs(id string) []string {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs Snapshot::native_session_ids")
}

// knownTopLevel is the top-level session Mjolnir records under idOrPrefix
// or a prefix only it has, whether or not SessionWiki has indexed it yet.
func (s *topLevelSnapshot) knownTopLevel(idOrPrefix string) (string, bool) {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs Snapshot::known_top_level")
}

// currentSnapshot loads the ownership snapshot used to classify rows a
// standalone SessionWiki sync may have discovered independently.
func currentSnapshot() (topLevelSnapshot, error) {
	state, err := store.LoadState()
	if err != nil {
		return topLevelSnapshot{}, fmt.Errorf("load session ownership for SessionWiki: %w", err)
	}
	logged, err := store.SessionNativeConversations()
	if err != nil {
		return topLevelSnapshot{}, fmt.Errorf("load the native conversation log for SessionWiki: %w", err)
	}
	return topLevelSnapshotFromState(&state, logged), nil
}

// nativeIsChild reports whether a native Claude or Codex transcript is a
// child, using the same bounded summary parser and cache as sync-side
// discovery.
func nativeIsChild(kind core.HarnessKind, path string, cache *mjimport.NativeScanCache) (bool, error) {
	eligible, err := cache.IndexEligible(kind, path)
	if err != nil {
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
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs is_child")
}

// queryVisibility is one query's view of which indexed rows are visible. A
// row whose source cannot be classified (a moved or deleted native file) is
// hidden for this query with a notice; unlike isChild callers that prune, a
// read must never fail wholesale because one row is unreadable. Each session
// is classified at most once per query.
type queryVisibility struct {
	ownership *topLevelSnapshot
	cache     *mjimport.NativeScanCache
	hidden    map[string]bool
	notices   []string
}

func newQueryVisibility(ownership *topLevelSnapshot, cache *mjimport.NativeScanCache) *queryVisibility {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs QueryVisibility::new")
}

func (v *queryVisibility) ownershipSnapshot() *topLevelSnapshot {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs QueryVisibility::ownership")
}

// isChildLenient is whether the query must leave row out: it is a child, or
// it could not be classified (reported once as a notice and at WARN).
func (v *queryVisibility) isChildLenient(row *brokksessionwiki.SessionRow) bool {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs QueryVisibility::is_child_lenient")
}

// notice reports something the answer could not say on its own. Repeats
// collapse.
func (v *queryVisibility) notice(notice string) {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs QueryVisibility::notice")
}

func (v *queryVisibility) takeNotices() []string {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs QueryVisibility::take_notices")
}

func (p *preparedFiles) NativeID(key string) (string, bool) { return p.adapter.NativeID(key) }
func (p *preparedFiles) Name() string                       { return p.adapter.Name() }
func (p *preparedFiles) Root() (string, bool)               { return p.adapter.Root() }
func (p *preparedFiles) ReconcileScope() (string, bool)     { return p.adapter.ReconcileScope() }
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
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs prepare")
}

// topLevelPrune is Rust's `prune`: excluded rows must be removed before
// reconciliation; otherwise the library archives them and leaves their
// transcripts searchable. Include archive-only copies so a later cache
// rebuild cannot bring a child back. It returns how many sessions it
// removed.
func topLevelPrune(conn *store.Connection, excluded map[string]struct{}, ownership *topLevelSnapshot) (int, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/top_level.rs prune")
}
