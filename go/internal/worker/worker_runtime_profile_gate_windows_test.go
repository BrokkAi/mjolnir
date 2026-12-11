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

func TestWindowsClaudeProfileDoesNotAdvertiseUnavailableIntegrations(t *testing.T) {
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
		profileCapabilities{subagentRole: &role, reviewTools: true}, map[string]string{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if registered || boundary {
		t.Fatalf("integration availability: MCP=%v hook=%v", registered, boundary)
	}
	if got := steeringDeliveryModeForHarness(core.HarnessKindClaude, boundary); got != SteeringDeliveryModeHookTurnEnd {
		t.Fatalf("steering mode = %v", got)
	}
	for _, name := range []string{"settings.json", ".claude.json"} {
		body, err := os.ReadFile(filepath.Join(home, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "mj-") || strings.Contains(string(body), "mailbox-hook") {
			t.Fatalf("%s advertises integration: %s", name, body)
		}
	}
}

func TestWindowsCodexAndKimiProfilesDoNotAdvertiseUnavailableIntegrations(t *testing.T) {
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
				profileCapabilities{subagentRole: &role, reviewTools: true}, map[string]string{}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if registered || boundary {
				t.Fatalf("integration availability: MCP=%v hook=%v", registered, boundary)
			}
			if _, ok := config.Environment[subagentsCodexConfigEnv]; ok {
				t.Fatal("Codex hook configured")
			}
			for _, name := range []string{"config.toml", "mcp.json"} {
				body, err := os.ReadFile(filepath.Join(home, name))
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(body), "mj-agents") || strings.Contains(string(body), "mj-util") || strings.Contains(string(body), "mj-review") || strings.Contains(string(body), "mailbox-hook") {
					t.Fatalf("%s advertises integration: %s", name, body)
				}
			}
		})
	}
}
