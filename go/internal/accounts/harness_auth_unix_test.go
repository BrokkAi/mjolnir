//go:build unix

package accounts

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A session that uses Claude's own login gets none of the variables that
// supply a token or select a cloud provider (those Claude Code 2.1.354
// reports a login for), so a key or switch in this process's environment
// must not reach a command about a profile's saved login: `claude auth
// status` would vouch for a login the profile does not have (#2805), `claude
// -p /usage` would report another account's usage, and `claude auth login`
// would renew something other than the saved login (#2824). The renewal's
// own refresh token still arrives.
func TestClaudeCommandsAboutASavedLoginRunWithoutTheDaemonsTokensAndProviderSwitches(t *testing.T) {
	names := []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR", "CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
		"CLAUDE_CODE_USE_ANTHROPIC_AWS", "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD", "CLAUDE_CODE_USE_MANTLE",
	}
	var want []string
	for _, name := range names {
		want = append(want, name+"=unset")
	}
	for _, probe := range []struct {
		name    string
		refresh string
		run     func(t *testing.T, claude string)
	}{
		{name: "claude auth status", refresh: "unset", run: func(t *testing.T, claude string) {
			if ClaudeCLIReportsAuthenticated(t.TempDir(), core.ProcessExecutor{}) {
				t.Error("the probe reported a login the profile does not have")
			}
		}},
		{name: "claude -p /usage", refresh: "unset", run: func(t *testing.T, claude string) {
			_, _ = runClaudeUsage(context.Background(), map[string]string{"CLAUDE_CONFIG_DIR": t.TempDir()},
				core.ProcessExecutor{}, "read Claude usage", claudeProgram{command: claude})
		}},
		{name: "claude auth login", refresh: "r", run: func(t *testing.T, claude string) {
			home := t.TempDir()
			claudeWriteCredentials(t, home, claudeCredentials("a", quotaStr("r"), 1))
			_, _ = RefreshGrantIfDue(context.Background(), LoginSourceFile{Home: home}, map[string]string{},
				core.ProcessExecutor{}, ClaudeLauncherProgram{Value: claude}, core.NewGate(),
				GrantRefreshTrigger{NowMs: core.EpochMillis()})
		}},
	} {
		t.Run(probe.name, func(t *testing.T) {
			directory := t.TempDir()
			seen := filepath.Join(directory, "seen")
			var report []string
			for _, name := range names {
				report = append(report, fmt.Sprintf(`%s=${%s-unset}`, name, name))
			}
			report = append(report, "CLAUDE_CODE_OAUTH_REFRESH_TOKEN=${CLAUDE_CODE_OAUTH_REFRESH_TOKEN-unset}")
			core.InstallFakeCommand(directory, "claude", fmt.Sprintf(
				"#!/bin/sh\nprintf '%%s\\n' \"%s\" > %s\n"+
					"case \"$(cat %s)\" in *=[!u]*) printf '{\"loggedIn\":true}' ;; *) printf '{\"loggedIn\":false}' ;; esac\n",
				strings.Join(report, " "), core.PosixQuote(seen), core.PosixQuote(seen)))
			t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
			for _, name := range names {
				t.Setenv(name, "1")
			}

			probe.run(t, filepath.Join(directory, "claude"))

			got, err := os.ReadFile(seen)
			if err != nil {
				t.Fatalf("the fake claude ran: %v", err)
			}
			if expected := strings.Join(want, " ") + " CLAUDE_CODE_OAUTH_REFRESH_TOKEN=" + probe.refresh; strings.TrimSpace(string(got)) != expected {
				t.Fatalf("the command saw %q", got)
			}
		})
	}
}
