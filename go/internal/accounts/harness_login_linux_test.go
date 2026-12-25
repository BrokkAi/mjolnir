//go:build linux

package accounts

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// `mj login` signs a Claude profile in for the sessions that use Claude's own
// login, so it hides a cloud provider only this machine reads from the
// profile, and it sees the login change although this machine would read the
// provider instead (#2647).
func TestASignInForAnotherSystemsSessionsRunsWithoutTheProviderOnlyThisMachineReads(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "")
	if err := os.Unsetenv("CLAUDE_CODE_USE_BEDROCK"); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	seen := filepath.Join(directory, "seen")
	acpWriteScript(directory, "claude", fmt.Sprintf(
		"#!/bin/sh\nprintf '%%s' \"${CLAUDE_CODE_USE_BEDROCK-unset}\" > %s\n"+
			"printf '%%s' '{\"claudeAiOauth\":{\"accessToken\":\"fixture\"}}' > \"$CLAUDE_CONFIG_DIR/.credentials.json\"\n", seen))
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	// Windows reads the lowercase spelling, which selects nothing.
	profile.Environment = core.EnvironmentFromMap(map[string]string{
		"CLAUDE_CODE_USE_BEDROCK": "1", "claude_code_use_bedrock": "0", "PATH": directory,
	})
	windows := []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.SshHostOsWindows)}}
	code, err := Login(t.Context(), "claude", &profile, windows, LoginOptions{CLI: true})
	if err != nil || code != 0 {
		t.Fatalf("login: %d, %v", code, err)
	}
	if got, err := os.ReadFile(seen); err != nil || string(got) != "unset" {
		t.Fatalf("the login saw CLAUDE_CODE_USE_BEDROCK=%q (%v)", got, err)
	}
	if fingerprint, err := profileCredentialFingerprint(&profile); err != nil || fingerprint == nil {
		t.Fatalf("the new login is not seen: %v, %v", fingerprint, err)
	}
}
