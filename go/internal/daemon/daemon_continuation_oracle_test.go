package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type continuationOraclePlanOptions struct {
	id              string
	childKind       *core.SubagentKind
	resetAfterHours int64
	protocol        uint32
	running         bool
	noDestination   bool
	priorFailedMove bool
}

func continuationOraclePlan(t *testing.T, options continuationOraclePlanOptions) plan {
	t.Helper()
	state, view := continuationOracleView(t, options)
	planned, err := prepare(t.Context(), state, options.id, &view, false)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	return planned
}

func continuationOracleView(t *testing.T, options continuationOraclePlanOptions) (*RuntimeState, client.ManagedSessionView) {
	t.Helper()
	config := core.DefaultConfig()
	root := core.CurrentDataLayout().Root()
	profileIDs := []string{"source"}
	if !options.noDestination {
		profileIDs = append(profileIDs, "destination")
	}
	for _, id := range profileIDs {
		home := filepath.Join(root, options.id+"-"+id)
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindClaude, home)
	}
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	checkout := filepath.Join(root, options.id+"-checkout")
	if err := os.MkdirAll(checkout, 0o700); err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(options.id+"-parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parent.ID)}
	parent.ProjectDirectory = &checkout
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession(options.id, core.DefaultWorkspaceID, core.SessionStateParked)
	if options.running {
		session.State = core.SessionStateRunning
	}
	session.HarnessKind = core.HarnessKindClaude
	session.LastProfile = "source"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, session.ID)}
	session.ProjectDirectory = &checkout
	if options.childKind == nil {
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	} else {
		relation := runtimeTestSubagent(session.ID, parent.ID)
		relation.Kind = *options.childKind
		relation.ProfileID = session.LastProfile
		if err := store.RegisterSubagentWithStartup(&session, &relation, nil, nil, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	if options.priorFailedMove {
		stopReason := "quota"
		completedCommand := "request"
		destination := "destination"
		moveError := "destination preparation failed"
		operation := core.MoveOperation{
			OperationID:             "move-" + options.id,
			QuotaStopReason:         &stopReason,
			QuotaCompletedCommandID: &completedCommand,
			Selection: core.MoveSelection{
				SessionID: session.ID,
				ProfileID: &destination,
			},
			SourceProfileID:          session.LastProfile,
			SourceTargetTemplateID:   session.TargetTemplateID,
			SourceTarget:             session.Target,
			SourceAdditionalMounts:   session.AdditionalMounts,
			SourceResourceAllocation: session.ResourceAllocation,
			ConfigurationFingerprint: "fingerprint",
			Queue:                    core.ResumeQueueDispositionStart,
			Phase:                    core.MovePhaseFailed,
			CreatedAt:                session.CreatedAt,
			UpdatedAt:                session.UpdatedAt,
			Error:                    &moveError,
		}
		if err := store.SaveMoveOperation(&operation); err != nil {
			t.Fatal(err)
		}
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	loadedState, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: loadedState})
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	catalog.SyncNow(t.Context(), &config)
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("the profile catalog was already installed")
	}
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)

	view := continuationTestView(options.id, true)
	continuationQuotaAssessed(&view)
	operational := view.Snapshot.Operational.Mut()
	protocol := options.protocol
	if protocol == 0 {
		protocol = core.RelayProtocolVersion
	}
	operational.RelayProtocolVersion = &protocol
	native := "native-" + options.id
	operational.NativeSessionID = &native
	operational.Config = map[string]string{"mode": "agent"}
	var option acpschema.SessionConfigOption
	if err := json.Unmarshal([]byte(`{
		"id": "model", "name": "Model", "type": "select",
		"currentValue": "destination-model",
		"options": [{"value": "destination-model", "name": "Destination"}]
	}`), &option); err != nil {
		t.Fatal(err)
	}
	operational.ConfigOptions = []acpschema.SessionConfigOption{option}
	now := core.EpochMillis()
	turn := view.Snapshot.Materialized.LastTurnOutcome
	turn.CompletedAtMs = now
	code := "usageLimitExceeded"
	resetAt := strconv.FormatInt(now/1000+options.resetAfterHours*3600, 10)
	turn.Diagnostic = &core.TurnDiagnostic{Message: "usage limit reached", Code: &code, ResetAt: &resetAt}
	return state, view
}

func TestChildrenMoveOnShortQuotaStopButTopLevelWaits(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	for _, kind := range []core.SubagentKind{core.SubagentKindWorker, core.SubagentKindOracle} {
		kind := kind
		planned := continuationOraclePlan(t, continuationOraclePlanOptions{
			id: "short-" + string(kind), childKind: &kind, resetAfterHours: 4,
		})
		move, ok := planned.(planMove)
		if !ok {
			t.Fatalf("%s plan = %#v, want Move", kind, planned)
		}
		if !strings.Contains(move.reason, "the quota for profile source resets at") ||
			strings.Contains(move.reason, "more than five hours away") {
			t.Fatalf("%s reason = %q", kind, move.reason)
		}
		move.reservation.Release()
	}
	planned := continuationOraclePlan(t, continuationOraclePlanOptions{id: "short-top-level", resetAfterHours: 4})
	wait, ok := planned.(planWait)
	if !ok || wait.value.RetryAtMs == nil {
		t.Fatalf("top-level plan = %#v, want timed Wait", planned)
	}
	kind := core.SubagentKindOracle
	planned = continuationOraclePlan(t, continuationOraclePlanOptions{
		id: "long-oracle", childKind: &kind, resetAfterHours: 6,
	})
	move, ok := planned.(planMove)
	if !ok || !strings.Contains(move.reason, ", more than five hours away") {
		t.Fatalf("long-reset plan = %#v", planned)
	}
	move.reservation.Release()
}

// A quota notice the daemon writes reaches the conversation line in pieces,
// so a French reader reads it in French.
func TestQuotaNoticeReachesFrenchReader(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	kind := core.SubagentKindOracle
	wait := continuationOraclePlan(t, continuationOraclePlanOptions{id: "translated", childKind: &kind, resetAfterHours: 4, noDestination: true}).(planWait)
	raw, err := json.Marshal(wait.value)
	if err != nil {
		t.Fatal(err)
	}
	var recovery core.QuotaRecovery
	if err := json.Unmarshal(raw, &recovery); err != nil {
		t.Fatal(err)
	}
	snapshot := core.NewRelaySnapshot("local")
	m := core.DispatchMachineBorrowed(&snapshot)
	submit := core.DispatchEventSubmit{CommandID: "quota-schedule-1", Command: core.RelayCommandSetQuotaRecovery{Recovery: &recovery}}
	reply := core.DispatchStep(&m, submit)[0].(core.DispatchEffectReply)
	inspected, ok := reply.Result.(core.SubmitResultInspect)
	if !ok {
		t.Fatalf("submit = %#v", reply)
	}
	snapshot.Dispatches[submit.CommandID] = core.RelayDispatchRecord{Command: inspected.Command, State: core.RelayDispatchStateQueued}
	snapshot.HandledCommands[submit.CommandID] = core.HandledRelayCommand{AcceptedOrdinal: 1}
	effects := core.DispatchStep(&m, core.DispatchEventFinishLocal{CommandID: submit.CommandID})
	notice := effects[0].(core.DispatchEffectLocalFinish).Notice
	if got := notice.Words.WordedAs(notice.Message, l10n.For("fr")); !strings.HasPrefix(got, "Le profil source") || !strings.Contains(got, "l'oracle") {
		t.Fatalf("French notice = %q", got)
	}
}

func TestOracleFallbackPlanningAlwaysUsesOracleAdvice(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	oracle := core.SubagentKindOracle
	worker := core.SubagentKindWorker
	for _, test := range []struct {
		name    string
		options continuationOraclePlanOptions
		advice  string
	}{
		{"no destination", continuationOraclePlanOptions{id: "fallback-none", childKind: &oracle, resetAfterHours: 4, noDestination: true}, childQuotaFallbackAdvice(&oracle).English()},
		{"old protocol", continuationOraclePlanOptions{id: "fallback-protocol", childKind: &oracle, resetAfterHours: 4, protocol: 24}, childQuotaFallbackAdvice(&oracle).English()},
		{"prior failed Move", continuationOraclePlanOptions{id: "fallback-prior", childKind: &oracle, resetAfterHours: 4, priorFailedMove: true}, childQuotaFallbackAdvice(&oracle).English()},
		{"worker wording", continuationOraclePlanOptions{id: "fallback-worker", childKind: &worker, resetAfterHours: 4, noDestination: true}, childQuotaFallbackAdvice(&worker).English()},
	} {
		t.Run(test.name, func(t *testing.T) {
			planned := continuationOraclePlan(t, test.options)
			wait, ok := planned.(planWait)
			if !ok {
				t.Fatalf("plan = %#v, want Wait", planned)
			}
			if !strings.HasSuffix(wait.value.Notice, test.advice) || strings.Count(wait.value.Notice, test.advice) != 1 {
				t.Fatalf("notice = %q, want one suffix %q", wait.value.Notice, test.advice)
			}
			if test.name == "old protocol" {
				// The older worker's refusal crosses the wire in pieces too.
				raw, err := json.Marshal(wait.value)
				if err != nil {
					t.Fatal(err)
				}
				var stored core.QuotaRecovery
				if err := json.Unmarshal(raw, &stored); err != nil {
					t.Fatal(err)
				}
				if french := stored.In(l10n.For("fr")).Notice; !strings.Contains(french, "déplacement automatique pour quota ignoré pour fallback-protocol") || !strings.Contains(french, "l'oracle") {
					t.Fatalf("French notice = %q", french)
				}
			}
			if *test.options.childKind == core.SubagentKindOracle &&
				(strings.Contains(wait.value.Notice, "send_message") || strings.Contains(wait.value.Notice, "spawn_worker")) {
				t.Fatalf("oracle notice names worker recovery: %q", wait.value.Notice)
			}
		})
	}
}

// Hard-won: #2148: disabling quota recovery left a deferred child quota stop unsettled.
func TestContinuationQuotaRecoveryOffSettlesOracleOnlyWithoutMove(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	kind := core.SubagentKindOracle
	state, blocked := continuationOracleView(t, continuationOraclePlanOptions{
		id: "one", childKind: &kind, resetAfterHours: 4, noDestination: true,
	})
	if got := continuationClaim(state, "one"); got != claimAllowed {
		t.Fatalf("initial claim = %v, want allowed", got)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		current := owner.controller()
		config := current.Config
		config.Jev.Enabled = false
		owner.installController(controller.Controller{Config: config, State: current.State})
		return struct{}{}
	})
	if got := continuationClaim(state, "one"); got != claimAnswerOnly {
		t.Fatalf("disabled claim = %v, want answer-only", got)
	}
	move, err := sessionruntime.ReserveMoveMutation("one")
	if err != nil {
		t.Fatal(err)
	}
	if got := continuationClaim(state, "one"); got != claimMove {
		t.Fatalf("Move claim = %v, want Move", got)
	}

	remote := continuationRemote(t)
	env := continuationEnvironment(remote)
	env.claim = func(id string) claim { return continuationClaim(state, id) }
	env.profile = func(string) (string, bool) { return "source", true }
	env.quota = func(ctx context.Context, id string, view client.ManagedSessionView, answerOnly bool) (plan, error) {
		return prepare(ctx, state, id, &view, answerOnly)
	}
	cancellation, cancel := context.WithCancel(t.Context())
	updates, task := spawnIn(env, *remote.Updates, cancellation)
	if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
		t.Fatal(err)
	}
	continuationReceive(t, &updates)
	if request, ok := continuationRequest(t, remote, 250*time.Millisecond); ok {
		t.Fatalf("Move-owned session was settled: %#v", request)
	}

	move.Close()
	if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
		t.Fatal(err)
	}
	continuationReceive(t, &updates)
	request, ok := continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("no fallback after the Move released the session")
	}
	submit := continuationSubmit(t, request, "recovery-off fallback")
	command, ok := submit.Command.(core.RelayCommandSetQuotaRecovery)
	if !ok || command.Recovery == nil {
		t.Fatalf("command = %#v", submit.Command)
	}
	recovery := command.Recovery
	if recovery.ResetAtMs != nil || recovery.RetryAtMs != nil {
		t.Fatalf("recovery has a retry: %#v", recovery)
	}
	if !strings.HasPrefix(recovery.Notice, "Profile source is out of quota until ") ||
		!strings.Contains(recovery.Notice, " Automatic quota recovery is off.") ||
		!strings.HasSuffix(recovery.Notice, childQuotaFallbackAdvice(&kind).English()) {
		t.Fatalf("notice = %q", recovery.Notice)
	}
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 4})
	request, ok = continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("no fallback sync")
	}
	sync, ok := request.(sessionruntime.RemoteSessionRequestSync)
	if !ok {
		t.Fatalf("sync = %T", request)
	}
	sync.Reply.Send(nil)
	continuationFinish(t, remote, cancel, task)
}

func TestContinuationQuotaRecoveryReenabledReassessesAnswerOnly(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	kind := core.SubagentKindOracle
	state, blocked := continuationOracleView(t, continuationOraclePlanOptions{
		id: "one", childKind: &kind, resetAfterHours: 4, noDestination: true,
	})
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		current := owner.controller()
		config := current.Config
		config.Jev.Enabled = false
		owner.installController(controller.Controller{Config: config, State: current.State})
		return struct{}{}
	})
	remote := continuationRemote(t)
	env := continuationEnvironment(remote)
	env.claim = func(id string) claim { return continuationClaim(state, id) }
	env.profile = func(string) (string, bool) { return "source", true }
	preparations := make(chan bool, 2)
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	env.quota = func(ctx context.Context, id string, view client.ManagedSessionView, answerOnly bool) (plan, error) {
		preparations <- answerOnly
		if calls.Add(1) == 1 {
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return prepare(ctx, state, id, &view, answerOnly)
	}
	cancellation, cancel := context.WithCancel(t.Context())
	updates, task := spawnIn(env, *remote.Updates, cancellation)
	if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
		t.Fatal(err)
	}
	select {
	case answerOnly := <-preparations:
		if !answerOnly {
			t.Fatal("first preparation was not answer-only")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no answer-only preparation")
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		current := owner.controller()
		config := current.Config
		config.Jev.Enabled = true
		owner.installController(controller.Controller{Config: config, State: current.State})
		return struct{}{}
	})
	close(releaseFirst)
	select {
	case answerOnly := <-preparations:
		if answerOnly {
			t.Fatal("re-enabled recovery was not reassessed with a full claim")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no reassessment after recovery was re-enabled")
	}
	request, ok := continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("no fallback after reassessment")
	}
	submit := continuationSubmit(t, request, "reassessed fallback")
	command, ok := submit.Command.(core.RelayCommandSetQuotaRecovery)
	if !ok || command.Recovery == nil || strings.Contains(command.Recovery.Notice, " Automatic quota recovery is off.") {
		t.Fatalf("command = %#v", submit.Command)
	}
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end isolated re-enable probe"}})
	continuationReceive(t, &updates)
	continuationFinish(t, remote, cancel, task)
}

func TestContinuationQuotaRecoveryOffMoveAdmissionRefusalRecordsFallback(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	kind := core.SubagentKindOracle
	const sessionID = "parked-oracle"
	state, blocked := continuationOracleView(t, continuationOraclePlanOptions{id: sessionID, childKind: &kind, resetAfterHours: 4})
	planned, err := prepare(t.Context(), state, sessionID, &blocked, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := planned.(planMove); !ok {
		t.Fatalf("plan = %T, want Move", planned)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		current := owner.controller()
		config := current.Config
		config.Jev.Enabled = false
		owner.installController(controller.Controller{Config: config, State: current.State})
		return struct{}{}
	})

	remote := continuationRemoteFor(t, sessionID)
	env := continuationEnvironment(remote)
	env.live = func() liveSessions { return continuationLiveSessions(sessionID) }
	env.claim = func(id string) claim { return continuationClaim(state, id) }
	env.profile = func(string) (string, bool) { return "source", true }
	env.startQuotaMove = func(_ context.Context, _ core.MoveSessionRequest, _ string, _ core.QuotaMoveContinuation, work *core.UpgradeWork) (core.MoveOutcome, error) {
		work.Release()
		return core.MoveOutcome{}, errAutomaticQuotaRecoveryDisabled
	}
	if err := remote.Publisher.Publish(t.Context(), sessionID, core.DeepClone(blocked)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.control.WaitForSession(t.Context(), sessionID, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	gate := core.NewGate()
	work, err := gate.EnterUnlessDraining("quota assessment")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := quotaSchedule(t.Context(), &env, sessionID, blocked, planned, gate, work)
		done <- err
	}()
	request, ok := continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("no recovery-off fallback")
	}
	submit := continuationSubmit(t, request, "recovery-off fallback")
	command, ok := submit.Command.(core.RelayCommandSetQuotaRecovery)
	if !ok || command.Recovery == nil {
		t.Fatalf("command = %#v", submit.Command)
	}
	recovery := command.Recovery
	if recovery.RetryAtMs != nil || !strings.Contains(recovery.Notice, " Automatic quota recovery is off.") ||
		!strings.HasSuffix(recovery.Notice, childQuotaFallbackAdvice(&kind).English()) {
		t.Fatalf("recovery = %#v", recovery)
	}
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 4})
	request, ok = continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("no fallback sync")
	}
	sync, ok := request.(sessionruntime.RemoteSessionRequestSync)
	if !ok {
		t.Fatalf("sync = %T", request)
	}
	sync.Reply.Send(nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestFailedOracleMoveRecordsOracleFallbackAdviceOnce(t *testing.T) {
	remote := continuationRemote(t)
	env := continuationEnvironment(remote)
	env.startQuotaMove = func(_ context.Context, request core.MoveSessionRequest, _ string, _ core.QuotaMoveContinuation, work *core.UpgradeWork) (core.MoveOutcome, error) {
		work.Release()
		failure := "reload was refused"
		return core.MoveOutcome{SessionID: "one", OperationID: request.Preparation.OperationID, Outcome: "failed", Error: &failure, ProfileID: "peer", TargetTemplateID: "local"}, nil
	}
	blocked := continuationTestView("one", true)
	continuationQuotaAssessed(&blocked)
	if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.control.WaitForSession(t.Context(), "one", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	fallback := continuationRecoveryFor(&blocked, nil)
	fallback.Notice = "Profile test is out of quota."
	kind := core.SubagentKindOracle
	request := core.MoveSessionRequest{Preparation: core.MovePreparation{OperationID: "quota-move-oracle-test"}}
	gate := core.NewGate()
	work, err := gate.EnterUnlessDraining("quota assessment")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := quotaSchedule(t.Context(), &env, "one", blocked, planMove{
			request: &request, destination: "peer", reason: "quota exhausted", fallback: fallback, childKind: &kind,
		}, gate, work)
		done <- err
	}()
	req, ok := continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("expected fallback Wait")
	}
	submit := continuationSubmit(t, req, "fallback Wait")
	command, ok := submit.Command.(core.RelayCommandSetQuotaRecovery)
	if !ok || command.Recovery == nil {
		t.Fatalf("command = %#v", submit.Command)
	}
	notice := command.Recovery.Notice
	advice := childQuotaFallbackAdvice(&kind).English()
	if !strings.HasSuffix(notice, advice) || strings.Count(notice, advice) != 1 ||
		strings.Contains(notice, "send_message") || strings.Contains(notice, "spawn_worker") {
		t.Fatalf("notice = %q", notice)
	}
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 4})
	req, ok = continuationRequest(t, remote, 3*time.Second)
	if !ok {
		t.Fatal("expected fallback sync")
	}
	sync, ok := req.(sessionruntime.RemoteSessionRequestSync)
	if !ok {
		t.Fatalf("sync = %T", req)
	}
	sync.Reply.Send(nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 0ae2581f: a distant quota stop was consumed while two commands were still running.
func TestQuotaMoveRetriesWhenRemainingBackgroundWorkIsUnneeded(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	state, view := continuationOracleView(t, continuationOraclePlanOptions{
		id: "one", resetAfterHours: 120, running: true,
	})
	remote := continuationRemote(t)
	state.sessionManager = remote.Control
	env := continuationEnvironment(remote)
	env.profile = func(string) (string, bool) { return "source", true }
	var preparations, admissions atomic.Int64
	env.quota = func(ctx context.Context, id string, current client.ManagedSessionView, answerOnly bool) (plan, error) {
		preparations.Add(1)
		return prepare(ctx, state, id, &current, answerOnly)
	}
	moved := make(chan core.MoveSessionRequest, 1)
	env.startQuotaMove = func(_ context.Context, request core.MoveSessionRequest, _ string, _ core.QuotaMoveContinuation, work *core.UpgradeWork) (core.MoveOutcome, error) {
		defer work.Release()
		if admissions.Add(1) == 1 {
			// Work started after preparation and finished before the
			// controller returned. There will be no further worker update.
			return core.MoveOutcome{Outcome: controller.QuotaMoveDeferred}, nil
		}
		moved <- request
		return core.MoveOutcome{Outcome: "completed"}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	gate := core.NewGate()
	updates, task := spawnWithGate(env, *remote.Updates, ctx, gate)
	defer continuationFinish(t, remote, cancel, task)
	publish := func(commands int, tool bool, needed *bool) {
		t.Helper()
		next := core.DeepClone(view)
		op := next.Snapshot.Operational.Mut()
		op.BackgroundCommands = make([]core.BackgroundCommand, commands)
		op.BackgroundNeeded = needed
		if tool {
			op.ToolsInFlight = []core.InFlightToolCall{{StartedAtMs: core.EpochMillis()}}
		}
		if err := remote.Publisher.Publish(ctx, "one", next); err != nil {
			t.Fatal(err)
		}
		for {
			update := continuationReceive(t, &updates)
			op := update.View.Snapshot.Operational.Get()
			if len(op.BackgroundCommands) == commands && equalOptions(op.BackgroundNeeded, needed) && (len(op.ToolsInFlight) > 0) == tool && op.Activity.Kind != core.ActivityStateCheckingQuota {
				return
			}
		}
	}
	needed, unneeded := true, false
	publish(2, false, nil)
	publish(1, false, &needed)
	publish(0, true, nil)
	publish(1, false, nil)
	if preparations.Load() != 1 || admissions.Load() != 0 || len(gate.ActiveLabels()) != 0 {
		t.Fatal("retried or held admission while work was still running")
	}
	// The judgment alone releases the wait, even without a process exit.
	publish(1, false, &unneeded)
	select {
	case request := <-moved:
		if !equalOptionalString(request.Preparation.Selection.ProfileID, "destination") {
			t.Fatal("wrong destination after waiting")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unchanged quota assessment did not retry after work finished")
	}
}
