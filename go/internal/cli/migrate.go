// Port of mj-cli/src/migrate.rs, with the argument declarations of
// mj-controller/src/migrate/cli.rs, where Rust moved them in 5a104e11f to
// keep mj-cli under its crate-size budget; their cobra binding needs this
// package's clap layer, so they stay beside the commands in Go.
//
// Host migration commands and the source cutover owner. The commands' bodies
// drive mj-controller's migrate modules (preflight, protocol, transfer, pin);
// the daemon operations the cutover needs are the ones in daemon.go.

package cli

import (
	"bufio"
	"context"
	"os"
	"runtime"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/spf13/cobra"
)

// migratePinArgs are the arguments of the hidden `mj migrate-pin`.
type migratePinArgs struct {
	db string
}

func (args *migratePinArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.option("db", "", storeString(&args.db), required(), pathValue())
	leaf(cmd, run)
}

// migrateReceiveArgs are the arguments of the hidden `mj migrate-receive`.
type migrateReceiveArgs struct {
	dataDir   *string
	configDir *string
}

func (args *migrateReceiveArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.option("data_dir", "", storeOptional(&args.dataDir), pathValue())
	meta.option("config_dir", "", storeOptional(&args.configDir), pathValue())
	leaf(cmd, run)
}

// migrateArgs are the arguments of `mj migrate`.
type migrateArgs struct {
	// destination is the configured SSH machine ID or OpenSSH destination
	// for the new host.
	destination string
	// sourceHost is the stable SSH destination that the new host can use to
	// reach this host.
	sourceHost *string
	// sourceMachineID is the machine ID to assign to this host in the
	// migrated configuration.
	sourceMachineID *string
	// sourceSSHArg are OpenSSH arguments used from the destination to reach
	// this host.
	sourceSSHArg []string
	// sshArg are OpenSSH arguments used to reach the destination.
	sshArg []string
	// destInstance is the destination instance name.
	destInstance *string
	// destDataDir overrides the destination data directory.
	destDataDir *string
	// destConfigDir overrides the destination configuration directory.
	destConfigDir *string
	// remoteCommand is the path to the mj executable on the destination.
	remoteCommand string
	// dryRun inspects and reports the migration without changing either
	// host.
	dryRun bool
	// includeLogs copies logs, diagnostics, backups, and other optional data.
	includeLogs bool
	// includeHistory copies the session history index.
	includeHistory bool
	// skipHistory leaves the destination session history index untouched.
	skipHistory bool
	// overwriteHistory replaces an existing destination session history
	// index.
	overwriteHistory bool
	// disconnectLocal skips source-host connectivity checks when retiring
	// this host.
	disconnectLocal bool
	// noAWSModify reports EC2 SSH ingress gaps without changing security
	// groups.
	noAWSModify bool
	// noStart does not start the destination daemon after activation.
	noStart bool
}

// bind declares the arguments. The two repeatable OpenSSH arguments take
// values that begin with a hyphen (clap's allow_hyphen_values), which pflag
// always allows for an option's value.
func (args *migrateArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.positional("destination", "Configured SSH machine ID or OpenSSH destination for the new host", storeString(&args.destination), required())
	meta.option("source_host", "Stable SSH destination that the new host can use to reach this host", storeOptional(&args.sourceHost))
	meta.option("source_machine_id", "Machine ID to assign to this host in the migrated configuration", storeOptional(&args.sourceMachineID))
	meta.option("source_ssh_arg", "OpenSSH argument used from the destination to reach this host (repeatable)", appendString(&args.sourceSSHArg), multiple(), allowHyphenValues())
	meta.option("ssh_arg", "OpenSSH argument used to reach the destination (repeatable)", appendString(&args.sshArg), multiple(), allowHyphenValues())
	meta.option("dest_instance", "Destination instance name", storeOptional(&args.destInstance))
	meta.option("dest_data_dir", "Override the destination data directory", storeOptional(&args.destDataDir), pathValue())
	meta.option("dest_config_dir", "Override the destination configuration directory", storeOptional(&args.destConfigDir), pathValue())
	meta.option("remote_command", "Path to the mj executable on the destination", storeString(&args.remoteCommand), defaultValue("mj"))
	meta.flag(&args.dryRun, "dry_run", "Inspect and report the migration without changing either host")
	meta.flag(&args.includeLogs, "include_logs", "Copy logs, diagnostics, backups, and other optional data")
	meta.flag(&args.includeHistory, "include_history", "Copy the session history index")
	meta.flag(&args.skipHistory, "skip_history", "Leave the destination session history index untouched", conflictsWith("include_history"))
	meta.flag(&args.overwriteHistory, "overwrite_history", "Replace an existing destination session history index")
	meta.flag(&args.disconnectLocal, "disconnect_local", "Skip source-host connectivity checks when retiring this host")
	meta.flag(&args.noAWSModify, "no_aws_modify", "Report EC2 SSH ingress gaps without changing security groups")
	meta.flag(&args.noStart, "no_start", "Do not start the destination daemon after activation")
	leaf(cmd, run)
}

// errMigrateNotUnix is the refusal on a host that is not Unix. It is worded
// when it is asked for, in the language of the moment.
func errMigrateNotUnix() error { return l10n.Errorf("host migration only supports Unix hosts") }

// runMigratePin runs the pin helper on the database args.db, reading
// standard input and writing standard output (mj-controller's
// migrate::pin::run_pin_helper).
func runMigratePin(args migratePinArgs) error {
	if runtime.GOOS == "windows" {
		return errMigrateNotUnix()
	}
	return controller.RunPinHelper(args.db, bufio.NewReader(os.Stdin), os.Stdout)
}

// applyMigrateReceiveEnv points this process at the receiver's data and
// configuration directories, then applies the instance flag. Called from
// runMain before anything else starts.
func applyMigrateReceiveEnv(args migrateReceiveArgs, instance *string) error {
	if args.dataDir != nil {
		if err := os.Setenv("MJ_DATA_DIR", *args.dataDir); err != nil {
			return err
		}
	}
	if args.configDir != nil {
		if err := os.Setenv("MJ_CONFIG_DIR", *args.configDir); err != nil {
			return err
		}
	}
	return core.ApplyInstanceFlag(instance)
}

// runMigrateReceive runs the receiving side of a migration on standard input
// and output (mj-controller's migrate::orchestrator::run_receive), starting
// the daemon through connectOrStartWithHeldStartLock once the store is
// published.
func runMigrateReceive(args migrateReceiveArgs) error {
	if runtime.GOOS == "windows" {
		return errMigrateNotUnix()
	}
	return controller.RunReceive(func() error {
		daemon, err := connectOrStartWithHeldStartLock(context.Background())
		if err != nil {
			return err
		}
		// Rust maps the client to `()`, which drops it.
		daemon.Close()
		return nil
	})
}

// runMigrate moves this Mjolnir store to another Unix host over SSH.
func runMigrate(ctx context.Context, args migrateArgs) error {
	if runtime.GOOS == "windows" {
		return errMigrateNotUnix()
	}
	return controller.Run(ctx, args.options(), cliDaemon{})
}

// options is `args.into()`: the controller's view of the command line.
func (args *migrateArgs) options() controller.MigrateOptions {
	return controller.MigrateOptions{
		Destination:          args.destination,
		SourceHost:           args.sourceHost,
		SourceMachineID:      args.sourceMachineID,
		SourceSSHArg:         args.sourceSSHArg,
		SSHArg:               args.sshArg,
		DestInstance:         args.destInstance,
		DestDataDir:          args.destDataDir,
		DestConfigDir:        args.destConfigDir,
		RemoteCommand:        args.remoteCommand,
		DryRun:               args.dryRun,
		IncludeLogs:          args.includeLogs,
		IncludeSessionwiki:   args.includeHistory,
		SkipSessionwiki:      args.skipHistory,
		OverwriteSessionwiki: args.overwriteHistory,
		DisconnectLocal:      args.disconnectLocal,
		NoAwsModify:          args.noAWSModify,
		NoStart:              args.noStart,
	}
}

// cliDaemon is the daemon control the cutover uses (Rust's CliDaemon): the
// daemon operations of daemon.go, taken with a start guard the controller
// drops where Rust drops it.
type cliDaemon struct{}

// migrationStartGuard is the exclusive daemon start lock held through a
// migration's cutover. The controller calls Drop where Rust drops the guard.
type migrationStartGuard struct{ guard *daemonStartGuard }

// Drop releases the start lock; releasing it twice has no further effect.
func (g *migrationStartGuard) Drop() { g.guard.release() }

func (cliDaemon) DaemonConfiguredForContainer(ctx context.Context) bool {
	return daemonConfiguredForContainer(ctx)
}

func (cliDaemon) AcquireStartGuard(ctx context.Context, path string) (any, error) {
	guard, err := acquireStartGuard(ctx, path)
	if err != nil {
		return nil, err
	}
	return &migrationStartGuard{guard: guard}, nil
}

func (cliDaemon) StopInstanceHolding(ctx context.Context, guard any, force bool) (bool, error) {
	return stopInstanceHolding(ctx, guard.(*migrationStartGuard).guard, force)
}

func (cliDaemon) ConnectOrStartHolding(ctx context.Context, guard any) error {
	daemon, err := connectOrStartHolding(ctx, guard.(*migrationStartGuard).guard)
	if err != nil {
		return err
	}
	daemon.Close()
	return nil
}
