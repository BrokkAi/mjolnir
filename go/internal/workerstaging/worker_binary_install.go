// Port of mj-worker-staging/src/worker_binary/install.rs.
//
// Rust declares profile_transfer.rs as a submodule of this one; in Go it is a
// file of the same package (worker_binary_profile_transfer.go), so
// ProfileContentManifest needs no re-export here.

package workerstaging

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// AppendHelTargetEnvironment adds lifecycle guidance only for targets that
// Hel destroys as a whole.
func AppendHelTargetEnvironment(harness core.HarnessKind, destination string, target *core.TargetsTargetLocator) error {
	var environment string
	switch target.Kind {
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorLocalDocker,
		core.TargetsTargetLocatorAppleContainer, core.TargetsTargetLocatorSshPodman,
		core.TargetsTargetLocatorSshDocker, core.TargetsTargetLocatorSshAppleContainer,
		core.TargetsTargetLocatorSshNitro:
		environment = MJContainerEnvironment
	case core.TargetsTargetLocatorAwsEc2:
		workspace := target.Workspace
		environment = "## Mjolnir disposable environment\n\nThis session runs on a disposable Mjolnir EC2 instance. When the session closes, Mjolnir checkpoints everything in project workspace directories under `$HOME/" + workspace + "`, including committed work, staged and unstaged changes, and untracked files. Mjolnir then terminates the instance.\n\nEverything outside `$HOME/" + workspace + "`, including installed packages, the rest of `$HOME`, and `/tmp`, is ephemeral and will be lost. Keep durable results in the workspace or push them to a remote.\n\nNew workspaces start on their own session branch from the default network fetch remote’s default branch. Local unpublished commits and uncommitted files are not copied. Use normal git push to publish the current branch to the configured network push destination. Closing saves a checkpoint; it does not publish commits or update the original local checkout. Resumed sessions restore their saved work.\n"
	default:
		// LocalBare and SshBare.
		return nil
	}
	return AppendStagedInstructions(harness, destination, environment)
}

// AppendContainerStorageGuidance describes the container's temporary and
// workspace storage and its external attachments in the staged harness
// instructions. workspace is the session's recorded container workspace, nil
// for a session that predates per-session workspaces.
func AppendContainerStorageGuidance(harness core.HarnessKind, destination string, target *core.TargetsTargetLocator, workspace *string, nativeTemporaryStorage bool, attachments []core.AdditionalMount) error {
	// Whether the workspace sits on storage of its own that the guidance
	// should name: a Podman volume or helper path, or a Nitro sandbox's
	// volume.
	var workspaceMounted bool
	switch target.Kind {
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorSshPodman:
		workspaceMounted = target.WorkspaceStorage.EffectiveKind() != core.TargetsPodmanWorkspaceLocatorContainerLayer
	case core.TargetsTargetLocatorSshNitro:
		workspaceMounted = true
	case core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorAppleContainer, core.TargetsTargetLocatorSshAppleContainer:
		workspaceMounted = false
	default:
		return nil
	}
	const heading = "## Mjolnir container storage\n\n"
	var guidance strings.Builder
	guidance.WriteString(heading)
	if nativeTemporaryStorage {
		guidance.WriteString("`/tmp` is a private disk-backed volume outside the container's writable overlay. Use it for disposable temporary files. Its contents are excluded from checkpoints and are lost when the session stops or restarts.\n\n")
	}
	if workspaceMounted {
		workspace := core.ContainerWorkspaceRoot(workspace)
		fmt.Fprintf(&guidance, "The workspace storage is mounted at `%s`. ", workspace)
		if workspace != core.ContainerWorkspace {
			guidance.WriteString("The parent `/workspace` directory itself is on the container's writable overlay. ")
		}
		guidance.WriteString("Keep durable results inside the project repository directories; arbitrary files elsewhere on the workspace volume are not checkpointed.\n")
	}
	if guidance.String() != heading {
		if err := AppendStagedInstructions(harness, destination, guidance.String()); err != nil {
			return err
		}
	}
	if len(attachments) == 0 {
		return nil
	}
	var external strings.Builder
	external.WriteString("## Mjolnir external attachments\n\nThese host directories are attached at the container paths listed below. External attachments are not included in project workspace checkpoints.\n\n")
	for _, attachment := range attachments {
		var behavior string
		switch attachment.Access {
		case core.MountAccessRo:
			behavior = "read-only; you can read these files but cannot change them"
		case core.MountAccessCow:
			behavior = "copy-on-write; changes are private to this container, never change the host directory, and are lost when the container is removed or recreated"
		case core.MountAccessRw:
			behavior = "read-write; changes write directly to the host directory and persist after the container is removed"
		}
		fmt.Fprintf(&external, "- Container `%s` from host `%s`: `%s` (%s).\n",
			attachment.Destination, attachment.Source, attachment.Access.Label(), behavior)
	}
	return AppendStagedInstructions(harness, destination, external.String())
}

// AppendSessionStateInstructions adds the Suspend and Move rules for every
// harness, including bare sessions.
func AppendSessionStateInstructions(harness core.HarnessKind, destination string) error {
	return AppendStagedInstructions(harness, destination, core.SessionStateInstructions)
}

// AppendSubagentPolicy adds the Mjolnir delegation policy when the session
// delegates through Mjolnir.
func AppendSubagentPolicy(harness core.HarnessKind, destination string, policy *core.SubagentPolicy, limit int, offersSubtle bool) error {
	if policy.WorkersEnabled() {
		return AppendStagedInstructions(harness, destination, core.DelegationPolicy(limit, offersSubtle))
	}
	return nil
}

// AppendOrchestratorPolicy adds the orchestrator delegation policy.
func AppendOrchestratorPolicy(harness core.HarnessKind, destination string) error {
	return AppendStagedInstructions(harness, destination, core.OrchestratorDelegationPolicy())
}

// AppendComposedSessionInstructions is called only on a fresh profile stage,
// never on a retained session profile.
//
// Rust's `index: Result<&str, &str>` is index (the project memory index
// text) when indexFailed is false, or the warning to show in its place when
// it is true, as core.Compose takes it.
func AppendComposedSessionInstructions(launch *core.WorkerLaunchConfig, destination string, index string, indexFailed bool) error {
	if !core.DeliveredByStaging(launch.Harness) {
		return nil
	}
	facts := core.InstructionContextFromLaunch(launch)
	if text := core.Compose(&facts, index, indexFailed); text != "" {
		if err := AppendStagedInstructions(launch.Harness, destination, text); err != nil {
			return err
		}
	}
	if launch.Orchestrator {
		return AppendOrchestratorPolicy(launch.Harness, destination)
	}
	return nil
}

// AppendStagedInstructions appends text to the harness's instruction file in
// the staged home destination, unless the file already contains it.
func AppendStagedInstructions(harness core.HarnessKind, destination string, text string) error {
	path := filepath.Join(destination, harness.StagedUserPath(harness.AgentInstructionsFile()))
	separator := ""
	contents, err := os.ReadFile(path)
	switch {
	case err == nil:
		if !utf8.Valid(contents) {
			// Rust's read_to_string refuses text that is not UTF-8.
			return errors.New("stream did not contain valid UTF-8")
		}
		existing := string(contents)
		switch {
		case strings.Contains(existing, text):
			return nil
		case existing != "" && !strings.HasSuffix(existing, "\n"):
			separator = "\n\n"
		case existing != "":
			separator = "\n"
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return rustIOError(err)
	}
	// This is our fresh copy: make it owner-writable without changing the
	// source profile or granting write access to other users. Windows files
	// carry only a read-only attribute, which Go's owner-write bit clears.
	info, err := os.Stat(path)
	switch {
	case err == nil:
		mode := info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		if mode&0o200 == 0 {
			if err := os.Chmod(path, mode|0o200); err != nil {
				return fmt.Errorf("make staged harness instructions %s writable: %w", path, rustIOError(err))
			}
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return rustIOError(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return fmt.Errorf("create directory for staged harness instructions %s: %w", path, rustIOError(err))
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o666)
	if err != nil {
		return fmt.Errorf("open staged harness instructions %s: %w", path, rustIOError(err))
	}
	if _, err := file.WriteString(separator); err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		return rustIOError(err)
	}
	if _, err := file.WriteString(text); err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		return rustIOError(err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("write staged harness instructions %s: %w", path, rustIOError(err))
	}
	return nil
}

// SharedLogin is a profile's own login file that a worker on this machine
// links to instead of copying (see core.HarnessKind.SharesLocalLogin).
type SharedLogin struct {
	// Name is where the login file sits in a staged home.
	Name string
	// File is the profile's login file the staged home links to.
	File string
}

// SharedProfileLogin is the login file a worker for profile on backend
// shares with the profile, or nil when the worker keeps its own copy: on
// every other target, for a harness that cannot share one, and for a
// profile that signs in some other way than the harness's login file.
func SharedProfileLogin(profile *core.HarnessProfile, backend *core.TargetsTargetLocator) *SharedLogin {
	// A relative link would resolve against the worker's home, not the
	// directory the profile home is relative to; without an absolute path
	// the worker keeps a copy.
	file, err := core.AbsolutePath(profile.AuthenticationMarker())
	if err != nil {
		return nil
	}
	target := core.TargetKindOther
	if backend.Kind == core.TargetsTargetLocatorLocalBare {
		target = core.TargetKindLocalBare
	}
	if core.LoginCustody(
		profile.Kind,
		core.StagedLoginMayLink,
		target,
		core.LoginSchemeOf(profile.AuthScheme()),
		core.LinkObservationToBeStaged{},
		file,
	) != core.CustodyLinkedToProfile {
		return nil
	}
	return &SharedLogin{Name: profile.Kind.CredentialFileName(), File: file}
}

// InstallLocalProfileStage copies a staged home into a home on this machine,
// then links the login file when the worker shares the profile's own.
//
// A link an earlier install left is removed before copying, whether or not
// this install shares the login: copying a file through it would write the
// stage over the profile's login.
func InstallLocalProfileStage(stage string, home string, sharedLogin *SharedLogin) error {
	entries, err := os.ReadDir(stage)
	if err != nil {
		return rustIOError(err)
	}
	for _, entry := range entries {
		destination := filepath.Join(home, entry.Name())
		if err := removeLink(destination); err != nil {
			return err
		}
		if err := CopyProfileEntry(filepath.Join(stage, entry.Name()), destination); err != nil {
			return err
		}
	}
	if sharedLogin != nil {
		return LinkSharedLogin(home, sharedLogin)
	}
	return nil
}

// LinkSharedLogin replaces the login file in home with a link to the
// profile's own.
func LinkSharedLogin(home string, login *SharedLogin) error {
	link := filepath.Join(home, login.Name)
	if err := installRemoveFile(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove staged login copy %s: %w", link, rustIOError(err))
	}
	// Only Unix machines run local workers (`HOST_RUNS_WORKERS`).
	var linked error
	if runtime.GOOS == "windows" {
		linked = errors.New("linking a staged login needs a Unix file system")
	} else if err := os.Symlink(login.File, link); err != nil {
		linked = rustIOError(err)
	}
	if linked != nil {
		return fmt.Errorf("link %s to the profile login %s: %w", link, login.File, linked)
	}
	return nil
}

func removeLink(path string) error {
	if info, err := os.Lstat(path); err == nil && core.ModeIsLink(info.Mode()) {
		if err := installRemoveFile(path); err != nil {
			return fmt.Errorf("remove the earlier link %s: %w", path, rustIOError(err))
		}
	}
	return nil
}

// installRemoveFile is Rust's std::fs::remove_file: it unlinks a file or a
// link and, unlike os.Remove, never removes a directory.
func installRemoveFile(path string) error {
	if err := syscall.Unlink(path); err != nil {
		return &fs.PathError{Op: "remove", Path: path, Err: err}
	}
	return nil
}

// installCopyFile is Rust's std::fs::copy: the contents and permissions of
// source, written over destination.
func installCopyFile(source string, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close() //nolint:errcheck // read-only handle
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("the source path is neither a regular file nor a symlink to a regular file")
	}
	mode := info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		output.Close() //nolint:errcheck // already failing; the earlier error is reported
		return err
	}
	if err := output.Chmod(mode); err != nil {
		output.Close() //nolint:errcheck // already failing; the earlier error is reported
		return err
	}
	return output.Close()
}

// profileCopySlots is the number of directory entries copied at once beside
// the caller's own: Rust recurses with rayon, whose global pool has one
// thread per CPU.
var profileCopySlots = make(chan struct{}, runtime.GOMAXPROCS(0))

// CopyProfileEntry copies one profile entry; see CopyProfileEntryWithin.
func CopyProfileEntry(source string, destination string) error {
	return CopyProfileEntryWithin(source, destination, map[string]struct{}{})
}

// CopyProfileEntryWithin copies one profile entry, following symlinks so a
// profile home that links its settings or instructions elsewhere still
// stages their contents. entered holds the canonical paths of the
// directories already entered on this branch of the recursion, which stops a
// symlinked directory cycle.
func CopyProfileEntryWithin(source string, destination string, entered map[string]struct{}) error {
	if _, err := os.Lstat(source); err != nil {
		return fmt.Errorf("read staged profile entry metadata %s: %w", source, rustIOError(err))
	}
	metadata, err := os.Stat(source)
	if errors.Is(err, fs.ErrNotExist) {
		// The entry exists but its link target does not; staging the rest
		// of the profile is more useful than failing on a stale link.
		slog.Warn("skipping staged profile entry whose symlink target is missing", "source", source)
		return nil
	}
	if err != nil {
		return fmt.Errorf("read staged profile entry metadata %s: %w", source, rustIOError(err))
	}
	if metadata.Mode().IsRegular() {
		if parent := filepath.Dir(destination); parent != destination {
			if err := os.MkdirAll(parent, 0o777); err != nil {
				return fmt.Errorf("create staged profile directory %s: %w", parent, rustIOError(err))
			}
		}
		if err := installCopyFile(source, destination); err != nil {
			return fmt.Errorf("copy staged profile file %s to %s: %w", source, destination, rustIOError(err))
		}
		return nil
	}
	if !metadata.IsDir() {
		return nil
	}
	canonical, err := core.Canonicalize(source)
	if err != nil {
		return fmt.Errorf("resolve staged profile directory %s: %w", source, rustIOError(err))
	}
	if _, ok := entered[canonical]; ok {
		slog.Warn("skipping staged profile directory that links back into itself", "source", source, "resolved_path", canonical)
		return nil
	}
	branch := make(map[string]struct{}, len(entered)+1)
	for path := range entered {
		branch[path] = struct{}{}
	}
	branch[canonical] = struct{}{}
	if err := os.MkdirAll(destination, 0o777); err != nil {
		return fmt.Errorf("create staged profile directory %s: %w", destination, rustIOError(err))
	}
	directory, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("list staged profile directory %s: %w", source, rustIOError(err))
	}
	entries, err := directory.ReadDir(-1)
	directory.Close() //nolint:errcheck // read-only handle
	if err != nil {
		return fmt.Errorf("read staged profile directory entries in %s: %w", source, rustIOError(err))
	}
	// Sibling entries in one directory are independent, so recurse in
	// parallel; this is the level most likely to hold many files (e.g. a
	// skills or plugins tree). An entry runs on its own goroutine when a
	// slot is free and on this one otherwise, so a nested walk never waits
	// for a slot its own ancestors hold.
	var (
		group    sync.WaitGroup
		failure  sync.Mutex
		firstErr error
	)
	record := func(err error) {
		if err == nil {
			return
		}
		failure.Lock()
		if firstErr == nil {
			firstErr = err
		}
		failure.Unlock()
	}
	for _, entry := range entries {
		child := filepath.Join(source, entry.Name())
		target := filepath.Join(destination, entry.Name())
		select {
		case profileCopySlots <- struct{}{}:
			group.Add(1)
			go func() {
				defer group.Done()
				defer func() { <-profileCopySlots }()
				record(CopyProfileEntryWithin(child, target, branch))
			}()
		default:
			record(CopyProfileEntryWithin(child, target, branch))
		}
	}
	group.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err := os.Chmod(destination, metadata.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
		return fmt.Errorf("set permissions for staged profile directory %s: %w", destination, rustIOError(err))
	}
	return nil
}

// ContainerUploadOwnershipArgs: container copies may be root-owned while the
// worker directory belongs to a different user. Run this ownership-only
// operation as container root; normal Podman execs inherit the user recorded
// when each container was created.
func ContainerUploadOwnershipArgs(engine string, containerID string, workerRoot string, paths []string) []string {
	// The microVM engine runs every exec as the session's configured user,
	// which is root (see the run arguments), so it needs no user flag.
	var userFlag []string
	switch engine {
	case "podman":
		userFlag = []string{"--user", "0:0"}
	case core.MicrovmEngine:
	default:
		userFlag = []string{"--user", "0"}
	}
	args := append([]string{"exec"}, userFlag...)
	args = append(args, containerID)
	args = append(args, core.InContainerArgs([]string{"sh", "-c",
		// GNU and BusyBox stat both support this numeric ownership format.
		`set -eu; owner=$(stat -c '%u:%g' -- "$1"); shift; chown -R "$owner" -- "$@"`,
		"sh", workerRoot})...)
	return append(args, paths...)
}

// As in seedLockPrelude, lock the shell's inherited fd so the lock survives
// the helper and is released when the subshell closes the directory.
const lockMbxDirectoryScript = `
    if command -v flock >/dev/null 2>&1; then
        flock -x 9 </dev/null
    elif command -v perl >/dev/null 2>&1; then
        perl -MFcntl=:flock -e 'open(my $f, "<&=", 9) or die $!; flock($f, LOCK_EX) or die $!' </dev/null
    elif command -v python3 >/dev/null 2>&1; then
        python3 -c 'import fcntl; fcntl.flock(9, fcntl.LOCK_EX)' </dev/null
    else
        echo "mbx policy staging requires flock, perl, or python3" >&2
        exit 1
    fi`

// All borrowers share directory. Receive the whole snapshot before locking
// that stable directory, and pin the live inode only for a private stage.
const writeMbxConfigScript = `export LC_ALL=C
set -eu
directory=$1
shift
mkdir -p -m 700 -- "$directory"
if [ "$policy" = "$directory" ]; then
    chmod -- 700 "$directory"
else
    mkdir -m 700 -- "$policy"
fi
temporary=$(mktemp "$policy/.config.XXXXXX")
trap 'rm -f -- "$temporary"' EXIT HUP INT TERM
cat > "$temporary"
chmod -- 600 "$temporary"
(` + lockMbxDirectoryScript + `
    mv -Tf -- "$temporary" "$policy/config.toml"
    if [ "$policy" != "$directory" ] && [ -e "$directory/config.toml" ]; then
        ln -- "$directory/config.toml" "$policy/base"
    fi
) 9<"$directory"
trap - EXIT HUP INT TERM
`

const linkMbxConfigScript = `for root in "$HOME/.config" "$@"; do
    mkdir -p -- "$root/mbx"
    link="$root/mbx/.config.mj-$$"
    ln -s -- "$directory/config.toml" "$link"
    mv -Tf -- "$link" "$root/mbx/config.toml"
done
`

const mbxConfigScript = `policy=$1
` + writeMbxConfigScript + linkMbxConfigScript

// The first writer to replace a shared base wins. A superseded candidate
// still links its homes to the current policy and promotes its own launchers.
const publishMbxConfigScript = `chmod -- 700 "$directory"
(` + lockMbxDirectoryScript + `
    if { [ -e "$policy/base" ] && [ "$directory/config.toml" -ef "$policy/base" ]; } ||
       { [ ! -e "$policy/base" ] && [ ! -e "$directory/config.toml" ]; }; then
        mv -Tf -- "$policy/config.toml" "$directory/config.toml"
    fi
) 9<"$directory"
` + linkMbxConfigScript

const inspectLegacyMbxScript = `set -eu
bin=$1
scheme=new
if [ -f "$bin/mbx" ]; then
    if grep -Fqx '# mjolnir-mbx-shim' "$bin/mbx"; then
        scheme=new
    else
        grep_status=$?
        case "$grep_status" in
            1) scheme=legacy ;;
            *)
                echo "could not inspect the Mjolnir mbx shim marker in $bin/mbx (grep exited $grep_status)" >&2
                exit 1
                ;;
        esac
    fi
fi
printf '%s' "$scheme"
`

const installMbxShimsScript = `set -eu
bin=$1 cargo_body=$2 mbx_body=$3
mkdir -p -- "$bin"
write_shim() {
    target=$1 body=$2
    temporary=$(mktemp "${target}.mj-XXXXXX")
    trap 'rm -f -- "$temporary"' EXIT HUP INT TERM
    {
        printf '%s\n' '#!/bin/sh' '# mjolnir-mbx-shim'
        printf '%s\n' "$body"
    } >"$temporary"
    chmod -- 755 "$temporary"
    mv -f -- "$temporary" "$target"
    trap - EXIT HUP INT TERM
}
write_shim "$bin/cargo" "$cargo_body"
write_shim "$bin/mbx" "$mbx_body"
`

const removeMbxShimsScript = `set -eu
bin=$1
for name in cargo mbx; do
    path="$bin/$name"
    if [ -f "$path" ] && [ ! -L "$path" ] && grep -Fqx '# mjolnir-mbx-shim' "$path"; then
        rm -f -- "$path"
    fi
done
`

// mbxContainer is the engine, container and SSH host (nil when local) of a
// session that can hold the build-cache mbx.
func mbxContainer(locator *core.TargetsTargetLocator) (engine string, containerID string, ssh *core.SshTarget, err error) {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalPodman:
		return "podman", locator.ContainerID, nil, nil
	case core.TargetsTargetLocatorLocalDocker:
		return "docker", locator.ContainerID, nil, nil
	case core.TargetsTargetLocatorSshPodman:
		return "podman", locator.ContainerID, locator.SSH, nil
	case core.TargetsTargetLocatorSshDocker:
		return "docker", locator.ContainerID, locator.SSH, nil
	case core.TargetsTargetLocatorSshNitro:
		return core.MicrovmEngine, locator.ContainerID, locator.SSH, nil
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorAppleContainer,
		core.TargetsTargetLocatorSshAppleContainer, core.TargetsTargetLocatorAwsEc2,
		core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare:
		return "", "", nil, errors.New("the build cache is only installed into Podman, Docker and Nitro sessions")
	}
	panic(fmt.Sprintf("unclassified target locator kind %v", locator.Kind))
}

// mbxShimBodies are the bodies of the marked `cargo` and `mbx` launchers for
// mbxBinary.
func mbxShimBodies(mbxBinary string) (cargoBody, mbxBody string) {
	quotedBinary := core.PosixQuote(mbxBinary)
	// mbx refuses a mise shim as the real Cargo, and a mise project image
	// (mj-dev and every `mj image build` image) has Cargo only behind mise's
	// shims. Under mise, take mise's environment for the build's own
	// directory first: it puts the real toolchain on PATH and pins
	// RUSTUP_TOOLCHAIN the way the shim would, per repository, including
	// tools that finished installing after the session started.
	cargoBody = "MBX_CARGO_SHIM_MODE=1\nMBX_CARGO_SHIM_PATH=$(command -v \"$0\")\nexport MBX_CARGO_SHIM_MODE MBX_CARGO_SHIM_PATH\nif command -v mise >/dev/null 2>&1; then\n    eval \"$(mise env -s bash 2>/dev/null)\" || true\nfi\nexec " + quotedBinary + " \"$@\""
	mbxBody = "exec " + quotedBinary + " \"$@\""
	return cargoBody, mbxBody
}

// InstallMbxShims installs marked Cargo and mbx launchers pointing at the
// staged binary.
func InstallMbxShims(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, mbxBinary string) error {
	if !core.IsAbsoluteOnHostOrTarget(mbxBinary) {
		return fmt.Errorf("staged mbx path is not absolute: %s", mbxBinary)
	}
	bin := workerRoot + "/bin"
	engine, containerID, ssh, err := mbxContainer(locator)
	if err != nil {
		return err
	}
	cargoBody, mbxBody := mbxShimBodies(mbxBinary)
	args := core.WithEngineArgv(append([]string{engine, "exec", containerID}, core.InContainerArgs([]string{"sh", "-c", installMbxShimsScript, "sh", bin, cargoBody, mbxBody})...))
	command := mbxCommand(ssh, args).
		WithPurpose("install the session mbx shims").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	_, err = targets.ExecuteChecked(executor, command)
	return err
}

// mbxCommand runs args, an engine's `exec`, on this machine, or on ssh's host
// when the container is remote.
func mbxCommand(ssh *core.SshTarget, args []string) core.CommandSpec {
	if ssh == nil {
		return core.NewCommandSpec(args[0], args[1:]).InContainer()
	}
	return core.SSHCommand(core.SshTrafficClassControl, ssh, args).InContainer()
}

// RemoveGeneratedMbxShims removes the marked mbx shims after cache
// verification failed.
func RemoveGeneratedMbxShims(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) error {
	engine, containerID, ssh, err := mbxContainer(locator)
	if err != nil {
		return err
	}
	args := core.WithEngineArgv(append([]string{engine, "exec", containerID}, core.InContainerArgs([]string{"sh", "-c", removeMbxShimsScript, "sh", workerRoot + "/bin"})...))
	command := mbxCommand(ssh, args).
		WithPurpose("remove marked mbx shims after cache verification failed").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	_, err = targets.ExecuteChecked(executor, command)
	return err
}

// VerifyMbxBinary checks that the staged mbx inside the session container
// reports expectedVersion.
func VerifyMbxBinary(executor core.CommandExecutor, locator *core.TargetsTargetLocator, mbxBinary string, expectedVersion string) error {
	if !core.IsAbsoluteOnHostOrTarget(mbxBinary) {
		return fmt.Errorf("staged mbx path is not absolute: %s", mbxBinary)
	}
	engine, containerID, ssh, err := mbxContainer(locator)
	if err != nil {
		return err
	}
	args := core.WithEngineArgv([]string{engine, "exec", containerID, mbxBinary, "--version"})
	command := mbxCommand(ssh, args).
		WithPurpose("verify the staged mbx inside the session container").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	output, err := executor.Execute(&command)
	if err != nil {
		return err
	}
	containerVersion, err := reportedMbxVersion(output, &command)
	if err != nil {
		return err
	}
	if expectedVersion != containerVersion {
		return fmt.Errorf("the container reports mbx %s, but the staged binary is mbx %s", containerVersion, expectedVersion)
	}
	return nil
}

func reportedMbxVersion(output core.CommandOutput, command *core.CommandSpec) (string, error) {
	if output.Status != 0 {
		return "", fmt.Errorf("%s failed with status %d: %s", command.Purpose, output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	fields := strings.Fields(lossyText(output.Stdout))
	if len(fields) == 0 {
		return "", errors.New("mbx --version returned no version")
	}
	return fields[len(fields)-1], nil
}

// SessionMbxPath is where a session keeps its private mbx executable.
func SessionMbxPath(workerRoot string) string {
	return core.Join(workerRoot, "mbx")
}

// ContainerMbxConfigDirectory is where a container keeps its private mbx
// policy snapshot: in the container's own control root, which no shared mount
// covers. It belongs to the container, not to one worker. A sub-agent that
// borrows its parent's container shares `$HOME`, so a link into a worker
// directory would dangle once that worker's directory is removed.
const ContainerMbxConfigDirectory = "/var/lib/hel/mbx-config"

// PreparedMbx keeps the container policy on its own filesystem and the
// binary and launchers beside their final names. A shared container may
// have several simultaneous preparations, even for the same worker.
type PreparedMbx struct {
	executor    core.CommandExecutor
	locator     *core.TargetsTargetLocator
	workerRoot  string
	configRoots []string
	name        string
	live        *LiveStaging
	ready       mbxPublication
}

// The shared policy can be ready even if this session's optional executable
// failed to stage. Only a complete stage can replace launchers.
type mbxPublication uint8

const (
	mbxNothingReady mbxPublication = iota
	mbxPolicyReady
	mbxComplete
)

// LiveMbx is for provisioning, where there is no swap left to accept.
func LiveMbx(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, configRoots []string) *PreparedMbx {
	return &PreparedMbx{executor: executor, locator: locator, workerRoot: workerRoot, configRoots: configRoots}
}

// The policy directory is shared by borrowers. A dot cannot occur in a
// session ID, so a sweep never matches a sibling whose ID extends this one.
func NewPreparedMbx(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot string, configRoots []string) (*PreparedMbx, error) {
	id, err := core.NewCommandID("mbx")
	if err != nil {
		return nil, err
	}
	p := LiveMbx(executor, locator, workerRoot, configRoots)
	prefix := ".mbx.mj-" + sessionID + "."
	p.name = prefix + id

	// Hold the same gate as worker staging from the registry snapshot until
	// the sweep finishes. A later attempt cannot start writing in between.
	owner, err := LockGate(executor, StoreGateFor(locator, workerRoot+"/staging"), sessionID, "register and sweep private mbx staging")
	if err != nil {
		return nil, err
	}
	defer owner.Release()
	var names []string
	p.live, names = liveStagingRegister(sessionID, p.name)
	policy := ""
	if locator.Kind != core.TargetsTargetLocatorSshNitro {
		policy = ContainerMbxConfigDirectory
	}
	const sweep = `set -eu
root=$1 policy=$2 prefix=$3
shift 3
for path in "$root/$prefix"* ${policy:+"$policy/$prefix"*}; do
    [ -d "$path" ] || continue
    for live in "$@"; do
        [ "${path##*/}" != "$live" ] || continue 2
    done
    rm -rf -- "$path"
done`
	args := []string{"sh", "-c", sweep, "mj-mbx-sweep", workerRoot, policy, prefix}
	command := core.LocatorCommand(core.SshTrafficClassControl, locator, append(args, names...)).
		WithPurpose("remove stale private mbx staging")
	if _, err := targets.ExecuteChecked(executor, command); err != nil {
		p.live.Release()
		return nil, err
	}
	return p, nil
}

func (p *PreparedMbx) root() string {
	if p.name == "" {
		return p.workerRoot
	}
	return core.Join(p.workerRoot, p.name)
}

func (p *PreparedMbx) policy() string {
	if p.name == "" {
		return ContainerMbxConfigDirectory
	}
	return core.Join(ContainerMbxConfigDirectory, p.name)
}

func (p *PreparedMbx) configCommand() []string {
	if p.name == "" {
		return append([]string{"sh", "-c", mbxConfigScript, "mj-mbx-config", p.policy()}, p.configRoots...)
	}
	return []string{"sh", "-c", `policy=$2
mkdir -m 700 -- "$3" || exit 1
` + writeMbxConfigScript, "mj-mbx-config", ContainerMbxConfigDirectory, p.policy(), p.root()}
}

func (p *PreparedMbx) StagePolicy(configuration string) (bool, error) {
	if _, _, _, err := mbxContainer(p.locator); err != nil {
		return false, err
	}
	command := core.LocatorCommand(core.SshTrafficClassControl, p.locator, p.configCommand()).
		WithSensitiveStdin([]byte(configuration)).
		WithPurpose("stage the session mbx configuration").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	if _, err := targets.ExecuteChecked(p.executor, command); err != nil {
		return false, err
	}
	p.ready = mbxPolicyReady
	return inspectLegacyMbx(p.executor, p.locator, p.workerRoot)
}

func (p *PreparedMbx) StageHostMbx(hostBinary, version string) error {
	if _, err := StageContainerMbx(p.executor, p.locator, p.root(), hostBinary, version); err != nil {
		return err
	}
	return p.StageShims()
}

// StagePinnedMbx uses the same immutable store as the worker for Nitro.
func (p *PreparedMbx) StagePinnedMbx(sessionID, source, version string) error {
	name := "mbx"
	if p.name != "" {
		name = core.Join(p.name, name)
	}
	binary, err := InstallSessionExecutable(p.executor, p.locator, sessionID, source, name)
	if err != nil {
		return err
	}
	return VerifyMbxBinary(p.executor, p.locator, binary, version)
}

func (p *PreparedMbx) StageShims() error {
	if err := InstallMbxShims(p.executor, p.locator, p.root(), SessionMbxPath(p.workerRoot)); err != nil {
		return err
	}
	p.ready = mbxComplete
	return nil
}

// Publish uses atomic renames for each live path. All sessions sharing the
// container link to the same policy file, never into a worker's staging.
func (p *PreparedMbx) Publish(executor core.CommandExecutor) error {
	if p == nil || p.name == "" || p.ready == mbxNothingReady {
		return nil
	}
	script := `set -eu
stage=$1 worker=$2 policy=$3 directory=$4
shift 4
`
	if p.locator.Kind != core.TargetsTargetLocatorSshNitro {
		script += publishMbxConfigScript
	}
	if p.ready == mbxComplete {
		script += PromoteWorkerBinary + `
mkdir -p -- "$worker/bin"
promote_worker_binary "$stage/mbx" "$worker/mbx"
mv -Tf -- "$stage/bin/mbx" "$worker/bin/mbx"
mv -Tf -- "$stage/bin/cargo" "$worker/bin/cargo"
`
	}
	args := []string{"sh", "-c", script, "mj-mbx-publish", p.root(), p.workerRoot, p.policy(), ContainerMbxConfigDirectory}
	command := core.LocatorCommand(core.SshTrafficClassControl, p.locator, append(args, p.configRoots...)).
		WithPurpose("publish the prepared session mbx")
	_, err := targets.ExecuteChecked(executor, command)
	return err
}

func (p *PreparedMbx) Close() {
	if p == nil || p.live == nil {
		return
	}
	defer p.live.Release()
	args := []string{"rm", "-rf", "--", p.root()}
	if p.locator.Kind != core.TargetsTargetLocatorSshNitro {
		args = append(args, p.policy())
	}
	command := core.LocatorCommand(core.SshTrafficClassControl, p.locator, args).WithPurpose("discard private mbx staging")
	if _, err := targets.ExecuteChecked(core.NewShutdownOnly(p.executor), command); err != nil {
		slog.Warn("mbx staging cleanup failed", "staging", p.name, "error", err)
	}
}

// mbxBinaryStageCommands are the commands that copy hostBinary from this
// machine into staged inside a local container. An SSH container host stages
// in one command instead (see StageSSHContainerMbx).
func mbxBinaryStageCommands(locator *core.TargetsTargetLocator, workerRoot string, hostBinary string, staged string) ([]core.CommandSpec, error) {
	engine, containerID, ssh, err := mbxContainer(locator)
	if err != nil {
		return nil, err
	}
	if engine == core.MicrovmEngine {
		return nil, errors.New("Nitro sessions install their own pinned mbx")
	}
	if ssh != nil {
		return nil, errors.New("SSH container hosts stage the mbx with stage_ssh_container_mbx")
	}
	commands := []core.CommandSpec{
		core.ContainerUpload(engine, hostBinary, containerID, staged).
			WithPurpose("copy the host mbx into the session container"),
		core.NewCommandSpec(engine, ContainerUploadOwnershipArgs(engine, containerID, workerRoot, []string{staged})).
			InContainer().
			WithPurpose("match the staged mbx to the worker directory owner"),
		core.NewCommandSpec(engine, []string{"exec", containerID, "chmod", "755", staged}).
			InContainer().
			WithPurpose("make the staged mbx executable"),
	}
	for index := range commands {
		commands[index] = commands[index].WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	}
	return commands, nil
}

func mbxContainerCommand(locator *core.TargetsTargetLocator, verbs []string, purpose string) (core.CommandSpec, error) {
	engine, containerID, ssh, err := mbxContainer(locator)
	if err != nil {
		return core.CommandSpec{}, err
	}
	args := core.WithEngineArgv(append([]string{engine, "exec", containerID}, verbs...))
	return mbxCommand(ssh, args).
		WithPurpose(purpose).
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing}), nil
}

// StageContainerMbx stages the container host's own hostBinary as
// `<worker_root>/mbx`.
//
// The executable is copied under a unique sibling name by the engine on the
// host that owns the container, checked there against expectedVersion, and
// only then renamed over the stable path, so a running launcher always finds
// a whole executable. The host's hostBinary is only ever read.
func StageContainerMbx(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, hostBinary string, expectedVersion string) (string, error) {
	if !core.IsAbsoluteOnHostOrTarget(hostBinary) {
		return "", fmt.Errorf("host mbx path is not absolute: %s", hostBinary)
	}
	destination := SessionMbxPath(workerRoot)
	id, err := core.NewCommandID("mbx")
	if err != nil {
		return "", err
	}
	staged := core.Text(core.Join(workerRoot, ".mbx.mj-"+id))
	stage := func() error {
		commands, err := mbxBinaryStageCommands(locator, workerRoot, hostBinary, staged)
		if err != nil {
			return err
		}
		for _, command := range commands {
			if _, err := targets.ExecuteChecked(executor, command); err != nil {
				return err
			}
		}
		if err := VerifyMbxBinary(executor, locator, staged, expectedVersion); err != nil {
			return err
		}
		publish, err := mbxContainerCommand(locator, []string{"mv", "-f", "--", staged, destination}, "publish the staged mbx")
		if err != nil {
			return err
		}
		_, err = targets.ExecuteChecked(executor, publish)
		return err
	}
	if err := stage(); err != nil {
		// Remove only the private staging name; the host executable is never
		// part of cleanup.
		cleanup, cleanupErr := mbxContainerCommand(locator, []string{"rm", "-f", "--", staged}, "remove the failed mbx staging file")
		if cleanupErr == nil {
			_, cleanupErr = targets.ExecuteChecked(executor, cleanup)
		}
		if cleanupErr != nil {
			slog.Warn("could not remove the failed mbx staging file", "path", staged, "error", cleanupErr)
		}
		return "", err
	}
	return destination, nil
}

// A legacy private executable gets only the policy. Inspecting it never
// needs to write the live links, even during immediate installation.
func inspectLegacyMbx(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string) (bool, error) {
	command := core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", inspectLegacyMbxScript, "sh", workerRoot + "/bin"}).
		WithPurpose("inspect legacy mbx").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	output, err := targets.ExecuteChecked(executor, command)
	if err != nil {
		return false, err
	}
	switch string(output.Stdout) {
	case "legacy":
		return true, nil
	case "new":
		return false, nil
	}
	return false, fmt.Errorf("container mbx scheme inspection returned unexpected output: %s", lossyText(output.Stdout))
}

// HostMbx is the container host's own mbx, as an SSH container session
// stages it.
type HostMbx struct {
	Program string
	Version string
}

// SshContainerMbxKind names how StageSSHContainerMbx left the session's mbx.
type SshContainerMbxKind int

const (
	// SshContainerMbxLegacy: an older private mbx keeps its executable; it
	// now has the policy.
	SshContainerMbxLegacy SshContainerMbxKind = iota
	// SshContainerMbxHostMbxUnavailable: the container host has no mbx to
	// stage, and no private one is there.
	SshContainerMbxHostMbxUnavailable
	// SshContainerMbxInstalled: the host's mbx was staged and verified; its
	// launchers are installed at Installed.
	SshContainerMbxInstalled
)

// SshContainerMbx is how StageSSHContainerMbx left the session's mbx (Rust
// enum SshContainerMbx). Installed is the staged mbx's path when Kind is
// SshContainerMbxInstalled.
type SshContainerMbx struct {
	Kind      SshContainerMbxKind
	Installed string
}

const sshResultPrefix = "mj-mbx-result: "
const sshPolicyReady = sshResultPrefix + "policy"

// sshMbxStepPurposes are the purposes of the steps sshContainerMbxScript
// runs, which a failed step reports by index. They are the purposes the
// separate commands had.
var sshMbxStepPurposes = [8]string{
	"stage the session mbx configuration",
	"inspect legacy mbx",
	"copy the host mbx into the session container",
	"match the staged mbx to the worker directory owner",
	"make the staged mbx executable",
	"verify the staged mbx inside the session container",
	"publish the staged mbx",
	"install the session mbx shims",
}

const removeFailedMbxPurpose = "remove the failed mbx staging file"

// StageSSHContainerMbx keeps the host-side copy, verification and launcher
// generation in one SSH command. The policy travels only on stdin.
func (p *PreparedMbx) StageSSHContainerMbx(configuration string, hostMbx *HostMbx) (SshContainerMbx, error) {
	locator, executor, workerRoot := p.locator, p.executor, p.root()
	engine, containerID, ssh, err := mbxContainer(locator)
	if err != nil {
		return SshContainerMbx{}, err
	}
	if ssh == nil || (engine != "podman" && engine != "docker") {
		return SshContainerMbx{}, errors.New("the build cache is staged in one command only on SSH Podman and Docker hosts")
	}
	if hostMbx != nil && !core.IsAbsoluteOnHostOrTarget(hostMbx.Program) {
		return SshContainerMbx{}, fmt.Errorf("host mbx path is not absolute: %s", hostMbx.Program)
	}
	id, err := core.NewCommandID("mbx")
	if err != nil {
		return SshContainerMbx{}, err
	}
	staged := core.Text(core.Join(workerRoot, ".mbx.mj-"+id))
	destination := SessionMbxPath(workerRoot)
	script := p.sshContainerMbxScript(engine, containerID, hostMbx, staged, destination)
	command := core.SSHCommandOwned(core.SshTrafficClassBulk, ssh, []string{"sh", "-c", script, "mj-mbx-stage"}).
		WithSensitiveStdin([]byte(configuration)).
		WithPurpose("stage the session mbx in the container").
		InContainer().
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	output, err := executor.Execute(&command)
	if err != nil {
		return SshContainerMbx{}, err
	}
	// Step zero can succeed even when a later copy or verification fails.
	if bytes.Contains(output.Stdout, []byte("\n"+sshPolicyReady+"\n")) {
		p.ready = mbxPolicyReady
	}
	// Cleanup of the staging file is best effort; its failure is worth a line
	// in the log even when everything else worked.
	core.LogCommandWarnings(&command, &output)
	output, err = targets.CheckOutput(&command, output)
	if err != nil {
		return SshContainerMbx{}, err
	}
	reported := lossyText(output.Stdout)
	// Rust's `lines().rev()`: an empty trailing piece cannot match the prefix.
	lines := strings.Split(reported, "\n")
	var result *string
	for index := len(lines) - 1; index >= 0; index-- {
		if rest, ok := strings.CutPrefix(strings.TrimSuffix(lines[index], "\r"), sshResultPrefix); ok {
			result = &rest
			break
		}
	}
	if result != nil {
		switch *result {
		case "legacy":
			return SshContainerMbx{Kind: SshContainerMbxLegacy}, nil
		case "unavailable":
			return SshContainerMbx{Kind: SshContainerMbxHostMbxUnavailable}, nil
		case "staged":
			p.ready = mbxComplete
			return SshContainerMbx{Kind: SshContainerMbxInstalled, Installed: destination}, nil
		}
		return SshContainerMbx{}, fmt.Errorf("staging the session mbx reported an unexpected result: %s", *result)
	}
	return SshContainerMbx{}, fmt.Errorf("staging the session mbx reported an unexpected result: %s", strings.TrimSpace(reported))
}

// sshContainerMbxScript is the host-side script behind StageSSHContainerMbx.
// Every value is quoted into it; the policy snapshot arrives on its stdin.
// staged and destination are used only with hostMbx.
//
// A failed step prints the marker core.StepScriptError decodes, naming the
// step's purpose, then the script exits with its status, or with 1 when the copy
// failed (core.CommandStepOf). A file staged in the container is removed on every
// exit before it is published, so no path leaves one behind; the host's own mbx
// is only ever read.
func (p *PreparedMbx) sshContainerMbxScript(engine, containerID string, hostMbx *HostMbx, staged, destination string) string {
	workerRoot := p.workerRoot
	quote := core.PosixQuote
	jsonQuote := func(text string) string {
		encoded, err := core.SerdeJSON(text)
		if err != nil {
			panic(fmt.Sprintf("serialize purpose: %v", err))
		}
		return quote(string(encoded))
	}
	purpose := func(index int) string { return jsonQuote(sshMbxStepPurposes[index]) }
	config := core.JoinRemoteCommand(core.InContainerArgs(p.configCommand()))
	legacy := purpose(1)
	script := `mj_engine() {
    ` + core.EngineShellWords(engine) + ` "$@"
}
mj_failed() {
    printf '\nMJ_STEP_FAILED %s %s %s\n' "$1" "$2" "$3" >&2
}
mj_step() {
    mj_index=$1 mj_label=$2
    shift 2
    "$@"
    mj_code=$?
    if [ "$mj_code" -ne 0 ]; then
        mj_failed "$mj_index" "$mj_code" "$mj_label"
        [ "$mj_index" -ne 2 ] || exit 1 # The copy.
        exit "$mj_code"
    fi
}
container=` + quote(containerID) + `
mj_staged=
mj_cleanup() {
    mj_original=$?
    trap - EXIT HUP INT TERM
    if [ -n "$mj_staged" ]; then
        mj_engine exec "$container" rm -f -- "$mj_staged" || printf '\nMJ_STEP_WARNING 8 %s %s\n' "$?" ` + jsonQuote(removeFailedMbxPurpose) + ` >&2
    fi
    exit "$mj_original"
}
trap mj_cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
mj_step 0 ` + purpose(0) + ` mj_engine exec -i "$container" ` + config + `
printf '\n` + sshPolicyReady + `\n'
mj_scheme=$(mj_engine exec "$container" ` + core.ContainerShellWords("sh") + ` -c ` + quote(inspectLegacyMbxScript) + ` sh ` + quote(workerRoot+"/bin") + `)
mj_code=$?
if [ "$mj_code" -ne 0 ]; then
    mj_failed 1 "$mj_code" ` + legacy + `
    exit "$mj_code"
fi
case "$mj_scheme" in
    legacy) printf '` + sshResultPrefix + `legacy\n'; exit 0 ;;
    new) ;;
    *)
        printf 'container mbx scheme inspection returned unexpected output: %s\n' "$mj_scheme" >&2
        mj_failed 1 1 ` + legacy + `
        exit 1
        ;;
esac
`
	if hostMbx == nil {
		return script + "printf '" + sshResultPrefix + "unavailable\\n'\n"
	}
	ownershipArgs := ContainerUploadOwnershipArgs(engine, containerID, workerRoot, []string{staged})
	quotedOwnership := make([]string, 0, len(ownershipArgs))
	for _, arg := range ownershipArgs {
		quotedOwnership = append(quotedOwnership, quote(arg))
	}
	cargoBody, mbxBody := mbxShimBodies(SessionMbxPath(p.workerRoot))
	verify := purpose(5)
	version := quote(hostMbx.Version)
	return script + `mj_staged=` + quote(staged) + `
mj_step 2 ` + purpose(2) + ` mj_engine cp ` + quote(hostMbx.Program) + ` "$container:$mj_staged"
mj_step 3 ` + purpose(3) + ` mj_engine ` + strings.Join(quotedOwnership, " ") + `
mj_step 4 ` + purpose(4) + ` mj_engine exec "$container" chmod 755 "$mj_staged"
mj_reported=$(mj_engine exec "$container" "$mj_staged" --version)
mj_code=$?
if [ "$mj_code" -ne 0 ]; then
    mj_failed 5 "$mj_code" ` + verify + `
    exit "$mj_code"
fi
mj_found=
set -f
for mj_word in $mj_reported; do mj_found=$mj_word; done
set +f
if [ "$mj_found" != ` + version + ` ]; then
    printf 'the container reports mbx %s, but the staged binary is mbx %s\n' "$mj_found" ` + version + ` >&2
    mj_failed 5 1 ` + verify + `
    exit 1
fi
mj_step 6 ` + purpose(6) + ` mj_engine exec "$container" mv -f -- "$mj_staged" ` + quote(destination) + `
mj_staged=
mj_step 7 ` + purpose(7) + ` mj_engine exec "$container" ` + core.ContainerShellWords("sh") + ` -c ` + quote(installMbxShimsScript) + ` sh ` + quote(p.root()+"/bin") + ` ` + quote(cargoBody) + ` ` + quote(mbxBody) + `
printf '` + sshResultPrefix + `staged\n'
`
}

// StagedWorkerProfile is the staged files a worker's profile install
// uploads.
type StagedWorkerProfile struct {
	Launch      string // Empty for a profile refresh, which leaves live settings in place.
	Ownership   string
	Profile     string
	SharedLogin *SharedLogin
	SharedPaths []string
}

// All transfers, including the remote container archive and permission
// changes, use the same list of files selected for this install.
func (s StagedWorkerProfile) files(settingsName string) []workerFile {
	var files []workerFile
	if s.Launch != "" {
		files = append(files, workerFile{settingsName, s.Launch, "launch configuration", "settings.json"})
	}
	peer := filepath.Join(filepath.Dir(s.Ownership), core.WorkerPeerFile)
	return append(files,
		workerFile{"ownership.json", s.Ownership, "ownership marker", "ownership.json"},
		workerFile{core.WorkerPeerFile, peer, "peer metadata", core.WorkerPeerFile})
}

// InstallWorkerProfileFiles installs the profile and its staged worker files.
func InstallWorkerProfileFiles(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, workerRoot string, profileHome string, staged StagedWorkerProfile, layout core.WorkerRootLayout) error {
	return installWorkerProfileFiles(executor, locator, sessionID, workerRoot, profileHome, staged, layout.Settings)
}

func installWorkerProfileFiles(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, workerRoot, profileHome string, staged StagedWorkerProfile, settingsName string) error {
	files := staged.files(settingsName)
	profileStage := staged.Profile
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare:
		if info, err := os.Stat(profileStage); err == nil && info.IsDir() {
			// A staged home that is a link to a profile home, left for a
			// session an earlier release started there, is replaced by a
			// directory of its own. Copying through it would write this
			// stage over the person's own configuration.
			if info, err := os.Lstat(profileHome); err == nil && core.ModeIsLink(info.Mode()) {
				if err := installRemoveFile(profileHome); err != nil {
					return fmt.Errorf("unlink the earlier session's profile home link %s: %w", profileHome, rustIOError(err))
				}
			}
			if err := os.MkdirAll(profileHome, 0o777); err != nil {
				return fmt.Errorf("create isolated local profile: %w", rustIOError(err))
			}
			if err := InstallLocalProfileStage(profileStage, profileHome, staged.SharedLogin); err != nil {
				return err
			}
		}
		if localWindows(locator) {
			return installLocalWindowsWorkerFiles(workerRoot, files, settingsName)
		}
		mkdir := core.NewCommandSpec("mkdir", []string{"-p", workerRoot}).WithPurpose("create local bare worker directory")
		if _, err := targets.ExecuteChecked(executor, mkdir); err != nil {
			return err
		}
		for _, file := range files {
			command := core.NewCommandSpec("cp", []string{file.source, workerRoot + "/" + file.name}).
				WithPurpose("install local worker " + file.what)
			if _, err := targets.ExecuteChecked(executor, command); err != nil {
				return err
			}
		}
		return nil
	case core.TargetsTargetLocatorSshHostBare:
		if err := UnlinkHostBareProfileHome(executor, locator, sessionID, profileHome); err != nil {
			return err
		}
		return installWorkerOverSSH(executor, locator.SSH, workerRoot, profileHome, profileStage, staged.SharedPaths, files)
	case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare:
		if ssh := WindowsHost(locator); ssh != nil {
			controlRoot, err := core.WorkerRoot(locator, sessionID)
			if err != nil {
				return err
			}
			return installWorkerOverWindowsSSHNamed(executor, ssh, workerRoot, controlRoot, profileHome, profileStage, files)
		}
		return installWorkerOverSSH(executor, locator.SSH, workerRoot, profileHome, profileStage, staged.SharedPaths, files)
	default:
	}
	endpoint, ok := locator.ContainerEndpoint()
	if !ok {
		panic("container locator")
	}
	engine, ssh, containerID := endpoint.Engine, endpoint.SSH, endpoint.ContainerID
	upload := ""
	if ssh != nil {
		upload = core.RemoteUploadStaging + "/" + sessionID
		// The profile upload creates `{upload}` (under umask 077); the
		// worker files travel with the install script below.
		stagedProfile := upload + "/profile"
		if engine == core.MicrovmEngine {
			// A Nitro guest does not share its profile objects with the
			// hypervisor account or another guest.
			if err := uploadLegacyProfileArchive(executor, ssh, profileStage, stagedProfile, nil); err != nil {
				return err
			}
		} else if err := uploadProfileArchive(executor, ssh, profileStage, stagedProfile, staged.SharedPaths); err != nil {
			return err
		}
	}

	copyInto := func(source, destination string) core.CommandSpec {
		return core.ContainerUpload(engine, source, containerID, destination)
	}
	// Apple requires an absolute source for the contents-copy suffix `/.`.
	// Resolve the home-relative staging path on the SSH host.
	profileCopy := copyInto(profileStage+"/.", profileHome)
	if ssh != nil {
		profileCopy = core.NewCommandSpec("sh", []string{
			"-c",
			fmt.Sprintf(`exec %s cp "$HOME/$1/." "$2"`, core.EngineShellWords(engine)),
			"mj-profile-copy",
			upload + "/profile",
			containerID + ":" + profileHome,
		}).IntoContainer()
	}
	stagedFile := func(file, name string) string {
		if ssh != nil {
			return upload + "/" + name
		}
		return file
	}
	containerExec := func(args ...string) core.CommandSpec {
		return core.NewCommandSpec(engine, append([]string{"exec", containerID}, args...)).InContainer()
	}
	commands := []core.CommandSpec{
		containerExec("mkdir", "-p", workerRoot, profileHome).
			WithPurpose("create target worker directories"),
	}
	var installed []string
	for _, file := range files {
		path := workerRoot + "/" + file.name
		installed = append(installed, path)
		commands = append(commands, copyInto(stagedFile(file.source, file.archiveName), path).
			WithPurpose("upload worker "+file.what))
	}
	commands = append(commands,
		profileCopy.WithPurpose("upload harness profile allowlist"),
		core.NewCommandSpec(engine, ContainerUploadOwnershipArgs(engine, containerID, workerRoot, append(installed, profileHome))).
			InContainer().
			WithPurpose("match uploaded files to the worker directory owner"),
		// A copy from a Windows computer carries no Unix mode, so the worker
		// files are restricted here with the profile.
		containerExec(append([]string{"chmod", "-R", "go-rwx", profileHome}, installed...)...).
			WithPurpose("restrict harness profile permissions"),
	)
	if ssh != nil {
		// The worker files arrive on the script's stdin, so they cost no SSH
		// command of their own and stay out of argv. The first step unpacks
		// them into the staging the profile upload created.
		workerFiles, err := workerFilesArchive(files)
		if err != nil {
			return err
		}
		stageFiles := core.NewCommandSpec("sh", []string{
			"-c",
			`export LC_ALL=C; umask 077; mkdir -p -- "$1"; exec tar -xf - --no-same-owner --no-same-permissions -C "$1"`,
			"mj-stage-worker-files",
			upload,
		})
		// Remove the staging only after all install steps succeed.
		commands = append([]core.CommandSpec{stageFiles}, commands...)
		commands = append(commands, core.NewCommandSpec("rm", []string{"-rf", "--", upload}))
		steps := make([]core.CommandStep, 0, len(commands))
		for _, command := range commands {
			steps = append(steps, core.CommandStepOf("install remote container worker", command))
		}
		// The steps on the host name only paths relative to its home, which an
		// error does not place anyway.
		_, err = targets.ExecuteChecked(executor,
			core.SSHCommandOwned(core.SshTrafficClassBulk, ssh, core.StepScript(steps)).
				WithPurpose("install remote container worker").
				InContainer().
				WithSensitiveStdin(workerFiles))
		return err
	}
	for _, command := range commands {
		if _, err := targets.ExecuteChecked(executor, command); err != nil {
			return err
		}
	}
	return nil
}

type workerFile struct {
	name        string
	source      string
	what        string
	archiveName string
}

// workerFilesArchive is an uncompressed tar of small private files, each
// mode 0600, with GNU headers as the tar crate writes them.
func workerFilesArchive(files []workerFile) ([]byte, error) {
	var buffer bytes.Buffer
	archive := tar.NewWriter(&buffer)
	for _, file := range files {
		body, err := os.ReadFile(file.source)
		if err != nil {
			return nil, fmt.Errorf("read worker upload %s: %w", file.source, rustIOError(err))
		}
		if err := archive.WriteHeader(&tar.Header{
			Name:     file.archiveName,
			Mode:     0o600,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
			ModTime:  time.Unix(0, 0),
			Format:   tar.FormatGNU,
		}); err != nil {
			return nil, rustIOError(err)
		}
		if _, err := archive.Write(body); err != nil {
			return nil, rustIOError(err)
		}
	}
	if err := archive.Close(); err != nil {
		return nil, rustIOError(err)
	}
	return buffer.Bytes(), nil
}

// UnlinkHostBareProfileHome replaces a whole-home link without traversing
// its personal-home target.
func UnlinkHostBareProfileHome(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, home string) error {
	if locator.Kind != core.TargetsTargetLocatorSshHostBare {
		return nil
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, locator, sessionID, []string{
		"sh",
		"-c",
		`if [ -L "$1" ]; then rm -f -- "$1"; fi`,
		"mj-unlink-profile",
		home,
	}, "unlink a shared host-bare profile home")
	if err != nil {
		return err
	}
	_, err = targets.ExecuteChecked(executor, command)
	return err
}

// ClearProfileConfiguration refreshes configuration without removing native
// history or skills the harness maintains itself. Absent destination
// settings must not inherit the source's.
func ClearProfileConfiguration(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, home string, harness core.HarnessKind) error {
	paths, protectedPaths := ProfileClearSpec(harness)
	return ClearProfilePaths(executor, locator, sessionID, home, paths, protectedPaths)
}

// ClearProfilePaths removes selected entries from a session's private profile home.
func ClearProfilePaths(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, home string, paths, protectedPaths []string) error {
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		if windows.Local() {
			return core.ClearWindowsProfile(home, paths, protectedPaths)
		}
		root, err := core.WorkerRoot(locator, sessionID)
		if err != nil {
			return err
		}
		args := []string{"clear-windows-profile", "--home", home}
		for _, path := range paths {
			args = append(args, "--clear", path)
		}
		for _, path := range protectedPaths {
			args = append(args, "--protected", path)
		}
		command := windows.WorkerCommand(core.SshTrafficClassControl, root, args).WithPurpose("replace profile configuration while retaining native state")
		_, err = targets.ExecuteChecked(executor, command)
		return err
	}
	var script strings.Builder
	script.WriteString("set -eu\n")
	if locator.Kind == core.TargetsTargetLocatorSshHostBare {
		fmt.Fprintf(&script, "if [ -L %s ]; then echo 'shared profile home' >&2; exit 1; fi\n", core.PosixQuote(home))
	}
	for _, relative := range paths {
		path := core.Join(home, relative)
		quoted := core.PosixQuote(core.Text(path))
		var protected []string
		for _, owned := range protectedPaths {
			tail, ok := pathStripPrefix(owned, relative)
			if !ok {
				continue
			}
			if components := pathComponents(tail); len(components) > 0 {
				protected = append(protected, core.PosixQuote(components[0]))
			}
		}
		if len(protected) == 0 {
			fmt.Fprintf(&script, "rm -rf -- %s\n", quoted)
		} else {
			fmt.Fprintf(&script, "if [ -L %s ]; then rm -f -- %s; else\nfor entry in %s/* %s/.[!.]* %s/..?*; do\ncase \"${entry##*/}\" in %s) continue ;; esac\nrm -rf -- \"$entry\"\ndone\nfi\n",
				quoted, quoted, quoted, quoted, quoted, strings.Join(protected, "|"))
		}
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, locator, sessionID,
		[]string{"sh", "-c", script.String()}, "replace profile configuration while retaining native state")
	if err != nil {
		return err
	}
	_, err = targets.ExecuteChecked(executor, command)
	return err
}

// ProfileClearSpec is the shared overlay clearing contract for live refresh
// and staged reload: the profile paths to clear, and the harness-owned paths
// under them to keep.
func ProfileClearSpec(harness core.HarnessKind) (paths []string, protectedPaths []string) {
	paths = slices.Clone(ProfileConfigurationPaths(harness))
	paths = append(paths, harness.CredentialFileName())
	paths = append(paths, core.AwsCredentialsFiles[:]...)
	if harness == core.HarnessKindCodex {
		paths = append(paths, StagedCatalogFile)
	}
	if harness == core.HarnessKindDsh {
		// Releases through 3.15.0 staged these where DSH does not read them (#2235).
		paths = append(append(paths, harness.AgentInstructionsFile()), harness.SyncedSkillDirs()...)
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	protectedPaths = append([]string{}, harness.HarnessOwnedSkillPaths()...)
	return paths, protectedPaths
}

// InstallReloadCandidate stages a reload candidate under
// the live worker's candidate layout, through the same transfer
// paths as a worker's own files, with no login links in the private overlay,
// then uploads its manifest. Live files are not touched.
func InstallReloadCandidate(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, workerRoot string, candidateID string, manifest string, staged StagedWorkerProfile) error {
	if err := core.ValidateCandidateID(candidateID); err != nil {
		return err
	}
	layout, err := SettledWorkerRootLayout(executor, locator, workerRoot, "")
	if err != nil {
		return err
	}
	root := workerRoot + "/" + layout.ReloadCandidates + "/" + candidateID
	// Reuse the exact transfer paths, with no login links in the private overlay.
	if err := installWorkerProfileFiles(executor, locator, sessionID, root, root+"/profile", StagedWorkerProfile{
		Launch:      staged.Launch,
		Ownership:   staged.Ownership,
		Profile:     staged.Profile,
		SharedLogin: nil,
		SharedPaths: staged.SharedPaths,
	}, layout.Settings); err != nil {
		return err
	}
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		body, err := os.ReadFile(manifest)
		if err != nil {
			return rustIOError(err)
		}
		destination := core.JoinForSSH(core.SshHostOsWindows, root, "manifest.json")
		if windows.Local() {
			return core.AtomicWrite(destination, body)
		}
		args := []string{"write-private-file", "--path", destination, "--size", strconv.Itoa(len(body))}
		command := windows.WorkerCommand(core.SshTrafficClassBulk, workerRoot, args).WithPurpose("upload reload candidate manifest").WithSensitiveStdin(body)
		output, err := executor.ExecuteWithStdin(&command, bytes.NewReader(body))
		if err != nil {
			return err
		}
		_, err = core.CheckedCommandOutput(&command, output)
		return WindowsPrivateWriteError(err)
	}
	destination := root + "/manifest.json"
	command, err := core.CommandOnLocator(core.SshTrafficClassBulk, locator, sessionID, []string{
		"sh", "-c", "export LC_ALL=C; umask 077; exec cat > \"$1\"", "mj-reload-manifest", destination,
	}, "upload reload candidate manifest")
	if err != nil {
		return err
	}
	command = command.WithWritesPathAt(locator, destination)
	input, err := os.Open(manifest)
	if err != nil {
		return rustIOError(err)
	}
	defer input.Close() //nolint:errcheck // read-only handle
	output, err := executor.ExecuteWithStdin(&command, input)
	if err != nil {
		return err
	}
	_, err = core.CheckedCommandOutput(&command, output)
	return err
}

// RemoveReloadCandidate removes a staged reload candidate.
func RemoveReloadCandidate(executor core.CommandExecutor, locator *core.TargetsTargetLocator, workerRoot string, candidateID string) error {
	if err := core.ValidateCandidateID(candidateID); err != nil {
		return err
	}
	layout, err := SettledWorkerRootLayout(executor, locator, workerRoot, "")
	if err != nil {
		return err
	}
	path := workerRoot + "/" + layout.ReloadCandidates + "/" + candidateID
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		path = windowsText(path)
		if windows.Local() {
			return targets.RemoveWindowsTree(path)
		}
		args := []string{"windows-cleanup", "--root", windowsText(workerRoot), "--path", path}
		_, err = targets.ExecuteChecked(executor, windows.WorkerCommand(core.SshTrafficClassControl, workerRoot, args).WithPurpose("remove reload candidate"))
		return err
	}
	_, err = targets.ExecuteChecked(executor, core.LocatorCommand(core.SshTrafficClassControl, locator,
		[]string{"rm", "-rf", "--", path}).WithPurpose("remove reload candidate"))
	return err
}

// UploadWorkerFile streams a file to destination on the host, readable only by
// its user. The caller owns partial-file cleanup. OpenSSH's scp reads its input
// itself, outside the lifecycle's byte accounting. Carry the bytes on the same
// supervised stdin path as profiles.
func UploadWorkerFile(executor core.CommandExecutor, ssh *core.SshTarget, source string, destination string, purpose string) error {
	command := core.SSHCommand(core.SshTrafficClassBulk, ssh, []string{
		"sh", "-c", "export LC_ALL=C; umask 077; exec cat > \"$1\"", "mj-upload", destination,
	}).WithPurpose(purpose).WithWritesPath(destination)
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open upload %s: %w", source, rustIOError(err))
	}
	defer input.Close() //nolint:errcheck // read-only handle
	output, err := executor.ExecuteWithStdin(&command, input)
	if err != nil {
		return err
	}
	_, err = core.CheckedCommandOutput(&command, output)
	return err
}

func installWorkerOverSSH(executor core.CommandExecutor, ssh *core.SshTarget, workerRoot, profileHome, profileStage string, sharedPaths []string, files []workerFile) error {
	if _, err := targets.ExecuteChecked(executor,
		core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"mkdir", "-p", workerRoot, profileHome}).
			WithPurpose("create SSH worker directories")); err != nil {
		return err
	}
	for _, file := range files {
		if err := UploadWorkerFile(executor, ssh, file.source, workerRoot+"/"+file.name, "upload SSH worker file"); err != nil {
			return err
		}
	}
	incomingProfile := profileHome + ".incoming"
	if err := uploadProfileArchive(executor, ssh, profileStage, incomingProfile, sharedPaths); err != nil {
		return err
	}
	for _, command := range []core.CommandSpec{
		core.SSHCommand(core.SshTrafficClassBulk, ssh, []string{"env", "LC_ALL=C", "cp", "-R", incomingProfile + "/.", profileHome}).
			WithPurpose("install SSH harness profile allowlist").WithWritesPath(profileHome),
		core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"rm", "-rf", "--", incomingProfile}).
			WithPurpose("remove SSH profile staging"),
		core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"chmod", "-R", "go-rwx", profileHome}).
			WithPurpose("restrict SSH harness profile permissions"),
	} {
		if _, err := targets.ExecuteChecked(executor, command); err != nil {
			return err
		}
	}
	return nil
}

const profileContentStore = ".cache/mjolnir/profile-content"

// profileContentMissing is the exit status of installProfileContent when the
// host lacks content the archive only linked to.
const profileContentMissing = 75

// profileStageMissing: a retired/incomplete stage consumes the same existing
// retry slot as a missing content pin, but needs a fresh host query rather
// than missing keys.
const profileStageMissing = 76

// profileUpload is one active private profile staging directory.
// Registration and collection take the same store gate. A collector's
// snapshot cannot predate a directory that an active attempt is about to
// use.
type profileUpload struct {
	store string
	token string
}

// profileUploads is the active staging tokens by store registry key.
type profileUploads struct {
	sync.Mutex
	tokens map[string]map[string]struct{}
}

// activeProfileUploads is Rust's lazily created `profile_uploads()`.
var activeProfileUploads = &profileUploads{tokens: map[string]map[string]struct{}{}}

func registerProfileUpload(store string, token string) *profileUpload {
	activeProfileUploads.Lock()
	defer activeProfileUploads.Unlock()
	if activeProfileUploads.tokens[store] == nil {
		activeProfileUploads.tokens[store] = map[string]struct{}{}
	}
	activeProfileUploads.tokens[store][token] = struct{}{}
	return &profileUpload{store: store, token: token}
}

// activeProfileUploadTokens is the tokens registered for store, in no
// particular order.
func activeProfileUploadTokens(store string) []string {
	activeProfileUploads.Lock()
	defer activeProfileUploads.Unlock()
	tokens := make([]string, 0, len(activeProfileUploads.tokens[store]))
	for token := range activeProfileUploads.tokens[store] {
		tokens = append(tokens, token)
	}
	return tokens
}

// drop is Rust's Drop for ProfileUpload: it unregisters the token.
func (u *profileUpload) drop() {
	activeProfileUploads.Lock()
	defer activeProfileUploads.Unlock()
	if tokens, ok := activeProfileUploads.tokens[u.store]; ok {
		delete(tokens, u.token)
		if len(tokens) == 0 {
			delete(activeProfileUploads.tokens, u.store)
		}
	}
}

// profileScript reuses teardown's process identity, including boot/start
// identity on Linux. A failed identity query never authorizes deletion.
func profileScript(body string) string {
	return "export LC_ALL=C\n" + core.ProcessBirthScript + "\nmj_profile_stage_missing_status=" + strconv.Itoa(profileStageMissing) +
		"\n" + profileOwnerScript + "\n" + body
}

const profileOwnerScript = `mj_profile_stage_missing() {
    echo "stage removed by a collector or incomplete: $work" >&2
    return "$mj_profile_stage_missing_status"
}
mj_profile_check_marker() {
    marker=$(cat -- "$1" 2>/dev/null) || { mj_profile_stage_missing; return "$mj_profile_stage_missing_status"; }
    [ "$marker" = "${work##*/}" ] || mj_profile_stage_missing
}
mj_profile_claim() {
    birth=$(mj_process_birth "$$") || birth=
    if [ -z "$birth" ]; then
        echo "cannot identify profile stage process $$ in $work" >&2
        return 1
    fi
    # The first write of a later phase replaces its owner atomically. Never
    # recreate a collected directory, or treat a partial receive as complete.
    if ! { printf '%s\n%s\n' "$$" "$birth" > "$work/.owner.next" &&
           mv -- "$work/.owner.next" "$work/.owner"; }; then
        mj_profile_stage_missing; return "$mj_profile_stage_missing_status"
    fi
    mj_profile_check_marker "$work/.token"
}
mj_profile_quiescent() {
    # Foreground payload work has finished. Match the exact owning identity,
    # so a killed later phase cannot inherit its predecessor's completion.
    if ! { cat -- "$work/.owner" > "$work/.quiescent.next" &&
           mv -- "$work/.quiescent.next" "$work/.quiescent"; }; then
        mj_profile_stage_missing; return "$mj_profile_stage_missing_status"
    fi
}
mj_profile_warn_unknown() {
    recorded=$(tr '\n' ':' < "$1/.owner" 2>/dev/null) || recorded=unavailable
    echo "profile staging ownership unknown or work not quiescent; retaining $1 (owner $recorded)" >&2
}
mj_profile_owner_state() {
    pid=$(sed -n '1p' "$1/.owner" 2>/dev/null) || pid=
    birth=$(sed -n '2p' "$1/.owner" 2>/dev/null) || birth=
    case $pid in *[!0123456789]*|'') printf unknown; return ;; esac
    [ -n "$birth" ] || { printf unknown; return; }
    current=$(mj_process_birth "$pid" 2>/dev/null) || current=
    if [ -n "$current" ]; then
        if [ "$current" = "$birth" ]; then printf alive; return; fi
    else
        # ps's documented empty selection is status 1 without output/errors.
        # An unreadable birth alone does not prove absence.
        status=0
        selected=$(LC_ALL=C ps -o pid= -p "$pid" 2> "$2") || status=$?
        if [ "$status" != 1 ] || [ -n "$selected" ] || [ -s "$2" ]; then
            printf unknown; return
        fi
    fi
    # A dead shell alone does not prove its tar/cp children stopped. Only
    # that exact owner can attest that all foreground work finished.
    if cmp -s "$1/.owner" "$1/.quiescent"; then printf dead; else printf unknown; fi
}`

// queryProfileContent: match store.rs's COLLECT and COLLECT_INTERVAL: retain
// content for a day and collect at most hourly. Touch requested content
// before collecting it.
const queryProfileContent = `set -eu
umask 077
store="$HOME/$1"; shift
mkdir -p -- "$store"
chmod -- 700 "$store"
present=$(mktemp "$store/.present-XXXXXXXXXX")
trap 'rm -f -- "$present"' EXIT
while IFS= read -r key; do
    if [ -f "$store/$key" ]; then
        printf '%s\n' "$key" >> "$present"
    else
        printf '%s\n' "$key"
    fi
done
(cd "$store" && xargs sh -c '[ "$#" -eq 0 ] || touch -- "$@"' sh) < "$present"
if [ ! -f "$store/.collected" ] || [ -n "$(find "$store/.collected" -mmin +60 -print)" ]; then
    find "$store" -mindepth 1 -maxdepth 1 -type f -mmin +1440 -exec rm -f -- {} +
    # Upload and pin directories that an interrupted run left behind.
    find "$store" -mindepth 1 -maxdepth 1 -type d ! -name '.stage-*' ! -name '.retired-*' -mmin +1440 -exec rm -rf -- {} +
    touch -- "$store/.collected"
fi
# Private staging is reclaimed by ownership, never by age. The caller holds
# the store gate and passes its live registry from that same locked view.
mj_profile_restore() {
    if [ -e "$2" ] || ! mv -- "$1" "$2"; then
        echo "could not restore profile staging; retaining $1" >&2
    fi
}
for work in "$store"/.stage-* "$store"/.retired-*; do
    [ -d "$work" ] || continue
    [ "${work##*/}" != .stage-negotiated ] || continue
    name=$(cat -- "$work/.token" 2>/dev/null) || name=
    case $name in .stage-*) ;; *)
        mj_profile_warn_unknown "$work"; continue ;;
    esac
    case $name in *[!abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-]*)
        mj_profile_warn_unknown "$work"; continue ;;
    esac
    token=${name#.stage-}
    active=0
    for live in "$@"; do [ "$live" != "$token" ] || active=1; done
    [ "$active" = 0 ] || continue
    snapshot=$(cat -- "$work/.owner" 2>/dev/null) || snapshot=
    state=$(mj_profile_owner_state "$work" "$present")
    case ${work##*/} in .retired-*)
        case $state in
            dead) rm -rf -- "$work" ;;
            alive) mj_profile_restore "$work" "$store/$name" ;;
            *) mj_profile_warn_unknown "$work" ;;
        esac
        continue ;;
    esac
    if [ "$state" = alive ]; then continue; fi
    if [ "$state" != dead ] || [ "${work##*/}" != "$name" ]; then
        mj_profile_warn_unknown "$work"; continue
    fi
    # Claim and retirement contend on the original directory path. Once it is
    # retired no later phase can install an owner marker or begin using it.
    retired=$(mktemp -d "$store/.retired-XXXXXXXXXX")
    rmdir -- "$retired"
    mv -- "$work" "$retired" 2>/dev/null || continue
    after=$(cat -- "$retired/.owner" 2>/dev/null) || after=
    state=$(mj_profile_owner_state "$retired" "$present")
    if [ "$after" != "$snapshot" ] || [ "$state" = alive ]; then
        mj_profile_restore "$retired" "$work"
    elif [ "$state" = dead ]; then
        rm -rf -- "$retired"
    else
        mj_profile_warn_unknown "$retired"
    fi
done`

// stageProfileContent: the archive holds the profile under `profile/`, with
// private files and a relative symlink per shared path into `.mj-store`;
// beside it, outside the profile's names, `.mj-content/<key>` for content the
// host lacked and `.mj-keys` (every shared key, one per line). This script
// extracts it into a private work directory and points `.mj-store` there at
// the store. One dereferencing `cp -RL` then materializes the whole profile,
// so the cost does not grow with one process per file.
const stageProfileContent = `set -eu
umask 077
work="$HOME/$1"
mkdir -p -- "$work"
trap 'rm -rf -- "$work"' EXIT
printf '%s\n' "${work##*/}" > "$work/.token"
mj_profile_claim
tar -xzf - --no-same-owner --no-same-permissions -C "$work"
printf '%s\n' "${work##*/}" > "$work/.received"
mj_profile_quiescent
trap - EXIT`

const installProfileContent = `set -eu
umask 077
destination=$1
store="$HOME/$2"
work="$HOME/$3"
mj_profile_claim
mj_profile_check_marker "$work/.received"
[ -d "$work/profile" ] && [ -f "$work/.mj-keys" ] || { mj_profile_stage_missing; exit "$mj_profile_stage_missing_status"; }
rm -rf -- "$destination"
mkdir -p -- "$(dirname -- "$destination")"
chmod -- 700 "$store"
upload=
pins=
trap 'rm -rf -- "$work" ${upload:+"$upload"} ${pins:+"$pins"}' EXIT
tree="$work/profile"
content="$work/.mj-content"
if [ -d "$content" ]; then
    case $(uname -s) in Darwin) sum='shasum -a 256';; *) sum=sha256sum;; esac
    expected=$(cd "$content" && find . -type f | wc -l)
    upload="$work/.upload"
    mkdir -- "$upload"
    find "$content" -type f -exec sh -c 'cp -- "$@" "$0"' "$upload" {} +
    # Verify the copies that will be published, in one digest pass: a
    # truncated copy fails its digest and a missing one fails the count.
    # Relative names (./<hex key>) keep the store path out of the output,
    # where sha256sum would escape a backslash or newline in it.
    (cd "$upload" && find . -type f -exec $sum -- {} +) > "$work/sums"
    verified=$(awk '{ key = $0; sub(/.*\//, "", key); digest = key; sub(/\.x$/, "", digest);
        if ($1 != digest) { print "profile content digest mismatch: " key > "/dev/stderr"; bad = 1 } n++ }
        END { if (bad) exit 1; print n + 0 }' "$work/sums")
    [ "$verified" -eq "$expected" ] || { echo "verified $verified of $expected profile content files" >&2; exit 1; }
    find "$upload" -type f ! -name '*.x' -exec chmod -- 600 {} +
    find "$upload" -type f -name '*.x' -exec chmod -- 700 {} +
    # Each rename publishes one verified file atomically; rmdir proves all moved.
    find "$upload" -type f -exec sh -c 'mv -f -- "$@" "$0"' "$store" {} +
    rmdir -- "$upload"
fi
# Pin every needed file with a hard link in a private directory of the store
# (always the same filesystem), then check and copy from the pins: content
# removed from the store afterwards cannot change what this run decided.
pins="$work/.pins"
mkdir -- "$pins"
ln -s -- "$pins" "$work/.mj-store"
missing=
if [ -f "$work/.mj-keys" ]; then
    (cd "$store" && xargs sh -c '[ "$#" -eq 0 ] || ln -- "$@" "$0"' "$pins") < "$work/.mj-keys" || :
    while IFS= read -r key; do
        [ -f "$pins/$key" ] || missing="$missing$key
"
    done < "$work/.mj-keys"
fi
if [ -n "$missing" ]; then
    printf '%s' "$missing"
    exit 75
fi
# Materialization uses these private pins after releasing the store owner.
printf '%s\n' "${work##*/}" > "$work/.published"
mj_profile_quiescent
trap - EXIT`

const materializeProfileContent = `set -eu
umask 077
work="$HOME/$1"; destination=$2; pins="$work/.pins"
mj_profile_claim
mj_profile_check_marker "$work/.published"
[ -d "$work/profile" ] && [ -d "$pins" ] && [ -f "$work/.mj-keys" ] || { mj_profile_stage_missing; exit "$mj_profile_stage_missing_status"; }
while IFS= read -r key; do
    [ -f "$pins/$key" ] || { mj_profile_stage_missing; exit "$mj_profile_stage_missing_status"; }
done < "$work/.mj-keys"
trap 'rm -rf -- "$work" "$pins"' EXIT
case "$destination" in */*) mkdir -p -- "${destination%/*}";; esac
cp -RL -- "$work/profile" "$destination" || { echo "could not copy stored profile content into $destination" >&2; exit 1; }
mj_profile_quiescent`

// profileArchiveEntry is one entry of a staged profile, relative to its
// root. key is the content key of a shared regular file (its SHA-256, with
// `.x` appended when it is executable), nil for a private file or a
// directory.
type profileArchiveEntry struct {
	path      string
	directory bool
	key       *string
}

// profileArchiveEntries walks source, materializing staged links, and keys
// the regular files below sharedPaths. The root itself is the first entry,
// with an empty path.
func profileArchiveEntries(source string, sharedPaths []string) ([]profileArchiveEntry, error) {
	var entries []profileArchiveEntry
	var visit func(path string) error
	visit = func(path string) error {
		absolute := filepath.Join(source, path)
		// Like the previous tar builder, materialize staged links.
		metadata, err := os.Stat(absolute)
		if err != nil {
			return rustIOError(err)
		}
		directory := metadata.IsDir()
		var key *string
		if !directory && slices.ContainsFunc(sharedPaths, func(shared string) bool { return pathStartsWith(path, shared) }) {
			if !metadata.Mode().IsRegular() {
				return fmt.Errorf("profile entry is not a regular file: %s", path)
			}
			digest, err := core.FileSHA256(absolute)
			if err != nil {
				return err
			}
			if metadata.Mode().Perm()&0o100 != 0 {
				digest += ".x"
			}
			key = &digest
		}
		entries = append(entries, profileArchiveEntry{path: path, directory: directory, key: key})
		if directory {
			children, err := os.ReadDir(absolute)
			if err != nil {
				return rustIOError(err)
			}
			for _, child := range children {
				if err := visit(filepath.Join(path, child.Name())); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := visit(""); err != nil {
		return nil, err
	}
	return entries, nil
}

// profileContentKeys is the content keys the host reported, one per line;
// every one must be among expected.
func profileContentKeys(output []byte, expected map[string]struct{}) (map[string]struct{}, error) {
	text, err := installFromUTF8(output)
	if err != nil {
		return nil, fmt.Errorf("decode missing profile content: %w", err)
	}
	keys := map[string]struct{}{}
	for _, key := range installLines(text) {
		if _, ok := expected[key]; !ok {
			return nil, fmt.Errorf("host reported unexpected profile content key %s", core.RustDebugString(key))
		}
		keys[key] = struct{}{}
	}
	return keys, nil
}

// installFromUTF8 is Rust's `std::str::from_utf8`, failing with the text of
// Rust's Utf8Error.
func installFromUTF8(text []byte) (string, error) {
	index := 0
	for index < len(text) {
		first := text[index]
		if first < 0x80 {
			index++
			continue
		}
		width := 0
		switch {
		case first >= 0xC2 && first <= 0xDF:
			width = 2
		case first >= 0xE0 && first <= 0xEF:
			width = 3
		case first >= 0xF0 && first <= 0xF4:
			width = 4
		}
		if width == 0 {
			return "", fmt.Errorf("invalid utf-8 sequence of 1 bytes from index %d", index)
		}
		low, high := byte(0x80), byte(0xBF)
		switch first {
		case 0xE0:
			low = 0xA0
		case 0xED:
			high = 0x9F
		case 0xF0:
			low = 0x90
		case 0xF4:
			high = 0x8F
		}
		for offset := 1; offset < width; offset++ {
			if index+offset >= len(text) {
				return "", fmt.Errorf("incomplete utf-8 byte sequence from index %d", index)
			}
			next := text[index+offset]
			if offset == 1 && (next < low || next > high) || offset > 1 && (next < 0x80 || next > 0xBF) {
				return "", fmt.Errorf("invalid utf-8 sequence of %d bytes from index %d", offset, index)
			}
		}
		index += width
	}
	return string(text), nil
}

// installLines is Rust's `str::lines`: lines split on `\n`, each without a
// trailing `\r`, and no empty last line after a final newline.
func installLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// buildProfileArchive writes the legacy profile archive into a private
// temporary file, rewound to its start: the profile under `profile/`, the
// missing content under `.mj-content/`, and `.mj-keys`.
func buildProfileArchive(source string, entries []profileArchiveEntry, missing map[string]struct{}) (*os.File, error) {
	file, err := profileArchiveSpool()
	if err != nil {
		return nil, fmt.Errorf("create private profile archive: %w", rustIOError(err))
	}
	finished := false
	defer func() {
		if !finished {
			file.Close() //nolint:errcheck // already failing; the earlier error is reported
		}
	}()
	// flate2's Compression::fast is level 1.
	gzipWriter, err := gzip.NewWriterLevel(file, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	archive := tar.NewWriter(gzipWriter)
	sent := map[string]struct{}{}
	for _, entry := range entries {
		// Profile names live under `profile/`, so no profile file can
		// collide with `.mj-content` or `.mj-keys` at the archive root.
		path := profileArchiveName(entry.path)
		absolute := filepath.Join(source, entry.path)
		switch {
		case entry.directory:
			if err := appendProfileArchivePath(archive, absolute, path); err != nil {
				return nil, err
			}
		case entry.key != nil:
			key := *entry.key
			if _, needed := missing[key]; needed {
				if _, already := sent[key]; !already {
					sent[key] = struct{}{}
					if err := appendProfileArchivePath(archive, absolute, ".mj-content/"+key); err != nil {
						return nil, err
					}
				}
			}
			// Relative to the link's directory: one `..` per path component
			// reaches the work directory that holds `.mj-store`.
			depth := 0
			if entry.path != "" {
				depth = len(strings.Split(filepath.ToSlash(entry.path), "/"))
			}
			if err := archive.WriteHeader(&tar.Header{
				Typeflag: tar.TypeSymlink,
				Name:     path,
				Linkname: strings.Repeat("../", depth) + ".mj-store/" + key,
				Mode:     0o700,
				Format:   tar.FormatGNU,
			}); err != nil {
				return nil, rustIOError(err)
			}
		default:
			if err := appendProfileArchivePath(archive, absolute, path); err != nil {
				return nil, err
			}
		}
	}
	var keys []string
	for _, entry := range entries {
		if entry.key != nil {
			keys = append(keys, *entry.key)
		}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	var list strings.Builder
	for _, key := range keys {
		list.WriteString(key + "\n")
	}
	if err := archive.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     ".mj-keys",
		Size:     int64(list.Len()),
		Mode:     0o600,
		Format:   tar.FormatGNU,
	}); err != nil {
		return nil, rustIOError(err)
	}
	if _, err := io.WriteString(archive, list.String()); err != nil {
		return nil, rustIOError(err)
	}
	if err := archive.Close(); err != nil {
		return nil, rustIOError(err)
	}
	if err := gzipWriter.Close(); err != nil {
		return nil, fmt.Errorf("finish profile archive: %w", rustIOError(err))
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, rustIOError(err)
	}
	finished = true
	return file, nil
}

// profileArchiveName is where a profile entry sits in the archive: under
// `profile/`, written with `/` between components as tar names are, and
// without a trailing separator for the root.
func profileArchiveName(path string) string {
	if path == "" {
		return "profile"
	}
	return "profile/" + filepath.ToSlash(path)
}

// appendProfileArchivePath is the tar crate's `append_path_with_name` on a
// builder that follows symlinks: absolute's metadata and, for a regular
// file, its contents, under name.
func appendProfileArchivePath(archive *tar.Writer, absolute, name string) error {
	info, err := os.Stat(absolute)
	if err != nil {
		return rustIOError(err)
	}
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return rustIOError(err)
	}
	header.Name = name
	header.Format = tar.FormatGNU
	header.ModTime = info.ModTime().Truncate(time.Second)
	header.AccessTime, header.ChangeTime = time.Time{}, time.Time{}
	header.Uname, header.Gname = "", ""
	if !info.Mode().IsRegular() {
		header.Size = 0
		return rustIOError(archive.WriteHeader(header))
	}
	file, err := os.Open(absolute)
	if err != nil {
		return rustIOError(err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	if err := archive.WriteHeader(header); err != nil {
		return rustIOError(err)
	}
	if _, err := io.CopyN(archive, file, header.Size); err != nil {
		return rustIOError(err)
	}
	return nil
}

// uploadProfileArchive transfers the staged profile through the receiver
// negotiation, or through the legacy archive when the host lacks the
// receiver runtime.
func uploadProfileArchive(executor core.CommandExecutor, ssh *core.SshTarget, source string, destination string, sharedPaths []string) error {
	manifest, err := ProfileContentManifestFromStaged(source, sharedPaths)
	if err != nil {
		return err
	}
	transferred, err := manifest.TryTransfer(executor, ssh, &destination)
	if err != nil {
		return err
	}
	if transferred {
		return nil
	}
	return uploadLegacyProfileArchive(executor, ssh, source, destination, sharedPaths)
}

// uploadLegacyProfileArchive: one transfer per shared content set; unrelated
// profiles transfer together. Only querying/collecting and
// publishing/pinning share the store-wide gate. The destination is staging
// only: callers copy it into a private profile, then remove it.
func uploadLegacyProfileArchive(executor core.CommandExecutor, ssh *core.SshTarget, source string, destination string, sharedPaths []string) error {
	entries, err := profileArchiveEntries(source, sharedPaths)
	if err != nil {
		return err
	}
	keys := map[string]struct{}{}
	for _, entry := range entries {
		if entry.key != nil {
			keys[*entry.key] = struct{}{}
		}
	}
	host := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh, Workspace: ""}
	sortedKeys := make([]string, 0, len(keys))
	for key := range keys {
		sortedKeys = append(sortedKeys, key)
	}
	slices.Sort(sortedKeys)
	contentDigest := sha256.Sum256([]byte(strings.Join(sortedKeys, "\n")))
	gate := StoreGateFor(&host, profileContentStore+"/"+core.LowerHex(contentDigest[:]))
	storeGate := StoreGateFor(&host, profileContentStore)
	registryKey := StoreKey(&host, profileContentStore)
	syncing := core.ProvisionStage{Kind: core.ProvisionStageSyncing}
	queryMissing := func() (map[string]struct{}, error) {
		var input strings.Builder
		for _, key := range sortedKeys {
			input.WriteString(key + "\n")
		}
		store, err := LockGate(executor, storeGate, destination, "query and collect profile content")
		if err != nil {
			return nil, err
		}
		defer store.Release()
		args := []string{"sh", "-c", profileScript(queryProfileContent), "mj-profile-content", profileContentStore}
		args = append(args, activeProfileUploadTokens(registryKey)...)
		query := core.SSHCommand(core.SshTrafficClassControl, ssh, args).
			WithPurpose("query host profile content").
			WithWarnOnStderr().
			WithStage(syncing)
		output, err := executor.ExecuteWithStdin(&query, strings.NewReader(input.String()))
		if err != nil {
			return nil, err
		}
		output, err = core.CheckedCommandOutput(&query, output)
		if err != nil {
			return nil, err
		}
		return profileContentKeys(output.Stdout, keys)
	}
	missing, err := queryMissing()
	if err != nil {
		return err
	}
	// Cached profiles send only private bytes and need no content owner. If
	// content is missing, one uploader decides again after taking its owner:
	// the preceding uploader may already have supplied everything it needs.
	var contentOwner *GateGuard
	defer func() { contentOwner.Release() }()
	if len(missing) > 0 {
		contentOwner, err = LockGate(executor, gate, destination, "send profile content")
		if err != nil {
			return err
		}
	}
	if contentOwner != nil {
		missing, err = queryMissing()
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			contentOwner.Release()
			contentOwner = nil
		}
	}
	// attemptTransfer sends the archive once. Its staging registration and
	// spool last until it returns, as Rust's live through one loop pass.
	attemptTransfer := func() (core.CommandOutput, error) {
		file, err := buildProfileArchive(source, entries, missing)
		if err != nil {
			return core.CommandOutput{}, err
		}
		defer file.Close() //nolint:errcheck // unnamed scratch file, already read back
		info, err := file.Stat()
		if err != nil {
			return core.CommandOutput{}, rustIOError(err)
		}
		slog.Info("send profile content", "bytes_sent", info.Size(), "objects_sent", len(missing), "legacy", true, "destination", destination)
		token, err := core.NewCommandID("profile-stage")
		if err != nil {
			return core.CommandOutput{}, err
		}
		work := profileContentStore + "/.stage-" + token
		store, err := LockGate(executor, storeGate, destination, "register private profile staging")
		if err != nil {
			return core.CommandOutput{}, err
		}
		active := registerProfileUpload(registryKey, token)
		store.Release()
		defer active.drop()
		output, transferErr := func() (core.CommandOutput, error) {
			command := core.SSHCommand(core.SshTrafficClassBulk, ssh, []string{
				"sh", "-c", profileScript(stageProfileContent), "mj-profile-stage", work,
			}).WithPurpose("send profile content").WithStage(syncing).WithWritesPath(work)
			// The byte stream takes as long as the link needs; an operation
			// deadline would cut a progressing transfer off (#1571). A
			// cancellation still stops it.
			output, err := executor.ExecuteWithStdinWithoutDeadline(&command, file)
			if err != nil {
				return core.CommandOutput{}, fmt.Errorf("stream staged harness profile archive: %w", err)
			}
			if _, err := core.CheckedCommandOutput(&command, output); err != nil {
				return core.CommandOutput{}, err
			}
			// Collection cannot unlink between publication and pinning. The
			// network transfer has already finished before taking this
			// owner.
			store, err := LockGate(executor, storeGate, destination, "publish and pin profile content")
			if err != nil {
				return core.CommandOutput{}, err
			}
			publish := core.SSHCommand(core.SshTrafficClassBulk, ssh, []string{
				"sh", "-c", profileScript(installProfileContent), "mj-profile-archive", destination, profileContentStore, work,
			}).WithPurpose("publish profile content").WithStage(syncing)
			output, err = executor.Execute(&publish)
			store.Release()
			if err != nil {
				return core.CommandOutput{}, err
			}
			if output.Status != 0 {
				return output, nil
			}
			materialize := core.SSHCommand(core.SshTrafficClassBulk, ssh, []string{
				"sh", "-c", profileScript(materializeProfileContent), "mj-profile-materialize", work, destination,
			}).WithPurpose("materialize profile content").WithStage(syncing)
			return executor.Execute(&materialize)
		}()
		if transferErr != nil || output.Status != 0 {
			slog.Warn("profile preparation failed; collector will reclaim staging after verified quiescence", "work", work)
		}
		return output, transferErr
	}
	for attempt := 0; attempt < 2; attempt++ {
		output, err := attemptTransfer()
		if err != nil {
			return err
		}
		if output.Status == 0 {
			return nil
		}
		if attempt == 0 && (output.Status == profileContentMissing || output.Status == profileStageMissing) {
			if output.Status == profileStageMissing {
				// Another daemon may collect the completed prior phase. A
				// fresh query and transfer use the existing retry slot.
				missing, err = queryMissing()
				if err != nil {
					return err
				}
			} else {
				missing, err = profileContentKeys(output.Stdout, keys)
				if err != nil {
					return err
				}
				if len(missing) == 0 {
					return errors.New("host reported missing profile content without any keys")
				}
			}
			continue
		}
		return fmt.Errorf("publish profile content failed with status %d: %s%s", output.Status,
			strings.TrimSpace(lossyText(output.Stderr)), strings.TrimSpace(lossyText(output.Stdout)))
	}
	panic("both upload attempts return or report failure")
}
