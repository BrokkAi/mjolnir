package brokksessionwiki

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type refreshFailAdapter struct {
	Adapter
	fail   bool
	before func()
}

func (a *refreshFailAdapter) Parse(path string) (*Session, error) {
	if a.fail {
		return nil, errors.New("synthetic parse failure")
	}
	return a.Adapter.Parse(path)
}
func (a *refreshFailAdapter) ParseKey(key string) (*Session, error) {
	if a.before != nil {
		before := a.before
		a.before = nil
		before()
	}
	if a.fail {
		return nil, errors.New("synthetic parse failure")
	}
	return a.Adapter.ParseKey(key)
}

func TestRefreshFailureFile(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions/2026/01/01/rollout-2026-01-01T10-00-00-abc.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	writeRollout(t, path, []string{"old"})
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	c := memoryIndex(t)
	a := &refreshFailAdapter{Adapter: CodexInHome(home)}
	mustSync(t, c, []Adapter{a}, nil)
	id := syncTestString(t, c, "SELECT session_id FROM files WHERE path = ?1", path)
	if err := archiveSession(c, path, id); err != nil {
		t.Fatal(err)
	}
	writeRollout(t, path, []string{"new and longer"})
	a.fail = true
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("failed=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM archive WHERE session_id=?1", id); got != 1 {
		t.Fatalf("archive=%d", got)
	}
	if err := rehydrateArchive(c); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("returned=%d", got)
	}
	if archivedAtOf(t, c, path) == nil {
		t.Fatal("rehydrated archive restored without reparse")
	}
	a.fail = false
	mustSync(t, c, []Adapter{a}, nil)
	if archivedAtOf(t, c, path) != nil {
		t.Fatal("original archive not restored after reparse")
	}
	a.fail = true
	writeRollout(t, path, []string{"new successful content"})
	if err := os.Chtimes(path, stamp.Add(time.Second), stamp.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	unseen := filepath.Join(filepath.Dir(path), "rollout-2026-01-01T11-00-00-def.jsonl")
	writeRollout(t, unseen, []string{"unseen old"})
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("second failure=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path=?1", unseen); got != 0 {
		t.Fatalf("unseen file indexed below cutoff: %d", got)
	}
	a.fail = false
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("refreshed=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text='new successful content'", id); got != 1 {
		t.Fatalf("updated message count=%d", got)
	}
}

func TestRefreshFailureShared(t *testing.T) {
	c := memoryIndex(t)
	key := "/data/one/sess-a"
	base := &fakeStore{keys: []StoreKey{{Key: key, Token: 42}}, scope: strPtr("/data/one/")}
	a := &refreshFailAdapter{Adapter: base}
	mustSync(t, c, []Adapter{a}, nil)
	base.keys[0].Token = 43
	base.keys = append(base.keys, StoreKey{Key: "/data/one/unseen", Token: 1})
	a.fail = true
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='sess-a'"); got != 1 {
		t.Fatalf("failed=%d", got)
	}
	base.keys[0].Token = 42
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='sess-a'"); got != 1 {
		t.Fatalf("returned=%d", got)
	}
	a.fail = false
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='sess-a'"); got != 0 {
		t.Fatalf("repaired original=%d", got)
	}
	base.keys[0].Token = 43
	a.fail = true
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	a.fail = false
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='sess-a'"); got != 0 {
		t.Fatalf("refreshed=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT mtime FROM files WHERE session_id='sess-a'"); got != 43 {
		t.Fatalf("refreshed token=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path='/data/one/unseen'"); got != 0 {
		t.Fatalf("unseen shared session indexed below cutoff: %d", got)
	}
}

func TestRefreshFailureStaleWriter(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	nativeAgeFixtures(t, home, "grok-build")
	c := nativeAgeMemory(t)
	base := nativeAgeAliasReader("grok-build", home, true)
	mustSync(t, c, []Adapter{base}, nil)
	var id string
	if err := c.QueryRow("SELECT session_id FROM files WHERE path LIKE '%recent%' LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "sessions/%2Fwork/recent/chat_history.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	a := &refreshFailAdapter{Adapter: base, fail: true, before: func() { mustSync(t, c, []Adapter{nativeAgeAliasReader("grok-build", home, true)}, nil) }}
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("stale failed=%d", got)
	}
}

func TestRefreshFailureAlias(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	nativeAgeFixtures(t, home, "grok-build")
	c := nativeAgeMemory(t)
	base := nativeAgeAliasReader("grok-build", home, true)
	a := &refreshFailAdapter{Adapter: base}
	mustSync(t, c, []Adapter{a}, int64Ptr(nativeAgeCutoff))
	var key, id string
	if err := c.QueryRow("SELECT path,session_id FROM files WHERE path LIKE '%recent%' LIMIT 1").Scan(&key, &id); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "sessions/%2Fwork/recent/chat_history.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	a.fail = true
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("alias %s failed=%d", key, got)
	}
	a.fail = false
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("alias refreshed=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path LIKE '%/old%'"); got != 0 {
		t.Fatalf("unseen alias indexed below cutoff: %d", got)
	}
}

type refreshPartialFiles struct {
	Adapter
	paths      []string
	omit       string
	incomplete bool
}

func (a *refreshPartialFiles) Discover() Discovered {
	var files []string
	for _, path := range a.paths {
		if path != a.omit {
			files = append(files, path)
		}
	}
	return Discovered{Files: files, HadError: a.incomplete}
}

type refreshPartialStore struct {
	Adapter
	omit       string
	incomplete bool
	before     func()
}

func (a *refreshPartialStore) Store() *Store {
	store := a.Adapter.Store()
	if store == nil {
		return nil
	}
	copyStore := *store
	copyStore.Keys = nil
	for _, entry := range store.Keys {
		if !strings.Contains(entry.Key, a.omit) || a.omit == "" {
			copyStore.Keys = append(copyStore.Keys, entry)
		}
	}
	copyStore.HadError = a.incomplete
	if a.before != nil {
		before := a.before
		a.before = nil
		before()
	}
	return &copyStore
}

func TestRefreshFailureStat(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(fmt.Sprintf("archived=%t", archived), func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "session.jsonl")
			data := `{"type":"session_meta","payload":{"cwd":"/repo"}}` + "\n" +
				`{"type":"event_msg","payload":{"type":"user_message","message":"run it"}}` + "\n" +
				`{"type":"response_item","payload":{"type":"function_call","call_id":"tool:one","name":"shell","arguments":"{\"cmd\":\"cargo test\"}"}}` + "\n" +
				`{"type":"response_item","payload":{"type":"function_call_output","call_id":"tool:one","output":"failed"}}` + "\n"
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			c := memoryIndex(t)
			session := actionTestSession(ShortID(path), path)
			session.Tool = "codex"
			tx, err := c.Begin()
			if err != nil {
				t.Fatal(err)
			}
			if err := indexOne(tx, session, path, info.ModTime().Unix(), info.Size(), ToolOutputModeSummary, nil); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if archived {
				if err := archiveSession(c, path, session.ID); err != nil {
					t.Fatal(err)
				}
			}
			a := &refreshPartialFiles{Adapter: CodexInHome(home), paths: []string{path}}
			hidden := path + ".hidden"
			if err := os.Rename(path, hidden); err != nil {
				t.Fatal(err)
			}
			mustSync(t, c, []Adapter{a}, nil)
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", session.ID); got != 1 {
				t.Fatalf("stat failure=%d", got)
			}
			if actionCount(t, c, session.ID) != 1 {
				t.Fatal("lost indexed action")
			}
			if archived && syncTestInt(t, c, "SELECT count(*) FROM archive WHERE session_id=?1", session.ID) != 1 {
				t.Fatal("lost archive")
			}
			if err := os.Rename(hidden, path); err != nil {
				t.Fatal(err)
			}
			mustSync(t, c, []Adapter{a}, nil)
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", session.ID); got != 0 {
				t.Fatalf("recovery=%d", got)
			}
			if actionCount(t, c, session.ID) != 1 {
				t.Fatal("lost action on recovery")
			}
		})
	}
}

func TestRefreshFailureIncompleteShared(t *testing.T) {
	c := memoryIndex(t)
	base := &fakeStore{keys: []StoreKey{{Key: "/data/one/live", Token: 42}, {Key: "/data/one/archived", Token: 42}}, scope: strPtr("/data/one/")}
	a := &refreshPartialStore{Adapter: base}
	mustSync(t, c, []Adapter{a}, nil)
	outside := &fakeStore{keys: []StoreKey{{Key: "/data/two/other", Token: 42}}, scope: strPtr("/data/two/")}
	mustSync(t, c, []Adapter{outside}, nil)
	if err := archiveSession(c, "/data/one/archived", "archived"); err != nil {
		t.Fatal(err)
	}
	a.omit = "/data/one/"
	a.incomplete = true
	mustSync(t, c, []Adapter{a}, nil)
	for id, want := range map[string]int64{"live": 1, "archived": 0, "other": 0} {
		if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != want {
			t.Fatalf("%s failed=%d want %d", id, got, want)
		}
	}
	a.omit = "live"
	a.incomplete = false
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='live'"); got != 1 {
		t.Fatalf("complete discovery of absence cleared failure=%d", got)
	}
	a.omit = ""
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='live'"); got != 0 {
		t.Fatalf("recovery=%d", got)
	}
}

func TestRefreshFailureIncompleteAlias(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	nativeAgeFixtures(t, home, "grok-build")
	c := nativeAgeMemory(t)
	a := &refreshPartialStore{Adapter: nativeAgeAliasReader("grok-build", home, true)}
	mustSync(t, c, []Adapter{a}, nil)
	alias := filepath.Join(filepath.Dir(home), "alias")
	if err := core.InstallDirectoryLink(home, alias); err != nil {
		t.Fatal(err)
	}
	a.Adapter = nativeAgeAliasReader("grok-build", alias, true)
	var id string
	if err := c.QueryRow("SELECT session_id FROM files WHERE path LIKE '%/old%' LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	a.omit = "/old"
	a.incomplete = true
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("alias incomplete=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT sum(refresh_failed) FROM mj_tool_actions_sessions"); got != 1 {
		t.Fatalf("observed alias was marked: %d failures", got)
	}
	a.omit = ""
	a.incomplete = false
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("alias recovery=%d", got)
	}
	path := filepath.Join(home, "sessions/%2Fwork/old/chat_history.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	a.omit = "/old"
	a.incomplete = true
	a.before = func() { mustSync(t, c, []Adapter{nativeAgeAliasReader("grok-build", home, true)}, nil) }
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("stale inventory marked newer row=%d", got)
	}
}

func TestRefreshFailureIncompleteFiles(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions/2026/01/01")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	lost := filepath.Join(dir, "rollout-2026-01-01T10-00-00-lost.jsonl")
	visible := filepath.Join(dir, "rollout-2026-01-01T11-00-00-visible.jsonl")
	writeRollout(t, lost, []string{"lost"})
	writeRollout(t, visible, []string{"visible"})
	c := memoryIndex(t)
	a := &refreshPartialFiles{Adapter: CodexInHome(home), paths: []string{lost, visible}}
	mustSync(t, c, []Adapter{a}, nil)
	lostID := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", lost)
	visibleID := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", visible)
	a.incomplete = true
	a.omit = lost
	mustSync(t, c, []Adapter{a}, nil)
	for id, want := range map[string]int64{lostID: 1, visibleID: 0} {
		if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != want {
			t.Fatalf("%s failed=%d want %d", id, got, want)
		}
	}
	a.omit = ""
	a.incomplete = false
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", lostID); got != 0 {
		t.Fatalf("recovery=%d", got)
	}
}
