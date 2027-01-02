// Port of mj-cli/src/main.rs, apart from the cli and command types and the
// cobra command tree, which are in root.go.
//
// main.rs owns the command-line surface and the one-shot subcommands. The
// long-running surfaces live beside it: the dashboard drives the terminal UI,
// pollers the background feeds both of them read, and import session
// adoption.
//
// Rust-only process setup has no Go counterpart: jemalloc as the global
// allocator with its `malloc_conf` arena limit (Go's allocator and scavenger
// return memory themselves), rustls' crypto provider, the test-hooks
// feature, and the test-fixture startup macro.

package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildid"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
)

// workspaceName is `--workspace` for the commands that work in a workspace.
// It was a global option, so `--help` showed it on every command, including
// the many where it did nothing (F-16).
type workspaceName struct {
	// name is the workspace to work in, by name. `mj new` and `mj acp`
	// require it. `mj sessions` and `mj events` show only that workspace
	// when it is given, and every workspace when it is not. `mj import`, and
	// `mj resume --history` when it imports another tool's session, put the
	// session in it, and need it when the instance has more than one
	// workspace. Flag `--workspace NAME`, clap id `workspace_name`.
	name *string
}

// workspaceNameHelp is the help of the flattened `--workspace`.
const workspaceNameHelp = "Workspace to work in, by name. `mj new` and `mj acp` require it. `mj sessions` and `mj events` show only that workspace when it is given, and every workspace when it is not. `mj import`, and `mj resume --history` when it imports another tool's session, put the session in it, and need it when the instance has more than one workspace"

// bind declares the flattened `--workspace NAME` option on cmd (the clap
// derive of WorkspaceName).
func (w *workspaceName) bind(cmd *cobra.Command) {
	meta := clapOf(cmd)
	meta.flatten("WorkspaceName", func() {
		meta.option("workspace_name", workspaceNameHelp, storeOptional(&w.name), withLong("workspace"), withValueName("NAME"))
	})
}

// or is the name given with the command, or else the one given before it.
func (w workspaceName) or(beforeCommand *string) *string {
	if w.name != nil {
		return w.name
	}
	return beforeCommand
}

// removedCommandArgs is whatever was passed to a removed command. It is
// accepted only so the command can name its replacement instead of failing
// on its arguments.
type removedCommandArgs struct {
	// rest is every argument, hidden, trailing, hyphen values allowed.
	rest []string
}

// bind declares the hidden trailing arguments on cmd.
func (args *removedCommandArgs) bind(cmd *cobra.Command, run func() error) {
	clapOf(cmd).positional("rest", "", appendString(&args.rest), multiple(), hidden(), trailingHyphenValues())
	leaf(cmd, run)
}

// replacementNotice is what a removed command was replaced by, for a command
// that was removed.
func replacementNotice(parsed command) (string, bool) {
	switch parsed.(type) {
	case commandCheckpoint:
		return l10n.F("`mj checkpoint` was removed; `%s` saves the session", core.MjCommand("suspend")), true
	case commandClose:
		return l10n.F("`mj close` was replaced by `%s` and `%s`", core.MjCommand("suspend"), core.MjCommand("destroy")), true
	case commandCancelTurn:
		return l10n.F("`mj cancel-turn` was replaced by `%s`", core.MjCommand("interrupt-turn")), true
	default:
	}
	return "", false
}

// workspacesArgs: `mj workspaces` on its own opens the workspace manager in
// the dashboard, as it always has. The subcommands are the non-interactive
// form a script uses.
type workspacesArgs struct {
	// command is nil for plain `mj workspaces`.
	command workspacesCommand
}

// bind declares the workspaces subcommands on cmd; run runs the parsed
// command.
func (args *workspacesArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	var list workspacesListArgs
	listCmd := subcommand("list", "List the workspaces sessions can be created in")
	meta.subcommand(listCmd)
	list.bind(listCmd, func() error {
		args.command = workspacesCommandList{list}
		return run()
	})
	var create workspaceCreateArgs
	createCmd := subcommand("create", "Create a workspace, or select the one that already has the name")
	meta.subcommand(createCmd)
	create.bind(createCmd, func() error {
		args.command = workspacesCommandCreate{create}
		return run()
	})
	var export workspaceExportArgs
	exportCmd := subcommand("export", "Export a workspace's sessions to a new instance database")
	meta.subcommand(exportCmd)
	export.bind(exportCmd, func() error {
		args.command = workspacesCommandExport{export}
		return run()
	})
	group(cmd, false, run)
}

// workspacesCommand is a `mj workspaces` subcommand.
//
//sumtype:decl
type workspacesCommand interface{ isWorkspacesCommand() }

// workspacesCommandList lists the workspaces sessions can be created in.
type workspacesCommandList struct{ args workspacesListArgs }

// workspacesCommandCreate creates a workspace, or selects the one that
// already has the name.
type workspacesCommandCreate struct{ args workspaceCreateArgs }

type workspacesCommandExport struct{ args workspaceExportArgs }

func (workspacesCommandExport) isWorkspacesCommand() {}
func (workspacesCommandList) isWorkspacesCommand()   {}
func (workspacesCommandCreate) isWorkspacesCommand() {}

// daemonArgs are the arguments of `mj daemon`.
type daemonArgs struct {
	command daemonCommand
}

// bind declares the daemon subcommands on cmd; run runs the parsed command.
func (args *daemonArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)

	var endpoint daemonCommandEndpoint
	endpointCmd := subcommand("endpoint", "Print the local authenticated control endpoint for an SSH client")
	meta.subcommand(endpointCmd)
	endpointClap := clapOf(endpointCmd)
	endpointClap.flag(&endpoint.json, "json", "Emit exactly one JSON object containing control credentials", required())
	endpointClap.flag(&endpoint.existing, "existing", "Fail if no daemon is running; never start one")
	leaf(endpointCmd, func() error {
		args.command = endpoint
		return run()
	})

	afkCmd := subcommand("afk", "Set or show whether the operator is away")
	meta.subcommand(afkCmd)
	afkClap := clapOf(afkCmd)
	for _, variant := range []struct {
		name    string
		command afkCommand
	}{{"on", afkCommandOn}, {"off", afkCommandOff}, {"status", afkCommandStatus}} {
		variantCmd := subcommand(variant.name, "")
		afkClap.subcommand(variantCmd)
		leaf(variantCmd, func() error {
			args.command = daemonCommandAfk{command: variant.command}
			return run()
		})
	}
	group(afkCmd, true, nil)

	statusCmd := subcommand("status", "Show daemon PID, version, start time, and client count")
	meta.subcommand(statusCmd)
	leaf(statusCmd, func() error {
		args.command = daemonCommandStatus{}
		return run()
	})

	var stop daemonStopArgs
	stopCmd := subcommand("stop", "Stop the daemon. A graceful stop leaves detached workers running unless `--suspend-sessions` suspends them first")
	meta.subcommand(stopCmd)
	stop.bind(stopCmd, func() error {
		args.command = daemonCommandStop{args: stop}
		return run()
	})

	restartCmd := subcommand("restart", "Gracefully replace the daemon with this Mjolnir build")
	meta.subcommand(restartCmd)
	leaf(restartCmd, func() error {
		args.command = daemonCommandRestart{}
		return run()
	})

	var fence daemonFenceArgs
	fenceCmd := subcommand("fence", "Stop the daemon and mark its store as moved to another machine, so no daemon starts on it and no client spawns one until `mj daemon unfence`. The mark travels with a copy of the database, so a copy refuses to start too until it is unfenced there. Fences only this instance's store: named instances (`--instance`) are separate stores and are not fenced")
	meta.subcommand(fenceCmd)
	fence.bind(fenceCmd, func() error {
		args.command = daemonCommandFence{args: fence}
		return run()
	})

	unfenceCmd := subcommand("unfence", "Remove the fence from this instance's store. Does not start a daemon")
	meta.subcommand(unfenceCmd)
	leaf(unfenceCmd, func() error {
		args.command = daemonCommandUnfence{}
		return run()
	})
	group(cmd, true, nil)
}

// daemonFenceArgs are the arguments of `mj daemon fence`.
type daemonFenceArgs struct {
	// to is where the store is going, for example `ssh://host`. Shown in
	// the refusal on this host.
	to string
	// note is shown with the refusal.
	note *string
}

func (args *daemonFenceArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.option("to", "Where the store is going, for example `ssh://host`. Shown in the refusal on this host", storeString(&args.to), required())
	meta.option("note", "A note shown with the refusal", storeOptional(&args.note))
	leaf(cmd, run)
}

// daemonCommand is a `mj daemon` subcommand.
//
//sumtype:decl
type daemonCommand interface{ isDaemonCommand() }

// daemonCommandEndpoint prints the local authenticated control endpoint for
// an SSH client.
type daemonCommandEndpoint struct {
	// json emits exactly one JSON object containing control credentials.
	// Required.
	json bool
	// existing fails if no daemon is running; never start one.
	existing bool
}

// daemonCommandAfk sets or shows whether the operator is away.
type daemonCommandAfk struct{ command afkCommand }

// daemonCommandStatus shows daemon PID, version, start time, and client
// count.
type daemonCommandStatus struct{}

// daemonCommandStop stops the daemon. A graceful stop leaves detached
// workers running unless `--suspend-sessions` suspends them first.
type daemonCommandStop struct{ args daemonStopArgs }

// daemonCommandRestart gracefully replaces the daemon with this Mjolnir
// build.
type daemonCommandRestart struct{}

// daemonCommandFence stops the daemon and marks its store as moved to
// another machine, so no daemon starts on it and no client spawns one until
// `mj daemon unfence`. The mark travels with a copy of the database, so a
// copy refuses to start too until it is unfenced there. Fences only this
// instance's store: named instances (`--instance`) are separate stores and
// are not fenced.
type daemonCommandFence struct{ args daemonFenceArgs }

// daemonCommandUnfence removes the fence from this instance's store. It
// does not start a daemon.
type daemonCommandUnfence struct{}

func (daemonCommandEndpoint) isDaemonCommand() {}
func (daemonCommandAfk) isDaemonCommand()      {}
func (daemonCommandStatus) isDaemonCommand()   {}
func (daemonCommandStop) isDaemonCommand()     {}
func (daemonCommandRestart) isDaemonCommand()  {}
func (daemonCommandFence) isDaemonCommand()    {}
func (daemonCommandUnfence) isDaemonCommand()  {}

// afkCommand is a `mj daemon afk` subcommand.
type afkCommand int

const (
	afkCommandOn afkCommand = iota
	afkCommandOff
	afkCommandStatus
)

// daemonStopArgs are the arguments of `mj daemon stop`.
type daemonStopArgs struct {
	// force stops an unresponsive or still-starting daemon, including
	// workers in its container, or clears an unreachable legacy container
	// record.
	force bool
	// suspendSessions suspends every active session first, saving a
	// recovery copy of each, then stops the daemon. A session that does not
	// suspend keeps the daemon running and is named.
	suspendSessions bool
	// discardUntracked discards untracked files, nested repositories,
	// untracked stashes, and `.mj/keep/` contents when suspending sessions.
	// Requires suspendSessions.
	discardUntracked bool
}

// bind declares the daemon stop options on cmd.
func (args *daemonStopArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.flag(&args.force, "force", "Stop an unresponsive or still-starting daemon, including workers in its container, or clear an unreachable legacy container record")
	meta.flag(&args.suspendSessions, "suspend_sessions", "Suspend every active session first, saving a recovery copy of each, then stop the daemon. A session that does not suspend keeps the daemon running and is named")
	meta.flag(&args.discardUntracked, "discard_untracked", "Discard untracked files, nested repositories, untracked stashes, and `.mj/keep/` contents when suspending sessions", requires("suspend_sessions"))
	leaf(cmd, run)
}

// moveArgs move a session to another target or profile.
//
// Cross-target moves keep only Git state (branches, tags, stashes, commits,
// staged and unstaged changes to tracked files, and linked worktrees inside
// the checkout) plus scratch in `$MJ_KEEP_DIR`. Untracked files are lost
// unless you `git add` them first; Git-ignored files are never kept.
//
// The group "destination" holds target, profile and cpus.
type moveArgs struct {
	// fromProfile and toProfile move every session on fromProfile that can
	// move in place without interruption to toProfile (move_profile.go).
	fromProfile, toProfile *string
	// cancel cancels a dormant Move whose lifecycle is no longer running. A
	// Move that already released dispatch finishes rather than cancelling.
	cancel bool
	subagentArgs
	// discardUntracked discards untracked files, nested repositories, and
	// untracked stashes on cross-target Move.
	discardUntracked bool
	// abortOperation allows moving without keeping in-progress Git operations.
	abortOperation bool
	// dryRun inspects what would be moved and what would be lost without
	// changing anything.
	dryRun bool
	// skipKeepPaths skips a relative path under `.mj/keep/<session-id>/`
	// during cross-target Move (repeatable `--skip`). Skipped paths are
	// deleted when a managed source is retired, or kept on a raw checkout.
	skipKeepPaths []string
	// session is the session to move. The session identity is retained by
	// the operation.
	session string
	// target is the destination target template. Omit to retain the current
	// target.
	target *string
	// profile is the destination profile. Omit to retain the current
	// profile.
	profile *string
	// cpus is the container CPU limit for the destination, with
	// --memory-gib. Omit both to keep the source size, or to take the
	// destination host's remembered size (else 4 CPUs) when the source has
	// none. Given alone, they resize the container on the target the session
	// already names. At least 1; conflicts with --clear-resources.
	cpus *uint64
	// memoryGiB is the container memory limit in GiB for the destination,
	// with --cpus (`--memory-gib GIB`). At least 1; conflicts with
	// --clear-resources.
	memoryGiB *uint64
	// queue is what to do with prompts/configuration commands already
	// queued.
	queue *moveQueue
	// yes confirms interruption and runs without an interactive prompt.
	yes bool
	// json prints exactly one structured outcome to stdout.
	json bool
	// clearResources removes inherited container sizing: use a fixed host's
	// resources, or the destination's default size for a container.
	clearResources bool
}

// bind declares the move options and the destination group on cmd.
func (args *moveArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.flag(&args.cancel, "cancel", "Cancel a dormant Move whose lifecycle is no longer running. A Move that already released dispatch finishes rather than cancelling", conflictsWith("destination"))
	meta.option("subagents", "Destination delegation policy: native, mjolnir, or none (no delegation tools, including ask_oracle). Omit to retain the session's policy, or the recorded policy when retrying a sealed Move", storeOptional(&args.subagents))
	args.subagentArgs.bind(meta)
	meta.flag(&args.discardUntracked, "discard_untracked", "Discard untracked files, nested repositories, and untracked stashes on cross-target Move")
	meta.flag(&args.abortOperation, "abort_operation", "Continue when a Git operation is in progress (merge, rebase, cherry-pick, revert, am, bisect). The operation is not kept; uncommitted changes to tracked files are")
	meta.flag(&args.dryRun, "dry_run", "Inspect what would be moved and what would be lost without changing anything")
	meta.option("skip_keep_paths", "Skip a relative path under `.mj/keep/<session-id>/` during cross-target Move (repeatable). Skipped paths are deleted when a managed source is retired, or kept on a raw checkout", appendString(&args.skipKeepPaths), withLong("skip"), multiple(), pathValue())
	meta.option("session", "Session to move. The session identity is retained by the operation", storeString(&args.session), requiredUnlessPresent("from_profile"))
	meta.option("target", "Destination target template. Omit to retain the current target", storeOptional(&args.target))
	meta.option("profile", "Destination profile. Omit to retain the current profile", storeOptional(&args.profile))
	meta.option("cpus", "Container CPU limit for the destination, with --memory-gib. Omit both to keep the source size, or to take the destination host's remembered size (else 4 CPUs) when the source has none. Given alone, they resize the container on the target the session already names", storeU64(&args.cpus, 1), requires("memory_gib"), conflictsWith("clear_resources"))
	meta.option("memory_gib", "Container memory limit in GiB for the destination, with --cpus", storeU64(&args.memoryGiB, 1), withValueName("GIB"), requires("cpus"), conflictsWith("clear_resources"))
	meta.option("queue", "What to do with prompts/configuration commands already queued", func(raw string) error {
		queue := moveQueue(raw)
		args.queue = &queue
		return nil
	}, possibleValues("discard", "start"))
	meta.flag(&args.yes, "yes", "Confirm interruption and run without an interactive prompt")
	meta.flag(&args.json, "json", "Print exactly one structured outcome to stdout")
	meta.flag(&args.clearResources, "clear_resources", "Remove inherited container sizing: use a fixed host's resources, or the destination's default size for a container")
	// All Move options except the reporting and confirmation flags above are single-session.
	var single []string
	for _, arg := range meta.args {
		switch arg.id {
		case "dry_run", "yes", "json":
		default:
			single = append(single, arg.id)
		}
	}
	meta.option("from_profile", "Move idle sessions from this profile in place", storeOptional(&args.fromProfile), requires("to_profile"), conflictsWith(single...))
	meta.option("to_profile", "Destination profile for --from-profile", storeOptional(&args.toProfile), requires("from_profile"))
	meta.group("destination", false, true, "target", "profile", "cpus")
	leaf(cmd, run)
}

// moveQueue is `mj move --queue`.
type moveQueue string

const (
	moveQueueDiscard moveQueue = "discard"
	moveQueueStart   moveQueue = "start"
)

// disposition is the resume queue disposition the choice stands for.
func (queue moveQueue) disposition() core.ResumeQueueDisposition {
	if queue == moveQueueStart {
		return core.ResumeQueueDispositionStart
	}
	return core.ResumeQueueDispositionDiscard
}

// loginArgs are the arguments of `mj login`.
type loginArgs struct {
	// daemonLocal is hidden: the login runs here, where the daemon lives.
	daemonLocal bool
	// profile is the profile to authenticate. Optional when exactly one
	// profile exists.
	profile *string
	// setupToken (Claude profiles only) mints a long-lived subscription
	// token with `claude setup-token` and stores it for every session of
	// this profile. Conflicts with method and cli.
	setupToken bool
	// method is the ACP authentication method id (`--method ID`). Sign-in
	// normally picks an interactive method itself; use this to choose one
	// when a bridge offers several.
	method *string
	// cli uses the harness command on PATH instead of the pinned ACP login.
	// Conflicts with method.
	cli bool
}

// bind declares the login options on cmd.
func (args *loginArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.flag(&args.daemonLocal, "daemon_local", "", hidden())
	meta.option("profile", "Profile to authenticate. Optional when exactly one profile exists", storeOptional(&args.profile))
	meta.flag(&args.setupToken, "setup_token", "Claude profiles only: mint a long-lived subscription token with `claude setup-token` and store it for every session of this profile", conflictsWith("method", "cli"))
	meta.option("method", "ACP authentication method id. Sign-in normally picks an interactive method itself; use this to choose one when a bridge offers several", storeOptional(&args.method), withValueName("ID"))
	meta.flag(&args.cli, "cli", "Use the harness command on PATH instead of the pinned ACP login", conflictsWith("method"))
	leaf(cmd, run)
}

// recoverArgs are the arguments of `mj recover`.
type recoverArgs struct {
	command recoverCommand
}

// bind declares the recover subcommands on cmd; run runs the parsed
// command.
func (args *recoverArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)

	var scan recoverCommandScan
	scanCmd := subcommand("scan", "List managed worker resources not present in controller state")
	meta.subcommand(scanCmd)
	scanClap := clapOf(scanCmd)
	scanClap.flag(&scan.json, "json", "Print the response as JSON instead of text")
	scanClap.flag(&scan.allInstances, "all_instances", "Also list workers created by other Mjolnir instances, or by builds that left no instance stamp")
	leaf(scanCmd, func() error {
		args.command = scan
		return run()
	})

	var adopt recoverCommandAdopt
	adoptCmd := subcommand("adopt", "Probe a managed worker and add it back to controller state")
	meta.subcommand(adoptCmd)
	adoptClap := clapOf(adoptCmd)
	adoptClap.option("session", "Session id of the worker, as `mj recover scan` lists it", storeString(&adopt.session), required())
	adoptClap.option("target", "Target the worker runs on, as `mj recover scan` lists it", storeString(&adopt.target), required())
	adoptClap.option("resource", "The container or EC2 instance of the worker, as `mj recover scan` lists it. Needed only when the session has more than one on the target", storeOptional(&adopt.resource))
	adoptClap.option("profile", "Required only for current-v1 workers created before ownership markers", storeOptional(&adopt.profile))
	adoptClap.option("bundle", "Required only for current-v1 workers created before ownership markers", storeOptional(&adopt.bundle))
	adoptClap.flag(&adopt.allInstances, "all_instances", "Allow adopting a worker another instance created, or one with no instance stamp")
	leaf(adoptCmd, func() error {
		args.command = adopt
		return run()
	})

	var destroy recoverCommandDestroy
	destroyCmd := subcommand("destroy", "Destroy an untracked managed resource after exact-ID confirmation")
	meta.subcommand(destroyCmd)
	destroyClap := clapOf(destroyCmd)
	destroyClap.option("session", "Session id of the worker, as `mj recover scan` lists it", storeString(&destroy.session), required())
	destroyClap.option("target", "Target the worker runs on, as `mj recover scan` lists it", storeString(&destroy.target), required())
	destroyClap.option("resource", "The container or EC2 instance of the worker, as `mj recover scan` lists it. Required unless the worker runs on a bare SSH host, which has neither", storeOptional(&destroy.resource))
	destroyClap.option("confirm", "The session id again, to confirm the destruction", storeString(&destroy.confirm), required())
	destroyClap.flag(&destroy.allInstances, "all_instances", "Allow destroying a worker another instance created, or one with no instance stamp")
	leaf(destroyCmd, func() error {
		args.command = destroy
		return run()
	})
	group(cmd, true, nil)
}

// recoverCommand is a `mj recover` subcommand.
//
//sumtype:decl
type recoverCommand interface{ isRecoverCommand() }

// recoverCommandScan lists managed worker resources not present in
// controller state.
type recoverCommandScan struct {
	// json prints the response as JSON instead of text.
	json bool
	// allInstances also lists workers created by other Mjolnir instances,
	// or by builds that left no instance stamp.
	allInstances bool
}

// recoverCommandAdopt probes a managed worker and adds it back to
// controller state.
type recoverCommandAdopt struct {
	// session is the session id of the worker, as `mj recover scan` lists
	// it.
	session string
	// target is the target the worker runs on, as `mj recover scan` lists
	// it.
	target string
	// resource is the container or EC2 instance of the worker, nil when the
	// session has only one on the target.
	resource *string
	// profile is required only for current-v1 workers created before
	// ownership markers.
	profile *string
	// bundle is required only for current-v1 workers created before
	// ownership markers.
	bundle *string
	// allInstances allows adopting a worker another instance created, or
	// one with no instance stamp.
	allInstances bool
}

// recoverCommandDestroy destroys an untracked managed resource after
// exact-ID confirmation.
type recoverCommandDestroy struct {
	// session is the session id of the worker, as `mj recover scan` lists
	// it.
	session string
	// target is the target the worker runs on, as `mj recover scan` lists
	// it.
	target string
	// resource is the container or EC2 instance of the worker, nil for a
	// worker on a bare SSH host, which has neither.
	resource *string
	// confirm is the session id again, to confirm the destruction.
	confirm string
	// allInstances allows destroying a worker another instance created, or
	// one with no instance stamp.
	allInstances bool
}

func (recoverCommandScan) isRecoverCommand()    {}
func (recoverCommandAdopt) isRecoverCommand()   {}
func (recoverCommandDestroy) isRecoverCommand() {}

// doctorArgs are the arguments of `mj doctor`.
type doctorArgs struct {
	// command is nil for the prerequisite checks themselves.
	command doctorCommand
	// json emits a machine-readable array of prerequisite checks.
	json bool
	// smoke runs disposable container smoke tests where supported.
	smoke bool
}

// bind declares the doctor options and subcommands on cmd.
func (args *doctorArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	bindDoctorCommand(meta, func(parsed doctorCommand) error {
		args.command = parsed
		return run()
	})
	meta.flag(&args.json, "json", "Emit a machine-readable array of prerequisite checks")
	meta.flag(&args.smoke, "smoke", "Run disposable container smoke tests where supported")
	group(cmd, false, run)
}

// setupArgs are the arguments of the hidden `mj setup`.
type setupArgs struct {
	command doctorCommand
}

// bind declares the setup subcommands on cmd.
func (args *setupArgs) bind(cmd *cobra.Command, run func() error) {
	bindDoctorCommand(clapOf(cmd), func(parsed doctorCommand) error {
		args.command = parsed
		return run()
	})
	group(cmd, true, nil)
}

// bindDoctorCommand declares DoctorCommand's subcommands on meta.
func bindDoctorCommand(meta *clapCommand, run func(doctorCommand) error) {
	var instructions doctorCommandInstructions
	instructionsCmd := subcommand("instructions", "Print coding-agent instructions for preparing a host")
	meta.subcommand(instructionsCmd)
	clapOf(instructionsCmd).option("platform", "Platform to prepare", func(raw string) error {
		instructions.platform = setupPlatform(raw)
		return nil
	}, possibleValues("linux", "macos"), required())
	leaf(instructionsCmd, func() error { return run(instructions) })
}

// doctorCommand is a `mj doctor` subcommand.
//
//sumtype:decl
type doctorCommand interface{ isDoctorCommand() }

// doctorCommandInstructions prints coding-agent instructions for preparing
// a host.
type doctorCommandInstructions struct {
	// platform is the platform to prepare. Required.
	platform setupPlatform
}

func (doctorCommandInstructions) isDoctorCommand() {}

// setupPlatform is `mj doctor instructions --platform`.
type setupPlatform string

const (
	setupPlatformLinux setupPlatform = "linux"
	setupPlatformMacos setupPlatform = "macos"
)

// daemonRunArgs are the arguments of the hidden `mj daemon-run`.
type daemonRunArgs struct {
	// launchID is the ID of the launch that started this daemon, hidden.
	launchID *string
}

// bind declares the daemon-run options on cmd.
func (args *daemonRunArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)
	meta.option("launch_id", "", storeOptional(&args.launchID), hidden())
	leaf(cmd, run)
}

// runBuildInfo reports the release channel and daemon image stamped by
// go/scripts/build.sh. Release packaging asks the built mj for them because
// -trimpath leaves -ldflags out of go version -m.
func runBuildInfo() error {
	fmt.Printf("channel=%s\nimage=%s\n", buildid.BuildChannel(), core.ReleaseContainerImage) //l10n:ignore machine-readable build identity for packaging checks
	return nil
}

// runMain is the part of Rust's main that runs once the command line is
// parsed: the daemon-wait-exit helper before anything else starts, the open file limit,
// the worker build identity, the instance environment, the daemon's working
// directory, logging and panic logging, then run; a daemon-run refused
// because another daemon owns the store exits with core's store-owned exit
// code. Main in root.go parses and calls it.
func runMain(parsed cli, hooks DaemonHooks) error {
	if waitExit, ok := parsed.command.(commandDaemonWaitExit); ok {
		return waitExitRun(waitExit.args)
	}
	if pin, ok := parsed.command.(commandMigratePin); ok {
		return runMigratePin(pin.args)
	}
	if _, ok := parsed.command.(commandBuildInfo); ok {
		return runBuildInfo()
	}
	// First, before any child: every child inherits the limit.
	core.RaiseOpenFileLimit()
	core.Install(buildid.Identity())
	// Apply before logging, daemon startup, or any path lookup: everything
	// derives its directories from the instance environment, and the daemon
	// child inherits it. This also covers `daemon-run`, which is this same
	// binary, so a per-instance daemon validates its own environment on boot.
	if receive, ok := parsed.command.(commandMigrateReceive); ok {
		if err := applyMigrateReceiveEnv(receive.args, parsed.instance); err != nil {
			return err
		}
		return runMigrateReceive(receive.args)
	}
	if err := core.ApplyInstanceFlag(parsed.instance); err != nil {
		return err
	}
	if parsed.instance != nil {
		configureLanguage()
	}
	// A removed command's replacement must name the instance selected above.
	if notice, ok := replacementNotice(parsed.command); ok {
		fmt.Fprintf(os.Stderr, "%s %s\n", l10n.T("error:"), notice)
		return &exitStatus{code: 2}
	}
	// A trace reads existing diagnostics without creating or pruning logs.
	if _, ok := parsed.command.(commandTrace); ok {
		return runLoggingPanics(parsed, nil, hooks)
	}
	if parsed.command == nil && !stdinAndStdoutAreTerminals() {
		printNoninteractiveWelcome()
		return nil
	}
	// Resolve the home before any screen is drawn; later calls read the
	// remembered answer (core.UserHome).
	core.UserHome()
	_, daemonRun := parsed.command.(commandDaemonRun)
	if daemonRun {
		// Set this before starting work: the launcher's session checkout can
		// be removed while the daemon is still running.
		home, ok := core.UserHome()
		if !ok {
			return errors.New("locate the background process's home directory") //l10n:ignore the daemon process speaks English and reports to its log
		}
		if err := os.Chdir(home); err != nil {
			return fmt.Errorf("set background working directory to %s: %w", home, err) //l10n:ignore the daemon process speaks English and reports to its log
		}
	}
	// A dry run of `mj migrate` starts no controller log.
	var log *client.ControllerLog
	if migrate, ok := parsed.command.(commandMigrate); !ok || !migrate.args.dryRun {
		var err error
		kind := processKindOf(parsed.command)
		log, err = client.StartControllerLog(commandName(parsed.command), kind)
		if err != nil {
			return err
		}
		if kind == client.ProcessKindCli || kind == client.ProcessKindTui {
			client.StartCrashCapture(kind)
		}
	}
	var logFile *string
	if log != nil {
		if name, ok := log.FileName(); ok {
			logFile = &name
		}
	}
	result := runLoggingPanics(parsed, logFile, hooks)
	if result != nil {
		var exit *exitStatus
		if !errors.As(result, &exit) {
			if daemonRun {
				slog.Error("Mjolnir exited with an error", "error", result.Error())
			} else {
				slog.Info("Mjolnir exited with an error", "error", result.Error())
			}
		}
	} else {
		slog.Info("Mjolnir stopped")
	}
	// Only a normal return reaches here; a panic keeps its crash file.
	client.FinishCrashCapture()
	if log != nil {
		// A forced exit waits for this flush too. The flush is bounded, the
		// terminal has been restored by now, and the lines being flushed are
		// the record of what the exit abandoned.
		log.Close()
	}
	var owned *controller.StoreAlreadyOwnedError
	if daemonRun && result != nil && errors.As(result, &owned) {
		_, _ = io.WriteString(os.Stderr, core.MainErrorReport(result))
		return &exitStatus{code: int(core.StoreOwnedExitCode)}
	}
	var superseded core.SupersededDaemonLaunch
	if daemonRun && result != nil && errors.As(result, &superseded) {
		_, _ = io.WriteString(os.Stderr, core.MainErrorReport(result))
		return &exitStatus{code: int(core.SupersededLaunchExitCode)}
	}
	return result
}

// runLoggingPanics is run with a panic's report sent to the log, as Rust's
// panic hook does, before the panic goes on.
func runLoggingPanics(parsed cli, logFile *string, hooks DaemonHooks) error {
	defer func() {
		if recovered := recover(); recovered != nil {
			logPanic(recovered)
			panic(recovered)
		}
	}()
	return run(parsed, logFile, hooks)
}

// run runs the parsed command and the bounded shutdown that follows.
func run(parsed cli, logFile *string, hooks DaemonHooks) error {
	runtime := core.CurrentRuntime()
	ctx := context.Background()
	_, daemon := parsed.command.(commandDaemonRun)
	var updateNotice controller.StartupUpdateNotice
	if opensWorkspaceDashboard(parsed.command) {
		// Interactive dashboard startup is the one place an update may be
		// checked, prompted for, and applied on every launch. The whole flow
		// finishes before daemon startup and the TUI takes over the terminal;
		// a successful upgrade never returns because the process re-execs. A
		// failure is reported inside the dashboard, which starts regardless.
		updateNotice = controller.StartupUpdateOutcomeDashboardNotice(controller.CheckPromptAndApply(ctx))
	}
	exit, result := runCommandExit(ctx, parsed.command, parsed.workspace, updateNotice, parsed.noSplash, logFile, hooks)
	runtimeShutdownStarted := time.Now()
	// A dashboard that detached, was interrupted, or hands the terminal to an
	// upgraded executable has already drained durable mutations and restored
	// its terminal.
	var detached *string
	finishedDashboard := false
	if result == nil {
		switch exit := exit.(type) {
		case dashboardExitDetached:
			notice := detachNotice(exit.sessions)
			detached = &notice
			finishedDashboard = true
		case dashboardExitInterrupted, dashboardExitRestart:
			finishedDashboard = true
		default:
		}
	}
	var forced *forcedExit
	switch {
	case errors.As(result, &forced):
		// What still runs is what the person refused to wait for.
	case daemon:
		shutdownDaemonRuntime(runtime)
	case finishedDashboard:
		// Do not let disposable blocking reads delay process exit.
		shutdownDashboardRuntime(runtime)
		if detached != nil {
			printReportLine(*detached)
		}
	default:
		core.Shutdown(runtime, core.BlockingWorkAwait{}, runtimeShutdownGrace)
	}
	logQuitTimings(runtimeShutdownStarted)
	if result != nil {
		return result
	}
	if restart, ok := exit.(dashboardExitRestart); ok {
		return restart.resume.restart(restart.target)
	}
	return nil
}

// detachNotice is what a detaching terminal says it leaves behind: the
// daemon, how many sessions it is still running, and the command that stops
// them all. run prints it once the dashboard returns dashboardExitDetached.
func detachNotice(sessions detachedSessions) string {
	stopAll := l10n.F("`%s` suspends every session and stops the daemon.", core.MjCommand("daemon stop --suspend-sessions"))
	switch sessions := sessions.(type) {
	case detachedSessionsKnown:
		if sessions.count == 0 {
			return l10n.F(
				"The Mjolnir daemon is still running with no active sessions. `%s` stops it.",
				core.MjCommand("daemon stop"))
		}
		return l10n.Count(sessions.count,
			"The Mjolnir daemon is still running, and %d active session keeps working; Mjolnir reattaches to them on your next invocation.",
			"The Mjolnir daemon is still running, and %d active sessions keep working; Mjolnir reattaches to them on your next invocation.",
			sessions.count) + "\n" + stopAll
	case detachedSessionsDaemonNotRunning:
		return l10n.F(
			"The Mjolnir daemon is not running. Sessions whose workers are still running keep working; `%s` suspends them.",
			core.MjCommand("daemon stop --suspend-sessions"))
	case nil, detachedSessionsUnknown:
		return l10n.T("Active sessions keep working; Mjolnir reattaches to them on your next invocation.") + "\n" + stopAll
	}
	panic(fmt.Sprintf("unclassified detached sessions %T", sessions))
}

// listedSession is a session as a stop or detach message names it.
type listedSession struct {
	title     string
	lifecycle sessionruntime.ViewerLifecycleCategory
}

// sessionRoots is every session that suspending stands for itself, in every
// workspace, read from the runtime feed the dashboard itself follows: each
// session but a sub-agent whose parent is active, since suspending the
// parent stops it. A sub-agent left behind by a parent that is not is its
// own root, as a workspace close counts it. The loopback API works even
// when the web viewer is disabled.
func sessionRoots(ctx context.Context, daemon *client.DaemonClient) (map[string]listedSession, error) {
	frame, err := daemon.RuntimeChanges(ctx, nil, false)
	if err != nil {
		return nil, err
	}
	if frame.Kind != wiretypes.RuntimeFrameSnapshot || frame.Projection == nil {
		return nil, errors.New("the daemon answered a request for its sessions without a snapshot") //l10n:ignore the daemon broke the protocol; no person is meant to read this
	}
	return sessionRootsFromProjection(&frame.Projection.Records, &frame.Projection.Subagents), nil
}

// sessionRootsFromProjection is sessionRoots for one projection.
func sessionRootsFromProjection(
	records *core.SnapshotMap[string, core.SessionRecord],
	subagents *core.SnapshotMap[string, core.SubagentMetadata],
) map[string]listedSession {
	active := func(id string) bool {
		record, ok := records.Get(id)
		return ok && sessionruntime.ViewerLifecycleCategoryOf(record.State).IsDashboardVisible()
	}
	roots := map[string]listedSession{}
	for record := range records.Values() {
		if child, ok := subagents.Get(record.ID); ok && active(child.ParentSessionID) {
			continue
		}
		roots[record.ID] = listedSession{
			title:     record.ListedTitle(),
			lifecycle: sessionruntime.ViewerLifecycleCategoryOf(record.State),
		}
	}
	return roots
}

// activeSessions is the roots the daemon still holds on its dashboard: the
// same lifecycle category the web API and the dashboard call active.
func activeSessions(ctx context.Context, daemon *client.DaemonClient) (map[string]listedSession, error) {
	sessions, err := sessionRoots(ctx, daemon)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(sessions, func(_ string, session listedSession) bool {
		return !session.lifecycle.IsDashboardVisible()
	})
	return sessions, nil
}

// awaitStoppingSession waits for a session that is already suspending, or
// being destroyed, to leave the dashboard, and says how it ended. The daemon
// owns that operation and decides when it ends; this only reads its outcome.
func awaitStoppingSession(ctx context.Context, sessionID string) (l10n.Text, error) {
	daemon, err := client.ConnectExisting(ctx)
	if err != nil {
		return "", err
	}
	defer daemon.Close()
	for {
		roots, err := sessionRoots(ctx, daemon)
		if err != nil {
			return "", err
		}
		session, ok := roots[sessionID]
		switch {
		case ok && session.lifecycle.IsDashboardVisible():
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		case ok && session.lifecycle == sessionruntime.ViewerLifecycleCategorySuspended:
			return "Suspended %s.", nil
		// Only a destroy removes a session's record.
		case !ok:
			return "Destroyed %s.", nil
		default:
			return "", l10n.Errorf("it failed to stop; `%s` says why", core.MjCommand("sessions --session "+sessionID))
		}
	}
}

// suspendAllSessions suspends every active session, together, and returns
// once each one has stopped, as `mj daemon stop --suspend-sessions` does
// before it stops the daemon. Suspending a parent stops its sub-agents. A
// session already suspending or being destroyed is waited for, not
// suspended again. Fails, naming each session, when any of them did not
// stop; those that did stay stopped, so running the command again picks up
// only what is left. The sessions are those active when it is asked: one
// another client starts meanwhile is not among them. Returns how many
// sessions it stopped.
func suspendAllSessions(ctx context.Context, discardUntracked bool) (int, error) {
	// Workers outlive a stopped daemon, so this starts one when none is
	// running: only a daemon can suspend them.
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return 0, err
	}
	sessions, err := activeSessions(ctx, daemon)
	daemon.Close()
	if err != nil {
		return 0, err
	}
	count := len(sessions)
	if count == 0 {
		return 0, nil
	}
	fmt.Println(l10n.Count(count, "Suspending %d active session…", "Suspending %d active sessions…", count))
	type finished struct {
		name string
		// outcome is the sentence that names the session once it has stopped.
		outcome l10n.Text
		err     error
	}
	results := make(chan finished, count)
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		session := sessions[id]
		name := fmt.Sprintf("%s (%s)", id, session.title)
		// A suspension answers when it has ended, which takes as long as its
		// recovery copy, so each one has its own connection.
		go func() {
			defer func() {
				if recovered := async.CapturePanic(recover()); recovered != nil {
					slog.Error("suspension task panicked", "session_id", id, "panic", recovered.Error(), "stack", recovered.Stack)
					results <- finished{name: name, err: l10n.Errorf("a suspension task failed: %s", core.PanicMessage(recovered))}
				}
			}()
			if session.lifecycle == sessionruntime.ViewerLifecycleCategorySuspending {
				outcome, err := awaitStoppingSession(ctx, id)
				results <- finished{name: name, outcome: outcome, err: err}
				return
			}
			err := func() error {
				existing, err := client.ConnectExisting(ctx)
				if err != nil {
					return err
				}
				defer existing.Close()
				consent := core.SuspendConsent{}
				if discardUntracked {
					consent.DiscardUntracked = true
				}
				return existing.SuspendSessionWithConsent(ctx, id, consent)
			}()
			results <- finished{name: name, outcome: "Suspended %s.", err: err}
		}()
	}
	var failures []string
	for range count {
		result := <-results
		if result.err != nil {
			failures = append(failures, fmt.Sprintf("%s: %s", result.name, result.err))
			continue
		}
		printReportLine(l10n.F(result.outcome, result.name))
	}
	if len(failures) == 0 {
		return count, nil
	}
	return 0, errors.New(l10n.Count(len(failures),
		"the Mjolnir daemon was left running; %d session did not stop:\n  %s",
		"the Mjolnir daemon was left running; %d sessions did not stop:\n  %s",
		len(failures), strings.Join(failures, "\n  ")))
}

// logPanic sends a panic's report to the log rather than to a detached
// standard error, which may itself be full (Rust's install_panic_logging).
// Go has no process-wide panic hook; runLoggingPanics calls this for the
// command's own goroutine before the panic goes on.
func logPanic(recovered any) {
	client.PanicLog("Mjolnir panicked: " + core.PanicReport(recovered))
}

// processKindOf classifies a command for log retention: the persistent
// daemon and any terminal-owning interactive surface each get their own
// retained window so short CLI invocations never push a long-running
// process's log out of it. (Rust's process_kind; the client package's type
// takes the name ProcessKind.)
func processKindOf(parsed command) client.ProcessKind {
	switch parsed := parsed.(type) {
	case commandDaemonRun:
		return client.ProcessKindDaemon
	case nil, commandGo, commandSimple:
		return client.ProcessKindTui
	case commandWorkspaces:
		if parsed.args.command == nil {
			return client.ProcessKindTui
		}
	default:
	}
	return client.ProcessKindCli
}

// commandName is the command's name as logging records it.
func commandName(parsed command) string {
	switch parsed.(type) {
	case nil:
		return "dashboard"
	case commandImage:
		return "image"
	case commandGo:
		return "go"
	case commandSimple:
		return "simple"
	case commandApp:
		return "app"
	case commandUpdate:
		return "update"
	case commandWorkspaces:
		return "workspaces"
	case commandDaemon:
		return "daemon"
	case commandDaemonRun:
		return "daemon-run"
	case commandDaemonWaitExit:
		return "daemon-wait-exit"
	case commandBuildInfo:
		return "build-info"
	case commandMigrate:
		return "migrate"
	case commandMigrateReceive:
		return "migrate-receive"
	case commandMigratePin:
		return "migrate-pin"
	case commandAcp:
		return "acp"
	case commandDoctor:
		return "doctor"
	case commandEc2:
		return "ec2"
	case commandSetup:
		return "setup"
	case commandImport:
		return "import"
	case commandRecover:
		return "recover"
	case commandCheckpoint:
		return "checkpoint"
	case commandMove:
		return "move"
	case commandUpgradeContainer:
		return "upgrade-container"
	case commandMoveSources:
		return "move-sources"
	case commandLogin:
		return "login"
	case commandNew:
		return "new"
	case commandCancelNew:
		return "cancel-new"
	case commandPrompt:
		return "prompt"
	case commandClearQueue:
		return "clear-queue"
	case commandEvent:
		return "event"
	case commandMessage:
		return "message"
	case commandWait:
		return "wait"
	case commandTranscript:
		return "transcript"
	case commandTrace:
		return "trace"
	case commandHistory:
		return "history"
	case commandUsage:
		return "usage"
	case commandEvents:
		return "events"
	case commandPutFile:
		return "put-file"
	case commandFetch:
		return "fetch"
	case commandElicitations:
		return "elicitations"
	case commandRespond:
		return "respond"
	case commandDiff:
		return "diff"
	case commandExport:
		return "export"
	case commandSessions:
		return "sessions"
	case commandSuspend:
		return "suspend"
	case commandRestart:
		return "restart"
	case commandPurgeUntracked:
		return "purge-untracked"
	case commandDestroy:
		return "destroy"
	case commandNotices:
		return "notices"
	case commandResume:
		return "resume"
	case commandInterruptTurn:
		return "interrupt-turn"
	case commandReview:
		return "review"
	case commandStopTask:
		return "stop-task"
	case commandApiInfo:
		return "api-info"
	case commandApiToken:
		return "api-token"
	case commandGithubToken:
		return "github-token"
	case commandUi:
		return "ui"
	case commandModels:
		return "models"
	case commandQuota:
		return "quota"
	case commandHosts:
		return "hosts"
	case commandSetConfig:
		return "set-config"
	case commandMcp:
		return "mcp"
	case commandClose:
		return "close"
	case commandCancelTurn:
		return "cancel-turn"
	}
	panic(fmt.Sprintf("commandName: unknown command %T", parsed))
}

// runtimeShutdownGrace is how long runtime shutdown waits for blocking work
// that is awaiting runtime work through core.BlockOn.
const runtimeShutdownGrace = 5 * time.Second

// daemonBlockingGrace is how long the daemon's exit waits for guarded
// blocking awaits, and then for the rest of the blocking work.
//
// By the time the runtime shuts down, the daemon's epilogue has stopped
// every task it owns and the database writer has committed every accepted
// write. What still runs is work no owner waits for, such as the blocking
// half of a task the epilogue aborted. Waiting for it without a bound kept
// the old daemon alive, and the next one waiting, for seconds after its
// epilogue had finished.
const daemonBlockingGrace = 1 * time.Second

// shutdownDaemonRuntime is the daemon's runtime shutdown: bounded, and it
// names what it leaves behind.
func shutdownDaemonRuntime(runtime *core.Runtime) {
	started := time.Now()
	report := core.Shutdown(runtime, core.BlockingWorkAwaitFor{Limit: daemonBlockingGrace}, daemonBlockingGrace)
	if report != (core.ShutdownReport{}) {
		// Subprocesses and SSH admissions register their waits by name;
		// other blocking work has no name, so the counts stand for it.
		snapshots, _ := core.ActiveBlockingOperations()
		operations := make([]string, 0, len(snapshots))
		for _, operation := range snapshots {
			operations = append(operations, fmt.Sprintf("%s (%s, %d ms)", operation.Purpose, operation.Program, operation.ElapsedMs))
		}
		slog.Warn("the daemon exited leaving blocking work that no owner waits for",
			"awaits_left", report.AwaitsLeft, "blocking_left", report.BlockingLeft, "operations", operations)
	}
	if took := time.Since(started); took >= 250*time.Millisecond {
		slog.Info("daemon runtime shutdown finished", "duration_ms", took.Milliseconds())
	}
}

// shutdownDashboardRuntime abandons the dashboard's disposable blocking
// reads, which must not delay process exit.
func shutdownDashboardRuntime(runtime *core.Runtime) {
	core.Shutdown(runtime, core.BlockingWorkAbandon{}, runtimeShutdownGrace)
}

// stdinAndStdoutAreTerminals is Rust's IsTerminal check on both.
func stdinAndStdoutAreTerminals() bool {
	return term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd())
}

// runCommand runs one parsed command that does not open the dashboard; the
// ones that do (the dashboard, `go`, `simple` and the workspace manager) are
// runCommandExit's, which runs the rest through this.
func runCommand(ctx context.Context, parsed command, requestedWorkspace *string, noSplash bool, logFile *string, hooks DaemonHooks) error {
	switch parsed := parsed.(type) {
	case commandWorkspaces:
		switch command := parsed.args.command.(type) {
		case workspacesCommandList:
			return workspacesList(ctx, command.args)
		case workspacesCommandCreate:
			return workspacesCreate(ctx, command.args)
		case workspacesCommandExport:
			return workspacesExport(ctx, command.args, requestedWorkspace)
		}
	// The dashboard commands run through runCommandExit, which Rust's
	// run_command folds into this match.
	case commandGo, commandSimple:
	case commandDaemon:
		return runDaemonCommand(ctx, parsed.args)
	case commandDaemonRun:
		return runDaemonRun(ctx, parsed.args, logFile, hooks)
	case commandDaemonWaitExit, commandMigrateReceive, commandMigratePin, commandBuildInfo:
		panic("internal command runs before anything else starts")
	case commandMigrate:
		return runMigrate(ctx, parsed.args)
	case commandAcp:
		workspace := parsed.args.workspace.or(requestedWorkspace)
		if workspace == nil {
			return workspaceRequired(ctx, "mj acp")
		}
		// A running daemon's list, or the store's when none runs, as for
		// `mj new`: an unknown name is refused before anything is served
		// and without starting a daemon (launch finding R6-2).
		if err := refuseUnknownWorkspace(ctx, *workspace); err != nil {
			return err
		}
		return acpServe(ctx, parsed.args, workspace)
	case commandEc2:
		forwarded, err := runWhereDaemonLives(ctx, daemonForwardedArgs(), false)
		if err != nil || forwarded {
			return err
		}
		return runEc2(ctx, parsed.args)
	case commandDoctor:
		if parsed.args.command != nil {
			return printSetupInstructions(parsed.args.command)
		}
		forwarded, err := runWhereDaemonLives(ctx, daemonForwardedArgs(), false)
		if err != nil || forwarded {
			return err
		}
		return doctor(ctx, parsed.args)
	case commandSetup:
		return printSetupInstructions(parsed.args.command)
	case commandApp:
		return runApp(ctx, parsed.args)
	case commandUpdate:
		return runUpdate(ctx, parsed.args)
	case commandImport:
		if parsed.args.historyOnly {
			_, err := actionHTTPRequest(ctx, ConnectOrStart, func(api *client.HttpDaemonClient) (struct{}, error) {
				return unit(indexNativeHistory(ctx, api))
			})
			return err
		}
		workspaceID, err := resolveStoreWorkspace(ctx, parsed.args.workspace().or(requestedWorkspace))
		if err != nil {
			return err
		}
		imported, err := core.SpawnBlocking(func() error {
			return importCommand(parsed.args, workspaceID)
		}).Join(ctx)
		if err != nil {
			return l10n.Errorf("import task panicked: %w", err)
		}
		return imported
	case commandRecover:
		return runRecover(ctx, parsed.args)
	case commandUpgradeContainer:
		return upgradeContainer(ctx, parsed)
	case commandMove:
		return moveSession(ctx, parsed.args)
	case commandMoveSources:
		if parsed.cleanup != nil && !parsed.yes {
			return l10n.Errorf("Inspect with %s, then pass --cleanup OPERATION --yes to delete that source and its excluded files", core.MjCommand("move-sources --session "+parsed.session))
		}
		daemon, err := ConnectOrStart(ctx)
		if err != nil {
			return err
		}
		defer daemon.Close()
		var warnings *sessionWarnings
		if parsed.cleanup != nil {
			warnings = newSessionWarnings(ctx)
			defer warnings.close()
		}
		sources, err := daemon.MoveSources(ctx, parsed.session, parsed.cleanup)
		if warnings != nil {
			warnings.report(ctx, parsed.session)
		}
		if err != nil {
			return err
		}
		encoded, err := core.SerdeJSONPretty(sources)
		if err != nil {
			return err
		}
		fmt.Println(string(encoded))
		return nil
	case commandLogin:
		forwarded := []string{"login"}
		if parsed.args.profile != nil {
			forwarded = append(forwarded, "--profile", *parsed.args.profile)
		}
		if parsed.args.setupToken {
			forwarded = append(forwarded, "--setup-token")
		}
		if parsed.args.method != nil {
			forwarded = append(forwarded, "--method", *parsed.args.method)
		}
		if parsed.args.cli {
			forwarded = append(forwarded, "--cli")
		}
		if !parsed.args.daemonLocal {
			ran, err := runWhereDaemonLives(ctx, forwarded, true)
			if err != nil || ran {
				return err
			}
		}
		return login(ctx, parsed.args)
	case commandImage:
		return runImage(ctx, parsed.args)
	case commandNew:
		return newSession(ctx, parsed.args, parsed.args.workspace.or(requestedWorkspace))
	case commandCancelNew:
		return cancelNew(ctx, parsed)
	case commandPrompt:
		return prompt(ctx, parsed.args)
	case commandClearQueue:
		return clearQueue(ctx, parsed.args)
	case commandEvent:
		return event(ctx, parsed.args)
	case commandMessage:
		return message(ctx, parsed.args)
	case commandWait:
		return wait(ctx, parsed.args)
	case commandPutFile:
		return putFile(ctx, parsed.args)
	case commandFetch:
		return fetch(ctx, parsed.args)
	case commandElicitations:
		return elicitations(ctx, parsed.args)
	case commandRespond:
		return respond(ctx, parsed.args)
	case commandEvents:
		return events(ctx, parsed.args, parsed.args.workspace.or(requestedWorkspace))
	case commandHistory:
		return history(ctx, parsed.args)
	case commandUsage:
		return usage(ctx, parsed.args, requestedWorkspace)
	case commandTranscript:
		return transcript(ctx, parsed.args)
	case commandTrace:
		return trace(parsed.args.session, parsed.args.json)
	case commandDiff:
		return diff(ctx, parsed.args)
	case commandExport:
		return export(ctx, parsed.args)
	case commandSessions:
		return sessions(ctx, parsed.args, parsed.args.workspace.or(requestedWorkspace))
	case commandSuspend:
		return suspend(ctx, parsed.args)
	case commandRestart:
		return restartSession(ctx, parsed.args)
	case commandPurgeUntracked:
		return purgeUntracked(ctx, parsed.args)
	case commandDestroy:
		return destroy(ctx, parsed.args)
	case commandNotices:
		return notices(ctx, parsed.args)
	case commandResume:
		args := parsed.args
		args.workspace.name = args.workspace.or(requestedWorkspace)
		return resume(ctx, args)
	case commandInterruptTurn:
		return interruptTurn(ctx, parsed.args)
	case commandReview:
		return review(ctx, parsed.args)
	case commandStopTask:
		return stopTask(ctx, parsed.args)
	case commandUi:
		return ui(ctx, parsed.args)
	case commandModels:
		return models(ctx, parsed.args)
	case commandQuota:
		return quota(ctx, parsed.args)
	case commandHosts:
		return hosts(ctx, parsed.args)
	case commandSetConfig:
		return setConfig(ctx, parsed.args)
	case commandMcp:
		return mcpRun(parsed.args)
	case commandApiToken:
		return apiToken(ctx)
	case commandApiInfo:
		return apiInfo(ctx, parsed.args)
	case commandGithubToken:
		return githubToken(ctx, parsed.args)
	// Answered in runMain before anything starts.
	case commandClose, commandCancelTurn, commandCheckpoint:
		notice, _ := replacementNotice(parsed)
		return errors.New(notice)
	}
	panic(fmt.Sprintf("runCommand: unknown command %T", parsed))
}

// upgradeContainer runs `mj upgrade-container`: it previews the container
// upgrade and queues it once the person acknowledges the writable-layer
// loss, or cancels a pending one.
func upgradeContainer(ctx context.Context, parsed commandUpgradeContainer) error {
	connected, err := ConnectOrStart(ctx)
	if err != nil {
		return err
	}
	daemon, err := connected.HTTP(ctx)
	connected.Close()
	if err != nil {
		return err
	}
	if parsed.cancel {
		if err := daemon.CancelContainerUpgrade(ctx, parsed.session); err != nil {
			return err
		}
		fmt.Println(l10n.T("cancelled pending container upgrade"))
		return nil
	}
	preview, err := daemon.PreviewContainerUpgrade(ctx, parsed.session)
	if err != nil {
		return err
	}
	targetID := l10n.T("not cached")
	if preview.TargetImageID != nil {
		targetID = *preview.TargetImageID
	}
	printReportLine(l10n.F("Current image: %s (%s)", preview.CurrentImage, preview.CurrentImageID))
	printReportLine(l10n.F("Target image: %s (%s)", preview.TargetImage, targetID))
	fmt.Println(core.ContainerUpgradeWarning) //l10n:ignore the daemon words its warnings and sends them in English (Milestone 6)
	if !parsed.acknowledgeWritableLayerLoss {
		fmt.Println(l10n.T("Review this preview, then pass --acknowledge-writable-layer-loss to queue the upgrade."))
		return nil
	}
	if err := daemon.UpgradeContainer(ctx, &core.ContainerUpgradeRequest{Selection: preview, AcknowledgeWritableLayerLoss: true}); err != nil {
		return err
	}
	fmt.Println(l10n.T("container upgrade pending; accepted work will finish first"))
	return nil
}

// moveFailure is the failed outcome of a move that has no preparation yet.
func moveFailure(args *moveArgs, message string) core.MoveOutcome {
	outcome := core.MoveOutcome{
		SessionID: args.session,
		Outcome:   "failed",
		Error:     &message,
	}
	if args.profile != nil {
		outcome.ProfileID = *args.profile
	}
	if args.target != nil {
		outcome.TargetTemplateID = *args.target
	}
	return outcome
}

func (args moveArgs) inheritWorkerChoices() bool {
	return args.subagents == nil && args.subagentStraightforward == nil && args.subagentSubtle == nil &&
		(args.subagentOracle != nil || args.orchestrators)
}

// moveSession runs the daemon-owned move operation from the one-shot CLI.
//
// Preparation is deliberately a separate request: it lets unattended
// callers prove that a queue choice is explicit and lets interactive
// callers show the interruption warning before the source is stopped. Once
// admitted, a lost CLI connection does not cancel the daemon operation; only
// an explicit Ctrl-C does.
func moveSession(ctx context.Context, args moveArgs) error {
	if args.json {
		// The outcome a program reads carries the text of the errors.
		speakEnglish()
	}
	if args.fromProfile != nil {
		return moveProfileSessions(ctx, args)
	}
	if args.cancel {
		daemon, err := ConnectOrStart(ctx)
		if err != nil {
			return l10n.Errorf("connect to move daemon: %w", err)
		}
		defer daemon.Close()
		if err := daemon.CancelMove(ctx, args.session, nil); err != nil {
			return err
		}
		if args.json {
			encoded, err := jsonvalue.Marshal(jsonvalue.Object{
				{Key: "session_id", Value: args.session},
				{Key: "outcome", Value: "cancel-requested"},
			})
			if err != nil {
				return err
			}
			fmt.Println(string(encoded))
		} else {
			printReportLine(l10n.F("Move cancellation requested for %s. If its dispatch release was already committed, the Move is finishing rather than cancelling.", args.session))
		}
		return nil
	}
	if args.target == nil && args.profile == nil && args.cpus == nil {
		return l10n.Errorf("name a destination with --target, --profile, or --cpus/--memory-gib; or pass --cancel to cancel a dormant Move")
	}
	subagents, oracleChoice, err := args.subagentArgs.parse()
	if err != nil {
		return err
	}
	if !args.yes && !args.dryRun && !stdinAndStdoutAreTerminals() {
		err := l10n.Errorf("non-interactive moves require --yes")
		if args.json {
			outcome := moveFailure(&args, err.Error())
			if printErr := printMoveJSON(&outcome); printErr != nil {
				return printErr
			}
		}
		return err
	}
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		if args.json {
			outcome := moveFailure(&args, err.Error())
			if printErr := printMoveJSON(&outcome); printErr != nil {
				return printErr
			}
		}
		return l10n.Errorf("connect to move daemon: %w", err)
	}
	defer daemon.Close()
	var resourceAllocation core.SessionResourceAllocation
	if args.cpus != nil && args.memoryGiB != nil {
		if *args.memoryGiB > (1<<64-1)>>30 {
			err := l10n.Errorf("--memory-gib is too large")
			if args.json {
				outcome := moveFailure(&args, err.Error())
				if printErr := printMoveJSON(&outcome); printErr != nil {
					return printErr
				}
			}
			return err
		}
		resourceAllocation = core.SessionResourceAllocationContainer{Cpus: *args.cpus, MemoryBytes: *args.memoryGiB << 30}
	}
	sizedByFlags := resourceAllocation != nil
	selection := core.MoveSelection{
		Subagents:            subagents,
		OracleChoice:         oracleChoice,
		InheritWorkerChoices: args.inheritWorkerChoices(),
		Consent: core.SuspendConsent{
			WithoutCheckpoint:   false,
			ConfirmNoCheckpoint: false,
			HistoryOnly:         false,
		},
		SkipKeepPaths:           slices.Clone(args.skipKeepPaths),
		SessionID:               args.session,
		ProfileID:               args.profile,
		TargetTemplateID:        args.target,
		ResourceAllocation:      resourceAllocation,
		ClearResourceAllocation: args.clearResources,
	}
	if args.discardUntracked {
		selection.Consent.DiscardUntracked = true
	}
	if args.abortOperation {
		selection.Consent.AbortOperations = true
	}
	prepare := func(consent core.SuspendConsent) (core.MovePreparation, error) {
		selection.Consent = consent
		api, err := daemon.HTTP(ctx)
		if err != nil {
			return core.MovePreparation{}, err
		}
		return api.PrepareMoveSession(ctx, selection)
	}
	prepareFailed := func(err error) error {
		if args.json {
			outcome := moveFailure(&args, err.Error())
			if printErr := printMoveJSON(&outcome); printErr != nil {
				return printErr
			}
		}
		return l10n.Errorf("prepare move: %w", withClearResourcesHint(err, sizedByFlags))
	}
	preparation, err := prepare(selection.Consent)
	if err != nil {
		return prepareFailed(err)
	}
	// The daemon resolved a unique prefix; name the session by its full id
	// from here on, so a later prompt, cancel or report reaches it.
	args.session = preparation.Selection.SessionID
	selection.SessionID = args.session
	if hint, ok := preparation.RecoveryHint(); ok {
		if args.json {
			outcome := moveErrorOutcome(&preparation, hint)
			if printErr := printMoveJSON(&outcome); printErr != nil {
				return printErr
			}
		}
		return errors.New(hint)
	}
	if preparation.ContainerResize && args.queue != nil {
		fmt.Fprintln(os.Stderr, l10n.T("Resizing ignores --queue and leaves queued work unchanged."))
	}
	if args.dryRun {
		if args.json {
			encoded, err := core.SerdeJSONPretty(preparation)
			if err != nil {
				return err
			}
			fmt.Println(string(encoded))
		} else {
			fmt.Print(formatMoveDryRun(&preparation, readWorkingSubagents(ctx, daemon, &preparation)))
		}
		return nil
	}
	if preparation.ContainerResize {
		fmt.Fprint(os.Stderr, formatContainerResize(&preparation))
		var outcome core.MoveOutcome
		if !args.yes {
			confirmed, promptErr := confirmMovePrompt(ctx)
			if promptErr != nil {
				return promptErr
			}
			if !confirmed {
				err = l10n.Errorf("operation cancelled")
			}
		}
		if err == nil {
			api, connectErr := daemon.HTTP(ctx)
			if connectErr != nil {
				return connectErr
			}
			outcome, err = api.MoveSession(ctx, core.MoveSessionRequest{Preparation: preparation})
			if err != nil && !client.IsConfirmedRefusal(err) {
				// A lost reply leaves acceptance unknown.
				return withDaemonHandoffMoveHint(err)
			}
		}
		if args.json {
			if err != nil {
				outcome = moveErrorOutcome(&preparation, err.Error())
			}
			if printErr := printMoveJSON(&outcome); printErr != nil {
				return printErr
			}
		}
		if err != nil {
			return err
		}
		notice, err := resizeNotice(outcome, preparation.Selection.SessionID)
		if err == nil && !args.json {
			fmt.Fprintln(os.Stderr, core.VisibleReport(notice))
		}
		return err
	}
	if preview := preparation.ContainerUpgrade; preview != nil {
		if args.queue != nil {
			return l10n.Errorf("Container settings replacement waits for accepted work. Omit --queue or clear the queue before confirming.")
		}
		if args.yes {
			fmt.Fprintln(os.Stderr, core.VisibleReport(preview.Warning))
		} else {
			confirmed, err := promptMoveConfirmation(ctx, &preparation, nil)
			if err != nil {
				return err
			}
			if !confirmed {
				return l10n.Errorf("container settings replacement cancelled")
			}
		}
		api, err := daemon.HTTP(ctx)
		if err != nil {
			return err
		}
		if err := api.UpgradeContainer(ctx, &core.ContainerUpgradeRequest{Selection: *preview, AcknowledgeWritableLayerLoss: true}); err != nil {
			return err
		}
		if args.json {
			outcome := moveErrorOutcome(&preparation, "")
			outcome.Outcome = "container-upgrade-pending"
			outcome.Error = nil
			outcome.Recovery = nil
			return printMoveJSON(&outcome)
		}
		fmt.Fprintln(os.Stderr, l10n.T("Container settings replacement pending; accepted work will finish first."))
		return nil
	}
	var ask func(string) (bool, error)
	if !args.yes {
		ask = func(question string) (bool, error) {
			fmt.Fprint(os.Stderr, question)
			return readMoveAnswer(ctx)
		}
	}
	preparation, refusal, err := consentToMove(preparation, prepare, ask)
	if err != nil {
		return prepareFailed(err)
	}
	if refusal != nil {
		if args.json {
			outcome := moveErrorOutcome(&preparation, refusal.Error())
			if printErr := printMoveJSON(&outcome); printErr != nil {
				return printErr
			}
		}
		return refusal
	}
	// Notices go to stderr in every mode, so a --json caller learns what the
	// Move changes while stdout stays one JSON outcome.
	fmt.Fprint(os.Stderr, formatMoveNotices(&preparation, readWorkingSubagents(ctx, daemon, &preparation)))
	pending := len(preparation.QueuedCommands)
	var queue *core.ResumeQueueDisposition
	switch {
	case args.queue != nil:
		disposition := args.queue.disposition()
		queue = &disposition
	case preparation.LockedQueue != nil:
		locked := *preparation.LockedQueue
		queue = &locked
	case pending == 0:
	case args.yes:
		err := errors.New(queuedCommandsNeedChoice(pending))
		if args.json {
			outcome := moveErrorOutcome(&preparation, err.Error())
			if printErr := printMoveJSON(&outcome); printErr != nil {
				return printErr
			}
		}
		return err
	default:
		chosen, err := promptQueueChoice(ctx, pending)
		if err != nil {
			return err
		}
		queue = &chosen
	}

	fmt.Fprint(os.Stderr, core.VisibleReport(moveConversionText(&preparation)))
	if !args.json {
		printMoveDestinationSize(&preparation)
	}
	if args.yes {
		// --yes confirms this preparation, including any interruption. It does not
		// choose what happens to queued work; that choice was handled above.
	} else if confirmed, err := promptMoveConfirmation(ctx, &preparation, queue); err != nil {
		return err
	} else if !confirmed {
		err := l10n.Errorf("move cancelled before interruption")
		if args.json {
			outcome := moveErrorOutcome(&preparation, err.Error())
			if printErr := printMoveJSON(&outcome); printErr != nil {
				return printErr
			}
		}
		return err
	}

	if !args.json {
		profile := preparation.SourceProfileID
		if preparation.Selection.ProfileID != nil {
			profile = *preparation.Selection.ProfileID
		}
		target := preparation.SourceTargetTemplateID
		if preparation.Selection.TargetTemplateID != nil {
			target = *preparation.Selection.TargetTemplateID
		}
		fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Moving %s to %s/%s (operation %s)…", preparation.Selection.SessionID, profile, target, preparation.OperationID)))
	}
	request := core.MoveSessionRequest{Preparation: preparation, Queue: queue, AcknowledgeInterruption: preparation.Active}
	warnings := newSessionWarnings(ctx)
	defer warnings.close()

	interrupted, stopInterrupt := signal.NotifyContext(ctx, os.Interrupt)
	defer stopInterrupt()
	pollCtx, stopPolling := context.WithCancel(ctx)
	var polling sync.WaitGroup
	polling.Add(1)
	go func() {
		defer polling.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			warnings.report(pollCtx, args.session)
			select {
			case <-ticker.C:
			case <-pollCtx.Done():
				return
			}
		}
	}()
	type moved struct {
		outcome core.MoveOutcome
		err     error
	}
	operation := make(chan moved, 1)
	go func() {
		outcome, err := daemon.MoveSession(interrupted, request)
		operation <- moved{outcome, err}
	}()
	var outcome core.MoveOutcome
	select {
	case result := <-operation:
		stopPolling()
		polling.Wait()
		if result.err != nil {
			// After any other failure the Move may still be running, so no
			// outcome is printed.
			if args.json && client.IsConfirmedRefusal(result.err) {
				outcome := moveErrorOutcome(&preparation, result.err.Error())
				if printErr := printMoveJSON(&outcome); printErr != nil {
					return printErr
				}
			}
			return withDaemonHandoffMoveHint(result.err)
		}
		outcome = result.outcome
	case <-interrupted.Done():
		stopPolling()
		polling.Wait()
		// The cancelled request has dropped its connection; let it return
		// before the client it used is closed.
		<-operation
		// Abandoning the request only detaches this client. Ask the daemon
		// explicitly, then bound the wait so a wedged target does not make
		// Ctrl-C appear ineffective.
		cancelCtx, cancelDone := context.WithTimeout(ctx, 10*time.Second)
		err := func() error {
			cancelling, err := ConnectOrStart(cancelCtx)
			if err != nil {
				return err
			}
			defer cancelling.Close()
			return cancelling.CancelLifecycle(cancelCtx, args.session)
		}()
		timedOut := errors.Is(cancelCtx.Err(), context.DeadlineExceeded)
		cancelDone()
		switch {
		case timedOut:
			slog.Warn("timed out requesting move cancellation")
		case err != nil:
			slog.Warn("move cancellation request failed", "error", err.Error())
		}
		cancelErr := l10n.Errorf("move cancellation requested for %s", args.session)
		message := cancelErr.Error()
		recovery := l10n.T("Reconnect to observe the daemon-owned move operation.")
		cancelled := core.MoveOutcome{
			OperationID:      preparation.OperationID,
			SessionID:        preparation.Selection.SessionID,
			ProfileID:        valueOr(preparation.Selection.ProfileID, preparation.SourceProfileID),
			TargetTemplateID: valueOr(preparation.Selection.TargetTemplateID, preparation.SourceTargetTemplateID),
			Outcome:          "cancelled",
			Error:            &message,
			Recovery:         &recovery,
		}
		if args.json {
			if err := printMoveJSON(&cancelled); err != nil {
				return err
			}
		} else {
			printMoveHuman(&cancelled)
		}
		return cancelErr
	}
	warnings.report(ctx, args.session)
	if args.json {
		if err := printMoveJSON(&outcome); err != nil {
			return err
		}
	} else {
		printMoveHuman(&outcome)
	}
	if outcome.Outcome == "failed" || outcome.Outcome == "cancelled" {
		detail := l10n.T("no further details")
		if outcome.Error != nil {
			detail = *outcome.Error
		}
		if outcome.Outcome == "cancelled" {
			return l10n.Errorf("move cancelled: %s", detail)
		}
		return l10n.Errorf("move failed: %s", detail)
	}
	return nil
}

// valueOr is *value, or fallback when value is nil (Rust's
// `unwrap_or_else(|| fallback.clone())`).
func valueOr(value *string, fallback string) string {
	if value != nil {
		return *value
	}
	return fallback
}

// withDaemonHandoffMoveHint: a Move outlives the daemon that accepted it: a
// handoff cancels its file copy and the next daemon resumes it from the
// durable record. A client that loses its connection mid-Move cannot tell
// that from a failure, so say so instead of leaving the bare transport
// error.
func withDaemonHandoffMoveHint(err error) error {
	var lost client.DaemonTransportLost
	if errors.As(err, &lost) {
		return l10n.Errorf("the daemon connection ended while the Move was running, usually a daemon upgrade or restart; an accepted Move continues under the next daemon, so do not start another one: watch the session, and run `%s` again with the same options only if it stays disconnected: %w", core.MjCommand("move"), err)
	}
	return err
}

// withClearResourcesHint: the daemon owns the bare-target refusal and names
// it with a code; the flag that resolves it is specific to this command
// line, so it is added here. A Move that named a size with flags needs the
// opposite advice: the fixed host sizes itself.
func withClearResourcesHint(err error, sizedByFlags bool) error {
	var failure *client.HttpApiError
	if !errors.As(err, &failure) || failure.Code == nil || *failure.Code != core.BareTargetFixedResourcesCode {
		return err
	}
	if sizedByFlags {
		return l10n.Errorf("drop --cpus and --memory-gib: a fixed host uses its own CPU and memory: %w", err)
	}
	return l10n.Errorf("add --clear-resources to remove the inherited container sizing when moving to a fixed host: %w", err)
}

// queuedCommandsNeedChoice is the refusal for queued work that an
// unattended move did not choose a disposition for.
func queuedCommandsNeedChoice(pending int) string {
	return l10n.Count(pending,
		"%d queued command requires an explicit --queue discard|start with --yes",
		"%d queued commands require an explicit --queue discard|start with --yes",
		pending)
}

// sessionWarnings reports new notices for one session on stderr.
type sessionWarnings struct {
	daemon  *client.DaemonClient
	cursor  *wiretypes.RuntimeCursor
	notices wiretypes.RuntimeNoticeCursor
	// mu serializes reads: the notice poll and the final report share the
	// one connection.
	mu sync.Mutex
}

// newSessionWarnings reports connection failures and lets the command continue.
func newSessionWarnings(ctx context.Context) *sessionWarnings {
	warnings, err := sessionWarningsConnect(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Could not read session notices: %s", err)))
		return &sessionWarnings{}
	}
	return warnings
}

// sessionWarningsConnect connects and starts after the newest notice the
// daemon already holds.
func sessionWarningsConnect(ctx context.Context) (*sessionWarnings, error) {
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return nil, err
	}
	frame, err := daemon.RuntimeChanges(ctx, nil, false)
	if err != nil {
		daemon.Close()
		return nil, err
	}
	if frame.Kind != wiretypes.RuntimeFrameSnapshot || frame.Projection == nil {
		daemon.Close()
		return nil, errors.New("the daemon did not return a runtime snapshot") //l10n:ignore the daemon broke the protocol; no person is meant to read this
	}
	cursor := frame.Cursor
	notices := wiretypes.RuntimeNoticeCursorAfter(cursor.Incarnation, frame.Projection.Metadata.Notices)
	return &sessionWarnings{daemon: daemon, cursor: &cursor, notices: notices}, nil
}

// close releases the notice connection.
func (w *sessionWarnings) close() {
	if w.daemon != nil {
		w.daemon.Close()
	}
}

// report prints the session's new notices or explains why they could not be read.
func (w *sessionWarnings) report(ctx context.Context, sessionID string) {
	if err := w.read(ctx, sessionID); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Could not read session notices: %s", err)))
	}
}

// read prints the session's notices newer than the last one seen.
func (w *sessionWarnings) read(ctx context.Context, sessionID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.daemon == nil {
		return nil
	}
	frame, err := w.daemon.RuntimeChanges(ctx, w.cursor, false)
	if err != nil {
		return err
	}
	for _, notice := range w.take(frame, sessionID) {
		fmt.Fprintln(os.Stderr, core.SanitizeTerminalText(notice.Text))
	}
	return nil
}

// take is the session's notices in frame that were not reported yet,
// advancing past every notice in it.
func (w *sessionWarnings) take(frame wiretypes.RuntimeFrame, sessionID string) []wiretypes.RuntimeNotice {
	var metadata *wiretypes.RuntimeMetadata
	switch frame.Kind {
	case wiretypes.RuntimeFrameSnapshot:
		cursor := frame.Cursor
		w.cursor = &cursor
		if frame.Projection != nil {
			metadata = &frame.Projection.Metadata
		}
	case wiretypes.RuntimeFrameDelta:
		cursor := frame.Cursor
		w.cursor = &cursor
		if frame.Changes != nil {
			metadata = frame.Changes.Metadata
		}
	case wiretypes.RuntimeFrameResetRequired:
		w.cursor = nil
	}
	if metadata == nil {
		return nil
	}
	var session []wiretypes.RuntimeNotice
	for _, notice := range w.notices.TakeNew(frame.Cursor.Incarnation, metadata.Notices) {
		if notice.SessionID == sessionID {
			session = append(session, notice)
		}
	}
	return session
}

// readPromptLine reads one line of standard input off the caller's
// goroutine, so a cancelled context does not wait for the person.
func readPromptLine(ctx context.Context) (string, error) {
	type answer struct {
		line string
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
		answered <- answer{line, err}
	}()
	select {
	case result := <-answered:
		return result.line, result.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// promptQueueChoice asks what to do with queued work; discarding is the
// default.
func promptQueueChoice(ctx context.Context, pending int) (core.ResumeQueueDisposition, error) {
	// The letters in brackets are the keys the answer is read from.
	fmt.Fprint(os.Stderr, l10n.Count(pending,
		"%d queued command found. [D]iscard queued work (default) or [S]tart after move? ",
		"%d queued commands found. [D]iscard queued work (default) or [S]tart after move? ",
		pending))
	// Rust's `.await.context("queue choice prompt task failed")??` names only
	// a failed task; the read's own error passes through as it is.
	line, err := readPromptLine(ctx)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(strings.TrimSpace(line), "s") {
		return core.ResumeQueueDispositionStart, nil
	}
	return core.ResumeQueueDispositionDiscard, nil
}

// moveConversionText says what moving a local checkout into an isolated
// workspace will do, or nothing when the Move does not. `--yes` prints it too:
// a person should be able to read in the transcript of the command what was
// copied and what was not.
func moveConversionText(preparation *core.MovePreparation) string {
	conversion := preparation.Conversion
	if conversion == nil {
		return ""
	}
	lines := append([]string{conversion.SummaryLine()}, conversion.WarningLines()...)
	return strings.Join(lines, "\n") + "\n"
}

// printMoveDestinationSize prints the size the destination container will
// have. `mj move` shows it for `--yes` too, because the default a Move picks
// is not something the person typed and has to be readable afterwards.
func printMoveDestinationSize(preparation *core.MovePreparation) {
	if preparation.InPlace {
		return
	}
	container, ok := preparation.Selection.ResourceAllocation.(core.SessionResourceAllocationContainer)
	if !ok {
		return
	}
	fmt.Fprintln(os.Stderr, l10n.F("Destination container size: %d CPUs, %s GiB.", container.Cpus, core.FloorGibTenths(container.MemoryBytes)))
}

func printMoveCommands(queued []core.MaterializedQueuedPrompt) {
	for index, command := range queued {
		kind, text := l10n.Tc("queued command kind", "prompt"), queuedContentText(command.Content)
		if config := core.CanonicalQueueKind(command.Kind); !config.IsPrompt() {
			kind, text = l10n.Tc("queued command kind", "config"), config.ConfigText()
		}
		text = strings.ReplaceAll(text, "\n", " ")
		if runes := []rune(text); len(runes) > 180 {
			text = string(runes[:179]) + "…"
		}
		fmt.Fprintln(os.Stderr, core.VisibleReport(fmt.Sprintf("  %d. %s: %s", index+1, kind, text)))
	}
}

// promptMoveConfirmation shows what the move will interrupt and asks to
// continue.
func promptMoveConfirmation(ctx context.Context, preparation *core.MovePreparation, queue *core.ResumeQueueDisposition) (bool, error) {
	if preview := preparation.ContainerUpgrade; preview != nil {
		fmt.Fprintln(os.Stderr, l10n.T("Apply container settings and restart?"))
		fmt.Fprintln(os.Stderr, core.VisibleReport(preview.Warning))
		return confirmMovePrompt(ctx)
	}
	profile := valueOr(preparation.Selection.ProfileID, preparation.SourceProfileID)
	target := valueOr(preparation.Selection.TargetTemplateID, preparation.SourceTargetTemplateID)
	fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Move session %s from %s/%s to %s/%s.", preparation.Selection.SessionID,
		preparation.SourceProfileID, preparation.SourceTargetTemplateID, profile, target)))
	if preparation.CrossHarness {
		fmt.Fprintln(os.Stderr, l10n.T("This changes the harness or model service; the transcript handoff is text-only."))
	}
	if preparation.InPlace {
		fmt.Fprintln(os.Stderr, l10n.T("Only the harness and profile are replaced; the environment and workspace are kept."))
	}
	if preparation.Active {
		if preparation.InPlace {
			fmt.Fprintln(os.Stderr, l10n.T("Active work will be interrupted; the session keeps its environment."))
		} else {
			fmt.Fprintln(os.Stderr, l10n.T("Active work will be interrupted and restored into a fresh environment."))
		}
	}
	if n := len(preparation.CarriedCommands); n > 0 {
		fmt.Fprintln(os.Stderr, l10n.Count(n, "Always sent after the move (%d command):", "Always sent after the move (%d commands):", n))
		printMoveCommands(preparation.CarriedCommands)
	}
	if queue != nil {
		queued := preparation.QueuedCommands
		if len(queued) > 0 {
			fmt.Fprintln(os.Stderr, l10n.Count(len(queued), "Queued work (%d command):", "Queued work (%d commands):", len(queued)))
			printMoveCommands(queued)
		}
		if *queue == core.ResumeQueueDispositionStart {
			fmt.Fprintln(os.Stderr, l10n.T("Queued work will start after destination readiness."))
		} else {
			fmt.Fprintln(os.Stderr, l10n.T("Queued work will be discarded after destination readiness."))
		}
	}
	return confirmMovePrompt(ctx)
}

// queuedContentText is a queued prompt's text as drawn, from the content
// blocks core.MaterializedContentText reads.
func queuedContentText(content []any) string {
	blocks := make([]json.RawMessage, 0, len(content))
	for _, block := range content {
		encoded, err := core.SerdeJSON(block)
		if err != nil {
			continue
		}
		blocks = append(blocks, encoded)
	}
	return core.SanitizeTerminalText(core.MaterializedContentText(blocks))
}

// confirmMovePrompt asks `Continue? [y/N]` on standard error and reads the
// answer.
func confirmMovePrompt(ctx context.Context) (bool, error) {
	// The letters in brackets are the keys the answer is read from.
	fmt.Fprint(os.Stderr, l10n.T("Continue? [y/N] "))
	return readMoveAnswer(ctx)
}

// readMoveAnswer reads the answer to a `[y/N]` question. No answer is no.
func readMoveAnswer(ctx context.Context) (bool, error) {
	// Rust's "move confirmation prompt task failed" names only a failed
	// task; the read's own error passes through as it is.
	line, err := readPromptLine(ctx)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(strings.TrimSpace(line), "y"), nil
}

// workingSubagents is how many of the session's sub-agents have not handed
// back, or why that could not be read.
type workingSubagents struct {
	count int
	// unreadable is why the count could not be read. The count is then
	// unknown, not zero.
	unreadable error
}

// readWorkingSubagents reads the count from the session's verdict, the one
// the dashboard reads too. Only a Move that stops sub-agents asks for it.
// The count only words a warning, so failing to read it does not stop the
// Move.
func readWorkingSubagents(ctx context.Context, daemon *client.DaemonClient, preparation *core.MovePreparation) workingSubagents {
	if !preparation.StopsSubagents {
		return workingSubagents{}
	}
	api, err := daemon.HTTP(ctx)
	if err != nil {
		return workingSubagents{unreadable: err}
	}
	current, err := api.SessionRecordWithVerdict(ctx, preparation.Selection.SessionID)
	if err != nil {
		return workingSubagents{unreadable: err}
	}
	// A session that is gone has no sub-agents to stop; submitting the Move
	// reports that it is gone.
	if current == nil {
		return workingSubagents{}
	}
	return workingSubagents{count: current.Verdict.UnfinishedChildren}
}

// warning is what `mj move` says about the sub-agents the Move stops.
func (w workingSubagents) warning(preparation *core.MovePreparation) (string, bool) {
	if preparation.StopsSubagents && w.unreadable != nil {
		return l10n.F("This Move stops the session's sub-agents, but how many of them are working could not be read: %s",
			core.SanitizeTerminalLine(w.unreadable.Error())), true
	}
	return preparation.StoppedSubagentsWarning(w.count)
}

// formatMoveNotices is what `mj move` says about a prepared Move without
// asking anything.
func formatMoveNotices(preparation *core.MovePreparation, subagents workingSubagents) string {
	var out strings.Builder
	if preparation.DestinationChecks == core.DestinationChecksAfterProvisioning {
		fmt.Fprintln(&out, core.EC2MovePreparationNotice)
	}
	if warning, ok := subagents.warning(preparation); ok {
		out.WriteString(warning + "\n")
	}
	writeMoveWarnings(&out, preparation)
	if found := preparation.SuspendPreflight; found != nil {
		if notice, ok := found.DisplayOperationsLeftBehind(); ok {
			out.WriteString(notice + "\n")
		}
		// A managed checkout's untracked items were listed when the Move
		// asked to discard them. A raw checkout keeps them without asking.
		if found.Raw {
			out.WriteString(formatDryRunUntracked(found))
		}
	}
	if len(preparation.SkipKeepSizes) > 0 {
		out.WriteString(l10n.T("Skipped .mj/keep/ paths (deleted when managed source is retired; kept on raw checkout):") + "\n")
		out.WriteString(formatSkipKeepSizes(preparation.SkipKeepSizes, preparation.SuspendPreflight))
	}
	return out.String()
}

// formatSkipKeepSizes is one line for each keep path a Move leaves out.
func formatSkipKeepSizes(sizes []core.SkipKeepSize, preflight *core.SuspendPreflight) string {
	var out strings.Builder
	for _, skipped := range sizes {
		incomplete := preflight != nil && slices.Contains(preflight.IncompleteSkipKeepPaths, skipped.Path)
		fmt.Fprintf(&out, "  %s (%s)\n", core.VisiblePath(skipped.Path), core.KeepSizeLabel(skipped.Bytes, incomplete, core.FormatBytes, core.FormatBytesDown))
	}
	return out.String()
}

// formatMoveBlockers lists what the daemon would refuse to capture, and how
// to fix it.
func formatMoveBlockers(blockers []core.SuspendBlocker) string {
	var out strings.Builder
	for index := range blockers {
		blocker := &blockers[index]
		fmt.Fprintf(&out, "  %s\n", blocker.DisplayTitle())
		for _, path := range blocker.Paths {
			fmt.Fprintf(&out, "    - %s\n", core.VisiblePath(path))
		}
		out.WriteString(l10n.F("    fix: %s", core.VisibleText(blocker.Remedy)) + "\n")
	}
	return out.String()
}

func resizeNotice(outcome core.MoveOutcome, sessionName string) (string, error) {
	switch outcome.Outcome {
	case "completed":
		return l10n.F("Container settings saved for %s.", sessionName), nil
	case "interrupted":
		return l10n.T(core.MoveResizeInterruptedNotice), nil
	case core.MoveContainerResizeDeferred:
		return l10n.T(core.MoveResizeDeferredNotice), nil
	default:
		return "", moveOutcomeError(outcome, nil)
	}
}

func formatContainerResize(preparation *core.MovePreparation) string {
	text := preparation.Selection.SessionID + ": " + l10n.T("Resize the container without restarting the session.") + "\n"
	if size, ok := preparation.Selection.ResourceAllocation.(core.SessionResourceAllocationContainer); ok {
		text += l10n.F("Destination container size: %d CPUs, %s GiB.", size.Cpus, core.FloorGibTenths(size.MemoryBytes)) + "\n"
	}
	return core.VisibleReport(text)
}

// formatMoveDryRun is what `mj move --dry-run` prints without `--json`.
func formatMoveDryRun(preparation *core.MovePreparation, subagents workingSubagents) string {
	var out strings.Builder
	if preparation.ContainerResize {
		return formatContainerResize(preparation)
	}
	route, skipKeepSizes, preflight := preparation.RoutePreview, preparation.SkipKeepSizes, preparation.SuspendPreflight
	if route != nil {
		out.WriteString(l10n.F("Route: %s", route.Label()) + "\n")
	}
	if warning, ok := subagents.warning(preparation); ok {
		out.WriteString(warning + "\n")
	}
	if len(skipKeepSizes) > 0 {
		out.WriteString(l10n.T("Skipped .mj/keep/ paths (deleted when managed source is retired; kept on raw checkout):") + "\n")
		out.WriteString(formatSkipKeepSizes(skipKeepSizes, preflight))
	}
	writeMoveWarnings(&out, preparation)
	if preflight != nil {
		out.WriteString(formatDryRunUntracked(preflight))
		if len(preflight.KeepDirs) > 0 && preflight.DryRun != nil {
			out.WriteString(l10n.F("Keep directory contents to discard (%s):",
				core.KeepSizeLabel(preflight.DryRun.KeepDirBytes, preflight.KeepDirBytesIncomplete, core.FormatBytes, core.FormatBytesDown)) + "\n")
			for _, dir := range preflight.KeepDirs {
				fmt.Fprintf(&out, "  - %s\n", dir.Title)
			}
		}
		out.WriteString(formatDryRunOperations(preflight))
		if preflight.HasBlockers() {
			out.WriteString(l10n.T("Blockers:") + "\n")
			out.WriteString(formatMoveBlockers(preflight.Blockers))
		}
	}
	return core.VisibleReport(out.String())
}

// moveErrorOutcome is a failed outcome for a prepared move.
func moveErrorOutcome(preparation *core.MovePreparation, message string) core.MoveOutcome {
	return core.MoveOutcome{
		OperationID:      preparation.OperationID,
		SessionID:        preparation.Selection.SessionID,
		ProfileID:        valueOr(preparation.Selection.ProfileID, preparation.SourceProfileID),
		TargetTemplateID: valueOr(preparation.Selection.TargetTemplateID, preparation.SourceTargetTemplateID),
		Outcome:          "failed",
		Error:            &message,
	}
}

// printMoveJSON prints one outcome as a single JSON line.
func printMoveJSON(outcome *core.MoveOutcome) error {
	encoded, err := core.SerdeJSON(outcome)
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	return nil
}

// printMoveHuman prints one outcome as a sentence.
func printMoveHuman(outcome *core.MoveOutcome) {
	destination := outcome.ProfileID + "/" + outcome.TargetTemplateID
	// withDetail adds what the outcome says went wrong, and how to recover, to
	// its first sentence.
	withDetail := func(sentence string) string {
		if outcome.Error != nil {
			sentence = l10n.F("%s: %s", sentence, *outcome.Error)
		}
		if outcome.Recovery != nil {
			sentence = l10n.F("%s Recovery: %s", sentence, *outcome.Recovery)
		}
		return core.VisibleReport(sentence)
	}
	switch outcome.Outcome {
	case "completed":
		printReportLine(l10n.F("Moved %s to %s. (operation %s)", outcome.SessionID, destination, outcome.OperationID))
	case "unchanged":
		printReportLine(l10n.F("%s is already on %s; unchanged. (operation %s)", outcome.SessionID, destination, outcome.OperationID))
	case "interrupted":
		if outcome.Error != nil || outcome.Recovery != nil {
			fmt.Println(withDetail(l10n.F("Move interrupted for %s (operation %s)", outcome.SessionID, outcome.OperationID)))
			return
		}
		printReportLine(l10n.F("Move for %s will continue after daemon upgrade. (operation %s)", outcome.SessionID, outcome.OperationID))
	case "failed":
		fmt.Println(withDetail(l10n.F("Move failed for %s (operation %s)", outcome.SessionID, outcome.OperationID)))
	case "cancelled":
		fmt.Println(withDetail(l10n.F("Move cancelled for %s (operation %s)", outcome.SessionID, outcome.OperationID)))
	default:
		fmt.Println(withDetail(l10n.F("Move %s for %s (operation %s)", outcome.Outcome, outcome.SessionID, outcome.OperationID)))
	}
}

// runWorkspaceDashboard opens the dashboard on the requested workspace (or
// the one a resumed upgrade handoff names), playing the splash while it
// starts, keeps this client attached to the daemon while it runs, and
// detaches when it returns.
func runWorkspaceDashboard(ctx context.Context, requestedWorkspace *string, openWorkspaceManager bool, goStart *dashboardGo, updateNotice controller.StartupUpdateNotice, noSplash bool, hooks DaemonHooks) (dashboardExit, error) {
	resume, err := loadUpgradeResume(ctx)
	if err != nil {
		return nil, err
	}
	if resume != nil {
		goStart = nil
	}
	interactive := term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd())
	var clientID string
	if resume != nil {
		clientID = resume.ClientID
	} else {
		workspaceID, err := core.NewWorkspaceID()
		if err != nil {
			return nil, err
		}
		clientID = fmt.Sprintf("tui-%d-%s", os.Getpid(), workspaceID)
	}
	var goMode *tui.GoMode
	goSetup := false
	if goStart != nil {
		mode := goStart.mode
		goMode, goSetup = &mode, goStart.setup
	}
	var screen *dashboardScreen
	if interactive && !noSplash && resume == nil && splashWanted() {
		screen, err = enterDashboardScreen()
		if errors.Is(err, errTerminalEntryInterrupted) {
			return dashboardExitInterrupted{}, nil
		}
		if err != nil {
			return nil, err
		}
	}
	var resumedWorkspace, requested *string
	if resume != nil {
		workspaceID := resume.WorkspaceID
		resumedWorkspace = &workspaceID
	} else if requestedWorkspace != nil {
		name := *requestedWorkspace
		requested = &name
	}
	// A JoinHandle cannot be aborted, so the startup runs under a context
	// that ends with this function, which is Rust's loading.abort().
	startupCtx, abortStartup := context.WithCancel(ctx)
	defer abortStartup()
	startup := core.Spawn(func() splashLoad[dashboardStartup] {
		started, err := startDashboard(startupCtx, resumedWorkspace, requested, goMode, clientID, interactive)
		return splashLoad[dashboardStartup]{value: started, err: err}
	})
	// The splash takes the terminal first and plays while startup runs. A
	// terminal resuming after an upgrade goes straight back to work.
	var started dashboardStartup
	if screen != nil {
		outcome, err := playUntilLoaded(screen, startup, func(started *dashboardStartup) chat.Color {
			if started.loaded == nil {
				return chat.ColorReset
			}
			return started.loaded.background()
		})
		if err != nil {
			abortStartup()
			screen.terminal.close()
			return nil, err
		}
		switch outcome.kind {
		case splashReady:
			// The dashboard plays the rest of the splash while it starts.
			started = outcome.value
			screen.splash = outcome.playback
		case splashFailed:
			// Giving the terminal back first puts the error in the normal
			// scrollback.
			abortStartup()
			screen.terminal.close()
			return nil, outcome.err
		default:
			abortStartup()
			screen.terminal.close()
			return dashboardExitInterrupted{}, nil
		}
	} else {
		loaded, err := startup.Join(ctx)
		if err != nil {
			return nil, l10n.Errorf("dashboard startup task failed: %w", err)
		}
		if loaded.err != nil {
			return nil, loaded.err
		}
		started = loaded.value
	}
	var startGo *dashboardGo
	if started.goMode != nil {
		startGo = &dashboardGo{mode: *started.goMode, setup: goSetup}
	}

	// Attach only once the dashboard is certain to run, so a startup that
	// fails or is cancelled never leaves an attachment behind.
	if err := started.http.Attach(ctx, clientID); err != nil {
		if screen != nil {
			screen.terminal.close()
		}
		return nil, err
	}
	attachmentCtx, cancelAttachment := context.WithCancel(ctx)
	defer cancelAttachment()
	attachment := MaintainAttachment(attachmentCtx, clientID)
	var result dashboardExit
	var runErr error
	if started.loaded != nil {
		if screen == nil {
			screen, runErr = enterDashboardScreen()
		}
		if errors.Is(runErr, errTerminalEntryInterrupted) {
			// The attachment still has to be given back below.
			result, runErr = dashboardExitInterrupted{}, nil
		} else if runErr == nil {
			result, runErr = runDashboardForWorkspace(ctx, *started.loaded, screen, openWorkspaceManager, startGo, attachment.Presence, attachment.DaemonBuild, resume, updateNotice, hooks)
		}
	} else {
		printNoninteractiveWelcome()
		result = dashboardExitNormal{}
	}
	var forced *forcedExit
	if errors.As(runErr, &forced) {
		// Detaching waits for the daemon, which may be what the quit was
		// stuck on. The daemon drops the attachment once its lease ends.
		return nil, runErr
	}
	dashboardDropFinishedAt := time.Now()
	// The detach below must run even when the caller's context has ended.
	teardown := context.WithoutCancel(ctx)
	attachmentShutdownStartedAt := time.Now()
	cancelAttachment()
	if _, err := attachment.Task.Join(teardown); err != nil {
		slog.Warn("workspace attachment task failed", "error", err.Error())
	}
	attachmentShutdown := time.Since(attachmentShutdownStartedAt)
	detachConnectStartedAt := time.Now()
	var detachConnect, detachRequest time.Duration
	currentDaemon, err := connectExistingHTTP(teardown)
	detachConnect = time.Since(detachConnectStartedAt)
	if err != nil {
		slog.Warn("daemon unavailable while dashboard detached", "error", err.Error())
	} else {
		detachRequestStartedAt := time.Now()
		if err := currentDaemon.Detach(teardown, clientID); err != nil {
			slog.Warn("could not detach dashboard from workspace", "error", err.Error())
		}
		detachRequest = time.Since(detachRequestStartedAt)
	}
	recordAttachmentTeardown(dashboardDropFinishedAt, attachmentShutdown, detachConnect, detachRequest)
	return result, runErr
}

func printNoninteractiveWelcome() {
	fmt.Println(l10n.T("Welcome to Mjolnir"))
	fmt.Println(l10n.F("Run `%s` for non-interactive validation.", core.MjCommand("doctor")))
}

// dashboardStartup is what the dashboard needs before it can draw.
type dashboardStartup struct {
	http   *client.HttpDaemonClient
	goMode *tui.GoMode
	// loaded is the store as the dashboard first shows it; nil without a
	// terminal.
	loaded *loadedDashboard
}

// startDashboard connects to the daemon, chooses the workspace, and loads
// the store. It runs as its own task so the splash can animate meanwhile.
func startDashboard(ctx context.Context, resumedWorkspace, requestedWorkspace *string, goMode *tui.GoMode, clientID string, interactive bool) (dashboardStartup, error) {
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return dashboardStartup{}, err
	}
	defer daemon.Close()
	api, err := daemon.HTTP(ctx)
	if err != nil {
		return dashboardStartup{}, err
	}
	workspaces, err := api.ListWorkspaces(ctx)
	if err != nil {
		return dashboardStartup{}, err
	}
	var selected string
	switch {
	case resumedWorkspace != nil && slices.ContainsFunc(workspaces, func(workspace core.WorkspaceRecord) bool {
		return workspace.ID == *resumedWorkspace
	}):
		selected = *resumedWorkspace
	case goMode != nil:
		selected, err = resolveGoWorkspace(ctx, api, goMode)
		if err != nil {
			return dashboardStartup{}, err
		}
	case requestedWorkspace != nil:
		wanted := strings.ToLower(strings.TrimSpace(*requestedWorkspace))
		index := slices.IndexFunc(workspaces, func(candidate core.WorkspaceRecord) bool {
			return strings.ToLower(candidate.Name) == wanted
		})
		if index < 0 {
			return dashboardStartup{}, unknownWorkspace(*requestedWorkspace, workspaces)
		}
		selected = workspaces[index].ID
	case len(workspaces) > 0:
		// The listing is alphabetical; reopen the last saved workspace.
		// max_by_key keeps the last of equally recent ones.
		latest := workspaces[0]
		for _, candidate := range workspaces[1:] {
			if candidate.LastOpenedAt >= latest.LastOpenedAt {
				latest = candidate
			}
		}
		selected = latest.ID
	default:
		name, err := suggestedWorkspaceName(workspaces)
		if err != nil {
			return dashboardStartup{}, err
		}
		created, err := api.CreateWorkspace(ctx, name)
		if err != nil {
			return dashboardStartup{}, err
		}
		selected = created.ID
	}
	// Interactive launches save the active workspace in finishDashboard.
	// Only noninteractive launches need to record it here.
	var loaded *loadedDashboard
	if interactive {
		startup, err := api.DashboardStartup(ctx, clientID, selected)
		if err != nil {
			return dashboardStartup{}, err
		}
		dashboard := loadedDashboardFromDaemon(selected, clientID, startup)
		loaded = &dashboard
	} else if err := api.TouchWorkspace(ctx, selected); err != nil {
		return dashboardStartup{}, err
	}
	return dashboardStartup{http: api, goMode: goMode, loaded: loaded}, nil
}

// resolveStoreWorkspace is the id of the workspace requested by name, or of
// the only workspace when none is named.
func resolveStoreWorkspace(ctx context.Context, requested *string) (string, error) {
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return "", err
	}
	defer daemon.Close()
	api, err := daemon.HTTP(ctx)
	if err != nil {
		return "", err
	}
	workspaces, err := api.ListWorkspaces(ctx)
	if err != nil {
		return "", err
	}
	if requested != nil {
		wanted := strings.ToLower(strings.TrimSpace(*requested))
		for _, candidate := range workspaces {
			if strings.ToLower(candidate.Name) == wanted {
				return candidate.ID, nil
			}
		}
		return "", unknownWorkspace(*requested, workspaces)
	}
	switch len(workspaces) {
	case 1:
		return workspaces[0].ID, nil
	case 0:
		return "", l10n.Errorf("no workspace exists; run `%s` to create one", core.MjCommand(""))
	}
	return "", l10n.Errorf("several workspaces exist; pass `--workspace NAME`")
}

// workspaceRequired is the refusal for a command that creates a session
// without `--workspace`.
//
// There is no hidden workspace to fall back on: every session lives in one
// the dashboard and the viewer list, so the command has to name it (launch
// finding H-3). The refusal lists what exists and how to make one.
//
// It never starts a daemon: starting one only to refuse cost `mj new` more
// than a second (launch finding R2-14), and `mj acp` must not start one
// before a client has asked it for a session. A running daemon supplies the
// list; without one the list is read from the store, and a store that does
// not exist yet has none. A list that cannot be read is left out rather than
// hiding the reason.
func workspaceRequired(ctx context.Context, command string) error {
	workspaces, ok := listedWorkspacesWithoutStarting(ctx)
	if !ok {
		return errors.New(workspaceRequiredMessage(command, nil))
	}
	listed := make([]workspaceSessions, 0, len(workspaces))
	for _, workspace := range workspaces {
		listed = append(listed, workspaceSessions{name: workspace.Name, sessions: workspace.SessionCount})
	}
	return errors.New(workspaceRequiredMessage(command, &listed))
}

// listedWorkspacesWithoutStarting is the workspaces as a running daemon
// lists them or, when none runs and the daemon's store lives on this
// computer, as that store holds them. Never starts a daemon. ok is false
// when no list could be read, which includes a store in a daemon
// container's volume.
func listedWorkspacesWithoutStarting(ctx context.Context) (workspaces []core.WorkspaceRecord, ok bool) {
	daemon, err := client.ConnectExisting(ctx)
	if err == nil {
		defer daemon.Close()
		records, err := func() ([]core.WorkspaceRecord, error) {
			api, err := daemon.HTTP(ctx)
			if err != nil {
				return nil, err
			}
			return api.ListWorkspaces(ctx)
		}()
		if err != nil {
			slog.Warn("could not list workspaces for the refusal", "error", err.Error())
			return nil, false
		}
		return records, true
	}
	if _, stopped := client.DaemonNotRunningOf(err); stopped {
		return storedWorkspacesOnThisComputer()
	}
	slog.Warn("could not reach the daemon to list workspaces", "error", err.Error())
	return nil, false
}

// storedWorkspacesOnThisComputer is the workspaces in a host daemon's store,
// read while no daemon runs. Only a host placement has its store here; a
// container's is in its volume. A store that does not exist yet has none;
// one that cannot be read answers ok false.
func storedWorkspacesOnThisComputer() (workspaces []core.WorkspaceRecord, ok bool) {
	placement, err := core.DaemonConfigLoadPlacement(core.ConfigPath())
	if err != nil || placement.Runtime != core.DaemonRuntimeHost {
		return nil, false
	}
	// Rust's Path::exists: any metadata error reads as absent.
	if _, err := os.Stat(store.DatabasePath()); err != nil {
		return []core.WorkspaceRecord{}, true
	}
	workspaces, err = store.ListWorkspaces()
	if err != nil {
		slog.Warn("could not read the workspaces from the store", "error", err.Error())
		return nil, false
	}
	return workspaces, true
}

// refuseUnknownWorkspace refuses a `--workspace` name that no workspace
// carries, before anything starts a daemon (launch findings R5-9 and R6-2).
// The list comes from a running daemon or, when none runs, from the store,
// as in workspaceRequired. A name that cannot be checked is let through; the
// daemon refuses it later if it is unknown.
func refuseUnknownWorkspace(ctx context.Context, name string) error {
	workspaces, ok := listedWorkspacesWithoutStarting(ctx)
	if !ok {
		return nil
	}
	wanted := strings.ToLower(strings.TrimSpace(name))
	for _, workspace := range workspaces {
		if strings.ToLower(workspace.Name) == wanted {
			return nil
		}
	}
	return unknownWorkspace(name, workspaces)
}

// workspaceSessions is a workspace's name and how many sessions it holds, as
// the refusals list them.
type workspaceSessions struct {
	name     string
	sessions uint64
}

// workspaceRequiredMessage is workspaceRequired's text. A nil workspaces
// means the list could not be read.
func workspaceRequiredMessage(command string, workspaces *[]workspaceSessions) string {
	switch {
	case workspaces == nil:
		return l10n.F("%s needs --workspace NAME: every session lives in a workspace", command) + workspaceListTail(workspaces)
	case len(*workspaces) == 0:
		return l10n.F("%s needs --workspace NAME: every session lives in a workspace; this instance has none yet", command) + workspaceListTail(workspaces)
	}
	return l10n.F("%s needs --workspace NAME: every session lives in a workspace. Workspaces:", command) + workspaceListTail(workspaces)
}

// unknownWorkspaceMessage is the refusal for a `--workspace` name no
// workspace carries: the daemon's workspaces and how to make one, as
// workspaceRequiredMessage gives them (launch finding R2-5).
func unknownWorkspaceMessage(name string, workspaces *[]workspaceSessions) string {
	quoted := core.RustDebugString(name)
	switch {
	case workspaces == nil:
		return l10n.F("unknown workspace %s", quoted) + workspaceListTail(workspaces)
	case len(*workspaces) == 0:
		return l10n.F("unknown workspace %s; this instance has none yet", quoted) + workspaceListTail(workspaces)
	}
	return l10n.F("unknown workspace %s. Workspaces:", quoted) + workspaceListTail(workspaces)
}

// unknownWorkspace is the same refusal from a daemon's workspace listing.
func unknownWorkspace(name string, workspaces []core.WorkspaceRecord) error {
	listed := make([]workspaceSessions, 0, len(workspaces))
	for _, workspace := range workspaces {
		listed = append(listed, workspaceSessions{name: workspace.Name, sessions: workspace.SessionCount})
	}
	return errors.New(unknownWorkspaceMessage(name, &listed))
}

// workspaceListTail is what follows a refusal's first sentence: the listed
// workspaces with their session counts, one to a line, and how to make one.
// A nil workspaces means the list could not be read, so only the hint is
// added.
func workspaceListTail(workspaces *[]workspaceSessions) string {
	var tail strings.Builder
	if workspaces != nil {
		for _, workspace := range *workspaces {
			fmt.Fprintf(&tail, "\n  %s  (%s)", workspace.name,
				l10n.Count(workspace.sessions, "%d session", "%d sessions", workspace.sessions))
		}
	}
	tail.WriteString("\n" + l10n.F("Create one with `%s`.", core.MjCommand("workspaces create NAME")))
	return tail.String()
}

// workspaceNameForDirectory is the name plain `mj` gives the workspace it
// creates in directory: the folder's own name. `mj go` looks for a workspace
// by this name, so the two commands share one workspace per folder.
func workspaceNameForDirectory(directory string) string {
	// Rust's Path::file_name: none for a root, `.` or `..`, and a name that
	// is not Unicode is not used.
	cleaned := filepath.Clean(directory)
	name := filepath.Base(cleaned)
	if name == "." || name == ".." || strings.ContainsRune(name, filepath.Separator) ||
		filepath.VolumeName(cleaned) == cleaned || strings.TrimSpace(name) == "" || !utf8.ValidString(name) {
		name = "workspace"
	}
	runes := []rune(strings.TrimSpace(name))
	if len(runes) > 64 {
		runes = runes[:64]
	}
	return string(runes)
}

// suggestedWorkspaceName is the name of the workspace plain `mj` creates
// when there is none: the folder's name, or `workspace` for an SSH daemon,
// numbered past the names already taken.
func suggestedWorkspaceName(workspaces []core.WorkspaceRecord) (string, error) {
	placement, err := core.DaemonConfigLoadPlacement(core.ConfigPath())
	if err != nil {
		return "", err
	}
	base := "workspace"
	if placement.Runtime != core.DaemonRuntimeSsh {
		directory, err := os.Getwd()
		if err != nil {
			return "", l10n.Errorf("read current directory for workspace name: %w", err)
		}
		base = workspaceNameForDirectory(directory)
	}
	// The store keeps the name `default` for sessions made before a
	// workspace was required, even while that workspace is not listed.
	names := map[string]bool{core.DefaultWorkspaceID: true}
	for _, candidate := range workspaces {
		names[strings.ToLower(candidate.Name)] = true
	}
	if !names[strings.ToLower(base)] {
		return base, nil
	}
	for number := 2; number <= 10_000; number++ {
		suffix := fmt.Sprintf("-%d", number)
		prefix := []rune(base)
		if limit := max(64-len([]rune(suffix)), 0); len(prefix) > limit {
			prefix = prefix[:limit]
		}
		candidate := string(prefix) + suffix
		if !names[strings.ToLower(candidate)] {
			return candidate, nil
		}
	}
	return "workspace-1", nil
}

// runDaemonCommand runs `mj daemon` (Rust's daemon_command; the
// subcommand type takes the name daemonCommand).
func runDaemonCommand(ctx context.Context, args daemonArgs) error {
	switch args.command.(type) {
	case daemonCommandStatus, daemonCommandStop, daemonCommandRestart, daemonCommandFence, daemonCommandUnfence:
		forwarded, err := runWhereDaemonLives(ctx, daemonForwardedArgs(), false)
		if err != nil {
			return err
		}
		if forwarded {
			return nil
		}
	default:
	}

	switch command := args.command.(type) {
	case daemonCommandEndpoint:
		return printEndpoint(ctx, command.existing)
	case daemonCommandAfk:
		daemon, err := ConnectOrStart(ctx)
		if err != nil {
			return err
		}
		defer daemon.Close()
		away := command.command == afkCommandOn
		if command.command == afkCommandStatus {
			frame, err := daemon.RuntimeChanges(ctx, nil, false)
			if err != nil {
				return err
			}
			if frame.Kind != wiretypes.RuntimeFrameSnapshot || frame.Projection == nil {
				return errors.New("daemon did not return a runtime snapshot") //l10n:ignore the daemon broke the protocol; no person is meant to read this
			}
			away = frame.Projection.Metadata.OperatorPresence.Away
		} else {
			api, err := daemon.HTTP(ctx)
			if err != nil {
				return err
			}
			// The daemon saves the setting before it answers, so report
			// the setting. A read back could fail after the change was made.
			if err := api.SetOperatorAway(ctx, away); err != nil {
				return err
			}
		}
		if away {
			fmt.Println(l10n.T("Operator away: on"))
		} else {
			fmt.Println(l10n.T("Operator away: off"))
		}
		return nil
	case daemonCommandStatus:
		daemon, err := client.ConnectManagement(ctx)
		if err != nil {
			// No endpoint file is the ordinary stopped state.
			if stopped, ok := client.DaemonNotRunningOf(err); ok {
				printReportLine(l10n.F("Mjolnir daemon is stopped (no %s).", stopped.MetadataPath))
				if fence, err := readStoreFence(); err != nil {
					printReportLine(l10n.F("Could not read the store fence: %s", strings.Join(core.ErrorChain(err), ": ")))
				} else if fence != nil {
					printReportLine(l10n.F("The store is fenced. %s", fence.Refusal(core.CurrentDataLayout().Root()).Error()))
				}
				return nil
			}
			return l10n.Errorf("Mjolnir daemon is not answering: %w", err)
		}
		defer daemon.Close()
		status, err := daemon.Status(ctx)
		if err != nil {
			return err
		}
		identity, err := daemon.Identity(ctx)
		if err != nil {
			return err
		}
		location := fmt.Sprint(status.Pid)
		if name, ok := identity.Placement.Container(); ok {
			location = l10n.F("in container %s", name)
		}
		version := status.BuildVersion
		if build, err := client.BuildIdentityParse(status.BuildVersion); err == nil {
			version = build.Describe()
		}
		printReportLine(l10n.F("Mjolnir daemon %s (version %s) started %s; %s; web viewer %s",
			location, version, status.StartedAt,
			l10n.Count(status.AttachedClients, "%d attached client", "%d attached clients", status.AttachedClients),
			status.PhoneStatus))
		if telemetryStatus, err := daemon.TelemetryStatus(ctx); err == nil {
			printReportLine(telemetryStatusLine(telemetryStatus))
		} else if !telemetryStatusUnsupported(err) {
			printReportLine(l10n.F("Telemetry status is unavailable: %v", err))
		}
		if identity.Placement.Kind == client.DaemonPlacementKindHost {
			if worker, ok := core.FindWorkerAncestor(status.Pid); ok {
				printReportLine(core.DaemonAncestryWarning(&worker))
			}
		}
		// Two builds can report the same version, so the version line
		// cannot answer "is my rebuilt code running?". The build identity
		// the daemon reports can, and it is the question a development
		// restart turns on.
		runsThisBuild, err := daemonRunsThisBuild(&identity)
		if err != nil {
			return err
		}
		if runsThisBuild != nil {
			if *runsThisBuild {
				fmt.Println(l10n.T("This daemon runs this build."))
			} else {
				daemonBuild := identity.BuildVersion
				if build, err := client.BuildIdentityParse(identity.BuildVersion); err == nil {
					daemonBuild = build.Describe()
				}
				printReportLine(l10n.F("This daemon runs build %s, not this client's build (%s); commands work, but code you rebuilt is not running. Run `%s` from this build.",
					daemonBuild, client.ThisBuild().Describe(), core.MjCommand("daemon restart")))
			}
		}
		if daemon.ProtocolVersion() != client.ProtocolVersion {
			fmt.Println(l10n.F("The daemon speaks protocol %d while this build speaks %d; status/stop/restart work, and other commands will replace it on next use.",
				daemon.ProtocolVersion(), client.ProtocolVersion))
		}
	case daemonCommandStop:
		stop := command.args
		if err := core.EnsureMayControlStore(core.CurrentDataLayout().Root(), "stop the Mjolnir daemon"); err != nil {
			return err
		}
		if stop.suspendSessions {
			stopped, err := suspendAllSessions(ctx, stop.discardUntracked)
			if err != nil {
				return err
			}
			if _, err := stopInstance(ctx, stop.force); err != nil {
				return err
			}
			switch stopped {
			case 0:
				fmt.Println(l10n.T("Mjolnir daemon stopped; no sessions were active."))
			case 1:
				fmt.Println(l10n.T("Mjolnir daemon stopped after stopping its active session."))
			default:
				fmt.Println(l10n.F("Mjolnir daemon stopped after stopping its %d active sessions.", stopped))
			}
			return nil
		}
		stopped, err := stopInstance(ctx, stop.force)
		if err != nil {
			return err
		}
		if !stopped {
			fmt.Println(l10n.T("Mjolnir daemon is already stopped."))
			return nil
		}
		if stop.force {
			fmt.Println(l10n.T("Mjolnir daemon stopped."))
			return nil
		}
		printReportLine(l10n.F("Mjolnir daemon stopped; detached workers remain active. `%s` suspends them too.", core.MjCommand("daemon stop --suspend-sessions")))
	case daemonCommandFence:
		outcome, err := fenceStore(ctx, command.args.to, command.args.note)
		if err != nil {
			return err
		}
		if outcome.stoppedDaemon {
			fmt.Println(l10n.T("Stopped the Mjolnir daemon."))
		}
		if outcome.replaced != nil {
			printReportLine(l10n.F("Replaced an earlier fence to %s.", outcome.replaced.Destination))
		}
		printReportLine(l10n.F("Fenced the store in %s to %s. No daemon will start on it, and clients will not spawn one, until `%s`. Detached workers keep running.",
			outcome.fence.FencedDataDir, outcome.fence.Destination, core.MjCommand("daemon unfence")))
	case daemonCommandUnfence:
		previous, err := unfenceStore(ctx)
		if err != nil {
			return err
		}
		if previous != nil {
			printReportLine(l10n.F("Removed the fence to %s. The next `mj` command starts a daemon on this store.", previous.Destination))
		} else {
			fmt.Println(l10n.T("The store is not fenced."))
		}
	case daemonCommandRestart:
		restarted, err := RestartDaemon(ctx)
		if err != nil {
			return err
		}
		// A restart onto another build is an error, so reaching here means
		// the daemon is either proved to be this build or unidentifiable;
		// say which, because "restarted" alone is what used to mislead.
		if restarted.RunsThisBuild != nil && *restarted.RunsThisBuild {
			fmt.Println(l10n.F("Mjolnir daemon restarted as PID %d, running this build.", restarted.Pid))
		} else {
			fmt.Println(l10n.F("Mjolnir daemon restarted as PID %d.", restarted.Pid))
		}
	}
	return nil
}

// daemonForwardedArgs is the command line to replay where the daemon lives.
// Placement supplies the destination instance, so the client instance
// selector is removed; every other argument keeps its meaning.
func daemonForwardedArgs() []string {
	var forwarded []string
	args := os.Args[1:]
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "-i" || argument == "--instance" {
			index++
			continue
		}
		if strings.HasPrefix(argument, "--instance=") || (strings.HasPrefix(argument, "-i") && len(argument) > 2) {
			continue
		}
		forwarded = append(forwarded, argument)
	}
	return forwarded
}

// login runs the harness's own interactive login against a profile's
// canonical home. Mjolnir compares credential fingerprints before and after
// to report what changed without inspecting the secret. Vibe signs in from
// a temporary home and Mjolnir copies the resulting API key to the profile.
//
// The daemon-local login installs the termination coordinator for login, so
// a signal cancels the login's preparation instead of ending the process.
func login(ctx context.Context, args loginArgs) error {
	cancellation := context.Background()
	var coordinator *targets.Coordinator
	if args.daemonLocal {
		coordinator = targets.CoordinatorInstallLogin()
		cancellation = coordinator.Token()
	}
	// with_preparation_cancellation owns the token: it is cancelled when the
	// login ends, whatever the outcome.
	token, endPreparation := context.WithCancel(cancellation)
	err := loginInner(core.WithPreparationCancellation(ctx, token), args)
	endPreparation()
	if coordinator != nil {
		coordinator.FinishLogin()
	}
	return err
}

// loginInner signs in with only the configuration and the profile's own
// home, so it also works before the daemon or its database exists, which is
// the first thing a freshly configured machine does.
func loginInner(ctx context.Context, args loginArgs) error {
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	profileID, err := resolveLoginProfile(&config, args.profile)
	if err != nil {
		return err
	}
	profile, ok := config.Profiles[profileID]
	if !ok {
		return l10n.Errorf("unknown profile %s; configured profiles: %s", core.RustDebugString(profileID), profileIDs(&config))
	}
	status, err := accounts.Login(ctx, profileID, &profile, config.SessionSites(profile.Kind), accounts.LoginOptions{
		SetupToken: args.setupToken,
		CLI:        args.cli,
		Method:     args.method,
	})
	if err != nil {
		return err
	}
	if status != 0 {
		return &exitStatus{code: status}
	}
	return nil
}

// profileIDs is the enabled profiles' ids, comma separated.
func profileIDs(config *core.Config) string {
	var ids []string
	for id := range config.EnabledProfiles() {
		ids = append(ids, id)
	}
	return strings.Join(ids, ", ")
}

// resolveLoginProfile is the profile `mj login` signs in: the one named, or
// the only enabled one.
func resolveLoginProfile(config *core.Config, requested *string) (string, error) {
	if requested != nil {
		if _, err := config.NamedProfile(*requested); err != nil {
			return "", err
		}
		return *requested, nil
	}
	var enabled []string
	for id := range config.EnabledProfiles() {
		enabled = append(enabled, id)
		if len(enabled) == 2 {
			break
		}
	}
	switch len(enabled) {
	case 1:
		return enabled[0], nil
	case 2:
		return "", l10n.Errorf("several profiles are configured; pass --profile with one of: %s", profileIDs(config))
	}
	return "", l10n.Errorf("no enabled agent profiles are configured; add one in Settings → Agent Profiles")
}

func recoveryDestroyReport(session, target string, outcome core.RecoveryDestroyOutcome) string {
	kept := outcome.Retained
	if kept == nil {
		return l10n.F("destroyed orphan worker resource %q", session)
	}
	stopped := l10n.F("Stopped the worker for session %q on target %q and removed nothing because this Mjolnir instance has no ownership record for the environment.", session, target)
	var names string
	switch {
	case kept.InstanceID != "":
		names = l10n.F("Kept: EC2 instance %q.", kept.InstanceID)
	case kept.ContainerID != "":
		names = l10n.F("Kept: container %q.", kept.ContainerID)
	case kept.Workspace != "":
		names = l10n.F("Kept: worker directory %q and workspace %q.", kept.WorkerRoot, kept.Workspace)
	default:
		names = l10n.F("Kept: worker directory %q. The worker recorded no usable workspace path.", kept.WorkerRoot)
	}
	return strings.Join(append([]string{stopped, names}, retainedStorageReport(kept.Storage)...), "\n")
}

// retainedStorageReport is the lines that say what storage destroying an
// unowned orphan left, and what to check before removing it.
func retainedStorageReport(storage *core.RetainedRecoveryStorage) []string {
	unchecked := l10n.T("Mjolnir did not check which volumes, disks or external directories the environment uses or whether other sessions use it. Check both before removing it with the target's own tools.")
	switch {
	case storage == nil:
		return []string{unchecked}
	case storage.Unread != nil:
		return []string{l10n.F("Mjolnir could not read the container's mounts: %q.", storage.Unread.Reason), unchecked}
	case storage.Disks != nil:
		return diskReport(storage.Disks)
	case storage.Mounts != nil:
		return mountReport(storage.Mounts)
	}
	return []string{unchecked}
}

func diskReport(disks []core.RecoveryDisk) []string {
	if len(disks) == 0 {
		return []string{l10n.T("EC2 reported no disks for the instance."), l10n.T("Mjolnir did not check whether other sessions use this instance. Check before terminating it with AWS's own tools.")}
	}
	lines := []string{l10n.T("Disks of the instance, as the scan reported them:")}
	for _, disk := range disks {
		switch {
		case disk.DeleteOnTermination == nil:
			lines = append(lines, "  "+l10n.F("%q at %q; AWS did not say whether it is deleted when the instance is terminated", disk.VolumeID, disk.Device))
		case *disk.DeleteOnTermination:
			lines = append(lines, "  "+l10n.F("%q at %q; deleted when the instance is terminated", disk.VolumeID, disk.Device))
		default:
			lines = append(lines, "  "+l10n.F("%q at %q; kept when the instance is terminated", disk.VolumeID, disk.Device))
		}
	}
	return append(lines, l10n.T("Mjolnir did not check whether other sessions use this instance, and its disks can change before you terminate it. Check both with AWS's own tools."))
}

func mountReport(mounts []core.RecoveryMount) []string {
	var made, other []string
	var hasWorkspace, hasWorkspaceBind, hasVolumeStorage, hasTemporary bool
	for _, mount := range mounts {
		item := "  " + mountItem(mount)
		if mount.SessionStorage == "" {
			other = append(other, item)
			continue
		}
		made = append(made, item)
		hasWorkspace = hasWorkspace || mount.SessionStorage == core.RecoveryMountWorkspace
		hasWorkspaceBind = hasWorkspaceBind || mount.SessionStorage == core.RecoveryMountWorkspace && mount.Type == "bind"
		hasVolumeStorage = hasVolumeStorage || mount.Type == "volume"
		hasTemporary = hasTemporary || mount.SessionStorage == core.RecoveryMountTemporary
	}
	var lines []string
	if len(mounts) == 0 {
		lines = append(lines, l10n.T("The container has no mounts."))
	}
	if len(made) > 0 {
		lines = append(append(lines, l10n.T("Storage that Mjolnir made for this container:")), made...)
	}
	if len(other) > 0 {
		lines = append(append(lines, l10n.T("Other mounts of the container:")), other...)
	}
	lines = append(lines, l10n.T("Mjolnir did not check whether other sessions use this container or its mounts. Check before removing the container with its engine."))
	switch {
	case !hasWorkspace:
		// The session's files then live in the container's own layer, or in a
		// mount Mjolnir cannot vouch for.
		lines = append(lines, l10n.T("No managed workspace mount was found, so the session's files may be inside the container: removing the container can delete them permanently. Save any needed files first."))
		if hasTemporary {
			lines = append(lines, l10n.T("After removing the container, remove its temporary storage with the engine."))
		}
	default:
		lines = append(lines, l10n.T("Remove the container first, then the storage Mjolnir made for it. The workspace storage holds the session's files, and removing it is permanent."))
		switch {
		case hasWorkspaceBind && hasVolumeStorage:
			lines = append(lines, l10n.T("Remove a workspace directory that a storage helper made with that helper's destroy command, and any volume with the engine."))
		case hasWorkspaceBind:
			lines = append(lines, l10n.T("Remove the workspace directory with the storage helper's destroy command."))
		default:
			lines = append(lines, l10n.T("Remove the volume storage with the engine."))
		}
	}
	if len(other) > 0 {
		lines = append(lines, l10n.T("Leave the other mounts unless you know nothing else uses them."))
	}
	return lines
}

func mountItem(mount core.RecoveryMount) string {
	switch mount.Type {
	case "volume":
		// An anonymous volume has no name; its host path tells it apart.
		return l10n.F("volume %q at %q", cmp.Or(mount.Name, mount.Source), mount.Destination)
	case "bind":
		return l10n.F("directory %q at %q", mount.Source, mount.Destination)
	}
	return l10n.F("%q mount at %q", mount.Type, mount.Destination)
}

// runRecover runs `mj recover` (Rust's recover; recover is a Go builtin).
func runRecover(ctx context.Context, args recoverArgs) error {
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return err
	}
	defer daemon.Close()
	switch command := args.command.(type) {
	case recoverCommandScan:
		if command.json {
			speakEnglish()
		}
		scan, err := daemon.ScanRecovery(ctx, command.allInstances)
		if err != nil {
			return err
		}
		if command.json {
			encoded, err := core.SerdeJSONPretty(scan)
			if err != nil {
				return err
			}
			fmt.Println(string(encoded))
			return nil
		}
		// An empty scan printed nothing, which reads the same as a command
		// that did not run (F-16).
		if len(scan.Candidates) == 0 {
			if scan.HiddenOtherInstances == 0 {
				fmt.Println(l10n.T("nothing to recover"))
			} else {
				fmt.Println(l10n.T("nothing to recover for this instance"))
			}
		}
		for _, candidate := range scan.Candidates {
			instance := l10n.T("unknown instance")
			if candidate.InstanceID != nil {
				instance = l10n.F("instance %s", *candidate.InstanceID)
				if *candidate.InstanceID == scan.InstanceID {
					instance = l10n.T("this instance")
				}
			}
			metadata := l10n.T("v1 resource; profile and bundle unknown")
			if candidate.Ownership != nil {
				metadata = l10n.T("ownership verified")
			}
			// A worker whose records could not be read is neither a v1
			// resource nor adoptable; the scan's warning says why.
			if candidate.Unread != nil {
				switch candidate.Unread.Record {
				case core.RecoveryRecordOwnership:
					metadata = l10n.T("ownership marker unreadable; cannot be adopted")
				case core.RecoveryRecordWorkspace:
					metadata = l10n.T("ownership verified; workspace record unreadable; cannot be adopted")
				}
			}
			// A resource left behind by a session Mjolnir still tracks
			// cannot be adopted under that session id, so say which of the
			// two recovery actions applies to it.
			if candidate.TrackedSession != nil {
				metadata = l10n.F("left by tracked session in state %s; destroy only", candidate.TrackedSession.AsStr())
			}
			row := []string{candidate.SessionID, candidate.TargetTemplateID, instance, metadata}
			if resource := candidate.Resource(); resource != "" {
				row = append(row, resource)
			}
			printReportLine(strings.Join(row, "\t"))
		}
		guessed := false
		for _, candidate := range scan.Candidates {
			// Only adopting a worker acts on the target and the guess, and
			// neither a tracked session's resource nor a worker whose records
			// could not be read can be adopted.
			if candidate.TrackedSession != nil || candidate.Unread != nil {
				continue
			}
			if len(candidate.OtherTargets) != 0 {
				fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("note: %s", chosenTargetNote(&candidate))))
			}
			if candidate.GuessedWorkspace != "" {
				guessed = true
				warnGuessedWorkspace(candidate.SessionID, candidate.TargetTemplateID, candidate.GuessedWorkspace)
			}
		}
		if guessed {
			fmt.Fprintln(os.Stderr, l10n.T("note: if a target's workspace_prefix has changed, put the old value back before you adopt the worker"))
		}
		if scan.HiddenOtherInstances > 0 {
			fmt.Fprintln(os.Stderr, l10n.Count(scan.HiddenOtherInstances,
				"note: %d worker created by other or unknown instances were not listed; pass --all-instances to include them",
				"note: %d workers created by other or unknown instances were not listed; pass --all-instances to include them",
				scan.HiddenOtherInstances))
		}
		for _, warning := range scan.Warnings {
			fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("warning: %s", warning)))
		}
		return nil
	case recoverCommandAdopt:
		interrupted, stop := signal.NotifyContext(ctx, os.Interrupt)
		defer stop()
		var installed bool
		var mu sync.Mutex
		err := daemon.AdoptRecovery(interrupted, client.RecoveryAdoptionRequest{
			SessionID:    command.session,
			TargetID:     command.target,
			Resource:     command.resource,
			Profile:      command.profile,
			Bundle:       command.bundle,
			AllInstances: command.allInstances,
		}, func(event client.RecoveryAdoptionProgress) {
			switch event := event.(type) {
			case client.RecoveryAdoptionProgressWaiting:
				fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("Waiting for %s.", strings.Join(event.Blockers, "; "))))
				if event.DestroyCommand != nil {
					fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("If the worker never becomes idle, the only way forward is to destroy it: %s", *event.DestroyCommand)))
				}
			case client.RecoveryAdoptionProgressInstalled:
				mu.Lock()
				installed = true
				mu.Unlock()
				fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("adopted worker %s; reattaching", event.SessionID)))
				if event.GuessedWorkspace != "" {
					// The guess is the adoption's own: on a retry the setting can
					// have changed since.
					fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("warning: %s", l10n.F("worker %s recorded no usable workspace. Mjolnir assumed %s, from the workspace_prefix that target %s had when the worker was adopted. If the session was created with another prefix, closing it leaves its real workspace behind.",
						event.SessionID, core.VisiblePath(event.GuessedWorkspace), command.target))))
				}
			}
		})
		if interrupted.Err() != nil && ctx.Err() == nil {
			mu.Lock()
			adopted := installed
			mu.Unlock()
			if adopted {
				return l10n.Errorf("worker adopted; reattaching interrupted; check this instance's session state")
			}
			return l10n.Errorf("adoption outcome unknown: no final reply was received; the install may still complete. Check this instance's session state before retrying recover adopt")
		}
		if err != nil {
			return err
		}
		printReportLine(l10n.F("adopted worker %s", command.session))
		return nil
	case recoverCommandDestroy:
		warnings := newSessionWarnings(ctx)
		defer warnings.close()
		outcome, err := daemon.DestroyRecovery(ctx, command.session, command.target, command.resource, command.confirm, command.allInstances)
		warnings.report(ctx, command.session)
		if err != nil {
			return err
		}
		printReportLine(recoveryDestroyReport(command.session, command.target, outcome))
		return nil
	}
	return nil
}

// chosenTargetNote says that a scan chose the target it lists a worker under,
// and which others it could be.
func chosenTargetNote(candidate *core.RecoveryCandidate) string {
	others := strings.Join(candidate.OtherTargets, ", ")
	if candidate.Ownership == nil {
		return l10n.F("Mjolnir could not tell which target created worker %s. It is listed under %s, the first target that reaches it. Other targets that reach it: %s. Use --target to adopt it through one of those.",
			candidate.SessionID, candidate.TargetTemplateID, others)
	}
	return l10n.F("worker %s was created on target %s, but it is listed under %s, the first target that reaches it. Other targets that reach it: %s. Use --target to adopt it through one of those.",
		candidate.SessionID, core.SanitizeTerminalText(candidate.Ownership.TargetTemplateID), candidate.TargetTemplateID, others)
}

// warnGuessedWorkspace says that a scan assumed a worker's workspace.
func warnGuessedWorkspace(sessionID, targetID, workspace string) {
	fmt.Fprintln(os.Stderr, core.VisibleReport(l10n.F("warning: %s", l10n.F("worker %s recorded no usable workspace. Mjolnir assumes %s, from the current workspace_prefix of target %s. If that setting has changed since the session was created, closing the adopted session leaves its real workspace behind.",
		sessionID, core.VisiblePath(workspace), targetID))))
}

// printSetupInstructions prints mj-setup's host preparation instructions for
// the platform.
func printSetupInstructions(parsed doctorCommand) error {
	instructions := parsed.(doctorCommandInstructions)
	platform := setup.InstructionsPlatformLinux
	if instructions.platform == setupPlatformMacos {
		platform = setup.InstructionsPlatformMacos
	}
	fmt.Print(setup.SetupInstructions(platform))
	return nil
}

// catalogWait is how long doctor waits for the daemon to report one
// profile's catalogue. A profile whose discovery is still running is
// reported as not checked.
const catalogWait = 10 * time.Second

// doctorCatalogs is the catalogues each enabled profile advertises, read
// from a daemon that is already running. Doctor never starts one: it is a
// diagnostic, and the answer "not checked" is accurate when nothing has
// discovered the models.
func doctorCatalogs(ctx context.Context, config *core.Config) setup.Catalogs {
	ids := setup.CatalogProfileIDs(config)
	if len(ids) == 0 {
		return setup.CatalogsRead{Value: map[string]async.Result[core.ProfileConfig]{}}
	}
	connecting, cancel := context.WithTimeout(ctx, catalogWait)
	api, err := apiClientConnectRunning(connecting)
	cancel()
	if err != nil {
		return setup.CatalogsNotChecked{Value: l10n.T("no running Mjolnir daemon reported the models")}
	}
	read := make([]async.Result[core.ProfileConfig], len(ids))
	var reading sync.WaitGroup
	for index, id := range ids {
		reading.Add(1)
		go func() {
			defer reading.Done()
			asking, cancel := context.WithTimeout(ctx, catalogWait)
			defer cancel()
			choices, err := api.models(asking, id, nil, true, false)
			switch {
			case err == nil:
				read[index] = async.Result[core.ProfileConfig]{Value: choices}
			case errors.Is(asking.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
				seconds := uint64(catalogWait / time.Second)
				read[index] = async.Result[core.ProfileConfig]{Err: errors.New(l10n.Count(seconds,
					"its models were still being discovered after %d second",
					"its models were still being discovered after %d seconds", seconds))}
			default:
				read[index] = async.Result[core.ProfileConfig]{Err: err}
			}
		}()
	}
	reading.Wait()
	catalogs := make(map[string]async.Result[core.ProfileConfig], len(ids))
	for index, id := range ids {
		catalogs[id] = read[index]
	}
	return setup.CatalogsRead{Value: catalogs}
}

// doctor runs `mj doctor`'s prerequisite checks and reports them.
func doctor(ctx context.Context, args doctorArgs) error {
	if args.json {
		speakEnglish()
	}
	var executor core.CommandExecutor
	if args.smoke {
		// A multi-gigabyte image pull can legitimately outlast the probe timeout.
		smoke := core.ProcessExecutor{}
		smoke.OnNotice = func(words l10n.Message) { emitTerminalNotice(words.In(l10n.Current())) }
		executor = smoke
	} else {
		executor = setup.ProbeExecutor()
	}
	checks := setup.RunWith(executor, targets.CurrentApplePlatform(executor), setup.DoctorOptions{Smoke: args.smoke})
	// An unreadable configuration is already reported by the checks above.
	if config, err := core.ConfigLoadFrom(core.ConfigPath()); err == nil {
		catalogs := doctorCatalogs(ctx, &config)
		checks = append(checks, setup.CatalogChecks(&config, catalogs)...)
	}
	if api, err := apiClientConnectRunning(ctx); err == nil {
		failures, err := api.profileLoginErrors(ctx)
		if err == nil {
			checks = append(checks, setup.LoginChecks(failures)...)
		} else {
			checks = append(checks, setup.DoctorCheck{
				ID:     "harness.logins",
				Title:  l10n.T("Profile login status"),
				Status: setup.CheckStatusWarning,
				Detail: l10n.F("The running daemon did not report profile login status: %v", err),
			})
		}
	}
	if ancestry, ok := daemonAncestryCheck(ctx); ok {
		checks = append(checks, ancestry)
	}
	if args.json {
		if checks == nil {
			checks = []setup.DoctorCheck{}
		}
		encoded, err := core.SerdeJSONPretty(checks)
		if err != nil {
			return err
		}
		fmt.Println(string(encoded))
	} else if err := setup.RenderHuman(checks, os.Stdout); err != nil {
		return err
	}
	if setup.AllReady(checks) {
		return nil
	}
	return doctorFailure(args.json)
}

// daemonAncestryCheck warns about a running host daemon that is a
// descendant of a session's worker, which stopping that session can stop.
func daemonAncestryCheck(ctx context.Context) (setup.DoctorCheck, bool) {
	daemon, err := client.ConnectManagement(ctx)
	if err != nil {
		return setup.DoctorCheck{}, false
	}
	defer daemon.Close()
	status, err := daemon.Status(ctx)
	if err != nil {
		return setup.DoctorCheck{}, false
	}
	identity, err := daemon.Identity(ctx)
	if err != nil || identity.Placement.Kind != client.DaemonPlacementKindHost {
		return setup.DoctorCheck{}, false
	}
	worker, found := core.FindWorkerAncestor(status.Pid)
	if !found {
		return setup.DoctorCheck{}, false
	}
	return setup.DoctorCheck{
		ID:     "daemon.ancestry",
		Title:  l10n.T("Daemon ancestry"),
		Status: setup.CheckStatusWarning,
		Detail: core.DaemonAncestryWarning(&worker),
	}, true
}

// doctorFailure is doctor's closing error. The human report already prints
// every fix, so its closing line points at them rather than send the user to
// `--json` for the same text.
func doctorFailure(json bool) error {
	if json {
		return errors.New("Mjolnir has fixable prerequisites; follow the `remediation` of each `fixable` check.") //l10n:ignore --json runs in English
	}
	return l10n.Errorf("Mjolnir has fixable prerequisites; follow the remediation lines under each `fixable` check above.")
}

// Rust re-exports mj_core::state::short_id here as the prefix every message
// uses when it names a session; Go callers use core.ShortID.
