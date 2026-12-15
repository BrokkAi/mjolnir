// Port of brokk-sessionwiki 0.34.30 src/index/shared_store.rs.
//
// Shared-store indexing. Filesystem aliases select an existing owner in short
// database transactions; enumeration and parsing never hold that lock.

package brokksessionwiki

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// sharedStoreOptions is Rust's shared_store `Options`.
type sharedStoreOptions struct {
	since      *int64
	outputMode ToolOutputMode
	progress   bool
	moveIDs    map[string]struct{}
}

// sharedKey is a session of a shared store waiting to be parsed.
type sharedKey struct {
	key   string
	token int64
	old   existingKey
}

// sharedStoreSync indexes adapter's shared store; ok is false when the
// adapter has none (Rust returns `None`) and the caller takes the
// file-per-session path. It returns how many sessions were newly archived.
func sharedStoreSync(
	conn *store.Connection,
	adapter Adapter,
	known map[string]existingKey,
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

func syncForced(adapter Adapter) bool {
	forced, ok := adapter.(interface{ ForceSync() bool })
	return ok && forced.ForceSync()
}

func needsParse(conn store.Queryer, adapter Adapter, key string, token int64, previous *existingKey, since *int64) (bool, error) {
	if syncForced(adapter) {
		return true, nil
	}
	if previous != nil && previous.state.mtime == token && previous.state.size == 0 {
		if previous.state.archived {
			current, err := archivedMjToolActionsWitnessCurrent(conn, previous.key)
			return !current, err
		}
		current, err := liveMjToolActionsWitnessCurrent(conn, previous.key)
		return !current, err
	}
	// Once indexed, a changed source must refresh even if its activity is
	// older than the initial-discovery cutoff.
	if previous != nil || since == nil {
		return true, nil
	}
	activity := token
	if modified, ok := adapter.ModifiedAt(key); ok {
		activity = modified.Unix()
	}
	return activity >= *since, nil
}

func warnIncomplete(tool string) {
	fmt.Fprintf(os.Stderr, "[%s] the store could not be read in full; skipping deletion reconciliation this run\n", tool)
}

func syncAliased(
	conn *store.Connection,
	adapter Adapter,
	shared *Store,
	aliases *pathKeys,
	known map[string]existingKey,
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
		old   existingKey
	}
	sources := make([]source, 0, len(shared.Keys))
	total := 0
	for _, entry := range shared.Keys {
		var previous *existingKey
		if row, found := aliases.observe(entry.Key); found {
			previous = &row
		}
		var old existingKey
		if previous != nil {
			old = known[previous.key]
			if err := setRefreshFailure(conn, old, entry.Token, 0, false); err != nil {
				return 0, err
			}
		}
		parse, err := needsParse(conn, adapter, entry.Key, entry.Token, previous, options.since)
		if err != nil {
			return 0, err
		}
		if parse {
			total++
		}
		sources = append(sources, source{entry.Key, entry.Token, parse, old})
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
				if err := setRefreshFailure(conn, src.old, token, 0, true); err != nil {
					return 0, err
				}
				fmt.Fprintf(os.Stderr, "\r[%s] failed to parse %s: %v\n", tool, key, err)
				onProgress(attempted, &total)
				continue
			}
			parsed = session
		}
		if err := claimAndIndex(conn, adapter, aliases, key, token, parsed, known, options); err != nil {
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
		if err := markUnobserved(conn, adapter, known, aliases.unobserved); err != nil {
			return 0, err
		}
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
	adapter Adapter,
	aliases *pathKeys,
	key string,
	token int64,
	parsed *Session,
	known map[string]existingKey,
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
			witnessCurrent, err := archivedMjToolActionsWitnessCurrent(tx, current.key)
			if err != nil {
				return err
			}
			if witnessCurrent && !syncForced(adapter) {
				if err := restoreUnchanged(tx, []string{current.key}); err != nil {
					return err
				}
			} else if parsed != nil {
				parsed.ID = current.sessionID
				parsed.Path = current.key
				if _, err := indexParsed(tx, parsed, current.key, token, 0, options.outputMode, nil, known); err != nil {
					return err
				}
			}
		} else if parsed != nil {
			witnessCurrent, err := liveMjToolActionsWitnessCurrent(tx, current.key)
			if err != nil {
				return err
			}
			if syncForced(adapter) || !witnessCurrent {
				parsed.ID = current.sessionID
				parsed.Path = current.key
				if _, err := indexParsed(tx, parsed, current.key, token, 0, options.outputMode, nil, known); err != nil {
					return err
				}
			}
		}
	} else if parsed != nil && (!hasCurrent || aliases.unchangedSinceSnapshot(key, current)) {
		indexedKey := key
		if hasCurrent {
			parsed.ID = current.sessionID
			parsed.Path = current.key
			indexedKey = current.key
		}
		indexed, err := indexParsed(tx, parsed, indexedKey, token, 0, options.outputMode, nil, known)
		if err != nil {
			return err
		}
		if indexed {
			row, err := readKnownKey(tx, indexedKey)
			if err != nil {
				return err
			}
			known[indexedKey] = row
		}
	}
	return tx.Commit()
}

func syncStore(
	conn *store.Connection,
	adapter Adapter,
	shared *Store,
	known map[string]existingKey,
	options sharedStoreOptions,
	onProgress func(done int, total *int),
) (int, error) {
	root, hasRoot := adapter.Root()
	storePresent := hasRoot && pathExists(root)
	seen := make([]string, 0, len(shared.Keys))
	var pending []sharedKey
	var restore []string
	for _, entry := range shared.Keys {
		var previous *existingKey
		if row, found := known[entry.Key]; found {
			if err := setRefreshFailure(conn, row, entry.Token, 0, false); err != nil {
				return 0, err
			}
			previous = &row
		}
		parse, err := needsParse(conn, adapter, entry.Key, entry.Token, previous, options.since)
		if err != nil {
			return 0, err
		}
		if !parse && previous == nil {
			parse, err = retryCodexMove(conn, adapter, entry.Key, options.moveIDs)
			if err != nil {
				return 0, err
			}
		}
		if parse {
			var old existingKey
			if previous != nil {
				old = *previous
			}
			pending = append(pending, sharedKey{entry.Key, entry.Token, old})
		} else if previous != nil && previous.state.archived {
			restore = append(restore, entry.Key)
		}
		seen = append(seen, entry.Key)
	}
	if err := restoreUnchanged(conn, restore); err != nil {
		return 0, err
	}
	pendingTotal := len(pending)
	onProgress(0, &pendingTotal)
	archived, err := reconcileDiscovery(conn, adapter, known, seen, shared.HadError, storePresent)
	if err != nil {
		return 0, err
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
	known map[string]existingKey,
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
		witnessCurrent, err := liveMjToolActionsWitnessCurrent(tx, item.key)
		if err != nil {
			return err
		}
		if !witnessCurrent {
			committed = nil
		}
		session, resume, err := ParseSessionKeyResuming(adapter, item.key, committed)
		if err != nil {
			failed++
			if err := recordParseFailure(tx, tool, item.key, item.old, item.token, 0, known); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "\r[%s] failed to parse %s: %v\n", tool, item.key, err)
			done := i + 1
			onProgress(done, &total)
			continue
		}
		indexed, err := indexParsed(tx, session, item.key, item.token, 0, options.outputMode, resume, known)
		if errors.Is(err, errKeptRowsMissing) {
			// The stored cursor disagrees with the stored rows. Index the
			// session in full, which stores a fresh cursor, rather than
			// failing this batch on every pass.
			slog.Warn("SessionWiki resume cursor disagrees with the index; parsing the session in full", "key", item.key, "error", err)
			session, resume, err = ParseSessionKeyResuming(adapter, item.key, nil)
			if err != nil {
				failed++
				if err := recordParseFailure(tx, tool, item.key, item.old, item.token, 0, known); err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "\r[%s] failed to parse %s: %v\n", tool, item.key, err)
				done := i + 1
				onProgress(done, &total)
				continue
			}
			indexed, err = indexParsed(tx, session, item.key, item.token, 0, options.outputMode, resume, known)
		}
		if err != nil {
			return err
		}
		if indexed {
			row, err := readKnownKey(tx, item.key)
			if err != nil {
				return err
			}
			known[item.key] = row
		}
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
