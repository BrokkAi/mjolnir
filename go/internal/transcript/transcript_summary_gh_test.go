package transcript

import (
	"testing"

	acp "github.com/BrokkAi/acp-go/schema/unstable"
)

func TestGHItemArgumentSummary(t *testing.T) {
	for command, want := range map[string]string{
		"gh issue view 42": "gh issue view #42",
		"gh -Ro/r issue edit --title 7 --add-label=tag o/r#42":         "gh issue edit #42",
		"gh pr review --approve -- '12'":                               "gh pr review #12",
		"gh pr review --comment 12":                                    "gh pr review #12",
		"gh pr review -c 12":                                           "gh pr review #12",
		"gh issue close -c 99 42":                                      "gh issue close #42",
		"gh issue close -r completed 42":                               "gh issue close #42",
		"gh pr merge -m 42":                                            "gh pr merge #42",
		"gh pr merge -r 42":                                            "gh pr merge #42",
		"gh pr edit -m v2 42":                                          "gh pr edit #42",
		"gh pr edit -r alice 42":                                       "gh pr edit #42",
		"gh pr edit -a alice 42":                                       "gh pr edit #42",
		"gh pr diff --color 8 --patch https://github.com/o/r/pull/123": "gh pr diff #123",
		"gh issue comment -b42 -R o/r 9":                               "gh issue comment #9",
		"gh issue comment -b \"$msg\" 9":                               "gh issue comment #9",
		"gh pr view --json number,title -q.number 7":                   "gh pr view #7",
		"gh issue list --limit 8":                                      "gh issue list",
		"gh pr create --draft":                                         "gh pr create",
		"gh issue view --limit 8":                                      "gh issue view",
		"gh pr checkout branch 12":                                     "gh pr checkout",
		"gh issue view $number 8":                                      "gh issue view",
		"gh issue view 9223372036854775808":                            "gh issue view",
	} {
		call := newTranscriptTestCall("id", "Bash").kind(acp.ToolKindExecute).rawInput(map[string]any{"command": command}).build()
		if p := ToolCallPresentation(call); p.Summary != want {
			t.Errorf("%s: %q want %q", command, p.Summary, want)
		}
	}
}
