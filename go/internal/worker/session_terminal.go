// The session terminal: a shell a person holds open in the session's working
// directory, shown by a viewer such as the desktop app's terminal drawer.
//
// The worker owns the shell and the tail of what it printed, so both outlive
// the daemon: a viewer that reconnects through the next daemon reads on from
// the byte it had reached. A daemon only relays RelayRequestSessionTerminal.
// Nothing here is journaled or enters the transcript.
//
// A session has at most one live shell, and this registry decides that, so
// two viewers that open the terminal at once are given the same one. A live
// shell holds an admission on the relay writer: an automatic worker upgrade
// is refused until it has exited, and none starts while the worker is
// reserved for a checkpoint or a replacement. So does a write in progress,
// until it ends or its shell is reaped, whichever is first: a write blocked
// on a terminal that nobody reads may never end (#2663).

package worker

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SessionTerminalType is the terminal a viewer emulates (xterm.js), given to
// the shell as TERM.
const SessionTerminalType = "xterm-256color"

// sessionTerminalScrollbackBytes is the output kept for a viewer that
// attaches later or reconnects. A megabyte is the 10,000 lines of scrollback
// the desktop's terminal keeps, at about a hundred bytes a line; more would
// be replayed into a viewer that drops it.
const sessionTerminalScrollbackBytes = 1 << 20

// sessionTerminalSlackBytes is how far the kept output may grow past its
// limit before the front is dropped, so a busy shell does not move the whole
// tail on every read (as terminalBufferSlackBytes for an agent's terminal).
const sessionTerminalSlackBytes = 64 * 1024

// sessionTerminalReplyBytes is the most output one read answers. Base64 of it
// is a small fraction of core.MaxFrameBytes, and a viewer that is behind
// reads again at once.
const sessionTerminalReplyBytes = 256 * 1024

// sessionTerminalAdmit reserves a shell lifetime or a single write on the
// relay writer. Neither can begin under an idle reservation.
type sessionTerminalAdmit func(core.RelaySessionTerminalOperation) (release func(), err error)

// SessionTerminals is the session's terminal registry. It lives as long as
// the worker serves connections, across harness restarts, and is safe for
// concurrent use: every connection's handler calls it directly.
type SessionTerminals struct {
	cwd   string
	admit sessionTerminalAdmit

	// admitting admits one shell or write at a time, for its whole decision.
	// It is apart from mu because an admission asks the relay writer, and the
	// relay writer asks this registry about its shells (ForegroundJobs): a
	// lock held across the first would stop the second. Close takes it too,
	// so it never misses an admission in progress.
	admitting sync.Mutex

	mu        sync.Mutex
	terminals map[string]*sessionTerminal
	closed    bool
	// lifetimes counts every shell until its process is reaped and its
	// admission returned.
	lifetimes sync.WaitGroup
}

// NewSessionTerminals is the registry of a worker whose session works in cwd.
func NewSessionTerminals(cwd string, admit sessionTerminalAdmit) *SessionTerminals {
	return &SessionTerminals{cwd: cwd, admit: admit, terminals: map[string]*sessionTerminal{}}
}

// hostSessionTerminals installs the worker's registry before it starts
// serving. A blocked input counts as work even before a shell starts a job.
func (relay *RelayCell) hostSessionTerminals(cwd string) {
	relay.terminals = NewSessionTerminals(cwd, sessionTerminalAdmission(relay))
	RelayWriteValue(relay, func(owner *DurableRelay) struct{} {
		owner.sessionTerminalJobs = func() int {
			return owner.sessionTerminalWrites + relay.terminals.ForegroundJobs()
		}
		return struct{}{}
	})
}

// admitCounted counts work that an idle reservation must see, until release.
// It counts on the relay writer, in the same step that checks the
// reservation, so the work never starts under a barrier that was granted
// because there was none.
func admitCounted(relay *RelayCell, count func(*DurableRelay) *int, refusal string) (release func(), err error) {
	_, err = RelayWriteResult(relay, func(owner *DurableRelay) (struct{}, error) {
		if owner.isQuiesced() ||
			owner.checkpointOnly ||
			owner.snapshot.Execution == core.RelayExecutionStateClosed ||
			owner.snapshot.CheckpointBarrier != nil ||
			owner.pendingCheckpointBarrier() {
			return struct{}{}, errors.New(refusal)
		}
		*count(owner)++
		owner.unjournaledAdmissions++
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	return func() {
		relay.WriteDetached(func(owner *DurableRelay) {
			*count(owner)--
			owner.endUnjournaledWork()
		})
	}, nil
}

// sessionTerminalAdmission is the admission of a worker's relay: refused
// while the worker is quiesced or reserved, and counted by the idle
// reservation that precedes an automatic upgrade.
func sessionTerminalAdmission(relay *RelayCell) sessionTerminalAdmit {
	return func(op core.RelaySessionTerminalOperation) (func(), error) {
		count := func(owner *DurableRelay) *int {
			if op == core.RelaySessionTerminalWrite {
				return &owner.sessionTerminalWrites
			}
			return &owner.sessionTerminals
		}
		return admitCounted(relay, count, "the session is being checkpointed or its worker replaced; open the terminal again in a moment")
	}
}

// sessionTerminal is one shell on its pseudo-terminal.
type sessionTerminal struct {
	id      string
	pty     core.PTY
	process *exec.Cmd
	// writing serializes what viewers type, apart from mu: a write blocks
	// while the shell is not reading, and must not hold up readers. It also
	// guards appliedInputs, so a duplicate and the write it repeats cannot
	// overtake each other.
	writing sync.Mutex
	// appliedInputs is the highest input sequence applied for each viewer
	// document attachment. One entry is kept per document that has typed;
	// the terminal's lifetime bounds the map, and the shell ends with it.
	appliedInputs map[string]uint64

	mu sync.Mutex
	// output is the kept tail; start is the offset of its first byte in
	// everything the shell has printed.
	output []byte
	start  uint64
	exited bool
	code   uint32
	// writeAdmission is the admission of the write in progress, nil when
	// there is none (writing allows one at a time). The write returns it when
	// it ends, or run when the shell is reaped, whichever takes it first.
	writeAdmission func()
	// settled is set, under mu, when run reads killRest: the one decision of
	// whether the terminal was told to end. An end before it is always
	// followed by killRest; one after it does nothing, because the shell has
	// exited and its process id may soon name another process.
	settled bool
	// changed is closed, and replaced, whenever output or exited changes.
	changed chan struct{}
	// ending is closed once the shell has been told to end, to wake run.
	// killRest, set under mu in one step with the hangup, kills what the
	// shell and its jobs have not left by then.
	ending   chan struct{}
	killRest func()
	endOnce  sync.Once
}

func (t *sessionTerminal) notify() {
	close(t.changed)
	t.changed = make(chan struct{})
}

func (t *sessionTerminal) append(chunk []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.exited {
		// A job that outlived the shell may still print. The exit was
		// reported with the last output; nothing is added after it.
		return
	}
	t.output = append(t.output, chunk...)
	if excess := len(t.output) - sessionTerminalScrollbackBytes; excess > sessionTerminalSlackBytes {
		t.output = append([]byte(nil), t.output[excess:]...)
		t.start += uint64(excess)
	}
	t.notify()
}

// printed is how much the shell has printed so far.
func (t *sessionTerminal) printed() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.start + uint64(len(t.output))
}

func (t *sessionTerminal) hasExited() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exited
}

// end tells the shell to go: a hangup, as a closed terminal window sends,
// then the kill run does of whatever does not leave.
func (t *sessionTerminal) end() {
	t.endOnce.Do(func() {
		t.mu.Lock()
		if !t.settled {
			t.killRest = sessionTerminalHangUp(t.process)
		}
		t.mu.Unlock()
		close(t.ending)
	})
}

// run reads the shell's output into the kept tail until the shell and its
// terminal are done, then records the exit and returns the admission.
func (t *sessionTerminal) run(release func(), done func()) {
	defer done()
	defer release()
	read := make(chan struct{})
	go func() {
		defer close(read)
		buffer := make([]byte, 16*1024)
		for {
			count, err := t.pty.Read(buffer)
			if count > 0 {
				t.append(buffer[:count])
			}
			if err != nil {
				if !errors.Is(err, io.EOF) && !core.PTYReadEnded(err) {
					slog.Debug("session terminal output ended", "terminal", t.id, "error", err)
				}
				return
			}
		}
	}()
	exit := make(chan *sessionTerminalExit, 1)
	go func() { exit <- awaitSessionTerminalExit(t.process) }()

	var observed *sessionTerminalExit
	select {
	case observed = <-exit:
	case <-t.ending:
		// The shell and its jobs get the wait a `!` command's leftovers get
		// to leave on the hangup. Whatever is left then is killed: a job
		// that ignores the hangup would hold the terminal open.
		select {
		case observed = <-exit:
		case <-time.After(userShellDrainTimeout):
		}
	}
	// The hangup can end the shell before ending is closed, so which of the
	// two was seen first does not say whether the terminal was told to end.
	t.mu.Lock()
	t.settled = true
	killRest := t.killRest
	t.mu.Unlock()
	if killRest != nil {
		killRest()
	}
	if observed == nil {
		observed = <-exit
	}
	// What the shell printed last is still in the terminal, so the output
	// is given a moment to end before the terminal is closed. The shell is
	// reaped last: until then its process id still names its group, so the
	// kill cannot reach a stranger.
	sessionTerminalFinishOutput(t.pty, read)
	sessionTerminalKill(t.process)
	code := observed.reap()

	t.mu.Lock()
	t.exited, t.code = true, code
	write := t.writeAdmission
	t.writeAdmission = nil
	t.notify()
	t.mu.Unlock()
	// A write still in progress is blocked on a terminal that nobody reads
	// and that no descriptor wakes, closed or not, so it may never end. The
	// shell is gone; so is the work the write counted as.
	if write != nil {
		write()
	}
}

// endWrite returns the admission of the write that has ended, unless run
// returned it when the shell was reaped. It returns it under mu: run would
// otherwise find no admission, let Close return and the relay writer close,
// before the return was queued. Returning one only queues it on the writer.
func (t *sessionTerminal) endWrite() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.writeAdmission != nil {
		t.writeAdmission()
		t.writeAdmission = nil
	}
}

// Serve answers one session terminal request. ctx ends a read that is
// waiting for output: the connection that asked has gone.
func (s *SessionTerminals) Serve(ctx context.Context, request core.RelayRequestSessionTerminal) (core.RelayResponsePayloadSessionTerminal, error) {
	switch request.Operation {
	case core.RelaySessionTerminalEnsure:
		terminal, err := s.ensure(request.Cols, request.Rows)
		if err != nil {
			return core.RelayResponsePayloadSessionTerminal{}, err
		}
		return core.RelayResponsePayloadSessionTerminal{TerminalID: terminal.id, End: terminal.printed()}, nil
	case core.RelaySessionTerminalRead:
		terminal, err := s.find(request.TerminalID)
		if err != nil {
			return core.RelayResponsePayloadSessionTerminal{}, err
		}
		return terminal.read(ctx, request.After), nil
	case core.RelaySessionTerminalWrite:
		terminal, err := s.find(request.TerminalID)
		if err != nil {
			return core.RelayResponsePayloadSessionTerminal{}, err
		}
		data, err := base64.StdEncoding.DecodeString(request.Data)
		if err != nil {
			return core.RelayResponsePayloadSessionTerminal{}, fmt.Errorf("decode terminal input: %w", err)
		}
		terminal.writing.Lock()
		defer terminal.writing.Unlock()
		if request.InputAttachment != "" {
			if request.InputSequence == 0 {
				return core.RelayResponsePayloadSessionTerminal{}, errors.New("a terminal input identity needs a sequence")
			}
			if applied := terminal.appliedInputs[request.InputAttachment]; applied >= request.InputSequence {
				// A transport retry of a write this attachment already applied.
				return core.RelayResponsePayloadSessionTerminal{TerminalID: terminal.id}, nil
			}
		}
		if terminal.hasExited() {
			return core.RelayResponsePayloadSessionTerminal{}, errSessionTerminalGone
		}
		// Hold the admission for the actual write, even if the viewer
		// disconnects. A blocked write makes Suspend busy without
		// blocking the relay writer or waiting for the shell to read.
		if err := s.admitWrite(terminal); err != nil {
			return core.RelayResponsePayloadSessionTerminal{}, err
		}
		defer terminal.endWrite()
		if _, err := terminal.pty.Write(data); err != nil {
			return core.RelayResponsePayloadSessionTerminal{}, fmt.Errorf("write to the terminal: %w", err)
		}
		if request.InputAttachment != "" {
			if terminal.appliedInputs == nil {
				terminal.appliedInputs = map[string]uint64{}
			}
			terminal.appliedInputs[request.InputAttachment] = request.InputSequence
		}
		return core.RelayResponsePayloadSessionTerminal{TerminalID: terminal.id}, nil
	case core.RelaySessionTerminalResize:
		terminal, err := s.find(request.TerminalID)
		if err != nil {
			return core.RelayResponsePayloadSessionTerminal{}, err
		}
		if terminal.hasExited() {
			return core.RelayResponsePayloadSessionTerminal{}, errSessionTerminalGone
		}
		if err := terminal.pty.Resize(int(request.Cols), int(request.Rows)); err != nil {
			return core.RelayResponsePayloadSessionTerminal{}, fmt.Errorf("resize the terminal: %w", err)
		}
		return core.RelayResponsePayloadSessionTerminal{TerminalID: terminal.id, End: terminal.printed()}, nil
	case core.RelaySessionTerminalClose:
		s.mu.Lock()
		terminal := s.terminals[request.TerminalID]
		delete(s.terminals, request.TerminalID)
		s.mu.Unlock()
		// Ending a shell that is already gone is what was asked for.
		if terminal != nil {
			terminal.end()
		}
		return core.RelayResponsePayloadSessionTerminal{TerminalID: request.TerminalID}, nil
	}
	return core.RelayResponsePayloadSessionTerminal{}, fmt.Errorf("unknown session terminal operation %q", request.Operation)
}

// errSessionTerminalGone answers an operation on a shell that has ended or
// that this worker never had (a worker that was replaced has none).
var errSessionTerminalGone = errors.New("that terminal has ended")

func (s *SessionTerminals) find(id string) (*sessionTerminal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	terminal := s.terminals[id]
	if terminal == nil {
		return nil, errSessionTerminalGone
	}
	return terminal, nil
}

// ensure answers the session's live shell, starting one when there is none.
// One ensure decides at a time, so concurrent callers agree.
func (s *SessionTerminals) ensure(cols, rows uint16) (*sessionTerminal, error) {
	s.admitting.Lock()
	defer s.admitting.Unlock()
	if live, err := s.live(); live != nil || err != nil {
		return live, err
	}
	if cols == 0 || rows == 0 {
		return nil, errors.New("a terminal needs a size")
	}
	release, err := s.admit(core.RelaySessionTerminalEnsure)
	if err != nil {
		return nil, err
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		release()
		return nil, fmt.Errorf("name the terminal: %w", err)
	}
	command, err := sessionTerminalCommand(s.cwd)
	if err != nil {
		release()
		return nil, err
	}
	// Close may have begun during the admission. It waits for this ensure, and
	// would only end the shell again.
	if _, err := s.live(); err != nil {
		release()
		return nil, err
	}
	pty, err := core.StartOnPTY(command, cols, rows)
	if err != nil {
		release()
		return nil, fmt.Errorf("start the terminal's shell: %w", err)
	}
	terminal := &sessionTerminal{
		id:      hex.EncodeToString(random),
		pty:     pty,
		process: command,
		changed: make(chan struct{}),
		ending:  make(chan struct{}),
	}
	s.mu.Lock()
	closed := s.closed
	s.terminals[terminal.id] = terminal
	s.lifetimes.Add(1)
	s.mu.Unlock()
	go terminal.run(release, s.lifetimes.Done)
	if closed {
		// Close waits for this ensure, and then ends the shell.
		return nil, errSessionTerminalsClosed
	}
	return terminal, nil
}

// errSessionTerminalsClosed answers a start or a write after Close has begun.
var errSessionTerminalsClosed = errors.New("the session's worker is stopping")

// admitWrite takes the admission of a write to terminal, which holds it
// until endWrite or until its shell is reaped. None is taken once Close has
// begun: Close waits for the shells, not for their writes.
func (s *SessionTerminals) admitWrite(terminal *sessionTerminal) error {
	s.admitting.Lock()
	defer s.admitting.Unlock()
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return errSessionTerminalsClosed
	}
	release, err := s.admit(core.RelaySessionTerminalWrite)
	if err != nil {
		return err
	}
	// Close may have begun during the admission, and waits for it; the
	// shell may have been reaped.
	s.mu.Lock()
	refusal := errSessionTerminalsClosed
	if !s.closed {
		terminal.mu.Lock()
		refusal = errSessionTerminalGone
		if !terminal.exited {
			terminal.writeAdmission, refusal = release, nil
		}
		terminal.mu.Unlock()
	}
	s.mu.Unlock()
	if refusal != nil {
		release()
	}
	return refusal
}

// live is the shell that has not exited, when there is one. Shells that
// ended are forgotten: nothing reads them again.
func (s *SessionTerminals) live() (*sessionTerminal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errSessionTerminalsClosed
	}
	for id, terminal := range s.terminals {
		if !terminal.hasExited() {
			return terminal, nil
		}
		delete(s.terminals, id)
	}
	return nil, nil
}

// ForegroundJobs is how many shells have a command in the foreground: the
// terminal's input goes to a process group other than the shell's own. A
// terminal that cannot say (a ConPTY) counts as none.
func (s *SessionTerminals) ForegroundJobs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	jobs := 0
	for _, terminal := range s.terminals {
		foreground, ok := terminal.pty.(core.PTYForeground)
		if !ok || terminal.hasExited() {
			continue
		}
		if group, err := foreground.ForegroundProcessGroup(); err == nil && group != terminal.process.Process.Pid {
			jobs++
		}
	}
	return jobs
}

// read answers output from after on, waiting up to core.RelayChangeWaitBound
// for some when the reader is up to date. An empty answer says where to read
// next; the reader asks again.
func (t *sessionTerminal) read(ctx context.Context, after uint64) core.RelayResponsePayloadSessionTerminal {
	deadline := time.NewTimer(core.RelayChangeWaitBound)
	defer deadline.Stop()
	for {
		t.mu.Lock()
		end := t.start + uint64(len(t.output))
		// A reader behind the kept tail, or ahead of everything printed (it
		// read another shell), starts again from what is kept.
		reset := after < t.start || after > end
		if reset {
			after = t.start
		}
		if after < end || t.exited || reset {
			chunk := t.output[after-t.start:]
			if len(chunk) > sessionTerminalReplyBytes {
				chunk = chunk[:sessionTerminalReplyBytes]
			}
			answer := core.RelayResponsePayloadSessionTerminal{
				TerminalID: t.id,
				Offset:     after,
				End:        end,
				Data:       base64.StdEncoding.EncodeToString(chunk),
				Reset:      reset,
			}
			// The exit is reported with the last of the output, never
			// before it.
			if t.exited && after+uint64(len(chunk)) == end {
				answer.Exited, answer.ExitCode = true, t.code
			}
			t.mu.Unlock()
			return answer
		}
		changed := t.changed
		t.mu.Unlock()
		select {
		case <-changed:
		case <-deadline.C:
			return core.RelayResponsePayloadSessionTerminal{TerminalID: t.id, Offset: after}
		case <-ctx.Done():
			return core.RelayResponsePayloadSessionTerminal{TerminalID: t.id, Offset: after}
		}
	}
}

// Live is how many shells have not exited.
func (s *SessionTerminals) Live() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	live := 0
	for _, terminal := range s.terminals {
		if !terminal.hasExited() {
			live++
		}
	}
	return live
}

// Close ends every shell, including one that is starting, and waits until each
// is reaped: the worker is stopping, or its session is suspended. No shell
// starts and no write is admitted afterwards. A write still in progress is
// not waited for, since it may never end, but its admission is returned with
// its shell, so when Close returns nothing here holds or asks the relay
// writer for one, and the writer may close. It must not be called on the
// relay writer, which an admission in progress may be waiting for.
func (s *SessionTerminals) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	// Once an admission in progress lets go of admitting, its shell or write
	// is registered or was refused. Every later one finds closed set.
	s.admitting.Lock()
	s.mu.Lock()
	terminals := s.terminals
	s.terminals = map[string]*sessionTerminal{}
	s.mu.Unlock()
	s.admitting.Unlock()
	for _, terminal := range terminals {
		terminal.end()
	}
	s.lifetimes.Wait()
}
