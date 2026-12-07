// Port of mj-controller/src/controller/checkpoint/leftovers.rs.

// The files a checkpoint writes in its worker root, and the sweep that
// removes them once no checkpoint can own them.

package controller

import (
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// How long a host-side snapshot archive copy is retained before expiry sweep.
const HostSnapshotCacheTtl time.Duration = 48 * 3600 * time.Second

const operationPrefix = "checkpoint"

// Whether a worker root entry is a file a checkpoint operation writes: its
// stage, its archive, or the temporary directory the worker seals a stage
// from.
func isCheckpointLeftover(name string) bool {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs is_checkpoint_leftover")
}

// What the startup sweep removed.
//
// Rust derives: Debug, Default, Clone, Copy, PartialEq, Eq
type CheckpointLeftovers struct {
	Count int
	Bytes uint64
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
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs sweep_local_checkpoint_leftovers")
}

func sweepCheckpointLeftoversIn(workers string, started time.Time, running []string, retainedMoveSnapshots map[string]struct{}, stop func() bool) CheckpointLeftovers {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs sweep_checkpoint_leftovers_in")
}

// Whether a checkpoint command runs from this worker root's own binary. It
// may still be writing the files the sweep would remove, and a writer
// recreates what is deleted underneath it.
func checkpointCommandRunning(root string, running []string) bool {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs checkpoint_command_running")
}

// How long a host that failed its sweep is left alone, by consecutive failure;
// the last delay repeats. Hosts are retried on a doubling schedule so a VM
// that is gone is probed at most every half hour, while a host with a brief
// outage is back within a minute or two.
// unported value: [60, 120, 240, 480, 900, 1800]
var hostSweepBackoffSeconds []int64

type hostSweepBackoff struct {
	failures int
	retryAt  time.Time
}

// The sweep's memory of unreachable hosts, per data directory so isolated
// instances never share it. It is a retry delay only: the rows themselves
// stay in SQLite, so a restarted daemon simply tries every host once.
func leftoversHostSweepBackoff() *Mutex[map[struct {
	V0 string
	V1 string
}]hostSweepBackoff] {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs host_sweep_backoff")
}

// Nested in `host_sweep_backoff` in Rust.
// unported value: std::sync::OnceLock::new()
var hostSweepBackoffLEDGER sessionruntime.OnceLock[Mutex[map[struct {
	V0 string
	V1 string
}]hostSweepBackoff]]

func hostSweepKey(host string) (string, string) {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs host_sweep_key")
}

func hostIsBackedOff(host string, now time.Time) bool {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs host_is_backed_off")
}

func recordHostSweepFailure(host string, now time.Time) {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs record_host_sweep_failure")
}

func clearHostSweepBackoff(host string) {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs clear_host_sweep_backoff")
}

// Remove one host's overdue copies in order. An SSH host that fails once is
// not asked about its remaining copies: they would fail the same way, after
// the same wait. It is left alone until its backoff expires.
func sweepHostSnapshotGroup(hostKey string, entries []store.HostSnapshotCacheEntry, executor core.CommandExecutor, now time.Time, stop func() bool) CheckpointLeftovers {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs sweep_host_snapshot_group")
}

// Remove overdue `host_snapshot_cache` copies whose `written_at + 48h <= now`,
// plus any orphaned temporary publish files older than `HOST_SNAPSHOT_CACHE_TTL`
// in the local snapshot cache directory.
//
// Each DB row is deleted ONLY after its file is confirmed removed (or already
// absent). If a host is unreachable, its row stays in SQLite for the next
// sweep. Distinct hosts are swept at the same time, so a slow or unreachable
// host never delays a healthy one, and a host that failed is skipped until its
// backoff (counted from the sweep's `now`) expires.
func SweepExpiredHostSnapshotCache(executor core.CommandExecutor, now time.Time, stop func() bool) CheckpointLeftovers {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs sweep_expired_host_snapshot_cache")
}

// The bytes the regular files under `path` hold, without following links.
func treeBytes(path string) uint64 {
	panic("unported: mj-controller/src/controller/checkpoint/leftovers.rs tree_bytes")
}
