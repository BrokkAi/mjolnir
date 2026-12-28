//go:build unix

package accounts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// claudeOwnerVariable makes this test binary the daemon that the test kills.
// Its value is the test's directory.
const claudeOwnerVariable = "MJ_TEST_CLAUDE_COMMAND_OWNER"

// The commands that only read end with a killed daemon. The login exchange
// does not: Anthropic has already spent the refresh token, so an exchange that
// is cut short loses the login.
func TestOnlyTheClaudeLoginExchangeOutlivesAKilledDaemon(t *testing.T) {
	commands := map[string]struct {
		survives bool
		run      func(root string) error
	}{
		"claude /usage": {run: func(root string) error {
			_, err := runClaudeUsage(context.Background(), nil, core.CancellableProcessExecutorWithTimeout(cliUsageTimeout),
				"read Claude usage", claudeProgram{command: filepath.Join(root, "claude")})
			return err
		}},
		"security": {run: func(root string) error {
			_, err := ReadClaudeKeychainLogin(core.NewBoundedProcessExecutor(KeychainReadTimeout))
			return err
		}},
		"claude auth login": {survives: true, run: func(root string) error {
			home := filepath.Join(root, "home")
			_, err := RefreshGrantIfDue(context.Background(), LoginSourceFile{Home: home}, map[string]string{"HOME": root},
				core.ProcessExecutor{}, ClaudeLauncherProgram{Value: filepath.Join(root, "claude")}, core.NewGate(),
				GrantRefreshTrigger{NowMs: core.EpochMillis()})
			return err
		}},
	}
	if root := os.Getenv(claudeOwnerVariable); root != "" {
		name, err := os.ReadFile(filepath.Join(root, "command"))
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("the command ended before its owner was killed: %v", commands[string(name)].run(root))
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, command := range commands {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			started, finish := filepath.Join(root, "started"), filepath.Join(root, "finish")
			for _, program := range []string{"claude", "security"} {
				script := fmt.Sprintf(`#!/bin/sh
trap '' TERM HUP INT
echo $$ > "%s.new"
mv "%s.new" "%s"
%s
echo done > "%s.done"
`, started, started, started, core.TestShellGate(t, core.PosixQuote(finish)), finish)
				if err := os.WriteFile(filepath.Join(root, program), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(root, "home"), 0o700); err != nil {
				t.Fatal(err)
			}
			for path, contents := range map[string]string{
				"command":                name,
				"home/.credentials.json": `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":1,"scopes":["user:inference"]}}`,
			} {
				if err := os.WriteFile(filepath.Join(root, path), []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			owner := exec.Command(self, "-test.run=^TestOnlyTheClaudeLoginExchangeOutlivesAKilledDaemon$")
			owner.Env = append(os.Environ(), claudeOwnerVariable+"="+root, "PATH="+root+":/usr/bin:/bin",
				"MJ_DATA_DIR="+filepath.Join(root, "data"))
			if err := owner.Start(); err != nil {
				t.Fatal(err)
			}
			killOwner := func() {
				_ = owner.Process.Kill()
				_ = owner.Wait()
			}
			defer killOwner()
			var pid int
			waitUntil(t, "the command never started", func() bool {
				report, err := os.ReadFile(started)
				if err != nil {
					return false
				}
				_, err = fmt.Sscan(string(report), &pid)
				return err == nil
			})
			t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
			killOwner()
			if !command.survives {
				waitUntil(t, "the command outlived its daemon", func() bool {
					return errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH)
				})
				return
			}
			// It can still finish its work after the daemon is gone.
			if err := os.WriteFile(finish, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "the exchange did not finish", func() bool {
				_, err := os.Stat(finish + ".done")
				return err == nil
			})
		})
	}
}

func waitUntil(t *testing.T, failure string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if !time.Now().Before(deadline) {
			t.Fatal(failure)
		}
	}
}
