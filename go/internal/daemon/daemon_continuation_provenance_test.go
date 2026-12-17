package daemon

import (
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestQuotaPrepareIgnoresStaleProfileForAllSessionKinds(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"profile-a": profile, "profile-b": profile}
	session := runtimeTestSession("one", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.LastProfile = "profile-b"
	session.HarnessKind = core.HarnessKindClaude
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	data := core.NewStateState()
	data.Sessions.Insert("one", session)
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: data})
	now := core.EpochMillis() / 1000
	reset := now + 2*3600
	duration := int64(5 * 3600)
	percent := uint8(80)
	observed := wiretypes.ProfileQuota{ProfileID: "profile-b", Harness: core.HarnessKindClaude, Windows: []wiretypes.QuotaWindow{{Label: "5H", RemainingPercent: &percent, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}}, RefreshedAtEpochSeconds: uint64(now)}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	request := accounts.QuotaRefreshRequestForProfile("profile-b", &profile, cwd)
	reports := async.NewMutex(accounts.QuotaReportMap{"profile-b": {CacheIdentity: request.CacheIdentity(), Report: &observed}})
	_, feed := async.NewWatch(*reports.Lock())
	reports.Unlock()
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	catalog.Sync(&config)
	refresh := async.NewUnbounded[quotaRefreshIntent]()
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.withQuotaReports(reports)
	backend = backend.withQuotaPublications(feed)
	backend = backend.withQuotaRefresh(refresh)
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)
	state.attachQuotaRefresh(refresh)
	blocked := continuationTestView("one", true)
	continuationQuotaAssessed(&blocked)
	outcome := blocked.Snapshot.Materialized.LastTurnOutcome
	outcome.CompletedAtMs = now * 1000
	code := "usageLimitExceeded"
	explicitReset := strconv.FormatInt(now+10*3600, 10)
	outcome.Diagnostic = &core.TurnDiagnostic{Message: "You've hit your usage limit.", Code: &code, ResetAt: &explicitReset}
	missing, err := prepare(t.Context(), state, "one", &blocked, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := missing.(planObsolete); ok {
		t.Fatalf("missing row obsolete: %#v", missing)
	}
	old := core.DeepClone(blocked)
	version := core.RelayIdleMoveProtocol - 1
	old.Snapshot.Operational.Mut().RelayProtocolVersion = &version
	readWait := func(v *client.ManagedSessionView) core.QuotaRecovery {
		t.Helper()
		p, err := prepare(t.Context(), state, "one", v, false)
		if err != nil {
			t.Fatal(err)
		}
		w, ok := p.(planWait)
		if !ok {
			t.Fatalf("plan = %#v", p)
		}
		return w.value
	}
	wait := readWait(&old)
	if !strings.Contains(wait.Notice, "worker predates the final activity check for in-place Move") || wait.RetryAtMs == nil {
		t.Fatalf("old worker = %#v", wait)
	}
	operation, err := store.LoadMoveOperation("one")
	if err != nil || operation != nil {
		t.Fatalf("operation = %#v, %v", operation, err)
	}
	move := controller.SourceRecoveryOperation(&session)
	reason, turn := "quota", "request"
	move.QuotaStopReason = &reason
	move.QuotaCompletedCommandID = &turn
	if err := store.SaveMoveOperation(&move); err != nil {
		t.Fatal(err)
	}
	if _, err := prepare(t.Context(), state, "one", &blocked, false); err == nil || !strings.Contains(err.Error(), "still awaiting recovery") {
		t.Fatalf("pending Move: %v", err)
	}
	for _, phase := range []core.MovePhase{core.MovePhaseFailed, core.MovePhaseCancelled} {
		move.Phase = phase
		failure := "source stop failed"
		move.Error = &failure
		if err := store.SaveMoveOperation(&move); err != nil {
			t.Fatal(err)
		}
		wait = readWait(&blocked)
		if !strings.Contains(wait.Notice, "The automatic switch to profile destination after the quota stop failed") {
			t.Fatalf("terminal Move = %#v", wait)
		}
	}
	other := "different-turn"
	move.QuotaCompletedCommandID = &other
	if err := store.SaveMoveOperation(&move); err != nil {
		t.Fatal(err)
	}
	wait = readWait(&old)
	if !strings.Contains(wait.Notice, "worker predates the final activity check for in-place Move") {
		t.Fatalf("different turn = %#v", wait)
	}
	if err := store.DeleteMoveOperation("one"); err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`INSERT INTO session_turn_selections(session_id, command_id, profile, model) VALUES ('one','request','profile-a','claude-opus')`); err != nil {
		t.Fatal(err)
	}
	p, err := prepare(t.Context(), state, "one", &blocked, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.(planObsolete); !ok {
		t.Fatalf("top-level stale = %#v", p)
	}
	for _, kind := range []core.SubagentKind{core.SubagentKindWorker, core.SubagentKindReviewer, core.SubagentKindOracle} {
		childData := core.NewStateState()
		childData.Sessions.Insert("one", session)
		relation := runtimeTestSubagent("one", "parent")
		relation.Kind = kind
		relation.ProfileID = "profile-b"
		childData.Subagents.Insert("one", core.SubagentMetadataFrom(&relation))
		child := testRuntimeStateWith(t, controller.Controller{Config: config, State: childData})
		child.installReportBackend(&backend)
		p, err := prepare(t.Context(), child, "one", &blocked, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := p.(planObsolete); !ok {
			t.Fatalf("child %v stale = %#v", kind, p)
		}
	}
}
