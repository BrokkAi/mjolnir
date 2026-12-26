//go:build unix

package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The system follows a link before it steps out with `..`, so two
// spellings of one database share its cache key and its init lock, and a
// spelling that only reads like another database's does not, whether the
// directory exists yet or not.
func TestSchemaCacheKeyStepsOutOfALinkAsTheSystemDoes(t *testing.T) {
	root, err := core.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	for _, dir := range []string{"A", "B/sub"} {
		if err := os.MkdirAll(at(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(at("B", "sub"), at("A", "link")); err != nil {
		t.Fatal(err)
	}
	link := at("A", "link")
	for _, tc := range []struct{ name, spelled, same, other string }{
		{"existing directory", link + "/../mj.sqlite3", at("B", "mj.sqlite3"), at("A", "mj.sqlite3")},
		{"directory not made yet", link + "/../new/mj.sqlite3", at("B", "new", "mj.sqlite3"), at("A", "new", "mj.sqlite3")},
	} {
		key := schemaCacheKey(tc.spelled)
		if want := schemaCacheKey(tc.same); key != want {
			t.Errorf("%s: schemaCacheKey(%q) = %q, want %q", tc.name, tc.spelled, key, want)
		}
		if other := schemaCacheKey(tc.other); key == other {
			t.Errorf("%s: schemaCacheKey(%q) = %q, the key of %q", tc.name, tc.spelled, key, tc.other)
		}
	}
}
