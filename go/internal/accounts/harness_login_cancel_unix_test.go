//go:build !windows

package accounts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestCancelledLoginReportsWrittenCredentials(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	script := filepath.Join(dir, "codex")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '{\"token\":\"new\"}' > \"$CODEX_HOME/auth.json\"\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"PATH": dir + string(os.PathListSeparator) + os.Getenv("PATH")})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		changed bool
		err     error
	}
	resultCh := make(chan result, 1)
	go func() {
		_, changed, err := Login(ctx, "codex", &profile, LoginOptions{CLI: true})
		resultCh <- result{changed, err}
	}()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatal("login did not write credentials")
		case <-ticker.C:
			if _, err := os.Stat(filepath.Join(home, "auth.json")); err == nil {
				cancel()
				got := <-resultCh
				if !got.changed || !errors.Is(got.err, context.Canceled) {
					t.Fatalf("changed=%v error=%v", got.changed, got.err)
				}
				return
			}
		}
	}
}

func TestClaudeLoginContinuesWhenSetupTokenUnreadable(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	for _, repair := range []bool{false, true} {
		t.Run(fmt.Sprintf("repair=%t", repair), func(t *testing.T) {
			dir := t.TempDir()
			home := t.TempDir()
			profileID := fmt.Sprintf("claude-%t", repair)
			tokenPath := core.ClaudeOauthTokenPath(profileID)
			if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tokenPath, []byte("bad\nmultiline"), 0o600); err != nil {
				t.Fatal(err)
			}
			body := "#!/bin/sh\nprintf '{\"claudeAiOauth\":{\"accessToken\":\"new\"}}' > \"$CLAUDE_CONFIG_DIR/.credentials.json\"\n"
			if repair {
				body += "rm \"$TEST_TOKEN_PATH\"\n"
			}
			if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
			profile.Environment = core.EnvironmentFromMap(map[string]string{"PATH": dir + string(os.PathListSeparator) + os.Getenv("PATH"), "TEST_TOKEN_PATH": tokenPath})
			code, changed, err := Login(t.Context(), profileID, &profile, LoginOptions{CLI: true})
			if err != nil || code != 0 || !changed {
				t.Fatalf("code=%d changed=%v error=%v", code, changed, err)
			}
			if _, err := os.Stat(filepath.Join(home, ".credentials.json")); err != nil {
				t.Fatalf("login did not run: %v", err)
			}
		})
	}
}
