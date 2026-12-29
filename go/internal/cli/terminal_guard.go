// Port of mj-cli/src/main.rs's TerminalGuard, and of the crossterm
// EventStream that DashboardScreen::enter opens beside it.
//
// The guard owns the terminal while a dashboard runs: raw mode, the
// alternate screen, mouse capture, bracketed paste, unambiguous key
// reporting where the terminal supports it, and the window title. Rust draws
// through ratatui over crossterm; here the cell buffer the screens draw into
// (ultraviolet's) is diffed onto the terminal by ultraviolet's renderer, and
// the input is read and decoded by the readers Bubble Tea v2 itself is made
// of (ultraviolet's cancellable reader and terminal reader), with the ESC
// bytes that are the Escape key decided as crossterm decides them.
//
// Keyboard modes are enabled and restored inside the alternate screen so
// Kitty's push and pop use the same flag stack.

package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// What crossterm writes for the commands the guard executes.
const (
	// PushKeyboardEnhancementFlags(DISAMBIGUATE_ESCAPE_CODES) and its pop.
	keyboardEnhancementPush = "\x1b[>1u"
	keyboardEnhancementPop  = "\x1b[<1u"
	// EnterAlternateScreen and LeaveAlternateScreen.
	enterAlternateScreen = ansi.SetModeAltScreenSaveCursor
	leaveAlternateScreen = ansi.ResetModeAltScreenSaveCursor
	// EnableMouseCapture and DisableMouseCapture: normal, button-event and
	// any-event tracking with the urxvt and SGR encodings, turned off in the
	// opposite order.
	enableMouseCapture = ansi.SetModeMouseNormal + ansi.SetModeMouseButtonEvent +
		ansi.SetModeMouseAnyEvent + ansi.SetModeMouseExtUrxvt + ansi.SetModeMouseExtSgr
	disableMouseCapture = ansi.ResetModeMouseExtSgr + ansi.ResetModeMouseExtUrxvt +
		ansi.ResetModeMouseAnyEvent + ansi.ResetModeMouseButtonEvent + ansi.ResetModeMouseNormal
	// EnableBracketedPaste and DisableBracketedPaste.
	enableBracketedPaste  = ansi.SetModeBracketedPaste
	disableBracketedPaste = ansi.ResetModeBracketedPaste
	// BeginSynchronizedUpdate and EndSynchronizedUpdate.
	beginSynchronizedUpdate = ansi.SetModeSynchronizedOutput
	endSynchronizedUpdate   = ansi.ResetModeSynchronizedOutput
)

// terminalEventBuffer is how many decoded events wait for the loop. A burst
// that one read decodes (key repeat, a mouse sweep) is taken as one batch,
// as crossterm's queue lets it be; when the buffer is full the reader waits,
// and what the terminal sends meanwhile waits in the kernel's input queue.
const terminalEventBuffer = 256

// terminalInputStopWait is how long close waits for the input reader to
// stop, as Bubble Tea waits for its read loop. The reader's cancellation
// answers at once; the wait only bounds a cancellation that reported
// success without taking effect.
const terminalInputStopWait = 500 * time.Millisecond

// terminalExitWait is how long a forced exit, or a termination signal during
// the entry, waits for the terminal to be restored before it leaves the rest
// undone. The restore stops the input reader first, which may take
// terminalInputStopWait by itself, so the wait is that long again for the
// writes. They take no time unless the terminal has stopped accepting output.
const terminalExitWait = 2 * terminalInputStopWait

// keyboardMode pairs a terminal command with its inverse. The zero value
// leaves keyboard reporting alone.
type keyboardMode struct {
	enable, restore string
}

// terminalGuard owns the terminal while a dashboard runs. The dashboard's
// loop calls it, except for closeForExit and leaveRawModeForHangup.
//
// A guard with only its console has not touched the terminal. enter takes the
// terminal one step at a time and records each step, so the guard can be
// closed at any point and undoes what was done by then.
type terminalGuard struct {
	console uv.Console
	// interrupt is called for each Ctrl-C typed while enter asks its
	// questions, and ends enter's termination. It is set before enter, or left
	// nil where nothing ends the entry.
	interrupt func()

	// mu is held for each write to the terminal, for each step of enter, and
	// while the terminal is given back, so nothing is written or taken during
	// the restore or after it. A frame is rendered without it, and then
	// written whole. It guards the fields down to closed.
	mu sync.Mutex
	// noticeOwnership keeps notices off stderr while the guard has the
	// terminal: claimed before raw mode is enabled, released after the
	// terminal is restored.
	noticeOwnership *terminalNoticeOwnership
	// restoreKeyboard undoes the keyboard mode change, if any.
	restoreKeyboard string
	// screenTaken is whether the alternate screen, mouse capture and
	// bracketed paste were turned on.
	screenTaken bool
	input       *terminalInput
	// title is the window title last written, so it is only rewritten when
	// it changes and cleared on exit only if it was ever set.
	title *string
	// closed is whether the terminal has been given back.
	closed bool
	// rawMu is held while raw mode is turned on or off, and never for a write
	// to the terminal. So a hangup, or a forced exit that stopped waiting for
	// mu, can turn raw mode off whatever holds mu.
	rawMu sync.Mutex
	// rawModeLeft is whether raw mode was turned off for good. rawMu guards
	// it.
	rawModeLeft bool

	// renderer diffs screen onto the terminal. Its output waits in pending
	// until draw wraps it in a synchronized update and writes it at once.
	renderer *uv.TerminalRenderer
	pending  bytes.Buffer
	// frame is what the screens draw into; screen is what the renderer
	// diffs, so each frame is compared with the one before it.
	frame           *uv.Buffer
	screen          uv.ScreenBuffer
	columns, rows   int
	cursorKnown     bool
	cursorIsVisible bool
}

// errTerminalEntryInterrupted is why enter gave the terminal back: a
// termination signal arrived, or Ctrl-C was typed, before it had taken the
// whole terminal.
var errTerminalEntryInterrupted = errors.New("interrupted while taking the terminal") //l10n:ignore a sentinel the callers handle, never shown

// enterAndStartInput takes the terminal and starts reading its input. When
// termination ends first, the terminal is given back and the error is
// errTerminalEntryInterrupted.
//
// A terminal that accepts no output blocks the entry inside a write, which
// nothing can cancel. So the entry runs in a goroutine of its own, and after
// a termination signal it has as long as a forced exit to give the terminal
// back. After that only raw mode is turned off, which also refuses the entry
// everything it might still do should the write end before the process does.
func (g *terminalGuard) enterAndStartInput(termination context.Context, askBackground func(context.Context, *terminalGuard)) (terminalEvents, error) {
	type entered struct {
		events terminalEvents
		err    error
	}
	entry := core.Spawn(func() entered {
		if err := g.enter(termination, askBackground); err != nil {
			return entered{err: err}
		}
		events, err := g.startInput()
		if err != nil {
			g.close()
		}
		return entered{events: events, err: err}
	})
	select {
	case <-entry.Done():
	case <-termination.Done():
		select {
		case <-entry.Done():
		case <-time.After(terminalExitWait):
			g.giveUpOnOutput()
			return nil, errTerminalEntryInterrupted
		}
	}
	result, err := entry.Join(context.Background())
	if err != nil {
		return nil, err
	}
	return result.events, result.err
}

// enter takes the terminal (TerminalGuard::enter). termination ends at the
// first termination signal, or when interrupt is called for a typed Ctrl-C,
// which stops the entry. The entry can wait seconds for the terminal to
// answer, so the caller must handle signals before it calls enter, with
// closeForExit for a forced exit. On every failure the terminal is given back.
//
// It calls askBackground in raw mode, before the input is read, whatever
// theme is configured.
func (g *terminalGuard) enter(termination context.Context, askBackground func(context.Context, *terminalGuard)) error {
	entered := false
	// This also runs when a panic unwinds through here.
	defer func() {
		if !entered {
			g.close()
		}
	}()
	// Every step may have waited on the terminal, so the signal is looked for
	// before the next one.
	take := func(step func() error) error {
		if termination.Err() != nil {
			return errTerminalEntryInterrupted
		}
		return g.take(step)
	}
	if err := take(func() error {
		g.noticeOwnership = claimTerminalNotices()
		return g.enterRawMode()
	}); err != nil {
		return err
	}
	// Auto reads this answer whenever it resolves, including after a switch
	// to Auto in Settings, when the input reader owns the input and the
	// terminal can no longer be asked. So the first entry asks, before the
	// reader reads anything, whatever theme is configured.
	askBackground(termination, g)
	if termination.Err() != nil {
		return errTerminalEntryInterrupted
	}
	keyboard, err := askTerminalKeyboard(termination, g)
	if err != nil {
		slog.Warn("could not ask the terminal about keyboard enhancement", "error", err)
	}
	if termination.Err() != nil {
		return errTerminalEntryInterrupted
	}
	// Capture stays on for every surface: the app owns wheel scrolling
	// because terminal scrollback repaints whole TUI frames and is unusably
	// slow on long sessions, and pane-scoped selection needs the button and
	// drag reports too. Shift+drag still reaches the terminal's own
	// selection.
	if err := take(func() error {
		g.screenTaken = true
		return g.writeLocked(enterAlternateScreen + enableMouseCapture + enableBracketedPaste)
	}); err != nil {
		return l10n.Errorf("enter alternate screen and enable terminal input modes: %w", err)
	}
	// Legacy terminal input encodes Ctrl+I as Tab and Shift+Enter as plain
	// Enter. Push Kitty disambiguation after entering the alternate screen
	// because terminals keep independent Kitty flag stacks for the main and
	// alternate screens: pushing before 1049h left the alternate screen in
	// legacy mode and leaked flag 1 onto the main shell on exit.
	if keyboard.enable != "" {
		if err := take(func() error {
			g.restoreKeyboard = keyboard.restore
			return g.writeLocked(keyboard.enable)
		}); err != nil {
			return l10n.Errorf("enable unambiguous terminal key reporting: %w", err)
		}
	}
	if termination.Err() != nil {
		return errTerminalEntryInterrupted
	}
	columns, rows, err := g.console.GetSize()
	if err != nil {
		return l10n.Errorf("read the terminal size: %w", err)
	}
	g.renderer = uv.NewTerminalRenderer(&g.pending, g.console.Environ())
	// The renderer owns the whole screen, positions the cursor absolutely
	// and does not rely on the terminal's tab stops or on backspace, which
	// raw mode leaves it no reason to trust. Colours go out as the screens
	// set them; the theme decides what NO_COLOR leaves of them.
	g.renderer.SetFullscreen(true)
	g.renderer.SetRelativeCursor(false)
	g.renderer.SetMapNewline(false)
	g.renderer.SetTabStops(-1)
	g.renderer.SetBackspace(false)
	g.renderer.SetColorProfile(colorprofile.TrueColor)
	g.renderer.Erase()
	g.resize(columns, rows)
	entered = true
	return nil
}

// take runs one step that takes more of the terminal, or refuses it once the
// terminal has been given back. The step records what it takes before it
// writes, so a write that fails or blocks halfway is undone too.
func (g *terminalGuard) take(step func() error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.givenBackLocked() {
		return errTerminalEntryInterrupted
	}
	return step()
}

// givenBackLocked is whether the terminal has been given back, or at least
// its raw mode by an exit that did not wait for mu. The caller holds mu.
func (g *terminalGuard) givenBackLocked() bool {
	g.rawMu.Lock()
	defer g.rawMu.Unlock()
	return g.closed || g.rawModeLeft
}

// write sends s to the terminal in one write, or drops it once the terminal
// has been given back.
func (g *terminalGuard) write(s string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.givenBackLocked() {
		return nil
	}
	return g.writeLocked(s)
}

// writeLocked is write for a caller that holds mu.
func (g *terminalGuard) writeLocked(s string) error {
	if g.closed {
		return nil
	}
	_, err := io.WriteString(g.console.Writer(), s)
	return err
}

// resize makes the frame and the renderer the terminal's size, and has the
// next frame repaint everything, as ratatui's resize clears the screen.
func (g *terminalGuard) resize(columns, rows int) {
	g.columns, g.rows = columns, rows
	if g.frame == nil {
		g.frame = uv.NewBuffer(columns, rows)
		g.screen = uv.NewScreenBuffer(columns, rows)
	} else {
		g.frame.Resize(columns, rows)
		g.screen.Resize(columns, rows)
	}
	g.renderer.Resize(columns, rows)
	g.renderer.Erase()
}

// startInput starts reading the terminal's input (EventStream::new). Call it
// once, after the guard has taken the terminal: the probes of the guard's
// entry read their replies before anything else reads.
func (g *terminalGuard) startInput() (events terminalEvents, err error) {
	err = g.take(func() (err error) {
		g.input, events, err = startTerminalInput(g.console)
		return err
	})
	return events, err
}

// draw draws one frame as a synchronized update (DEC mode 2026).
//
// ratatui writes a frame as many small writes, and only the cells that
// changed. Under Windows Terminal with WSL, a frame applied piecemeal left
// rows of the composer drawn at column 0 over the Sessions pane, and since
// those cells never changed again they stayed there. Inside a synchronized
// update the terminal applies the frame as a whole, and here it is also
// written as a whole. Terminals without the mode ignore it.
func (g *terminalGuard) draw(render func(*chat.Frame)) error {
	columns, rows, err := g.console.GetSize()
	if err != nil {
		return l10n.Errorf("draw the terminal frame: read the terminal size: %w", err)
	}
	if columns != g.columns || rows != g.rows {
		g.resize(columns, rows)
	}
	g.pending.Reset()
	g.pending.WriteString(beginSynchronizedUpdate)
	if columns > 0 && rows > 0 {
		g.frame.Clear()
		frame := chat.NewFrame(g.frame)
		render(frame)
		g.screen.Clear()
		g.frame.Draw(g.screen, g.screen.Bounds())
		g.renderer.Render(g.screen.RenderBuffer)
		position, shown := frame.CursorPosition()
		if shown {
			g.renderer.MoveTo(position.X, position.Y)
		}
		if err := g.renderer.Flush(); err != nil {
			return l10n.Errorf("draw the terminal frame: %w", err)
		}
		// Cursor visibility follows the frame, written when it changes.
		if !g.cursorKnown || g.cursorIsVisible != shown {
			if shown {
				g.pending.WriteString(ansi.ShowCursor)
			} else {
				g.pending.WriteString(ansi.HideCursor)
			}
			g.cursorKnown, g.cursorIsVisible = true, shown
		}
	} else {
		// Nothing to draw into: Rust draws an empty area.
		render(chat.NewFrame(uv.NewBuffer(0, 0)))
	}
	// The update ends even when the frame failed, or a supporting terminal
	// keeps showing the old screen until it times the update out.
	g.pending.WriteString(endSynchronizedUpdate)
	if err := g.write(g.pending.String()); err != nil {
		return l10n.Errorf("draw the terminal frame: %w", err)
	}
	return nil
}

// ringBell rings the terminal bell. Terminals, multiplexers, and SSH clients
// pass BEL through, which is what makes it the one signal that works
// everywhere.
func (g *terminalGuard) ringBell() error {
	if err := g.write("\x07"); err != nil {
		return l10n.Errorf("ring the terminal bell: %w", err)
	}
	return nil
}

// setTitle sets the terminal window title, writing only when it changed.
func (g *terminalGuard) setTitle(title string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.title != nil && *g.title == title {
		return nil
	}
	if err := g.writeLocked(setTitleSequence(title)); err != nil {
		return l10n.Errorf("set the terminal title: %w", err)
	}
	g.title = &title
	return nil
}

// setTitleSequence is crossterm's SetTitle: OSC 0 ended by BEL.
func setTitleSequence(title string) string {
	return "\x1b]0;" + title + "\x07"
}

// copyToTerminalClipboard hands text to the terminal's own clipboard with
// OSC 52, the path that works over SSH and inside multiplexers, where the
// desktop clipboard the process can reach is the wrong machine's.
func (g *terminalGuard) copyToTerminalClipboard(text string) error {
	sequence := "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + "\x1b\\"
	if err := g.write(sequence); err != nil {
		return l10n.Errorf("copy selection to the terminal clipboard: %w", err)
	}
	return nil
}

// close restores the terminal (Rust's Drop), then lets notices reach stderr
// again. Closing again does nothing, and a guard that never took the
// terminal has nothing to restore.
func (g *terminalGuard) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.restoreLocked()
}

// closeForExit restores the terminal for a process that is about to exit
// whatever its loop is doing. Any goroutine may call it, once, and must then
// end the process.
//
// It keeps mu, so the loop stops at its next write or close. The loop can
// neither draw over the restored terminal nor report an exit of its own,
// because every way out of the loop closes the terminal first.
//
// A write the terminal does not accept holds mu for as long as it blocks. The
// exit does not wait for that: it turns raw mode off, which needs no output,
// and gives up on the rest, which the terminal would not accept either.
func (g *terminalGuard) closeForExit() {
	restored := make(chan struct{})
	go func() {
		g.mu.Lock()
		g.restoreLocked()
		close(restored)
	}()
	select {
	case <-restored:
	case <-time.After(terminalExitWait):
		g.giveUpOnOutput()
	}
}

// giveUpOnOutput is what an exit does about a terminal that did not accept
// output in time. It does not wait for mu, which the blocked write holds.
func (g *terminalGuard) giveUpOnOutput() {
	if err := g.leaveRawMode(); err != nil {
		slog.Warn("could not disable terminal raw mode", "error", err)
	}
	slog.Warn("the terminal accepted no output, so the exit only turned its raw mode off")
}

// restoreLocked gives back what enter has taken of the terminal, unless that
// is already done. The caller holds mu.
func (g *terminalGuard) restoreLocked() {
	if g.closed {
		return
	}
	if g.console != nil {
		// Nothing may read the terminal while its modes change back.
		g.input.stop()
		// A title this process set would otherwise outlive it in the tab.
		if g.title != nil {
			if err := g.writeLocked(setTitleSequence("")); err != nil {
				slog.Warn("could not clear the terminal title", "error", err)
			}
		}
		if g.restoreKeyboard != "" {
			if err := g.writeLocked(g.restoreKeyboard); err != nil {
				slog.Warn("could not restore terminal keyboard mode", "error", err)
			}
		}
		// Leaving an alternate screen that was never entered would move the
		// cursor on the shell's screen.
		if g.screenTaken {
			if err := g.writeLocked(disableBracketedPaste + disableMouseCapture + leaveAlternateScreen); err != nil {
				slog.Warn("could not restore terminal screen and input modes", "error", err)
			}
		}
		if err := g.leaveRawMode(); err != nil {
			slog.Warn("could not disable terminal raw mode", "error", err)
		}
		if g.screenTaken {
			if err := g.writeLocked(ansi.ShowCursor); err != nil {
				slog.Warn("could not show terminal cursor", "error", err)
			}
		}
	}
	if g.noticeOwnership != nil {
		g.noticeOwnership.Close()
	}
	g.closed = true
}

// leaveRawModeForHangup turns raw mode off for a process that a hangup is
// about to end. A terminal that is still open, because the hangup was sent by
// hand, gets its own modes back; one that is gone refuses. Nothing is written
// to either.
//
// It keeps rawMu, as closeForExit keeps mu, so the hangup alone decides the
// exit status. Every step of the entry, every write and every restore takes
// rawMu, so the loop stops at its next one. It can neither take a terminal
// that the hangup gave back for an interrupted start, which exits with status
// 0, nor report an exit of its own (#2534).
func (g *terminalGuard) leaveRawModeForHangup() {
	g.rawMu.Lock()
	if err := g.leaveRawModeLocked(); err != nil {
		slog.Debug("the terminal is gone, so its raw mode was not turned off", "error", err)
	}
}

// enterRawMode turns raw mode on, unless it was turned off for good.
func (g *terminalGuard) enterRawMode() error {
	g.rawMu.Lock()
	defer g.rawMu.Unlock()
	if g.rawModeLeft {
		return errTerminalEntryInterrupted
	}
	if err := setTerminalModes(func() error {
		_, err := g.console.MakeRaw()
		return err
	}); err != nil {
		return l10n.Errorf("enable terminal raw mode: %w", err)
	}
	return nil
}

// leaveRawMode puts the terminal's own input and output modes back, if raw
// mode was turned on, and keeps it from being turned on again.
func (g *terminalGuard) leaveRawMode() error {
	g.rawMu.Lock()
	defer g.rawMu.Unlock()
	return g.leaveRawModeLocked()
}

// leaveRawModeLocked is leaveRawMode for a caller that holds rawMu.
func (g *terminalGuard) leaveRawModeLocked() error {
	if g.rawModeLeft {
		return nil
	}
	g.rawModeLeft = true
	return setTerminalModes(g.console.Restore)
}

// readRaw reads terminal input that has already arrived, for the questions of
// the entry. It reports the end of the input once raw mode was turned off for
// good. The terminal then gives input only by the line, so a read of what a
// poll in raw mode found ready would block. rawMu keeps the mode from changing
// between the check and the read.
func (g *terminalGuard) readRaw(read func() (int, error)) (int, error) {
	g.rawMu.Lock()
	defer g.rawMu.Unlock()
	if g.rawModeLeft {
		return 0, nil
	}
	return read()
}

// setTerminalModes runs set, which changes the terminal's modes, until no
// signal interrupts it. Linux restarts such a call by itself. macOS reports
// EINTR, also when the signal is the one that stops a process in the
// background for making the call, and the call then changed nothing.
func setTerminalModes(set func() error) error {
	for {
		if err := set(); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// terminalInput is what reads and decodes the terminal's input.
type terminalInput struct {
	reader interface {
		Cancel() bool
		Close() error
	}
	stopReading context.CancelFunc
	// done is closed once every goroutine of the reader has ended.
	done chan struct{}
}

// startTerminalInput reads console's input in goroutines of its own, so
// nothing the loop does can wait on the terminal. Events arrive on the
// returned channel, which closes when input ends: end of file, or stop.
// Events crossterm does not report (the replies to queries, the start and
// end of a paste) are not delivered.
func startTerminalInput(console uv.Console) (*terminalInput, terminalEvents, error) {
	reader, err := uv.NewCancelReader(console.Reader())
	if err != nil {
		return nil, nil, l10n.Errorf("read terminal input: %w", err)
	}
	ctx, stopReading := context.WithCancel(context.Background())
	var source io.Reader = reader
	// The decoder reads the Windows console's input records itself, and only
	// from the console reader it is given unwrapped.
	if runtime.GOOS != "windows" {
		source = &crosstermEscapeReader{r: reader}
	}
	decoder := uv.NewTerminalReader(source, console.Getenv("TERM"))
	// The Windows console reports mouse events through its own interface.
	mouse := uv.MouseModeMotion
	decoder.MouseMode = &mouse

	decoded := make(chan uv.Event)
	streamed := make(chan error, 1)
	go func() {
		streamed <- decoder.StreamEvents(ctx, decoded)
		close(decoded)
	}()

	events := make(chan terminalEvent, terminalEventBuffer)
	// send delivers an event unless input was stopped meanwhile.
	send := func(event terminalEvent) {
		select {
		case events <- event:
		case <-ctx.Done():
		}
	}
	// A window that changes size is reported as crossterm reports it.
	resized := make(chan os.Signal, 1)
	uv.NotifyWinch(resized)
	resizeStopped := make(chan struct{})
	resizeDone := make(chan struct{})
	go func() {
		defer close(resizeDone)
		for {
			select {
			case <-resizeStopped:
				return
			case <-ctx.Done():
				return
			case <-resized:
				width, height, err := console.GetSize()
				if err != nil {
					send(terminalEvent{err: l10n.Errorf("read the terminal size: %w", err)})
					return
				}
				send(terminalEvent{msg: tea.WindowSizeMsg{Width: width, Height: height}})
			}
		}
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		// The decoder's sends do not watch ctx, so every event is taken
		// until it has ended.
		for event := range decoded {
			if msg, ok := translateTerminalEvent(event); ok {
				send(terminalEvent{msg: msg})
			}
		}
		if err := <-streamed; err != nil && ctx.Err() == nil {
			send(terminalEvent{err: l10n.Errorf("read terminal input: %w", err)})
		}
		signal.Stop(resized)
		close(resizeStopped)
		<-resizeDone
		close(events)
	}()
	return &terminalInput{reader: reader, stopReading: stopReading, done: done}, events, nil
}

// kittyEscapeKey is the Escape key as the Kitty keyboard protocol reports it
// (CSI 27 u). The decoder reports it at once as the same Escape it reports
// for a lone ESC.
const kittyEscapeKey = "\x1b[27u"

// crosstermReadSize is how much crossterm reads from the terminal at a time
// (TTY_BUFFER_SIZE in crossterm 0.29's Unix event source). A read that fills
// it may have more input waiting behind it.
const crosstermReadSize = 1024

// What a terminal sends around a bracketed paste.
var (
	pasteStartMarker = []byte("\x1b[200~")
	pasteEndMarker   = []byte("\x1b[201~")
)

// crosstermEscapeReader is the terminal's input as the decoder reads it, with
// the ESC bytes that crossterm takes as the Escape key decided as crossterm
// decides them, read by read.
//
// crossterm parses each read as it arrives. An ESC followed by another ESC is
// Escape, and takes both; an ESC that ends a read with no more input waiting
// is Escape; what the terminal sends after either is reported after it.
// ultraviolet's decoder instead decodes ESC ESC as Alt and whatever the second
// ESC begins, and holds an ESC that ends a read for its escape timeout,
// decoding it together with whatever the next read brings meanwhile: Escape
// then Shift+Tab sent back to back arrived as Alt+Shift+Tab, and Escape twice
// as Alt+Escape. So the decoder is given those ESC bytes as the Kitty keyboard
// protocol's Escape, which it decodes at once and alone. An ESC that ends a
// read that filled its buffer is left to the decoder and the next read.
//
// Inside a bracketed paste an ESC is text, or the start of the end marker the
// next read may complete; crossterm holds a paste whole until its end marker
// arrives. So the paste markers are followed here.
type crosstermEscapeReader struct {
	r     io.Reader
	input [crosstermReadSize]byte
	// pasting is whether a paste has started and not yet ended.
	pasting bool
	// marked is how much of the next paste marker the input has ended with.
	marked int
}

// crosstermEscapeGrowth bounds what one read grows to. Each ESC pair becomes
// the five bytes of kittyEscapeKey, and so does a final ESC alone, which only
// a read short of crosstermReadSize ends with: five bytes for every two
// crosstermReadSize holds, at most.
const crosstermEscapeGrowth = crosstermReadSize / 2 * len(kittyEscapeKey)

func (e *crosstermEscapeReader) Read(p []byte) (int, error) {
	if len(p) < crosstermEscapeGrowth {
		return 0, io.ErrShortBuffer
	}
	n, err := e.r.Read(e.input[:])
	read := e.input[:n]
	more := n == len(e.input)
	given := p[:0]
	for i := 0; i < len(read); i++ {
		if read[i] == ansi.ESC && !e.pasting {
			pair := i+1 < len(read) && read[i+1] == ansi.ESC
			if pair || (i+1 == len(read) && !more) {
				given = append(given, kittyEscapeKey...)
				if pair {
					i++
				}
				// The ESC is a key, not the start of a paste marker.
				e.marked = 0
				continue
			}
		}
		given = append(given, read[i])
		e.followPaste(read[i])
	}
	return len(given), err
}

// followPaste advances the paste marker the input may be in the middle of by
// b, and starts or ends the paste the marker completes.
func (e *crosstermEscapeReader) followPaste(b byte) {
	marker := pasteStartMarker
	if e.pasting {
		marker = pasteEndMarker
	}
	switch {
	case b == marker[e.marked]:
		e.marked++
		if e.marked == len(marker) {
			e.pasting = !e.pasting
			e.marked = 0
		}
	case b == marker[0]:
		// The markers hold no other ESC, so an ESC begins one afresh.
		e.marked = 1
	default:
		e.marked = 0
	}
}

// stop ends the reading, and waits for it to end. Stopping again, or a guard
// that never read, does nothing.
func (i *terminalInput) stop() {
	if i == nil {
		return
	}
	i.stopReading()
	i.reader.Cancel()
	select {
	case <-i.done:
		if err := i.reader.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			slog.Warn("could not close the terminal input reader", "error", err)
		}
	case <-time.After(terminalInputStopWait):
		// The read did not stop, so the reader is left open under it.
		slog.Warn("the terminal input reader did not stop")
	}
}

// translateTerminalEvent is the Bubble Tea message for a decoded input event
// (what tea.Program does with each one), and false for the events crossterm
// never reports: the replies to the terminal queries and the start and end
// of a bracketed paste, whose text arrives as one paste.
func translateTerminalEvent(event uv.Event) (tea.Msg, bool) {
	switch event := event.(type) {
	case uv.KeyPressEvent:
		return tea.KeyPressMsg(event), true
	case uv.KeyReleaseEvent:
		return tea.KeyReleaseMsg(event), true
	case uv.MouseClickEvent:
		return tea.MouseClickMsg(event), true
	case uv.MouseReleaseEvent:
		return tea.MouseReleaseMsg(event), true
	case uv.MouseWheelEvent:
		return tea.MouseWheelMsg(event), true
	case uv.MouseMotionEvent:
		return tea.MouseMotionMsg(event), true
	case uv.PasteEvent:
		return tea.PasteMsg(event), true
	case uv.FocusEvent:
		return tea.FocusMsg(event), true
	case uv.BlurEvent:
		return tea.BlurMsg(event), true
	case uv.WindowSizeEvent:
		return tea.WindowSizeMsg(event), true
	}
	return nil, false
}
