// Port of mj-controller/src/controller/checkpoint/mirror_source.rs.

// Shared preparation of a published mirror for archive consumers.

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

type preparedMirrorArchive struct {
	ContinuationID      string
	Results             mirrorProjectedResults
	Archive             checkpoint.TransientArchive
	Mailbox             core.CanonicalMailbox
	WorkerFieldsOrdinal uint64
	Frontier            uint64
}

func (c *Controller) mirrorRepositoryTemplates(session *core.SessionRecord, manifest *checkpoint.Manifest, missing []string) (string, []core.RepositoryMetadata, error) {
	checkout, err := c.State.Checkout(session.ID)
	if err != nil {
		return "", nil, err
	}
	type destination struct {
		id                  string
		relativeDestination string
		baseCommit          string
	}
	var primary string
	var destinations []destination
	projectDirectory, hasProjectDirectory := checkout.ProjectDirectory()
	if hasProjectDirectory {
		name, ok := core.ProjectFileNameForSSH(session.HostOS(&c.Config), projectDirectory)
		if !ok {
			return "", nil, errors.New("checkout has no directory name")
		}
		base := ""
		if worktree := checkout.ManagedWorktree(); worktree != nil && worktree.BaseCommit != nil {
			base = *worktree.BaseCommit
		}
		primary = HostCheckoutRepository
		destinations = []destination{{id: HostCheckoutRepository, relativeDestination: name, baseCommit: base}}
	} else {
		bundle := session.ProjectBundle(&c.Config)
		if bundle == nil {
			return "", nil, errors.New("session bundle is missing")
		}
		for _, repository := range bundle.Repositories {
			destinations = append(destinations, destination{id: repository.ID, relativeDestination: repository.Destination})
		}
		primary = bundle.PrimaryRepo
	}
	primaryMissing := false
	if bundle := session.ProjectBundle(&c.Config); bundle != nil {
		primaryMissing = slices.Contains(missing, bundle.PrimaryRepo)
	}
	plain := isPlainProjectDirectory(session)
	_, borrowed := manifest.Git.(core.GitCaptureBorrowed)
	repositories := []core.RepositoryMetadata{}
	for _, entry := range destinations {
		if slices.Contains(missing, entry.id) {
			continue
		}
		if entry.id == HostCheckoutRepository && primaryMissing && hasProjectDirectory {
			continue
		}
		if !manifest.HistoryOnly && !plain {
			if borrowed {
				continue
			}
			var covered bool
			if _, retained := manifest.RetainedCheckouts[entry.id]; retained {
				covered = true
			} else if len(manifest.RepositoriesCovered) == 0 {
				covered = entry.id == primary
			} else {
				covered = slices.Contains(manifest.RepositoriesCovered, entry.id)
			}
			if !covered {
				continue
			}
		}
		_, retained := manifest.RetainedCheckouts[entry.id]
		repositories = append(repositories, core.RepositoryMetadata{
			ID:                     entry.id,
			RelativeDestination:    entry.relativeDestination,
			CheckoutSubdirectory:   nil,
			Origin:                 "",
			PushURLs:               nil,
			RemoteWorkspace:        false,
			PlainDirectory:         plain,
			BaseCommit:             entry.baseCommit,
			HeadCommit:             "",
			Branch:                 nil,
			ReviewRefsMetadataOnly: retained,
			ReviewBaselineRef:      nil,
			SavedRefs:              nil,
			StashStack:             nil,
			GitOperation:           nil,
			OriginDelta:            nil,
		})
	}
	if manifest.HistoryOnly {
		for index := range repositories {
			template := &repositories[index]
			if template.PlainDirectory {
				// A plain directory has no Git source or refs to record.
				continue
			}
			id := template.ID
			if template.ID == HostCheckoutRepository {
				bundle := session.ProjectBundle(&c.Config)
				if bundle == nil {
					return "", nil, errors.New("session bundle is missing")
				}
				id = bundle.PrimaryRepo
			}
			source, found, err := historyOnlyMirrorSource(session, &c.Config, id)
			if err != nil {
				return "", nil, err
			}
			if found {
				template.Origin = source.FetchURL
				template.PushURLs = source.PushURLs
			}
			template.ReviewRefsMetadataOnly = true
		}
	}
	return primary, repositories, nil
}

// The native session id a mirror archive records: the worker's evidence when
// it reported any, else the record's. Legacy workers omit evidence, so their
// record has no barrier guarantee.
func mirrorArchiveNativeSessionID(record *core.SessionRecord, fields *core.SyncWorkerFields) string {
	if fields != nil && fields.NativeUseEvidence != nil {
		return fields.NativeUseEvidence.NativeSessionID
	}
	if record.NativeSessionID != nil {
		return *record.NativeSessionID
	}
	return ""
}

// capturedBy is the harness and profile whose worker wrote the mirror's
// native history. A generation an older daemon published recorded none; the
// session's own are the ones readers assumed before mirrors recorded them.
func (m *selectedMirror) capturedBy(record *core.SessionRecord) (core.HarnessKind, string, error) {
	if m.Capture == nil {
		return record.HarnessKind, record.LastProfile, nil
	}
	kind, err := core.ParseHarnessKind(m.Capture.HarnessKind)
	if err != nil {
		return "", "", fmt.Errorf("the mirror was captured by harness %s: %w", core.RustDebugString(m.Capture.HarnessKind), err)
	}
	return kind, m.Capture.ProfileID, nil
}

// mirrorArchiveSession is the session part of an archive synthesized from a
// mirror. An archive that carries the mirror's native history names the
// harness and profile that captured it, so a reader decides native
// continuity from them rather than from the session's current ones. A
// Git-only archive carries none, and names the session's own.
func mirrorArchiveSession(record *core.SessionRecord, generation *selectedMirror, fields *core.SyncWorkerFields, carriesNativeHistory bool) (core.SessionManifest, error) {
	harness, profile := record.HarnessKind, record.LastProfile
	if carriesNativeHistory {
		var err error
		harness, profile, err = generation.capturedBy(record)
		if err != nil {
			return core.SessionManifest{}, err
		}
	}
	return core.SessionManifest{
		ID:              record.ID,
		Title:           record.Title,
		HarnessKind:     harness,
		ProfileID:       profile,
		NativeSessionID: mirrorArchiveNativeSessionID(record, fields),
		CreatedAt:       record.CreatedAt,
		CheckpointedAt:  generation.PublishedAt,
		HelVersion:      core.PackageVersion,
		RelayVersion:    core.PackageVersion,
		AdapterVersion:  "acp-v1",
	}, nil
}

func (c *Controller) prepareMirrorArchive(record *core.SessionRecord, selection *restoreSelection, convertingRaw bool, conversionSource *core.NetworkGitSource, syncExclusion *core.ProjectMemorySyncGuard, continueInterruptedTurn bool) (preparedMirrorArchive, error) {
	mirror, ok := selection.Source.(restoreSourceMirror)
	if !ok {
		return preparedMirrorArchive{}, errors.New("selected recovery copy is not a mirror")
	}
	generation := mirror.value
	verified := selection.Mirror
	if verified == nil {
		return preparedMirrorArchive{}, errors.New("selected mirror was not verified")
	}
	manifest := verified.Manifest()
	layout := core.CurrentDataLayout()
	if selection.MirrorFields == nil {
		return preparedMirrorArchive{}, errors.New("selected mirror fields were not verified")
	}
	prepared, err := prepareMirrorCanonicalWithFields(record.ID, *selection.MirrorFields, continueInterruptedTurn)
	if err != nil {
		return preparedMirrorArchive{}, err
	}
	// A replacement supplies its own files. Give archive synthesis no
	// repository templates when verification intentionally omitted Git.
	var primary string
	var repositories []core.RepositoryMetadata
	if selection.scope == restoreScopeNativeHistory {
		primary = mirrorPrimary(record, manifest, record.ProjectBundle(&c.Config))
	} else {
		primary, repositories, err = c.mirrorRepositoryTemplates(record, manifest, selection.MissingRepositories)
		if err != nil {
			return preparedMirrorArchive{}, err
		}
	}
	if conversionSource != nil {
		for index := range repositories {
			if repositories[index].ID == primary {
				repositories[index].Origin = conversionSource.FetchURL
				repositories[index].PushURLs = slices.Clone(conversionSource.PushURLs)
				break
			}
		}
	}
	session, err := mirrorArchiveSession(record, &generation, selection.MirrorFields, true)
	if err != nil {
		return preparedMirrorArchive{}, err
	}
	target := core.TargetManifest{
		TemplateID: record.TargetTemplateID,
		TargetKind: "mirror",
		Details:    map[string]string{},
	}
	var mappedPrimary *string
	if convertingRaw && primary == HostCheckoutRepository && !isPlainProjectDirectory(record) {
		if bundle := record.ProjectBundle(&c.Config); bundle != nil {
			id := bundle.PrimaryRepo
			mappedPrimary = &id
		}
	}
	if mappedPrimary != nil {
		if bundle := record.ProjectBundle(&c.Config); bundle != nil {
			for _, repository := range bundle.Repositories {
				if repository.ID != *mappedPrimary {
					continue
				}
				for index := range repositories {
					if repositories[index].ID == HostCheckoutRepository {
						repositories[index].RelativeDestination = repository.Destination
						break
					}
				}
				break
			}
		}
	}
	bundleManifest := core.BundleManifest{ID: record.BundleID, PrimaryRepository: primary}
	if mappedPrimary != nil {
		bundleManifest.PrimaryRepository = *mappedPrimary
	}
	frontier := prepared.Canonical.EventFrontier
	var idMapping *checkpoint.RepositoryIDMapping
	if mappedPrimary != nil {
		idMapping = &checkpoint.RepositoryIDMapping{Source: HostCheckoutRepository, Destination: *mappedPrimary}
	}
	archive, err := checkpoint.SynthesizeVerifiedMirrorArchive(context.Background(), verified, prepared.Canonical, session, target, bundleManifest,
		repositories, idMapping, layout.MirrorArchiveTempDir())
	if err != nil {
		return preparedMirrorArchive{}, err
	}
	return preparedMirrorArchive{
		ContinuationID:      prepared.ContinuationID,
		Results:             prepared.Results,
		Archive:             *archive,
		Mailbox:             prepared.SeedMailbox,
		WorkerFieldsOrdinal: manifest.WorkerFieldsOrdinal,
		Frontier:            frontier,
	}, nil
}

// mirrorRepairContents reads what a repair archive of the selected mirror will
// hold, without building the archive.
func (c *Controller) mirrorRepairContents(record *core.SessionRecord, repositoryOnly bool, selection *restoreSelection) (string, []core.RepositoryMetadata, error) {
	if selection.Mirror == nil {
		return "", nil, errors.New("selected mirror was not verified")
	}
	manifest := selection.Mirror.Manifest()
	if repositoryOnly {
		if _, borrowed := manifest.Git.(core.GitCaptureBorrowed); borrowed {
			return "", nil, errors.New("mirror has no repository payload for checkout repair")
		}
	}
	return c.mirrorRepositoryTemplates(record, manifest, selection.MissingRepositories)
}

// openMirrorRepairArchive builds and verifies a repair archive of the selected
// mirror. The caller closes the returned temporary archive.
func (c *Controller) openMirrorRepairArchive(record *core.SessionRecord, generation *selectedMirror, repositoryOnly bool, selection *restoreSelection) (*checkpoint.TransientArchive, verifiedResumeArchive, error) {
	generated, err := c.mirrorRepairArchiveSelected(context.Background(), record, generation, repositoryOnly, selection)
	if err != nil {
		return nil, verifiedResumeArchive{}, err
	}
	return verifyRepairArchive(record.ID, &generated)
}

func verifyRepairArchive(sessionID string, generated *checkpoint.TransientArchive) (*checkpoint.TransientArchive, verifiedResumeArchive, error) {
	archive, err := verifyResumeCheckpoint(sessionID, &core.CheckpointMetadata{
		ArchivePath: generated.Path,
		Sha256:      generated.Sha256,
	})
	return generated, archive, err
}

// Partial repair consumes files only. Never include a conversation or queue
// in its required canonical session payload.
func emptyRepairSnapshot() core.CanonicalSessionSnapshot {
	return core.CanonicalSessionSnapshot{
		EventFrontierDigest: core.EventFrontierGenesisDigest,
		Session: core.CanonicalSessionState{
			Execution: core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
		},
		Transcript:    []core.CanonicalTranscriptItem{},
		QueuedPrompts: []core.CanonicalQueuedPrompt{},
	}
}

func (c *Controller) mirrorRepairArchiveSelected(ctx context.Context, record *core.SessionRecord, generation *selectedMirror, repositoryOnly bool, selection *restoreSelection) (checkpoint.TransientArchive, error) {
	layout := core.CurrentDataLayout()
	primary, repositories, err := c.mirrorRepairContents(record, repositoryOnly, selection)
	if err != nil {
		return checkpoint.TransientArchive{}, err
	}
	verified := selection.Mirror.Clone()
	session, err := mirrorArchiveSession(record, generation, selection.MirrorFields, !repositoryOnly)
	if err != nil {
		return checkpoint.TransientArchive{}, err
	}
	target := core.TargetManifest{
		TemplateID: record.TargetTemplateID,
		TargetKind: "mirror",
		Details:    map[string]string{},
	}
	bundle := core.BundleManifest{ID: record.BundleID, PrimaryRepository: primary}
	verified.RetainFiles(func(file *checkpoint.ManifestFile) bool {
		if repositoryOnly {
			return strings.HasPrefix(file.Path, "git/")
		}
		return strings.HasPrefix(file.Path, core.LiveSyncNativePrefix)
	})
	templates := []core.RepositoryMetadata{}
	if repositoryOnly {
		templates = repositories
	}
	archive, err := checkpoint.SynthesizeVerifiedMirrorArchive(ctx, verified, emptyRepairSnapshot(), session, target, bundle,
		templates, nil, layout.MirrorArchiveTempDir())
	if err != nil {
		return checkpoint.TransientArchive{}, err
	}
	return *archive, nil
}

// ExportSource is the decision made while publication is excluded.
//
//sumtype:decl
type ExportSource interface{ isExportSource() }

type ExportSourceLiveCheckout struct{}
type ExportSourceStoredCopy struct{ Checkpoint ExportCheckpoint }

func (ExportSourceLiveCheckout) isExportSource() {}
func (ExportSourceStoredCopy) isExportSource()   {}

type ExportCheckpoint struct {
	Record  core.SessionRecord
	Archive *checkpoint.TransientArchive
	Notice  l10n.Message
}

// CheckpointForExport chooses the source and any notice from the same
// snapshot. Resume may have restored a live checkout while the caller
// waited for the sync slot. Otherwise stage a mirror as an archive owned
// by the caller, or use the existing archive. StoppedCheckoutKept protects
// a retained checkout that no verified recovery copy covers.
func (c *Controller) CheckpointForExport(ctx context.Context, record *core.SessionRecord, syncExclusion *core.ProjectMemorySyncGuard) (ExportSource, error) {
	if record.HasLiveCheckout(&c.Config) {
		return ExportSourceLiveCheckout{}, nil
	}
	kept, err := c.StoppedCheckoutKept(ctx, record)
	if err != nil {
		return nil, err
	}
	if kept {
		return nil, record.KeptCheckoutRefusal()
	}
	exported := ExportCheckpoint{Record: *record}
	selection, err := selectRestoreSourceContext(ctx, &exported.Record, &c.Config, restoreScopeExport, nil)
	if err != nil {
		return nil, err
	}
	source, err := selection.intoSource()
	if err != nil {
		return nil, err
	}
	switch source := source.(type) {
	case restoreSourceMirror:
		generation := source.value
		archive, err := c.mirrorRepairArchiveSelected(ctx, &exported.Record, &generation, true, &selection)
		if err != nil {
			return nil, err
		}
		exported.Archive = &archive
		exported.Record.Checkpoint = &core.CheckpointMetadata{
			ArchivePath:   archive.Path,
			Sha256:        archive.Sha256,
			CreatedAt:     generation.PublishedAt,
			EventFrontier: 0,
		}
	case restoreSourceLegacyArchive:
		checkpointMetadata := source.value
		exported.Record.Checkpoint = &checkpointMetadata
	case restoreSourceNone:
		exported.Record.Checkpoint = nil
		return ExportSourceStoredCopy{Checkpoint: exported}, nil
	}
	createdAt := exported.Record.Checkpoint.CreatedAt
	switch {
	case selection.HistoryOnlyFallback:
		exported.Notice = l10n.Msg("The latest checkpoint contains only session history. This export uses an older recovery copy from %s. Later work may be missing.", createdAt)
	case record.State == core.SessionStateLost || record.State.IsActive():
		exported.Notice = l10n.Msg("This export uses the recovery copy from %s. Later work may be missing.", createdAt)
	}
	return ExportSourceStoredCopy{Checkpoint: exported}, nil
}
