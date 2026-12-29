// Port of mj-checkpoint/src/checkpoint/capture.rs.

package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
)

// CheckpointCaptureTemporaryPrefix identifies scratch directories for leftover cleanup.
const CheckpointCaptureTemporaryPrefix = ".checkpoint-capture-"

// checkpointReportSource is one report root and the prefix its files take
// in the archive (a Rust (PathBuf, PathBuf) pair, ordered root first).
type checkpointReportSource struct {
	root   string
	prefix string
}

func checkpointReportSources(ctx context.Context, workspaceRoot string, directories *[]string) ([]checkpointReportSource, error) {
	var roots []checkpointReportSource
	if directories == nil {
		roots = append(roots, checkpointReportSource{root: core.Join(workspaceRoot, core.ReportRootDir), prefix: ""})
	} else {
		children := map[string]bool{}
		for _, directory := range *directories {
			directory, err := ResolveTargetPath(directory)
			if err != nil {
				return nil, err
			}
			child, ok := checkpointFileName(directory)
			if !ok {
				return nil, errors.New("report directory has no child id")
			}
			if err := ValidateComponent(checkpointLossy([]byte(child)), "report child id"); err != nil {
				return nil, err
			}
			if children[child] {
				return nil, errors.New("duplicate child report directory")
			}
			children[child] = true
			roots = append(roots, checkpointReportSource{root: directory, prefix: child})
		}
	}
	existing := roots[:0]
	for _, source := range roots {
		info, err := os.Lstat(source.root)
		if err == nil && info.IsDir() {
			existing = append(existing, source)
		}
		if err := core.LiveSyncProgress(ctx); err != nil {
			return nil, err
		}
	}
	roots = existing
	slices.SortStableFunc(roots, func(left, right checkpointReportSource) int {
		if order := checkpointPathCompare(left.root, right.root); order != 0 {
			return order
		}
		return checkpointPathCompare(left.prefix, right.prefix)
	})
	return roots, nil
}

// collectSubagentReports returns the newest regular report files that fit,
// plus metadata about the files left out.
func collectSubagentReports(ctx context.Context, workspaceRoot string, reportDirectories *[]string) ([]core.NativeArtifact, CheckpointReportOmissions, error) {
	roots, err := checkpointReportSources(ctx, workspaceRoot, reportDirectories)
	if err != nil {
		return nil, CheckpointReportOmissions{}, err
	}
	type reportFile struct {
		modified time.Time
		size     uint64
		path     string
		relative string
	}
	type pendingDirectory struct {
		directory string
		root      string
		prefix    string
	}
	var files []reportFile
	directories := map[string]uint64{}
	pending := make([]pendingDirectory, 0, len(roots))
	for _, source := range roots {
		pending = append(pending, pendingDirectory{directory: source.root, root: source.root, prefix: source.prefix})
	}
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, CheckpointReportOmissions{}, err
		}
		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entries, err := os.ReadDir(next.directory)
		if err != nil {
			return nil, CheckpointReportOmissions{}, fmt.Errorf("scan sub-agent reports %s: %w", next.directory, err)
		}
		for _, entry := range entries {
			path := core.Join(next.directory, entry.Name())
			info, err := os.Lstat(path)
			if err != nil {
				return nil, CheckpointReportOmissions{}, err
			}
			if err := core.LiveSyncProgress(ctx); err != nil {
				return nil, CheckpointReportOmissions{}, err
			}
			if info.IsDir() {
				pending = append(pending, pendingDirectory{directory: path, root: next.root, prefix: next.prefix})
			} else if info.Mode().IsRegular() {
				stripped, ok := checkpointStripPrefix(path, next.root)
				if !ok {
					return nil, CheckpointReportOmissions{}, fmt.Errorf("report escaped its root: %w", errCheckpointPrefixNotFound)
				}
				relative := core.Join(next.prefix, stripped)
				if parent, ok := checkpointParent(relative); ok && parent != "" {
					child := checkpointLossy([]byte(checkpointComponents(relative)[0].text))
					directories[child] = core.SaturatingAddUint64(directories[child], uint64(info.Size()))
				}
				files = append(files, reportFile{modified: info.ModTime(), size: uint64(info.Size()), path: path, relative: relative})
			}
		}
	}
	slices.SortStableFunc(files, func(left, right reportFile) int {
		if order := right.modified.Compare(left.modified); order != 0 {
			return order
		}
		return checkpointPathCompare(left.path, right.path)
	})
	var total uint64
	artifacts := []core.NativeArtifact{}
	var omitted CheckpointReportOmissions
	for _, report := range files {
		if err := ctx.Err(); err != nil {
			return nil, CheckpointReportOmissions{}, err
		}
		if core.SaturatingAddUint64(total, report.size) > core.MaxCheckpointReportBytes {
			omitted.Files++
			omitted.Bytes = core.SaturatingAddUint64(omitted.Bytes, report.size)
			continue
		}
		data, grown, err := readSubagentReport(ctx, report.path, core.MaxCheckpointReportBytes-total+1, total)
		if err != nil {
			return nil, CheckpointReportOmissions{}, err
		}
		// Files can grow while prestaging without a barrier. Apply the bound
		// to the actual bytes too, rather than sealing an oversized
		// generation.
		if grown != nil {
			omitted.Files++
			omitted.Bytes = core.SaturatingAddUint64(omitted.Bytes, *grown)
			continue
		}
		total += uint64(len(data))
		artifacts = append(artifacts, core.NativeArtifact{
			RelativePath: core.Join(core.ArchiveReportDir, report.relative),
			Data:         core.NativeArtifactDataBytes(data),
			Mode:         0o600,
		})
	}
	if omitted.Files > 0 {
		omitted.LargestDirectories = make([]CheckpointReportDirectory, 0, len(directories))
		for childID, bytes := range directories {
			omitted.LargestDirectories = append(omitted.LargestDirectories, CheckpointReportDirectory{ChildID: childID, Bytes: bytes})
		}
		slices.SortStableFunc(omitted.LargestDirectories, func(a, b CheckpointReportDirectory) int {
			if a.Bytes != b.Bytes {
				if b.Bytes < a.Bytes {
					return -1
				}
				return 1
			}
			return strings.Compare(a.ChildID, b.ChildID)
		})
		if len(omitted.LargestDirectories) > 3 {
			omitted.LargestDirectories = omitted.LargestDirectories[:3]
		}
	}
	return artifacts, omitted, nil
}

// readSubagentReport reads at most limit bytes of the report at path. When
// the bytes read no longer fit after total, it returns the file's current
// size as grown instead of the data.
func readSubagentReport(ctx context.Context, path string, limit uint64, total uint64) (data []byte, grown *uint64, err error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open sub-agent report %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	reader := io.Reader(file)
	if limit <= math.MaxInt64 {
		reader = io.LimitReader(file, int64(limit))
	}
	data, err = io.ReadAll(core.LiveSyncReader(ctx, reader))
	if err != nil {
		return nil, nil, fmt.Errorf("read sub-agent report %s: %w", path, err)
	}
	if core.SaturatingAddUint64(total, uint64(len(data))) > core.MaxCheckpointReportBytes {
		info, err := file.Stat()
		if err != nil {
			return nil, nil, fmt.Errorf("inspect growing report %s: %w", path, err)
		}
		size := uint64(info.Size())
		return nil, &size, nil
	}
	return data, nil, nil
}

// ExportCheckpoint builds legacy archive fixtures shared by restore and transfer tests.
func ExportCheckpoint(spec *CheckpointExportSpec) (TargetCheckpoint, error) {
	return ExportCheckpointWithGit(spec, &SystemGit{})
}

func ExportCheckpointWithGit(spec *CheckpointExportSpec, git GitCommandRunner) (TargetCheckpoint, error) {
	return ExportCheckpointWithNativeState(spec, git, noNativeCheckpointState{})
}

func ExportCheckpointWithNativeState(spec *CheckpointExportSpec, git GitCommandRunner, nativeState NativeCheckpointState) (TargetCheckpoint, error) {
	protocolVersion := CheckpointRepositoryCaptureExportProtocolVersion(spec.Repositories)
	if spec.ProtocolVersion != protocolVersion {
		return TargetCheckpoint{}, fmt.Errorf("unsupported checkpoint export protocol version %d; worker supports %d",
			spec.ProtocolVersion, protocolVersion)
	}
	relayRoot, err := ResolveTargetPath(spec.RelayRoot)
	if err != nil {
		return TargetCheckpoint{}, err
	}
	requestedHome, err := ResolveTargetPath(spec.HarnessHome)
	if err != nil {
		return TargetCheckpoint{}, err
	}
	harnessHome, err := CheckpointHarnessHome(relayRoot, requestedHome)
	if err != nil {
		return TargetCheckpoint{}, err
	}
	workspaceRoot, err := ResolveTargetPath(spec.WorkspaceRoot)
	if err != nil {
		return TargetCheckpoint{}, err
	}
	outputPath, err := ResolveTargetPath(spec.OutputPath)
	if err != nil {
		return TargetCheckpoint{}, err
	}
	if err := spec.CanonicalSession.Validate(); err != nil {
		return TargetCheckpoint{}, err
	}
	if err := validateCheckpointSource(&spec.Session, relayRoot, harnessHome, workspaceRoot, spec.Repositories); err != nil {
		return TargetCheckpoint{}, err
	}
	eventFrontier := spec.CanonicalSession.EventFrontier
	eventFrontierDigest := spec.CanonicalSession.EventFrontierDigest
	// A native session that never received a prompt legitimately has no
	// harness artifacts yet; requiring them would make an unused session, or
	// one just replaced by `/clear`, impossible to close cleanly (R4-5).
	allowEmptyNative := CurrentNativeSessionIsUnused(&spec.CanonicalSession, &spec.Session.NativeSessionID)
	nativeArtifacts, err := collectCheckpointNativeArtifacts(
		&spec.Session,
		relayRoot,
		harnessHome,
		workspaceRoot,
		spec.ReportDirectories,
		allowEmptyNative,
		nativeState,
	)
	if err != nil {
		return TargetCheckpoint{}, err
	}
	// The barrier stops dispatch, but a harness can still finish an async
	// native write. Own the captured bytes before repository collection and
	// ZIP planning.
	parent, ok := checkpointParent(outputPath)
	if !ok {
		return TargetCheckpoint{}, errors.New("checkpoint archive has no parent")
	}
	if !checkpointPathStartsWith(parent, relayRoot) {
		return TargetCheckpoint{}, errors.New("checkpoint archive must be beneath relay root")
	}
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return TargetCheckpoint{}, err
	}
	nativeSnapshot, err := os.MkdirTemp(parent, CheckpointCaptureTemporaryPrefix+"*")
	if err != nil {
		return TargetCheckpoint{}, err
	}
	defer core.RemoveAllLeftover(nativeSnapshot, core.LeftoverScratch)
	for index := range nativeArtifacts {
		artifact := &nativeArtifacts[index]
		if _, ok := artifact.Data.(core.NativeArtifactDataFile); !ok {
			continue
		}
		relative := strconv.Itoa(index)
		reader, err := artifact.Reader()
		if err != nil {
			return TargetCheckpoint{}, err
		}
		_, err = writePrivateReader(nativeSnapshot, relative, reader, 0o600)
		reader.Close()
		if err != nil {
			return TargetCheckpoint{}, err
		}
		artifact.Data = core.NativeArtifactDataFile(core.Join(nativeSnapshot, relative))
	}
	if slices.ContainsFunc(spec.Repositories, func(repository CheckpointRepositorySpec) bool {
		return repository.Capture.Equal(CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureOriginDelta})
	}) {
		if err := verifyOriginDeltaCaptureScope(relayRoot, workspaceRoot, spec.Session.ID, spec.Repositories, git); err != nil {
			return TargetCheckpoint{}, err
		}
	}
	repositories, err := collectCheckpointRepositoriesWithPolicy(workspaceRoot, spec.Repositories, git,
		&spec.Session.ID, nativeSnapshot, UntrackedFilesInclude, &spec.Consent)
	if err != nil {
		return TargetCheckpoint{}, err
	}
	sha, archiveManifest, err := writeArchiveHashedRepositoryPayloads(
		outputPath,
		&spec.Session,
		&spec.Target,
		&spec.Bundle,
		&spec.CanonicalSession,
		nativeArtifacts,
		repositories,
	)
	if err != nil {
		return TargetCheckpoint{}, err
	}
	return TargetCheckpoint{
		Path:                outputPath,
		Sha256:              sha,
		EventFrontier:       eventFrontier,
		EventFrontierDigest: eventFrontierDigest,
		Manifest:            &archiveManifest,
	}, nil
}

func collectCheckpointRepositories(workspaceRoot string, specifications []CheckpointRepositorySpec, git GitCommandRunner, snapshotDirectory string) ([]RepositorySnapshotOf[stagedPayload], error) {
	return collectCheckpointRepositoriesWithPolicy(workspaceRoot, specifications, git, nil, snapshotDirectory,
		UntrackedFilesInclude, &CaptureConsent{})
}

// Worker callers have accepted a completed cutover; standalone callers settle first.
func verifyOriginDeltaCaptureScope(relayRoot string, workspaceRoot string, sessionID string, repositories []CheckpointRepositorySpec, git GitCommandRunner) error {
	path, err := launchfence.LocalSettingsPath(relayRoot)
	if err != nil {
		return err
	}
	launch, err := core.WorkerLaunchConfigRead(path)
	if err != nil {
		return err
	}
	if launch.SessionID != sessionID || launch.RunMode != core.WorkerRunModeCheckpointOnly {
		return errors.New("managed clone capture requires a checkpoint-only worker for this session")
	}
	var checkout string
	if capture := launch.SuspendCapture; capture != nil {
		// The caller holds the relay barrier. This worker serves that
		// barrier only after draining writers under its root lock.
		if _, err := core.ValidateCaptureAcceptance(relayRoot, capture); err != nil {
			return err
		}
		checkout = capture.Checkout
	} else {
		// restart_worker_for_checkpoint can replace hel while retaining a
		// legacy capture launch. Keep its receipt until those launches can
		// no longer reach the current exporter through that restart.
		request, ok, err := core.WorkerSuspendRead[core.SuspendRequest](relayRoot, core.WorkerSuspendRequest)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("managed clone capture has no quiescence request")
		}
		receipt, ok, err := core.WorkerSuspendRead[core.SuspendReceipt](relayRoot, core.WorkerSuspendReceipt)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("managed clone capture has no quiescence receipt")
		}
		if receipt.Operation != request.Operation || receipt.Error != nil {
			return errors.New("managed clone capture requires a successful quiescence receipt")
		}
		checkout = request.Checkout
	}
	quiescedCheckout, err := core.Canonicalize(checkout)
	if err != nil {
		return err
	}
	for index := range repositories {
		repository := &repositories[index]
		if repository.Capture.Mode != CheckpointRepositoryCaptureOriginDelta {
			continue
		}
		location, err := locateCheckout(git, core.Join(workspaceRoot, repository.RelativeDestination))
		if err != nil {
			return err
		}
		topLevel, err := core.Canonicalize(location.topLevel)
		if err != nil {
			return err
		}
		if !checkpointPathStartsWith(topLevel, quiescedCheckout) {
			return errors.New("suspend capture scope belongs to a different checkout")
		}
	}
	return nil
}

// CheckoutKeepDir is the entire `.mj/keep` directory under a managed
// checkout, scanned by suspend preflight and snapshot capture before a
// managed checkout is deleted so current per-session files
// (`.mj/keep/<session-id>/...`), legacy direct files (`.mj/keep/...`), and
// sibling subdirectories hidden by `/.mj/keep/` in `.git/info/exclude` are
// all listed and require discard consent.
func CheckoutKeepDir(checkout string) string {
	directory, err := core.SnapshotKeepDir(checkout, nil)
	if err != nil {
		panic("checkout_keep_dir has no session_id to reject")
	}
	return directory
}

// SessionKeepDir is the per-session `.mj/keep/<session-id>` directory under
// a repository checkout, shared by worker launch (`MJ_KEEP_DIR`) and Move
// transfer / `--skip`.
func SessionKeepDir(checkout string, sessionID string) (string, error) {
	return core.SnapshotKeepDir(checkout, &sessionID)
}

func ManagedCloneSnapshotInput(id string, path string, _ *string, packPath string, originOverride *string) (RepositoryInput, error) {
	keepDir := CheckoutKeepDir(path)
	return RepositoryInput{
		ID:             id,
		Checkout:       path,
		Ownership:      CheckoutOwnershipManaged(),
		OriginOverride: originOverride,
		PackPath:       packPath,
		Exclusions:     ExclusionSource{Kind: ExclusionSourceOrigin},
		KeepDir:        &keepDir,
	}, nil
}

// captureOneRepository captures input alone, under consent scoped to its
// repository, and returns its snapshot. missing is the error text when the
// capture names no snapshot for it.
func captureOneRepository(git GitCommandRunner, input RepositoryInput, consent *CaptureConsent, missing string) (WorkspaceSnapshot, error) {
	sessionConsent := SessionCaptureConsent{Repositories: map[string]CaptureConsent{input.ID: *consent}}
	captured, err := CaptureSessionSnapshot(git, []RepositoryInput{input}, sessionConsent)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	snapshot, ok := captured.Repositories[input.ID]
	if !ok {
		return WorkspaceSnapshot{}, errors.New(missing)
	}
	return snapshot, nil
}

// originDeltaRepositorySnapshot is the archive snapshot of an origin-delta
// capture: its metadata and pack, and no legacy Git payloads.
func originDeltaRepositorySnapshot(repository *CheckpointRepositorySpec, location checkoutLocation, origin string, baseCommit string, snapshot WorkspaceSnapshot) RepositorySnapshotOf[stagedPayload] {
	metadata := snapshot.Metadata
	return RepositorySnapshotOf[stagedPayload]{
		Metadata: core.RepositoryMetadata{
			ID:                   repository.ID,
			RelativeDestination:  repository.RelativeDestination,
			CheckoutSubdirectory: location.subdirectory,
			Origin:               origin,
			BaseCommit:           baseCommit,
			HeadCommit:           metadata.Head.Commit,
			Branch:               metadata.Head.BranchName(),
			OriginDelta:          &metadata,
		},
		OriginDeltaPack: snapshot.Pack,
	}
}

func collectOriginDelta(
	git GitCommandRunner,
	path string,
	repository *CheckpointRepositorySpec,
	sessionID *string,
	snapshotDirectory string,
	consent *CaptureConsent,
) (RepositorySnapshotOf[stagedPayload], error) {
	location, err := locateCheckout(git, path)
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	input, err := ManagedCloneSnapshotInput(repository.ID, location.topLevel, sessionID,
		core.Join(snapshotDirectory, repository.ID), repository.OriginOverride)
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	snapshot, err := captureOneRepository(git, input, consent, "origin delta snapshot is missing")
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	baseCommit, err := remoteWorkspaceBaseOrEmpty(git, location.topLevel)
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	if snapshot.Metadata.OriginURL == nil {
		return RepositorySnapshotOf[stagedPayload]{}, errors.New("managed checkout has no origin")
	}
	return originDeltaRepositorySnapshot(repository, location, *snapshot.Metadata.OriginURL, baseCommit, snapshot), nil
}

func RawSnapshotInput(id string, path string, launch *LaunchRecord, originOverride *string, packPath string) RepositoryInput {
	return RepositoryInput{
		ID:             id,
		Checkout:       path,
		Ownership:      CheckoutOwnershipRaw(launch),
		OriginOverride: originOverride,
		PackPath:       packPath,
		Exclusions:     ExclusionSource{Kind: ExclusionSourceOrigin},
	}
}

func collectOriginDeltaRaw(
	git GitCommandRunner,
	path string,
	repository *CheckpointRepositorySpec,
	sessionID string,
	snapshotDirectory string,
	consent *CaptureConsent,
) (RepositorySnapshotOf[stagedPayload], error) {
	location, err := locateCheckout(git, path)
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	launch, err := ReadLaunchRecord(git, location.topLevel, sessionID)
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	input := RawSnapshotInput(repository.ID, location.topLevel, launch, repository.OriginOverride,
		core.Join(snapshotDirectory, repository.ID))
	snapshot, err := captureOneRepository(git, input, consent, "raw origin delta snapshot is missing")
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	origin := ""
	if snapshot.Metadata.OriginURL != nil {
		origin = *snapshot.Metadata.OriginURL
	}
	return originDeltaRepositorySnapshot(repository, location, origin, "", snapshot), nil
}

func CutoffSnapshotInput(id string, path string, _ *string, excludeCommits []string, packPath string) (RepositoryInput, error) {
	keepDir := CheckoutKeepDir(path)
	return RepositoryInput{
		ID:         id,
		Checkout:   path,
		Ownership:  CheckoutOwnershipManaged(),
		PackPath:   packPath,
		Exclusions: ExclusionSource{Kind: ExclusionSourceCommits, Commits: excludeCommits},
		KeepDir:    &keepDir,
	}, nil
}

func collectOriginDeltaCutoff(
	git GitCommandRunner,
	path string,
	repository *CheckpointRepositorySpec,
	sessionID *string,
	excludeCommits []string,
	snapshotDirectory string,
	consent *CaptureConsent,
) (RepositorySnapshotOf[stagedPayload], error) {
	location, err := locateCheckout(git, path)
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	input, err := CutoffSnapshotInput(repository.ID, location.topLevel, sessionID, excludeCommits,
		core.Join(snapshotDirectory, repository.ID))
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	snapshot, err := captureOneRepository(git, input, consent, "history-cutoff origin delta snapshot is missing")
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	baseCommit, err := remoteWorkspaceBaseOrEmpty(git, location.topLevel)
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, err
	}
	return originDeltaRepositorySnapshot(repository, location, "", baseCommit, snapshot), nil
}

// remoteWorkspaceBaseOrEmpty is a managed network workspace's recorded launch
// base, or empty when the checkout records none.
func remoteWorkspaceBaseOrEmpty(git GitCommandRunner, repository string) (string, error) {
	base, err := RemoteWorkspaceBase(git, repository)
	if err != nil || base == nil {
		return "", err
	}
	return *base, nil
}

// collectCheckpointRepositoriesWithPolicy collects the repositories in
// parallel; the result keeps the spec order, which in turn keeps the
// manifest and ZIP entry order deterministic.
func collectCheckpointRepositoriesWithPolicy(
	workspaceRoot string,
	specifications []CheckpointRepositorySpec,
	git GitCommandRunner,
	sessionID *string,
	snapshotDirectory string,
	untrackedFiles UntrackedFiles,
	consent *CaptureConsent,
) ([]RepositorySnapshotOf[stagedPayload], error) {
	snapshots := make([]RepositorySnapshotOf[stagedPayload], len(specifications))
	failures := make([]error, len(specifications))
	var group sync.WaitGroup
	for index := range specifications {
		group.Go(func() {
			snapshots[index], failures[index] = collectCheckpointRepository(workspaceRoot, &specifications[index], git,
				sessionID, snapshotDirectory, untrackedFiles, consent)
		})
	}
	group.Wait()
	for _, err := range failures {
		if err != nil {
			return nil, err
		}
	}
	return snapshots, nil
}

// collectCheckpointRepository is one repository of
// collectCheckpointRepositoriesWithPolicy.
func collectCheckpointRepository(
	workspaceRoot string,
	repository *CheckpointRepositorySpec,
	git GitCommandRunner,
	sessionID *string,
	snapshotDirectory string,
	untrackedFiles UntrackedFiles,
	consent *CaptureConsent,
) (RepositorySnapshotOf[stagedPayload], error) {
	inRepository := func(err error) error {
		return fmt.Errorf("repository '%s': %w", repository.ID, err)
	}
	path := core.Join(workspaceRoot, repository.RelativeDestination)
	if !checkpointIsDir(path) {
		return RepositorySnapshotOf[stagedPayload]{}, fmt.Errorf("repository %s is missing", path)
	}
	var history GitHistoryMode
	var remoteBase *string
	switch repository.Capture.Mode {
	case CheckpointRepositoryCaptureOriginDelta:
		if sessionID == nil {
			return RepositorySnapshotOf[stagedPayload]{}, errors.New("origin-delta suspend requires a single-shot export")
		}
		return collectOriginDelta(git, path, repository, sessionID, snapshotDirectory, consent)
	case CheckpointRepositoryCaptureOriginDeltaRaw:
		if sessionID == nil {
			return RepositorySnapshotOf[stagedPayload]{}, errors.New("raw origin-delta export requires a session id")
		}
		return collectOriginDeltaRaw(git, path, repository, *sessionID, snapshotDirectory, consent)
	case CheckpointRepositoryCaptureOriginDeltaCutoff:
		if sessionID == nil {
			return RepositorySnapshotOf[stagedPayload]{}, errors.New("history-cutoff origin-delta export requires a single-shot export")
		}
		return collectOriginDeltaCutoff(git, path, repository, sessionID, slices.Clone(repository.Capture.ExcludeCommits),
			snapshotDirectory, consent)
	case CheckpointRepositoryCapturePlainDirectory:
		snapshot, err := collectPlainDirectorySnapshotWith[stagedPayload](&GitCollectionSpec{
			ID:                  repository.ID,
			RelativeDestination: repository.RelativeDestination,
			History:             GitHistoryModeNoBundle{},
		})
		if err != nil {
			return RepositorySnapshotOf[stagedPayload]{}, inRepository(err)
		}
		return snapshot, nil
	case CheckpointRepositoryCaptureMetadataOnly:
		snapshot, err := collectGitMetadataSnapshotWith[stagedPayload](git, path, &GitCollectionSpec{
			ID:                  repository.ID,
			RelativeDestination: repository.RelativeDestination,
			History:             GitHistoryModeNoBundle{},
			OriginOverride:      repository.OriginOverride,
		})
		if err != nil {
			return RepositorySnapshotOf[stagedPayload]{}, inRepository(err)
		}
		return snapshot, nil
	case CheckpointRepositoryCaptureSessionDelta:
		if err := RepairOriginRefs(git, path, repository.ID); err != nil {
			return RepositorySnapshotOf[stagedPayload]{}, err
		}
		history = GitHistoryModeSessionDelta{}
	case CheckpointRepositoryCaptureManagedClone:
		history = GitHistoryModeCloneFrom(repository.Capture.BaseCommit)
	case CheckpointRepositoryCaptureDeltaFrom:
		history = GitHistoryModeDeltaFrom(repository.Capture.BaseCommit)
	case CheckpointRepositoryCaptureRemoteWorkspace:
		base, err := RemoteWorkspaceBase(git, path)
		if err != nil {
			return RepositorySnapshotOf[stagedPayload]{}, inRepository(err)
		}
		if base == nil {
			return RepositorySnapshotOf[stagedPayload]{}, fmt.Errorf("repository '%s' is not marked as a managed remote workspace", repository.ID)
		}
		history = GitHistoryModeCloneFrom(*base)
		remoteBase = base
	default:
		return RepositorySnapshotOf[stagedPayload]{}, fmt.Errorf("unknown checkpoint repository capture mode %q", string(repository.Capture.Mode))
	}
	if err := rejectDirtySubmodules(git, path); err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, inRepository(err)
	}
	worktrees, err := linkedWorktreeDirectoriesForHistory(git, path, history)
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, inRepository(err)
	}
	for _, worktree := range worktrees {
		if err := rejectDirtySubmodules(git, worktree); err != nil {
			return RepositorySnapshotOf[stagedPayload]{}, fmt.Errorf("repository '%s' linked worktree %s: %w", repository.ID, worktree, err)
		}
	}
	snapshot, err := collectFileBackedGitSnapshot(
		git,
		path,
		&GitCollectionSpec{
			ID:                  repository.ID,
			RelativeDestination: repository.RelativeDestination,
			History:             history,
			OriginOverride:      repository.OriginOverride,
		},
		untrackedFiles,
		snapshotDirectory,
	)
	if err != nil {
		return RepositorySnapshotOf[stagedPayload]{}, inRepository(err)
	}
	if remoteBase != nil {
		// select_git_history records the merge base. Preserve the immutable
		// launch value exactly so a split/fork checkpoint can restore the
		// workspace marker after origin moved.
		if snapshot.Metadata.Origin == "" {
			return RepositorySnapshotOf[stagedPayload]{}, fmt.Errorf("repository '%s' managed workspace has no Git origin", repository.ID)
		}
		if err := core.ValidateNetworkURL(snapshot.Metadata.Origin); err != nil {
			return RepositorySnapshotOf[stagedPayload]{}, err
		}
		for _, url := range snapshot.Metadata.PushURLs {
			if err := core.ValidateNetworkURL(url); err != nil {
				return RepositorySnapshotOf[stagedPayload]{}, err
			}
		}
		snapshot.Metadata.BaseCommit = *remoteBase
		snapshot.Metadata.RemoteWorkspace = true
	}
	return snapshot, nil
}

// CheckpointHarnessHome uses the installed worker's source paths while
// retaining the controller's requirement that the export belongs to the
// same physical harness home.
// Accepted workers have completed cutover before reading settings; see
// worker.TestAcceptedWorkerNeverObservesCutover. Standalone callers settle first.
func CheckpointHarnessHome(relayRoot string, requested string) (string, error) {
	path, err := launchfence.LocalSettingsPath(relayRoot)
	if err != nil {
		return "", err
	}
	installed, ok, err := core.InstalledHarnessHome(path)
	if err != nil {
		return "", err
	}
	if !ok {
		// Earlier launch formats without a home use the checkpoint
		// protocol's explicit source, as do standalone exports without a
		// live worker.
		return requested, nil
	}
	if installed, err = resolveHomeRelativeTargetPath(installed); err != nil {
		return "", err
	}
	requestedReal, err := core.Canonicalize(requested)
	if err != nil {
		return "", fmt.Errorf("resolve checkpoint harness home: %w", err)
	}
	installedReal, err := core.Canonicalize(installed)
	if err != nil {
		return "", fmt.Errorf("resolve installed worker harness home: %w", err)
	}
	if requestedReal != installedReal {
		return "", errors.New("checkpoint harness home does not match the installed worker")
	}
	// An upgraded controller names <worker root>/profile, which can still be
	// a link to an older worker's original home. Its launch file owns the
	// paths used by both native history and the project-memory replica.
	return installed, nil
}

// collectCheckpointNativeArtifacts: Codex exports carry the relay-root scan
// cache so that a long-lived session probes each unrelated rollout at most
// once.
func collectCheckpointNativeArtifacts(session *core.SessionManifest, relayRoot string, harnessHome string, workspaceRoot string, reportDirectories *[]string, allowEmpty bool, nativeState NativeCheckpointState) ([]core.NativeArtifact, error) {
	artifacts, _, err := collectCheckpointNativeArtifactsWithReports(session, relayRoot, harnessHome, workspaceRoot, reportDirectories, allowEmpty, nativeState)
	return artifacts, err
}

func collectCheckpointNativeArtifactsWithReports(session *core.SessionManifest, relayRoot string, harnessHome string, workspaceRoot string, reportDirectories *[]string, allowEmpty bool, nativeState NativeCheckpointState) ([]core.NativeArtifact, CheckpointReportOmissions, error) {
	sessionID := session.NativeSessionID
	var artifacts []core.NativeArtifact
	var err error
	if session.HarnessKind != core.HarnessKindCodex {
		artifacts, err = CollectNativeArtifacts(session.HarnessKind, harnessHome, sessionID, allowEmpty)
		if err != nil {
			return nil, CheckpointReportOmissions{}, err
		}
	} else {
		cache := loadCodexScanCache(relayRoot, sessionID)
		known := len(cache.NotOurs)
		artifacts, err = collectNativeArtifactsCached(core.HarnessKindCodex, harnessHome, sessionID, allowEmpty, &cache)
		if err != nil {
			return nil, CheckpointReportOmissions{}, err
		}
		if len(cache.NotOurs) != known {
			if err := saveCodexScanCache(relayRoot, &cache); err != nil {
				return nil, CheckpointReportOmissions{}, err
			}
		}
	}
	state, err := nativeState.Collect(session, harnessHome)
	if err != nil {
		return nil, CheckpointReportOmissions{}, err
	}
	artifacts = append(artifacts, state...)
	supplemental, omittedReports, err := CollectCheckpointSupplementalArtifacts(relayRoot, harnessHome, workspaceRoot, reportDirectories)
	if err != nil {
		return nil, CheckpointReportOmissions{}, err
	}
	artifacts = append(artifacts, supplemental...)
	checkpointSortArtifacts(artifacts)
	artifacts = slices.CompactFunc(artifacts, func(left, right core.NativeArtifact) bool {
		return checkpointPathEqual(left.RelativePath, right.RelativePath)
	})
	return artifacts, omittedReports, nil
}

// CollectCheckpointSupplementalArtifacts collects launch-scoped attachments,
// reports and project memory with the same selection and safety checks used
// by checkpoint archives.
// Worker callers have accepted a completed cutover; standalone callers settle first.
func CollectCheckpointSupplementalArtifacts(relayRoot string, harnessHome string, workspaceRoot string, reportDirectories *[]string) ([]core.NativeArtifact, CheckpointReportOmissions, error) {
	return CollectCheckpointSupplementalArtifactsContext(context.Background(), relayRoot, harnessHome, workspaceRoot, reportDirectories)
}

// CollectCheckpointSupplementalArtifactsContext also observes live sync cancellation and progress.
func CollectCheckpointSupplementalArtifactsContext(ctx context.Context, relayRoot string, harnessHome string, workspaceRoot string, reportDirectories *[]string) ([]core.NativeArtifact, CheckpointReportOmissions, error) {
	attachments := core.AttachmentStoreWorker(relayRoot)
	artifacts, err := attachments.ArchiveArtifactsContext(ctx)
	if err != nil {
		return nil, CheckpointReportOmissions{}, err
	}
	launchPath, err := launchfence.LocalSettingsPath(relayRoot)
	if err != nil {
		return nil, CheckpointReportOmissions{}, err
	}
	launch, launchErr := readProjectMemoryCheckpointEndpoint(launchPath)
	// Children share the parent's workspace; only the parent's checkpoint
	// carries that report tree. The stable launch flag owns this
	// distinction.
	var omittedReports CheckpointReportOmissions
	if reportDirectories != nil || launchErr != nil || !launch.HandbackTool {
		var reports []core.NativeArtifact
		reports, omittedReports, err = collectSubagentReports(ctx, workspaceRoot, reportDirectories)
		if err != nil {
			return nil, CheckpointReportOmissions{}, err
		}
		artifacts = append(artifacts, reports...)
	}
	switch {
	case launchErr == nil:
		if launch.ProjectMemory != nil {
			root, err := resolveHomeRelativeTargetPath(launch.ProjectMemory.Root)
			if err != nil {
				return nil, CheckpointReportOmissions{}, err
			}
			if !checkpointPathStartsWith(root, harnessHome) {
				return nil, CheckpointReportOmissions{}, errors.New("project memory replica is outside the harness home")
			}
			if checkpointIsDir(root) {
				if err := collectProjectMemoryTree(ctx, harnessHome, root, &artifacts); err != nil {
					return nil, CheckpointReportOmissions{}, err
				}
			}
			if baseline := launch.ProjectMemory.BaselineRoot; baseline != nil && *baseline != "" {
				baseline, err := resolveHomeRelativeTargetPath(*baseline)
				if err != nil {
					return nil, CheckpointReportOmissions{}, err
				}
				if !checkpointPathStartsWith(baseline, harnessHome) {
					return nil, CheckpointReportOmissions{}, errors.New("project memory baseline is outside the harness home")
				}
				if checkpointIsDir(baseline) {
					if err := collectProjectMemoryTree(ctx, harnessHome, baseline, &artifacts); err != nil {
						return nil, CheckpointReportOmissions{}, err
					}
				}
			}
		}
	case errors.Is(launchErr, fs.ErrNotExist):
	default:
		return nil, CheckpointReportOmissions{}, fmt.Errorf("read project memory checkpoint endpoint: %w", launchErr)
	}
	return artifacts, omittedReports, ctx.Err()
}

// collectProjectMemoryTree collects a memory tree. Native archives store
// files, so retain an empty memory root with a hidden marker. Memory
// snapshots ignore hidden entries, including this marker.
func collectProjectMemoryTree(ctx context.Context, home, root string, artifacts *[]core.NativeArtifact) error {
	before := len(*artifacts)
	if err := collectClaudeMemoryTree(ctx, home, root, artifacts); err != nil {
		return err
	}
	if len(*artifacts) == before {
		relative, ok := checkpointStripPrefix(root, home)
		if !ok {
			return errCheckpointPrefixNotFound
		}
		*artifacts = append(*artifacts, core.NativeArtifact{
			RelativePath: core.Join(relative, ".mj-checkpoint-empty"),
			Data:         core.NativeArtifactDataBytes([]byte{}),
			Mode:         0o600,
		})
	}
	return nil
}

// projectMemoryCheckpointLaunch: checkpoint exporters can be refreshed
// independently of the live worker, so read only the stable launch fields
// needed for collection. Fully parsing the current worker config would
// reject launch files written by older versions.
type projectMemoryCheckpointLaunch struct {
	HandbackTool  bool                          `json:"handback_tool" serde:"default"`
	ProjectMemory *ProjectMemoryRestoreEndpoint `json:"project_memory" serde:"default"`
}

// UnmarshalJSON accepts unknown fields, as serde does for this struct.
func (l *projectMemoryCheckpointLaunch) UnmarshalJSON(data []byte) error {
	type plain projectMemoryCheckpointLaunch
	return checkpointStrictDecode(data, (*plain)(l), false)
}

type ProjectMemoryRestoreEndpoint struct {
	Root         string  `json:"root"`
	BaselineRoot *string `json:"baseline_root" serde:"default"`
}

// UnmarshalJSON requires root and accepts unknown fields, as serde does for
// this struct.
func (e *ProjectMemoryRestoreEndpoint) UnmarshalJSON(data []byte) error {
	type plain ProjectMemoryRestoreEndpoint
	return checkpointStrictDecode(data, (*plain)(e), false)
}

func readProjectMemoryCheckpointEndpoint(path string) (projectMemoryCheckpointLaunch, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return projectMemoryCheckpointLaunch{}, fmt.Errorf("read worker launch config %s: %w", path, err)
	}
	var launch projectMemoryCheckpointLaunch
	if err := json.Unmarshal(body, &launch); err != nil {
		return projectMemoryCheckpointLaunch{}, fmt.Errorf("parse worker launch config %s: %w", path, err)
	}
	return launch, nil
}

func validateCheckpointSource(session *core.SessionManifest, relayRoot string, harnessHome string, workspaceRoot string, repositories []CheckpointRepositorySpec) error {
	if err := ValidateComponent(session.ID, "session ID"); err != nil {
		return err
	}
	if err := ValidateComponent(session.NativeSessionID, "native session ID"); err != nil {
		return err
	}
	if !checkpointIsDir(relayRoot) {
		return errors.New("relay root is missing")
	}
	if !checkpointIsDir(harnessHome) {
		return errors.New("harness home is missing")
	}
	if !checkpointIsDir(workspaceRoot) {
		return errors.New("workspace root is missing")
	}
	if len(repositories) == 0 {
		return errors.New("checkpoint has no repositories")
	}
	ids := map[string]bool{}
	destinations := map[string]bool{}
	for i := range repositories {
		repository := &repositories[i]
		if err := ValidateComponent(repository.ID, "repository ID"); err != nil {
			return err
		}
		if err := validateRelativePath(repository.RelativeDestination); err != nil {
			return err
		}
		if repository.Capture.Mode == CheckpointRepositoryCaptureDeltaFrom && strings.TrimSpace(repository.Capture.BaseCommit) == "" {
			return errors.New("base commit is empty")
		}
		if ids[repository.ID] {
			return errors.New("duplicate repository ID")
		}
		ids[repository.ID] = true
		destination := checkpointNormalize(repository.RelativeDestination)
		if destinations[destination] {
			return errors.New("duplicate destination")
		}
		destinations[destination] = true
	}
	return nil
}
