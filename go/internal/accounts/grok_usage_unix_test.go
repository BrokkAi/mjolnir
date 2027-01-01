//go:build unix

// Port of the tests in mj-accounts/src/grok_usage.rs (Rust:
// `#[cfg(all(test, unix))]`).

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func fakeGrok(directory, script string) string {
	core.InstallFakeCommand(directory, "grok", script)
	return filepath.Join(directory, "grok")
}

func TestAnAgentThatExitsWithoutAnsweringIsReportedNotAwaited(t *testing.T) {
	directory := t.TempDir()
	fakeGrok(directory, "#!/bin/sh\nexit 0\n")

	_, err := GrokUsageQuery(context.Background(), slog.Default(), directory, map[string]string{"PATH": directory})

	if err != (GrokUsageError{Kind: GrokUsageErrorClosed}) {
		t.Fatalf("error = %#v", err)
	}
	if !strings.Contains(err.Error(), "grok agent stdio exited") {
		t.Fatalf("%v", err)
	}
}

// The usage probe measures the profile's saved login, so a login record, a
// login file, a switch that hides the saved login or another billing address
// in this process's environment must not reach Grok Build (#2824). The
// profile's home still does.
func TestTheGrokUsageProbeRunsWithoutTheDaemonsLoginVariables(t *testing.T) {
	directory := t.TempDir()
	seen := filepath.Join(directory, "seen")
	names := []string{"GROK_AUTH", "GROK_AUTH_PATH", "GROK_LOCAL_AUTH", "GROK_CLI_CHAT_PROXY_BASE_URL",
		"GROK_AUTH_PROVIDER_COMMAND", "CURSOR_AUTH_TOKEN", "CURSOR_API_KEY", "CURSOR_BACKEND_URL", "CURSOR_API_ENDPOINT", "GROK_HOME"}
	var report, want []string
	for _, name := range names {
		report = append(report, fmt.Sprintf(`%s=${%s-unset}`, name, name))
		want = append(want, name+"=unset")
	}
	want[len(want)-1] = "GROK_HOME=" + directory
	fakeGrok(directory, fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"%s\" > %s\n", strings.Join(report, " "), core.PosixQuote(seen)))
	for _, name := range names[:len(names)-1] {
		t.Setenv(name, "1")
	}

	_, _ = GrokUsageQuery(context.Background(), slog.Default(), directory, map[string]string{"PATH": directory, "GROK_HOME": directory})

	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the fake grok ran: %v", err)
	}
	if strings.TrimSpace(string(got)) != strings.Join(want, " ") {
		t.Fatalf("grok saw %q", got)
	}
}

// The harness installer and quota process must agree on the install
// receipt and retain its lease, so cache repair cannot replace a running
// CLI.
func TestAManagedQuotaHarnessStaysLeasedUntilItsChildStops(t *testing.T) {
	directory := t.TempDir()
	cache := filepath.Join(directory, "cache")
	root, err := core.ManagedHarnessCacheRoot(map[string]string{"XDG_CACHE_HOME": cache, "HOME": "", "LocalAppData": cache})
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(root, core.HarnessKindGrok)
	bin := filepath.Join(install, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeGrok(bin, "#!/bin/sh\nwhile IFS= read -r line; do :; done\n")
	if err := os.WriteFile(filepath.Join(install, core.LeaseFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(core.ManagedHarnessManifestForHarness(core.HarnessKindGrok))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install, core.ManifestFile), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	session, err := spawnGrokUsageSession(ctx, directory, map[string]string{
		"PATH":           directory,
		"GROK_HOME":      directory,
		"XDG_CACHE_HOME": cache,
	})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := os.OpenFile(filepath.Join(install, core.LeaseFile), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	tryLock := func() error {
		return syscall.Flock(int(lease.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err := tryLock(); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("the lease is not held while the child runs: %v", err)
	}
	// Drive the real stdio child; shutdown must retain the lease until it
	// closes stdin and reaps the process, then release it.
	if err := session.writeMessage(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}); err != nil {
		t.Fatal(err)
	}
	session.shutdown(ctx, slog.Default())
	if err := tryLock(); err != nil {
		t.Fatalf("lease released after quota child stops: %v", err)
	}
}

// Hard-won: 4de4844fb: a second PATH search changed the CLI under a different child cwd, and inherited GROK_HOME was ignored.
func TestQuotaCLISelectionSurvivesChildCwdAndInheritedHome(t *testing.T) {
	const childRoot = "MJ_GROK_LOOKUP_TEST_ROOT"
	if root, ok := os.LookupEnv(childRoot); ok {
		// This is an isolated child: no other test shares its cwd.
		if err := os.Chdir(filepath.Join(root, "daemon")); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(root, "selected")
		env := map[string]string{
			"QUOTA_PROGRAM_MARKER": marker,
			"XDG_CACHE_HOME":       "relative-cache-is-unusable",
			"PATH":                 strings.Join([]string{"relative", filepath.Join(root, "selected-bin")}, string(os.PathListSeparator)),
		}
		if _, err := GrokUsageQuery(context.Background(), slog.Default(), filepath.Join(root, "worker"), env); err != (GrokUsageError{Kind: GrokUsageErrorClosed}) {
			t.Fatalf("error = %#v", err)
		}
		if selected, err := os.ReadFile(marker); err != nil || string(selected) != "selected" {
			t.Fatalf("selected = %q, %v", selected, err)
		}
		delete(env, "PATH")
		if _, err := GrokUsageQuery(context.Background(), slog.Default(), filepath.Join(root, "worker"), env); err != (GrokUsageError{Kind: GrokUsageErrorClosed}) {
			t.Fatalf("error = %#v", err)
		}
		if selected, err := os.ReadFile(marker); err != nil || string(selected) != "inherited" {
			t.Fatalf("selected = %q, %v", selected, err)
		}
		return
	}
	root := t.TempDir()
	for _, relative := range []string{"daemon", "worker/relative", "selected-bin", "home/bin", "empty"} {
		if err := os.MkdirAll(filepath.Join(root, relative), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, fake := range [][2]string{
		{"selected-bin", "selected"},
		{"worker/relative", "wrong"},
		{"home/bin", "inherited"},
	} {
		fakeGrok(filepath.Join(root, fake[0]),
			fmt.Sprintf("#!/bin/sh\nprintf '%s' > \"$QUOTA_PROGRAM_MARKER\"\nexit 0\n", fake[1]))
	}
	targets.NewIsolatedTest(targets.TestName(
		"mj_accounts::grok_usage::tests",
		"TestQuotaCLISelectionSurvivesChildCwdAndInheritedHome",
	)).
		Env(childRoot, root).
		Env("GROK_HOME", filepath.Join(root, "home")).
		Env("PATH", filepath.Join(root, "empty")).
		IsolatedStore(filepath.Join(root, "child-instance")).
		Run(t)
}

func TestGrokWeeklyUsageAcrossLogins(t *testing.T) {
	home := t.TempDir()
	request := QuotaRefreshRequest{
		ProfileID: "p", Harness: core.HarnessKindGrok, AuthScheme: core.AuthSchemeNativeLogin{},
		SourceHome: home, Cwd: home, Environment: map[string]string{"PATH": home, "GROK_HOME": home},
		CodexSource: core.CodexQuotaSourceChatGptLogin{},
	}
	probe := func(legacy bool, used uint8, auth, identity string) wiretypes.ProfileQuota {
		t.Helper()
		usage := fmt.Sprintf(`"result":{"kind":"planUsage","period":"weekly","usedPercent":%d,"resetsAtMs":1893456000000}`, used)
		billing := `"error":{"code":-32000,"message":"unexpected fallback"}`
		if legacy {
			usage = `"error":{"code":-32601,"message":"Method not found","data":"unknown ACP extension method: x.ai/account/usage"}`
			billing = fmt.Sprintf(`"result":{"config":{"creditUsagePercent":%d,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","end":"2030-01-01T00:00:00Z"}}}`, used)
		}
		fakeGrok(home, fmt.Sprintf(`#!/bin/sh
id=0
while IFS= read -r line; do
  id=$((id+1))
  case "$line" in *'"id":'"$id"','*) ;; *) exit 1 ;; esac
  case "$line" in
    *initialize*) reply='"result":{"protocolVersion":1}' ;;
    *_x.ai/account/usage*) reply='%s' ;;
    *_x.ai/billing*) reply='%s' ;;
    *_x.ai/auth/info*) reply='%s' ;;
    *) exit 1 ;;
  esac
  echo '{"jsonrpc":"2.0","id":'"$id"','"$reply"'}'
done
`, usage, billing, auth))
		outcome, _ := refreshProfileWithCacheRoot(t.Context(), slog.Default(), request, nil, nil)
		q := outcome.Report
		if q.Error != nil {
			t.Fatal(*q.Error)
		}
		if w := q.WeeklyWindow(); w == nil || w.RemainingPercent == nil || *w.RemainingPercent != 100-used {
			t.Fatalf("want %d%% used, got %+v", used, q.Windows)
		}
		data, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "login-principal") || strings.Contains(string(data), "@example.invalid") {
			t.Error("quota JSON exposed Grok login")
		}
		if identity == "" {
			if q.AccountIdentityHash != nil {
				t.Error("failed identity lookup attributed usage")
			}
		} else if q.AccountIdentityHash == nil || *q.AccountIdentityHash != wiretypes.HashAccountIdentity(core.HarnessKindGrok, identity) {
			t.Errorf("wrong or missing account hash for %s", identity)
		}
		return q
	}

	const first = `"result":{"principalId":"login-principal","email":"user@example.invalid"}`
	const second = `"result":{"principalId":null,"email":"other@example.invalid"}`
	history := []wiretypes.ProfileQuota{
		probe(true, 17, first, "login-principal"),
		probe(false, 19, first, "login-principal"),
		probe(true, 70, second, "other@example.invalid"),
		probe(false, 71, second, "other@example.invalid"),
	}
	probe(false, 72, `"error":{"code":-32601,"message":"method unavailable"}`, "")
	for i := range history {
		history[i].RefreshedAtEpochSeconds = uint64(1000 + i*300)
	}
	cache := request.CacheIdentity()
	profile := QuotaUsageProfile{ProfileID: request.ProfileID, CacheIdentities: []string{cache}, Current: &QuotaReportPublication{CacheIdentity: cache, Report: &history[3]}}
	load := func(string, string, uint64, uint64) ([]wiretypes.ProfileQuota, error) { return history, nil }
	spans := [][2]int64{{1000000, 1899999}}
	rows, live := weeklyQuotaUsageWithLoader([]QuotaUsageProfile{profile}, spans, load)
	if len(rows) != 1 {
		t.Fatalf("want one profile, got %+v", rows)
	}
	check := func(label string, row core.ProfileQuotaUsage, points, seconds uint64) {
		t.Helper()
		if row.ConsumedBasisPoints == nil || row.CoveredSeconds == nil {
			t.Errorf("%s missing measured usage", label)
		} else if *row.ConsumedBasisPoints != points || *row.CoveredSeconds != seconds {
			t.Errorf("%s measured %d basis points in %ds, want %d in %ds", label, *row.ConsumedBasisPoints, *row.CoveredSeconds, points, seconds)
		}
	}
	check("history", rows[0], 300, 600)
	check("live", live[request.ProfileID], 100, 300)

	// The first reading after a switch has no rate of its own yet.
	history = history[:3]
	profile.Current.Report = &history[2]
	_, live = weeklyQuotaUsageWithLoader([]QuotaUsageProfile{profile}, spans, load)
	if row, ok := live[request.ProfileID]; !ok || row.ConsumedBasisPoints != nil {
		t.Error("first reading inherited a rate from the previous account")
	}
}

func TestGrokUsageDoesNotRetryAuthFailureAsLegacyBilling(t *testing.T) {
	home := t.TempDir()
	fakeGrok(home, `#!/bin/sh
while IFS= read -r line; do
 case "$line" in
 *initialize*) echo '{"id":1,"result":{"protocolVersion":1}}' ;;
 *_x.ai/account/usage*) echo '{"id":2,"error":{"code":-32000,"message":"unauthorized"}}' ;;
 *) echo "$line" > unexpected; exit 1 ;;
 esac
done
`)
	_, err := GrokUsageQuery(t.Context(), slog.Default(), home, map[string]string{"PATH": home, "GROK_HOME": home})
	if err != (GrokUsageError{Kind: GrokUsageErrorRejected, Detail: "unauthorized"}) {
		t.Fatalf("error = %#v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "unexpected")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected request after auth error: %v", err)
	}
}
