// Port of mj-daemon/src/daemon/tests.rs, lines 712-1124 (dmn-t, D1): the
// operator-away action, client presence, the quota refresh requests and the
// published quota, and the session guards that read the lifecycle registry.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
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
	refresh := func() error {
		_, err := api.HTTP.RefreshQuota(ctx, "")
		return err
	}
	probe := func() error {
		return api.HTTP.ProbeQuotaProfiles(ctx, nil, false, "")
	}
	// No quota poller is attached, so nothing can probe: the dashboard is
	// answered as the web viewer is (#3040).
	checkStoppedService(t, refresh, "le service de quota du démon ne fonctionne pas")
	checkStoppedService(t, probe, "le service de quota du démon ne fonctionne pas")

	woken := async.NewUnbounded[quotaRefreshIntent]()
	state.attachQuotaRefresh(woken)
	for range 3 {
		if _, err := api.HTTP.RefreshQuota(ctx, ""); err != nil {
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
	// A poller that has stopped taking intents is the same stopped service.
	woken.Close()
	checkStoppedService(t, refresh, "le service de quota du démon ne fonctionne pas")
	checkStoppedService(t, probe, "le service de quota du démon ne fonctionne pas")
	api.Stop(t)
}

// The web viewer's Refresh of a profile's quota asks through the same
// admission as the dashboard's (#3001): the poller attached to the daemon
// gets the intent, and a quota service that cannot take it in is reported
// to the page instead of answered as accepted.
func TestARefreshQuotaActionGoesThroughTheDaemonsQuotaAdmission(t *testing.T) {
	isolateTestStore(t)
	ctx := t.Context()
	config := core.DefaultConfig()
	config.Profiles["p"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: core.NewStateState()})
	api := startTestHTTPAPI(t, state)
	defer api.Stop(t)
	refresh := func() error {
		return api.HTTP.PostJSONNoContent(ctx, "/api/v1/actions", server.ControllerActionRefreshQuota{ProfileID: "p"})
	}

	woken := async.NewUnbounded[quotaRefreshIntent]()
	state.attachQuotaRefresh(woken)
	if err := refresh(); err != nil {
		t.Fatalf("refresh quota action: %v", err)
	}
	if intent, ok, _ := woken.TryRecv(); !ok {
		t.Error("the refresh action did not reach the poller the daemon admits quota requests to")
	} else if _, force := intent.(quotaRefreshIntentForce); !force {
		t.Errorf("intent = %#v, want Force", intent)
	}

	woken.Close()
	checkStoppedService(t, refresh, "le service de quota du démon ne fonctionne pas")
}

// The web capacity card sends a target ID from a row's target_ids, not the
// row's host ID (`local`, `ssh:<host>`, `aws:<target>`). Every target a row
// lists wakes the poller, a switched-off one included, because the row still
// shows it; a target no row lists has no capacity to refresh (#3041).
func TestRefreshCapacityTakesATargetIDFromARow(t *testing.T) {
	isolateTestStore(t)
	builder := core.SshConnection{Host: "builder"}
	config := capacityConfig(map[string]core.TargetTemplate{
		"podman":        core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image"}},
		"remote-podman": sshPodman(builder),
		"remote-bare":   core.TargetTemplateSshBare{SSH: builder},
		"windows":       core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win", Os: core.SshHostOsWindows}},
	})
	config.DisabledTargets = map[string]struct{}{"remote-bare": {}}
	fixture := newCapacityConfigFixture(t, config, map[string]uint64{
		core.LocalCapacityHostID:          4,
		core.SSHCapacityHostID("builder"): 8,
	})
	api := startTestHTTPAPI(t, fixture.state)
	defer api.Stop(t)
	refresh := func(targetID string) error {
		return api.HTTP.PostJSONNoContent(t.Context(), "/api/v1/actions", server.ControllerActionRefreshCapacity{TargetID: targetID})
	}
	for _, targetID := range []string{"podman", "remote-podman", "remote-bare"} {
		fixture.refresh.BorrowAndUpdate()
		if err := refresh(targetID); err != nil {
			t.Errorf("refresh capacity for %s: %v", targetID, err)
			continue
		}
		if changed, err := fixture.refresh.HasChanged(); err != nil || !changed {
			t.Errorf("refresh capacity for %s did not wake the capacity poller (changed %v, %v)", targetID, changed, err)
		}
	}
	for _, targetID := range []string{"windows", "missing", core.LocalCapacityHostID} {
		fixture.refresh.BorrowAndUpdate()
		err := refresh(targetID)
		var failure *client.HttpApiError
		if !errors.As(err, &failure) || failure.Status != http.StatusUnprocessableEntity {
			t.Errorf("refresh capacity for %s = %v, want HTTP 422", targetID, err)
		}
		if changed, _ := fixture.refresh.HasChanged(); changed {
			t.Errorf("refused refresh for %s woke the capacity poller", targetID)
		}
	}
}

// The capacity sibling: a known target whose poller has dropped its refresh
// receiver is answered with the stopped service, not lifecycle advice (#3022),
// on the web viewer and on the dashboard alike (#3040).
func TestRefreshCapacityWithAStoppedService(t *testing.T) {
	isolateTestStore(t)
	config := capacityConfig(map[string]core.TargetTemplate{"podman": core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image"}}})
	fixture := newCapacityConfigFixture(t, config, map[string]uint64{core.LocalCapacityHostID: 4})
	fixture.refresh.Close()
	state := fixture.state
	api := startTestHTTPAPI(t, state)
	defer api.Stop(t)
	checkStoppedService(t, func() error {
		return api.HTTP.PostJSONNoContent(t.Context(), "/api/v1/actions", server.ControllerActionRefreshCapacity{TargetID: "podman"})
	}, "le service de capacité du démon ne fonctionne pas")
	// The dashboard's Refresh is answered with the same sentence (#3040).
	dashboard := startTestDashboardHTTPAPI(t, state)
	defer dashboard.Stop(t)
	checkStoppedService(t, func() error { return dashboard.HTTP.RefreshCapacity(t.Context()) },
		"le service de capacité du démon ne fonctionne pas")
	// So is its read of host capacity when no capacity service was started.
	unstarted := startTestDashboardHTTPAPI(t, testRuntimeState(t))
	defer unstarted.Stop(t)
	checkStoppedService(t, func() error {
		_, err := unstarted.HTTP.HostCapacity(t.Context())
		return err
	}, "le service de capacité du démon ne fonctionne pas")
	checkStoppedService(t, func() error { return unstarted.HTTP.RefreshCapacity(t.Context()) },
		"le service de capacité du démon ne fonctionne pas")
}

// checkStoppedService asserts a refresh answers a French page with 503 and
// the translated sentence for the stopped service.
func checkStoppedService(t *testing.T, refresh func() error, want string) {
	t.Helper()
	language := l10n.Active()
	t.Cleanup(func() { l10n.Configure(string(language)) })
	l10n.Configure("fr")
	err := refresh()
	var failure *client.HttpApiError
	if !errors.As(err, &failure) || failure.Status != http.StatusServiceUnavailable || failure.Message != want {
		t.Fatalf("refresh in French = %v, want HTTP 503 with %q", err, want)
	}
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
	err := api.HTTP.ProbeQuotaProfiles(ctx, []string{"missing"}, false, "")
	if err == nil {
		t.Fatal("an unconfigured profile is refused")
	}
	if !strings.Contains(errorChainText(err), "no profile named") {
		t.Fatalf("unexpected refusal: %v", err)
	}

	woken := async.NewUnbounded[quotaRefreshIntent]()
	state.attachQuotaRefresh(woken)
	if err := api.HTTP.ProbeQuotaProfiles(ctx, []string{"dsh"}, true, ""); err != nil {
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
	if !slices.Equal(probe.profileIDs, []string{"dsh"}) {
		t.Fatalf("probe profiles = %q, want dsh", probe.profileIDs)
	}
	api.Stop(t)
}

// takenIntents is the intents the poller has been sent, in order.
func takenIntents(woken *async.Unbounded[quotaRefreshIntent]) []quotaRefreshIntent {
	var taken []quotaRefreshIntent
	for {
		intent, ok, _ := woken.TryRecv()
		if !ok {
			return taken
		}
		taken = append(taken, intent)
	}
}

// A client that cannot tell whether its request arrived sends it again under
// the same ID, and the daemon takes it in once: while the first is still
// queued and after the poller has run it. Another ID, and a request with
// none, are requests of their own. A daemon that never saw the ID, such as
// the replacement of one that did, takes it in. A refusal is not taken in, so
// the client can repeat it.
//
// The answer is a receipt: the daemon's identity as the runtime feed names
// it and the cycles it had finished at the first admission, which a repeat
// repeats even after a cycle has finished since. A request without an ID has
// none.
func TestAQuotaRefreshRequestIsTakenInOncePerID(t *testing.T) {
	isolateTestStore(t)
	ctx := t.Context()
	state := testRuntimeState(t)
	seedActivity := func(state *RuntimeState, daemon string) {
		t.Helper()
		activity, err := store.LoadActivityState()
		if err != nil {
			t.Fatal(err)
		}
		if err := state.initActivity(daemon, activity); err != nil {
			t.Fatal(err)
		}
	}
	seedActivity(state, "daemon-a")
	api := startTestDashboardHTTPAPI(t, state)
	// IDs as the dashboard makes them: the daemon must accept their shape.
	ids := make([]string, 3)
	for i := range ids {
		id, err := core.NewCommandID("quota")
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	if _, err := api.HTTP.RefreshQuota(ctx, ids[0]); err == nil {
		t.Fatal("no quota poller is attached, so the request is refused")
	}
	woken := async.NewUnbounded[quotaRefreshIntent]()
	state.attachQuotaRefresh(woken)
	publishQuotasForTest(state, wiretypes.QuotaSnapshot{Cycles: 4})
	ask := func(id string, want int) *client.QuotaRefreshReceipt {
		t.Helper()
		receipt, err := api.HTTP.RefreshQuota(ctx, id)
		if err != nil {
			t.Fatalf("refresh quota under %q: %v", id, err)
		}
		if got := len(takenIntents(woken)); got != want {
			t.Fatalf("refresh quota under %q: the poller took %d intents, want %d", id, got, want)
		}
		return receipt
	}
	requireReceipt := func(got *client.QuotaRefreshReceipt, incarnation string, cycles uint64) {
		t.Helper()
		if got == nil || *got != (client.QuotaRefreshReceipt{Incarnation: incarnation, Cycles: cycles}) {
			t.Fatalf("receipt = %+v, want %s at %d cycles", got, incarnation, cycles)
		}
	}
	// The identity the receipt carries is the one the runtime feed publishes
	// its quota under.
	feed := state.feed.Lock()
	feedIncarnation := feed.incarnation
	state.feed.Unlock()
	if feedIncarnation != "daemon-a" {
		t.Fatalf("the runtime feed is %q, want the identity the daemon was seeded with", feedIncarnation)
	}

	// The refusal above was not taken in.
	requireReceipt(ask(ids[0], 1), "daemon-a", 4)
	// A cycle ends. The repeat is ignored and still says where the request
	// stood when it was taken in.
	publishQuotasForTest(state, wiretypes.QuotaSnapshot{Cycles: 5})
	requireReceipt(ask(ids[0], 0), "daemon-a", 4)
	requireReceipt(ask(ids[1], 1), "daemon-a", 5)
	// Another client's request came in between: each repeat is still
	// ignored and keeps its own receipt.
	requireReceipt(ask(ids[0], 0), "daemon-a", 4)
	requireReceipt(ask(ids[1], 0), "daemon-a", 5)
	if receipt := ask("", 1); receipt != nil {
		t.Fatalf("a request without an ID got the receipt %+v", receipt)
	}
	ask("", 1)

	// The repeat arrives while the first is still queued.
	for range 2 {
		requireReceipt(func() *client.QuotaRefreshReceipt {
			receipt, err := api.HTTP.RefreshQuota(ctx, ids[2])
			if err != nil {
				t.Fatal(err)
			}
			return receipt
		}(), "daemon-a", 5)
	}
	if got := len(takenIntents(woken)); got != 1 {
		t.Fatalf("a repeat of a queued request left %d intents, want 1", got)
	}

	// A request without a query is an older client's: none is a repeat.
	for range 2 {
		if _, err := client.HttpPostEmpty[json.RawMessage](ctx, api.HTTP, "/api/v1/terminal/quota/refresh"); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(takenIntents(woken)); got != 2 {
		t.Fatalf("two requests without an ID left %d intents, want 2", got)
	}
	api.Stop(t)

	replacementState := testRuntimeState(t)
	seedActivity(replacementState, "daemon-b")
	replacement := startTestDashboardHTTPAPI(t, replacementState)
	replacementWoken := async.NewUnbounded[quotaRefreshIntent]()
	replacementState.attachQuotaRefresh(replacementWoken)
	receipt, err := replacement.HTTP.RefreshQuota(ctx, ids[2])
	if err != nil {
		t.Fatal(err)
	}
	requireReceipt(receipt, "daemon-b", 0)
	if got := len(takenIntents(replacementWoken)); got != 1 {
		t.Fatalf("a daemon that never saw the ID took %d intents, want 1", got)
	}
	replacement.Stop(t)
}

// A probe is taken in once per profile and ID: a repeat of a request leaves
// out the profiles it already probed and asks only the rest.
func TestAProbeQuotaRequestIsTakenInOncePerProfileAndID(t *testing.T) {
	isolateTestStore(t)
	ctx := t.Context()
	state := testRuntimeState(t)
	api := startTestDashboardHTTPAPI(t, state)
	config := core.DefaultConfig()
	for _, id := range []string{"a", "b", "c"} {
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindDsh, "/home/agent/."+id)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(config)
		return struct{}{}
	})
	if err := api.HTTP.ProbeQuotaProfiles(ctx, []string{"a"}, true, "probe-1"); err == nil {
		t.Fatal("no quota poller is attached, so the request is refused")
	}
	woken := async.NewUnbounded[quotaRefreshIntent]()
	state.attachQuotaRefresh(woken)
	ask := func(id string, profiles []string, want ...[]string) {
		t.Helper()
		if err := api.HTTP.ProbeQuotaProfiles(ctx, profiles, true, id); err != nil {
			t.Fatalf("probe %v under %q: %v", profiles, id, err)
		}
		var got [][]string
		for _, intent := range takenIntents(woken) {
			probe, ok := intent.(quotaRefreshIntentProbeProfiles)
			if !ok || !probe.forced {
				t.Fatalf("the poller took %#v, want a forced probe", intent)
			}
			got = append(got, probe.profileIDs)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("probe %v under %q: the poller took %v, want %v", profiles, id, got, want)
		}
	}
	ask("probe-1", []string{"a", "b"}, []string{"a", "b"})
	ask("probe-1", []string{"a", "b"})
	// A repeat that reaches a daemon the first reached only in part.
	ask("probe-1", []string{"b", "c"}, []string{"c"})
	ask("probe-2", []string{"a"}, []string{"a"})
	// Another client's probe of the profile came in between: the repeat is
	// still ignored.
	ask("probe-1", []string{"a"})
	ask("probe-2", []string{"a"})
	ask("", []string{"a"}, []string{"a"})
	ask("", []string{"a"}, []string{"a"})

	replacementState := testRuntimeState(t)
	withOwner(replacementState, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(config)
		return struct{}{}
	})
	replacement := startTestDashboardHTTPAPI(t, replacementState)
	replacementWoken := async.NewUnbounded[quotaRefreshIntent]()
	replacementState.attachQuotaRefresh(replacementWoken)
	if err := replacement.HTTP.ProbeQuotaProfiles(ctx, []string{"a", "b"}, true, "probe-1"); err != nil {
		t.Fatal(err)
	}
	if got := len(takenIntents(replacementWoken)); got != 1 {
		t.Fatalf("a daemon that never saw the ID took %d intents, want 1", got)
	}
	replacement.Stop(t)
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
