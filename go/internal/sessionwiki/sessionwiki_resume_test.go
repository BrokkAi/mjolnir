package sessionwiki

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// resumeFixture is one live Mjolnir session in a real store, and two real
// SessionWiki indexes over it: one that is synced after every change, and one
// built from scratch after every change.
type resumeFixture struct {
	t         *testing.T
	directory string
	database  string
	sessionID string
	state     core.StateState
	ordinal   uint64
	clockMs   int64
	items     []*core.TranscriptItem
	mode      brokksessionwiki.ToolOutputMode
	// incremental is synced after every step, through one adapter.
	incremental *store.Connection
	adapter     *MjolnirAdapter
}

// newIndex is a fresh index in the fixture's tool-output mode.
func (f *resumeFixture) newIndex() *store.Connection {
	f.t.Helper()
	connection := TagsTestingIsolatedIndex(f.t)
	if _, err := brokksessionwiki.SetToolOutputMode(connection, f.mode); err != nil {
		f.t.Fatalf("set the tool output mode: %v", err)
	}
	return connection
}

func newResumeFixture(t *testing.T, mode brokksessionwiki.ToolOutputMode) *resumeFixture {
	t.Helper()
	TagsTestingLock(t)
	f := &resumeFixture{
		t:         t,
		mode:      mode,
		directory: t.TempDir(),
		sessionID: "0123456789abcdef0123456789abcdef",
		clockMs:   1_900_000_000_000,
	}
	f.database = filepath.Join(f.directory, "wiki-test.sqlite3")
	record := adapterTestRecordTemplate()
	record.ID = f.sessionID
	record.State = core.SessionStateRunning
	if err := store.SaveSessionTo(f.database, &record); err != nil {
		t.Fatalf("save the record: %v", err)
	}
	f.state.Sessions.Insert(f.sessionID, record)
	f.state.EnvironmentOwners.Insert(f.sessionID, f.sessionID)
	f.incremental = f.newIndex()
	f.adapter = f.newAdapter()
	return f
}

func (f *resumeFixture) liveTokens() map[string]int64 {
	f.t.Helper()
	activity, err := store.LoadTranscribedSessionActivityFrom(f.database)
	if err != nil {
		f.t.Fatalf("load the session activity: %v", err)
	}
	live := map[string]int64{}
	for id, at := range activity {
		var watermark int64
		if at != nil {
			watermark = *at
		}
		live[id] = watermark / 1000
	}
	return live
}

func (f *resumeFixture) newAdapter() *MjolnirAdapter {
	return &MjolnirAdapter{
		sessionsDir: f.directory,
		sessions: indexedSessions{
			records:            f.state.Sessions,
			ownership:          topLevelSnapshotFromState(&f.state, store.NativeConversations{}),
			projectDirectories: projectDirectoriesOf(&f.state, nil),
			live:               f.liveTokens(),
		},
		databasePath: &f.database,
	}
}

// tick advances the clock past the one-second resolution of the change token.
func (f *resumeFixture) tick() int64 {
	f.clockMs += 2_000
	return f.clockMs
}

func (f *resumeFixture) user(position uint64, text string) *core.TranscriptItem {
	at := f.tick()
	return &core.TranscriptItem{
		StableID: "prompt-" + strconv.FormatUint(position, 10), Position: position, CreatedAtMs: at, LastChangedAtMs: at,
		Body: core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"` + text + `"}`)}},
	}
}

// agent is an agent message; its content ordinal is the current frontier.
func (f *resumeFixture) agent(position uint64, text string) *core.TranscriptItem {
	at := f.tick()
	ordinal := f.ordinal + 100
	return &core.TranscriptItem{
		StableID: "reply-" + strconv.FormatUint(position, 10), Position: position, LatestContentEventOrdinal: &ordinal,
		CreatedAtMs: at, LastChangedAtMs: at,
		Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"` + text + `"}}`)}},
	}
}

// tool is a shell tool call whose output is large enough for retention to
// compact once it has settled.
func (f *resumeFixture) tool(position uint64, status string) *core.TranscriptItem {
	at := f.tick()
	output := strings.Repeat("compiling crate\\n", 600)
	call := `{"toolCallId":"call-` + strconv.FormatUint(position, 10) + `","title":"cargo build","kind":"execute","status":"` + status +
		`","rawInput":{"command":"cargo build"},"content":[{"type":"content","content":{"type":"text","text":"` + output + `"}}]}`
	return &core.TranscriptItem{
		StableID: "tool-" + strconv.FormatUint(position, 10), Position: position, CreatedAtMs: at, LastChangedAtMs: at,
		Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(call))},
	}
}

// boundary is a context reset: the conversation before it leaves the index.
func (f *resumeFixture) boundary(position uint64) *core.TranscriptItem {
	item := f.user(position, "context was reset")
	item.StableID = core.ContextBoundaryPrefix + "reset-" + strconv.FormatUint(position, 10)
	return item
}

// set replaces or appends the item with the same stable id.
func (f *resumeFixture) set(item *core.TranscriptItem) {
	for i, existing := range f.items {
		if existing.StableID == item.StableID {
			item.CreatedAtMs = existing.CreatedAtMs
			f.items[i] = item
			return
		}
	}
	f.items = append(f.items, item)
}

func (f *resumeFixture) save() {
	f.t.Helper()
	f.ordinal += 100
	watermark := f.tick()
	projection := core.MaterializedSessionEmpty(f.sessionID)
	projection.LastActivityAtMs = &watermark
	projection.AppliedEventOrdinal = f.ordinal
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	projection.Transcript = slices.Clone(f.items)
	if err := store.SaveMaterializedSessionTo(f.database, &projection); err != nil {
		f.t.Fatalf("save the projection: %v", err)
	}
}

// sessionRows is what a search of the index can see of the session.
func resumeIndexRows(t *testing.T, connection *store.Connection, sessionID string) []string {
	t.Helper()
	var title, started, ended string
	var count int64
	if err := connection.QueryRow(
		"SELECT title, started, ended, msg_count FROM files WHERE session_id = ?1", sessionID,
	).Scan(&title, &started, &ended, &count); err != nil {
		t.Fatalf("read the indexed row: %v", err)
	}
	rows := []string{fmt.Sprintf("title=%q started=%s ended=%s msg_count=%d", title, started, ended, count)}
	messages, err := connection.Query(
		"SELECT role, text, coalesce(full_text, '<null>') FROM messages WHERE session_id = ?1 ORDER BY id", sessionID)
	if err != nil {
		t.Fatalf("read the indexed messages: %v", err)
	}
	defer messages.Close()
	for messages.Next() {
		var role, text, full string
		if err := messages.Scan(&role, &text, &full); err != nil {
			t.Fatalf("scan a message: %v", err)
		}
		if len(full) > 40 {
			full = fmt.Sprintf("<%d bytes %s>", len(full), full[:12])
		}
		rows = append(rows, role+" | "+text+" | "+full)
	}
	if err := messages.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

// check syncs the incremental index and a fresh one built from scratch, and
// requires them to hold the same rows. wantResumed is how the incremental
// parse of this step went: "" for resumed, otherwise the reason it parsed in
// full.
func (f *resumeFixture) check(step string, wantFull string) {
	f.t.Helper()
	f.adapter.mu.Lock()
	f.adapter.sessions.live = f.liveTokens()
	f.adapter.mu.Unlock()
	adapterTestSync(f.t, f.incremental, f.adapter)

	f.adapter.mu.Lock()
	tally := f.adapter.resumes
	f.adapter.mu.Unlock()
	switch {
	case wantFull == "" && (tally.resumed != 1 || len(tally.full) != 0):
		f.t.Errorf("%s: the parse resumed %d times and parsed in full %v, want one resume", step, tally.resumed, tally.full)
	case wantFull != "" && (tally.resumed != 0 || tally.full[wantFull] != 1):
		f.t.Errorf("%s: the parse resumed %d times and parsed in full %v, want one full parse for %q", step, tally.resumed, tally.full, wantFull)
	}

	scratch := f.newIndex()
	adapterTestSync(f.t, scratch, f.newAdapter())
	got, want := resumeIndexRows(f.t, f.incremental, f.sessionID), resumeIndexRows(f.t, scratch, f.sessionID)
	if !slices.Equal(got, want) {
		f.t.Fatalf("%s: the index built pass by pass differs from one built from scratch\nincremental:\n  %s\nfrom scratch:\n  %s",
			step, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// An index built pass by pass over a growing live session must hold exactly
// the rows an index built from scratch holds, and the passes that only
// appended must have resumed.
func TestAResumedIndexEqualsAnIndexBuiltFromScratch(t *testing.T) {
	for _, mode := range []brokksessionwiki.ToolOutputMode{brokksessionwiki.ToolOutputModeSummary, brokksessionwiki.ToolOutputModeFull} {
		t.Run(string(mode), func(t *testing.T) {
			f := newResumeFixture(t, mode)

			f.set(f.user(1, "build the parser"))
			f.set(f.agent(2, "I will start with the grammar"))
			f.save()
			f.check("first pass", "no cursor")

			// A running tool is not trusted: it can still change.
			f.set(f.tool(3, "in_progress"))
			f.save()
			f.check("a tool starts", "")

			f.set(f.tool(3, "completed"))
			f.set(f.agent(4, "the build passed"))
			f.save()
			f.check("the tool settles and a reply follows", "")

			f.set(f.user(5, "now the lexer"))
			f.set(f.agent(6, "starting on the lexer"))
			f.save()
			f.check("a prompt and a reply", "")

			f.set(f.agent(7, "the lexer is done"))
			f.save()
			f.check("another reply", "")

			// Retention compacts the settled tool, which is before the
			// frontier by now, without moving its change time. In full
			// tool-output mode that drops the indexed output, so the kept rows
			// are no longer right: the compaction itself must show in the
			// digest. Only a later append moves the change token.
			spilled, err := store.SpillAndTrimSettledToolsThroughFrom(f.database, f.sessionID, f.ordinal)
			if err != nil || len(spilled) != 1 {
				t.Fatalf("compact the settled tools: %d compacted, %v", len(spilled), err)
			}
			// Saving the whole projection again must keep the compacted row, as
			// the live projector does.
			for _, body := range spilled {
				for _, item := range f.items {
					if item.StableID == body.StableID {
						item.Body = body.Body
					}
				}
			}
			f.set(f.agent(8, "compaction ran"))
			f.save()
			f.check("after retention compacted a tool", "kept items changed")

			// An item far before the frontier changes in place without
			// anything being appended.
			f.set(f.agent(2, "I will start with the grammar and the tests"))
			f.save()
			f.check("an early reply is rewritten", "kept items changed")

			f.set(f.user(9, "one more thing"))
			f.save()
			f.check("a prompt after the rewrite", "")

			// A context reset hides everything before it.
			f.set(f.boundary(10))
			f.set(f.agent(11, "after the reset"))
			f.save()
			f.check("a context reset", "context boundary")

			f.set(f.user(12, "continue"))
			f.save()
			f.check("a prompt after the reset", "")

		})
	}
}
