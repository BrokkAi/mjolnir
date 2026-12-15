// Port of the tests of mj-sessionwiki/src/sessionwiki/tags.rs.

package sessionwiki

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
)

func mjTags(target, profile, harness string) MjTags {
	return MjTags{Target: &target, Profile: &profile, Harness: &harness}
}

func TestTagsRoundTripThroughTheIndex(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	written := mjTags("Prod-Box", "codex-Main", "codex")
	if err := TagsWrite(connection, "session-1", &written); err != nil {
		t.Fatalf("write tags: %v", err)
	}
	if err := TagsWrite(connection, "session-2", &MjTags{}); err != nil {
		t.Fatalf("write no tags: %v", err)
	}

	readBack, err := TagsRead(connection, []string{"session-1", "session-2", "absent"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	got, ok := readBack["session-1"]
	if !ok || !reflect.DeepEqual(got, written) {
		t.Errorf("session-1 = %v (present %v), want %v", got, ok, written)
	}
	if _, ok := readBack["session-2"]; ok {
		t.Errorf("no tag, no entry: got %v", readBack["session-2"])
	}
	if _, ok := readBack["absent"]; ok {
		t.Errorf("absent session has an entry: %v", readBack["absent"])
	}
}

func TestAChangedTargetReplacesTheStaleTag(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	stale := mjTags("old", "codex", "codex")
	if err := TagsWrite(connection, "session-1", &stale); err != nil {
		t.Fatalf("write tags: %v", err)
	}
	current := mjTags("new", "claude", "claude")
	if err := TagsWrite(connection, "session-1", &current); err != nil {
		t.Fatalf("rewrite tags: %v", err)
	}

	readBack, err := TagsRead(connection, []string{"session-1"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	got, ok := readBack["session-1"]
	if !ok || !reflect.DeepEqual(got, current) {
		t.Errorf("session-1 = %v (present %v), want %v", got, ok, current)
	}
	var stored int64
	if err := connection.QueryRow("SELECT count(*) FROM tags WHERE session_id = 'session-1'").Scan(&stored); err != nil {
		t.Fatalf("count tags: %v", err)
	}
	if stored != 3 {
		t.Errorf("the stale tags are gone, not merely shadowed: %d tags stored, want 3", stored)
	}
}

// The point of the raw SQL is that SessionWiki itself sees these tags. If the
// crate's own row query stops reporting them, this fails instead of a user's
// Archived tab going quiet.
func TestTheCrateReportsTheSameTagsOnItsOwnRow(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	// A row in the cache for the crate's query to find. `files` is the cache
	// table every row query reads from.
	TagsTestingIndexRow(t, connection, "session-1", "mjolnir")
	written := mjTags("Prod-Box", "codex-Main", "codex")
	if err := TagsWrite(connection, "session-1", &written); err != nil {
		t.Fatalf("write tags: %v", err)
	}

	defer SkipWhileBrokkSessionwikiUnported(t)
	rows, err := brokksessionwiki.ResolveOrdered(connection, "session-1")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	index := slices.IndexFunc(rows, func(row brokksessionwiki.SessionRow) bool { return row.SessionID == "session-1" })
	if index < 0 {
		t.Fatal("the row is indexed")
	}
	if rows[index].Tags == nil {
		t.Fatal("the crate reports the tags")
	}
	reported := strings.Split(*rows[index].Tags, ",")
	for _, tag := range written.tags() {
		if !slices.Contains(reported, tag) {
			t.Errorf("the crate reports %q, got %q", tag, reported)
		}
	}
}
