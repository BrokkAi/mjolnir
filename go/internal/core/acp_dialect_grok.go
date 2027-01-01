// Port of mj-core/src/acp/dialect/grok.rs (and the doc of acp/dialect/mod.rs).

// Compatibility policy for ACP agents that deviate from the standard wire
// surface: Grok Build's ACP plan review extension.

package core

import (
	"encoding/json"
	"fmt"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
)

const grokExitPlanModeMethod = "x.ai/exit_plan_mode"
const grokPlanReviewIDPrefix = "plan-review-grok-"

func grokIsExitPlanModeMethod(method string) bool {
	if len(method) > 0 && method[0] == '_' {
		method = method[1:]
	}
	return method == grokExitPlanModeMethod
}

func GrokHandlesExitPlanMode(harness HarnessKind, method string) bool {
	return harness == HarnessKindGrok && grokIsExitPlanModeMethod(method)
}

func GrokPlanReviewID(bridgeID string, sequence uint64) string {
	return fmt.Sprintf("%s%s-%d", grokPlanReviewIDPrefix, bridgeID, sequence)
}

func GrokIsPlanReviewID(id string) bool {
	return len(id) >= len(grokPlanReviewIDPrefix) && id[:len(grokPlanReviewIDPrefix)] == grokPlanReviewIDPrefix
}

// GrokPlanResponse is the JSON result Grok expects for an exit-plan-mode
// request, from the person's plan review answer.
func GrokPlanResponse(response ElicitationResponse) json.RawMessage {
	action, feedback := PlanReviewAnswer(response)
	var value any
	switch action {
	case "implement":
		value = map[string]any{"outcome": "approved"}
	case "exit":
		value = map[string]any{"outcome": "abandoned"}
	case "revise":
		if feedback != nil {
			value = jsonvalue.Object{{Key: "outcome", Value: "cancelled"}, {Key: "feedback", Value: *feedback}}
		} else {
			value = map[string]any{"outcome": "cancelled"}
		}
	default:
		value = map[string]any{"outcome": "cancelled"}
	}
	encoded, err := agentMarshalJSON(value)
	if err != nil {
		panic(fmt.Sprintf("encode Grok plan response: %v", err))
	}
	return encoded
}

// GrokPermitsUnadvertisedPlanMode reports whether Grok may be put in mode
// modeID although the bridge did not advertise it. Grok Build 1.0 advertises
// no modes yet accepts "plan" and "default"; Grok Build 2.0 advertises its
// modes, and an advertised list is the whole truth, so it is never overridden.
func GrokPermitsUnadvertisedPlanMode(harness HarnessKind, modes *schema.SessionModeState, modeID string) bool {
	return harness == HarnessKindGrok && modes == nil && (modeID == "plan" || modeID == "default")
}
