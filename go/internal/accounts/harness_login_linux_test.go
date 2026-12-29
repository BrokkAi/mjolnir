//go:build linux

package accounts

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// `mj login` signs a Claude profile in for the sessions that use Claude's own
// login, so Claude runs it without a cloud provider switch, whether the
// profile or this process's environment sets one, and the login change is
// seen although this machine would read a provider from the profile (#2647).
func TestASignInForAnotherSystemsSessionsRunsWithoutTheProviderOnlyThisMachineReads(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	thisMachine := []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}
	windows := []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.SshHostOsWindows)}}
	for _, tc := range []struct {
		name        string
		inherited   string
		environment map[string]string
		sites       []core.SessionSite
	}{
		// Windows reads the lowercase spelling, which selects nothing.
		{"a switch only this machine reads", "", map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "claude_code_use_bedrock": "0"}, windows},
		{"an inherited switch the profile turns off", "1", map[string]string{"CLAUDE_CODE_USE_BEDROCK": "0"}, thisMachine},
		{"an inherited switch only this machine reads", "1", map[string]string{"claude_code_use_bedrock": "0"}, windows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MJ_CONFIG_DIR", t.TempDir())
			t.Setenv("CLAUDE_CODE_USE_BEDROCK", tc.inherited)
			if tc.inherited == "" {
				if err := os.Unsetenv("CLAUDE_CODE_USE_BEDROCK"); err != nil {
					t.Fatal(err)
				}
			}
			directory := t.TempDir()
			seen := filepath.Join(directory, "seen")
			acpWriteScript(directory, "claude", fmt.Sprintf(
				"#!/bin/sh\nprintf '%%s' \"${CLAUDE_CODE_USE_BEDROCK-unset}\" > %s\n"+
					"printf '%%s' '{\"claudeAiOauth\":{\"accessToken\":\"fixture\"}}' > \"$CLAUDE_CONFIG_DIR/.credentials.json\"\n", seen))
			profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
			environment := map[string]string{"PATH": directory}
			for name, value := range tc.environment {
				environment[name] = value
			}
			profile.Environment = core.EnvironmentFromMap(environment)
			code, err := Login(t.Context(), "claude", &profile, tc.sites, LoginOptions{CLI: true})
			if err != nil || code != 0 {
				t.Fatalf("login: %d, %v", code, err)
			}
			if got, err := os.ReadFile(seen); err != nil || string(got) != "unset" {
				t.Fatalf("the login saw CLAUDE_CODE_USE_BEDROCK=%q (%v)", got, err)
			}
			if fingerprint, err := profileCredentialFingerprint(&profile); err != nil || fingerprint == nil {
				t.Fatalf("the new login is not seen: %v, %v", fingerprint, err)
			}
		})
	}
}

// Each discovery worker starts a new login shell. Run the production
// reader in isolation so even the first read uses the fixture shell.
func TestProfileCredentialFingerprintReadsEachLoginShell(t *testing.T) {
	const child = "MJ_TEST_LOGIN_EXPORT"
	root, ok := os.LookupEnv(child)
	if !ok {
		targets.NewIsolatedTest(targets.TestName("accounts::tests", t.Name())).Env(child, t.TempDir()).Run(t)
		return
	}
	core.EnableTestHooks()
	profile := core.NewHarnessProfile(core.HarnessKindGrok, root)
	read := func(token string) CredentialObservation {
		t.Helper()
		shell := acpWriteScript(root, "shell", fmt.Sprintf(`#!/bin/sh
export GROK_AUTH=%s
exec /bin/sh -c "$4"
`, token))
		t.Setenv("MJ_TEST_ACCOUNT_SHELL", shell)
		login, err := ProfileCredentialFingerprint(t.Context(), "grok", &profile)
		if err != nil || !login.Observable || login.Credentials == "" {
			t.Fatalf("expected a shell-supplied login, got %v", err)
		}
		return login
	}
	first := read("first")
	if read("first") != first || read("second").Credentials == first.Credentials {
		t.Fatal("credential observation did not follow the shell export")
	}
}
