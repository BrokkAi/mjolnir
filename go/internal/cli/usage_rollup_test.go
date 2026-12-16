package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestUsageRollupFlagConflicts(t *testing.T) {
	for _, args := range [][]string{{"usage", "--session", "x", "--project", "p"}, {"usage", "--parent", "x", "--top", "3"}, {"usage", "--parent", "x", "--active-only"}} {
		if _, err := parseCommandLine(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if _, err := parseCommandLine([]string{"usage", "--project", "p", "--top", "0", "--json"}); err != nil {
		t.Fatal(err)
	}
	seq := uint64(1)
	if err := usage(context.Background(), usageArgs{afterSeq: &seq}, nil); err == nil {
		t.Fatal("accepted --after-seq in rollup")
	}
	session, workspace := "s", "w"
	if err := usage(context.Background(), usageArgs{session: &session}, &workspace); err == nil {
		t.Fatal("accepted global workspace with session")
	}
}

func TestUsageRollupLinesDistinguishUnknownAndLowerBound(t *testing.T) {
	report := core.UsageRollupReport{SessionCount: 2, UnknownCostSessions: 1, HasKnownCost: true, IsLowerBound: true, TurnCostUsdTicks: 42000000, Valuation: core.ValuationMetadata{PricingSchedule: core.PricingScheduleLabel}, Sessions: []core.UsageRollupSession{{SessionID: "one", Title: "ok\x1b[31m", HasKnownCost: true, IsLowerBound: true, TurnCostUsdTicks: 42000000}, {SessionID: "two"}}}
	text := strings.Join(usageRollupLines(&report), "\n")
	for _, want := range []string{"0.0042", "lower bound", "unknown", "Assumptions:", "Coverage:"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
	if strings.Contains(text, "\x1b") {
		t.Fatalf("terminal escape in %q", text)
	}
}

func TestUsageRollupLinesReportUnknownProjectOmissions(t *testing.T) {
	for _, tc := range []struct {
		count uint64
		want  string
	}{
		{count: 0},
		{count: 1, want: "1 session was omitted because its project is unknown"},
		{count: 2, want: "2 sessions were omitted because their projects are unknown"},
	} {
		report := core.UsageRollupReport{UnresolvedProjectRoots: tc.count}
		text := strings.Join(usageRollupLines(&report), "\n")
		if tc.want == "" {
			if strings.Contains(text, "omitted because") {
				t.Fatalf("unexpected omission line for zero count: %s", text)
			}
			continue
		}
		if !strings.Contains(text, tc.want) {
			t.Errorf("missing %q in %s", tc.want, text)
		}
	}
}

func TestUsageRollupLinesReportProviderFilterCoverage(t *testing.T) {
	for _, tc := range []struct {
		count                    uint64
		wantOmitted, wantCurrent string
	}{
		{},
		{1, "1 turn was omitted because its provider is unknown", "1 turn was checked against the current profile provider settings, which may differ from past settings"},
		{2, "2 turns were omitted because their providers are unknown", "2 turns were checked against the current profile provider settings, which may differ from past settings"},
	} {
		report := core.UsageRollupReport{UnresolvedProviderTurns: tc.count, CurrentProfileProviderTurns: tc.count}
		text := strings.Join(usageRollupLines(&report), "\n")
		if tc.count == 0 {
			if strings.Contains(text, "provider is unknown") || strings.Contains(text, "current profile provider settings") {
				t.Fatalf("unexpected provider coverage for zero count: %s", text)
			}
			continue
		}
		for _, want := range []string{tc.wantOmitted, tc.wantCurrent} {
			if !strings.Contains(text, want) {
				t.Errorf("missing %q in %s", want, text)
			}
		}
	}
}

func TestUsageRollupJSONKeepsZeroAndUnknownDistinct(t *testing.T) {
	report := core.UsageRollupReport{UnresolvedProviderTurns: 2, CurrentProfileProviderTurns: 3, Sessions: []core.UsageRollupSession{{SessionID: "zero", HasKnownCost: true}, {SessionID: "unknown"}}}
	output := captureStdout(t, func() error { return printJSON(report) })
	var decoded core.UsageRollupReport
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.UnresolvedProviderTurns != 2 || decoded.CurrentProfileProviderTurns != 3 {
		t.Fatalf("provider counts: %s", output)
	}
	if len(decoded.Sessions) != 2 || !decoded.Sessions[0].HasKnownCost || decoded.Sessions[1].HasKnownCost {
		t.Fatalf("output: %s", output)
	}
}

func TestUsageValuationLineHasNoEmptyProfiles(t *testing.T) {
	line := usageValuationLine(&core.ValuationMetadata{})
	if strings.Contains(line, "()") {
		t.Fatalf("empty profile list: %q", line)
	}
	if !strings.Contains(line, "none") {
		t.Fatalf("missing profile label: %q", line)
	}
}
