// Fixtures shared by the session manager tests (the non-test items at the top
// of mj-session-runtime/src/session_manager/tests.rs).

package sessionruntime

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// smTarget is Rust's `target(program)`.
func smTarget(program string) sessiontypes.RelaySessionTarget {
	return sessiontypes.RelaySessionTarget{
		SessionID: "session-1",
		Spec:      core.NewCommandSpec(program, nil),
	}
}

// smViewAtOrdinal is Rust's `view_at_ordinal`: a connected view carrying a
// conversation, so republishing it exercises the case a whole-transcript
// comparison would have to walk.
// smReply is payload answered at once.
func smReply(payload core.RelayResponsePayload) RelayReply {
	now := core.EpochMillis()
	return RelayReply{Result: async.Result[core.RelayResponsePayload]{Value: payload}, sentMs: now, receivedMs: now}
}

func smViewAtOrdinal(ordinal uint64) client.ManagedSessionView {
	digest := strings.Repeat("a", 64)
	materialized := core.MaterializedSessionEmpty("session-1")
	materialized.AppliedEventOrdinal = ordinal
	materialized.AppliedEventDigest = digest
	for position := uint64(1); position <= 200; position++ {
		materialized.Transcript = append(materialized.Transcript, &core.TranscriptItem{
			StableID:        fmt.Sprintf("system:%d", position),
			Position:        position,
			CreatedAtMs:     1,
			LastChangedAtMs: 1,
			Body:            core.TranscriptBodySystem{Text: fmt.Sprintf("event %d", position)},
		})
	}
	relay := core.NewRelaySnapshot("session-1")
	operational := relay.OperationalState()
	protocol := core.RelayProtocolVersion
	operational.RelayProtocolVersion = &protocol
	operational.LatestOrdinal = ordinal
	operational.LatestDigest = digest
	operational.AcknowledgedThrough = ordinal
	operational.AcknowledgedDigest = digest
	return client.ManagedSessionView{
		Snapshot: &core.ManagedSessionSnapshot{
			Window:       core.ProjectionWindowOf(&materialized),
			Materialized: materialized,
			Operational:  core.NewSharedSnapshot(operational),
		},
		Connected:            true,
		ConnectionGeneration: 1,
	}
}

// smRelayJob is Rust's TestRelayJob.
type smRelayJob struct {
	reply *async.OneshotSender[error]
	wake  bool
}

func (j *smRelayJob) WakeWhenUsable() bool { return j.wake }

func (j *smRelayJob) Run(_ context.Context, _ *RelayClient) {
	j.reply.Send(nil)
}

func (j *smRelayJob) Refuse(err error) {
	j.reply.Send(err)
}

// smRelayJobPair is Rust's `test_relay_job`.
func smRelayJobPair(wake bool) (RelayConnectionJob, *async.OneshotReceiver[error]) {
	reply, response := async.NewOneshot[error]()
	return &smRelayJob{reply: reply, wake: wake}, response
}

// smOrderingRequest is Rust's `ordering_request`.
func smOrderingRequest(sessionID, commandID string) (RemoteSessionRequestSubmit, *async.OneshotReceiver[ClientSubmitReply]) {
	reply, response := async.NewOneshot[ClientSubmitReply]()
	return RemoteSessionRequestSubmit{
		SessionID: sessionID,
		CommandID: commandID,
		Command:   core.RelayCommandSetConfig{Key: "effort", Value: "high"},
		Reply:     reply,
	}, response
}

// smActorSync is the sync of a submission that no actor owns.
func smActorSync(gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession) actorSync {
	var repairWaiting *core.RefusalCause
	return func(ctx context.Context) (*core.ManagedSessionSnapshot, error) {
		return syncActorConnectionWithRepair(ctx, gate, target, connection, &repairWaiting)
	}
}

// smMustRecv waits for a oneshot's value or fails the test.
func smMustRecv[T any](t *testing.T, receiver *async.OneshotReceiver[T], within time.Duration, what string) T {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	value, err := receiver.Recv(ctx)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return value
}

// smEventually polls condition until it holds or the deadline passes.
func smEventually(t *testing.T, within time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// smSubagentListRequest is a queued ListAgents request.
func smSubagentListRequest(id string) core.SubagentToolRequest {
	return core.SubagentToolRequest{RequestID: id, CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{}}
}

// smControlPlan is a worker control plan that runs one command (Rust's
// `CommandSpec::into()`).
func smControlPlan(command core.CommandSpec) targets.WorkerControlPlan {
	return targets.WorkerControlPlanFromCommandSpec(command)
}

// smRecoveryPlan is Rust's `test_recovery_plan`.
func smRecoveryPlan() *sessiontypes.WorkerRecoveryPlan {
	return &sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  smRecoverySourceTarget(),
		Storage:       core.SessionStoragePathsOf(smRecoverySourceTarget(), core.LeasedRelaySession, "", nil),
		LivenessProbe: smControlPlan(core.NewCommandSpec("printf", []string{"dead\n"})),
		Restart: targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
			Description: "test restart",
			Commands:    []core.CommandSpec{},
		}),
	}
}

// smRecoverySourceTarget is Rust's `recovery_source_target`.
func smRecoverySourceTarget() core.TargetLocator {
	return core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/test-worker", core.LeasedRelaySession))}
}
