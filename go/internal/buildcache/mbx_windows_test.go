package buildcache

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestLocalStorageVerbatimAppData(t *testing.T) {
	roaming, err := core.ExtendedLengthPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const local = `\\?\UNC\server\share\Local`
	env := map[string]string{"APPDATA": roaming, "LOCALAPPDATA": local}
	config := filepath.Join(roaming, "mbx", "config.toml")
	if err := os.Mkdir(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[target]\nroot = 'views/debug'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LocalStoragePathsForEnv(env, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{local + `\mbx`, local + `\mbx\views\debug`}; !slices.Equal(got, want) {
		t.Fatalf("storage paths = %q, want %q", got, want)
	}
}

// PathBuf::push resolves dot steps in a relative part appended to a valid
// verbatim drive or UNC base, stays on the base volume for a rooted part, and
// replaces the base for a part with its own prefix. Any other verbatim base
// keeps its text so the raw dot names it carries stay rejected downstream.
func TestPathJoinVerbatimWindows(t *testing.T) {
	for _, test := range []struct{ base, part, want string }{
		{`\\?\UNC\server\share\Local\mbx`, `../../alias`, `\\?\UNC\server\share\alias`},
		{`\\?\UNC\server\share\Local\mbx`, `./views/./debug`, `\\?\UNC\server\share\Local\mbx\views\debug`},
		{`\\?\UNC\server\share\Local`, `../../../../x`, `\\?\UNC\server\share\x`},
		{`\\?\C:\Users\a\mbx`, `../../alias`, `\\?\C:\Users\alias`},
		{`\\?\C:\Users\a\mbx`, `..\..\..\..\x`, `\\?\C:\x`},
		{`\\?\C:\Users\a\mbx\`, `views`, `\\?\C:\Users\a\mbx\views`},
		{`\\?\C:\Users\a\mbx`, `\other\..\x`, `\\?\C:\x`},
		{`\\?\UNC\server\share\Local`, `/other`, `\\?\UNC\server\share\other`},
		{`\\?\C:\Users\a\mbx`, `D:\x\..\y`, `D:\x\..\y`},
		{`\\?\C:\Users\a\mbx`, `\\?\D:\x\..\y`, `\\?\D:\x\..\y`},
		// Invalid raw verbatim bases keep their text, so canonicalization
		// still rejects them.
		{`\\?\C:\a\..\mbx`, `../x`, `\\?\C:\a\..\mbx\..\x`},
		{`\\?\C:\a/b`, `../x`, `\\?\C:\a/b\..\x`},
		{`\\?\GLOBALROOT\a\b`, `../x`, `\\?\GLOBALROOT\a\b\..\x`},
		// An ordinary base is not cleaned, and Windows reads either separator.
		{`C:\Users\a\mbx`, `../x`, `C:\Users\a\mbx\../x`},
	} {
		if got := pathJoin(test.base, test.part); got != test.want {
			t.Errorf("pathJoin(%q, %q) = %q, want %q", test.base, test.part, got, test.want)
		}
	}
}
