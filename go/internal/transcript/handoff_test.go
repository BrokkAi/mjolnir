// Port of the tests in mj-transcript/src/handoff.rs.

package transcript

import "testing"

func TestParseHandoffAcceptsTheLegacyModelOpening(t *testing.T) {
	text := "You are continuing a coding session previously run by another ACP harness. " +
		"The restored workspace is authoritative. Use the historical state below for " +
		"continuity, and do not repeat completed work unless verification requires it.\n\n" +
		"Previous work\n\n<retained_recent_context>\nrecent work</retained_recent_context>" +
		"\n\n<mj_handoff_state>{\"version\":1,\"through_position\":7," +
		"\"prefix_sha256\":\"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"}" +
		"</mj_handoff_state>"
	state, ok := ParseHandoff(text)
	if !ok {
		t.Fatal("the legacy opening was not parsed")
	}
	if state.ThroughPosition != 7 {
		t.Fatalf("through position %d", state.ThroughPosition)
	}
	if want := "Previous work\n\n<retained_recent_context>\nrecent work</retained_recent_context>"; state.Summary != want {
		t.Fatalf("summary %q", state.Summary)
	}
}
