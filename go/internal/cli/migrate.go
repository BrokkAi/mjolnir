// Port of mj-cli/src/migrate.rs, with the argument declarations of
// mj-controller/src/migrate/cli.rs, where Rust moved them in 5a104e11f to
// keep mj-cli under its crate-size budget; their cobra binding needs this
// package's clap layer, so they stay beside the commands in Go.
//
// Host migration commands and the source cutover owner. The commands' bodies
// drive mj-controller's migrate modules (preflight, protocol, transfer, pin),
// which the Go build does not have yet, so they fail visibly with
// errNotPorted; the arguments, the hidden commands' early dispatch and the
// receiver's environment are ported.

package cli

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/spf13/cobra"
)

// migratePinArgs are the arguments of the hidden `mj migrate-pin`.
type migratePinArgs struct {
	db string
}

func (args *migratePinArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.option("db", "", storeString(&args.db), required())
	leaf(cmd, run)
}

// migrateReceiveArgs are the arguments of the hidden `mj migrate-receive`.
type migrateReceiveArgs struct {
	dataDir   *string
	configDir *string
}

func (args *migrateReceiveArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.option("data_dir", "", storeOptional(&args.dataDir))
	meta.option("config_dir", "", storeOptional(&args.configDir))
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
	// includeSessionwiki copies the SessionWiki index.
	includeSessionwiki bool
	// skipSessionwiki leaves the destination SessionWiki index untouched.
	skipSessionwiki bool
	// overwriteSessionwiki replaces an existing destination SessionWiki
	// index.
	overwriteSessionwiki bool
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
	meta.option("source_ssh_arg", "OpenSSH argument used from the destination to reach this host (repeatable)", appendString(&args.sourceSSHArg), multiple())
	meta.option("ssh_arg", "OpenSSH argument used to reach the destination (repeatable)", appendString(&args.sshArg), multiple())
	meta.option("dest_instance", "Destination instance name", storeOptional(&args.destInstance))
	meta.option("dest_data_dir", "Override the destination data directory", storeOptional(&args.destDataDir))
	meta.option("dest_config_dir", "Override the destination configuration directory", storeOptional(&args.destConfigDir))
	meta.option("remote_command", "Path to the mj executable on the destination", storeString(&args.remoteCommand), defaultValue("mj"))
	meta.flag(&args.dryRun, "dry_run", "Inspect and report the migration without changing either host")
	meta.flag(&args.includeLogs, "include_logs", "Copy logs, diagnostics, backups, and other optional data")
	meta.flag(&args.includeSessionwiki, "include_sessionwiki", "Copy the SessionWiki index")
	meta.flag(&args.skipSessionwiki, "skip_sessionwiki", "Leave the destination SessionWiki index untouched", conflictsWith("include_sessionwiki"))
	meta.flag(&args.overwriteSessionwiki, "overwrite_sessionwiki", "Replace an existing destination SessionWiki index")
	meta.flag(&args.disconnectLocal, "disconnect_local", "Skip source-host connectivity checks when retiring this host")
	meta.flag(&args.noAWSModify, "no_aws_modify", "Report EC2 SSH ingress gaps without changing security groups")
	meta.flag(&args.noStart, "no_start", "Do not start the destination daemon after activation")
	leaf(cmd, run)
}

// errMigrateNotUnix is the refusal on a host that is not Unix.
var errMigrateNotUnix = errors.New("host migration only supports Unix hosts")

// runMigratePin runs the pin helper on the database args.db, reading
// standard input and writing standard output (mj-controller's
// migrate::pin::run_pin_helper).
func runMigratePin(args migratePinArgs) error {
	if runtime.GOOS == "windows" {
		return errMigrateNotUnix
	}
	return fmt.Errorf("mj migrate-pin: the pin helper is mj-controller's migrate::pin: %w", errNotPorted)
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
// and output (mj-controller's migrate::transfer::run_receiver), starting the
// daemon through connectOrStartWithHeldStartLock once the store is
// published.
func runMigrateReceive(args migrateReceiveArgs) error {
	if runtime.GOOS == "windows" {
		return errMigrateNotUnix
	}
	return fmt.Errorf("mj migrate-receive: the receiver is mj-controller's migrate::transfer: %w", errNotPorted)
}

// runMigrate moves this Mjolnir store to another Unix host over SSH.
func runMigrate(args migrateArgs) error {
	if runtime.GOOS == "windows" {
		return errMigrateNotUnix
	}
	return fmt.Errorf("mj migrate: the preflight, transfer and cutover are mj-controller's migrate modules: %w", errNotPorted)
}
