// Port of mj-controller/src/controller/checkpoint/host_cache.rs.

// Host-side snapshot archive cache (`host_snapshot_cache`).
//
// A cached archive outlives its session's environment. Resume on the same
// host verifies the cached file and can avoid another upload. Destroy and
// the 48-hour expiry sweep clean up copies. Live checkpoints no longer
// publish archives on Suspend, but older copies can still be present.

package controller

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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
// two never disagree on how a host hashes a file. The file is read on stdin,
// so the output names no file that `sha256sum` would escape (a backslash or
// newline in it prefixes the digest with a backslash).
const portableSHA256Snippet = "if command -v sha256sum >/dev/null 2>&1; then actual=$(sha256sum <\"$p\" | awk '{print $1}'); elif command -v shasum >/dev/null 2>&1; then actual=$(shasum -a 256 <\"$p\" | awk '{print $1}'); else exit 45; fi; actual=$(printf '%s' \"$actual\" | tr 'A-F' 'a-f'); "

// Normalized host identity for `host_snapshot_cache.host`.
//
// Local targets share `"local"`; SSH targets serialize their `SshTarget`
// identity so two targets on the same SSH host share the same cache key and
// cleanup/expiry can reach the host without needing the target template to
// still exist in config.
//
//sumtype:decl
type hostCacheTarget interface{ isHostCacheTarget() }

type hostCacheTargetLocal struct{}

type hostCacheTargetSsh struct {
	value core.SshTarget
}

func (hostCacheTargetLocal) isHostCacheTarget() {}
func (hostCacheTargetSsh) isHostCacheTarget()   {}

// Process-wide wakeup notifier so the daemon's 48-hour expiry timer re-checks
// SQLite whenever a new `host_snapshot_cache` row is published.
var cacheWakeup async.OnceLock[*async.Notify]

// HostSnapshotCacheWakeup is `get_or_init`: the first caller to set the
// notifier wins, and everyone gets that one.
func HostSnapshotCacheWakeup() *async.Notify {
	if existing, ok := cacheWakeup.Get(); ok {
		return existing
	}
	cacheWakeup.Set(async.NewNotify())
	existing, _ := cacheWakeup.Get()
	return existing
}

func notifyHostSnapshotCacheUpdated() {
	if notify, ok := cacheWakeup.Get(); ok {
		notify.NotifyOne()
	}
}

// Compute the normalized `host_snapshot_cache.host` key for `locator`.
//
// Matches `targets_share_host` in `move_session/transport.rs`: all local
// targets map to `"local"` and SSH targets map by their `SshTarget`.
func HostCacheKey(locator *core.TargetsTargetLocator) string {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorLocalPodman,
		core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorAppleContainer:
		return "local"
	default:
		encoded, err := core.SerdeJSON(locator.SSH)
		if err != nil {
			panic(fmt.Sprintf("serialize SshTarget for host_snapshot_cache: %v", err))
		}
		return "ssh:" + string(encoded)
	}
}

func parseHostCacheKey(host string) (hostCacheTarget, error) {
	if host == "local" {
		return hostCacheTargetLocal{}, nil
	}
	if encoded, ok := strings.CutPrefix(host, "ssh:"); ok {
		var ssh core.SshTarget
		if err := json.Unmarshal([]byte(encoded), &ssh); err != nil {
			return nil, fmt.Errorf("parse SSH host_snapshot_cache key %s: %w", core.RustDebugString(host), err)
		}
		return hostCacheTargetSsh{value: ssh}, nil
	}
	return nil, fmt.Errorf("unknown host_snapshot_cache host key %s", core.RustDebugString(host))
}

// Local host-owned directory for cached snapshot archives.
//
// Lives under the data directory so isolated `--instance` daemons
// and unit tests never share or clobber each other's snapshot cache.
func LocalSnapshotCacheDir() string {
	return core.CurrentDataLayout().SnapshotCacheDir()
}

func cacheFilename(sha256Arg string) string {
	return sha256Arg + ".hel.zip"
}

// Rust: #[cfg(unix)]
func createPrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o777); err != nil {
		return fmt.Errorf("create private snapshot cache directory %s: %w", path, err)
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return fmt.Errorf("set 0700 permissions on %s: %w", path, err)
	}
	return nil
}

// Rust also defines `create_private_dir` under #[cfg(not(unix))]; one Go declaration covers both.

// Rust: #[cfg(unix)]
func createPrivateFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create private temp snapshot cache file %s: %w", path, err)
	}
	if runtime.GOOS == "windows" {
		return file, nil
	}
	if err := file.Chmod(0o600); err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		return nil, fmt.Errorf("set 0600 permissions on %s: %w", path, err)
	}
	return file, nil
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
	if _, err := PublishHostSnapshotCache(sessionID, locator, verifiedArchive, sha256Arg); err != nil {
		slog.Warn("could not populate host snapshot cache after suspend",
			"session_id", sessionID,
			"sha256", sha256Arg,
			"host", HostCacheKey(locator),
			"error", alternateErrorText(err))
	}
}

// Atomically publish `verified_archive` into the local host snapshot cache.
//
// Each row gets its own exclusive `<copy_id>/<sha256>.hel.zip` path so
// expiring an older row or destroying one session can never delete a file
// belonging to a newer suspend or another session.
func PublishHostSnapshotCache(sessionID string, locator *core.TargetsTargetLocator, verifiedArchive string, sha256Arg string) (string, error) {
	hostKey := HostCacheKey(locator)
	writtenAt := core.FormatChronoRFC3339(time.Now())
	copyID, err := core.NewCommandID("copy")
	if err != nil {
		return "", err
	}
	host, err := parseHostCacheKey(hostKey)
	if err != nil {
		return "", err
	}
	if _, local := host.(hostCacheTargetLocal); !local {
		return "", errors.New("an SSH host promotes the archive it already holds with promote_host_snapshot_cache; uploading it again is not supported")
	}
	root := LocalSnapshotCacheDir()
	copyDir := filepath.Join(root, copyID)
	finalPath := filepath.Join(copyDir, cacheFilename(sha256Arg))
	// Record the DB row BEFORE writing the file.
	rowID, err := store.RecordHostSnapshotCacheEntry(sessionID, hostKey, sha256Arg, finalPath, writtenAt, new(core.MachineID(core.LocalMachineID)))
	if err != nil {
		return "", err
	}
	publish := func() error {
		if err := createPrivateDir(root); err != nil {
			return err
		}
		if err := createPrivateDir(copyDir); err != nil {
			return err
		}
		nonce, err := core.NewCommandID("snap")
		if err != nil {
			return err
		}
		tempPath := filepath.Join(copyDir, fmt.Sprintf("%s%s-%s", snapshotCacheTempPrefix, sha256Arg, nonce))
		writeErr := func() error {
			source, err := os.Open(verifiedArchive)
			if err != nil {
				return fmt.Errorf("open verified archive %s for host cache: %w", verifiedArchive, err)
			}
			defer source.Close() //nolint:errcheck // read-only handle
			dest, err := createPrivateFile(tempPath)
			if err != nil {
				return err
			}
			if _, err := io.Copy(dest, source); err != nil {
				dest.Close() //nolint:errcheck // already failing; the earlier error is reported
				return fmt.Errorf("copy archive into temp file %s: %w", tempPath, err)
			}
			if err := dest.Close(); err != nil {
				return fmt.Errorf("copy archive into temp file %s: %w", tempPath, err)
			}
			if err := os.Rename(tempPath, finalPath); err != nil {
				return fmt.Errorf("atomically publish snapshot cache file %s: %w", finalPath, err)
			}
			return nil
		}()
		if writeErr != nil {
			_ = os.Remove(tempPath)
			_ = os.Remove(copyDir)
		}
		return writeErr
	}()
	if publish != nil {
		if _, statErr := os.Stat(finalPath); statErr != nil {
			_, _ = store.DeleteHostSnapshotCacheEntry(rowID)
		}
		return "", publish
	}
	notifyHostSnapshotCacheUpdated()
	return finalPath, nil
}

// Record, before it is created, the retained host staging file of a suspend
// on an SSH container host, so Destroy and the expiry sweep remove it if the
// daemon stops before the suspend releases or promotes it. The row carries a
// placeholder digest that no lookup by a real digest matches.
func RecordHostStagingEntry(sessionID string, locator *core.TargetsTargetLocator, operationID string, stagingPath string, machineID *core.MachineID) (int64, error) {
	rowID, err := store.RecordHostSnapshotCacheEntry(sessionID, HostCacheKey(locator), hostStagingSHA256Prefix+operationID, stagingPath,
		core.FormatChronoRFC3339(time.Now()), machineID)
	if err != nil {
		return 0, err
	}
	// Wake the expiry task now: this suspend can be cancelled before it
	// promotes or releases the file, and the task may be sleeping on an
	// empty table.
	notifyHostSnapshotCacheUpdated()
	return rowID, nil
}

// Forget a retained staging row whose file is gone or became a cache copy.
func RetireHostStagingEntry(rowID int64) {
	if _, err := store.DeleteHostSnapshotCacheEntry(rowID); err != nil {
		slog.Warn("could not delete retained host staging row",
			"row_id", rowID,
			"error", alternateErrorText(err))
	}
}

// Remove a retained host staging file and retire its row once the file is
// confirmed gone. If the host cannot be reached the row stays, and the
// expiry sweep is woken so it reclaims the file.
func ReleaseHostStaging(locator *core.TargetsTargetLocator, stagingPath string, stagingRowID int64, executor core.CommandExecutor) {
	if err := sessionruntime.CleanupHostStaging(locator, stagingPath, executor); err != nil {
		slog.Warn("could not remove retained host staging; keeping its row for Destroy and expiry",
			"row_id", stagingRowID,
			"staging_path", stagingPath,
			"error", alternateErrorText(err))
		notifyHostSnapshotCacheUpdated()
		return
	}
	RetireHostStagingEntry(stagingRowID)
}

// A verified archive that already sits on the cache host.
type HostCachePromotion struct {
	MachineID *core.MachineID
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
	if _, err := PromoteHostSnapshotCache(promotion, executor); err != nil {
		slog.Warn("could not promote host archive into snapshot cache after suspend",
			"session_id", promotion.SessionID,
			"sha256", promotion.SHA256,
			"host", HostCacheKey(promotion.Locator),
			"error", alternateErrorText(err))
	}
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
	path, err := promoteIntoHostCache(promotion, executor)
	switch {
	case err == nil && promotion.StagingRowID != nil:
		// The script moved the file into the cache and removed the source.
		RetireHostStagingEntry(*promotion.StagingRowID)
	case err != nil && promotion.RemoveSource && promotion.StagingRowID != nil:
		ReleaseHostStaging(promotion.Locator, promotion.SourceHostPath, *promotion.StagingRowID, executor)
	case err != nil && promotion.RemoveSource:
		if cleanupErr := sessionruntime.CleanupHostStaging(promotion.Locator, promotion.SourceHostPath, executor); cleanupErr != nil {
			slog.Warn("could not remove host archive after failed snapshot cache promotion",
				"path", promotion.SourceHostPath,
				"error", alternateErrorText(cleanupErr))
		}
	}
	return path, err
}

func promoteIntoHostCache(promotion *HostCachePromotion, executor core.CommandExecutor) (string, error) {
	hostKey := HostCacheKey(promotion.Locator)
	host, err := parseHostCacheKey(hostKey)
	if err != nil {
		return "", err
	}
	sshHost, isSSH := host.(hostCacheTargetSsh)
	if !isSSH {
		return "", errors.New("only an SSH host can promote an archive it already holds into its snapshot cache")
	}
	ssh := sshHost.value
	sha256Arg := promotion.SHA256
	var remoteHome string
	if known := promotion.KnownRemoteHome; known != nil && strings.HasPrefix(strings.TrimSpace(*known), "/") {
		remoteHome = strings.TrimSpace(*known)
	} else {
		remoteHome, err = resolveSSHHome(&ssh, executor)
		if err != nil {
			return "", err
		}
	}
	copyID, err := core.NewCommandID("copy")
	if err != nil {
		return "", err
	}
	remoteRoot := remoteHome + "/.cache/mjolnir/snapshot-cache"
	remoteCopyDir := remoteRoot + "/" + copyID
	finalPath := remoteCopyDir + "/" + cacheFilename(sha256Arg)
	nonce, err := core.NewCommandID("snap")
	if err != nil {
		return "", err
	}
	tempPath := fmt.Sprintf("%s/%s%s-%s", remoteCopyDir, snapshotCacheTempPrefix, sha256Arg, nonce)
	rowID, err := store.RecordHostSnapshotCacheEntry(promotion.SessionID, hostKey, sha256Arg, finalPath, core.FormatChronoRFC3339(time.Now()), promotion.MachineID)
	if err != nil {
		return "", err
	}
	// The temporary file is created inside the copy directory so the final
	// rename is atomic whatever filesystem the source is on.
	script := "export LC_ALL=C; set -eu; umask 077; root=$1; dir=$2; tmp=$3; final=$4; source=$5; remove_source=$6; " +
		"expected=$7; [ -f \"$source\" ] || exit 44; p=$source; " + portableSHA256Snippet +
		"[ \"$actual\" = \"$expected\" ] || exit 46; " +
		"trap 'rm -f -- \"$tmp\"; rmdir -- \"$dir\" 2>/dev/null || true' EXIT; " +
		"trap 'exit 1' HUP INT TERM; " +
		"mkdir -p -- \"$root\" \"$dir\"; chmod 0700 \"$root\" \"$dir\"; " +
		"if ! ln -- \"$source\" \"$tmp\" 2>/dev/null; then cp -- \"$source\" \"$tmp\"; fi; " +
		"chmod 0600 \"$tmp\"; " +
		"mv -f -- \"$tmp\" \"$final\"; " +
		"trap - EXIT; " +
		"if [ \"$remove_source\" = 1 ]; then rm -f -- \"$source\"; fi"
	removeSource := "0"
	if promotion.RemoveSource {
		removeSource = "1"
	}
	command := core.SSHCommandOwned(core.SshTrafficClassControl, &ssh, []string{
		"sh", "-c", script, "hel-snapshot-cache-promote",
		remoteRoot,
		remoteCopyDir,
		tempPath,
		finalPath,
		promotion.SourceHostPath,
		removeSource,
		strings.ToLower(sha256Arg),
	}).WithPurpose("promote host archive into snapshot cache").WithWritesPath(finalPath)
	var failure error
	var nothingWritten bool
	output, execErr := executor.Execute(&command)
	switch {
	case execErr == nil && output.Status == 0:
		notifyHostSnapshotCacheUpdated()
		return finalPath, nil
	case execErr == nil:
		// The script exits 44, 45 and 46 before it creates anything.
		// Any other status may come after `mv` or `rm`, and 255 is a
		// dropped SSH session, so the file's fate is unknown.
		var reason string
		switch output.Status {
		case 44:
			reason = "the host archive is missing"
		case 45:
			reason = "the host has neither sha256sum nor shasum"
		case 46:
			reason = "the host archive's SHA-256 differs from the verified archive"
		default:
			reason = strings.TrimSpace(core.LossyUTF8(output.Stderr))
		}
		failure = fmt.Errorf("host snapshot cache promotion failed with status %d: %s", output.Status, reason)
		nothingWritten = output.Status >= 44 && output.Status <= 46
	default:
		failure = execErr
	}
	if nothingWritten {
		_, _ = store.DeleteHostSnapshotCacheEntry(rowID)
	} else {
		// The file may exist on the host: keep the row so Destroy and expiry
		// reclaim it.
		notifyHostSnapshotCacheUpdated()
	}
	return "", failure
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
	if windows, ok := targets.WindowsTargetOf(locator); ok && !windows.Local() {
		return false, nil
	}
	hostKey := HostCacheKey(locator)
	entries, err := store.LookupHostSnapshotCacheEntries(hostKey, expectedSHA256)
	if err != nil {
		return false, err
	}
	if len(entries) == 0 {
		return false, nil
	}
	hostTarget, err := parseHostCacheKey(hostKey)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		verification, err := verifyHostCacheEntry(hostTarget, entry.Path, expectedSHA256, executor)
		if err != nil {
			slog.Warn("could not verify host snapshot cache archive; falling back to daemon upload",
				"session_id", sessionID,
				"sha256", expectedSHA256,
				"path", entry.Path,
				"error", alternateErrorText(err))
			continue
		}
		switch verification {
		case hostCacheVerificationValid:
			if err := stageVerifiedHostCacheToTarget(executor, locator, sessionID, entry.Path, remoteArchive); err != nil {
				slog.Warn("could not stage verified host snapshot cache archive; falling back to daemon upload",
					"session_id", sessionID,
					"sha256", expectedSHA256,
					"path", entry.Path,
					"error", alternateErrorText(err))
				continue
			}
			slog.Info("reused verified host snapshot cache archive on resume",
				"session_id", sessionID,
				"sha256", expectedSHA256,
				"host", hostKey)
			return true, nil
		case hostCacheVerificationMismatch:
			slog.Warn("host snapshot cache checksum mismatch; removing corrupted entry",
				"session_id", sessionID,
				"sha256", expectedSHA256,
				"path", entry.Path)
			if _, err := removeHostCacheFile(hostTarget, entry.Path, executor); err == nil {
				_, _ = store.DeleteHostSnapshotCacheEntry(entry.ID)
			}
		case hostCacheVerificationMissing:
			// Leave missing entries for expiry/destroy cleanup rather than
			// deleting rows here: a concurrent publisher writes the row
			// before renaming the final archive into place.
			slog.Debug("host snapshot cache file not present at final path; skipping",
				"session_id", sessionID,
				"sha256", expectedSHA256,
				"path", entry.Path)
		}
	}
	return false, nil
}

type hostCacheVerification int

const (
	hostCacheVerificationValid hostCacheVerification = iota
	hostCacheVerificationMismatch
	hostCacheVerificationMissing
)

func verifyHostCacheEntry(host hostCacheTarget, path string, expectedSHA256 string, executor core.CommandExecutor) (hostCacheVerification, error) {
	switch host := host.(type) {
	case hostCacheTargetLocal:
		if _, err := os.Stat(path); err != nil {
			return hostCacheVerificationMissing, nil
		}
		actual, err := checkpoint.CheckpointSha256(path)
		if err != nil {
			if _, statErr := os.Stat(path); statErr != nil {
				return hostCacheVerificationMissing, nil
			}
			return 0, err
		}
		if strings.EqualFold(actual, expectedSHA256) {
			return hostCacheVerificationValid, nil
		}
		return hostCacheVerificationMismatch, nil
	case hostCacheTargetSsh:
		script := "set -eu; p=$1; [ -f \"$p\" ] || exit 44; " + portableSHA256Snippet + "printf '%s\\n' \"$actual\""
		command := core.SSHCommandOwned(core.SshTrafficClassControl, &host.value, []string{
			"sh", "-c", script, "hel-snapshot-cache-verify", path,
		}).WithPurpose("verify host snapshot cache archive checksum")
		output, err := executor.Execute(&command)
		if err != nil {
			return 0, err
		}
		if output.Status == 44 {
			return hostCacheVerificationMissing, nil
		}
		if output.Status != 0 {
			return 0, fmt.Errorf("remote checksum verification failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		actual := strings.TrimSpace(core.LossyUTF8(output.Stdout))
		if strings.EqualFold(actual, expectedSHA256) {
			return hostCacheVerificationValid, nil
		}
		return hostCacheVerificationMismatch, nil
	}
	panic(fmt.Sprintf("unknown host cache target %T", host))
}

func stageVerifiedHostCacheToTarget(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, cachedPath string, remoteArchive string) error {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare:
		// Local bare targets read the archive directly from the host path.
		return nil
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorAppleContainer:
		return uploadCheckpointSpec(executor, locator, sessionID, cachedPath, remoteArchive)
	case core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare, core.TargetsTargetLocatorAwsEc2:
		script := "export LC_ALL=C; set -eu; src=$1; dst=$2; mkdir -p -- \"$(dirname -- \"$dst\")\"; cp -f -- \"$src\" \"$dst\""
		command := core.SSHCommandOwned(core.SshTrafficClassControl, locator.SSH, []string{
			"sh", "-c", script, "hel-snapshot-cache-stage", cachedPath, remoteArchive,
		}).WithPurpose("stage host snapshot cache archive on SSH bare target").WithWritesPath(remoteArchive)
		output, err := executor.Execute(&command)
		if err != nil {
			return err
		}
		if output.Status != 0 {
			return fmt.Errorf("stage host snapshot cache on SSH bare failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return nil
	case core.TargetsTargetLocatorSshPodman:
		return stageSSHContainerCache(executor, locator.SSH, "podman", locator.ContainerID, cachedPath, remoteArchive)
	case core.TargetsTargetLocatorSshDocker:
		return stageSSHContainerCache(executor, locator.SSH, "docker", locator.ContainerID, cachedPath, remoteArchive)
	case core.TargetsTargetLocatorSshAppleContainer:
		return stageSSHContainerCache(executor, locator.SSH, "container", locator.ContainerID, cachedPath, remoteArchive)
	case core.TargetsTargetLocatorSshNitro:
		return errors.New("SshNitro does not support direct host-to-container cp staging")
	}
	panic(fmt.Sprintf("unknown target locator kind %q", locator.Kind))
}

func stageSSHContainerCache(executor core.CommandExecutor, ssh *core.SshTarget, engine string, container string, cachedPath string, remoteArchive string) error {
	command := core.CommandOverSSH(core.SshTrafficClassBulk, core.ContainerUpload(engine, cachedPath, container, remoteArchive), ssh).
		WithPurpose("copy host snapshot cache archive into remote container")
	output, err := executor.Execute(&command)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("remote container cp from host snapshot cache failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return nil
}

// What the remote removal script prints first, before it touches any file.
const remoteRemoveReachedMarker = "__mj_cache_rm_reached__"

// OpenSSH's own exit status for a connection that failed.
const sshTransportFailureStatus = 255

// A removal that failed on a host that answered: the path, not the host, is
// the problem. Any other error from [`remove_host_cache_file`] on an SSH host
// means the host was not reached.
type hostCachePathFailure struct {
	value string
}

// Rust: `Display::fmt`.
func (h *hostCachePathFailure) Error() string {
	return h.value
}

// Remove a cached snapshot archive file from `host`.
//
// Succeeds if the file is removed OR was already absent. Returns `Err` if the
// host is unreachable or deletion fails so the caller retains the DB row.
func removeHostCacheFile(host hostCacheTarget, path string, executor core.CommandExecutor) (uint64, error) {
	switch host := host.(type) {
	case hostCacheTargetLocal:
		info, err := os.Lstat(path)
		var bytes uint64
		switch {
		case err == nil && info.Mode().IsRegular():
			bytes = uint64(info.Size())
		case err == nil:
			return 0, nil
		case errors.Is(err, fs.ErrNotExist):
			return 0, nil
		default:
			return 0, fmt.Errorf("inspect local snapshot cache file %s: %w", path, err)
		}
		var removed uint64
		var removeErr error
		if err := os.Remove(path); err == nil {
			removed = bytes
		} else if !errors.Is(err, fs.ErrNotExist) {
			removeErr = fmt.Errorf("remove local snapshot cache file %s: %w", path, err)
		}
		if removeErr == nil {
			if parent, ok := core.HostPathParent(path); ok && !core.HostPathEqual(parent, LocalSnapshotCacheDir()) {
				if entries, err := os.ReadDir(parent); err == nil {
					for _, entry := range entries {
						if strings.HasPrefix(entry.Name(), ".tmp-") {
							_ = os.Remove(filepath.Join(parent, entry.Name()))
						}
					}
				}
				_ = os.Remove(parent)
			}
		}
		return removed, removeErr
	case hostCacheTargetSsh:
		// Only a per-copy directory of the snapshot cache is ever swept
		// or removed. A retained suspend staging file lives in the shared
		// `.local/share/hel/transfers` directory, which stays.
		script := "set -eu; printf '%s\\n' " + remoteRemoveReachedMarker + "; " +
			"p=$1; dir=$(dirname -- \"$p\"); " +
			"rm -f -- \"$p\"; " +
			"case \"$dir\" in " +
			"*/.cache/mjolnir/snapshot-cache/*|.cache/mjolnir/snapshot-cache/*) " +
			"for tmp in \"$dir\"/.tmp-*; do " +
			"[ -e \"$tmp\" ] || continue; " +
			"rm -f -- \"$tmp\"; " +
			"done; " +
			"rmdir -- \"$dir\" 2>/dev/null || true ;; " +
			"esac"
		command := core.SSHCommandOwned(core.SshTrafficClassControl, &host.value, []string{
			"sh", "-c", script, "hel-snapshot-cache-remove", path,
		}).WithPurpose("remove host snapshot cache archive")
		output, err := executor.Execute(&command)
		if err != nil {
			return 0, err
		}
		if output.Status == 0 {
			return 0, nil
		}
		message := fmt.Sprintf("remove remote snapshot cache file failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		// The script announces itself before touching anything, so its
		// marker proves the host answered and the failure is this path's.
		reached := false
		if output.Status != sshTransportFailureStatus {
			for _, line := range rustLines(core.LossyUTF8(output.Stdout)) {
				if line == remoteRemoveReachedMarker {
					reached = true
					break
				}
			}
		}
		if reached {
			return 0, &hostCachePathFailure{value: message}
		}
		return 0, errors.New(message)
	}
	panic(fmt.Sprintf("unknown host cache target %T", host))
}

// Forget every `host_snapshot_cache` row for the SSH host reached with
// `identity_file`, without touching the host: its VM is gone, so no file can
// be removed and a sweep could only retry the dead address. Returns the number
// of rows deleted. A machine with no store has none.
func RetireHostSnapshotCacheForSSHIdentity(identityFile string) (int, error) {
	if _, err := os.Stat(store.DatabasePath()); err != nil {
		return 0, nil
	}
	entries, err := store.ListAllHostSnapshotCacheEntries()
	if err != nil {
		return 0, err
	}
	retired := 0
	for _, entry := range entries {
		host, err := parseHostCacheKey(entry.Host)
		if err != nil {
			continue
		}
		sshHost, isSSH := host.(hostCacheTargetSsh)
		if !isSSH {
			continue
		}
		// Another host's extra_args can name the destroyed host's key too.
		if identity, ok := core.SSHMachineIdentity(&sshHost.value); !ok || !core.HostPathEqual(identity, identityFile) {
			continue
		}
		deleted, err := store.DeleteHostSnapshotCacheEntry(entry.ID)
		if err != nil {
			return 0, err
		}
		if deleted {
			retired++
		}
	}
	return retired, nil
}

// Remove all `host_snapshot_cache` copies belonging to `session_id` (including
// copies superseded by earlier suspends).
//
// Deletes each DB row ONLY after its file is confirmed removed or already
// absent. If a host is unreachable, retains the DB row and returns a visible
// warning for `DestroyOutcome.warnings`.
func CleanupSessionHostSnapshotCache(sessionID string, executor core.CommandExecutor, config *core.Config) ([]string, error) {
	entries, err := store.ListHostSnapshotCacheEntriesForSession(sessionID)
	if err != nil {
		return nil, err
	}
	warnings := []string{}
	for _, entry := range entries {
		host, err := parseHostCacheKey(entry.Host)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("Could not remove host snapshot cache entry %s for session %s: %s",
				entry.Path, sessionID, alternateErrorText(err)))
			continue
		}
		if ssh, ok := host.(hostCacheTargetSsh); ok && removedSSHMachine(&ssh.value, entry.MachineID, config) {
			// The expiry sweep reports and forgets removed machines.
			continue
		}
		if _, err := removeHostCacheFile(host, entry.Path, executor); err != nil {
			slog.Warn("could not remove host snapshot cache archive during Destroy; keeping row for expiry sweep",
				"session_id", sessionID,
				"host", entry.Host,
				"path", entry.Path,
				"error", alternateErrorText(err))
			warnings = append(warnings, fmt.Sprintf("Cleanup of the host snapshot cache archive %s on host %s failed during Destroy for session %s. Resources may remain; details are in the daemon logs.",
				entry.Path, entry.Host, sessionID))
			continue
		}
		if _, err := store.DeleteHostSnapshotCacheEntry(entry.ID); err != nil {
			slog.Warn("could not delete host_snapshot_cache row after removing file",
				"session_id", sessionID,
				"row_id", entry.ID,
				"error", alternateErrorText(err))
		}
	}
	return warnings, nil
}

// Best-effort load of `OriginDelta` repository packs from `archive_path` into
// the destination host's Git clone cache (`~/.cache/mjolnir/git/repos/<key>.git`),
// if one exists for that origin.
//
// `manifest` must be the manifest of the archive restore just verified. The
// archive is not verified again: restore already did that, and a resume with
// no eligible pack needs no archive work at all.
//
// Losing objects to Git GC is harmless; failures are logged and never fail
// restore.
func LoadSnapshotPackIntoCloneCacheBestEffort(locator *core.TargetsTargetLocator, archivePath string, manifest *core.ArchiveManifest, executor core.CommandExecutor) {
	if _, err := LoadSnapshotPackIntoCloneCache(locator, archivePath, manifest, executor); err != nil {
		slog.Debug("skipped loading OriginDelta pack into host clone cache",
			"archive", archivePath,
			"host", HostCacheKey(locator),
			"error", alternateErrorText(err))
	}
}

func LoadSnapshotPackIntoCloneCache(locator *core.TargetsTargetLocator, archivePath string, manifest *core.ArchiveManifest, executor core.CommandExecutor) (int, error) {
	if windows, ok := targets.WindowsTargetOf(locator); ok && !windows.Local() {
		return 0, nil
	}
	if manifest == nil {
		return 0, errors.New("clone cache pack load requires the verified archive manifest")
	}
	type packEntry struct{ origin, packPath string }
	var packEntries []packEntry
	for _, repository := range manifest.Repositories {
		if repository.OriginDeltaPackPath == nil {
			continue
		}
		origin := repository.Metadata.Origin
		if origin == "" {
			continue
		}
		packEntries = append(packEntries, packEntry{origin: origin, packPath: *repository.OriginDeltaPackPath})
	}
	if len(packEntries) == 0 {
		return 0, nil
	}
	hostTarget, err := parseHostCacheKey(HostCacheKey(locator))
	if err != nil {
		return 0, err
	}
	var hostHome string
	switch host := hostTarget.(type) {
	case hostCacheTargetLocal:
		home, ok := core.UserHome()
		if !ok {
			return 0, fmt.Errorf("resolve local HOME for clone cache: %w", errors.New("environment variable not found"))
		}
		hostHome = home
	case hostCacheTargetSsh:
		hostHome, err = resolveSSHHome(&host.value, executor)
		if err != nil {
			return 0, err
		}
	}
	var archive *zip.ReadCloser
	defer func() {
		if archive != nil {
			archive.Close() //nolint:errcheck // read-only handle
		}
	}()
	loaded := 0
	for _, entry := range packEntries {
		relativeMirror := buildcache.MirrorRepoRelativePath(entry.origin)
		cacheRepo := hostCacheMirrorPath(hostTarget, hostHome, relativeMirror)
		// Check whether the target clone-cache mirror exists FIRST, before
		// opening or decompressing any pack entry from the archive.
		exists, err := hostDirExists(hostTarget, cacheRepo, executor)
		if err != nil {
			return 0, err
		}
		if !exists {
			continue
		}
		if archive == nil {
			opened, err := zip.OpenReader(archivePath)
			if err != nil {
				return 0, fmt.Errorf("read zip archive %s: %w", archivePath, err)
			}
			archive = opened
		}
		var packFile *zip.File
		for _, candidate := range archive.File {
			if candidate.Name == entry.packPath {
				packFile = candidate
				break
			}
		}
		if packFile == nil {
			continue
		}
		accepted, err := loadZipPackIntoBareRepo(hostTarget, cacheRepo, packFile, entry.packPath, executor)
		if err != nil {
			return 0, err
		}
		if accepted {
			loaded++
		}
	}
	return loaded, nil
}

// hostCacheMirrorPath joins a local filesystem path with local path rules.
func hostCacheMirrorPath(host hostCacheTarget, home, relative string) string {
	if _, local := host.(hostCacheTargetLocal); local {
		return filepath.Join(home, filepath.FromSlash(relative))
	}
	return home + "/" + relative
}

// loadZipPackIntoBareRepo spools one zip pack entry to a temporary file and
// streams it into `git index-pack --stdin` in O(1) daemon memory. The spool
// goes with the call, as Rust's `NamedTempFile` goes at the end of its loop
// iteration.
func loadZipPackIntoBareRepo(host hostCacheTarget, cacheRepo string, packFile *zip.File, packPath string, executor core.CommandExecutor) (bool, error) {
	entry, err := packFile.Open()
	if err != nil {
		return false, fmt.Errorf("spool OriginDelta pack %s: %w", packPath, err)
	}
	defer entry.Close()
	spool, err := os.CreateTemp("", "clone-cache-pack-")
	if err != nil {
		return false, fmt.Errorf("create temporary spool file for clone-cache pack load: %w", err)
	}
	defer func() {
		spool.Close() //nolint:errcheck // spool already read back and removed next: closing it cannot lose data
		_ = os.Remove(spool.Name())
	}()
	copied, err := io.Copy(spool, entry)
	if err != nil {
		return false, fmt.Errorf("spool OriginDelta pack %s: %w", packPath, err)
	}
	if copied == 0 {
		return false, nil
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return loadPackReaderIntoBareRepo(host, cacheRepo, spool, executor)
}

func hostDirExists(host hostCacheTarget, dir string, executor core.CommandExecutor) (bool, error) {
	switch host := host.(type) {
	case hostCacheTargetLocal:
		info, err := os.Stat(dir)
		return err == nil && info.IsDir(), nil
	case hostCacheTargetSsh:
		command := core.SSHCommandOwned(core.SshTrafficClassControl, &host.value, []string{
			"sh", "-c", "test -d \"$1\"", "hel-clone-cache-exists", dir,
		}).WithPurpose("check whether remote clone-cache mirror exists")
		output, err := executor.Execute(&command)
		if err != nil {
			return false, err
		}
		return output.Status == 0, nil
	}
	panic(fmt.Sprintf("unknown host cache target %T", host))
}

// Stream raw Git packfile bytes from `pack_reader` into an existing bare
// clone-cache mirror repository via `git -C <cache_repo> index-pack --stdin`.
// Returns `Ok(true)` if the bare repo existed and accepted the pack,
// `Ok(false)` if no clone cache existed.
func loadPackReaderIntoBareRepo(host hostCacheTarget, cacheRepo string, packReader io.Reader, executor core.CommandExecutor) (bool, error) {
	switch host := host.(type) {
	case hostCacheTargetLocal:
		if info, err := os.Stat(cacheRepo); err != nil || !info.IsDir() {
			return false, nil
		}
		command := core.NewCommandSpec("git", checkpoint.HostGitArguments([]string{"-C", cacheRepo, "index-pack", "--stdin"})).
			WithPurpose("load OriginDelta pack into local clone cache")
		output, err := executor.ExecuteWithStdin(&command, packReader)
		if err != nil {
			return false, err
		}
		if output.Status != 0 {
			return false, fmt.Errorf("git index-pack --stdin into local clone cache failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return true, nil
	case hostCacheTargetSsh:
		script := "export LC_ALL=C; set -eu; repo=$1; [ -d \"$repo\" ] || exit 44; git -C \"$repo\" index-pack --stdin >/dev/null"
		command := core.SSHCommandOwned(core.SshTrafficClassBulk, &host.value, []string{
			"sh", "-c", script, "hel-clone-cache-load-pack", cacheRepo,
		}).WithPurpose("load OriginDelta pack into remote clone cache").WithWritesPath(cacheRepo)
		output, err := executor.ExecuteWithStdin(&command, packReader)
		if err != nil {
			return false, err
		}
		if output.Status == 44 {
			return false, nil
		}
		if output.Status != 0 {
			return false, fmt.Errorf("git index-pack --stdin into remote clone cache failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		return true, nil
	}
	panic(fmt.Sprintf("unknown host cache target %T", host))
}

func resolveSSHHome(ssh *core.SshTarget, executor core.CommandExecutor) (string, error) {
	command := core.SSHCommandOwned(core.SshTrafficClassControl, ssh, []string{
		"sh", "-c", "printf %s \"$HOME\"", "hel-snapshot-cache-home",
	}).WithPurpose("resolve remote host HOME for snapshot cache")
	output, err := executor.Execute(&command)
	if err != nil {
		return "", err
	}
	if output.Status != 0 {
		return "", fmt.Errorf("resolve remote HOME failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	home := strings.TrimSpace(core.LossyUTF8(output.Stdout))
	if home == "" {
		return "", errors.New("remote host HOME is empty")
	}
	return home, nil
}
