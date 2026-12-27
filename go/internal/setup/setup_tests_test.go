// Port of mj-setup/src/setup/tests.rs.

package setup

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// succeedingExecutor is Rust's `FakeExecutor` of setup/tests.rs: it records
// each command and answers with the status of the program it names,
// always with the same stdout and stderr.
type succeedingExecutor struct {
	executorFunc
	mu       sync.Mutex
	commands []core.CommandSpec
}

func newSucceedingExecutor() *succeedingExecutor {
	return newProgramStatusExecutor(func(string) bool { return true })
}

// newInstalledProgramsExecutor succeeds only for the named programs, however
// many harnesses are probed and in whatever order.
func newInstalledProgramsExecutor(installed ...string) *succeedingExecutor {
	return newProgramStatusExecutor(func(program string) bool { return slices.Contains(installed, program) })
}

func newProgramStatusExecutor(succeeds func(program string) bool) *succeedingExecutor {
	executor := &succeedingExecutor{}
	executor.run = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		defer executor.mu.Unlock()
		executor.commands = append(executor.commands, *command)
		status := 0
		if !succeeds(command.Program) {
			status = 1
		}
		return core.CommandOutput{Status: status, Stdout: []byte("available"), Stderr: []byte("failed")}, nil
	}
	return executor
}

// runtimeProbeExecutor is Rust's `RuntimeProbeExecutor`: the next canned
// result answers each command, and an empty queue is an error.
type runtimeProbeExecutor struct {
	executorFunc
	mu       sync.Mutex
	commands []core.CommandSpec
	outputs  []fakeResponse
}

func newRuntimeProbeExecutor(outputs ...core.CommandOutput) *runtimeProbeExecutor {
	executor := &runtimeProbeExecutor{}
	for _, output := range outputs {
		executor.outputs = append(executor.outputs, respond(output))
	}
	executor.run = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		defer executor.mu.Unlock()
		executor.commands = append(executor.commands, *command)
		if len(executor.outputs) == 0 {
			return core.CommandOutput{}, fmt.Errorf("no canned output for %s", command.Program)
		}
		next := executor.outputs[0]
		executor.outputs = executor.outputs[1:]
		return next.output, next.err
	}
	return executor
}

func (e *runtimeProbeExecutor) seen() []core.CommandSpec {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.commands)
}

func (e *succeedingExecutor) seen() []core.CommandSpec {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.commands)
}

// ioNotFound is Rust's `io::Error::from(io::ErrorKind::NotFound)`.
type ioNotFound struct{ message string }

func (e ioNotFound) Error() string      { return e.message }
func (ioNotFound) Is(target error) bool { return target == fs.ErrNotExist }

// ioNotFoundWith is the failure to start a program that does not exist, as
// SpawnChild reports it (Rust's `io::Error::new(io::ErrorKind::NotFound, message)`).
func ioNotFoundWith(message string) error {
	return core.ProgramNotFoundError{Err: ioNotFound{message: message}}
}

func podmanInfo(t *testing.T, rootless bool) core.CommandOutput {
	t.Helper()
	mapping := []map[string]any{
		{"container_id": 0, "host_id": 1000, "size": 1},
		{"container_id": 1, "host_id": 100000, "size": 65536},
	}
	body, err := json.Marshal(map[string]any{
		"host": map[string]any{
			"security":        map[string]any{"rootless": rootless},
			"serviceIsRemote": false,
			"idMappings":      map[string]any{"uidmap": mapping, "gidmap": mapping},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return output(string(body))
}

func TestAnAPIKeyCodexProfileIsAuthenticatedByItsConfigurationFile(t *testing.T) {
	home := t.TempDir()
	executor := newSucceedingExecutor()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"ZAI_API_KEY": "key"})

	if accounts.HarnessIsAuthenticatedWithExecutor(&profile, core.ProfileOnlySite(core.ThisMachineOS()), executor) {
		t.Fatal("an empty home is not set up")
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = \"glm-5.3\"\n"+
		"model_provider = \"zai\"\n"+
		"[model_providers.zai]\n"+
		"base_url = \"https://api.z.ai/api/v1\"\n"+
		"env_key = \"ZAI_API_KEY\"\n"+
		"wire_api = \"responses\"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	if !accounts.HarnessIsAuthenticatedWithExecutor(&profile, core.ProfileOnlySite(core.ThisMachineOS()), executor) {
		t.Fatal("the key lives in the profile environment, so the configuration is the proof")
	}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("no ChatGPT login is involved: %v", err)
	}
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o777); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path string, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o666); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoversDefaultAndOverriddenHomesWithAuthenticationMarkers(t *testing.T) {
	directory := t.TempDir()
	home := filepath.Join(directory, "home")
	codex := filepath.Join(home, ".codex")
	kimi := filepath.Join(home, ".kimi-code")
	grok := filepath.Join(home, ".grok")
	claude := filepath.Join(directory, "claude-override")
	mustMkdirAll(t, codex)
	mustMkdirAll(t, filepath.Join(kimi, "credentials"))
	mustMkdirAll(t, grok)
	mustMkdirAll(t, claude)
	mustWrite(t, filepath.Join(codex, "auth.json"), "{}")
	mustWrite(t, filepath.Join(codex, "ds.config.toml"), "model = \"deepseek-v5\"\n")
	// `codex --profile` refuses a name with a dot, so this is not an overlay.
	mustWrite(t, filepath.Join(codex, "a.b.config.toml"), "")
	mustWrite(t, filepath.Join(kimi, "credentials/kimi-code.json"), "{}")
	mustWrite(t, filepath.Join(grok, "auth.json"), "{}")
	mustWrite(t, filepath.Join(claude, ".credentials.json"), "{}")

	executor := newSucceedingExecutor()
	homes := DiscoverHarnessHomesWithExecutor(&home, []HarnessHomeOverride{{Kind: core.HarnessKindClaude, Path: claude}}, executor)

	if len(homes) != 5 {
		t.Fatalf("%d homes: %v", len(homes), homes)
	}
	// On a Mac the Keychain is the only Claude login (#1491): a home holding
	// just a `.credentials.json` is not signed in there.
	for _, found := range homes {
		keychainOnly := found.Kind == core.HarnessKindClaude && runtime.GOOS == "darwin"
		if found.Authenticated != !keychainOnly {
			t.Fatalf("%+v", found)
		}
	}
	codexProfiles := []*string{}
	for _, found := range homes {
		if found.Path == codex {
			codexProfiles = append(codexProfiles, found.CodexProfile)
		}
	}
	if len(codexProfiles) != 2 || codexProfiles[0] != nil || codexProfiles[1] == nil || *codexProfiles[1] != "ds" {
		t.Fatalf("%v", codexProfiles)
	}
	has := func(match func(DiscoveredHome) bool) bool { return slices.ContainsFunc(homes, match) }
	if !has(func(found DiscoveredHome) bool { return found.Path == claude }) {
		t.Fatal("the overridden Claude home is discovered")
	}
	if !has(func(found DiscoveredHome) bool { return found.Path == kimi }) {
		t.Fatal("the Kimi home is discovered")
	}
	if !has(func(found DiscoveredHome) bool { return found.Path == grok && found.Kind == core.HarnessKindGrok }) {
		t.Fatal("the Grok home is discovered")
	}
}

func TestAnInstalledHarnessIsOfferedBeforeItsFirstLogin(t *testing.T) {
	directory := t.TempDir()
	executor := newInstalledProgramsExecutor("opencode")
	homes := []DiscoveredHome{}

	discoverInstalledHarnesses(&directory, map[core.HarnessKind]string{}, &homes, executor, func(string) bool { return false })

	want := []DiscoveredHome{{
		Kind:          core.HarnessKindOpenCode,
		Path:          filepath.Join(directory, ".config/opencode"),
		Conventional:  true,
		CodexProfile:  nil,
		Authenticated: false,
	}}
	if len(homes) != 1 || homes[0] != want[0] {
		t.Fatalf("%+v != %+v", homes, want)
	}
	if !slices.ContainsFunc(executor.seen(), func(command core.CommandSpec) bool { return command.Program == "opencode" }) {
		t.Fatalf("%v", executor.seen())
	}
}

// Hard-won: 1bc3cfe43: dsh-acp harness detection keyed off the dsh-acp bridge
// and ~/.dsh-acp, so a machine with DeepSeek's own CLI installed was never
// detected: the bridge is installed on demand and proves nothing about a
// DeepSeek installation.
func TestAnInstalledDshIsOfferedBeforeItsFirstLogin(t *testing.T) {
	directory := t.TempDir()
	executor := newInstalledProgramsExecutor("dsh")
	homes := []DiscoveredHome{}

	discoverInstalledHarnesses(&directory, map[core.HarnessKind]string{}, &homes, executor, func(string) bool { return false })

	want := DiscoveredHome{
		Kind:          core.HarnessKindDsh,
		Path:          filepath.Join(directory, ".dsh"),
		Conventional:  true,
		Authenticated: false,
	}
	if len(homes) != 1 || homes[0] != want {
		t.Fatalf("%+v != %+v", homes, want)
	}
	dshProbes := 0
	for _, command := range executor.seen() {
		if command.Program == "dsh" {
			dshProbes++
		}
		if command.Program == "dsh-acp" {
			t.Fatal("the dsh-acp bridge is installed on demand and is not a detection signal")
		}
	}
	if dshProbes != 1 {
		t.Fatalf("the probe keys off DeepSeek's own CLI: %d", dshProbes)
	}
}

func TestADeepseekAPIKeyOffersDshWithoutACLIOrHome(t *testing.T) {
	directory := t.TempDir()
	for _, tc := range []struct {
		key  string
		kind core.HarnessKind
		leaf string
		cli  string
	}{
		{"DEEPSEEK_API_KEY", core.HarnessKindDsh, ".dsh", "dsh"},
		{"MINIMAX_API_KEY", core.HarnessKindMcode, ".minimax", "mcode"},
		{"MISTRAL_API_KEY", core.HarnessKindVibe, ".vibe", "vibe-acp"},
	} {
		executor := newInstalledProgramsExecutor()
		homes := []DiscoveredHome{}

		discoverInstalledHarnesses(&directory, map[core.HarnessKind]string{}, &homes, executor, func(candidate string) bool { return candidate == tc.key })

		want := DiscoveredHome{
			Kind:          tc.kind,
			Path:          filepath.Join(directory, tc.leaf),
			Conventional:  true,
			Authenticated: true,
		}
		if len(homes) != 1 || homes[0] != want {
			t.Fatalf("%+v != %+v", homes, want)
		}
		for _, command := range executor.seen() {
			if command.Program == tc.cli {
				t.Fatalf("the key alone is enough; no installed CLI is required: %v", executor.seen())
			}
		}
	}
}

func TestADshHomeIsDiscoveredInDeepseekCLIsConventionalLocation(t *testing.T) {
	directory := t.TempDir()
	home := filepath.Join(directory, "home")
	dsh := filepath.Join(home, ".dsh")
	mustMkdirAll(t, dsh)
	executor := newSucceedingExecutor()

	homes := DiscoverHarnessHomesWithExecutor(&home, nil, executor)

	if len(homes) != 1 {
		t.Fatalf("%+v", homes)
	}
	if homes[0].Kind != core.HarnessKindDsh {
		t.Fatalf("%v", homes[0].Kind)
	}
	if homes[0].Path != dsh {
		t.Fatalf("%q != %q", homes[0].Path, dsh)
	}
}

func TestClaudeKeychainMarksTheDefaultHomeAuthenticatedWithoutAMarker(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Rust: #[cfg(target_os = \"macos\")]")
	}
	directory := t.TempDir()
	home := filepath.Join(directory, "home")
	claude := filepath.Join(home, ".claude")
	mustMkdirAll(t, claude)
	executor := newRuntimeProbeExecutor(output(`{"claudeAiOauth":{"accessToken":"access","refreshToken":"refresh"}}`))

	homes := DiscoverHarnessHomesWithExecutor(&home, nil, executor)

	want := DiscoveredHome{Kind: core.HarnessKindClaude, Path: claude, Conventional: true, Authenticated: true}
	if len(homes) != 1 || homes[0] != want {
		t.Fatalf("%+v != %+v", homes, want)
	}
	commands := executor.seen()
	if len(commands) != 1 {
		t.Fatalf("%v", commands)
	}
	if commands[0].Program != "security" {
		t.Fatalf("%q", commands[0].Program)
	}
	wantArgs := []string{"find-generic-password", "-a", accounts.ClaudeKeychainAccount(), "-s", "Claude Code-credentials", "-w"}
	if !slices.Equal(commands[0].Args, wantArgs) {
		t.Fatalf("%q", commands[0].Args)
	}
	if len(commands[0].Env) != 0 {
		t.Fatalf("%v", commands[0].Env)
	}
}

func TestClaudeStatusChecksACustomHomeWithoutAMarker(t *testing.T) {
	directory := t.TempDir()
	claude := filepath.Join(directory, "claude-custom")
	mustMkdirAll(t, claude)
	// Where CLAUDE_CONFIG_DIR scopes a home, the CLI answers for that home.
	// On macOS every home shares one Keychain item, so the Keychain is the
	// only thing worth asking and the CLI would only report the default
	// profile back.
	onMacOS := runtime.GOOS == "darwin"
	var executor *runtimeProbeExecutor
	if onMacOS {
		executor = newRuntimeProbeExecutor(output(`{"claudeAiOauth":{"accessToken":"access","refreshToken":"refresh"}}`))
	} else {
		executor = newRuntimeProbeExecutor(output(`{"loggedIn":true,"authMethod":"claude.ai"}`))
	}

	homes := DiscoverHarnessHomesWithExecutor(nil, []HarnessHomeOverride{{Kind: core.HarnessKindClaude, Path: claude}}, executor)

	want := DiscoveredHome{Kind: core.HarnessKindClaude, Path: claude, Conventional: false, Authenticated: true}
	if len(homes) != 1 || homes[0] != want {
		t.Fatalf("%+v != %+v", homes, want)
	}
	commands := executor.seen()
	if len(commands) != 1 {
		t.Fatalf("%v", commands)
	}
	if onMacOS {
		if commands[0].Program != "security" {
			t.Fatalf("%q", commands[0].Program)
		}
		if len(commands[0].Env) != 0 {
			t.Fatalf("%v", commands[0].Env)
		}
	} else {
		if commands[0].Program != "claude" {
			t.Fatalf("%q", commands[0].Program)
		}
		if !slices.Equal(commands[0].Args, []string{"auth", "status", "--json"}) {
			t.Fatalf("%q", commands[0].Args)
		}
		if got, ok := commands[0].Env["CLAUDE_CONFIG_DIR"]; !ok || got != claude {
			t.Fatalf("%q %v", got, ok)
		}
	}
}

func TestClaudeCredentialEvidenceRequiresANonemptyLoginSecret(t *testing.T) {
	if !accounts.ClaudeCredentialsContainLogin([]byte(`{"claudeAiOauth":{"refreshToken":"refresh"}}`)) {
		t.Fatal("a refresh token is a login")
	}
	if accounts.ClaudeCredentialsContainLogin([]byte(`{"claudeAiOauth":{"refreshToken":"  "}}`)) {
		t.Fatal("a blank refresh token is not")
	}
	if accounts.ClaudeCredentialsContainLogin([]byte("not json")) {
		t.Fatal("text that is not JSON is not")
	}
}

func TestGoldenSetupOriginDiscovery(t *testing.T) {
	var out strings.Builder
	for _, tc := range []struct {
		label   string
		remotes string
		fetch   string
	}{
		{"origin and a fork", "fork\norigin\n", "https://github.com/BrokkAi/hel.git"},
		{"sole SSH remote", "upstream\n", "ssh://git@git.example.com/team/hel.git"},
		{"HTTP credentials", "origin\n", "https://name:password@git.example.com/team/hel.git?ref=1#clone"},
		{"relative remote", "origin\n", "mirror/hel.git"},
		{"ambiguous remotes", "fork\nupstream\n", ""},
	} {
		var results []core.CommandOutput
		if slices.Contains(docRustLines(tc.remotes), "origin") {
			results = []core.CommandOutput{output(tc.fetch)}
		} else {
			results = []core.CommandOutput{
				failed("No such remote 'origin'"),
				output(tc.remotes),
				output(tc.fetch),
			}
		}
		executor := newRuntimeProbeExecutor(results...)
		source, stripped, err := core.DiscoverProjectSource("/work/hel", executor)
		var repository *string
		if err == nil {
			repository = &source
		} else {
			stripped = false
		}
		summary := client.FirstRunSetupReport{Agents: []core.HarnessKind{}, Repository: repository}.Summary()
		fmt.Fprintf(&out, "=== %s ===\n", tc.label)
		if stripped {
			fmt.Fprintf(&out, "%s\n", core.GitURLCredentialsRemoved().English())
		}
		fmt.Fprintf(&out, "%s\n", strings.Join(summary, " "))
		for _, command := range executor.seen() {
			fmt.Fprintf(&out, "git %s\n", strings.Join(command.Args, " "))
		}
	}

	core.AssertGolden(t, "testdata", "setup-origin-discovery", out.String())
}

// Hard-won: 3294e8360: a Warning runtime check hid a working runtime from the pickers
func TestPodmanWithoutDelegatedCPUCgroupIsAWarningButStillUsable(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("Rust: #[cfg(not(target_os = \"macos\"))]")
	}
	var info map[string]any
	if err := json.Unmarshal(podmanInfo(t, true).Stdout, &info); err != nil {
		t.Fatal(err)
	}
	host := info["host"].(map[string]any)
	host["cgroupVersion"] = "v2"
	host["cgroupControllers"] = []any{"memory", "pids"}
	modified, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	executor := newRuntimeProbeExecutor(
		output("podman version 5.4.2\n"),
		output(string(modified)),
		output(`{"ServerVersion":"29.0.1","OSType":"linux"}`),
	)
	platform := targets.ApplePlatform{Kind: targets.ApplePlatformLinux}
	runtimes := ProbeLocalRuntimes(executor, &platform)
	podman := findRuntime(t, runtimes, RuntimeKindPodman)
	if podman.Status != CheckStatusWarning {
		t.Fatalf("%v %s", podman.Status, podman.Detail)
	}
	if !podman.Usable() {
		t.Fatal("a warning runtime is usable")
	}
}

func findRuntime(t *testing.T, runtimes []RuntimeProbe, kind RuntimeKind) RuntimeProbe {
	t.Helper()
	for _, found := range runtimes {
		if found.Kind == kind {
			return found
		}
	}
	t.Fatalf("no %s runtime in %v", kind.Name(), runtimes)
	return RuntimeProbe{}
}

func TestRuntimeProbeRequiresPodmanRootlessPreflightOnLinux(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("Rust: #[cfg(not(target_os = \"macos\"))]")
	}
	executor := newRuntimeProbeExecutor(
		output("podman version 5.4.2\n"),
		podmanInfo(t, true),
		output(`{"ServerVersion":"29.0.1","OSType":"linux"}`),
	)
	platform := targets.ApplePlatform{Kind: targets.ApplePlatformLinux}
	runtimes := ProbeLocalRuntimes(executor, &platform)

	if len(runtimes) != 2 {
		t.Fatalf("%v", runtimes)
	}
	commands := executor.seen()
	if commands[0].Program != "podman" {
		t.Fatalf("%q", commands[0].Program)
	}
	if !slices.Equal(commands[0].Args, []string{"--version"}) {
		t.Fatalf("%q", commands[0].Args)
	}
	if !slices.Equal(commands[1].Args, []string{"info", "--format", "json"}) {
		t.Fatalf("%q", commands[1].Args)
	}
	if commands[2].Program != "docker" {
		t.Fatalf("%q", commands[2].Program)
	}
	for _, found := range runtimes {
		if !found.Usable() {
			t.Fatalf("%+v", found)
		}
	}
}

func TestMacosSetupSkipsPodmanAndKeepsPlatformGatedRuntimesOut(t *testing.T) {
	for _, tc := range []struct {
		architecture string
		majorVersion uint32
	}{{"aarch64", 15}, {"x86_64", 26}} {
		executor := newRuntimeProbeExecutor(output(`{"ServerVersion":"29.0.1","OSType":"linux"}`))
		platform := targets.ApplePlatform{Kind: targets.ApplePlatformMacos, Architecture: tc.architecture, MajorVersion: tc.majorVersion}
		runtimes := ProbeLocalRuntimes(executor, &platform)
		commands := executor.seen()
		if len(commands) != 1 {
			t.Fatalf("%v", commands)
		}
		if commands[0].Program != "docker" {
			t.Fatalf("%q", commands[0].Program)
		}

		podman := findRuntime(t, runtimes, RuntimeKindPodman)
		if podman.Status != CheckStatusUnsupported {
			t.Fatalf("%v", podman.Status)
		}
		if podman.Usable() {
			t.Fatal("Podman is not usable on macOS")
		}

		apple := findRuntime(t, runtimes, RuntimeKindAppleContainer)
		if apple.Status != CheckStatusUnsupported {
			t.Fatalf("%v", apple.Status)
		}
		if apple.Usable() {
			t.Fatal("Apple container is not usable here")
		}
		if apple.Remediation != nil {
			t.Fatalf("%q", *apple.Remediation)
		}
	}
}

func TestSupportedMacosSetupObservesAppleContainerWithoutStartingIt(t *testing.T) {
	platform := targets.ApplePlatform{Kind: targets.ApplePlatformMacos, Architecture: "aarch64", MajorVersion: 26}
	executor := newRuntimeProbeExecutor(
		output(`{"ServerVersion":"29.0.1","OSType":"linux"}`),
		output("container version 1\n"),
		output(`{"status":"running"}`),
	)
	runtimes := ProbeLocalRuntimes(executor, &platform)
	apple := findRuntime(t, runtimes, RuntimeKindAppleContainer)
	if !apple.Usable() {
		t.Fatalf("%+v", apple)
	}
	if got := len(executor.seen()); got != 3 {
		t.Fatalf("%d", got)
	}

	for _, tc := range []struct {
		output core.CommandOutput
		status CheckStatus
		usable bool
	}{
		{core.CommandOutput{Status: 1, Stdout: []byte(`{"status":"unregistered"}`), Stderr: []byte{}}, CheckStatusWarning, true},
		{core.CommandOutput{Status: 64, Stdout: []byte("unexpected Apple CLI output"), Stderr: []byte("Error: Unknown option --format")}, CheckStatusFixable, false},
	} {
		executor := newRuntimeProbeExecutor(
			output(`{"ServerVersion":"29.0.1","OSType":"linux"}`),
			output("container version 1.7.0\n"),
			tc.output,
		)
		apple := findRuntime(t, ProbeLocalRuntimes(executor, &platform), RuntimeKindAppleContainer)
		if apple.Status != tc.status {
			t.Fatalf("%v != %v: %s", apple.Status, tc.status, apple.Detail)
		}
		if apple.Usable() != tc.usable {
			t.Fatalf("%v", apple.Usable())
		}
		commands := executor.seen()
		if len(commands) != 3 {
			t.Fatalf("%v", commands)
		}
		if !slices.Equal(commands[2].Args, []string{"system", "status", "--format", "json"}) {
			t.Fatalf("%q", commands[2].Args)
		}
		if !tc.usable {
			if !strings.Contains(apple.Detail, "unexpected Apple CLI output") {
				t.Fatalf("%q", apple.Detail)
			}
			if !strings.Contains(apple.Detail, "Error: Unknown option --format") {
				t.Fatalf("%q", apple.Detail)
			}
		}
	}

	missing := newRuntimeProbeExecutor(output(`{"ServerVersion":"29.0.1","OSType":"linux"}`))
	missing.outputs = append(missing.outputs, respondErr(ioNotFoundWith("entity not found")))
	runtimes = ProbeLocalRuntimes(missing, &platform)
	apple = findRuntime(t, runtimes, RuntimeKindAppleContainer)
	if apple.Status != CheckStatusFixable {
		t.Fatalf("%v", apple.Status)
	}
	if apple.Remediation == nil || !strings.Contains(*apple.Remediation, "official signed package") {
		t.Fatalf("%v", apple.Remediation)
	}
}

const sshConfigFixture = `
# Personal hosts
Host *
ServerAliveInterval 60

Host builder build.example.com
HostName build.example.com
User dev

Host bastion
  HostName 10.0.0.1
  IdentityFile ~/.ssh/id_ed25519

Host prod-*
User deploy

Host !staging *.internal
User deploy

Host builder
Compression yes
`

func TestSSHConfigParsingKeepsConcreteAliasesAndDropsPatternBlocks(t *testing.T) {
	aliases := SSHConfigAliases(sshConfigFixture)

	// wildcard, negated, and duplicate entries must not appear
	if !slices.Equal(aliases, []string{"builder", "build.example.com", "bastion"}) {
		t.Fatalf("%q", aliases)
	}
}

func TestSSHConfigParsingReturnsNothingForAConfigOfOnlyWildcards(t *testing.T) {
	if got := SSHConfigAliases("Host *\n  User dev\n"); len(got) != 0 {
		t.Fatalf("%q", got)
	}
	if got := SSHConfigAliases(""); len(got) != 0 {
		t.Fatalf("%q", got)
	}
}
