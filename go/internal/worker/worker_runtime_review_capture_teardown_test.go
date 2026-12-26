//go:build unix

package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// heldGit puts a `git` first on PATH that marks that it started and then
// waits for as long as a hold file exists; it never runs the real Git.
// started returns once a run has begun, and fails the test if none begins
// within ioTimeout. Both signals are files, so neither can be missed: the
// test's cleanup removes the hold file, and a run that is still waiting then
// ends, whether it reached its loop before or after. A run also gives up
// after twice ioTimeout, so a test binary that dies leaves no shim behind,
// and a test that waits for it fails first.
func heldGit(t *testing.T) (started func()) {
	t.Helper()
	directory := t.TempDir()
	startedFile, hold := filepath.Join(directory, "started"), filepath.Join(directory, "hold")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Registered after TempDir's own cleanup, so it runs first.
	t.Cleanup(func() { _ = os.Remove(hold) })
	shims := filepath.Join(directory, "shim")
	if err := os.Mkdir(shims, 0o777); err != nil {
		t.Fatal(err)
	}
	polls := int(2 * ioTimeout / (50 * time.Millisecond))
	core.InstallScriptOnlyFake(shims, "git", fmt.Sprintf(`: > %[1]s.new && mv %[1]s.new %[1]s
i=0
while [ -e %[2]s ] && [ "$i" -lt %[3]d ]; do sleep 0.05; i=$((i+1)); done
exit 1
`, core.PosixQuote(startedFile), core.PosixQuote(hold), polls))
	t.Setenv("PATH", shims+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() {
		t.Helper()
		deadline := time.Now().Add(ioTimeout)
		poll := time.NewTicker(10 * time.Millisecond)
		defer poll.Stop()
		for {
			if _, err := os.Stat(startedFile); err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the capture never ran Git")
			}
			<-poll.C
		}
	}
}

// The worker closes the relay cell once the connections are joined. A capture
// the caller stopped waiting for used to go on in its own task, holding its
// admission and returning it to a closed cell. The capture now ends with its
// caller: cancelling stops its Git, and by the time Handle returns it has
// returned its admission and left the capture.
func TestReviewCaptureEndsWithItsCallerBeforeTheRelayCellCloses(t *testing.T) {
	tempRoot := reviewCaptureTestRoot(t)
	root := filepath.Join(tempRoot, "root")
	reviewCaptureTestRepository(t, root, "main")
	relayDirectory := filepath.Join(tempRoot, "relay")
	if err := os.Mkdir(relayDirectory, 0o777); err != nil {
		t.Fatal(err)
	}
	started := heldGit(t)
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
	// The shim does not end on its own within this wait, so only stopping
	// its Git lets Handle return.
	if err := acpTestsReceive(t, handled, ioTimeout, "a cancelled capture did not return"); err == nil {
		t.Fatal("a cancelled capture answered")
	}
	held := RelayReadValue(capture.PrimaryRelay, func(guard *DurableRelay) int { return len(guard.reviewerAdmissions) })
	if held != 0 {
		t.Fatalf("Handle returned with %d reviewer admissions still held", held)
	}
	// run holds Operation throughout, so a capture still running holds it.
	if !capture.Operation.TryLock() {
		t.Fatal("Handle returned while its capture was still running")
	}
	capture.Operation.Unlock()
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
	started := heldGit(t)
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

// A capture stalled in a file system read its worker's teardown cannot
// interrupt still ends with its connection: Handle returns its admission and
// the capture lock, the relay cell closes and the worker's exit does not wait
// for the read, which then finishes alone without touching the relay (#3027).
func TestReviewCaptureCancelsDuringStalledReviewRead(t *testing.T) {
	if !inOwnProcess(t) {
		return
	}
	temp := reviewCaptureTestRoot(t)
	root := filepath.Join(temp, "root")
	reviewCaptureTestRepository(t, root, "main")
	capture := newTestReviewCapture(t, "stalled-capture", root, t.TempDir())

	entered, stall := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan struct{})
	release := sync.OnceFunc(func() { close(stall) })
	reviewCaptureCanonicalize = func(string) (string, error) {
		defer close(finished)
		close(entered)
		<-stall
		return "", errors.New("late read failure")
	}
	t.Cleanup(func() {
		release()
		reviewCaptureCanonicalize = core.Canonicalize
	})
	result := make(chan error, 1)
	go func() {
		_, err := capture.Handle(ctx, core.ReviewerRequestResolveRepositories{Paths: []string{"."}})
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("returned before the read: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("read never started")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation waited for the stalled read")
	}
	held := RelayReadValue(capture.PrimaryRelay, func(guard *DurableRelay) int { return len(guard.reviewerAdmissions) })
	if held != 0 {
		t.Fatalf("Handle returned with %d reviewer admissions still held", held)
	}
	// run holds Operation throughout, so a capture still running holds it.
	if !capture.Operation.TryLock() {
		t.Fatal("Handle returned while its capture was still running")
	}
	capture.Operation.Unlock()
	returnsWhileStalled(t, "closing the relay", release, capture.PrimaryRelay.Close)
	returnsWhileStalled(t, "worker shutdown", release, joinBlockingWork)
	release()
	acpTestsReceive(t, finished, ioTimeout, "abandoned read did not finish")
}
