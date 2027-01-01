package tui

import (
	"fmt"
	"strings"
	"testing"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const siblingTitle = "Investigate the flaky parser tests in detail please"

// twoStoppedSiblings is a parent with two stopped sub-agents whose titles are
// the same, so each shows its short ID after the title.
func twoStoppedSiblings(t *testing.T) (*DashboardState, []string) {
	t.Helper()
	parent := stoppedSession()
	parent.ID = "parent-session"
	parent.State = core.SessionStateRunning
	var records []core.SessionRecord
	var relations []core.SubagentMetadata
	var ids []string
	records = append(records, parent)
	for _, id := range []string{"1a2b3c4d-sibling", "5e6f7a8b-sibling"} {
		child := stoppedSession()
		child.ID = id
		title := siblingTitle
		child.SessionTitleOverride = &title
		records = append(records, child)
		relations = append(relations, workerRelation(&child, &parent, siblingTitle, "request-"+id, true))
		ids = append(ids, id)
	}
	dashboard := NewDashboardState(config(), stateWith(records, relations), map[string]wiretypes.ProfileQuota{})
	for _, id := range ids {
		name := dashboard.sessionName(dashboard.state.Get().Sessions.GetShared(id))
		if name.Suffix == "" || chat.RawLine(name.Title).Width() < 45 {
			t.Fatalf("%s: the fixture needs a 45-cell title and a short ID, got %#v", id, name)
		}
		dashboard.BeginStoppedSubagent(id)
		stored := core.MaterializedSessionEmpty(id)
		stored.Transcript = []*core.TranscriptItem{agentMessage(3, "Handed back.")}
		dashboard.SetStoppedSubagentTranscript(id, &stored, nil)
	}
	return dashboard, ids
}

func drawStoppedTitleRow(dashboard *DashboardState, id string, width int) string {
	terminal := newRatatuiTestTerminal(width, 12)
	terminal.draw(func(frame *chat.Frame) {
		transcript := uv.Rect(0, 0, width, 8)
		prompt := uv.Rect(0, 8, width, 4)
		dashboard.renderStoppedSubagent(frame, dashboard.ConversationPane(), id, transcript, prompt)
		renderWaitingChip(frame, dashboard, transcript)
	})
	return chat.BufferLines(terminal.buffer)[0]
}

// Two stopped siblings with the same long title must still differ in their
// pane titles in a narrow pane, beside the `N waiting` chip too: the cut
// takes the end of the title and keeps the short ID, which is what tells the
// panes apart. Before, the whole name was cut and the ID went with it.
func TestStoppedSiblingsWithOneLongTitleKeepTheirShortIDsInTheirPaneTitles(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		for _, width := range []int{34, 26, 24, 22} {
			t.Run(fmt.Sprintf("waiting=%v/width=%d", waiting, width), func(t *testing.T) {
				dashboard, ids := twoStoppedSiblings(t)
				dashboard.SetCurrentSession(&ids[0])
				if waiting {
					setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_1", "parent-session", 1)})
					if dashboard.waitingChipLabel() == "" {
						t.Fatal("the fixture has no waiting chip")
					}
				}
				for _, id := range ids {
					row := drawStoppedTitleRow(dashboard, id, width)
					if got := chat.RawLine(row).Width(); got != width {
						t.Fatalf("%s: the row is %d cells: %q", id, got, row)
					}
					if !strings.HasPrefix(row, "┌") && !strings.HasPrefix(row, "╭") || !strings.HasSuffix(row, "┐") && !strings.HasSuffix(row, "╮") {
						t.Fatalf("%s: the border is broken: %q", id, row)
					}
					if !strings.Contains(row, core.ShortID(id)) {
						t.Fatalf("%s: the short ID is missing from %q", id, row)
					}
					if waiting && !strings.Contains(row, " 1 waiting ") {
						t.Fatalf("%s: the chip is missing from %q", id, row)
					}
					if strings.Contains(row, "stopped") {
						t.Fatalf("%s: a cut title has no status words: %q", id, row)
					}
				}
			})
		}
	}
}

// The title never leaves its room, down to the rows a border alone fills, and
// a padded title gives up its padding before its short ID loses a cell.
func TestChildPaneTitleStaysInItsRoomAndKeepsTheFullShortID(t *testing.T) {
	dashboard := NewDashboardState(config(), stateWith(nil, nil), map[string]wiretypes.ProfileQuota{})
	named := chat.SessionName{Title: siblingTitle, Suffix: " · 1a2b3c4d"}
	plain := chat.SessionName{Title: siblingTitle}
	for width := 0; width <= 60; width++ {
		room := max(width-2, 0)
		for _, name := range []chat.SessionName{named, plain} {
			title := childPaneTitle(dashboard, dashboard.ConversationPane(), width, name, []string{"stopped"})
			if got := title.Width(); got > room {
				t.Fatalf("width %d: the title is %d cells in %d: %q", width, got, room, title)
			}
			text := title.String()
			if name.Suffix != "" && room >= 8 && !strings.Contains(text, "1a2b3c4d") {
				t.Fatalf("width %d: the short ID lost cells: %q", width, text)
			}
			if name.Suffix == "" && room >= 4 && !strings.HasPrefix(strings.TrimRight(text, " "), " ") {
				t.Fatalf("width %d: the title lost its padding too early: %q", width, text)
			}
		}
	}
	// A name that fits keeps its status words and both spaces.
	short := chat.SessionName{Title: "Inspect parser"}
	if text := childPaneTitle(dashboard, dashboard.ConversationPane(), 40, short, []string{"stopped"}).String(); text != " Inspect parser · stopped " {
		t.Fatalf("a fitting title is %q", text)
	}
}
