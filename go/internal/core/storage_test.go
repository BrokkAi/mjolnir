// Port of the declined_findings_tests in mj-core/src/storage.rs.

package core

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func storageEntry(finding, reason string) ReviewOverride {
	return ReviewOverride{Finding: finding, Reason: reason}
}

func TestReviewChainDeduplicatesRetriesAndRearmsAfterCheckin(t *testing.T) {
	var state TurnReviewState
	a, b := "/a", "/b"
	for _, id := range []string{"1", "1", "2", "3"} {
		state.RecordFindingsRound([]string{a}, id)
	}
	state.RecordFindingsRound([]string{b}, "1")
	if got, want := state.ArmedRoots([]string{a, b}), []ArmedReviewRoot{{Root: a, Round: 3}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("armed %v, want %v", got, want)
	}
	if !state.RecordSupervisorCheckin() {
		t.Fatal("the armed chain did not check in")
	}
	if state.RecordSupervisorCheckin() {
		t.Fatal("a chain checked in twice")
	}
	for _, id := range []string{"4", "5", "6"} {
		state.RecordFindingsRound([]string{a}, id)
	}
	if got, want := state.ArmedRoots([]string{a, b}), []ArmedReviewRoot{{Root: a, Round: 6}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("armed %v, want %v", got, want)
	}
	if state.RecordRootCheckin(a, 3) || len(state.ArmedRoots([]string{a})) != 1 {
		t.Fatal("stale round 3 check-in disarmed round 6")
	}
	if !state.RecordRootCheckin(a, 6) || len(state.ArmedRoots([]string{a})) != 0 {
		t.Fatal("round 6 check-in did not disarm its root")
	}
	state.AdvanceReviewBases([]string{a})
	if got := state.ArmedRoots([]string{a, b}); len(got) != 0 {
		t.Fatalf("armed after the base moved: %v", got)
	}
	if round := state.ReviewChains[b].Round; round != 1 {
		t.Fatalf("the other repository's round = %d", round)
	}
}

// Hard-won: 9ebd246b2: clearing one repository erased other ranges.
func TestABaseMoveStopsCoveringOnlyItsOwnRepository(t *testing.T) {
	var state TurnReviewState
	if err := json.Unmarshal([]byte(`{
		"active": null, "declined_findings": [{"finding": "legacy", "reason": "all repositories"}]
	}`), &state); err != nil {
		t.Fatal(err)
	}
	if !state.DeclinedFindings[0].Covers("/b") {
		t.Fatal("an unscoped entry covers every repository")
	}
	state.DeclineFindings([]ReviewOverride{storageEntry("scoped", "both")}, []string{"/a", "/b"})
	state.DeclineFindings([]ReviewOverride{storageEntry("scoped", "both")}, []string{"/a", "/b"})
	if len(state.DeclinedFindings) != 2 {
		t.Fatalf("a retried override is not duplicated: %d", len(state.DeclinedFindings))
	}
	state.AdvanceReviewBases([]string{"/a"})
	if len(state.DeclinedFindings) != 1 {
		t.Fatalf("an unscoped entry ends at any move: %d", len(state.DeclinedFindings))
	}
	if !slices.Equal(state.DeclinedFindings[0].Repositories, []string{"/b"}) {
		t.Fatalf("repositories %v", state.DeclinedFindings[0].Repositories)
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var restored TurnReviewState
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored, state) {
		t.Fatalf("restored %+v, want %+v", restored, state)
	}
	state.AdvanceReviewBases([]string{"/b"})
	if len(state.DeclinedFindings) != 0 {
		t.Fatalf("left %v", state.DeclinedFindings)
	}
}

func TestTheDeclinedListKeepsTheNewestEntriesWithinItsByteBudget(t *testing.T) {
	var state TurnReviewState
	state.DeclineFindings([]ReviewOverride{storageEntry("first", "kept order")}, nil)
	state.DeclineFindings([]ReviewOverride{storageEntry("second", "kept order")}, nil)
	if len(state.DeclinedFindings) != 2 {
		t.Fatalf("within budget nothing goes: %d", len(state.DeclinedFindings))
	}

	half := DeclinedFindingsBytes/2 - 2
	state.DeclineFindings([]ReviewOverride{
		storageEntry(strings.Repeat("a", half), "x"),
		storageEntry(strings.Repeat("b", half), "y"),
	}, nil)
	var kept []byte
	size := 0
	for _, entry := range state.DeclinedFindings {
		kept = append(kept, entry.Finding[0])
		size += len(entry.Finding) + len(entry.Reason)
	}
	if string(kept) != "ab" {
		t.Fatalf("the oldest entries are dropped first: %q", kept)
	}
	if size > DeclinedFindingsBytes {
		t.Fatalf("size %d", size)
	}
}

func TestReviewChainSupervisorCheckinSkipsCardBackedRoots(t *testing.T) {
	var state TurnReviewState
	for _, id := range []string{"1", "2", "3"} {
		state.RecordFindingsRound([]string{"/card", "/legacy", "/parent", "/direct"}, id)
	}
	card := "dec_review_test"
	user := ReviewCheckinTargetUser
	parent := ReviewCheckinTargetParent
	for root, target := range map[string]*ReviewCheckinTarget{"/card": &user, "/parent": &parent, "/direct": &user} {
		chain := state.ReviewChains[root]
		chain.CheckinTarget = target
		if root == "/card" {
			chain.CheckinDecisionID = &card
		}
		state.ReviewChains[root] = chain
	}
	roots := state.RecordSupervisorCheckinRoots()
	if !reflect.DeepEqual(roots, []string{"/direct", "/legacy", "/parent"}) {
		t.Fatalf("cleared: %v", roots)
	}
	if len(state.ArmedRoots([]string{"/card"})) != 1 {
		t.Fatal("chat cleared card gate")
	}
	if !state.RecordRootCheckin("/card", 3) || state.ReviewChains["/card"].CheckinDecisionID != nil || state.ReviewChains["/card"].CheckinTarget != nil {
		t.Fatal("answer did not clear gate metadata")
	}
}

func TestReviewChainHeadsRoundTripAndRecordOnlyTheLatestReview(t *testing.T) {
	var legacy TurnReviewState
	if err := json.Unmarshal([]byte(`{
		"declined_findings": [],
		"review_chains": {"/a": {"round": 1, "checked_in_round": 0}}
	}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if head := legacy.ReviewChains["/a"].LastHeadCommit; head != nil {
		t.Fatalf("a row saved before heads has none, got %q", *head)
	}
	encoded, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "last_head_commit") {
		t.Fatalf("a nil head is omitted: %s", encoded)
	}

	reviewID := "review-1"
	legacy.RecordFindingsRound([]string{"/a"}, reviewID)
	legacy.RecordChainHeads(map[string]string{"/a": "aaaa111", "/b": "bbbb222"}, &reviewID)
	chain := legacy.ReviewChains["/a"]
	if chain.LastHeadCommit == nil || *chain.LastHeadCommit != "aaaa111" {
		t.Fatalf("the matching review records its head: %+v", chain)
	}
	if _, tracked := legacy.ReviewChains["/b"]; tracked {
		t.Fatal("a root without a chain gains none")
	}
	encoded, err = json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var restored TurnReviewState
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if head := restored.ReviewChains["/a"].LastHeadCommit; head == nil || *head != "aaaa111" {
		t.Fatalf("the head survives a round trip: %s", encoded)
	}

	// An already superseded replay leaves the newer round's head alone.
	other := "review-2"
	legacy.RecordChainHeads(map[string]string{"/a": "stale999"}, &other)
	if got := *legacy.ReviewChains["/a"].LastHeadCommit; got != "aaaa111" {
		t.Fatalf("a superseded replay recorded %q", got)
	}
	// An override recaptures a same-tree amend without a review id and may
	// always refresh the head.
	legacy.RecordChainHeads(map[string]string{"/a": "cccc333"}, nil)
	if got := *legacy.ReviewChains["/a"].LastHeadCommit; got != "cccc333" {
		t.Fatalf("an override recorded %q", got)
	}
	// An empty head is not a landing candidate.
	legacy.RecordChainHeads(map[string]string{"/a": ""}, nil)
	if got := *legacy.ReviewChains["/a"].LastHeadCommit; got != "cccc333" {
		t.Fatalf("an empty head replaced the commit with %q", got)
	}
}

func TestSupervisorCheckinKeepsCardTargetPaused(t *testing.T) {
	card, user, parent := ReviewCheckinTargetCard, ReviewCheckinTargetUser, ReviewCheckinTargetParent
	state := TurnReviewState{ReviewChains: map[string]ReviewChainState{
		"/card":   {Round: 3, CheckinTarget: &card},
		"/user":   {Round: 3, CheckinTarget: &user},
		"/parent": {Round: 3, CheckinTarget: &parent},
		"/legacy": {Round: 3},
	}}
	roots := state.RecordSupervisorCheckinRoots()
	if len(roots) != 3 {
		t.Fatalf("cleared roots: %v", roots)
	}
	chain := state.ReviewChains["/card"]
	if !chain.IsArmed() {
		t.Fatal("card gate cleared")
	}
	if state.ClearSupervisorRoots([]string{"/card"}) {
		t.Fatal("replayed reply cleared card gate")
	}
	for _, root := range []string{"/user", "/parent", "/legacy"} {
		chain := state.ReviewChains[root]
		if chain.IsArmed() {
			t.Fatalf("%s stayed paused", root)
		}
	}
}
