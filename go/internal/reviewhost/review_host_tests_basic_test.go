// Port of the first test of mj-review-host/src/review_host/tests.rs, which is
// in no group of the other test files.

package reviewhost

import "testing"

// I1-14: a review that could not start because a lifecycle operation held
// the session said only "session is reserved for a lifecycle operation".
//
// Hard-won: 8100bee6: the refusal surfaced raw lifecycle error text instead of an actionable message
func TestAReviewThatCannotStartSaysSoInPlainWords(t *testing.T) {
	got := StartRefusalNotice("session is reserved for a lifecycle operation")
	want := "Review did not start: another operation was using the session. " +
		"Commit tracked changes and request review again."
	if got != want {
		t.Fatalf("notice = %q, want %q", got, want)
	}
}
