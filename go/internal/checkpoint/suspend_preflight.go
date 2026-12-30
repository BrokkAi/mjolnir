package checkpoint

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
		// A raw Move has a single checkout. Use the origin the inventory
		// will report for acceptance. A refused conversion needs no estimate
		// (which would itself contact the remote).
		if spec.InspectRawMove && repo.Raw {
			inspection, err := inspectRawMoveOnWorker(spec.SessionID, repo.Path, git, inventory.ObservedOrigin)
			if err != nil {
				return core.WorkerSuspendPreflightResult{}, sessionError(repo.ID, err)
			}
			result.RawMove = &inspection
			if inspection.DefaultBranch == "" {
				return result, nil
			}
		}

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
				reason := "Git size estimate unavailable"
				if !spec.InspectRawMove {
					reason += ": " + core.ErrorChain(sessionError(repo.ID, err))[0]
				}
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

// A worker reads the source checkout without fetching into the user's refs.
func inspectRawMoveOnWorker(sessionID, path string, git GitCommandRunner, origin *string) (core.RawMoveInspection, error) {
	location, err := locateCheckout(git, path)
	if err != nil {
		return core.RawMoveInspection{}, err
	}
	if location.subdirectory != nil {
		return core.RawMoveInspection{Subdirectory: true}, nil
	}
	runner := newCaptureGit(git)
	if dirty, err := moveSubmodules(runner, path); err != nil || len(dirty) != 0 {
		return core.RawMoveInspection{DirtySubmodules: dirty}, err
	}
	if origin == nil || core.ValidateNetworkURL(*origin) != nil {
		return core.RawMoveInspection{}, nil
	}
	launch, err := ReadLaunchRecord(git, path, sessionID)
	if err != nil {
		return core.RawMoveInspection{}, err
	}
	head, err := inspectOrigin(git, path, *origin, "--symref", "--", "origin", "HEAD")
	if err != nil {
		return core.RawMoveInspection{}, err
	}
	branch, err := core.ParseDefaultBranch(&head)
	if err != nil {
		if _, refused := core.RefusalOf(err); refused {
			// The daemon words the missing-HEAD refusal. Never forward Git output.
			return core.RawMoveInspection{}, nil
		}
		return core.RawMoveInspection{}, err
	}
	exclusions, err := originCommits(git, nil, path)
	if err != nil {
		return core.RawMoveInspection{}, err
	}
	if len(exclusions) == 0 {
		heads, err := inspectOrigin(git, path, *origin, "--heads", "--", "origin")
		if err != nil {
			return core.RawMoveInspection{}, err
		}
		// Branch names may contain arbitrary bytes. Only compare object IDs
		// already present locally, without hydrating missing objects.
		tips, _ := core.AdvertisedGitTips(string(heads.Stdout))
		exclusions, err = tipsOfType(git, path, gitSortedKeys(tips), "commit")
		if err != nil {
			return core.RawMoveInspection{}, err
		}
	}
	result, err := rawMoveDetails(runner, path, CheckoutOwnershipRaw(launch), exclusions)
	result.DefaultBranch = branch
	return result, err
}

// Query origin by name in its checkout so Git can use the source's credentials.
func inspectOrigin(git GitCommandRunner, path, url string, args ...string) (core.CommandOutput, error) {
	spec := core.NewCommandSpec("git", append([]string{"ls-remote"}, args...))
	spec.Cwd = &path
	spec, err := core.UnattendedRemoteGit(url, spec, core.ProcessExecutor{})
	if err != nil {
		return core.CommandOutput{}, errors.New("could not prepare the origin query")
	}
	command := GitCommand{Arguments: spec.Args, ReadOnly: true}
	for key, value := range spec.Env {
		command.Env = append(command.Env, [2]string{key, value})
	}
	output, err := git.Run(path, &command)
	if err != nil || output.Status != 0 {
		return core.CommandOutput{}, errors.New("could not query the checkout's origin")
	}
	return core.CommandOutput{Stdout: output.Stdout}, nil
}

// InspectRawMove previews a local checkout. A local preview may fetch missing
// origin refs. Both placements count the same selected history and files.
func InspectRawMove(git GitCommandRunner, executor core.CommandExecutor, path string, ownership CheckoutOwnership) (core.RawMoveInspection, error) {
	if dirty, err := moveSubmodules(git, path); err != nil || len(dirty) != 0 {
		return core.RawMoveInspection{DirtySubmodules: dirty}, err
	}
	exclusions, err := originCommits(git, executor, path)
	if err != nil {
		return core.RawMoveInspection{}, err
	}
	return rawMoveDetails(git, path, ownership, exclusions)
}

func moveSubmodules(git GitCommandRunner, path string) ([]string, error) {
	inspection, err := InspectSubmodules(git, path)
	if err != nil {
		return nil, fmt.Errorf("checkout %s: %w", path, err)
	}
	for _, gitlink := range inspection.Unregistered {
		slog.Warn("gitlink has no .gitmodules entry; the move carries the commit it points to, not its files",
			"checkout", path, "gitlink", gitlink)
	}
	return inspection.Dirty, nil
}

func rawMoveDetails(git GitCommandRunner, path string, ownership CheckoutOwnership, exclusions []string) (core.RawMoveInspection, error) {
	head, unpushed, err := PreviewSnapshotHistory(git, path, ownership, exclusions)
	if err != nil {
		return core.RawMoveInspection{}, err
	}
	dirty, err := worktreeDirtyFileCounts(git, path)
	if err != nil {
		return core.RawMoveInspection{}, err
	}
	untrackedBytes, err := untrackedBytes(git, path)
	if err != nil {
		return core.RawMoveInspection{}, err
	}
	return core.RawMoveInspection{
		Branch:          head.BranchName(),
		StagedFiles:     dirty.stagedFiles,
		UnstagedFiles:   dirty.unstagedFiles,
		UntrackedFiles:  dirty.untrackedFiles,
		UntrackedBytes:  untrackedBytes,
		UnpushedCommits: unpushed,
	}, nil
}

// originCommits reads cached origin branches and allows a local preview
// with an executor to fetch them once when missing.
func originCommits(git GitCommandRunner, executor core.CommandExecutor, path string) ([]string, error) {
	origin, err := readOriginBranches(git, path)
	if err != nil {
		return nil, err
	}
	if len(origin.ByBranch) == 0 && executor != nil {
		fetch := core.NewCommandSpec("git", []string{"-C", path, "-c", core.GitRefLockWaitConfig, "fetch", "origin"}).
			WithPurpose("fetch origin refs")
		if err := core.UnattendedNetworkGit(&fetch, executor); err != nil {
			return nil, err
		}
		if _, err := executor.Execute(&fetch); err != nil {
			return nil, err
		}
		if origin, err = readOriginBranches(git, path); err != nil {
			return nil, err
		}
	}
	// Use the listed commit for each selected ref since a fetch can prune it.
	var exclusions []string
	for _, reference := range origin.ByBranch {
		exclusions = append(exclusions, reference.Commit)
	}
	return exclusions, nil
}

func readOriginBranches(git GitCommandRunner, path string) (core.OriginBranches, error) {
	return core.ReadOriginBranches(func(args []string, _ string) (core.CommandOutput, error) {
		output, err := git.Run(path, &GitCommand{Arguments: args})
		if err != nil {
			return core.CommandOutput{}, err
		}
		return core.CommandOutput{Status: output.Status, Stdout: output.Stdout, Stderr: output.Stderr}, nil
	})
}

type dirtyFileCounts struct {
	stagedFiles    uint64
	unstagedFiles  uint64
	untrackedFiles uint64
}

// SplitNonEmptyNUL splits NUL-terminated records and drops empty ones.
func SplitNonEmptyNUL(data []byte) [][]byte {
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

// worktreeDirtyFileCounts counts what `git status` reports, one entry per
// path, whatever the user's configuration, or an ignore setting the checkout
// has for a submodule, hides. Git runs another status inside each submodule.
// That one does not get the options, but it does get the -c settings, which
// override its own configuration. Changes that a submodule hides in a
// submodule of its own are not counted; InspectRawMove has already reported
// those. A rename's second record names the original path, so it is consumed
// rather than counted.
func worktreeDirtyFileCounts(git GitCommandRunner, path string) (dirtyFileCounts, error) {
	output, err := git.Run(path, &GitCommand{Arguments: []string{
		"-c", "status.showUntrackedFiles=normal", "-c", "diff.ignoreSubmodules=none",
		"status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none", "-z",
	}})
	if err != nil {
		return dirtyFileCounts{}, err
	}
	if output.Status != 0 {
		return dirtyFileCounts{}, fmt.Errorf("read checkout status failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	var counts dirtyFileCounts
	records := SplitNonEmptyNUL(output.Stdout)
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

// untrackedBytes is how much untracked content a conversion leaves behind.
// `git status` collapses an untracked directory into one entry, so the bytes
// come from the file list instead.
func untrackedBytes(git GitCommandRunner, path string) (uint64, error) {
	output, err := git.Run(path, &GitCommand{Arguments: []string{"ls-files", "--others", "--exclude-standard", "-z"}})
	if err != nil {
		return 0, err
	}
	if output.Status != 0 {
		return 0, fmt.Errorf("list untracked files failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	var total uint64
	for _, record := range SplitNonEmptyNUL(output.Stdout) {
		relative, err := core.FromGitBytes(record)
		if err != nil {
			return 0, err
		}
		// Git lists a nested repository as one directory. Count its readable
		// contents without following links or requiring access to discarded files.
		size, err := TreeSize(filepath.Join(path, relative), true)
		if err != nil {
			return 0, err
		}
		total += size
	}
	return total, nil
}

// InventoryError names the path: the person has to find and fix it, and a bare
// "Permission denied" does not say where.
func InventoryError(action string, path string, err error) error {
	return fmt.Errorf("%s %s: %w", action, path, err)
}

// SkipTreeSizeError is whether TreeSize leaves out what it could not read. A
// conversion measures what stays behind, so it also leaves out what it may not
// read; a migration must read everything it copies.
func SkipTreeSizeError(err error, ignorePermission bool) bool {
	if ignorePermission && errors.Is(err, fs.ErrPermission) {
		slog.Debug("untracked size excludes an unreadable path", "error", err)
		return true
	}
	return errors.Is(err, fs.ErrNotExist)
}

// TreeSize is the size in bytes of the file at path, or of everything under a
// directory, without following links.
func TreeSize(path string, ignorePermission bool) (uint64, error) {
	metadata, err := os.Lstat(path)
	if err != nil {
		if SkipTreeSizeError(err, ignorePermission) {
			return 0, nil
		}
		return 0, InventoryError("inspect", path, err)
	}
	if !metadata.IsDir() {
		return uint64(metadata.Size()), nil
	}
	var total uint64
	entries, err := os.ReadDir(path)
	if err != nil {
		if SkipTreeSizeError(err, ignorePermission) {
			return 0, nil
		}
		return 0, InventoryError("read directory", path, err)
	}
	for _, entry := range entries {
		size, err := TreeSize(core.PathPush(path, entry.Name()), ignorePermission)
		if err != nil {
			return 0, err
		}
		if total+size < total {
			return 0, errors.New("migration inventory size exceeds u64")
		}
		total += size
	}
	return total, nil
}
