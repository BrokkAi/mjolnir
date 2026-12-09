// Tests of the conversation's one pane: the selection that follows the Sessions
// cursor, and the collapse of a layout saved with several panes.

package tui

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func pinDashboard() *DashboardState {
	dashboard := dashboardWithSession(runningSession())
	for i := 2; i <= 6; i++ {
		session := runningSession()
		session.ID = fmt.Sprintf("session-%d", i)
		dashboard.state.Mut().Sessions.Insert(session.ID, session)
	}
	publishFixtureVerdicts(dashboard)
	area := uv.Rect(0, 0, 160, 60)
	dashboard.conversationAreaField = &area
	current := "session-1"
	dashboard.SetCurrentSession(&current)
	return dashboard
}

func pinRequireSelected(t *testing.T, dashboard *DashboardState, want string) {
	t.Helper()
	got, ok := dashboard.SelectedSessionID()
	if want == "" {
		if ok {
			t.Fatalf("selected = %q, want none", got)
		}
		return
	}
	if !ok || got != want {
		t.Fatalf("selected = %q, %v; want %q", got, ok, want)
	}
}

func pinRequireCurrent(t *testing.T, dashboard *DashboardState, want string) {
	t.Helper()
	got, ok := dashboard.CurrentSessionID()
	if !ok || got != want {
		t.Fatalf("current = %q, %v; want %q", got, ok, want)
	}
}

func TestFiltersKeepTheActiveRowUntilNavigationSelectsAMatch(t *testing.T) {
	d := pinDashboard()
	d.FocusSessions()
	d.HandleKey(key('/'))
	for _, ch := range "session-2" {
		d.HandleKey(key(ch))
	}
	pinRequireSelected(t, d, "session-1")
	pinRequireCurrent(t, d, "session-1")
	var ids []string
	for _, session := range d.orderedSessions() {
		ids = append(ids, session.ID)
	}
	if !slices.Equal(ids, []string{"session-1", "session-2"}) {
		t.Fatalf("ordered = %q", ids)
	}
	rows := drawn(d, 140, 40)
	if !slices.ContainsFunc(rows, func(row string) bool { return strings.Contains(row, "Outside filter") }) {
		t.Fatalf("%q", rows)
	}
	d.HandleKey(key(tea.KeyEnter))
	d.HandleKey(key(tea.KeyDown))
	pinRequireSelected(t, d, "session-2")
	pinRequireCurrent(t, d, "session-2")
	if len(d.orderedSessions()) != 1 {
		t.Fatalf("ordered = %d", len(d.orderedSessions()))
	}
	if slices.ContainsFunc(drawn(d, 140, 40), func(row string) bool { return strings.Contains(row, "Outside filter") }) {
		t.Fatal("the outside-filter row leaves once a match is selected")
	}
}

// tiledLayout is a layout a release that tiled conversations saved: three
// panes (a left column holding 1 and 2, a right pane holding 3), with Browse
// and the keyboard on different panes.
func tiledLayout(focus, browse uint32, sessions map[uint32]string) core.ConversationLayout {
	// Every pane but Browse was a pin, numbered in pane order.
	pins := map[string]uint32{}
	for _, pane := range slices.Sorted(maps.Keys(sessions)) {
		if pane != browse {
			pins[sessions[pane]] = uint32(len(pins))
		}
	}
	return core.ConversationLayout{
		Root: core.LayoutNodeSplit{
			Axis:  core.SplitAxisHorizontal,
			Ratio: 0.5,
			First: core.LayoutNodeSplit{
				Axis:   core.SplitAxisVertical,
				Ratio:  0.5,
				First:  core.LayoutNodePane{ID: 1},
				Second: core.LayoutNodePane{ID: 2},
			},
			Second: core.LayoutNodePane{ID: 3},
		},
		Focus:    focus,
		Browse:   &browse,
		Sessions: sessions,
		Pins:     pins,
	}
}

// A workspace saved with several panes must still open, on the session the
// keyboard was in, rather than error or open empty.
func TestARestoredMultiPaneLayoutCollapsesToTheFocusedSession(t *testing.T) {
	sessions := map[uint32]string{1: "session-4", 2: "session-2", 3: "session-3"}
	for _, check := range []struct {
		name     string
		layout   core.ConversationLayout
		selected string
	}{
		{"the focused pane wins", tiledLayout(2, 1, sessions), "session-2"},
		{"an empty focused pane falls back to Browse", tiledLayout(2, 3, map[uint32]string{1: "session-4", 3: "session-3"}), "session-3"},
		{"then to the first pane that shows a session", tiledLayout(2, 2, map[uint32]string{1: "session-4", 3: "session-3"}), "session-4"},
		{"a session that left the workspace is skipped", tiledLayout(2, 1, map[uint32]string{1: "session-4", 2: "gone", 3: "session-3"}), "session-4"},
	} {
		t.Run(check.name, func(t *testing.T) {
			d := pinDashboard()
			layout := check.layout
			if err := layout.Validate(); err != nil {
				t.Fatalf("the legacy fixture is a valid layout: %v", err)
			}
			d.restoreConversationLayout(&layout)
			if count := d.navigation.layout().PaneCount(); count != 1 {
				t.Fatalf("pane count = %d", count)
			}
			pinRequireSelected(t, d, check.selected)
			if shown := d.PaneSessionIDs(); len(shown) != 1 {
				t.Fatalf("the conversation shows %v", shown)
			}
			// What the next save writes is a one-pane layout that is valid and
			// names the same session.
			saved := d.ExportConversationLayout()
			if err := saved.Validate(); err != nil {
				t.Fatal(err)
			}
			if _, split := saved.Root.(core.LayoutNodePane); !split || len(saved.Sessions) != 1 {
				t.Fatalf("saved layout = %#v", saved)
			}
		})
	}
}

func TestRefreshRemovalClearsTheSelection(t *testing.T) {
	d := pinDashboard()
	d.SelectActiveSession("session-2")
	state := *d.state.Get()
	state.Sessions.Remove("session-1")
	state.Sessions.Remove("session-2")
	d.SetState(state)
	pinRequireSelected(t, d, "")
	d.FocusSessions()
	d.HandleKey(key(tea.KeyDown))
	selected, selectedOK := d.SelectedSessionID()
	current, currentOK := d.CurrentSessionID()
	if selected != current || selectedOK != currentOK {
		t.Fatalf("selected = %q, %v; current = %q, %v", selected, selectedOK, current, currentOK)
	}
}
