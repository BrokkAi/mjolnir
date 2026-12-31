//go:build !darwin

package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type childLoginFixture struct {
	profile      core.HarnessProfile
	result       core.CredentialSyncResult
	rejected     *sessionruntime.DeliveryRegistry
	catalog      *profilecatalog.ProfileCatalog
	conversation core.MaterializedSession
	exports      *parkingTestExports
	published    bool
}

func newChildLoginFixture(t *testing.T, current, failed string) *childLoginFixture {
	t.Helper()
	home := t.TempDir()
	login := func(token string) []byte {
		encoded, err := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": token, "expiresAt": 1}})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	failedToken, ok := core.ClaudeAccessTokenFingerprint(login(failed))
	if !ok {
		t.Fatal("missing failed fingerprint")
	}
	currentLogin := login(current)
	if err := os.WriteFile(filepath.Join(home, ".credentials.json"), currentLogin, 0600); err != nil {
		t.Fatal(err)
	}
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "helper", Kind: core.HarnessKindClaude}})
	profile := config.Profiles["helper"]
	profile.Home = home
	config.Profiles["helper"] = profile
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	catalog.SyncNow(t.Context(), &config)
	storeParentAndChild(t, "child-1")
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task")
	turn.Outcome = core.TurnOutcomeKindCompleted{StopReason: "error"}
	code := "Authentication required"
	turn.Diagnostic = &core.TurnDiagnostic{Message: "Authentication required", Code: &code, LoginFingerprint: &failedToken}
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	token, ok := core.ClaudeAccessTokenFingerprint(currentLogin)
	if !ok {
		t.Fatal("missing current fingerprint")
	}
	snapshot := core.LoginIdentity(core.HarnessKindClaude, currentLogin)
	result := core.CredentialSyncResult{ProfileID: "helper", Trigger: &core.CredentialSyncCause{SessionID: "child-1", Ordinal: 9, Reason: core.CredentialSyncReasonAuthenticationFailure, LoginFingerprint: &failedToken}, Outcomes: []core.CredentialSyncOutcome{{SessionID: "child-1", UnchangedLogin: snapshot, CurrentAccessToken: &token, Actions: []core.CredentialSyncAction{}, StepFailures: []core.StepFailure{}}}}
	return &childLoginFixture{profile: profile, result: result, rejected: &sessionruntime.DeliveryRegistry{}, catalog: catalog, conversation: conversation, exports: newParkingTestExports(core.SessionStateRunning, nil, false)}
}
func (f *childLoginFixture) conclude() {
	r := f.rejected.Lock()
	r.Accept("helper", f.result.Trigger)
	r.Observe(&f.result, &f.profile)
	f.rejected.Unlock()
}
func (f *childLoginFixture) failedToken() string { return *f.result.Trigger.LoginFingerprint }
func (f *childLoginFixture) renewedToken(t *testing.T) string {
	t.Helper()
	value, err := core.LoginFingerprintReadFile(f.profile.Kind, f.profile.AuthenticationMarker())
	if err != nil {
		t.Fatal(err)
	}
	token, ok := value.(core.LoginFingerprintAccessToken)
	if !ok {
		t.Fatalf("fingerprint = %#v", value)
	}
	return token.Value
}
func (f *childLoginFixture) target() core.CredentialSyncTarget {
	return core.CredentialSyncTarget{SessionID: "child-1", ProfileID: "helper", Harness: f.profile.Kind, ProfileHome: f.profile.Home, SkillSources: core.SkillSourcesForHome(f.profile.Home), SkillsScope: core.SkillsScopeLocalhost, Spec: core.NewCommandSpec("unused", nil)}
}
func (f *childLoginFixture) publish(intent, held *string) {
	f.published = true
	r := f.rejected.Lock()
	publication := core.NewWorkerPublication(held, intent, 9)
	r.ObserveWorker("helper", "child-1", &publication)
	f.rejected.Unlock()
}
func (f *childLoginFixture) backend(t *testing.T) *ApiBackend {
	t.Helper()
	if !f.published {
		failed := f.failedToken()
		f.publish(nil, &failed)
	}
	view := continuationTestView("child-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	view.Snapshot.Materialized = core.DeepClone(f.conversation)
	return f.backendView(view)
}
func (f *childLoginFixture) backendView(view client.ManagedSessionView) *ApiBackend {
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "child-1", view: view}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, f.exports)
	backend = backend.WithProfileCatalog(f.catalog)
	backend = backend.WithRejectedLogins(f.rejected)
	return &backend
}
func loginMailboxReport(t *testing.T) core.SubagentFinishedReport {
	t.Helper()
	events, err := store.PendingMailboxEvents(10)
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %#v, %v", events, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(events[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
	if !ok {
		t.Fatalf("event = %#v", event)
	}
	return *body.Report
}
func loginReconcile(t *testing.T, b *ApiBackend) childReport {
	t.Helper()
	result, err := b.reconcileChildReport(t.Context(), "parent-1", "child-1", 9)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func TestRenewedChildLoginWithoutAWorkerHoldIsReportedAsRetryable(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	f := newChildLoginFixture(t, "renewed", "revoked")
	f.conclude()
	backend := f.backend(t)
	renewed := f.renewedToken(t)
	target := f.target()
	r := f.rejected.Lock()
	r.StartDelivery(core.PassTargetUnpublished(&target), renewed, renewed)
	f.rejected.Unlock()
	if got := loginReconcile(t, backend); !isNotFinished(got) {
		t.Fatalf("result = %#v", got)
	}
	r = f.rejected.Lock()
	publication := core.NewWorkerPublication(&renewed, nil, 9)
	r.ObserveWorker("helper", "child-1", &publication)
	f.rejected.Unlock()
	if got := loginReconcile(t, backend); !isTold(got) {
		t.Fatalf("result = %#v", got)
	}
	report := loginMailboxReport(t)
	if report.State != "failed" || report.Failure != nil || report.Promptable == nil || !*report.Promptable || report.Output == nil || !strings.Contains(*report.Output, "helper") || !strings.Contains(*report.Output, "login was renewed") {
		t.Fatalf("report = %#v", report)
	}
}
func isNotFinished(r childReport) bool { _, ok := r.(childReportNotFinished); return ok }
func isTold(r childReport) bool        { _, ok := r.(childReportTold); return ok }

// Hard-won: #1581: a checkpoint barrier dropped the worker's retry publication and the parent was told the child failed seconds before the retry was submitted.
func TestALoginRenewedDuringACheckpointBarrierNeverReportsTheChild(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	f := newChildLoginFixture(t, "renewed", "revoked")
	f.conclude()
	backend := f.backend(t)
	failed, renewed := f.failedToken(), f.renewedToken(t)
	target := f.target()
	r := f.rejected.Lock()
	r.StartDelivery(core.PassTargetUnpublished(&target), renewed, renewed)
	f.rejected.Unlock()
	f.publish(&failed, &failed)
	notTold := func() {
		t.Helper()
		if result := loginReconcile(t, backend); !isNotFinished(result) {
			t.Fatalf("result = %#v", result)
		}
		events, err := store.PendingMailboxEvents(10)
		if err != nil || len(events) != 0 {
			t.Fatalf("events = %#v, %v", events, err)
		}
	}
	notTold()
	r = f.rejected.Lock()
	publication := core.NewWorkerPublication(&renewed, nil, 9)
	r.ObserveWorker("helper", "child-1", &publication)
	f.rejected.Unlock()
	f.publish(&failed, &renewed)
	notTold()
}

// Hard-won: #1581: a child whose worker owed a retry that could never be delivered was held as running forever.
func TestARetryOwedButNeverDeliveredIsReportedNotHeld(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	f := newChildLoginFixture(t, "renewed", "revoked")
	f.conclude()
	backend := f.backend(t)
	failed := f.failedToken()
	target := f.target()
	r := f.rejected.Lock()
	r.RecordDelivery(&target, f.renewedToken(t), f.renewedToken(t), core.LoginDeliveryStateConcluded{Reason: "relay connection is leased"}, nil)
	f.rejected.Unlock()
	f.publish(&failed, &failed)
	if result := loginReconcile(t, backend); !isTold(result) {
		t.Fatalf("result = %#v", result)
	}
	report := loginMailboxReport(t)
	if report.State != "failed" || report.Failure != nil || report.Promptable == nil || !*report.Promptable || report.Output == nil || !strings.Contains(*report.Output, "relay connection is leased") {
		t.Fatalf("report = %#v", report)
	}
}

// Hard-won: c30d42961: a connected worker without a held-login fingerprint was held as Deciding forever.
func TestAConnectedWorkerPublishingNoLoginIsReportedOnceReconciled(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	f := newChildLoginFixture(t, "renewed", "revoked")
	f.conclude()
	f.publish(nil, nil)
	if result := loginReconcile(t, f.backend(t)); !isTold(result) {
		t.Fatalf("result = %#v", result)
	}
	report := loginMailboxReport(t)
	if report.State != "failed" || report.Promptable == nil || !*report.Promptable {
		t.Fatalf("report = %#v", report)
	}
}

// Hard-won: c8d6236b7: a child moved to another profile after its failure was held as Deciding forever.
func TestAChildMovedToAnotherProfileIsReportedOnceReconciled(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	f := newChildLoginFixture(t, "renewed", "revoked")
	f.conclude()
	f.published = true
	r := f.rejected.Lock()
	other := "other-login"
	publication := core.NewWorkerPublication(&other, nil, 9)
	r.ObserveWorker("other", "child-1", &publication)
	f.rejected.Unlock()
	if result := loginReconcile(t, f.backend(t)); !isTold(result) {
		t.Fatalf("result = %#v", result)
	}
	report := loginMailboxReport(t)
	if report.State != "failed" || report.Promptable == nil || !*report.Promptable {
		t.Fatalf("report = %#v", report)
	}
}

// Hard-won: #1581: a worker that withdrew its retry still looked busy to the parent.
func TestAWithdrawnRetryIntentDoesNotHoldTheChild(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	f := newChildLoginFixture(t, "renewed", "revoked")
	f.conclude()
	backend := f.backend(t)
	renewed := f.renewedToken(t)
	target := f.target()
	r := f.rejected.Lock()
	r.RecordDelivery(&target, renewed, renewed, core.LoginDeliveryStateConcluded{Reason: "worker reports holding the current login"}, nil)
	f.rejected.Unlock()
	f.publish(nil, &renewed)
	if result := loginReconcile(t, backend); !isTold(result) {
		t.Fatalf("result = %#v", result)
	}
	report := loginMailboxReport(t)
	if report.Promptable == nil || !*report.Promptable || report.Failure != nil {
		t.Fatalf("report = %#v", report)
	}
}

func TestPendingChildLoginReconciliationBlocksReportingUntilCurrentLoginIsRefused(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	f := newChildLoginFixture(t, "same", "same")
	cause := f.result.Trigger
	syncHandle := core.CredentialSyncHandle{Targets: async.NewWatchCell([]core.CredentialSyncTarget{}), Triggers: async.NewUnbounded[core.SyncTrigger]()}
	tracker := CredentialSyncSignalTracker{}
	tracker.Observe(cause.SessionID, "helper", core.CredentialSyncSignal{Ordinal: cause.Ordinal, Reason: cause.Reason, LoginFingerprint: cause.LoginFingerprint})
	ScheduleDueCredentialSyncs(&tracker, &syncHandle, f.rejected, time.Now())
	queued, ok, _ := syncHandle.Triggers.TryRecv()
	if !ok || queued.Cause == nil || !reflect.DeepEqual(*queued.Cause, *cause) {
		t.Fatalf("queued = %#v", queued)
	}
	backend := f.backend(t)
	_, children, err := backend.notificationChildren(t.Context(), "parent-1", nil)
	if err != nil || len(children) == 0 || children[0].state != "running" {
		t.Fatalf("children = %#v, %v", children, err)
	}
	if result := loginReconcile(t, backend); !isNotFinished(result) {
		t.Fatalf("result = %#v", result)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	r := f.rejected.Lock()
	r.Observe(&f.result, &f.profile)
	f.rejected.Unlock()
	if result := loginReconcile(t, backend); !isTold(result) {
		t.Fatalf("result = %#v", result)
	}
	report := loginMailboxReport(t)
	var failure map[string]any
	if err := json.Unmarshal(report.Failure, &failure); err != nil {
		t.Fatal(err)
	}
	if failure["kind"] != "login_invalid" || report.Promptable != nil {
		t.Fatalf("report = %#v", report)
	}
}
func TestChildLoginFailureWithoutARegistryRecordIsPromptableAfterRestart(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	f := newChildLoginFixture(t, "same", "same")
	backend := f.backendView(client.ManagedSessionView{})
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	report := loginMailboxReport(t)
	if report.State != "failed" || report.Failure != nil || report.Promptable == nil || !*report.Promptable || report.Output == nil || !strings.Contains(*report.Output, "no result for this turn") {
		t.Fatalf("report = %#v", report)
	}
}

// Hard-won: #1581: text from a failed wake was treated as proof the current login was refused.
func TestFailedWakeRequiresTypedEvidenceForTheCurrentLogin(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	f := newChildLoginFixture(t, "current", "older")
	f.exports.setChildState(core.SessionStateParked)
	backend := f.backend(t)
	detail := "login_invalid: workspace routing discovery unauthorized (401)"
	current, err := core.LoginFingerprintReadFile(core.HarnessKindClaude, f.profile.AuthenticationMarker())
	if err != nil || current == nil {
		t.Fatalf("current = %#v, %v", current, err)
	}
	stale := core.LoginFingerprintAccessToken{Value: f.failedToken()}
	for _, spec := range []struct {
		login   core.LoginFingerprint
		refused bool
	}{{current, true}, {stale, false}, {nil, false}} {
		text := detail
		if spec.login != nil {
			evidence := core.WakeFailure{Kind: core.WakeFailureAuthentication, ProfileID: "helper", StagedLogin: spec.login}
			text, err = evidence.Encode(detail)
			if err != nil {
				t.Fatal(err)
			}
		}
		f.exports.mu.Lock()
		record := f.exports.records["child-1"]
		record.LastError = &text
		f.exports.records["child-1"] = record
		f.exports.mu.Unlock()
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
		_, children, err := backend.notificationChildren(t.Context(), "parent-1", nil)
		if err != nil || len(children) == 0 {
			t.Fatalf("children = %#v, %v", children, err)
		}
		child := children[0]
		entry := waitAgentEntry("child-1", child.state, child.output, child.finished, &child.progress, false)
		markPromptable(entry, child.state, &child.progress, child.record)
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err := json.Unmarshal(encoded, &value); err != nil {
			t.Fatal(err)
		}
		failure, _ := value["failure"].(map[string]any)
		kind := failure["kind"] == "login_invalid"
		promptable := value["promptable"] == true
		output, ok := value["output"].(string)
		if value["state"] != "failed" || kind != spec.refused || promptable == spec.refused || !ok || strings.Contains(output, "wake evidence") {
			t.Fatalf("entry = %v", value)
		}
	}
}

// A child that failed to wake before the daemon was the only refresher stored
// the whole-file hash of the Codex login it was refused. The profile still
// holds that login, so the refusal must stand; a different login is a renewal.
func TestAStoredWholeFileCodexRefusalStillReadsAsRefusedAfterTheUpgrade(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	home := t.TempDir()
	write := func(refreshed string) []byte {
		body, err := core.SerdeJSON(map[string]any{
			"auth_mode":    "chatgpt",
			"tokens":       map[string]any{"access_token": "access-" + refreshed, "refresh_token": "refresh-" + refreshed},
			"last_refresh": refreshed,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "auth.json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
		return body
	}
	refused := write("2026-12-01T00:00:00Z")
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "helper", Kind: core.HarnessKindCodex}})
	profile := config.Profiles["helper"]
	profile.Home = home
	config.Profiles["helper"] = profile
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	catalog.SyncNow(t.Context(), &config)
	storeParentAndChild(t, "child-1")
	exports := newParkingTestExports(core.SessionStateParked, nil, false)
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "child-1", view: client.ManagedSessionView{}}), func(string) (core.SessionState, bool) { return core.SessionStateParked, true }, exports)
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.WithRejectedLogins(&sessionruntime.DeliveryRegistry{})

	// What a release before #1874 stored: the hash of the whole file.
	snapshot := core.CredentialSnapshotOf(core.HarnessKindCodex, refused)
	stored := core.LoginFingerprintFile{Value: snapshot.Fingerprint}
	if stored.Value == core.LoginCopyFingerprint(core.HarnessKindCodex, refused) {
		t.Fatal("the copy fingerprint must differ from the whole-file hash")
	}
	refusedAfterWake := func() bool {
		text, err := (&core.WakeFailure{Kind: core.WakeFailureAuthentication, ProfileID: "helper", StagedLogin: stored}).Encode("login_invalid: 401")
		if err != nil {
			t.Fatal(err)
		}
		exports.mu.Lock()
		record := exports.records["child-1"]
		record.LastError = &text
		exports.records["child-1"] = record
		exports.mu.Unlock()
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
		_, children, err := backend.notificationChildren(t.Context(), "parent-1", nil)
		if err != nil || len(children) == 0 {
			t.Fatalf("children = %#v, %v", children, err)
		}
		child := children[0]
		entry := waitAgentEntry("child-1", child.state, child.output, child.finished, &child.progress, false)
		markPromptable(entry, child.state, &child.progress, child.record)
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err := json.Unmarshal(encoded, &value); err != nil {
			t.Fatal(err)
		}
		failure, _ := value["failure"].(map[string]any)
		return failure["kind"] == "login_invalid"
	}
	if !refusedAfterWake() {
		t.Fatal("the login the provider refused was read as renewed")
	}
	stored.Value = core.LoginCopyFingerprint(core.HarnessKindCodex, refused)
	if !refusedAfterWake() {
		t.Fatal("stripped login read as renewed")
	}
	write("2026-12-02T00:00:00Z")
	if refusedAfterWake() {
		t.Fatal("a different login was read as the refused one")
	}
}
