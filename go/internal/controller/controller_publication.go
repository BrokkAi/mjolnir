// Publication evidence for all recovery copies of a stopped clone.

package controller

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// rustLines is Rust's `str::lines`: split on `\n`, a trailing `\r` dropped
// from each line, and no empty line after a final `\n`.
func rustLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// CloneNeedsPublicationCheck selects work from the in-memory snapshot.
// All verification and Git access happen after the batch has been chosen.
func CloneNeedsPublicationCheck(session *core.SessionRecord, checkout core.Checkout) (*core.ManagedWorktree, bool) {
	managed, ok := checkout.(core.CheckoutManagedWorktree)
	if !ok || managed.Worktree == nil || managed.Worktree.Kind != core.ManagedCheckoutKindClone ||
		session.State != core.SessionStateStopped || !session.HasRecoveryCopy() || session.RecoverySHA256() == "" {
		return nil, false
	}
	if p := session.CurrentPublication(); p != nil && (p.State == core.PublicationStatePublished || p.Dirty || p.Stashed) {
		return nil, false
	}
	return managed.Worktree, true
}

// AssessClonePublication records inconclusive checks too, so a broken
// recovery copy cannot monopolize the oldest-first retry queue.
func AssessClonePublication(session *core.SessionRecord, checkout *core.ManagedWorktree, config *core.Config) (core.PublicationAssessment, error) {
	mirror, err := store.LoadPublishedGeneration(session.ID)
	if err != nil {
		return core.PublicationAssessment{}, err
	}
	result := core.PublicationAssessment{
		RecoverySHA256: session.RecoverySHA256(),
		CheckedAt:      core.FormatChronoRFC3339(time.Now()),
		State:          core.PublicationStateUnknown,
		SavedCommits:   []string{},
		Destinations:   []string{},
	}
	var reason string
	switch {
	case result.RecoverySHA256 == "" || mirror.RecoverySHA256(session.Checkpoint) != result.RecoverySHA256:
		reason = "recovery copies changed before publication check"
	case mirror != nil && !mirror.IsSealed:
		reason = "live mirror was not sealed at suspension"
	default:
		copies, failures := verifiedRecoveryCopies(session, config, restoreScopeFullRestore, mirror, true)
		switch {
		case len(failures) != 0:
			reason = strings.Join(failures, "; ")
		case len(copies) == 0:
			reason = "no verified recovery copy"
		default:
			if err := checkClonePublication(session.ID, checkout, copies, &result); err != nil {
				reason = err.Error()
			} else if result.Dirty || result.Stashed {
				result.State = core.PublicationStateUnpublished
				reason = "checkpoint contains uncommitted files or a stash"
			} else {
				result.State = core.PublicationStatePublished
				reason = "all saved Git work is published"
			}
		}
	}
	result.Reason = &reason
	return result, nil
}

// Each copy contributes the work the remote must preserve. Two snapshots
// can contain different tags with the same name, so keep their refs separate.
type publicationEvidence struct {
	origin         string
	pushURLs       []string
	heads          []string
	refs           map[string]string
	dirty, stashed bool
}

func cloneEvidence(id string, copy restoreCandidate) (publicationEvidence, error) {
	if len(copy.missing) != 0 {
		return publicationEvidence{}, errors.New("recovery copy is missing repositories")
	}
	if copy.archive != nil {
		manifest := &copy.archive.Manifest
		if len(manifest.Repositories) != 1 {
			return publicationEvidence{}, errors.New("clone checkpoint does not contain exactly one repository")
		}
		repo := &manifest.Repositories[0]
		meta := &repo.Metadata
		if meta.PlainDirectory || meta.ReviewRefsMetadataOnly {
			return publicationEvidence{}, errors.New("checkpoint did not capture the clone")
		}
		if meta.OriginDelta != nil {
			return snapshotEvidence(meta.OriginDelta)
		}
		e := publicationEvidence{
			origin: meta.Origin, pushURLs: meta.PushURLs,
			heads: []string{meta.HeadCommit}, refs: meta.WorkRefs(),
			dirty: checkpointHasFileChanges(manifest, repo), stashed: len(meta.StashStack) != 0,
		}
		for _, tree := range repo.LinkedWorktrees {
			e.heads = append(e.heads, tree.Metadata.HeadCommit)
		}
		return e, nil
	}
	manifest := copy.mirror.Manifest()
	_, captured := manifest.Git.(core.GitCaptureCaptured)
	if !captured || manifest.HistoryOnly || len(manifest.RetainedCheckouts) != 0 {
		return publicationEvidence{}, errors.New("mirror lacks a complete Git capture")
	}
	primary := HostCheckoutRepository
	if manifest.PrimaryRepository != nil {
		primary = *manifest.PrimaryRepository
	}
	parts, err := mirrorGitParts(manifest, primary)
	if err != nil {
		return publicationEvidence{}, err
	}
	part := parts[primary]
	if len(parts) != 1 || part == nil || part.metadata == nil || part.checkout == nil {
		return publicationEvidence{}, errors.New("mirror does not contain exactly one complete clone")
	}
	metadata, err := readMirrorGitMetadata(core.CurrentDataLayout().SessionMirrorBuildDir(id, ""), part.metadata)
	if err != nil {
		return publicationEvidence{}, err
	}
	return snapshotEvidence(metadata)
}

func snapshotEvidence(m *core.WorkspaceSnapshotMetadata) (publicationEvidence, error) {
	e := publicationEvidence{refs: m.Refs, stashed: len(m.Stash) != 0}
	if m.OriginURL != nil {
		e.origin = *m.OriginURL
	}
	// Capture records staged gitlink changes in HasUncommittedState.
	// An initialized submodule can also have moved off the indexed pin.
	add := func(head core.SnapshotHead, dirty, skipped bool, modules []core.SnapshotSubmodule, links []core.SnapshotGitlink) error {
		if skipped {
			return errors.New("checkpoint skipped working state")
		}
		e.heads = append(e.heads, head.Commit)
		e.dirty = e.dirty || dirty
		for _, module := range modules {
			idx := slices.IndexFunc(links, func(link core.SnapshotGitlink) bool { return link.Path == module.Path })
			if idx < 0 || !core.IsObjectID(module.Commit) {
				return errors.New("cannot verify saved submodule pin")
			}
			e.dirty = e.dirty || links[idx].Commit != module.Commit
		}
		return nil
	}
	if err := add(m.Head, m.HasUncommittedState || m.WorkingState != nil, m.WorkingStateSkipped, m.InitializedSubmodules, m.IndexGitlinks); err != nil {
		return publicationEvidence{}, err
	}
	for _, tree := range m.Worktrees {
		if err := add(tree.Head, tree.HasUncommittedState || tree.WorkingState != nil, tree.WorkingStateSkipped, tree.InitializedSubmodules, tree.IndexGitlinks); err != nil {
			return publicationEvidence{}, err
		}
	}
	return e, nil
}

func checkClonePublication(id string, checkout *core.ManagedWorktree, copies []restoreCandidate, result *core.PublicationAssessment) error {
	var evidence []publicationEvidence
	commits := map[string]struct{}{}
	destinations := map[string]struct{}{}
	for _, candidate := range copies {
		e, err := cloneEvidence(id, candidate)
		if err != nil {
			return err
		}
		evidence = append(evidence, e)
		result.Dirty = result.Dirty || e.dirty
		result.Stashed = result.Stashed || e.stashed
		for _, head := range e.heads {
			commits[head] = struct{}{}
		}
		for name, oid := range e.refs {
			if !strings.HasPrefix(name, core.MjolnirRefNamespace) {
				commits[oid] = struct{}{}
			}
		}
		for _, url := range e.pushURLs {
			destinations[url] = struct{}{}
		}
		if len(e.pushURLs) == 0 && e.origin != "" {
			destinations[e.origin] = struct{}{}
		}
	}
	result.SavedCommits = slices.Sorted(maps.Keys(commits))
	result.Destinations = slices.Sorted(maps.Keys(destinations))
	if result.Dirty || result.Stashed {
		return nil
	}
	// A managed clone has one configured origin. All copies must agree
	// with it before one advertisement can prove their combined contents.
	origin := evidence[0].origin
	if origin == "" || len(destinations) != 1 || result.Destinations[0] != origin ||
		slices.ContainsFunc(evidence, func(e publicationEvidence) bool { return e.origin != origin }) {
		return errors.New("push destination cannot be verified from the source remote")
	}
	for _, oid := range result.SavedCommits {
		if !core.IsObjectID(oid) {
			return errors.New("invalid Git object ID in recovery copy")
		}
	}
	executor := core.CancellableProcessExecutorWithTimeout(15 * time.Second)
	refs, err := advertisedPublicationRefs(executor, checkout, origin)
	if err != nil {
		return err
	}
	heads := map[string]struct{}{}
	for name, oid := range refs {
		if strings.HasPrefix(name, "refs/heads/") {
			heads[oid] = struct{}{}
		}
	}
	wanted := map[string]struct{}{}
	for _, e := range evidence {
		for _, oid := range e.heads {
			wanted[oid] = struct{}{}
		}
		for _, name := range slices.Sorted(maps.Keys(e.refs)) {
			oid := e.refs[name]
			switch {
			case strings.HasPrefix(name, core.MjolnirRefNamespace):
			case strings.HasPrefix(name, "refs/heads/"):
				wanted[oid] = struct{}{}
			case refs[name] != oid:
				return fmt.Errorf("saved ref %s does not match the remote", name)
			}
		}
	}
	for tip := range heads {
		delete(wanted, tip)
	}
	if len(wanted) == 0 {
		return nil
	}
	if len(heads) == 0 {
		return errors.New("source advertises no branch tips")
	}
	return verifyPublishedCommits(executor, checkout, wanted, heads)
}

func verifyPublishedCommits(executor core.CommandExecutor, checkout *core.ManagedWorktree, wanted, heads map[string]struct{}) error {
	// One walk asks if any saved history lies outside the union of the
	// advertised heads. Missing objects leave the proof inconclusive.
	args := []string{"-C", checkout.SourceRepository, "--no-lazy-fetch", "--no-replace-objects", "rev-list", "--max-count=1"}
	for _, oid := range slices.Sorted(maps.Keys(wanted)) {
		args = append(args, oid+"^{commit}")
	}
	args = append(args, "--not")
	args = append(args, slices.Sorted(maps.Keys(heads))...)
	args = append(args, "--")
	// --no-replace-objects doesn't turn off .git/info/grafts. Disable
	// grafts on the machine doing the walk so only real parents count.
	cmd := core.NewCommandSpec("git", args).WithPurpose("verify saved commits against remote branch tips")
	cmd.Env["GIT_GRAFT_FILE"] = os.DevNull
	if ssh := targets.ManagedTargetSSH(checkout.Target); ssh != nil {
		executor = workerstaging.ProjectGitExecutor(executor, ssh)
		cmd.Env["GIT_GRAFT_FILE"] = "/dev/null"
		if ssh.Os == core.SshHostOsWindows {
			cmd.Env["GIT_GRAFT_FILE"] = "NUL"
		}
	}
	output, err := executor.Execute(&cmd)
	if err != nil {
		return err
	}
	unpublished, err := commandStdout(output, cmd.Purpose)
	if err != nil {
		return err
	}
	if unpublished != "" {
		return errors.New("saved commits are not confirmed on the remote")
	}
	return nil
}

func advertisedPublicationRefs(executor core.CommandExecutor, checkout *core.ManagedWorktree, origin string) (map[string]string, error) {
	source := checkout.SourceRepository
	url, err := managedGitStdout(executor, checkout.Target, source, []string{"remote", "get-url", "--all", "origin"}, "verify source remote identity")
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(url, "\r\n") {
		return nil, errors.New("source origin has multiple URLs")
	}
	currentURL, err := checkpoint.RedactOriginCredentials(url)
	if err != nil {
		return nil, err
	}
	if currentURL != origin {
		return nil, errors.New("source origin changed since checkpoint")
	}
	cmd := managedNetworkGitCommand(core.SshTrafficClassControl, checkout.Target, source,
		[]string{"ls-remote", "--refs", "origin", "refs/heads/*", "refs/tags/*", "refs/notes/*"}, "refresh published Git refs")
	remote, err := executor.Execute(&cmd)
	if err != nil {
		return nil, err
	}
	if remote.Status != 0 || !utf8.Valid(remote.Stdout) {
		return nil, errors.New("could not read published Git refs")
	}
	refs := map[string]string{}
	for _, line := range rustLines(string(remote.Stdout)) {
		oid, name, found := strings.Cut(line, "\t")
		if !found || !core.IsObjectID(oid) {
			return nil, errors.New("invalid remote Git ref")
		}
		refs[name] = oid
	}
	return refs, nil
}

func checkpointHasFileChanges(manifest *core.ArchiveManifest, repository *core.RepositoryManifest) bool {
	// An unfinished merge, rebase or other operation exists only in the
	// archive, even when both patches are empty.
	if repository.Metadata.GitOperation != nil {
		return true
	}
	// A linked worktree's detached HEAD and dirty files exist only in the
	// archive as well, and so does an operation it was in the middle of.
	for i := range repository.LinkedWorktrees {
		worktree := &repository.LinkedWorktrees[i]
		if worktree.Metadata.Branch == nil || worktree.Metadata.GitOperation != nil {
			return true
		}
		for _, payload := range manifest.Payloads {
			if (payload.Path == worktree.UntrackedTarPath && payload.Size > 1024) ||
				((payload.Path == worktree.StagedPatchPath || payload.Path == worktree.UnstagedPatchPath) && payload.Size > 0) {
				return true
			}
		}
	}
	for _, payload := range manifest.Payloads {
		if payload.Path == repository.UntrackedTarPath {
			// An empty tar contains two zero blocks.
			if payload.Size > 1024 {
				return true
			}
		} else if (payload.Path == repository.StagedPatchPath || payload.Path == repository.UnstagedPatchPath) && payload.Size > 0 {
			return true
		}
	}
	return false
}
