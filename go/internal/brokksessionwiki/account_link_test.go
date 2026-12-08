// Port of the tests in brokk-sessionwiki 0.34.30 src/account_link.rs.

package brokksessionwiki

import (
	"slices"
	"testing"
	"time"
)

func accountEvent(ts int64, tool, account string) switchEvent {
	return switchEvent{ts: ts, tool: tool, account: account, action: "use"}
}

// at is `DateTime::from_timestamp(ts, 0).to_rfc3339()`.
func accountAt(ts int64) *string {
	text := time.Unix(ts, 0).UTC().Format("2006-01-02T15:04:05") + "+00:00"
	return &text
}

func accountServe(ts int64, tool, account string) switchEvent {
	event := accountEvent(ts, tool, account)
	event.action = "serve"
	return event
}

func accountDerefOr(value *string, fallback string) string {
	if value == nil {
		return fallback
	}
	return *value
}

func TestTheParserKeepsServeLines(t *testing.T) {
	// Real lines from the timeline this was found on.
	text := `{"ts":1787186784,"tool":"claude-code","account":"rnd","action":"serve"}` + "\n" +
		`{"ts":1784504808,"tool":"codex","account":"codex","action":"use"}` + "\n" +
		`{"ts":1788488191,"tool":"codex","account":"work","action":"serve","by":"swapdex"}` + "\n" +
		`{"ts":1,"tool":"codex","account":"legacy"}` + "\n" +
		`{"ts":3,"tool":"codex","account":"","action":"serve-off"}` + "\n" +
		`not json` + "\n" +
		`{"ts":2,"tool":"codex","account":"nope","action":"something-new"}` + "\n" +
		`{"ts":4,"tool":"codex","account":"typed-null","action":null}`
	var kept [][2]string
	for _, event := range parseEvents(text) {
		kept = append(kept, [2]string{event.action, event.account})
	}
	want := [][2]string{
		{"serve", "rnd"},
		{"use", "codex"},
		{"serve", "work"},
		{"use", "legacy"},
		{"serve-off", ""},
	}
	if !slices.Equal(kept, want) {
		t.Fatalf("serve boundaries and legacy uses are kept; unknown actions are not: got %v, want %v", kept, want)
	}
}

func TestServeOffClearsAttributionUntilALaterActivation(t *testing.T) {
	off := switchEvent{ts: 200, tool: "codex", action: "serve-off"}
	events := []switchEvent{accountServe(100, "codex", "payer"), off}
	if got := accountFor(events, "codex", accountAt(250)); got != nil {
		t.Fatalf("serve-off is a state boundary, not an empty account badge: got %q", *got)
	}

	for _, action := range []string{"use", "restore", "serve"} {
		resumed := slices.Clone(events)
		resumed = append(resumed, switchEvent{ts: 300, tool: "codex", account: "home", action: action})
		if got := accountFor(resumed, "codex", accountAt(350)); got == nil || *got != "home" {
			t.Fatalf("a later %s restores attribution: got %v", action, accountDerefOr(got, "<nil>"))
		}
	}
}

func TestEqualTimestampsUseAppendOrder(t *testing.T) {
	events := parseEvents(
		`{"ts":100,"tool":"codex","account":"payer","action":"serve"}` + "\n" +
			`{"ts":100,"tool":"codex","account":"","action":"serve-off"}` + "\n" +
			`{"ts":100,"tool":"codex","account":"home","action":"use"}`)
	if got := accountFor(events[:2], "codex", accountAt(100)); got != nil {
		t.Fatalf("the later appended serve-off wins a timestamp tie: got %q", *got)
	}
	if got := accountFor(events, "codex", accountAt(100)); got == nil || *got != "home" {
		t.Fatalf("a still-later use at the same timestamp wins: got %v", accountDerefOr(got, "<nil>"))
	}
}

func TestAServeIsEvidenceOfWhoWasActive(t *testing.T) {
	// The machine this was found on: claude-code has never been `use`d -
	// switching goes through swapdex's proxy, which writes `serve` - and
	// codex's last `use` is months older than its last serve.
	onlyServes := []switchEvent{accountServe(200, "claude-code", "kong")}
	if got := accountFor(onlyServes, "claude-code", accountAt(300)); got == nil || *got != "kong" {
		t.Fatalf("190 serves naming three accounts is not 'no information': got %v", accountDerefOr(got, "<nil>"))
	}

	staleUse := []switchEvent{accountEvent(100, "codex", "codex"), accountServe(200, "codex", "work")}
	if got := accountFor(staleUse, "codex", accountAt(300)); got == nil || *got != "work" {
		t.Fatalf("the newest evidence wins, not the oldest kind of event: got %v", accountDerefOr(got, "<nil>"))
	}
	// Before any event for that tool, still no badge rather than a guess.
	if got := accountFor(staleUse, "codex", accountAt(50)); got != nil {
		t.Fatalf("got %q", *got)
	}
}

func TestAttributesToTheLastSwitchBeforeStart(t *testing.T) {
	events := []switchEvent{
		accountEvent(100, "codex", "work"),
		accountEvent(200, "codex", "personal"),
		accountEvent(150, "claude-code", "work"),
	}
	// codex session started at t=250 -> personal (the t=200 switch).
	started := accountAt(250)
	if got := accountFor(events, "codex", started); got == nil || *got != "personal" {
		t.Fatalf("got %v", accountDerefOr(got, "<nil>"))
	}
	// claude session at t=250 -> work (its own tool's events only).
	if got := accountFor(events, "claude-code", started); got == nil || *got != "work" {
		t.Fatalf("got %v", accountDerefOr(got, "<nil>"))
	}
	// A session that predates every switch stays unattributed.
	if got := accountFor(events, "codex", accountAt(50)); got != nil {
		t.Fatalf("got %q", *got)
	}
	// Unknown start time -> nil, never a guess.
	if got := accountFor(events, "codex", nil); got != nil {
		t.Fatalf("got %q", *got)
	}
}
