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

// retirementUpdate is the runtime state of one session, with the transition the
// daemon reports for it, if any.
func retirementUpdate(record core.SessionRecord, transition *core.SessionTransitionKind) daemonfeed.RuntimeStateUpdate {
	update := daemonfeed.RuntimeStateUpdate{
		Records:                core.NewSnapshotMap[string, core.SessionRecord](),
		Subagents:              core.NewSnapshotMap[string, core.SubagentMetadata](),
		Verdicts:               core.NewSnapshotMap[string, wiretypes.SessionVerdict](),
		WorkspaceNames:         map[string]string{record.WorkspaceID: record.WorkspaceID},
		DefaultWorkspaceExists: true,
	}
	update.Records.Insert(record.ID, record)
	update.Verdicts.Insert(record.ID, wiretypes.SessionVerdict{Transition: transition})
	return update
}

func retirementDashboard() *dashboardContext {
	workspace := core.DefaultWorkspaceID
	c := noticeOperations()
	c.chats = map[string]*chat.ActiveChat{}
	c.remoteLifecycleOperations = map[string]remoteLifecycleObservation{}
	c.knownWorkspaceLayouts = map[string]struct{}{workspace: {}}
	c.departedRecords = map[string]core.SessionRecord{}
	c.dashboard.SetActiveWorkspace(&workspace)
	return c
}

// pumpPastEveryWait runs the chat for longer than any of its waits. It must be
// called in a synctest bubble.
func pumpPastEveryWait(t *testing.T, open *chat.ActiveChat) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for ctx.Err() == nil {
		chat.ActiveChatPump(ctx, open)
	}
	if notice, _ := open.Notice(); strings.Contains(notice, "connection lost") || strings.Contains(notice, "Could not reconnect") {
		t.Fatalf("the chat shows %q", notice)
	}
}

// While an operation ends the session's actor on purpose, its record can still
// say that the session runs. Every runtime update then arrives with both facts,
// and the open chat must not look for another actor until the operation is over.
func TestAnOpenChatWaitsForTheEndOfAnOperationThatRetiresItsActor(t *testing.T) {
	record := restLiveSession("session-1", "2026-08-14T00:00:00Z")
	record.Target = core.TargetLocatorLocalBare{}
	running := retirementUpdate(record, nil)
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
	remote := func(kind wiretypes.RuntimeLifecycleKind, transition core.SessionTransitionKind) func(*dashboardContext) daemonfeed.RuntimeStateUpdate {
		return func(*dashboardContext) daemonfeed.RuntimeStateUpdate {
			update := retirementUpdate(record, &transition)
			update.Lifecycles = []wiretypes.RuntimeLifecycleView{{OperationID: "remote", SessionID: record.ID, Kind: kind}}
			return update
		}
	}
	remoteSuspend := remote(wiretypes.RuntimeLifecycleKindSuspend, core.SessionTransitionKindSuspending)
	endRemotely := func(c *dashboardContext) { c.applyRuntimeState(running) }
	for name, operation := range map[string]struct {
		begin func(*dashboardContext) daemonfeed.RuntimeStateUpdate
		end   func(*dashboardContext)
	}{
		"local suspend":  {local(tui.SessionOperationKindSuspending), failLocally},
		"local move":     {local(tui.SessionOperationKindMoving), failLocally},
		"remote suspend": {remoteSuspend, endRemotely},
		"remote move":    {remote(wiretypes.RuntimeLifecycleKindMove, core.SessionTransitionKindMoving), endRemotely},
		"remote suspend behind an unanswered local resume": {func(c *dashboardContext) daemonfeed.RuntimeStateUpdate {
			c.beginLifecycleOperation(record.ID, tui.SessionOperationKindResuming)
			return remoteSuspend(c)
		}, endRemotely},
		"suspend that no operation reports": {func(*dashboardContext) daemonfeed.RuntimeStateUpdate {
			closing, suspending := record, core.SessionTransitionKindSuspending
			closing.State = core.SessionStateClosing
			return retirementUpdate(closing, &suspending)
		}, endRemotely},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := retirementDashboard()
				open := actionsOpenChat(record.ID)
				defer open.Close()
				c.chats[record.ID] = open
				defer func() {
					// A move parks the composer outside the chat.
					if composer := c.dashboard.TakeStandbyComposer(record.ID); composer != nil {
						open.AdoptLiveComposer(*composer)
					}
				}()
				c.applyRuntimeState(running)
				if open.SessionRetiring() {
					t.Fatal("a running session is being retired")
				}
				update := operation.begin(c)
				c.applyRuntimeState(update)
				pumpPastEveryWait(t, open)
				c.applyRuntimeState(update)
				pumpPastEveryWait(t, open)
				if !open.SessionRetiring() || open.SessionFeedOpen() {
					t.Fatalf("during the operation: retiring %v, feed open %v", open.SessionRetiring(), open.SessionFeedOpen())
				}
				operation.end(c)
				pumpPastEveryWait(t, open)
				if open.SessionRetiring() || !open.SessionFeedOpen() {
					t.Fatalf("after the operation: retiring %v, feed open %v", open.SessionRetiring(), open.SessionFeedOpen())
				}
			})
		})
	}
}

// A sub-agent can be parked while its chat is still attaching. The operation is
// over when the chat arrives, so nothing but the record says that the actor the
// chat was prepared with is gone on purpose.
func TestAChatThatArrivesAfterItsSubagentWasParkedLooksForNoActor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		record := restLiveSession("session-1", "2026-08-14T00:00:00Z")
		record.Target = core.TargetLocatorLocalBare{}
		c := retirementDashboard()
		c.transcriptPositions = map[string]chat.TranscriptPosition{}
		c.questionTargetsSeen = map[string]map[string]struct{}{}
		update := func() {
			state := retirementUpdate(record, nil)
			state.Subagents.Insert(record.ID, core.SubagentMetadata{ChildSessionID: record.ID, ParentSessionID: "session-2"})
			c.applyRuntimeState(state)
		}
		update()
		pane := c.dashboard.FocusedPane()
		c.dashboard.SetPaneSession(pane, &record.ID)
		attachment := c.sessionAttachmentFor(record.ID)
		attachment.bind(pane, requirePaneAssignment(t, c.dashboard, pane))
		finish := make(chan struct{})
		landed := make(chan pendingAttachResult, 1)
		sessionAttachmentSpawn(attachment, record.ID, attachTimeout, gatedAttachWork(finish), reportAttachResult(landed))

		record.State = core.SessionStateParked
		update()
		close(finish)
		// The replacement fixture answers every lookup, so a chat that looks for
		// another actor opens its feed again.
		fixture := client.NewReplacementSessionTestFixture(record.ID, 1)
		prepared := chat.ActiveChatPrepareWithPersistence(fixture.Stopped, "bundle-1", nil, fixture.Control, chat.SessionHeaderIdentity{}, "", chat.NewNotices(), nil)
		c.applyDashboardIoUpdate(dashboardIoUpdateChatOpened{generation: (<-landed).generation, sessionID: record.ID, prepared: &prepared})
		open := c.chats[record.ID]
		if open == nil {
			t.Fatal("the chat was not installed")
		}
		defer open.Close()
		if !open.SessionRetiring() {
			t.Fatal("the new chat was not told that its session was parked")
		}
		pumpPastEveryWait(t, open)
		if open.SessionFeedOpen() {
			t.Fatal("the chat looked for another actor")
		}
	})
}
