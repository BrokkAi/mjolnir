//go:build unix

package accounts

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// codexGrantLauncher is the app-server stand-in fakeCodexAppServer installed.
func codexGrantLauncher(directory string) CodexLauncher {
	return codexLauncherProgram(filepath.Join(
		core.ManagedHarnessInstallDir(managedCodexCacheRoot(directory), core.HarnessKindCodex),
		core.CodexCLIEntrypoint))
}

// A profile that is disabled or held by a usage limit is never probed, yet
// its session copies hold no refresh token, so the grant check alone must
// rotate its login before the lead runs out, and ask for nothing else.
func TestTheCodexGrantCheckRotatesADueLoginWithoutAUsageProbeAndLeavesACurrentOneAlone(t *testing.T) {
	directory := t.TempDir()
	// Ten minutes left on a one-hour token: inside the one-hour margin.
	writeCodexAuth(t, directory, 600*time.Second, 3_000*time.Second)
	log := filepath.Join(directory, "requests.jsonl")
	environment := map[string]string{
		"PATH":                 directory,
		"XDG_CACHE_HOME":       directory,
		"CODEX_USAGE_TEST_LOG": log,
		"CODEX_AUTH_FILE":      filepath.Join(directory, "auth.json"),
	}
	core.InstallFakeCommand(directory, "codex", "exit 1")
	node, err := json.Marshal(map[string]string{"version": "v" + core.NodeVersion, "execPath": filepath.Join(directory, "node")})
	if err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(directory, "node", "echo "+core.PosixQuote(string(node)))
	core.InstallFakeCommand(directory, "npm", "test \"$1\" = --version")
	core.InstallFakeCommand(directory, "npx", "test \"$1\" = --version")
	cache, err := core.ManagedHarnessCacheRoot(environment)
	if err != nil {
		t.Fatal(err)
	}
	install := installFakeManagedCodex(cache, `#!/bin/sh
echo started >> "$CODEX_USAGE_TEST_LOG.starts"
read_and_log() {
IFS= read -r line || exit 1
printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
printf '%s\n' '{"auth_mode":"chatgpt","tokens":{"access_token":"rotated","refresh_token":"next"},"last_refresh":"2099-01-01T00:00:00Z"}' > "$CODEX_AUTH_FILE"
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
`)
	bridge := filepath.Join(install, core.Pin(core.HarnessKindCodex).Entrypoint)
	core.InstallFakeCommand(filepath.Dir(bridge), filepath.Base(bridge), "exit 1")
	request := codexQuotaRequest(directory, environment)
	if failures := PrepareManaged(t.Context(), []QuotaRefreshRequest{request}); len(failures) != 0 {
		t.Fatalf("preparing managed Codex: %v", failures)
	}
	// Even a warm install takes the installer lock. A PATH lookup alone leaves no lock file.
	if _, err := os.Stat(filepath.Join(filepath.Dir(install), ".install.lock")); err != nil {
		t.Fatalf("prewarm skipped managed Codex: %v", err)
	}

	if check := RefreshCodexGrant(t.Context(), &request, core.NewGate(), nil); !isRenewed(check) {
		t.Fatalf("a due login: %#v", check)
	}
	if got := codexStarts(log); got != 1 {
		t.Fatalf("%d app-server starts", got)
	}
	for _, message := range codexRequestLog(t, log) {
		if codexMessage(message, "/method") == "account/rateLimits/read" {
			t.Fatal("a grant check read the usage windows")
		}
	}
	// The rotation is now current: the next check starts nothing.
	if check := RefreshCodexGrant(t.Context(), &request, core.NewGate(), nil); !isWaiting(check) {
		t.Fatalf("a current login: %#v", check)
	}
	if got := codexStarts(log); got != 1 {
		t.Fatalf("a current login started the app-server: %d starts", got)
	}
}

// The provider's refusal of a grant is recorded, so the check does not spend
// the same refresh token again until the login file changes.
func TestTheCodexGrantCheckDoesNotRetryARefusedRefreshTokenUntilTheLoginChanges(t *testing.T) {
	directory := t.TempDir()
	writeCodexAuth(t, directory, 600*time.Second, 3_000*time.Second)
	environment, log := fakeCodexAppServer(directory, `#!/bin/sh
echo started >> "$CODEX_USAGE_TEST_LOG.starts"
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
echo "ERROR codex_login::auth::manager: Failed to refresh token: Your access token could not be refreshed because your refresh token was revoked. Please log out and sign in again." >&2
printf '%s\n' '{"id":2,"error":{"code":-32603,"message":"refresh failed"}}'
`)
	request := codexQuotaRequest(directory, environment)
	launcher := codexGrantLauncher(directory)

	// The second check prepares no program for the refused login: a launcher
	// that cannot be prepared still reports the refusal.
	unpreparable := codexLauncherProgram("\xff")
	for attempt, launcher := range []CodexLauncher{launcher, unpreparable} {
		check := refreshCodexGrant(t.Context(), &request, core.NewGate(), nil, launcher, codexUsageRequestTimeout)
		if failed, ok := check.(GrantCheckFailed); !ok || failed.Cause != "refused" {
			t.Fatalf("attempt %d: %#v", attempt, check)
		}
		if got := codexStarts(log); got != 1 {
			t.Fatalf("attempt %d: %d app-server starts, want 1", attempt, got)
		}
	}
	replaceRefreshToken(t, filepath.Join(directory, "auth.json"), "refresh")
	if _, ok := refreshCodexGrant(t.Context(), &request, core.NewGate(), nil, launcher, codexUsageRequestTimeout).(GrantCheckFailed); !ok {
		t.Fatal("a replaced login is tried again, and refused again")
	}
	if got := codexStarts(log); got != 2 {
		t.Fatalf("a replaced login: %d app-server starts, want 2", got)
	}
}

// A refresh token is spent before the new login is saved, so a check whose
// context is cancelled once the exchange has begun still lets it finish.
func TestACancelledCodexGrantCheckLetsAStartedExchangeFinish(t *testing.T) {
	directory := t.TempDir()
	writeCodexAuth(t, directory, 600*time.Second, 3_000*time.Second)
	environment, log := fakeCodexAppServer(directory, `#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
: > "$CODEX_USAGE_TEST_LOG.exchanging"
while [ ! -e "$CODEX_USAGE_TEST_LOG.cancelled" ]; do /bin/sleep 0.05; done
printf '%s\n' '{"auth_mode":"chatgpt","tokens":{"access_token":"rotated","refresh_token":"next"},"last_refresh":"2099-01-01T00:00:00Z"}' > "$CODEX_AUTH_FILE"
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
`)
	request := codexQuotaRequest(directory, environment)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan GrantCheck, 1)
	go func() {
		result <- refreshCodexGrant(ctx, &request, core.NewGate(), nil, codexGrantLauncher(directory), 500*time.Millisecond)
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(log + ".exchanging"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the exchange never began")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	time.Sleep(600 * time.Millisecond)
	if err := os.WriteFile(log+".cancelled", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if check := <-result; !isRenewed(check) {
		t.Fatalf("a cancelled check cut the exchange short: %#v", check)
	}
}

func isRenewed(check GrantCheck) bool { _, ok := check.(GrantCheckRenewed); return ok }
func isWaiting(check GrantCheck) bool { _, ok := check.(GrantCheckWaiting); return ok }

func TestCodexGrantInitializationCanStop(t *testing.T) {
	for _, name := range []string{"cancel", "timeout"} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			writeCodexAuth(t, directory, 600*time.Second, 3000*time.Second)
			environment, log := fakeCodexAppServer(directory, `#!/bin/sh
while IFS= read -r line; do printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"; done
`)
			request := codexQuotaRequest(directory, environment)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			timeout := 500 * time.Millisecond
			if name == "cancel" {
				timeout = codexUsageRequestTimeout
			}
			result := make(chan GrantCheck, 1)
			go func() {
				result <- refreshCodexGrant(ctx, &request, core.NewGate(), nil, codexGrantLauncher(directory), timeout)
			}()
			if name == "cancel" {
				for {
					if _, err := os.Stat(log); err == nil {
						break
					}
					select {
					case check := <-result:
						t.Fatalf("early result %#v", check)
					case <-time.After(10 * time.Millisecond):
					}
				}
				cancel()
			}
			select {
			case check := <-result:
				if _, ok := check.(GrantCheckFailed); !ok {
					t.Fatalf("unexpected result %#v", check)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("initialization did not stop")
			}
			messages := codexRequestLog(t, log)
			if len(messages) != 1 || codexMessage(messages[0], "/method") != "initialize" {
				t.Fatalf("requests: %v", messages)
			}
		})
	}
}

func checkCodexGrant(ctx context.Context, home string, env map[string]string, rejected map[string]struct{}) GrantCheck {
	request := codexQuotaRequest(home, env)
	return refreshCodexGrant(ctx, &request, core.NewGate(), rejected, codexGrantLauncher(home), codexUsageRequestTimeout)
}

func TestCodexGrantVerifiesPersistence(t *testing.T) {
	for _, persist := range []bool{false, true} {
		home := t.TempDir()
		writeCodexAuth(t, home, time.Minute, time.Hour)
		reply := `echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'`
		if persist {
			reply = `echo '{"tokens":{"access_token":"new","refresh_token":"new"}}' > "$CODEX_AUTH_FILE"
echo '{"id":2,"error":{"code":-32603,"message":"failure"}}'`
		}
		env, _ := fakeCodexAppServer(home, `#!/bin/sh
read -r line
echo '{"id":1,"result":{}}'
read -r line
read -r line
`+reply+"\n")
		check := checkCodexGrant(t.Context(), home, env, nil)
		_, failed := check.(GrantCheckFailed)
		if isRenewed(check) != persist || failed == persist {
			t.Errorf("persist=%v: %#v", persist, check)
		}
	}
}

func TestCodexRejectedLoginRenewsOnlyMatchingAccessToken(t *testing.T) {
	home := t.TempDir()
	writeCodexAuth(t, home, 10*time.Hour, time.Hour)
	env, _ := fakeCodexAppServer(home, `#!/bin/sh
read -r line
echo '{"id":1,"result":{}}'
read -r line
read -r line
echo '{"tokens":{"access_token":"new","refresh_token":"next"},"last_refresh":"2099-01-01T00:00:00Z"}' > "$CODEX_AUTH_FILE"
echo '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
`)
	data, err := os.ReadFile(env["CODEX_AUTH_FILE"])
	if err != nil {
		t.Fatal(err)
	}
	fp, ok := core.CodexAccessTokenFingerprint(data)
	if !ok {
		t.Fatal("missing token")
	}
	rejected := map[string]struct{}{fp: {}}
	if got := checkCodexGrant(t.Context(), home, env, rejected); !isRenewed(got) {
		t.Fatalf("%#v", got)
	}
	// A different canonical login now has a normal JWT expiry.
	writeCodexAuth(t, home, 12*time.Hour, time.Hour)
	got := checkCodexGrant(t.Context(), home, env, rejected)
	if waiting, ok := got.(GrantCheckWaiting); !ok || waiting.DueAtMs == nil {
		t.Fatalf("%#v", got)
	}
}
