// Port of mj-worker/src/login_environment.rs.

// The worker's one way to reach the process's login environment.
//
// Production delegates to harnessinstall. The worker's own unit tests get one
// fixed environment instead (login_environment_test.go): a login shell's
// startup would count against test deadlines and depend on the host's
// profile, no `MJ_*` variable from the session running the tests may leak
// in, and every test must see the same environment whichever runs first
// (#1859). Rust's `cfg(test)` is true only while the crate's unit tests are
// built; here the substitute is installed by an init function in a _test.go
// file, which only a test binary links, so no build tag or feature can turn
// it on elsewhere.
//
// Opt-in live tests launch real adapters under a real account, so they pass
// the account's discovered login environment explicitly through
// liveTestEnvironment.

package worker

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// loginEnvironmentResolve is the process's login environment.
var loginEnvironmentResolve = harnessinstall.Resolve

// loginEnvironmentWithOverrides is the login environment with overrides
// applied on top.
var loginEnvironmentWithOverrides = harnessinstall.WithOverrides

func resolveLoginEnvironment(ctx context.Context) (harnessinstall.LoginEnvironmentEnvironment, error) {
	return loginEnvironmentResolve(ctx)
}

func loginEnvironmentWith(ctx context.Context, overrides harnessinstall.LoginEnvironmentEnvironment) (harnessinstall.LoginEnvironmentEnvironment, error) {
	return loginEnvironmentWithOverrides(ctx, overrides)
}
