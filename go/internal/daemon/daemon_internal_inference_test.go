package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestInternalInferenceNoticeNamesProfileModelAndDifferentAccount(t *testing.T) {
	record := core.InternalInferenceUsage{
		Purpose: core.InternalUseGuardian, ProfileID: "muse", Model: "muse-ember-1.1",
	}
	words := internalInferenceNoticeFor(record, "opencode", true)
	text := words.English()
	for _, want := range []string{"Permission Guardian", "muse", "opencode", "muse-ember-1.1", "not this session's"} {
		if !strings.Contains(text, want) {
			t.Fatalf("notice %q lacks %q", text, want)
		}
	}
	same := internalInferenceNoticeFor(record, "muse", true).English()
	if strings.Contains(same, "not this session's") || !strings.Contains(same, "muse-ember-1.1") {
		t.Fatalf("same-account notice = %q", same)
	}
	handoff := internalInferenceNoticeFor(core.InternalInferenceUsage{
		Purpose: core.InternalUseCompaction, ProfileID: "dsh", Model: "deepseek-flash",
	}, "opencode", true).English()
	if !strings.Contains(handoff, "handoff summaries") || !strings.Contains(handoff, "deepseek-flash") {
		t.Fatalf("handoff notice = %q", handoff)
	}
}
