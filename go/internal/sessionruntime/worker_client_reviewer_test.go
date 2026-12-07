// Port of the `#[cfg(test)]` module of mj-session-runtime/src/worker_client/reviewer.rs.

package sessionruntime

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestOldWorkerCompletionWithoutDeliveryStatusCountsAsDelivered(t *testing.T) {
	delivered, err := subagentCompletionDelivery(core.RelayResponsePayloadSubagentRequestCompleted{})
	if err != nil {
		t.Fatal(err)
	}
	if !delivered {
		t.Fatal("an old worker's completion must count as delivered")
	}
	delivered, err = subagentCompletionDelivery(core.RelayResponsePayloadSubagentRequestCompletedWithDelivery{
		DeliveredToWaiter: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if delivered {
		t.Fatal("a completion the waiter did not receive must not count as delivered")
	}
}
