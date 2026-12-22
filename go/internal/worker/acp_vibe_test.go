package worker

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BurntSushi/toml"
)

// Hard-won: 28f8631814: a workspace opened through a Windows junction was not trusted.
func TestVibeWorkspaceTrustResolvesLinksAndReplacesOldPaths(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	workspace := filepath.Join(root, "worktree")
	additional := filepath.Join(workspace, "linked worktree")
	for _, path := range []string{workspace, additional} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "alias")
	if err := core.InstallDirectoryLink(workspace, link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "trusted_folders.toml")
	if err := os.WriteFile(path, []byte("trusted = ['old']\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := LaunchSpec{
		Harness:               core.HarnessKindVibe,
		Environment:           map[string]string{"VIBE_HOME": home},
		Cwd:                   link,
		AdditionalDirectories: []string{workspace, "linked worktree", "removed worktree"},
	}
	if err := stageVibeWorkspaceTrust(&spec); err != nil {
		t.Fatal(err)
	}
	var file struct {
		Trusted []string
	}
	if _, err := toml.DecodeFile(path, &file); err != nil {
		t.Fatal(err)
	}
	want := []string{workspace, additional}
	for i, dir := range want {
		resolved, err := core.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		want[i] = resolved
	}
	if !slices.Equal(file.Trusted, want) {
		t.Fatalf("trusted paths = %q, want %q", file.Trusted, want)
	}
}
