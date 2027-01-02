// Port of mj-import/src/import/native_import.rs.

package mjimport

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// NativeImportRequest is one already-located, already-parsed native session
// to import. The optional fields are nil when absent.
type NativeImportRequest struct {
	Harness           core.HarnessKind
	HarnessHome       string
	NativeSessionID   string
	SourcePath        string
	Transcript        *ClaudeTranscript
	BundleID          string
	ProfileID         *string
	Title             *string
	DaemonProjectRoot *string
	ArchiveDirectory  string
	// NetworkGit runs Git directly when nil. Tests substitute the transport.
	NetworkGit core.CommandExecutor
}

// ImportNativeSession builds, verifies, and installs a local archive for one
// already-located, already-parsed native session, for any harness, then
// updates the in-memory state. The caller saves state only after this
// returns successfully. control is nil when the caller neither cancels nor
// follows progress.
func ImportNativeSession(
	config *core.Config,
	state *core.StateState,
	request NativeImportRequest,
	control *ImportControl,
) (ImportedClaudeSession, error) {
	harness := request.Harness
	nativeSessionID := request.NativeSessionID
	sourcePath := request.SourcePath
	bundleID := request.BundleID
	bundle, ok := config.Bundles[bundleID]
	if !ok {
		return ImportedClaudeSession{}, fmt.Errorf("unknown bundle %s", core.RustDebugString(bundleID))
	}
	var sessionTitleOverride *string
	var title string
	switch {
	case request.Title != nil && strings.TrimSpace(*request.Title) != "":
		override := *request.Title
		sessionTitleOverride = &override
		title = override
	case request.Title != nil:
		return ImportedClaudeSession{}, errors.New("import title must not be empty")
	default:
		title = fmt.Sprintf("Imported %s session %s", harness.DisplayName(), nativeSessionID)
	}
	nativeArtifacts, err := checkpoint.CollectImportNativeArtifacts(harness, request.HarnessHome, nativeSessionID, sourcePath)
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	// Own the selected native bytes through archive publication. A harness
	// may keep writing its source files after this import's canonical
	// capture.
	if err := os.MkdirAll(request.ArchiveDirectory, 0o777); err != nil {
		return ImportedClaudeSession{}, importIOError(err)
	}
	nativeSnapshot, err := os.MkdirTemp(request.ArchiveDirectory, "native-import-")
	if err != nil {
		return ImportedClaudeSession{}, importIOError(err)
	}
	defer core.RemoveAllLeftover(nativeSnapshot, core.LeftoverScratch)
	var capturedSource *string
	// A Grok Build session is a directory, and its projection reads the
	// files beside one another, so the capture keeps the harness home's own
	// layout.
	var capturedGrok grokCapture
	for index := range nativeArtifacts {
		artifact := &nativeArtifacts[index]
		if control != nil {
			if err := control.checkCancelled(); err != nil {
				return ImportedClaudeSession{}, err
			}
		}
		path := filepath.Join(nativeSnapshot, strconv.Itoa(index))
		if harness == core.HarnessKindGrok {
			captured, err := capturedGrok.place(nativeSnapshot, artifact.RelativePath)
			if err != nil {
				return ImportedClaudeSession{}, err
			}
			path = captured
		}
		var selected bool
		switch harness {
		case core.HarnessKindMuse, core.HarnessKindMuseNative, core.HarnessKindDsh:
			original, isFile := artifact.Data.(core.NativeArtifactDataFile)
			selected = isFile && importComparePaths(string(original), sourcePath) == 0
		case core.HarnessKindOpenCode:
			selected = importComparePaths(artifact.RelativePath, checkpoint.OpencodeDatabase) == 0
		default:
		}
		if err := copyNativeArtifact(artifact, path, control); err != nil {
			return ImportedClaudeSession{}, err
		}
		if harness == core.HarnessKindGrok {
			// The projection dates untimed dialogue by the files' times, so
			// the capture keeps the source's.
			if err := capturedGrok.keepModifiedTime(path, request.HarnessHome, artifact.RelativePath); err != nil {
				return ImportedClaudeSession{}, err
			}
		}
		if selected {
			metadata, err := os.Stat(NativeSourceFile(harness, sourcePath))
			if err != nil {
				return ImportedClaudeSession{}, importIOError(err)
			}
			if err := os.Chtimes(path, time.Time{}, metadata.ModTime()); err != nil {
				return ImportedClaudeSession{}, importIOError(err)
			}
			captured := path
			capturedSource = &captured
		}
		artifact.Data = core.NativeArtifactDataFile(path)
	}
	if harness == core.HarnessKindGrok {
		directory, err := capturedGrok.finish(sourcePath)
		if err != nil {
			return ImportedClaudeSession{}, err
		}
		capturedSource = &directory
	}
	transcriptForImport := request.Transcript
	if harness == core.HarnessKindMuse || harness == core.HarnessKindMuseNative || harness == core.HarnessKindOpenCode || harness == core.HarnessKindDsh || harness == core.HarnessKindGrok {
		if control != nil {
			if err := control.checkCancelled(); err != nil {
				return ImportedClaudeSession{}, err
			}
		}
		if capturedSource == nil {
			return ImportedClaudeSession{}, fmt.Errorf("selected %s session is missing from the capture", harness.DisplayName())
		}
		capturedPath := *capturedSource
		var current ClaudeTranscript
		var err error
		switch harness {
		case core.HarnessKindMuse, core.HarnessKindMuseNative:
			if current, err = readMuseTranscript(capturedPath, sourcePath); err != nil {
				return ImportedClaudeSession{}, fmt.Errorf("validate captured Muse session: %w", err)
			}
		case core.HarnessKindOpenCode:
			if !utf8.ValidString(capturedPath) {
				return ImportedClaudeSession{}, errors.New("captured OpenCode database path is not UTF-8")
			}
			key := capturedPath + "\x1f" + nativeSessionID
			if current, err = readProjection(harness, key, capturedPath); err != nil {
				return ImportedClaudeSession{}, fmt.Errorf("validate captured OpenCode session: %w", err)
			}
		case core.HarnessKindDsh:
			if current, err = readProjection(harness, capturedPath, capturedPath); err != nil {
				return ImportedClaudeSession{}, fmt.Errorf("validate captured DSH session: %w", err)
			}
		case core.HarnessKindGrok:
			if current, err = ReadGrokTranscript(capturedPath); err != nil {
				return ImportedClaudeSession{}, fmt.Errorf("validate captured Grok Build session: %w", err)
			}
		default:
			panic("harness has no captured transcript validation")
		}
		if err := verifyCapturedTranscript(&current, request.Transcript); err != nil {
			return ImportedClaudeSession{}, err
		}
		if harness.IsMuse() {
			recollected, err := checkpoint.CollectImportNativeArtifacts(harness, request.HarnessHome, nativeSessionID, sourcePath)
			if err != nil {
				return ImportedClaudeSession{}, err
			}
			unchanged, err := nativeImportArtifactsMatch(nativeArtifacts, recollected)
			if err != nil {
				return ImportedClaudeSession{}, err
			}
			if !unchanged {
				return ImportedClaudeSession{}, errors.New("native session changed while being imported; stop its harness and retry")
			}
		}
		transcriptForImport = &current
	}
	targets, err := SessionEditTargetsFor(transcriptForImport, request.HarnessHome)
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	checkouts, err := repositoryCheckouts(&bundle, &targets)
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	rawDirectory, rawTargetID, raw := rawProjectImport(config, &checkouts, &targets)
	recordedRoot := ImportProjectRoot(transcriptForImport, &targets)
	var remap *importProjectRemap
	if destination := request.DaemonProjectRoot; destination != nil && importComparePaths(*destination, recordedRoot) != 0 {
		created, err := newImportProjectRemap(recordedRoot, *destination, checkouts.imported(&targets))
		if err != nil {
			return ImportedClaudeSession{}, err
		}
		remap = &created
	}
	repositories, unverifiedSources, err := collectLocalRepositories(&bundle, checkouts.byRepository, !raw, control, request.NetworkGit)
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	sessionID, err := core.NewSessionID()
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	canonicalSession, err := transcript.CanonicalSessionFromMaterializedOwned(transcriptForImport.materialize(sessionID))
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	eventFrontier := canonicalSession.EventFrontier
	createdAt := timestamp()
	profileID, err := importProfileID(config, request.ProfileID, harness, request.HarnessHome)
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	targetID := defaultImportTargetID(config)
	project, err := Snapshot(&bundle, core.CancellableProcessExecutorWithTimeout(15*time.Second), !raw)
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	var remappedBundle *core.ProjectBundle
	if remap != nil {
		if err := remap.apply(&project, checkouts.byRepository, repositories); err != nil {
			return ImportedClaudeSession{}, err
		}
		remapped := project.Bundle
		remappedBundle = &remapped
	}
	recordedBundleID := bundleID
	if remappedBundle != nil {
		recordedBundleID = "import-" + sessionID
	}
	archivePath := filepath.Join(request.ArchiveDirectory, sessionID+".hel.zip")
	if control != nil {
		if err := control.Report(ImportArchiveProgressWritingArchive{}); err != nil {
			return ImportedClaudeSession{}, err
		}
	}
	verified, err := checkpoint.WriteArchiveAtomic(archivePath, &checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              sessionID,
			Title:           title,
			HarnessKind:     harness,
			ProfileID:       profileID,
			NativeSessionID: nativeSessionID,
			CreatedAt:       createdAt,
			CheckpointedAt:  createdAt,
			HelVersion:      core.PackageVersion,
			RelayVersion:    core.PackageVersion,
			AdapterVersion:  "acp-v1",
		},
		Target: core.TargetManifest{
			TemplateID: targetID,
			TargetKind: "import",
			Details:    map[string]string{"source": harness.ID() + "-import"},
		},
		Bundle: core.BundleManifest{
			ID:                recordedBundleID,
			PrimaryRepository: bundle.PrimaryRepo,
		},
		CanonicalSession: canonicalSession,
		NativeArtifacts:  nativeArtifacts,
		Repositories:     repositories,
	})
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	if control != nil {
		if err := control.checkCancelled(); err != nil {
			_ = os.Remove(archivePath)
			return ImportedClaudeSession{}, err
		}
	}
	checkpointMetadata := core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        verified.ArchiveSha256,
		CreatedAt:     createdAt,
		EventFrontier: eventFrontier,
	}
	containerWorkspace, err := core.NewContainerWorkspace(sessionID)
	if err != nil {
		return ImportedClaudeSession{}, err
	}
	var projectDirectory *string
	var targetRuntime *core.TargetRuntimeSettings
	recordedTargetID := targetID
	if raw {
		directory := rawDirectory
		if request.DaemonProjectRoot != nil {
			directory = *request.DaemonProjectRoot
		}
		projectDirectory = &directory
		recordedTargetID = rawTargetID
		// A raw project session stays in its checkout on the daemon's
		// machine, so it records that local bare target's access settings,
		// as a session registered now does: Resume then knows the host
		// (for one, whether it runs Windows) without waiting for the
		// daemon's next start to backfill them. A bundle session's target
		// is only a default for its first resume, not where it ran, so it
		// records none.
		settings := core.TargetRuntimeSettingsFromTemplateWithGuardian(config.Targets[rawTargetID], config.Guardian)
		targetRuntime = &settings
	}
	recordedNativeSessionID := nativeSessionID
	state.Sessions.Insert(sessionID, core.SessionRecord{
		PublishedMirrorAtMs:  nil,
		OracleChoice:         nil,
		NotificationsIgnored: false,
		Project:              &project,
		TargetRuntime:        targetRuntime,
		LaunchBase:           nil,
		LaunchBranch:         nil,
		Checkout:             nil,
		Publication:          nil,
		BuildCache:           nil,
		Subagents:            nil,
		// An imported history is a new session: when it is resumed into a
		// container it gets its own workspace, like any session created now.
		ContainerWorkspace:        &containerWorkspace,
		CreateManagedWorktree:     nil,
		WorkspaceID:               core.DefaultWorkspaceID,
		Archived:                  false,
		ID:                        sessionID,
		Title:                     title,
		HarnessKind:               harness,
		LastProfile:               profileID,
		BundleID:                  recordedBundleID,
		ProjectDirectory:          projectDirectory,
		ManagedWorktree:           nil,
		Review:                    nil,
		NoProjectMemory:           false,
		NoGithubEvents:            false,
		NoGithubCredentials:       !config.Github.SessionCredentials,
		TargetTemplateID:          recordedTargetID,
		ResourceAllocation:        nil,
		AdditionalMounts:          []core.AdditionalMount{},
		State:                     core.SessionStateStopped,
		Target:                    nil,
		NativeSessionID:           &recordedNativeSessionID,
		ACPSessionTitle:           nil,
		SessionTitleOverride:      sessionTitleOverride,
		CreatedAt:                 createdAt,
		UpdatedAt:                 createdAt,
		ViewedThroughEventOrdinal: 0,
		DraftInput:                "",
		LastError:                 nil,
		DismissedFailure:          nil,
		FailureGeneration:         0,
		LastCheckpointError:       nil,
		Checkpoint:                &checkpointMetadata,
	})
	return ImportedClaudeSession{
		UnverifiedSources: unverifiedSources,
		SessionID:         sessionID,
		NativeSessionID:   nativeSessionID,
		SourceJSONL:       sourcePath,
		SourceCwd:         transcriptForImport.Cwd,
		BundleID:          recordedBundleID,
		ArchivePath:       archivePath,
		RemappedBundle:    remappedBundle,
	}, nil
}

// copyNativeArtifact copies one native artifact's bytes into path, checking
// for cancellation before every read.
func copyNativeArtifact(artifact *core.NativeArtifact, path string, control *ImportControl) error {
	reader, err := artifact.Reader()
	if err != nil {
		return err
	}
	defer reader.Close()
	target, err := os.Create(path)
	if err != nil {
		return importIOError(err)
	}
	if _, err := io.Copy(target, &cancellableRead{inner: reader, control: control}); err != nil {
		target.Close() //nolint:errcheck // already failing; the earlier error is reported
		return importIOError(err)
	}
	if err := target.Close(); err != nil {
		return importIOError(err)
	}
	return nil
}

// optionalInt64Equal is Rust's `Option<i64> == Option<i64>`.
func optionalInt64Equal(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func defaultImportTargetID(config *core.Config) string {
	if _, ok := config.Targets["podman"]; ok {
		return "podman"
	}
	ids := slices.Sorted(maps.Keys(config.Targets))
	for _, id := range ids {
		switch config.Targets[id].(type) {
		case core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker,
			core.TargetTemplateSshPodman, core.TargetTemplateSshDocker:
			return id
		default:
		}
	}
	if len(ids) > 0 {
		return ids[0]
	}
	return "import"
}

// rawImportTargetID is the target that hosts raw project sessions on this
// machine.
func rawImportTargetID(config *core.Config) (string, bool) {
	localBare := func(template core.TargetTemplate) bool {
		_, ok := template.(core.TargetTemplateLocalBare)
		return ok
	}
	if template, ok := config.Targets["localhost"]; ok && localBare(template) {
		return "localhost", true
	}
	for _, id := range slices.Sorted(maps.Keys(config.Targets)) {
		if localBare(config.Targets[id]) {
			return id, true
		}
	}
	return "", false
}

// RawProjectImport is the project directory and target of a raw project
// import into bundle, ok false when the session is imported as a bundle
// session.
func RawProjectImport(config *core.Config, bundle *core.ProjectBundle, targets *SessionEditTargets) (directory string, targetID string, ok bool, err error) {
	checkouts, err := repositoryCheckouts(bundle, targets)
	if err != nil {
		return "", "", false, err
	}
	directory, targetID, ok = rawProjectImport(config, &checkouts, targets)
	return directory, targetID, ok, nil
}

// rawProjectImport is RawProjectImport for checkouts already decided.
//
// A session that only worked in one repository can keep working in its
// checkout, so import it as a raw project session instead of a bundle
// session. Several checkouts of that repository are still one repository:
// the import reads one of them, the one the conversation ran in, and leaves
// the others out (see repositoryCheckouts).
func rawProjectImport(config *core.Config, checkouts *importCheckouts, targets *SessionEditTargets) (directory string, targetID string, ok bool) {
	imported := checkouts.imported(targets)
	if len(imported) != 1 {
		return "", "", false
	}
	targetID, ok = rawImportTargetID(config)
	if !ok {
		return "", "", false
	}
	return imported[0], targetID, true
}

// importCheckouts is the checkout each bundle repository is imported from,
// and the edited checkouts the import leaves out. A bundle has one entry per
// repository and an archive one snapshot per entry, so when the conversation
// changed several checkouts of one repository, only one of them is imported.
type importCheckouts struct {
	// byRepository is the imported checkout by repository ID.
	byRepository map[string]string
	// leftOut pairs each edited checkout the import leaves out with the
	// checkout of the same repository it imports instead, in GitRoots order.
	leftOut [][2]string
}

// imported is the edited checkouts the import reads, in GitRoots order.
func (c *importCheckouts) imported(targets *SessionEditTargets) []string {
	return slices.DeleteFunc(slices.Clone(targets.GitRoots), func(root string) bool {
		return slices.ContainsFunc(c.leftOut, func(pair [2]string) bool { return pair[0] == root })
	})
}

// repositoryCheckouts decides which detected checkout each bundle repository
// is imported from, by repository ID, and so which detected checkouts are
// left out. Every caller that needs either answer asks it.
//
// A repository is recognized by its identity, not its path: a bundle names
// the main working tree of a linked worktree, and can name another clone.
// When the conversation used several checkouts of one repository, the one it
// ran in is imported, or else the one the bundle names.
func repositoryCheckouts(bundle *core.ProjectBundle, targets *SessionEditTargets) (importCheckouts, error) {
	detected := map[string]core.RepositoryIdentity{}
	for _, root := range targets.GitRoots {
		identity, err := rootIdentity(root)
		if err != nil {
			return importCheckouts{}, err
		}
		detected[root] = identity
	}
	checkouts := importCheckouts{byRepository: map[string]string{}, leftOut: [][2]string{}}
	importedByIdentity := map[core.RepositoryIdentity]string{}
	for index := range bundle.Repositories {
		repository := &bundle.Repositories[index]
		identity, err := ConfiguredRepositoryIdentity(repository)
		if err != nil {
			return importCheckouts{}, err
		}
		if identity == nil {
			return importCheckouts{}, fmt.Errorf("repository %s has no usable source", core.RustDebugString(repository.ID))
		}
		candidates := []string{targets.CwdRoot}
		if repository.Local != nil {
			candidates = append(candidates, importCanonicalizeOr(*repository.Local))
		}
		candidates = append(candidates, targets.GitRoots...)
		chosen := slices.IndexFunc(candidates, func(root string) bool { return detected[root] == identity })
		if chosen < 0 {
			return importCheckouts{}, fmt.Errorf("repository %s was not detected in the native session", core.RustDebugString(repository.ID))
		}
		checkouts.byRepository[repository.ID] = candidates[chosen]
		importedByIdentity[identity] = candidates[chosen]
	}
	for _, root := range targets.GitRoots {
		if imported, ok := importedByIdentity[detected[root]]; ok && imported != root {
			checkouts.leftOut = append(checkouts.leftOut, [2]string{root, imported})
		}
	}
	return checkouts, nil
}

// collectLocalRepositories snapshots each bundle repository from its checkout.
func collectLocalRepositories(
	bundle *core.ProjectBundle,
	checkouts map[string]string,
	isolated bool,
	control *ImportControl,
	network core.CommandExecutor,
) ([]checkpoint.RepositorySnapshot, []UnverifiedImportSource, error) {
	if network == nil {
		network = core.ProcessExecutor{}
		if control != nil {
			network = core.NewCancellableProcessExecutor(control.Cancelled)
		}
	}
	git := checkpoint.SystemGit{}
	repositoryCount := len(bundle.Repositories)
	untrackedFiles := checkpoint.UntrackedFilesInclude
	if control != nil && !control.IncludeUntracked {
		untrackedFiles = checkpoint.UntrackedFilesExclude
	}
	// Rust's indexed parallel iteration keeps repository and manifest order
	// identical to the configured bundle; so does collecting by index here.
	snapshots := make([]checkpoint.RepositorySnapshot, repositoryCount)
	unverifiedSources := make([]UnverifiedImportSource, repositoryCount)
	failures := make([]error, repositoryCount)
	var group sync.WaitGroup
	for index := range bundle.Repositories {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			repository := &bundle.Repositories[index]
			snapshot, err := collectLocalRepository(git, repository, checkouts[repository.ID], index, repositoryCount, isolated, untrackedFiles, control, network, &unverifiedSources[index])
			snapshots[index], failures[index] = snapshot, err
		}(index)
	}
	group.Wait()
	for _, err := range failures {
		if err != nil {
			return nil, nil, err
		}
	}
	return snapshots, slices.DeleteFunc(unverifiedSources, func(source UnverifiedImportSource) bool { return source.RepositoryID == "" }), nil
}

// collectLocalRepository snapshots one bundle repository from its detected
// checkout at path.
func collectLocalRepository(
	git checkpoint.SystemGit,
	repository *core.ProjectRepository,
	path string,
	index int,
	total int,
	isolated bool,
	untrackedFiles checkpoint.UntrackedFiles,
	control *ImportControl,
	network core.CommandExecutor,
	unverifiedSource *UnverifiedImportSource,
) (checkpoint.RepositorySnapshot, error) {
	if control != nil {
		if err := control.Report(ImportArchiveProgressRepository{Current: index + 1, Total: total, ID: repository.ID}); err != nil {
			return checkpoint.RepositorySnapshot{}, err
		}
	}
	if !importIsDir(path) {
		return checkpoint.RepositorySnapshot{}, fmt.Errorf("local repository %s is missing at %s",
			core.RustDebugString(repository.ID), path)
	}
	var source *core.NetworkGitSource
	if isolated {
		resolved, err := core.ResolveRepository(repository, core.ProcessExecutor{})
		if err != nil {
			return checkpoint.RepositorySnapshot{}, fmt.Errorf("resolve network source for %s: %w",
				core.RustDebugString(repository.ID), err)
		}
		source = &resolved
	}
	// Isolated imports restore the native session's committed work on top
	// of the source's available network baseline. Raw imports continue to
	// use the live local checkout, including repositories without any remote.
	var history checkpoint.GitHistoryMode = checkpoint.GitHistoryModeNoBundle{}
	var originOverride string
	if source != nil {
		local, unverifiable, err := importDeltaBase(path, source.FetchURL)
		if err != nil {
			return checkpoint.RepositorySnapshot{}, err
		}
		base, err := liveImportBase(path, source.FetchURL, local, network)
		if errors.Is(err, errImportSourceUnavailable) && unverifiable != nil {
			return checkpoint.RepositorySnapshot{}, unverifiable
		}
		if errors.Is(err, errImportSourceUnavailable) {
			base = local
			*unverifiedSource = UnverifiedImportSource{RepositoryID: repository.ID, Source: core.DisplayURL(source.FetchURL)}
		} else if err != nil {
			return checkpoint.RepositorySnapshot{}, err
		}
		history = checkpoint.GitHistoryModeDeltaFrom(base)
		originOverride = source.FetchURL
	} else {
		originOverride = strings.ToValidUTF8(path, "�")
	}
	snapshot, err := checkpoint.CollectGitSnapshotWithProgress(
		git,
		path,
		&checkpoint.GitCollectionSpec{
			ID:                  repository.ID,
			RelativeDestination: repository.Destination,
			History:             history,
			OriginOverride:      &originOverride,
		},
		untrackedFiles,
		func(progress checkpoint.GitSnapshotProgress) error {
			if control == nil {
				return nil
			}
			switch progress := progress.(type) {
			case checkpoint.GitSnapshotProgressUntrackedFile:
				return control.Report(ImportArchiveProgressUntrackedFile{
					RepositoryID: repository.ID,
					Current:      progress.Current,
					Total:        progress.Total,
					Path:         progress.Path,
				})
			}
			return nil
		},
	)
	if err != nil {
		return checkpoint.RepositorySnapshot{}, fmt.Errorf("collect local repository %s: %w",
			core.RustDebugString(repository.ID), err)
	}
	if source != nil {
		snapshot.Metadata.PushURLs = source.PushURLs
		snapshot.Metadata.RemoteWorkspace = true
	} else {
		snapshot.Metadata.PushURLs = []string{}
	}
	return snapshot, nil
}

func defaultProfile(config *core.Config, harness core.HarnessKind, home string) string {
	source := importCanonicalizeOr(home)
	for id, profile := range config.EnabledProfiles() {
		if profile.Kind == harness && importComparePaths(importCanonicalizeOr(profile.Home), source) == 0 {
			return id
		}
	}
	for id, profile := range config.EnabledProfiles() {
		if profile.Kind == harness {
			return id
		}
	}
	return harness.ID() + "-import"
}

// importProfileID is the profile an import records; requested is nil when
// the user named none.
func importProfileID(config *core.Config, requested *string, harness core.HarnessKind, home string) (string, error) {
	if requested == nil {
		return defaultProfile(config, harness, home), nil
	}
	profile, err := config.NamedProfile(*requested)
	if err != nil {
		return "", err
	}
	if profile.Kind != harness {
		return "", fmt.Errorf("import profile %s does not use %s",
			core.RustDebugString(*requested), importHarnessDebug(harness))
	}
	return *requested, nil
}

// importDeltaBase is the upstream revision an imported repository deltas
// from: the branch's upstream or the remote's HEAD when the source's remotes
// own them and capture can delta from them, and otherwise the nearest commit
// that the remote-tracking refs of the source's remotes have. When only an
// upstream or remote HEAD that the fetch refspecs do not show to be the
// source's, or that shares no history with HEAD, is left, it is returned
// with unverifiable, the reason it may only serve as a hint that the live
// source checks. When the remote-tracking refs give no base at all, base is
// empty and unverifiable says why: the live source can still find one from
// HEAD, but offline the import cannot tell which ancestry a newly
// provisioned clone has, and Hel never bundles full history.
func importDeltaBase(path string, fetchURL string) (base string, unverifiable error, err error) {
	listed, err := gitOutput(path, nil, "remote")
	if err != nil {
		return "", nil, err
	}
	remotes, err := core.ParseRemoteNames(listed)
	if err != nil {
		return "", nil, err
	}
	var matching []string
	for _, remote := range remotes {
		url, ok, err := gitOptionalText(path, "remote", "get-url", remote)
		if err != nil {
			return "", nil, err
		}
		if !ok {
			continue
		}
		// `url` comes from `git remote get-url`, where `owner/repo` is a
		// relative path; `fetchURL` is a resolved source.
		sameSource := url == fetchURL
		if !sameSource {
			if identity := core.ProjectSourceIdentityGitRemote(url, core.ShorthandRejected); identity != nil {
				fetched := core.ProjectSourceIdentityGitRemote(fetchURL, core.ShorthandAllowed)
				sameSource = fetched != nil && *identity == *fetched
			}
		}
		if sameSource {
			matching = append(matching, remote)
		}
	}
	if len(matching) == 0 {
		return "", nil, fmt.Errorf("repository %s has no remote that fetches its selected network source; add one and fetch it first", path)
	}
	// A ref is a selected remote's by the fetch refspecs that write it, not
	// by its path: a refspec can write anywhere under refs/remotes/.
	filter, err := checkpoint.ReadTrackingRefFilter(checkpoint.SystemGit{}, path, matching)
	if err != nil {
		return "", nil, err
	}
	upstream, hasUpstream, err := gitOptionalRef(path, "rev-parse", "--symbolic-full-name", "--verify", "--quiet", "@{upstream}")
	if err != nil {
		return "", nil, err
	}
	_, hasHead, err := gitOptionalText(path, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		return "", nil, err
	}
	// Each remote's upstream or HEAD, looked up by name as before #2700, is
	// the base when the source's remotes own the ref it names and capture
	// can delta from it. A symbolic HEAD is checked by the ref it names.
	var hint, hintRef string
	// hintUnrelated tells that the hint's remotes own it, but it shares no
	// history with HEAD; otherwise they do not own it.
	hintUnrelated := false
	// tryRef is ref's commit when it is such a base, and keeps the first
	// other resolvable ref as the hint.
	tryRef := func(ref string) (string, bool, error) {
		commit, ok, err := gitOptionalText(path, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
		if err != nil || !ok {
			return "", false, err
		}
		owned, unrelated := filter.Owns(ref), false
		if owned && hasHead {
			// A branch with no commit deltas from the base itself.
			merged, err := checkpoint.MergeBase(checkpoint.SystemGit{}, path, commit)
			if err != nil {
				return "", false, err
			}
			unrelated = merged == nil
		}
		if owned && !unrelated {
			return commit, true, nil
		}
		if hint == "" {
			hint, hintRef, hintUnrelated = commit, ref, unrelated
		}
		return "", false, nil
	}
	for _, remote := range matching {
		prefix := "refs/remotes/" + remote + "/"
		// The remote's HEAD is also tried when another remote owns the
		// upstream.
		triedUpstream := hasUpstream && strings.HasPrefix(upstream, prefix)
		if triedUpstream {
			commit, owned, err := tryRef(upstream)
			if err != nil || owned {
				return commit, nil, err
			}
		}
		ref := prefix + "HEAD"
		target, symbolic, err := gitOptionalRef(path, "symbolic-ref", "--quiet", ref)
		if err != nil {
			return "", nil, err
		}
		if symbolic {
			ref = target
		}
		if triedUpstream && ref == upstream {
			continue
		}
		commit, owned, err := tryRef(ref)
		if err != nil || owned {
			return commit, nil, err
		}
	}
	base, ok, refusal, err := nearestRemoteTrackingBase(path, filter)
	if err != nil || ok {
		return base, nil, err
	}
	// Imports took such a ref before. The live source still shows whether a
	// clone has its commit, or finds a base that it has.
	if hint != "" && hintUnrelated {
		return hint, fmt.Errorf("repository %s could not reach its selected network source to check %s, which shares no history with HEAD; import it again when the source can be reached, or fetch a branch that shares history with HEAD first", path, hintRef), nil
	}
	if hint != "" {
		return hint, fmt.Errorf("repository %s could not reach its selected network source to check %s, which the fetch refspecs of its remotes do not show to come from that source; import it again when the source can be reached, or fetch it first with a refspec that maps its branches, such as +refs/heads/*:refs/remotes/%s/*", path, hintRef, matching[0]), nil
	}
	if refusal == nil {
		// Refs fetched by a shorthand or HEAD refspec do not show the remote's
		// branches (#2726), so a fetch with the same refspec would not help.
		refusal = fmt.Errorf("repository %s has no remote-tracking refs to import against for its selected network source; fetch it first with a refspec that maps its branches, such as +refs/heads/*:refs/remotes/%s/*", path, matching[0])
	}
	// A branch with no commit has no history that the live source could
	// show a clone to share, so only a local ref can give its base.
	if !hasHead {
		return "", nil, refusal
	}
	return "", refusal, nil
}

// nearestRemoteTrackingBase is the commit on HEAD's history that the
// remote-tracking refs filter finds usable have and that leaves the fewest
// commits to bundle. A branch with no commit has no history to share, so it
// takes the newest ref. False when there is no such ref, and then refusal
// says why when there is a reason to give: several mappings write the refs,
// or HEAD shares no history with them. err is a failure of Git alone.
func nearestRemoteTrackingBase(path string, filter checkpoint.TrackingRefFilter) (base string, found bool, refusal error, err error) {
	// The type and name of the ref's object, those of the object a tag
	// points at, which are empty for any other object, and the ref's name
	// last. A ref name holds no ASCII space but can hold any other
	// whitespace and need not be UTF-8, so the output is split on spaces
	// alone and never trimmed.
	listed, err := gitOutput(path, nil, "for-each-ref", "--sort=refname", "--sort=-committerdate",
		"--format=%(if)%(symref)%(then)%(else)%(objecttype) %(objectname) %(*objecttype) %(*objectname) %(refname)%(end)",
		"refs/remotes/")
	if err != nil {
		return "", false, nil, err
	}
	var exclusions []byte
	newest := ""
	contested := false
	for _, line := range importLines(listed) {
		fields := strings.SplitN(line, " ", 5)
		if len(fields) != 5 {
			continue
		}
		usable, overlapping := filter.Classify(fields[4])
		contested = contested || overlapping
		if !usable {
			continue
		}
		var commit string
		switch {
		case fields[0] == "commit":
			commit = fields[1]
		case fields[0] == "tag" && fields[2] == "commit":
			commit = fields[3]
		default:
			continue
		}
		if newest == "" {
			newest = commit
		}
		exclusions = append(exclusions, "^"+commit+"\n"...)
	}
	if newest == "" && contested {
		return "", false, fmt.Errorf("repository %s cannot tell which remote-tracking refs come from its selected network source, because its fetch refspecs write branches or tags and other refs, such as pull requests, to the same refs; map them to separate refs under refs/remotes/ and fetch again", path), nil
	}
	if newest == "" {
		return "", false, nil, nil
	}
	head, hasHead, err := gitOptionalText(path, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || !hasHead {
		return newest, true, nil, err
	}
	base, found, err = nearestBoundary(path, head, exclusions)
	if err == nil && !found {
		return "", false, fmt.Errorf("repository %s shares no history with the remote-tracking refs of its selected network source", path), nil
	}
	return base, found, nil, err
}

func nearestBoundary(path, head string, exclusions []byte) (string, bool, error) {
	walk, err := gitText(path, exclusions, "rev-list", "--boundary", "--stdin", head)
	if err != nil {
		return "", false, err
	}
	var boundaries []string
	delta := false
	for _, line := range importLines(walk) {
		if boundary, ok := strings.CutPrefix(line, "-"); ok {
			boundaries = append(boundaries, boundary)
		} else {
			delta = true
		}
	}
	switch {
	case !delta:
		return head, true, nil
	case len(boundaries) == 0:
		return "", false, nil
	case len(boundaries) == 1:
		return boundaries[0], true, nil
	}
	// A merge of several remote branches has a boundary on each. Each is an
	// ancestor of HEAD, so the one that leaves the fewest commits outside it
	// is found by walking only those commits.
	best, fewest := "", -1
	for _, boundary := range boundaries {
		count, err := gitText(path, nil, "rev-list", "--count", head, "^"+boundary)
		if err != nil {
			return "", false, err
		}
		value, err := strconv.Atoi(count)
		if err != nil {
			return "", false, fmt.Errorf("count the commits of HEAD beyond %s: %w", boundary, err)
		}
		if fewest < 0 || value < fewest {
			best, fewest = boundary, value
		}
	}
	return best, true, nil
}

// runGit runs `git <arguments>` in cwd with input on its standard input.
func runGit(cwd string, input []byte, arguments ...string) (core.ProcessOutput, error) {
	command := exec.Command("git", append([]string{"-C", cwd}, arguments...)...)
	// Import ancestry checks must only use objects already available, even
	// when the scratch repository has a promisor pack.
	if len(arguments) > 0 && (arguments[0] == "cat-file" || arguments[0] == "rev-list") {
		command.Env = append(command.Environ(), "GIT_NO_LAZY_FETCH=1")
	}
	output, err := core.RunWithInput(command, input)
	if err != nil {
		return output, fmt.Errorf("start git in %s: %w", cwd, err)
	}
	return output, nil
}

// gitText runs `git <arguments>` in cwd with input on its standard input and
// returns its trimmed output; an error when Git fails.
func gitText(cwd string, input []byte, arguments ...string) (string, error) {
	output, err := gitOutput(cwd, input, arguments...)
	if err != nil {
		return "", err
	}
	if !utf8.ValidString(output) {
		return "", errors.New("decode Git output: invalid utf-8 sequence")
	}
	return strings.TrimSpace(output), nil
}

// gitOutput runs `git <arguments>` in cwd with input on its standard input
// and returns its output as it is; an error when Git fails.
func gitOutput(cwd string, input []byte, arguments ...string) (string, error) {
	output, err := runGit(cwd, input, arguments...)
	if err != nil {
		return "", err
	}
	if !output.Status.Success() {
		return "", fmt.Errorf("git %s in %s failed: %s", strings.Join(arguments, " "), cwd, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return string(output.Stdout), nil
}

// gitOptionalText runs `git <arguments>` in cwd and returns its trimmed
// output; false when Git fails or prints nothing.
func gitOptionalText(cwd string, arguments ...string) (string, bool, error) {
	output, err := runGit(cwd, nil, arguments...)
	if err != nil {
		return "", false, err
	}
	if !output.Status.Success() {
		return "", false, nil
	}
	if !utf8.Valid(output.Stdout) {
		return "", false, errors.New("decode Git output: invalid utf-8 sequence")
	}
	text := strings.TrimSpace(string(output.Stdout))
	if text == "" {
		return "", false, nil
	}
	return text, true, nil
}

// gitOptionalRef is the ref name `git <arguments>` prints, whole: a ref name
// can end in whitespace other than an ASCII space, but holds no control
// character. False when Git fails or prints nothing.
func gitOptionalRef(cwd string, arguments ...string) (string, bool, error) {
	output, err := runGit(cwd, nil, arguments...)
	if err != nil {
		return "", false, err
	}
	name := strings.TrimRight(string(output.Stdout), "\r\n")
	return name, output.Status.Success() && name != "", nil
}

// timestamp is now in RFC 3339 with whole seconds and a `Z` offset.
func timestamp() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}

// PersistImportedSessionLocally saves an imported session and its
// materialized transcript, read back from its verified archive.
func PersistImportedSessionLocally(session *core.SessionRecord) error {
	if session.Checkpoint == nil {
		return errors.New("imported session has no checkpoint")
	}
	verified, err := checkpoint.VerifyArchiveStreaming(session.Checkpoint.ArchivePath)
	if err != nil {
		return err
	}
	materialized, err := transcript.MaterializedSessionFromCanonical(session.ID, &verified.CanonicalSession)
	if err != nil {
		return err
	}
	return store.SaveImportedSession(session, &materialized)
}

// ImportProjectRoot is the recorded project root used by both the path
// prompt and archive relocation.
//
// Git reports the roots as physical paths, while the transcript keeps the
// working directory as the harness saw it, which can run through a symlink
// (macOS keeps /var and /tmp behind /private). Both are compared, and the
// root is returned, as physical paths.
func ImportProjectRoot(transcript *ClaudeTranscript, targets *SessionEditTargets) string {
	cwd := canonicalizeExistingAncestor(transcript.Cwd)
	for _, root := range targets.GitRoots {
		if importPathStartsWith(cwd, root) {
			return root
		}
	}
	return cwd
}

// importProjectRemap relocates operational project metadata together;
// native history retains its provenance.
type importProjectRemap struct {
	recorded string
	// recordedPhysical is recorded as a physical path. Every containment
	// test is made there: the paths being moved come spelled as configured,
	// as Git reported them or as the harness recorded them, and one spelling
	// may run through a symlink another resolved (macOS keeps /var and /tmp
	// behind /private).
	recordedPhysical string
	destination      string
}

// newImportProjectRemap is Rust's `ImportProjectRemap::new`.
func newImportProjectRemap(recorded string, destination string, roots []string) (importProjectRemap, error) {
	if !core.IsAbsoluteOnHostOrTarget(destination) {
		return importProjectRemap{}, errors.New("Enter an absolute project root on the daemon host, or keep the recorded root.")
	}
	remap := importProjectRemap{
		recorded:         recorded,
		recordedPhysical: canonicalizeExistingAncestor(recorded),
		destination:      destination,
	}
	outside := []string{}
	for _, root := range roots {
		if _, ok := remap.within(root); !ok {
			outside = append(outside, root)
		}
	}
	if len(outside) > 0 {
		return importProjectRemap{}, fmt.Errorf("cannot relocate repositories outside recorded project root %s: %s. Import one repository at a time, or record the session from their common parent and import again with --path pointing to that parent's daemon-host counterpart.",
			recorded, strings.Join(outside, ", "))
	}
	return remap, nil
}

// within is path relative to the recorded root; false when it lies outside
// it or is not a filesystem path (a remote URL).
func (r *importProjectRemap) within(path string) (string, bool) {
	if !filepath.IsAbs(path) {
		return "", false
	}
	return importPathStripPrefix(canonicalizeExistingAncestor(path), r.recordedPhysical)
}

// remap is path moved under the destination; false when it lies outside the
// recorded root.
func (r *importProjectRemap) remap(path string) (string, bool) {
	relative, ok := r.within(path)
	if !ok {
		return "", false
	}
	if relative == "" {
		return r.destination, true
	}
	// Daemon project paths obey the POSIX session-target contract.
	return core.Join(r.destination, relative), true
}

// apply moves the project and its snapshots to the destination. A local
// repository moves there from the checkout it was imported from, which the
// bundle need not name.
func (r *importProjectRemap) apply(project *core.ProjectBundleSnapshot, checkouts map[string]string, repositories []checkpoint.RepositorySnapshot) error {
	remapURL := func(url *string) {
		if path, ok := r.remap(*url); ok {
			*url = strings.ToValidUTF8(path, "�")
		}
	}
	for index := range project.Bundle.Repositories {
		repository := &project.Bundle.Repositories[index]
		if repository.Local == nil {
			continue
		}
		mapped, ok := r.remap(checkouts[repository.ID])
		if !ok {
			return fmt.Errorf("repository %s at %s is outside recorded project root %s; import one repository at a time",
				repository.ID, checkouts[repository.ID], r.recorded)
		}
		repository.Local = &mapped
		if _, local := project.Identities[repository.ID].(core.RepositoryIdentityLocal); local {
			project.Identities[repository.ID] = core.RepositoryIdentityLocal{Root: mapped}
		}
	}
	for id, source := range project.NetworkSources {
		remapURL(&source.FetchURL)
		pushURLs := append([]string(nil), source.PushURLs...)
		for index := range pushURLs {
			remapURL(&pushURLs[index])
		}
		source.PushURLs = pushURLs
		project.NetworkSources[id] = source
	}
	for index := range repositories {
		metadata := &repositories[index].Metadata
		remapURL(&metadata.Origin)
		for urlIndex := range metadata.PushURLs {
			remapURL(&metadata.PushURLs[urlIndex])
		}
	}
	return nil
}

// grokCapture places a Grok Build session's artifacts in the import's private
// snapshot. Every artifact of one session sits in one directory, at the same
// depth below the harness home (`agent-host/sessions/<id>` or
// `sessions/<encoded-cwd>/<id>`), so the snapshot can be projected like the
// source.
type grokCapture struct {
	// relative is the session directory below the harness home, slash
	// separated; empty before the first artifact.
	relative string
	// directory is that directory inside the snapshot.
	directory string
}

// grokSessionDepth is the number of path components of a Grok Build session
// directory below the harness home.
const grokSessionDepth = 3

// grokArtifactSession extracts the slash-normalized session directory prefix
// (the first grokSessionDepth path components) from a host-relative artifact
// path, rejecting paths outside a session directory or with empty/dot segments.
func grokArtifactSession(artifact string, toSlash func(string) string) (string, bool) {
	components := strings.Split(toSlash(artifact), "/")
	if len(components) <= grokSessionDepth {
		return "", false
	}
	for _, c := range components {
		if c == "" || c == "." || c == ".." {
			return "", false
		}
	}
	return strings.Join(components[:grokSessionDepth], "/"), true
}

// place returns where an artifact is copied: the snapshot, then the artifact's
// path below the harness home. It refuses artifacts of more than one session.
func (c *grokCapture) place(snapshot string, artifact string) (string, error) {
	if !filepath.IsLocal(artifact) {
		return "", fmt.Errorf("Grok Build artifact %s is not inside a session directory", core.RustDebugString(artifact))
	}
	session, ok := grokArtifactSession(artifact, filepath.ToSlash)
	if !ok {
		return "", fmt.Errorf("Grok Build artifact %s is not inside a session directory", core.RustDebugString(artifact))
	}
	if c.relative == "" {
		c.relative = session
		c.directory = filepath.Join(snapshot, "grok", filepath.FromSlash(session))
	} else if c.relative != session {
		return "", fmt.Errorf("Grok Build capture holds two sessions: %s and %s", c.relative, session)
	}
	path := filepath.Join(snapshot, "grok", artifact)
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return "", importIOError(err)
	}
	return path, nil
}

// keepModifiedTime preserves the source file's modification time on files that
// can supply an untimed fallback clock (meta.json for Grok 2.0, and legacy
// files for Grok 1.0). Captured 2.0 SQLite backups do not supply projection
// timestamps, so the live database and WAL are not re-statted after backup.
func (c *grokCapture) keepModifiedTime(copy string, home string, artifact string) error {
	if strings.HasPrefix(c.relative, "agent-host/") && filepath.Base(copy) != grokAgentHostMeta {
		return nil
	}
	source, err := os.Stat(filepath.Join(home, artifact))
	if err != nil {
		return importIOError(err)
	}
	if err := os.Chtimes(copy, time.Time{}, source.ModTime()); err != nil {
		return importIOError(err)
	}
	return nil
}

// finish is the captured session directory. A 1.0 session with a long working
// directory keeps the real path in a `.cwd` file beside its sessions, outside
// the session's own artifacts; it is copied next to the capture only when the
// projection cannot already resolve an absolute cwd from `summary.json` or the
// percent-encoded directory name.
func (c *grokCapture) finish(sourcePath string) (string, error) {
	if c.directory == "" {
		return "", errors.New("selected Grok Build session is missing from the capture")
	}
	if !strings.HasPrefix(c.relative, "sessions/") {
		return c.directory, nil
	}
	if _, summaryCwd := grokListingMetadata(c.directory); summaryCwd != nil {
		return c.directory, nil
	}
	if decoded, ok := urlDecode(filepath.Base(filepath.Dir(c.directory))); ok && core.IsAbsoluteOnHostOrTarget(decoded) {
		return c.directory, nil
	}
	recorded, err := os.ReadFile(filepath.Join(filepath.Dir(sourcePath), ".cwd"))
	switch {
	case err == nil:
	case importIsNotFound(err):
		return c.directory, nil
	default:
		return "", importIOError(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(c.directory), ".cwd"), recorded, 0o600); err != nil {
		return "", importIOError(err)
	}
	return c.directory, nil
}

// verifyCapturedTranscript: the preview can precede confirmation by
// minutes. Reject changes that could invalidate its bundle, safety, or
// conversation.
func verifyCapturedTranscript(current *ClaudeTranscript, preview *ClaudeTranscript) error {
	if current.Cwd != preview.Cwd ||
		!slices.Equal(current.EditedPaths, preview.EditedPaths) ||
		!transcriptItemsEqual(current.items, preview.items) ||
		!optionalInt64Equal(current.lastActivityAtMs, preview.lastActivityAtMs) {
		return errors.New("native session changed after it was selected; select it again")
	}
	return nil
}

// nativeImportArtifactsMatch compares captured contents, independently of
// whether bodies live in memory or private snapshot files. Reader chunk
// boundaries need not agree.
func nativeImportArtifactsMatch(captured []core.NativeArtifact, current []core.NativeArtifact) (bool, error) {
	if len(captured) != len(current) {
		return false, nil
	}
	for index := range captured {
		if captured[index].RelativePath != current[index].RelativePath || captured[index].Mode != current[index].Mode {
			return false, nil
		}
		same, err := nativeArtifactContentsMatch(&captured[index], &current[index])
		if err != nil || !same {
			return false, err
		}
	}
	return true, nil
}

// nativeArtifactContentsMatch compares two artifacts' bytes as they stream.
func nativeArtifactContentsMatch(captured, current *core.NativeArtifact) (bool, error) {
	capturedReader, err := captured.Reader()
	if err != nil {
		return false, err
	}
	defer capturedReader.Close()
	currentReader, err := current.Reader()
	if err != nil {
		return false, err
	}
	defer currentReader.Close()
	left := bufio.NewReader(capturedReader)
	right := bufio.NewReader(currentReader)
	for {
		leftBuffer, leftErr := nativeFillBuffer(left)
		if leftErr != nil {
			return false, leftErr
		}
		rightBuffer, rightErr := nativeFillBuffer(right)
		if rightErr != nil {
			return false, rightErr
		}
		if len(leftBuffer) == 0 && len(rightBuffer) == 0 {
			return true, nil
		}
		size := min(len(leftBuffer), len(rightBuffer))
		if size == 0 || !bytes.Equal(leftBuffer[:size], rightBuffer[:size]) {
			return false, nil
		}
		if _, err := left.Discard(size); err != nil {
			return false, importIOError(err)
		}
		if _, err := right.Discard(size); err != nil {
			return false, importIOError(err)
		}
	}
}

// nativeFillBuffer is Rust's `BufRead::fill_buf`: the buffered bytes, read
// from the source when none are buffered, empty at the end.
func nativeFillBuffer(reader *bufio.Reader) ([]byte, error) {
	if reader.Buffered() == 0 {
		if _, err := reader.Peek(1); err != nil && !errors.Is(err, io.EOF) {
			return nil, importIOError(err)
		}
	}
	return reader.Peek(reader.Buffered())
}

// cancellableRead checks import cancellation before every read, so
// cancelling stops a copy of an arbitrarily large native file instead of
// waiting for it to finish. control is nil when the import cannot be
// cancelled.
type cancellableRead struct {
	inner   io.Reader
	control *ImportControl
}

func (r *cancellableRead) Read(buffer []byte) (int, error) {
	if r.control != nil {
		if err := r.control.checkCancelled(); err != nil {
			return 0, err
		}
	}
	return r.inner.Read(buffer)
}
