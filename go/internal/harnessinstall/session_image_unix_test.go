//go:build unix

// Port of the tests in mj-harness-install/src/session_image.rs
// (`#[cfg(all(test, unix))]`).

package harnessinstall

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func sessionImageExecutable(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// sessionImageRunSnippet runs the exact install-layer snippet against a fake
// `mise` whose `bin-paths` prints miseOutput and exits with status.
func sessionImageRunSnippet(t *testing.T, root, miseOutput string, status int) ([]byte, error) {
	t.Helper()
	fake := filepath.Join(root, "fake")
	if err := os.MkdirAll(fake, 0o777); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\n[ \"$1\" = bin-paths ] || exit 64\ncat <<'EOF_PATHS'\n%s\nEOF_PATHS\nexit %d\n", miseOutput, status)
	sessionImageExecutable(t, filepath.Join(fake, "mise"), script)
	binDir := filepath.Join(root, "out bin")
	command := exec.Command("/bin/sh", "-c", fallbackWrappersCommand(binDir))
	command.Env = append(os.Environ(), "PATH="+fake+":/usr/bin:/bin")
	return command.CombinedOutput()
}

func TestFallbackWrappersRunBakedToolsWithFirstDirectoryWinning(t *testing.T) {
	root := t.TempDir()
	// A space and a single quote exercise the quoting at both levels.
	first := filepath.Join(root, "first dir")
	second := filepath.Join(root, "it's second")
	missing := filepath.Join(root, "missing")
	for _, directory := range []string{first, second} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	sessionImageExecutable(t, filepath.Join(first, "gh"), "#!/bin/sh\necho first-gh \"$0\" \"$@\"\n")
	sessionImageExecutable(t, filepath.Join(second, "gh"), "#!/bin/sh\necho second-gh\n")
	sessionImageExecutable(t, filepath.Join(second, "node"), "#!/bin/sh\necho node \"$1\"\n")
	if err := os.WriteFile(filepath.Join(second, "data"), []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	listing := fmt.Sprintf("%s\n%s\n\n%s", first, missing, second)

	// Building from an earlier session image leaves its wrappers behind;
	// they must neither win over the new recipe's tools nor survive it.
	bin := filepath.Join(root, "out bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	sessionImageExecutable(t, filepath.Join(bin, "gh"), "#!/bin/sh\necho stale-gh\n")
	sessionImageExecutable(t, filepath.Join(bin, "removed"), "#!/bin/sh\necho stale-removed\n")

	if output, err := sessionImageRunSnippet(t, root, listing, 0); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	if _, err := os.Stat(filepath.Join(bin, "data")); !os.IsNotExist(err) {
		t.Fatalf("a non-executable got a wrapper: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bin, "removed")); !os.IsNotExist(err) {
		t.Fatalf("a stale wrapper survived: %v", err)
	}
	for _, name := range []string{"gh", "node"} {
		info, err := os.Stat(filepath.Join(bin, name))
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o755 {
			t.Fatalf("%s mode %o", name, mode)
		}
	}
	run := func(name string, args ...string) string {
		t.Helper()
		output, err := exec.Command(filepath.Join(bin, name), args...).Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return string(output)
	}
	if got, want := run("gh", "a b", "c"), fmt.Sprintf("first-gh %s a b c\n", filepath.Join(first, "gh")); got != want {
		t.Fatalf("gh printed %q, want %q", got, want)
	}
	if got := run("node", "x"); got != "node x\n" {
		t.Fatalf("node printed %q", got)
	}
}

func TestFallbackWrappersAcceptAnEmptyToolList(t *testing.T) {
	root := t.TempDir()
	if output, err := sessionImageRunSnippet(t, root, "", 0); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	entries, err := os.ReadDir(filepath.Join(root, "out bin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("%d wrappers for no tools", len(entries))
	}
}

func TestFallbackWrappersFailWhenMiseBinPathsFails(t *testing.T) {
	root := t.TempDir()
	if output, err := sessionImageRunSnippet(t, root, "", 3); err == nil {
		t.Fatalf("the snippet succeeded: %s", output)
	}
}

func TestContainerfilePutsFallbackWrappersAfterShimsAndBeforeChown(t *testing.T) {
	base := ImageBase{
		Reference: "docker.io/library/ubuntu:noble@sha256:" + strings.Repeat("a", 64),
		User:      "hel",
		Workdir:   "/workspace",
	}
	mise := MiseArtifact{
		URL:     "https://example.invalid/mise",
		Version: "1",
		Sha256:  strings.Repeat("b", 64),
	}
	text, err := Containerfile(&base, "linux/amd64", &mise, map[string]string{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "PATH=/opt/mise/shims:/opt/mj-image/bin:$PATH\n") {
		t.Fatal(text)
	}
	install := strings.Index(text, "&& mise install && rm -rf '/opt/mj-image/bin' && mkdir -p '/opt/mj-image/bin'")
	chown := strings.Index(text, "&& chown -R hel")
	if install < 0 || chown < 0 || install >= chown {
		t.Fatalf("install at %d, chown at %d:\n%s", install, chown, text)
	}
}

func TestImageInstallScriptsCheckParsesNpmJSONWithNode(t *testing.T) {
	file := filepath.Join(t.TempDir(), "scripts.json")
	for _, check := range []struct{ status, pending string }{
		{`[{"changes":[{"change":"pending","key":"first@1"},{"change":"allowed","key":"ok@1"}]}]`, "first@1"},
		{`{"allowScripts":[{"changes":[{"change":
                "pending","key":"second@1"}]}]}`, "second@1"},
		{`{"change":"pending","key":"irrelevant","allowScripts":[{"changes":[{"change":"pending"}]}]}`, ""},
	} {
		if err := os.WriteFile(file, []byte(check.status), 0o644); err != nil {
			t.Fatal(err)
		}
		command := exec.Command("node", "-e", installScriptsCheck, file)
		var stderr strings.Builder
		command.Stderr = &stderr
		err := command.Run()
		if (err == nil) != (check.pending == "") {
			t.Fatalf("%s: %v %s", check.status, err, stderr.String())
		}
		if got := strings.TrimSpace(stderr.String()); got != check.pending {
			t.Fatalf("%q, want %q", got, check.pending)
		}
	}
}

func TestPinChangesRebuildOnlyChangedSubtreesAfterMiseInstall(t *testing.T) {
	base := ImageBase{Reference: "example.invalid/base@sha256:" + strings.Repeat("a", 64)}
	mise, err := PinnedMise("x86_64")
	if err != nil {
		t.Fatal(err)
	}
	kinds := []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindGrok}
	build := func(base ImageBase, kinds []core.HarnessKind) string {
		t.Helper()
		text, err := Containerfile(&base, "linux/amd64", &mise, map[string]string{}, kinds)
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	initial := build(base, kinds)
	miseInstall, copyFrom := strings.Index(initial, "mise install"), strings.Index(initial, "COPY --from")
	if miseInstall < 0 || copyFrom < 0 {
		t.Fatalf("missing `mise install` or `COPY --from`:\n%s", initial)
	}
	if !strings.Contains(initial, " AS mj-harnesses") || miseInstall >= copyFrom ||
		!strings.Contains(initial, "--cache /tmp/mj-npm-cache") || !strings.Contains(initial, "createZstdDecompress") {
		t.Fatal(initial)
	}
	finalStage := initial[strings.LastIndex(initial, "FROM ")+len("FROM "):]
	for _, unwanted := range []string{".tar.gz", ".zst", "_cacache"} {
		if strings.Contains(finalStage, unwanted) {
			t.Fatalf("the final stage holds %s", unwanted)
		}
	}
	node := core.NodeVersion
	base.BakedNode = &node
	base.BakedHarnesses = map[string]string{}
	for _, kind := range kinds {
		base.BakedHarnesses[kind.ID()] = core.Pin(kind).InstallID
	}
	inherited := build(base, kinds)
	if strings.Contains(inherited, " AS mj-harnesses") || !strings.Contains(inherited, "dev.mj.harnesses.codex=") ||
		strings.Count(inherited, "LABEL dev.mj.harnesses.") != 1 {
		t.Fatal(inherited)
	}
	base.BakedHarnesses["codex"] = "stale"
	partial := build(base, kinds)
	if !strings.Contains(partial, "COPY --from=mj-harnesses /opt/mj-harnesses/harnesses/codex/") ||
		strings.Contains(partial, "COPY --from=mj-harnesses /opt/mj-harnesses/harnesses/grok/") ||
		strings.Contains(partial, "COPY --from=mj-harnesses /opt/mj-harnesses/node/") {
		t.Fatal(partial)
	}
	if ImageTag(inherited) == ImageTag(partial) {
		t.Fatal("a pin change kept the image tag")
	}
	reset := base
	reset.BakedNode, reset.BakedHarnesses = nil, nil
	if again := build(reset, []core.HarnessKind{core.HarnessKindGrok, core.HarnessKindCodex, core.HarnessKindCodex}); again != initial {
		t.Fatal("the harness order or duplicates changed the Containerfile")
	}
}

func TestGenericBaseBakesBothArchitecturesWithoutProjectLayers(t *testing.T) {
	base := ImageBase{Reference: "example.invalid/base@sha256:" + strings.Repeat("a", 64)}
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		text, err := SessionBaseContainerfile(&base, platform)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, ImageRecipeDir) || strings.Contains(text, "mise install") {
			t.Fatal(text)
		}
		if !strings.Contains(text, "apt-get install -y --no-install-recommends jq ripgrep") {
			t.Fatal(text)
		}
		for _, kind := range core.HarnessKindAll {
			if !strings.Contains(text, "dev.mj.harnesses."+kind.ID()+"=") {
				t.Fatalf("%s lacks a label", kind)
			}
		}
		// Node, then one layer per harness.
		if strings.Count(text, "COPY --from") != 1+len(core.HarnessKindAll) || strings.Count(text, "LABEL dev.mj.harnesses.") != 1 {
			t.Fatal(text)
		}
		for _, check := range []struct {
			kind    core.HarnessKind
			install string
		}{
			{core.HarnessKindCodex, "npm ci"}, {core.HarnessKindClaude, "npm ci"},
			{core.HarnessKindDsh, "npm ci"}, {core.HarnessKindMuse, "npm install"},
			{core.HarnessKindMuseNative, "ADD --checksum"},
			{core.HarnessKindAntigravity, "tar -xzOf"}, {core.HarnessKindOpenCode, "tar -xzOf"},
			{core.HarnessKindGrok, "zstd -d"}, {core.HarnessKindKimi, "chmod 0755"},
		} {
			dir := fmt.Sprintf("%s/harnesses/%s/%s", core.BakedHarnessRoot, check.kind.ID(), core.Pin(check.kind).InstallID)
			var layer string
			for _, line := range strings.Split(text, "\n") {
				if strings.HasPrefix(line, "RUN ") && strings.Contains(line, "chmod -R a+rX "+dir) {
					layer = line
					break
				}
			}
			if check.kind == core.HarnessKindMuseNative {
				// The native Muse layer adds the pinned binary in its own
				// Dockerfile instruction and only chmods it in the receipt
				// step.
				if !strings.Contains(text, check.install) {
					t.Fatalf("%s: %s", check.kind, text)
				}
			} else if !strings.Contains(layer, check.install) {
				t.Fatalf("%s: %s", check.kind, layer)
			}
			if !strings.Contains(layer, core.ManifestFile) {
				t.Fatalf("%s: %s", check.kind, layer)
			}
			if check.kind == core.HarnessKindCodex || check.kind == core.HarnessKindClaude || check.kind == core.HarnessKindDsh {
				if !strings.Contains(layer, installScriptsCheck) {
					t.Fatalf("%s: %s", check.kind, layer)
				}
				if !strings.Contains(layer, fmt.Sprintf("./%s --version", core.Pin(check.kind).CLIEntrypoint)) {
					t.Fatalf("%s: %s", check.kind, layer)
				}
			}
			if check.kind == core.HarnessKindAntigravity && !strings.Contains(layer, core.Pin(check.kind).Entrypoint+" --version || ") {
				t.Fatalf("the image build does not run %s: %s", check.kind, layer)
			}
			if check.kind == core.HarnessKindGrok {
				// One executable that unpacks its runtime beside itself; warm
				// needs a login the build does not have.
				if !strings.Contains(text, "agent-host-"+core.GrokVersion+"-") {
					t.Fatalf("the Grok layer does not fetch the unified artifact: %s", text)
				}
				for _, want := range []string{"agent-host unpack", "GROK_AGENT_HOST_RUNTIME_DIR=" + dir + "/runtime", "GROK_DISABLE_AUTOUPDATER=1"} {
					if !strings.Contains(layer, want) {
						t.Fatalf("Grok layer lacks %q: %s", want, layer)
					}
				}
				for _, unwanted := range []string{"ln -s grok", "agent-host warm"} {
					if strings.Contains(layer, unwanted) {
						t.Fatalf("Grok layer has %q: %s", unwanted, layer)
					}
				}
			}
			if core.HarnessUsesNodeRuntime(check.kind) && !strings.Contains(layer, `mkdir -p "$HOME"`) {
				t.Fatalf("%s: %s", check.kind, layer)
			}
		}
		var nodeLayer string
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "RUN ") && strings.Contains(line, core.BakedNodeManifestFile) {
				nodeLayer = line
				break
			}
		}
		if !strings.Contains(nodeLayer, "tar -xzf") || !strings.Contains(nodeLayer, "chmod -R a+rX") {
			t.Fatal(nodeLayer)
		}
		if strings.Contains(text, fmt.Sprintf("RUN mkdir -p %s/harnesses/opencode/%s/bin", core.BakedHarnessRoot, core.Pin(core.HarnessKindOpenCode).InstallID)) {
			t.Fatal(text)
		}
	}
}

func TestNodeImageBranchUsesCompatibleSystemNodeWithoutGlibc(t *testing.T) {
	realNode, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	base := ImageBase{Reference: "example.invalid/base@sha256:" + strings.Repeat("a", 64)}
	artifact, err := runtimeArtifact("node", "linux-x86_64")
	if err != nil {
		t.Fatal(err)
	}
	interpreter := *artifact.Interpreter
	for _, dsh := range []bool{false, true} {
		kinds := []core.HarnessKind{core.HarnessKindClaude}
		minimum := core.NodeMinimumVersion
		if dsh {
			kinds = append(kinds, core.HarnessKindDsh)
			minimum = core.DshACPMinimumNodeVersion
		}
		stage, _, _, err := harnessStage(&base, "linux/amd64", kinds)
		if err != nil {
			t.Fatal(err)
		}
		var command string
		for _, line := range strings.Split(stage, "\n") {
			if strings.HasPrefix(line, "RUN ") && strings.Contains(line, core.BakedNodeManifestFile) {
				command = strings.TrimPrefix(line, "RUN ")
				break
			}
		}
		if !strings.Contains(command, core.NodeVersionCheckScript(minimum)) || !strings.Contains(command, "tar -xzf") {
			t.Fatal(command)
		}
		for _, check := range []struct {
			version    string
			compatible bool
		}{{"18.0.0", false}, {"22.0.0", !dsh}, {"24.9.0", true}} {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			if err := os.Mkdir(bin, 0o777); err != nil {
				t.Fatal(err)
			}
			sessionImageExecutable(t, filepath.Join(bin, "node"), fmt.Sprintf(`#!/bin/sh
exec '%s' -e 'require("vm").runInNewContext(process.argv[1], {process: {versions: {node: process.env.MJ_TEST_NODE_VERSION}, exit: process.exit.bind(process)}})' "$2"
`, realNode))
			for _, name := range []string{"npm", "npx"} {
				sessionImageExecutable(t, filepath.Join(bin, name), "#!/bin/sh\nexit 0\n")
			}
			archive := filepath.Join(root, "archive.tar.gz")
			if err := os.WriteFile(archive, []byte("must be removed"), 0o644); err != nil {
				t.Fatal(err)
			}
			store := filepath.Join(root, "store")
			script := strings.ReplaceAll(command, interpreter, filepath.Join(root, "missing-loader"))
			script = strings.ReplaceAll(script, "/opt/mj-harnesses", store)
			script = strings.ReplaceAll(script, "/tmp/mj-node.tar.gz", archive)
			run := exec.Command("/bin/sh", "-c", script)
			run.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin", "MJ_TEST_NODE_VERSION="+check.version)
			output, err := run.CombinedOutput()
			if (err == nil) != check.compatible {
				t.Fatalf("%s dsh=%v: %v %s", check.version, dsh, err, output)
			}
			if _, err := os.Stat(archive); !os.IsNotExist(err) {
				t.Fatal("the archive was kept")
			}
			installed := filepath.Join(store, fmt.Sprintf("node/node-v%s-%s", core.NodeVersion, artifact.Target))
			if info, err := os.Stat(installed); err != nil || !info.IsDir() {
				t.Fatalf("%s: %v", installed, err)
			}
			for _, leftover := range []string{core.BakedNodeManifestFile, "bin"} {
				if _, err := os.Stat(filepath.Join(installed, leftover)); !os.IsNotExist(err) {
					t.Fatalf("%s was written", leftover)
				}
			}
			if !check.compatible && !strings.Contains(string(output), "requires glibc loader") {
				t.Fatalf("%s", output)
			}
		}
	}
}

// Hard-won: cffa9ef4f: BuildKit rejects Containerfile lines longer than 65,535 bytes; 48 KiB chunks base64-encoded to 65,536 bytes.
func TestGeneratedContainerfileLinesStayWithinBuildkitLineLimit(t *testing.T) {
	const buildkitMaxLineBytes = 65_535
	base := ImageBase{Reference: "example.invalid/base@sha256:" + strings.Repeat("a", 64)}
	mise, err := PinnedMise("x86_64")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"mise.toml": "# " + strings.Repeat("x", 70_000) + "\n"}
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		project, err := Containerfile(&base, platform, &mise, files, core.HarnessKindAll[:])
		if err != nil {
			t.Fatal(err)
		}
		generic, err := SessionBaseContainerfile(&base, platform)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{project, generic} {
			for index, line := range strings.Split(text, "\n") {
				if len(line) > buildkitMaxLineBytes {
					t.Fatalf("%s line %d is %d bytes (max %d)", platform, index+1, len(line), buildkitMaxLineBytes)
				}
			}
		}
	}
}
