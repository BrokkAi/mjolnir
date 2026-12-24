// Port of the cfg(test) arms of mj-worker/src/login_environment.rs: the one
// fixed login environment every worker test sees.

package worker

import (
	"context"
	"maps"
	"os"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

var (
	fixedLoginEnvironment     harnessinstall.LoginEnvironmentEnvironment
	fixedLoginEnvironmentOnce sync.Once
)

func init() {
	loginEnvironmentResolve = func(context.Context) (harnessinstall.LoginEnvironmentEnvironment, error) {
		fixedLoginEnvironmentOnce.Do(func() {
			fixedLoginEnvironment = harnessinstall.LoginEnvironmentEnvironment{}
			for _, name := range []string{
				"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TERM",
				// What Windows calls HOME and TMPDIR.
				"USERPROFILE", "TEMP", "TMP",
			} {
				if value, ok := os.LookupEnv(name); ok {
					fixedLoginEnvironment[name] = value
				}
			}
		})
		return maps.Clone(fixedLoginEnvironment), nil
	}
	loginEnvironmentWithOverrides = func(ctx context.Context, overrides harnessinstall.LoginEnvironmentEnvironment) (harnessinstall.LoginEnvironmentEnvironment, error) {
		environment, err := loginEnvironmentResolve(ctx)
		if err != nil {
			return nil, err
		}
		maps.Copy(environment, overrides)
		return environment, nil
	}
}

// liveTestEnvironment is the account's real login environment, discovered the
// way the worker binary does it: a login shell started from a cleared
// environment. It carries the profile's settings, such as `CODEX_HOME`, and
// nothing the test runner exported, such as `GIT_DIR` or `MJ_*` variables.
func liveTestEnvironment(t *testing.T) harnessinstall.LoginEnvironmentEnvironment {
	t.Helper()
	environment, err := harnessinstall.Discover(context.Background())
	if err != nil {
		t.Fatalf("live tests need the account's login environment: %v", err)
	}
	return environment
}
