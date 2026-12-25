// Port of mj-controller/src/controller/resume.rs (`Controller::restore_into_target`).

// The restore tail of every resume, Move and in-place swap: prepare the
// destination worker root, install the worker, restore the checkpoint into
// the target, seed the relay, start the harness, and report the projection
// the destination answers with.

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Rust: the body of `restore_into_target`, run under the session's worker
// permit (`worker_lifecycle::run`).
func (c *Controller) restoreIntoTargetRun(ctx context.Context, sessionID string, restore restoreIntoTarget, executor core.CommandExecutor) (core.MaterializedSession, error) {
	if _, err := store.Require(ctx, sessionID); err != nil {
		return core.MaterializedSession{}, err
	}
	profile := restore.Profile
	archive := restore.Archive
	canonicalSession := archive.CanonicalSession
	// The caller's notices stay its own; this call extends its copy.
	resumeNotices := append([]l10n.Message(nil), restore.ResumeNotices...)
	// The move transfer is passed by value in Rust: `already_transferred`
	// changes here stay here, while the operation it points at is the
	// caller's to see change.
	var moveTransfer *moveDirectTransfer
	if restore.MoveTransfer != nil {
		copied := *restore.MoveTransfer
		moveTransfer = &copied
	}
	inPlaceReset, inPlace := restore.WorkerRootReset.(workerRootResetInPlace)
	retainNative := inPlace && inPlaceReset.retainNative

	// Sub-agents the suspend stopped: the model hears about them on its
	// first prompt, and the person in a conversation line. The list is
	// kept until the relay has the note, so a resume that fails tells
	// the next one.
	stoppedSubagents, err := store.LoadStoppedSubagents(sessionID)
	if err != nil {
		slog.Warn("could not read the sub-agents this session's suspend stopped",
			"session_id", sessionID, "error", alternateErrorText(err))
		stoppedSubagents = nil
	}
	var promptContexts []string
	if stoppedContext, ok := core.StoppedSubagentsPromptContext(stoppedSubagents); ok {
		promptContexts = append(promptContexts, stoppedContext)
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.MaterializedSession{}, fmt.Errorf("unknown session %s", sessionID)
	}
	reopenMoveSubagents := false
	if inPlace {
		var policy core.SubagentPolicy
		if session.Subagents != nil {
			policy = *session.Subagents
		}
		var handbackTool *bool
		if child := c.State.Subagents.GetShared(sessionID); child != nil {
			value := child.HandbackTool
			handbackTool = &value
		}
		reopenMoveSubagents = sessionruntime.WorkerSubagentQueueEnabled(&policy, profile.Kind, handbackTool, true)
	}
	if notice, ok := core.StoppedSubagentsNotice(stoppedSubagents); ok {
		resumeNotices = append(resumeNotices, notice)
	}

	backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	harnessHome := targets.TargetProfileHome(&backend, sessionID, profile)
	var workspaceRoot string
	if worktree := session.ManagedWorktree; worktree != nil {
		// Use the managed clone's parent rather than `project_directory.parent()`:
		// a remotely seeded `--no-checkout` clone has not checked out any
		// subdirectory yet when `ensure_room_for` and `restore_checkpoint`
		// validate `workspace_root`.
		parent, ok := restoreWorkspaceParent(&backend, worktree.WorktreeRoot)
		if !ok {
			return core.MaterializedSession{}, errors.New("managed worktree has no parent")
		}
		workspaceRoot = parent
	} else if restore.ResumedProjectDirectory != nil {
		parent, ok := restoreWorkspaceParent(&backend, *restore.ResumedProjectDirectory)
		if !ok {
			return core.MaterializedSession{}, errors.New("bare project directory has no parent")
		}
		workspaceRoot = parent
	} else {
		workspaceRoot = targets.WorkspaceRoot(&backend, restore.ResumedContainerWorkspace, sessionID)
	}
	targetPath := func(path string) string { return restoreTargetPath(&backend, path) }
	remoteArchive := core.JoinForSSH(backend.HostOS(), workerRoot, "restore.hel.zip")
	legacyMoveTransfer := moveTransfer != nil && moveTransfer.Operation.SourceSnapshot != nil
	loaded, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	var moveDestination *core.MoveOperation
	if loaded != nil {
		switch loaded.Phase {
		case core.MovePhaseCapturing, core.MovePhaseTransferring, core.MovePhaseRestoring, core.MovePhaseDestinationStarting:
			if !loaded.QueueAdmissionStarted {
				moveDestination = loaded
			}
		default:
		}
	}
	var suppressMoveQueue *core.ResumeQueueDisposition
	switch restore.QueuePolicyOverride {
	case QueuePolicySuppress:
		disposition := core.ResumeQueueDispositionDiscard
		if moveTransfer != nil {
			disposition = moveTransfer.Operation.Queue
		} else if moveDestination != nil {
			disposition = moveDestination.Queue
		}
		suppressMoveQueue = &disposition
	case QueuePolicyImport:
		if moveDestination != nil {
			disposition := moveDestination.Queue
			suppressMoveQueue = &disposition
		}
	}
	queuePolicy := restoreQueuePolicy(suppressMoveQueue, restore.NativeContinuity, restore.DiscardQueuedPrompts, restore.ReplayQueue)
	var reportRoot string
	if restore.ResumedProjectDirectory != nil {
		reportRoot = core.JoinForSSH(backend.HostOS(), *restore.ResumedProjectDirectory, core.ProjectReportRootDir)
	} else {
		reportRoot = core.JoinForSSH(backend.HostOS(), workspaceRoot, core.ReportRootDir)
	}
	reportRootTarget := targetPath(reportRoot)
	archivePath := targetPath(remoteArchive)
	if !legacyMoveTransfer {
		archivePath = restoreArchivePath(&backend, restore.RestoredArchive, archivePath)
	}
	// A session with a project directory launches its harness there,
	// spelled exactly as recorded (the worker launch configuration's
	// `cwd`), so the restored harness session is keyed by that same
	// text. Rebuilding it from the archive's repository layout loses a
	// trailing separator, which Grok Build keys by, and cannot name
	// the checkout a move put the session on. A session in a target
	// workspace launches in its accepted project's primary
	// repository under the workspace. The archive need not name
	// that folder: a Move from a host checkout records the
	// checkout's own folder. A session with no accepted project
	// keeps the archive's layout, as before.
	var primaryRepositoryRoot *string
	if restore.ResumedProjectDirectory != nil {
		root := targetPath(*restore.ResumedProjectDirectory)
		primaryRepositoryRoot = &root
	} else if session.Project != nil {
		if primary := session.Project.Bundle.Primary(); primary != nil {
			root := core.JoinForSSH(backend.HostOS(), targetPath(workspaceRoot), primary.Destination)
			primaryRepositoryRoot = &root
		}
	}
	restoreSpec := checkpoint.CheckpointRestoreSpec{
		ReportRoot:    &reportRootTarget,
		ArchivePath:   archivePath,
		WorkspaceRoot: targetPath(workspaceRoot),
		RelayRoot:     targetPath(workerRoot),
		HarnessHome:   targetPath(harnessHome),
		// A local checkout converting into a workspace arrives as a
		// fresh clone of its own remote, and the conversion archive
		// carries the commits, dirty files, and branch that go over it.
		// An in-place managed checkout recreated from its retained
		// branch still needs the archive's dirty state.
		RestoreRepositories:   restore.RestoreRepositories,
		RestoreNative:         restore.NativeContinuity,
		PrimaryRepositoryRoot: primaryRepositoryRoot,
		QueuePolicy:           queuePolicy,
	}

	// Stop any worker still running in the root first, through the control
	// path it understands: Windows refuses to replace an executable in use.
	if err := stopWorkerBeforeRestore(&backend, sessionID, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	// Install the worker this restore will use before resetting the root, so
	// even a legacy or interrupted root is cut over under its lock.
	worker, err := workerstaging.WorkerInstallForTarget(&backend, executor)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := workerstaging.InstallWorkerBinary(executor, &backend, sessionID, worker, "hel"); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := resetWorkerRoot(&backend, sessionID, workerRoot, restore.WorkerRootReset, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := func() error {
		syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
		defer syncing.End()
		return c.prepareSubagentReportDir(sessionID, &backend, &syncing)
	}(); err != nil {
		return core.MaterializedSession{}, err
	}

	var stagedProfile *workerlaunch.StagedWorkerProfile
	if retainNative {
		stagedProfile, err = c.stageRetainedNativeRestore(ctx, sessionID, &backend, workerRoot, canonicalSession, queuePolicy, executor)
	} else {
		stagedProfile, err = c.restoreCheckpointIntoFreshWorker(ctx, sessionID, &backend, restoreFreshWorker{
			restore:            &restore,
			moveTransfer:       moveTransfer,
			legacyMoveTransfer: legacyMoveTransfer,
			workerRoot:         workerRoot,
			workspaceRoot:      workspaceRoot,
			harnessHome:        harnessHome,
			remoteArchive:      remoteArchive,
			spec:               &restoreSpec,
		}, &resumeNotices, executor)
	}
	if err != nil {
		return core.MaterializedSession{}, err
	}

	if err := restoreArchiveProjection(
		ctx,
		sessionID,
		canonicalSession,
		restore.ProjectionBuild,
		restore.DiscardQueuedPrompts,
		suppressMoveQueue != nil,
		restore.MirrorMailbox,
	); err != nil {
		return core.MaterializedSession{}, err
	}
	if restore.ProjectionInstalled != nil {
		*restore.ProjectionInstalled = true
	}
	// Restore imports only the archived delta; its origin configuration
	// is removed and the cutoff checked before any worker can run.
	if err := c.verifyHistoryCutoffWorkspace(sessionID, &backend, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	readinessStage := workerstaging.BridgeReadinessStage(profile)
	spec, err := c.ReconnectCommand(sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	relay, nativeSessionID, err := c.startRestoredWorker(ctx, sessionID, &spec, &backend, workerRoot, stagedProfile, readinessStage, profile, reopenMoveSubagents, restore.IncludeInPlaceSubagents, promptContexts, executor)
	if err != nil {
		return core.MaterializedSession{}, workerstaging.WorkerProbeDiagnosis(executor, &backend, workerRoot, sessionID, err)
	}
	// Keep the boot owner until Running is durable. The restored relay can
	// already accept queued work before publication.
	defer relay.Close()

	if restore.NativeContinuity {
		// With nothing to load, the harness opened a new session and
		// any identity it reports is the session's from now on.
		if archived, ok := archive.nativeSessionToLoad(restore.NativeContinuity); ok &&
			!store.RestoredNativeSessionAccepted(archived, nativeSessionID, relay.OperationalState().ReplacedUnusedNativeSessionID) {
			return core.MaterializedSession{}, fmt.Errorf("ACP loaded native session %s, expected %s", nativeSessionID, archived)
		}
	} else {
		if restore.UtilityHandoff == nil {
			return core.MaterializedSession{}, errors.New("a resume into a fresh native session has no handoff")
		}
		if err := relay.InstallPromptContext(ctx, *restore.UtilityHandoff); err != nil {
			return core.MaterializedSession{}, err
		}
		if restore.ReplayQueue {
			if err := replayArchivedQueue(ctx, relay, canonicalSession); err != nil {
				return core.MaterializedSession{}, err
			}
		}
		// Mail waited for the handoff too, and joins the queue behind
		// what was already queued. A Move admits it with its queue once
		// it owns the destination.
		if restore.QueuePolicyOverride == QueuePolicyImport && moveDestination == nil {
			for _, mail := range deferredMailCommands(canonicalSession) {
				if _, err := relay.Submit(ctx, mail.V0, mail.V1); err != nil {
					return core.MaterializedSession{}, err
				}
			}
		}
	}
	// Last, and only once the resume has otherwise succeeded: a failure
	// before this point rolls the record back to a session whose
	// worktree still has to be there.
	if environment := restore.RetireAfterReady; environment != nil && environment.Placement.ManagedWorktree != nil {
		worktree := environment.Placement.ManagedWorktree
		if _, _, err := retireOwnedEnvironment(ctx, *environment, &c.Config, executor, BranchDispositionKeep, CheckoutDispositionRemove); err != nil {
			slog.Warn("could not retire the old managed worktree after resume",
				"session_id", sessionID, "worktree", worktree.WorktreeRoot, "error", alternateErrorText(err))
			resumeNotices = append(resumeNotices, worktreeCleanupNotice(worktree.WorktreeRoot, err))
		}
	}
	if restore.IncludeInPlaceSubagents {
		_, notice, err := readInPlaceSubagentPromptData(ctx, sessionID, "join the retained sub-agent notice roster read")
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if notice != nil {
			resumeNotices = append(resumeNotices, *notice)
		}
	}
	for _, notice := range resumeNotices {
		if err := recordResumeNotice(ctx, relay, notice); err != nil {
			// The conversation line is a courtesy. A relay that refuses it
			// has not damaged the resume, so report and carry on.
			slog.Warn("could not record a resume notice in the conversation",
				"session_id", sessionID, "error", alternateErrorText(err))
		}
	}
	native := nativeSessionID
	if err := c.MarkWorkerConnected(ctx, sessionID, &native); err != nil {
		return core.MaterializedSession{}, err
	}
	owner, err := store.Require(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := owner.FinishRestart(ctx); err != nil {
		return core.MaterializedSession{}, err
	}
	snapshot, err := relay.Sync(ctx)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if len(stoppedSubagents) != 0 {
		delivered := make([]string, 0, len(stoppedSubagents))
		for _, child := range stoppedSubagents {
			delivered = append(delivered, child.ChildSessionID)
		}
		// The relay owns the note now. Failing to forget the list only
		// means a later resume tells the model again.
		if err := store.ClearStoppedSubagents(sessionID, delivered); err != nil {
			slog.Warn("could not clear the stopped sub-agents after telling the resumed session",
				"session_id", sessionID, "error", alternateErrorText(err))
		}
	}
	if moveDestination == nil {
		c.cleanupSettledKeepS3(ctx, sessionID, &backend, executor)
	}
	return snapshot.Materialized, nil
}

// restoreWorkspaceParent applies the target's path rules to a checkout.
func restoreWorkspaceParent(backend *core.TargetsTargetLocator, path string) (string, bool) {
	os := backend.HostOS()
	if path == "" {
		return "", false
	}
	parent := core.ParentForSSH(os, path)
	if core.IsAbsoluteIncludingUNCForSSH(os, path) && parent == core.TextForSSH(os, path) {
		return "", false
	}
	return parent, true
}

// The target's spelling of a path the restore names: SSH and EC2 targets
// resolve a relative path against the target user's home.
func restoreTargetPath(backend *core.TargetsTargetLocator, path string) string {
	os := backend.HostOS()
	switch backend.Kind {
	case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare:
		components := core.ComponentsForSSH(os, path)
		if !core.IsAbsoluteIncludingUNCForSSH(os, path) && (len(components) == 0 || components[0] != "~") {
			path = core.JoinForSSH(os, "~", path)
		}
	default:
	}
	return core.TextForSSH(os, path)
}

// Stop the worker and reset its root under the launch lock.
func stopWorkerBeforeRestore(backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) error {
	syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	defer syncing.End()
	plan, err := targets.StopWorkerPlan(backend, sessionID, "stop worker before restore")
	if err != nil {
		return err
	}
	_, err = plan.Execute(&syncing, workerstaging.ControlWorker{})
	return err
}

// resetWorkerRoot resets the root under its lock; the caller has stopped the
// worker and installed the current build.
func resetWorkerRoot(backend *core.TargetsTargetLocator, sessionID string, workerRoot string, reset workerRootReset, executor core.CommandExecutor) error {
	syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	defer syncing.End()
	mode, profile := "fresh", ""
	switch value := reset.(type) {
	case workerRootResetFreshTarget:
	case workerRootResetInPlace:
		if value.retainNative {
			mode = "retain"
		} else {
			mode, profile = "replace", value.previousProfileRoot
		}
	default:
		panic("unknown workerRootReset")
	}
	previous, err := workerstaging.ReadResetLaunchFence(&syncing, backend, workerRoot)
	if err != nil {
		return err
	}
	result, err := workerstaging.ResetWorkerRoot(&syncing, backend, workerRoot, mode, profile, previous)
	if err != nil {
		return err
	}
	if result == worker.LaunchUnexpectedRevision {
		current, err := workerstaging.ReadResetLaunchFence(&syncing, backend, workerRoot)
		if err != nil {
			return err
		}
		return fmt.Errorf("reset worker root: launch changed from revision %d (%s) to %d (%s); retry restore", previous.Revision, previous.State, current.Revision, current.State)
	}
	if result != worker.LaunchDidRevoke {
		return fmt.Errorf("reset worker root: %s", result)
	}
	return nil
}

// A compatible native Move keeps its native home while replacing the
// worker profile and relay continuation seed.
func (c *Controller) stageRetainedNativeRestore(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, workerRoot string, canonicalSession *core.CanonicalSessionSnapshot, queuePolicy checkpoint.QueueRestorePolicy, executor core.CommandExecutor) (*workerlaunch.StagedWorkerProfile, error) {
	syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	defer syncing.End()
	staged, err := c.prepareWorkerFilesFor(
		ctx,
		sessionID,
		backend,
		workerRoot,
		&syncing,
		workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationRefreshProfile, BinaryInstalled: true},
		workerstaging.LaunchHistoryRestored{Snapshot: canonicalSession},
	)
	if err != nil {
		return nil, err
	}
	seed, err := checkpoint.RelaySeedForRestore(canonicalSession, true, queuePolicy)
	if err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp("", "")
	if err != nil {
		return nil, fmt.Errorf("stage retained native relay seed: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("could not remove the staged relay seed", "session_id", sessionID, "error", alternateErrorText(err))
		}
	}()
	localSeed := filepath.Join(staging, core.RestoredRelaySeedFile)
	body, err := core.SerdeJSON(seed)
	if err != nil {
		return nil, err
	}
	if err := core.AtomicWrite(localSeed, body); err != nil {
		return nil, err
	}
	remoteSeed := core.JoinForSSH(backend.HostOS(), workerRoot, core.RestoredRelaySeedFile)
	if err := uploadCheckpointSpec(&syncing, backend, sessionID, localSeed, remoteSeed); err != nil {
		return nil, err
	}
	return &staged, nil
}

// What `restoreCheckpointIntoFreshWorker` takes from `restoreIntoTargetRun`.
type restoreFreshWorker struct {
	restore            *restoreIntoTarget
	moveTransfer       *moveDirectTransfer
	legacyMoveTransfer bool
	workerRoot         string
	workspaceRoot      string
	harnessHome        string
	remoteArchive      string
	spec               *checkpoint.CheckpointRestoreSpec
}

func (c *Controller) resolveRestoreKeepDir(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, restore *restoreIntoTarget, workspaceRoot string) (string, error) {
	var repoRoot string
	if restore.ResumedProjectDirectory != nil {
		repoRoot = *restore.ResumedProjectDirectory
	} else if session := c.State.Sessions.GetShared(sessionID); session != nil {
		repoRoot = workspaceRoot
		if bundle := session.ProjectBundle(&c.Config); bundle != nil {
			if primary := bundle.Primary(); primary != nil {
				repoRoot = core.JoinForSSH(backend.HostOS(), workspaceRoot, primary.Destination)
			}
		}
	} else {
		return "", fmt.Errorf("unknown session %s", sessionID)
	}
	return resolveMoveKeepDir(executor, backend, sessionID, repoRoot)
}

// Install the worker, restore the checkpoint into the target and install
// attached resources. Returns the profile and settings staged for the worker.
func (c *Controller) restoreCheckpointIntoFreshWorker(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, fresh restoreFreshWorker, resumeNotices *[]l10n.Message, executor core.CommandExecutor) (*workerlaunch.StagedWorkerProfile, error) {
	restore := fresh.restore
	moveTransfer := fresh.moveTransfer
	canonicalSession := restore.Archive.CanonicalSession
	workerRoot := fresh.workerRoot
	var computedDestKeep *string
	if moveTransfer != nil {
		if moveTransfer.DestKeepDir != nil {
			path := *moveTransfer.DestKeepDir
			computedDestKeep = &path
		} else {
			keepDir, err := c.resolveRestoreKeepDir(executor, backend, sessionID, restore, fresh.workspaceRoot)
			if err != nil {
				return nil, err
			}
			computedDestKeep = &keepDir
		}
	}

	var stagedProfile *workerlaunch.StagedWorkerProfile
	if moveTransfer != nil && fresh.legacyMoveTransfer {
		// Direct cross-target Move: install destination worker
		// binary first so `receive-move-stream` is available, then
		// stream archive + `.mj/keep/` directly from source target
		// to destination target without touching daemon disk.
		staged, err := func() (*workerlaunch.StagedWorkerProfile, error) {
			syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
			defer syncing.End()
			profile, err := c.prepareWorkerFilesFor(ctx, sessionID, backend, workerRoot, &syncing, workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationInstall, BinaryInstalled: true}, workerstaging.LaunchHistoryRestored{Snapshot: canonicalSession})
			if err != nil {
				return nil, err
			}
			if err := installInheritedGitSettings(&syncing, backend, sessionID); err != nil {
				return nil, err
			}
			return &profile, nil
		}()
		if err != nil {
			return nil, err
		}
		stagedProfile = staged
		if !moveTransfer.AlreadyTransferred {
			core.MoveMachineStep(moveTransfer.Operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindCapturePublished})
			moveTransfer.Operation.UpdatedAt = now()
			if err := store.SaveMoveOperation(moveTransfer.Operation); err != nil {
				return nil, err
			}
			if err := transferMoveSnapshot(ctx, moveTransfer, backend, workerRoot, fresh.remoteArchive, computedDestKeep, executor); err != nil {
				return nil, err
			}
			moveTransfer.AlreadyTransferred = true
		}
		core.MoveMachineStep(moveTransfer.Operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindRestoreStarted})
		moveTransfer.Operation.UpdatedAt = now()
		if err := store.SaveMoveOperation(moveTransfer.Operation); err != nil {
			return nil, err
		}
	} else {
		// Two independent lanes into the target. The checkpoint transfer
		// needs nothing from the worker install, and the worker install
		// is independent of archive upload, so both run concurrently.
		// The archive lands in the worker root and unpacks into the
		// workspace and the harness home; each filesystem needs room.
		err := targets.EnsureRoomFor(
			backend,
			[]string{workerRoot, fresh.workspaceRoot, fresh.harnessHome},
			func() (uint64, error) {
				metadata, err := os.Stat(restore.RestoredArchive)
				if err != nil {
					return 0, fmt.Errorf("measure %s: %w", restore.RestoredArchive, err)
				}
				return uint64(metadata.Size()), nil
			},
			"restore the checkpoint",
		)
		if err != nil {
			return nil, err
		}
		staged, _, err := executeConcurrentLanes(
			func() (*workerlaunch.StagedWorkerProfile, error) {
				syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
				defer syncing.End()
				profile, err := c.prepareWorkerFilesFor(ctx, sessionID, backend, workerRoot, &syncing, workerstaging.WorkerFilePreparation{Kind: workerstaging.WorkerFilePreparationInstall, BinaryInstalled: true}, workerstaging.LaunchHistoryRestored{Snapshot: canonicalSession})
				if err != nil {
					return nil, err
				}
				if err := installInheritedGitSettings(&syncing, backend, sessionID); err != nil {
					return nil, err
				}
				return &profile, nil
			},
			func() (struct{}, error) {
				restoring := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageRestoring})
				defer restoring.End()
				if !shouldUploadRestoreArchive(backend) {
					return struct{}{}, nil
				}
				// A host cache that already holds this archive saves the
				// upload; any failure to use it falls back to uploading.
				reused := false
				if sha256, err := checkpoint.CheckpointSha256(restore.RestoredArchive); err == nil {
					if staged, err := TryStageHostSnapshotCache(&restoring, backend, sessionID, sha256, fresh.remoteArchive); err == nil {
						reused = staged
					}
				}
				if !reused {
					if err := uploadCheckpointSpec(&restoring, backend, sessionID, restore.RestoredArchive, fresh.remoteArchive); err != nil {
						return struct{}{}, err
					}
				}
				return struct{}{}, nil
			},
		)
		if err != nil {
			return nil, err
		}
		stagedProfile = staged
	}
	if moveTransfer != nil && !fresh.legacyMoveTransfer && !moveTransfer.AlreadyTransferred {
		if err := transferMoveSnapshot(ctx, moveTransfer, backend, workerRoot, fresh.remoteArchive, computedDestKeep, executor); err != nil {
			return nil, err
		}
		moveTransfer.AlreadyTransferred = true
		core.MoveMachineStep(moveTransfer.Operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindRestoreStarted})
		moveTransfer.Operation.UpdatedAt = now()
		if err := store.SaveMoveOperation(moveTransfer.Operation); err != nil {
			return nil, err
		}
	}
	destinationMemory, err := checkpoint.DestinationMemoryFromSettings(stagedProfile.Settings)
	if err != nil {
		return nil, err
	}
	fresh.spec.DestinationMemory = destinationMemory
	if err := c.runRestoreCommand(sessionID, backend, fresh, resumeNotices, executor); err != nil {
		return nil, err
	}
	if restore.RestoreKeepFromS3 && moveTransfer == nil {
		saved, err := store.LoadSessionKeepS3(sessionID)
		if err != nil {
			return nil, err
		}
		if saved != nil && !saved.Manifest.Retired && len(saved.Manifest.Files) > 0 {
			keepDir, err := c.resolveRestoreKeepDir(executor, backend, sessionID, restore, fresh.workspaceRoot)
			if err != nil {
				return nil, err
			}
			if err := c.RestoreSessionKeepFromS3(ctx, sessionID, backend, keepDir, executor); err != nil {
				return nil, fmt.Errorf("restore EC2 keep files from S3: %w", err)
			}
		}
	}
	if moveTransfer != nil {
		core.MoveMachineStep(moveTransfer.Operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDestinationStarting})
		moveTransfer.Operation.UpdatedAt = now()
		if err := store.SaveMoveOperation(moveTransfer.Operation); err != nil {
			return nil, err
		}
	}
	if restore.InstallAttachedResources {
		syncing := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageSyncing})
		defer syncing.End()
		if err := installAttachedResources(&c.State, sessionID, backend, workerRoot, &syncing); err != nil {
			return nil, err
		}
	}
	return stagedProfile, nil
}

// Stream the archive and `.mj/keep/` from the Move's source target to this
// destination.
func transferMoveSnapshot(ctx context.Context, transfer *moveDirectTransfer, backend *core.TargetsTargetLocator, workerRoot string, remoteArchive string, destKeepDir *string, executor core.CommandExecutor) error {
	restoring := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageRestoring})
	defer restoring.End()
	_, err := transferMoveSnapshotToDestination(
		ctx,
		transfer.Operation,
		&transfer.SourceBackend,
		transfer.SourceWorkerRoot,
		backend,
		workerRoot,
		remoteArchive,
		transfer.SourceKeepDir,
		destKeepDir,
		&restoring,
	)
	return err
}

// The restore command on the target: the spec streams over its stdin.
func (c *Controller) runRestoreCommand(sessionID string, backend *core.TargetsTargetLocator, fresh restoreFreshWorker, resumeNotices *[]l10n.Message, executor core.CommandExecutor) error {
	restoring := newStagedExecutor(executor, core.ProvisionStage{Kind: core.ProvisionStageRestoring})
	defer restoring.End()
	// The spec streams over stdin, so no upload of it
	// precedes the restore. Both branches above install this
	// build's worker first; an older one would read `-` as a
	// file name.
	command, err := targets.OperationsFor(backend, workerstaging.ControlWorker{}).WorkerStdinCommand(sessionID, "hel", "restore-checkpoint", true)
	if err != nil {
		return err
	}
	output, err := sendSpecStreamed(&restoring, &command, fresh.spec, "restore target checkpoint")
	if err != nil {
		return err
	}
	output, err = core.CheckedCommandOutput(&command, output)
	if err != nil {
		return err
	}
	if fresh.legacyMoveTransfer {
		// Remove the transferred Move archive from the
		// destination worker root once restore has unpacked it. The
		// archive is a spent copy: a command that cannot be built or
		// fails leaves it for the worker root's own cleanup.
		removal, err := core.CommandOnLocator(
			core.SshTrafficClassControl,
			backend,
			sessionID,
			[]string{"rm", "-f", "--", fresh.remoteArchive},
			"remove consumed Move restore archive",
		)
		if err == nil {
			_, _ = executor.ExecuteCleanup(&removal)
		}
	} else {
		LoadSnapshotPackIntoCloneCacheBestEffort(backend, fresh.restore.RestoredArchive, fresh.restore.RestoredArchiveManifest, &restoring)
	}
	trimmed := strings.TrimSpace(core.LossyUTF8(output.Stdout))
	if trimmed != "" {
		var restored checkpoint.RestoreCheckpointOutcome
		if err := json.Unmarshal([]byte(trimmed), &restored); err != nil {
			// The checkpoint is restored; only its notices are lost.
			slog.Warn("could not read the restore notices; resuming without them", "session_id", sessionID, "error", err)
		}
		*resumeNotices = append(*resumeNotices, verbatimNotices(restored.Notices)...)
	}
	return nil
}

// Start the restored worker and wait for its native session. The returned
// relay is the caller's to close; on failure every connection made here is
// already closed.
func (c *Controller) startRestoredWorker(ctx context.Context, sessionID string, reconnect *core.CommandSpec, backend *core.TargetsTargetLocator, workerRoot string, stagedProfile *workerlaunch.StagedWorkerProfile, readinessStage core.ProvisionStage, profile *core.HarnessProfile, reopenMoveSubagents bool, includeInPlaceSubagents bool, promptContexts []string, executor core.CommandExecutor) (*sessionruntime.StandaloneSession, string, error) {
	relay, err := func() (*sessionruntime.StandaloneSession, error) {
		starting := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageStarting})
		defer starting.End()
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		session := c.State.Sessions.GetShared(sessionID)
		if session == nil || session.Target == nil {
			return nil, errors.New("worker start has no durable target")
		}
		if err := workerstaging.StartWorkerDurablyWithAwsProfile(ctx, owner, session.Target, executor, backend, workerRoot, &c.Config.Github, &stagedProfile.AwsProfile, stagedProfile.Settings); err != nil {
			return nil, err
		}
		return sessionruntime.ConnectStartedWorker(ctx, reconnect, sessionID, executor, backend, workerRoot)
	}()
	if err != nil {
		return nil, "", err
	}
	nativeSessionID, err := func() (string, error) {
		if reopenMoveSubagents {
			// The worker builds its sub-agent queue while it prepares the
			// harness and refuses admission changes until then. Reopen
			// before the native session exists, so a prompt the restored
			// relay starts on its own cannot find admission closed.
			if err := sessionruntime.WaitForHarnessPreparedInStage(ctx, relay, executor, readinessStage, profile.Kind); err != nil {
				return "", err
			}
			if err := relay.SetSubagentAdmission(ctx, true); err != nil {
				return "", fmt.Errorf("reopen sub-agent requests on the replacement worker: %w", err)
			}
		}
		if includeInPlaceSubagents {
			rosterContext, _, err := readInPlaceSubagentPromptData(ctx, sessionID, "join the retained sub-agent roster read")
			if err != nil {
				return "", err
			}
			if rosterContext != nil {
				promptContexts = append(promptContexts, *rosterContext)
			}
		}
		// Installed before the harness is ready, so a queued prompt the
		// restored relay starts on its own cannot claim the hidden
		// context first. The relay hands it to one prompt only.
		if len(promptContexts) != 0 {
			if err := relay.InstallPromptContext(ctx, strings.Join(promptContexts, "\n\n")); err != nil {
				return "", fmt.Errorf("tell the resumed session about its sub-agents: %w", err)
			}
		}
		return sessionruntime.WaitForNativeSessionInStage(ctx, relay, executor, readinessStage, profile.Kind)
	}()
	if err != nil {
		relay.Close()
		return nil, "", err
	}
	return relay, nativeSessionID, nil
}

// `load_in_place_subagent_prompt_data` on a blocking thread, joined.
func readInPlaceSubagentPromptData(ctx context.Context, sessionID string, joinContext string) (*string, *l10n.Message, error) {
	type roster struct {
		context *string
		notice  *l10n.Message
		err     error
	}
	joined, err := core.SpawnBlockingIn(ctx, func() roster {
		rosterContext, notice, err := loadInPlaceSubagentPromptData(sessionID)
		return roster{context: rosterContext, notice: notice, err: err}
	}).Join(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", joinContext, err)
	}
	if joined.err != nil {
		return nil, nil, joined.err
	}
	return joined.context, joined.notice, nil
}

// Replay the archived queue into a fresh native session.
func replayArchivedQueue(ctx context.Context, relay *sessionruntime.StandaloneSession, canonicalSession *core.CanonicalSessionSnapshot) error {
	heldPrompt := ""
	if steering := relay.OperationalState().Steering; steering != nil {
		if held, ok := steering.UncertainHeldPrompt(); ok {
			heldPrompt = held
		}
	}
	for i := range canonicalSession.QueuedPrompts {
		prompt := &canonicalSession.QueuedPrompts[i]
		if heldPrompt != "" && prompt.CommandID == heldPrompt {
			continue
		}
		// A queued configuration change is replayed as itself;
		// rebuilding it as a prompt would send `/model x` to
		// the agent as text.
		var command core.RelayCommand
		switch prompt.Kind.Kind {
		case core.CanonicalQueuedCommandKindSetConfig:
			command = core.RelayCommandSetConfig{Key: prompt.Kind.Key, Value: prompt.Kind.Value}
		default:
			blocks := make([]acpschema.ContentBlock, 0, len(prompt.Content))
			for _, content := range prompt.Content {
				var block acpschema.ContentBlock
				if err := json.Unmarshal(content, &block); err != nil {
					return err
				}
				blocks = append(blocks, block)
			}
			command = core.RelayCommandPrompt{Prompt: blocks}
		}
		if _, err := relay.Submit(ctx, prompt.CommandID, command); err != nil {
			return err
		}
	}
	return nil
}

// recordResumeNotice records a line about this restore. The command ID names
// the worker's store, which every restore creates anew, and the line: the same
// worker records it once, and a later restore records its own.
func recordResumeNotice(ctx context.Context, relay *sessionruntime.StandaloneSession, notice l10n.Message) error {
	storeID := relay.OperationalState().StoreID
	if storeID == nil {
		return errors.New("the restored worker reports no store identity")
	}
	line := sha256.Sum256([]byte(notice.English()))
	_, err := relay.Submit(ctx, fmt.Sprintf("resume-notice-%s-%x", *storeID, line[:8]), core.RecordNoticeOf(notice))
	return err
}

// verbatimNotice is a sentence another package or a worker wrote in English,
// recorded as it stands; the message that holds it has no words of its own to
// translate.
func verbatimNotice(text string) l10n.Message { return l10n.Msg("%s", text) }

func verbatimNotices(texts []string) []l10n.Message {
	notices := make([]l10n.Message, len(texts))
	for index, text := range texts {
		notices[index] = verbatimNotice(text)
	}
	return notices
}
