// Port of brokk-sessionwiki 0.34.30 tests/account_badge.rs.
//
// swapdex integration: sessions are attributed to the account profile active
// when they started, by reading swapdex's switch timeline read-only. No
// timeline -> account stays null. Field is part of the --json contract.

package brokksessionwiki

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func accountBadgeFresh(t *testing.T) *store.Connection {
	t.Helper()
	t.Setenv("SESSIONWIKI_DATA", t.TempDir())
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Exec(`DELETE FROM files; DELETE FROM messages; DELETE FROM tags;
         DELETE FROM notes; DELETE FROM archive;`); err != nil {
		t.Fatal(err)
	}
	return conn
}

func accountBadgeSeed(t *testing.T, conn *store.Connection, id, tool string, started *string) {
	t.Helper()
	if _, err := conn.Exec(
		`INSERT OR REPLACE INTO files
         (path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
         VALUES (?1,0,0,?2,?3,'/proj/api','fix auth bug',?4,?4,2,'main')`,
		"/abs/"+id+".jsonl", id, tool, *started,
	); err != nil {
		t.Fatal(err)
	}
}

func accountBadgeAccount(t *testing.T, rows []SessionRow, id string) *string {
	t.Helper()
	for _, row := range rows {
		if row.SessionID == id {
			return row.Account
		}
	}
	t.Fatalf("no row %s", id)
	return nil
}

func TestRowsCarryTheActiveAccountFromTheSwapdexTimeline(t *testing.T) {
	conn := accountBadgeFresh(t)
	// Switch to 'work' at t=1000, to 'personal' at t=2000 (codex only).
	timeline := filepath.Join(t.TempDir(), "sessionwiki-test-acct-attr-timeline.jsonl")
	if err := os.WriteFile(timeline, []byte(
		"{\"ts\":1000,\"tool\":\"codex\",\"account\":\"work\",\"action\":\"use\"}\n"+
			"{\"ts\":2000,\"tool\":\"codex\",\"account\":\"personal\",\"action\":\"use\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SESSIONWIKI_SWAPDEX_TIMELINE", timeline)

	t1500, t2500, t500 := accountAt(1500), accountAt(2500), accountAt(500)
	accountBadgeSeed(t, conn, "s-mid", "codex", t1500)          // -> work
	accountBadgeSeed(t, conn, "s-new", "codex", t2500)          // -> personal
	accountBadgeSeed(t, conn, "s-old", "codex", t500)           // predates switches -> null
	accountBadgeSeed(t, conn, "s-claude", "claude-code", t2500) // no claude events -> null

	rows, err := Recent(conn, 10, nil, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := accountBadgeAccount(t, rows, "s-mid"); got == nil || *got != "work" {
		t.Fatalf("s-mid: got %v", accountDerefOr(got, "<nil>"))
	}
	if got := accountBadgeAccount(t, rows, "s-new"); got == nil || *got != "personal" {
		t.Fatalf("s-new: got %v", accountDerefOr(got, "<nil>"))
	}
	if got := accountBadgeAccount(t, rows, "s-old"); got != nil {
		t.Fatalf("predates every switch: got %q", *got)
	}
	if got := accountBadgeAccount(t, rows, "s-claude"); got != nil {
		t.Fatalf("other tool's events never bleed over: got %q", *got)
	}

	// JSON contract: the field is named `account` (null when unknown).
	encoded, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	j := string(encoded)
	if !strings.Contains(j, `"account":"work"`) {
		t.Fatal(j)
	}
	if !strings.Contains(j, `"account":null`) {
		t.Fatal(j)
	}
}

func TestServeOffBoundaryClearsBadgesUntilLaterRestore(t *testing.T) {
	conn := accountBadgeFresh(t)
	timeline := filepath.Join(t.TempDir(), "timeline.jsonl")
	if err := os.WriteFile(timeline, []byte(
		"{\"ts\":1000,\"tool\":\"codex\",\"account\":\"payer\",\"action\":\"serve\"}\n"+
			"{\"ts\":2000,\"tool\":\"codex\",\"account\":\"\",\"action\":\"serve-off\"}\n"+
			"{\"ts\":3000,\"tool\":\"codex\",\"account\":\"home\",\"action\":\"restore\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SESSIONWIKI_SWAPDEX_TIMELINE", timeline)

	for _, c := range []struct {
		id string
		ts int64
	}{{"during-serve", 1500}, {"after-off", 2500}, {"after-restore", 3500}} {
		accountBadgeSeed(t, conn, c.id, "codex", accountAt(c.ts))
	}
	rows, err := Recent(conn, 10, nil, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := accountBadgeAccount(t, rows, "during-serve"); got == nil || *got != "payer" {
		t.Fatalf("during-serve: got %v", accountDerefOr(got, "<nil>"))
	}
	if got := accountBadgeAccount(t, rows, "after-off"); got != nil {
		t.Fatalf("after-off: got %q", *got)
	}
	if got := accountBadgeAccount(t, rows, "after-restore"); got == nil || *got != "home" {
		t.Fatalf("after-restore: got %v", accountDerefOr(got, "<nil>"))
	}
}

func TestNoTimelineMeansNullAccounts(t *testing.T) {
	// An absent timeline file.
	t.Setenv("SESSIONWIKI_SWAPDEX_TIMELINE", filepath.Join(t.TempDir(), "sessionwiki-test-acct-none.jsonl"))
	conn := accountBadgeFresh(t)
	accountBadgeSeed(t, conn, "s1", "codex", accountAt(1500))
	rows, err := Recent(conn, 10, nil, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("no rows")
	}
	if rows[0].Account != nil {
		t.Fatalf("got %q", *rows[0].Account)
	}
}
