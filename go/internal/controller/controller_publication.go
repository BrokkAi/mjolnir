// Port of mj-controller/src/controller/publication.rs.

// Publication evidence for a verified clone checkpoint.

package controller

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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

// The assessors below read the legacy capture fields, which an OriginDelta
// archive leaves empty. Judging one by them could call unpushed edits or
// stashes published and let archival delete their only copy.
func requireLegacyCapture(manifest *core.ArchiveManifest) error {
	for i := range manifest.Repositories {
		if manifest.Repositories[i].Metadata.OriginDelta != nil {
			return errors.New("new-format publication assessment is not implemented yet")
		}
	}
	return nil
}

func RefreshStoppedClonePublicationForWorktree(session *core.SessionRecord, checkout *core.ManagedWorktree) (core.PublicationAssessment, bool) {
	if checkout.Kind != core.ManagedCheckoutKindClone || session.State != core.SessionStateStopped {
		return core.PublicationAssessment{}, false
	}
	checkpointArg := session.Checkpoint
	if checkpointArg == nil {
		return core.PublicationAssessment{}, false
	}
	if evidence := session.Publication; evidence != nil &&
		evidence.CheckpointSha256 == checkpointArg.Sha256 &&
		(evidence.State == core.PublicationStatePublished || evidence.Dirty || evidence.Stashed) {
		return core.PublicationAssessment{}, false
	}
	result := core.PublicationAssessment{
		CheckpointSha256: checkpointArg.Sha256,
		State:            core.PublicationStateUnknown,
		Dirty:            false,
		Stashed:          false,
		SavedCommits:     []string{},
		Destinations:     []string{},
		CheckedAt:        core.FormatChronoRFC3339(time.Now()),
		Reason:           nil,
	}
	if err := refreshStoppedClonePublicationInner(checkout, checkpointArg, &result); err != nil {
		result.State = core.PublicationStateUnknown
		reason := err.Error()
		result.Reason = &reason
	}
	return result, true
}

func refreshStoppedClonePublicationInner(checkout *core.ManagedWorktree, checkpointArg *core.CheckpointMetadata, result *core.PublicationAssessment) error {
	verified, err := checkpoint.VerifyArchiveStreaming(checkpointArg.ArchivePath)
	if err != nil {
		return fmt.Errorf("verify retained recovery archive: %w", err)
	}
	if verified.ArchiveSha256 != checkpointArg.Sha256 {
		return errors.New("recovery archive digest changed")
	}
	manifest := &verified.Manifest
	if err := requireLegacyCapture(manifest); err != nil {
		return err
	}
	if len(manifest.Repositories) != 1 {
		return errors.New("clone checkpoint does not contain exactly one repository")
	}
	repository := &manifest.Repositories[0]
	meta := &repository.Metadata
	result.Dirty = checkpointHasFileChanges(manifest, repository)
	result.Stashed = len(meta.StashStack) != 0
	workRefs := meta.WorkRefs()
	savedCommits := map[string]struct{}{meta.HeadCommit: {}}
	for _, oid := range workRefs {
		savedCommits[oid] = struct{}{}
	}
	result.SavedCommits = slices.Sorted(maps.Keys(savedCommits))
	switch {
	case len(meta.PushURLs) != 0:
		result.Destinations = slices.Clone(meta.PushURLs)
	case meta.Origin != "":
		result.Destinations = []string{meta.Origin}
	default:
		result.Destinations = []string{}
	}
	if result.Dirty || result.Stashed {
		result.State = core.PublicationStateUnpublished
		reason := "checkpoint contains uncommitted files or a stash"
		result.Reason = &reason
		return nil
	}
	if meta.Origin == "" || slices.ContainsFunc(meta.PushURLs, func(url string) bool { return url != meta.Origin }) {
		reason := "push destination cannot be verified from the source remote"
		result.Reason = &reason
		return nil
	}
	bounded := core.CancellableProcessExecutorWithTimeout(15 * time.Second)
	source := checkout.SourceRepository
	configuredCommand := managedGitCommand(
		core.SshTrafficClassControl,
		checkout.Target,
		source,
		[]string{"config", "--get", "remote.origin.url"},
		"verify source remote identity",
	)
	configured, err := bounded.Execute(&configuredCommand)
	if err != nil {
		return err
	}
	if configured.Status != 0 {
		return errors.New("source origin is unavailable")
	}
	if !utf8.Valid(configured.Stdout) {
		return errors.New("invalid utf-8 sequence in the source origin")
	}
	currentURL, err := checkpoint.RedactOriginCredentials(strings.TrimSpace(string(configured.Stdout)))
	if err != nil {
		return err
	}
	if currentURL != meta.Origin {
		return errors.New("source origin changed since checkpoint")
	}
	remoteCommand := managedNetworkGitCommand(
		core.SshTrafficClassControl,
		checkout.Target,
		source,
		[]string{"ls-remote", "origin", "refs/heads/*", "refs/tags/*", "refs/notes/*"},
		"refresh published Git refs",
	)
	remote, err := bounded.Execute(&remoteCommand)
	if err != nil {
		return err
	}
	if remote.Status != 0 {
		return fmt.Errorf("refresh published Git refs failed: %s", strings.TrimSpace(strings.ToValidUTF8(string(remote.Stderr), "\uFFFD")))
	}
	if !utf8.Valid(remote.Stdout) {
		return errors.New("invalid utf-8 sequence in the remote refs")
	}
	remoteRefs := map[string]string{}
	for _, line := range rustLines(string(remote.Stdout)) {
		oid, name, found := strings.Cut(line, "\t")
		if !found || strings.HasSuffix(name, "^{}") {
			continue
		}
		remoteRefs[name] = oid
	}
	for _, name := range slices.Sorted(maps.Keys(workRefs)) {
		if oid, found := remoteRefs[name]; !found || oid != workRefs[name] {
			reason := fmt.Sprintf("%s is not an exact remote ref; ancestry is unverified", name)
			result.Reason = &reason
			return nil
		}
	}
	headIsABranchTip := false
	for name, oid := range remoteRefs {
		if strings.HasPrefix(name, "refs/heads/") && oid == meta.HeadCommit {
			headIsABranchTip = true
			break
		}
	}
	if !headIsABranchTip {
		reason := "saved HEAD is not an exact remote branch tip"
		result.Reason = &reason
		return nil
	}
	result.State = core.PublicationStatePublished
	reason := "all saved refs match the push remote"
	result.Reason = &reason
	return nil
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
