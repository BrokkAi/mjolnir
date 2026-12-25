//go:build unix

package accounts

import (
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
// must not make `claude auth status` vouch for a profile that has no saved
// login (#2805).
func TestTheClaudeLoginProbeRunsWithoutTheDaemonsTokensAndProviderSwitches(t *testing.T) {
	names := []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR", "CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
		"CLAUDE_CODE_USE_ANTHROPIC_AWS", "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD", "CLAUDE_CODE_USE_MANTLE",
	}
	directory := t.TempDir()
	seen := filepath.Join(directory, "seen")
	var report []string
	for _, name := range names {
		report = append(report, fmt.Sprintf(`%s=${%s-unset}`, name, name))
	}
	core.InstallFakeCommand(directory, "claude", fmt.Sprintf(
		"#!/bin/sh\nprintf '%%s\\n' \"%s\" > %s\n"+
			"case \"$(cat %s)\" in *=[!u]*) printf '{\"loggedIn\":true}' ;; *) printf '{\"loggedIn\":false}' ;; esac\n",
		strings.Join(report, " "), core.PosixQuote(seen), core.PosixQuote(seen)))
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range names {
		t.Setenv(name, "1")
	}

	if ClaudeCLIReportsAuthenticated(t.TempDir(), core.ProcessExecutor{}) {
		t.Error("the probe reported a login the profile does not have")
	}
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the fake claude ran: %v", err)
	}
	var want []string
	for _, name := range names {
		want = append(want, name+"=unset")
	}
	if strings.TrimSpace(string(got)) != strings.Join(want, " ") {
		t.Fatalf("the probe saw %q", got)
	}
}
