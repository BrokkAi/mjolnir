// Port of mj-targets/src/test_isolation.rs.
//
// Running one test alone in a child of the test binary, for tests that need
// process-global state (the data directory, the database writer, the
// working directory) to themselves.
//
// Rust's libtest selects one test with `--exact <module>::<name>`; a Go test
// binary selects it with `-test.run '^<Name>$'`. The API keeps Rust's shape
// so callers port unchanged: the child runs the Go test named by the last
// `::` segment of the name, so `TestName("targets::tests", "TestFoo")` and
// plain "TestFoo" both select TestFoo.

package targets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// IncludeIgnoredEnv is set to "1" in a child built with IncludeIgnored. Go
// has no ignored tests; a Go port of a Rust `#[ignore]` case runs when this
// is set and skips otherwise (Rust: libtest's `--ignored`).
const IncludeIgnoredEnv = "MJ_TEST_INCLUDE_IGNORED"

// IsolatedTestChildEnv is set to "1" in every child NewIsolatedTest starts.
// A package TestMain can use it to tell an isolated child from its top-level
// test process and leave the explicit fixture paths the child was given in
// place.
const IsolatedTestChildEnv = "MJ_ISOLATED_TEST_CHILD"

// globalLogChildEnvironment marks the child GlobalLogInIsolatedChild runs.
const globalLogChildEnvironment = "MJ_GLOBAL_LOG_TEST_CHILD"

// GlobalLogInIsolatedChild installs a global log handler in a child running
// only the named test, so the log also has what other goroutines say.
// Returns true in the child and false after the child passes.
//
// module and test name the test as TestName takes them; storeRoot is the
// child's temporary store (Rust: a `tempfile::tempdir()`, which a Go test
// takes from t.TempDir()).
func GlobalLogInIsolatedChild(t testing.TB, module string, test string, storeRoot string, handler slog.Handler) bool {
	t.Helper()
	if os.Getenv(globalLogChildEnvironment) == "" {
		NewIsolatedTest(TestName(module, test)).
			Env(globalLogChildEnvironment, "1").
			IsolatedStore(storeRoot).
			Run(t)
		return false
	}
	slog.SetDefault(slog.New(handler))
	return true
}

// TestName is the name that selects one test of this binary, given its
// module path (Rust: the `--exact` name from `module_path!()`).
//
// `module_path!()` carries the crate name, which libtest's filter does not.
// mj-daemon's tests use this too, so any crate name is stripped.
func TestName(modulePath string, test string) string {
	module := modulePath
	if _, rest, ok := strings.Cut(modulePath, "::"); ok {
		module = rest
	}
	return fmt.Sprintf("%s::%s", module, test)
}

// IsolatedTest re-runs one test alone, in a child of this test binary.
//
// The data directory, the installed database writer, the log handler and
// the process working directory are all process-global, so a test that
// needs its own has to be the only test in its process. The child runs the
// named test alone, and Run fails the parent with the child's own output
// when it does not pass.
//
// Build the name with TestName.
type IsolatedTest struct {
	name string
	// pattern is the -test.run expression the child was given.
	pattern string
	// ran matches the "=== RUN" line of the selected test or of a subtest
	// beneath it.
	ran *regexp.Regexp
	// skippedAncestor matches the "--- SKIP" line of a test above the
	// selected one, which ended before it could start the selection.
	skippedAncestor *regexp.Regexp
	command         *exec.Cmd
	// env holds the variables set (value) or removed (nil) for the child,
	// applied over the inherited environment as Rust's Command does.
	env map[string]*string
	// storeRoot is the directory IsolatedStore gave the child, which the
	// child may leave read-only (a rendered project memory is 0400 in 0500
	// directories).
	storeRoot string
	// configDir is the empty configuration directory NewIsolatedTest gave
	// the child by default, removed after the child exits. A test that sets
	// MJ_CONFIG_DIR itself (directly or through IsolatedStore) replaces it.
	configDir string
}

func NewIsolatedTest(name string) *IsolatedTest {
	executable, err := os.Executable()
	if err != nil {
		panic(fmt.Sprintf("this test binary: %v", err))
	}
	selected := name
	if index := strings.LastIndex(name, "::"); index >= 0 {
		selected = name[index+len("::"):]
	}
	pattern := "^" + selected + "$"
	test := &IsolatedTest{
		name:            name,
		pattern:         pattern,
		ran:             ranLine(selected),
		skippedAncestor: skippedAncestorLine(selected),
		command:         exec.Command(executable, "-test.run="+pattern, "-test.v"),
		env:             map[string]*string{},
	}
	// The instance name selects the default viewer port and the store
	// layout, so a child owns it: an inherited one changes output the
	// child's goldens pin. A test that needs an instance sets it with Env.
	test.EnvRemove("MJ_INSTANCE")
	test.Env(IsolatedTestChildEnv, "1")
	// The child gets its own empty configuration directory by default: an
	// inherited MJ_CONFIG_DIR (a session's shell exports one for the
	// default instance) would make it load the host's real config.toml,
	// and removing the variable would fall back to the host's default
	// configuration directory. A test that needs a configuration sets
	// MJ_CONFIG_DIR with Env or IsolatedStore, which replaces this one.
	configDir, err := os.MkdirTemp("", "mjolnir-isolated-test-config-*")
	if err != nil {
		panic(fmt.Sprintf("isolated test configuration directory: %v", err))
	}
	test.configDir = configDir
	test.Env("MJ_CONFIG_DIR", configDir)
	// SSH connection sharing turns itself off when the control socket's path
	// would be too long, so with a store in a temporary directory it depends
	// on the length of a random name, and a fake ssh sees different commands
	// from run to run. A test of sharing pins it with
	// core.SetSSHConnectionSharingForTest, which wins over this.
	test.Env(core.ControlMasterEnv, "off")
	// Control commands run a staged current worker, so a child that
	// exercises them needs a worker source. A test names its own with Env,
	// which replaces this one.
	if runtime.GOOS != "windows" {
		test.Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher())
	}
	return test
}

// Env sets a variable for the child. The marker a test uses to tell the
// child apart from the parent goes here too.
func (t *IsolatedTest) Env(key string, value string) *IsolatedTest {
	t.env[key] = &value
	return t
}

// EnvRemove removes a variable from the child, such as the default worker
// source.
func (t *IsolatedTest) EnvRemove(key string) *IsolatedTest {
	t.env[key] = nil
	return t
}

// IsolatedStore gives the child its own configuration and data directories
// under root.
func (t *IsolatedTest) IsolatedStore(root string) *IsolatedTest {
	t.storeRoot = root
	return t.Env("MJ_DATA_DIR", filepath.Join(root, "data")).
		Env("MJ_CONFIG_DIR", filepath.Join(root, "config"))
}

// environment is the child's environment: this process's, with the
// variables set and removed by Env and EnvRemove.
func (t *IsolatedTest) environment() []string {
	environment := []string{}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if _, changed := t.env[name]; !changed {
			environment = append(environment, entry)
		}
	}
	for name, value := range t.env {
		if value != nil {
			environment = append(environment, name+"="+*value)
		}
	}
	return environment
}

// removeConfigDir removes the default empty configuration directory
// NewIsolatedTest created. It runs after the child exits, so a test that
// replaced MJ_CONFIG_DIR through Env or IsolatedStore keeps its own
// directory.
func (t *IsolatedTest) removeConfigDir() {
	if t.configDir != "" {
		_ = os.RemoveAll(t.configDir)
		t.configDir = ""
	}
}

// Output runs the child without a parent test deadline and leaves the
// verdict to the caller. Use Run to inherit the parent test's budget.
func (t *IsolatedTest) Output() (core.ProcessOutput, error) {
	return t.output(context.Background())
}

func (t *IsolatedTest) output(ctx context.Context) (core.ProcessOutput, error) {
	defer t.removeConfigDir()
	if t.storeRoot != "" {
		defer MakeTreeWritable(t.storeRoot)
	}
	command := t.command
	command.Env = t.environment()
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr

	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return core.ProcessOutput{}, fmt.Errorf("start isolated %s: %w", t.name, context.DeadlineExceeded)
		}
		// Give Go time to print the child's stacks, then leave another
		// margin for killing, reaping and reporting before the parent panics.
		margin := min(2*time.Second, remaining/3)
		command.Args = append(command.Args, "-test.timeout="+(remaining-2*margin).String())
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-margin))
		defer cancel()
		// Inherited output handles must not hold Wait past the parent alarm.
		command.WaitDelay = margin / 2
	}
	if err := ctx.Err(); err != nil {
		return core.ProcessOutput{}, fmt.Errorf("start isolated %s: %w", t.name, err)
	}
	err := runIsolated(ctx, command)
	output := core.ProcessOutput{Status: command.ProcessState, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	var exited *exec.ExitError
	if err != nil && !errors.As(err, &exited) {
		return output, fmt.Errorf("run isolated %s: %w\nstdout:\n%s\nstderr:\n%s", t.name, err, lossyText(output.Stdout), lossyText(output.Stderr))
	}
	return t.requireRan(output)
}

// Observe the leader without reaping it or waiting for output. Descendants
// may keep both pipes open until we kill the tree, and on Unix reaping the
// leader first would allow its process group ID to be recycled.
func runIsolated(ctx context.Context, command *exec.Cmd) error {
	tree, wait, err := startIsolatedTree(command)
	if err != nil {
		return err
	}
	defer tree.close()
	exited := make(chan error, 1)
	go func() { exited <- waitForIsolatedExit(command.Process) }()
	var canceled error
	select {
	case err = <-exited:
	case <-ctx.Done():
		canceled = ctx.Err()
	}
	killErr := tree.kill(command.WaitDelay)
	if canceled != nil {
		err = <-exited
	}
	waitErr := wait()
	if cause := errors.Join(canceled, err, killErr); cause != nil {
		return cause
	}
	return waitErr
}

// requireRan is an error when the child exited successfully without running the
// selected test. Go's test binary exits 0 when -test.run matches nothing, so
// a misspelled or renamed selection would otherwise skip the isolated body
// without a trace. With -test.v every test that starts, even one that then
// skips, prints a "=== RUN" line naming it. For a "Parent/sub" selection Go
// starts Parent to look for sub, so only a line for the selected test itself
// (or a subtest beneath it) counts. Output and Run both end here. A failed
// child is left to the caller.
func (t *IsolatedTest) requireRan(output core.ProcessOutput) (core.ProcessOutput, error) {
	if output.Status == nil || !output.Status.Success() {
		return output, nil
	}
	if t.ran.Match(output.Stdout) {
		return output, nil
	}
	// A parent that skips before it calls t.Run never starts the subtest.
	if t.skippedAncestor != nil && t.skippedAncestor.Match(output.Stdout) {
		return output, nil
	}
	return output, fmt.Errorf("isolated %s ran no tests: -test.run=%s matched none in this test binary\nstdout:\n%s\nstderr:\n%s",
		t.name, t.pattern, lossyText(output.Stdout), lossyText(output.Stderr))
}

// ranLine matches the "=== RUN" line of the test a literal selection names:
// the name itself, with the "#NN" Go appends to a repeated one, or a subtest
// beneath it. Go prints a test's spaces as underscores.
func ranLine(selected string) *regexp.Regexp {
	name := strings.ReplaceAll(selected, " ", "_")
	return regexp.MustCompile(`(?m)^=== RUN   ` + regexp.QuoteMeta(name) + `(#\d+)?(/.*)?\r?$`)
}

// Run runs the child and fails tb with its output if it did not pass. Call it
// from tb's own goroutine, as Fatalf requires.
func (t *IsolatedTest) Run(tb testing.TB) core.ProcessOutput {
	tb.Helper()
	ctx := tb.Context()
	// testing.T exposes -test.timeout through Deadline, not Context.
	if parent, ok := tb.(interface{ Deadline() (time.Time, bool) }); ok {
		if deadline, ok := parent.Deadline(); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
		}
	}
	output, err := t.output(ctx)
	if err != nil {
		tb.Fatalf("%v", err)
	}
	if output.Status == nil || !output.Status.Success() {
		tb.Fatalf("isolated %s failed\nstdout:\n%s\nstderr:\n%s",
			t.name, lossyText(output.Stdout), lossyText(output.Stderr))
	}
	return output
}

// skippedAncestorLine matches the "--- SKIP" line of a test above the
// selected subtest ("Parent" for "Parent/sub"), or nil for a top-level
// selection.
func skippedAncestorLine(selected string) *regexp.Regexp {
	name := strings.ReplaceAll(selected, " ", "_")
	var ancestors []string
	for index, character := range name {
		if character == '/' {
			ancestors = append(ancestors, regexp.QuoteMeta(name[:index]))
		}
	}
	if len(ancestors) == 0 {
		return nil
	}
	return regexp.MustCompile(`(?m)^\s*--- SKIP: (` + strings.Join(ancestors, "|") + `)(#\d+)? \(`)
}
