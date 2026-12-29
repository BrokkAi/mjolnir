//go:build unix

// Tests of the terminal guard (mj-cli/src/main.rs's TerminalGuard and the
// crossterm EventStream beside it) on a real pseudo-terminal. Rust covers
// it through mj-cli/tests/termination_pty.rs, which needs a daemon; the guard
// itself is checked here against what a terminal receives and what the
// terminal's tty driver does.

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/charmbracelet/x/vt"
	"github.com/charmbracelet/x/xpty"
	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// What the guard asks a terminal on entry, and what the fake terminal here
// answers: a white background and device attributes, and any keyboard
// replies before device attributes.
const (
	fakeBackgroundQuery  = "\x1b]11;?\x1b\\\x1b[c"
	fakeBackgroundAnswer = "\x1b]11;rgb:ffff/ffff/ffff\x1b\\\x1b[?1;2c"
	fakeKeyboardQuery    = "\x1b[?u\x1b[?4m\x1b[c"
	fakeKittyReply       = "\x1b[?1u"
	fakeDevicesAnswer    = "\x1b[?1;2c"
)

// fakeTerminal is a pseudo-terminal with a terminal emulator on its master
// side: what the program writes to the slave is what an emulator shows, and
// what the test writes to the master is what a person typed.
type fakeTerminal struct {
	t             *testing.T
	pty           *xpty.UnixPty
	console       uv.Console
	keyboardReply string

	mu       sync.Mutex
	output   bytes.Buffer
	answered int
	// unanswered is a query this terminal ignores, if any.
	unanswered string
	screen     *vt.Emulator
	events     []string
}

func newFakeTerminal(t *testing.T, columns, rows int, keyboardReply string) *fakeTerminal {
	t.Helper()
	pty, err := xpty.NewUnixPty(columns, rows)
	if err != nil {
		t.Fatalf("open a pseudo-terminal: %v", err)
	}
	terminal := &fakeTerminal{
		t:             t,
		pty:           pty,
		console:       uv.NewConsole(pty.Slave(), pty.Slave(), []string{"TERM=xterm-256color"}),
		keyboardReply: keyboardReply,
		screen:        vt.NewEmulator(columns, rows),
	}
	record := func(kind string) func(ansi.Mode) {
		return func(mode ansi.Mode) {
			switch mode := mode.(type) {
			case ansi.DECMode:
				terminal.events = append(terminal.events, fmt.Sprintf("%s ?%d", kind, int(mode)))
			default:
				terminal.events = append(terminal.events, fmt.Sprintf("%s %v", kind, mode))
			}
		}
	}
	terminal.screen.SetCallbacks(vt.Callbacks{
		EnableMode:  record("set"),
		DisableMode: record("reset"),
		Title:       func(title string) { terminal.events = append(terminal.events, fmt.Sprintf("title %q", title)) },
		Bell:        func() { terminal.events = append(terminal.events, "bell") },
		AltScreen:   func(on bool) { terminal.events = append(terminal.events, fmt.Sprintf("altscreen %v", on)) },
		CursorVisibility: func(visible bool) {
			terminal.events = append(terminal.events, fmt.Sprintf("cursor visible %v", visible))
		},
	})
	go terminal.serve()
	t.Cleanup(func() { _ = pty.Close() })
	return terminal
}

// serve reads what the program writes, shows it, and answers its queries.
func (f *fakeTerminal) serve() {
	chunk := make([]byte, 4096)
	for {
		n, err := f.pty.Master().Read(chunk)
		if n > 0 {
			f.mu.Lock()
			f.output.Write(chunk[:n])
			// The emulator would answer the queries on a pipe nobody reads,
			// and the answers that matter are this terminal's.
			shown := chunk[:n]
			for _, query := range []string{fakeBackgroundQuery, ansi.RequestKittyKeyboard, ansi.QueryModifyOtherKeys, ansi.RequestPrimaryDeviceAttributes} {
				shown = bytes.ReplaceAll(shown, []byte(query), nil)
			}
			_, _ = f.screen.Write(shown)
			var answers []string
			for {
				pending := f.output.Bytes()[f.answered:]
				background := bytes.Index(pending, []byte(fakeBackgroundQuery))
				keyboard := bytes.Index(pending, []byte(fakeKeyboardQuery))
				switch {
				case background >= 0 && (keyboard < 0 || background < keyboard):
					f.answered += background + len(fakeBackgroundQuery)
					answers = append(answers, f.unlessIgnored(fakeBackgroundQuery, fakeBackgroundAnswer))
					continue
				case keyboard >= 0:
					f.answered += keyboard + len(fakeKeyboardQuery)
					answers = append(answers, f.unlessIgnored(fakeKeyboardQuery, f.keyboardReply+fakeDevicesAnswer))
					continue
				}
				break
			}
			f.mu.Unlock()
			for _, answer := range answers {
				if answer == "" {
					continue
				}
				if _, err := f.pty.Master().WriteString(answer); err != nil {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// unlessIgnored is answer, or nothing when query is the one this terminal
// ignores. The caller holds mu.
func (f *fakeTerminal) unlessIgnored(query, answer string) string {
	if query == f.unanswered {
		return ""
	}
	return answer
}

// written is everything the program has written so far.
func (f *fakeTerminal) written() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.output.String()
}

// waitWritten waits until what the program has written satisfies enough.
func (f *fakeTerminal) waitWritten(what string, enough func(written string) bool) string {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		written := f.written()
		if enough(written) {
			return written
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("waiting for %s; the program wrote %q", what, written)
		}
		time.Sleep(time.Millisecond)
	}
}

// typed is what a person at this terminal types.
func (f *fakeTerminal) typed(text string) {
	f.t.Helper()
	if _, err := f.pty.Master().WriteString(text); err != nil {
		f.t.Fatalf("type %q: %v", text, err)
	}
}

// resize is the person dragging the window to a new size.
func (f *fakeTerminal) resize(columns, rows int) {
	f.t.Helper()
	if err := f.pty.Resize(columns, rows); err != nil {
		f.t.Fatalf("resize the pseudo-terminal: %v", err)
	}
	f.mu.Lock()
	f.screen.Resize(columns, rows)
	f.mu.Unlock()
}

// modeEvents is what the emulator saw changing, in order.
func (f *fakeTerminal) modeEvents() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

// state is the slave's termios, as text.
func (f *fakeTerminal) state() string {
	f.t.Helper()
	state, err := term.GetState(f.pty.Slave().Fd())
	if err != nil {
		f.t.Fatalf("read the terminal's modes: %v", err)
	}
	return fmt.Sprintf("%+v", *state)
}

// askFakeBackground asks for the background each time.
func askFakeBackground(ctx context.Context, guard *terminalGuard) {
	queryTerminalBackground(ctx, guard)
}

// askNothing leaves the background question out.
func askNothing(context.Context, *terminalGuard) {}

// enterGuard takes the terminal as the dashboard does, asking for the
// background each time (the process-wide answer would skip the question after
// the first test).
func (f *fakeTerminal) enterGuard() *terminalGuard {
	f.t.Helper()
	guard := &terminalGuard{console: f.console}
	if err := guard.enter(context.Background(), askFakeBackground); err != nil {
		f.t.Fatalf("enter the terminal: %v", err)
	}
	f.t.Cleanup(guard.close)
	return guard
}

// nextEvent is the next event the loop would be given.
func nextEvent(t *testing.T, events terminalEvents) terminalEvent {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok {
			t.Fatal("the terminal input ended")
		}
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("no terminal event arrived")
	}
	return terminalEvent{}
}

const (
	// Screen, mouse, and paste modes the guard takes and restores. Kitty
	// keyboard enhancement is pushed after wantEnterModes so it lands on the
	// alternate screen's own stack and popped before wantLeaveModes.
	wantEnterModes = "\x1b[?1049h" +
		"\x1b[?1000h\x1b[?1002h\x1b[?1003h\x1b[?1015h\x1b[?1006h" +
		"\x1b[?2004h"
	wantLeaveModes = "\x1b[?2004l" +
		"\x1b[?1006l\x1b[?1015l\x1b[?1003l\x1b[?1002l\x1b[?1000l" +
		"\x1b[?1049l"
)

func TestTheGuardEntersAndLeavesAsCrosstermDoes(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
	cooked := terminal.state()
	guard := terminal.enterGuard()
	if terminal.state() == cooked {
		t.Fatal("the terminal is not in raw mode")
	}
	entered := fakeBackgroundQuery + fakeKeyboardQuery + wantEnterModes + "\x1b[>1u"
	if written := terminal.waitWritten("the terminal modes", func(w string) bool { return len(w) >= len(entered) }); written != entered {
		t.Fatalf("entering wrote %q, want %q", written, entered)
	}
	if err := guard.setTitle("Mjolnir"); err != nil {
		t.Fatal(err)
	}
	guard.close()
	left := entered + "\x1b]0;Mjolnir\x07" + "\x1b]0;\x07" + "\x1b[<1u" + wantLeaveModes + "\x1b[?25h"
	if written := terminal.waitWritten("the restored modes", func(w string) bool { return len(w) >= len(left) }); written != left {
		t.Fatalf("leaving wrote %q, want %q", written, left)
	}
	if got := terminal.state(); got != cooked {
		t.Fatalf("the terminal is not back in its own modes:\n got %s\nwant %s", got, cooked)
	}
	// Closing again, as the dashboard's several exit paths do, writes
	// nothing more.
	guard.close()
	time.Sleep(50 * time.Millisecond)
	if written := terminal.written(); written != left {
		t.Fatalf("a second close wrote %q", strings.TrimPrefix(written, left))
	}
	// Notices are the guard's while it holds the terminal, and stderr's
	// again after.
	claimTerminalNotices().Close()
}

func TestGuardNegotiatesAndRestoresKeyboardMode(t *testing.T) {
	for _, test := range []struct{ name, reply, enable, restore string }{
		{"DA1 only", "", "", ""},
		{"Kitty preferred", "\x1b[?0u\x1b[>4;1m", "\x1b[>1u", "\x1b[<1u"},
		{"level zero", "\x1b[>4;0m", "\x1b[>4;2m", "\x1b[>4;0m"},
		{"level one", "\x1b[>4;1m", "\x1b[>4;2m", "\x1b[>4;1m"},
		{"already enabled", "\x1b[>4;2m", "", ""},
		{"unknown level", "\x1b[>4;3m", "", ""},
		{"malformed reply", "\x1b[>4;1;0m", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			terminal := newFakeTerminal(t, 80, 24, test.reply)
			guard := terminal.enterGuard()
			guard.close()
			want := fakeBackgroundQuery + fakeKeyboardQuery + wantEnterModes + test.enable + test.restore + wantLeaveModes + "\x1b[?25h"
			written := terminal.waitWritten("the restored modes", func(w string) bool { return strings.HasSuffix(w, "\x1b[?25h") })
			if written != want {
				t.Fatalf("the session wrote %q, want %q", written, want)
			}
		})
	}
}

// A terminal that cannot be written to must not be left half taken.
func TestAFailedEntryRestoresRawModeAndReleasesTheNotices(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
	cooked := terminal.state()
	// The program's output has nowhere to go.
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := readEnd.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writeEnd.Close() })
	console := uv.NewConsole(terminal.pty.Slave(), writeEnd, []string{"TERM=xterm-256color"})
	guard := &terminalGuard{console: console}
	if err := guard.enter(context.Background(), askNothing); err == nil {
		guard.close()
		t.Fatal("entering a terminal that cannot be written to succeeded")
	}
	if got := terminal.state(); got != cooked {
		t.Fatalf("the terminal was left in raw mode:\n got %s\nwant %s", got, cooked)
	}
	claimTerminalNotices().Close()
}

func TestInputReachesTheLoopAsCrosstermReportsIt(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
	guard := terminal.enterGuard()
	events, err := guard.startInput()
	if err != nil {
		t.Fatal(err)
	}
	keyPress := func(want string) {
		t.Helper()
		event := nextEvent(t, events)
		if event.err != nil {
			t.Fatalf("input failed: %v", event.err)
		}
		if got := fmt.Sprintf("%T %v", event.msg, event.msg); got != want {
			t.Fatalf("event %s, want %s", got, want)
		}
	}
	// Keys: text, Ctrl+C, Tab and, as the Kitty protocol reports them,
	// Ctrl+I and Escape.
	terminal.typed("a")
	keyPress("tea.KeyPressMsg a")
	terminal.typed("\x03")
	keyPress("tea.KeyPressMsg ctrl+c")
	terminal.typed("\t")
	keyPress("tea.KeyPressMsg tab")
	terminal.typed("\x1b[105;5u")
	keyPress("tea.KeyPressMsg ctrl+i")
	terminal.typed("\x1b[27u")
	keyPress("tea.KeyPressMsg esc")
	// The mouse, in the SGR encoding: columns and rows count from zero.
	terminal.typed("\x1b[<0;10;5M")
	click, ok := nextEvent(t, events).msg.(tea.MouseClickMsg)
	if !ok || click.X != 9 || click.Y != 4 || click.Button != tea.MouseLeft {
		t.Fatalf("click = %#v", click)
	}
	terminal.typed("\x1b[<32;11;5M")
	drag, ok := nextEvent(t, events).msg.(tea.MouseMotionMsg)
	if !ok || drag.X != 10 || drag.Y != 4 || drag.Button != tea.MouseLeft {
		t.Fatalf("drag = %#v", drag)
	}
	terminal.typed("\x1b[<0;11;5m")
	release, ok := nextEvent(t, events).msg.(tea.MouseReleaseMsg)
	if !ok || release.X != 10 || release.Y != 4 {
		t.Fatalf("release = %#v", release)
	}
	terminal.typed("\x1b[<64;1;1M")
	wheel, ok := nextEvent(t, events).msg.(tea.MouseWheelMsg)
	if !ok || wheel.Button != tea.MouseWheelUp {
		t.Fatalf("wheel = %#v", wheel)
	}
	// Replies to queries are not input, and neither are the markers of a
	// paste: a paste is one event, however long it is.
	terminal.typed("\x1b[?62;c\x1b]11;rgb:0000/0000/0000\x07\x1b[?1u")
	pasted := strings.Repeat("a line of pasted text\n", 6000)
	if len(pasted) <= 64*1024 {
		t.Fatalf("the paste is only %d bytes", len(pasted))
	}
	// The paste is larger than the pipe, so it is typed while this goroutine
	// reads; only the test goroutine may fail the test.
	typedPaste := make(chan error, 1)
	go func() {
		_, err := terminal.pty.Master().WriteString("\x1b[200~" + pasted + "\x1b[201~")
		typedPaste <- err
	}()
	paste, ok := nextEvent(t, events).msg.(tea.PasteMsg)
	if err := <-typedPaste; err != nil {
		t.Fatalf("type the paste: %v", err)
	}
	if !ok || paste.Content != pasted {
		t.Fatalf("paste of %d bytes arrived as %#v", len(pasted), ok)
	}
	terminal.typed("z")
	keyPress("tea.KeyPressMsg z")
	// A window that changes size is reported with its new size.
	terminal.resize(100, 30)
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	size, ok := nextEvent(t, events).msg.(tea.WindowSizeMsg)
	if !ok || size.Width != 100 || size.Height != 30 {
		t.Fatalf("resize = %#v", size)
	}
	guard.close()
	// Input ends with the guard.
	select {
	case event, ok := <-events:
		if ok {
			t.Fatalf("an event arrived after close: %#v", event)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the input did not end when the terminal was given back")
	}
}

func TestComposerAcceptsModifiedEnterNewlinesFromTerminalInput(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
	guard := terminal.enterGuard()
	events, err := guard.startInput()
	if err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	composer := standbyComposer("session", &config)
	sendKey := func(raw string) tea.KeyPressMsg {
		t.Helper()
		terminal.typed(raw)
		event := nextEvent(t, events)
		if event.err != nil {
			t.Fatalf("input for %q failed: %v", raw, event.err)
		}
		press, ok := event.msg.(tea.KeyPressMsg)
		if !ok {
			t.Fatalf("event for %q = %T %#v, want KeyPressMsg", raw, event.msg, event.msg)
		}
		return press
	}
	for _, step := range []struct {
		name  string
		label string
		raw   string
	}{
		{"Kitty Shift+Enter", "a", "\x1b[13;2u"},
		{"Kitty Ctrl+Enter", "b", "\x1b[13;5u"},
		{"Kitty Ctrl+Shift+Enter", "c", "\x1b[13;6u"},
		{"modifyOtherKeys Shift+Enter", "d", "\x1b[27;2;13~"},
		{"modifyOtherKeys Ctrl+Enter", "e", "\x1b[27;5;13~"},
		{"legacy LF", "f", "\n"},
		{"Alt+Enter", "g", "\x1b\r"},
		{"Kitty keypad Ctrl+Enter", "h", "\x1b[57414;5u"},
	} {
		composer.HandleKey(sendKey(step.label))
		if action := composer.HandleKey(sendKey(step.raw)); action != (chat.ChatActionNone{}) {
			t.Fatalf("%s (%q) returned %#v, want ChatActionNone", step.name, step.raw, action)
		}
	}
	composer.HandleKey(sendKey("i"))
	got, ok := composer.HandleKey(sendKey("\r")).(chat.ChatActionPrompt)
	if !ok {
		t.Fatalf("plain Enter did not submit composer draft")
	}
	const want = "a\nb\nc\nd\ne\nf\ng\nh\ni"
	if got.Text != want {
		t.Fatalf("submitted text = %q, want %q", got.Text, want)
	}
	// Single-line quick replies keep Ctrl+Enter available for the host's Send binding.
	singleLine := standbyComposer("quick-reply", &config)
	if result := singleLine.HandleSingleLinePromptKey(sendKey("\x1b[13;5u")); result.Consumed || result.Action != nil {
		t.Fatalf("single-line Ctrl+Enter = %#v, want ignored", result)
	}
	guard.close()
}

// Each series of terminal writes, each write taken by a read of its own (as
// tmux delivers `send-keys Escape` and then `send-keys BTab`), arrives as the
// events crossterm 0.29 reports for it (checked against crossterm in tmux).
//
// Hard-won: #1896: an Escape followed at once by another key or a mouse report was decoded together with it.
func TestEscapesReachTheLoopAsCrosstermReportsThem(t *testing.T) {
	// A pipe holds a write for the reader as soon as the write returns (a
	// pseudo-terminal hands it over later), so the test can tell when the
	// reader has taken one write before it makes the next.
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = readEnd.Close()
		_ = writeEnd.Close()
	})
	fd := int(readEnd.Fd())
	input, events, err := startTerminalInput(uv.NewConsole(readEnd, writeEnd, []string{"TERM=xterm-256color"}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(input.stop)
	// write makes one write and returns once the reader has taken it.
	write := func(data string) {
		t.Helper()
		if _, err := writeEnd.WriteString(data); err != nil {
			t.Fatalf("write %q: %v", data, err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			var unread unix.FdSet
			unread.Set(fd)
			ready, err := unix.Select(fd+1, &unread, nil, nil, &unix.Timeval{})
			if err != nil && !errors.Is(err, unix.EINTR) {
				t.Fatalf("ask whether %q was read: %v", data, err)
			}
			if err == nil && ready == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%q was never read", data)
			}
			time.Sleep(100 * time.Microsecond)
		}
	}
	describe := func(msg tea.Msg) string {
		switch msg := msg.(type) {
		case tea.KeyPressMsg:
			return msg.String()
		case tea.MouseClickMsg:
			return fmt.Sprintf("click %v at %d,%d", msg.Button, msg.X, msg.Y)
		}
		return fmt.Sprintf("%T %v", msg, msg)
	}
	for _, series := range []struct {
		writes []string
		want   []string
	}{
		// An ESC that ends a read is Escape, whatever the next read brings.
		{[]string{"\x1b", "\x1b[Z"}, []string{"esc", "shift+tab"}},
		{[]string{"\x1b", "\x1b"}, []string{"esc", "esc"}},
		{[]string{"\x1b", "\x1b[<0;10;5M"}, []string{"esc", "click left at 9,4"}},
		{[]string{"\x1b", "a"}, []string{"esc", "a"}},
		{[]string{"a\x1b", "b"}, []string{"a", "esc", "b"}},
		// Within a read, ESC ESC is Escape and takes both, so what the
		// second ESC began arrives as text; an ESC before a key is Alt.
		{[]string{"\x1b\x1b[Z"}, []string{"esc", "[", "Z"}},
		{[]string{"\x1b\x1b"}, []string{"esc"}},
		{[]string{"\x1b\x1b[<0;10;5M"}, []string{"esc", "[", "<", "0", ";", "1", "0", ";", "5", "M"}},
		{[]string{"\x1ba"}, []string{"alt+a"}},
		// The next key is the next event: no series left an event behind.
		{[]string{"z"}, []string{"z"}},
	} {
		for _, data := range series.writes {
			write(data)
		}
		var got []string
		for _, want := range series.want {
			event := nextEvent(t, events)
			if event.err != nil {
				t.Fatalf("input failed: %v", event.err)
			}
			got = append(got, describe(event.msg))
			if got[len(got)-1] != want {
				t.Fatalf("writes %q arrived as %q, want %q", series.writes, got, series.want)
			}
		}
	}
}

// Hard-won: #2332: Ctrl+Shift+C, which copies in many terminals, counted as Ctrl-C and ended a quit that was still saving.
func TestOnlyCtrlCAloneIsAnInterrupt(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
	events, err := terminal.enterGuard().startInput()
	if err != nil {
		t.Fatal(err)
	}
	// The Kitty protocol sends one more than the sum of Shift 1, Alt 2,
	// Ctrl 4, Super 8, Caps Lock 64 and Num Lock 128.
	for _, key := range []struct {
		sent      string
		interrupt bool
	}{
		{"\x03", true},
		{"\x1b[99;5u", true},
		{"\x1b[99;69u", true},
		{"\x1b[99;133u", true},
		{"\x1b[99;197u", true},
		{"\x1b[99;6u", false},
		{"\x1b[99;70u", false},
		{"\x1b[99;7u", false},
		{"\x1b\x03", false},
		{"\x1b[99;13u", false},
	} {
		terminal.typed(key.sent)
		event := nextEvent(t, events)
		if event.err != nil {
			t.Fatal(event.err)
		}
		if got := isInterrupt(event.msg); got != key.interrupt {
			t.Errorf("%q arrived as %v; interrupt = %t, want %t", key.sent, event.msg, got, key.interrupt)
		}
	}
}

// chunkedInput is a terminal whose reads return these chunks, one per read.
type chunkedInput []string

func (c *chunkedInput) Read(p []byte) (int, error) {
	if len(*c) == 0 {
		return 0, io.EOF
	}
	n := copy(p, (*c)[0])
	(*c)[0] = (*c)[0][n:]
	if (*c)[0] == "" {
		*c = (*c)[1:]
	}
	return n, nil
}

// Inside a paste ESC bytes are the paste's text, or the start of its end
// marker, and the decoder must be given them unchanged; crossterm reports
// these reads as one paste and then Escape. The decoder itself holds an ESC
// that ends a read only for its escape timeout, so this is checked at what it
// is given.
func TestEscapesInsideAPasteAreLeftToThePaste(t *testing.T) {
	// The start marker split across reads, ESC ESC in the text, the end
	// marker split right after its ESC, and an Escape after the paste.
	reads := chunkedInput{"\x1b[20", "0~te\x1b\x1bxt\x1b", "[201~\x1b"}
	source := &crosstermEscapeReader{r: &reads}
	var given []string
	buffer := make([]byte, 4096)
	for {
		n, err := source.Read(buffer)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		given = append(given, string(buffer[:n]))
	}
	if want := []string{"\x1b[20", "0~te\x1b\x1bxt\x1b", "[201~" + kittyEscapeKey}; !slices.Equal(given, want) {
		t.Fatalf("the decoder was given %q, want %q", given, want)
	}
}

// The loop may not read for a long time; the terminal must still be given
// back, and what is typed meanwhile must not be taken from the shell that
// follows.
func TestTheGuardIsGivenBackWhileTheLoopIsNotReading(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
	cooked := terminal.state()
	guard := terminal.enterGuard()
	if _, err := guard.startInput(); err != nil {
		t.Fatal(err)
	}
	flood := strings.Repeat("x", 256*1024)
	flooded := make(chan struct{})
	go func() {
		defer close(flooded)
		// Fails once the pseudo-terminal is closed at the end of the test.
		_, _ = terminal.pty.Master().WriteString(flood)
	}()
	// The reader fills what it may hold and waits.
	time.Sleep(200 * time.Millisecond)
	started := time.Now()
	guard.close()
	if took := time.Since(started); took >= terminalInputStopWait {
		t.Fatalf("closing took %v", took)
	}
	select {
	case <-guard.input.done:
	default:
		t.Fatal("the input reader still runs after the terminal was given back")
	}
	if got := terminal.state(); got != cooked {
		t.Fatalf("the terminal is not back in its own modes:\n got %s\nwant %s", got, cooked)
	}
}

// busyLoop draws frames that differ in every cell, one after another, until
// stopping is set.
type busyLoop struct {
	// rendered counts the frames made, and frames those also written.
	rendered atomic.Int64
	frames   atomic.Int64
	stopping atomic.Bool
	stopped  chan struct{}
}

func startBusyLoop(t *testing.T, guard *terminalGuard) *busyLoop {
	loop := &busyLoop{stopped: make(chan struct{})}
	go func() {
		defer close(loop.stopped)
		for !loop.stopping.Load() {
			letter := string(rune('a' + loop.frames.Load()%26))
			if err := guard.draw(func(frame *chat.Frame) {
				bounds := frame.Buffer().Bounds()
				for y := range bounds.Dy() {
					for x := range bounds.Dx() {
						frame.Buffer().SetCell(x, y, uv.NewCell(ansi.WcWidth, letter))
					}
				}
				loop.rendered.Add(1)
			}); err != nil {
				t.Errorf("draw: %v", err)
				return
			}
			loop.frames.Add(1)
		}
	}()
	return loop
}

// waitFrames waits until the loop has drawn count more frames.
func (l *busyLoop) waitFrames(t *testing.T, count int64) {
	t.Helper()
	want := l.frames.Load() + count
	for deadline := time.Now().Add(10 * time.Second); l.frames.Load() < want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the loop drew %d frames, want %d", l.frames.Load(), want)
		}
	}
}

// waitStopped waits until the loop has ended.
func (l *busyLoop) waitStopped(t *testing.T) {
	t.Helper()
	select {
	case <-l.stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("the loop did not stop")
	}
}

// enterGuardForExit is enterGuard for a test that ends the guard with
// closeForExit, which leaves it locked.
func (f *fakeTerminal) enterGuardForExit() *terminalGuard {
	f.t.Helper()
	guard := &terminalGuard{console: f.console}
	if err := guard.enter(context.Background(), askNothing); err != nil {
		f.t.Fatalf("enter the terminal: %v", err)
	}
	return guard
}

// A forced exit restores the terminal while the loop is still drawing.
func TestNothingIsDrawnAfterAForcedExitRestoresTheTerminal(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, "\x1b[>4;1m")
	cooked := terminal.state()
	guard := terminal.enterGuardForExit()
	loop := startBusyLoop(t, guard)
	loop.waitFrames(t, 20)
	guard.closeForExit()
	if got := terminal.state(); got != cooked {
		t.Errorf("the terminal is not back in its own modes:\n got %s\nwant %s", got, cooked)
	}
	// The process would end here. In the test the loop has to end instead, so
	// give it the lock: it still may not draw.
	guard.mu.Unlock()
	loop.waitFrames(t, 20)
	loop.stopping.Store(true)
	loop.waitStopped(t)
	const left = "\x1b[>4;1m" + wantLeaveModes + "\x1b[?25h"
	written := terminal.waitWritten("the restored modes", func(w string) bool { return strings.Contains(w, left) })
	if !strings.HasSuffix(written, endSynchronizedUpdate+left) {
		t.Fatalf("the restore was not the last thing written, after a whole frame: %q", written[max(0, len(written)-200):])
	}
}

// A second signal can force the exit while the terminal is only partly taken:
// here in raw mode with a question unanswered. The exit undoes that much, and
// the entry it interrupted takes nothing more.
func TestAForcedExitWhileTheTerminalIsBeingTakenUndoesOnlyWhatWasTaken(t *testing.T) {
	for _, test := range []struct{ name, unanswered, written string }{
		{"background", fakeBackgroundQuery, fakeBackgroundQuery},
		{"keyboard", fakeKeyboardQuery, fakeBackgroundQuery + fakeKeyboardQuery},
	} {
		t.Run(test.name, func(t *testing.T) {
			terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
			terminal.mu.Lock()
			terminal.unanswered = test.unanswered
			terminal.mu.Unlock()
			cooked := terminal.state()
			guard := &terminalGuard{console: terminal.console}
			termination, terminate := context.WithCancel(context.Background())
			defer terminate()
			entered := make(chan error, 1)
			go func() { entered <- guard.enter(termination, askFakeBackground) }()
			terminal.waitWritten("the question", func(w string) bool { return strings.HasSuffix(w, test.unanswered) })
			if terminal.state() == cooked {
				t.Fatal("the terminal is not in raw mode")
			}
			guard.closeForExit()
			if got := terminal.state(); got != cooked {
				t.Errorf("the terminal is not back in its own modes:\n got %s\nwant %s", got, cooked)
			}
			// The process would end here. In the test the entry goes on, so
			// give it the lock.
			terminate()
			guard.mu.Unlock()
			select {
			case err := <-entered:
				if !errors.Is(err, errTerminalEntryInterrupted) {
					t.Errorf("the entry ended with %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the entry did not end")
			}
			if got := terminal.state(); got != cooked {
				t.Errorf("the entry changed the restored modes:\n got %s\nwant %s", got, cooked)
			}
			if written := terminal.written(); written != test.written {
				t.Errorf("the terminal was sent %q, want %q", written, test.written)
			}
			claimTerminalNotices().Close()
		})
	}
}

// Ctrl-C ends the entry wherever it lands among the bytes of the terminal's
// answers, and queued repeats of it end nothing more.
func TestCtrlCTypedDuringTheQuestionsEndsTheEntry(t *testing.T) {
	for _, test := range []struct{ name, unanswered, typed string }{
		{"alone at the background question", fakeBackgroundQuery, "\x03"},
		{"alone at the keyboard question", fakeKeyboardQuery, "\x03"},
		{"inside a color reply", fakeBackgroundQuery, "\x1b]11;rgb:ff\x03"},
		{"inside a device attributes reply", fakeBackgroundQuery, "\x1b[?1;\x03"},
		{"before a whole answer", fakeBackgroundQuery, "\x03" + fakeBackgroundAnswer},
		// The keyboard question reads what the background question left.
		{"after a whole answer", fakeBackgroundQuery, fakeBackgroundAnswer + "\x03"},
		{"after Escape", fakeBackgroundQuery, "\x1b\x03"},
		{"twice", fakeBackgroundQuery, "\x03\x03"},
		// An earlier program may have left the Kitty protocol on.
		{"Kitty at the background question", fakeBackgroundQuery, "\x1b[99;5u"},
		{"Kitty at the keyboard question", fakeKeyboardQuery, "\x1b[99;5u"},
	} {
		t.Run(test.name, func(t *testing.T) {
			terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
			terminal.mu.Lock()
			terminal.unanswered = test.unanswered
			terminal.mu.Unlock()
			cooked := terminal.state()
			termination, interrupt := context.WithCancel(context.Background())
			defer interrupt()
			guard := &terminalGuard{console: terminal.console, interrupt: interrupt}
			entered := make(chan error, 1)
			go func() {
				_, err := guard.enterAndStartInput(termination, askFakeBackground)
				entered <- err
			}()
			terminal.waitWritten("the question", func(w string) bool { return strings.HasSuffix(w, test.unanswered) })
			terminal.typed(test.typed)
			select {
			case err := <-entered:
				if !errors.Is(err, errTerminalEntryInterrupted) {
					guard.close()
					t.Fatalf("the entry ended with %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the entry did not end")
			}
			if got := terminal.state(); got != cooked {
				t.Errorf("the terminal is not back in its own modes:\n got %s\nwant %s", got, cooked)
			}
			if written := terminal.written(); strings.Contains(written, enterAlternateScreen) {
				t.Errorf("the interrupted entry took the screen: %q", written)
			}
			claimTerminalNotices().Close()
		})
	}
}

// Other keys that the Kitty protocol reports with Ctrl and C, or with the same
// final byte, do not end the entry.
func TestKeysLikeCtrlCDuringTheQuestionsDoNotEndTheEntry(t *testing.T) {
	for _, test := range []struct{ name, typed string }{
		{"Ctrl+Shift+C", "\x1b[99;6u"},
		{"the release of Ctrl-C", "\x1b[99;5:3u"},
		{"a letter u", "u"},
	} {
		t.Run(test.name, func(t *testing.T) {
			terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
			terminal.mu.Lock()
			terminal.unanswered = fakeBackgroundQuery
			terminal.mu.Unlock()
			interrupted := false
			guard := &terminalGuard{console: terminal.console, interrupt: func() { interrupted = true }}
			t.Cleanup(guard.close)
			entered := make(chan error, 1)
			go func() { entered <- guard.enter(context.Background(), askFakeBackground) }()
			terminal.waitWritten("the question", func(w string) bool { return strings.HasSuffix(w, fakeBackgroundQuery) })
			// The answer follows the key, so the question ends without a wait.
			terminal.typed(test.typed + fakeBackgroundAnswer)
			select {
			case err := <-entered:
				if err != nil {
					t.Fatalf("the entry ended with %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the entry did not end")
			}
			if interrupted {
				t.Fatalf("%q counted as Ctrl-C", test.typed)
			}
		})
	}
}

// stuckConsole is a console whose terminal accepts no output from the first
// write that holds stuckAt until released.
type stuckConsole struct {
	uv.Console
	stuckAt  string
	once     sync.Once
	stuck    chan struct{}
	released chan struct{}
}

func (c *stuckConsole) Writer() io.Writer { return c }

func (c *stuckConsole) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(c.stuckAt)) {
		c.once.Do(func() {
			close(c.stuck)
			<-c.released
		})
	}
	return c.Console.Writer().Write(p)
}

// The first signal must end the entry even when it is blocked in a write, and
// the entry must take nothing more once the write ends.
func TestASignalEndsAnEntryWhoseWriteIsBlocked(t *testing.T) {
	const questions = fakeBackgroundQuery + fakeKeyboardQuery
	for _, test := range []struct{ name, stuckAt, written string }{
		{"background", fakeBackgroundQuery, fakeBackgroundQuery},
		{"keyboard", fakeKeyboardQuery, questions},
		// The modes were on their way, so they are undone.
		{"screen", enterAlternateScreen, questions + wantEnterModes + wantLeaveModes + "\x1b[?25h"},
		{"keyboard push", keyboardEnhancementPush, questions + wantEnterModes + "\x1b[>1u" + "\x1b[<1u" + wantLeaveModes + "\x1b[?25h"},
	} {
		t.Run(test.name, func(t *testing.T) {
			terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
			// An answer that comes after the exit would be echoed.
			terminal.mu.Lock()
			terminal.unanswered = test.stuckAt
			terminal.mu.Unlock()
			cooked := terminal.state()
			console := &stuckConsole{Console: terminal.console, stuckAt: test.stuckAt, stuck: make(chan struct{}), released: make(chan struct{})}
			release := sync.OnceFunc(func() { close(console.released) })
			defer release()
			guard := &terminalGuard{console: console}
			termination, terminate := context.WithCancel(context.Background())
			defer terminate()
			returned := make(chan error, 1)
			go func() {
				_, err := guard.enterAndStartInput(termination, askFakeBackground)
				returned <- err
			}()
			select {
			case <-console.stuck:
			case <-time.After(10 * time.Second):
				t.Fatal("the entry never reached the write")
			}
			terminate()
			select {
			case err := <-returned:
				if !errors.Is(err, errTerminalEntryInterrupted) {
					t.Fatalf("the entry ended with %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the signal did not end the entry")
			}
			if got := terminal.state(); got != cooked {
				t.Errorf("the terminal is not back in its own modes:\n got %s\nwant %s", got, cooked)
			}
			// The write ends while the process is still on its way out.
			release()
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
				guard.mu.Lock()
				closed := guard.closed
				guard.mu.Unlock()
				if closed {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the entry never ended")
				}
			}
			if written := terminal.waitWritten("the blocked write", func(w string) bool { return len(w) >= len(test.written) }); written != test.written {
				t.Errorf("the terminal was sent %q, want %q", written, test.written)
			}
			if got := terminal.state(); got != cooked {
				t.Errorf("the entry changed the restored modes:\n got %s\nwant %s", got, cooked)
			}
			claimTerminalNotices().Close()
		})
	}
}

// A hangup turns raw mode off without waiting for the entry, so it can come
// at any point of it. Raw mode must not outlast it, or come back, and the
// entry must not go on to an exit of its own.
func TestAHangupAtAnyPointOfTheEntryLeavesRawModeOff(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
	cooked := terminal.state()
	for round := range 200 {
		guard := &terminalGuard{console: uv.NewConsole(terminal.pty.Slave(), terminal.pty.Slave(), []string{"TERM=xterm-256color"})}
		entered := make(chan error, 1)
		go func() { entered <- guard.enter(context.Background(), askNothing) }()
		time.Sleep(time.Duration(round%20) * 5 * time.Microsecond)
		guard.leaveRawModeForHangup()
		if got := terminal.state(); got != cooked {
			t.Fatalf("round %d: the hangup left the terminal in raw mode:\n got %s\nwant %s", round, got, cooked)
		}
		if guard.rawMu.TryLock() {
			t.Fatalf("round %d: the hangup let the entry go on", round)
		}
		// The process would end here. In the test the entry goes on, so give
		// it the lock.
		guard.rawMu.Unlock()
		if err := <-entered; err != nil && !errors.Is(err, errTerminalEntryInterrupted) {
			t.Fatalf("round %d: the entry ended with %v", round, err)
		}
		if got := terminal.state(); got != cooked {
			t.Fatalf("round %d: raw mode came back after the hangup:\n got %s\nwant %s", round, got, cooked)
		}
		guard.close()
	}
}

// A terminal that takes no output blocks the loop inside a write. The exit
// must not wait for that, and must still turn raw mode off.
func TestAForcedExitDoesNotWaitForATerminalThatTakesNoOutput(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, "")
	cooked := terminal.state()
	guard := terminal.enterGuardForExit()
	// The terminal cannot record what it reads, so it stops reading.
	terminal.mu.Lock()
	resume := sync.OnceFunc(terminal.mu.Unlock)
	defer resume()
	loop := startBusyLoop(t, guard)
	deadline := time.Now().Add(20 * time.Second)
	// The first frame may already block: macOS holds less than one.
	for drawn, since := int64(0), time.Now(); time.Since(since) < 300*time.Millisecond; time.Sleep(time.Millisecond) {
		if now := loop.rendered.Load(); now != drawn || now == 0 {
			drawn, since = now, time.Now()
		}
		if time.Now().After(deadline) {
			t.Fatal("the terminal never stopped taking output")
		}
	}
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		guard.closeForExit()
	}()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the forced exit waited for the terminal")
	}
	if got := terminal.state(); got != cooked {
		t.Errorf("the terminal is not back in its own modes:\n got %s\nwant %s", got, cooked)
	}
	// The process would end here. In the test the terminal goes on, which
	// ends the blocked draw and lets the restore finish. The loop must not
	// draw again, because the restore keeps the lock.
	loop.stopping.Store(true)
	resume()
	loop.waitStopped(t)
	terminal.waitWritten("the restored modes", func(w string) bool { return strings.HasSuffix(w, wantLeaveModes+"\x1b[?25h") })
}

// cellsMatch reports where the emulator's screen differs from frame: the
// content of every cell, and the style of the cells that hold anything.
func cellsMatch(terminal *fakeTerminal, frame *uv.Buffer) []string {
	terminal.mu.Lock()
	defer terminal.mu.Unlock()
	var differences []string
	bounds := frame.Bounds()
	if width, height := terminal.screen.Width(), terminal.screen.Height(); width != bounds.Dx() || height != bounds.Dy() {
		return []string{fmt.Sprintf("the terminal is %dx%d and the frame %dx%d", width, height, bounds.Dx(), bounds.Dy())}
	}
	for y := range bounds.Dy() {
		for x := range bounds.Dx() {
			want := frame.CellAt(x, y)
			if want == nil || want.Width == 0 {
				continue
			}
			got := terminal.screen.CellAt(x, y)
			gotContent := " "
			var gotStyle uv.Style
			if got != nil {
				if got.Content != "" {
					gotContent = got.Content
				}
				gotStyle = got.Style
			}
			if gotContent != want.Content {
				differences = append(differences, fmt.Sprintf("(%d,%d) shows %q, want %q", x, y, gotContent, want.Content))
				continue
			}
			if want.Content != " " && !gotStyle.Equal(&want.Style) {
				differences = append(differences, fmt.Sprintf("(%d,%d) %q is styled %v, want %v", x, y, want.Content, gotStyle, want.Style))
			}
		}
	}
	return differences
}

// A frame is what the screens drew, whatever the terminal showed before:
// frames that change a few cells, move the cursor, hold wide and styled
// characters, and change size are all shown exactly.
func TestFramesAreShownExactlyAsDrawn(t *testing.T) {
	terminal := newFakeTerminal(t, 40, 10, fakeKittyReply)
	guard := terminal.enterGuard()
	frames := 0
	var last *uv.Buffer
	drawFrame := func(render func(frame *chat.Frame)) {
		t.Helper()
		if err := guard.draw(func(frame *chat.Frame) {
			render(frame)
			last = frame.Buffer().Clone()
		}); err != nil {
			t.Fatal(err)
		}
		frames++
		terminal.waitWritten("the frame", func(w string) bool {
			return strings.Count(w, ansi.ResetModeSynchronizedOutput) >= frames
		})
		if differences := cellsMatch(terminal, last); len(differences) > 0 {
			t.Fatalf("frame %d: %s", frames, strings.Join(differences, "\n"))
		}
	}
	put := func(frame *chat.Frame, x, y int, text string, style uv.Style) {
		for _, r := range text {
			cell := uv.NewCell(ansi.WcWidth, string(r))
			cell.Style = style
			frame.Buffer().SetCell(x, y, cell)
			x += max(cell.Width, 1)
		}
	}
	red := uv.Style{Fg: color.RGBA{R: 200, G: 30, B: 30, A: 255}, Attrs: uv.AttrBold}
	reversed := uv.Style{Attrs: uv.AttrReverse}

	// Between frames the terminal's own cursor visibility follows the frame.
	drawFrame(func(frame *chat.Frame) {
		put(frame, 0, 0, "Sessions  ─────────────", uv.Style{})
		put(frame, 2, 2, "no live session", red)
		put(frame, 2, 4, "日本語 wide text", reversed)
		frame.SetCursorPosition(uv.Pos(5, 6))
	})
	terminal.mu.Lock()
	position, hidden := terminal.screen.CursorPosition(), terminal.screen.CursorHidden()
	terminal.mu.Unlock()
	if hidden || position != uv.Pos(5, 6) {
		t.Fatalf("the cursor is at %v, hidden %v; want (5, 6) shown", position, hidden)
	}

	// A frame with a few cells changed writes those and nothing of the rest.
	before := len(terminal.written())
	drawFrame(func(frame *chat.Frame) {
		put(frame, 0, 0, "Sessions  ─────────────", uv.Style{})
		put(frame, 2, 2, "no live session", red)
		put(frame, 2, 4, "日本語 wide text", reversed)
		put(frame, 30, 8, "NEW", uv.Style{})
		frame.SetCursorPosition(uv.Pos(5, 6))
	})
	delta := terminal.written()[before:]
	if !strings.Contains(delta, "NEW") || strings.Contains(delta, "Sessions") || strings.Contains(delta, "no live") {
		t.Fatalf("a one-word change wrote %q", delta)
	}
	if !strings.HasPrefix(delta, ansi.SetModeSynchronizedOutput) || !strings.HasSuffix(delta, ansi.ResetModeSynchronizedOutput) {
		t.Fatalf("the frame was not written as a synchronized update: %q", delta)
	}

	// A frame that shows no cursor hides it, and one cell erased is erased.
	drawFrame(func(frame *chat.Frame) {
		put(frame, 0, 0, "Sessions  ─────────────", uv.Style{})
		put(frame, 2, 4, "日本語 wide text", reversed)
		put(frame, 30, 8, "NEW", uv.Style{})
	})
	terminal.mu.Lock()
	hidden = terminal.screen.CursorHidden()
	terminal.mu.Unlock()
	if !hidden {
		t.Fatal("the cursor is still shown by a frame that has none")
	}

	// A terminal that changed size is repainted whole at its new size.
	terminal.resize(60, 14)
	drawFrame(func(frame *chat.Frame) {
		put(frame, 0, 0, "Sessions  ─────────────", uv.Style{})
		put(frame, 50, 12, "corner", red)
	})
	terminal.resize(30, 6)
	drawFrame(func(frame *chat.Frame) {
		put(frame, 0, 0, "Sessions", uv.Style{})
		put(frame, 24, 5, "end", uv.Style{})
	})
}

func TestTitleBellAndClipboardAreWrittenAsCrosstermWritesThem(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, "")
	guard := terminal.enterGuard()
	base := len(terminal.waitWritten("entry", func(w string) bool { return strings.HasSuffix(w, "\x1b[?2004h") }))
	for _, title := range []string{"one", "one", "two"} {
		if err := guard.setTitle(title); err != nil {
			t.Fatal(err)
		}
	}
	if err := guard.ringBell(); err != nil {
		t.Fatal(err)
	}
	if err := guard.copyToTerminalClipboard("copied ✓"); err != nil {
		t.Fatal(err)
	}
	want := "\x1b]0;one\x07" + "\x1b]0;two\x07" + "\x07" + "\x1b]52;c;Y29waWVkIOKckw==\x1b\\"
	got := terminal.waitWritten("the writes", func(w string) bool { return len(w)-base >= len(want) })[base:]
	if got != want {
		t.Fatalf("wrote %q, want %q", got, want)
	}
}

func TestTheTerminalModesAreSetAndResetInPairs(t *testing.T) {
	terminal := newFakeTerminal(t, 80, 24, fakeKittyReply)
	guard := terminal.enterGuard()
	guard.close()
	terminal.waitWritten("the restored modes", func(w string) bool { return strings.HasSuffix(w, "\x1b[?25h") })
	// The emulator parsed what was written, so the pairs are the terminal's
	// own reading of it.
	var set, reset []string
	for _, event := range terminal.modeEvents() {
		switch {
		case strings.HasPrefix(event, "set "):
			set = append(set, strings.TrimPrefix(event, "set "))
		case strings.HasPrefix(event, "reset "):
			reset = append(reset, strings.TrimPrefix(event, "reset "))
		}
	}
	wantSet := []string{"?1049", "?1000", "?1002", "?1003", "?1015", "?1006", "?2004", "?25"}
	wantReset := []string{"?2004", "?1006", "?1015", "?1003", "?1002", "?1000", "?1049"}
	if strings.Join(set, " ") != strings.Join(wantSet, " ") || strings.Join(reset, " ") != strings.Join(wantReset, " ") {
		t.Fatalf("modes set %v and reset %v; want %v and %v", set, reset, wantSet, wantReset)
	}
}
