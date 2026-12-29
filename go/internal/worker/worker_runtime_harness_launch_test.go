// Port of the tests in mj-worker/src/worker_runtime/harness_launch.rs.

//go:build unix || windows

package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

func TestDshNodeEntrypointIsFrozenOutsideProjectCwd(t *testing.T) {
	skipOnWindows(t, windowsLacksNativeDsh)
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(bin, "dsh-acp")
	if err := os.WriteFile(entry, []byte("#!/usr/bin/env node\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	launch := PreparedHarnessLaunch{
		managedNode: &harnessinstall.ManagedNodeRuntime{Node: filepath.Join(bin, "node")},
		Spec: AcpSupervisorSpec{
			Command:             entry,
			Args:                []string{},
			Environment:         map[string]string{},
			ExcludedEnvironment: []string{},
			Cwd:                 filepath.Join(root, "missing-project"),
		},
		environment: map[string]string{"PATH": bin},
	}
	setup := t.TempDir()
	if err := freezeNodeEntrypoints(context.Background(), setup, &launch); err != nil {
		t.Fatal(err)
	}
	if launch.Spec.Command != filepath.Join(bin, "node") {
		t.Fatal(launch.Spec.Command)
	}
	if !slices.Equal(launch.Spec.Args, []string{entry}) {
		t.Fatal(launch.Spec.Args)
	}
}

// A provider script whose shebang passes interpreter flags still runs through
// the selected Node, with those flags and the script's own path quoted.
func TestProviderLauncherRunsAFlaggedShebangScriptThroughTheSelectedNode(t *testing.T) {
	skipOnWindows(t, windowsLacksHarnessResolution+"; provider launchers are POSIX scripts")
	root := t.TempDir()
	bin := filepath.Join(root, "bin dir")
	if err := os.Mkdir(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	arguments := filepath.Join(root, "arguments")
	node := filepath.Join(bin, "node")
	core.InstallFakeCommand(bin, "node", "#!/bin/sh\nprintf '%s\\n' \"$@\" > "+core.PosixQuote(arguments)+"\n")
	entry := filepath.Join(bin, "muse")
	if err := os.WriteFile(entry, []byte("#!/usr/bin/env -S node --no-warnings\n"), 0o777); err != nil {
		t.Fatal(err)
	}
	launch := PreparedHarnessLaunch{
		harness:             core.HarnessKindMuse,
		usesBridgeProviders: true,
		managedNode:         &harnessinstall.ManagedNodeRuntime{Node: node},
		Spec:                AcpSupervisorSpec{Command: filepath.Join(root, "bridge"), Environment: map[string]string{}},
		environment:         map[string]string{"MUSE_CLI": entry},
	}
	if err := freezeNodeEntrypoints(context.Background(), t.TempDir(), &launch); err != nil {
		t.Fatal(err)
	}
	launcher := launch.Spec.Environment["MUSE_CLI"]
	if launcher == "" || launcher == entry {
		t.Fatalf("provider was not replaced by a launcher: %q", launcher)
	}
	if output, err := exec.Command(launcher, "--version").CombinedOutput(); err != nil {
		t.Fatalf("run the launcher: %v: %s", err, output)
	}
	got, err := os.ReadFile(arguments)
	if err != nil {
		t.Fatal(err)
	}
	if want := "--no-warnings\n" + entry + "\n--version\n"; string(got) != want {
		t.Fatalf("node arguments %q, want %q", got, want)
	}
}

// Hard-won: dsh-acp 0.8 always drives the JavaScript DSH runtime.
func TestDshAlwaysPreparesACompatibleNodeRuntime(t *testing.T) {
	ctx := context.Background()
	needed, err := needsNodeRuntime(ctx, core.HarnessKindDsh, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if !needed {
		t.Fatal("a missing PATH must select the managed Node fallback, not fail discovery")
	}

	tools := t.TempDir()
	current := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'dsh-acp %s'; fi\n", core.DshACPVersion)
	core.InstallFakeCommand(tools, "dsh-acp", current)
	environment := map[string]string{"PATH": tools}
	needed, err = needsNodeRuntime(ctx, core.HarnessKindDsh, environment)
	if err != nil {
		t.Fatal(err)
	}
	if !needed {
		t.Fatal("even a current ambient dsh-acp needs the JavaScript DSH runtime")
	}
}

func TestReviewerAndPrimaryHomesReadTheSameReplacedMachinePolicy(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	if err := os.Mkdir(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(shared, "config.toml")
	if err := core.AtomicWrite(policy, []byte("[target]\nmax_size = '100GiB'\n")); err != nil {
		t.Fatal(err)
	}
	configHome := "XDG_CONFIG_HOME"
	if runtime.GOOS == "windows" {
		configHome = "AppData"
	}
	for _, home := range []string{"primary", "reviewer"} {
		environment := map[string]string{
			"MJ_MBX_CONFIG_DIR": shared,
			configHome:          filepath.Join(root, home),
		}
		if err := linkBuildCacheConfiguration(context.Background(), environment); err != nil {
			t.Fatal(err)
		}
		if environment[configHome] != filepath.Join(root, home) {
			t.Fatalf("%s = %s", configHome, environment[configHome])
		}
	}
	if err := core.AtomicWrite(policy, []byte("[target]\nmax_size = '300GiB'\n")); err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{"primary", "reviewer"} {
		directory := filepath.Join(root, home, "mbx")
		if runtime.GOOS == "windows" {
			if _, err := os.Lstat(directory); !os.IsNotExist(err) {
				t.Fatalf("expected no account mbx directory for %s, got %v", home, err)
			}
			continue
		}
		body, err := os.ReadFile(filepath.Join(directory, "config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != "[target]\nmax_size = '300GiB'\n" {
			t.Fatalf("%s reads %q", home, body)
		}
	}
}

// TestAMissingMachinePolicyDoesNotRefuseTheHarness: a failed optional cache
// must not refuse the harness. The controller deliberately starts a session
// without the shared cache when it cannot verify the in-container mbx copy,
// but the worker then refused to start because the unpublished policy was
// absent.
func TestAMissingMachinePolicyDoesNotRefuseTheHarness(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	missing := filepath.Join(root, "missing")
	if err := os.MkdirAll(filepath.Join(home, "mbx"), 0o777); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(home, "mbx/config.toml")
	stored, err := core.InstallObstructingLink(filepath.Join(missing, "config.toml"), destination)
	if err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{
		"MJ_MBX_CONFIG_DIR": missing,
		"XDG_CONFIG_HOME":   home,
		"APPDATA":           home,
	}
	if err := linkBuildCacheConfiguration(context.Background(), environment); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if target, err := os.Readlink(destination); err != nil || target != stored {
			t.Fatalf("account link = %q, %v, want %q", target, err, stored)
		}
	} else if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("expected stale policy link removed, got %v", err)
	}
}

// Hard-won: #1849: a sibling test seeded the shared login environment from the session's process, prepending its tool-cache bin to PATH
func TestHarnessLaunchResolvesEmptyPathEntryInBridgeCwd(t *testing.T) {
	skipOnWindows(t, "a POSIX search: an empty PATH entry is the current directory there, and Windows ignores one (resolveRelativePathEntries)")
	workerCwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.CreateTemp(workerCwd, "mj-bridge-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(other.Name())
	defer other.Close()
	name := filepath.Base(other.Name())
	if err := os.Chmod(other.Name(), 0o755); err != nil {
		t.Fatal(err)
	}
	// The launch resolves the command through the filesystem, so compare
	// canonical paths: on macOS a tempdir's `/var` is `/private/var`.
	root, err := core.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	expected := filepath.Join(root, name)
	if err := os.WriteFile(expected, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	core.InstallFakeCommand(tools, "node", "#!/bin/sh\nprintf '%s\\n' "+core.PosixQuote(fmt.Sprintf(`{"version":"v%s","execPath":%q}`, core.NodeVersion, filepath.Join(tools, "node")))+"\n")
	core.InstallFakeCommand(tools, "npm", "#!/bin/sh\nexit 0\n")
	core.InstallFakeCommand(tools, "npx", "#!/bin/sh\nexit 0\n")
	spec := AcpSupervisorSpec{
		Command:             name,
		Args:                []string{},
		Environment:         map[string]string{"PATH": ":" + tools},
		ExcludedEnvironment: []string{},
		Cwd:                 root,
	}
	prepared, err := prepareHarnessPrivateLaunch(context.Background(), core.HarnessKindCodex, core.HarnessRuntimePolicyImage, core.ExecutionPolicyConfiguredApprovals, spec)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Spec.Command != expected {
		t.Fatalf("command %q, want %q", prepared.Spec.Command, expected)
	}
	entries := filepath.SplitList(prepared.environment["PATH"])
	if !slices.ContainsFunc(entries, func(entry string) bool { return filepath.Clean(entry) == root }) {
		t.Fatalf("PATH %q does not include the bridge working directory", prepared.environment["PATH"])
	}
}

// A native harness may be configured with a JavaScript entrypoint even when
// it does not normally use npm. Preparation must select Node before freezing.
func TestNativeHarnessJavaScriptEntrypointNeedsOnlyImageInterpreter(t *testing.T) {
	// Interpreter flags in the shebang do not hide the script from the selected
	// Node, and they run with it as the kernel would have run them.
	for _, test := range []struct {
		name    string
		shebang string
		flags   []string
	}{
		{"plain", "#!/usr/bin/env node\n", nil},
		{"flags", "#!/usr/bin/env -S node --no-warnings --stack-size=2000\r\n", []string{"--no-warnings", "--stack-size=2000"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			skipOnWindows(t, windowsLacksHarnessResolution+"; image policy runs in Linux containers")
			// The launch resolves symbolic links, as macOS's /var -> /private/var is.
			root, err := core.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(root, "bin")
			if err := os.Mkdir(bin, 0755); err != nil {
				t.Fatal(err)
			}
			node := filepath.Join(bin, "node")
			core.InstallFakeCommand(bin, "node", "#!/bin/sh\nprintf '%s\\n' "+core.PosixQuote(fmt.Sprintf(`{"version":"v8.0.0","execPath":%q}`, node))+"\n")
			entry := filepath.Join(root, "custom")
			if err := os.WriteFile(entry, []byte(test.shebang), 0755); err != nil {
				t.Fatal(err)
			}
			prepared, err := prepareHarnessPrivateLaunch(context.Background(), core.HarnessKindKimi, core.HarnessRuntimePolicyImage, core.ExecutionPolicyConfiguredApprovals,
				AcpSupervisorSpec{Command: entry, Cwd: root, Environment: map[string]string{"PATH": bin}})
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Release()
			if prepared.managedNode == nil || prepared.managedNode.Node != node || prepared.managedNode.Npm != "" {
				t.Fatalf("interpreter: %+v", prepared.managedNode)
			}
			if err := freezeNodeEntrypoints(context.Background(), t.TempDir(), prepared); err != nil {
				t.Fatal(err)
			}
			if prepared.Spec.Command != node || !slices.Equal(prepared.Spec.Args, append(slices.Clone(test.flags), entry)) {
				t.Fatalf("launch: %q %q", prepared.Spec.Command, prepared.Spec.Args)
			}
		})
	}
}

func TestShimInterpreterIsFrozenForBridgeInWorkspace(t *testing.T) {
	skipOnWindows(t, windowsLacksHarnessResolution+"; image policy runs in Linux containers")
	root := t.TempDir()
	shim, real, workspace := filepath.Join(root, "shim"), filepath.Join(root, "real"), filepath.Join(root, "workspace")
	for _, dir := range []string{shim, real, workspace} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	node, log := filepath.Join(real, "node"), filepath.Join(root, "bridge-ran")
	core.InstallFakeCommand(real, "node", "#!/bin/sh\nprintf '%s\\n' "+core.PosixQuote(node)+" > "+core.PosixQuote(log)+"\n")
	body := fmt.Sprintf(`{"version":"v8.0.0","execPath":%q}`, node)
	core.InstallFakeCommand(shim, "node", "#!/bin/sh\n[ \"$PWD\" = / ] || exit 7\nprintf '%s\\n' "+core.PosixQuote(body)+"\n")
	entry := filepath.Join(workspace, "custom")
	if err := os.WriteFile(entry, []byte("#!/usr/bin/env node\n"), 0755); err != nil {
		t.Fatal(err)
	}
	prepared, err := prepareHarnessPrivateLaunch(context.Background(), core.HarnessKindKimi, core.HarnessRuntimePolicyImage, core.ExecutionPolicyConfiguredApprovals,
		AcpSupervisorSpec{Command: entry, Cwd: workspace, Environment: map[string]string{"PATH": shim}})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Release()
	if err := freezeNodeEntrypoints(context.Background(), t.TempDir(), prepared); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(prepared.Spec.Command, prepared.Spec.Args...)
	cmd.Dir = workspace
	cmd.Env = workerRuntimeEnvironmentList(prepared.Spec.Environment)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	used, err := os.ReadFile(log)
	if err != nil || strings.TrimSpace(string(used)) != node {
		t.Fatalf("bridge interpreter %q: %v", used, err)
	}
}

func TestImageNativeCustomCodexDoesNotNeedNode(t *testing.T) {
	skipOnWindows(t, windowsLacksHarnessResolution+"; image policy runs in Linux containers")
	// The launch resolves symbolic links, as macOS's /var -> /private/var is.
	root, err := core.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	command := filepath.Join(root, "custom")
	if err := os.WriteFile(command, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	muse := filepath.Join(root, "muse")
	if err := os.WriteFile(muse, []byte("#!/usr/bin/env node\n"), 0755); err != nil {
		t.Fatal(err)
	}
	prepared, err := prepareHarnessPrivateLaunch(context.Background(), core.HarnessKindCodex, core.HarnessRuntimePolicyImage, core.ExecutionPolicyConfiguredApprovals,
		AcpSupervisorSpec{Command: command, Cwd: root, Environment: map[string]string{"PATH": root, "MUSE_CLI": "muse", "CODEX_PATH": "muse"}})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Release()
	if err := freezeNodeEntrypoints(context.Background(), t.TempDir(), prepared); err != nil {
		t.Fatal(err)
	}
	if prepared.Spec.Environment["CODEX_PATH"] != "muse" {
		t.Fatalf("custom command provider changed: %q", prepared.Spec.Environment["CODEX_PATH"])
	}
	if prepared.Spec.Environment["MUSE_CLI"] != "muse" {
		t.Fatalf("unrelated provider changed: %q", prepared.Spec.Environment["MUSE_CLI"])
	}
	if prepared.managedNode != nil || prepared.Spec.Command != command {
		t.Fatalf("unexpected Node selection: %+v", prepared)
	}
}

// The Muse adapter looks `muse` up on PATH when it starts, after the
// project's tool shims have returned to the front. An image launch must
// already name the image's Muse, held to the Node the launch selected, as a
// managed launch names the pinned one. A Muse the environment names stays,
// held the same way.
func TestImageMuseProviderRunsUnderTheSelectedNodeAheadOfProjectShims(t *testing.T) {
	skipOnWindows(t, windowsLacksHarnessResolution+"; image policy runs in Linux containers")
	// The launch resolves symbolic links, as macOS's /var -> /private/var is.
	root, err := core.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	image, shim := filepath.Join(root, "image"), filepath.Join(root, "shim")
	for _, dir := range []string{image, shim} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ran := filepath.Join(root, "ran")
	node := filepath.Join(image, "node")
	probe := fmt.Sprintf(`{"version":"v%s","execPath":%q}`, core.NodeVersion, node)
	core.InstallFakeCommand(image, "node", "#!/bin/sh\nif [ \"$1\" = -p ]; then printf '%s\\n' "+core.PosixQuote(probe)+"; exit 0; fi\nprintf 'image %s\\n' \"$1\" > "+core.PosixQuote(ran)+"\n")
	core.InstallFakeCommand(image, "npm", "#!/bin/sh\nexit 0\n")
	core.InstallFakeCommand(image, "npx", "#!/bin/sh\nexit 0\n")
	core.InstallFakeCommand(image, "muse-acp", "#!/bin/sh\nexit 0\n")
	for _, name := range []string{"node", "muse"} {
		core.InstallFakeCommand(shim, name, "#!/bin/sh\necho shim > "+core.PosixQuote(ran)+"\n")
	}
	// Real files: lookup canonicalizes, which would turn a dispatcher
	// symlink into the dispatcher itself.
	imageMuse, namedMuse := filepath.Join(image, "muse"), filepath.Join(root, "named")
	for _, path := range []string{imageMuse, namedMuse} {
		if err := os.WriteFile(path, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, named := range []string{"", namedMuse} {
		environment := map[string]string{"PATH": image}
		want := imageMuse
		if named != "" {
			environment["MUSE_CLI"] = named
			want = named
		}
		command, args := core.FallbackLaunch(core.HarnessKindMuse, core.ExecutionPolicyConfiguredApprovals)
		prepared, err := prepareHarnessPrivateLaunch(context.Background(), core.HarnessKindMuse, core.HarnessRuntimePolicyImage, core.ExecutionPolicyConfiguredApprovals,
			AcpSupervisorSpec{Command: command, Args: args, Cwd: root, Environment: environment})
		if err != nil {
			t.Fatal(err)
		}
		defer prepared.Release()
		if err := freezeNodeEntrypoints(context.Background(), t.TempDir(), prepared); err != nil {
			t.Fatal(err)
		}
		launcher := prepared.Spec.Environment["MUSE_CLI"]
		if launcher == "" {
			t.Fatal("MUSE_CLI is not set for the adapter")
		}
		if err := os.Remove(ran); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		muse := exec.Command(launcher)
		muse.Env = []string{"PATH=" + shim + string(os.PathListSeparator) + image}
		if output, err := muse.CombinedOutput(); err != nil {
			t.Fatalf("muse %s: %v\n%s", launcher, err, output)
		}
		if used, err := os.ReadFile(ran); err != nil || strings.TrimSpace(string(used)) != "image "+want {
			t.Fatalf("muse ran as %q, want %q: %v", used, "image "+want, err)
		}
	}
}

func TestCodexDecisionToolsPreserveBridgeConfig(t *testing.T) {
	model := "custom"
	for _, selected := range []*string{nil, &model} {
		env := map[string]string{}
		want := `{"tools":{"experimental_request_user_input":{"enabled":false}}}`
		if selected != nil {
			env[codexConfigEnv] = `{"hooks":{"stop":[]},"tools":{"other":true,"experimental_request_user_input":{"enabled":true,"other":1}},"tools.experimental_request_user_input.enabled":true}`
			want = `{"model":"custom","hooks":{"stop":[]},"tools":{"other":true,"experimental_request_user_input":{"enabled":false,"other":1}},"tools.experimental_request_user_input.enabled":false}`
		}
		if err := pinAcceptedBridgeSelectors(core.HarnessKindCodex, env, selected); err != nil {
			t.Fatal(err)
		}
		original := env[codexConfigEnv]
		spec := AcpSupervisorSpec{DecisionHarness: core.HarnessKindCodex, Environment: env}
		if err := spec.prepareBridgeProcess(nil); err != nil {
			t.Fatal(err)
		}
		var gotConfig, wantConfig any
		if err := json.Unmarshal([]byte(spec.Environment[codexConfigEnv]), &gotConfig); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want), &wantConfig); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotConfig, wantConfig) || env[codexConfigEnv] != original {
			t.Fatalf("bridge %v, original %v, want %s", gotConfig, env, want)
		}
	}
	for _, invalid := range []string{`[]`, `{"tools":true}`, `{"tools":{"experimental_request_user_input":null}}`} {
		spec := AcpSupervisorSpec{DecisionHarness: core.HarnessKindCodex, Environment: map[string]string{codexConfigEnv: invalid}}
		if err := spec.prepareBridgeProcess(nil); err == nil || !strings.Contains(err.Error(), codexConfigEnv) {
			t.Fatalf("config %s: %v", invalid, err)
		}
	}
}

func TestNativeQuestionsYieldOnlyToGrantedDecisions(t *testing.T) {
	parent, message, child := core.SubagentMcpRoleParent, core.SubagentMcpRoleMessageOnly, core.SubagentMcpRoleChild
	muse := PreparedHarnessLaunch{harness: core.HarnessKindMuse, usesBridgeProviders: true}
	muse.setDecisionGrant(&parent)
	if muse.Spec.DecisionHarness != "" {
		t.Fatal("muse-acp has not yet advertised HTTP MCP support")
	}
	for _, tc := range []struct {
		role              *core.SubagentMcpRole
		builtIn, suppress bool
	}{
		{&parent, true, true},
		{&message, true, true},
		{&child, true, false},
		{nil, true, false},
		{&parent, false, false},
	} {
		env := map[string]string{opencodeContent: `{"permissions":[{"action":"question","resource":"*","effect":"allow"}]}`}
		launch := PreparedHarnessLaunch{harness: core.HarnessKindOpenCode, usesBridgeProviders: tc.builtIn, Spec: AcpSupervisorSpec{Environment: env}}
		launch.setDecisionGrant(tc.role)
		bridge := launch.Spec
		if err := bridge.prepareBridgeProcess(nil); err != nil {
			t.Fatal(err)
		}
		want := [][]string{{"question", "allow"}}
		if tc.suppress {
			want = append(want, []string{"question", "deny"})
		}
		got := jsonGhRulesTestRules(t, bridge.Environment[opencodeContent], "action", "effect")
		if !slices.EqualFunc(got, want, slices.Equal) || strings.Contains(env[opencodeContent], "deny") {
			t.Fatalf("case %+v: rules %v, want %v, original %v", tc, got, want, env)
		}
	}
}
