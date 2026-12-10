package daemon

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// fencedPlacement is the target the session of a test that reaches its
// worker runs on. Rust has only the local bare one, which it compiles for
// Unix only.
type fencedPlacement string

const (
	// fencedOnLocalBare: a worker root on this machine. A Windows controller
	// runs no local bare sessions (core.HostRunsWorkers), so only a Unix host
	// has it.
	fencedOnLocalBare fencedPlacement = "local-bare"
	// fencedInContainer: a Docker container, which every controller runs.
	// The stand-in `docker` of installStandInContainer plays it.
	fencedInContainer fencedPlacement = "container"
)

// fencedPlacementKey names the placement a child run is on.
const fencedPlacementKey = "MJ_TEST_FENCED_PLACEMENT"

// fencedPlacements are the placements this host runs.
func fencedPlacements() []fencedPlacement {
	if core.HostRunsWorkers {
		return []fencedPlacement{fencedOnLocalBare, fencedInContainer}
	}
	return []fencedPlacement{fencedInContainer}
}

// currentFencedPlacement is the placement of this child run.
func currentFencedPlacement(t *testing.T) fencedPlacement {
	t.Helper()
	switch placement := fencedPlacement(os.Getenv(fencedPlacementKey)); placement {
	case fencedOnLocalBare, fencedInContainer:
		return placement
	default:
		t.Fatalf("%s names no placement: %q", fencedPlacementKey, placement)
		return ""
	}
}

// The stand-in container is a stand-in `docker`: this test binary, copied
// under that name to a directory first on PATH. It carries out
// `docker exec`, which is how the daemon reaches a container worker's files
// (`sh -c <script>`, `rm`), through a real POSIX shell, on a directory of the
// run's data directory that holds the container's file system. A Python stand-in
// (sessionruntime.StandInProgram) cannot play it on Windows: it starts there
// through a `.cmd` launcher, and cmd.exe ends a command line at its first
// line feed, which every control script has.
const (
	standInContainerRootKey  = "MJ_TEST_STAND_IN_CONTAINER_ROOT"
	standInContainerShellKey = "MJ_TEST_STAND_IN_CONTAINER_SHELL"
	// standInContainerFileSystem is the directory of the data directory that
	// holds the container's file system.
	standInContainerFileSystem = "stand-in-container"
)

// standInContainerMounts are the container directories the stand-in maps
// onto its file system: the worker roots (core.WorkerRoot) and the
// workspace (core.ContainerWorkspace).
var standInContainerMounts = []string{"/var/lib/hel", core.ContainerWorkspace}

func init() {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != "docker" {
		return
	}
	status, err := runStandInDocker(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "stand-in docker: %v\n", err)
	}
	os.Exit(status)
}

// runStandInDocker carries out one `docker` invocation and returns its exit
// status. It runs `exec` only and refuses any other use of the engine, so a
// test that reaches the container some other way fails naming the command.
func runStandInDocker(args []string) (int, error) {
	root, shell := os.Getenv(standInContainerRootKey), os.Getenv(standInContainerShellKey)
	if root == "" || shell == "" {
		return 125, fmt.Errorf("%s and %s must name the container's file system and shell", standInContainerRootKey, standInContainerShellKey)
	}
	if len(args) == 0 || args[0] != "exec" {
		return 125, fmt.Errorf("runs only `exec`, not %q", args)
	}
	rest := args[1:]
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		if rest[0] != "-i" {
			return 125, fmt.Errorf("does not know the exec option %q in %q", rest[0], args)
		}
		rest = rest[1:]
	}
	// rest is the container, then the command run in it, which the shell
	// finds as the container would, among the shell's own tools.
	if len(rest) < 2 {
		return 125, fmt.Errorf("names no command in %q", args)
	}
	command := []string{"-c", `exec "$@"`, "stand-in-container"}
	for _, argument := range rest[1:] {
		command = append(command, mapStandInContainerPaths(argument, filepath.ToSlash(root)))
	}
	state, err := core.RunInteractive(exec.Command(shell, command...))
	if err != nil {
		return 126, err
	}
	return state.ExitCode(), nil
}

// mapStandInContainerPaths rewrites every container path under one of
// standInContainerMounts in text, an argument or a script, to the same path
// under root, the container's file system in slash form, which the shell
// reads on every host.
func mapStandInContainerPaths(text string, root string) string {
	isPathByte := func(b byte) bool {
		return b == '/' || b == '.' || b == '-' || b == '_' ||
			('0' <= b && b <= '9') || ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z')
	}
	for _, mount := range standInContainerMounts {
		var mapped strings.Builder
		for {
			index := strings.Index(text, mount)
			if index < 0 {
				break
			}
			end := index + len(mount)
			boundary := (index == 0 || !isPathByte(text[index-1])) &&
				(end == len(text) || text[end] == '/' || !isPathByte(text[end]))
			mapped.WriteString(text[:index])
			if boundary {
				mapped.WriteString(root)
			}
			mapped.WriteString(mount)
			text = text[end:]
		}
		mapped.WriteString(text)
		text = mapped.String()
	}
	return text
}

// installStandInContainer puts the stand-in `docker` first on this
// process's PATH and returns the directory that holds the container's file
// system.
func installStandInContainer(t *testing.T) string {
	t.Helper()
	root := filepath.Join(core.CurrentDataLayout().Root(), standInContainerFileSystem)
	fencedMustNoError(t, "create the container's file system", os.MkdirAll(root, 0o777))
	t.Setenv(standInContainerRootKey, root)
	t.Setenv(standInContainerShellKey, standInContainerShell(t))
	bin := t.TempDir()
	name := "docker"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	fencedMustNoError(t, "install the stand-in docker", copyTestBinary(filepath.Join(bin, name)))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return root
}

// copyTestBinary copies this test binary to path.
func copyTestBinary(path string) error {
	program, err := os.Executable()
	if err != nil {
		return err
	}
	source, err := os.Open(program)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	destination, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(destination, source); err != nil {
		_ = destination.Close()
		return err
	}
	return destination.Close()
}

// standInContainerShell is the POSIX shell the stand-in container runs
// scripts with. On Windows that is the `sh` of Git for Windows, found from
// git rather than PATH: `git --exec-path` is
// `<git>/mingw64/libexec/git-core`, and `<git>/bin/sh.exe` starts the shell
// with Git's own tools (cat, git) on its PATH.
func standInContainerShell(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		shell, err := exec.LookPath("sh")
		fencedMustNoError(t, "find sh", err)
		return shell
	}
	output, err := core.Capture(t.Context(), exec.Command("git", "--exec-path"))
	fencedMustNoError(t, "ask git where it is installed", err)
	if !output.Status.Success() {
		t.Fatalf("git --exec-path failed: %s", output.Stderr)
	}
	execPath := filepath.FromSlash(strings.TrimSpace(string(output.Stdout)))
	shell := filepath.Join(execPath, "..", "..", "..", "bin", "sh.exe")
	if _, err := os.Stat(shell); err != nil {
		t.Fatalf("Git for Windows has no sh beside %s: %v", execPath, err)
	}
	return shell
}

// placeInStandInContainer puts session in a container of the stand-in
// engine, with the template it was created from in config, and returns its
// worker root on this machine.
func placeInStandInContainer(t *testing.T, config *core.Config, session *core.SessionRecord) string {
	t.Helper()
	fileSystem := installStandInContainer(t)
	container, err := core.ResourceName(session.ID)
	fencedMustNoError(t, "name the session's container", err)
	template := core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{
		Image:            core.DefaultSessionImage,
		PullPolicy:       core.ImagePullPolicyAuto,
		WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
	}}
	config.Targets["docker"] = template
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetTemplateID = "docker"
	session.TargetRuntime = &runtimeSettings
	session.Target = core.TargetLocatorLocalDocker{ContainerID: container}
	backend, err := targets.BackendLocator(session.Target, session, config)
	fencedMustNoError(t, "locate the session's container", err)
	root, err := core.WorkerRoot(&backend, session.ID)
	fencedMustNoError(t, "name the container's worker root", err)
	return filepath.Join(fileSystem, filepath.FromSlash(root))
}
