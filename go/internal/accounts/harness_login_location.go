package accounts

import (
	"context"
	"fmt"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// locatedLogin locates the same harness a local session uses and returns its
// environment, including the profile's configured home and any ambient tool
// environment the harness' shebangs and child tools need.
func locatedLogin(ctx context.Context, profile *core.HarnessProfile) (harnessinstall.Located, map[string]string, error) {
	_, statErr := os.Stat(profile.Home)
	createdHome := statErr != nil
	if err := os.MkdirAll(profile.Home, 0o777); err != nil {
		return harnessinstall.Located{}, nil, fmt.Errorf("create the harness profile home %s for sign-in: %w", profile.Home, err)
	}
	if createdHome {
		if err := os.Chmod(profile.Home, 0o700); err != nil {
			return harnessinstall.Located{}, nil, fmt.Errorf("restrict permissions on the harness profile home %s: %w", profile.Home, err)
		}
	}
	environment := configuredLoginEnvironment(profile)
	// A login or managed setup runs in the person's terminal, not in an
	// isolated worker. Its ambient display, browser, provider-key and tool
	// environment is already the one the CLI fallback inherits, so layer
	// profile overrides directly on it. Starting the account's interactive
	// login shell here would repeat potentially expensive startup before
	// every sign-in without producing a second fact the login path needs.
	launchEnvironment := loginAmbientEnvironment(environment)
	for _, name := range loginWithheldVariables(profile.Kind) {
		core.RemoveEnvironmentForTarget(launchEnvironment, name, core.ThisMachineOS())
	}
	policy := core.ExecutionPolicyConfiguredApprovals
	command, args := core.FallbackLaunch(profile.Kind, policy)
	located, err := harnessinstall.Locate(ctx, core.LocalHarnessRuntime(), profile.Kind, policy, command, args, launchEnvironment)
	if err != nil {
		return harnessinstall.Located{}, nil, err
	}
	core.ApplyEnvironmentForTarget(launchEnvironment, located.Environment, core.ThisMachineOS())
	return located, launchEnvironment, nil
}

// PrepareManagedProfile installs or validates the exact pinned harness for a
// managed profile without signing in. It owns the installation lease for the
// call and releases it before returning, so a session or sign-in can take its
// own lease without waiting on this setup.
func PrepareManagedProfile(ctx context.Context, profile *core.HarnessProfile) error {
	located, _, err := locatedLogin(ctx, profile)
	if err != nil {
		return err
	}
	located.Release()
	return nil
}
