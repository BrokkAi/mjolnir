// Port of the tests in brokk-sessionwiki 0.34.30 tests/project_case.rs.
//
// On a case-insensitive filesystem (NTFS, WSL's /mnt/<drive>, macOS by
// default) a shell can `cd` into the same directory spelled `apo` or `APO`,
// and each tool records what it was given. One project then split into
// case-variant rows: on the machine this was found, 14 groups, one of them
// 23 + 514 sessions.

package brokksessionwiki

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// caseInsensitive is whether dir's filesystem resolves a name in another
// case.
func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "CaseProbe"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dir, "caseprobe"))
	return err == nil
}

// skipUnlessRespelled skips a test of the respelling on a case-sensitive
// filesystem, where ProjectKey does none.
func skipUnlessRespelled(t *testing.T, base string) {
	t.Helper()
	if !caseInsensitive(t, base) {
		t.Skipf("%s is case-sensitive", base)
	}
}

// recordedVariant is base/tail as a tool may record that directory: tail in
// another case, `/` between components, and on Windows a lower-case drive
// letter (`c:/Users/...`). Elsewhere base has no volume and `/` already
// separates it, so the variant is base + "/" + tail.
func recordedVariant(base, tail string) string {
	volume := filepath.VolumeName(base)
	return strings.ToLower(volume) + filepath.ToSlash(base[len(volume):]) + "/" + tail
}

// caseScratch is a canonical scratch directory. SESSIONWIKI_CASE_DIR lets a
// Linux run point this at a drvfs mount.
func caseScratch(t *testing.T) string {
	t.Helper()
	parent := os.Getenv("SESSIONWIKI_CASE_DIR")
	if parent == "" {
		parent = t.TempDir()
	}
	root, err := os.MkdirTemp(parent, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	base, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return base
}

func TestACaseVariantOfAnExistingDirectoryTakesItsOnDiskCase(t *testing.T) {
	base := caseScratch(t)
	if err := os.MkdirAll(filepath.Join(base, "MyProject/APO"), 0o755); err != nil {
		t.Fatal(err)
	}
	skipUnlessRespelled(t, base)
	variant := recordedVariant(base, "myproject/apo")
	if got, want := ProjectKey(variant), filepath.Join(base, "MyProject", "APO"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAPathSpelledAsOnDiskOrMissingIsLeftAlone(t *testing.T) {
	base := caseScratch(t)
	if err := os.MkdirAll(filepath.Join(base, "Exact"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Spelled as on disk, which on Windows separates components with `\`.
	exact := filepath.Join(base, "Exact")
	if got := ProjectKey(exact); got != exact {
		t.Fatalf("got %q, want %q", got, exact)
	}
	// Gone from disk: nothing to compare against, so it stays as recorded.
	gone := fmt.Sprintf("%s/Deleted/Project", base)
	if got := ProjectKey(gone); got != gone {
		t.Fatalf("got %q, want %q", got, gone)
	}
	// Not a filesystem path at all.
	if got := ProjectKey("relative/dir"); got != "relative/dir" {
		t.Fatalf("got %q", got)
	}
	if got := ProjectKey(""); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestTwoDirectoriesThatDifferOnlyInCaseAreNotMerged(t *testing.T) {
	base := caseScratch(t)
	if caseInsensitive(t, base) {
		t.Skipf("%s cannot hold both spellings", base)
	}
	for _, name := range []string{"Proj", "proj"} {
		if err := os.MkdirAll(filepath.Join(base, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"Proj", "proj"} {
		p := filepath.Join(base, name)
		if got := ProjectKey(p); got != p {
			t.Fatalf("got %q, want %q", got, p)
		}
	}
	// A spelling that does not exist here is another (perhaps deleted)
	// project, not this one: it must not be folded into `Only`.
	if err := os.MkdirAll(filepath.Join(base, "Only"), 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "only")
	if got := ProjectKey(other); got != other {
		t.Fatalf("got %q, want %q", got, other)
	}
}

// Rows indexed before this fix keep their variant spelling until something
// respells them; the first open after upgrading does, once.
func TestOpeningAnIndexRespellsVariantsRecordedBeforeTheFix(t *testing.T) {
	base := caseScratch(t)
	if err := os.MkdirAll(filepath.Join(base, "MyProject/APO"), 0o755); err != nil {
		t.Fatal(err)
	}
	skipUnlessRespelled(t, base)
	t.Setenv("SESSIONWIKI_DATA", t.TempDir())
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(base, "MyProject", "APO")
	variant := recordedVariant(base, "myproject/apo")
	for _, row := range [][2]string{{"a", real}, {"b", variant}, {"c", variant}} {
		mustExec(t, conn,
			`INSERT INTO files(path, mtime, size, session_id, tool, project, title, started, msg_count, kind)
             VALUES (?1, 0, 0, ?2, 'codex', ?3, ?2, '2026-09-01T00:00:00+00:00', 1, 'main')`,
			fmt.Sprintf("/store/%s.jsonl", row[0]), row[0], row[1])
	}
	// As an index written by an older version: its rows were checked under
	// the mark of the rule that left Windows paths as recorded, never by
	// this one.
	mustExec(t, conn, "DELETE FROM meta WHERE key = 'project_spelling_upto'")
	mustExec(t, conn, "INSERT OR REPLACE INTO meta(key, value) SELECT 'project_case_upto', max(rowid) FROM files")
	conn.Close()

	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	projects, err := Projects(conn)
	if err != nil {
		t.Fatal(err)
	}
	type named struct {
		project  string
		sessions int64
	}
	var names []named
	for _, p := range projects {
		names = append(names, named{p.Project, p.Sessions})
	}
	if !slices.Equal(names, []named{{real, 3}}) {
		t.Fatalf("%v", names)
	}
}

// The same late-writer gap for project spelling: a row an older binary writes
// after the first open must still be respelled on the next one.
func TestAVariantWrittenAfterThePassIsRespelledOnTheNextOpen(t *testing.T) {
	base := caseScratch(t)
	if err := os.MkdirAll(filepath.Join(base, "MyProject/APO"), 0o755); err != nil {
		t.Fatal(err)
	}
	skipUnlessRespelled(t, base)
	t.Setenv("SESSIONWIKI_DATA", t.TempDir())
	// The first open checks an existing row and records how far it got.
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn,
		`INSERT INTO files(path, mtime, size, session_id, tool, project, title, started, msg_count, kind)
         VALUES ('/store/earlier.jsonl', 0, 0, 'earlier', 'codex', '/other', 'e', '2026-09-01T00:00:00+00:00', 1, 'main')`)
	conn.Close()
	again, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
	real := filepath.Join(base, "MyProject", "APO")
	variant := recordedVariant(base, "myproject/apo")
	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn,
		`INSERT INTO files(path, mtime, size, session_id, tool, project, title, started, msg_count, kind)
         VALUES ('/store/late.jsonl', 0, 0, 'late', 'codex', ?1, 'late', '2026-09-01T00:00:00+00:00', 1, 'main')`, variant)
	conn.Close()

	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	project := syncTestString(t, conn, "SELECT project FROM files WHERE session_id = 'late'")
	if project != real {
		t.Fatalf("a late write from an older binary was never respelled: %q", project)
	}
}
