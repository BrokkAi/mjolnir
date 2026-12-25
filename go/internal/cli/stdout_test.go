package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
)

func TestHumanReportsEscapeControlsWithoutChangingJSON(t *testing.T) {
	raw := "remote\x1b[2J\rX\x07\u202e"
	checks := []setup.DoctorCheck{setup.DoctorCheckFixable("id", raw, raw, raw)}
	move := core.MoveOutcome{Outcome: "failed", Error: &raw, Recovery: &raw}
	prep := core.MovePreparation{SuspendPreflight: &core.SuspendPreflight{DryRun: &core.DryRunEstimate{}, KeepDirs: []core.KeepDir{{Title: raw}}}}
	attempts := []ec2Attempt{{Reason: &raw}}
	for _, tc := range []struct {
		name   string
		value  any
		render func() string
	}{
		{"doctor", checks, func() string {
			var b bytes.Buffer
			if err := setup.RenderHuman(checks, &b); err != nil {
				t.Fatal(err)
			}
			return b.String()
		}},
		{"dry run", &prep, func() string { return formatMoveDryRun(&prep, workingSubagents{}) }},
		{"failure", &move, func() string { return captureStdout(t, func() error { printMoveHuman(&move); return nil }) }},
		{"EC2", attempts, func() string {
			return captureStdout(t, func() error { ec2ReportAttemptsToStdout(attempts); return nil })
		}},
	} {
		before, err := core.SerdeJSONPretty(tc.value)
		if err != nil {
			t.Fatal(err)
		}
		got := tc.render()
		if strings.ContainsAny(got, "\x1b\r\x07\u202e") || !strings.Contains(got, core.VisibleReport(raw)) {
			t.Errorf("%s report %q", tc.name, got)
		}
		after, err := core.SerdeJSONPretty(tc.value)
		if err != nil || !bytes.Equal(before, after) || !bytes.Contains(after, []byte("remote\\u001b[2J\\rX\\u0007\u202e")) {
			t.Errorf("%s JSON %s (%v)", tc.name, after, err)
		}
	}
}
