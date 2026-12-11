package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClearWindowsProfileRejectsEscapingPathsBeforeRemovingAnything(t *testing.T) {
	home := t.TempDir()
	kept := filepath.Join(home, "keep")
	if err := os.WriteFile(kept, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ClearWindowsProfile(home, []string{"keep", "../outside"}, nil); err == nil {
		t.Fatal("escaping path accepted")
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("removed before validating paths: %v", err)
	}
}
