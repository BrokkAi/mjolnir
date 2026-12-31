package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type TrackedEditsAbsence string

const (
	TrackedEditsNoneSaved     TrackedEditsAbsence = "no saved tracked edits"
	TrackedEditsSkipped       TrackedEditsAbsence = "working state skipped"
	TrackedEditsUnbornHead    TrackedEditsAbsence = "unborn HEAD"
	TrackedEditsHistoryCutoff TrackedEditsAbsence = "history cutoff"
	TrackedEditsNoOrigin      TrackedEditsAbsence = "no recorded origin"
)

func (a TrackedEditsAbsence) Error() string { return string(a) }

var (
	ErrTrackedEditsGitlink       = errors.New("saved changes include a submodule")
	ErrTrackedEditsModeChange    = errors.New("saved changes modify a file's permissions")
	ErrTrackedEditsPrerequisites = errors.New("saved Git prerequisites unavailable")
)

// SavedTrackedEdits checks for a saved working state. Only reading the
// trees can tell whether it changes a gitlink or cancels out to an empty patch.
func SavedTrackedEdits(m *core.WorkspaceSnapshotMetadata) (TrackedEditsAbsence, bool) {
	switch {
	case m == nil:
		return TrackedEditsNoneSaved, false
	case m.HistoryCutoff:
		return TrackedEditsHistoryCutoff, false
	case m.OriginURL == nil:
		return TrackedEditsNoOrigin, false
	case m.WorkingStateSkipped:
		return TrackedEditsSkipped, false
	case m.Head.Commit == "":
		return TrackedEditsUnbornHead, false
	case m.WorkingState == nil:
		return TrackedEditsNoneSaved, false
	default:
		return "", true
	}
}

type TrackedEdits struct {
	Patch          []byte
	Paths          []TrackedEditPath
	StagingDiffers bool
}
type TrackedEditPath struct {
	Path           string
	Added, Deleted bool
}

// SpoolTrackedSnapshot pairs verified preflight metadata with its mirror pack.
// The caller closes the result as for SpoolOriginDeltaSnapshotUnless.
func (v *VerifiedPublishedMirror) SpoolTrackedSnapshot(ctx context.Context, primary, id string, metadata *core.WorkspaceSnapshotMetadata) (*SpooledWorkspaceSnapshot, error) {
	if absent, ok := SavedTrackedEdits(metadata); !ok {
		return nil, absent
	}
	s := &SpooledWorkspaceSnapshot{snapshot: WorkspaceSnapshot{Metadata: *metadata}}
	for i := range v.manifest.Files {
		file := &v.manifest.Files[i]
		repo, name, ok := GitPart(file.Path, primary)
		if !ok || repo != id || name != "pack" {
			continue
		}
		pack, err := core.CreateOwnerOnlyTemp("", ".tmp")
		if err != nil {
			return nil, err
		}
		s.pack = pack
		path := pack.Name()
		if err := copyPublishedFile(ctx, v.directory, file, path); err != nil {
			s.Close()
			return nil, err
		}
		s.snapshot.Pack = &path
		break
	}
	return s, nil
}

// DeriveTrackedEdits uses a local runner. Only the scratch repository receives
// writes. Borrowing a replacement checkout's objects can avoid a fetch entirely.
// A nil fetch gets missing prerequisites with the runner. A caller whose origin
// needs credentials the runner lacks gives fetch, which runs in the scratch
// repository only when something is missing.
func DeriveTrackedEdits(runner GitCommandRunner, snapshot WorkspaceSnapshot, originBase string, alternates []string, fetch func(dir string, missing []string) error) (TrackedEdits, error) {
	m := snapshot.Metadata
	if absent, ok := SavedTrackedEdits(&m); !ok {
		return TrackedEdits{}, absent
	}
	origin, err := ResolveRecordedOrigin(*m.OriginURL, originBase)
	if err != nil {
		return TrackedEdits{}, err
	}
	dir, err := core.CreateOwnerOnlyTempDir("", "mj-tracked-*")
	if err != nil {
		return TrackedEdits{}, err
	}
	defer core.RemoveAllLeftover(dir, core.LeftoverScratch)
	if _, err := gitText(runner, dir, []string{"init", "--bare", "--object-format=" + m.ObjectFormat}); err != nil {
		return TrackedEdits{}, err
	}
	if snapshot.Pack != nil {
		if err := installSnapshotPack(runner, m.ObjectFormat, *snapshot.Pack, dir); err != nil {
			return TrackedEdits{}, err
		}
	}
	if _, err := SettleRecordedOrigin(runner, dir, origin); err != nil {
		return TrackedEdits{}, err
	}
	if len(alternates) > 0 {
		var paths strings.Builder
		for _, path := range alternates {
			if !filepath.IsAbs(path) {
				return TrackedEdits{}, fmt.Errorf("invalid alternate object directory %q", path)
			}
			path = filepath.ToSlash(path)
			if strings.ContainsAny(path, "\r\n") {
				// The file holds one path per line; Git reads a quoted entry back.
				path = string(gitQuoteCStyle([]byte(path)))
			}
			paths.WriteString(path)
			paths.WriteByte('\n')
		}
		if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(paths.String()), 0600); err != nil {
			return TrackedEdits{}, err
		}
	}
	if err := ensurePrerequisites(runner, dir, m.Prerequisites, fetch); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return TrackedEdits{}, err
		}
		return TrackedEdits{}, fmt.Errorf("%w: %w", ErrTrackedEditsPrerequisites, err)
	}
	return trackedTreeDiff(runner, dir, m.Head.Commit, *m.WorkingState)
}

func ensurePrerequisites(runner GitCommandRunner, dir string, prerequisites []string, fetch func(string, []string) error) error {
	if fetch == nil {
		return fetchPrerequisites(runner, dir, prerequisites)
	}
	missing, err := missingTips(runner, dir, prerequisites)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	if err := fetch(dir, missing); err != nil {
		return err
	}
	if missing, err = missingTips(runner, dir, prerequisites); err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("snapshot prerequisites are missing: %s; origin may have rewritten history", strings.Join(missing, ", "))
	}
	return nil
}

func trackedTreeDiff(runner GitCommandRunner, dir, head, work string) (TrackedEdits, error) {
	if !core.IsObjectID(head) || !core.IsObjectID(work) {
		return TrackedEdits{}, errors.New("invalid saved commit ID")
	}
	trees, err := gitText(runner, dir, []string{"rev-parse", work + "^2^{tree}", work + "^{tree}"})
	if err != nil {
		return TrackedEdits{}, err
	}
	ids := strings.Fields(trees)
	if len(ids) != 2 {
		return TrackedEdits{}, errors.New("missing saved index or worktree")
	}
	diff := func(flags ...string) ([]byte, error) {
		args := []string{"diff-tree", "-r", "--no-renames", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none"}
		args = append(args, flags...)
		return gitBytesOwned(runner, dir, append(args, head, work, "--"), "compare saved tracked files")
	}
	raw, err := diff("--raw", "-z")
	if err != nil {
		return TrackedEdits{}, err
	}
	records, err := diffRecords(raw)
	if err != nil {
		return TrackedEdits{}, err
	}
	result := TrackedEdits{StagingDiffers: ids[0] != ids[1]}
	for _, r := range records {
		if r.oldMode == "160000" || r.newMode == "160000" {
			return TrackedEdits{}, ErrTrackedEditsGitlink
		}
		// git apply treats a wrong executable bit as a warning, so a retry
		// could not tell a missing mode change from a restored one.
		if r.status == "M" && r.oldMode != r.newMode {
			return TrackedEdits{}, ErrTrackedEditsModeChange
		}
		result.Paths = append(result.Paths, TrackedEditPath{Path: string(r.path), Added: r.status == "A", Deleted: r.status == "D"})
	}
	result.Patch, err = diff("-p", "--binary", "--full-index", "--src-prefix=a/", "--dst-prefix=b/")
	return result, err
}
