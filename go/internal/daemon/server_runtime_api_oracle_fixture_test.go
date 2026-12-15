package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type oracleTestExports struct {
	quotaHints RuntimeState
	*parkingTestExports
	muOracle     sync.Mutex
	spawnMu      sync.Mutex
	spawnBarrier func()
	failModel    string
	requests     []sessiontypes.RegisterSubagentRequest
	winnerFirst  atomic.Bool
	config       *core.SubagentConfig
}

func newOracleTestExports() *oracleTestExports {
	base := newParkingTestExports(core.SessionStateRunning, nil, true)
	primary := apiParentRecord("parent-1", "parent")
	low := "low"
	primary.OracleChoice = &core.SubagentChoice{Model: "luna", Effort: &low}
	base.records = map[string]core.SessionRecord{"parent-1": primary, "child-1": base.records["child-1"]}
	return &oracleTestExports{parkingTestExports: base}
}
func (e *oracleTestExports) SpawnSubagent(ctx context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	existing, err := store.LookupSubagentRequest(request.ParentSessionID, request.Kind.RequestKey(request.RequestKey))
	if err != nil {
		return core.SubagentRecord{}, err
	}
	if existing != nil {
		return *existing, nil
	}
	if e.winnerFirst.Swap(false) {
		winner := request
		winner.RequestKey = "winner"
		if _, err := e.SpawnSubagent(ctx, winner); err != nil {
			return core.SubagentRecord{}, err
		}
	}
	if e.spawnBarrier != nil {
		e.spawnBarrier()
	}
	if request.Model != nil && *request.Model == e.failModel {
		return core.SubagentRecord{}, errors.New("injected oracle start failure")
	}
	e.spawnMu.Lock()
	defer e.spawnMu.Unlock()
	e.muOracle.Lock()
	id := fmt.Sprintf("oracle-%d", len(e.requests)+1)
	e.muOracle.Unlock()
	relation := core.SubagentRecord{Kind: request.Kind, ChildSessionID: id, ParentSessionID: request.ParentSessionID, TaskName: request.TaskName, ProfileID: request.ProfileID, Model: request.Model, Effort: request.Effort, WorkingDirectory: request.WorkingDirectory, InitialPrompt: request.InitialPrompt, RequestKey: request.RequestKey, CreatedAt: "2026-09-24T00:00:00Z", HandbackTool: true}
	session := apiParentRecord(id, request.ProfileID)
	session.OracleChoice = nil
	if err := store.RegisterSubagentWithStartupAdmitted(&session, &relation, nil, nil, nil, false, nil, request.ReplacesOracle); err != nil {
		return core.SubagentRecord{}, err
	}
	e.mu.Lock()
	e.records[id] = session
	e.mu.Unlock()
	e.muOracle.Lock()
	e.requests = append(e.requests, request)
	e.muOracle.Unlock()
	return relation, nil
}
func (e *oracleTestExports) setState(t *testing.T, id string, state core.SessionState) {
	t.Helper()
	e.mu.Lock()
	record, ok := e.records[id]
	if !ok {
		e.mu.Unlock()
		t.Fatalf("missing %s", id)
	}
	record.State = state
	e.records[id] = record
	e.mu.Unlock()
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
}
func (e *oracleTestExports) UnparkSubagent(_ context.Context, id string) error {
	e.unparks.Add(1)
	e.mu.Lock()
	record := e.records[id]
	record.State = core.SessionStateRunning
	e.records[id] = record
	e.mu.Unlock()
	return store.SaveSession(&record)
}
func (e *oracleTestExports) captured() []sessiontypes.RegisterSubagentRequest {
	e.muOracle.Lock()
	defer e.muOracle.Unlock()
	return append([]sessiontypes.RegisterSubagentRequest(nil), e.requests...)
}
func askOracleRequest(id, message string) core.SubagentToolRequest {
	return core.SubagentToolRequest{RequestID: id, CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionAskOracle{Message: message}}
}
func oracleTestBackend(t *testing.T, exports *oracleTestExports) *ApiBackend {
	backend, _ := selectionBackend(t, sameModels)
	view := continuationTestView("oracle-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
	session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: "oracle-1", view: view}, script: script, ordinal: 9}
	backend.sessions = client.NewSessionControl(parkingScriptedControl{session: session})
	backend.exports = exports
	return backend
}
func oracleTestChildren(t *testing.T, parent string) []core.SubagentRecord {
	t.Helper()
	children, err := store.ListSubagents(parent)
	if err != nil {
		t.Fatal(err)
	}
	var oracles []core.SubagentRecord
	for _, child := range children {
		if child.Kind == core.SubagentKindOracle {
			oracles = append(oracles, child)
		}
	}
	return oracles
}
func (e *oracleTestExports) SubagentConfig() core.SubagentConfig {
	if e.config != nil {
		return *e.config
	}
	return core.DefaultSubagentConfig()
}
func (e *oracleTestExports) QuotaTelemetry() accounts.QuotaTelemetrySnapshot {
	return accounts.QuotaTelemetrySnapshot{}
}
func (e *oracleTestExports) QuotaTelemetryStore() *accounts.QuotaTelemetryStore {
	return accounts.NewQuotaTelemetryStore()
}
func (e *oracleTestExports) PowerRanking() accounts.PowerRankingSnapshot {
	return *accounts.PowerRankingSnapshotBaseline()
}
func (e *oracleTestExports) RecordPlacement(string, string)                           {}
func (e *oracleTestExports) PublishedQuotaProjections() []core.ProfileQuotaProjection { return nil }

func (e *oracleTestExports) oracleQuotaBlocked(id, profile string) bool {
	return e.quotaHints.oracleQuotaBlocked(id, profile)
}

func (e *oracleTestExports) forgetOracleQuota(id string) { e.quotaHints.forgetOracleQuota(id) }
