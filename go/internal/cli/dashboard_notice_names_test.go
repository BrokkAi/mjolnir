package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// A notice names a session whose title another session shares by title and
// short ID. The bar cuts a long sentence at its width; the short ID is what
// tells the two sessions apart, so it must survive the cut. Each case is a
// local producer that words the name into a sentence longer than the footer.
func TestLocalNoticesKeepTheShortIDWhenTheFooterClipsThem(t *testing.T) {
	title := strings.Repeat("Investigate the parser failure ", 3)
	first := lifecycleSession("1234abcd-first", core.DefaultWorkspaceID, core.SessionStateStopped)
	first.SessionTitleOverride = pointer(title)
	second := lifecycleSession("9876fedc-second", core.DefaultWorkspaceID, core.SessionStateStopped)
	second.SessionTitleOverride = pointer(title)
	vanished := second
	vanished.ID = "0badc0de-vanished"

	lifecycle := func(update dashboardLifecycleUpdate, operation *activeLifecycleOperation) dashboardIoUpdate {
		return dashboardIoUpdateLifecycleReloaded{reloaded: &lifecycleReloaded{
			reload: lifecycleReload{update: update, operation: operation},
			read:   storedMetadataRead{err: errors.New("daemon unreachable")},
		}}
	}
	for _, test := range []struct {
		name   string
		id     string
		update func(c *dashboardContext) dashboardIoUpdate
	}{
		{"early rename", first.ID, func(*dashboardContext) dashboardIoUpdate {
			return dashboardIoUpdateRenameSession{sessionID: first.ID, title: title}
		}},
		{"failed rename", first.ID, func(*dashboardContext) dashboardIoUpdate {
			return dashboardIoUpdateRenameSession{sessionID: first.ID, title: title, err: errors.New("the daemon refused the new title")}
		}},
		{"failure", first.ID, func(*dashboardContext) dashboardIoUpdate {
			return dashboardIoUpdateMoveCancellationRequested{sessionID: first.ID, err: errors.New("the move already ended")}
		}},
		{"lifecycle success", first.ID, func(*dashboardContext) dashboardIoUpdate {
			return lifecycle(
				dashboardLifecycleUpdate{sessionID: first.ID, success: daemonfeed.LifecycleSuccessClosed{}},
				&activeLifecycleOperation{kind: tui.SessionOperationKindSuspending},
			)
		}},
		{"lifecycle before reload", first.ID, func(c *dashboardContext) dashboardIoUpdate {
			// The runtime snapshot dropped the record; the operation kept its name.
			operation := &activeLifecycleOperation{kind: tui.SessionOperationKindSuspending, noticeName: c.sessionNoticeLabel(first.ID)}
			c.controller.State.Sessions.Remove(first.ID)
			return lifecycle(dashboardLifecycleUpdate{sessionID: first.ID, success: daemonfeed.LifecycleSuccessClosed{}}, operation)
		}},
		{"vanished launch", vanished.ID, func(*dashboardContext) dashboardIoUpdate {
			return lifecycle(dashboardLifecycleUpdate{
				sessionID: vanished.ID,
				launch:    &registeredDashboardSession{session: vanished},
				failure:   &dashboardLifecycleFailure{kind: dashboardLifecycleObservationUnavailable, message: "the daemon could not be read"},
			}, nil)
		}},
		{"draft failure", first.ID, func(*dashboardContext) dashboardIoUpdate {
			return dashboardIoUpdateTerminalDraft{sessionID: first.ID, err: errors.New("the daemon could not be reached")}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := noticeOperations()
			c.draftSaveFailures = map[string]string{}
			c.controller.State = lifecycleTestState(first, second)
			c.dashboard.SetState(c.controller.State)
			c.applyDashboardIoUpdate(test.update(c))

			want := core.ShortID(test.id)
			if notice, _ := c.dashboard.Notice(); !strings.Contains(notice, want) {
				t.Fatalf("notice %q does not name the session by %q", notice, want)
			}
			const width = 60
			terminal := newDashboardTerminal(width, 24)
			terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, c.dashboard, nil, nil, false) })
			rows := terminal.rows()
			footer := rows[len(rows)-1]
			if !strings.Contains(footer, want) {
				t.Errorf("the footer %q clipped the short ID %q", strings.TrimSpace(footer), want)
			}
		})
	}
}

// A quit that waits for one job names the session of that job. The one-row
// footer cuts the label, so the quit notice hands the bar the session's name
// to keep its short ID beside the words.
func TestQuitWaitNoticeKeepsTheShortIDOfTheSoleJobsSession(t *testing.T) {
	title := strings.Repeat("Investigate the parser failure ", 3)
	first := lifecycleSession("1234abcd-first", core.DefaultWorkspaceID, core.SessionStateStopped)
	first.SessionTitleOverride = pointer(title)
	second := lifecycleSession("9876fedc-second", core.DefaultWorkspaceID, core.SessionStateStopped)
	second.SessionTitleOverride = pointer(title)

	c := noticeOperations()
	c.controller.State = lifecycleTestState(first, second)
	c.dashboard.SetState(c.controller.State)
	name := c.sessionNoticeLabel(first.ID)
	guard := trackSession(c.criticalOperations, name).Begin(l10n.F("renaming session %s", name))
	defer guard.Release()
	if c.refreshShutdownNotice() {
		t.Fatal("a quit with a job in flight reported nothing to wait for")
	}
	terminal := newDashboardTerminal(60, 24)
	terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, c.dashboard, nil, nil, false) })
	rows := terminal.rows()
	if footer, want := rows[len(rows)-1], core.ShortID(first.ID); !strings.Contains(footer, want) {
		t.Errorf("the footer %q clipped the short ID %q", strings.TrimSpace(footer), want)
	}
}
