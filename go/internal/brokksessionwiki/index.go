// Port of brokk-sessionwiki 0.34.30 src/index.rs.

package brokksessionwiki

import (
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// SchemaVersion versions the disposable cache (`user_version`): older
// versions rebuild except v9 to v10, which removes provenance tables in
// place. Rebuilds affect the derived tables (files/messages/msgs). The
// durable tables (summaries, tags, notes, archive) are versioned separately
// and survive every upgrade. 10: file provenance (touched, edits) removed.
const SchemaVersion int64 = 10

// ToolOutputMode is whether full tool results are retained in the index and
// archive.
type ToolOutputMode string

const (
	// ToolOutputModeFull retains bounded, redacted tool output separately
	// from searchable text.
	ToolOutputModeFull ToolOutputMode = "full"
	// ToolOutputModeSummary keeps compact tool summary lines. Failed calls
	// include the first output line in their summary.
	ToolOutputModeSummary ToolOutputMode = "summary"
)

// AsStr is the mode's stored name.
func (m ToolOutputMode) AsStr() string { return string(m) }

// DBPath is the index path, creating its directory (and migrating a legacy
// one) when needed: $SESSIONWIKI_DATA/index.db, or index.db in the
// platform data directory's `sessionwiki`.
func DBPath() (string, error) {
	panic("unported: brokk-sessionwiki src/index.rs db_path")
}

// ExistingDBPath is the index path if the file already exists, without the
// directory creation or legacy migration DBPath performs.
func ExistingDBPath() (string, bool) {
	panic("unported: brokk-sessionwiki src/index.rs existing_db_path")
}

// Open opens the index for writing, creating or rebuilding its cache as
// needed.
func Open() (*store.Connection, error) {
	panic("unported: brokk-sessionwiki src/index.rs open")
}

// OpenReadonly opens an existing index read-only; it never creates the
// schema, migrates, or writes durable data.
func OpenReadonly() (*store.Connection, error) {
	panic("unported: brokk-sessionwiki src/index.rs open_readonly")
}

// ReadToolOutputMode is Rust's `tool_output_mode` (renamed because Go cannot
// give the function and the ToolOutputMode type one name): the index's
// retention mode, `summary` when the index has no explicit choice.
func ReadToolOutputMode(conn store.Queryer) (ToolOutputMode, error) {
	panic("unported: brokk-sessionwiki src/index.rs tool_output_mode")
}

// TokenizerSpec is the FTS5 tokenizer the index's `msgs` table uses, the
// default when the index records none.
func TokenizerSpec(conn store.Queryer) (string, error) {
	panic("unported: brokk-sessionwiki src/index.rs tokenizer_spec")
}

// SetTokenizerSpec stores a tokenizer choice and rebuilds only the FTS
// index. Session files are not parsed; the external-content table rebuilds
// from `messages` in SQLite. It returns whether the setting changed.
func SetTokenizerSpec(conn store.Queryer, spec string) (bool, error) {
	panic("unported: brokk-sessionwiki src/index.rs set_tokenizer_spec")
}

// SetToolOutputMode changes tool-output retention for this index; false when
// it already had that mode.
func SetToolOutputMode(conn *store.Connection, mode ToolOutputMode) (bool, error) {
	panic("unported: brokk-sessionwiki src/index.rs set_tool_output_mode")
}
