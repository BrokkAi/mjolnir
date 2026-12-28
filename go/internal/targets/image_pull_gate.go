// Port of mj-targets/src/image_pull_gate.rs.
//
// Coordination between the daemon's background image download and a session
// launch that needs the same image.
//
// The daemon downloads every configured container image shortly after it
// starts. A person who creates a session during that download must not
// start a second download of the same image: the two would compete for the
// same bandwidth and the same layer store. Instead the launch waits for the
// one already running, and then finds the image present.
//
// There is one lock per (host, image) pair. Whoever is allowed to download
// holds it exclusively; whoever needs the image waits on it. A launch that
// only runs an image already on the host holds it shared (see the invariant
// below).
//
// The lock also holds a file lock in the instance's data directory, because
// `mj doctor --smoke` runs its smoke test in its own process while the
// daemon may be downloading the same image. Two engines pulling one image at
// once can fail to extract a layer.

package targets

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// pollInterval is how long a waiter sleeps between attempts on the lock.
//
// A download runs for minutes, so polling this slowly costs nothing.
// In-process waiters also wake at once when a holder releases, through the
// lock's change signal; the interval bounds how long a waiter takes to
// notice a cancellation or the release of the file lock by another process.
// Both the refresher and a launch run on blocking goroutines through the
// synchronous CommandExecutor, and either can be asked to stop while it
// waits.
const pollInterval = 250 * time.Millisecond

// # What the lock protects
//
// The lock is a reader/writer lock per (host, image). A download (`pull`)
// and the image prune that follows it hold it exclusively. A container `run`
// that needs only the image already on the host holds it shared, so
// launches of the same image proceed together.
//
// The safety invariant: `podman image prune -f` is host-wide and removes
// only untagged images. A tag cannot move, and an image cannot lose its tag,
// while a container `run` holds the shared lock, because a `pull` that
// retags an image and the `prune` that then removes the old, untagged one
// both hold the exclusive lock. A `run` therefore never starts a container
// from an image that a concurrent refresh is replacing under it.
//
// Writers are preferred. A shared request waits while any exclusive request
// is queued, so a continuous stream of launches cannot keep a download from
// ever starting.

var (
	imagePullLocksMu sync.Mutex
	// imagePullLocks holds the live locks by "<host label>|<image>"; an
	// entry nobody holds any more is dropped on the next lookup.
	imagePullLocks = map[string]weak.Pointer[ImagePullLock]{}
)

// ImagePullMutex is the lock covering downloads of one image on one host.
//
// Keyed by host label and image reference, which is what identifies a copy
// of an image: two targets naming the same image on the same host share one
// download, and the same image on two hosts does not.
func ImagePullMutex(host *core.ImageHost, image string) *ImagePullLock {
	key := host.Label() + "|" + image
	imagePullLocksMu.Lock()
	defer imagePullLocksMu.Unlock()
	for entry, lock := range imagePullLocks {
		if lock.Value() == nil {
			delete(imagePullLocks, entry)
		}
	}
	// Fixture processes with an isolated store still use the cross-process
	// lock. Other in-process tests must keep the live store untouched.
	unisolatedFixture := core.TestFixturesEnabled() &&
		core.EnsureMayControlStore(core.CurrentDataLayout().Root(), "lock an image download") != nil
	var file *string
	if !cfgTest && !unisolatedFixture {
		path := lockFilePath(key)
		file = &path
	}
	if lock := imagePullLocks[key].Value(); lock != nil {
		return lock
	}
	lock := newImagePullLock(file)
	imagePullLocks[key] = weak.Make(lock)
	return lock
}

// lockFilePath is the file other Mjolnir processes of this instance lock for
// the same (host, image) pair. The name is a hash, because an image
// reference and a host label can hold characters a file name cannot.
func lockFilePath(key string) string {
	digest := sha256.Sum256([]byte(key))
	name := hex.EncodeToString(digest[:12])
	return filepath.Join(core.CurrentDataLayout().ImagePullsDir(), name+".lock")
}

// imagePullLockState is who holds one in-process ImagePullLock.
type imagePullLockState struct {
	readers      int
	writerActive bool
	// waitingWriters counts exclusive requests that have not been granted
	// yet. A shared request does not enter while this is nonzero.
	waitingWriters int
}

// ImagePullLock is the right to use or download one image on one host: a
// reader/writer lock for the goroutines of this process and, when file is
// set, a file lock for other processes.
type ImagePullLock struct {
	mu    sync.Mutex
	state imagePullLockState
	// changed is closed and replaced whenever the state changes (Rust's
	// Condvar::notify_all).
	changed chan struct{}
	file    *string
}

func newImagePullLock(file *string) *ImagePullLock {
	return &ImagePullLock{changed: make(chan struct{}), file: file}
}

// inProcessImagePullLock is a lock that only this process sees.
func inProcessImagePullLock() *ImagePullLock {
	return newImagePullLock(nil)
}

// snapshot is the state, read under the lock.
func (l *ImagePullLock) snapshot() imagePullLockState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

// notifyLocked wakes every waiter; l.mu is held.
func (l *ImagePullLock) notifyLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// waitLocked waits for a change in the state, or the poll interval. l.mu is
// held on entry and on return.
func (l *ImagePullLock) waitLocked() {
	changed := l.changed
	l.mu.Unlock()
	timer := time.NewTimer(pollInterval)
	select {
	case <-changed:
	case <-timer.C:
	}
	timer.Stop()
	l.mu.Lock()
}

type imagePullMode int

const (
	imagePullShared imagePullMode = iota
	imagePullExclusive
)

// imagePullHeld is a held ImagePullLock. release (Rust's Drop) releases the
// file lock, then the in-process lock; it runs once.
type imagePullHeld struct {
	lock *ImagePullLock
	mode imagePullMode
	file *core.FileLock
	done bool
}

func (h *imagePullHeld) release() {
	if h == nil || h.done {
		return
	}
	h.done = true
	// Release the other processes first: a local waiter admitted by the
	// release below would otherwise find the file still locked.
	if h.file != nil {
		h.file.Drop()
		h.file = nil
	}
	h.lock.mu.Lock()
	switch h.mode {
	case imagePullShared:
		h.lock.state.readers--
	case imagePullExclusive:
		h.lock.state.writerActive = false
	}
	h.lock.notifyLocked()
	h.lock.mu.Unlock()
}

// ImagePullGuard is the exclusive right to download one image. Release
// (Rust's Drop) releases the lock.
type ImagePullGuard struct{ held *imagePullHeld }

// Release gives up the lock.
func (g *ImagePullGuard) Release() { g.held.release() }

// ImageSharedGuard is the shared right to run containers from one image.
// Release (Rust's Drop) releases the lock.
type ImageSharedGuard struct{ held *imagePullHeld }

// Release gives up the lock.
func (g *ImageSharedGuard) Release() { g.held.release() }

// waitingWriter counts one exclusive request as waiting until it is granted
// or abandoned. Its release runs on every exit, including a cancelled wait,
// so an abandoned request can never keep shared requests out.
type waitingWriter struct{ lock *ImagePullLock }

func registerWaitingWriter(lock *ImagePullLock) waitingWriter {
	lock.mu.Lock()
	lock.state.waitingWriters++
	lock.mu.Unlock()
	return waitingWriter{lock: lock}
}

func (w waitingWriter) release() {
	w.lock.mu.Lock()
	w.lock.state.waitingWriters--
	w.lock.notifyLocked()
	w.lock.mu.Unlock()
}

// tryLockFile tries the file lock once. busy means another process holds a
// conflicting lock.
func tryLockFile(path string, mode imagePullMode) (lock *core.FileLock, busy bool, err error) {
	if parent := filepath.Dir(path); parent != "" {
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return nil, false, fmt.Errorf("create image download lock directory %s: %w", parent, err)
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return nil, false, fmt.Errorf("open image download lock %s: %w", path, err)
	}
	var locked bool
	if mode == imagePullShared {
		locked, err = libTryLockFileShared(file)
	} else {
		locked, err = libTryLockFile(file)
	}
	if err != nil {
		_ = file.Close()
		return nil, false, fmt.Errorf("lock image download lock %s: %w", path, err)
	}
	if !locked {
		_ = file.Close()
		return nil, true, nil
	}
	return core.NewFileLock(file), false, nil
}

var errImagePullCancelled = core.OperationCancelled("cancelled while waiting for image download")

// holdImagePullLock takes the lock in mode, waiting for whoever holds it.
//
// The in-process lock is taken first, then the file lock. When another
// process holds the file lock, the in-process claim is given back while
// this waiter sleeps, so the other waiters of this process see the same
// state.
func holdImagePullLock(lock *ImagePullLock, mode imagePullMode, isCancelled func() bool, onWait func()) (*imagePullHeld, error) {
	if mode == imagePullExclusive {
		queued := registerWaitingWriter(lock)
		defer queued.release()
	}
	lock.mu.Lock()
	for {
		var admitted bool
		switch mode {
		case imagePullShared:
			admitted = !lock.state.writerActive && lock.state.waitingWriters == 0
		case imagePullExclusive:
			admitted = !lock.state.writerActive && lock.state.readers == 0
		}
		if !admitted {
			if onWait != nil {
				// Run the caller's wait callback outside the lock, then
				// re-check before sleeping so a release during onWait is
				// never missed.
				wait := onWait
				onWait = nil
				lock.mu.Unlock()
				wait()
				if isCancelled() {
					return nil, errImagePullCancelled
				}
				lock.mu.Lock()
				continue
			}
			if isCancelled() {
				lock.mu.Unlock()
				return nil, errImagePullCancelled
			}
			lock.waitLocked()
			continue
		}
		switch mode {
		case imagePullShared:
			lock.state.readers++
		case imagePullExclusive:
			lock.state.writerActive = true
		}
		lock.mu.Unlock()
		// From here the claim is released by held.release, on every exit.
		held := &imagePullHeld{lock: lock, mode: mode}
		if lock.file == nil {
			return held, nil
		}
		file, busy, err := tryLockFile(*lock.file, mode)
		if err != nil {
			held.release()
			return nil, err
		}
		if !busy {
			held.file = file
			return held, nil
		}
		// Another process holds the file lock.
		held.release()
		if onWait != nil {
			wait := onWait
			onWait = nil
			wait()
		}
		if isCancelled() {
			return nil, errImagePullCancelled
		}
		time.Sleep(pollInterval)
		lock.mu.Lock()
	}
}

// HoldImagePull takes the right to download one image, waiting for whoever
// holds it.
//
// onWait runs once, the first time the lock is found busy, so a caller can
// tell the user it is waiting without saying anything in the common case
// where nothing is downloading. isCancelled is polled while waiting so a
// quitting daemon or a cancelled Create does not sit here for minutes.
func HoldImagePull(lock *ImagePullLock, isCancelled func() bool, onWait func()) (*ImagePullGuard, error) {
	held, err := holdImagePullLock(lock, imagePullExclusive, isCancelled, onWait)
	if err != nil {
		return nil, err
	}
	return &ImagePullGuard{held: held}, nil
}

// HoldImageShared takes the right to run containers from an image that is
// already on the host. It waits for a download of the image, and for
// downloads queued behind it; other shared holders do not delay it. The
// arguments are those of HoldImagePull.
func HoldImageShared(lock *ImagePullLock, isCancelled func() bool, onWait func()) (*ImageSharedGuard, error) {
	held, err := holdImagePullLock(lock, imagePullShared, isCancelled, onWait)
	if err != nil {
		return nil, err
	}
	return &ImageSharedGuard{held: held}, nil
}

// WithImageReady runs work with nothing downloading this target's image
// underneath it.
//
// For a container target this waits for a background download of the same
// image on the same host. Contention is reported as queue time; once this
// caller owns the lock, work runs under the "Pull image" stage. A target
// that runs no image just runs work.
func WithImageReady[T any](target *core.TargetsTargetTemplate, executor core.CommandExecutor, work func() (T, error)) (T, error) {
	host, container, ok := target.ImageHost()
	if !ok {
		return work()
	}
	image := container.Image
	lock := ImagePullMutex(&host, image)
	var waiting *core.ProvisionStageGuard
	guard, err := HoldImagePull(lock, executor.CancellationRequested, func() {
		waiting = core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageWaitingForImagePull})
		executor.NotifyNotice(l10n.Msg("Waiting for image %s to finish downloading", image))
	})
	if waiting != nil {
		waiting.End()
	}
	if err != nil {
		var zero T
		return zero, err
	}
	pulling := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStagePullingImage})
	defer pulling.End()
	defer guard.Release()
	return work()
}

// withImageShared runs work while this target's image cannot be replaced
// or pruned underneath it. Like WithImageReady, but a download of the image
// blocks only the wait, and other withImageShared callers run together.
// work must not download the image: it holds no exclusive right.
func withImageShared[T any](host *core.ImageHost, image string, executor core.CommandExecutor, work func() (T, error)) (T, error) {
	lock := ImagePullMutex(host, image)
	var waiting *core.ProvisionStageGuard
	guard, err := HoldImageShared(lock, executor.CancellationRequested, func() {
		waiting = core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageWaitingForImagePull})
		executor.NotifyNotice(l10n.Msg("Waiting for image %s to finish downloading", image))
	})
	if waiting != nil {
		waiting.End()
	}
	if err != nil {
		var zero T
		return zero, err
	}
	defer guard.Release()
	return work()
}

// LaunchImageGate is how a launch holds the image lock while it creates its
// container.
type LaunchImageGate int

const (
	// LaunchImageGateExclusive: the creation may download the image, so
	// nothing else may use it meanwhile.
	LaunchImageGateExclusive LaunchImageGate = iota
	// LaunchImageGateShared: the creation only runs an image that must
	// already be on the host, so it shares the image with other launches.
	// The engine refuses an absent image.
	LaunchImageGateShared
	// LaunchImageGateSharedPullOnMiss: as Shared, but an absent image is
	// reported to the launch (see ImageMissingStatus) instead of being
	// downloaded by the creation command. The launch then downloads it
	// exclusively and tries again.
	LaunchImageGateSharedPullOnMiss
)

// LaunchImageGateFor is the gate a launch of target takes (Rust:
// launch_image_gate). Only Podman targets whose pull policy does not ask for
// a registry check can use a shared hold.
//
// Two kinds of run arguments keep a launch on the exclusive path, where
// `podman run` itself decides whether to download:
//   - An explicit `--pull` overrides the policy the shared path relies on.
//   - A platform selection (`--platform`, `--arch`, `--os`, `--variant`)
//     with the Missing policy. `podman image exists` and the image id lookup
//     match a tag without looking at its OS, architecture or variant, and the
//     download on a miss names no platform, so only `podman run`'s own
//     platform-aware pull is correct. Never never checks or downloads, so a
//     platform argument does not change what it does.
func LaunchImageGateFor(target *core.TargetsTargetTemplate) LaunchImageGate {
	host, container, ok := target.ImageHost()
	if !ok {
		return LaunchImageGateExclusive
	}
	if host.Kind != core.ImageHostLocalPodman && host.Kind != core.ImageHostSshPodman {
		return LaunchImageGateExclusive
	}
	sets := func(flags ...string) bool {
		return slices.ContainsFunc(container.ExtraRunArgs, func(arg string) bool {
			return slices.ContainsFunc(flags, func(flag string) bool {
				rest, ok := strings.CutPrefix(arg, flag)
				return ok && (rest == "" || strings.HasPrefix(rest, "="))
			})
		})
	}
	if sets("--pull") {
		return LaunchImageGateExclusive
	}
	switch container.PullPolicy.AtLaunch(container.Image) {
	case core.ImagePullPolicyMissing:
		if sets("--platform", "--arch", "--os", "--variant") {
			return LaunchImageGateExclusive
		}
		return LaunchImageGateSharedPullOnMiss
	case core.ImagePullPolicyNever:
		return LaunchImageGateShared
	default:
		return LaunchImageGateExclusive
	}
}

// ImageMissingStatus is the exit status of a creation command that found
// its image absent from the host and created nothing. Chosen outside the
// statuses `podman`, `ssh` and `sh` use themselves (0, 1, 125-127, 255 and
// the signal range).
const ImageMissingStatus = 97

// ImageMissingMarker is what stderr of a creation command carries with
// ImageMissingStatus.
const ImageMissingMarker = "mj: container image is not on this host"

// ImageIsMissing is whether output says the creation command found its
// image absent.
func ImageIsMissing(output *core.CommandOutput) bool {
	return output.Status == ImageMissingStatus && strings.Contains(lossyText(output.Stderr), ImageMissingMarker)
}

// maxLaunchPulls is the most downloads one launch makes for one image. The
// first covers an image that was never there; a second covers one that
// something outside Mjolnir removed between the download and the retry. A
// third absence is reported rather than repeated.
const maxLaunchPulls = 2

// CreationAttempt is the result of one attempt to create a launch's
// container: Created holds the creation, unless ImageMissing says the
// creation command found the image absent and created nothing.
type CreationAttempt[T any] struct {
	Created      T
	ImageMissing bool
}

// CreationCreated is a creation that succeeded.
func CreationCreated[T any](created T) CreationAttempt[T] {
	return CreationAttempt[T]{Created: created}
}

// CreationImageMissing is a creation that found its image absent.
func CreationImageMissing[T any]() CreationAttempt[T] {
	return CreationAttempt[T]{ImageMissing: true}
}

// WithImageForLaunch runs a launch's container creation under the lock that
// LaunchImageGateFor names for target.
//
// attempt is told which gate applies. With LaunchImageGateSharedPullOnMiss,
// it runs under the shared lock. When it reports the image missing, the
// lock is released, the image is downloaded under the exclusive lock (unless
// another launch just did), and attempt runs again under the shared lock.
func WithImageForLaunch[T any](target *core.TargetsTargetTemplate, executor core.CommandExecutor, attempt func(LaunchImageGate) (CreationAttempt[T], error)) (T, error) {
	var zero T
	gate := LaunchImageGateFor(target)
	host, container, ok := target.ImageHost()
	if !ok {
		result, err := attempt(gate)
		if err != nil {
			return zero, err
		}
		return creationCreated(result, "")
	}
	image := container.Image
	if gate == LaunchImageGateExclusive {
		return WithImageReady(target, executor, func() (T, error) {
			result, err := attempt(gate)
			if err != nil {
				return zero, err
			}
			return creationCreated(result, image)
		})
	}
	for pulls := 0; pulls <= maxLaunchPulls; pulls++ {
		result, err := withImageShared(&host, image, executor, func() (CreationAttempt[T], error) { return attempt(gate) })
		if err != nil {
			return zero, err
		}
		switch {
		case !result.ImageMissing:
			return result.Created, nil
		case gate == LaunchImageGateShared:
			return zero, fmt.Errorf("container image %s is not on this host", image)
		case pulls == maxLaunchPulls:
			return zero, fmt.Errorf("container image %s was removed from %s again after it was downloaded", image, host.Label())
		}
		if err := pullMissingImage(&host, image, executor); err != nil {
			return zero, err
		}
	}
	panic("the last pull attempt returns")
}

func creationCreated[T any](attempt CreationAttempt[T], image string) (T, error) {
	if attempt.ImageMissing {
		var zero T
		return zero, fmt.Errorf("the container creation reported image %s missing under an exclusive lock", image)
	}
	return attempt.Created, nil
}

// pullMissingImage downloads image under the exclusive lock, unless it is
// already there.
//
// Another launch may have downloaded it while this one waited, so the image
// is looked for again before the download.
func pullMissingImage(host *core.ImageHost, image string, executor core.CommandExecutor) error {
	lock := ImagePullMutex(host, image)
	var waiting *core.ProvisionStageGuard
	guard, err := HoldImagePull(lock, executor.CancellationRequested, func() {
		waiting = core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageWaitingForImagePull})
		executor.NotifyNotice(l10n.Msg("Waiting for image %s to finish downloading", image))
	})
	if waiting != nil {
		waiting.End()
	}
	if err != nil {
		return err
	}
	pulling := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStagePullingImage})
	defer pulling.End()
	defer guard.Release()
	refresh, ok := core.ImageRefreshFor(*host, image, nil, core.ImagePullPolicyMissing)
	if !ok {
		return errors.New("an image refresh exists for the Missing policy")
	}
	present, err := executor.Execute(&refresh.ImageID)
	if err != nil {
		return fmt.Errorf("look for container image %s: %w", image, err)
	}
	if present.Status != 0 {
		return imagePullRunChecked(&refresh.Pull, executor)
	}
	return nil
}

func imagePullRunChecked(command *core.CommandSpec, executor core.CommandExecutor) error {
	output, err := executor.Execute(command)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	return nil
}
