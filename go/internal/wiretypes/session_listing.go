package wiretypes

import (
	"encoding/json"
	"fmt"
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

// MarshalJSON writes nil Entries as [], as serde writes an empty Vec.
func (l SessionListing) MarshalJSON() ([]byte, error) {
	type plain SessionListing
	value := plain(l)
	if value.Entries == nil {
		value.Entries = []ListedEntry{}
	}
	return FeedMarshalJSON(value)
}

func (l *SessionListing) UnmarshalJSON(data []byte) error {
	type plain SessionListing
	return FeedDecodeStruct(data, (*plain)(l), false, "path", "entries")
}

type ListedEntry struct {
	Name string     `json:"name"`
	Kind ListedKind `json:"kind"`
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
