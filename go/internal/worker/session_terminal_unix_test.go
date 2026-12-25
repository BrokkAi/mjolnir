// Tests of a session's POSIX terminal. Linux and macOS only: they count the
// foreground job through the terminal's process group and expect the
// terminal's jobs to end with it. A Windows worker's terminal is PowerShell
// on a ConPTY (session_terminal_windows_test.go), which reports no
// foreground job and leaves the shell's jobs to the worker's job object
// until the worker exits (#1797).

//go:build linux || darwin

package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// terminalReader reads one viewer's copy of a session terminal's output.
type terminalReader struct {
	t         *testing.T
	terminals *SessionTerminals
	id        string
	next      uint64
	text      string
	resets    int
	exit      *uint32
}

func (r *terminalReader) serve(request core.RelayRequestSessionTerminal) core.RelayResponsePayloadSessionTerminal {
	r.t.Helper()
	request.TerminalID = r.id
	answer, err := r.terminals.Serve(context.Background(), request)
	if err != nil {
		r.t.Fatalf("%s: %v", request.Operation, err)
	}
	return answer
}

func (r *terminalReader) typeIn(text string) {
	r.t.Helper()
	r.serve(core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalWrite, Data: base64.StdEncoding.EncodeToString([]byte(text))})
}

// until reads on until done says the text read so far is enough, or the
// shell exits.
func (r *terminalReader) until(what string, done func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !done() && r.exit == nil {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s; read %d bytes ending %q", what, len(r.text), tail(r.text))
		}
		answer := r.serve(core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalRead, After: r.next})
		data, err := base64.StdEncoding.DecodeString(answer.Data)
		if err != nil {
			r.t.Fatal(err)
		}
		if answer.Reset {
			r.resets++
			r.text = ""
		} else if answer.Offset != r.next {
			r.t.Fatalf("read after %d answered offset %d without a reset", r.next, answer.Offset)
		}
		r.text += string(data)
		r.next = answer.Offset + uint64(len(data))
		if answer.Exited {
			code := answer.ExitCode
			r.exit = &code
		}
	}
}

func tail(text string) string {
	if len(text) > 200 {
		return text[len(text)-200:]
	}
	return text
}

// The session terminal with a real shell on a real pseudo-terminal: it
// starts in the session's directory even when the name needs quoting; a
// command in its foreground counts as running work and its prompt does not; a
// second viewer is given the same shell and replays what the first saw; a
// viewer that fell behind more output than is kept is told so instead of
// being handed a gap; and the shell's own exit status arrives with the last
// of its output and returns the admission that kept the worker from being
// upgraded under it.
func TestSessionTerminalIsOneShellWhoseOutputAViewerCanRejoin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	// As the worker does before it serves. A process that a script starts with
	// `&` begins with SIGINT ignored, and so would every command below it;
	// catching the signal gives the shell its default action back (#2227).
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	directory := filepath.Join(home, "it's a dir")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	var admitted, released atomic.Int32
	terminals := NewSessionTerminals(directory, func(op core.RelaySessionTerminalOperation) (func(), error) {
		if op == core.RelaySessionTerminalWrite {
			return func() {}, nil
		}

		admitted.Add(1)
		return func() { released.Add(1) }, nil
	})
	defer terminals.Close()

	ensure := func() string {
		t.Helper()
		answer, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalEnsure, Cols: 100, Rows: 30})
		if err != nil {
			t.Fatal(err)
		}
		return answer.TerminalID
	}
	first := &terminalReader{t: t, terminals: terminals, id: ensure()}
	first.typeIn("echo \"at=$PWD term=$TERM size=$(stty size)\"\n")
	want := "at=" + directory + " term=" + SessionTerminalType + " size=30 100"
	first.until("the shell's first answer", func() bool { return strings.Contains(first.text, want) })

	// A shell waiting at its prompt is not work a suspend would cut short;
	// a command in its foreground is, until it is interrupted.
	jobs := func(want int) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for terminals.ForegroundJobs() != want {
			if time.Now().After(deadline) {
				t.Fatalf("foreground jobs = %d, want %d", terminals.ForegroundJobs(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	jobs(0)
	// The shell makes a job the foreground group before the job's process has
	// dropped the shell's own SIGINT handler, and a Ctrl-C in between is lost
	// (#2227). The job's own line says that it is past that. The typed line
	// echoes `job=$$`; only the job's line has digits.
	first.typeIn("sh -c 'echo job=$$; exec sleep 600'\n")
	printed := regexp.MustCompile(`job=\d+\r?\n`)
	first.until("the job's own line", func() bool { return printed.MatchString(first.text) })
	jobs(1)
	first.typeIn("\x03")
	jobs(0)

	// A second viewer: the same shell, and what it printed before.
	second := &terminalReader{t: t, terminals: terminals, id: ensure()}
	if second.id != first.id || admitted.Load() != 1 || terminals.Live() != 1 {
		t.Fatalf("a second viewer got shell %s beside %s (%d admitted, %d live)", second.id, first.id, admitted.Load(), terminals.Live())
	}
	second.until("the replay", func() bool { return strings.Contains(second.text, want) })
	// Reading from the start of a shell that has dropped nothing is a plain
	// read, not a reset.
	if second.resets != 0 {
		t.Fatalf("the replay reset %d times", second.resets)
	}

	// More output than is kept, while the second viewer reads nothing: more
	// than a pipe buffer many times over, and the shell is never held up.
	first.serve(core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalResize, Cols: 120, Rows: 40})
	first.typeIn("head -c 1500000 /dev/zero | tr '\\0' x; echo; echo \"done size=$(stty size)\"\n")
	first.until("the flood", func() bool { return strings.Contains(first.text, "done size=40 120") })
	before := second.resets
	second.until("the flood, rejoined", func() bool { return strings.Contains(second.text, "done size=40 120") })
	if second.resets != before+1 {
		t.Fatalf("a viewer behind the kept output was reset %d times, want once", second.resets-before)
	}
	if len(second.text) > sessionTerminalScrollbackBytes+sessionTerminalSlackBytes {
		t.Fatalf("the rejoining viewer was sent %d bytes, more than is kept", len(second.text))
	}

	first.typeIn("exit 7\n")
	first.until("the exit", func() bool { return false })
	if first.exit == nil || *first.exit != 7 {
		t.Fatalf("exit = %v, want the shell's own 7", first.exit)
	}
	deadline := time.Now().Add(30 * time.Second)
	for released.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if released.Load() != 1 || terminals.Live() != 0 {
		t.Fatalf("after the exit: %d admissions returned, %d live", released.Load(), terminals.Live())
	}
	// The next viewer starts a new shell; the old one is gone.
	if next := ensure(); next == first.id || admitted.Load() != 2 {
		t.Fatalf("after the exit, ensure answered %s (first %s), %d admitted", next, first.id, admitted.Load())
	}
}

// A stalled first open must not start a second shell when the viewer retries:
// ensure serializes the live-shell lookup and creation, so a concurrent retry
// receives the shell the first caller started.
func TestConcurrentSessionTerminalEnsuresShareTheSerializedLiveShell(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	var ensures atomic.Int32
	var admitted atomic.Int32
	holding := make(chan struct{})
	release := make(chan struct{})
	terminals := NewSessionTerminals(home, func(op core.RelaySessionTerminalOperation) (func(), error) {
		if op == core.RelaySessionTerminalEnsure {
			admitted.Add(1)
			if ensures.Add(1) == 1 {
				close(holding)
				<-release
			}
		}
		return func() {}, nil
	})
	defer terminals.Close()
	type answer struct {
		id  string
		err error
	}
	results := make(chan answer, 2)
	ensure := func() {
		got, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{
			Operation: core.RelaySessionTerminalEnsure, Cols: 80, Rows: 24,
		})
		results <- answer{got.TerminalID, err}
	}
	go ensure()
	<-holding
	// This caller waits on the first ensure, as a retried first open does
	// when its first request stalled before returning the terminal id.
	go ensure()
	select {
	case result := <-results:
		t.Fatalf("an ensure finished while the first held the startup lock: %+v", result)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	first := <-results
	second := <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("ensure errors: %v, %v", first.err, second.err)
	}
	if first.id == "" || first.id != second.id {
		t.Fatalf("concurrent ensures returned %q and %q, want the same shell", first.id, second.id)
	}
	if admitted.Load() != 1 || ensures.Load() < 1 || terminals.Live() != 1 {
		t.Fatalf("admitted %d, ensures %d, live %d; want one shell", admitted.Load(), ensures.Load(), terminals.Live())
	}
}

// A retried terminal write carries the viewer attachment and sequence it was
// first sent with. The worker applies it once, even when two daemon
// connections retry it at the same time, and keeps independent sequences for
// different viewer documents.
func TestSessionTerminalInputIdentityDeduplicatesRetriedWrites(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	var refuseWrite atomic.Bool
	terminals := NewSessionTerminals(home, func(operation core.RelaySessionTerminalOperation) (func(), error) {
		if operation == core.RelaySessionTerminalWrite && refuseWrite.Swap(false) {
			return nil, errors.New("the session is busy")
		}
		return func() {}, nil
	})
	defer terminals.Close()
	answer, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{
		Operation: core.RelaySessionTerminalEnsure, Cols: 100, Rows: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	write := func(attachment string, sequence uint64, text string) {
		t.Helper()
		if _, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{
			Operation: core.RelaySessionTerminalWrite, TerminalID: answer.TerminalID,
			Data:            base64.StdEncoding.EncodeToString([]byte(text)),
			InputAttachment: attachment, InputSequence: sequence,
		}); err != nil {
			t.Fatalf("write %s/%d: %v", attachment, sequence, err)
		}
	}
	reader := &terminalReader{t: t, terminals: terminals, id: answer.TerminalID}
	write("viewer-a", 1, "expr 60000 + 1234\n")
	reader.until("the first write", func() bool { return strings.Contains(reader.text, "61234") })
	terminal, err := terminals.find(answer.TerminalID)
	if err != nil {
		t.Fatal(err)
	}
	// An old sequence with different bytes is ignored, even when two
	// connections race to replay the same write.
	log := filepath.Join(home, "dedup.log")
	duplicate := "printf 'R\\n' >> " + log + "\n"
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{
				Operation: core.RelaySessionTerminalWrite, TerminalID: answer.TerminalID,
				Data:            base64.StdEncoding.EncodeToString([]byte(duplicate)),
				InputAttachment: "viewer-a", InputSequence: 1,
			})
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	// The next sequence runs; if any duplicate above had been written, the
	// touch marker would exist before this command finishes.
	write("viewer-a", 2, "echo second-marker\n")
	reader.until("the second write", func() bool { return strings.Contains(reader.text, "second-marker") })
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("a duplicate write reached the shell: %v", err)
	}
	if terminal.appliedInputs["viewer-a"] != 2 {
		t.Fatalf("applied input sequence = %d, want 2", terminal.appliedInputs["viewer-a"])
	}
	// A different viewer document starts its own sequence at one.
	write("viewer-b", 1, "echo third-marker\n")
	reader.until("the new attachment", func() bool { return strings.Contains(reader.text, "third-marker") })
	if terminal.appliedInputs["viewer-b"] != 1 {
		t.Fatalf("second attachment sequence = %d, want 1", terminal.appliedInputs["viewer-b"])
	}
	// An admission refusal before the write is not remembered: retrying the
	// same sequence later delivers the bytes once.
	refuseWrite.Store(true)
	if _, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{
		Operation: core.RelaySessionTerminalWrite, TerminalID: answer.TerminalID,
		Data:            base64.StdEncoding.EncodeToString([]byte("echo fourth-marker\n")),
		InputAttachment: "viewer-c", InputSequence: 1,
	}); err == nil {
		t.Fatal("the busy admission did not refuse the write")
	}
	if terminal.appliedInputs["viewer-c"] != 0 {
		t.Fatalf("a refused write was recorded: %d", terminal.appliedInputs["viewer-c"])
	}
	write("viewer-c", 1, "echo fourth-marker\n")
	reader.until("the retried write", func() bool { return strings.Contains(reader.text, "fourth-marker") })
	if terminal.appliedInputs["viewer-c"] != 1 {
		t.Fatalf("retried attachment sequence = %d, want 1", terminal.appliedInputs["viewer-c"])
	}
}

// startJobThatIgnoresHangup runs a job that ignores the hangup, with a shell
// that waits on it, and answers the job's process id.
func startJobThatIgnoresHangup(t *testing.T, terminals *SessionTerminals, id string) int {
	t.Helper()
	reader := &terminalReader{t: t, terminals: terminals, id: id}
	reader.typeIn("sh -c 'trap \"\" HUP; echo job=$$; sleep 600'\n")
	// The typed line echoes `job=$$`; only the job's own line has digits.
	printed := regexp.MustCompile(`job=(\d+)\r?\n`)
	reader.until("the job's pid", func() bool { return printed.MatchString(reader.text) })
	job, err := strconv.Atoi(printed.FindStringSubmatch(reader.text)[1])
	if err != nil {
		t.Fatal(err)
	}
	return job
}

// awaitJobGone waits for a job that was killed before its terminal finished.
// Whoever adopted it reaps it a moment later, and until then its process id
// still answers signal 0, which only asks whether the process exists.
func awaitJobGone(t *testing.T, job int) {
	t.Helper()
	gone := time.Now().Add(30 * time.Second)
	for syscall.Kill(job, 0) == nil {
		if time.Now().After(gone) {
			// The job leads its own process group; leave nothing running.
			_ = syscall.Kill(-job, syscall.SIGKILL)
			t.Fatalf("job %d outlived its terminal", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Ending the terminal ends a shell that is in the middle of something, and
// what it left running, and waits for both: nothing of a session's terminal
// outlives its worker.
func TestClosingSessionTerminalsEndsTheShellAndItsJobs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	var released atomic.Int32
	terminals := NewSessionTerminals(home, func(op core.RelaySessionTerminalOperation) (func(), error) {
		if op == core.RelaySessionTerminalWrite {
			return func() {}, nil
		}
		return func() { released.Add(1) }, nil
	})
	answer, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalEnsure, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	job := startJobThatIgnoresHangup(t, terminals, answer.TerminalID)
	closed := make(chan struct{})
	go func() {
		terminals.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(60 * time.Second):
		t.Fatal("closing the terminals did not finish")
	}
	if released.Load() != 1 {
		t.Fatalf("%d admissions returned, want 1", released.Load())
	}
	awaitJobGone(t, job)
	if _, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalEnsure, Cols: 80, Rows: 24}); err == nil {
		t.Fatal("a shell started after the terminals were closed")
	}
}

// The hangup can end the shell before the terminal's supervisor is told that
// the terminal is ending. The jobs that stay are killed all the same (#2265).
func TestEndingSessionTerminalKillsItsJobsWhenTheShellExitsFirst(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	// Under nohup the shell would ignore the hangup too; catching the signal
	// gives the shell its default action back.
	hangups := make(chan os.Signal, 1)
	signal.Notify(hangups, syscall.SIGHUP)
	defer signal.Stop(hangups)
	terminals := NewSessionTerminals(home, func(core.RelaySessionTerminalOperation) (func(), error) {
		return func() {}, nil
	})
	defer terminals.Close()
	answer, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalEnsure, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	job := startJobThatIgnoresHangup(t, terminals, answer.TerminalID)
	terminal, err := terminals.find(answer.TerminalID)
	if err != nil {
		t.Fatal(err)
	}
	// What end does, stopped just before it announces the end: the
	// supervisor has only the shell's exit to go by.
	terminal.mu.Lock()
	terminal.killRest = sessionTerminalHangUp(terminal.process)
	terminal.mu.Unlock()
	finished := make(chan struct{})
	go func() {
		terminals.lifetimes.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(60 * time.Second):
		t.Fatal("the terminal did not finish after its shell exited")
	}
	awaitJobGone(t, job)
}

// sessionTerminalWritesHeld is how many terminal writes hold an admission on
// the relay writer.
func sessionTerminalWritesHeld(cell *RelayCell) int {
	return RelayReadValue(cell, func(owner *DurableRelay) int { return owner.sessionTerminalWrites })
}

// relayWriterErrors installs a logger for the rest of the test and answers
// what it has recorded at ERROR about the relay writer having closed, read
// once the test's goroutines are done.
func relayWriterErrors(t *testing.T) func() string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "worker.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	t.Cleanup(testSupportUseSlog(slog.New(slog.NewTextHandler(file, &slog.HandlerOptions{Level: slog.LevelError}))))
	return func() string {
		logged, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var closed []string
		for line := range strings.Lines(string(logged)) {
			if strings.Contains(line, "relay writer closed") {
				closed = append(closed, line)
			}
		}
		return strings.Join(closed, "")
	}
}

// closeSessionTerminals closes the terminals and answers whether Close
// returned. One that does not return fails the test and is left behind:
// nothing wakes a write blocked on a terminal that nobody reads.
func closeSessionTerminals(t *testing.T, terminals *SessionTerminals) bool {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		terminals.Close()
	}()
	select {
	case <-closed:
		return true
	case <-time.After(60 * time.Second):
		t.Error("the terminals did not close")
		return false
	}
}

// A write blocked on a terminal that a job which outlived its shell holds
// open without reading never ends, whatever is done to the controlling side:
// the descriptor blocks, so closing it does not wake the write. Neither the
// worker stopping nor a viewer closing the terminal waits for that write, and
// its admission ends with its shell: a write that never ends neither keeps
// the session busy nor returns its admission to a relay writer that has
// closed (#2663).
func TestAWriteThatNeverEndsReturnsItsAdmissionWithItsShell(t *testing.T) {
	for _, end := range []struct {
		name string
		end  func(t *testing.T, terminals *SessionTerminals, id string, closeTerminals func() bool)
	}{
		{"the worker stops", func(t *testing.T, _ *SessionTerminals, _ string, closeTerminals func() bool) {
			if !closeTerminals() {
				t.FailNow()
			}
		}},
		{"the viewer closes the terminal", func(t *testing.T, terminals *SessionTerminals, id string, _ func() bool) {
			reaped := make(chan error, 1)
			go func() {
				if _, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalClose, TerminalID: id}); err != nil {
					reaped <- err
					return
				}
				terminals.lifetimes.Wait()
				reaped <- nil
			}()
			if err := acpTestsReceive(t, reaped, 60*time.Second, "the shell to be reaped beside a write that never ends"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("SHELL", "/bin/sh")
			t.Setenv("ENV", "")
			errorsLogged := relayWriterErrors(t)
			cell := NewRelayCell(readySuspendRelay(t, t.TempDir()))
			defer cell.Close()
			cell.hostSessionTerminals(home)
			terminals := cell.terminals
			// One Close and one bounded wait on every path.
			closeTerminals := sync.OnceValue(func() bool { return closeSessionTerminals(t, terminals) })
			defer closeTerminals()
			id := blockSessionTerminalWrite(t, cell, terminals)
			end.end(t, terminals, id, closeTerminals)
			if held := sessionTerminalWritesHeld(cell); held != 0 {
				t.Errorf("%d writes hold an admission after their shell was reaped", held)
			}
			if !closeTerminals() {
				return
			}
			cell.Close()
			if logged := errorsLogged(); logged != "" {
				t.Errorf("closing the relay writer after the terminals logged:\n%s", logged)
			}
		})
	}
}

// blockSessionTerminalWrite starts a shell, leaves a job behind it that holds
// its terminal without reading, and blocks a write on that terminal. It
// answers the terminal's id once the write holds its admission.
func blockSessionTerminalWrite(t *testing.T, cell *RelayCell, terminals *SessionTerminals) string {
	t.Helper()
	answer, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalEnsure, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	reader := &terminalReader{t: t, terminals: terminals, id: answer.TerminalID}
	// Under job control the holder runs in a process group of its own, and
	// the subshell that started it has exited before the terminal ends, so
	// nothing says the holder belongs to the terminal: it is a job that
	// outlived its shell. It ignores the hangup and never reads.
	reader.typeIn("set -m; ( sh -c 'trap \"\" HUP; echo holder=$$; exec sleep 600' & )\n")
	printed := regexp.MustCompile(`holder=(\d+)\r?\n`)
	reader.until("the holder's pid", func() bool { return printed.MatchString(reader.text) })
	match := printed.FindStringSubmatch(reader.text)
	if match == nil {
		t.Fatalf("the shell exited before the holder started; read %q", tail(reader.text))
	}
	holder, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(holder, syscall.SIGKILL) })
	// The shell waits on a command that does not read either, so the input
	// fills the terminal's queue and the write blocks. It stays blocked when
	// the shell has gone: far more is written than the queue holds.
	reader.typeIn("sleep 600\n")
	written := make(chan error, 1)
	go func() {
		_, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{
			Operation:  core.RelaySessionTerminalWrite,
			TerminalID: answer.TerminalID,
			Data:       base64.StdEncoding.EncodeToString([]byte(strings.Repeat(":\n", 512*1024))),
		})
		written <- err
	}()
	for deadline := time.Now().Add(30 * time.Second); sessionTerminalWritesHeld(cell) != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the write was never admitted")
		}
	}
	select {
	case err := <-written:
		t.Fatalf("the write into a terminal nobody reads ended: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	return answer.TerminalID
}

// A write whose admission is in progress when Close begins is settled before
// Close returns: it is refused, and its admission is returned while the relay
// writer is open, so no write asks a closed relay writer for one (#2663).
func TestClosingSessionTerminalsSettlesAWriteThatAwaitsItsAdmission(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	errorsLogged := relayWriterErrors(t)
	cell := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer cell.Close()
	admit := sessionTerminalAdmission(cell)
	var terminals *SessionTerminals
	closed := make(chan struct{})
	terminals = NewSessionTerminals(home, func(op core.RelaySessionTerminalOperation) (func(), error) {
		if op == core.RelaySessionTerminalWrite {
			closeSessionTerminalsDuringAStart(t, terminals, closed)
		}
		return admit(op)
	})
	defer closeSessionTerminals(t, terminals)
	answer, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalEnsure, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	_, err = terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{
		Operation:  core.RelaySessionTerminalWrite,
		TerminalID: answer.TerminalID,
		Data:       base64.StdEncoding.EncodeToString([]byte("echo late\n")),
	})
	if err == nil || err.Error() != "the session's worker is stopping" {
		t.Errorf("the write that Close overtook answered %v", err)
	}
	acpTestsReceive(t, closed, 60*time.Second, "the terminals to close")
	if held := sessionTerminalWritesHeld(cell); held != 0 {
		t.Errorf("%d writes hold an admission after the terminals closed", held)
	}
	cell.Close()
	if logged := errorsLogged(); logged != "" {
		t.Errorf("closing the relay writer after the terminals logged:\n%s", logged)
	}
}

// A write that has ended and is returning its admission when Close begins
// has queued that return before Close returns, so it never reaches a relay
// writer that has closed (#2663).
func TestClosingSessionTerminalsWaitsForAWriteThatIsReturningItsAdmission(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
	returning := make(chan struct{})
	proceed := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(proceed) })
	var releases atomic.Int32
	var returned atomic.Bool
	terminals := NewSessionTerminals(home, func(op core.RelaySessionTerminalOperation) (func(), error) {
		if op != core.RelaySessionTerminalWrite {
			return func() {}, nil
		}
		return func() {
			if releases.Add(1) == 1 {
				close(returning)
			}
			<-proceed
			returned.Store(true)
		}, nil
	})
	defer closeSessionTerminals(t, terminals)
	// Before Close: a release left waiting holds the terminal's lock.
	defer unblock()
	answer, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{Operation: core.RelaySessionTerminalEnsure, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() {
		_, err := terminals.Serve(context.Background(), core.RelayRequestSessionTerminal{
			Operation:  core.RelaySessionTerminalWrite,
			TerminalID: answer.TerminalID,
			Data:       base64.StdEncoding.EncodeToString([]byte("echo typed\n")),
		})
		written <- err
	}()
	acpTestsReceive(t, returning, 30*time.Second, "the write to return its admission")
	closed := make(chan bool, 1)
	go func() {
		terminals.Close()
		closed <- returned.Load()
	}()
	select {
	case <-closed:
		unblock()
		t.Fatal("the terminals closed while a write was returning its admission")
	case <-time.After(200 * time.Millisecond):
	}
	unblock()
	if !acpTestsReceive(t, closed, 60*time.Second, "the terminals to close") {
		t.Error("Close returned before the write's admission was returned")
	}
	if err := acpTestsReceive(t, written, 30*time.Second, "the write to end"); err != nil {
		t.Errorf("the write answered %v", err)
	}
	if count := releases.Load(); count != 1 {
		t.Errorf("the write's admission was returned %d times", count)
	}
}
