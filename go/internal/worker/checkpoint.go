// Port of mj-worker/src/checkpoint.rs.

// Target checkpoint command entrypoints.

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// checkpointNativeState is the worker's native checkpoint state: Codex goal
// accounting, which Codex stores outside its rollouts.
type checkpointNativeState struct{}

var _ checkpoint.NativeCheckpointState = checkpointNativeState{}

func (checkpointNativeState) Collect(session *core.SessionManifest, home string) ([]core.NativeArtifact, error) {
	if session.HarnessKind != core.HarnessKindCodex {
		return []core.NativeArtifact{}, nil
	}
	artifact, ok, err := codexGoalCollect(home, session.NativeSessionID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []core.NativeArtifact{}, nil
	}
	return []core.NativeArtifact{artifact}, nil
}

func (checkpointNativeState) RestoreMissing(session *core.SessionManifest, home string, path string, data []byte) (changed bool, handled bool, err error) {
	if !codexGoalIsArtifact(path) {
		return false, false, nil
	}
	if session.HarnessKind != core.HarnessKindCodex {
		return false, false, errors.New("goal artifact belongs to a non-Codex session")
	}
	changed, err = codexGoalRestoreMissing(home, session.NativeSessionID, path, data)
	if err != nil {
		return false, false, err
	}
	return changed, true, nil
}

func (checkpointNativeState) Restore(session *core.SessionManifest, home string, path string, data []byte) (bool, error) {
	if !codexGoalIsArtifact(path) {
		return false, nil
	}
	if session.HarnessKind != core.HarnessKindCodex {
		return false, errors.New("goal artifact belongs to a non-Codex session")
	}
	if err := codexGoalRestore(home, session.NativeSessionID, path, data); err != nil {
		return false, err
	}
	return true, nil
}

func exportCheckpoint(spec *checkpoint.CheckpointExportSpec) (checkpoint.TargetCheckpoint, error) {
	root, err := checkpoint.ResolveTargetPath(spec.RelayRoot)
	if err != nil {
		return checkpoint.TargetCheckpoint{}, err
	}
	if err := SettleStandaloneRoot(root); err != nil {
		return checkpoint.TargetCheckpoint{}, err
	}
	return checkpoint.ExportCheckpointWithNativeState(spec, checkpoint.SystemGit{}, checkpointNativeState{})
}

// ExportFromSpecFile is the hidden target CLI entry point:
// `mj worker export-checkpoint --spec PATH|-`.
func ExportFromSpecFile(path string) (checkpoint.TargetCheckpoint, error) {
	if path == checkpoint.ExportSpecStdin {
		return ExportFromSpecReader(os.Stdin)
	}
	spec, err := checkpoint.CheckpointExportSpecRead(path)
	if err != nil {
		return checkpoint.TargetCheckpoint{}, err
	}
	return exportCheckpoint(&spec)
}

func ExportFromSpecReader(reader io.Reader) (checkpoint.TargetCheckpoint, error) {
	spec, err := checkpoint.CheckpointExportSpecReadFrom(reader)
	if err != nil {
		return checkpoint.TargetCheckpoint{}, err
	}
	return exportCheckpoint(&spec)
}

// ResolveSuspendBlockersFromSpecFile is the hidden target CLI entry point
// `mj worker resolve-suspend-blockers --spec PATH|-`.
func ResolveSuspendBlockersFromSpecFile(path string) (core.WorkerResolveBlockersResult, error) {
	var spec core.WorkerResolveBlockersSpec
	if path == checkpoint.ExportSpecStdin {
		read, err := checkpoint.ReadJSONFrom[core.WorkerResolveBlockersSpec](os.Stdin, "resolve suspend blockers spec")
		if err != nil {
			return core.WorkerResolveBlockersResult{}, err
		}
		spec = read
	} else {
		body, err := os.ReadFile(path)
		if err != nil {
			return core.WorkerResolveBlockersResult{}, err
		}
		if err := json.Unmarshal(body, &spec); err != nil {
			return core.WorkerResolveBlockersResult{}, err
		}
	}
	return checkpoint.ResolveWorkerSuspendBlockers(checkpoint.SystemGit{}, &spec)
}

// SuspendPreflightFromSpecFile is the hidden target CLI entry point:
// `mj worker suspend-preflight --spec PATH|-`.
func SuspendPreflightFromSpecFile(path string) (core.WorkerSuspendPreflightResult, error) {
	var spec core.WorkerSuspendPreflightSpec
	if path == checkpoint.ExportSpecStdin {
		read, err := checkpoint.ReadJSONFrom[core.WorkerSuspendPreflightSpec](os.Stdin, "suspend preflight spec")
		if err != nil {
			return core.WorkerSuspendPreflightResult{}, err
		}
		spec = read
	} else {
		body, err := os.ReadFile(path)
		if err != nil {
			return core.WorkerSuspendPreflightResult{}, fmt.Errorf("read suspend preflight spec %s: %w", path, err)
		}
		if err := json.Unmarshal(body, &spec); err != nil {
			return core.WorkerSuspendPreflightResult{}, fmt.Errorf("decode suspend preflight spec: %w", err)
		}
	}
	return checkpoint.SuspendPreflight(&spec, checkpoint.SystemGit{})
}

func CaptureFromSpecReader(reader io.Reader) (checkpoint.CapturedCheckpoint, error) {
	spec, err := checkpoint.ReadJSONFrom[checkpoint.CheckpointCaptureSpec](reader, "checkpoint capture spec")
	if err != nil {
		return checkpoint.CapturedCheckpoint{}, err
	}
	root, err := checkpoint.ResolveTargetPath(spec.RelayRoot)
	if err != nil {
		return checkpoint.CapturedCheckpoint{}, err
	}
	if err := SettleStandaloneRoot(root); err != nil {
		return checkpoint.CapturedCheckpoint{}, err
	}
	return checkpoint.CaptureCheckpointWithNativeState(&spec, checkpoint.SystemGit{}, checkpointNativeState{})
}

func PackFromSpecReader(reader io.Reader) (checkpoint.TargetCheckpoint, error) {
	spec, err := checkpoint.ReadJSONFrom[checkpoint.CheckpointPackSpec](reader, "checkpoint pack spec")
	if err != nil {
		return checkpoint.TargetCheckpoint{}, err
	}
	return checkpoint.PackCheckpoint(&spec)
}

// DiscardQueuedPromptsBeforeStart discards the queue of a stopped worker.
// The root lock excludes a live worker; the relay's preservation mode never
// promotes accepted work while this command journals its queue disposition.
func DiscardQueuedPromptsBeforeStart(root, sessionID, commandID string) error {
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		return err
	}
	defer owner.Release()
	return durableRelayDiscardQueuedPromptsBeforeStart(root, sessionID, commandID)
}

// RestoreCheckoutFromSpecFile reconstructs checkouts in private staging and
// publishes each one only where no directory has appeared since, then prints
// `{"published": <bool>}`.
func RestoreCheckoutFromSpecFile(path string) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var spec checkpoint.CheckoutRecoverySpec
	if err := json.Unmarshal(body, &spec); err != nil {
		return err
	}
	if spec.Version != 1 || !spec.Restore.RestoreRepositories || spec.Restore.RestoreNative {
		return errors.New("unsupported checkout recovery specification")
	}
	for _, field := range []*string{
		&spec.Restore.ArchivePath, &spec.Restore.WorkspaceRoot,
		&spec.StagedCheckout, &spec.DestinationCheckout, &spec.StagingRoot,
	} {
		if *field, err = checkpoint.ResolveTargetPath(*field); err != nil {
			return err
		}
	}
	publications := []checkpoint.CheckoutRecoveryPublication{{
		StagedCheckout:      spec.StagedCheckout,
		DestinationCheckout: spec.DestinationCheckout,
	}}
	for _, publication := range spec.AdditionalCheckouts {
		if publication.StagedCheckout, err = checkpoint.ResolveTargetPath(publication.StagedCheckout); err != nil {
			return err
		}
		if publication.DestinationCheckout, err = checkpoint.ResolveTargetPath(publication.DestinationCheckout); err != nil {
			return err
		}
		publications = append(publications, publication)
	}
	missing := false
	for _, publication := range publications {
		exists, err := pathTryExists(publication.DestinationCheckout)
		if err != nil {
			return err
		}
		if !exists {
			if info, err := os.Stat(publication.StagedCheckout); err != nil || !info.IsDir() {
				return errors.New("staged checkout is missing")
			}
			missing = true
		}
	}
	ready := filepath.Join(spec.StagingRoot, ".mj-checkouts-restored")
	readyExists, err := pathTryExists(ready)
	if err != nil {
		return err
	}
	if missing && !readyExists {
		if err := checkpoint.RestoreRepositories(spec.Restore.ArchivePath, spec.Restore.WorkspaceRoot, checkpoint.SystemGit{}); err != nil {
			return err
		}
		if err := core.AtomicWrite(ready, []byte(spec.CheckpointSha256)); err != nil {
			return err
		}
	}
	if readyExists, err = pathTryExists(ready); err != nil {
		return err
	}
	if readyExists {
		recorded, err := os.ReadFile(ready)
		if err != nil {
			return err
		}
		if !utf8.Valid(recorded) {
			return errors.New("stream did not contain valid UTF-8")
		}
		if string(recorded) != spec.CheckpointSha256 {
			return errors.New("staged checkout recovery identity changed")
		}
	}
	published := false
	for index, publication := range publications {
		// Recorded before the rename, so a retry after an interruption
		// between the rename and the repair still knows the destination is
		// the staged checkout, and a destination that was already there is
		// never touched.
		publishing := filepath.Join(spec.StagingRoot, fmt.Sprintf(".mj-checkout-publishing-%d", index))
		exists, err := pathTryExists(publication.DestinationCheckout)
		if err != nil {
			return err
		}
		if !exists {
			if err := os.MkdirAll(filepath.Dir(publication.DestinationCheckout), 0o777); err != nil {
				return err
			}
			if err := core.AtomicWrite(publishing, nil); err != nil {
				return err
			}
			renamed, err := renameDirectoryWithoutReplacement(publication.StagedCheckout, publication.DestinationCheckout)
			if err != nil {
				return err
			}
			published = published || renamed
		}
		// A refused rename leaves the staged checkout in staging.
		marked, err := pathTryExists(publishing)
		if err != nil {
			return err
		}
		staged, err := pathTryExists(publication.StagedCheckout)
		if err != nil {
			return err
		}
		if marked && !staged {
			if err := checkpoint.RepairRelocatedCheckout(checkpoint.SystemGit{}, publication.StagedCheckout, publication.DestinationCheckout); err != nil {
				return fmt.Errorf("repair published checkout: %w", err)
			}
		}
	}
	fmt.Printf("{\"published\":%t}\n", published)
	return nil
}

// RestoreMissingFromSpecFile restores the native state and relay of a parent
// checkpoint where they are missing, then prints the outcome as JSON. seedPath
// names the current relay seed, when there is one.
func RestoreMissingFromSpecFile(path string, seedPath *string) error {
	spec, err := readRestoreSpec(path)
	if err != nil {
		return err
	}
	if err := SettleStandaloneRoot(spec.RelayRoot); err != nil {
		return err
	}
	owner, err := WorkerRootOwnerAcquire(spec.RelayRoot)
	if err != nil {
		return err
	}
	defer owner.Release()
	var seed *core.RestoredRelaySeed
	if seedPath != nil {
		body, err := os.ReadFile(*seedPath)
		if err != nil {
			return err
		}
		var decoded core.RestoredRelaySeed
		if err := json.Unmarshal(body, &decoded); err != nil {
			return err
		}
		seed = &decoded
	}
	outcome, err := checkpoint.RestoreMissingParentCheckpoint(&spec, checkpointNativeState{}, seed)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(outcome)
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	return nil
}

// RestoreFromSpecFile restores a whole checkpoint, then prints the outcome as
// JSON.
func RestoreFromSpecFile(path string) error {
	spec, err := readRestoreSpec(path)
	if err != nil {
		return err
	}
	if err := SettleStandaloneRoot(spec.RelayRoot); err != nil {
		return err
	}
	notices, err := checkpoint.RestoreCheckpointWithNotices(&spec, checkpoint.SystemGit{}, checkpointNativeState{})
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(checkpoint.RestoreCheckpointOutcome{Notices: notices})
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	return nil
}

// readRestoreSpec reads the restore spec from path, or from standard input
// for `-`.
func readRestoreSpec(path string) (checkpoint.CheckpointRestoreSpec, error) {
	if path == checkpoint.ExportSpecStdin {
		return readRestoreSpecFrom(os.Stdin)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return checkpoint.CheckpointRestoreSpec{}, fmt.Errorf("read checkpoint restore spec %s: %w", path, err)
	}
	var spec checkpoint.CheckpointRestoreSpec
	if err := json.Unmarshal(body, &spec); err != nil {
		return checkpoint.CheckpointRestoreSpec{}, fmt.Errorf("parse checkpoint restore spec %s: %w", path, err)
	}
	return resolveRestoreSpec(spec)
}

func readRestoreSpecFrom(reader io.Reader) (checkpoint.CheckpointRestoreSpec, error) {
	spec, err := checkpoint.ReadJSONFrom[checkpoint.CheckpointRestoreSpec](reader, "checkpoint restore spec")
	if err != nil {
		return checkpoint.CheckpointRestoreSpec{}, err
	}
	return resolveRestoreSpec(spec)
}

func resolveRestoreSpec(spec checkpoint.CheckpointRestoreSpec) (checkpoint.CheckpointRestoreSpec, error) {
	var err error
	for _, field := range []*string{&spec.ArchivePath, &spec.WorkspaceRoot, &spec.RelayRoot, &spec.HarnessHome} {
		if *field, err = checkpoint.ResolveTargetPath(*field); err != nil {
			return checkpoint.CheckpointRestoreSpec{}, err
		}
	}
	return spec, nil
}

// RestoreKeepS3Command reads a private restore specification and applies it.
func RestoreKeepS3Command(ctx context.Context, specPath string) error {
	var reader io.Reader = os.Stdin
	if specPath != "-" {
		f, err := os.Open(specPath)
		if err != nil {
			return fmt.Errorf("open keep restore spec: %w", err)
		}
		defer func() { _ = f.Close() }()
		reader = f
	}
	var spec checkpoint.KeepS3RestoreSpec
	if err := json.NewDecoder(reader).Decode(&spec); err != nil {
		return errors.New("invalid keep restore spec")
	}
	return checkpoint.RestoreKeepS3(ctx, &spec, nil)
}
