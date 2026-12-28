package accounts

import (
	"log/slog"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// #1861. Only the login owner may launch Claude, even when a usage request
// encounters an expired token or an HTTP rejection.
func TestClaudeKeychainUsage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		expiresInMs  int64
		rejectFirst  bool
		wantHeaders  []string
		wantRenewals int
	}{
		{"near expiry", 60_000, false, []string{"Bearer access-1"}, 0},
		{"expired", -1, false, []string{"Bearer access-2"}, 1},
		{"401 retry", claudeOneHourMs, true, []string{"Bearer access-1", "Bearer access-2"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mac := newClaudeFakeMac(t, dir, 0, tc.expiresInMs)
			endpoint, server := spawnClaudeUsageServer(t, tc.rejectFirst)
			report, err := queryWithRuntime(t.Context(), slog.Default(), claudeKeychainSource(dir, mac),
				map[string]string{}, endpoint, &claudeFakeExecutor{execute: mac.run}, ClaudeLauncherProgram{Value: "claude"})
			if err != nil {
				t.Fatal(err)
			}
			if report.Week == nil || report.Week.RemainingPercent != 60 {
				t.Fatalf("week = %#v", report.Week)
			}
			if got := server.seen(); !slices.Equal(got, tc.wantHeaders) {
				t.Errorf("usage requests = %q, want %q", got, tc.wantHeaders)
			}
			if got := len(mac.runs()); got != tc.wantRenewals {
				t.Errorf("Claude invocations = %d, want %d", got, tc.wantRenewals)
			}
		})
	}
}

// Hard-won: #1861: the macOS quota CLI could resend a refused refresh token.
func TestClaudeKeychainUsageHonorsScheduledRefusal(t *testing.T) {
	for _, tc := range []struct {
		name        string
		expiresInMs int64
		wantHeaders []string
	}{
		{"expired", -1, nil},
		{"near expiry then 401", 60_000, []string{"Bearer access-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mac := newClaudeFakeMac(t, dir, 0, tc.expiresInMs)
			source := claudeKeychainSource(dir, mac)
			login := &claudeFailingLogin{stderr: claudeRefusal400}
			launcher := ClaudeLauncherProgram{Value: "claude"}
			found, err := RefreshGrantIfDue(t.Context(), source, map[string]string{}, login.executor(), launcher,
				core.NewGate(), GrantRefreshTrigger{NowMs: core.EpochMillis()})
			if err != nil || found != GrantRefresh(claudeRefusedHTTP400) {
				t.Fatalf("scheduled renewal = %v, %v", found, err)
			}

			// A refused refresh token leaves the access token usable until
			// expiry or rejection. Neither allows spending the refresh token again.
			endpoint, server := spawnClaudeUsageServer(t, true)
			_, err = queryWithRuntime(t.Context(), slog.Default(), source, map[string]string{}, endpoint, login.executor(), launcher)
			if refused, ok := err.(ClaudeUsageErrorRefreshRefused); !ok || refused.Kind != claudeRefusedHTTP400.Kind {
				t.Fatalf("usage error = %#v", err)
			}
			if got := server.seen(); !slices.Equal(got, tc.wantHeaders) {
				t.Errorf("usage requests = %q, want %q", got, tc.wantHeaders)
			}
			if got := login.seen(); !slices.Equal(got, []string{"refresh-1"}) {
				t.Errorf("Claude invocations used refresh tokens %q", got)
			}
		})
	}
}
