// Port of mj-controller/src/controller/new_session_preflight.rs.

// Shared project checks for new-session review. Call only in supervised background work.

package controller

import (
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	ProjectDirectory     *string
	ManagedWorktree      core.ManagedWorktreeOptions
	RemoteRepairs        []core.LocalRemoteRepair
	RemoteRepositories   []NewSessionRepository
	LocalChangesExcluded bool
	// Creating the session will turn its review off, so the person reads
	// why before choosing Create.
	ReviewTurnsOff bool
}

// Inspect the selected project without changing it. The caller owns the
// executor's cancellation and deadline, and any repair confirmation.
func (c *Controller) PreflightNewSession(bundleID string, targetID string, projectDirectory *string, executor core.CommandExecutor) (NewSessionPreflight, error) {
	if executor.CancellationRequested() {
		return NewSessionPreflight{}, core.OperationCancelled("project preflight cancelled")
	}
	template, found := c.Config.Targets[targetID]
	if !found {
		return NewSessionPreflight{}, fmt.Errorf("unknown target template %s", core.RustDebugString(targetID))
	}
	if core.IsBareProjectTarget(template) {
		if projectDirectory == nil {
			return NewSessionPreflight{}, errors.New("project directory is required for a bare target")
		}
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
		_, reviewTurnsOff := core.AutomaticReviewOffFor(&c.Config.Review, nil, plainDirectory)
		return NewSessionPreflight{
			ManagedWorktree:      managedWorktree,
			ProjectDirectory:     &directory,
			RemoteRepairs:        []core.LocalRemoteRepair{},
			RemoteRepositories:   []NewSessionRepository{},
			LocalChangesExcluded: false,
			ReviewTurnsOff:       reviewTurnsOff,
		}, nil
	}
	if projectDirectory != nil {
		return NewSessionPreflight{}, errors.New("project directory is unsupported for this target")
	}

	bundle, found := c.Config.Bundles[bundleID]
	if !found {
		return NewSessionPreflight{}, errors.New("unknown bundle")
	}
	repairs, err := core.RepositoryRemoteRepairs(&bundle, executor)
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
			ReviewTurnsOff:       false,
		}, nil
	}
	remoteRepositories := make([]NewSessionRepository, 0, len(bundle.Repositories))
	for i := range bundle.Repositories {
		repository := &bundle.Repositories[i]
		if executor.CancellationRequested() {
			return NewSessionPreflight{}, core.OperationCancelled("repository preflight cancelled")
		}
		source, err := core.ResolveRepository(repository, executor)
		if err != nil {
			return NewSessionPreflight{}, fmt.Errorf("repository %s: %w", core.RustDebugString(repository.ID), err)
		}
		defaultBranch, err := core.DefaultBranch(&source, executor)
		if err != nil {
			return NewSessionPreflight{}, fmt.Errorf("repository %s: %w", core.RustDebugString(repository.ID), err)
		}
		remoteRepositories = append(remoteRepositories, NewSessionRepository{
			ID:            repository.ID,
			FetchURL:      core.DisplayNetworkURL(source.FetchURL),
			DefaultBranch: defaultBranch,
			PushURLs:      core.DisplayNetworkURLs(source.PushURLs),
		})
	}
	return NewSessionPreflight{
		ManagedWorktree:      core.ManagedWorktreeOptions{},
		ProjectDirectory:     nil,
		RemoteRepairs:        []core.LocalRemoteRepair{},
		RemoteRepositories:   remoteRepositories,
		LocalChangesExcluded: true,
		ReviewTurnsOff:       false,
	}, nil
}
