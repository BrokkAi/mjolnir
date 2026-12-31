// Publication evidence for all recovery copies of a stopped clone.

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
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

// NeedsPublicationCheck uses only the loaded snapshot. A pass may also run
// on daemon startup, so space retries by the persisted check time.
func NeedsPublicationCheck(session *core.SessionRecord, checkout core.Checkout, now time.Time) bool {
	if session.State != core.SessionStateStopped || !core.RequiresPublication(checkout) ||
		!session.HasRecoveryCopy() || session.RecoverySHA256() == "" {
		return false
	}
	p := session.CurrentPublication()
	if p == nil {
		return true
	}
	if p.State == core.PublicationStatePublished || p.Dirty || p.Stashed {
		return false
	}
	last, ok := core.ParseChronoRFC3339(p.CheckedAt)
	return !ok || last.After(now) || now.Sub(last) >= 24*time.Hour
}

// AssessPublication dates inconclusive checks too. Only failures reading
// the store itself should interrupt the archive pass.
func AssessPublication(ctx context.Context, session *core.SessionRecord, checkout core.Checkout, config *core.Config) (core.PublicationAssessment, error) {
	mirror, err := store.LoadPublishedGeneration(session.ID)
	if err != nil {
		return core.PublicationAssessment{}, err
	}
	result := core.PublicationAssessment{
		RecoverySHA256: session.PublicationSHA256(),
		CheckedAt:      core.FormatChronoRFC3339(time.Now()),
		State:          core.PublicationStateUnknown,
		SavedCommits:   []string{},
		Destinations:   []string{},
	}
	var reason string
	switch {
	case !core.RequiresPublication(checkout) || result.RecoverySHA256 == "" || mirror.RecoverySHA256(session.Checkpoint) != session.RecoverySHA256():
		reason = "recovery copies changed before publication check"
	case mirror != nil && !mirror.IsSealed:
		reason = "live mirror was not sealed at suspension"
	default:
		copies, failures := verifiedRecoveryCopies(context.Background(), session, config, restoreScopePublication, mirror, true)
		switch {
		case len(failures) != 0:
			reason = failures.text()
		case len(copies) == 0:
			reason = "no verified recovery copy"
		default:
			if err := checkPublicationCopies(ctx, session, checkout, copies, &result); err != nil {
				reason = err.Error()
			} else if result.Dirty || result.Stashed {
				result.State = core.PublicationStateUnpublished
				reason = "checkpoint contains uncommitted files or a stash"
			} else if result.SourceTags != nil {
				reason = "unconfirmed tags are preserved in the independent source repository"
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

func archiveEvidence(manifest *core.ArchiveManifest, repo *core.RepositoryManifest) (publicationEvidence, error) {
	meta := &repo.Metadata
	if meta.PlainDirectory || meta.ReviewRefsMetadataOnly {
		return publicationEvidence{}, errors.New("checkpoint did not capture the repository")
	}
	if meta.OriginDelta != nil {
		e, err := snapshotEvidence(meta.OriginDelta)
		e.pushURLs = meta.PushURLs
		return e, err
	}
	if repo.CommittedBundlePath == "" {
		return publicationEvidence{}, errors.New("checkpoint lacks committed history")
	}
	e := publicationEvidence{
		origin: meta.Origin, pushURLs: meta.PushURLs, refs: meta.WorkRefs(),
		dirty: checkpointHasFileChanges(manifest, repo), stashed: len(meta.StashStack) != 0,
	}
	if meta.HeadCommit != "" {
		e.heads = append(e.heads, meta.HeadCommit)
	}
	for _, tree := range repo.LinkedWorktrees {
		if tree.Metadata.HeadCommit != "" {
			e.heads = append(e.heads, tree.Metadata.HeadCommit)
		}
	}
	return e, nil
}

// One independent clone may use different synthetic IDs in the two
// formats. A workspace needs an exact ID match in every copy.
func recoveryEvidence(id string, bundle *core.ProjectBundle, copy restoreCandidate) (map[string]publicationEvidence, error) {
	if len(copy.missing) != 0 {
		return nil, errors.New("recovery copy is missing repositories")
	}
	entries := make(map[string]publicationEvidence)
	var primary string
	if copy.archive != nil {
		manifest := &copy.archive.Manifest
		primary = manifest.Bundle.PrimaryRepository
		for i := range manifest.Repositories {
			repo := &manifest.Repositories[i]
			if _, exists := entries[repo.Metadata.ID]; exists {
				return nil, errors.New("duplicate repository in checkpoint")
			}
			e, err := archiveEvidence(manifest, repo)
			if err != nil {
				return nil, err
			}
			entries[repo.Metadata.ID] = e
		}
	} else {
		manifest := copy.mirror.Manifest()
		_, captured := manifest.Git.(core.GitCaptureCaptured)
		if !captured || manifest.HistoryOnly || len(manifest.RetainedCheckouts) != 0 {
			return nil, errors.New("mirror lacks a complete Git capture")
		}
		primary = HostCheckoutRepository
		if manifest.PrimaryRepository != nil {
			primary = *manifest.PrimaryRepository
		} else if bundle != nil {
			primary = bundle.PrimaryRepo
		}
		parts, err := mirrorGitParts(manifest, primary)
		if err != nil {
			return nil, err
		}
		for _, name := range manifest.RepositoriesCovered {
			if parts[name] == nil {
				return nil, errors.New("missing repository in mirror")
			}
		}
		for name, part := range parts {
			if part.metadata == nil || part.checkout == nil {
				return nil, errors.New("incomplete Git metadata in mirror")
			}
			metadata, err := readMirrorGitMetadata(context.Background(), core.CurrentDataLayout().SessionMirrorBuildDir(id, ""), part.metadata)
			if err != nil {
				return nil, err
			}
			e, err := snapshotEvidence(metadata)
			if err != nil {
				return nil, err
			}
			entries[name] = e
		}
	}
	main, ok := entries[primary]
	if !ok {
		return nil, errors.New("recovery copy lacks the primary repository")
	}
	if bundle == nil {
		if len(entries) != 1 {
			return nil, errors.New("expected a single clone in recovery copy")
		}
		return map[string]publicationEvidence{HostCheckoutRepository: main}, nil
	}
	if primary != bundle.PrimaryRepo || len(entries) != len(bundle.Repositories) {
		return nil, errors.New("workspace repositories changed")
	}
	seen := make(map[string]bool)
	for _, repo := range bundle.Repositories {
		if seen[repo.ID] {
			return nil, errors.New("duplicate repository in accepted workspace")
		}
		seen[repo.ID] = true
		if _, ok := entries[repo.ID]; !ok {
			return nil, errors.New("missing workspace repository")
		}
	}
	return entries, nil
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
		if head.Commit != "" {
			e.heads = append(e.heads, head.Commit)
		}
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

func checkPublicationCopies(ctx context.Context, session *core.SessionRecord, checkout core.Checkout, copies []restoreCandidate, result *core.PublicationAssessment) error {
	clone := checkout.ManagedWorktree()
	var bundle *core.ProjectBundle
	if clone == nil {
		if session.Project == nil || len(session.Project.PlainDirectories) != 0 {
			return errors.New("workspace lacks a complete accepted Git project")
		}
		bundle = &session.Project.Bundle
	}
	groups := make(map[string][]publicationEvidence)
	commits := map[string]struct{}{}
	destinations := map[string]struct{}{}
	for _, candidate := range copies {
		entries, err := recoveryEvidence(session.ID, bundle, candidate)
		if err != nil {
			return err
		}
		for id, e := range entries {
			groups[id] = append(groups[id], e)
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
			urls := e.pushURLs
			if len(urls) == 0 && e.origin != "" {
				urls = []string{e.origin}
			}
			for _, url := range urls {
				if core.OriginContainsCredentials(url) {
					return errors.New("checkpoint contains credentials")
				}
				destinations[url] = struct{}{}
			}
		}
	}
	result.SavedCommits = slices.Sorted(maps.Keys(commits))
	result.Destinations = slices.Sorted(maps.Keys(destinations))
	if result.Dirty || result.Stashed {
		return nil
	}
	for _, oid := range result.SavedCommits {
		if !core.IsObjectID(oid) {
			return errors.New("invalid Git object ID in recovery copy")
		}
	}
	executor := core.CancellableProcessExecutorWithTimeout(15 * time.Second).WithCancellation(ctx)
	if clone != nil {
		return checkClonePublication(executor, clone, groups[HostCheckoutRepository], result)
	}
	return checkWorkspacePublication(executor, session.Project, groups)
}

// Run the whole probe beside the source, keeping configuration and
// credentials off the SSH command line and out of the daemon.
func publicationProbeCommand(target core.ManagedWorktreeTarget, worker, repository, origin string, verifyOnly bool) core.CommandSpec {
	args := []string{"worker", "publication-refs", "--repository", repository}
	if verifyOnly {
		args = append(args, "--verify-only")
	} else if targets.ManagedTargetSSH(target) != nil {
		args = append(args, "--host-ssh")
	}
	return targets.ManagedTargetCommand(core.SshTrafficClassControl, target, worker, args).WithSensitiveStdin([]byte(origin + "\x00")).WithKeepStdinOpen().WithPurpose("refresh published Git refs")
}

func publicationWorker(executor core.CommandExecutor, target core.ManagedWorktreeTarget) (string, error) {
	if ssh := targets.ManagedTargetSSH(target); ssh != nil {
		platform, err := workerstaging.TargetPlatform(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}, executor)
		if err != nil {
			return "", err
		}
		return workerstaging.PublishHostWorker(executor, ssh, platform)
	}
	return workerstaging.WorkerBinaryFor(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}, executor)
}

func checkClonePublication(executor core.CommandExecutor, clone *core.ManagedWorktree, evidence []publicationEvidence, result *core.PublicationAssessment) error {
	if len(evidence) == 0 || core.OriginContainsCredentials(evidence[0].origin) {
		return errors.New("missing clean source origin")
	}
	origin := evidence[0].origin
	if err := checkDestinations(evidence, origin, false); err != nil {
		return err
	}
	// Staging can include a worker download. Reserve the deadline for Git.
	worker, err := func() (string, error) {
		staging := core.NewWithoutDeadline(executor)
		defer staging.End()
		return publicationWorker(staging, clone.Target)
	}()
	if err != nil {
		return err
	}
	refs, err := clonePublicationRefs(executor, publicationProbeCommand(clone.Target, worker, clone.SourceRepository, origin, false))
	if err != nil {
		return err
	}
	tags, err := verifyPublishedRefs(executor, evidence, refs, clone.Target, clone.SourceRepository)
	if err != nil || len(tags) == 0 {
		return err
	}
	proof := &core.SourceTagEvidence{Repository: clone.SourceRepository, Origin: origin, Tags: tags}
	if err := verifySourceTags(executor, clone, proof); err != nil {
		return err
	}
	result.SourceTags = proof
	return nil
}

func checkWorkspacePublication(executor core.CommandExecutor, project *core.ProjectBundleSnapshot, groups map[string][]publicationEvidence) error {
	// Repositories sharing an endpoint and a local checkout share its
	// advertisement. Each still has to prove its own refs and commits
	// against that endpoint.
	type endpoint struct{ checkout, url string }
	advertisements := make(map[endpoint]map[string]string)
	frozen, err := os.MkdirTemp("", "publication-config-")
	if err != nil {
		return err
	}
	defer core.RemoveAllLeftover(frozen, core.LeftoverScratch)
	for _, repo := range project.Bundle.Repositories {
		accepted := project.NetworkSources[repo.ID]
		evidence := groups[repo.ID]
		url := accepted.FetchURL
		if core.ValidateNetworkURL(url) != nil || core.OriginContainsCredentials(url) {
			return errors.New("workspace lacks an accepted network origin")
		}
		for _, push := range accepted.PushURLs {
			if !sameWorkspaceURL(push, url) {
				return errors.New("workspace push destination differs from fetch origin")
			}
		}
		if err := checkDestinations(evidence, url, true); err != nil {
			return err
		}
		var path string
		if repo.Local != nil {
			path = *repo.Local
		}
		source, err := core.ReadCheckoutSource(executor, path, url, frozen)
		if err != nil {
			return err
		}
		key := endpoint{source.Checkout, url}
		// The ancestry walk needs only the repository's objects, which a
		// bare repository that has no worktree configuration also holds.
		if _, err := os.Stat(path); err != nil {
			if home, ok := core.UserHome(); ok {
				path = filepath.Join(home, filepath.FromSlash(buildcache.MirrorRepoRelativePath(url)))
			}
		}
		refs, ok := advertisements[key]
		if !ok {
			refs, err = workspacePublicationRefs(executor, source, url)
			if err != nil {
				return err
			}
			advertisements[key] = refs
		}
		tags, err := verifyPublishedRefs(executor, evidence, refs, core.ManagedWorktreeTargetLocal{}, path)
		if err != nil {
			return err
		}
		if len(tags) != 0 {
			return errors.New("workspace tags do not match the remote")
		}
	}
	return nil
}

func sameWorkspaceURL(a, b string) bool {
	if a == b {
		return true
	}
	left := core.ParseGithubRemote(a, core.ShorthandRejected)
	right := core.ParseGithubRemote(b, core.ShorthandRejected)
	return left != nil && right != nil && left.IsDefaultEndpoint() && right.IsDefaultEndpoint() &&
		left.Spelling != core.GithubSpellingHTTP && right.Spelling != core.GithubSpellingHTTP &&
		strings.EqualFold(left.Owner, right.Owner) && strings.EqualFold(left.Repository, right.Repository)
}

func checkDestinations(evidence []publicationEvidence, origin string, workspace bool) error {
	matches := func(url string) bool {
		return origin != "" && (url == origin || workspace && sameWorkspaceURL(url, origin))
	}
	for _, e := range evidence {
		if !matches(e.origin) {
			return errors.New("source origin changed since checkpoint")
		}
		for _, url := range e.pushURLs {
			if !matches(url) {
				return errors.New("push destination cannot be verified from the source remote")
			}
		}
	}
	return nil
}

// verifyPublishedRefs returns only the tags that need an independent
// source copy. Never offer that exception until all commits are proven.
func verifyPublishedRefs(executor core.CommandExecutor, evidence []publicationEvidence, refs map[string]string, target core.ManagedWorktreeTarget, directory string) (map[string]string, error) {
	heads := map[string]struct{}{}
	for name, oid := range refs {
		if strings.HasPrefix(name, "refs/heads/") {
			heads[oid] = struct{}{}
		}
	}
	wanted := map[string]struct{}{}
	tags := map[string]string{}
	for _, e := range evidence {
		for _, oid := range e.heads {
			wanted[oid] = struct{}{}
		}
		for name, oid := range e.refs {
			switch {
			case strings.HasPrefix(name, core.MjolnirRefNamespace):
			case strings.HasPrefix(name, "refs/heads/"):
				wanted[oid] = struct{}{}
			case refs[name] == oid:
			case strings.HasPrefix(name, "refs/tags/"):
				if previous, ok := tags[name]; ok && previous != oid {
					return nil, errors.New("recovery copies disagree on a local tag")
				}
				tags[name] = oid
			default:
				return nil, fmt.Errorf("saved ref %s does not match the remote", name)
			}
		}
	}
	for tip := range heads {
		delete(wanted, tip)
	}
	if len(wanted) != 0 {
		if err := verifyPublishedCommits(executor, target, directory, wanted, heads); err != nil {
			return nil, err
		}
	}
	return tags, nil
}

func verifyPublishedCommits(executor core.CommandExecutor, target core.ManagedWorktreeTarget, directory string, wanted, heads map[string]struct{}) error {
	if directory == "" || len(heads) == 0 {
		return errors.New("no branch history available for publication check")
	}
	// A remote may advertise unrelated branches we never fetched. Use
	// only tips available here. Never filter the saved side of the walk.
	if ssh := targets.ManagedTargetSSH(target); ssh != nil {
		executor = workerstaging.ProjectGitExecutor(executor, ssh)
	}
	// Both options are needed to skip an absent tip on every supported Git.
	// Never add them to the walk below: it has to fail on an absent commit.
	query := storedObjectsGit(target, directory, []string{"rev-list", "--no-walk", "--ignore-missing", "--missing=allow-any", "--stdin"}, "find available remote tips")
	input := strings.Join(slices.Sorted(maps.Keys(heads)), "\n") + "\n"
	objects, err := executor.ExecuteWithStdin(&query, strings.NewReader(input))
	if err != nil {
		return err
	}
	lines, err := commandStdout(objects, query.Purpose)
	if err != nil {
		return err
	}
	var tips []string
	for _, oid := range rustLines(lines) {
		if _, advertised := heads[oid]; advertised {
			tips = append(tips, oid)
		}
	}
	if len(tips) == 0 {
		return errors.New("no advertised branch tip available locally")
	}
	// Thousands of tips can exceed the command-line limit, so they go on
	// standard input. Git before 2.42 refuses a `--not` line there. The saved
	// commits stay arguments: with nothing to walk, Git succeeds silently.
	args := []string{"rev-list", "--max-count=1", "--stdin"}
	for _, oid := range slices.Sorted(maps.Keys(wanted)) {
		args = append(args, oid+"^{commit}")
	}
	args = append(args, "--")
	cmd := storedObjectsGit(target, directory, args, "verify saved commits against remote branch tips")
	exclusions := "^" + strings.Join(tips, "\n^") + "\n"
	output, err := executor.ExecuteWithStdin(&cmd, strings.NewReader(exclusions))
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

func disableLazyFetch(env map[string]string) {
	// The --no-lazy-fetch option needs Git 2.45. Older maintenance releases
	// (2.39.4, 2.43.4, 2.44.1) read the variable, but 2.43.0 and 2.44.0
	// ignore it and start a fetch. Allowing no protocol makes that fetch fail.
	env["GIT_NO_LAZY_FETCH"] = "1"
	env["GIT_ALLOW_PROTOCOL"] = "none"
}

// storedObjectsGit builds a Git command that sees only the objects and the
// ancestry the repository really stores: no replacements, no grafts, and no
// downloads from a promisor remote. Its settings are environment variables,
// so an SSH target needs an executor that carries them to the host.
func storedObjectsGit(target core.ManagedWorktreeTarget, directory string, args []string, purpose string) core.CommandSpec {
	command := core.NewCommandSpec("git", append([]string{"-C", directory, "--no-replace-objects"}, args...)).WithPurpose(purpose)
	disableLazyFetch(command.Env)
	// --no-replace-objects doesn't turn off .git/info/grafts.
	command.Env["GIT_GRAFT_FILE"] = os.DevNull
	if ssh := targets.ManagedTargetSSH(target); ssh != nil {
		command.Env["GIT_GRAFT_FILE"] = "/dev/null"
		if ssh.Os == core.SshHostOsWindows {
			command.Env["GIT_GRAFT_FILE"] = "NUL"
		}
	}
	return command
}

// workspacePublicationRefs reads the refs of url, a repository's accepted
// source, as source reaches it: with the configuration of the repository's
// local checkout (#3131), which ReadCheckoutSource froze. The identity check
// and the advertisement read that one copy of the configuration and the same
// address (#3190), so an insteadOf rule cannot validate one URL while the
// refs come from another, and neither can an edit of the checkout's remotes
// between the two.
func workspacePublicationRefs(executor core.CommandExecutor, source core.CheckoutSource, url string) (map[string]string, error) {
	effective, err := source.EffectiveURL(executor, source.Address)
	if err != nil || !sameWorkspaceURL(effective, url) {
		return nil, errors.New("workspace remote identity could not be verified")
	}
	cmd, err := core.UnattendedRemoteGit(url, source.Git(core.PublicationRefArgs(source.Address)...), executor)
	if err != nil {
		return nil, err
	}
	cmd = cmd.WithPurpose("refresh workspace Git refs")
	return advertisedPublicationRefs(executor.Execute(&cmd))
}

func clonePublicationRefs(executor core.CommandExecutor, cmd core.CommandSpec) (map[string]string, error) {
	remote, err := executor.Execute(&cmd)
	if err != nil {
		return nil, errors.New("could not read published Git refs")
	}
	if remote.Status != 0 {
		return nil, core.PublicationRefusal(remote.Status)
	}
	return advertisedPublicationRefs(remote, nil)
}

func advertisedPublicationRefs(remote core.CommandOutput, err error) (map[string]string, error) {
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
