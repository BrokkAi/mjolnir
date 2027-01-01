// Port of the tests in mj-cli/src/dashboard/io.rs.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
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
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"

	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: #1765: interrupt refusals retain submitted suspend consent.
func TestSuspendInterruptFailureRoutesAndPreservesConsent(t *testing.T) {
	consent := core.SuspendConsent{
		DiscardUntracked: true, AbortOperations: true,
		HistoryOnly: true,
	}
	operation := func(consent core.SuspendConsent) *activeLifecycleOperation {
		return &activeLifecycleOperation{
			retirement:     nil,
			cancelled:      new(atomic.Bool),
			kind:           tui.SessionOperationKindSuspending,
			suspendConsent: &consent,
			noticeName:     chat.SessionName{Title: "session"},
		}
	}
	dashboard := tui.NewDashboardState(core.DefaultConfig(), core.NewStateState(), nil)
	showSuspensionFailure(dashboard, "session", "retry later or pass --interrupt", core.InterruptSuspendRefusalCode, operation(consent))
	got := dashboard.HandleKey(tea.KeyPressMsg{Code: 'r', Text: "r"})
	want := tui.DashboardActionSuspend{SessionID: "session", Consent: consent}
	if !reflect.DeepEqual(got, tui.DashboardAction(want)) {
		t.Fatalf("after an interrupt refusal the key gave %#v, want %#v", got, want)
	}
	// A blocker refusal can name a file called --interrupt; interrupting
	// does not clear it, so only the code offers the confirmation.
	blocked := core.SuspendBlockedRefusal([]core.SuspendBlocker{{Kind: "untracked", Paths: []string{"--interrupt"}, Remedy: "commit or remove it"}})
	showSuspensionFailure(dashboard, "session", blocked.Message(), "", operation(consent))
	got = dashboard.HandleKey(tea.KeyPressMsg{Code: 'r', Text: "r"})
	want = tui.DashboardActionSuspend{SessionID: "session", Consent: core.SuspendConsent{}}
	if !reflect.DeepEqual(got, tui.DashboardAction(want)) {
		t.Fatalf("after another failure the key gave %#v, want %#v", got, want)
	}
}

// #2502: a missing primary checkout can be discovered after preflight.
func TestSuspendMissingManagedCheckoutOffersConfirmedHistoryOnly(t *testing.T) {
	d := tui.NewDashboardState(core.DefaultConfig(), core.NewStateState(), nil)
	terminal := newDashboardTerminal(160, 45)
	draw := func() string {
		terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, d, nil, nil, false) })
		return strings.Join(terminal.rows(), "\n")
	}
	operation := &activeLifecycleOperation{suspendConsent: &core.SuspendConsent{Interrupt: true}}
	showSuspensionFailure(d, "session", "Directory unavailable", core.SuspendBlockerMissingManagedCheckout, operation)
	screen := draw()
	if !strings.Contains(screen, "Suspend (history only)…") {
		t.Fatalf("missing history-only choice:\n%s", screen)
	}
	if got := d.HandleKey(tea.KeyPressMsg{Code: 's', Text: "s"}); !reflect.DeepEqual(got, tui.DashboardActionNone{}) {
		t.Fatalf("unexpected action before confirmation: %#v", got)
	}
	if screen = draw(); !strings.Contains(screen, "Suspend with history only") || !strings.Contains(screen, "Discard workspace Git changes") {
		t.Fatalf("missing history-only warning or confirmation:\n%s", screen)
	}
	got := d.HandleKey(tea.KeyPressMsg{Code: 's', Text: "s"})
	want := tui.DashboardActionSuspend{SessionID: "session", Consent: core.SuspendConsent{HistoryOnly: true, Interrupt: true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("confirmed action = %#v, want %#v", got, want)
	}
}

// Hard-won: #1507: quit waited for checkpoint completion and cancelled accepted lifecycle work.
func TestLifecycleQuitProtectsSubmissionButNotDaemonCompletion(t *testing.T) {
	sessionID := "0123456789abcdef0123456789abcdef"
	receipt := client.LifecycleReceipt{SessionID: sessionID, OperationID: "accepted-suspension"}
	submitted := make(chan struct{})
	accept := make(chan struct{})
	waiting := make(chan struct{})
	complete := make(chan struct{})
	// The handlers run on the server's goroutines, which cannot fail the
	// test; they report here and the test reads it after the run.
	handlerFailures := make(chan string, 4)
	var started, waited atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/sessions/lifecycle/start", func(w http.ResponseWriter, r *http.Request) {
		if !started.CompareAndSwap(false, true) {
			handlerFailures <- "a second lifecycle start was submitted"
			http.Error(w, "second start", http.StatusConflict)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			handlerFailures <- fmt.Sprintf("read the lifecycle request: %v", err)
			return
		}
		request, err := client.UnmarshalSessionLifecycleRequestJSON(body)
		if err != nil {
			handlerFailures <- fmt.Sprintf("decode the lifecycle request: %v", err)
		} else if _, ok := request.(client.SessionLifecycleRequestSuspend); !ok {
			handlerFailures <- fmt.Sprintf("lifecycle request %#v, want a suspend", request)
		}
		close(submitted)
		select {
		case <-accept:
		case <-r.Context().Done():
			return
		}
		encoded, err := json.Marshal(receipt)
		if err != nil {
			handlerFailures <- fmt.Sprintf("encode the receipt: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	})
	mux.HandleFunc("/api/v1/sessions/lifecycle/wait", func(w http.ResponseWriter, r *http.Request) {
		if !waited.CompareAndSwap(false, true) {
			handlerFailures <- "a second lifecycle wait was submitted"
			http.Error(w, "second wait", http.StatusConflict)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			handlerFailures <- fmt.Sprintf("read the lifecycle wait: %v", err)
			return
		}
		var actual client.LifecycleReceipt
		if err := json.Unmarshal(body, &actual); err != nil {
			handlerFailures <- fmt.Sprintf("decode the lifecycle wait: %v", err)
		} else if actual != receipt {
			handlerFailures <- fmt.Sprintf("waited on %#v, want %#v", actual, receipt)
		}
		close(waiting)
		select {
		case <-complete:
		case <-r.Context().Done():
			return
		}
		encoded, err := json.Marshal(client.LifecycleCompletionDone{})
		if err != nil {
			handlerFailures <- fmt.Sprintf("encode the completion: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	})
	server := httptest.NewServer(mux)
	// Closing the server waits for its handlers, so release them first if
	// the test fails before it does.
	defer server.Close()
	defer func() {
		select {
		case <-accept:
		default:
			close(accept)
		}
		select {
		case <-complete:
		default:
			close(complete)
		}
	}()
	daemonHTTP, err := client.NewHttpDaemonClient(server.URL, "lifecycle-acceptance-test")
	check(t, err)
	tracker, _ := client.NewCriticalOperationTracker()
	cancelled := new(atomic.Bool)
	results := async.NewUnbounded[dashboardLifecycleUpdate]()
	spawnLifecycleOperation(
		lifecycleOperationRequest{
			sessionID:   sessionID,
			sessionName: chat.SessionName{Title: "held suspend"},
			kind:        tui.SessionOperationKindSuspending,
			cancelled:   cancelled,
			updates:     results,
		},
		tracker,
		func(_ *atomic.Bool, admission lifecycleSubmission) (daemonfeed.LifecycleSuccess, error) {
			receipt, err := admission.submitReceipt(func() (client.LifecycleReceipt, error) {
				return daemonHTTP.StartSessionLifecycle(context.Background(), client.SessionLifecycleRequestSuspend{
					Interrupt:           false,
					SessionID:           sessionID,
					DiscardUntracked:    true,
					AbortOperations:     false,
					WithoutCheckpoint:   false,
					ConfirmNoCheckpoint: false,
					HistoryOnly:         false,
				})
			})
			if err != nil {
				return nil, err
			}
			if _, err := daemonHTTP.WaitSessionLifecycle(context.Background(), receipt); err != nil {
				return nil, err
			}
			return daemonfeed.LifecycleSuccessClosed{}, nil
		},
	)
	select {
	case <-submitted:
	case <-time.After(30 * time.Second):
		t.Fatal("the lifecycle was not submitted")
	}
	if len(tracker.Blockers()) == 0 {
		t.Fatal("quit must retain an unaccepted request")
	}
	tracker.CancelAll()
	if cancelled.Load() {
		t.Fatal("quitting must not cancel the lifecycle")
	}
	close(accept)
	select {
	case <-waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("the lifecycle was not followed")
	}
	if blockers := tracker.Blockers(); len(blockers) != 0 {
		t.Fatalf("daemon completion must not hold quit: %v", blockers)
	}
	if update, ok, _ := results.TryRecv(); ok {
		t.Fatalf("the operation is still executing, yet it reported %#v", update)
	}
	close(complete)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, ok := results.Recv(ctx)
	if !ok {
		t.Fatal("the lifecycle reported nothing")
	}
	if _, closed := result.success.(daemonfeed.LifecycleSuccessClosed); result.failure != nil || !closed {
		t.Fatalf("lifecycle result %#v, failure %v; want Closed", result.success, result.failure)
	}
	select {
	case failure := <-handlerFailures:
		t.Fatalf("the daemon stand-in: %s", failure)
	default:
	}
}

// Without its request, or the repository it created, an answer could change
// another wizard or let a second repository be created.
func TestEveryProjectAnswerNamesItsRequest(t *testing.T) {
	const asked = 7
	directory, failed := "/work/fresh", errors.New("no")
	saved := &core.SavedProject{BundleID: "fresh"}
	progress := progressNotice{3}
	for name, test := range map[string]struct{ got, want dashboardIoUpdate }{
		"folder": {
			createdProjectUpdate(progress, asked, core.CreatedProject{Repository: "me/fresh", Directory: &directory}, nil),
			dashboardIoUpdateCreatedProject{progressNotice: progress, requestID: asked, repository: "me/fresh", directory: directory},
		},
		"saved project": {
			createdProjectUpdate(progress, asked, core.CreatedProject{Repository: "me/fresh", Project: saved}, nil),
			dashboardIoUpdateCreatedBundle{progressNotice: progress, requestID: asked, created: createdBundleUpdate{bundleID: "fresh"}},
		},
		"failure": {
			createdProjectUpdate(progress, asked, core.CreatedProject{}, failed),
			dashboardIoUpdateCreatedProject{progressNotice: progress, requestID: asked, err: failed},
		},
	} {
		if !reflect.DeepEqual(test.got, test.want) {
			t.Errorf("%s: %#v, want %#v", name, test.got, test.want)
		}
	}
	// The feed may never confirm a saved change; the wizard is unlocked then too.
	for name, update := range map[string]dashboardIoUpdate{
		"creation": dashboardIoUpdateCreatedBundle{requestID: asked},
		"removal":  dashboardIoUpdateRemovedBundle{requestID: asked, bundleID: "fresh"},
	} {
		expired, ok := runtimeWaitExpired(update).(dashboardIoUpdateRuntimeConfirmationMissing)
		if !ok || expired.projectRequestID != asked || expired.message == "" {
			t.Errorf("expired %s: %#v", name, expired)
		}
	}
}

func TestSavedBundleWaitsForRuntimeIdentityWithoutInstallingOldConfig(t *testing.T) {
	completion := dashboardIoUpdateCreatedBundle{created: createdBundleUpdate{
		bundleID: "created",
		bundle:   core.ProjectBundle{PrimaryRepo: "created", Repositories: []core.ProjectRepository{}},
	}}
	c := dashboardContext{controller: controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}}
	ctrl := &c.controller
	if !c.awaitingRuntime(completion) {
		t.Fatal("a bundle the feed has not delivered must wait")
	}
	ctrl.Config.Theme = core.ThemeChoiceFixed{Value: core.UiThemeLight}
	ctrl.Config.Bundles["created"] = core.ProjectBundle{PrimaryRepo: "created", Repositories: []core.ProjectRepository{}}
	if c.awaitingRuntime(completion) {
		t.Fatal("the delivered bundle must end the wait")
	}
	if ctrl.Config.Theme != core.ThemeChoice(core.ThemeChoiceFixed{Value: core.UiThemeLight}) {
		t.Fatalf("theme %#v, want the runtime's light theme", ctrl.Config.Theme)
	}
	replaced := ctrl.Config.Bundles["created"]
	replaced.PrimaryRepo = "replaced"
	ctrl.Config.Bundles["created"] = replaced
	if !c.awaitingRuntime(completion) {
		t.Fatal("the same id cannot authorize a different saved project")
	}
}

func TestImportedSessionFollowupWaitsForBothRuntimeRecordAndBundle(t *testing.T) {
	session := lifecycleSession("imported", "workspace", core.SessionStateStopped)
	completion := dashboardIoUpdateImportedSessionApplied{applied: importedDashboardSessionApply{
		verdict:         wiretypes.SessionVerdict{},
		harness:         "codex",
		nativeSessionID: "native",
		session:         session,
		bundle:          core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{}},
	}}
	c := dashboardContext{controller: controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}}
	ctrl := &c.controller
	if !c.awaitingRuntime(completion) {
		t.Fatal("an import the feed has not delivered must wait")
	}
	newer := session
	newer.SessionTitleOverride = pointer("newer runtime title")
	ctrl.State.Sessions.Insert(newer.ID, newer)
	if !c.awaitingRuntime(completion) {
		t.Fatal("the record alone must not end the wait")
	}
	ctrl.Config.Bundles[session.BundleID] = core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{}}
	if c.awaitingRuntime(completion) {
		t.Fatal("the delivered bundle must end the wait")
	}
	if title := ctrl.State.Sessions.Index("imported").ListedTitle(); title != "newer runtime title" {
		t.Fatalf("title %q, want the runtime's newer title", title)
	}
}

func TestUnconfirmedRegistrationDoesNotOfferToReplayAcceptedCreation(t *testing.T) {
	completion := dashboardIoUpdateCreateSession{update: dashboardCreateSessionUpdateRegistered{
		registered: &registeredDashboardSession{
			retryLaunch: tui.DashboardActionNone{},
			session:     lifecycleSession("created", "workspace", core.SessionStateProvisioning),
			cancelled:   new(atomic.Bool),
		},
	}}
	expired := runtimeWaitExpired(completion)
	if _, ok := expired.(dashboardIoUpdateRuntimeConfirmationMissing); !ok {
		t.Fatalf("expired registration %#v, want RuntimeConfirmationMissing", expired)
	}
}

// lifecycleTestState is a State holding records (Rust's `State { sessions,
// ..State::default() }`).
func lifecycleTestState(records ...core.SessionRecord) core.StateState {
	state := core.NewStateState()
	for _, record := range records {
		state.Sessions.Insert(record.ID, record)
	}
	return state
}

// Hard-won: fa50a0ac: launch verification found lifecycle notices identifying titled sessions by ID.
func TestNoticesNameATitledSessionByItsTitleAndOthersByShortID(t *testing.T) {
	titled := lifecycleSession("5e0fb24c-titled", "default", core.SessionStateStopped)
	titled.SessionTitleOverride = pointer("Fix the parser")
	untitled := lifecycleSession("a1a8109b-untitled", "default", core.SessionStateStopped)
	var c dashboardContext
	c.controller.State = lifecycleTestState(titled, untitled)
	for _, want := range []struct{ id, name string }{
		{"5e0fb24c-titled", "Fix the parser"},
		{"a1a8109b-untitled", "a1a8109b"},
		{"0badc0de-gone", "0badc0de"},
	} {
		if got := c.sessionNoticeName(want.id); got != want.name {
			t.Fatalf("notice name of %s: %q, want %q", want.id, got, want.name)
		}
	}
}

// A session the dashboard created has only the title it was created with
// ("project via fake"), which the session list shows; "Launching" and "is
// ready" named it by id (launch finding R5-5).
// Hard-won: b67f7811: lifecycle notices lost the creation title when the dashboard record reloaded.
func TestNoticesNameAnUnnamedSessionByTheTitleItWasCreatedWith(t *testing.T) {
	created := lifecycleSession("036b869b-created", "default", core.SessionStateRunning)
	created.Title = "project via fake"
	var c dashboardContext
	c.controller.State = lifecycleTestState(created)
	if got := c.sessionNoticeName("036b869b-created"); got != "project via fake" {
		t.Fatalf("notice name %q, want the creation title", got)
	}
}

// The daemon's runtime snapshot drops a destroyed session before the
// lifecycle reload lands, so the completion notice cannot find the record
// ("Permanently destroyed suspended session 5590965c" for "gamma", launch
// finding R5-4). It uses the name taken when the operation began; a record
// that is still there wins, because it has the newest name.
// Hard-won: b67f7811: a destroyed record disappeared before its completion notice could name it.
func TestALifecycleNoticeKeepsTheNameTakenWhenTheOperationBegan(t *testing.T) {
	var c dashboardContext
	reload := lifecycleReload{
		update:    dashboardLifecycleUpdate{sessionID: "5590965c-gamma"},
		operation: &activeLifecycleOperation{noticeName: chat.SessionName{Title: "gamma"}},
	}
	if got := reload.noticeName(&c); got.String() != "gamma" {
		t.Fatalf("name %q, want the name taken at start", got)
	}
	remote := lifecycleReload{update: reload.update}
	if got := remote.noticeName(&c); got.String() != "5590965c" {
		t.Fatalf("name %q, want the short id", got)
	}
	renamed := lifecycleSession("5590965c-gamma", "default", core.SessionStateStopped)
	renamed.SessionTitleOverride = pointer("gamma two")
	c.controller.State = lifecycleTestState(renamed)
	if got := reload.noticeName(&c); got.String() != "gamma two" {
		t.Fatalf("name %q, want the record's newer name", got)
	}
}

// setupTestJSON is serde_json::to_string of a config.
func setupTestJSON(t *testing.T, config core.Config) string {
	t.Helper()
	encoded, err := json.Marshal(config)
	check(t, err)
	return string(encoded)
}

// setupTestValue is serde_json::to_value of a config, as a generic object.
func setupTestValue(t *testing.T, config core.Config) map[string]any {
	t.Helper()
	var value map[string]any
	check(t, json.Unmarshal([]byte(setupTestJSON(t, config)), &value))
	return value
}

// setupTestText is a generic JSON value's text (Rust's Value::to_string).
func setupTestText(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	check(t, err)
	return string(encoded)
}

func setupTestRead(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	check(t, err)
	return string(contents)
}

func setupTestLoad(t *testing.T, path string) core.Config {
	t.Helper()
	config, err := core.ConfigLoadFrom(path)
	check(t, err)
	return config
}

// setupTestClone is Rust's Config::clone: a copy whose maps are its own, so
// editing the copy's targets, profiles or projects leaves the original as it
// was. Map values are plain values that edits replace rather than mutate.
func setupTestClone(config core.Config) core.Config {
	clone := config
	clone.Profiles = maps.Clone(config.Profiles)
	clone.Bundles = maps.Clone(config.Bundles)
	clone.Machines = maps.Clone(config.Machines)
	clone.Targets = maps.Clone(config.Targets)
	clone.DefaultTargets = maps.Clone(config.DefaultTargets)
	clone.DisabledTargets = maps.Clone(config.DisabledTargets)
	return clone
}

// Hard-won: 8d16bf96: configured API-key references were treated as missing and blocked unrelated Settings saves.
func TestSetupSaveResolvesAPIKeyReferencesAndRejectsMissingKeysBeforeWriting(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	home := filepath.Join(directory, "codex")
	check(t, os.Mkdir(home, 0o755))
	// A key name no test runner exports: a profile that does not set its
	// provider's key inherits it from the process environment.
	check(t, os.WriteFile(
		filepath.Join(home, "config.toml"),
		[]byte("model_provider = 'deepseek'\n[model_providers.deepseek]\nname = 'DeepSeek'\nbase_url = 'https://api.deepseek.com/v1'\nenv_key = 'MJ_TEST_SETUP_PROVIDER_KEY'\nwire_api = 'responses'\n"),
		0o644,
	))
	check(t, os.WriteFile(filepath.Join(directory, "secrets.toml"), []byte("MJ_TEST_SETUP_PROVIDER_KEY = 'test-secret'\n"), 0o644))
	state := core.NewStateState()
	core.WithSecretResolver(core.SecretResolverBeside(path), func() struct{} {
		value := setupTestValue(t, core.DefaultConfig())
		value["profiles"] = map[string]any{"deepseek": map[string]any{
			"kind": "codex", "home": home,
			"environment": map[string]any{"MJ_TEST_SETUP_PROVIDER_KEY": map[string]any{"from_secret": "MJ_TEST_SETUP_PROVIDER_KEY"}},
		}}
		var original core.Config
		check(t, json.Unmarshal([]byte(setupTestText(t, value)), &original))
		check(t, original.SaveTo(path))
		originalJSON := setupTestJSON(t, original)
		value["notify"] = map[string]any{"bell": !original.Notify.Bell}
		saved, err := client.SaveAt(path, originalJSON, setupTestText(t, value), &state)
		check(t, err)
		if saved.Notify.Bell != !original.Notify.Bell {
			t.Fatalf("bell %v, want %v", saved.Notify.Bell, !original.Notify.Bell)
		}
		key, ok := saved.Profiles["deepseek"].Environment.Get("MJ_TEST_SETUP_PROVIDER_KEY", core.ThisMachineOS())
		if !ok || key != "test-secret" {
			t.Fatalf("provider key %q (present %v), want the resolved secret", key, ok)
		}
		before := setupTestRead(t, path)
		if strings.Contains(before, "test-secret") {
			t.Fatalf("the secret was written to config.toml:\n%s", before)
		}
		if !strings.Contains(before, "from_secret") {
			t.Fatalf("the secret reference was not written:\n%s", before)
		}

		value["profiles"].(map[string]any)["deepseek"].(map[string]any)["environment"] = map[string]any{}
		_, err = client.SaveAt(path, originalJSON, setupTestText(t, value), &state)
		if err == nil || !strings.Contains(err.Error(), "The variable named by `env_key`") || strings.Contains(err.Error(), "MJ_TEST_SETUP_PROVIDER_KEY") {
			t.Fatalf("missing key error %v", err)
		}
		if after := setupTestRead(t, path); after != before {
			t.Fatalf("a refused save wrote config.toml:\n%s", after)
		}

		// A profile the edit leaves alone does not hold up the save, even
		// when it cannot start because its secret is gone.
		check(t, os.WriteFile(filepath.Join(directory, "secrets.toml"), nil, 0o644))
		unready := setupTestLoad(t, path)
		if unready.Profiles["deepseek"].EnsureReadyAt("deepseek", core.ProfileOnlySite(core.ThisMachineOS())) == nil {
			t.Fatal("a profile without its secret must not be ready")
		}
		unreadyJSON := setupTestJSON(t, unready)
		value = setupTestValue(t, unready)
		value["notify"] = map[string]any{"bell": !unready.Notify.Bell}
		saved, err = client.SaveAt(path, unreadyJSON, setupTestText(t, value), &state)
		check(t, err)
		if saved.Notify.Bell != !unready.Notify.Bell {
			t.Fatalf("bell %v, want %v", saved.Notify.Bell, !unready.Notify.Bell)
		}
		if after := setupTestRead(t, path); !strings.Contains(after, "from_secret") {
			t.Fatalf("the secret reference was lost:\n%s", after)
		}
		return struct{}{}
	})
}

func TestSetupSaveRefusesToRemoveAnActiveSessionsTargetWithoutWriting(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	original := core.DefaultConfig()
	original.Targets["podman"] = core.TargetTemplateLocalBare{}
	check(t, original.SaveTo(path))
	before, err := os.ReadFile(path)
	check(t, err)
	session := lifecycleSession("session-1", "default", core.SessionStateRunning)
	state := lifecycleTestState(session)
	updated := setupTestClone(original)
	updated.Targets = map[string]core.TargetTemplate{}
	_, err = client.SaveAt(path, setupTestJSON(t, original), setupTestJSON(t, updated), &state)
	if err == nil || !strings.Contains(err.Error(), "a live session still uses") {
		t.Fatalf("removal error %v", err)
	}
	after, err := os.ReadFile(path)
	check(t, err)
	if string(after) != string(before) {
		t.Fatalf("a refused save wrote config.toml:\n%s", after)
	}
	// An unrelated preference remains editable even while a session needs
	// repair.
	updated = setupTestClone(original)
	updated.Advanced.DetailedActivityClocks = true
	_, err = client.SaveAt(path, setupTestJSON(t, original), setupTestJSON(t, updated), &state)
	check(t, err)
	if !setupTestLoad(t, path).Advanced.DetailedActivityClocks {
		t.Fatal("the unrelated preference was not saved")
	}
}

// Launch finding R3-3: saving only the Jev checkbox wrote the built-in
// `[targets.docker]` and `[targets.podman]` blocks into config.toml. The
// dialog edits the effective config, which includes them; the file must keep
// only what the user set.
// Hard-won: f15ebc51: saving unrelated Setup settings persisted built-in targets and made Doctor misreport Docker.
func TestSetupSaveDoesNotWriteBuiltInTargetsTheUserNeverConfigured(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	check(t, core.DefaultConfig().SaveTo(path))
	original := core.DefaultConfig().WithLocalTargets()
	edited := setupTestClone(original)
	edited.Jev.Enabled = false
	state := core.NewStateState()
	saved, err := client.SaveAt(path, setupTestJSON(t, original), setupTestJSON(t, edited), &state)
	check(t, err)
	if saved.Jev.Enabled {
		t.Fatal("the Jev edit was not saved")
	}
	text := setupTestRead(t, path)
	if !strings.Contains(text, "[jev]") {
		t.Fatalf("config.toml has no [jev]:\n%s", text)
	}
	if strings.Contains(text, "[targets.") {
		t.Fatalf("config.toml has built-in targets:\n%s", text)
	}
	if targets := setupTestLoad(t, path).Targets; len(targets) != 0 {
		t.Fatalf("targets %v, want none", targets)
	}
}

// Launch campaign finding A-3: choosing "Follows the terminal" in Settings
// removes `symbols` from `[advanced]` instead of leaving the old value.
func TestSetupSaveRemovesTheSymbolsKeyWhenItReturnsToUnset(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	original := core.DefaultConfig()
	ascii := core.SymbolSetAscii
	original.Advanced.Symbols = &ascii
	check(t, original.SaveTo(path))
	if !strings.Contains(setupTestRead(t, path), "symbols") {
		t.Fatal("the symbols key was not written")
	}
	edited := setupTestClone(original)
	edited.Advanced.Symbols = nil
	state := core.NewStateState()
	_, err := client.SaveAt(path, setupTestJSON(t, original), setupTestJSON(t, edited), &state)
	check(t, err)
	if text := setupTestRead(t, path); strings.Contains(text, "symbols") {
		t.Fatalf("the symbols key was kept:\n%s", text)
	}
	if symbols := setupTestLoad(t, path).Advanced.Symbols; symbols != nil {
		t.Fatalf("symbols %v, want none", *symbols)
	}
}

func TestSettingsCanOverrideAnImplicitLocalTargetWithoutASetupFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	original := core.DefaultConfig().WithLocalTargets()
	edited := setupTestClone(original)
	target, ok := edited.Targets["docker"]
	if !ok {
		t.Fatal("the local targets have no docker target")
	}
	if docker, ok := target.(core.TargetTemplateLocalDocker); ok {
		docker.ContainerTemplate.Image = "example.test/custom:latest"
		edited.Targets["docker"] = docker
	}
	state := core.NewStateState()
	saved, err := client.SaveAt(path, setupTestJSON(t, original), setupTestJSON(t, edited), &state)
	check(t, err)
	if !reflect.DeepEqual(saved.Targets["docker"], edited.Targets["docker"]) {
		t.Fatalf("saved docker target %#v, want %#v", saved.Targets["docker"], edited.Targets["docker"])
	}
	if loaded := setupTestLoad(t, path).Targets["docker"]; !reflect.DeepEqual(loaded, edited.Targets["docker"]) {
		t.Fatalf("loaded docker target %#v, want %#v", loaded, edited.Targets["docker"])
	}
}

func TestSetupSaveMergesUnrelatedEditsAndRefusesConflictsOrInvalidValues(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "config.toml")
	original := core.DefaultConfig()
	check(t, original.SaveTo(path))
	edited := setupTestClone(original)
	edited.SessionsSide = core.SessionsSideRight
	edited.Theme = core.ThemeChoiceFixed{Value: core.UiThemeLight}
	_, _, err := core.ConfigUpdateTo(path, func(current *core.Config) (struct{}, error) {
		current.Advanced.DetailedActivityClocks = true
		return struct{}{}, nil
	})
	check(t, err)
	originalJSON := setupTestJSON(t, original)
	state := core.NewStateState()
	saved, err := client.SaveAt(path, originalJSON, setupTestJSON(t, edited), &state)
	check(t, err)
	if saved.SessionsSide != core.SessionsSideRight {
		t.Fatalf("sessions side %v, want right", saved.SessionsSide)
	}
	if saved.Theme != core.ThemeChoice(core.ThemeChoiceFixed{Value: core.UiThemeLight}) {
		t.Fatalf("theme %#v, want light", saved.Theme)
	}
	if !saved.Advanced.DetailedActivityClocks {
		t.Fatal("the other client's edit was lost")
	}
	if loaded := setupTestLoad(t, path); !reflect.DeepEqual(loaded, saved) {
		t.Fatalf("loaded config differs from the saved one:\n%#v\nwant\n%#v", loaded, saved)
	}

	// Rust parses the address text into a SocketAddr; the field is the text.
	bind := func(text string) string {
		_, err := netip.ParseAddrPort(text)
		check(t, err)
		return text
	}
	conflicting := setupTestClone(original)
	conflicting.Phone.Bind = bind("127.0.0.1:1234")
	_, _, err = core.ConfigUpdateTo(path, func(current *core.Config) (struct{}, error) {
		current.Phone.Bind = bind("127.0.0.1:5678")
		return struct{}{}, nil
	})
	check(t, err)
	before, err := os.ReadFile(path)
	check(t, err)
	_, err = client.SaveAt(path, originalJSON, setupTestJSON(t, conflicting), &state)
	if err == nil || !strings.Contains(err.Error(), "another client") {
		t.Fatalf("conflict error %v", err)
	}
	invalid := setupTestClone(original)
	invalid.Review.Reviewers = []core.SubagentChoice{{Model: "", Effort: nil}}
	if _, err := client.SaveAt(path, originalJSON, setupTestJSON(t, invalid), &state); err == nil {
		t.Fatal("an invalid reviewer was saved")
	}
	after, err := os.ReadFile(path)
	check(t, err)
	if string(after) != string(before) {
		t.Fatalf("a refused save wrote config.toml:\n%s", after)
	}
}

// Hard-won: 0bd61a289: summary hydration exhausted the blocking pool while awaiting nested metadata reads.
// Hard-won: 99572842f: an unowned daemon fixture took the slow Windows stale-record path.
func TestStoredSummaryBurstsLeaveTheBlockingPoolAvailable(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_SUMMARY_BLOCKING_POOL") {
		return
	}
	// A running daemon owns its store. Without that ownership, startup
	// probes this record's process and endpoint before refusing it.
	guard, err := controller.ControllerStoreGuardAcquire()
	check(t, err)
	defer guard.Drop()
	// Refuse before startup can launch anything. Even this refusal needs
	// connection metadata, just as successful summary reads do.
	metadata := client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion + 1,
		Pid:             uint32(os.Getpid()),
		Address:         netip.MustParseAddrPort("127.0.0.1:1"),
		Token:           "summary-pool-test",
		StartedAt:       "2026-11-04T00:00:00Z",
		BuildVersion:    core.PackageVersion,
		InstanceID:      "",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
	encoded, err := json.Marshal(metadata)
	check(t, err)
	check(t, os.WriteFile(client.MetadataPath(), encoded, 0o600))
	// Rust builds a runtime with a single blocking thread to show that the
	// network waits never hold one. Go has no bounded blocking pool; the
	// burst and the blocking work that must still run are the same.
	updates := async.NewUnbounded[dashboardIoUpdate]()
	permits := make(chan struct{}, 4)
	started := time.Now()
	for id := range 64 {
		spawnStoredSessionSummary(strconv.Itoa(id), 0, uint64(id), permits, updates)
	}
	// Starvation never answers, so the bound only has to be long enough for a
	// loaded machine: this test's parent runs its isolated children side by
	// side, and a four-core runner time-shares them with every other package.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	defer func() { t.Logf("the burst was answered in %v", time.Since(started)) }()
	for range 64 {
		update, ok := updates.Recv(ctx)
		if !ok {
			t.Fatal("summary network waits must not starve connection metadata reads")
		}
		summary, ok := update.(dashboardIoUpdateStoredSessionSummary)
		if !ok {
			t.Fatalf("expected a summary result, got %#v", update)
		}
		if summary.err == nil {
			t.Fatal("the newer daemon must be refused")
		}
		if !strings.Contains(summary.err.Error(), "the daemon uses a newer protocol") {
			t.Fatalf("the refusal must come from the recorded daemon's protocol: %v", summary.err)
		}
	}
	// Attachment renewal and chat preparation need this pool too.
	if _, err := core.SpawnBlocking(func() struct{} { return struct{}{} }).Join(ctx); err != nil {
		t.Fatalf("summary network waits must not starve connection metadata reads: %v", err)
	}
}

func TestAsynchronousSavesLeaveTheBlockingPoolAvailableForConnectionMetadata(t *testing.T) {
	// Rust builds a runtime with a single blocking thread to show that the
	// network waits never hold one. Go has no bounded blocking pool; the
	// saves, the blocking work that must still run, and the quit blockers
	// are the same.
	tracker, _ := client.NewCriticalOperationTracker()
	updates := async.NewUnbounded[dashboardIoUpdate]()
	started := make(chan struct{}, 64)
	release := make(chan struct{})
	tasks := make([]*dashboardTask, 0, 64)
	for id := range 64 {
		tasks = append(tasks, spawnCriticalAsync(
			tracker,
			fmt.Sprintf("saving draft %d", id),
			updates,
			2*time.Second,
			func(ctx context.Context) (struct{}, error) {
				// The real connection needs a blocking metadata read.
				if _, err := core.SpawnBlocking(func() struct{} { return struct{}{} }).Join(ctx); err != nil {
					return struct{}{}, err
				}
				started <- struct{}{}
				<-release
				return struct{}{}, nil
			},
			func(_ struct{}, err error) dashboardIoUpdate {
				return dashboardIoUpdateTerminalDraft{sessionID: strconv.Itoa(id), revision: 1, err: err}
			},
		))
	}
	deadline, cancel := context.WithTimeout(context.Background(), time.Second)
	for range 64 {
		select {
		case <-started:
		case <-deadline.Done():
			cancel()
			close(release)
			t.Fatal("network waits must not starve blocking work")
		}
	}
	// Chat preparation and other UI work can still use the pool.
	ready, err := core.SpawnBlocking(func() string { return "chat ready" }).Join(deadline)
	cancel()
	if err != nil || ready != "chat ready" {
		close(release)
		t.Fatalf("network waits must not starve blocking work: %q, %v", ready, err)
	}
	close(release)
	for _, task := range tasks {
		check(t, task.join(context.Background()))
	}
	for range 64 {
		update, ok, _ := updates.TryRecv()
		draft, isDraft := update.(dashboardIoUpdateTerminalDraft)
		if !ok || !isDraft || draft.err != nil {
			t.Fatalf("save result %#v, want a saved draft", update)
		}
	}
	if blockers := tracker.Blockers(); len(blockers) != 0 {
		t.Fatalf("saves must release quit blockers: %v", blockers)
	}
}

func TestUnresponsiveSaveReportsUncertainDurabilityAndReleasesQuit(t *testing.T) {
	tracker, _ := client.NewCriticalOperationTracker()
	updates := async.NewUnbounded[dashboardIoUpdate]()
	task := spawnCriticalAsync(
		tracker,
		"saving draft",
		updates,
		20*time.Millisecond,
		func(ctx context.Context) (struct{}, error) {
			// Rust's pending future: nothing but being dropped ends it.
			<-ctx.Done()
			return struct{}{}, ctx.Err()
		},
		func(_ struct{}, err error) dashboardIoUpdate {
			return dashboardIoUpdateTerminalDraft{sessionID: "muse", revision: 1, err: err}
		},
	)
	if blockers := tracker.Blockers(); len(blockers) != 1 {
		t.Fatalf("blockers %v, want the save", blockers)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	check(t, task.join(ctx))
	update, ok := updates.Recv(ctx)
	draft, isDraft := update.(dashboardIoUpdateTerminalDraft)
	if !ok || !isDraft || draft.err == nil {
		t.Fatalf("missing save failure: %#v", update)
	}
	if !strings.Contains(draft.err.Error(), "did not acknowledge") {
		t.Fatalf("failure %q", draft.err)
	}
	if !strings.Contains(draft.err.Error(), "may still complete") {
		t.Fatalf("failure %q", draft.err)
	}
	if blockers := tracker.Blockers(); len(blockers) != 0 {
		t.Fatalf("blockers %v, want none", blockers)
	}
}

// clipboardWrittenFailure is the failure of the one ClipboardWritten report
// queued on updates.
func clipboardWrittenFailure(t *testing.T, updates *async.Unbounded[dashboardIoUpdate], missing string) error {
	t.Helper()
	update, ok, _ := updates.TryRecv()
	written, isWritten := update.(dashboardIoUpdateClipboardWritten)
	if !ok || !isWritten || written.err == nil {
		t.Fatal(missing)
	}
	return written.err
}

// A job that dies must still answer, or the screen waits forever on work
// that is never coming back.
// Hard-won: ceb1f1b0: a blocking job panic sent no completion and left the screen waiting forever.
func TestAPanickingBlockingJobStillReportsItsFailure(t *testing.T) {
	updates := async.NewUnbounded[dashboardIoUpdate]()
	task := spawnIO(
		"write clipboard",
		updates,
		func() (struct{}, error) { panic("boom") },
		func(_ struct{}, err error) dashboardIoUpdate { return dashboardIoUpdateClipboardWritten{err: err} },
	)
	check(t, task.join(context.Background()))
	failure := clipboardWrittenFailure(t, updates, "a panicking job reported nothing")
	if !strings.Contains(failure.Error(), "write clipboard") || !strings.Contains(failure.Error(), "boom") {
		t.Fatalf("failure %q", failure)
	}
}

// Hard-won: ceb1f1b0: a critical blocking job panic left both the operation and quit blocker unresolved.
func TestAPanickingCriticalJobReportsItsFailureAndReleasesQuit(t *testing.T) {
	tracker, _ := client.NewCriticalOperationTracker()
	updates := async.NewUnbounded[dashboardIoUpdate]()
	task := spawnCriticalIO(
		jobSaves,
		tracker,
		"writing the clipboard",
		updates,
		func() (struct{}, error) { panic("boom") },
		func(_ struct{}, err error) dashboardIoUpdate { return dashboardIoUpdateClipboardWritten{err: err} },
	)
	check(t, task.join(context.Background()))
	failure := clipboardWrittenFailure(t, updates, "a panicking critical job reported nothing")
	if !strings.Contains(failure.Error(), "writing the clipboard") || !strings.Contains(failure.Error(), "boom") {
		t.Fatalf("failure %q", failure)
	}
	if blockers := tracker.Blockers(); len(blockers) != 0 {
		t.Fatalf("a panicking job must not block quit: %v", blockers)
	}
}

// Hard-won: ceb1f1b0: a cancellable blocking job panic left no failure update and retained quit admission.
func TestAPanickingCancellableJobReportsItsFailureAndReleasesQuit(t *testing.T) {
	tracker, _ := client.NewCriticalOperationTracker()
	updates := async.NewUnbounded[dashboardIoUpdate]()
	task := spawnCancellableIO(
		jobSaves,
		tracker,
		"writing the clipboard",
		updates,
		func(*atomic.Bool) (struct{}, error) { panic("boom") },
		func(_ struct{}, err error) dashboardIoUpdate { return dashboardIoUpdateClipboardWritten{err: err} },
	)
	check(t, task.join(context.Background()))
	failure := clipboardWrittenFailure(t, updates, "a panicking cancellable job reported nothing")
	if !strings.Contains(failure.Error(), "writing the clipboard") || !strings.Contains(failure.Error(), "boom") {
		t.Fatalf("failure %q", failure)
	}
	if blockers := tracker.Blockers(); len(blockers) != 0 {
		t.Fatalf("a panicking job must not block quit: %v", blockers)
	}
}

func TestQuickGithubBundleUsesCollisionSuffixAndReusesMatchingSource(t *testing.T) {
	config := core.DefaultConfig()
	if config.Bundles == nil {
		config.Bundles = map[string]core.ProjectBundle{}
	}
	config.Bundles["app"] = core.ProjectBundle{
		PrimaryRepo: "app",
		Repositories: []core.ProjectRepository{{
			ID:           "app",
			Github:       pointer("other/app"),
			Local:        nil,
			Destination:  "app",
			GitRef:       nil,
			MbxNamespace: nil,
		}},
	}

	created, err := controller.CreateQuickBundleInConfig(&config, "https://github.com/example/app.git")
	check(t, err)
	if created != "app-2" {
		t.Fatalf("created bundle %q, want app-2", created)
	}
	reused, err := controller.CreateQuickBundleInConfig(&config, "example/app")
	check(t, err)
	if reused != "app-2" {
		t.Fatalf("reused bundle %q, want app-2", reused)
	}
	if len(config.Bundles) != 2 {
		t.Fatalf("bundles %v, want 2", config.Bundles)
	}
}

func lifecycleSession(id, workspaceID string, state core.SessionState) core.SessionRecord {
	return core.SessionRecord{
		PublishedMirrorAtMs:       nil,
		LifecycleGenerationPinned: false,
		OracleChoice:              nil,

		NotificationsIgnored:      false,
		Project:                   nil,
		TargetRuntime:             nil,
		MachineID:                 nil,
		LaunchBase:                nil,
		LaunchBranch:              nil,
		Checkout:                  nil,
		Publication:               nil,
		BuildCache:                nil,
		ContainerWorkspace:        nil,
		Subagents:                 nil,
		CreateManagedWorktree:     nil,
		WorkspaceID:               workspaceID,
		Archived:                  false,
		ID:                        id,
		Title:                     id,
		HarnessKind:               core.HarnessKindCodex,
		LastProfile:               "codex",
		StagedAwsProfile:          nil,
		BundleID:                  "project",
		ProjectDirectory:          nil,
		ManagedWorktree:           nil,
		Review:                    nil,
		NoProjectMemory:           false,
		NoGithubEvents:            false,
		NoGithubCredentials:       false,
		TargetTemplateID:          "podman",
		ResourceAllocation:        nil,
		AdditionalMounts:          []core.AdditionalMount{},
		State:                     state,
		Target:                    nil,
		NativeSessionID:           nil,
		ACPSessionTitle:           nil,
		SessionTitleOverride:      nil,
		CreatedAt:                 "2026-09-04T00:00:00Z",
		UpdatedAt:                 "2026-09-04T00:00:00Z",
		ViewedThroughEventOrdinal: 0,
		DraftInput:                "",
		LastError:                 nil,
		DismissedFailure:          nil,
		FailureGeneration:         0,
		LastCheckpointError:       nil,
		Checkpoint:                nil,
	}
}

// Every spawner logs a failure by one rule. A failed save is logged at ERROR
// unless the daemon refused it; an attempt its caller tries again, and a
// failed read, which saved nothing, are logged at WARN; a cancellation is
// neither, and only a cancelled save, which may still have been applied, is
// logged at INFO. A daemon handoff is expected, so no job logs it above
// DEBUG.
func TestDashboardJobFailureLogsAsSaveOrRead(t *testing.T) {
	unconfirmed := client.DeliveryUnconfirmedCode
	handoff := "daemon_handoff"
	internal := &client.HttpApiError{Status: http.StatusInternalServerError, Message: "internal failure"}
	type outcome uint8
	const (
		refused outcome = iota
		lost
		cancelled
		handedOff
	)
	shutdownState := core.NewShutdownState()
	shutdownState.ShutdownWith(core.NewRuntime(), core.BlockingWorkAbandon{}, time.Second)
	_, shutdownErr := core.BlockOnWith(shutdownState, func(context.Context) struct{} { return struct{}{} })
	if shutdownErr == nil {
		t.Fatal("expected isolated runtime shutdown error")
	}
	for _, test := range []struct {
		failure error
		outcome outcome
	}{
		{core.RefusalPrecondition("open sessions"), refused},
		{&client.HttpApiError{Status: http.StatusConflict, Message: "open sessions"}, refused},
		{&client.HttpApiError{Status: http.StatusForbidden, Message: "not allowed"}, refused},
		{&client.HttpApiError{Status: http.StatusConflict, Code: &unconfirmed}, lost},
		// The daemon is handing off to its replacement and did not admit it.
		{&client.HttpApiError{Status: http.StatusServiceUnavailable, Code: &handoff, Message: "the daemon is being replaced"}, handedOff},
		{fmt.Errorf("listing sessions: %w", &client.HttpApiError{Status: http.StatusServiceUnavailable, Code: &handoff, Message: "the daemon is being replaced"}), handedOff},
		{&client.HttpApiError{Status: http.StatusServiceUnavailable, Message: "503 Service Unavailable"}, lost},
		{internal, lost},
		// The SSH proxy lost the daemon after it sent the request.
		{&client.HttpApiError{Status: http.StatusBadGateway, Message: "502 Bad Gateway"}, lost},
		{client.DaemonRefusal{Message: internal.Message}, lost},
		{fmt.Errorf("connection lost"), lost},
		// No answer before the deadline.
		{nil, lost},
		{core.OperationCancelled("machine request cancelled"), cancelled},
		{fmt.Errorf("checking the directory: %w", context.Canceled), cancelled},
		{fmt.Errorf("waiting for dashboard work: %w", shutdownErr), cancelled},
	} {
		failure := test.failure
		work := func(ctx context.Context) (struct{}, error) {
			if failure == nil {
				<-ctx.Done()
				return struct{}{}, ctx.Err()
			}
			return struct{}{}, failure
		}
		blocking := func() (struct{}, error) { return struct{}{}, failure }
		answer := func(_ struct{}, err error) dashboardIoUpdate { return dashboardIoUpdateWorkspaceManagement{err: err} }
		tracker, _ := client.NewCriticalOperationTracker()
		const (
			save          = `level=ERROR msg="dashboard save was not confirmed"`
			retried       = `level=WARN msg="dashboard save was not confirmed; retrying"`
			read          = `level=WARN msg="dashboard background operation failed"`
			cancelledSave = `level=INFO msg="dashboard save was cancelled before it was confirmed"`
		)
		for _, spawner := range []struct {
			name string
			// logged is the one line at INFO or above a failure that is not
			// a cancellation leaves; a refusal of a save leaves none.
			logged string
			// timed is whether the spawner has a deadline.
			timed bool
			spawn func(*async.Unbounded[dashboardIoUpdate]) *dashboardTask
		}{
			{"async save", save, true, func(updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
				return spawnCriticalAsync(tracker, "workspace", updates, 50*time.Millisecond, work, answer)
			}},
			{"save attempt", retried, true, func(updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
				return spawnDashboardTask(func(ctx context.Context) {
					var lastFailure string
					value, _, err := awaitSaveAttempt(ctx, "workspace", 50*time.Millisecond, &lastFailure, work)
					report(updates, answer(value, err))
				})
			}},
			{"bounded read", read, true, func(updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
				return spawnBoundedRead("workspace", updates, 50*time.Millisecond, work, answer)
			}},
			{"critical save", save, false, func(updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
				return spawnCriticalIO(jobSaves, tracker, "workspace", updates, blocking, answer)
			}},
			{"cancellable save", save, false, func(updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
				return spawnCancellableIO(jobSaves, tracker, "workspace", updates, func(*atomic.Bool) (struct{}, error) { return blocking() }, answer)
			}},
			{"cancellable read", read, false, func(updates *async.Unbounded[dashboardIoUpdate]) *dashboardTask {
				return spawnCancellableIO(jobReads, tracker, "workspace", updates, func(*atomic.Bool) (struct{}, error) { return blocking() }, answer)
			}},
		} {
			if failure == nil && !spawner.timed {
				continue
			}
			var output bytes.Buffer
			original := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
			updates := async.NewUnbounded[dashboardIoUpdate]()
			err := spawner.spawn(updates).join(context.Background())
			slog.SetDefault(original)
			if err != nil {
				t.Fatal(err)
			}
			update, ok, _ := updates.TryRecv()
			if !ok || update.(dashboardIoUpdateWorkspaceManagement).err == nil {
				t.Fatalf("%s: failure %v missing: %#v", spawner.name, failure, update)
			}
			want := spawner.logged
			switch {
			case test.outcome == cancelled && spawner.logged == save:
				want = cancelledSave
			case test.outcome == cancelled, test.outcome == handedOff, test.outcome == refused && spawner.logged == save:
				want = ""
			}
			var got []string
			for line := range strings.Lines(output.String()) {
				if !strings.Contains(line, "level=DEBUG") {
					got = append(got, line)
				}
			}
			if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || !strings.Contains(got[0], want)) {
				t.Fatalf("%s of %v logged %q, want only %q", spawner.name, failure, got, want)
			}
		}
	}
}

func TestQuitReportsInterruptedMbxInstall(t *testing.T) {
	for _, test := range []struct {
		name          string
		detach, drain bool
		err           error
	}{
		{name: "quit", detach: true, drain: true, err: core.OperationCancelled("machine request cancelled")},
		{name: "termination before answer drains", err: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := idleDrainContext(actionsPopulatedDashboard())
			destination := c.beginMbxInstall("local", core.MachineLocal{})
			cancelled := new(atomic.Bool)
			guard := c.criticalOperations.BeginCancellable("installing mbx", cancelled)
			c.beginShutdown(test.detach)
			if !cancelled.Load() || c.refreshShutdownNotice() {
				t.Fatal("quit must cancel the install and wait for its answer")
			}
			completion := installMbxThenPreview(destination, func() (string, error) {
				return "", test.err
			}, func() (client.BuildCacheAvailability, error) {
				return client.BuildCacheAvailability{}, context.Canceled
			})
			if test.drain {
				c.applyDashboardIoUpdate(dashboardIoUpdateMbxInstalled{
					machineID: "local", err: errors.New(*completion.installError),
				})
			}
			guard.Release()
			if !c.refreshShutdownNotice() {
				t.Fatal("quit still waiting after the install answered")
			}
			if got := mbxExitWarnings(t, c); !strings.Contains(got, unconfirmedLocalMbx) {
				t.Fatalf("exit did not explain how to repair the cancelled install: stderr = %q", got)
			}
		})
	}
}

const unconfirmedLocalMbx = "Could not confirm the mbx installation on the local machine. Run Install again."

func mbxExitWarnings(t *testing.T, c *dashboardContext) string {
	t.Helper()
	return capture(t, &os.Stderr, func() error {
		c.printSaveFailures()
		return nil
	})
}

func finishMbxInstall(destination *mbxInstallDestination, err error) mbxInstallCompletion {
	return installMbxThenPreview(destination, func() (string, error) {
		return "", err
	}, func() (client.BuildCacheAvailability, error) {
		return client.BuildCacheAvailability{}, nil
	})
}

func TestQuitRetainsMbxInstallFailureAfterDraw(t *testing.T) {
	const failure = "mbx installation interrupted — run Install again: disk full"
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("notice replaced=%t", replace), func(t *testing.T) {
			c := newTooSmallDashboard(t, nil, actionsPopulatedDashboard())
			c.criticalOperations, _ = client.NewCriticalOperationTracker()
			completion := finishMbxInstall(c.beginMbxInstall("local", core.MachineLocal{}), errors.New("disk full"))
			c.applyDashboardIoUpdate(dashboardIoUpdateMbxInstalled{
				machineID: "local", err: errors.New(*completion.installError),
			})
			if replace {
				c.dashboard.SetNotice("Other notice")
			}
			if frame := c.screen(160, 40); strings.Contains(frame, failure) == replace {
				t.Fatalf("unexpected notice in frame: %s", frame)
			}
			c.requestShutdown()
			if got := mbxExitWarnings(t, c.dashboardContext); !strings.Contains(got, "local") || !strings.Contains(got, failure) {
				t.Fatalf("exit lost the install failure: %q", got)
			}
		})
	}
}

func TestQuitDuringMbxPreviewAfterSuccessfulRetry(t *testing.T) {
	c := idleDrainContext(actionsPopulatedDashboard())
	finishMbxInstall(c.beginMbxInstall("local", core.MachineLocal{}), errors.New("disk full"))
	installMbxThenPreview(c.beginMbxInstall("local", core.MachineLocal{}), func() (string, error) {
		return "installed", nil
	}, func() (client.BuildCacheAvailability, error) {
		c.requestShutdown()
		if got := mbxExitWarnings(t, c); got != "" {
			t.Fatalf("quit during preview reported %q", got)
		}
		return client.BuildCacheAvailability{}, context.Canceled
	})
}

func mbxSSHMachine(port string) core.MachineSsh {
	return core.MachineSsh{SSH: core.SshConnection{
		Host: "builder", User: stringPointer("ops"), ExtraArgs: []string{"-p", port},
	}}
}

func TestMbxExitIdentifiesFailedAndUnconfirmedSSHInstalls(t *testing.T) {
	c := idleDrainContext(actionsPopulatedDashboard())
	finishMbxInstall(c.beginMbxInstall("build-west", mbxSSHMachine("2222")), errors.New("disk full"))
	c.beginMbxInstall("build-east", mbxSSHMachine("2223"))
	got := mbxExitWarnings(t, c)
	if !strings.Contains(got, "build-west (ops@builder:2222): mbx installation interrupted") ||
		!strings.Contains(got, "Could not confirm the mbx installation on build-east (ops@builder:2223). Run Install again.") {
		t.Fatalf("exit did not identify both SSH machines: %q", got)
	}
}

func TestMbxRetryWithCorrectedSSHKeyClearsFailure(t *testing.T) {
	c := idleDrainContext(actionsPopulatedDashboard())
	machine := mbxSSHMachine("2222")
	machine.SSH.IdentityFile = stringPointer("/wrong/key")
	finishMbxInstall(c.beginMbxInstall("build-west", machine), errors.New("permission denied"))
	machine.SSH.IdentityFile = stringPointer("/right/key")
	finishMbxInstall(c.beginMbxInstall("build-west", machine), nil)
	if got := mbxExitWarnings(t, c); got != "" {
		t.Fatalf("successful retry with corrected SSH key left a warning: %q", got)
	}
}

func TestMbxSuccessOnAnotherSSHPortKeepsFailure(t *testing.T) {
	c := idleDrainContext(actionsPopulatedDashboard())
	finishMbxInstall(c.beginMbxInstall("build-west", mbxSSHMachine("2222")), errors.New("disk full"))
	finishMbxInstall(c.beginMbxInstall("build-west", mbxSSHMachine("2223")), nil)
	got := mbxExitWarnings(t, c)
	if !strings.Contains(got, "build-west (ops@builder:2222)") || !strings.Contains(got, "disk full") || strings.Contains(got, "2223") {
		t.Fatalf("exit did not identify the original port: %q", got)
	}
}

type failedSizeConsole struct {
	stubBatchConsole
	err error
}

func (c failedSizeConsole) GetSize() (int, int, error) { return 0, 0, c.err }
func (failedSizeConsole) Restore() error               { return nil }

func TestDrawFailureReportsPendingMbxInstall(t *testing.T) {
	c := newTooSmallDashboard(t, nil, actionsPopulatedDashboard())
	sizeErr := errors.New("terminal gone")
	c.terminal.console = failedSizeConsole{err: sizeErr}
	c.beginMbxInstall("local", core.MachineLocal{})
	var drawErr error
	got := capture(t, &os.Stderr, func() error {
		closeAndReport := c.terminalHandback()
		defer closeAndReport()
		drawErr = c.draw()
		return nil
	})
	if !errors.Is(drawErr, sizeErr) || !c.terminal.closed {
		t.Fatalf("draw error = %v, terminal closed = %t", drawErr, c.terminal.closed)
	}
	if strings.Count(got, unconfirmedLocalMbx) != 1 {
		t.Fatalf("want one recovery warning after draw failed, got %q", got)
	}
}

func TestForcedExitReportsUnansweredOverlappingMbxInstall(t *testing.T) {
	c := idleDrainContext(actionsPopulatedDashboard())
	c.beginMbxInstall("local", core.MachineLocal{})
	finishMbxInstall(c.beginMbxInstall("local", core.MachineLocal{}), nil)
	c.requestShutdown()
	c.terminal = &terminalGuard{}
	got := capture(t, &os.Stderr, func() error {
		closeAndReport := c.terminalHandback()
		defer closeAndReport()
		err := c.forceQuit(closeAndReport)
		if _, ok := err.(*forcedExit); !ok {
			return err
		}
		return nil
	})
	if !c.terminal.closed || strings.Count(got, unconfirmedLocalMbx) != 1 {
		t.Fatalf("terminal closed = %t, want one recovery warning, got %q", c.terminal.closed, got)
	}
}

func TestMbxRetryAfterInstallPanic(t *testing.T) {
	c := idleDrainContext(actionsPopulatedDashboard())
	func() {
		defer func() {
			if got := recover(); got != "install panic" {
				t.Fatalf("unexpected panic: %v", got)
			}
		}()
		installMbxThenPreview(c.beginMbxInstall("local", core.MachineLocal{}), func() (string, error) {
			panic("install panic")
		}, nil)
	}()
	if got := mbxExitWarnings(t, c); !strings.Contains(got, unconfirmedLocalMbx) {
		t.Fatalf("panic left no recovery message: %q", got)
	}
	finishMbxInstall(c.beginMbxInstall("local", core.MachineLocal{}), nil)
	if got := mbxExitWarnings(t, c); got != "" {
		t.Fatalf("successful retry left a warning: %q", got)
	}
}

// Installing mbx reports a failed install in its answer, not as the job's
// failure, so that the preview after it still runs. The install is a save
// that nothing retries: unconfirmed, it is logged at ERROR, as the rule for
// every other save has it.
func TestAFailedMbxInstallIsLoggedAsASaveAndStillRefreshesThePreview(t *testing.T) {
	const (
		save      = `level=ERROR msg="dashboard save was not confirmed" operation="installing mbx"`
		read      = `level=WARN msg="dashboard background operation failed" operation="previewing the build cache"`
		cancelled = `level=INFO msg="dashboard save was cancelled before it was confirmed" operation="installing mbx"`
	)
	lost := fmt.Errorf("connection lost")
	preview := &core.BuildCachePreview{}
	for _, test := range []struct {
		install, preview error
		logged           []string
	}{
		{install: lost, logged: []string{save}},
		{install: &client.HttpApiError{Status: http.StatusConflict, Message: "mbx is busy"}},
		{install: core.OperationCancelled("machine request cancelled"), logged: []string{cancelled}},
		{preview: lost, logged: []string{read}},
		{install: lost, preview: lost, logged: []string{save, read}},
	} {
		var output bytes.Buffer
		original := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
		c := idleDrainContext(actionsPopulatedDashboard())
		completion := installMbxThenPreview(c.beginMbxInstall("local", core.MachineLocal{}),
			func() (string, error) { return "installed", test.install },
			func() (client.BuildCacheAvailability, error) {
				return client.BuildCacheAvailability{First: preview, Second: true}, test.preview
			},
		)
		slog.SetDefault(original)
		if (completion.installError != nil) != (test.install != nil) || (completion.previewError != nil) != (test.preview != nil) {
			t.Fatalf("install %v, preview %v: answer %+v", test.install, test.preview, completion)
		}
		if test.preview == nil && completion.preview != preview {
			t.Fatalf("install %v: the preview after it was not delivered: %+v", test.install, completion)
		}
		var got []string
		for line := range strings.Lines(output.String()) {
			if !strings.Contains(line, "level=DEBUG") {
				got = append(got, line)
			}
		}
		if len(got) != len(test.logged) {
			t.Fatalf("install %v, preview %v logged %q, want %q", test.install, test.preview, got, test.logged)
		}
		for i, want := range test.logged {
			if !strings.Contains(got[i], want) {
				t.Fatalf("install %v, preview %v logged %q, want %q", test.install, test.preview, got, test.logged)
			}
		}
	}
}

// Only a request that the cancellation flag ended is a cancellation. A reply
// that arrives as the flag is set is the daemon's answer, so a save it
// leaves unconfirmed is still logged at ERROR; a request the flag ended is
// logged at INFO for a save, which may still have been applied, and below
// INFO for a read.
func TestAMachineRequestIsCancelledOnlyWhenTheFlagEndedIt(t *testing.T) {
	reached := make(chan struct{}, 1)
	release := make(chan struct{})
	var hold atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hold.Load() {
			http.Error(w, "internal failure", http.StatusInternalServerError)
			return
		}
		select {
		case reached <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	// Closing the server waits for its handlers, so release them first.
	defer server.Close()
	defer close(release)
	api, err := client.NewHttpDaemonClient(server.URL, "machine-request-test")
	check(t, err)
	logged := func(effect jobEffect, err error) []string {
		var output bytes.Buffer
		original := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
		logJobFailure("installing mbx", effect, err)
		slog.SetDefault(original)
		return slices.Collect(strings.Lines(output.String()))
	}

	// The daemon's reply arrives, then the flag is set before the request
	// returns.
	cancelled := new(atomic.Bool)
	_, err = cancellableRequest(context.Background(), cancelled, func(ctx context.Context) (string, error) {
		value, err := api.InstallMbx(ctx, core.MachineLocal{})
		cancelled.Store(true)
		<-ctx.Done()
		return value, err
	})
	var reply *client.HttpApiError
	if !errors.As(err, &reply) || reply.Status != http.StatusInternalServerError || errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("the daemon's reply became %v", err)
	}
	if lines := logged(jobSaves, err); len(lines) != 1 || !strings.Contains(lines[0], `level=ERROR msg="dashboard save was not confirmed"`) {
		t.Fatalf("an unconfirmed install logged %q", lines)
	}

	// The flag ends a request the daemon has not answered.
	cancelled = new(atomic.Bool)
	hold.Store(true)
	go func() {
		<-reached
		cancelled.Store(true)
	}()
	_, err = cancellableRequest(context.Background(), cancelled, func(ctx context.Context) (string, error) {
		return api.InstallMbx(ctx, core.MachineLocal{})
	})
	if !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("a cancelled request answered %v", err)
	}
	if lines := logged(jobSaves, err); len(lines) != 1 || !strings.Contains(lines[0], `level=INFO msg="dashboard save was cancelled before it was confirmed"`) {
		t.Fatalf("a cancelled install logged %q", lines)
	}
	if lines := logged(jobReads, err); len(lines) != 0 {
		t.Fatalf("a cancelled read logged %q", lines)
	}
}

func TestMoveProviderChangedRefusalRetainsCode(t *testing.T) {
	refusal := client.DaemonRefusal{Code: core.MoveProviderChangedCode, Message: "destination changed"}
	failure := dashboardLifecycleFailureFrom(fmt.Errorf("submit: %w", refusal))
	if failure.code != core.MoveProviderChangedCode || failure.kind != dashboardLifecycleFailed {
		t.Fatalf("failure %#v", failure)
	}
}

// A project the daemon created or removed is not reported as a failure when
// the runtime feed has not shown the change by the deadline (#3268): the
// wizard is unlocked with its draft, the notice says the change was saved,
// and the feed's later config shows the change. A failed request still says
// it failed.
func TestAProjectChangeTheFeedConfirmsLateIsNotReportedAsFailed(t *testing.T) {
	for _, operation := range []string{"create", "remove"} {
		t.Run(operation, func(t *testing.T) {
			c := noticeOperations()
			cfg := &c.controller.Config
			cfg.Profiles = c.dashboard.Config().Profiles
			repo := "owner/fresh"
			bundle := core.ProjectBundle{PrimaryRepo: "fresh", Repositories: []core.ProjectRepository{{ID: "fresh", Github: &repo, Destination: "fresh"}}}
			clear(cfg.Bundles)
			if operation == "remove" {
				cfg.Bundles["fresh"] = bundle
			}
			d := tui.NewDashboardState(*cfg, c.controller.State, nil)
			c.dashboard = d
			terminal := newDashboardTerminal(160, 45)
			draw := func() string {
				terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, d, nil, nil, false) })
				return strings.Join(terminal.rows(), "\n")
			}
			click := func(label string) tui.DashboardAction {
				for y, line := range strings.Split(draw(), "\n") {
					if i := strings.Index(line, label); i >= 0 {
						pos := tea.Mouse{X: len([]rune(line[:i])), Y: y, Button: tea.MouseLeft}
						action := d.HandleMouse(tea.MouseClickMsg(pos))
						draw()
						release := d.HandleMouse(tea.MouseReleaseMsg(pos))
						if _, ok := action.(tui.DashboardActionNone); ok {
							return release
						}
						return action
					}
				}
				t.Fatalf("missing %s:\n%s", label, draw())
				return nil
			}
			d.DispatchCommand(tui.CommandIdNewSessionWizard)
			enter := func() tui.DashboardAction { return d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter}) }
			d.HandleKey(tea.KeyPressMsg{Code: tea.KeyRight})
			enter()
			enter()
			var saved, failed dashboardIoUpdate
			var want string
			if operation == "create" {
				click("URL or Path")
				for _, r := range repo {
					d.HandleKey(tea.KeyPressMsg{Code: r, Text: string(r)})
				}
				action := enter()
				a, ok := action.(tui.DashboardActionCreateBundle)
				if !ok || a.RequestID == 0 {
					t.Fatalf("%#v\n%s", action, draw())
				}
				saved = dashboardIoUpdateCreatedBundle{requestID: a.RequestID, created: createdBundleUpdate{bundleID: "fresh", bundle: bundle}}
				failed = dashboardIoUpdateCreatedBundle{requestID: a.RequestID, err: errors.New("denied")}
				want = "Could not use project: denied"
			} else {
				action := click("Remove")
				a, ok := action.(tui.DashboardActionRemoveBundle)
				if !ok || a.RequestID == 0 {
					t.Fatalf("%#v\n%s", action, draw())
				}
				saved = dashboardIoUpdateRemovedBundle{requestID: a.RequestID, bundleID: a.BundleID}
				failed = dashboardIoUpdateRemovedBundle{requestID: a.RequestID, bundleID: a.BundleID, err: errors.New("denied")}
				want = "Could not remove project: denied"
			}
			c.applyDashboardIoUpdate(saved)
			if n, _ := d.Notice(); n != "Saved; waiting for the runtime view…" || len(c.pendingRuntimeUpdates) != 1 {
				t.Fatalf("pending: %q", n)
			}
			c.pendingRuntimeUpdates[0].deadline = time.Now().Add(-time.Second)
			c.drainDashboardIo()
			if n, _ := d.Notice(); n != runtimeConfirmationMissing {
				t.Errorf("expired: %q", n)
			}
			emptyBar(d)
			if s := draw(); strings.Contains(s, "Could not") || strings.Contains(s, "operation was saved") || !strings.Contains(s, repo) {
				t.Errorf("draft:\n%s", s)
			}
			// Both requests should now allow navigation in the same draft.
			if operation == "remove" {
				click("Add…")
			} else {
				click("Recent")
			}
			if s := draw(); !strings.Contains(s, "●Recent") {
				t.Fatalf("wizard still locked:\n%s", s)
			}
			if operation == "remove" {
				click("Back")
			}
			cfg.Bundles = maps.Clone(cfg.Bundles)
			if operation == "create" {
				cfg.Bundles["fresh"] = bundle
			} else {
				delete(cfg.Bundles, "fresh")
			}
			d.SetConfig(*cfg)
			c.drainDashboardIo()
			// Navigate back to the project picker to verify input is unlocked.
			click("Back")
			if operation == "remove" {
				enter()
			}
			if s := draw(); len(c.pendingRuntimeUpdates) != 0 || strings.Contains(s, "Could not") || strings.Contains(s, repo) != (operation == "create") {
				t.Errorf("after refresh:\n%s", s)
			}
			c.applyDashboardIoUpdate(failed)
			if n, _ := d.Notice(); n != want {
				t.Errorf("RPC failure: %q", n)
			}
		})
	}
}

// A saved change the runtime feed has not confirmed in time is not a failure
// (#3268): Recent messages logs it as a plain notice, and a failure still in
// its protected display time stays on the bar without counting it.
func TestAnExpiredRuntimeWaitIsNotCountedAsAFailure(t *testing.T) {
	launch := dashboardIoUpdateCreateSession{update: dashboardCreateSessionUpdateRegistered{registered: &registeredDashboardSession{
		retryLaunch: tui.DashboardActionNone{},
		session:     lifecycleSession("created", "workspace", core.SessionStateProvisioning),
		cancelled:   new(atomic.Bool),
	}}}
	for name, update := range map[string]dashboardIoUpdate{
		"session launch":  launch,
		"project created": dashboardIoUpdateCreatedBundle{requestID: 7, created: createdBundleUpdate{bundleID: "fresh"}},
		"project removed": dashboardIoUpdateRemovedBundle{requestID: 7, bundleID: "hel"},
	} {
		t.Run(name, func(t *testing.T) {
			c := noticeOperations()
			notices := chat.NewNotices()
			c.dashboard.ShareNotices(notices)
			const failure = "Could not save the layout."
			c.dashboard.SetFailureNotice(failure)
			c.applyDashboardIoUpdate(runtimeWaitExpired(update))
			if notice, _ := c.dashboard.Notice(); notice != failure {
				t.Errorf("bar %q, want the earlier failure %q", notice, failure)
			}
			history := notices.History()
			if len(history) == 0 || history[0].Text != runtimeConfirmationMissing || history[0].Failure {
				t.Errorf("Recent messages %+v, want the expiry newest and not a failure", history)
			}
		})
	}
}

// The rename response can arrive before the runtime feed. Compare the
// saved title with other sessions, excluding the old copy of this session.
func TestRenameNoticeBeforeRuntimeFeed(t *testing.T) {
	const id = "a1b2c3d4-renamed"
	old := lifecycleSession(id, "main", core.SessionStateStopped)
	old.Title = "Original"
	peer := lifecycleSession("e5f6a7b8-peer", "main", core.SessionStateStopped)
	peer.Title = "Fix the parser"
	c := newLaunchLoop(t).c
	c.controller.State = lifecycleTestState(old, peer)
	c.applyDashboardIoUpdate(dashboardIoUpdateRenameSession{sessionID: id, title: peer.Title})
	requireNotice(t, c.dashboard, "Renamed session to Fix the parser · a1b2c3d4")
	if got := c.sessionNoticeName(peer.ID); got != peer.Title {
		t.Fatalf("early rename changed peer name to %q", got)
	}
	if got := c.controller.State.Sessions.GetShared(id).ListedTitle(); got != old.Title {
		t.Fatalf("rename changed feed title to %q", got)
	}
}

func TestNoticeLookupsDoNotReplaySuspendedHistory(t *testing.T) {
	var c dashboardContext
	peer := lifecycleSession("12345678-peer", "main", core.SessionStateStopped)
	peer.Title = "Parser"
	c.controller.State = lifecycleTestState(peer)
	gone := peer
	gone.ID = "abcdef01-launch"
	reload := lifecycleReload{update: dashboardLifecycleUpdate{sessionID: gone.ID, launch: &registeredDashboardSession{session: gone}}}
	measure := func() float64 {
		return testing.AllocsPerRun(10, func() {
			if got := reload.noticeName(&c); got.String() != "Parser · abcdef01" {
				t.Fatalf("vanished launch named %q", got)
			}
			if got := c.sessionNoticeName(peer.ID); got != peer.Title {
				t.Fatalf("launch changed peer name to %q", got)
			}
		})
	}
	small := measure()
	for i := range 1000 {
		record := lifecycleSession(fmt.Sprintf("%08x-history", i), "main", core.SessionStateStopped)
		record.Title = record.ID
		c.controller.State.Sessions.Insert(record.ID, record)
	}
	if large := measure(); large > small {
		t.Fatalf("notice lookup allocations grew from %g to %g", small, large)
	}
	c.controller.State.Sessions.Insert(gone.ID, gone)
	if got := c.sessionNoticeName(peer.ID); got != "Parser · 12345678" {
		t.Fatalf("controller update left stale peer name %q", got)
	}
}
