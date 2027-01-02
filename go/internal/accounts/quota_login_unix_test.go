//go:build unix

package accounts

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// A `codex app-server` stand-in that always serves account "account" and, while
// answering the rate-limit read, replaces auth.json with $STAGED_LOGIN, as
// another sign-in or Codex's own renewal would during a probe. It uses shell
// builtins only: PATH is the test directory.
const loginSwapScript = `#!/bin/sh
id=0
while IFS= read -r line; do
    case "$line" in *'"method":"initialized"'*) continue ;; esac
    id=$((id + 1))
    case "$line" in
        *'"method":"account/read"'*)
            printf '{"id":%s,"result":{"account":{"type":"chatgpt","accountId":"account"}}}\n' "$id" ;;
        *'"method":"account/rateLimits/read"'*)
            printf '%s\n' "$STAGED_LOGIN" > "$CODEX_AUTH_FILE"
            printf '{"id":%s,"result":{"rateLimits":{"primary":{"usedPercent":40,"windowDurationMins":300}}}}\n' "$id" ;;
        *) printf '{"id":%s,"result":{}}\n' "$id" ;;
    esac
done
`

// Hard-won: #2250: a probe that straddled a Codex account change saved the new account's quota under the old account's history and reset times
func TestCodexLoginReplacedDuringAProbeIsNeverRecordedOrReturned(t *testing.T) {
	// The database writer is process-wide, so the test runs in a child with its own store.
	const child = "MJ_CODEX_LOGIN_SWAP_TEST_CHILD"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("quota::tests", "TestCodexLoginReplacedDuringAProbeIsNeverRecordedOrReturned")).
			Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()

	for _, tc := range []struct {
		name, account string
		changed       bool
	}{
		{"the same account rotates its tokens", "account", false},
		{"another account signs in", "other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			writeCodexAuth(t, home, 10*time.Hour, time.Hour)
			environment, _ := fakeCodexAppServer(home, loginSwapScript)
			environment["STAGED_LOGIN"] = `{"auth_mode":"chatgpt","tokens":{"access_token":"rotated","refresh_token":"next","account_id":"` + tc.account + `"}}`
			request := codexQuotaRequest(home, environment)
			root := managedCodexCacheRoot(home)
			quotas := QuotaManager{cacheRoot: &root}
			defer quotas.Shutdown(context.Background())

			result := quotas.StartProbe(request)(t.Context())
			quotas.FinishProbe(&result)
			outcome, report := result.Outcome, result.Outcome.Report
			history, err := store.LoadQuotaHistorySince(request.CacheIdentity(), request.ProfileID, 0)
			if err != nil {
				t.Fatal(err)
			}
			cache, err := store.LoadQuotaCache(request.CacheIdentity())
			if err != nil {
				t.Fatal(err)
			}
			held := quotas.codexClients[request.ProfileID] != nil
			if outcome.SourceChanged != tc.changed || !outcome.CredentialsChanged {
				t.Fatalf("source changed = %v, credentials changed = %v", outcome.SourceChanged, outcome.CredentialsChanged)
			}
			if tc.changed {
				if report.Error == nil || report.RateLimitedUntilEpochSeconds != nil || len(report.Windows) != 0 || report.AccountIdentityHash != nil || len(history) != 0 || cache != nil || held {
					t.Fatalf("a probe across an account change returned or kept a reading: %+v, %d rows, cache %v, client %v", report, len(history), cache, held)
				}
				other := codexQuotaRequest(home, environment)
				if other.CacheIdentity() == request.CacheIdentity() {
					t.Fatal("the new account shares the old account's cache identity")
				}
				return
			}
			want := wiretypes.HashAccountIdentity(core.HarnessKindCodex, "account")
			if report.Error != nil || report.AccountIdentityHash == nil || *report.AccountIdentityHash != want || len(history) != 1 || cache == nil || !held {
				t.Fatalf("a rotation lost its reading: %+v, %d rows, cache %v, client %v", report, len(history), cache, held)
			}
			other := codexQuotaRequest(home, environment)
			if other.CacheIdentity() != request.CacheIdentity() {
				t.Fatal("rotating the tokens changed the cache identity")
			}
		})
	}
}
