// Port of brokk-sessionwiki 0.34.30 src/index/shared_store.rs.
//
// Shared-store indexing. Filesystem aliases select an existing owner in short
// database transactions; enumeration and parsing never hold that lock.

package brokksessionwiki

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// SourceRevision is the key and change token used by an index sync.
type SourceRevision struct {
	Tool, Path  string
	Mtime, Size int64
}

// SourceCatalog records the source keys already enumerated by a sync.
// It forwards all adapter behavior and retains no transcript data.
type SourceCatalog struct {
	Adapter
	files    map[string]struct{}
	shared   []StoreKey
	isShared bool
}

func CaptureSources(adapter Adapter) *SourceCatalog { return &SourceCatalog{Adapter: adapter} }

// ParseKeyResuming preserves the wrapped adapter's optional cursor support.
func (c *SourceCatalog) ParseKeyResuming(key string, committed []byte) (*Session, []byte, error) {
	if resumable, ok := c.Adapter.(ResumableAdapter); ok {
		return resumable.ParseKeyResuming(key, committed)
	}
	session, err := c.Adapter.ParseKey(key)
	return session, nil, err
}

// NativeIDDefinitive preserves the wrapped adapter's read-failure result.
func (c *SourceCatalog) NativeIDDefinitive(key string) (string, bool, bool) {
	return NativeIDDefinitive(c.Adapter, key)
}

func (c *SourceCatalog) Store() *Store {
	result := c.Adapter.Store()
	c.isShared = result != nil
	if result != nil {
		c.shared = result.Keys
	}
	return result
}
func (c *SourceCatalog) Discover() Discovered {
	result := c.Adapter.Discover()
	c.files = make(map[string]struct{}, len(result.Files))
	for _, path := range result.Files {
		c.files[path] = struct{}{}
	}
	return result
}

// SourceSelection resolves the sync's keys through the same alias mapping as
// indexing. File rows need only a stat; selected stores need two inventories.
type SourceSelection struct {
	Files  map[SourceRevision]struct{}
	Stores []*SourceCatalog
}

func SelectSources(ctx context.Context, conn store.Queryer, catalogs []*SourceCatalog, candidates map[SourceRevision]struct{}) (SourceSelection, error) {
	selected := SourceSelection{Files: map[SourceRevision]struct{}{}}
	byPath := map[string][]SourceRevision{}
	for revision := range candidates {
		byPath[revision.Tool+"\x00"+revision.Path] = append(byPath[revision.Tool+"\x00"+revision.Path], revision)
	}
	for _, catalog := range catalogs {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			return SourceSelection{}, context.Canceled
		}
		if !catalog.isShared {
			for revision := range candidates {
				if ctx.Err() != nil || core.UpgradeIsDraining() {
					return SourceSelection{}, context.Canceled
				}
				if revision.Tool == catalog.Name() {
					if _, ok := catalog.files[revision.Path]; ok {
						selected.Files[revision] = struct{}{}
					}
				}
			}
			continue
		}
		// Resolve only stores of a tool with candidates; this reads index metadata,
		// not the source store or its contents.
		relevant := false
		for revision := range candidates {
			if revision.Tool == catalog.Name() {
				relevant = true
				break
			}
		}
		if !relevant {
			continue
		}
		aliases, err := newPathKeys(conn, catalog.Adapter)
		if err != nil {
			return SourceSelection{}, err
		}
		matched := false
		for _, entry := range catalog.shared {
			if ctx.Err() != nil || core.UpgradeIsDraining() {
				return SourceSelection{}, context.Canceled
			}
			path := entry.Key
			if aliases != nil {
				if old, ok := aliases.observe(path); ok {
					path = old.key
				}
			}
			for _, revision := range byPath[catalog.Name()+"\x00"+path] {
				if revision.Size == 0 && revision.Mtime == entry.Token {
					matched = true
				}
			}
			if matched {
				break
			}
		}
		if matched {
			selected.Stores = append(selected.Stores, catalog)
		}
	}
	return selected, nil
}

// SourceRevisions inventories selected shared stores using the sync's alias
// mapping. Callers compare the two inventories around their source reads.
func SourceRevisions(ctx context.Context, conn store.Queryer, catalogs []*SourceCatalog) (map[SourceRevision]struct{}, error) {
	result := map[SourceRevision]struct{}{}
	for _, catalog := range catalogs {
		if ctx.Err() != nil || core.UpgradeIsDraining() {
			return nil, context.Canceled
		}
		aliases, err := newPathKeys(conn, catalog.Adapter)
		if err != nil {
			return nil, err
		}
		shared := catalog.Adapter.Store()
		if shared == nil {
			continue
		}
		for _, entry := range shared.Keys {
			if ctx.Err() != nil || core.UpgradeIsDraining() {
				return nil, context.Canceled
			}
			path := entry.Key
			if aliases != nil {
				if old, ok := aliases.observe(path); ok {
					path = old.key
				}
			}
			result[SourceRevision{Tool: catalog.Name(), Path: path, Mtime: entry.Token}] = struct{}{}
		}
	}
	return result, nil
}

// sharedStoreOptions is Rust's shared_store `Options`.
type sharedStoreOptions struct {
	since      *int64
	outputMode ToolOutputMode
	progress   bool
}

// sharedKey is a session of a shared store waiting to be parsed.
type sharedKey struct {
	key   string
	token int64
}

// sharedStoreSync indexes adapter's shared store; ok is false when the
// adapter has none (Rust returns `None`) and the caller takes the
// file-per-session path. It returns how many sessions were newly archived.
func sharedStoreSync(
	conn *store.Connection,
	adapter Adapter,
	known map[string]rowState,
	options sharedStoreOptions,
	onProgress func(done int, total *int),
) (archived int, ok bool, err error) {
	// Snapshot before discovery, without a writer lock. This also resolves
	// filesystem roots once per store, rather than once per session.
	aliases, err := newPathKeys(conn, adapter)
	if err != nil {
		return 0, false, err
	}
	shared := adapter.Store()
	if shared == nil {
		return 0, false, nil
	}
	if aliases != nil {
		archived, err = syncAliased(conn, adapter, shared, aliases, known, options, onProgress)
	} else {
		archived, err = syncStore(conn, adapter, shared, known, options, onProgress)
	}
	return archived, true, err
}

func needsParse(adapter Adapter, key string, token int64, previous *rowState, since *int64) bool {
	if previous != nil && previous.mtime == token && previous.size == 0 {
		return false
	}
	if previous != nil && (previous.archived || previous.mtime < 0 || previous.size < 0) {
		return true
	}
	if since == nil {
		return true
	}
	activity := token
	if modified, ok := adapter.ModifiedAt(key); ok {
		activity = modified.Unix()
	}
	return activity >= *since
}

func warnIncomplete(tool string) {
	fmt.Fprintf(os.Stderr, "[%s] the store could not be read in full; skipping deletion reconciliation this run\n", tool)
}

func syncAliased(
	conn *store.Connection,
	adapter Adapter,
	shared *Store,
	aliases *pathKeys,
	known map[string]rowState,
	options sharedStoreOptions,
	onProgress func(done int, total *int),
) (int, error) {
	tool := adapter.Name()
	root, hasRoot := adapter.Root()
	storePresent := hasRoot && pathExists(root)
	type source struct {
		key   string
		token int64
		parse bool
	}
	sources := make([]source, 0, len(shared.Keys))
	total := 0
	for _, entry := range shared.Keys {
		var previous *rowState
		if row, found := aliases.observe(entry.Key); found {
			state := row.state
			previous = &state
		}
		parse := needsParse(adapter, entry.Key, entry.Token, previous, options.since)
		if parse {
			total++
		}
		sources = append(sources, source{entry.Key, entry.Token, parse})
	}
	onProgress(0, &total)
	attempted, failed := 0, 0
	for _, src := range sources {
		key, token := src.key, src.token
		var parsed *Session
		if src.parse {
			attempted++
			if options.progress {
				fmt.Fprintf(os.Stderr, "\r[%s] indexing %d/%d", tool, attempted, total)
			}
			session, err := ParseSessionKey(adapter, key)
			if err != nil {
				failed++
				fmt.Fprintf(os.Stderr, "\r[%s] failed to parse %s: %v\n", tool, key, err)
				onProgress(attempted, &total)
				continue
			}
			parsed = session
		}
		if err := claimAndIndex(conn, aliases, key, token, parsed, known, options); err != nil {
			return 0, err
		}
		if src.parse {
			onProgress(attempted, &total)
		}
	}
	if total > 0 {
		reportIndexed(tool, total, failed)
	}
	if shared.HadError {
		warnIncomplete(tool)
		return 0, nil
	}
	// Only rows unchanged since the pre-discovery snapshot can disappear. A
	// concurrent writer's new/updated rows survive an older inventory.
	tx, err := conn.BeginWith(store.TransactionImmediate)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	archived, err := aliases.reconcile(tx, storePresent)
	if err != nil {
		return 0, err
	}
	return archived, tx.Commit()
}

// claimAndIndex is one session's short writer transaction. Only database
// operations occur under the writer lock. A competing writer may have
// published a different path spelling while we parsed.
func claimAndIndex(
	conn *store.Connection,
	aliases *pathKeys,
	key string,
	token int64,
	parsed *Session,
	known map[string]rowState,
	options sharedStoreOptions,
) error {
	tx, err := conn.BeginWith(store.TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, hasCurrent, err := aliases.claim(tx, key)
	if err != nil {
		return err
	}
	if hasCurrent && current.state.mtime == token && current.state.size == 0 {
		if current.state.archived {
			if err := restoreUnchanged(tx, []string{current.key}); err != nil {
				return err
			}
		}
	} else if parsed != nil && (!hasCurrent || aliases.unchangedSinceSnapshot(key, current)) {
		indexedKey := key
		if hasCurrent {
			parsed.ID = current.sessionID
			parsed.Path = current.key
			indexedKey = current.key
		}
		if err := indexOne(tx, parsed, indexedKey, token, 0, options.outputMode, nil); err != nil {
			return err
		}
		known[indexedKey] = rowState{mtime: token}
	}
	return tx.Commit()
}

func syncStore(
	conn *store.Connection,
	adapter Adapter,
	shared *Store,
	known map[string]rowState,
	options sharedStoreOptions,
	onProgress func(done int, total *int),
) (int, error) {
	tool := adapter.Name()
	root, hasRoot := adapter.Root()
	storePresent := hasRoot && pathExists(root)
	seen := make([]string, 0, len(shared.Keys))
	var pending []sharedKey
	var restore []string
	for _, entry := range shared.Keys {
		var previous *rowState
		if row, found := known[entry.Key]; found {
			previous = &row
		}
		if previous != nil && *previous == (rowState{mtime: entry.Token, archived: true}) {
			restore = append(restore, entry.Key)
		} else if needsParse(adapter, entry.Key, entry.Token, previous, options.since) {
			pending = append(pending, sharedKey{entry.Key, entry.Token})
		}
		seen = append(seen, entry.Key)
	}
	if err := restoreUnchanged(conn, restore); err != nil {
		return 0, err
	}
	pendingTotal := len(pending)
	onProgress(0, &pendingTotal)
	archived := 0
	if shared.HadError {
		warnIncomplete(tool)
	} else {
		scope, hasScope := adapter.ReconcileScope()
		var scopePtr *string
		if hasScope {
			scopePtr = &scope
		}
		count, err := archiveOrPrune(conn, tool, seen, storePresent, scopePtr)
		if err != nil {
			return 0, err
		}
		archived = count
	}
	if len(pending) > 0 {
		if err := indexSharedPending(conn, adapter, pending, known, options, onProgress); err != nil {
			return 0, err
		}
	}
	return archived, nil
}

// indexSharedPending parses and indexes the changed sessions of a shared
// store in one transaction.
func indexSharedPending(
	conn *store.Connection,
	adapter Adapter,
	pending []sharedKey,
	known map[string]rowState,
	options sharedStoreOptions,
	onProgress func(done int, total *int),
) error {
	tool := adapter.Name()
	total := len(pending)
	failed := 0
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, item := range pending {
		if options.progress {
			fmt.Fprintf(os.Stderr, "\r[%s] indexing %d/%d", tool, i+1, total)
		}
		// The cursor is read inside the transaction that will write the rows
		// it describes: a cursor from a batch that rolled back was never
		// stored, so it cannot be handed back.
		committed, err := committedResume(tx, item.key)
		if err != nil {
			return err
		}
		session, resume, err := ParseSessionKeyResuming(adapter, item.key, committed)
		if err != nil {
			failed++
			fmt.Fprintf(os.Stderr, "\r[%s] failed to parse %s: %v\n", tool, item.key, err)
			done := i + 1
			onProgress(done, &total)
			continue
		}
		err = indexOne(tx, session, item.key, item.token, 0, options.outputMode, resume)
		if errors.Is(err, errKeptRowsMissing) {
			// The stored cursor disagrees with the stored rows. Index the
			// session in full, which stores a fresh cursor, rather than
			// failing this batch on every pass.
			slog.Warn("SessionWiki resume cursor disagrees with the index; parsing the session in full", "key", item.key, "error", err)
			session, resume, err = ParseSessionKeyResuming(adapter, item.key, nil)
			if err != nil {
				failed++
				fmt.Fprintf(os.Stderr, "\r[%s] failed to parse %s: %v\n", tool, item.key, err)
				done := i + 1
				onProgress(done, &total)
				continue
			}
			err = indexOne(tx, session, item.key, item.token, 0, options.outputMode, resume)
		}
		if err != nil {
			return err
		}
		known[item.key] = rowState{mtime: item.token}
		done := i + 1
		onProgress(done, &total)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	reportIndexed(tool, total, failed)
	return nil
}

// committedResume is the resume cursor stored with key's index rows, or nil
// when there is none or the key is not indexed.
func committedResume(conn store.Queryer, key string) ([]byte, error) {
	var cursor []byte
	err := conn.QueryRow("SELECT resume FROM files WHERE path = ?1", key).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return cursor, err
}
