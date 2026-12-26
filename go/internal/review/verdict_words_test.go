package review

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func TestCutReviewerOutputForEachReader(t *testing.T) {
	for _, tc := range []struct{ prefix, marker string }{
		{"Review blocked: ", "…[review failure truncated]…"},
		{"", "…[review output truncated]…"},
	} {
		report := "missing index\n" + strings.Repeat("x", 32*1024)
		verdict := ReviewOutputVerdict(tc.prefix + report)
		for _, lang := range []l10n.Language{"fr", "es"} {
			var text string
			switch v := core.ReviewVerdictIn(verdict, l10n.For(lang)).(type) {
			case core.ReviewVerdictFailed:
				text = v.Reason
			case core.ReviewVerdictFindings:
				text = v.Synthesis
			default:
				t.Fatalf("unexpected %T", v)
			}
			head := report[:32*1024-1-len(tc.marker)] + "\n"
			if cut, ok := strings.CutPrefix(text, head); !ok || cut == "" || cut == tc.marker {
				t.Errorf("%s: expected preserved report followed by translated %q", lang, tc.marker)
			}
		}
	}
}
