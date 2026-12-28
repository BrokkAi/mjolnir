//go:build unix

package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// parentStepFixture makes `A/link -> B/sub` and returns the path `A/link/..`,
// which the system resolves to B while filepath.Join removes it as text and
// gets A, with B.
func parentStepFixture(t *testing.T) (named, b string) {
	t.Helper()
	root, err := core.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b = filepath.Join(root, "B")
	for _, directory := range []string{filepath.Join(root, "A"), filepath.Join(b, "sub")} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(b, "sub"), filepath.Join(root, "A", "link")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "A", "link") + "/..", b
}

// A HOME or XDG_CONFIG_HOME with a `..` after a link names the parent of the
// link's target, so the paths joined under it must be built from that parent.
func TestSessionPathsUnderAHomeStepOutOfALinkAsTheSystemDoes(t *testing.T) {
	named, b := parentStepFixture(t)

	for _, tc := range []struct {
		name        string
		environment map[string]string
		savedHome   *string
		want        []string
	}{
		{"HOME in the environment", map[string]string{"HOME": named}, nil,
			[]string{filepath.Join(b, ".config/git/config"), filepath.Join(b, ".gitconfig")}},
		{"HOME saved by the worker", map[string]string{}, &named,
			[]string{filepath.Join(b, ".config/git/config"), filepath.Join(b, ".gitconfig")}},
		{"XDG_CONFIG_HOME", map[string]string{"HOME": b, "XDG_CONFIG_HOME": named},
			nil, []string{filepath.Join(b, "git/config")}},
	} {
		root := t.TempDir()
		paths := newGithubCliPaths(root)
		if err := configureGitConfigFile(t.Context(), root, tc.environment, &paths, tc.savedHome, nil); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		body, err := os.ReadFile(paths.gitConfig)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range tc.want {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s: session Git configuration lacks include %s:\n%s", tc.name, want, body)
			}
		}
	}

	// The default Claude instructions to exclude are the ones the harness reads.
	userHome, ok := homeFromEnvironment(map[string]string{"HOME": named})
	if !ok {
		t.Fatal("no home")
	}
	login := t.TempDir()
	root := filepath.Join(login, "worker")
	profile := filepath.Join(root, "profile")
	subagentsMust(t, os.MkdirAll(profile, 0o777))
	subagentsMust(t, excludeDefaultClaudeInstructions(root, "session", profile, &userHome))
	settings := subagentsJSONFile(t, filepath.Join(profile, "settings.json"))
	if excludes, _ := settings["claudeMdExcludes"].([]any); len(excludes) != 1 || excludes[0] != filepath.Join(b, ".claude/CLAUDE.md") {
		t.Errorf("claudeMdExcludes = %v, want %s", settings["claudeMdExcludes"], filepath.Join(b, ".claude/CLAUDE.md"))
	}

	// The mbx configuration is linked where mbx looks for it.
	shared := t.TempDir()
	if err := os.WriteFile(filepath.Join(shared, "config.toml"), []byte("[target]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		environment map[string]string
		want        string
	}{
		{"HOME", map[string]string{"HOME": named}, filepath.Join(b, ".config/mbx/config.toml")},
		{"XDG_CONFIG_HOME", map[string]string{"XDG_CONFIG_HOME": named}, filepath.Join(b, "mbx/config.toml")},
	} {
		tc.environment["MJ_MBX_CONFIG_DIR"] = shared
		if err := linkBuildCacheConfiguration(context.Background(), tc.environment); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, err := os.Stat(tc.want); err != nil {
			t.Errorf("%s: mbx configuration link: %v", tc.name, err)
		}
	}
}
