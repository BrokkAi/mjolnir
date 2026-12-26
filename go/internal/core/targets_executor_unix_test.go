//go:build unix

// The executor tests that follow a child's descendants by process ID or
// signal them, read /proc, or set a file size limit. They need Unix process
// groups and signals: a POSIX shell on Windows reports its own process IDs,
// which are not Windows ones, and Windows ends a child through its job
// object (subprocess_windows_test.go). The test of a session whose SSH master
// died is here too: Windows does not share connections (sharing is off for
// runtime.GOOS == "windows" in targets_ssh.go), so it has no master to reopen.
// The rest of the executor tests are in targets_executor_test.go and run
// everywhere.

package core

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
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
)

func readPID(t *testing.T, path string) int {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// waitForDescendantExit waits up to two seconds for pid to be gone or a
// zombie, killing it and failing otherwise.
func waitForDescendantExit(t *testing.T, pid int, failure string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if stat, present := testProcStat(t, pid); !present || stat.Zombie() {
			return
		}
		if time.Now().After(deadline) {
			// Do not leave the fixture behind when the regression fails.
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal(failure)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSuccessfulCommandsStopDescendantsThatClosedTheirPipes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	for _, streamed := range []bool{false, true} {
		pidFile := filepath.Join(t.TempDir(), "descendant")
		command := NewCommandSpec("sh", []string{
			"-c",
			"cat >/dev/null; head -c 131072 /dev/zero; sleep 60 </dev/null >/dev/null 2>&1 & echo $! > \"$1\"",
			"owned-descendant", pidFile,
		})
		executor := CancellableProcessExecutorWithTimeout(5 * time.Second)
		var output CommandOutput
		var err error
		if streamed {
			output, err = executor.ExecuteWithStdin(&command, bytes.NewReader(bytes.Repeat([]byte{'x'}, 256*1024)))
		} else {
			output, err = executor.Execute(&command)
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(output.Stdout) != 131072 {
			t.Fatalf("stdout length %d", len(output.Stdout))
		}
		pid := readPID(t, pidFile)
		waitForDescendantExit(t, pid, fmt.Sprintf("successful command left descendant %d running (streamed=%v)", pid, streamed))
	}
}

// B-2 at the executor: a backgrounded descendant that holds the output pipes
// must not hold the completed command past the drain.
// Hard-won: c86b2123: A target command stayed Running until a background descendant closed inherited pipes.
func TestCommandsCompleteAtLeaderExitWhenADescendantHoldsThePipes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	for _, streamed := range []bool{false, true} {
		pidFile := filepath.Join(t.TempDir(), "descendant")
		command := NewCommandSpec("sh", []string{
			"-c", "sleep 300 & echo $! > \"$1\"; echo hi; exit 3", "held-pipes", pidFile,
		})
		executor := CancellableProcessExecutorWithTimeout(30 * time.Second)
		started := time.Now()
		var output CommandOutput
		var err error
		if streamed {
			output, err = executor.ExecuteWithStdin(&command, bytes.NewReader([]byte("input")))
		} else {
			output, err = executor.Execute(&command)
		}
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed >= 5*time.Second {
			t.Fatalf("streamed=%v took %v", streamed, elapsed)
		}
		if output.Status != 3 || string(output.Stdout) != "hi\n" {
			t.Fatalf("status %d stdout %q", output.Status, output.Stdout)
		}
		pid := readPID(t, pidFile)
		waitForDescendantExit(t, pid, fmt.Sprintf("completed command left descendant %d (streamed=%v)", pid, streamed))
	}
}

func TestStreamedDeadlineSurvivesLeaderExitAndInheritedPipes(t *testing.T) {
	command := NewCommandSpec("sh", []string{
		"-c", "head -c 131072 /dev/zero; cat >/dev/null; (trap '' TERM; sleep 60) & exit 0",
	})
	started := time.Now()
	_, err := CancellableProcessExecutorWithTimeout(300*time.Millisecond).
		ExecuteWithStdin(&command, bytes.NewReader(bytes.Repeat([]byte{'x'}, 256*1024)))
	if err == nil || !strings.Contains(err.Error(), "timed out after 0.3 s while") {
		t.Fatalf("%v", err)
	}
	if time.Since(started) >= 5*time.Second {
		t.Fatal("the deadline did not end the command")
	}
}

// Hard-won: #1544: a failed output spool was observed only after the child exited.
func TestFileOutputFailureTerminatesAChildThatKeepsRunning(t *testing.T) {
	const child = "MJ_TEST_FETCH_WRITE_FAILURE"
	if os.Getenv(child) != "" {
		// Restrict only this test subprocess's regular-file writes. Pipe
		// writes are unaffected, so the producer can still fill stdout.
		signalIgnoreSIGXFSZ()
		limit := syscall.Rlimit{Cur: 128 * 1024, Max: 128 * 1024}
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Fatal(err)
		}
		file, err := os.CreateTemp("", "mj-fetch-write-failure")
		if err != nil {
			t.Fatal(err)
		}
		defer os.Remove(file.Name())
		defer file.Close()
		command := NewCommandSpec("sh", []string{"-c", "head -c 1048576 /dev/zero; sleep 600"})
		_, err = NewCancellableProcessExecutor(new(atomic.Bool)).ExecuteToFile(&command, file)
		if !errors.Is(err, syscall.EFBIG) {
			t.Fatalf("%v", err)
		}
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := NewCommandSpec(executable, []string{
		"-test.run", "^TestFileOutputFailureTerminatesAChildThatKeepsRunning$", "-test.v",
	})
	command.Env[child] = "1"
	output, err := CancellableProcessExecutorWithTimeout(10 * time.Second).Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("%s %s", output.Stdout, output.Stderr)
	}
}

// Hard-won: #1671: closing SSH stdin before the mirror finishes cancels it.
func TestKeepStdinOpenAllowsNormalCompletion(t *testing.T) {
	command := NewCommandSpec("sh", []string{"-c", `
                exec 3<&0
                (while IFS= read -r _unused; do :; done; printf early-eof) <&3 &
                watcher=$!
                dd if=/dev/zero bs=1024 count=128 2>/dev/null
                sleep 0.1
                kill "$watcher" || exit 1
                wait "$watcher" 2>/dev/null || :
            `}).WithKeepStdinOpen()
	cancellable := NewCancellableProcessExecutor(new(atomic.Bool)).WithDeadline(5 * time.Second)
	for _, executor := range []CommandExecutor{ProcessExecutor{}, cancellable} {
		output, err := executor.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 0 || len(output.Stdout) != 128*1024 {
			t.Fatalf("status %d, %d bytes of stdout", output.Status, len(output.Stdout))
		}
	}
}

// Hard-won: #1671: killing the local SSH client first orphaned remote Git.
func TestKeepStdinOpenCancelWaitsForEOFCleanup(t *testing.T) {
	cleaned := filepath.Join(t.TempDir(), "cleaned")
	cancelled := new(atomic.Bool)
	command := NewCommandSpec("sh", []string{"-c", `
                sleep 60 &
                worker=$!
                trap 'wait "$worker" 2>/dev/null || :; printf "%s" "$worker" > "$1"; exit 0' TERM
                exec 3<&0
                (cat >/dev/null; kill -s TERM 0) <&3 &
                printf ready
                wait "$worker"
            `, "sh", cleaned}).WithKeepStdinOpen().WithStreamReply(func(bytes []byte) {
		if bytes != nil {
			cancelled.Store(true)
		}
	})
	_, err := NewCancellableProcessExecutor(cancelled).WithDeadline(5 * time.Second).Execute(&command)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("%v", err)
	}
	if !cancelled.Load() {
		t.Fatal("the command never replied")
	}
	pid, err := os.ReadFile(cleaned)
	if err != nil {
		t.Fatal(err)
	}
	if !targetsProcessGone(t, string(pid)) {
		t.Fatalf("process %s survived", pid)
	}
}

// targetsProcessGone reports whether no process has the id pid: signal zero
// checks existence without sending a signal.
// An input that waits for the command's reply ends when cancellation
// starts, so the command gets EOF on stdin and can stop by itself within the
// grace instead of being killed with its input still open.
func TestCancellationEndsAnInputWaitingForAReply(t *testing.T) {
	stopped := filepath.Join(t.TempDir(), "stopped")
	cancelled := new(atomic.Bool)
	input := &replyWaitingInput{}
	input.changed.L = &input.mu
	// The first reply cancels the command.
	observe := func(chunk []byte) {
		if chunk != nil {
			cancelled.Store(true)
		}
		input.observe(chunk)
	}
	command := NewCommandSpec("sh", []string{"-c", `printf ready; cat >/dev/null; printf eof > "$1"`, "sh", stopped}).
		WithKeepStdinOpen().WithStreamReply(observe)
	started := time.Now()
	_, err := NewCancellableProcessExecutor(cancelled).WithDeadline(20*time.Second).ExecuteWithStdin(&command, input)
	if !errors.Is(err, ErrOperationCancelled) {
		t.Fatalf("%v", err)
	}
	if elapsed := time.Since(started); elapsed >= targetsRemoteCancelGrace {
		t.Fatalf("the command was stopped only after the grace (%s)", elapsed)
	}
	if contents, err := os.ReadFile(stopped); err != nil || string(contents) != "eof" {
		t.Fatalf("the command never saw EOF on stdin: %q %v", contents, err)
	}
}

// replyWaitingInput is input that waits for its command's reply stream to
// end, as an input that answers the command's requests does.
type replyWaitingInput struct {
	mu      sync.Mutex
	changed sync.Cond
	ended   bool
}

func (i *replyWaitingInput) observe(chunk []byte) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if chunk == nil {
		i.ended = true
		i.changed.Broadcast()
	}
}

func (i *replyWaitingInput) Read([]byte) (int, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for !i.ended {
		i.changed.Wait()
	}
	return 0, io.EOF
}

func targetsProcessGone(t *testing.T, pid string) bool {
	t.Helper()
	id, err := strconv.Atoi(pid)
	if err != nil {
		t.Fatal(err)
	}
	return errors.Is(syscall.Kill(id, 0), syscall.ESRCH)
}

func TestKeepStdinOpenCancelReapsAChildThatIgnoresEOF(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	cancelled := new(atomic.Bool)
	command := NewCommandSpec("sh", []string{"-c", `printf '%s' "$$" > "$1"; printf ready; exec sleep 60`, "sh", pidFile}).
		WithKeepStdinOpen().
		WithStreamReply(func(bytes []byte) {
			if bytes != nil {
				cancelled.Store(true)
			}
		})
	started := time.Now()
	_, err := NewCancellableProcessExecutor(cancelled).WithDeadline(5 * time.Second).Execute(&command)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("%v", err)
	}
	if !cancelled.Load() {
		t.Fatal("the command never replied")
	}
	if elapsed := time.Since(started); elapsed < targetsRemoteCancelGrace {
		t.Fatalf("cancelled after %v, before the %v grace", elapsed, targetsRemoteCancelGrace)
	}
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	if !targetsProcessGone(t, string(pid)) {
		t.Fatalf("process %s survived", pid)
	}
}

// signalIgnoreSIGXFSZ keeps the test process alive when a write passes
// RLIMIT_FSIZE, so the write fails with EFBIG instead.
func signalIgnoreSIGXFSZ() {
	signal.Ignore(syscall.SIGXFSZ)
}

// masterKilledOnce is an executor that models `ssh` masters and the
// sessions on them. The first session finds its master dead (it was killed
// after the ledger last checked it), which `ssh` reports the way a session
// guarded with `ProxyCommand=false` does.
type masterKilledOnce struct {
	CommandExecutorDefaults
	mu       sync.Mutex
	running  map[string]bool
	openers  int
	sessions [][]string
}

func (e *masterKilledOnce) PauseDeadline() *DeadlinePause { return DeadlinePauseNone() }

func (e *masterKilledOnce) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *masterKilledOnce) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return e.Execute(command)
}

func (e *masterKilledOnce) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *masterKilledOnce) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return e.Execute(command)
}

func (e *masterKilledOnce) ExecuteCleanupWithTimeout(command *CommandSpec, _ time.Duration) (CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *masterKilledOnce) Execute(command *CommandSpec) (CommandOutput, error) {
	reply := func(status int, stderr string) CommandOutput {
		return CommandOutput{Status: status, Stdout: []byte{}, Stderr: []byte(stderr)}
	}
	if command.SSHSession != nil {
		// A session. The first one arrives just after its master died.
		return withSSHRefusalRetry(command, e, nil, func(spawned *CommandSpec, _ *StartGate) (CommandOutput, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.sessions = append(e.sessions, append([]string{}, spawned.Args...))
			if len(e.sessions) == 1 {
				e.running = map[string]bool{}
				return reply(255, "Connection closed by UNKNOWN port 65535"), nil
			}
			return reply(0, ""), nil
		})
	}
	// The first session on a master the ledger just opened.
	if slices.Contains(command.Args, "ProxyCommand=false") {
		return reply(0, ""), nil
	}
	socket := ""
	for _, arg := range command.Args {
		if path, ok := strings.CutPrefix(arg, "ControlPath="); ok {
			socket = path
			break
		}
	}
	if socket == "" {
		panic("a master command names its socket")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := 0; i+1 < len(command.Args); i++ {
		if command.Args[i] == "-O" && command.Args[i+1] == "check" {
			if e.running[socket] {
				return reply(0, ""), nil
			}
			return reply(255, ""), nil
		}
	}
	if !slices.Contains(command.Args, "ControlMaster=yes") {
		panic(fmt.Sprintf("an opener: %v", command.Args))
	}
	e.openers++
	if e.running == nil {
		e.running = map[string]bool{}
	}
	e.running[socket] = true
	return reply(0, ""), nil
}

func TestASessionWhoseMasterDiedIsRetriedOnAReopenedMaster(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	// A Unix socket path is short: /tmp keeps it so.
	socketDir, err := os.MkdirTemp("/tmp", "mj-sockets")
	if err != nil {
		t.Fatalf("short socket directory: %v", err)
	}
	defer os.RemoveAll(socketDir)
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDirectory, Directory: socketDir})
	ssh := SshTarget{Destination: "master-killed-once-host"}
	executor := &masterKilledOnce{}
	command := SSHCommand(SshTrafficClassControl, &ssh, []string{"true"})
	output, err := executor.Execute(&command)
	SetSSHConnectionSharingForTest(nil)

	if err != nil {
		t.Fatalf("the retry succeeds: %v", err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d", output.Status)
	}
	if len(executor.sessions) != 2 {
		t.Fatalf("sessions %v", executor.sessions)
	}
	if executor.openers != 2 {
		t.Fatalf("the retry reopens the master instead of trusting the earlier check: %d openers", executor.openers)
	}
	for _, args := range executor.sessions {
		if len(args) < 6 || args[5] != "ProxyCommand=false" {
			t.Fatalf("%v", args)
		}
	}
}

// stdinFailingAfterLeaderReaped fails once the command's leader has been
// reaped, so the supervisor already holds its exit status while a
// descendant still reads stdin.
type stdinFailingAfterLeaderReaped struct {
	failAfterReader
	leaderPID string
	reaped    bool
}

func (r *stdinFailingAfterLeaderReaped) Read(p []byte) (int, error) {
	if r.remaining > 0 {
		return r.failAfterReader.Read(p)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		// A zombie still answers signal 0; only a reaped leader is gone.
		if text, err := os.ReadFile(r.leaderPID); err == nil {
			if pid, err := strconv.Atoi(string(text)); err == nil && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				r.reaped = true
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	return 0, errors.New("simulated upstream disconnect")
}

// Hard-won: #2106: a reaped leader released stdin before its descendants were killed.
func TestStreamedStdinReadErrorKillsLocalDescendantBeforeEOF(t *testing.T) {
	dir := t.TempDir()
	leaderPID := filepath.Join(dir, "leader.pid")
	published := filepath.Join(dir, "published")
	// The descendant publishes the leader's PID atomically, then reads the
	// shared stdin; the leader exits once the PID is published. Only a cat that
	// read the end of its input succeeds: one that was killed can end before the
	// shell around it does.
	script := `exec 3<&0; (printf %s "$$" > "$1.tmp" && mv "$1.tmp" "$1"; cat <&3 >/dev/null && printf done > "$2") & while [ ! -f "$1" ]; do :; done`
	command := NewCommandSpec("sh", []string{"-c", script, "test", leaderPID, published})
	executor := NewCancellableProcessExecutor(new(atomic.Bool))
	input := &stdinFailingAfterLeaderReaped{failAfterReader: failAfterReader{remaining: 128 * 1024}, leaderPID: leaderPID}
	_, err := executor.ExecuteWithStdin(&command, input)
	if err == nil {
		t.Fatal("expected stdin read error")
	}
	if !input.reaped {
		t.Fatal("the leader was not reaped before the input failed")
	}
	if _, err := os.Stat(published); err == nil {
		t.Fatal("descendant acted on EOF before its process group was killed")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// Cancelling a local Git command while it holds a lock must not leave the lock
// behind, or the next command that needs it fails (#2509). `git worktree add`
// holds the index lock in a child of its own.
func TestCancellingAGitCommandLeavesNoLock(t *testing.T) {
	// The host's configuration could name another hooks directory.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, test := range []struct {
		name, lock string
		args       []string
	}{
		{"ref", ".git/refs/heads/topic.lock", []string{"update-ref", "refs/heads/topic", "HEAD"}},
		{"index", ".git/index.lock", []string{"add", "slow"}},
		{"index of a new worktree", ".git/worktrees/linked/index.lock", []string{"worktree", "add", "--detach", "../linked", "HEAD"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			repository, held := filepath.Join(root, "repository"), filepath.Join(root, "held")
			git := func(args ...string) CommandSpec {
				return NewCommandSpec("git", append([]string{"-C", repository, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...))
			}
			run := func(command CommandSpec) {
				t.Helper()
				if output, err := (ProcessExecutor{}).Execute(&command); err != nil || output.Status != 0 {
					t.Fatalf("%v: status %d, %v: %s", command.Args, output.Status, err, output.Stderr)
				}
			}
			run(NewCommandSpec("git", []string{"init", "--quiet", repository}))
			for name, content := range map[string]string{".gitattributes": "slow filter=slow\n", "slow": "content\n"} {
				if err := os.WriteFile(filepath.Join(repository, name), []byte(content), 0o666); err != nil {
					t.Fatal(err)
				}
			}
			run(git("add", "--all"))
			run(git("commit", "--quiet", "--message=first"))
			// Git runs the hook while it holds the locks of the refs it updates,
			// and a filter while it holds the index lock.
			wait := fmt.Sprintf(": > '%s'; exec sleep 60", held)
			run(git("config", "filter.slow.clean", wait))
			run(git("config", "filter.slow.smudge", wait))
			if test.name == "ref" {
				hook := filepath.Join(repository, ".git/hooks/reference-transaction")
				if err := os.MkdirAll(filepath.Dir(hook), 0o777); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(hook, []byte("#!/bin/sh\n[ \"$1\" = prepared ] || exit 0\n"+wait+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(repository, "slow"), []byte("changed\n"), 0o666); err != nil {
				t.Fatal(err)
			}
			cancelled := new(atomic.Bool)
			result := make(chan error, 1)
			go func() {
				command := git(test.args...)
				_, err := NewCancellableProcessExecutor(cancelled).Execute(&command)
				result <- err
			}()
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if _, err := os.Stat(held); err == nil {
					break
				}
				if len(result) != 0 || time.Now().After(deadline) {
					cancelled.Store(true)
					t.Fatalf("Git never took the lock: %v", <-result)
				}
			}
			lock := filepath.Join(repository, test.lock)
			if _, err := os.Stat(lock); err != nil {
				t.Fatalf("Git does not hold the lock: %v", err)
			}
			cancelled.Store(true)
			if err := <-result; !errors.Is(err, ErrOperationCancelled) {
				t.Fatalf("error = %v, want the cancellation", err)
			}
			if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the cancelled command left its lock: %v", err)
			}
		})
	}
}

// A cancelled command can clean up even when that writes more than the pipes
// hold, does not see its input end while it does, and still ends when it does
// not stop by itself (#2509).
func TestCancelledCommandHasTimeToCleanUp(t *testing.T) {
	const cleansUp = `trap 'head -c 262144 /dev/zero; head -c 262144 /dev/zero >&2; : > "$2"; exit' TERM; echo $$ > "$1"; while :; do sleep 0.05; done`
	// The shell ends at once, and the command it runs takes longer.
	const descendantCleansUp = `sh -c 'trap "sleep 0.2; : > \"$2\"; exit" TERM; echo $$ > "$1"; while :; do sleep 0.05; done' child "$1" "$2"; echo next`
	const waitsForInput = `trap 'cat <&3 >/dev/null; : > "$2"; exit' TERM; exec 3<&0; echo $$ > "$1"; while :; do sleep 0.05; done`
	execute := func(executor CancellableProcessExecutor, command *CommandSpec) error {
		_, err := executor.Execute(command)
		return err
	}
	stream := func(executor CancellableProcessExecutor, command *CommandSpec) error {
		reader, writer := io.Pipe()
		_, err := executor.ExecuteWithAbortableStdin(command, reader, func() { _ = writer.Close() })
		return err
	}
	for _, test := range []struct {
		name, script string
		run          func(CancellableProcessExecutor, *CommandSpec) error
		cleansUp     bool
	}{
		{"captured", cleansUp, execute, true},
		{"streamed", cleansUp, stream, true},
		{"captured descendant", descendantCleansUp, execute, true},
		{"streamed descendant", descendantCleansUp, stream, true},
		{"its input stays open", waitsForInput, stream, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			temp := t.TempDir()
			pidFile, cleaned := filepath.Join(temp, "pid"), filepath.Join(temp, "cleaned")
			command := NewCommandSpec("sh", []string{"-c", test.script, "fixture", pidFile, cleaned})
			cancelled := new(atomic.Bool)
			result := make(chan error, 1)
			go func() { result <- test.run(NewCancellableProcessExecutor(cancelled), &command) }()
			pid := subprocessReadPID(t, pidFile)
			cancelled.Store(true)
			select {
			case err := <-result:
				if !errors.Is(err, ErrOperationCancelled) {
					t.Fatalf("the command was not cancelled: %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the cancelled command did not return")
			}
			subprocessWaitGone(t, pid)
			if _, err := os.Stat(cleaned); (err == nil) != test.cleansUp {
				t.Fatalf("cleaned up: %v", err)
			}
		})
	}
}
