package workerlaunch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestLegacyMemoryCandidateUsesWindowsTargetPaths(t *testing.T) {
	local := t.TempDir()
	seed := filepath.Join(local, "seed")
	profile := filepath.Join(local, "profile")
	if err := os.MkdirAll(seed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "MEMORY.md"), []byte("seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	memory := &core.ProjectMemoryLaunchConfig{
		Root:         `C:\Users\dev\profile\projects\one\memory`,
		BaselineRoot: `C:\Users\dev\profile\projects\one\.hel-memory-baseline`,
	}
	paths, err := stageLegacyCandidateMemory(memory, `C:/Users/dev/profile`, profile, seed, core.SshHostOsWindows)
	if err != nil {
		t.Fatal(err)
	}
	for _, relative := range paths {
		contents, err := os.ReadFile(filepath.Join(profile, filepath.FromSlash(relative), "MEMORY.md"))
		if err != nil || string(contents) != "seed" {
			t.Fatalf("%s: %q %v", relative, contents, err)
		}
	}
	memory.Root = `C:\Users\dev\profile-other\memory`
	if _, err := stageLegacyCandidateMemory(memory, `C:\Users\dev\profile`, profile, seed, core.SshHostOsWindows); err == nil {
		t.Fatal("accepted a sibling prefix")
	}
}
