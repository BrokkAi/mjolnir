// Port of the tests in mj-worker-bin/src/main.rs.

package workerbin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func init() { core.EnableTestFixtures() }

func TestRunnerStartWriteFailurePreventsMutation(t *testing.T) {
	if path := os.Getenv("MJ_TEST_RUNNER_CREATE_DIR"); path != "" {
		os.Args = []string{"hel.exe", "worker", "--hel-run", "ensure-directory", "--path", path}
		if err := os.Stderr.Close(); err != nil {
			t.Fatal(err)
		}
		os.Exit(Main())
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "created")
	cmd := exec.Command(exe, "-test.run=^TestRunnerStartWriteFailurePreventsMutation$")
	cmd.Env = append(os.Environ(), "MJ_TEST_RUNNER_CREATE_DIR="+path)
	output, err := core.RunWithInput(cmd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("ensure-directory ran despite failed start marker write: stat error = %v", err)
	}
	if output.Status.ExitCode() != 1 || len(output.Stdout) != 0 {
		t.Fatalf("status=%v stdout=%q stderr=%q", output.Status, output.Stdout, output.Stderr)
	}
}

func TestMemoryMcpIgnoresTheLegacyRootArgument(t *testing.T) {
	parsed, err := parseCli([]string{
		"hel",
		"worker",
		"memory-mcp",
		"--root",
		"/profile/projects/session/memory",
		"--history-socket",
		"/worker/control.sock",
	})
	if err != nil {
		t.Fatal(err)
	}
	worker, ok := parsed.command.(commandWorker)
	if !ok {
		t.Fatalf("parsed %#v", parsed.command)
	}
	memory, ok := worker.command.(workerCommandMemoryMcp)
	if !ok || memory.historySocket == nil || *memory.historySocket != "/worker/control.sock" {
		t.Fatalf("parsed %#v", worker.command)
	}
}

// A precondition failure leaves its reason on the process, not a generic
// error: the daemon maps this exit code to a 409 carrying that reason.
// Hard-won: 5d4d3a8: Caller-fixable export refusals were returned as server errors indistinguishable from broken git.
func TestExportRefusalWireSeparatesThePrivateDiagnostic(t *testing.T) {
	words := l10n.Msg("%s is not a regular file", "a\nb")
	for _, diagnostic := range []error{nil, errors.New("private workspace detail")} {
		var refused exportRefused
		if !errors.As(exportError(checkpoint.SessionExportErrorRefused{Words: words, Err: diagnostic}), &refused) {
			t.Fatal("expected export refusal")
		}
		var out, log strings.Builder
		if err := refused.print(func(line string) { out.WriteString(line + "\n") }, func(line string) { log.WriteString(line + "\n") }); err != nil {
			t.Fatal(err)
		}
		if out.String() != `{"refusal":{"format":"%s is not a regular file","args":[{"s":"a\nb"}]}}`+"\n" {
			t.Fatalf("stdout = %q", out.String())
		}
		var decoded struct{ Refusal l10n.Message }
		if err := json.Unmarshal([]byte(out.String()), &decoded); err != nil || decoded.Refusal.English() != words.English() {
			t.Fatalf("decoded refusal = %v, %v", decoded, err)
		}
		want := words.English()
		if diagnostic != nil {
			want = diagnostic.Error()
		}
		if log.String() != want+"\n" {
			t.Fatalf("stderr = %q", log.String())
		}
	}
}

func TestAnExportPreconditionFailureCarriesTheRefusalExitCode(t *testing.T) {
	root := t.TempDir()
	_, readErr := checkpoint.ReadSessionFile(root, "../secret.txt")
	if readErr == nil {
		t.Fatal("a path leaving the workspace was read")
	}
	var refusal exportRefused
	if !errors.As(exportError(readErr), &refusal) {
		t.Fatalf("a path leaving the workspace is a refusal: %v", readErr)
	}
	if !strings.Contains(refusal.Error(), "..") {
		t.Fatalf("the refusal names the reason: %s", refusal)
	}
	if checkpoint.ExportRefusedExitCode != 3 {
		t.Fatalf("ExportRefusedExitCode = %d", checkpoint.ExportRefusedExitCode)
	}

	var missingRemote exportRefused
	if !errors.As(pushError(checkpoint.PushBranchErrorNoRemote{}, ""), &missingRemote) ||
		missingRemote.Error() != "no push remote configured" {
		t.Fatalf("missing remote = %v", pushError(checkpoint.PushBranchErrorNoRemote{}, ""))
	}

	// A remote branch with commits the session lacks is a refusal the
	// caller reads without Git's output, which goes to standard error for
	// the daemon's log.
	const gitOutput = "push the session branch: ! [rejected] HEAD -> work (fetch first) error: failed to push some refs to '/home/private/origin.git'"
	var behind exportRefused
	if !errors.As(pushError(checkpoint.PushBranchErrorNonFastForward{Remote: "origin", Branch: "work", Err: errors.New(gitOutput)}, ""), &behind) ||
		behind.message != `branch "work" on remote "origin" already has commits that are not in this session; choose a different branch name or reconcile the remote branch` ||
		behind.diagnostic != gitOutput {
		t.Fatalf("a push behind the remote branch = %#v", behind)
	}

	// A push that actually ran and failed is not a refusal; it stays an
	// ordinary error so the daemon reports it as a failure.
	failed := pushError(checkpoint.PushBranchErrorFailed{Err: errors.New("git exploded")}, "")
	if errors.As(failed, new(exportRefused)) {
		t.Fatalf("a failed push is a refusal: %v", failed)
	}
}

// runSelf runs this test binary's named test as a child with stdin, the way
// the Rust tests re-run their own executable.
func runSelf(t *testing.T, name string, stdin []byte, environment map[string]string) core.CommandOutput {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := core.NewCommandSpec(executable, []string{"-test.run=^" + name + "$", "-test.count=1"}).WithSensitiveStdin(stdin)
	command.Env = environment
	output, err := core.CancellableProcessExecutorWithTimeout(30 * time.Second).Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// Hard-won: #1543: the receiving worker also capped fetched artifacts at 16 MiB.
func TestFetchStorageAcceptsLargeFilesAndRefusesTruncatedInput(t *testing.T) {
	const childRoot = "MJ_TEST_FETCH_STORAGE_ROOT"
	const source = "/workspace/λ binary.dat"
	const session = "source-session"
	const length = 17 * 1024 * 1024
	if _, ok := os.LookupEnv(childRoot); ok {
		err := runCommand(context.Background(), commandWorker{workerArgs{command: workerCommandStoreFetch{
			session:   session,
			source:    source,
			directory: false,
			length:    length,
		}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeStdout([]byte("\n")); err != nil {
			t.Fatal(err)
		}
		return
	}
	root := t.TempDir()
	data := make([]byte, length)
	for index := range data {
		data[index] = byte(index % 251)
	}
	environment := map[string]string{}
	for _, key := range []string{childRoot, "TMPDIR", "TEMP", "TMP", "MJ_DATA_DIR"} {
		environment[key] = root
	}
	output := runSelf(t, t.Name(), data, environment)
	if output.Status != 0 {
		t.Fatalf("status %d: %s%s", output.Status, output.Stdout, output.Stderr)
	}
	var saved checkpoint.SavedFetch
	found := false
	for _, line := range strings.Split(string(output.Stdout), "\n") {
		if json.Unmarshal([]byte(line), &saved) == nil {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("worker returns saved-file metadata: %s", output.Stdout)
	}
	if !strings.HasPrefix(saved.Path, filepath.Join(root, "mjolnir", session)+string(filepath.Separator)) {
		t.Fatalf("saved at %s", saved.Path)
	}
	if saved.Source != source || saved.Bytes != length {
		t.Fatalf("saved %+v", saved)
	}
	if stored, err := os.ReadFile(saved.Path); err != nil || !bytes.Equal(stored, data) {
		t.Fatalf("stored file differs: %v", err)
	}
	output = runSelf(t, t.Name(), make([]byte, 128*1024), environment)
	if output.Status == 0 {
		t.Fatal("truncated input was accepted")
	}
	if !strings.Contains(string(output.Stdout), "incomplete fetch transfer") &&
		!strings.Contains(string(output.Stderr), "incomplete fetch transfer") {
		t.Fatalf("stdout %s stderr %s", output.Stdout, output.Stderr)
	}
	if stored, err := os.ReadFile(saved.Path); err != nil || !bytes.Equal(stored, data) {
		t.Fatalf("a truncated transfer replaced the stored file: %v", err)
	}
}

// Hard-won: #1661: fetch refused the session's own TMPDIR.
func TestFetchAllowsTheSessionTempDirWhenTheProcessTempDirDiffers(t *testing.T) {
	const child = "MJ_TEST_FETCH_SESSION_TEMP"
	if mode, ok := os.LookupEnv(child); ok {
		path, ok := os.LookupEnv("MJ_TEST_FETCH_PATH")
		if !ok {
			t.Fatal("MJ_TEST_FETCH_PATH is not set")
		}
		err := runCommand(context.Background(), commandWorker{workerArgs{command: workerCommandFetch{
			path:  path,
			roots: nil,
			temp:  true,
		}}}, nil)
		switch {
		case mode == "allow" && err == nil:
			return
		case mode == "allow":
			t.Fatalf("%v", err)
		case mode == "refuse" && err != nil:
			if message := err.Error(); !strings.Contains(message, "outside the directories a session shares") {
				t.Fatal(message)
			}
			return
		case mode == "refuse":
			t.Fatal("a path outside every fetch root was fetched")
		default:
			t.Fatalf("unknown fetch child mode %s", mode)
		}
	}

	// Rust's CARGO_MANIFEST_DIR: the package's source directory, which is
	// neither `/tmp` nor the child's temporary directory.
	scratch, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tempDirIn := func() string {
		directory, err := os.MkdirTemp(scratch, ".tmp")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(directory) })
		return directory
	}
	sessionTemp := tempDirIn()
	processTemp := tempDirIn()
	outside := tempDirIn()
	evidence := filepath.Join(sessionTemp, "evidence.txt")
	if err := os.WriteFile(evidence, []byte("session-temp-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("no"), 0o644); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(filepath.Dir(executable), sessionTempDirFile)
	if err := os.WriteFile(marker, []byte(sessionTemp), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(marker) })

	run := func(mode string, path string) core.CommandOutput {
		command := core.NewCommandSpec(executable, []string{"-test.run=^" + t.Name() + "$", "-test.count=1"})
		command.Env = map[string]string{
			child:                mode,
			"MJ_TEST_FETCH_PATH": path,
		}
		for _, key := range []string{"TMPDIR", "TEMP", "TMP"} {
			command.Env[key] = processTemp
		}
		output, err := core.CancellableProcessExecutorWithTimeout(30 * time.Second).Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	allowed := run("allow", evidence)
	if allowed.Status != 0 {
		t.Fatalf("status %d: %s%s", allowed.Status, allowed.Stdout, allowed.Stderr)
	}
	if !bytes.Contains(allowed.Stdout, []byte("session-temp-ok")) {
		t.Fatalf("fetched payload missing: %s", allowed.Stdout)
	}
	refused := run("refuse", secret)
	if refused.Status != 0 {
		t.Fatalf("the refusal is asserted in the child: %s%s", refused.Stdout, refused.Stderr)
	}
}

func TestFileInjectionStreamsLargeStdinWhileDrainingWorkerOutput(t *testing.T) {
	const childRoot = "MJ_TEST_FILE_INPUT_ROOT"
	if root, ok := os.LookupEnv(childRoot); ok {
		// A noisy worker must not deadlock the controller's full stdin.
		if err := writeStdout(bytes.Repeat([]byte{'x'}, 128*1024)); err != nil {
			t.Fatal(err)
		}
		length := uint64(512 * 1024)
		err := runCommand(context.Background(), commandWorker{workerArgs{command: workerCommandWriteFile{
			root:      root,
			path:      filepath.Join("nested", "input.bin"),
			overwrite: false,
			length:    &length,
		}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	root := t.TempDir()
	data := make([]byte, 512*1024)
	for index := range data {
		data[index] = byte(index % 251)
	}
	output := runSelf(t, t.Name(), data, map[string]string{childRoot: root})
	if output.Status != 0 {
		t.Fatalf("status %d: %s", output.Status, output.Stderr)
	}
	if len(output.Stdout) < 128*1024 {
		t.Fatalf("stdout carried %d bytes", len(output.Stdout))
	}
	if written, err := os.ReadFile(filepath.Join(root, "nested", "input.bin")); err != nil || !bytes.Equal(written, data) {
		t.Fatalf("written file differs: %v", err)
	}
	interrupted := t.TempDir()
	output = runSelf(t, t.Name(), make([]byte, 128*1024), map[string]string{childRoot: interrupted})
	if output.Status == 0 {
		t.Fatal("premature EOF must fail")
	}
	if _, err := os.Stat(filepath.Join(interrupted, "nested", "input.bin")); err == nil {
		t.Fatal("an interrupted upload must not publish a partial file")
	}
}

func TestReadLinesCommandLineParsesTheRange(t *testing.T) {
	parsed, err := parseCli([]string{
		"hel", "worker", "read-lines",
		"--path", "/w/notes.txt",
		"--root", "/w",
		"--root", "/reports",
		"--temp",
		"--start-line", "5",
		"--end-line", "9",
		"--byte-offset", "2",
	})
	if err != nil {
		t.Fatal(err)
	}
	worker, ok := parsed.command.(commandWorker)
	if !ok {
		t.Fatalf("parsed %#v", parsed.command)
	}
	command, ok := worker.command.(workerCommandReadLines)
	if !ok {
		t.Fatalf("parsed %#v", worker.command)
	}
	if command.path != "/w/notes.txt" || !command.temp ||
		len(command.roots) != 2 || command.roots[0] != "/w" || command.roots[1] != "/reports" ||
		command.startLine == nil || *command.startLine != 5 ||
		command.endLine == nil || *command.endLine != 9 ||
		command.byteOffset == nil || *command.byteOffset != 2 {
		t.Fatalf("parsed %#v", command)
	}
}

// The real subcommand on a multi-megabyte file writes only the bounded
// slice to standard output, never the file.
func TestReadLinesSubcommandReturnsOnlyTheRequestedSlice(t *testing.T) {
	const (
		childPath  = "MJ_TEST_READ_LINES_PATH"
		childRoot  = "MJ_TEST_READ_LINES_ROOT"
		childStart = "MJ_TEST_READ_LINES_START"
	)
	if path, ok := os.LookupEnv(childPath); ok {
		start, err := strconv.ParseUint(os.Getenv(childStart), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if err := runCommand(context.Background(), commandWorker{workerArgs{command: workerCommandReadLines{
			path: path, roots: []string{os.Getenv(childRoot)}, startLine: &start,
		}}}, nil); err != nil {
			t.Fatal(err)
		}
		return
	}

	directory := t.TempDir()
	var body strings.Builder
	const totalLines = 50_000
	for line := 1; line <= totalLines; line++ {
		fmt.Fprintf(&body, "line %06d %s\n", line, strings.Repeat("x", 60))
	}
	path := filepath.Join(directory, "big.txt")
	if err := os.WriteFile(path, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	output := runSelf(t, t.Name(), nil, map[string]string{
		childPath: path, childRoot: directory, childStart: "40000",
	})
	if output.Status != 0 {
		t.Fatalf("status %d: stdout %s stderr %s", output.Status, output.Stdout, output.Stderr)
	}
	decoder := json.NewDecoder(bytes.NewReader(output.Stdout))
	var result checkpoint.ReadLinesResult
	if err := decoder.Decode(&result); err != nil {
		t.Fatalf("stdout is not one JSON result: %v (%s)", err, output.Stdout)
	}
	if wire := int(decoder.InputOffset()); wire > checkpoint.ReadLinesMaxBytes+2048 {
		t.Fatalf("subcommand wrote %d bytes to stdout, over the cap plus metadata", wire)
	}
	// Each line is 73 bytes, so the byte cap binds before the line cap
	// does, cutting one line part-way.
	var tail strings.Builder
	for line := 40_000; line <= totalLines; line++ {
		fmt.Fprintf(&tail, "line %06d %s\n", line, strings.Repeat("x", 60))
	}
	if result.Content != tail.String()[:checkpoint.ReadLinesMaxBytes] {
		t.Fatalf("content starts %q, want the first %d bytes from line 40000", result.Content[:40], checkpoint.ReadLinesMaxBytes)
	}
	const (
		lineBytes = 73
		fullLines = checkpoint.ReadLinesMaxBytes / lineBytes
		cutInLine = checkpoint.ReadLinesMaxBytes % lineBytes
		cutLine   = 40_000 + fullLines
	)
	if result.TotalLines != totalLines || result.StartLine != 40_000 ||
		result.EndLine != cutLine || !result.Truncated ||
		result.NextStartLine == nil || *result.NextStartLine != cutLine ||
		result.NextByteOffset == nil || *result.NextByteOffset != cutInLine {
		t.Fatalf("result = %+v", result)
	}
}

// The worker's exit joins the blocking work it started before it releases
// the root lock, so no work of a gone worker overlaps its successor.
func TestWorkerRuntimeShutdownJoinsBlockingWork(t *testing.T) {
	defer core.UseShutdownStateForTest(core.NewShutdownState())()
	var finished atomic.Bool
	core.SpawnBlocking(func() struct{} {
		time.Sleep(300 * time.Millisecond)
		finished.Store(true)
		return struct{}{}
	})
	shutdownWorkerRuntime()
	if !finished.Load() {
		t.Fatal("the worker's exit left blocking work running")
	}
}
