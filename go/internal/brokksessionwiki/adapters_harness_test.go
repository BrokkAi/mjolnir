// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/harness.rs.

package brokksessionwiki

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestEmptyOrPlainProjectIsUnlabeled(t *testing.T) {
	if label, ok := DetectHarness(""); ok {
		t.Fatalf("got %q", label)
	}
	if label, ok := DetectHarness("/tmp/sessionwiki-no-such-dir-xyz"); ok {
		t.Fatalf("got %q", label)
	}
}

func TestDetectsOmcFromTheOrchestrationDir(t *testing.T) {
	base := filepath.Join(t.TempDir(), fmt.Sprintf("sw-omc-%d", os.Getpid()))
	if err := os.MkdirAll(filepath.Join(base, ".omc"), 0o755); err != nil {
		t.Fatal(err)
	}
	label, ok := DetectHarness(base)
	if !ok || label != "oh-my-claudecode" {
		t.Fatalf("got %q, %v", label, ok)
	}
}

func TestDiscussingAHarnessInThePathIsNotARun(t *testing.T) {
	// A project path that merely contains the tool's name (no .omc/.omo dir)
	// must not be tagged - the dir is the only signal.
	base := filepath.Join(t.TempDir(), fmt.Sprintf("sw-oh-my-codex-talk-%d", os.Getpid()))
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if label, ok := DetectHarness(base); ok {
		t.Fatalf("got %q", label)
	}
}
