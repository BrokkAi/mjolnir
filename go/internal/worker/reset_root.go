package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const resetRecordFile = "worker-reset.json"

// RootReset describes the files to clear while preserving the root's fence.
type RootReset struct {
	Mode                string      `json:"mode"`
	PreviousProfileRoot string      `json:"previous_profile_root,omitempty"`
	ExpectedRevision    uint64      `json:"expected_revision"`
	ExpectedState       LaunchState `json:"expected_state"`
	ResetRevision       uint64      `json:"reset_revision"`
}

// ResetRoot records a resumable reset and performs it under the root lock.
func ResetRoot(root string, reset RootReset) (LaunchResult, error) {
	if reset.Mode != "fresh" && reset.Mode != "retain" && reset.Mode != "replace" {
		return "", errors.New("unknown worker root reset mode")
	}
	return withLaunchLock(root, func(owner *WorkerRootOwner) (LaunchResult, error) {
		if err := owner.finishRootReset(); err != nil {
			return "", err
		}
		record, err := ReadLaunchRecord(owner.root)
		if err != nil {
			return "", err
		}
		if record.Revision != reset.ExpectedRevision || record.State != reset.ExpectedState {
			return LaunchUnexpectedRevision, nil
		}
		if record.Revision == math.MaxUint64 {
			return "", errors.New("launch revision exhausted")
		}
		reset.ResetRevision = record.Revision + 1
		if reset.Mode == "replace" {
			if reset.PreviousProfileRoot == "" {
				return "", errors.New("previous profile root is required")
			}
			profile, err := filepath.Abs(reset.PreviousProfileRoot)
			if err != nil {
				return "", err
			}
			rel, err := filepath.Rel(profile, owner.root)
			if err != nil {
				return "", err
			}
			if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
				return "", errors.New("profile root contains worker root")
			}
			reset.PreviousProfileRoot = profile
		}
		data, err := json.Marshal(reset)
		if err != nil {
			return "", err
		}
		if err := core.AtomicWriteExisting(filepath.Join(owner.root, resetRecordFile), data); err != nil {
			return "", err
		}
		if err := owner.finishRootReset(); err != nil {
			return "", err
		}
		return LaunchDidRevoke, nil
	})
}

// finishRootReset runs before publication as well as during reset, so a crash
// cannot expose a partly cleared root to a later launch.
func (o *WorkerRootOwner) finishRootReset() error {
	path := filepath.Join(o.root, resetRecordFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var reset RootReset
	if err := json.Unmarshal(data, &reset); err != nil {
		return fmt.Errorf("read worker reset: %w", err)
	}
	record, err := ReadLaunchRecord(o.root)
	if err != nil {
		return err
	}
	if reset.ResetRevision == 0 || reset.ResetRevision-1 != reset.ExpectedRevision {
		return errors.New("invalid worker reset revision")
	}
	state := reset.ExpectedState
	if reset.ExpectedRevision == 0 {
		state = LaunchCutover
	} else if state == LaunchPending {
		state = LaunchRevoked
	}
	switch {
	case record.Revision == reset.ExpectedRevision && record.State == reset.ExpectedState:
		record.State = state
		if err := o.writeLaunchRecord(record); err != nil {
			return err
		}
	case record.Revision == reset.ResetRevision && record.State == state:
		// The reset wrote its fence before interruption.
	default:
		return errors.New("worker reset launch revision changed")
	}
	if err := cutoverLegacyLaunch(o.root); err != nil {
		return err
	}
	if reset.Mode == "replace" {
		// The replacement harness supersedes a reload the previous worker
		// committed but never applied: publication must write the settings
		// the restore sends, not roll that reload forward. The marker goes
		// first, so a crash cannot leave it pointing at a retired candidate.
		if err := os.Remove(filepath.Join(o.root, fencedReloadLayout.pending)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := core.SyncDirectory(o.root); err != nil {
			return err
		}
		retireAbandonedCandidatesIn(o.root, fencedReloadLayout)
	}
	artifacts := core.RelayRootArtifacts
	if reset.Mode == "replace" {
		artifacts = core.RelayRootDurableArtifacts
	}
	for _, name := range artifacts {
		if err := os.RemoveAll(filepath.Join(o.root, name)); err != nil {
			return err
		}
	}
	switch reset.Mode {
	case "fresh":
		profile := filepath.Join(o.root, "profile")
		info, err := os.Lstat(profile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(profile); err != nil {
				return err
			}
		}
	case "retain", "replace":
		names := []string{"ownership.json"}
		if reset.Mode == "retain" {
			names = append(names, core.NativeSessionIdentityFile)
		}
		for _, name := range names {
			if err := os.RemoveAll(filepath.Join(o.root, name)); err != nil {
				return err
			}
		}
		if reset.Mode == "replace" {
			if err := os.RemoveAll(reset.PreviousProfileRoot); err != nil {
				return err
			}
		}
	default:
		return errors.New("unknown worker root reset mode")
	}
	return os.Remove(path)
}
