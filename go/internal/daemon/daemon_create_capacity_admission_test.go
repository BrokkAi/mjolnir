package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"strings"
	"testing"
)

func TestUndersizedContainerIsAUserFacingRefusal(t *testing.T) {
	err := validateMinimumContainerAllocation(core.SessionResourceAllocationContainer{Cpus: 1, MemoryBytes: 2 << 30})
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("expected refusal: %v", err)
	}
	if code, ok := refusal.Code(); !ok || code != "container-size-too-small" {
		t.Fatalf("code: %q, present: %v", code, ok)
	}
	if !strings.Contains(refusal.Message(), "at least 2 CPUs") {
		t.Fatalf("message: %s", refusal.Message())
	}
}
