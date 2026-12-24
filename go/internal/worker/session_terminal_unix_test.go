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
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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
