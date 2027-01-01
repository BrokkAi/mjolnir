// Port of mj-controller/src/controller/checkpoint/leftovers.rs.

// The files a checkpoint writes in its worker root, and the sweep that
// removes them once no checkpoint can own them.

package controller

import (
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// How long a host-side snapshot archive copy is retained before expiry sweep.
const HostSnapshotCacheTtl time.Duration = 48 * 3600 * time.Second

const operationPrefix = "checkpoint"

// Whether a worker root entry is a file a checkpoint operation writes: its
// stage, its archive, or the temporary directory the worker seals a stage
// from.
func isCheckpointLeftover(name string) bool {
	if !utf8.ValidString(name) {
		return false
	}
	if strings.HasPrefix(name, checkpoint.CheckpointCaptureTemporaryPrefix) {
		return true
	}
	rest, ok := strings.CutPrefix(name, operationPrefix)
	if !ok {
		return false
	}
	rest, ok = strings.CutPrefix(rest, "-")
	if !ok {
		return false
	}
	nonce, ok := strings.CutSuffix(rest, "-stage")
	if !ok {
		nonce, ok = strings.CutSuffix(rest, ".hel.zip")
	}
	if !ok {
		return false
	}
	if len(nonce) != 32 {
		return false
	}
	for index := 0; index < len(nonce); index++ {
		byteValue := nonce[index]
		if !(byteValue >= '0' && byteValue <= '9' || byteValue >= 'a' && byteValue <= 'f') {
			return false
		}
	}
	return true
}

// What the startup sweep removed.
//
// Rust derives: Debug, Default, Clone, Copy, PartialEq, Eq
type CheckpointLeftovers struct {
	Count int
	Bytes uint64
}

// saturatingAdd is `u64::saturating_add`.
func saturatingAdd(a uint64, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// Remove the checkpoint files no checkpoint can still own from every local
// worker root, and log what that freed.
//
// A checkpoint removes its stage and its archive on every exit but one: a
// cancelled checkpoint leaves them, and so does a daemon that stops in the
// middle of one. A capture that is killed also leaves the temporary
// directory it was filling. Nothing else removes those, so daemon start
// does.
//
// A file is left alone while a checkpoint may still own it: when it changed
// after `started`, as the files of every checkpoint this daemon starts do,
// or when a checkpoint command still runs from its worker root, as one can
// after a daemon that stopped without stopping its children. Nothing is
// removed when the running processes cannot be listed. `stop` is asked
// between entries, so the sweep does not hold up shutdown; the next start
// finishes it.
//
// Only the local worker roots in this instance's data directory are swept.
// A remote target keeps what a cancelled checkpoint left there.
func SweepLocalCheckpointLeftovers(executor core.CommandExecutor, started time.Time, stop func() bool) CheckpointLeftovers {
	running, ok := workerlaunch.RunningProcessArguments(executor)
	if !ok {
		slog.Warn("left checkpoint files in local worker roots in place")
		return CheckpointLeftovers{}
	}
	// A Move owns its exported archive across daemon and worker restarts.
	// This inventory protects captures older than the sweep's cutoff; any
	// new capture after startup is already protected by its modification time.
	operations, err := store.LoadMoveOperations()
	if err != nil {
		slog.Warn("could not check Move snapshot ownership; leaving checkpoint files in place", "error", err.Error())
		return CheckpointLeftovers{}
	}
	retainedMoveSnapshots := map[string]struct{}{}
	for index := range operations {
		operation := &operations[index]
		if !operation.CheckpointRetained() {
			continue
		}
		if _, localBare := operation.SourceTarget.(core.TargetLocatorLocalBare); !localBare {
			continue
		}
		if operation.SourceSnapshot != nil {
			retainedMoveSnapshots[operation.SourceSnapshot.ArchivePath] = struct{}{}
		}
	}
	swept := sweepCheckpointLeftoversIn(core.CurrentDataLayout().WorkersDir(), started, running, retainedMoveSnapshots, stop)
	if swept.Count > 0 {
		slog.Info("removed checkpoint files that earlier checkpoints left in local worker roots",
			"count", swept.Count, "bytes", swept.Bytes)
	}
	return swept
}

func sweepCheckpointLeftoversIn(workers string, started time.Time, running []string, retainedMoveSnapshots map[string]struct{}, stop func() bool) CheckpointLeftovers {
	var swept CheckpointLeftovers
	roots, err := os.ReadDir(workers)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("could not scan local worker roots for checkpoint files",
				"path", workers, "error", err.Error())
		}
		return swept
	}
	for _, rootEntry := range roots {
		root := filepath.Join(workers, rootEntry.Name())
		if info, err := os.Lstat(root); err != nil || !info.IsDir() || checkpointCommandRunning(root, running) {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			slog.Warn("could not scan a local worker root for checkpoint files",
				"path", root, "error", err.Error())
			continue
		}
		for _, entry := range entries {
			if stop() {
				return swept
			}
			if !isCheckpointLeftover(entry.Name()) {
				continue
			}
			path := filepath.Join(root, entry.Name())
			if _, retained := retainedMoveSnapshots[path]; retained {
				continue
			}
			// A checkpoint never writes a link, so one with a checkpoint's
			// name is not followed or removed.
			info, err := os.Lstat(path)
			if err != nil {
				continue
			}
			if !info.ModTime().Before(started) {
				continue
			}
			var bytes uint64
			var removed error
			switch {
			case info.IsDir():
				bytes = treeBytes(path)
				removed = core.RemoveDirAllChecked(path)
			case info.Mode().IsRegular():
				bytes = uint64(info.Size())
				removed = os.Remove(path)
			default:
				continue
			}
			switch {
			case removed == nil:
				swept.Count++
				swept.Bytes = saturatingAdd(swept.Bytes, bytes)
			case errors.Is(removed, fs.ErrNotExist):
			default:
				slog.Warn("could not remove a checkpoint file left in a local worker root",
					"path", path, "error", removed.Error())
			}
		}
	}
	return swept
}

// Whether a checkpoint command runs from this worker root's own binary. It
// may still be writing the files the sweep would remove, and a writer
// recreates what is deleted underneath it.
func checkpointCommandRunning(root string, running []string) bool {
	binary := root + "/hel worker "
	for _, arguments := range running {
		subcommand, ok := strings.CutPrefix(arguments, binary)
		if !ok {
			continue
		}
		for _, name := range []string{"capture-checkpoint", "pack-checkpoint", "export-checkpoint"} {
			if strings.HasPrefix(subcommand, name) {
				return true
			}
		}
	}
	return false
}

// How long a host that failed its sweep is left alone, by consecutive failure;
// the last delay repeats. Hosts are retried on a doubling schedule so a VM
// that is gone is probed at most every half hour, while a host with a brief
// outage is back within a minute or two.
var hostSweepBackoffSeconds = []int64{60, 120, 240, 480, 900, 1800}

type hostSweepBackoff struct {
	failures  int
	retryAt   time.Time
	errorText string
}

// hostSweepLedgerKey names a host within one data directory.
type hostSweepLedgerKey struct {
	root string
	host string
}

// The sweep's memory of unreachable hosts, per data directory so isolated
// instances never share it. It is a retry delay only: the rows themselves
// stay in SQLite, so a restarted daemon simply tries every host once.
func leftoversHostSweepBackoff() *async.Mutex[map[hostSweepLedgerKey]hostSweepBackoff] {
	return hostSweepBackoffLedger
}

// Nested in `host_sweep_backoff` in Rust: the one ledger of the process.
var hostSweepBackoffLedger = async.NewMutex(map[hostSweepLedgerKey]hostSweepBackoff{})

func hostSweepKey(host string) (string, string) {
	return core.CurrentDataLayout().Root(), host
}

func hostSweepLedgerKeyOf(host string) hostSweepLedgerKey {
	root, name := hostSweepKey(host)
	return hostSweepLedgerKey{root: root, host: name}
}

func hostIsBackedOff(host string, now time.Time) bool {
	ledger := leftoversHostSweepBackoff()
	entries := ledger.Lock()
	defer ledger.Unlock()
	backoff, ok := (*entries)[hostSweepLedgerKeyOf(host)]
	return ok && backoff.retryAt.After(now)
}

// recordHostSweepFailure backs the host off and reports whether this failure
// is new for it: the first, or a different error from the last.
func recordHostSweepFailure(host string, now time.Time, failure string) bool {
	ledger := leftoversHostSweepBackoff()
	entries := ledger.Lock()
	defer ledger.Unlock()
	key := hostSweepLedgerKeyOf(host)
	backoff, ok := (*entries)[key]
	if !ok {
		backoff = hostSweepBackoff{failures: 0, retryAt: now}
	}
	delay := hostSweepBackoffSeconds[min(backoff.failures, len(hostSweepBackoffSeconds)-1)]
	report := backoff.errorText != failure
	backoff.errorText = failure
	backoff.failures++
	backoff.retryAt = now.Add(time.Duration(delay) * time.Second)
	(*entries)[key] = backoff
	return report
}

func clearHostSweepBackoff(host string) {
	ledger := leftoversHostSweepBackoff()
	entries := ledger.Lock()
	defer ledger.Unlock()
	delete(*entries, hostSweepLedgerKeyOf(host))
}

// Remove one host's overdue copies in order. An SSH host that fails once is
// not asked about its remaining copies: they would fail the same way, after
// the same wait. It is left alone until its backoff expires.
func sweepHostSnapshotGroup(hostKey string, entries []store.HostSnapshotCacheEntry, executor core.CommandExecutor, now time.Time, stop func() bool, config func() *core.Config, forgotten map[core.MachineID]int) CheckpointLeftovers {
	var swept CheckpointLeftovers
	host, err := parseHostCacheKey(hostKey)
	if err != nil {
		slog.Warn("skipping overdue host_snapshot_cache rows with invalid host key",
			"host", hostKey,
			"rows", len(entries),
			"error", alternateErrorText(err))
		return swept
	}
	// A legacy row and a tagged row can share an SSH target. Backoff
	// prevents another connection, never an independent local retirement.
	unreachable := hostIsBackedOff(hostKey, now)
	terminated := false
	ssh, remote := host.(hostCacheTargetSsh)
	managed := remote && sshTargetEc2Operation(&ssh.value) != ""
	if managed {
		if unreachable {
			return swept
		}
		terminated, err = sshTargetEc2Terminated(&ssh.value)
		if err != nil {
			if recordHostSweepFailure(hostKey, now, alternateErrorText(err)) {
				slog.Warn("could not check whether a snapshot cache host is terminated; keeping its rows for retry", "host", hostKey, "error", alternateErrorText(err))
			}
			return swept
		}
	}
	for _, entry := range entries {
		if stop() {
			return swept
		}
		// A copy whose removal failed is left alone for the host's backoff, so
		// one bad path is not retried on every sweep. The ledger's key is
		// opaque, so the path joins the host in it.
		pathKey := hostKey + " " + entry.Path
		if hostIsBackedOff(pathKey, now) {
			continue
		}
		removed := false
		if remote && !managed && entry.MachineID != nil && *entry.MachineID != "" {
			current := config()
			if current == nil {
				continue
			}
			removed = removedSSHMachine(&ssh.value, entry.MachineID, current)
		}
		var bytes uint64
		var err error
		if !removed && !terminated {
			if unreachable {
				continue
			}
			bytes, err = removeHostCacheFile(host, entry.Path, executor)
		}
		if err == nil {
			if !removed {
				clearHostSweepBackoff(hostKey)
			}
			deleted, deleteErr := store.DeleteHostSnapshotCacheEntry(entry.ID)
			if deleteErr != nil {
				if recordHostSweepFailure(pathKey, now, alternateErrorText(deleteErr)) {
					slog.Warn("could not delete expired host_snapshot_cache row; keeping it for retry", "row_id", entry.ID, "host", entry.Host, "error", alternateErrorText(deleteErr))
				}
			} else {
				clearHostSweepBackoff(pathKey)
				// Another pass may have removed the row, and counted it, first.
				if deleted {
					if removed {
						forgotten[*entry.MachineID]++
					}
					swept.Count++
					swept.Bytes = saturatingAdd(swept.Bytes, bytes)
				}
			}
			continue
		}
		key := pathKey
		if remote {
			var pathFailure *hostCachePathFailure
			if !errors.As(err, &pathFailure) {
				key = hostKey
			} else {
				// The host answered; only this path failed. Its other rows
				// are still worth trying.
				clearHostSweepBackoff(hostKey)
			}
		}
		if recordHostSweepFailure(key, now, alternateErrorText(err)) {
			slog.Warn("could not remove overdue host snapshot cache file; keeping row for retry", "row_id", entry.ID, "host", entry.Host, "path", entry.Path, "error", alternateErrorText(err))
		}
		if key == hostKey {
			unreachable = true
		}
	}
	return swept
}

// Remove overdue `host_snapshot_cache` copies whose `written_at + 48h <= now`,
// plus any orphaned temporary publish files older than `HOST_SNAPSHOT_CACHE_TTL`
// in the local snapshot cache directory.
//
// A removed SSH machine is never contacted. Forget its expired rows and
// warn that copies may remain. If a host is unreachable, its row stays for the next
// sweep. Distinct hosts are swept at the same time, so a slow or unreachable
// host never delays a healthy one, and a host that failed is skipped until its
// backoff (counted from the sweep's `now`) expires.
func SweepExpiredHostSnapshotCache(executor core.CommandExecutor, now time.Time, stop func() bool) CheckpointLeftovers {
	var swept CheckpointLeftovers
	cutoff := now.Add(-HostSnapshotCacheTtl)
	entries, err := store.ListOverdueHostSnapshotCacheEntries(core.FormatChronoRFC3339(cutoff))
	if err != nil {
		slog.Warn("could not query overdue host_snapshot_cache entries", "error", alternateErrorText(err))
		return swept
	}
	groups := map[string][]store.HostSnapshotCacheEntry{}
	for _, entry := range entries {
		groups[entry.Host] = append(groups[entry.Host], entry)
	}
	hosts := make([]string, 0, len(groups))
	for host := range groups {
		hosts = append(hosts, host)
	}
	config := sync.OnceValue(func() *core.Config {
		current, err := store.LoadConfig()
		if err != nil {
			slog.Warn("could not read the configuration for expired SSH snapshot copies; keeping records for retry", "error", err)
			return nil
		}
		return &current
	})
	sort.Strings(hosts)
	// Each host is swept on a goroutine of its own, so a slow or unreachable
	// host never holds back a healthy one.
	results := make([]CheckpointLeftovers, len(hosts))
	forgotten := make([]map[core.MachineID]int, len(hosts))
	var group sync.WaitGroup
	for index, host := range hosts {
		group.Add(1)
		go func() {
			defer group.Done()
			defer func() {
				if p := async.CapturePanic(recover()); p != nil {
					slog.Error("host snapshot cache sweep panicked", "panic", p.Error(), "stack", p.Stack)
				}
			}()
			forgotten[index] = make(map[core.MachineID]int)
			results[index] = sweepHostSnapshotGroup(host, groups[host], executor, now, stop, config, forgotten[index])
		}()
	}
	group.Wait()
	// A machine can have more than one recorded set of SSH arguments.
	counts := map[core.MachineID]int{}
	for i, result := range results {
		swept.Count += result.Count
		swept.Bytes = saturatingAdd(swept.Bytes, result.Bytes)
		for machine, n := range forgotten[i] {
			counts[machine] += n
		}
	}
	for _, machine := range slices.Sorted(maps.Keys(counts)) {
		count := counts[machine]
		warnRemovedHost(l10n.CountMsg(count, "SSH machine %s was removed. %d expired snapshot copy may remain on it.", "SSH machine %s was removed. %d expired snapshot copies may remain on it.", machine.String(), count))
	}
	// Also sweep orphaned temp files in the local snapshot cache directory
	// (both top-level and inside per-copy subdirectories).
	localDir := LocalSnapshotCacheDir()
	if localEntries, err := os.ReadDir(localDir); err == nil {
		cutoffSystem := time.Now().Add(-HostSnapshotCacheTtl)
		for _, entry := range localEntries {
			if stop() {
				return swept
			}
			path := filepath.Join(localDir, entry.Name())
			meta, err := os.Lstat(path)
			if err != nil {
				continue
			}
			if meta.IsDir() {
				if subEntries, err := os.ReadDir(path); err == nil {
					for _, sub := range subEntries {
						if stop() {
							return swept
						}
						if !utf8.ValidString(sub.Name()) || !strings.HasPrefix(sub.Name(), snapshotCacheTempPrefix) {
							continue
						}
						subPath := filepath.Join(path, sub.Name())
						subMeta, err := os.Lstat(subPath)
						if err != nil {
							continue
						}
						if !subMeta.Mode().IsRegular() || subMeta.ModTime().After(cutoffSystem) {
							continue
						}
						if os.Remove(subPath) == nil {
							swept.Count++
							swept.Bytes = saturatingAdd(swept.Bytes, uint64(subMeta.Size()))
						}
					}
				}
				if !meta.ModTime().After(cutoffSystem) {
					_ = os.Remove(path)
				}
				continue
			}
			if !utf8.ValidString(entry.Name()) || !strings.HasPrefix(entry.Name(), snapshotCacheTempPrefix) {
				continue
			}
			if !meta.Mode().IsRegular() || meta.ModTime().After(cutoffSystem) {
				continue
			}
			if os.Remove(path) == nil {
				swept.Count++
				swept.Bytes = saturatingAdd(swept.Bytes, uint64(meta.Size()))
			}
		}
	}
	if swept.Count > 0 {
		slog.Info("removed expired host snapshot cache archives", "count", swept.Count, "bytes", swept.Bytes)
	}
	return swept
}

// The bytes the regular files under `path` hold, without following links.
func treeBytes(path string) uint64 {
	entries, err := os.ReadDir(path)
	if err != nil {
		return 0
	}
	var total uint64
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		switch {
		case info.IsDir():
			total = saturatingAdd(total, treeBytes(filepath.Join(path, entry.Name())))
		case info.Mode().IsRegular():
			total = saturatingAdd(total, uint64(info.Size()))
		}
	}
	return total
}
