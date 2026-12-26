// Port of the parts of mj-cli/src/import.rs the dashboard uses: scanning
// harness homes for the resume dialog and importing one native session in
// the background with progress reporting and cancellation.

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// scanPublishInterval is how often a running scan publishes the profile it
// is building. Publishing after every file clones the whole growing list
// each time, which is quadratic in the session count; the dialog cannot show
// more than a few updates a second anyway.
const scanPublishInterval = 100 * time.Millisecond

// importReport is Rust's `impl Fn(usize, Option<usize>, &str, bool) + Sync`:
// one progress step, with the total when known, and whether it must be
// delivered rather than dropped when the consumer is busy.
type importReport func(step int, total *int, message string, force bool)

// importRegistering is where persistImportedSessionCancellable reports the
// upload and the registration: the task they belong to and its channel.
type importRegistering struct {
	taskID  uint64
	updates chan<- dashboardImportUpdate
}

// harnessConfigHome is where a harness keeps the sessions Mjolnir may read.
// Never modified.
func harnessConfigHome(harness core.HarnessKind) (string, error) {
	return mjimport.HarnessConfigHome(harness)
}

// daemonSharesThisMachine: placement is reported by its owner. The connector
// must also exclude SSH.
func daemonSharesThisMachine(ctx context.Context) (bool, error) {
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return false, err
	}
	defer daemon.Close()
	if connector := daemon.Connector(); connector != nil && connector.IsSSH() {
		return false, nil
	}
	identity, err := daemon.Identity(ctx)
	if err != nil {
		return false, err
	}
	return identity.Placement.Kind == client.DaemonPlacementKindHost, nil
}

// clientNativeHomes are the homes this machine reads native sessions from:
// the harness's own, and the profile's when the daemon shares this machine.
func clientNativeHomes(harness core.HarnessKind, configured *string, sharesMachine bool) ([]string, error) {
	home, err := harnessConfigHome(harness)
	if err != nil {
		return nil, err
	}
	homes := []string{home}
	if sharesMachine && configured != nil && !slices.Contains(homes, *configured) {
		homes = append(homes, *configured)
	}
	return homes, nil
}

// locateClientNativeSession finds the selected session in the newest of the
// homes that have one, and answers that home with it.
func locateClientNativeSession(harness core.HarnessKind, homes []string, selection mjimport.ClaudeSessionSelection) (string, mjimport.LocatedNativeSession, error) {
	type candidate struct {
		home    string
		located mjimport.LocatedNativeSession
	}
	var candidates []candidate
	var failures []string
	for _, home := range homes {
		located, err := mjimport.LocateNativeSession(harness, home, selection)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", home, err))
			continue
		}
		candidates = append(candidates, candidate{home: home, located: located})
	}
	if len(candidates) == 0 {
		return "", mjimport.LocatedNativeSession{}, l10n.Errorf("no importable native session: %s", strings.Join(failures, "; "))
	}
	// sort_by_key is stable and pop takes the last: the newest, and the
	// later home among equals.
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		return a.located.ModifiedAt.Compare(b.located.ModifiedAt)
	})
	newest := candidates[len(candidates)-1]
	return newest.home, newest.located, nil
}

// persistImportedSessionCancellable hands an imported session and its
// archive to the daemon, which persists it, and replaces session with the
// record the daemon installed. It answers false when cancelled stopped the
// upload.
func persistImportedSessionCancellable(
	session *core.SessionRecord,
	bundle *client.ImportedBundle,
	cancelled *atomic.Bool,
	registering *importRegistering,
) (bool, error) {
	prepared := *session
	ctx := context.Background()
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return false, err
	}
	defer daemon.Close()
	if prepared.Checkpoint == nil {
		return false, errors.New("import has no archive") //l10n:ignore internal invariant: an import is always staged with its archive
	}
	file, err := os.Open(prepared.Checkpoint.ArchivePath)
	if err != nil {
		return false, err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	api, err := daemon.HTTP(ctx)
	if err != nil {
		return false, err
	}
	// Polling every 25 ms for the cancellation flag is how the Rust import
	// follows it too.
	var uploadCancelled atomic.Bool
	cancel := make(chan struct{})
	polling, stopPolling := context.WithCancel(ctx)
	defer stopPolling()
	go func() {
		for {
			if cancelled != nil && cancelled.Load() {
				uploadCancelled.Store(true)
				close(cancel)
				return
			}
			if sleepContext(polling, 25*time.Millisecond) != nil {
				return
			}
		}
	}()
	err = api.ImportSessionObserved(
		ctx,
		client.ImportSessionMetadata{Session: prepared, Bundle: bundle},
		file,
		func(ctx context.Context, uploading bool) error {
			if registering == nil {
				return nil
			}
			var update dashboardImportUpdate = dashboardImportUpdateRegistering{taskID: registering.taskID}
			if uploading {
				update = dashboardImportUpdateUploading{taskID: registering.taskID}
			}
			select {
			case registering.updates <- update:
				return nil
			case <-ctx.Done():
				return l10n.Errorf("import progress consumer closed: %w", ctx.Err())
			}
		},
		cancel,
	)
	if err != nil {
		if uploadCancelled.Load() {
			return false, nil
		}
		return false, err
	}
	installed, err := api.SessionRecord(ctx, prepared.ID)
	if err != nil {
		return false, err
	}
	if installed == nil {
		return false, l10n.Errorf("imported session disappeared")
	}
	*session = *installed
	return true, nil
}

// discoverClientImportProfile lists the native sessions of profile's
// harness that this machine can import, for the resume dialog, calling
// publish with the partial list as the scan runs.
func discoverClientImportProfile(profileID string, profile core.HarnessProfile, cache *mjimport.NativeScanCache, publish func(*tui.ImportProfileOption)) tui.ImportProfileOption {
	shares, err := daemonSharesThisMachine(context.Background())
	var homes []string
	if err == nil {
		homes, err = clientNativeHomes(profile.Kind, &profile.Home, shares)
	}
	if err != nil {
		return tui.ImportProfileOption{
			ProfileID:   profileID,
			HarnessKind: profile.Kind,
			Scan:        tui.ImportScanFailed{Message: err.Error()},
		}
	}
	return discoverImportHomes(profileID, profile.Kind, homes, cache, publish)
}

// discoverImportHomes scans each home in turn and publishes the sessions
// found so far, as one running scan, until the last home is done.
func discoverImportHomes(profileID string, harnessKind core.HarnessKind, homes []string, cache *mjimport.NativeScanCache, publish func(*tui.ImportProfileOption)) tui.ImportProfileOption {
	combined := tui.ImportProfileOption{
		ProfileID:   profileID,
		HarnessKind: harnessKind,
		Scan:        tui.ImportScanPending{},
	}
	finishedTotal := 0
	var failure *string
	count := len(homes)
	for index, home := range homes {
		homeTotal := 0
		scanned := discoverImportProfile(profileID, harnessKind, home, cache, func(partial *tui.ImportProfileOption) {
			view := *partial
			view.Sessions = slices.Clone(partial.Sessions)
			switch scan := partial.Scan.(type) {
			case tui.ImportScanRunning:
				homeTotal = scan.Total
				view.Scan = tui.ImportScanRunning{Scanned: finishedTotal + scan.Scanned, Total: finishedTotal + scan.Total}
			case tui.ImportScanDone:
				homeTotal = scan.Total
				view.Scan = tui.ImportScanRunning{Scanned: finishedTotal + scan.Total, Total: finishedTotal + scan.Total}
			default:
				// Failed and Pending.
				view.Scan = tui.ImportScanRunning{Scanned: finishedTotal, Total: finishedTotal + homeTotal}
			}
			for _, session := range combined.Sessions {
				pushUniqueSession(&view.Sessions, session)
			}
			publish(&view)
		})
		finishedTotal += homeTotal
		for _, session := range scanned.Sessions {
			pushUniqueSession(&combined.Sessions, session)
		}
		if failed, ok := scanned.Scan.(tui.ImportScanFailed); ok {
			message := failed.Message
			failure = &message
		}
		switch {
		case index+1 < count:
			combined.Scan = tui.ImportScanRunning{Scanned: finishedTotal, Total: finishedTotal}
		case failure != nil:
			combined.Scan = tui.ImportScanFailed{Message: *failure}
			failure = nil
		default:
			combined.Scan = tui.ImportScanDone{Total: finishedTotal}
		}
		publish(&combined)
	}
	if count == 0 {
		combined.Scan = tui.ImportScanDone{Total: 0}
		publish(&combined)
	}
	return combined
}

// discoverImportProfile scans one harness home, publishing the profile it
// is building at most every scanPublishInterval and once more at the end.
func discoverImportProfile(profileID string, harnessKind core.HarnessKind, home string, cache *mjimport.NativeScanCache, publish func(*tui.ImportProfileOption)) tui.ImportProfileOption {
	profile := tui.ImportProfileOption{
		ProfileID:   profileID,
		HarnessKind: harnessKind,
		Scan:        tui.ImportScanPending{},
	}
	var lastPublish *time.Time
	// What the Git check found for each directory: why it cannot be imported,
	// and whether that is because it is in no repository.
	type gitCheck struct {
		reason  *string
		missing bool
	}
	gitAvailability := map[string]gitCheck{}
	err := mjimport.ScanNativeSessions(harnessKind, home, cache, func(progress mjimport.SessionScanProgress[mjimport.NativeSessionListing]) {
		profile.Scan = tui.ImportScanRunning{Scanned: progress.Scanned, Total: progress.Total}
		if session := progress.Session; session != nil {
			cwd := session.Cwd
			option := importSessionOption(*session)
			if option.UnavailableReason == nil {
				check, known := gitAvailability[cwd]
				if !known {
					_, found, err := mjimport.GitRootForPath(cwd)
					switch {
					case err != nil:
						message := l10n.F("could not inspect Git repo: %v", err)
						check.reason = &message
					case !found:
						message := l10n.T("missing Git repo")
						check.reason, check.missing = &message, true
					}
					gitAvailability[cwd] = check
				}
				if check.reason != nil {
					message := *check.reason
					option.UnavailableReason = &message
					option.MissingGitRepo = check.missing
				}
			}
			pushUniqueSession(&profile.Sessions, option)
		}
		if lastPublish == nil || time.Since(*lastPublish) >= scanPublishInterval {
			now := time.Now()
			lastPublish = &now
			publish(&profile)
		}
	})
	if err != nil {
		profile.Scan = tui.ImportScanFailed{Message: err.Error()}
	} else {
		total := 0
		if running, ok := profile.Scan.(tui.ImportScanRunning); ok {
			total = running.Total
		}
		profile.Scan = tui.ImportScanDone{Total: total}
	}
	// The last state always reaches the dialog, whatever the throttle
	// skipped.
	publish(&profile)
	return profile
}

// pushUniqueSession adds one scanned session unless the profile already
// lists it. A harness can keep one native session under more than one
// working-directory entry (Grok Build did, I2-16); scans run newest first,
// so the first listing is the one kept.
func pushUniqueSession(sessions *[]tui.ImportSessionOption, option tui.ImportSessionOption) {
	for _, listed := range *sessions {
		if listed.NativeSessionID == option.NativeSessionID {
			return
		}
	}
	*sessions = append(*sessions, option)
}

func importSessionOption(session mjimport.NativeSessionListing) tui.ImportSessionOption {
	projectDirectory := displayHomeRelative(session.Cwd)
	details := fmt.Sprintf("%s · %s · %s", session.GitBranch, formatByteSize(session.SizeBytes), projectDirectory)
	var unavailable *string
	if session.UnavailableReason != nil {
		reason := *session.UnavailableReason
		unavailable = &reason
	}
	return tui.ImportSessionOption{
		NativeSessionID:   session.NativeSessionID,
		Title:             session.Title,
		Cwd:               session.Cwd,
		ProjectDirectory:  projectDirectory,
		Details:           details,
		UnavailableReason: unavailable,
		LastActivityMs:    systemTimeEpochMs(session.ModifiedAt),
		NativelyArchived:  session.NativelyArchived,
	}
}

// systemTimeEpochMs is epoch milliseconds for a file timestamp. Times before
// the epoch clamp to zero rather than sorting as though they were in the
// future.
func systemTimeEpochMs(t time.Time) int64 {
	return max(t.UnixMilli(), 0)
}

func formatByteSize(bytes uint64) string {
	const kib = 1024.0
	const mib = kib * 1024.0
	switch {
	case bytes < 1024:
		return fmt.Sprintf("%dB", bytes)
	case bytes < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(bytes)/kib)
	default:
		return fmt.Sprintf("%.1fMB", float64(bytes)/mib)
	}
}

// displayHomeRelative is drawn on the render loop, so it takes the home as
// set, which needs no file system lookup.
func displayHomeRelative(path string) string {
	if home, ok := core.UserHomeAsSet(); ok {
		if relative, err := filepath.Rel(home, path); err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			if relative == "." {
				relative = ""
			}
			return "~/" + relative
		}
	}
	return path
}

// backgroundBundleResolution is a bundle the import can proceed with, or the
// question to settle first. Exactly one of the two is set.
type backgroundBundleResolution struct {
	ready        *string
	confirmation *importBundlePrompt
}

func reportImportArchiveProgress(progress mjimport.ImportArchiveProgress, report importReport) {
	switch progress := progress.(type) {
	case mjimport.ImportArchiveProgressRepository:
		total := progress.Total
		report(progress.Current, &total, l10n.F("Preparing repository %d/%d: %s", progress.Current, progress.Total, progress.ID), true)
	case mjimport.ImportArchiveProgressUntrackedFile:
		total := progress.Total
		report(progress.Current, &total, l10n.F("Preparing file %d/%d: %s", progress.Current, progress.Total, progress.Path), progress.Current == 1 || progress.Current == progress.Total)
	case mjimport.ImportArchiveProgressWritingArchive:
		report(1, nil, l10n.T("Saving imported session…"), true)
	}
}

func resolveBackgroundImportBundle(config *core.Config, transcript *mjimport.ClaudeTranscript, profileHome string, safetyAccepted bool) (backgroundBundleResolution, error) {
	targets, err := mjimport.SessionEditTargetsFor(transcript, profileHome)
	if err != nil {
		return backgroundBundleResolution{}, err
	}
	resolution, err := mjimport.ResolveBundle(config, &targets, nil)
	if err != nil {
		return backgroundBundleResolution{}, err
	}
	var bundleID string
	switch resolved := resolution.(type) {
	case mjimport.BundleResolutionExisting:
		bundleID = string(resolved)
	case mjimport.BundleResolutionSynthesized:
		config.ReplaceBundle(resolved.ID, resolved.Bundle)
		bundleID = resolved.ID
	}
	bundle := config.Bundles[bundleID]
	managedWorktree := core.ManagedWorktreeOptions{}
	directory, target, raw, err := mjimport.RawProjectImport(config, &bundle, &targets)
	if err != nil {
		return backgroundBundleResolution{}, err
	}
	if raw {
		scratch := controller.Controller{Config: *config, State: core.NewStateState()}
		managedWorktree, err = scratch.ManagedWorktreeOptions(target, directory, core.CancellableProcessExecutorWithTimeout(30*time.Second))
		if err != nil {
			return backgroundBundleResolution{}, err
		}
	}
	issues, err := mjimport.ImportSafetyIssuesFor(&targets, &bundle)
	if err != nil {
		return backgroundBundleResolution{}, err
	}
	if !safetyAccepted {
		prompt := importBundlePrompt{
			recordedRoot:      mjimport.ImportProjectRoot(transcript, &targets),
			managedWorktree:   managedWorktree,
			dirtyGitRoots:     []string{},
			omittedNonGitDirs: slices.Clone(issues.OmittedNonGitDirs),
			scratchGitRoots:   slices.Clone(issues.ScratchGitRoots),
			leftOutCheckouts:  []string{},
		}
		for _, dirty := range issues.DirtyGitRoots {
			prompt.dirtyGitRoots = append(prompt.dirtyGitRoots, fmt.Sprintf("%s — %s", dirty[0], dirty[1]))
		}
		for _, checkout := range issues.LeftOutCheckouts {
			prompt.leftOutCheckouts = append(prompt.leftOutCheckouts, leftOutCheckoutLine(checkout))
		}
		return backgroundBundleResolution{confirmation: &prompt}, nil
	}
	return backgroundBundleResolution{ready: &bundleID}, nil
}

// cloneImportController is Rust's `Controller { config: config.clone(),
// state: state.clone() }`: the import adds bundles to the configuration, so
// it gets a copy of its own. The state's records are copy-on-write.
func cloneImportController(source *controller.Controller) controller.Controller {
	return controller.Controller{Config: cloneImportConfig(&source.Config), State: source.State}
}

// cloneImportConfig is Rust's `config.clone()`.
func cloneImportConfig(source *core.Config) core.Config {
	config := core.DeepClone(*source)
	for id, profile := range config.Profiles {
		profile.Environment = source.Profiles[id].Environment.Clone()
		config.Profiles[id] = profile
	}
	return config
}

func importSessionFromProfile(
	ctrl *controller.Controller,
	pending *pendingDashboardImport,
	safety dashboardImportSafety,
	sharesMachine bool,
	sharesMachineErr error,
	cancelled *atomic.Bool,
	report importReport,
) (dashboardImportTaskResult, error) {
	report(1, nil, l10n.T("Locating native session…"), true)
	profile, err := ctrl.Config.NamedProfile(pending.profileID)
	if err != nil {
		return nil, err
	}
	if sharesMachineErr != nil {
		return nil, sharesMachineErr
	}
	homes, err := clientNativeHomes(profile.Kind, &profile.Home, sharesMachine)
	if err != nil {
		return nil, err
	}
	home, source, err := locateClientNativeSession(profile.Kind, homes, mjimport.ClaudeSessionSelectionNativeSessionID(pending.nativeSessionID))
	if err != nil {
		return nil, err
	}
	transcript, err := mjimport.ReadNativeTranscript(profile.Kind, source.SourcePath)
	if err != nil {
		return nil, err
	}
	four := 4
	report(2, &four, l10n.T("Native session parsed."), true)
	resolution, err := resolveBackgroundImportBundle(&ctrl.Config, &transcript, home, safety.accepted)
	if err != nil {
		return nil, err
	}
	if resolution.confirmation != nil {
		return dashboardImportTaskResultNeedsBundle{prompt: *resolution.confirmation}, nil
	}
	bundleID := *resolution.ready
	control := mjimport.ImportControl{
		Cancelled:        cancelled,
		Progress:         func(progress mjimport.ImportArchiveProgress) { reportImportArchiveProgress(progress, report) },
		IncludeUntracked: false,
	}
	archiveDirectory, err := os.MkdirTemp("", "")
	if err != nil {
		return nil, l10n.Errorf("create import staging directory: %w", err)
	}
	// The directory belongs to the success once there is one; until then
	// every exit removes it, as dropping Rust's TempDir does.
	succeeded := false
	defer func() {
		if !succeeded {
			_ = os.RemoveAll(archiveDirectory)
		}
	}()
	var projectRoot *string
	if safety.projectRoot != nil {
		root := *safety.projectRoot
		projectRoot = &root
	}
	profileID := pending.profileID
	title := pending.displayTitle
	imported, err := mjimport.ImportNativeSession(&ctrl.Config, &ctrl.State, mjimport.NativeImportRequest{
		DaemonProjectRoot: projectRoot,
		Harness:           profile.Kind,
		HarnessHome:       home,
		NativeSessionID:   source.NativeSessionID,
		SourcePath:        source.SourcePath,
		Transcript:        &transcript,
		BundleID:          bundleID,
		ProfileID:         &profileID,
		Title:             &title,
		ArchiveDirectory:  archiveDirectory,
	}, &control)
	if err != nil {
		return nil, err
	}
	if imported.RemappedBundle != nil {
		ctrl.Config.ReplaceBundle(imported.BundleID, *imported.RemappedBundle)
	}
	session := ctrl.State.Sessions.GetMut(imported.SessionID)
	if session == nil {
		return nil, errors.New("import did not add its session to controller state") //l10n:ignore internal invariant: the importer always adds the session it returns
	}
	session.CreateManagedWorktree = safety.createManagedWorktree
	four = 4
	report(4, &four, l10n.T("Finalizing imported session…"), true)
	succeeded = true
	return dashboardImportTaskResultImported{success: &dashboardImportSuccess{
		unverifiedSources: imported.UnverifiedSources,
		archiveDirectory:  archiveDirectory,
		harness:           profile.Kind.DisplayName(),
		sessionID:         imported.SessionID,
		controller:        *ctrl,
	}}, nil
}
