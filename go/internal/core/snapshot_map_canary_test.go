package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotMapDoesNotLeakImmutableIntoDownstreamArchive(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	list := exec.Command("go", "list", "-export", "-f", "{{.Export}}", "./internal/core/testdata/snapshotcanary")
	list.Dir = root
	list.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=")
	out, err := list.CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	nm := exec.Command("go", "tool", "nm", strings.TrimSpace(string(out)))
	nm.Dir = root
	symbols, err := nm.CombinedOutput()
	if err != nil {
		t.Fatalf("go tool nm: %v\n%s", err, symbols)
	}
	var found bool
	var leaks []string
	for _, line := range strings.Split(string(symbols), "\n") {
		if strings.Contains(line, "snapshotcanary.Exercise") {
			found = true
		}
		if strings.Contains(line, "benbjohnson/immutable") || strings.Contains(line, "SortedMap") {
			leaks = append(leaks, line)
		}
	}
	if !found {
		t.Fatal("go tool nm output lacks snapshotcanary.Exercise")
	}
	if len(leaks) != 0 {
		t.Fatalf("immutable symbols leaked into downstream archive:\n%s", strings.Join(leaks, "\n"))
	}
}
