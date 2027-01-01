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
		// Reviewer exclusions must not change the primary session's trust.
		ToolCacheDirectories: []string{additional},
	}
	if err := stageVibeProfile(&spec); err != nil {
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

func TestVibeDecisionToolReload(t *testing.T) {
	root := t.TempDir()
	bridge := filepath.Join(root, "bridge.json")
	home := filepath.Join(root, "profiles", "session")
	dir := filepath.Join(home, "config.d")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(dir, "user.toml")
	const original = "disabled_tools = ['bash']\n"
	if err := os.WriteFile(user, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	spec := LaunchSpec{
		Harness: core.HarnessKindVibe, BridgeSpecPath: &bridge, Cwd: root,
		Environment: map[string]string{"VIBE_HOME": home, "MJ_SESSION_ID": "session"},
	}
	path := filepath.Join(dir, "mjolnir-session.toml")
	stage := func(id string, socket *SubagentMcpSocket, disabled bool) {
		t.Helper()
		spec.Environment["MJ_SESSION_ID"] = id
		spec.SubagentMCPSocket = socket
		if err := stageVibeProfile(&spec); err != nil {
			t.Fatal(err)
		}
		if disabled {
			var config struct {
				Disabled []string `toml:"disabled_tools"`
			}
			if _, err := toml.DecodeFile(path, &config); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(config.Disabled, []string{"ask_user_question"}) {
				t.Fatalf("disabled tools = %q", config.Disabled)
			}
		} else if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected no session configuration, stat error = %v", err)
		}
		if data, err := os.ReadFile(user); err != nil || string(data) != original {
			t.Fatalf("user configuration = %q, error = %v", data, err)
		}
	}
	parent := &SubagentMcpSocket{Role: core.SubagentMcpRoleParent}
	stage("other", parent, false)
	stage("session", parent, true)
	stage("session", parent, true)
	stage("other", nil, true)
	stage("session", &SubagentMcpSocket{Role: core.SubagentMcpRoleChild}, false)
	stage("session", &SubagentMcpSocket{Role: core.SubagentMcpRoleMessageOnly}, true)
	stage("session", nil, false)
}

func TestVibePreservesConflictingSessionConfiguration(t *testing.T) {
	for _, conflict := range []string{"config.d", "config.d/mjolnir-session.toml", "config.d/mjolnir-session.toml/user.toml"} {
		t.Run(conflict, func(t *testing.T) {
			root := t.TempDir()
			bridge := filepath.Join(root, "bridge.json")
			home := filepath.Join(root, "profiles", "session")
			path := filepath.Join(home, conflict)
			const original = "disabled_tools = ['bash']\n"
			if err := core.AtomicWrite(path, []byte(original)); err != nil {
				t.Fatal(err)
			}
			spec := LaunchSpec{
				Harness: core.HarnessKindVibe, BridgeSpecPath: &bridge, Cwd: root,
				Environment: map[string]string{"VIBE_HOME": home, "MJ_SESSION_ID": "session"},
			}
			for _, socket := range []*SubagentMcpSocket{{Role: core.SubagentMcpRoleParent}, nil} {
				spec.SubagentMCPSocket = socket
				if err := stageVibeProfile(&spec); err != nil {
					t.Errorf("conflicting configuration blocked startup: %v", err)
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != original {
					t.Errorf("socket %v: user configuration = %q, error = %v", socket, data, err)
				}
			}
		})
	}
}
