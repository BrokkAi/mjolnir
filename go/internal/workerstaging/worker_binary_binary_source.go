// Port of mj-worker-staging/src/worker_binary/binary_source.rs.

package workerstaging

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const (
	workerBinaryOverrideSource = "MJ_WORKER_BINARY"
	pinnedWorkerCacheSource    = "pinned worker cache"
)

// pinnedWorkerFileName is the name of a worker in the daemon's pinned cache.
// Windows can execute a pinned local worker directly, so its cache entry
// carries the executable extension there.
func pinnedWorkerFileName() string {
	if runtime.GOOS == "windows" {
		return "hel.exe"
	}
	return "hel"
}

// WorkerBinaryAvailability is where a worker binary can be had: a local
// file (WorkerBinaryAvailabilityLocal) or a download
// (WorkerBinaryAvailabilityRemote). Rust enum; the variants are comparable
// with ==.
//
//sumtype:decl
type WorkerBinaryAvailability interface {
	isWorkerBinaryAvailability()
}

type WorkerBinaryAvailabilityLocal struct {
	Path   string
	Source string
}

type WorkerBinaryAvailabilityRemote struct {
	URL    string
	SHA256 string
	Triple string
}

func (WorkerBinaryAvailabilityLocal) isWorkerBinaryAvailability()  {}
func (WorkerBinaryAvailabilityRemote) isWorkerBinaryAvailability() {}

// WorkerBinarySourceSnapshot is the sources captured before the daemon
// starts its managers and coordinators.
//
// Local sources are copied into an immutable, content-addressed cache
// during capture. Remote sources retain only their URL, digest, and target
// triple; the network fetch still happens when a target is provisioned.
type WorkerBinarySourceSnapshot struct {
	cacheRoot string
	Entries   map[WorkerBinarySourceKey]WorkerBinarySourceResult
}

// WorkerBinarySourceKey is Rust's (architecture, requirement) entry key.
type WorkerBinarySourceKey struct {
	Arch        string
	Requirement WorkerBinaryRequirement
}

// WorkerBinarySourceResult is Rust's `Result<WorkerBinaryAvailability,
// String>`: Availability is nil when the source was unavailable, and Error
// then says why.
type WorkerBinarySourceResult struct {
	Availability WorkerBinaryAvailability
	Error        string
}

// WorkerBinarySourcesCell publishes immutable snapshots of the daemon's pins.
type WorkerBinarySourcesCell struct {
	snapshot atomic.Pointer[WorkerBinarySourceSnapshot]
}

// Get is the snapshot, nil before one is set.
func (c *WorkerBinarySourcesCell) Get() *WorkerBinarySourceSnapshot { return c.snapshot.Load() }

// Set stores snapshot unless one is already set; false when it was.
func (c *WorkerBinarySourcesCell) Set(snapshot *WorkerBinarySourceSnapshot) bool {
	return c.snapshot.CompareAndSwap(nil, snapshot)
}

// fill stores candidate for key unless the key already holds a build, which
// then wins. Each key is written at most once: a populated entry never
// changes, so an operation prepared against it keeps using the same build.
func (c *WorkerBinarySourcesCell) fill(key WorkerBinarySourceKey, candidate WorkerBinaryAvailability) (WorkerBinaryAvailability, bool) {
	for {
		snapshot := c.Get()
		if existing := snapshot.Entries[key].Availability; existing != nil {
			return existing, false
		}
		next := *snapshot
		next.Entries = maps.Clone(snapshot.Entries)
		if next.Entries == nil {
			next.Entries = make(map[WorkerBinarySourceKey]WorkerBinarySourceResult)
		}
		next.Entries[key] = WorkerBinarySourceResult{Availability: candidate}
		if c.snapshot.CompareAndSwap(snapshot, &next) {
			return candidate, true
		}
	}
}

// PinnedWorkerBinarySources is Rust's PINNED_WORKER_BINARY_SOURCES.
var PinnedWorkerBinarySources WorkerBinarySourcesCell

func PackagedWorkerBinaryPath(directory, triple string) string {
	return pathJoin(directory, "mj-worker-"+triple)
}

// RunningExecutableFileName: Linux exposes an unlinked running executable
// through `/proc` with a ` (deleted)` suffix. os.Executable preserves that
// suffix, but it is not part of the executable's real file name and must not
// leak into sibling lookup after `cargo` or a package upgrade replaces the
// controller. False when controller has no file name.
func RunningExecutableFileName(controller string) (string, bool) {
	name, ok := pathFileName(controller)
	if !ok {
		return "", false
	}
	if runtime.GOOS == "linux" {
		if trimmed, deleted := strings.CutSuffix(name, " (deleted)"); deleted {
			return trimmed, true
		}
	}
	return name, true
}

// WorkerSiblingNames is the file names a worker binary may carry when it
// sits beside the controller or in a development sibling directory. The
// controller's own file name comes first (after the 2.0 rename that is
// `mj`), then the legacy `hel` name that older packages shipped, so both
// resolve without hardcoding one.
func WorkerSiblingNames(controller string) []string {
	var names []string
	if own, ok := RunningExecutableFileName(controller); ok {
		names = append(names, own)
	}
	if !slices.Contains(names, "hel") {
		names = append(names, "hel")
	}
	return names
}

// nativeWorkerName is the file name of the worker built or packaged for this
// machine beside `mj`: `mj-worker`, or `mj-worker.exe` on Windows, as
// go/scripts/build.sh writes it into go/bin and the release archive carries
// it.
func nativeWorkerName() string {
	if runtime.GOOS == "windows" {
		return "mj-worker.exe"
	}
	return "mj-worker"
}

// SelectNativeWorker: a local-bare session runs on the controller host, so
// it may use the native worker built or packaged beside `mj`. Managed
// targets never consider this name because a macOS, glibc or Windows binary
// is not portable into Linux targets. False when there is none.
func SelectNativeWorker(controller string, isFile func(path string) bool) (path string, source string, ok bool) {
	directory, ok := pathParent(controller)
	if !ok {
		return "", "", false
	}
	worker := pathJoin(directory, nativeWorkerName())
	if isFile(worker) {
		return worker, "native worker beside mj", true
	}
	return "", "", false
}

// SelectSiblingWorker chooses a worker binary that ships beside the
// controller or in a development musl sibling directory. isFile probes the
// filesystem; tests pass a hand-written probe. The static musl sibling is
// probed before the worker in the controller's own directory, because in a
// development checkout that same-directory candidate resolves to the
// controller itself, whose glibc may be newer than the target's. False when
// there is none.
func SelectSiblingWorker(controller, triple string, isFile func(path string) bool) (path string, source string, ok bool) {
	directory, ok := pathParent(controller)
	if !ok {
		return "", "", false
	}
	type candidate struct{ path, source string }
	if strings.HasSuffix(triple, "-pc-windows-msvc") {
		// A Windows worker is its own `.exe`. The controller's own file names
		// below are POSIX executables and must never stand in for it.
		candidates := []candidate{{pathJoin(directory, "mj-worker-"+triple+".exe"), "beside the mj binary"}}
		profile, hasProfile := pathFileName(directory)
		targetDir, hasTargetDir := pathParent(directory)
		if hasProfile && hasTargetDir {
			candidates = append(candidates, candidate{pathJoin(targetDir, triple, profile, "mj-worker.exe"), "development Windows worker"})
		}
		for _, c := range candidates {
			if isFile(c.path) {
				return c.path, c.source, true
			}
		}
		return "", "", false
	}
	names := WorkerSiblingNames(controller)
	// Packaged worker beside the controller, named for the target triple.
	candidates := []candidate{{PackagedWorkerBinaryPath(directory, triple), "beside the mj binary"}}
	darwin := strings.HasSuffix(triple, "-apple-darwin")
	if darwin {
		candidates = append(candidates, candidate{
			PackagedWorkerBinaryPath(directory, "universal-apple-darwin"), "universal Darwin worker beside mj",
		})
	}
	// Development checkout: a controller at target/<profile>/<name> finds its
	// musl sibling at target/<triple>/<profile>/<name>. The static build is
	// preferred because the target's glibc may be older than the host's, so
	// it is probed before the same-directory worker (which is the controller
	// itself in a development checkout).
	profile, hasProfile := pathFileName(directory)
	targetDir, hasTargetDir := pathParent(directory)
	if hasProfile && hasTargetDir {
		candidates = append(candidates,
			candidate{pathJoin(targetDir, "worker", triple, profile, "mj-worker"), "isolated development musl worker"},
			candidate{pathJoin(targetDir, triple, profile, "mj-worker"), "development musl worker"})
		for _, name := range names {
			candidates = append(candidates, candidate{pathJoin(targetDir, triple, profile, name), "development musl sibling"})
		}
	}
	// A legacy package may put an `hel`-named worker beside an `mj`
	// controller. Never select the controller's own same-directory path: on
	// glibc Linux that is not a portable worker, and after an upgrade it is
	// the replacement controller rather than the still-running executable.
	controllerName, hasControllerName := RunningExecutableFileName(controller)
	if !darwin {
		for _, name := range names {
			if hasControllerName && name == controllerName {
				continue
			}
			candidates = append(candidates, candidate{pathJoin(directory, name), "beside the running executable"})
		}
	}
	for _, candidate := range candidates {
		if isFile(candidate.path) {
			return candidate.path, candidate.source, true
		}
	}
	return "", "", false
}

// WorkerBinaryRequirement is the kind of worker a target needs. The values
// are the Rust variant names, which messages print with `{:?}`.
type WorkerBinaryRequirement string

const (
	WorkerBinaryRequirementPortableLinux WorkerBinaryRequirement = "PortableLinux"
	WorkerBinaryRequirementDarwin        WorkerBinaryRequirement = "Darwin"
	// WorkerBinaryRequirementWindows is `mj-worker.exe` for a Windows SSH
	// host, installed there as `hel.exe`.
	WorkerBinaryRequirementWindows   WorkerBinaryRequirement = "Windows"
	WorkerBinaryRequirementLocalHost WorkerBinaryRequirement = "LocalHost"
)

// WorkerBinaryRequirementForOs is Rust's `WorkerBinaryRequirement::for_os`.
func WorkerBinaryRequirementForOs(os targets.TargetOs) WorkerBinaryRequirement {
	switch os {
	case targets.TargetOsLinux:
		return WorkerBinaryRequirementPortableLinux
	case targets.TargetOsDarwin:
		return WorkerBinaryRequirementDarwin
	case targets.TargetOsWindows:
		return WorkerBinaryRequirementWindows
	}
	panic(fmt.Sprintf("unclassified target os %d", os))
}

func (r WorkerBinaryRequirement) Triple(arch string) string {
	switch {
	case r == WorkerBinaryRequirementDarwin:
		return arch + "-apple-darwin"
	case r == WorkerBinaryRequirementWindows:
		return arch + "-pc-windows-msvc"
	case r == WorkerBinaryRequirementLocalHost && runtime.GOOS == "darwin":
		return arch + "-apple-darwin"
	case r == WorkerBinaryRequirementLocalHost && runtime.GOOS == "windows":
		return arch + "-pc-windows-msvc"
	}
	return arch + "-unknown-linux-musl"
}

// WorkerBinarySourceSnapshotCapture is Rust's
// `WorkerBinarySourceSnapshot::capture`: resolve and pin every source the
// daemon may use.
//
// Resolution runs per source on its own goroutine, and each distinct local
// file is pinned on its own goroutine, so one slow disk read does not queue
// the others behind it. resolve may therefore be called concurrently.
func WorkerBinarySourceSnapshotCapture(cacheRoot string, resolve func(arch string, requirement WorkerBinaryRequirement) (WorkerBinaryAvailability, error)) *WorkerBinarySourceSnapshot {
	architectures := []WorkerBinarySourceKey{
		{rustArch(), WorkerBinaryRequirementLocalHost},
		{"x86_64", WorkerBinaryRequirementPortableLinux},
		{"aarch64", WorkerBinaryRequirementPortableLinux},
		{"x86_64", WorkerBinaryRequirementDarwin},
		{"aarch64", WorkerBinaryRequirementDarwin},
		{"x86_64", WorkerBinaryRequirementWindows},
		{"aarch64", WorkerBinaryRequirementWindows},
	}
	type resolution struct {
		availability WorkerBinaryAvailability
		err          error
		elapsed      time.Duration
	}
	resolved := make([]resolution, len(architectures))
	var group sync.WaitGroup
	for index, key := range architectures {
		group.Go(func() {
			defer func() {
				if p := async.CapturePanic(recover()); p != nil {
					slog.Error("resolving worker source panicked", "arch", key.Arch, "requirement", key.Requirement, "panic", p.Error(), "stack", p.Stack)
					resolved[index] = resolution{err: fmt.Errorf(
						"resolving the worker source for %s (%s) panicked", key.Arch, key.Requirement)}
				}
			}()
			started := time.Now()
			availability, err := resolve(key.Arch, key.Requirement)
			resolved[index] = resolution{availability, err, time.Since(started)}
		})
	}
	group.Wait()

	// Warm URL pins are checked alongside local pins before publishing the
	// snapshot. Cold pins are still downloaded only when first needed.
	type remotePin struct {
		digest string
		err    error
	}
	var remotePins []remotePin
	for _, result := range resolved {
		remote, ok := result.availability.(WorkerBinaryAvailabilityRemote)
		if !ok || result.err != nil {
			continue
		}
		digest := strings.ToLower(remote.SHA256)
		seen := false
		for _, pin := range remotePins {
			if pin.digest == digest {
				seen = true
				break
			}
		}
		if !seen {
			remotePins = append(remotePins, remotePin{digest: digest})
		}
	}
	for index := range remotePins {
		group.Go(func() {
			remotePins[index].err = verifyWarmRemoteWorker(cacheRoot, remotePins[index].digest)
		})
	}

	var uniquePaths []string
	for _, result := range resolved {
		if local, ok := result.availability.(WorkerBinaryAvailabilityLocal); ok && result.err == nil &&
			!slices.Contains(uniquePaths, local.Path) {
			uniquePaths = append(uniquePaths, local.Path)
		}
	}
	type pin struct {
		cached  string
		err     error
		elapsed time.Duration
	}
	pins := make([]pin, len(uniquePaths))
	for index, path := range uniquePaths {
		group.Go(func() {
			defer func() {
				if p := async.CapturePanic(recover()); p != nil {
					slog.Error("pinning worker source panicked", "path", path, "panic", p.Error(), "stack", p.Stack)
					pins[index] = pin{err: fmt.Errorf("pinning %s panicked", path)}
				}
			}()
			started := time.Now()
			cached, err := CopyWorkerSourceToCache(path, cacheRoot)
			pins[index] = pin{cached, err, time.Since(started)}
		})
	}
	group.Wait()
	remoteErrors := make(map[string]error, len(remotePins))
	for _, pin := range remotePins {
		remoteErrors[pin.digest] = pin.err
	}
	pinnedPaths := map[string]pin{}
	for index, path := range uniquePaths {
		pinnedPaths[path] = pins[index]
	}

	entries := map[WorkerBinarySourceKey]WorkerBinarySourceResult{}
	for index, key := range architectures {
		result := resolved[index]
		arch, requirement := key.Arch, key.Requirement
		var pinned WorkerBinarySourceResult
		switch availability := result.availability.(type) {
		case WorkerBinaryAvailabilityLocal:
			if result.err != nil {
				break
			}
			outcome := pinnedPaths[availability.Path]
			if outcome.err == nil {
				if availability.Source != workerBinaryOverrideSource && availability.Source != pinnedWorkerCacheSource {
					recordBuildPin(cacheRoot, core.WorkerBuildID(), arch, requirement, outcome.cached)
				}
				slog.Info("worker source selected", "triple", requirement.Triple(arch), "source", availability.Source,
					"path", logDisplay(availability.Path), "pinned", logDisplay(outcome.cached), "build", core.WorkerBuildID(),
					"resolve_ms", result.elapsed.Milliseconds(), "pin_ms", outcome.elapsed.Milliseconds())
				pinned = WorkerBinarySourceResult{Availability: WorkerBinaryAvailabilityLocal{Path: outcome.cached, Source: availability.Source}}
			} else {
				message := fmt.Sprintf("pin worker source %s for %s (%s): %s", availability.Path, arch, requirement, outcome.err)
				slog.Warn("worker source unavailable", "arch", arch, "requirement", string(requirement), "error", message)
				pinned = WorkerBinarySourceResult{Error: message}
			}
		case WorkerBinaryAvailabilityRemote:
			if result.err != nil {
				break
			}
			if err := remoteErrors[strings.ToLower(availability.SHA256)]; err != nil {
				pinned = WorkerBinarySourceResult{Error: err.Error()}
				break
			}
			slog.Info("worker source selected", "triple", availability.Triple, "source", "MJ_WORKER_URL",
				"url", availability.URL, "sha256", availability.SHA256, "build", core.WorkerBuildID())
			pinned = WorkerBinarySourceResult{Availability: availability}
		}
		if result.err != nil {
			message := result.err.Error()
			slog.Debug("worker source was unavailable when the daemon started",
				"arch", arch, "requirement", string(requirement), "error", message)
			pinned = WorkerBinarySourceResult{Error: message}
		} else if pinned.Availability == nil && pinned.Error == "" {
			pinned = WorkerBinarySourceResult{Error: "no worker source"}
		}
		entries[key] = pinned
	}
	return &WorkerBinarySourceSnapshot{cacheRoot: cacheRoot, Entries: entries}
}

func (s *WorkerBinarySourceSnapshot) Resolve(arch string, requirement WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
	source, ok := s.Entries[WorkerBinarySourceKey{Arch: arch, Requirement: requirement}]
	if !ok {
		return nil, fmt.Errorf("worker source for %s (%s) was not captured when the daemon started", arch, requirement)
	}
	if source.Availability == nil {
		return nil, fmt.Errorf("worker source for %s (%s) was unavailable when the daemon started: %s", arch, requirement, source.Error)
	}
	if local, ok := source.Availability.(WorkerBinaryAvailabilityLocal); ok {
		if err := VerifyWorkerBuildIndexed(s.cacheRoot, local.Path); err != nil {
			slog.Warn("rejecting pinned worker source", "path", local.Path, "error", err.Error())
			return nil, err
		}
	}
	return source.Availability, nil
}

// PinWorkerBinarySources captures the worker sources used by this daemon
// before its asynchronous managers start. Missing sources are retained as
// per-architecture errors so an unused architecture does not prevent daemon
// startup.
func PinWorkerBinarySources() error {
	if PinnedWorkerBinarySources.Get() != nil {
		return nil
	}
	started := time.Now()
	snapshot, err := captureWorkerBinarySources()
	if err != nil {
		return err
	}
	slog.Info("worker sources pinned", "elapsed_ms", time.Since(started).Milliseconds())
	// Before the snapshot is published, so nothing in this daemon can resolve
	// a path the collection is about to remove.
	collectPinnedWorkersReporting(snapshot)
	// The daemon boot path calls this once. If a second caller races it, keep
	// the first complete snapshot and never replace paths it may already use.
	PinnedWorkerBinarySources.Set(snapshot)
	return nil
}

// WarmWorkerBinarySources verifies and pins this build's worker sources
// into the shared cache without keeping the snapshot, so the daemon this
// build starts next finds every source already indexed.
//
// A client replacing the daemon runs this while the old daemon drains: the
// copying and hashing a new build needs then happens beside the handoff
// instead of on the new daemon's startup path. The cache is
// content-addressed and published atomically without replacing anything,
// so the old daemon's pins are unaffected. Startup still captures the
// sources itself and stays the only owner of the pinned snapshot.
func WarmWorkerBinarySources() error {
	_, err := captureWorkerBinarySources()
	return err
}

func captureWorkerBinarySources() (*WorkerBinarySourceSnapshot, error) {
	current, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve Mjolnir controller binary: %w", rustIOError(err))
	}
	cacheRoot := core.CurrentDataLayout().PinnedWorkersDir()
	shared, err := pinnedCacheUseShared(context.Background(), cacheRoot)
	if err != nil {
		return nil, err
	}
	defer shared.drop()
	return WorkerBinarySourceSnapshotCapture(cacheRoot, func(arch string, requirement WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
		var probe workerFileProbe
		return probe.resolve(arch, requirement, current,
			func(path string) error { return VerifyWorkerBuildIndexed(cacheRoot, path) }, cacheRoot)
	}), nil
}

const (
	pinnedCacheLock  = ".lock"
	pinnedCacheIndex = "index"
)

// pinnedCacheUse is a hold on the pinned worker cache.
//
// Every process that reads, copies or downloads into the cache holds it
// shared; collection holds it exclusively. Collection therefore never runs
// while another process is choosing or publishing a pin, and a staging file
// it finds while holding the lock has no writer.
type pinnedCacheUse struct {
	lock *core.FileLock
	file *os.File
}

func openPinnedCacheLock(cacheRoot string) (*os.File, error) {
	if err := os.MkdirAll(cacheRoot, 0o777); err != nil {
		return nil, fmt.Errorf("create pinned worker cache %s: %w", cacheRoot, rustIOError(err))
	}
	path := pathJoin(cacheRoot, pinnedCacheLock)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return nil, fmt.Errorf("open pinned worker cache lock %s: %w", path, rustIOError(err))
	}
	return file, nil
}

func pinnedCacheUseShared(ctx context.Context, cacheRoot string) (*pinnedCacheUse, error) {
	file, err := openPinnedCacheLock(cacheRoot)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			file.Close() //nolint:errcheck // no lock was acquired
			return nil, err
		}
		locked, err := core.TryLockFile(file, true)
		if err != nil {
			file.Close() //nolint:errcheck // no lock was acquired
			return nil, fmt.Errorf("lock the pinned worker cache for use: %w", rustIOError(err))
		}
		if locked {
			return &pinnedCacheUse{lock: core.NewFileLock(file), file: file}, nil
		}
		// Match the backoff used by core's cancellable file lock.
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			file.Close() //nolint:errcheck // no lock was acquired
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// pinnedCacheUseExclusive is the exclusive hold, or nil while another process
// uses the cache.
func pinnedCacheUseExclusive(cacheRoot string) (*pinnedCacheUse, error) {
	file, err := openPinnedCacheLock(cacheRoot)
	if err != nil {
		return nil, err
	}
	locked, err := core.TryLockFile(file, false)
	if err != nil {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, fmt.Errorf("lock the pinned worker cache for collection: %w", rustIOError(err))
	}
	if !locked {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, nil
	}
	return &pinnedCacheUse{lock: core.NewFileLock(file), file: file}, nil
}

// drop releases the hold (Rust's Drop for the owned FileLock and its file).
func (u *pinnedCacheUse) drop() {
	u.lock.Drop()
	u.file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
}

// logDisplay is a log field value written as Rust's tracing writes a `%`
// (Display) field: as it is. A plain string field is written quoted and
// escaped, which doubles every backslash of a Windows path.
type logDisplay string

func (d logDisplay) String() string { return string(d) }

func isWorkerDigest(name string) bool {
	if len(name) != 64 {
		return false
	}
	for index := 0; index < len(name); index++ {
		if c := name[index]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// snapshotDigests is the cache digests a snapshot uses.
func snapshotDigests(snapshot *WorkerBinarySourceSnapshot) map[string]struct{} {
	digests := map[string]struct{}{}
	for _, entry := range snapshot.Entries {
		switch availability := entry.Availability.(type) {
		case WorkerBinaryAvailabilityLocal:
			directory, ok := pathParent(availability.Path)
			if !ok {
				continue
			}
			parent, ok := pathParent(directory)
			if !ok || !slices.Equal(pathComponents(parent), pathComponents(snapshot.cacheRoot)) {
				continue
			}
			if name, ok := pathFileName(directory); ok && utf8.ValidString(name) {
				digests[name] = struct{}{}
			}
		// A remote source is downloaded into the cache under its digest.
		case WorkerBinaryAvailabilityRemote:
			digests[core.ASCIILowercase(availability.SHA256)] = struct{}{}
		}
	}
	return digests
}

func collectPinnedWorkersReporting(snapshot *WorkerBinarySourceSnapshot) {
	started := time.Now()
	collected, err := collectPinnedWorkers(snapshot.cacheRoot, snapshotDigests(snapshot))
	switch {
	case err != nil:
		slog.Warn("could not collect unused pinned workers", "error", err.Error())
	case collected != nil:
		slog.Info("collected unused pinned workers",
			"removed", collected.removed,
			"freed_bytes", collected.freedBytes,
			"index_entries_removed", collected.indexEntriesRemoved,
			"elapsed_ms", time.Since(started).Milliseconds())
	default:
		slog.Info("another process is using the pinned worker cache; the next daemon start collects it")
	}
}

type collectedPins struct {
	removed             int
	freedBytes          uint64
	indexEntriesRemoved int
}

// collectPinnedWorkers removes every pinned worker that keep does not name,
// with the index entries that point at them and staging files left by
// interrupted copies.
//
// Pinning happens on every daemon start, so without this the cache grows by a
// worker per build for as long as the machine runs Mjolnir. The starting
// daemon is the only process that serves from the cache, and it keeps the
// pins its snapshot uses; earlier daemons have exited. A process still
// pinning holds the cache shared, and collection then skips this start
// rather than wait. Session workers run from their own copies in the worker
// store, so removing a pin never removes a running worker; a pin hardlinked
// elsewhere is kept anyway, since removing it frees nothing.
//
// The result is nil when another process uses the cache (Rust's `None`).
func collectPinnedWorkers(cacheRoot string, keep map[string]struct{}) (*collectedPins, error) {
	if info, err := os.Stat(cacheRoot); err != nil || !info.IsDir() {
		return &collectedPins{}, nil
	}
	exclusive, err := pinnedCacheUseExclusive(cacheRoot)
	if err != nil {
		return nil, err
	}
	if exclusive == nil {
		return nil, nil
	}
	defer exclusive.drop()
	collected := &collectedPins{}
	entries, listErr := os.ReadDir(cacheRoot)
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) {
			continue
		}
		path := pathJoin(cacheRoot, name)
		var removal error
		_, kept := keep[name]
		if strings.HasPrefix(name, ".tmp") {
			// A staging file whose writer is gone: every writer holds the
			// cache shared, and collection holds it exclusively.
			removal = removePath(path)
		} else if isWorkerDigest(name) && !kept {
			size, linked, err := unsharedPinSize(pathJoin(path, pinnedWorkerFileName()))
			switch {
			case err != nil:
				removal = err
			case linked:
			default:
				if removal = removePath(path); removal == nil {
					collected.removed++
					collected.freedBytes += size
				}
			}
		}
		if removal != nil {
			slog.Warn("could not remove a pinned worker", "path", path, "error", removal.Error())
		}
	}
	if listErr != nil {
		return nil, fmt.Errorf("list pinned worker cache %s: %w", cacheRoot, rustIOError(listErr))
	}
	collected.indexEntriesRemoved, err = prunePinIndex(pathJoin(cacheRoot, pinnedCacheIndex), cacheRoot)
	if err != nil {
		return nil, err
	}
	return collected, nil
}

// unsharedPinSize is the size of a pin that only the cache links; linked is
// true for one linked elsewhere as well (Rust's `None`). A digest directory
// without its worker counts as empty.
func unsharedPinSize(worker string) (size uint64, linked bool, err error) {
	info, err := os.Lstat(worker)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("stat %s: %w", worker, rustIOError(err))
	}
	if linkedElsewhere(info) {
		return 0, true, nil
	}
	return uint64(info.Size()), false, nil
}

func removePath(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return rustIOError(err)
	}
	if info.IsDir() {
		err = os.RemoveAll(path)
	} else {
		err = os.Remove(path)
	}
	if err != nil {
		return fmt.Errorf("remove %s: %w", path, rustIOError(err))
	}
	return nil
}

// prunePinIndex removes index entries whose pinned worker is gone, and
// staging files.
func prunePinIndex(index, cacheRoot string) (int, error) {
	entries, err := os.ReadDir(index)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		path := pathJoin(index, name)
		live := utf8.ValidString(name) && !strings.HasPrefix(name, ".tmp")
		if live {
			content, readErr := os.ReadFile(path)
			if readErr == nil && utf8.Valid(content) {
				digest := strings.TrimSpace(string(content))
				live = isWorkerDigest(digest) && isFile(pathJoin(cacheRoot, digest, pinnedWorkerFileName()))
			} else {
				live = false
			}
		}
		if live {
			continue
		}
		if err := removePath(path); err != nil {
			slog.Warn("could not remove a pinned worker index entry", "path", path, "error", err.Error())
		} else {
			removed++
		}
	}
	if err != nil {
		return 0, fmt.Errorf("list %s: %w", index, rustIOError(err))
	}
	return removed, nil
}

// buildPinEntry is the index entry that names the pinned worker of one
// build, architecture and requirement.
func buildPinEntry(cacheRoot, buildID, arch string, requirement WorkerBinaryRequirement) string {
	key := sha256.New()
	key.Write([]byte("by-build\x00"))
	key.Write([]byte(buildID))
	key.Write([]byte{0})
	key.Write([]byte(arch))
	key.Write([]byte{0})
	var requirementKey string
	switch requirement {
	case WorkerBinaryRequirementLocalHost:
		key.Write([]byte("local-host\x00"))
		requirementKey = rustOS()
	case WorkerBinaryRequirementPortableLinux:
		requirementKey = "portable-linux"
	case WorkerBinaryRequirementDarwin:
		requirementKey = "darwin"
	case WorkerBinaryRequirementWindows:
		requirementKey = "windows"
	}
	key.Write([]byte(requirementKey))
	return pathJoin(cacheRoot, pinnedCacheIndex, core.LowerHex(key.Sum(nil)))
}

// recordBuildPin indexes pinned as this build's worker for arch and
// requirement, so a daemon of this build can still find it once the
// installed worker has been replaced by a newer build.
func recordBuildPin(cacheRoot, buildID, arch string, requirement WorkerBinaryRequirement, pinned string) {
	write := func() error {
		parent, ok := pathParent(pinned)
		if !ok {
			return errors.New("pinned worker has no digest directory")
		}
		digest, ok := pathFileName(parent)
		if !ok {
			return errors.New("pinned worker has no digest directory")
		}
		entry := buildPinEntry(cacheRoot, buildID, arch, requirement)
		directory, _ := pathParent(entry)
		if err := os.MkdirAll(directory, 0o777); err != nil {
			return err
		}
		staged, err := os.CreateTemp(directory, ".tmp")
		if err != nil {
			return err
		}
		defer core.RemoveLeftover(staged.Name(), core.LeftoverScratch)
		if _, err := staged.WriteString(digest); err != nil {
			staged.Close() //nolint:errcheck // already failing; the earlier error is reported
			return err
		}
		if err := staged.Close(); err != nil {
			return err
		}
		return os.Rename(staged.Name(), entry)
	}
	if err := write(); err != nil {
		slog.Warn("could not record build-target worker pin", "error", rustIOError(err).Error())
	}
}

// lookupBuildPinnedWorker is the pinned worker this build recorded for arch
// and requirement, when it is still present, passes verify and still has the
// digest it was pinned under. I/O failures are distinct from stale pins.
func lookupBuildPinnedWorker(cacheRoot, buildID, arch string, requirement WorkerBinaryRequirement, isFile func(path string) bool, verify func(path string) error) (string, bool, error) {
	lookup := func() (string, bool, error) {
		recorded, err := os.ReadFile(buildPinEntry(cacheRoot, buildID, arch, requirement))
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("read build-target worker pin: %w", err)
		}
		digest := strings.TrimSpace(string(recorded))
		valid := len(digest) == 64
		for index := 0; valid && index < len(digest); index++ {
			b := digest[index]
			valid = b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
		}
		if !valid {
			return "", false, errors.New("invalid build-target worker digest")
		}
		pinned := pathJoin(cacheRoot, digest, pinnedWorkerFileName())
		if !isFile(pinned) {
			return "", false, fmt.Errorf("pinned worker is missing: %s", pinned)
		}
		if err := verify(pinned); err != nil {
			return "", false, err
		}
		actual, err := core.WorkerExecutableDigest(pinned)
		if err != nil {
			return "", false, err
		}
		if actual != digest {
			return "", false, fmt.Errorf("pinned worker checksum mismatch: %s", pinned)
		}
		return pinned, true, nil
	}
	path, ok, err := lookup()
	if err != nil {
		if workerIOFailure(err) {
			return "", false, err
		}
		slog.Warn("could not use build-target worker pin", "error", err.Error(), "build_id", buildID,
			"arch", arch, "requirement", string(requirement))
		return "", false, nil
	}
	return path, ok, nil
}

// indexEntryPath is the cached record of a source file this daemon already
// verified and pinned.
//
// The key covers the build id and the source's path, size, mtime, inode
// and ctime, so a rebuilt or replaced file misses. The value is the digest
// of the pinned copy. The index only saves work: deleting it makes the next
// start read, verify and hash every source again. False when the source
// cannot be read.
func indexEntryPath(cacheRoot, source string) (string, bool) {
	info, err := os.Stat(source)
	if err != nil {
		return "", false
	}
	key := sha256.New()
	key.Write([]byte(core.WorkerBuildID()))
	key.Write([]byte{0})
	key.Write([]byte(source))
	key.Write(binary.LittleEndian.AppendUint64(nil, uint64(info.Size())))
	if !indexFileIdentity(key, info) {
		return "", false
	}
	return pathJoin(cacheRoot, pinnedCacheIndex, core.LowerHex(key.Sum(nil))), true
}

// IndexedPinnedWorker is the pinned copy of source if the index says this
// exact file was already pinned and the copy is still present with the
// same length.
func IndexedPinnedWorker(cacheRoot, source string) (string, bool) {
	entry, ok := indexEntryPath(cacheRoot, source)
	if !ok {
		return "", false
	}
	recorded, err := os.ReadFile(entry)
	if err != nil {
		return "", false
	}
	digest := strings.TrimSpace(string(recorded))
	if len(digest) != 64 {
		return "", false
	}
	for index := 0; index < len(digest); index++ {
		b := digest[index]
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F') {
			return "", false
		}
	}
	pinned := pathJoin(cacheRoot, digest, pinnedWorkerFileName())
	sourceInfo, err := os.Stat(source)
	if err != nil {
		return "", false
	}
	pinnedInfo, err := os.Stat(pinned)
	if err != nil || pinnedInfo.Size() != sourceInfo.Size() {
		return "", false
	}
	return pinned, true
}

func recordIndexedPin(cacheRoot, source, digest string) {
	entry, ok := indexEntryPath(cacheRoot, source)
	if !ok {
		return
	}
	// Best effort: a missing entry only costs a re-hash on the next start.
	write := func() error {
		directory, _ := pathParent(entry)
		if err := os.MkdirAll(directory, 0o777); err != nil {
			return err
		}
		staged, err := os.CreateTemp(directory, ".tmp")
		if err != nil {
			return err
		}
		defer core.RemoveLeftover(staged.Name(), core.LeftoverScratch)
		if _, err := staged.WriteString(digest); err != nil {
			staged.Close() //nolint:errcheck // already failing; the earlier error is reported
			return err
		}
		if err := staged.Close(); err != nil {
			return err
		}
		return os.Rename(staged.Name(), entry)
	}
	if err := write(); err != nil {
		slog.Debug("could not index a pinned worker", "source", source, "error", rustIOError(err).Error())
	}
}

// VerifyWorkerBuildIndexed is core.VerifyWorkerBuild, skipped for a file
// the index already knows: the same path, size, mtime, inode and ctime were
// verified against this build and pinned before. Anything else is read and
// checked in full.
func VerifyWorkerBuildIndexed(cacheRoot, path string) error {
	if _, ok := IndexedPinnedWorker(cacheRoot, path); ok {
		return nil
	}
	return core.VerifyWorkerBuild(path)
}

func CopyWorkerSourceToCache(source, cacheRoot string) (string, error) {
	if pinned, ok := IndexedPinnedWorker(cacheRoot, source); ok {
		return pinned, nil
	}
	if err := os.MkdirAll(cacheRoot, 0o777); err != nil {
		return "", fmt.Errorf("create pinned worker cache %s: %w", cacheRoot, rustIOError(err))
	}
	input, err := os.Open(source)
	if err != nil {
		return "", fmt.Errorf("open worker source %s: %w", source, rustIOError(err))
	}
	defer input.Close() //nolint:errcheck // read-only handle
	info, err := input.Stat()
	if err != nil {
		return "", fmt.Errorf("stat worker source %s: %w", source, rustIOError(err))
	}
	temporary, err := os.CreateTemp(cacheRoot, ".tmp")
	if err != nil {
		return "", fmt.Errorf("create pinned worker staging file %s: %w", cacheRoot, rustIOError(err))
	}
	discard := func() {
		temporary.Close() //nolint:errcheck // already failing; the earlier error is reported
		core.RemoveLeftover(temporary.Name(), core.LeftoverScratch)
	}
	digest := sha256.New()
	buffer := make([]byte, 128*1024)
	for {
		count, err := input.Read(buffer)
		if count > 0 {
			if _, err := temporary.Write(buffer[:count]); err != nil {
				discard()
				return "", fmt.Errorf("copy worker source %s: %w", source, rustIOError(err))
			}
			digest.Write(buffer[:count])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			discard()
			return "", fmt.Errorf("read worker source %s: %w", source, rustIOError(err))
		}
	}
	if err := temporary.Sync(); err != nil {
		discard()
		return "", fmt.Errorf("flush pinned worker source %s: %w", source, rustIOError(err))
	}
	if err := os.Chmod(temporary.Name(), info.Mode().Perm()); err != nil {
		discard()
		return "", fmt.Errorf("preserve permissions for %s: %w", source, rustIOError(err))
	}
	sum := core.LowerHex(digest.Sum(nil))
	pinned, err := PublishCachedWorker(temporary, cacheRoot, sum)
	if err != nil {
		return "", err
	}
	recordIndexedPin(cacheRoot, source, sum)
	// The daemon resolves this verified copy repeatedly. Index its own file
	// identity too, so an unchanged pin needs no executable scan while a
	// removed or modified copy still misses and is verified again.
	recordIndexedPin(cacheRoot, pinned, sum)
	return pinned, nil
}

// PublishCachedWorker publishes one immutable cache artifact from
// temporary, a file created in cacheRoot (Rust: tempfile::NamedTempFile).
// It takes ownership of temporary: the file is closed, and removed unless it
// became the artifact. The final publication is atomic and never replaces
// an artifact another daemon may have already captured.
func PublishCachedWorker(temporary *os.File, cacheRoot, digest string) (string, error) {
	return publishCachedWorker(context.Background(), temporary, cacheRoot, digest, syncDirectory)
}

func publishCachedWorker(ctx context.Context, temporary *os.File, cacheRoot, digest string, sync func(string) error) (string, error) {
	name := temporary.Name()
	closeErr := temporary.Close()
	// The temporary name never outlives this call: publication moves it to
	// the artifact's name, or it is removed on failure.
	defer core.RemoveLeftover(name, core.LeftoverScratch)
	if closeErr != nil {
		return "", fmt.Errorf("write pinned worker staging file %s: %w", name, rustIOError(closeErr))
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := core.VerifyUnpublishedWorkerBuild(name); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	directory := pathJoin(cacheRoot, digest)
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return "", fmt.Errorf("create pinned worker cache %s: %w", directory, rustIOError(err))
	}
	destination := pathJoin(directory, pinnedWorkerFileName())
	if isFile(destination) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := verifyCachedWorker(destination, digest); err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return destination, nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	published, err := publishCacheArtifactNoReplace(name, destination)
	if err != nil {
		return "", fmt.Errorf("publish pinned worker artifact %s: %w", destination, rustIOError(err))
	}
	if !published {
		if isFile(destination) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if err := verifyCachedWorker(destination, digest); err != nil {
				return "", err
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return destination, nil
		}
		return "", fmt.Errorf("publish pinned worker artifact %s: %w", destination, rustIOError(os.ErrExist))
	}
	// A completed publication is finished, not abandoned.
	var syncErr error
	if runtime.GOOS != "windows" {
		if err := sync(directory); err != nil {
			syncErr = fmt.Errorf("flush pinned worker cache %s: %w", directory, rustIOError(err))
		}
	}
	if err := errors.Join(ctx.Err(), syncErr); err != nil {
		return "", err
	}
	return destination, nil
}

// syncDirectory flushes a directory's entries to disk.
func syncDirectory(directory string) error {
	handle, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer handle.Close() //nolint:errcheck // read-only handle
	return handle.Sync()
}

func verifyCachedWorker(path, digest string) error {
	var actual string
	if err := core.RetryWhileBusy(func() error {
		var err error
		actual, err = core.VerifiedWorkerBuildDigest(path)
		return err
	}); err != nil {
		return err
	}
	if actual != digest {
		return fmt.Errorf("content-addressed worker cache %s does not match %s checksum", path, digest)
	}
	return nil
}

// WorkerBinaryPrerequisiteForArch finds a worker source without
// downloading it.
//
// Container provisioning resolves this after discovering the target
// architecture. Doctor uses the same lookup with the selected container's
// expected architecture, so it can recommend a fix without creating a
// container or making a network request.
func WorkerBinaryPrerequisiteForArch(arch string) (WorkerBinaryAvailability, error) {
	return WorkerBinaryForArch(arch, WorkerBinaryRequirementPortableLinux)
}

// NativeWorkerBinaryPrerequisite is the worker a `local-bare` session on
// this host would use.
//
// A local session runs on the controller's own machine, so it may use the
// native worker rather than the portable Linux one. `mj doctor` reports on
// it separately for that reason: rebuilding only the portable worker leaves
// a local session on old code, and the other way round.
func NativeWorkerBinaryPrerequisite() (WorkerBinaryAvailability, error) {
	return WorkerBinaryForArch(rustArch(), WorkerBinaryRequirementLocalHost)
}

func WorkerBinaryForArch(arch string, requirement WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
	return workerBinaryForArch(context.Background(), arch, requirement)
}

func workerBinaryForArch(ctx context.Context, arch string, requirement WorkerBinaryRequirement) (WorkerBinaryAvailability, error) {
	return resolveWorkerSource(ctx, arch, requirement, true)
}

// PinnedSourceIsUsable is whether a pinned worker source (Rust:
// `&Result<WorkerBinaryAvailability>`, here the pair) can still be used as
// it stands.
//
// A remote source is a URL and stays usable. A local one is a path, and a
// path can stop being a file after the daemon pinned it: a build directory a
// cache reaper removed is exactly #1068.
func PinnedSourceIsUsable(pinned WorkerBinaryAvailability, pinnedErr error, isFile func(path string) bool) bool {
	if pinnedErr != nil {
		return false
	}
	switch source := pinned.(type) {
	case WorkerBinaryAvailabilityLocal:
		return isFile(source.Path)
	case WorkerBinaryAvailabilityRemote:
		return true
	}
	return false
}

// The selectors take boolean probes. Keep a failed stat so that if no
// candidate works, a lookup error takes precedence over a missing source.
type workerFileProbe struct {
	err error
}

func (p *workerFileProbe) isFile(path string) bool {
	regular, err := probeRegularFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		p.err = err
	}
	return regular
}

func (p *workerFileProbe) resolve(arch string, requirement WorkerBinaryRequirement, current string, verify func(string) error, cacheRoot string) (WorkerBinaryAvailability, error) {
	source, err := workerBinaryPrerequisiteWithCache(arch, requirement, current, p.isFile, verify, &cacheRoot)
	if err != nil && p.err != nil {
		return nil, workerFailure(p.err, err)
	}
	return source, err
}

// A preview follows the same lookup as a launch but never locks the cache
// or publishes a replacement for a missing startup pin.
func resolveWorkerSource(ctx context.Context, arch string, requirement WorkerBinaryRequirement, pinReplacement bool) (WorkerBinaryAvailability, error) {
	var probe workerFileProbe
	snapshot := PinnedWorkerBinarySources.Get()
	var pinnedError error
	key := WorkerBinarySourceKey{Arch: arch, Requirement: requirement}
	// Only a key that holds no build may be filled; a populated pin whose
	// file is unusable gets a replacement for this call only.
	empty := false
	if snapshot != nil {
		empty = snapshot.Entries[key].Availability == nil
		pinned, err := snapshot.Resolve(arch, requirement)
		if PinnedSourceIsUsable(pinned, err, probe.isFile) {
			return pinned, nil
		}
		// A missing source can appear after startup, or a cache reaper
		// can remove a previously available file (#1068). Look again.
		if workerIOFailure(err) && !errors.Is(err, os.ErrNotExist) {
			probe.err = err
		} else {
			pinnedError = err
		}
	}
	current, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve Mjolnir controller binary: %w", rustIOError(err))
	}
	// published is a usable build another caller has filled into the
	// empty key since this call read the snapshot. It is a populated pin
	// like any other, so it wins over this call's own lookup.
	published := func() (WorkerBinaryAvailability, bool) {
		if !empty || ctx.Err() != nil {
			return nil, false
		}
		var check workerFileProbe
		pinned, err := PinnedWorkerBinarySources.Get().Resolve(arch, requirement)
		return pinned, PinnedSourceIsUsable(pinned, err, check.isFile)
	}
	cacheRoot := core.CurrentDataLayout().PinnedWorkersDir()
	pin := snapshot != nil && pinReplacement
	if pin {
		shared, err := pinnedCacheUseShared(ctx, cacheRoot)
		if err != nil {
			return nil, err
		}
		defer shared.drop()
		if winner, ok := published(); ok {
			return winner, nil
		}
	}
	resolved, err := probe.resolve(arch, requirement, current, core.VerifyWorkerBuild, cacheRoot)
	if err != nil {
		if winner, ok := published(); ok {
			return winner, nil
		}
		// Report what the daemon found at startup as well: it may name a
		// different, more useful absence than this attempt does.
		if pinnedError != nil {
			return nil, fmt.Errorf("%s: %w", pinnedError.Error(), err)
		}
		return nil, err
	}
	if !pin {
		return resolved, nil
	}
	// Cancellation stops waiting for the cache, but a copy that has started
	// still publishes and syncs its directory as a commit point.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	local, isLocal := resolved.(WorkerBinaryAvailabilityLocal)
	if isLocal {
		path, err := CopyWorkerSourceToCache(local.Path, cacheRoot)
		if err != nil {
			if winner, ok := published(); ok {
				return winner, nil
			}
			return nil, fmt.Errorf("pin the re-resolved worker source: %w", err)
		}
		local.Path = path
		resolved = local
	}
	if empty {
		if remote, ok := resolved.(WorkerBinaryAvailabilityRemote); ok {
			// Startup's rule: a URL whose cached bytes fail is not pinned.
			if err := verifyWarmRemoteWorker(cacheRoot, strings.ToLower(remote.SHA256)); err != nil {
				if winner, ok := published(); ok {
					return winner, nil
				}
				return nil, err
			}
		}
		if _, filled := PinnedWorkerBinarySources.fill(key, resolved); !filled {
			// An unusable winner gets this call's replacement.
			if winner, ok := published(); ok {
				return winner, nil
			}
			return resolved, nil
		}
		slog.Info("pinned a worker source the daemon could not use at startup",
			"arch", arch, "requirement", string(requirement))
	} else {
		slog.Debug("re-resolved a worker source the daemon could not pin at startup",
			"arch", arch, "requirement", string(requirement), "source", local.Source)
	}
	if isLocal && local.Source != workerBinaryOverrideSource && local.Source != pinnedWorkerCacheSource {
		recordBuildPin(cacheRoot, core.WorkerBuildID(), arch, requirement, local.Path)
	}
	return resolved, nil
}

// WorkerBinaryPrerequisiteForCurrent is the lookup itself, with the
// controller's own path and the file probe passed in so both can be
// exercised without the machine they describe.
func WorkerBinaryPrerequisiteForCurrent(arch string, requirement WorkerBinaryRequirement, current string, isFile func(path string) bool) (WorkerBinaryAvailability, error) {
	return WorkerBinaryPrerequisiteWithVerifier(arch, requirement, current, isFile, core.VerifyWorkerBuild)
}

// WorkerBinaryPrerequisiteWithVerifier is the lookup with the build-stamp
// check passed in.
func WorkerBinaryPrerequisiteWithVerifier(arch string, requirement WorkerBinaryRequirement, current string, isFile func(path string) bool, verify func(path string) error) (WorkerBinaryAvailability, error) {
	return workerBinaryPrerequisiteWithCache(arch, requirement, current, isFile, verify, nil)
}

func workerIOFailure(err error) bool {
	_, pathErr := errors.AsType[*os.PathError](err)
	return pathErr || errors.Is(err, os.ErrPermission) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

type WorkerSourceErrorReason uint8

const (
	WorkerSourceMissing WorkerSourceErrorReason = iota
	WorkerSourceInvalidOverride
	WorkerSourceInvalidDownload
	WorkerSourceControllerReplaced
)

// WorkerSourceError reports a worker source problem.
type WorkerSourceError struct {
	err    error
	Reason WorkerSourceErrorReason
}

func (e *WorkerSourceError) Error() string { return e.err.Error() }
func (e *WorkerSourceError) Unwrap() error { return e.err }

// workerBinaryPrerequisiteWithCache is the lookup that, when cacheRoot is
// set, falls back to the worker this build pinned there before, so a daemon
// whose installed worker was replaced by a newer build can still run its own.
func workerBinaryPrerequisiteWithCache(arch string, requirement WorkerBinaryRequirement, current string, isFile func(path string) bool, verify func(path string) error, cacheRoot *string) (WorkerBinaryAvailability, error) {
	triple := requirement.Triple(arch)
	var rejected []error
	var ioErr error
	matchesBuild := func(path string) bool {
		if !isFile(path) {
			return false
		}
		if err := verify(path); err != nil {
			if workerIOFailure(err) {
				ioErr = err
				return false
			}
			slog.Debug("skipping incompatible worker source", "path", path, "error", err.Error())
			rejected = append(rejected, err)
			return false
		}
		return true
	}
	if path, ok := core.EnvOverrideOS("WORKER_BINARY"); ok {
		if !isFile(path) {
			return nil, &WorkerSourceError{Reason: WorkerSourceInvalidOverride, err: fmt.Errorf("MJ_WORKER_BINARY is not a file: %s", path)}
		}
		// An explicit override names the one worker to use. Installing a
		// different one instead would hide the mismatch.
		if err := verify(path); err != nil {
			if workerIOFailure(err) {
				return nil, err
			}
			return nil, &WorkerSourceError{Reason: WorkerSourceInvalidOverride, err: fmt.Errorf("MJ_WORKER_BINARY does not match the running mj; rebuild it from the same commit or unset MJ_WORKER_BINARY: %w", err)}
		}
		return WorkerBinaryAvailabilityLocal{Path: path, Source: workerBinaryOverrideSource}, nil
	}
	// A rebuilt or renamed checkout leaves a running controller pointing at
	// a path that no longer holds a binary. Every lookup derived from that
	// path is meaningless, so remember the fact and skip those lookups.
	controllerReplaced := !isFile(current)
	if directory, ok := core.EnvOverrideOS("WORKER_DIR"); ok {
		candidates := []string{
			PackagedWorkerBinaryPath(directory, triple),
			pathJoin(directory, triple, "hel"),
		}
		if strings.HasSuffix(triple, "-pc-windows-msvc") {
			candidates = append(candidates,
				pathJoin(directory, "mj-worker-"+triple+".exe"),
				pathJoin(directory, triple, "mj-worker.exe"))
		}
		if strings.HasSuffix(triple, "-apple-darwin") {
			candidates = append(candidates, PackagedWorkerBinaryPath(directory, "universal-apple-darwin"))
		}
		for _, path := range candidates {
			if matchesBuild(path) {
				return WorkerBinaryAvailabilityLocal{Path: path, Source: "MJ_WORKER_DIR"}, nil
			}
		}
	}
	if requirement == WorkerBinaryRequirementLocalHost {
		if path, source, ok := SelectNativeWorker(current, matchesBuild); ok {
			return WorkerBinaryAvailabilityLocal{Path: path, Source: source}, nil
		}
	}
	if !controllerReplaced {
		if path, source, ok := SelectSiblingWorker(current, triple, matchesBuild); ok {
			return WorkerBinaryAvailabilityLocal{Path: path, Source: source}, nil
		}
	}
	if template, ok := core.EnvOverride("WORKER_URL"); ok {
		expected, ok := core.EnvOverride("WORKER_SHA256")
		if !ok {
			return nil, &WorkerSourceError{Reason: WorkerSourceInvalidDownload, err: errors.New("MJ_WORKER_URL requires MJ_WORKER_SHA256")}
		}
		if err := ValidateWorkerSHA256(expected); err != nil {
			return nil, &WorkerSourceError{Reason: WorkerSourceInvalidDownload, err: err}
		}
		return WorkerBinaryAvailabilityRemote{
			URL:    strings.ReplaceAll(template, "{target}", triple),
			SHA256: expected,
			Triple: triple,
		}, nil
	}
	if cacheRoot != nil {
		if path, ok, err := lookupBuildPinnedWorker(*cacheRoot, core.WorkerBuildID(), arch, requirement, isFile, verify); err != nil {
			return nil, err
		} else if ok {
			return WorkerBinaryAvailabilityLocal{Path: path, Source: pinnedWorkerCacheSource}, nil
		}
	}
	if ioErr != nil {
		return nil, ioErr
	}
	if len(rejected) != 0 {
		return nil, &WorkerSourceError{Reason: WorkerSourceMissing, err: fmt.Errorf("no worker matching controller worker inputs %s for %s; rejected sources:\n%w\nInstall the worker from the same mj release, or run scripts/install.sh in the checkout this mj was built from.",
			core.WorkerBuildID(), triple, errors.Join(rejected...))}
	}
	// Telling someone to install a worker beside a binary that is no longer
	// there sends them looking in the wrong place.
	if controllerReplaced {
		return nil, &WorkerSourceError{Reason: WorkerSourceControllerReplaced, err: fmt.Errorf("the running mj binary was replaced or removed on disk (%s); restart the Mjolnir daemon so it runs the current build, then retry", DisplayPath(current))}
	}
	name := "mj-worker-" + triple
	if strings.HasSuffix(triple, "-pc-windows-msvc") {
		name += ".exe"
	}
	return nil, &WorkerSourceError{Reason: WorkerSourceMissing, err: fmt.Errorf("no worker for %s; install %s beside mj, set MJ_WORKER_DIR/MJ_WORKER_BINARY, or configure MJ_WORKER_URL and MJ_WORKER_SHA256", triple, name)}
}
