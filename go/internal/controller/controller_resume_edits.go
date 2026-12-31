package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type replacementEdits struct {
	executor       core.CommandExecutor
	target         core.ManagedWorktreeTarget
	directory      string
	patch          []byte
	touched        map[string]bool // paths the patch changes, relative to the repository root
	added          []byte          // NUL-terminated paths the patch creates
	stagingDiffers bool
}

// Options for every git apply. A checkout's apply.* configuration must not
// change the bytes restored or the verdict of a check.
var applyOptions = []string{"-c", "apply.whitespace=nowarn", "-c", "apply.ignoreWhitespace=false", "apply"}

// applyPatch runs git apply with the given arguments over the saved patch.
func (e *replacementEdits) applyPatch(args ...string) (core.CommandOutput, error) {
	return e.git(e.patch, append(slices.Clone(applyOptions), args...)...)
}

// savedEditsRefused is the refusal for a deliberate cause, worded for both the
// dry run and the check made just before writing.
func savedEditsRefused(reason error) error {
	return core.RefusalPreconditionf("Cannot restore saved edits. %v The replacement directory and recovery copy are unchanged. Resume without --restore-uncommitted-edits.", reason)
}

func (e *replacementEdits) git(input []byte, args ...string) (core.CommandOutput, error) {
	const purpose = "restore saved tracked edits"
	if ssh := targets.ManagedTargetSSH(e.target); ssh != nil && ssh.Os.IsWindows() {
		locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
		return targets.OperationsFor(locator, workerstaging.ControlWorker{}).WindowsCheckoutGitWithInput(e.executor, append([]string{"-C", e.directory}, args...), input, purpose)
	}
	cmd := managedGitCommand(core.SshTrafficClassControl, e.target, e.directory, args, purpose).WithSensitiveStdin(input)
	return e.executor.ExecuteWithoutDeadline(&cmd)
}

// The index check reads blobs. It must not fetch missing objects from a
// promisor remote, even when the checkout is on another host.
func (e *replacementEdits) checkIndex() (core.CommandOutput, error) {
	const purpose = "check saved edits against replacement index"
	args := append(slices.Clone(applyOptions), "--cached", "--check", "-")
	cmd := managedGitCommand(core.SshTrafficClassControl, core.ManagedWorktreeTargetLocal{}, e.directory, args, purpose)
	disableLazyFetch(cmd.Env)
	if ssh := targets.ManagedTargetSSH(e.target); ssh != nil {
		if ssh.Os.IsWindows() {
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
			return targets.OperationsFor(locator, workerstaging.ControlWorker{}).WindowsCheckoutGitWithEnv(e.executor, cmd.Args, cmd.Env, e.patch, purpose)
		}
		return workerstaging.ProjectGitExecutor(e.executor, ssh).ExecuteWithStdinWithoutDeadline(&cmd, bytes.NewReader(e.patch))
	}
	cmd = cmd.WithSensitiveStdin(e.patch)
	return e.executor.ExecuteWithoutDeadline(&cmd)
}

func (e *replacementEdits) read(args ...string) (string, error) {
	out, err := e.git(nil, args...)
	if err != nil {
		return "", err
	}
	data, err := checkedCommandBytes(out, "locate replacement checkout")
	if err != nil {
		return "", err
	}
	// A directory name can end in a carriage return or line feed.
	return core.GitOutputLine(string(data)), nil
}

func (c *Controller) prepareReplacementEdits(ctx context.Context, session *core.SessionRecord, targetID string, b *PreparedDirectoryProject, s *restoreSelection, executor core.CommandExecutor) (*replacementEdits, error) {
	target, err := client.ManagedWorktreeTarget(c.Config.Targets[targetID])
	if err != nil {
		return nil, err
	}
	e := &replacementEdits{executor: executor, target: target, directory: b.Directory}
	if err = e.check(ctx, session, &c.Config, b, s, fetchSavedEditPrerequisites(executor, c.lazySessionGithubToken(ctx, session.ID))); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		reason, deliberate := savedEditsReason(err)
		if !deliberate {
			return nil, err
		}
		return nil, savedEditsRefused(reason)
	}
	return e, nil
}

// savedEditsRefusal marks a cause the checks chose to refuse for. Other
// failures, such as a lost connection, are not known to leave nothing changed.
type savedEditsRefusal struct{ reason error }

func (r savedEditsRefusal) Error() string { return r.reason.Error() }
func (r savedEditsRefusal) Unwrap() error { return r.reason }

// fetchSavedEditPrerequisites gives DeriveTrackedEdits the origin fetch of a
// clone: the same transport and the session's GitHub token, run locally in the
// scratch repository. The token is looked up only when GitHub HTTPS is used.
func fetchSavedEditPrerequisites(executor core.CommandExecutor, githubToken core.GithubTokenSource) func(string, []string) error {
	return func(dir string, missing []string) error {
		var target core.ManagedWorktreeTarget = core.ManagedWorktreeTargetLocal{}
		probe := managedGitCommand(core.SshTrafficClassControl, target, dir,
			[]string{"remote", "get-url", "origin"}, "inspect saved edits origin")
		probe.SensitiveOutput = true
		output, err := executor.Execute(&probe)
		if err != nil {
			return err
		}
		if output.Status != 0 {
			return fmt.Errorf("inspect saved edits origin failed with status %d", output.Status)
		}
		fetchURL := core.GitOutputLine(string(output.Stdout))
		transport := originTransport{url: fetchURL}
		_, err = originNetworkGitStdout(core.SshTrafficClassBulk, executor, target, dir, dir, &transport, githubToken,
			throughOrigin("fetch", "--no-write-fetch-head", "--no-tags", "--no-prune", "--no-prune-tags", "--refmap=", "--no-recurse-submodules", "--stdin", "origin"),
			[]byte(strings.Join(missing, "\n")+"\n"), "fetch saved edit prerequisites")
		if err != nil {
			if clean := core.RedactGitDiagnostic(err.Error(), fetchURL, transport.url); clean != err.Error() {
				err = cloneFetchError{message: clean, cause: err}
			}
		}
		return err
	}
}

func (e *replacementEdits) check(ctx context.Context, session *core.SessionRecord, config *core.Config, b *PreparedDirectoryProject, s *restoreSelection, fetch func(string, []string) error) error {
	if b.Plain != "" {
		return savedEditsRefusal{l10n.NewError("The replacement directory needs a Git checkout.")}
	}
	spool, err := s.HasSavedUncommittedEdits(ctx, session, config)
	if err != nil {
		return err
	}
	saved, err := spool()
	if err != nil {
		return err
	}
	defer saved.Close()
	snapshot := saved.Snapshot()
	prefix, err := e.read("rev-parse", "--show-prefix")
	if err != nil {
		return err
	}
	root, err := e.read("rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	e.directory = root
	// A relative legacy origin was recorded against the saved checkout, which
	// is gone; the replacement is not where it points.
	originBase := root
	if session.ProjectDirectory != nil && *session.ProjectDirectory != "" {
		originBase = *session.ProjectDirectory
	}
	if err := e.requireSameOrigin(*snapshot.Metadata.OriginURL, originBase, root, b); err != nil {
		return err
	}
	var alternates []string
	if targets.ManagedTargetSSH(e.target) == nil {
		objects, err := e.read("rev-parse", "--path-format=absolute", "--git-path", "objects")
		if err != nil {
			return err
		}
		alternates = []string{objects}
	}
	git := executorGitLocal(e.executor)
	edits, err := checkpoint.DeriveTrackedEdits(&git, snapshot, originBase, alternates, fetch)
	if err != nil {
		return err
	}
	if len(edits.Patch) == 0 {
		return checkpoint.TrackedEditsNoneSaved
	}
	return e.checkPatch(prefix, edits)
}

// requireSameOrigin refuses unless the replacement's origin is the one the
// saved checkout recorded. A network origin is compared by repository identity,
// as PrepareDirectoryProject reads the replacement; a recorded origin is a URL
// Git read from configuration, so owner/repo shorthand is a relative path
// here. A local origin has no network identity, so it is compared by the
// repository Git's local transport opens for it, and by its recorded path when
// neither side's repository exists.
func (e *replacementEdits) requireSameOrigin(recorded, originBase, root string, b *PreparedDirectoryProject) error {
	different := savedEditsRefusal{l10n.NewError("The replacement checkout has a different origin.")}
	if network := core.RepositoryIdentityFromRemoteWith(recorded, core.ShorthandRejected); network != nil {
		if id := b.Project.Identities[b.Project.Bundle.PrimaryRepo]; id != nil && network.Key() == id.Key() {
			return nil
		}
		return different
	}
	saved, err := checkpoint.ResolveRecordedOrigin(recorded, originBase)
	if err != nil {
		if _, refused := core.RefusalOf(err); refused {
			return err
		}
		return different
	}
	savedLocal, ok := saved.(checkpoint.RecordedOriginLocal)
	if !ok {
		return different
	}
	if targets.ManagedTargetSSH(e.target) != nil {
		return savedEditsRefusal{l10n.NewError("The saved checkout's origin is a path on the SSH host, which this machine cannot read.")}
	}
	out, err := e.git(nil, "remote", "get-url", "origin")
	if err != nil {
		return err
	}
	if out.Status != 0 {
		return different
	}
	current, err := checkpoint.ResolveRecordedOrigin(core.GitOutputLine(string(out.Stdout)), root)
	if err != nil {
		return different
	}
	currentLocal, ok := current.(checkpoint.RecordedOriginLocal)
	if !ok {
		return different
	}
	git := executorGitLocal(e.executor)
	var repositories [2]string
	for i, origin := range []checkpoint.LocalRecordedOrigin{savedLocal.Origin, currentLocal.Origin} {
		repository, err := checkpoint.LocalTransportRepository(&git, checkpoint.LocalRegularFile, root, origin.Path)
		if err != nil {
			return err
		}
		if repository != "" {
			if repository, err = core.Canonicalize(repository); err != nil {
				return err
			}
		}
		repositories[i] = repository
	}
	switch {
	case repositories[0] != "" && repositories[1] != "":
		if core.HostPathEqual(repositories[0], repositories[1]) {
			return nil
		}
	case repositories[0] == "" && repositories[1] == "":
		// Neither repository exists now, so only what was recorded is left.
		if core.HostPathEqual(core.Normalize(savedLocal.Origin.Path), core.Normalize(currentLocal.Origin.Path)) {
			return nil
		}
	}
	return different
}

func (e *replacementEdits) checkPatch(prefix string, edits checkpoint.TrackedEdits) error {
	e.patch, e.stagingDiffers = edits.Patch, edits.StagingDiffers
	e.touched = make(map[string]bool, len(edits.Paths))
	for _, p := range edits.Paths {
		if !strings.HasPrefix(p.Path, prefix) {
			return savedEditsRefusal{l10n.NewError("Saved edits extend outside the replacement directory.")}
		}
		e.touched[p.Path] = true
		if p.Added {
			e.added = append(append(e.added, p.Path...), 0)
		}
	}
	_, err := e.verifyState()
	return err
}

// verifyState reads the replacement checkout and decides whether the saved
// patch still has to be written (true) or is already there (false). It
// refuses when a touched path is staged or changed, or when the patch fits
// neither way.
func (e *replacementEdits) verifyState() (needApply bool, err error) {
	// Status trusts skip-worktree and assume-unchanged flags, so a deleted or
	// edited file can look clean or already restored, and a sparse cone can
	// reject `add -N` of a new file after the patch wrote it. Refuse both
	// before reading status. ls-files -v reads only the index, so it cannot
	// fetch missing objects.
	sparse, err := e.git(nil, "--no-optional-locks", "config", "--bool", "--get", "core.sparseCheckout")
	if err != nil {
		return false, err
	}
	switch {
	case sparse.Status == 0 && core.GitOutputLine(string(sparse.Stdout)) == "true":
		return false, savedEditsRefusal{l10n.NewError("The replacement checkout uses sparse checkout or marks touched files to ignore changes.")}
	case sparse.Status != 0 && sparse.Status != 1:
		// Status 1 means the key is unset.
		if _, err := checkedCommandBytes(sparse, "check replacement checkout"); err != nil {
			return false, err
		}
	}
	flagged, err := e.git(nil, "--no-optional-locks", "ls-files", "-v", "-z")
	if err != nil {
		return false, err
	}
	flags, err := checkedCommandBytes(flagged, "check replacement checkout")
	if err != nil {
		return false, err
	}
	for entry := range bytes.SplitSeq(flags, []byte{0}) {
		if len(entry) > 2 && entry[1] == ' ' && e.touched[string(entry[2:])] &&
			(entry[0] == 'S' || (entry[0] >= 'a' && entry[0] <= 'z')) {
			return false, savedEditsRefusal{l10n.NewError("The replacement checkout uses sparse checkout or marks touched files to ignore changes.")}
		}
	}
	// Status accepts no pathspec file. Filter its NUL records here and let
	// apply --check reject existing files (including ignored ones) at additions.
	out, err := e.git(nil, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--no-renames", "-uno")
	if err != nil {
		return false, err
	}
	data, err := checkedCommandBytes(out, "check replacement checkout")
	if err != nil {
		return false, err
	}
	clean, stagedTouched := true, false
	for entry := range bytes.SplitSeq(data, []byte{0}) {
		if len(entry) > 3 && e.touched[string(entry[3:])] {
			clean = false
			// Restoring writes only the working tree and intent-to-add, which
			// show as " A" and the like. A staged entry is someone else's.
			stagedTouched = stagedTouched || entry[0] != ' '
		}
	}
	if stagedTouched {
		return false, savedEditsRefusal{l10n.NewError("Saved edits conflict with files in the replacement checkout.")}
	}
	if clean {
		forward, err := e.applyPatch("--check", "-")
		if err != nil {
			return false, err
		}
		if forward.Status == 0 {
			// Status omits untracked and ignored files. A worktree check
			// alone can accept them as the input to a deletion or edit.
			cached, err := e.checkIndex()
			if err != nil {
				return false, err
			}
			if cached.Status == 0 {
				return true, nil
			}
		}
	}
	// A retry can see the whole change already present, including additions
	// recorded as intent-to-add. Never apply again over a dirty touched path.
	reverse, err := e.applyPatch("-R", "--check", "-")
	if err != nil {
		return false, err
	}
	if reverse.Status == 0 {
		return false, nil
	}
	return false, savedEditsRefusal{l10n.NewError("Saved edits conflict with files in the replacement checkout.")}
}

// Git 2.43 apply --intent-to-add replaced the whole index, dropping even
// unrelated staged entries. Apply only to the worktree, then mark additions
// separately. Retry that idempotent step even if the patch was already there.
// A nonzero git apply after a successful check can mean the checkout changed
// and Git wrote nothing, or a write failed. We cannot promise it is unchanged.
func (e *replacementEdits) apply() error {
	if e == nil {
		return nil
	}
	// Recheck for changes during Resume preparation and worker stop. Git
	// cannot lock the working tree against other writers, including another
	// Resume, during restore.
	needApply, err := e.verifyState()
	if err != nil {
		if reason, deliberate := savedEditsReason(err); deliberate {
			return savedEditsRefused(reason)
		}
		return err
	}
	if needApply {
		out, err := e.applyPatch("-")
		if err == nil {
			_, err = checkedCommandBytes(out, "apply saved edits")
		}
		if err != nil {
			return l10n.NewError("Restoring edits failed after verification. Inspect the replacement directory with git status before retrying: %v", err)
		}
	}
	if len(e.added) > 0 {
		out, err := e.git(e.added, "--literal-pathspecs", "add", "--intent-to-add", "--force", "--pathspec-from-file=-", "--pathspec-file-nul")
		if err == nil {
			_, err = checkedCommandBytes(out, "mark restored files intent-to-add")
		}
		if err != nil {
			return l10n.NewError("Edits are present but marking new files failed. Retry Resume with the same flags or run git add -N on the new files: %v", err)
		}
	}
	return nil
}

// savedEditsReason words a deliberate refusal cause. Anything else is a
// failure the caller reports as it is.
func savedEditsReason(err error) (error, bool) {
	var refusal savedEditsRefusal
	switch {
	case errors.As(err, &refusal):
		return refusal.reason, true
	case errors.Is(err, checkpoint.TrackedEditsNoneSaved):
		return l10n.NewError("No tracked edits were saved."), true
	case errors.Is(err, checkpoint.TrackedEditsSkipped):
		return l10n.NewError("The checkpoint skipped working tree changes."), true
	case errors.Is(err, checkpoint.TrackedEditsUnbornHead):
		return l10n.NewError("The saved checkout had no commit."), true
	case errors.Is(err, checkpoint.TrackedEditsHistoryCutoff):
		return l10n.NewError("The saved checkout has limited history."), true
	case errors.Is(err, checkpoint.TrackedEditsNoOrigin):
		return l10n.NewError("No origin was recorded."), true
	case errors.Is(err, checkpoint.ErrTrackedEditsGitlink):
		return l10n.NewError("The saved edits change a submodule."), true
	case errors.Is(err, checkpoint.ErrTrackedEditsModeChange):
		return l10n.NewError("The saved edits change a file's permissions."), true
	case errors.Is(err, checkpoint.ErrTrackedEditsPrerequisites):
		return l10n.NewError("Required Git objects are unavailable."), true
	default:
		return nil, false
	}
}
