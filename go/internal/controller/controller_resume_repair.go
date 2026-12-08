// Port of mj-controller/src/controller/resume/repair.rs.

// Resume never restores an archive over a retained environment.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func recoveryNoticeID(prefix string, source restoreSourceId) string {
	panic("unported: mj-controller/src/controller/resume/repair.rs recovery_notice_id")
}

// Installation is a completed action under the lifecycle owner, not another
// platform/build probe against a second snapshot of the same target.
type retainedWorker interface{ isRetainedWorker() }

type retainedWorkerLive struct{}

type retainedWorkerMissing struct{}

type retainedWorkerInstalled struct {
	value *string
}

type retainedWorkerReserved struct {
	v0 *core.UpgradeWork
	v1 *string
}

func (retainedWorkerLive) isRetainedWorker()      {}
func (retainedWorkerMissing) isRetainedWorker()   {}
func (retainedWorkerInstalled) isRetainedWorker() {}
func (retainedWorkerReserved) isRetainedWorker()  {}

var repair = workerRestartMessages{Stop: "stop the failed session worker for repair", Replace: "install the worker for repair", Start: "start the repaired session worker", Connect: "reconnect the retained session journal", ProjectMemory: "project memory sync unavailable after repair", NativeSession: "wait for the retained native session"}

// The target kept this session's files but its harness no longer holds the
// native conversation, and no recovery copy can replace it.
//
// The message is the operator's next step; a caller that persists it must
// keep the whole sentence, because retrying Resume cannot make it succeed.
type missingNativeHistoryError struct {
	value string
}

// Rust: `MissingNativeHistoryError::new`.
func newMissingNativeHistoryError(message string) missingNativeHistoryError {
	panic("unported: mj-controller/src/controller/resume/repair.rs MissingNativeHistoryError::new")
}

// Rust: `Display::fmt`.
func (m *missingNativeHistoryError) Error() string {
	panic("unported: mj-controller/src/controller/resume/repair.rs MissingNativeHistoryError::fmt")
}

// Whether `error` says the harness lost this session's native conversation.
// A worker reports it on startup, so it can arrive wrapped in the command or
// lifecycle context that carried it here.
func isMissingNativeHistoryError(errorArg error) bool {
	panic("unported: mj-controller/src/controller/resume/repair.rs is_missing_native_history_error")
}

func harnessDisplayName(controller *Controller, record *core.SessionRecord) string {
	panic("unported: mj-controller/src/controller/resume/repair.rs harness_display_name")
}

func survivingCheckout(controller *Controller, sessionID string, backend *core.TargetsTargetLocator) (string, bool) {
	panic("unported: mj-controller/src/controller/resume/repair.rs surviving_checkout")
}

func withoutCheckpointMessage(controller *Controller, record *core.SessionRecord, backend *core.TargetsTargetLocator) string {
	panic("unported: mj-controller/src/controller/resume/repair.rs without_checkpoint_message")
}

func mismatchedCheckpointMessage(controller *Controller, record *core.SessionRecord, backend *core.TargetsTargetLocator, archivedNative string) string {
	panic("unported: mj-controller/src/controller/resume/repair.rs mismatched_checkpoint_message")
}

// Release a dispatch hold that no fenced Move owns, after a Move or a
// settled failure left it behind. A hold whose record is missing or settled
// is dropped; a started hold no Move names stays for its real owner.
func releaseOrphanedInPlaceHold(ctx context.Context, sessionID string, relay *sessionruntime.StandaloneSession) (bool, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs release_orphaned_in_place_hold")
}

// Reopen the worker's sub-agent queue after a Move left it closed. An older
// worker started without the queue answers `InvalidRequest`; there is no gate
// to reopen, so that answer is success.
func reopenSubagentAdmissionForRepair(ctx context.Context, relay *sessionruntime.StandaloneSession) error {
	panic("unported: mj-controller/src/controller/resume/repair.rs reopen_subagent_admission_for_repair")
}

// Whether this repaired relay exposes the sub-agent request queue and can
// reopen it.
func (c *Controller) repairCanReopenSubagentAdmission(sessionID string, relay *sessionruntime.StandaloneSession) bool {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::repair_can_reopen_subagent_admission")
}

// Reconcile one in-place Move against a retained worker before publishing
// it as ready. Resume is the person's explicit repair, so it settles what
// the Move left behind instead of leaving a fence no lifecycle owns.
func (c *Controller) reconcileInPlaceMoveForRepair(ctx context.Context, sessionID string, relay *sessionruntime.StandaloneSession, executor core.CommandExecutor) (core.ManagedSessionSnapshot, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::reconcile_in_place_move_for_repair")
}

func (c *Controller) repairExistingEnvironment(ctx context.Context, sessionID string, workerState retainedWorker, discardQueue bool, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::repair_existing_environment")
}

// Record a missing-native-history refusal before its caller returns it,
// so `mj sessions`, the TUI, and Web show the operator instruction even
// when the error stops here.
func (c *Controller) persistMissingNativeHistory(sessionID string, message string) (error, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::persist_missing_native_history")
}

func (c *Controller) recoverMissingParentData(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::recover_missing_parent_data")
}

func (c *Controller) finishParentRecoveryNotice(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, root string, discardQueue bool, executor core.CommandExecutor, relay *sessionruntime.StandaloneSession) (bool, error) {
	panic("unported: mj-controller/src/controller/resume/repair.rs Controller::finish_parent_recovery_notice")
}

func (c *Controller) recoverMissingCheckout(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor, selection *restoreSelection) (core.MaterializedSession, error) {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return core.MaterializedSession{}, fmt.Errorf("unknown session %s", sessionID)
	}
	record := *current
	if _, none := selection.Source.(restoreSourceNone); none && len(selection.Failures) > 0 {
		return core.MaterializedSession{}, fmt.Errorf("no recovery copy verifies: %s", strings.Join(selection.Failures, "; "))
	}
	source := selection.Source
	sourceIdentity := resumeRestoreSourceId(source)
	if sourceIdentity == nil {
		return core.MaterializedSession{}, errors.New("The parent history was kept but its checkout is missing and no recovery copy holds the files.")
	}
	sourceID := restoreSourceIdReceiptKey(sourceIdentity)
	// The transient archive of a mirror source is removed when this returns,
	// after the staging directory below (Rust: the drop order of the locals).
	var transient *checkpoint.TransientArchive
	defer func() {
		if transient == nil {
			return
		}
		if err := transient.Close(); err != nil {
			slog.Warn("could not remove the transient recovery archive", "session_id", sessionID, "error", alternateErrorText(err))
		}
	}()
	var archive *verifiedResumeArchive
	switch selected := source.(type) {
	case restoreSourceLegacyArchive:
		if selection.Archive == nil {
			return core.MaterializedSession{}, errors.New("selected archive was not verified")
		}
		archive = selection.Archive
	case restoreSourceMirror:
		generation := selected.value
		generated, err := c.mirrorRepairArchiveSelected(&record, &generation, true, selection)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		transient = &generated
		checkpointRecord := core.CheckpointMetadata{
			ArchivePath:   generated.Path,
			Sha256:        generated.Sha256,
			CreatedAt:     generation.PublishedAt,
			EventFrontier: 0,
		}
		verified, err := verifyResumeCheckpoint(sessionID, &checkpointRecord)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		archive = &verified
	default:
		return core.MaterializedSession{}, errors.New("The parent history was kept but its checkout is missing and no recovery copy holds the files.")
	}
	for _, repository := range archive.Manifest.Repositories {
		if repository.Metadata.PlainDirectory {
			return core.MaterializedSession{}, errors.New("The missing attached directory was not captured in the recovery copy. Restore that directory and retry Resume; parent history and children were kept.")
		}
	}
	var githubToken *string
	token, found, err := c.githubTokenForRepositoryPreflight(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if found {
		githubToken = &token
	}
	preflight, err := c.preflightRepositorySourcesWithSource(sessionID, record.TargetTemplateID, false, githubToken, executor, selection)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if _, moved := preflight.(core.ResumeRepositorySourcePreflightRepositoryMoved); moved {
		return core.MaterializedSession{}, errors.New("A repository source moved while Resume was starting. Everything was kept; retry Resume to confirm its replacement.")
	}
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := executor.BeginResumableWork(); err != nil {
		return core.MaterializedSession{}, err
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	var destination string
	var worktree *core.ManagedWorktree
	switch effective := checkout.Effective().(type) {
	case core.CheckoutManagedWorktree:
		project, ok := checkout.ProjectDirectory()
		if !ok {
			return core.MaterializedSession{}, errors.New("managed project directory is missing")
		}
		rootPresent, err := directoryAvailable(&backend, effective.Worktree.WorktreeRoot, executor)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if rootPresent {
			destination = project
		} else {
			destination = effective.Worktree.WorktreeRoot
		}
		copied := *effective.Worktree
		worktree = &copied
	case core.CheckoutManagedWorkspace:
		destination, err = resumeCheckoutDirectory(c, sessionID, &backend)
		if err != nil {
			return core.MaterializedSession{}, err
		}
	default:
		return core.MaterializedSession{}, errors.New("The missing attached checkout was not captured for reconstruction. Restore it and retry Resume; parent history and children were kept.")
	}
	targetPath := func(path string) string {
		if (backend.Kind == core.TargetsTargetLocatorSshBare || backend.Kind == core.TargetsTargetLocatorAwsEc2) && !core.IsAbsolute(path) {
			return core.Join("~", path)
		}
		return path
	}
	livePath := func(path string) string {
		if rest, ok := core.PathStripPrefix(path, "~"); ok {
			return rest
		}
		return path
	}
	// The directory whose parent holds the private staging checkout.
	stageBase := func() string {
		if worktree != nil {
			return worktree.WorktreeRoot
		}
		return destination
	}
	pendingCommand := workerstaging.WorkerRecoveryCommand(&backend, root)
	pending, err := executor.Execute(&pendingCommand)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if pending.Status != 0 {
		return core.MaterializedSession{}, errors.New("cannot inspect checkout recovery; everything was kept")
	}
	remoteSpec := root + "/resume-checkout-recovery.json"
	var recovery checkpoint.CheckoutRecoverySpec
	if strings.TrimSpace(core.LossyUTF8(pending.Stdout)) == "checkout-partial" {
		command, err := core.CommandOnLocator(
			core.SshTrafficClassControl,
			&backend,
			sessionID,
			[]string{"cat", remoteSpec},
			"read pending checkout recovery",
		)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		output, err := targets.ExecuteChecked(executor, command)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		if err := json.Unmarshal(output.Stdout, &recovery); err != nil {
			return core.MaterializedSession{}, fmt.Errorf("read pending checkout recovery specification: %w", err)
		}
	} else {
		stageParent, ok := core.HostPathParent(stageBase())
		if !ok {
			return core.MaterializedSession{}, errors.New("checkout has no parent")
		}
		permit, err := store.Require(ctx, sessionID)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		stage := core.Join(stageParent, fmt.Sprintf(".mj-resume-%s-%s", sessionID, permit.OperationID()))
		var stagedCheckout, workspace string
		if original := worktree; original != nil {
			name, ok := core.HostPathFileName(original.WorktreeRoot)
			if !ok {
				return core.MaterializedSession{}, errors.New("checkout has no name")
			}
			stagedRepository := core.Join(stage, name)
			project, ok := checkout.ProjectDirectory()
			if !ok {
				return core.MaterializedSession{}, errors.New("managed project directory is missing")
			}
			relative, ok := core.PathStripPrefix(project, original.WorktreeRoot)
			if !ok {
				return core.MaterializedSession{}, errors.New("prefix not found")
			}
			stagedProject := core.Join(stagedRepository, relative)
			workspace, ok = core.HostPathParent(stagedProject)
			if !ok {
				return core.MaterializedSession{}, errors.New("staged project has no parent")
			}
			if core.HostPathEqual(destination, original.WorktreeRoot) {
				stagedCheckout = stagedRepository
			} else {
				stagedCheckout = stagedProject
			}
		} else {
			var primary *core.ProjectRepository
			if bundle := record.ProjectBundle(&c.Config); bundle != nil {
				primary = bundle.Primary()
			}
			if primary == nil {
				return core.MaterializedSession{}, errors.New("current primary repository is missing")
			}
			stagedCheckout = core.Join(stage, primary.Destination)
			workspace = stage
		}
		profile, err := c.Config.NamedProfile(record.LastProfile)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		additional := []checkpoint.CheckoutRecoveryPublication{}
		if worktree == nil {
			currentWorkspace := targets.WorkspaceRoot(&backend, record.ContainerWorkspace, record.ID)
			directories, err := resumeCheckoutDirectories(c, sessionID, &backend)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			for _, path := range directories {
				if core.HostPathEqual(path, destination) {
					continue
				}
				relative, ok := core.PathStripPrefix(path, currentWorkspace)
				if !ok {
					return core.MaterializedSession{}, errors.New("prefix not found")
				}
				additional = append(additional, checkpoint.CheckoutRecoveryPublication{
					StagedCheckout:      targetPath(core.Join(stage, relative)),
					DestinationCheckout: targetPath(path),
				})
			}
		}
		recovery = checkpoint.CheckoutRecoverySpec{
			Version:             1,
			CheckpointSha256:    sourceID,
			StagingRoot:         targetPath(stage),
			StagedCheckout:      targetPath(stagedCheckout),
			DestinationCheckout: targetPath(destination),
			AdditionalCheckouts: additional,
			Restore: checkpoint.CheckpointRestoreSpec{
				ArchivePath: restoreArchivePath(
					&backend,
					archive.ArchivePath,
					targetPath(root+"/resume-checkout-recovery.hel.zip"),
				),
				WorkspaceRoot:         targetPath(workspace),
				ReportRoot:            nil,
				RelayRoot:             targetPath(root),
				HarnessHome:           targetPath(targets.TargetProfileHome(&backend, sessionID, &profile)),
				RestoreRepositories:   true,
				RestoreNative:         false,
				QueuePolicy:           checkpoint.QueueRestorePolicyRestore,
				PrimaryRepositoryRoot: nil,
			},
		}
	}
	hasParentDir := func(path string) bool {
		return slices.ContainsFunc(core.PathComponentTexts(path), func(component core.PathComponentText) bool {
			return component.Text == ".."
		})
	}
	allowedDestination := core.HostPathEqual(recovery.DestinationCheckout, targetPath(destination))
	if !allowedDestination && worktree != nil {
		if core.HostPathEqual(recovery.DestinationCheckout, targetPath(worktree.WorktreeRoot)) {
			allowedDestination = true
		} else if project, ok := checkout.ProjectDirectory(); ok && core.HostPathEqual(recovery.DestinationCheckout, targetPath(project)) {
			allowedDestination = true
		}
	}
	allowedCheckouts, err := resumeCheckoutDirectories(c, sessionID, &backend)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	for _, publication := range recovery.AdditionalCheckouts {
		known := slices.ContainsFunc(allowedCheckouts, func(path string) bool {
			return core.HostPathEqual(targetPath(path), publication.DestinationCheckout)
		})
		if !known ||
			!core.PathStartsWith(publication.StagedCheckout, recovery.StagingRoot) ||
			hasParentDir(publication.StagedCheckout) ||
			hasParentDir(publication.DestinationCheckout) {
			return core.MaterializedSession{}, errors.New("pending bundle recovery identity changed; all files were kept")
		}
	}
	destination = livePath(recovery.DestinationCheckout)
	stageParent, ok := core.HostPathParent(stageBase())
	if !ok {
		return core.MaterializedSession{}, errors.New("checkout has no parent")
	}
	checkpointMatches := recovery.CheckpointSha256 == sourceID
	if !checkpointMatches && record.Checkpoint != nil && recovery.CheckpointSha256 == record.Checkpoint.Sha256 {
		_, legacy := source.(restoreSourceLegacyArchive)
		checkpointMatches = legacy
	}
	stagingParent, stagingHasParent := core.HostPathParent(recovery.StagingRoot)
	stagingName, stagingHasName := core.HostPathFileName(recovery.StagingRoot)
	if recovery.Version != 1 ||
		!checkpointMatches ||
		!allowedDestination ||
		!stagingHasParent || !core.HostPathEqual(stagingParent, targetPath(stageParent)) ||
		!stagingHasName || !strings.HasPrefix(stagingName, fmt.Sprintf(".mj-resume-%s-", sessionID)) ||
		!core.PathStartsWith(recovery.StagedCheckout, recovery.StagingRoot) ||
		!core.PathStartsWith(recovery.Restore.WorkspaceRoot, recovery.StagingRoot) ||
		hasParentDir(recovery.StagingRoot) ||
		hasParentDir(recovery.StagedCheckout) ||
		hasParentDir(recovery.Restore.WorkspaceRoot) {
		return core.MaterializedSession{}, errors.New("pending checkout recovery identity changed; all files were kept")
	}
	if _, mirror := source.(restoreSourceMirror); mirror {
		// A prior attempt's transient archive is gone. The source ID
		// above binds this retry; pass this attempt's fresh archive path.
		recovery.Restore.ArchivePath = restoreArchivePath(
			&backend,
			archive.ArchivePath,
			targetPath(root+"/resume-checkout-recovery.hel.zip"),
		)
	}
	mkdir, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		&backend,
		sessionID,
		[]string{"mkdir", "-p", root},
		"create parent root for checkout recovery",
	)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if _, err := targets.ExecuteChecked(executor, mkdir); err != nil {
		return core.MaterializedSession{}, err
	}
	staging, err := os.MkdirTemp("", "")
	if err != nil {
		return core.MaterializedSession{}, err
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("could not remove the staged checkout recovery specification", "session_id", sessionID, "error", alternateErrorText(err))
		}
	}()
	localSpec := filepath.Join(staging, "checkout-spec.json")
	body, err := core.SerdeJSON(recovery)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := os.WriteFile(localSpec, body, 0o666); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := uploadCheckpointSpec(executor, &backend, sessionID, localSpec, remoteSpec); err != nil {
		return core.MaterializedSession{}, err
	}
	available, err := directoryAvailable(&backend, destination, executor)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	missing := !available
	for _, publication := range recovery.AdditionalCheckouts {
		available, err := directoryAvailable(&backend, livePath(publication.DestinationCheckout), executor)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		missing = missing || !available
	}
	if missing {
		if staged := worktree; staged != nil {
			originalRoot := staged.WorktreeRoot
			name, ok := core.HostPathFileName(originalRoot)
			if !ok {
				return core.MaterializedSession{}, errors.New("checkout has no name")
			}
			staged.WorktreeRoot = core.Join(livePath(recovery.StagingRoot), name)
			if !core.HostPathEqual(destination, originalRoot) {
				staged.Kind = core.ManagedCheckoutKindClone
			}
			if staged.Kind.Equal(core.ManagedCheckoutKindWorktree) {
				recoveryRef, err := preserveRetainedManagedWorktreeBranch(executor, staged)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				executor.NotifyNotice(fmt.Sprintf("The retained branch tip is kept at %s while the missing checkout is recovered.", recoveryRef))
			}
			if _, err := restoreManagedWorktree(executor, staged); err != nil {
				return core.MaterializedSession{}, err
			}
		} else {
			bundle, err := backendSessionBundle(&record, &c.Config, executor)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			existingRepositories := map[string]struct{}{}
			for _, repository := range bundle.Repositories {
				dotGit := core.Join(core.Join(livePath(recovery.Restore.WorkspaceRoot), repository.Destination), ".git")
				present, err := directoryAvailable(&backend, dotGit, executor)
				if err != nil {
					return core.MaterializedSession{}, err
				}
				if present {
					existingRepositories[repository.Destination] = struct{}{}
				}
			}
			plan, err := targets.RecoverCheckoutPlan(
				&backend,
				sessionID,
				&bundle,
				livePath(recovery.Restore.WorkspaceRoot),
				githubToken,
				existingRepositories,
			)
			if err != nil {
				return core.MaterializedSession{}, err
			}
			if _, err := plan.ExecuteConcurrent(executor); err != nil {
				return core.MaterializedSession{}, err
			}
		}
	}
	if err := c.prepareSubagentReportDir(sessionID, &backend, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	stagedProfile, hasStagedProfile, err := c.prepareWorkerFiles(ctx, sessionID, &backend, root, executor, workerstaging.LaunchHistoryStored{})
	if err != nil {
		return core.MaterializedSession{}, err
	}
	var staged *string
	if hasStagedProfile {
		staged = &stagedProfile
	}
	if shouldUploadRestoreArchive(&backend) {
		if err := uploadCheckpointSpec(executor, &backend, sessionID, archive.ArchivePath, root+"/resume-checkout-recovery.hel.zip"); err != nil {
			return core.MaterializedSession{}, err
		}
	}
	restore, err := core.CommandOnLocator(
		core.SshTrafficClassBulk,
		&backend,
		sessionID,
		[]string{
			root + "/hel",
			"worker",
			"restore-checkpoint",
			"--spec",
			remoteSpec,
			"--missing-checkout",
		},
		"publish recovered checkout without replacement",
	)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if _, err := targets.ExecuteChecked(executor, restore); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := executor.EndResumableWork("resume recovered checkout"); err != nil {
		return core.MaterializedSession{}, err
	}
	liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, root)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if liveness.Status != 0 {
		return core.MaterializedSession{}, errors.New("cannot establish parent worker state after checkout recovery; everything was kept, retry Resume")
	}
	switch strings.TrimSpace(core.LossyUTF8(liveness.Stdout)) {
	case "alive", "starting":
		return c.restartWorkerAfterCheckoutRecovery(ctx, sessionID, discardQueue, staged, executor)
	case "dead":
		return c.recoverMissingParentData(ctx, sessionID, discardQueue, executor)
	default:
		return core.MaterializedSession{}, errors.New("cannot establish parent worker state after checkout recovery; everything was kept, retry Resume")
	}
}

// The parent's queue and frontier, from the daemon's projection when it has
// one, with the queued mailbox wakes it could not restore. The projection
// keeps no payload for a queued wake, and the worker that held it is gone:
// take it from the recovery copy when that holds it, and otherwise leave the
// wake out. The caller reports those once its restore has succeeded.
func currentParentProjection(sessionID string, archived *core.CanonicalSessionSnapshot, queuePolicy checkpoint.QueueRestorePolicy) (core.CanonicalSessionSnapshot, []string, error) {
	materialized, err := store.LoadMaterializedSession(sessionID)
	if err != nil {
		return core.CanonicalSessionSnapshot{}, nil, err
	}
	if materialized == nil {
		if archived == nil {
			return core.CanonicalSessionSnapshot{}, nil, errors.New("No durable parent relay state or recovery copy is available; files and children were kept. Supply a recovery copy and retry Resume.")
		}
		return core.DeepClone(*archived), nil, nil
	}
	canonical, err := transcript.CanonicalSessionFromMaterializedOwned(*materialized)
	if err != nil {
		return core.CanonicalSessionSnapshot{}, nil, err
	}
	if !queuePolicy.KeepsQueue() {
		return canonical, nil, nil
	}
	var lost []string
	kept := canonical.QueuedPrompts[:0]
	for _, queued := range canonical.QueuedPrompts {
		if len(queued.Content) != 0 || !core.CarriesMailboxWake(queued.CommandID) {
			kept = append(kept, queued)
			continue
		}
		// A wake requeued by a worker restart after the copy was taken is its
		// restart continuation, which carries the same prompt.
		wake := core.CarriedCommand(queued.CommandID)
		var saved *core.CanonicalQueuedPrompt
		if archived != nil {
			for i := range archived.QueuedPrompts {
				candidate := &archived.QueuedPrompts[i]
				if len(candidate.Content) != 0 && core.CarriedCommand(candidate.CommandID) == wake {
					saved = candidate
					break
				}
			}
		}
		if saved != nil {
			queued.Content = slices.Clone(saved.Content)
			kept = append(kept, queued)
			continue
		}
		lost = append(lost, queued.CommandID)
	}
	canonical.QueuedPrompts = kept
	// The recovery copy's hold describes the frontier it was cut at, which can
	// be older than the queue restored from the projection. Use the steering
	// the projection recorded for this exact frontier when it has one; fall
	// back to the copy only when no projection covered that frontier.
	projected, err := store.LoadSessionSteering(sessionID)
	if err != nil {
		return core.CanonicalSessionSnapshot{}, nil, err
	}
	if projected != nil && (projected.ThroughOrdinal != canonical.EventFrontier || projected.ThroughDigest != canonical.EventFrontierDigest) {
		projected = nil
	}
	queuedPromptHeld := func(queuedPromptID string) bool {
		return slices.ContainsFunc(canonical.QueuedPrompts, func(queued core.CanonicalQueuedPrompt) bool {
			return queued.CommandID == queuedPromptID
		})
	}
	canonical.UncertainSteering = nil
	if projected != nil {
		if steering := projected.Steering; steering != nil && steering.HoldsQueue() && queuedPromptHeld(steering.QueuedPromptID) {
			canonical.UncertainSteering = &core.CanonicalUncertainSteering{
				CommandID:      steering.CommandID,
				ActivePromptID: steering.ActivePromptID,
				QueuedPromptID: steering.QueuedPromptID,
				Message:        steering.Message,
			}
		}
	} else if archived != nil && archived.UncertainSteering != nil && queuedPromptHeld(archived.UncertainSteering.QueuedPromptID) {
		held := core.DeepClone(*archived.UncertainSteering)
		canonical.UncertainSteering = &held
	}
	return canonical, lost, nil
}

// Tell the person which queued mailbox wakes a recovered parent left out.
func reportLostWakes(executor core.CommandExecutor, sessionID string, lost []string) {
	if len(lost) == 0 {
		return
	}
	debug := make([]string, len(lost))
	for i, id := range lost {
		debug[i] = core.RustDebugString(id)
	}
	slog.Warn("queued mailbox wakes left with their worker; they are not in the recovered queue",
		"session_id", sessionID, "lost", "["+strings.Join(debug, ", ")+"]")
	executor.NotifyNotice(lostWakesNotice(len(lost), "recovered", "only the stopped worker held their prompts"))
}

func (c *Controller) recoverParentRuntimeFromStore(ctx context.Context, sessionID string, discardQueue bool, executor core.CommandExecutor) (core.MaterializedSession, error) {
	backend, root, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	dead, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, root)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if !workerLivenessIsDead(dead) {
		return core.MaterializedSession{}, errors.New("Parent runtime cannot be reconstructed while its worker may be live; everything was kept. Retry Resume.")
	}
	queuePolicy := checkpoint.QueueRestorePolicyRestore
	if discardQueue {
		queuePolicy = checkpoint.QueueRestorePolicyDiscard
	}
	canonical, lostWakes, err := currentParentProjection(sessionID, nil, queuePolicy)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	seed, err := checkpoint.RelaySeedForRestore(&canonical, true, queuePolicy)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := executor.BeginResumableWork(); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := c.prepareSubagentReportDir(sessionID, &backend, executor); err != nil {
		return core.MaterializedSession{}, err
	}
	stagedProfile, hasStagedProfile, err := c.prepareWorkerFiles(ctx, sessionID, &backend, root, executor, workerstaging.LaunchHistoryStored{})
	if err != nil {
		return core.MaterializedSession{}, err
	}
	var staged *string
	if hasStagedProfile {
		staged = &stagedProfile
	}
	workspace, err := resumeCheckoutDirectory(c, sessionID, &backend)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	targetPath := func(text string) string {
		if (backend.Kind == core.TargetsTargetLocatorSshBare || backend.Kind == core.TargetsTargetLocatorAwsEc2) && !core.IsAbsolute(text) {
			return core.Join("~", text)
		}
		return text
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.MaterializedSession{}, fmt.Errorf("unknown session %s", sessionID)
	}
	profile, err := c.Config.NamedProfile(session.LastProfile)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	spec := checkpoint.CheckpointRestoreSpec{
		ArchivePath:           core.Join(targetPath(root), "resume-parent-recovery.hel.zip"),
		WorkspaceRoot:         targetPath(workspace),
		ReportRoot:            nil,
		RelayRoot:             targetPath(root),
		HarnessHome:           targetPath(targets.TargetProfileHome(&backend, sessionID, &profile)),
		RestoreRepositories:   false,
		RestoreNative:         false,
		QueuePolicy:           queuePolicy,
		PrimaryRepositoryRoot: nil,
	}
	staging, err := os.MkdirTemp("", "")
	if err != nil {
		return core.MaterializedSession{}, err
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			slog.Warn("could not remove the staged parent recovery specification", "session_id", sessionID, "error", alternateErrorText(err))
		}
	}()
	localSpec := filepath.Join(staging, "parent-store-spec.json")
	localSeed := filepath.Join(staging, "parent-store-seed.json")
	specBody, err := core.SerdeJSON(spec)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := os.WriteFile(localSpec, specBody, 0o666); err != nil {
		return core.MaterializedSession{}, err
	}
	seedBody, err := core.SerdeJSON(seed)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if err := os.WriteFile(localSeed, seedBody, 0o666); err != nil {
		return core.MaterializedSession{}, err
	}
	remoteSpec := root + "/resume-parent-recovery.json"
	remoteSeed := root + "/resume-parent-current-seed.json"
	if err := uploadCheckpointSpec(executor, &backend, sessionID, localSpec, remoteSpec); err != nil {
		return core.MaterializedSession{}, err
	}
	if err := uploadCheckpointSpec(executor, &backend, sessionID, localSeed, remoteSeed); err != nil {
		return core.MaterializedSession{}, err
	}
	rebuild, err := core.CommandOnLocator(
		core.SshTrafficClassBulk,
		&backend,
		sessionID,
		[]string{
			root + "/hel",
			"worker",
			"restore-checkpoint",
			"--spec",
			remoteSpec,
			"--missing-parent",
			"--relay-seed",
			remoteSeed,
		},
		"rebuild missing parent relay from durable state",
	)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if _, err := targets.ExecuteChecked(executor, rebuild); err != nil {
		return core.MaterializedSession{}, err
	}
	reportLostWakes(executor, sessionID, lostWakes)
	if err := executor.EndResumableWork("start reconstructed parent runtime"); err != nil {
		return core.MaterializedSession{}, err
	}
	return c.repairExistingEnvironment(ctx, sessionID, retainedWorkerInstalled{value: staged}, discardQueue, executor)
}
