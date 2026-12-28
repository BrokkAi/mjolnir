package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
)

const WorkerLaunchStateFile = core.WorkerLaunchStateFile

type LaunchState = launchfence.LaunchState

const (
	LaunchCutover  = launchfence.LaunchCutover
	LaunchPending  = launchfence.LaunchPending
	LaunchAccepted = launchfence.LaunchAccepted
	LaunchRevoked  = launchfence.LaunchRevoked
)

type LaunchRecord = launchfence.LaunchRecord

// PublishSettingsLaunch validates and applies settings during publication.
func PublishSettingsLaunch(root string, expectedRevision uint64, expectedState LaunchState, operationID, buildID string, input []byte, expectedDigest string) (LaunchResult, error) {
	if !ValidLaunchID(operationID) || buildID == "" {
		return "", errors.New("valid launch ID and build ID are required")
	}
	digest := sha256.Sum256(input)
	if hex.EncodeToString(digest[:]) != expectedDigest {
		return "", errors.New("worker settings digest mismatch")
	}
	var launch core.WorkerLaunchConfig
	if err := json.Unmarshal(input, &launch); err != nil {
		return "", fmt.Errorf("decode worker settings: %w", err)
	}
	return withLaunchLock(root, func(o *WorkerRootOwner) (LaunchResult, error) {
		record, err := ReadLaunchRecord(o.root)
		if err != nil {
			return "", err
		}
		if record.Revision != expectedRevision || record.State != expectedState {
			return LaunchUnexpectedRevision, nil
		}
		if record.OperationID == operationID {
			switch record.State {
			case LaunchPending:
				if record.BuildID != buildID {
					return "", errors.New("pending launch build changed")
				}
				return LaunchPublished, nil
			case LaunchAccepted:
				return LaunchAlreadyAccepted, nil
			case LaunchRevoked:
				return LaunchAlreadyRevoked, nil
			case LaunchCutover:
				return "", errors.New("cutover has a launch identity")
			}
		}
		if record.State == LaunchPending {
			return LaunchNeedsRevocation, nil
		}
		if record.Revision == math.MaxUint64 {
			return "", errors.New("launch revision exhausted")
		}
		settings := filepath.Join(o.root, core.FencedWorkerSettingsFile)
		if record.Revision == 0 {
			record.State = LaunchCutover
			if err := o.writeLaunchRecord(record); err != nil {
				return "", err
			}
			record.Revision++
		}
		if record.State == LaunchCutover {
			if err := cutoverLegacyLaunch(o.root); err != nil {
				return "", err
			}
		}
		var pending *core.PendingInPlaceReload
		if runtime.GOOS != "windows" {
			pending, err = readFencedReload(o.root)
			if err != nil {
				return "", err
			}
		}
		if pending != nil {
			if _, err := applyCommittedReloadIn(o.root, pending, retireAppliedCandidate, fencedReloadLayout, false); err != nil {
				return "", fmt.Errorf("finish committed reload: %w", err)
			}
			record.IncludedReloadID = pending.OperationID
		} else {
			// A committed reload stages its own profile and supersedes input.
			// A settings-only restart reuses the previous profile as-is.
			if err := clearUnusedClaudeLogin(o.root, &launch); err != nil {
				return "", fmt.Errorf("clear unused Claude login: %w", err)
			}
			if err := atomicPrivateWrite(settings, input); err != nil {
				return "", fmt.Errorf("apply worker settings: %w", err)
			}
		}
		body, err := core.ReadSharedFile(settings)
		if err != nil {
			return "", fmt.Errorf("read worker settings: %w", err)
		}
		bootInputs := filepath.Join(o.root, "worker-boot-"+operationID+".json")
		if err := atomicPrivateWrite(bootInputs, body); err != nil {
			return "", fmt.Errorf("snapshot worker settings: %w", err)
		}
		if err := sweepBootInputs(o.root, record.BootInputs, bootInputs); err != nil {
			return "", err
		}
		previousInputs := record.BootInputs
		// A predecessor is already accepted or revoked here, so it cannot
		// consume its snapshot again. Remove it before replacing the record
		// so a failed removal is retried instead of leaking one file per run.
		if previousInputs != "" && previousInputs != bootInputs {
			if err := os.Remove(previousInputs); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("remove prior worker boot inputs: %w", err)
			}
		}
		previousID := record.OperationID
		record.OperationID, record.State, record.BuildID, record.BootInputs = operationID, LaunchPending, buildID, bootInputs
		if err := o.writePublishedLaunch(record, previousID); err != nil {
			return "", err
		}
		if err := removeIncludedReload(o.root, record.IncludedReloadID); err != nil {
			return "", err
		}
		return LaunchPublished, nil
	})
}

func clearUnusedClaudeLogin(root string, launch *core.WorkerLaunchConfig) error {
	if launch.Harness != core.HarnessKindClaude || launch.HarnessHome == "" {
		return nil
	}
	target := core.ThisMachineOS()
	environment := core.LayerEnvironmentForTarget(nil, target, launch.TargetEnvironment, launch.Environment)
	if !core.ClaudeLaunchSkipsLogin(environment, target) {
		return nil
	}
	// Only the worker's own profile may be cleared. A legacy profile
	// link can point at the user's personal login.
	// Reject traversal before Abs cleans away parent components.
	if core.HasParentDirForSSH(target, root) || core.HasParentDirForSSH(target, launch.HarnessHome) {
		return nil
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	home, err := filepath.Abs(launch.HarnessHome)
	if err != nil {
		return err
	}
	dirs := []string{home}
	if !core.HostPathEqual(home, filepath.Join(root, "profile")) {
		workers, id := filepath.Dir(root), filepath.Base(root)
		if filepath.Base(workers) != "workers" || core.ValidateSessionID(id) != nil {
			return nil
		}
		if !core.HostPathEqual(home, filepath.Join(filepath.Dir(workers), "profiles", id)) {
			return nil
		}
		dirs = []string{filepath.Dir(home), home}
	}
	for _, dir := range dirs {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) || (err == nil && (!info.IsDir() || core.ModeIsLink(info.Mode()))) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	err = os.Remove(filepath.Join(home, launch.Harness.CredentialFileName()))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Keep the record's launch log until its replacement is durable. Sweep first
// so a failed removal is retried at the next publication.
func (o *WorkerRootOwner) writePublishedLaunch(record LaunchRecord, previousID string) error {
	if err := sweepLaunchLogs(o.root, record.OperationID, previousID); err != nil {
		return err
	}
	return o.writeLaunchRecord(record)
}

// ValidLaunchID reports whether id is a safe published launch identity.
func ValidLaunchID(id string) bool {
	if core.ValidCommandID(id) {
		return true
	}
	base, suffix, ok := strings.Cut(id, ".")
	if !ok || !core.ValidCommandID(base) {
		return false
	}
	n, err := strconv.ParseUint(suffix, 10, 64)
	return err == nil && n >= 2 && strconv.FormatUint(n, 10) == suffix
}

func readFencedReload(root string) (*core.PendingInPlaceReload, error) {
	data, err := core.ReadSharedFile(filepath.Join(root, core.FencedPendingReloadFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pending core.PendingInPlaceReload
	if err := json.Unmarshal(data, &pending); err != nil {
		return nil, fmt.Errorf("decode fenced reload: %w", err)
	}
	if pending.OperationID == "" {
		return nil, errors.New("fenced reload has no operation ID")
	}
	return &pending, nil
}

func removeIncludedReload(root, included string) error {
	if included == "" || runtime.GOOS == "windows" {
		return nil
	}
	pending, err := readFencedReload(root)
	if err != nil || pending == nil {
		return err
	}
	if pending.OperationID != included {
		return nil
	}
	if err := core.ValidateCandidateID(pending.CandidateID); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(root, core.FencedPendingReloadFile)); err != nil {
		return err
	}
	if err := core.SyncDirectory(root); err != nil {
		return err
	}
	candidates := filepath.Join(root, core.FencedReloadCandidatesDir)
	from := filepath.Join(candidates, pending.CandidateID)
	to := filepath.Join(candidates, retiredCandidateName(pending.CandidateID))
	if err := os.Rename(from, to); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("retire included reload candidate: %w", err)
	}
	if err := core.SyncDirectory(candidates); err != nil {
		return err
	}
	return nil
}

// FinishCutover completes an interrupted migration while holding the worker lock.
func FinishCutover(root string) (LaunchResult, error) {
	return withLaunchLock(root, func(_ *WorkerRootOwner) (LaunchResult, error) {
		return LaunchPublished, nil
	})
}

// SettleStandaloneRoot finishes a cutover before a separate worker command reads settings.
func SettleStandaloneRoot(root string) error {
	record, err := ReadLaunchRecord(root)
	if err != nil {
		return err
	}
	if record.State != LaunchCutover {
		return nil
	}
	result, err := FinishCutover(root)
	if err != nil {
		return err
	}
	if result != LaunchPublished {
		return fmt.Errorf("finish worker cutover: %s", result)
	}
	return nil
}

// cutoverLegacyLaunch leaves the old marker until its candidate is no longer
// available to an old worker and the old settings have been removed.
func cutoverLegacyLaunch(root string) error {
	legacyMarker := filepath.Join(root, core.PendingReloadFile)
	marker, err := core.ReadSharedFile(legacyMarker)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		var pending core.PendingInPlaceReload
		if err := json.Unmarshal(marker, &pending); err != nil {
			return fmt.Errorf("decode legacy reload: %w", err)
		}
		if err := core.ValidateCandidateID(pending.CandidateID); err != nil {
			return err
		}
		oldDir := filepath.Join(root, core.ReloadCandidatesDir)
		newDir := filepath.Join(root, core.FencedReloadCandidatesDir)
		if err := core.CreateOwnerOnlyDirectory(newDir); err != nil {
			return err
		}
		if err := core.SyncDirectory(root); err != nil {
			return err
		}
		oldCandidate := filepath.Join(oldDir, pending.CandidateID)
		newCandidate := filepath.Join(newDir, pending.CandidateID)
		if err := os.Rename(oldCandidate, newCandidate); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("move legacy reload candidate: %w", err)
			}
			if info, statErr := os.Stat(newCandidate); statErr != nil || !info.IsDir() {
				return fmt.Errorf("legacy reload candidate is missing: %w", err)
			}
		}
		if err := core.SyncDirectory(oldDir); err != nil {
			return err
		}
		if err := core.SyncDirectory(newDir); err != nil {
			return err
		}
		oldSettings := filepath.Join(newCandidate, "launch.json")
		newSettings := filepath.Join(newCandidate, core.FencedWorkerSettingsFile)
		if err := os.Rename(oldSettings, newSettings); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("move legacy reload settings: %w", err)
			}
			if _, statErr := os.Stat(newSettings); statErr != nil {
				return fmt.Errorf("legacy reload settings are missing: %w", err)
			}
		}
		if err := core.SyncDirectory(newCandidate); err != nil {
			return err
		}
		if err := atomicPrivateWrite(filepath.Join(root, core.FencedPendingReloadFile), marker); err != nil {
			return err
		}
	}
	legacy := filepath.Join(root, "launch.json")
	body, err := core.ReadSharedFile(legacy)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if err := atomicPrivateWrite(filepath.Join(root, core.FencedWorkerSettingsFile), body); err != nil {
			return err
		}
		if err := os.Remove(legacy); err != nil {
			return err
		}
	}
	// A previous attempt may have removed the old settings but crashed before
	// syncing that removal. It must be durable before removing the marker.
	if err := core.SyncDirectory(root); err != nil {
		return err
	}
	if err := os.Remove(legacyMarker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return core.SyncDirectory(root)
}

type LaunchResult string

const (
	LaunchPublished          LaunchResult = "published"
	LaunchOccupied           LaunchResult = "occupied"
	LaunchDidRevoke          LaunchResult = "revoked"
	LaunchDidAccept          LaunchResult = "accepted"
	LaunchAlreadyAccepted    LaunchResult = "already-accepted"
	LaunchAlreadyRevoked     LaunchResult = "already-revoked"
	LaunchUnexpectedRevision LaunchResult = "unexpected-revision"
	LaunchNeedsRevocation    LaunchResult = "needs-revocation"
)

// ReadLaunchRecord returns a zero record for a root without a launch.
func ReadLaunchRecord(root string) (LaunchRecord, error) {
	var record LaunchRecord
	body, err := core.ReadSharedFile(filepath.Join(root, WorkerLaunchStateFile))
	if errors.Is(err, os.ErrNotExist) {
		return record, nil
	}
	if err != nil {
		return record, err
	}
	if err = json.Unmarshal(body, &record); err != nil {
		return record, fmt.Errorf("decode launch state: %w", err)
	}
	if record.Revision == 0 {
		return record, errors.New("invalid launch state")
	}
	if record.OperationID == "" && record.State == LaunchCutover && record.BuildID == "" && record.BootInputs == "" {
		return record, nil
	}
	if record.OperationID == "" || (record.State != LaunchPending && record.State != LaunchAccepted && record.State != LaunchRevoked) || record.BuildID == "" || record.BootInputs == "" {
		return record, errors.New("invalid launch state")
	}
	return record, nil
}

func (o *WorkerRootOwner) writeLaunchRecord(record LaunchRecord) error {
	if o.file == nil {
		return errors.New("worker root lock not held")
	}
	if record.Revision == math.MaxUint64 {
		return errors.New("launch revision exhausted")
	}
	record.Revision++
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return core.AtomicWriteExisting(filepath.Join(o.root, WorkerLaunchStateFile), body)
}

// AdvanceSettingsRevision invalidates publication requests formed before a
// running worker changes its current settings. The worker keeps root.lock;
// this mutex serializes record changes inside that worker process.
func (o *WorkerRootOwner) AdvanceSettingsRevision() error {
	return o.advanceSettingsRevision("")
}

func (o *WorkerRootOwner) advanceSettingsRevision(includedReloadID string) error {
	o.launchMu.Lock()
	defer o.launchMu.Unlock()
	if o.file == nil {
		return errors.New("worker root lock not held")
	}
	record, err := ReadLaunchRecord(o.root)
	if err != nil {
		return err
	}
	if record.State != LaunchAccepted {
		return errors.New("worker launch is not accepted")
	}
	if includedReloadID != "" {
		record.IncludedReloadID = includedReloadID
	}
	return o.writeLaunchRecord(record)
}
func withLaunchLock(root string, action func(*WorkerRootOwner) (LaunchResult, error)) (LaunchResult, error) {
	result, err := acquireWorkerRoot(root, true)
	if err != nil {
		return "", err
	}
	if result.status != rootOwnerAcquired {
		return LaunchOccupied, nil
	}
	defer result.owner.Release()
	if err := result.owner.finishRootReset(); err != nil {
		return "", err
	}
	record, err := ReadLaunchRecord(root)
	if err != nil {
		return "", err
	}
	if record.State == LaunchCutover {
		if err := cutoverLegacyLaunch(root); err != nil {
			return "", err
		}
	}
	if err := removeIncludedReload(root, record.IncludedReloadID); err != nil {
		return "", err
	}
	return action(result.owner)
}

// RevokeLaunch fences the observed revision, revoking a pending launch.
func RevokeLaunch(root string, expectedRevision uint64, expectedState LaunchState, operationID string) (LaunchResult, error) {
	return withLaunchLock(root, func(o *WorkerRootOwner) (LaunchResult, error) {
		record, err := ReadLaunchRecord(o.root)
		if err != nil {
			return "", err
		}
		if record.Revision != expectedRevision || record.State != expectedState || record.OperationID != operationID {
			return LaunchUnexpectedRevision, nil
		}
		var result LaunchResult
		switch record.State {
		case LaunchAccepted:
			result = LaunchAlreadyAccepted
		case LaunchRevoked:
			result = LaunchAlreadyRevoked
		case LaunchPending:
			record.State = LaunchRevoked
			result = LaunchDidRevoke
		case "", LaunchCutover:
			record.State = LaunchCutover
			result = LaunchDidRevoke
		default:
			return LaunchUnexpectedRevision, nil
		}
		if err := o.writeLaunchRecord(record); err != nil {
			return "", err
		}
		if record.State == LaunchCutover {
			if err := cutoverLegacyLaunch(o.root); err != nil {
				return "", err
			}
		}
		return result, nil
	})
}

// AcceptLaunch compares the boot inputs while holding the root lock, which remains held.
func (o *WorkerRootOwner) AcceptLaunch(expectedRevision uint64, operationID, buildID, inputs string) (LaunchResult, error) {
	if o.file == nil {
		return "", errors.New("worker root lock not held")
	}
	if _, err := os.Lstat(filepath.Join(o.root, resetRecordFile)); err == nil {
		return LaunchUnexpectedRevision, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	record, err := ReadLaunchRecord(o.root)
	if err != nil {
		return "", err
	}
	if record.Revision != expectedRevision || record.OperationID != operationID || record.State != LaunchPending || record.BuildID != buildID || record.BootInputs != inputs {
		return LaunchUnexpectedRevision, nil
	}
	record.State = LaunchAccepted
	if err := o.writeLaunchRecord(record); err != nil {
		return "", err
	}
	return LaunchDidAccept, nil
}
