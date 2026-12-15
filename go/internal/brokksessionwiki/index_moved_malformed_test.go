package brokksessionwiki

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func movedActionFixture(t *testing.T) (string, string, string, string) {
	t.Helper()
	home := t.TempDir()
	before := codexRollout(t, home, "sessions", codexGone, "original message")
	f, err := os.OpenFile(before, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"response_item","payload":{"type":"function_call","call_id":"call1","name":"shell","arguments":"{\"cmd\":\"echo original\"}"}}` + "\n" + `{"type":"response_item","payload":{"type":"function_call_output","call_id":"call1","output":"original result"}}` + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(before)
	if err != nil {
		t.Fatal(err)
	}
	after := filepath.Join(home, "archived_sessions", filepath.Base(before))
	return home, before, after, string(content)
}

func TestMalformedMovedCodexRetainsOriginalAndRetries(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		archived bool
		longer   bool
	}{{"mixed", false, false}, {"mixed", true, false}, {"mixed", false, true}, {"failed", false, false}} {
		t.Run(fmt.Sprintf("%s/archived=%t/longer=%t", tc.kind, tc.archived, tc.longer), func(t *testing.T) {
			home, before, after, original := movedActionFixture(t)
			if tc.longer {
				original += `{"type":"event_msg","payload":{"type":"user_message","message":"extra original"}}` + "\n"
				if err := os.WriteFile(before, []byte(original), 0600); err != nil {
					t.Fatal(err)
				}
			}
			c := codexHistoryIndex(t)
			adapters := codexHistoryAdapters(home)
			mustSync(t, c, adapters, nil)
			id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", before)
			tool := syncTestString(t, c, "SELECT tool_name FROM mj_tool_actions WHERE session_id=?1", id)
			stable := syncTestString(t, c, "SELECT stable_id FROM mj_tool_actions WHERE session_id=?1", id)
			if tool != "shell" || stable == "" {
				t.Fatalf("expected original shell action, got tool=%q id=%q", tool, stable)
			}
			codexAddTag(t, c, id, "release")
			if tc.archived {
				if err := archiveSession(c, before, id); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(after), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(before, after); err != nil {
				t.Fatal(err)
			}
			if tc.kind == "mixed" {
				// Same number of visible messages as the old transcript, but no valid action.
				broken := fmt.Sprintf(`{"type":"session_meta","payload":{"id":"%s","cwd":"/repo"}}`+"\n"+`{"type":"event_msg","payload":{"type":"user_message","message":"replacement one"}}`+"\n"+`{"type":"event_msg","payload":{"type":"user_message","message":"replacement two"}}`+"\n"+"{invalid\n", codexGone)
				if err := os.WriteFile(after, []byte(broken), 0600); err != nil {
					t.Fatal(err)
				}
				parsed, err := ParseSession(CodexArchivedIn(home), after)
				if err != nil || len(parsed.Messages) != 2 || !parsed.MalformedRecords {
					t.Fatalf("damaged messages: %+v, %v", parsed, err)
				}
			} else {
				adapters[1] = &refreshFailAdapter{Adapter: adapters[1], fail: true}
			}
			mustSync(t, c, adapters, nil)
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
				t.Fatalf("failed=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path=?1", after); got != 0 {
				t.Fatalf("damaged duplicate=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM archive WHERE session_id=?1", id); got != 1 {
				t.Fatalf("original archive=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1 AND text='original message'", id); got != 1 {
				t.Fatalf("original message=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM mj_tool_actions WHERE session_id=?1 AND tool_name=?2 AND stable_id=?3", id, tool, stable); got != 1 {
				t.Fatalf("original action identity=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM tags WHERE session_id=?1 AND tag='release'", id); got != 1 {
				t.Fatalf("original tag=%d", got)
			}
			if err := os.WriteFile(after, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			stamp := time.Unix(1600000000, 0)
			if err := os.Chtimes(after, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			adapters = codexHistoryAdapters(home)
			mustSync(t, c, adapters, int64Ptr(math.MaxInt64))
			newID := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", after)
			if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path=?1", before); got != 0 {
				t.Fatalf("old duplicate=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM mj_tool_actions WHERE session_id=?1 AND tool_name=?2 AND stable_id=?3", newID, tool, stable); got != 1 {
				t.Fatalf("recovered action identity=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM tags WHERE session_id=?1 AND tag='release'", newID); got != 1 {
				t.Fatalf("recovered tag=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", newID); got != 0 {
				t.Fatalf("recovered failure=%d", got)
			}
		})
	}
}

func TestMalformedCodexSecondLiveCopyDoesNotReplaceOriginal(t *testing.T) {
	home, before, after, _ := movedActionFixture(t)
	c := codexHistoryIndex(t)
	mustSync(t, c, codexHistoryAdapters(home), nil)
	id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", before)
	if err := os.MkdirAll(filepath.Dir(after), 0755); err != nil {
		t.Fatal(err)
	}
	broken := fmt.Sprintf(`{"type":"session_meta","payload":{"id":"%s","cwd":"/repo"}}`+"\n"+`{"type":"event_msg","payload":{"type":"user_message","message":"partial copy"}}`+"\n"+"{invalid\n", codexGone)
	if err := os.WriteFile(after, []byte(broken), 0600); err != nil {
		t.Fatal(err)
	}
	mustSync(t, c, codexHistoryAdapters(home), int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path=?1", after); got != 0 {
		t.Fatalf("old unseen live copy bypassed cutoff=%d", got)
	}
	mustSync(t, c, codexHistoryAdapters(home), nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("live original marked=%d", got)
	}
	if actionCount(t, c, id) != 1 {
		t.Fatal("live original action missing")
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path=?1", after); got != 1 {
		t.Fatalf("independent partial copy=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT w.refresh_failed FROM mj_tool_actions_sessions w JOIN files f ON f.session_id=w.session_id WHERE f.path=?1", after); got != 1 {
		t.Fatalf("copy partial=%d", got)
	}
}

type movedCodexStore struct {
	fakeStore
	fail bool
}

func (*movedCodexStore) Name() string { return "codex" }
func (a *movedCodexStore) ParseKey(key string) (*Session, error) {
	if a.fail {
		return nil, fmt.Errorf("unreadable history")
	}
	session := actionTestSession("moved-shared", key)
	session.Tool = "codex"
	return session, nil
}

func TestFailedMovedCodexSharedStore(t *testing.T) {
	home, before, _, _ := movedActionFixture(t)
	c := codexHistoryIndex(t)
	mustSync(t, c, []Adapter{CodexInHome(home)}, nil)
	id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", before)
	if err := archiveSession(c, before, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(before); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(home, "history", codexGone+".jsonl")
	a := &movedCodexStore{fakeStore: fakeStore{keys: []StoreKey{{Key: key, Token: 42}}, scope: strPtr(filepath.Dir(key) + string(filepath.Separator))}, fail: true}
	mustSync(t, c, []Adapter{a}, nil)
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("failed=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path=?1", key); got != 0 {
		t.Fatalf("duplicate=%d", got)
	}
	a.fail = false
	mustSync(t, c, []Adapter{a}, int64Ptr(math.MaxInt64))
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path=?1", key); got != 1 {
		t.Fatalf("repair=%d", got)
	}
}

func TestMalformedMovedCodexStaleGuard(t *testing.T) {
	home, before, after, _ := movedActionFixture(t)
	c := codexHistoryIndex(t)
	mustSync(t, c, []Adapter{CodexInHome(home)}, nil)
	id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", before)
	snapshot, err := knownRows(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(before); err != nil {
		t.Fatal(err)
	}
	newer := actionTestSession(id, before)
	newer.Tool = "codex"
	tx, err := c.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := indexOne(tx, newer, before, 700, 800, ToolOutputModeSummary, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = c.Begin()
	if err != nil {
		t.Fatal(err)
	}
	preserved, err := preserveMovedSnapshot(tx, after, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if !preserved {
		t.Fatal("newer valid snapshot not preserved")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
		t.Fatalf("newer snapshot marked=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM mj_tool_actions WHERE session_id=?1 AND tool_name='cargo'", id); got != 1 {
		t.Fatalf("newer action=%d", got)
	}
}

func TestMovedCodexStatFailureRetainsAndRepairs(t *testing.T) {
	for _, liveCopy := range []bool{false, true} {
		t.Run(fmt.Sprintf("live_copy=%t", liveCopy), func(t *testing.T) {
			home, before, after, _ := movedActionFixture(t)
			c := codexHistoryIndex(t)
			mustSync(t, c, []Adapter{CodexInHome(home)}, nil)
			id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", before)
			tool := syncTestString(t, c, "SELECT tool_name FROM mj_tool_actions WHERE session_id=?1", id)
			stable := syncTestString(t, c, "SELECT stable_id FROM mj_tool_actions WHERE session_id=?1", id)
			hidden := after + ".hidden"
			if !liveCopy {
				if err := os.MkdirAll(filepath.Dir(after), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(before, hidden); err != nil {
					t.Fatal(err)
				}
			}
			archived := &refreshPartialFiles{Adapter: CodexArchivedIn(home), paths: []string{after}}
			adapters := []Adapter{CodexInHome(home), archived}
			mustSync(t, c, adapters, nil)
			want := int64(1)
			if liveCopy {
				want = 0
			}
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != want {
				t.Fatalf("failure=%d want %d", got, want)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM mj_tool_actions WHERE session_id=?1 AND tool_name=?2 AND stable_id=?3", id, tool, stable); got != 1 {
				t.Fatalf("original action=%d", got)
			}
			if liveCopy {
				return
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM archive WHERE session_id=?1", id); got != 1 {
				t.Fatalf("archive=%d", got)
			}
			if err := os.Rename(hidden, after); err != nil {
				t.Fatal(err)
			}
			mustSync(t, c, adapters, int64Ptr(math.MaxInt64))
			newID := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", after)
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", newID); got != 0 {
				t.Fatalf("repair failure=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM mj_tool_actions WHERE session_id=?1 AND tool_name=?2 AND stable_id=?3", newID, tool, stable); got != 1 {
				t.Fatalf("repaired action=%d", got)
			}
		})
	}
}
