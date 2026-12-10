// Command mj is the Go build of Mjolnir's command-line client, dashboard and daemon.
package main

import (
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/cli"
	"github.com/BrokkAi/mjolnir/go/internal/daemon"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func main() {
	// Only the real process follows the environment's language, so a test
	// reads English on any machine.
	l10n.UseEnvironment(os.Getenv)
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr, cli.DaemonHooks{RunDaemonProcess: daemon.RunDaemonProcess, SpawnRemoteDashboardWorkerPoller: daemon.SpawnRemoteDashboardWorkerPoller}))
}
