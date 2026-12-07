// Port of mj-controller/src/migrate/cli.rs.

// The migration command lines.
//
// The parsers live with the orchestration they feed so `mj-cli` stays a thin
// adapter. They are optional: the daemon does not parse migration arguments.

package controller

// Rust derives: Debug, Args
type MigratePinArgs struct {
	Db string
}

// Rust derives: Debug, Args
type MigrateReceiveArgs struct {
	DataDir   *string
	ConfigDir *string
}

// Rust derives: Debug, Args
type MigrateArgs struct {
	// Configured SSH machine ID or OpenSSH destination for the new host.
	destination string
	// Stable SSH destination that the new host can use to reach this host.
	sourceHost *string
	// Machine ID to assign to this host in the migrated configuration.
	sourceMachineID *string
	// OpenSSH argument used from the destination to reach this host (repeatable).
	sourceSSHArg []string
	// OpenSSH argument used to reach the destination (repeatable).
	sshArg []string
	// Destination instance name.
	destInstance *string
	// Override the destination data directory.
	destDataDir *string
	// Override the destination configuration directory.
	destConfigDir *string
	// Path to the mj executable on the destination.
	remoteCommand string
	// Inspect and report the migration without changing either host.
	DryRun bool
	// Copy logs, diagnostics, backups, and other optional data.
	includeLogs bool
	// Copy the session history index.
	includeHistory bool
	// Leave the destination session history index untouched.
	skipHistory bool
	// Replace an existing destination session history index.
	overwriteHistory bool
	// Skip source-host connectivity checks when retiring this host.
	disconnectLocal bool
	// Report EC2 SSH ingress gaps without changing security groups.
	noAwsModify bool
	// Do not start the destination daemon after activation.
	noStart bool
}

// Rust: `From::from` for `MigrateOptions`.
func MigrateOptionsFromMigrateArgs(args MigrateArgs) MigrateOptions {
	panic("unported: mj-controller/src/migrate/cli.rs MigrateOptions::from")
}
