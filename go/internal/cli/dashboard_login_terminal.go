// Port of mj-cli/src/dashboard/login_terminal.rs.
//
// A modal terminal whose network I/O is owned by a cancellable task.

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/term"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// loginTerminalUpdate is Rust's login_terminal::Update (sealed:
// loginTerminalUpdateReady, loginTerminalUpdateFrame,
// loginTerminalUpdateFailed). A nil loginTerminalUpdate is Rust's None: the
// connection's channel closed.
//
//sumtype:decl
type loginTerminalUpdate interface {
	isLoginTerminalUpdate()
}

type loginTerminalUpdateReady struct{}

type loginTerminalUpdateFrame struct{ output client.TerminalOutput }

type loginTerminalUpdateFailed struct{ message string }

func (loginTerminalUpdateReady) isLoginTerminalUpdate()  {}
func (loginTerminalUpdateFrame) isLoginTerminalUpdate()  {}
func (loginTerminalUpdateFailed) isLoginTerminalUpdate() {}

// loginTerminalConnection is Rust's `connection`: it opens the daemon's
// login terminal for profile and relays frames to updates and input to the
// daemon until the terminal exits, input closes, or ctx ends (abort).
func loginTerminalConnection(ctx context.Context, profile string, cols uint16, rows uint16, input *async.Unbounded[client.TerminalInput], updates chan<- loginTerminalUpdate) error {
	// runCtx ends the stream reads and input posts of whichever branch
	// loses the race below, as dropping the Rust future does.
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	daemon, err := ConnectOrStart(runCtx)
	if err != nil {
		return err
	}
	api, err := daemon.HTTP(runCtx)
	daemon.Close()
	if err != nil {
		return err
	}
	terminal, err := api.OpenLoginTerminal(runCtx, profile, cols, rows)
	if err != nil {
		return err
	}
	defer terminal.Close()
	terminalInput := terminal.Input()
	// send delivers one update to the pane, which closes by ending ctx.
	send := func(update loginTerminalUpdate) error {
		select {
		case updates <- update:
			return nil
		case <-runCtx.Done():
			return fmt.Errorf("login pane closed: %w", runCtx.Err())
		}
	}
	if err := send(loginTerminalUpdateReady{}); err != nil {
		return err
	}
	results := make(chan error, 2)
	go func() {
		for {
			frame, err := terminal.NextOutput()
			if err != nil {
				results <- err
				return
			}
			_, exited := frame.(client.TerminalOutputExited)
			_, failed := frame.(client.TerminalOutputFailed)
			if err := send(loginTerminalUpdateFrame{output: frame}); err != nil {
				results <- err
				return
			}
			if exited || failed {
				results <- nil
				return
			}
		}
	}()
	go func() {
		for {
			next, ok := input.Recv(runCtx)
			if !ok {
				results <- nil
				return
			}
			if err := terminalInput.SendInput(runCtx, next); err != nil {
				// A terminal that just exited can close input before the
				// output reader sees its exit status.
				var failure *client.HttpApiError
				if errors.As(err, &failure) && failure.Status == http.StatusNotFound {
					<-runCtx.Done()
					return
				}
				results <- err
				return
			}
		}
	}()
	select {
	case err := <-results:
		return err
	case <-runCtx.Done():
		return runCtx.Err()
	}
}

// loginResult is how a login ended (Rust's Result<(), String>): err is nil
// when it signed in.
type loginResult struct {
	err error
}

type activeLogin struct {
	pane       *tui.LoginPane
	profile    string
	generation uint64
	// completed is nil until the login ended (Rust's Option).
	completed *loginResult
	input     *async.Unbounded[client.TerminalInput]
	// output is the receiving end of Rust's mpsc::channel(1): backpressure
	// reaches the daemon's PTY instead of accumulating a transcript faster
	// than the dashboard can render it.
	output <-chan loginTerminalUpdate
	// job aborts the connection task (Rust's AbortOnDropHandle).
	job context.CancelFunc
}

type loginTerminalPaneAction int

const (
	loginTerminalPaneActionContinue loginTerminalPaneAction = iota
	loginTerminalPaneActionClose
	loginTerminalPaneActionQuit
)

// startActiveLogin is Rust's `ActiveLogin::start`: it sizes the pane from
// the terminal and starts the connection task.
func startActiveLogin(profile string, generation uint64) (*activeLogin, error) {
	width, height, err := loginPaneScreenSize()
	if err != nil {
		return nil, fmt.Errorf("read login pane size: %w", err)
	}
	cols, rows := tui.LoginPaneTerminalSize(width, height)
	input := async.NewUnbounded[client.TerminalInput]()
	// Backpressure reaches the daemon's PTY instead of accumulating a
	// transcript faster than the dashboard can render it.
	updates := make(chan loginTerminalUpdate, 1)
	ctx, abort := context.WithCancel(context.Background())
	core.Spawn(func() struct{} {
		worker := core.Spawn(func() error {
			return loginTerminalConnection(ctx, profile, uint16(cols), uint16(rows), input, updates)
		})
		// Both senders are gone once the job ends: the receiver then sees
		// the channel close, as Rust's does when the senders drop.
		defer func() {
			<-worker.Done()
			close(updates)
		}()
		select {
		case <-worker.Done():
		case <-ctx.Done():
			// Aborted: the job and its worker are dropped before they
			// report anything.
			return struct{}{}
		}
		connectionErr, joinErr := worker.Join(context.Background())
		var failure string
		switch {
		case joinErr != nil:
			failure = fmt.Sprintf("login connection task failed: %v", joinErr)
		case connectionErr != nil:
			failure = connectionErr.Error()
		default:
			return struct{}{}
		}
		message := "The daemon connection ended during login or harness preparation; retry Login. " + failure
		select {
		case updates <- loginTerminalUpdateFailed{message: message}:
		case <-ctx.Done():
			slog.Debug("closed login pane connection ended", "error", failure)
		}
		return struct{}{}
	})
	return &activeLogin{
		pane:       tui.NewLoginPane(profile, cols, rows),
		profile:    profile,
		generation: generation,
		input:      input,
		output:     updates,
		job:        abort,
	}, nil
}

// loginPaneScreenSize is the terminal's size in cells, as
// crossterm::terminal::size reports it on Unix: from the controlling
// terminal, or from standard output where there is none.
func loginPaneScreenSize() (width, height int, err error) {
	if tty, openErr := os.Open("/dev/tty"); openErr == nil {
		defer tty.Close()
		return term.GetSize(tty.Fd())
	}
	return term.GetSize(os.Stdout.Fd())
}

func (l *activeLogin) render(frame *chat.Frame, screen uv.Rectangle) {
	l.pane.Render(frame, screen)
}

func (l *activeLogin) send(input client.TerminalInput) {
	if err := l.input.Send(input); err != nil {
		// Completion belongs to the connection owner. Its terminal result
		// may already be queued; input cannot invent a competing result.
		slog.Debug("login input closed; awaiting connection result", "profile", l.profile)
	}
}

// accept applies one update to the pane; it answers how the login ended
// once it has.
func (l *activeLogin) accept(update loginTerminalUpdate) *loginResult {
	var result loginResult
	switch update := update.(type) {
	case loginTerminalUpdateReady:
		l.pane.Status("Sign in on the daemon. Browser localhost callbacks may need that computer.")
		return nil
	case loginTerminalUpdateFrame:
		switch output := update.output.(type) {
		case client.TerminalOutputBytes:
			if reply := l.pane.Output(output.Bytes); len(reply) != 0 {
				l.send(client.TerminalInputBytes{Bytes: reply})
			}
			return nil
		case client.TerminalOutputExited:
			if output.Code != 0 {
				result.err = fmt.Errorf("Login exited with code %d.", output.Code)
			}
		case client.TerminalOutputFailed:
			result.err = errors.New(output.Message)
		}
	case loginTerminalUpdateFailed:
		result.err = errors.New(update.message)
	case nil:
		result.err = errors.New("The daemon connection ended during login or harness preparation; retry Login.")
	}
	if result.err == nil {
		l.pane.Status("Signed in. Enter returns to Settings.")
	} else {
		l.pane.Status(result.err.Error() + " Enter returns to Settings.")
	}
	completed := result
	l.completed = &completed
	answer := result
	return &answer
}

func (l *activeLogin) event(event tea.Msg) loginTerminalPaneAction {
	switch event := event.(type) {
	case tea.KeyPressMsg:
		if event.Mod.Contains(tea.ModCtrl) {
			if event.Code == 'q' {
				return loginTerminalPaneActionQuit
			}
			if event.Code == ']' {
				return loginTerminalPaneActionClose
			}
		}
		if l.completed != nil && (event.Code == tea.KeyEnter || event.Code == tea.KeyEscape) {
			return loginTerminalPaneActionClose
		}
		if l.completed == nil {
			if bytes := l.pane.Key(event); bytes != nil {
				l.send(client.TerminalInputBytes{Bytes: bytes})
			}
		}
	case tea.PasteMsg:
		if l.completed == nil {
			l.send(client.TerminalInputBytes{Bytes: l.pane.Paste(event.Content)})
		}
	case tea.WindowSizeMsg:
		cols, rows := tui.LoginPaneTerminalSize(event.Width, event.Height)
		l.pane.Resize(cols, rows)
		if l.completed == nil {
			l.send(client.TerminalInputResize{Cols: uint16(cols), Rows: uint16(rows)})
		}
	}
	return loginTerminalPaneActionContinue
}

// loginTerminalWait is Rust's `wait`: the next update of a login still
// running; a nil update when its channel closed. With no login, or a
// completed one, it waits until ctx ends and returns ctx's error.
func loginTerminalWait(ctx context.Context, login *activeLogin) (loginTerminalUpdate, error) {
	if login == nil || login.completed != nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	select {
	case update, open := <-login.output:
		if !open {
			return nil, nil
		}
		return update, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// loginTerminalPump is Rust's `pump`. Fair selection keeps an output-heavy
// login and warm chats independently live even though the enclosing
// dashboard select prioritizes terminal input. fromLogin is false when the
// chats were pumped instead (Rust's outer None).
//
// The chats are pumped on the calling goroutine, which owns them; only the
// wait for the login's output runs beside it. A login update that arrives
// ends the chat pump, which is cancel safe, and an update received is always
// returned, so none is lost. When a chat message and a login update land
// together, the chat message has been applied and the login update is the
// answer.
func loginTerminalPump(ctx context.Context, login *activeLogin, chats map[string]*chat.ActiveChat) (update loginTerminalUpdate, fromLogin bool, err error) {
	if login == nil || login.completed != nil {
		pumpChats(ctx, chats)
		return nil, false, ctx.Err()
	}
	chatsCtx, stopChats := context.WithCancel(ctx)
	defer stopChats()
	watchCtx, stopWatching := context.WithCancel(ctx)
	defer stopWatching()
	type received struct {
		update loginTerminalUpdate
		ok     bool
	}
	watched := make(chan received, 1)
	go func() {
		select {
		case update := <-login.output:
			// A closed channel yields nil, Rust's None.
			watched <- received{update: update, ok: true}
			stopChats()
		case <-watchCtx.Done():
			watched <- received{}
		}
	}()
	pumpChats(chatsCtx, chats)
	stopWatching()
	if got := <-watched; got.ok {
		return got.update, true, nil
	}
	return nil, false, ctx.Err()
}

func (c *dashboardContext) acceptLoginUpdate(update loginTerminalUpdate) {
	login := c.login
	if login == nil {
		return
	}
	if result := login.accept(update); result != nil {
		c.dashboard.SetupLoginFinished(login.generation, login.profile, tui.SetupLoginOutcomeFromResult(result.err))
	}
}

func (c *dashboardContext) loginEvent(event tea.Msg) {
	if c.login == nil {
		panic("login pane owns input")
	}
	action := c.login.event(event)
	if action == loginTerminalPaneActionContinue {
		return
	}
	login := c.login
	c.login = nil
	if login.completed == nil {
		c.dashboard.SetupLoginFinished(login.generation, login.profile, tui.SetupLoginOutcomeCancelled{})
	}
	// Dropping the Rust login aborts its connection job.
	if login.job != nil {
		login.job()
	}
	if action == loginTerminalPaneActionQuit {
		c.requestShutdown()
	}
}
