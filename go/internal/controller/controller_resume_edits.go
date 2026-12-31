package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	added          []byte
	stagingDiffers bool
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

func (e *replacementEdits) read(args ...string) (string, error) {
	out, err := e.git(nil, args...)
	if err != nil {
		return "", err
	}
	return commandStdout(out, "locate replacement checkout")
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
		return nil, core.RefusalPreconditionf("Cannot restore saved edits. %v The replacement directory and recovery copy are unchanged. Resume without --restore-uncommitted-edits.", reason)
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
	origin := core.RepositoryIdentityFromRemote(*snapshot.Metadata.OriginURL)
	id := b.Project.Identities[b.Project.Bundle.PrimaryRepo]
	if origin == nil || id == nil || origin.Key() != id.Key() {
		return savedEditsRefusal{l10n.NewError("The replacement checkout has a different origin.")}
	}
	prefix, err := e.read("rev-parse", "--show-prefix")
	if err != nil {
		return err
	}
	root, err := e.read("rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	e.directory = root
	var alternates []string
	if targets.ManagedTargetSSH(e.target) == nil {
		objects, err := e.read("rev-parse", "--path-format=absolute", "--git-path", "objects")
		if err != nil {
			return err
		}
		alternates = []string{objects}
	}
	git := executorGitLocal(e.executor)
	edits, err := checkpoint.DeriveTrackedEdits(&git, snapshot, root, alternates, fetch)
	if err != nil {
		return err
	}
	if len(edits.Patch) == 0 {
		return checkpoint.TrackedEditsNoneSaved
	}
	return e.checkPatch(prefix, edits)
}

func (e *replacementEdits) checkPatch(prefix string, edits checkpoint.TrackedEdits) error {
	touched := make(map[string]bool, len(edits.Paths))
	for _, p := range edits.Paths {
		if !strings.HasPrefix(p.Path, prefix) {
			return savedEditsRefusal{l10n.NewError("Saved edits extend outside the replacement directory.")}
		}
		touched[p.Path] = true
		if p.Added {
			e.added = append(append(e.added, p.Path...), 0)
		}
	}
	// Status accepts no pathspec file. Filter its NUL records here and let
	// apply --check reject existing files (including ignored ones) at additions.
	out, err := e.git(nil, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--no-renames", "-uno")
	if err != nil {
		return err
	}
	data, err := checkedCommandBytes(out, "check replacement checkout")
	if err != nil {
		return err
	}
	clean, stagedTouched := true, false
	for entry := range bytes.SplitSeq(data, []byte{0}) {
		if len(entry) > 3 && touched[string(entry[3:])] {
			clean = false
			// Restoring writes only the working tree and intent-to-add, which
			// show as " A" and the like. A staged entry is someone else's.
			stagedTouched = stagedTouched || entry[0] != ' '
		}
	}
	if stagedTouched {
		return savedEditsRefusal{l10n.NewError("Saved edits conflict with files in the replacement checkout.")}
	}
	e.stagingDiffers = edits.StagingDiffers
	if clean {
		forward, err := e.git(edits.Patch, "apply", "--check", "-")
		if err != nil {
			return err
		}
		if forward.Status == 0 {
			e.patch = edits.Patch
			return nil
		}
	}
	// A retry can see the whole change already present, including additions
	// recorded as intent-to-add. Never apply again over a dirty touched path.
	reverse, err := e.git(edits.Patch, "apply", "-R", "--check", "-")
	if err != nil {
		return err
	}
	if reverse.Status == 0 {
		return nil
	}
	return savedEditsRefusal{l10n.NewError("Saved edits conflict with files in the replacement checkout.")}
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
	if len(e.patch) > 0 {
		out, err := e.git(e.patch, "apply", "-")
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
	case errors.Is(err, checkpoint.ErrTrackedEditsPrerequisites):
		return l10n.NewError("Required Git objects are unavailable."), true
	default:
		return nil, false
	}
}
