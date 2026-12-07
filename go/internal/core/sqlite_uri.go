// A Go-only helper: the Rust crates open SQLite files by path through
// rusqlite, and the Go SQLite driver (modernc.org/sqlite) takes a `file:` URI
// instead, with its options in the query.

package core

import (
	"fmt"
	"path/filepath"
	"strings"
)

// SQLiteFileURI is the `file:` URI naming the database file at path, with
// query (the driver's `mode=` and `_pragma=` options) appended after a `?`
// unless it is empty. Every byte of the path outside the URI's unreserved set
// is percent-encoded, so SQLite reads the path back whatever it holds and no
// character of it is taken for a query or a driver option.
//
// Every Go package that opens a SQLite file builds its URI here. Foreign keys
// are not enabled: Rust's bundled SQLite compiles with
// SQLITE_DEFAULT_FOREIGN_KEYS=1, so a caller that wants rusqlite's behaviour
// adds `_pragma=foreign_keys(1)` to its query.
func SQLiteFileURI(path string, query string) string {
	slashed := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" && !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	var uri strings.Builder
	uri.WriteString("file:")
	for i := 0; i < len(slashed); i++ {
		b := slashed[i]
		switch {
		case 'A' <= b && b <= 'Z', 'a' <= b && b <= 'z', '0' <= b && b <= '9',
			b == '-', b == '_', b == '.', b == '~', b == '/', b == ':':
			uri.WriteByte(b)
		default:
			fmt.Fprintf(&uri, "%%%02X", b)
		}
	}
	if query != "" {
		uri.WriteByte('?')
		uri.WriteString(query)
	}
	return uri.String()
}
