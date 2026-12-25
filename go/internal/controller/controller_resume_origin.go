// Port of mj-controller/src/controller/resume.rs (repository origin repair,
// restore queue policy, deferred mail, archive projection, and the
// configured-source probe).

// The stubs in controller_resume.go call these bodies, so this file owns the
// imports they need.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// Validate a replacement first, then atomically save it and check the
// remaining sources so multi-repository bundles can report the next moved
// repository without ever provisioning a partial target.
func (c *Controller) replaceResumeRepositoryOrigin(ctx context.Context, sessionID string, repositoryID string, replacement string, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	preparation, err := c.PrepareResumeRepositoryOrigin(ctx, sessionID, repositoryID, replacement, executor)
	if err != nil {
		return nil, err
	}
	switch preparation := preparation.(type) {
	case ResumeOriginPreparationMismatch:
		return core.ResumeRepositorySourcePreflightRepositoryMoved{Value: preparation.Value}, nil
	case ResumeOriginPreparationVerified:
		saved, err := preparation.Value.Save(c)
		if err != nil {
			return nil, err
		}
		return saved.CheckRemaining(c, executor)
	}
	panic("unknown ResumeOriginPreparation")
}

func (c *Controller) prepareResumeRepositoryOrigin(ctx context.Context, sessionID string, repositoryID string, replacement string, executor core.CommandExecutor) (ResumeOriginPreparation, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	bundleID := session.BundleID
	if session.Checkpoint == nil {
		return nil, errors.New("session has no checkpoint")
	}
	checkpointMetadata := *session.Checkpoint
	replacementSource, err := replacementRepositorySource(repositoryID, replacement)
	if err != nil {
		return nil, err
	}
	var replacementNetwork *core.NetworkGitSource
	if session.Project != nil {
		network, err := core.ResolveRepository(&replacementSource, executor)
		if err != nil {
			return nil, err
		}
		replacementNetwork = &network
	}
	previous := *session
	// Rust's `Arc::make_mut` clones the accepted project before editing it:
	// the record (`previous`) keeps the project it was accepted with.
	var project *core.ProjectBundleSnapshot
	if session.Project != nil {
		edited := *session.Project
		edited.Bundle = cloneBundle(edited.Bundle)
		sources := make(map[string]core.NetworkGitSource, len(edited.NetworkSources)+1)
		for id, source := range edited.NetworkSources {
			sources[id] = source
		}
		edited.NetworkSources = sources
		index := slices.IndexFunc(edited.Bundle.Repositories, func(repository core.ProjectRepository) bool {
			return repository.ID == repositoryID
		})
		if index < 0 {
			return nil, errors.New("accepted project no longer contains the repaired repository")
		}
		repository := &edited.Bundle.Repositories[index]
		repository.Github = cloneOptionalString(replacementSource.Github)
		repository.Local = cloneOptionalString(replacementSource.Local)
		edited.NetworkSources[repositoryID] = *replacementNetwork
		project = &edited
	}
	var githubToken *string
	switch app := c.Config.Github.App; {
	case c.Config.Github.SessionTokenPath != nil:
		githubToken, err = c.githubTokenForSessionOption(ctx, sessionID)
		if err != nil {
			return nil, err
		}
	case app != nil:
		if project != nil {
			bundle := cloneBundle(project.Bundle)
			networkSources := project.NetworkSources
			joined, err := core.SpawnBlocking(func() async.Result[[]sessionruntime.GithubRepository] {
				repositories, err := sessionruntime.GithubRepositories(&bundle, networkSources, core.ProcessExecutor{})
				return async.Result[[]sessionruntime.GithubRepository]{Value: repositories, Err: err}
			}).Join(ctx)
			if err != nil {
				return nil, fmt.Errorf("replacement GitHub repository source task failed: %w", err)
			}
			if joined.Err != nil {
				return nil, joined.Err
			}
			provider, err := sessionruntime.SharedGithubAppTokenProvider(app)
			if err != nil {
				return nil, err
			}
			scope, selection := provider.TokenForOwnerRepoPairs(ctx, bundleID, joined.Value)
			if selection != nil {
				return nil, selection.IntoError()
			}
			if scope != nil {
				token, err := provider.TokenForInstallation(ctx, scope.InstallationID, scope.Repositories, app.SessionPermissions)
				if err != nil {
					return nil, err
				}
				githubToken = &token
			}
		}
	default:
		githubToken, err = c.githubTokenForSessionOption(ctx, sessionID)
		if err != nil {
			return nil, err
		}
	}
	repositories, err := checkpoint.ReadCheckpointRepositoryBundles(checkpointMetadata.ArchivePath)
	if err != nil {
		return nil, err
	}
	verified := resumeRepositoryBundles{
		checkpointSHA256: checkpointMetadata.Sha256,
		repositories:     repositories,
	}
	var archived *checkpoint.CheckpointRepositoryBundle
	for index := range verified.repositories {
		if verified.repositories[index].Metadata.ID == repositoryID {
			archived = &verified.repositories[index]
			break
		}
	}
	if archived == nil {
		return nil, fmt.Errorf("checkpoint does not contain repository %s", core.RustDebugString(repositoryID))
	}
	missingCommit, missing, err := checkpointSourceMissingCommit(&replacementSource, replacementNetwork, archived, executor, githubToken)
	if err != nil {
		return nil, err
	}
	if missing {
		return ResumeOriginPreparationMismatch{Value: core.ResumeRepositorySourceMismatch{
			SessionID:        sessionID,
			BundleID:         bundleID,
			RepositoryID:     repositoryID,
			MissingCommit:    missingCommit,
			ArchivedOrigin:   archived.Metadata.Origin,
			ConfiguredOrigin: replacementSource.SourceLabel(),
		}}, nil
	}
	return ResumeOriginPreparationVerified{Value: &VerifiedResumeOrigin{
		previous:     previous,
		repositoryID: repositoryID,
		replacement:  replacementSource,
		project:      project,
		verified:     verified,
		githubToken:  githubToken,
	}}, nil
}

// githubTokenForSessionOption is `github_token_for_session`'s
// `Result<Option<String>>`.
func (c *Controller) githubTokenForSessionOption(ctx context.Context, sessionID string) (*string, error) {
	token, found, err := c.GithubTokenForSession(ctx, sessionID)
	if err != nil || !found {
		return nil, err
	}
	return &token, nil
}

func cloneOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func (v *VerifiedResumeOrigin) save(controller *Controller) (SavedResumeOrigin, error) {
	previous := v.previous
	sessionID := previous.ID
	bundleID := previous.BundleID
	repositoryID := v.repositoryID
	// A merged project can use different repository IDs. Its destination
	// and identity identify the authoring entry; the session keeps its IDs.
	canonical, saved, found, err := store.SavedProject(bundleID)
	if err != nil {
		return SavedResumeOrigin{}, err
	}
	configRepositoryID := repositoryID
	if found && previous.Project != nil {
		accepted := previous.Project
		originalIndex := slices.IndexFunc(accepted.Bundle.Repositories, func(repository core.ProjectRepository) bool {
			return repository.ID == repositoryID
		})
		if originalIndex >= 0 {
			original := &accepted.Bundle.Repositories[originalIndex]
			acceptedIdentity, acceptedHasIdentity := accepted.Identities[repositoryID]
			for index := range saved.Bundle.Repositories {
				repository := &saved.Bundle.Repositories[index]
				savedIdentity, savedHasIdentity := saved.Identities[repository.ID]
				if repository.Destination == original.Destination &&
					savedHasIdentity == acceptedHasIdentity &&
					(!savedHasIdentity || savedIdentity == acceptedIdentity) {
					configRepositoryID = repository.ID
					break
				}
			}
		}
	}
	configBundleID := bundleID
	if found {
		configBundleID = canonical
	}
	config, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		if v.project != nil {
			if _, present := config.Bundles[configBundleID]; !present {
				return struct{}{}, nil
			}
		}
		bundle, present := config.Bundles[configBundleID]
		if !present {
			return struct{}{}, fmt.Errorf("session bundle %s is missing", core.RustDebugString(bundleID))
		}
		index := slices.IndexFunc(bundle.Repositories, func(repository core.ProjectRepository) bool {
			return repository.ID == configRepositoryID
		})
		if index < 0 {
			return struct{}{}, fmt.Errorf("session bundle %s no longer contains repository %s", core.RustDebugString(bundleID), core.RustDebugString(repositoryID))
		}
		bundle = cloneBundle(bundle)
		bundle.Repositories[index].Github = cloneOptionalString(v.replacement.Github)
		bundle.Repositories[index].Local = cloneOptionalString(v.replacement.Local)
		config.ReplaceBundle(configBundleID, bundle)
		return struct{}{}, nil
	})
	if err != nil {
		return SavedResumeOrigin{}, err
	}
	controller.Config = config
	if v.project != nil {
		record := controller.State.Sessions.GetMut(sessionID)
		if record == nil {
			panic("session checked above")
		}
		record.Project = v.project
		if err := controller.persistSessionTransitionOrRestore(sessionID, &previous, "save repaired project source"); err != nil {
			return SavedResumeOrigin{}, err
		}
	}
	return SavedResumeOrigin{
		sessionID:    previous.ID,
		repositoryID: repositoryID,
		verified:     v.verified,
		githubToken:  v.githubToken,
	}, nil
}

func (s *SavedResumeOrigin) checkRemaining(controller *Controller, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	repositoryID := s.repositoryID
	return controller.preflightVerifiedRepositorySources(
		s.sessionID,
		s.verified,
		&repositoryID,
		false,
		s.githubToken,
		executor,
	)
}

func applyMoveSourceSnapshotBody(canonical *core.CanonicalSessionSnapshot, snapshot *core.MoveSourceSnapshot) {
	canonical.QueuedPrompts = append([]core.CanonicalQueuedPrompt{}, snapshot.QueuedPrompts...)
	canonical.Mailbox = cloneOptional(snapshot.Mailbox)
	canonical.UncertainSteering = cloneOptional(snapshot.UncertainSteering)
}

// cloneOptional is `Option<T>::clone` for a value whose own fields are
// replaced, never edited in place.
func cloneOptional[T any](value *T) *T {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func restoreQueuePolicyBody(moveQueue *core.ResumeQueueDisposition, nativeContinuity bool, discardQueuedPrompts bool, replayQueue bool) checkpoint.QueueRestorePolicy {
	switch {
	case moveQueue != nil && *moveQueue == core.ResumeQueueDispositionStart:
		return checkpoint.QueueRestorePolicyDefer
	case moveQueue != nil && *moveQueue == core.ResumeQueueDispositionDiscard:
		return checkpoint.QueueRestorePolicyDiscardDeferringMail
	case !nativeContinuity && replayQueue:
		return checkpoint.QueueRestorePolicyDefer
	case !nativeContinuity:
		return checkpoint.QueueRestorePolicyDiscardDeferringMail
	case discardQueuedPrompts:
		return checkpoint.QueueRestorePolicyDiscard
	}
	return checkpoint.QueueRestorePolicyRestore
}

func deferredMailCommandsFromMailboxBody(mailbox *core.CanonicalMailbox) []struct {
	V0 string
	V1 core.RelayCommand
} {
	commands := []struct {
		V0 string
		V1 core.RelayCommand
	}{}
	if mailbox == nil {
		return commands
	}
	for _, event := range mailbox.PendingEvents {
		commands = append(commands, struct {
			V0 string
			V1 core.RelayCommand
		}{
			V0: store.MailboxCommandID(event.Key),
			V1: core.RelayCommandDeliverMailboxEvent{Event: event},
		})
	}
	return commands
}

func restoreArchiveProjectionBody(ctx context.Context, sessionID string, canonicalSession *core.CanonicalSessionSnapshot, projectionBuild *core.JoinHandle[async.Result[core.MaterializedSession]], discardQueuedPrompts bool, preserveMoveQueue bool, mirrorMailbox *struct {
	V0 core.CanonicalMailbox
	V1 uint64
}) error {
	var mirror *store.MirrorMailboxSeed
	if mirrorMailbox != nil {
		mirror = &store.MirrorMailboxSeed{Mailbox: &mirrorMailbox.V0, Ordinal: mirrorMailbox.V1}
	} else if canonicalSession.Mailbox != nil {
		mirror = &store.MirrorMailboxSeed{Mailbox: canonicalSession.Mailbox, Ordinal: canonicalSession.EventFrontier}
	}
	build := projectionBuild
	if build == nil {
		var queue *[]core.MaterializedQueuedPrompt
		if discardQueuedPrompts && !preserveMoveQueue {
			queue = &[]core.MaterializedQueuedPrompt{}
		} else if mirrorMailbox != nil {
			prompts := transcript.MaterializedQueuedPromptsFromCanonical(canonicalSession.QueuedPrompts)
			queue = &prompts
		}
		advanced, err := store.AdvanceProjectionGenerationIfFrontierWithMirror(
			sessionID,
			canonicalSession.EventFrontier,
			canonicalSession.EventFrontierDigest,
			queue,
			mirror,
		)
		if err != nil {
			return err
		}
		if !advanced {
			build = core.SpawnBlocking(func() async.Result[core.MaterializedSession] {
				materialized, err := transcript.MaterializedSessionFromCanonical(sessionID, canonicalSession)
				return async.Result[core.MaterializedSession]{Value: materialized, Err: err}
			})
		}
	}
	if build == nil {
		return nil
	}
	joined, err := build.Join(ctx)
	if err != nil {
		return fmt.Errorf("rebuild the restored projection: %w", err)
	}
	if joined.Err != nil {
		return fmt.Errorf("rebuild the restored projection: %w", joined.Err)
	}
	restoredProjection := joined.Value
	if discardQueuedPrompts && !preserveMoveQueue {
		restoredProjection.QueuedPrompts = []core.MaterializedQueuedPrompt{}
	}
	preserveQueueInStore := preserveMoveQueue && mirrorMailbox == nil
	return store.SaveRestoredMaterializedSession(&restoredProjection, preserveQueueInStore, mirror)
}

func rawConversionPreviewForBody(session *core.SessionRecord, checkout core.Checkout, config *core.Config, executor core.CommandExecutor) (core.RawConversionPreview, error) {
	conversion, err := planRawToWorkspaceForSession(session, checkout, config, executor)
	if err != nil {
		return core.RawConversionPreview{}, err
	}
	return rawConversionPreviewWithCheckout(session, &conversion, executor)
}

func replacementRepositorySourceBody(id string, replacement string) (core.ProjectRepository, error) {
	replacement = strings.TrimSpace(replacement)
	if replacement == "" {
		return core.ProjectRepository{}, errors.New("enter the repository's new origin")
	}
	expanded, err := core.ExpandLocal(replacement)
	if err != nil {
		return core.ProjectRepository{}, err
	}
	var github, local *string
	if filepath.IsAbs(expanded) {
		if info, err := os.Stat(expanded); err != nil || !info.IsDir() {
			return core.ProjectRepository{}, fmt.Errorf("local repository %s is not a directory", core.RustDebugString(replacement))
		}
		canonical, err := core.CanonicalRepository(expanded)
		if err != nil {
			return core.ProjectRepository{}, err
		}
		local = &canonical
	} else {
		source, stripped, err := core.ProjectSource(replacement, core.ShorthandAllowed)
		if err != nil {
			return core.ProjectRepository{}, fmt.Errorf("origin must be a Git URL, GitHub owner/repository, or an absolute local repository path: %w", err)
		}
		if stripped {
			slog.Warn("HTTP userinfo removed", "detail", core.HTTPUserinfoRemoved)
		}
		github = &source
	}
	return core.ProjectRepository{
		ID:          id,
		Github:      github,
		Local:       local,
		Destination: id,
	}, nil
}

func checkpointSourceMissingCommitBody(configured *core.ProjectRepository, acceptedSource *core.NetworkGitSource, archived *checkpoint.CheckpointRepositoryBundle, executor core.CommandExecutor, githubToken *string) (string, bool, error) {
	staging, err := os.MkdirTemp("", ".tmp*")
	if err != nil {
		return "", false, fmt.Errorf("create repository source preflight: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("could not remove the repository source preflight", "path", staging, "error", err.Error())
		}
	}()
	repository := filepath.Join(staging, "repository.git")
	initialize := core.NewCommandSpec("git", []string{"init", "--bare", "--quiet", repository}).
		WithPurpose("initialize repository source preflight")
	if _, err := checkedPreflightGit(executor, initialize); err != nil {
		return "", false, err
	}
	missing, err := checkpoint.CheckpointBundlePrerequisites(archived)
	if err != nil {
		return "", false, err
	}
	if len(missing) == 0 {
		if archived.Metadata.HeadCommit == "" {
			// The probe below fetches HEAD, which this branch does not have.
			return "", false, nil
		}
		bundle := filepath.Join(staging, "checkpoint.bundle")
		if err := os.WriteFile(bundle, archived.CommittedBundle, 0o666); err != nil {
			return "", false, fmt.Errorf("write self-contained checkpoint bundle for source preflight: %w", err)
		}
		if _, err := checkedPreflightGit(executor, checkpointBundleImportCommand(repository, bundle)); err != nil {
			return "", false, err
		}
		return "", false, nil
	}
	// The restore clone will obtain the reachable ancestry. This probe only
	// needs to establish that the source still serves each boundary object, so
	// stop at that object instead of downloading and walking its whole graph.
	for _, commit := range missing {
		output, err := fetchSourceCommit(executor, repository, configured, acceptedSource, commit, githubToken)
		if err != nil {
			return "", false, err
		}
		if output.Status != 0 {
			stderr := lossyText(output.Stderr)
			if sourceDoesNotHaveCommit(stderr) {
				return commit, true, nil
			}
			return "", false, fmt.Errorf("could not check configured source %s: %s", core.RustDebugString(configured.SourceLabel()), strings.TrimSpace(stderr))
		}
	}
	// Do not re-index the bundle against this deliberately shallow probe: the
	// shallow marker would make Git report artificial connectivity failures.
	// The real restore applies it to the full source clone.
	return "", false, nil
}
