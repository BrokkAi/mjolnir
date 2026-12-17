//go:build windows

// Port of mj-cli/tests/terminal_windows.rs: the Windows counterpart of the
// Unix PTY tests. `mj` runs under a real ConPTY pseudo console against an
// isolated instance, starts its daemon, renders the dashboard, and quits
// through the detach chord.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/charmbracelet/x/xpty"
	"golang.org/x/sys/windows"
)

const (
	// windowsReadyMarker is the empty-session text that appears after the
	// combined dashboard is ready.
	windowsReadyMarker = "No live session"
	reattachMessage    = "The Mjolnir daemon is still running with no active sessions. " +
		"`mj --instance windows-terminal daemon stop` stops it."
	// Startup includes the daemon's first initialization of the store.
	windowsStartupTimeout = 60 * time.Second
	windowsTimeout        = 15 * time.Second
	// windowsQuitKey is the detach chord: `ctrl+b` (byte 0x02) then `q`.
	windowsQuitKey = "\x02q"
)

// terminalQueries are the queries the console host or the dashboard may
// send, and the answers a terminal gives. An unanswered cursor-position
// request stalls ConPTY.
var terminalQueries = [2][2]string{{"\x1b[6n", "\x1b[1;1R"}, {"\x1b[c", "\x1b[?1;2c"}}

type conPtyTerminal struct {
	t      *testing.T
	output *ptyOutput
	chunks chan []byte
	// forwarded closes once the forwarder has exited, which is after it
	// closed chunks; *forwardErr is then final.
	forwarded  <-chan struct{}
	forwardErr *error
	writer     io.Writer
	answered   int
}

// wait reads what the console host wrote until done holds or the deadline
// passes, answering terminal queries as they appear.
//
// When the console closes, no output can arrive any more. A wait for output
// (outputEndsFatally) fails at once, saying why the console closed, unless
// done already holds. A wait for something that does not need output, such as
// the process exiting, goes on polling done until the deadline.
func (c *conPtyTerminal) wait(deadline time.Time, expected string, outputEndsFatally bool, done func(output *ptyOutput) bool) {
	c.t.Helper()
	for {
		if done(c.output) {
			return
		}
		if c.chunks == nil && outputEndsFatally {
			c.t.Fatalf("the console closed before %s; screen:\n%s\noutput: %q", expected, c.output.screen.contents(), c.output.raw)
		}
		if !time.Now().Before(deadline) {
			c.t.Fatalf("mj did not reach %s; screen:\n%s\noutput: %q", expected, c.output.screen.contents(), c.output.raw)
		}
		select {
		case chunk, ok := <-c.chunks:
			if ok {
				c.output.extend(chunk)
				c.answerQueries()
				continue
			}
			<-c.forwarded
			if done(c.output) {
				return
			}
			if *c.forwardErr != nil {
				c.t.Fatalf("read the console before %s: %v; screen:\n%s", expected, *c.forwardErr, c.output.screen.contents())
			}
			if outputEndsFatally {
				c.t.Fatalf("the console closed before %s; screen:\n%s\noutput: %q", expected, c.output.screen.contents(), c.output.raw)
			}
			// Nothing more will be read; a nil channel is never ready, so the
			// loop waits on the timer instead of spinning on a closed one.
			c.chunks = nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// answerQueries answers each query once, when its last byte arrives, so a
// query split across reads is answered exactly once.
func (c *conPtyTerminal) answerQueries() {
	output := c.output.raw
	longest := 0
	for _, query := range terminalQueries {
		longest = max(longest, len(query[0]))
	}
	var answers []string
	for start := max(c.answered-longest, 0); start < len(output); start++ {
		for _, query := range terminalQueries {
			end := start + len(query[0])
			if end > c.answered && strings.HasPrefix(string(output[start:]), query[0]) {
				answers = append(answers, query[1])
			}
		}
	}
	c.answered = len(output)
	for _, answer := range answers {
		if _, err := io.WriteString(c.writer, answer); err != nil {
			c.t.Fatalf("answer a terminal query: %v", err)
		}
	}
}

// shows is whether the screen shows text, including where it wraps. Rows are
// the terminal's full width, so wrapped text continues straight into the next
// row; padding and line breaks are compared as single spaces.
func shows(output *ptyOutput, text string) bool {
	flatten := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	return strings.Contains(flatten(strings.ReplaceAll(output.screen.contents(), "\n", "")), flatten(text))
}

func TestDashboardStartsItsDaemonRendersAndQuitsUnderConpty(t *testing.T) {
	directory := newTempRoot(t, "mj-conpty-")
	configDirectory := filepath.Join(directory, "config")
	dataDirectory := filepath.Join(directory, "data")
	storage := newDaemonStorage(t, directory, configDirectory, dataDirectory)
	mustMkdirAll(t, configDirectory)
	// A configured profile keeps the first-run welcome out of the way. Its
	// home exists but holds no agent, and a TOML literal string keeps the
	// Windows path's backslashes.
	codexHome := filepath.Join(storage.path(), ".codex")
	mustMkdirAll(t, codexHome)
	mustWrite(t, filepath.Join(configDirectory, "config.toml"),
		[]byte(fmt.Sprintf("version = 1\n\n[phone]\nenabled = false\n\n[profiles.codex]\nkind = \"codex\"\nhome = '%s'\n", codexHome)), 0o666)

	// This installation has run a daemon before, so no first-launch question
	// is asked.
	mustMkdirAll(t, dataDirectory)
	state := core.NewStateState()
	if err := store.SaveStateTo(filepath.Join(dataDirectory, "mj.sqlite3"), &state); err != nil {
		t.Fatal(err)
	}

	pty, err := xpty.NewPty(ptyColumns, ptyRows)
	if err != nil {
		t.Fatalf("open a ConPTY pseudo console: %v", err)
	}
	// Until the forwarder exists, a failing setup closes the console here;
	// the cleanup below takes it over once the forwarder runs.
	forwarderRuns := false
	t.Cleanup(func() {
		if !forwarderRuns {
			_ = pty.Close()
		}
	})
	command := mjCommand(t, "--instance", "windows-terminal")
	command.Dir = storage.path()
	setEnv(command, daemonOwnerEnv, fmt.Sprint(os.Getpid()))
	setEnv(command, "MJ_CONFIG_DIR", configDirectory)
	setEnv(command, "MJ_DATA_DIR", dataDirectory)
	setEnv(command, "MJ_DAEMON_EXIT_WHEN_IDLE", "1")
	setEnv(command, "MJOLNIR_NO_UPDATE_CHECK", "1")
	agentIsolationUnder(t, storage.path()).apply(command)
	systemRoot, ok := os.LookupEnv("SystemRoot")
	if !ok {
		t.Fatal("SystemRoot is set on Windows")
	}
	setEnv(command, "PATH", filepath.Join(systemRoot, "System32"))
	if err := pty.Start(command); err != nil {
		t.Fatalf("spawn mj in the pseudo console: %v", err)
	}
	started := &child{command: command, done: make(chan struct{})}
	go func() {
		_ = xpty.WaitProcess(context.Background(), command)
		started.state = command.ProcessState
		close(started.done)
	}()
	t.Cleanup(started.kill)

	// ConPTY reads block, and reach end of file only once the pseudo console
	// closes, so a goroutine forwards what it reads until then. Closing the
	// console can wait for its output to drain, so teardown first tells the
	// forwarder to keep reading and discard: it never blocks on a send while
	// Close runs, and exits when the read fails with a closed pipe.
	chunks := make(chan []byte)
	draining := make(chan struct{})
	// forwarded closes when the forwarder exits; forwardErr is then final.
	forwarded := make(chan struct{})
	var forwardErr error
	go func() {
		defer close(forwarded)
		defer close(chunks)
		buffer := make([]byte, 4096)
		for {
			n, err := pty.Read(buffer)
			if n > 0 {
				select {
				case chunks <- append([]byte(nil), buffer[:n]...):
				case <-draining:
				}
			}
			if err != nil {
				// A read that fails once teardown has closed the console is
				// the expected end; the same failure earlier is not.
				tearingDown := false
				select {
				case <-draining:
					tearingDown = true
				default:
				}
				if isConsoleClosed(err, tearingDown) {
					err = nil
				}
				forwardErr = err
				return
			}
		}
	}()
	var closeOnce sync.Once
	var closeErr error
	// closeConsole closes the console once, after the forwarder is told to drain.
	closeConsole := func() error {
		closeOnce.Do(func() {
			close(draining)
			closeErr = pty.Close()
		})
		return closeErr
	}
	forwarderRuns = true
	t.Cleanup(func() {
		_ = closeConsole()
		<-forwarded
	})
	terminal := &conPtyTerminal{t: t, output: newPtyOutput(), chunks: chunks, forwarded: forwarded, forwardErr: &forwardErr, writer: pty}

	terminal.wait(time.Now().Add(windowsStartupTimeout), "the dashboard", true, func(output *ptyOutput) bool {
		if status := started.tryWait(); status != nil {
			t.Fatalf("mj exited during startup with %s; screen:\n%s", status, output.screen.contents())
		}
		return shows(output, windowsReadyMarker)
	})
	if !storage.waitUntilOwned(time.Now().Add(windowsTimeout)) {
		t.Fatal("the dashboard never started a daemon for its isolated instance")
	}

	if _, err := io.WriteString(pty, windowsQuitKey); err != nil {
		t.Fatalf("send the quit key: %v", err)
	}
	var status *os.ProcessState
	terminal.wait(time.Now().Add(windowsTimeout), "exit after the quit key", false, func(*ptyOutput) bool {
		status = started.tryWait()
		return status != nil
	})
	if !status.Success() {
		t.Fatalf("mj exit: %s", status)
	}
	// ConPTY may relay the final message after the exit is observed.
	terminal.wait(time.Now().Add(windowsTimeout), "the reattachment message", true, func(output *ptyOutput) bool {
		return shows(output, reattachMessage)
	})
	// Close the console so the forwarder sees end of file.
	if err := closeConsole(); err != nil {
		t.Fatal(err)
	}
	<-forwarded
	if forwardErr != nil {
		t.Fatalf("read the console: %v", forwardErr)
	}
}

// isConsoleClosed is whether a read failed because the pseudo console
// closed: ReadFile reports a closed ConPTY pipe as a broken pipe or end of
// file, and a closed handle as os.ErrClosed, not only io.EOF. A read racing
// the close of its handle can instead find it invalid, which only teardown
// (tearingDown) makes an expected end.
func isConsoleClosed(err error, tearingDown bool) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) ||
		errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_HANDLE_EOF) ||
		(tearingDown && errors.Is(err, windows.ERROR_INVALID_HANDLE))
}
