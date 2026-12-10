// Port of the tests in mj-build-cache/src/mbx.rs. The Unix-only ones are in
// mbx_unix_test.go.

package buildcache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// isolatedMbx serializes the tests that use the process-wide resolution
// cache, and starts each from an empty cache.
var isolatedMbx sync.Mutex

func isolated(t *testing.T) {
	t.Helper()
	isolatedMbx.Lock()
	t.Cleanup(isolatedMbx.Unlock)
	resolutions.Lock()
	clear(resolutions.byKey)
	resolutions.Unlock()
}

func clearResolutions() {
	resolutions.Lock()
	clear(resolutions.byKey)
	resolutions.Unlock()
}

type probeAnswer struct {
	needle string
	status int
	stdout string
}

// probeExecutor answers canned commands by a substring of their joined
// argument list.
type probeExecutor struct {
	answers []probeAnswer
	mu      sync.Mutex
	seen    []string
}

func newProbeExecutor(answers []probeAnswer) *probeExecutor {
	return &probeExecutor{answers: append(slices.Clone(answers), probeAnswer{"uname -sm", 0, "Linux x86_64\n"})}
}

func (p *probeExecutor) ran() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.seen)
}

// answerFor is the canned answer for one question, or a 127 that names it.
func (p *probeExecutor) answerFor(needle string) (int, string) {
	for _, answer := range p.answers {
		if answer.needle == needle {
			return answer.status, answer.stdout
		}
	}
	return 127, ""
}

// discovery is what the batched SSH discovery script prints, given the
// canned answers to the separate questions it replaces and the order in which
// the script asks them.
func (p *probeExecutor) discovery(script string) []byte {
	var probes []targets.ProbeFixture
	ask := func(name, needle, suffix string) (int, string) {
		status, stdout := p.answerFor(needle)
		if status == 0 {
			stdout += suffix
		}
		probes = append(probes, targets.ProbeFixture{Name: name, Status: status, Stdout: stdout})
		return status, stdout
	}
	if strings.Contains(script, "uname -sm") {
		_, platform := ask("platform", "uname -sm", "")
		if !strings.HasPrefix(platform, "Linux") {
			if strings.HasPrefix(platform, "Darwin") {
				ask("native", `$resolved" --version`, "")
			}
			return targets.SSHPodmanProbeFixture(probes)
		}
	}
	native, _ := ask("native", `$resolved" --version`, "")
	if native == 0 && strings.Contains(script, "cache_dir") {
		ask("cache_dir", "mbx cache dir --json", "")
	}
	if status, _ := ask("config_dir", "XDG_CONFIG_HOME", ""); status == 0 {
		ask("config", `[ -f "$1" ]`, "x")
	}
	return targets.SSHPodmanProbeFixture(probes)
}

func (p *probeExecutor) answer(command *core.CommandSpec) (core.CommandOutput, error) {
	line := command.Program + " " + strings.Join(command.Args, " ")
	p.mu.Lock()
	p.seen = append(p.seen, line)
	p.mu.Unlock()
	// Undo the quoting added by RemoteCommandLine for fixture matching.
	searchable := line
	if command.Program == "ssh" {
		searchable = strings.ReplaceAll(strings.ReplaceAll(line, `'\''`, "'"), "' '", " ")
	}
	if strings.Contains(searchable, "hel-mbx-discover") {
		return core.CommandOutput{Status: 0, Stdout: p.discovery(searchable), Stderr: []byte{}}, nil
	}
	if strings.Contains(searchable, "hel-mbx-profile") {
		return output(0, "preview\n~/.profile\nposix\n/home/jonathan/.local/share/mbx/bin", ""), nil
	}
	for _, answer := range p.answers {
		if strings.Contains(searchable, answer.needle) {
			return output(answer.status, answer.stdout, ""), nil
		}
	}
	return output(127, "", "no canned answer for "+line), nil
}

func (p *probeExecutor) executor() *funcExecutor {
	return &funcExecutor{execute: p.answer}
}

func mbxContainer(buildCache *core.TargetBuildCache) *core.TargetsContainerTemplate {
	return &core.TargetsContainerTemplate{
		Image:      "example/image:latest",
		PullPolicy: core.ImagePullPolicyMissing,
		BuildCache: buildCache,
	}
}

func podman(buildCache *core.TargetBuildCache) *core.TargetsTargetTemplate {
	return &core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalPodman, Container: mbxContainer(buildCache)}
}

func docker(buildCache *core.TargetBuildCache) *core.TargetsTargetTemplate {
	return &core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalDocker, Container: mbxContainer(buildCache)}
}

// configuredLocalMachine is the settings draft's view of this machine with
// blank build cache fields.
func configuredLocalMachine(t *testing.T) core.Machine {
	t.Helper()
	machine, err := core.UnmarshalMachineJSON([]byte(`{"kind": "local"}`))
	if err != nil {
		t.Fatal(err)
	}
	return machine
}

// currentNativeMbx is a native mbx's `--version` answer at the release
// containers run.
func currentNativeMbx() string {
	return "/usr/local/bin/mbx\nmbx " + MbxVersion
}

func nativeHost() []probeAnswer {
	return []probeAnswer{
		{`$resolved" --version`, 0, "/usr/local/bin/mbx\nmbx 1.22.0"},
		{"hel-mbx-home", 0, "/home/dev"},
		{"mbx cache dir --json", 0, `{"version":1,"store":"/mnt/fast/mbx-cache/actions"}`},
		{"XDG_CONFIG_HOME", 0, "/home/dev/.config/mbx"},
		{`[ -f "$1" ]`, 3, ""},
		{"while [ ! -d", 0, "/mnt/fast/mbx-cache"},
		{"mj-reflink", 0, ""},
		{"mkdir -p", 0, ""},
		{"stat -f -c %T", 0, "xfs"},
		{"source=$1 destination=$2 expected=$3", 0, "synced\n"},
	}
}

func absentHost() []probeAnswer {
	return []probeAnswer{{`$resolved" --version`, 1, ""}}
}

// withAnswer replaces the answer for needle, keeping the others in order.
func withAnswer(answers []probeAnswer, needle string, status int, stdout string) []probeAnswer {
	answers = slices.DeleteFunc(slices.Clone(answers), func(answer probeAnswer) bool { return answer.needle == needle })
	return append(answers, probeAnswer{needle, status, stdout})
}

func optionalOffReason(reason core.BuildCacheOff) string {
	if reason == nil {
		return "<none>"
	}
	return fmt.Sprintf("%#v", reason)
}

// Hard-won: #1330: a Mac's working native mbx was reported as missing.
func TestDarwinHostsReportNativeMbxWithoutSharingItWithContainers(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	for _, remote := range []bool{false, true} {
		for _, enabled := range []*bool{nil, boolPointer(true)} {
			for _, native := range []*string{stringPointer("1.16.0"), nil} {
				// Each case asks its own host afresh.
				clearResolutions()
				settings := core.TargetBuildCache{Enabled: enabled}
				var machine core.Machine
				var target *core.TargetsTargetTemplate
				if remote {
					encoded, err := core.TargetBuildCache.MarshalJSON(settings)
					if err != nil {
						t.Fatal(err)
					}
					machine, err = core.UnmarshalMachineJSON([]byte(
						`{"kind": "ssh", "host": "mac.test", "user": "builder", "build_cache": ` + string(encoded) + `}`))
					if err != nil {
						t.Fatal(err)
					}
					copied := settings
					target = &core.TargetsTargetTemplate{
						Kind:      core.TargetsTargetTemplateSshPodman,
						SSH:       &core.SshTarget{Destination: "builder@mac.test", SSHArgs: []string{}},
						Container: mbxContainer(&copied),
					}
				} else {
					copied := settings
					machine = core.MachineLocal{TargetBuildCache: &copied}
					targetSettings := settings
					target = podman(&targetSettings)
				}
				probe := ""
				status := 1
				if native != nil {
					probe = "/Users/builder/.local/bin/mbx\nmbx " + *native
					status = 0
				}
				probes := newProbeExecutor([]probeAnswer{
					{"uname -sm", 0, "Darwin arm64\n"},
					{`$resolved" --version`, status, probe},
				})
				executor := probes.executor()
				preview, err := PreviewBuildCache(machine, executor)
				if err != nil || preview == nil {
					t.Fatalf("preview = %v, %v", preview, err)
				}
				// The Mac's own mbx is reported, even one too old to share.
				if optionalText(preview.NativeMbx) != optionalText(native) {
					t.Fatalf("native = %s", optionalText(preview.NativeMbx))
				}
				off, ok := preview.OffReason.(core.BuildCacheOffUnsupportedPlatform)
				if !ok {
					t.Fatalf("%s", optionalOffReason(preview.OffReason))
				}
				reason := off.Value
				if native != nil {
					if !strings.Contains(reason, "mbx "+*native+" runs natively on this Mac at /Users/builder/.local/bin/mbx") ||
						!strings.Contains(reason, "when it is on their login PATH") {
						t.Fatal(reason)
					}
				} else if !strings.Contains(reason, "not installed on this Mac") {
					t.Fatal(reason)
				}
				if !strings.Contains(reason, "Linux in a virtual machine") {
					t.Fatal(reason)
				}
				// The pinned Linux release cannot install or upgrade it.
				if _, ok := InstallKind(preview); ok {
					t.Fatal("a Mac must not offer the Linux mbx release")
				}
				if preview.Directory != nil {
					t.Fatalf("directory = %s", *preview.Directory)
				}
				// An installed native mbx must not enter a container.
				if Resolve(target, executor) != nil {
					t.Fatal("a Mac's native mbx entered a container")
				}
				// Only the platform and the native mbx are asked about: no
				// GNU-only probes and no writes.
				commands := probes.ran()
				if !slices.ContainsFunc(commands, func(command string) bool { return strings.Contains(command, "-sm") }) ||
					!all(commands, func(command string) bool {
						return strings.Contains(command, "uname") && strings.Contains(command, "-sm") ||
							strings.Contains(command, "--version")
					}) {
					t.Fatalf("%q", commands)
				}
				if !all(commands, func(command string) bool {
					return !remote || strings.HasPrefix(command, "ssh ") && strings.Contains(command, "mac.test")
				}) {
					t.Fatalf("%q", commands)
				}
			}
		}
	}
}

func all[T any](values []T, predicate func(T) bool) bool {
	for _, value := range values {
		if !predicate(value) {
			return false
		}
	}
	return true
}

func TestLinuxSshCacheRemainsAvailableOnAnyControllerPlatform(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor(nativeHost())
	target := &core.TargetsTargetTemplate{
		Kind:      core.TargetsTargetTemplateSshDocker,
		SSH:       &core.SshTarget{Destination: "builder@linux.test", SSHArgs: []string{}},
		Container: mbxContainer(nil),
	}
	cache := Resolve(target, probes.executor())
	if cache == nil {
		t.Fatal("a Linux SSH host shares its cache")
	}
	if cache.Directory != "/mnt/fast/mbx-cache" {
		t.Fatalf("directory = %s", cache.Directory)
	}
	if !all(probes.ran(), func(command string) bool {
		return strings.HasPrefix(command, "ssh ") && strings.Contains(command, "builder@linux.test")
	}) {
		t.Fatalf("%q", probes.ran())
	}
}

func TestFailedPlatformProbeDoesNotAttemptCacheOperations(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	probes := newProbeExecutor([]probeAnswer{{"uname -sm", 1, ""}})
	if _, err := inspectHost(CacheHost{}, &core.TargetBuildCache{}, probes.executor()); err == nil {
		t.Fatal("a failed platform probe is an error")
	}
	if !slices.Equal(probes.ran(), []string{"uname -sm"}) {
		t.Fatalf("%q", probes.ran())
	}
}

func TestInstalledWorkerReadsCacheConfigurationFromItsRecordedHost(t *testing.T) {
	probes := newProbeExecutor([]probeAnswer{
		{"XDG_CONFIG_HOME", 0, "/home/builder/.config/mbx"},
		{"$HOME", 0, "/home/builder"},
		{`[ -f "$1" ]`, 0, "[gc]\nmax_total_size = '50GB'\n"},
	})
	target := &core.TargetsTargetLocator{
		Kind:        core.TargetsTargetLocatorSshPodman,
		SSH:         &core.SshTarget{Destination: "builder@recorded-cache.test", SSHArgs: []string{}},
		ContainerID: "saved-container",
	}
	host, ok := HostForLocator(target)
	if !ok {
		t.Fatal("an SSH Podman container has a host")
	}
	config, err := hostConfigFile(host, probes.executor())
	if err != nil || config == nil {
		t.Fatalf("config = %s, %v", optionalText(config), err)
	}
	if !strings.Contains(*config, "50GB") {
		t.Fatal(*config)
	}
	if !slices.ContainsFunc(probes.ran(), func(command string) bool {
		return strings.Contains(command, "/home/builder/.config/mbx/config.toml")
	}) {
		t.Fatalf("%q", probes.ran())
	}
	if !all(probes.ran(), func(command string) bool { return strings.Contains(command, "builder@recorded-cache.test") }) {
		t.Fatalf("%q", probes.ran())
	}
}

func TestANativeMbxSuppliesTheCacheDirectoryAndItsOwnLimits(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor([]probeAnswer{
		{`$resolved" --version`, 0, currentNativeMbx()},
		{"mbx cache dir --json", 0, `{"version":1,"store":"/mnt/fast/mbx-cache/actions"}`},
		{`printf '%s' "$HOME"`, 0, "/home/dev"},
		{`[ -f "$1" ]`, 0, "cache_dir = \"/mnt/fast/mbx-cache\"\n[gc]\nmax_size = \"500GiB\"\n"},
		{"while [ ! -d", 0, "/mnt/fast/mbx-cache"},
		{"mj-reflink", 0, ""},
		{"mkdir -p", 0, ""},
		{"stat -f -c %T", 0, "xfs"},
	})
	resolved := Resolve(podman(nil), probes.executor())
	if resolved == nil {
		t.Fatal("the native cache resolves")
	}
	if resolved.Directory != "/mnt/fast/mbx-cache" {
		t.Fatalf("directory = %s", resolved.Directory)
	}
	// Recorded even though it lies in the cache directory, so the session
	// keeps it if the host's configuration changes.
	if resolved.TargetRoot != "/mnt/fast/mbx-cache/targets" {
		t.Fatalf("target root = %s", resolved.TargetRoot)
	}
	if slices.ContainsFunc(probes.ran(), func(line string) bool { return strings.Contains(line, "apply machine") }) {
		t.Fatal("a host configuration is never rewritten")
	}
}

// Hard-won: 24f3d72c: settings refresh left sessions using a stale failed host inspection
func TestLookingAtTheSettingsPageLetsTheNextSessionSeeARepairedHost(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	brokenAnswers := nativeHost()
	for index := range brokenAnswers {
		if brokenAnswers[index].needle == "mj-reflink" {
			brokenAnswers[index].status = 1
		}
	}
	broken := newProbeExecutor(brokenAnswers)
	if Resolve(podman(nil), broken.executor()) != nil {
		t.Fatal("a volume that cannot clone runs without the cache")
	}

	// The host is repaired, and the user opens the machine's build cache
	// page to check.
	repaired := newProbeExecutor(nativeHost())
	preview, err := PreviewBuildCache(configuredLocalMachine(t), repaired.executor())
	if err != nil {
		t.Fatalf("the host answers: %v", err)
	}
	if preview == nil {
		t.Fatal("a local machine can hold a cache")
	}
	if preview.OffReason != nil {
		t.Fatal(optionalOffReason(preview.OffReason))
	}

	if Resolve(podman(nil), repaired.executor()) == nil {
		t.Fatal("the next session asks the repaired host again instead of reusing the old verdict")
	}
}

func TestATargetRootThatCannotBeClonedIntoStillGetsTheCache(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor([]probeAnswer{
		{`$resolved" --version`, 0, currentNativeMbx()},
		{"mbx cache dir --json", 0, `{"version":1,"store":"/mnt/fast/mbx-cache/actions"}`},
		{`printf '%s' "$HOME"`, 0, "/home/dev"},
		{`[ -f "$1" ]`, 0, "[target]\nroot = \"/mnt/slow/mbx-targets\"\n"},
		{"while [ ! -d", 0, "/mnt/fast/mbx-cache"},
		// Cloning from the store into the relocated root fails; cloning
		// within the store still works.
		{"src=$1", 1, ""},
		{"mj-reflink", 0, ""},
		{"mkdir -p", 0, ""},
		{"stat -f -c %T", 0, "xfs"},
	})
	resolved := Resolve(podman(nil), probes.executor())
	if resolved == nil {
		t.Fatal("a target root that copies instead of cloning is slower, not unusable")
	}
	if resolved.TargetRoot != "/mnt/slow/mbx-targets" {
		t.Fatalf("target root = %s", resolved.TargetRoot)
	}
	if !slices.ContainsFunc(probes.ran(), func(line string) bool { return strings.Contains(line, "src=$1") }) {
		t.Fatalf("the store and the target root are probed as a pair: %q", probes.ran())
	}
}

func TestTheEffectiveTargetRootIsNormalizedSoDotDotCannotHideAnOutsideRoot(t *testing.T) {
	effective := func(config string) string { return EffectiveTargetRoot(config, "/cache") }
	for _, row := range [][2]string{
		{"", "/cache/targets"},
		{"[target]\nroot = \"views\"\n", "/cache/views"},
		{"[target]\nroot = \"/cache/./targets\"\n", "/cache/targets"},
	} {
		if got := effective(row[0]); got != row[1] {
			t.Errorf("EffectiveTargetRoot(%q) = %q, want %q", row[0], got, row[1])
		}
	}
	escaping := effective("[target]\nroot = \"../outside\"\n")
	if escaping != "/outside" {
		t.Fatal(escaping)
	}
	if core.IsWithin(escaping, "/cache") {
		t.Fatal("/outside is not within /cache")
	}
}

func TestATargetRootInsideTheCacheIsRecordedWithoutASecondMount(t *testing.T) {
	isolated(t)
	probes := newProbeExecutor(nativeHost())
	var mounts []core.AdditionalMount
	// A Windows controller can share a Linux SSH host's cache, but not its
	// own local host cache with a Linux container.
	target := &core.TargetsTargetTemplate{
		Kind:      core.TargetsTargetTemplateSshPodman,
		SSH:       &core.SshTarget{Destination: "builder@linux.test", SSHArgs: []string{}},
		Container: mbxContainer(nil),
	}
	session := mbxSession(stringPointer("/workspace/session-1"))
	buildCache := MbxPrepare(target, &session, &mounts, probes.executor())
	if buildCache == nil {
		t.Fatal("a container session uses the build cache")
	}
	if optionalText(buildCache.TargetRoot) != "/mnt/fast/mbx-cache/targets" {
		t.Fatal(optionalText(buildCache.TargetRoot))
	}
	if root, ok := buildCache.MountedTargetRoot(); ok {
		t.Fatal(root)
	}
	var destinations []string
	for _, mount := range mounts {
		destinations = append(destinations, mount.Destination)
	}
	if !slices.Equal(destinations, []string{"/mnt/fast/mbx-cache"}) {
		t.Fatalf("%q", destinations)
	}
}

func TestLocalStoragePathsFollowMbxCacheAndTargetRootResolution(t *testing.T) {
	// These are paths on this machine, so a relative target root is joined
	// to the cache directory with this machine's separator.
	defaultCache := "/home/dev/.cache/mbx"
	check := func(got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	resolve := func(a, b, c, d *string) []string {
		paths, err := resolveLocalStoragePaths(a, b, c, d)
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}

	check(resolve(nil, nil,
		stringPointer("cache_dir = \"/mnt/optane/mbx-cache\"\n[target]\nroot = \"/mnt/optane/mbx-targets\"\n"),
		&defaultCache),
		"/mnt/optane/mbx-cache", "/mnt/optane/mbx-targets")
	check(resolve(nil, nil,
		stringPointer("cache_dir = \"/mnt/optane/mbx-cache\"\n[target]\nroot = \"views\"\n"),
		&defaultCache),
		"/mnt/optane/mbx-cache", pathJoin("/mnt/optane/mbx-cache", "views"))
	check(resolve(nil, nil, nil, &defaultCache),
		defaultCache, pathJoin(defaultCache, "targets"))
	check(resolve(stringPointer("/env/cache"), stringPointer("views"),
		stringPointer("cache_dir = \"/file/cache\"\n[target]\nroot = \"file-views\"\n"),
		&defaultCache),
		"/env/cache", pathJoin("/env/cache", "views"))
}

func TestLocalStoragePathsForEnvUsesProvidedEnvironmentAndRespectsIncludeDefault(t *testing.T) {
	skipOnWindows(t, "LocalStoragePathsForEnv is Unix-only")
	root := t.TempDir()
	home := filepath.Join(root, "home")
	var configBase, cacheBase string
	if runtime.GOOS == "darwin" {
		configBase = filepath.Join(home, "Library", "Application Support")
		cacheBase = filepath.Join(home, "Library", "Caches")
	} else {
		configBase = filepath.Join(home, ".config")
		cacheBase = filepath.Join(home, ".cache")
	}
	env := map[string]string{"HOME": home}
	if runtime.GOOS != "darwin" {
		env["XDG_CONFIG_HOME"] = "relative/config"
		env["XDG_CACHE_HOME"] = "relative/cache"
	}
	t.Setenv("MBX_CACHE_DIR", "/process/cache/ignored")
	t.Setenv("MBX_TARGET_ROOT", "/process/targets/ignored")

	got, err := LocalStoragePathsForEnv(env, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("unconfigured env without includeDefault = %q, want empty", got)
	}

	got, err = LocalStoragePathsForEnv(env, true)
	if err != nil {
		t.Fatal(err)
	}
	wantDefault := []string{filepath.Join(cacheBase, "mbx"), filepath.Join(cacheBase, "mbx", "targets")}
	if !slices.Equal(got, wantDefault) {
		t.Fatalf("default env = %q, want %q", got, wantDefault)
	}

	configPath := filepath.Join(configBase, "mbx", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("cache_dir = \"/opt/mbx-cache\"\n[target]\nroot = \"views\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = LocalStoragePathsForEnv(env, false)
	if err != nil {
		t.Fatal(err)
	}
	wantConfig := []string{"/opt/mbx-cache", "/opt/mbx-cache/views"}
	if !slices.Equal(got, wantConfig) {
		t.Fatalf("configured env = %q, want %q", got, wantConfig)
	}

	env["MBX_CACHE_DIR"] = "/override/cache"
	env["MBX_TARGET_ROOT"] = "/override/targets"
	got, err = LocalStoragePathsForEnv(env, false)
	if err != nil {
		t.Fatal(err)
	}
	wantOverride := []string{"/override/cache", "/override/targets"}
	if !slices.Equal(got, wantOverride) {
		t.Fatalf("override env = %q, want %q", got, wantOverride)
	}
}

// Hard-won: ecab42fb: non-login SSH PATH hid cargo-installed mbx and selected the wrong cache store
func TestACargoInstalledMbxOffThePathIsQueriedWhereItWasFound(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	found := "/home/dev/.cargo/bin/mbx\nmbx " + MbxVersion
	answers := slices.DeleteFunc(nativeHost(), func(answer probeAnswer) bool { return answer.needle == `$resolved" --version` })
	answers = append(answers,
		probeAnswer{`$resolved" --version`, 0, found},
		probeAnswer{"/home/dev/.cargo/bin/mbx cache dir --json", 0, `{"version":1,"store":"/mnt/fast/mbx-cache/actions"}`})
	probes := newProbeExecutor(answers)
	resolved := Resolve(podman(nil), probes.executor())
	if resolved == nil {
		t.Fatal("the cache resolves")
	}
	if resolved.Directory != "/mnt/fast/mbx-cache" {
		t.Fatalf("directory = %s", resolved.Directory)
	}
	// Container staging copies the executable the host probe found.
	backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: "saved-container"}
	lookup, err := NativeMbxForContainer(backend, probes.executor())
	if err != nil {
		t.Fatal(err)
	}
	ready, ok := lookup.(NativeMbxLookupReady)
	if !ok {
		t.Fatalf("the host mbx is compatible: %#v", lookup)
	}
	if ready.Value.Program != "/home/dev/.cargo/bin/mbx" {
		t.Fatalf("program = %s", ready.Value.Program)
	}
	if ready.Value.Version != MbxVersion {
		t.Fatalf("version = %s", ready.Value.Version)
	}
}

func TestAnUnrecognizedNativeMbxMustNotShareTheStore(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor([]probeAnswer{
		{`$resolved" --version`, 0, "/home/jonathan/.local/bin/mbx\nmbx unknown"},
		{"hel-mbx-home", 0, "/home/jonathan"},
	})
	if Resolve(podman(nil), probes.executor()) != nil {
		t.Fatal("an unrecognized mbx must not share the store")
	}
	preview, err := PreviewBuildCache(configuredLocalMachine(t), probes.executor())
	if err != nil || preview == nil {
		t.Fatalf("preview = %v, %v", preview, err)
	}
	off, ok := preview.OffReason.(core.BuildCacheOffUnavailable)
	if !ok || !strings.Contains(off.Value, "unrecognized mbx version") || !strings.Contains(off.Value, "Settings › Setup › Machines") {
		t.Fatal(optionalOffReason(preview.OffReason))
	}
}

func TestAHostWithoutMbxHasNoSharedCacheAndPreviewShowsSetupGuidance(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor(append(absentHost(), probeAnswer{"hel-mbx-home", 0, "/home/jonathan"}))
	if Resolve(podman(nil), probes.executor()) != nil {
		t.Fatal("a host without mbx has no shared cache")
	}
	preview, err := PreviewBuildCache(configuredLocalMachine(t), probes.executor())
	if err != nil || preview == nil {
		t.Fatalf("preview = %v, %v", preview, err)
	}
	if preview.NativeMbx != nil {
		t.Fatal(*preview.NativeMbx)
	}
	if preview.Directory != nil {
		t.Fatal(*preview.Directory)
	}
	off, ok := preview.OffReason.(core.BuildCacheOffUnavailable)
	if !ok || !strings.Contains(off.Value, "Settings › Setup › Machines") {
		t.Fatal(optionalOffReason(preview.OffReason))
	}
	// The shared profile script contains a mkdir branch, but preview must
	// not invoke a separate host mkdir command for the cache directory.
	if slices.ContainsFunc(probes.ran(), func(line string) bool { return strings.HasPrefix(line, "mkdir ") }) {
		t.Fatalf("%q", probes.ran())
	}
}

func TestANativeInstallationOwnsTheBudgetDespiteSavedMjOverrides(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	answers := []probeAnswer{
		{`$resolved" --version`, 0, currentNativeMbx()},
		{"mbx cache dir --json", 0, `{"store":"/native/cache/actions"}`},
		{`[ -f "$1" ]`, 0, "[gc]\nmax_total_size = '400GiB'\n[target]\nmax_size = 'none'\n"},
	}
	probes := newProbeExecutor(append(answers, nativeHost()...))
	settings := core.TargetBuildCache{Directory: stringPointer("/ignored"), MaxTotalSize: stringPointer("1GB")}
	inspected, err := inspectHost(CacheHost{}, &settings, probes.executor())
	if err != nil {
		t.Fatal(err)
	}
	if !inspected.preview.UserManaged {
		t.Fatal("a native installation is user managed")
	}
	if optionalText(inspected.preview.Directory) != "/native/cache" {
		t.Fatalf("directory = %s", optionalText(inspected.preview.Directory))
	}
	limit, ok := inspected.preview.MaxTotalSize.(core.BuildCacheLimitHostConfiguration)
	if !ok || optionalText(limit.Value) != "400GiB" {
		t.Fatalf("limit = %#v", inspected.preview.MaxTotalSize)
	}
	if slices.ContainsFunc(probes.ran(), func(command string) bool { return strings.Contains(command, ".mj-apply.lock") }) {
		t.Fatalf("%q", probes.ran())
	}
}

// Turning the cache on cannot override the host: without reflinks a restore
// would copy every byte, so sessions still run without it.
func TestAnEnabledSettingDoesNotSurviveAVolumeWithoutReflinks(t *testing.T) {
	isolated(t)
	probes := newProbeExecutor(withAnswer(nativeHost(), "mj-reflink", 1, ""))
	if Resolve(podman(&core.TargetBuildCache{Enabled: boolPointer(true)}), probes.executor()) != nil {
		t.Fatal("an enabled setting survived a volume without reflinks")
	}
	// An unset target preference is overridden by the same host capability.
	if Resolve(podman(nil), probes.executor()) != nil {
		t.Fatal("an unset preference survived a volume without reflinks")
	}
}

func TestANetworkFilesystemRunsWithoutTheCache(t *testing.T) {
	isolated(t)
	probes := newProbeExecutor(withAnswer(nativeHost(), "stat -f -c %T", 0, "nfs4"))
	if Resolve(podman(nil), probes.executor()) != nil {
		t.Fatal("a network filesystem must not hold the cache")
	}
}

func TestLocalPodmanAndLocalDockerInspectOneMachineOnce(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor(nativeHost())
	first := Resolve(podman(nil), probes.executor())
	if first == nil {
		t.Fatal("podman resolves")
	}
	ran := len(probes.ran())
	if ran == 0 {
		t.Fatal("the first resolve inspects the host")
	}
	second := Resolve(docker(nil), probes.executor())
	if second == nil || !resolvedEqual(*first, *second) {
		t.Fatal("both engines on this machine share one cache")
	}
	// The inspection is memoized; creating the directory is not, because a
	// remembered inspection says what the host looked like, not that the
	// directory still exists.
	added := probes.ran()[ran:]
	if len(added) != 1 {
		t.Fatalf("the second runtime is answered from the machine's recorded inspection: %q", added)
	}
	if !strings.Contains(added[0], "mkdir -p") {
		t.Fatalf("the one repeated command creates the directory: %q", added)
	}
}

// resolvedEqual is ResolvedBuildCache's derived PartialEq.
func resolvedEqual(left, right ResolvedBuildCache) bool {
	return left.Directory == right.Directory && left.TargetRoot == right.TargetRoot
}

func TestThePreviewReportsWhatTheCacheHasAlreadyDone(t *testing.T) {
	isolated(t)
	// Ahead of the configuration read, which tests the same `[ -f ]`.
	answers := []probeAnswer{{
		"/mnt/fast/mbx-cache/actions/savings/v1/tally.json", 0,
		`{"version":1,"since_secs":1789824719,"builds":155,"cached_compilations":12050,"avoided_compiler_ns":6004997818721,"reflinked_bytes":47612059386}`,
	}}
	answers = append(answers, probeAnswer{"hel-home", 0, "/home/builder"})
	answers = append(answers, probeAnswer{"hel-mbx-home", 0, "/home/builder"})
	answers = append(answers, probeAnswer{"$resolved\" --version", 0, "/home/builder/.local/bin/mbx\nmbx 1.22.0"})
	probes := newProbeExecutor(append(answers, nativeHost()...))
	machine, err := core.UnmarshalMachineJSON([]byte(`{"kind": "ssh", "host": "linux.test", "user": "builder"}`))
	if err != nil {
		t.Fatal(err)
	}
	preview, err := PreviewBuildCache(machine, probes.executor())
	if err != nil {
		t.Fatalf("the host answers: %v", err)
	}
	if preview == nil {
		t.Fatal("an SSH machine can hold a cache")
	}
	if preview.MbxProfileFile == nil || *preview.MbxProfileFile != "~/.profile" {
		t.Fatalf("profile file %v", preview.MbxProfileFile)
	}
	if !slices.ContainsFunc(probes.ran(), func(command string) bool { return strings.Contains(command, "/home/builder/.local/bin") }) {
		t.Fatalf("%q", probes.ran())
	}
	want := core.BuildCacheStats{
		Builds:             155,
		CachedCompilations: 12050,
		AvoidedCompilerNs:  6_004_997_818_721,
		ReflinkedBytes:     47_612_059_386,
	}
	if preview.Stats == nil || *preview.Stats != want {
		t.Fatalf("stats = %#v", preview.Stats)
	}
}

func TestACacheNothingHasUsedYetReportsNoTotals(t *testing.T) {
	isolated(t)
	// nativeHost answers every `[ -f ]` with 3: no configuration file and no
	// tally beside the store.
	probes := newProbeExecutor(nativeHost())
	preview, err := PreviewBuildCache(configuredLocalMachine(t), probes.executor())
	if err != nil {
		t.Fatalf("the host answers: %v", err)
	}
	if preview == nil {
		t.Fatal("a local machine can hold a cache")
	}
	if preview.Stats != nil {
		t.Fatalf("stats = %#v", *preview.Stats)
	}
}

func mbxSession(containerWorkspace *string) core.SessionRecord {
	record := store.CheckpointTestSession("session-1")
	record.ContainerWorkspace = containerWorkspace
	return record
}

func TestAContainerSessionMountsTheNativeCacheAndWritesNothingIntoIt(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor(nativeHost())
	var mounts []core.AdditionalMount
	session := mbxSession(stringPointer("/workspace/session-1"))
	buildCache := MbxPrepare(podman(nil), &session, &mounts, probes.executor())
	if buildCache == nil {
		t.Fatal("a container session uses the build cache")
	}
	if buildCache.Directory != "/mnt/fast/mbx-cache" {
		t.Fatalf("directory = %s", buildCache.Directory)
	}
	// The executable and policy are staged per session at launch; nothing is
	// published into the shared cache directory.
	if !all(probes.ran(), func(command string) bool {
		return !strings.Contains(command, ".mjolnir") && !strings.Contains(command, "cp -- ")
	}) {
		t.Fatalf("%q", probes.ran())
	}
	want := []core.AdditionalMount{{Source: "/mnt/fast/mbx-cache", Destination: "/mnt/fast/mbx-cache", Access: core.MountAccessRw}}
	if !slices.Equal(mounts, want) {
		t.Fatalf("mounts = %v", mounts)
	}
}

func TestASessionAtTheLegacySharedWorkspaceRunsWithoutTheCache(t *testing.T) {
	isolated(t)
	probes := newProbeExecutor(nativeHost())
	var mounts []core.AdditionalMount
	session := mbxSession(nil)
	if buildCache := MbxPrepare(podman(nil), &session, &mounts, probes.executor()); buildCache != nil {
		t.Fatalf("build cache = %#v", *buildCache)
	}
	if len(probes.ran()) != 0 {
		t.Fatalf("%q", probes.ran())
	}
}

func TestAResumedSessionResolvesTheHostCacheInsteadOfItsSavedBudget(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor(nativeHost())
	record := mbxSession(stringPointer("/workspace/session-1"))
	record.BuildCache = &core.SessionBuildCache{
		Host:      "local",
		Directory: "/mnt/fast/mbx-cache",
		MaxSize:   stringPointer("1GB"),
	}
	var mounts []core.AdditionalMount
	buildCache := MbxPrepare(podman(nil), &record, &mounts, probes.executor())
	if buildCache == nil {
		t.Fatal("the resumed session uses the cache")
	}
	if buildCache.MaxSize != nil {
		t.Fatal(*buildCache.MaxSize)
	}
	if buildCache.Directory != "/mnt/fast/mbx-cache" {
		t.Fatalf("directory = %s", buildCache.Directory)
	}
	if len(mounts) != 1 {
		t.Fatalf("mounts = %v", mounts)
	}
	if !slices.ContainsFunc(probes.ran(), func(line string) bool { return strings.Contains(line, "mj-reflink") }) {
		t.Fatalf("%q", probes.ran())
	}
}

func TestASessionMovedToAnotherHostResolvesItsBuildCacheAgain(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor(nativeHost())
	record := mbxSession(stringPointer("/workspace/session-1"))
	record.BuildCache = &core.SessionBuildCache{
		// The host the session was provisioned on, which the target below is
		// not.
		Host:       "ssh:dev@example.test",
		Directory:  "/mnt/fast/mbx-cache",
		TargetRoot: stringPointer("/mnt/fast/mbx-targets"),
	}
	var mounts []core.AdditionalMount

	buildCache := MbxPrepare(podman(nil), &record, &mounts, probes.executor())
	if buildCache == nil {
		t.Fatal("the destination host qualifies on its own")
	}

	if buildCache.Host != "local" {
		t.Fatalf("host = %s", buildCache.Host)
	}
	if buildCache.Directory != "/mnt/fast/mbx-cache" {
		t.Fatalf("directory = %s", buildCache.Directory)
	}
	if optionalText(buildCache.TargetRoot) != "/mnt/fast/mbx-cache/targets" {
		t.Fatal(optionalText(buildCache.TargetRoot))
	}
	var destinations []string
	for _, mount := range mounts {
		destinations = append(destinations, mount.Destination)
	}
	if !slices.Equal(destinations, []string{"/mnt/fast/mbx-cache"}) {
		t.Fatalf("%q", destinations)
	}
	if !slices.ContainsFunc(probes.ran(), func(line string) bool { return strings.Contains(line, "mj-reflink") }) {
		t.Fatalf("%q", probes.ran())
	}
}

func TestAnAttachedDirectoryOverTheCacheWins(t *testing.T) {
	buildCache := &core.SessionBuildCache{Host: "local-podman", Directory: "/mnt/fast/mbx-cache"}
	mounts := []core.AdditionalMount{{Source: "/elsewhere", Destination: "/mnt/fast/mbx-cache/actions", Access: core.MountAccessRo}}
	if attachMounts(buildCache, &mounts) {
		t.Fatal("an attached directory over the cache wins")
	}
	if len(mounts) != 1 {
		t.Fatalf("mounts = %v", mounts)
	}
}

func TestVersionsCompareByReleaseOrder(t *testing.T) {
	native := func(version string) *NativeMbx {
		return &NativeMbx{Program: "/usr/local/bin/mbx", Version: version}
	}
	for _, version := range []string{"1.22.0", MbxVersion, "1.15.0"} {
		if _, ok := classifyNativeMbx(native(version)).(nativeMbxCompatible); !ok {
			t.Fatalf("%s is compatible", version)
		}
	}
	if _, ok := classifyNativeMbx(native("not-a-version")).(nativeMbxUnknown); !ok {
		t.Fatal("not-a-version is unknown")
	}
	if _, ok := classifyNativeMbx(nil).(nativeMbxAbsent); !ok {
		t.Fatal("no mbx is absent")
	}
}

func TestAvailableBytesReadsTheDfAvailableColumn(t *testing.T) {
	available, ok := AvailableBytes("Filesystem 1K-blocks Used Available Capacity Mounted on\n" +
		"/dev/sda1 1000 400 600 40% /\n")
	if !ok || available != 600 {
		t.Fatalf("available = %d, %v", available, ok)
	}
	if _, ok := AvailableBytes("Filesystem 1K-blocks\n"); ok {
		t.Fatal("a report without a data row has no available column")
	}
}

func TestThePreviewReportsNativeCacheValuesWithoutCreatingDirectories(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probes := newProbeExecutor(nativeHost())
	preview, err := PreviewBuildCache(configuredLocalMachine(t), probes.executor())
	if err != nil || preview == nil {
		t.Fatalf("preview = %v, %v", preview, err)
	}
	if optionalText(preview.NativeMbx) != "1.22.0" {
		t.Fatalf("native = %s", optionalText(preview.NativeMbx))
	}
	if preview.MbxProfileFile != nil {
		t.Fatal(*preview.MbxProfileFile)
	}
	if _, ok := InstallKind(preview); ok {
		t.Fatal("no install is offered")
	}
	if optionalText(preview.Directory) != "/mnt/fast/mbx-cache" {
		t.Fatalf("directory = %s", optionalText(preview.Directory))
	}
	if limit, ok := preview.MaxTotalSize.(core.BuildCacheLimitMbxDefault); !ok || limit.Value != nil {
		t.Fatalf("limit = %#v", preview.MaxTotalSize)
	}
	if preview.OffReason != nil {
		t.Fatal(optionalOffReason(preview.OffReason))
	}
	// Profile previews carry the shared script, including its update-only
	// mkdir branch, but do not execute a host mkdir command.
	if slices.ContainsFunc(probes.ran(), func(line string) bool { return strings.HasPrefix(line, "mkdir ") }) {
		t.Fatalf("%q", probes.ran())
	}
}

// Hard-won: #1597: broken configuration silently measured default filesystems.
func TestLocalStorageConfigReportsBrokenFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if text, err := readLocalStorageConfig(path); err != nil || text != nil {
		t.Fatalf("missing: %v %v", text, err)
	}
	for _, written := range []string{"[", "cache_dir = 3", "[target]\nroot = 3", "target = 3"} {
		if err := os.WriteFile(path, []byte(written), 0o644); err != nil {
			t.Fatal(err)
		}
		text, err := readLocalStorageConfig(path)
		if err != nil || text == nil {
			t.Fatalf("read %q: %v %v", written, text, err)
		}
		if _, err := resolveLocalStoragePaths(stringPointer("/override"), nil, text, nil); err == nil {
			t.Fatalf("accepted %q", written)
		}
	}
	for _, text := range []string{
		"# config\ncache_dir = \"https://user:super-secret-token@example.com\" invalid",
		"# config\n\"https://user:super-secret-token@example.com\" = 1\n\"https://user:super-secret-token@example.com\" = 2",
	} {
		_, err := resolveLocalStoragePaths(nil, nil, &text, nil)
		message := fmt.Sprintf("resolve mbx config %s: %v", path, err)
		if err == nil || !strings.Contains(message, path) || !strings.Contains(message, "at line ") || strings.Contains(message, "super-secret-token") {
			t.Fatal(message)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(filepath.Join(filepath.Dir(path), "missing"), path); err != nil {
			t.Fatal(err)
		}
		if _, err := readLocalStorageConfig(path); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "dangling symlink") {
			t.Fatalf("dangling: %v", err)
		}
	}
}

// -- one SSH round trip per host -------------------------------------

func sshHost() CacheHost {
	return CacheHost{SSH: &core.SshTarget{Destination: "builder@discover.test", SSHArgs: []string{}}}
}

// gate lets a test hold an inspection inside its first host command.
type gate struct {
	started atomic.Int64
	mu      sync.Mutex
	isOpen  bool
	opened  chan struct{}
}

func newGate() *gate {
	return &gate{opened: make(chan struct{})}
}

func (g *gate) startedCount() int {
	return int(g.started.Load())
}

func (g *gate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.isOpen {
		g.isOpen = true
		close(g.opened)
	}
}

func (g *gate) waitUntilStarted(t *testing.T, count int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for g.startedCount() < count {
		if !time.Now().Before(deadline) {
			t.Fatal("no inspection started")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// gatedExecutor answers like probeExecutor, except that the discovery
// command waits at the gate, and may panic once it is released.
type gatedExecutor struct {
	gate           *gate
	inner          *probeExecutor
	cancelled      bool
	panicAfterGate bool
	// cancelAfterGate: cancelled once the gate opens: the caller is
	// cancelled while its inspection is running, and the discovery command
	// then fails.
	cancelAfterGate bool
}

func (g gatedExecutor) isCancelled() bool {
	if g.cancelled {
		return true
	}
	if !g.cancelAfterGate {
		return false
	}
	g.gate.mu.Lock()
	defer g.gate.mu.Unlock()
	return g.gate.isOpen
}

func (g gatedExecutor) executor() *funcExecutor {
	return &funcExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if strings.HasPrefix(command.Purpose, "discover the container host") {
				g.gate.started.Add(1)
				<-g.gate.opened
				if g.panicAfterGate {
					panic("the host inspection panicked")
				}
				if g.cancelAfterGate {
					return core.CommandOutput{}, errors.New("cancelled while inspecting the host")
				}
			}
			return g.inner.answer(command)
		},
		cancelled: g.isCancelled,
	}
}

func ownerRef(gate *gate, inner *probeExecutor) gatedExecutor {
	return gatedExecutor{gate: gate, inner: inner}
}

func inspectedDirectory(executor core.CommandExecutor) (*string, error) {
	inspected, err := inspect(sshHost(), &core.TargetBuildCache{}, freshnessMemoized, executor)
	if err != nil {
		return nil, err
	}
	if inspected.cache == nil {
		return nil, nil
	}
	directory := inspected.cache.Directory
	return &directory, nil
}

// directoryResult is one inspectedDirectory call run on its own goroutine,
// as the Rust tests run it on a scoped thread: done closes when it returns
// or panics.
type directoryResult struct {
	done      chan struct{}
	directory *string
	err       error
	panicked  any
}

func spawnInspectedDirectory(executor core.CommandExecutor) *directoryResult {
	result := &directoryResult{done: make(chan struct{})}
	go func() {
		defer close(result.done)
		defer func() { result.panicked = recover() }()
		result.directory, result.err = inspectedDirectory(executor)
	}()
	return result
}

func (r *directoryResult) finished() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// join is Rust's `join().unwrap().unwrap()`: the directory, failing the test
// when the call panicked or returned an error.
func (r *directoryResult) join(t *testing.T) *string {
	t.Helper()
	<-r.done
	if r.panicked != nil {
		t.Fatalf("panicked: %v", r.panicked)
	}
	if r.err != nil {
		t.Fatal(r.err)
	}
	return r.directory
}

func requireDirectory(t *testing.T, got *string, want string) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("directory = %v, want %s", got, want)
	}
}

func TestConcurrentSessionsShareOneHostInspectionAndACancelledWaiterLeaves(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probe := newProbeExecutor(nativeHost())
	gate := newGate()
	owner := ownerRef(gate, probe).executor()
	waiter := ownerRef(gate, probe).executor()
	cancelledRef := ownerRef(gate, probe)
	cancelledRef.cancelled = true
	cancelled := cancelledRef.executor()
	t.Cleanup(gate.open)

	first := spawnInspectedDirectory(owner)
	gate.waitUntilStarted(t, 1)
	second := spawnInspectedDirectory(waiter)
	// The waiter that was cancelled leaves at once, without holding up or
	// corrupting the inspection it was waiting for.
	started := time.Now()
	_, err := inspectedDirectory(cancelled)
	if err == nil || !strings.Contains(alternate(err), "cancelled") {
		t.Fatalf("%v", err)
	}
	if time.Since(started) >= 10*time.Second {
		t.Fatal(time.Since(started))
	}
	// Give the second caller every chance to start a second probe.
	time.Sleep(400 * time.Millisecond)
	if second.finished() {
		t.Fatal("the second caller waits for the first")
	}
	if got := gate.startedCount(); got != 1 {
		t.Fatalf("the host is asked once: %d", got)
	}
	gate.open()
	requireDirectory(t, first.join(t), "/mnt/fast/mbx-cache")
	requireDirectory(t, second.join(t), "/mnt/fast/mbx-cache")
	if got := gate.startedCount(); got != 1 {
		t.Fatalf("both callers shared one inspection: %d", got)
	}
	// Memoized: a later caller is answered without asking the host.
	ran := len(probe.ran())
	directory, err := inspectedDirectory(owner)
	if err != nil {
		t.Fatal(err)
	}
	if directory == nil {
		t.Fatal("no cache")
	}
	if got := len(probe.ran()); got != ran {
		t.Fatalf("ran %d commands, want %d", got, ran)
	}
}

func TestAPanickingInspectionFreesItsSlotForWaitersAndLaterCallers(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probe := newProbeExecutor(nativeHost())
	gate := newGate()
	doomedRef := ownerRef(gate, probe)
	doomedRef.panicAfterGate = true
	doomed := doomedRef.executor()
	healthy := ownerRef(gate, probe).executor()
	t.Cleanup(gate.open)

	first := spawnInspectedDirectory(doomed)
	gate.waitUntilStarted(t, 1)
	second := spawnInspectedDirectory(healthy)
	time.Sleep(300 * time.Millisecond)
	gate.open()
	<-first.done
	if first.panicked == nil {
		t.Fatal("the first inspection panicked")
	}
	// The waiter was not left pending: it asked the host itself.
	requireDirectory(t, second.join(t), "/mnt/fast/mbx-cache")
	if got := gate.startedCount(); got != 2 {
		t.Fatal(got)
	}
	resolutions.Lock()
	defer resolutions.Unlock()
	for key, resolution := range resolutions.byKey {
		if resolution.flight != nil {
			t.Fatalf("%s is still in flight", key)
		}
	}
}

func TestAFreshInspectionReplacesTheAnswerASlowOlderOneWouldPublish(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	stale := newProbeExecutor(nativeHost())
	var repaired []probeAnswer
	for _, answer := range nativeHost() {
		switch answer.needle {
		case "mbx cache dir --json":
			answer.stdout = `{"version":1,"store":"/mnt/repaired/actions"}`
		case "while [ ! -d":
			answer.stdout = "/mnt/repaired"
		}
		repaired = append(repaired, answer)
	}
	fresh := newProbeExecutor(repaired)
	gate := newGate()
	openGate := newGate()
	openGate.open()
	slow := ownerRef(gate, stale).executor()
	joined := ownerRef(gate, stale).executor()
	t.Cleanup(gate.open)

	memoized := spawnInspectedDirectory(slow)
	gate.waitUntilStarted(t, 1)
	// A session that joined the slow inspection while it ran.
	waiter := spawnInspectedDirectory(joined)
	time.Sleep(300 * time.Millisecond)
	// The settings screen reads the host while the session's inspection is
	// still running, and its answer wins.
	screen, err := inspect(sshHost(), &core.TargetBuildCache{}, freshnessFresh, ownerRef(openGate, fresh).executor())
	if err != nil {
		t.Fatal(err)
	}
	if screen.cache == nil || screen.cache.Directory != "/mnt/repaired" {
		t.Fatalf("%+v", screen.cache)
	}
	gate.open()
	// The session still gets the answer its own inspection found.
	requireDirectory(t, memoized.join(t), "/mnt/fast/mbx-cache")
	// The one that joined it is not handed that older answer: it looks again
	// and finds the fresher one.
	requireDirectory(t, waiter.join(t), "/mnt/repaired")
	if got := gate.startedCount(); got != 1 {
		t.Fatalf("the waiter did not ask the host itself: %d", got)
	}
	directory, err := inspectedDirectory(ownerRef(openGate, fresh).executor())
	if err != nil {
		t.Fatal(err)
	}
	if directory == nil || *directory != "/mnt/repaired" {
		t.Fatalf("the slow inspection did not overwrite the fresher answer: %v", directory)
	}
}

func TestACancelledInspectionIsNeverRememberedAndItsWaitersAskTheHostThemselves(t *testing.T) {
	skipOnWindows(t, "#1293: mbx cache host paths and Linux-host checks assume a Unix controller")
	isolated(t)
	probe := newProbeExecutor(nativeHost())
	gate := newGate()
	healthy := ownerRef(gate, probe).executor()
	cancelledOwnerRef := ownerRef(gate, probe)
	cancelledOwnerRef.cancelAfterGate = true
	cancelledOwner := cancelledOwnerRef.executor()
	t.Cleanup(gate.open)

	owner := spawnInspectedDirectory(cancelledOwner)
	gate.waitUntilStarted(t, 1)
	waiter := spawnInspectedDirectory(healthy)
	time.Sleep(300 * time.Millisecond)
	if waiter.finished() {
		t.Fatal("the waiter waits for the owner")
	}
	gate.open()
	<-owner.done
	if owner.panicked != nil {
		t.Fatalf("panicked: %v", owner.panicked)
	}
	if owner.err == nil || !strings.Contains(alternate(owner.err), "cancelled") {
		t.Fatalf("%v", owner.err)
	}
	// The waiter was not handed the owner's cancellation: it asked the
	// healthy host itself.
	requireDirectory(t, waiter.join(t), "/mnt/fast/mbx-cache")
	if got := gate.startedCount(); got != 2 {
		t.Fatal(got)
	}

	// With nobody waiting, the cancellation is not cached for later callers
	// either, on the memoized path or the fresh one.
	for _, freshness := range []freshness{freshnessMemoized, freshnessFresh} {
		clearResolutions()
		if _, err := inspect(sshHost(), &core.TargetBuildCache{}, freshness, cancelledOwner); err == nil {
			t.Fatalf("%v: the cancelled inspection succeeded", freshness)
		}
		resolutions.Lock()
		remembered := len(resolutions.byKey)
		resolutions.Unlock()
		if remembered != 0 {
			t.Fatalf("%v remembered a cancelled caller's failure", freshness)
		}
		directory, err := inspectedDirectory(healthy)
		if err != nil {
			t.Fatal(err)
		}
		requireDirectory(t, directory, "/mnt/fast/mbx-cache")
	}
}
