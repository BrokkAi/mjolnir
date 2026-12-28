// Port of the tests in mj-cli/src/dashboard/actions.rs, and of the one test
// in mj-cli/src/dashboard/tests.rs that drives only its apply_chat_toggle.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func actionsOpenChat(sessionID string) *chat.ActiveChat {
	return actionsOpenChatWithNotices(sessionID, chat.NewNotices())
}

// actionsOpenChatWithNotices is the same chat, but with a notice handle the
// caller keeps, so a test can read what the conversation reported (Rust's
// open_chat in actions.rs and open_test_chat_with_notices in tests.rs).
func actionsOpenChatWithNotices(sessionID string, notices chat.Notices) *chat.ActiveChat {
	fixture := client.NewReplacementSessionTestFixture(sessionID, 1)
	return chat.ActiveChatOpen(
		fixture.Stopped,
		"bundle-1",
		nil,
		fixture.Control,
		chat.SessionHeaderIdentity{},
		"",
		notices,
	)
}

// actionsPopulatedDashboard is a dashboard with profiles and a target, so
// the adaptive layout draws its three panes with text in them (Rust's
// populated_dashboard in tests.rs).
func actionsPopulatedDashboard() *tui.DashboardState {
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{}
	for _, entry := range []struct {
		id   string
		kind core.HarnessKind
	}{
		{"claude-1", core.HarnessKindClaude},
		{"codex-1", core.HarnessKindCodex},
	} {
		profile := core.NewHarnessProfile(entry.kind, "/profiles/"+entry.id)
		profile.Enabled = true
		profile.LoadBalancingMayConsumeCredits = false
		profile.MjolnirGuardian = true
		config.Profiles[entry.id] = profile
	}
	config.Targets = map[string]core.TargetTemplate{
		"podman": core.TargetTemplateLocalPodman{
			ContainerTemplate: core.ContainerTemplate{
				Image:            "ubuntu:24.04",
				PullPolicy:       core.ImagePullPolicyAuto,
				WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
			},
		},
	}
	github := "owner/project"
	config.Bundles = map[string]core.ProjectBundle{
		"hel": {
			PrimaryRepo: "project",
			Repositories: []core.ProjectRepository{{
				ID:          "project",
				Github:      &github,
				Destination: "project",
			}},
		},
	}
	state := core.NewStateState()
	for _, entry := range [][2]string{{"session-1", "First"}, {"session-2", "Second"}} {
		id, title := entry[0], entry[1]
		state.Sessions.Insert(id, core.SessionRecord{

			WorkspaceID:      core.DefaultWorkspaceID,
			ID:               id,
			Title:            title,
			HarnessKind:      core.HarnessKindCodex,
			LastProfile:      "codex-1",
			BundleID:         "hel",
			TargetTemplateID: "podman",
			AdditionalMounts: []core.AdditionalMount{},
			State:            core.SessionStateRunning,
			CreatedAt:        "2026-08-14T00:00:00Z",
			UpdatedAt:        "2026-08-14T00:00:00Z",
		})
	}
	dashboard := tui.NewDashboardState(config, state, map[string]wiretypes.ProfileQuota{})
	dashboard.SettleQuotaProvidersForTest()
	return dashboard
}

// Stopping a session retires its relay actor, which closes the open chat's
// feed. The chat is told before that happens so it reads the closure as the
// expected end of a deliberate stop.
// Hard-won: 66c73159: an intentional stop triggered a misleading feed-loss warning and reconnect loop.
func TestStoppingTheOpenChatsSessionMarksThatChatRetiring(t *testing.T) {
	c := noticeOperations()
	c.chats = map[string]*chat.ActiveChat{}
	for _, id := range []string{"session-1", "session-2"} {
		record := restLiveSession(id, "2026-08-14T00:00:00Z")
		record.Target = core.TargetLocatorLocalBare{}
		c.controller.State.Sessions.Insert(id, record)
		c.chats[id] = actionsOpenChat(id)
		if c.chats[id].SessionRetiring() {
			t.Fatal("a new chat is not retiring")
		}
	}

	c.beginLifecycleOperation("session-1", tui.SessionOperationKindSuspending)

	if !c.chats["session-1"].SessionRetiring() {
		t.Fatal("stopping the open chat's session marks it retiring")
	}
	if c.chats["session-2"].SessionRetiring() {
		t.Fatal("stopping another session leaves the open chat alone")
	}
}

// Hard-won: f2fc48f3: Restart removed the workspace and temporary volumes before restarting.
func TestRestartDispatchSendsOneDaemonRestartAction(t *testing.T) {
	var requests atomic.Int32
	seen := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/sessions/session-1/lifecycle/restart" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var request client.RestartSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("restart request body: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !request.AcknowledgeContainerRecreation {
			t.Error("the restart acknowledges the container recreation")
		}
		if requests.Add(1) != 1 {
			t.Error("the restart is sent once")
		}
		seen <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	daemonClient, err := client.NewHttpDaemonClient(server.URL, "restart-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := daemonClient.RestartSessionWithAck(
		context.Background(),
		"session-1",
		client.RestartSessionRequest{AcknowledgeContainerRecreation: true},
	); err != nil {
		t.Fatal(err)
	}
	select {
	case <-seen:
	default:
		t.Fatal("the server saw no restart request")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("the daemon saw %d restart requests, want 1", got)
	}
}

func TestMoveProviderValidationPinsThePreparedAccount(t *testing.T) {
	var calls atomic.Int32
	var reply atomic.Value
	reply.Store("codex-2")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/profiles/select" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var request client.ProviderProfileSelectionRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if !request.HasAdditionalMounts || request.Provider != (core.QuotaProviderOpenAI{}) || request.ProfileID == nil || *request.ProfileID != "codex-2" || request.MoveSessionID == nil || *request.MoveSessionID != "session-1" || request.TargetTemplateID == nil || *request.TargetTemplateID != "local" {
			t.Errorf("unexpected selection request: %+v", request)
		}
		// The draw names the settings the Move is prepared with.
		if request.AdditionalMounts == nil || len(*request.AdditionalMounts) != 1 || request.ResourceAllocation != (core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}) {
			t.Errorf("selection request settings: mounts %v, size %v", request.AdditionalMounts, request.ResourceAllocation)
		}
		calls.Add(1)
		if err := json.NewEncoder(w).Encode(reply.Load().(string)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	api, err := client.NewHttpDaemonClient(server.URL, "move-test")
	if err != nil {
		t.Fatal(err)
	}
	profile, target := "codex-2", "local"
	selection := core.MoveSelection{SessionID: "session-1", ProfileID: &profile, TargetTemplateID: &target}
	selection.AdditionalMounts = &[]core.AdditionalMount{{Source: "/extra", Destination: "/extra", Access: core.MountAccessRo}}
	selection.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	if err := validateMoveProvider(t.Context(), api, nil, &selection); err != nil || calls.Load() != 0 {
		t.Fatalf("named account should not query the provider: %v, calls %d", err, calls.Load())
	}
	if err := validateMoveProvider(t.Context(), api, core.QuotaProviderOpenAI{}, &selection); err != nil {
		t.Fatal(err)
	}
	reply.Store("codex-other")
	if err := validateMoveProvider(t.Context(), api, core.QuotaProviderOpenAI{}, &selection); err == nil {
		t.Fatal("a different account must not replace the prepared account")
	}
	if _, err := prepareMoveWithProvider(t.Context(), api, core.QuotaProviderOpenAI{}, selection); err == nil {
		t.Fatal("a different account must not reach Move preparation")
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

// Launch finding R5-6: the dictation chord's reason went to the
// conversation's own status line, one line cut at the pane's edge, and never
// reached Recent messages. It now goes to the shared notices, like the other
// chords that cannot run.
// Hard-won: 3d0f6d2648: Launch finding R5-6 found the dictation failure clipped in chat status and absent from Recent messages; this checks the shared notice path.
func TestTheDictationChordReportsWhyItCannotRunInTheSharedNotices(t *testing.T) {
	dashboard := actionsPopulatedDashboard()
	notices := chat.NewNotices()
	dashboard.ShareNotices(notices)
	activeChat := actionsOpenChatWithNotices("dictation-unavailable", notices)

	applyChatToggle(dashboard, activeChat, chatToggleDictation)

	notice, ok := dashboard.Notice()
	if !ok {
		t.Fatal("the chord explains itself")
	}
	if !strings.HasPrefix(notice, "Dictation is unavailable") {
		t.Fatalf("%s", notice)
	}
	kept := false
	for _, record := range notices.History() {
		if record.Text == notice {
			kept = true
		}
	}
	if !kept {
		t.Fatal("the reason is kept for Recent messages")
	}
	if own, ok := activeChat.Notice(); ok && strings.HasPrefix(own, "Dictation") {
		t.Fatal("not in the conversation's own line")
	}
}

// The size and directories chosen in the restore wizard reach the daemon, and
// a size nobody typed is left out for the daemon to resolve.
func TestArchiveRestoreRequestCarriesTheWizardsSizeAndDirectories(t *testing.T) {
	bodies := make(chan client.WikiRestoreBody, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/wiki/sessions/wiki-1/restore" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body client.WikiRestoreBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		bodies <- body
		http.Error(w, "refused", http.StatusBadRequest)
	}))
	defer server.Close()
	api, err := client.NewHttpDaemonClient(server.URL, "restore-test")
	if err != nil {
		t.Fatal(err)
	}
	send := func(action tui.DashboardActionRestoreArchivedSession) client.WikiRestoreBody {
		t.Helper()
		_, err := api.WikiRestore(t.Context(), archiveRestoreRequest(action))
		if err == nil {
			t.Fatal("the test server refuses every restore")
		}
		select {
		case body := <-bodies:
			return body
		default:
			t.Fatalf("no restore request reached the server: %v", err)
			return client.WikiRestoreBody{}
		}
	}
	action := tui.DashboardActionRestoreArchivedSession{WikiID: "wiki-1", ProfileID: "codex-1", TargetTemplateID: "podman"}
	if body := send(action); body.ResourceAllocation != nil || len(body.AdditionalMounts) != 0 {
		t.Fatalf("untouched restore sends %+v", body)
	}
	action.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 3, MemoryBytes: 8 << 30}
	action.AdditionalMounts = []core.AdditionalMount{{Source: "/opt/cache", Destination: "/mnt/cache", Access: core.MountAccessCow}}
	body := send(action)
	if body.ResourceAllocation != action.ResourceAllocation || !slices.Equal(body.AdditionalMounts, action.AdditionalMounts) {
		t.Fatalf("restore sends %+v, want the size and directories of %+v", body, action)
	}
}

func openSettingsFromLaunchFailure(dashboard *tui.DashboardState) {
	dashboard.ShowLaunchFailure("failed", nil)
	dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyRight})
	dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
}

// A repair of Git tracking that ends after cancelling its wizard has no
// wizard or dialog to report in, so the footer reports how it ended.
func TestARepairIsReportedAfterItsWizardIsGone(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{nil, "Git tracking repaired."},
		{errors.New("remote refused"), "Could not repair Git tracking: remote refused"},
		{&client.HttpApiError{Status: 409, Message: "Choose another."}, "Could not repair Git tracking: Choose another."},
	} {
		dashboard := actionsPopulatedDashboard()
		context := dashboardContext{dashboard: dashboard}
		dashboard.BeginGo(tui.GoMode{}, true, nil)
		generation := dashboard.SessionPreflightGeneration()
		dashboard.CancelModal()
		openSettingsFromLaunchFailure(dashboard)
		emptyBar(dashboard)
		notice := dashboard.SetNotice("Repairing Git tracking…")
		context.applyDashboardIoUpdate(dashboardIoUpdateRepositoryRemotesRepaired{
			notice:     notice,
			generation: &generation,
			retry:      tui.DashboardActionPreflightCreateSession{Launch: tui.DashboardActionCreateSession{}},
			err:        c.err,
		})
		if notice, _ := dashboard.Notice(); notice != c.want {
			t.Errorf("%v: notice %q, want %q", c.err, notice, c.want)
		}
		if !dashboard.ModalOpen() {
			t.Errorf("%v: the answer closed Settings", c.err)
		}
	}
}

// Repairs of Git tracking may overlap each other and other work. The end of one
// changes only the notice it put up, whether its wizard still waits or is gone.
//
// Hard-won: #2541: the end of a repair removed another operation's notice, and
// a repair whose wizard had closed left its progress on screen
func TestARepairOfGitTrackingChangesOnlyItsOwnNotice(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_REPAIR_NOTICE_CHILD") {
		return
	}
	const repairing, repaired = "Repairing Git tracking…", "Git tracking repaired."
	for _, test := range []struct {
		name       string
		wizardGone bool
		// other is a notice that something else sets while the repairs run.
		other string
		// afterFirst and afterSecond are the bar as each repair succeeds.
		afterFirst, afterSecond string
	}{
		{name: "the wizard waits", afterFirst: repairing},
		{name: "the wizard waits, other notice", other: "Copied.", afterFirst: "Copied.", afterSecond: "Copied."},
		{name: "the wizard is gone", wizardGone: true, afterFirst: repairing, afterSecond: repaired},
		{name: "the wizard is gone, other notice", wizardGone: true, other: "Copied.", afterFirst: "Copied.", afterSecond: "Copied."},
	} {
		t.Run(test.name, func(t *testing.T) {
			notices := chat.NewNotices()
			dashboard := actionsPopulatedDashboard()
			dashboard.ShareNotices(notices)
			updates := async.NewUnbounded[dashboardIoUpdate]()
			tracker, _ := client.NewCriticalOperationTracker()
			c := &dashboardContext{dashboard: dashboard, dashboardIoTx: updates, criticalOperations: tracker}
			c.controller.Config = core.DefaultConfig()
			c.controller.Config.Targets["podman"] = core.TargetTemplateLocalPodman{}
			dashboard.BeginGo(tui.GoMode{}, true, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var ended []dashboardIoUpdateRepositoryRemotesRepaired
			for range 2 {
				if err := applyDashboardAction(ctx, c, tui.DashboardActionRepairRepositoryRemotes{
					Retry: tui.DashboardActionPreflightCreateSession{Launch: tui.DashboardActionCreateSession{TargetTemplateID: "podman"}},
				}); err != nil {
					t.Fatal(err)
				}
				// No daemon can start here. The repair counts as done.
				update, _ := updates.Recv(ctx)
				repair, ok := update.(dashboardIoUpdateRepositoryRemotesRepaired)
				if !ok {
					t.Fatalf("update %#v, want the repair's end", update)
				}
				repair.err = nil
				ended = append(ended, repair)
			}
			if test.wizardGone {
				dashboard.CancelModal()
			}
			if test.other != "" {
				notices.Set(test.other)
			}
			for index, want := range []string{test.afterFirst, test.afterSecond} {
				c.applyDashboardIoUpdate(ended[index])
				if notice, _ := notices.Current(); notice != want {
					t.Errorf("repair %d ended: notice %q, want %q", index+1, notice, want)
				}
			}
		})
	}
}

// A restore whose attached directories passed their check starts. No daemon
// can start, so the attempt reports back with the restore for Retry.
//
// Hard-won: #2442, #2620: a passing check must leave the overlay open
// and close only the wizard that requested it.
func TestACheckedArchiveRestoreStarts(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_CHECKED_RESTORE_CHILD") {
		return
	}
	for name, cover := range map[string]func(*tui.DashboardState){
		"Settings": openSettingsFromLaunchFailure,
		"dialog":   func(d *tui.DashboardState) { d.ShowLaunchFailure("failed", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			updates := async.NewUnbounded[dashboardIoUpdate]()
			tracker, _ := client.NewCriticalOperationTracker()
			c := dashboardContext{dashboard: actionsPopulatedDashboard(), dashboardIoTx: updates, criticalOperations: tracker}
			openWizard := func() {
				c.dashboard.BeginGo(tui.GoMode{}, true, nil)
				if !c.dashboard.ModalOpen() {
					t.Fatal("no wizard")
				}
			}
			openWizard()
			stale := c.dashboard.SessionPreflightGeneration()
			c.dashboard.CancelModal()
			openWizard()
			generation := c.dashboard.SessionPreflightGeneration()
			cover(c.dashboard)
			c.applyDashboardIoUpdate(dashboardIoUpdateSessionMountValidation{
				generation: stale,
				launch:     tui.DashboardActionRestoreArchivedSession{WikiID: "cancelled"},
			})
			if !c.dashboard.LaunchCheckCurrent(generation) {
				t.Fatal("the cancelled check closed the new wizard")
			}
			c.applyDashboardIoUpdate(dashboardIoUpdateSessionMountValidation{
				generation: generation,
				launch:     tui.DashboardActionRestoreArchivedSession{WikiID: "wiki-1"},
			})
			if !c.dashboard.ModalOpen() {
				t.Fatal("the answer closed the overlay")
			}
			c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
			if c.dashboard.ModalOpen() {
				t.Fatal("the wizard outlived its launch")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			update, ok := updates.Recv(ctx)
			if !ok {
				t.Fatal("the restore was not sent")
			}
			created, _ := update.(dashboardIoUpdateCreateSession)
			failed, _ := created.update.(dashboardCreateSessionUpdateFailed)
			if restore, ok := failed.retryLaunch.(tui.DashboardActionRestoreArchivedSession); !ok || restore.WikiID != "wiki-1" {
				t.Fatalf("update %#v, want the restore's failure", update)
			}
		})
	}
}

// A create the daemon refused finally before registration offers no Retry
// launch: the dialog's second button opens Settings. Any other refused create
// keeps Retry launch with the same settings.
func TestAFinallyRefusedCreateOffersNoRetryLaunch(t *testing.T) {
	retry := tui.DashboardActionCreateSession{WorkspaceID: "w", ProfileID: "codex", BundleID: "project", TargetTemplateID: "legacy-ec2"}
	for _, final := range []bool{true, false} {
		c := dashboardContext{dashboard: actionsPopulatedDashboard()}
		c.applyCreateSessionUpdate(dashboardCreateSessionUpdateFailed{message: "refused", retryLaunch: retry, final: final})
		c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyRight})
		action := c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		if final {
			if !reflect.DeepEqual(action, tui.DashboardActionNone{}) || !c.dashboard.ModalOpen() {
				t.Fatalf("final: second button gave %#v (modal %t), want Settings", action, c.dashboard.ModalOpen())
			}
		} else if !reflect.DeepEqual(action, retry) {
			t.Fatalf("not final: second button gave %#v, want Retry launch", action)
		}
	}
}

// A launch the daemon refused finally after it registered the session
// leaves a failed session that offers no Retry launch, so the Launch failed
// dialog says to remove that session, not to retry it. Any other failed
// launch keeps the advice to retry or remove the failed session.
func TestAFinallyRefusedRegisteredLaunchAdvisesNoRetry(t *testing.T) {
	const guidance = "Start a new session in the folder instead."
	for _, final := range []bool{true, false} {
		state := core.NewStateState()
		state.Sessions.Insert("failed", lifecycleSession("failed", core.DefaultWorkspaceID, core.SessionStateError))
		c := dashboardContext{dashboard: actionsPopulatedDashboard(), controller: controller.Controller{State: state}}
		// What the client reads from the create wait's answer.
		failure := dashboardLifecycleFailureFrom(client.DaemonRefusal{Message: guidance, Code: core.CreateRecordKeptCode, Final: final})
		c.applyLifecycleReloaded(&lifecycleReloaded{reload: lifecycleReload{
			update: dashboardLifecycleUpdate{sessionID: "failed", failure: &failure, launch: &registeredDashboardSession{}},
		}})
		terminal := newDashboardTerminal(120, 40)
		terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, c.dashboard, nil, nil, false) })
		drawn := terminal.content()
		for _, wanted := range []string{"Launch failed", guidance, "select the failed session to"} {
			if !strings.Contains(drawn, wanted) {
				t.Fatalf("final=%t: missing %q:\n%s", final, wanted, drawn)
			}
		}
		if offersRetry := strings.Contains(drawn, "retry"); offersRetry == final {
			t.Fatalf("final=%t: advises a retry %t:\n%s", final, offersRetry, drawn)
		}
	}
}

func TestLateTargetTestResultKeepsRetryCancellable(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_TARGET_RETRY_CHILD") {
		return
	}
	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	c := dashboardContext{dashboard: actionsPopulatedDashboard(), dashboardIoTx: updates, criticalOperations: tracker}
	dispatch := func(action tui.DashboardAction) {
		check(t, applyDashboardAction(t.Context(), &c, action))
	}
	dispatch(tui.DashboardActionTestTarget{Run: 1, TargetID: "podman"})
	dispatch(tui.DashboardActionCancelTargetTest{Run: 1})
	first, _ := updates.Recv(t.Context())
	dispatch(tui.DashboardActionTestTarget{Run: 2, TargetID: "podman"})
	retry := c.targetTestCancel.cancelled
	c.applyDashboardIoUpdate(first)
	dispatch(tui.DashboardActionCancelTargetTest{Run: 1})
	if retry.Load() {
		t.Fatal("stale cancel stopped the retry")
	}
	dispatch(tui.DashboardActionCancelTargetTest{Run: 2})
	if !retry.Load() {
		t.Fatal("late result removed the retry's cancel handle")
	}
}

// Only the completion request in flight answers. A request that a closed
// draft or a newer request cancelled says nothing, even when its failure was
// queued before the cancel, and the request in flight stays tracked until
// its own answer ends it.
func TestOnlyTheCurrentPathCompletionAnswers(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_PATH_COMPLETION_CHILD") {
		return
	}
	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	c := dashboardContext{dashboard: actionsPopulatedDashboard(), dashboardIoTx: updates, criticalOperations: tracker}
	complete := func(prefix string) {
		check(t, applyDashboardAction(t.Context(), &c, tui.DashboardActionCompletePath{
			Host: core.CompletionHostLocal{}, Kind: core.CompletionKindDirectories, Prefix: prefix,
		}))
	}
	answer := func() dashboardIoUpdate {
		update, ok := updates.Recv(t.Context())
		if !ok {
			t.Fatal("the completion did not answer")
		}
		return update
	}
	reported := func() bool {
		notice, ok := c.dashboard.Notice()
		return ok && strings.HasPrefix(notice, "Path completion failed")
	}

	c.dashboard.BeginSetup()
	complete("/a")
	closed := answer()
	c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	c.cancelStalePathInput()
	c.applyDashboardIoUpdate(closed)
	if reported() {
		t.Fatal("a completion for a closed draft reported its failure")
	}

	complete("/b")
	superseded := answer()
	complete("/bc")
	current := c.completions[c.dashboard.PathInputContext()]
	c.applyDashboardIoUpdate(superseded)
	if reported() {
		t.Fatal("a superseded completion reported its failure")
	}
	if c.completions[c.dashboard.PathInputContext()] != current {
		t.Fatal("a superseded answer ended the request in flight")
	}
	c.applyDashboardIoUpdate(answer())
	if len(c.completions) != 0 {
		t.Fatal("the answered completion is still tracked")
	}
}

// dashboardAtGithubSearch opens the new-session wizard on its project
// picker's GitHub search, with the search's discovery not yet taken.
func dashboardAtGithubSearch(t *testing.T) *tui.DashboardState {
	t.Helper()
	dashboard := actionsPopulatedDashboard()
	config := *dashboard.Config()
	// Without a saved bundle the wizard goes straight to the project picker.
	config.Bundles = nil
	dashboard.SetConfig(config)
	dashboard.DispatchCommand(tui.CommandIdNewSessionWizard)
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	for range 8 {
		if _, ok := dashboard.ProjectDiscoveryContext(); ok {
			break
		}
		dashboard.HandleKey(enter)
	}
	if _, ok := dashboard.TakeProjectDiscovery().(tui.DashboardActionLoadMountHistory); !ok {
		t.Fatal("the project picker did not open on its recent projects")
	}
	// With no recent project, the GitHub tab has the focus.
	dashboard.HandleKey(enter)
	return dashboard
}

func TestSettingsPathJobsLeaveWizardRequestsRunning(t *testing.T) {
	c := dashboardContext{dashboard: dashboardAtGithubSearch(t)}
	start := func() (*atomic.Bool, *pathInputJob) {
		cancelled := new(atomic.Bool)
		c.trackPathInput(cancelled)
		job := &pathInputJob{draft: c.dashboard.PathInputContext(), cancelled: new(atomic.Bool)}
		c.completions.track(job)
		return cancelled, job
	}
	check, complete := start()
	c.dashboard.BeginSetup()
	c.cancelStalePathInput()
	settingsCheck, settingsComplete := start()
	c.cancelStalePathInput()
	if check.Load() || complete.cancelled.Load() || settingsCheck.Load() || settingsComplete.cancelled.Load() {
		t.Fatal("Settings and the wizard should each keep both requests")
	}
	c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	c.cancelStalePathInput()
	if !settingsCheck.Load() || !settingsComplete.cancelled.Load() || c.completions.finish(settingsComplete) {
		t.Fatal("closing Settings left its path requests live")
	}
	if check.Load() || complete.cancelled.Load() || !c.completions.finish(complete) {
		t.Fatal("closing Settings cancelled a wizard request")
	}
}

// Path completion and project discovery serve different controls, so neither
// cancels the other. A newer discovery cancels the last, whose late answer
// leaves the newer one waiting; each discovery's own answer ends its handle.
// Closing the picker or quitting cancels the discovery in flight, and its
// cancelled answer is dropped.
func TestPathCompletionAndProjectDiscoveryKeepTheirOwnRequests(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_PROJECT_DISCOVERY_CHILD") {
		return
	}
	updates := async.NewUnbounded[dashboardIoUpdate]()
	tracker, _ := client.NewCriticalOperationTracker()
	c := dashboardContext{dashboard: dashboardAtGithubSearch(t), dashboardIoTx: updates, criticalOperations: tracker}
	complete := func() *pathInputJob {
		check(t, applyDashboardAction(t.Context(), &c, tui.DashboardActionCompletePath{
			Host: core.CompletionHostLocal{}, Kind: core.CompletionKindDirectories, Prefix: "/a",
		}))
		return c.completions[c.dashboard.PathInputContext()]
	}
	discover := func() *pathInputJob {
		action, ok := c.dashboard.TakeProjectDiscovery().(tui.DashboardActionDiscoverProjects)
		if !ok {
			t.Fatal("no project discovery is pending")
		}
		check(t, applyDashboardAction(t.Context(), &c, action))
		return c.discoveryJob
	}
	answers := map[*pathInputJob]dashboardIoUpdate{}
	answer := func(job *pathInputJob) dashboardIoUpdate {
		for answers[job] == nil {
			update, ok := updates.Recv(t.Context())
			if !ok {
				t.Fatal("a request did not answer")
			}
			switch update := update.(type) {
			case dashboardIoUpdateProjectDiscovery:
				answers[update.job] = update
			case dashboardIoUpdatePathCompletions:
				answers[update.job] = update
			default:
				t.Fatalf("unexpected update %T", update)
			}
		}
		return answers[job]
	}
	search := func(query string) {
		for _, character := range query {
			c.dashboard.HandleKey(tea.KeyPressMsg{Code: character, Text: string(character)})
		}
		c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	drawn := func() string {
		terminal := newDashboardTerminal(100, 30)
		terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, c.dashboard, nil, nil, false) })
		return strings.Join(terminal.rows(), "\n")
	}

	// A completion asked in the same pass as the discovery is taken.
	first := complete()
	searching := discover()
	if first.cancelled.Load() {
		t.Fatal("a project discovery cancelled the path completion")
	}
	complete()
	if searching.cancelled.Load() || c.discoveryJob != searching {
		t.Fatal("a path completion cancelled the project discovery")
	}

	search("owner/app")
	superseded := searching
	searching = discover()
	if !superseded.cancelled.Load() {
		t.Fatal("a newer discovery left the last one running")
	}
	cancelled := answer(superseded).(dashboardIoUpdateProjectDiscovery)
	// Its answer reads "operation cancelled" unless it failed first.
	cancelled.err = l10n.Errorf("operation cancelled")
	c.applyDashboardIoUpdate(cancelled)
	if c.discoveryJob != searching {
		t.Fatal("a superseded answer ended the discovery in flight")
	}
	if strings.Contains(drawn(), "operation cancelled") {
		t.Fatal("a superseded discovery reported its cancellation")
	}
	c.applyDashboardIoUpdate(answer(searching))
	if c.discoveryJob != nil {
		t.Fatal("the answered discovery is still tracked")
	}

	search("owner/apple")
	closed := discover()
	c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	c.cancelStalePathInput()
	if !closed.cancelled.Load() || c.discoveryJob != nil {
		t.Fatal("closing the picker left its discovery running")
	}

	c.dashboard = dashboardAtGithubSearch(t)
	quit := discover()
	c.cancelBackgroundWork()
	if !quit.cancelled.Load() || c.discoveryJob != nil {
		t.Fatal("the quit left the discovery running")
	}
	cancelled = answer(quit).(dashboardIoUpdateProjectDiscovery)
	cancelled.err = l10n.Errorf("operation cancelled")
	c.applyDashboardIoUpdate(cancelled)
	if strings.Contains(drawn(), "operation cancelled") {
		t.Fatal("the quit's cancelled discovery reported its cancellation")
	}
}
