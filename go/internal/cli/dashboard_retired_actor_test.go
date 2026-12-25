package cli

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// An open chat follows its session from one actor to the next. The dashboard
// learns that a session was stopped only after its actor is gone, so between
// the two the chat must not say that the connection was lost.
func TestAnOpenChatFollowsItsSessionToAnotherActor(t *testing.T) {
	channels, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer channels.Shutdown.Close()
	retarget := func(targets ...sessiontypes.RelaySessionTarget) {
		t.Helper()
		if err := channels.Targets.Send(targets); err != nil {
			t.Fatal(err)
		}
	}
	target := sessiontypes.RelaySessionTarget{SessionID: "session-1"}
	retarget(target)
	if err := channels.Publisher.Publish(t.Context(), "session-1", client.ManagedSessionView{}); err != nil {
		t.Fatal(err)
	}
	control := channels.Control.Client()
	session, err := control.WaitForSession(t.Context(), "session-1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	open := chat.ActiveChatOpen(session, "bundle-1", nil, control, chat.SessionHeaderIdentity{}, "", chat.NewNotices())
	defer open.Close()
	pumpUntil := func(what string, done func() bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for !done() {
			chat.ActiveChatPump(ctx, open)
			if notice, _ := open.Notice(); strings.Contains(notice, "connection lost") || strings.Contains(notice, "Could not reconnect") {
				t.Fatalf("%s: the chat shows %q", what, notice)
			}
			if ctx.Err() != nil {
				t.Fatalf("%s: did not happen", what)
			}
		}
	}
	instance := open.Instance()
	retarget()
	pumpUntil("the feed closes", func() bool { return !open.SessionFeedOpen() })
	retarget(target)
	if err := channels.Publisher.Publish(t.Context(), "session-1", client.ManagedSessionView{}); err != nil {
		t.Fatal(err)
	}
	pumpUntil("the chat follows the replacement", func() bool { return open.SessionFeedOpen() && !open.IsInstance(instance) })
}

// While an operation ends the session's actor on purpose, its record can still
// say that the session runs. Every runtime update then arrives with both facts,
// and the open chat must not look for another actor until the operation is over.
func TestAnOpenChatWaitsForTheEndOfAnOperationThatRetiresItsActor(t *testing.T) {
	record := restLiveSession("session-1", "2026-08-14T00:00:00Z")
	record.Target = core.TargetLocatorLocalBare{}
	workspace := core.DefaultWorkspaceID
	running := daemonfeed.RuntimeStateUpdate{
		Records:                core.NewSnapshotMap[string, core.SessionRecord](),
		WorkspaceNames:         map[string]string{workspace: workspace},
		DefaultWorkspaceExists: true,
	}
	running.Records.Insert(record.ID, record)
	failLocally := func(c *dashboardContext) {
		ended := dashboardLifecycleUpdate{
			sessionID: record.ID,
			failure:   &dashboardLifecycleFailure{kind: dashboardLifecycleFailed, message: "refused"},
			operation: c.lifecycleOperations[record.ID].cancelled,
		}
		completion := takeLifecycleCompletion(c.lifecycleOperations, &ended)
		c.dashboard.FinishSessionOperation(record.ID)
		c.applyDashboardIoUpdate(dashboardIoUpdateLifecycleReloaded{reloaded: &lifecycleReloaded{reload: lifecycleReload{update: ended, operation: completion.operation}}})
	}
	local := func(kind tui.SessionOperationKind) func(*dashboardContext) daemonfeed.RuntimeStateUpdate {
		return func(c *dashboardContext) daemonfeed.RuntimeStateUpdate {
			c.beginLifecycleOperation(record.ID, kind)
			return running
		}
	}
	remote := func(kind wiretypes.RuntimeLifecycleKind) func(*dashboardContext) daemonfeed.RuntimeStateUpdate {
		return func(*dashboardContext) daemonfeed.RuntimeStateUpdate {
			update := running
			update.Lifecycles = []wiretypes.RuntimeLifecycleView{{OperationID: "remote", SessionID: record.ID, Kind: kind}}
			return update
		}
	}
	endRemotely := func(c *dashboardContext) { c.applyRuntimeState(running) }
	for name, operation := range map[string]struct {
		begin func(*dashboardContext) daemonfeed.RuntimeStateUpdate
		end   func(*dashboardContext)
	}{
		"local suspend":  {local(tui.SessionOperationKindSuspending), failLocally},
		"local move":     {local(tui.SessionOperationKindMoving), failLocally},
		"remote suspend": {remote(wiretypes.RuntimeLifecycleKindSuspend), endRemotely},
		"remote move":    {remote(wiretypes.RuntimeLifecycleKindMove), endRemotely},
		"remote suspend behind an unanswered local resume": {func(c *dashboardContext) daemonfeed.RuntimeStateUpdate {
			c.beginLifecycleOperation(record.ID, tui.SessionOperationKindResuming)
			return remote(wiretypes.RuntimeLifecycleKindSuspend)(c)
		}, endRemotely},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := noticeOperations()
				c.remoteLifecycleOperations = map[string]remoteLifecycleObservation{}
				c.knownWorkspaceLayouts = map[string]struct{}{workspace: {}}
				c.dashboard.SetActiveWorkspace(&workspace)
				c.departedRecords = map[string]core.SessionRecord{}
				open := actionsOpenChat(record.ID)
				defer open.Close()
				c.chats = map[string]*chat.ActiveChat{record.ID: open}
				defer func() {
					// A move parks the composer outside the chat.
					if composer := c.dashboard.TakeStandbyComposer(record.ID); composer != nil {
						open.AdoptLiveComposer(*composer)
					}
				}()
				// pump gives the chat longer than any of its waits.
				pump := func() {
					ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
					defer cancel()
					for ctx.Err() == nil {
						chat.ActiveChatPump(ctx, open)
					}
					if notice, _ := open.Notice(); strings.Contains(notice, "connection lost") || strings.Contains(notice, "Could not reconnect") {
						t.Fatalf("the chat shows %q", notice)
					}
				}
				c.applyRuntimeState(running)
				if open.SessionRetiring() {
					t.Fatal("a running session is being retired")
				}
				update := operation.begin(c)
				c.applyRuntimeState(update)
				pump()
				c.applyRuntimeState(update)
				pump()
				if !open.SessionRetiring() || open.SessionFeedOpen() {
					t.Fatalf("during the operation: retiring %v, feed open %v", open.SessionRetiring(), open.SessionFeedOpen())
				}
				operation.end(c)
				pump()
				if open.SessionRetiring() || !open.SessionFeedOpen() {
					t.Fatalf("after the operation: retiring %v, feed open %v", open.SessionRetiring(), open.SessionFeedOpen())
				}
			})
		})
	}
}
