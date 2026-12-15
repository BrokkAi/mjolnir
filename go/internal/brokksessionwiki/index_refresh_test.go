package brokksessionwiki

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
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
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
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
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='sess-a'"); got != 0 {
		t.Fatalf("returned=%d", got)
	}
	base.keys[0].Token = 43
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
