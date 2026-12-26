//go:build unix

package worker

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// errorTap sends every ERROR record's message to a channel.
type errorTap struct{ errors chan string }

func (e errorTap) Enabled(context.Context, slog.Level) bool { return true }
func (e errorTap) Handle(_ context.Context, record slog.Record) error {
	if record.Level >= slog.LevelError {
		e.errors <- record.Message
	}
	return nil
}
func (e errorTap) WithAttrs([]slog.Attr) slog.Handler { return e }
func (e errorTap) WithGroup(string) slog.Handler      { return e }

func tapLoggedErrors(t *testing.T) chan string {
	t.Helper()
	previous := slog.Default()
	tap := errorTap{errors: make(chan string, 16)}
	slog.SetDefault(slog.New(tap))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return tap.errors
}

// blockedGit puts a `git` first on PATH whose first run signals that it
// started and then waits to be released; later runs go straight to the real
// Git. started returns once the first run is waiting, and fails the test if
// it does not start within ioTimeout. release lets it go, and does not wait
// for a reader: the run may be gone. The test's cleanup releases it too, so a
// failed test leaves no shim waiting.
func blockedGit(t *testing.T, directory string) (started func(), release func()) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	startedFIFO, proceedFIFO, once := filepath.Join(directory, "started"), filepath.Join(directory, "proceed"), filepath.Join(directory, "once")
	for _, fifo := range []string{startedFIFO, proceedFIFO} {
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shims := filepath.Join(directory, "shim")
	if err := os.Mkdir(shims, 0o777); err != nil {
		t.Fatal(err)
	}
	script := "if (set -C; : > '" + once + "') 2>/dev/null; then\n: > '" + startedFIFO + "'\nread go < '" + proceedFIFO + "'\nfi\nexec '" + realGit + "' \"$@\"\n"
	core.InstallScriptOnlyFake(shims, "git", script)
	t.Setenv("PATH", shims+string(os.PathListSeparator)+os.Getenv("PATH"))
	started = func() {
		t.Helper()
		// Opening for read returns once the shim has opened for write.
		opened := make(chan error, 1)
		go func() {
			reader, err := os.Open(startedFIFO)
			if err == nil {
				_ = reader.Close()
			}
			opened <- err
		}()
		select {
		case err := <-opened:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(ioTimeout):
			// Open the other end so the waiting open returns.
			if writer, err := os.OpenFile(startedFIFO, os.O_RDWR, 0); err == nil {
				if err := <-opened; err != nil {
					t.Error(err)
				}
				_ = writer.Close()
			}
			t.Fatal("the capture never ran Git")
		}
	}
	var releaseOnce sync.Once
	release = func() {
		releaseOnce.Do(func() {
			// Read-write, so opening never waits for the shim.
			writer, err := os.OpenFile(proceedFIFO, os.O_RDWR, 0)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = writer.WriteString("go\n")
			_ = writer.Close()
		})
	}
	t.Cleanup(release)
	return started, release
}

// The worker closes the relay cell once the connections are joined. A capture
// the caller stopped waiting for used to go on in its own task, holding its
// admission and returning it to a closed cell. The capture now ends with its
// caller: cancelling stops its Git, and it has returned its admission by the
// time Handle returns.
func TestReviewCaptureEndsWithItsCallerBeforeTheRelayCellCloses(t *testing.T) {
	logged := tapLoggedErrors(t)
	shimRoot := t.TempDir()
	tempRoot := reviewCaptureTestRoot(t)
	root := filepath.Join(tempRoot, "root")
	reviewCaptureTestRepository(t, root, "main")
	relayDirectory := filepath.Join(tempRoot, "relay")
	if err := os.Mkdir(relayDirectory, 0o777); err != nil {
		t.Fatal(err)
	}
	started, release := blockedGit(t, shimRoot)
	capture := newTestReviewCapture(t, "teardown-capture", root, relayDirectory)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handled := make(chan error, 1)
	go func() {
		_, err := capture.Handle(ctx, core.ReviewerRequestResolveRepositories{Paths: []string{"."}})
		handled <- err
	}()
	started() // the capture holds its admission and waits for Git
	cancel()
	if err := acpTestsReceive(t, handled, ioTimeout, "a cancelled capture did not return"); err == nil {
		t.Fatal("a cancelled capture answered")
	}
	held := RelayReadValue(capture.PrimaryRelay, func(guard *DurableRelay) int { return len(guard.reviewerAdmissions) })
	if held != 0 {
		t.Fatalf("Handle returned with %d reviewer admissions still held", held)
	}
	capture.PrimaryRelay.Close()
	// A capture left running would now finish against the closed cell.
	release()
	capture.Operation.Lock()
	capture.Operation.Unlock() //nolint:staticcheck // the lock only orders this test after any capture still running
	select {
	case message := <-logged:
		t.Fatalf("a capture used the relay cell after it was closed: %s", message)
	default:
	}
}

// keepOpen is a connection whose Close does nothing, so that a reply written
// after the connection's context ended is delivered, not dropped by a closed
// stream.
type keepOpen struct{ net.Conn }

func (keepOpen) Close() error { return nil }

// A connection that ends while its capture waits for Git sends no reply: a
// delta read from a stopped Git would look empty, and an error would look
// like a refusal of the request, which the review host takes as permanent.
func TestReviewCaptureOfAnEndedConnectionSendsNoReply(t *testing.T) {
	tempRoot := reviewCaptureTestRoot(t)
	root := filepath.Join(tempRoot, "root")
	reviewCaptureTestRepository(t, root, "main")
	relayDirectory := filepath.Join(tempRoot, "relay")
	if err := os.Mkdir(relayDirectory, 0o777); err != nil {
		t.Fatal(err)
	}
	started, _ := blockedGit(t, t.TempDir())
	capture := newTestReviewCapture(t, "teardown-reply", root, relayDirectory)
	runtime := defaultConnectionRuntime()
	runtime.reviewer = capture
	serverEnd, clientEnd := net.Pipe()
	defer clientEnd.Close() //nolint:errcheck // test pipe
	frames := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(clientEnd).ReadString('\n')
		frames <- line // empty at the end of the stream
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- serveClientWithSharedCredentials(ctx, keepOpen{serverEnd}, capture.PrimaryRelay, newDispatchWakeChannel(),
			newSharedCredentials(credentialEndpointResult{err: errors.New("fixture has no credentials")}), runtime, make(chan error, 1))
	}()
	runtimeUnixSend(t, clientEnd, "capture", core.RelayRequestReviewer{
		Request: core.ReviewerRequestResolveRepositories{Paths: []string{"."}},
	})
	started()
	cancel()
	// The connection is over once its serving returns, whatever it wrote.
	if err := acpTestsReceive(t, served, ioTimeout, "the ended connection did not stop serving"); err == nil {
		t.Fatal("the ended connection reported no end")
	}
	_ = serverEnd.Close()
	if line := acpTestsReceive(t, frames, ioTimeout, "the client never saw the connection end"); line != "" {
		t.Fatalf("the ended connection answered %q", line)
	}
}
