// Port of mj-controller/src/controller/new_session_preflight.rs.

// Shared project checks for new-session review. Call only in supervised background work.

package controller

import (
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Repository endpoints sanitized for presentation in either control surface.
type NewSessionRepository struct {
	ID            string
	FetchURL      string
	DefaultBranch string
	PushURLs      []string
}

// A repair proposal is returned before any remote branch checks are attempted.
type NewSessionPreflight struct {
	ProjectDirectory *string
	// PlainDirectory is why a bare directory is not a committed checkout.
	PlainDirectory       core.PlainDirectoryReason
	ManagedWorktree      core.ManagedWorktreeOptions
	RemoteRepairs        []core.LocalRemoteRepair
	RemoteRepositories   []NewSessionRepository
	LocalChangesExcluded bool
	// Creating the session will turn its review off, so the person reads
	// why before choosing Create. The request that asked words it.
	ReviewNotice *l10n.Message
}

// Inspect the selected project without changing it. The caller owns the
// executor's cancellation and deadline, and any repair confirmation.
func (c *Controller) PreflightNewSession(bundleID string, targetID string, projectDirectory *string, executor core.CommandExecutor) (NewSessionPreflight, error) {
	if executor.CancellationRequested() {
		return NewSessionPreflight{}, core.OperationCancelled("project preflight cancelled")
	}
	template, err := c.Config.ConfiguredTarget(targetID)
	if err != nil {
		return NewSessionPreflight{}, err
	}
	if core.IsBareProjectTarget(template) {
		if projectDirectory == nil {
			return NewSessionPreflight{}, errors.New("project directory is required for a bare target")
		}
		// Host Git metadata can take longer than the network probe budget.
		// Keep the caller's cancellation active throughout validation.
		defer executor.PauseDeadline().End()
		directory, plainDirectory, err := c.ResolveAndClassifyProjectDirectory(targetID, *projectDirectory, executor)
		if err != nil {
			return NewSessionPreflight{}, err
		}
		if executor.CancellationRequested() {
			return NewSessionPreflight{}, core.OperationCancelled("project preflight cancelled")
		}
		managedWorktree, err := c.ManagedWorktreeOptions(targetID, directory, executor)
		if err != nil {
			return NewSessionPreflight{}, err
		}
		// The rule registration applies. Neither wizard offers a
		// per-session review choice, so `[review]` decides.
		var reviewNotice *l10n.Message
		if off, ok := core.AutomaticReviewOffFor(&c.Config.Review, nil, plainDirectory != ""); ok {
			notice := off.Notice(plainDirectory)
			reviewNotice = &notice
		}
		return NewSessionPreflight{
			ManagedWorktree:      managedWorktree,
			ProjectDirectory:     &directory,
			PlainDirectory:       plainDirectory,
			RemoteRepairs:        []core.LocalRemoteRepair{},
			RemoteRepositories:   []NewSessionRepository{},
			LocalChangesExcluded: false,
			ReviewNotice:         reviewNotice,
		}, nil
	}
	if projectDirectory != nil {
		return NewSessionPreflight{}, errors.New("project directory is unsupported for this target")
	}

	bundle, found := c.Config.Bundles[bundleID]
	if !found {
		return NewSessionPreflight{}, errors.New("unknown bundle")
	}
	// Each checkout is read once: a second read could fail where the first
	// did not, and would add nothing.
	metadata := executor.PauseDeadline()
	sources, repairs, err := core.ResolveBundleRepositories(&bundle, executor)
	metadata.End()
	if err != nil {
		return NewSessionPreflight{}, err
	}
	if len(repairs) != 0 {
		return NewSessionPreflight{
			ManagedWorktree:      core.ManagedWorktreeOptions{},
			ProjectDirectory:     nil,
			RemoteRepairs:        repairs,
			RemoteRepositories:   []NewSessionRepository{},
			LocalChangesExcluded: true,
		}, nil
	}
	remoteRepositories := make([]NewSessionRepository, 0, len(bundle.Repositories))
	for i := range bundle.Repositories {
		repository := &bundle.Repositories[i]
		if executor.CancellationRequested() {
			return NewSessionPreflight{}, core.OperationCancelled("repository preflight cancelled")
		}
		source := &sources[i]
		defaultBranch, err := repositoryDefaultBranch(repository.ID, source, executor)
		if err != nil {
			return NewSessionPreflight{}, err
		}
		remoteRepositories = append(remoteRepositories, NewSessionRepository{
			ID:            repository.ID,
			FetchURL:      core.DisplayNetworkURL(source.Network.FetchURL),
			DefaultBranch: defaultBranch,
			PushURLs:      core.DisplayNetworkURLs(source.Network.PushURLs),
		})
	}
	return NewSessionPreflight{
		ManagedWorktree:      core.ManagedWorktreeOptions{},
		ProjectDirectory:     nil,
		RemoteRepairs:        []core.LocalRemoteRepair{},
		RemoteRepositories:   remoteRepositories,
		LocalChangesExcluded: true,
	}, nil
}

// Include the repository ID in the refusal itself. Only its words reach the caller.
func repositoryDefaultBranch(id string, source *core.ResolvedGitSource, executor core.CommandExecutor) (string, error) {
	branch, err := source.DefaultBranch(executor)
	if err == nil {
		return branch, nil
	}
	name := core.RustDebugString(id)
	refusal, ok := core.RefusalOf(err)
	if !ok {
		return "", fmt.Errorf("repository %s: %w", name, err)
	}
	const format = "Repository %s: %s"
	var wrapped core.Refusal
	if refusal.Kind() == core.RefusalKindUnusable {
		wrapped = core.RefusalUnusablef(format, name, refusal.Words())
	} else {
		wrapped = core.RefusalPreconditionf(format, name, refusal.Words())
	}
	if refusal.IsFinal() {
		wrapped = wrapped.Final()
	}
	return "", wrapped.Wrap(err)
}
