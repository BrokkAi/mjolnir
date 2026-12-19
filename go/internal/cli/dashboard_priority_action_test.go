package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

func priorityActionFixture(t *testing.T, ack bool) (*tui.DashboardState, core.PriorityItem) {
	t.Helper()
	d := actionsPopulatedDashboard()
	workspace := core.DefaultWorkspaceID
	d.SetActiveWorkspace(&workspace)
	item := core.PriorityItem{ID: "turn:session-1:ep", SessionID: "session-1", Kind: core.PriorityKindFollowUp, EpisodeID: "ep", Reasons: []core.PriorityReason{core.PriorityReasonWorkComplete}, Actions: core.PriorityActions{Dismiss: true, Skip: true, OpenSession: true, AckWorkOnOpen: ack}}
	d.SetPriority(&core.PriorityNotifications{Incarnation: "inc", Revision: 1, Count: 1, WaitingSessionIDs: []string{"session-1"}, Items: []core.PriorityItem{item}}, &core.PriorityActivity{Incarnation: "inc", Revision: 1})
	d.ShowPriority()
	d.SetPriorityTab(tui.PriorityTabNotifications)
	focusNotifications(t, d)
	return d, item
}

func priorityAction(t *testing.T, d *tui.DashboardState, command tui.CommandId) tui.DashboardActionPriorityAction {
	t.Helper()
	action := d.DispatchCommand(command)
	got, ok := action.(tui.DashboardActionPriorityAction)
	if !ok {
		t.Fatalf("priority action: %#v", action)
	}
	return got
}

func TestPriorityActionFinishedRoutesReceiptsAndErrors(t *testing.T) {
	d, item := priorityActionFixture(t, false)
	c := dashboardContext{dashboard: d}
	first := priorityAction(t, d, tui.CommandIdNotificationClear)
	c.applyDashboardIoUpdate(dashboardIoUpdatePriorityActionFinished{incarnation: first.Incarnation, flightID: first.FlightID, request: first.Request, result: core.PriorityActionResult{Incarnation: "inc", NotificationsRevision: 3, ActivityRevision: 4}})
	// Each projection can arrive before its receipt, or in either order.
	publish := func(dec, act uint64) {
		d.SetPriority(&core.PriorityNotifications{Incarnation: "inc", Revision: dec, Count: 1, WaitingSessionIDs: []string{"session-1"}, Items: []core.PriorityItem{item}}, &core.PriorityActivity{Incarnation: "inc", Revision: act})
	}
	publish(3, 2)
	if _, ok := d.DispatchCommand(tui.CommandIdNotificationClear).(tui.DashboardActionPriorityAction); ok {
		t.Fatal("dismiss became available before activity revision")
	}
	publish(3, 4)
	second := priorityAction(t, d, tui.CommandIdNotificationClear)
	c.applyDashboardIoUpdate(dashboardIoUpdatePriorityActionFinished{incarnation: first.Incarnation, flightID: first.FlightID, request: first.Request, err: errors.New("old receipt")})
	if notice, ok := d.Notice(); ok && strings.Contains(notice, "old receipt") {
		t.Fatalf("old flight reported: %s", notice)
	}
	c.applyDashboardIoUpdate(dashboardIoUpdatePriorityActionFinished{incarnation: second.Incarnation, flightID: second.FlightID, request: second.Request, err: errors.New("network down")})
	if notice, ok := d.Notice(); !ok || !strings.Contains(notice, "network down") {
		t.Fatalf("failure notice = %q, %v", notice, ok)
	}
	third := priorityAction(t, d, tui.CommandIdNotificationClear)
	// The daemon can publish both revisions before the HTTP receipt arrives.
	publish(5, 6)
	c.applyDashboardIoUpdate(dashboardIoUpdatePriorityActionFinished{incarnation: third.Incarnation, flightID: third.FlightID, request: third.Request, result: core.PriorityActionResult{Incarnation: "inc", NotificationsRevision: 5, ActivityRevision: 6}})
	fourth := priorityAction(t, d, tui.CommandIdNotificationClear)
	d.SetPriority(&core.PriorityNotifications{Incarnation: "new", Revision: 1, Count: 1, WaitingSessionIDs: []string{"session-1"}, Items: []core.PriorityItem{item}}, &core.PriorityActivity{Incarnation: "new", Revision: 1})
	c.applyDashboardIoUpdate(dashboardIoUpdatePriorityActionFinished{incarnation: fourth.Incarnation, flightID: fourth.FlightID, request: fourth.Request, err: errors.New("stale incarnation")})
	if notice, ok := d.Notice(); ok && strings.Contains(notice, "stale incarnation") {
		t.Fatalf("stale incarnation reported: %s", notice)
	}
}

func TestPriorityActionOpensSessionAndReportsAsyncFailure(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	d, _ := priorityActionFixture(t, true)
	action := priorityAction(t, d, tui.CommandIdNotificationOpen)
	if action.OpenSession == nil {
		t.Fatal("missing open session action")
	}
	// Return to Priority and make the attach ineligible; the open action must
	// still show the session before the background job finishes.
	d.SetActiveWorkspace(nil)
	d.ShowPriority()
	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	c := dashboardContext{dashboard: d, dashboardIoTx: updates, criticalOperations: tracker}
	if err := applyDashboardAction(context.Background(), &c, action); err != nil {
		t.Fatal(err)
	}
	if d.ViewingPriority() {
		t.Fatal("session did not open immediately")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	update, ok := updates.Recv(ctx)
	if !ok {
		t.Fatal("async action did not finish")
	}
	finished, ok := update.(dashboardIoUpdatePriorityActionFinished)
	if !ok || finished.err == nil {
		t.Fatalf("expected async failure: %#v", update)
	}
	c.applyDashboardIoUpdate(finished)
	if notice, ok := d.Notice(); !ok || !strings.Contains(notice, "Could not acknowledge") {
		t.Fatalf("failure notice = %q, %v", notice, ok)
	}
}
