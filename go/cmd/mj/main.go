// Command mj is the Go build of Mjolnir's command-line client, dashboard and daemon.
package main

import (
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/cli"
	"github.com/BrokkAi/mjolnir/go/internal/daemon"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr, cli.DaemonHooks{RunDaemonProcess: daemon.RunDaemonProcess, SpawnRemoteDashboardWorkerPoller: daemon.SpawnRemoteDashboardWorkerPoller}))
}
