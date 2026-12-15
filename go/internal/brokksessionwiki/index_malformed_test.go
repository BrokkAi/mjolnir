package brokksessionwiki

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMalformedIndexFirstAndReplacement(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "archived"}[archived], func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "sessions/2026/01/01/rollout-2026-01-01T10-00-00-abc.jsonl")
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			original := `{"type":"session_meta","payload":{"cwd":"/repo"}}` + "\n" +
				`{"type":"event_msg","payload":{"type":"user_message","message":"original message"}}` + "\n" +
				`{"type":"response_item","payload":{"type":"function_call","call_id":"call1","name":"shell","arguments":"{\"cmd\":\"echo old\"}"}}` + "\n" +
				`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call1","output":"old result"}}` + "\n"
			write := func(s string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(s), 0600); err != nil {
					t.Fatal(err)
				}
			}
			broken := `{"type":"session_meta","payload":{"cwd":"/repo"}}` + "\n" +
				`{"type":"event_msg","payload":{"type":"user_message","message":"partial replacement"}}` + "\n" + "{invalid\n"
			write(original)
			c := memoryIndex(t)
			a := CodexInHome(home)
			mustSync(t, c, []Adapter{a}, nil)
			id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", path)
			if actionCount(t, c, id) != 1 {
				t.Fatal("expected original action")
			}
			mustExec(t, c, "UPDATE files SET resume=x'1234' WHERE session_id=?1", id)
			if archived {
				if err := archiveSession(c, path, id); err != nil {
					t.Fatal(err)
				}
			}
			write(broken)
			mustSync(t, c, []Adapter{a}, nil)
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
				t.Fatalf("failed=%d", got)
			}
			if actionCount(t, c, id) != 1 {
				t.Fatal("damaged replacement erased action")
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text='original message'", id); got != 1 {
				t.Fatalf("original messages=%d", got)
			}
			if got := syncTestString(t, c, "SELECT hex(resume) FROM files WHERE session_id=?1", id); got != "1234" {
				t.Fatalf("cursor=%s", got)
			}
			if archived && syncTestInt(t, c, "SELECT count(*) FROM archive WHERE session_id=?1", id) != 1 {
				t.Fatal("damaged replacement erased archive")
			}
			write(original + `{"type":"event_msg","payload":{"type":"user_message","message":"recovered new message"}}` + "\n")
			mustSync(t, c, []Adapter{a}, nil)
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
				t.Fatalf("recovery failed=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text='recovered new message'", id); got != 1 {
				t.Fatalf("recovered messages=%d", got)
			}
		})
	}
	t.Run("first import", func(t *testing.T) {
		home := t.TempDir()
		dir := filepath.Join(home, "sessions/2026/01/01")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "rollout-2026-01-01T10-00-00-abc.jsonl")
		data := `{"type":"session_meta","payload":{"cwd":"/repo"}}` + "\n" +
			`{"type":"event_msg","payload":{"type":"user_message","message":"readable"}}` + "\n" +
			`{"type":"response_item","payload":{"type":"function_call","call_id":"call1","name":"shell","arguments":"{\"cmd\":\"echo old\"}"}}` + "\n" +
			`{"type":"response_item","payload":{"type":"function_call_output","call_id":"call1","output":"old result"}}` + "\n" + "{invalid\n"
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		c := memoryIndex(t)
		mustSync(t, c, []Adapter{CodexInHome(home)}, nil)
		id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", path)
		if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
			t.Fatalf("partial=%d", got)
		}
		if got := syncTestInt(t, c, "SELECT actions_partial FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
			t.Fatalf("window partial=%d", got)
		}
		if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text='readable'", id); got != 1 {
			t.Fatalf("readable=%d", got)
		}
		if got := actionCount(t, c, id); got != 1 {
			t.Fatalf("readable actions=%d", got)
		}
	})
}

type malformedResumeStore struct {
	*resumeStore
	malformed bool
}

func (a *malformedResumeStore) ParseKeyResuming(key string, cursor []byte) (*Session, []byte, error) {
	session, next, err := a.resumeStore.ParseKeyResuming(key, cursor)
	if session != nil {
		session.MalformedRecords = a.malformed
	}
	return session, next, err
}

func TestMalformedIndexResumableShared(t *testing.T) {
	key := "/data/one/a"
	base := &resumeStore{transcripts: map[string][]string{key: {"first", "second"}}, token: 1}
	a := &malformedResumeStore{resumeStore: base}
	c := memoryIndex(t)
	mustSync(t, c, []Adapter{a}, nil)
	before := syncTestString(t, c, "SELECT hex(resume) FROM files WHERE path=?1", key)
	base.transcripts[key] = append(base.transcripts[key], "third")
	base.token = 2
	a.malformed = true
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='a'"); got != 1 {
		t.Fatalf("failed=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id='a'"); got != 2 {
		t.Fatalf("retained messages=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM mj_tool_actions WHERE session_id='a'"); got != 2 {
		t.Fatalf("retained actions=%d", got)
	}
	if got := syncTestString(t, c, "SELECT hex(resume) FROM files WHERE path=?1", key); got != before {
		t.Fatalf("cursor %q want %q", got, before)
	}
	a.malformed = false
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id='a'"); got != 3 {
		t.Fatalf("recovered messages=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='a'"); got != 0 {
		t.Fatalf("recovered failure=%d", got)
	}
}

func TestMalformedIndexWithoutWitness(t *testing.T) {
	key := "/data/one/a"
	base := &resumeStore{transcripts: map[string][]string{key: {"first"}}, token: 1}
	a := &malformedResumeStore{resumeStore: base}
	c := memoryIndex(t)
	mustSync(t, c, []Adapter{a}, nil)
	mustExec(t, c, "DELETE FROM mj_tool_actions_sessions WHERE session_id='a'")
	base.transcripts[key] = append(base.transcripts[key], "readable")
	base.token = 2
	a.malformed = true
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id='a'"); got != 2 {
		t.Fatalf("published messages=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='a'"); got != 1 {
		t.Fatalf("partial=%d", got)
	}
}

type malformedKeyAdapter struct {
	Adapter
	before func()
}

func (a *malformedKeyAdapter) ParseKey(key string) (*Session, error) {
	session, err := a.Adapter.ParseKey(key)
	if err != nil {
		return nil, err
	}
	session.MalformedRecords = true
	if a.before != nil {
		before := a.before
		a.before = nil
		before()
	}
	return session, nil
}

func TestMalformedIndexStaleAlias(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	nativeAgeFixtures(t, home, "grok-build")
	c := nativeAgeMemory(t)
	mustSync(t, c, []Adapter{nativeAgeAliasReader("grok-build", home, true)}, nil)
	var id string
	if err := c.QueryRow("SELECT session_id FROM files WHERE path LIKE '%/recent%' LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "sessions/%2Fwork/recent/chat_history.jsonl")
	kgAppend(t, path, kgJSON(t, nativeAgeMap{"type": "assistant", "content": "newer concurrent valid content"})+"\n")
	a := &malformedKeyAdapter{Adapter: nativeAgeAliasReader("grok-build", home, true), before: func() { mustSync(t, c, []Adapter{nativeAgeAliasReader("grok-build", home, true)}, nil) }}
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("newer snapshot failed=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text LIKE '%newer concurrent valid content%'", id); got != 1 {
		t.Fatalf("newer message=%d", got)
	}
}

func TestMalformedIndexAlias(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	nativeAgeFixtures(t, home, "grok-build")
	c := nativeAgeMemory(t)
	mustSync(t, c, []Adapter{nativeAgeAliasReader("grok-build", home, true)}, nil)
	var id string
	if err := c.QueryRow("SELECT session_id FROM files WHERE path LIKE '%/recent%' LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	count := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1", id)
	path := filepath.Join(home, "sessions/%2Fwork/recent/chat_history.jsonl")
	kgAppend(t, path, kgJSON(t, nativeAgeMap{"type": "assistant", "content": "eventually recovered"})+"\n")
	bad := &malformedKeyAdapter{Adapter: nativeAgeAliasReader("grok-build", home, true)}
	mustSync(t, c, []Adapter{bad}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("failed=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1", id); got != count {
		t.Fatalf("retained messages=%d want %d", got, count)
	}
	mustSync(t, c, []Adapter{nativeAgeAliasReader("grok-build", home, true)}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("recovered=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text LIKE '%eventually recovered%'", id); got != 1 {
		t.Fatalf("recovered message=%d", got)
	}
}

type forcedMalformedResumeStore struct{ *malformedResumeStore }

func (*forcedMalformedResumeStore) ForceSync() bool { return true }

func TestMalformedIndexForcedSameMetadata(t *testing.T) {
	key := "/data/one/a"
	base := &resumeStore{transcripts: map[string][]string{key: {"first", "second"}}, token: 1}
	a := &malformedResumeStore{resumeStore: base}
	c := memoryIndex(t)
	mustSync(t, c, []Adapter{a}, nil)
	mustExec(t, c, "UPDATE mj_tool_actions_sessions SET refresh_failed=1 WHERE session_id='a'")
	a.malformed = true
	mustSync(t, c, []Adapter{&forcedMalformedResumeStore{a}}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id='a'"); got != 1 {
		t.Fatalf("failed forced parse cleared status=%d", got)
	}
}

func TestMalformedIndexFirstImportSameMetadataRepair(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions/2026/01/01/rollout-2026-01-01T10-00-00-abc.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	clean := `{"type":"session_meta","payload":{"cwd":"/repo"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"user_message","message":"first"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"user_message","message":"repaired"}}` + "\n"
	broken := []byte(clean)
	i := strings.LastIndex(clean, "\n{")
	if i < 0 {
		t.Fatal("missing row")
	}
	broken[i+1] = '!'
	stamp := time.Unix(1700000000, 0)
	if err := os.WriteFile(path, broken, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	initial, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	c := memoryIndex(t)
	adapter := CodexInHome(home)
	mustSync(t, c, []Adapter{adapter}, nil)
	id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", path)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("initial failure=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text='first'", id); got != 1 {
		t.Fatalf("readable=%d", got)
	}
	if err := os.WriteFile(path, []byte(clean), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	repaired, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if repaired.Size() != initial.Size() || repaired.ModTime().Unix() != initial.ModTime().Unix() {
		t.Fatal("repair changed the indexed metadata")
	}
	mustSync(t, c, []Adapter{adapter}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("repair failure=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text='repaired'", id); got != 1 {
		t.Fatalf("repaired=%d", got)
	}
}
