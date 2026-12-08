// Port of mj-controller/src/controller/resume.rs.

// Resuming a stopped session onto a profile and target.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type resumeRepositoryBundles struct {
	checkpointSHA256 string
	repositories     []checkpoint.CheckpointRepositoryBundle
}

type restoreSourceId interface{ isRestoreSourceId() }

type restoreSourceIdLegacyArchive struct {
	sha256    string
	createdAt string
}

type restoreSourceIdMirror struct {
	buildDir       string
	manifestSHA256 string
}

func (restoreSourceIdLegacyArchive) isRestoreSourceId() {}
func (restoreSourceIdMirror) isRestoreSourceId()        {}

type selectedMirror struct {
	BuildDir       string
	ManifestSHA256 string
	PublishedAt    string
	IsSealed       bool
}

// Rust: `From::from` for `SelectedMirror`.
func selectedMirrorFromSessionMirrorRecord(mirror *store.SessionMirrorRecord) selectedMirror {
	panic("unported: mj-controller/src/controller/resume.rs SelectedMirror::from")
}

type restoreSource interface{ isRestoreSource() }

type restoreSourceLegacyArchive struct {
	value core.CheckpointMetadata
}

type restoreSourceMirror struct {
	value selectedMirror
}

type restoreSourceNone struct{}

func (restoreSourceLegacyArchive) isRestoreSource() {}
func (restoreSourceMirror) isRestoreSource()        {}
func (restoreSourceNone) isRestoreSource()          {}

// Rust: `RestoreSource::id`.
func resumeRestoreSourceId(self restoreSource) restoreSourceId {
	panic("unported: mj-controller/src/controller/resume.rs RestoreSource::id")
}

// Rust: `RestoreSourceId::receipt_key`.
func restoreSourceIdReceiptKey(self restoreSourceId) string {
	panic("unported: mj-controller/src/controller/resume.rs RestoreSourceId::receipt_key")
}

func mirrorMissingRepositories(session *core.SessionRecord, config *core.Config, mirror *store.SessionMirrorRecord) ([]string, error) {
	panic("unported: mj-controller/src/controller/resume.rs mirror_missing_repositories")
}

func mirrorRestoreNotice(generation *selectedMirror) (string, bool) {
	panic("unported: mj-controller/src/controller/resume.rs mirror_restore_notice")
}

func mirrorMissingRepositoriesNotice(missing []string) (string, bool) {
	panic("unported: mj-controller/src/controller/resume.rs mirror_missing_repositories_notice")
}

func ensureMirrorCheckoutOwned(source restoreSource, checkout core.Checkout) error {
	panic("unported: mj-controller/src/controller/resume.rs ensure_mirror_checkout_owned")
}

// Resolve inherited container-only settings once for both Move and Resume.
func destinationSettings(target core.TargetTemplate, inheritedSize core.SessionResourceAllocation, inheritedMounts []core.AdditionalMount, requestedSize core.SessionResourceAllocation, requestedMounts *[]core.AdditionalMount) (core.SessionResourceAllocation, []core.AdditionalMount, *string) {
	panic("unported: mj-controller/src/controller/resume.rs destination_settings")
}

// Decode a published mirror manifest and verify every file it names.
func verifyPublishedMirror(sessionID string, generation *store.SessionMirrorRecord) (checkpoint.VerifiedPublishedMirror, error) {
	panic("unported: mj-controller/src/controller/resume.rs verify_published_mirror")
}

func verifyPublishedMirrorScope(sessionID string, generation *store.SessionMirrorRecord, scope restoreScope) (checkpoint.VerifiedPublishedMirror, *core.SyncWorkerFields, error) {
	panic("unported: mj-controller/src/controller/resume.rs verify_published_mirror_scope")
}

// A verified recovery copy, its repository coverage, and rejected candidates.
type restoreSelection struct {
	Source              restoreSource
	MissingRepositories []string
	Failures            []string
	Archive             *verifiedResumeArchive
	Mirror              *checkpoint.VerifiedPublishedMirror
	MirrorFields        *core.SyncWorkerFields
}

func (r *restoreSelection) intoSource() (restoreSource, error) {
	panic("unported: mj-controller/src/controller/resume.rs RestoreSelection::into_source")
}

type restoreScope int

const (
	restoreScopeFullRestore restoreScope = iota
	restoreScopeGitOnly
)

func selectRestoreSource(session *core.SessionRecord, config *core.Config, scope restoreScope, exactGeneration *int64) (restoreSelection, error) {
	panic("unported: mj-controller/src/controller/resume.rs select_restore_source")
}

// The exact recovery copy Resume would select for a gone source.
type MoveRecoverySource struct {
	Notice core.MoveRecoveryNotice
}

func ResumeMoveRecoverySource(controller *Controller, sessionID string) (MoveRecoverySource, error) {
	panic("unported: mj-controller/src/controller/resume.rs move_recovery_source")
}

func validateMirrorGitPreflight(sessionDir string, manifest *checkpoint.Manifest, worktree *core.ManagedWorktree, destination core.ManagedWorktreeTarget, retainedOwner *struct {
	V0 core.ManagedWorktreeTarget
	V1 string
}, ownerName string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/resume.rs validate_mirror_git_preflight")
}

// Nested in `validate_mirror_git_preflight` in Rust.
type validateMirrorGitPreflightMirrorCheckout struct {
	checkoutSubdirectory *string
}

func validateMirrorRestoreLocation(session *core.SessionRecord, config *core.Config, targetID string, manifest *checkpoint.Manifest, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/resume.rs validate_mirror_restore_location")
}

type snapshotOrigin interface{ isSnapshotOrigin() }

type snapshotOriginConfigured struct {
	value string
}

type snapshotOriginRetained struct {
	checkout string
	owner    *struct {
		V0 core.ManagedWorktreeTarget
		V1 string
	}
	ownerName string
}

func (snapshotOriginConfigured) isSnapshotOrigin() {}
func (snapshotOriginRetained) isSnapshotOrigin()   {}

func validateSnapshotOrigin(origin snapshotOrigin, prerequisites []string, worktree *core.ManagedWorktree, destination core.ManagedWorktreeTarget, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/resume.rs validate_snapshot_origin")
}

func (c *Controller) ensureMirrorSessionOwned(source restoreSource, sessionID string) error {
	panic("unported: mj-controller/src/controller/resume.rs Controller::ensure_mirror_session_owned")
}

// The Move record retains its source after destination settings are applied.
func moveDestinationNotice(target core.TargetTemplate, operation *core.MoveOperation) (string, bool) {
	panic("unported: mj-controller/src/controller/resume.rs move_destination_notice")
}

// A small timing scope for the expensive resume phases. Target commands
// already trace their own durations; this covers controller-side work and
// lets an operator see where a slow resume spent its wall-clock budget.
type resumePhaseTimer struct {
	sessionID string
	phase     string
	started   time.Time
}

// Rust: `ResumePhaseTimer::new`.
func newResumePhaseTimer(sessionID string, phase string) resumePhaseTimer {
	panic("unported: mj-controller/src/controller/resume.rs ResumePhaseTimer::new")
}

// Rust: `Drop::drop`.
func (r *resumePhaseTimer) Drop() {
	panic("unported: mj-controller/src/controller/resume.rs ResumePhaseTimer::drop")
}

// Muse has one workspace root, and its native restore relocates its
// metadata.
func (c *Controller) validateMuseResumeDestination(source *core.SessionRecord, destinationHarness core.HarnessKind, targetID string) error {
	panic("unported: mj-controller/src/controller/resume.rs Controller::validate_muse_resume_destination")
}

// Prove that each configured repository source still supplies the commit
// boundary its checkpoint bundle expects, before provisioning anything,
// and describe a local checkout's conversion so a person can confirm it.
func (c *Controller) PreflightResumeRepositorySources(ctx context.Context, sessionID string, targetID string, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	receipt, ready, err := c.repairPreflightReceipt(sessionID, targetID, executor)
	if err != nil {
		return nil, err
	}
	if ready {
		return core.ResumeRepositorySourcePreflightReady{Value: receipt}, nil
	}
	// Raw-checkout preflight reads its selected recovery copy and does not
	// check bundle bases. Looking up an App token here could inspect a lost
	// local repository before we have selected that copy.
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return nil, err
	}
	var githubToken *string
	if _, raw := checkout.ProjectDirectory(); !raw {
		token, found, err := c.githubTokenForRepositoryPreflight(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		if found {
			githubToken = &token
		}
	}
	return c.preflightRepositorySources(sessionID, targetID, true, githubToken, executor)
}

// Preflight when the caller already resolved the session's token and must
// keep the remaining repository checks synchronous.
func (c *Controller) PreflightResumeRepositorySourcesWithToken(sessionID string, targetID string, githubToken *string, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	return c.preflightRepositorySources(sessionID, targetID, true, githubToken, executor)
}

// Retained placements can repair without repository credentials or an
// archive, but a raw conversion still needs its preview and confirmation.
func (c *Controller) repairPreflightReceipt(sessionID string, targetID string, executor core.CommandExecutor) (core.ResumeRepositorySourceReceipt, bool, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.ResumeRepositorySourceReceipt{}, false, errors.New("session missing")
	}
	if session.State != core.SessionStateError || session.Target == nil {
		return core.ResumeRepositorySourceReceipt{}, false, nil
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		selection, selectErr := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
		if selectErr != nil {
			return core.ResumeRepositorySourceReceipt{}, false, selectErr
		}
		source, sourceErr := selection.intoSource()
		if sourceErr != nil {
			return core.ResumeRepositorySourceReceipt{}, false, sourceErr
		}
		if ownedErr := c.ensureMirrorSessionOwned(source, sessionID); ownedErr != nil {
			return core.ResumeRepositorySourceReceipt{}, false, ownedErr
		}
		return core.ResumeRepositorySourceReceipt{}, false, err
	}
	plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &c.Config, targetID)
	if err != nil {
		return core.ResumeRepositorySourceReceipt{}, false, err
	}
	if plan == client.ResumePlanRawToWorkspace || plan == client.ResumePlanNeedsDaemonDecision {
		return core.ResumeRepositorySourceReceipt{}, false, nil
	}
	// Advisory only: the lifecycle owner reclassifies under its permit.
	// Unknown evidence is not permission to demand archive credentials.
	// The Rust preflight is synchronous; its cancellation arrives through the
	// executor, so this probe has no context of its own.
	if available, err := resumeCheckoutAvailable(context.Background(), c, sessionID, executor); err == nil && !available {
		return core.ResumeRepositorySourceReceipt{}, false, nil
	}
	return core.ResumeRepositorySourceReceipt{
		SessionID:        sessionID,
		BundleID:         session.BundleID,
		CheckpointSha256: "",
		Repositories:     []core.ProjectRepository{},
	}, true, nil
}

// `describe_conversion` buys the conversion preview with a read of the
// checkout and a question to its remote. The resume itself only needs to
// know whether a configured source moved, and the person has already
// confirmed by then, so it asks for the cheap answer.
func (c *Controller) preflightRepositorySources(sessionID string, targetID string, describeConversion bool, githubToken *string, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, errors.New("session missing")
	}
	checkoutMissing := false
	if (session.State == core.SessionStateError || session.State == core.SessionStateRunning) && session.Target != nil {
		needsDaemonDecision := false
		if checkout, err := c.State.Checkout(sessionID); err == nil {
			if plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &c.Config, targetID); err == nil {
				needsDaemonDecision = plan == client.ResumePlanNeedsDaemonDecision
			}
		}
		if !needsDaemonDecision {
			// The Rust preflight is synchronous; cancellation arrives through
			// the executor, so this classification has no context of its own.
			_, checkoutMissing = classifyResumeEnvironment(context.Background(), c, sessionID, executor).(resumeEnvironmentCheckoutMissing)
		}
	}
	scope := restoreScopeFullRestore
	if checkoutMissing {
		scope = restoreScopeGitOnly
	}
	selection, err := selectRestoreSource(session, &c.Config, scope, nil)
	if err != nil {
		return nil, err
	}
	return c.preflightRepositorySourcesWithSource(sessionID, targetID, describeConversion, githubToken, executor, &selection)
}

func (c *Controller) preflightRepositorySourcesWithSource(sessionID string, targetID string, describeConversion bool, githubToken *string, executor core.CommandExecutor, selected *restoreSelection) (core.ResumeRepositorySourcePreflight, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	if describeConversion {
		receipt, ready, err := c.repairPreflightReceipt(sessionID, targetID, executor)
		if err != nil {
			return nil, err
		}
		if ready {
			return core.ResumeRepositorySourcePreflightReady{Value: receipt}, nil
		}
	}
	selection := selected
	if selection == nil {
		owned, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
		if err != nil {
			return nil, err
		}
		selection = &owned
	}
	if _, none := selection.Source.(restoreSourceNone); none && len(selection.Failures) != 0 {
		return nil, fmt.Errorf("no recovery copy verifies: %s", strings.Join(selection.Failures, "; "))
	}
	source := selection.Source
	if err := c.ensureMirrorSessionOwned(source, sessionID); err != nil {
		return nil, err
	}
	if _, none := source.(restoreSourceNone); none {
		return nil, errors.New("session has no checkpoint")
	}
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return nil, err
	}
	plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &c.Config, targetID)
	if err != nil {
		return nil, err
	}
	// A target that does not name a managed-worktree host is no destination
	// to check (Rust: `managed_worktree_target(..).ok()`).
	managedTarget := func(templateID string) core.ManagedWorktreeTarget {
		template, found := c.Config.Targets[templateID]
		if !found {
			return nil
		}
		target, err := client.ManagedWorktreeTarget(template)
		if err != nil {
			return nil
		}
		return target
	}
	conversionWorkspace := func() (string, error) {
		if session.ContainerWorkspace != nil {
			return *session.ContainerWorkspace, nil
		}
		return core.NewContainerWorkspace(session.ID)
	}
	if describeConversion && plan == client.ResumePlanNeedsDaemonDecision {
		var reason *string
		classification, err := ClassifyTargetLoss(c, sessionID, executor)
		switch {
		case err != nil:
			text := "the host is not confirmed lost; restore access and resume it there"
			reason = &text
		default:
			switch classification.(type) {
			case TargetLossClassificationLost:
			case TargetLossClassificationReachable:
				text := "the recorded host is reachable; resume it there"
				reason = &text
			default:
				text := "the host is not confirmed lost; restore access and resume it there"
				reason = &text
			}
		}
		if reason != nil {
			return nil, errors.New(remoteRawRecoveryRefusal(session, checkout, *reason))
		}
	}
	if mirrorSource, isMirror := source.(restoreSourceMirror); isMirror {
		generation := mirrorSource.value
		if selection.Mirror == nil {
			return nil, errors.New("selected mirror was not verified")
		}
		manifest := *selection.Mirror.Manifest()
		manifest.Files = slices.Clone(manifest.Files)
		manifest.RepositoriesCovered = slices.Clone(manifest.RepositoriesCovered)
		var primary string
		if manifest.PrimaryRepository != nil {
			primary = *manifest.PrimaryRepository
		} else if _, raw := checkout.ProjectDirectory(); raw {
			primary = HostCheckoutRepository
		} else if bundle := session.ProjectBundle(&c.Config); bundle != nil {
			primary = bundle.PrimaryRepo
		} else {
			primary = HostCheckoutRepository
		}
		manifest.PrimaryRepository = &primary
		manifest.Files = slices.DeleteFunc(manifest.Files, func(file checkpoint.ManifestFile) bool {
			id, _, isGitPart := checkpoint.GitPart(file.Path, primary)
			return isGitPart && slices.Contains(selection.MissingRepositories, id)
		})
		manifest.RepositoriesCovered = slices.DeleteFunc(manifest.RepositoriesCovered, func(id string) bool {
			return slices.Contains(selection.MissingRepositories, id)
		})
		if len(manifest.RepositoriesCovered) == 0 && !slices.ContainsFunc(manifest.Files, func(file checkpoint.ManifestFile) bool {
			return strings.HasPrefix(file.Path, "git/")
		}) {
			manifest.GitOrdinal = nil
		}
		sessionDir := core.CurrentDataLayout().SessionMirrorBuildDir(sessionID, "")
		destination := managedTarget(targetID)
		ownerTarget := managedTarget(session.TargetTemplateID)
		var retainedOwner *struct {
			V0 core.ManagedWorktreeTarget
			V1 string
		}
		if ownerCheckout, raw := checkout.ProjectDirectory(); raw && ownerTarget != nil {
			retainedOwner = &struct {
				V0 core.ManagedWorktreeTarget
				V1 string
			}{ownerTarget, ownerCheckout}
		}
		if err := validateMirrorGitPreflight(
			sessionDir,
			&manifest,
			checkout.ManagedWorktree(),
			destination,
			retainedOwner,
			session.TargetTemplateID,
			executor,
		); err != nil {
			return nil, err
		}
		receipt := core.ResumeRepositorySourceReceipt{
			SessionID:        sessionID,
			BundleID:         session.BundleID,
			CheckpointSha256: restoreSourceIdReceiptKey(resumeRestoreSourceId(source)),
			Repositories:     []core.ProjectRepository{},
		}
		if describeConversion && (plan == client.ResumePlanRawToWorkspace || plan == client.ResumePlanNeedsDaemonDecision) {
			primary := ""
			if manifest.PrimaryRepository != nil {
				primary = *manifest.PrimaryRepository
			}
			gitPart := func(file *checkpoint.ManifestFile, name string) bool {
				id, partName, isGitPart := checkpoint.GitPart(file.Path, primary)
				return isGitPart && id == HostCheckoutRepository && partName == name
			}
			if manifest.HistoryOnly {
				var conversion rawToWorkspaceConversion
				var err error
				if plan == client.ResumePlanNeedsDaemonDecision {
					conversion, err = planRawHistoryOnlyMirror(session, &c.Config, executor)
				} else {
					conversion, err = planRawToWorkspaceForSession(session, checkout, &c.Config, executor)
				}
				if err != nil {
					return nil, err
				}
				workspace, err := conversionWorkspace()
				if err != nil {
					return nil, err
				}
				branch := "origin default branch"
				var cause string
				if plan == client.ResumePlanNeedsDaemonDecision {
					cause = "The original checkout was lost with its host; its local changes cannot be recovered."
				} else {
					cause = "The checkout's Git changes were not captured in this recovery copy."
				}
				description := fmt.Sprintf("History-only mirror from %s. %s The session will start from the origin's default branch.", generation.PublishedAt, cause)
				return core.ResumeRepositorySourcePreflightConvertingRawCheckout{
					Receipt: receipt,
					Preview: &core.RawConversionPreview{
						Checkout:             conversion.checkout,
						Destination:          core.Join(workspace, conversion.destination),
						Branch:               &branch,
						FetchURL:             conversion.source.FetchURL,
						PushURLs:             conversion.source.PushURLs,
						DefaultBranch:        "unknown",
						UnpushedCommits:      0,
						StagedFiles:          0,
						UnstagedFiles:        0,
						UntrackedFiles:       0,
						UntrackedBytes:       0,
						HostCheckoutRetained: false,
						CaptureDescription:   &description,
					},
				}, nil
			}
			if plan == client.ResumePlanRawToWorkspace && !slices.ContainsFunc(manifest.Files, func(file checkpoint.ManifestFile) bool {
				return gitPart(&file, "metadata.json")
			}) {
				preview, err := RawConversionPreviewFor(session, checkout, &c.Config, executor)
				if err != nil {
					return nil, err
				}
				return core.ResumeRepositorySourcePreflightConvertingRawCheckout{Receipt: receipt, Preview: &preview}, nil
			}
			fileIndex := slices.IndexFunc(manifest.Files, func(file checkpoint.ManifestFile) bool {
				return gitPart(&file, "metadata.json")
			})
			if fileIndex < 0 {
				return nil, errors.New("selected mirror has no raw checkout Git metadata")
			}
			var snapshot core.WorkspaceSnapshotMetadata
			if err := readPublishedMirrorJSON(sessionDir, &manifest.Files[fileIndex], &snapshot); err != nil {
				return nil, err
			}
			_, templates, err := c.mirrorRepositoryTemplates(session, &manifest, selection.MissingRepositories)
			if err != nil {
				return nil, err
			}
			if len(templates) == 0 {
				return nil, errors.New("selected mirror has no raw checkout repository")
			}
			metadata := templates[len(templates)-1]
			metadata.Origin = ""
			if snapshot.OriginURL != nil {
				metadata.Origin = *snapshot.OriginURL
			}
			metadata.Branch = nil
			if snapshot.Head.Kind == core.SnapshotHeadBranch {
				name := snapshot.Head.Name
				metadata.Branch = &name
			}
			checkoutIndex := slices.IndexFunc(manifest.Files, func(file checkpoint.ManifestFile) bool {
				return gitPart(&file, "checkout.json")
			})
			if checkoutIndex < 0 {
				return nil, errors.New("selected mirror has no raw checkout location")
			}
			var captured preflightRepositorySourcesWithSourceCapturedCheckout
			if err := readPublishedMirrorJSON(sessionDir, &manifest.Files[checkoutIndex], &captured); err != nil {
				return nil, err
			}
			metadata.CheckoutSubdirectory = captured.CheckoutSubdirectory
			originDelta := snapshot
			metadata.OriginDelta = &originDelta
			conversion, err := planRawToWorkspaceFromMetadata(session, &metadata, &c.Config, executor)
			if err != nil {
				return nil, err
			}
			// The capture does not include the origin's current default branch.
			// Provisioning authenticates when it clones the selected origin.
			workspace, err := conversionWorkspace()
			if err != nil {
				return nil, err
			}
			tracked := "Captured tracked edits will be restored."
			if snapshot.WorkingStateSkipped {
				tracked = "Tracked edits were not captured."
			}
			description := fmt.Sprintf("Mirror captured at %s. %s Live dirty counts and untracked sizes are unknown; untracked files and submodule changes are not captured. The original checkout is not consulted.", generation.PublishedAt, tracked)
			return core.ResumeRepositorySourcePreflightConvertingRawCheckout{
				Receipt: receipt,
				Preview: &core.RawConversionPreview{
					Checkout:        conversion.checkout,
					Destination:     core.Join(workspace, conversion.destination),
					Branch:          metadata.Branch,
					FetchURL:        conversion.source.FetchURL,
					PushURLs:        conversion.source.PushURLs,
					DefaultBranch:   "unknown",
					UnpushedCommits: 0,
					StagedFiles:     0,
					UnstagedFiles:   0,
					UntrackedFiles:  0,
					UntrackedBytes:  0,
					// NeedsDaemonDecision reaches here only with confirmed host loss.
					HostCheckoutRetained: conversion.retire == nil && plan != client.ResumePlanNeedsDaemonDecision,
					CaptureDescription:   &description,
				},
			}, nil
		}
		return core.ResumeRepositorySourcePreflightReady{Value: receipt}, nil
	}
	legacy, isLegacy := source.(restoreSourceLegacyArchive)
	if !isLegacy {
		return nil, errors.New("session has no checkpoint")
	}
	checkpointMetadata := legacy.value

	legacyKey := restoreSourceIdReceiptKey(restoreSourceIdLegacyArchive{
		sha256:    checkpointMetadata.Sha256,
		createdAt: checkpointMetadata.CreatedAt,
	})
	if _, raw := checkout.ProjectDirectory(); raw {
		// A raw session resumes from its live checkout. Its accepted
		// snapshot can outlive its configuration entry, so raw preflight
		// does not require the bundle to remain configured.
		receipt := core.ResumeRepositorySourceReceipt{
			SessionID:        sessionID,
			BundleID:         session.BundleID,
			CheckpointSha256: legacyKey,
			Repositories:     []core.ProjectRepository{},
		}
		if describeConversion && plan == client.ResumePlanNeedsDaemonDecision {
			if selection.Archive == nil {
				return nil, errors.New("selected archive was not verified")
			}
			manifest := &selection.Archive.Manifest
			if len(manifest.Repositories) != 1 {
				return nil, errors.New("a raw checkout can only transition with a single-repository archive")
			}
			repository := &manifest.Repositories[0]
			if !repository.Metadata.ReviewRefsMetadataOnly || repository.Metadata.OriginDelta != nil {
				return nil, errors.New("this older raw checkpoint cannot restore a lost checkout")
			}
			conversion, err := planRawToWorkspaceFromMetadata(session, &repository.Metadata, &c.Config, executor)
			if err != nil {
				return nil, err
			}
			// The archive has no current view of the remote's default branch.
			defaultBranch := "unknown"
			workspace, err := conversionWorkspace()
			if err != nil {
				return nil, err
			}
			branch := "origin default branch"
			description := fmt.Sprintf("History-only checkpoint from %s. If the host is confirmed lost, the original checkout and its local changes cannot be recovered; the session will start from the origin's default branch.", checkpointMetadata.CreatedAt)
			return core.ResumeRepositorySourcePreflightConvertingRawCheckout{
				Receipt: receipt,
				Preview: &core.RawConversionPreview{
					Checkout:             conversion.checkout,
					Destination:          core.Join(workspace, conversion.destination),
					Branch:               &branch,
					FetchURL:             conversion.source.FetchURL,
					PushURLs:             conversion.source.PushURLs,
					DefaultBranch:        defaultBranch,
					UnpushedCommits:      0,
					StagedFiles:          0,
					UnstagedFiles:        0,
					UntrackedFiles:       0,
					UntrackedBytes:       0,
					HostCheckoutRetained: false,
					CaptureDescription:   &description,
				},
			}, nil
		}
		// A conversion reads the checkout and its remote so the person
		// sees what will travel. Planning failures (no network remote, an
		// unreachable remote, a dirty submodule) are this preflight's
		// error, which every surface already reports.
		if describeConversion && plan == client.ResumePlanRawToWorkspace {
			preview, err := RawConversionPreviewFor(session, checkout, &c.Config, executor)
			if err != nil {
				return nil, err
			}
			return core.ResumeRepositorySourcePreflightConvertingRawCheckout{Receipt: receipt, Preview: &preview}, nil
		}
		return core.ResumeRepositorySourcePreflightReady{Value: receipt}, nil
	}
	manifest, repositories, err := checkpoint.ReadCheckpointManifestAndRepositoryBundles(checkpointMetadata.ArchivePath)
	if err != nil {
		return nil, err
	}
	// The destination checks the delta's prerequisites after cloning the
	// archived origin, which may only be reachable from that target.
	for index := range manifest.Repositories {
		delta := manifest.Repositories[index].Metadata.OriginDelta
		if delta == nil || delta.OriginURL == nil {
			continue
		}
		if err := validateSnapshotOrigin(
			snapshotOriginConfigured{value: *delta.OriginURL},
			delta.Prerequisites,
			checkout.ManagedWorktree(),
			managedTarget(targetID),
			executor,
		); err != nil {
			return nil, err
		}
	}
	return c.preflightVerifiedRepositorySources(
		sessionID,
		resumeRepositoryBundles{checkpointSHA256: legacyKey, repositories: repositories},
		nil,
		plan != client.ResumePlanWorkspaceToRaw,
		githubToken,
		executor,
	)
}

// Nested in `preflight_repository_sources_with_source` in Rust.
type preflightRepositorySourcesWithSourceCapturedCheckout struct {
	CheckoutSubdirectory *string `json:"checkout_subdirectory"`
}

func (c *Controller) preflightVerifiedRepositorySources(sessionID string, verified resumeRepositoryBundles, skipRepositoryID *string, useArchivedNetworkSources bool, githubToken *string, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	for index := range verified.repositories {
		origin := verified.repositories[index].Metadata.Origin
		if strings.HasPrefix(origin, "mj-local:") || strings.HasPrefix(origin, "ext::") {
			return nil, errors.New("resuming legacy host-bridge sessions is not supported; start a new network-backed session")
		}
	}
	ready := func(repositories []core.ProjectRepository) core.ResumeRepositorySourcePreflight {
		return core.ResumeRepositorySourcePreflightReady{Value: core.ResumeRepositorySourceReceipt{
			SessionID:        sessionID,
			BundleID:         session.BundleID,
			CheckpointSha256: verified.checkpointSHA256,
			Repositories:     repositories,
		}}
	}
	// The immutable archive supplies network provenance. Local source
	// paths and later host configuration changes are irrelevant.
	if useArchivedNetworkSources && !slices.ContainsFunc(verified.repositories, func(repository checkpoint.CheckpointRepositoryBundle) bool {
		return !repository.Metadata.RemoteWorkspace
	}) {
		return ready([]core.ProjectRepository{}), nil
	}
	if len(verified.repositories) == 0 {
		return ready([]core.ProjectRepository{}), nil
	}
	bundle := session.ProjectBundle(&c.Config)
	if bundle == nil {
		return nil, fmt.Errorf("session bundle %s is missing", core.RustDebugString(session.BundleID))
	}
	configured := make([]core.ProjectRepository, 0, len(verified.repositories))
	for index := range verified.repositories {
		archived := &verified.repositories[index]
		position := slices.IndexFunc(bundle.Repositories, func(repository core.ProjectRepository) bool {
			return repository.ID == archived.Metadata.ID
		})
		if position < 0 {
			return nil, fmt.Errorf("session bundle %s no longer contains repository %s",
				core.RustDebugString(session.BundleID), core.RustDebugString(archived.Metadata.ID))
		}
		configured = append(configured, bundle.Repositories[position])
	}
	// Independent sources are checked at the same time, as rayon's
	// `par_iter` does; a panic in one is raised again here once every check
	// has stopped.
	type outcome struct {
		mismatch *core.ResumeRepositorySourceMismatch
		err      error
	}
	outcomes := make([]outcome, len(verified.repositories))
	var group sync.WaitGroup
	var panicOnce sync.Once
	var panicked any
	for index := range verified.repositories {
		group.Go(func() {
			defer func() {
				if value := recover(); value != nil {
					panicOnce.Do(func() { panicked = value })
				}
			}()
			archived := &verified.repositories[index]
			repository := &configured[index]
			if skipRepositoryID != nil && *skipRepositoryID == repository.ID {
				return
			}
			var acceptedSource *core.NetworkGitSource
			if session.Project != nil {
				if source, found := session.Project.NetworkSources[repository.ID]; found {
					acceptedSource = &source
				}
			}
			missingCommit, missing, err := checkpointSourceMissingCommit(repository, acceptedSource, archived, executor, githubToken)
			if err != nil {
				outcomes[index] = outcome{err: err}
				return
			}
			if missing {
				outcomes[index] = outcome{mismatch: &core.ResumeRepositorySourceMismatch{
					SessionID:        sessionID,
					BundleID:         session.BundleID,
					RepositoryID:     repository.ID,
					MissingCommit:    missingCommit,
					ArchivedOrigin:   archived.Metadata.Origin,
					ConfiguredOrigin: repository.SourceLabel(),
				}}
			}
		})
	}
	group.Wait()
	if panicked != nil {
		panic(panicked)
	}
	for _, result := range outcomes {
		if result.err != nil {
			return nil, result.err
		}
		if result.mismatch != nil {
			return core.ResumeRepositorySourcePreflightRepositoryMoved{Value: *result.mismatch}, nil
		}
	}
	return ready(configured), nil
}

func (c *Controller) repositorySourceReceiptIsCurrent(sessionID string, receipt *core.ResumeRepositorySourceReceipt, selected restoreSource) bool {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return false
	}
	if receipt.SessionID != sessionID || receipt.BundleID != session.BundleID {
		return false
	}
	if selected == nil {
		selection, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
		if err == nil {
			if source, err := selection.intoSource(); err == nil {
				selected = source
			}
		}
	}
	// A missing source, or one with no identity, never matches a receipt.
	if selected == nil {
		return false
	}
	id := resumeRestoreSourceId(selected)
	if id == nil || restoreSourceIdReceiptKey(id) != receipt.CheckpointSha256 {
		return false
	}
	if len(receipt.Repositories) == 0 {
		return true
	}
	bundle := session.ProjectBundle(&c.Config)
	if bundle == nil {
		return false
	}
	for index := range receipt.Repositories {
		expected := &receipt.Repositories[index]
		if !slices.ContainsFunc(bundle.Repositories, func(configured core.ProjectRepository) bool {
			return reflect.DeepEqual(configured, *expected)
		}) {
			return false
		}
	}
	return true
}

// Validate a replacement first, then atomically save it and check the
// remaining sources so multi-repository bundles can report the next moved
// repository without ever provisioning a partial target.
func (c *Controller) ReplaceResumeRepositoryOrigin(ctx context.Context, sessionID string, repositoryID string, replacement string, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::replace_resume_repository_origin")
}

func (c *Controller) PrepareResumeRepositoryOrigin(ctx context.Context, sessionID string, repositoryID string, replacement string, executor core.CommandExecutor) (ResumeOriginPreparation, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::prepare_resume_repository_origin")
}

type ResumeOriginPreparation interface{ isResumeOriginPreparation() }

type ResumeOriginPreparationMismatch struct {
	Value core.ResumeRepositorySourceMismatch
}

type ResumeOriginPreparationVerified struct {
	Value *VerifiedResumeOrigin
}

func (ResumeOriginPreparationMismatch) isResumeOriginPreparation() {}
func (ResumeOriginPreparationVerified) isResumeOriginPreparation() {}

type VerifiedResumeOrigin struct {
	previous     core.SessionRecord
	repositoryID string
	replacement  core.ProjectRepository
	project      *core.ProjectBundleSnapshot
	verified     resumeRepositoryBundles
	githubToken  *string
}

func (v *VerifiedResumeOrigin) Save(controller *Controller) (SavedResumeOrigin, error) {
	panic("unported: mj-controller/src/controller/resume.rs VerifiedResumeOrigin::save")
}

type SavedResumeOrigin struct {
	sessionID    string
	repositoryID string
	verified     resumeRepositoryBundles
	githubToken  *string
}

func (s *SavedResumeOrigin) CheckRemaining(controller *Controller, executor core.CommandExecutor) (core.ResumeRepositorySourcePreflight, error) {
	panic("unported: mj-controller/src/controller/resume.rs SavedResumeOrigin::check_remaining")
}

// Plan a local checkout's conversion into an isolated workspace and describe
// it, without changing anything.
//
// The resume preflight and the browser's resume card both need this answer
// before a person confirms, and neither owns a [`Controller`] at that point,
// so it takes the record and the configuration directly.
// How a restore prepares the worker root it is about to install into.
type workerRootReset interface{ isWorkerRootReset() }

// Today's behaviour for a freshly provisioned target: clear leftover relay
// state on a bare target, then make sure the worker root exists.
type workerRootResetFreshTarget struct{}

// The environment is being kept and only the harness replaced. Stop the
// live daemon and clear relay state. A compatible native Move keeps its
// executable and native home; a full replacement removes them.
type workerRootResetInPlace struct {
	// The per-session profile root the replaced harness ran from.
	previousProfileRoot string
	// The compatible native conversation and executable already exist here.
	retainNative bool
}

func (workerRootResetFreshTarget) isWorkerRootReset() {}
func (workerRootResetInPlace) isWorkerRootReset()     {}

func applyMoveSourceSnapshot(canonical *core.CanonicalSessionSnapshot, snapshot *core.MoveSourceSnapshot) {
	panic("unported: mj-controller/src/controller/resume.rs apply_move_source_snapshot")
}

// Direct target-to-target Move transfer context passed into
// `restore_into_target` so the Move archive and `.mj/keep/<session-id>/`
// stream straight from source target to destination target without staging on
// daemon disk.
type moveDirectTransfer struct {
	Operation          *core.MoveOperation
	SourceBackend      core.TargetsTargetLocator
	SourceWorkerRoot   string
	SourceKeepDir      *string
	DestKeepDir        *string
	AlreadyTransferred bool
}

// Everything the restore tail of a resume needs, once the destination target
// is ready and the session record already describes the destination.
//
// The head of a resume differs a great deal between a fresh environment and an
// in-place harness swap; from here on the two are the same work.
type restoreIntoTarget struct {
	// The destination profile, which decides the harness home inside the target.
	Profile *core.HarnessProfile
	Archive *verifiedResumeArchive
	// The archive the target actually restores: the conversion's own archive
	// when a resume wrote one, otherwise the verified checkpoint.
	RestoredArchive           string
	ResumedProjectDirectory   *string
	ResumedContainerWorkspace *string
	RestoreRepositories       bool
	NativeContinuity          bool
	DiscardQueuedPrompts      bool
	// Whether the archived queue is resubmitted to a fresh native session.
	ReplayQueue bool
	// `Import` for Resume, `Suppress` for cross-target Move (which admits or
	// discards queued prompts and mail after `DestinationOwns` commits).
	QueuePolicyOverride QueuePolicy
	// Direct source-to-destination transfer for cross-target Move.
	MoveTransfer *moveDirectTransfer
	// The compacted handoff a cross-harness restore installs as its first
	// prompt context. Required whenever `native_continuity` is false.
	UtilityHandoff  *string
	ProjectionBuild *core.JoinHandle[sessionruntime.Result[core.MaterializedSession]]
	// Conversation lines to record once the destination answers.
	ResumeNotices []string
	// Refresh the retained-child roster immediately before prompt context and
	// the conversation notice are installed.
	IncludeInPlaceSubagents  bool
	InstallAttachedResources bool
	WorkerRootReset          workerRootReset
	// A managed checkout to retire once, and only once, the restore succeeded.
	RetireAfterReady *store.EnvironmentRecord
}

// Who dispatches the archived queue and the archived worker's pending mail.
//
// The restored worker may own both at once only when nothing must happen
// first. A Move destination admits them after Move commits ownership
// (`admit_move_queue`): until then a failed Move hands the session back to
// its source, which still holds the same queue and mail. A fresh native
// session admits them after its handoff context is installed, which a turn
// started by a waking message would refuse.
// Controls whether shared restore imports the archived queue into the
// destination relay (`Import` for Resume) or leaves the destination relay's
// queue empty (`Suppress` for Move, which admits or discards the queue in its
// own post-commit admission step).
type QueuePolicy int

const (
	QueuePolicyImport QueuePolicy = iota
	QueuePolicySuppress
)

func restoreQueuePolicy(moveQueue *core.ResumeQueueDisposition, nativeContinuity bool, discardQueuedPrompts bool, replayQueue bool) checkpoint.QueueRestorePolicy {
	panic("unported: mj-controller/src/controller/resume.rs restore_queue_policy")
}

// The archived worker's pending mail, as the commands that admit it to a
// destination whose restore deferred it. Each keeps the command ID the daemon
// uses for that event, and the worker acknowledges a key it already holds or
// delivered without taking it again, so resubmitting after a lost answer or
// an interrupted admission cannot deliver twice.
func deferredMailCommands(canonical *core.CanonicalSessionSnapshot) []struct {
	V0 string
	V1 core.RelayCommand
} {
	panic("unported: mj-controller/src/controller/resume.rs deferred_mail_commands")
}

func deferredMailCommandsFromMailbox(mailbox *core.CanonicalMailbox) []struct {
	V0 string
	V1 core.RelayCommand
} {
	panic("unported: mj-controller/src/controller/resume.rs deferred_mail_commands_from_mailbox")
}

func restoreArchiveProjection(ctx context.Context, sessionID string, canonicalSession *core.CanonicalSessionSnapshot, projectionBuild *core.JoinHandle[sessionruntime.Result[core.MaterializedSession]], discardQueuedPrompts bool, preserveMoveQueue bool) error {
	panic("unported: mj-controller/src/controller/resume.rs restore_archive_projection")
}

// Prepare the destination worker, seed its relay, start the harness, and
// report the projection the destination answers with.
func (c *Controller) restoreIntoTarget(ctx context.Context, sessionID string, syncExclusion *core.ProjectMemorySyncGuard, restore restoreIntoTarget, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::restore_into_target")
}

// Nested in `restore_into_target` in Rust.
type restoreIntoTargetRestoreCommandOutput struct {
	notices []string
}

// One checkpoint archive that has been read end to end and proved to be the
// one the session record names.
//
// The canonical snapshot is shared behind an `Arc`: on a long session it is
// tens of megabytes, and a resume reads it from several places that would
// otherwise hold private copies.
type verifiedResumeArchive struct {
	// The archive's absolute, canonical path. A LocalBare worker shares the
	// controller's filesystem, so it can consume this file directly instead of
	// receiving a second large copy in its worker root.
	ArchivePath      string
	Manifest         core.ArchiveManifest
	CanonicalSession *core.CanonicalSessionSnapshot
}

// The native session a restore from this archive asks its harness to
// load: the archived one, when the restore continues the same harness and
// the archive holds that session's conversation.
//
// The archive's inventory decides, not its transcript. A session that
// never received a prompt can have no native files at all, and Codex
// cannot load a thread it never wrote, so the restored harness opens a
// new native session instead (#1618).
func (v *verifiedResumeArchive) nativeSessionToLoad(nativeContinuity bool) (string, bool) {
	panic("unported: mj-controller/src/controller/resume.rs VerifiedResumeArchive::native_session_to_load")
}

func loadInPlaceSubagentPromptData(sessionID string) (*string, *string, error) {
	panic("unported: mj-controller/src/controller/resume.rs load_in_place_subagent_prompt_data")
}

// Read and verify the archive a stopped session will be restored from.
//
// Canonicalizing first keeps one exact absolute path for the restore. The
// digest and session id must both match the record, and a legacy host-bridge
// archive is refused here rather than part way through a restore.
func verifyResumeCheckpoint(sessionID string, checkpointArg *core.CheckpointMetadata) (verifiedResumeArchive, error) {
	panic("unported: mj-controller/src/controller/resume.rs verify_resume_checkpoint")
}

// [`verify_resume_checkpoint`] that stops reading the archive once `cancel`
// returns true, for work that runs for a client that can leave.
func verifyResumeCheckpointUnless(sessionID string, checkpointArg *core.CheckpointMetadata, cancel checkpoint.ArchivePurgeCancel) (verifiedResumeArchive, error) {
	panic("unported: mj-controller/src/controller/resume.rs verify_resume_checkpoint_unless")
}

func RawConversionPreviewFor(session *core.SessionRecord, checkout core.Checkout, config *core.Config, executor core.CommandExecutor) (core.RawConversionPreview, error) {
	panic("unported: mj-controller/src/controller/resume.rs raw_conversion_preview_for")
}

func replacementRepositorySource(id string, replacement string) (core.ProjectRepository, error) {
	panic("unported: mj-controller/src/controller/resume.rs replacement_repository_source")
}

func checkpointSourceMissingCommit(configured *core.ProjectRepository, acceptedSource *core.NetworkGitSource, archived *checkpoint.CheckpointRepositoryBundle, executor core.CommandExecutor, githubToken *string) (string, bool, error) {
	panic("unported: mj-controller/src/controller/resume.rs checkpoint_source_missing_commit")
}

func checkpointBundleImportCommand(repository string, bundle string) core.CommandSpec {
	panic("unported: mj-controller/src/controller/resume.rs checkpoint_bundle_import_command")
}

func fetchSourceCommit(executor core.CommandExecutor, repository string, configured *core.ProjectRepository, acceptedSource *core.NetworkGitSource, commit string, githubToken *string) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs fetch_source_commit")
}

func sourceDoesNotHaveCommit(stderr string) bool {
	panic("unported: mj-controller/src/controller/resume.rs source_does_not_have_commit")
}

func checkedPreflightGit(executor core.CommandExecutor, command core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs checked_preflight_git")
}

// Resolve GitHub credentials against the selected origin without touching the
// lost checkout. This context is transient and is never persisted.
func rawRecoveryCredentialState(session *core.SessionRecord, conversion *rawToWorkspaceConversion) (core.StateState, error) {
	panic("unported: mj-controller/src/controller/resume.rs raw_recovery_credential_state")
}

// Resume a stopped logical session on any configured profile and
// target. Cross-harness resume restores Git and canonical history, starts
// a fresh native session, and supplies the prior transcript as its first
// context turn.
func (c *Controller) ResumeSessionWithOptions(ctx context.Context, sessionID string, profileID string, targetID string, additionalMounts *[]core.AdditionalMount, resourceAllocation core.SessionResourceAllocation) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_with_options")
}

func (c *Controller) ResumeSessionWithOptionsAndQueueDisposition(ctx context.Context, sessionID string, profileID string, targetID string, additionalMounts *[]core.AdditionalMount, resourceAllocation core.SessionResourceAllocation, discardQueue bool) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_with_options_and_queue_disposition")
}

func (c *Controller) ResumeSessionControlled(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_controlled")
}

func (c *Controller) ResumeSessionControlledWithRepositoryPreflight(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_controlled_with_repository_preflight")
}

func (c *Controller) ResumeSessionControlledWithRepositoryPreflightAndAdmission(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, executor core.CommandExecutor, onAccepted func()) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_controlled_with_repository_preflight_and_admission")
}

func (c *Controller) ResumeSessionWithConfirmedLoss(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, loss *ConfirmedTargetLoss, executor core.CommandExecutor, onAccepted func()) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_with_confirmed_loss")
}

func (c *Controller) resumeSessionForCrossTargetMove(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_for_cross_target_move")
}

// Retire the store fence of an in-place Move whose environment is gone
// or has been replaced by a full restore. A fresh target cannot carry the
// old worker's hold.
func (c *Controller) retireDeadInPlaceMove(sessionID string, reason string) error {
	panic("unported: mj-controller/src/controller/resume.rs Controller::retire_dead_in_place_move")
}

func (c *Controller) resumeSessionWithOrigin(ctx context.Context, sessionID string, profileID string, targetID string, options store.SessionResumeOptions, repositoryPreflight *core.ResumeRepositorySourceReceipt, moveOperation *core.MoveOperation, loss *ConfirmedTargetLoss, executor core.CommandExecutor, onAccepted func()) (core.MaterializedSession, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_session_with_origin")
}

func (c *Controller) resumeRuntimeHasBootOwner(sessionID string) (bool, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::resume_runtime_has_boot_owner")
}

func (c *Controller) recordFreshManagedCloneHead(sessionID string, freshHead string) error {
	panic("unported: mj-controller/src/controller/resume.rs Controller::record_fresh_managed_clone_head")
}

func (c *Controller) keepStartedResumeAfterFailure(sessionID string, errorArg error) (error, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::keep_started_resume_after_failure")
}

func (c *Controller) RollbackFailedResume(sessionID string, previous *core.SessionRecord, sourceEnvironment *store.EnvironmentRecord, recreatedManagedWorktree bool, errorArg error, executor core.CommandExecutor) (error, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::rollback_failed_resume")
}

func worktreeCleanupNotice(worktreeRoot string, errorArg error) string {
	panic("unported: mj-controller/src/controller/resume.rs worktree_cleanup_notice")
}

func applyFailedResumeRollbackWithOwnership(current *core.SessionRecord, previous *core.SessionRecord, currentOwnsManagedCheckout bool, originalError string, cleanupError *string) error {
	panic("unported: mj-controller/src/controller/resume.rs apply_failed_resume_rollback_with_ownership")
}

// Verify that a legacy linked-worktree archive's base commit / bundle
// prerequisites are available on its network origin before accepting a
// cross-target (`RawToWorkspace`) resume. If the starting commit exists only
// in `source_repository` on the original target, refuse with the ExecPlan's
// exact guidance.
func ensureLegacyWorktreeCrossTargetBaseOnOrigin(previous *core.SessionRecord, worktree *core.ManagedWorktree, archivePath string, archiveManifest *core.ArchiveManifest, executor core.CommandExecutor, githubToken *string) error {
	panic("unported: mj-controller/src/controller/resume.rs ensure_legacy_worktree_cross_target_base_on_origin")
}

// What the conversation is told when a local session moves into a target.
func conversionNotice(targetID string, checkout string, branch *string, retire *core.ManagedWorktree) string {
	panic("unported: mj-controller/src/controller/resume.rs conversion_notice")
}

// The archive a converting resume provisions and restores from: the previous
// archive's session, conversation, and native state, with the host checkout's
// snapshot as its only repository.
//
// The snapshot carries network provenance, so this archive is what lets the
// destination clone a real remote and later checkpoint like any other
// isolated session.
func conversionCheckpoint(previousArchive string, snapshot checkpoint.RepositorySnapshot, output string) (core.CheckpointMetadata, error) {
	panic("unported: mj-controller/src/controller/resume.rs conversion_checkpoint")
}

// Put the durable projection back to the archived one after a failed resume
// or in-place swap.
//
// The attempt can have changed it two ways: a rebuild from the archive, and
// the events of the worker it started, which the controller projects while it
// waits for the harness. Either leaves the stored frontier somewhere other
// than the archive's, so the frontier decides, and the failed attempt leaves
// no lines in the transcript for the next one to add to. A projection still
// at the archived frontier only needs its queue back when the attempt
// discarded it.
func restoreProjectionAfterFailedResume(sessionID string, canonicalSession *core.CanonicalSessionSnapshot, discardQueuedPrompts bool) {
	panic("unported: mj-controller/src/controller/resume.rs restore_projection_after_failed_resume")
}

// Whether a resume has to rebuild the durable projection from its archive.
//
// The projection is a deterministic fold of the relay event chain, so a stored
// projection standing at the archive's frontier *and* carrying the archive's
// frontier digest already holds the archived content: same chain, same
// ordinal, same result. Anything else - no stored row, a different ordinal, a
// different digest, or a frontier that could not be read - rebuilds.
func projectionRebuildRequired(stored *struct {
	V0 uint64
	V1 string
}, archiveFrontier uint64, archiveFrontierDigest string) bool {
	panic("unported: mj-controller/src/controller/resume.rs projection_rebuild_required")
}

func restoreArchivePath(backend *core.TargetsTargetLocator, verifiedArchive string, remoteArchive string) string {
	panic("unported: mj-controller/src/controller/resume.rs restore_archive_path")
}

func shouldUploadRestoreArchive(backend *core.TargetsTargetLocator) bool {
	panic("unported: mj-controller/src/controller/resume.rs should_upload_restore_archive")
}

// Provisioning currently performs its target plan synchronously inside an
// async function. Run the network-bound cross-harness handoff on a joined
// side runtime so it can make progress during that plan without borrowing
// the mutable controller or leaving work behind on failure.
type crossHarnessProvisionExecutor[E core.CommandExecutor] struct {
	inner        E
	cancellation context.Context
}

// Rust: `CommandExecutor::execute_to_file`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute_to_file")
}

// Rust: `CommandExecutor::pause_deadline`.
func (c *crossHarnessProvisionExecutor[E]) PauseDeadline() core.DeadlinePause {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::pause_deadline")
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (c *crossHarnessProvisionExecutor[E]) CancellationRequestedWithoutDeadline() bool {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::cancellation_requested_without_deadline")
}

// Rust: `CommandExecutor::execute`.
func (c *crossHarnessProvisionExecutor[E]) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute")
}

// Rust: `CommandExecutor::cancellation_requested`.
func (c *crossHarnessProvisionExecutor[E]) CancellationRequested() bool {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::cancellation_requested")
}

// Rust: `CommandExecutor::shutdown_interrupted`.
func (c *crossHarnessProvisionExecutor[E]) ShutdownInterrupted() bool {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::shutdown_interrupted")
}

// Rust: `CommandExecutor::stage_started`.
func (c *crossHarnessProvisionExecutor[E]) StageStarted(stage core.ProvisionStage) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::stage_started")
}

// Rust: `CommandExecutor::stage_finished`.
func (c *crossHarnessProvisionExecutor[E]) StageFinished(stage core.ProvisionStage) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::stage_finished")
}

// Rust: `CommandExecutor::notify_notice`.
func (c *crossHarnessProvisionExecutor[E]) NotifyNotice(notice string) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::notify_notice")
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteWithStdin(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute_with_stdin")
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute_without_deadline")
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (c *crossHarnessProvisionExecutor[E]) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input *io.Reader) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/resume.rs CrossHarnessProvisionExecutor::execute_with_stdin_without_deadline")
}

func provisionWithCrossHarnessHandoff(controller *Controller, sessionID string, executor core.CommandExecutor, githubToken *string, config *core.Config, snapshot *core.CanonicalSessionSnapshot, prior *mjimport.PriorCompaction, contextBytes int, moveManifest *core.ArchiveManifest) (string, error) {
	panic("unported: mj-controller/src/controller/resume.rs provision_with_cross_harness_handoff")
}

// Each joined OS thread must own the Tokio reactor used by provisioning and
// handoff I/O. A plain futures executor cannot drive Tokio sockets or timers.
func blockOnCrossHarnessLane[T any](name string, work func(ctx context.Context) (T, error)) (T, error) {
	panic("unported: mj-controller/src/controller/resume.rs block_on_cross_harness_lane")
}

// Run the two independent cross-harness lanes together, cancelling and
// joining the peer as soon as either lane fails. The lane order is stable so
// diagnostics do not depend on which worker happened to finish first.
func executeJoinedCrossHarnessWork[A any, B any](firstName string, first func(context.Context) (A, error), secondName string, second func(context.Context) (B, error)) (A, B, error) {
	panic("unported: mj-controller/src/controller/resume.rs execute_joined_cross_harness_work")
}

func nativePriorWhileCancellable(ctx context.Context, sessionID string, archive *verifiedResumeArchive, executor core.CommandExecutor) (mjimport.PriorCompaction, bool, error) {
	panic("unported: mj-controller/src/controller/resume.rs native_prior_while_cancellable")
}

// POSIX scripts that print a source session's native transcript, taking the
// harness home as `$1` and the native session ID as `$2`. They follow no
// symlink and print nothing when the transcript is absent.
const claudeTranscriptReadScript = "if [ -d \"$1/projects\" ] && [ ! -L \"$1/projects\" ]; then for d in \"$1\"/projects/*; do [ -d \"$d\" ] && [ ! -L \"$d\" ] && [ \"${d##*/}\" != subagents ] && f=\"$d/$2.jsonl\" && [ -f \"$f\" ] && [ ! -L \"$f\" ] && exec cat -- \"$f\"; done; fi; exit 0"

const antigravityTranscriptReadScript = "d=\"$1\"; for part in antigravity-cli brain \"$2\" .system_generated logs; do d=\"$d/$part\"; [ -d \"$d\" ] && [ ! -L \"$d\" ] || exit 0; done; f=\"$d/transcript_full.jsonl\"; [ -f \"$f\" ] && [ ! -L \"$f\" ] && exec cat -- \"$f\"; exit 0"

func nativePriorFromTargetWhileCancellable(ctx context.Context, sessionID string, sourceBackend *core.TargetsTargetLocator, sourceHarnessKind core.HarnessKind, nativeSessionID *string, snapshot *core.CanonicalSessionSnapshot, executor core.CommandExecutor) (mjimport.PriorCompaction, bool, error) {
	panic("unported: mj-controller/src/controller/resume.rs native_prior_from_target_while_cancellable")
}

// Cooperatively stop native parsing on cancellation and join its blocking
// task before releasing the source and lifecycle ownership.
func nativePriorSourceWhileCancellable(ctx context.Context, sessionID string, source mjimport.NativePriorSource, snapshot *core.CanonicalSessionSnapshot, executor core.CommandExecutor) (mjimport.PriorCompaction, bool, error) {
	panic("unported: mj-controller/src/controller/resume.rs native_prior_source_while_cancellable")
}

// Discover a utility model and compact the cross-harness handoff while still
// watching for cancellation. Discovery and compaction can both make several
// network requests, so a cancelled resume must not wait them out.
func utilityHandoffWhileCancellable(ctx context.Context, sessionID string, config *core.Config, snapshot *core.CanonicalSessionSnapshot, prior *mjimport.PriorCompaction, contextBytes int, executor core.CommandExecutor, cancellation context.Context) (string, error) {
	panic("unported: mj-controller/src/controller/resume.rs utility_handoff_while_cancellable")
}

func (c *Controller) moveSourceKeepDir(source *core.SessionRecord, backend *core.TargetsTargetLocator, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/resume.rs Controller::move_source_keep_dir")
}

func resolveMoveKeepDir(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID string, cwd string) (string, error) {
	panic("unported: mj-controller/src/controller/resume.rs resolve_move_keep_dir")
}
