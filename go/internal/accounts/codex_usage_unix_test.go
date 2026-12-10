//go:build unix

// Port of the tests and the test-only helper in mj-accounts/src/codex_usage.rs
// (Rust: `#[cfg(all(test, unix))]`).

package accounts

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// installFakeManagedCodex installs script as the managed Codex CLI under
// cacheRoot, with its lease and manifest, and returns the installation
// directory. The quota tests share it.
func installFakeManagedCodex(cacheRoot, script string) string {
	install := core.ManagedHarnessInstallDir(cacheRoot, core.HarnessKindCodex)
	launcher := filepath.Join(install, filepath.FromSlash(core.CodexCLIEntrypoint))
	launcherDirectory := filepath.Dir(launcher)
	if err := os.MkdirAll(launcherDirectory, 0o755); err != nil {
		panic("create managed install: " + err.Error())
	}
	core.InstallFakeCommand(launcherDirectory, "codex", script)
	if err := os.WriteFile(filepath.Join(install, core.LeaseFile), nil, 0o644); err != nil {
		panic("create managed install lease: " + err.Error())
	}
	manifest, err := json.Marshal(core.ManagedHarnessManifestForHarness(core.HarnessKindCodex))
	if err != nil {
		panic("serialize managed install manifest: " + err.Error())
	}
	if err := os.WriteFile(filepath.Join(install, core.ManifestFile), manifest, 0o644); err != nil {
		panic("write managed install manifest: " + err.Error())
	}
	return install
}

func codexTestCacheRoot(temp string) string {
	return filepath.Join(temp, "cache")
}

func fakeCodexEnv(temp, script string) (map[string]string, string) {
	installFakeManagedCodex(codexTestCacheRoot(temp), script)
	core.InstallFakeCommand(temp, "codex", script)
	log := filepath.Join(temp, "requests.jsonl")
	return map[string]string{"PATH": temp, "CODEX_USAGE_TEST_LOG": log}, log
}

func codexRefreshInTemp(client **CodexUsageClient, cwd string, env map[string]string) CodexUsageStatus {
	var prepared *quotaProgram
	status, _ := refreshWithCacheRoot(context.Background(), slog.Default(), client, cwd, env, CodexLauncherHost, &prepared, nil)
	return status
}

func codexRefreshLoginInTemp(client **CodexUsageClient, cwd string, env map[string]string) *LoginRefreshFailure {
	var prepared *quotaProgram
	return refreshLoginWithCacheRoot(context.Background(), slog.Default(), client, cwd, env, CodexLauncherHost, &prepared, nil)
}

func codexShutdown(t *testing.T, client **CodexUsageClient) {
	t.Helper()
	if *client == nil {
		t.Fatal("client")
	}
	(*client).Shutdown(context.Background(), slog.Default())
	*client = nil
}

func codexUsageRequestLog(t *testing.T, log string) []any {
	t.Helper()
	requests, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	messages := []any{}
	for _, line := range strings.Split(strings.TrimRight(string(requests), "\n"), "\n") {
		message, err := jsonvalue.Parse([]byte(line))
		if err != nil {
			t.Fatalf("request json: %v", err)
		}
		messages = append(messages, message)
	}
	return messages
}

func codexField(message any, path ...string) any {
	value, _ := jvPointer(message, path...)
	return value
}

func TestTheQuotaProbeStartsCodexWithoutAnAPIKey(t *testing.T) {
	temp := t.TempDir()
	seen := filepath.Join(temp, "seen")
	env, _ := fakeCodexEnv(temp, fmt.Sprintf(
		"#!/bin/sh\nprintf '%%s|%%s|%%s|%%s|%%s\\n' \"${OPENAI_API_KEY-unset}\" \"${CODEX_API_KEY-unset}\" \"${CODEX_ACCESS_TOKEN-unset}\" \"${OPENAI_BASE_URL-unset}\" \"${RUST_LOG-unset}\" > %s\nexit 1\n",
		core.PosixQuote(seen)))
	for _, name := range core.CodexCredentialEnvironment {
		env[name] = "sk-svcacct-test"
	}
	// Trace level would log request bodies that carry the refresh token.
	env["RUST_LOG"] = "trace"
	var codex *CodexUsageClient

	codexRefreshInTemp(&codex, temp, env)

	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the fake codex ran: %v", err)
	}
	if string(got) != "unset|unset|unset|unset|error\n" {
		t.Fatalf("%q", got)
	}
}

func TestRefreshUsesOneInitializedClientForRepeatedQueries(t *testing.T) {
	temp := t.TempDir()
	env, log := fakeCodexEnv(temp, `#!/bin/sh
read_and_log() {
    IFS= read -r line || exit 1
    printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"method":"account/rateLimits/updated"}' '{"id":1,"result":{}}'
read_and_log
read_and_log
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt","planType":"plus"}}}'
read_and_log
printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":300},"credits":{"hasCredits":true,"unlimited":false,"balance":"50.25"}}}}'
read_and_log
printf '%s\n' '{"id":4,"result":{"account":{"type":"chatgpt","planType":"plus"}}}'
read_and_log
printf '%s\n' '{"id":5,"result":{"rateLimitsByLimitId":{"codex":{"planType":"promax","primary":{"usedPercent":50,"windowDurationMins":300},"credits":{"hasCredits":false,"unlimited":false,"balance":"50.25"}}}}}'
read_and_log
printf '%s\n' '{"id":6,"result":{"account":{"type":"chatgpt","planType":"plus"}}}'
read_and_log
printf '%s\n' '{"id":7,"result":{"rateLimits":{"planType":"business","primary":{"usedPercent":50,"windowDurationMins":300}}}}'
read_and_log
printf '%s\n' '{"id":8,"result":{"account":{"type":"chatgpt","planType":"prolite"}}}'
read_and_log
printf '%s\n' '{"id":9,"result":{"rateLimits":{"primary":{"usedPercent":50,"windowDurationMins":300}}}}'
`)
	var codex *CodexUsageClient

	first := codexRefreshInTemp(&codex, temp, env)
	second := codexRefreshInTemp(&codex, temp, env)
	third := codexRefreshInTemp(&codex, temp, env)
	fourth := codexRefreshInTemp(&codex, temp, env)

	float := func(value float64) *float64 { return &value }
	price := func(value uint32) *uint32 { return &value }
	for index, expected := range []struct {
		status  CodexUsageStatus
		balance *float64
		price   *uint32
	}{
		{first, float(50.25), price(20)},
		{second, float(0.0), price(500)},
		{third, nil, nil},
		{fourth, nil, price(100)},
	} {
		available, ok := expected.status.(CodexUsageStatusAvailable)
		if !ok {
			t.Fatalf("poll %d: missing quota report: %#v", index+1, expected.status)
		}
		report := available.Report
		if (report.MonthlyPriceUsd == nil) != (expected.price == nil) ||
			(report.MonthlyPriceUsd != nil && *report.MonthlyPriceUsd != *expected.price) {
			t.Fatalf("poll %d: price %v", index+1, report.MonthlyPriceUsd)
		}
		var wanted *wiretypes.PaidCredits
		if expected.balance != nil {
			wanted = wiretypes.NewPaidCreditsLimited(*expected.balance)
		}
		if (report.PaidCredits == nil) != (wanted == nil) ||
			(wanted != nil && (report.PaidCredits.Kind != wanted.Kind || !jsonvalue.Equal(report.PaidCredits.Balance, wanted.Balance))) {
			t.Fatalf("poll %d: credits %#v, want %#v", index+1, report.PaidCredits, wanted)
		}
	}

	for index, expected := range []struct {
		status    CodexUsageStatus
		remaining uint8
	}{{first, 75}, {second, 50}} {
		report := expected.status.(CodexUsageStatusAvailable).Report
		if report.PaidCredits == nil || report.BankedResets != nil || report.Primary == nil ||
			report.Primary.RemainingPercent != expected.remaining {
			t.Fatalf("poll %d: %#v", index+1, report)
		}
	}

	messages := codexUsageRequestLog(t, log)
	if len(messages) != 10 {
		t.Fatalf("%d requests", len(messages))
	}
	for _, check := range []struct {
		message int
		field   string
		want    any
	}{
		{0, "method", "initialize"},
		{0, "id", int64(1)},
		{1, "method", "initialized"},
		{2, "method", "account/read"},
		{3, "method", "account/rateLimits/read"},
		{4, "id", int64(4)},
		{5, "id", int64(5)},
	} {
		if got := codexField(messages[check.message], check.field); !jsonvalue.Equal(got, check.want) {
			t.Fatalf("message %d %s = %v", check.message, check.field, got)
		}
	}

	codexShutdown(t, &codex)
}

func TestRefreshLoginAsksAppServerForAProactiveTokenRefresh(t *testing.T) {
	temp := t.TempDir()
	env, log := fakeCodexEnv(temp, `#!/bin/sh
read_and_log() {
    IFS= read -r line || exit 1
    printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
`)
	var codex *CodexUsageClient

	if failure := codexRefreshLoginInTemp(&codex, temp, env); failure != nil {
		t.Fatalf("proactive refresh: %v", failure)
	}

	messages := codexUsageRequestLog(t, log)
	if len(messages) != 3 {
		t.Fatalf("%d requests", len(messages))
	}
	for _, check := range []struct {
		message int
		path    []string
		want    any
	}{
		{0, []string{"method"}, "initialize"},
		{1, []string{"method"}, "initialized"},
		{2, []string{"method"}, "account/read"},
		{2, []string{"params", "refreshToken"}, true},
	} {
		if got := codexField(messages[check.message], check.path...); !jsonvalue.Equal(got, check.want) {
			t.Fatalf("message %d %v = %v", check.message, check.path, got)
		}
	}

	codexShutdown(t, &codex)
}

func TestRefreshLoginKeepsTheClientWhenTheRefreshFlagIsUnsupported(t *testing.T) {
	temp := t.TempDir()
	env, _ := fakeCodexEnv(temp, `#!/bin/sh
read_and_log() {
    IFS= read -r line || exit 1
    printf '%s\n' "$line" >> "$CODEX_USAGE_TEST_LOG"
}
read_and_log
printf '%s\n' '{"id":1,"result":{}}'
read_and_log
read_and_log
printf '%s\n' '{"id":2,"error":{"code":-32601,"message":"unknown parameter"}}'
read_and_log
printf '%s\n' '{"id":3,"result":{"account":{"type":"chatgpt"}}}'
read_and_log
printf '%s\n' '{"id":4,"result":{"rateLimits":{"primary":{"usedPercent":10,"windowDurationMins":300}}}}'
`)
	var codex *CodexUsageClient

	if failure := codexRefreshLoginInTemp(&codex, temp, env); failure != nil {
		t.Fatalf("an app-server without the flag has nothing to refresh: %v", failure)
	}
	if codex == nil {
		t.Fatal("the client stays usable for the poll")
	}

	status := codexRefreshInTemp(&codex, temp, env)

	available, ok := status.(CodexUsageStatusAvailable)
	if !ok || available.Report.PaidCredits != nil || available.Report.BankedResets != nil ||
		available.Report.Primary == nil || available.Report.Primary.RemainingPercent != 90 {
		t.Fatalf("%#v", status)
	}

	codexShutdown(t, &codex)
}

func TestRefreshDiscardsClientWhenAppServerIsUnsupported(t *testing.T) {
	temp := t.TempDir()
	env, _ := fakeCodexEnv(temp, `#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"error":{"code":-32601,"message":"unknown method"}}'
`)
	var codex *CodexUsageClient

	status := codexRefreshInTemp(&codex, temp, env)

	if status != (CodexUsageStatusUnavailable{Reason: "installed Codex does not support quota queries"}) {
		t.Fatalf("%#v", status)
	}
	if codex != nil {
		t.Fatal("the unsupported client was kept")
	}
}

// codexSignedOutUntilRestart is a fake app-server that records each start
// and answers `account/read` with no account on its first start, as one
// whose token refresh failed does, and with a usable login on every later
// start.
const codexSignedOutUntilRestart = `#!/bin/sh
starts="$CODEX_USAGE_TEST_LOG.starts"
started_before=no
[ -e "$starts" ] && started_before=yes
printf 'start\n' >> "$starts"
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
if [ "$started_before" = no ]; then
    printf '%s\n' '{"id":2,"result":{"account":null}}'
else
    printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
    IFS= read -r line || exit 1
    printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":29,"windowDurationMins":10080}}}}'
fi
IFS= read -r line
`

func codexUsageStarts(log string) int {
	text, err := os.ReadFile(log + ".starts")
	if err != nil {
		return 0
	}
	return strings.Count(string(text), "\n")
}

// App-server answers a refresh whose token exchange failed with no account
// rather than an error (#1224).
func TestRefreshLoginReportsAMissingAccountAsAFailedRefresh(t *testing.T) {
	temp := t.TempDir()
	env, log := fakeCodexEnv(temp, codexSignedOutUntilRestart)
	var codex *CodexUsageClient

	failure := codexRefreshLoginInTemp(&codex, temp, env)
	if failure == nil {
		t.Fatal("no account means the refresh failed")
	}

	if failure.Reason != "not signed in with ChatGPT" {
		t.Fatalf("%q", failure.Reason)
	}
	if codex != nil {
		t.Fatal("the signed-out app-server is replaced")
	}
	if starts := codexUsageStarts(log); starts != 1 {
		t.Fatalf("%d starts", starts)
	}
}

// An app-server that has recorded an authentication failure keeps reporting
// it until it restarts, even once the credential file works again (#1224).
// The next poll starts a new one.
func TestRefreshRecoversAfterACachedAuthenticationFailure(t *testing.T) {
	temp := t.TempDir()
	env, log := fakeCodexEnv(temp, codexSignedOutUntilRestart)
	var codex *CodexUsageClient

	first := codexRefreshInTemp(&codex, temp, env)
	if first != (CodexUsageStatusUnavailable{Reason: "not signed in with ChatGPT"}) {
		t.Fatalf("%#v", first)
	}
	if codex != nil {
		t.Fatal("the signed-out client was kept")
	}

	second := codexRefreshInTemp(&codex, temp, env)
	available, ok := second.(CodexUsageStatusAvailable)
	if !ok || available.Report.Primary == nil || available.Report.Primary.RemainingPercent != 71 {
		t.Fatalf("%#v", second)
	}
	if starts := codexUsageStarts(log); starts != 2 {
		t.Fatalf("%d starts", starts)
	}

	codexShutdown(t, &codex)
}

// A login that is invalid in the file too costs one app-server start per
// call, never a retry inside the call.
func TestAnInvalidLoginStartsOneAppServerPerCall(t *testing.T) {
	temp := t.TempDir()
	env, log := fakeCodexEnv(temp, `#!/bin/sh
printf 'start\n' >> "$CODEX_USAGE_TEST_LOG.starts"
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf '%s\n' '{"id":2,"result":{"account":null}}'
IFS= read -r line
`)
	var codex *CodexUsageClient

	for poll := 1; poll <= 3; poll++ {
		status := codexRefreshInTemp(&codex, temp, env)
		if status != (CodexUsageStatusUnavailable{Reason: "not signed in with ChatGPT"}) {
			t.Fatalf("poll %d: %#v", poll, status)
		}
		if codex != nil {
			t.Fatalf("poll %d: the client was kept", poll)
		}
		if starts := codexUsageStarts(log); starts != poll {
			t.Fatalf("poll %d: %d starts", poll, starts)
		}
	}
}

// The tail is read only after app-server has stopped and its stderr has
// drained, so a line written just before the failed answer is kept.
func TestTheClientKeepsARedactedTailOfAppServerStderr(t *testing.T) {
	temp := t.TempDir()
	env, _ := fakeCodexEnv(temp, `#!/bin/sh
i=0
while [ "$i" -lt 25 ]; do
    printf 'noise %s\n' "$i" >&2
    i=$((i + 1))
done
IFS= read -r line || exit 1
printf '\033[31mERROR\033[0m failed to refresh token: refresh_token=rt_abcdefghijklmnopqrstuvwxyz0123 reused\n' >&2
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line
`)
	ctx := context.Background()
	var codex *CodexUsageClient
	var prepared *quotaProgram
	launcher := codexLauncherProgram(filepath.Join(
		core.ManagedHarnessInstallDir(codexTestCacheRoot(temp), core.HarnessKindCodex),
		filepath.FromSlash(core.CodexCLIEntrypoint)))
	if err := codexUsageStart(ctx, slog.Default(), &codex, temp, env, launcher, &prepared, nil); err != nil {
		t.Fatalf("started client: %v", err)
	}
	if _, err := codexUsagePrepare(ctx, &codex); err != nil {
		t.Fatalf("initialized client: %v", err)
	}

	stopped := codex
	codex = nil
	lines := stopped.shutdownWithDiagnostics(ctx, slog.Default())

	if len(lines) != codexStderrTailLines {
		t.Fatalf("%d lines: %q", len(lines), lines)
	}
	if lines[0] != "noise 6" {
		t.Fatalf("%q", lines[0])
	}
	if last := lines[len(lines)-1]; last != "ERROR failed to refresh token: refresh_token=[redacted] reused" {
		t.Fatalf("%q", last)
	}
}

func TestCodexRefreshStderrClassification(t *testing.T) {
	for _, tc := range []struct {
		message string
		verdict refreshVerdict
		status  int
	}{
		{"Your access token could not be refreshed because your refresh token was already used. Please log out and sign in again.", refreshVerdictRefused, 401},
		{"Your access token could not be refreshed because you have since logged out or signed in to another account.", refreshVerdictRetry, 0},
		{"Failed to refresh token: 400 Bad Request: {\"error\":\"invalid_grant\"}", refreshVerdictRefused, 400},
		{"Failed to refresh token: 403 Forbidden: forbidden", refreshVerdictRefused, 403},
		{"Failed to refresh token: 401 Unauthorized:", refreshVerdictRefused, 401},
		{"Failed to refresh token: 403 Forbidden:", refreshVerdictRefused, 403},
		{"Failed to refresh token: 400 Bad Request: invalid_client", refreshVerdictClientRejected, 400},
		{"Failed to refresh token: 429 Too Many Requests: invalid_grant", refreshVerdictRetry, 429},
		{"Failed to refresh token: 500 Internal Server Error: invalid_grant", refreshVerdictRetry, 500},
	} {
		t.Run(tc.message, func(t *testing.T) {
			got, status := classifyCodexRefreshStderr(codexFailedRefresh{lines: []string{"timestamp ERROR failed to refresh token while getting account: " + tc.message}, whole: true})
			if got.verdict != tc.verdict || status != tc.status {
				t.Fatalf("got %+v %d", got, status)
			}
		})
	}
}

func TestCodexImplicitRefreshRefusal(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("token_moved_%t", moved), func(t *testing.T) {
			dir := t.TempDir()
			writeCodexAuth(t, dir, 10*time.Hour, time.Hour)
			path := filepath.Join(dir, "auth.json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			replacement := strings.Replace(string(data), `"refresh_token":"refresh"`, `"refresh_token":"replacement"`, 1)
			if replacement == string(data) {
				t.Fatal("missing refresh token")
			}
			if err := os.WriteFile(filepath.Join(dir, "replacement"), []byte(replacement), 0600); err != nil {
				t.Fatal(err)
			}
			env, log := fakeCodexAppServer(dir, `#!/bin/sh
printf 'start\n' >> "$CODEX_USAGE_TEST_LOG.starts"
IFS= read -r line
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line
IFS= read -r line
if [ "$MOVE" = yes ]; then /bin/cp "$REPLACEMENT" "$AUTH"; fi
printf '%s\n' 'ERROR failed to refresh token while getting account: Failed to refresh token: 403 Forbidden: forbidden' >&2
printf '%s\n' '{"id":2,"result":{"account":null}}'
`)
			env["AUTH"], env["REPLACEMENT"] = path, filepath.Join(dir, "replacement")
			if moved {
				env["MOVE"] = "yes"
			}
			poll := func() {
				var client *CodexUsageClient
				root := managedCodexCacheRoot(dir)
				_, err := refreshCodexChatGPT(t.Context(), slog.Default(), &client, "test", path, dir, env, &root)
				if err == nil {
					t.Fatal("expected refusal")
				}
				if client != nil {
					client.Shutdown(t.Context(), slog.Default())
				}
			}
			poll()
			record := refusalRecordFor(core.HarnessKindCodex, path).refused()
			if (record != nil) == moved {
				t.Fatalf("record = %#v, moved = %v", record, moved)
			}
			poll()
			want := 1
			if moved {
				want = 2
			}
			if got := codexStarts(log); got != want {
				t.Fatalf("starts = %d, want %d", got, want)
			}
		})
	}
}

func TestCodexReplacementRechecksConcurrentRefusal(t *testing.T) {
	for _, tc := range []struct {
		name             string
		replace, refused bool
	}{
		{"same token refused", false, true},
		{"replacement refused", true, true},
		{"replacement subsequently refused", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "auth.json")
			writeCodexAuth(t, dir, 10*time.Hour, time.Hour)
			env, log := fakeCodexAppServer(dir, `#!/bin/sh
starts="$CODEX_USAGE_TEST_LOG.starts"
started=no
[ -e "$starts" ] && started=yes
printf 'start\n' >> "$starts"
IFS= read -r line
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line
IFS= read -r line
if [ "$started" = yes ]; then
  printf '%s\n' 'ERROR failed to refresh token while getting account: Failed to refresh token: 403 Forbidden: forbidden' >&2
  printf '%s\n' '{"id":2,"result":{"account":null}}'
else
  printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
  IFS= read -r line
  printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":10,"windowDurationMins":300}}}}'
  IFS= read -r line
  printf '%s\n' '{"id":4,"result":{"account":null}}'
fi
IFS= read -r line
`)
			root := managedCodexCacheRoot(dir)
			var client *CodexUsageClient
			if _, err := refreshCodexChatGPT(t.Context(), slog.Default(), &client, "test", path, dir, env, &root); err != nil {
				t.Fatal(err)
			}
			if client == nil {
				t.Fatal("missing cached client")
			}
			writeCodexAuth(t, dir, 10*time.Minute, time.Hour)
			prepare := func(launcher CodexLauncher, ctx context.Context, env map[string]string) (*quotaProgram, error) {
				done := make(chan error, 1)
				go func() {
					guard, err := core.CredentialWriteGuardAcquire(ctx, core.HarnessKindCodex, path)
					if err != nil {
						done <- err
						return
					}
					defer guard.Release()
					data, err := os.ReadFile(path)
					if err != nil {
						done <- err
						return
					}
					if tc.replace {
						data = []byte(strings.Replace(string(data), `"refresh_token":"refresh"`, `"refresh_token":"replacement"`, 1))
						if err = os.WriteFile(path, data, 0600); err != nil {
							done <- err
							return
						}
					}
					if tc.refused {
						fp, _ := codexRefreshFingerprint(data)
						refusalRecordFor(core.HarnessKindCodex, path).recordExchange(fp, true, RefusalKindHTTP{403})
					}
					done <- nil
				}()
				if err := <-done; err != nil {
					return nil, err
				}
				return launcher.prepare(ctx, env)
			}
			_, err := refreshCodexChatGPTWithPrepare(t.Context(), slog.Default(), &client, "test", path, dir, env, &root, prepare)
			if err == nil {
				t.Fatal("expected refusal")
			}
			if client != nil {
				client.Shutdown(t.Context(), slog.Default())
			}
			want := 1
			if !tc.refused {
				want = 2
			}
			if got := codexStarts(log); got != want {
				t.Fatalf("starts = %d, want %d", got, want)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			fp, _ := codexRefreshFingerprint(data)
			record := refusalRecordFor(core.HarnessKindCodex, path).refused()
			if record == nil || fp == nil || record.fingerprint != *fp {
				t.Fatalf("refusal = %#v, fingerprint = %v", record, fp)
			}
		})
	}
}

func TestCodexCachedLoginReplacement(t *testing.T) {
	for _, proactive := range []bool{false, true} {
		for _, during := range []bool{false, true} {
			t.Run(fmt.Sprintf("proactive_%t_during_%t", proactive, during), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "auth.json")
				writeCodexAuth(t, dir, 10*time.Hour, time.Hour)
				env, log := fakeCodexAppServer(dir, `#!/bin/sh
starts="$CODEX_USAGE_TEST_LOG.starts"
old=no
[ ! -e "$starts" ] && old=yes
printf 'start\n' >> "$starts"
IFS= read -r line
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line
IFS= read -r line
if [ "$old" = yes ]; then
  printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
  IFS= read -r line
  printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":10,"windowDurationMins":300}}}}'
  IFS= read -r line
  if [ -e "$SWAP" ]; then /bin/cp "$REPLACEMENT" "$CODEX_AUTH_FILE"; fi
  printf '%s\n' 'ERROR failed to refresh token while getting account: Failed to refresh token: 403 Forbidden: forbidden' >&2
  printf '%s\n' '{"id":4,"result":{"account":null}}'
else
  printf '%s\n' '{"id":2,"result":{"account":{"type":"chatgpt"}}}'
  case "$line" in
    *'"refreshToken":true'*)
      IFS= read -r line
      printf '%s\n' '{"id":3,"result":{"account":{"type":"chatgpt"}}}'
      IFS= read -r line
      printf '%s\n' '{"id":4,"result":{"rateLimits":{"primary":{"usedPercent":10,"windowDurationMins":300}}}}'
      ;;
    *)
      IFS= read -r line
      printf '%s\n' '{"id":3,"result":{"rateLimits":{"primary":{"usedPercent":10,"windowDurationMins":300}}}}'
      ;;
  esac
fi
IFS= read -r line
`)
				env["SWAP"], env["REPLACEMENT"] = filepath.Join(dir, "swap"), filepath.Join(dir, "replacement")
				root := managedCodexCacheRoot(dir)
				var client *CodexUsageClient
				if _, err := refreshCodexChatGPT(t.Context(), slog.Default(), &client, "test", path, dir, env, &root); err != nil {
					t.Fatal(err)
				}
				if client == nil {
					t.Fatal("missing cached process")
				}
				if proactive {
					writeCodexAuth(t, dir, 10*time.Minute, time.Hour)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				replacement := strings.Replace(string(data), `"refresh_token":"refresh"`, `"refresh_token":"replacement"`, 1)
				if replacement == string(data) {
					t.Fatal("missing refresh token")
				}
				if during {
					if err := os.WriteFile(env["REPLACEMENT"], []byte(replacement), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(env["SWAP"], nil, 0600); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, []byte(replacement), 0600); err != nil {
					t.Fatal(err)
				}
				_, err = refreshCodexChatGPT(t.Context(), slog.Default(), &client, "test", path, dir, env, &root)
				if client != nil {
					client.Shutdown(t.Context(), slog.Default())
				}
				if err != nil {
					t.Fatalf("replacement login: %v", err)
				}
				if got := codexStarts(log); got != 2 {
					t.Fatalf("starts = %d", got)
				}
				if rec := refusalRecordFor(core.HarnessKindCodex, path).refused(); rec != nil {
					t.Fatalf("replacement poisoned: %#v", rec)
				}
			})
		}
	}
}

func TestCodexRefreshRefusalSlotAndRetries(t *testing.T) {
	for _, tc := range []struct {
		name, message      string
		suppressed, client bool
	}{
		{"permanent", "Your access token could not be refreshed because your refresh token was revoked. Please log out and sign in again.", true, false},
		{"invalid grant", "Failed to refresh token: 400 Bad Request: {\"error\":\"invalid_grant\"}", true, false},
		{"forbidden", "Failed to refresh token: 403 Forbidden: forbidden", true, false},
		{"empty unauthorized", "Failed to refresh token: 401 Unauthorized: ", true, false},
		{"server", "Failed to refresh token: 500 Internal Server Error: failure", false, false},
		{"rate", "Failed to refresh token: 429 Too Many Requests: failure", false, false},
		{"no stderr", "", false, false},
		{"invalid client", "Failed to refresh token: 400 Bad Request: invalid_client", false, true},
		{"unauthorized client", "Failed to refresh token: 400 Bad Request: unauthorized_client", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeCodexAuth(t, dir, 10*time.Minute, time.Hour)
			env, log := fakeCodexAppServer(dir, `#!/bin/sh
printf 'start\n' >> "$CODEX_USAGE_TEST_LOG.starts"
IFS= read -r line
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line
IFS= read -r line
if [ -n "$FAILURE" ]; then printf 'ERROR failed to refresh token while getting account: %s\n' "$FAILURE" >&2; fi
printf '%s\n' '{"id":2,"result":{"account":null}}'
`)
			env["FAILURE"] = tc.message
			poll := func() error {
				var client *CodexUsageClient
				root := managedCodexCacheRoot(dir)
				_, err := refreshCodexChatGPT(t.Context(), slog.Default(), &client, "test", filepath.Join(dir, "auth.json"), dir, env, &root)
				if client != nil {
					client.Shutdown(t.Context(), slog.Default())
				}
				return err
			}
			if err := poll(); err == nil || (tc.client && !strings.Contains(err.Error(), "OAuth client")) {
				t.Fatalf("first: %v", err)
			}
			if err := poll(); err == nil {
				t.Fatal("second succeeded")
			}
			want := 2
			if tc.suppressed {
				want = 1
			}
			if got := codexStarts(log); got != want {
				t.Fatalf("starts = %d, want %d", got, want)
			}
			if tc.suppressed {
				path := filepath.Join(dir, "auth.json")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				// A document that does not parse says nothing about the
				// stored token: once it reads again unchanged, the refusal
				// still holds.
				if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				_ = poll()
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				before := codexStarts(log)
				_ = poll()
				if got := codexStarts(log); got != before {
					t.Fatalf("the refused token was sent again after an unreadable read: starts %d -> %d", before, got)
				}
				data = []byte(strings.Replace(string(data), `"refresh_token":"refresh"`, `"refresh_token":"replacement"`, 1))
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				before = codexStarts(log)
				_ = poll()
				if got := codexStarts(log); got != before+1 {
					t.Fatalf("after replacement starts %d -> %d", before, got)
				}
			}
		})
	}
}

func TestCodexRefreshRefusalSerializesPerSlot(t *testing.T) {
	dirs := []string{t.TempDir(), t.TempDir()}
	envs := make([]map[string]string, 2)
	logs := make([]string, 2)
	for i, dir := range dirs {
		writeCodexAuth(t, dir, 10*time.Minute, time.Hour)
		envs[i], logs[i] = fakeCodexAppServer(dir, `#!/bin/sh
printf 'start\n' >> "$CODEX_USAGE_TEST_LOG.starts"
IFS= read -r line
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line
IFS= read -r line
printf '%s\n' 'ERROR failed to refresh token while getting account: Failed to refresh token: 403 Forbidden: forbidden' >&2
printf '%s\n' '{"id":2,"result":{"account":null}}'
`)
	}
	poll := func(i int) {
		var client *CodexUsageClient
		root := managedCodexCacheRoot(dirs[i])
		_, _ = refreshCodexChatGPT(t.Context(), slog.Default(), &client, "test", filepath.Join(dirs[i], "auth.json"), dirs[i], envs[i], &root)
		if client != nil {
			client.Shutdown(t.Context(), slog.Default())
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); poll(0) }()
	}
	wg.Wait()
	poll(1)
	for i, log := range logs {
		if got := codexStarts(log); got != 1 {
			t.Fatalf("slot %d starts = %d", i, got)
		}
	}
}

// A refresh failure whose endpoint body spans several stderr lines, more
// than the tail keeps, is classified from its body, and none of it reaches
// the log, even once the marker line would have left the tail.
func TestCodexMultilineRefreshFailureIsClassifiedAndWithheld(t *testing.T) {
	temp := t.TempDir()
	env, _ := fakeCodexEnv(temp, `#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf 'before the failure\n' >&2
printf 'ERROR failed to refresh token while getting account: Failed to refresh token: 401 Unauthorized: {\n' >&2
printf '  "error": "invalid_client",\n' >&2
i=0
while [ "$i" -lt 25 ]; do
    printf '  "filler_%s": "x",\n' "$i" >&2
    i=$((i + 1))
done
printf '  "opaque": "secret-continuation-value"\n' >&2
printf '}\n' >&2
printf '%s\n' '{"id":2,"result":{"account":null}}'
IFS= read -r line
`)
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	var codex *CodexUsageClient
	var prepared *quotaProgram
	failure := refreshLoginWithCacheRoot(context.Background(), logger, &codex, temp, env, CodexLauncherHost, &prepared, nil)
	if failure == nil || !failure.ClientRejected || failure.Refusal != nil {
		t.Fatalf("%#v", failure)
	}
	text := logs.String()
	if strings.Contains(text, "secret-continuation-value") || strings.Contains(text, "invalid_client") {
		t.Fatalf("the endpoint body reached the log: %s", text)
	}
	if !strings.Contains(text, "before the failure") || !strings.Contains(text, "details withheld") {
		t.Fatalf("diagnostics: %s", text)
	}
}

// A refresh failure is classified before the tail's redaction, which would
// hide a code as long as refresh_token_invalidated.
func TestCodexRefreshFailureIsClassifiedBeforeRedaction(t *testing.T) {
	temp := t.TempDir()
	env, _ := fakeCodexEnv(temp, `#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf 'ERROR failed to refresh token while getting account: Failed to refresh token: 400 Bad Request: refresh_token_invalidated\n' >&2
printf '%s\n' '{"id":2,"result":{"account":null}}'
IFS= read -r line
`)
	var codex *CodexUsageClient
	var prepared *quotaProgram
	failure := refreshLoginWithCacheRoot(context.Background(), slog.Default(), &codex, temp, env, CodexLauncherHost, &prepared, nil)
	if failure == nil || failure.Refusal != (RefusalKindHTTP{Status: 400}) {
		t.Fatalf("%#v", failure)
	}
}

// An endpoint body longer than the failure buffer may hide a client error or
// a rate limit past its end: it is retried, never recorded as a refusal.
func TestCodexTruncatedRefreshFailureIsNotARefusal(t *testing.T) {
	temp := t.TempDir()
	env, _ := fakeCodexEnv(temp, `#!/bin/sh
IFS= read -r line || exit 1
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r line || exit 1
IFS= read -r line || exit 1
printf 'ERROR failed to refresh token while getting account: Failed to refresh token: 401 Unauthorized: {\n' >&2
i=0
while [ "$i" -lt 25 ]; do
    printf '  "filler_%s": "x",\n' "$i" >&2
    i=$((i + 1))
done
printf '  "error": "invalid_client"\n' >&2
printf '}\n' >&2
printf '%s\n' '{"id":2,"result":{"account":null}}'
IFS= read -r line
`)
	var codex *CodexUsageClient
	var prepared *quotaProgram
	failure := refreshLoginWithCacheRoot(context.Background(), slog.Default(), &codex, temp, env, CodexLauncherHost, &prepared, nil)
	if failure == nil || failure.Refusal != nil || failure.ClientRejected {
		t.Fatalf("%#v", failure)
	}
}
