package worker

import (
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRiverWorkerSelectsModelBeforeCreatingThread(t *testing.T) {
	env := map[string]string{"RIVER_ACP_MODEL": "local/default", "RIVER_ACP_PROMOTION_ONLY": "1"}
	model := "river/moonshotai/Kimi-K3.1-Pro"
	if err := pinAcceptedBridgeSelectors(core.HarnessKindRiver, env, &model); err != nil {
		t.Fatal(err)
	}
	if env["RIVER_ACP_MODEL"] != model || env["RIVER_ACP_PROMOTION_ONLY"] != "1" {
		t.Fatalf("unexpected worker environment %v", env)
	}
}

func TestRiverWorkerReportsToolPolicyWithoutProjectMemory(t *testing.T) {
	spec := &LaunchSpec{Harness: core.HarnessKindRiver}
	if servers := sessionMCP(spec, true); servers == nil || len(servers) != 0 {
		t.Fatalf("expected empty MCP server array, got %#v", servers)
	}
	events, rx := newRuntimeEventChannel(2)
	appendix, err := deliver(t.Context(), spec, &schema.AgentCapabilities{}, nil, "", events)
	if err != nil || appendix != nil || len(drainRuntimeEvents(rx)) != 1 {
		t.Fatalf("expected one warning, got %v, %v", appendix, err)
	}
	role := core.InstructionRoleReviewer
	spec.InstructionRole = &role
	if _, err := deliver(t.Context(), spec, &schema.AgentCapabilities{}, nil, "", events); err == nil {
		t.Fatal("started a reviewer without review instructions")
	}
}
