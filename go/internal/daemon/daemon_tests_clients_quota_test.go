// Port of mj-daemon/src/daemon/tests.rs, lines 712-1124 (dmn-t, D1): the
// operator-away action, client presence, the quota refresh requests and the
// published quota, and the session guards that read the lifecycle registry.

package daemon

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: live AFK test: AFK off reported success without persisting.
func TestOperatorAwayOffActionPersistsAndNotifiesOnlyUnblockedSessions(t *testing.T) {
	const child = "MJ_OPERATOR_AWAY_ACTION_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	ctx := t.Context()
	installIsolatedWriter(t)
	for _, id := range []string{"blocked", "unblocked"} {
		session := runtimeTestSession(id, "default", core.SessionStateRunning)
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	}
	state := testRuntimeState(t)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	api := startTestDashboardHTTPAPI(t, state)
	if err := api.HTTP.SetOperatorAway(ctx, true); err != nil {
		t.Fatal(err)
	}
	var replica wiretypes.RuntimeReplica
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	if !replica.Projection.Metadata.OperatorPresence.Away {
		t.Fatal("the replica does not show the operator away")
	}
	// Worker-target projections deliberately omit global preferences. Prime
	// their cache just as ordinary worker polling does before AFK-off.
	_ = state.workerControllerProjection()
	request, err := core.ElicitationRequestFromACPParams("permission-1", json.RawMessage(
		`{"mode":"form","sessionId":"afk-test","message":"Claude Code requests permission:\ntouch afk-created.txt",`+
			`"requestedSchema":{"type":"object","properties":{"answer":{"type":"string"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"blocked", "unblocked"} {
		current, err := store.LoadMaterializedSession(id)
		if err != nil {
			t.Fatal(err)
		}
		if current == nil {
			t.Fatalf("session %s has no materialized projection", id)
		}
		observations := []core.RelayObservation{
			core.RelayObservationElicitationRequested{Request: request},
			core.RelayObservationElicitationResolved{
				ElicitationID:      request.ID,
				Action:             core.OperatorAwayAction,
				Reply:              nil,
				Answers:            nil,
				PermissionDecision: nil,
			},
		}
		if id == "blocked" {
			observations = append(observations, core.RelayObservationElicitationRequested{Request: request})
		}
		generation, err := store.ReadProjectionGeneration(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyProjectionPage(id, generation, func(page *store.ProjectionPage) (struct{}, error) {
			for _, observation := range observations {
				event := core.RelayEvent{
					Format:         core.RelayEventFormatV1,
					Ordinal:        current.AppliedEventOrdinal + 1,
					PreviousDigest: current.AppliedEventDigest,
					Digest:         "",
					RecordedAtMs:   100,
					CommandID:      nil,
					Observation:    observation,
				}
				digest, err := core.RelayEventDigest(&event)
				if err != nil {
					return struct{}{}, err
				}
				event.Digest = digest
				projected, err := transcript.ProjectRelayEvent(current, &event)
				if err != nil {
					return struct{}{}, err
				}
				mutation := projected.Mutation
				if _, err := page.Apply(event.Ordinal, event.PreviousDigest, event.Digest, &mutation); err != nil {
					return struct{}{}, err
				}
				if err := transcript.ApplyCommittedProjectionEvent(current, &event, mutation); err != nil {
					return struct{}{}, err
				}
			}
			return struct{}{}, nil
		}); err != nil {
			t.Fatalf("apply the projection page of %s: %v", id, err)
		}
	}
	if err := api.HTTP.SetOperatorAway(ctx, false); err != nil {
		t.Fatal(err)
	}
	reloaded, err := store.LoadStateFrom(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.OperatorPresence.Away {
		t.Fatal("AFK off was not persisted")
	}
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	if replica.Projection.Metadata.OperatorPresence != reloaded.OperatorPresence {
		t.Fatalf("replica presence = %+v, stored presence = %+v",
			replica.Projection.Metadata.OperatorPresence, reloaded.OperatorPresence)
	}
	entries, err := store.PendingMailboxEvents(100)
	if err != nil {
		t.Fatal(err)
	}
	type returned struct {
		target string
		wake   bool
	}
	var back []returned
	for _, entry := range entries {
		var event core.MailboxEvent
		if err := json.Unmarshal([]byte(entry.EventJSON), &event); err != nil {
			t.Fatalf("decode a mailbox event: %v", err)
		}
		if _, isBack := event.Body.(core.MailboxEventBodyOperatorBack); isBack {
			back = append(back, returned{entry.TargetSessionID, event.Wake})
		}
	}
	if want := []returned{{"unblocked", true}}; !reflect.DeepEqual(back, want) {
		t.Fatalf("operator-back mailbox events = %+v, want %+v", back, want)
	}
	api.Stop(t)
}

func TestClientPresenceIsGlobalAndDetachAndPruneRemoveIt(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx := t.Context()
	state := testRuntimeState(t)
	metadata := testMetadata(netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0))
	cancellation := newCancellationToken(context.Background())

	api := startTestDashboardHTTPAPI(t, state)
	if err := api.HTTP.Attach(ctx, "client-a"); err != nil {
		t.Fatal(err)
	}
	attachments := state.attachments()
	(*attachments)["dead-client"] = attachment{renewed: time.Now().Add(-attachmentLease)}
	state.attachmentsField.Unlock()

	reply, err := handleAction(ctx, client.DaemonActionStatus{}, &metadata, state, cancellation)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	status, ok := reply.(client.DaemonReplyStatus)
	if !ok {
		t.Fatalf("status action returned a different reply: %#v", reply)
	}
	if status.Status.AttachedClients != 1 {
		t.Fatalf("attached clients = %d, want 1", status.Status.AttachedClients)
	}

	if err := api.HTTP.Detach(ctx, "client-a"); err != nil {
		t.Fatal(err)
	}
	attachments = state.attachments()
	remaining := len(*attachments)
	state.attachmentsField.Unlock()
	if remaining != 0 {
		t.Fatalf("%d attachments remain after the detach and the prune", remaining)
	}
	api.Stop(t)
}

func TestAQuotaRefreshRequestWakesTheDaemonsPollerAndFailsWithoutOne(t *testing.T) {
	isolateTestStore(t)
	ctx := t.Context()
	state := testRuntimeState(t)
	api := startTestDashboardHTTPAPI(t, state)
	if err := api.HTTP.RefreshQuota(ctx); err == nil {
		t.Fatal("no quota poller is attached, so nothing can probe")
	}

	woken := async.NewUnbounded[quotaRefreshIntent]()
	state.attachQuotaRefresh(woken)
	for range 3 {
		if err := api.HTTP.RefreshQuota(ctx); err != nil {
			t.Fatalf("refresh quota: %v", err)
		}
	}
	for range 3 {
		intent, ok, _ := woken.TryRecv()
		if !ok {
			t.Fatal("the poller does not receive every intent")
		}
		if _, force := intent.(quotaRefreshIntentForce); !force {
			t.Fatalf("intent = %#v, want Force", intent)
		}
	}
	if intent, ok, _ := woken.TryRecv(); ok {
		t.Fatalf("an extra intent arrived: %#v", intent)
	}
	api.Stop(t)
}

func TestAProbeQuotaRequestTargetsNamedProfilesEvenDisabledOnes(t *testing.T) {
	isolateTestStore(t)
	ctx := t.Context()
	state := testRuntimeState(t)
	api := startTestDashboardHTTPAPI(t, state)
	config := core.DefaultConfig()
	disabled := core.NewHarnessProfile(core.HarnessKindDsh, "/home/agent/.dsh")
	disabled.Enabled = false
	config.Profiles["dsh"] = disabled
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(config)
		return struct{}{}
	})
	err := api.HTTP.ProbeQuotaProfiles(ctx, []string{"missing"}, false)
	if err == nil {
		t.Fatal("an unconfigured profile is refused")
	}
	if !strings.Contains(errorChainText(err), "no profile named") {
		t.Fatalf("unexpected refusal: %v", err)
	}

	woken := async.NewUnbounded[quotaRefreshIntent]()
	state.attachQuotaRefresh(woken)
	if err := api.HTTP.ProbeQuotaProfiles(ctx, []string{"dsh"}, true); err != nil {
		t.Fatalf("probe the disabled profile: %v", err)
	}
	intent, ok, _ := woken.TryRecv()
	if !ok {
		t.Fatal("the poller does not receive the probe")
	}
	probe, isProbe := intent.(quotaRefreshIntentProbeProfiles)
	if !isProbe {
		t.Fatalf("the poller receives %#v, want the probe", intent)
	}
	if !probe.forced {
		t.Fatal("the force flag does not reach the poller")
	}
	if len(probe.requests) != 1 {
		t.Fatalf("probe requests = %+v, want one", probe.requests)
	}
	if probe.requests[0].ProfileID != "dsh" {
		t.Fatalf("probe profile = %q, want dsh", probe.requests[0].ProfileID)
	}
	api.Stop(t)
}

// publishQuotasForTest is Rust's `RuntimeState::publish_quotas` (`#[cfg(test)]`):
// publish a snapshot that carries no report stamps.
func publishQuotasForTest(state *RuntimeState, snapshot wiretypes.QuotaSnapshot) {
	state.publishQuotasWithStamps(snapshot, map[string]struct {
		V0 string
		V1 uint64
	}{})
}

func TestPublishedQuotaReachesAnAttachedClientThroughTheRuntimeFeed(t *testing.T) {
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}

	state := testRuntimeState(t)
	var replica wiretypes.RuntimeReplica
	feedApply(t, &replica, feedMustChanges(t, state, nil, false))
	if got := replica.Projection.Metadata.Quotas.Get(); !quotaSnapshotsEqual(got, &wiretypes.QuotaSnapshot{}) {
		t.Fatalf("a daemon that published nothing shows quotas %+v", got)
	}

	snapshot := wiretypes.QuotaSnapshot{
		Probing: map[string]struct{}{"claude": {}},
		Cycles:  4,
	}
	publishQuotasForTest(state, snapshot)
	frame := feedMustChanges(t, state, feedCursor(&replica), true)
	feedApply(t, &replica, frame)
	if got := replica.Projection.Metadata.Quotas.Get(); !quotaSnapshotsEqual(got, &snapshot) {
		t.Fatalf("the replica shows quotas %+v, want %+v", got, &snapshot)
	}

	// Publishing what is already published wakes nobody.
	revisions := func() uint64 {
		receiver := state.revisions.subscribe()
		defer receiver.Close()
		return receiver.Borrow()
	}
	before := revisions()
	publishQuotasForTest(state, snapshot)
	if after := revisions(); after != before {
		t.Fatalf("republishing the same quotas moved the revision from %d to %d", before, after)
	}

	// Forecasts only surface when their (cache_identity, refreshed_at) matches
	// the published reading; a fresh probe or relink immediately clears stale forecasts.
	now := int64(1_000_000)
	window := func(remaining uint8) wiretypes.QuotaWindow {
		duration := int64(7 * 86_400)
		resets := now + 24*3600
		return wiretypes.QuotaWindow{
			Label:                "Week",
			RemainingPercent:     &remaining,
			DurationSeconds:      &duration,
			ResetsAtEpochSeconds: &resets,
		}
	}
	report := func(ts uint64, remaining uint8) wiretypes.ProfileQuota {
		return wiretypes.ProfileQuota{
			ProfileID:               "codex",
			Harness:                 core.HarnessKindCodex,
			Windows:                 []wiretypes.QuotaWindow{window(remaining)},
			RefreshedAtEpochSeconds: ts,
		}
	}
	old := report(uint64(now), 20)
	history := []wiretypes.ProfileQuota{report(uint64(now-24*3600), 44), old}
	if err := state.quotaTelemetry.RefreshProjectionsWithLoader(
		[]accounts.QuotaProjectionInput{{ProfileID: "codex", Identity: "acct-1", Report: old}},
		now,
		func(string, string, uint64) ([]wiretypes.ProfileQuota, error) { return history, nil },
	); err != nil {
		t.Fatal(err)
	}
	state.publishQuotasWithStamps(
		wiretypes.QuotaSnapshot{Reports: map[string]wiretypes.ProfileQuota{"codex": old}, Cycles: 5},
		map[string]struct {
			V0 string
			V1 uint64
		}{"codex": {"acct-1", uint64(now)}},
	)
	if got := len(state.publishedQuotaProjections()); got != 1 {
		t.Fatalf("published quota projections = %d, want 1", got)
	}
	// Fresh probe balance with newer timestamp drops the old reading's forecast.
	fresh := report(uint64(now+600), 100)
	state.publishQuotasWithStamps(
		wiretypes.QuotaSnapshot{Reports: map[string]wiretypes.ProfileQuota{"codex": fresh}, Cycles: 6},
		map[string]struct {
			V0 string
			V1 uint64
		}{"codex": {"acct-1", uint64(now + 600)}},
	)
	if got := state.publishedQuotaProjections(); len(got) != 0 {
		t.Fatalf("a fresh probe left the stale forecast published: %+v", got)
	}
}

// inertLifecycle is an `ActiveLifecycle` of `kind` that is running and owns
// nothing: the literal the guard tests insert into the registry.
func inertLifecycle(kind lifecycleKind, startedAtEpochSeconds uint64, resumeWorkspaceID *string) *activeLifecycle {
	_, result := async.NewWatch[*lifecycleResult](nil)
	_, acceptance := async.NewWatch(&async.Result[struct{}]{})
	return &activeLifecycle{
		origin:                core.LifecycleOriginPerson,
		acceptance:            acceptance,
		moveOperationID:       nil,
		restartIntent:         nil,
		upgradeWork:           async.NewMutex[*core.UpgradeWork](nil),
		phase:                 lifecyclePhaseExecuting{},
		operationID:           "resume-operation",
		control:               NewLifecycleControl(),
		kind:                  kind,
		startedAtEpochSeconds: startedAtEpochSeconds,
		activeStages: map[core.ProvisionStage]struct {
			V0 int
			V1 uint64
		}{},
		progress:          newLifecycleProgress(),
		resumeWorkspaceID: resumeWorkspaceID,
		resumeDestination: nil,
		notice:            nil,
		requestKey:        nil,
		moveGuard:         nil,
		result:            result,
	}
}

func TestWorkspaceDeletionGuardIgnoresGlobalClientPresence(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	attachments := state.attachments()
	(*attachments)["client-a"] = attachment{renewed: time.Now()}
	state.attachmentsField.Unlock()
	if state.workspaceHasActiveResume("workspace-a") {
		t.Fatal("a client's presence alone holds the workspace")
	}

	workspace := "workspace-a"
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle["session-a"] = inertLifecycle(lifecycleKindResume, 1, &workspace)
		return struct{}{}
	})
	if !state.workspaceHasActiveResume("workspace-a") {
		t.Fatal("a running resume of the workspace does not hold it")
	}
}

// Hard-won: e23e4b1e: an unrelated session lifecycle blocked checkpoint export.
func TestCheckpointLifecycleGuardIsPerSession(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	started := epochSeconds()
	if started >= 45 {
		started -= 45
	} else {
		started = 0
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.lifecycle["session-b"] = inertLifecycle(lifecycleKindResume, started, nil)
		return struct{}{}
	})
	// An unrelated session's operation must not block another session's
	// checkpoint; only the session's own operation does (#1010).
	if busy, isBusy := state.sessionLifecycleBusy("session-a"); isBusy {
		t.Fatalf("session-a is not running an operation: %s", busy.Error())
	}
	busy, isBusy := state.sessionLifecycleBusy("session-b")
	if !isBusy {
		t.Fatal("session-b is running its own operation")
	}
	// A refusal has to say which operation is in the way and for how long, so
	// a person can wait for it or cancel it instead of retrying blind (#1010).
	if busy.Operation != "resume" {
		t.Fatalf("busy operation = %q, want resume", busy.Operation)
	}
	if busy.AgeSeconds < 45 || busy.AgeSeconds >= 60 {
		t.Fatalf("the age is the operation's, not the clock's: %s", busy.Error())
	}
	rename := ensureNoActiveLifecycle(state)
	if rename == nil {
		t.Fatal("a rename was allowed while session-b is busy")
	}
	message := errorChainText(rename)
	if !strings.Contains(message, "cannot rename configuration while session session-b is busy with a resume") {
		t.Fatalf("the rename refusal names the operation: %s", message)
	}
}
