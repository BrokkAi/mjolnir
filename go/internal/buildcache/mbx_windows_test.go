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
	for _, base := range []string{roaming, local} {
		config, ok := LocalStorageConfigPathForEnv(map[string]string{"APPDATA": base})
		if !ok || config != base+`\mbx\config.toml` {
			t.Fatalf("config for %q = %q, %v", base, config, ok)
		}
	}
	config := filepath.Join(roaming, "mbx", "config.toml")
	if err := os.Mkdir(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[target]\nroot = 'views/debug'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LocalStoragePathsForEnv(env, false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{local + `\mbx`, local + `\mbx\views\debug`}; !slices.Equal(got, want) {
		t.Fatalf("storage paths = %q, want %q", got, want)
	}
}
