package targets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func isolatedChildEnv(test *IsolatedTest, name string) (string, bool) {
	for _, entry := range test.environment() {
		key, value, _ := strings.Cut(entry, "=")
		if key == name {
			return value, true
		}
	}
	return "", false
}

// Hard-won: #2116: an isolated child inherited the host's MJ_CONFIG_DIR and
// loaded the host's real config.toml.
func TestIsolatedTestDoesNotInheritTheHostConfigDir(t *testing.T) {
	host := t.TempDir()
	t.Setenv("MJ_CONFIG_DIR", host)

	test := NewIsolatedTest("TestDoesNotMatter")
	defer test.removeConfigDir()
	if child, _ := isolatedChildEnv(test, IsolatedTestChildEnv); child != "1" {
		t.Fatalf("child marker = %q, want 1", child)
	}
	child, ok := isolatedChildEnv(test, "MJ_CONFIG_DIR")
	if !ok {
		t.Fatal("child has no MJ_CONFIG_DIR")
	}
	if child == host {
		t.Fatalf("child inherited the host configuration directory %s", host)
	}
	entries, err := os.ReadDir(child)
	if err != nil {
		t.Fatalf("child configuration directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("child configuration directory holds %d entries, want none", len(entries))
	}

	explicit := filepath.Join(t.TempDir(), "explicit")
	test.Env("MJ_CONFIG_DIR", explicit)
	if child, _ := isolatedChildEnv(test, "MJ_CONFIG_DIR"); child != explicit {
		t.Fatalf("explicit MJ_CONFIG_DIR = %s, want %s", child, explicit)
	}

	store := t.TempDir()
	test.IsolatedStore(store)
	want := filepath.Join(store, "config")
	if child, _ := isolatedChildEnv(test, "MJ_CONFIG_DIR"); child != want {
		t.Fatalf("IsolatedStore MJ_CONFIG_DIR = %s, want %s", child, want)
	}
}
