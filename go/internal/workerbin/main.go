// Port of mj-worker-bin/src/main.rs.

// Package workerbin is the worker executable's program: its command line
// (cli.go), its stderr logging (logging.go) and the dispatch of each
// command to the worker library. go/cmd/mj-worker installs the build
// identity and calls Main.
//
// Rust's crate is a binary, so all of its items are private; they are
// unexported here, except Main. Rust's `test-hooks` Cargo feature is the
// `testhooks` build tag (feature_testhooks.go). Rust also installs rustls's
// ring provider as the process default; Go's crypto/tls needs no provider.
package workerbin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workermcp"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

// cli is the worker's command line (Rust's clap-derived `Cli`; cli.go
// parses it).
type cli struct {
	// loginEnvironmentReady is the internal handoff: the parent explicitly
	// supplied the clean login snapshot. Hidden and global.
	loginEnvironmentReady bool
	// workerRootLockFD is the descriptor transferred by login-environment
	// re-exec. Hidden and global.
	workerRootLockFD *int32
	// workerAttempt names the crash file the re-exec continues. An argument
	// and not a variable, because the worker's sessions inherit its
	// environment and a worker started from one is an attempt of its own.
	// Hidden and global.
	workerAttempt string
	command       command
}

// command is the top-level subcommand. Rust's enum has the one variant
// commandWorker.
//
//sumtype:decl
type command interface{ isCommand() }

// commandWorker is `mj-worker worker ...`: internal target-side worker
// commands (hidden).
type commandWorker struct{ workerArgs }

func (commandWorker) isCommand() {}

// workerArgs carries the worker subcommand.
type workerArgs struct {
	command workerCommand
}

// authorizedKeysArgs carries the authorized-keys subcommand.
type authorizedKeysArgs struct {
	command authorizedKeysCommand
}

// authorizedKeysCommand is a `worker authorized-keys` subcommand.
//
//sumtype:decl
type authorizedKeysCommand interface{ isAuthorizedKeysCommand() }

// authorizedKeysCommandInstall installs a restricted temporary Move key
// under an exclusive flock.
type authorizedKeysCommandInstall struct {
	path        string
	operationID string
	from        string
	command     string
	publicKey   string
}

// authorizedKeysCommandRemove removes a temporary Move key by its operation
// ID.
type authorizedKeysCommandRemove struct {
	path        string
	operationID string
}

// authorizedKeysCommandReconcile removes stale `mj-move-*` keys not listed
// in `--keep-operation`.
type authorizedKeysCommandReconcile struct {
	path string
	// keepOperations is the repeatable `--keep-operation`.
	keepOperations []string
}

func (authorizedKeysCommandInstall) isAuthorizedKeysCommand()   {}
func (authorizedKeysCommandRemove) isAuthorizedKeysCommand()    {}
func (authorizedKeysCommandReconcile) isAuthorizedKeysCommand() {}

// workerCommand is a `worker` subcommand. Each variant's fields are its
// `--kebab-case` options, in declaration order.
//
//sumtype:decl
type workerCommand interface{ isWorkerCommand() }

// workerCommandInspectRoot inspects a stopped worker root without modifying
// it.
type workerCommandInspectRoot struct {
	root string
	mode string
	// commandIDs is the repeatable `--command-id`.
	commandIDs []string
}

// workerCommandAuthorizedKeys is the locked `~/.ssh/authorized_keys` editor
// for direct Move transfers (hidden).
type workerCommandAuthorizedKeys struct{ authorizedKeysArgs }

// workerCommandExportMoveStream writes a framed Move stream (archive plus an
// optional `.mj/keep/` tar) to stdout (hidden).
type workerCommandExportMoveStream struct {
	archive string
	keepDir *string
	// skip is the repeatable `--skip`.
	skip []string
}

// workerCommandReceiveMoveStream receives and verifies a framed Move stream
// from stdin (hidden).
type workerCommandReceiveMoveStream struct {
	archive        string
	expectedSHA256 string
	keepDir        *string
}

// workerCommandLiveness prints `alive`, `starting` or `dead` for the worker
// that owns a root, decided by the lock on its `worker.lock` (hidden).
type workerCommandLiveness struct {
	root string
}

// workerCommandHolder prints the pid of the worker holding a root's lock, or
// nothing (hidden).
type workerCommandWindowsProbe struct{ root, mode, home, harness, settingsName, startupName, exitName string }
type workerCommandPollSuspendWorker struct {
	root  string
	pid   uint32
	start uint64
}
type workerCommandSuspendOrigins struct {
	root         string
	repositories []string
}
type workerCommandWriteSuspendRecord struct{ root, name, size string }
type workerCommandClearSuspendRecords struct {
	root  string
	names []string
}
type workerCommandReadSuspendRecords struct {
	root  string
	names []string
}
type workerCommandWindowsGit struct{ request string }

// workerCommandWindowsMemorySeed installs one ordered project memory seed.
type workerCommandWindowsMemorySeed struct{ operation, destination, boot, sequence string }

type workerCommandHolder struct {
	root string
}

// workerCommandProbe prints a root's startup and exit records and the pid of
// the worker holding its lock as one observation (hidden).
type workerCommandProbe struct{ root, startupName, exitName string }

// workerCommandStop stops the worker that owns a root and every process it
// started, and returns only when its lock is free and none of them is left
// (hidden).
type workerCommandStop struct {
	root string
	// kill kills at once instead of allowing the TERM grace.
	kill bool
}

// workerCommandQuiesce asks a live worker to stop every process for a
// managed suspend (hidden).
type workerCommandQuiesce struct {
	root      string
	operation string
	checkout  string
	// childSessions is the repeatable `--child-session`.
	childSessions []string
}

// workerCommandIdentityAlive prints `alive` or `dead` for a recorded worker
// process identity in this target's PID namespace (hidden).
type workerCommandIdentityAlive struct {
	pid   uint32
	start uint64
}

// workerCommandGitCache runs one operation on this host's Git clone cache,
// read from stdin (hidden).
type workerCommandGitCache struct{}

// workerCommandFetchCodexCatalog fetches a provider's Codex model catalog from
// this host's network. It reads a core.CodexCatalogRequest from stdin (hidden).
type workerCommandFetchCodexCatalog struct{}

// workerCommandPublicationRefs verifies a repository's origin and returns
// its publication refs (hidden).
type workerCommandPublicationRefs struct{ core.PublicationProbe }

// workerCommandBuildID prints this worker's compatibility identity. The
// controller asks an image's worker this before linking a session to it
// (hidden).
type workerCommandBuildID struct{}

// workerCommandWindowsHostCapacity prints this Windows host's CPU and memory
// use in the lines targets.ParseHostCapacity reads (hidden).
type workerCommandWindowsHostCapacity struct{}

// workerCommandDiscoverConfig discovers profile model choices without
// submitting a prompt. It stops when its standard input closes.
type workerCommandDiscoverConfig struct {
	spec string
}

// workerCommandRun owns an ACP bridge and durable session event log.
type workerCommandRun struct {
	root           string
	config         string
	launchID       string
	launchRevision string
}

// workerCommandPrepareHarness prepares an exact managed harness without
// starting a session worker.
type workerCommandPrepareHarness struct {
	config string
}

// workerCommandEnsureDirectory creates a target directory.
type workerCommandEnsureDirectory struct {
	path          string
	printAbsolute bool
	excludeIn     *string
}

type workerCommandPublishLaunch struct {
	root, operationID, revision, state, buildID, settingsDigest string
}
type workerCommandRevokeLaunch struct{ root, operationID, revision, state string }
type workerCommandCheckMemoryReplica struct{}
type workerCommandReadLaunch struct{ root string }
type workerCommandFinishCutover struct{ root string }
type workerCommandResetRoot struct{ root, mode, profile, revision, state string }

// workerCommandWritePrivateFile atomically installs private bytes from stdin.
type workerCommandWritePrivateFile struct {
	path string
	size string
}

// workerCommandWindowsStore mutates the Windows content-addressed worker store.
type workerCommandWindowsStore struct {
	operation   string
	store       string
	upload      string
	digest      string
	sweepRoot   string
	root        string
	requireRoot bool
}

// workerCommandLaunch launches a detached native worker (Windows only).
type workerCommandLaunch struct {
	root           string //nolint:unused // read in main_windows.go
	config         string //nolint:unused // read in main_windows.go
	launchID       string //nolint:unused // read in main_windows.go
	launchRevision string //nolint:unused // read in main_windows.go
	// acceptEnclosingJob starts the worker inside the job that encloses the
	// launcher when that job does not let a process leave it, instead of
	// failing. A local launch passes it: the daemon that asked shares the job.
	acceptEnclosingJob bool //nolint:unused // read in main_windows.go
}

// workerCommandProxy proxies JSON-lines between stdio and a detached worker.
type workerCommandProxy struct {
	root string
}

// workerCommandAcpSupervisor supervises the ACP bridge process tree for a
// worker daemon.
type workerCommandAcpSupervisor struct {
	spec string
}

// workerCommandResolveSuspendBlockers clears hidden index flags and moves
// eligible external worktrees inside the clone.
type workerCommandResolveSuspendBlockers struct {
	spec string
}

// workerCommandSuspendPreflight runs read-only workspace inventory and an
// optional dry-run size estimate on the target.
type workerCommandSuspendPreflight struct {
	// spec is the preflight specification path, or `-` to read it from
	// standard input.
	spec string
}

// workerCommandWindowsCleanup stops a worker and removes its owned paths.
type workerCommandWindowsCleanup struct {
	root  string
	stop  bool
	paths []string
}

type workerCommandRemoveSubagentReports struct {
	root, expectedRoot string
	children           []string
}

type workerCommandRemoveWorkerRootFile struct{ root, name string }

type workerCommandRemoveRawLaunchRecord struct{ checkout, sessionID string }

type workerCommandRestoreKeepS3 struct{ spec string }

// workerCommandRestoreCheckpoint restores a verified archive into a freshly cloned target.
type workerCommandRestoreCheckpoint struct {
	spec string
	// missingParent restores only missing parent state; it never modifies
	// the checkout or child reports. It conflicts with missingCheckout.
	missingParent   bool
	missingCheckout bool
	// relaySeed is the current controller-owned queue/frontier, for partial
	// parent recovery. It requires missingParent.
	relaySeed *string
}

// workerCommandDiscardQueuedPrompts journals a queue discard while the
// worker is stopped, before any dispatch (hidden).
type workerCommandDiscardQueuedPrompts struct {
	root      string
	sessionID string
	commandID string
}

// workerCommandInstallResource installs one streamed resource directory on a
// remote target.
type workerCommandInstallResource struct {
	destination string
}

// workerCommandUtilMcp serves selective worker utility tools over MCP
// stdio.
type workerCommandUtilMcp struct {
	githubSubscribe bool
	socket          string
	harness         core.HarnessKind
}

// workerCommandMemoryMcp serves project history tools over MCP stdio.
type workerCommandMemoryMcp struct {
	// root is the hidden `--root` (Rust's `_root`), accepted for staged Kimi
	// profiles created by older controllers and ignored.
	root          *string
	historySocket *string
}

// workerCommandMailboxHook drains mailbox events for one harness tool hook.
type workerCommandMailboxHook struct {
	socket string
	// event is one of mailboxHookEvents.
	event string
	// format is one of mailboxHookFormats; `standard` by default.
	format string
}

// workerCommandMailboxRequest exchanges one mailbox lease request for a
// durable harness inbox.
type workerCommandMailboxRequest struct {
	socket string
}

// workerCommandSubagentMcp serves Mjolnir-owned delegation tools over MCP
// stdio.
type workerCommandSubagentMcp struct {
	socket string
	// harness is the harness used to choose the MCP server instructions.
	harness *core.HarnessKind
	// role is `parent` (the default), which serves the delegation tools, or
	// `child`, which serves only `handback`, a child's report to the session
	// that started it.
	role core.SubagentMcpRole
	// agentMailboxesEnabled is the hidden `--agent-mailboxes-enabled
	// <true|false>`, accepted for older launch arguments; true by default.
	agentMailboxesEnabled bool
	// subtleSubagents is `--subtle-subagents <true|false>`, true by default;
	// false when only the straightforward task type is configured: the
	// spawn_worker tool then offers no task type.
	subtleSubagents bool
	// reviewGate is hidden, accepted for configurations written by older
	// workers; the review tools now belong to the `--review-server` server.
	reviewGate bool
	// reviewServer serves the before-push review tools as `mj-review`
	// instead of the delegation tools.
	reviewServer bool
}

// workerCommandDiff summarizes changes or prints a patch for selected paths
// in a session checkout.
type workerCommandDiff struct {
	repository string
	// base is the commit the session started from, when the controller
	// recorded one.
	base *string
	// branch is the session branch, whose reflog names the commit it was
	// created at.
	branch *string
	// sessionID is the session whose launch record in the checkout names the
	// base.
	sessionID *string
	// paths are tracked checkout-relative paths to diff.
	paths []string
	// patch exports the unified patch of all tracked changes.
	patch bool
	// json includes the resolved base and HEAD commit in JSON output.
	json bool
}

// workerCommandBundle writes the session's committed history as a Git
// bundle to standard output.
type workerCommandBundle struct {
	repository string
	// base is the commit the session started from, when the controller
	// recorded one.
	base *string
	// branch is the session branch, whose reflog names the commit it was
	// created at.
	branch *string
}

// workerCommandReadFile writes one file from the session workspace to
// standard output.
type workerCommandReadFile struct {
	root string
	// path is relative to the workspace root.
	path string
}

// workerCommandFetch writes a file, a zip archive of a directory, or a JSON
// listing of either to standard output, after one JSON line naming which it
// is and where it resolved.
type workerCommandFetch struct {
	// path is the file or directory to fetch.
	path string
	// requested is how the caller spelled path, for a refusal.
	requested string
	// encoded says both paths are percent-encoded.
	encoded bool
	// roots is the repeatable `--root`: directories the path may resolve
	// inside.
	roots []string
	// temp also allows this machine's temporary directory.
	temp bool
	mode checkpoint.FetchMode
}

// workerCommandReadLines writes one bounded text slice of a file to
// standard output as JSON, sliced on this target.
type workerCommandReadLines struct {
	// path is the file to read.
	path string
	// requested is how the caller spelled path, for a refusal.
	requested string
	// encoded says both paths are percent-encoded.
	encoded bool
	// roots is the repeatable `--root`: directories the path may resolve
	// inside.
	roots []string
	// temp also allows this machine's temporary directory.
	temp bool
	// startLine and endLine are the 1-based inclusive line range; nil
	// means the first line and the end of the file.
	startLine *uint64
	endLine   *uint64
	// byteOffset skips that many bytes from the start of the start line;
	// nil means 0.
	byteOffset *uint64
}

// workerCommandStoreFetch saves fetched bytes in this target's temporary
// directory.
type workerCommandStoreFetch struct {
	session   string
	source    string
	directory bool
	// length is Rust's usize; it is used as a u64.
	length uint64
}

// workerCommandWriteFile atomically publishes stdin as a file in the
// session workspace.
type workerCommandWriteFile struct {
	root      string
	path      string
	overwrite bool
	// length is the expected input length; when present, premature EOF or
	// trailing bytes must not publish a partial file.
	length *uint64
}

// workerCommandPushBranch pushes the repository's current HEAD to a branch
// on its push remote.
type workerCommandPushBranch struct {
	// root is the worker root containing the session's existing Git
	// authentication.
	root       string
	repository string
	branch     string
	// sessionGitEnvironment marks a request that needs Git to run with the
	// session's Git setup. This worker always does, so it changes nothing;
	// a Windows worker from before #2639 did not, and refuses the unknown
	// option, so the daemon runs the push on its current build instead.
	sessionGitEnvironment bool
	// githubCredential is the core.BranchPushGithubCredential the daemon
	// resolved, or empty for the session's stored token. A worker from
	// before #3156 refuses the option, so the daemon runs the push on its
	// current build instead.
	githubCredential string
}

func (workerCommandInspectRoot) isWorkerCommand()            {}
func (workerCommandAuthorizedKeys) isWorkerCommand()         {}
func (workerCommandExportMoveStream) isWorkerCommand()       {}
func (workerCommandReceiveMoveStream) isWorkerCommand()      {}
func (workerCommandLiveness) isWorkerCommand()               {}
func (workerCommandWindowsGit) isWorkerCommand()             {}
func (workerCommandWindowsMemorySeed) isWorkerCommand()      {}
func (workerCommandPollSuspendWorker) isWorkerCommand()      {}
func (workerCommandSuspendOrigins) isWorkerCommand()         {}
func (workerCommandWriteSuspendRecord) isWorkerCommand()     {}
func (workerCommandClearSuspendRecords) isWorkerCommand()    {}
func (workerCommandReadSuspendRecords) isWorkerCommand()     {}
func (workerCommandWindowsProbe) isWorkerCommand()           {}
func (workerCommandHolder) isWorkerCommand()                 {}
func (workerCommandProbe) isWorkerCommand()                  {}
func (workerCommandStop) isWorkerCommand()                   {}
func (workerCommandQuiesce) isWorkerCommand()                {}
func (workerCommandIdentityAlive) isWorkerCommand()          {}
func (workerCommandBuildID) isWorkerCommand()                {}
func (workerCommandWindowsHostCapacity) isWorkerCommand()    {}
func (workerCommandDiscoverConfig) isWorkerCommand()         {}
func (workerCommandRun) isWorkerCommand()                    {}
func (workerCommandPrepareHarness) isWorkerCommand()         {}
func (workerCommandPublishLaunch) isWorkerCommand()          {}
func (workerCommandFinishCutover) isWorkerCommand()          {}
func (workerCommandCheckMemoryReplica) isWorkerCommand()     {}
func (workerCommandReadLaunch) isWorkerCommand()             {}
func (workerCommandResetRoot) isWorkerCommand()              {}
func (workerCommandRevokeLaunch) isWorkerCommand()           {}
func (workerCommandEnsureDirectory) isWorkerCommand()        {}
func (workerCommandClearWindowsProfile) isWorkerCommand()    {}
func (workerCommandWritePrivateFile) isWorkerCommand()       {}
func (workerCommandWindowsStore) isWorkerCommand()           {}
func (workerCommandLaunch) isWorkerCommand()                 {}
func (workerCommandProxy) isWorkerCommand()                  {}
func (workerCommandAcpSupervisor) isWorkerCommand()          {}
func (workerCommandResolveSuspendBlockers) isWorkerCommand() {}
func (workerCommandSuspendPreflight) isWorkerCommand()       {}
func (workerCommandRestoreKeepS3) isWorkerCommand()          {}
func (workerCommandRestoreCheckpoint) isWorkerCommand()      {}
func (workerCommandWindowsCleanup) isWorkerCommand()         {}
func (workerCommandRemoveSubagentReports) isWorkerCommand()  {}
func (workerCommandRemoveWorkerRootFile) isWorkerCommand()   {}
func (workerCommandRemoveRawLaunchRecord) isWorkerCommand()  {}
func (workerCommandDiscardQueuedPrompts) isWorkerCommand()   {}
func (workerCommandInstallResource) isWorkerCommand()        {}
func (workerCommandUtilMcp) isWorkerCommand()                {}
func (workerCommandMemoryMcp) isWorkerCommand()              {}
func (workerCommandMailboxHook) isWorkerCommand()            {}
func (workerCommandMailboxRequest) isWorkerCommand()         {}
func (workerCommandSubagentMcp) isWorkerCommand()            {}
func (workerCommandDiff) isWorkerCommand()                   {}
func (workerCommandBundle) isWorkerCommand()                 {}
func (workerCommandReadFile) isWorkerCommand()               {}
func (workerCommandFetch) isWorkerCommand()                  {}
func (workerCommandReadLines) isWorkerCommand()              {}
func (workerCommandStoreFetch) isWorkerCommand()             {}
func (workerCommandWriteFile) isWorkerCommand()              {}
func (workerCommandPushBranch) isWorkerCommand()             {}
func (workerCommandGitCache) isWorkerCommand()               {}
func (workerCommandFetchCodexCatalog) isWorkerCommand()      {}
func (workerCommandPublicationRefs) isWorkerCommand()        {}

// mailboxHookEvents are the values `mailbox-hook --event` accepts (clap's
// value_parser list).
var mailboxHookEvents = []string{"PostToolUse", "PostToolBatch", "Stop"}

// mailboxHookFormats are the values `mailbox-hook --format` accepts; the
// first is the default.
var mailboxHookFormats = []string{"standard", "antigravity"}

// testHookEnvironment are the feature-gated test controls the login re-exec
// carries across: the reliability lab's crash hooks run inside the worker
// after that environment-isolating re-exec. Ordinary launcher variables must
// stay excluded. Only a `testhooks` build carries them.
var testHookEnvironment = []string{
	"MJ_CHAOS_ISOLATED",
	"MJ_TEST_HOOK",
	"MJ_TEST_HOOK_DIR",
	"MJ_TEST_GLIDE_ENDPOINT",
}

// givenPaths are the paths `--path` and `--requested-path` name.
func givenPaths(path, requested string, encoded bool) (string, string, error) {
	if !encoded {
		return path, requested, nil
	}
	path, err := core.DecodePath(path)
	if err != nil {
		return "", "", err
	}
	requested, err = core.DecodePath(requested)
	return path, requested, err
}

func writeWorkerExitRecord(root string, reason string) {
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return
	}
	if err := worker.WriteWithRecentLog(root, reason, nil, nil, core.StderrWriter().RecentLog()); err != nil {
		core.DiagnosticStderr("Mjolnir: could not write worker exit record: %v", err)
	}
}

// lastWordsRoot and lastWordsGate are what installWorkerLastWords recorded.
var (
	lastWordsRoot string
	lastWordsGate worker.ExitRecordGate
)

// installWorkerLastWords makes a panic leave its message in root's exit
// record (Rust's panic hook). Go has no process-wide panic hook: the
// goroutine that may panic defers recordWorkerLastWords, which records the
// panic and raises it again. The hook never chains to a default handler
// that writes elsewhere: stderr is a disk-backed worker log.
func installWorkerLastWords(root string, gate worker.ExitRecordGate) {
	lastWordsRoot = root
	lastWordsGate = gate
}

// recordWorkerLastWords is the deferred half of installWorkerLastWords: it
// writes `panic: <message>` to stderr and to the exit record, then panics
// again with the same value.
func recordWorkerLastWords() {
	recovered := recover()
	if recovered == nil {
		return
	}
	reason := "panic: " + core.PanicMessage(recovered)
	core.DiagnosticStderr("panic: %s", core.PanicReport(recovered))
	if lastWordsRoot != "" {
		root := lastWordsRoot
		lastWordsGate.RecordOnceNonblocking(func() { writeWorkerExitRecord(root, reason) })
	}
	panic(recovered)
}

// bootstrapLoginEnvironment cleans the worker itself as well as its
// harnesses: Git and other target-side helpers must not inherit controller
// or build-tool variables either. A command that needs the target's login
// environment re-executes the worker with it (bootstrapLoginEnvironmentReexec)
// and does not return on success; the re-executed process, marked with
// `--login-environment-ready`, adopts its parent's snapshot.
func bootstrapLoginEnvironment(ctx context.Context, parsed *cli, owner *worker.WorkerRootOwner) error {
	if runtime.GOOS == "windows" {
		// Windows workers have no login shell to take the environment from.
		// The commands that start a harness read the account's environment
		// themselves (initializeWindowsEnvironment). A branch push takes the
		// session's Git setup in this process (adoptBranchPushEnvironment).
		if args, ok := parsed.command.(commandWorker); ok {
			if push, ok := args.command.(workerCommandPushBranch); ok {
				return adoptBranchPushEnvironment(ctx, push)
			}
		}
		return nil
	}
	if parsed.loginEnvironmentReady {
		return harnessinstall.InitializeFromParent()
	}
	args := parsed.command.(commandWorker)
	var needsLogin bool
	switch command := args.command.(type) {
	case workerCommandRun:
		launch, err := core.WorkerLaunchConfigRead(command.config)
		if err != nil {
			if owner != nil {
				owner.PrepareCrashOutput("", "")
			}
			return err
		}
		capture, consent := worker.ConsumeWorkerTelemetry(&launch)
		if owner != nil {
			owner.PrepareCrashOutput(capture, consent)
		}
		needsLogin = launch.RunMode != core.WorkerRunModeCheckpointOnly
	case workerCommandPrepareHarness, workerCommandDiscoverConfig, workerCommandDiff, workerCommandBundle, workerCommandPushBranch:
		needsLogin = true
	default:
		return nil
	}
	return bootstrapLoginEnvironmentReexec(ctx, args.command, needsLogin, owner)
}

// adoptBranchPushEnvironment makes this process's environment the one a
// branch push from root runs Git in, as the login re-exec does on Unix: the
// account's, with the session's target settings and Git setup. Git, and the
// session's launchers it finds first on PATH, inherit it.
func adoptBranchPushEnvironment(ctx context.Context, push workerCommandPushBranch) error {
	environment, err := harnessinstall.Discover(ctx)
	if err != nil {
		return err
	}
	if err := applyBranchPushSettings(environment, push, os.Stdin); err != nil {
		return err
	}
	worker.RemovePrivateLaunchSettings(environment)
	keepTestHookEnvironment(environment)
	os.Clearenv()
	for name, value := range environment {
		if err := os.Setenv(name, value); err != nil {
			return fmt.Errorf("set %s for the branch push: %w", name, err)
		}
	}
	return nil
}

// applyBranchPushSettings puts the target settings of the session at
// push.root, its Git setup (worker.AttachSessionGitEnvironment) and the GitHub
// credential the daemon resolved (worker.ApplyBranchPushGithubCredential)
// onto environment. A session whose settings or setup cannot be read pushes
// nothing: Git with the account's own settings could push as the account.
// It runs once per push, so it reads the token from input; a credential-free
// session ignores the credential and never reads it.
func applyBranchPushSettings(environment harnessinstall.LoginEnvironmentEnvironment, push workerCommandPushBranch, input io.Reader) error {
	launch, err := branchExportSettings(push.root)
	if err != nil {
		return fmt.Errorf("load branch export target settings; %s: %w", worker.SessionSetupGuidance, err)
	}
	core.ApplyEnvironmentForTarget(environment, launch.TargetEnvironment, core.ThisMachineOS())
	setup, err := worker.AttachSessionGitEnvironment(push.root, environment, launch.NoGithubCredentials)
	if err != nil {
		return err
	}
	if push.githubCredential == "" || launch.NoGithubCredentials {
		return nil
	}
	credential := core.BranchPushGithubCredential(push.githubCredential)
	var token string
	if credential == core.BranchPushGithubToken {
		bytes, err := io.ReadAll(io.LimitReader(input, core.MaxGithubTokenBytes+1))
		if err != nil {
			return fmt.Errorf("read the branch push's GitHub token: %w", err)
		}
		if token, err = core.ValidateGithubToken(bytes); err != nil {
			return fmt.Errorf("read the branch push's GitHub token: %w", err)
		}
	}
	return worker.ApplyBranchPushGithubCredential(environment, setup, credential, token)
}

func branchExportSettings(root string) (core.WorkerLaunchConfig, error) {
	if err := worker.SettleStandaloneRoot(root); err != nil {
		return core.WorkerLaunchConfig{}, err
	}
	path, err := core.CurrentLocalWorkerSettingsPath(root)
	if err != nil {
		return core.WorkerLaunchConfig{}, err
	}
	return core.WorkerLaunchConfigRead(path)
}

// keepTestHookEnvironment carries the feature-gated test controls
// (testHookEnvironment) from this process into environment.
func keepTestHookEnvironment(environment harnessinstall.LoginEnvironmentEnvironment) {
	if !testHooksFeature {
		return
	}
	for _, name := range testHookEnvironment {
		if value, ok := os.LookupEnv(name); ok {
			environment[name] = value
		}
	}
}

// applyLaunchSettings puts what launch says about its target onto the
// account's environment.
func applyLaunchSettings(environment harnessinstall.LoginEnvironmentEnvironment, launch *core.WorkerLaunchConfig, containerHome string) {
	harnessinstall.ApplyTargetSettings(core.ThisMachineOS(), environment, launch.TargetEnvironment, containerHome)
	if launch.NoGithubCredentials {
		core.RemoveGithubAuthenticationEnvironment(environment)
	}
}

// initializeWindowsEnvironment gives a Windows worker the environment a Unix
// worker gets from its login re-exec: the account's, with launch's settings.
// Without the settings, what a target says about XDG_CONFIG_HOME and
// XDG_DATA_HOME is lost under a harness's staged home (#2253). It does
// nothing on other systems, nor for a checkpoint-only worker, which starts no
// harness.
func initializeWindowsEnvironment(ctx context.Context, launch *core.WorkerLaunchConfig) error {
	if runtime.GOOS != "windows" || launch.RunMode == core.WorkerRunModeCheckpointOnly {
		return nil
	}
	environment, err := harnessinstall.Discover(ctx)
	if err == nil {
		applyLaunchSettings(environment, launch, "")
		worker.RemovePrivateLaunchSettings(environment)
		err = harnessinstall.Initialize(environment)
	}
	if err != nil {
		return fmt.Errorf("initialize worker environment: %w", err)
	}
	return nil
}

// envVars is std::env::vars(): the process environment as name and value.
func envVars() iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		for _, entry := range os.Environ() {
			name, value, _ := strings.Cut(entry, "=")
			if !yield(name, value) {
				return
			}
		}
	}
}

// envMap is the process environment as a map, for helpers that take
// std::env::vars() as one.
func envMap() map[string]string {
	environment := make(map[string]string)
	for name, value := range envVars() {
		environment[name] = value
	}
	return environment
}

// Main is the worker program (Rust's main): it parses the command line,
// takes the root's ownership for `worker run`, runs the command and returns
// the process exit status. A refusal (exportRefused) leaves with
// checkpoint.ExportRefusedExitCode, its reason on standard output (as
// exportRefused.print writes it) and its diagnostic (the reason when it has
// none) on standard error; any other error is logged, recorded in a worker
// run's exit record, printed as Rust's main prints an error, and exits 1.
func Main() int {
	// A Windows session's `gh`, `git`, `git-ssh` and `slopcop` are links of
	// this executable (worker.LauncherName); started under one of those names
	// it is that launcher and nothing else.
	if status, handled := windowsSessionLauncherEntry(os.Args); handled {
		return status
	}
	if name, ok := worker.LauncherName(os.Args[0]); ok {
		return worker.RunLauncher(name, os.Args[1:])
	}
	args := os.Args
	if len(args) >= 3 && args[1] == "worker" && args[2] == "--hel-run" {
		if _, err := fmt.Fprintln(os.Stderr, "hel-run-start"); err != nil {
			return 1
		}
		args = append(append([]string{}, args[:2]...), args[3:]...)
		status := workerMain(args)
		fmt.Fprintf(os.Stderr, "\nhel-run-exit: %d\n", status)
		return status
	}
	return workerMain(args)
}

func workerMain(argv []string) int {
	if testHooksFeature {
		core.EnableTestHooks()
		if os.Getenv("MJ_CHAOS_ISOLATED") == "1" {
			if endpoint, ok := os.LookupEnv("MJ_TEST_GLIDE_ENDPOINT"); ok {
				core.SetTestGlideEndpoint(endpoint)
			}
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "microvm" {
		if err := runMicrovm(); err != nil {
			return reportMainError(err)
		}
		return 0
	}
	if err := installStderrLogging(); err != nil {
		return reportMainError(err)
	}
	parsed, err := parseCli(argv)
	if err != nil {
		var usage *clapError
		if errors.As(err, &usage) {
			return usage.print()
		}
		return reportMainError(err)
	}
	args := parsed.command.(commandWorker)
	if git, ok := args.command.(workerCommandWindowsGit); ok {
		return runGit(git.request)
	}
	if probe, ok := args.command.(workerCommandWindowsProbe); ok {
		status := 0
		if err := runWindowsProbe(probe); err != nil {
			fmt.Fprintln(os.Stderr, core.VisibleReport(err.Error()))
			status = 1
		}
		return status
	}
	if inspect, ok := args.command.(workerCommandInspectRoot); ok {
		return runInspectRoot(inspect)
	}
	if _, ok := args.command.(workerCommandFetchCodexCatalog); ok {
		return runFetchCodexCatalog(os.Stdin, os.Stdout, os.Stderr)
	}
	ctx := context.Background()
	var owner *worker.WorkerRootOwner
	if run, ok := args.command.(workerCommandRun); ok {
		// Exit 75 identifies a launch rejected before startup preparation.
		const launchRejectedExitCode = 75
		revision, revisionErr := strconv.ParseUint(run.launchRevision, 10, 64)
		if run.launchID == "" || revisionErr != nil {
			return launchRejectedExitCode
		}
		owner, err = acquireRootOwner(run.root, parsed.workerRootLockFD, parsed.workerAttempt)
		if errors.Is(err, os.ErrNotExist) {
			return launchRejectedExitCode
		}
		if err != nil {
			return reportMainError(err)
		}
		var stopWatching context.CancelFunc
		ctx, stopWatching, err = core.ContextUntilFixtureOwnerExits(owner.StopFixtureTree)
		if err != nil {
			owner.Release()
			return reportMainError(err)
		}
		defer stopWatching()
		if parsed.loginEnvironmentReady || runtime.GOOS == "windows" {
			if err := os.Unsetenv(core.FixtureOwnerEnv); err != nil {
				owner.Release()
				return reportMainError(err)
			}
		}
		if parsed.workerRootLockFD == nil {
			result, acceptErr := owner.AcceptLaunch(revision, run.launchID, core.WorkerBuildID(), run.config)
			if acceptErr != nil {
				owner.Release()
				return reportMainError(acceptErr)
			}
			if result != worker.LaunchDidAccept {
				owner.Release()
				return launchRejectedExitCode
			}
		}
		worker.SetFencedLaunch(run.launchID)
	}
	// A detached worker's only channel is its root directory, so the exit
	// record has to cover the whole of startup: a panic or an error in the
	// login-environment bootstrap happens before runCommand and would
	// otherwise leave nothing behind at all.
	exitRoot := ""
	if owner != nil {
		exitRoot = owner.Root()
		installWorkerLastWords(exitRoot, owner.ExitGate())
	}
	err = func() error {
		if exitRoot != "" {
			defer recordWorkerLastWords()
			if err := prepareRootOwner(owner, parsed.loginEnvironmentReady); err != nil {
				return err
			}
			if parsed.workerRootLockFD == nil {
				if err := worker.CleanFencedReloadCandidates(exitRoot); err != nil {
					return fmt.Errorf("clean fenced reload candidates: %w", err)
				}
			}
			// The job comes before the startup record, so a failure to
			// create it leaves no stale record of a started worker.
			if err := setupWorkerJob(); err != nil {
				return err
			}
			if err := owner.WriteControlIdentity(); err != nil {
				return err
			}
			worker.RecordStartupStep(exitRoot, "start")
		}
		return runWorker(ctx, parsed, exitRoot, owner)
	}()
	// The exit record is written before the runtime shuts down, and the
	// runtime's blocking work is joined before the root is released (Rust:
	// `record_worker_exit`, then `drop(runtime)`, then the owner's drop). A
	// controller that sees the worker gone reads the record, and a successor
	// may take the root once the lock is free, so no work of this worker may
	// still run by then. Errors from the worker run itself are recorded
	// before its clients are disconnected; this covers the rest, serialized
	// through the same exit gate.
	if owner != nil {
		recordWorkerExit(owner, err)
	}
	shutdownWorkerRuntime()
	if refusal, ok := err.(core.PublicationRefusal); ok {
		return int(refusal)
	}
	if _, discovery := args.command.(workerCommandDiscoverConfig); discovery && err != nil {
		// The caller reads stdout for the reason it may show; the log on
		// stderr stays diagnostics. Discovery leaves with this reason alone,
		// not the error report every other command's failure prints.
		core.DiagnosticStdout("%v", err)
		_ = os.Stdout.Sync()
		return 1
	}
	if errors.Is(err, workerstore.ErrWindowsStoreDigestMismatch) {
		core.DiagnosticStderr("%v", err)
		return workerstore.WindowsStoreDigestMismatchExitCode
	}
	var refused exportRefused
	if errors.As(err, &refused) {
		// A refusal is a precondition the caller can fix, so it leaves the
		// process with its own exit code and the reason; the daemon turns
		// that pair into a 409 rather than a 500. The reason goes to
		// standard output, in words the daemon puts in each reader's
		// language, which carries nothing else now, because standard
		// error also carries this process's log. Standard error carries the
		// refusal's diagnostic, such as Git's output, for the daemon's log,
		// and the reason itself when there is none, for a daemon that
		// predates reading it from standard output.
		if err := refused.print(core.StdoutLine, core.StderrLine); err != nil {
			return reportMainError(err)
		}
		return checkpoint.ExportRefusedExitCode
	}
	// Rust drops the root's ownership as main returns, before it reports.
	if owner != nil {
		owner.Release()
	}
	if err != nil {
		return reportMainError(err)
	}
	return 0
}

// workerAwaitGrace is how long the worker's exit waits for guarded awaits
// (core.BlockOn calls) to return before the runtime shuts down; it is the
// grace internal/cli gives every command (runtimeShutdownGrace).
const workerAwaitGrace = 5 * time.Second

// shutdownWorkerRuntime joins the blocking work this process started through
// core.SpawnBlocking (Rust: dropping the Tokio runtime, which waits for it
// without a bound) so none of it runs once the root is released. A write or
// fsync still running would otherwise race a successor that takes the root.
func shutdownWorkerRuntime() {
	report := core.Shutdown(core.CurrentRuntime(), core.BlockingWorkAwait{}, workerAwaitGrace)
	if report.AwaitsLeft > 0 {
		slog.Warn("the worker's runtime shut down with blocking awaits still running", "awaits_left", report.AwaitsLeft)
	}
}

// recordWorkerExit writes the worker's exit record for result, unless one
// was already written. An exportRefused is a precondition the caller can
// fix and has its own exit path, so it leaves no record.
func recordWorkerExit(owner *worker.WorkerRootOwner, result error) {
	var refused exportRefused
	switch {
	case result == nil:
		owner.ExitGate().RecordOnce(func() { writeWorkerExitRecord(owner.Root(), "worker stopped") })
	case errors.As(result, &refused):
	default:
		owner.RecordExitError(result)
	}
}

// runInspectRoot answers `worker inspect-root` on standard output, before any
// runtime starts or any root is owned: the JSON the inspection produced, or
// an `error` object with the status the caller reads (a root a live worker
// holds leaves with worker.InspectRootInUseExitCode).
func runInspectRoot(inspect workerCommandInspectRoot) int {
	// println! panics when standard output cannot be written; here the
	// failure is reported and is the exit status.
	finish := func(data []byte, status int) int {
		if err := writeStdout(append(data, '\n')); err != nil {
			return reportMainError(err)
		}
		return status
	}
	object := func(value any) []byte {
		encoded, err := serdeJSON(value)
		if err != nil {
			panic(err)
		}
		return encoded
	}
	result, err := worker.InspectRoot(inspect.root, inspect.mode, inspect.commandIDs)
	var unsupported worker.InspectUnsupportedError
	switch {
	case err == nil:
		return finish(result, 0)
	case errors.Is(err, worker.ErrInspectRootInUse):
		return finish(object(struct {
			Error string `json:"error"`
		}{"root_in_use_by_live_worker"}), worker.InspectRootInUseExitCode)
	case errors.As(err, &unsupported):
		return finish(object(struct {
			Error         string `json:"error"`
			FormatVersion uint32 `json:"format_version"`
		}{"unsupported_schema_version", unsupported.Version}), 1)
	default:
		return finish(object(struct {
			Error string `json:"error"`
		}{err.Error()}), 1)
	}
}

// reportMainError prints err as Rust prints the error a `main` returns
// (core.MainErrorReport) and returns the exit status 1.
func reportMainError(err error) int {
	_, _ = io.WriteString(os.Stderr, core.MainErrorReport(err))
	return 1
}

// workerRuntimeThreads is the number of threads that run Go code at once in
// every `hel worker` process (Rust's Tokio worker threads). The default is
// one per visible CPU, so on a 96-CPU host with no `--cpus` limit each of a
// session's five worker processes held about 96 threads. With sub-agents
// that filled the container's pids limit and killed the parent's harness.
// These processes mostly relay messages and wait on I/O, so a few threads
// are enough whatever the host size. Go applies it as GOMAXPROCS.
const workerRuntimeThreads = 4

// runWorker bootstraps the login environment and runs the command.
// exitRoot is the worker root whose exit record covers startup, or empty
// when the command is not `worker run`.
func runWorker(ctx context.Context, parsed *cli, exitRoot string, owner *worker.WorkerRootOwner) error {
	// Rust records this step and recovers a committed reload only on Unix.
	if exitRoot != "" && runtime.GOOS != "windows" {
		worker.RecordStartupStep(exitRoot, core.WorkerStartupStepLoginEnvironment)
	}
	switch parsed.command.(commandWorker).command.(type) {
	case workerCommandDiscoverConfig, workerCommandPrepareHarness:
		// The daemon closes stdin when it stops waiting for this command.
		// Commands that re-exec for login keep stdin and watch it again.
		var stop context.CancelFunc
		ctx, stop = core.ContextUntilInputCloses(ctx, os.Stdin)
		defer stop()
		// Installer locks, downloads and commands watch the preparation's
		// token, not the context.
		ctx = core.WithPreparationCancellation(ctx, ctx)
	default:
	}
	if err := bootstrapLoginEnvironment(ctx, parsed, owner); err != nil {
		return fmt.Errorf("initialize worker environment: %w", err)
	}
	if exitRoot != "" {
		worker.RecordStartupStep(exitRoot, "runtime")
	}
	runtime.GOMAXPROCS(workerRuntimeThreads)
	return runCommand(ctx, parsed.command, owner)
}

// runCommand dispatches one parsed command to the worker library.
func runCommand(ctx context.Context, parsed command, owner *worker.WorkerRootOwner) error {
	args := parsed.(commandWorker)
	switch command := args.command.(type) {
	case workerCommandInspectRoot, workerCommandWindowsProbe, workerCommandWindowsGit:
		panic("inspection is handled before runtime startup")
	case workerCommandFetchCodexCatalog:
		panic("the catalog fetch is handled before runtime startup")
	case workerCommandRun:
		worker.LeadProcessGroup()
		if err := startOrphanReaper(); err != nil {
			return err
		}
		// Main defers the panic record and writes the exit record for every
		// error this returns.
		if owner == nil {
			return errors.New("worker run has no root ownership")
		}
		launch, err := core.WorkerLaunchConfigRead(command.config)
		if err != nil {
			owner.PrepareCrashOutput("", "")
			return err
		}
		capture, consent := worker.ConsumeWorkerTelemetry(&launch)
		owner.PrepareCrashOutput(capture, consent)
		defer telemetry.StartWorkerLogs(owner.Root(), capture, consent)()
		if err := initializeWindowsEnvironment(ctx, &launch); err != nil {
			return err
		}
		return worker.RunDaemonOwned(ctx, owner, launch)
	case workerCommandPrepareHarness:
		launch, err := core.WorkerLaunchConfigRead(command.config)
		if err != nil {
			return err
		}
		if err := initializeWindowsEnvironment(ctx, &launch); err != nil {
			return err
		}
		return worker.PrepareManagedHarness(ctx, launch)
	case workerCommandClearWindowsProfile:
		return core.ClearWindowsProfile(command.home, command.clear, command.protected)
	case workerCommandRemoveSubagentReports:
		return core.RemoveSubagentReports(command.root, command.expectedRoot, command.children)
	case workerCommandRemoveWorkerRootFile:
		return core.RemoveWorkerRootFile(command.root, command.name)
	case workerCommandEnsureDirectory:
		if command.printAbsolute || command.excludeIn != nil {
			absolute, err := core.PrepareSubagentReportDirectory(command.path, command.excludeIn)
			if err != nil {
				return err
			}
			if command.printAbsolute {
				_, err = fmt.Fprintln(os.Stdout, absolute)
				return err
			}
			return nil
		}
		return core.CreateOwnerOnlyDirectory(command.path)
	case workerCommandCheckMemoryReplica:
		var check worker.MemoryReplicaCheck
		if err := json.NewDecoder(os.Stdin).Decode(&check); err != nil {
			return err
		}
		if check.Intact() {
			return writeStdout([]byte("intact\n"))
		}
		return nil
	case workerCommandReadLaunch:
		record, err := worker.ReadLaunchRecord(command.root)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(record)
	case workerCommandFinishCutover:
		result, err := worker.FinishCutover(command.root)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, result)
		return err
	case workerCommandResetRoot:
		revision, err := strconv.ParseUint(command.revision, 10, 64)
		if err != nil {
			return err
		}
		result, err := worker.ResetRoot(command.root, worker.RootReset{Mode: command.mode, PreviousProfileRoot: command.profile, ExpectedRevision: revision, ExpectedState: worker.LaunchState(command.state)})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, result)
		return err
	case workerCommandPublishLaunch:
		revision, err := strconv.ParseUint(command.revision, 10, 64)
		if err != nil {
			return err
		}
		settings, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		result, err := worker.PublishSettingsLaunch(command.root, revision, worker.LaunchState(command.state), command.operationID, command.buildID, settings, command.settingsDigest)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, result)
		return err
	case workerCommandRevokeLaunch:
		revision, err := strconv.ParseUint(command.revision, 10, 64)
		if err != nil {
			return err
		}
		result, err := worker.RevokeLaunch(command.root, revision, worker.LaunchState(command.state), command.operationID)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, result)
		return err
	case workerCommandWritePrivateFile:
		return writePrivateFile(command.path, command.size, os.Stdin)
	case workerCommandWindowsStore:
		return windowsWorkerStore(command)
	case workerCommandWindowsMemorySeed:
		sequence, err := strconv.ParseUint(command.sequence, 10, 64)
		if err != nil {
			return fmt.Errorf("parse project memory seed sequence: %w", err)
		}
		return core.WindowsMemorySeed(command.operation, command.destination, command.boot, sequence, os.Stdin)
	case workerCommandLaunch:
		return launchDetachedWorker(command)
	case workerCommandProxy:
		return worker.Proxy(ctx, command.root)
	case workerCommandDiscoverConfig:
		data, err := os.ReadFile(command.spec)
		if err != nil {
			return err
		}
		var spec core.ProfileProbeSpec
		if err := json.Unmarshal(data, &spec); err != nil {
			return err
		}
		config, err := worker.DiscoverProfileConfig(ctx, spec)
		if err != nil {
			return err
		}
		return printJSONLine(config)
	case workerCommandAcpSupervisor:
		spec, err := worker.AcpSupervisorSpecRead(command.spec)
		if err != nil {
			return err
		}
		return finishAcpSupervisor(worker.RunACPSupervisor(ctx, spec))
	case workerCommandAuthorizedKeys:
		switch keys := command.command.(type) {
		case authorizedKeysCommandInstall:
			return worker.InstallKey(keys.path, keys.operationID, keys.from, keys.command, keys.publicKey)
		case authorizedKeysCommandRemove:
			_, err := worker.RemoveKey(keys.path, keys.operationID)
			return err
		case authorizedKeysCommandReconcile:
			keep := make(map[string]struct{}, len(keys.keepOperations))
			for _, operation := range keys.keepOperations {
				keep[operation] = struct{}{}
			}
			removed, err := worker.ReconcileKeys(keys.path, keep)
			if err != nil {
				return err
			}
			return writeStdout([]byte(strconv.Itoa(removed) + "\n"))
		}
	case workerCommandExportMoveStream:
		stdout := bufio.NewWriter(os.Stdout)
		if _, err := checkpoint.WriteMoveStream(stdout, command.archive, command.keepDir, command.skip); err != nil {
			return err
		}
		return flushStdout(stdout)
	case workerCommandReceiveMoveStream:
		receipt, err := checkpoint.ReceiveMoveStream(bufio.NewReader(os.Stdin), command.archive, command.expectedSHA256, command.keepDir)
		if err != nil {
			return err
		}
		return printJSONLine(receipt)
	case workerCommandLiveness:
		liveness, err := worker.WorkerStopLiveness(command.root)
		if err != nil {
			return err
		}
		return writeStdout([]byte(liveness.Token() + "\n"))
	case workerCommandHolder:
		pid, ok, err := worker.Holder(command.root)
		if err != nil {
			return err
		}
		if ok {
			return writeStdout([]byte(strconv.FormatUint(uint64(pid), 10) + "\n"))
		}
		return nil
	case workerCommandProbe:
		return runProbe(command)
	case workerCommandStop:
		grace := worker.TermGrace
		if command.kill {
			grace = 0
		}
		return worker.WorkerStopStop(command.root, grace)
	case workerCommandQuiesce:
		return requestQuiesce(command.root, command.operation, command.checkout, command.childSessions)
	case workerCommandPollSuspendWorker:
		result, err := core.PollSuspendWorker(command.root, core.WorkerIdentity{Pid: command.pid, Start: command.start}, true)
		if err != nil {
			return err
		}
		token := "dead"
		if result.Alive {
			token = "alive"
		}
		frame := targets.AppendSuspendProbe(nil, "alive", []byte(token), 0)
		if result.Alive {
			var body []byte
			status := 44
			if result.Progress != nil {
				body, err = core.SerdeJSON(result.Progress)
				if err != nil {
					return err
				}
				status = 0
			}
			frame = targets.AppendSuspendProbe(frame, "progress", body, status)
		}
		return writeStdout(frame)
	case workerCommandSuspendOrigins:
		result, err := core.ReadSuspendOrigins(command.root, command.repositories)
		if err != nil {
			return err
		}
		status := 0
		if result.NotAccepted {
			status = 44
		}
		frame := targets.AppendSuspendProbe(nil, "accepted", nil, status)
		for i, origin := range result.Origins {
			status = 1
			body := []byte(nil)
			if origin {
				status = 0
				body = []byte("origin")
			}
			frame = targets.AppendSuspendProbe(frame, fmt.Sprintf("origin%d", i), body, status)
		}
		return writeStdout(frame)
	case workerCommandWriteSuspendRecord:
		size, err := strconv.ParseUint(command.size, 10, 64)
		if err != nil {
			return err
		}
		body, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		if uint64(len(body)) != size {
			return errors.New("suspend record input length mismatch")
		}
		return core.WriteSuspendRecord(command.root, command.name, body)
	case workerCommandClearSuspendRecords:
		return core.ClearSuspendRecords(command.root, command.names)
	case workerCommandReadSuspendRecords:
		records, err := core.ReadSuspendRecords(command.root, command.names)
		if err != nil {
			return err
		}
		var frame []byte
		for i, record := range records {
			status := 44
			var body []byte
			if record != nil {
				status = 0
				body = *record
			}
			frame = targets.AppendSuspendProbe(frame, command.names[i], body, status)
		}
		return writeStdout(frame)
	case workerCommandIdentityAlive:
		alive, err := core.WorkerIdentity{Pid: command.pid, Start: command.start}.IsAlive()
		if err != nil {
			return err
		}
		if alive {
			return writeStdout([]byte("alive\n"))
		}
		return writeStdout([]byte("dead\n"))
	case workerCommandBuildID:
		return writeStdout([]byte(core.WorkerBuildID() + "\n"))
	case workerCommandWindowsHostCapacity:
		return runWindowsHostCapacity()
	case workerCommandGitCache:
		return buildcache.RunGitCacheHelper(os.Stdin)
	case workerCommandPublicationRefs:
		const failure = "publication refs failed"
		reader := bufio.NewReader(os.Stdin)
		input, err := reader.ReadString(0)
		if err != nil {
			return errors.New(failure)
		}
		// After the origin, EOF means the controller stopped waiting.
		ctx, stopInput := core.ContextUntilInputCloses(ctx, reader)
		defer stopInput()
		ctx, stopSignals := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stopSignals()
		executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
		refs, err := command.Run(executor, strings.TrimSuffix(input, "\x00"))
		if err != nil {
			var refusal core.PublicationRefusal
			if errors.As(err, &refusal) {
				return refusal
			}
			return errors.New(failure)
		}
		if err := writeStdout(refs); err != nil {
			return errors.New(failure)
		}
		return nil
	case workerCommandResolveSuspendBlockers:
		result, err := worker.ResolveSuspendBlockersFromSpecFile(command.spec)
		if err != nil {
			return err
		}
		return printJSONLine(result)
	case workerCommandSuspendPreflight:
		result, err := worker.SuspendPreflightFromSpecFile(command.spec)
		if err != nil {
			return err
		}
		return printJSONLine(result)
	case workerCommandWindowsCleanup:
		return worker.WindowsCleanup(command.root, command.stop, command.paths)
	case workerCommandRemoveRawLaunchRecord:
		return worker.RemoveRawLaunchRecord(command.checkout, command.sessionID)
	case workerCommandRestoreKeepS3:
		return worker.RestoreKeepS3Command(ctx, command.spec)
	case workerCommandRestoreCheckpoint:
		switch {
		case command.missingParent:
			return worker.RestoreMissingFromSpecFile(command.spec, command.relaySeed)
		case command.missingCheckout:
			return worker.RestoreCheckoutFromSpecFile(command.spec)
		default:
			return worker.RestoreFromSpecFile(command.spec)
		}
	case workerCommandDiscardQueuedPrompts:
		return worker.DiscardQueuedPromptsBeforeStart(command.root, command.sessionID, command.commandID)
	case workerCommandInstallResource:
		return checkpoint.InstallResourceStream(os.Stdin, command.destination)
	case workerCommandUtilMcp:
		return workermcp.UtilMCPServeStdio(command.socket, command.harness, command.githubSubscribe)
	case workerCommandMemoryMcp:
		return workermcp.MemoryMCPRunMCPStdio(command.historySocket)
	case workerCommandMailboxHook:
		format := worker.HookOutputFormatStandard
		if command.format == "antigravity" {
			format = worker.HookOutputFormatAntigravity
		}
		return worker.MailboxHookRunWithFormat(command.socket, command.event, format)
	case workerCommandMailboxRequest:
		return worker.MailboxHookRequest(command.socket)
	case workerCommandSubagentMcp:
		if command.reviewServer {
			return workermcp.RunReviewMCPStdio(command.socket, command.harness, command.role)
		}
		return workermcp.SubagentMCPRunMCPStdio(command.socket, command.harness, command.role, workermcp.ParentTools{
			Oracle:               false,
			SubtleSubagents:      command.subtleSubagents,
			OrchestratorsEnabled: false,
		})
	case workerCommandDiff:
		if command.base == nil && command.sessionID != nil {
			base, failure := checkpoint.SessionLaunchBase(checkpoint.SystemGit{}, command.repository, *command.sessionID)
			if failure != nil {
				return exportError(failure)
			}
			command.base = &base
		}
		if command.patch {
			patch, failure := checkpoint.SessionDiffPatchBytes(checkpoint.SystemGit{}, command.repository, command.base, command.branch)
			if failure != nil {
				return exportError(failure)
			}
			return writeStdout(patch)
		}
		result, failure := checkpoint.SessionDiffDetails(checkpoint.SystemGit{}, command.repository, command.base, command.branch, command.paths)
		if failure != nil {
			return exportError(failure)
		}
		if command.json {
			data, err := serdeJSON(result)
			if err != nil {
				return err
			}
			return writeStdout(data)
		}
		return writeStdout([]byte(result.Diff))
	case workerCommandBundle:
		// A checkout that recorded no launch base is bundled against what
		// its origin already has, as a suspended session's is.
		bundle, failure := checkpoint.SessionBundleBytes(checkpoint.SystemGit{}, command.repository, command.base, command.branch, true, nil)
		if failure != nil {
			return exportError(failure)
		}
		return writeStdout(bundle)
	case workerCommandReadFile:
		data, err := checkpoint.ReadSessionFile(command.root, command.path)
		if err != nil {
			return exportError(err)
		}
		return writeStdout(data)
	case workerCommandFetch:
		if reason := command.mode.InvalidReason(); !reason.IsZero() {
			return fmt.Errorf("fetch: %s", reason.English())
		}
		path, requested, err := givenPaths(command.path, command.requested, command.encoded)
		if err != nil {
			return err
		}
		spool, err := checkpoint.CreateFetchSpool()
		if err != nil {
			return err
		}
		fetched, err := checkpoint.FetchSessionPath(path, requested, command.roots, sharedTempDirs(command.temp), command.mode, spool)
		if err != nil {
			return exportError(err)
		}
		defer fetched.Close() //nolint:errcheck // anonymous spool already read back; closing discards it
		if err := core.ReachTestHook("fetch_source_ready"); err != nil {
			return err
		}
		stdout := bufio.NewWriter(os.Stdout)
		if _, err := fetched.WriteTo(stdout); err != nil {
			return err
		}
		return flushStdout(stdout)
	case workerCommandReadLines:
		path, requested, err := givenPaths(command.path, command.requested, command.encoded)
		if err != nil {
			return err
		}
		var byteOffset uint64
		if command.byteOffset != nil {
			byteOffset = *command.byteOffset
		}
		result, err := checkpoint.ReadSessionLines(path, requested, command.roots, sharedTempDirs(command.temp), command.startLine, command.endLine, byteOffset)
		if err != nil {
			return exportError(err)
		}
		data, err := serdeJSON(result)
		if err != nil {
			return err
		}
		return writeStdout(data)
	case workerCommandStoreFetch:
		kind := checkpoint.FetchedKindFile
		if command.directory {
			kind = checkpoint.FetchedKindDirectory
		}
		saved, err := checkpoint.FetchedPathStore(kind, command.source, os.TempDir(), command.session, command.length, os.Stdin)
		if err != nil {
			return err
		}
		data, err := serdeJSON(saved)
		if err != nil {
			return err
		}
		return writeStdout(data)
	case workerCommandWriteFile:
		if _, err := checkpoint.WriteSessionFileFromReader(command.root, command.path, os.Stdin, command.length, command.overwrite); err != nil {
			return exportError(err)
		}
		return nil
	case workerCommandPushBranch:
		pushed, failure := checkpoint.PushBranch(checkpoint.SystemGit{}, command.repository, command.branch)
		if failure != nil {
			var token string
			// A hook's output in the error may hold the push's token. On Unix
			// the parent read it from stdin before the re-exec, so it is here
			// only as GH_TOKEN.
			if command.githubCredential == string(core.BranchPushGithubToken) {
				token = os.Getenv("GH_TOKEN")
			}
			return pushError(failure, token)
		}
		return printJSONLine(pushed)
	}
	return fmt.Errorf("unhandled worker command %T", args.command)
}

// flushStdout flushes a buffered standard output.
func flushStdout(stdout *bufio.Writer) error {
	if err := stdout.Flush(); err != nil {
		return fmt.Errorf("flush standard output: %w", err)
	}
	return nil
}

// exportRefused is a precondition an export could not meet, carried out of
// runCommand so Main can answer with checkpoint.ExportRefusedExitCode. The
// message is what the caller reads; the diagnostic, when there is one, is
// the detail behind it that only the daemon's log keeps.
type exportRefused struct {
	message    string
	words      l10n.Message
	diagnostic string
}

func (e exportRefused) Error() string { return e.message }

// print writes the refusal for the daemon: on stdout one line, the JSON
// object {"refusal": <l10n.Message>} when it has words (the message as text
// otherwise, as a snapshot refusal has it), and on stderr the diagnostic, or
// the message when there is none.
func (e exportRefused) print(stdout, stderr func(string)) error {
	line := e.message
	if !e.words.IsZero() {
		encoded, err := json.Marshal(struct {
			Refusal l10n.Message `json:"refusal"`
		}{e.words})
		if err != nil {
			return fmt.Errorf("encode export refusal: %w", err)
		}
		line = string(encoded)
	}
	stdout(line)
	if e.diagnostic != "" {
		stderr(e.diagnostic)
	} else {
		stderr(e.message)
	}
	return nil
}

// wordedRefusal is the refusal words says, with diagnostic, when set, as
// the detail only the daemon's log keeps.
func wordedRefusal(words l10n.Message, diagnostic error) exportRefused {
	refusal := exportRefused{message: words.English(), words: words}
	if diagnostic != nil {
		refusal.diagnostic = diagnostic.Error()
	}
	return refusal
}

// exportError turns a checkpoint.SessionExportError into the worker's
// error: a refusal becomes exportRefused, a failure its cause.
func exportError(err error) error {
	var refused checkpoint.SessionExportErrorRefused
	if errors.As(err, &refused) {
		return wordedRefusal(refused.Words, refused.Err)
	}
	var failed checkpoint.SessionExportErrorFailed
	if errors.As(err, &failed) {
		return failed.Err
	}
	return err
}

// pushError turns a checkpoint.PushBranchError into the worker's error: a
// missing remote, an invalid branch, a folder in no repository and a remote
// branch that has commits the session lacks are refusals; a push that ran
// and failed otherwise stays an ordinary error.
func pushError(err checkpoint.PushBranchError, token string) error {
	// Git's output, which holds the hooks' output, may hold token, the
	// push's GitHub token: a hook can print its environment. The redacted
	// error keeps no cause that Unwrap could still reach.
	diagnostic := func(cause error) error {
		if cause == nil || token == "" {
			return cause
		}
		return errors.New(strings.ReplaceAll(cause.Error(), token, "[redacted]"))
	}
	switch err := err.(type) {
	case nil:
		return nil
	case checkpoint.PushBranchErrorNoRemote:
		return wordedRefusal(err.Words(), nil)
	case checkpoint.PushBranchErrorInvalidBranch:
		return wordedRefusal(err.Words(), nil)
	case checkpoint.PushBranchErrorNotInRepository:
		return wordedRefusal(err.Words(), nil)
	case checkpoint.PushBranchErrorNonFastForward:
		return wordedRefusal(err.Words(), diagnostic(err.Err))
	case checkpoint.PushBranchErrorFailed:
		return diagnostic(err.Err)
	default:
		return err
	}
}

// sessionTempDirFile is the file name, beside the installed `hel`, of the
// session temporary directory.
const sessionTempDirFile = "session-temp-dir"

// recordedSessionTempDir is the session temporary directory recorded next to
// this worker binary.
//
// `argv[0]` is `{worker root}/hel` even when that path is a symlink. The
// file is absent when an older worker started the session.
func recordedSessionTempDir() (string, bool) {
	if len(os.Args) == 0 {
		return "", false
	}
	parent, ok := pathParent(os.Args[0])
	if !ok {
		return "", false
	}
	// SSH and EC2 targets launch `.local/share/hel/workers/<id>/hel` relative
	// to the directory the command runs in, so resolve a relative parent
	// against it. An empty parent means `hel` came from a `PATH` search:
	// there is no worker root to read, and the working directory must not
	// stand in for it.
	var installDir string
	switch {
	case filepath.IsAbs(parent):
		installDir = parent
	case parent == "":
		return "", false
	default:
		workingDirectory, err := os.Getwd()
		if err != nil {
			return "", false
		}
		// Joined as written, as Rust's `Path::join` does: cleaning a `..`
		// away would name another directory when a component is a symlink.
		installDir = core.Join(workingDirectory, parent)
	}
	text, err := os.ReadFile(core.Join(installDir, sessionTempDirFile))
	if err != nil || !utf8.Valid(text) {
		return "", false
	}
	if len(text) == 0 {
		return "", false
	}
	return string(text), true
}

// sharedTempDirs is what `--temp` allows: the session's temporary directory,
// this process's, and `/tmp`. An older worker recorded none for the session.
func sharedTempDirs(allowed bool) []string {
	if !allowed {
		return nil
	}
	var directories []string
	if sessionTemp, ok := recordedSessionTempDir(); ok {
		directories = append(directories, sessionTemp)
	}
	directories = append(directories, os.TempDir())
	if runtime.GOOS != "windows" {
		directories = append(directories, "/tmp")
	}
	return directories
}

// pathParent is Rust's `Path::parent`: the path without its last component,
// empty for a single relative component, and absent for an empty path or one
// that ends in its root or prefix.
func pathParent(path string) (string, bool) {
	volume := filepath.VolumeName(path)
	rest := path[len(volume):]
	end := len(rest)
	for end > 0 && os.IsPathSeparator(rest[end-1]) {
		end--
	}
	if end == 0 {
		return "", false
	}
	for end > 0 && !os.IsPathSeparator(rest[end-1]) {
		end--
	}
	for end > 1 && os.IsPathSeparator(rest[end-1]) {
		end--
	}
	return volume + rest[:end], true
}

// writeStdout writes an export payload to standard output unchanged. A diff
// and a file are bytes the caller reassembles, so nothing may add or trim a
// newline. Go's standard output is unbuffered, so there is nothing to flush.
func writeStdout(data []byte) error {
	if _, err := os.Stdout.Write(data); err != nil {
		return fmt.Errorf("write to standard output: %w", err)
	}
	return nil
}

// printJSONLine is `println!("{}", serde_json::to_string(&value)?)`.
func printJSONLine(value any) error {
	data, err := serdeJSON(value)
	if err != nil {
		return err
	}
	return writeStdout(append(data, '\n'))
}

// serdeJSON is serde_json::to_vec: encoding/json's output without its HTML
// escapes (`<`, `>`, `&`, U+2028 and U+2029 stay as written).
func serdeJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	encoded := bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
	// encoding/json always escapes U+2028 and U+2029; serde_json writes
	// them as they are. Every backslash in the output starts an escape, so
	// walking escape by escape finds exactly those two.
	if !bytes.Contains(encoded, []byte(`\u202`)) {
		return encoded, nil
	}
	out := make([]byte, 0, len(encoded))
	for index := 0; index < len(encoded); index++ {
		if encoded[index] != '\\' || index+1 >= len(encoded) {
			out = append(out, encoded[index])
			continue
		}
		if rest := encoded[index+1:]; bytes.HasPrefix(rest, []byte("u2028")) || bytes.HasPrefix(rest, []byte("u2029")) {
			out = utf8.AppendRune(out, rune(0x2020+int(rest[4]-'0')))
			index += 5
			continue
		}
		out = append(out, encoded[index], encoded[index+1])
		index++
	}
	return out, nil
}
