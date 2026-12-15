// Command mj is the Go build of Mjolnir's command-line client, dashboard and daemon.
package main

import (
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/cli"
	"github.com/BrokkAi/mjolnir/go/internal/daemon"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == targets.AWSHelperArg {
		os.Exit(targets.RunAWSHelper(os.Stdin, os.Stdout, os.Stderr))
	}
	// Only the real process follows the environment's language, so a test
	// reads English on any machine.
	// A coding agent runs mj inside its session (MJ_SESSION_ID is set), and
	// text for the agent stays English whatever the person's language is.
	if _, inSession := os.LookupEnv("MJ_SESSION_ID"); !inSession {
		l10n.UseEnvironment(os.Getenv)
		// Without any LANG or LC_*, the system's own settings decide (the
		// Dock or a service starts mj with none; Windows has none).
		l10n.UseSystem(cli.SystemLocales)
		// The configuration's `language`, when it names one, replaces the
		// environment's choice; cli.Main reads it again once --instance is
		// known.
		cli.FollowConfiguredLanguage()
	}
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr, cli.DaemonHooks{RunDaemonProcess: daemon.RunDaemonProcess, SpawnRemoteDashboardWorkerPoller: daemon.SpawnRemoteDashboardWorkerPoller}))
}
