// Port of mj-controller/src/controller/network_git.rs.

// Git initialization for independent, network-backed session checkouts.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// rustStrLines is Rust's `str::lines`: lines end at `\n` or `\r\n`, and a
// final line ending adds no empty line.
func rustStrLines(text string) []string {
	var lines []string
	for text != "" {
		line := text
		rest := ""
		if index := strings.IndexByte(text, '\n'); index >= 0 {
			line = strings.TrimSuffix(text[:index], "\r")
			rest = text[index+1:]
		}
		lines = append(lines, line)
		text = rest
	}
	return lines
}

// networkGitRunners are the ways Rust's `initialize_workspace` and
// `verify_history_cutoff_workspace` run Git in one repository directory:
// `git` returns the raw output, `checked` insists on status 0 and returns the
// trimmed standard output, and `network` is `checked` for a command that may
// reach the remote. Git on this machine (a local bare session) runs that one
// through core.UnattendedNetworkGit; on a target it has no terminal.
func networkGitRunners(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, class core.SshTrafficClass, purpose string) (git func([]string) (core.CommandOutput, error), checked, network func([]string) (string, error)) {
	run := func(arguments []string, reachesRemote bool) (core.CommandOutput, error) {
		command, err := workspaceGitCommand(class, backend, sessionID, directory, gitArgv(directory, arguments), purpose)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if reachesRemote && backend.Kind == core.TargetsTargetLocatorLocalBare {
			if err := core.UnattendedNetworkGit(&command, executor); err != nil {
				return core.CommandOutput{}, err
			}
		}
		return executor.Execute(&command)
	}
	runChecked := func(arguments []string, reachesRemote bool) (string, error) {
		output, err := run(arguments, reachesRemote)
		if err != nil {
			return "", err
		}
		if output.Status != 0 {
			return "", fmt.Errorf("repository %s: Git %s failed: %s", directory, arguments[0], core.RedactGitDiagnostic(strings.TrimSpace(core.LossyUTF8(output.Stderr))))
		}
		stdout, err := stringFromUTF8(output.Stdout)
		if err != nil {
			return "", err
		}
		return core.GitOutputLine(stdout), nil
	}
	git = func(arguments []string) (core.CommandOutput, error) { return run(arguments, false) }
	checked = func(arguments []string) (string, error) { return runChecked(arguments, false) }
	network = func(arguments []string) (string, error) { return runChecked(arguments, true) }
	return git, checked, network
}

// Restores and retained profile switches share the launch cutoff policy.
// This runs after checkpoint restoration and before starting the worker.
func (c *Controller) verifyHistoryCutoffWorkspace(sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return errors.New("session is missing")
	}
	cutoff, ok, err := sessionHistoryCutoff(session)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	checkout := session.Checkout
	if checkout == nil {
		return errors.New("cutoff checkout is missing")
	}
	bundle := session.ProjectBundle(&c.Config)
	if bundle == nil {
		return errors.New("session bundle is missing")
	}
	var repository *core.ProjectRepository
	for i := range bundle.Repositories {
		if bundle.Repositories[i].ID == checkout.RepositoryID {
			repository = &bundle.Repositories[i]
			break
		}
	}
	if repository == nil {
		return errors.New("cutoff repository is missing")
	}
	directory := core.Join(targets.WorkspaceRoot(backend, session.ContainerWorkspace, session.ID), repository.Destination)
	if worktree := session.RecordCheckout().ManagedWorktree(); worktree != nil {
		// Never let Git walk up from a missing clone to its source and
		// remove the user's remotes.
		directory = worktree.WorktreeRoot
		own, _, err := holdsOwnGitCheckout(executor, worktree.Target, directory)
		if err != nil {
			return err
		}
		if !own {
			return errors.New("history cutoff clone is missing its Git checkout")
		}
	} else if projectDirectory, ok := session.RecordCheckout().ProjectDirectory(); ok {
		directory = projectDirectory
	}
	_, checked, _ := networkGitRunners(executor, backend, sessionID, directory, core.SshTrafficClassControl, "verify workspace history cutoff")
	base := cutoff.Head
	if cutoff.Base != nil {
		base = *cutoff.Base
	}
	return configureWorkspaceWithoutOrigin(checked, nil, base)
}

// Fresh workspaces start at the remote's advertised default branch. A
// matching marker makes retries harmless without resetting session work.
//
// Go: takes ctx for the worker permit Rust reads from a thread-local; each
// repository's goroutine runs in the scope that permit makes.
func (c *Controller) initializeNetworkWorkspaces(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return errors.New("session is missing")
	}
	sessionCheckout, err := c.State.Checkout(sessionID)
	if err != nil {
		return err
	}
	if _, ok := sessionCheckout.ProjectDirectory(); ok {
		return nil
	}
	bundle := session.ProjectBundle(&c.Config)
	if bundle == nil {
		return errors.New("session bundle is missing")
	}
	if session.Checkout != nil {
		found := false
		for i := range bundle.Repositories {
			if bundle.Repositories[i].ID == session.Checkout.RepositoryID {
				found = true
				break
			}
		}
		if !found {
			return errors.New("checkout repository is no longer in the configured bundle")
		}
	}
	root := targets.WorkspaceRoot(backend, session.ContainerWorkspace, session.ID)
	// The scope carries the owner's permit for callees that ask the context;
	// none of the Git initialization below does, because executors take no
	// context.
	initialize := func(_ context.Context, repository *core.ProjectRepository) error {
		directory := core.Join(root, repository.Destination)
		// With an exact checkout, the base belongs to the checked-out
		// repository alone; the others start at their default branch.
		var checkout *core.ExactCheckout
		if session.Checkout != nil && session.Checkout.RepositoryID == repository.ID {
			checkout = session.Checkout
		}
		launchBase := session.LaunchBase
		if session.Checkout != nil && checkout == nil {
			launchBase = nil
		}
		return initializeWorkspace(executor, backend, sessionID, directory, launchBase, session.LaunchBranch, checkout)
	}
	if len(bundle.Repositories) == 1 {
		return initialize(ctx, &bundle.Repositories[0])
	}
	// Repositories are independent directories; every one is awaited, and
	// the first failure in bundle order wins.
	owner := store.Capture(ctx)
	errs := make([]error, len(bundle.Repositories))
	var wg sync.WaitGroup
	for i := range bundle.Repositories {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					p := async.CapturePanic(recovered)
					slog.Error("concurrent repository initialization panicked", "session_id", sessionID, "repository_index", i, "panic", p.Error(), "stack", p.Stack)
					errs[i] = fmt.Errorf("concurrent repository initialization panicked: %s", core.CommandThreadPanicMessage(recovered))
				}
			}()
			scope := ctx
			if owner != nil {
				scope = owner.ScopeBlocking(ctx)
			}
			errs[i] = initialize(scope, &bundle.Repositories[i])
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func initializeWorkspace(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, launchBase *string, launchBranch *string, checkout *core.ExactCheckout) error {
	git, checked, network := networkGitRunners(executor, backend, sessionID, directory, core.SshTrafficClassBulk, initializeFreshWorkspacePurpose)
	// A named base must resolve in the clone; the clone holds only what the
	// remote sent, so a host-only branch name is not there to resolve. Say so
	// rather than repeat Git's "unknown revision".
	resolveBase := func(revision string) (string, error) {
		resolved, err := checked([]string{"rev-parse", "--verify", "--end-of-options", revision + "^{commit}"})
		if err != nil {
			return "", fmt.Errorf("base %s is not in the clone; name a commit SHA, a tag, or origin/<branch>: %w", core.RustDebugString(revision), err)
		}
		return resolved, nil
	}
	if checkout != nil {
		if err := prepareExactCheckout(git, checked, network, sessionID, checkout); err != nil {
			return err
		}
		base := checkout.Commit
		if launchBase != nil {
			resolved, err := resolveBase(*launchBase)
			if err != nil {
				return err
			}
			base = resolved
		}
		if checkout.NoLaterHistory {
			commit := checkout.Commit
			return configureWorkspaceWithoutOrigin(checked, &commit, base)
		}
		return configureWorkspace(executor, backend, sessionID, directory, base)
	}
	return initializeFreshWorkspace(executor, backend, sessionID, directory, launchBase, launchBranch)
}

// Every question a fresh workspace asks before it is written, answered by one
// command. Directory, branch and base reach the script as positional
// arguments, never as shell text. A completed marker ends the script at once,
// so a retry costs this one command.
const freshWorkspaceProbes = `probe marker git -C "$1" config --local --get mj.remoteWorkspace
case $? in 1) ;; *) exit 0 ;; esac
probe default_ref git -C "$1" symbolic-ref --quiet refs/remotes/origin/HEAD || exit 0
if [ "$2" = 1 ]; then
    probe check_branch git -C "$1" check-ref-format --branch "$3" || exit 0
    branch=$3
else
    case "$out" in
        refs/remotes/origin/*) branch=${out#refs/remotes/origin/} ;;
        *) branch= ;;
    esac
fi
[ -n "$branch" ] || exit 0
probe branch_tip git -C "$1" rev-parse --verify "refs/remotes/origin/${branch}^{commit}" || exit 0
if [ "$4" = 1 ]; then
    probe base git -C "$1" rev-parse --verify --end-of-options "${5}^{commit}" || exit 0
fi
probe local_branch git -C "$1" show-ref --verify --quiet "refs/heads/${branch}"
exit 0
`

// One probe command, then one write command.
func initializeFreshWorkspace(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, launchBase *string, launchBranch *string) error {
	const purpose = initializeFreshWorkspacePurpose
	script := targets.ProbeHelperSh + freshWorkspaceProbes
	flag := func(present bool) string {
		if present {
			return "1"
		}
		return "0"
	}
	probeCommand, err := core.CommandOnLocator(core.SshTrafficClassBulk, backend, sessionID, []string{
		"sh",
		"-c",
		script,
		"mj-init-workspace",
		directory,
		flag(launchBranch != nil),
		stringOrEmpty(launchBranch),
		flag(launchBase != nil),
		stringOrEmpty(launchBase),
	}, purpose)
	if err != nil {
		return err
	}
	probeCommand = probeCommand.WithTransportRetry()
	output, err := executeWorkspaceInitCommand(executor, sessionID, &probeCommand)
	if err != nil {
		return err
	}
	// The script exits 0 whatever its probes did, so another status means the
	// shell or the connection failed before the probes could speak.
	if output.Status != 0 {
		return fmt.Errorf("%s failed with status %d: %s", purpose, output.Status, core.RedactGitDiagnostic(strings.TrimSpace(core.LossyUTF8(output.Stderr))))
	}
	probes := targets.ParseFramedProbes(output.Stdout, targets.DefaultProbeFrames)
	answer := func(name string) (core.CommandOutput, error) {
		probe, ok := probes[name]
		if !ok {
			return core.CommandOutput{}, fmt.Errorf("the workspace probe returned no `%s` answer", name)
		}
		return probe, nil
	}
	checked := func(name string, verb string) (string, error) {
		probe, err := answer(name)
		if err != nil {
			return "", err
		}
		if probe.Status != 0 {
			return "", fmt.Errorf("repository %s: Git %s failed: %s", directory, verb, core.RedactGitDiagnostic(strings.TrimSpace(core.LossyUTF8(probe.Stderr))))
		}
		stdout, err := stringFromUTF8(probe.Stdout)
		if err != nil {
			return "", err
		}
		return core.GitOutputLine(stdout), nil
	}
	marker, err := answer("marker")
	if err != nil {
		return err
	}
	if marker.Status != 0 && marker.Status != 1 {
		return errors.New("could not inspect network workspace marker")
	}
	if marker.Status == 0 {
		stdout, err := stringFromUTF8(marker.Stdout)
		if err != nil {
			return err
		}
		if strings.TrimSpace(stdout) != "true" {
			return errors.New("invalid network workspace marker")
		}
		return nil
	}
	defaultRef, err := checked("default_ref", "symbolic-ref")
	if err != nil {
		return fmt.Errorf("the network remote has no usable default branch: %w", err)
	}
	var branch string
	if launchBranch != nil {
		if _, err := checked("check_branch", "check-ref-format"); err != nil {
			return err
		}
		branch = *launchBranch
	} else {
		stripped, ok := strings.CutPrefix(defaultRef, "refs/remotes/origin/")
		if !ok || stripped == "" {
			return errors.New("invalid default remote branch")
		}
		branch = stripped
	}
	branchTip, err := checked("branch_tip", "rev-parse")
	if err != nil {
		return err
	}
	var base string
	if launchBase != nil {
		// A named base must resolve in the clone; the clone holds only what the
		// remote sent, so a host-only branch name is not there to resolve. Say
		// so rather than repeat Git's "unknown revision".
		resolved, err := checked("base", "rev-parse")
		if err != nil {
			return fmt.Errorf("base %s is not in the clone; name a commit SHA, a tag, or origin/<branch>: %w", core.RustDebugString(*launchBase), err)
		}
		base = resolved
	} else {
		// Clone obtains origin/HEAD from the server, independent of host HEAD
		// and init.defaultBranch. An empty or misconfigured remote cannot seed
		// work.
		base = branchTip
	}
	localBranch, err := answer("local_branch")
	if err != nil {
		return err
	}
	var switchArguments []string
	switch localBranch.Status {
	case 0:
		switchArguments = []string{"switch", branch}
	case 1:
		switchArguments = []string{"switch", "--no-track", "-c", branch, branchTip}
	default:
		return errors.New("could not inspect the selected local branch")
	}
	steps := []core.CommandStep{core.NewCommandStep(
		fmt.Sprintf("repository %s: Git switch", directory),
		gitArgv(directory, switchArguments),
	)}
	configure, err := configureWorkspaceSteps(directory, base)
	if err != nil {
		return err
	}
	steps = append(steps, configure...)
	return runSteps(executor, backend, sessionID, directory, steps)
}

// Nested in `initialize_fresh_workspace` in Rust.
const initializeFreshWorkspacePurpose = "initialize network session Git checkout"

// workspaceGitCommand runs args, Git in directory or a script of such commands,
// on a session's target. It writes nowhere but in directory.
func workspaceGitCommand(class core.SshTrafficClass, backend *core.TargetsTargetLocator, sessionID, directory string, args []string, purpose string) (core.CommandSpec, error) {
	command, err := core.CommandOnLocator(class, backend, sessionID, core.InEnglishAt(backend, args), purpose)
	return command.WithWritesPathAt(backend, directory), err
}

func gitArgv(directory string, arguments []string) []string {
	argv := []string{"git", "-C", directory}
	return append(argv, arguments...)
}

func configureWorkspace(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, directory string, base string) error {
	steps, err := configureWorkspaceSteps(directory, base)
	if err != nil {
		return err
	}
	return runSteps(executor, backend, sessionID, directory, steps)
}

// The writes that mark a workspace complete, ready to follow other steps in
// one command.
func configureWorkspaceSteps(directory string, base string) ([]core.CommandStep, error) {
	var steps []core.CommandStep
	err := core.FinalizeManagedCheckout(base, true, func(arguments []string) error {
		steps = append(steps, core.NewCommandStep(
			"initialize network session Git checkout",
			gitArgv(directory, arguments),
		))
		return nil
	})
	if err != nil {
		return nil, err
	}
	steps = append(steps, core.NewCommandStep(
		"initialize network session Git checkout",
		gitArgv(directory, []string{"config", "--local", "--unset-all", "remote.origin.push"}),
	).AcceptedStatuses(0, 5))
	return steps, nil
}

func runSteps(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID, directory string, steps []core.CommandStep) error {
	command, err := workspaceGitCommand(core.SshTrafficClassBulk, backend, sessionID, directory, core.StepScript(steps), "initialize network session Git checkout")
	if err != nil {
		return err
	}
	command = command.WithTransportRetry()
	output, err := executeWorkspaceInitCommand(executor, sessionID, &command)
	if err != nil {
		return err
	}
	_, err = core.CheckedCommandOutput(&command, output)
	return err
}

// workspaceInitRetryBound bounds how long a transport failure of a
// retryable session setup command is retried. It matches the SSH
// persistent-refusal bound (core sshPersistentRefusal): a transport that
// stays broken for a full minute points to a permanent cause, and caller
// cancellation ends the retries sooner.
var workspaceInitRetryBound = 60 * time.Second

// transportFailure reports whether a finished command's output says the
// transport to its target died under it, rather than the command failing:
// the engine or SSH client's own stream broke (status 125 for
// podman/docker, 255 for ssh, neither of which git or sh exits with), or
// its stderr carries the copy loop's EOF, broken pipe or closed
// connection. The command may or may not have run to completion in the
// target; only callers whose command is safe to run again may retry it.
func transportFailure(output core.CommandOutput) bool {
	if output.Status == 0 {
		return false
	}
	stderr := strings.ToLower(core.LossyUTF8(output.Stderr))
	for _, marker := range []string{
		"unexpected eof", "broken pipe", "connection closed",
		"connection reset", "connection refused",
		"cannot connect to podman", "unable to connect",
	} {
		if strings.Contains(stderr, marker) {
			return true
		}
	}
	return output.Status == 125 || output.Status == 255
}

// executeWorkspaceInitCommand runs one workspace-initialization command,
// retrying it while its failures are transport failures and the retry
// bound has not elapsed. The probe only reads, and the step script only
// switches and writes Git config, so a retry cannot repeat a side effect
// the lost attempt already had: the probe's marker short-circuits a
// completed initialization. A failure that is not a transport failure, or
// one that outlasts the bound, returns its last output unchanged for the
// caller to report.
func executeWorkspaceInitCommand(executor core.CommandExecutor, sessionID string, command *core.CommandSpec) (core.CommandOutput, error) {
	if _, retryable := command.TransportRetry(); !retryable {
		copied := command.Clone().WithTransportRetry()
		return executeCommandWithTransportRetry(executor, sessionID, &copied)
	}
	return executeCommandWithTransportRetry(executor, sessionID, command)
}

// executeCommandWithTransportRetry runs a command that opted in with
// CommandSpec.WithTransportRetry. Transport failures rerun its reset commands
// and then the command while the retry bound has not elapsed, so a partial
// clone or interrupted Git operation is discarded before the new attempt.
// Other failures, and failures that outlast the bound, return the last output
// unchanged for the caller to report.
func executeCommandWithTransportRetry(executor core.CommandExecutor, sessionID string, command *core.CommandSpec) (core.CommandOutput, error) {
	reset, retryable := command.TransportRetry()
	if !retryable {
		return executor.Execute(command)
	}
	var (
		stuckSince *time.Time
		attempts   int
		resetIndex int
		resetPhase bool
		lastMain   core.CommandOutput
	)
	wait := func(output core.CommandOutput, purpose string) (bool, error) {
		if stuckSince == nil {
			now := time.Now()
			stuckSince = &now
		}
		remaining := workspaceInitRetryBound - time.Since(*stuckSince)
		if remaining <= 0 {
			return false, nil
		}
		attempts++
		delay := min(core.SSHRetryDelay(attempts), remaining)
		slog.Warn("session setup command lost its transport; retrying",
			"session_id", sessionID, "purpose", purpose,
			"attempt", attempts, "status", output.Status,
			"delay_ms", uint64(delay/time.Millisecond),
			"stderr", core.RedactGitDiagnostic(strings.TrimSpace(core.LossyUTF8(output.Stderr))))
		if !core.SleepUnlessCancelled(delay, executor.CancellationRequested) {
			return false, fmt.Errorf("%w while %s", core.ErrOperationCancelled, command.Purpose)
		}
		return true, nil
	}
	for {
		if resetPhase {
			if resetIndex < len(reset) {
				resetCommand := &reset[resetIndex]
				output, err := executor.Execute(resetCommand)
				if err != nil {
					return core.CommandOutput{}, err
				}
				if transportFailure(output) {
					retry, err := wait(output, resetCommand.Purpose)
					if err != nil {
						return core.CommandOutput{}, err
					}
					if !retry {
						return lastMain, nil
					}
					resetIndex = 0
					continue
				}
				if output.Status != 0 {
					_, err := core.CheckedCommandOutput(resetCommand, output)
					return core.CommandOutput{}, err
				}
				resetIndex++
				continue
			}
			resetPhase = false
			resetIndex = 0
			continue
		}
		output, err := executor.Execute(command)
		if err != nil || !transportFailure(output) {
			return output, err
		}
		lastMain = output
		retry, err := wait(output, command.Purpose)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if !retry {
			return output, nil
		}
		if len(reset) > 0 {
			resetPhase = true
			resetIndex = 0
		}
	}
}

// transportRetryExecutor runs session setup commands through the shared
// transport retry policy.
type transportRetryExecutor struct {
	core.CommandExecutor
	sessionID string
}

func (e *transportRetryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return executeCommandWithTransportRetry(e.CommandExecutor, e.sessionID, command)
}

func executeSetupPlan(sessionID string, plan *core.CommandPlan, executor core.CommandExecutor) error {
	_, err := plan.ExecuteConcurrent(&transportRetryExecutor{CommandExecutor: executor, sessionID: sessionID})
	return err
}

// The markers [`configure_workspace`] writes, without the `origin` settings:
// a checkout without later history has no remote, and naming one would make
// `git remote` list it.
func configureWorkspaceWithoutOrigin(checked func([]string) (string, error), launchHead *string, base string) error {
	// Checkpoint restore writes archived origin configuration, but performs
	// no network fetch. Remove it before the worker can issue Git commands.
	remotes, err := checked([]string{"remote"})
	if err != nil {
		return err
	}
	names, err := core.ParseRemoteNames(remotes)
	if err != nil {
		return err
	}
	for _, remote := range names {
		if _, err := checked([]string{"remote", "remove", remote}); err != nil {
			return err
		}
	}
	remotes, err = checked([]string{"remote"})
	if err != nil {
		return err
	}
	if remotes != "" {
		return errors.New("history cutoff workspace still has a remote")
	}
	refs, err := checked([]string{"for-each-ref", "--format=%(refname)", "refs/remotes", "refs/tags"})
	if err != nil {
		return err
	}
	if refs != "" {
		return errors.New("history cutoff workspace contains remote refs or tags")
	}
	shallow, err := checked([]string{"rev-parse", "--is-shallow-repository"})
	if err != nil {
		return err
	}
	if shallow != "false" {
		return errors.New("history cutoff workspace is shallow")
	}
	// Launch proves the initial history is clean. Later steps rely on cutoff
	// provisioning and archive provenance to prove mj added no upstream history:
	// the agent's discarded commits and imported objects cannot be distinguished.
	if launchHead != nil {
		ancestry, err := checked([]string{"rev-list", "HEAD", *launchHead, base})
		if err != nil {
			return err
		}
		allowed := map[string]struct{}{}
		for _, commit := range rustStrLines(ancestry) {
			allowed[commit] = struct{}{}
		}
		objects, err := checked([]string{"cat-file", "--batch-all-objects", "--batch-check=%(objectname) %(objecttype)"})
		if err != nil {
			return err
		}
		for _, object := range rustStrLines(objects) {
			if commit, ok := strings.CutSuffix(object, " commit"); ok {
				if _, ok := allowed[commit]; !ok {
					return fmt.Errorf("history cutoff workspace contains commit %s outside the launch ancestry", commit)
				}
			}
		}
	}
	for _, setting := range [][2]string{{"mj.baseCommit", base}, {"mj.remoteWorkspace", "true"}} {
		if _, err := checked([]string{"config", "--local", "--replace-all", setting[0], setting[1]}); err != nil {
			return err
		}
	}
	return nil
}

func prepareExactCheckout(git func([]string) (core.CommandOutput, error), checked, network func([]string) (string, error), sessionID string, checkout *core.ExactCheckout) error {
	if err := checkout.Validate(); err != nil {
		return err
	}
	currentHead, err := checked([]string{"rev-parse", "HEAD"})
	if err != nil {
		return err
	}
	currentBranch, err := checked([]string{"branch", "--show-current"})
	if err != nil {
		return err
	}
	marker, err := git([]string{"config", "--local", "--get", "mj.exactCheckout"})
	if err != nil {
		return err
	}
	if marker.Status != 0 && marker.Status != 1 {
		return errors.New("could not inspect exact checkout marker")
	}
	retry := marker.Status == 0
	wantBranch := ""
	if checkout.Branch != nil {
		wantBranch = *checkout.Branch
	}
	if retry {
		owner, selection, originalHead, originalBranch, err := decodeExactCheckoutMarker(marker.Stdout)
		if err != nil {
			return fmt.Errorf("invalid exact checkout marker: %w", err)
		}
		if owner != sessionID || !reflect.DeepEqual(selection, *checkout) {
			return errors.New("workspace belongs to a different exact checkout selection")
		}
		if !(currentHead == originalHead && currentBranch == originalBranch) &&
			!(currentHead == checkout.Commit && currentBranch == wantBranch) {
			return errors.New("checkout moved after interrupted preparation; existing work was retained")
		}
	} else {
		completed, err := git([]string{"config", "--local", "--get", "mj.remoteWorkspace"})
		if err != nil {
			return err
		}
		if completed.Status != 1 {
			return errors.New("workspace is already occupied or its marker cannot be read")
		}
	}
	status, err := checked([]string{"status", "--porcelain=v1", "--untracked-files=all"})
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("exact checkout requires a clean working tree; existing work was retained")
	}
	if checkout.Branch != nil {
		branch := *checkout.Branch
		if _, err := checked([]string{"check-ref-format", "--branch", branch}); err != nil {
			return err
		}
		existing, err := git([]string{"show-ref", "--verify", "--quiet", "refs/heads/" + branch})
		if err != nil {
			return err
		}
		if existing.Status != 0 && existing.Status != 1 {
			return errors.New("could not inspect private branch")
		}
		if existing.Status == 0 {
			if !retry {
				return fmt.Errorf("checkout branch %s is already occupied", core.RustDebugString(branch))
			}
			tip, err := checked([]string{"rev-parse", "--verify", "refs/heads/" + branch})
			if err != nil {
				return err
			}
			if tip != checkout.Commit {
				return errors.New("private branch moved after preparation; existing work was retained")
			}
		}
	}
	object, err := git([]string{"cat-file", "-t", checkout.Commit})
	if err != nil {
		return err
	}
	// A checkout without later history fetched its commits when it was
	// created, and has no origin to fetch from now.
	if object.Status != 0 && checkout.NoLaterHistory {
		return fmt.Errorf("exact checkout commit %s is missing from the checkout without later history", checkout.Commit)
	}
	if object.Status != 0 {
		if _, err := network([]string{"fetch", "--no-tags", "origin", checkout.Commit}); err != nil {
			return fmt.Errorf("exact checkout commit %s is unavailable from origin: %w", checkout.Commit, err)
		}
	}
	kind, err := checked([]string{"cat-file", "-t", checkout.Commit})
	if err != nil {
		return err
	}
	if kind != "commit" {
		return errors.New("exact checkout object is not a commit")
	}
	// Write intent before switching. A retry may finish only this session's
	// selection; neither retry nor completion can overwrite subsequent work.
	completed, err := git([]string{"config", "--local", "--get", "mj.remoteWorkspace"})
	if err != nil {
		return err
	}
	if completed.Status != 0 && completed.Status != 1 {
		return errors.New("could not inspect completion marker")
	}
	if completed.Status == 0 {
		stdout, err := stringFromUTF8(completed.Stdout)
		if err != nil {
			return err
		}
		if strings.TrimSpace(stdout) != "true" {
			return errors.New("invalid network workspace completion marker")
		}
	}
	if completed.Status == 1 {
		if !retry {
			identity, err := core.SerdeJSON([]any{sessionID, checkout, currentHead, currentBranch})
			if err != nil {
				return err
			}
			if _, err := checked([]string{"config", "--local", "--replace-all", "mj.exactCheckout", string(identity)}); err != nil {
				return err
			}
		}
		if checkout.Branch != nil {
			branch := *checkout.Branch
			existing, err := git([]string{"show-ref", "--verify", "--quiet", "refs/heads/" + branch})
			if err != nil {
				return err
			}
			switch existing.Status {
			case 0:
				if _, err := checked([]string{"switch", "--no-guess", branch}); err != nil {
					return err
				}
			case 1:
				if _, err := checked([]string{"switch", "--no-track", "-c", branch, checkout.Commit}); err != nil {
					return err
				}
			default:
				return errors.New("could not inspect private branch")
			}
		} else {
			if _, err := checked([]string{"switch", "--detach", checkout.Commit}); err != nil {
				return err
			}
		}
	}
	head, err := checked([]string{"rev-parse", "HEAD"})
	if err != nil {
		return err
	}
	if head != checkout.Commit {
		return errors.New("exact checkout HEAD moved; existing work was retained")
	}
	branch, err := checked([]string{"branch", "--show-current"})
	if err != nil {
		return err
	}
	if branch != wantBranch {
		return errors.New("exact checkout branch changed; existing work was retained")
	}
	status, err = checked([]string{"status", "--porcelain=v1", "--untracked-files=all"})
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("exact checkout working tree changed during preparation")
	}
	return nil
}

// decodeExactCheckoutMarker is serde_json's decoding of the marker's
// `(String, ExactCheckout, String, String)` tuple: an array of exactly those
// four members, the selection refusing unknown fields.
func decodeExactCheckoutMarker(data []byte) (owner string, selection core.ExactCheckout, originalHead string, originalBranch string, err error) {
	var members []json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return "", core.ExactCheckout{}, "", "", err
	}
	if len(members) != 4 {
		return "", core.ExactCheckout{}, "", "", fmt.Errorf("invalid length %d, expected a tuple of size 4", len(members))
	}
	if err := json.Unmarshal(members[0], &owner); err != nil {
		return "", core.ExactCheckout{}, "", "", err
	}
	if err := json.Unmarshal(members[1], &selection); err != nil {
		return "", core.ExactCheckout{}, "", "", err
	}
	if err := json.Unmarshal(members[2], &originalHead); err != nil {
		return "", core.ExactCheckout{}, "", "", err
	}
	if err := json.Unmarshal(members[3], &originalBranch); err != nil {
		return "", core.ExactCheckout{}, "", "", err
	}
	return owner, selection, originalHead, originalBranch, nil
}

// Resume uses archived network provenance, never the current host checkout.
func manifestHasHistoryCutoffOriginDelta(manifest *core.ArchiveManifest) bool {
	sawOriginDelta := false
	for i := range manifest.Repositories {
		if delta := manifest.Repositories[i].Metadata.OriginDelta; delta != nil {
			if !delta.HistoryCutoff {
				return false
			}
			sawOriginDelta = true
		}
	}
	return sawOriginDelta
}

// verifiedCheckpointManifest is the manifest of the session's checkpoint
// archive, once the archive matches what the record persisted.
func verifiedCheckpointManifest(session *core.SessionRecord) (*core.ArchiveManifest, error) {
	if session.Checkpoint == nil {
		return nil, errors.New("session has no checkpoint")
	}
	archive, err := checkpoint.VerifyArchiveStreaming(session.Checkpoint.ArchivePath)
	if err != nil {
		return nil, err
	}
	if archive.ArchiveSha256 != session.Checkpoint.Sha256 || archive.Manifest.Session.ID != session.ID {
		return nil, errors.New("persisted checkpoint verification failed")
	}
	return &archive.Manifest, nil
}

func checkpointHasHistoryCutoffOriginDelta(session *core.SessionRecord) (bool, error) {
	manifest, err := verifiedCheckpointManifest(session)
	if err != nil {
		return false, err
	}
	return manifestHasHistoryCutoffOriginDelta(manifest), nil
}

func checkpointBundle(session *core.SessionRecord, config *core.Config) (core.ProjectBundleSpec, error) {
	manifest, err := verifiedCheckpointManifest(session)
	if err != nil {
		return core.ProjectBundleSpec{}, err
	}
	return bundleFromManifestForSession(manifest, session, config)
}

// bundleFromManifestForSession takes the session and config as optional
// (Rust `Option<&_>`): nil for none.
func bundleFromManifestForSession(manifest *core.ArchiveManifest, session *core.SessionRecord, config *core.Config) (core.ProjectBundleSpec, error) {
	if len(manifest.Repositories) == 0 {
		return core.ProjectBundleSpec{}, errors.New("checkpoint has no network repository provenance; start a new network-backed session")
	}
	var sessionPrimaryDestination *string
	if session != nil {
		var bundle *core.ProjectBundle
		if session.Project != nil {
			bundle = &session.Project.Bundle
		} else if config != nil {
			bundle = session.ProjectBundle(config)
		}
		if bundle != nil {
			for i := range bundle.Repositories {
				if bundle.Repositories[i].ID == bundle.PrimaryRepo {
					destination := bundle.Repositories[i].Destination
					sessionPrimaryDestination = &destination
					break
				}
			}
		}
	}
	var primaryDestination *string
	repositories := make([]core.RepositorySpec, 0, len(manifest.Repositories))
	for i := range manifest.Repositories {
		metadata := &manifest.Repositories[i].Metadata
		originBackedDelta := metadata.OriginDelta != nil && !metadata.OriginDelta.HistoryCutoff && metadata.Origin != ""
		if !metadata.RemoteWorkspace && !originBackedDelta &&
			!(metadata.ReviewRefsMetadataOnly && metadata.Origin != "") {
			if metadata.OriginDelta != nil && metadata.Origin == "" {
				return core.ProjectBundleSpec{}, errors.New("This raw session has no Git origin remote and can only be resumed on its original target.")
			}
			return core.ProjectBundleSpec{}, errors.New("resuming legacy isolated or raw-local sessions into an isolated workspace is not supported; start a new network-backed session")
		}
		if err := core.ValidateNetworkURL(metadata.Origin); err != nil {
			return core.ProjectBundleSpec{}, err
		}
		for _, url := range metadata.PushURLs {
			if err := core.ValidateNetworkURL(url); err != nil {
				return core.ProjectBundleSpec{}, err
			}
		}
		destination := metadata.RelativeDestination
		if metadata.ID == HostCheckoutRepository && sessionPrimaryDestination != nil {
			destination = *sessionPrimaryDestination
		}
		if metadata.ID == manifest.Bundle.PrimaryRepository {
			primary := destination
			primaryDestination = &primary
		}
		origin := metadata.Origin
		repositories = append(repositories, core.RepositorySpec{
			URL:           &origin,
			PushURLs:      slices.Clone(metadata.PushURLs),
			Destination:   destination,
			GitRef:        nil,
			Reference:     nil,
			HistoryCutoff: nil,
		})
	}
	if primaryDestination == nil {
		return core.ProjectBundleSpec{}, errors.New("checkpoint primary repository is missing")
	}
	return core.ProjectBundleSpec{
		Primary:      *primaryDestination,
		Repositories: repositories,
	}, nil
}
