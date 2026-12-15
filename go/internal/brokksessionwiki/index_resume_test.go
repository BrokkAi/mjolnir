package brokksessionwiki

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// resumeStore is a shared-store adapter that can resume: its cursor is the
// number of leading rows of a session that a parse vouches for, and it vouches
// for every row but the last (the last may still change).
type resumeStore struct {
	fakeStore
	transcripts map[string][]string
	token       int64
	// overclaims counts, per key, the next parses without a cursor that claim
	// rows the index does not hold, as a faulty adapter would.
	overclaims map[string]int
	// handed records the cursor each parse was given, as "key:cursor".
	handed []string
}

func (r *resumeStore) Store() *Store {
	var keys []StoreKey
	for key := range r.transcripts {
		keys = append(keys, StoreKey{Key: key, Token: r.token})
	}
	slices.SortFunc(keys, func(a, b StoreKey) int { return strings.Compare(a.Key, b.Key) })
	return &Store{Keys: keys}
}

func (r *resumeStore) message(text string) Message {
	output := "output of " + text
	return Message{
		Role: RoleTool,
		Text: text,
		Tool: &ToolEventSummary{Summary: ToolSummary{Name: "run", Args: jsonvalue.Object{}, Output: &output}},
	}
}

func (r *resumeStore) session(key string, kept int) *Session {
	texts := r.transcripts[key]
	session := syncTestSession(key[strings.LastIndex(key, "/")+1:], "mjolnir", key, "/proj", "a live session")
	session.KeptMessages = kept
	for _, text := range texts[kept:] {
		session.Messages = append(session.Messages, r.message(text))
	}
	return session
}

func (r *resumeStore) ParseKey(key string) (*Session, error) { return r.session(key, 0), nil }

func (r *resumeStore) ParseKeyResuming(key string, committed []byte) (*Session, []byte, error) {
	r.handed = append(r.handed, fmt.Sprintf("%s:%v", key, committed))
	kept := 0
	if committed != nil {
		kept = int(committed[0])
	}
	session := r.session(key, kept)
	if committed == nil && r.overclaims[key] > 0 {
		r.overclaims[key]--
		session.KeptMessages = 3
	}
	return session, []byte{byte(len(r.transcripts[key]) - 1)}, nil
}

func resumeTestRows(t *testing.T, c *store.Connection) []string {
	t.Helper()
	rows, err := c.Query(`SELECT f.path, f.msg_count, m.role, m.text, coalesce(m.full_text, '-')
         FROM files f JOIN messages m ON m.session_id = f.session_id ORDER BY f.path, m.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var path, role, text, full string
		var count int64
		if err := rows.Scan(&path, &count, &role, &text, &full); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %d %s %s %s", path, count, role, text, full))
	}
	return out
}

// A resume cursor describes the message rows written in the same transaction.
// A batch that fails after a session was parsed rolls both back, so the next
// pass is not handed a cursor for rows that were never stored.
func TestAFailedBatchLeavesNoResumeCursorForTheNextPass(t *testing.T) {
	adapter := &resumeStore{
		transcripts: map[string][]string{
			"/data/one/a": {"a1", "a2", "a3"},
			"/data/one/b": {"b1", "b2", "b3"},
		},
		token: 1,
		// Both b's parse and the full parse that answers it overclaim.
		overclaims: map[string]int{"/data/one/b": 2},
	}
	captured := CaptureSources(adapter)
	c := memoryIndex(t)
	// The adapter indexes a, then b fails: the batch rolls back.
	if err := SyncWith(c, []Adapter{captured}, nil); err == nil ||
		!strings.Contains(err.Error(), "keeps 3 stored messages") {
		t.Fatalf("the pass with an overclaiming adapter failed with %v, want the cursor contradiction", err)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM files"); got != 0 {
		t.Fatalf("a rolled-back batch left %d files rows", got)
	}

	adapter.transcripts["/data/one/a"] = append(adapter.transcripts["/data/one/a"], "a4")
	adapter.token = 2
	mustSync(t, c, []Adapter{captured}, nil)
	adapter.transcripts["/data/one/a"] = append(adapter.transcripts["/data/one/a"], "a5")
	adapter.token = 3
	mustSync(t, c, []Adapter{captured}, nil)

	// The first two passes parsed a and b in full; only the third resumed.
	wantHanded := []string{
		"/data/one/a:[]", "/data/one/b:[]", "/data/one/b:[]",
		"/data/one/a:[]", "/data/one/b:[]",
		"/data/one/a:[3]", "/data/one/b:[2]",
	}
	if !slices.Equal(adapter.handed, wantHanded) {
		t.Errorf("cursors handed to the adapter = %q, want %q", adapter.handed, wantHanded)
	}

	scratch := memoryIndex(t)
	mustSync(t, scratch, []Adapter{&resumeStore{transcripts: adapter.transcripts, token: 3}}, nil)
	if got, want := resumeTestRows(t, c), resumeTestRows(t, scratch); !slices.Equal(got, want) {
		t.Errorf("rows after a failed batch and two passes:\n%q\nfrom scratch:\n%q", got, want)
	}
}

// A stored cursor that claims rows the index does not hold must not fail
// every later pass: the pass parses that session in full and goes on.
func TestACursorThatDisagreesWithTheIndexIsAnsweredWithAFullParse(t *testing.T) {
	adapter := &resumeStore{
		transcripts: map[string][]string{
			"/data/one/a": {"a1", "a2", "a3"},
			"/data/one/b": {"b1", "b2", "b3"},
		},
		token:      1,
		overclaims: map[string]int{"/data/one/b": 1},
	}
	c := memoryIndex(t)
	mustSync(t, c, []Adapter{adapter}, nil)
	wantHanded := []string{"/data/one/a:[]", "/data/one/b:[]", "/data/one/b:[]"}
	if !slices.Equal(adapter.handed, wantHanded) {
		t.Errorf("cursors handed to the adapter = %q, want %q", adapter.handed, wantHanded)
	}
	scratch := memoryIndex(t)
	mustSync(t, scratch, []Adapter{&resumeStore{transcripts: adapter.transcripts, token: 1}}, nil)
	if got, want := resumeTestRows(t, c), resumeTestRows(t, scratch); !slices.Equal(got, want) {
		t.Errorf("rows after recovering from a bad cursor:\n%q\nfrom scratch:\n%q", got, want)
	}
}

// Switching the tool-output mode rewrites rows without a parse, so cursors
// that vouch for the old rows must go with it.
func TestSwitchingToolOutputModeDropsResumeCursors(t *testing.T) {
	adapter := &resumeStore{transcripts: map[string][]string{"/data/one/a": {"a1", "a2"}}, token: 1}
	c := memoryIndex(t)
	if _, err := SetToolOutputMode(c, ToolOutputModeFull); err != nil {
		t.Fatal(err)
	}
	mustSync(t, c, []Adapter{adapter}, nil)
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE resume IS NOT NULL"); got != 1 {
		t.Fatalf("a parse stored %d cursors, want 1", got)
	}
	for _, mode := range []ToolOutputMode{ToolOutputModeSummary, ToolOutputModeFull} {
		if _, err := SetToolOutputMode(c, mode); err != nil {
			t.Fatal(err)
		}
		if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE resume IS NOT NULL"); got != 0 {
			t.Fatalf("after switching to %s, %d cursors remain for rows the switch rewrote", mode, got)
		}
	}
}

// Every other write of a session's rows replaces the cursor with none, so a
// later pass cannot resume from rows it did not vouch for.
func TestIndexOneStoresTheCursorWithTheRowsAndClearsOtherPathsOfTheSession(t *testing.T) {
	c := memoryIndex(t)
	write := func(key string, resume []byte, texts ...string) {
		t.Helper()
		session := syncTestSession("s1", "mjolnir", key, "/proj", "t")
		for _, text := range texts {
			session.Messages = append(session.Messages, Message{Role: RoleUser, Text: text})
		}
		tx, err := c.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := indexOne(tx, session, key, 1, 0, ToolOutputModeSummary, resume); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	write("/old/s1", []byte{1}, "one", "two")
	write("/new/s1", []byte{2}, "one", "two", "three")
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path = '/old/s1' AND resume IS NOT NULL"); got != 0 {
		t.Errorf("the session's other path kept its cursor for rows the new path replaced")
	}
	if got := syncTestString(t, c, "SELECT hex(resume) FROM files WHERE path = '/new/s1'"); got != "02" {
		t.Errorf("stored cursor = %s, want 02", got)
	}
}
