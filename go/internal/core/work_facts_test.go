// Tests for mj-core/src/work_facts.rs. Rust has none of its own; the golden
// mailbox test renders a head commit, and these pin the wire form the comment
// on HeadCommit.legacy_subject promises.

package core

import (
	"encoding/json"
	"strings"
	"testing"
)

// Not a Rust test: old relay events hash the head commit's subject exactly as
// they wrote it, so an old value must survive a read and a write unchanged,
// and a head commit observed now carries only the unavailable marker.
func TestHeadCommitKeepsAnOldSubjectAndNeverCollectsANewOne(t *testing.T) {
	const old = `{"sha":"abc","subject":{"status":"known","value":"Fix parser"}}`
	var decoded HeadCommit
	if err := json.Unmarshal([]byte(old), &decoded); err != nil {
		t.Fatal(err)
	}
	encoded, err := relayMarshalJSON(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != old {
		t.Fatalf("rewrote an old head commit as %s", encoded)
	}

	const absent = `{"sha":"abc"}`
	decoded = HeadCommit{}
	if err := json.Unmarshal([]byte(absent), &decoded); err != nil {
		t.Fatal(err)
	}
	if encoded, err = relayMarshalJSON(decoded); err != nil || string(encoded) != absent {
		t.Fatalf("wrote a head commit with no subject as %s (%v)", encoded, err)
	}

	encoded, err = relayMarshalJSON(NewHeadCommit("abc"))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"sha":"abc","subject":{"status":"unavailable","value":{"reason":"commit subjects are not collected"}}}`
	if string(encoded) != want {
		t.Fatalf("wrote a new head commit as %s, want %s", encoded, want)
	}

	if err := json.Unmarshal([]byte(`{"subject":null}`), &decoded); err == nil || !strings.Contains(err.Error(), "missing field `sha`") {
		t.Fatalf("a head commit without a sha decoded: %v", err)
	}
}
