package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// GNU tar reports a file it could write only in part, and a pipe whose reader
// went away, in the same words. Only the file is a full disk (#2623). A file-size
// limit cuts the write short here, because filling a disk needs a mount.
func TestATarShortWriteIsAFullDiskOnlyForAFile(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "big.bin"), make([]byte, 3<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	const limit = "trap '' XFSZ; ulimit -f 501; "
	const closedPipe = " | { head -c 5000 >/dev/null; }"
	for _, c := range []struct {
		name, script string
		full         bool
		path         string
	}{
		{"extracted file", "tar -cf in.tar big.bin; mkdir out; " + limit + "tar -b 7 -C out -xf in.tar", true, ""},
		{"archive", limit + `tar -b 7 -cf "$PWD/out.tar" big.bin`, true, filepath.Join(directory, "out.tar")},
		{"closed pipe", "trap '' PIPE; tar -b 512 -cf - big.bin" + closedPipe, false, ""},
		{"closed pipe by device", "trap '' PIPE; tar -b 512 -cf /dev/stdout big.bin" + closedPipe, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			command := exec.Command("sh", "-c", c.script)
			command.Dir = directory
			command.Env = append(os.Environ(), "LC_ALL=C")
			output, _ := command.CombinedOutput() // A pipeline exits with its reader's status.
			text := string(output)
			if !strings.Contains(text, ": Wrote only ") {
				t.Fatalf("tar did not report a short write: %q", text)
			}
			if full := ReportsNoSpace(text); full != c.full {
				t.Errorf("full disk = %v, want %v: %q", full, c.full, text)
			}
			if path, ok := NoSpacePath(text); path != c.path || ok != (c.path != "") {
				t.Errorf("path = %q, %v, want %q: %q", path, ok, c.path, text)
			}
		})
	}
}
