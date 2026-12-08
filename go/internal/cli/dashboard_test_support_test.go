// Port of the shared fixtures of mj-cli/src/dashboard/tests.rs: the mouse and
// key events, the focused-chat map, the terminal the dashboard draws into and
// the selection drawing helpers.
//
// The fixtures that other dashboard test files already hold are reused, not
// repeated: populatedDashboard and populatedDashboardWith
// (dashboard_populated_test.go) are populated_dashboard and
// populated_dashboard_with, actionsOpenChat and actionsOpenChatWithNotices
// (dashboard_actions_test.go) are open_test_chat and
// open_test_chat_with_notices, and restLiveSession
// (dashboard_rest_support_test.go) is live_session.

package cli

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// leftMouseDown is tests.rs's `mouse(MouseEventKind::Down(MouseButton::Left),
// column, row)`, with no modifiers.
func leftMouseDown(column, row int) tea.Msg {
	return tea.MouseClickMsg{X: column, Y: row, Button: tea.MouseLeft}
}

// leftMouseDrag is `mouse(MouseEventKind::Drag(MouseButton::Left), column,
// row)`.
func leftMouseDrag(column, row int) tea.Msg {
	return tea.MouseMotionMsg{X: column, Y: row, Button: tea.MouseLeft}
}

// leftMouseUp is `mouse(MouseEventKind::Up(MouseButton::Left), column, row)`.
func leftMouseUp(column, row int) tea.Msg {
	return tea.MouseReleaseMsg{X: column, Y: row, Button: tea.MouseLeft}
}

// escape is the Esc event, with no modifiers.
func escape() tea.Msg {
	return tea.KeyPressMsg{Code: tea.KeyEscape}
}

// plainKey is a press of code with no modifiers held. A character carries its
// text as a terminal reports it.
func plainKey(code rune) tea.KeyPressMsg {
	press := tea.KeyPressMsg{Code: code}
	if code < tea.KeyExtended && code >= ' ' && code != 0x7f {
		press.Text = string(code)
	}
	return press
}

// controlKey is a press of code with Control held, whatever the platform.
func controlKey(code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: code, Mod: tea.ModCtrl}
}

// prefixKey is the default prefix key, Ctrl-B.
func prefixKey() tea.KeyPressMsg {
	return controlKey('b')
}

// route presses keys through the prefix router as tests.rs's `route` does:
// a command the dashboard does not allow right now is consumed, and the
// route of the last key is the answer.
func route(dashboard *tui.DashboardState, keys ...tea.KeyPressMsg) tui.KeyRoute {
	var last tui.KeyRoute = tui.KeyRouteForward{}
	for _, key := range keys {
		decided := dashboard.RouteBoundKey(key)
		if command, ok := decided.(tui.KeyRouteCommand); ok && !dashboard.CommandAllowedNow(command.ID) {
			decided = tui.KeyRouteConsumed{}
		}
		last = decided
	}
	return last
}

// focusedChats is one conversation in the focused pane, with its row
// selected: what the renderer needs before it draws a conversation at all.
func focusedChats(dashboard *tui.DashboardState, active *chat.ActiveChat) map[string]*chat.ActiveChat {
	sessionID := active.SessionID()
	dashboard.SetCurrentSession(&sessionID)
	dashboard.SelectActiveSession(sessionID)
	return map[string]*chat.ActiveChat{sessionID: active}
}

// dashboardTerminal is ratatui's Terminal over a TestBackend: every draw
// starts from a blank buffer of the terminal's size, and buffer is what the
// last draw left on screen.
type dashboardTerminal struct {
	width, height int
	buffer        *uv.Buffer
}

func newDashboardTerminal(width, height int) *dashboardTerminal {
	return &dashboardTerminal{width: width, height: height, buffer: uv.NewBuffer(width, height)}
}

func (t *dashboardTerminal) draw(render func(frame *chat.Frame)) {
	t.buffer = uv.NewBuffer(t.width, t.height)
	render(chat.NewFrame(t.buffer))
}

// symbol is ratatui's `buffer[(x, y)].symbol()`: the cells a wide glyph
// covers read as the blank symbol.
func (t *dashboardTerminal) symbol(x, y int) string {
	cell := t.buffer.CellAt(x, y)
	if cell == nil || cell.Content == "" {
		return " "
	}
	return cell.Content
}

// content is every cell's symbol in row order, ratatui's
// `buffer.content.iter().map(|cell| cell.symbol()).collect::<String>()`.
func (t *dashboardTerminal) content() string {
	var text strings.Builder
	for y := range t.height {
		for x := range t.width {
			text.WriteString(t.symbol(x, y))
		}
	}
	return text.String()
}

// rows is each row's symbols, untrimmed.
func (t *dashboardTerminal) rows() []string {
	rows := make([]string, 0, t.height)
	for y := range t.height {
		var row strings.Builder
		for x := range t.width {
			row.WriteString(t.symbol(x, y))
		}
		rows = append(rows, row.String())
	}
	return rows
}

// drawWithSelection draws the combined surface exactly as the loop does, so
// the highlight and the extraction see the frame it just produced. No
// conversation is attached, which stands for a workspace whose sessions are
// all stopped.
func drawWithSelection(terminal *dashboardTerminal, dashboard *tui.DashboardState, selection *chat.SelectionState) *string {
	var text *string
	terminal.draw(func(frame *chat.Frame) {
		tui.RenderCombinedWithTheme(
			frame,
			dashboard,
			map[string]*chat.ActiveChat{},
			map[tui.PaneId]string{},
			false,
			core.UiThemeMidnight,
		)
		text = drawSelection(frame, selection, dashboard.FrameSurfaces())
	})
	return text
}

// cellPosition is a cell's (column, row), ratatui's `(u16, u16)`.
type cellPosition struct{ x, y int }

// reversedCells is every cell the last draw left reversed, in row-major
// order.
func reversedCells(terminal *dashboardTerminal) []cellPosition {
	bounds := terminal.buffer.Bounds()
	var cells []cellPosition
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			cell := terminal.buffer.CellAt(x, y)
			if cell == nil {
				panic("cell")
			}
			if cell.Style.Attrs&uv.AttrReverse != 0 {
				cells = append(cells, cellPosition{x, y})
			}
		}
	}
	return cells
}

// requireSelected is `assert_eq!(dashboard.selected_session_id(),
// Some(want))`.
func requireSelected(t *testing.T, dashboard *tui.DashboardState, want string) {
	t.Helper()
	got, ok := dashboard.SelectedSessionID()
	if !ok || got != want {
		t.Fatalf("selected session = %q (present %v), want Some(%q)", got, ok, want)
	}
}

// requireNotice is `assert_eq!(dashboard.notice().as_deref(), Some(want))`.
func requireNotice(t *testing.T, dashboard *tui.DashboardState, want string) {
	t.Helper()
	got, ok := dashboard.Notice()
	if !ok || got != want {
		t.Fatalf("notice = %q (present %v), want Some(%q)", got, ok, want)
	}
}

// requireNoSelectionRange fails when the selection holds a range, as
// `assert!(selection.range().is_none())` does.
func requireNoSelectionRange(t *testing.T, selection *chat.SelectionState, why string) {
	t.Helper()
	if selected, ok := selection.Range(); ok {
		t.Fatalf("%s: selection range = %+v, want none", why, selected)
	}
}
