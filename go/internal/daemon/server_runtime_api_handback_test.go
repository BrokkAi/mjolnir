package daemon

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func handbackBackend() (*ApiBackend, *parkingTestExports) {
	backend, script := legacyInterruptBackend(true)
	view := continuationTestView("child-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	accepted := uint64(10)
	view.Snapshot.Materialized.ActiveTurn = &core.MaterializedTurn{CommandID: "newer-turn", AcceptedOrdinal: &accepted, TurnStartPosition: 11, StartedAtMs: 10}
	backend.sessions = client.NewSessionControl(parkingScriptedControl{session: &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "child-1", view: view}, script: script, ordinal: 3}})
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	backend.exports = exports
	return backend, exports
}
func TestDelayedHandbackUsesWorkerOriginInsteadOfCurrentTurn(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, exports := handbackBackend()
	origin := "original-turn"
	request := core.SubagentToolRequest{OriginatingCommandID: &origin, RequestID: "delayed-report", CreatedAtMs: 1, Action: core.SubagentToolActionHandback{Message: "original report"}}
	exports.reviewUnknown.Store(true)
	if _, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil); err == nil {
		t.Fatal("unknown review accepted handback")
	}
	prepared, result, err := store.LoadDelegation("child-1", "delayed-report")
	if err != nil || prepared == nil || result != nil {
		t.Fatalf("delegation = %#v, %#v, %v", prepared, result, err)
	}
	exports.reviewUnknown.Store(false)
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError {
		t.Fatalf("response = %#v, %v", response, err)
	}
	report, err := store.LoadSubagentReport("child-1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Handback == nil || report.Handback.CommandID != "original-turn" {
		t.Fatalf("report = %#v", report)
	}
}
func TestHarnessHandbackUsesWorkerTurnIdentity(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, _ := handbackBackend()
	origin := "harness-turn-7"
	request := core.SubagentToolRequest{OriginatingCommandID: &origin, RequestID: "delayed-report", CreatedAtMs: 1, Action: core.SubagentToolActionHandback{Message: "original report"}}
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError {
		t.Fatalf("response = %#v, %v", response, err)
	}
	report, err := store.LoadSubagentReport("child-1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Handback == nil || report.Handback.CommandID != "harness-turn-7" {
		t.Fatalf("report = %#v", report)
	}
	session := core.MaterializedSessionEmpty("child-1")
	session.AppliedEventOrdinal = 9
	session.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	outcome := finishedTurnOutcome("harness-turn-7")
	outcome.AcceptedOrdinal = nil
	start := uint64(7)
	outcome.TurnStartPosition = &start
	outcome.CompletedOrdinal = 9
	session.LastTurnOutcome = &outcome
	if err := store.SaveMaterializedSession(&session); err != nil {
		t.Fatal(err)
	}
	snapshots, err := store.LoadChildProgressSnapshots([]string{"child-1"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := snapshots["child-1"]
	progress := childProgressFromSnapshot(&snapshot, &core.Liveness{Known: true})
	if _, ok := progress.Report.(core.ReportStateDelivered); !ok {
		t.Fatalf("report state = %#v", progress.Report)
	}
	if progress.FinishedSpan == nil || progress.FinishedSpan.V0 != 7 || progress.FinishedSpan.V1 != 9 {
		t.Fatalf("span = %#v", progress.FinishedSpan)
	}
}

func TestHandbackUsesOnePreSubmitSync(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	view := continuationTestView("child-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "child-1", view: view}, script: script, ordinal: 1}
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	turn := "turn-one-sync"
	request := core.SubagentToolRequest{OriginatingCommandID: &turn, RequestID: "one-sync", CreatedAtMs: 1, Action: core.SubagentToolActionHandback{Message: "done"}}
	result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || result.result.IsError {
		t.Fatalf("handback: %#v, %v", result, err)
	}
	if got := script.preSubmitSyncs.Load(); got != 1 {
		t.Fatalf("pre-submit syncs = %d, want 1", got)
	}
	if got := script.syncCalls.Load(); got != 2 {
		t.Fatalf("total syncs = %d, want 2 including read-back", got)
	}
}

func TestHandbackReconcilesLocalWinnerAfterSubmit(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	view := continuationTestView("child-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "child-1", view: view}, script: script, ordinal: 1}
	winner := core.SubagentHandback{CommandID: "racing-turn", Message: "local winner", RecordedAtMs: 1}
	script.onHandbackSubmit = func() {
		op := session.view.Snapshot.Operational.Mut()
		op.RecordedHandbacks = append(op.RecordedHandbacks, winner)
	}
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	turn := winner.CommandID
	request := core.SubagentToolRequest{OriginatingCommandID: &turn, RequestID: "racing-request", CreatedAtMs: 2, Action: core.SubagentToolActionHandback{Message: "daemon report"}}
	result, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || result.result.IsError || !strings.Contains(result.result.Message, `"delivered": false`) {
		t.Fatalf("handback: %#v, %v", result, err)
	}
	stored, err := store.LoadSubagentTurnHandback("child-1", turn)
	if err != nil || stored == nil || *stored != winner {
		t.Fatalf("worker winner: %#v, %v", stored, err)
	}
	if got := script.preSubmitSyncs.Load(); got != 1 {
		t.Fatalf("pre-submit syncs = %d, want 1", got)
	}
}

func TestWorkerHandbackJournalIsAuthoritative(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	view := continuationTestView("child-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "child-1", view: view}, script: script, ordinal: 1}
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	a := core.SubagentHandback{CommandID: "turn-1", Message: "A", RecordedAtMs: 123}
	for i := 0; i < 2; i++ {
		delivered, err := backend.recordHandbackWithWorker(t.Context(), "child-1", "request-a", false, false, &a)
		if err != nil || !delivered {
			t.Fatalf("retry %d: %v, %v", i, delivered, err)
		}
	}
	b := core.SubagentHandback{CommandID: "turn-1", Message: "B", RecordedAtMs: 124}
	if delivered, err := backend.recordHandbackWithWorker(t.Context(), "child-1", "request-b", false, false, &b); err != nil || delivered {
		t.Fatalf("duplicate: %v, %v", delivered, err)
	}
	op := view.Snapshot.Operational.Mut()
	if len(op.RecordedHandbacks) != 1 || op.RecordedHandbacks[0] != a {
		t.Fatalf("journal: %#v", op.RecordedHandbacks)
	}
	report, err := store.LoadSubagentReport("child-1")
	if err != nil || report.Handback == nil || *report.Handback != a {
		t.Fatalf("store: %#v, %v", report, err)
	}
	// A report already in the worker journal wins over a later daemon request.
	local := core.SubagentHandback{CommandID: "turn-2", Message: "local", RecordedAtMs: 125}
	op.RecordedHandbacks = append(op.RecordedHandbacks, local)
	other := core.SubagentHandback{CommandID: "turn-2", Message: "daemon", RecordedAtMs: 126}
	if delivered, err := backend.recordHandbackWithWorker(t.Context(), "child-1", "request-other", false, false, &other); err != nil || delivered {
		t.Fatalf("local winner: %v, %v", delivered, err)
	}
	report, err = store.LoadSubagentReport("child-1")
	if err != nil || report.Handback == nil || *report.Handback != local {
		t.Fatalf("store local: %#v, %v", report, err)
	}
	next := core.SubagentHandback{CommandID: "turn-3", Message: "next", RecordedAtMs: 127}
	if delivered, err := backend.recordHandbackWithWorker(t.Context(), "child-1", "request-next", false, false, &next); err != nil || !delivered {
		t.Fatalf("next turn: %v, %v", delivered, err)
	}
	// An older daemon accepted a report into SQLite alone, and the child is
	// still on that turn after the upgrade: the worker adopts that report.
	upgraded := core.SubagentHandback{CommandID: "turn-4", Message: "accepted before upgrade", RecordedAtMs: 128}
	if recorded, err := store.RecordSubagentHandback("child-1", &upgraded); err != nil || !recorded {
		t.Fatalf("seed store: %v, %v", recorded, err)
	}
	later := core.SubagentHandback{CommandID: "turn-4", Message: "after upgrade", RecordedAtMs: 129}
	if delivered, err := backend.recordHandbackWithWorker(t.Context(), "child-1", "request-later", false, false, &later); err != nil || delivered {
		t.Fatalf("upgraded turn: %v, %v", delivered, err)
	}
	journal := session.view.Snapshot.Operational.Get().RecordedHandbacks
	kept := journal[len(journal)-1]
	if !kept.Answers("turn-4") || kept.Message != upgraded.Message {
		t.Fatalf("journal after upgrade: %#v", journal)
	}
	// A replay of the old request keeps its accepted result even though the
	// old daemon recorded at a different time from request creation.
	replaySeed := core.SubagentHandback{CommandID: "turn-replay", Message: "same report", RecordedAtMs: 200}
	if recorded, err := store.RecordSubagentHandback("child-1", &replaySeed); err != nil || !recorded {
		t.Fatalf("seed replay: %v, %v", recorded, err)
	}
	replayTurn := "turn-replay"
	replay := core.SubagentToolRequest{OriginatingCommandID: &replayTurn, RequestID: "request-replay", CreatedAtMs: 190, Action: core.SubagentToolActionHandback{Message: "same report"}}
	if _, err := store.PrepareDelegation("child-1", store.PreparedDelegation{Request: replay, TurnTarget: &replayTurn}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DelegationDelivering("child-1", replay.RequestID); err != nil {
		t.Fatal(err)
	}
	replayed, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", replay, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || replayed.result.IsError || !strings.Contains(replayed.result.Message, `"delivered": true`) {
		t.Fatalf("replayed report: %#v, %v", replayed, err)
	}
	journal = session.view.Snapshot.Operational.Get().RecordedHandbacks
	if got := journal[len(journal)-1]; got != replaySeed {
		t.Fatalf("replay did not adopt stored report: %#v", got)
	}

	// If a local report reached the worker after an older daemon's write,
	// the worker's report replaces both SQLite representations.
	old := core.SubagentHandback{CommandID: "turn-conflict", Message: "old daemon", RecordedAtMs: 210}
	if recorded, err := store.RecordSubagentHandback("child-1", &old); err != nil || !recorded {
		t.Fatalf("seed conflict: %v, %v", recorded, err)
	}
	winnerAfterUpgrade := core.SubagentHandback{CommandID: "turn-conflict", Message: "worker winner", RecordedAtMs: 211}
	operationalAfterUpgrade := session.view.Snapshot.Operational.Mut()
	operationalAfterUpgrade.RecordedHandbacks = append(operationalAfterUpgrade.RecordedHandbacks, winnerAfterUpgrade)
	settled, delivered, _, err := backend.handbackFromJournal(t.Context(), "child-1", true, &old)
	if err != nil || !settled || delivered {
		t.Fatalf("conflict: settled=%v delivered=%v err=%v", settled, delivered, err)
	}
	stored, err := store.LoadSubagentTurnHandback("child-1", old.CommandID)
	if err != nil || stored == nil || *stored != winnerAfterUpgrade {
		t.Fatalf("turn mirror: %#v, %v", stored, err)
	}
	report, err = store.LoadSubagentReport("child-1")
	if err != nil || report.Handback == nil || *report.Handback != winnerAfterUpgrade {
		t.Fatalf("latest mirror: %#v, %v", report, err)
	}
	// A submit whose acknowledgement was lost leaves the request unanswered,
	// so its retry reads the outcome from the worker instead of a stored error.
	origin := "turn-5"
	request := core.SubagentToolRequest{OriginatingCommandID: &origin, RequestID: "unsettled", CreatedAtMs: 130, Action: core.SubagentToolActionHandback{Message: "unsettled"}}
	script.mu.Lock()
	script.failures = []bool{true}
	script.mu.Unlock()
	if _, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil); err == nil {
		t.Fatal("an unconfirmed submit was answered")
	}
	if prepared, result, err := store.LoadDelegation("child-1", "unsettled"); err != nil || prepared == nil || result != nil {
		t.Fatalf("delegation = %#v, %#v, %v", prepared, result, err)
	}
	// The worker disconnecting before the retry does not make the earlier
	// submit's outcome known: the request still stays unanswered.
	session.view.Connected = false
	if _, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil); err == nil {
		t.Fatal("a disconnected retry of a submitted report was answered")
	}
	if _, result, err := store.LoadDelegation("child-1", "unsettled"); err != nil || result != nil {
		t.Fatalf("delegation after disconnect = %#v, %v", result, err)
	}
	session.view.Connected = true
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError || !strings.Contains(response.result.Message, `"delivered": true`) {
		t.Fatalf("retried: %#v, %v", response, err)
	}
	// A report the journal already keeps settles the request without a
	// submit, so a retry never resubmits its command ID with another report.
	winner := core.SubagentHandback{CommandID: "turn-6", Message: "local winner", RecordedAtMs: 131}
	operational := session.view.Snapshot.Operational.Mut()
	operational.RecordedHandbacks = append(operational.RecordedHandbacks, winner)
	script.mu.Lock()
	script.failures = []bool{true}
	script.mu.Unlock()
	lateOrigin := "turn-6"
	late := core.SubagentToolRequest{OriginatingCommandID: &lateOrigin, RequestID: "late", CreatedAtMs: 132, Action: core.SubagentToolActionHandback{Message: "late"}}
	response, err = backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", late, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError || !strings.Contains(response.result.Message, "already delivered") {
		t.Fatalf("late: %#v, %v", response, err)
	}
	script.mu.Lock()
	unused := len(script.failures)
	script.failures = nil
	script.mu.Unlock()
	if unused != 1 {
		t.Fatal("a report the journal already kept was submitted again")
	}
	if stored, err := store.LoadSubagentTurnHandback("child-1", "turn-6"); err != nil || stored == nil || stored.Message != winner.Message {
		t.Fatalf("mirror: %#v, %v", stored, err)
	}
	// An earlier execution submitted this report and lost the
	// acknowledgement; a review opened before the retry. The journal's
	// outcome still answers the request instead of today's review gate.
	resumedTurn := "turn-7"
	resumed := core.SubagentToolRequest{OriginatingCommandID: &resumedTurn, RequestID: "resumed", CreatedAtMs: 133, Action: core.SubagentToolActionHandback{Message: "accepted earlier"}}
	if _, err := store.PrepareDelegation("child-1", store.PreparedDelegation{Request: resumed, TurnTarget: &resumedTurn}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DelegationDelivering("child-1", "resumed"); err != nil {
		t.Fatal(err)
	}
	operational = session.view.Snapshot.Operational.Mut()
	operational.RecordedHandbacks = append(operational.RecordedHandbacks, core.SubagentHandback{CommandID: resumedTurn, Message: "accepted earlier", RecordedAtMs: 133})
	exports.reviewUnknown.Store(true)
	reviewCalls := exports.reviewCalls.Load()
	response, err = backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", resumed, core.PeerEvidenceFromMailbox(false), nil)
	if exports.reviewCalls.Load() != reviewCalls {
		t.Fatal("settled handback consulted the recovering review host")
	}
	newTurn := "turn-review-recovery"
	newRequest := core.SubagentToolRequest{OriginatingCommandID: &newTurn, RequestID: "new-review-recovery", CreatedAtMs: 134, Action: core.SubagentToolActionHandback{Message: "new report"}}
	if _, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", newRequest, core.PeerEvidenceFromMailbox(false), nil); err == nil || exports.reviewCalls.Load() != reviewCalls+1 {
		t.Fatalf("new handback must wait for review recovery: %v", err)
	}
	exports.reviewUnknown.Store(false)
	if err != nil || response.result.IsError || !strings.Contains(response.result.Message, `"delivered": true`) {
		t.Fatalf("resumed: %#v, %v", response, err)
	}
	if stored, err := store.LoadSubagentTurnHandback("child-1", resumedTurn); err != nil || stored == nil || stored.Message != "accepted earlier" {
		t.Fatalf("resumed mirror: %#v, %v", stored, err)
	}
	// A worker that explicitly refuses the command did not accept it, so
	// the child gets the worker's reason instead of a silent retry.
	script.mu.Lock()
	script.refusal = errors.Join(client.Refused{}, errors.New("relay queue is full"))
	script.mu.Unlock()
	refusedTurn := "turn-8"
	refusedRequest := core.SubagentToolRequest{OriginatingCommandID: &refusedTurn, RequestID: "refused", CreatedAtMs: 134, Action: core.SubagentToolActionHandback{Message: "refused"}}
	response, err = backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", refusedRequest, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || !response.result.IsError || !strings.Contains(response.result.Message, "relay queue is full") {
		t.Fatalf("refused: %#v, %v", response, err)
	}
	for _, kept := range session.view.Snapshot.Operational.Get().RecordedHandbacks {
		if kept.Answers(refusedTurn) {
			t.Fatalf("refused report kept: %#v", kept)
		}
	}
}

func TestHandbackDisconnectedAndLegacyWorker(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	view := continuationTestView("child-1", false)
	view.Connected = false
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "child-1", view: view}, script: script, ordinal: 1}
	backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, false))
	report := core.SubagentHandback{CommandID: "turn", Message: "legacy", RecordedAtMs: 1}
	origin := report.CommandID
	request := core.SubagentToolRequest{OriginatingCommandID: &origin, RequestID: "unsettled", CreatedAtMs: report.RecordedAtMs, Action: core.SubagentToolActionHandback{Message: report.Message}}
	// Nothing reached the worker, so the child gets a visible failure to retry.
	refused, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || !refused.result.IsError || !strings.Contains(refused.result.Message, "not connected") {
		t.Fatalf("disconnected: %#v, %v", refused, err)
	}
	stored, err := store.LoadSubagentReport("child-1")
	if err != nil || stored.Handback != nil {
		t.Fatalf("premature store: %#v, %v", stored, err)
	}
	// An outage of the daemon's store says nothing about the worker.
	session.view.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindStoreFailed, Message: "disk I/O error"}
	request.RequestID = "during-outage"
	refused, err = backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	const outage = "Mjolnir cannot use its database: disk I/O error, so the report was not recorded; call handback again in a moment"
	if err != nil || !refused.result.IsError || !strings.Contains(refused.result.Message, outage) {
		t.Fatalf("store outage: %#v, %v", refused, err)
	}
	session.view.Error = nil
	session.view.Connected = true
	request.RequestID = "retried"
	response, err := backend.executeSubagentToolDurableWithPeer(t.Context(), "child-1", request, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || response.result.IsError || !strings.Contains(response.result.Message, `"delivered": true`) {
		t.Fatalf("legacy: %#v, %v", response, err)
	}
	stored, err = store.LoadSubagentReport("child-1")
	if err != nil || stored.Handback == nil || *stored.Handback != report {
		t.Fatalf("legacy store: %#v, %v", stored, err)
	}
	if len(view.Snapshot.Operational.Get().RecordedHandbacks) != 0 {
		t.Fatal("legacy journal changed")
	}
}

func TestHandbackSameRequestRetryKeepsTimestamp(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend, _ := handbackBackend()
	origin := "turn"
	request := core.SubagentToolRequest{RequestID: "retry", OriginatingCommandID: &origin, CreatedAtMs: 123, Action: core.SubagentToolActionHandback{Message: "report"}}
	closed := childReviewClosed
	for i := 0; i < 2; i++ {
		result := backend.executeSubagentToolPrepared(t.Context(), "child-1", request, nil, &closed, core.PeerEvidenceFromMailbox(false), nil)
		if result.IsError || !strings.Contains(result.Message, `"delivered": true`) {
			t.Fatalf("attempt %d: %#v", i, result)
		}
	}
	report, err := store.LoadSubagentReport("child-1")
	if err != nil || report.Handback == nil || report.Handback.RecordedAtMs != 123 {
		t.Fatalf("stored: %#v, %v", report, err)
	}
}
