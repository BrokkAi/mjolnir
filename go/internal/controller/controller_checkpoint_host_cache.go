// Port of mj-controller/src/controller/checkpoint/host_cache.rs.

// Host-side snapshot archive cache (`host_snapshot_cache`).
//
// After a successful suspend, the verified archive is published atomically into
// host-owned storage (`<cache_dir>/<sha256>.hel.zip`) that outlives the
// session's environment. Resume on the same host verifies the cached file's
// SHA-256 and stages it locally instead of uploading from the daemon. Destroy
// removes all copies belonging to the session (including superseded copies),
// and a 48-hour expiry sweep removes overdue copies.

package controller

import (
	"io"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Prefix for temporary files written before atomic rename into the host
// snapshot cache directory.
const snapshotCacheTempPrefix = ".tmp-"

// Prefix of the placeholder `sha256` that records a retained suspend staging
// file on an SSH host. It is not 64 hex digits, so no lookup by a real digest
// returns it, while Destroy and the expiry sweep still find and remove it.
const hostStagingSHA256Prefix = "staging:"

// Portable remote SHA-256: reads the file named by `$p` and leaves its
// lowercase digest in `$actual`, exiting 45 when neither `sha256sum` nor
// `shasum` exists. Shared by cache verification and suspend promotion so the
// two never disagree on how a host hashes a file.
const portableSHA256Snippet = "if command -v sha256sum >/dev/null 2>&1; then actual=$(sha256sum -- \"$p\" | awk '{print $1}'); elif command -v shasum >/dev/null 2>&1; then actual=$(shasum -a 256 -- \"$p\" | awk '{print $1}'); else exit 45; fi; actual=$(printf '%s' \"$actual\" | tr 'A-F' 'a-f'); "

// Normalized host identity for `host_snapshot_cache.host`.
//
// Local targets share `"local"`; SSH targets serialize their `SshTarget`
// identity so two targets on the same SSH host share the same cache key and
// cleanup/expiry can reach the host without needing the target template to
// still exist in config.
type hostCacheTarget interface{ isHostCacheTarget() }

type hostCacheTargetLocal struct{}

type hostCacheTargetSsh struct {
	value core.SshTarget
}

func (hostCacheTargetLocal) isHostCacheTarget() {}
func (hostCacheTargetSsh) isHostCacheTarget()   {}

// Process-wide wakeup notifier so the daemon's 48-hour expiry timer re-checks
// SQLite whenever a new `host_snapshot_cache` row is published.
// unported value: OnceLock::new()
var cacheWakeup sessionruntime.OnceLock[*Notify]

func HostSnapshotCacheWakeup() *Notify {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs host_snapshot_cache_wakeup")
}

func notifyHostSnapshotCacheUpdated() {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs notify_host_snapshot_cache_updated")
}

// Compute the normalized `host_snapshot_cache.host` key for `locator`.
//
// Matches `targets_share_host` in `move_session/transport.rs`: all local
// targets map to `"local"` and SSH targets map by their `SshTarget`.
func HostCacheKey(locator *core.TargetsTargetLocator) string {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs host_cache_key")
}

func parseHostCacheKey(host string) (hostCacheTarget, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs parse_host_cache_key")
}

// Local host-owned directory for cached snapshot archives.
//
// Lives under the data directory so isolated `--instance` daemons
// and unit tests never share or clobber each other's snapshot cache.
func LocalSnapshotCacheDir() string {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs local_snapshot_cache_dir")
}

func cacheFilename(sha256Arg string) string {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs cache_filename")
}

// Rust: #[cfg(unix)]
func createPrivateDir(path string) error {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs create_private_dir")
}

// Rust also defines `create_private_dir` under #[cfg(not(unix))]; one Go declaration covers both.

// Rust: #[cfg(unix)]
func createPrivateFile(path string) (*os.File, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs create_private_file")
}

// Rust also defines `create_private_file` under #[cfg(not(unix))]; one Go declaration covers both.

// Best-effort atomic publish of a verified suspend archive from the daemon
// into the local host's snapshot cache. An SSH host already holds the archive
// and uses [`promote_host_snapshot_cache`] instead.
//
// Records the `host_snapshot_cache` row BEFORE writing the file, writes to a
// temporary file in the same directory, and renames to `<sha256>.hel.zip`.
// The daemon archive is the durable copy. Resume verifies the cache by hash
// and can upload the daemon archive on a miss, so suspend does not wait for
// an additional filesystem sync on the cache host. Errors are logged at WARN.
func PublishHostSnapshotCacheBestEffort(sessionID string, locator *core.TargetsTargetLocator, verifiedArchive string, sha256Arg string) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs publish_host_snapshot_cache_best_effort")
}

// Atomically publish `verified_archive` into the local host snapshot cache.
//
// Each row gets its own exclusive `<copy_id>/<sha256>.hel.zip` path so
// expiring an older row or destroying one session can never delete a file
// belonging to a newer suspend or another session.
func PublishHostSnapshotCache(sessionID string, locator *core.TargetsTargetLocator, verifiedArchive string, sha256Arg string) (string, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs publish_host_snapshot_cache")
}

// Record, before it is created, the retained host staging file of a suspend
// on an SSH container host, so Destroy and the expiry sweep remove it if the
// daemon stops before the suspend releases or promotes it. The row carries a
// placeholder digest that no lookup by a real digest matches.
func RecordHostStagingEntry(sessionID string, locator *core.TargetsTargetLocator, operationID string, stagingPath string) (int64, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs record_host_staging_entry")
}

// Forget a retained staging row whose file is gone or became a cache copy.
func RetireHostStagingEntry(rowID int64) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs retire_host_staging_entry")
}

// Remove a retained host staging file and retire its row once the file is
// confirmed gone. If the host cannot be reached the row stays, and the
// expiry sweep is woken so it reclaims the file.
func ReleaseHostStaging(locator *core.TargetsTargetLocator, stagingPath string, stagingRowID int64, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs release_host_staging")
}

// A verified archive that already sits on the cache host.
type HostCachePromotion struct {
	SessionID string
	Locator   *core.TargetsTargetLocator
	// The archive's path on the SSH host.
	SourceHostPath string
	// Remove the source once it is cached (a retained staging copy), rather
	// than leave it for its owner (a bare target's checkpoint archive).
	RemoveSource bool
	// The host's `$HOME` if the transfer already learned it.
	KnownRemoteHome *string
	SHA256          string
	// The durable row that owns `source_host_path` when `remove_source`.
	StagingRowID *int64
}

// [`promote_host_snapshot_cache`] for a suspend: the archive is already
// verified and durable on the daemon, so a failure only costs the resume a
// daemon upload. Errors are logged at WARN.
func PromoteHostSnapshotCacheBestEffort(promotion *HostCachePromotion, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs promote_host_snapshot_cache_best_effort")
}

// Install an archive that already sits on the cache host into its snapshot
// cache, in one SSH command and without sending any archive bytes: the host
// re-hashes the file, stages it inside the cache copy directory (a hard link,
// or a copy when the staging and cache directories are on different
// filesystems), and renames it into `<copy_id>/<sha256>.hel.zip`.
//
// A failure is reported, never answered by uploading the archive again. When
// `remove_source` is set, the staging file is removed on every outcome.
func PromoteHostSnapshotCache(promotion *HostCachePromotion, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs promote_host_snapshot_cache")
}

func promoteIntoHostCache(promotion *HostCachePromotion, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs promote_into_host_cache")
}

// Check `host_snapshot_cache` for `(host_cache_key(locator), expected_sha256)`.
//
// If a cached copy exists on the destination host and its SHA-256 matches
// `expected_sha256`, stage it into `remote_archive` without uploading from the
// daemon and return `Ok(true)`.
//
// If a cached entry is missing or its SHA-256 mismatches, delete the stale or
// corrupted file on the host (and remove its DB row once confirmed gone) and
// fall back to returning `Ok(false)` so the caller uploads from the daemon.
func TryStageHostSnapshotCache(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, expectedSHA256 string, remoteArchive string) (bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs try_stage_host_snapshot_cache")
}

type hostCacheVerification int

const (
	hostCacheVerificationValid hostCacheVerification = iota
	hostCacheVerificationMismatch
	hostCacheVerificationMissing
)

func verifyHostCacheEntry(host hostCacheTarget, path string, expectedSHA256 string, executor core.CommandExecutor) (hostCacheVerification, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs verify_host_cache_entry")
}

func stageVerifiedHostCacheToTarget(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, cachedPath string, remoteArchive string) error {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs stage_verified_host_cache_to_target")
}

func stageSSHContainerCache(executor core.CommandExecutor, ssh *core.SshTarget, engine string, container string, cachedPath string, remoteArchive string) error {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs stage_ssh_container_cache")
}

// What the remote removal script prints first, before it touches any file.
const remoteRemoveReachedMarker = "__mj_cache_rm_reached__"

// OpenSSH's own exit status for a connection that failed.
const sshTransportFailureStatus int32 = 255

// A removal that failed on a host that answered: the path, not the host, is
// the problem. Any other error from [`remove_host_cache_file`] on an SSH host
// means the host was not reached.
type hostCachePathFailure struct {
	value string
}

// Rust: `Display::fmt`.
func (h *hostCachePathFailure) Error() string {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs HostCachePathFailure::fmt")
}

// Remove a cached snapshot archive file from `host`.
//
// Succeeds if the file is removed OR was already absent. Returns `Err` if the
// host is unreachable or deletion fails so the caller retains the DB row.
func removeHostCacheFile(host hostCacheTarget, path string, executor core.CommandExecutor) (uint64, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs remove_host_cache_file")
}

// Forget every `host_snapshot_cache` row for the SSH host reached with
// `identity_file`, without touching the host: its VM is gone, so no file can
// be removed and a sweep could only retry the dead address. Returns the number
// of rows deleted. A machine with no store has none.
func RetireHostSnapshotCacheForSSHIdentity(identityFile string) (int, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs retire_host_snapshot_cache_for_ssh_identity")
}

// Remove all `host_snapshot_cache` copies belonging to `session_id` (including
// copies superseded by earlier suspends).
//
// Deletes each DB row ONLY after its file is confirmed removed or already
// absent. If a host is unreachable, retains the DB row and returns a visible
// warning for `DestroyOutcome.warnings`.
func CleanupSessionHostSnapshotCache(sessionID string, executor core.CommandExecutor) ([]string, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs cleanup_session_host_snapshot_cache")
}

// Best-effort load of `OriginDelta` repository packs from `archive_path` into
// the destination host's Git clone cache (`~/.cache/mjolnir/git/repos/<key>.git`),
// if one exists for that origin.
//
// Losing objects to Git GC is harmless; failures are logged and never fail
// restore.
func LoadSnapshotPackIntoCloneCacheBestEffort(locator *core.TargetsTargetLocator, archivePath string, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs load_snapshot_pack_into_clone_cache_best_effort")
}

func LoadSnapshotPackIntoCloneCache(locator *core.TargetsTargetLocator, archivePath string, executor core.CommandExecutor) (int, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs load_snapshot_pack_into_clone_cache")
}

func hostDirExists(host hostCacheTarget, dir string, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs host_dir_exists")
}

// Stream raw Git packfile bytes from `pack_reader` into an existing bare
// clone-cache mirror repository via `git -C <cache_repo> index-pack --stdin`.
// Returns `Ok(true)` if the bare repo existed and accepted the pack,
// `Ok(false)` if no clone cache existed.
func loadPackReaderIntoBareRepo(host hostCacheTarget, cacheRepo string, packReader *io.Reader, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs load_pack_reader_into_bare_repo")
}

func resolveSSHHome(ssh *core.SshTarget, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/checkpoint/host_cache.rs resolve_ssh_home")
}
