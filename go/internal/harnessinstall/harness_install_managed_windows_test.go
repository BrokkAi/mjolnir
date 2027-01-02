//go:build windows

package harnessinstall

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/windows"
)

func windowsFakeInstallEnvironment(t *testing.T, root string) map[string]string {
	t.Helper()
	nodeRoot, err := core.ManagedNodeCacheRoot(map[string]string{"LocalAppData": root})
	if err != nil {
		t.Fatal(err)
	}
	node := filepath.Join(nodeRoot, "node-v"+core.NodeVersion+"-win-x64")
	npm := filepath.Join(node, "node_modules", "npm", "bin")
	if err := os.MkdirAll(npm, 0777); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(node, "node.exe"), data, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(node, core.LeaseFile), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"npm-cli.js", "npx-cli.js"} {
		if err := os.WriteFile(filepath.Join(npm, name), nil, 0666); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]string{"LocalAppData": root, "Path": node, "MJ_TEST_FAKE_NODE": "1", "MJ_TEST_INSTALL_COUNTER": filepath.Join(root, "counter"), "SystemRoot": os.Getenv("SystemRoot")}
}

func TestConcurrentFirstUsePublishesOneCompleteInstallWindows(t *testing.T) {
	t.Setenv("PATHEXT", ".CMD;.BAT")
	root := t.TempDir()
	env := windowsFakeInstallEnvironment(t, root)
	env["PATHEXT"] = ".CMD;.BAT"
	cache, err := core.ManagedHarnessCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	installs := make([]*ManagedHarness, 2)
	errs := make([]error, 2)
	for i := range installs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			installs[i], errs[i] = resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, env)
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
		defer installs[i].Release()
	}
	if data, err := os.ReadFile(env["MJ_TEST_INSTALL_COUNTER"]); err != nil || string(data) != "x" {
		t.Fatalf("install count %q: %v", data, err)
	}
	if installs[0].Command != installs[1].Command {
		t.Fatal("different installations")
	}
}

func TestWindowsMissingHarnessLeaseRepublishesPartialInstall(t *testing.T) {
	root := t.TempDir()
	env := windowsFakeInstallEnvironment(t, root)
	cache, err := core.ManagedHarnessCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	first, err := resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, env)
	if err != nil {
		t.Fatal(err)
	}
	install := first.InstallRoot()
	first.Release()
	if err := os.Remove(filepath.Join(install, core.LeaseFile)); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(install, "partial-marker")
	if err := os.WriteFile(stale, nil, 0600); err != nil {
		t.Fatal(err)
	}
	repaired, err := resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, env)
	if err != nil {
		t.Fatal(err)
	}
	defer repaired.Release()
	if data, err := os.ReadFile(env["MJ_TEST_INSTALL_COUNTER"]); err != nil || string(data) != "xx" {
		t.Fatalf("install count %q: %v", data, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("partial tree survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(install, core.LeaseFile)); err != nil {
		t.Fatalf("replacement lease missing: %v", err)
	}
}

func TestCancellingAnInstallStopsNpmAndLeavesACacheTheNextInstallCompletesWindows(t *testing.T) {
	root := t.TempDir()
	env := windowsFakeInstallEnvironment(t, root)
	cache, err := core.ManagedHarnessCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(root, "npm.pid")
	env["MJ_TEST_BLOCK_NPM"] = pidFile
	token, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := core.WithPreparationCancellation(context.Background(), token)
	result := make(chan error, 1)
	go func() {
		install, err := resolveAtAsync(ctx, cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, env)
		if install != nil {
			install.Release()
		}
		result <- err
	}()
	var pid int
	for {
		if data, err := os.ReadFile(pidFile); err == nil {
			pid, err = strconv.Atoi(string(data))
			if err == nil {
				break
			}
		}
		select {
		case err := <-result:
			t.Fatalf("npm did not start: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(process)
	cancel()
	if err := <-result; err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("cancel result: %v", err)
	}
	if state, err := windows.WaitForSingleObject(process, 5000); err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("npm process still running: %d %v", state, err)
	}
	if _, err := os.Stat(core.ManagedHarnessInstallDir(cache, core.HarnessKindCodex)); !os.IsNotExist(err) {
		t.Fatalf("cancelled install published: %v", err)
	}
	delete(env, "MJ_TEST_BLOCK_NPM")
	install, err := resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, env)
	if err != nil {
		t.Fatal(err)
	}
	install.Release()
}

func TestWindowsOpenCodeArtifactAndLaunchAreDirect(t *testing.T) {
	artifact, err := runtimeArtifact("opencode", "windows-x86_64")
	if err != nil {
		t.Fatal(err)
	}
	if artifact.Target != "windows-x64" || artifact.Filename != "cli-windows-x64-"+core.OpencodeVersion+".tgz" ||
		!strings.HasSuffix(artifact.URL, "/@opencode/cli-windows-x64/-/cli-windows-x64-"+core.OpencodeVersion+".tgz") {
		t.Fatalf("Windows OpenCode artifact: %+v", artifact)
	}
	install := t.TempDir()
	provider := windowsManagedProvider(install, core.HarnessKindOpenCode)
	if provider != filepath.Join(install, "opencode.exe") {
		t.Fatalf("OpenCode provider = %q", provider)
	}
	if err := os.WriteFile(provider, []byte("verified OpenCode fixture"), 0777); err != nil {
		t.Fatal(err)
	}
	if err := validateEntrypoint(install, core.Pin(core.HarnessKindOpenCode), core.HarnessKindOpenCode); err != nil {
		t.Fatal(err)
	}
	managed, err := buildManagedHarness(install, core.HarnessKindOpenCode, core.ExecutionPolicyConfiguredApprovals,
		map[string]string{"Path": install}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()
	if managed.Command != provider || managed.Entrypoint != provider || managed.CLIEntrypoint != provider {
		t.Fatalf("OpenCode launch: command=%q entrypoint=%q cli=%q", managed.Command, managed.Entrypoint, managed.CLIEntrypoint)
	}
	if len(managed.Args) == 0 || managed.Args[0] != "acp" {
		t.Fatalf("OpenCode args = %q", managed.Args)
	}
	if managed.Environment["OPENCODE_DISABLE_AUTOUPDATE"] != "1" {
		t.Fatalf("OpenCode environment = %v", managed.Environment)
	}
}

// Hard-won: #1825: verifying the DSH install ran an empty command, so no DSH
// profile on Windows could list its models or start.
func TestWindowsDshInstallRunsItsBridgeWithManagedNode(t *testing.T) {
	// InstallRoot resolves 8.3 short names, which the CI runner's temporary
	// directory has, so the launch path must start from the long name too.
	root, err := core.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := windowsFakeInstallEnvironment(t, root)
	env["DSH_ACP_DATA_DIR"] = filepath.Join(root, "dsh home")
	cache, err := core.ManagedHarnessCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	managed, err := resolveAt(cache, core.HarnessKindDsh, core.ExecutionPolicyConfiguredApprovals, env)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()
	script := filepath.Join(managed.InstallRoot(), "node_modules", "@brokkai", "dsh-acp", "bin", "dsh-acp.cjs")
	if filepath.Base(managed.Command) != "node.exe" || len(managed.Args) == 0 || !strings.EqualFold(managed.Args[0], script) {
		t.Fatalf("DSH launch: command=%q args=%q, want node.exe running %q", managed.Command, managed.Args, script)
	}
	if home := managed.Environment["DSH_ACP_DSH_HOME"]; home != filepath.Join(env["DSH_ACP_DATA_DIR"], core.DshHomeDirectory) {
		t.Fatalf("DSH_ACP_DSH_HOME = %q", home)
	}
}

// Hard-won: #1825: the Antigravity manifest had no Windows artifact.
func TestWindowsAntigravityInstallsAndRunsTheBareExecutable(t *testing.T) {
	if _, err := runtimeArtifact("antigravity", "windows-x86_64"); err != nil {
		t.Fatal(err)
	}
	body := []byte("verified Antigravity fixture")
	metadata := harnessTestMetadata(t, antigravityRuntimeJSON)
	platform := harnessTestPlatform(t, metadata)
	platform["url"] = harnessTestArtifactServer(t, body)
	platform["sha256"] = fmt.Sprintf("%x", sha256.Sum256(body))
	install := t.TempDir()
	if err := installAntigravityFromMetadata(context.Background(), install, map[string]string{}, metadata); err != nil {
		t.Fatal(err)
	}
	if err := validateEntrypoint(install, core.Pin(core.HarnessKindAntigravity), core.HarnessKindAntigravity); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(install, "staged home")
	managed, err := buildManagedHarness(install, core.HarnessKindAntigravity, core.ExecutionPolicyConfiguredApprovals,
		map[string]string{core.HarnessKindAntigravity.HomeEnv(): home}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()
	if want := filepath.Join(install, "bin", "agy.exe"); managed.Command != want || managed.CLIEntrypoint != want {
		t.Fatalf("Antigravity launch: command=%q cli=%q, want %q", managed.Command, managed.CLIEntrypoint, want)
	}
	if !strings.Contains(strings.Join(managed.Args, " "), home) {
		t.Fatalf("Antigravity args %q do not name its home", managed.Args)
	}
}

func TestWindowsMuseBridgeUsesVerifiedNativeProvider(t *testing.T) {
	artifact, err := runtimeArtifact("muse", "windows-x86_64")
	if err != nil || artifact.Filename != "muse-x86-windows.exe" || !strings.HasSuffix(artifact.URL, "file=muse-x86-windows.exe") {
		t.Fatalf("Windows Muse artifact: %+v, %v", artifact, err)
	}
	body := []byte("verified native Muse fixture")
	digest := sha256.Sum256(body)
	artifact.URL = harnessTestArtifactServer(t, body) + "/muse"
	artifact.Sha256 = fmt.Sprintf("%x", digest)
	install := t.TempDir()
	if err := installMuseArtifact(context.Background(), install, artifact, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	provider := filepath.Join(install, "bin", "muse.exe")
	if actual, err := os.ReadFile(provider); err != nil || string(actual) != string(body) {
		t.Fatalf("installed Muse %q: %v", actual, err)
	}
	pkg := filepath.Join(install, "node_modules", "@brokkai", "muse-acp")
	if err := os.MkdirAll(filepath.Join(pkg, "bin"), 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "package.json"), []byte(`{"bin":{"muse-acp":"bin/muse-acp.cjs"}}`), 0666); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(pkg, "bin", "muse-acp.cjs")
	if err := os.WriteFile(script, []byte("#!/usr/bin/env -S node --no-warnings\n"), 0666); err != nil {
		t.Fatal(err)
	}
	node := &ManagedNodeRuntime{Node: filepath.Join(install, "node.exe")}
	managed, err := buildManagedHarness(install, core.HarnessKindMuse, core.ExecutionPolicyConfiguredApprovals, map[string]string{"PATH": install}, node, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()
	if managed.Command != node.Node || len(managed.Args) < 2 || managed.Args[0] != "--no-warnings" || managed.Args[1] != script || managed.Environment["MUSE_CLI"] != provider {
		t.Fatalf("Muse launch: command=%q args=%q provider=%q", managed.Command, managed.Args, managed.Environment["MUSE_CLI"])
	}
	if err := validateEntrypoint(install, core.Pin(core.HarnessKindMuse), core.HarnessKindMuse); err != nil {
		t.Fatal(err)
	}
}

func TestDirectKimiArtifactInstallsPinnedExecutableWindows(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	entry, err := z.Create("kimi.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	server := harnessTestArtifactServer(t, archive.Bytes())
	metadata := harnessTestMetadata(t, kimiRuntimeJSON)
	sum := sha256.Sum256(archive.Bytes())
	harnessTestPlatform(t, metadata)["sha256"] = fmt.Sprintf("%x", sum)
	staging := t.TempDir()
	if err := installKimiFromMetadata(context.Background(), staging, map[string]string{"MJ_TEST_KIMI_ARTIFACT_BASE": server}, metadata); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(staging, "bin", "kimi.exe")
	output, err := core.RunBounded(context.Background(), exec.Command(path, "-test.run=^$"), 4096, 30*time.Second)
	if err != nil || output.Status == nil || !output.Status.Success() {
		t.Fatalf("installed executable: %s %s %v", output.Stdout, output.Stderr, err)
	}
	if err := validateEntrypoint(staging, core.Pin(core.HarnessKindKimi), core.HarnessKindKimi); err != nil {
		t.Fatal(err)
	}
}

func TestDirectGrokArtifactInstallsWindowsExecutable(t *testing.T) {
	// The installer runs `grok.exe agent-host unpack` and `warm`, so the
	// artifact is this test binary, which answers them as TestMain's stand-in.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		t.Fatal(err)
	}
	compressed := encoder.EncodeAll(body, nil)
	encoder.Close()
	server := harnessTestArtifactServer(t, compressed)
	metadata := harnessTestMetadata(t, grokRuntimeJSON)
	sum := sha256.Sum256(compressed)
	harnessTestPlatform(t, metadata)["sha256"] = fmt.Sprintf("%x", sum)
	staging := t.TempDir()
	environment := map[string]string{"MJ_TEST_GROK_ARTIFACT_BASE": server, "MJ_TEST_FAKE_GROK": "1"}
	for _, name := range []string{"SystemRoot", "PATHEXT", "TEMP", "TMP"} {
		if value, ok := os.LookupEnv(name); ok {
			environment[name] = value
		}
	}
	if err := installGrokFromMetadata(context.Background(), staging, environment, metadata); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(staging, "bin", "grok.exe")
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("grok.exe: %v", err)
	}
	if _, err := os.Stat(filepath.Join(staging, "runtime", "ready")); err != nil {
		t.Fatal(err)
	}
	if err := validateEntrypoint(staging, core.Pin(core.HarnessKindGrok), core.HarnessKindGrok); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(staging, "bin", "agent")); !os.IsNotExist(err) {
		t.Fatalf("unexpected agent launcher: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(staging, "runtime")); err != nil {
		t.Fatal(err)
	}
	if err := validateEntrypoint(staging, core.Pin(core.HarnessKindGrok), core.HarnessKindGrok); err == nil || !strings.Contains(err.Error(), "runtime") {
		t.Fatalf("a missing runtime directory must fail validation: %v", err)
	}
}

func TestWindowsKimiZipRejectsUnexpectedEntries(t *testing.T) {
	for _, name := range []string{"../kimi.exe", "/kimi.exe", `C:\kimi.exe`, "other.exe"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			archive := filepath.Join(root, "input.zip")
			f, err := os.Create(archive)
			if err != nil {
				t.Fatal(err)
			}
			z := zip.NewWriter(f)
			entry, err := z.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := entry.Write([]byte("bad")); err != nil {
				t.Fatal(err)
			}
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if err := extractKimiZip(context.Background(), archive, filepath.Join(root, "kimi.exe")); err == nil {
				t.Fatal("unsafe archive accepted")
			}
		})
	}
}

func TestWindowsMiseSkipsBatchShimsAndIncompleteInstallsOnPath(t *testing.T) {
	shims, standalone, bin := t.TempDir(), t.TempDir(), t.TempDir()
	native := filepath.Join(bin, "mise.exe")
	for _, path := range []string{
		filepath.Join(shims, "mise.cmd"), filepath.Join(shims, "mise.exe.cmd"),
		filepath.Join(standalone, "mise.exe"),
		native, filepath.Join(bin, "mise-shim.exe"),
	} {
		if err := os.WriteFile(path, nil, 0755); err != nil {
			t.Fatal(err)
		}
	}
	got, err := EnsureMiseRuntime(context.Background(), map[string]string{"Path": shims + ";" + standalone + ";" + bin})
	if err != nil || got != native {
		t.Fatalf("mise selected %q: %v", got, err)
	}
}
