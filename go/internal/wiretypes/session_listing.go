package wiretypes

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SessionListing is the entries at a path on a session's target.
type SessionListing struct {
	// Path is the path on the target after symlinks were resolved.
	Path string `json:"path"`
	// Entries are a directory's entries in the requested order, or the one file the
	// path names.
	Entries []ListedEntry `json:"entries"`
	// Total counts entries before slicing and is absent for plain listings.
	Total *uint64 `json:"total,omitempty"`
}

func (l SessionListing) MarshalJSON() ([]byte, error) { return core.SerdeJSON(l) }

// MarshalJSONTo writes nil Entries as [], as serde writes an empty Vec.
func (l SessionListing) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain SessionListing
	value := plain(l)
	if value.Entries == nil {
		value.Entries = []ListedEntry{}
	}
	return core.SerdeEncode(enc, value)
}

func (l *SessionListing) UnmarshalJSON(data []byte) error {
	type plain SessionListing
	return FeedDecodeStruct(data, (*plain)(l), false, "path", "entries")
}

type ListedEntry struct {
	// Name is the entry's name as text: U+FFFD stands for a byte that is not
	// UTF-8, so it is for reading, not for opening the entry.
	Name string `json:"name"`
	// EncodedPath is the entry's whole path as core.EncodePath writes it,
	// present when that path is not valid UTF-8.
	EncodedPath string     `json:"encoded_path,omitempty"`
	Kind        ListedKind `json:"kind"`
	// Size is the entry's own size in bytes; a symlink's is the length of
	// its target.
	Size uint64 `json:"size"`
	// Modified is the last modification, as RFC 3339 in UTC, when the target
	// records one.
	Modified *string `json:"modified"`
	// Target is where a symlink points. Links are listed, never followed.
	Target *string `json:"target,omitempty"`
}

func (e *ListedEntry) UnmarshalJSON(data []byte) error {
	type plain ListedEntry
	return FeedDecodeStruct(data, (*plain)(e), false, "name", "kind", "size")
}

type ListedKind string

const (
	ListedKindFile      ListedKind = "file"
	ListedKindDirectory ListedKind = "directory"
	ListedKindSymlink   ListedKind = "symlink"
	// ListedKindOther: a socket, FIFO or device.
	ListedKindOther ListedKind = "other"
)

func (k *ListedKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch ListedKind(text) {
	case ListedKindFile, ListedKindDirectory, ListedKindSymlink, ListedKindOther:
		*k = ListedKind(text)
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected one of `file`, `directory`, `symlink`, `other`", text)
}
