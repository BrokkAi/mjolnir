// Port of mj-worker-staging/src/worker_binary/project_memory.rs.

package workerstaging

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// ClaudeDisableAutoMemoryEnv is Claude Code's switch for its auto-memory
// directory and memory reminder.
const ClaudeDisableAutoMemoryEnv = "CLAUDE_CODE_DISABLE_AUTO_MEMORY"

// ProjectMemoryLaunch is the project memory configuration of a launch whose
// workspace is primary plus additional repository paths (Rust's
// `&(String, Vec<String>)`). bundle and parentWorktree are nil when absent.
func ProjectMemoryLaunch(session *core.SessionRecord, checkout core.Checkout, bundle *core.ProjectBundle, primary string, additional []string, targetProfileHome string, backend *core.TargetsTargetLocator, parentWorktree *core.ManagedWorktree, pinnedKey *string) (core.ProjectMemoryLaunchConfig, error) {
	// A sub-agent works in its owner's checkout. For an isolated owner that
	// is the owner's own clone, not the project, so the child takes the
	// owner's checkout for its identity and shares the owner's memory
	// (R10-4).
	var projectKey string
	if session.Project != nil || pinnedKey == nil {
		var identity core.ProjectMemoryIdentity
		var err error
		if session.Project != nil {
			identity, err = session.Project.MemoryIdentity()
		} else {
			identity, err = core.ProjectMemoryIdentityForLegacySession(session, checkout, bundle, parentWorktree)
		}
		if err != nil {
			return core.ProjectMemoryLaunchConfig{}, err
		}
		if projectKey, err = core.ProjectMemoryIdentityKey(identity); err != nil {
			return core.ProjectMemoryLaunchConfig{}, err
		}
	} else {
		projectKey = *pinnedKey
	}
	targetOS := core.SshHostOsPosix
	if _, ok := targets.WindowsTargetOf(backend); ok {
		targetOS = core.SshHostOsWindows
	}
	replicaSlug := ProjectMemoryReplicaSlug(projectKey, session.ID)
	projectRoot := core.JoinForSSH(targetOS, core.JoinForSSH(targetOS, targetProfileHome, "projects"), replicaSlug)
	root := core.JoinForSSH(targetOS, projectRoot, "memory")
	baselineRoot := core.JoinForSSH(targetOS, projectRoot, ".hel-memory-baseline")
	repositoryRoots := map[string]string{}
	if bundle != nil {
		primaryRepository := bundle.Primary()
		if primaryRepository == nil {
			return core.ProjectMemoryLaunchConfig{}, errors.New("bundle primary is missing")
		}
		repositories := []core.ProjectRepository{*primaryRepository}
		for _, repository := range bundle.Repositories {
			if repository.ID != bundle.PrimaryRepo {
				repositories = append(repositories, repository)
			}
		}
		targetRoots := append([]string{primary}, additional...)
		for index, repository := range repositories {
			if index >= len(targetRoots) {
				break
			}
			repositoryRoots[repository.ID] = targetRoots[index]
		}
	}
	return core.ProjectMemoryLaunchConfig{
		ProjectKey:      projectKey,
		Root:            root,
		BaselineRoot:    baselineRoot,
		RepositoryRoots: repositoryRoots,
		MCPDelivery:     core.ProjectMemoryMcpDeliveryAcp,
	}, nil
}

func ProjectMemoryReplicaSlug(projectKey, sessionID string) string {
	return fmt.Sprintf("hel-%s-%s", projectKey[:16], sessionID)
}

func CanonicalMemoryRoot(projectKey string) string {
	return pathJoin(core.CurrentDataLayout().ProjectsDir(), projectKey, "memory")
}

// StageMemorySeed writes the canonical memory's snapshot to seed, which
// InstallMemorySeed transfers to the worker.
func StageMemorySeed(memory *core.ProjectMemoryLaunchConfig, seed string) (core.TreeVersion, error) {
	state, err := core.ReadCanonicalState(CanonicalMemoryRoot(memory.ProjectKey))
	if err != nil {
		return "", err
	}
	// An empty snapshot still needs a directory to transfer to the worker.
	if err := os.MkdirAll(seed, 0o777); err != nil {
		return "", rustIOError(err)
	}
	return state.Version, core.RenderMemoryTree(seed, &state.Tree, false)
}

// MemoryReplicaIntact requires a positive answer from the target. An
// unavailable probe costs one ordinary seed transfer.
func MemoryReplicaIntact(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot, profileID string, launch *core.WorkerLaunchConfig, version core.TreeVersion) bool {
	sessionID, memory := launch.SessionID, launch.ProjectMemory
	check := worker.MemoryReplicaCheck{
		WorkerRoot: workerRoot, SessionID: sessionID, ProfileID: profileID,
		Harness: launch.Harness, HarnessHome: launch.HarnessHome,
		ProjectKey: memory.ProjectKey, Root: memory.Root, BaselineRoot: memory.BaselineRoot,
		Version: version,
	}
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		return check.Intact()
	}
	command, err := targets.OperationsFor(locator, nil).InstalledWorkerCommand(sessionID, []string{"check-memory-replica"}, "check parked project memory")
	if err != nil {
		return false
	}
	body, err := core.SerdeJSON(check)
	if err != nil {
		return false
	}
	output, err := targets.ExecuteChecked(executor, command.WithSensitiveStdin(body))
	if err != nil {
		slog.Debug("could not verify parked project memory, uploading seed", "session_id", sessionID, "error", err)
		return false
	}
	return string(output.Stdout) == "intact\n"
}

// StagedMemoryIndex reads the canonical-memory snapshot already copied into
// this launch's stage; false when it has no index.
func StagedMemoryIndex(seed string) (string, bool, error) {
	store := core.NewProjectMemoryStore(seed)
	index, err := store.StartupIndex()
	if err != nil || index == nil {
		return "", false, err
	}
	return *index, true, nil
}

// memorySeedStagingCounter orders this process's install attempts; the
// scripts compare the sequence numbers it hands out.
var memorySeedStagingCounter atomic.Uint64

// seedCompleteMarker is the final entry of a complete seed stream. The target
// scripts name the same file.
const seedCompleteMarker = core.ProjectMemorySeedCompleteMarker

// seedLockPrelude is the start of every target script: it derives `parent`
// from the destination (`$1`) and takes the exclusive lock on
// `.memory-seed.lock` (fd 9, held until the shell exits).
const seedLockPrelude = `export LC_ALL=C
set -e
umask 077
case "$1" in
    */*) parent=${1%/*}; [ -n "$parent" ] || parent=/ ;;
    *) parent=. ;;
esac
mkdir -p -- "$parent"
lock="${parent%/}/.memory-seed.lock"
exec 9>>"$lock"
if command -v flock >/dev/null 2>&1; then
    flock -x 9 </dev/null
elif command -v perl >/dev/null 2>&1; then
    perl -MFcntl=:flock -e 'open(my $f, ">>&=", 9) or die $!; flock($f, LOCK_EX) or die $!' </dev/null
elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_EX)' </dev/null
else
    echo "install_memory_seed requires flock, perl, or python3 to serialize target staging" >&2
    exit 1
fi
`

// seedAttemptGuard refuses an attempt that a newer publication of this daemon
// already overtook. `.memory-seed.lock` holds `<boot> <seq>` of the last
// publication, written in place (never unlinked). `$3` is this daemon's boot
// id and `$4` the attempt's sequence number: ordering needs no clock, only
// that a daemon's attempts count up. A lock file that is empty or malformed
// overtakes nothing.
const seedAttemptGuard = `prev_boot=
prev_seq=
read -r prev_boot prev_seq < "$lock" || true
case "$prev_seq" in ''|*[!0-9]*) prev_boot=; prev_seq= ;; esac
if [ "$prev_boot" = "$3" ] && [ "$4" -lt "$prev_seq" ]; then
    echo "project memory seed attempt was superseded by a newer publication" >&2
    exit 1
fi
`

// seedStageScript is step 1, with the tar on stdin: extract into `$2` and
// check the stream was whole. It sweeps only this daemon's older attempts
// (`$3` boot, `$4` sequence), so a delayed stage of an overtaken or
// earlier-daemon attempt can never delete the staged tree of the attempt that
// is about to publish. It never touches `$1`.
const seedStageScript = seedLockPrelude + seedAttemptGuard + `for stale in "${parent%/}"/.memory-seed-stage-*; do
    [ -e "$stale" ] || [ -L "$stale" ] || continue
    rest=${stale##*/}
    rest=${rest#.memory-seed-stage-}
    case "$rest" in *-*) ;; *) continue ;; esac
    eb=${rest%-*}
    es=${rest##*-}
    case "$es" in ''|*[!0-9]*) continue ;; esac
    if [ "$eb" = "$3" ] && [ "$es" -lt "$4" ]; then
        rm -rf -- "$stale"
    fi
done
tmp="${parent%/}/$2"
mkdir -- "$tmp"
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
tar -xf - -C "$tmp"
if [ ! -f "$tmp/.memory-seed-complete" ]; then
    echo "the project memory seed stream ended early" >&2
    exit 1
fi
trap - EXIT HUP INT TERM`

// seedPublishScript is step 2: replace `$1` with the staged `$2`, if it is
// still the staged, complete tree and no newer attempt of this daemon
// published. It records the publication and sweeps staging directories that
// are not a newer attempt's.
const seedPublishScript = seedLockPrelude + seedAttemptGuard + `tmp="${parent%/}/$2"
if [ ! -d "$tmp" ] || [ ! -f "$tmp/.memory-seed-complete" ]; then
    echo "project memory seed staging was superseded or removed before publication" >&2
    exit 1
fi
rm -f -- "$tmp/.memory-seed-complete"
rm -rf -- "$1"
mv -- "$tmp" "$1"
printf '%s %s\n' "$3" "$4" > "$lock"
for stale in "${parent%/}"/.memory-seed-stage-* "${parent%/}"/.memory-seed-stage.*; do
    [ -e "$stale" ] || [ -L "$stale" ] || continue
    name=${stale##*/}
    case "$name" in
        .memory-seed-stage-*)
            rest=${name#.memory-seed-stage-}
            case "$rest" in
                *-*)
                    eb=${rest%-*}
                    es=${rest##*-}
                    case "$es" in
                        ''|*[!0-9]*) ;;
                        *) if [ "$eb" = "$3" ] && [ "$es" -gt "$4" ]; then continue; fi ;;
                    esac
                    ;;
            esac
            ;;
    esac
    rm -rf -- "$stale"
done`

// seedDiscardScript discards this attempt's own staging directory, whatever
// its state.
const seedDiscardScript = seedLockPrelude + `rm -rf -- "${parent%/}/$2"`

// seedArchive is the seed as a tar stream whose last entry proves it is
// whole. `tar -x` accepts a stream that ends between entries, so a cut stream
// would stage part of the tree; only a complete one reaches the marker.
func seedArchive(seed string) ([]byte, error) {
	var buffer bytes.Buffer
	archive := tar.NewWriter(&buffer)
	if err := memorySeedAppendDirAll(archive, ".", seed); err != nil {
		return nil, err
	}
	if err := archiveAppendData(archive, seedCompleteMarker, 0, bytes.NewReader(nil)); err != nil {
		return nil, err
	}
	if err := archive.Close(); err != nil {
		return nil, rustIOError(err)
	}
	return buffer.Bytes(), nil
}

// seedBootID is the random identity of this process for the target's attempt
// ordering. It has no `-`, which the scripts use to split a staging name.
var seedBootID = sync.OnceValues(func() (string, error) {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate the project memory seed boot id: %w", err)
	}
	return core.LowerHex(random[:]), nil
})

// InstallMemorySeed transfers the seed independently of the profile overlay.
//
// Two target commands, each under the target's `.memory-seed.lock`. Stage
// extracts the stream into a private directory and reports success only after
// the whole stream, including the gzip trailer an SSH link adds, was
// accepted. Publish then swaps that directory in, and refuses unless it is
// still the complete staged tree. Attempts are ordered by `(boot, sequence)`,
// not by time: a stage removes only this daemon's earlier attempts and
// refuses to run after a newer one published, so a delayed command of an
// abandoned attempt can never delete the directory its retry is about to
// publish, and publish never installs an overtaken attempt. A failed attempt
// discards its own directory.
func InstallMemorySeed(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, seed, destination string) error {
	if _, windows := targets.WindowsTargetOf(locator); windows {
		return errors.New("Windows project memory seed is not available for this preparation path")
	}
	stream, err := seedArchive(seed)
	if err != nil {
		return err
	}
	boot, err := seedBootID()
	if err != nil {
		return err
	}
	sequence := memorySeedStagingCounter.Add(1)
	stagingName := fmt.Sprintf(".memory-seed-stage-%s-%d", boot, sequence)
	// The lock serializes stage, publish and discard. The local
	// worker_lifecycle owner does not cover a cancelled or disconnected SSH
	// command that is still finishing on the target: a retry could otherwise
	// sweep the previous shell's staging directory or remove the retry's
	// newly installed seed. The lock lives on fd 9 for the whole script, so
	// the kernel releases it when the shell (and any inherited tar) exits,
	// even after SIGKILL. Never unlink the lock file: a new inode would no
	// longer exclude an overlapping holder.
	command := func(class core.SshTrafficClass, script, purpose string) (core.CommandSpec, error) {
		spec, err := core.CommandOnLocator(class, locator, sessionID, []string{
			"sh",
			"-c",
			script,
			"mj-memory-seed",
			destination,
			stagingName,
			boot,
			strconv.FormatUint(sequence, 10),
		}, purpose)
		// The scripts write only beside the destination.
		return spec.WithWritesPathAt(locator, destination), err
	}
	// The stream crosses SSH gzipped: the SSH host's `gzip -d` runs outside
	// the target script and its status joins the command's.
	stage, err := command(core.SshTrafficClassBulk, seedStageScript, "install project memory seed")
	if err != nil {
		return err
	}
	stage = stage.GzipSSHStdin()
	publish, err := command(core.SshTrafficClassControl, seedPublishScript, "publish project memory seed")
	if err != nil {
		return err
	}
	installed := func() error {
		// The byte stream takes as long as the link needs, so the operation
		// deadline excludes it. Cancellation still stops it, and the daemon's
		// byte-progress stall bound covers a transfer that stops moving.
		untimed := core.NewWithoutDeadline(executor)
		output, err := untimed.ExecuteWithStdin(&stage, bytes.NewReader(stream))
		untimed.End()
		if err != nil {
			return err
		}
		if _, err := core.CheckedCommandOutput(&stage, output); err != nil {
			return err
		}
		// The swap is quick metadata work and stays under the deadline.
		output, err = executor.Execute(&publish)
		if err != nil {
			return err
		}
		_, err = core.CheckedCommandOutput(&publish, output)
		return err
	}()
	if installed != nil {
		// The next stage sweeps whatever this cleanup cannot remove.
		discard, err := command(core.SshTrafficClassControl, seedDiscardScript, "discard staged project memory seed")
		if err != nil {
			return err
		}
		if output, err := executor.ExecuteCleanup(&discard); err != nil || output.Status != 0 {
			slog.Warn("project memory seed cleanup failed", "result", fmt.Sprintf("%v %v", output, err))
		}
	}
	return installed
}

// memorySeedAppendDirAll is the tar crate's append_dir_all with its default
// of following symlinks: the directory's header, then its entries.
func memorySeedAppendDirAll(archive *tar.Writer, name, source string) error {
	if err := archiveAppendPath(archive, source, name+"/"); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return rustIOError(err)
	}
	for _, entry := range entries {
		path := pathJoin(source, entry.Name())
		entryName := name + "/" + entry.Name()
		info, err := os.Stat(path)
		if err != nil {
			return rustIOError(err)
		}
		if info.IsDir() {
			if err := memorySeedAppendDirAll(archive, entryName, path); err != nil {
				return err
			}
			continue
		}
		if err := archiveAppendPath(archive, path, entryName); err != nil {
			return err
		}
	}
	return nil
}
