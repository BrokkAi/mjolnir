// The commands of mj-cli/src/main.rs's run_command that open the dashboard:
// `mj`, `mj go`, `mj simple` and `mj workspaces` without a subcommand. Every
// other command runs through runCommand.

package cli

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// opensWorkspaceDashboard is whether the command is the dashboard itself or
// its workspace manager, which are the commands that check for an update
// first.
func opensWorkspaceDashboard(parsed command) bool {
	switch parsed := parsed.(type) {
	case nil:
		return true
	case commandWorkspaces:
		return parsed.args.command == nil
	default:
		return false
	}
}

// opensDashboard is whether the command opens the dashboard.
func opensDashboard(parsed command) bool {
	switch parsed.(type) {
	case commandGo, commandSimple:
		return true
	default:
		return opensWorkspaceDashboard(parsed)
	}
}

// runCommandExit is Rust's run_command: it runs one parsed command and says
// how a dashboard it opened ended.
func runCommandExit(ctx context.Context, parsed command, requestedWorkspace *string, updateNotice controller.StartupUpdateNotice, noSplash bool, logFile *string, hooks DaemonHooks) (dashboardExit, error) {
	// A computer that has never run a daemon is asked where it runs before
	// anything connects to one. `go` and `simple` prepare their project
	// against the daemon, so the answer has to come before they do. They
	// refuse `--workspace` below; that usage error comes before a question
	// whose answer would be saved.
	refusedWorkspace := false
	if requestedWorkspace != nil {
		switch parsed.(type) {
		case commandGo, commandSimple:
			refusedWorkspace = true
		default:
		}
	}
	if !refusedWorkspace && opensDashboard(parsed) && stdinAndStdoutAreTerminals() {
		choice, err := askWhereDaemonRuns(ctx)
		if err != nil {
			return nil, err
		}
		if choice == placementChoiceCancelled {
			return dashboardExitInterrupted{}, nil
		}
	}
	switch parsed := parsed.(type) {
	case nil:
		return runWorkspaceDashboard(ctx, requestedWorkspace, false, nil, updateNotice, noSplash, hooks)
	case commandGo:
		if requestedWorkspace != nil {
			return nil, l10n.Errorf("mj go selects its workspace from the folder; omit --workspace")
		}
		args := parsed.args
		setup := args.setup || args.globalDefault
		prepared, err := core.SpawnBlocking(func() preparedGoMode {
			mode, err := goPrepare(args)
			return preparedGoMode{mode: mode, err: err}
		}).Join(ctx)
		if err != nil {
			return nil, l10n.Errorf("prepare fast start: %w", err)
		}
		if prepared.err != nil {
			return nil, prepared.err
		}
		// `mj go` never runs the startup update check.
		return runWorkspaceDashboard(ctx, nil, false, &dashboardGo{mode: prepared.mode, setup: setup}, nil, noSplash, hooks)
	case commandSimple:
		if requestedWorkspace != nil {
			return nil, l10n.Errorf("mj simple selects its workspace from the folder; omit --workspace")
		}
		args := parsed.args
		prepared, err := core.SpawnBlocking(func() preparedGoMode {
			mode, err := simplePrepare(ctx, args)
			return preparedGoMode{mode: mode, err: err}
		}).Join(ctx)
		if err != nil {
			return nil, l10n.Errorf("prepare simple mode: %w", err)
		}
		if prepared.err != nil {
			return nil, prepared.err
		}
		// `mj simple` never runs the startup update check or setup flow.
		return runWorkspaceDashboard(ctx, nil, false, &dashboardGo{mode: prepared.mode}, nil, noSplash, hooks)
	case commandWorkspaces:
		if parsed.args.command == nil {
			return runWorkspaceDashboard(ctx, requestedWorkspace, true, nil, updateNotice, noSplash, hooks)
		}
	default:
	}
	return dashboardExitNormal{}, runCommand(ctx, parsed, requestedWorkspace, noSplash, logFile, hooks)
}

// preparedGoMode is what goPrepare and simplePrepare return, carried out of
// the blocking task that ran them.
type preparedGoMode struct {
	mode tui.GoMode
	err  error
}
