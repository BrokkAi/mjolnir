package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDecisionReplayAndAdmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	for _, id := range []string{"lead", "other"} {
		r := session(id, "project")
		r.State = core.SessionStateRunning
		if err := SaveSessionTo(path, &r); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	input := ProposeDecisionInput{SessionID: "lead", RequestID: "req", Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}}
	out, err := proposeDecisionWith(conn, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = proposeDecisionWith(conn, input); err != nil {
		t.Fatal(err)
	}
	var ordinaryRootNull, ordinaryRoundNull bool
	if err = conn.QueryRow("SELECT review_root IS NULL, review_round IS NULL FROM decision_cards WHERE decision_id=?1", out.Card.DecisionID).Scan(&ordinaryRootNull, &ordinaryRoundNull); err != nil || !ordinaryRootNull || !ordinaryRoundNull {
		t.Fatalf("ordinary review metadata must be NULL: %t %t %v", ordinaryRootNull, ordinaryRoundNull, err)
	}
	input.SessionID = "other"
	if _, err = proposeDecisionWith(conn, input); err == nil {
		t.Fatal("cross session replay accepted")
	}
	appendInput := AppendDecisionContextInput{SessionID: "lead", DecisionID: out.Card.DecisionID, RequestID: "a1", Append: core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "q", Answer: "a"}}}}
	if _, err = appendDecisionContextWith(conn, appendInput); err != nil {
		t.Fatal(err)
	}
	card, err := appendDecisionCard(conn, appendInput)
	if err != nil || len(card.ContextQA) != 1 {
		t.Fatalf("replay: %#v %v", card, err)
	}
	if _, err = conn.Exec("UPDATE sessions SET state='stopped' WHERE session_id='lead'"); err != nil {
		t.Fatal(err)
	}
	reply := RespondDecisionInput{SessionID: "lead", DecisionID: out.Card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "a"}
	if _, err = respondDecisionWith(conn, reply); err == nil || !strings.Contains(err.Error(), "resume") {
		t.Fatalf("admission: %v", err)
	}
	card, err = readDecision(conn, "lead", out.Card.DecisionID)
	if err != nil || card.Status != core.DecisionCardStatusOpen {
		t.Fatalf("rollback: %#v %v", card, err)
	}
	if _, err = conn.Exec("UPDATE sessions SET state='running' WHERE session_id='lead'"); err != nil {
		t.Fatal(err)
	}
	if _, err = respondDecisionWith(conn, reply); err != nil {
		t.Fatal(err)
	}
	answer, err := respondDecisionWith(conn, reply)
	if err != nil || !answer.Duplicate {
		t.Fatalf("response replay: %#v %v", answer, err)
	}
	reply.Note = "different"
	if _, err = respondDecisionWith(conn, reply); err == nil {
		t.Fatal("conflicting reply accepted")
	}
	var count, unpark int
	if err = conn.QueryRow("SELECT count(*), sum(unpark) FROM mailbox_outbox").Scan(&count, &unpark); err != nil || count != 1 || unpark != 1 {
		t.Fatalf("outbox %d, starts a parked session %d, %v", count, unpark, err)
	}
}

func TestDecisionConcurrentResponse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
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
	proposal := ProposeDecisionInput{SessionID: "lead", RequestID: "race", Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}}}}
	card, err := proposeDecisionWith(conn, proposal)
	if err != nil {
		t.Fatal(err)
	}
	type result struct{ err error }
	results := make(chan result, 2)
	for _, choice := range []string{"a", "b"} {
		go func(choice string) {
			other, e := open(path)
			if e != nil {
				results <- result{e}
				return
			}
			defer other.Close()
			_, e = respondDecisionWith(other, RespondDecisionInput{SessionID: "lead", DecisionID: card.Card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: choice})
			results <- result{e}
		}(choice)
	}
	a, b := <-results, <-results
	if (a.err == nil) == (b.err == nil) {
		t.Fatalf("expected one winner: %v %v", a.err, b.err)
	}
	var n int
	if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox").Scan(&n); err != nil || n != 1 {
		t.Fatalf("outbox count %d: %v", n, err)
	}
}

func TestDecisionAwayAndVisibility(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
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
	proposal := ProposeDecisionInput{SessionID: "lead", RequestID: "away", Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}}
	if _, err = proposeDecisionWith(conn, proposal); err != nil {
		t.Fatal(err)
	}
	if _, err = makeReviewCheckinCard(conn, "lead", "review", "/repo", 3, "findings"); err != nil {
		t.Fatal(err)
	}
	if _, err = setWith(conn, true, 0); err != nil {
		t.Fatal(err)
	}
	var body string
	var wake, unpark bool
	if err = conn.QueryRow("SELECT event_json, wake, unpark FROM mailbox_outbox WHERE target_session_id='lead'").Scan(&body, &wake, &unpark); err != nil || !wake || unpark || !strings.Contains(body, "open_cards") || strings.Contains(body, "Review design check-in") {
		t.Fatalf("away notice %s: %v", body, err)
	}
	for _, state := range []string{"lost", "error", "closing"} {
		if _, err = conn.Exec("UPDATE sessions SET state=?1 WHERE session_id='lead'", state); err != nil {
			t.Fatal(err)
		}
		cards, e := loadOpenDecisionCardsWith(conn)
		if e != nil || len(cards) != 0 {
			t.Fatalf("%s: %v %v", state, cards, e)
		}
	}
	if _, err = conn.Exec("UPDATE sessions SET state='stopped' WHERE session_id='lead'"); err != nil {
		t.Fatal(err)
	}
	cards, err := loadOpenDecisionCardsWith(conn)
	if err != nil || len(cards) != 2 {
		t.Fatalf("stopped: %#v %v", cards, err)
	}
}

func TestDecisionSubagentAndAppendSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	for _, id := range []string{"lead", "child"} {
		r := session(id, "project")
		r.State = core.SessionStateRunning
		if err := SaveSessionTo(path, &r); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.Exec("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','lead','child','{}')"); err != nil {
		t.Fatal(err)
	}
	input := ProposeDecisionInput{SessionID: "child", RequestID: "one", Proposal: core.DecisionProposalInput{Headline: "Question", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}}
	if _, err = proposeDecisionWith(conn, input); err == nil {
		t.Fatal("managed child accepted")
	}
	input.SessionID = "lead"
	out, err := proposeDecisionWith(conn, input)
	if err != nil {
		t.Fatal(err)
	}
	evidence := strings.Repeat("x", 128*1024)
	a := AppendDecisionContextInput{SessionID: "lead", DecisionID: out.Card.DecisionID, RequestID: "a", Append: core.DecisionAppendInput{Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: evidence}}}}
	got, err := appendDecisionCard(conn, a)
	schemaTestMust(t, err)
	if len(got.Evidence) != 1 || got.Evidence[0].(core.DecisionEvidenceMarkdown).Text != evidence {
		t.Fatal("lost large evidence append")
	}
}

func TestDecisionMigrationAndCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	fresh, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	var ledger string
	if err = fresh.QueryRow("SELECT group_concat(version, ',') FROM (SELECT version FROM schema_migrations ORDER BY version)").Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	fresh.Close()
	stampSchemaVersion(t, path, 188)
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var migrated string
	if err = conn.QueryRow("SELECT group_concat(version, ',') FROM (SELECT version FROM schema_migrations ORDER BY version)").Scan(&migrated); err != nil || migrated != ledger {
		t.Fatalf("migration ledger differs: %s vs %s: %v", ledger, migrated, err)
	}
	var foreignKeys int
	if err = conn.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign keys %d: %v", foreignKeys, err)
	}
	input := ProposeDecisionInput{SessionID: "lead", RequestID: "cleanup", Proposal: core.DecisionProposalInput{Headline: "Question", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}}
	out, err := proposeDecisionWith(conn, input)
	if err != nil {
		t.Fatal(err)
	}
	appendInput := AppendDecisionContextInput{SessionID: "lead", DecisionID: out.Card.DecisionID, RequestID: "append", Append: core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "q", Answer: "a"}}}}
	if _, err = appendDecisionContextWith(conn, appendInput); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec("UPDATE sessions SET state='destroyed-with-data-loss' WHERE session_id='lead'"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = conn.QueryRow("SELECT (SELECT count(*) FROM decision_cards)+(SELECT count(*) FROM decision_card_appends)").Scan(&count); err != nil || count != 0 {
		t.Fatalf("destroy cleanup %d: %v", count, err)
	}
	if _, err = conn.Exec("UPDATE sessions SET state='running' WHERE session_id='lead'"); err != nil {
		t.Fatal(err)
	}
	out, err = proposeDecisionWith(conn, ProposeDecisionInput{SessionID: "lead", RequestID: "hard-delete", Proposal: input.Proposal})
	if err != nil {
		t.Fatal(err)
	}
	appendInput.DecisionID = out.Card.DecisionID
	if _, err = appendDecisionContextWith(conn, appendInput); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec("DROP TRIGGER session_rows_deleted"); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec("DELETE FROM sessions WHERE session_id='lead'"); err != nil {
		t.Fatal(err)
	}
	if err = conn.QueryRow("SELECT (SELECT count(*) FROM decision_cards)+(SELECT count(*) FROM decision_card_appends)").Scan(&count); err != nil || count != 0 {
		t.Fatalf("hard delete cleanup %d: %v", count, err)
	}

}

func TestDecisionParallelAppendReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	out, err := proposeDecisionWith(conn, ProposeDecisionInput{SessionID: "lead", RequestID: "parallel", Proposal: core.DecisionProposalInput{Headline: "q", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}})
	if err != nil {
		t.Fatal(err)
	}
	inputs := []AppendDecisionContextInput{}
	for _, id := range []string{"A1", "A2"} {
		inputs = append(inputs, AppendDecisionContextInput{SessionID: "lead", DecisionID: out.Card.DecisionID, RequestID: id, Append: core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: id, Answer: "answer"}}}})
	}
	results := make(chan error, 2)
	for _, input := range inputs {
		go func(input AppendDecisionContextInput) {
			c, e := open(path)
			if e == nil {
				_, e = appendDecisionContextWith(c, input)
				c.Close()
			}
			results <- e
		}(input)
	}
	for range inputs {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	for i := len(inputs) - 1; i >= 0; i-- {
		if _, err = appendDecisionContextWith(conn, inputs[i]); err != nil {
			t.Fatal(err)
		}
	}
	c, err := readDecision(conn, "lead", out.Card.DecisionID)
	if err != nil || len(c.ContextQA) != 2 {
		t.Fatalf("appends: %#v %v", c.ContextQA, err)
	}
	var n int
	if err = conn.QueryRow("SELECT count(*) FROM decision_card_appends").Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows %d: %v", n, err)
	}
}

func TestDecisionAwayProposalRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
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
	type result struct {
		out ProposeDecisionOutcome
		err error
	}
	proposed := make(chan result, 1)
	changed := make(chan error, 1)
	go func() {
		c, e := open(path)
		if e != nil {
			proposed <- result{err: e}
			return
		}
		defer c.Close()
		out, e := proposeDecisionWith(c, ProposeDecisionInput{SessionID: "lead", RequestID: "race-away", Proposal: core.DecisionProposalInput{Headline: "q", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}})
		proposed <- result{out, e}
	}()
	go func() {
		c, e := open(path)
		if e == nil {
			_, e = setWith(c, true, 0)
			c.Close()
		}
		changed <- e
	}()
	res := <-proposed
	if res.err != nil {
		t.Fatal(res.err)
	}
	if err = <-changed; err != nil {
		t.Fatal(err)
	}
	var n int
	if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key LIKE 'operator-away-cards-%'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if (res.out.OperatorAway && n != 0) || (!res.out.OperatorAway && n != 1) {
		t.Fatalf("serialized order: away=%v notices=%d", res.out.OperatorAway, n)
	}
	if res.out.Card.Status != core.DecisionCardStatusOpen {
		t.Fatal(res.out.Card.Status)
	}
	if _, err = setWith(conn, false, 0); err != nil {
		t.Fatal(err)
	}
	if _, err = setWith(conn, true, 0); err != nil {
		t.Fatal(err)
	}
	if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key LIKE 'operator-away-cards-%'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("notice count %d want 1 after pruning the earlier period", n)
	}
}

func TestDecisionRefusalVisibilityMatrix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	out, err := proposeDecisionWith(conn, ProposeDecisionInput{SessionID: "lead", RequestID: "matrix", Proposal: core.DecisionProposalInput{Headline: "q", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}})
	if err != nil {
		t.Fatal(err)
	}
	input := RespondDecisionInput{SessionID: "lead", DecisionID: out.Card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "a"}
	for _, state := range []string{"stopped", "closing", "lost", "error", "destroying", "startup-cleanup"} {
		t.Run(state, func(t *testing.T) {
			if _, err = conn.Exec("UPDATE sessions SET state=?1 WHERE session_id='lead'", state); err != nil {
				t.Fatal(err)
			}
			_, e := respondDecisionWith(conn, input)
			if e == nil {
				t.Fatal("response accepted")
			}
			var refusal core.Refusal
			if !errors.As(e, &refusal) || refusal.Kind() != core.RefusalKindPrecondition {
				t.Fatalf("not a precondition refusal: %v", e)
			}

			if state == "stopped" && !strings.Contains(e.Error(), "resume") {
				t.Fatal(e)
			}
			c, e := readDecision(conn, "lead", out.Card.DecisionID)
			if e != nil || c.Status != core.DecisionCardStatusOpen {
				t.Fatalf("rollback %v %v", c.Status, e)
			}
			var n int
			if e = conn.QueryRow("SELECT count(*) FROM mailbox_outbox").Scan(&n); e != nil || n != 0 {
				t.Fatalf("outbox %d %v", n, e)
			}
			cards, e := loadOpenDecisionCardsWith(conn)
			if e != nil {
				t.Fatal(e)
			}
			if state == "stopped" {
				if len(cards) != 1 {
					t.Fatalf("stopped: %#v", cards)
				}
			} else if len(cards) != 0 {
				t.Fatalf("visible: %#v", cards)
			}
			if state == "lost" || state == "error" {
				if _, e = conn.Exec("UPDATE sessions SET state='running' WHERE session_id='lead'"); e != nil {
					t.Fatal(e)
				}
				cards, e = loadOpenDecisionCardsWith(conn)
				if e != nil || len(cards) != 1 {
					t.Fatalf("recovery: %#v %v", cards, e)
				}
			}
		})
	}
	if _, err = conn.Exec("UPDATE sessions SET state='running',archived=1 WHERE session_id='lead'"); err != nil {
		t.Fatal(err)
	}
	cards, err := loadOpenDecisionCardsWith(conn)
	if err != nil || len(cards) != 0 {
		t.Fatalf("archived: %#v %v", cards, err)
	}
}

func TestDecisionReturnProposalRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = setWith(conn, true, 0); err != nil {
		t.Fatal(err)
	}
	type result struct {
		out ProposeDecisionOutcome
		err error
	}
	proposal := make(chan result, 1)
	returned := make(chan error, 1)
	go func() {
		c, e := open(path)
		if e != nil {
			proposal <- result{err: e}
			return
		}
		defer c.Close()
		v, e := proposeDecisionWith(c, ProposeDecisionInput{SessionID: "lead", RequestID: "return-race", Proposal: core.DecisionProposalInput{Headline: "q", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}})
		proposal <- result{v, e}
	}()
	go func() {
		c, e := open(path)
		if e == nil {
			_, e = setWith(c, false, 0)
			c.Close()
		}
		returned <- e
	}()
	resultValue := <-proposal
	if resultValue.err != nil {
		t.Fatal(resultValue.err)
	}
	if err = <-returned; err != nil {
		t.Fatal(err)
	}
	if resultValue.out.Card.Status != core.DecisionCardStatusOpen {
		t.Fatal(resultValue.out.Card.Status)
	}
	var away bool
	if err = conn.QueryRow("SELECT away FROM operator_away WHERE singleton=1").Scan(&away); err != nil || away {
		t.Fatalf("presence: %v %v", away, err)
	}
	var n int
	if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key LIKE 'operator-away-cards-%'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("unexpected notice %d: %v", n, err)
	}
}

func TestDecisionQAIDsAndCommittedAppendOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	proposal := ProposeDecisionInput{SessionID: "lead", RequestID: "ids", Proposal: core.DecisionProposalInput{Headline: "q", Options: []core.DecisionOption{{ID: "a", Label: "A"}}, ContextQA: []core.DecisionQA{{Question: "base one", Answer: "a"}, {Question: "base two", Answer: "b"}}}}
	created, err := proposeDecisionWith(conn, proposal)
	if err != nil {
		t.Fatal(err)
	}
	if created.Card.ContextQA[0].ID != "qa-1" || created.Card.ContextQA[1].ID != "qa-2" {
		t.Fatalf("base IDs: %#v", created.Card.ContextQA)
	}
	makeAppend := func(id, question string) AppendDecisionContextInput {
		return AppendDecisionContextInput{SessionID: "lead", DecisionID: created.Card.DecisionID, RequestID: id, Append: core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: question, Answer: "answer"}}}}
	}
	first, second := makeAppend("req-z", "first"), makeAppend("req-a", "second")
	if _, err = appendDecisionContextWith(conn, first); err != nil {
		t.Fatal(err)
	}
	if _, err = appendDecisionContextWith(conn, second); err != nil {
		t.Fatal(err)
	}
	// Identical timestamps and reversed request IDs must preserve commit order.
	if _, err = conn.Exec("UPDATE decision_card_appends SET created_at_ms=100 WHERE decision_id=?1", created.Card.DecisionID); err != nil {
		t.Fatal(err)
	}
	assertOrder := func() {
		t.Helper()
		card, e := readDecision(conn, "lead", created.Card.DecisionID)
		if e != nil {
			t.Fatal(e)
		}
		if len(card.ContextQA) != 4 || card.ContextQA[2].Question != "first" || card.ContextQA[2].ID != "qa-3" || card.ContextQA[3].Question != "second" || card.ContextQA[3].ID != "qa-4" {
			t.Fatalf("order/IDs: %#v", card.ContextQA)
		}
	}
	assertOrder()
	if _, err = conn.Exec("UPDATE decision_card_appends SET created_at_ms=99 WHERE decision_id=?1 AND request_id='req-a'", created.Card.DecisionID); err != nil {
		t.Fatal(err)
	}
	assertOrder()
	replay, err := appendDecisionCard(conn, first)
	if err != nil || len(replay.ContextQA) != 4 || replay.ContextQA[2].ID != "qa-3" {
		t.Fatalf("replay: %#v %v", replay.ContextQA, err)
	}
	duplicate := makeAppend("duplicate", "duplicate")
	duplicate.Append.ContextQA[0].ID = " qa-1 "
	if _, err = appendDecisionContextWith(conn, duplicate); err == nil {
		t.Fatal("duplicate against base accepted")
	}
	duplicate.Append.ContextQA = []core.DecisionQA{{ID: "x", Question: "q", Answer: "a"}, {ID: " x ", Question: "q", Answer: "a"}}
	if _, err = appendDecisionContextWith(conn, duplicate); err == nil {
		t.Fatal("duplicate within append accepted")
	}
	proposal.RequestID = "bad"
	proposal.Proposal.ContextQA = duplicate.Append.ContextQA
	if _, err = proposeDecisionWith(conn, proposal); err == nil {
		t.Fatal("duplicate within proposal accepted")
	}
}

func TestOperatorBackDecisionReconciliation(t *testing.T) {
	for _, scenario := range []string{"unattempted", "accepted", "inflight", "withdrawn", "answered", "proposed-away", "combined", "back-pruned", "old-period"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db.sqlite")
			r := session("lead", "project")
			r.State = core.SessionStateRunning
			if err := SaveSessionTo(path, &r); err != nil {
				t.Fatal(err)
			}
			conn, err := open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err = conn.Exec("UPDATE sessions SET state='disconnected' WHERE session_id='lead'"); err != nil {
				t.Fatal(err)
			}
			proposal := ProposeDecisionInput{SessionID: "lead", RequestID: "r", Proposal: core.DecisionProposalInput{Headline: "decision headline", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}}
			if scenario != "proposed-away" {
				if _, err = proposeDecisionWith(conn, proposal); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = setWith(conn, true, 0); err != nil {
				t.Fatal(err)
			}
			const awayKey = "operator-away-cards-lead-1"
			if scenario == "proposed-away" {
				out, e := proposeDecisionWith(conn, proposal)
				if e != nil || !out.OperatorAway {
					t.Fatalf("proposal while away: %#v %v", out, e)
				}
			}
			if scenario == "proposed-away" {
				var rev int
				if err = conn.QueryRow("SELECT proposed_away_period FROM decision_cards WHERE decision_id='dec_r'").Scan(&rev); err != nil || rev != 1 {
					t.Fatalf("proposal period %d: %v", rev, err)
				}
			}
			if scenario == "accepted" || scenario == "withdrawn" || scenario == "answered" || scenario == "combined" || scenario == "back-pruned" || scenario == "old-period" {
				if _, err = conn.Exec("UPDATE mailbox_outbox SET accepted_at='accepted' WHERE event_key=?1", awayKey); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "inflight" {
				if _, err = conn.Exec("INSERT INTO mailbox_delivery_attempts(event_key,attempt_id,command_id) VALUES (?1,'attempt','command')", awayKey); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "withdrawn" {
				if _, err = withdrawDecisionWith(conn, "lead", "dec_r"); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "answered" {
				_, err = respondDecisionWith(conn, RespondDecisionInput{SessionID: "lead", DecisionID: "dec_r", Kind: core.DecisionResponseKindOption, OptionID: "a"})
				if err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "combined" {
				if _, err = conn.Exec(`INSERT INTO operator_away_requests(session_id,requested_seq,elicitation_id,request,period,resolved_seq,action) VALUES ('lead',1,'form','form question',1,2,?1)`, core.OperatorAwayAction); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = setWith(conn, false, 0); err != nil {
				t.Fatal(err)
			}
			var awayExists, awayAccepted bool
			var reason *string
			found, err := valuesOptional(conn.QueryRow("SELECT o.accepted_at IS NOT NULL,a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?1", awayKey).Scan(&awayAccepted, &reason))
			if err != nil {
				t.Fatal(err)
			}
			awayExists = found
			if scenario == "unattempted" && awayExists {
				t.Fatal("undelivered away notice survived")
			}
			if scenario == "inflight" && (!awayExists || !awayAccepted || reason == nil) {
				t.Fatalf("inflight was not made uncertain: %v %v %v", awayExists, awayAccepted, reason)
			}
			var eventJSON string
			var wake, unpark bool
			found, err = valuesOptional(conn.QueryRow("SELECT event_json,wake,unpark FROM mailbox_outbox WHERE event_key='operator-back-cards-lead-1'").Scan(&eventJSON, &wake, &unpark))
			if err != nil {
				t.Fatal(err)
			}
			want := scenario == "accepted" || scenario == "inflight" || scenario == "proposed-away" || scenario == "back-pruned" || scenario == "old-period" || scenario == "combined"
			if found != want {
				t.Fatalf("return notice found %v, want %v", found, want)
			}
			if found && (wake || unpark || !strings.Contains(eventJSON, "decision headline") || !strings.Contains(eventJSON, `"source":"operator_away"`)) {
				t.Fatalf("return notice %s wake=%v unpark=%v", eventJSON, wake, unpark)
			}
			if scenario == "combined" {
				var data string
				var n int
				if err = conn.QueryRow("SELECT event_json FROM mailbox_outbox WHERE event_key='operator-back-1-lead'").Scan(&data); err != nil || !strings.Contains(data, "form question") || strings.Contains(data, "decision headline") {
					t.Fatalf("combined form notice %s %v", data, err)
				}
				if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key LIKE 'operator-back%'").Scan(&n); err != nil || n != 2 {
					t.Fatalf("return count %d %v", n, err)
				}
				// Going away again prunes the undelivered card notice by
				// prefix and leaves the native form notice untouched.
				if _, err = setWith(conn, true, 0); err != nil {
					t.Fatal(err)
				}
				if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key='operator-back-cards-lead-1'").Scan(&n); err != nil || n != 0 {
					t.Fatalf("stale card notice %d %v", n, err)
				}
				if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key='operator-back-1-lead'").Scan(&n); err != nil || n != 1 {
					t.Fatalf("form notice lost %d %v", n, err)
				}
			}
			if scenario == "back-pruned" || scenario == "old-period" {
				if _, err = setWith(conn, true, 0); err != nil {
					t.Fatal(err)
				}
				var n int
				if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key='operator-back-cards-lead-1'").Scan(&n); err != nil || n != 0 {
					t.Fatalf("stale back %d %v", n, err)
				}
				if scenario == "old-period" {
					if _, err = setWith(conn, false, 0); err != nil {
						t.Fatal(err)
					}
					if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key='operator-back-cards-lead-3'").Scan(&n); err != nil || n != 0 {
						t.Fatalf("old period triggered return %d %v", n, err)
					}
				}
			}
		})
	}
}

// A response is accepted only if the worker can take it: one that would be
// refused as too large for the relay leaves the card open and unanswered, and
// the largest one that fits is accepted.
func TestDecisionResponseMustFitTheWorkerMailboxBudget(t *testing.T) {
	for _, kind := range []core.DecisionResponseKind{core.DecisionResponseKindNote, core.DecisionResponseKindOption} {
		t.Run(string(kind), func(t *testing.T) {
			path := dtSeededDatabase(t, "db.sqlite")
			r := session("lead", "project")
			r.State = core.SessionStateRunning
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
			out, err := proposeDecisionWith(conn, ProposeDecisionInput{SessionID: "lead", RequestID: "req", Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}})
			if err != nil {
				t.Fatal(err)
			}
			optionID := ""
			if kind == core.DecisionResponseKindOption {
				optionID = "a"
			}
			response := func(noteBytes int) RespondDecisionInput {
				return RespondDecisionInput{SessionID: "lead", DecisionID: out.Card.DecisionID, Kind: kind, OptionID: optionID, Note: strings.Repeat("a", noteBytes)}
			}
			// The longest note whose response still fits the budget.
			fits := func(noteBytes int) bool {
				in := response(noteBytes)
				return core.ValidateDecisionResponseBudget(core.DecisionResponseMailboxEvent(out.Card, in.Kind, in.OptionID, in.Note, 1_700_000_000_000)) == nil
			}
			low, high := 1, core.RelayCommandByteBudget
			for low < high {
				middle := (low + high + 1) / 2
				if fits(middle) {
					low = middle
				} else {
					high = middle - 1
				}
			}
			largest := low
			if !fits(largest) || fits(largest+1) {
				t.Fatalf("the budget boundary is not at %d bytes", largest)
			}

			_, err = respondDecisionWith(conn, response(largest+1))
			var budget *core.RelayBudgetExceeded
			if !errors.As(err, &budget) {
				t.Fatalf("an oversized response was accepted or failed otherwise: %v", err)
			}
			var status string
			var resolved *int64
			var queued int
			if err := conn.QueryRow("SELECT status,resolved_at_ms FROM decision_cards WHERE decision_id=?1", out.Card.DecisionID).Scan(&status, &resolved); err != nil || status != "open" || resolved != nil {
				t.Fatalf("the card is %q resolved %v after a refused response: %v", status, resolved, err)
			}
			if err := conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key=?1", "decision-response:"+out.Card.DecisionID).Scan(&queued); err != nil || queued != 0 {
				t.Fatalf("a refused response queued %d mailbox events: %v", queued, err)
			}

			answered, err := respondDecisionWith(conn, response(largest))
			if err != nil || answered.Duplicate {
				t.Fatalf("the largest response that fits was refused: %v", err)
			}
			if err := conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key=?1", "decision-response:"+out.Card.DecisionID).Scan(&queued); err != nil || queued != 1 {
				t.Fatalf("the accepted response queued %d mailbox events: %v", queued, err)
			}
		})
	}
}

func decisionDeltaIDs(delta RawDecisionCardDelta) []string {
	var ids []string
	for _, change := range delta.Changes {
		id := change.DecisionID
		if !change.Open {
			id += "-closed"
		}
		ids = append(ids, id)
	}
	return ids
}

// The card change sequence is the one place that says which cards were
// written: a reader that holds a sequence reads exactly the cards written
// since, only those, and replays and deletions cannot confuse it.
func TestDecisionCardDeltaReadsOnlyTheCardsWrittenSinceASequence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	for _, id := range []string{"lead", "other"} {
		r := session(id, "project")
		r.State = core.SessionStateRunning
		if err := SaveSessionTo(path, &r); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.Exec("UPDATE sessions SET state='running'"); err != nil {
		t.Fatal(err)
	}
	propose := func(session, request string) {
		t.Helper()
		_, err := proposeDecisionWith(conn, ProposeDecisionInput{SessionID: session, RequestID: request, Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	delta := func(after int64) RawDecisionCardDelta {
		t.Helper()
		got, err := rawDecisionCardDeltaWith(conn, after)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	expect := func(after int64, want ...string) RawDecisionCardDelta {
		t.Helper()
		got := delta(after)
		if !reflect.DeepEqual(decisionDeltaIDs(got), want) {
			t.Fatalf("written since %d: %v, want %v", after, decisionDeltaIDs(got), want)
		}
		return got
	}

	propose("lead", "c1")
	propose("lead", "c2")
	got := expect(0, "dec_c1", "dec_c2")
	seq := got.Seq
	propose("lead", "c3")
	propose("lead", "c3") // a replay writes nothing
	got = expect(seq, "dec_c3")
	seq = got.Seq

	appendInput := AppendDecisionContextInput{SessionID: "lead", DecisionID: "dec_c1", RequestID: "a1", Append: core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "q", Answer: "a"}}}}
	if _, err = appendDecisionContextWith(conn, appendInput); err != nil {
		t.Fatal(err)
	}
	got = expect(seq, "dec_c1")
	if got.Changes[0].Card == nil || len(got.Changes[0].Card.ContextQA) != 1 {
		t.Fatalf("the appended card was not read whole: %#v", got.Changes[0].Card)
	}
	seq = got.Seq
	if _, err = appendDecisionContextWith(conn, appendInput); err != nil {
		t.Fatal(err)
	}
	expect(seq)

	answer := RespondDecisionInput{SessionID: "lead", DecisionID: "dec_c2", Kind: core.DecisionResponseKindOption, OptionID: "a"}
	if _, err = respondDecisionWith(conn, answer); err != nil {
		t.Fatal(err)
	}
	got = expect(seq, "dec_c2-closed")
	if got.Changes[0].Card != nil {
		t.Fatal("a closed card was read")
	}
	seq = got.Seq
	if out, err := respondDecisionWith(conn, answer); err != nil || !out.Duplicate {
		t.Fatalf("replay: %v %v", out.Duplicate, err)
	}
	expect(seq)
	if _, err = withdrawDecisionWith(conn, "lead", "dec_c3"); err != nil {
		t.Fatal(err)
	}
	got = expect(seq, "dec_c3-closed")
	seq = got.Seq
	if _, err = withdrawDecisionWith(conn, "lead", "dec_c3"); err != nil {
		t.Fatal(err)
	}
	expect(seq)

	// Deleting the newest card with its session does not free its number.
	propose("other", "c4")
	got = expect(seq, "dec_c4")
	newest := got.Seq
	if _, err = conn.Exec("DELETE FROM sessions WHERE session_id='other'"); err != nil {
		t.Fatal(err)
	}
	propose("lead", "c5")
	var c5 int64
	if err = conn.QueryRow("SELECT change_seq FROM decision_cards WHERE decision_id='dec_c5'").Scan(&c5); err != nil || c5 <= newest {
		t.Fatalf("a card written after the newest was deleted took number %d, not above %d: %v", c5, newest, err)
	}

	// The whole of what is open, whatever its session, at that sequence.
	open, seq, err := rawOpenDecisionCardsWith(conn)
	if err != nil || seq != c5 {
		t.Fatalf("snapshot at sequence %d: %v", seq, err)
	}
	var ids []string
	for _, card := range open {
		ids = append(ids, card.DecisionID)
	}
	if !reflect.DeepEqual(ids, []string{"dec_c5", "dec_c1"}) && !reflect.DeepEqual(ids, []string{"dec_c1", "dec_c5"}) {
		t.Fatalf("the open cards: %v", ids)
	}
	if got := delta(c5); len(got.Changes) != 0 || got.NeedFullReload || got.Seq != c5 {
		t.Fatalf("nothing was written since %d: %#v", c5, got)
	}
	if got := delta(c5 + 100); !got.NeedFullReload {
		t.Fatal("a store older than the reader's sequence was read as a delta")
	}
}

// A session going away deletes its cards and their appends by session, and
// must find them by index however many resolved cards the tables hold.
func TestDecisionCleanupBySessionUsesAnIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for table, index := range map[string]string{"decision_cards": "idx_decision_cards_session", "decision_card_appends": "idx_decision_card_appends_session"} {
		rows, err := conn.Query("EXPLAIN QUERY PLAN DELETE FROM "+table+" WHERE session_id=?1", "lead")
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		joined := strings.Join(plan, "; ")
		if strings.Contains(joined, "SCAN") || !strings.Contains(joined, "SEARCH "+table) || !strings.Contains(joined, "INDEX "+index) {
			t.Fatalf("deleting %s by session plans as %q, want a search using %s", table, joined, index)
		}
	}
}

func TestReviewCheckinCardLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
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
	first, err := makeReviewCheckinCard(conn, "lead", "review3", "/repo", 3, "findings")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO decision_cards(decision_id,session_id,status,created_at_ms,change_seq,headline,options_json,kind,review_root,review_round) VALUES ('duplicate','lead','open',0,0,'duplicate','[]','review_checkin','/repo',3)`); err == nil {
		t.Fatal("unique open review gate index allowed a duplicate")
	}
	retry, err := makeReviewCheckinCard(conn, "lead", "review3", "/repo", 3, "findings")
	if err != nil || retry.DecisionID != first.DecisionID {
		t.Fatalf("retry: %#v %v", retry, err)
	}
	if _, err = appendDecisionContextWith(conn, AppendDecisionContextInput{SessionID: "lead", DecisionID: first.DecisionID, RequestID: "append", Append: core.DecisionAppendInput{Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: "analysis"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err = withdrawDecisionWith(conn, "lead", first.DecisionID); err == nil {
		t.Fatal("agent withdrew gate")
	}
	if _, err = respondDecisionWith(conn, RespondDecisionInput{SessionID: "lead", DecisionID: first.DecisionID, Kind: core.DecisionResponseKindDismiss}); err == nil {
		t.Fatal("dismissed gate")
	}
	later, err := makeReviewCheckinCard(conn, "lead", "review6", "/repo", 6, "findings")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = makeReviewCheckinCard(conn, "lead", "review3", "/repo", 3, "findings"); err != nil {
		t.Fatal(err)
	}
	latest, err := readDecision(conn, "lead", later.DecisionID)
	if err != nil || latest.Status != core.DecisionCardStatusOpen {
		t.Fatalf("stale retry withdrew newer card: %#v %v", latest, err)
	}
	first, err = readDecision(conn, "lead", first.DecisionID)
	if err != nil || first.Status != core.DecisionCardStatusWithdrawn {
		t.Fatalf("earlier card not withdrawn: %#v %v", first, err)
	}
	if _, err = respondDecisionWith(conn, RespondDecisionInput{SessionID: "lead", DecisionID: later.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox").Scan(&count); err != nil || count != 1 {
		t.Fatalf("outbox count %d: %v", count, err)
	}
}

func TestReviewCheckinNewChainSupersedesSameRound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	record := session("lead", "project")
	record.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	old, err := makeReviewCheckinCard(conn, "lead", "old-review", "/repo", 3, "old synthesis")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := makeReviewCheckinCard(conn, "lead", "new-review", "/repo", 3, "new synthesis")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.DecisionID == old.DecisionID || fresh.Status != core.DecisionCardStatusOpen {
		t.Fatalf("fresh card: %#v", fresh)
	}
	if len(fresh.Evidence) != 1 || !strings.Contains(fmt.Sprint(fresh.Evidence[0]), "new synthesis") {
		t.Fatalf("fresh evidence: %#v", fresh.Evidence)
	}
	old, err = readDecision(conn, "lead", old.DecisionID)
	if err != nil || old.Status != core.DecisionCardStatusWithdrawn {
		t.Fatalf("old card: %#v %v", old, err)
	}
	retry, err := makeReviewCheckinCard(conn, "lead", "old-review", "/repo", 3, "old synthesis")
	if err != nil || retry.Status != core.DecisionCardStatusWithdrawn {
		t.Fatalf("old retry: %#v %v", retry, err)
	}
	fresh, err = readDecision(conn, "lead", fresh.DecisionID)
	if err != nil || fresh.Status != core.DecisionCardStatusOpen {
		t.Fatalf("fresh card after retry: %#v %v", fresh, err)
	}
}

func TestReviewCheckinExcludedFromAwayNotices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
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
	if _, err = makeReviewCheckinCard(conn, "lead", "review", "/repo", 3, "findings"); err != nil {
		t.Fatal(err)
	}
	if _, err = setWith(conn, true, 0); err != nil {
		t.Fatal(err)
	}
	if _, err = setWith(conn, false, 0); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox").Scan(&n); err != nil || n != 0 {
		t.Fatalf("away notices for gate: %d %v", n, err)
	}
}

func TestReviewCheckinAtomicRollbackOnReviewSaveFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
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
	card, err := makeReviewCheckinCard(conn, "lead", "review", "/repo", 3, "findings")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(`CREATE TRIGGER fail_review_save BEFORE INSERT ON turn_review_state BEGIN SELECT RAISE(ABORT, 'injected save failure'); END`); err != nil {
		t.Fatal(err)
	}
	var state core.TurnReviewState
	for _, id := range []string{"1", "2", "3"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	state.RecordRootCheckin("/repo", 3)
	in := RespondDecisionInput{SessionID: "lead", DecisionID: card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"}
	if _, err = respondReviewCheckinDecisionWith(conn, in, &state); err == nil {
		t.Fatal("expected injected save failure")
	}
	card, err = readDecision(conn, "lead", card.DecisionID)
	if err != nil || card.Status != core.DecisionCardStatusOpen {
		t.Fatalf("card changed despite rollback: %#v %v", card, err)
	}
	var count int
	if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox").Scan(&count); err != nil || count != 0 {
		t.Fatalf("mailbox changed despite rollback: %d %v", count, err)
	}
}

func TestReviewCheckinAnswerAfterChainCleared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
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
	card, err := makeReviewCheckinCard(conn, "lead", "review", "/repo", 3, "finding")
	if err != nil {
		t.Fatal(err)
	}
	in := RespondDecisionInput{SessionID: "lead", DecisionID: card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"}
	if _, err = respondReviewCheckinDecisionWith(conn, in, nil); err != nil {
		t.Fatal(err)
	}
	card, err = readDecision(conn, "lead", card.DecisionID)
	if err != nil || card.Status != core.DecisionCardStatusAnswered {
		t.Fatalf("answer not recorded: %#v %v", card, err)
	}
	var mailbox, reviews int
	if err = conn.QueryRow("SELECT count(*) FROM mailbox_outbox").Scan(&mailbox); err != nil || mailbox != 1 {
		t.Fatalf("mailbox replies: %d %v", mailbox, err)
	}
	if err = conn.QueryRow("SELECT count(*) FROM turn_review_state").Scan(&reviews); err != nil || reviews != 0 {
		t.Fatalf("answer recreated review state: %d %v", reviews, err)
	}
}

func TestProposeReviewCheckinDecisionReplayAndReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	r := session("lead", "project")
	r.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &r); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	in := ProposeDecisionInput{SessionID: "lead", RequestID: "first", Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "ship", Label: "Ship"}}}}
	var state core.TurnReviewState
	for _, id := range []string{"first", "second", "third"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	first, err := proposeDecisionWithGate(conn, in, "/repo", 3, &state, true)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Card.IsReviewCheckin() || first.Card.ReviewRoot != "/repo" || first.Card.ReviewRound != 3 {
		t.Fatalf("unexpected card: %#v", first.Card)
	}
	second := in
	second.RequestID = "second"
	if _, err = proposeDecisionWithGate(conn, second, "/repo", 3, &state, true); err != nil {
		t.Fatal(err)
	}
	replay, err := proposeDecisionWithGate(conn, in, "/other", 6, nil, true)
	if err != nil || replay.Card.Status != core.DecisionCardStatusWithdrawn || replay.Card.ReviewRoot != "/repo" || replay.Card.ReviewID != "third" {
		t.Fatalf("replay: %#v, %v", replay, err)
	}
	card, err := readDecision(conn, "lead", "dec_second")
	if err != nil || card.Status != core.DecisionCardStatusOpen || card.ReviewID != "third" {
		t.Fatalf("replacement: %#v, %v", card, err)
	}
}

func makeReviewCheckinCard(conn *Connection, sessionID, requestID, root string, round uint32, synthesis string) (core.DecisionCard, error) {
	out, err := proposeDecisionWithGate(conn, ProposeDecisionInput{SessionID: sessionID, RequestID: requestID, Proposal: core.DecisionProposalInput{Headline: "Review the design", Options: []core.DecisionOption{{ID: "continue", Label: "Continue", Consequence: "Keep the current design"}}, Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: synthesis}}}}, root, round, nil, true)
	return out.Card, err
}

func TestReviewCheckinProposalWithdrawalAtomicity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	record := session("lead", "project")
	record.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	in := ProposeDecisionInput{SessionID: "lead", RequestID: "one", Proposal: core.DecisionProposalInput{Headline: "Cache?", Options: []core.DecisionOption{{ID: "drop", Label: "Drop cache", Consequence: "Simpler updates"}}}}
	var state core.TurnReviewState
	for _, id := range []string{"1", "2", "3"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	cardID := "dec_one"
	chain := state.ReviewChains["/repo"]
	chain.CheckinDecisionID = &cardID
	state.ReviewChains["/repo"] = chain
	if _, err = conn.Exec(`CREATE TRIGGER fail_review_save BEFORE INSERT ON turn_review_state BEGIN SELECT RAISE(ABORT, 'injected save failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = proposeDecisionWithGate(conn, in, "/repo", 3, &state, true); err == nil {
		t.Fatal("proposal did not roll back")
	}
	var n int
	if err = conn.QueryRow("SELECT count(*) FROM decision_cards").Scan(&n); err != nil || n != 0 {
		t.Fatalf("proposal leaked: %d %v", n, err)
	}
	if _, err = conn.Exec("DROP TRIGGER fail_review_save"); err != nil {
		t.Fatal(err)
	}
	if _, err = proposeDecisionWithGate(conn, in, "/repo", 3, &state, true); err != nil {
		t.Fatal(err)
	}
	chain.CheckinDecisionID = nil
	state.ReviewChains["/repo"] = chain
	if _, err = conn.Exec(`CREATE TRIGGER fail_review_update BEFORE UPDATE ON turn_review_state BEGIN SELECT RAISE(ABORT, 'injected save failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = withdrawReviewCheckinDecisionWith(conn, "lead", cardID, &state); err == nil {
		t.Fatal("withdrawal did not roll back")
	}
	card, err := readDecision(conn, "lead", cardID)
	if err != nil || card.Status != core.DecisionCardStatusOpen {
		t.Fatalf("withdrawal leaked: %#v %v", card, err)
	}
	if _, err = conn.Exec("DROP TRIGGER fail_review_update"); err != nil {
		t.Fatal(err)
	}
	out, err := withdrawReviewCheckinDecisionWith(conn, "lead", cardID, &state)
	if err != nil || out.Status != "withdrawn" {
		t.Fatalf("withdrawal: %#v %v", out, err)
	}
	saved, err := turnReviewStateIn(path, "lead")
	if err != nil {
		t.Fatal(err)
	}
	got := saved.ReviewChains["/repo"]
	if !got.IsArmed() || got.CheckinDecisionID != nil {
		t.Fatalf("gate: %#v", got)
	}
}

func TestDecisionQuestionsOnLargeCheckin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	record := session("lead", "project")
	record.State = core.SessionStateRunning
	schemaTestMust(t, SaveSessionTo(path, &record))
	conn, err := open(path)
	schemaTestMust(t, err)
	defer conn.Close()
	schemaTestExec(t, conn, "UPDATE sessions SET state='running'")
	large := strings.Repeat("x", 128*1024)
	card, err := makeReviewCheckinCard(conn, "lead", "check", "/repo", 3, large)
	schemaTestMust(t, err)
	for i, question := range []string{"?", large} {
		_, err = askDecisionQuestionWith(conn, AskDecisionQuestionInput{SessionID: "lead", DecisionID: card.DecisionID, RequestID: fmt.Sprint(i), Question: question})
		schemaTestMust(t, err)
	}
	_, err = appendDecisionContextWith(conn, AppendDecisionContextInput{SessionID: "lead", DecisionID: card.DecisionID, RequestID: "answer", Append: core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "Why?", Answer: large}}}})
	schemaTestMust(t, err)
	got, err := readDecision(conn, "lead", card.DecisionID)
	schemaTestMust(t, err)
	if got.Status != core.DecisionCardStatusOpen || len(got.UserQuestions) != 2 || got.UserQuestions[0].Question != "?" || got.UserQuestions[1].Question != large || len(got.ContextQA) != 1 || got.ContextQA[0].Answer != large || schemaTestInt(t, conn, "SELECT count(*) FROM mailbox_outbox") != 2 {
		t.Fatal("large check-in lost questions, context or delivery")
	}
}

func TestDecisionQuestionRollbackAndResolutionOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	record := session("lead", "project")
	record.State = core.SessionStateRunning
	schemaTestMust(t, SaveSessionTo(path, &record))
	conn, err := open(path)
	schemaTestMust(t, err)
	defer conn.Close()
	schemaTestExec(t, conn, "UPDATE sessions SET state='running'")
	card, err := makeReviewCheckinCard(conn, "lead", "check", "/repo", 3, "finding")
	schemaTestMust(t, err)
	ask := AskDecisionQuestionInput{SessionID: "lead", DecisionID: card.DecisionID, RequestID: "same", Question: " Why? "}
	schemaTestExec(t, conn, `CREATE TRIGGER refuse BEFORE INSERT ON mailbox_outbox BEGIN SELECT RAISE(ABORT,'injected');END`)
	if _, err := askDecisionQuestionWith(conn, ask); err == nil || schemaTestInt(t, conn, "SELECT count(*) FROM decision_card_appends") != 0 {
		t.Fatal("question survived mailbox failure")
	}
	schemaTestExec(t, conn, "DROP TRIGGER refuse;UPDATE sessions SET archived=1")
	if _, err := askDecisionQuestionWith(conn, ask); err == nil {
		t.Fatal("archived ask")
	}
	schemaTestExec(t, conn, "UPDATE sessions SET archived=0")
	_, err = askDecisionQuestionWith(conn, ask)
	schemaTestMust(t, err)
	appended, err := appendDecisionCard(conn, AppendDecisionContextInput{SessionID: "lead", DecisionID: card.DecisionID, RequestID: "same", Append: core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "Why?", Answer: "Simpler"}}}})
	if err != nil || len(appended.ContextQA) != 1 || len(appended.UserQuestions) != 1 || appended.UserQuestions[0].Question != "Why?" {
		t.Fatalf("context: %+v %v", appended, err)
	}
	_, err = withdrawReviewCheckinDecisionWith(conn, "lead", card.DecisionID, nil)
	schemaTestMust(t, err)
	replay, err := askDecisionQuestionWith(conn, ask)
	if err != nil || !replay.Duplicate {
		t.Fatalf("duplicate: %+v %v", replay, err)
	}
	ask.Question = "different"
	for _, id := range []string{"same", "new"} {
		ask.RequestID = id
		if _, err := askDecisionQuestionWith(conn, ask); err == nil {
			t.Fatal("accepted after withdrawal")
		}
	}
	if schemaTestInt(t, conn, "SELECT count(*) FROM mailbox_outbox") != 1 || schemaTestInt(t, conn, "SELECT count(*) FROM mailbox_outbox WHERE unpark=1") != 1 {
		t.Fatal("question mail is not one message that starts a parked session")
	}
}

func TestDiscardSessionDecisionsInTx(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	record := session("lead", "project")
	record.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &record); err != nil {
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
	input := ProposeDecisionInput{SessionID: "lead", RequestID: "discard", Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}}
	if _, err = proposeDecisionWith(conn, input); err != nil {
		t.Fatal(err)
	}
	if _, err = makeReviewCheckinCard(conn, "lead", "review-discard", "/repo", 3, "findings"); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(`UPDATE materialized_sessions SET applied_event_ordinal=9 WHERE session_id='lead'`); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(`INSERT INTO activity_feed_entries(seq,state,event_key,entry_json) VALUES (1,'retained','x','{"session_id":"lead","completion":{"completed_ordinal":15,"relevance":{"answer":true}}}')`); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(`INSERT INTO session_work_complete(session_id,state,episode_id,reply_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms) VALUES ('lead','open','ep','reply',1,1,1,1,1)`); err != nil {
		t.Fatal(err)
	}
	before := DecisionCardsRevision()
	tx, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	n, checkin, err := DiscardSessionDecisionsInTx(tx, "lead", 123)
	if err != nil || n != 2 || !checkin {
		t.Fatalf("discard: %d %v %v", n, checkin, err)
	}
	if DecisionCardsRevision() != before {
		t.Fatal("revision changed before commit")
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if DecisionCardsRevision() == before {
		t.Fatal("revision did not change")
	}
	var count, distinct, watermark int
	if err = conn.QueryRow(`SELECT count(*),count(DISTINCT change_seq) FROM decision_cards WHERE status='withdrawn' AND resolved_at_ms=123`).Scan(&count, &distinct); err != nil || count != 2 || distinct != 2 {
		t.Fatalf("cards: %d %d %v", count, distinct, err)
	}
	if err = conn.QueryRow(`SELECT count(*) FROM decision_cards WHERE status='withdrawn' AND created_seq < change_seq`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("creation sequences were not preserved: %d %v", count, err)
	}
	if err = conn.QueryRow(`SELECT decisions_discarded_through_ordinal FROM sessions WHERE session_id='lead'`).Scan(&watermark); err != nil || watermark != 15 {
		t.Fatalf("watermark %d %v", watermark, err)
	}
	var state, episode, reply string
	if err = conn.QueryRow(`SELECT state,episode_id,reply_id FROM session_work_complete WHERE session_id='lead'`).Scan(&state, &episode, &reply); err != nil || state != "dismissed" || episode != "" || reply != "" {
		t.Fatalf("work complete %s %q %q: %v", state, episode, reply, err)
	}
}

func TestDecisionProposalAndMigrationDuringMove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	moving := session("moving", "project")
	moving.State = core.SessionStateRunning
	stopped := session("stopped", "project")
	stopped.State = core.SessionStateRunning
	for _, s := range []*core.SessionRecord{&moving, &stopped} {
		if err := SaveSessionTo(path, s); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	for _, id := range []string{moving.ID, stopped.ID} {
		if _, err = proposeDecisionWith(conn, ProposeDecisionInput{SessionID: id, RequestID: id, Proposal: proposal}); err != nil {
			t.Fatal(err)
		}
	}
	op := moveTestOperation(&moving)
	if err = saveMoveOperationWith(conn, &op); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec("UPDATE sessions SET state='stopped' WHERE session_id IN ('moving','stopped')"); err != nil {
		t.Fatal(err)
	}
	if _, err = proposeDecisionWith(conn, ProposeDecisionInput{SessionID: stopped.ID, RequestID: "new-stopped", Proposal: proposal}); err == nil {
		t.Fatal("stopped session accepted proposal")
	}
	if _, err = proposeDecisionWith(conn, ProposeDecisionInput{SessionID: stopped.ID, RequestID: stopped.ID, Proposal: proposal}); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if _, err = proposeDecisionWith(conn, ProposeDecisionInput{SessionID: moving.ID, RequestID: "new-moving", Proposal: proposal}); err != nil {
		t.Fatalf("moving session rejected: %v", err)
	}
	if _, err = conn.Exec("INSERT INTO session_work_complete(session_id,state,episode_id,reply_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms) VALUES ('moving','open','ep','reply',1,1,1,1,1)"); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(`INSERT INTO activity_feed_entries(seq,state,event_key,entry_json) VALUES (1,'retained','answer','{"session_id":"moving","completion":{"completed_ordinal":15,"relevance":{"answer":true}}}')`); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(`INSERT INTO activity_feed_entries(seq,state,event_key,entry_json) VALUES (2,'retained','old-answer','{"session_id":"stopped","answer_dismissed":true,"completion":{"completed_ordinal":19,"relevance":{"answer":true}}}')`); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	stampSchemaVersion(t, path, priorityRedesignRevision-1)
	conn, err = open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var open, watermark int
	var state, ep, reply string
	if err = conn.QueryRow(`SELECT (SELECT count(*) FROM decision_cards WHERE session_id='moving' AND status='open'),decisions_discarded_through_ordinal FROM sessions WHERE session_id='moving'`).Scan(&open, &watermark); err != nil || open != 2 || watermark != 0 {
		t.Fatalf("move migration: %d %d %v", open, watermark, err)
	}
	if err = conn.QueryRow(`SELECT state,episode_id,reply_id FROM session_work_complete WHERE session_id='moving'`).Scan(&state, &ep, &reply); err != nil || state != "open" || ep != "ep" || reply != "reply" {
		t.Fatalf("work: %s %q %q %v", state, ep, reply, err)
	}
	var pending bool
	if err = conn.QueryRow(`SELECT json_extract(entry_json,'$.completion.relevance.answer')=1 AND COALESCE(json_extract(entry_json,'$.answer_dismissed'),0)=0 FROM activity_feed_entries WHERE event_key='answer'`).Scan(&pending); err != nil || !pending {
		t.Fatalf("moving answer was not preserved: %v %v", pending, err)
	}
	if err = conn.QueryRow(`SELECT count(*) FROM decision_cards WHERE session_id='stopped' AND status='withdrawn'`).Scan(&open); err != nil || open != 1 {
		t.Fatalf("stopped migration: %d %v", open, err)
	}
	if err = conn.QueryRow(`SELECT decisions_discarded_through_ordinal FROM sessions WHERE session_id='stopped'`).Scan(&watermark); err != nil || watermark != 19 {
		t.Fatalf("stopped migration watermark: %d %v", watermark, err)
	}
	if err = conn.QueryRow(`SELECT state,completed_ordinal FROM session_work_complete WHERE session_id='stopped'`).Scan(&state, &watermark); err != nil || state != "dismissed" || watermark != 19 {
		t.Fatalf("stopped migration baseline: %s %d %v", state, watermark, err)
	}
}

func TestDiscardSeedsWorkCompleteAtSuspendWatermark(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_DISCARD_WORK_BASELINE", "discard-work-baseline", "TestDiscardSeedsWorkCompleteAtSuspendWatermark") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, tc := range []struct {
		name         string
		armedOrdinal uint64
		want         uint64
	}{{"armed", 5, 10}, {"absent", 0, 10}, {"work-ahead", 15, 15}} {
		t.Run(tc.name, func(t *testing.T) {
			record := session("baseline-"+tc.name, "project")
			record.State = core.SessionStateRunning
			if err := SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			c, err := open(DatabasePath())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err = c.Exec("UPDATE materialized_sessions SET applied_event_ordinal=10 WHERE session_id=?", record.ID); err != nil {
				t.Fatal(err)
			}
			if tc.armedOrdinal > 0 {
				if _, err = c.Exec(`INSERT INTO session_work_complete(session_id,state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms) VALUES (?,'armed','',?,5,0,5,5)`, record.ID, tc.armedOrdinal); err != nil {
					t.Fatal(err)
				}
			}
			before := DecisionCardsRevision()
			record.State = core.SessionStateStopped
			if err = SaveSuspendedSession(&record); err != nil {
				t.Fatal(err)
			}
			var state string
			var ordinal uint64
			if err = c.QueryRow("SELECT state,completed_ordinal FROM session_work_complete WHERE session_id=?", record.ID).Scan(&state, &ordinal); err != nil || state != "dismissed" || ordinal != tc.want {
				t.Fatalf("baseline %q %d: %v", state, ordinal, err)
			}
			if err = c.QueryRow("SELECT decisions_discarded_through_ordinal FROM sessions WHERE session_id=?", record.ID).Scan(&ordinal); err != nil || ordinal != tc.want {
				t.Fatalf("watermark %d: %v", ordinal, err)
			}
			if DecisionCardsRevision() <= before {
				t.Fatal("work complete write did not invalidate revision")
			}
		})
	}
}

func TestDiscardDeletesChildWorkComplete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	for _, id := range []string{"parent", "child"} {
		record := session(id, "project")
		record.State = core.SessionStateRunning
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	c, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err = c.Exec(`INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','parent','child','{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Exec(`INSERT INTO session_work_complete(session_id,state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms) VALUES ('child','armed','',5,5,0,5,5)`); err != nil {
		t.Fatal(err)
	}
	before := DecisionCardsRevision()
	tx, err := c.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, _, err = DiscardSessionDecisionsInTx(tx, "child", 123); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = c.QueryRow("SELECT count(*) FROM session_work_complete WHERE session_id='child'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("child work row %d: %v", n, err)
	}
	if DecisionCardsRevision() <= before {
		t.Fatal("child deletion did not invalidate revision")
	}
}

func TestDiscardEpochAdvancesWithoutEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	record := session("epoch", "project")
	record.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for want := uint64(0); want <= 2; want++ {
		state, err := LoadStateFrom(path)
		if err != nil {
			t.Fatal(err)
		}
		got := state.Sessions.GetShared(record.ID)
		if got == nil || got.DecisionsEpoch != want || got.DecisionsDiscardedThroughOrdinal != 0 {
			t.Fatalf("read epoch %d: %+v", want, got)
		}
		if want == 2 {
			break
		}
		tx, err := conn.BeginWith(TransactionImmediate)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = DiscardSessionDecisionsInTx(tx, record.ID, int64(want)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrateDecisionMoveRetentionMatrix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	tests := []struct {
		name              string
		retain, pin, open bool
	}{
		{"checkpoint", true, false, false}, {"source", true, false, true}, {"reload", true, false, false}, {"pin", true, true, false}, {"legacy", true, false, false}, {"corrupt", true, false, false}, {"completed", false, false, false}, {"nonmove", false, false, false},
	}
	for _, tc := range tests {
		r := session(tc.name, "project")
		r.State = core.SessionStateRunning
		if err := SaveSessionTo(path, &r); err != nil {
			t.Fatal(err)
		}
	}
	c, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range tests {
		r := session(tc.name, "project")
		r.State = core.SessionStateRunning
		input := ProposeDecisionInput{SessionID: tc.name, RequestID: tc.name, Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}}
		if _, err = proposeDecisionWith(c, input); err != nil {
			t.Fatal(err)
		}
		if _, err = c.Exec("UPDATE materialized_sessions SET applied_event_ordinal=10 WHERE session_id=?", tc.name); err != nil {
			t.Fatal(err)
		}
		work, ep := "armed", ""
		if tc.open {
			work, ep = "open", "episode"
		}
		if _, err = c.Exec(`INSERT INTO session_work_complete(session_id,state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms) VALUES (?,?,?,5,5,0,5,5)`, tc.name, work, ep); err != nil {
			t.Fatal(err)
		}
		if tc.name != "nonmove" {
			op := moveTestOperation(&r)
			op.OperationID = "move-" + tc.name
			op.Phase = core.MovePhaseFailed
			op.RecoverySession = nil
			switch tc.name {
			case "checkpoint", "legacy":
				op.Checkpoint = &core.CheckpointMetadata{ArchivePath: "archive", Sha256: strings.Repeat("a", 64), CreatedAt: r.CreatedAt}
			case "source":
				op.RecoverySession = &r
			case "reload":
				op.InPlace = true
				op.InPlaceState = core.InPlaceMoveState{Kind: core.InPlaceMoveStateHoldingDispatch, ExpectedStoreID: "store"}
			case "completed":
				op.Phase = core.MovePhaseCompleted
			}
			raw, e := json.Marshal(op)
			if e != nil {
				t.Fatal(e)
			}
			if tc.name == "legacy" {
				var m map[string]json.RawMessage
				if e = json.Unmarshal(raw, &m); e != nil {
					t.Fatal(e)
				}
				delete(m, "selection")
				raw, e = json.Marshal(m)
				if e != nil {
					t.Fatal(e)
				}
				decoded, e := core.DecodeStoredMoveOperationJSON(string(raw))
				if e != nil || decoded.Legacy == nil {
					t.Fatalf("legacy fixture: %v %+v", e, decoded)
				}
			}
			if tc.name == "corrupt" {
				raw = []byte("[]")
			}
			if _, err = c.Exec("INSERT INTO session_moves(session_id,operation_id,operation_json) VALUES (?,?,?)", tc.name, op.OperationID, string(raw)); err != nil {
				t.Fatal(err)
			}
		}
		if tc.pin {
			if _, err = c.Exec("INSERT INTO session_suspend_generations(session_id,generation) VALUES (?,1)", tc.name); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = c.Exec("UPDATE sessions SET state='stopped' WHERE session_id=?", tc.name); err != nil {
			t.Fatal(err)
		}
	}
	c.Close()
	stampSchemaVersion(t, path, priorityRedesignRevision-1)
	c, err = open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var status, state string
			var ordinal uint64
			if err := c.QueryRow("SELECT status FROM decision_cards WHERE session_id=?", tc.name).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if err := c.QueryRow("SELECT state,completed_ordinal FROM session_work_complete WHERE session_id=?", tc.name).Scan(&state, &ordinal); err != nil {
				t.Fatal(err)
			}
			want := "withdrawn"
			if tc.retain {
				want = "open"
			}
			if status != want {
				t.Fatalf("card=%s want=%s", status, want)
			}
			if tc.open {
				if state != "open" || ordinal != 5 {
					t.Fatalf("open work: %s %d", state, ordinal)
				}
			} else if state != "dismissed" || ordinal != 10 {
				t.Fatalf("baseline: %s %d", state, ordinal)
			}
		})
	}
}

// appendDecisionCard is the card an append returns.
func appendDecisionCard(conn *Connection, in AppendDecisionContextInput) (core.DecisionCard, error) {
	out, err := appendDecisionContextWith(conn, in)
	return out.Card, err
}
