//go:build windows

package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsClaudeProfileRegistersIntegrations(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, ".local", "share", "hel", "workers", "session")
	home := filepath.Join(base, ".local", "share", "hel", "profiles", "session")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if !privateStagedHome(root, "session", home) {
		t.Fatal("fixture is not recognized as the private staged home")
	}
	for _, name := range []string{"settings.json", ".claude.json"} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	config := launchConfig(home)
	config.SessionID = "session"
	config.Harness = core.HarnessKindClaude
	config.Environment = map[string]string{core.HarnessKindClaude.HomeEnv(): home}
	config.GithubSubscribe = true
	role := core.SubagentMcpRoleParent
	registered, boundary, _, err := applyProfileConfiguration(context.Background(), root, &config,
		profileCapabilities{subagentRole: &role, reviewTools: true}, map[string]string{}, gitHarnessSandbox{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !registered || !boundary {
		t.Fatalf("integration availability: MCP=%v hook=%v", registered, boundary)
	}
	if got := steeringDeliveryModeForHarness(core.HarnessKindClaude, boundary); got != SteeringDeliveryModeHookPostToolBatch {
		t.Fatalf("steering mode = %v", got)
	}
	settings, err := os.ReadFile(filepath.Join(home, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(settings), "mailbox-hook") || !strings.Contains(string(settings), "hel.exe") {
		t.Fatalf("Claude mailbox hook is missing: %s", settings)
	}
	profile, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(profile), "mj-agents") {
		t.Fatalf("Claude agent registration missing: %s", profile)
	}

}

func TestWindowsCodexAndKimiProfilesRegisterIntegrations(t *testing.T) {
	for _, harness := range []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindKimi} {
		t.Run(harness.ID(), func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, ".local", "share", "hel", "workers", "session")
			home := filepath.Join(base, ".local", "share", "hel", "profiles", "session")
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			if !privateStagedHome(root, "session", home) {
				t.Fatal("private profile fixture not recognized")
			}
			config := launchConfig(home)
			config.SessionID = "session"
			config.Harness = harness
			config.Environment = map[string]string{harness.HomeEnv(): home}
			config.GithubSubscribe = true
			role := core.SubagentMcpRoleParent
			registered, boundary, _, err := applyProfileConfiguration(context.Background(), root, &config,
				profileCapabilities{subagentRole: &role, reviewTools: true}, map[string]string{}, gitHarnessSandbox{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if registered != (harness == core.HarnessKindCodex) || boundary {
				t.Fatalf("integration availability: MCP=%v hook=%v", registered, boundary)
			}
			if _, ok := config.Environment[subagentsCodexConfigEnv]; ok {
				t.Fatal("Codex hook configured")
			}
			name := "config.toml"
			if harness == core.HarnessKindKimi {
				if _, err := os.Stat(filepath.Join(home, "mcp.json")); !os.IsNotExist(err) {
					t.Fatalf("Kimi profile unexpectedly written: %v", err)
				}
				return
			}
			body, err := os.ReadFile(filepath.Join(home, name))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), "mj-agents") || !strings.Contains(string(body), "hel.exe") {
				t.Fatalf("%s lacks the agent registration: %s", name, body)
			}

		})
	}
}
