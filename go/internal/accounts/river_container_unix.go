//go:build unix

package accounts

import (
	"context"
	"errors"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The ACP probe must run without a PTY. Rebuild its engine invocation for
// the terminal method so the PTY reaches River through both SSH and run.
func prepareRiverLogin(ctx context.Context, profile *core.HarnessProfile, r core.RiverContainer, sites []core.SessionSite, options LoginOptions) (core.CommandSpec, error) {
	if err := core.CreateCredentialDirectory(profile.Home); err != nil {
		return core.CommandSpec{}, err
	}
	args := []string{"login"}
	if !options.CLI {
		cmd, err := riverContainerCommand(profile, r, sites, nil)
		if err != nil {
			return core.CommandSpec{}, err
		}
		session, err := acpSessionStart(ctx, profile.Kind, profile.Home, cmd.Program, cmd.Args, loginAmbientEnvironment(nil))
		if err != nil {
			return core.CommandSpec{}, err
		}
		defer session.close()
		method, err := selectAuthMethod(session.methods, options.Method)
		session.shutdown()
		if err != nil {
			return core.CommandSpec{}, err
		}
		// Older adapters also set a legacy command in _meta. Never run
		// that guest path on the controller. Only accept the known action.
		if method.id != "river-login" || method.terminal == nil || !slices.Equal(method.terminal.args, args) || len(method.terminal.env) > 0 {
			return core.CommandSpec{}, errors.New("the River image must advertise standard river-login terminal authentication")
		}
		args = method.terminal.args
	}
	restoreDefaultSIGINT()
	return riverContainerCommand(profile, r, sites, nil, args...)
}
