//go:build windows

package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenameWithPOSIXSemanticsLongPath(t *testing.T) {
	root := t.TempDir()
	for len(root) < 300 {
		root = filepath.Join(root, strings.Repeat("longpath", 8))
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	from, to := filepath.Join(root, "temp"), filepath.Join(root, "record")
	if err := os.WriteFile(from, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	held, err := openForReading(to)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err = renameWithPOSIXSemantics(from, to); err != nil {
		t.Fatal(err)
	}
	body, err := ReadSharedFile(to)
	if err != nil || string(body) != "new" {
		t.Fatalf("record %q: %v", body, err)
	}
}
