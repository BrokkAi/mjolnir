// Port of the tests in mj-harness-install/src/harness_install.rs.

package harnessinstall

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"

	"github.com/klauspost/compress/zstd"
)

func TestMain(m *testing.M) {
	// A process that keeps a file open until told to stop, for the tests of
	// what a refused rename reports.
	if path := os.Getenv("MJ_TEST_HOLD_FILE"); path != "" {
		file, err := os.Open(path)
		if err != nil {
			panic(err)
		}
		marker := os.Getenv("MJ_TEST_HOLD_FILE_MARKER")
		if err := os.WriteFile(marker+".started", nil, 0600); err != nil {
			panic(err)
		}
		for {
			if _, err := os.Stat(marker + ".release"); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		file.Close()
		os.Exit(0)
	}
	// A stand-in Grok Build executable, for the tests that install one on
	// Windows where a shell script cannot be the program.
	if os.Getenv("MJ_TEST_FAKE_GROK") == "1" {
		runtimeDir := os.Getenv("GROK_AGENT_HOST_RUNTIME_DIR")
		switch {
		case len(os.Args) >= 3 && os.Args[1] == "agent-host" && os.Args[2] == "unpack":
			if os.Getenv("GROK_DISABLE_AUTOUPDATER") != "1" || runtimeDir == "" {
				fmt.Fprintln(os.Stderr, "unpack needs GROK_DISABLE_AUTOUPDATER=1 and GROK_AGENT_HOST_RUNTIME_DIR")
				os.Exit(2)
			}
			if err := os.WriteFile(filepath.Join(runtimeDir, "ready"), nil, 0o600); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			os.Exit(0)
		case len(os.Args) >= 3 && os.Args[1] == "agent-host" && os.Args[2] == "warm":
			if os.Getenv("GROK_DISABLE_AUTOUPDATER") != "1" || runtimeDir == "" {
				fmt.Fprintln(os.Stderr, "warm needs GROK_DISABLE_AUTOUPDATER=1 and GROK_AGENT_HOST_RUNTIME_DIR")
				os.Exit(2)
			}
			if _, err := os.Stat(filepath.Join(runtimeDir, "ready")); err != nil {
				fmt.Fprintln(os.Stderr, "warm before unpack:", err)
				os.Exit(2)
			}
			os.Exit(0)
		case len(os.Args) >= 2 && os.Args[1] == "--version":
			fmt.Println("grok " + core.GrokVersion + " (fake) [unified]")
			os.Exit(0)
		}
	}
	if os.Getenv("MJ_TEST_FAKE_NODE") == "1" {
		if len(os.Args) > 2 && os.Args[2] == "ci" {
			if path := os.Getenv("MJ_TEST_INSTALL_COUNTER"); path != "" {
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0666)
				if err != nil {
					panic(err)
				}
				if _, err := f.WriteString("x"); err != nil {
					panic(err)
				}
				f.Close()
			}
			if path := os.Getenv("MJ_TEST_BLOCK_NPM"); path != "" {
				if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0666); err != nil {
					panic(err)
				}
				time.Sleep(time.Hour)
				os.Exit(1)
			}
			pkg := filepath.Join("node_modules", "@brokkai", "codex-acp")
			if err := os.MkdirAll(pkg, 0777); err != nil {
				panic(err)
			}
			if err := os.WriteFile(filepath.Join(pkg, "package.json"), []byte(`{"bin":{"codex-acp":"dist/index.js"}}`), 0666); err != nil {
				panic(err)
			}
			if err := os.MkdirAll(filepath.Join(pkg, "dist"), 0777); err != nil {
				panic(err)
			}
			if err := os.WriteFile(filepath.Join(pkg, "dist", "index.js"), []byte("fake bridge"), 0666); err != nil {
				panic(err)
			}
			dsh := filepath.Join("node_modules", "@brokkai", "dsh-acp")
			if err := os.MkdirAll(filepath.Join(dsh, "bin"), 0777); err != nil {
				panic(err)
			}
			if err := os.WriteFile(filepath.Join(dsh, "package.json"), []byte(`{"bin":{"dsh-acp":"bin/dsh-acp.cjs"}}`), 0666); err != nil {
				panic(err)
			}
			if err := os.WriteFile(filepath.Join(dsh, "bin", "dsh-acp.cjs"), []byte("#!/usr/bin/env node\n"), 0666); err != nil {
				panic(err)
			}
			provider := windowsManagedProvider(".", core.HarnessKindCodex)
			if err := os.MkdirAll(filepath.Dir(provider), 0777); err != nil {
				panic(err)
			}
			exe, err := os.Executable()
			if err != nil {
				panic(err)
			}
			data, err := os.ReadFile(exe)
			if err != nil {
				panic(err)
			}
			if err := os.WriteFile(provider, data, 0777); err != nil {
				panic(err)
			}
			os.Exit(0)
		}
		if len(os.Args) > 2 && os.Args[2] == "install-scripts" {
			fmt.Println(`{"allowScripts":[]}`)
			os.Exit(0)
		}
		if len(os.Args) > 1 && os.Args[1] == "--version" {
			if block := os.Getenv("MJ_TEST_BLOCK_NODE_PROBE"); block != "" {
				if err := os.WriteFile(block+".started", nil, 0600); err != nil {
					panic(err)
				}
				for {
					if _, err := os.Stat(block + ".release"); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			fmt.Println("v" + core.NodeVersion)
		} else if slices.Contains(os.Args, "install-scripts") {
			fmt.Println("[]")
		} else {
			fmt.Println("12.0.0")
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestWindowsNpmUsesManagedNodeWithoutExeInPathext(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows executable semantics")
	}
	t.Setenv("PATHEXT", ".CMD;.BAT")
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	environment["PATHEXT"] = ".CMD;.BAT"
	node, err := installManagedNode(context.Background(), filepath.Join(temp, "node"), environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Release()
	staging := filepath.Join(temp, "staging")
	if err := os.Mkdir(staging, 0700); err != nil {
		t.Fatal(err)
	}
	if err := installNpm(context.Background(), staging, []byte("{}"), []byte("{}"), core.HarnessKindCodex, environment, node); err != nil {
		t.Fatal(err)
	}
}

// This package's tests choose the baked harness root themselves (Rust's
// cfg(test) in baked_harness_store_root).
func init() {
	bakedHarnessRootForTests = true
}

// harnessTestExecutable installs body as an executable stand-in at path.
func harnessTestExecutable(t *testing.T, path, body string) {
	t.Helper()
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(parent, filepath.Base(path), body)
}

func harnessTestCompleteFake(t *testing.T, root string, harness core.HarnessKind, installID, entrypoint string) {
	t.Helper()
	install := filepath.Join(root, installID)
	if err := os.MkdirAll(install, 0o777); err != nil {
		t.Fatal(err)
	}
	harnessTestExecutable(t, filepath.Join(install, entrypoint), "#!/bin/sh\nexit 0\n")
	selected := core.Pin(harness)
	if entrypoint == selected.Entrypoint && selected.CLIEntrypoint != entrypoint {
		harnessTestExecutable(t, filepath.Join(install, selected.CLIEntrypoint), "#!/bin/sh\nexit 0\n")
	}
	if harness == core.HarnessKindGrok {
		// A complete Grok install carries its unpacked runtime.
		if err := os.MkdirAll(filepath.Join(install, "runtime"), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(install, "runtime", "ready"), nil, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	lease, err := openLock(filepath.Join(install, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	body, err := json.MarshalIndent(core.ManagedHarnessManifestForInstall(harness, installID), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWrite(filepath.Join(install, core.ManifestFile), body); err != nil {
		t.Fatal(err)
	}
}

func harnessTestNodeProbeScript(version, executable string) string {
	body, _ := json.Marshal(map[string]string{"version": "v" + version, "execPath": executable})
	return "#!/bin/sh\nprintf '%s\\n' " + core.PosixQuote(string(body)) + "\n"
}

func harnessTestFakeNodeTools(t *testing.T, root, installs string) map[string]string {
	t.Helper()
	bin := filepath.Join(root, "bin")
	harnessTestExecutable(t, filepath.Join(bin, "node"), harnessTestNodeProbeScript(core.NodeVersion, filepath.Join(bin, "node")))
	harnessTestExecutable(t, filepath.Join(bin, "npx"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.6.2; fi\n")
	codex, claude := core.Pin(core.HarnessKindCodex), core.Pin(core.HarnessKindClaude)
	harnessTestExecutable(t, filepath.Join(bin, "npm"), fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo 12.0.0; exit 0; fi
if [ "$1" = install-scripts ]; then printf '{"allowScripts":[]}'; exit 0; fi
printf x >> '%[1]s'
mkdir -p node_modules/.bin
if grep -q 'mjolnir-managed-codex' package.json; then
    bridge=%[3]s
    cli=%[4]s
else
    bridge=%[5]s
    cli=%[6]s
fi
printf '#!/bin/sh\nexit 0\n' > "$bridge.script"
cat > "$cli.script" <<'CLI'
#!/bin/sh
if [ "$1" != --version ]; then exit 2; fi
if [ -n "$MJ_TEST_CLI_PROBES" ]; then printf x >> "$MJ_TEST_CLI_PROBES"; fi
if [ -n "$MJ_TEST_CLI_MISSING_NATIVE" ]; then
    echo 'missing native platform package' >&2
    exit 1
fi
echo 'installed CLI version'
CLI
ln -s '%[2]s' "$bridge"
ln -s '%[2]s' "$cli"
`,
		installs, core.FakeCommandDispatcher(),
		codex.Entrypoint, codex.CLIEntrypoint, claude.Entrypoint, claude.CLIEntrypoint))
	return map[string]string{"PATH": bin + ":/usr/bin:/bin"}
}

// harnessTestCurrentNodePlatform is this machine's key in a runtime.json. A
// test that needs one is skipped on Windows, where the pinned runtimes have
// no artifact yet.
func harnessTestCurrentNodePlatform(t *testing.T) string {
	t.Helper()
	switch harnessPlatformKey() {
	case "linux-x86_64", "linux-aarch64", "macos-x86_64", "macos-aarch64", "windows-x86_64":
		return harnessPlatformKey()
	}
	t.Fatalf("managed Node.js test has no artifact for %s", harnessPlatformKey())
	return ""
}

func harnessTestEnvironmentTarget(t *testing.T) string {
	t.Helper()
	switch harnessTestCurrentNodePlatform(t) {
	case "windows-x86_64":
		return "win-x64"
	case "linux-x86_64":
		return "linux-x64"
	case "linux-aarch64":
		return "linux-arm64"
	case "macos-x86_64":
		return "darwin-x64"
	}
	return "darwin-arm64"
}

// harnessTestMetadata decodes one embedded runtime.json as a mutable tree.
func harnessTestMetadata(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var metadata map[string]any
	if err := json.Unmarshal(data, &metadata); err != nil {
		t.Fatal(err)
	}
	return metadata
}

func harnessTestPlatform(t *testing.T, metadata map[string]any) map[string]any {
	t.Helper()
	platforms := metadata["platforms"].(map[string]any)
	key := harnessTestCurrentNodePlatform(t)
	platform, ok := platforms[key].(map[string]any)
	if !ok {
		platform = map[string]any{}
		platforms[key] = platform
	}
	return platform
}

func harnessTestSHA(t *testing.T, path string) string {
	t.Helper()
	digest, err := harnessFileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

type harnessTarEntry struct {
	name, body, link string
	mode             int64
}

func harnessTestTarGz(t *testing.T, path string, entries []harnessTarEntry) {
	t.Helper()
	var compressed bytes.Buffer
	encoder := gzip.NewWriter(&compressed)
	builder := tar.NewWriter(encoder)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Mode: entry.mode, Size: int64(len(entry.body)), Typeflag: tar.TypeReg, Format: tar.FormatGNU}
		if entry.link != "" {
			header.Typeflag, header.Linkname, header.Size = tar.TypeSymlink, entry.link, 0
		}
		if err := builder.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if entry.link == "" {
			if _, err := builder.Write([]byte(entry.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := builder.Close(); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, compressed.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// harnessTestFakeNodeArchive is the fake Node.js archive plus filler
// one-byte files, so extraction takes long enough for a test to cancel it
// midway.
func harnessTestFakeNodeArchive(t *testing.T, root string, filler int) (string, map[string]any) {
	t.Helper()
	target := harnessTestEnvironmentTarget(t)
	archive := filepath.Join(root, fmt.Sprintf("node-v%s-%s.tar.gz", core.NodeVersion, target))
	folder := fmt.Sprintf("node-v%s-%s", core.NodeVersion, target)
	if runtime.GOOS == "windows" {
		archive = filepath.Join(root, folder+".zip")
		f, err := os.Create(archive)
		if err != nil {
			t.Fatal(err)
		}
		z := zip.NewWriter(f)
		entry, err := z.Create(folder + "/node.exe")
		if err != nil {
			t.Fatal(err)
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		source, err := os.Open(exe)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(entry, source); err != nil {
			t.Fatal(err)
		}
		source.Close()
		for _, name := range []string{"npm-cli.js", "npx-cli.js"} {
			if _, err := z.Create(folder + "/node_modules/npm/bin/" + name); err != nil {
				t.Fatal(err)
			}
		}
		for index := range filler {
			if _, err := z.Create(fmt.Sprintf("%s/lib/filler/%d", folder, index)); err != nil {
				t.Fatal(err)
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		metadata := harnessTestMetadata(t, nodeRuntimeJSON)
		harnessTestPlatform(t, metadata)["sha256"] = harnessTestSHA(t, archive)
		return archive, metadata
	}
	// The installer runs `node`, `npm` and `npx` as soon as it has unpacked
	// them, and no test may exec a file its own process has just written:
	// see `install_fake_command` on ETXTBSY. So every program in the archive
	// is a link that ends at the checked-in dispatcher, and its behaviour is
	// a `.script` beside the name the installer runs, which only `/bin/sh`
	// reads.
	entries := []harnessTarEntry{
		{name: folder + "/bin/node.script", body: fmt.Sprintf("#!/bin/sh\necho v%s\n", core.NodeVersion), mode: 0o644},
		{name: folder + "/bin/npm.script", body: "#!/bin/sh\necho 11.6.2\n", mode: 0o644},
		{name: folder + "/bin/npx.script", body: "#!/bin/sh\necho 11.6.2\n", mode: 0o644},
	}
	dispatcher := core.ScriptOnlyFakeDispatcher()
	// As in a real archive, `npm` and `npx` reach their program through a
	// relative link into `lib`.
	entries = append(entries,
		harnessTarEntry{name: folder + "/bin/node", link: dispatcher, mode: 0o777},
		harnessTarEntry{name: folder + "/lib/node_modules/npm/bin/npm-cli.js", link: dispatcher, mode: 0o777},
		harnessTarEntry{name: folder + "/bin/npm", link: "../lib/node_modules/npm/bin/npm-cli.js", mode: 0o777},
		harnessTarEntry{name: folder + "/bin/npx", link: "../lib/node_modules/npm/bin/npm-cli.js", mode: 0o777},
	)
	for index := range filler {
		entries = append(entries, harnessTarEntry{name: fmt.Sprintf("%s/lib/filler/%d", folder, index), body: "x", mode: 0o644})
	}
	harnessTestTarGz(t, archive, entries)
	metadata := harnessTestMetadata(t, nodeRuntimeJSON)
	harnessTestPlatform(t, metadata)["sha256"] = harnessTestSHA(t, archive)
	return archive, metadata
}

// harnessTestArtifactServer serves body to every request over loopback
// HTTP, which artifact downloads accept only in tests.
func harnessTestArtifactServer(t *testing.T, body []byte) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		// A failed write reaches the client as a short body.
		_, _ = response.Write(body)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func harnessTestFakeNodeServer(t *testing.T, archive, root string) (string, map[string]string) {
	t.Helper()
	tools := filepath.Join(root, "tools")
	if err := os.MkdirAll(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	mirror := harnessTestArtifactServer(t, body)
	return tools, map[string]string{"PATH": tools, "NODEJS_ORG_MIRROR": mirror, "MJ_TEST_FAKE_NODE": "1", "SystemRoot": os.Getenv("SystemRoot")}
}

func harnessTestRunShell(t *testing.T, path string) core.ProcessOutput {
	t.Helper()
	output, err := core.RunWithInput(exec.Command("/bin/sh", path), nil)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func harnessTestNoStaging(t *testing.T, root string) bool {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".install-") {
			return false
		}
	}
	return true
}

func skipHarnessInstallOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("#1792: the pinned harness runtimes have no Windows artifact, so managed harness installation is Unix only")
	}
}

func TestDirectKimiArtifactInstallsThePinnedExecutable(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	body := []byte("#!/bin/sh\necho kimi-fixture\n")
	server := harnessTestArtifactServer(t, body)
	fixture := filepath.Join(temp, "kimi-artifact")
	if err := os.WriteFile(fixture, body, 0o644); err != nil {
		t.Fatal(err)
	}
	metadata := harnessTestMetadata(t, kimiRuntimeJSON)
	harnessTestPlatform(t, metadata)["sha256"] = harnessTestSHA(t, fixture)
	environment := map[string]string{"MJ_TEST_KIMI_ARTIFACT_BASE": server}
	staging := filepath.Join(temp, "staging")
	if err := os.MkdirAll(staging, 0o777); err != nil {
		t.Fatal(err)
	}

	if err := installKimiFromMetadata(context.Background(), staging, environment, metadata); err != nil {
		t.Fatal(err)
	}

	// The installed file was just written by this process, so it runs
	// through `/bin/sh` rather than being exec'd: see InstallFakeCommand on
	// ETXTBSY.
	launcher := filepath.Join(staging, "bin/kimi")
	if !EntrypointIsExecutable(launcher) {
		t.Fatal("launcher not executable")
	}
	output := harnessTestRunShell(t, launcher)
	if !output.Status.Success() || string(output.Stdout) != "kimi-fixture\n" {
		t.Fatalf("%v %q", output.Status, output.Stdout)
	}
}

func TestDirectGrokArtifactInstallsRelocatableLaunchers(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	// The stand-in checks what the installer promises: a private home inside
	// staging, no self-update, and warm only after unpack.
	body := []byte(`#!/bin/sh
set -eu
[ "${GROK_DISABLE_AUTOUPDATER:-}" = 1 ] || { echo "autoupdater not disabled" >&2; exit 2; }
case "${GROK_HOME:-}" in "$(dirname "$GROK_AGENT_HOST_RUNTIME_DIR")"/.grok-home-*) ;; *) echo "GROK_HOME $GROK_HOME is not a private home in staging" >&2; exit 2;; esac
[ "$HOME" = "$GROK_HOME" ] && [ "$USERPROFILE" = "$GROK_HOME" ] || { echo "HOME is not the private home" >&2; exit 2; }
[ -d "$GROK_HOME" ] || { echo "private home is missing" >&2; exit 2; }
if [ "$1 $2" = "agent-host unpack" ]; then : > "$GROK_AGENT_HOST_RUNTIME_DIR/ready"; exit 0; fi
if [ "$1 $2" = "agent-host warm" ]; then [ -f "$GROK_AGENT_HOST_RUNTIME_DIR/ready" ] || exit 3; exit 0; fi
echo grok-fixture
`)
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		t.Fatal(err)
	}
	compressed := encoder.EncodeAll(body, nil)
	server := harnessTestArtifactServer(t, compressed)
	fixture := filepath.Join(temp, "grok-artifact.zst")
	if err := os.WriteFile(fixture, compressed, 0o644); err != nil {
		t.Fatal(err)
	}
	metadata := harnessTestMetadata(t, grokRuntimeJSON)
	harnessTestPlatform(t, metadata)["sha256"] = harnessTestSHA(t, fixture)
	environment := map[string]string{"MJ_TEST_GROK_ARTIFACT_BASE": server, "PATH": os.Getenv("PATH")}
	staging := filepath.Join(temp, "staging")
	relocated := filepath.Join(temp, "relocated")
	if err := os.MkdirAll(staging, 0o777); err != nil {
		t.Fatal(err)
	}

	if err := installGrokFromMetadata(context.Background(), staging, environment, metadata); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staging, relocated); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(relocated, "bin", "grok")
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || !EntrypointIsExecutable(path) {
		t.Fatalf("grok %v", err)
	}
	if _, err := os.Lstat(filepath.Join(relocated, "bin", "agent")); !os.IsNotExist(err) {
		t.Fatalf("Grok 2.0 has one executable, but bin/agent exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(relocated, "runtime", "ready")); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(relocated, ".grok-home-*")); len(left) != 0 {
		t.Fatalf("install scratch home left behind: %q", left)
	}
	if err := validateEntrypoint(relocated, core.Pin(core.HarnessKindGrok), core.HarnessKindGrok); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, body) {
		t.Fatalf("extracted executable differs: %v", err)
	}
	runtimeDir := filepath.Join(relocated, "runtime")
	emptied := filepath.Join(temp, "runtime-emptied")
	if err := os.Rename(runtimeDir, emptied); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(runtimeDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := validateEntrypoint(relocated, core.Pin(core.HarnessKindGrok), core.HarnessKindGrok); err == nil || !strings.Contains(err.Error(), "runtime") {
		t.Fatalf("an empty runtime directory must fail validation: %v", err)
	}
	if err := os.Remove(runtimeDir); err != nil {
		t.Fatal(err)
	}
	if err := validateEntrypoint(relocated, core.Pin(core.HarnessKindGrok), core.HarnessKindGrok); err == nil || !strings.Contains(err.Error(), "runtime") {
		t.Fatalf("a missing runtime directory must fail validation: %v", err)
	}
}

func TestAntigravityArchiveIsVerifiedBeforeExtractingTheNativeEntrypoint(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	archive := filepath.Join(temp, "fixture.tar.gz")
	harnessTestTarGz(t, archive, []harnessTarEntry{{name: "antigravity", body: "#!/bin/sh\nprintf 'agy-fixture\\n'\n", mode: 0o755}})
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	server := harnessTestArtifactServer(t, data)
	metadata := harnessTestMetadata(t, antigravityRuntimeJSON)
	platform := harnessTestPlatform(t, metadata)
	platform["url"] = server
	platform["sha256"] = harnessTestSHA(t, archive)
	staging := filepath.Join(temp, "install")
	if err := os.Mkdir(staging, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := installAntigravityFromMetadata(context.Background(), staging, map[string]string{}, metadata); err != nil {
		t.Fatal(err)
	}
	// Just extracted by this process, so it runs through `/bin/sh` rather
	// than being exec'd: see InstallFakeCommand on ETXTBSY.
	entrypoint := filepath.Join(staging, "bin/agy")
	if !EntrypointIsExecutable(entrypoint) {
		t.Fatal("entrypoint not executable")
	}
	output := harnessTestRunShell(t, entrypoint)
	if !output.Status.Success() || string(output.Stdout) != "agy-fixture\n" {
		t.Fatalf("%v %q", output.Status, output.Stdout)
	}
	failed := filepath.Join(temp, "failed")
	if err := os.Mkdir(failed, 0o777); err != nil {
		t.Fatal(err)
	}
	platform["sha256"] = strings.Repeat("0", 64)
	err = installAntigravityFromMetadata(context.Background(), failed, map[string]string{}, metadata)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatal(err)
	}
	for _, leftover := range []string{"agy.tar.gz", "bin/agy"} {
		if _, err := os.Lstat(filepath.Join(failed, leftover)); err == nil {
			t.Fatalf("%s left behind", leftover)
		}
	}
}

// The pinned Linux build needs glibc. On a target without its loader the kernel
// answers ENOENT for a file that exists, as it does for this fixture.
func TestAntigravityThatCannotRunOnTheTargetIsNotPublished(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only the Linux build depends on the target's C library")
	}
	temp := t.TempDir()
	archive := filepath.Join(temp, "fixture.tar.gz")
	harnessTestTarGz(t, archive, []harnessTarEntry{{name: "antigravity", body: "#!/missing/ld-linux.so\n", mode: 0o755}})
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	metadata := harnessTestMetadata(t, antigravityRuntimeJSON)
	platform := harnessTestPlatform(t, metadata)
	platform["url"] = harnessTestArtifactServer(t, data)
	platform["sha256"] = harnessTestSHA(t, archive)
	pinned := antigravityRuntimeJSON
	t.Cleanup(func() { antigravityRuntimeJSON = pinned })
	if antigravityRuntimeJSON, err = json.Marshal(metadata); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(temp, "cache")
	environment := map[string]string{"HOME": temp, "XDG_CACHE_HOME": cache, "MJ_ANTIGRAVITY_HOME": filepath.Join(temp, "login")}
	policy := core.ExecutionPolicyConfiguredApprovals
	command, args := core.FallbackLaunch(core.HarnessKindAntigravity, policy)
	_, err = Locate(context.Background(), core.HarnessRuntimePolicyManaged, core.HarnessKindAntigravity, policy, command, args, environment)
	if err == nil || !strings.Contains(err.Error(), "needs glibc 2.26 or later") {
		t.Fatalf("the error does not name the requirement: %v", err)
	}
	install := filepath.Join(cache, "mjolnir/harnesses/antigravity", core.Pin(core.HarnessKindAntigravity).InstallID)
	if _, err := os.Lstat(install); !os.IsNotExist(err) {
		t.Fatalf("published an install that cannot run: %v", err)
	}
}

// Hard-won: #1520: Antigravity bypassed managed preparation and failed on empty targets.
func TestAntigravityRuntimePoliciesResolveOnePinnedCLIAndPreserveTheAccount(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	home := filepath.Join(temp, "account with spaces")
	cache := filepath.Join(temp, "cache")
	root := filepath.Join(cache, "mjolnir/harnesses/antigravity")
	selected := core.Pin(core.HarnessKindAntigravity)
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	harnessTestCompleteFake(t, root, core.HarnessKindAntigravity, selected.InstallID, selected.Entrypoint)
	managedPath := filepath.Join(root, selected.InstallID, selected.Entrypoint)
	tools := filepath.Join(temp, "tools")
	if err := os.Mkdir(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{
		"HOME":                temp,
		"XDG_CACHE_HOME":      cache,
		"PATH":                tools,
		"MJ_ANTIGRAVITY_HOME": home,
	}
	policy := core.ExecutionPolicyUnconstrained
	command, args := core.FallbackLaunch(core.HarnessKindAntigravity, policy)
	resolve := func(runtimePolicy core.HarnessRuntimePolicy) (Located, error) {
		return Locate(context.Background(), runtimePolicy, core.HarnessKindAntigravity, policy, command, args, environment)
	}
	missing, err := resolve(core.HarnessRuntimePolicyAmbient)
	if err != nil {
		t.Fatal(err)
	}
	if missing.Command != managedPath || missing.Managed == nil {
		t.Fatalf("missing: %q %v", missing.Command, missing.Managed)
	}
	if missing.Environment["AGY_CLI_DISABLE_AUTO_UPDATE"] != "true" {
		t.Fatal("auto update not disabled")
	}
	gemini := false
	for index := 0; index+1 < len(missing.Args); index++ {
		if missing.Args[index] == "--gemini-dir" && missing.Args[index+1] == home {
			gemini = true
		}
	}
	if !gemini || !slices.Contains(missing.Args, "--dangerously-skip-permissions") {
		t.Fatalf("args %q", missing.Args)
	}
	missing.Managed.Release()
	ambient := filepath.Join(tools, "agy")
	// Lookup canonicalizes executable symlinks; use a real script rather
	// than the shared fake-command dispatcher's symlink.
	if err := os.WriteFile(ambient, []byte(fmt.Sprintf("#!/bin/sh\n[ \"$AGY_CLI_DISABLE_AUTO_UPDATE\" = true ] || exit 23\necho %s\n", core.AntigravityVersion)), 0o755); err != nil {
		t.Fatal(err)
	}
	matching, err := resolve(core.HarnessRuntimePolicyAmbient)
	if err != nil {
		t.Fatal(err)
	}
	// Canonical, like the lookup: macOS keeps temporary directories under
	// the /var -> /private/var link.
	canonical, err := core.Canonicalize(ambient)
	if err != nil {
		t.Fatal(err)
	}
	if matching.Command != canonical || matching.Managed != nil {
		t.Fatalf("matching %q %v", matching.Command, matching.Managed)
	}
	managed, err := resolve(core.HarnessRuntimePolicyManaged)
	if err != nil || managed.Command != managedPath {
		t.Fatalf("managed %q %v", managed.Command, err)
	}
	managed.Managed.Release()
	if err := os.WriteFile(ambient, []byte("#!/bin/sh\necho 0.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stale, err := resolve(core.HarnessRuntimePolicyAmbient)
	if err != nil || stale.Command != managedPath {
		t.Fatalf("stale %q %v", stale.Command, err)
	}
	stale.Managed.Release()
	if _, err := resolve(core.HarnessRuntimePolicyImage); err == nil || !strings.Contains(err.Error(), "image must provide agy") {
		t.Fatal(err)
	}
	custom, err := Locate(context.Background(), core.HarnessRuntimePolicyManaged, core.HarnessKindAntigravity, policy, "/custom/agy", nil, environment)
	if err != nil || custom.Command != "/custom/agy" || custom.Managed != nil {
		t.Fatalf("custom %q %v", custom.Command, err)
	}
}

// Grok 2.0 needs its unpacked runtime beside the executable, and a stale
// 1.0 program on PATH must not be reused.
func TestGrokRuntimePolicySelectsAmbientManagedAndImage(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	root := filepath.Join(cache, "mjolnir/harnesses/grok")
	selected := core.Pin(core.HarnessKindGrok)
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	harnessTestCompleteFake(t, root, core.HarnessKindGrok, selected.InstallID, selected.Entrypoint)
	managedInstall := filepath.Join(root, selected.InstallID)
	managedPath := filepath.Join(managedInstall, selected.Entrypoint)
	tools := filepath.Join(temp, "baked", "bin")
	if err := os.MkdirAll(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{"HOME": temp, "XDG_CACHE_HOME": cache, "PATH": tools}
	policy := core.ExecutionPolicyUnconstrained
	command, args := core.FallbackLaunch(core.HarnessKindGrok, policy)
	resolve := func(runtimePolicy core.HarnessRuntimePolicy, environment map[string]string) (Located, error) {
		return Locate(context.Background(), runtimePolicy, core.HarnessKindGrok, policy, command, args, environment)
	}
	// Lookup canonicalizes executable symlinks, so these are real scripts.
	ambient := filepath.Join(tools, "grok")
	writeVersion := func(version string) {
		t.Helper()
		body := "#!/bin/sh\n[ \"$GROK_DISABLE_AUTOUPDATER\" = 1 ] || exit 23\necho 'grok " + version + " (test) [unified]'\n"
		if err := os.WriteFile(ambient, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeVersion(core.GrokVersion)
	canonical, err := core.Canonicalize(ambient)
	if err != nil {
		t.Fatal(err)
	}

	matching, err := resolve(core.HarnessRuntimePolicyAmbient, environment)
	if err != nil {
		t.Fatal(err)
	}
	if matching.Command != canonical || matching.Managed != nil {
		t.Fatalf("matching %q %v", matching.Command, matching.Managed)
	}
	if matching.Environment["GROK_DISABLE_AUTOUPDATER"] != "1" {
		t.Fatal("auto update not disabled")
	}
	if dir, ok := matching.Environment["GROK_AGENT_HOST_RUNTIME_DIR"]; ok {
		t.Fatalf("no sibling runtime exists, but %q was named", dir)
	}
	// A runtime unpacked beside the program is named, so the program
	// does not unpack into the user's home.
	siblingRuntime := filepath.Join(filepath.Dir(filepath.Dir(canonical)), "runtime")
	if err := os.MkdirAll(siblingRuntime, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingRuntime, "ready"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	withRuntime, err := resolve(core.HarnessRuntimePolicyAmbient, environment)
	if err != nil {
		t.Fatal(err)
	}
	if withRuntime.Environment["GROK_AGENT_HOST_RUNTIME_DIR"] != siblingRuntime {
		t.Fatalf("runtime %q, want %q", withRuntime.Environment["GROK_AGENT_HOST_RUNTIME_DIR"], siblingRuntime)
	}

	managed, err := resolve(core.HarnessRuntimePolicyManaged, environment)
	if err != nil || managed.Command != managedPath {
		t.Fatalf("managed %q %v", managed.Command, err)
	}
	if managed.Environment["GROK_AGENT_HOST_RUNTIME_DIR"] != filepath.Join(managedInstall, "runtime") || managed.Environment["GROK_DISABLE_AUTOUPDATER"] != "1" {
		t.Fatalf("managed environment %v", managed.Environment)
	}
	managed.Managed.Release()

	writeVersion("1.0.112")
	stale, err := resolve(core.HarnessRuntimePolicyAmbient, environment)
	if err != nil || stale.Command != managedPath || stale.Managed == nil {
		t.Fatalf("stale %q %v", stale.Command, err)
	}
	stale.Managed.Release()
	if _, err := resolve(core.HarnessRuntimePolicyImage, environment); err == nil || !strings.Contains(err.Error(), "image must provide grok "+core.GrokVersion) {
		t.Fatalf("image accepted a stale Grok: %v", err)
	}

	// The image's Grok names the runtime baked beside it, unless the
	// environment already names one.
	writeVersion(core.GrokVersion)
	image, err := resolve(core.HarnessRuntimePolicyImage, environment)
	if err != nil {
		t.Fatal(err)
	}
	if image.Managed != nil || image.Command != canonical || image.Environment["GROK_AGENT_HOST_RUNTIME_DIR"] != siblingRuntime || image.Environment["GROK_DISABLE_AUTOUPDATER"] != "1" {
		t.Fatalf("image %q %v", image.Command, image.Environment)
	}
	named := maps2Clone(environment)
	named["GROK_AGENT_HOST_RUNTIME_DIR"] = filepath.Join(temp, "elsewhere")
	image, err = resolve(core.HarnessRuntimePolicyImage, named)
	if err != nil {
		t.Fatal(err)
	}
	if dir, ok := image.Environment["GROK_AGENT_HOST_RUNTIME_DIR"]; ok {
		t.Fatalf("the environment's runtime directory was overridden by %q", dir)
	}

	custom, err := Locate(context.Background(), core.HarnessRuntimePolicyAmbient, core.HarnessKindGrok, policy, "/custom/grok", []string{"agent", "stdio"}, environment)
	if err != nil || custom.Command != "/custom/grok" || custom.Managed != nil {
		t.Fatalf("custom %q %v", custom.Command, err)
	}
}

func TestArchiveExtractionSelectsOnlyTheExpectedRegularFile(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	archive := filepath.Join(temp, "opencode.tgz")
	harnessTestTarGz(t, archive, []harnessTarEntry{
		{name: "package/bin/opencode", body: "#!/bin/sh\necho ok\n", mode: 0o755},
		{name: "package/unrelated", body: "must not be extracted\n", mode: 0o755},
	})
	destination := filepath.Join(temp, "opencode")

	if err := extractArchiveFile(context.Background(), archive, "package/bin/opencode", destination); err != nil {
		t.Fatal(err)
	}

	if data, err := os.ReadFile(destination); err != nil || string(data) != "#!/bin/sh\necho ok\n" {
		t.Fatalf("%q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(temp, "package/unrelated")); err == nil {
		t.Fatal("unrelated entry extracted")
	}
}

func TestLinkRelocationPreservesRelativeAndExternalLinksWithoutFollowingThem(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	root := filepath.Join(temp, "staging")
	harnessTestExecutable(t, filepath.Join(root, "bin/tool"), "#!/bin/sh\nexit 0\n")
	external := filepath.Join(temp, "external")
	if err := os.Mkdir(external, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, link := range [][2]string{
		{"tool", filepath.Join(root, "bin/relative")},
		{external, filepath.Join(root, "external")},
		{filepath.Join(root, "bin/tool"), filepath.Join(external, "untouched")},
	} {
		if err := os.Symlink(link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := relativizeInternalLinks(root, root); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][2]string{
		{filepath.Join(root, "bin/relative"), "tool"},
		{filepath.Join(root, "external"), external},
		{filepath.Join(external, "untouched"), filepath.Join(root, "bin/tool")},
	} {
		if target, err := os.Readlink(want[0]); err != nil || target != want[1] {
			t.Fatalf("%s -> %q (%v), want %q", want[0], target, err, want[1])
		}
	}
}

func TestInvalidInstallIsNotRemovedWhileLeased(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	selected := core.Pin(core.HarnessKindGrok)
	install := filepath.Join(cache, "grok", selected.InstallID)
	harnessTestCompleteFake(t, filepath.Join(cache, "grok"), core.HarnessKindGrok, selected.InstallID, "bin/grok")
	lease, err := AcquireSupervisorLease(filepath.Join(install, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Drop()
	if err := os.Remove(filepath.Join(install, "bin/grok")); err != nil {
		t.Fatal(err)
	}
	_, err = resolveAt(cache, core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "repair deferred") {
		t.Fatal(err)
	}
	if _, err := os.Stat(install); err != nil {
		t.Fatal("leased install removed")
	}
}

func TestPendingInstallScriptsNamesPackagesNpmBlocked(t *testing.T) {
	// Recorded from npm 12.0.2, which blocks dependency install scripts
	// unless the root package lists them in allowScripts.
	recorded := `{"allowScripts":[{"name":"esbuild","changes":[{"key":"esbuild@0.25.0","change":"pending"}]}]}`
	if got, err := pendingInstallScripts(recorded); err != nil || !slices.Equal(got, []string{"esbuild@0.25.0"}) {
		t.Fatalf("%q %v", got, err)
	}
	if got, err := pendingInstallScripts(`{"allowScripts":[]}`); err != nil || len(got) != 0 {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := pendingInstallScripts("not json"); err == nil {
		t.Fatal("not json accepted")
	}
}

func TestNodePinMatchesRuntimeMetadata(t *testing.T) {
	metadata := harnessTestMetadata(t, nodeRuntimeJSON)
	if metadata["version"] != core.NodeVersion {
		t.Fatalf("version %v", metadata["version"])
	}
}

func TestKimiPinMatchesRuntimeMetadata(t *testing.T) {
	metadata := harnessTestMetadata(t, kimiRuntimeJSON)
	if metadata["version"] != core.KimiVersion {
		t.Fatalf("version %v", metadata["version"])
	}
	if _, ok := harnessTestPlatform(t, metadata)["sha256"].(string); !ok {
		t.Fatal("no sha256")
	}
}

func TestGrokPinMatchesRuntimeMetadata(t *testing.T) {
	metadata := harnessTestMetadata(t, grokRuntimeJSON)
	if metadata["version"] != core.GrokVersion {
		t.Fatalf("version %v", metadata["version"])
	}
	if _, ok := harnessTestPlatform(t, metadata)["sha256"].(string); !ok {
		t.Fatal("no sha256")
	}
}

func TestNodeDownloadUsesAValidatedHTTPSMirror(t *testing.T) {
	file := fmt.Sprintf("node-v%s-linux-x64.tar.gz", core.NodeVersion)
	check := func(environment map[string]string, want string) {
		t.Helper()
		got, err := nodeDistributionURL(environment, file)
		if err != nil || got != want {
			t.Fatalf("%q %v, want %q", got, err, want)
		}
	}
	check(map[string]string{}, fmt.Sprintf("https://nodejs.org/dist/v%s/%s", core.NodeVersion, file))
	check(map[string]string{"NVM_NODEJS_ORG_MIRROR": "https://mirror.example/node/"},
		fmt.Sprintf("https://mirror.example/node/v%s/%s", core.NodeVersion, file))
	// An explicitly empty NODEJS_ORG_MIRROR clears the inherited NVM one.
	check(map[string]string{"NODEJS_ORG_MIRROR": "", "NVM_NODEJS_ORG_MIRROR": "https://nvm.example/node"},
		fmt.Sprintf("https://nodejs.org/dist/v%s/%s", core.NodeVersion, file))
	check(map[string]string{"NVM_NODEJS_ORG_MIRROR": "https://nvm.example/node", "NODEJS_ORG_MIRROR": "https://mjolnir.example/node/"},
		fmt.Sprintf("https://mjolnir.example/node/v%s/%s", core.NodeVersion, file))

	for _, mirror := range []string{
		"http://mirror.example/node",
		"https://user:secret@mirror.example/node",
		"https://mirror.example/node?token=secret",
		"http://user:secret@mirror.example/node",
		"not a url secret",
		"user:secret@mirror.example/node",
	} {
		_, err := nodeDistributionURL(map[string]string{"NODEJS_ORG_MIRROR": mirror}, file)
		if err == nil {
			t.Fatalf("%q was accepted", mirror)
		}
		// The daemon logs this error, so it must not echo the secret.
		if message := err.Error(); !strings.Contains(message, "NODEJS_ORG_MIRROR") || strings.Contains(message, "secret") {
			t.Fatal(message)
		}
	}
}

func TestLinuxNodeArtifactRequiresItsProgramInterpreter(t *testing.T) {
	metadata := harnessTestMetadata(t, nodeRuntimeJSON)
	platform := map[string]any{}
	for key, value := range harnessTestPlatform(t, metadata) {
		platform[key] = value
	}
	platform["interpreter"] = "/definitely/missing/mjolnir-node-program-interpreter"
	err := ensureNodeArtifactPlatform(platform)
	if err == nil || !strings.Contains(err.Error(), "required program interpreter") || !strings.Contains(err.Error(), "Install a supported Node.js") {
		t.Fatal(err)
	}
}

func TestMusePinMatchesRuntimeMetadata(t *testing.T) {
	metadata := harnessTestMetadata(t, museRuntimeJSON)
	if metadata["muse_version"] != core.MuseVersion {
		t.Fatalf("muse_version %v", metadata["muse_version"])
	}
	bridge, ok := core.NpmBridgeFor(core.HarnessKindMuse)
	if !ok {
		t.Fatal("Muse installs its adapter from npm")
	}
	if bridge.Package != core.MuseACPPackage || bridge.Version != core.MuseACPVersion {
		t.Fatalf("bridge %+v", bridge)
	}
	selected := core.Pin(core.HarnessKindMuse)
	if selected.InstallID != fmt.Sprintf("muse-acp-%s_muse-%s", core.MuseACPVersion, core.MuseVersion) {
		t.Fatalf("install id %q", selected.InstallID)
	}
	if selected.DisplayVersion != fmt.Sprintf("muse-acp %s + Muse Code %s", core.MuseACPVersion, core.MuseVersion) {
		t.Fatalf("display %q", selected.DisplayVersion)
	}
	native := core.Pin(core.HarnessKindMuseNative)
	if native.InstallID != fmt.Sprintf("muse-native-%s", core.MuseVersion) {
		t.Fatalf("the native adapter installs only the pinned Muse binary: %q", native.InstallID)
	}
	if native.DisplayVersion != fmt.Sprintf("Muse Code %s (native ACP)", core.MuseVersion) {
		t.Fatalf("display %q", native.DisplayVersion)
	}
	if native.Entrypoint != "bin/muse" || native.CLIEntrypoint != "bin/muse" {
		t.Fatalf("%+v", native)
	}
	if _, ok := core.NpmBridgeFor(core.HarnessKindMuseNative); ok {
		t.Fatal("the native adapter has no npm bridge")
	}
}

func TestChecksumFailureRemovesTheDownloadedArtifact(t *testing.T) {
	temp := t.TempDir()
	server := harnessTestArtifactServer(t, []byte("corrupted"))
	output := filepath.Join(temp, "download")
	err := downloadVerified(server+"/muse", output, strings.Repeat("0", 64), map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatal(err)
	}
	if _, err := os.Stat(output); err == nil {
		t.Fatal("artifact left behind")
	}
}

func TestAmbientNativeLaunchesUseTargetToolsAndKeepCustomCommands(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	tools := t.TempDir()
	for _, command := range []string{"kimi", "opencode", "muse", "copilot", "vibe-acp"} {
		core.InstallFakeCommand(tools, command, "#!/bin/sh\nexit 0\n")
	}
	// Grok's ambient launch checks the version, and lookup canonicalizes, so
	// this is a real script and not the shared dispatcher's symlink.
	grok := filepath.Join(tools, "grok")
	if err := os.WriteFile(grok, []byte("#!/bin/sh\necho 'grok "+core.GrokVersion+" (test) [unified]'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	canonicalGrok, err := core.Canonicalize(grok)
	if err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{"PATH": tools}
	for _, harness := range []core.HarnessKind{core.HarnessKindKimi, core.HarnessKindGrok, core.HarnessKindOpenCode, core.HarnessKindMuseNative, core.HarnessKindCopilot} {
		if ok, err := targetNativeHarnessIsAvailable(harness, environment); err != nil || !ok {
			t.Fatalf("%s should reuse its target-provided executable: %v", harness.DisplayName(), err)
		}
		if ok, err := targetNativeHarnessIsAvailable(harness, map[string]string{}); err != nil || ok {
			t.Fatalf("%s should fall back when its executable is absent: %v", harness.DisplayName(), err)
		}
		command, args := core.FallbackLaunch(harness, core.ExecutionPolicyUnconstrained)
		located, err := Locate(context.Background(), core.HarnessRuntimePolicyAmbient, harness, core.ExecutionPolicyUnconstrained, command, args, environment)
		if err != nil {
			t.Fatal(err)
		}
		// A matching ambient Grok is named by its path, the others by the
		// built-in launch script.
		want := command
		if harness == core.HarnessKindGrok {
			want = canonicalGrok
		}
		if located.Managed != nil || located.Command != want {
			t.Fatalf("%s: %q", harness.DisplayName(), located.Command)
		}
	}
	if ok, err := targetNativeHarnessIsAvailable(core.HarnessKindVibe, environment); err != nil || ok {
		t.Fatalf("Vibe must use the managed pin even with vibe-acp on PATH: %v", err)
	}
	for _, c := range []struct {
		harness core.HarnessKind
		command string
		args    []string
	}{
		{core.HarnessKindKimi, "/opt/custom-kimi", []string{}},
		{core.HarnessKindDsh, "sh", []string{"-c", "exec custom-dsh"}},
	} {
		located, err := Locate(context.Background(), core.HarnessRuntimePolicyAmbient, c.harness, core.ExecutionPolicyUnconstrained, c.command, c.args, map[string]string{})
		if err != nil {
			t.Fatal(err)
		}
		if located.Managed != nil || located.Command != c.command || !slices.Equal(located.Args, c.args) {
			t.Fatalf("%s's launch must be kept as given", c.harness.DisplayName())
		}
	}
}

// Hard-won: #1477: upgrading a retained container's worker left its older Claude bridge in use.
func TestManagedNativeMuseRunsThePinnedBinaryWithAcpArgs(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cacheHome := filepath.Join(temp, "cache")
	cache, err := core.ManagedHarnessCacheRoot(map[string]string{"XDG_CACHE_HOME": cacheHome, "LocalAppData": cacheHome})
	if err != nil {
		t.Fatal(err)
	}
	selected := core.Pin(core.HarnessKindMuseNative)
	harnessTestCompleteFake(t, filepath.Join(cache, core.HarnessKindMuseNative.ID()), core.HarnessKindMuseNative, selected.InstallID, selected.Entrypoint)
	environment := map[string]string{
		"XDG_CACHE_HOME": cacheHome,
		"HOME":           filepath.Join(temp, "home"),
	}
	managed, err := resolveAtAsync(context.Background(), cache, core.HarnessKindMuseNative, core.ExecutionPolicyConfiguredApprovals, environment)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()
	install := filepath.Join(cache, core.HarnessKindMuseNative.ID(), selected.InstallID)
	if managed.Command != filepath.Join(install, "bin/muse") {
		t.Fatalf("command %q", managed.Command)
	}
	if !slices.Equal(managed.Args, []string{"acp", "--trust-workspace"}) {
		t.Fatalf("args %q", managed.Args)
	}
	if _, ok := managed.Environment["MUSE_CLI"]; ok {
		t.Fatal("the native adapter runs the executable directly, not through muse-acp")
	}
}

func TestAnOlderContainerClaudeBridgeSelectsTheManagedPinWithoutReplacingIt(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cacheHome := filepath.Join(temp, "cache")
	cache, err := core.ManagedHarnessCacheRoot(map[string]string{"XDG_CACHE_HOME": cacheHome, "LocalAppData": cacheHome})
	if err != nil {
		t.Fatal(err)
	}
	selected := core.Pin(core.HarnessKindClaude)
	root := filepath.Join(cache, core.HarnessKindClaude.ID())
	harnessTestCompleteFake(t, root, core.HarnessKindClaude, selected.InstallID, selected.Entrypoint)
	install := filepath.Join(root, selected.InstallID)
	environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "unused"))
	environment["XDG_CACHE_HOME"] = cacheHome
	environment["HOME"] = temp
	imageBridge := filepath.Join(temp, "bin/claude-agent-acp")
	probe, err := filepath.Abs(filepath.Join("testdata", "harness_install", "bridge-version.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(probe, imageBridge); err != nil {
		t.Fatal(err)
	}
	environment["MJ_TEST_BRIDGE_VERSION"] = "0.99.0"
	command, args := core.FallbackLaunch(core.HarnessKindClaude, core.ExecutionPolicyConfiguredApprovals)
	located, err := Locate(context.Background(), core.HarnessRuntimePolicyAmbient, core.HarnessKindClaude, core.ExecutionPolicyConfiguredApprovals, command, args, environment)
	if err != nil {
		t.Fatal(err)
	}
	if located.Managed == nil || located.Command != filepath.Join(install, selected.Entrypoint) {
		t.Fatalf("located %q", located.Command)
	}
	if located.Environment["CLAUDE_CODE_EXECUTABLE"] != filepath.Join(install, selected.CLIEntrypoint) {
		t.Fatalf("executable %q", located.Environment["CLAUDE_CODE_EXECUTABLE"])
	}
	if target, err := os.Readlink(imageBridge); err != nil || target != probe {
		t.Fatalf("image bridge replaced: %q %v", target, err)
	}
	located.Managed.Release()

	bridge, _ := core.NpmBridgeFor(core.HarnessKindClaude)
	environment["MJ_TEST_BRIDGE_VERSION"] = bridge.Version
	located, err = Locate(context.Background(), core.HarnessRuntimePolicyAmbient, core.HarnessKindClaude, core.ExecutionPolicyConfiguredApprovals, command, args, environment)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := core.Canonicalize(imageBridge)
	if err != nil {
		t.Fatal(err)
	}
	if located.Managed != nil || located.Command != canonical {
		t.Fatalf("located %q", located.Command)
	}
}

// Hard-won: #1392: an ambient bridge selected from PATH could fail to spawn with ENOENT.
func TestAnUnspawnableAmbientBridgeSelectsTheManagedPin(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cacheHome := filepath.Join(temp, "cache")
	cache, err := core.ManagedHarnessCacheRoot(map[string]string{"XDG_CACHE_HOME": cacheHome, "LocalAppData": cacheHome})
	if err != nil {
		t.Fatal(err)
	}
	installs := filepath.Join(temp, "installs")
	environment := harnessTestFakeNodeTools(t, temp, installs)
	environment["XDG_CACHE_HOME"] = cacheHome
	environment["HOME"] = filepath.Join(temp, "absent-home")
	harness := core.HarnessKindCodex
	bridge, _ := core.NpmBridgeFor(harness)
	environment["MJ_TEST_BRIDGE_VERSION"] = bridge.Package + " " + bridge.Version
	approvals := core.ExecutionPolicyConfiguredApprovals
	command, args := core.FallbackLaunch(harness, approvals)
	launcher := filepath.Join(temp, "bin/codex-acp")
	fixtures, err := filepath.Abs(filepath.Join("testdata", "harness_install"))
	if err != nil {
		t.Fatal(err)
	}
	locate := func(policy core.HarnessRuntimePolicy) (Located, error) {
		return Locate(context.Background(), policy, harness, approvals, command, args, environment)
	}

	if err := os.Symlink(filepath.Join(fixtures, "bridge-version.sh"), launcher); err != nil {
		t.Fatal(err)
	}
	harnessTestExecutable(t, filepath.Join(temp, "bin/codex"), "#!/bin/sh\nexit 0\n")
	located, err := locate(core.HarnessRuntimePolicyImage)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := core.Canonicalize(launcher)
	if err != nil {
		t.Fatal(err)
	}
	if located.Command != canonical {
		t.Fatalf("located %q, want %q", located.Command, canonical)
	}

	if err := os.Remove(launcher); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(fixtures, "bridge-missing-interpreter.sh"), launcher); err != nil {
		t.Fatal(err)
	}
	_, err = locate(core.HarnessRuntimePolicyImage)
	if err == nil {
		t.Fatal("an image bridge that cannot start must be an error")
	}
	var cause syscall.Errno
	if !errors.As(err, &cause) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("not a NotFound cause: %v", err)
	}
	message := err.Error()
	canonical, err = core.Canonicalize(launcher)
	if err != nil {
		t.Fatal(err)
	}
	for _, detail := range []string{canonical, "working directory /:", cause.Error()} {
		if !strings.Contains(message, detail) {
			t.Fatalf("%q missing from %s", detail, message)
		}
	}
	if _, err := os.Stat(cache); err == nil {
		t.Fatal("the image source must not create a managed cache")
	}

	located, err = locate(core.HarnessRuntimePolicyAmbient)
	if err != nil {
		t.Fatal(err)
	}
	if located.Managed == nil {
		t.Fatal("an unspawnable ambient bridge must select the managed pin")
	}
	defer located.Managed.Release()
	install := core.ManagedHarnessInstallDir(cache, harness)
	if want := filepath.Join(install, core.Pin(harness).Entrypoint); located.Command != want {
		t.Fatalf("located %q, want %q", located.Command, want)
	}
	if body, err := os.ReadFile(installs); err != nil || string(body) != "x" {
		t.Fatalf("installs %q %v", body, err)
	}
}

// The daemon container's only harness source is its image: a missing program
// is an error naming the image, a complete image is used as is, and neither
// case touches a managed cache under `HOME`.
func TestImageHarnessesNeverFallBackToAManagedInstall(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	home := t.TempDir()
	tools := t.TempDir()
	core.InstallFakeCommand(tools, "node", harnessTestNodeProbeScript(core.NodeVersion, filepath.Join(tools, "node")))
	core.InstallFakeCommand(tools, "npm", "#!/bin/sh\nexit 0\n")
	core.InstallFakeCommand(tools, "npx", "#!/bin/sh\nexit 0\n")
	environment := func(path string) map[string]string {
		return map[string]string{"HOME": home, "PATH": path, "MJ_ANTIGRAVITY_HOME": home, "DSH_ACP_DATA_DIR": home}
	}
	for _, harness := range core.HarnessKindAll {
		command, args := core.FallbackLaunch(harness, core.ExecutionPolicyUnconstrained)
		_, err := Locate(context.Background(), core.HarnessRuntimePolicyImage, harness, core.ExecutionPolicyUnconstrained, command, args, environment(tools))
		if err == nil || !strings.Contains(err.Error(), "the daemon's image does not provide") {
			t.Fatalf("%s: %v", harness.DisplayName(), err)
		}
	}
	codex, _ := core.NpmBridgeFor(core.HarnessKindCodex)
	versions := map[string]string{
		"agy":              core.AntigravityVersion,
		"grok":             "grok " + core.GrokVersion + " (test) [unified]",
		"codex-acp":        codex.Package + " " + codex.Version,
		"claude-agent-acp": core.ClaudeACPVersion,
		"dsh-acp":          "dsh-acp " + core.DshACPVersion,
	}
	for _, harness := range core.HarnessKindAll {
		bridge, entry, cli := imagePrograms(harness)
		for _, name := range []string{bridge, entry, cli} {
			// Real files: lookup canonicalizes, which would turn a
			// dispatcher symlink into the dispatcher itself.
			program := filepath.Join(tools, name)
			if err := os.WriteFile(program, []byte(fmt.Sprintf("#!/bin/sh\necho '%s'\n", versions[name])), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	canonicalTools, err := core.Canonicalize(tools)
	if err != nil {
		t.Fatal(err)
	}
	for _, harness := range core.HarnessKindAll {
		command, args := core.FallbackLaunch(harness, core.ExecutionPolicyUnconstrained)
		located, err := Locate(context.Background(), core.HarnessRuntimePolicyImage, harness, core.ExecutionPolicyUnconstrained, command, args, environment(tools))
		if err != nil {
			t.Fatalf("%s: %v", harness.DisplayName(), err)
		}
		if located.Managed != nil {
			t.Fatalf("%s: managed", harness.DisplayName())
		}
		if harness == core.HarnessKindGrok && located.Environment["GROK_DISABLE_AUTOUPDATER"] != "1" {
			t.Fatal("Grok auto update not disabled")
		}
		if harness == core.HarnessKindAntigravity {
			if located.Environment["AGY_CLI_DISABLE_AUTO_UPDATE"] != "true" {
				t.Fatal("auto update not disabled")
			}
			gemini := false
			for index := 0; index+1 < len(located.Args); index++ {
				if located.Args[index] == "--gemini-dir" && located.Args[index+1] == home {
					gemini = true
				}
			}
			if !gemini {
				t.Fatalf("args %q", located.Args)
			}
		}
		if located.CLIEntrypoint == nil {
			t.Fatalf("%s must use the image's CLI", harness.DisplayName())
		}
		if _, ok := harnessStripPrefix(*located.CLIEntrypoint, canonicalTools); !ok {
			t.Fatalf("%s must use the image's CLI: %q", harness.DisplayName(), *located.CLIEntrypoint)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".cache")); err == nil {
		t.Fatal("the image source must not create a managed cache")
	}
}

func TestCompatibleSystemNodeIsReusedWithoutDownloading(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "unused"))
	environment["XDG_CACHE_HOME"] = filepath.Join(temp, "cache")
	originalPath := environment["PATH"]

	runtime, err := EnsureNodeRuntime(context.Background(), environment)
	if err != nil {
		t.Fatal(err)
	}

	if runtime == nil || runtime.Source != "ambient" || runtime.LeasePath() != nil {
		t.Fatal("system Node.js was not selected as an ambient toolchain")
	}
	if environment["PATH"] != originalPath {
		t.Fatalf("PATH %q", environment["PATH"])
	}
	if _, err := os.Stat(filepath.Join(temp, "cache/mjolnir/node")); err == nil {
		t.Fatal("managed cache created")
	}
}

func TestAmbientToolchainUsesRelativePathFromOriginalDirectory(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	env := harnessTestFakeNodeTools(t, root, filepath.Join(root, "installs"))
	bin := filepath.Join(root, "bin")
	harnessTestExecutable(t, filepath.Join(bin, "npm"), "#!/bin/sh\nif [ \"$1\" = install-scripts ]; then echo '[]'; fi\n")
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
	env["PATH"] = "bin"
	env["XDG_CACHE_HOME"] = filepath.Join(root, "cache")
	node, err := EnsureNodeRuntime(context.Background(), env)
	if err != nil || node == nil || node.Source != "ambient" {
		t.Fatalf("toolchain: %v %v", node, err)
	}
	defer node.Release()
	staging := filepath.Join(root, "staging")
	if err := os.Mkdir(staging, 0700); err != nil {
		t.Fatal(err)
	}
	if err := installNpm(context.Background(), staging, []byte("{}"), []byte("{}"), core.HarnessKindCodex, env, node); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableBakedNodeFallsBackToAmbient(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	if os.Geteuid() == 0 {
		t.Skip("root can traverse the fixture")
	}
	root := t.TempDir()
	env := harnessTestFakeNodeTools(t, root, filepath.Join(root, "installs"))
	bakedRoot := filepath.Join(root, "private")
	if err := os.Mkdir(bakedRoot, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bakedRoot, 0700) })
	env["MJ_TEST_BAKED_HARNESS_ROOT"] = bakedRoot
	env["XDG_CACHE_HOME"] = filepath.Join(root, "cache")
	node, err := EnsureNodeRuntime(context.Background(), env)
	if err != nil || node == nil || node.Source != "ambient" {
		t.Fatalf("ambient fallback: %v %v", node, err)
	}
	node.Release()
}

func TestImageNodeToolchainUsesOnlyImagePath(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	env := harnessTestFakeNodeTools(t, root, filepath.Join(root, "installs"))
	env["XDG_CACHE_HOME"] = filepath.Join(root, "cache")
	node, err := SelectNodeRuntimeFor(context.Background(), core.HarnessKindCodex, env, core.HarnessRuntimePolicyImage, NodeToolchain, true)
	if err != nil || node == nil || node.Source != "image" || node.LeasePath() != nil {
		t.Fatalf("image toolchain: %v %v", node, err)
	}
	node.Release()
	if _, err := os.Stat(env["XDG_CACHE_HOME"]); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("image selection touched cache: %v", err)
	}
}

func TestNodeSelectionPrefersLeasedCacheOverBakedAndAmbient(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, root, 0)
	_, env := harnessTestFakeNodeServer(t, archive, root)
	env["XDG_CACHE_HOME"] = root
	cache, err := core.ManagedNodeCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := installManagedNode(context.Background(), cache, env, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	install := installed.Path()
	installed.Release()
	bakedRoot := filepath.Join(root, "image")
	env["MJ_TEST_BAKED_HARNESS_ROOT"] = bakedRoot
	baked, _, err := bakedNodeDir(env, metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(baked, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"node", "npm", "npx"} {
		if err := os.WriteFile(filepath.Join(baked, "bin", name), []byte("baked"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	receipt, err := json.Marshal(core.BakedNodeManifestCurrent())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baked, core.BakedNodeManifestFile), receipt, 0644); err != nil {
		t.Fatal(err)
	}
	ambient := harnessTestFakeNodeTools(t, root, filepath.Join(root, "unused"))
	env["PATH"] = ambient["PATH"]
	selected, err := EnsureNodeRuntime(context.Background(), env)
	if err != nil || selected == nil || selected.Source != NodeRuntimeManaged || selected.Path() != install || selected.LeasePath() == nil {
		t.Fatalf("cache did not win: %v %v", selected, err)
	}
	selected.Release()
}

func systemNodeIsCompatibleWithMaximum(ctx context.Context, environment map[string]string, node, npm, npx, minimumVersion string, maximumMajorExclusive, excludedMajor *uint64) bool {
	interpreter, version, ok := probeNodeInterpreter(ctx, environment, node)
	return ok && nodeVersionCompatible(version, minimumVersion, maximumMajorExclusive, excludedMajor) && nodeCompanionsWork(ctx, environment, interpreter, npm, npx)
}

// systemNodeIsCompatible is Rust's test-only system_node_is_compatible.
func systemNodeIsCompatible(ctx context.Context, environment map[string]string, minimumVersion string) bool {
	path, ok := core.LookupEnvironment(environment, "PATH")
	node, found := FindExecutableOnPath("node", path, ok)
	if !found {
		return false
	}
	node, err := filepath.Abs(node)
	npm, npmOK := FindExecutableOnPath("npm", path, ok)
	npx, npxOK := FindExecutableOnPath("npx", path, ok)
	return err == nil && npmOK && npxOK && systemNodeIsCompatibleWithMaximum(ctx, environment, node, npm, npx, minimumVersion, nil, nil)
}

// ensureNodeRuntimeFromMetadata is Rust's test-only
// ensure_node_runtime_from_metadata.
func ensureNodeRuntimeFromMetadata(ctx context.Context, root string, environment map[string]string, metadata any) (*ManagedNodeRuntime, error) {
	if systemNodeIsCompatible(ctx, environment, core.NodeMinimumVersion) {
		return nil, nil
	}
	return installManagedNode(ctx, root, environment, metadata, core.NodeMinimumVersion)
}

func TestMcodeNodeProbeObeysThePinnedPackagesEngineRange(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "unused"))
	maximum, excluded := uint64(27), uint64(23)
	for _, test := range []struct {
		version  string
		expected bool
	}{
		{"22.18.0", false},
		{"22.19.0", true},
		{"23.0.0", false},
		{"24.0.0", true},
		{"26.0.0", true},
		{"27.0.0", false},
	} {
		harnessTestExecutable(t, filepath.Join(temp, "bin/node"), harnessTestNodeProbeScript(test.version, filepath.Join(temp, "bin/node")))
		if got := systemNodeIsCompatibleWithMaximum(context.Background(), environment, filepath.Join(temp, "bin", "node"), filepath.Join(temp, "bin", "npm"), filepath.Join(temp, "bin", "npx"),
			core.HarnessNodeMinimumVersion(core.HarnessKindMcode), &maximum, &excluded); got != test.expected {
			t.Fatalf("Node %s: got %v, want %v", test.version, got, test.expected)
		}
	}
}

func TestSystemNodeProbeDoesNotUseAProjectDependentShim(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "unused"))
	tools := filepath.Join(temp, "bin")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	harnessTestExecutable(t, filepath.Join(tools, "node"),
		fmt.Sprintf("#!/bin/sh\n[ \"$PWD\" = '%s' ] || exit 1\necho v%s\n", cwd, core.NodeVersion))
	if systemNodeIsCompatible(context.Background(), environment, core.HarnessNodeMinimumVersion(core.HarnessKindDsh)) {
		t.Fatal("a Node.js that answers only in the project directory was taken as the system runtime")
	}
}

func TestDshDoesNotReuseNode22ForItsPinnedNpmPackage(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "unused"))
	tools := filepath.Join(temp, "bin")
	harnessTestExecutable(t, filepath.Join(tools, "node"), harnessTestNodeProbeScript("22.22.0", filepath.Join(tools, "node")))

	if !systemNodeIsCompatible(context.Background(), environment, core.NodeMinimumVersion) {
		t.Fatal("Node.js 22 serves the default floor")
	}
	if systemNodeIsCompatible(context.Background(), environment, core.HarnessNodeMinimumVersion(core.HarnessKindDsh)) {
		t.Fatal("Node.js 22 serves DSH's pinned npm package")
	}
}

func TestMissingNodeIsDownloadedVerifiedAndPrependedOnce(t *testing.T) {
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	environment["XDG_CACHE_HOME"] = filepath.Join(temp, "cache")
	root := filepath.Join(temp, "node")

	runtime, err := ensureNodeRuntimeFromMetadata(context.Background(), root, environment, metadata)
	if err != nil {
		t.Fatal(err)
	}
	if runtime == nil {
		t.Fatal("missing Node.js selects the managed installation")
	}
	install := runtime.Path()
	if filepath.Base(install) != fmt.Sprintf("node-v%s-%s", core.NodeVersion, harnessTestEnvironmentTarget(t)) {
		t.Fatalf("install %q", install)
	}
	names := []string{"node", "npm", "npx"}
	if nodeExecutableName() == "node.exe" {
		names = []string{"node.exe", "node_modules/npm/bin/npm-cli.js", "node_modules/npm/bin/npx-cli.js"}
	}
	for _, name := range names {
		if info, err := os.Stat(filepath.Join(nodeBinDir(install), name)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s missing: %v", name, err)
		}
	}
	if first := filepath.SplitList(environment["PATH"])[0]; first != nodeBinDir(install) {
		t.Fatalf("PATH starts with %q", first)
	}
	runtime.Release()

	firstPath := environment["PATH"]
	runtime, err = installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Release()
	if runtime.Path() != install || environment["PATH"] != firstPath {
		t.Fatalf("%q %q", runtime.Path(), environment["PATH"])
	}
	if !harnessTestNoStaging(t, root) {
		t.Fatal("staging left behind")
	}
}

// The extraction runs on its own goroutine, so the installer must await it:
// staging and the install lock are released only after its writer stopped.
func TestCancellingNodeExtractionStopsTheWriterBeforeStagingIsReleased(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 30_000)
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	environment["XDG_CACHE_HOME"] = filepath.Join(temp, "cache")
	root := filepath.Join(temp, "node")
	folder := fmt.Sprintf("node-v%s-%s", core.NodeVersion, harnessTestEnvironmentTarget(t))

	// The extractor stops at entry 100, with 29,900 entries still to unpack,
	// until the test has cancelled: cancellation then lands mid-extraction
	// however the goroutines are scheduled.
	reached := make(chan struct{}, 1)
	resume := make(chan struct{})
	var resumeOnce sync.Once
	// The hook pauses the first extraction under root only: the later
	// install that proves the cache is repaired must run unhindered. The
	// wait is bounded so a broken test fails instead of hanging.
	var paused atomic.Bool
	registerNodeExtractionHook(root, func(index int) {
		if index == 100 && !paused.Swap(true) {
			reached <- struct{}{}
			select {
			case <-resume:
			case <-time.After(60 * time.Second):
				panic("the test never resumed the paused extractor")
			}
		}
	})
	cancelledEnvironment := maps2Clone(environment)
	token, cancel := context.WithCancel(context.Background())
	ctx := core.WithPreparationCancellation(context.Background(), token)
	result := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runtime, err := installManagedNode(ctx, root, cancelledEnvironment, metadata, core.NodeMinimumVersion)
		if runtime != nil {
			runtime.Release()
		}
		result <- err
	}()
	t.Cleanup(func() {
		cancel()
		resumeOnce.Do(func() { close(resume) })
		<-finished
	})
	select {
	case err := <-result:
		t.Fatalf("install ended before extraction paused: %v", err)
	case <-reached:
	}
	cancel()
	resumeOnce.Do(func() { close(resume) })
	err := <-result
	if err == nil {
		t.Fatal("a cancelled install must fail")
	}
	if !strings.Contains(err.Error(), "while extracting") {
		t.Fatalf("cancellation did not land during extraction: %v", err)
	}
	if !harnessTestNoStaging(t, root) {
		t.Fatal("staging outlived the install")
	}
	if _, err := os.Stat(filepath.Join(root, folder)); err == nil {
		t.Fatal("cancelled install published")
	}

	runtime, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Release()
	if info, err := os.Stat(filepath.Join(runtime.Path(), "bin/node")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("node missing after repair")
	}
}

// A probe cut short by cancellation is not evidence that the cached Node.js
// is broken: the installer must report the cancellation and keep the cache.
func TestCancellingTheCachedNodeProbeKeepsTheCache(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	_, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	root := filepath.Join(temp, "node")
	install := filepath.Join(root, fmt.Sprintf("node-v%s-%s", core.NodeVersion, harnessTestEnvironmentTarget(t)))
	started := filepath.Join(temp, "probe-started")
	harnessTestExecutable(t, filepath.Join(install, "bin/node"), fmt.Sprintf("#!/bin/sh\n: > '%s'\nexec sleep 300\n", started))
	for _, name := range []string{"npm", "npx"} {
		harnessTestExecutable(t, filepath.Join(install, "bin", name), "#!/bin/sh\nexit 0\n")
	}
	lease, err := openLock(filepath.Join(install, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	environment := map[string]string{"PATH": "/usr/bin:/bin"}

	token, cancel := context.WithCancel(context.Background())
	ctx := core.WithPreparationCancellation(context.Background(), token)
	result := make(chan error, 1)
	go func() {
		runtime, err := installManagedNode(ctx, root, environment, metadata, core.NodeMinimumVersion)
		if runtime != nil {
			runtime.Release()
		}
		result <- err
	}()
	for waited := 0; ; waited++ {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if waited >= 500 {
			t.Fatal("the cached Node.js probe never started")
		}
		select {
		case err := <-result:
			t.Fatalf("call ended before the probe ran: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	err = <-result
	if err == nil {
		t.Fatal("a cancelled call must fail")
	}
	if !core.IsPreparationCancelled(err) {
		t.Fatalf("not a cancellation: %v", err)
	}
	if !EntrypointIsExecutable(filepath.Join(install, "bin/node")) {
		t.Fatal("cancellation removed the cached Node.js")
	}
	if !harnessTestNoStaging(t, root) {
		t.Fatal("cancellation left set-aside or staging directories")
	}
}

func TestUnsupportedSystemNodeIsReplacedWithTheManagedRuntime(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	tools, environment := harnessTestFakeNodeServer(t, archive, temp)
	harnessTestExecutable(t, filepath.Join(tools, "node"), harnessTestNodeProbeScript("20.19.0", filepath.Join(tools, "node")))
	for _, command := range []string{"npm", "npx"} {
		harnessTestExecutable(t, filepath.Join(tools, command), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.6.2; fi\n")
	}

	runtime, err := ensureNodeRuntimeFromMetadata(context.Background(), filepath.Join(temp, "node"), environment, metadata)
	if err != nil {
		t.Fatal(err)
	}
	if runtime == nil {
		t.Fatal("Node.js 20 selects the managed installation")
	}
	defer runtime.Release()
	if first := filepath.SplitList(environment["PATH"])[0]; first != filepath.Join(runtime.Path(), "bin") {
		t.Fatalf("PATH starts with %q", first)
	}
}

func TestCorruptCachedNodeIsRepairedFromTheVerifiedArchive(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	root := filepath.Join(temp, "node")
	install := filepath.Join(root, fmt.Sprintf("node-v%s-%s", core.NodeVersion, harnessTestEnvironmentTarget(t)))
	for _, name := range []string{"node", "npm", "npx"} {
		harnessTestExecutable(t, filepath.Join(install, "bin", name), "#!/definitely/missing/mjolnir-node-program-interpreter\nexit 1\n")
	}
	lease, err := openLock(filepath.Join(install, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()

	runtime, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Release()

	if runtime.Path() != install {
		t.Fatalf("install %q", runtime.Path())
	}
	output, err := core.RunWithInput(exec.Command(filepath.Join(install, "bin/node")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() || string(output.Stdout) != fmt.Sprintf("v%s\n", core.NodeVersion) {
		t.Fatalf("%v %q", output.Status, output.Stdout)
	}
}

func TestManagedNodeChecksumFailureNeverPublishesAnInstall(t *testing.T) {
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	if runtime.GOOS == "windows" {
		if filepath.Ext(archive) != ".zip" || harnessTestPlatform(t, metadata)["target"] != "win-x64" {
			t.Fatal("Windows checksum test requires the win-x64 zip fixture")
		}
		z, err := zip.OpenReader(archive)
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		if len(z.File) == 0 || !strings.HasSuffix(z.File[0].Name, "/node.exe") {
			t.Fatal("Windows zip fixture lacks node.exe")
		}
	}
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	harnessTestPlatform(t, metadata)["sha256"] = strings.Repeat("0", 64)
	root := filepath.Join(temp, "node")

	_, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)

	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "node-v") {
			t.Fatal("a corrupt download must not leave a final Node.js install")
		}
	}
}

func TestConcurrentFirstUsePublishesOneManagedNodeInstall(t *testing.T) {
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	root := filepath.Join(temp, "node")
	var start, done sync.WaitGroup
	start.Add(1)
	runtimes := make([]*ManagedNodeRuntime, 2)
	errs := make([]error, 2)
	for index := range 2 {
		done.Add(1)
		go func() {
			defer done.Done()
			environment := maps2Clone(environment)
			start.Wait()
			runtimes[index], errs[index] = installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
		}()
	}
	start.Done()
	done.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
		defer runtimes[index].Release()
	}

	if runtimes[0].Path() != runtimes[1].Path() {
		t.Fatalf("%q %q", runtimes[0].Path(), runtimes[1].Path())
	}
	if !harnessTestNoStaging(t, root) {
		t.Fatal("concurrent installers must not leave abandoned staging")
	}
}

// Hard-won: #1605: npm success could publish a receipt for a CLI missing its native package.
func TestNpmInstallRetriesAfterThePinnedCLICannotRun(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	for _, harness := range []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindClaude} {
		temp := t.TempDir()
		cache := filepath.Join(temp, "cache")
		installs := filepath.Join(temp, "installs")
		probes := filepath.Join(temp, "probes")
		environment := harnessTestFakeNodeTools(t, temp, installs)
		environment["MJ_TEST_CLI_MISSING_NATIVE"] = "1"
		environment["MJ_TEST_CLI_PROBES"] = probes
		install := core.ManagedHarnessInstallDir(cache, harness)
		resolve := func() (*ManagedHarness, error) {
			return resolveAt(cache, harness, core.ExecutionPolicyConfiguredApprovals, environment)
		}
		counts := func(want string) {
			t.Helper()
			for _, path := range []string{installs, probes} {
				if body, err := os.ReadFile(path); err != nil || string(body) != want {
					t.Fatalf("%s: %s: %q %v, want %q", harness.DisplayName(), path, body, err, want)
				}
			}
		}

		_, err := resolve()
		if err == nil {
			t.Fatalf("%s: a CLI that cannot run must fail the installation", harness.DisplayName())
		}
		message := err.Error()
		for _, detail := range []string{
			harness.DisplayName(),
			core.Pin(harness).CLIEntrypoint,
			"npm package installation",
			"missing native platform package",
		} {
			if !strings.Contains(message, detail) {
				t.Fatalf("%q missing from %s", detail, message)
			}
		}
		if _, err := os.Lstat(install); err == nil {
			t.Fatalf("%s: a failed installation was published", harness.DisplayName())
		}
		counts("x")

		delete(environment, "MJ_TEST_CLI_MISSING_NATIVE")
		managed, err := resolve()
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join(install, core.ManifestFile)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s: no receipt: %v", harness.DisplayName(), err)
		}
		if want := filepath.Join(install, core.Pin(harness).CLIEntrypoint); managed.CLIEntrypoint != want {
			t.Fatalf("%s: CLI %q, want %q", harness.DisplayName(), managed.CLIEntrypoint, want)
		}
		counts("xx")

		environment["MJ_TEST_CLI_MISSING_NATIVE"] = "1"
		reused, err := resolve()
		if err != nil {
			t.Fatal(err)
		}
		if reused.Command != managed.Command {
			t.Fatalf("%s: reused %q, want %q", harness.DisplayName(), reused.Command, managed.Command)
		}
		counts("xx")
		reused.Release()
		managed.Release()
	}
}

func TestConcurrentFirstUsePublishesOneCompleteInstall(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	installCounter := filepath.Join(temp, "installs")
	environment := harnessTestFakeNodeTools(t, temp, installCounter)
	var start, done sync.WaitGroup
	start.Add(1)
	resolved := make([]*ManagedHarness, 2)
	errs := make([]error, 2)
	for index := range 2 {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			resolved[index], errs[index] = resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, environment)
		}()
	}
	start.Done()
	done.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
		defer resolved[index].Release()
	}

	if data, err := os.ReadFile(installCounter); err != nil || string(data) != "x" {
		t.Fatalf("installs %q %v", data, err)
	}
	if resolved[0].Command != resolved[1].Command || !filepath.IsAbs(resolved[0].Command) {
		t.Fatalf("%q %q", resolved[0].Command, resolved[1].Command)
	}
	if _, err := os.Stat(resolved[0].Command); err != nil {
		t.Fatal(err)
	}
}

func TestFirstUseRemovesStagingAbandonedByAKilledInstaller(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	harnessRoot := filepath.Join(cache, core.HarnessKindCodex.ID())
	abandoned := filepath.Join(harnessRoot, ".install-killed")
	if err := os.MkdirAll(abandoned, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abandoned, "partial-download"), []byte("incomplete"), 0o644); err != nil {
		t.Fatal(err)
	}
	environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "installs"))

	managed, err := resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, environment)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()

	if _, err := os.Stat(abandoned); err == nil {
		t.Fatal("abandoned staging kept")
	}
	if _, err := os.Stat(managed.Command); err != nil {
		t.Fatal(err)
	}
}

// Cancelling a background preparation (the daemon's quota prewarm, #1595)
// must stop npm's whole process group and publish nothing, and a later
// installation must complete from the same cache.
func TestCancellingAnInstallStopsNpmAndLeavesACacheTheNextInstallCompletes(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	installCounter := filepath.Join(temp, "installs")
	environment := harnessTestFakeNodeTools(t, temp, installCounter)
	pidFile := filepath.Join(temp, "npm-child.pid")
	harnessTestExecutable(t, filepath.Join(temp, "bin/npm"), fmt.Sprintf(
		"#!/bin/sh\nif [ \"$1\" = --version ]; then echo 12.0.0; exit 0; fi\nsleep 300 &\necho $! > '%s'\nwait\n", pidFile))

	token, cancel := context.WithCancel(context.Background())
	ctx := core.WithPreparationCancellation(context.Background(), token)
	result := make(chan error, 1)
	go func() {
		managed, err := resolveAtAsync(ctx, cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, environment)
		if managed != nil {
			managed.Release()
		}
		result <- err
	}()
	// The shell creates the file before it writes the PID, so wait for a
	// complete one, and fail if it never appears.
	readPID := func() (int, bool) {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return 0, false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		return pid, err == nil
	}
	for waited := 0; ; waited++ {
		if _, ok := readPID(); ok {
			break
		}
		if waited >= 500 {
			t.Fatal("npm never recorded its child's PID")
		}
		select {
		case err := <-result:
			t.Fatalf("install ended before npm started: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	err := <-result
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatal(err)
	}

	pid, _ := readPID()
	// `kill -0` also succeeds on a zombie, which has already stopped
	// running; ProcessIsAlive counts a zombie as gone, whether or not
	// anything reaped it.
	alive := func() bool { return client.ProcessIsAlive(uint32(pid)) }
	for range 100 {
		if !alive() {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if alive() {
		t.Fatal("npm's child outlived the cancelled install")
	}
	entries, err := os.ReadDir(filepath.Join(cache, core.HarnessKindCodex.ID()))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".install") {
			t.Fatalf("cancelled install published %q", entry.Name())
		}
	}

	environment = harnessTestFakeNodeTools(t, temp, installCounter)
	managed, err := resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, environment)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()
	if _, err := os.Stat(managed.Command); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #1434: repairing an incomplete install deleted it in place and
// failed with ENOTEMPTY while an older release's collector recreated files in it.
func TestRepairOfAnIncompleteInstallSurvivesAWriterInTheOldDirectory(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	install := core.ManagedHarnessInstallDir(cache, core.HarnessKindCodex)
	environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "installs"))
	// A tree with many entries and no receipt: what a collector that removed
	// half of a fresh installation leaves behind.
	for index := range 200 {
		directory := filepath.Join(install, fmt.Sprintf("node_modules/package-%d", index))
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "index.js"), []byte("partial"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var stop atomic.Bool
	var writer sync.WaitGroup
	writer.Add(1)
	// The older collector opens `.lease` with create on every pass.
	go func() {
		defer writer.Done()
		for !stop.Load() {
			if lease, err := openLock(filepath.Join(install, core.LeaseFile)); err == nil {
				lease.Close()
			}
			// Fails while the repair has the tree set aside, which is the
			// race this writer exists to cause.
			_ = os.WriteFile(filepath.Join(install, "late-file"), []byte("late"), 0o644)
		}
	}()
	managed, err := resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, environment)
	stop.Store(true)
	writer.Wait()
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()

	if _, err := os.Stat(managed.Command); err != nil {
		t.Fatal(err)
	}
	if complete, err := completeInstall(install, core.HarnessKindCodex, core.Pin(core.HarnessKindCodex)); err != nil || !complete {
		t.Fatalf("complete %v %v", complete, err)
	}
	if _, err := os.Stat(filepath.Join(install, "node_modules/package-0")); err == nil {
		t.Fatal("partial tree kept")
	}
}

// Hard-won: #1434: a directory the repair could not delete failed the launch.
func TestRepairProceedsWhenTheSetAsideTreeCannotBeDeleted(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	install := core.ManagedHarnessInstallDir(cache, core.HarnessKindCodex)
	locked := filepath.Join(install, "locked")
	if err := os.MkdirAll(locked, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "file"), []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	// Root ignores directory permissions, so deletion would succeed.
	canDeleteAnyway := os.Remove(filepath.Join(locked, "file")) == nil
	if !canDeleteAnyway {
		environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "installs"))
		managed, err := resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, environment)
		if err != nil {
			t.Fatal(err)
		}
		defer managed.Release()
		if _, err := os.Stat(managed.Command); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(install, "locked")); err == nil {
			t.Fatal("locked tree still at the install")
		}
	}
	// Allow the temporary directory to be removed.
	entries, _ := os.ReadDir(filepath.Join(cache, core.HarnessKindCodex.ID()))
	for _, entry := range entries {
		leftover := filepath.Join(cache, core.HarnessKindCodex.ID(), entry.Name(), "locked")
		if _, err := os.Stat(leftover); err == nil {
			if err := os.Chmod(leftover, 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func harnessTestLockFileBlocking(t *testing.T, path string) *core.FileLock {
	t.Helper()
	file, err := openLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := harnessLock(file, false); err != nil {
		t.Fatal(err)
	}
	return core.NewFileLock(file)
}

// Hard-won: #1434: the collector removed a newer installation while its installer held the lock.
func TestCollectorLeavesInstallationsAloneWhileAnInstallerHoldsTheLock(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := filepath.Join(t.TempDir(), "codex")
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	harnessTestCompleteFake(t, root, core.HarnessKindCodex, "newer", "bin/bridge")
	installer := harnessTestLockFileBlocking(t, filepath.Join(root, installLockFile))

	if err := collectObsoleteInstalls(root, "older"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "newer")); err != nil {
		t.Fatal("collected under the installer's lock")
	}

	installer.Drop()
	if err := collectObsoleteInstalls(root, "older"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "newer")); err == nil {
		t.Fatal("obsolete install kept")
	}
}

func TestObsoleteInstallWaitsForTheLastSharedLease(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := filepath.Join(t.TempDir(), "codex")
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	harnessTestCompleteFake(t, root, core.HarnessKindCodex, "old", "bin/bridge")
	harnessTestCompleteFake(t, root, core.HarnessKindCodex, "current", "bin/bridge")

	oldLease, err := AcquireSupervisorLease(filepath.Join(root, "old", core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := gcHarnessRoot(root, "current"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "old")); err != nil {
		t.Fatal("leased install collected")
	}

	oldLease.Drop()
	if err := gcHarnessRoot(root, "current"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "old")); err == nil {
		t.Fatal("released install kept")
	}
	if _, err := os.Stat(filepath.Join(root, "current")); err != nil {
		t.Fatal("current install collected")
	}
}

// Hard-won: dfc33b0e9: an unrelated fork extended a released installation lease.
//
// Rust holds a forked child between fork and exec with pre_exec; Go has no
// such hook, so the unrelated child here inherits the lease's open file
// description explicitly and keeps running while the lease is released.
func TestReleasedManagedInstallIsCollectedWhileAnUnrelatedChildWaitsToExec(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	selected := core.Pin(core.HarnessKindGrok)
	root := filepath.Join(cache, core.HarnessKindGrok.ID())
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	harnessTestCompleteFake(t, root, core.HarnessKindGrok, selected.InstallID, selected.Entrypoint)
	managed, err := resolveAt(cache, core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	install := filepath.Dir(*managed.LeasePath)
	unrelated := exec.Command("/bin/sh", "-c", "read line")
	unrelated.ExtraFiles = []*os.File{managed.lease.File()}
	stdin, err := unrelated.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	managed.Release()
	collected := gcHarnessRoot(root, "a-different-install")
	_, statErr := os.Stat(install)
	// Reap the child before asserting, including when collection fails.
	if _, err := stdin.Write([]byte("\n")); err != nil {
		t.Error(err)
	}
	stdin.Close()
	if err := unrelated.Wait(); err != nil {
		t.Fatal(err)
	}
	if collected != nil {
		t.Fatal(collected)
	}
	if statErr == nil {
		t.Fatal("released install was still considered in use")
	}
}

func TestSupervisorLeaseClosesTheWorkerShutdownGap(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	selected := core.Pin(core.HarnessKindCodex)
	root := filepath.Join(cache, core.HarnessKindCodex.ID())
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	harnessTestCompleteFake(t, root, core.HarnessKindCodex, selected.InstallID, selected.Entrypoint)
	environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "unused"))
	managed, err := resolveAt(cache, core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, environment)
	if err != nil {
		t.Fatal(err)
	}
	supervisor, err := AcquireSupervisorLease(*managed.LeasePath)
	if err != nil {
		t.Fatal(err)
	}
	leasePath := *managed.LeasePath
	managed.Release()

	exclusive, err := openLock(leasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer exclusive.Close()
	if locked, err := harnessTryLock(exclusive, false); err != nil || locked {
		t.Fatalf("exclusive lease taken under the supervisor: %v %v", locked, err)
	}
	supervisor.Drop()
	locked, err := harnessTryLock(exclusive, false)
	if err != nil || !locked {
		t.Fatalf("supervisor lease released immediately: %v %v", locked, err)
	}
	core.NewFileLock(exclusive).Drop()
}

func TestACompleteCacheHitDoesNotExecuteTheEntrypoint(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	for _, harness := range []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindClaude} {
		harnessTestCheckCompleteCacheHit(t, harness)
	}
}

func harnessTestCheckCompleteCacheHit(t *testing.T, harness core.HarnessKind) {
	t.Helper()
	temp := t.TempDir()
	cache := filepath.Join(temp, "cache")
	selected := core.Pin(harness)
	root := filepath.Join(cache, harness.ID())
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	harnessTestCompleteFake(t, root, harness, selected.InstallID, selected.Entrypoint)
	install := filepath.Join(root, selected.InstallID)
	marker := filepath.Join(temp, "executed")
	for _, entry := range []string{selected.Entrypoint, selected.CLIEntrypoint} {
		harnessTestExecutable(t, filepath.Join(install, entry), fmt.Sprintf("#!/bin/sh\ntouch '%s'\n", marker))
	}
	environment := harnessTestFakeNodeTools(t, temp, filepath.Join(temp, "unused"))

	managed, err := resolveAt(cache, harness, core.ExecutionPolicyConfiguredApprovals, environment)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the entrypoint ran")
	}
	var providerEnv string
	switch harness {
	case core.HarnessKindCodex:
		providerEnv = "CODEX_PATH"
	case core.HarnessKindClaude:
		providerEnv = "CLAUDE_CODE_EXECUTABLE"
	default:
		panic("unreachable")
	}
	cli := filepath.Join(install, selected.CLIEntrypoint)
	if got, ok := managed.Environment[providerEnv]; !ok || got != cli {
		t.Fatalf("%s = %q", providerEnv, got)
	}
	if err := os.Remove(cli); err != nil {
		t.Fatal(err)
	}
	if complete, err := completeInstall(install, harness, selected); err != nil || complete {
		t.Fatalf("a complete cache must contain the pinned CLI: %v", err)
	}
}

// skipUnlessIgnoredTestsRequested is Rust's #[ignore]: the test runs only
// when MJ_RUN_IGNORED_TESTS=1 asks for it, as `cargo test -- --ignored`
// does.
func skipUnlessIgnoredTestsRequested(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv("MJ_RUN_IGNORED_TESTS") != "1" {
		t.Skip(reason)
	}
}

// harnessTestValidationDirectory is a disposable directory under the Go
// module's own build output, like Rust's target/<name>.
func harnessTestValidationDirectory(t *testing.T, name string) string {
	t.Helper()
	parent, err := filepath.Abs(filepath.Join("..", "..", "bin", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	temp, err := os.MkdirTemp(parent, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(temp) })
	return temp
}

func harnessTestRunChecked(t *testing.T, command *exec.Cmd, operation string) {
	t.Helper()
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatalf("%s: %v", operation, err)
	}
	if !output.Status.Success() {
		t.Fatalf("%s failed: %s", operation, outputSummary(&output))
	}
}

func TestGrokRealInstallLaunchesFromFinalDirectory(t *testing.T) {
	skipUnlessIgnoredTestsRequested(t, "downloads the pinned Grok artifact into a disposable cache")
	temp := harnessTestValidationDirectory(t, "grok-install-validation")
	environment, err := Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	managed, err := resolveAt(temp, core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, environment)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()
	install := filepath.Dir(filepath.Dir(managed.Command))
	if _, err := os.Lstat(filepath.Join(filepath.Dir(managed.Command), "agent")); !os.IsNotExist(err) {
		t.Fatalf("Grok 2.0 has one executable, but bin/agent exists: %v", err)
	}
	if managed.Environment["GROK_AGENT_HOST_RUNTIME_DIR"] != filepath.Join(install, "runtime") || !grokRuntimeDirReady(install) {
		t.Fatalf("runtime environment %v", managed.Environment)
	}
	if managed.Environment["GROK_DISABLE_AUTOUPDATER"] != "1" {
		t.Fatal("auto update not disabled")
	}
	launch := maps2Clone(environment)
	maps.Copy(launch, managed.Environment)
	launch["GROK_HOME"] = t.TempDir()
	version := exec.Command(managed.Command, "--version")
	version.Env = harnessEnvironmentList(launch)
	output, err := core.RunWithInput(version, nil)
	if err != nil || output.Status == nil || !output.Status.Success() || !strings.Contains(string(output.Stdout), core.GrokVersion) {
		t.Fatalf("--version: %v %q", err, output.Stdout)
	}

	// The installed program answers ACP `initialize` over stdio.
	server := exec.Command(managed.Command, managed.Args...)
	server.Env = harnessEnvironmentList(launch)
	stdin, err := server.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := server.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close() //nolint:errcheck // the server is killed next
		_ = server.Process.Kill()
		_ = server.Wait()
	}()
	request := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}` + "\n"
	if _, err := stdin.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stdout)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("no initialize response: %v", err)
		}
		var response struct {
			ID     *int `json:"id"`
			Result struct {
				Meta map[string]any `json:"_meta"`
			} `json:"result"`
			Error *struct{ Message string } `json:"error"`
		}
		if json.Unmarshal(line, &response) != nil || response.ID == nil || *response.ID != 1 {
			continue
		}
		if response.Error != nil {
			t.Fatalf("initialize failed: %s", response.Error.Message)
		}
		if shell, ok := response.Result.Meta["grokShell"].(bool); !ok || shell {
			t.Fatalf("grokShell = %v in %s", response.Result.Meta["grokShell"], line)
		}
		return
	}
}

func TestKimiRealInstallLaunchesFromFinalDirectory(t *testing.T) {
	skipUnlessIgnoredTestsRequested(t, "downloads the pinned Kimi artifact into a disposable cache")
	temp := harnessTestValidationDirectory(t, "kimi-install-validation")
	environment, err := Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	managed, err := resolveAt(temp, core.HarnessKindKimi, core.ExecutionPolicyConfiguredApprovals, environment)
	if err != nil {
		t.Fatal(err)
	}
	defer managed.Release()
	command := exec.Command(managed.Command, "--version")
	command.Env = harnessEnvironmentList(environment)
	harnessTestRunChecked(t, command, "verify relocated Kimi executable")
}

func TestAntigravityRealInstallIsConcurrentReusableAndKeepsItsLease(t *testing.T) {
	skipUnlessIgnoredTestsRequested(t, "downloads the pinned Antigravity artifact into an isolated cache")
	temp := t.TempDir()
	environment := map[string]string{
		"HOME":                temp,
		"XDG_CACHE_HOME":      filepath.Join(temp, "cache"),
		"MJ_ANTIGRAVITY_HOME": filepath.Join(temp, "login with spaces"),
	}
	policy := core.ExecutionPolicyConfiguredApprovals
	command, args := core.FallbackLaunch(core.HarnessKindAntigravity, policy)
	resolve := func() (Located, error) {
		return Locate(context.Background(), core.HarnessRuntimePolicyManaged, core.HarnessKindAntigravity, policy, command, args, environment)
	}
	var first, second Located
	var firstErr, secondErr error
	var wait sync.WaitGroup
	wait.Add(2)
	go func() { defer wait.Done(); first, firstErr = resolve() }()
	go func() { defer wait.Done(); second, secondErr = resolve() }()
	wait.Wait()
	if firstErr != nil || secondErr != nil {
		t.Fatal(errors.Join(firstErr, secondErr))
	}
	if first.Command != second.Command {
		t.Fatalf("%q %q", first.Command, second.Command)
	}
	probe := exec.Command(first.Command, "--version")
	probe.Env = append(os.Environ(), harnessEnvironmentList(first.Environment)...)
	output, err := core.Capture(context.Background(), probe)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() || strings.TrimSpace(string(output.Stdout)) != core.AntigravityVersion {
		t.Fatalf("%v %q", output.Status, output.Stdout)
	}
	root := filepath.Join(*first.Managed.CacheRoot, "antigravity")
	if err := gcHarnessRoot(root, "a-newer-pin"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.Command); err != nil {
		t.Fatal("leased install collected")
	}
	third, err := resolve()
	if err != nil || third.Command != first.Command {
		t.Fatalf("%q %v", third.Command, err)
	}
	executable := first.Command
	first.Managed.Release()
	second.Managed.Release()
	third.Managed.Release()
	if err := gcHarnessRoot(root, "a-newer-pin"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(executable); err == nil {
		t.Fatal("released install kept")
	}
}

func TestMuseRealInstallIsVerifiedConcurrentAndReusable(t *testing.T) {
	skipUnlessIgnoredTestsRequested(t, "installs the pinned Muse runtime from its publisher")
	temp := harnessTestValidationDirectory(t, "muse-integration-inspect")
	// The adapter runs through npx, so resolution also locates the managed
	// Node cache, which needs a cache base of its own.
	environment := map[string]string{"HOME": temp, "XDG_CACHE_HOME": filepath.Join(temp, "cache")}
	resolved := make([]*ManagedHarness, 2)
	errs := make([]error, 2)
	var wait sync.WaitGroup
	for index := range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			resolved[index], errs[index] = resolveAt(temp, core.HarnessKindMuse, core.ExecutionPolicyConfiguredApprovals, environment)
		}()
	}
	wait.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
		defer resolved[index].Release()
	}
	first := resolved[0]
	if first.Command != resolved[1].Command || first.Command != "sh" {
		t.Fatalf("%q %q", first.Command, resolved[1].Command)
	}
	bridge, _ := core.NpmBridgeFor(core.HarnessKindMuse)
	if !slices.Equal(first.Args, []string{"-c", bridge.BootstrapScriptWithArgs(), "mj-muse"}) {
		t.Fatalf("args %q", first.Args)
	}
	harnessTestRunChecked(t, exec.Command(first.Environment["MUSE_CLI"], "--version"), "verify installed Muse executable")
	if !EntrypointIsExecutable(first.Environment["MUSE_CLI"]) {
		t.Fatal("Muse not executable")
	}
}

func TestNpmLockfilesMatchBridgePins(t *testing.T) {
	for _, c := range []struct {
		kind        core.HarnessKind
		packageJSON []byte
		lock        []byte
	}{
		{core.HarnessKindCodex, codexPackageJSON, codexPackageLock},
		{core.HarnessKindClaude, claudePackageJSON, claudePackageLock},
		{core.HarnessKindDsh, dshPackageJSON, dshPackageLock},
	} {
		var packageDocument, lock map[string]any
		if err := json.Unmarshal(c.packageJSON, &packageDocument); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(c.lock, &lock); err != nil {
			t.Fatal(err)
		}
		// serde_json's Index yields Null for a missing key or a non-object.
		member := func(value any, key string) any {
			object, _ := value.(map[string]any)
			return object[key]
		}
		bridge, ok := core.NpmBridgeFor(c.kind)
		if !ok {
			t.Fatalf("%s has no bridge", c.kind)
		}
		for _, document := range []any{packageDocument, member(member(lock, "packages"), "")} {
			if got := member(member(document, "dependencies"), bridge.Package); got != any(bridge.Version) {
				t.Fatalf("%s: dependency %v, want %s", c.kind, got, bridge.Version)
			}
		}
		if got := member(member(member(lock, "packages"), "node_modules/"+bridge.Package), "version"); got != any(bridge.Version) {
			t.Fatalf("%s: locked %v, want %s", c.kind, got, bridge.Version)
		}
	}
}

// Hard-won: c330ea5f2: a pre-0.4 dsh-acp silently received no staged instructions.
func TestDshSelectionRejectsOldAmbientBridgesAndKeepsCustomWrappers(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	baked := filepath.Join(root, "baked")
	environment := harnessTestFakeNodeTools(t, root, filepath.Join(root, "installs"))
	environment["DSH_ACP_DATA_DIR"] = filepath.Join(root, "data")
	environment["MJ_TEST_BAKED_HARNESS_ROOT"] = baked
	environment["XDG_CACHE_HOME"] = filepath.Join(root, "cache")
	pin := core.Pin(core.HarnessKindDsh)
	harnessTestCompleteFake(t, filepath.Join(baked, "harnesses/dsh"), core.HarnessKindDsh, pin.InstallID, pin.Entrypoint)
	bakedEntry := filepath.Join(core.BakedHarnessInstallDir(baked, core.HarnessKindDsh), pin.Entrypoint)
	ambient := filepath.Join(root, "bin/dsh-acp")
	fixture, err := filepath.Abs(filepath.Join("testdata", "harness_install", "bridge-version.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fixture, ambient); err != nil {
		t.Fatal(err)
	}
	policy := core.ExecutionPolicyConfiguredApprovals
	command, args := core.FallbackLaunch(core.HarnessKindDsh, policy)
	locateDsh := func(runtimePolicy core.HarnessRuntimePolicy, environment map[string]string) (Located, error) {
		return Locate(context.Background(), runtimePolicy, core.HarnessKindDsh, policy, command, args, environment)
	}
	canonical := func(path string) string {
		t.Helper()
		resolved, err := core.Canonicalize(path)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	for _, version := range []string{"0.3.0", "0.8.0", "0.8.2", "0.8.4"} {
		environment["MJ_TEST_BRIDGE_VERSION"] = "dsh-acp " + version
		located, err := locateDsh(core.HarnessRuntimePolicyAmbient, environment)
		if err != nil {
			t.Fatal(err)
		}
		want := bakedEntry
		if version == "0.8.4" {
			want = canonical(ambient)
		}
		if located.Command != want {
			t.Fatalf("%s: %s, want %s", version, located.Command, want)
		}
		if len(located.Args) != 0 {
			t.Fatalf("%s: %q", version, located.Args)
		}
		if prompt, ok := located.Environment["DSH_ACP_SYSTEM_PROMPT"]; !ok || prompt != "" {
			t.Fatalf("%s: %v", version, located.Environment)
		}
		if home := located.Environment["DSH_ACP_DSH_HOME"]; home != filepath.Join(root, "data/dsh-home") {
			t.Fatalf("%s: %s", version, home)
		}
	}
	managed, err := locateDsh(core.HarnessRuntimePolicyManaged, environment)
	if err != nil {
		t.Fatal(err)
	}
	if managed.Command != bakedEntry {
		t.Fatal(managed.Command)
	}
	image, err := locateDsh(core.HarnessRuntimePolicyImage, environment)
	if err != nil {
		t.Fatal(err)
	}
	if image.Command != canonical(ambient) {
		t.Fatal(image.Command)
	}
	if prompt, ok := image.Environment["DSH_ACP_SYSTEM_PROMPT"]; !ok || prompt != "" {
		t.Fatal(image.Environment)
	}
	if len(image.Args) != 0 {
		t.Fatalf("%q", image.Args)
	}
	bridge, _ := core.NpmBridgeFor(core.HarnessKindDsh)
	for _, launch := range []struct {
		command string
		args    []string
	}{
		{"dsh-acp", []string{}},
		{"sh", []string{"-c", bridge.BootstrapScript()}},
	} {
		for _, runtimePolicy := range []core.HarnessRuntimePolicy{core.HarnessRuntimePolicyManaged, core.HarnessRuntimePolicyAmbient, core.HarnessRuntimePolicyImage} {
			located, err := Locate(context.Background(), runtimePolicy, core.HarnessKindDsh, policy, launch.command, launch.args, environment)
			if err != nil {
				t.Fatal(err)
			}
			if located.Command == "sh" || len(located.Args) != 0 {
				t.Fatalf("%v %s: %s %q", runtimePolicy, launch.command, located.Command, located.Args)
			}
		}
	}
	missing := maps.Clone(environment)
	delete(missing, "DSH_ACP_DATA_DIR")
	if _, err := Locate(context.Background(), core.HarnessRuntimePolicyImage, core.HarnessKindDsh, policy, command, args, missing); err == nil || !strings.Contains(err.Error(), "DSH_ACP_DATA_DIR") {
		t.Fatal(err)
	}
	for _, runtimePolicy := range []core.HarnessRuntimePolicy{core.HarnessRuntimePolicyManaged, core.HarnessRuntimePolicyAmbient, core.HarnessRuntimePolicyImage} {
		custom := []string{"-c", "exec custom-dsh"}
		result, err := Locate(context.Background(), runtimePolicy, core.HarnessKindDsh, policy, "sh", custom, environment)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(result.Args, custom) {
			t.Fatalf("%v: %q", runtimePolicy, result.Args)
		}
	}
}

func TestCollectedWritableHarnessUsesBakedAfterWaitingForInstallerLock(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	cache := filepath.Join(root, "cache")
	baked := filepath.Join(root, "baked")
	kind := core.HarnessKindOpenCode
	selected := core.Pin(kind)
	for _, parent := range []string{cache, filepath.Join(baked, "harnesses")} {
		harnessTestCompleteFake(t, filepath.Join(parent, kind.ID()), kind, selected.InstallID, selected.Entrypoint)
	}
	install := core.ManagedHarnessInstallDir(cache, kind)
	lockHandle, err := openLock(filepath.Join(cache, kind.ID(), installLockFile))
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lockFile(context.Background(), lockHandle, false, "test installer lock")
	if err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{"MJ_TEST_BAKED_HARNESS_ROOT": baked}
	type result struct {
		managed *ManagedHarness
		err     error
	}
	resolving := make(chan result, 1)
	go func() {
		managed, err := resolveAtAsync(context.Background(), cache, kind, core.ExecutionPolicyConfiguredApprovals, environment)
		resolving <- result{managed, err}
	}()
	// The resolver checked the complete writable cache and waits on the
	// held installer lock.
	select {
	case got := <-resolving:
		t.Fatalf("the resolver did not wait for the installer lock: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
	if err := os.RemoveAll(install); err != nil {
		t.Fatal(err)
	}
	lock.Drop()
	got := <-resolving
	if got.err != nil {
		t.Fatal(got.err)
	}
	defer got.managed.Release()
	if got.managed.Entrypoint != filepath.Join(core.BakedHarnessInstallDir(baked, kind), selected.Entrypoint) ||
		got.managed.LeasePath != nil || got.managed.CacheRoot != nil {
		t.Fatalf("%+v", got.managed)
	}
	if _, err := os.Stat(install); !os.IsNotExist(err) {
		t.Fatal("the collected cache was reinstalled")
	}
}

func TestBakedHarnessesPreserveWritableCacheAndLaunchOverrides(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	cache := filepath.Join(root, "cache")
	baked := filepath.Join(root, "baked")
	environment := harnessTestFakeNodeTools(t, root, filepath.Join(root, "installs"))
	environment["HOME"] = filepath.Join(root, "home")
	environment["MJ_TEST_BAKED_HARNESS_ROOT"] = baked
	environment["XDG_CACHE_HOME"] = filepath.Join(root, "xdg")
	environment[core.HarnessKindAntigravity.HomeEnv()] = filepath.Join(root, "agy-home")
	environment["DSH_ACP_DATA_DIR"] = filepath.Join(root, "dsh-home")
	ctx := context.Background()
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}
	for _, check := range []struct {
		kind     core.HarnessKind
		variable string
	}{
		{core.HarnessKindDsh, "DSH_ACP_DSH_HOME"},
		{core.HarnessKindCodex, "CODEX_PATH"},
		{core.HarnessKindClaude, "CLAUDE_CODE_EXECUTABLE"},
		{core.HarnessKindMuse, "MUSE_CLI"},
		{core.HarnessKindOpenCode, "OPENCODE_DISABLE_AUTOUPDATE"},
		{core.HarnessKindAntigravity, "AGY_CLI_DISABLE_AUTO_UPDATE"},
	} {
		kind := check.kind
		selected := core.Pin(kind)
		harnessTestCompleteFake(t, filepath.Join(baked, "harnesses", kind.ID()), kind, selected.InstallID, selected.Entrypoint)
		dir := core.BakedHarnessInstallDir(baked, kind)
		if err := os.Remove(filepath.Join(dir, core.LeaseFile)); err != nil {
			t.Fatal(err)
		}
		if kind == core.HarnessKindMuse {
			harnessTestExecutable(t, filepath.Join(dir, "node_modules/.bin/muse-acp"), "#!/bin/sh\nexit 0\n")
		}
		command, args := core.FallbackLaunch(kind, core.ExecutionPolicyConfiguredApprovals)
		for _, policy := range []core.HarnessRuntimePolicy{core.HarnessRuntimePolicyManaged, core.HarnessRuntimePolicyAmbient} {
			located, err := Locate(ctx, policy, kind, core.ExecutionPolicyConfiguredApprovals, command, args, environment)
			if err != nil {
				t.Fatalf("%s %v: %v", kind, policy, err)
			}
			if located.Entrypoint == nil || *located.Entrypoint != filepath.Join(dir, selected.Entrypoint) {
				t.Fatalf("%s %v: entrypoint %v", kind, policy, located.Entrypoint)
			}
			if located.Managed == nil || located.Managed.LeasePath != nil {
				t.Fatalf("%s %v: a baked install took a lease", kind, policy)
			}
			located.Managed.Release()
		}
		managed, err := resolveAtAsync(ctx, cache, kind, core.ExecutionPolicyConfiguredApprovals, environment)
		if err != nil {
			t.Fatal(err)
		}
		if managed.Entrypoint != filepath.Join(dir, selected.Entrypoint) {
			t.Fatalf("%s: entrypoint %s", kind, managed.Entrypoint)
		}
		if _, ok := managed.Environment[check.variable]; !ok {
			t.Fatalf("%s: environment %v lacks %s", kind, managed.Environment, check.variable)
		}
		if managed.LeasePath != nil || managed.CacheRoot != nil {
			t.Fatalf("%s: a baked install named a lease or cache", kind)
		}
		if exists(cache) || exists(filepath.Join(root, "xdg")) || exists(filepath.Join(dir, core.LeaseFile)) {
			t.Fatalf("%s: a baked install wrote a cache or lease", kind)
		}
		if kind == core.HarnessKindMuse && managed.Command != filepath.Join(dir, "node_modules/.bin/muse-acp") {
			t.Fatalf("Muse command %s", managed.Command)
		}
		managed.Release()
		for _, relative := range []bool{false, true} {
			noCache := maps.Clone(environment)
			delete(noCache, "HOME")
			delete(noCache, "XDG_CACHE_HOME")
			if relative {
				noCache["XDG_CACHE_HOME"] = "relative-cache"
			}
			resolved, err := resolveWithEnvironment(ctx, kind, core.ExecutionPolicyConfiguredApprovals, noCache)
			if err != nil {
				t.Fatalf("%s without a cache: %v", kind, err)
			}
			if resolved.Entrypoint != filepath.Join(dir, selected.Entrypoint) || resolved.LeasePath != nil || resolved.CacheRoot != nil {
				t.Fatalf("%s without a cache: %+v", kind, resolved)
			}
			resolved.Release()
			delete(noCache, "MJ_TEST_BAKED_HARNESS_ROOT")
			want := "HOME or XDG_CACHE_HOME"
			if relative {
				want = "must be absolute"
			}
			if _, err := resolveWithEnvironment(ctx, kind, core.ExecutionPolicyConfiguredApprovals, noCache); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%s without a cache or baked install: %v", kind, err)
			}
		}
		harnessTestCompleteFake(t, filepath.Join(cache, kind.ID()), kind, selected.InstallID, selected.Entrypoint)
		writable, err := resolveAtAsync(ctx, cache, kind, core.ExecutionPolicyConfiguredApprovals, environment)
		if err != nil {
			t.Fatal(err)
		}
		if writable.Entrypoint != filepath.Join(core.ManagedHarnessInstallDir(cache, kind), selected.Entrypoint) || writable.LeasePath == nil {
			t.Fatalf("%s: the writable cache did not win: %s", kind, writable.Entrypoint)
		}
		writable.Release()
		cached := core.ManagedHarnessInstallDir(cache, kind)
		if err := os.Remove(filepath.Join(cached, core.ManifestFile)); err != nil {
			t.Fatal(err)
		}
		incomplete, err := resolveAtAsync(ctx, cache, kind, core.ExecutionPolicyConfiguredApprovals, environment)
		if err != nil {
			t.Fatal(err)
		}
		if incomplete.Entrypoint != filepath.Join(dir, selected.Entrypoint) || incomplete.LeasePath != nil || incomplete.CacheRoot != nil {
			t.Fatalf("%s: an incomplete cache won over the baked install: %s", kind, incomplete.Entrypoint)
		}
		if exists(filepath.Join(cached, core.ManifestFile)) {
			t.Fatalf("%s: the incomplete cache was repaired", kind)
		}
		incomplete.Release()
		if err := os.RemoveAll(cache); err != nil {
			t.Fatal(err)
		}
		if kind == core.HarnessKindCodex {
			stale, err := json.Marshal(core.ManagedHarnessManifestForInstall(kind, "stale"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, core.ManifestFile), stale, 0o644); err != nil {
				t.Fatal(err)
			}
			fallback, err := resolveAtAsync(ctx, cache, kind, core.ExecutionPolicyConfiguredApprovals, environment)
			if err != nil {
				t.Fatal(err)
			}
			if fallback.LeasePath == nil || fallback.Entrypoint != filepath.Join(core.ManagedHarnessInstallDir(cache, kind), selected.Entrypoint) {
				t.Fatalf("a stale baked install was used: %s", fallback.Entrypoint)
			}
			fallback.Release()
			if err := os.RemoveAll(cache); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestNpmCacheIsTemporaryOnSuccessAndFailure(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	staging := filepath.Join(root, "staging")
	if err := os.Mkdir(staging, 0o777); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	harnessTestExecutable(t, filepath.Join(bin, "npm"), `#!/bin/sh
case "$npm_config_cache" in */.install-npm-cache-*) ;; *) exit 72 ;; esac
mkdir -p "$npm_config_cache/_cacache"
if [ "$1" = install-scripts ]; then
    echo "$npm_config_cache" >> "$MJ_CACHE_RECEIPT"
    echo '{"allowScripts":[]}'
    exit 0
fi
[ "$1" = ci ] && [ "$5" = --cache ] && [ "$6" = "$npm_config_cache" ] || exit 71
echo "$npm_config_cache" > "$MJ_CACHE_RECEIPT"
exit "$MJ_NPM_STATUS"
`)
	for _, status := range []string{"0", "1"} {
		environment := map[string]string{
			"PATH":             bin + ":/usr/bin:/bin",
			"MJ_CACHE_RECEIPT": filepath.Join(root, "receipt"),
			"MJ_NPM_STATUS":    status,
			"npm_config_cache": filepath.Join(root, "wrong-cache"),
		}
		err := installNpm(context.Background(), staging, []byte("{}"), []byte("{}"), core.HarnessKindCodex, environment, &ManagedNodeRuntime{Npm: filepath.Join(bin, "npm")})
		if (err == nil) != (status == "0") {
			t.Fatalf("status %s: %v", status, err)
		}
		used, readErr := os.ReadFile(filepath.Join(root, "receipt"))
		if readErr != nil {
			t.Fatal(readErr)
		}
		if !strings.Contains(string(used), ".install-npm-cache-") {
			t.Fatalf("%q", used)
		}
		paths := strings.Split(strings.TrimSpace(string(used)), "\n")
		want := 1
		if status == "0" {
			want = 2
		}
		if len(paths) != want {
			t.Fatalf("%q", paths)
		}
		for _, path := range paths {
			if path != paths[0] {
				t.Fatalf("%q", paths)
			}
		}
		if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
			t.Fatalf("the npm cache %s outlived the install: %v", paths[0], err)
		}
		if _, err := os.Stat(filepath.Join(root, "wrong-cache")); !os.IsNotExist(err) {
			t.Fatal("the inherited npm cache was used")
		}
	}
}

func TestBakedNodeReceiptAndPathSkipSubprocessesAndWrites(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	metadata, err := runtimeManifest("node")
	if err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{
		"MJ_TEST_BAKED_HARNESS_ROOT": root,
		"HOME":                       filepath.Join(root, "unused-home"),
	}
	baked, ok, err := bakedNodeDir(environment, metadata)
	if err != nil || ok || baked == "" {
		t.Fatalf("missing baked directory: %q %v %v", baked, ok, err)
	}
	for _, name := range []string{"node", "npm", "npx"} {
		path := filepath.Join(baked, "bin", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 99\n"), 0o555); err != nil {
			t.Fatal(err)
		}
	}
	receipt, err := json.Marshal(core.BakedNodeManifestCurrent())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baked, core.BakedNodeManifestFile), receipt, 0o644); err != nil {
		t.Fatal(err)
	}
	readOnlyEnv := maps.Clone(environment)
	readOnlyEnv["XDG_CACHE_HOME"] = filepath.Join(root, "read-only")
	readOnlyEnv["PATH"] = filepath.Join(root, "missing")
	readOnlyCache, err := core.ManagedNodeCacheRoot(readOnlyEnv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(readOnlyCache, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readOnlyCache, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnlyCache, 0755) })
	readOnlyNode, err := ensureNodeRuntimeWithMinimum(context.Background(), readOnlyEnv, core.NodeMinimumVersion)
	if err != nil || readOnlyNode == nil || readOnlyNode.Path() != baked || readOnlyNode.LeasePath() != nil {
		t.Fatalf("read-only cache did not use baked Node: %v %v", readOnlyNode, err)
	}
	readOnlyNode.Release()
	if _, err := os.Stat(filepath.Join(readOnlyCache, installLockFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read-only cache lock was touched: %v", err)
	}
	if err := os.Chmod(readOnlyCache, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(readOnlyCache, filepath.Base(baked)), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readOnlyCache, 0555); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		readOnlyEnv["PATH"] = filepath.Join(root, "missing")
		readOnlyNode, err = ensureNodeRuntimeWithMinimum(context.Background(), readOnlyEnv, core.NodeMinimumVersion)
		if err != nil || readOnlyNode == nil || readOnlyNode.Path() != baked || readOnlyNode.LeasePath() != nil {
			t.Fatalf("lockless read-only cache did not use baked Node: %v %v", readOnlyNode, err)
		}
		readOnlyNode.Release()
		if _, err := os.Stat(filepath.Join(readOnlyCache, installLockFile)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("lockless read-only cache acquired a lock: %v", err)
		}
	}
	environment["PATH"] = filepath.Join(root, "missing")
	ctx := context.Background()
	selected, err := ensureNodeRuntimeWithMinimum(ctx, environment, core.NodeMinimumVersion)
	if err != nil || selected == nil {
		t.Fatalf("%v %v", selected, err)
	}
	if selected.Path() != baked || selected.LeasePath() != nil {
		t.Fatalf("%s %v", selected.Path(), selected.LeasePath())
	}
	oldBin := filepath.Join(root, "old-node")
	harnessTestExecutable(t, filepath.Join(oldBin, "node"), "#!/bin/sh\necho v18.0.0\n")
	environment["PATH"] = oldBin
	replacement, err := ensureNodeRuntimeWithMinimum(ctx, environment, core.NodeMinimumVersion)
	if err != nil || replacement == nil || replacement.Path() != baked {
		t.Fatalf("%v %v", replacement, err)
	}
	if again, err := ensureNodeRuntimeWithMinimum(ctx, environment, core.NodeMinimumVersion); err != nil || again == nil || again.Source != "baked" {
		t.Fatalf("%v %v", again, err)
	}
	if _, err := os.Stat(filepath.Join(root, "unused-home")); !os.IsNotExist(err) {
		t.Fatal("the baked runtime wrote a cache")
	}
	if _, err := os.Stat(filepath.Join(baked, core.LeaseFile)); !os.IsNotExist(err) {
		t.Fatal("the baked runtime took a lease")
	}
	for _, relative := range []bool{false, true} {
		noCache := maps.Clone(environment)
		delete(noCache, "HOME")
		delete(noCache, "XDG_CACHE_HOME")
		noCache["PATH"] = filepath.Join(root, "missing")
		if relative {
			noCache["XDG_CACHE_HOME"] = "relative-cache"
		}
		selected, err := ensureNodeRuntimeWithMinimum(ctx, noCache, core.NodeMinimumVersion)
		if err != nil || selected == nil || selected.Path() != baked || selected.LeasePath() != nil {
			t.Fatalf("without a cache: %v %v", selected, err)
		}
		delete(noCache, "MJ_TEST_BAKED_HARNESS_ROOT")
		noCache["PATH"] = filepath.Join(root, "missing")
		want := "HOME or XDG_CACHE_HOME"
		if relative {
			want = "must be absolute"
		}
		if _, err := ensureNodeRuntimeWithMinimum(ctx, noCache, core.NodeMinimumVersion); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("without a cache or baked runtime: %v", err)
		}
	}
	environment["XDG_CACHE_HOME"] = filepath.Join(root, "writable")
	cachedRoot, err := core.ManagedNodeCacheRoot(environment)
	if err != nil {
		t.Fatal(err)
	}
	cached := filepath.Join(cachedRoot, filepath.Base(baked))
	if err := os.MkdirAll(cached, 0o777); err != nil {
		t.Fatal(err)
	}
	environment["PATH"] = filepath.Join(root, "missing")
	fallback, err := ensureNodeRuntimeWithMinimum(ctx, environment, core.NodeMinimumVersion)
	if err != nil || fallback == nil || fallback.Path() != baked || fallback.LeasePath() != nil {
		t.Fatalf("an unusable cache won over the baked runtime: %v %v", fallback, err)
	}
	for _, leftover := range []string{"bin", core.LeaseFile} {
		if _, err := os.Stat(filepath.Join(cached, leftover)); !os.IsNotExist(err) {
			t.Fatalf("the unusable cache was written: %s", leftover)
		}
	}
	lockHandle, err := openLock(filepath.Join(cachedRoot, installLockFile))
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lockFile(ctx, lockHandle, false, "test installer lock")
	if err != nil {
		t.Fatal(err)
	}
	type installed struct {
		node *ManagedNodeRuntime
		err  error
	}
	installing := make(chan installed, 1)
	installDone := make(chan struct{})
	go func() {
		defer close(installDone)
		node, err := ensureNodeRuntimeWithMinimum(ctx, environment, core.NodeMinimumVersion)
		installing <- installed{node, err}
	}()
	t.Cleanup(func() {
		lock.Drop()
		<-installDone
		select {
		case remaining := <-installing:
			if remaining.node != nil {
				remaining.node.Release()
			}
		default:
		}
	})
	select {
	case got := <-installing:
		t.Fatalf("the installer did not wait for its lock: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
	if err := os.RemoveAll(cached); err != nil {
		t.Fatal(err)
	}
	lock.Drop()
	node := <-installing
	if node.err != nil || node.node.Path() != baked || node.node.LeasePath() != nil {
		t.Fatalf("%+v", node)
	}
	if _, err := os.Stat(cached); !os.IsNotExist(err) {
		t.Fatal("the cache was reinstalled")
	}
	if usable, err := bakedNodeIsUsable(baked, "99.0.0", metadata); err != nil || usable {
		t.Fatalf("%v %v", usable, err)
	}
	var missingInterpreter map[string]any
	encoded, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &missingInterpreter); err != nil {
		t.Fatal(err)
	}
	missingInterpreter["platforms"].(map[string]any)[harnessTestCurrentNodePlatform(t)].(map[string]any)["interpreter"] = filepath.Join(root, "missing-interpreter")
	if usable, err := bakedNodeIsUsable(baked, core.NodeMinimumVersion, missingInterpreter); err != nil || usable {
		t.Fatalf("%v %v", usable, err)
	}
	if err := os.WriteFile(filepath.Join(baked, core.BakedNodeManifestFile), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if usable, err := bakedNodeIsUsable(baked, core.NodeMinimumVersion, metadata); err != nil || usable {
		t.Fatalf("%v %v", usable, err)
	}
}

// The recorded install root is compared against /proc/<pid>/exe, which
// reports the resolved executable path: a cache reached through a
// symlink must record the real directory, and an unresolvable path
// records none rather than a root the kernel would never report.
func TestResolvedInstallRootFollowsSymlinksAndRefusesMissingPaths(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	real := filepath.Join(root, "real-cache")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "cache-link")
	if err := core.InstallDirectoryLink(real, link); err != nil {
		t.Fatal(err)
	}
	want, err := core.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	if got := resolvedInstallRoot(link); got != want {
		t.Fatalf("resolved root %q, want %q", got, want)
	}
	if got := resolvedInstallRoot(filepath.Join(root, "missing")); got != "" {
		t.Fatalf("missing install resolved to %q, want none", got)
	}
}

func TestNodeZipRejectsUnsafeEntries(t *testing.T) {
	for _, name := range []string{"../escape", "/absolute", "C:/drive", `folder/../escape`, `folder\escape`} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			archive := filepath.Join(dir, "node.zip")
			file, err := os.Create(archive)
			if err != nil {
				t.Fatal(err)
			}
			z := zip.NewWriter(file)
			if _, err := z.Create("node/"); err != nil {
				t.Fatal(err)
			}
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
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			if err := extractRuntimeZip(context.Background(), archive, filepath.Join(dir, "out"), "node"); err == nil {
				t.Fatal("accepted unsafe entry")
			}
		})
	}
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		archive := filepath.Join(dir, "node.zip")
		file, err := os.Create(archive)
		if err != nil {
			t.Fatal(err)
		}
		z := zip.NewWriter(file)
		if _, err := z.Create("node/"); err != nil {
			t.Fatal(err)
		}
		h := &zip.FileHeader{Name: "node/link"}
		h.SetMode(os.ModeSymlink | 0777)
		if _, err := z.CreateHeader(h); err != nil {
			t.Fatal(err)
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		if err := extractRuntimeZip(context.Background(), archive, filepath.Join(dir, "out"), "node"); err == nil {
			t.Fatal("accepted symlink")
		}
	})
}

func TestWindowsManagedNodePathPreservesQuotedEntries(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows environment keys")
	}
	bin := filepath.Join(t.TempDir(), "node")
	original := `"C:\Program Files\tool;extra";C:\other`
	environment := map[string]string{"PATH": "losing", "Path": original}
	if err := prependPath(environment, bin); err != nil {
		t.Fatal(err)
	}
	want := bin + ";" + original
	if got := environment["Path"]; got != want {
		t.Fatalf("Path = %q, want %q", got, want)
	}
	if environment["PATH"] != "losing" {
		t.Fatal("changed a non-selected spelling")
	}
	if err := prependPath(environment, strings.ToUpper(bin)); err != nil {
		t.Fatal(err)
	}
	if got := environment["Path"]; got != want {
		t.Fatalf("second prepend = %q, want %q", got, want)
	}
}

func TestWindowsManagedNodePathQuotesSemicolonInCacheRoot(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows PATH")
	}
	bin := filepath.Join(t.TempDir(), "cache;root", "node")
	original := `"C:\tools;extra";C:\more`
	environment := map[string]string{"Path": original}
	if err := prependPath(environment, bin); err != nil {
		t.Fatal(err)
	}
	want := `"` + bin + `";` + original
	if got := environment["Path"]; got != want {
		t.Fatalf("Path = %q, want %q", got, want)
	}
	if err := prependPath(environment, strings.ToUpper(bin)); err != nil {
		t.Fatal(err)
	}
	if got := environment["Path"]; got != want {
		t.Fatalf("second prepend = %q, want %q", got, want)
	}
}

func TestWindowsNodeMirrorKeyIsCaseInsensitive(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows environment keys")
	}
	got, err := nodeDistributionURL(map[string]string{"NodeJS_Org_Mirror": "https://mirror.example"}, "node.zip")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "https://mirror.example/") {
		t.Fatalf("mirror ignored: %s", got)
	}
}

func TestWindowsRepairMissingManagedNode(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows filesystem semantics")
	}
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	root := filepath.Join(temp, "node")
	first, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	install := first.Path()
	first.Release()
	if err := os.Remove(filepath.Join(install, "node.exe")); err != nil {
		t.Fatal(err)
	}
	repaired, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer repaired.Release()
	if _, err := os.Stat(filepath.Join(repaired.Path(), "node.exe")); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsMissingLeaseRepublishesPartialNode(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows publication semantics")
	}
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 1)
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	root := filepath.Join(temp, "node")
	first, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	install := first.Path()
	first.Release()
	for _, name := range []string{core.LeaseFile, "lib/filler/0"} {
		if err := os.Remove(filepath.Join(install, filepath.FromSlash(name))); err != nil {
			t.Fatal(err)
		}
	}
	stale := filepath.Join(install, "partial-marker")
	if err := os.WriteFile(stale, nil, 0600); err != nil {
		t.Fatal(err)
	}
	repaired, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer repaired.Release()
	if _, err := os.Stat(filepath.Join(install, "lib", "filler", "0")); err != nil {
		t.Fatalf("fresh install did not restore archive file: %v", err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("partial tree survived publication: %v", err)
	}
	if _, err := os.Stat(filepath.Join(install, core.LeaseFile)); err != nil {
		t.Fatalf("fresh install missing lease: %v", err)
	}
}

func TestWindowsNodeProbeSerializesWithRepair(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows file semantics")
	}
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, env := harnessTestFakeNodeServer(t, archive, temp)
	env["LocalAppData"] = temp
	env["MJ_TEST_BAKED_HARNESS_ROOT"] = filepath.Join(temp, "no-baked-install")
	root, err := core.ManagedNodeCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	first, err := installManagedNode(context.Background(), root, env, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	install := first.Path()
	first.Release()
	block := filepath.Join(temp, "probe")
	probeEnv := maps.Clone(env)
	probeEnv["MJ_TEST_BLOCK_NODE_PROBE"] = block
	probeDone := make(chan error, 1)
	repairDone := make(chan error, 1)
	var workers sync.WaitGroup
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { _ = os.WriteFile(block+".release", nil, 0600) }) }
	workers.Add(1)
	go func() {
		defer workers.Done()
		node, err := ensureNodeRuntimeWithMinimum(context.Background(), probeEnv, core.NodeMinimumVersion)
		if node != nil {
			node.Release()
		}
		probeDone <- err
	}()
	t.Cleanup(func() { release(); workers.Wait() })
	deadline := time.After(15 * time.Second)
	for {
		if _, err := os.Stat(block + ".started"); err == nil {
			break
		}
		select {
		case err := <-probeDone:
			t.Fatalf("probe exited before starting: %v", err)
		case <-deadline:
			t.Fatal("probe did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	lockFile, err := openLock(filepath.Join(root, installLockFile))
	if err != nil {
		t.Fatal(err)
	}
	locked, err := harnessTryLock(lockFile, false)
	lockFile.Close()
	if err != nil || locked {
		t.Fatalf("probe ran without the install lock: locked=%v err=%v", locked, err)
	}
	if err := os.Remove(filepath.Join(install, "node_modules", "npm", "bin", "npm-cli.js")); err != nil {
		t.Fatal(err)
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		node, err := installManagedNode(context.Background(), root, maps.Clone(env), metadata, core.NodeMinimumVersion)
		if node != nil {
			node.Release()
		}
		repairDone <- err
	}()
	select {
	case err := <-repairDone:
		t.Fatalf("repair passed the active probe: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := <-probeDone; err != nil {
		t.Fatalf("probe: %v", err)
	}
	if err := <-repairDone; err != nil {
		if !strings.Contains(err.Error(), "still in use") {
			t.Fatalf("repair: %v", err)
		}
		node, retryErr := installManagedNode(context.Background(), root, maps.Clone(env), metadata, core.NodeMinimumVersion)
		if retryErr != nil {
			t.Fatalf("repair retry: %v", retryErr)
		}
		node.Release()
	}
	if _, err := os.Stat(filepath.Join(install, core.LeaseFile)); err != nil {
		t.Fatalf("install was left unpublished: %v", err)
	}
}

func TestNodeOnPathIsInManagedCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX ambient Node selection")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "install", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "node"), nil, 0755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(filepath.Join(bin, "node"), filepath.Join(outside, "node")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{bin, outside} {
		if !nodePathIsInCache(filepath.Join(path, "node"), root) {
			t.Fatalf("managed Node on PATH %q was not recognized", path)
		}
	}
	if nodePathIsInCache(filepath.Join(outside, "node"), filepath.Join(root, "other")) {
		t.Fatal("unrelated cache matched")
	}
}

func TestNonExecutableNodeBeforeManagedRuntimeKeepsLease(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, env := harnessTestFakeNodeServer(t, archive, temp)
	env["XDG_CACHE_HOME"] = temp
	root, err := core.ManagedNodeCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := installManagedNode(context.Background(), root, env, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	bin := nodeBinDir(installed.Path())
	installed.Release()
	decoy := filepath.Join(temp, "decoy")
	if err := os.Mkdir(decoy, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(decoy, "node"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	env["PATH"] = decoy + string(os.PathListSeparator) + bin
	node, err := ensureNodeRuntimeWithMinimum(context.Background(), env, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	if node == nil || node.LeasePath() == nil {
		t.Fatal("managed Node selected without a lease")
	}
	node.Release()
	// An ambient node must not probe managed npm or npx without a lease either.
	harnessTestExecutable(t, filepath.Join(decoy, "node"), fmt.Sprintf("#!/bin/sh\necho v%s\n", core.NodeVersion))
	selected, found := FindExecutableOnPath("npm", env["PATH"], true)
	if !found || !nodePathIsInCache(selected, root) {
		t.Fatal("ambient probe selected managed npm without its lease")
	}
}

func TestWindowsCollectObsoleteManagedNodeWithoutLiveLease(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows filesystem semantics")
	}
	root := t.TempDir()
	obsolete := filepath.Join(root, "node-old")
	if err := os.MkdirAll(obsolete, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(obsolete, "data"), []byte("old"), 0666); err != nil {
		t.Fatal(err)
	}
	f, err := openLock(filepath.Join(obsolete, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	lease, err := AcquireSupervisorLease(filepath.Join(obsolete, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := gcNodeRoot(root, "node-current"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(obsolete); err != nil {
		t.Fatalf("live lease not protected: %v", err)
	}
	lease.Drop()
	if err := gcNodeRoot(root, "node-current"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(obsolete); !os.IsNotExist(err) {
		t.Fatalf("obsolete install remains: %v", err)
	}
}

func TestWindowsDirectoryRenameWithOpenLease(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "old")
	if err := os.Mkdir(dir, 0777); err != nil {
		t.Fatal(err)
	}
	f, err := openLock(filepath.Join(dir, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Rename(dir, filepath.Join(root, "new")); err == nil {
		t.Fatal("Windows unexpectedly renamed a directory with an open lease")
	}
}

func TestWindowsRepairSerializesResolutionAndSupervisorLease(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows filesystem semantics")
	}
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	root := filepath.Join(temp, "node")
	first, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	install := first.Path()
	first.Release()
	if err := os.Remove(filepath.Join(install, "node.exe")); err != nil {
		t.Fatal(err)
	}
	reached := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	var resumeOnce sync.Once
	var workers sync.WaitGroup
	registerNodeExtractionHook(root, func(index int) {
		if index == 0 {
			once.Do(func() { close(reached); <-resume })
		}
	})
	type result struct {
		runtime *ManagedNodeRuntime
		err     error
	}
	repair := make(chan result, 1)
	competing := make(chan result, 1)
	supervisor := make(chan *core.FileLock, 1)
	supervisorErr := make(chan error, 1)
	workers.Add(1)
	go func() {
		defer workers.Done()
		v, err := installManagedNode(context.Background(), root, maps.Clone(environment), metadata, core.NodeMinimumVersion)
		repair <- result{v, err}
	}()
	t.Cleanup(func() {
		resumeOnce.Do(func() { close(resume) })
		workers.Wait()
		for _, results := range []chan result{repair, competing} {
			select {
			case remaining := <-results:
				if remaining.runtime != nil {
					remaining.runtime.Release()
				}
			default:
			}
		}
		select {
		case lease := <-supervisor:
			lease.Drop()
		default:
		}
	})
	select {
	case <-reached:
	case early := <-repair:
		if early.runtime != nil {
			early.runtime.Release()
		}
		t.Fatalf("repair exited before extraction: %v", early.err)
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		v, err := installManagedNode(context.Background(), root, maps.Clone(environment), metadata, core.NodeMinimumVersion)
		competing <- result{v, err}
	}()
	workers.Add(1)
	go func() {
		defer workers.Done()
		lease, err := AcquireSupervisorLease(filepath.Join(install, core.LeaseFile))
		if err != nil {
			supervisorErr <- err
			return
		}
		supervisor <- lease
	}()
	select {
	case v := <-competing:
		if v.runtime != nil {
			v.runtime.Release()
		}
		t.Fatalf("resolution passed while repair was incomplete: %v", v.err)
	case err := <-supervisorErr:
		t.Fatalf("supervisor failed during repair: %v", err)
	case lease := <-supervisor:
		lease.Drop()
		t.Fatal("supervisor leased an incomplete install")
	case <-time.After(100 * time.Millisecond):
	}
	resumeOnce.Do(func() { close(resume) })
	a := <-repair
	if a.err != nil {
		t.Fatal(a.err)
	}
	defer a.runtime.Release()
	b := <-competing
	if b.err != nil {
		t.Fatal(b.err)
	}
	defer b.runtime.Release()
	select {
	case lease := <-supervisor:
		lease.Drop()
	case err := <-supervisorErr:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor lease did not complete")
	}
}

func TestWindowsInterruptedRepairCannotLeasePartialInstallAndRetries(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows filesystem semantics")
	}
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, environment := harnessTestFakeNodeServer(t, archive, temp)
	root := filepath.Join(temp, strings.Repeat("deep-directory-", 10), strings.Repeat("deep-directory-", 10), "node")
	if len(root) <= 260 || strings.HasPrefix(root, `\\?\`) {
		t.Fatalf("test needs an unprefixed path longer than MAX_PATH: %q", root)
	}
	first, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	install := first.Path()
	first.Release()
	if err := os.Remove(filepath.Join(install, "node.exe")); err != nil {
		t.Fatal(err)
	}
	blockerPath := filepath.Join(install, "blocker")
	if err := os.WriteFile(blockerPath, []byte("held"), 0666); err != nil {
		t.Fatal(err)
	}
	blocker, err := os.Open(blockerPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion); err == nil {
		blocker.Close()
		t.Fatal("repair unexpectedly removed open file")
	}
	if lease, err := AcquireSupervisorLease(filepath.Join(install, core.LeaseFile)); err == nil {
		lease.Drop()
		blocker.Close()
		t.Fatal("partially removed install could be leased")
	} else if !errors.Is(err, fs.ErrNotExist) {
		blocker.Close()
		t.Fatalf("opening removed lease: %v", err)
	}
	if err := blocker.Close(); err != nil {
		t.Fatal(err)
	}
	repaired, err := installManagedNode(context.Background(), root, environment, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	repaired.Release()
}

// The cache-hit path must retry collection after an older supervisor exits.
func TestCachedNodeHitCollectsObsoleteOnlyAfterLeaseReleased(t *testing.T) {
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, env := harnessTestFakeNodeServer(t, archive, temp)
	env["XDG_CACHE_HOME"], env["LocalAppData"] = temp, temp
	root, err := core.ManagedNodeCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := installManagedNode(context.Background(), root, env, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	installed.Release()
	old := filepath.Join(root, "node-obsolete")
	if err := os.Mkdir(old, 0755); err != nil {
		t.Fatal(err)
	}
	f, err := openLock(filepath.Join(old, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	lease, err := AcquireSupervisorLease(filepath.Join(old, core.LeaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Drop()
	abandoned := filepath.Join(root, ".install-abandoned-fixture")
	if err := os.Mkdir(abandoned, 0755); err != nil {
		t.Fatal(err)
	}
	first, err := EnsureNodeRuntime(context.Background(), maps.Clone(env))
	if err != nil {
		t.Fatal(err)
	}
	first.Release()
	if _, err := os.Stat(abandoned); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("abandoned staging remains: %v", err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("leased install was collected: %v", err)
	}
	lease.Drop()
	second, err := EnsureNodeRuntime(context.Background(), maps.Clone(env))
	if err != nil {
		t.Fatal(err)
	}
	second.Release()
	if _, err := os.Stat(old); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("obsolete install remains: %v", err)
	}
}

// A project-dependent shim reports the real interpreter from a neutral cwd;
// npm scripts must use that exact interpreter even from the staging directory.
func TestNodeShimSelectsRealInterpreterForNpmInstall(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	shimDir, realDir := filepath.Join(root, "shim"), filepath.Join(root, "real")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	realNode := filepath.Join(realDir, "node")
	log := filepath.Join(root, "runs")
	body, err := json.Marshal(map[string]string{"version": "v" + core.NodeVersion, "execPath": realNode})
	if err != nil {
		t.Fatal(err)
	}
	harnessTestExecutable(t, filepath.Join(shimDir, "node"), "#!/bin/sh\n[ \"$PWD\" = / ] || exit 7\nprintf '%s\\n' "+core.PosixQuote(string(body))+"\n")
	harnessTestExecutable(t, realNode, "#!/bin/sh\nprintf '%s\\n' "+core.PosixQuote(realNode)+" >> "+core.PosixQuote(log)+"\ncase \"$2\" in --version) echo 12;; install-scripts) echo '[]';; esac\n")
	// npm is a real shell launcher: its nested bare `node` must resolve to
	// the selected interpreter during both the probe and the install.
	if err := os.WriteFile(filepath.Join(realDir, "npm"), []byte("#!/bin/sh\nnode npm-cli.js \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "npx"), []byte("#!/usr/bin/env node\n"), 0755); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"PATH": shimDir, "XDG_CACHE_HOME": filepath.Join(root, "cache")}
	selected, err := EnsureNodeRuntime(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	defer selected.Release()
	if selected.Node != realNode || selected.Npm != filepath.Join(realDir, "npm") {
		t.Fatalf("selected %+v", selected)
	}
	if entries := filepath.SplitList(env["PATH"]); len(entries) == 0 || entries[0] != realDir {
		t.Fatalf("harness PATH does not start with real interpreter directory: %q", env["PATH"])
	}
	staging := filepath.Join(root, "staging")
	if err := os.Mkdir(staging, 0755); err != nil {
		t.Fatal(err)
	}
	if err := installNpm(context.Background(), staging, []byte("{}"), []byte("{}"), core.HarnessKindCodex, env, selected); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(root, "workspace")
	if err := os.Mkdir(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	bridge := filepath.Join(workspace, "bridge")
	if err := os.WriteFile(bridge, []byte("#!/usr/bin/env node\n"), 0755); err != nil {
		t.Fatal(err)
	}
	command, err := nodeEntrypointCommand(bridge, nil, env, selected)
	if err != nil {
		t.Fatal(err)
	}
	command.Dir = workspace
	if err := runBoundedCommandChecked(context.Background(), command, "run bridge", harnessCommandTimeout); err != nil {
		t.Fatal(err)
	}
	runs, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(runs))
	if len(lines) < 5 {
		t.Fatalf("expected version, installation and bridge runs, got %q", runs)
	}
	for _, path := range lines {
		if path != realNode {
			t.Fatalf("wrong interpreter used: %q", path)
		}
	}
}

func TestNodeShimCannotSelectAnUnleasedCachedInterpreter(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	env := map[string]string{"XDG_CACHE_HOME": root, "PATH": filepath.Join(root, "shim"), "NODEJS_ORG_MIRROR": "http://invalid.example"}
	cache, err := core.ManagedNodeCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	cachedNode := filepath.Join(cache, "obsolete", "bin", "node")
	marker := filepath.Join(root, "cached-executed")
	harnessTestExecutable(t, cachedNode, "#!/bin/sh\ntouch "+core.PosixQuote(marker)+"\n")
	harnessTestExecutable(t, filepath.Join(root, "shim", "node"), harnessTestNodeProbeScript(core.NodeVersion, cachedNode))
	selected, err := EnsureNodeRuntime(context.Background(), env)
	if selected != nil {
		selected.Release()
		t.Fatalf("unleased cache interpreter selected: %+v", selected)
	}
	if err == nil {
		t.Fatal("expected installation to reject the insecure test mirror")
	}
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unleased cached interpreter executed: %v", err)
	}
}

func TestImageToolchainRequiresCompanionsBesideRealInterpreter(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	shim, real := filepath.Join(root, "shim"), filepath.Join(root, "real")
	node := filepath.Join(real, "node")
	harnessTestExecutable(t, node, "#!/bin/sh\nexit 0\n")
	harnessTestExecutable(t, filepath.Join(shim, "node"), harnessTestNodeProbeScript(core.NodeVersion, node))
	for _, name := range []string{"npm", "npx"} {
		harnessTestExecutable(t, filepath.Join(shim, name), "#!/bin/sh\nexit 0\n")
	}
	env := map[string]string{"PATH": shim, "XDG_CACHE_HOME": filepath.Join(root, "cache")}
	selected, err := SelectNodeRuntimeFor(context.Background(), core.HarnessKindCodex, env, core.HarnessRuntimePolicyImage, NodeToolchain, true)
	if selected != nil {
		selected.Release()
		t.Fatalf("accepted mismatched companions: %+v", selected)
	}
	if err == nil {
		t.Fatal("expected missing real-interpreter companions to fail")
	}
	if _, err := os.Stat(env["XDG_CACHE_HOME"]); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("image policy touched cache: %v", err)
	}
}

func TestImageShimRejectsInterpreterInManagedCache(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	env := map[string]string{"XDG_CACHE_HOME": root, "PATH": filepath.Join(root, "shim")}
	cache, err := core.ManagedNodeCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	cachedNode := filepath.Join(cache, "old", "node")
	harnessTestExecutable(t, filepath.Join(root, "shim", "node"), harnessTestNodeProbeScript(core.NodeVersion, cachedNode))
	selected, err := SelectNodeRuntimeFor(context.Background(), core.HarnessKindCodex, env, core.HarnessRuntimePolicyImage, NodeInterpreter, false)
	if selected != nil {
		selected.Release()
		t.Fatalf("image selected managed-cache interpreter: %+v", selected)
	}
	if err == nil {
		t.Fatal("expected rejection of managed-cache interpreter")
	}
	if _, err := os.Stat(cache); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("image touched cache: %v", err)
	}
}

func TestImageRejectsSymlinkedManagedNodeAndCompanions(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	root := t.TempDir()
	env := map[string]string{"XDG_CACHE_HOME": root, "PATH": filepath.Join(root, "tools")}
	cache, err := core.ManagedNodeCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(cache, "old", "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "ran")
	cached := filepath.Join(bin, "node")
	if err := os.WriteFile(cached, []byte("#!/bin/sh\nprintf ran > "+core.PosixQuote(marker)+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	tools := env["PATH"]
	if err := os.MkdirAll(tools, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cached, filepath.Join(tools, "node")); err != nil {
		t.Fatal(err)
	}
	selected, err := SelectNodeRuntimeFor(context.Background(), core.HarnessKindCodex, env, core.HarnessRuntimePolicyImage, NodeInterpreter, false)
	if selected != nil {
		selected.Release()
		t.Fatal("image accepted a symlink into the managed cache")
	}
	if err == nil {
		t.Fatal("expected managed-cache node rejection")
	}
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cached node executed: %v", err)
	}
	if err := os.Remove(filepath.Join(tools, "node")); err != nil {
		t.Fatal(err)
	}
	harnessTestExecutable(t, filepath.Join(tools, "node"), harnessTestNodeProbeScript(core.NodeVersion, filepath.Join(tools, "node")))
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte("#!/bin/sh\nprintf ran > "+core.PosixQuote(marker)+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(bin, "npm"), filepath.Join(tools, "npm")); err != nil {
		t.Fatal(err)
	}
	harnessTestExecutable(t, filepath.Join(tools, "npx"), "#!/bin/sh\nexit 0\n")
	selected, err = SelectNodeRuntimeFor(context.Background(), core.HarnessKindCodex, env, core.HarnessRuntimePolicyImage, NodeToolchain, true)
	if selected != nil {
		selected.Release()
		t.Fatal("image accepted a symlinked managed-cache npm")
	}
	if err == nil {
		t.Fatal("expected managed-cache npm rejection")
	}
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cached npm executed: %v", err)
	}
}

func TestImageDshSelectsInterpreterBeforeBridgeProbe(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	for _, tc := range []struct {
		name, version string
		cached, want  bool
	}{
		{"supported", "24.9.0", false, true}, {"too-old", "22.0.0", false, false}, {"managed-cache-link", "24.9.0", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			if err := os.Mkdir(bin, 0755); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"PATH": bin, "XDG_CACHE_HOME": root, "DSH_ACP_DATA_DIR": root}
			node := filepath.Join(bin, "node")
			if tc.cached {
				cache, err := core.ManagedNodeCacheRoot(env)
				if err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(cache, "old", "node")
				if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, node); err != nil {
					t.Fatal(err)
				}
			} else {
				body, _ := json.Marshal(map[string]string{"version": "v" + tc.version, "execPath": node})
				core.InstallFakeCommand(bin, "node", "#!/bin/sh\nif [ \"$1\" = -p ]; then printf '%s\\n' "+core.PosixQuote(string(body))+"; else printf '%s\\n' "+core.PosixQuote(node)+" > "+core.PosixQuote(filepath.Join(root, "ran"))+"; echo 'dsh-acp "+core.DshACPVersion+"'; fi\n")
			}
			if err := os.WriteFile(filepath.Join(bin, "dsh-acp"), []byte("#!/bin/sh\nexec node bridge.js \"$@\"\n"), 0755); err != nil {
				t.Fatal(err)
			}
			command, args := core.FallbackLaunch(core.HarnessKindDsh, core.ExecutionPolicyConfiguredApprovals)
			located, err := Locate(context.Background(), core.HarnessRuntimePolicyImage, core.HarnessKindDsh, core.ExecutionPolicyConfiguredApprovals, command, args, env)
			if !tc.want {
				if err == nil {
					located.Release()
					t.Fatal("expected Node rejection")
				}
				if _, err := os.Stat(filepath.Join(root, "ran")); !errors.Is(err, fs.ErrNotExist) {
					t.Fatal("bridge ran before Node rejection")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer located.Release()
			if located.Node == nil || located.Node.Node != node || located.Node.Npm != "" {
				t.Fatalf("selected %+v", located.Node)
			}
			data, err := os.ReadFile(filepath.Join(root, "ran"))
			if err != nil || strings.TrimSpace(string(data)) != node {
				t.Fatalf("bridge interpreter %q: %v", data, err)
			}
		})
	}
}

func TestImageMissingInterpreterErrorNamesOnlyNode(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	env := map[string]string{"PATH": t.TempDir()}
	_, err := SelectNodeRuntimeFor(context.Background(), core.HarnessKindDsh, env, core.HarnessRuntimePolicyImage, NodeInterpreter, true)
	if err == nil || !strings.Contains(err.Error(), "Node.js") || strings.Contains(err.Error(), "npm") || strings.Contains(err.Error(), "npx") {
		t.Fatalf("error: %v", err)
	}
}

func TestImageMcodeInterpreterRespectsItsEngineRange(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	for _, tc := range []struct {
		version string
		want    bool
	}{{"22.18.0", false}, {"22.19.0", true}, {"23.0.0", false}, {"24.0.0", true}, {"27.0.0", false}} {
		t.Run(tc.version, func(t *testing.T) {
			bin := t.TempDir()
			harnessTestExecutable(t, filepath.Join(bin, "node"), harnessTestNodeProbeScript(tc.version, filepath.Join(bin, "node")))
			node, err := SelectNodeRuntimeFor(context.Background(), core.HarnessKindMcode, map[string]string{"PATH": bin}, core.HarnessRuntimePolicyImage, NodeInterpreter, true)
			if tc.want {
				if err != nil {
					t.Fatal(err)
				}
				node.Release()
			} else if err == nil {
				node.Release()
				t.Fatal("incompatible version accepted")
			}
		})
	}
}

func TestHealthyCachedNodeSurvivesUnreadableHousekeepingDirectory(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	if os.Geteuid() == 0 {
		t.Skip("root can list the fixture")
	}
	temp := t.TempDir()
	archive, metadata := harnessTestFakeNodeArchive(t, temp, 0)
	_, env := harnessTestFakeNodeServer(t, archive, temp)
	env["XDG_CACHE_HOME"] = temp
	root, err := core.ManagedNodeCacheRoot(env)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := installManagedNode(context.Background(), root, env, metadata, core.NodeMinimumVersion)
	if err != nil {
		t.Fatal(err)
	}
	install := initial.Path()
	initial.Release()
	if err := os.Chmod(root, 0111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0755) })
	selected, err := EnsureNodeRuntime(context.Background(), maps.Clone(env))
	if err != nil {
		t.Fatal(err)
	}
	defer selected.Release()
	if selected.Source != NodeRuntimeManaged || selected.Path() != install || selected.LeasePath() == nil {
		t.Fatalf("selection: %+v", selected)
	}
}

func TestVibeRuntimeArchiveKeepsPyInstallerCompanions(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "vibe-acp.tar.gz")
	body := strings.Repeat("runtime", 16384)
	harnessTestTarGz(t, archive, []harnessTarEntry{
		{name: "./vibe-acp", body: "entrypoint", mode: 0o755},
		{name: "./_internal/data/runtime", body: body, mode: 0o644},
	})
	out := filepath.Join(root, "staged")
	if err := extractRuntimeArchive(context.Background(), archive, out, "_internal"); err != nil {
		t.Fatal(err)
	}
	entrypoint := filepath.Join(out, "vibe-acp")
	if !EntrypointIsExecutable(entrypoint) && runtime.GOOS != "windows" {
		t.Fatalf("%s is not executable", entrypoint)
	}
	got, err := os.ReadFile(filepath.Join(out, "_internal", "data", "runtime"))
	if err != nil || string(got) != body {
		t.Fatalf("companion length = %d, error = %v", len(got), err)
	}
}

func TestACPShellLaunchArguments(t *testing.T) {
	skipHarnessInstallOnWindows(t)
	// Image discovery resolves the symlink, so the recorder's own name
	// must also identify it as OpenCode.
	recorder, err := filepath.Abs(filepath.Join("testdata", "harness_install", "opencode.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"managed-opencode", "image-opencode", "muse-acp", "npx"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "with spaces")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			install := func(tool string) {
				t.Helper()
				if err := os.Symlink(recorder, filepath.Join(dir, tool)); err != nil {
					t.Fatal(err)
				}
			}
			env := map[string]string{"PATH": dir}
			kind := core.HarnessKindMuse
			want := "muse-acp"
			switch name {
			case "managed-opencode", "image-opencode":
				kind = core.HarnessKindOpenCode
				install("opencode")
				logins := filepath.Join(dir, "home", kind.ID(), kind.CredentialFileName())
				if err := os.MkdirAll(filepath.Dir(logins), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(logins, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
				want = "opencode<auth><import><--standalone><" + logins + ">\nopencode<acp>"
			case "muse-acp":
				install(name)
			case "npx":
				for _, tool := range []string{"node", "npm", "npx"} {
					install(tool)
				}
				want = "npx<-y><" + core.MuseACPPackage + "@" + core.MuseACPVersion + ">"
			}
			var command string
			var args []string
			if name == "image-opencode" {
				image, err := locateInImage(context.Background(), kind, core.ExecutionPolicyConfiguredApprovals, env, nil)
				if err != nil {
					t.Fatal(err)
				}
				command, args = image.Command, image.Args
			} else {
				managed, err := buildManagedHarness(dir, kind, core.ExecutionPolicyConfiguredApprovals, env, nil, nil, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer managed.Release()
				command, args = managed.Command, managed.Args
			}
			for _, extra := range [][]string{nil, {"--login", "two words"}} {
				record := filepath.Join(t.TempDir(), "argv")
				cmd := exec.Command(command, append(args, extra...)...)
				cmd.Env = []string{"PATH=" + dir, "RECORD=" + record, core.HarnessKindOpenCode.HomeEnv() + "=" + filepath.Join(dir, "home")}
				harnessTestRunChecked(t, cmd, name)
				got, err := os.ReadFile(record)
				expected := want
				if len(extra) > 0 {
					expected += "<--login><two words>"
				}
				if err != nil || string(got) != expected+"\n" {
					t.Errorf("extra %q: got %q, %v, want %q", extra, got, err, expected)
				}
			}
		})
	}
}
