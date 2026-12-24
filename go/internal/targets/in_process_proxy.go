package targets

// In-process session proxies: a relay served by goroutines of this process
// instead of by a child program.
//
// Tests that run the whole relay path (session manager, relay client and
// relay) in one testing/synctest bubble need them. A bubble's clock moves
// only while every goroutine in it is durably blocked, and a goroutine
// waiting on a child's pipe never is. The pipes here wait on channels their
// own goroutines make, so the bubble sees those waits as durable.
//
// A connection behaves as a local child does where the relay path can tell:
// its environment is built as a child's, its pipes hold what a Linux pipe
// holds, a write to a pipe whose reader is gone ends it as SIGPIPE would,
// and a kill closes its streams at once. A goroutine cannot be stopped from
// outside, so a kill takes effect at the connection's next wait, read or
// write, a schedule a child killed a moment later could also show.

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// InProcessProxy serves one proxy connection: it reads stdin and writes
// stdout and stderr until stdin ends or killed is closed. lookup reads the
// connection's environment. A panic is the process dying: its message goes
// to stderr and the exit has code 2, as an unrecovered Go panic gives a
// child.
type InProcessProxy func(lookup func(string) (string, bool), stdin io.Reader, stdout, stderr io.Writer, killed <-chan struct{})

// InProcessRegistration is a program served in-process, from
// RegisterInProcessProxy until Unregister.
type InProcessRegistration struct {
	program string
	serve   InProcessProxy
	mu      sync.Mutex
	running int
}

var inProcessProxies = struct {
	mu        sync.Mutex
	byProgram map[string]*InProcessRegistration
}{byProgram: map[string]*InProcessRegistration{}}

// RegisterInProcessProxy serves every proxy whose program is program inside
// this process, until the registration's Unregister.
func RegisterInProcessProxy(program string, serve InProcessProxy) *InProcessRegistration {
	inProcessProxies.mu.Lock()
	defer inProcessProxies.mu.Unlock()
	if _, taken := inProcessProxies.byProgram[program]; taken {
		panic(fmt.Sprintf("an in-process proxy is already registered for %s", program))
	}
	registration := &InProcessRegistration{program: program, serve: serve}
	inProcessProxies.byProgram[program] = registration
	return registration
}

// Unregister ends the registration; connections already running go on.
func (r *InProcessRegistration) Unregister() {
	inProcessProxies.mu.Lock()
	defer inProcessProxies.mu.Unlock()
	if inProcessProxies.byProgram[r.program] == r {
		delete(inProcessProxies.byProgram, r.program)
	}
}

// Running is how many of the registration's connections have not ended.
func (r *InProcessRegistration) Running() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func registeredInProcessProxy(program string) *InProcessRegistration {
	inProcessProxies.mu.Lock()
	defer inProcessProxies.mu.Unlock()
	return inProcessProxies.byProgram[program]
}

// spawnInProcessProxy starts registration's server on a goroutine with
// in-memory pipes for its stdio.
func spawnInProcessProxy(spec *core.CommandSpec, registration *InProcessRegistration) (*ProxyStdio, error) {
	// An in-process connection is a local child that lives with its handle;
	// one that should reach a remote host or outlive its handle cannot be
	// served this way.
	if spec.SSHDestination != nil || spec.Detaches {
		return nil, fmt.Errorf("in-process proxy %s cannot serve a remote or detached command", spec.Program)
	}
	environ := os.Environ()
	if spec.ClearEnv || len(spec.Env) > 0 || len(spec.EnvRemove) > 0 {
		environ = spec.ChildEnvironment()
	}
	lookup := func(name string) (string, bool) {
		value, found := "", false
		for _, entry := range environ {
			if key, rest, ok := strings.Cut(entry, "="); ok && key == name {
				value, found = rest, true
			}
		}
		return value, found
	}
	stdinRead, stdinWrite := newMemoryPipe()
	stdoutRead, stdoutWrite := newMemoryPipe()
	stderrRead, stderrWrite := newMemoryPipe()
	killed := make(chan struct{})
	var killOnce sync.Once
	child := &ProxyChild{done: make(chan struct{})}
	child.kill = func() error {
		killOnce.Do(func() {
			close(killed)
			_ = stdinRead.Close()
			_ = stdoutWrite.Close()
			_ = stderrWrite.Close()
		})
		return nil
	}
	registration.mu.Lock()
	registration.running++
	registration.mu.Unlock()
	go func() {
		code := 0
		defer func() {
			recovered := recover()
			if recovered != nil {
				// Best effort: the exit code reports the failure either way.
				_, _ = fmt.Fprintf(stderrWrite, "panic: %v\n", recovered)
				code = 2
			}
			_ = stdinRead.Close()
			_ = stdoutWrite.Close()
			_ = stderrWrite.Close()
			select {
			case <-killed:
				// Ended by a signal: no exit code.
			default:
				// A write to a pipe whose reader was gone is SIGPIPE.
				if !(recovered != nil && (stdoutWrite.broken() || stderrWrite.broken())) {
					child.exit = ProxyExit{code: &code}
				}
			}
			registration.mu.Lock()
			registration.running--
			registration.mu.Unlock()
			close(child.done)
		}()
		registration.serve(lookup, stdinRead, stdoutWrite, stderrWrite, killed)
	}()
	return &ProxyStdio{Child: child, Stdin: stdinWrite, Stdout: stdoutRead, Stderr: stderrRead}, nil
}

// pipeCapacity is what a Linux pipe holds before a write waits: 65536 bytes
// (pipe(7), "Pipe capacity").
const pipeCapacity = 65536

// memoryPipe is one direction of an in-process proxy's stdio. A write waits
// while the pipe is full, as a pipe's does, and every wait is on a channel
// its own goroutine made.
type memoryPipe struct {
	mu       sync.Mutex
	buffered []byte
	// writerClosed ends reads once the buffer is drained; readerClosed fails
	// writes, as a closed pipe's reader does.
	writerClosed bool
	readerClosed bool
	// writeFailed records a write refused because the reader was gone.
	writeFailed bool
	// waiters are the channels of blocked readers and writers, each made by
	// its waiter and closed by the next change.
	waiters []chan struct{}
}

type memoryPipeReader struct{ pipe *memoryPipe }

type memoryPipeWriter struct{ pipe *memoryPipe }

func newMemoryPipe() (*memoryPipeReader, *memoryPipeWriter) {
	pipe := &memoryPipe{}
	return &memoryPipeReader{pipe: pipe}, &memoryPipeWriter{pipe: pipe}
}

// wake ends every current wait; the caller holds mu.
func (p *memoryPipe) wake() {
	for _, waiter := range p.waiters {
		close(waiter)
	}
	p.waiters = nil
}

// wait releases mu until the next change; the caller holds mu.
func (p *memoryPipe) wait() {
	waiter := make(chan struct{})
	p.waiters = append(p.waiters, waiter)
	p.mu.Unlock()
	<-waiter
	p.mu.Lock()
}

func (r *memoryPipeReader) Read(buffer []byte) (int, error) {
	p := r.pipe
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.buffered) == 0 && !p.writerClosed && !p.readerClosed {
		p.wait()
	}
	if p.readerClosed {
		return 0, io.ErrClosedPipe
	}
	if len(p.buffered) == 0 {
		return 0, io.EOF
	}
	read := copy(buffer, p.buffered)
	p.buffered = p.buffered[read:]
	p.wake()
	return read, nil
}

func (r *memoryPipeReader) Close() error {
	p := r.pipe
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readerClosed = true
	p.buffered = nil
	p.wake()
	return nil
}

func (w *memoryPipeWriter) Write(data []byte) (int, error) {
	p := w.pipe
	p.mu.Lock()
	defer p.mu.Unlock()
	written := 0
	for written < len(data) {
		for len(p.buffered) >= pipeCapacity && !p.readerClosed && !p.writerClosed {
			p.wait()
		}
		if p.readerClosed || p.writerClosed {
			if p.readerClosed {
				p.writeFailed = true
			}
			return written, io.ErrClosedPipe
		}
		chunk := min(pipeCapacity-len(p.buffered), len(data)-written)
		p.buffered = append(p.buffered, data[written:written+chunk]...)
		written += chunk
		p.wake()
	}
	return written, nil
}

func (w *memoryPipeWriter) Close() error {
	p := w.pipe
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writerClosed = true
	p.wake()
	return nil
}

// broken reports whether a write failed because the reader was gone.
func (w *memoryPipeWriter) broken() bool {
	p := w.pipe
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writeFailed
}
