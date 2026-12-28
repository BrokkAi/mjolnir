// Port of mj-worker-staging/src/worker_binary/store.rs.

// Immutable target binaries. Session installation only creates new directory
// entries; it never writes executable bytes through an existing inode.

package workerstaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// PrestageHostContainerWorker warms the host store used by subsequent
// container launches.
func PrestageHostContainerWorker(executor core.CommandExecutor, ssh *core.SshTarget, platform targets.TargetPlatform) error {
	_, err := PublishHostWorker(executor, ssh, platform)
	return err
}

// PublishHostWorker makes this build's worker for platform available in the
// SSH host's worker store and returns its path there, relative to the login
// home. A build the store already holds is not uploaded again.
func PublishHostWorker(executor core.CommandExecutor, ssh *core.SshTarget, platform targets.TargetPlatform) (path string, err error) {
	ctx, cancel := workerDownloadContext(context.Background(), executor)
	defer cancel(&err)
	availability, err := workerBinaryForArch(ctx, platform.Architecture, WorkerBinaryRequirementForOs(platform.Os))
	if err != nil {
		return "", err
	}
	source, err := materializeWorkerSource(ctx, availability)
	if err != nil {
		return "", err
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		return "", err
	}
	target := ssh.Clone()
	host := core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &target,
		Workspace: ".local/share/hel/workspaces/prestage",
	}
	store, err := StoreRoot(&host, "prestage")
	if err != nil {
		return "", err
	}
	if err := ensurePublished(executor, &host, "prestage", source, store, digest); err != nil {
		return "", err
	}
	return core.Text(store) + "/" + digest + "/hel", nil
}

// StoreRoot is beside the session roots, in their target filesystem (inside
// containers).
func StoreRoot(locator *core.TargetsTargetLocator, sessionID string) (string, error) {
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return "", err
	}

	if WindowsHost(locator) != nil {
		return WindowsWorkerStoreRoot(), nil
	}

	store, ok := storeDirectory(root)
	if !ok {
		return "", errors.New("worker root has no parent")
	}
	return store, nil
}

// WindowsWorkerStoreRoot is the home-relative worker store of a Windows SSH host.
func WindowsWorkerStoreRoot() string {
	return core.TextForSSH(core.SshHostOsWindows, core.JoinForSSH(core.SshHostOsWindows, core.WindowsWorkerDataRoot(), "worker-binaries"))
}

// storeDirectory is the worker store beside a worker root; the only place
// that interprets where a store is. False when the root has no parent.
func storeDirectory(workerRoot string) (string, bool) {
	parent, ok := pathParent(workerRoot)
	if !ok {
		return "", false
	}
	return core.Join(parent, "worker-binaries"), true
}

// StoreKey is the key of one target store: this daemon's data directory,
// the target's command prefix and the store path.
func StoreKey(locator *core.TargetsTargetLocator, root string) string {
	command := core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"true"})
	args := make([]string, len(command.Args))
	for index, arg := range command.Args {
		args[index] = core.RustDebugString(arg)
	}
	return fmt.Sprintf("%s:%s:[%s]:%s", core.RustDebugString(core.CurrentDataLayout().Root()), command.Program,
		strings.Join(args, ", "), root)
}

// storeGates is Rust's GATES: one gate per store key, held weakly so a
// gate nobody holds is forgotten.
var storeGates struct {
	mu    sync.Mutex
	gates map[string]weak.Pointer[StoreGate]
}

// StoreGateFor is Rust's `store_gate` (renamed: Go cannot have a function
// and a type both named StoreGate).
//
// One owner per `root` string in this daemon. Callers choose the string. An
// upload takes `{store}/{digest}` so one build is transferred once, then the
// store itself, which publication and collection share so a collector never
// retires a directory an upload is publishing into. A session's staging
// registry takes its own root. Cached installs of a published build take
// none of these. Other daemons targeting the same host are protected by the
// upload's unique name and its atomic publication. Waiting observes the
// executor cancellation.
func StoreGateFor(locator *core.TargetsTargetLocator, root string) *StoreGate {
	key := StoreKey(locator, root)
	storeGates.mu.Lock()
	defer storeGates.mu.Unlock()
	if storeGates.gates == nil {
		storeGates.gates = map[string]weak.Pointer[StoreGate]{}
	}
	for name, gate := range storeGates.gates {
		if gate.Value() == nil {
			delete(storeGates.gates, name)
		}
	}
	if existing, ok := storeGates.gates[key]; ok {
		if gate := existing.Value(); gate != nil {
			return gate
		}
	}
	gate := &StoreGate{label: gateTarget(locator) + " " + root}
	storeGates.gates[key] = weak.Make(gate)
	return gate
}

// gateTarget is where a gate's store lives, for the log line of a long
// wait.
func gateTarget(locator *core.TargetsTargetLocator) string {
	switch locator.Kind {
	case core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer, core.TargetsTargetLocatorSshNitro:
		return fmt.Sprintf("container %s on %s", locator.ContainerID, locator.SSH.Destination)
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorLocalDocker,
		core.TargetsTargetLocatorAppleContainer:
		return "local container " + locator.ContainerID
	case core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare, core.TargetsTargetLocatorAwsEc2:
		return "host " + locator.SSH.Destination
	default:
		return "this host"
	}
}

// StoreGate is one owner for a store root in this daemon. The record of who
// holds it is the lock itself: taking the gate sets it and releasing the
// guard on any path clears it, so a waiter reads the owner from the same
// place that decides ownership.
type StoreGate struct {
	label  string
	mu     sync.Mutex
	holder *gateHolder
}

type gateHolder struct {
	sessionID string
	purpose   string
	since     time.Time
}

// GateGuard is ownership of a StoreGate; Release gives it up (Rust: Drop).
type GateGuard struct {
	gate *StoreGate
}

// TryLock takes the gate if it is free, recording sessionID and purpose.
// Nil when another owner holds it.
func (g *StoreGate) TryLock(sessionID, purpose string) *GateGuard {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.holder != nil {
		return nil
	}
	g.holder = &gateHolder{sessionID: sessionID, purpose: purpose, since: time.Now()}
	return &GateGuard{gate: g}
}

func (g *StoreGate) describeHolder() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.holder == nil {
		return "released just now"
	}
	return fmt.Sprintf("%s (%s) held for %ds", g.holder.sessionID, g.holder.purpose, int64(time.Since(g.holder.since)/time.Second))
}

// Release gives the gate up. Releasing a guard twice does nothing.
func (g *GateGuard) Release() {
	if g == nil || g.gate == nil {
		return
	}
	g.gate.mu.Lock()
	g.gate.holder = nil
	g.gate.mu.Unlock()
	g.gate = nil
}

// LockGate waits for the gate, logging the holder once the wait passes five
// seconds. Waiting observes the executor's cancellation. A wait that has to
// queue is reported as its own stage, so a lifecycle watching for stalls
// does not count the queue as time with no progress.
func LockGate(executor core.CommandExecutor, gate *StoreGate, sessionID, purpose string) (*GateGuard, error) {
	// Queuing is not work performed by this operation. Preserve its command
	// budget while continuing to observe explicit supervisor cancellation.
	untimed := core.NewWithoutDeadline(executor)
	defer untimed.End()
	var wait *core.LockWait
	var queued *core.ProvisionStageGuard
	defer func() {
		if wait != nil {
			wait.Drop()
			queued.End()
		}
	}()
	for {
		if guard := gate.TryLock(sessionID, purpose); guard != nil {
			if wait != nil {
				wait.Acquired()
			}
			return guard, nil
		}
		if untimed.CancellationRequested() {
			command := core.NewCommandSpec("true", nil).
				WithPurpose(fmt.Sprintf("wait to %s in %s", purpose, gate.label))
			if _, err := untimed.Execute(&command); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("shared target content wait cancelled: %s (%s)", gate.label, purpose)
		}
		if wait == nil {
			wait = core.NewLockWait("the shared target content store")
			queued = core.NewProvisionStageGuard(untimed, core.ProvisionStage{Kind: core.ProvisionStageWaitingForWorkerStore})
		}
		wait.Blocked(gate.label, fmt.Sprintf("%s (%s)", sessionID, purpose), gate.describeHolder)
		time.Sleep(25 * time.Millisecond)
	}
}

func script(class core.SshTrafficClass, locator *core.TargetsTargetLocator, body string, args []string, purpose string) core.CommandSpec {
	return core.LocatorCommand(class, locator, scriptArgv(body, args)).WithPurpose(purpose)
}

// shellWords quotes each argument for a POSIX shell and joins them.
func shellWords(args []string) string {
	quoted := make([]string, len(args))
	for index, arg := range args {
		quoted[index] = core.PosixQuote(arg)
	}
	return strings.Join(quoted, " ")
}

// inlineCollection defines `collect_worker_store STORE [KEEP]`, which runs
// collectScript on the target at most once an hour per store, recorded by
// the store's `.collected` file, and only when the store holds more than the
// kept build (or any build, without one) or abandoned staging.
func inlineCollection() string {
	return `collect_worker_store() (
store=$1; keep=${2-}
set -- "$store"/*/hel
if { [ -n "$keep" ] && [ "$#" -le 1 ]; } || { [ -z "$keep" ] && [ ! -e "$1" ]; }; then
    found=0
    for p in "$store"/.upload-* "$store"/.transport-* "$store"/.gc-*; do
        [ -e "$p" ] && found=1 && break
    done
    [ "$found" = 1 ] || exit 0
fi
if [ -e "$store/.collected" ] && [ -z "$(find "$store/.collected" -mmin +60 -print)" ]; then exit 0; fi
set -- "$store" "$keep"
` + collectScript + `
touch -- "$store/.collected"
)
`
}

func scriptArgv(body string, args []string) []string {
	argv := []string{"sh", "-c", "export LC_ALL=C\n" + PromoteWorkerBinary + "\n" + inlineCollection() + "\n" + body, "mj-worker-store"}
	return append(argv, args...)
}

// collectScript takes STORE, a digest to keep, and optionally
// "bytes" to count reclaimed published binaries for a dormant store.
//
// Rename an old entry out of the published namespace before deciding
// whether it is unreferenced. A concurrent installer either pins it first,
// or sees a missing path and retries. Never remove a directory that an
// uploader owns.
const collectScript = `set -eu
store=$1; keep=${2-}
[ -d "$store" ] || exit 0
# Timed-out transfers may not be able to run their cleanup command. All live
# transfers in this daemon share the owner held by collection.
for upload in "$store"/.upload-* "$store"/.transport-*; do
    [ -d "$upload" ] && [ ! -L "$upload" ] || continue
    [ -n "$(find "$upload" -prune -mmin +1440 -print)" ] || continue
    rm -rf -- "$upload"
done
remove_retired_worker() {
    if [ "$2" = bytes ]; then size=$(wc -c < "$1") || size=0; fi
    rm -f -- "$1" || return 1
    if [ "$2" = bytes ]; then freed=$((freed + size)); fi
}
for retired in "$store"/.gc-*; do
    [ -d "$retired" ] && [ ! -L "$retired" ] || continue
    if [ ! -e "$retired/hel" ]; then
        rmdir -- "$retired" 2>/dev/null || true
        continue
    fi
    [ -n "$(find "$retired/hel" -type f -mmin +1440 -links 1 -print)" ] || continue
    remove_retired_worker "$retired/hel" "${3-}"
    rmdir -- "$retired"
done
for file in "$store"/*/hel; do
    [ -f "$file" ] && [ ! -L "${file%/hel}" ] || continue
    [ -n "$(find "$file" -type f -mmin +1440 -links 1 -print)" ] || continue
    dir=${file%/hel}; name=${dir##*/}
    case $name in *[!0123456789abcdef]*|'') continue;; esac
    [ ${#name} = 64 ] || continue
    [ "$name" != "$keep" ] || continue
    retired="$store/.gc-$name-$$"
    mv -- "$dir" "$retired" 2>/dev/null || continue
    if [ -n "$(find "$retired/hel" -type f -links 1 -print)" ]; then
        remove_retired_worker "$retired/hel" "${3-}"
    else
        mkdir -p -- "$dir"
        if [ ! -e "$dir/hel" ]; then
            ln -- "$retired/hel" "$dir/hel" || exit 1
        fi
        rm -f -- "$retired/hel"
    fi
    rmdir -- "$retired"
done`

// collect retires unused entries of the store at root, keeping keep (nil
// keeps none beyond the referenced ones).
func collect(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string, keep *string) error {
	keepArg := ""
	if keep != nil {
		keepArg = *keep
	}
	_, err := targets.ExecuteChecked(executor, script(core.SshTrafficClassControl, locator, collectScript,
		[]string{root, keepArg}, "collect unused Mjolnir worker binaries"))
	return err
}

func collectReporting(executor core.CommandExecutor, locator *core.TargetsTargetLocator, store string, keep *string) {
	if err := collect(executor, locator, store, keep); err != nil {
		slog.Warn("worker binary store collection failed", "store", store, "error", err.Error())
	}
}

// WorkerBinaryNameForTarget is the name InstallWorkerBinary publishes.
func WorkerBinaryNameForTarget(locator *core.TargetsTargetLocator, name string) string {
	if locator.HostOS().IsWindows() && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		return name + ".exe"
	}
	return name
}

func InstallWorkerBinary(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, worker WorkerInstall, name string) error {
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return err
	}
	os := locator.HostOS()
	name = WorkerBinaryNameForTarget(locator, name)
	destination := core.TextForSSH(os, core.JoinForSSH(os, root, name))
	return InstallWorkerBinaryAt(executor, locator, sessionID, worker, destination, &root)
}

// Exit statuses of the link script that mean "this entry cannot serve": the
// path is gone (or retired by a collector), or its bytes do not match.
const (
	linkMissing        = 75
	linkNoHardLinks    = 76
	linkDigestMismatch = 77
	// linkNoRoom: the container worker needs an upload the target has no
	// room for.
	linkNoRoom = 78
)

// InstallWorkerBinaryAt installs worker at destination. sessionRoot is the
// session's worker root, nil for an install outside one.
func InstallWorkerBinaryAt(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, worker WorkerInstall, destination string, sessionRoot *string) error {
	var source *string
	if path, ok := worker.HostBinary(); ok {
		if err := core.VerifyWorkerBuild(path); err != nil {
			return err
		}
		source = &path
	}
	return installBinaryAt(executor, locator, sessionID, source, destination, sessionRoot)
}

// InstallSessionExecutable installs a caller-verified executable through
// the same immutable stores and transport used by the worker. The store
// verifies the bytes at each hop.
func InstallSessionExecutable(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, source string, name string) (string, error) {
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return "", err
	}
	destination := core.Join(root, name)
	if err := installBinaryAt(executor, locator, sessionID, &source, core.Text(destination), &root); err != nil {
		return "", err
	}
	return destination, nil
}

// installBinaryAt installs source (nil: the container image's worker) at
// destination. sessionRoot is the session's worker root, nil for an install
// outside one.
func installBinaryAt(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, source *string, destination string, sessionRoot *string) error {
	if windows, ok := targets.WindowsTargetOf(locator); ok && source != nil {
		// A Windows host has its own store and link steps, and no registry
		// of pins to sweep: direct worker commands over SSH, Go on this machine.
		if windows.Local() {
			return installLocalWindowsWorkerBinary(executor, locator, sessionID, *source, destination)
		}
		return installWindowsWorkerBinary(executor, windows.SSH, locator, sessionID, *source, destination)
	}
	root, err := StoreRoot(locator, sessionID)
	if err != nil {
		return err
	}
	store := core.Text(root)
	// Register before any pin can be created. Registration and sweeping share
	// one session owner, so no sweep can use a snapshot predating a live pin.
	id, err := core.NewCommandID("link")
	if err != nil {
		return err
	}
	name := "hel.store-" + id
	if sessionRoot != nil {
		live, err := LiveStagingRegisterAndSweep(executor, locator, sessionID, *sessionRoot, name)
		if err != nil {
			return err
		}
		defer live.Release()
	}
	temporary := destination + "." + name
	if sessionRoot != nil {
		temporary = *sessionRoot + "/" + name
	}
	if source == nil {
		// Switching to an image link can release the last session reference
		// to a host-copied build. Image installs must collect that store too,
		// unless another holder of the store owns it now.
		collectGuard := StoreGateFor(locator, store).TryLock(sessionID, "collect unused worker binaries")
		allowCollect := "0"
		if collectGuard != nil {
			defer collectGuard.Release()
			allowCollect = "1"
		}
		_, err := targets.ExecuteChecked(executor, script(core.SshTrafficClassControl, locator,
			`set -eu; mkdir -p -- "${2%/*}"; ln -sfn -- "$1" "$2.next"; mv -f -- "$2.next" "$2"; case "$2" in */hel) rm -f -- "${2%/*}"/hel-control*;; esac; if [ "$4" = 1 ]; then collect_worker_store "$3" || echo 'worker binary store collection failed' >&2; fi`,
			[]string{ImageWorker, destination, store, allowCollect}, "link image worker and collect store"))
		return err
	}
	digest, err := core.WorkerExecutableDigest(*source)
	if err != nil {
		return err
	}
	switch locator.Kind {
	case core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshDocker, core.TargetsTargetLocatorSshAppleContainer:
		return installSSHContainer(executor, locator, sessionID, *source, destination, temporary, store, digest)
	default:
	}
	directory := store + "/" + digest
	cached := directory + "/hel"
	// A published build needs no store lock: the link script verifies the
	// digest of the private pin it creates. Only a missing or corrupt entry
	// takes the upload lock below. A collector in another daemon can retire
	// an entry before the link, so that explicitly unaccepted installation
	// retries with fresh bytes.
	publish := false
	for range 3 {
		if publish {
			if err := ensurePublished(executor, locator, sessionID, *source, store, digest); err != nil {
				return err
			}
		}
		linked, err := func() (core.CommandOutput, error) {
			// Collection runs in the link script, unless another holder of
			// the store owns it now; the claim lasts this attempt.
			collectGuard := StoreGateFor(locator, store).TryLock(sessionID, "collect unused worker binaries")
			allowCollect := "0"
			if collectGuard != nil {
				defer collectGuard.Release()
				allowCollect = "1"
			}
			command := func(mode string) core.CommandSpec {
				// A link moves only metadata; the copy fallback moves the
				// whole build, so it stays on the Bulk lane.
				class := core.SshTrafficClassBulk
				if mode == "link" {
					class = core.SshTrafficClassControl
				}
				return script(class, locator, linkSharedWorkerScript,
					[]string{allowCollect, cached, temporary, destination, digest, mode},
					"link shared Mjolnir worker into session")
			}
			link := command("link")
			linked, err := executor.Execute(&link)
			if err != nil {
				return core.CommandOutput{}, err
			}
			if linked.Status == linkNoHardLinks {
				if err := targets.EnsureRoomFor(locator, []string{temporary},
					func() (uint64, error) { return FileSize(*source) },
					"copy the replacement Mjolnir worker"); err != nil {
					return core.CommandOutput{}, err
				}
				copied := command("copy")
				return executor.Execute(&copied)
			}
			return linked, nil
		}()
		if err != nil {
			return err
		}
		switch linked.Status {
		case 0:
			// The link script collected after the pin existed, so this
			// install's own entry was linked.
			return nil
		case linkMissing, linkDigestMismatch:
			publish = true
		default:
			return fmt.Errorf("install shared Mjolnir worker: %s", lossyText(linked.Stderr))
		}
	}
	return errors.New("shared Mjolnir worker repeatedly retired during installation")
}

// linkSharedWorkerScript links (or, in `copy` mode, copies) the published
// build into a private pin, verifies its digest and promotes it.
const linkSharedWorkerScript = `set -eu
allow_collect=$1; shift
source=$1; temporary=$2; destination=$3
mkdir -p -- "${temporary%/*}" "${destination%/*}"
trap 'rm -f -- "$temporary"' EXIT
if [ "$5" = link ]; then
    if ! ln -- "$source" "$temporary" 2>/dev/null; then
        [ -f "$source" ] || exit 75
        # A concurrent publisher can create $source after the first ln fails.
        # Retry once now that $source exists so we only report no hard links
        # when ln fails against a present source.
        if ! ln -- "$source" "$temporary" 2>/dev/null; then
            [ -f "$source" ] || exit 75
            exit 76
        fi
    fi
else
    if ! cp -- "$source" "$temporary"; then
        # A collector in another controller can retire an unpinned source
        # after the failed link. Only that missing-source failure is retryable.
        [ -f "$source" ] || exit 75
        exit 1
    fi
fi
# The private link pins the inode even if another daemon collects the entry.
case $(uname -s) in Darwin) actual=$(shasum -a 256 -- "$temporary");; *) actual=$(sha256sum -- "$temporary");; esac
[ "${actual%% *}" = "$4" ] || { echo 'shared worker digest mismatch' >&2; exit 77; }
promote_worker_binary "$temporary" "$destination"
# This build serves every control subcommand, so a staged control worker has
# nothing left to do; its link would only pin a store entry.
case "$destination" in */hel) rm -f -- "${destination%/*}"/hel-control* ;; esac
if [ "$allow_collect" = 1 ]; then collect_worker_store "${source%/*/*}" "$4" || echo 'worker binary store collection failed' >&2; fi
`

// verifyUploadedWorkerScript checks an upload's digest before publication.
const verifyUploadedWorkerScript = `set -eu
case $(uname -s) in Darwin) actual=$(shasum -a 256 -- "$1");; *) actual=$(sha256sum -- "$1");; esac
[ "${actual%% *}" = "$2" ] || { echo 'uploaded Mjolnir worker digest mismatch' >&2; exit 1; }
`

// publishSharedWorkerScript publishes a verified upload into the store.
const publishSharedWorkerScript = `set -eu
mkdir -p -- "$2"
# Copies such as docker cp keep the source build's age; collection must see a
# fresh entry.
touch -- "$1"
# Atomic creation converges independent uploaders on the winning inode.
if [ ! -e "$2/hel" ]; then
    if ln -- "$1" "$2/hel" 2>/dev/null; then exit 0; fi
    if [ ! -e "$2/hel" ]; then
        mv -n -- "$1" "$2/hel"
        [ -e "$1" ] || exit 0
    fi
fi
case $(uname -s) in Darwin) actual=$(shasum -a 256 -- "$2/hel");; *) actual=$(sha256sum -- "$2/hel");; esac
if [ "${actual%% *}" != "$3" ]; then
    # A corrupt entry is replaced, never written through its existing inode.
    mv -f -- "$1" "$2/hel"
fi
`

// containerStoreScript runs inside an SSH container: in `hit` mode it pins
// and verifies the container store's build, otherwise it verifies the
// upload and publishes it into the store, then installs the pin.
const containerStoreScript = `export LC_ALL=C
set -eu
store=$1; digest=$2; temporary=$3; destination=$4; upload=$5; mode=$6
mkdir -p -- "${temporary%/*}" "${destination%/*}"
trap 'rm -f -- "$temporary"; rm -rf -- "$upload"' EXIT
cached="$store/$digest/hel"
if [ "$mode" = hit ]; then
    [ -f "$cached" ] || exit 75
    if ! ln -- "$cached" "$temporary" 2>/dev/null; then
        if ! cp -- "$cached" "$temporary"; then
            [ -f "$cached" ] || exit 75
            exit 1
        fi
    fi
else
    temporary_upload="$upload/hel"
    ln -- "$temporary_upload" "$temporary" 2>/dev/null || cp -- "$temporary_upload" "$temporary"
fi
case $(uname -s) in Darwin) actual=$(shasum -a 256 -- "$temporary");; *) actual=$(sha256sum -- "$temporary");; esac
[ "${actual%% *}" = "$digest" ] || { echo 'container worker digest mismatch' >&2; exit 77; }
if [ "$mode" != hit ]; then
    mkdir -p -- "$store/$digest"
    touch -- "$temporary"
    if ! ln -- "$temporary" "$cached" 2>/dev/null; then
        if [ ! -e "$cached" ]; then mv -n -- "$upload/hel" "$cached"; fi
        if [ -e "$upload/hel" ]; then
        case $(uname -s) in Darwin) actual=$(shasum -a 256 -- "$cached");; *) actual=$(sha256sum -- "$cached");; esac
        [ "${actual%% *}" = "$digest" ] || mv -f -- "$upload/hel" "$cached"
        fi
    fi
fi
chmod -- 700 "$temporary"
promote_worker_binary "$temporary" "$destination"
case "$destination" in */hel) rm -f -- "${destination%/*}"/hel-control* ;; esac
collect_worker_store "$store" "$digest" || echo 'worker binary store collection failed' >&2
`

// installSSHContainer installs a worker into an SSH container with one host
// script: it pins the container store's build when it is there and intact,
// and otherwise copies the build from the host store into the container,
// where it is verified once and published, cleaning up on exit or signal. A
// build missing from the host store is published there first.
func installSSHContainer(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, source, destination, temporary, store, digest string) error {
	endpoint, ok := locator.ContainerEndpoint()
	if !ok {
		return errors.New("container endpoint")
	}
	if endpoint.SSH == nil {
		return errors.New("SSH container host")
	}
	ssh := endpoint.SSH.Clone()
	host := core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &ssh,
		Workspace: ".local/share/hel/workspaces/" + sessionID,
	}
	hostRoot, err := StoreRoot(&host, sessionID)
	if err != nil {
		return err
	}
	hostStore := core.Text(hostRoot)
	transportID, err := core.NewCommandID("container-upload")
	if err != nil {
		return err
	}
	transport := hostStore + "/.transport-" + transportID
	uploadID, err := core.NewCommandID("container-upload")
	if err != nil {
		return err
	}
	upload := store + "/.upload-" + uploadID
	gate := StoreGateFor(locator, store)
	guard, err := LockGate(executor, gate, sessionID, "install container worker")
	if err != nil {
		return err
	}
	defer guard.Release()
	// A target without room can still pin a build its store already holds;
	// only an upload is refused for space.
	room := targets.EnsureRoomFor(locator, []string{upload},
		func() (uint64, error) { return FileSize(source) }, "stage container worker")
	canUpload := "0"
	if room == nil {
		canUpload = "1"
	}
	inner := PromoteWorkerBinary + "\n" + inlineCollection() + "\n" + containerStoreScript
	exec := shellWords(core.WithEngineArgv(append([]string{endpoint.Engine, "exec", endpoint.ContainerID}, core.InContainerArgs([]string{
		"sh", "-c", inner, "mj-container-store",
		store, digest, temporary, destination, upload,
	})...)))
	engineCommand := func(args []string) string {
		return shellWords(core.WithEngineArgv(append([]string{endpoint.Engine}, args...)))
	}
	mkdir := engineCommand([]string{"exec", endpoint.ContainerID, "mkdir", "-p", "--", upload})
	cleanup := engineCommand([]string{"exec", endpoint.ContainerID, "rm", "-rf", "--", upload})
	copyCommand := engineCommand([]string{"cp"}) + ` "$transport_path/hel" ` +
		core.PosixQuote(endpoint.ContainerID+":"+upload+"/hel")
	destinationDirectory, ok := pathParent(destination)
	if !ok {
		return errors.New("worker destination directory")
	}
	ownership := engineCommand(ContainerUploadOwnershipArgs(endpoint.Engine, endpoint.ContainerID,
		destinationDirectory, []string{upload + "/hel"}))
	body := `set -eu
rc=0
` + exec + ` hit || rc=$?
[ "$rc" -ne 0 ] || exit 0
case $rc in 75|77) ;; *) exit "$rc";; esac
[ "$4" = 1 ] || exit 78
[ -f "$1/$2/hel" ] || exit 75
transport=$3
need_upload_cleanup=0
cleanup_upload() {
    rc=$?
    trap - EXIT
    rm -rf -- "$transport" || echo 'host worker transport cleanup failed' >&2
    if [ "$need_upload_cleanup" -eq 1 ]; then ` + cleanup + ` || echo 'container upload cleanup failed' >&2; fi
    exit "$rc"
}
trap cleanup_upload EXIT
trap 'exit 1' HUP INT TERM
case "$transport" in /*) transport_path=$transport;; *) transport_path=$HOME/$transport;; esac
mkdir -p -- "$transport"
if ! ln -- "$1/$2/hel" "$transport/hel" 2>/dev/null; then
    if ! cp -- "$1/$2/hel" "$transport/hel"; then
        [ -f "$1/$2/hel" ] || exit 75
        exit 125 # The host failed and not the container (core.CommandSpec.WithWriterAt).
    fi
fi
need_upload_cleanup=1
` + mkdir + `
` + copyCommand + ` || exit 1 # The status of ` + "`podman cp`" + `, 125, would mean that the host failed.
` + ownership + `
` + exec + ` publish
need_upload_cleanup=0
if [ "$5" = 1 ]; then collect_worker_store "$1" "$2" || echo 'worker binary store collection failed' >&2; fi
`
	for range 3 {
		output, command, err := func() (core.CommandOutput, core.CommandSpec, error) {
			collectGuard := StoreGateFor(&host, hostStore).TryLock(sessionID, "collect unused worker binaries")
			allowCollect := "0"
			if collectGuard != nil {
				defer collectGuard.Release()
				allowCollect = "1"
			}
			command := script(core.SshTrafficClassControl, &host, body,
				[]string{hostStore, digest, transport, canUpload, allowCollect}, "install shared container worker").
				WithWriterAt(locator)
			output, err := executor.Execute(&command)
			return output, command, err
		}()
		if err != nil {
			return err
		}
		if output.Status == linkNoRoom {
			if room != nil {
				return room
			}
			return errors.New("container worker upload refused despite available space")
		}
		if output.Status == linkMissing || output.Status == linkDigestMismatch {
			if err := ensurePublished(executor, &host, sessionID, source, hostStore, digest); err != nil {
				return err
			}
			continue
		}
		_, err = core.CheckedCommandOutput(&command, output)
		return err
	}
	return errors.New("shared container worker repeatedly retired during installation")
}

// ensurePublished makes `{store}/{digest}/hel` exist with the right bytes.
// The lock is per build: the first holder uploads, verifies and publishes,
// and every later holder finds it published after acquiring and returns
// without a transfer. Builds that are already published never reach this
// function. Publication then owns the whole store, shared with collection,
// so a collector cannot retire the digest directory between its creation
// and the publishing link. Uploads are rare, so different builds waiting
// for each other here is cheap.
func ensurePublished(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, source, store, digest string) error {
	directory := store + "/" + digest
	gate := StoreGateFor(locator, directory)
	guard, err := LockGate(executor, gate, sessionID, "publish a worker build")
	if err != nil {
		return err
	}
	defer guard.Release()
	verify := InstalledFileDigestCommand(locator, directory+"/hel", "verify shared Mjolnir worker")
	if targets.InstalledDigestMatches(executor, &verify, digest) {
		return nil
	}
	storeOwner := StoreGateFor(locator, store)
	storeGuard, err := LockGate(executor, storeOwner, sessionID, "upload and collect worker builds")
	if err != nil {
		return err
	}
	defer storeGuard.Release()
	// Reclaim old builds before the capacity check below can refuse the
	// upload, even when this interval's collection already ran.
	collectReporting(executor, locator, store, &digest)
	id, err := core.NewCommandID("worker-store")
	if err != nil {
		return err
	}
	upload := store + "/.upload-" + id
	temporary := upload + "/hel"
	if err := targets.EnsureRoomFor(locator, []string{upload},
		func() (uint64, error) { return FileSize(source) },
		"stage the replacement Mjolnir worker"); err != nil {
		return err
	}
	batchCompleted := false
	transfer := func() error {
		if _, err := targets.ExecuteChecked(executor,
			core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"mkdir", "-p", upload}).
				WithPurpose("create private worker store upload")); err != nil {
			return err
		}
		if err := transferBinary(executor, locator, sessionID, source, temporary); err != nil {
			return err
		}
		steps := []core.CommandStep{
			core.NewCommandStep("verify uploaded Mjolnir worker",
				scriptArgv(verifyUploadedWorkerScript, []string{temporary, digest})),
			core.NewCommandStep("publish shared Mjolnir worker",
				scriptArgv(publishSharedWorkerScript, []string{temporary, directory, digest})),
			core.NewCommandStep("discard private worker store upload",
				[]string{"rm", "-rf", "--", upload}).BestEffortCleanup(),
		}
		command := core.LocatorCommand(core.SshTrafficClassControl, locator, core.StepScript(steps)).
			WithPurpose("publish shared Mjolnir worker")
		// A failed or disconnected batch may not have reached its EXIT trap.
		// Retry its idempotent discard through the executor's cleanup path.
		output, err := executor.Execute(&command)
		if err != nil {
			return err
		}
		batchCompleted = output.Status == 0
		for _, warning := range core.StepScriptWarnings(&output) {
			slog.Warn("worker store publication cleanup failed", "detail", warning)
		}
		_, err = core.CheckedCommandOutput(&command, output)
		return err
	}()
	if !batchCompleted {
		cleanup := core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"rm", "-rf", "--", upload}).
			WithPurpose("discard private worker store upload")
		output, err := executor.ExecuteCleanup(&cleanup)
		if err != nil || output.Status != 0 {
			slog.Warn("worker store upload cleanup failed", "result", cleanupResult(output, err))
		}
	}
	return transfer
}

// cleanupResult renders a cleanup's outcome for a log line, as Rust's
// `{:?}` of the `Result<CommandOutput>` shows it.
func cleanupResult(output core.CommandOutput, err error) string {
	if err != nil {
		return fmt.Sprintf("Err(%s)", err)
	}
	return fmt.Sprintf("Ok(CommandOutput { status: %d, stdout: %v, stderr: %v })", output.Status, output.Stdout, output.Stderr)
}

// transferBinary: SSH containers reuse the host store as their transport
// cache, then publish into their own filesystem. The private host link pins
// bytes during engine cp.
func transferBinary(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, source, destination string) error {
	switch locator.Kind {
	case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare:
		// This path already belongs to the private store upload. Stream the
		// worker, compressed, without the deadline reserved for the
		// surrounding commands.
		command := core.SSHCommand(core.SshTrafficClassBulk, locator.SSH, []string{
			"sh", "-c", `export LC_ALL=C; umask 077; cat > "$1" && chmod -- 700 "$1"`, "mj-upload", destination,
		}).GzipSSHStdin().WithPurpose("stage replacement Mjolnir worker").WithWritesPath(destination)
		input, err := os.Open(source)
		if err != nil {
			return rustIOError(err)
		}
		defer input.Close() //nolint:errcheck // read-only handle
		untimed := core.NewWithoutDeadline(executor)
		output, err := untimed.ExecuteWithStdin(&command, input)
		untimed.End()
		if err != nil {
			return err
		}
		_, err = core.CheckedCommandOutput(&command, output)
		return err
	case core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer, core.TargetsTargetLocatorSshNitro:
	default:
		plan, err := binaryUploadPlan(locator, sessionID, &source, destination, nil)
		if err != nil {
			return err
		}
		_, err = plan.Execute(executor)
		return err
	}
	ssh := *locator.SSH
	ssh.SSHArgs = slices.Clone(ssh.SSHArgs)
	host := core.TargetsTargetLocator{
		Kind:      core.TargetsTargetLocatorSshBare,
		SSH:       &ssh,
		Workspace: ".local/share/hel/workspaces/" + sessionID,
	}
	hostStore, err := StoreRoot(&host, sessionID)
	if err != nil {
		return err
	}
	id, err := core.NewCommandID("container-upload")
	if err != nil {
		return err
	}
	transport := core.Text(core.Join(hostStore, ".transport-"+id))
	pin := core.Text(core.Join(transport, "hel"))
	result := func() error {
		if _, err := targets.ExecuteChecked(executor,
			core.LocatorCommand(core.SshTrafficClassControl, &host, []string{"mkdir", "-p", transport}).
				WithPurpose("create private host worker transport")); err != nil {
			return err
		}
		if err := installBinaryAt(executor, &host, sessionID, &source, pin, nil); err != nil {
			return err
		}
		plan, err := binaryUploadPlan(locator, sessionID, &source, destination, &pin)
		if err != nil {
			return err
		}
		_, err = plan.Execute(executor)
		return err
	}()
	cleanup := core.LocatorCommand(core.SshTrafficClassControl, &host, []string{"rm", "-rf", "--", transport}).
		WithPurpose("discard host worker transport pin")
	output, cleanupErr := executor.ExecuteCleanup(&cleanup)
	if cleanupErr != nil || output.Status != 0 {
		slog.Warn("host worker transport pin cleanup failed", "result", cleanupResult(output, cleanupErr))
	}
	return result
}
