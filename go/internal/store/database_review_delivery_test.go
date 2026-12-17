package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDeliverReviewVerdictAtomicAndRouting(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		child, handback, fail, legacyWkr bool
	}{
		{name: "lead"}, {name: "lead on legacy worker", legacyWkr: true}, {name: "handback", child: true, handback: true}, {name: "child without handback", child: true}, {name: "rollback", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "review.sqlite")
			for _, id := range []string{"lead", "parent"} {
				r := session(id, "project")
				if err := SaveSessionTo(path, &r); err != nil {
					t.Fatal(err)
				}
			}
			conn, err := openWritable(path)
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
				if _, err = conn.Exec("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('lead','parent','task',$1)", string(data)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.fail {
				if _, err = conn.Exec(`CREATE FUNCTION fail_review_delivery() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected failure'; END $$;
CREATE TRIGGER fail_review_delivery BEFORE INSERT ON turn_review_state FOR EACH ROW EXECUTE FUNCTION fail_review_delivery()`); err != nil {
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
			result, err := deliverReviewVerdictWith(conn, "lead", "three", &state, core.FinishedReviewResolutionCompleted, []core.MailboxEvent{event}, !tc.legacyWkr, nil)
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
			if result.changed {
				t.Fatalf("cards changed %v", result.changed)
			}
			var n int
			if err = conn.QueryRow("SELECT count(*) FROM decision_cards").Scan(&n); err != nil || n != 0 {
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
			if !tc.child && !tc.legacyWkr {
				wantTarget = core.ReviewCheckinTargetCard
			}
			if tc.handback {
				wantTarget = core.ReviewCheckinTargetParent
			}
			if evidence.Checkin == nil || *evidence.Checkin != wantTarget || len(evidence.CheckinDecisionIDs) != 0 {
				t.Fatalf("evidence %#v", evidence)
			}
			saved, err := turnReviewStateIn(path, "lead")
			if err != nil {
				t.Fatal(err)
			}
			chain := saved.ReviewChains["/repo"]
			if chain.CheckinTarget == nil || *chain.CheckinTarget != wantTarget || chain.CheckinDecisionID != nil {
				t.Fatalf("stored gate metadata: %#v", chain)
			}
			if wantTarget == core.ReviewCheckinTargetCard {
				cleared, err := commitSupervisorCheckinWith(conn, "lead", &saved)
				if err != nil || len(cleared) != 0 {
					t.Fatalf("card gate cleared by chat: %v %v", cleared, err)
				}
			}
			rendered := core.RenderMailboxEvent(&out)
			if wantTarget == core.ReviewCheckinTargetUser {
				if strings.Contains(rendered, "handback") || strings.Contains(rendered, "propose_decision") || !strings.Contains(rendered, "end your turn") {
					t.Fatalf("incorrect direct-reply verdict: %s", rendered)
				}
				cleared, err := commitSupervisorCheckinWith(conn, "lead", &saved)
				if err != nil || len(cleared) != 1 || cleared[0] != "/repo" {
					t.Fatalf("direct reply did not clear: %v %v", cleared, err)
				}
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
	conn, err := openWritable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/card", "/legacy"}, id)
	}
	card, err := makeReviewCheckinCard(conn, "lead", "three", "/card", 3, "finding")
	if err != nil {
		t.Fatal(err)
	}
	// Delivery commits the card and its gate metadata together.
	chain := state.ReviewChains["/card"]
	chain.CheckinDecisionID = &card.DecisionID
	state.ReviewChains["/card"] = chain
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

func TestSupervisorCheckinIgnoresLeftoverCardFromOlderChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	conn, err := openWritable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	card, err := makeReviewCheckinCard(conn, "lead", "old", "/repo", 3, "old findings")
	if err != nil {
		t.Fatal(err)
	}
	var state core.TurnReviewState
	for _, id := range []string{"new-one", "new-two", "new-three"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	cleared, err := commitSupervisorCheckinWith(conn, "lead", &state)
	if err != nil || len(cleared) != 1 || cleared[0] != "/repo" {
		t.Fatalf("cardless gate not cleared: %v %v", cleared, err)
	}
	saved, err := turnReviewStateIn(path, "lead")
	if err != nil || len(saved.ArmedRoots([]string{"/repo"})) != 0 {
		t.Fatalf("gate still armed: %#v %v", saved, err)
	}
	card, err = readDecision(conn, "lead", card.DecisionID)
	if err != nil || card.Status != core.DecisionCardStatusOpen {
		t.Fatalf("leftover card changed: %#v %v", card, err)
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
			conn, err := openWritable(path)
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
				_, err = conn.Exec("UPDATE mailbox_outbox SET accepted_at='2026-01-01T00:00:00Z' WHERE event_key=$1", event.Key)
			case "leased":
				_, err = conn.Exec("INSERT INTO mailbox_delivery_attempts(event_key,attempt_id,command_id) VALUES ($1,'attempt','command')", event.Key)
			case "projected":
				_, err = conn.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,carrier_command_id,updated_at_ms) VALUES ('lead',$1,'command',1)", event.Key)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = deliverReviewVerdictWith(conn, "lead", reviewID, &candidate, core.FinishedReviewResolutionCompleted, []core.MailboxEvent{event}, true, nil); err != nil {
				t.Fatal(err)
			}
			var stored string
			if err = conn.QueryRow("SELECT event_json FROM mailbox_outbox WHERE event_key=$1", event.Key).Scan(&stored); err != nil {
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

func TestReviewVerdictArmsWithoutCreatingCardAtEveryCheckin(t *testing.T) {
	for _, round := range []uint32{3, 5, 6, 7, 9} {
		t.Run(fmt.Sprint(round), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "review.sqlite")
			record := session("lead", "project")
			if err := SaveSessionTo(path, &record); err != nil {
				t.Fatal(err)
			}
			conn, err := openWritable(path)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			target := core.ReviewCheckinTargetUser
			var state core.TurnReviewState
			if round == 6 {
				state.ReviewChains = map[string]core.ReviewChainState{"/repo": {Round: 6, CheckedInRound: 3}}
			} else {
				for i := uint32(1); i <= round; i++ {
					state.RecordSupervisorCheckin()
					state.RecordFindingsRound([]string{"/repo"}, fmt.Sprint(i))
				}
			}
			verdict := core.ReviewVerdictFindings{Synthesis: "finding", Evidence: core.ReviewPassEvidence{ChainRound: &round, Checkin: &target}}
			event := core.MailboxEvent{Key: "verdict", Source: "review", Wake: true, Body: core.MailboxEventBodyReviewVerdict{ReviewID: "review", Repository: "/repo", Verdict: verdict}}
			result, err := deliverReviewVerdictWith(conn, "lead", "review", &state, core.FinishedReviewResolutionCompleted, []core.MailboxEvent{event}, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			chain := result.chains["/repo"]
			if !chain.IsArmed() || chain.CheckinDecisionID != nil || chain.CheckinTarget == nil || *chain.CheckinTarget != core.ReviewCheckinTargetCard || result.changed {
				t.Fatalf("gate: %#v", chain)
			}
			var count int
			if err = conn.QueryRow("SELECT count(*) FROM decision_cards").Scan(&count); err != nil || count != 0 {
				t.Fatalf("cards: %d %v", count, err)
			}
		})
	}
}

func TestReplayedLegacyVerdictPreservesCurrentCardGate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	record := session("lead", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	conn, err := openWritable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	legacyTarget, cardTarget, round := core.ReviewCheckinTargetUser, core.ReviewCheckinTargetCard, uint32(3)
	verdict := core.ReviewVerdictFindings{Synthesis: "finding", Evidence: core.ReviewPassEvidence{ChainRound: &round, Checkin: &legacyTarget}}
	event := core.MailboxEvent{Key: "existing", Source: "review", Wake: true, Body: core.MailboxEventBodyReviewVerdict{ReviewID: "review", Repository: "/repo", Verdict: verdict}}
	encoded, err := core.SerdeJSON(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EnqueueMailboxEventWith(conn, event.Key, "lead", string(encoded), true, false); err != nil {
		t.Fatal(err)
	}
	id := "dec_replacement"
	state := core.TurnReviewState{ReviewChains: map[string]core.ReviewChainState{"/repo": {Round: 3, CheckinTarget: &cardTarget, CheckinDecisionID: &id}}}
	if _, err := deliverReviewVerdictWith(conn, "lead", "review", &state, core.FinishedReviewResolutionCompleted, []core.MailboxEvent{event}, true, nil); err != nil {
		t.Fatal(err)
	}
	saved, err := turnReviewStateIn(path, "lead")
	if err != nil {
		t.Fatal(err)
	}
	chain := saved.ReviewChains["/repo"]
	if chain.CheckinTarget == nil || *chain.CheckinTarget != cardTarget || chain.CheckinDecisionID == nil || *chain.CheckinDecisionID != id {
		t.Fatalf("lost current gate: %#v", chain)
	}
}

func TestReviewRunsAtomicDeliveryAndOverrideRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	record := session("lead", "project")
	schemaTestMust(t, SaveSessionTo(path, &record))
	conn, err := openWritable(path)
	schemaTestMust(t, err)
	defer conn.Close()
	var state core.TurnReviewState
	for _, id := range []string{"1", "2", "3"} {
		state.RecordFindingsRound([]string{"a", "b"}, id)
	}
	runs := []core.ReviewRunRecord{{Root: "a", ChainRound: 3, ChangedLines: 13, Verdict: "findings", Complete: true}, {Root: "b", ChainRound: 3, Verdict: "findings", Complete: true}}
	deliver := func() error {
		_, err := deliverReviewVerdictWith(conn, "lead", "3", &state, core.FinishedReviewResolutionCompleted, nil, true, runs)
		return err
	}
	schemaTestExec(t, conn, `CREATE FUNCTION fail_runs() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$;
CREATE TRIGGER fail_runs BEFORE INSERT ON review_runs FOR EACH ROW WHEN (NEW.root='b') EXECUTE FUNCTION fail_runs()`)
	if err := deliver(); err == nil || schemaTestInt(t, conn, "SELECT count(*) FROM review_runs") != 0 {
		t.Fatal("partial delivery")
	}
	schemaTestExec(t, conn, "DROP TRIGGER fail_runs ON review_runs")
	schemaTestMust(t, deliver())
	runs[0].ChangedLines = 0
	schemaTestMust(t, deliver())
	update := &core.ReviewRunOverrideUpdate{ReviewID: "3", Roots: []string{"a", "legacy"}, OverrideCount: 2}
	save := func() error { return saveTurnReviewStateInWith(path, "lead", &state, nil, nil, update) }
	schemaTestExec(t, conn, `CREATE FUNCTION fail_save() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$;
CREATE TRIGGER fail_save BEFORE INSERT ON turn_review_state FOR EACH ROW EXECUTE FUNCTION fail_save()`)
	if err := save(); err == nil || schemaTestInt(t, conn, "SELECT count(overridden_at_ms) FROM review_runs") != 0 {
		t.Fatal("partial override")
	}
	schemaTestExec(t, conn, "DROP TRIGGER fail_save ON turn_review_state")
	schemaTestMust(t, save())
	update.OverrideCount = 4
	schemaTestMust(t, save())
	if schemaTestInt(t, conn, `SELECT count(*) FROM review_runs WHERE chain_round=3 AND checkin_armed=1 AND complete=1 AND
 ((root='a' AND changed_lines=13 AND override_count=2 AND overridden_at_ms IS NOT NULL) OR
 (root='b' AND override_count=0 AND overridden_at_ms IS NULL))`) != 2 {
		t.Fatal("lost original facts or marked superseded root")
	}
	schemaTestExec(t, conn, "DELETE FROM sessions WHERE session_id='lead'")
	if schemaTestInt(t, conn, "SELECT count(*) FROM review_runs") != 0 {
		t.Fatal("orphan records")
	}
}
