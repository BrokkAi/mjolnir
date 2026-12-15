package brokksessionwiki

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type countingFileAdapter struct {
	Adapter
	parses int
}

func (a *countingFileAdapter) Parse(path string) (*Session, error) {
	a.parses++
	return a.Adapter.Parse(path)
}

func TestRefreshFailureSameMetadataDamagedFile(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(fmt.Sprintf("archived=%t", archived), func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, "sessions/2026/01/01")
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "rollout-2026-01-01T10-00-00-abc.jsonl")
			original := `{"type":"session_meta","payload":{"cwd":"/repo"}}` + "\n" +
				`{"type":"event_msg","payload":{"type":"user_message","message":"first original"}}` + "\n" +
				`{"type":"event_msg","payload":{"type":"user_message","message":"second original"}}` + "\n"
			write := func(body string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			stamp := time.Unix(1700000000, 0)
			write(original)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			c := memoryIndex(t)
			a := &countingFileAdapter{Adapter: CodexInHome(home)}
			mustSync(t, c, []Adapter{a}, nil)
			id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", path)
			if archived {
				if err := archiveSession(c, path, id); err != nil {
					t.Fatal(err)
				}
			}
			write(original + "{broken\n")
			mustSync(t, c, []Adapter{a}, nil)
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
				t.Fatalf("failed flag=%d", got)
			}
			before := a.parses
			damaged := []byte(original)
			i := strings.LastIndex(original, "\n{")
			if i < 0 {
				t.Fatal("missing row")
			}
			damaged[i+1] = '!'
			write(string(damaged))
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() != int64(len(original)) || info.ModTime().Unix() != stamp.Unix() {
				t.Fatal("metadata mismatch")
			}
			parsed, err := CodexInHome(home).Parse(path)
			if err != nil || !parsed.MalformedRecords {
				t.Fatalf("expected mixed malformed: %+v %v", parsed, err)
			}
			mustSync(t, c, []Adapter{a}, nil)
			flag := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id)
			if flag != 1 || a.parses != before+1 {
				t.Fatalf("damaged retry: flag=%d parses=%d before=%d", flag, a.parses, before)
			}
			present := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text='second original'", id)
			if present != 1 {
				t.Fatalf("old cached row=%d", present)
			}
			if archived && archivedAtOf(t, c, path) == nil {
				t.Fatal("damaged source restored archive")
			}
			write(original)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			mustSync(t, c, []Adapter{a}, nil)
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
				t.Fatalf("repair flag=%d", got)
			}
			if a.parses != before+2 {
				t.Fatalf("repair did not reparse: %d", a.parses)
			}
			if archivedAtOf(t, c, path) != nil {
				t.Fatal("repaired archive not restored")
			}

		})
	}
}

type forcedRefreshAdapter struct{ *refreshFailAdapter }

func (*forcedRefreshAdapter) ForceSync() bool { return true }

func TestRefreshFailureSameTokenSharedResume(t *testing.T) {
	key := "/data/one/a"
	base := &resumeStore{transcripts: map[string][]string{key: {"first", "second"}}, token: 1}
	a := &malformedResumeStore{resumeStore: base}
	c := memoryIndex(t)
	mustSync(t, c, []Adapter{a}, nil)
	base.transcripts[key] = []string{"changed first", "second"}
	base.token = 2
	a.malformed = true
	mustSync(t, c, []Adapter{a}, nil)
	base.token = 1
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='a'"); got != 1 {
		t.Fatalf("failed same token=%d", got)
	}
	if got := base.handed[len(base.handed)-1]; got != key+":[]" {
		t.Fatalf("failed retry reused cursor: %s", got)
	}
	a.malformed = false
	mustSync(t, c, []Adapter{a}, nil)
	if got := base.handed[len(base.handed)-1]; got != key+":[]" {
		t.Fatalf("repair reused cursor: %s", got)
	}
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='a'"); got != 0 {
		t.Fatalf("repair=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id='a' AND text='changed first'"); got != 1 {
		t.Fatalf("fresh first message=%d", got)
	}
}

func TestRefreshFailureSameTokenAlias(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	nativeAgeFixtures(t, home, "grok-build")
	c := nativeAgeMemory(t)
	a := &refreshFailAdapter{Adapter: nativeAgeAliasReader("grok-build", home, true)}
	mustSync(t, c, []Adapter{a}, nil)
	var id string
	if err := c.QueryRow("SELECT session_id FROM files WHERE path LIKE '%recent%' LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	a.fail = true
	mustSync(t, c, []Adapter{&forcedRefreshAdapter{a}}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("same-token forced failure=%d", got)
	}
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("failed same-token retry=%d", got)
	}
	a.fail = false
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("same-token repair=%d", got)
	}
}

func TestRefreshFailureAliasSameTokenStaleWriter(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	nativeAgeFixtures(t, home, "grok-build")
	c := nativeAgeMemory(t)
	mustSync(t, c, []Adapter{nativeAgeAliasReader("grok-build", home, true)}, nil)
	var id string
	if err := c.QueryRow("SELECT session_id FROM files WHERE path LIKE '%recent%' LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	mustExec(t, c, "UPDATE mj_tool_actions_sessions SET refresh_failed=1 WHERE session_id=?1", id)
	var newerRow int64
	a := &refreshFailAdapter{Adapter: nativeAgeAliasReader("grok-build", home, true), before: func() {
		mustSync(t, c, []Adapter{nativeAgeAliasReader("grok-build", home, true)}, nil)
		newerRow = syncTestInt(t, c, "SELECT rowid FROM files WHERE session_id=?1", id)
		mustExec(t, c, "UPDATE mj_tool_actions_sessions SET refresh_failed=1 WHERE session_id=?1", id)
	}}
	mustSync(t, c, []Adapter{a}, nil)
	if newerRow == 0 {
		t.Fatal("concurrent writer did not run")
	}
	if got := syncTestInt(t, c, "SELECT rowid FROM files WHERE session_id=?1", id); got != newerRow {
		t.Fatalf("stale parse replaced newer row: %d != %d", got, newerRow)
	}
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("stale parse cleared newer failure=%d", got)
	}
}

func TestRefreshFailureArchivePreservesActionsAndRestoreGuard(t *testing.T) {
	for _, newer := range []bool{false, true} {
		t.Run(fmt.Sprintf("newer=%t", newer), func(t *testing.T) {
			c := memoryIndex(t)
			s := actionTestSession("guarded", "/guarded")
			indexActionTestSession(t, c, s, s.Path, ToolOutputModeSummary)
			mustExec(t, c, "UPDATE mj_tool_actions_sessions SET refresh_failed=1 WHERE session_id=?1", s.ID)
			if err := archiveSession(c, s.Path, s.ID); err != nil {
				t.Fatal(err)
			}
			if actionCount(t, c, s.ID) != 1 {
				t.Fatal("archiving failed refresh lost action")
			}
			if err := rehydrateArchive(c); err != nil {
				t.Fatal(err)
			}
			if actionCount(t, c, s.ID) != 1 {
				t.Fatal("rebuilding failed refresh lost action")
			}
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", s.ID); got != 1 {
				t.Fatalf("rebuild failure status=%d", got)
			}
			old, err := readKnownKey(c, s.Path)
			if err != nil {
				t.Fatal(err)
			}
			if newer {
				tx, err := c.Begin()
				if err != nil {
					t.Fatal(err)
				}
				if err := indexOne(tx, s, s.Path, 0, 0, ToolOutputModeSummary, nil); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if err := archiveSession(c, s.Path, s.ID); err != nil {
					t.Fatal(err)
				}
				eligible, err := archivedMjToolActionsWitnessCurrent(c, s.Path)
				if err != nil || !eligible {
					t.Fatalf("new archive eligible=%t: %v", eligible, err)
				}
			}
			if err := restoreUnchanged(c, []existingKey{old}); err != nil {
				t.Fatal(err)
			}
			if archivedAtOf(t, c, s.Path) == nil {
				t.Fatal("stale or failed snapshot restored")
			}
			if actionCount(t, c, s.ID) != 1 {
				t.Fatal("restore guard lost action")
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM archive WHERE session_id=?1", s.ID); got != 1 {
				t.Fatalf("archive=%d", got)
			}
		})
	}
}

type countingKeyAdapter struct {
	Adapter
	calls int
}

func (a *countingKeyAdapter) ParseKey(key string) (*Session, error) {
	a.calls++
	return a.Adapter.ParseKey(key)
}

func TestRefreshFailureHealthyWindowUsesFastPath(t *testing.T) {
	key := "/data/one/a"
	base := &fakeStore{keys: []StoreKey{{Key: key, Token: 42}}, scope: strPtr("/data/one/")}
	a := &countingKeyAdapter{Adapter: base}
	c := memoryIndex(t)
	mustSync(t, c, []Adapter{a}, nil)
	mustExec(t, c, "UPDATE mj_tool_actions_sessions SET actions_partial=1 WHERE session_id='a'")
	mustSync(t, c, []Adapter{a}, nil)
	if a.calls != 1 {
		t.Fatalf("healthy window reparsed %d times", a.calls)
	}
	if got := syncTestInt(t, c, "SELECT actions_partial FROM mj_tool_actions_sessions WHERE session_id='a'"); got != 1 {
		t.Fatalf("window status=%d", got)
	}
}
