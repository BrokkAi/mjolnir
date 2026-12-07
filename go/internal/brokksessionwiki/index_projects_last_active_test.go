// Port of brokk-sessionwiki 0.34.30 tests/projects_last_active.rs.
//
// `projects` LAST is when a project was last worked in, the same clock the
// session list sorts by (`COALESCE(ended, started)`), not when its newest
// session happened to begin.

package brokksessionwiki

import (
	"fmt"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func qryLastActiveFresh(t *testing.T) *store.Connection {
	t.Helper()
	t.Setenv("SESSIONWIKI_DATA", t.TempDir())
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	qryExec(t, conn, "DELETE FROM files;")
	return conn
}

func qryLastActiveSeed(t *testing.T, conn store.Queryer, id, project, started string, ended *string) {
	t.Helper()
	qryExec(t, conn, `INSERT INTO files(path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
         VALUES (?1, 0, 0, ?2, 'claude-code', ?3, ?2, ?4, ?5, 1, 'main')`,
		fmt.Sprintf("/store/%s.jsonl", id), id, project, started, ended)
}

func TestALongSessionStillRunningMakesItsProjectTheLatest(t *testing.T) {
	conn := qryLastActiveFresh(t)
	text := func(value string) *string { return &value }
	// /proj/long: one session begun in May and worked in until yesterday.
	qryLastActiveSeed(t, conn, "long", "/proj/long", "2026-05-01T09:00:00+00:00", text("2026-10-01T18:00:00+00:00"))
	// /proj/short: one short session in September.
	qryLastActiveSeed(t, conn, "short", "/proj/short", "2026-09-20T09:00:00+00:00", text("2026-09-20T10:00:00+00:00"))
	// A session with no recorded end still counts by its start.
	qryLastActiveSeed(t, conn, "open", "/proj/open", "2026-09-25T09:00:00+00:00", nil)

	projects, err := Projects(conn)
	qryMust(t, err)
	find := func(project string) ProjectRow {
		t.Helper()
		index := slices.IndexFunc(projects, func(p ProjectRow) bool { return p.Project == project })
		if index < 0 {
			t.Fatalf("no project %s in %v", project, projects)
		}
		return projects[index]
	}
	long := find("/proj/long")
	if long.Newest == nil || *long.Newest != "2026-10-01T18:00:00+00:00" {
		t.Fatalf("LAST is when the project was last worked in: %v", long.Newest)
	}
	open := find("/proj/open")
	if open.Newest == nil || *open.Newest != "2026-09-25T09:00:00+00:00" {
		t.Fatalf("got %v", open.Newest)
	}
	order := []string{}
	for _, p := range projects {
		order = append(order, p.Project)
	}
	if !slices.Equal(order, []string{"/proj/long", "/proj/open", "/proj/short"}) {
		t.Fatalf("equally busy projects are ordered by last activity: %v", order)
	}
}
