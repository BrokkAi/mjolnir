// Port of mj-core/src/test_hooks.rs.

// Crash-boundary hooks and subprocess fixtures for isolated tests.
//
// Runtime hooks and shared test fixtures stay inactive until explicitly
// enabled via EnableTestHooks or EnableTestFixtures. A test package opts in
// to the fixtures by calling EnableTestFixtures from an init function in one
// of its test files (Rust's `enable_test_fixtures_on_startup!`).

package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	fakeWorkerOnce sync.Once
	fakeWorkerPath string

	testHooksInitialWD string

	testHooksEnabled    atomic.Bool
	testFixturesEnabled atomic.Bool
)

func init() {
	if wd, err := os.Getwd(); err == nil {
		testHooksInitialWD = wd
	}
}

// EnableTestHooks turns on the crash-boundary hooks for this process.
func EnableTestHooks() { testHooksEnabled.Store(true) }

// TestHooksEnabled reports whether EnableTestHooks was called.
func TestHooksEnabled() bool { return testHooksEnabled.Load() }

// EnableTestFixtures opts a test process into shared library fixtures.
// Runtime hooks require their own opt-in.
func EnableTestFixtures() { testFixturesEnabled.Store(true) }

// TestFixturesEnabled reports whether EnableTestFixtures was called.
func TestFixturesEnabled() bool { return testFixturesEnabled.Load() }

// testGlideEndpoint is the GLiDE endpoint a test process routes the default
// classifier source to, set once (Rust TEST_GLIDE_ENDPOINT, a OnceLock).
var testGlideEndpoint struct {
	mu       sync.Mutex
	endpoint *string
}

// SetTestGlideEndpoint routes the default classifier source of this test
// process to endpoint. It panics when the endpoint was already set.
func SetTestGlideEndpoint(endpoint string) {
	testGlideEndpoint.mu.Lock()
	defer testGlideEndpoint.mu.Unlock()
	if testGlideEndpoint.endpoint != nil {
		panic("set test GLiDE endpoint once")
	}
	testGlideEndpoint.endpoint = &endpoint
}

// TestGlideEndpoint is the endpoint SetTestGlideEndpoint set, if any.
func TestGlideEndpoint() (string, bool) {
	testGlideEndpoint.mu.Lock()
	defer testGlideEndpoint.mu.Unlock()
	if testGlideEndpoint.endpoint == nil {
		return "", false
	}
	return *testGlideEndpoint.endpoint, true
}

// ReachTestHook stops at the named crash boundary when an isolated test asks
// for it through MJ_TEST_HOOK: it marks <MJ_TEST_HOOK_DIR>/<name>.reached and
// waits up to 120 seconds for <name>.continue. It does nothing until
// EnableTestHooks is called.
func ReachTestHook(name string) error {
	if !TestHooksEnabled() {
		return nil
	}
	if value, ok := os.LookupEnv("MJ_TEST_HOOK"); !ok || value != name {
		return nil
	}
	if value, ok := os.LookupEnv("MJ_CHAOS_ISOLATED"); !ok || value != "1" {
		return fmt.Errorf("test hook %s requires MJ_CHAOS_ISOLATED=1", name)
	}
	for _, b := range []byte(name) {
		if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_') {
			return fmt.Errorf("invalid test hook name %q", name)
		}
	}
	directory, ok := os.LookupEnv("MJ_TEST_HOOK_DIR")
	if !ok {
		return errors.New("active test hook requires MJ_TEST_HOOK_DIR")
	}
	if info, err := os.Stat(directory); err != nil || !info.IsDir() {
		return fmt.Errorf("test hook directory %s does not exist", directory)
	}
	directory = ResolveParentSteps(directory)
	reached := filepath.Join(directory, name+".reached")
	if err := publishTestHookMarker(reached); err != nil {
		return fmt.Errorf("publish test hook marker %s: %w", reached, err)
	}
	continuation := filepath.Join(directory, name+".continue")
	deadline := time.Now().Add(120 * time.Second)
	for {
		if info, err := os.Stat(continuation); err == nil && info.Mode().IsRegular() {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("test hook %s timed out waiting for %s", name, continuation)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// publishTestHookMarker writes this process's ID to reached. Tests wait for
// the file to exist and then read it, so it appears only once it is complete.
// The first process to reach a hook keeps the marker: linking, unlike
// renaming, never replaces one that is already there.
func publishTestHookMarker(reached string) error {
	staged, err := stageReplacement(reached, fmt.Appendf(nil, "pid=%d\n", os.Getpid()), LeftoverScratch)
	if err != nil {
		return err
	}
	defer RemoveLeftover(staged, LeftoverScratch)
	if err := os.Link(staged, reached); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// FakeCommandDispatcher is the checked-in executable used by fake commands
// and worker fixtures (testdata/test_hooks/fake-command.sh). Unix only.
func FakeCommandDispatcher() string {
	return testHookDispatcher("fake-command.sh")
}

// ScriptOnlyFakeDispatcher is a checked-in dispatcher that runs the
// adjacent .script without the lifecycle shortcuts in
// FakeCommandDispatcher (testdata/test_hooks/script-only-command.sh). Unix
// only.
func ScriptOnlyFakeDispatcher() string {
	return testHookDispatcher("script-only-command.sh")
}

func testHookDispatcher(name string) string {
	if _, source, _, ok := runtime.Caller(0); ok && filepath.IsAbs(source) {
		return filepath.Join(filepath.Dir(source), "testdata", "test_hooks", name)
	}
	// Under GOFLAGS=-trimpath (set by toolCachePrepare so checkouts share
	// GOCACHE), runtime.Caller returns a module-relative path. Walk up from the
	// startup working directory to find the Go module's checked-in fixture.
	rel := filepath.Join("internal", "core", "testdata", "test_hooks", name)
	for dir := testHooksInitialWD; dir != ""; {
		if mod, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && mod.Mode().IsRegular() {
			candidate := filepath.Join(dir, rel)
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				return candidate
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	panic(fmt.Sprintf("fake command dispatcher %s could not be located from %q", name, testHooksInitialWD))
}

// TestPython is the absolute path of a Python 3 interpreter for a fixture
// written in Python. Being on PATH does not make one usable: Windows puts a
// `python3` there that only says to install Python from the Microsoft Store,
// and a fixture run by it looks like a worker that never answers, so the test
// waits out the worker's whole startup limit. Each candidate therefore has to
// run, and with none that does the test fails here, naming what was tried.
var TestPython = sync.OnceValue(func() string {
	var tried []string
	for _, name := range []string{"python3", "python"} {
		path, err := exec.LookPath(name)
		if err == nil {
			path, err = filepath.Abs(path)
		}
		if err == nil {
			err = exec.Command(path, "-c", "import sys; sys.exit(sys.version_info[0] != 3)").Run()
		}
		if err == nil {
			return path
		}
		tried = append(tried, fmt.Sprintf("%s: %v", name, err))
	}
	panic("this test needs Python 3: " + strings.Join(tried, "; "))
})

// FakeWorkerDispatcher is a worker stand-in carrying the build identity a
// test binary reports. Built before tests start, so executing it cannot race
// a test's writer. Unix only.
func FakeWorkerDispatcher() string {
	fakeWorkerOnce.Do(func() {
		script, err := os.ReadFile(FakeCommandDispatcher())
		if err != nil {
			panic(fmt.Sprintf("fake command fixture: %v", err))
		}
		identity := PackageVersion + "+" + testRevision
		stamped := fmt.Sprintf("%s\n#MJ-BUILD-ID:%s\n#\x00MJ-WORKER-BUILD:%s\x00\n", script, identity, identity)
		sum := sha256.Sum256([]byte(stamped))
		path := filepath.Join(os.TempDir(), "mj-go-fake-worker-"+LowerHex(sum[:8])+".sh")
		if existing, err := os.ReadFile(path); err == nil && string(existing) == stamped {
			fakeWorkerPath = path
			return
		}
		// Rust generates this file at build time, before any test runs. Here
		// it is written with the fork lock held, so no child started
		// meanwhile inherits the write descriptor (ETXTBSY), and renamed into
		// place complete.
		syscall.ForkLock.Lock()
		defer syscall.ForkLock.Unlock()
		temporary := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
		if err := os.WriteFile(temporary, []byte(stamped), 0o755); err != nil {
			panic(fmt.Sprintf("write stamped fake worker: %v", err))
		}
		if err := os.Chmod(temporary, 0o755); err != nil {
			panic(fmt.Sprintf("make fake worker executable: %v", err))
		}
		if err := os.Rename(temporary, path); err != nil {
			panic(fmt.Sprintf("install stamped fake worker: %v", err))
		}
		fakeWorkerPath = path
	})
	return fakeWorkerPath
}

// InstallFakeCommand installs a shell stand-in, under program, for a command
// the code under test looks up on PATH in directory.
//
// No test may exec a file it has just written. execve answers ETXTBSY ("Text
// file busy") while any process still holds that file open for writing, and
// a test binary is multi-threaded: if another thread forks between the write
// and the exec, its child inherits the still-open write descriptor and keeps
// the file busy past the point where the writer closed it. That is the race
// behind issue #1036. Writing under a temporary name and renaming does not
// fix it, because a rename keeps the same inode.
//
// So the name on PATH is a symlink to a checked-in dispatcher, which this
// process never opens for writing, and the behaviour goes in
// <program>.script, which only /bin/sh ever reads. Nothing execs a written
// file at any point. Windows starts only executables, and has no ETXTBSY:
// there the name on PATH is <program>.exe, a launcher that runs the
// dispatcher under POSIXShell (fake_command_windows.go).
func InstallFakeCommand(directory, program, script string) {
	installFakeWithDispatcher(FakeCommandDispatcher(), directory, program, script)
}

// InstallScriptOnlyFake installs a stand-in without the worker lifecycle
// shortcuts in the default dispatcher. The script itself is read by the
// shell, never executed. Unix only.
func InstallScriptOnlyFake(directory, program, script string) {
	installFakeWithDispatcher(ScriptOnlyFakeDispatcher(), directory, program, script)
}

// InstallFakeWorker installs a worker stand-in, like InstallFakeCommand, that
// carries a test binary's worker stamp, so controller code running in a test
// accepts it as a matching worker.
func InstallFakeWorker(directory, program, script string) {
	installFakeWithDispatcher(FakeWorkerDispatcher(), directory, program, script)
}

// InstallFakeWorkerFrom installs a worker stand-in from dispatcher. A test in
// which a real program verifies the worker passes the stand-in stamped with
// that program's identity.
func InstallFakeWorkerFrom(dispatcher, directory, program, script string) {
	installFakeWithDispatcher(dispatcher, directory, program, script)
}

func installFakeWithDispatcher(dispatcher, directory, program, script string) {
	if info, err := os.Stat(dispatcher); err != nil || !info.Mode().IsRegular() {
		panic(fmt.Sprintf("fake command dispatcher is missing at %s", dispatcher))
	}
	if err := os.WriteFile(filepath.Join(directory, program+".script"), []byte(script), 0o666); err != nil {
		panic(fmt.Sprintf("write the %s stand-in: %v", program, err))
	}
	installFakeOnPath(dispatcher, directory, program)
}

// replaceFakeFile removes a stand-in a test installed before under path: a
// directory may host several fakes, and a test may replace one.
func replaceFakeFile(path, program string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		panic(fmt.Sprintf("replace the %s stand-in: %v", program, err))
	}
}

// POSIXShellPath is a path on this machine as POSIXShell spells it, for a
// script that plays a POSIX target here: the same on Unix; on Windows the
// shell's own physical spelling of it.
func POSIXShellPath(path string) (string, error) {
	if runtime.GOOS != "windows" {
		return path, nil
	}
	shell, err := POSIXShell()
	if err != nil {
		return "", err
	}
	// The physical spelling, as `cd -P` and `pwd -P` give it: the product
	// resolves a host path that way (the mbx probes, a host's home), and
	// cygpath alone follows Git's /tmp mount, so the two would name one
	// directory differently. The deepest existing directory is resolved and
	// a missing tail kept. Go finds that directory: the shell's own search
	// once walked a missing path under /tmp up to the root and returned it
	// unresolved, so a missing path and its existing parent came out under
	// different mounts. The path travels in the environment, as Git's shell
	// rewrites a Windows command line's backslashes.
	existing, tail := path, ""
	for {
		if info, err := os.Stat(existing); err == nil && info.IsDir() {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("spell %q for the POSIX shell: no directory of it exists", path)
		}
		tail = "/" + filepath.Base(existing) + tail
		existing = parent
	}
	command := exec.Command(shell, "-c", `p=$(cygpath -u -- "$MJ_SHELL_PATH") || exit 1
cd -P -- "$p" && pwd -P`)
	command.Env = append(os.Environ(), "MJ_SHELL_PATH="+existing)
	output, err := Capture(context.Background(), command)
	if err != nil {
		return "", err
	}
	if !output.Status.Success() {
		return "", fmt.Errorf("spell %q for the POSIX shell: %s", path, output.Stderr)
	}
	resolved := strings.TrimSuffix(strings.TrimSuffix(string(output.Stdout), "\n"), "/")
	if resolved == "" && tail == "" {
		return "/", nil
	}
	return resolved + tail, nil
}

// POSIXShellKeepingPATH is a POSIX shell that runs with exactly the PATH it
// is given, for a test of what a script does to PATH or without a tool. On
// Unix that is POSIXShell. On Windows, Git's bin/sh.exe (POSIXShell) puts
// Git's tools ahead of the PATH it is given; the shell it starts,
// usr/bin/sh.exe, does not.
func POSIXShellKeepingPATH() (string, error) {
	shell, err := POSIXShell()
	if err != nil || runtime.GOOS != "windows" {
		return shell, err
	}
	keeping := filepath.Join(filepath.Dir(filepath.Dir(shell)), "usr", "bin", "sh.exe")
	if _, err := os.Stat(keeping); err != nil {
		return "", fmt.Errorf("Git for Windows has no usr/bin/sh.exe beside %s: %w", shell, err)
	}
	return keeping, nil
}

// LocalPathFixture is path, written with `/` from the root, as a path absolute
// on this machine: path itself on Unix, and on Windows the same path on the
// drive of the temporary directory (`C:\workers\<id>`). It is for a fixture
// that records a local bare worker root or project directory nothing reads or
// writes; the store takes only a path absolute on this machine there.
func LocalPathFixture(path string) string {
	if runtime.GOOS != "windows" {
		return path
	}
	return filepath.VolumeName(os.TempDir()) + filepath.FromSlash(path)
}

// POSIXShellPathOnHost is where a path POSIXShell printed lies on this
// machine. On Unix the shell sees this machine's paths. On Windows it is Git's
// MSYS shell, which spells paths its own way (`/c/Users/...`, and `%TEMP%` as
// `/tmp`), so the shell's own cygpath says.
func POSIXShellPathOnHost(path string) (string, error) {
	if runtime.GOOS != "windows" {
		return path, nil
	}
	shell, err := POSIXShell()
	if err != nil {
		return "", err
	}
	output, err := Capture(context.Background(), exec.Command(shell, "-c", `cygpath -w -- "$1"`, "host-path", path))
	if err != nil {
		return "", err
	}
	if !output.Status.Success() {
		return "", fmt.Errorf("cygpath %q: %s", path, output.Stderr)
	}
	return strings.TrimSpace(string(output.Stdout)), nil
}

// POSIXShell is a POSIX shell on this machine, for fixtures that run a
// target's scripts, or a fake command's, here. On Windows that is the `sh`
// of Git for Windows, found from git rather than PATH: `git --exec-path` is
// `<git>/mingw64/libexec/git-core`, and `<git>/bin/sh.exe` starts the shell
// with Git's own tools (cat, rm, touch, git) on its PATH.
func POSIXShell() (string, error) {
	if runtime.GOOS != "windows" {
		return exec.LookPath("sh")
	}
	return POSIXShellFromGit(context.Background(), exec.Command("git", "--exec-path"))
}

// POSIXShellFromGit finds the shell belonging to a selected Git executable.
func POSIXShellFromGit(ctx context.Context, git *exec.Cmd) (string, error) {
	output, err := Capture(ctx, git)
	if err != nil {
		return "", fmt.Errorf("ask git where it is installed: %w", err)
	}
	if !output.Status.Success() {
		return "", fmt.Errorf("git --exec-path failed: %s", output.Stderr)
	}
	execPath := filepath.FromSlash(strings.TrimSpace(string(output.Stdout)))
	shell := filepath.Join(execPath, "..", "..", "..", "bin", "sh.exe")
	if _, err := os.Stat(shell); err != nil {
		return "", fmt.Errorf("Git for Windows has no sh beside %s: %w", execPath, err)
	}
	return shell, nil
}

// Environment shared by the controller and daemon tests that run a stand-in
// relay (Rust module test_hooks::latch_relay): the parent test sets it on the
// command that runs the relay, and the worker's serve_latch_relay reads it.
// The relay runs as LatchRelayChildTest in a second process of the same test
// binary.
const (
	// LatchRelayChildTest is the exact test that serves the relay; every
	// test binary that starts one defines it.
	LatchRelayChildTest          = "stand_in_relay::latch_relay_child_serves_stdio"
	LatchRelayRoot               = "MJ_TEST_LATCH_RELAY_ROOT"
	LatchRelayMaxProtocol        = "MJ_TEST_LATCH_RELAY_MAX_PROTOCOL"
	LatchRejectProjectMemory     = "MJ_TEST_LATCH_REJECT_PROJECT_MEMORY"
	LatchRecordSubagentAdmission = "MJ_TEST_LATCH_RECORD_SUBAGENT_ADMISSION"
	LatchDropAdmissionCloseReply = "MJ_TEST_LATCH_DROP_ADMISSION_CLOSE_REPLY"
	LatchRelayStarts             = "MJ_TEST_LATCH_RELAY_STARTS"
	LatchRelayRejectRelease      = "MJ_TEST_LATCH_REJECT_RELEASE"
	LatchRelayRunning            = "MJ_TEST_LATCH_RELAY_RUNNING"
	LatchCheckpointOnly          = "MJ_TEST_LATCH_CHECKPOINT_ONLY"
	// LatchRelayLostHistory opens a relay whose history was acknowledged, so
	// that a client without any of it needs a live cut, and keeps that cut
	// waiting as a running turn does.
	LatchRelayLostHistory = "MJ_TEST_LATCH_LOST_HISTORY"
	// LatchRelayFreshNative opens a new native session with this id instead
	// of reloading one, as a restored worker does when its launch names no
	// native session, or when the harness has no record of the session it
	// was asked to reload.
	LatchRelayFreshNative = "MJ_TEST_LATCH_FRESH_NATIVE"
	// LatchRelayReplacedUnused, with LatchRelayFreshNative: the native
	// session the new one replaced because this session never used it.
	// Unset, the relay gives no reason.
	LatchRelayReplacedUnused = "MJ_TEST_LATCH_REPLACED_UNUSED"
	// LatchRelayAnswerPrompts answers every dispatched prompt with one agent
	// message, like a harness.
	LatchRelayAnswerPrompts = "MJ_TEST_LATCH_ANSWER_PROMPTS"
	// LatchRelayAnswer is the text of the answer LatchRelayAnswerPrompts
	// gives.
	LatchRelayAnswer         = "answered by the stand-in harness"
	LatchRelayStartupDelayMs = "MJ_TEST_LATCH_STARTUP_DELAY_MS"
	// LatchRelayJournalsBeforeClose has the worker write something of its
	// own just before it reads a Close, and complete the Close once the
	// barrier it seals has ended, the way a live worker does. The value names
	// the write: LateHarnessNotification or LateHarnessQuestion.
	LatchRelayJournalsBeforeClose = "MJ_TEST_LATCH_JOURNALS_BEFORE_CLOSE"
	// LateHarnessNotification is a harness notification that changes no
	// work, which waits behind the cut.
	LateHarnessNotification = "notification"
	// LatchRelayHoldCommand holds the first request that submits this relay
	// command (`begin_checkpoint` or `close`) until the parent test lets it
	// go: the worker creates <LatchRelayHoldPath>.reached and waits for
	// <LatchRelayHoldPath>.release. A test uses it to act at an exact point
	// of a close.
	LatchRelayHoldCommand = "MJ_TEST_LATCH_HOLD_COMMAND"
	LatchRelayHoldPath    = "MJ_TEST_LATCH_HOLD_PATH"
	// LateHarnessQuestion is a question for a person, which cannot wait and
	// spoils the cut.
	LateHarnessQuestion = "question"
	LatchRelaySession   = "018f9dd2-a3b4-7c8d-9000-0123456789ab"
)

// Environment of the stand-in relay that the leased-submission tests run
// (Rust module test_hooks::leased_relay); the worker's serve_leased_relay
// reads it.
const (
	// LeasedRelayChildTest is the exact test that serves the relay; every
	// test binary that starts one defines it.
	LeasedRelayChildTest = "stand_in_relay::leased_relay_child_serves_stdio"
	LeasedRelayRoot      = "MJ_TEST_LEASED_RELAY_ROOT"
	LeasedRelaySession   = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	// RelayRequestLog is the file in the relay root where the stdio relay
	// child logs each request.
	RelayRequestLog = "requests.log"
	// RelaySessionConfigured makes the stdio relay child report an open
	// harness session.
	RelaySessionConfigured = "MJ_TEST_RELAY_SESSION_CONFIGURED"
	ClearMailboxControl    = "MJ_TEST_CLEAR_MAILBOX_CONTROL"
	DropAdmissionOpenReply = "MJ_TEST_DROP_ADMISSION_OPEN_REPLY"
)

// Environment that steps a stand-in relay child, latch or leased, through the
// start of its connection before it serves, for a test whose worker is slow
// to start or not there. The child is the whole relay proxy, one process, so
// these stand in for a shell script around it: a client that kills a proxy
// while a script forks can leave the script's children holding the proxy's
// pipes on Windows, where there are no process groups to kill (#2175).
const (
	// StandInRelayStarts names a file the child appends a line to as it
	// starts, whether or not it then serves.
	StandInRelayStarts = "MJ_TEST_STAND_IN_RELAY_STARTS"
	// StandInRelayStartHold names a file. A child that starts while the file
	// exists creates <file>.reached and waits for <file>.release before it
	// answers a request, or exits if the client closes its stdin first.
	StandInRelayStartHold = "MJ_TEST_STAND_IN_RELAY_START_HOLD"
	// StandInRelayServesWhile names a file. A child that starts while the file
	// is missing is a worker that is not there: it reads the first request
	// line and exits without answering it.
	StandInRelayServesWhile = "MJ_TEST_STAND_IN_RELAY_SERVES_WHILE"
)

// TestHelper is the part of testing.T used by held command fixtures.
type TestHelper interface {
	Helper()
	Fatal(...any)
	Error(...any)
	Cleanup(func())
}

// testGateOwner supplies the owner check for held fake commands. Check the
// test that wrote the script, even if a daemon starts it after the test dies.
// Git's shell may not see Windows PIDs, and Python's os.kill(pid, 0) would
// terminate the process on Windows. There the kernel removes our marker on
// last close, including when the test process is killed.
func testGateOwner(t TestHelper) (shell, python string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		return testGateUnixOwner(os.Getpid())
	}
	file, err := subprocessAnonymousFile()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	return "[ -f " + PosixQuote(filepath.ToSlash(file.Name())) + " ]", fmt.Sprintf("os.stat(%+q)", file.Name())
}

// A signal-zero probe alone also succeeds for an unreaped zombie. Read
// field 3 after the last ") " in Linux stat (comm may contain parentheses).
// The Linux shell probe uses only builtins, even with an empty PATH.
func testGateUnixOwner(pid int) (shell, python string) {
	if runtime.GOOS == "linux" {
		shell = fmt.Sprintf(`{
    IFS= read -r mj_stat < /proc/%d/stat &&
    case "${mj_stat##*) }" in Z*|X*|x*) false ;; *) true ;; esac
} 2>/dev/null`, pid)
		python = fmt.Sprintf(`with open("/proc/%d/stat", "rb") as stat:
    if stat.read().rpartition(b") ")[2][:1] in (b"", b"Z", b"X", b"x"):
        raise SystemExit(1)`, pid)
		return shell, python
	}
	shell = fmt.Sprintf(`{
    mj_ps=ps
    if [ -x /bin/ps ]; then mj_ps=/bin/ps; fi
    kill -0 %[1]d && mj_stat=$("$mj_ps" -o stat= -p %[1]d) &&
    case "$mj_stat" in ""|*Z*) false ;; *) true ;; esac
} 2>/dev/null`, pid)
	python = fmt.Sprintf(`os.kill(%[1]d, 0)
import subprocess
ps = "/bin/ps" if os.access("/bin/ps", os.X_OK) else "ps"
result = subprocess.run([ps, "-o", "stat=", "-p", "%[1]d"], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
state = result.stdout.strip()
if result.returncode or not state or b"Z" in state:
    raise SystemExit(1)`, pid)
	return shell, python
}

// TestShellWait holds a fake command while the shell condition is true.
// Losing the test must abort the command, never act as a successful release.
// Exit 1 ends only the shell running the loop, so callers that use a
// subshell must propagate its status.
func TestShellWait(t TestHelper, condition string) string {
	t.Helper()
	owner, _ := testGateOwner(t)
	return "while " + condition + "; do " + owner + " || exit 1; " +
		"if [ -x /bin/sleep ]; then /bin/sleep 0.01; else sleep 0.01; fi; done"
}

// TestShellGate waits for the shell-quoted release path to appear.
func TestShellGate(t TestHelper, release string) string {
	t.Helper()
	return "mj_release=" + release + `; case "$mj_release" in
  */*) mj_dir=${mj_release%/*}; [ -n "$mj_dir" ] || mj_dir=/ ;;
  *) mj_dir=. ;;
esac; ` +
		TestShellWait(t, `[ ! -e "$mj_release" ] && { [ -d "$mj_dir" ] || exit 1; }`)
}

// TestPythonGate defines wait_for_file(path) for a Python fake command.
func TestPythonGate(t TestHelper) string {
	t.Helper()
	_, owner := testGateOwner(t)
	owner = strings.ReplaceAll(owner, "\n", "\n            ")
	return `def wait_for_file(path):
    import os, time
    while not os.path.exists(path):
        try:
            ` + owner + `
            os.stat(os.path.dirname(path) or ".")
        except OSError:
            raise SystemExit(1)
        time.sleep(0.01)
`
}
