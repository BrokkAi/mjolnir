package reviewhost

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
)

func TestCutReviewVerdictForEachReader(t *testing.T) {
	const (
		first      = "Reviewer 1 (session alpha)"
		second     = "Reviewer 2 (session beta)"
		overlap    = "Independent reviewer reports may overlap. Check each finding against the source."
		outputCut  = "\n…[review output truncated]…"
		failureCut = "\n…[review failure truncated]…"
		blocked    = "Review blocked: "
	)
	tail := "\ntrace" + strings.Repeat("x", 32*1024)
	finding := "lost update" + tail
	reasonA := strings.Repeat("é", 161) + tail
	reasonB := "missing index" + tail
	report := first + "\n" + finding[:32*1024-len(outputCut)] + outputCut
	failureA := reasonA[:32*1024-len(failureCut)] + failureCut
	failureB := reasonB[:32*1024-len(failureCut)] + failureCut
	shortA := strings.Repeat("é", 160) + "…"
	for _, tc := range []struct {
		name               string
		answers            []string
		english, cancelled string
	}{
		{"mixed", []string{finding, blocked + reasonB}, overlap + "\n\n" + report + "\n\n" + second + "\nReview failed: " + failureB, ""},
		{"findings", []string{finding}, report, ""},
		{"blocked", []string{blocked + reasonA}, first + ": " + failureA, first + ": " + shortA},
		{"bothBlocked", []string{blocked + reasonA, blocked + reasonB}, first + ": " + failureA + "; " + second + ": " + failureB, first + ": " + shortA + "; " + second + ": missing index"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{}, "review", len(tc.answers))
			driver.DeltaCaptured([]core.RepoDelta{groupCRepoDelta("/app")})
			commands := driver.AwaitedCommands()
			if len(commands) != len(tc.answers) {
				t.Fatalf("commands: %v", commands)
			}
			for i, cmd := range commands {
				driver.RoleTurnCompleted(cmd[1], []string{"alpha", "beta"}[i], tc.answers[i])
			}
			v := driver.LastVerdict()
			view := (&ReviewSlot{Driver: driver}).View("parent", "review")
			text := func(v core.ReviewVerdict) string {
				if tc.cancelled != "" {
					return v.(core.ReviewVerdictFailed).Reason
				}
				return v.(core.ReviewVerdictFindings).Synthesis
			}
			t.Run("English", func(t *testing.T) {
				for source, got := range map[string]string{"driver": text(v), "API": text(core.ReviewVerdictIn(v, l10n.Localizer{})), "slot": view.Verdict.Text} {
					if got != tc.english {
						t.Errorf("%s: English verdict changed (%d bytes, want %d)", source, len(got), len(tc.english))
					}
				}
			})
			for _, lang := range []l10n.Language{"fr", "es"} {
				t.Run(string(lang), func(t *testing.T) {
					l := l10n.For(lang)
					// The finished API words each role. The open view words the whole group.
					var reports []string
					for _, role := range driver.Snapshot().Roles {
						switch result := core.ReviewVerdictIn(role.Outcome, l).(type) {
						case core.ReviewVerdictFindings:
							reports = append(reports, result.Synthesis)
						case core.ReviewVerdictFailed:
							reports = append(reports, result.Reason)
						default:
							t.Fatalf("unexpected role outcome %T", result)
						}
					}
					for source, got := range map[string]string{"API": strings.Join(reports, "\n"), "slot": view.In(l).Verdict.Text} {
						for _, leak := range []string{"Reviewer 1", "Reviewer 2", "Review failed:", "Independent reviewer reports may overlap.", "Check each finding against the source.", "review output truncated", "review failure truncated"} {
							if strings.Contains(got, leak) {
								t.Errorf("%s retained English %q", source, leak)
							}
						}
						for i, answer := range tc.answers {
							body := strings.TrimPrefix(answer, blocked)
							if !strings.Contains(got, body[:1000]) || !strings.Contains(got, []string{"alpha", "beta"}[i]) {
								t.Errorf("%s lost reviewer %d text or session", source, i+1)
							}
						}
					}
				})
			}
			if tc.cancelled != "" {
				t.Run("cancelled", func(t *testing.T) {
					notice, ok := ResolutionNotice(core.TurnReviewPhaseResolved{Resolution: core.ResolutionCancelled}, v)
					if !ok || notice.English() != "Review failed: "+tc.cancelled+". The change stays unreviewed" {
						t.Errorf("unexpected English notice %.500q", notice.English())
					}
					fr := notice.In(l10n.For("fr"))
					if !strings.Contains(fr, shortA) || strings.Contains(fr, "trace") || strings.Contains(fr, "review failure truncated") || (len(tc.answers) == 2 && !strings.Contains(fr, "missing index")) {
						t.Errorf("unexpected French notice %.500q", fr)
					}
				})
			}
		})
	}
}
