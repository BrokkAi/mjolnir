// Port of guardian_actor_cascades_requests_added_after_attachment from
// mj-session-runtime/src/session_manager/tests.rs: a session actor answers
// guardian requests a worker queues after the actor attached.

//go:build unix

package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// fakeGuardianStage1 is Rust's FakeStage1: one verdict for each request ID.
type fakeGuardianStage1 struct{}

func (fakeGuardianStage1) Classify(_ context.Context, request *core.GuardianReviewRequest) GuardianStage1Verdict {
	switch request.RequestID {
	case "low":
		return GuardianStage1Verdict{Kind: GuardianStage1VerdictKindScored, UnsafeProb: core.WolfStage1AllowThreshold, Tokens: 15, ElapsedMs: 1}
	case "high":
		return GuardianStage1Verdict{Kind: GuardianStage1VerdictKindScored, UnsafeProb: 0.9, Tokens: 15, ElapsedMs: 1}
	case "git-clean-score":
		return GuardianStage1Verdict{Kind: GuardianStage1VerdictKindScored, UnsafeProb: 0.00925, Tokens: 15, ElapsedMs: 1}
	case "overflow":
		return GuardianStage1Verdict{Kind: GuardianStage1VerdictKindOverflow, Tokens: 6145}
	case "long":
		return GuardianStage1Verdict{Kind: GuardianStage1VerdictKindEscalated, Escalated: core.WolfStage1SkipReasonActionTooLong}
	case "unavailable":
		return GuardianStage1Verdict{Kind: GuardianStage1VerdictKindUnavailable, Reason: "loading"}
	}
	panic(fmt.Sprintf("unexpected test request %s", request.RequestID))
}

func TestGuardianActorCascadesRequestsAddedAfterAttachment(t *testing.T) {
	const child = "MJ_TEST_GUARDIAN_POLL_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestGuardianActorCascadesRequestsAddedAfterAttachment")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	if err := core.DefaultConfig().Save(); err != nil {
		t.Fatal(err)
	}
	RegisterLeasedRelaySession()
	relayRoot := t.TempDir()
	manager := SpawnSessionManagerForTest(t, context.Background(), nil, nil)
	control := manager.Control
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{LeasedRelayTarget(relayRoot)})
	session, err := control.WaitForSession(context.Background(), core.LeasedRelaySession, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.SyncNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !session.CurrentView().Connected {
		t.Fatal("the actor is not connected")
	}

	var reviewsMu sync.Mutex
	var reviews []core.GuardianReviewRecord
	control.InstallGuardianStatsRecorder(func(record core.GuardianReviewRecord) {
		reviewsMu.Lock()
		defer reviewsMu.Unlock()
		reviews = append(reviews, record)
	})
	queue := filepath.Join(relayRoot, "guardian-request.json")
	response := filepath.Join(relayRoot, "guardian-result.json")
	configPath := core.ConfigPath()
	validConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	localOffConfig := core.DefaultConfig()
	localOffConfig.Guardian.LocalClassifier = false
	guardianOffConfig := core.DefaultConfig()
	guardianOffConfig.Guardian.Enabled = false
	failure := func(kind core.DaemonGuardianFailureKind) string {
		return core.DaemonGuardianFailure{Kind: kind}.AsStr()
	}
	acpFallback := core.GuardianReviewOutcomeUseAcpFallback{}
	thresholdScore := core.WolfStage1AllowThreshold
	highScore := 0.9
	gitCleanScore := 0.00925 // FP32 Wolf score for git clean -fdx under a read-only goal (#1996).
	for _, step := range []struct {
		id       string
		expected core.GuardianReviewOutcome
	}{
		{"no-classifier", acpFallback},
		{"low", core.GuardianReviewOutcomeAllow{Stage: "stage1_wolf", Stage1Score: &thresholdScore}},
		{"high", core.GuardianReviewOutcomeUseAcpFallback{Stage1Score: &highScore}},
		{"git-clean-score", core.GuardianReviewOutcomeUseAcpFallback{Stage1Score: &gitCleanScore}},
		{"overflow", acpFallback},
		{"long", acpFallback},
		{"unavailable", acpFallback},
		{"local-disabled", acpFallback},
		{"guardian-disabled", core.GuardianReviewOutcomeAskPerson{Reason: "Mjolnir guardian is disabled in settings"}},
		{"invalid-config", core.GuardianReviewOutcomeAskPerson{Reason: failure(core.DaemonGuardianFailureKindConfigInvalidToml)}},
		{"invalid-settings", core.GuardianReviewOutcomeAskPerson{Reason: failure(core.DaemonGuardianFailureKindConfigInvalidSchema)}},
		{"newer-config", core.GuardianReviewOutcomeAskPerson{Reason: failure(core.DaemonGuardianFailureKindConfigNeedsUpgrade)}},
		{"unreadable-config", core.GuardianReviewOutcomeAskPerson{Reason: failure(core.DaemonGuardianFailureKindConfigUnreadable)}},
	} {
		id := step.id
		switch id {
		case "low":
			control.InstallGuardianStage1(fakeGuardianStage1{})
		case "local-disabled":
			if err := localOffConfig.Save(); err != nil {
				t.Fatal(err)
			}
		case "guardian-disabled":
			if err := guardianOffConfig.Save(); err != nil {
				t.Fatal(err)
			}
		case "invalid-config":
			if err := core.AtomicWrite(configPath, []byte("invalid SECRET_DATA")); err != nil {
				t.Fatal(err)
			}
		case "invalid-settings":
			config := fmt.Sprintf("version = %d\n[guardian]\nenabled = \"false\"\n", core.ConfigVersion)
			if err := core.AtomicWrite(configPath, []byte(config)); err != nil {
				t.Fatal(err)
			}
		case "newer-config":
			config := fmt.Sprintf("version = %d\n", core.ConfigVersion+1)
			if err := core.AtomicWrite(configPath, []byte(config)); err != nil {
				t.Fatal(err)
			}
		case "unreadable-config":
			if err := os.Remove(configPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(configPath, 0o755); err != nil {
				t.Fatal(err)
			}
		default:
			if err := core.AtomicWrite(configPath, validConfig); err != nil {
				t.Fatal(err)
			}
		}
		encoded, err := core.SerdeJSON(core.GuardianReviewRequest{
			RequestID:  id,
			Harness:    core.HarnessKindCodex,
			SessionID:  core.LeasedRelaySession,
			ToolCallID: "call",
			Action: jsonvalue.Object{{Key: "input", Value: jsonvalue.Object{
				{Key: "command", Value: "cargo test"},
			}}},
			UserInstructions: []string{"Run the tests."},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := core.AtomicWrite(queue, encoded); err != nil {
			t.Fatal(err)
		}
		result := func() core.GuardianReviewResult {
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(queue); errors.Is(err, os.ErrNotExist) {
					data, err := os.ReadFile(response)
					if err != nil {
						t.Fatal(err)
					}
					var result core.GuardianReviewResult
					if err := json.Unmarshal(data, &result); err != nil {
						t.Fatal(err)
					}
					return result
				}
				if time.Now().After(deadline) {
					t.Fatalf("timed out awaiting %s", id)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		if result.RequestID != id {
			t.Fatalf("request ID %q, want %q", result.RequestID, id)
		}
		if !core.ValueEqual(result.Decision, step.expected) {
			t.Fatalf("%s: decision %#v, want %#v", id, result.Decision, step.expected)
		}
	}
	reviewsMu.Lock()
	recorded := append([]core.GuardianReviewRecord(nil), reviews...)
	reviewsMu.Unlock()
	if len(recorded) != 8 {
		t.Fatalf("recorded %d reviews, want 8: %#v", len(recorded), recorded)
	}
	statuses := make([]core.GuardianStage1Status, 0, len(recorded))
	for _, record := range recorded {
		statuses = append(statuses, record.Stage1Status)
	}
	wantStatuses := []core.GuardianStage1Status{
		core.GuardianStage1StatusUnavailable,
		core.GuardianStage1StatusAllow,
		core.GuardianStage1StatusEscalatedScore,
		core.GuardianStage1StatusEscalatedScore,
		core.GuardianStage1StatusOverflow,
		core.GuardianStage1StatusSkipped,
		core.GuardianStage1StatusUnavailable,
		core.GuardianStage1StatusDisabled,
	}
	if !core.ValueEqual(statuses, wantStatuses) {
		t.Fatalf("stage 1 statuses %v, want %v", statuses, wantStatuses)
	}
	if recorded[1].Stage != core.GuardianReviewStageLocal {
		t.Fatalf("stage %v, want local", recorded[1].Stage)
	}
	if recorded[2].Stage1ElapsedMs == nil || *recorded[2].Stage1ElapsedMs != 1 {
		t.Fatalf("stage 1 elapsed %v, want 1", recorded[2].Stage1ElapsedMs)
	}
	if recorded[2].Outcome != core.GuardianReviewOutcomeKindAcpFallback {
		t.Fatalf("outcome %v, want acp_fallback", recorded[2].Outcome)
	}
	if err := manager.Shutdown.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}
