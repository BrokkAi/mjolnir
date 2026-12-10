// Port of mj-cli/src/acp.rs: `mj acp`, an ACP agent whose turns run as
// Mjolnir sessions.
//
// A program that speaks the Agent Client Protocol normally starts a coding
// harness as a child process and talks to it over standard input and output.
// This module makes Mjolnir look like one of those harnesses: the consumer
// starts `mj acp` instead, and every session it creates is a Mjolnir session,
// which means it runs on a configured target, appears in `mj sessions`, is
// indexed for search, and can be watched, steered, and resumed like any other.
//
// Everything here is a client of the documented HTTP API rather than of the
// daemon's internals. That is deliberate for two reasons: the adapter cannot
// depend on behavior no other consumer can, and it stays an honest test of the
// contract every other consumer sees.
//
// Standard output carries the protocol and nothing else. Mjolnir's diagnostic
// logging goes to a file, and its failures to standard error.
//
// The protocol runs on github.com/BrokkAi/acp-go's agent runtime, which
// answers every request in a goroutine of its own, so the Rust adapter's
// spawned tasks (a prompt or a session creation outliving its handler so the
// connection keeps reading) are the handlers themselves. What differs is the
// end of the connection. Rust drops the tasks a closed pipe leaves behind
// without running their cleanup, and the runtime here waits for its handlers,
// so every handler that waits on the daemon waits on the adapter's consumer
// context as well and leaves its bookkeeping untouched when that ends: a turn
// stays in the active set for stopActiveTurns, and a creation, which the
// tracker owns, still records the session it was admitted as.

package cli

import "github.com/spf13/cobra"

// acpArgs say where a consumer tells the adapter its sessions should run.
//
// Every flag is optional, and an omitted one falls back to the pair that
// `mj new` resolves the same way, so `mj acp` alone is a valid agent command.
type acpArgs struct {
	// profile is the profile the session runs its harness from.
	profile *string
	// target is the target template the session is provisioned on.
	target *string
	// bundle is an existing bundle to run. Without one the consumer's
	// working directory is the project, which is what a local target needs.
	bundle *string
	// at starts the workspace checked out at this full commit ID in the
	// bundle's primary repository (`--at SHA`, requires bundle).
	at *string
	// branch is, with at, the new branch to create there; otherwise the
	// existing branch to check out.
	branch *string
	// base records this Git revision as the diff base, when it should not
	// be at (`--base REV`).
	base      *string
	workspace workspaceName
	// onExit is what happens to the sessions this process created when it
	// exits.
	onExit exitPolicy
}

// exitPolicy is what the adapter does with its sessions when its consumer
// is gone.
//
// The policy runs once, when the adapter exits, over every session it
// created: a consumer that sends several prompts to one session, or opens
// several sessions, is not interrupted between them.
type exitPolicy string

const (
	// exitPolicyKeep leaves every session as it is, for a consumer a person
	// follows up on.
	exitPolicyKeep exitPolicy = "keep"
	// exitPolicySuspend checkpoints each session and releases its worker and
	// target, leaving a session a person can resume.
	exitPolicySuspend exitPolicy = "suspend"
	// exitPolicyDestroy destroys each session once its turn has stopped, for
	// a scheduler that takes its answer from the turn and wants nothing left
	// behind.
	exitPolicyDestroy exitPolicy = "destroy"
)

// bind declares the acp options on cmd.
func (args *acpArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.option("profile", "Profile the session runs its harness from", storeOptional(&args.profile))
	meta.option("target", "Target template the session is provisioned on", storeOptional(&args.target))
	meta.option("bundle", "Existing bundle to run. Without one the consumer's working directory is the project, which is what a local target needs", storeOptional(&args.bundle))
	meta.option("at", "Start the workspace checked out at this full commit ID in the bundle's primary repository", storeOptional(&args.at), withValueName("SHA"), requires("bundle"))
	meta.option("branch", "With --at, the new branch to create there; otherwise the existing branch to check out", storeOptional(&args.branch))
	meta.option("base", "Record this Git revision as the diff base, when it should not be --at", storeOptional(&args.base), withValueName("REV"))
	args.workspace.bind(cmd)
	args.onExit = exitPolicyKeep
	meta.option("on_exit", "What happens to the sessions this process created when it exits", func(raw string) error {
		args.onExit = exitPolicy(raw)
		return nil
	}, valueEnum(
		enumVariant{string(exitPolicyKeep), "Leave every session as it is, for a consumer a person follows up on"},
		enumVariant{string(exitPolicySuspend), "Checkpoint each session and release its worker and target, leaving a session a person can resume"},
		enumVariant{string(exitPolicyDestroy), "Destroy each session once its turn has stopped, for a scheduler that takes its answer from the turn and wants nothing left behind"},
	), defaultValue(string(exitPolicyKeep)))
	leaf(cmd, run)
}
