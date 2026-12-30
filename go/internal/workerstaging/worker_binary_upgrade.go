// Port of mj-worker-staging/src/worker_binary/upgrade.rs.

package workerstaging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// ReplaceInstalledWorkerBinary replaces `{worker_root}/hel` with the worker
// this controller would install: a link to the container image's own worker
// when it is this build, else a copy of the host binary.
//
// Checkpoint export starts that path as a new process. A live daemon
// already has the previous inode mapped, so this does not restart it.
// Writing through `hel.next` and renaming avoids `ETXTBSY` on a running
// image.
//
// ctx carries the session's worker permit (Rust: worker_lifecycle's
// task-local).
func ReplaceInstalledWorkerBinary(ctx context.Context, executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, worker WorkerInstall) error {
	if _, err := store.Require(ctx, sessionID); err != nil {
		return err
	}
	return InstallWorkerBinary(executor, locator, sessionID, worker, "hel")
}

// PreparedWorkerBinary is an upload that does not change the executable
// path used by the running worker or its sidecars. Promotion happens only
// while an idle reservation is held. A successfully transferred private
// binary has no live process using it. Deferred admission and failed swaps
// discard it without touching live files: Close discards it (Rust: Drop).
type PreparedWorkerBinary struct {
	name          string
	cleanup       core.CommandSpec
	cleanupNeeded bool
	localPath     string
	executor      core.CommandExecutor
	locator       core.TargetsTargetLocator
	sessionID     string
	live          *LiveStaging
	// windowsStoreDigest names the store entry an SSH Windows staging
	// verified or published and linked; empty for every other target.
	windowsStoreDigest string
}

// WindowsStoreRunner is a read-only handle on the store entry this staging
// published, for work that runs after the replacement is promoted: that entry
// is the same build the session's hel.exe becomes, and it stays linked, so
// it needs no further publication. Nil when there is no such entry.
func (p *PreparedWorkerBinary) WindowsStoreRunner() *WindowsStoreRunner {
	if p == nil || p.windowsStoreDigest == "" {
		return nil
	}
	locator := p.locator
	return newWindowsStoreRunnerReadOnlyDigest(nil, &locator, p.windowsStoreDigest)
}

// LiveStaging is one private staging name this daemon is writing or
// holding for a session.
//
// Recovery stages under the worker permit and an upgrade stages before
// taking it, so two preparations for one session can overlap. The registry
// behind this type is the one owner of "which staged files are still in
// use": a new staging removes every other private staging file in the
// worker root, which can only be a leftover from an attempt that failed or
// a daemon that stopped mid-upload. Release unregisters it (Rust: Drop).
type LiveStaging struct {
	key  liveStagingKey
	name string
}

// liveStagingKey is Rust's (data directory, session id) registry key.
type liveStagingKey struct {
	dataDir   string
	sessionID string
}

// liveStagings is Rust's `live_stagings()` registry: the live names per
// session.
var liveStagings struct {
	mu    sync.Mutex
	names map[liveStagingKey]map[string]struct{}
}

// LiveStagingRegisterAndSweep is Rust's `LiveStaging::register_and_sweep`:
// register name and remove every other private staging file in root.
func LiveStagingRegisterAndSweep(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, root, name string) (*LiveStaging, error) {
	// A snapshot must remain current until its sweep finishes. Other
	// registrations wait here before creating their first directory entry.
	gate := StoreGateFor(locator, root+"/staging")
	owner, err := LockGate(executor, gate, sessionID, "register and sweep private worker staging")
	if err != nil {
		return nil, err
	}
	defer owner.Release()
	live, names := liveStagingRegister(sessionID, name)
	if _, ok := targets.WindowsTargetOf(locator); ok {
		return live, nil
	}
	if _, err := targets.ExecuteChecked(executor, sweepStaleStagingsCommand(locator, root, names)); err != nil {
		live.Release()
		return nil, err
	}
	return live, nil
}

// liveStagingRegister registers name and returns every name live for the
// session, this one included, in order, from the same locked view.
func liveStagingRegister(sessionID, name string) (*LiveStaging, []string) {
	key := liveStagingKey{dataDir: core.CurrentDataLayout().Root(), sessionID: sessionID}
	liveStagings.mu.Lock()
	defer liveStagings.mu.Unlock()
	if liveStagings.names == nil {
		liveStagings.names = map[liveStagingKey]map[string]struct{}{}
	}
	set := liveStagings.names[key]
	if set == nil {
		set = map[string]struct{}{}
		liveStagings.names[key] = set
	}
	set[name] = struct{}{}
	names := make([]string, 0, len(set))
	for live := range set {
		names = append(names, live)
	}
	slices.Sort(names)
	return &LiveStaging{key: key, name: name}, names
}

// liveStagingNames snapshots the names protected by the session gate.
func liveStagingNames(sessionID string) []string {
	key := liveStagingKey{dataDir: core.CurrentDataLayout().Root(), sessionID: sessionID}
	liveStagings.mu.Lock()
	defer liveStagings.mu.Unlock()
	names := make([]string, 0, len(liveStagings.names[key]))
	for name := range liveStagings.names[key] {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Release unregisters the staging name. Releasing twice does nothing.
func (l *LiveStaging) Release() {
	if l == nil {
		return
	}
	liveStagings.mu.Lock()
	defer liveStagings.mu.Unlock()
	if names, ok := liveStagings.names[l.key]; ok {
		delete(names, l.name)
		if len(names) == 0 {
			delete(liveStagings.names, l.key)
		}
	}
}

// staleStagingSweepScript is the script of sweepStaleStagingsCommand.
const staleStagingSweepScript = `root=$1; shift
for path in "$root"/hel.prepared-* "$root"/hel.store-*; do
    [ -e "$path" ] || continue
    name=${path##*/}
    keep=0
    for live in "$@"; do
        case $name in "$live"|"$live".next|"$live".store-*) keep=1 ;; esac
    done
    [ "$keep" = 1 ] || rm -f -- "$path"
done`

// sweepStaleStagingsCommand removes prepared binaries and store pins in
// workerRoot that no live staging owns. A failed upload once left its
// partial `.next` file behind, and on a full disk those accumulated by the
// dozen.
func sweepStaleStagingsCommand(locator *core.TargetsTargetLocator, workerRoot string, live []string) core.CommandSpec {

	args := []string{"sh", "-c", staleStagingSweepScript, "mj-staging-sweep", workerRoot}
	args = append(args, live...)
	return core.LocatorCommand(core.SshTrafficClassControl, locator, args).
		WithPurpose("remove stale private worker staging")
}

// Install promotes the prepared binary while owner is held.
func (p *PreparedWorkerBinary) Install(owner *store.WorkerPermit) error {
	return p.InstallWithExecutor(owner, p.executor)
}

func (p *PreparedWorkerBinary) InstallWithExecutor(owner *store.WorkerPermit, executor core.CommandExecutor) error {
	err := InstallStagedWorkerBinary(owner, p.name, executor, &p.locator, p.sessionID)
	if _, windows := targets.WindowsTargetOf(&p.locator); err == nil && windows {
		p.cleanupNeeded = false
		p.live.Release()
		p.live = nil
	}
	return err
}

// InstallControl consumes a private POSIX pin without replacing hel. The
// worker root owns hel-control after publication, even if the probe fails.
func (p *PreparedWorkerBinary) InstallControl(owner *store.WorkerPermit, executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) error {
	if !p.cleanupNeeded || owner.SessionID() != p.sessionID || !p.locator.Equal(*locator) {
		return errors.New("prepared control worker no longer matches the recovery probe")
	}
	_, err := targets.ExecuteChecked(executor, core.LocatorCommand(core.SshTrafficClassControl, locator, []string{
		"sh", "-c", PromoteWorkerBinary + "\npromote_worker_binary \"$1\" \"$2\"",
		"mj-control-promote", core.Text(core.Join(root, p.name)), targets.ControlWorkerPath(root),
	}).WithPurpose("install the prepared Mjolnir control worker"))
	if err == nil {
		p.cleanupNeeded = false
	}
	return err
}

// Name is the private staging name in the worker root (Rust: Deref<str>).
func (p *PreparedWorkerBinary) Name() string { return p.name }

// Executable names the prepared worker on its target before promotion.
func (p *PreparedWorkerBinary) Executable() (string, error) {
	root, err := core.WorkerRoot(&p.locator, p.sessionID)
	if err != nil {
		return "", err
	}
	if windows, ok := targets.WindowsTargetOf(&p.locator); ok {
		if windows.Local() {
			return filepath.Join(root, p.name), nil
		}
		return targets.WindowsWorkerFile(root, p.name), nil
	}
	return core.Text(core.Join(root, p.name)), nil
}

// Close discards the private staging files, then unregisters the staging
// (Rust: Drop).
func (p *PreparedWorkerBinary) Close() {
	if p.cleanupNeeded && p.localPath != "" {
		if err := removeLocalWindowsWorkerPin(p.localPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("worker binary staging cleanup failed", "error", err, "staging", p.name)
		}
		p.cleanupNeeded = false
	}
	if p.cleanupNeeded {
		_, err := targets.ExecuteChecked(core.NewShutdownOnly(p.executor), p.cleanup)
		switch {
		case errors.Is(err, core.ErrOperationCancelled):
			// The next preparation sweeps private pins left by shutdown.
			slog.Debug("worker binary staging cleanup cancelled", "staging", p.name)
		case err != nil:
			slog.Warn("worker binary staging cleanup failed", "error", err.Error(), "staging", p.name)
		}
		p.cleanupNeeded = false
	}
	p.live.Release()
}

// PrepareRecoveryWorkerBinary resolves and transfers before the daemon
// admits a bounded recovery swap. Nil when the installed worker is current.
//
// A container whose image carries this build gets a fresh link to it: the
// image's worker and a host copy never share bytes, so the digest gate below
// would otherwise copy a host worker over a current one.
func PrepareRecoveryWorkerBinary(executor core.CommandExecutor, refresh *sessiontypes.DeferredWorkerBinaryRefresh) (*PreparedWorkerBinary, error) {
	if _, windows := targets.WindowsTargetOf(&refresh.Locator); windows {
		source, err := WindowsRecoveryWorkerSource(&refresh.Locator, executor)
		if err != nil {
			return nil, err
		}
		return PrepareRecoveryWorkerBinaryWithSource(executor, refresh, source)
	}
	worker, err := WorkerInstallForTarget(&refresh.Locator, executor)
	if err != nil {
		return nil, err
	}
	host, ok := worker.(WorkerInstallHost)
	if !ok {
		return StageWorkerBinaryForUpgrade(executor, &refresh.Locator, refresh.SessionID, worker)
	}
	expected, err := core.WorkerExecutableDigest(host.Path)
	if err != nil {
		return nil, err
	}
	if targets.InstalledDigestMatches(executor, &refresh.InstalledDigest, expected) {
		return nil, nil
	}
	_, windows := targets.WindowsTargetOf(&refresh.Locator)
	return stageWorkerBinaryForUpgrade(executor, &refresh.Locator, refresh.SessionID, worker, windows)
}

// PrepareRecoveryWorkerBinaryWithSource stages the same startup pin used by recovery.
func PrepareRecoveryWorkerBinaryWithSource(executor core.CommandExecutor, refresh *sessiontypes.DeferredWorkerBinaryRefresh, source RecoveryWorkerSource) (*PreparedWorkerBinary, error) {
	return prepareRecoveryWorkerBinaryWithSource(executor, refresh, source, true)
}

// Resume has already classified the environment and may reconstruct a missing worker root.
func PrepareResumeWorkerBinary(executor core.CommandExecutor, refresh *sessiontypes.DeferredWorkerBinaryRefresh) (*PreparedWorkerBinary, error) {
	if _, windows := targets.WindowsTargetOf(&refresh.Locator); !windows {
		return PrepareRecoveryWorkerBinary(executor, refresh)
	}
	source, err := WindowsRecoveryWorkerSource(&refresh.Locator, executor)
	if err != nil {
		return nil, err
	}
	return prepareRecoveryWorkerBinaryWithSource(executor, refresh, source, false)
}

func prepareRecoveryWorkerBinaryWithSource(executor core.CommandExecutor, refresh *sessiontypes.DeferredWorkerBinaryRefresh, source RecoveryWorkerSource, requireRoot bool) (*PreparedWorkerBinary, error) {
	matches := false
	if target, ok := targets.WindowsTargetOf(&refresh.Locator); ok && target.Local() {
		root, err := core.WorkerRoot(&refresh.Locator, refresh.SessionID)
		if err != nil {
			return nil, err
		}
		digest, err := localWindowsFileDigest(filepath.Join(root, "hel.exe"), executor)
		if errors.Is(err, core.ErrOperationCancelled) {
			return nil, err
		}
		matches = err == nil && strings.EqualFold(digest, source.Digest)
	} else {
		matches = targets.InstalledDigestMatches(executor, &refresh.InstalledDigest, source.Digest)
	}
	if matches {
		return nil, nil
	}
	return stageWorkerBinaryForUpgrade(executor, &refresh.Locator, refresh.SessionID, WorkerInstallHost{Path: source.Path}, requireRoot, source.Digest)
}

// FileSize is the bytes a local file will take on the target.
func FileSize(path string) (uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("measure %s: %w", path, rustIOError(err))
	}
	return uint64(info.Size()), nil
}

func StageWorkerBinaryForUpgrade(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, worker WorkerInstall) (*PreparedWorkerBinary, error) {
	return stageWorkerBinaryForUpgrade(executor, locator, sessionID, worker, false)
}

func stageWorkerBinaryForUpgrade(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, worker WorkerInstall, requireRoot bool, verified ...string) (*PreparedWorkerBinary, error) {
	id, err := core.NewCommandID("upgrade-stage")
	if err != nil {
		return nil, err
	}
	staging := "hel.prepared-" + id
	windows, windowsTarget := targets.WindowsTargetOf(locator)
	if windowsTarget {
		staging += ".exe"
	}
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return nil, err
	}
	live, err := LiveStagingRegisterAndSweep(executor, locator, sessionID, root, staging)
	if err != nil {
		return nil, err
	}
	// The guard exists before the first byte is written, so a failed or
	// cancelled upload removes its partial `.next` file on the way out.
	prepared := &PreparedWorkerBinary{
		cleanupNeeded: !windowsTarget,
		cleanup: core.LocatorCommand(core.SshTrafficClassControl, locator, []string{
			"rm", "-f", "--", root + "/" + staging, root + "/" + staging + ".next",
		}).WithPurpose("discard private worker staging"),
		name:      staging,
		executor:  executor,
		locator:   *locator,
		sessionID: sessionID,
		live:      live,
	}
	fail := func(err error) (*PreparedWorkerBinary, error) {
		if requireRoot {
			return prepared, err
		}
		prepared.Close()
		return nil, err
	}

	if windowsTarget && windows.Local() {
		source, ok := worker.HostBinary()
		if !ok {
			return fail(errors.New("Windows worker needs a host binary"))
		}
		var digest string
		if len(verified) != 0 {
			digest = verified[0]
		} else {
			digest, err = core.VerifiedWorkerBuildDigestCancelled(source, executor.CancellationRequested)
			if err != nil {
				return fail(err)
			}
		}
		storeRoot, err := StoreRoot(locator, sessionID)
		if err != nil {
			return fail(err)
		}
		prepared.localPath = filepath.Join(root, staging)
		prepared.cleanupNeeded = true
		gate := StoreGateFor(locator, root+"/staging")
		guard, err := LockGate(executor, gate, sessionID, "stage and sweep private worker binary")
		if err != nil {
			return fail(err)
		}
		err = installLocalWindowsWorkerAt(executor, storeRoot, root, prepared.localPath, source, digest, liveStagingNames(sessionID), requireRoot)
		guard.Release()
		if err != nil {
			return fail(err)
		}
	} else if ssh := WindowsHost(locator); ssh != nil {
		source, ok := worker.HostBinary()
		if !ok {
			return fail(errors.New("Windows worker needs a host binary"))
		}
		var digest string
		if len(verified) != 0 {
			digest = verified[0]
		} else if digest, err = core.VerifiedWorkerBuildDigest(source); err != nil {
			return fail(err)
		}
		storeRoot, err := StoreRoot(locator, sessionID)
		if err != nil {
			return fail(err)
		}
		stagedPath := windowsJoin(root, staging)
		prepared.cleanup = targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, stagedPath, []string{"windows-store", "--operation", "remove-pin", "--store", windowsText(storeRoot), "--root", stagedPath}).WithPurpose("discard private worker staging")
		prepared.cleanupNeeded = true
		gate := StoreGateFor(locator, root+"/staging")
		guard, err := LockGate(executor, gate, sessionID, "stage and sweep private worker binary")
		if err != nil {
			return fail(err)
		}
		err = installWindowsWorkerBinaryWithDigest(executor, ssh, locator, sessionID, source, stagedPath, digest, windowsStagingSweep{root: root, live: liveStagingNames(sessionID), requireRoot: requireRoot})
		guard.Release()
		if err != nil {
			return fail(err)
		}
		prepared.windowsStoreDigest = digest
	} else if err := InstallWorkerBinary(executor, locator, sessionID, worker, prepared.name); err != nil {
		return fail(err)
	}

	return prepared, nil
}

// PromoteWorkerBinary is Rust's PROMOTE_WORKER_BINARY.
//
// mv rejects two different names for the same inode. Reinstalling a current
// shared binary therefore consumes the private link without changing hel.
const PromoteWorkerBinary = `promote_worker_binary() {
    if [ "$1" -ef "$2" ]; then rm -f -- "$1"; else mv -f -- "$1" "$2"; fi
}`

func InstallStagedWorkerBinary(owner *store.WorkerPermit, staging string, executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string) error {
	if owner.SessionID() != sessionID {
		return errors.New("prepared worker owner mismatch")
	}
	if !strings.HasPrefix(staging, "hel.prepared-") || strings.ContainsAny(staging, `/\`) {
		return errors.New("invalid worker staging name")
	}
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return err
	}
	if windows, ok := targets.WindowsTargetOf(locator); ok && windows.Local() {
		return promoteLocalWindowsWorker(root, staging)
	}
	if ssh := WindowsHost(locator); ssh != nil {
		prepared := windowsJoin(root, staging)
		installed := windowsJoin(root, "hel.exe")
		cmd := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, prepared, []string{"windows-store", "--operation", "promote", "--upload", prepared, "--root", installed}).WithPurpose("install the prepared Mjolnir worker")
		_, err = targets.ExecuteChecked(executor, cmd)
		return err
	}
	_, err = targets.ExecuteChecked(executor, core.LocatorCommand(core.SshTrafficClassControl, locator, []string{
		"sh", "-c",
		PromoteWorkerBinary + "\npromote_worker_binary \"$1\" \"$2\" || exit $?\n" +
			"# The promoted build serves every control subcommand; a staged\n" +
			"# control worker would only pin a store entry.\n" +
			"rm -f -- \"$3\"/hel-control*",
		"mj-worker-promote",
		root + "/" + staging,
		root + "/hel",
		root,
	}).WithPurpose("install the prepared Mjolnir worker"))
	return err
}

func ensureHarnessRoom(locator *core.TargetsTargetLocator, workerRoot string, launch *core.WorkerLaunchConfig, upgrade bool) error {
	what := "install the managed harness"
	windows, isWindows := targets.WindowsTargetOf(locator)
	if isWindows && windows.Local() {
		return nil
	}
	var paths []string
	if upgrade {
		what = "prepare the managed harness"
	}
	// Both Windows preparations stage private settings in the worker root.
	if upgrade || isWindows {
		paths = append(paths, workerRoot)
	}
	if isWindows {
		env := core.LayerEnvironmentForTarget(nil, core.SshHostOsWindows, launch.TargetEnvironment, launch.Environment)
		paths = append(paths, core.WindowsHarnessStoragePaths(env)...)
	} else {
		paths = append(paths, targets.HarnessCachePath(locator))
	}
	return targets.EnsureRoomFor(locator, append(paths, launch.HarnessHome), func() (uint64, error) { return 0, nil }, what)
}

// PrepareManagedHarnessForUpgrade prepares the exact managed harness using
// the current worker binary. Remote targets receive a separately staged
// copy; local bare targets run the binary directly with a private launch
// config. The running worker is not stopped or replaced, so any failure
// here leaves the quiet session attachable on its previous build.
//
// Every `worker prepare-harness` command keeps its input open: the worker
// stops preparing when that input closes, so a daemon that dies leaves no
// preparation behind.
func PrepareManagedHarnessForUpgrade(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, worker WorkerInstall, launch *core.WorkerLaunchConfig) error {
	if launch.RunMode == core.WorkerRunModeCheckpointOnly || !launch.RequiresHarnessPreparation() {
		return nil
	}
	workerRoot, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return err
	}
	if err := ensureHarnessRoom(locator, workerRoot, launch, true); err != nil {
		return err
	}
	if windows, ok := targets.WindowsTargetOf(locator); ok && !windows.Local() {
		return prepareWindowsHarnessForUpgrade(executor, locator, sessionID, workerRoot, worker, launch)
	}
	if _, ok := locator.ContainerEngine(); ok {
		return prepareContainerHarnessForUpgrade(executor, locator, sessionID, worker, launch)
	}
	workerBinary, ok := worker.HostBinary()
	if !ok {
		return errors.New("only a container target can run its image's worker")
	}
	id, err := core.NewCommandID("harness-prepare")
	if err != nil {
		return err
	}
	stagingRoot := workerRoot + "/" + id
	stagingBinary := stagingRoot + "/hel"
	stagingConfig := stagingRoot + "/settings.json"
	privateStage, err := core.CreateSecretStaging()
	if err != nil {
		return fmt.Errorf("create managed harness upgrade staging: %w", rustIOError(err))
	}
	defer privateStage.Drop()
	staging := privateStage.Path
	localConfig := pathJoin(staging, "settings.json")
	if err := launch.Write(localConfig); err != nil {
		return err
	}

	// Local bare workers already share the controller's filesystem. Running
	// the current binary against a private launch config is enough to
	// prepare the cache, and leaves the live worker root completely
	// untouched.
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		// The controller's pinned source is named hel. On Windows run
		// its private .exe staging link, just as for a remote upgrade.
		if localWindows(locator) {
			prepared, err := StageWorkerBinaryForUpgrade(executor, locator, sessionID, worker)
			if err != nil {
				return err
			}
			defer prepared.Close()
			workerBinary, err = prepared.Executable()
			if err != nil {
				return err
			}
		}
		_, err := targets.ExecuteChecked(executor, core.NewCommandSpec(workerBinary,
			[]string{"worker", "prepare-harness", "--config", localConfig}).
			WithPurpose("prepare exact managed harness").WithKeepStdinOpen())
		return err
	}

	if locator.Kind != core.TargetsTargetLocatorAwsEc2 && locator.Kind != core.TargetsTargetLocatorSshBare &&
		locator.Kind != core.TargetsTargetLocatorSshHostBare {
		return errors.New("managed harness policy requires a local bare, SSH-bare, or EC2 target")
	}
	ssh := locator.SSH
	result := func() error {
		if _, err := targets.ExecuteChecked(executor,
			core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"rm", "-rf", "--", stagingRoot}).
				WithPurpose("clear managed harness preparation staging")); err != nil {
			return err
		}
		if _, err := targets.ExecuteChecked(executor,
			core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"mkdir", "-p", stagingRoot}).
				WithPurpose("create managed harness preparation staging")); err != nil {
			return err
		}
		stagingName, ok := pathFileName(stagingRoot)
		if !ok {
			return errors.New("harness staging has no name")
		}
		if err := InstallWorkerBinary(executor, locator, sessionID, worker,
			core.Text(core.Join(stagingName, "hel"))); err != nil {
			return err
		}
		if err := UploadWorkerFile(executor, ssh, localConfig, stagingConfig,
			"stage managed harness launch configuration"); err != nil {
			return err
		}
		_, err := targets.ExecuteChecked(executor,
			core.SSHCommand(core.SshTrafficClassControl, ssh, []string{
				stagingBinary, "worker", "prepare-harness", "--config", stagingConfig,
			}).WithPurpose("prepare exact managed harness").WithKeepStdinOpen())
		return err
	}()
	// A failed remote exec may still be using its files. Retain them until
	// process exit is known, just as for container harness preparation.
	if result != nil {
		return fmt.Errorf("harness preparation failed; staging retained at %s: %w", stagingRoot, result)
	}
	if _, err := targets.ExecuteChecked(executor,
		core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"rm", "-rf", "--", stagingRoot}).
			WithPurpose("remove managed harness preparation staging")); err != nil {
		return fmt.Errorf("clean managed harness preparation staging: %w", err)
	}
	return nil
}

// PrepareManagedHarnessForResumeRepair preserves the existing Windows resume
// behavior until recovery preparation is handled by #2015. Windows resume is
// refused before reaching repair today; keep this guard until that changes.
func PrepareManagedHarnessForResumeRepair(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, worker WorkerInstall, launch *core.WorkerLaunchConfig) error {
	if _, ok := targets.WindowsTargetOf(locator); ok {
		return nil
	}
	return PrepareManagedHarnessForUpgrade(executor, locator, sessionID, worker, launch)
}

// prepareWindowsHarnessForUpgrade pins the new worker while it prepares the
// harness without touching the live worker's executable or launch config.
func prepareWindowsHarnessForUpgrade(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, root string, worker WorkerInstall, launch *core.WorkerLaunchConfig) error {
	ssh := WindowsHost(locator)
	if ssh == nil {
		return errors.New("Windows harness preparation needs an SSH host")
	}
	prepared, err := StageWorkerBinaryForUpgrade(executor, locator, sessionID, worker)
	if err != nil {
		if prepared != nil {
			prepared.Close()
		}
		return err
	}
	// A transport failure can leave the remote preparation running. Keep its
	// registered hel.prepared-* pin and .store-harness-config for this daemon's
	// lifetime in that case; the Windows sweep preserves registered names.
	cleanup := true
	defer func() {
		if cleanup {
			prepared.Close()
		}
	}()
	executable, err := prepared.Executable()
	if err != nil {
		return err
	}
	// The store sweep retains this config while its registered pin is live.
	config := windowsJoin(root, prepared.Name()+".store-harness-config")
	storeRoot, err := StoreRoot(locator, sessionID)
	if err != nil {
		return err
	}
	// Cleanup must not depend on the private candidate starting: a definite
	// non-start is one of the cases in which these files must be removed.
	source, _ := worker.HostBinary() // StageWorkerBinaryForUpgrade verified this.
	runner, err := NewWindowsStoreRunnerReadOnly(executor, locator, source)
	if err != nil {
		return err
	}
	prepared.cleanup = targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, runner.executable,
		[]string{"windows-store", "--operation", "remove-pin", "--store", windowsText(storeRoot), "--root", executable}).
		WithPurpose("discard private worker staging")
	defer func() {
		if !cleanup {
			return
		}
		cleanup := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, runner.executable,
			[]string{"windows-store", "--operation", "remove-pin", "--store", windowsText(storeRoot), "--root", config}).
			WithPurpose("remove private harness preparation config")
		if _, err := targets.ExecuteChecked(core.NewShutdownOnly(executor), cleanup); err != nil {
			slog.Warn("could not remove private harness preparation config", "error", err)
		}
	}()
	body, err := upgradeSerdeJSONPretty(launch)
	if err != nil {
		return fmt.Errorf("serialize managed harness preparation config: %w", err)
	}
	write := targets.WindowsWorkerSubcommand(core.SshTrafficClassBulk, ssh, executable,
		[]string{"--hel-run", "write-private-file", "--path", config, "--size", strconv.Itoa(len(body))}).
		WithSensitiveStdin(body).WithPurpose("stage managed harness launch configuration")
	runCandidate := func(command *core.CommandSpec) (core.CommandOutput, error) {
		output, err := runWindowsStoreOperation(false, func() (core.CommandOutput, error) {
			return executor.Execute(command)
		}, nil)
		if err != nil && !errors.Is(err, errWindowsWorkerMissing) {
			cleanup = false
			return output, fmt.Errorf("completion unknown; staging retained: %w", err)
		}
		return output, err
	}
	written, err := runCandidate(&write)
	if err != nil {
		return fmt.Errorf("write harness config: %w", err)
	}
	if _, err := targets.CheckOutput(&write, written); err != nil {
		return err
	}
	command := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, executable,
		[]string{"--hel-run", "prepare-harness", "--config", config}).WithPurpose("prepare exact managed harness").WithKeepStdinOpen()
	output, err := runCandidate(&command)
	if err != nil {
		return fmt.Errorf("prepare harness: %w", err)
	}
	_, err = targets.CheckOutput(&command, output)
	return err
}

// prepareContainerHarnessForUpgrade: a private staged binary prepares
// container fallbacks without touching the live worker's executable, launch
// config, control connection, or idle state.
func prepareContainerHarnessForUpgrade(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, worker WorkerInstall, launch *core.WorkerLaunchConfig) error {
	name, err := core.NewCommandID("harness-prepare")
	if err != nil {
		return err
	}
	workerRoot, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return err
	}
	stagingRoot := workerRoot + "/" + name
	stagingBinary := stagingRoot + "/hel"
	stagingConfig := stagingRoot + "/settings.json"

	result := func() error {
		if _, err := targets.ExecuteChecked(executor,
			core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"mkdir", "-p", stagingRoot}).
				WithPurpose("create container harness preparation staging")); err != nil {
			return err
		}
		if err := InstallWorkerBinary(executor, locator, sessionID, worker, name+"/hel"); err != nil {
			return err
		}
		body, err := upgradeSerdeJSONPretty(launch)
		if err != nil {
			return err
		}
		if _, err := targets.ExecuteChecked(executor, writeLaunchConfigCommand(locator, stagingConfig, body).
			WithPurpose("stage container harness launch configuration")); err != nil {
			return err
		}
		_, err = targets.ExecuteChecked(executor,
			core.LocatorCommand(core.SshTrafficClassControl, locator, []string{
				stagingBinary, "worker", "prepare-harness", "--config", stagingConfig,
			}).WithPurpose("prepare exact container harness before worker upgrade").WithKeepStdinOpen())
		return err
	}()
	// A lost exec connection does not prove that the target process stopped.
	// Retain its private files on failure; never delete a possibly live
	// process's working files as cleanup. Successful exec has waited for the
	// process exit.
	if result != nil {
		return fmt.Errorf("container harness preparation failed; staging retained at %s: %w", stagingRoot, result)
	}
	if _, err := targets.ExecuteChecked(executor,
		core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"rm", "-rf", "--", stagingRoot}).
			WithPurpose("remove container harness preparation staging")); err != nil {
		return fmt.Errorf("clean container harness preparation staging: %w", err)
	}
	return nil
}

// upgradeSerdeJSONPretty is serde_json::to_vec_pretty: two-space
// indentation and no HTML escapes.
func upgradeSerdeJSONPretty(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

func PrepareInstalledManagedHarness(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, launch *core.WorkerLaunchConfig, settings []byte) error {
	if !launch.RequiresHarnessPreparation() {
		return nil
	}
	if err := ensureHarnessRoom(locator, workerRoot, launch, false); err != nil {
		return err
	}
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		// Keep this input private to the preparation, including across reloads.
		id, err := core.NewCommandID("harness-config")
		if err != nil {
			return err
		}
		config := targets.WindowsWorkerFile(workerRoot, id)
		if windows.Local() {
			config = filepath.Join(workerRoot, id)
		}
		write := windows.WorkerCommand(core.SshTrafficClassBulk, workerRoot, []string{"write-private-file", "--path", config, "--size", strconv.Itoa(len(settings))}).WithSensitiveStdin(settings)
		_, prepared := targets.ExecuteChecked(executor, write.WithPurpose("stage private managed harness configuration"))
		if prepared == nil {
			command := windows.WorkerCommand(core.SshTrafficClassControl, workerRoot, []string{"prepare-harness", "--config", config})
			_, prepared = targets.ExecuteChecked(executor, command.WithPurpose("prepare exact managed harness before worker startup").WithKeepStdinOpen())
		}
		// The settings can hold credentials, so they are removed whether or
		// not preparation succeeded; a failed write may have left part of them.
		cleanup := windows.WorkerCommand(core.SshTrafficClassControl, workerRoot, []string{"windows-store", "--operation", "remove-pin", "--store", workerRoot, "--root", config})
		_, removed := targets.ExecuteChecked(executor, cleanup.WithPurpose("remove private managed harness configuration"))
		if prepared != nil {
			if removed != nil {
				slog.Warn("could not remove the private managed harness configuration after a failed preparation", "path", config, "error", removed.Error())
			}
			return prepared
		}
		return removed
	}
	// The input is private to this preparation and cannot be replaced by a reload.
	// The settings can hold credentials, so the trap removes them on every exit.
	// The input stays open after the settings, so the script reads their exact
	// length and leaves the rest of the input to the worker.
	// The C locale is only for the commands that write the settings: the
	// worker reads the login environment and passes it to the installers.
	script := "umask 077; config=$(LC_ALL=C mktemp " + core.PosixQuote(workerRoot+"/harness-config.XXXXXXXX") + ") || exit $?; " +
		"trap 'rm -f -- \"$config\"' EXIT; " +
		"(export LC_ALL=C; head -c " + strconv.Itoa(len(settings)) + " > \"$config\") || exit $?; " + core.JoinRemoteCommand([]string{workerRoot + "/hel", "worker", "prepare-harness", "--config"}) +
		" \"$config\""
	command := core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", script}).WithSensitiveStdin(settings).
		WithPurpose("prepare exact managed harness before worker startup").WithKeepStdinOpen()
	_, err := targets.ExecuteChecked(executor, command)
	return err
}

// WorkerBinaryUploadPlan transfers into a private path. Published store and
// session paths never appear as upload destinations; callers verify before
// publishing them. remoteSource is the host store pin a remote container
// copies from, nil for every other target.
func WorkerBinaryUploadPlan(locator *core.TargetsTargetLocator, sessionID string, worker WorkerInstall, installed string, remoteSource *string) (core.CommandPlan, error) {
	var source *string
	if path, ok := worker.HostBinary(); ok {
		if err := core.VerifyWorkerBuild(path); err != nil {
			return core.CommandPlan{}, err
		}
		source = &path
	}
	return binaryUploadPlan(locator, sessionID, source, installed, remoteSource)
}

// binaryUploadPlan: source nil installs the container image's worker.
func binaryUploadPlan(locator *core.TargetsTargetLocator, sessionID string, source *string, installed string, remoteSource *string) (core.CommandPlan, error) {
	workerRoot, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return core.CommandPlan{}, err
	}
	staged := installed + ".next"
	if source == nil {
		if _, ok := locator.ContainerEngine(); !ok {
			return core.CommandPlan{}, errors.New("only a container target can run its image's worker")
		}
		// A link renamed into place, like a copied binary: the image owns
		// the file, so there is nothing to re-own or make private.
		return core.CommandPlan{
			Description: "link the image's Mjolnir worker for session " + sessionID,
			Commands: []core.CommandSpec{
				core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"ln", "-sfn", ImageWorker, staged}).
					WithPurpose("stage a link to the image's Mjolnir worker"),
				core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"mv", "-f", "--", staged, installed}).
					WithPurpose("replace installed Mjolnir worker"),
			},
		}, nil
	}
	workerBinary := *source
	var commands []core.CommandSpec
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		commands = []core.CommandSpec{
			core.NewCommandSpec("cp", []string{workerBinary, staged}).
				WithPurpose("stage replacement Mjolnir worker"),
			core.NewCommandSpec("mv", []string{"-f", staged, installed}).
				WithPurpose("replace installed Mjolnir worker"),
			core.NewCommandSpec("chmod", []string{"700", installed}).
				WithPurpose("make replaced Mjolnir worker executable"),
		}
	} else {
		endpoint, ok := locator.ContainerEndpoint()
		if !ok {
			return core.CommandPlan{}, errors.New("SSH host worker uploads must stream to the private worker store")
		}
		engine, containerID := endpoint.Engine, endpoint.ContainerID
		upload := workerBinary
		if endpoint.SSH != nil {
			if remoteSource == nil {
				return core.CommandPlan{}, errors.New("remote container worker copy needs its host store pin")
			}
			upload = *remoteSource
		}
		move := []string{"exec", containerID, "mv", "-f"}
		if endpoint.SSH != nil {
			move = append(move, "--")
		}
		move = append(move, staged, installed)
		commands = []core.CommandSpec{
			core.ContainerUpload(engine, upload, containerID, staged).
				WithPurpose("stage replacement Mjolnir worker"),
			core.NewCommandSpec(engine, ContainerUploadOwnershipArgs(engine, containerID, workerRoot, []string{staged})).
				InContainer().
				WithPurpose("match replacement worker to the worker directory owner"),
			core.NewCommandSpec(engine, move).
				InContainer().
				WithPurpose("replace installed Mjolnir worker"),
			core.NewCommandSpec(engine, []string{"exec", containerID, "chmod", "700", installed}).
				InContainer().
				WithPurpose("make replaced Mjolnir worker executable"),
		}
		if endpoint.SSH != nil {
			steps := make([]core.CommandStep, 0, len(commands)+1)
			for _, command := range commands {
				steps = append(steps, core.CommandStepOf(command.Purpose, command))
			}
			steps = append(steps, core.NewCommandStep("remove remote replacement worker staging", []string{"rm", "-f", "--", upload}))
			commands = []core.CommandSpec{
				core.SSHCommandOwned(core.SshTrafficClassBulk, endpoint.SSH, core.StepScript(steps)).
					WithPurpose("stage replacement Mjolnir worker").
					InContainer(),
			}
		}
	}
	return core.CommandPlan{
		Description: "replace stale Mjolnir worker for session " + sessionID,
		Commands:    commands,
	}, nil
}

// installedFileDigestScript is the script of InstalledFileDigestCommand.
const installedFileDigestScript = "case $(uname -s) in Darwin) exec shasum -a 256 -- \"$1\";; Linux) exec sha256sum -- \"$1\";; *) echo 'unsupported target operating system for worker digest' >&2; exit 1;; esac"

func InstalledFileDigestCommand(locator *core.TargetsTargetLocator, path, purpose string) core.CommandSpec {
	if windows, ok := targets.WindowsTargetOf(locator); ok && windows.Local() {
		return windows.WorkerCommand(core.SshTrafficClassControl, filepath.Dir(path), []string{"windows-store", "--operation", "digest", "--root", path}).WithPurpose(purpose)
	}
	if ssh := WindowsHost(locator); ssh != nil {
		path = windowsText(path)
		index := strings.LastIndex(path, `\`)
		if index < 0 {
			return core.SSHWindowsDirectCommandInHome(core.SshTrafficClassControl, ssh, nil).WithPurpose(purpose)
		}
		executable := windowsJoin(path[:index], "hel.exe")
		return targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, executable, []string{"windows-store", "--operation", "digest", "--root", path}).WithPurpose(purpose)
	}

	// Resolve at execution time: this plan is also built on controller event
	// loops, where probing the remote platform would block. Both tools print
	// the digest first, which is the contract the refresh gate consumes.
	return core.LocatorCommand(core.SshTrafficClassControl, locator,
		[]string{"sh", "-c", installedFileDigestScript, "mj-worker-digest", path}).WithPurpose(purpose)
}

func WorkerLaunchRefreshPlan(_ *core.TargetsTargetLocator, _ string, launch *core.WorkerLaunchConfig) (sessiontypes.WorkerLaunchRefreshPlan, error) {
	body, err := EncodeWorkerLaunchSettings(launch)
	if err != nil {
		return sessiontypes.WorkerLaunchRefreshPlan{}, fmt.Errorf("serialize worker launch config: %w", err)
	}
	return sessiontypes.WorkerLaunchRefreshPlan{Settings: body}, nil
}

// EncodeWorkerLaunchSettings produces the exact bytes sent to publication.
func EncodeWorkerLaunchSettings(launch *core.WorkerLaunchConfig) ([]byte, error) {
	return upgradeSerdeJSONPretty(launch)
}

func writeLaunchConfigCommand(locator *core.TargetsTargetLocator, installed string, body []byte) core.CommandSpec {
	if windows, ok := targets.WindowsTargetOf(locator); ok && windows.Local() {
		return windows.WorkerCommand(core.SshTrafficClassBulk, filepath.Dir(installed), []string{"write-private-file", "--path", installed, "--size", strconv.Itoa(len(body))}).WithSensitiveStdin(body)
	}
	if ssh := WindowsHost(locator); ssh != nil {
		installed = windowsText(installed)
		index := strings.LastIndex(installed, `\`)
		if index < 0 {
			return core.SSHWindowsDirectCommandInHome(core.SshTrafficClassBulk, ssh, nil).WithPurpose("invalid Windows launch config path")
		}
		executable := windowsJoin(installed[:index], "hel.exe")
		return targets.WindowsWorkerSubcommand(core.SshTrafficClassBulk, ssh, executable, []string{"write-private-file", "--path", installed, "--size", strconv.Itoa(len(body))}).WithSensitiveStdin(body)
	}

	stagedArg := core.JoinRemoteCommand([]string{installed + ".next"})
	installedArg := core.JoinRemoteCommand([]string{installed})
	script := fmt.Sprintf("export LC_ALL=C; umask 077; cat > %s && mv -f -- %s %s", stagedArg, stagedArg, installedArg)
	return core.LocatorCommand(core.SshTrafficClassBulk, locator, []string{"sh", "-c", script}).
		WithSensitiveStdin(body).WithWritesPathAt(locator, installed)
}

// WorkerBinaryRefreshPlan plans a refresh without resolving or hashing a
// worker binary. Both happen only after recovery has proved that the worker
// needs a restart. A nil refresh is Rust's None.
func WorkerBinaryRefreshPlan(locator *core.TargetsTargetLocator, sessionID string) (sessiontypes.WorkerBinaryRefresh, error) {
	workerRoot, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return nil, err
	}
	// Planning runs on controller event loops. Resolve and hash only in the
	// recovery task, for every target: even a local container can run a
	// foreign architecture, and an unavailable source must never silently
	// disable the binary refresh while installing a newer launch
	// configuration.
	var installedDigest core.CommandSpec
	if target, ok := targets.WindowsTargetOf(locator); !ok || !target.Local() {
		installedDigest = InstalledFileDigestCommand(locator, core.TextForSSH(locator.HostOS(), core.JoinForSSH(locator.HostOS(), workerRoot, workerBinaryName(locator))), "identify installed Mjolnir worker binary")
	}
	return sessiontypes.WorkerBinaryRefreshDeferred{Refresh: sessiontypes.DeferredWorkerBinaryRefresh{
		Locator: *locator, SessionID: sessionID, InstalledDigest: installedDigest,
	}}, nil
}

func workerBinaryName(locator *core.TargetsTargetLocator) string {
	if _, ok := targets.WindowsTargetOf(locator); ok {
		return "hel.exe"
	}
	return "hel"
}

// RefreshTargetWorkerBinaryIfStale refreshes a worker binary during
// recovery: pick the worker binary for the target's own architecture, and
// copy it over the installed one only when their digests differ. This runs
// inside the recovery task, where blocking target I/O is allowed; it must
// never be called from a UI/event loop.
//
// The digest gate is what stops a redeploy loop: once the right binary is
// installed, its digest matches the source and nothing is copied again,
// even though recovery may still restart the worker.
func RefreshTargetWorkerBinaryIfStale(executor core.CommandExecutor, refresh *sessiontypes.DeferredWorkerBinaryRefresh) error {
	worker, err := WorkerInstallForTarget(&refresh.Locator, executor)
	if err != nil {
		return fmt.Errorf("resolve the worker for the recovering target: %w", err)
	}
	host, ok := worker.(WorkerInstallHost)
	if !ok {
		// Relinking is cheap and idempotent; digests cannot tell an image's
		// worker from a host copy of the same build.
		if err := InstallWorkerBinary(executor, &refresh.Locator, refresh.SessionID, worker, "hel"); err != nil {
			return fmt.Errorf("link the image's Mjolnir worker: %w", err)
		}
		return nil
	}
	_, err = ReplaceTargetWorkerBinaryIfStale(executor, &refresh.Locator, refresh.SessionID, &refresh.InstalledDigest, host.Path)
	return err
}

// RefreshInstalledWorkerBinary copies the worker binary this controller
// would install for locator over the session's installed one, only when
// their digests differ. A parked session calls this before its worker
// starts again, so a daemon that was upgraded while it was parked
// starts it on the current build.
func RefreshInstalledWorkerBinary(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string) error {
	refresh, err := WorkerBinaryRefreshPlan(locator, sessionID)
	if err != nil {
		return err
	}
	deferred, ok := refresh.(sessiontypes.WorkerBinaryRefreshDeferred)
	if !ok {
		return errors.New("the worker binary refresh plan was not deferred")
	}
	return RefreshTargetWorkerBinaryIfStale(executor, &deferred.Refresh)
}

// ReplaceTargetWorkerBinaryIfStale copies source over the installed worker
// only when the installed digest differs from source's. Returns whether a
// copy ran. Split from the resolver above so the digest gate is testable
// without resolving a real worker binary for a target architecture.
func ReplaceTargetWorkerBinaryIfStale(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, installedDigest *core.CommandSpec, source string) (bool, error) {
	// Digest equality is meaningful only after the source matches this build.
	if target, ok := targets.WindowsTargetOf(locator); ok && target.Local() {
		expected, err := core.VerifiedWorkerBuildDigestCancelled(source, executor.CancellationRequested)
		if err != nil {
			return false, err
		}
		root, err := core.WorkerRoot(locator, sessionID)
		if err != nil {
			return false, err
		}
		digest, err := localWindowsFileDigest(filepath.Join(root, "hel.exe"), executor)
		if errors.Is(err, core.ErrOperationCancelled) {
			return false, err
		}
		if err == nil && strings.EqualFold(digest, expected) {
			return false, nil
		}
		if err := InstallWorkerBinary(executor, locator, sessionID, WorkerInstallHost{Path: source}, "hel"); err != nil {
			return false, fmt.Errorf("replace stale relay worker binary: %w", err)
		}
		return true, nil
	}
	if err := core.VerifyWorkerBuild(source); err != nil {
		return false, err
	}
	expected, err := core.WorkerExecutableDigest(source)
	if err != nil {
		return false, err
	}
	installed, err := executor.Execute(installedDigest)
	if err != nil {
		return false, fmt.Errorf("read the installed worker digest: %w", err)
	}
	fields := strings.Fields(lossyText(installed.Stdout))
	if installed.Status == 0 && len(fields) > 0 && strings.EqualFold(fields[0], expected) {
		return false, nil
	}
	if err := InstallWorkerBinary(executor, locator, sessionID, WorkerInstallHost{Path: source}, "hel"); err != nil {
		return false, fmt.Errorf("replace stale relay worker binary: %w", err)
	}
	return true, nil
}
