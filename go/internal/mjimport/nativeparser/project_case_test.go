// Port of the tests in brokk-sessionwiki 0.34.30 tests/project_case.rs.
//
// On a case-insensitive filesystem (NTFS, WSL's /mnt/<drive>, macOS by
// default) a shell can `cd` into the same directory spelled `apo` or `APO`,
// and each tool records what it was given. One project then split into
// case-variant rows: on the machine this was found, 14 groups, one of them
// 23 + 514 sessions.

package nativeparser

import (
	"fmt"
	"os"
	"path/filepath"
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
