//go:build unix

// Port of the Unix-only tests in mj-build-cache/src/mbx.rs.

package buildcache

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Runs on macOS too, where the probe must work without `readlink -f`.
func TestNativeProbePrefersPathThenUserBinsAndCanonicalizesSymlinks(t *testing.T) {
	root := t.TempDir()
	pathBin := filepath.Join(root, "path-bin")
	home := filepath.Join(root, "home")
	localBin := filepath.Join(home, ".local/bin")
	cargoBin := filepath.Join(home, ".cargo/bin")
	realBin := filepath.Join(root, "real")
	mkdirAll(t, pathBin, localBin, cargoBin, realBin)
	install := func(path, version string) { writeExecutable(t, path, fakeMbxScript(version)) }
	realMbx := filepath.Join(realBin, "mbx-real")
	install(realMbx, "1.30.0")
	// Relative links, one of them reached through a symlinked directory.
	symlink(t, realBin, filepath.Join(root, "alias"))
	symlink(t, "mbx-real", filepath.Join(realBin, "mbx-hop"))
	symlink(t, "../alias/mbx-hop", filepath.Join(pathBin, "mbx"))
	install(filepath.Join(localBin, "mbx"), "1.31.0")
	install(filepath.Join(cargoBin, "mbx"), "1.32.0")
	readlink := lookPath(t, "readlink")
	// Hard-won: #1330: the probe needed `readlink -f`, which macOS before 12.3 lacks.
	writeExecutable(t, filepath.Join(pathBin, "readlink"),
		"#!/bin/sh\ncase $1 in -*) echo \"readlink: illegal option $1\" >&2; exit 1 ;; esac\nexec '"+readlink+"' \"$@\"\n")

	command := core.NewCommandSpec("/bin/sh", []string{"-c", NativeVersionScript}).
		WithPurpose("test native mbx path resolution")
	command.ClearEnv = true
	command.Env = map[string]string{"PATH": pathBin, "HOME": home}
	executor := core.ProcessExecutor{}

	probe := func() NativeMbx {
		t.Helper()
		result, err := executor.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if result.Status != 0 {
			t.Fatalf("status %d: %s", result.Status, result.Stderr)
		}
		native, err := parseNativeProbeOutput(result.Stdout)
		if err != nil {
			t.Fatal(err)
		}
		return native
	}
	if got, want := probe(), (NativeMbx{Program: canonical(t, realMbx), Version: "1.30.0"}); got != want {
		t.Fatalf("got %#v, want %#v", got, want)
	}

	if err := os.Remove(filepath.Join(pathBin, "mbx")); err != nil {
		t.Fatal(err)
	}
	if got := probe().Program; got != canonical(t, filepath.Join(localBin, "mbx")) {
		t.Fatal(got)
	}

	if err := os.Remove(filepath.Join(localBin, "mbx")); err != nil {
		t.Fatal(err)
	}
	if got := probe().Program; got != canonical(t, filepath.Join(cargoBin, "mbx")) {
		t.Fatal(got)
	}
}

// -- one SSH round trip per host -------------------------------------

// fakeSSHHost is an SSH host that is a directory on this machine: its `HOME`,
// its `mbx` and its `uname` are fakes, and every `ssh` command runs its
// remote line in a real shell, exactly as the remote side would.
type fakeSSHHost struct {
	home     string
	path     string
	mu       sync.Mutex
	recorded []string
}

func newFakeSSHHost(t *testing.T, config *string) *fakeSSHHost {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	bin := filepath.Join(home, ".local/bin")
	mkdirAll(t, bin)
	fake := func(directory, name, body string) {
		writeExecutable(t, filepath.Join(directory, name), "#!/bin/sh\n"+body+"\n")
	}
	fake(bin, "mbx", fmt.Sprintf(
		"case \"$1\" in --version) echo 'mbx %s' ;; cache) echo '{\"version\":1,\"store\":\"%s/actions\"}' ;; esac",
		MbxVersion, filepath.Join(root, "cache")))
	tools := filepath.Join(root, "tools")
	mkdirAll(t, tools)
	fake(tools, "uname", "echo 'Linux x86_64'")
	if config != nil {
		mkdirAll(t, filepath.Join(home, ".config/mbx"))
		if err := os.WriteFile(filepath.Join(home, ".config/mbx/config.toml"), []byte(*config), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return &fakeSSHHost{
		// Only system directories, so this machine's own mbx stays out.
		path: tools + ":/usr/bin:/bin",
		home: home,
	}
}

func (f *fakeSSHHost) purposes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.recorded)
}

func (f *fakeSSHHost) executor(t *testing.T) *funcExecutor {
	return &funcExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		f.mu.Lock()
		f.recorded = append(f.recorded, command.Purpose)
		f.mu.Unlock()
		if command.Program != "ssh" {
			t.Errorf("%+v", command)
		}
		// The last argument is the whole remote command line.
		if len(command.Args) == 0 {
			t.Fatal("ssh remote command")
		}
		remote := command.Args[len(command.Args)-1]
		shell := core.NewCommandSpec("/bin/sh", []string{"-c", remote})
		shell.ClearEnv = true
		shell.Env = map[string]string{"PATH": f.path, "HOME": f.home}
		return core.ProcessExecutor{}.Execute(&shell)
	}}
}

func TestAnSSHHostAnswersEveryDiscoveryQuestionInOneCommand(t *testing.T) {
	isolated(t)
	// Final newlines are the file's own and the container must get them.
	// Larger than a pipe buffer, so the framed output crosses one.
	config := strings.Repeat("# padding\n", 20_000) + "[gc]\nmax_total_size = \"90GB\"\n\n"
	host := newFakeSSHHost(t, &config)
	executor := host.executor(t)
	cacheHost := sshHost()

	facts, err := gatherHostFacts(cacheHost, discoveryScopeInspection, executor)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := facts.platform()
	if err != nil {
		t.Fatal(err)
	}
	if platform != HostPlatformLinux {
		t.Fatal(platform)
	}
	native, err := facts.native()
	if err != nil {
		t.Fatal(err)
	}
	if native == nil {
		t.Fatal("the host's mbx is found")
	}
	if want := (NativeMbx{Program: canonical(t, filepath.Join(host.home, ".local/bin/mbx")), Version: MbxVersion}); *native != want {
		t.Fatalf("got %#v, want %#v", *native, want)
	}
	directory, err := facts.cacheDirectory(native)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(directory) != "cache" {
		t.Fatal(directory)
	}
	text, err := facts.config()
	if err != nil {
		t.Fatal(err)
	}
	if text == nil || *text != config {
		t.Fatalf("config = %v", text)
	}
	if got := host.purposes(); !slices.Equal(got, []string{"discover the container host's build cache"}) {
		t.Fatalf("%q", got)
	}

	// A host with no configuration file reports none rather than failing.
	bare := newFakeSSHHost(t, nil)
	facts, err = gatherHostFacts(cacheHost, discoveryScopeInspection, bare.executor(t))
	if err != nil {
		t.Fatal(err)
	}
	text, err = facts.config()
	if err != nil {
		t.Fatal(err)
	}
	if text != nil {
		t.Fatal(*text)
	}
	if got := len(bare.purposes()); got != 1 {
		t.Fatal(got)
	}
}

func TestALaunchingSessionReadsTheHostsMbxAndConfigurationInOneCommand(t *testing.T) {
	config := "cache_dir = \"/elsewhere\"\n[gc]\nmax_size = \"1GB\"\n"
	host := newFakeSSHHost(t, &config)
	target := &core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshPodman,
		SSH:         &core.SshTarget{Destination: "builder@discover.test", SSHArgs: []string{}},
		ContainerID: "session-container",
	}
	targetRoot := "/mnt/fast/mbx-cache/targets"
	cache := &core.SessionBuildCache{
		Host:       "ssh:builder@discover.test",
		Directory:  "/mnt/fast/mbx-cache",
		TargetRoot: &targetRoot,
	}
	configuration, native, err := NativeMbxAndConfigForContainer(target, cache, host.executor(t))
	if err != nil {
		t.Fatal(err)
	}
	// The host's `cache_dir` is pinned to the mounted one; other settings
	// pass through.
	var document map[string]any
	if _, err := core.DecodeTOML(configuration, &document); err != nil {
		t.Fatal(err)
	}
	if got, ok := document["cache_dir"].(string); !ok || got != "/mnt/fast/mbx-cache" {
		t.Fatalf("%v", document["cache_dir"])
	}
	gc, _ := document["gc"].(map[string]any)
	if got, ok := gc["max_size"].(string); !ok || got != "1GB" {
		t.Fatalf("%v", document["gc"])
	}
	ready, ok := native.(NativeMbxLookupReady)
	if !ok {
		t.Fatalf("%#v", native)
	}
	if ready.Value.Version != MbxVersion {
		t.Fatal(ready.Value.Version)
	}
	if got := host.purposes(); !slices.Equal(got, []string{"read the container host's mbx and its configuration"}) {
		t.Fatalf("%q", got)
	}
}

func TestAHostWithoutMbxStillHandsOverItsConfigurationForALegacyContainer(t *testing.T) {
	isolated(t)
	config := "[gc]\nmax_size = \"1GB\"\n"
	host := newFakeSSHHost(t, &config)
	if err := os.Remove(filepath.Join(host.home, ".local/bin/mbx")); err != nil {
		t.Fatal(err)
	}
	target := &core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshDocker,
		SSH:         &core.SshTarget{Destination: "builder@discover.test", SSHArgs: []string{}},
		ContainerID: "session-container",
	}
	cache := &core.SessionBuildCache{
		Host:      "ssh:builder@discover.test",
		Directory: "/mnt/fast/mbx-cache",
	}
	configuration, native, err := NativeMbxAndConfigForContainer(target, cache, host.executor(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(configuration, "1GB") {
		t.Fatal(configuration)
	}
	unavailable, ok := native.(NativeMbxLookupUnavailable)
	if !ok {
		t.Fatalf("%#v", native)
	}
	if !strings.Contains(unavailable.Value, "mbx is not installed on the container host") {
		t.Fatal(unavailable.Value)
	}
	if got := len(host.purposes()); got != 1 {
		t.Fatal(got)
	}
}

func TestReadLocalStorageConfigRejectsFIFOAndSymlinkToFIFO(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "config.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "config.toml")
	symlink(t, fifo, link)
	for _, path := range []string{fifo, link} {
		if _, err := readLocalStorageConfig(path, nil); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("readLocalStorageConfig(%s) = %v, want not a regular file", path, err)
		}
	}
}

// Unix allows replacing a file while the reader holds it open.
func TestReadLocalStorageConfigReadsTheCheckedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	replacement := filepath.Join(dir, "replacement")
	const original = "cache_dir = '/original'"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replacement, []byte("cache_dir = '/replacement'"), 0o600); err != nil {
		t.Fatal(err)
	}
	checked := false
	text, err := readLocalStorageConfig(path, func(name string, opened os.FileInfo) error {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if name != path || !os.SameFile(info, opened) {
			t.Fatal("validation received the wrong configuration")
		}
		checked = true
		return os.Rename(replacement, path)
	})
	if err != nil || !checked || text == nil || *text != original {
		t.Fatalf("did not read the validated configuration (checked=%v, error=%v)", checked, err)
	}
}
