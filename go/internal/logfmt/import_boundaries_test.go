// Go-only guard: the Go packages' imports mirror the Rust crates' Cargo
// dependencies, so a Go edge with no Cargo counterpart is a regression.

package logfmt

import (
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// forbiddenImport is a package that must not reach another package.
type forbiddenImport struct {
	from string
	to   string
	// direct limits the rule to imports written in from itself, for a pair
	// that Cargo also joins through other crates.
	direct bool
	why    string
}

var forbiddenImports = []forbiddenImport{
	{
		from: "cmd/mj-worker", to: "internal/workerstaging",
		why: "the worker uses the target-side workerstore, not daemon-side staging",
	},
	{from: "internal/setup", to: "internal/controller", direct: true, why: "setup uses targets directly and must not depend on controller"},
	{
		from: "internal/client", to: "internal/workerbin",
		why: "mj-client does not depend on mj-worker-bin; share logging through internal/logfmt",
	},
	{
		from: "internal/client", to: "internal/worker",
		why: "mj-client does not depend on mj-worker",
	},
	{
		from: "internal/setup", to: "internal/sessionruntime", direct: true,
		why: "mj-setup does not depend on mj-session-runtime; share Result through internal/async",
	},
	{
		from: "internal/sessionruntime", to: "internal/history",
		why: "sessionruntime receives history execution from daemon as a sessionruntime.HistoryExecutor, so sessionwiki edits do not rebuild sessionruntime, controller or setup",
	},
	{
		from: "internal/cli", to: "internal/daemon",
		why: "cli must not import daemon; shared poller types live in internal/daemonfeed and daemon operations go behind cli.DaemonHooks",
	},
	{
		from: "internal/daemonfeed", to: "internal/controller",
		why: "daemonfeed must stay off controller so cli and controller do not couple through it",
	},
	{
		from: "internal/daemonfeed", to: "internal/daemon",
		why: "daemonfeed is shared by cli and daemon and must not depend back on daemon",
	},
	{
		from: "internal/daemonfeed", to: "internal/cli",
		why: "daemonfeed is imported by cli and must not depend back on cli",
	},
	{
		from: "internal/store", to: "internal/client",
		why: "store shares wire types through internal/wiretypes, so client edits do not rebuild store",
	},
	{
		from: "internal/server", to: "internal/controller",
		why: "server takes the recovery scan as core.OrphanScan, so server compiles beside controller rather than after it (#1872)",
	},
	{
		from: "internal/buildcache", to: "internal/store",
		why: "buildcache takes a placement as buildcache.WorkspacePlacement, so buildcache and worker compile beside store rather than after it (#1872)",
	},
}

// allowedDirectImports caps the direct workspace imports of narrow shared
// packages so new edges (such as daemonfeed -> store) cannot creep in and
// erode the build split.
var allowedDirectImports = map[string][]string{
	// async is a leaf over the standard library, so every package can share
	// its channel and lock types without importing the session runtime or core.
	"internal/async": {},
	"internal/logfmt": {
		"internal/core",
	},
	// wiretypes holds the pure wire types and serde helpers that store and
	// client share; it must stay free of transport and storage code. Its
	// display labels translate through l10n, a leaf that core imports too.
	"internal/wiretypes": {
		"internal/core",
		"internal/l10n",
	},
	"internal/daemonfeed": {
		"internal/async",
		"internal/client",
		"internal/core",
		"internal/sessionruntime",
		"internal/targets",
		"internal/wiretypes",
	},
}

const workspaceImportPrefix = "github.com/BrokkAi/mjolnir/go/"

// workspaceImports is the import graph of every production file under
// internal and cmd, whatever its build tags, so a Darwin- or Windows-only
// import is caught on a Linux runner too. Keys and values are package
// directories relative to go/ (`internal/client`).
func workspaceImports(t *testing.T) map[string][]string {
	t.Helper()
	root := filepath.Join("..", "..")
	graph := map[string][]string{}
	for _, parent := range []string{"internal", "cmd"} {
		top := filepath.Join(root, parent)
		err := filepath.WalkDir(top, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := entry.Name()
			if entry.IsDir() {
				if path != top && (name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, filepath.Dir(path))
			if err != nil {
				return err
			}
			from := filepath.ToSlash(relative)
			for _, spec := range file.Imports {
				imported, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				if to, ok := strings.CutPrefix(imported, workspaceImportPrefix); ok && !slices.Contains(graph[from], to) {
					graph[from] = append(graph[from], to)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return graph
}

// shortestImportChain is the shortest path from one package to another along
// imports, or nil when there is none.
func shortestImportChain(graph map[string][]string, from, to string) []string {
	previous := map[string]string{from: ""}
	queue := []string{from}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, next := range graph[current] {
			if _, seen := previous[next]; seen {
				continue
			}
			previous[next] = current
			if next == to {
				chain := []string{to}
				for at := current; at != ""; at = previous[at] {
					chain = append([]string{at}, chain...)
				}
				return chain
			}
			queue = append(queue, next)
		}
	}
	return nil
}

func TestForbiddenImportBoundaries(t *testing.T) {
	graph := workspaceImports(t)
	if len(graph["internal/client"]) == 0 || len(graph["internal/setup"]) == 0 || len(graph["internal/cli"]) == 0 || len(graph["internal/daemonfeed"]) == 0 {
		t.Fatalf("the import graph is missing expected packages; the walk is not reaching them")
	}
	for _, rule := range forbiddenImports {
		if rule.direct {
			if slices.Contains(graph[rule.from], rule.to) {
				t.Errorf("%s imports %s: %s", rule.from, rule.to, rule.why)
			}
			continue
		}
		if chain := shortestImportChain(graph, rule.from, rule.to); chain != nil {
			t.Errorf("%s reaches %s: %s\n\t%s", rule.from, rule.to, rule.why, strings.Join(chain, " -> "))
		}
	}
	for pkg, allowed := range allowedDirectImports {
		for _, dep := range graph[pkg] {
			if !slices.Contains(allowed, dep) {
				t.Errorf("%s directly imports %s, outside its allowed workspace imports %v", pkg, dep, allowed)
			}
		}
	}
}

// workerBuildInputs is the path list go/scripts/build.sh hashes into the
// worker's build identity, as written: paths relative to the repository root.
func workerBuildInputs(t *testing.T) []string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("..", "..", "worker-build-inputs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for line := range strings.SplitSeq(string(text), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			paths = append(paths, line)
		}
	}
	return paths
}

// The Go form of mj-core's
// worker_input_paths_cover_the_normal_and_build_dependency_closure: a package
// the worker is built from but the list omits could change without the
// worker's identity changing, and the daemon would keep running the old
// worker as if it were current. The graph ignores build tags, so a package
// only the Windows or macOS worker imports must be listed too: every
// platform's build stamps the same identity.
func TestWorkerBuildInputsCoverEveryPackageTheWorkerImports(t *testing.T) {
	inputs := workerBuildInputs(t)
	for _, required := range []string{"go/go.mod", "go/go.sum"} {
		if !slices.Contains(inputs, required) {
			t.Errorf("%s is missing from worker-build-inputs.txt", required)
		}
	}
	graph := workspaceImports(t)
	const worker = "cmd/mj-worker"
	if len(graph[worker]) == 0 {
		t.Fatalf("the import graph has no imports for %s; the walk is not reaching it", worker)
	}
	visited := map[string]bool{}
	pending := []string{worker}
	for len(pending) > 0 {
		pkg := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if visited[pkg] {
			continue
		}
		visited[pkg] = true
		pending = append(pending, graph[pkg]...)
		if !slices.Contains(inputs, "go/"+pkg) {
			t.Errorf("worker dependency %s is missing from worker-build-inputs.txt\n\t%s",
				pkg, strings.Join(shortestImportChain(graph, worker, pkg), " -> "))
		}
	}
}

// The identity helper decides whether a daemon keeps its running workers
// across an upgrade, so its digest must follow the listed paths and nothing
// else. In a throwaway repository holding the real path list: a commit outside
// the list leaves the identity alone and a commit inside it changes it;
// MJ_WORKER_INPUTS_ID overrides the digest; and a tree without Git gets the
// fallback revision.
func TestWorkerIdentityHelperFollowsTheListedInputsOnly(t *testing.T) {
	helper, err := filepath.Abs(filepath.Join("..", "..", "scripts", "worker_build_inputs.py"))
	if err != nil {
		t.Fatal(err)
	}
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Neither the caller's override, nor a repository its Git variables name,
	// nor one above the temporary directory may decide the answer.
	environment := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "MJ_WORKER_INPUTS_ID=") || strings.HasPrefix(entry, "GIT_")
	})
	environment = append(environment, "GIT_CEILING_DIRECTORIES="+scratch)
	run := func(directory string, extra []string, name string, args ...string) string {
		t.Helper()
		command := exec.Command(name, args...)
		command.Dir = directory
		command.Env = append(slices.Clone(environment), extra...)
		output, err := command.Output()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, exit.Stderr)
			}
			t.Fatalf("%s %s: %v", name, strings.Join(args, " "), err)
		}
		return strings.TrimSpace(string(output))
	}

	repository := filepath.Join(scratch, "repository")
	write := func(relative, text string) {
		t.Helper()
		path := filepath.Join(repository, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	list, err := os.ReadFile(filepath.Join("..", "..", "worker-build-inputs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	write("go/worker-build-inputs.txt", string(list))
	for _, input := range workerBuildInputs(t) {
		write(input+"/input.txt", "initial worker input")
	}
	write("README.md", "documentation\n")
	git := func(args ...string) {
		t.Helper()
		run(repository, nil, "git", args...)
	}
	commit := func(message string) {
		t.Helper()
		git("add", "--all")
		git("commit", "--quiet", "-m", message)
	}
	git("init", "--quiet")
	git("config", "user.name", "Worker identity test")
	git("config", "user.email", "worker-identity@example.invalid")
	git("config", "commit.gpgsign", "false")
	commit("initial worker inputs")

	fallback := strings.Repeat("a", 40)
	identity := func(packageRoot string, extra ...string) string {
		t.Helper()
		return run(scratch, extra, python, helper, "--package-root", packageRoot, "--fallback-revision", fallback)
	}
	packageRoot := filepath.Join(repository, "go")
	initial := identity(packageRoot)
	if len(initial) != 40 || initial == fallback {
		t.Fatalf("the identity of a repository is %q, not a digest of its inputs", initial)
	}
	write("README.md", "documentation changed\n")
	commit("documentation only")
	if got := identity(packageRoot); got != initial {
		t.Errorf("a commit outside the listed paths changed the identity from %s to %s", initial, got)
	}
	write("go/cmd/mj-worker/input.txt", "worker input changed")
	commit("worker input changed")
	if got := identity(packageRoot); got == initial {
		t.Errorf("a commit to a listed path left the identity at %s", initial)
	}

	override := strings.Repeat("b", 40)
	if got := identity(packageRoot, "MJ_WORKER_INPUTS_ID="+override); got != override {
		t.Errorf("with MJ_WORKER_INPUTS_ID=%s the identity is %s", override, got)
	}

	withoutGit := filepath.Join(scratch, "without-git")
	if err := os.Mkdir(withoutGit, 0o777); err != nil {
		t.Fatal(err)
	}
	if got := identity(withoutGit); got != fallback {
		t.Errorf("a tree without Git has the identity %s, not the fallback revision %s", got, fallback)
	}
}
