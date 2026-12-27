package checkpoint

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SuspendPreflight inventories each repository of spec read-only: its
// untracked files, nested repositories, untracked stashes, operation in
// progress, blockers and `.mj/keep/` entries, and, for a dry run, the Git
// delta a suspend would transfer (or why it cannot be estimated).
func SuspendPreflight(spec *core.WorkerSuspendPreflightSpec, git GitCommandRunner) (core.WorkerSuspendPreflightResult, error) {
	var result core.WorkerSuspendPreflightResult
	var items core.SuspendPreflight
	move, err := spec.MoveKeep.OnSource()
	if err != nil {
		return result, err
	}
	keep := NewKeepInventory(move)
	result.AcceptedOrigins = make(map[string]*string, len(spec.Repositories))
	var gitDeltaTotal *uint64
	if spec.DryRun && len(spec.Repositories) > 0 {
		gitDeltaTotal = new(uint64)
	}
	var gitDeltaUnavailable *string

	for _, repo := range spec.Repositories {
		var input RepositoryInput
		var err error
		switch {
		case repo.Raw:
			input = RawSnapshotInput(repo.ID, repo.Path, nil, nil, "")
		case repo.ExcludeCommits != nil:
			input, err = CutoffSnapshotInput(repo.ID, repo.Path, &spec.SessionID, slices.Clone(*repo.ExcludeCommits), "")
		default:
			input, err = ManagedCloneSnapshotInput(repo.ID, repo.Path, &spec.SessionID, "", repo.OriginOverride)
		}
		if err != nil {
			return core.WorkerSuspendPreflightResult{}, sessionError(repo.ID, err)
		}
		input.KeepDir = repo.KeepDir

		// The inventory names the repository in its errors.
		inventories, err := SessionInventoryWithAcceptedOrigin(git, []RepositoryInput{input}, repo.AcceptedOriginOverride)
		if err != nil {
			return core.WorkerSuspendPreflightResult{}, err
		}
		inventory, ok := inventories[input.ID]
		if !ok {
			return core.WorkerSuspendPreflightResult{}, errors.New("session inventory returned no repository")
		}
		result.AcceptedOrigins[repo.ID] = inventory.ObservedOrigin

		if input.KeepDir != nil {
			keep.Scan(inventory.Checkout, *input.KeepDir, spec.DryRun)
		}
		appendInventoryConsent(&items, &inventory)
		if spec.DryRun && gitDeltaUnavailable == nil {
			if len(items.Operations) != 0 {
				gitDeltaTotal = nil
				reason := fmt.Sprintf("Git size estimate unavailable during %s", items.Operations[0].Kind)
				gitDeltaUnavailable = &reason
			} else if estimate, err := EstimateRepositoryDelta(git, input); err != nil {
				gitDeltaTotal = nil
				// The reason keeps one layer of the chain, which names the
				// repository with the cause.
				reason := "Git size estimate unavailable: " + core.ErrorChain(sessionError(repo.ID, err))[0]
				gitDeltaUnavailable = &reason
			} else if gitDeltaTotal != nil && estimate.TotalBytes != nil {
				total := core.SaturatingAddUint64(*gitDeltaTotal, *estimate.TotalBytes)
				gitDeltaTotal = &total
			} else {
				gitDeltaTotal = nil
			}
		}

		result.Raw = result.Raw || inventory.Raw
		for _, blocker := range inventory.Blockers {
			paths := make([]string, 0, len(blocker.Paths))
			for _, path := range blocker.Paths {
				if !filepath.IsAbs(path.Value) && path.Checkout.CheckoutPath != "" {
					paths = append(paths, path.Checkout.DisplayPath(path.Value))
				} else {
					paths = append(paths, path.Value)
				}
			}
			result.Blockers = append(result.Blockers, core.SuspendBlocker{
				Kind:   SnapshotRefusedKindCode(blocker.Kind),
				Paths:  paths,
				Remedy: blocker.Remedy,
			})
		}
	}

	if move != nil {
		result.Blockers = append(result.Blockers, moveKeepBlockers(*move)...)
	}
	result.Untracked = items.Untracked
	result.NestedRepositories = items.NestedRepositories
	result.UntrackedStashes = items.UntrackedStashes
	result.Operations = items.Operations
	result.KeepDirs, result.KeepDirBytes, result.SkipKeepSizes = keep.Dirs, keep.Bytes, keep.Skipped
	if spec.DryRun {
		result.KeepSizeGaps = core.KeepSizeGaps{
			KeepDirBytesIncomplete:  keep.Incomplete,
			IncompleteSkipKeepPaths: keep.IncompleteSkips,
		}
		result.DryRun = &core.DryRunEstimate{
			GitDeltaBytes:             gitDeltaTotal,
			GitDeltaUnavailableReason: gitDeltaUnavailable,
			KeepDirBytes:              result.KeepDirBytes,
		}
	}
	return result, nil
}
