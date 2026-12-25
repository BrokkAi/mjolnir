// Port of mj-worker/src/terminal.rs.

// Terminals Hel runs on behalf of an ACP agent.
//
// An agent that asks for `terminal/create` gets a shell command executed in
// the worker process — inside the container for containerized targets — with
// its output streamed into a capped buffer and its exit status reported back.
// Every terminal owns a process group, so one signal reaches the descendants
// that inherited its pipes.

package worker

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// DefaultTerminalOutputBytes is the output retained per terminal when the
// agent names no limit. Kimi asks for exactly this much; the constant covers
// the agents that ask for nothing.
const DefaultTerminalOutputBytes = 4 * 1024 * 1024

// terminalBufferSlackBytes is how far a buffer may grow past its limit
// before it drops from the front. Trimming on every append would move the
// whole retained tail per read.
const terminalBufferSlackBytes = 64 * 1024

// terminalReadChunkBytes is the read size for a terminal's pipes.
const terminalReadChunkBytes = 16 * 1024

// terminalReapTimeout is how long connection teardown waits for one
// supervisor to reap its child after the process group was killed.
const terminalReapTimeout = 5 * time.Second

// TerminalSpawn is what to run for one `terminal/create`, already resolved
// against the session: no ACP types survive this boundary.
type TerminalSpawn struct {
	// Command is the command string exactly as the agent sent it.
	Command string
	// Args are the arguments the agent sent, if any.
	Args []string
	// Env is the variables to overlay on the daemon environment, as
	// name/value pairs in the agent's order.
	Env             [][2]string
	Cwd             string
	OutputByteLimit int
}

// TerminalExit is how a terminal's child ended, in ACP's terms. The zero
// value (neither code nor signal) is Rust's Default.
type TerminalExit struct {
	ExitCode *uint32
	Signal   *string
}

// TerminalSnapshot is what `terminal/output` serves: the retained output
// plus the exit status once the child has been reaped.
type TerminalSnapshot struct {
	Output    string
	Truncated bool
	// Exit is nil until the child has been reaped.
	Exit *TerminalExit
}

// TerminalBuffer is a terminal's captured output, capped at the limit the
// agent asked for. It is not safe for concurrent use; the registry guards it.
type TerminalBuffer struct {
	bytes   []byte
	limit   int
	dropped bool
}

// NewTerminalBuffer is a buffer that retains at most limit bytes (at least
// one).
func NewTerminalBuffer(limit int) *TerminalBuffer {
	return &TerminalBuffer{limit: max(limit, 1)}
}

// Append adds chunk, dropping from the front once the buffer has grown past
// its limit by the slack.
func (b *TerminalBuffer) Append(chunk []byte) {
	b.bytes = append(b.bytes, chunk...)
	if len(b.bytes)-b.limit > terminalBufferSlackBytes {
		excess := len(b.bytes) - b.limit
		b.bytes = append(b.bytes[:0], b.bytes[excess:]...)
		b.dropped = true
	}
}

// Read is the retained tail as valid UTF-8, and whether anything was
// dropped.
func (b *TerminalBuffer) Read() (string, bool) {
	start := max(len(b.bytes)-b.limit, 0)
	truncated := b.dropped || start > 0
	if truncated {
		// A front cut can land inside a multi-byte character, and ACP
		// requires the served output to start on a character boundary.
		for start < len(b.bytes) && b.bytes[start]&0b1100_0000 == 0b1000_0000 {
			start++
		}
	}
	return fromUTF8Lossy(b.bytes[start:]), truncated
}

// BufferedLen is the bytes held right now, including slack a compaction has
// not reclaimed.
func (b *TerminalBuffer) BufferedLen() int { return len(b.bytes) }

// sharedTerminalBuffer is a TerminalBuffer shared by a terminal's registry
// entry and its supervisor (Rust's Arc<Mutex<TerminalBuffer>>).
type sharedTerminalBuffer struct {
	mu     sync.Mutex
	buffer *TerminalBuffer
}

func newSharedTerminalBuffer(limit int) *sharedTerminalBuffer {
	return &sharedTerminalBuffer{buffer: NewTerminalBuffer(limit)}
}

func (s *sharedTerminalBuffer) append(chunk []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buffer.Append(chunk)
}

func (s *sharedTerminalBuffer) read() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buffer.Read()
}

// terminalProcessGroup is a terminal's process group, killed when the
// registry entry holding it goes away. Explicit teardown is the normal path;
// Rust's Drop also covers a connection future dropped mid-flight when the ACP
// bridge dies. Go has no Drop: every path that forgets an entry calls
// killIfLive itself. Nothing else in the container would stop these
// processes.
type terminalProcessGroup struct {
	// pid is the group leader, and the target of a group signal.
	pid  int
	exit *async.WatchCell[*TerminalExit]
}

// killIfLive signals the group only while its child has not been reaped:
// the kernel may already have handed its ID to somebody else.
func (g *terminalProcessGroup) killIfLive() {
	if g.exit.Borrow() == nil {
		killTerminalProcessGroup(g.pid)
	}
}

// terminalEntry is one terminal, from before anybody is told about it until
// the agent releases it. It is starting until its command has a process group,
// and TerminalRegistry.mu decides which of the two a stop finds.
type terminalEntry struct {
	// cancelStart ends the start.
	cancelStart context.CancelFunc
	// group is nil while the terminal starts.
	group  *terminalProcessGroup
	buffer *sharedTerminalBuffer
	exit   *async.WatchCell[*TerminalExit]
	// supervisor ends after the terminal has: once its child is reaped, or
	// once its start has ended without one.
	supervisor *core.JoinHandle[struct{}]
}

// stop ends the terminal, whether it starts or runs. The caller holds
// TerminalRegistry.mu, possibly on the relay writer, so stop does not wait.
func (e *terminalEntry) stop() {
	if e.group == nil {
		e.cancelStart()
		return
	}
	e.group.killIfLive()
}

// errTerminalStopped answers the create request of a terminal that was
// stopped before its command ran.
var errTerminalStopped = errors.New("the terminal was stopped before its command started")

// TerminalRegistry is the terminals one ACP connection owns.
//
// Rust clones share the registry; in Go the ACP handlers and connection
// teardown hold the same *TerminalRegistry.
type TerminalRegistry struct {
	// Supervisors report exits and teardown failures for the worker even
	// after the bridge has stopped accepting new work.
	reports   *RuntimeEventSender
	mu        sync.Mutex
	terminals map[string]*terminalEntry
	// released is the supervisors of released terminals that have not
	// ended yet. A released terminal is gone for the agent, but its close
	// report is still to come, and Shutdown waits for it like any other.
	released map[string]*core.JoinHandle[struct{}]
	// closed is set by Shutdown. No terminal is registered later.
	closed bool
	// connection is random per registry. The session transcript outlives
	// this connection and attaches output by terminal id, so ids must not
	// repeat after a harness restart or worker replacement opens a new
	// registry.
	connection string
	nextID     atomic.Uint64
}

// NewTerminalRegistry is an empty registry with a fresh random connection
// id.
func NewTerminalRegistry(reports *RuntimeEventSender) (*TerminalRegistry, error) {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, fmt.Errorf("generate terminal connection id: %w", err)
	}
	return &TerminalRegistry{
		reports:    reports,
		terminals:  map[string]*terminalEntry{},
		released:   map[string]*core.JoinHandle[struct{}]{},
		connection: core.LowerHex(random[:]),
	}, nil
}

// Create spawns spawn in its own process group and registers it under a
// fresh terminal id.
func (r *TerminalRegistry) Create(ctx context.Context, spawn TerminalSpawn) (string, error) {
	return r.createAnnounced(ctx, spawn, func(string) error { return nil })
}

func (r *TerminalRegistry) connectionID() string { return r.connection }

// terminalRegistryOwnsTerminal is TerminalRegistry::owns_terminal: whether
// terminalID was allocated by the registry whose connection id is
// connectionID.
func terminalRegistryOwnsTerminal(connectionID, terminalID string) bool {
	id, ok := strings.CutPrefix(terminalID, "term-")
	if !ok {
		return false
	}
	suffix, ok := strings.CutPrefix(id, connectionID)
	return ok && strings.HasPrefix(suffix, "-")
}

func (r *TerminalRegistry) allocateID() string {
	return fmt.Sprintf("term-%s-%d", r.connection, r.nextID.Add(1))
}

// createAnnounced is Create for a terminal that others learn about before it
// has started: announce tells them its id. The terminal is registered by then,
// so whoever knows the id can stop it. The registry's lock is not held during
// announce, which waits for the relay writer, while the writer stops
// terminals. A terminal that does not start is forgotten.
func (r *TerminalRegistry) createAnnounced(ctx context.Context, spawn TerminalSpawn, announce func(terminalID string) error) (string, error) {
	starting, cancelStart := context.WithCancel(ctx)
	defer cancelStart()
	type process struct {
		child          *exec.Cmd
		stdout, stderr io.ReadCloser
	}
	terminalID := r.allocateID()
	buffer := newSharedTerminalBuffer(spawn.OutputByteLimit)
	exit := async.NewWatchCell[*TerminalExit](nil)
	started := make(chan process, 1)
	defer close(started)
	entry := &terminalEntry{cancelStart: cancelStart, buffer: buffer, exit: exit}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return "", errTerminalStopped
	}
	entry.supervisor = core.Spawn(func() struct{} {
		if running, ok := <-started; ok {
			superviseTerminal(terminalID, running.child, running.stdout, running.stderr, buffer, exit, r.reports)
		}
		return struct{}{}
	})
	r.terminals[terminalID] = entry
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if entry.group == nil {
			delete(r.terminals, terminalID)
			// Nobody waits for the exit of a command that never ran.
			exit.SendReplace(&TerminalExit{})
		}
	}()

	if err := announce(terminalID); err != nil {
		return "", err
	}
	child, stdout, stderr, err := spawnTerminalShell(starting, ShellLine(spawn.Command, spawn.Args), &spawn)
	if err != nil {
		if starting.Err() != nil && ctx.Err() == nil {
			return "", errTerminalStopped
		}
		return "", err
	}
	r.mu.Lock()
	entry.group = &terminalProcessGroup{pid: child.Process.Pid, exit: exit}
	if starting.Err() != nil || r.closed {
		// It was stopped, or nobody waits for it any more, when its command
		// could already run. Its supervisor reaps it and reports its end.
		entry.stop()
	}
	r.mu.Unlock()
	started <- process{child, stdout, stderr}
	return terminalID, nil
}

// Output is the output served for `terminal/output`; false for an unknown
// id.
func (r *TerminalRegistry) Output(terminalID string) (TerminalSnapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.terminals[terminalID]
	if !ok {
		return TerminalSnapshot{}, false
	}
	output, truncated := entry.buffer.read()
	snapshot := TerminalSnapshot{Output: output, Truncated: truncated}
	if exit := entry.exit.Borrow(); exit != nil {
		published := *exit
		snapshot.Exit = &published
	}
	return snapshot, true
}

// ExitReceiver is a watch a `terminal/wait_for_exit` task can await; false
// for an unknown id.
func (r *TerminalRegistry) ExitReceiver(terminalID string) (*async.WatchCell[*TerminalExit], bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.terminals[terminalID]
	if !ok {
		return nil, false
	}
	return entry.exit, true
}

// Kill kills a terminal's process group, or ends its start. A terminal that
// has started stays registered, so `terminal/output` and
// `terminal/wait_for_exit` keep working after it. False for an unknown id.
func (r *TerminalRegistry) Kill(terminalID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.terminals[terminalID]
	if !ok {
		return false
	}
	entry.stop()
	return true
}

// KillLive signals every live terminal's process group without forgetting
// it, and ends every start. Cancel uses this so an agent blocked in
// `terminal/wait_for_exit` can finish a cooperative `session/cancel`.
func (r *TerminalRegistry) KillLive() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range r.terminals {
		entry.stop()
	}
}

// Release kills a terminal if it still starts or runs, then forgets it for
// the agent. The supervisor keeps the child until it reaps it, so the close
// report still arrives exactly once, and the registry keeps the supervisor
// until it ends, so Shutdown waits for that report. False for an unknown id.
func (r *TerminalRegistry) Release(terminalID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.terminals[terminalID]
	if !ok {
		return false
	}
	delete(r.terminals, terminalID)
	entry.stop()
	r.released[terminalID] = entry.supervisor
	go r.reapReleased(terminalID, entry.supervisor)
	return true
}

// reapReleased forgets a released terminal's supervisor once it has ended.
// Once Shutdown has taken the supervisor, Shutdown reports its failure.
func (r *TerminalRegistry) reapReleased(terminalID string, supervisor *core.JoinHandle[struct{}]) {
	_, err := supervisor.Join(context.Background())
	r.mu.Lock()
	stillMine := r.released[terminalID] == supervisor
	if stillMine {
		delete(r.released, terminalID)
	}
	r.mu.Unlock()
	if err != nil && stillMine {
		slog.Warn("released terminal supervisor failed",
			"terminal_id", terminalID, "operation", "terminal_release_reap", "error", err)
	}
}

// Shutdown stops every terminal and reaps its supervisor, released
// terminals' included, so every close report is sent before Shutdown
// returns. A connection must not leave process groups behind: nothing else
// in the container would stop them.
//
// Every group is killed before any supervisor is awaited, and the
// supervisors are then reaped concurrently under one deadline, so teardown
// costs one reap timeout rather than one per terminal. ctx bounds only the
// delivery of failure reports.
func (r *TerminalRegistry) Shutdown(ctx context.Context) {
	r.mu.Lock()
	supervisors := r.released
	r.released = map[string]*core.JoinHandle[struct{}]{}
	for terminalID, entry := range r.terminals {
		entry.stop()
		supervisors[terminalID] = entry.supervisor
	}
	r.terminals = map[string]*terminalEntry{}
	r.closed = true
	r.mu.Unlock()

	type reaped struct {
		terminalID string
		err        error
	}
	unreaped := map[string]bool{}
	results := make(chan reaped, len(supervisors))
	for terminalID, supervisor := range supervisors {
		unreaped[terminalID] = true
		go func() {
			_, err := supervisor.Join(context.Background())
			results <- reaped{terminalID: terminalID, err: err}
		}()
	}

	deadline := time.NewTimer(terminalReapTimeout)
	defer deadline.Stop()
	var failures []string
	// Collect first and report after: a report waits on the event channel,
	// and that wait must not spend the reap deadline.
collect:
	for len(unreaped) > 0 {
		select {
		case result := <-results:
			if result.err != nil {
				failures = append(failures, fmt.Sprintf("client terminal %s supervisor failed: %v", result.terminalID, result.err))
			}
			delete(unreaped, result.terminalID)
		case <-deadline.C:
			break collect
		}
	}
	for _, terminalID := range slices.Sorted(maps.Keys(unreaped)) {
		failures = append(failures, fmt.Sprintf(
			"client terminal %s did not finish within %s of being killed", terminalID, terminalReapTimeout))
	}
	for _, message := range failures {
		terminalReportEventWithin(ctx, r.reports, core.RuntimeEventWarning{Message: message})
	}
}

// DisplayCommand is the concise command a client can show while this
// terminal is live. Kimi normally sends an interpreter plus `-c <script>`;
// showing the script itself matches the tool title it would have published.
func (s TerminalSpawn) DisplayCommand() string {
	switch filepath.Base(s.Command) {
	case "sh", "bash", "dash", "zsh":
		if index := slices.Index(s.Args, "-c"); index >= 0 && index+1 < len(s.Args) {
			return s.Args[index+1]
		}
	}
	return ShellLine(s.Command, s.Args)
}

// WaitForExit awaits a terminal's exit on a watch taken from the registry.
// It returns the zero TerminalExit when ctx ends first, as Rust does when
// the supervisor went away without recording an exit.
func WaitForExit(ctx context.Context, exit *async.WatchCell[*TerminalExit]) TerminalExit {
	for {
		changed := exit.Changed()
		if value := exit.Borrow(); value != nil {
			return *value
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return TerminalExit{}
		}
	}
}

// ShellLine is one shell line for a create request: the command verbatim,
// plus every argument single-quoted.
//
// Kimi sends the interpreter in `command` with `["-c", script]` in `args`;
// Grok Build sends the whole line in `command` with no args at all. Running
// the joined line under `sh -c` executes both shapes.
func ShellLine(command string, args []string) string {
	var line strings.Builder
	line.WriteString(command)
	for _, arg := range args {
		line.WriteByte(' ')
		line.WriteString(core.PosixQuote(arg))
	}
	return line.String()
}

// superviseTerminal drains one terminal's pipes into its buffer, reaps the
// child, publishes the exit, and reports the terminal's close exactly once.
func superviseTerminal(
	terminalID string,
	child *exec.Cmd,
	stdout io.ReadCloser,
	stderr io.ReadCloser,
	buffer *sharedTerminalBuffer,
	exit *async.WatchCell[*TerminalExit],
	events *RuntimeEventSender,
) {
	// Both pipes drain concurrently: a child that fills either one stops
	// running until somebody reads it, and a blocked child never exits.
	var drains sync.WaitGroup
	var fromStdout, fromStderr error
	drains.Add(2)
	go func() {
		defer drains.Done()
		defer stdout.Close()
		fromStdout = drainPipe(stdout, buffer)
	}()
	go func() {
		defer drains.Done()
		defer stderr.Close()
		fromStderr = drainPipe(stderr, buffer)
	}()
	waitErr := child.Wait()
	drains.Wait()

	var status TerminalExit
	failedReap := ""
	if child.ProcessState != nil {
		status = terminalExitFromStatus(child.ProcessState)
	} else {
		failedReap = fmt.Sprintf("reap client terminal %s: %v", terminalID, waitErr)
	}
	// Release the waiters before any report: a report waits on a full event
	// channel, and the agent blocked in `terminal/wait_for_exit` is what
	// keeps that channel draining.
	published := status
	exit.SendReplace(&published)

	if failedReap != "" {
		terminalReport(events, failedReap)
	}
	for _, failure := range []struct {
		stream string
		err    error
	}{{"stdout", fromStdout}, {"stderr", fromStderr}} {
		if failure.err != nil {
			terminalReport(events, fmt.Sprintf("read client terminal %s %s: %v", terminalID, failure.stream, failure.err))
		}
	}

	output, truncated := buffer.read()
	// The single close report for this terminal: a kill or a release makes
	// the child exit, so both arrive here rather than reporting separately.
	terminalReportEvent(events, core.RuntimeEventTerminalClosed{
		TerminalID: terminalID,
		Output:     output,
		Truncated:  truncated,
		ExitCode:   status.ExitCode,
		Signal:     status.Signal,
	})
}

// drainPipe copies pipe into buffer until end of file.
func drainPipe(pipe io.Reader, buffer *sharedTerminalBuffer) error {
	chunk := make([]byte, terminalReadChunkBytes)
	for {
		read, err := pipe.Read(chunk)
		if read > 0 {
			buffer.append(chunk[:read])
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read client terminal pipe: %w", err)
		}
	}
}

// terminalReport sends message to the relay as a warning.
func terminalReport(events *RuntimeEventSender, message string) {
	terminalReportEvent(events, core.RuntimeEventWarning{Message: message})
}

// terminalReportEvent sends event to the relay coordinator, waiting for room
// as Rust's bounded channel does. Once the coordinator stops, the channel's
// receiver is closed and the report is dropped (logged at debug level).
func terminalReportEvent(events *RuntimeEventSender, event core.RuntimeEvent) {
	terminalReportEventWithin(context.Background(), events, event)
}

// terminalReportEventWithin sends event to the relay coordinator until ctx
// ends. A coordinator that already stopped is logged at debug level, not
// treated as a failure: terminal cleanup must stay cancellation-safe, and
// the log keeps the first lost report diagnosable.
func terminalReportEventWithin(ctx context.Context, events *RuntimeEventSender, event core.RuntimeEvent) {
	if err := emitRuntimeEvent(ctx, events, event); err != nil {
		slog.Debug("terminal event could not reach the relay coordinator",
			"operation", "terminal_event", "error", err)
	}
}
