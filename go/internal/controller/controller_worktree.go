// Port of mj-controller/src/controller/worktree.rs.

// Managed worktrees and raw-to-workspace project conversion.

package controller

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// The notice a new session on template gets about the checkout it runs in:
// the Windows one, or none. managedClone says whether this session will run in
// a managed clone rather than the selected checkout.
func directCheckoutNotice(template core.TargetTemplate, managedClone bool) (l10n.Message, bool) {
	if !template.HostOS().IsWindows() {
		return l10n.Message{}, false
	}
	if managedClone && core.IsBareProjectTarget(template) {
		return l10n.Msg("This Windows session runs in a managed clone, not in the selected checkout. Mjolnir tools and project memory are available for supported harnesses. Codex receives mailbox messages at the end of a turn. The Git sandbox and gh approval rules are not yet available. Codex Git sandbox enforcement on Windows has not been verified."), true
	}
	return l10n.Msg("This Windows session runs directly in the selected checkout, not in a managed clone. Mjolnir tools and project memory are available for supported harnesses. Codex receives mailbox messages at the end of a turn. The Git sandbox and gh approval rules are not yet available. Codex Git sandbox enforcement on Windows has not been verified."), true
}

// wantsManagedClone says whether a session in a committed checkout, on a
// target that can have a managed clone, runs in one rather than in the
// selected checkout. An explicit choice decides. Without one, `branch` or
// `base` asks for a clone, since only a clone can start there, and so does a
// primary checkout or a folder inside one; a linked worktree otherwise runs
// as it is. Registration reports what this decides and launch follows it.
func wantsManagedClone(create *bool, branch *string, base *string, primaryCheckout bool) bool {
	if create != nil {
		return *create
	}
	return branch != nil || base != nil || primaryCheckout
}

// plainDirectoryCheckoutRefusal refuses a managed worktree, branch, or base
// for a folder with no checked-out commit, or nil when none was asked for.
// A branch or base asks for the same worktree an explicit request does, so
// the session must not run in the folder and silently ignore it. Registration
// asks this before the session exists; launch asks it again for a session
// whose folder it finds plain. recorded is whether that session's project
// records the folder as plain: the record outlives a first commit and the
// session's choices cannot change, so retrying cannot help, and the refusal
// is final and points to a new session.
func plainDirectoryCheckoutRefusal(create *bool, branch *string, base *string, recorded bool, reason core.PlainDirectoryReason) error {
	if (create == nil || !*create) && branch == nil && base == nil {
		return nil
	}
	if recorded {
		return core.RefusalUnusablef("When this session was registered, Mjolnir found no checked-out Git commit in its folder, so it cannot have the managed worktree or `base` it asks for, even after a first commit. Start a new session in the folder instead: to get a managed worktree, make sure Git is installed and the folder has a commit before you start it; to work in the folder directly, turn the managed worktree off and omit `base`.").Final()
	}
	switch reason {
	case core.PlainDirectoryNoRepository:
		return core.RefusalUnusablef("This folder is not in a Git repository, so the session cannot have a managed worktree, `branch` or `base`. Run `git init` and make a first commit, then retry, or turn the managed worktree off and omit `branch` and `base` to work in the folder directly.")
	case core.PlainDirectoryNoCommit:
		return core.RefusalUnusablef("This folder's checked-out Git branch has no commit yet, so the session cannot have a managed worktree, `branch` or `base`. Make a commit or check out a branch that has one, then retry, or turn the managed worktree off and omit `branch` and `base` to work in the folder directly.")
	case core.PlainDirectoryRepositoryUnusable:
		return core.RefusalUnusablef("This folder's .git file names a Git repository that is missing or damaged, so the session cannot have a managed worktree, `branch` or `base`. Restore, mount or repair that repository and retry, or turn the managed worktree off and omit `branch` and `base` to work in the folder directly.")
	case core.PlainDirectoryGitUnavailable:
		return core.RefusalUnusablef("Mjolnir could not run Git, so the session cannot have a managed worktree, `branch` or `base`. Install Git on the computer that runs the Mjolnir daemon or put it on the daemon's PATH, then retry; or turn the managed worktree off and omit `branch` and `base` to work in the folder directly.")
	default:
		return core.RefusalUnusablef("Mjolnir found no checked-out Git commit in this folder, so the session cannot have a managed worktree, `branch` or `base`. Make the first commit and retry, or turn the managed worktree off and omit `branch` and `base` to work in the folder directly.")
	}
}

// The persisted checkout intent; materialization may run alongside worker setup.
type preparedManagedCheckout struct {
	exact       *core.ExactCheckout
	worktree    core.ManagedWorktree
	upstream    *string
	githubToken core.GithubTokenSource
}

func (p *preparedManagedCheckout) Execute(executor core.CommandExecutor) error {
	return createManagedWorktreeAt(executor, &p.worktree, p.upstream, primaryCheckoutRequirementClean, p.githubToken, p.exact)
}

// Keep recovery data when neither the checkout nor its retained branch
// can hold the session's work. Run under archive lifecycle ownership.
func (c *Controller) GuardStoppedArchiveRecovery(sessionID string, executor core.CommandExecutor) error {
	checkoutRecord, err := c.State.Checkout(sessionID)
	if err != nil {
		return err
	}
	checkout := checkoutRecord.Effective()
	check := func() (*string, error) {
		worktree := checkout.ManagedWorktree()
		if worktree == nil || !worktree.Kind.Equal(core.ManagedCheckoutKindWorktree) {
			return nil, nil
		}
		hasCheckout, err := archiveHasSessionCheckout(executor, worktree)
		if err != nil {
			return nil, err
		}
		if hasCheckout {
			return nil, nil
		}
		sourceExists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.SourceRepository)
		if err != nil {
			return nil, err
		}
		unavailable := !sourceExists
		if !unavailable {
			_, isRepository, err := resolveGitRoot(worktree.Target, worktree.SourceRepository, executor)
			if err != nil {
				return nil, err
			}
			unavailable = !isRepository
		}
		if !unavailable {
			branchExists, err := managedWorktreeBranchExists(executor, worktree)
			if err != nil {
				return nil, err
			}
			unavailable = !branchExists
		}
		if !unavailable {
			return nil, nil
		}
		message := fmt.Sprintf("Archive kept this session and its recovery data because its managed worktree is unavailable and source repository %s does not contain branch %s. Restore the repository and branch; automatic archive retries on the next pass. Once its work is preserved elsewhere, you can explicitly destroy the session.", worktree.SourceRepository, worktree.Branch)
		return &message, nil
	}
	message, err := check()
	if err != nil {
		text := fmt.Sprintf("Archive kept this session and its recovery data because the recovery check failed: %v", err)
		message = &text
	}
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		panic("session record vanished while guarding archive recovery")
	}
	if message != nil {
		if record.LastError == nil || *record.LastError != *message || record.FailureKind() != core.SessionFailureArchiveRecovery {
			slog.Warn("archive recovery refused", "session_id", sessionID, "message", *message)
			record.SetLastFailure(core.SessionFailureArchiveRecovery, *message)
			if err := store.SaveLifecycleSession(record); err != nil {
				return err
			}
		} else {
			slog.Debug("archive recovery still refused", "session_id", sessionID, "message", *message)
		}
		return core.RefusalPrecondition(*message).WithCode(ArchiveRecoveryRefusal)
	}
	if record.FailureKind() == core.SessionFailureArchiveRecovery {
		record.LastError, record.LastFailure = nil, nil
		if err := store.SaveLifecycleSession(record); err != nil {
			return err
		}
	}
	return nil
}

// Inspect in a supervised worker, never on a UI event loop.
func (c *Controller) ManagedWorktreeOptions(targetID string, directory string, executor core.CommandExecutor) (core.ManagedWorktreeOptions, error) {
	template, err := c.Config.ConfiguredTarget(targetID)
	if err != nil {
		return core.ManagedWorktreeOptions{}, err
	}
	if !core.IsBareProjectTarget(template) {
		return core.ManagedWorktreeOptions{}, nil
	}
	if !core.ManagedCloneSupported(template) {
		return core.ManagedWorktreeOptions{}, nil
	}
	target, err := client.ManagedWorktreeTarget(template)
	if err != nil {
		return core.ManagedWorktreeOptions{}, err
	}
	if _, local := target.(core.ManagedWorktreeTargetLocal); local {
		resolved, err := core.ResolveLocalDirectory(directory, executor)
		if err != nil {
			return core.ManagedWorktreeOptions{}, err
		}
		if resolved.IsPlain() {
			return core.ManagedWorktreeOptions{}, nil
		}
	}
	inspection, err := inspectRawProject(executor, target, directory)
	if err != nil {
		return core.ManagedWorktreeOptions{}, err
	}
	return core.ManagedWorktreeOptions{
		Available:     true,
		DefaultCreate: inspection.primaryCheckout,
	}, nil
}

// Resolve first so validation, review, and launch use the same path.
func (c *Controller) ResolveProjectDirectory(targetID string, directory string, executor core.CommandExecutor) (string, error) {
	resolved, _, err := c.ResolveAndClassifyProjectDirectory(targetID, directory, executor)
	return resolved, err
}

// [`Self::resolve_project_directory`], also saying whether the directory
// is a plain folder without Git commits rather than a committed checkout.
func (c *Controller) ResolveAndClassifyProjectDirectory(targetID string, directory string, executor core.CommandExecutor) (string, core.PlainDirectoryReason, error) {
	if err := core.ValidateAbsoluteInput(directory); err != nil {
		return "", "", err
	}
	resolved, err := c.ResolveInputPath(targetID, directory, executor)
	if err != nil {
		return "", "", err
	}
	plainDirectory, err := c.classifyProjectDirectory(targetID, resolved, executor)
	if err != nil {
		return "", "", err
	}
	return resolved, plainDirectory, nil
}

// Verify a bare project before leaving the project-directory dialog.
func (c *Controller) ValidateProjectDirectory(targetID string, directory string, executor core.CommandExecutor) error {
	_, err := c.classifyProjectDirectory(targetID, directory, executor)
	return err
}

// Validate a session's own checkout. Work in it can have left its branch with
// no commit, which a project for a new session on an SSH host may not have. An
// existing host-bare checkout is checked on its actual SSH host; it may be a
// plain directory, just like the original local-bare checkout.
func (c *Controller) validateExistingProjectDirectory(session *core.SessionRecord, targetID string, directory string, executor core.CommandExecutor) error {
	if locator, ok := session.Target.(core.TargetLocatorSshHostBare); ok && targetID == session.TargetTemplateID {
		backend, err := targets.BackendLocator(locator, session, &c.Config)
		if err != nil {
			return err
		}
		command, err := core.CommandOnLocator(
			core.SshTrafficClassControl,
			&backend,
			session.ID,
			[]string{"test", "-d", core.Text(directory)},
			"check retained project directory",
		)
		if err != nil {
			return err
		}
		_, err = targets.ExecuteChecked(executor, command)
		return err
	}
	if template, ok := c.Config.Targets[targetID].(core.TargetTemplateSshBare); ok {
		return validateSSHProject(&template, directory, true, executor)
	}
	return c.ValidateProjectDirectory(targetID, directory, executor)
}

// validateSSHProject checks a repository on an SSH host. unbornAllowed accepts
// one whose branch has no commit; a damaged HEAD is refused either way.
func validateSSHProject(template *core.TargetTemplateSshBare, directory string, unbornAllowed bool, executor core.CommandExecutor) error {
	ssh := core.SshTargetFromSshConnection(&template.SSH)
	projectGit := workerstaging.NewProjectGit(executor, &ssh)
	if err := projectGit.Validate(directory); err != nil {
		var withoutHead core.ProjectWithoutGitHeadError
		if !errors.As(err, &withoutHead) {
			return err
		}
		// The executor carries the Git commands to the host.
		position, positionErr := readCheckoutPosition(projectGit.Executor(), core.ManagedWorktreeTargetLocal{}, directory)
		var absent core.RepositoryUnavailableNotRepository
		if !unbornAllowed && errors.As(positionErr, &absent) {
			return core.RefusalUnusablef("This directory is not a Git repository on the SSH host. SSH sessions need a checkout with a commit and a network remote. Run git init, make a first commit and add a network remote named origin, or choose a local target for a plain folder.").Wrap(err)
		}
		if positionErr != nil {
			return errors.Join(err, positionErr)
		}
		if !unbornAllowed {
			if position.headCommit == "" {
				return core.RefusalUnusablef("The current branch on the SSH host has no commit yet. Make the first commit and configure a network remote before retrying.").Wrap(err)
			}
			return err
		}
	}
	_, err := core.ResolveLocalRepository(directory, projectGit.Executor())
	return explainLocalRemoteRepair(err)
}

func explainLocalRemoteRepair(err error) error {
	var repair core.LocalRemoteRepair
	if errors.As(err, &repair) {
		return core.RefusalPreconditionf("Branch %s tracks missing remote %s. Set its tracking remote to %s.",
			repair.Branch, repair.MissingRemote, repair.ReplacementRemote).Wrap(err)
	}
	return err
}

// Verify a bare project, and say whether it is a plain folder. Only a
// local target accepts one; a remote bare project must be a repository.
func (c *Controller) classifyProjectDirectory(targetID string, directory string, executor core.CommandExecutor) (core.PlainDirectoryReason, error) {
	target, err := c.Config.ConfiguredTarget(targetID)
	if err != nil {
		return "", err
	}
	switch template := target.(type) {
	case core.TargetTemplateLocalBare:
		info, err := os.Stat(directory)
		if err != nil && !core.PathAbsent(err) {
			return "", err
		}
		if err != nil || !info.IsDir() {
			return "", core.RefusalUnusablef("The project directory does not exist or is not a directory. Choose an existing directory.")
		}
		// This also accepts a plain folder, a repository without its
		// first commit, and a host where Git is not installed.
		resolved, err := core.ResolveLocalDirectory(directory, executor)
		if err != nil {
			return "", err
		}
		return resolved.Plain, nil
	case core.TargetTemplateSshBare:
		return "", validateSSHProject(&template, directory, false, executor)
	default:
		return "", errors.New("project directory validation requires a bare target")
	}
}

// Resolves a session's canonical project without doing process work on a
// UI loop. Raw checkouts use their Git origin when available, then their
// canonical Git root or local directory.
func (c *Controller) ResolveSessionProjectSource(sessionID string, executor core.CommandExecutor) (core.ProjectSourceIdentity, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.ProjectSourceIdentity{}, fmt.Errorf("unknown session %s", sessionID)
	}
	if session.Project != nil {
		return session.ProjectSource(&c.Config), nil
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return core.ProjectSourceIdentity{}, err
	}
	directory, ok := checkout.ProjectDirectory()
	if !ok {
		return session.ProjectSource(&c.Config), nil
	}
	var target core.ManagedWorktreeTarget
	var originDirectory string
	switch effective := checkout.Effective().(type) {
	case core.CheckoutManagedWorktree:
		// The source repository is the durable owner of a linked
		// worktree's shared Git configuration and remains available while
		// a stopped session's checkout is retired.
		target = effective.Worktree.Target
		originDirectory = effective.Worktree.SourceRepository
	case core.CheckoutAttached:
		template, err := c.Config.ConfiguredTarget(session.TargetTemplateID)
		if err != nil {
			return core.ProjectSourceIdentity{}, err
		}
		target, err = client.ManagedWorktreeTarget(template)
		if err != nil {
			return core.ProjectSourceIdentity{}, err
		}
		originDirectory = directory
	case core.CheckoutManagedWorkspace:
		return session.ProjectSource(&c.Config), nil
	case core.CheckoutBorrowed:
		panic("effective checkout resolves borrowing")
	}
	origin, hasOrigin, err := configuredRemoteURL(executor, target, originDirectory, "origin")
	if err != nil {
		return core.ProjectSourceIdentity{}, err
	}
	if hasOrigin {
		if identity := core.ProjectSourceIdentityGitRemote(strings.TrimSpace(origin), core.ShorthandRejected); identity != nil {
			return *identity, nil
		}
	}
	root, found, err := resolveGitRoot(target, originDirectory, executor)
	if err != nil {
		return core.ProjectSourceIdentity{}, err
	}
	if !found {
		root = originDirectory
	}
	var remote *string
	if ssh, isSSH := target.(core.ManagedWorktreeTargetSsh); isSSH {
		destination := ssh.Destination
		remote = &destination
	}
	return core.ProjectSourceIdentityPath(root, remote), nil
}

// Resolve the checkout a bundle session is moving into, and check that it
// is free, before the session record names it.
func (c *Controller) planWorkspaceToRaw(session *core.SessionRecord, targetID string, originDelta bool, executor core.CommandExecutor) (workspaceToRawConversion, error) {
	bundle := session.ProjectBundle(&c.Config)
	if bundle == nil {
		return workspaceToRawConversion{}, errors.New("session bundle is missing")
	}
	if len(bundle.Repositories) != 1 {
		return workspaceToRawConversion{}, errors.New("a checkout holds exactly one repository")
	}
	repository := &bundle.Repositories[0]
	if repository.Local == nil {
		return workspaceToRawConversion{}, errors.New("only a repository already on this machine can become a checkout")
	}
	source := *repository.Local
	if err := c.ValidateProjectDirectory(targetID, source, executor); err != nil {
		return workspaceToRawConversion{}, fmt.Errorf("this session's repository is unavailable: %w", err)
	}
	template, err := c.Config.ConfiguredTarget(targetID)
	if err != nil {
		return workspaceToRawConversion{}, err
	}
	target, err := client.ManagedWorktreeTarget(template)
	if err != nil {
		return workspaceToRawConversion{}, err
	}
	branch := "mj/" + session.ID
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           core.Join(source, filepath.Join(".mj", "worktrees", session.ID)),
		Branch:                 branch,
		Target:                 target,
		BaseCommit:             nil,
	}
	reuseExistingBranch := false
	if !originDelta {
		reuseExistingBranch, err = retainedManagedWorktreeBranchAvailable(executor, &worktree)
		if err != nil {
			return workspaceToRawConversion{}, err
		}
	}
	if originDelta {
		worktree.Kind = core.ManagedCheckoutKindClone
		worktree.WorktreeRoot = core.Join(source, filepath.Join(".mj", "clones", session.ID))
		worktree.Branch = "mj/" + session.ID
		worktree.BaseCommit = nil
	} else if !reuseExistingBranch {
		// Move and Resume plan this conversion before provisioning
		// resolves credentials. Only the explicit override applies here,
		// read when a GitHub HTTPS request needs it.
		githubToken := core.GithubTokenSource(func() (*string, error) {
			token, configured, err := workerstaging.ConfiguredSessionGithubToken(&c.Config.Github)
			if err != nil || !configured {
				return nil, err
			}
			return &token, nil
		}).Once()
		branch, start, err := managedCloneStartingBranch(executor, worktree.Target, source, session.LaunchBranch, githubToken)
		if err != nil {
			return workspaceToRawConversion{}, err
		}
		worktree.Kind = core.ManagedCheckoutKindClone
		worktree.WorktreeRoot = core.Join(source, filepath.Join(".mj", "clones", session.ID))
		worktree.Branch = branch
		base, err := managedGitStdout(
			executor,
			worktree.Target,
			source,
			[]string{"rev-parse", "--verify", start + "^{commit}"},
			"resolve converted checkout source commit",
		)
		if err != nil {
			return workspaceToRawConversion{}, err
		}
		worktree.BaseCommit = &base
	}
	if !reuseExistingBranch {
		if err := ensureManagedWorktreeAvailable(executor, &worktree); err != nil {
			return workspaceToRawConversion{}, err
		}
	}
	return workspaceToRawConversion{
		worktree:            worktree,
		reuseExistingBranch: reuseExistingBranch,
	}, nil
}

func (c *Controller) planManagedRawWorktree(sessionID string, executor core.CommandExecutor, githubToken core.GithubTokenSource) (preparedManagedCheckout, bool, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return preparedManagedCheckout{}, false, fmt.Errorf("unknown session %s", sessionID)
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return preparedManagedCheckout{}, false, err
	}
	attached, isAttached := checkout.(core.CheckoutAttached)
	if !isAttached {
		return preparedManagedCheckout{}, false, nil
	}
	selected := attached.Path
	template, err := c.Config.ConfiguredTarget(session.TargetTemplateID)
	if err != nil {
		return preparedManagedCheckout{}, false, err
	}
	if !core.ManagedCloneSupported(template) {
		// A Windows host reached over SSH has only the selected checkout.
		if session.CreateManagedWorktree != nil && *session.CreateManagedWorktree {
			return preparedManagedCheckout{}, false, core.RefusalUnusablef(
				"a Windows host reached over SSH cannot have a managed clone yet (#1791)")
		}
		if session.LaunchBranch != nil || session.LaunchBase != nil {
			return preparedManagedCheckout{}, false, core.RefusalUnusablef(
				"`branch` and `base` need a managed clone, which a Windows host reached over SSH does not yet support (#1791)")
		}
		if err := c.validateExistingProjectDirectory(session, session.TargetTemplateID, selected, executor); err != nil {
			return preparedManagedCheckout{}, false, err
		}
		return preparedManagedCheckout{}, false, nil
	}
	if session.CreateManagedWorktree != nil && !*session.CreateManagedWorktree {
		return preparedManagedCheckout{}, false, nil
	}
	if _, isSSHBare := template.(core.TargetTemplateSshBare); isSSHBare {
		if err := c.validateExistingProjectDirectory(session, session.TargetTemplateID, selected, executor); err != nil {
			return preparedManagedCheckout{}, false, err
		}
	}
	target, err := client.ManagedWorktreeTarget(template)
	if err != nil {
		return preparedManagedCheckout{}, false, err
	}
	// Registration recorded whether the folder had a commit, and checkpoints
	// and review read that record, so a later first commit does not give the
	// session a managed clone. Only a session registered before plain folders
	// were recorded (nil Project) has its folder classified now.
	plain, recordedPlain := session.Project.PrimaryPlainDirectory()
	if _, local := target.(core.ManagedWorktreeTargetLocal); local && session.Project == nil {
		resolved, err := core.ResolveLocalDirectory(selected, executor)
		if err != nil {
			return preparedManagedCheckout{}, false, err
		}
		plain = resolved.Plain
	}
	if plain != "" {
		// A session registered before admission refused `branch` here ran
		// in the folder without it; it must keep launching.
		return preparedManagedCheckout{}, false, plainDirectoryCheckoutRefusal(session.CreateManagedWorktree, nil, session.LaunchBase, recordedPlain, plain)
	}
	inspection, err := inspectRawProject(executor, target, selected)
	if err != nil {
		return preparedManagedCheckout{}, false, err
	}
	if !wantsManagedClone(session.CreateManagedWorktree, session.LaunchBranch, session.LaunchBase, inspection.primaryCheckout) {
		return preparedManagedCheckout{}, false, nil
	}
	if !core.PathStartsWith(inspection.sourceProjectDirectory, inspection.sourceRepository) {
		return preparedManagedCheckout{}, false, errors.New("raw project directory is outside its repository")
	}
	worktreeRoot := core.Join(inspection.sourceRepository, filepath.Join(".mj", "clones", sessionID))
	var branch, start string
	if exact := session.Checkout; exact != nil {
		if err := exact.Validate(); err != nil {
			return preparedManagedCheckout{}, false, err
		}
		start = exact.Commit
		if exact.Branch != nil {
			branch = *exact.Branch
		}
	} else {
		branch, start, err = managedCloneStartingBranch(executor, target, inspection.sourceRepository, session.LaunchBranch, githubToken)
		if err != nil {
			return preparedManagedCheckout{}, false, err
		}
	}
	baseCommit := start
	if session.LaunchBase != nil || session.Checkout == nil {
		args, purpose := []string{"rev-parse", "--verify", start + "^{commit}"}, "resolve selected branch tip"
		if session.LaunchBase != nil {
			args, purpose = []string{"rev-parse", "--verify", "--end-of-options", *session.LaunchBase + "^{commit}"}, "resolve the launch base"
		}
		baseCommit, err = managedGitStdout(executor, target, inspection.sourceRepository, args, purpose)
		if err != nil {
			return preparedManagedCheckout{}, false, err
		}
		// A cutoff checkpoint excludes the literal object ID. Peeling a
		// tag here would leave that ID missing from the restricted clone.
		if session.Checkout != nil && session.Checkout.NoLaterHistory && baseCommit != *session.LaunchBase {
			return preparedManagedCheckout{}, false, errors.New("history cutoff base is not a commit object")
		}
	}
	managed := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: inspection.sourceProjectDirectory,
		SourceRepository:       inspection.sourceRepository,
		WorktreeRoot:           worktreeRoot,
		Branch:                 branch,
		Target:                 target,
		BaseCommit:             &baseCommit,
	}
	if err := ensureManagedWorktreeAvailable(executor, &managed); err != nil {
		return preparedManagedCheckout{}, false, err
	}
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		panic("session record vanished while planning its managed worktree")
	}
	// The checkout path derives from the descriptor; the source directory
	// the record held while planning is no longer needed.
	record.ProjectDirectory = nil
	recorded := managed
	record.ManagedWorktree = &recorded
	record.UpdatedAt = now()
	if err := c.persistSessionState(sessionID); err != nil {
		return preparedManagedCheckout{}, false, err
	}
	return preparedManagedCheckout{exact: session.Checkout, worktree: managed, upstream: inspection.upstream, githubToken: githubToken}, true, nil
}

// A directory alone is not a checkout: it may have been recreated empty, or
// Git may walk upward into an unrelated repository. Verify both its root and
// its checked-out branch before treating it as recovery data.
func archiveHasSessionCheckout(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	exists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.WorktreeRoot)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	args := []string{"-C", worktree.WorktreeRoot, "rev-parse", "--show-toplevel"}
	var command core.CommandSpec
	switch worktree.Target.(type) {
	case core.ManagedWorktreeTargetLocal:
		command = core.NewCommandSpec("git", args)
		command.Env["LC_ALL"] = "C"
	default:
		command = targets.ManagedTargetCommand(
			core.SshTrafficClassControl,
			worktree.Target,
			"git",
			args,
		)
	}
	command = command.WithPurpose("verify archive checkout root")
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	if output.Status != 0 {
		if core.ReadGitRepositoryAbsence(output.Status, output.Stderr) != core.GitRepositoryNotAbsent {
			return false, nil
		}
		return false, fmt.Errorf("verify archive checkout root failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	stdout, err := stringFromUTF8(output.Stdout)
	if err != nil {
		return false, err
	}
	root := strings.TrimRight(stdout, "\r\n")
	var matchesRoot bool
	if _, local := worktree.Target.(core.ManagedWorktreeTargetLocal); local {
		canonicalRoot, err := core.Canonicalize(root)
		if err != nil {
			return false, err
		}
		canonicalWorktree, err := core.Canonicalize(worktree.WorktreeRoot)
		if err != nil {
			return false, err
		}
		matchesRoot = core.HostPathEqual(canonicalRoot, canonicalWorktree)
	} else {
		matchesRoot = core.HostPathEqual(root, worktree.WorktreeRoot)
	}
	if !matchesRoot {
		return false, nil
	}
	_, branch, err := managedCheckoutHead(executor, worktree.Target, worktree.WorktreeRoot, "verify archive checkout branch")
	return branch != "" && branch == worktree.Branch, err
}

type rawProjectInspection struct {
	sourceProjectDirectory string
	sourceRepository       string
	primaryCheckout        bool
	upstream               *string
}

// managedCloneStartingBranch is the branch a new managed clone starts on and
// the ref in repository that holds its starting commit: the selected branch,
// else origin's default branch, else the source's own branch.
func managedCloneStartingBranch(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string, selected *string, githubToken core.GithubTokenSource) (string, string, error) {
	// Git resolves host aliases and mirrors here. Use the same endpoint
	// for the fetch and, if needed, the default-branch lookup.
	probe := managedGitCommand(core.SshTrafficClassControl, target, repository,
		[]string{"remote", "get-url", "origin"}, "inspect origin remote")
	origin, err := executor.Execute(&probe)
	if err != nil {
		return "", "", err
	}
	var originURL string
	// Without an origin remote the source holds none of its branches, even
	// when a leftover `remote.origin.fetch` maps some of its refs.
	var cached core.OriginBranches
	switch origin.Status {
	case 0:
		originURL = strings.TrimSpace(lossyText(origin.Stdout))
		if err := refreshSourceOrigin(executor, target, repository, originURL, githubToken); err != nil {
			return "", "", err
		}
		if cached, err = readSourceOriginBranches(executor, target, repository); err != nil {
			return "", "", err
		}
	case 2: // No such remote. Start from the source's own branch.
	default:
		return "", "", fmt.Errorf("inspect origin remote failed with status %d: %s", origin.Status, strings.TrimSpace(lossyText(origin.Stderr)))
	}
	if selected != nil {
		branch := *selected
		formatCommand := managedGitCommand(
			core.SshTrafficClassControl,
			target,
			repository,
			[]string{"check-ref-format", "--branch", branch},
			"validate selected branch",
		)
		format, err := executor.Execute(&formatCommand)
		if err != nil {
			return "", "", err
		}
		if format.Status != 0 {
			return "", "", fmt.Errorf("invalid selected Git branch %s", core.RustDebugString(branch))
		}
		presentCommand := managedGitCommand(
			core.SshTrafficClassControl,
			target,
			repository,
			[]string{"show-ref", "--verify", "--quiet", "refs/heads/" + branch},
			"find selected branch",
		)
		present, err := executor.Execute(&presentCommand)
		if err != nil {
			return "", "", err
		}
		switch present.Status {
		case 0:
			return branch, "refs/heads/" + branch, nil
		case 1:
		default:
			return "", "", fmt.Errorf("find selected branch failed with status %d", present.Status)
		}
		if reference, ok := cached.ByBranch[branch]; ok {
			return branch, reference.Ref, nil
		}
		if origin.Status == 0 && !core.FetchesBranch(cached.Specs, branch) {
			// Advice to fetch a branch origin does not have would leave a
			// refspec that fails every later fetch.
			advertised, err := originNetworkGitStdout(
				core.SshTrafficClassControl,
				executor,
				target,
				repository,
				"",
				&originTransport{url: originURL},
				githubToken,
				throughOrigin("ls-remote", "origin", "refs/heads/"+branch),
				nil, "find selected branch on origin",
			)
			if err != nil {
				return "", "", err
			}
			for _, line := range rustLines(advertised) {
				if _, ref, ok := strings.Cut(line, "\t"); ok && ref == "refs/heads/"+branch {
					return "", "", unfetchableOriginBranch(branch)
				}
			}
		}
		return "", "", fmt.Errorf("selected branch %s is unavailable in the source repository", core.RustDebugString(branch))
	}
	if cached.Head != nil {
		return cached.Head.Branch, cached.Head.Ref, nil
	}
	if origin.Status == 0 {
		remote, err := originNetworkGitStdout(
			core.SshTrafficClassControl,
			executor,
			target,
			repository,
			"",
			&originTransport{url: originURL},
			githubToken,
			throughOrigin("ls-remote", "--symref", "origin", "HEAD"),
			nil, "resolve remote default branch",
		)
		if err != nil {
			return "", "", err
		}
		branch := advertisedDefaultBranch(remote)
		if branch == "" {
			return "", "", errors.New("origin did not advertise a default branch")
		}
		reference, ok := cached.ByBranch[branch]
		if !ok {
			if !core.FetchesBranch(cached.Specs, branch) {
				return "", "", unfetchableOriginBranch(branch)
			}
			// The fetch above brings it, so origin changed its default
			// branch since.
			return "", "", fmt.Errorf("origin default branch %s is not in the source repository; fetch it before starting a session", core.RustDebugString(branch))
		}
		return branch, reference.Ref, nil
	}
	ref, branch, err := managedCheckoutHead(executor, target, repository, "resolve source checkout branch")
	if err != nil {
		return "", "", err
	}
	if branch == "" {
		return "", "", errors.New("source checkout is detached; select a starting branch explicitly")
	}
	return branch, ref, nil
}

// unfetchableOriginBranch refuses to start from origin's branch, which origin
// has but the source repository does not hold and no fetch from origin
// brings into it, so advice to fetch would not help (#2997). Only the user
// knows how origin's refspecs should change and which file sets each one, so
// the refusal states the condition they must meet and how to list them, as
// the refusals for a remote's URL do (resolveLocalRepositoryWithRemote in
// core). Its command holds no branch name, so it needs no shell quoting.
func unfetchableOriginBranch(branch string) error {
	return core.RefusalPreconditionf("cannot start from origin's branch %[1]s: no fetch refspec of origin writes it to a remote-tracking ref that holds only that branch, so fetching will not bring it. `git config --show-origin --get-all remote.origin.fetch` lists origin's fetch refspecs and the file that sets each one. Change them so that a refspec of origin maps %[1]s, written in full, to a ref under refs/remotes/ that no other refspec writes and that no ^ refspec excludes, then try again; or select a local branch to start from",
		core.RustDebugString("refs/heads/"+branch))
}

func readSourceOriginBranches(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string) (core.OriginBranches, error) {
	return core.ReadOriginBranches(func(args []string, purpose string) (core.CommandOutput, error) {
		command := managedGitCommand(core.SshTrafficClassControl, target, repository, args, purpose)
		return executor.Execute(&command)
	})
}

// Bring the source's cached `origin` branches up to date before a new clone
// takes its starting commit from them, as a person fetches before branching.
// The fetch lands in the source repository rather than the clone because
// clone recovery requires the session's base commit there.
func refreshSourceOrigin(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository, originURL string, githubToken core.GithubTokenSource) error {
	// Sessions provision concurrently, and two fetches into one repository
	// race on its ref locks. One fetch at a time per repository.
	lock, releaseLock := sourceFetchLock(target, repository)
	defer releaseLock()
	for !lock.TryLock() {
		if executor.CancellationRequested() {
			return core.OperationCancelled("operation cancelled while waiting to fetch origin")
		}
		time.Sleep(100 * time.Millisecond)
	}
	defer lock.Unlock()
	purpose := "fetch origin"
	_, err := originNetworkGitStdout(
		core.SshTrafficClassBulk,
		executor,
		target,
		repository,
		"",
		&originTransport{url: originURL},
		githubToken,
		throughOrigin("fetch", "--no-write-fetch-head", "--no-tags", "--no-recurse-submodules", "origin"),
		nil, purpose,
	)
	if err != nil {
		return fmt.Errorf("could not update origin in %s to find the latest starting commit: %w", repository, err)
	}
	return nil
}

func advertisedDefaultBranch(remote string) string {
	for _, line := range rustLines(remote) {
		if rest, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			if name, ok := strings.CutSuffix(rest, "\tHEAD"); ok {
				return name
			}
		}
	}
	return ""
}

// A seed keeps the transport that worked across its HEAD probe and fetches.
// The URL is the effective endpoint under these command-local Git settings.
type originTransport struct {
	url    string
	config []string
}

type originGitArgs func(originTransport) ([]string, error)

func throughOrigin(args ...string) originGitArgs {
	return func(t originTransport) ([]string, error) {
		return slices.Concat(t.config, args), nil
	}
}

// Try the configured transport first. Only GitHub HTTPS requests, including
// the retry after a failed SSH command, can use the session token, so only
// they look it up (#3021). destination, when not empty, is the only path the
// command writes (targets.WritesPathOnManagedTarget); a command that writes
// the user's repository, whose Git directory can be anywhere, gives none.
func originNetworkGitStdout(class core.SshTrafficClass, executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string, destination string, transport *originTransport, githubToken core.GithubTokenSource, argsFor originGitArgs, stdin []byte, purpose string) (string, error) {
	build := func(args []string, purpose string, githubHTTPS bool) (core.CommandSpec, error) {
		if githubHTTPS {
			token, err := githubToken()
			if err != nil {
				return core.CommandSpec{}, fmt.Errorf("resolve GitHub credentials for session: %w", err)
			}
			if token != nil {
				command, err := targets.ManagedGithubCommand(executor, class, target, repository, args, *token)
				return command.WithPurpose(purpose), err
			}
		}
		return managedNetworkGitCommand(executor, class, target, repository, args, purpose)
	}
	commandFor := func(t originTransport, purpose string) (core.CommandSpec, error) {
		args, err := argsFor(t)
		if err != nil {
			return core.CommandSpec{}, err
		}
		built, err := build(args, purpose, core.IsGithubHTTPSURL(t.url))
		if err == nil && len(stdin) != 0 {
			// SSH reads the token line before handing stdin to Git.
			prefix, _ := built.SensitiveStdin()
			built = built.WithSensitiveStdin(slices.Concat(prefix, stdin))
		}
		if err != nil || destination == "" {
			return built, err
		}
		return targets.WritesPathOnManagedTarget(built, target, destination), nil
	}
	command, err := commandFor(*transport, purpose)
	if err != nil {
		return "", err
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return "", err
	}
	stdout, sshError := commandStdout(output, purpose)
	if sshError == nil {
		return stdout, nil
	}
	if !core.UsesGithubSSHRewritePrefix(transport.url) {
		return "", sshError
	}
	https, err := originHTTPSRetry(executor, target, repository, transport.url)
	if err != nil {
		return "", fmt.Errorf("%v; prepare HTTPS retry: %w", sshError, err)
	}
	if https == nil {
		return "", sshError
	}
	httpsPurpose := purpose + " over HTTPS"
	httpsCommand, err := commandFor(*https, httpsPurpose)
	if err != nil {
		return "", fmt.Errorf("%v; %w", sshError, err)
	}
	httpsOutput, err := executor.Execute(&httpsCommand)
	if err != nil {
		return "", err
	}
	stdout, httpsError := commandStdout(httpsOutput, httpsPurpose)
	if httpsError != nil {
		return "", fmt.Errorf("%v; %v", sshError, httpsError)
	}
	*transport = *https
	return stdout, nil
}

// Always fetch through origin so Git applies its tracking and pruning
// settings. Before sending a token, verify where Git will take the retry.
func originHTTPSRetry(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository, originURL string) (*originTransport, error) {
	var config []string
	for _, prefix := range core.GithubSSHRewritePrefixes {
		config = append(config, "-c", "url.https://github.com/.insteadOf="+prefix)
	}
	resolve := func(config []string) (string, error) {
		return managedGitStdout(executor, target, repository,
			append(config, "remote", "get-url", "origin"), "inspect HTTPS retry remote")
	}
	retryURL, err := resolve(config)
	if err != nil {
		return nil, err
	}
	if retryURL == originURL {
		// Git expands insteadOf only once. For an alias already expanded
		// to SSH, reset origin's URL list for this command. Older Git
		// ignores the reset and keeps SSH, so the check below still applies.
		url, ok := core.CanonicalGithubHTTPSURL(originURL, core.ShorthandRejected)
		if !ok {
			return nil, nil
		}
		config = []string{"-c", "remote.origin.url=", "-c", "remote.origin.url=" + url}
		retryURL, err = resolve(config)
		if err != nil {
			return nil, err
		}
	}
	if !core.IsGithubHTTPSURL(retryURL) {
		return nil, nil
	}
	return &originTransport{url: retryURL, config: config}, nil
}

// sourceFetchLockLocks is the `static LOCKS` nested in `source_fetch_lock`
// in Rust: the lock of each source repository. Rust keeps a weak reference
// and drops an entry once no one holds or waits for its lock; Go counts the
// holders instead.
var sourceFetchLockLocks = struct {
	mu    sync.Mutex
	slots map[string]*sourceFetchLockSlot
}{slots: map[string]*sourceFetchLockSlot{}}

type sourceFetchLockSlot struct {
	lock    sync.Mutex
	holders int
}

// sourceFetchLock is the lock one fetch into `repository` on `target` takes,
// and the function that gives the lock up as a holder (after Unlock).
func sourceFetchLock(target core.ManagedWorktreeTarget, repository string) (*sync.Mutex, func()) {
	var key string
	switch target := target.(type) {
	case core.ManagedWorktreeTargetLocal:
		key = "local|" + repository
	case core.ManagedWorktreeTargetSsh:
		key = "ssh|" + target.Destination + "|" + repository
	default:
		panic(fmt.Sprintf("unknown managed worktree target %T", target))
	}
	sourceFetchLockLocks.mu.Lock()
	defer sourceFetchLockLocks.mu.Unlock()
	slot := sourceFetchLockLocks.slots[key]
	if slot == nil {
		slot = &sourceFetchLockSlot{}
		sourceFetchLockLocks.slots[key] = slot
	}
	slot.holders++
	return &slot.lock, func() {
		sourceFetchLockLocks.mu.Lock()
		defer sourceFetchLockLocks.mu.Unlock()
		slot.holders--
		if slot.holders == 0 {
			delete(sourceFetchLockLocks.slots, key)
		}
	}
}

// A Git command that contacts the remote, which must fail rather than wait
// for credentials no one is present to give (unattendedOnManagedTarget).
func managedNetworkGitCommand(executor core.CommandExecutor, class core.SshTrafficClass, target core.ManagedWorktreeTarget, directory string, args []string, purpose string) (core.CommandSpec, error) {
	return unattendedOnManagedTarget(executor, target, managedGitCommand(class, target, directory, args, purpose))
}

// unattendedOnManagedTarget prepares command, Git that may reach a remote and
// that targets.ManagedTargetCommand built for target, to run with no one
// present: on this machine through core.UnattendedNetworkGit. Over SSH the
// far side has no terminal, so Git cannot prompt there, and the command is
// returned as built.
func unattendedOnManagedTarget(executor core.CommandExecutor, target core.ManagedWorktreeTarget, command core.CommandSpec) (core.CommandSpec, error) {
	if _, local := target.(core.ManagedWorktreeTargetLocal); local {
		if err := core.UnattendedNetworkGit(&command, executor); err != nil {
			return core.CommandSpec{}, err
		}
	}
	return command, nil
}

// unattendedCloneOnManagedTarget is unattendedOnManagedTarget for a `git
// clone`: on this machine SSH cannot ask a question
// (core.UnattendedGitEnvironment), but the command gets no SSH command of
// Mjolnir's. Git reads a clone's configuration in the repository the clone
// creates, so a core.sshCommand that an includeIf.gitdir rule gives that
// repository applies to the clone, and core.UnattendedNetworkGit's read before
// the clone cannot see it.
func unattendedCloneOnManagedTarget(target core.ManagedWorktreeTarget, command core.CommandSpec) core.CommandSpec {
	if _, local := target.(core.ManagedWorktreeTargetLocal); local {
		core.UnattendedGitEnvironment(&command)
	}
	return command
}

func managedGitCommand(class core.SshTrafficClass, target core.ManagedWorktreeTarget, directory string, args []string, purpose string) core.CommandSpec {
	commandArgs := append([]string{"-C", directory, "-c", core.GitRefLockWaitConfig}, args...)
	return targets.ManagedTargetCommand(class, target, "git", commandArgs).WithPurpose(purpose)
}

func checkedCommandBytes(output core.CommandOutput, purpose string) ([]byte, error) {
	if output.Status != 0 {
		return nil, fmt.Errorf("%s failed with status %d: %s", purpose, output.Status, core.RedactGitDiagnostic(strings.TrimSpace(lossyText(output.Stderr))))
	}
	return output.Stdout, nil
}

func trimmedCommandText(data []byte, purpose string) (string, error) {
	stdout, err := stringFromUTF8(data)
	if err != nil {
		return "", fmt.Errorf("%s produced non-UTF-8 output: %w", purpose, err)
	}
	return strings.TrimRight(stdout, "\r\n"), nil
}

func commandStdout(output core.CommandOutput, purpose string) (string, error) {
	data, err := checkedCommandBytes(output, purpose)
	if err != nil {
		return "", err
	}
	return trimmedCommandText(data, purpose)
}

func managedGitBytes(executor core.CommandExecutor, target core.ManagedWorktreeTarget, directory string, args []string, purpose string) ([]byte, error) {
	command := managedGitCommand(core.SshTrafficClassControl, target, directory, args, purpose)
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	return checkedCommandBytes(output, purpose)
}

func managedGitStdout(executor core.CommandExecutor, target core.ManagedWorktreeTarget, directory string, args []string, purpose string) (string, error) {
	data, err := managedGitBytes(executor, target, directory, args, purpose)
	if err != nil {
		return "", err
	}
	return trimmedCommandText(data, purpose)
}

// An absolute path Git printed on `target`: canonical on this machine, so it
// compares equal to every other local repository path, and kept as POSIX
// text on a remote one.
func gitOutputPath(target core.ManagedWorktreeTarget, path string) (string, error) {
	if _, local := target.(core.ManagedWorktreeTargetLocal); local {
		return core.CanonicalGitOutputPath(path)
	}
	return path, nil
}

// lossyText is Rust's `String::from_utf8_lossy`.
func lossyText(bytes []byte) string {
	if utf8.Valid(bytes) {
		return string(bytes)
	}
	var text strings.Builder
	for len(bytes) > 0 {
		r, size := utf8.DecodeRune(bytes)
		if r == utf8.RuneError && size == 1 {
			text.WriteRune(utf8.RuneError)
		} else {
			text.Write(bytes[:size])
		}
		bytes = bytes[size:]
	}
	return text.String()
}

// Resolve a checkout's stable repository root, collapsing linked worktrees
// onto the main worktree when Git exposes the shared `.git` directory. The
// boolean is false when the directory is not in a repository.
func resolveGitRoot(target core.ManagedWorktreeTarget, directory string, executor core.CommandExecutor) (string, bool, error) {
	// The expected non-repository diagnostic must be stable across locales;
	// every other Git failure remains an error.
	args := []string{"-C", directory, "rev-parse", "--show-toplevel"}
	var command core.CommandSpec
	if _, local := target.(core.ManagedWorktreeTargetLocal); local {
		command = core.NewCommandSpec("git", args)
		command.Env["LC_ALL"] = "C"
	} else {
		command = targets.ManagedTargetCommand(
			core.SshTrafficClassControl,
			target,
			"git",
			args,
		)
	}
	command = command.WithPurpose("resolve project Git root")
	output, err := executor.Execute(&command)
	if err != nil {
		return "", false, err
	}
	if output.Status != 0 {
		if core.ReadGitRepositoryAbsence(output.Status, output.Stderr) != core.GitRepositoryNotAbsent {
			return "", false, nil
		}
		return "", false, fmt.Errorf("resolve project Git root failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	stdout, err := stringFromUTF8(output.Stdout)
	if err != nil {
		return "", false, fmt.Errorf("project Git root was not UTF-8: %w", err)
	}
	root := strings.TrimRight(stdout, "\r\n")
	// A project's root is a path of the target's operating system.
	if !core.IsAbsoluteForSSH(managedTargetOS(target), root) {
		return "", false, fmt.Errorf("resolve project Git root returned a non-absolute path: %s", root)
	}
	commonOutput, err := managedGitStdout(
		executor,
		target,
		directory,
		[]string{"rev-parse", "--path-format=absolute", "--git-common-dir"},
		"resolve project Git common directory",
	)
	if err != nil {
		return "", false, err
	}
	common, err := core.ResolveGitPath(managedTargetOS(target), root, commonOutput)
	if err != nil {
		return "", false, err
	}
	repository, err := core.MainWorkingTree(managedTargetOS(target), root, common, func(directory string, args []string) (string, error) {
		return managedGitStdout(executor, target, directory, args, "check whether the project repository is bare")
	})
	if err != nil {
		return "", false, err
	}
	repository, err = gitOutputPath(target, repository)
	if err != nil {
		return "", false, err
	}
	return repository, true, nil
}

// Which checkout each still-empty target repository is seeded from, or `None`
// when this connect must not seed at all. A converting resume carries the
// session's own checkout; every other seed comes from the bundle's local path.
// Reshape a raw session's record for the workspace target it is moving into.
func applyRawToWorkspace(record *core.SessionRecord, conversion *rawToWorkspaceConversion) error {
	project := record.Project
	if project == nil {
		copied := conversion.project
		project = &copied
		record.Project = project
	}
	if !sameAcceptedProject(project, &conversion.project) {
		return errors.New("the accepted project changed while preparing the checkout transition")
	}
	// Copy on write: the snapshot may be shared with the conversion.
	updated := *project
	updated.NetworkSources = make(map[string]core.NetworkGitSource, len(project.NetworkSources)+1)
	for id, source := range project.NetworkSources {
		updated.NetworkSources[id] = source
	}
	updated.NetworkSources[conversion.repositoryID] = conversion.source.Network
	record.Project = &updated
	record.ProjectDirectory = nil
	record.ManagedWorktree = nil
	return nil
}

func optionalStringsEqual(a *string, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sameAcceptedProject reports whether two snapshots describe the same
// accepted project: the same repository definition, each repository
// resolved to the same identity. Sources and sizing may differ.
func sameAcceptedProject(a, b *core.ProjectBundleSnapshot) bool {
	return a.Bundle.SameRepositoryDefinition(b.Bundle) && maps.Equal(a.Identities, b.Identities)
}

// A resume that changes how a session is represented, resolved before the
// session record or the configuration changes.
//
//sumtype:decl
type resumeConversion interface{ isResumeConversion() }

type resumeConversionRawToWorkspace struct {
	value *rawToWorkspaceConversion
}

type resumeConversionWorkspaceToRaw struct {
	value workspaceToRawConversion
}

func (resumeConversionRawToWorkspace) isResumeConversion() {}
func (resumeConversionWorkspaceToRaw) isResumeConversion() {}

// Rust: `ResumeConversion::raw_to_workspace`.
func worktreeResumeConversionRawToWorkspace(self resumeConversion) *rawToWorkspaceConversion {
	if conversion, ok := self.(resumeConversionRawToWorkspace); ok {
		return conversion.value
	}
	return nil
}

// Rust: `ResumeConversion::workspace_to_raw`.
func worktreeResumeConversionWorkspaceToRaw(self resumeConversion) *workspaceToRawConversion {
	if conversion, ok := self.(resumeConversionWorkspaceToRaw); ok {
		value := conversion.value
		return &value
	}
	return nil
}

// Everything a workspace-to-raw resume needs. The worktree does not exist yet:
// the record names it first, so a failure cleans it up through the same path
// as a new raw session's.
type workspaceToRawConversion struct {
	worktree core.ManagedWorktree
	// The first move retires this session's checkout but deliberately keeps
	// its `mj/<session>` branch for source recovery. Reattach that branch on
	// the return move instead of trying to create it a second time.
	reuseExistingBranch bool
}

// Reshape a bundle session's record for the checkout it is moving into. The
// bundle stays: it still describes the repository the checkout came from.
func applyWorkspaceToRaw(record *core.SessionRecord, conversion *workspaceToRawConversion) {
	record.ProjectDirectory = nil
	worktree := conversion.worktree
	record.ManagedWorktree = &worktree
}

// Everything a raw-to-workspace transition needs before the session record
// changes. The accepted bundle remains the session's bundle.
type rawToWorkspaceConversion struct {
	// The checkout whose branch, head commit, and dirty state move into the
	// target. For a managed session this is the session's own worktree, not
	// the user's primary checkout.
	checkout string
	// The repository in the accepted bundle that corresponds to this checkout.
	repositoryID string
	// The accepted repository's target layout.
	destination string
	// The accepted bundle snapshot, retained if the older record had only a
	// configuration-backed definition.
	project core.ProjectBundleSnapshot
	// The network source the workspace target will use, without URL
	// credentials. Configured GitHub sources remain authoritative;
	// local-source bundles use the live checkout's resolved remote, and
	// the preview asks that remote for its default branch.
	source core.ResolvedGitSource
	// Removed once the target holds the checkout, and only then.
	retire *core.ManagedWorktree
}

// remoteRawRecoveryRefusal answers a Resume onto another target of a remote
// raw checkout whose host loss is not confirmed. Resume and its preflight both
// answer with it, so a reachable host gets the same words from each.
func remoteRawRecoveryRefusal(session *core.SessionRecord, classification TargetLossClassification) core.Refusal {
	if _, reachable := classification.(TargetLossClassificationReachable); reachable {
		return core.RefusalPreconditionf("The recorded SSH host %s is reachable. Resume this session there.", remoteRawHost(session)).Final()
	}
	return core.RefusalPreconditionf("Loss of SSH host %s is unconfirmed. Restore access and resume this session there.", remoteRawHost(session)).Final()
}

func remoteRawHost(session *core.SessionRecord) string {
	if target, machine, found, err := lossPlacement(session); err == nil && found {
		switch locator := target.(type) {
		case core.TargetLocatorSshBare:
			return locator.Host
		case core.TargetLocatorSshHostBare:
			return locator.Host
		default:
		}
		if machine != nil {
			return machine.String()
		}
	}
	return session.TargetTemplateID
}

// Plan a raw-to-workspace transition from an `OriginDelta` archive without
// touching the (possibly retired or deleted) local checkout on disk.
func planRawToWorkspaceFromOriginDelta(session *core.SessionRecord, archiveManifest *core.ArchiveManifest, config *core.Config, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	if len(archiveManifest.Repositories) != 1 {
		return rawToWorkspaceConversion{}, errors.New("a raw checkout can only transition with a single-repository archive")
	}
	return planRawToWorkspaceFromMetadata(session, &archiveManifest.Repositories[0].Metadata, config, executor)
}

func rawRecoveryBundleRefusal() core.Refusal {
	return core.RefusalPreconditionf("This session's project bundle has more than one repository, and only a single-repository bundle can move into an isolated workspace.").Final()
}

func planRawToWorkspaceFromMetadata(session *core.SessionRecord, metadata *core.RepositoryMetadata, config *core.Config, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	originDeltaOnly := metadata.OriginDelta != nil && !metadata.OriginDelta.HistoryCutoff
	historyOnly := metadata.OriginDelta == nil && metadata.ReviewRefsMetadataOnly
	if !originDeltaOnly && !historyOnly {
		return rawToWorkspaceConversion{}, errors.New("raw recovery requires origin-delta or history-only metadata")
	}
	if metadata.Origin == "" {
		return rawToWorkspaceConversion{}, client.OriginlessRawRefusal()
	}
	if metadata.CheckoutSubdirectory != nil {
		return rawToWorkspaceConversion{}, core.RefusalPreconditionf("This session opens a subdirectory of its checkout. Only a whole checkout can move to an isolated target.").Final()
	}
	if err := core.ValidateNetworkURL(metadata.Origin); err != nil {
		return rawToWorkspaceConversion{}, core.RefusalPreconditionf("The archived origin is not a network Git URL, so this session's checkout cannot move to another target.").Final().Wrap(fmt.Errorf("archived origin %s: %w", core.RustDebugString(metadata.Origin), err))
	}
	// Older attached sessions may have neither an accepted project snapshot
	// nor a reachable configured directory. The archive's network origin is
	// the identity available after host loss; never inspect the missing path.
	var project core.ProjectBundleSnapshot
	if session.Project != nil {
		project = *session.Project
	} else {
		var bundle core.ProjectBundle
		if existing := session.ProjectBundle(config); existing != nil {
			bundle = *existing
		} else {
			var local *string
			if directory, ok := session.RecordCheckout().ProjectDirectory(); ok {
				local = &directory
			}
			bundle = core.ProjectBundle{
				PrimaryRepo: metadata.ID,
				Repositories: []core.ProjectRepository{{
					ID:           metadata.ID,
					Github:       nil,
					Local:        local,
					Destination:  metadata.RelativeDestination,
					GitRef:       nil,
					MbxNamespace: nil,
				}},
			}
		}
		if len(bundle.Repositories) != 1 {
			return rawToWorkspaceConversion{}, rawRecoveryBundleRefusal()
		}
		identity := core.RepositoryIdentityFromRemote(metadata.Origin)
		if identity == nil {
			return rawToWorkspaceConversion{}, core.RefusalPreconditionf("The archived origin cannot identify the project, so this checkout cannot move to another target.").Final().
				Wrap(errors.New("archived origin has no network identity"))
		}
		project = core.ProjectBundleSnapshot{
			Identities:       map[string]core.RepositoryIdentity{bundle.PrimaryRepo: identity},
			Bundle:           bundle,
			NetworkSources:   map[string]core.NetworkGitSource{},
			PlainDirectories: nil,
		}
	}
	if project.PrimaryIsPlainDirectory() {
		return rawToWorkspaceConversion{}, core.RefusalPreconditionf("A directory project without a committed Git checkout cannot move to an isolated target.").Final()
	}
	if len(project.Bundle.Repositories) != 1 {
		return rawToWorkspaceConversion{}, rawRecoveryBundleRefusal()
	}
	if _, err := project.Key(); err != nil {
		return rawToWorkspaceConversion{}, err
	}
	var repository *core.ProjectRepository
	for i := range project.Bundle.Repositories {
		if project.Bundle.Repositories[i].ID == project.Bundle.PrimaryRepo {
			repository = &project.Bundle.Repositories[i]
			break
		}
	}
	if repository == nil {
		return rawToWorkspaceConversion{}, errors.New("accepted project primary repository is missing")
	}
	archiveSource := core.NetworkGitSource{
		FetchURL: metadata.Origin,
		PushURLs: metadata.PushURLs,
	}
	source := archiveSource
	if repository.Github != nil {
		configured, err := core.ResolveRepository(repository, executor)
		if err != nil {
			return rawToWorkspaceConversion{}, err
		}
		configuredID := core.RepositoryIdentityFromRemote(configured.FetchURL)
		archiveID := core.RepositoryIdentityFromRemote(archiveSource.FetchURL)
		if configuredID != nil && configuredID == archiveID {
			source = configured
		}
	}
	var retire *core.ManagedWorktree
	if worktree := session.ManagedWorktree; worktree != nil {
		exists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.WorktreeRoot)
		if err != nil {
			return rawToWorkspaceConversion{}, err
		}
		if exists {
			cloned := *worktree
			retire = &cloned
		}
	}
	checkout := metadata.RelativeDestination
	if directory, ok := session.RecordCheckout().ProjectDirectory(); ok {
		checkout = directory
	}
	return newRawToWorkspaceConversion(checkout, repository, project, core.ResolvedGitSource{Network: source}, retire), nil
}

// newRawToWorkspaceConversion is the conversion every raw-to-workspace
// planner returns. Its source becomes the new workspace's remote, the
// accepted project's network source and the move preview's URLs.
func newRawToWorkspaceConversion(checkout string, repository *core.ProjectRepository, project core.ProjectBundleSnapshot, source core.ResolvedGitSource, retire *core.ManagedWorktree) rawToWorkspaceConversion {
	return rawToWorkspaceConversion{
		checkout:     checkout,
		repositoryID: repository.ID,
		destination:  repository.Destination,
		project:      project,
		source:       source,
		retire:       retire,
	}
}

// Resolve a history-only mirror's recorded network source without probing its checkout.
func historyOnlyMirrorSource(session *core.SessionRecord, config *core.Config, repositoryID string) (core.NetworkGitSource, bool, error) {
	bundle := session.ProjectBundle(config)
	if bundle == nil {
		return core.NetworkGitSource{}, false, errors.New("session bundle is missing")
	}
	var repository *core.ProjectRepository
	for i := range bundle.Repositories {
		if bundle.Repositories[i].ID == repositoryID {
			repository = &bundle.Repositories[i]
			break
		}
	}
	if repository == nil {
		return core.NetworkGitSource{}, false, errors.New("session repository is missing")
	}
	if source := session.Project.NetworkSource(repository.ID); source != nil {
		return *source, true, nil
	}
	if repository.Github != nil {
		source, err := core.ResolveRepository(repository, core.ProcessExecutor{})
		if err != nil {
			return core.NetworkGitSource{}, false, err
		}
		return source, true, nil
	}
	return core.NetworkGitSource{}, false, nil
}

var errHistoryOnlyOrigin = errors.New("history-only mirror has no recorded network origin")

// A raw history-only mirror has no Git. Decide whether the record alone
// can supply the fresh checkout, even while the original host is reachable.
func rawHistoryOnlyMirrorMetadata(session *core.SessionRecord, config *core.Config) (core.RepositoryMetadata, error) {
	bundle := session.ProjectBundle(config)
	if bundle == nil {
		return core.RepositoryMetadata{}, errHistoryOnlyOrigin
	}
	if len(bundle.Repositories) != 1 {
		return core.RepositoryMetadata{}, rawRecoveryBundleRefusal()
	}
	repository := &bundle.Repositories[0]
	if repository.ID != bundle.PrimaryRepo {
		return core.RepositoryMetadata{}, errors.New("accepted project primary repository is missing")
	}
	source, found, err := historyOnlyMirrorSource(session, config, repository.ID)
	if err != nil {
		return core.RepositoryMetadata{}, err
	}
	if !found || core.ValidateNetworkURL(source.FetchURL) != nil {
		return core.RepositoryMetadata{}, errHistoryOnlyOrigin
	}
	return core.RepositoryMetadata{
		ID:                     repository.ID,
		RelativeDestination:    repository.Destination,
		Origin:                 source.FetchURL,
		PushURLs:               source.PushURLs,
		ReviewRefsMetadataOnly: true,
	}, nil
}

// ValidateHistoryOnlySuspend checks attached Git checkouts only. A nil
// executor limits the decision to recorded evidence.
func ValidateHistoryOnlySuspend(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) error {
	checkout, attached := session.RecordCheckout().(core.CheckoutAttached)
	if !attached || session.Project.PrimaryIsPlainDirectory() {
		return nil
	}
	_, err := rawHistoryOnlyMirrorMetadata(session, config)
	if !errors.Is(err, errHistoryOnlyOrigin) {
		return err
	}
	// Older local sessions did not record plain folders. A folder can be
	// opened as plain even when missing Git or a broken link hides a checkout.
	if session.Project == nil && executor != nil && localAttachedCheckout(session, config) {
		resolved, probeErr := core.ResolveLocalDirectory(checkout.Path, executor)
		var missing core.RepositoryUnavailableDirectory
		if probeErr != nil && !errors.As(probeErr, &missing) && !core.PathAbsent(probeErr) {
			return probeErr
		}
		if probeErr == nil {
			switch resolved.Plain {
			case core.PlainDirectoryNoRepository, core.PlainDirectoryNoCommit:
				return nil
			case core.PlainDirectoryGitUnavailable:
				found, lookupErr := core.HasLocalGitEntry(resolved.CheckoutRoot, executor)
				if lookupErr != nil || !found {
					return lookupErr
				}
			case "", core.PlainDirectoryRepositoryUnusable, core.PlainDirectoryUnrecorded:
				// A committed checkout or an inconclusive probe still requires an origin.
			}
		}
	}
	return core.RefusalPreconditionf("This checkout has no recorded network origin, so --history-only cannot rebuild it. If the checkout is available, suspend without --history-only. If the host is lost, use %s or %s.", core.MjCommand("suspend --without-checkpoint --yes"), core.MjCommand("destroy")).Final().Wrap(err)
}

func localAttachedCheckout(session *core.SessionRecord, config *core.Config) bool {
	if session.Target != nil {
		_, local := session.Target.(core.TargetLocatorLocalBare)
		return local
	}
	_, local := mirrorOwnerTarget(session, config).(core.ManagedWorktreeTargetLocal)
	return local
}

func lostHistoryOnlyCheckoutRefusal() core.Refusal {
	return core.RefusalPreconditionf("The history-only mirror contains no captured Git and has no recorded network origin, so the lost checkout cannot be restored.").Final()
}

func planRawHistoryOnlyMirror(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	metadata, err := rawHistoryOnlyMirrorMetadata(session, config)
	if errors.Is(err, errHistoryOnlyOrigin) {
		return rawToWorkspaceConversion{}, lostHistoryOnlyCheckoutRefusal()
	}
	if err != nil {
		return rawToWorkspaceConversion{}, err
	}
	return planRawToWorkspaceFromMetadata(session, &metadata, config, executor)
}

// Plan the fresh workspace that a history-only recovery copy of a raw
// checkout resumes into: an attached or borrowed directory, or a managed
// clone or worktree. The copy holds no Git, so only the network source
// matters. On this machine an attached directory supplies it, and a managed
// checkout's source repository does; after a confirmed host loss (the plan
// still needs the daemon's decision) the record does.
// Preview and Resume both plan here.
func planHistoryOnlyRawConversion(session *core.SessionRecord, checkout core.Checkout, plan client.ResumePlan, config *core.Config, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	switch plan {
	case client.ResumePlanNeedsDaemonDecision:
		return planRawHistoryOnlyMirror(session, config, executor)
	case client.ResumePlanRawToWorkspace:
		project, err := rawConversionProject(session, checkout, config, executor)
		if err != nil {
			return rawToWorkspaceConversion{}, err
		}
		return planRawToWorkspaceWithCheckout(checkout, &project, true, executor)
	default:
		return rawToWorkspaceConversion{}, fmt.Errorf("resume plan %d does not convert a raw checkout", plan)
	}
}

// Resolve a raw session's accepted project and plan its checkout transition.
// Reads Git; changes neither the record nor configuration.
func planRawToWorkspaceForSession(session *core.SessionRecord, checkout core.Checkout, config *core.Config, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	project, err := rawConversionProject(session, checkout, config, executor)
	if err != nil {
		return rawToWorkspaceConversion{}, err
	}
	return planRawToWorkspaceWithCheckout(checkout, &project, false, executor)
}

// rawConversionProject is the accepted project of a raw session. An older
// record has none and reads its configured repository, which fails first when
// the checkout is gone; the checkout's own refusal says so.
func rawConversionProject(session *core.SessionRecord, checkout core.Checkout, config *core.Config, executor core.CommandExecutor) (core.ProjectBundleSnapshot, error) {
	project, err := acceptedProjectSnapshot(session, config, executor)
	var unavailable core.RepositoryUnavailable
	if errors.As(err, &unavailable) {
		if _, checkoutErr := rawCheckoutRepository(checkout); checkoutErr != nil {
			if _, refused := core.RefusalOf(checkoutErr); refused {
				return core.ProjectBundleSnapshot{}, checkoutErr
			}
		}
	}
	return project, err
}

// rawWorkingDirectoryGone refuses a raw session whose own checkout is gone.
const rawWorkingDirectoryGone = "This session's working directory is missing or is no longer a Git repository. Restore it"

// rawCheckoutRepository is the canonical repository behind a raw checkout:
// the source repository of a managed checkout, or the repository of an
// attached or borrowed directory. A repository that is missing, or a
// directory that is no longer a Git repository, is refused without its path,
// and not as final, since restoring it makes the same request work; any other
// failure to read it is not refused. Other checkouts have none.
func rawCheckoutRepository(checkout core.Checkout) (string, error) {
	var path string
	var missing core.Refusal
	switch resolved := checkout.(type) {
	case core.CheckoutManagedWorktree:
		path = resolved.Worktree.SourceRepository
		missing = core.RefusalPreconditionf("The repository this session's managed checkout was created from is missing or is no longer a Git repository. Restore it")
	case core.CheckoutAttached, core.CheckoutBorrowed:
		directory, ok := checkout.ProjectDirectory()
		if !ok {
			return "", errors.New("a raw session has no project directory")
		}
		path = directory
		missing = core.RefusalPreconditionf(rawWorkingDirectoryGone)
	default:
		return "", nil
	}
	repository, err := core.CanonicalRepository(path)
	var unavailable core.RepositoryUnavailable
	if errors.As(err, &unavailable) {
		return "", missing.Wrap(err)
	}
	return repository, err
}

func acceptedProjectSnapshot(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor) (core.ProjectBundleSnapshot, error) {
	if session.Project != nil {
		return *session.Project, nil
	}
	bundle := session.ProjectBundle(config)
	if bundle == nil {
		return core.ProjectBundleSnapshot{}, errors.New("raw session has no accepted project bundle")
	}
	return mjimport.Snapshot(bundle, executor, false)
}

// historyOnly plans for a recovery copy without Git. Such a copy keeps no
// Git, remote settings included, so a managed checkout resumes as a fresh
// checkout from the origin of the repository it was cloned from, as Git
// resolves it now. An in-place resume re-clones from the same origin.
func planRawToWorkspaceWithCheckout(checkout core.Checkout, project *core.ProjectBundleSnapshot, historyOnly bool, executor core.CommandExecutor) (rawToWorkspaceConversion, error) {
	projectDirectory, ok := checkout.ProjectDirectory()
	if !ok {
		return rawToWorkspaceConversion{}, errors.New("a raw session has no project directory")
	}
	// A plain folder has no repository to clone from and no commits to carry,
	// so it cannot become a bundle workspace. Say so instead of letting Git
	// answer for a checkout that does not exist.
	if project.PrimaryIsPlainDirectory() {
		return rawToWorkspaceConversion{}, core.RefusalUnusablef("This session's project is a directory without a committed Git checkout, so it cannot move into an isolated workspace. Choose a local bare target.").Final()
	}
	// The checkpoint describes the session's directory as if it were the
	// repository root, so only a whole checkout can move. Each branch checks
	// this against paths from one domain: the record's own paths for a managed
	// worktree, Git's canonical paths for an inspected checkout — the record
	// may reach the same checkout through a symlink (macOS temp directories).
	const subdirectory = "This session opens a subdirectory of its checkout, and only a whole checkout can move into an isolated workspace. Choose a local bare target."
	var checkoutPath string
	var sourceRepository string
	// The repository whose origin remote gives the network source of a
	// removed managed checkout.
	var originRepository string
	var retire *core.ManagedWorktree
	switch resolved := checkout.(type) {
	case core.CheckoutManagedWorktree:
		worktree := resolved.Worktree
		if !core.HostPathEqual(worktree.WorktreeRoot, projectDirectory) {
			return rawToWorkspaceConversion{}, core.RefusalUnusablef(subdirectory).Final()
		}
		repository, err := rawCheckoutRepository(checkout)
		if err != nil {
			return rawToWorkspaceConversion{}, err
		}
		// Git run in a folder that has replaced the checkout answers for the
		// source repository around it (#3369). A missing checkout still
		// plans: Resume of an older session plans after its checkout was
		// retired, and Move refuses a missing one before planning. A recovery
		// copy without Git reads nothing from the checkout.
		if !historyOnly {
			exists, err := managedWorktreeCheckoutExists(executor, worktree)
			if err != nil {
				return rawToWorkspaceConversion{}, err
			}
			if exists {
				holdsGit, _, err := holdsOwnGitCheckout(executor, worktree.Target, worktree.WorktreeRoot)
				if err != nil {
					return rawToWorkspaceConversion{}, err
				}
				if !holdsGit {
					return rawToWorkspaceConversion{}, core.RefusalPreconditionf(rawWorkingDirectoryGone).
						Wrap(fmt.Errorf("managed checkout %s is not the top level of its own Git working tree", worktree.WorktreeRoot))
				}
			}
		}
		checkoutPath = worktree.WorktreeRoot
		sourceRepository = repository
		if historyOnly {
			originRepository = worktree.SourceRepository
		}
		cloned := *worktree
		retire = &cloned
	case core.CheckoutAttached, core.CheckoutBorrowed:
		repository, err := rawCheckoutRepository(checkout)
		if err != nil {
			return rawToWorkspaceConversion{}, err
		}
		inspection, err := inspectRawProject(executor, core.ManagedWorktreeTargetLocal{}, projectDirectory)
		if err != nil {
			return rawToWorkspaceConversion{}, err
		}
		if !core.HostPathEqual(inspection.sourceProjectDirectory, inspection.sourceRepository) {
			return rawToWorkspaceConversion{}, core.RefusalUnusablef(subdirectory).Final()
		}
		checkoutPath = inspection.sourceProjectDirectory
		sourceRepository = repository
	case core.CheckoutManagedWorkspace:
		return rawToWorkspaceConversion{}, errors.New("a bundle workspace cannot be converted as a raw checkout")
	default:
		return rawToWorkspaceConversion{}, fmt.Errorf("unknown checkout %T", checkout)
	}
	if len(project.Bundle.Repositories) != 1 {
		return rawToWorkspaceConversion{}, core.RefusalUnusablef("This session's project bundle has more than one repository, and only a single-repository bundle can move into an isolated workspace. Choose a local bare target.").Final()
	}
	if _, err := project.Key(); err != nil {
		return rawToWorkspaceConversion{}, err
	}
	var repository *core.ProjectRepository
	for i := range project.Bundle.Repositories {
		if project.Bundle.Repositories[i].ID == project.Bundle.PrimaryRepo {
			repository = &project.Bundle.Repositories[i]
			break
		}
	}
	if repository == nil {
		return rawToWorkspaceConversion{}, errors.New("accepted project primary repository is missing")
	}
	var source core.ResolvedGitSource
	var err error
	switch {
	case repository.Github != nil:
		source.Network, err = core.ResolveRepository(repository, executor)
		if err != nil {
			return rawToWorkspaceConversion{}, err
		}
	case originRepository != "":
		source.Network, err = core.ResolveRepositoryOrigin(originRepository, executor)
		if err != nil {
			return rawToWorkspaceConversion{}, fmt.Errorf("bundle repository %s has no network source in the origin remote of %s: %w", core.RustDebugString(repository.ID), originRepository, err)
		}
	default:
		source, err = core.ResolveLocalRepository(checkoutPath, executor)
		if err = explainLocalRemoteRepair(err); err != nil {
			return rawToWorkspaceConversion{}, fmt.Errorf("bundle repository %s has no network source for %s: add one (for example `git remote add origin <url>`) or resume this session on a bare target: %w", core.RustDebugString(repository.ID), checkoutPath, err)
		}
	}
	sourceIdentity, err := core.CheckoutRemoteIdentity(checkoutPath, source.Network.FetchURL)
	if err != nil {
		return rawToWorkspaceConversion{}, err
	}
	acceptedIdentity, ok := project.Identities[repository.ID]
	if !ok {
		return rawToWorkspaceConversion{}, errors.New("accepted project repository identity is missing")
	}
	local, isLocal := acceptedIdentity.(core.RepositoryIdentityLocal)
	if acceptedIdentity != sourceIdentity && !(isLocal && core.HostPathEqual(local.Root, sourceRepository)) {
		return rawToWorkspaceConversion{}, core.RefusalPreconditionf("Repository %s now resolves to a different Git repository than the one this session started with. Restore its original Git remote or bundle source, or choose a local bare target.", core.RustDebugString(repository.ID))
	}
	return newRawToWorkspaceConversion(checkoutPath, repository, *project, source, retire), nil
}

type legacyRawConversionSnapshot struct {
	repository     checkpoint.RepositorySnapshot
	untrackedPaths []string
	packDir        string
}

// cleanup removes the temporary directory that holds the snapshot's pack.
// Rust removes it when the snapshot is dropped, so whoever is done with the
// snapshot calls this once.
func (s *legacyRawConversionSnapshot) cleanup() error {
	if s.packDir == "" {
		return nil
	}
	err := os.RemoveAll(s.packDir)
	s.packDir = ""
	return err
}

// Capture an untouched legacy raw checkout using Milestone 1's
// `capture_workspace_snapshot` (`CheckoutOwnership::Raw { launch: None }`,
// discard consent). Returns the origin-delta `RepositorySnapshot`
// (whose pack file lives in `_pack_dir`) and the list of untracked paths that
// remain in the untouched raw checkout for the resume notice.
func captureLegacyRawCheckoutSnapshot(checkoutPath string, repositoryID string, source *core.NetworkGitSource, destination string, git checkpoint.GitCommandRunner) (legacyRawConversionSnapshot, error) {
	packDir, err := os.MkdirTemp("", ".tmp*")
	if err != nil {
		return legacyRawConversionSnapshot{}, fmt.Errorf("create temporary directory for raw snapshot: %w", err)
	}
	result, err := captureLegacyRawCheckoutSnapshotIn(packDir, checkoutPath, repositoryID, source, destination, git)
	if err != nil {
		if removeErr := os.RemoveAll(packDir); removeErr != nil {
			return legacyRawConversionSnapshot{}, errors.Join(err, removeErr)
		}
		return legacyRawConversionSnapshot{}, err
	}
	return result, nil
}

func captureLegacyRawCheckoutSnapshotIn(packDir string, checkoutPath string, repositoryID string, source *core.NetworkGitSource, destination string, git checkpoint.GitCommandRunner) (legacyRawConversionSnapshot, error) {
	packPath := filepath.Join(packDir, repositoryID+".pack")
	origin := source.FetchURL
	repoInput := checkpoint.RepositoryInput{
		ID:             repositoryID,
		Checkout:       checkoutPath,
		Ownership:      checkpoint.CheckoutOwnershipRaw(nil),
		OriginOverride: &origin,
		PackPath:       packPath,
		Exclusions:     checkpoint.ExclusionSource{Kind: checkpoint.ExclusionSourceRemote, Remote: source.FetchURL},
		KeepDir:        nil,
	}
	inputs := []checkpoint.RepositoryInput{repoInput}

	inventory, err := checkpoint.SessionInventory(git, inputs)
	if err != nil {
		return legacyRawConversionSnapshot{}, fmt.Errorf("inspect untracked files in %s: %w", checkoutPath, err)
	}
	var untrackedPaths []string
	if repository, ok := inventory[repositoryID]; ok {
		for _, item := range repository.Untracked {
			untrackedPaths = append(untrackedPaths, item.Path)
		}
	}
	slices.SortFunc(untrackedPaths, core.ComparePaths)

	consent := checkpoint.SessionCaptureConsent{Repositories: map[string]core.CaptureConsent{
		repositoryID: {
			MoveKeep:   nil,
			Untracked:  true,
			Operations: false,
		},
	}}
	captured, err := checkpoint.CaptureSessionSnapshot(git, inputs, consent)
	if err != nil {
		return legacyRawConversionSnapshot{}, fmt.Errorf("capture raw checkout snapshot at %s: %w", checkoutPath, err)
	}
	snapshot, ok := captured.Repositories[repositoryID]
	if !ok {
		return legacyRawConversionSnapshot{}, errors.New("raw checkout snapshot missing captured repository")
	}

	headCommit := snapshot.Metadata.Head.Commit
	originDelta := snapshot.Metadata
	repository := checkpoint.RepositorySnapshot{
		OriginDeltaPack: snapshot.Pack,
		Metadata: core.RepositoryMetadata{
			ID:                     repositoryID,
			RelativeDestination:    destination,
			CheckoutSubdirectory:   nil,
			Origin:                 source.FetchURL,
			PushURLs:               []string{},
			RemoteWorkspace:        false,
			PlainDirectory:         false,
			BaseCommit:             "",
			HeadCommit:             headCommit,
			Branch:                 snapshot.Metadata.Head.BranchName(),
			ReviewRefsMetadataOnly: false,
			ReviewBaselineRef:      nil,
			SavedRefs:              nil,
			StashStack:             []core.SavedStashEntry{},
			GitOperation:           nil,
			OriginDelta:            &originDelta,
		},
		CommittedBundle:   []byte{},
		StagedPatch:       []byte{},
		UnstagedPatch:     []byte{},
		UntrackedTar:      []byte{},
		OperationPayloads: nil,
		LinkedWorktrees:   []checkpoint.LinkedWorktreeSnapshot{},
	}
	return legacyRawConversionSnapshot{
		repository:     repository,
		untrackedPaths: untrackedPaths,
		packDir:        packDir,
	}, nil
}

func rawConversionPreviewWithCheckout(session *core.SessionRecord, conversion *rawToWorkspaceConversion, executor core.CommandExecutor) (core.RawConversionPreview, error) {
	ownership := checkpoint.CheckoutOwnershipManaged()
	if conversion.retire == nil {
		git := executorGitLocal(executor)
		launch, err := checkpoint.ReadLaunchRecord(&git, conversion.checkout, session.ID)
		if err != nil {
			return core.RawConversionPreview{}, err
		}
		ownership = checkpoint.CheckoutOwnershipRaw(launch)
	}
	return previewConversion(session, conversion, executor, ownership)
}

func previewConversion(session *core.SessionRecord, conversion *rawToWorkspaceConversion, executor core.CommandExecutor, ownership checkpoint.CheckoutOwnership) (core.RawConversionPreview, error) {
	checkoutPath := conversion.checkout
	// A dirty submodule cannot be captured, so say so now rather than failing
	// after the session has been stopped.
	git := executorGitLocal(executor)
	if err := rejectDirtySubmodulesForMove(&git, checkoutPath); err != nil {
		return core.RawConversionPreview{}, err
	}
	// A source read from the checkout is asked by remote name inside it. A
	// configured GitHub source is no remote of the checkout and is asked by
	// URL, as the new workspace clones it (#3191).
	defaultBranch, err := repositoryDefaultBranch(conversion.repositoryID, &conversion.source, executor)
	if err != nil {
		return core.RawConversionPreview{}, err
	}
	head, unpushedCommits, err := previewCheckoutHistory(executor, checkoutPath, ownership)
	if err != nil {
		return core.RawConversionPreview{}, err
	}
	dirty, err := worktreeDirtyFileCounts(executor, checkoutPath)
	if err != nil {
		return core.RawConversionPreview{}, err
	}
	// A raw session has no container, so the move builds it one and the
	// checkout lands in the per-session workspace this preview names. A session
	// that predates per-session workspaces and still records none keeps the
	// shared one only if it already has a container, which a raw session never
	// does.
	var containerWorkspace string
	if session.ContainerWorkspace != nil {
		containerWorkspace = *session.ContainerWorkspace
	} else {
		containerWorkspace, err = core.NewContainerWorkspace(session.ID)
		if err != nil {
			return core.RawConversionPreview{}, err
		}
	}
	untracked, err := untrackedBytes(executor, checkoutPath)
	if err != nil {
		return core.RawConversionPreview{}, err
	}
	return core.RawConversionPreview{
		Checkout:             checkoutPath,
		Destination:          core.Join(containerWorkspace, conversion.destination),
		Branch:               head.BranchName(),
		FetchURL:             conversion.source.Network.FetchURL,
		PushURLs:             slices.Clone(conversion.source.Network.PushURLs),
		DefaultBranch:        defaultBranch,
		UnpushedCommits:      unpushedCommits,
		StagedFiles:          dirty.stagedFiles,
		UnstagedFiles:        dirty.unstagedFiles,
		UntrackedFiles:       dirty.untrackedFiles,
		UntrackedBytes:       untracked,
		HostCheckoutRetained: conversion.retire == nil,
		CaptureDescription:   nil,
	}, nil
}

// The conversion snapshot carries each gitlink as the commit it points to,
// so uncommitted work in a submodule would not arrive. A gitlink with no
// `.gitmodules` entry blocks the move only while that file is in conflict; it
// is logged because its files stay behind.
func rejectDirtySubmodulesForMove(git checkpoint.GitCommandRunner, checkoutPath string) error {
	inspection, err := checkpoint.InspectSubmodules(git, checkoutPath)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", checkoutPath, err)
	}
	for _, gitlink := range inspection.Unregistered {
		slog.Warn("gitlink has no .gitmodules entry; the move carries the commit it points to, not its files",
			"checkout", checkoutPath, "gitlink", gitlink)
	}
	if len(inspection.Dirty) > 0 {
		return core.RefusalPreconditionf("Commit or stash uncommitted changes in the following submodules before moving this session: %s.", strings.Join(inspection.Dirty, ", "))
	}
	return nil
}

// Runs checkpoint Git policy through the owning command executor, retaining
// cancellation and the source target's filesystem namespace.
type executorGit[E core.CommandExecutor] struct {
	executor E
	location executorGitLocation
}

//sumtype:decl
type executorGitLocation interface{ isExecutorGitLocation() }

type executorGitLocationLocal struct{}

type executorGitLocationSession struct {
	backend *core.TargetsTargetLocator
	id      string
}

func (executorGitLocationLocal) isExecutorGitLocation()   {}
func (executorGitLocationSession) isExecutorGitLocation() {}

// Rust: `ExecutorGit::local`.
func executorGitLocal[E core.CommandExecutor](executor E) executorGit[E] {
	return executorGit[E]{executor: executor, location: executorGitLocationLocal{}}
}

// Rust: `ExecutorGit::for_session`.
func executorGitForSession[E core.CommandExecutor](executor E, backend *core.TargetsTargetLocator, id string) executorGit[E] {
	return executorGit[E]{executor: executor, location: executorGitLocationSession{backend: backend, id: id}}
}

// Rust: `GitCommandRunner::run`.
func (e *executorGit[E]) Run(repository string, command *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	_, local := e.location.(executorGitLocationLocal)
	if !local && (len(command.Stdin) != 0 || len(command.Env) != 0) {
		return checkpoint.GitOutput{}, errors.New("a target Git command takes no standard input or extra environment")
	}
	args := append([]string{"git", "-C", repository}, command.Arguments...)
	var spec core.CommandSpec
	switch location := e.location.(type) {
	case executorGitLocationLocal:
		spec = core.NewCommandSpec("git", args[1:]).WithPurpose("inspect local Git checkout")
		checkpoint.PrepareRunnerGit(&spec)
		for _, entry := range command.Env {
			if !utf8.ValidString(entry[0]) {
				return checkpoint.GitOutput{}, errors.New("Git environment name is not UTF-8")
			}
			if !utf8.ValidString(entry[1]) {
				return checkpoint.GitOutput{}, errors.New("Git environment value is not UTF-8")
			}
			spec.Env[entry[0]] = entry[1]
		}
		if len(command.Stdin) != 0 {
			spec = spec.WithSensitiveStdin(slices.Clone(command.Stdin))
		}
	case executorGitLocationSession:
		if location.backend.Kind != core.TargetsTargetLocatorLocalBare {
			return checkpoint.GitOutput{}, errors.New("source checkout inspection requires a local bare session")
		}
		built, err := core.CommandOnLocator(
			core.SshTrafficClassControl,
			location.backend,
			location.id,
			args,
			"inspect source checkout base",
		)
		if err != nil {
			return checkpoint.GitOutput{}, err
		}
		checkpoint.PrepareRunnerGit(&built)
		spec = built
	}
	output, err := e.executor.Execute(&spec)
	if err != nil {
		return checkpoint.GitOutput{}, err
	}
	return checkpoint.GitOutput{Status: output.Status, Stdout: output.Stdout, Stderr: output.Stderr}, nil
}

func previewCheckoutHistory(executor core.CommandExecutor, checkoutPath string, ownership checkpoint.CheckoutOwnership) (core.SnapshotHead, uint64, error) {
	origin, err := readSourceOriginBranches(executor, core.ManagedWorktreeTargetLocal{}, checkoutPath)
	if err != nil {
		return core.SnapshotHead{}, 0, err
	}
	if len(origin.ByBranch) == 0 {
		// A checkout that has never fetched has no origin refs yet. Try
		// once; a remote that cannot be reached leaves the count
		// unreported, not failed.
		fetch, err := managedNetworkGitCommand(
			executor,
			core.SshTrafficClassBulk,
			core.ManagedWorktreeTargetLocal{},
			checkoutPath,
			[]string{"fetch", "origin"},
			"fetch origin refs",
		)
		if err != nil {
			return core.SnapshotHead{}, 0, err
		}
		if _, err := executor.Execute(&fetch); err != nil {
			return core.SnapshotHead{}, 0, err
		}
		if origin, err = readSourceOriginBranches(executor, core.ManagedWorktreeTargetLocal{}, checkoutPath); err != nil {
			return core.SnapshotHead{}, 0, err
		}
	}
	// Use the listed commit for each selected ref since a fetch can prune it.
	exclusions := make([]string, 0, len(origin.ByBranch))
	for _, reference := range origin.ByBranch {
		exclusions = append(exclusions, reference.Commit)
	}
	git := executorGitLocal(executor)
	return checkpoint.PreviewSnapshotHistory(&git, checkoutPath, ownership, exclusions)
}

// Rust derives: Debug, Default, Clone, Copy, PartialEq, Eq
type dirtyFileCounts struct {
	stagedFiles    uint64
	unstagedFiles  uint64
	untrackedFiles uint64
}

// splitNonEmptyNUL is Rust's `bytes.split(|byte| *byte == 0).filter(|record| !record.is_empty())`.
func splitNonEmptyNUL(data []byte) [][]byte {
	var records [][]byte
	start := 0
	for i := 0; i <= len(data); i++ {
		if i == len(data) || data[i] == 0 {
			if i > start {
				records = append(records, data[start:i])
			}
			start = i + 1
		}
	}
	return records
}

// Count what `git status` reports, one entry per path, whatever the user's
// configuration, or an ignore setting the checkout has for a submodule, hides.
// Git runs another status inside each submodule. That one does not get the
// options, but it does get the -c settings, which override its own
// configuration. Changes that a submodule hides in a submodule of its own are
// not counted, but rejectDirtySubmodulesForMove has already refused those. A
// rename's second record names the original path, so it is consumed rather than
// counted.
func worktreeDirtyFileCounts(executor core.CommandExecutor, checkoutPath string) (dirtyFileCounts, error) {
	command := managedGitCommand(
		core.SshTrafficClassControl,
		core.ManagedWorktreeTargetLocal{},
		checkoutPath,
		[]string{
			"-c", "status.showUntrackedFiles=normal", "-c", "diff.ignoreSubmodules=none",
			"status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none", "-z",
		},
		"read checkout status",
	)
	output, err := executor.Execute(&command)
	if err != nil {
		return dirtyFileCounts{}, err
	}
	if output.Status != 0 {
		return dirtyFileCounts{}, fmt.Errorf("read checkout status failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	var counts dirtyFileCounts
	records := splitNonEmptyNUL(output.Stdout)
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 2 {
			return dirtyFileCounts{}, errors.New("git status produced a record shorter than its status field")
		}
		index, worktree := record[0], record[1]
		if index == '?' && worktree == '?' {
			counts.untrackedFiles++
			continue
		}
		if index != ' ' && index != '?' {
			counts.stagedFiles++
		}
		if worktree != ' ' && worktree != '?' {
			counts.unstagedFiles++
		}
		if index == 'R' || index == 'C' || worktree == 'R' || worktree == 'C' {
			i++
		}
	}
	return counts, nil
}

// How much untracked content the conversion leaves behind. `git status`
// collapses an untracked directory into one entry, so the bytes come from the
// file list instead.
func untrackedBytes(executor core.CommandExecutor, checkoutPath string) (uint64, error) {
	command := managedGitCommand(
		core.SshTrafficClassControl,
		core.ManagedWorktreeTargetLocal{},
		checkoutPath,
		[]string{"ls-files", "--others", "--exclude-standard", "-z"},
		"list untracked files",
	)
	output, err := executor.Execute(&command)
	if err != nil {
		return 0, err
	}
	if output.Status != 0 {
		return 0, fmt.Errorf("list untracked files failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	var total uint64
	for _, record := range splitNonEmptyNUL(output.Stdout) {
		relative, err := core.FromGitBytes(record)
		if err != nil {
			return 0, err
		}
		path := filepath.Join(checkoutPath, relative)
		// Git lists a nested repository as one directory. Count its readable
		// contents without following links or requiring access to discarded files.
		size, err := treeSize(path, true)
		if err != nil {
			return 0, err
		}
		total += size
	}
	return total, nil
}

// checkoutHead returns the full symbolic ref and the local branch name.
// A detached HEAD has neither value. Only refs/heads/ names a branch.
func checkoutHead(output core.CommandOutput, purpose string) (ref, branch string, err error) {
	if output.Status == 1 {
		return "", "", nil
	}
	ref, err = commandStdout(output, purpose)
	if err != nil {
		return "", "", err
	}
	return ref, stringOrEmpty(core.LocalBranchName(ref)), nil
}

func managedCheckoutHead(executor core.CommandExecutor, target core.ManagedWorktreeTarget, directory, purpose string) (string, string, error) {
	command := managedGitCommand(core.SshTrafficClassControl, target, directory, core.SymbolicHeadArgs(), purpose)
	output, err := executor.Execute(&command)
	if err != nil {
		return "", "", err
	}
	return checkoutHead(output, purpose)
}

// Where a checkout stands: its head commit and, unless detached, its branch. A
// branch with no commits yet has an empty head commit.
type checkoutPosition struct {
	headCommit string
	branch     *string
}

func readCheckoutPosition(executor core.CommandExecutor, target core.ManagedWorktreeTarget, directory string) (checkoutPosition, error) {
	run := func(args []string, purpose string) (core.CommandOutput, error) {
		if ssh := targets.ManagedTargetSSH(target); ssh != nil && ssh.Os.IsWindows() {
			locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
			return targets.OperationsFor(locator, workerstaging.ControlWorker{}).WindowsCheckoutGit(executor, append([]string{"-C", directory}, args...), purpose)
		}
		command := managedGitCommand(core.SshTrafficClassControl, target, directory, args, purpose)
		command.Env["LC_ALL"] = "C"
		return executor.Execute(&command)
	}
	headOutput, err := run([]string{"rev-parse", "--verify", "--quiet", "HEAD"}, "resolve checkout head commit")
	if err != nil {
		return checkoutPosition{}, err
	}
	if core.ReadGitRepositoryAbsence(headOutput.Status, headOutput.Stderr) == core.GitRepositoryNone {
		return checkoutPosition{}, core.RepositoryUnavailableNotRepository{Path: directory}
	}
	var headCommit string
	if headOutput.Status != 1 {
		if headCommit, err = commandStdout(headOutput, "resolve checkout head commit"); err != nil {
			return checkoutPosition{}, err
		}
	}
	const purpose = "resolve checkout branch"
	branchOutput, err := run(core.SymbolicHeadArgs(), purpose)
	if err != nil {
		return checkoutPosition{}, err
	}
	ref, branch, err := checkoutHead(branchOutput, purpose)
	if err != nil {
		return checkoutPosition{}, err
	}
	if headCommit == "" && branch == "" {
		detail := fmt.Errorf("the checkout at %s has a damaged HEAD", directory)
		if ref != "" {
			detail = fmt.Errorf("the checkout at %s has a HEAD that names %s, which does not exist and is not a branch", directory, ref)
		}
		return checkoutPosition{}, core.RefusalUnusablef("The checkout has a broken HEAD. Check out a branch with a commit or choose another checkout.").Wrap(detail)
	}
	position := checkoutPosition{headCommit: headCommit}
	if branch != "" {
		position.branch = &branch
	}
	return position, nil
}

// The commit the session branch was created at, as the base for diffs and
// checkpoint bundles. Prefers the recorded base; sessions created before it
// was recorded fall back to the branch reflog, like `branch_creation_commit`
// in mj-checkpoint. A reflog that has expired leaves only the live head,
// which yields an empty bundle rather than a failed checkpoint.
func managedWorktreeBaseCommit(worktree *core.ManagedWorktree, executor core.CommandExecutor) (string, error) {
	if worktree.BaseCommit != nil {
		return *worktree.BaseCommit, nil
	}
	reference := "refs/heads/" + worktree.Branch
	reflogCommand := managedGitCommand(
		core.SshTrafficClassControl,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"reflog", "show", "--format=%H", reference},
		"read the session branch reflog",
	)
	reflogOutput, err := executor.Execute(&reflogCommand)
	if err != nil {
		return "", err
	}
	if reflogOutput.Status == 0 {
		text, err := stringFromUTF8(reflogOutput.Stdout)
		if err != nil {
			return "", fmt.Errorf("the session branch reflog was not UTF-8: %w", err)
		}
		// The oldest entry is the branch's creation, so it is where the session
		// started.
		lines := rustLines(text)
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.TrimSpace(lines[i]) != "" {
				return strings.TrimSpace(lines[i]), nil
			}
		}
	}
	head, err := readCheckoutPosition(executor, worktree.Target, worktree.WorktreeRoot)
	if err != nil {
		return "", err
	}
	slog.Warn("the reflog for this session branch is gone, so its checkpoint bundle will carry no commits",
		"branch", worktree.Branch)
	return head.headCommit, nil
}

func rawCheckoutPositionWithCheckout(session *core.SessionRecord, checkout core.Checkout, config *core.Config, projectDirectory string, executor core.CommandExecutor) (checkoutPosition, error) {
	var target core.ManagedWorktreeTarget
	switch effective := checkout.Effective().(type) {
	case core.CheckoutManagedWorktree:
		target = effective.Worktree.Target
	case core.CheckoutAttached:
		runtime, err := session.TargetRuntimeSettings(config)
		if err != nil {
			return checkoutPosition{}, err
		}
		switch connection := runtime.Connection.(type) {
		case core.TargetConnectionLocal:
			if runtime.Kind != "local-bare" {
				return checkoutPosition{}, errors.New("the session's recorded target is not a bare checkout")
			}
			target = core.ManagedWorktreeTargetLocal{}
		case core.TargetConnectionSsh:
			if runtime.Kind != "ssh-bare" && runtime.Kind != "ssh-host-bare" {
				return checkoutPosition{}, errors.New("the session's recorded target is not a bare checkout")
			}
			ssh := core.SshTargetFromSshConnection(&connection.SSH)
			target = core.ManagedWorktreeTargetSsh{Destination: ssh.Destination, SSHArgs: ssh.SSHArgs, Os: ssh.Os}
		default:
			return checkoutPosition{}, errors.New("the session's recorded target is not a bare checkout")
		}
	default:
		return checkoutPosition{}, errors.New("the session's recorded target is not a bare checkout")
	}
	return readCheckoutPosition(executor, target, projectDirectory)
}

// One conversation line for a raw session whose checkout moved on while the
// session was stopped. `None` when the checkout is where the checkpoint left
// it, or when the checkpoint recorded no repository to compare against.
//
// This reports; it never reconciles. The working tree is the truth.
func rawCheckoutDivergenceNotice(directory string, recorded *core.RepositoryMetadata, live *checkoutPosition) (l10n.Message, bool) {
	if recorded == nil {
		return l10n.Message{}, false
	}
	branch := recorded.Branch
	// A branch with no commit yet is a position too; only a record that names
	// neither a commit nor a branch has nothing to compare.
	if (recorded.HeadCommit == "" && branch == nil) ||
		(recorded.HeadCommit == live.headCommit && optionalStringsEqual(branch, live.branch)) {
		return l10n.Message{}, false
	}
	from, to := noticeCommit(recorded.HeadCommit), noticeCommit(live.headCommit)
	// Each end is on a branch or detached: four whole sentences.
	switch {
	case branch != nil && live.branch != nil:
		return l10n.Msg("The working tree at %s moved from %s (%s) to %s (%s) while this session was stopped.",
			directory, from, *branch, to, *live.branch), true
	case branch != nil:
		return l10n.Msg("The working tree at %s moved from %s (%s) to %s (detached) while this session was stopped.",
			directory, from, *branch, to), true
	case live.branch != nil:
		return l10n.Msg("The working tree at %s moved from %s (detached) to %s (%s) while this session was stopped.",
			directory, from, to, *live.branch), true
	}
	return l10n.Msg("The working tree at %s moved from %s (detached) to %s (detached) while this session was stopped.",
		directory, from, to), true
}

// noticeCommit is a checkout's commit as a notice shows it: a short ID, or
// words when its branch has no commit.
func noticeCommit(headCommit string) any {
	if headCommit == "" {
		return l10n.Msg("no commits yet")
	}
	return shortCommit(headCommit)
}

func shortCommit(headCommit string) string {
	// `str::get(..12)` fails when byte 12 is not a character boundary.
	if len(headCommit) > 12 && utf8.RuneStart(headCommit[12]) {
		return headCommit[:12]
	}
	return headCommit
}

// Everything [`inspect_raw_project`] asks of a remote project, in one SSH
// round trip. The directory is a positional argument, never script text. A
// required answer that fails ends the script, since the rest could only
// repeat the failure; the upstream is asked only for a named branch.
var rawProjectProbes = `probe toplevel git -C "$1" rev-parse --show-toplevel || exit 0
probe prefix git -C "$1" rev-parse --show-prefix || exit 0
probe git_dir git -C "$1" rev-parse --absolute-git-dir || exit 0
probe common_git_dir git -C "$1" rev-parse --path-format=absolute --git-common-dir || exit 0
if probe branch git -C "$1" ` + strings.Join(core.SymbolicHeadArgs(), " ") + `; then
    probe upstream git -C "$1" for-each-ref --format='%(upstream:short)' "$out"
fi
exit 0
`

const inspectRawProjectOverSSHPurpose = "inspect raw project Git state"

func inspectRawProjectOverSSH(executor core.CommandExecutor, target core.ManagedWorktreeTarget, selected string) (map[string]core.CommandOutput, error) {
	command := targets.ManagedTargetCommand(
		core.SshTrafficClassControl,
		target,
		"sh",
		[]string{"-c", targets.ProbeHelperSh + rawProjectProbes, "mj-inspect-raw-project", selected},
	).WithPurpose(inspectRawProjectOverSSHPurpose)
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	// The script exits 0 whatever its probes did, so another status means the
	// shell or the connection failed before the probes could speak.
	if output.Status != 0 {
		return nil, fmt.Errorf("%s failed with status %d: %s", inspectRawProjectOverSSHPurpose, output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	return targets.ParseFramedProbes(output.Stdout, targets.DefaultProbeFrames), nil
}

func inspectRawProject(executor core.CommandExecutor, target core.ManagedWorktreeTarget, selected string) (rawProjectInspection, error) {
	var probes map[string]core.CommandOutput
	if _, ssh := target.(core.ManagedWorktreeTargetSsh); ssh {
		var err error
		probes, err = inspectRawProjectOverSSH(executor, target, selected)
		if err != nil {
			return rawProjectInspection{}, err
		}
	}
	run := func(name, purpose string, args ...string) (core.CommandOutput, error) {
		if probes != nil {
			answer, ok := probes[name]
			if !ok {
				return core.CommandOutput{}, fmt.Errorf("%s returned no answer", purpose)
			}
			return answer, nil
		}
		command := managedGitCommand(core.SshTrafficClassControl, target, selected, args, purpose)
		return executor.Execute(&command)
	}
	stdout := func(name, purpose string, args ...string) (string, error) {
		answer, err := run(name, purpose, args...)
		if err != nil {
			return "", err
		}
		return commandStdout(answer, purpose)
	}
	toplevel, err := stdout("toplevel", "resolve raw project repository root", "rev-parse", "--show-toplevel")
	if err != nil {
		return rawProjectInspection{}, err
	}
	repository, err := gitOutputPath(target, toplevel)
	if err != nil {
		return rawProjectInspection{}, err
	}
	prefix, err := stdout("prefix", "resolve raw project relative directory", "rev-parse", "--show-prefix")
	if err != nil {
		return rawProjectInspection{}, err
	}
	gitDirText, err := stdout("git_dir", "resolve raw project Git directory", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return rawProjectInspection{}, err
	}
	gitDir, err := gitOutputPath(target, gitDirText)
	if err != nil {
		return rawProjectInspection{}, err
	}
	commonText, err := stdout("common_git_dir", "resolve raw project common Git directory", "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return rawProjectInspection{}, err
	}
	resolvedCommon, err := core.ResolveGitPath(managedTargetOS(target), repository, commonText)
	if err != nil {
		return rawProjectInspection{}, err
	}
	commonGitDir, err := gitOutputPath(target, resolvedCommon)
	if err != nil {
		return rawProjectInspection{}, err
	}
	const purpose = "resolve raw project branch"
	output, err := run("branch", purpose, core.SymbolicHeadArgs()...)
	if err != nil {
		return rawProjectInspection{}, err
	}
	ref, branch, err := checkoutHead(output, purpose)
	if err != nil {
		return rawProjectInspection{}, err
	}
	var upstream *string
	if branch != "" {
		value, err := stdout("upstream", "resolve raw project upstream", "for-each-ref", "--format=%(upstream:short)", ref)
		if err != nil {
			return rawProjectInspection{}, err
		}
		if value != "" {
			upstream = &value
		}
	}
	return rawProjectInspection{
		sourceProjectDirectory: core.Join(repository, prefix),
		sourceRepository:       repository,
		primaryCheckout:        gitDir == commonGitDir,
		upstream:               upstream,
	}, nil
}

// Whether the checkout lives under its source repository, where the exclusion
// of `.mj/clones/` belongs. A checkout built elsewhere (an export's scratch
// directory) must leave the user's repository configuration alone.
func managedCheckoutIsInsideSource(checkout *core.ManagedWorktree) bool {
	return core.ManagedCheckoutPathStartsWith(checkout.Target, checkout.WorktreeRoot, checkout.SourceRepository)
}

func ensureManagedWorktreeExcluded(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string, kind core.ManagedCheckoutKind) error {
	path, entry := ".mj/worktrees/", "/.mj/worktrees/"
	if kind == core.ManagedCheckoutKindClone {
		path, entry = ".mj/clones/", "/.mj/clones/"
	}
	check := managedGitCommand(
		core.SshTrafficClassControl,
		target,
		repository,
		[]string{"check-ignore", "--quiet", "--no-index", "--", path},
		"check managed worktree exclusion",
	)
	output, err := executor.Execute(&check)
	if err != nil {
		return err
	}
	switch output.Status {
	case 0:
		return nil
	case 1:
	default:
		return fmt.Errorf("check managed worktree exclusion failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	excludeOutput, err := managedGitStdout(
		executor,
		target,
		repository,
		[]string{"rev-parse", "--path-format=absolute", "--git-path", "info/exclude"},
		"resolve repository-local exclude file",
	)
	if err != nil {
		return err
	}
	excludePath, err := core.ResolveGitPath(managedTargetOS(target), repository, excludeOutput)
	if err != nil {
		return err
	}
	switch target.(type) {
	case core.ManagedWorktreeTargetLocal:
		existing := ""
		content, err := os.ReadFile(excludePath)
		switch {
		case err == nil:
			existing, err = stringFromUTF8(content)
			if err != nil {
				return err
			}
		case errors.Is(err, os.ErrNotExist):
		default:
			return err
		}
		for _, line := range rustLines(existing) {
			if strings.TrimSpace(line) == entry {
				return nil
			}
		}
		if parent, ok := core.HostPathParent(excludePath); ok {
			if err := os.MkdirAll(parent, 0o777); err != nil {
				return err
			}
		}
		file, err := os.OpenFile(excludePath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
		if err != nil {
			return fmt.Errorf("open %s: %w", excludePath, err)
		}
		text := "# Mjolnir managed checkouts\n" + entry + "\n"
		if existing != "" && !strings.HasSuffix(existing, "\n") {
			text = "\n" + text
		}
		if _, err := file.WriteString(text); err != nil {
			file.Close() //nolint:errcheck // already failing; the earlier error is reported
			return err
		}
		return file.Close()
	default:
		command := targets.ManagedTargetCommand(
			core.SshTrafficClassControl,
			target,
			"sh",
			[]string{"-c", ensureManagedWorktreeExcludedScript, "hel-exclude", excludePath, entry},
		).WithPurpose("update remote repository-local exclude file")
		_, err := targets.ExecuteChecked(executor, command)
		return err
	}
}

// Nested in `ensure_managed_worktree_excluded` in Rust.
const ensureManagedWorktreeExcludedScript = `set -eu
exclude=$1
entry=$2
mkdir -p "$(dirname "$exclude")"
touch "$exclude"
if ! grep -Fqx "$entry" "$exclude"; then
  if [ -s "$exclude" ] && [ "$(tail -c 1 "$exclude" | wc -l)" -eq 0 ]; then printf '\n' >>"$exclude"; fi
  printf '# Hel managed worktrees\n%s\n' "$entry" >>"$exclude"
fi`

func managedWorktreeCheckoutExists(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	return targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.WorktreeRoot)
}

// Whether a managed worktree's checkout holds work that removing it would
// destroy. A checkout that is already gone holds nothing. Its registration in
// Git can still hold submodule repositories, which
// [removeManagedWorktreeCheckout] keeps (#2733).
//
// This asks the session's own worktree the porcelain question
// [`create_managed_worktree`] asks of the primary checkout.
func managedWorktreeCheckoutIsDirty(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	exists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.WorktreeRoot)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	unsaved, err := checkoutHasUnsavedWork(executor, worktree.Target, worktree.WorktreeRoot)
	if err != nil || unsaved {
		return unsaved, err
	}
	// The repositories of the worktree's submodules are in the worktree's own
	// Git directory, which goes with it (#2548). Its own commits and stashes are
	// in the source repository, which stays.
	//
	// Git looks for these in parent directories too, and the checkout is inside
	// the source repository. It finds none there: the status above names the
	// checkout's own `.git` and fails without one, or when it is bare (#3360).
	// Looking it up again here keeps Git's safe.directory check, which a named
	// Git directory skips.
	var gitDirs [2]string
	for i, which := range []string{"--git-dir", "--git-common-dir"} {
		gitDirs[i], err = managedGitStdout(
			executor,
			worktree.Target,
			worktree.WorktreeRoot,
			[]string{"rev-parse", "--path-format=absolute", which},
			"locate the Git directory of "+worktree.WorktreeRoot,
		)
		if err != nil {
			return false, err
		}
	}
	if gitDirs[0] == gitDirs[1] {
		// Not a linked worktree, so it has no Git directory of its own to lose.
		return false, nil
	}
	return gitDirsHoldUnsavedCommits(executor, worktree.Target,
		joinOnManagedTarget(worktree.Target, gitDirs[0], "modules"),
		joinOnManagedTarget(worktree.Target, gitDirs[1], "modules"))
}

func joinOnManagedTarget(target core.ManagedWorktreeTarget, base, relative string) string {
	if ssh := targets.ManagedTargetSSH(target); ssh != nil {
		return core.JoinForSSH(ssh.Os, base, relative)
	}
	return core.Join(base, relative)
}

// Whether a Git directory at or below `root` holds commits or stashes that are
// nowhere else. A submodule's repository stays below its parent's when it is no
// longer checked out, and a submodule can have worktrees with submodules of
// their own, so this looks at every one that is there. `source` is where the
// source repository keeps the same ones, or empty when it has none.
func gitDirsHoldUnsavedCommits(executor core.CommandExecutor, target core.ManagedWorktreeTarget, root, source string) (bool, error) {
	gitDirs, err := targets.GitDirsOnManagedTarget(executor, target, root, "find Git directories in "+root)
	if err != nil {
		return false, err
	}
	for _, gitDir := range gitDirs {
		sourceGitDir := ""
		if source != "" {
			sourceGitDir = joinOnManagedTarget(target, source, gitDir)
		}
		unsaved, err := gitDirHoldsUnsavedCommits(executor, target, joinOnManagedTarget(target, root, gitDir), sourceGitDir)
		if err != nil || unsaved {
			return unsaved, err
		}
	}
	return false, nil
}

// A commit is saved when a remote-tracking branch, or the source repository's
// copy of the submodule, contains it. `--all` lists HEAD too, detached or not,
// and skips one that has no commit yet. The reflogs find commits that were made
// here and then left, such as by `git submodule update`, though a branch of the
// parent can still point to them. They also find commits that only a tag holds.
// A tag alone proves nothing: many projects publish tags that no branch
// contains.
func gitDirHoldsUnsavedCommits(executor core.CommandExecutor, target core.ManagedWorktreeTarget, gitDir, source string) (bool, error) {
	// `core.worktree` can name a checkout that is gone, which Git refuses.
	revList := []string{"--git-dir=.", "--work-tree=.", "rev-list"}
	unsaved, err := managedGitStdout(
		executor,
		target,
		gitDir,
		append(slices.Clone(revList), "--parents", "--exclude=refs/tags/*", "--all", "--reflog", "--not", "--remotes"),
		"look for unpushed commits in "+gitDir,
	)
	if err != nil || unsaved == "" || source == "" {
		return unsaved != "", err
	}
	var tips []string
	parents := map[string]bool{}
	for line := range strings.Lines(unsaved) {
		commits := strings.Fields(line)
		tips = append(tips, commits[0])
		for _, parent := range commits[1:] {
			parents[parent] = true
		}
	}
	tips = slices.DeleteFunc(tips, func(commit string) bool { return parents[commit] })
	command := managedGitCommand(
		core.SshTrafficClassControl,
		target,
		source,
		slices.Concat(revList, []string{"--max-count=1"}, tips, []string{"--not", "--all"}),
		"look for the same commits in "+source,
	)
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	// Git fails when that repository is missing or lacks one of the commits.
	return output.Status != 0 || len(output.Stdout) != 0, nil
}

// The changes in a checkout, and what Git printed about files it could not
// inspect. Git leaves those out and still exits with status 0 (#2549). But a
// clean filter, such as Git LFS, or configuration Git cannot read writes to
// standard error too (#2740). So a warning only starts a check, and Git's own
// answers decide, as they do for a checkpoint (#2627). Each listing answers
// for the checkout as it is when the listing runs, not as status saw it, since
// a folder can become readable in between. Status's own list of staged
// changes compares the index with HEAD and reads no folder. A second process
// writing to the checkout during the check can still hide work, as it can
// after any check.
func managedGitStatus(executor core.CommandExecutor, target core.ManagedWorktreeTarget, checkout string) (string, string, error) {
	purpose := "inspect changes in " + checkout
	// Naming the Git directory keeps Git from answering for an outer checkout
	// when this one's is damaged.
	stdout, problems, err := managedGitWithProblems(executor, target, checkout,
		[]string{"--git-dir=.git", "status", "--porcelain=v1", "--untracked-files=all", "--ignore-submodules=dirty"}, purpose)
	if err != nil {
		return "", "", err
	}
	status, err := trimmedCommandText(stdout, purpose)
	if err != nil {
		return "", "", err
	}
	if status != "" || problems == "" {
		return status, "", nil
	}
	// Git looks up each tracked file once for both options. One it cannot look
	// up is listed as deleted, and one it can is listed when it changed. The
	// change check can run a filter, so only the output counts.
	tracked, _, err := managedGitWithProblems(executor, target, checkout, []string{"--git-dir=.git", "ls-files", "--deleted", "--modified"}, purpose)
	if err != nil || len(tracked) != 0 {
		return "", problems, err
	}
	// Only the walk for untracked files opens folders, and it reads no file's
	// contents, so it skipped a folder exactly when its warnings differ from
	// those of a run that walks nothing.
	others, walked, err := managedGitWithProblems(executor, target, checkout, []string{"--git-dir=.git", "ls-files", "--others", "--exclude-standard"}, purpose)
	if err != nil {
		return "", "", err
	}
	// A folder status could not open may be readable by now. Whatever the walk
	// finds is unsaved, even a name that is not UTF-8.
	if untracked := strings.TrimRight(lossyText(others), "\r\n"); untracked != "" {
		return untracked, "", nil
	}
	// The same options without --others read the index alone, and ".git"
	// matches no index entry, so nothing is printed.
	_, control, err := managedGitWithProblems(executor, target, checkout, []string{"--git-dir=.git", "ls-files", "--exclude-standard", "--", ".git"}, purpose)
	if err != nil {
		return "", "", err
	}
	if walked != control {
		return "", problems, nil
	}
	slog.Debug("Git inspected a checkout with a warning about no file in it", "checkout", checkout, "warning", problems)
	return "", "", nil
}

// managedGitWithProblems runs Git in checkout and returns its standard output
// and what Git itself wrote to standard error. A failure is an error. The
// output must hold no NUL, so callers do not pass -z.
func managedGitWithProblems(executor core.CommandExecutor, target core.ManagedWorktreeTarget, checkout string, args []string, purpose string) ([]byte, string, error) {
	command := managedGitCommand(core.SshTrafficClassControl, target, checkout, args, purpose)
	ssh := targets.ManagedTargetSSH(target)
	if ssh != nil {
		script := []string{"-c", gitWithProblemsScript, "mj-git-problems", "-C", checkout, "-c", core.GitRefLockWaitConfig}
		command = targets.ManagedTargetCommand(core.SshTrafficClassControl, target, "sh", append(script, args...)).WithPurpose(purpose)
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, "", err
	}
	if output.Status != 0 {
		return nil, "", fmt.Errorf("%s failed with status %d: %s", purpose, output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	stdout, problems := output.Stdout, output.Stderr
	if ssh != nil {
		var ended bool
		stdout, problems, ended = bytes.Cut(output.Stdout, []byte{0})
		if !ended {
			return nil, "", fmt.Errorf("%s: the output ended early", purpose)
		}
	}
	return stdout, strings.TrimSpace(lossyText(problems)), nil
}

// The standard error of an SSH command can also hold a login banner or what the
// account's shell prints as it starts. So the host sends Git's own in standard
// output, after a NUL, which Git's output without -z never holds.
const gitWithProblemsScript = `exec 3>&1
problems=$(git "$@" 2>&1 >&3 3>&-)
status=$?
if [ "$status" -ne 0 ]; then
	printf '%s\n' "$problems" >&2
	exit "$status"
fi
printf '\0%s' "$problems"`

// Git's own status descends into submodules, but a submodule's settings can
// hide changes, or a failure, in a submodule of its own. So this asks each
// checkout only about its own files and the commits its submodules are at, and
// visits every submodule itself (#2410). An error means the answer is unknown.
func checkoutHasUnsavedWork(executor core.CommandExecutor, target core.ManagedWorktreeTarget, checkout string) (bool, error) {
	status, problems, err := managedGitStatus(executor, target, checkout)
	if err != nil || status != "" {
		return status != "", err
	}
	if problems != "" {
		return false, fmt.Errorf("Git could not read all of %s, which may hold unsaved changes: %s", checkout, problems) //nolint:staticcheck // Git is a name
	}
	command := managedGitCommand(
		core.SshTrafficClassControl,
		target,
		checkout,
		[]string{"--git-dir=.git", "ls-files", "--stage", "-z"},
		"list submodules in "+checkout,
	)
	index, err := targets.ExecuteChecked(executor, command)
	if err != nil {
		return false, err
	}
	gitlinks, err := checkpoint.GitlinkPaths(index.Stdout)
	if err != nil {
		return false, err
	}
	for _, gitlink := range gitlinks {
		submodule := joinOnManagedTarget(target, checkout, gitlink)
		names, err := targets.ListPathOnManagedTarget(executor, target, submodule, "list files in "+submodule)
		if err != nil {
			return false, err
		}
		if len(names) == 0 {
			// Never checked out, or left out by a sparse checkout.
			continue
		}
		if !slices.Contains(names, ".git") {
			// Git reports nothing about files in a submodule that is not
			// checked out.
			return true, nil
		}
		dirty, err := checkoutHasUnsavedWork(executor, target, submodule)
		if err != nil || dirty {
			return dirty, err
		}
		// A repository added without `git submodule add` keeps its Git directory
		// in the checkout. For any other submodule, `.git` is a file.
		unsaved, err := gitDirsHoldUnsavedCommits(executor, target, joinOnManagedTarget(target, submodule, ".git"), "")
		if err != nil || unsaved {
			return unsaved, err
		}
	}
	return false, nil
}

// Whether a new managed worktree needs the primary checkout to be clean.
type primaryCheckoutRequirement int

const (
	// A new raw session starts from the primary checkout's HEAD, so work that
	// is only in its working tree would be silently left behind.
	primaryCheckoutRequirementClean primaryCheckoutRequirement = iota
	// A session moving out of its target replaces the worktree's contents from
	// its checkpoint, so the primary checkout's own changes are beside the
	// point.
	primaryCheckoutRequirementAny
)

// githubToken authenticates the fetch from origin a managed clone may need
// (seedCloneFromRemote); nil gives none.
func createManagedWorktree(executor core.CommandExecutor, worktree *core.ManagedWorktree, upstream *string, requirement primaryCheckoutRequirement, githubToken core.GithubTokenSource) error {
	return createManagedWorktreeAt(executor, worktree, upstream, requirement, githubToken, nil)
}

func createManagedWorktreeAt(executor core.CommandExecutor, worktree *core.ManagedWorktree, upstream *string, requirement primaryCheckoutRequirement, githubToken core.GithubTokenSource, exact *core.ExactCheckout) error {
	if err := ensureManagedWorktreeExcluded(executor, worktree.Target, worktree.SourceRepository, worktree.Kind); err != nil {
		return err
	}
	if worktree.Kind == core.ManagedCheckoutKindClone {
		seed := cloneSeedModeFreshBranch{exact: exact, restoring: requirement == primaryCheckoutRequirementAny}
		_, err := createManagedCloneWithSnapshot(executor, worktree, seed, githubToken)
		return err
	}
	if requirement == primaryCheckoutRequirementClean {
		status, err := managedGitStdout(
			executor,
			worktree.Target,
			worktree.SourceRepository,
			[]string{"status", "--porcelain=v1", "--untracked-files=all"},
			"inspect primary checkout changes",
		)
		if err != nil {
			return err
		}
		if status != "" {
			lines := rustLines(status)
			if len(lines) > 20 {
				lines = lines[:20]
			}
			return fmt.Errorf("primary checkout has uncommitted changes; commit or stash them before creating a raw session worktree:\n  %s", strings.Join(lines, "\n  "))
		}
	}
	parent, ok := core.HostPathParent(worktree.WorktreeRoot)
	if !ok {
		return errors.New("managed worktree root has no parent")
	}
	if err := targets.MakeDirectoryOnManagedTarget(executor, worktree.Target, parent, "create managed worktree directory"); err != nil {
		return err
	}
	base := "HEAD"
	if worktree.BaseCommit != nil {
		base = *worktree.BaseCommit
	}
	add := managedGitCommand(
		core.SshTrafficClassControl,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"worktree", "add", "-b", worktree.Branch, worktree.WorktreeRoot, base},
		"create managed raw-session worktree",
	)
	if _, err := targets.ExecuteChecked(executor, add); err != nil {
		return err
	}
	if upstream != nil {
		setUpstream := managedGitCommand(
			core.SshTrafficClassControl,
			worktree.Target,
			worktree.WorktreeRoot,
			[]string{"branch", "--set-upstream-to", *upstream, worktree.Branch},
			"set managed worktree branch upstream",
		)
		if _, err := targets.ExecuteChecked(executor, setUpstream); err != nil {
			return err
		}
	}
	return nil
}

//sumtype:decl
type cloneSeedMode interface{ isCloneSeedMode() }

type cloneSeedModeFreshBranch struct {
	exact *core.ExactCheckout
	// Repair can rebuild a missing checkout before applying its checkpoint.
	// A failed repair must leave that checkpoint's pins in place.
	restoring bool
}

type cloneSeedModeFreshHead struct{}

// Apply the snapshot with `git`, which carries the caller's cancellation.
type cloneSeedModeLocalSnapshot struct {
	cutoffRoots []string
	snapshot    *checkpoint.WorkspaceSnapshot
	git         checkpoint.GitCommandRunner
}

type cloneSeedModeRemoteSnapshot struct {
	cutoffRoots  []string
	objectFormat string
	originURL    *string
	// prerequisites are the snapshot's commits that its pack omits.
	prerequisites []string
}

func (cloneSeedModeFreshBranch) isCloneSeedMode()    {}
func (cloneSeedModeFreshHead) isCloneSeedMode()      {}
func (cloneSeedModeLocalSnapshot) isCloneSeedMode()  {}
func (cloneSeedModeRemoteSnapshot) isCloneSeedMode() {}

// Rust: `CloneSeedMode::snapshot_object_format`.
func cloneSeedModeSnapshotObjectFormat(self cloneSeedMode) (string, bool) {
	switch mode := self.(type) {
	case cloneSeedModeLocalSnapshot:
		return mode.snapshot.Metadata.ObjectFormat, true
	case cloneSeedModeRemoteSnapshot:
		return mode.objectFormat, true
	case cloneSeedModeFreshBranch, cloneSeedModeFreshHead:
		return "", false
	}
	panic(fmt.Sprintf("unknown clone seed mode %T", self))
}

// Rust: `CloneSeedMode::snapshot_origin_url`.
func cloneSeedModeSnapshotOriginURL(self cloneSeedMode) (string, bool) {
	switch mode := self.(type) {
	case cloneSeedModeLocalSnapshot:
		if mode.snapshot.Metadata.OriginURL != nil {
			return *mode.snapshot.Metadata.OriginURL, true
		}
	case cloneSeedModeRemoteSnapshot:
		if mode.originURL != nil {
			return *mode.originURL, true
		}
	case cloneSeedModeFreshBranch, cloneSeedModeFreshHead:
	}
	return "", false
}

// cloneSeedModeSnapshotPrerequisites are the commits a snapshot's pack omits,
// which the restore needs the clone to hold.
func cloneSeedModeSnapshotPrerequisites(self cloneSeedMode) []string {
	switch mode := self.(type) {
	case cloneSeedModeLocalSnapshot:
		return mode.snapshot.Metadata.Prerequisites
	case cloneSeedModeRemoteSnapshot:
		return mode.prerequisites
	case cloneSeedModeFreshBranch, cloneSeedModeFreshHead:
	}
	return nil
}

// Rust: `CloneSeedMode::local_snapshot`.
func worktreeCloneSeedModeLocalSnapshot(self cloneSeedMode) (*checkpoint.WorkspaceSnapshot, checkpoint.GitCommandRunner, bool) {
	if mode, ok := self.(cloneSeedModeLocalSnapshot); ok {
		return mode.snapshot, mode.git, true
	}
	return nil, nil, false
}

// Rust: `CloneSeedMode::is_fresh_branch`.
func cloneSeedModeIsFreshBranch(self cloneSeedMode) bool {
	switch self.(type) {
	case cloneSeedModeFreshBranch, cloneSeedModeFreshHead:
		return true
	default:
		return false
	}
}

//sumtype:decl
type managedCloneRestoreOutcome interface{ isManagedCloneRestoreOutcome() }

// Snapshot was applied directly into the local managed clone.
type managedCloneRestoreOutcomeRestoredLocally struct {
	value []string
}

// Empty clone was seeded on the remote SSH target; the target worker
// must run `restore_repositories` during `restore_into_target`.
type managedCloneRestoreOutcomeSeededForRemoteRestore struct{}

func (managedCloneRestoreOutcomeRestoredLocally) isManagedCloneRestoreOutcome()        {}
func (managedCloneRestoreOutcomeSeededForRemoteRestore) isManagedCloneRestoreOutcome() {}

// withExtension is Rust's `Path::with_extension`: the path with its file
// name's extension replaced by (or extended with) extension. A path with no
// file name is returned unchanged.
func withExtension(path string, extension string) string {
	name, ok := core.HostPathFileName(path)
	if !ok {
		return path
	}
	stem := name
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		stem = name[:dot]
	}
	trimmed := strings.TrimRight(path, "/")
	if os.PathSeparator != '/' {
		trimmed = strings.TrimRight(trimmed, string(os.PathSeparator))
	}
	return trimmed[:len(trimmed)-len(name)] + stem + "." + extension
}

// Move's keep stream arrives before the clone exists. Its sibling staging
// path belongs to the same checkout and is reclaimed with it on rollback.
func managedCloneMoveKeepStage(worktree *core.ManagedWorktree) string {
	return withExtension(worktree.WorktreeRoot, "move-keep")
}

func publishManagedCloneMoveKeep(worktree *core.ManagedWorktree, sessionID string) error {
	checkoutPath := worktree.WorktreeRoot
	keep, err := checkpoint.SessionKeepDir(checkoutPath, sessionID)
	if err != nil {
		return err
	}
	relative, ok := core.PathStripPrefix(keep, checkoutPath)
	if !ok {
		return fmt.Errorf("prefix not found")
	}
	parent, ok := core.HostPathParent(relative)
	if !ok {
		return errors.New("keep directory has no parent")
	}
	root, err := core.ConfinedDirOpenRoot(checkoutPath)
	if err != nil {
		return err
	}
	if root == nil {
		return errors.New("restored clone is missing")
	}
	defer root.Close() //nolint:errcheck // read-only handle
	created, err := root.CreateDirAll(parent)
	if err != nil {
		return err
	}
	if err := created.Close(); err != nil {
		return err
	}
	if err := os.Rename(managedCloneMoveKeepStage(worktree), keep); err != nil {
		return fmt.Errorf("publish Move keep directory %s: %w", keep, err)
	}
	return nil
}

// The string Git must receive to reach a recorded snapshot origin. A relative
// legacy origin is anchored at the checkout's final location, not at the
// staging clone or the daemon's working directory.
func resolvedOriginURL(worktreeRoot string, origin string) (string, error) {
	resolved, err := checkpoint.ResolveRecordedOrigin(origin, worktreeRoot)
	if err != nil {
		return "", err
	}
	return resolved.URL(), nil
}

func createManagedClone(executor core.CommandExecutor, checkout *core.ManagedWorktree, githubToken core.GithubTokenSource) error {
	_, err := createManagedCloneWithSnapshot(executor, checkout, cloneSeedModeFreshBranch{}, githubToken)
	return err
}

// githubToken authenticates a remote seed, including a snapshot restored
// without its source checkout (seedCloneFromRemote); nil gives none.
func createManagedCloneWithSnapshot(executor core.CommandExecutor, checkout *core.ManagedWorktree, mode cloneSeedMode, githubToken core.GithubTokenSource) ([]string, error) {
	parent, ok := core.HostPathParent(checkout.WorktreeRoot)
	if !ok {
		return nil, errors.New("managed clone has no parent")
	}
	staging := withExtension(checkout.WorktreeRoot, "provisioning")
	stagingExists, err := targets.PathExistsOnManagedTarget(executor, checkout.Target, staging)
	if err != nil {
		return nil, err
	}
	occupied := stagingExists
	if !occupied {
		occupied, err = targets.PathExistsOnManagedTarget(executor, checkout.Target, checkout.WorktreeRoot)
		if err != nil {
			return nil, err
		}
	}
	if occupied {
		return nil, fmt.Errorf("managed clone path is already occupied: %s", checkout.WorktreeRoot)
	}
	if err := targets.MakeDirectoryOnManagedTarget(executor, checkout.Target, parent, "create managed clone parent"); err != nil {
		return nil, err
	}
	published := false
	var launchPins []string
	seedFromSource := true
	objectFormat, snapshot := cloneSeedModeSnapshotObjectFormat(mode)
	var exact *core.ExactCheckout
	var cutoffRoots []string
	switch seed := mode.(type) {
	case cloneSeedModeFreshBranch:
		exact = seed.exact
		if exact != nil {
			if err := exact.Validate(); err != nil {
				return nil, err
			}
			if exact.NoLaterHistory {
				cutoffRoots = []string{exact.Commit}
				if checkout.BaseCommit != nil && *checkout.BaseCommit != exact.Commit {
					cutoffRoots = append(cutoffRoots, *checkout.BaseCommit)
				}
				objectFormat, err = managedGitStdout(executor, checkout.Target, checkout.SourceRepository, []string{"rev-parse", "--show-object-format"}, "read cutoff repository object format")
				if err != nil {
					return nil, err
				}
			}
		}
	case cloneSeedModeLocalSnapshot:
		cutoffRoots = seed.cutoffRoots
		if seed.snapshot.Metadata.HistoryCutoff != (cutoffRoots != nil) {
			return nil, errors.New("snapshot history cutoff does not match the managed checkout")
		}
	case cloneSeedModeRemoteSnapshot:
		cutoffRoots = seed.cutoffRoots
	case cloneSeedModeFreshHead:
	}
	cutoff := cutoffRoots != nil
	if snapshot && !cutoff {
		seedFromSource, err = snapshotCloneSeedsFromSource(executor, checkout.Target, checkout.SourceRepository, objectFormat)
		if err != nil {
			return nil, err
		}
	}
	var originURLs core.RemoteURLs
	var historyURL string
	fromRemote := !seedFromSource
	var recorded checkpoint.RecordedOrigin
	if origin, ok := cloneSeedModeSnapshotOriginURL(mode); ok && !cutoff {
		if recorded, err = checkpoint.ResolveRecordedOrigin(origin, checkout.WorktreeRoot); err != nil {
			return nil, err
		}
	} else if !seedFromSource {
		return nil, errors.New("origin-seeded managed clone requires a snapshot origin URL")
	}
	if seedFromSource && !cutoff {
		if originURLs, err = managedRemoteURLs(executor, checkout.Target, checkout.SourceRepository, core.RemoteURLArgs("origin"), "read remote URLs"); err != nil {
			return nil, err
		}
		var shallow bool
		var promisor string
		if shallow, promisor, objectFormat, err = sourceHistory(executor, checkout.Target, checkout.SourceRepository); err != nil {
			return nil, err
		}
		// A snapshot may use only its recorded origin. In particular a
		// history cutoff records none and must not acquire later history.
		if shallow || promisor != "" {
			switch {
			case snapshot:
				fromRemote = recorded != nil
			case len(originURLs) != 0:
				fromRemote = true
			default:
				// This URL supplies history only. It does not give the
				// session an origin, tracking branches or a push destination.
				historyURL, fromRemote, err = checkoutHistoryRemote(executor, checkout, promisor)
				if err != nil {
					return nil, err
				}
			}
		}
		if promisor != "" && len(originURLs) == 0 && !fromRemote {
			// The words reach every reader of the session; the path stays in
			// the cause.
			return nil, core.RefusalPreconditionf("This checkout is a partial clone without an origin remote, so a managed clone of it cannot get the objects the checkout lacks. Add the repository it was cloned from as its origin remote, or turn the managed worktree off to work in the folder directly").Wrap(fmt.Errorf("partial clone at %s has no origin remote", checkout.SourceRepository))
		}
	}
	create := func() ([]string, error) {
		// The commit a fresh branch starts from. A clone seeded from
		// the checkout holds the checkout's HEAD; one seeded from origin
		// takes it from the checkout by its ID.
		var start string
		_, freshHead := mode.(cloneSeedModeFreshHead)
		switch {
		case freshHead && fromRemote:
			head, err := managedGitStdout(executor, checkout.Target, checkout.SourceRepository, []string{"rev-parse", "--verify", "HEAD^{commit}"}, "resolve source checkout HEAD")
			if err != nil {
				return nil, err
			}
			start = head
		case freshHead:
			start = "HEAD"
		case cloneSeedModeIsFreshBranch(mode):
			if checkout.BaseCommit == nil {
				return nil, errors.New("managed clone has no launch commit")
			}
			start = *checkout.BaseCommit
		}
		prerequisites := cloneSeedModeSnapshotPrerequisites(mode)
		if exact != nil {
			if start != exact.Commit {
				prerequisites = []string{start}
			}
			start = exact.Commit
		}
		var relocated relocatedCloneOrigin
		if cutoff {
			// A local clone copies even unreachable objects. Fetch only the
			// specified roots into an independent empty object database.
			if err := initializeManagedClone(executor, checkout, staging, objectFormat); err != nil {
				return nil, err
			}
			sessionID, ok := core.ProjectFileNameForSSH(managedTargetOS(checkout.Target), checkout.WorktreeRoot)
			if !ok {
				return nil, errors.New("cutoff clone has no session ID")
			}
			refs, err := cutoffSourceRefs(sessionID, cutoffRoots)
			if err != nil {
				return nil, err
			}
			// The checkpoint omits these objects. Keep them in the source
			// before the first fetch, even if its branches move later.
			for i, ref := range refs {
				if _, err := managedGitStdout(executor, checkout.Target, checkout.SourceRepository,
					[]string{"--git-dir=.git", "update-ref", "--no-deref", ref, cutoffRoots[i]}, "pin cutoff commit in source"); err != nil {
					return nil, err
				}
				if seed, fresh := mode.(cloneSeedModeFreshBranch); fresh && !seed.restoring {
					launchPins = append(launchPins, ref)
				}
			}
			if err := seedCloneFromSource(executor, checkout, staging, false, cutoffRoots...); err != nil {
				return nil, err
			}
		} else if fromRemote {
			if err := seedCloneFromRemote(executor, checkout, staging, objectFormat, seedFromSource, originURLs, historyURL, recorded, start, prerequisites, githubToken, &relocated); err != nil {
				return nil, err
			}
		} else {
			var starts []string
			if !freshHead && !snapshot {
				starts = append([]string{start}, prerequisites...)
			}
			if err := seedCloneFromCheckout(executor, checkout, staging, originURLs, recorded, &relocated, starts...); err != nil {
				return nil, err
			}
		}
		if cloneSeedModeIsFreshBranch(mode) {
			args := []string{"switch", "--no-track", "-C", checkout.Branch, start}
			base := "HEAD"
			if exact != nil {
				kind, err := managedGitStdout(executor, checkout.Target, staging, []string{"cat-file", "-t", start}, "check exact checkout commit")
				if err != nil {
					return nil, err
				}
				if kind != "commit" {
					return nil, errors.New("exact checkout object is not a commit")
				}
				if checkout.BaseCommit != nil {
					base = *checkout.BaseCommit
				}
				args = []string{"switch", "--detach", start}
				if exact.Branch != nil {
					args = []string{"switch", "--no-track", "-C", *exact.Branch, start}
				}
			}
			switchBranch := managedGitCommand(
				core.SshTrafficClassControl,
				checkout.Target,
				staging,
				args,
				"select managed clone starting branch",
			)
			switchBranch = targets.WritesPathOnManagedTarget(switchBranch, checkout.Target, staging)
			if _, err := targets.ExecuteChecked(executor, switchBranch); err != nil {
				return nil, err
			}
			// The session's changes are compared with this base, which
			// no branch keeps once the session rewrites its own, so Git
			// would prune it as it does in a workspace (#2712). The clone
			// is this session's alone and goes with it.
			retainBase := managedGitCommand(
				core.SshTrafficClassControl,
				checkout.Target,
				staging,
				[]string{"update-ref", core.HistoryCutoffBaseRef, base},
				"keep managed clone starting commit",
			)
			if _, err := targets.ExecuteChecked(executor, retainBase); err != nil {
				return nil, err
			}
			if exact == nil && len(originURLs) != 0 {
				if err := trackCloneBranch(executor, checkout.Target, staging, checkout.Branch); err != nil {
					return nil, err
				}
			}
			// Claim the session branch before any optional checkout ref
			// that would block its name. Snapshot restore owns its refs.
			if fromRemote {
				if err := carryCheckoutRefs(executor, checkout, staging); err != nil {
					return nil, err
				}
			}
		}
		if fromRemote && len(originURLs) == 0 && recorded == nil {
			if err := discardSeedRemote(executor, checkout, staging); err != nil {
				return nil, err
			}
		}
		var notices []string
		snapshot, git, local := worktreeCloneSeedModeLocalSnapshot(mode)
		if local {
			notices = slices.Clone(snapshot.Metadata.Notices)
			// Restore runs Git fetches; keep them off the async workers.
			restored, err := checkpoint.RestoreWorkspaceSnapshotAt(git, *snapshot, staging, checkout.WorktreeRoot)
			if err != nil {
				return nil, err
			}
			notices = append(notices, restored...)
		} else {
			notices = []string{}
		}
		if err := targets.RenameOnManagedTarget(executor, checkout.Target, staging, checkout.WorktreeRoot, "publish managed clone checkout"); err != nil {
			return nil, err
		}
		published = true
		// Moving the checkout can activate different includeIf.gitdir rules.
		if cutoff && exact != nil {
			checked := func(args []string) (string, error) {
				return managedGitStdout(executor, checkout.Target, checkout.WorktreeRoot, args, "configure history cutoff clone")
			}
			if err := configureWorkspaceWithoutOrigin(checked, &exact.Commit, *checkout.BaseCommit); err != nil {
				return nil, err
			}
		}
		if err := relocated.verify(executor, checkout.Target, checkout.WorktreeRoot); err != nil {
			return nil, err
		}
		if local {
			if err := checkpoint.RepairWorkspaceSnapshot(git, *snapshot, staging, checkout.WorktreeRoot); err != nil {
				return nil, err
			}
		}
		return notices, nil
	}
	notices, createErr := create()
	cleanup := staging
	if published {
		cleanup = checkout.WorktreeRoot
	}
	if createErr != nil {
		if !published && len(launchPins) != 0 {
			if err := deleteCutoffSourceRefs(executor, checkout, launchPins); err != nil {
				slog.Warn("failed to remove cutoff pins after clone creation failed", "checkout", checkout.WorktreeRoot, "error", err)
			}
		}
		if _, err := targets.RemoveTreeOnManagedTarget(executor, checkout.Target, cleanup, "remove failed managed clone staging directory"); err != nil {
			return nil, fmt.Errorf("%w (creating the clone failed first: %v)", err, createErr)
		}
		return nil, createErr
	}
	return notices, nil
}

// seedCloneFromCheckout makes staging a copy of the checkout's repository,
// with the checkout's origin, its cached origin branches and its local
// preferences, and the commit start when given (seedCloneFromSource).
func seedCloneFromCheckout(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string, originURLs core.RemoteURLs, recorded checkpoint.RecordedOrigin, relocated *relocatedCloneOrigin, starts ...string) error {
	clone := targets.ManagedTargetCommand(
		core.SshTrafficClassBulk,
		checkout.Target,
		"git",
		[]string{
			"clone",
			// `--local` is intentionally omitted: Git already hardlinks
			// local objects by default and falls back to copying on EXDEV,
			// while an explicit `--local` makes the EXDEV link attempt fatal
			// for cross-device linked worktrees.
			"--dissociate",
			"--no-checkout",
			"--",
			checkout.SourceRepository,
			staging,
		},
	).WithPurpose("seed independent managed clone")
	clone = targets.WritesPathOnManagedTarget(clone, checkout.Target, staging)
	if _, err := targets.ExecuteChecked(executor, clone); err != nil {
		return err
	}
	if err := discardSeedRemote(executor, checkout, staging); err != nil {
		return err
	}
	if len(originURLs) != 0 {
		var err error
		if *relocated, err = writeCloneOrigin(executor, checkout, staging, originURLs); err != nil {
			return err
		}
	}
	if err := seedCloneFromSource(executor, checkout, staging, len(originURLs) != 0, starts...); err != nil {
		return err
	}
	if err := copyCloneLocalGitPreferences(executor, checkout, staging); err != nil {
		return err
	}
	if *relocated != (relocatedCloneOrigin{}) {
		_, err := relocated.settle(executor, checkout.Target, staging, recorded)
		return err
	}
	return nil
}

// discardSeedRemote removes both the temporary URL and its tracking refs
// before publishing a clone. The objects already belong to the clone.
func discardSeedRemote(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string) error {
	command := managedGitCommand(core.SshTrafficClassControl, checkout.Target, staging,
		[]string{"remote", "remove", "origin"}, "discard local seed as clone remote")
	_, err := targets.ExecuteChecked(executor, command)
	return err
}

// Show only the redacted diagnostic while keeping the original cause
// available to error classification (notably cancellation and full disks).
type cloneFetchError struct {
	message string
	cause   error
}

func (e cloneFetchError) Error() string { return e.message }
func (e cloneFetchError) Unwrap() error { return e.cause }

func initializeManagedClone(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging, objectFormat string) error {
	args := []string{"init", "--quiet"}
	if objectFormat != "" {
		args = append(args, "--object-format="+objectFormat)
	}
	initialize := targets.ManagedTargetCommand(core.SshTrafficClassControl, checkout.Target, "git",
		append(args, "--", staging)).WithPurpose("initialize managed clone for fetch")
	initialize = targets.WritesPathOnManagedTarget(initialize, checkout.Target, staging)
	if _, err := targets.ExecuteChecked(executor, initialize); err != nil {
		return err
	}
	return nil
}

// seedCloneFromRemote takes complete history first, then asks the checkout
// only for missing objects. The remote is the snapshot's recorded origin,
// the checkout's origin or, without either, a temporary source of objects.
func seedCloneFromRemote(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging, objectFormat string, seedFromSource bool, originURLs core.RemoteURLs, historyURL string, recorded checkpoint.RecordedOrigin, start string, prerequisites []string, githubToken core.GithubTokenSource, relocated *relocatedCloneOrigin) error {
	if githubToken == nil {
		githubToken = core.FixedGithubToken(nil)
	} else {
		githubToken = githubToken.Once()
	}
	if err := initializeManagedClone(executor, checkout, staging, objectFormat); err != nil {
		return err
	}
	hasOrigin := len(originURLs) != 0
	if hasOrigin {
		var err error
		if *relocated, err = writeCloneOrigin(executor, checkout, staging, originURLs); err != nil {
			return err
		}
	} else {
		if recorded != nil {
			historyURL = recorded.URL()
		}
		if err := appendCloneGitConfig(executor, checkout.Target, staging, cloneOriginConfig(core.RemoteURLs{historyURL})); err != nil {
			return err
		}
	}
	if seedFromSource {
		if err := copyCloneLocalGitPreferences(executor, checkout, staging); err != nil {
			return err
		}
	}
	// A snapshot's clone fetches the origin the snapshot recorded, which the
	// restore would give it anyway, rather than the checkout's current one.
	replaced := !hasOrigin
	if hasOrigin {
		var err error
		if replaced, err = relocated.settle(executor, checkout.Target, staging, recorded); err != nil {
			return err
		}
	}
	// The URL Git fetches from under the copied rules decides whether
	// the session's GitHub token applies.
	probe := managedGitCommand(core.SshTrafficClassControl, checkout.Target, staging,
		[]string{"remote", "get-url", "origin"}, "inspect managed clone origin")
	probe.SensitiveOutput = true
	output, err := executor.Execute(&probe)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("inspect managed clone origin failed with status %d", output.Status)
	}
	fetchURL := core.GitOutputLine(string(output.Stdout))
	transport := originTransport{url: fetchURL}
	network := func(args originGitArgs, stdin []byte, purpose string) (string, error) {
		out, err := originNetworkGitStdout(core.SshTrafficClassBulk, executor, checkout.Target, staging, staging, &transport, githubToken, args, stdin, purpose)
		if err != nil {
			if clean := core.RedactGitDiagnostic(err.Error(), fetchURL, transport.url); clean != err.Error() {
				err = cloneFetchError{message: clean, cause: err}
			}
		}
		return out, err
	}
	// Fetch all tags, including those no branch reaches.
	fetch := []string{"fetch", "--no-write-fetch-head", "--no-recurse-submodules", "--tags"}
	var branch, unborn string
	if !seedFromSource {
		// Like clone, accept the recorded origin's shallow boundaries.
		// Otherwise Git can skip refs with only a warning.
		fetch = append(fetch, "--update-shallow")
		// Newer Git may set origin/HEAD at fetch time. Use clone's
		// selection rules below, even for an ambiguous detached tip.
		fetch = append([]string{"-c", "remote.origin.followRemoteHEAD=never"}, fetch...)
		advertised, err := network(throughOrigin("ls-remote", "--symref", "origin", "HEAD"), nil, "resolve snapshot origin HEAD")
		if err != nil {
			return err
		}
		branch = advertisedDefaultBranch(advertised)
		if objectFormat == "" {
			_, tip := core.AdvertisedGitTips(advertised)
			format := "sha1"
			if tip == "" {
				unborn, format, err = unbornCloneHead(executor, checkout.Target, staging, network)
				if err != nil {
					return err
				}
			} else if len(tip) == 64 {
				format = "sha256"
			}
			// Only an empty, newly initialized repository can change format.
			if err := appendCloneGitConfig(executor, checkout.Target, staging, []gitConfigEntry{
				{key: "core.repositoryformatversion", value: "1"},
				{key: "extensions.objectformat", value: format},
			}); err != nil {
				return err
			}
		}
	} else if !hasOrigin && recorded == nil {
		// Resolve a temporary remote's relative URL where Git normally does,
		// keeping the configuration and all writes in the staging clone.
		fetch = append([]string{"-C", checkout.SourceRepository, "--git-dir=" + joinOnManagedTarget(checkout.Target, staging, ".git")}, fetch...)
	}
	fetch = append(fetch, "origin")
	if !seedFromSource {
		// HEAD may move, appear or disappear after ls-remote. Fetch it
		// alongside the branches, allowing no match for an unborn HEAD.
		fetch = append(fetch, "+refs/heads/*:refs/remotes/origin/*", "+HEAD*:"+snapshotOriginHeadRef+"*")
	}
	if _, err := network(throughOrigin(fetch...), nil, "fetch managed clone history from origin"); err != nil {
		if !seedFromSource {
			return err
		}
		return fmt.Errorf("the checkout at %s is a shallow or partial clone, so its managed clone takes the history and objects it lacks from a remote, and fetching it failed: %w", checkout.SourceRepository, err)
	}
	if !seedFromSource {
		head, err := takeSnapshotOriginHead(executor, checkout.Target, staging)
		if err != nil {
			return err
		}
		if head == "" {
			branch = unborn
			if branch == "" {
				branch, _, err = unbornCloneHead(executor, checkout.Target, staging, network)
				if err != nil {
					return err
				}
			}
		}
		if err := setSnapshotCloneHead(executor, checkout, staging, branch, head); err != nil {
			return err
		}
	}
	// The checkout's cached origin/HEAD names its own origin's default
	// branch, not a replacement's.
	cached := core.OriginBranches{}
	if !replaced {
		if cached, err = readSourceOriginBranches(executor, checkout.Target, checkout.SourceRepository); err != nil {
			return err
		}
	}
	if cached.Head != nil {
		present := managedGitCommand(core.SshTrafficClassControl, checkout.Target, staging,
			[]string{"show-ref", "--verify", "--quiet", cached.Head.Ref}, "find cached origin HEAD in managed clone")
		output, err := executor.Execute(&present)
		if err != nil {
			return err
		}
		if output.Status == 0 {
			if err := setCloneOriginHead(executor, checkout, staging, cached.Head.Branch); err != nil {
				return err
			}
		}
	}
	// The commits the clone needs that origin's refs did not bring. The
	// start is the session's and must come from the checkout. A snapshot
	// prerequisite the checkout lacks is left to the restore, which asks
	// origin for it (checkpoint.fetchPrerequisites).
	var wanted []string
	for _, id := range append([]string{start}, prerequisites...) {
		if id != "" && !slices.Contains(wanted, id) {
			wanted = append(wanted, id)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	inClone, err := heldObjects(executor, managedGitCommand(core.SshTrafficClassControl, checkout.Target, staging,
		[]string{"cat-file", "--batch-check=%(objectname)"}, "find commits in managed clone"), wanted)
	if err != nil {
		return err
	}
	var lent, optional []string
	for _, id := range wanted {
		switch {
		case inClone[id]:
		case id == start:
			lent = append(lent, id)
		default:
			optional = append(optional, id)
		}
	}
	if len(optional) > 0 && !seedFromSource {
		// A force-push may have left a prerequisite outside every branch
		// and tag. Fetch it while the session credential is still available.
		for _, id := range optional {
			if !core.IsObjectID(id) {
				return errors.New("invalid snapshot prerequisite object ID")
			}
		}
		args := []string{"fetch", "--update-shallow", "--no-write-fetch-head", "--no-tags", "--no-prune", "--no-prune-tags", "--refmap=", "--no-recurse-submodules", "--stdin", "origin"}
		if absoluteOnManagedTarget(checkout.Target, transport.url) || strings.HasPrefix(transport.url, "file://") {
			// As in seedCloneFromSource, protocol v2 lets local upload-pack
			// supply objects preflight found on disk even after a ref moved.
			args = append([]string{"-c", "protocol.version=2"}, args...)
		}
		_, err := network(throughOrigin(args...),
			[]byte(strings.Join(optional, "\n")+"\n"), "fetch snapshot prerequisites")
		return err
	}
	if len(optional) > 0 {
		// Asking the checkout for an object it does not hold fails the
		// whole fetch, and a partial checkout asked whether it holds one
		// would download it.
		checkoutExecutor := executor
		if ssh := targets.ManagedTargetSSH(checkout.Target); ssh != nil {
			checkoutExecutor = workerstaging.ProjectGitExecutor(executor, ssh)
		}
		inCheckout, err := heldObjects(checkoutExecutor, storedObjectsGit(checkout.Target, checkout.SourceRepository,
			[]string{"cat-file", "--batch-check=%(objectname)"}, "find snapshot prerequisites in checkout"), optional)
		if err != nil {
			return err
		}
		for _, id := range optional {
			if inCheckout[id] {
				lent = append(lent, id)
			}
		}
	}
	if len(lent) == 0 {
		return nil
	}
	return lendCheckoutObjects(executor, checkout, staging, lent)
}

// ls-remote omits an unborn HEAD, even when the server reports its
// branch. Ask clone for just that branch (no tags or other branches).
// The expanded URL goes in a private config, never on the command line.
func unbornCloneHead(executor core.CommandExecutor, target core.ManagedWorktreeTarget, staging string, network func(originGitArgs, []byte, string) (string, error)) (string, string, error) {
	probe := joinOnManagedTarget(target, staging, ".git/mj-head")
	if _, err := managedGitStdout(executor, target, staging, []string{"init", "--quiet", "--", probe}, "initialize origin HEAD probe"); err != nil {
		return "", "", err
	}
	config := joinOnManagedTarget(target, probe, ".git/config")
	repo := joinOnManagedTarget(target, probe, "head")
	clone := func(t originTransport) ([]string, error) {
		// Git expands insteadOf only once. Point directly at the selected
		// endpoint, with a distinct alias if this probe itself retries.
		alias := "mj-head:"
		if core.IsGithubHTTPSURL(t.url) {
			alias = "mj-head-https:"
		}
		if err := appendCloneGitConfig(executor, target, probe, []gitConfigEntry{{key: "url." + t.url + ".insteadOf", value: alias}}); err != nil {
			return nil, err
		}
		return []string{"-c", "include.path=" + config, "clone", "--no-checkout", "--no-local", "--single-branch", "--no-tags", "--", alias, repo}, nil
	}
	if _, err := network(clone, nil, "read unborn origin HEAD"); err != nil {
		return "", "", err
	}
	_, branch, err := managedCheckoutHead(executor, target, repo, "read unborn branch")
	if err != nil {
		return "", "", err
	}
	format, err := managedGitStdout(executor, target, repo, []string{"rev-parse", "--show-object-format"}, "read origin object format")
	if err != nil {
		return "", "", err
	}
	_, err = targets.RemoveTreeOnManagedTarget(executor, target, probe, "remove origin HEAD probe")
	return branch, format, err
}

const snapshotOriginHeadRef = "refs/mj/restore/origin-head"

// Consume the exact HEAD and remove every private ref the wildcard fetched
// before the clone can be published. Any error discards the staging clone.
func takeSnapshotOriginHead(executor core.CommandExecutor, target core.ManagedWorktreeTarget, staging string) (string, error) {
	refs, err := managedGitStdout(executor, target, staging,
		[]string{"for-each-ref", "--format=%(refname) %(objectname)", "refs/mj/restore/"}, "read fetched origin HEAD")
	if err != nil {
		return "", err
	}
	var head string
	for _, line := range rustLines(refs) {
		ref, oid, _ := strings.Cut(line, " ")
		if !strings.HasPrefix(ref, snapshotOriginHeadRef) {
			continue
		}
		if ref == snapshotOriginHeadRef {
			head = oid
		}
		if _, err := managedGitStdout(executor, target, staging, []string{"update-ref", "--no-deref", "-d", ref}, "remove temporary origin HEAD"); err != nil {
			return "", err
		}
	}
	return head, nil
}

// setSnapshotCloneHead reproduces clone --no-checkout without populating
// the index. A detached HEAD can still name a branch by its commit.
func setSnapshotCloneHead(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging, branch, head string) error {
	if branch == "" && head == "" {
		return errors.New("origin HEAD changed during snapshot restore; retry the restore")
	}
	git := func(purpose string, args ...string) (string, error) {
		return managedGitStdout(executor, checkout.Target, staging, args, purpose)
	}
	const prefix = "refs/remotes/origin/"
	// The symbolic name from ls-remote is only a hint. Its fetched
	// branch must still point at the HEAD from that same fetch.
	args := []string{"for-each-ref", "--format=%(refname)"}
	if head != "" {
		args = append(args, "--points-at="+head)
	}
	refs, err := git("find branches at origin HEAD", append(args, prefix+branch)...)
	if err != nil {
		return err
	}
	matches := rustLines(refs)
	if branch == "" {
		_, initial, err := managedCheckoutHead(executor, checkout.Target, staging, "read initial branch")
		if err != nil {
			return err
		}
		for _, candidate := range append([]string{prefix + initial, prefix + "master"}, matches...) {
			if candidate != prefix+"HEAD" && slices.Contains(matches, candidate) {
				branch = strings.TrimPrefix(candidate, prefix)
				break
			}
		}
	}
	if slices.Contains(matches, prefix+branch) {
		if _, err := git("create clone default branch", "update-ref", "refs/heads/"+branch, prefix+branch); err != nil {
			return err
		}
		if head != "" {
			if err := setCloneOriginHead(executor, checkout, staging, branch); err != nil {
				return err
			}
		}
	} else if head != "" {
		_, err := git("detach clone at origin HEAD", "update-ref", "--no-deref", "HEAD", head)
		return err
	}
	if _, err := git("select clone default branch", "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
		return err
	}
	return trackCloneBranch(executor, checkout.Target, staging, branch)
}

func trackCloneBranch(executor core.CommandExecutor, target core.ManagedWorktreeTarget, staging, branch string) error {
	return appendCloneGitConfig(executor, target, staging, []gitConfigEntry{
		{key: "branch." + branch + ".remote", value: "origin"},
		{key: "branch." + branch + ".merge", value: "refs/heads/" + branch},
	})
}

// Only a missing object or a conflicting name can be isolated by splitting
// the batch. In particular, a failed ref lock alone can be a disk error.
type checkoutRefRejection struct{ error }

func sourceDoesNotHaveCommit(stderr string) bool {
	stderr = asciiLower(stderr)
	for _, needle := range []string{
		"not our ref",
		"couldn't find remote ref",
		"not a valid object name",
		"no such ref was fetched",
	} {
		if strings.Contains(stderr, needle) {
			return true
		}
	}
	return false
}

func checkCheckoutRefOutput(command *core.CommandSpec, output core.CommandOutput) error {
	_, err := targets.CheckOutput(command, output)
	if err == nil {
		return nil
	}
	detail := string(output.Stderr)
	if transportFailure(output) || core.ReportsNoSpace(detail) {
		return err
	}
	// Git reports a missing shallow parent as "Could not read <oid>"
	// followed by a failed revision walk. Leave other read errors fatal.
	first, _, _ := strings.Cut(detail, "\n")
	parent, missingParent := strings.CutPrefix(first, "error: Could not read ")
	// upload-pack cannot serve a partial checkout's missing object when
	// lazy fetching is disabled. A failed network fetch alone is fatal.
	missingPromised := strings.Contains(detail, "lazy fetching disabled") && strings.Contains(detail, " from promisor remote")
	if sourceDoesNotHaveCommit(detail) || missingPromised || (missingParent && core.IsObjectID(parent)) ||
		strings.HasPrefix(first, "fatal: missing blob object ") ||
		strings.HasPrefix(first, "fatal: unable to read tree ") ||
		strings.Contains(detail, " exists; cannot create '") ||
		strings.Contains(detail, "reference already exists") {
		return checkoutRefRejection{err}
	}
	return err
}

func lendCheckoutObjects(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string, lent []string) error {
	if err := seedCloneFromSource(executor, checkout, staging, false, lent...); err != nil {
		return fmt.Errorf("the checkout at %s is a shallow or partial clone, and fetching from it the objects the remote lacks failed: %w", checkout.SourceRepository, err)
	}
	// Every object the lent commits reach that origin's refs do not.
	check := managedGitCommand(core.SshTrafficClassControl, checkout.Target, staging,
		[]string{"rev-list", "--objects", "--quiet", "--stdin", "--not", "--all"}, "check managed clone commits are complete")
	check.Env["LC_ALL"] = "C"
	output, err := executor.ExecuteWithStdin(&check, strings.NewReader(strings.Join(lent, "\n")+"\n"))
	if err != nil {
		return err
	}
	if err := checkCheckoutRefOutput(&check, output); err != nil {
		if _, rejected := errors.AsType[checkoutRefRejection](err); !rejected {
			return err
		}
		return fmt.Errorf("the checkout at %s is a shallow or partial clone, and neither it nor the remote holds all of the history of commits %s: %w", checkout.SourceRepository, strings.Join(lent, ", "), err)
	}
	return nil
}

// carryCheckoutRefs fills gaps around the session branch and remote tags.
// Only create names, never replace: Git decides collisions (including file
// vs directory and case on the target filesystem). Asking for the exact
// object preserves annotated tags, including ones no branch reaches.
func carryCheckoutRefs(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string) error {
	list := func(repository string) ([]string, error) {
		command := managedGitCommand(core.SshTrafficClassControl, checkout.Target, repository,
			[]string{"for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/", "refs/tags/"}, "list managed clone branches and tags")
		output, err := targets.ExecuteChecked(executor, command)
		return rustLines(string(output.Stdout)), err
	}
	existing, err := list(staging)
	if err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, line := range existing {
		_, name, _ := strings.Cut(line, " ")
		taken[name] = true
	}
	local, err := list(checkout.SourceRepository)
	if err != nil {
		return err
	}
	type ref struct{ id, name string }
	var refs []ref
	var ids []string
	for _, line := range local {
		id, name, ok := strings.Cut(line, " ")
		if ok && !taken[name] {
			refs = append(refs, ref{id, name})
			ids = append(ids, id)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	held, err := heldObjects(executor, managedGitCommand(core.SshTrafficClassControl, checkout.Target, staging,
		[]string{"cat-file", "--batch-check=%(objectname)"}, "find checkout refs in managed clone"), ids)
	if err != nil {
		return err
	}
	// A shallow tip can lack parents on both sides. Keep the common case
	// batched even over SSH, splitting only a rejected batch to isolate
	// unavailable objects or names. Never install an unverified tip.
	var carry func([]ref) error
	carry = func(batch []ref) error {
		missing := map[string]bool{}
		var updates strings.Builder
		for _, r := range batch {
			if !held[r.id] {
				missing[r.id] = true
			}
			updates.WriteString("create " + r.name + "\x00" + r.id + "\x00")
		}
		var err error
		if len(missing) != 0 {
			err = lendCheckoutObjects(executor, checkout, staging, slices.Sorted(maps.Keys(missing)))
			if err == nil {
				maps.Copy(held, missing)
			}
		}
		if err == nil {
			command := managedGitCommand(core.SshTrafficClassControl, checkout.Target, staging,
				[]string{"update-ref", "--stdin", "-z"}, "create managed clone branches and tags")
			command.Env["LC_ALL"] = "C"
			command = targets.WritesPathOnManagedTarget(command, checkout.Target, staging)
			output, runErr := executor.ExecuteWithStdin(&command, strings.NewReader(updates.String()))
			if runErr != nil {
				return runErr
			}
			err = checkCheckoutRefOutput(&command, output)
		}
		if _, rejected := errors.AsType[checkoutRefRejection](err); !rejected {
			return err
		}
		if len(batch) == 1 {
			slog.Warn("skipping a checkout ref the managed clone cannot retain", "ref", batch[0].name)
			return nil
		}
		mid := len(batch) / 2
		if err := carry(batch[:mid]); err != nil {
			return err
		}
		return carry(batch[mid:])
	}
	return carry(refs)
}

// heldObjects reports which of the object IDs ids the repository that
// command, a `cat-file --batch-check=%(objectname)`, reads holds, of any
// type.
func heldObjects(executor core.CommandExecutor, command core.CommandSpec, ids []string) (map[string]bool, error) {
	output, err := executor.ExecuteWithStdin(&command, strings.NewReader(strings.Join(ids, "\n")+"\n"))
	if err != nil {
		return nil, err
	}
	stdout, err := commandStdout(output, command.Purpose)
	if err != nil {
		return nil, err
	}
	// One answer per request, in order: the object's ID, or the request
	// followed by ` missing`.
	answers := strings.Split(stdout, "\n")
	if len(answers) != len(ids) {
		return nil, fmt.Errorf("%s answered %d lines for %d objects", command.Purpose, len(answers), len(ids))
	}
	held := map[string]bool{}
	for i, answer := range answers {
		held[ids[i]] = answer == ids[i]
	}
	return held, nil
}

// sourceHistory reports whether the checkout is shallow, its promisor
// remote (empty for a non-partial clone), and its object format. A linked
// worktree answers for its repository.
func sourceHistory(executor core.CommandExecutor, target core.ManagedWorktreeTarget, source string) (bool, string, string, error) {
	answers, err := managedGitStdout(executor, target, source, []string{"rev-parse", "--is-shallow-repository", "--show-object-format"}, "check whether source repository is shallow")
	if err != nil {
		return false, "", "", err
	}
	shallow, objectFormat, ok := strings.Cut(answers, "\n")
	if !ok || (shallow != "true" && shallow != "false") {
		return false, "", "", fmt.Errorf("unexpected answer from git rev-parse: %q", answers)
	}
	purpose := "check whether source repository is a partial clone"
	read := func(args ...string) (core.CommandOutput, error) {
		command := managedGitCommand(core.SshTrafficClassControl, target, source, args, purpose)
		// In a UTF-8 locale the regular expression's `.` matches no byte
		// that is not UTF-8, which a remote's name can hold (#3013). A
		// POSIX SSH host already runs the command with LC_ALL=C
		// (core.InEnglish).
		command.Env["LC_ALL"] = "C"
		return executor.Execute(&command)
	}
	// git config exits 1 when no setting matches.
	extension, err := read("config", "--get", "extensions.partialclone")
	if err != nil {
		return false, "", "", err
	}
	switch extension.Status {
	case 0:
		// Git names no promisor remote with an empty value.
		if remote := core.GitOutputLine(string(extension.Stdout)); remote != "" {
			return shallow == "true", remote, objectFormat, nil
		}
	case 1:
	default:
		return false, "", "", fmt.Errorf("%s failed with status %d: %s", purpose, extension.Status, strings.TrimSpace(lossyText(extension.Stderr)))
	}
	promisors, err := read("config", "--type=bool", "--get-regexp", `^remote\..+\.promisor$`)
	if err != nil {
		return false, "", "", err
	}
	switch promisors.Status {
	case 0:
		// Keep Git's remote order, but the last value of each key wins.
		var order []string
		enabled := map[string]bool{}
		for _, line := range rustLines(string(promisors.Stdout)) {
			name, value, ok := strings.Cut(line, ".promisor ")
			if !ok {
				continue
			}
			remote := strings.TrimPrefix(name, "remote.")
			if _, seen := enabled[remote]; !seen {
				order = append(order, remote)
			}
			enabled[remote] = value == "true"
		}
		for _, remote := range order {
			if enabled[remote] {
				return shallow == "true", remote, objectFormat, nil
			}
		}
	case 1:
	default:
		return false, "", "", fmt.Errorf("%s failed with status %d: %s", purpose, promisors.Status, strings.TrimSpace(lossyText(promisors.Stderr)))
	}
	return shallow == "true", "", objectFormat, nil
}

// sourceIsCloneable is whether `git clone` reads source itself as a
// repository: a working tree with its own `.git`, which a linked worktree's
// file names, or a bare repository or Git directory. Git's discovery would
// also answer from a repository around source, which clone does not read.
func sourceIsCloneable(executor core.CommandExecutor, target core.ManagedWorktreeTarget, source string) (bool, error) {
	exists, err := targets.PathExistsOnManagedTarget(executor, target, source)
	if err != nil || !exists {
		return false, err
	}
	for _, gitDirectory := range []string{".git", "."} {
		command := managedGitCommand(
			core.SshTrafficClassControl,
			target,
			source,
			[]string{"rev-parse", "--resolve-git-dir", gitDirectory},
			"check whether source repository can seed a clone",
		)
		output, err := executor.Execute(&command)
		if err != nil {
			return false, err
		}
		if output.Status == 0 {
			return true, nil
		}
	}
	return false, nil
}

// snapshotCloneSeedsFromSource is whether the clone that restores a snapshot
// of objectFormat is seeded from source, the project's checkout on target, and
// so takes the checkout's local Git preferences (cloneLocalPreferences). The
// resume preflight asks it too, to check the origin under the rules the
// restore will apply. A checkout that is missing, of another object format or
// that Git cannot read does not seed: the clone then comes from origin.
func snapshotCloneSeedsFromSource(executor core.CommandExecutor, target core.ManagedWorktreeTarget, source string, objectFormat string) (bool, error) {
	cloneable, err := sourceIsCloneable(executor, target, source)
	if err != nil || !cloneable {
		return false, err
	}
	formatCommand := managedGitCommand(
		core.SshTrafficClassControl,
		target,
		source,
		[]string{"rev-parse", "--show-object-format"},
		"check source repository object format before seeding clone",
	)
	output, err := executor.Execute(&formatCommand)
	return err == nil && output.Status == 0 &&
		strings.TrimSpace(lossyText(output.Stdout)) == objectFormat, nil
}

// checkoutHistoryRemote runs only for a fresh, incomplete checkout without
// origin. Prefer its promisor, then the current branch's remote, then an
// unambiguous single remote with a fetch URL. Git still lists a remote
// after its URL is unset if other settings such as promisor remain.
func checkoutHistoryRemote(executor core.CommandExecutor, checkout *core.ManagedWorktree, promisor string) (string, bool, error) {
	target, source := checkout.Target, checkout.SourceRepository
	read := func(args ...string) ([]byte, error) {
		return managedGitBytes(executor, target, source, args, "read checkout remotes")
	}
	listed, err := read("remote")
	if err != nil {
		return "", false, err
	}
	remotes, err := core.ParseRemoteNames(string(listed))
	if err != nil || len(remotes) == 0 {
		return "", false, err
	}
	preferred := func(name string) (string, bool, error) {
		index := slices.Index(remotes, name)
		if index < 0 {
			return "", false, nil
		}
		remotes = slices.Delete(remotes, index, index+1)
		return configuredRemoteURL(executor, target, source, name)
	}
	if url, ok, err := preferred(promisor); ok || err != nil {
		return url, ok, err
	}
	branch, err := read("branch", "--show-current")
	if err != nil {
		return "", false, err
	}
	tracked, err := core.ReadTrackingRemote(core.GitOutputLine(string(branch)), read)
	if err != nil {
		return "", false, err
	}
	if url, ok, err := preferred(tracked); ok || err != nil {
		return url, ok, err
	}
	var sole string
	for _, remote := range remotes {
		url, ok, err := configuredRemoteURL(executor, target, source, remote)
		if err != nil {
			return "", false, err
		}
		if ok {
			if sole != "" {
				return "", false, nil
			}
			sole = url
		}
	}
	return sole, sole != "", nil
}

// configuredRemoteURL is the URL `repository` fetches remote from, as
// configured rather than rewritten. A clone copies the source's local `url.*`
// rewrites, which then give it the same fetch and push destinations, and a
// project's identity does not depend on this machine's rewrites.
func configuredRemoteURL(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository, remote string) (string, bool, error) {
	urls, err := managedRemoteURLs(executor, target, repository, core.RemoteURLArgs(remote), "read remote URLs")
	if err != nil {
		return "", false, err
	}
	if url := urls.FetchURL(); url != nil {
		return *url, true, nil
	}
	return "", false, nil
}

func managedRemoteURLs(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string, args []string, purpose string) (core.RemoteURLs, error) {
	command := managedGitCommand(core.SshTrafficClassControl, target, repository, args, purpose)
	command.SensitiveOutput = true
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	return core.ParseRemoteURLs(&output)
}

func cloneOriginConfig(urls core.RemoteURLs) []gitConfigEntry {
	var entries []gitConfigEntry
	for _, url := range urls {
		entries = append(entries, gitConfigEntry{key: "remote.origin.url", value: url})
	}
	return append(entries, gitConfigEntry{key: "remote.origin.fetch", value: "+refs/heads/*:refs/remotes/origin/*"})
}

// managedTargetOS is the operating system whose path rules read the paths on
// target: an SSH machine's own, otherwise this machine's.
func managedTargetOS(target core.ManagedWorktreeTarget) core.SshHostOs {
	if ssh, ok := target.(core.ManagedWorktreeTargetSsh); ok {
		return ssh.Os
	}
	return core.ThisMachineOS()
}

func anchoredCloneURL(target core.ManagedWorktreeTarget, source, url string) string {
	return core.AnchorGitURL(managedTargetOS(target), source, url)
}

// Ask Git about one URL at a time. The final line feed is Git's, but
// any others belong to the URL itself.
func cloneOriginURL(executor core.CommandExecutor, target core.ManagedWorktreeTarget, source string, push bool) (string, error) {
	args := []string{"remote", "get-url"}
	if push {
		args = append(args, "--push")
	}
	command := managedGitCommand(core.SshTrafficClassControl, target, source, append(args, "origin"), "resolve clone destination")
	command.SensitiveOutput = true
	output, err := executor.Execute(&command)
	if err != nil {
		return "", err
	}
	if output.Status == 2 { // No repository-local remote for get-url.
		return "", nil
	}
	if output.Status != 0 {
		return "", errors.New("cannot resolve the source checkout's origin URL")
	}
	url, err := stringFromUTF8(output.Stdout)
	return core.GitOutputLine(url), err
}

// Only destinations whose spelling changed can acquire a second rewrite.
type relocatedCloneOrigin struct {
	fetch, push string
}

// After copying the source's rules, ask Git where the clone will fetch
// and push. A snapshot that replaces the seed discards both destinations.
func (r *relocatedCloneOrigin) settle(executor core.CommandExecutor, target core.ManagedWorktreeTarget, staging string, recorded checkpoint.RecordedOrigin) (bool, error) {
	if recorded != nil {
		replaced, err := checkpoint.SettleRecordedOrigin(managedTargetGit{executor: executor, target: target}, staging, recorded)
		if replaced {
			*r = relocatedCloneOrigin{}
		}
		if err != nil || replaced {
			return replaced, err
		}
	}
	return false, r.verify(executor, target, staging)
}

func (r relocatedCloneOrigin) verify(executor core.CommandExecutor, target core.ManagedWorktreeTarget, root string) error {
	for i, want := range []string{r.fetch, r.push} {
		if want == "" {
			continue
		}
		got, err := cloneOriginURL(executor, target, root, i == 1)
		if err != nil {
			return err
		}
		if got != want {
			return core.RefusalUnusablef("Git rewrites the managed clone's origin after relocation. Adjust the matching `url.*.insteadOf` or `url.*.pushInsteadOf` rule or set the remote URL directly, then retry.")
		}
	}
	return nil
}

func writeCloneOrigin(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string, originURLs core.RemoteURLs) (relocatedCloneOrigin, error) {
	var relocated relocatedCloneOrigin
	target, source := checkout.Target, checkout.SourceRepository
	pushURLs, err := managedRemoteURLs(executor, target, source, core.LocalOriginPushURLArgs(), "read source push destinations")
	if err != nil {
		return relocated, err
	}
	// Git's --all output cannot distinguish a line feed in a path from
	// the next URL. Keep multi-destination lists exactly as configured.
	if len(originURLs) == 1 && len(pushURLs) <= 1 {
		fetch, err := cloneOriginURL(executor, target, source, false)
		if err != nil {
			return relocated, err
		}
		push, err := cloneOriginURL(executor, target, source, true)
		if err != nil {
			return relocated, err
		}
		anchoredFetch := anchoredCloneURL(target, source, fetch)
		anchoredPush := anchoredCloneURL(target, source, push)
		if anchoredFetch != fetch {
			originURLs = core.RemoteURLs{anchoredFetch}
			relocated.fetch = anchoredFetch
		}
		// Changing the fetch spelling can lose or introduce a pushInsteadOf
		// match. Keep an implicit push implicit when it follows fetch.
		if anchoredPush != push || (len(pushURLs) == 0 && anchoredFetch != fetch) {
			relocated.push = anchoredPush
			if len(pushURLs) != 0 || fetch != push {
				pushURLs = core.RemoteURLs{anchoredPush}
			}
		}
	}
	entries := cloneOriginConfig(originURLs)
	for _, url := range pushURLs {
		entries = append(entries, gitConfigEntry{key: "remote.origin.pushurl", value: url})
	}
	return relocated, appendCloneGitConfig(executor, target, staging, entries)
}

// seedCloneFromSource fetches from the source into the clone the commit the
// session starts from, when given, and, when the source has an origin, the
// source's cached origin branches that sit at Git's names, under those
// names: the clone's origin has Git's refspec.
//
// Dissociation copies objects reachable from the clone's own refs, not
// source-only remote refs or a launch commit whose objects live in an
// alternate store, so their objects come with this fetch. Everything is
// fetched by the commit the listing read, so a ref the source hides from
// upload-pack (`uploadpack.hideRefs`) or prunes meanwhile cannot fail the
// fetch; protocol version 2 accepts any object the source holds. The start
// is fetched without a name, so it can come from any of the source's refs.
//
// A ref elsewhere, under a namespace origin's refspecs choose, is not
// renamed to Git's name: such a namespace can hold names Git's cannot hold
// together, such as `topic` beside `topic/sub`. The clone has those
// branches after its first fetch from origin.
func seedCloneFromSource(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string, hasOrigin bool, starts ...string) error {
	var origin core.OriginBranches
	if hasOrigin {
		var err error
		if origin, err = readSourceOriginBranches(executor, checkout.Target, checkout.SourceRepository); err != nil {
			return err
		}
	}
	// Thousands of branches can exceed the command-line limit, so the
	// refspecs go on standard input.
	var refspecs strings.Builder
	for _, start := range starts {
		if start != "" {
			refspecs.WriteString(start + "\n")
		}
	}
	for _, reference := range origin.Tracked {
		if reference.GitNamed() {
			refspecs.WriteString("+" + reference.Commit + ":" + reference.Ref + "\n")
		}
	}
	if refspecs.Len() == 0 {
		return nil
	}
	fetch, err := managedNetworkGitCommand(executor,
		core.SshTrafficClassBulk,
		checkout.Target,
		staging,
		[]string{
			"-c", "protocol.version=2",
			"fetch",
			"--no-write-fetch-head",
			"--no-tags",
			"--no-recurse-submodules",
			"--stdin",
			"--",
			checkout.SourceRepository,
		},
		"preserve cached origin branches",
	)
	if err != nil {
		return err
	}
	fetch.Env["LC_ALL"] = "C"
	fetch = targets.WritesPathOnManagedTarget(fetch, checkout.Target, staging)
	output, err := executor.ExecuteWithStdin(&fetch, strings.NewReader(refspecs.String()))
	if err != nil {
		return err
	}
	if err := checkCheckoutRefOutput(&fetch, output); err != nil {
		return err
	}
	if origin.Head != nil {
		return setCloneOriginHead(executor, checkout, staging, origin.Head.Branch)
	}
	return nil
}

// setCloneOriginHead points origin/HEAD at a branch fetched into the clone.
func setCloneOriginHead(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging, head string) error {
	preserve := managedGitCommand(
		core.SshTrafficClassControl,
		checkout.Target,
		staging,
		[]string{"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/" + head},
		"preserve cached origin HEAD",
	)
	_, err := targets.ExecuteChecked(executor, preserve)
	return err
}

// gitConfigEntry is one value of a Git configuration variable. key is spelled
// as `git config --list` prints it: section and variable in lower case.
type gitConfigEntry struct {
	key       string
	value     string
	valueless bool
}

var cloneConfigKey = regexp.MustCompile(`^([a-zA-Z0-9-]+)(?:\.([^\n\x00]*))?\.([a-zA-Z][a-zA-Z0-9-]*)$`)

// appendCloneGitConfig appends entries, in order, to the configuration file of
// repository, a staging clone no one else uses yet. Keys and values can hold
// credentials, so they never reach a command line: this machine writes the
// file itself, and an SSH host receives the text on standard input. Entries
// are spelled as Git's own writer spells them (config.c, write_pair), with
// every value quoted.
func appendCloneGitConfig(executor core.CommandExecutor, target core.ManagedWorktreeTarget, repository string, entries []gitConfigEntry) error {
	if len(entries) == 0 {
		return nil
	}
	subsection := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	value := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\b", `\b`)
	var text bytes.Buffer
	text.WriteByte('\n')
	var previous string
	for _, entry := range entries {
		parts := cloneConfigKey.FindStringSubmatch(entry.key)
		if parts == nil || strings.ContainsRune(entry.value, 0) {
			return errors.New("invalid Git configuration entry")
		}
		section, sub, name := parts[1], parts[2], parts[3]
		header := entry.key[:len(entry.key)-len(name)-1]
		if header != previous {
			text.WriteString("[" + section)
			if header != section {
				text.WriteString(` "` + subsection.Replace(sub) + `"`)
			}
			text.WriteString("]\n")
			previous = header
		}
		text.WriteString("\t" + name)
		if !entry.valueless {
			// Quoted, Git keeps whitespace, CR, `;` and `#` as written.
			text.WriteString(` = "` + value.Replace(entry.value) + `"`)
		}
		text.WriteByte('\n')
	}
	// The file becomes private to its owner before any entry reaches it, as
	// the checkout's credentials may have been; Git keeps the mode when it
	// rewrites the file later.
	path := joinOnManagedTarget(target, repository, ".git/config")
	if targets.ManagedTargetSSH(target) != nil {
		command := targets.ManagedTargetCommand(core.SshTrafficClassControl, target, "sh", []string{"-c", `chmod -- go-rwx "$1" && cat >> "$1"`, "mj-append-git-config", path}).WithSensitiveStdin(text.Bytes()).WithPurpose("append clone Git configuration")
		_, err := targets.ExecuteChecked(executor, targets.WritesPathOnManagedTarget(command, target, path))
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		info, err := file.Stat()
		if err == nil {
			err = file.Chmod(info.Mode().Perm() &^ 0o077)
		}
		if err != nil {
			return errors.Join(err, file.Close())
		}
	}
	_, err = file.Write(text.Bytes())
	return errors.Join(err, file.Close())
}

// cloneLocalPreferences lists, in order, the entries of source's own
// configuration file that a clone seeded from it copies (cloneLocalPreference).
func cloneLocalPreferences(executor core.CommandExecutor, target core.ManagedWorktreeTarget, source string) ([]gitConfigEntry, error) {
	listCommand := managedGitCommand(
		core.SshTrafficClassControl,
		target,
		source,
		[]string{"config", "--local", "--null", "--list"},
		"read source Git preferences",
	)
	listCommand.SensitiveOutput = true
	config, err := executor.Execute(&listCommand)
	if err != nil {
		return nil, err
	}
	if config.Status != 0 {
		return nil, fmt.Errorf("read source Git preferences failed with status %d", config.Status)
	}
	var entries []gitConfigEntry
	for _, entry := range splitNonEmptyNUL(config.Stdout) {
		rawKey, rawValue, valued := bytes.Cut(entry, []byte("\n"))
		key, err := stringFromUTF8(rawKey)
		if err != nil {
			return nil, err
		}
		if !cloneLocalPreference(key) {
			continue
		}
		value, err := stringFromUTF8(rawValue)
		if err != nil {
			return nil, err
		}
		entries = append(entries, gitConfigEntry{key: key, value: value, valueless: !valued})
	}
	return entries, nil
}

func copyCloneLocalGitPreferences(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string) error {
	entries, err := cloneLocalPreferences(executor, checkout.Target, checkout.SourceRepository)
	if err != nil {
		return err
	}
	return writeCloneLocalGitPreferences(executor, checkout, staging, entries)
}

// writeCloneLocalGitPreferences gives the clone in staging entries, which
// cloneLocalPreferences read from the checkout, and the checkout's Git
// exclusions.
func writeCloneLocalGitPreferences(executor core.CommandExecutor, checkout *core.ManagedWorktree, staging string, entries []gitConfigEntry) error {
	if err := appendCloneGitConfig(executor, checkout.Target, staging, entries); err != nil {
		return err
	}
	sourceExcludeOutput, err := managedGitStdout(
		executor,
		checkout.Target,
		checkout.SourceRepository,
		[]string{"rev-parse", "--path-format=absolute", "--git-path", "info/exclude"},
		"locate source Git exclusions",
	)
	if err != nil {
		return err
	}
	sourceExclude, err := core.ResolveGitPath(managedTargetOS(checkout.Target), checkout.SourceRepository, sourceExcludeOutput)
	if err != nil {
		return err
	}
	exists, err := targets.PathExistsOnManagedTarget(executor, checkout.Target, sourceExclude)
	if err != nil {
		return err
	}
	if exists {
		cloneExcludeOutput, err := managedGitStdout(
			executor,
			checkout.Target,
			staging,
			[]string{"rev-parse", "--path-format=absolute", "--git-path", "info/exclude"},
			"locate clone Git exclusions",
		)
		if err != nil {
			return err
		}
		cloneExclude, err := core.ResolveGitPath(managedTargetOS(checkout.Target), staging, cloneExcludeOutput)
		if err != nil {
			return err
		}
		if err := targets.CopyFileOnManagedTarget(executor, checkout.Target, sourceExclude, cloneExclude, "preserve source Git exclusions"); err != nil {
			return err
		}
	}
	return nil
}

func cloneLocalPreference(key string) bool {
	for _, prefix := range []string{"user.", "commit.", "gpg.", "credential.", "url.", "push."} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	switch key {
	case "core.hookspath", "core.excludesfile", "core.attributesfile", "core.sshcommand":
		return true
	}
	return false
}

// sourceRepositoryHoldsGit is whether `source_repository` exists on the
// target and is the top level of a Git working tree: the question that
// decides whether the clone exclusion can still be written there, with
// `git -C <source>` commands that need a working tree.
func sourceRepositoryHoldsGit(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	exists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.SourceRepository)
	if err != nil || !exists {
		return false, err
	}
	holdsGit, _, err := holdsOwnGitCheckout(executor, worktree.Target, worktree.SourceRepository)
	return holdsGit, err
}

// holdsOwnGitCheckout is whether `directory` is the top level of its own Git
// working tree on the target. `--git-dir` alone also answers for a repository
// in a parent directory (#3331), and a managed checkout sits inside its source
// repository (#3369); `--resolve-git-dir .git` accepts only a Git directory or
// a gitfile in `directory` itself, and `--is-inside-work-tree` prints false
// when that repository is configured bare, so Git that fails there answers no.
// The output is Git's, for a caller that reports why Git did not answer yes.
func holdsOwnGitCheckout(executor core.CommandExecutor, target core.ManagedWorktreeTarget, directory string) (bool, core.CommandOutput, error) {
	command := managedGitCommand(
		core.SshTrafficClassControl,
		target,
		directory,
		[]string{"rev-parse", "--resolve-git-dir", ".git", "--is-inside-work-tree"},
		"check whether a directory is its own Git checkout",
	)
	output, err := executor.Execute(&command)
	if err != nil || output.Status != 0 {
		return false, output, err
	}
	// The last line answers `--is-inside-work-tree`; the Git directory
	// printed before it may itself contain a newline.
	stdout := bytes.TrimRight(output.Stdout, "\r\n")
	return string(stdout[bytes.LastIndexByte(stdout, '\n')+1:]) == "true", output, nil
}

// Recreate a retired checkout from the session branch. Returns whether this
// call created it, so a failed resume can put the session back into its
// stopped, checkout-free state.
func restoreManagedCloneOriginDelta(executor core.CommandExecutor, worktree *core.ManagedWorktree, archive string, manifest *core.ArchiveManifest, githubToken core.GithubTokenSource, cutoffRoots ...string) (managedCloneRestoreOutcome, error) {
	if worktree.Kind != core.ManagedCheckoutKindClone {
		return nil, errors.New("origin delta resume requires an independent managed clone")
	}
	if len(manifest.Repositories) != 1 {
		return nil, errors.New("origin delta resume requires exactly one repository")
	}
	repository := &manifest.Repositories[0]
	metadata := repository.Metadata.OriginDelta
	if metadata == nil {
		return nil, errors.New("origin delta metadata is missing")
	}
	// A rewrite can leave the pin out of the pack prerequisites. The next
	// capture still excludes both original roots, so restore them both.
	if metadata.HistoryCutoff != (cutoffRoots != nil) {
		return nil, errors.New("snapshot history cutoff does not match the managed checkout")
	}
	holdsGit, err := sourceRepositoryHoldsGit(executor, worktree)
	if err != nil {
		return nil, err
	}
	if holdsGit && managedCheckoutIsInsideSource(worktree) {
		if err := ensureManagedWorktreeExcluded(executor, worktree.Target, worktree.SourceRepository, worktree.Kind); err != nil {
			return nil, err
		}
	}
	switch worktree.Target.(type) {
	case core.ManagedWorktreeTargetLocal:
		spooled, err := checkpoint.SpoolOriginDeltaSnapshotUnless(archive, manifest, repository, executor.CancellationRequested)
		if err != nil {
			return nil, err
		}
		if spooled == nil {
			return nil, errors.New("origin delta metadata is missing")
		}
		defer spooled.Close()
		snapshot := spooled.Snapshot()
		git := executorGitLocal(executor)
		notices, err := createManagedCloneWithSnapshot(executor, worktree, cloneSeedModeLocalSnapshot{
			cutoffRoots: cutoffRoots,
			snapshot:    &snapshot,
			git:         &git,
		}, githubToken)
		if err != nil {
			return nil, err
		}
		return managedCloneRestoreOutcomeRestoredLocally{value: notices}, nil
	default:
		// Seed the empty clone on the SSH host; `restore_into_target` then
		// invokes `mj-worker worker restore-checkpoint` with
		// `restore_repositories = true` so the snapshot is unpacked and
		// applied directly on the SSH host.
		if _, err := createManagedCloneWithSnapshot(executor, worktree, cloneSeedModeRemoteSnapshot{
			cutoffRoots:   cutoffRoots,
			objectFormat:  metadata.ObjectFormat,
			originURL:     metadata.OriginURL,
			prerequisites: metadata.Prerequisites,
		}, githubToken); err != nil {
			return nil, err
		}
		return managedCloneRestoreOutcomeSeededForRemoteRestore{}, nil
	}
}

// Upgrade a legacy linked-worktree record to a fresh independent managed clone
// under `<source_repository>/.mj/clones/<session_id>`. The project's
// subdirectory follows from the descriptor, so the record stores no path.
func upgradeLegacyWorktreeToClone(worktree *core.ManagedWorktree, sessionID string) core.ManagedWorktree {
	upgraded := *worktree
	upgraded.WorktreeRoot = core.Join(worktree.SourceRepository, filepath.Join(".mj", "clones", sessionID))
	upgraded.Kind = core.ManagedCheckoutKindClone
	return upgraded
}

// Resume a legacy `ManagedCheckoutKind::Worktree` archive into a fresh
// independent managed clone:
//  1. Clone `metadata.origin` (or `source_repository` when `origin` is empty).
//  2. If `base_commit` is missing from that clone, fetch it once from
//     `source_repository` on the original target.
//  3. Apply the archived legacy delta and check out the saved commit on the
//     saved branch name, or as a detached HEAD (with a notice) on collision.
func restoreLegacyWorktreeAsManagedClone(executor core.CommandExecutor, checkout *core.ManagedWorktree, archive string, manifest *core.ArchiveManifest, cancel checkpoint.ArchivePurgeCancel) ([]string, error) {
	if checkout.Kind != core.ManagedCheckoutKindClone {
		return nil, errors.New("legacy worktree resume requires an upgraded managed clone target")
	}
	if _, local := checkout.Target.(core.ManagedWorktreeTargetLocal); !local {
		return nil, errors.New("legacy worktree resume into a fresh clone currently requires a local target")
	}
	if len(manifest.Repositories) != 1 {
		return nil, errors.New("legacy worktree resume requires exactly one archived repository")
	}
	repository := &manifest.Repositories[0]
	holdsGit, err := sourceRepositoryHoldsGit(executor, checkout)
	if err != nil {
		return nil, err
	}
	if holdsGit && managedCheckoutIsInsideSource(checkout) {
		if err := ensureManagedWorktreeExcluded(executor, checkout.Target, checkout.SourceRepository, checkout.Kind); err != nil {
			return nil, err
		}
	}

	parent, ok := core.HostPathParent(checkout.WorktreeRoot)
	if !ok {
		return nil, errors.New("managed clone has no parent")
	}
	staging := withExtension(checkout.WorktreeRoot, "provisioning")
	stagingExists, err := targets.PathExistsOnManagedTarget(executor, checkout.Target, staging)
	if err != nil {
		return nil, err
	}
	occupied := stagingExists
	if !occupied {
		occupied, err = targets.PathExistsOnManagedTarget(executor, checkout.Target, checkout.WorktreeRoot)
		if err != nil {
			return nil, err
		}
	}
	if occupied {
		return nil, fmt.Errorf("managed clone path is already occupied: %s", checkout.WorktreeRoot)
	}
	if err := targets.MakeDirectoryOnManagedTarget(executor, checkout.Target, parent, "create managed clone parent"); err != nil {
		return nil, err
	}

	// verifies is whether `cat-file -e` finds the archive's base commit in the
	// fresh clone; a command that fails to run answers no, as in Rust.
	hasCommit := func(base string, purpose string) bool {
		command := managedGitCommand(
			core.SshTrafficClassControl,
			checkout.Target,
			staging,
			[]string{"cat-file", "-e", base + "^{commit}"},
			purpose,
		)
		output, err := executor.Execute(&command)
		return err == nil && output.Status == 0
	}
	// The legacy worktree shared the checkout's configuration, so the clone
	// reaches origin under the checkout's local preferences, and keeps them
	// (#3279). A checkout that is gone or that Git cannot read gives none.
	configuration, err := readLegacyCheckoutConfiguration(executor, checkout)
	if err != nil {
		return nil, err
	}
	movedToDestination := false
	create := func() ([]string, error) {
		origin := strings.TrimSpace(repository.Metadata.Origin)
		if origin != "" {
			origin, err := resolvedOriginURL(checkout.WorktreeRoot, origin)
			if err != nil {
				return nil, err
			}
			if err := cloneLegacyWorktreeOrigin(executor, checkout, origin, staging, configuration); err != nil {
				return nil, err
			}
		} else {
			exists, err := targets.PathExistsOnManagedTarget(executor, checkout.Target, checkout.SourceRepository)
			if err != nil {
				return nil, err
			}
			if !exists {
				return nil, fmt.Errorf("managed worktree source repository is unavailable: %s", checkout.SourceRepository)
			}
			clone := targets.ManagedTargetCommand(
				core.SshTrafficClassBulk,
				checkout.Target,
				"git",
				[]string{
					"clone",
					// `--local` is intentionally omitted: Git already
					// hardlinks local objects by default and falls back to
					// copying on EXDEV, while an explicit `--local` makes
					// the EXDEV link attempt fatal for cross-device linked
					// worktrees.
					"--dissociate",
					"--no-checkout",
					"--",
					checkout.SourceRepository,
					staging,
				},
			).WithPurpose("clone local source repository for originless legacy worktree resume")
			clone = targets.WritesPathOnManagedTarget(clone, checkout.Target, staging)
			if _, err := targets.ExecuteChecked(executor, clone); err != nil {
				return nil, err
			}
		}

		baseCommit := strings.TrimSpace(repository.Metadata.BaseCommit)
		if baseCommit != "" {
			hasBase := hasCommit(baseCommit, "check whether archive base commit is present in fresh clone")
			if !hasBase {
				exists, err := targets.PathExistsOnManagedTarget(executor, checkout.Target, checkout.SourceRepository)
				if err != nil {
					return nil, err
				}
				if !exists {
					return nil, fmt.Errorf("archive base commit %s is missing from origin and source repository %s is unavailable", baseCommit, checkout.SourceRepository)
				}
				// The fetches are attempts: the verification below decides
				// whether the base commit arrived, so their failures are not
				// errors by themselves.
				fetchHeads := managedGitCommand(
					core.SshTrafficClassBulk,
					checkout.Target,
					staging,
					[]string{
						"fetch",
						"--no-tags",
						"--",
						checkout.SourceRepository,
						"+refs/heads/*:refs/mj-legacy-source/*",
						"+HEAD:refs/mj-legacy-source/HEAD",
					},
					"fetch missing base commit from source repository",
				)
				fetchHeads = targets.WritesPathOnManagedTarget(fetchHeads, checkout.Target, staging)
				if _, err := executor.Execute(&fetchHeads); err != nil {
					slog.Debug("fetching the source heads for the archive base commit failed", "error", err)
				}
				if !hasCommit(baseCommit, "recheck archive base commit after fetching source heads") {
					fetchBase := managedGitCommand(
						core.SshTrafficClassBulk,
						checkout.Target,
						staging,
						[]string{"fetch", "--no-tags", "--", checkout.SourceRepository, baseCommit},
						"fetch archive base commit directly from source repository",
					)
					fetchBase = targets.WritesPathOnManagedTarget(fetchBase, checkout.Target, staging)
					if _, err := executor.Execute(&fetchBase); err != nil {
						slog.Debug("fetching the archive base commit directly failed", "error", err)
					}
				}
				listRefs := managedGitCommand(
					core.SshTrafficClassControl,
					checkout.Target,
					staging,
					[]string{"for-each-ref", "--format=%(refname)", "refs/mj-legacy-source/"},
					"list temporary legacy source refs",
				)
				if refs, err := executor.Execute(&listRefs); err == nil && refs.Status == 0 {
					for _, refname := range rustLines(lossyText(refs.Stdout)) {
						refname = strings.TrimSpace(refname)
						if refname == "" {
							continue
						}
						remove := managedGitCommand(
							core.SshTrafficClassControl,
							checkout.Target,
							staging,
							[]string{"update-ref", "-d", refname},
							"remove temporary legacy source ref",
						)
						if _, err := executor.Execute(&remove); err != nil {
							slog.Debug("removing a temporary legacy source ref failed", "ref", refname, "error", err)
						}
					}
				}
				verify := managedGitCommand(
					core.SshTrafficClassControl,
					checkout.Target,
					staging,
					[]string{"cat-file", "-e", baseCommit + "^{commit}"},
					"verify archive base commit after fetching from source repository",
				)
				if _, err := targets.ExecuteChecked(executor, verify); err != nil {
					return nil, err
				}
			}
		}
		// After the fetches from the checkout, which its url.* rules must
		// not redirect.
		if configuration != nil {
			if err := writeCloneLocalGitPreferences(executor, checkout, staging, configuration.preferences); err != nil {
				return nil, err
			}
		}

		git := executorGitLocal(executor)
		notices, err := checkpoint.RestoreSingleRepositoryIntoClone(archive, staging, &git, cancel)
		if err != nil {
			return nil, err
		}
		if err := targets.RenameOnManagedTarget(executor, checkout.Target, staging, checkout.WorktreeRoot, "publish resumed legacy managed clone"); err != nil {
			return nil, err
		}
		movedToDestination = true
		var paths []string
		for _, nested := range repository.LinkedWorktrees {
			paths = append(paths, nested.Metadata.Path)
		}
		if err := checkpoint.RelinkWorktrees(&git, checkout.WorktreeRoot, staging, checkout.WorktreeRoot, paths); err != nil {
			return nil, err
		}
		return notices, nil
	}
	notices, createErr := create()
	if createErr != nil {
		cleanupPath := staging
		if movedToDestination {
			cleanupPath = checkout.WorktreeRoot
		}
		if _, err := targets.RemoveTreeOnManagedTarget(executor, checkout.Target, cleanupPath, "remove failed legacy managed clone"); err != nil {
			return nil, fmt.Errorf("%w (removing the failed legacy managed clone also failed: %v)", createErr, err)
		}
		return nil, createErr
	}
	return notices, nil
}

// legacyCheckoutConfiguration is what a legacy resume takes from the checkout
// the worktree belonged to, read once before the clone so that every step
// uses the same answer.
type legacyCheckoutConfiguration struct {
	// preferences are its local preferences (cloneLocalPreferences).
	preferences []gitConfigEntry
	// origin is its origin URL as configured, before rewriting, or "".
	origin string
}

// readLegacyCheckoutConfiguration is nil when the checkout is gone, is not a
// repository `git clone` reads, or Git cannot read its configuration.
func readLegacyCheckoutConfiguration(executor core.CommandExecutor, checkout *core.ManagedWorktree) (*legacyCheckoutConfiguration, error) {
	cloneable, err := sourceIsCloneable(executor, checkout.Target, checkout.SourceRepository)
	if err != nil || !cloneable {
		return nil, err
	}
	preferences, err := cloneLocalPreferences(executor, checkout.Target, checkout.SourceRepository)
	var origin string
	if err == nil {
		origin, _, err = configuredRemoteURL(executor, checkout.Target, checkout.SourceRepository, "origin")
	}
	if err != nil {
		slog.Warn("reading the checkout's Git configuration failed; resuming the legacy worktree without its preferences", "path", checkout.SourceRepository, "error", err)
		return nil, nil
	}
	return &legacyCheckoutConfiguration{preferences: preferences, origin: origin}, nil
}

// legacyOriginAlias names origin in a legacy resume's clone command, which a
// url.*.insteadOf rule given in the environment turns into the URL Git
// fetches from. `git clone` takes a URL without a `:` as a path, which it does
// not rewrite, and the rewritten URL can hold credentials, which the command
// line would show to other users of the host.
const legacyOriginAlias = "mj-legacy-origin:"

// legacyOriginRemote is the remote whose URL, given in the environment, a
// legacy resume resolves under the checkout's rules.
const legacyOriginRemote = "mj-legacy-origin"

// cloneLegacyWorktreeOrigin clones origin into staging under the url.*,
// credential.* and core.sshCommand settings of the checkout's configuration,
// nil when there is none. They reach Git in the environment, not on its
// command line. An origin recorded as the checkout's rules rewrote its
// configured one is cloned from that rewriting, because applying the rules
// again to a URL they produced could lead elsewhere, and the clone records the
// configured spelling, including any credentials. Otherwise the clone
// records origin as given.
func cloneLegacyWorktreeOrigin(executor core.CommandExecutor, checkout *core.ManagedWorktree, origin string, staging string, configuration *legacyCheckoutConfiguration) error {
	var reach []gitConfigEntry
	if configuration != nil {
		for _, entry := range configuration.preferences {
			if strings.HasPrefix(entry.key, "url.") || strings.HasPrefix(entry.key, "credential.") || entry.key == "core.sshcommand" {
				reach = append(reach, entry)
			}
		}
	}
	// resolve is the URL Git fetches url from under the rules. url, which
	// can hold credentials, is a remote's URL in the environment. `/` holds
	// no repository whose rules would join the rules.
	resolve := func(url string) (string, error) {
		command := withGitConfigEnvironment(targets.ManagedTargetCommand(
			core.SshTrafficClassControl,
			checkout.Target,
			"git",
			[]string{"-C", "/", "ls-remote", "--get-url", legacyOriginRemote},
		).WithPurpose("resolve origin under the checkout's rules"), append(slices.Clone(reach), gitConfigEntry{key: "remote." + legacyOriginRemote + ".url", value: url}))
		output, err := targets.ExecuteChecked(executor, command)
		return strings.TrimSuffix(string(output.Stdout), "\n"), err
	}
	source, record := origin, origin
	if len(reach) != 0 {
		var rewritten string
		matched := false
		if configured := configuration.origin; configured != "" && configured != origin {
			effective, err := resolve(configured)
			if err != nil {
				return err
			}
			if effective != configured && core.RedactOriginCredentials(effective) == origin {
				rewritten, matched = effective, true
				record = configured
			}
		}
		if !matched {
			var err error
			if rewritten, err = resolve(origin); err != nil {
				return err
			}
		}
		// A matched origin is cloned from its rewritten URL even when that
		// is the recorded one, which the rules would rewrite again.
		if matched || rewritten != record {
			reach = append(reach, gitConfigEntry{key: "url." + rewritten + ".insteadof", value: legacyOriginAlias})
			source = legacyOriginAlias
		}
	}
	clone := targets.ManagedTargetCommand(
		core.SshTrafficClassBulk,
		checkout.Target,
		"git",
		[]string{"clone", "--no-checkout", "--", source, staging},
	).WithPurpose("clone origin for legacy worktree resume")
	clone = withGitConfigEnvironment(clone, reach)
	clone = unattendedCloneOnManagedTarget(checkout.Target, clone)
	clone = targets.WritesPathOnManagedTarget(clone, checkout.Target, staging)
	if _, err := targets.ExecuteChecked(executor, clone); err != nil {
		return err
	}
	if source == record {
		return nil
	}
	unset := managedGitCommand(core.SshTrafficClassControl, checkout.Target, staging, []string{"config", "--local", "--unset-all", "remote.origin.url"}, "remove temporary legacy clone origin")
	if _, err := targets.ExecuteChecked(executor, unset); err != nil {
		return err
	}
	return appendCloneGitConfig(executor, checkout.Target, staging, []gitConfigEntry{{key: "remote.origin.url", value: record}})
}

// withGitConfigEnvironment gives command, Git run on this machine, entries as
// configuration of its own, after any that this process's environment gives
// Git. They are kept out of the command line and of logs.
func withGitConfigEnvironment(command core.CommandSpec, entries []gitConfigEntry) core.CommandSpec {
	if len(entries) == 0 {
		return command
	}
	first, err := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	if err != nil || first < 0 {
		first = 0
	}
	for index, entry := range entries {
		n := strconv.Itoa(first + index)
		value := entry.value
		// GIT_CONFIG_VALUE cannot leave a value out. Git reads a valueless
		// key as boolean true, and refuses one for any other kind of key.
		if entry.valueless {
			value = "true"
		}
		command = command.WithSensitiveEnv("GIT_CONFIG_KEY_"+n, []byte(entry.key))
		command = command.WithSensitiveEnv("GIT_CONFIG_VALUE_"+n, []byte(value))
	}
	return command.WithSensitiveEnv("GIT_CONFIG_COUNT", []byte(strconv.Itoa(first+len(entries))))
}

func restoreManagedCloneFreshHead(executor core.CommandExecutor, worktree *core.ManagedWorktree, githubToken core.GithubTokenSource) (string, bool, error) {
	exists, err := managedWorktreeCheckoutExists(executor, worktree)
	if err != nil {
		return "", false, err
	}
	if exists {
		return "", false, nil
	}
	if _, err := createManagedCloneWithSnapshot(executor, worktree, cloneSeedModeFreshHead{}, githubToken); err != nil {
		return "", false, err
	}
	head, err := managedGitStdout(
		executor,
		worktree.Target,
		worktree.WorktreeRoot,
		[]string{"rev-parse", "--verify", "HEAD"},
		"read fresh managed clone HEAD",
	)
	if err != nil {
		return "", false, err
	}
	return head, true, nil
}

func restoreManagedWorktree(executor core.CommandExecutor, sessionID string, worktree *core.ManagedWorktree, githubToken core.GithubTokenSource) (bool, error) {
	return restoreManagedWorktreeAt(executor, sessionID, worktree, githubToken, nil)
}

func restoreManagedWorktreeAt(executor core.CommandExecutor, sessionID string, worktree *core.ManagedWorktree, githubToken core.GithubTokenSource, exact *core.ExactCheckout) (bool, error) {
	exists, err := managedWorktreeCheckoutExists(executor, worktree)
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	if worktree.Kind == core.ManagedCheckoutKindClone {
		if err := createManagedWorktreeAt(executor, worktree, nil, primaryCheckoutRequirementAny, githubToken, exact); err != nil {
			return false, err
		}
		return true, nil
	}
	sourceExists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.SourceRepository)
	if err != nil {
		return false, err
	}
	if !sourceExists {
		return false, fmt.Errorf("managed worktree source repository is unavailable: %s", worktree.SourceRepository)
	}
	present, err := managedWorktreeBranchExists(executor, worktree)
	if err != nil {
		return false, err
	}
	if !present {
		return false, fmt.Errorf("managed worktree branch is unavailable: %s", worktree.Branch)
	}
	if err := unregisterMissingWorktree(executor, sessionID, worktree); err != nil {
		return false, err
	}
	parent, ok := core.HostPathParent(worktree.WorktreeRoot)
	if !ok {
		return false, errors.New("managed worktree root has no parent")
	}
	if err := targets.MakeDirectoryOnManagedTarget(executor, worktree.Target, parent, "recreate managed worktree directory"); err != nil {
		return false, err
	}
	add := managedGitCommand(
		core.SshTrafficClassControl,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"worktree", "add", "--", worktree.WorktreeRoot, worktree.Branch},
		"restore managed raw-session worktree",
	)
	if _, err := targets.ExecuteChecked(executor, add); err != nil {
		return false, err
	}
	return true, nil
}

func ensureManagedWorktreeAvailable(executor core.CommandExecutor, worktree *core.ManagedWorktree) error {
	exists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.WorktreeRoot)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("managed worktree path already exists: %s", worktree.WorktreeRoot)
	}
	if worktree.Kind == core.ManagedCheckoutKindClone {
		return nil
	}
	branchRef := "refs/heads/" + worktree.Branch
	check := managedGitCommand(
		core.SshTrafficClassControl,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"show-ref", "--verify", "--quiet", branchRef},
		"check managed worktree branch availability",
	)
	output, err := executor.Execute(&check)
	if err != nil {
		return err
	}
	switch output.Status {
	case 0:
		return fmt.Errorf("managed worktree branch already exists: %s", worktree.Branch)
	case 1:
		return nil
	}
	return fmt.Errorf("check managed worktree branch availability failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
}

// Check whether the deterministic branch left by this session's earlier
// raw-to-workspace move can be reattached. A branch with this session's id is
// session-owned, but an active checkout elsewhere is still a collision: the
// restore must not make one branch belong to two worktrees.
func retainedManagedWorktreeBranchAvailable(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	exists, err := targets.PathEntryExistsOnManagedTarget(executor, worktree.Target, worktree.WorktreeRoot)
	if err != nil {
		return false, err
	}
	if exists {
		return false, fmt.Errorf("managed worktree path already exists: %s", worktree.WorktreeRoot)
	}
	present, err := managedWorktreeBranchExists(executor, worktree)
	if err != nil || !present {
		return false, err
	}
	used, err := managedWorktreeBranchIsCheckedOut(executor, worktree, true)
	if err != nil {
		return false, err
	}
	if used {
		return false, fmt.Errorf("managed worktree branch is still checked out: %s", worktree.Branch)
	}
	return true, nil
}

// Only a return to a verified missing checkout can discount its own
// registration. Deletion must count every registration, even a stale one.
func managedWorktreeBranchIsCheckedOut(executor core.CommandExecutor, worktree *core.ManagedWorktree, returning bool) (bool, error) {
	ref := "refs/heads/" + worktree.Branch
	branches, err := core.ReadWorktreeBranches(func(args []string, purpose string) (core.CommandOutput, error) {
		command := managedGitCommand(core.SshTrafficClassControl, worktree.Target, worktree.SourceRepository, args, purpose)
		return executor.Execute(&command)
	})
	if err != nil {
		return false, err
	}
	resolved, err := branches.Resolve(ref)
	if err != nil {
		return false, err
	}
	holders := branches.Checkouts[resolved]
	if holders > 0 {
		if !returning || holders > 1 {
			return true, nil
		}
		// Ask the same registration lookup as unregisterMissingWorktree.
		// A path in the line-oriented porcelain can itself contain newlines.
		own, err := missingWorktreeHoldsBranch(executor, worktree, resolved)
		if err != nil {
			return false, err
		}
		if !own {
			return true, nil
		}
	}
	common, err := managedGitStdout(
		executor,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"rev-parse", "--path-format=absolute", "--git-common-dir"},
		"locate managed worktree git common directory",
	)
	if err != nil {
		return false, err
	}
	if common, err = gitOutputPath(worktree.Target, common); err != nil {
		return false, err
	}
	dirs, err := targets.ReadWorktreeGitDirsOnManagedTarget(executor, worktree.Target, common,
		"read the rebases and bisects of managed worktrees")
	if err != nil {
		return false, err
	}
	return len(branches.Holding(dirs, ref, resolved)) > 0, nil
}

// managedWorktreeRecoveryRefs is the prefix of the refs that keep commits of the
// session's worktree. A commit's ID follows it.
func managedWorktreeRecoveryRefs(worktree *core.ManagedWorktree) (string, error) {
	sessionID, ok := strings.CutPrefix(worktree.Branch, "mj/")
	if !ok {
		return "", errors.New("managed worktree branch is not session-owned")
	}
	return "refs/mj/recovery/" + sessionID + "/", nil
}

// Preserve the ref that a return-to-local restore is about to reset. The
// retained `mj/<session>` branch is the source-recovery point; keeping a
// second ref makes a later commit on that branch recoverable as well.
func preserveRetainedManagedWorktreeBranch(executor core.CommandExecutor, worktree *core.ManagedWorktree) (string, error) {
	recoveryRefs, err := managedWorktreeRecoveryRefs(worktree)
	if err != nil {
		return "", err
	}
	branchRef := "refs/heads/" + worktree.Branch
	tip, err := managedGitStdout(
		executor,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"rev-parse", "--verify", branchRef},
		"read retained managed worktree branch tip",
	)
	if err != nil {
		return "", err
	}
	recoveryRef := recoveryRefs + tip
	existing := managedGitCommand(
		core.SshTrafficClassControl,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"show-ref", "--verify", "--quiet", recoveryRef},
		"check retained managed worktree recovery ref",
	)
	output, err := executor.Execute(&existing)
	if err != nil {
		return "", err
	}
	switch output.Status {
	case 0:
		existingTip, err := managedGitStdout(
			executor,
			worktree.Target,
			worktree.SourceRepository,
			[]string{"rev-parse", "--verify", recoveryRef},
			"verify retained managed worktree recovery ref",
		)
		if err != nil {
			return "", err
		}
		if existingTip != tip {
			return "", fmt.Errorf("retained managed worktree recovery ref %s points to %s, expected %s", recoveryRef, existingTip, tip)
		}
		return recoveryRef, nil
	case 1:
		update := managedGitCommand(
			core.SshTrafficClassControl,
			worktree.Target,
			worktree.SourceRepository,
			[]string{"update-ref", recoveryRef, tip},
			"preserve retained managed worktree branch",
		)
		if _, err := targets.ExecuteChecked(executor, update); err != nil {
			return "", err
		}
		return recoveryRef, nil
	}
	return "", fmt.Errorf("check retained managed worktree recovery ref failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
}

func cutoffSourceRefs(sessionID string, roots []string) ([]string, error) {
	if err := core.ValidateSessionID(sessionID); err != nil {
		return nil, err
	}
	refs := make([]string, len(roots))
	for i, oid := range roots {
		if !core.IsObjectID(oid) {
			return nil, errors.New("invalid history cutoff prerequisite")
		}
		refs[i] = "refs/mj/cutoff/" + sessionID + "/" + oid
	}
	return refs, nil
}

func deleteCutoffSourceRefs(executor core.CommandExecutor, worktree *core.ManagedWorktree, refs []string) error {
	var failures error
	for _, ref := range refs {
		_, err := managedGitStdout(core.NewShutdownOnly(executor), worktree.Target, worktree.SourceRepository,
			[]string{"--git-dir=.git", "update-ref", "--no-deref", "-d", ref}, "remove cutoff pin from source")
		failures = errors.Join(failures, err)
	}
	return failures
}

// Whether retiring a managed clone still depends on its launch commit in
// `source_repository`.
//
// Legacy checkpoints resume a clone by re-cloning `source_repository` and
// selecting `base_commit`, so retiring the clone requires that commit to
// remain reachable there. Ordinary origin deltas seed from origin and carry
// other required objects in their pack. A bare cutoff delta instead relies
// on refs/mj/cutoff/<session-id>/ in SourceRepository until Destroy.
type cloneRetirementPrerequisite int

const (
	cloneRetirementPrerequisiteLegacySourceCommit cloneRetirementPrerequisite = iota
	cloneRetirementPrerequisiteNone
)

func cloneRetirementPrerequisiteForCheckpoint(checkpointArg *core.CheckpointMetadata) cloneRetirementPrerequisite {
	if manifest, err := checkpoint.ReadCheckpointManifest(checkpointArg.ArchivePath); err == nil &&
		len(manifest.Repositories) != 0 &&
		allRepositoriesKeepTheirCheckout(manifest.Repositories) {
		return cloneRetirementPrerequisiteNone
	}
	if usesOriginDelta, err := checkpoint.CheckpointArchiveUsesOriginDelta(checkpointArg.ArchivePath); err == nil && usesOriginDelta {
		return cloneRetirementPrerequisiteNone
	}
	return cloneRetirementPrerequisiteLegacySourceCommit
}

func allRepositoriesKeepTheirCheckout(repositories []core.RepositoryManifest) bool {
	for _, repository := range repositories {
		if !repository.Metadata.ReviewRefsMetadataOnly && !repository.Metadata.PlainDirectory {
			return false
		}
	}
	return true
}

// Remove a managed worktree's checkout and keep its branch.
//
// A session that moved into a target still checkpoints as a delta against
// `hel/<session>`, so deleting that branch could let the commits those deltas
// depend on be collected. The checkout itself is dirty by design; its dirty
// state has already been carried into the target.
func retireManagedWorktree(authority *checkoutRemoval, executor core.CommandExecutor, worktree *core.ManagedWorktree, prerequisite cloneRetirementPrerequisite) error {
	if worktree.Kind == core.ManagedCheckoutKindClone && prerequisite == cloneRetirementPrerequisiteLegacySourceCommit {
		if worktree.BaseCommit == nil {
			return errors.New("managed clone has no source commit")
		}
		verify := managedGitCommand(
			core.SshTrafficClassControl,
			worktree.Target,
			worktree.SourceRepository,
			[]string{"cat-file", "-e", *worktree.BaseCommit + "^{commit}"},
			"verify clone recovery prerequisite in source repository",
		)
		if _, err := targets.ExecuteChecked(executor, verify); err != nil {
			return fmt.Errorf("verify clone recovery prerequisite in source repository: %w", err)
		}
	}
	return cleanupManagedWorktree(authority, executor, worktree, BranchDispositionKeep)
}

// RetiredTrees hands each renamed clone to the daemon's delete task. The rename
// itself sends it, so no caller that retires a clone has to.
var RetiredTrees = async.NewUnbounded[string]()

// Record only the random sibling. Once renamed, the checkout name can
// immediately belong to a new generation of this session.
func retireCloneTree(executor core.CommandExecutor, target core.ManagedWorktreeTarget, path string) (bool, error) {
	const purpose = "remove managed clone after its worker stopped"
	if _, local := target.(core.ManagedWorktreeTargetLocal); !local {
		return targets.RemoveTreeOnManagedTarget(executor, target, path, purpose)
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return targets.RemoveTreeOnManagedTarget(executor, target, path, purpose)
	}
	// Split does not clean the path: a "/link/.." in it must stay as written.
	parent, name := filepath.Split(path)
	dst := parent + ".removing-" + name + "-" + rand.Text()
	if err := store.RecordTreeRemoval(dst); err != nil {
		return false, err
	}
	// NFS can report a rename that took effect as failed, so leave the record
	// for the next daemon start to settle.
	if err := targets.RenameRetiredTree(path, dst); err != nil {
		return false, err
	}
	return true, RetiredTrees.Send(dst)
}

// Remove the checkout and its own registration without pruning sibling
// worktrees. Returns whether the repository is still there to act on at all.
//
// Every caller has stopped the session's worker first, so once the checkout
// is gone nothing can build in it again, and mbx is told to drop its build
// state for that path.
func removeManagedWorktreeCheckout(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	release := func() {
		release := buildcache.BuildStateReleaseManagedCheckout(targets.ManagedTargetSSH(worktree.Target), worktree.WorktreeRoot)
		release.Run(executor)
	}
	if worktree.Kind == core.ManagedCheckoutKindClone {
		if _, local := worktree.Target.(core.ManagedWorktreeTargetLocal); local {
			if _, err := retireCloneTree(executor, worktree.Target, managedCloneMoveKeepStage(worktree)); err != nil {
				return false, err
			}
		}
		removed, err := retireCloneTree(executor, worktree.Target, worktree.WorktreeRoot)
		if err != nil {
			return false, err
		}
		if removed {
			release()
		}
		return true, nil
	}
	sourceExists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.SourceRepository)
	if err != nil {
		return false, err
	}
	if !sourceExists {
		return false, nil
	}
	rootExists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.WorktreeRoot)
	if err != nil {
		return false, err
	}
	if rootExists {
		// Use a single `--force` so Git removes dirty checkouts while still
		// refusing locked registrations (a second `--force` would override the lock).
		remove := managedGitCommand(
			core.SshTrafficClassControl,
			worktree.Target,
			worktree.SourceRepository,
			[]string{"worktree", "remove", "--force", "--", worktree.WorktreeRoot},
			"remove managed raw-session worktree",
		)
		if _, err := targets.ExecuteChecked(executor, remove); err != nil {
			return false, err
		}
		release()
		return true, nil
	}
	// The checkout was deleted by hand. Its registration keeps the repositories
	// of its submodules, which can hold the only copy of a commit or stash, so
	// it stays, as a locked one does. Resume asks the user about it (#2733).
	recoveryRefs, err := managedWorktreeRecoveryRefs(worktree)
	if err != nil {
		return false, err
	}
	removal, err := removeMissingLinkedWorktreeAdmin(executor, worktree, recoveryRefs)
	if err != nil {
		return false, err
	}
	if removal.adminDir != "" {
		words := removal.keptNotice(worktree)
		core.SessionNotice{Words: words, Public: true}.ReportTo(executor)
	}
	return true, nil
}

// The cleanup API and browser see these words too. As for Resume, name the
// registration relative to Git's common directory and leave host paths in
// the daemon log, where trace can find them even after session deletion.
func (removal missingWorktreeRemoval) keptNotice(worktree *core.ManagedWorktree) l10n.Message {
	targetOS := managedTargetOS(worktree.Target)
	name, _ := core.ProjectFileNameForSSH(targetOS, worktree.WorktreeRoot)
	registration, _ := core.ProjectFileNameForSSH(targetOS, removal.adminDir)
	sessionID := strings.TrimPrefix(worktree.Branch, "mj/")
	slog.Warn("keeping a deleted managed worktree's Git registration",
		"session_id", sessionID, "repository", worktree.SourceRepository,
		"worktree_root", worktree.WorktreeRoot, "admin_dir", removal.adminDir, "locked", removal.locked)
	relative := ".mj/worktrees/" + name
	trace := core.MjCommand("trace --session " + sessionID)
	var cleanup l10n.Message
	if removal.locked {
		cleanup = l10n.Msg("When you no longer need the data, run `git worktree unlock %s` and then `git worktree remove %s`.", relative, relative)
	} else {
		cleanup = l10n.Msg("When you no longer need the submodule repositories in `modules/`, run `git worktree remove %s`.", relative)
	}
	if ssh := targets.ManagedTargetSSH(worktree.Target); ssh != nil {
		return l10n.Msg("Git kept the deleted worktree's registration. It can hold unpushed commits or stashes. On %s, in the source repository, look in `worktrees/%s` inside the directory that `git rev-parse --git-common-dir` prints. %s Run `%s` on the computer that runs Mjolnir to identify the repository.",
			core.SSHHostName(ssh.Destination), registration, cleanup, trace)
	}
	return l10n.Msg("Git kept the deleted worktree's registration. It can hold unpushed commits or stashes. In the source repository, look in `worktrees/%s` inside the directory that `git rev-parse --git-common-dir` prints. %s Run `%s` on the computer that runs Mjolnir to identify the repository.",
		registration, cleanup, trace)
}

// unregisterMissingWorktree makes the branch of a worktree whose directory is
// gone available again. Git keeps such a worktree registered and refuses to
// check its branch out anywhere else.
//
// The repositories of the worktree's submodules are inside its registration and
// can hold the only copy of a commit or stash, so the user decides about them.
// The commit the worktree was on is kept under a recovery ref. Commits that only
// its reflog names are not, as with `git worktree prune`.
//
// A refusal names the SSH host but no path; `mj trace` on the daemon's
// computer shows the session's log lines, which carry the paths.
func unregisterMissingWorktree(executor core.CommandExecutor, sessionID string, worktree *core.ManagedWorktree) error {
	exists, err := targets.PathEntryExistsOnManagedTarget(executor, worktree.Target, worktree.WorktreeRoot)
	if err != nil {
		return err
	}
	if exists {
		// The checkout is back. Git refuses to replace it and says so.
		return nil
	}
	recoveryRefs, err := managedWorktreeRecoveryRefs(worktree)
	if err != nil {
		return err
	}
	removal, err := removeMissingLinkedWorktreeAdmin(executor, worktree, recoveryRefs)
	if err != nil {
		return err
	}
	if removal.adminDir == "" {
		return nil
	}
	// Every managed worktree is at this path in its repository. Unlike the full
	// path, it needs no quoting, which differs between shells. The name alone can
	// also match another worktree.
	targetOS := managedTargetOS(worktree.Target)
	name, ok := core.ProjectFileNameForSSH(targetOS, worktree.WorktreeRoot)
	if !ok {
		return errors.New("checkout has no name")
	}
	relative := ".mj/worktrees/" + name
	// Unlocking or removing the registration lets the same request succeed, so
	// neither refusal is final. Their words reach every client, so they name
	// the SSH host but no login or path; the daemon log has those.
	trace := core.MjCommand("trace --session " + sessionID)
	ssh := targets.ManagedTargetSSH(worktree.Target)
	place := "on this computer"
	if ssh != nil {
		place = "on " + ssh.Destination
	}
	if removal.locked {
		cause := fmt.Errorf("locked registration of missing worktree %s in repository %s %s", worktree.WorktreeRoot, worktree.SourceRepository, place)
		if ssh != nil {
			return core.RefusalPreconditionf("This session's worktree is missing, but Git still has it locked. On %s, in the repository the worktree was created from, run `git worktree unlock %s`. Run `%s` on the computer that runs Mjolnir to see which repository that is.",
				core.SSHHostName(ssh.Destination), relative, trace).Wrap(cause)
		}
		return core.RefusalPreconditionf("This session's worktree is missing, but Git still has it locked. In the repository the worktree was created from, run `git worktree unlock %s`. Run `%s` on the computer that runs Mjolnir to see which repository that is.",
			relative, trace).Wrap(cause)
	}
	// Git names the registration, which need not match the worktree's name.
	registration, ok := core.ProjectFileNameForSSH(targetOS, removal.adminDir)
	if !ok {
		return fmt.Errorf("submodule repositories of missing worktree %s have no registration name: %s", worktree.WorktreeRoot, removal.adminDir)
	}
	cause := fmt.Errorf("submodule repositories of missing worktree %s in repository %s %s: %s", worktree.WorktreeRoot, worktree.SourceRepository, place, core.Join(removal.adminDir, "modules"))
	if ssh != nil {
		return core.RefusalPreconditionf("This session's worktree was deleted, but the Git repositories of its submodules are still in its Git registration and can hold unpushed commits or stashes. On %s, in the repository the worktree was created from, they are in `worktrees/%s/modules` inside the directory that `git rev-parse --git-common-dir` prints. To open one, run Git there with `--git-dir=<repository> --work-tree=.`. When you no longer need them, run `git worktree remove %s` in that repository. Run `%s` on the computer that runs Mjolnir to see which repository that is.",
			core.SSHHostName(ssh.Destination), registration, relative, trace).Wrap(cause)
	}
	return core.RefusalPreconditionf("This session's worktree was deleted, but the Git repositories of its submodules are still in its Git registration and can hold unpushed commits or stashes. In the repository the worktree was created from, they are in `worktrees/%s/modules` inside the directory that `git rev-parse --git-common-dir` prints. To open one, run Git with `--git-dir=<repository> --work-tree=.`. When you no longer need them, run `git worktree remove %s` in that repository. Run `%s` on the computer that runs Mjolnir to see which repository that is.",
		registration, relative, trace).Wrap(cause)
}

// Canonicalize as much of `path` as exists on disk so missing checkouts under
// symlinked parents (such as `/var` vs `/private/var`) compare equal.
func canonicalizeMissingPath(path string) string {
	existing := path
	var suffix []string
	for {
		if _, err := os.Stat(existing); err == nil {
			break
		}
		name, ok := core.HostPathFileName(existing)
		if !ok {
			break
		}
		suffix = append(suffix, name)
		parent, ok := core.HostPathParent(existing)
		if !ok {
			break
		}
		existing = parent
	}
	resolved := existing
	if canonical, err := core.Canonicalize(existing); err == nil {
		resolved = canonical
	}
	for i := len(suffix) - 1; i >= 0; i-- {
		resolved = core.Join(resolved, suffix[i])
	}
	return resolved
}

// missingWorktreeRemoval says why a missing worktree's registration is still
// there. It is empty when nothing is registered anymore.
type missingWorktreeRemoval struct {
	adminDir string
	// An unlocked registration is kept only when it holds submodules.
	locked bool
}

// Locate the registration by the checkout its gitdir points to. Git can
// suffix the registration name when several worktrees have the same name.
func localMissingWorktreeAdmin(executor core.CommandExecutor, worktree *core.ManagedWorktree) (string, error) {
	commonRaw, err := managedGitStdout(
		executor,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"rev-parse", "--git-common-dir"},
		"locate managed worktree git common directory",
	)
	if err != nil {
		return "", err
	}
	commonDir := commonRaw
	if !filepath.IsAbs(commonRaw) {
		commonDir = core.Join(worktree.SourceRepository, commonRaw)
	}
	worktreesDir := core.Join(commonDir, "worktrees")
	if info, err := os.Stat(worktreesDir); err != nil || !info.IsDir() {
		return "", nil
	}
	targetRoot := canonicalizeMissingPath(worktree.WorktreeRoot)
	entries, err := os.ReadDir(worktreesDir)
	if err != nil {
		return "", fmt.Errorf("read worktrees directory %s: %w", worktreesDir, err)
	}
	for _, entry := range entries {
		adminDir := filepath.Join(worktreesDir, entry.Name())
		if info, err := os.Stat(adminDir); err != nil || !info.IsDir() {
			continue
		}
		content, err := os.ReadFile(filepath.Join(adminDir, "gitdir"))
		if err != nil || !utf8.Valid(content) {
			continue
		}
		trimmed := strings.TrimSpace(string(content))
		if trimmed == "" {
			continue
		}
		resolvedGitdir := trimmed
		if !filepath.IsAbs(trimmed) {
			resolvedGitdir = core.Join(adminDir, trimmed)
		}
		checkoutRoot, ok := core.HostPathParent(resolvedGitdir)
		if !ok {
			continue
		}
		if !core.HostPathEqual(canonicalizeMissingPath(checkoutRoot), targetRoot) {
			continue
		}
		return adminDir, nil
	}
	return "", nil
}

func missingWorktreeHoldsBranch(executor core.CommandExecutor, worktree *core.ManagedWorktree, ref string) (bool, error) {
	var admin string
	if _, local := worktree.Target.(core.ManagedWorktreeTargetLocal); local {
		dir, err := localMissingWorktreeAdmin(executor, worktree)
		if err != nil || dir == "" {
			return false, err
		}
		admin = filepath.Base(dir)
	} else {
		command := targets.ManagedTargetCommand(core.SshTrafficClassControl, worktree.Target, "sh",
			[]string{"-c", findMissingLinkedWorktreeAdminScript + `printf '%s' "${admin##*/}"`, "--", worktree.SourceRepository, worktree.WorktreeRoot},
		).WithPurpose("find missing managed worktree registration")
		output, err := targets.ExecuteChecked(executor, command)
		if err != nil || len(output.Stdout) == 0 {
			return false, err
		}
		admin = string(output.Stdout)
	}
	head := managedGitCommand(core.SshTrafficClassControl, worktree.Target, worktree.SourceRepository,
		[]string{"symbolic-ref", "--quiet", "worktrees/" + admin + "/HEAD"}, "check missing managed worktree branch")
	output, err := executor.Execute(&head)
	if err != nil || output.Status == 1 {
		return false, err
	}
	branch, err := commandStdout(output, head.Purpose)
	return branch == ref, err
}

// Remove only the single `<common_dir>/worktrees/<name>` admin directory whose
// `gitdir` points at `worktree.worktree_root/.git`, without running
// repository-wide `git worktree prune`. Keeps a locked registration untouched
// and reports it. With recoveryRefs, also does so for one that holds submodule
// repositories, and keeps the worktree's HEAD commit under that ref prefix.
func removeMissingLinkedWorktreeAdmin(executor core.CommandExecutor, worktree *core.ManagedWorktree, recoveryRefs string) (missingWorktreeRemoval, error) {
	if _, local := worktree.Target.(core.ManagedWorktreeTargetLocal); local {
		adminDir, err := localMissingWorktreeAdmin(executor, worktree)
		if err != nil || adminDir == "" {
			return missingWorktreeRemoval{}, err
		}
		if _, err := os.Stat(filepath.Join(adminDir, "locked")); err == nil {
			return missingWorktreeRemoval{adminDir: adminDir, locked: true}, nil
		}
		if recoveryRefs != "" {
			// First, because the user can remove a registration that is refused.
			if err := keepMissingWorktreeHead(executor, worktree, filepath.Base(adminDir), recoveryRefs); err != nil {
				return missingWorktreeRemoval{}, err
			}
			submodules := filepath.Join(adminDir, "modules")
			if _, err := os.Lstat(submodules); err == nil {
				return missingWorktreeRemoval{adminDir: adminDir}, nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return missingWorktreeRemoval{}, err
			}
		}
		if err := core.RemoveDirAllChecked(adminDir); err != nil {
			return missingWorktreeRemoval{}, fmt.Errorf("remove managed worktree admin directory %s: %w", adminDir, err)
		}
		return missingWorktreeRemoval{}, nil
	}
	command := targets.ManagedTargetCommand(
		core.SshTrafficClassControl,
		worktree.Target,
		"sh",
		[]string{"-c", removeMissingLinkedWorktreeAdminScript, "--", worktree.SourceRepository, worktree.WorktreeRoot, recoveryRefs},
	).WithPurpose("remove missing managed worktree registration")
	output, err := targets.ExecuteChecked(executor, command)
	if err != nil {
		return missingWorktreeRemoval{}, err
	}
	if reason, admin, ok := strings.Cut(lossyText(output.Stdout), "\n"); ok && (reason == "LOCKED" || reason == "SUBMODULES") {
		return missingWorktreeRemoval{adminDir: strings.TrimSuffix(admin, "\n"), locked: reason == "LOCKED"}, nil
	}
	return missingWorktreeRemoval{}, nil
}

// keepMissingWorktreeHead keeps the commit that the local worktree registered as
// name was on. The ref is read through the repository because Git refuses to
// open a registration that an interrupted removal left incomplete.
func keepMissingWorktreeHead(executor core.CommandExecutor, worktree *core.ManagedWorktree, name, recoveryRefs string) error {
	read := managedGitCommand(core.SshTrafficClassControl, worktree.Target, worktree.SourceRepository,
		[]string{"rev-parse", "--verify", "--quiet", "worktrees/" + name + "/HEAD^{commit}"},
		"read the HEAD of the missing managed worktree")
	output, err := executor.Execute(&read)
	if err != nil {
		return err
	}
	if output.Status == 1 {
		return nil // no commit yet
	}
	head, err := commandStdout(output, read.Purpose)
	if err != nil {
		return err
	}
	keep := managedGitCommand(core.SshTrafficClassControl, worktree.Target, worktree.SourceRepository,
		[]string{"update-ref", recoveryRefs + head, head}, "keep the HEAD of the missing managed worktree")
	_, err = targets.ExecuteChecked(executor, keep)
	return err
}

const findMissingLinkedWorktreeAdminScript = `set -eu
src="$1"
target="$2"
common=$(git -C "$src" rev-parse --git-common-dir)
case "$common" in
  /*) ;;
  *) common="$src/$common" ;;
esac
wt_dir="$common/worktrees"
[ -d "$wt_dir" ] || exit 0
norm_path() {
  p="$1"
  suffix=""
  while [ -n "$p" ] && [ "$p" != "/" ] && [ ! -d "$p" ]; do
    base=$(basename "$p")
    suffix="/$base$suffix"
    p=$(dirname "$p")
  done
  if [ -d "$p" ]; then
    p=$(cd "$p" 2>/dev/null && pwd -P) || p="$p"
  fi
  case "$p" in
    /) printf '%s' "${suffix:-/}" ;;
    *) printf '%s%s' "$p" "$suffix" ;;
  esac
}
norm_target=$(norm_path "$target")
admin=
for candidate in "$wt_dir"/*; do
  [ -d "$candidate" ] && [ -f "$candidate/gitdir" ] || continue
  IFS= read -r gd < "$candidate/gitdir" || [ -n "$gd" ] || continue
  [ -n "$gd" ] || continue
  case "$gd" in
    /*) ;;
    *) gd="$candidate/$gd" ;;
  esac
  parent=$(dirname "$gd")
  [ "$(norm_path "$parent")" = "$norm_target" ] || continue
  admin=$candidate
  break
done
[ -n "$admin" ] || exit 0
`

const removeMissingLinkedWorktreeAdminScript = findMissingLinkedWorktreeAdminScript + `recovery_refs="$3"
if [ -e "$admin/locked" ]; then
  printf 'LOCKED\n%s\n' "$admin"
  exit 0
fi
if [ -n "$recovery_refs" ]; then
  # Status 1: no commit yet.
  head=$(git -C "$src" rev-parse --verify --quiet "worktrees/$(basename "$admin")/HEAD^{commit}") || [ $? -eq 1 ]
  [ -z "$head" ] || git -C "$src" update-ref "$recovery_refs$head" "$head"
  if [ -e "$admin/modules" ] || [ -L "$admin/modules" ]; then
    printf 'SUBMODULES\n%s\n' "$admin"
    exit 0
  fi
fi
rm -rf -- "$admin"
exit 0
`

// Whether the session branch is contained in a branch that is not a Mjolnir
// session branch, so deleting it loses no commits. The second result is false
// when the source repository is gone and there is nothing to answer about
// (Rust's `Ok(None)`).
//
// This is git's own meaning of "merged": the branch tip is an ancestor of
// another ref. A squash merge or a rebase rewrites the commits, so it does
// not count and the branch is kept.
func managedBranchIsMerged(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, bool, error) {
	exists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.SourceRepository)
	if err != nil {
		return false, false, err
	}
	if !exists {
		return false, false, nil
	}
	branchRef := "refs/heads/" + worktree.Branch
	refs, err := managedGitStdout(
		executor,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"for-each-ref", "--contains", branchRef, "--format=%(refname)", "refs/heads", "refs/remotes"},
		"list the branches containing a managed worktree branch",
	)
	if err != nil {
		return false, false, err
	}
	for _, reference := range rustLines(refs) {
		if containingRefIsNotASession(reference) {
			return true, true, nil
		}
	}
	return false, true, nil
}

func managedWorktreeBranchExists(executor core.CommandExecutor, worktree *core.ManagedWorktree) (bool, error) {
	branchRef := "refs/heads/" + worktree.Branch
	command := managedGitCommand(
		core.SshTrafficClassControl,
		worktree.Target,
		worktree.SourceRepository,
		[]string{"show-ref", "--verify", "--quiet", branchRef},
		"check managed worktree branch",
	)
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("check managed worktree branch failed with status %d: %s", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
}

// A ref that proves the session branch's commits live somewhere else: any
// branch outside `refs/heads/mj/`, including a remote-tracking branch, since
// work merged upstream and fetched is merged. A remote's symbolic `HEAD` is
// not a branch of its own and never counts.
func containingRefIsNotASession(reference string) bool {
	reference = strings.TrimSpace(reference)
	remoteHead := strings.HasPrefix(reference, "refs/remotes/") && strings.HasSuffix(reference, "/HEAD")
	return reference != "" && !strings.HasPrefix(reference, "refs/heads/mj/") && !remoteHead
}

// Remove a managed worktree's checkout, and its branch only when the caller
// asks for that. The branch can hold work the user still wants, so deleting
// it is always an explicit decision; see [`BranchDisposition`].
//
// `.mj` and its `clones` and `worktrees` directories stay even when empty:
// other sessions, workers and Mjolnir instances share them, and one can be
// about to create a checkout there.
func cleanupManagedWorktree(authority *checkoutRemoval, executor core.CommandExecutor, worktree *core.ManagedWorktree, branch BranchDisposition) error {
	if err := authority.Covers(worktree); err != nil {
		return err
	}
	present, err := removeManagedWorktreeCheckout(executor, worktree)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	return cleanupManagedWorktreeBranch(executor, worktree, branch)
}

// Retained branch metadata is independent of a reclaimed checkout path.
// Git refuses deleting a branch which a replacement checkout has in use.
func cleanupManagedWorktreeBranch(executor core.CommandExecutor, worktree *core.ManagedWorktree, branch BranchDisposition) error {
	if worktree.Kind == core.ManagedCheckoutKindClone || branch == BranchDispositionKeep {
		return nil
	}
	sourceExists, err := targets.PathExistsOnManagedTarget(executor, worktree.Target, worktree.SourceRepository)
	if err != nil {
		return err
	}
	if !sourceExists {
		return nil
	}
	present, err := managedWorktreeBranchExists(executor, worktree)
	if err != nil {
		return err
	}
	var deleteBranch bool
	switch branch {
	case BranchDispositionDelete:
		deleteBranch = present
	case BranchDispositionDeleteIfMerged:
		if present {
			merged, known, err := managedBranchIsMerged(executor, worktree)
			if err != nil {
				return err
			}
			deleteBranch = known && merged
			reason := "its repository is gone"
			switch {
			case known && merged:
				reason = "another branch already contains its commits"
			case known:
				reason = "it holds commits no other branch contains"
			}
			slog.Info("archiving decided what to do with a session branch",
				"branch", worktree.Branch, "delete", deleteBranch, "reason", reason)
		}
	case BranchDispositionKeep:
	}
	if deleteBranch {
		// Git refuses while a worktree it has registered is on the branch. That
		// includes a deleted one whose registration was kept because it is
		// locked or holds submodule repositories (#2733).
		used, err := managedWorktreeBranchIsCheckedOut(executor, worktree, false)
		if err != nil {
			return err
		}
		if used {
			slog.Info("keeping a session branch that a registered worktree is on", "branch", worktree.Branch)
			return nil
		}
		command := managedGitCommand(
			core.SshTrafficClassControl,
			worktree.Target,
			worktree.SourceRepository,
			[]string{"branch", "-D", "--", worktree.Branch},
			"delete managed raw-session branch",
		)
		if _, err := targets.ExecuteChecked(executor, command); err != nil {
			return err
		}
	}
	return nil
}
