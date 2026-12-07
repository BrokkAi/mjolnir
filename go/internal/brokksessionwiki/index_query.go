// Port of brokk-sessionwiki 0.34.30 src/index.rs (the query half: SessionRow,
// native_id_of, recent, search_with_roles, resolve, session_from_index).

package brokksessionwiki

import (
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// SessionRow is one indexed session as row queries return it.
type SessionRow struct {
	SessionID string
	Tool      string
	// Path is the native session file path (or store key). It is never
	// serialized as is; JSON carries only its NativeIDOf as `native_id`.
	Path    string
	Project string
	Title   string
	Started *string
	// LastActive is when the session last had a message; nil where it was
	// not read (and then left out of JSON).
	LastActive *string
	MsgCount   int64
	Kind       string
	Preview    *string
	Summary    *string
	// Tags is the comma-joined user tags, serialized as a string array.
	Tags     *string
	Archived bool
	Account  *string
}

// MarshalJSON writes the row as the crate's Serialize does: renamed fields,
// the path reduced to its native id, and tags as an array.
func (r SessionRow) MarshalJSON() ([]byte, error) {
	optional := func(value *string) any {
		if value == nil {
			return nil
		}
		return *value
	}
	var nativeID any
	if id, ok := NativeIDOf(r.Path); ok {
		nativeID = id
	}
	var tags any
	if r.Tags != nil {
		split := []any{}
		for _, tag := range strings.Split(*r.Tags, ",") {
			split = append(split, tag)
		}
		tags = split
	}
	object := jsonvalue.Object{
		{Key: "id", Value: r.SessionID},
		{Key: "tool", Value: r.Tool},
		{Key: "native_id", Value: nativeID},
		{Key: "project", Value: r.Project},
		{Key: "title", Value: r.Title},
		{Key: "started", Value: optional(r.Started)},
	}
	if r.LastActive != nil {
		object = append(object, jsonvalue.Member{Key: "last_active", Value: *r.LastActive})
	}
	object = append(object,
		jsonvalue.Member{Key: "msgs", Value: r.MsgCount},
		jsonvalue.Member{Key: "kind", Value: r.Kind},
		jsonvalue.Member{Key: "preview", Value: optional(r.Preview)},
		jsonvalue.Member{Key: "summary", Value: optional(r.Summary)},
		jsonvalue.Member{Key: "tags", Value: tags},
		jsonvalue.Member{Key: "archived", Value: r.Archived},
		jsonvalue.Member{Key: "account", Value: optional(r.Account)},
	)
	return jsonvalue.Marshal(object)
}

// NativeIDOf is the native session UUID in a session file's name: the first
// canonical 8-4-4-4-12 UUID in the file name, lowercased.
func NativeIDOf(path string) (string, bool) {
	panic("unported: brokk-sessionwiki src/index.rs native_id_of")
}

// Recent is the most recently active indexed sessions.
func Recent(conn store.Queryer, limit int, tool, project, tag *string, includeSubagents bool) ([]SessionRow, error) {
	panic("unported: brokk-sessionwiki src/index.rs recent")
}

// Hit is one session's best matching message for a search.
type Hit struct {
	Row     SessionRow
	Role    string
	Snippet string
}

// SearchWithRoles searches messages and returns each session's best matching
// hit. roles nil matches every role; a non-nil empty list matches nothing.
func SearchWithRoles(conn store.Queryer, query string, limit int, tool, project *string, roles *[]Role) ([]Hit, error) {
	panic("unported: brokk-sessionwiki src/index.rs search_with_roles")
}

// Resolve is the indexed sessions whose short id, or native id, starts with
// idPrefix.
func Resolve(conn store.Queryer, idPrefix string) ([]SessionRow, error) {
	panic("unported: brokk-sessionwiki src/index.rs resolve")
}

// SessionFromIndex reconstructs a session from its indexed copy.
func SessionFromIndex(conn store.Queryer, row *SessionRow) (*Session, error) {
	panic("unported: brokk-sessionwiki src/index.rs session_from_index")
}
