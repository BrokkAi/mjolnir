// Port of the `quota_tests` module of mj-controller/src/controller/checkpoint/barrier.rs.

package controller

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestQuotaRecoveryMustStillIdentifyTheSameTurnAfterTheBarrier(t *testing.T) {
	root := t.TempDir()
	relay, err := worker.DurableRelayOpen(root, "quota-cut", "test")
	requireNoError(t, err)
	defer relay.Shutdown()
	operational := relay.OperationalState()
	prompt := "prompt"
	turn := "turn"
	operational.Continuation.UserCommandID = &prompt
	operational.Continuation.CompletedCommandID = &turn
	expected := core.QuotaRecovery{
		UserCommandID:      "prompt",
		CompletedCommandID: "turn",
		ProfileID:          "profile",
		ResetAtMs:          nil,
		RetryAtMs:          nil,
		Notice:             "retry",
		Submitted:          false,
	}
	current := expected
	operational.Continuation.QuotaRecovery = &current
	requireNoError(t, validateQuotaMoveRecovery(&expected, &operational))
	operational.Continuation.QuotaRecovery.ProfileID = "new-profile"
	if validateQuotaMoveRecovery(&expected, &operational) == nil {
		t.Fatal("a recovery with another profile was accepted")
	}
	restored := expected
	operational.Continuation.QuotaRecovery = &restored
	operational.Continuation.QuotaSuppressed = true
	if validateQuotaMoveRecovery(&expected, &operational) == nil {
		t.Fatal("a suppressed recovery was accepted")
	}
}
