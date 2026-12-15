package daemon

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestDiscardedQuotaMoveReleasesPlacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		remote := continuationRemote(t)
		telemetry := accounts.NewQuotaTelemetryStore()
		now := int64(1_700_000_000)
		category := "primary"
		draw := func() *accounts.PlacementReservation {
			t.Helper()
			id := "destination"
			pct := uint8(3)
			reset, duration := now+86400, int64(604800)
			candidates := []*accounts.ScheduledCandidate{{ProfileID: id, Harness: core.HarnessKindCodex, Model: "model", CacheIdentity: &id, Quota: accounts.CandidateQuota{Kind: accounts.CandidateQuotaSubscription, RefreshedAtEpochSeconds: uint64(now), Windows: []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &pct, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}}}}}
			r, err := accounts.DrawAndReserve(telemetry, &candidates, accounts.PlacementTopLevel, &category, nil, accounts.PowerRankingSnapshotBaseline(), now)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		reservation := draw()
		if reservation == nil {
			t.Fatal("no eligible destination")
		}
		environment := continuationEnvironment(remote)
		environment.claim = func(string) claim { return claimAnswerOnly }
		environment.quota = func(_ context.Context, _ string, view client.ManagedSessionView, _ bool) (plan, error) {
			request := core.MoveSessionRequest{Preparation: core.MovePreparation{OperationID: "quota-move-test"}}
			return planMove{request: &request, destination: "destination", reservation: reservation, fallback: continuationRecoveryFor(&view, nil)}, nil
		}
		environment.startQuotaMove = func(_ context.Context, _ core.MoveSessionRequest, _ string, _ core.QuotaMoveContinuation, work *core.UpgradeWork) (core.MoveOutcome, error) {
			work.Release()
			t.Error("discarded Move started")
			return core.MoveOutcome{}, fmt.Errorf("unexpected Move")
		}
		cancellation, cancel := context.WithCancel(t.Context())
		updates, task := spawnWithGate(environment, *remote.Updates, cancellation, core.NewGate())
		blocked := continuationTestView("one", true)
		continuationQuotaAssessed(&blocked)
		if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := len(telemetry.Snapshot().RecentPlacements["destination"]); got != 0 {
			t.Fatalf("discarded Move retains %d placements", got)
		}
		again := draw()
		if again == nil {
			t.Fatal("discarded Move kept the destination reserved")
		}
		again.Release()
		continuationReceive(t, &updates)
		continuationFinish(t, remote, cancel, task)
	})
}

func TestAutomaticMoveSettlesBeforeAnyWaitAndReleasesFailedPlacement(t *testing.T) {
	for _, outcome := range []string{"completed", "refused", "failed", "cancelled", "unchanged", "profile-changed", "interrupted"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				remote := continuationRemote(t)
				telemetry := accounts.NewQuotaTelemetryStore()
				now := int64(1_700_000_000)
				category := "primary"
				draw := func() *accounts.PlacementReservation {
					t.Helper()
					id := "destination"
					pct := uint8(3)
					reset, duration := now+86400, int64(604800)
					candidates := []*accounts.ScheduledCandidate{{ProfileID: id, Harness: core.HarnessKindCodex, Model: "model", CacheIdentity: &id, Quota: accounts.CandidateQuota{Kind: accounts.CandidateQuotaSubscription, RefreshedAtEpochSeconds: uint64(now), Windows: []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &pct, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}}}}}
					r, err := accounts.DrawAndReserve(telemetry, &candidates, accounts.PlacementTopLevel, &category, nil, accounts.PowerRankingSnapshotBaseline(), now)
					if err != nil {
						t.Fatal(err)
					}
					return r
				}
				reservation := draw()
				if reservation == nil {
					t.Fatal("no eligible destination")
				}
				starts := make(chan core.QuotaMoveContinuation, 2)
				finish := make(chan struct{})
				var moved atomic.Bool
				var planned atomic.Int32
				environment := continuationEnvironment(remote)
				environment.profile = func(string) (string, bool) {
					if moved.Load() {
						return "person", true
					}
					return "test", true
				}
				environment.quota = func(_ context.Context, _ string, view client.ManagedSessionView, _ bool) (plan, error) {
					if planned.Add(1) != 1 {
						return nil, fmt.Errorf("Move planned twice")
					}
					r := core.EpochMillis() + 3_600_000
					request := core.MoveSessionRequest{Preparation: core.MovePreparation{OperationID: "quota-move-test"}}
					return planMove{request: &request, reason: "the weekly quota is exhausted", destination: "destination", reservation: reservation, fallback: continuationRecoveryFor(&view, &r)}, nil
				}
				environment.startQuotaMove = func(ctx context.Context, request core.MoveSessionRequest, _ string, continuation core.QuotaMoveContinuation, work *core.UpgradeWork) (core.MoveOutcome, error) {
					starts <- continuation
					work.Release()
					select {
					case <-finish:
					case <-ctx.Done():
						return core.MoveOutcome{}, ctx.Err()
					}
					if outcome == "refused" {
						return core.MoveOutcome{}, privateQuotaMoveError(t)
					}
					result := outcome
					if outcome == "profile-changed" {
						result = "cancelled"
					}
					private := privateQuotaMoveError(t).Error()
					recovery := "The source remains running."
					return core.MoveOutcome{OperationID: request.Preparation.OperationID, SessionID: "one", ProfileID: "destination", TargetTemplateID: "local", Outcome: result, Error: &private, Recovery: &recovery}, nil
				}
				cancellation, cancel := context.WithCancel(t.Context())
				defer cancel()
				updates, task := spawnWithGate(environment, *remote.Updates, cancellation, core.NewGate())
				blocked := continuationTestView("one", true)
				continuationQuotaAssessed(&blocked)
				op := blocked.Snapshot.Operational.Mut()
				op.Goal.Capability = &core.GoalCapability{Version: 1, ControlMethod: "_session/goal", Actions: []string{"resume"}}
				created := int64(42)
				method := "_session/goal"
				op.Goal.Snapshot = &core.GoalSnapshot{Objective: "Finish the interrupted work", Status: "limited", CreatedAt: &created, ControlMethod: &method, Details: map[string]any{"limitReason": "usage"}}
				if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				select {
				case c := <-starts:
					if c != core.QuotaMoveContinuationResumeGoal {
						t.Fatalf("continuation = %v", c)
					}
				default:
					t.Fatal("Move not started")
				}
				if _, ok, _ := remote.Requests.Requests.TryRecv(); ok {
					t.Fatal("command preceded Move")
				}
				if len(telemetry.Snapshot().RecentPlacements["destination"]) != 1 {
					t.Fatal("reservation absent")
				}
				if outcome == "profile-changed" {
					moved.Store(true)
				}
				close(finish)
				if outcome != "completed" && outcome != "profile-changed" && outcome != "interrupted" {
					req, ok := continuationRequest(t, remote, 3*time.Second)
					if !ok {
						t.Fatal("expected Wait")
					}
					submit := continuationSubmit(t, req, "ordinary Wait")
					if !strings.HasPrefix(submit.CommandID, "quota-schedule-") {
						t.Fatalf("id = %s", submit.CommandID)
					}
					if len(telemetry.Snapshot().RecentPlacements["destination"]) != 0 {
						t.Fatal("failed Move retains capacity")
					}
					again := draw()
					if again == nil {
						t.Fatal("destination cannot be reserved again")
					}
					again.Release()
					command, ok := submit.Command.(core.RelayCommandSetQuotaRecovery)
					if !ok || command.Recovery == nil {
						t.Fatalf("command = %#v", submit.Command)
					}
					recovery := command.Recovery
					if recovery.RetryAtMs == nil || !strings.Contains(recovery.Notice, "quota-move-test") || strings.Contains(recovery.Notice, "The source remains running.") != (outcome != "refused") {
						t.Fatalf("recovery = %#v", recovery)
					}
					for _, private := range []string{"quota-secret-canary", "/private/profile", "secret-ssh-host"} {
						if strings.Contains(recovery.Notice, private) {
							t.Fatalf("notice leaked %q: %s", private, recovery.Notice)
						}
					}
					blocked.Snapshot.Operational.Mut().Continuation.QuotaRecovery = recovery
					publishAndAwaitView(t, remote, "one", core.DeepClone(blocked), func(v client.ManagedSessionView) bool {
						return v.Snapshot != nil && v.Snapshot.Operational.Get().Continuation.QuotaRecovery != nil && v.Snapshot.Operational.Get().Continuation.QuotaRecovery.Notice == recovery.Notice
					})
					submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 4})
					req, ok = continuationRequest(t, remote, 3*time.Second)
					if !ok {
						t.Fatal("Wait sync")
					}
					sync, ok := req.(sessionruntime.RemoteSessionRequestSync)
					if !ok {
						t.Fatalf("sync = %T", req)
					}
					sync.Reply.Send(nil)
				}
				continuationReceive(t, &updates)
				synctest.Wait()
				elapsed := 31 * time.Second
				if outcome == "interrupted" {
					elapsed = time.Second
				}
				time.Sleep(elapsed)
				synctest.Wait()
				if got := planned.Load(); got != 1 {
					t.Fatalf("quota resolver called %d times, want 1", got)
				}
				select {
				case <-starts:
					t.Fatal("Move restarted")
				default:
				}
				if _, ok, _ := remote.Requests.Requests.TryRecv(); ok {
					t.Fatal("extra relay request")
				}
				if outcome == "profile-changed" || outcome == "interrupted" {
					again := draw()
					if again == nil {
						t.Fatal("cancelled Move retained capacity")
					}
					again.Release()
				}
				continuationFinish(t, remote, cancel, task)
			})
		})
	}
}
