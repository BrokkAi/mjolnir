// Port of mj-worker/src/worker_runtime/tool_cache/tests.rs.

//go:build unix || windows

package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

func toolCacheTestEnvironment(root, checkout string) map[string]string {
	env := map[string]string{}
	for _, name := range []string{"PATH", "JAVA_HOME", "LANG", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	for _, pair := range [][2]string{
		{"HOME", filepath.Join(root, "home")},
		{"MJ_TOOL_CACHE_DIR", filepath.Join(root, "shared cache $literal")},
		{"MJ_TOOL_CACHE_HOME", filepath.Join(root, "workers", filepath.Base(checkout))},
		{"MJ_NX_HOME_DIR", filepath.Join(root, "home/.nx")},
		{"XDG_CONFIG_HOME", filepath.Join(root, "home/.config")},
		// Go's own settings file, so the host's never leaks into a fixture.
		{"GOENV", filepath.Join(root, "home/.config/go/env")},
		{"MBX_CACHE_DIR", filepath.Join(root, "mbx")},
		{"MBX_SHIMS_DIR", filepath.Join(root, "shims", filepath.Base(checkout))},
	} {
		env[pair[0]] = pair[1]
	}
	env["MJ_TOOL_CACHE_PROJECT"] = "cache-fixture.example/project"
	env["NX_DAEMON"] = "false"
	env["NX_NO_CLOUD"] = "true"
	env["DO_NOT_TRACK"] = "1"
	env["TURBO_TELEMETRY_DISABLED"] = "1"
	env["MBX_SUMMARY"] = "full"
	env["MBX_SAVINGS"] = "off"
	env["GOTOOLCHAIN"] = "local"
	// Both checkouts represent one revision. Separate container invocations
	// can cross a second boundary; Git's default clock would change Go's VCS
	// build metadata and correctly force a rebuild.
	for _, key := range []string{"GIT_AUTHOR_DATE", "GIT_COMMITTER_DATE"} {
		env[key] = "2026-01-01T00:00:00Z"
	}
	return env
}

var toolCacheTestNextContainer atomic.Uint64

func toolCacheTestRun(cwd string, env map[string]string, command string, args ...string) (string, error) {
	// Resolve like a shell; Command's own PATH search can otherwise consult
	// the test process PATH instead of the child's explicit environment.
	executable, found, err := harnessinstall.FindCommand(command, env)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("test tool %s is missing", command)
	}
	child := exec.Command(executable, args...)
	child.Dir = cwd
	child.Env = workerRuntimeEnvironmentList(env)
	var container *string
	if image, ok := os.LookupEnv("MJ_CACHE_TEST_PODMAN_IMAGE"); ok {
		name := fmt.Sprintf("mj-cache-test-%d-%d", os.Getpid(), toolCacheTestNextContainer.Add(1)-1)
		root := filepath.Dir(env["HOME"])
		modules := os.Getenv("MJ_CACHE_TEST_NODE_MODULES")
		if modules == "" {
			return "", errors.New("environment variable not found")
		}
		tools := filepath.Dir(modules)
		podmanArgs := []string{
			"run", "--rm", "--pull=never", "--timeout=175", "--user=0:0",
			"--label=dev.mj.instance=tool-cache-test", "--name", name,
		}
		for _, mount := range [][2]string{{root, "rw"}, {tools, "ro"}} {
			podmanArgs = append(podmanArgs, "--volume", fmt.Sprintf("%s:%s:%s", mount[0], mount[0], mount[1]))
		}
		podmanArgs = append(podmanArgs, "--workdir", cwd)
		for _, name := range slices.Sorted(maps.Keys(env)) {
			podmanArgs = append(podmanArgs, "--env", name+"="+env[name])
		}
		podmanArgs = append(podmanArgs, image, executable)
		podmanArgs = append(podmanArgs, args...)
		child = exec.Command("podman", podmanArgs...)
		container = &name
	}
	output, runErr := core.RunBounded(context.Background(), child, 4*1024*1024, 180*time.Second)
	if container != nil {
		// Stop the container before any error can drop the fixture directory.
		cleaned, err := core.RunBounded(context.Background(), exec.Command("podman", "rm", "--ignore", "--force", *container), 64*1024, 30*time.Second)
		if err != nil {
			return "", err
		}
		if !cleaned.Status.Success() {
			return "", fmt.Errorf("could not stop fixture container %s", *container)
		}
	}
	if runErr != nil {
		return "", runErr
	}
	text := fromUTF8Lossy(output.Stdout) + fromUTF8Lossy(output.Stderr)
	if !output.Status.Success() {
		return "", fmt.Errorf("%s %q failed in %s:\n%s", command, args, cwd, text)
	}
	return text, nil
}

// Ordinary cache fixtures expect preparation without any fallback notices.
func toolCachePrepare(cwd string, environment launcherEnvironment) error {
	var launch PreparedHarnessLaunch
	if err := launch.toolCachePrepare(cwd, environment); err != nil {
		return err
	}
	if len(launch.notices) != 0 {
		return fmt.Errorf("unexpected cache notices: %v", launch.notices)
	}
	return nil
}

func toolCacheMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// The native fixture starts as both launcher and real program. Only the
// executable in the original tool directory stands in for the real tool.
func init() {
	if tools := os.Getenv("MJ_TEST_BUILD_TOOLS"); tools == "" || !launcherSamePath(filepath.Dir(os.Args[0]), tools) {
		return
	}
	if slices.Contains(os.Args, "--show-path") {
		fmt.Print(os.Getenv("PATH"))
	} else {
		for _, arg := range os.Args[1:] {
			fmt.Printf("<%s>\n", arg)
		}
	}
	os.Exit(0)
}

func installTestBuildTool(t *testing.T, env map[string]string, tools, name, script string) {
	t.Helper()
	if sessionLaunchersArePrograms {
		env["MJ_TEST_BUILD_TOOLS"] = tools
		toolCacheMust(t, installLaunchers(tools, name))
	} else {
		toolCacheMust(t, writeLauncher(filepath.Join(tools, name), script))
	}
}

// Hard-won: 1300d5692: a fork inherited the atomic launcher's writer and caused ETXTBSY.
func TestGeneratedLaunchersPreserveShellArgumentsAndExplicitBazelFlags(t *testing.T) {
	root := core.ShortTempDir(t)
	checkout := filepath.Join(root, "checkout ' $name")
	tools := filepath.Join(root, "original tools")
	toolCacheMust(t, os.MkdirAll(checkout, 0o777))
	toolCacheMust(t, os.MkdirAll(tools, 0o777))
	toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "MODULE.bazel"), nil, 0o666))
	// Exercise the writer's stdin beyond a pipe buffer and Linux's
	// per-argument limit, including shell quoting, without changing the
	// fixture's output.
	body := fmt.Sprintf("# %s\nprintf '<%%s>\\n' \"$@\"\n", strings.Repeat("quoted ' $literal ", 16*1024))
	env := toolCacheTestEnvironment(root, checkout)
	installTestBuildTool(t, env, tools, "bazel", body)
	env["PATH"] = tools
	toolCacheMust(t, toolCachePrepare(checkout, env))
	// Re-preparation must not resolve its own launcher and recurse forever.
	toolCacheMust(t, toolCachePrepare(checkout, env))
	output, err := toolCacheTestRun(checkout, env, "bazel",
		"--batch", "build", "--disk_cache=/explicit user's cache", "//:target $literal")
	toolCacheMust(t, err)
	lines := toolCacheLines(output)
	if !strings.HasPrefix(lines[0], "<--bazelrc=") {
		t.Fatalf("condition failed: %q", lines)
	}
	if !slices.Equal(lines[1:], []string{"<--batch>", "<build>", "<--disk_cache=/explicit user's cache>", "<//:target $literal>"}) {
		t.Fatalf("condition failed: %q", lines)
	}
	version, err := toolCacheTestRun(checkout, env, "bazel", "--version")
	toolCacheMust(t, err)
	if version != "<--version>\n" {
		t.Fatalf("condition failed: %q", version)
	}
	if !sessionLaunchersArePrograms {
		// Tool setup reuses the Git hook, which restores both tool paths and
		// keeps sourcing the user hook exactly once after re-preparation.
		userHook := filepath.Join(root, "user bash env")
		toolCacheMust(t, os.WriteFile(userHook, []byte("if [ -n \"${USER_HOOK_SEEN:-}\" ]; then exit 99; fi\nexport USER_HOOK_SEEN=yes\n"), 0o666))
		env["BASH_ENV"] = userHook
		gitHook := filepath.Join(root, "github-shell-env")
		toolCacheMust(t, shellEnvironmentConfigure(gitHook, env))
		toolCacheMust(t, toolCachePrepare(checkout, env))
		toolCacheMust(t, shellEnvironmentConfigure(gitHook, env))
		toolCacheMust(t, toolCachePrepare(checkout, env))
		if env["MJ_SESSION_BASH_ENV"] != gitHook {
			t.Fatalf("MJ_SESSION_BASH_ENV = %q, want %q", env["MJ_SESSION_BASH_ENV"], gitHook)
		}
		env["PATH"] = "/usr/bin:/bin"
		output, err = toolCacheTestRun(checkout, env, "bash", "-c", "printf '%s\\n' \"$USER_HOOK_SEEN\"; bazel --version")
		toolCacheMust(t, err)
		if output != "yes\n<--version>\n" {
			t.Fatal(output)
		}
	}
	// Reviewers can prepare another checkout from the primary environment.
	// Its launcher must resolve the actual tool, not wrap the first checkout.
	other := filepath.Join(root, "review checkout")
	toolCacheMust(t, os.MkdirAll(other, 0o777))
	toolCacheMust(t, os.WriteFile(filepath.Join(other, "MODULE.bazel"), nil, 0o666))
	env["PATH"] = strings.Join([]string{env["MJ_BUILD_TOOL_BIN"], tools}, string(os.PathListSeparator))
	toolCacheMust(t, toolCachePrepare(other, env))
	output, err = toolCacheTestRun(other, env, "bazel", "build", "//:target")
	toolCacheMust(t, err)
	if strings.Count(output, "<--bazelrc=") != 1 {
		t.Fatal(output)
	}
}

// TestRealToolsReuseInvalidateAndBuildConcurrently is integration with
// actual tool formats and cache keys. The same portable test executable runs
// on a raw host and in Podman. Build artifacts stay in the explicitly
// supplied local-disk root, never in a temporary build directory.
func TestRealToolsReuseInvalidateAndBuildConcurrently(t *testing.T) {
	// Rust: #[ignore]; run it by setting MJ_CACHE_TEST_ROOT.
	if os.Getenv("MJ_CACHE_TEST_ROOT") == "" {
		t.Skip("requires Go, Gradle/JDK, Nx 23.2+, Turbo, Bazelisk, CMake, make, mbx and MJ_CACHE_TEST_ROOT/MJ_CACHE_TEST_NODE_MODULES")
	}
	base := os.Getenv("MJ_CACHE_TEST_ROOT")
	toolCacheMust(t, os.MkdirAll(base, 0o777))
	root, err := os.MkdirTemp(base, "build-caches-")
	toolCacheMust(t, err)
	modules := os.Getenv("MJ_CACHE_TEST_NODE_MODULES")
	if modules == "" {
		t.Fatal("environment variable not found")
	}
	a := filepath.Join(root, "checkout A")
	b := filepath.Join(root, "checkout B")
	for _, checkout := range []string{a, b} {
		toolCacheMust(t, toolCacheFixture(checkout, modules))
	}
	toolCacheMust(t, os.MkdirAll(filepath.Join(root, "home/.nx"), 0o777))
	ea := toolCacheTestEnvironment(root, a)
	eb := toolCacheTestEnvironment(root, b)
	run := func(cwd string, env map[string]string, command string, args ...string) string {
		t.Helper()
		output, err := toolCacheTestRun(cwd, env, command, args...)
		toolCacheMust(t, err)
		return output
	}
	for _, pair := range []struct {
		checkout string
		env      map[string]string
	}{{a, ea}, {b, eb}} {
		run(pair.checkout, pair.env, "git", "init", "-q")
		run(pair.checkout, pair.env, "git", "remote", "add", "origin", "https://cache-fixture.example/project.git")
		run(pair.checkout, pair.env, "git", "add", ".")
		run(pair.checkout, pair.env, "git", "-c", "user.name=Cache Test", "-c", "user.email=cache@example.test", "commit", "-qm", "fixture")
		toolCacheMust(t, toolCachePrepare(pair.checkout, pair.env))
	}
	for _, tool := range []struct {
		name string
		args []string
	}{
		{"go", []string{"version"}},
		{"gradle", []string{"--version"}},
		{"nx", []string{"--version"}},
		{"turbo", []string{"--version"}},
		{"bazelisk", []string{"--batch", "version"}},
		{"mbx", []string{"--version"}},
	} {
		fmt.Printf("%s: %s\n", tool.name, strings.TrimSpace(run(a, ea, tool.name, tool.args...)))
	}

	goBuild := []string{"build", "-x", "-o", "app", "."}
	run(a, ea, "go", goBuild...)
	cached := run(b, eb, "go", goBuild...)
	if strings.Contains(cached, "/compile -o") {
		t.Fatalf("Go recompiled across checkouts:\n%s", cached)
	}
	if strings.TrimSpace(run(b, eb, filepath.Join(b, "app"))) != "one" {
		t.Fatal("condition failed")
	}
	toolCacheMust(t, os.WriteFile(filepath.Join(b, "value.go"), []byte("package main\nconst value = \"two\"\n"), 0o666))
	run(b, eb, "go", goBuild...)
	if strings.TrimSpace(run(b, eb, filepath.Join(b, "app"))) != "two" {
		t.Fatal("condition failed")
	}
	fmt.Println("Go: second checkout reused compiled packages; input change rebuilt correctly")

	gradle := []string{"--no-daemon", "--max-workers=2", "--console=plain", "compileJava"}
	run(a, ea, "gradle", gradle...)
	cached = run(b, eb, "gradle", gradle...)
	if !strings.Contains(cached, ":compileJava FROM-CACHE") {
		t.Fatalf("Gradle missed:\n%s", cached)
	}
	original, err := os.ReadFile(filepath.Join(b, "build/classes/java/main/Value.class"))
	toolCacheMust(t, err)
	toolCacheMust(t, os.WriteFile(filepath.Join(b, "src/main/java/Value.java"), []byte("public class Value { public static final String VALUE = \"two\"; }\n"), 0o666))
	run(b, eb, "gradle", gradle...)
	rebuilt, err := os.ReadFile(filepath.Join(b, "build/classes/java/main/Value.class"))
	toolCacheMust(t, err)
	if string(rebuilt) == string(original) {
		t.Fatal("condition failed")
	}
	fmt.Println("Gradle: FROM-CACHE across private user homes; input change rebuilt correctly")

	for _, tool := range []struct {
		name   string
		args   []string
		output string
	}{
		{"turbo", []string{"run", "build"}, "turbo"},
		{"nx", []string{"run", "fixture:build", "--outputStyle=static"}, "nx"},
	} {
		run(a, ea, tool.name, tool.args...)
		cached := run(b, eb, tool.name, tool.args...)
		if _, err := os.Stat(filepath.Join(b, tool.output+"-calls.txt")); err == nil {
			t.Fatalf("%s executed in second checkout:\n%s", tool.name, cached)
		}
		value, err := os.ReadFile(filepath.Join(b, "out", tool.output, "value.txt"))
		toolCacheMust(t, err)
		if string(value) != "one\n" {
			t.Fatal("condition failed")
		}
		toolCacheMust(t, os.WriteFile(filepath.Join(b, "input.txt"), []byte("two\n"), 0o666))
		run(b, eb, tool.name, tool.args...)
		value, err = os.ReadFile(filepath.Join(b, "out", tool.output, "value.txt"))
		toolCacheMust(t, err)
		if string(value) != "two\n" {
			t.Fatal("condition failed")
		}
		toolCacheMust(t, os.WriteFile(filepath.Join(b, "input.txt"), []byte("one\n"), 0o666))
		fmt.Printf("%s: restored outputs without executing; input change rebuilt correctly\n", tool.name)
	}

	bazel := []string{"--batch", "build", "--enable_bzlmod=false", "--enable_workspace=true", "//:copy"}
	run(a, ea, "bazelisk", bazel...)
	cached = run(b, eb, "bazelisk", bazel...)
	if !strings.Contains(cached, "disk cache hit") {
		t.Fatalf("Bazel missed:\n%s", cached)
	}
	toolCacheMust(t, os.WriteFile(filepath.Join(b, "input.txt"), []byte("two\n"), 0o666))
	run(b, eb, "bazelisk", bazel...)
	copied, err := os.ReadFile(filepath.Join(b, "bazel-bin/copied.txt"))
	toolCacheMust(t, err)
	if string(copied) != "two\n" {
		t.Fatal("condition failed")
	}
	fmt.Println("Bazel: disk cache hit across output bases; input change rebuilt correctly")

	for _, pair := range []struct {
		checkout string
		env      map[string]string
	}{{a, ea}, {b, eb}} {
		run(pair.checkout, pair.env, "cmake", "-S", ".", "-B", "cmake-build", "-DCMAKE_C_COMPILER=/usr/bin/cc")
		result := run(pair.checkout, pair.env, "cmake", "--build", "cmake-build", "--", "-j2")
		fmt.Printf("CMake %s: %s\n", pair.checkout, result)
		if pair.checkout == b && !strings.Contains(result, "1 hits, 0 misses") {
			t.Fatalf("C/C++ missed:\n%s", result)
		}
		if strings.TrimSpace(run(pair.checkout, pair.env, filepath.Join(pair.checkout, "cmake-build/native"))) != "one" {
			t.Fatal("condition failed")
		}
	}
	// Shared in-flight writes must preserve each checkout's own outputs.
	for _, checkout := range []string{a, b} {
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "value.go"), []byte("package main\nconst value = \"concurrent\"\n"), 0o666))
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "input.txt"), []byte("concurrent\n"), 0o666))
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "src/main/java/Value.java"), []byte("public class Value { public static final String VALUE = \"concurrent\"; }\n"), 0o666))
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "native/native.c"), []byte("#include <stdio.h>\nint main(void) { puts(\"concurrent\"); }\n"), 0o666))
	}
	for _, tool := range []struct {
		name string
		args []string
	}{
		{"go", goBuild},
		{"gradle", gradle},
		{"turbo", []string{"run", "build"}},
		{"nx", []string{"run", "fixture:build", "--outputStyle=static"}},
		{"bazelisk", bazel},
		{"cmake", []string{"--build", "cmake-build", "--", "-j2"}},
	} {
		var group sync.WaitGroup
		failures := make([]error, 2)
		for index, pair := range []struct {
			checkout string
			env      map[string]string
		}{{a, ea}, {b, eb}} {
			group.Go(func() {
				_, failures[index] = toolCacheTestRun(pair.checkout, pair.env, tool.name, tool.args...)
			})
		}
		group.Wait()
		toolCacheMust(t, errors.Join(failures...))
		fmt.Printf("%s: concurrent independent builds succeeded\n", tool.name)
	}
	for _, pair := range []struct {
		checkout string
		env      map[string]string
	}{{a, ea}, {b, eb}} {
		for _, file := range []string{"out/turbo/value.txt", "out/nx/value.txt", "bazel-bin/copied.txt"} {
			value, err := os.ReadFile(filepath.Join(pair.checkout, file))
			toolCacheMust(t, err)
			if string(value) != "concurrent\n" {
				t.Fatalf("%s %s", pair.checkout, file)
			}
		}
		for _, file := range []string{"app", "cmake-build/native"} {
			if strings.TrimSpace(run(pair.checkout, pair.env, filepath.Join(pair.checkout, file))) != "concurrent" {
				t.Fatal("condition failed")
			}
		}
	}
	fmt.Printf("Evidence retained in %s\n", root)
}

func toolCacheFixture(root, modules string) error {
	if err := os.MkdirAll(filepath.Join(root, "src/main/java"), 0o777); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, "native"), 0o777); err != nil {
		return err
	}
	for _, file := range [][2]string{
		{".gitignore", "node_modules\nout\n*-calls.txt\n.nx\n.turbo\n.gradle\nbuild\nbazel-*\ncmake-build\napp\n"},
		{"go.mod", "module cachetest.example/check\n\ngo 1.23\n"},
		{"main.go", "package main\nimport \"fmt\"\nfunc main() { fmt.Println(value) }\n"},
		{"value.go", "package main\nconst value = \"one\"\n"},
		{"settings.gradle", "rootProject.name = 'cache-fixture'\n"},
		{"build.gradle", "plugins { id 'java' }\n"},
		{"src/main/java/Value.java", "public class Value { public static final String VALUE = \"one\"; }\n"},
		{"input.txt", "one\n"},
		{"package.json", `{"name":"fixture","version":"1.0.0","private":true,"packageManager":"npm@10.8.2","scripts":{"build":"node build.cjs web"},"devDependencies":{"nx":"23.3.0","turbo":"2.11.7"}}`},
		{"package-lock.json", `{"name":"fixture","version":"1.0.0","lockfileVersion":3,"packages":{"":{"name":"fixture","version":"1.0.0"}}}`},
		{"turbo.json", `{"tasks":{"build":{"inputs":["input.txt","build.cjs"],"outputs":["out/turbo/**"]}}}`},
		{"nx.json", `{"defaultBase":"master","targetDefaults":{"build":{"cache":true}}}`},
		{"project.json", `{"name":"fixture","targets":{"build":{"executor":"nx:run-commands","cache":true,"inputs":["{workspaceRoot}/input.txt","{workspaceRoot}/build.cjs"],"outputs":["{workspaceRoot}/out/nx"],"options":{"command":"node build.cjs nx"}}}}`},
		{"build.cjs", "const fs=require('fs'); const name=process.argv[2]==='web'?'turbo':process.argv[2]; fs.mkdirSync('out/'+name,{recursive:true}); fs.copyFileSync('input.txt','out/'+name+'/value.txt'); fs.appendFileSync(name+'-calls.txt','executed\\n');\n"},
		{".bazelversion", "8.3.1\n"},
		{"WORKSPACE", "workspace(name = \"cache_fixture\")\n"},
		{"BUILD", "genrule(name = \"copy\", srcs = [\"input.txt\"], outs = [\"copied.txt\"], cmd = \"cp $(location input.txt) $@\")\n"},
		{"CMakeLists.txt", "cmake_minimum_required(VERSION 3.16)\nproject(CacheFixture C)\nadd_executable(native native/native.c)\n"},
		{"native/native.c", "#include <stdio.h>\nint main(void) { puts(\"one\"); }\n"},
	} {
		if err := os.WriteFile(filepath.Join(root, file[0]), []byte(file[1]), 0o666); err != nil {
			return err
		}
	}
	return os.Symlink(modules, filepath.Join(root, "node_modules"))
}

// Hard-won: #1589: the stable mbx launcher directory leaked into Bazel action keys.
func TestBazelPathRemovesMbxLaunchers(t *testing.T) {
	root := core.ShortTempDir(t)
	checkout, tools := filepath.Join(root, "checkout"), filepath.Join(root, "tools")
	toolCacheMust(t, os.MkdirAll(checkout, 0o755))
	toolCacheMust(t, os.MkdirAll(tools, 0o755))
	toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "MODULE.bazel"), nil, 0o644))
	env := toolCacheTestEnvironment(root, checkout)
	installTestBuildTool(t, env, tools, "bazel", "printf '%s' \"$PATH\"\n")
	env["MJ_MBX_BIN"] = filepath.Join(root, "stable")
	env["MJ_GITHUB_CLI_BIN"] = filepath.Join(root, "git")
	env["PATH"] = strings.Join([]string{env["MJ_MBX_BIN"], tools, env["MJ_GITHUB_CLI_BIN"]}, string(os.PathListSeparator))
	toolCacheMust(t, toolCachePrepare(checkout, env))
	output, err := toolCacheTestRun(checkout, env, "bazel", "--show-path")
	toolCacheMust(t, err)
	if output != tools {
		t.Fatalf("PATH %q, want %q", output, tools)
	}
}

func TestToolCachePrepareDetectsImmediateChildManifests(t *testing.T) {
	newEnv := func(root, checkout string) map[string]string {
		t.Helper()
		tools := filepath.Join(root, "tools")
		toolCacheMust(t, os.MkdirAll(tools, 0o777))
		env := toolCacheTestEnvironment(root, checkout)
		toolCacheMust(t, os.MkdirAll(env["HOME"], 0o777))
		env["PATH"] = tools
		return env
	}

	for _, manifest := range []string{"go.mod", "go.work"} {
		t.Run("immediate_"+manifest, func(t *testing.T) {
			root := core.ShortTempDir(t)
			checkout := filepath.Join(root, "checkout")
			toolCacheMust(t, os.MkdirAll(filepath.Join(checkout, "go"), 0o777))
			toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "go", manifest), nil, 0o666))
			env := newEnv(root, checkout)
			toolCacheMust(t, toolCachePrepare(checkout, env))
			wantCache := filepath.Join(env["MJ_TOOL_CACHE_DIR"], "go")
			if env["GOCACHE"] != wantCache {
				t.Fatalf("GOCACHE = %q, want %q", env["GOCACHE"], wantCache)
			}
			if env["GOFLAGS"] != "-trimpath" {
				t.Fatalf("GOFLAGS = %q, want -trimpath", env["GOFLAGS"])
			}
		})
	}

	t.Run("preserves_explicitly_empty_turbo_cache", func(t *testing.T) {
		root := core.ShortTempDir(t)
		checkout := filepath.Join(root, "checkout")
		toolCacheMust(t, os.MkdirAll(checkout, 0o777))
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "turbo.json"), nil, 0o666))
		env := newEnv(root, checkout)
		env["TURBO_CACHE_DIR"] = ""
		toolCacheMust(t, toolCachePrepare(checkout, env))
		if got, set := env["TURBO_CACHE_DIR"]; !set || got != "" {
			t.Fatalf("TURBO_CACHE_DIR = %q (set %v), want the launch's empty value", got, set)
		}
	})

	t.Run("preserves_explicit_go_settings", func(t *testing.T) {
		root := core.ShortTempDir(t)
		checkout := filepath.Join(root, "checkout")
		toolCacheMust(t, os.MkdirAll(filepath.Join(checkout, "go"), 0o777))
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "go", "go.mod"), nil, 0o666))
		env := newEnv(root, checkout)
		env["GOCACHE"] = "/explicit/go-cache"
		env["GOFLAGS"] = "-trimpath=false"
		toolCacheMust(t, toolCachePrepare(checkout, env))
		if env["GOCACHE"] != "/explicit/go-cache" || env["GOFLAGS"] != "-trimpath=false" {
			t.Fatalf("got GOCACHE=%q GOFLAGS=%q", env["GOCACHE"], env["GOFLAGS"])
		}
	})

	t.Run("skips_hidden_nested_and_symlinked_dirs", func(t *testing.T) {
		root := core.ShortTempDir(t)
		checkout := filepath.Join(root, "checkout")
		outside := filepath.Join(root, "outside")
		for _, dir := range []string{
			filepath.Join(checkout, ".mj"),
			filepath.Join(checkout, "nested", "go"),
			outside,
		} {
			toolCacheMust(t, os.MkdirAll(dir, 0o777))
			toolCacheMust(t, os.WriteFile(filepath.Join(dir, "go.mod"), nil, 0o666))
		}
		toolCacheMust(t, core.InstallDirectoryLink(outside, filepath.Join(checkout, "linked")))
		env := newEnv(root, checkout)
		toolCacheMust(t, toolCachePrepare(checkout, env))
		// Every checkout shares GOCACHE; only a Go project gets -trimpath.
		if want := filepath.Join(env["MJ_TOOL_CACHE_DIR"], "go"); env["GOCACHE"] != want {
			t.Fatalf("GOCACHE = %q, want %q", env["GOCACHE"], want)
		}
		if _, set := env["GOFLAGS"]; set {
			t.Fatalf("unexpected GOFLAGS = %q", env["GOFLAGS"])
		}
	})

	t.Run("root_gradle_ignores_child_opt_out", func(t *testing.T) {
		root := core.ShortTempDir(t)
		checkout := filepath.Join(root, "checkout")
		sub := filepath.Join(checkout, "android")
		toolCacheMust(t, os.MkdirAll(sub, 0o777))
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "settings.gradle"), nil, 0o666))
		toolCacheMust(t, os.WriteFile(filepath.Join(sub, "settings.gradle.kts"), nil, 0o666))
		toolCacheMust(t, os.WriteFile(filepath.Join(sub, "gradle.properties"), []byte("org.gradle.caching=false\n"), 0o666))
		env := newEnv(root, checkout)
		source := filepath.Join(env["HOME"], ".gradle")
		toolCacheMust(t, os.MkdirAll(filepath.Join(source, "init.d"), 0o755))
		for _, file := range []string{"init.gradle", "init.d/user.gradle"} {
			toolCacheMust(t, os.WriteFile(filepath.Join(source, file), []byte("// original"), 0o644))
		}
		toolCacheMust(t, toolCachePrepare(checkout, env))
		toolCacheMust(t, core.AtomicWrite(filepath.Join(source, "init.gradle"), []byte("// replaced")))
		toolCacheMust(t, toolCachePrepare(checkout, env))
		for file, want := range map[string]string{"init.gradle": "// replaced", "init.d/user.gradle": "// original"} {
			got, err := os.ReadFile(filepath.Join(env["GRADLE_USER_HOME"], file))
			toolCacheMust(t, err)
			if string(got) != want {
				t.Fatalf("%s = %q, want %q", file, got, want)
			}
		}
		props, err := os.ReadFile(filepath.Join(env["GRADLE_USER_HOME"], "gradle.properties"))
		toolCacheMust(t, err)
		if !strings.Contains(string(props), "org.gradle.caching=true") {
			t.Fatalf("expected root Gradle caching enabled, got %q", string(props))
		}
	})

	t.Run("search_only_root_still_checks_root_manifest", func(t *testing.T) {
		root := core.ShortTempDir(t)
		checkout := filepath.Join(root, "checkout")
		toolCacheMust(t, os.MkdirAll(checkout, 0o755))
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "go.mod"), nil, 0o644))
		toolCacheMust(t, os.Chmod(checkout, 0o111))
		t.Cleanup(func() {
			_ = os.Chmod(checkout, 0o755)
		})
		if _, err := os.ReadDir(checkout); !errors.Is(err, fs.ErrPermission) {
			t.Logf("environment permits reading mode-0111 directory: %v", err)
		}
		env := newEnv(root, checkout)
		toolCacheMust(t, toolCachePrepare(checkout, env))
		wantCache := filepath.Join(env["MJ_TOOL_CACHE_DIR"], "go")
		if env["GOCACHE"] != wantCache || env["GOFLAGS"] != "-trimpath" {
			t.Fatalf("got GOCACHE=%q GOFLAGS=%q", env["GOCACHE"], env["GOFLAGS"])
		}
	})

	t.Run("nested_nx_mismatched_mount_warns_without_failing", func(t *testing.T) {
		root := core.ShortTempDir(t)
		checkout := filepath.Join(root, "checkout")
		sub := filepath.Join(checkout, "web")
		toolCacheMust(t, os.MkdirAll(sub, 0o777))
		toolCacheMust(t, os.WriteFile(filepath.Join(sub, "nx.json"), nil, 0o666))
		env := newEnv(root, checkout)
		env["MJ_NX_HOME_DIR"] = filepath.Join(root, "other-home/.nx")
		var logs bytes.Buffer
		t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(&logs, nil))))
		toolCacheMust(t, toolCachePrepare(checkout, env))
		if !strings.Contains(logs.String(), "nested Nx cache mount does not match HOME") {
			t.Fatalf("expected warning for unused nested Nx cache mount, got %q", logs.String())
		}
	})
}

const goSettingsAbsent = "<unset>"

// A goSettingsCase is one launch through toolCachePrepare. The fixture's
// GOENV names the settings file unless env or unset says otherwise.
type goSettingsCase struct {
	name      string
	goProject bool              // the checkout has a go.mod
	file      string            // settings file under the fixture root; "" writes none
	saved     string            // what `go env -w` left in the file
	env       map[string]string // launch environment; $FILE and $ROOT expand
	unset     []string          // fixture variables the launch lacks
	wantCache string            // $SHARED is the shared Go cache
	wantFlags string
	wantWarn  bool
}

func runGoSettingsCases(t *testing.T, cases []goSettingsCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := core.ShortTempDir(t)
			checkout := filepath.Join(root, "checkout")
			toolCacheMust(t, os.MkdirAll(checkout, 0o777))
			toolCacheMust(t, os.MkdirAll(filepath.Join(root, "home"), 0o777))
			if tc.goProject {
				toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "go.mod"), nil, 0o666))
			}
			env := toolCacheTestEnvironment(root, checkout)
			file := ""
			if tc.file != "" {
				file = filepath.Join(root, tc.file)
				toolCacheMust(t, os.MkdirAll(filepath.Dir(file), 0o777))
				toolCacheMust(t, os.WriteFile(file, []byte(tc.saved), 0o666))
				env["GOENV"] = file
			}
			for _, name := range tc.unset {
				delete(env, name)
			}
			expand := strings.NewReplacer("$FILE", file, "$ROOT", root)
			for name, value := range tc.env {
				env[name] = expand.Replace(value)
			}
			// Go resolves a relative settings path in the command's directory.
			t.Chdir(root)
			var logs bytes.Buffer
			t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(&logs, nil))))
			toolCacheMust(t, toolCachePrepare(checkout, env))
			shared := filepath.Join(env["MJ_TOOL_CACHE_DIR"], "go")
			for name, want := range map[string]string{
				"GOCACHE": strings.ReplaceAll(tc.wantCache, "$SHARED", shared),
				"GOFLAGS": tc.wantFlags,
			} {
				got, set := env[name]
				if want == goSettingsAbsent {
					if set {
						t.Errorf("%s = %q, want it unset", name, got)
					}
				} else if got != want {
					t.Errorf("%s = %q (set %v), want %q", name, got, set, want)
				}
			}
			if warned := strings.Contains(logs.String(), "could not read Go settings"); warned != tc.wantWarn {
				t.Errorf("read warning = %v, want %v; log %q", warned, tc.wantWarn, logs.String())
			}
		})
	}
}

func TestToolCacheReadsSavedGoSettings(t *testing.T) {
	// Where Go keeps its settings by default under a relative HOME, and the
	// configuration directory that XDG_CONFIG_HOME replaces.
	homeConfig := filepath.Join("relhome", ".config")
	if runtime.GOOS == "darwin" {
		homeConfig = filepath.Join("relhome", "Library", "Application Support")
	}
	cases := []goSettingsCase{
		{
			name: "saved_settings_without_manifest_apply_only_to_cache", file: "settings",
			saved:     "GOCACHE=/saved\nGOFLAGS=-mod=vendor\n",
			wantCache: "/saved", wantFlags: goSettingsAbsent,
		},
		{
			name: "saved_settings_with_manifest", goProject: true, file: "settings",
			saved:     "GOCACHE=/saved\nGOFLAGS=-mod=vendor\n",
			wantCache: "/saved", wantFlags: "-mod=vendor -trimpath",
		},
		{
			name: "saved_trimpath_false_is_kept", goProject: true, file: "settings",
			saved:     "GOFLAGS=-trimpath=false\n",
			wantCache: "$SHARED", wantFlags: "-trimpath=false",
		},
		{
			name: "last_line_wins", goProject: true, file: "settings",
			saved:     "GOCACHE=/first\nGOFLAGS=-mod=mod\nGOCACHE=/second\nGOFLAGS=-mod=vendor\n",
			wantCache: "/second", wantFlags: "-mod=vendor -trimpath",
		},
		{
			name: "later_empty_value_clears_earlier_line", goProject: true, file: "settings",
			saved:     "GOCACHE=/first\nGOFLAGS=-mod=vendor\nGOCACHE=\nGOFLAGS=\n",
			wantCache: "$SHARED", wantFlags: "-trimpath",
		},
		{
			name: "saved_off_cache_is_kept", file: "settings",
			saved:     "GOCACHE=off\n",
			wantCache: "off", wantFlags: goSettingsAbsent,
		},
		{
			name: "launch_empty_cache_counts_as_unset", file: "settings",
			saved: "GOCACHE=/saved\n", env: map[string]string{"GOCACHE": ""},
			wantCache: "/saved", wantFlags: goSettingsAbsent,
		},
		{
			name: "launch_empty_cache_without_saved_gets_shared_cache", file: "settings",
			env:       map[string]string{"GOCACHE": ""},
			wantCache: "$SHARED", wantFlags: goSettingsAbsent,
		},
		{
			name: "launch_cache_wins_but_saved_flags_still_apply", goProject: true, file: "settings",
			saved: "GOCACHE=/saved\nGOFLAGS=-mod=vendor\n", env: map[string]string{"GOCACHE": "/launch"},
			wantCache: "/launch", wantFlags: "-mod=vendor -trimpath",
		},
		{
			name: "launch_trimpath_false_wins_over_saved_flags", goProject: true, file: "settings",
			saved: "GOFLAGS=-mod=vendor\n", env: map[string]string{"GOFLAGS": "-trimpath=false"},
			wantCache: "$SHARED", wantFlags: "-trimpath=false",
		},
		{
			name: "launch_cache_without_manifest_ignores_the_file", file: "settings",
			saved: "GOCACHE=/saved\n", env: map[string]string{"GOCACHE": "/launch"},
			wantCache: "/launch", wantFlags: goSettingsAbsent,
		},
		{
			name: "goenv_off_ignores_the_default_file", goProject: true, file: "home/.config/go/env",
			saved: "GOCACHE=/saved\nGOFLAGS=-mod=vendor\n", env: map[string]string{"GOENV": "off"},
			wantCache: "$SHARED", wantFlags: "-trimpath",
		},
		{
			name: "unreadable_settings_warn_and_use_defaults", goProject: true,
			env:       map[string]string{"GOENV": "$ROOT"}, // a directory
			wantCache: "$SHARED", wantFlags: "-trimpath", wantWarn: true,
		},
		{
			name: "relative_goenv_leaves_both_untouched", goProject: true, file: "rel/env",
			saved: "GOCACHE=/saved\nGOFLAGS=-mod=vendor\n", env: map[string]string{"GOENV": "rel/env"},
			wantCache: goSettingsAbsent, wantFlags: goSettingsAbsent,
		},
	}
	if runtime.GOOS != "windows" {
		cases = append(cases, goSettingsCase{
			name: "relative_home_leaves_both_untouched", goProject: true,
			file:  filepath.Join(homeConfig, "go", "env"),
			saved: "GOCACHE=/saved\nGOFLAGS=-mod=vendor\n",
			env:   map[string]string{"HOME": "relhome"}, unset: []string{"GOENV", "XDG_CONFIG_HOME"},
			wantCache: goSettingsAbsent, wantFlags: goSettingsAbsent,
		})
	}
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		cases = append(cases, goSettingsCase{
			name: "relative_xdg_config_home_ignores_the_file", goProject: true,
			file:  "relxdg/go/env",
			saved: "GOCACHE=/saved\nGOFLAGS=-mod=vendor\n",
			env:   map[string]string{"XDG_CONFIG_HOME": "relxdg"}, unset: []string{"GOENV"},
			wantCache: "$SHARED", wantFlags: "-trimpath",
		}, goSettingsCase{
			name: "xdg_config_home_names_the_default_file", goProject: true,
			file:  "xdg/go/env",
			saved: "GOCACHE=/saved\n",
			env:   map[string]string{"XDG_CONFIG_HOME": "$ROOT/xdg"}, unset: []string{"GOENV"},
			wantCache: "/saved", wantFlags: "-trimpath",
		})
	}
	runGoSettingsCases(t, cases)
}

func TestRawLexicallyEnters(t *testing.T) {
	for _, tc := range []struct {
		child string
		want  bool
	}{
		{"/cache/./targets", true},
		{"/cache-other/targets", false},
		{"/cache/../outside", false},
		// Only Unix looks up link before the parent steps.
		{"/cache/link/../../outside", runtime.GOOS != "windows"},
	} {
		if got := rawLexicallyEnters(testHostPath("/cache"), testHostPath(tc.child)); got != tc.want {
			t.Errorf("rawLexicallyEnters(/cache, %q) = %t, want %t", tc.child, got, tc.want)
		}
	}
}

func TestHostMbxConfigRejectsDifferentOpenedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	other := filepath.Join(dir, "other.toml")
	for _, name := range []string{path, other} {
		toolCacheMust(t, os.WriteFile(name, []byte("# identical contents"), 0o600))
	}
	candidate := resolveMbxPathWithLookups(path, false)
	info, err := mbxPathInfo(path)
	toolCacheMust(t, err)
	toolCacheMust(t, candidate.checkConfig(info, nil))
	opened, err := mbxPathInfo(other)
	toolCacheMust(t, err)
	if err := candidate.checkConfig(opened, nil); err == nil {
		t.Fatal("accepted a different file under the same parent")
	}
}

func TestHostMbxWritableDirectoriesFollowTrustedConfig(t *testing.T) {
	configBaseFor := func(home string) (string, string) {
		if runtime.GOOS == "windows" {
			return filepath.Join(home, "Roaming"), filepath.Join(home, "Local")
		}
		if runtime.GOOS == "darwin" {
			return filepath.Join(home, "Library", "Application Support"), filepath.Join(home, "Library", "Caches")
		}
		return filepath.Join(home, ".config"), filepath.Join(home, ".cache")
	}

	profile := func(home string) map[string]string {
		if runtime.GOOS == "windows" {
			roaming, local := configBaseFor(home)
			return map[string]string{"AppData": roaming, "LocalAppData": local}
		}
		return map[string]string{"HOME": home}
	}

	t.Run("grants_existing_configured_roots_and_ignores_checkout_target_symlink", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		cwd := filepath.Join(root, "checkout")
		cacheDir := filepath.Join(root, "optane", "mbx-cache")
		targetRoot := filepath.Join(root, "optane", "mbx-targets")
		escapeDir := filepath.Join(root, "escape")
		for _, dir := range []string{home, cwd, cacheDir, targetRoot, escapeDir} {
			toolCacheMust(t, os.MkdirAll(dir, 0o755))
		}
		toolCacheMust(t, core.InstallDirectoryLink(escapeDir, filepath.Join(cwd, "target")))
		configBase, _ := configBaseFor(home)
		configPath := filepath.Join(configBase, "mbx", "config.toml")
		toolCacheMust(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
		toolCacheMust(t, os.WriteFile(configPath, fmt.Appendf(nil, "cache_dir = %q\n[target]\nroot = %q\n", cacheDir, targetRoot), 0o600))

		env := profile(home)
		want := []string{gitSandboxCanonical(cacheDir), gitSandboxCanonical(targetRoot)}
		for _, harness := range []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindClaude, core.HarnessKindDsh, core.HarnessKindMuse} {
			config := launchConfig("/profile")
			config.Harness = harness
			config.Cwd = cwd
			expected := want
			if harness == core.HarnessKindMuse {
				expected = nil
			}
			if got := acpSessionDirectories(&config, env); !slices.Equal(got, expected) {
				t.Fatalf("%s acpSessionDirectories = %q, want %q", harness, got, expected)
			}
			if got := reviewerWorkspaceDirectories(&config); len(got) != 0 {
				t.Fatalf("%s reviewerWorkspaceDirectories = %q, want empty", harness, got)
			}
		}

		spec := acpDriveSpec("fake", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, cwd)
		spec.Environment = env
		spec.AdditionalDirectories = slices.Clone(want)
		negotiated := sessionDirectoriesNegotiate(&spec, nil, nil)
		if negotiated.Notice == nil {
			t.Fatal("expected withhold notice")
		}
		for _, dir := range want {
			if !strings.Contains(negotiated.Notice.English(), "tool cache "+dir) {
				t.Fatalf("notice %q did not classify %s as tool cache", *negotiated.Notice, dir)
			}
		}
	})

	t.Run("omits_missing_and_cwd_and_deduplicates_symlink_alias", func(t *testing.T) {
		root := t.TempDir()
		cacheDir := filepath.Join(root, "cache")
		alias := filepath.Join(root, "targets-link")
		toolCacheMust(t, os.MkdirAll(cacheDir, 0o755))
		toolCacheMust(t, core.InstallDirectoryLink(cacheDir, alias))
		canonicalCache := gitSandboxCanonical(cacheDir)

		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = filepath.Join(root, "checkout")

		missingTargetEnv := map[string]string{
			"MBX_CACHE_DIR":   cacheDir,
			"MBX_TARGET_ROOT": filepath.Join(root, "missing"),
		}
		if got := acpSessionDirectories(&config, missingTargetEnv); !slices.Equal(got, []string{canonicalCache}) {
			t.Fatalf("missing target = %q, want %q", got, []string{canonicalCache})
		}

		aliasEnv := map[string]string{
			"MBX_CACHE_DIR":   cacheDir,
			"MBX_TARGET_ROOT": alias,
		}
		if got := acpSessionDirectories(&config, aliasEnv); !slices.Equal(got, []string{canonicalCache}) {
			t.Fatalf("alias target = %q, want %q", got, []string{canonicalCache})
		}

		if got := acpSessionDirectories(&config, map[string]string{"MBX_CACHE_DIR": alias}); !slices.Equal(got, []string{canonicalCache}) {
			t.Fatalf("external cache alias = %q, want %q", got, canonicalCache)
		}

		config.Cwd = alias
		if got := acpSessionDirectories(&config, aliasEnv); len(got) != 0 {
			t.Fatalf("cwd alias = %q, want empty", got)
		}
	})

	t.Run("ignores_link_cycle", func(t *testing.T) {
		root := t.TempDir()
		first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
		toolCacheMust(t, core.InstallDirectoryLink(second, first))
		toolCacheMust(t, core.InstallDirectoryLink(first, second))
		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = filepath.Join(root, "checkout")
		if got := acpSessionDirectories(&config, map[string]string{"MBX_CACHE_DIR": first}); len(got) != 0 {
			t.Fatalf("cyclic cache = %q, want empty", got)
		}
		// A cycle in an existing writable root prevents checking whether
		// even an otherwise usable cache depends on that root.
		env := map[string]string{"MBX_CACHE_DIR": t.TempDir()}
		if got := hostMbxWritableDirectories(env, []string{first}, false); len(got) != 0 {
			t.Fatalf("unresolved writable root granted %q", got)
		}
	})

	t.Run("uses_existing_defaults_only_when_mbx_is_on_path", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		bin := filepath.Join(root, "bin")
		_, cacheBase := configBaseFor(home)
		defaultCache := filepath.Join(cacheBase, "mbx")
		toolCacheMust(t, os.MkdirAll(defaultCache, 0o755))
		toolCacheMust(t, os.MkdirAll(bin, 0o755))
		executable, pathKey := "mbx", "PATH"
		if runtime.GOOS == "windows" {
			executable, pathKey = "mbx.exe", "Path"
		}
		toolCacheMust(t, os.WriteFile(filepath.Join(bin, executable), []byte("#!/bin/sh\n"), 0o755))

		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = filepath.Join(root, "checkout")

		if got := acpSessionDirectories(&config, profile(home)); len(got) != 0 {
			t.Fatalf("without mbx on PATH = %q, want empty", got)
		}
		env := profile(home)
		env[pathKey] = bin
		want := []string{gitSandboxCanonical(defaultCache)}
		if got := acpSessionDirectories(&config, env); !slices.Equal(got, want) {
			t.Fatalf("with mbx on PATH = %q, want %q", got, want)
		}
	})

	t.Run("skips_mjolnir_staged_build_cache", func(t *testing.T) {
		root := t.TempDir()
		cacheDir := filepath.Join(root, "cache")
		toolCacheMust(t, os.MkdirAll(cacheDir, 0o755))
		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = filepath.Join(root, "checkout")
		for _, marker := range []string{core.SessionMbxBinEnv, "MJ_MBX_CONFIG_DIR"} {
			env := map[string]string{"MBX_CACHE_DIR": cacheDir, marker: filepath.Join(root, "staged")}
			if got := acpSessionDirectories(&config, env); len(got) != 0 {
				t.Fatalf("marker %s: got %q, want empty", marker, got)
			}
		}
	})

	t.Run("malformed_config_warns_without_failing", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		configBase, _ := configBaseFor(home)
		configPath := filepath.Join(configBase, "mbx", "config.toml")
		toolCacheMust(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
		toolCacheMust(t, os.WriteFile(configPath, []byte("cache_dir = [invalid\n"), 0o600))

		var logs bytes.Buffer
		t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(&logs, nil))))
		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = filepath.Join(root, "checkout")
		if got := acpSessionDirectories(&config, profile(home)); len(got) != 0 {
			t.Fatalf("malformed config = %q, want empty", got)
		}
		if !strings.Contains(logs.String(), "host mbx configuration is unreadable") {
			t.Fatalf("expected warning for malformed mbx config, got %q", logs.String())
		}
	})

	t.Run("skips_nested_targets_including_escaping_symlinks", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		cacheDir := filepath.Join(root, "cache")
		outside := filepath.Join(root, "outside")
		alias := filepath.Join(root, "cache-alias")
		realSub := filepath.Join(cacheDir, "real-views")
		for _, dir := range []string{home, cacheDir, outside, realSub} {
			toolCacheMust(t, os.MkdirAll(dir, 0o755))
		}
		toolCacheMust(t, core.InstallDirectoryLink(outside, filepath.Join(cacheDir, "targets")))
		toolCacheMust(t, core.InstallDirectoryLink(outside, filepath.Join(cacheDir, "views")))
		toolCacheMust(t, core.InstallDirectoryLink(cacheDir, alias))
		canonicalCache := gitSandboxCanonical(cacheDir)

		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = filepath.Join(root, "checkout")

		// Default <cache>/targets symlinked outside the cache must not earn a grant.
		var logs bytes.Buffer
		t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(&logs, nil))))
		if got := acpSessionDirectories(&config, map[string]string{"MBX_CACHE_DIR": cacheDir}); !slices.Equal(got, []string{canonicalCache}) {
			t.Fatalf("escaping default target = %q, want %q", got, []string{canonicalCache})
		}
		if !strings.Contains(logs.String(), "leaves its parent root") {
			t.Fatalf("expected warning for escaping default target, got %q", logs.String())
		}

		// Relative target.root symlinked outside the cache is also rejected.
		configBase, _ := configBaseFor(home)
		configPath := filepath.Join(configBase, "mbx", "config.toml")
		toolCacheMust(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
		toolCacheMust(t, os.WriteFile(configPath, fmt.Appendf(nil, "cache_dir = %q\n[target]\nroot = \"views\"\n", cacheDir), 0o600))
		if got := acpSessionDirectories(&config, profile(home)); !slices.Equal(got, []string{canonicalCache}) {
			t.Fatalf("escaping relative target = %q, want %q", got, []string{canonicalCache})
		}

		// A symlinked child reached through an alias of the cache is rejected too.
		aliasEnv := map[string]string{
			"MBX_CACHE_DIR":   cacheDir,
			"MBX_TARGET_ROOT": filepath.Join(alias, "targets"),
		}
		if got := acpSessionDirectories(&config, aliasEnv); !slices.Equal(got, []string{canonicalCache}) {
			t.Fatalf("escaping aliased target = %q, want %q", got, []string{canonicalCache})
		}

		// An external symlink whose destination chains directly through an entry
		// inside the writable cache to an outside directory is rejected too.
		extHop := filepath.Join(root, "ext-hop")
		toolCacheMust(t, core.InstallDirectoryLink(filepath.Join(cacheDir, "targets"), extHop))
		extHopEnv := map[string]string{
			"MBX_CACHE_DIR":   cacheDir,
			"MBX_TARGET_ROOT": extHop,
		}
		if got := acpSessionDirectories(&config, extHopEnv); !slices.Equal(got, []string{canonicalCache}) {
			t.Fatalf("escaping external hop target = %q, want %q", got, []string{canonicalCache})
		}

		// A real subdirectory inside the cache inherits the single cache grant.
		logs.Reset()
		realEnv := map[string]string{
			"MBX_CACHE_DIR":   cacheDir,
			"MBX_TARGET_ROOT": realSub,
		}
		if got := acpSessionDirectories(&config, realEnv); !slices.Equal(got, []string{canonicalCache}) {
			t.Fatalf("nested real target = %q, want %q", got, []string{canonicalCache})
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected warning for nested real target: %q", logs.String())
		}
	})

	t.Run("captured_snapshot_ignores_later_config_changes", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		first := filepath.Join(root, "first-cache")
		second := filepath.Join(root, "second-cache")
		for _, dir := range []string{home, first, second} {
			toolCacheMust(t, os.MkdirAll(dir, 0o755))
		}
		configBase, _ := configBaseFor(home)
		configPath := filepath.Join(configBase, "mbx", "config.toml")
		toolCacheMust(t, os.MkdirAll(filepath.Dir(configPath), 0o755))
		toolCacheMust(t, os.WriteFile(configPath, fmt.Appendf(nil, "cache_dir = %q\n", first), 0o600))

		env := profile(home)
		config := launchConfig("/profile")
		config.Harness = core.HarnessKindGrok
		config.Cwd = filepath.Join(root, "checkout")
		captured := resolveSessionDirectories(&config, env)

		// Rewrite config after capture; both sandbox and withhold notice retain the snapshot.
		toolCacheMust(t, os.WriteFile(configPath, fmt.Appendf(nil, "cache_dir = %q\n", second), 0o600))
		canonicalFirst := gitSandboxCanonical(first)
		if got := (&preparedHarnessEnvironment{sessionDirectories: captured}).sandbox().directories; !slices.Equal(got, []string{canonicalFirst}) {
			t.Fatalf("sandbox directories = %q, want %q", got, []string{canonicalFirst})
		}
		spec := acpDriveSpec("fake", core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, config.Cwd)
		spec.Environment = env
		spec.AdditionalDirectories = slices.Clone(captured.additional)
		spec.ToolCacheDirectories = slices.Clone(captured.toolCache)
		negotiated := sessionDirectoriesNegotiate(&spec, nil, nil)
		if negotiated.Notice == nil || !strings.Contains(negotiated.Notice.English(), "tool cache "+canonicalFirst) {
			t.Fatalf("expected captured tool cache label for %s, got %v", canonicalFirst, negotiated.Notice)
		}
	})

	t.Run("resolves_dotdot_with_native_semantics", func(t *testing.T) {
		root := t.TempDir()
		realParent := filepath.Join(root, "real")
		realSub := filepath.Join(realParent, "sub")
		realCache := filepath.Join(realParent, "cache")
		realTargets := filepath.Join(realParent, "targets")
		decoyCache := filepath.Join(root, "cache")
		outside := filepath.Join(root, "outside")
		for _, dir := range []string{realSub, realCache, realTargets, decoyCache, outside} {
			toolCacheMust(t, os.MkdirAll(dir, 0o755))
		}
		link := filepath.Join(root, "link")
		toolCacheMust(t, core.InstallDirectoryLink(realSub, link))
		cacheLink := filepath.Join(root, "cache-link")
		toolCacheMust(t, core.InstallDirectoryLink(realCache, cacheLink))
		toolCacheMust(t, core.InstallDirectoryLink(outside, filepath.Join(realCache, "sub")))

		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = filepath.Join(root, "checkout")

		// `link/../cache` resolves to real/cache under POSIX, not root/cache.
		env := map[string]string{
			"MBX_CACHE_DIR":   link + "/../cache",
			"MBX_TARGET_ROOT": "../targets",
		}
		want := []string{gitSandboxCanonical(realCache), gitSandboxCanonical(realTargets)}
		if runtime.GOOS == "windows" {
			// Win32 collapses ".." before following the junction.
			want = []string{gitSandboxCanonical(decoyCache)}
		}
		if got := acpSessionDirectories(&config, env); !slices.Equal(got, want) {
			t.Fatalf("symlink dotdot env = %q, want %q", got, want)
		}

		// Stepping into a cache entry and back out via `..` must not earn a separate root.
		escapeEnv := map[string]string{
			"MBX_CACHE_DIR":   cacheLink,
			"MBX_TARGET_ROOT": "sub/../outside",
		}
		if got := acpSessionDirectories(&config, escapeEnv); !slices.Equal(got, []string{gitSandboxCanonical(realCache)}) {
			t.Fatalf("cache entry dotdot escape = %q, want %q", got, []string{gitSandboxCanonical(realCache)})
		}
	})

	t.Run("skips_mbx_root_traversing_workspace_or_tool_cache_root", func(t *testing.T) {
		root := t.TempDir()
		cwd := filepath.Join(root, "checkout")
		extraWorkspace := filepath.Join(root, "extra")
		toolCache := filepath.Join(root, "tool-cache")
		cacheDir := filepath.Join(root, "mbx-cache")
		outside := filepath.Join(root, "outside")
		inCheckoutReal := filepath.Join(cwd, "local-targets")
		for _, dir := range []string{cwd, extraWorkspace, toolCache, cacheDir, outside, inCheckoutReal} {
			toolCacheMust(t, os.MkdirAll(dir, 0o755))
		}
		cwdLink := filepath.Join(cwd, "targets")
		extraLink := filepath.Join(extraWorkspace, "targets")
		toolCacheLink := filepath.Join(toolCache, "targets")
		extViaCwd := filepath.Join(root, "ext-via-cwd")
		toolCacheMust(t, core.InstallDirectoryLink(outside, cwdLink))
		toolCacheMust(t, core.InstallDirectoryLink(outside, extraLink))
		toolCacheMust(t, core.InstallDirectoryLink(outside, toolCacheLink))
		toolCacheMust(t, core.InstallDirectoryLink(cwdLink, extViaCwd))

		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = cwd
		config.AdditionalDirectories = []string{extraWorkspace}
		canonicalCache := gitSandboxCanonical(cacheDir)
		want := []string{extraWorkspace, toolCache, canonicalCache}

		for _, targetRoot := range []string{cwdLink, extraLink, toolCacheLink, extViaCwd} {
			var logs bytes.Buffer
			restoreLog := testSupportUseSlog(slog.New(slog.NewTextHandler(&logs, nil)))
			env := map[string]string{
				"MJ_TOOL_CACHE_DIR": toolCache,
				"MBX_CACHE_DIR":     cacheDir,
				"MBX_TARGET_ROOT":   targetRoot,
			}
			got := acpSessionDirectories(&config, env)
			restoreLog()
			if !slices.Equal(got, want) {
				t.Fatalf("targetRoot %s: got %q, want %q", targetRoot, got, want)
			}
			if !strings.Contains(logs.String(), "leaves a writable root") {
				t.Fatalf("targetRoot %s: expected warning, got %q", targetRoot, logs.String())
			}
		}

		// A real subdirectory inside cwd is already covered and skipped quietly.
		var logs bytes.Buffer
		t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(&logs, nil))))
		env := map[string]string{
			"MJ_TOOL_CACHE_DIR": toolCache,
			"MBX_CACHE_DIR":     cacheDir,
			"MBX_TARGET_ROOT":   inCheckoutReal,
		}
		if got := acpSessionDirectories(&config, env); !slices.Equal(got, want) {
			t.Fatalf("in-checkout real target: got %q, want %q", got, want)
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected warning for in-checkout real target: %q", logs.String())
		}
	})

	t.Run("matches_cache_identity_through_alternate_spelling", func(t *testing.T) {
		root := t.TempDir()
		upper := filepath.Join(root, "Cache")
		lower := filepath.Join(root, "cache")
		outside := filepath.Join(root, "outside")
		toolCacheMust(t, os.MkdirAll(upper, 0o755))
		toolCacheMust(t, os.MkdirAll(outside, 0o755))
		// On a case-sensitive filesystem create the alternate name explicitly.
		if _, err := os.Stat(lower); errors.Is(err, fs.ErrNotExist) {
			toolCacheMust(t, core.InstallDirectoryLink(upper, lower))
		} else {
			toolCacheMust(t, err)
		}
		toolCacheMust(t, core.InstallDirectoryLink(outside, filepath.Join(upper, "views")))
		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = filepath.Join(root, "checkout")
		env := map[string]string{
			"MBX_CACHE_DIR":   upper,
			"MBX_TARGET_ROOT": filepath.Join(lower, "views"),
		}
		if got := acpSessionDirectories(&config, env); !slices.Equal(got, []string{gitSandboxCanonical(upper)}) {
			t.Fatalf("case-variant nested symlink = %q, want %q", got, []string{gitSandboxCanonical(upper)})
		}
	})

	t.Run("skips_mbx_config_file_inside_writable_or_mbx_root", func(t *testing.T) {
		root := t.TempDir()
		home := filepath.Join(root, "home")
		cwd := filepath.Join(root, "dotfiles")
		cacheDir := filepath.Join(root, "mbx-cache")
		targetRoot := filepath.Join(root, "mbx-targets")
		for _, dir := range []string{home, cwd, cacheDir, targetRoot} {
			toolCacheMust(t, os.MkdirAll(dir, 0o755))
		}
		configBody := fmt.Appendf(nil, "cache_dir = %q\n[target]\nroot = %q\n", cacheDir, targetRoot)
		repoConfig := filepath.Join(cwd, "config.toml")
		cacheConfig := filepath.Join(cacheDir, "config.toml")
		toolCacheMust(t, os.WriteFile(repoConfig, configBody, 0o600))
		toolCacheMust(t, os.WriteFile(cacheConfig, configBody, 0o600))
		configBase, _ := configBaseFor(home)
		toolCacheMust(t, os.MkdirAll(configBase, 0o755))

		config := launchConfig("/profile")
		config.Harness = core.HarnessKindCodex
		config.Cwd = cwd
		env := profile(home)

		for _, tc := range []struct {
			name   string
			target string
			want   string
		}{
			{"workspace_symlink", repoConfig, "inside a writable root"},
			{"cache_dir_symlink", cacheConfig, "inside a configured mbx root"},
		} {
			configDir := filepath.Join(configBase, "mbx")
			if runtime.GOOS == "windows" {
				toolCacheMust(t, core.InstallDirectoryLink(filepath.Dir(tc.target), configDir))
			} else {
				toolCacheMust(t, os.Mkdir(configDir, 0o755))
				toolCacheMust(t, os.Symlink(tc.target, filepath.Join(configDir, "config.toml")))
			}
			var logs bytes.Buffer
			restoreLog := testSupportUseSlog(slog.New(slog.NewTextHandler(&logs, nil)))
			got := acpSessionDirectories(&config, env)
			restoreLog()
			if runtime.GOOS != "windows" {
				toolCacheMust(t, os.Remove(filepath.Join(configDir, "config.toml")))
			}
			toolCacheMust(t, os.Remove(configDir))
			if len(got) != 0 {
				t.Fatalf("%s: got %q, want empty", tc.name, got)
			}
			if !strings.Contains(logs.String(), tc.want) {
				t.Fatalf("%s: expected warning containing %q, got %q", tc.name, tc.want, logs.String())
			}
		}
	})
}

// A relaunch after a shared cache directory was removed creates it again; one
// that cannot be created (here a link to a volume that is not mounted)
// leaves the launch entirely, so a strict ACP adapter is not offered a missing
// directory, and the person is told. So does a writable path of the target that
// the machine does not have; one relative to the login's home is resolved.
func TestALaunchRestoresARemovedToolCacheAndStartsWithoutOneItCannotCreate(t *testing.T) {
	root := filepath.Join(core.ShortTempDir(t), "worker")
	removed := filepath.Join(root, "removed cache")
	unmounted := filepath.Join(root, "home", ".nx")
	if err := os.MkdirAll(filepath.Dir(unmounted), 0o700); err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(root, "unmounted volume")
	toolCacheMust(t, os.Mkdir(volume, 0o700))
	toolCacheMust(t, core.InstallDirectoryLink(volume, unmounted))
	toolCacheMust(t, os.Remove(volume))
	t.Cleanup(func() { toolCacheMust(t, os.Remove(unmounted)) })
	launch := launchConfig(root)
	prepareRuntimeStoreFixture(t, root, &launch)
	// The fixture supplies the bridge. Cache recovery needs no Node download.
	launch.HarnessRuntime = core.HarnessRuntimePolicyImage
	launch.Cwd = root
	launch.Harness = core.HarnessKindClaude
	launch.Environment = map[string]string{
		"CLAUDE_CONFIG_DIR":     root,
		"HOME":                  filepath.Join(root, "home"),
		"MJ_TOOL_CACHE_DIR":     removed,
		"MJ_TOOL_CACHE_HOME":    filepath.Join(root, "worker cache"),
		"MJ_TOOL_CACHE_PROJECT": "cache-fixture.example/project",
		"MJ_NX_HOME_DIR":        unmounted,
	}
	launch.TargetEnvironment = map[string]string{"PATH": "/usr/bin:/bin"}
	if runtime.GOOS == "windows" {
		launch.BridgeCommand = filepath.Join(root, "hel.exe")
		launch.TargetEnvironment["PATH"] = os.Getenv("PATH")
		launch.TargetEnvironment["USERPROFILE"] = launch.Environment["HOME"]
	}
	writable, absent := filepath.Join(root, "data", "models"), filepath.Join(root, "data", "absent")
	if err := os.MkdirAll(writable, 0o700); err != nil {
		t.Fatal(err)
	}
	launch.WritableDirectories = []string{"data/models", absent}
	durable, err := openRelay(t, root, launch.SessionID, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	initializeLaunchEnvironment(&launch, root)
	if err := enforceExecutionPolicy(&launch); err != nil {
		t.Fatal(err)
	}
	startup, err := prepareHarnessEnvironment(context.Background(), root, &launch, relay, async.NewWatchCell(preparationSnapshot{}), true)
	if err != nil {
		t.Fatalf("the launch failed: %v", err)
	}
	defer startup.launch.Release()

	if info, err := os.Stat(removed); err != nil || !info.IsDir() {
		t.Fatalf("the removed cache was not created again: %v", err)
	}
	if additional := startup.sessionDirectories.additional; !slices.Contains(additional, removed) || slices.Contains(additional, unmounted) {
		t.Fatalf("the session is offered %q, want the restored cache and not the unmounted one", additional)
	}
	if additional := startup.sessionDirectories.additional; !slices.Contains(additional, writable) || slices.Contains(additional, absent) {
		t.Fatalf("the session is offered %q, want %s and not %s", additional, writable, absent)
	}
	for name, environment := range map[string]map[string]string{"harness": startup.launch.Spec.Environment, "launch": startup.launch.environment} {
		if _, ok := environment["MJ_NX_HOME_DIR"]; ok {
			t.Errorf("the %s environment still names the unmounted cache", name)
		}
		if environment["MJ_TOOL_CACHE_DIR"] != removed {
			t.Errorf("the %s environment lost the restored cache: %q", name, environment["MJ_TOOL_CACHE_DIR"])
		}
	}
	var told []string
	relay.Read(func(guard *DurableRelay) {
		for _, event := range retainedEvents(guard) {
			if notice, ok := event.Observation.(core.RelayObservationNotice); ok && notice.Words != nil {
				told = append(told, notice.Message)
			}
		}
	})
	if len(told) != 2 || !strings.Contains(told[0], absent) || !strings.Contains(told[1], unmounted) {
		t.Fatalf("the person was told %q, want one notice naming %s and one naming %s", told, absent, unmounted)
	}
}

func TestSessionDirectoriesDropAliasesOfGrantedDirectories(t *testing.T) {
	cwd, extra, parent := t.TempDir(), t.TempDir(), t.TempDir()
	writable, cache, missing := filepath.Join(parent, "work"), filepath.Join(parent, "cache"), filepath.Join(parent, "missing")
	if err := core.InstallDirectoryLink(cwd, writable); err != nil {
		t.Fatal(err)
	}
	if err := core.InstallDirectoryLink(extra, cache); err != nil {
		t.Fatal(err)
	}
	config := core.WorkerLaunchConfig{Cwd: cwd, AdditionalDirectories: []string{extra}, WritableDirectories: []string{writable}}
	env := map[string]string{"MJ_TOOL_CACHE_DIR": cache, "MJ_TOOL_CACHE_HOME": missing}
	got := resolveSessionDirectories(&config, env)
	if !slices.Equal(got.additional, []string{extra, missing}) || !slices.Contains(got.toolCache, cache) {
		t.Fatalf("directories: %+v", got)
	}
	// An empty Cwd names no directory, not the worker's own working directory.
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	empty := core.WorkerLaunchConfig{WritableDirectories: []string{here}}
	if got := acpAdditionalDirectories(&empty, &directorySet{lookup: true}); !slices.Equal(got, []string{here}) {
		t.Fatalf("empty Cwd dropped the worker's working directory: %q", got)
	}
}

func TestToolCacheRootNxHomeMismatch(t *testing.T) {
	root := core.ShortTempDir(t)
	checkout := filepath.Join(root, "checkout")
	toolCacheMust(t, os.Mkdir(checkout, 0755))
	toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "nx.json"), nil, 0644))
	env := toolCacheTestEnvironment(root, checkout)
	if runtime.GOOS != "windows" {
		env["HOME"] = filepath.Join(root, "other")
		if err := toolCachePrepare(checkout, env); err == nil || err.Error() != "Nx cache mount does not match HOME; set the container HOME in its target environment" {
			t.Fatalf("unexpected Nx mismatch result: %v", err)
		}
		return
	}
	env["USERPROFILE"] = filepath.Join(root, "other")
	var logs bytes.Buffer
	t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(&logs, nil))))
	toolCacheMust(t, toolCachePrepare(checkout, env))
	if _, ok := env["MJ_NX_HOME_DIR"]; ok || !strings.Contains(logs.String(), "WARN") || !strings.Contains(logs.String(), "Nx") {
		t.Fatalf("Nx mount = %q, logs = %q", env["MJ_NX_HOME_DIR"], logs.String())
	}
}

func TestToolCacheGradleInitLinkFailure(t *testing.T) {
	original := installGradleDirLink
	t.Cleanup(func() { installGradleDirLink = original })
	installGradleDirLink = func(source, destination string) error {
		return errors.New("cannot create a junction to a network share")
	}
	testGradleStagingFailure(t, func(t *testing.T, dir string) {
		toolCacheMust(t, os.Mkdir(filepath.Join(dir, "scripts"), 0o755))
	})
	if runtime.GOOS != "windows" {
		t.Run("unreadable", func(t *testing.T) {
			testGradleStagingFailure(t, func(t *testing.T, dir string) {
				// A self-referential link fails stat even when tests run as root.
				toolCacheMust(t, os.Symlink("README.txt", filepath.Join(dir, "README.txt")))
			})
		})
	}
}

func testGradleStagingFailure(t *testing.T, fixture func(*testing.T, string)) {
	t.Helper()
	for _, name := range []string{"fresh", "reload"} {
		t.Run(name, func(t *testing.T) {
			root := core.ShortTempDir(t)
			source := filepath.Join(root, "network", "gradle")
			init := filepath.Join(source, "init.d")
			toolCacheMust(t, os.MkdirAll(init, 0o755))
			fixture(t, init)
			for _, file := range []string{"settings.gradle", "go.mod"} {
				toolCacheMust(t, os.WriteFile(filepath.Join(root, file), nil, 0o644))
			}
			env := toolCacheTestEnvironment(root, root)
			env["PATH"] = root
			env["USERPROFILE"] = env["HOME"]
			env["GRADLE_USER_HOME"] = source
			if name == "reload" {
				env["MJ_ORIGINAL_GRADLE_USER_HOME"] = source
				env["GRADLE_USER_HOME"] = filepath.Join(root, "previous")
			}
			command, err := os.Executable()
			toolCacheMust(t, err)
			spec := AcpSupervisorSpec{Command: command, Cwd: root, Environment: env, ExcludedEnvironment: []string{"GOCACHE"}}
			launch, err := PrepareHarnessLaunch(t.Context(), core.HarnessKindKimi, core.HarnessRuntimePolicyImage, core.ExecutionPolicyConfiguredApprovals, spec)
			toolCacheMust(t, err)
			defer launch.Release()
			if len(launch.notices) != 1 || !strings.Contains(launch.notices[0].English(), "the user Gradle home could not be staged") {
				t.Fatalf("notices = %v", launch.notices)
			}
			for _, got := range []launcherEnvironment{launch.environment, launch.Spec.Environment} {
				if _, ok := got.get("MJ_ORIGINAL_GRADLE_USER_HOME"); ok || got["GRADLE_USER_HOME"] != source {
					t.Errorf("Gradle home = %q, original = %q", got["GRADLE_USER_HOME"], got["MJ_ORIGINAL_GRADLE_USER_HOME"])
				}
				if got["GOCACHE"] != filepath.Join(env["MJ_TOOL_CACHE_DIR"], "go") || got["MJ_BUILD_TOOL_BIN"] == "" {
					t.Errorf("other caches not prepared: GOCACHE = %q, bin = %q", got["GOCACHE"], got["MJ_BUILD_TOOL_BIN"])
				}
			}
		})
	}
}

func TestToolCacheGradleRemovesStaleUserSettings(t *testing.T) {
	root := core.ShortTempDir(t)
	checkout := filepath.Join(root, "checkout")
	toolCacheMust(t, os.Mkdir(checkout, 0755))
	toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "settings.gradle"), nil, 0644))
	env := toolCacheTestEnvironment(root, checkout)
	source := filepath.Join(env["HOME"], ".gradle")
	toolCacheMust(t, os.MkdirAll(filepath.Join(source, "init.d"), 0755))
	files := []string{"init.gradle", "init.gradle.kts", "init.d/user.gradle", "gradle.properties"}
	for _, name := range files {
		toolCacheMust(t, os.WriteFile(filepath.Join(source, name), []byte("org.gradle.caching=false\n"), 0644))
	}
	toolCacheMust(t, toolCachePrepare(checkout, env))
	dest := env["GRADLE_USER_HOME"]
	for _, name := range files {
		data, err := os.ReadFile(filepath.Join(dest, name))
		toolCacheMust(t, err)
		if !bytes.Contains(data, []byte("false")) {
			t.Fatalf("missing user settings in %s", name)
		}
	}
	toolCacheMust(t, os.Rename(source, source+"-old"))
	toolCacheMust(t, toolCachePrepare(checkout, env))
	for _, name := range files[:3] {
		if _, err := os.Lstat(filepath.Join(dest, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stale %s: %v", name, err)
		}
	}
	props, err := os.ReadFile(filepath.Join(dest, "gradle.properties"))
	toolCacheMust(t, err)
	if strings.TrimSpace(string(props)) != "org.gradle.caching=true" {
		t.Fatalf("properties = %q", props)
	}
	entries, err := os.ReadDir(filepath.Join(dest, "init.d"))
	toolCacheMust(t, err)
	if len(entries) != 1 || entries[0].Name() != "zz-mjolnir-build-cache.gradle" {
		t.Fatalf("init.d = %v", entries)
	}
}

func TestToolCacheGradleIgnoresNonDirectoryInit(t *testing.T) {
	for _, kind := range []string{"file", "link"} {
		t.Run(kind, func(t *testing.T) {
			root := core.ShortTempDir(t)
			env := toolCacheTestEnvironment(root, root)
			source := filepath.Join(env["HOME"], ".gradle", "init.d")
			toolCacheMust(t, os.WriteFile(filepath.Join(root, "settings.gradle"), nil, 0o644))
			toolCacheMust(t, os.MkdirAll(source, 0o755))
			toolCacheMust(t, os.WriteFile(filepath.Join(source, "user.gradle"), nil, 0o644))
			toolCacheMust(t, toolCachePrepare(root, env))
			staged := filepath.Join(env["GRADLE_USER_HOME"], "init.d", "user.gradle")
			_, err := os.Stat(staged)
			toolCacheMust(t, err)

			toolCacheMust(t, os.Rename(source, source+"-old"))
			if kind == "link" {
				_, err := core.InstallFileLink(filepath.Join(source+"-old", "user.gradle"), source)
				toolCacheMust(t, err)
			} else {
				toolCacheMust(t, os.WriteFile(source, nil, 0o644))
			}
			toolCacheMust(t, toolCachePrepare(root, env))
			if _, err := os.Lstat(staged); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("stale Gradle script %s: %v", staged, err)
			}
		})
	}
}

func TestToolCacheGradleInitChangesType(t *testing.T) {
	root := core.ShortTempDir(t)
	env := toolCacheTestEnvironment(root, root)
	source := filepath.Join(env["HOME"], ".gradle", "init.d", "user.gradle")
	toolCacheMust(t, os.WriteFile(filepath.Join(root, "settings.gradle"), nil, 0o644))
	toolCacheMust(t, os.MkdirAll(source, 0o755))
	checkDirectory := func() {
		t.Helper()
		toolCacheMust(t, toolCachePrepare(root, env))
		target, err := os.Readlink(filepath.Join(env["GRADLE_USER_HOME"], "init.d", "user.gradle"))
		toolCacheMust(t, err)
		if !launcherSamePath(target, source) {
			t.Fatalf("Gradle directory link = %q, want %q", target, source)
		}
	}
	checkDirectory()
	toolCacheMust(t, os.Remove(source))
	toolCacheMust(t, os.WriteFile(source, []byte("// user init"), 0o644))
	toolCacheMust(t, toolCachePrepare(root, env))
	entry := filepath.Join(env["GRADLE_USER_HOME"], "init.d", "user.gradle")
	data, err := os.ReadFile(entry)
	toolCacheMust(t, err)
	if string(data) != "// user init" {
		t.Fatalf("Gradle init file = %q", data)
	}
	if runtime.GOOS == "windows" {
		info, err := os.Lstat(entry)
		toolCacheMust(t, err)
		if !info.Mode().IsRegular() {
			t.Fatalf("expected a private regular file, got %v", info.Mode())
		}
	}
	toolCacheMust(t, os.Remove(source))
	toolCacheMust(t, os.Mkdir(source, 0o755))
	checkDirectory()
}

func TestToolCacheMbxConfigurationMoves(t *testing.T) {
	root := core.ShortTempDir(t)
	lookup := filepath.Join(root, "lookup")
	directory := filepath.Join(lookup, "mbx")
	first := filepath.Join(root, "first")
	env := map[string]string{"XDG_CONFIG_HOME": lookup, "AppData": lookup}
	for _, version := range []string{"first", "second", "third"} {
		source := filepath.Join(root, version)
		toolCacheMust(t, os.Mkdir(source, 0755))
		toolCacheMust(t, os.WriteFile(filepath.Join(source, "config.toml"), []byte(version), 0644))
		if runtime.GOOS == "windows" && version == "first" {
			toolCacheMust(t, os.Mkdir(lookup, 0755))
			toolCacheMust(t, core.InstallDirectoryLink(first, directory))
		}
		env["MJ_MBX_CONFIG_DIR"] = source
		toolCacheMust(t, linkBuildCacheConfiguration(context.Background(), env))
		if runtime.GOOS == "windows" {
			// The account junction must survive both live and dangling.
			target, err := os.Readlink(directory)
			toolCacheMust(t, err)
			if target != first {
				t.Fatalf("account junction after %s = %q, want %q", version, target, first)
			}
			if version == "second" {
				toolCacheMust(t, os.RemoveAll(first))
			}
		} else {
			data, err := os.ReadFile(filepath.Join(directory, "config.toml"))
			toolCacheMust(t, err)
			if string(data) != version {
				t.Fatalf("mbx config = %q, want %q", data, version)
			}
			if version == "second" {
				toolCacheMust(t, os.RemoveAll(source))
			}
		}
	}
}

func TestToolCacheManagedPreflightPreservesLiveLaunchers(t *testing.T) {
	root := core.ShortTempDir(t)
	tools := filepath.Join(root, "tools")
	toolCacheMust(t, os.Mkdir(tools, 0o755))
	manifest := filepath.Join(root, "Makefile")
	toolCacheMust(t, os.WriteFile(manifest, nil, 0o644))
	env := toolCacheTestEnvironment(root, root)
	env["PATH"] = tools
	env["USERPROFILE"] = env["HOME"]
	for _, name := range []string{"make", "mbx"} {
		installTestBuildTool(t, env, tools, name, "printf '<%s>\\n' \"$@\"\n")
	}
	// A custom native bridge exercises managed preparation without a download.
	command, err := os.Executable()
	toolCacheMust(t, err)
	config := core.WorkerLaunchConfig{
		Harness:             core.HarnessKindAntigravity,
		HarnessRuntime:      core.HarnessRuntimePolicyManaged,
		ExecutionPolicy:     core.ExecutionPolicyConfiguredApprovals,
		BridgeCommand:       command,
		Cwd:                 root,
		Environment:         env,
		ExcludedEnvironment: []string{"MJ_MBX_EXEC_ACTIVE"},
	}
	if !config.RequiresHarnessPreparation() {
		t.Fatal("fixture would bypass managed preparation")
	}
	prepare := func() *PreparedHarnessLaunch {
		t.Helper()
		launch, err := PrepareHarnessLaunch(t.Context(), config.Harness, config.HarnessRuntime, config.ExecutionPolicy, primarySupervisorSpec(&config))
		toolCacheMust(t, err)
		return launch
	}
	live := prepare()
	defer live.Release()
	bin := live.environment["MJ_BUILD_TOOL_BIN"]
	wrapper := launcherPath(bin, "make")
	toolCacheMust(t, os.Remove(manifest))
	nx := env["MJ_NX_HOME_DIR"]
	toolCacheMust(t, os.Remove(nx))
	toolCacheMust(t, PrepareManagedHarness(t.Context(), config))
	if _, err := os.Stat(nx); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("preflight restored the missing Nx root: %v", err)
	}
	output, err := toolCacheTestRun(root, live.environment, wrapper, "build")
	toolCacheMust(t, err)
	if !strings.Contains(output, "<exec>") || !strings.Contains(output, "<build>") {
		t.Fatalf("live make launcher lost its mbx settings: %q", output)
	}
	next := prepare()
	defer next.Release()
	if _, err := os.Lstat(wrapper); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("obsolete launcher %s: %v", wrapper, err)
	}
}

func TestToolCacheRemovesStaleBuildLaunchers(t *testing.T) {
	for _, missing := range []string{"make", "mbx", "Makefile"} {
		t.Run(missing, func(t *testing.T) {
			root := core.ShortTempDir(t)
			checkout := filepath.Join(root, "checkout")
			tools := filepath.Join(root, "tools")
			toolCacheMust(t, os.Mkdir(checkout, 0755))
			toolCacheMust(t, os.Mkdir(tools, 0755))
			manifest := filepath.Join(checkout, "Makefile")
			toolCacheMust(t, os.WriteFile(manifest, nil, 0644))
			env := toolCacheTestEnvironment(root, checkout)
			env["PATH"] = tools
			for _, name := range []string{"make", "mbx"} {
				installTestBuildTool(t, env, tools, name, "exit 0\n")
			}
			toolCacheMust(t, toolCachePrepare(checkout, env))
			bin := env["MJ_BUILD_TOOL_BIN"]
			paths := []string{launcherPath(bin, "make")}
			if sessionLaunchersArePrograms {
				paths = append(paths, filepath.Join(filepath.Dir(bin), "make.json"))
			}
			for _, path := range paths {
				_, err := os.Stat(path)
				toolCacheMust(t, err)
			}
			if missing == "Makefile" {
				toolCacheMust(t, os.Remove(manifest))
			} else {
				toolCacheMust(t, removeLauncherLink(launcherPath(tools, missing)))
				if missing == "make" && runtime.GOOS == "windows" {
					toolCacheMust(t, os.WriteFile(filepath.Join(tools, "make.cmd"), nil, 0644))
				}
			}
			toolCacheMust(t, toolCachePrepare(checkout, env))
			for _, path := range paths {
				if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("stale launcher file %s: %v", path, err)
				}
			}
		})
	}
}

func TestToolCacheFreezesRelativeToolPaths(t *testing.T) {
	root := core.ShortTempDir(t)
	t.Chdir(root)
	tools := filepath.Join(root, "tools")
	checkout := filepath.Join(root, "checkout")
	sub := filepath.Join(checkout, "sub")
	toolCacheMust(t, os.Mkdir(tools, 0o755))
	toolCacheMust(t, os.MkdirAll(sub, 0o755))
	toolCacheMust(t, os.WriteFile(filepath.Join(checkout, "MODULE.bazel"), nil, 0o644))
	env := toolCacheTestEnvironment(root, checkout)
	env["PATH"] = "tools"
	installTestBuildTool(t, env, tools, "bazel", "printf '<%s>\\n' \"$@\"\n")
	real, found, err := findBuildTool("bazel", env)
	toolCacheMust(t, err)
	if !found || !filepath.IsAbs(real) {
		t.Fatalf("bazel resolved to %q, found %v", real, found)
	}
	// The Bazel launcher runs below the checkout, where the original
	// relative PATH cannot find the tool.
	toolCacheMust(t, toolCachePrepare(checkout, env))
	output, err := toolCacheTestRun(sub, env, "bazel", "build")
	toolCacheMust(t, err)
	if lines := toolCacheLines(output); len(lines) != 2 || !strings.HasPrefix(lines[0], "<--bazelrc=") || lines[1] != "<build>" {
		t.Fatalf("Bazel launcher output = %q", output)
	}
}

func TestToolCacheLaunchersStayUnderWorkerRoot(t *testing.T) {
	login, err := core.EvalSymlinks(core.ShortTempDir(t))
	toolCacheMust(t, err)
	t.Chdir(login)
	checkout := filepath.Join(login, "checkout")
	profile := filepath.Join(login, "session profile")
	tools := filepath.Join(login, "tools")
	for _, dir := range []string{checkout, profile, tools} {
		toolCacheMust(t, os.Mkdir(dir, 0o755))
	}
	for _, name := range []string{"MODULE.bazel", "build.gradle"} {
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, name), nil, 0o644))
	}
	env := toolCacheTestEnvironment(login, checkout)
	env["PATH"], env["USERPROFILE"], env["HOME"] = tools, profile, profile
	private := filepath.Join(".local", "share", "hel", "workers", "session", "tool-cache")
	env["MJ_TOOL_CACHE_HOME"] = private
	installTestBuildTool(t, env, tools, "bazel", "exit 0\n")
	toolCacheMust(t, toolCachePrepare(checkout, env))
	bin := env["MJ_BUILD_TOOL_BIN"]
	if got := filepath.Dir(filepath.Dir(bin)); !launcherSamePath(got, filepath.Join(login, private)) {
		t.Fatalf("launcher bin %q outside worker root", bin)
	}
	if got := env["MJ_ORIGINAL_GRADLE_USER_HOME"]; !launcherSamePath(got, filepath.Join(profile, ".gradle")) {
		t.Fatalf("Gradle settings home = %q", got)
	}
	_, err = toolCacheTestRun(checkout, env, "bazel", "--version")
	toolCacheMust(t, err)
}

func TestToolCacheRejectedFilesystemIsNotGranted(t *testing.T) {
	for _, rejected := range []string{"MJ_TOOL_CACHE_DIR", "MJ_NX_HOME_DIR"} {
		t.Run(rejected, func(t *testing.T) {
			root := core.ShortTempDir(t)
			env := toolCacheTestEnvironment(root, root)
			bad := env[rejected]
			shared, nx, private := env["MJ_TOOL_CACHE_DIR"], env["MJ_NX_HOME_DIR"], env["MJ_TOOL_CACHE_HOME"]
			notices := restoreToolCacheRootsWith(env, func(path string) error {
				if path == bad {
					return errors.New("remote filesystem")
				}
				return nil
			})
			if len(notices) != 1 {
				t.Fatalf("notices = %v", notices)
			}
			if _, ok := env[rejected]; ok {
				t.Fatalf("%s still configured", rejected)
			}
			if rejected == "MJ_TOOL_CACHE_DIR" {
				// Without the shared cache, Go keeps its own default location.
				toolCacheMust(t, os.MkdirAll(filepath.Join(root, "home"), 0o777))
				toolCacheMust(t, os.WriteFile(filepath.Join(root, "go.mod"), nil, 0o666))
				toolCacheMust(t, toolCachePrepare(root, env))
				if got, set := env["GOCACHE"]; set {
					t.Fatalf("GOCACHE = %q after the shared cache was rejected", got)
				}
			}
			grants := resolveSessionDirectoriesWithHostMbx(&core.WorkerLaunchConfig{}, env, false)
			want := []string{nx}
			if rejected == "MJ_NX_HOME_DIR" {
				want = []string{shared, private}
			}
			if !slices.Equal(grants.toolCache, want) || !slices.Equal(grants.additional, want) {
				t.Fatalf("grants = %+v, want %v", grants, want)
			}
		})
	}
}
