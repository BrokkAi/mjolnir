// Port of mj-worker-staging/src/worker_binary/project_memory.rs.

package workerstaging

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ClaudeDisableAutoMemoryEnv is Claude Code's switch for its auto-memory
// directory and memory reminder.
const ClaudeDisableAutoMemoryEnv = "CLAUDE_CODE_DISABLE_AUTO_MEMORY"

// ProjectMemoryLaunch is the project memory configuration of a launch whose
// workspace is primary plus additional repository paths (Rust's
// `&(String, Vec<String>)`). bundle and parentWorktree are nil when absent.
func ProjectMemoryLaunch(session *core.SessionRecord, checkout core.Checkout, bundle *core.ProjectBundle, primary string, additional []string, targetProfileHome string, parentWorktree *core.ManagedWorktree, pinnedKey *string) (core.ProjectMemoryLaunchConfig, error) {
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
	replicaSlug := ProjectMemoryReplicaSlug(projectKey, session.ID)
	projectRoot := core.Join(targetProfileHome, pathJoin("projects", replicaSlug))
	root := core.Join(projectRoot, "memory")
	baselineRoot := core.Join(projectRoot, ".hel-memory-baseline")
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

func ProjectMemoryMCPDelivery(harness core.HarnessKind, target *core.TargetsTargetLocator) core.ProjectMemoryMcpDelivery {
	if harness == core.HarnessKindKimi && target.Kind != core.TargetsTargetLocatorLocalBare {
		return core.ProjectMemoryMcpDeliveryHarnessProfile
	}
	return core.ProjectMemoryMcpDeliveryAcp
}

func CanonicalMemoryRoot(projectKey string) string {
	return pathJoin(core.CurrentDataLayout().ProjectsDir(), projectKey, "memory")
}

// StageMemorySeed writes the canonical memory's snapshot to seed, which
// InstallMemorySeed transfers to the worker.
func StageMemorySeed(memory *core.ProjectMemoryLaunchConfig, seed string) error {
	snapshot, err := core.ReadCanonical(CanonicalMemoryRoot(memory.ProjectKey))
	if err != nil {
		return err
	}
	// An empty snapshot still needs a directory to transfer to the worker.
	if err := os.MkdirAll(seed, 0o777); err != nil {
		return rustIOError(err)
	}
	return core.RenderMemoryTree(seed, &snapshot, false)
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

// memorySeedStagingCounter keeps the staging names of concurrent installs in
// this process apart.
var memorySeedStagingCounter atomic.Uint64

// InstallMemorySeed transfers the seed independently of the profile overlay.
func InstallMemorySeed(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, seed, destination string) error {
	var bytes bytes.Buffer
	archive := tar.NewWriter(&bytes)
	if err := memorySeedAppendDirAll(archive, ".", seed); err != nil {
		return err
	}
	if err := archive.Close(); err != nil {
		return rustIOError(err)
	}
	counter := memorySeedStagingCounter.Add(1) - 1
	// Rust's as_nanos since the epoch; a clock before the epoch reads 0.
	nonce := max(time.Now().UnixNano(), 0)
	stagingName := fmt.Sprintf(".memory-seed-stage-%d-%d-%d", os.Getpid(), counter, nonce)
	// Target-side flock(LOCK_EX) on .memory-seed.lock serializes the sweep,
	// extraction, and publication. The local worker_lifecycle owner does not
	// cover a cancelled or disconnected SSH command that is still finishing
	// on the target: a retry could otherwise sweep the previous shell's
	// staging directory, then fail its own mv after rm -rf, or remove the
	// retry's newly installed seed. The lock lives on fd 9 for the whole
	// script, so the kernel releases it when the shell (and any inherited
	// tar) exits, even after SIGKILL. Never unlink the lock file: a new inode
	// would no longer exclude an overlapping holder.
	command, err := core.CommandOnLocator(core.SshTrafficClassBulk, locator, sessionID, []string{
		"sh",
		"-c",
		`set -e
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
for stale in "${parent%/}"/.memory-seed-stage-* "${parent%/}"/.memory-seed-stage.*; do
    [ -e "$stale" ] || [ -L "$stale" ] || continue
    rm -rf -- "$stale"
done
tmp="${parent%/}/$2"
mkdir -- "$tmp"
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
tar -xf - -C "$tmp"
rm -rf -- "$1"
mv -- "$tmp" "$1"
trap - EXIT HUP INT TERM`,
		"mj-memory-seed",
		destination,
		stagingName,
	}, "install project memory seed")
	if err != nil {
		return err
	}
	output, err := executor.ExecuteWithStdin(&command, &bytes)
	if err != nil {
		return err
	}
	_, err = core.CheckedCommandOutput(&command, output)
	return err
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
