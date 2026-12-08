package core

import (
	"errors"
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
	// Ignore both inherited and persisted compiler flags: disabled inlining
	// would hide a missing noinline directive from this canary.
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, "GOFLAGS") && !strings.EqualFold(key, "GOENV") && !strings.EqualFold(key, "CGO_ENABLED") {
			list.Env = append(list.Env, entry)
		}
	}
	list.Env = append(list.Env, "GOENV=off", "GOFLAGS=", "CGO_ENABLED=0")
	out, err := list.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("go list: %v\n%s", err, exitErr.Stderr)
		}
		t.Fatalf("go list: %v", err)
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
