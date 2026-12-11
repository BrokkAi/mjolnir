package workerbin

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestClearWindowsProfileWorkerCommandPreservesProtectedPaths(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"skills/.system/keep", "skills/user/remove", "config.toml"} {
		path := filepath.Join(home, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	parsed, err := parseCli([]string{"hel", "worker", "clear-windows-profile", "--home", home, "--clear", "skills", "--clear", "config.toml", "--protected", "skills/.system"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runCommand(context.Background(), parsed.command, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "skills", ".system", "keep")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"skills/user", "config.toml"} {
		if _, err := os.Stat(filepath.Join(home, filepath.FromSlash(name))); !os.IsNotExist(err) {
			t.Fatalf("stale %s: %v", name, err)
		}
	}
}
