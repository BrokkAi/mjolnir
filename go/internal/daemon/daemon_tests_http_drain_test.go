// Port of the dashboard HTTP tests of mj-daemon/src/daemon/tests.rs that run
// the real HTTP API over a runtime state while the upgrade gate drains:
// `terminal_dashboard_routes_round_trip_and_reads_continue_during_drain`
// through `streaming_operations_require_terminal_auth_and_invalid_login_refuses_before_streaming`
// (Rust lines 21404-21900) and
// `preferred_profile_mutations_persist_and_publish_to_the_runtime_feed`
// (21998-22072; dmn-t). Each test that drains the process-wide gate runs
// alone in a child process with its own store (`startupPromptTestStore`).

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// httpDrainBound bounds every wait of these tests, so a request that never
// answers fails the test instead of hanging it. It is not a production
// timeout.
const httpDrainBound = 60 * time.Second

// httpDrainPodmanTarget is `TargetTemplate::LocalPodman { container:
// serde_json::from_value(json!({})).unwrap() }`.
func httpDrainPodmanTarget(t *testing.T) core.TargetTemplate {
	t.Helper()
	var container core.ContainerTemplate
	if err := json.Unmarshal([]byte("{}"), &container); err != nil {
		t.Fatal(err)
	}
	return core.TargetTemplateLocalPodman{ContainerTemplate: container}
}

// httpDrainAttachmentCount is `state.attachments().len()`.
func httpDrainAttachmentCount(state *RuntimeState) int {
	attachments := state.attachments()
	defer state.attachmentsField.Unlock()
	return len(*attachments)
}

// httpDrainAsAPIError is `error.downcast_ref::<HttpApiError>().unwrap()`.
func httpDrainAsAPIError(t *testing.T, err error) *client.HttpApiError {
	t.Helper()
	var failure *client.HttpApiError
	if !errors.As(err, &failure) {
		t.Fatalf("the error is %T (%v), want an HttpApiError", err, err)
	}
	return failure
}

func TestTerminalDashboardRoutesRoundTripAndReadsContinueDuringDrain(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), httpDrainBound)
	defer cancel()
	config := core.DefaultConfig()
	config.Targets["container"] = httpDrainPodmanTarget(t)
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Dashboard HTTP")
	if err != nil {
		t.Fatal(err)
	}
	const id = "stopped-dashboard-session"
	session := runtimeTestSession(id, workspace.ID, core.SessionStateStopped)
	session.TargetTemplateID = "container"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestDashboardHTTPAPI(t, state)
	terminal := api.HTTP

	sizes := core.NewPaneSizes()
	sizes.Sessions = core.PaneSizeMinimized
	layout := core.NewConversationLayout()
	layout.Sessions[layout.Focus] = id
	if err := terminal.SaveWorkspacePaneSizes(ctx, workspace.ID, sizes); err != nil {
		t.Fatal(err)
	}
	if err := terminal.SaveWorkspaceLayout(ctx, workspace.ID, layout); err != nil {
		t.Fatal(err)
	}
	remember := func(source string) {
		t.Helper()
		if err := store.RememberMountSources("local", []core.AdditionalMount{{Source: source}}); err != nil {
			t.Fatal(err)
		}
	}
	remember("/forgotten/mount")
	before, err := terminal.StoredSessionMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	forgotten := *before.MountHistory.Index("local")
	mountHistory := []string{"/retained/mount"}
	remember(mountHistory[0])
	preview, err := terminal.SetSessionContainerSettings(ctx, id, nil, []core.AdditionalMount{}, forgotten)
	if err != nil {
		t.Fatal(err)
	}
	if preview != nil {
		t.Fatalf("the container settings answered a preview %+v, want none", preview)
	}
	metadata, err := terminal.StoredSessionMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision.Generation == 0 || metadata.Revision.Generation != before.Revision.Generation || metadata.Revision.Sequence <= before.Revision.Sequence {
		t.Fatalf("store revision before save %+v, after %+v", before.Revision, metadata.Revision)
	}
	if got, found := metadata.MountHistory.Get("local"); !found || !reflect.DeepEqual(got, mountHistory) {
		t.Fatalf("mount history for local = %v (found %v), want %v", got, found, mountHistory)
	}

	gate := core.UpgradeGate()
	gate.BeginDraining()
	if !gate.IsDraining() {
		t.Fatal("the gate is not draining")
	}
	layouts, err := terminal.WorkspaceLayouts(ctx, []string{workspace.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := layouts.PaneSizes[workspace.ID]; got != sizes {
		t.Fatalf("pane sizes = %+v, want %+v", got, sizes)
	}
	if got := layouts.ConversationLayouts[workspace.ID]; !reflect.DeepEqual(got, layout) {
		t.Fatalf("conversation layout = %+v, want %+v", got, layout)
	}
	startup, err := terminal.DashboardStartup(ctx, "terminal", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if startup.Metadata.Revision != metadata.Revision {
		t.Fatalf("startup revision %+v, want %+v during drain", startup.Metadata.Revision, metadata.Revision)
	}
	tail, err := terminal.SessionTail(ctx, "missing", startup.Runtime.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	if tail.Kind != wiretypes.SessionTailReplyNoTail {
		t.Fatalf("the tail of a missing session = %+v, want no tail", tail)
	}
	if err := terminal.RecordOperatorActivity(ctx); err != nil {
		t.Fatal(err)
	}
	if !gate.IsDraining() {
		t.Fatal("recording operator activity ended the drain")
	}
	refused := terminal.Attach(ctx, "terminal")
	if refused == nil {
		t.Fatal("attach was accepted while the daemon drains")
	}
	if !httpDrainAsAPIError(t, refused).IsHandoff() {
		t.Fatalf("attach refusal %v is not a handoff refusal", refused)
	}
	if count := httpDrainAttachmentCount(state); count != 0 {
		t.Fatalf("the refused attach left %d attachments", count)
	}

	api.Stop(t)
}

func TestContainerSettingsLateAdmissionRefusesBothHTTPPathsWithoutWriting(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), httpDrainBound)
	defer cancel()
	config := core.DefaultConfig()
	config.Targets["container"] = httpDrainPodmanTarget(t)
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Container settings")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("settings-session", workspace.ID, core.SessionStateStopped)
	session.TargetTemplateID = "container"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}

	if err := store.RememberMountSources("local", []core.AdditionalMount{{Source: "/refused/mount"}}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + listener.Addr().String()
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestDashboardHTTPAPIOn(t, state, listener)
	allocation := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	terminalBody, err := json.Marshal(client.ContainerSettingsRequest{
		ResourceAllocation:    allocation,
		Mounts:                []core.AdditionalMount{},
		ForgottenMountSources: []string{"/refused/mount"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var shared core.SessionResourceAllocation = allocation
	webBody, err := json.Marshal(server.ControllerActionSetContainerSettings{
		SessionID:          session.ID,
		ResourceAllocation: &shared,
		Mounts:             []core.AdditionalMount{},
	})
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := http.NewRequestWithContext(ctx, http.MethodPut, baseURL+"/api/v1/sessions/"+session.ID+"/container-settings", bytes.NewReader(terminalBody))
	if err != nil {
		t.Fatal(err)
	}
	web, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/v1/actions", bytes.NewReader(webBody))
	if err != nil {
		t.Fatal(err)
	}
	httpClient := &http.Client{Transport: &http.Transport{Proxy: nil}}
	defer httpClient.CloseIdleConnections()
	gate := core.UpgradeGate()
	gate.BeginDraining()
	for _, request := range []*http.Request{terminal, web} {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+testHTTPAPIToken)
		response, err := httpClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		decodeErr := json.NewDecoder(response.Body).Decode(&body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s %s answered %d, want 503", request.Method, request.URL.Path, response.StatusCode)
		}
		if got := response.Header.Get("Retry-After"); got != "1" {
			t.Fatalf("retry-after = %q, want 1", got)
		}
		if got := response.Header.Get(server.UpgradeHeader); got != "pending" {
			t.Fatalf("%s = %q, want pending", server.UpgradeHeader, got)
		}
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if body["code"] != "daemon_handoff" {
			t.Fatalf("response code = %v, want daemon_handoff", body["code"])
		}
		stored, err := store.LoadStateFrom(store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		record := stored.Sessions.GetShared(session.ID)
		if record == nil {
			t.Fatalf("session %s is not in the store", session.ID)
		}
		if record.ResourceAllocation != nil {
			t.Fatalf("a refused request wrote the resource allocation %+v", record.ResourceAllocation)
		}
		if record.UpdatedAt != session.UpdatedAt {
			t.Fatalf("a refused request touched the session: updated_at %v, want %v", record.UpdatedAt, session.UpdatedAt)
		}
		if got, _ := stored.MountHistory.Get("local"); !reflect.DeepEqual(got, []string{"/refused/mount"}) {
			t.Fatalf("a refused request wrote the mount history")
		}
	}
	api.Stop(t)
}

func TestContainerSettingsMountProbeIsCancellableWithoutUpgradeAdmission(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*httpDrainBound)
	defer cancel()
	root := t.TempDir()
	proxy := installBlockingStandIn(t, root, "ssh-proxy", root)
	var container core.ContainerTemplate
	if err := json.Unmarshal([]byte("{}"), &container); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Targets["container"] = core.TargetTemplateSshPodman{
		SSH: core.SshConnection{
			Host: "container-settings-cancellation.invalid",
			ExtraArgs: []string{
				"-o", "ProxyCommand=" + proxyCommandProgram(t, proxy),
				"-o", "ControlMaster=no",
				"-o", "ControlPath=none",
			},
		},
		ContainerTemplate: container,
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Container probe")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("settings-probe", workspace.ID, core.SessionStateStopped)
	session.TargetTemplateID = "container"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}

	state := testRuntimeStateLoadingTheStore(t)
	api := startTestDashboardHTTPAPI(t, state)
	requestCtx, abort := context.WithCancel(ctx)
	defer abort()
	request := make(chan error, 1)
	go func() {
		_, err := api.HTTP.SetSessionContainerSettings(requestCtx, session.ID, nil, []core.AdditionalMount{{
			Source:      "/remote/settings-source",
			Destination: "/settings",
			Access:      core.MountAccessRo,
		}}, []string{})
		request <- err
	}()
	var processes []uint32
	for deadline := time.Now().Add(httpDrainBound); ; time.Sleep(10 * time.Millisecond) {
		var started bool
		if processes, started = blockingStandInProcesses(t, root); started {
			break
		}
		select {
		case err := <-request:
			t.Fatalf("mount validation finished before reaching SSH: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("OpenSSH proxy never started")
		}
	}
	for _, pid := range processes {
		if !client.ProcessIsAlive(pid) {
			t.Fatalf("the SSH proxy's process %d is not running", pid)
		}
	}
	gate := core.UpgradeGate()
	if blockers := gate.Blockers(); len(blockers) != 0 {
		labels := make([]string, 0, len(blockers))
		for _, blocker := range blockers {
			labels = append(labels, blocker.Label)
		}
		t.Fatalf("mount probe held upgrade admission: %v", labels)
	}
	if !gate.TryClose() {
		t.Fatal("the in-flight SSH probe blocked the handoff")
	}

	abort()
	select {
	case err := <-request:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the aborted request ended with %v, want a cancellation", err)
		}
	case <-time.After(httpDrainBound):
		t.Fatal("the aborted request never returned")
	}
	if survivor := blockingStandInSurvivor(processes, httpDrainBound); survivor != 0 {
		t.Fatalf("disconnect left the mount probe's SSH proxy alive: process %d", survivor)
	}
	stored, err := store.LoadStateFrom(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	record := stored.Sessions.GetShared(session.ID)
	if record == nil || len(record.AdditionalMounts) != 0 {
		t.Fatalf("the cancelled probe saved mounts: %+v", record)
	}
	if !stored.MountHistory.IsEmpty() {
		t.Fatal("the cancelled probe wrote the mount history")
	}
	api.Stop(t)
}

func TestSetupSaveReloadFailure(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	config := core.DefaultConfig()
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	seedSetupActivity(t, state)
	state.controllerLoader = func() (controller.Controller, error) { return controller.Controller{}, errors.New("reload failed") }
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	original, err := core.SerdeJSON(config)
	if err != nil {
		t.Fatal(err)
	}
	config.Spinner = core.SpinnerStyleWave
	updated, err := core.SerdeJSON(config)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := api.HTTP.SaveSetup(t.Context(), string(original), string(updated), nil)
	if err != nil || saved.Receipt != nil || saved.Config.Spinner != config.Spinner {
		t.Fatalf("save after reload failure: receipt %v, spinner %v, error %v", saved.Receipt, saved.Config.Spinner, err)
	}
	if disk, err := core.ConfigLoad(); err != nil || disk.Spinner != config.Spinner {
		t.Fatalf("persisted spinner %v, error %v", disk.Spinner, err)
	}
}

func seedSetupActivity(t *testing.T, state *RuntimeState) {
	t.Helper()
	activity, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	if err := state.initActivity("setup-daemon", activity); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalSetupAndViewerRoundTripAndOnlyWritesRefuseDuringDrain(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), httpDrainBound)
	defer cancel()
	// A file from an older build may hold a prefix no session can use; the
	// saves below that leave it alone go through (#2303).
	oldMachine := core.MachineSsh{SSH: core.SshConnection{Host: "old.test"}, WorkspacePrefix: "./"}
	config := core.DefaultConfig()
	config.Machines["old"] = oldMachine
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	seedSetupActivity(t, state)
	if !state.apiCredential.Set("external-api-test-credential") {
		t.Fatal("the API credential was already set")
	}
	api := startTestDashboardHTTPAPI(t, state)
	terminal := api.HTTP
	original, err := terminal.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	updated := original
	updated.Spinner = core.SpinnerStyleWave
	originalJSON, err := core.SerdeJSON(original)
	if err != nil {
		t.Fatal(err)
	}
	updatedJSON, err := core.SerdeJSON(updated)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := terminal.SaveSetup(ctx, string(originalJSON), string(updatedJSON), nil)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Receipt == nil || saved.Receipt.Incarnation != "setup-daemon" || saved.Receipt.Revision == 0 || saved.Receipt.Revision > state.revisions.current() {
		t.Fatalf("setup save receipt: %+v", saved.Receipt)
	}
	if saved.Config.Spinner != updated.Spinner {
		t.Fatalf("saved spinner = %v, want %v", saved.Config.Spinner, updated.Spinner)
	}
	if reread, err := terminal.Config(ctx); err != nil || reread.Spinner != updated.Spinner {
		t.Fatalf("config after save: spinner %v, error %v; want %v", reread.Spinner, err, updated.Spinner)
	}
	// A save that carries a secret writes it beside the configuration.
	if _, err := terminal.SaveSetup(ctx, string(updatedJSON), string(updatedJSON), map[string]string{"DEEPSEEK_API_KEY": "sk-round-trip"}); err != nil {
		t.Fatal(err)
	}
	if secrets, err := core.LoadSecrets(core.SecretsPathBeside(core.ConfigPath())); err != nil || secrets["DEEPSEEK_API_KEY"] != "sk-round-trip" {
		t.Fatalf("secrets after save = %v, error %v", secrets, err)
	}
	wantAccess, err := json.Marshal(state.WebViewer.Access())
	if err != nil {
		t.Fatal(err)
	}
	access, err := terminal.WebAccess(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gotAccess, err := json.Marshal(access)
	if err != nil {
		t.Fatal(err)
	}
	if !jsonDocumentsEqual(t, gotAccess, wantAccess) {
		t.Fatalf("web access = %s, want %s", gotAccess, wantAccess)
	}
	if credential, err := terminal.APICredential(ctx); err != nil || credential != "external-api-test-credential" {
		t.Fatalf("API credential = %q, error %v", credential, err)
	}

	// Hard-won: #2095: a French terminal's refused save was answered in English.
	t.Cleanup(func() { l10n.Configure("") })
	l10n.Configure("fr")
	invalid := updated
	invalid.Subagents.MaxConcurrent = 99
	invalidJSON, err := core.SerdeJSON(invalid)
	if err != nil {
		t.Fatal(err)
	}
	_, refusedErr := terminal.SaveSetup(ctx, string(updatedJSON), string(invalidJSON), nil)
	if refusedErr == nil {
		t.Fatal("a save the configuration refuses was accepted")
	}
	refused := httpDrainAsAPIError(t, refusedErr)
	if want := "[subagents] `max_concurrent` doit être compris entre 1 et 64"; refused.Status != http.StatusBadRequest || refused.Message != want {
		t.Fatalf("refusal = %d %q, want 400 %q", refused.Status, refused.Message, want)
	}
	l10n.Configure("")

	if err := terminal.SaveSpinnerStyle(ctx, updated.Spinner); err != nil {
		t.Fatal(err)
	}
	unusable := updated
	unusable.Machines = maps.Clone(updated.Machines)
	oldMachine.WorkspacePrefix = "//"
	unusable.Machines["old"] = oldMachine
	unusableJSON, err := core.SerdeJSON(unusable)
	if err != nil {
		t.Fatal(err)
	}
	_, refusedErr = terminal.SaveSetup(ctx, string(updatedJSON), string(unusableJSON), nil)
	if refusedErr == nil {
		t.Fatal("a workspace_prefix no session can use was saved")
	}
	if refused := httpDrainAsAPIError(t, refusedErr); refused.Status != http.StatusBadRequest || !strings.Contains(refused.Message, `machine "old": workspace_prefix "//"`) {
		t.Fatalf("refusal = %d %q", refused.Status, refused.Message)
	}

	gate := core.UpgradeGate()
	gate.BeginDraining()
	if _, err := terminal.FirstRunSetupDue(ctx); err != nil {
		t.Fatalf("first-run setup during drain: %v", err)
	}
	if reread, err := terminal.Config(ctx); err != nil || reread.Spinner != updated.Spinner {
		t.Fatalf("config during drain: spinner %v, error %v; want %v", reread.Spinner, err, updated.Spinner)
	}
	paths := []string{core.CurrentDataLayout().Root()}
	checked, err := terminal.CheckProjectDirectories(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if want := []wiretypes.DaemonPair[string, bool]{{First: paths[0], Second: true}}; !reflect.DeepEqual(checked, want) {
		t.Fatalf("checked directories = %+v, want %+v", checked, want)
	}
	if blockers := gate.Blockers(); len(blockers) != 0 {
		t.Fatalf("reads during drain held admission: %+v", blockers)
	}
	_, saveErr := terminal.SaveSetup(ctx, string(updatedJSON), string(originalJSON), nil)
	for _, err := range []error{
		saveErr,
		terminal.SaveSpinnerStyle(ctx, original.Spinner),
		func() error {
			_, err := terminal.RefreshQuota(ctx, "")
			return err
		}(),
	} {
		if err == nil {
			t.Fatal("a write was accepted while the daemon drains")
		}
		failure := httpDrainAsAPIError(t, err)
		if failure.Status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", failure.Status)
		}
		if !failure.IsHandoff() {
			t.Fatalf("%v is not a handoff refusal", failure)
		}
	}
	api.Stop(t)
}

// jsonDocumentsEqual compares two JSON documents as values (serde_json's
// `to_value` equality), not as text.
func jsonDocumentsEqual(t *testing.T, left []byte, right []byte) bool {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(left, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(right, &b); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(a, b)
}

func TestTerminalRecoveryDestroyHoldsBoundedAdmissionAfterDisconnect(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*httpDrainBound)
	defer cancel()
	state, recovery, upgrades := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	// The coordinator stays reachable for the whole test: dropping it closes
	// the session gate.
	defer func() { _ = upgrades }()
	const sessionID = "held-orphan"
	// Hold the session slot so the HTTP backend cannot finish its teardown.
	sessionHold, refusal := recovery.TryEnterForeground(sessionID, "test session reservation", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatalf("the session slot was refused: %+v", refusal)
	}
	api := startTestDashboardHTTPAPI(t, state)
	gate := core.UpgradeGate()
	destroyCtx, abort := context.WithCancel(ctx)
	defer abort()
	destroy := make(chan error, 1)
	go func() {
		_, err := api.HTTP.DestroyRecovery(destroyCtx, sessionID, "bare", nil, sessionID, false)
		destroy <- err
	}()
	for deadline := time.Now().Add(httpDrainBound); !slices.Contains(gate.ActiveLabels(), core.DestroyLabel); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the HTTP destroy must acquire admission")
		}
	}
	if got, want := gate.ActiveLabels(), []string{"session destroy"}; !slices.Equal(got, want) {
		t.Fatalf("active labels = %v, want %v", got, want)
	}
	if gate.TryClose() {
		t.Fatal("a destroy in flight did not hold the handoff")
	}
	if !gate.DestroysHoldTheStop() {
		t.Fatal("the destroy does not hold the stop")
	}

	abort()
	select {
	case err := <-destroy:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the aborted destroy ended with %v, want a cancellation", err)
		}
	case <-time.After(httpDrainBound):
		t.Fatal("the aborted destroy never returned")
	}
	// Wait for the HTTP server to drop the handler before checking ownership.
	api.Stop(t)
	if gate.TryClose() {
		t.Fatal("the disconnected destroy no longer held the handoff")
	}
	if !gate.DestroysHoldTheStop() {
		t.Fatal("the disconnected destroy no longer holds the stop")
	}
	sessionHold.Release()
	for deadline := time.Now().Add(httpDrainBound); len(gate.ActiveLabels()) != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the detached destroy must finish and release admission: %v", gate.ActiveLabels())
		}
	}
	if gate.DestroysHoldTheStop() {
		t.Fatal("a finished destroy still holds the stop")
	}
	if !gate.TryClose() {
		t.Fatal("nothing holds admission, but the handoff is refused")
	}
}

func TestHTTPRuntimeChangesServesLargeFramesAndWaitsWithoutUpgradeAdmission(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*httpDrainBound)
	defer cancel()
	state := testRuntimeState(t)
	// More than one frame's worth of text, so the snapshot is a frame larger
	// than the frame limit's bound on a single write.
	text := strings.Repeat("x", client.MaxFrameBytes+1024)
	config := core.DefaultConfig()
	config.Bundles["large"] = core.ProjectBundle{PrimaryRepo: text, Repositories: []core.ProjectRepository{}}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(config)
		return struct{}{}
	})
	api := startTestDashboardHTTPAPI(t, state)
	terminal := api.HTTP
	snapshot, err := terminal.RuntimeChanges(ctx, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Kind != wiretypes.RuntimeFrameSnapshot {
		t.Fatalf("the initial runtime response is frame kind %v, want a snapshot", snapshot.Kind)
	}
	installed := snapshot.Projection.Metadata.InstalledConfig()
	if got := installed.Bundles["large"].PrimaryRepo; got != text {
		t.Fatalf("the large bundle came back with %d bytes, want %d", len(got), len(text))
	}
	cursor := snapshot.Cursor
	delta, err := terminal.RuntimeChanges(ctx, &cursor, false)
	if err != nil {
		t.Fatal(err)
	}
	if delta.Kind != wiretypes.RuntimeFrameDelta {
		t.Fatalf("a current cursor got frame kind %v, want a delta", delta.Kind)
	}
	if !reflect.DeepEqual(delta.From, delta.Cursor) {
		t.Fatalf("an empty delta moved the cursor: from %+v to %+v", delta.From, delta.Cursor)
	}
	current := delta.Cursor
	expired := current
	expired.SubagentParents = maps.Clone(current.SubagentParents)
	expired.Incarnation = "expired-daemon"
	reset, err := terminal.RuntimeChanges(ctx, &expired, false)
	if err != nil {
		t.Fatal(err)
	}
	if reset.Kind != wiretypes.RuntimeFrameSnapshot {
		t.Fatalf("an expired cursor got frame kind %v, want a snapshot", reset.Kind)
	}

	gate := core.UpgradeGate()
	gate.BeginDraining()
	waitCtx, abort := context.WithCancel(ctx)
	defer abort()
	type longPoll struct {
		frame wiretypes.RuntimeFrame
		err   error
	}
	wait := make(chan longPoll, 1)
	go func() {
		frame, err := terminal.RuntimeChanges(waitCtx, &current, true)
		wait <- longPoll{frame, err}
	}()
	select {
	case result := <-wait:
		t.Fatalf("long poll must remain pending during drain: %+v", result)
	case <-time.After(200 * time.Millisecond):
	}
	if !gate.TryClose() {
		labels := make([]string, 0)
		for _, blocker := range gate.Blockers() {
			labels = append(labels, blocker.Label)
		}
		t.Fatalf("the long poll must not hold admission: %v", labels)
	}
	api.Shutdown()
	select {
	case result := <-wait:
		var lost client.DaemonTransportLost
		if result.err == nil || !errors.As(result.err, &lost) {
			t.Fatalf("the long poll ended with %v, want a lost transport", result.err)
		}
	case <-time.After(httpDrainBound):
		t.Fatal("the long poll outlived the server")
	}
	api.Wait(t)
}

func TestStreamingOperationsRequireTerminalAuthAndInvalidLoginRefusesBeforeStreaming(t *testing.T) {
	isolateTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), httpDrainBound)
	defer cancel()
	state := testRuntimeState(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	api := startTestDashboardHTTPAPIOn(t, state, listener)
	httpClient := &http.Client{Transport: &http.Transport{Proxy: nil}}
	defer httpClient.CloseIdleConnections()
	for _, entry := range []struct {
		path string
		body any
	}{
		{"runtime/changes", map[string]any{"wait": false, "subagent_parents": []string{}}},
		{"recovery/adopt", map[string]any{"session_id": "orphan", "target_id": "bare", "all_instances": false}},
		{"login-terminal", map[string]any{"profile_id": "missing", "cols": 80, "rows": 24}},
		{"login-terminal/missing/input", map[string]any{"Resize": map[string]any{"cols": 80, "rows": 24}}},
	} {
		body, err := json.Marshal(entry.body)
		if err != nil {
			t.Fatal(err)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/api/v1/"+entry.path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer public-test-token")
		response, err := httpClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != 403 {
			t.Fatalf("%s answered %d, want 403", entry.path, response.StatusCode)
		}
	}
	terminal, err := api.HTTP.OpenLoginTerminal(ctx, "missing", 80, 24)
	if err == nil {
		_ = terminal
		t.Fatal("an unknown profile must be rejected before response headers")
	}
	failure := httpDrainAsAPIError(t, err)
	if failure.Status != 400 {
		t.Fatalf("status = %d, want 400", failure.Status)
	}
	if !strings.Contains(failure.Message, "missing") {
		t.Fatalf("message %q does not name the profile", failure.Message)
	}
	api.Stop(t)
}

func TestPreferredProfileMutationsPersistAndPublishToTheRuntimeFeed(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	var replica wiretypes.RuntimeReplica
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	preferredInFeed := func() []string {
		return slices.Sorted(maps.Keys(replica.Projection.Metadata.Quotas.Get().PreferredProfiles))
	}
	preferredInStore := func() []string {
		stored, err := store.LoadPreferredProfiles()
		if err != nil {
			t.Fatal(err)
		}
		return slices.Sorted(maps.Keys(stored))
	}
	advance := func() {
		t.Helper()
		feedApply(t, &replica, feedMustChanges(t, state, feedCursor(&replica), true))
	}
	if err := state.setPreferredProfileSync("codex", true); err != nil {
		t.Fatal(err)
	}
	if !state.quotaTelemetry.IsPreferred("codex") {
		t.Fatal("codex is not preferred after being pinned")
	}
	if got, want := preferredInStore(), []string{"codex"}; !slices.Equal(got, want) {
		t.Fatalf("stored preferred profiles = %v, want %v", got, want)
	}
	advance()
	if got, want := preferredInFeed(), []string{"codex"}; !slices.Equal(got, want) {
		t.Fatalf("published preferred profiles = %v, want %v", got, want)
	}

	// Reload uses the same publication path, including a profile renamed by the store.
	if _, err := store.RenameProfileReferences("codex", "renamed"); err != nil {
		t.Fatal(err)
	}
	state.reloadPreferredProfilesFromStore()
	if state.quotaTelemetry.IsPreferred("codex") {
		t.Fatal("the renamed profile is still preferred under its old name")
	}
	if !state.quotaTelemetry.IsPreferred("renamed") {
		t.Fatal("the renamed profile lost its preference")
	}
	advance()
	if got, want := preferredInFeed(), []string{"renamed"}; !slices.Equal(got, want) {
		t.Fatalf("published preferred profiles after the rename = %v, want %v", got, want)
	}

	if err := state.setPreferredProfileSync("renamed", false); err != nil {
		t.Fatal(err)
	}
	advance()
	if got := state.quotaTelemetry.PreferredProfiles(); len(got) != 0 {
		t.Fatalf("telemetry still prefers %v", got)
	}
	if got := preferredInFeed(); len(got) != 0 {
		t.Fatalf("the feed still publishes %v", got)
	}
	if got := preferredInStore(); len(got) != 0 {
		t.Fatalf("the store still holds %v", got)
	}
}

func TestRemovedRuntimeHTTP(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	config := core.DefaultConfig()
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Container upgrade")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("upgrade-session", workspace.ID, core.SessionStateRunning)
	session.TargetTemplateID = "removed"
	session.Target = core.TargetLocatorLocalPodman{ContainerID: "container", WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "workspace"}}
	recorded := core.TargetRuntimeSettingsFromTemplate(httpDrainPodmanTarget(t))
	session.TargetRuntime = &recorded
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	_, err = config.EnsureTargetEnabled(session.TargetTemplateID)
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("missing runtime: %v", err)
	}
	want := refusal.MessageIn(l10n.For("fr"))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	api := startTestDashboardHTTPAPIOn(t, testRuntimeStateLoadingTheStore(t), listener)
	defer api.Stop(t)
	url := "http://" + listener.Addr().String() + "/api/v1/sessions/" + session.ID + "/container-upgrade"
	for name, token := range map[string]string{"browser": "public-test-token", "terminal": testHTTPAPIToken} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Accept-Language", "fr")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var body struct{ Error string }
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatal(resp.Status, err)
			}
			if resp.StatusCode != http.StatusBadRequest || body.Error != want {
				t.Errorf("got %s %q, want 400 %q", resp.Status, body.Error, want)
			}
		})
	}
	t.Run("session mounts", func(t *testing.T) {
		source := t.TempDir()
		body, err := json.Marshal(client.ValidateSessionMountsRequest{TargetID: session.TargetTemplateID, Mounts: []core.AdditionalMount{{Source: source, Destination: "/project", Access: core.MountAccessRo}}})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+listener.Addr().String()+"/api/v1/mounts/session/validate", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testHTTPAPIToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Language", "fr")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var pair []string
		if err := json.NewDecoder(resp.Body).Decode(&pair); err != nil {
			t.Fatal(resp.Status, err)
		}
		if resp.StatusCode != http.StatusOK || !slices.Equal(pair, []string{source, want}) {
			t.Errorf("got %s %q, want 200 [%q %q]", resp.Status, pair, source, want)
		}
	})
}
