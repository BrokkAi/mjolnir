package brokksessionwiki

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// A tool can record a directory under its 8.3 short name (the runner's
// temporary directory is `C:\Users\RUNNER~1\...`); that is the same project
// as its long spelling, and keys as the long one.
func TestAShortNameSpellingKeysAsTheLongName(t *testing.T) {
	base := caseScratch(t)
	long := filepath.Join(base, "A Long Project Directory")
	if err := os.MkdirAll(long, 0o755); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(long)
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]uint16, windows.MAX_PATH)
	n, err := windows.GetShortPathName(name, &buffer[0], uint32(len(buffer)))
	if err != nil || n == 0 || int(n) >= len(buffer) {
		t.Fatalf("short name of %s: %d, %v", long, n, err)
	}
	short := windows.UTF16ToString(buffer[:n])
	if short == long {
		t.Skipf("the volume of %s records no 8.3 short names (fsutil 8dot3name)", long)
	}
	for _, recorded := range []string{short, filepath.ToSlash(short)} {
		if got := ProjectKey(recorded); got != long {
			t.Errorf("ProjectKey(%q) = %q, want %q", recorded, got, long)
		}
	}
}
