package store

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDeliverReviewVerdictAtomicAndRouting(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		child, handback, fail bool
	}{
		{name: "lead"}, {name: "handback", child: true, handback: true}, {name: "child without handback", child: true}, {name: "rollback", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "review.sqlite")
			for _, id := range []string{"lead", "parent"} {
				r := session(id, "project")
				if err := SaveSessionTo(path, &r); err != nil {
					t.Fatal(err)
				}
			}
			conn, err := open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err = conn.Exec("UPDATE sessions SET state='running' WHERE session_id='lead'"); err != nil {
				t.Fatal(err)
			}
			if tc.child {
				record := core.SubagentRecord{Kind: core.SubagentKindWorker, ChildSessionID: "lead", ParentSessionID: "parent", TaskName: "task", ProfileID: "test", RequestKey: "task", HandbackTool: tc.handback}
				data, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = conn.Exec("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('lead','parent','task',?1)", string(data)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.fail {
				if _, err = conn.Exec(`CREATE TRIGGER fail_review_delivery BEFORE INSERT ON turn_review_state BEGIN SELECT RAISE(ABORT,'injected failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			var state core.TurnReviewState
			for _, id := range []string{"one", "two", "three"} {
				state.RecordFindingsRound([]string{"/repo"}, id)
			}
			round := uint32(3)
			target := core.ReviewCheckinTargetUser
			verdict := core.ReviewVerdictFindings{Synthesis: "finding", Evidence: core.ReviewPassEvidence{ChainRound: &round, Checkin: &target}}
			event := core.MailboxEvent{Key: "test-verdict", Source: "review", Wake: true, Body: core.MailboxEventBodyReviewVerdict{ReviewID: "three", Repository: "/repo", Verdict: verdict}}
			result, err := deliverReviewVerdictWith(conn, "lead", "three", &state, core.FinishedReviewResolutionCompleted, []core.MailboxEvent{event}, nil)
			if tc.fail {
				if err == nil {
					t.Fatal("expected delivery failure")
				}
				for _, table := range []string{"decision_cards", "mailbox_outbox", "turn_review_state"} {
					var n int
					if err := conn.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
						t.Fatalf("%s leaked rows: %d %v", table, n, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.changed != !tc.child {
				t.Fatalf("cards changed %v", result.changed)
			}
			var n int
			if err = conn.QueryRow("SELECT count(*) FROM decision_cards").Scan(&n); err != nil || (n == 1) != !tc.child {
				t.Fatalf("card count %d: %v", n, err)
			}
			var chains, encoded string
			if err = conn.QueryRow("SELECT review_chains FROM turn_review_state WHERE session_id='lead'").Scan(&chains); err != nil || !strings.Contains(chains, `"round":3`) {
				t.Fatalf("review state %s: %v", chains, err)
			}
			if err = conn.QueryRow("SELECT event_json FROM mailbox_outbox WHERE event_key='test-verdict'").Scan(&encoded); err != nil {
				t.Fatal(err)
			}
			var out core.MailboxEvent
			if err = json.Unmarshal([]byte(encoded), &out); err != nil {
				t.Fatal(err)
			}
			body := out.Body.(core.MailboxEventBodyReviewVerdict)
			evidence := body.Verdict.(core.ReviewVerdictFindings).Evidence
			wantTarget := core.ReviewCheckinTargetUser
			if tc.handback {
				wantTarget = core.ReviewCheckinTargetParent
			}
			if evidence.Checkin == nil || *evidence.Checkin != wantTarget || (len(evidence.CheckinDecisionIDs) != 0) != !tc.child {
				t.Fatalf("evidence %#v", evidence)
			}
			saved, err := turnReviewStateIn(path, "lead")
			if err != nil {
				t.Fatal(err)
			}
			chain := saved.ReviewChains["/repo"]
			if chain.CheckinTarget == nil || *chain.CheckinTarget != wantTarget || (chain.CheckinDecisionID != nil) != !tc.child {
				t.Fatalf("stored gate metadata: %#v", chain)
			}
			if !tc.child {
				cleared, err := commitSupervisorCheckinWith(conn, "lead", &saved)
				if err != nil || len(cleared) != 0 {
					t.Fatalf("fresh card gate cleared by chat: %v %v", cleared, err)
				}
			}
			rendered := core.RenderMailboxEvent(&out)
			if tc.child && !tc.handback && (strings.Contains(rendered, "handback") || strings.Contains(rendered, "append_decision_context")) {
				t.Fatalf("unavailable tools in verdict: %s", rendered)
			}
		})
	}
}

func TestSupervisorCheckinSkipsOpenCardRoots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/card", "/legacy"}, id)
	}
	card, err := upsertReviewCheckinCardWith(conn, "lead", "three", "/card", 3, "finding")
	if err != nil {
		t.Fatal(err)
	}
	// Even if actor metadata is stale, the durable open card owns the gate.
	roots, err := commitSupervisorCheckinWith(conn, "lead", &state)
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 1 || roots[0] != "/legacy" {
		t.Fatalf("cleared %v", roots)
	}
	saved, err := turnReviewStateIn(path, "lead")
	if err != nil || len(saved.ArmedRoots([]string{"/card"})) != 1 || len(saved.ArmedRoots([]string{"/legacy"})) != 0 {
		t.Fatalf("state %#v %v", saved, err)
	}
	card, err = readDecision(conn, "lead", card.DecisionID)
	if err != nil || card.Status != core.DecisionCardStatusOpen {
		t.Fatalf("card %#v %v", card, err)
	}
}

func TestSaveTurnReviewStateAndWithdrawAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	if err := saveTurnReviewStateWith(conn, "lead", &state); err != nil {
		t.Fatal(err)
	}
	card, err := upsertReviewCheckinCardWith(conn, "lead", "three", "/repo", 3, "finding")
	if err != nil {
		t.Fatal(err)
	}
	state.AdvanceReviewBases([]string{"/repo"})
	if _, err = conn.Exec(`CREATE TRIGGER fail_card_withdraw BEFORE UPDATE ON decision_cards WHEN NEW.status='withdrawn' BEGIN SELECT RAISE(ABORT,'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = saveTurnReviewStateAndWithdrawCardsWith(conn, "lead", &state, []string{"/repo"}); err == nil {
		t.Fatal("expected rollback")
	}
	saved, err := turnReviewStateIn(path, "lead")
	if err != nil || len(saved.ArmedRoots([]string{"/repo"})) != 1 {
		t.Fatalf("state not rolled back: %#v %v", saved, err)
	}
	got, err := readDecision(conn, "lead", card.DecisionID)
	if err != nil || got.Status != core.DecisionCardStatusOpen {
		t.Fatalf("card not rolled back: %#v %v", got, err)
	}
	if _, err = conn.Exec("DROP TRIGGER fail_card_withdraw"); err != nil {
		t.Fatal(err)
	}
	if n, err := saveTurnReviewStateAndWithdrawCardsWith(conn, "lead", &state, []string{"/repo"}); err != nil || n != 1 {
		t.Fatalf("commit %d %v", n, err)
	}
	saved, err = turnReviewStateIn(path, "lead")
	if err != nil || len(saved.ArmedRoots([]string{"/repo"})) != 0 {
		t.Fatalf("state not cleared: %#v %v", saved, err)
	}
	got, err = readDecision(conn, "lead", card.DecisionID)
	if err != nil || got.Status != core.DecisionCardStatusWithdrawn {
		t.Fatalf("card not withdrawn: %#v %v", got, err)
	}
}

func TestDeliverReviewVerdictReconcilesLegacyOutbox(t *testing.T) {
	for _, mode := range []string{"pending", "accepted", "leased", "projected"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db.sqlite")
			r := session("lead", "project")
			if err := SaveSessionTo(path, &r); err != nil {
				t.Fatal(err)
			}
			conn, err := open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err = conn.Exec("UPDATE sessions SET state='running' WHERE session_id='lead'"); err != nil {
				t.Fatal(err)
			}
			reviewID := "three"
			prior := core.TurnReviewState{OpenReviews: []core.OpenReview{{Active: &reviewID}}}
			for _, id := range []string{"one", "two"} {
				prior.RecordFindingsRound([]string{"/repo"}, id)
			}
			if err = saveTurnReviewStateWith(conn, "lead", &prior); err != nil {
				t.Fatal(err)
			}
			candidate := prior
			candidate.OpenReviews = nil
			candidate.RecordFindingsRound([]string{"/repo"}, reviewID)
			round, target := uint32(3), core.ReviewCheckinTargetUser
			verdict := core.ReviewVerdictFindings{Synthesis: "finding", Evidence: core.ReviewPassEvidence{ChainRound: &round, Checkin: &target}}
			event := core.MailboxEvent{Key: "push-review:lead:three:/repo", Source: "review", Wake: true, Body: core.MailboxEventBodyReviewVerdict{ReviewID: reviewID, Repository: "/repo", Verdict: verdict}}
			encoded, err := core.SerdeJSON(event)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = EnqueueMailboxEventWith(conn, event.Key, "lead", string(encoded), true, false); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "accepted":
				_, err = conn.Exec("UPDATE mailbox_outbox SET accepted_at='2026-01-01T00:00:00Z' WHERE event_key=?1", event.Key)
			case "leased":
				_, err = conn.Exec("INSERT INTO mailbox_delivery_attempts(event_key,attempt_id,command_id) VALUES (?1,'attempt','command')", event.Key)
			case "projected":
				_, err = conn.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,carrier_command_id,updated_at_ms) VALUES ('lead',?1,'command',1)", event.Key)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = deliverReviewVerdictWith(conn, "lead", reviewID, &candidate, core.FinishedReviewResolutionCompleted, []core.MailboxEvent{event}, nil); err != nil {
				t.Fatal(err)
			}
			var stored string
			if err = conn.QueryRow("SELECT event_json FROM mailbox_outbox WHERE event_key=?1", event.Key).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != string(encoded) {
				t.Fatalf("%s payload changed: %s", mode, stored)
			}
			saved, err := turnReviewStateIn(path, "lead")
			if err != nil {
				t.Fatal(err)
			}
			chain := saved.ReviewChains["/repo"]
			if !chain.IsArmed() || chain.CheckinDecisionID != nil || len(saved.OpenReviews) != 0 {
				t.Fatalf("review not closed with card gate: %#v", saved)
			}
			var count int
			if err := conn.QueryRow("SELECT count(*) FROM decision_cards").Scan(&count); err != nil || count != 0 {
				t.Fatalf("unexpected cards: %d %v", count, err)
			}
			cleared, err := commitSupervisorCheckinWith(conn, "lead", &saved)
			if err != nil || len(cleared) != 1 || cleared[0] != "/repo" {
				t.Fatalf("legacy chat did not clear: %v %v", cleared, err)
			}

		})
	}
}
