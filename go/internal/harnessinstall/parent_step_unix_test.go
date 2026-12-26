//go:build unix

package harnessinstall

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A HOME or GROK_HOME with a `..` after a link names the parent of the link's
// target, as the system resolves it; a harness installed there must be found.
func TestNativeHarnessAndAntigravityLookupsStepOutOfALinkAsTheSystemDoes(t *testing.T) {
	root, err := core.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{"A", "B/sub", "B/.local/bin", "B/grok-home/bin"} {
		if err := os.MkdirAll(filepath.Join(root, directory), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "B", "sub"), filepath.Join(root, "A", "link")); err != nil {
		t.Fatal(err)
	}
	for _, program := range []string{"B/.local/bin/copilot", "B/.local/bin/agy", "B/grok-home/bin/grok"} {
		if err := os.WriteFile(filepath.Join(root, program), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	named := filepath.Join(root, "A", "link") + "/.."
	tools := t.TempDir()

	for _, tc := range []struct {
		name        string
		harness     core.HarnessKind
		environment map[string]string
	}{
		{"copilot under HOME", core.HarnessKindCopilot, map[string]string{"PATH": tools, "HOME": named}},
		{"grok under GROK_HOME", core.HarnessKindGrok, map[string]string{"PATH": tools, "HOME": t.TempDir(), "GROK_HOME": named + "/grok-home"}},
	} {
		if ok, err := targetNativeHarnessIsAvailable(tc.harness, tc.environment); err != nil || !ok {
			t.Errorf("%s: targetNativeHarnessIsAvailable = %v, %v; want true", tc.name, ok, err)
		}
	}

	program, found, err := FindAntigravityProgram(context.Background(), map[string]string{"PATH": tools, "HOME": named})
	if err != nil || !found || program != filepath.Join(root, "B", ".local", "bin", "agy") {
		t.Errorf("FindAntigravityProgram = %q, %v, %v; want agy under B", program, found, err)
	}
}
