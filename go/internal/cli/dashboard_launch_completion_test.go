package cli

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// launchLoop is a dashboard loop driven one message at a time: the
// registration and the reload's answer arrive on dashboard I/O, the create
// wait's answer on the lifecycle channel, and the feed changes the
// controller's records.
type launchLoop struct {
	t       *testing.T
	c       *dashboardContext
	updates *async.Unbounded[dashboardIoUpdate]
}

func newLaunchLoop(t *testing.T) *launchLoop {
	updates := async.NewUnbounded[dashboardIoUpdate]()
	return &launchLoop{t: t, updates: updates, c: &dashboardContext{
		dashboard:                 actionsPopulatedDashboard(),
		controller:                controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()},
		lifecycleOperations:       map[string]*activeLifecycleOperation{},
		remoteLifecycleOperations: map[string]remoteLifecycleObservation{},
		dashboardIo:               daemonfeed.NewFeed(daemonfeed.NewUnboundedSource(updates)),
	}}
}

// feed shows the session in state, or drops it for the empty state.
func (l *launchLoop) feed(sessionID string, state core.SessionState) {
	if state == "" {
		l.c.controller.State.Sessions.Remove(sessionID)
		return
	}
	l.c.controller.State.Sessions.Insert(sessionID, lifecycleSession(sessionID, core.DefaultWorkspaceID, state))
}

// lifecycles is the feed's set of daemon lifecycle operations.
func (l *launchLoop) lifecycles(views ...wiretypes.RuntimeLifecycleView) {
	l.c.applyRuntimeLifecycles(views)
}

func lifecycleView(sessionID string, kind wiretypes.RuntimeLifecycleKind, operationID string) wiretypes.RuntimeLifecycleView {
	return wiretypes.RuntimeLifecycleView{OperationID: operationID, SessionID: sessionID, Kind: kind, Cancellable: true}
}

func (l *launchLoop) deliver(update dashboardIoUpdate) {
	l.t.Helper()
	if err := l.updates.Send(update); err != nil {
		l.t.Fatal(err)
	}
	l.c.drainDashboardIo()
}

func (l *launchLoop) register(registered *registeredDashboardSession) {
	l.t.Helper()
	l.deliver(dashboardIoUpdateCreateSession{update: dashboardCreateSessionUpdateRegistered{registered: registered}})
}

// answer takes the create wait's answer and returns its reload, which a
// later deliver applies.
func (l *launchLoop) answer(registered *registeredDashboardSession, err error) dashboardIoUpdate {
	l.t.Helper()
	reload, current := l.c.takeLifecycleUpdate(launchEnded(registered, daemonfeed.LifecycleSuccessCreated{}, err))
	if !current {
		l.t.Fatal("the launch's answer was superseded")
	}
	// What the reload sends back once it has read the stored metadata.
	return dashboardIoUpdateLifecycleReloaded{reloaded: &lifecycleReloaded{reload: reload}}
}

// settled fails when the launch left anything to end: a local operation,
// an operation overlay or a registration still waiting for the feed. A
// launch never has a local operation.
func (l *launchLoop) settled(sessionID string) {
	l.t.Helper()
	if len(l.c.lifecycleOperations) != 0 {
		l.t.Fatalf("left local operations %v", l.c.lifecycleOperations)
	}
	if kind, ok := l.c.dashboard.SessionOperationKind(sessionID); ok {
		l.t.Fatalf("left a %v overlay", kind)
	}
	if len(l.c.pendingRuntimeUpdates) != 0 {
		l.t.Fatalf("left %d updates waiting for the feed", len(l.c.pendingRuntimeUpdates))
	}
}

func (l *launchLoop) drawn() string {
	terminal := newDashboardTerminal(120, 40)
	terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, l.c.dashboard, nil, nil, false) })
	return terminal.content()
}

// secondButton presses the open dialog's second button.
func (l *launchLoop) secondButton() tui.DashboardAction {
	l.c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyRight})
	return l.c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
}

func launchRegistration(sessionID string, retry tui.DashboardAction) *registeredDashboardSession {
	return &registeredDashboardSession{
		retryLaunch: retry,
		session:     lifecycleSession(sessionID, core.DefaultWorkspaceID, core.SessionStateProvisioning),
		cancelled:   new(atomic.Bool),
	}
}

var launchRetry = tui.DashboardActionCreateSession{WorkspaceID: core.DefaultWorkspaceID, ProfileID: "codex-1"}

// A launch the daemon registered and then failed opens Launch failed in
// whichever order the dashboard learns of it: the runtime feed showing the
// failed session before the registration is applied, the create wait's
// answer taken before the registration (with the feed showing the failure
// or still the launch), or the usual order. A final refusal says to remove
// the failed session instead of retrying it. The feed's create lifecycle
// draws the launch's progress, and no order leaves a local operation, an
// overlay or a registration waiting for the feed.
func TestARegisteredLaunchFailureOpensLaunchFailedInEveryOrder(t *testing.T) {
	const guidance = "Start a new session in the folder instead."
	orders := []struct {
		name string
		run  func(l *launchLoop, registered *registeredDashboardSession, err error)
	}{
		{"feed shows the failure before registration", func(l *launchLoop, registered *registeredDashboardSession, err error) {
			l.feed("failed", core.SessionStateError)
			l.register(registered)
			l.deliver(l.answer(registered, err))
		}},
		{"answer before registration", func(l *launchLoop, registered *registeredDashboardSession, err error) {
			l.feed("failed", core.SessionStateError)
			reloaded := l.answer(registered, err)
			l.register(registered)
			l.deliver(reloaded)
		}},
		{"answer before registration, feed still launching", func(l *launchLoop, registered *registeredDashboardSession, err error) {
			l.feed("failed", core.SessionStateProvisioning)
			reloaded := l.answer(registered, err)
			l.register(registered)
			l.deliver(reloaded)
		}},
		{"usual order", func(l *launchLoop, registered *registeredDashboardSession, err error) {
			l.feed("failed", core.SessionStateProvisioning)
			l.lifecycles(lifecycleView("failed", wiretypes.RuntimeLifecycleKindCreate, "create-1"))
			l.register(registered)
			if kind, ok := l.c.dashboard.SessionOperationKind("failed"); !ok || kind != tui.SessionOperationKindLaunching {
				l.t.Fatalf("while launching: overlay %v (%t), want Launching", kind, ok)
			}
			if len(l.c.lifecycleOperations) != 0 {
				l.t.Fatalf("while launching: local operations %v", l.c.lifecycleOperations)
			}
			l.feed("failed", core.SessionStateError)
			l.lifecycles()
			l.deliver(l.answer(registered, err))
		}},
	}
	for _, order := range orders {
		for _, final := range []bool{false, true} {
			name := order.name + map[bool]string{false: ", ordinary failure", true: ", final refusal"}[final]
			t.Run(name, func(t *testing.T) {
				l := newLaunchLoop(t)
				order.run(l, launchRegistration("failed", launchRetry), client.DaemonRefusal{Message: guidance, Code: core.CreateRecordKeptCode, Final: final})
				drawn := l.drawn()
				for _, wanted := range []string{"Launch failed", guidance, "select the failed session to"} {
					if !strings.Contains(drawn, wanted) {
						t.Fatalf("missing %q:\n%s", wanted, drawn)
					}
				}
				if offersRetry := strings.Contains(drawn, "retry"); offersRetry == final {
					t.Fatalf("advises a retry %t:\n%s", offersRetry, drawn)
				}
				l.settled("failed")
			})
		}
	}
}

// A launch that succeeds says the session is ready in every order, and a
// registration applied after the answer does not put Launching back over
// it.
func TestARegisteredLaunchSuccessIsReadyInEveryOrder(t *testing.T) {
	for _, order := range []struct {
		name string
		run  func(l *launchLoop, registered *registeredDashboardSession)
	}{
		{"usual order", func(l *launchLoop, registered *registeredDashboardSession) {
			l.feed("ready", core.SessionStateProvisioning)
			l.register(registered)
			l.feed("ready", core.SessionStateRunning)
			l.deliver(l.answer(registered, nil))
		}},
		{"answer before registration, feed still launching", func(l *launchLoop, registered *registeredDashboardSession) {
			l.feed("ready", core.SessionStateProvisioning)
			reloaded := l.answer(registered, nil)
			l.register(registered)
			l.deliver(reloaded)
		}},
		{"answer while the registration waits for the feed", func(l *launchLoop, registered *registeredDashboardSession) {
			l.register(registered)
			reloaded := l.answer(registered, nil)
			l.c.drainDashboardIo()
			l.feed("ready", core.SessionStateRunning)
			l.deliver(reloaded)
		}},
	} {
		t.Run(order.name, func(t *testing.T) {
			l := newLaunchLoop(t)
			order.run(l, launchRegistration("ready", launchRetry))
			requireNotice(t, l.c.dashboard, "Session "+core.ShortID("ready")+" is ready")
			l.settled("ready")
		})
	}
}

// A restore whose launch failed and whose record the daemon removed offers
// to restore the archive again, whether its registration was applied or was
// still waiting for a record the feed will never show. Retrying the restore
// claims the archive again, so the failed restore must have released it.
func TestAFailedRestoreWithoutItsRecordOffersToRestoreAgain(t *testing.T) {
	restore := tui.DashboardActionRestoreArchivedSession{WikiID: "wiki-1"}
	for _, order := range []struct {
		name string
		run  func(l *launchLoop, registered *registeredDashboardSession, err error)
	}{
		{"registration applied", func(l *launchLoop, registered *registeredDashboardSession, err error) {
			l.feed("restored", core.SessionStateProvisioning)
			l.register(registered)
			l.feed("restored", "")
			l.deliver(l.answer(registered, err))
		}},
		{"registration waiting for the feed", func(l *launchLoop, registered *registeredDashboardSession, err error) {
			l.register(registered)
			reloaded := l.answer(registered, err)
			l.deliver(reloaded)
		}},
	} {
		t.Run(order.name, func(t *testing.T) {
			l := newLaunchLoop(t)
			// The restore being followed is itself a retry, which claimed the
			// archive.
			l.c.dashboard.ShowLaunchFailure("an earlier failure", restore)
			if action := l.secondButton(); !reflect.DeepEqual(action, restore) {
				t.Fatalf("first retry gave %#v, want the restore", action)
			}
			order.run(l, launchRegistration("restored", restore), client.DaemonRefusal{Message: "provisioning failed", Code: core.CreateRecordRemovedCode})
			if drawn := l.drawn(); !strings.Contains(drawn, "Launch failed") || !strings.Contains(drawn, "provisioning failed") {
				t.Fatalf("no Launch failed dialog:\n%s", drawn)
			}
			if action := l.secondButton(); !reflect.DeepEqual(action, restore) {
				t.Fatalf("second button gave %#v, want the restore again", action)
			}
			l.settled("restored")
		})
	}
}

// The Launch failed dialog offers to launch again only when the daemon's
// answer says the failed launch left no session, and says to retry or remove
// the failed session when the answer says it was kept, whether or not the
// feed shows that session yet. A final refusal never offers a retry.
func TestLaunchFailedAdviceFollowsTheDaemonNotTheFeed(t *testing.T) {
	for _, shown := range []bool{false, true} {
		for _, removed := range []bool{false, true} {
			for _, final := range []bool{false, true} {
				name := fmt.Sprintf("feed shows the session %t, record removed %t, final %t", shown, removed, final)
				t.Run(name, func(t *testing.T) {
					l := newLaunchLoop(t)
					if shown {
						l.feed("failed", core.SessionStateError)
					}
					registered := launchRegistration("failed", launchRetry)
					refusal := client.DaemonRefusal{Message: "provisioning failed", Code: core.CreateRecordKeptCode, Final: final}
					if removed {
						refusal.Code = core.CreateRecordRemovedCode
					}
					l.register(registered)
					l.deliver(l.answer(registered, refusal))
					drawn := l.drawn()
					if !strings.Contains(drawn, "Launch failed") {
						t.Fatalf("no Launch failed dialog:\n%s", drawn)
					}
					if advisesRemoval := strings.Contains(drawn, "select the failed session to"); advisesRemoval == removed {
						t.Fatalf("advises removing the failed session %t:\n%s", advisesRemoval, drawn)
					}
					offered := reflect.DeepEqual(l.secondButton(), tui.DashboardAction(launchRetry))
					if want := removed && !final; offered != want {
						t.Fatalf("offers to launch again %t, want %t:\n%s", offered, want, drawn)
					}
				})
			}
		}
	}
}

// An end of the create wait that the daemon did not code from the session
// record says nothing about the launch: a daemon the follow could not reach
// again, an answer without a create code (a failed read of the store), or a
// code for something else. The dashboard says to check the session's status
// and opens no Launch failed dialog, whose advice would be a guess.
func TestAnUncodedLaunchEndIsReportedAsUnknown(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{"daemon not reached again", errors.New("connect to the daemon: connection refused")},
		{"answer without a create code", client.DaemonRefusal{Message: "database is locked"}},
		{"answer with another code", client.DaemonRefusal{Message: "refused", Code: core.InterruptSuspendRefusalCode, Final: true}},
	} {
		t.Run(test.name, func(t *testing.T) {
			l := newLaunchLoop(t)
			l.feed("unknown", core.SessionStateProvisioning)
			registered := launchRegistration("unknown", launchRetry)
			l.register(registered)
			l.deliver(l.answer(registered, test.err))
			if l.c.dashboard.ModalOpen() {
				t.Fatalf("opened a dialog:\n%s", l.drawn())
			}
			requireNotice(t, l.c.dashboard, "The daemon accepted the operation for "+l.c.sessionNoticeName("unknown")+"; check session status for its result")
			l.settled("unknown")
		})
	}
}

// A registration applied after the feed shows the session running claims
// nothing on its row: when another client starts an operation there while
// the create wait has not answered, the dashboard shows that operation, and
// the launch's late answer leaves it.
func TestALateRegistrationLeavesAnotherClientsOperationVisible(t *testing.T) {
	l := newLaunchLoop(t)
	l.feed("running", core.SessionStateRunning)
	registered := launchRegistration("running", launchRetry)
	l.register(registered)
	l.lifecycles(lifecycleView("running", wiretypes.RuntimeLifecycleKindSuspend, "suspend-1"))
	if kind, ok := l.c.dashboard.SessionOperationKind("running"); !ok || kind != tui.SessionOperationKindSuspending {
		t.Fatalf("overlay %v (%t), want the other client's Suspending", kind, ok)
	}
	l.deliver(l.answer(registered, nil))
	if kind, ok := l.c.dashboard.SessionOperationKind("running"); !ok || kind != tui.SessionOperationKindSuspending {
		t.Fatalf("after the launch's answer: overlay %v (%t), want Suspending", kind, ok)
	}
	l.lifecycles()
	if kind, ok := l.c.dashboard.SessionOperationKind("running"); ok {
		t.Fatalf("after the suspend ended: overlay %v", kind)
	}
}

// A registration applied after a person started another operation on the
// row leaves that operation in place; the launch's answer is then the older
// one and changes nothing.
func TestARegistrationDoesNotReplaceANewerOperation(t *testing.T) {
	l := newLaunchLoop(t)
	l.feed("busy", core.SessionStateProvisioning)
	registered := launchRegistration("busy", launchRetry)
	destroy := l.c.beginLifecycleOperation("busy", tui.SessionOperationKindDestroying)
	l.register(registered)
	if operation := l.c.lifecycleOperations["busy"]; operation == nil || operation.cancelled != destroy.cancelled {
		t.Fatalf("local operation %+v, want the destroy's", operation)
	}
	if _, current := l.c.takeLifecycleUpdate(launchEnded(registered, nil, client.DaemonRefusal{Message: "cancelled", Code: core.CreateRecordKeptCode})); current {
		t.Fatal("the launch's answer was taken as current")
	}
	if operation := l.c.lifecycleOperations["busy"]; operation == nil || operation.cancelled != destroy.cancelled {
		t.Fatalf("after the launch's answer: local operation %+v, want the destroy's", operation)
	}
	if kind, ok := l.c.dashboard.SessionOperationKind("busy"); !ok || kind != tui.SessionOperationKindDestroying {
		t.Fatalf("after the launch's answer: overlay %v (%t), want Destroying", kind, ok)
	}
}

// claimRestore retries restore from a Launch failed dialog, which claims
// its archive, and reports whether the claim was free.
func (l *launchLoop) claimRestore(restore tui.DashboardActionRestoreArchivedSession) bool {
	l.c.dashboard.ShowLaunchFailure("an earlier failure", restore)
	return reflect.DeepEqual(l.secondButton(), restore)
}

// Each restore releases its archive claim once, at its registration or at
// its answer, whichever the loop applies first. Its other event must leave
// alone the claim a later restore of the same archive took in between,
// whichever event that is.
func TestALaunchReleasesItsArchiveClaimOnlyOnce(t *testing.T) {
	restore := tui.DashboardActionRestoreArchivedSession{WikiID: "wiki-1"}
	for _, order := range []struct {
		name string
		// run takes the first restore through its first event, then lets
		// claimAgain take the archive, then applies the first restore's
		// other event.
		run func(l *launchLoop, first *registeredDashboardSession, claimAgain func())
	}{
		{"registration, then the answer", func(l *launchLoop, first *registeredDashboardSession, claimAgain func()) {
			l.feed("first", core.SessionStateProvisioning)
			l.register(first)
			claimAgain()
			l.feed("first", core.SessionStateRunning)
			l.deliver(l.answer(first, nil))
		}},
		{"the answer, then a delayed registration", func(l *launchLoop, first *registeredDashboardSession, claimAgain func()) {
			l.register(first)
			l.answer(first, client.DaemonRefusal{Message: "provisioning failed", Code: core.CreateRecordRemovedCode})
			claimAgain()
			l.c.drainDashboardIo()
			if len(l.c.pendingRuntimeUpdates) != 0 {
				l.t.Fatal("the delayed registration was not applied")
			}
		}},
	} {
		t.Run(order.name, func(t *testing.T) {
			l := newLaunchLoop(t)
			if !l.claimRestore(restore) {
				t.Fatal("the first restore could not claim the archive")
			}
			order.run(l, launchRegistration("first", restore), func() {
				if !l.claimRestore(restore) {
					t.Fatal("the first restore did not release the archive")
				}
			})
			if l.claimRestore(restore) {
				t.Fatal("the first restore released the second restore's claim")
			}
		})
	}
}
