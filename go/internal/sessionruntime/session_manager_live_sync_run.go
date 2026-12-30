// Port of mj-session-runtime/src/session_manager/live_sync_run.rs.

package sessionruntime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// publishHook is a test seam, Rust's cfg(test) PUBLISH_HOOK: the next publish
// takes it, signals started and waits for release before it publishes.
var publishHook struct {
	mu   sync.Mutex
	hook *livePublishHook
}

type livePublishHook struct {
	started chan<- struct{}
	release <-chan struct{}
}

// setPublishHook installs the hook for the next publish; nil removes it.
func setPublishHook(hook *livePublishHook) {
	publishHook.mu.Lock()
	defer publishHook.mu.Unlock()
	publishHook.hook = hook
}

func takePublishHook() *livePublishHook {
	publishHook.mu.Lock()
	defer publishHook.mu.Unlock()
	hook := publishHook.hook
	publishHook.hook = nil
	return hook
}

// relaySource reads a sync's bytes through a relay client; it is a
// SyncByteSource.
type relaySource struct {
	client    *RelayClient
	prepareID string
	// measurement counts the bytes a test sync moved; nil outside tests.
	measurement *liveSyncMeasurement
}

func (s *relaySource) Read(ctx context.Context, file string, offset uint64, length uint64) ([]byte, error) {
	started := time.Now()
	if err := syncCancelled(ctx); err != nil {
		return nil, err
	}
	response, err := s.client.Call(ctx, core.RelayRequestReadSyncRange{PrepareID: s.prepareID, File: file, Offset: offset, Len: length})
	if err != nil {
		return nil, classifySyncCancel(ctx, err)
	}
	rangeResponse, ok := response.(core.RelayResponsePayloadSyncRange)
	if !ok {
		return nil, errors.New("unexpected live sync range response")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(rangeResponse.Data)
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) != length {
		return nil, errors.New("live sync range length mismatch")
	}
	if s.measurement != nil {
		s.measurement.PayloadBytes += uint64(len(data))
		s.measurement.Base64Bytes += (uint64(len(data)) + 2) / 3 * 4
		s.measurement.TransferTime += time.Since(started)
	}
	return data, nil
}

// SyncPublication is what a sync published. Run a sync while the caller owns
// the session's sync exclusion.
type SyncPublication struct {
	Generation          int64
	WorkerFieldsOrdinal uint64
	PublishedAtMs       int64
}

// RunLiveSync runs a sync while the caller holds the session's sync
// exclusion (guard). nil publication means nothing needed publishing.
// Ordinary actor-driven syncs call runOrdinaryLiveSync so the actor catches
// the projection up through S before PublishGeneration commits.
func RunLiveSync(ctx context.Context, target *sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string, inputs SyncInputs) (*SyncPublication, error) {
	return runLiveSyncInner(ctx, target, guard, trigger, inputs, false, false, nil, nil, nil)
}

// runOrdinaryLiveSync reports a sync whose ctx ended as cancelled, however far
// it got, so the actor runs it again. One preempted after it published looks
// complete, but the S3 copy that follows publication may be missing.
func runOrdinaryLiveSync(ctx context.Context, target *sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string, inputs SyncInputs, projection *async.Unbounded[ProjectionRequest], keepS3Provider KeepS3SyncProvider) (*SyncPublication, error) {
	publication, err := runLiveSyncInner(ctx, target, guard, trigger, inputs, false, false, projection, nil, keepS3Provider)
	if err == nil {
		err = syncCancelled(ctx)
	}
	return publication, err
}

// ProjectionRequest asks the actor to catch its projection up to an ordinal;
// Reply carries the result.
type ProjectionRequest struct {
	ctx     context.Context
	Ordinal uint64
	Final   bool
	Reply   *async.OneshotSender[error]
}

func runFinalLiveSync(ctx context.Context, target *sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string, inputs SyncInputs, historyOnly bool, projection *async.Unbounded[ProjectionRequest]) (SyncPublication, error) {
	publication, err := runLiveSyncInner(ctx, target, guard, trigger, inputs, historyOnly, true, projection, nil, nil)
	if err != nil {
		return SyncPublication{}, err
	}
	if publication == nil {
		return SyncPublication{}, errors.New("final live sync publication was stale")
	}
	return *publication, nil
}

// liveSyncContextError is an error with the context anyhow's `.context()`
// puts in front of it: its text is the context alone, and the cause stays
// reachable through errors.Is and errors.As.
type liveSyncContextError struct {
	context string
	cause   error
}

func (e *liveSyncContextError) Error() string { return e.context }
func (e *liveSyncContextError) Unwrap() error { return e.cause }

// runLiveSyncInner is the shared body of the live and final syncs. When
// projection is non-nil, publication waits until the actor's projection has
// applied through WorkerFieldsOrdinal so S <= F holds for published mirrors.
// measurement is the test-only counter.
func runLiveSyncInner(ctx context.Context, target *sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string, inputs SyncInputs, historyOnly bool, isFinal bool, projection *async.Unbounded[ProjectionRequest], measurement *liveSyncMeasurement, keepS3Provider KeepS3SyncProvider) (*SyncPublication, error) {
	sessionID := target.SessionID
	record, err := store.LoadPublishedGeneration(sessionID)
	if err != nil {
		return nil, err
	}
	var published *checkpoint.Manifest
	var baseErr error
	var generation int64 = 1
	if record != nil {
		if record.Generation == math.MaxInt64 {
			return nil, errors.New("mirror generation overflow")
		}
		generation = record.Generation + 1
		// Only the delta needs the old inventory. With no usable base the
		// worker supplies a complete capture, just as for a first sync.
		var manifest checkpoint.Manifest
		var data []byte
		data, _, baseErr = record.ReadManifest()
		if baseErr == nil {
			baseErr = json.Unmarshal(data, &manifest)
		}
		if baseErr == nil {
			published = &manifest
		}
	}
	bulkSpec := target.Spec
	if bulk, ok := target.Spec.SSHBulkVariant(); ok {
		bulkSpec = bulk
	}
	prepareStarted := time.Now()
	var workerReadBefore uint64
	if measurement != nil {
		workerReadBefore = processReadBytes()
	}
	if err := syncCancelled(ctx); err != nil {
		return nil, err
	}
	client, err := ConnectRelayClient(ctx, &bulkSpec, sessionID)
	if err != nil {
		return nil, classifySyncCancel(ctx, err)
	}
	defer client.Close()
	if client.ProtocolVersion() < core.RelayLiveSyncProtocol {
		return nil, errors.New("worker does not support live sync")
	}
	if client.ProtocolVersion() < core.RelayLiveSyncProgressProtocol {
		client.dialObservation = func(ctx context.Context) (*RelayClient, error) {
			return ConnectRelayClient(ctx, &target.Spec, sessionID)
		}
	}
	repositories := inputs.Repositories
	requested := repositories
	if inputs.prior != nil {
		// Suspend chose the published Git captures. A checkout that comes
		// back must not replace them, so the worker is not asked for one.
		requested = []core.SyncRepository{}
	}
	if isFinal && !historyOnly && slices.ContainsFunc(requested, func(repo core.SyncRepository) bool { return repo.Managed }) {
		if client.ProtocolVersion() < core.RelayManagedWorktreeSyncProtocol {
			return nil, errors.New("worker does not support managed linked-worktree capture for final sync")
		}
	}
	reportDirectories := append([]string{}, inputs.ReportDirectories...)
	expectedIDs := make([]string, 0, len(repositories))
	for _, repository := range repositories {
		expectedIDs = append(expectedIDs, repository.ID)
	}
	var primaryID string
	if at := slices.IndexFunc(repositories, func(repo core.SyncRepository) bool { return repo.Primary }); at >= 0 {
		primaryID = repositories[at].ID
	}
	captureTime := time.Now().UTC()
	response, err := client.Call(ctx, core.RelayRequestPrepareSync{
		Known:             checkpoint.KnownFiles(published),
		Repositories:      requested,
		ReportDirectories: &reportDirectories,
	})
	if err != nil {
		return nil, classifySyncCancel(ctx, err)
	}
	prepared, ok := response.(core.RelayResponsePayloadSyncPrepared)
	if !ok {
		return nil, errors.New("unexpected live sync preparation response")
	}
	prepareID, files, workerFieldsOrdinal, git := prepared.PrepareID, prepared.Files, prepared.WorkerFieldsOrdinal, prepared.Git
	// A protocol-104 worker from before native-only generations reads an empty
	// repository list as "capture the working directory" and answers with one
	// unnamed capture. Nothing was requested, so a worker kept across a daemon
	// upgrade must not fail every sync of a plain-directory session.
	if len(requested) == 0 && len(git) == 1 && git[0].ID == "" {
		git = nil
		files = slices.DeleteFunc(slices.Clone(files), func(file core.SyncFile) bool { return strings.HasPrefix(file.Path, "git/") })
	}
	if inputs.prior != nil {
		for _, repository := range repositories {
			git = append(git, core.RepositoryGitCapture{ID: repository.ID, Capture: core.GitCaptureFailed{Error: "working directory is missing"}})
		}
	}
	capturedIDs := make([]string, 0, len(git))
	for _, capture := range git {
		capturedIDs = append(capturedIDs, capture.ID)
	}
	if !slices.Equal(capturedIDs, expectedIDs) {
		return nil, errors.New("worker returned an unexpected repository capture list")
	}
	// A periodic sync can inherit a failed Git capture from a verified
	// base. Only a missing checkout permits the same in a final sync.
	if isFinal || baseErr != nil {
		for _, capture := range git {
			if failed, isFailed := capture.Capture.(core.GitCaptureFailed); isFailed && (baseErr != nil || inputs.prior == nil) {
				return nil, fmt.Errorf("live sync could not capture repository %s: %s", core.RustDebugString(capture.ID), failed.Error)
			}
		}
		for _, capture := range git {
			if _, isBorrowed := capture.Capture.(core.GitCaptureBorrowed); isBorrowed {
				requested := slices.IndexFunc(repositories, func(repository core.SyncRepository) bool {
					return repository.ID == capture.ID && repository.Borrowed
				})
				if requested < 0 {
					return nil, fmt.Errorf("live sync repository %s was reported as borrowed, but it was not requested as borrowed", core.RustDebugString(capture.ID))
				}
			}
		}
	}
	checkpointTime, err := SyncCheckpointTime(sessionID)
	if err != nil {
		return nil, err
	}
	answer := PrepareSyncAnswer{
		CaptureTime:         captureTime,
		CheckpointTime:      checkpointTime,
		Files:               files,
		WorkerFieldsOrdinal: workerFieldsOrdinal,
		Git:                 git,
		PrimaryID:           primaryID,
	}
	if measurement != nil {
		measurement.Prepare = time.Since(prepareStarted)
		if read := processReadBytes(); read > workerReadBefore {
			measurement.WorkerReadBytes = read - workerReadBefore
		}
	}
	layout := core.CurrentDataLayout()
	dir := layout.SessionMirrorBuildDir(sessionID, "")
	source := &relaySource{client: client, prepareID: prepareID, measurement: measurement}
	result := func() (*SyncPublication, error) {
		materializeStarted := time.Now()
		built, err := materializeGenerationWithIntent(ctx, dir, published, &answer, trigger, source, historyOnly)
		if err != nil {
			return nil, err
		}
		// The build directory goes with the generation unless it is
		// published; Rust's TempDir does the same when dropped.
		keepBuild := false
		defer func() {
			if !keepBuild {
				core.RemoveAllLeftover(built.BuildDir, core.LeftoverScratch)
			}
		}()
		if measurement != nil {
			measurement.Transfer = source.measurement.TransferTime
			measurement.materializeElapsed = time.Since(materializeStarted)
			measurement.Materialize = max(measurement.materializeElapsed-measurement.Transfer, 0)
		}
		if err := syncCancelled(ctx); err != nil {
			return nil, err
		}
		if projection != nil {
			if err := awaitProjectionRendezvous(ctx, projection, workerFieldsOrdinal, isFinal, inputs.wait); err != nil {
				return nil, err
			}
		}
		buildName := filepath.Base(built.BuildDir)
		if err := core.ReachTestHook("live_sync_build_before_publish"); err != nil {
			return nil, err
		}
		if workerFieldsOrdinal > math.MaxInt64 {
			return nil, errors.New("out of range integral type conversion attempted")
		}
		ordinal := int64(workerFieldsOrdinal)
		publishStarted := time.Now()
		if inputs.validation != nil {
			if err := inputs.validation.await(ctx); err != nil {
				return nil, err
			}
		}
		if err := syncAdvanced(ctx); err != nil {
			return nil, err
		}
		// Once publication starts, finish it under the slot even if preempted.
		if hook := takePublishHook(); hook != nil {
			hook.started <- struct{}{}
			<-hook.release
		}
		// An error after submission can mean the commit succeeded. Let the
		// startup sweep decide from the durable row in that case.
		keepBuild = true
		// Inherited parts can look complete in the manifest even though
		// the worker just failed to capture a repository.
		var archive *core.CheckpointMetadata
		if !isFinal && inputs.Supersedes != nil && !slices.ContainsFunc(answer.Git, func(result core.RepositoryGitCapture) bool {
			_, fresh := result.Capture.(core.GitCaptureCaptured)
			return !fresh
		}) {
			archive = inputs.Supersedes(&built.Manifest)
		}
		outcome, err := store.PublishGenerationWithArchive(sessionID, generation, ordinal, buildName, built.ManifestSHA256, isFinal, archive)
		if err != nil {
			return nil, err
		}
		if measurement != nil {
			measurement.Publish = time.Since(publishStarted)
		}
		switch outcome := outcome.(type) {
		case store.PublishOutcomePublished:
			if err := core.ReachTestHook("live_sync_published_before_cleanup"); err != nil {
				return nil, err
			}
			if baseErr != nil {
				slog.Warn("rebuilt checkpoint from worker after manifest failure", "session_id", sessionID, "generation", generation, "error", baseErr)
			}
			if outcome.ReplacedBuildDir != nil {
				if err := os.RemoveAll(layout.SessionMirrorBuildDir(sessionID, *outcome.ReplacedBuildDir)); err != nil {
					slog.Warn("live sync old generation cleanup failed", "session_id", sessionID, "error", err.Error())
				}
			}
			for _, path := range built.Unreferenced {
				if core.LiveSyncProgress(ctx) != nil {
					// The next sweep also collects unreferenced files.
					break
				}
				if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
					slog.Warn("live sync file cleanup failed", "session_id", sessionID, "error", err.Error(), "path", path)
				}
			}
			return &SyncPublication{Generation: outcome.Generation, WorkerFieldsOrdinal: workerFieldsOrdinal, PublishedAtMs: outcome.PublishedAtMs}, nil
		case store.PublishOutcomeStale:
			keepBuild = false
			if !isFinal {
				slog.Debug("ordinary live sync publication skipped", "session_id", sessionID)
				return nil, nil
			}
			return nil, errors.New("live sync publication was stale")
		}
		return nil, fmt.Errorf("unknown publish outcome %T", outcome)
	}
	receipt, resultErr := result()
	if ctx.Err() != nil || client.abandoned != nil {
		return receipt, resultErr
	}
	released, releaseErr := client.Call(ctx, core.RelayRequestReleaseSync{PrepareID: prepareID})
	if isSyncCancelled(classifySyncCancel(ctx, releaseErr)) {
		return receipt, resultErr
	}
	if releaseErr != nil {
		releaseErr = fmt.Errorf("release live sync staging: %w", releaseErr)
	} else if _, ok := released.(core.RelayResponsePayloadSyncReleased); !ok {
		releaseErr = errors.New("unexpected live sync release response")
	}
	switch {
	case resultErr == nil:
		if releaseErr != nil {
			slog.Warn("live sync staging cleanup failed", "session_id", sessionID, "error", releaseErr.Error())
		}
		if err := syncKeepS3AfterPublication(ctx, sessionID, client, isFinal, receipt, nil, keepS3Provider); err != nil {
			return receipt, err
		}
		return receipt, nil
	case releaseErr == nil:
		return nil, resultErr
	default:
		return nil, &liveSyncContextError{context: fmt.Sprintf("also failed to release staging: %s", releaseErr), cause: resultErr}
	}
}

type keepS3SyncError struct{ err error }

func (e *keepS3SyncError) Error() string { return e.err.Error() }
func (e *keepS3SyncError) Unwrap() error { return e.err }

func syncKeepS3AfterPublication(ctx context.Context, sessionID string, client *RelayClient, isFinal bool, receipt *SyncPublication, resultErr error, provider KeepS3SyncProvider) error {
	if isFinal || resultErr != nil || receipt == nil || provider == nil || client.ProtocolVersion() < core.RelayKeepS3Protocol {
		return nil
	}
	if err := provider(ctx, sessionID, client); err != nil && ctx.Err() == nil {
		return &keepS3SyncError{err: err}
	}
	return nil
}

func awaitProjectionRendezvous(ctx context.Context, projection *async.Unbounded[ProjectionRequest], ordinal uint64, final bool, wait *finalWait) error {
	wait.transition(finalWaitRunningActor)
	defer wait.transition(finalWaitRunning)
	reply, applied := async.NewOneshot[error]()
	if err := projection.Send(ProjectionRequest{ctx: ctx, Ordinal: ordinal, Final: final, Reply: reply}); err != nil {
		return errors.New("session actor stopped before projection rendezvous")
	}
	return recvSyncRendezvous(ctx, applied, "session actor dropped projection rendezvous")
}

func recvSyncRendezvous(ctx context.Context, applied *async.OneshotReceiver[error], droppedMessage string) error {
	result, err := applied.Recv(ctx)
	if err != nil {
		if errors.Is(err, async.ErrChannelClosed) {
			return &liveSyncContextError{context: droppedMessage, cause: err}
		}
		// Cancellation ended the wait; if the sender already delivered a failure
		// or dropped the reply, report that failure instead of a quiet preemption.
		if delivered, pending, tryErr := applied.TryRecv(); !pending {
			if tryErr != nil {
				return &liveSyncContextError{context: droppedMessage, cause: tryErr}
			}
			if delivered != nil {
				return delivered
			}
		}
		return errSyncCancelled
	}
	if result != nil {
		return result
	}
	// A successful acknowledgment must not enter PublishGeneration after preemption.
	if err := syncCancelled(ctx); err != nil {
		return err
	}
	return nil
}

// liveSyncMeasurement counts the bytes and time a test sync moved.
type liveSyncMeasurement struct {
	Prepare         time.Duration
	Transfer        time.Duration
	Materialize     time.Duration
	Publish         time.Duration
	PayloadBytes    uint64
	Base64Bytes     uint64
	TransferTime    time.Duration
	WorkerReadBytes uint64
	// MaterializerWrittenByType is what the materializer wrote, by sync
	// type name.
	MaterializerWrittenByType map[string]uint64
	materializeElapsed        time.Duration
}

// processReadBytes is this process's `rchar` from /proc/self/io, or 0 when it
// cannot be read. Only a measuring sync asks for it.
func processReadBytes() uint64 {
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "rchar:"); ok {
			var parsed uint64
			if _, err := fmt.Sscanf(strings.TrimSpace(value), "%d", &parsed); err == nil {
				return parsed
			}
			return 0
		}
	}
	return 0
}

// SyncCheckpointTime is the cutoff for inheriting previously captured Git.
func SyncCheckpointTime(sessionID string) (*time.Time, error) {
	checkpointMetadata, err := store.LoadSessionCheckpoint(sessionID)
	if err != nil {
		return nil, err
	}
	var checkpointTime *time.Time
	if checkpointMetadata != nil {
		parsed, ok := core.ParseChronoRFC3339(checkpointMetadata.CreatedAt)
		if !ok {
			return nil, errors.New("invalid checkpoint creation time")
		}
		checkpointTime = &parsed
	}
	return checkpointTime, nil
}

// The detached sync can only request validation. The lifecycle caller owns
// the callback and its state until it replies.
type publishValidation struct {
	caller  context.Context
	request chan *async.OneshotSender[error]
}

func (v *publishValidation) serve(finished <-chan struct{}, validate func() error) {
	select {
	case reply := <-v.request:
		err := syncCancelled(v.caller)
		if err == nil {
			err = validate()
		}
		if err == nil {
			err = syncCancelled(v.caller)
		}
		reply.Send(err)
	case <-finished:
	case <-v.caller.Done():
	}
}

func (v *publishValidation) await(ctx context.Context) error {
	reply, ack := async.NewOneshot[error]()
	select {
	case v.request <- reply:
	case <-ctx.Done():
		return errSyncCancelled
	case <-v.caller.Done():
		return errSyncCancelled
	}
	if err := recvSyncRendezvous(ctx, ack, "caller dropped publication validation"); err != nil {
		return err
	}
	// The job context follows caller cancellation via an asynchronous AfterFunc.
	return syncCancelled(v.caller)
}
