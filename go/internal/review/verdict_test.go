// Port of the tests in mj-review/src/verdict.rs.

package review

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestExactTrimmedSentinelIsCleanCaseInsensitively(t *testing.T) {
	for _, text := range []string{"No findings.", "  no FINDINGS. \n"} {
		if verdict := ReviewOutputVerdict(text); verdict != (core.ReviewVerdictClean{}) {
			t.Fatalf("%q: %#v", text, verdict)
		}
	}
}

// Hard-won: b535fb8d2: an empty JSON object was mistaken for a clean verdict.
func TestProseAndJSONShapedTextAreFindings(t *testing.T) {
	for _, raw := range []string{
		"There is a race in retry handling.",
		"- [P2] The message says Review blocked: during retries.",
		"No findings. One nit: this branch has a bug.",
		"{}",
	} {
		findings, ok := ReviewOutputVerdict(raw).(core.ReviewVerdictFindings)
		if !ok || findings.Synthesis != raw {
			t.Fatalf("%q: %#v", raw, ReviewOutputVerdict(raw))
		}
	}
}

func TestBlockedReportTakesPrecedenceOverPartialFindings(t *testing.T) {
	for raw, want := range map[string]string{
		"Review incomplete: every read-only shell command hung without output, including `pwd` in `/tmp`, so I could not inspect the diff or verify findings.": "every read-only shell command hung without output, including `pwd` in `/tmp`, so I could not inspect the diff or verify findings.",
		"Review blocked: the command environment hangs without output even for `pwd` in `/tmp`, so I could not inspect the diff or assess findings.":           "the command environment hangs without output even for `pwd` in `/tmp`, so I could not inspect the diff or assess findings.",
		"Review blocked:": "the reviewer reported the review was blocked",
		"\n> **Review BLOCKED:** git hung\n- [P2] partial": "git hung\n- [P2] partial",
		"`Review incomplete`: `git` hung":                  "`git` hung",
	} {
		if got, ok := ReviewOutputVerdict(raw).(core.ReviewVerdictFailed); !ok || got.Reason != want {
			t.Errorf("%q: %#v", raw, got)
		}
	}
}

func TestEmptyTextFailsAndLargeFindingsAreBounded(t *testing.T) {
	if _, ok := ReviewOutputVerdict(" \n\t").(core.ReviewVerdictFailed); !ok {
		t.Fatalf("%#v", ReviewOutputVerdict(" \n\t"))
	}
	raw := strings.Repeat("x", 70*1024)
	findings, ok := ReviewOutputVerdict(raw).(core.ReviewVerdictFindings)
	if !ok || len(findings.Synthesis) > SynthesisLimit || !strings.Contains(findings.Synthesis, "truncated") {
		t.Fatalf("large findings were not bounded: ok=%v, %d bytes", ok, len(findings.Synthesis))
	}
}
