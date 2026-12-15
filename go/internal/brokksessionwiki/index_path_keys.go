// Port of brokk-sessionwiki 0.34.30 src/index/path_keys.rs.
//
// Store-root aliases coordinate filesystem identities without keeping a
// database writer lock while walking or parsing native histories.

package brokksessionwiki

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// rowState is the (mtime, size, archived) triple the indexer remembers for a
// stored path: Rust's `(i64, i64, bool)`.
type rowState struct {
	mtime    int64
	size     int64
	archived bool
}

// existingKey is one `files` row as the alias logic reads it: Rust's
// `ExistingKey`. It compares by value, as the derived PartialEq does.
type existingKey struct {
	key           string
	sessionID     string
	tool          string
	state         rowState
	rowid         int64
	refreshFailed bool
}

// readExistingKey scans `path, session_id, mtime, size, archived_at IS NOT
// NULL, rowid`.
func readExistingKey(row interface{ Scan(...any) error }) (existingKey, error) {
	var found existingKey
	err := row.Scan(&found.key, &found.sessionID, &found.state.mtime, &found.state.size, &found.state.archived, &found.rowid)
	return found, err
}

type pathSnapshot struct {
	row      existingKey
	identity string
}

// pathKeys is Rust's `PathKeys`: the physical identity of every key under a
// store root that may be spelled through several aliases.
type pathKeys struct {
	depth       int
	root        string
	tool        string
	registryKey string
	// roots maps a root spelling to its canonical location; nil when it cannot
	// be canonicalized.
	roots             map[string]*string
	aliases           map[string]struct{}
	invalidRegistered map[string]struct{}
	initial           map[string]existingKey
	snapshots         map[string]pathSnapshot
	seen              map[string]struct{}
	relative          map[string]string
}

// pathMapKey is the identity of a Path as a map key: PathBuf hashes and
// compares by components, so `/a//b/` and `/a/b` are one key.
func pathMapKey(path string) string {
	return strings.Join(rustComponents(path), "\x00")
}

// newPathKeys captures row versions before discovery. Reconciliation never
// removes a row another writer inserted or updated after this snapshot. It
// returns nil when the adapter does not opt into alias-aware indexing.
func newPathKeys(conn store.Queryer, adapter Adapter) (*pathKeys, error) {
	depth, ok := adapter.PathKeyDepth()
	if !ok || depth <= 0 {
		return nil, nil
	}
	rawRoot, ok := adapter.Root()
	if !ok {
		return nil, nil
	}
	root, err := CanonicalizeAsRecorded(rawRoot)
	if err != nil {
		return nil, nil
	}
	keys := &pathKeys{
		depth:             depth,
		root:              root,
		tool:              adapter.Name(),
		registryKey:       "path-roots:" + adapter.Name() + ":" + root,
		roots:             map[string]*string{},
		aliases:           map[string]struct{}{},
		invalidRegistered: map[string]struct{}{},
		initial:           map[string]existingKey{},
		snapshots:         map[string]pathSnapshot{},
		seen:              map[string]struct{}{},
		relative:          map[string]string{},
	}
	keys.includeRoot(rawRoot)
	keys.includeRoot(keys.root)
	if scope, ok := adapter.ReconcileScope(); ok {
		keys.includeRoot(scope)
	}
	registered, err := keys.registered(conn)
	if err != nil {
		return nil, err
	}
	for _, alias := range registered {
		if !keys.includeRoot(alias) {
			keys.invalidRegistered[alias] = struct{}{}
		}
	}
	rows, err := pathKeyRows(conn, keys.tool)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if identity, _, ok := keys.identity(row.key); ok {
			// Rows are ordered by path, independently of INSERT OR REPLACE.
			if _, present := keys.initial[pathMapKey(identity)]; !present {
				keys.initial[pathMapKey(identity)] = row
			}
			keys.snapshots[row.key] = pathSnapshot{row: row, identity: identity}
		}
	}
	return keys, nil
}

func pathKeyRows(conn store.Queryer, tool string) ([]existingKey, error) {
	rows, err := conn.Query(
		`SELECT path, session_id, mtime, size, archived_at IS NOT NULL, rowid
         FROM files WHERE tool = ?1 ORDER BY path`, tool)
	if err != nil {
		return nil, err
	}
	var found []existingKey
	for rows.Next() {
		row, err := readExistingKey(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		found = append(found, row)
	}
	return found, errors.Join(rows.Err(), rows.Close())
}

// registered is the sorted set of root spellings recorded for this store. A
// value that is not a JSON array of strings reads as empty.
func (k *pathKeys) registered(conn store.Queryer) ([]string, error) {
	var value string
	err := conn.QueryRow("SELECT value FROM meta WHERE key=?1", k.registryKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parsed, err := jsonvalue.Parse([]byte(value))
	if err != nil {
		return nil, nil
	}
	array, ok := parsed.([]any)
	if !ok {
		return nil, nil
	}
	set := map[string]struct{}{}
	for _, item := range array {
		text, ok := item.(string)
		if !ok {
			return nil, nil
		}
		set[text] = struct{}{}
	}
	return sortedKeys(set), nil
}

// sortedKeys is a BTreeSet<String>'s iteration order: byte order.
func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// includeRoot records root as an alias of the store root and reports whether
// it is one: an absolute path that canonicalizes to the store root.
func (k *pathKeys) includeRoot(root string) bool {
	if !isAbsolutePath(root) {
		return false
	}
	physical, known := k.roots[pathMapKey(root)]
	if !known {
		if canonical, err := CanonicalizeAsRecorded(root); err == nil {
			physical = &canonical
		}
		k.roots[pathMapKey(root)] = physical
	}
	if physical != nil && rustPathsEqual(*physical, k.root) {
		k.aliases[root] = struct{}{}
		return true
	}
	return false
}

// isAbsolutePath is Path::is_absolute.
func isAbsolutePath(path string) bool { return filepath.IsAbs(path) }

// identity is the canonical location of key under the store root, and its
// path relative to the root, or false when key is not under a known alias.
func (k *pathKeys) identity(key string) (string, string, bool) {
	root, ok := pathAncestor(key, k.depth)
	if !ok || !k.includeRoot(root) {
		return "", "", false
	}
	relative, ok := stripPathPrefix(key, root)
	if !ok {
		return "", "", false
	}
	return rustJoinPath(k.root, relative), relative, true
}

// pathAncestor is `path.ancestors().nth(n)`.
func pathAncestor(path string, n int) (string, bool) {
	current := path
	for i := 0; i < n; i++ {
		parent, ok := rustParentPath(current)
		if !ok {
			return "", false
		}
		current = parent
	}
	return current, true
}

// stripPathPrefix is `path.strip_prefix(prefix)`: the remaining components
// joined by the separator.
func stripPathPrefix(path, prefix string) (string, bool) {
	components, base := rustComponents(path), rustComponents(prefix)
	if len(base) > len(components) || !slices.Equal(components[:len(base)], base) {
		return "", false
	}
	return strings.Join(components[len(base):], string(os.PathSeparator)), true
}

// observe records that discovery listed key and returns the row the store
// held for its identity before discovery.
func (k *pathKeys) observe(key string) (existingKey, bool) {
	identity, relative, ok := k.identity(key)
	if !ok {
		return existingKey{}, false
	}
	k.seen[pathMapKey(identity)] = struct{}{}
	k.relative[key] = relative
	row, found := k.initial[pathMapKey(identity)]
	return row, found
}

// claim: a short writer transaction merges root spellings, then uses indexed
// path lookups to find the current owner. Concurrent writers register their
// root before inserting, so the second writer sees the first ID. No
// filesystem access or source parsing occurs in this method.
func (k *pathKeys) claim(conn store.Queryer, key string) (existingKey, bool, error) {
	relative, ok := k.relative[key]
	if !ok {
		return existingKey{}, false, nil
	}
	registered, err := k.registered(conn)
	if err != nil {
		return existingKey{}, false, err
	}
	roots := map[string]struct{}{}
	for _, root := range registered {
		if _, invalid := k.invalidRegistered[root]; !invalid {
			roots[root] = struct{}{}
		}
	}
	for alias := range k.aliases {
		roots[alias] = struct{}{}
	}
	sorted := sortedKeys(roots)
	items := make([]any, len(sorted))
	for i, root := range sorted {
		items[i] = root
	}
	encoded, err := jsonvalue.Marshal(items)
	if err != nil {
		return existingKey{}, false, err
	}
	if _, err := conn.Exec(
		`INSERT INTO meta(key,value) VALUES(?1,?2)
         ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE value<>excluded.value`,
		k.registryKey, string(encoded)); err != nil {
		return existingKey{}, false, err
	}
	candidates := map[string]struct{}{}
	for _, root := range sorted {
		candidates[rustJoinPath(root, relative)] = struct{}{}
	}
	statement, err := conn.Prepare(
		`SELECT path, session_id, mtime, size, archived_at IS NOT NULL, rowid
         FROM files WHERE path=?1 AND tool=?2`)
	if err != nil {
		return existingKey{}, false, err
	}
	defer statement.Close()
	for _, candidate := range sortedKeys(candidates) {
		row, err := readExistingKey(statement.QueryRow(candidate, k.tool))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return existingKey{}, false, err
		}
		return row, true, nil
	}
	return existingKey{}, false, nil
}

// unchangedSinceSnapshot: do not overwrite content published by another
// writer while we parsed. Archive-marker-only changes do not change rowid or
// content metadata.
func (k *pathKeys) unchangedSinceSnapshot(key string, current existingKey) bool {
	relative, ok := k.relative[key]
	if !ok {
		return false
	}
	old, found := k.initial[pathMapKey(rustJoinPath(k.root, relative))]
	return found &&
		old.key == current.key &&
		old.sessionID == current.sessionID &&
		old.rowid == current.rowid &&
		old.state.mtime == current.state.mtime &&
		old.state.size == current.state.size
}

func (k *pathKeys) unobserved(key string) bool {
	snapshot, known := k.snapshots[key]
	_, seen := k.seen[pathMapKey(snapshot.identity)]
	return known && !seen
}

// reconcile archives or prunes the rows unchanged since the snapshot whose
// identity discovery no longer lists.
func (k *pathKeys) reconcile(conn store.Queryer, storePresent bool) (int, error) {
	current, err := pathKeyRows(conn, k.tool)
	if err != nil {
		return 0, err
	}
	var protected []string
	for _, row := range current {
		snapshot, known := k.snapshots[row.key]
		missing := known && snapshot.row == row && k.unobserved(row.key)
		if !missing {
			protected = append(protected, row.key)
		}
	}
	return archiveOrPrune(conn, k.tool, protected, storePresent, nil)
}
