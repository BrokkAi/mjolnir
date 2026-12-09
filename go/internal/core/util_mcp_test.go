package core

import (
	"slices"
	"testing"
)

func TestLaunchCapabilitiesAndArgumentsFollowSubscriptionGate(t *testing.T) {
	for _, harness := range []HarnessKind{HarnessKindClaude, HarnessKindCodex, HarnessKindAntigravity, HarnessKindOpenCode, HarnessKindDsh, HarnessKindGrok, HarnessKindKimi, HarnessKindMuse, HarnessKindMcode} {
		without := UtilMcpCapabilitiesForLaunch(harness, false)
		with := UtilMcpCapabilitiesForLaunch(harness, true)
		for _, tool := range GithubSubscribeTools {
			if without.SupportsTool(tool) || !with.SupportsTool(tool) {
				t.Errorf("%v: subscription gate for %s", harness, tool)
			}
		}
		if len(with.ToolNames()) != len(without.ToolNames())+len(GithubSubscribeTools) {
			t.Errorf("%v: unexpected tool count", harness)
		}
		if slices.Contains(UtilMcpServerArgs("/socket", harness, false), "--github-subscribe") || !slices.Contains(UtilMcpServerArgs("/socket", harness, true), "--github-subscribe") {
			t.Errorf("%v: subscription argument gate", harness)
		}
	}
	if !UtilMcpCapabilitiesForLaunch(HarnessKindClaude, false).IsEmpty() {
		t.Error("Claude without subscription is not empty")
	}
	if got := UtilMcpCapabilitiesForLaunch(HarnessKindClaude, true).ToolNames(); !slices.Equal(got, GithubSubscribeTools[:]) {
		t.Errorf("Claude tools = %v, want %v", got, GithubSubscribeTools)
	}
}
