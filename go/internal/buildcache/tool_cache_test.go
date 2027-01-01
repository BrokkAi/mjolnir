// Port of the tests in mj-build-cache/src/tool_cache.rs.

package buildcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// failSecondDirectory fails creating the Nx volume, the second directory.
type failSecondDirectory struct {
	mu      sync.Mutex
	notices []string
}

func (f *failSecondDirectory) executor() *funcExecutor {
	return &funcExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			switch {
			case command.Program == "uname":
				return output(0, "Linux x86_64\n", ""), nil
			case command.Program == "sh" && command.Purpose == "probe mount source filesystem":
				return output(0, "ext4\next4\n", ""), nil
			case command.Program == "mkdir" && len(command.Args) > 0 && strings.HasSuffix(command.Args[len(command.Args)-1], "/.nx"):
				return output(1, "", "fixture Nx volume is unavailable"), nil
			case command.Program == "mkdir":
				return output(0, "", ""), nil
			}
			return core.CommandOutput{}, errors.New("unexpected preparation program " + command.Program)
		},
		notice: func(notice string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.notices = append(f.notices, notice)
		},
	}
}

// macHost is a Mac host whose commands all succeed, recording what ran.
type macHost struct {
	mu  sync.Mutex
	ran []string
}

func (m *macHost) executor() *funcExecutor {
	return &funcExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		m.mu.Lock()
		m.ran = append(m.ran, command.Program)
		m.mu.Unlock()
		var stdout string
		switch {
		case command.Program == "uname":
			stdout = "Darwin arm64\n"
		case command.Program == "sh" && command.Purpose == "probe mount source filesystem":
			// One answer per directory, after the script and its label.
			stdout = strings.Repeat("apfs\n", len(command.Args)-3)
		case command.Program == "mkdir":
		default:
			return core.CommandOutput{}, errors.New("unexpected preparation program " + command.Program)
		}
		return output(0, stdout, ""), nil
	}}
}

func configWithLocalMachine(settings core.TargetBuildCache) core.Config {
	config := core.DefaultConfig().WithLocalTargets()
	if config.Machines == nil {
		config.Machines = map[core.MachineID]core.Machine{}
	}
	config.Machines["local"] = core.MachineLocal{TargetBuildCache: &settings}
	return config
}

// Hard-won: #1330: bare sessions on a Mac got no native build caches or mbx launchers.
// It runs for each placement of the Mac this host has: this machine, which only
// a Mac is, and an SSH Mac, which every controller can reach.
func TestAMacPreparesNativeCachesForBareSessionsButNotContainers(t *testing.T) {
	t.Run("ssh", func(t *testing.T) {
		config := core.DefaultConfig().WithLocalTargets()
		for id, text := range map[string]string{
			"mac-bare":   `{"kind": "ssh-bare", "host": "mac.test", "user": "builder", "permissions": "yolo"}`,
			"mac-docker": `{"kind": "ssh-docker", "host": "mac.test", "user": "builder", "image": "fixture"}`,
		} {
			template, err := core.UnmarshalTargetTemplateJSON([]byte(text))
			if err != nil {
				t.Fatal(err)
			}
			config.Targets[id] = template
		}
		mac := func() *remoteHost {
			return &remoteHost{platform: "Darwin arm64", home: "/Users/builder", filesystems: [2]string{"apfs", "apfs"}}
		}

		bare := mac()
		var mounts []core.AdditionalMount
		placement := ToolCachePrepare(&config, "mac-bare", &mounts, bare.executor(t))
		if placement == nil {
			t.Fatalf("a bare session on a Mac prepares native caches: %q", bare.notices)
		}
		if placement.Directory != "/Users/builder/.cache/mjolnir/build" {
			t.Fatalf("directory = %s", placement.Directory)
		}
		if len(mounts) != 0 {
			t.Fatalf("a bare session mounts nothing: %v", mounts)
		}

		// Its containers run Linux in a VM that these host paths do not describe.
		container := mac()
		if ToolCachePrepare(&config, "mac-docker", &mounts, container.executor(t)) != nil {
			t.Fatal("a container on a Mac must not get native caches")
		}
		if len(mounts) != 0 {
			t.Fatalf("mounts = %v", mounts)
		}
		if got := container.purposes(); !slices.Equal(got, []string{"detect build cache host platform and home"}) {
			t.Fatalf("asked = %v", got)
		}
	})
	t.Run("local", testALocalMacPreparesNativeCachesForBareSessionsButNotContainers)
}

func testALocalMacPreparesNativeCachesForBareSessionsButNotContainers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1291: plays this machine as a Mac with a local bare session, which a Windows controller's own machine does not run")
	}
	config := configWithLocalMachine(core.TargetBuildCache{ToolsDirectory: stringPointer("/cache/native")})

	bare := &macHost{}
	var mounts []core.AdditionalMount
	placement := ToolCachePrepare(&config, "localhost", &mounts, bare.executor())
	if placement == nil {
		t.Fatal("a bare session on a Mac prepares native caches")
	}
	if placement.Directory != "/cache/native" {
		t.Fatalf("directory = %s", placement.Directory)
	}
	if len(mounts) != 0 {
		t.Fatalf("a bare session mounts nothing: %v", mounts)
	}

	// Its containers run Linux in a VM that these host paths do not describe.
	container := &macHost{}
	if ToolCachePrepare(&config, "docker", &mounts, container.executor()) != nil {
		t.Fatal("a container on a Mac must not get native caches")
	}
	if len(mounts) != 0 {
		t.Fatalf("mounts = %v", mounts)
	}
	if !slices.Equal(container.ran, []string{"uname"}) {
		t.Fatalf("ran = %v", container.ran)
	}
}

func TestFailedCachePreparationCannotPublishAPartialMountSet(t *testing.T) {
	skipLocalLinuxCacheHostOnWindows(t)
	settings := core.TargetBuildCache{ToolsDirectory: stringPointer("/cache/native")}
	config := configWithLocalMachine(settings)
	encodedSettings, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	template, err := core.UnmarshalTargetTemplateJSON([]byte(
		`{"kind": "local-podman", "image": "fixture", "build_cache": ` + string(encodedSettings) + `}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Targets["fixture"] = template
	original := []core.AdditionalMount{{Source: "/data", Destination: "/data", Access: core.MountAccessRo}}
	mounts := slices.Clone(original)
	executor := &failSecondDirectory{}
	if ToolCachePrepare(&config, "fixture", &mounts, executor.executor()) != nil {
		t.Fatal("a failed preparation publishes no placement")
	}
	if !slices.Equal(mounts, original) {
		t.Fatalf("mounts = %v", mounts)
	}
	if !slices.ContainsFunc(executor.notices, func(notice string) bool {
		return strings.Contains(notice, "fixture Nx volume is unavailable")
	}) {
		t.Fatalf("notices = %v", executor.notices)
	}
}

// remoteHost is an SSH host that answers each kind of command by its purpose
// and keeps the remote command lines it was given.
type remoteHost struct {
	// platform and home are what the host reports, by default a Linux host's.
	platform, home string
	// filesystems are those of the cache directory and of `.nx`, in that
	// order.
	filesystems [2]string
	mu          sync.Mutex
	lines       [][2]string
	notices     []string
}

func (r *remoteHost) purposes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	purposes := []string{}
	for _, line := range r.lines {
		purposes = append(purposes, line[0])
	}
	return purposes
}

func (r *remoteHost) executor(t *testing.T) *funcExecutor {
	return &funcExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Program != "ssh" {
				t.Errorf("%+v", command)
			}
			line := ""
			if len(command.Args) > 0 {
				line = command.Args[len(command.Args)-1]
			}
			r.mu.Lock()
			r.lines = append(r.lines, [2]string{command.Purpose, line})
			r.mu.Unlock()
			var stdout []byte
			switch command.Purpose {
			case "detect build cache host platform and home":
				platform, home := r.platform, r.home
				if platform == "" {
					platform, home = "Linux x86_64", "/home/builder"
				}
				stdout = targets.SSHPodmanProbeFixture([]targets.ProbeFixture{
					{Name: "platform", Status: 0, Stdout: platform, Stderr: ""},
					{Name: "home", Status: 0, Stdout: home, Stderr: ""},
				})
			case "create shared native build cache":
			case "probe mount source filesystem":
				stdout = []byte(r.filesystems[0] + "\n" + r.filesystems[1] + "\n")
			default:
				return core.CommandOutput{}, errors.New("unexpected preparation command " + command.Purpose)
			}
			return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: []byte{}}, nil
		},
		notice: func(notice string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.notices = append(r.notices, notice)
		},
	}
}

func remoteConfig(t *testing.T) core.Config {
	t.Helper()
	config := core.DefaultConfig().WithLocalTargets()
	template, err := core.UnmarshalTargetTemplateJSON([]byte(
		`{"kind": "ssh-podman", "host": "tools.test", "user": "builder", "image": "fixture"}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Targets["remote"] = template
	return config
}

func TestAnSSHHostPreparesBothNativeCachesInThreeRoundTrips(t *testing.T) {
	host := &remoteHost{filesystems: [2]string{"ext4", "xfs"}}
	var mounts []core.AdditionalMount
	config := remoteConfig(t)
	placement := ToolCachePrepare(&config, "remote", &mounts, host.executor(t))
	if placement == nil {
		t.Fatalf("no placement: %q", host.notices)
	}
	if placement.Directory != "/home/builder/.cache/mjolnir/build" {
		t.Fatal(placement.Directory)
	}
	if len(mounts) != 2 {
		t.Fatalf("%v", mounts)
	}
	if placement.NxHome != "/root/.nx" || mounts[1].Source != "/home/builder/.nx" || mounts[1].Destination != placement.NxHome {
		t.Fatalf("Nx home %q, mount %+v", placement.NxHome, mounts[1])
	}
	// Platform and home together, one `mkdir` for both directories, and one
	// filesystem probe for both, where each used to be a call of its own.
	if got := host.purposes(); !slices.Equal(got, []string{
		"detect build cache host platform and home",
		"create shared native build cache",
		"probe mount source filesystem",
	}) {
		t.Fatalf("%q", got)
	}
	for _, directory := range []string{"/home/builder/.cache/mjolnir/build", "/home/builder/.nx"} {
		if !strings.Contains(host.lines[1][1], directory) {
			t.Fatal(host.lines[1][1])
		}
		if !strings.Contains(host.lines[2][1], directory) {
			t.Fatal(host.lines[2][1])
		}
	}
}

func TestANetworkFilesystemUnderEitherDirectoryOrAnOverlappingMountRefusesBeforeAnyMount(t *testing.T) {
	// The second directory's filesystem is the one that is refused.
	host := &remoteHost{filesystems: [2]string{"ext4", "nfs"}}
	var mounts []core.AdditionalMount
	config := remoteConfig(t)
	if ToolCachePrepare(&config, "remote", &mounts, host.executor(t)) != nil {
		t.Fatal("a network filesystem is refused")
	}
	if len(mounts) != 0 {
		t.Fatalf("a refused cache leaves no mount behind: %v", mounts)
	}
	if !slices.ContainsFunc(host.notices, func(notice string) bool {
		return strings.Contains(notice, "/home/builder/.nx needs a local filesystem")
	}) {
		t.Fatalf("%q", host.notices)
	}

	// A mount over the second cache is refused before the host is changed.
	host = &remoteHost{filesystems: [2]string{"ext4", "ext4"}}
	original := []core.AdditionalMount{{Source: "/data", Destination: "/root/.nx/shared", Access: core.MountAccessRo}}
	mounts = slices.Clone(original)
	if ToolCachePrepare(&config, "remote", &mounts, host.executor(t)) != nil {
		t.Fatal("an overlapping mount is refused")
	}
	if !slices.Equal(mounts, original) {
		t.Fatalf("%v", mounts)
	}
	if got := host.purposes(); !slices.Equal(got, []string{"detect build cache host platform and home"}) {
		t.Fatalf("nothing was created on the host: %q", got)
	}
}

func TestWindowsContainerToolCachePlacement(t *testing.T) {
	ssh := core.SshConnection{Host: "win-container", Os: core.SshHostOsWindows}
	legacy, absolute := "/cache", "D:/cache"
	config := core.Config{Targets: map[string]core.TargetTemplate{
		"podman": core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{
			BuildCache: &core.TargetBuildCache{ToolsDirectory: &legacy},
		}},
		"docker": core.TargetTemplateSshDocker{SSH: ssh, ContainerTemplate: core.ContainerTemplate{
			BuildCache: &core.TargetBuildCache{ToolsDirectory: &absolute},
		}},
	}}
	for kind := range config.Targets {
		t.Run(kind, func(t *testing.T) {
			executor := newHomeHost(t, `C:\Users\Builder`, core.SshHostOsWindows)
			executor.notice = func(message string) { t.Errorf("unexpected notice: %s", message) }
			var mounts []core.AdditionalMount
			got := ToolCachePrepare(&config, kind, &mounts, executor)
			if got != nil || len(mounts) != 0 || len(executor.seen) != 0 {
				t.Fatalf("placement = %+v, mounts = %v, commands = %v", got, mounts, executor.seen)
			}
		})
	}
}

// A Windows SSH machine supplies the login home even on a POSIX controller.
// Only the worker can create the shared directories with native operations.
func TestWindowsBareToolCachePlacement(t *testing.T) {
	const home = `C:\Users\Jörg Smith`
	const source = `version = %d
[machines.win]
kind = "ssh"
host = "win-cache-%s"
os = "windows"
[machines.win.build_cache]
%s
[targets.builder]
kind = "bare"
machine = "win"
`
	for _, tc := range []struct {
		name, settings, want string
	}{
		{"default", "", home + `\.cache\mjolnir\build`},
		{"configured", `tools_directory = "D:/cache"`, `D:\cache`},
		{"spaces", `tools_directory = "D:/build cache"`, `D:\build cache`},
		{"disabled", `enabled = false
tools_directory = "/cache"`, ""},
		{"legacy", `enabled = true
tools_directory = "/cache"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(source, core.ConfigVersion, tc.name, tc.settings)
			config, err := core.ConfigLoadFromBytes("config.toml", []byte(data), true, nil)
			if err != nil {
				t.Fatal(err)
			}
			executor := newHomeHost(t, home, core.SshHostOsWindows)
			var notices []string
			executor.notice = func(message string) { notices = append(notices, message) }
			var mounts []core.AdditionalMount
			got := ToolCachePrepare(&config, "builder", &mounts, executor)
			if len(mounts) != 0 {
				t.Fatalf("unexpected mounts: %v", mounts)
			}
			if tc.name == "legacy" {
				if len(notices) != 1 || !strings.Contains(notices[0], "tools_directory") {
					t.Fatalf("expected a cache path notice, got %v", notices)
				}
			} else if len(notices) != 0 {
				t.Fatalf("unexpected notices: %v", notices)
			}
			if tc.want == "" {
				if got != nil || len(executor.seen) != 0 {
					t.Fatalf("unexpected cache: %+v, commands %v", got, executor.seen)
				}
				return
			}
			want := core.ToolCachePlacement{Host: "ssh:win-cache-" + tc.name, Directory: tc.want, NxHome: home + `\.nx`}
			if got == nil || *got != want {
				t.Fatalf("placement = %+v, want %+v", got, want)
			}
			for _, command := range executor.seen {
				if command.Purpose != homePurpose {
					t.Fatalf("unexpected command: %v", command)
				}
			}
		})
	}
}

func TestGoEnvFileFollowsGoForTheCurrentPlatform(t *testing.T) {
	type testCase struct {
		name string
		env  map[string]string
		want string
	}
	abs := t.TempDir()
	relative := filepath.Join("relative", "dir")
	// Where each platform takes its user configuration directory from.
	userConfig := func(directory string) map[string]string { return map[string]string{"HOME": directory} }
	suffix := []string{".config", "go", "env"}
	switch runtime.GOOS {
	case "windows":
		userConfig = func(directory string) map[string]string { return map[string]string{"APPDATA": directory} }
		suffix = []string{"go", "env"}
	case "darwin":
		suffix = []string{"Library", "Application Support", "go", "env"}
	}
	under := func(directory string) string { return filepath.Join(append([]string{directory}, suffix...)...) }
	withGoenv := func(env map[string]string, value string) map[string]string {
		env["GOENV"] = value
		return env
	}
	cases := []testCase{
		{"empty environment", map[string]string{}, ""},
		{"GOENV absolute", map[string]string{"GOENV": filepath.Join(abs, "env")}, filepath.Join(abs, "env")},
		{"GOENV relative is returned as is", map[string]string{"GOENV": relative}, relative},
		{"GOENV off", map[string]string{"GOENV": "off"}, ""},
		{"GOENV off beats the configuration directory", withGoenv(userConfig(abs), "off"), ""},
		{"GOENV beats the configuration directory", withGoenv(userConfig(abs), relative), relative},
		{"empty GOENV falls back", withGoenv(userConfig(abs), ""), under(abs)},
		{"absolute configuration directory", userConfig(abs), under(abs)},
		{"relative configuration directory is returned as is", userConfig(relative), under(relative)},
	}
	switch runtime.GOOS {
	case "windows":
		cases = append(cases, testCase{"HOME is not used", map[string]string{"HOME": abs}, ""})
	case "darwin":
		cases = append(cases, testCase{"XDG_CONFIG_HOME is not used", map[string]string{"HOME": abs, "XDG_CONFIG_HOME": filepath.Join(abs, "xdg")}, under(abs)})
	default:
		cases = append(cases,
			testCase{"XDG_CONFIG_HOME beats HOME", map[string]string{"HOME": relative, "XDG_CONFIG_HOME": abs}, filepath.Join(abs, "go", "env")},
			testCase{"relative XDG_CONFIG_HOME gives no file", map[string]string{"HOME": abs, "XDG_CONFIG_HOME": relative}, ""})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := GoEnvFile(tc.env); got != tc.want {
				t.Errorf("GoEnvFile(%v) = %q, want %q", tc.env, got, tc.want)
			}
		})
	}
}
