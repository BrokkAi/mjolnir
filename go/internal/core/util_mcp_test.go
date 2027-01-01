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
	if !UtilMcpCapabilitiesForLaunch(HarnessKindGrok, false).SupportsTool("web_fetch") {
		t.Error("Grok needs web_fetch")
	}
	if got := UtilMcpCapabilitiesForLaunch(HarnessKindClaude, false).ToolNames(); !slices.Equal(got, []string{ParkToolName}) {
		t.Errorf("Claude tools = %v, want only %s", got, ParkToolName)
	}
}
