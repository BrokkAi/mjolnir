// Port of mj-controller/src/controller/resume.rs (the recovery copy a resume
// restores from: its selection, verification and location checks).

// The stubs in controller_resume.go call these bodies, so this file owns the
// imports they need.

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
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Rust: `From<&SessionMirrorRecord> for SelectedMirror`.
func newSelectedMirror(mirror *store.SessionMirrorRecord, digest string) selectedMirror {
	return selectedMirror{
		Generation:     mirror.Generation,
		BuildDir:       mirror.BuildDir,
		ManifestSHA256: digest,
		PublishedAt:    mirror.PublishedAt,
		IsSealed:       mirror.IsSealed,
		Capture:        mirror.Capture,
	}
}

// The identity of a recovery copy, or nil when there is none (Rust:
// `Option<RestoreSourceId>`).
func restoreSourceIdOf(self restoreSource) restoreSourceId {
	switch source := self.(type) {
	case restoreSourceLegacyArchive:
		return restoreSourceIdLegacyArchive{sha256: source.value.Sha256, createdAt: source.value.CreatedAt}
	case restoreSourceMirror:
		return restoreSourceIdMirror{buildDir: source.value.BuildDir, manifestSHA256: source.value.ManifestSHA256}
	case restoreSourceNone:
		return nil
	}
	panic(fmt.Sprintf("unknown restore source %T", self))
}

func restoreSourceIdKey(self restoreSourceId) string {
	switch id := self.(type) {
	case restoreSourceIdLegacyArchive:
		return "legacy:" + id.sha256 + ":" + id.createdAt
	case restoreSourceIdMirror:
		return "mirror:" + id.buildDir + ":" + id.manifestSHA256
	}
	panic(fmt.Sprintf("unknown restore source id %T", self))
}

func mirrorPrimary(session *core.SessionRecord, manifest *checkpoint.Manifest, bundle *core.ProjectBundle) string {
	if manifest.PrimaryRepository != nil {
		return *manifest.PrimaryRepository
	}
	if _, attached := session.RecordCheckout().ProjectDirectory(); !attached && bundle != nil {
		return bundle.PrimaryRepo
	}
	return HostCheckoutRepository
}

func mirrorMissingRepositories(session *core.SessionRecord, config *core.Config, manifest *checkpoint.Manifest) []string {
	bundle := session.ProjectBundle(config)
	primary := mirrorPrimary(session, manifest, bundle)
	hasGitParts := func(id string) bool {
		metadata, checkout := false, false
		for index := range manifest.Files {
			partID, name, ok := checkpoint.GitPart(manifest.Files[index].Path, primary)
			if ok && partID == id {
				metadata = metadata || name == "metadata.json"
				checkout = checkout || name == "checkout.json"
			}
		}
		return metadata && checkout
	}
	// A legacy manifest (no capture times) or one that captured the primary
	// under the empty id covers the primary repository by default.
	coversPrimaryByDefault := len(manifest.RepositoriesCovered) == 0 &&
		(manifest.GitCaptureTimes == nil || hasKey(*manifest.GitCaptureTimes, ""))
	if bundle == nil {
		reported := slices.Contains(manifest.RepositoriesCovered, primary) || coversPrimaryByDefault
		_, retained := manifest.RetainedCheckouts[primary]
		if (reported && hasGitParts(primary)) || retained {
			return []string{}
		}
		return []string{primary}
	}
	var covered []string
	if coversPrimaryByDefault {
		covered = []string{primary}
	} else {
		covered = slices.Clone(manifest.RepositoriesCovered)
	}
	covered = slices.DeleteFunc(covered, func(id string) bool { return !hasGitParts(id) })
	for id := range manifest.RetainedCheckouts {
		covered = append(covered, id)
	}
	if session.Project != nil {
		covered = append(covered, session.Project.PlainDirectories...)
	}
	// Attached-checkout captures use the synthetic "project" id.
	if (session.ProjectDirectory != nil || session.ManagedWorktree != nil) &&
		slices.Contains(covered, HostCheckoutRepository) && !slices.Contains(covered, bundle.PrimaryRepo) {
		covered = append(covered, bundle.PrimaryRepo)
	}
	missing := []string{}
	for index := range bundle.Repositories {
		if !slices.Contains(covered, bundle.Repositories[index].ID) {
			missing = append(missing, bundle.Repositories[index].ID)
		}
	}
	return missing
}

func hasKey[V any](values map[string]V, key string) bool {
	_, ok := values[key]
	return ok
}

func mirrorRestoreNoticeOf(generation *selectedMirror) (l10n.Message, bool) {
	if generation.IsSealed {
		return l10n.Message{}, false
	}
	return l10n.Msg("Restored from the live checkpoint taken at %s; work after that time isn't included.", generation.PublishedAt), true
}

func mirrorMissingRepositoriesNoticeOf(missing []string) (l10n.Message, bool) {
	if len(missing) == 0 {
		return l10n.Message{}, false
	}
	return l10n.Msg("The mirror did not restore these repositories: %s.", strings.Join(missing, ", ")), true
}

// droppedSettings is what a session has saved for a container and a bare
// destination cannot use.
type droppedSettings struct {
	size bool
	// mounts are the host paths of the attached directories.
	mounts []string
}

// containerOnlySettings is the part of a session's saved settings that applies
// in a container alone.
func containerOnlySettings(size core.SessionResourceAllocation, mounts []core.AdditionalMount) droppedSettings {
	_, inContainer := size.(core.SessionResourceAllocationContainer)
	dropped := droppedSettings{size: inContainer}
	for _, mount := range mounts {
		dropped.mounts = append(dropped.mounts, mount.Source)
	}
	return dropped
}

func (d droppedSettings) any() bool { return d.size || len(d.mounts) > 0 }

// moveNotice says that the session lost the settings: a Move removes them.
// Each case is one whole sentence, so a translation can word it.
func (d droppedSettings) moveNotice() (l10n.Message, bool) {
	sources := strings.Join(d.mounts, ", ")
	switch {
	case d.size && len(d.mounts) > 0:
		return l10n.Msg("This session's saved size and attached directories %s don't apply on a bare target and were dropped.", sources), true
	case d.size:
		return l10n.Msg("This session's saved size doesn't apply on a bare target and was dropped."), true
	case len(d.mounts) > 0:
		return l10n.Msg("This session's attached directories %s don't apply on a bare target and were dropped.", sources), true
	}
	return l10n.Message{}, false
}

// movePreviewNotice says what a Move to a bare target will remove, for the
// person deciding whether to run it.
func (d droppedSettings) movePreviewNotice() (l10n.Message, bool) {
	sources := strings.Join(d.mounts, ", ")
	switch {
	case d.size && len(d.mounts) > 0:
		return l10n.Msg("This Move drops this session's saved size and attached directories %s, which don't apply on a bare target.", sources), true
	case d.size:
		return l10n.Msg("This Move drops this session's saved size, which doesn't apply on a bare target."), true
	case len(d.mounts) > 0:
		return l10n.Msg("This Move drops this session's attached directories %s, which don't apply on a bare target.", sources), true
	}
	return l10n.Message{}, false
}

// resumeNotice says that the session runs without the settings: a Resume
// leaves them saved on the session.
func (d droppedSettings) resumeNotice() (l10n.Message, bool) {
	sources := strings.Join(d.mounts, ", ")
	switch {
	case d.size && len(d.mounts) > 0:
		return l10n.Msg("This session started without its container size and attached directories %s, which don't apply on a bare target. They stay saved for a later resume in a container.", sources), true
	case d.size:
		return l10n.Msg("This session started without its container size, which doesn't apply on a bare target. It stays saved for a later resume in a container."), true
	case len(d.mounts) > 0:
		return l10n.Msg("This session started without its attached directories %s, which don't apply on a bare target. They stay saved for a later resume in a container.", sources), true
	}
	return l10n.Message{}, false
}

func destinationSettingsOf(target core.TargetTemplate, inheritedSize core.SessionResourceAllocation, inheritedMounts []core.AdditionalMount, requestedSize core.SessionResourceAllocation, requestedMounts *[]core.AdditionalMount) (core.SessionResourceAllocation, []core.AdditionalMount, droppedSettings) {
	var dropped droppedSettings
	if core.IsBareProjectTarget(target) {
		dropped = containerOnlySettings(inheritedSize, inheritedMounts)
		dropped.size = dropped.size && requestedSize == nil
		if requestedMounts != nil {
			dropped.mounts = nil
		}
	}
	size := requestedSize
	if size == nil && !dropped.size {
		size = inheritedSize
	}
	var mounts []core.AdditionalMount
	switch {
	case requestedMounts != nil:
		mounts = *requestedMounts
	case len(dropped.mounts) > 0:
		mounts = []core.AdditionalMount{}
	default:
		mounts = inheritedMounts
	}
	return size, mounts, dropped
}

type verifiedMirror struct {
	*checkpoint.VerifiedPublishedMirror
	fields   *core.SyncWorkerFields
	selected selectedMirror
}

func verifyPublishedMirror(ctx context.Context, generation *store.SessionMirrorRecord, scope restoreScope) (*verifiedMirror, error) {
	manifest, digest, err := readPublishedManifest(generation)
	if err != nil {
		return nil, err
	}
	return verifyMirrorContents(ctx, generation, scope, *manifest, digest)
}

func holdsCopiedGit(manifest *checkpoint.Manifest) bool {
	return slices.ContainsFunc(manifest.Files, func(file checkpoint.ManifestFile) bool { return strings.HasPrefix(file.Path, "git/") })
}

func readPublishedManifest(generation *store.SessionMirrorRecord) (*checkpoint.Manifest, string, error) {
	data, digest, err := generation.ReadManifest()
	if err != nil {
		return nil, "", err
	}
	var manifest checkpoint.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, "", fmt.Errorf("decode published mirror manifest: %w", err)
	}
	return &manifest, digest, nil
}

// errHistoryOnlyMirrorHasNoGit: the manifest of a history-only mirror, read
// intact, says it holds no Git, so it cannot rebuild a lost checkout.
var errHistoryOnlyMirrorHasNoGit = errors.New("history-only mirror has no captured Git")

func verifyMirrorContents(ctx context.Context, generation *store.SessionMirrorRecord, scope restoreScope, manifest checkpoint.Manifest, digest string) (*verifiedMirror, error) {
	if manifest.HistoryOnly && holdsCopiedGit(&manifest) {
		return nil, errors.New("history-only mirror contains Git data")
	}
	if scope.gitOnly() && manifest.HistoryOnly {
		return nil, errHistoryOnlyMirrorHasNoGit
	}
	if scope.gitOnly() || scope == restoreScopeNativeHistory {
		manifest.Files = slices.DeleteFunc(manifest.Files, func(file checkpoint.ManifestFile) bool {
			return strings.HasPrefix(file.Path, "git/") != scope.gitOnly()
		})
	}
	directory := core.CurrentDataLayout().SessionMirrorBuildDir(generation.SessionID, "")
	verified, err := checkpoint.VerifyPublishedMirror(ctx, directory, manifest)
	if err != nil {
		return nil, fmt.Errorf("verify published mirror files: %w", err)
	}
	result := &verifiedMirror{VerifiedPublishedMirror: verified, selected: newSelectedMirror(generation, digest)}
	if !scope.gitOnly() {
		fields, err := readMirrorWorkerFields(ctx, directory, verified.Manifest())
		if err != nil {
			return nil, err
		}
		result.fields = &fields
	}
	return result, nil
}

func (r *restoreSelection) intoSource() (restoreSource, error) {
	if _, none := r.Source.(restoreSourceNone); none && len(r.Failures) > 0 {
		return nil, r.Failures.refusal()
	}
	return r.Source, nil
}

// A recovery copy that verified, with its publication time, the repositories
// it does not cover and the verified contents.
type restoreCandidate struct {
	time    time.Time
	source  restoreSource
	missing []string
	archive *verifiedResumeArchive
	mirror  *checkpoint.VerifiedPublishedMirror
	git     []mirrorGitRepository
	fields  *core.SyncWorkerFields
}

// Rust: the `chrono::ParseError` text of an RFC 3339 timestamp that does not
// parse. chrono words its errors differently; an empty or truncated input
// and anything else are the two causes that matter here.
func chronoRFC3339Error(context string, text string) (time.Time, error) {
	instant, ok := core.ParseChronoRFC3339(text)
	if ok {
		return instant, nil
	}
	reason := "input contains invalid characters"
	if text == "" {
		reason = "premature end of input"
	}
	return time.Time{}, fmt.Errorf("%s: %s", context, reason)
}

// Resume can use a verified fallback. Automatic archival removes every
// copy, so it must inspect them all, including any verification failures.
func verifiedRecoveryCopies(ctx context.Context, session *core.SessionRecord, config *core.Config, scope restoreScope, mirror *store.SessionMirrorRecord, includeArchive bool) ([]restoreCandidate, restoreFailures) {
	var candidates []restoreCandidate
	var failures restoreFailures
	if archive := session.Checkpoint; archive != nil && includeArchive {
		candidate, err := archiveRestoreCandidate(ctx, session, config, archive)
		if err == nil && scope == restoreScopeExport {
			_, err = primaryRepository(&candidate.archive.Manifest)
		}
		if err != nil {
			failures = append(failures, restoreFailure{copy: "archive " + archive.ArchivePath, err: err})
		} else {
			candidates = append(candidates, candidate)
		}
	}
	if mirror != nil && ctx.Err() == nil {
		candidate, err := mirrorRestoreCandidate(ctx, session, config, scope, mirror)
		if err != nil {
			failures = append(failures, restoreFailure{copy: "mirror " + mirror.BuildDir, err: err})
		} else {
			candidates = append(candidates, candidate)
		}
	}
	return candidates, failures
}

func (c restoreCandidate) holdsNativeConversation(session *core.SessionRecord) bool {
	if c.archive != nil {
		_, ok := c.archive.nativeSessionToLoad(true)
		return ok
	}
	source := c.source.(restoreSourceMirror)
	captured, err := mirrorArchiveSession(session, &source.value, c.fields, true)
	if err != nil {
		return false
	}
	var paths []string
	for _, file := range c.mirror.Manifest().Files {
		if path, ok := strings.CutPrefix(file.Path, core.LiveSyncNativePrefix); ok {
			paths = append(paths, path)
		}
	}
	return checkpoint.NativeArtifactsHoldConversation(captured.HarnessKind, paths)
}

func (c restoreCandidate) unsealedHistoryOnly() bool {
	source, ok := c.source.(restoreSourceMirror)
	return ok && !source.value.IsSealed && c.mirror.Manifest().HistoryOnly
}

// A terminated host cannot supply a retained checkout or a local origin.
// Keep archival's inventory intact and filter only full restore choices.
func portableRecoveryCopies(session *core.SessionRecord, config *core.Config, candidates []restoreCandidate, failures restoreFailures) ([]restoreCandidate, restoreFailures, error) {
	portable := candidates[:0]
	_, raw := session.RecordCheckout().ProjectDirectory()
	for _, candidate := range candidates {
		var failure restoreFailure
		if candidate.mirror != nil {
			projection, err := store.LoadMaterializedSession(session.ID)
			if err != nil {
				return nil, nil, err
			}
			failure.copy = "mirror " + candidate.source.(restoreSourceMirror).value.BuildDir
			failure.err = validateRecoveryMirror(session, config, candidate.mirror.Manifest(), candidate.git, candidate.fields, projection, portableSuspendMirror, nil)
		} else {
			failure.copy = "archive " + candidate.source.(restoreSourceLegacyArchive).value.ArchivePath
			manifest := &candidate.archive.Manifest
			if raw {
				_, failure.err = lostRawLegacyRepository(manifest)
			}
			if failure.err == nil {
				failure.err = validateArchiveOriginDeltas(manifest, session.RecordCheckout().ManagedWorktree(), nil, nil)
			}
		}
		if failure.err != nil {
			failures = append(failures, failure)
		} else {
			portable = append(portable, candidate)
		}
	}
	return portable, failures, nil
}

func selectRestoreSourceContext(ctx context.Context, session *core.SessionRecord, config *core.Config, scope restoreScope, exactGeneration *int64) (restoreSelection, error) {
	mirror, err := store.LoadPublishedGeneration(session.ID)
	if err != nil {
		return restoreSelection{}, err
	}
	if exactGeneration != nil && mirror != nil && mirror.Generation != *exactGeneration {
		return restoreSelection{}, errors.New("lifecycle checkpoint generation is no longer published")
	}
	candidates, failures := verifiedRecoveryCopies(ctx, session, config, scope, mirror, exactGeneration == nil)
	// A cancelled request must not fall back to another copy or report damage.
	if err := ctx.Err(); err != nil {
		return restoreSelection{}, err
	}
	if exactGeneration != nil && len(candidates) == 0 {
		if len(failures) == 0 {
			failures = append(failures, restoreFailure{
				copy: fmt.Sprintf("session %s lifecycle checkpoint generation %d", session.ID, *exactGeneration),
				err:  errors.New("generation is missing"),
			})
		}
		return restoreSelection{}, failures.refusal()
	}
	if exactGeneration == nil && scope == restoreScopeFullRestore {
		terminated, err := sessionRecordedEc2Terminated(session)
		if err != nil {
			return restoreSelection{}, err
		}
		if terminated {
			candidates, failures, err = portableRecoveryCopies(session, config, candidates, failures)
			if err != nil {
				return restoreSelection{}, err
			}
		}
	}
	// A /clear can leave the session row naming the previous conversation.
	// Prefer the newest copy with history and let repair report an ID mismatch
	// instead of silently restoring cleared context. The mirror wins a tie.
	sort.SliceStable(candidates, func(a, b int) bool {
		if scope == restoreScopeNativeHistory && session.NativeSessionID != nil {
			hasNativeA := candidates[a].holdsNativeConversation(session)
			hasNativeB := candidates[b].holdsNativeConversation(session)
			if hasNativeA != hasNativeB {
				return !hasNativeA
			}
		}
		completeA, completeB := len(candidates[a].missing) == 0, len(candidates[b].missing) == 0
		if scope != restoreScopeNativeHistory && completeA != completeB {
			return !completeA
		}
		// An unsealed history-only copy cannot replace a complete workspace.
		if scope == restoreScopeFullRestore && completeA && candidates[a].unsealedHistoryOnly() != candidates[b].unsealedHistoryOnly() {
			return candidates[a].unsealedHistoryOnly()
		}
		return candidates[a].time.Compare(candidates[b].time) < 0
	})
	if len(candidates) > 0 {
		best := candidates[len(candidates)-1]
		var historyOnlyFallback bool
		if best.archive != nil && mirror != nil && slices.ContainsFunc(failures, func(f restoreFailure) bool {
			return errors.Is(f.err, errHistoryOnlyMirrorHasNoGit)
		}) {
			published, ok := core.ParseChronoRFC3339(mirror.PublishedAt)
			historyOnlyFallback = ok && !published.Before(best.time)
		}
		return restoreSelection{
			scope:               scope,
			HistoryOnlyFallback: historyOnlyFallback,
			Source:              best.source,
			MissingRepositories: best.missing,
			Failures:            failures,
			Archive:             best.archive,
			Mirror:              best.mirror,
			mirrorGit:           best.git,
			MirrorFields:        best.fields,
		}, nil
	}
	return restoreSelection{
		scope:               scope,
		Source:              restoreSourceNone{},
		MissingRepositories: []string{},
		Failures:            failures,
	}, nil
}

func archiveRestoreCandidate(ctx context.Context, session *core.SessionRecord, config *core.Config, archive *core.CheckpointMetadata) (restoreCandidate, error) {
	verified, err := verifyResumeCheckpointUnless(session.ID, archive, func() bool { return ctx.Err() != nil })
	if err != nil {
		return restoreCandidate{}, err
	}
	instant, err := chronoRFC3339Error("invalid archive creation time", archive.CreatedAt)
	if err != nil {
		return restoreCandidate{}, err
	}
	covered := func(saved *core.RepositoryManifest) bool {
		return saved.Metadata.PlainDirectory ||
			(!saved.Metadata.ReviewRefsMetadataOnly &&
				(saved.Metadata.OriginDelta != nil || saved.CommittedBundlePath != ""))
	}
	missing := []string{}
	if bundle := session.ProjectBundle(config); bundle != nil {
		for index := range bundle.Repositories {
			repo := &bundle.Repositories[index]
			found := false
			for savedIndex := range verified.Manifest.Repositories {
				saved := &verified.Manifest.Repositories[savedIndex]
				if covered(saved) &&
					(saved.Metadata.ID == repo.ID ||
						((session.ProjectDirectory != nil || session.ManagedWorktree != nil) &&
							repo.ID == bundle.PrimaryRepo &&
							saved.Metadata.ID == HostCheckoutRepository)) {
					found = true
					break
				}
			}
			if !found {
				missing = append(missing, repo.ID)
			}
		}
	} else {
		primary := verified.Manifest.Bundle.PrimaryRepository
		found := false
		for index := range verified.Manifest.Repositories {
			saved := &verified.Manifest.Repositories[index]
			if saved.Metadata.ID == primary && covered(saved) {
				found = true
				break
			}
		}
		if !found {
			missing = []string{primary}
		}
	}
	return restoreCandidate{
		time:    instant,
		source:  restoreSourceLegacyArchive{value: *archive},
		missing: missing,
		archive: &verified,
	}, nil
}

func mirrorRestoreCandidate(ctx context.Context, session *core.SessionRecord, config *core.Config, scope restoreScope, mirror *store.SessionMirrorRecord) (restoreCandidate, error) {
	verified, err := verifyPublishedMirror(ctx, mirror, scope)
	if err != nil {
		return restoreCandidate{}, err
	}
	var missing []string
	if scope == restoreScopeNativeHistory || (verified.Manifest().HistoryOnly && !scope.gitOnly()) {
		missing = []string{}
	} else {
		missing = mirrorMissingRepositories(session, config, verified.Manifest())
	}
	manifest := verified.Manifest()
	var git []mirrorGitRepository
	if scope.validatesGit() {
		// Only preflight the repositories the operation will consume.
		retainRestoreRepositories(session, config, verified.VerifiedPublishedMirror, missing)
		directory := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
		git, err = readMirrorGitPreflight(ctx, directory, manifest, mirrorPrimary(session, manifest, session.ProjectBundle(config)))
		if err != nil {
			return restoreCandidate{}, err
		}
	}
	if scope == restoreScopeExport {
		if _, borrowed := manifest.Git.(core.GitCaptureBorrowed); borrowed {
			return restoreCandidate{}, errors.New("mirror has no repository payload for export")
		}
		if !isPlainProjectDirectory(session) {
			// Synthesis uses the checkout's primary, even for older manifests
			// that named the attached checkout with the synthetic project ID.
			id := HostCheckoutRepository
			if _, attached := session.RecordCheckout().ProjectDirectory(); !attached {
				if bundle := session.ProjectBundle(config); bundle != nil {
					id = bundle.PrimaryRepo
				}
			}
			if slices.Contains(missing, id) || !slices.ContainsFunc(git, func(repo mirrorGitRepository) bool { return repo.id == id }) {
				return restoreCandidate{}, fmt.Errorf("mirror lacks primary repository %s", id)
			}
		}
	}
	instant, err := chronoRFC3339Error("invalid mirror publication time", mirror.PublishedAt)
	if err != nil {
		return restoreCandidate{}, err
	}
	return restoreCandidate{
		time:    instant,
		source:  restoreSourceMirror{value: verified.selected},
		missing: missing,
		mirror:  verified.VerifiedPublishedMirror,
		git:     git,
		fields:  verified.fields,
	}, nil
}

func retainRestoreRepositories(session *core.SessionRecord, config *core.Config, verified *checkpoint.VerifiedPublishedMirror, missing []string) {
	bundle := session.ProjectBundle(config)
	primary := mirrorPrimary(session, verified.Manifest(), bundle)
	attached := session.ProjectDirectory != nil || session.ManagedWorktree != nil
	missingGit := slices.Clone(missing)
	if attached && bundle != nil && slices.Contains(missing, bundle.PrimaryRepo) {
		missingGit = append(missingGit, HostCheckoutRepository)
	}
	manifest := verified.Manifest()
	complete := map[string]struct{}{}
	for id := range manifest.RetainedCheckouts {
		complete[id] = struct{}{}
	}
	for index := range manifest.Files {
		id, name, ok := checkpoint.GitPart(manifest.Files[index].Path, primary)
		if !ok || name != "metadata.json" {
			continue
		}
		hasCheckout := slices.ContainsFunc(manifest.Files, func(other checkpoint.ManifestFile) bool {
			otherID, otherName, otherOK := checkpoint.GitPart(other.Path, primary)
			return otherOK && otherID == id && otherName == "checkout.json"
		})
		if hasCheckout {
			complete[id] = struct{}{}
		}
	}
	verified.RetainRepositories(primary, func(id string) bool {
		if _, ok := complete[id]; !ok {
			return false
		}
		if slices.Contains(missingGit, id) {
			return false
		}
		if id == primary || (attached && id == HostCheckoutRepository) {
			return true
		}
		return bundle != nil && slices.ContainsFunc(bundle.Repositories, func(repo core.ProjectRepository) bool { return repo.ID == id })
	})
	if len(manifest.RepositoriesCovered) == 0 && !holdsCopiedGit(manifest) {
		manifest.GitOrdinal = nil
	}
}

func moveRecoverySourceOf(controller *Controller, sessionID string) (MoveRecoverySource, error) {
	session := controller.State.Sessions.GetShared(sessionID)
	if session == nil {
		return MoveRecoverySource{}, errors.New("Move session is missing")
	}
	selection, err := selectRestoreSource(session, &controller.Config, restoreScopeFullRestore, nil)
	if err != nil {
		return MoveRecoverySource{}, err
	}
	source, err := selection.intoSource()
	if err != nil {
		return MoveRecoverySource{}, err
	}
	switch source := source.(type) {
	case restoreSourceMirror:
		return MoveRecoverySource{Notice: core.MoveRecoveryNotice{CreatedAt: source.value.PublishedAt, LiveCheckpoint: true}}, nil
	case restoreSourceLegacyArchive:
		return MoveRecoverySource{Notice: core.MoveRecoveryNotice{CreatedAt: source.value.CreatedAt, LiveCheckpoint: false}}, nil
	case restoreSourceNone:
		return MoveRecoverySource{}, errors.New("The source is gone and has no recovery copy")
	}
	panic(fmt.Sprintf("unclassified restore source %T", source))
}

// Rust: the `MirrorCheckout` nested in `validate_mirror_git_preflight`.
type gitPreflightParts struct {
	metadata *checkpoint.ManifestFile
	checkout *checkpoint.ManifestFile
}

func mirrorGitParts(manifest *checkpoint.Manifest, primary string) (map[string]*gitPreflightParts, error) {
	parts := map[string]*gitPreflightParts{}
	for index := range manifest.Files {
		file := &manifest.Files[index]
		id, name, ok := checkpoint.GitPart(file.Path, primary)
		if !ok {
			continue
		}
		entry := parts[id]
		if entry == nil {
			entry = &gitPreflightParts{}
			parts[id] = entry
		}
		switch name {
		case "metadata.json":
			if entry.metadata != nil {
				return nil, fmt.Errorf("duplicate mirror Git metadata for %s", id)
			}
			entry.metadata = file
		case "checkout.json":
			if entry.checkout != nil {
				return nil, fmt.Errorf("duplicate mirror checkout for %s", id)
			}
			entry.checkout = file
		}
	}
	return parts, nil
}

type mirrorGitRepository struct {
	id           string
	metadata     *core.WorkspaceSnapshotMetadata
	subdirectory *string
}

// Verify the copy itself before ranking it. Probing the destination requires
// a chosen host, so carry the checked metadata to that step.
func readMirrorGitPreflight(ctx context.Context, sessionDir string, manifest *checkpoint.Manifest, primary string) ([]mirrorGitRepository, error) {
	parts, err := mirrorGitParts(manifest, primary)
	if err != nil {
		return nil, err
	}
	for _, id := range manifest.RepositoriesCovered {
		if _, ok := parts[id]; !ok {
			return nil, fmt.Errorf("mirror Git metadata is incomplete for %s", id)
		}
	}
	if manifest.GitOrdinal != nil && len(parts) == 0 {
		return nil, errors.New("mirror Git metadata is incomplete")
	}
	ids := make([]string, 0, len(parts))
	for id := range parts {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	repos := make([]mirrorGitRepository, 0, len(ids))
	for _, id := range ids {
		entry := parts[id]
		if entry.metadata == nil || entry.checkout == nil {
			return nil, fmt.Errorf("mirror Git metadata is incomplete for %s", id)
		}
		var checkout struct {
			CheckoutSubdirectory *string `json:"checkout_subdirectory"`
		}
		if err := readPublishedMirrorJSON(ctx, sessionDir, entry.checkout, &checkout); err != nil {
			return nil, err
		}
		if checkout.CheckoutSubdirectory != nil {
			if _, err := core.ArchivePathText(*checkout.CheckoutSubdirectory); err != nil {
				return nil, err
			}
		}
		metadata, err := readMirrorGitMetadata(ctx, sessionDir, entry.metadata)
		if err != nil {
			return nil, err
		}
		if metadata.OriginURL != nil {
			if core.OriginContainsCredentials(*metadata.OriginURL) {
				return nil, errors.New("mirror origin contains credentials")
			}
			if _, err := checkpoint.ResolveRecordedOrigin(*metadata.OriginURL, ""); err != nil {
				return nil, err
			}
		}
		repos = append(repos, mirrorGitRepository{id, metadata, checkout.CheckoutSubdirectory})
	}
	return repos, nil
}

func validateMirrorGitPreflight(sessionDir string, manifest *checkpoint.Manifest, worktree *core.ManagedWorktree, destination core.ManagedWorktreeTarget, retainedOwner *mirrorCheckoutOwner, ownerName string, executor core.CommandExecutor) error {
	primary := ""
	if manifest.PrimaryRepository != nil {
		primary = *manifest.PrimaryRepository
	}
	git, err := readMirrorGitPreflight(context.Background(), sessionDir, manifest, primary)
	if err != nil {
		return err
	}
	return validateMirrorOrigins(manifest, git, worktree, destination, retainedOwner, ownerName, executor)
}

func validateMirrorOrigins(manifest *checkpoint.Manifest, git []mirrorGitRepository, worktree *core.ManagedWorktree, destination core.ManagedWorktreeTarget, retainedOwner *mirrorCheckoutOwner, ownerName string, executor core.CommandExecutor) error {
	for _, repo := range git {
		metadata := repo.metadata
		if metadata.OriginURL != nil {
			origin := *metadata.OriginURL
			// An attached checkout on its own host supplies the files. Check
			// the recorded URL, but we won't clone from it or replay a delta.
			if worktree == nil && retainedOwner.on(destination) {
				if _, err := checkpoint.ResolveRecordedOrigin(origin, retainedOwner.path); err != nil {
					return err
				}
			} else if err := validateSnapshotOrigin(snapshotOriginConfigured{value: origin, objectFormat: metadata.ObjectFormat}, metadata.Prerequisites, worktree, destination, executor); err != nil {
				return err
			}
		}
	}
	retained := make([]string, 0, len(manifest.RetainedCheckouts))
	for id := range manifest.RetainedCheckouts {
		retained = append(retained, id)
	}
	slices.Sort(retained)
	for _, id := range retained {
		origin := snapshotOriginRetained{checkout: manifest.RetainedCheckouts[id], owner: retainedOwner, ownerName: ownerName}
		if err := validateSnapshotOrigin(origin, nil, worktree, destination, executor); err != nil {
			return err
		}
	}
	return nil
}

func readMirrorGitMetadata(ctx context.Context, sessionDir string, file *checkpoint.ManifestFile) (*core.WorkspaceSnapshotMetadata, error) {
	var metadata core.WorkspaceSnapshotMetadata
	if err := readPublishedMirrorJSON(ctx, sessionDir, file, &metadata); err != nil {
		return nil, err
	}
	return &metadata, nil
}

type mirrorCheckoutOwner struct {
	target core.ManagedWorktreeTarget
	path   string
}

func (owner *mirrorCheckoutOwner) on(destination core.ManagedWorktreeTarget) bool {
	return owner != nil && destination != nil && destination.SameLocation(owner.target)
}

// Only bare targets can retain a checkout.
func mirrorTarget(config *core.Config, id string) core.ManagedWorktreeTarget {
	target, _ := client.ManagedWorktreeTarget(config.Targets[id])
	return target
}

// A template may have been repointed since Suspend. The session retains
// its original connection even after the live locator has gone.
func mirrorOwnerTarget(session *core.SessionRecord, config *core.Config) core.ManagedWorktreeTarget {
	if runtime := session.TargetRuntime; runtime != nil {
		switch runtime.Kind {
		case core.TargetTemplateLocalBare{}.KindName():
			return core.ManagedWorktreeTargetLocal{}
		case core.TargetTemplateSshBare{}.KindName():
			if conn, ok := runtime.Connection.(core.TargetConnectionSsh); ok {
				target, _ := client.ManagedWorktreeTarget(core.TargetTemplateSshBare{SSH: conn.SSH})
				return target
			}
		}
		return nil
	}
	return mirrorTarget(config, session.TargetTemplateID)
}

func validateMirrorLocation(session *core.SessionRecord, config *core.Config, checkout core.Checkout, destination core.ManagedWorktreeTarget, manifest *checkpoint.Manifest, git []mirrorGitRepository, executor core.CommandExecutor) error {
	var owner *mirrorCheckoutOwner
	if path, raw := checkout.ProjectDirectory(); raw {
		if target := mirrorOwnerTarget(session, config); target != nil {
			owner = &mirrorCheckoutOwner{target, path}
		}
	}
	directory := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
	if git == nil {
		return validateMirrorGitPreflight(directory, manifest, checkout.Effective().ManagedWorktree(), destination, owner, session.TargetTemplateID, executor)
	}
	return validateMirrorOrigins(manifest, git, checkout.Effective().ManagedWorktree(), destination, owner, session.TargetTemplateID, executor)
}

func validateSnapshotOriginOf(origin snapshotOrigin, prerequisites []string, worktree *core.ManagedWorktree, destination core.ManagedWorktreeTarget, executor core.CommandExecutor) error {
	if retained, ok := origin.(snapshotOriginRetained); ok {
		noRemote := core.RefusalPreconditionf("This repository has no remote. Resume on %s with the retained checkout.", retained.ownerName).Final()
		if !retained.owner.on(destination) {
			return noRemote
		}
		if !core.PathStartsWith(retained.owner.path, retained.checkout) {
			return noRemote
		}
		// Capture records the checkout's top level, so the checkout must
		// still be one: not a folder in a repository around it (#3319), nor
		// a `.git` configured bare (#3432).
		holdsGit, output, err := holdsOwnGitCheckout(executor, destination, retained.checkout)
		if err != nil {
			return fmt.Errorf("retained checkout host is unreachable: %w", err)
		}
		if output.Status != 0 {
			// A failed command is no answer about the checkout.
			return fmt.Errorf("check retained checkout: git rev-parse exited with status %d: %s", output.Status, core.LossyUTF8(output.Stderr))
		}
		if !holdsGit {
			return fmt.Errorf("check retained checkout: %s is not the top level of a Git working tree", retained.checkout)
		}
		return nil
	}
	configured := origin.(snapshotOriginConfigured)
	if core.ValidateNetworkURL(configured.value) == nil {
		return nil
	}
	noNetworkRemote := core.RefusalPreconditionf("This project has no network remote. Resume on the target that holds it.").Final()
	if worktree == nil {
		return noNetworkRemote
	}
	if destination == nil || !destination.SameLocation(worktree.Target) {
		return noNetworkRemote
	}
	resolved, err := checkpoint.ResolveRecordedOrigin(configured.value, worktree.WorktreeRoot)
	if err != nil {
		return err
	}
	local, isLocal := resolved.(checkpoint.RecordedOriginLocal)
	if !isLocal {
		panic("network origins return before this point")
	}
	// The probes ask whether the recorded origin can rebuild the checkout
	// under the Git configuration the restore fetches it with: the user's
	// and the system's, and, when the project's checkout seeds the clone,
	// the url.*.insteadOf rules the clone copies from it (#3259). Anything
	// else in the checkout's configuration does not reach the restore
	// (#3191). Git applies the rules: `ls-remote --get-url` names the
	// repository a fetch reaches, and `ls-remote` gets the recorded URL
	// with the same rules, so Git rewrites it once, as a fetch does. Both
	// run in `/`, so no repository around the working directory adds rules
	// of its own. The URL is absolute or relative to a home directory.
	rules, err := restoreOriginRewriteRules(executor, destination, worktree.SourceRepository, configured.objectFormat, local.Origin.URL)
	if err != nil {
		return err
	}
	git := func(args ...string) []string {
		return append(append([]string{"-C", "/"}, rules...), args...)
	}
	getURL := targets.ManagedTargetCommand(
		core.SshTrafficClassControl,
		destination,
		"git",
		git("ls-remote", "--get-url", "--", local.Origin.URL),
	).WithPurpose("resolve local checkpoint source")
	output, err := executor.Execute(&getURL)
	if err != nil {
		return fmt.Errorf("checkpoint source host is unreachable; restore access or use --without-checkpoint or destroy: %w", err)
	}
	if output.Status != 0 {
		return fmt.Errorf("resolve checkpoint source %s: git ls-remote --get-url exited with status %d", local.Origin.Path, output.Status)
	}
	effective, ok := strings.CutSuffix(string(output.Stdout), "\n")
	if !ok || !utf8.ValidString(effective) || strings.ContainsAny(effective, "\r\n") {
		return fmt.Errorf("resolve checkpoint source %s: git ls-remote --get-url printed no single URL", local.Origin.Path)
	}
	objects := local.Origin.Path
	if effective != local.Origin.URL {
		if err := checkRewrittenOrigin(executor, worktree, destination, local.Origin.URL, configured.value, effective); err != nil {
			return err
		}
		objects = effective
	}
	probe, err := unattendedOnManagedTarget(executor, destination, targets.ManagedTargetCommand(
		core.SshTrafficClassControl,
		destination,
		"git",
		git("ls-remote", "--", local.Origin.URL),
	).WithPurpose("check local checkpoint source"))
	if err != nil {
		return err
	}
	output, err = executor.Execute(&probe)
	if err != nil {
		return fmt.Errorf("checkpoint source host is unreachable; restore access or use --without-checkpoint or destroy: %w", err)
	}
	if output.Status != 0 {
		return fmt.Errorf("checkpoint source %s is unavailable or lacks required Git objects; restore access or use --without-checkpoint or destroy", objects)
	}
	if len(prerequisites) != 0 {
		// The object check reads the repository the transport opened.
		repository, err := checkpoint.LocalTransportRepository(
			managedTargetGit{executor: executor, target: destination},
			func(path string) (bool, error) {
				return targets.RegularFileOnManagedTarget(executor, destination, path)
			},
			"/", objects)
		if err != nil {
			return fmt.Errorf("checkpoint source host is unreachable; restore access or use --without-checkpoint or destroy: %w", err)
		}
		if repository == "" {
			return fmt.Errorf("checkpoint source %s is unavailable or lacks required Git objects; restore access or use --without-checkpoint or destroy", objects)
		}
		command := targets.ManagedTargetCommand(
			core.SshTrafficClassControl,
			destination,
			"git",
			[]string{"-C", "/", "--git-dir", repository, "cat-file", "--batch-check=%(objectname) %(objecttype)"},
		).WithPurpose("check local checkpoint objects")
		command = command.WithSensitiveStdin([]byte(strings.Join(prerequisites, "\n") + "\n"))
		output, err := executor.Execute(&command)
		if err != nil {
			return fmt.Errorf("checkpoint source host is unreachable; restore access or use --without-checkpoint or destroy: %w", err)
		}
		if output.Status != 0 {
			return fmt.Errorf("checkpoint source %s is unavailable or lacks required Git objects; restore access or use --without-checkpoint or destroy", objects)
		}
		if !utf8.Valid(output.Stdout) {
			return errors.New("decode git cat-file --batch-check output: invalid UTF-8")
		}
		answers := rustLines(string(output.Stdout))
		if len(answers) != len(prerequisites) {
			return fmt.Errorf("git cat-file answered %d of %d checkpoint objects", len(answers), len(prerequisites))
		}
		var missing []string
		for index, answer := range answers {
			if strings.HasSuffix(answer, " missing") || strings.HasSuffix(answer, " ambiguous") {
				missing = append(missing, prerequisites[index])
			}
		}
		if len(missing) != 0 {
			return fmt.Errorf("checkpoint source %s is missing required Git objects: %s; restore access or use --without-checkpoint or destroy", objects, strings.Join(missing, ", "))
		}
	}
	return nil
}

// managedTargetGit runs checkpoint's Git commands on a managed worktree's
// target. They take no extra environment, which an SSH host could not get.
type managedTargetGit struct {
	executor core.CommandExecutor
	target   core.ManagedWorktreeTarget
}

func (g managedTargetGit) Run(repository string, command *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	if len(command.Env) != 0 {
		return checkpoint.GitOutput{}, errors.New("a Git command on the checkpoint source host takes no extra environment")
	}
	spec := targets.ManagedTargetCommand(core.SshTrafficClassControl, g.target, "git", append([]string{"-C", repository}, command.Arguments...)).
		WithPurpose("inspect local checkpoint source")
	if len(command.Stdin) != 0 {
		spec = spec.WithSensitiveStdin(command.Stdin)
	}
	output, err := g.executor.Execute(&spec)
	return checkpoint.GitOutput{Status: output.Status, Stdout: output.Stdout, Stderr: output.Stderr}, err
}

// restoreOriginRewriteRules are the `-c` arguments that give a Git command on
// target the url.*.insteadOf rules for url that a clone restored from a
// snapshot of objectFormat copies from the project checkout.
// The arguments follow the user's and the system's rules, as the clone's own
// configuration file does, so Git reads all of them in the clone's order.
func restoreOriginRewriteRules(executor core.CommandExecutor, target core.ManagedWorktreeTarget, source string, objectFormat string, url string) ([]string, error) {
	seeds, err := snapshotCloneSeedsFromSource(executor, target, source, objectFormat)
	if err != nil || !seeds {
		return nil, err
	}
	preferences, err := cloneLocalPreferences(executor, target, source)
	if err != nil {
		return nil, err
	}
	// Git groups insteadOf values by the URL they stand for, in the order
	// each URL first appears, and takes the first group with the longest
	// value that starts url (make_rewrite and alias_url in Git's remote.c).
	// Only values that start url can be chosen, so passing just those, with
	// their groups in first-appearance order, keeps the answer and keeps
	// every other URL, which can hold credentials, off the command line.
	var bases []string
	seen := map[string]bool{}
	values := map[string][]string{}
	for _, entry := range preferences {
		base, ok := strings.CutPrefix(entry.key, "url.")
		if !ok {
			continue
		}
		if base, ok = strings.CutSuffix(base, ".insteadof"); !ok {
			continue
		}
		if !seen[base] {
			seen[base] = true
			bases = append(bases, base)
		}
		if strings.HasPrefix(url, entry.value) {
			values[base] = append(values[base], entry.value)
		}
	}
	var rules []string
	for _, base := range bases {
		if len(values[base]) == 0 {
			continue
		}
		// `git -c` ends the name at the first `=`. A URL with credentials
		// is kept off the command line, which other users of the host can
		// read. Neither is printed.
		if strings.Contains(base, "=") {
			return nil, errors.New("a url.*.insteadOf rule of the project's checkout names a URL with '=', which this check cannot pass to Git; use --without-checkpoint or destroy")
		}
		if core.OriginContainsCredentials(base) {
			return nil, errors.New("a url.*.insteadOf rule of the project's checkout names a URL with credentials, which this check does not pass to Git; use --without-checkpoint or destroy")
		}
		for _, value := range values[base] {
			rules = append(rules, "-c", "url."+base+".insteadof="+value)
		}
	}
	return rules, nil
}

// checkRewrittenOrigin refuses a rewrite of a local checkpoint origin that
// this check cannot follow the way the restore will. url is the recorded
// origin as Git receives it, recorded as written, and effective what Git
// rewrites url to. The rewritten URL is never named because it can hold credentials.
func checkRewrittenOrigin(executor core.CommandExecutor, worktree *core.ManagedWorktree, destination core.ManagedWorktreeTarget, url string, recorded string, effective string) error {
	notChecked := func(why string) error {
		return fmt.Errorf("a url.*.insteadOf rule rewrites checkpoint source %s, and %s; use --without-checkpoint or destroy", url, why)
	}
	// A relative legacy origin is anchored at the checkout, which a
	// legacy worktree's restore moves, so a rule may match only one of
	// the two spellings.
	if url != recorded {
		return notChecked("the origin was recorded as a relative path")
	}
	if !absoluteOnManagedTarget(destination, effective) && !core.HomeRelativeGitURL(effective) {
		return notChecked("the rewritten URL is not an absolute path on the target")
	}
	// Capture checked that the session's checkout does not depend on the
	// origin it fetches from. While that checkout exists it must reach the
	// same repository, or Suspend and Destroy could remove the repository
	// the restore will fetch from.
	exists, err := targets.PathExistsOnManagedTarget(executor, destination, worktree.WorktreeRoot)
	if err != nil || !exists {
		return err
	}
	current := managedGitCommand(core.SshTrafficClassControl, destination, worktree.WorktreeRoot, []string{"ls-remote", "--get-url", "--", url}, "resolve the session checkout's origin")
	output, err := executor.Execute(&current)
	if err != nil {
		return fmt.Errorf("checkpoint source host is unreachable; restore access or use --without-checkpoint or destroy: %w", err)
	}
	if output.Status != 0 || string(output.Stdout) != effective+"\n" {
		return notChecked("the session's checkout fetches it from elsewhere")
	}
	return nil
}

// absoluteOnManagedTarget is whether path is an absolute path on target.
func absoluteOnManagedTarget(target core.ManagedWorktreeTarget, path string) bool {
	return core.IsAbsoluteForSSH(managedTargetOS(target), path)
}

// ensureRecoveryCopyOwned refuses to restore sessionID from source when the
// session works in another session's environment. Its harness starts in the
// owner's checkout, so a restore of its own would rebuild a workspace and
// native history the harness never opens; a closed child is never resumed
// independently of its parent. A session without a recovery copy passes.
func (c *Controller) ensureRecoveryCopyOwned(source restoreSource, sessionID string) error {
	if _, none := source.(restoreSourceNone); none {
		return nil
	}
	owner, ok := c.State.EnvironmentOwnerID(sessionID)
	if !ok {
		return fmt.Errorf("session %s has no environment owner binding", sessionID)
	}
	if !core.RestoresFromRecoveryCopy(sessionID, &owner) {
		return core.BorrowedRecoveryRefusal()
	}
	return nil
}

// Preview and completion report what the destination removes from the
// settings the Move inherits (StateState.MoveInheritedSettings), even if the
// request already cleared them.
func moveDroppedSettings(bare bool, inherited core.AppliedContainerSettings) droppedSettings {
	if !bare {
		return droppedSettings{}
	}
	dropped := containerOnlySettings(inherited.ResourceAllocation, inherited.AdditionalMounts)
	// A bare target keeps no saved size of any kind: it refuses an inherited
	// one, so a Move that reaches it has cleared it.
	dropped.size = inherited.ResourceAllocation != nil
	return dropped
}

// moveDestinationNotice words the settings a Move of source removes when its
// destination is bare. source is the record from before the Move removes them.
// It is nil when the Move removes nothing.
func (c *Controller) moveDestinationNotice(bare bool, source *core.SessionRecord) *l10n.Message {
	if source == nil {
		return nil
	}
	if notice, ok := moveDroppedSettings(bare, c.State.MoveInheritedSettings(source)).moveNotice(); ok {
		return &notice
	}
	return nil
}

func (r *resumePhaseTimer) logCompleted() {
	slog.Debug("resume phase completed",
		"session_id", r.sessionID,
		"phase", r.phase,
		"elapsed_ms", time.Since(r.started).Milliseconds())
}

// Grok reports the same missing-file error for an unused session and a
// damaged one. Check before choosing a fresh session or a text handoff.
func (v *verifiedResumeArchive) validateNativeHistory(nativeContinuity bool) error {
	session := &v.Manifest.Session
	if !nativeContinuity || session.HarnessKind != core.HarnessKindGrok || checkpoint.ArchiveHoldsNativeConversation(&v.Manifest) {
		return nil
	}
	if v.CanonicalSession != nil && checkpoint.CurrentNativeSessionIsUnused(v.CanonicalSession, &session.NativeSessionID) {
		return nil
	}
	return fmt.Errorf("Grok native session history for %s is missing from this incomplete archive. Retry Resume with a complete checkpoint containing meta.json and session.sqlite or the legacy conversation files", session.NativeSessionID)
}

// resolveNativeContinuity checks Grok's history invariant before a mirror
// archive without native files can downgrade same-profile continuity to a
// fresh session or text handoff.
func (v *verifiedResumeArchive) resolveNativeContinuity(sameProfileContinuity bool, transient bool) (bool, error) {
	if err := v.validateNativeHistory(sameProfileContinuity); err != nil {
		return false, err
	}
	return sameProfileContinuity && (!transient || checkpoint.ArchiveHoldsNativeConversation(&v.Manifest)), nil
}

func (v *verifiedResumeArchive) nativeSessionToLoadOf(nativeContinuity bool) (string, bool) {
	if nativeContinuity && checkpoint.ArchiveHoldsNativeConversation(&v.Manifest) {
		return v.Manifest.Session.NativeSessionID, true
	}
	return "", false
}

func loadInPlaceSubagentPromptDataOf(sessionID string) (*string, *l10n.Message, error) {
	state, err := store.LoadState()
	if err != nil {
		return nil, nil, fmt.Errorf("load current retained sub-agents for the in-place resume: %w", err)
	}
	children := moveChildren(&state, sessionID)
	var prompt *string
	var notice *l10n.Message
	if text, ok := core.InPlaceSubagentsPromptContext(children); ok {
		prompt = &text
	}
	if words, ok := core.InPlaceSubagentsNotice(children); ok {
		notice = &words
	}
	return prompt, notice, nil
}

func verifyResumeCheckpointUnlessOf(sessionID string, checkpointArg *core.CheckpointMetadata, cancel checkpoint.ArchivePurgeCancel) (verifiedResumeArchive, error) {
	archivePath, err := func() (string, error) {
		phase := newResumePhaseTimer(sessionID, "verify checkpoint archive")
		defer phase.Drop()
		resolved, err := core.Canonicalize(checkpointArg.ArchivePath)
		if err != nil {
			return "", fmt.Errorf("resolve checkpoint archive %s: %w", checkpointArg.ArchivePath, err)
		}
		return resolved, nil
	}()
	if err != nil {
		return verifiedResumeArchive{}, err
	}
	if info, statErr := os.Stat(archivePath); !filepath.IsAbs(archivePath) || statErr != nil || !info.Mode().IsRegular() {
		return verifiedResumeArchive{}, fmt.Errorf("checkpoint archive path is not an absolute regular file: %s", archivePath)
	}
	metadata, err := func() (checkpoint.VerifiedArchiveMetadata, error) {
		phase := newResumePhaseTimer(sessionID, "verify checkpoint archive contents")
		defer phase.Drop()
		if cancel != nil {
			return checkpoint.VerifyArchiveStreamingUnless(archivePath, cancel)
		}
		return checkpoint.VerifyArchiveStreaming(archivePath)
	}()
	if err != nil {
		return verifiedResumeArchive{}, err
	}
	if metadata.ArchiveSha256 != checkpointArg.Sha256 || metadata.Manifest.Session.ID != sessionID {
		return verifiedResumeArchive{}, errors.New("persisted checkpoint verification failed")
	}
	for index := range metadata.Manifest.Repositories {
		origin := metadata.Manifest.Repositories[index].Metadata.Origin
		if strings.HasPrefix(origin, "mj-local:") || strings.HasPrefix(origin, "ext::") {
			return verifiedResumeArchive{}, errors.New("resuming legacy host-bridge sessions is not supported; start a new network-backed session")
		}
	}
	canonicalSession := metadata.CanonicalSession
	return verifiedResumeArchive{
		ArchivePath:      archivePath,
		Manifest:         metadata.Manifest,
		CanonicalSession: &canonicalSession,
	}, nil
}

// HasSavedUncommittedEdits inspects only the copy that supplied native
// history. Archives are verified in full. Pin a mirror to its original
// generation because history verification deliberately omits its Git files.
// A positive result supplies a deferred pack reader. Only deriving the patch
// can detect a submodule change or staged edits undone in the working tree.
func (s *restoreSelection) HasSavedUncommittedEdits(ctx context.Context, session *core.SessionRecord, config *core.Config) (func() (*checkpoint.SpooledWorkspaceSnapshot, error), error) {
	var metadata *core.WorkspaceSnapshotMetadata
	var spool func() (*checkpoint.SpooledWorkspaceSnapshot, error)
	switch src := s.Source.(type) {
	case restoreSourceNone:
		return nil, savedEditsRefusal{l10n.NewError("No recovery copy is available.")}
	case restoreSourceLegacyArchive:
		a := s.Archive
		repo, err := primaryRepository(&a.Manifest)
		if err != nil {
			return nil, err
		}
		metadata = repo.Metadata.OriginDelta
		if metadata == nil {
			return nil, savedEditsRefusal{l10n.NewError("This archive predates support for restoring tracked edits.")}
		}
		spool = func() (*checkpoint.SpooledWorkspaceSnapshot, error) {
			return checkpoint.SpoolOriginDeltaSnapshotUnless(a.ArchivePath, &a.Manifest, repo, func() bool { return ctx.Err() != nil })
		}
	case restoreSourceMirror:
		if s.Mirror.Manifest().HistoryOnly || len(s.Mirror.Manifest().RetainedCheckouts) > 0 {
			return nil, savedEditsRefusal{l10n.NewError("The mirror contains no portable checkout.")}
		}
		verified, err := selectRestoreSourceContext(ctx, session, config, restoreScopeGitOnly, &src.value.Generation)
		if err != nil {
			return nil, err
		}
		if restoreSourceIdKey(restoreSourceIdOf(verified.Source)) != restoreSourceIdKey(restoreSourceIdOf(s.Source)) {
			return nil, savedEditsRefusal{l10n.NewError("The selected recovery copy changed.")}
		}
		primary := mirrorPrimary(session, verified.Mirror.Manifest(), session.ProjectBundle(config))
		for _, repo := range verified.mirrorGit {
			if repo.id == primary {
				metadata = repo.metadata
				spool = func() (*checkpoint.SpooledWorkspaceSnapshot, error) {
					return verified.Mirror.SpoolTrackedSnapshot(ctx, primary, repo.id, metadata)
				}
				break
			}
		}
		if metadata == nil {
			return nil, savedEditsRefusal{l10n.NewError("The mirror contains no portable checkout.")}
		}
	}
	if absence, ok := checkpoint.SavedTrackedEdits(metadata); !ok {
		return nil, absence
	}
	return spool, nil
}
