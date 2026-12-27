package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestUnwrapMCPResultObjectsEnvelopes(t *testing.T) {
	const text = `{\"session_title\":\"Fix auth bug\"}`
	for _, tc := range []struct {
		name  string
		raw   string
		texts []string
	}{
		{"direct object", `{"session_title":"Fix auth bug"}`, nil},
		{"structuredContent", `{"structuredContent":{"session_title":"Fix auth bug"}}`, nil},
		{"content text", `{"content":[{"type":"text","text":"` + text + `"}]}`, nil},
		{"top-level array", `[{"type":"text","text":"` + text + `"}]`, nil},
		{"codex result wrapper", `{"result":{"content":[{"type":"text","text":"` + text + `"}]},"error":null}`, nil},
		{"codex result structuredContent", `{"result":{"structuredContent":{"session_title":"Fix auth bug"}}}`, nil},
		{"text block", "", []string{"  {\"session_title\":\"Fix auth bug\"}\n"}},
		{"text block wrapper", "", []string{`{"result":{"structuredContent":{"session_title":"Fix auth bug"}}}`}},
		{"non-json text then json", "", []string{"queued", `{"session_title":"Fix auth bug"}`}},
	} {
		found := false
		for _, object := range UnwrapMCPResultObjects(json.RawMessage(tc.raw), tc.texts) {
			if object["session_title"] == "Fix auth bug" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: session_title not found", tc.name)
		}
	}
}

func TestUnwrapMCPResultObjectsSkipsOversizedAndPlainText(t *testing.T) {
	big := `{"session_title":"` + strings.Repeat("x", MCPResultMaxBytes) + `"}`
	inner, err := json.Marshal(big)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := `{"content":[{"type":"text","text":` + string(inner) + `}]}`
	if got := UnwrapMCPResultObjects(json.RawMessage(big), []string{big, wrapped}); len(got) != 0 {
		t.Fatalf("oversized payload parsed: %d objects", len(got))
	}
	if got := UnwrapMCPResultText("Message queued"); len(got) != 0 {
		t.Fatalf("plain text parsed: %v", got)
	}
}
