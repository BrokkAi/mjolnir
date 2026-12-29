package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestProjectedTurnUnusualValues(t *testing.T) {
	for _, raw := range []string{
		`{"raw_outcome":{"command_id":"big","completed_ordinal":18446744073709551615,"completed_at_ms":3,"outcome":{"kind":"completed","stop_reason":"done"}}}`,
		`{"raw_outcome":{"command_id":"bad","completed_ordinal":-1}}`,
		`{"raw_outcome":{"command_id":"bad","completed_ordinal":2,"completed_at_ms":3,"outcome":{"kind":"unknown"}}}`,
		`{"raw_outcome":`,
	} {
		want, werr := deserializeTurnOutcome(raw)
		got, gerr := projectedTurn([]byte(raw))
		if fmt.Sprint(werr) != fmt.Sprint(gerr) || gerr == nil && (got.CompletedOrdinal != want.CompletedOrdinal || !reflect.DeepEqual(got.Result(), want.Result())) {
			t.Fatalf("%s: got %v %v, want %v %v", raw, got, gerr, want, werr)
		}
	}
}

func TestProjectedMailboxEnvelope(t *testing.T) {
	c := dtOpen(t, dtDatabase(t, "projection.sqlite"))
	dtMust(c.Exec("CREATE TEMP TABLE mailbox_outbox(event_key TEXT PRIMARY KEY,target_session_id,accepted_at,unpark,failure,accepted_ordinal,event_json)"))
	large := strings.Repeat("x", 50<<10)
	for _, raw := range []string{
		`{"key":"k","source":"s","wake":true,"created_at_ms":2,"body":{"type":"session_message","from":{"type":"session","id":"sender","title":"title"},"text":"` + large + `"}}`,
		`{"key":"k","source":"s","wake":true,"created_at_ms":3,"body":{"type":"parent_message","text":"` + large + `"}}`,
		`{"key":"k","source":"s","wake":true,"created_at_ms":4,"text":"` + large + `"}`,
		`{"key":"k","source":"s","wake":true,"created_at_ms":9007199254740993,"body":{"type":"session_message","from":{"type":"user"},"text":"hello"}}`,
		`{"created_at_ms":3,"body":null}`, `{"created_at_ms":3,"body":"unexpected"}`, `{"created_at_ms":3,"body":[]}`,
		`{"created_at_ms":-1}`, `{"created_at_ms":true}`, `{"created_at_ms":3,"body":{"type":"session_message","from":{}}}`, `{"body":`,
	} {
		var full core.MailboxEvent
		wantErr := json.Unmarshal([]byte(raw), &full)
		if len(raw) >= len(large) && wantErr != nil {
			t.Fatalf("invalid large fixture: %v", wantErr)
		}
		dtMust(c.Exec("INSERT INTO mailbox_outbox VALUES('k','child','now',0,NULL,NULL,?)", raw))
		rows, err := LoadProjectedMailboxDeliveries(c, "child")
		dtMust(c.Exec("DELETE FROM mailbox_outbox WHERE event_key='k'"))
		if fmt.Sprint(wantErr) != fmt.Sprint(err) {
			t.Fatalf("%.128s: got %v, want %v", raw, err, wantErr)
		}
		if err != nil {
			continue
		}
		var wantSender *string
		if body, ok := full.Body.(core.MailboxEventBodySessionMessage); ok && body.From.Type == core.SenderSession {
			wantSender = &body.From.ID
		}
		if len(rows) != 1 || rows[0].CreatedAtMs == nil || *rows[0].CreatedAtMs != full.CreatedAtMs || rows[0].FromParent != full.IsParentMessage() || !reflect.DeepEqual(rows[0].SenderSessionID, wantSender) {
			t.Fatalf("%.128s: got %+v", raw, rows)
		}
	}
	dtMust(c.Exec("INSERT INTO mailbox_outbox VALUES('subagent-finished-test','child',NULL,0,NULL,NULL,?)", `{"created_at_ms":3,"body":{"type":"subagent_finished","report":{"output":"`+strings.Repeat("x", 100<<10)+`"}}}`))
	rows := dtMust(LoadProjectedMailboxDeliveries(c, "child"))
	if len(rows) != 1 || rows[0].CreatedAtMs == nil || *rows[0].CreatedAtMs != 3 || rows[0].FromParent || rows[0].SenderSessionID != nil {
		t.Fatalf("large finish: %+v", rows)
	}
	// An unsigned timestamp outside SQLite's integer range needs a full
	// decode, which must see the original report field.
	const latest = ^uint64(0)
	encoded := dtMust(json.Marshal(core.MailboxEvent{Key: "subagent-finished-test", Source: "mjolnir", CreatedAtMs: latest, Body: core.MailboxEventBodySubagentFinished{Report: &core.SubagentFinishedReport{ChildSessionID: "child"}}}))
	dtMust(c.Exec("UPDATE mailbox_outbox SET event_json=?", string(encoded)))
	rows = dtMust(LoadProjectedMailboxDeliveries(c, "child"))
	if len(rows) != 1 || rows[0].CreatedAtMs == nil || *rows[0].CreatedAtMs != latest {
		t.Fatalf("full finish: %+v", rows)
	}
	// Malformed JSON must reach the original decoder, even for a finish key.
	raw := `{"created_at_ms":3,"body":{"report":`
	dtMust(c.Exec("UPDATE mailbox_outbox SET event_json=?", raw))
	_, err := LoadProjectedMailboxDeliveries(c, "child")
	var event core.MailboxEvent
	if want := json.Unmarshal([]byte(raw), &event); err == nil || err.Error() != want.Error() {
		t.Fatalf("bad finish: got %v, want %v", err, want)
	}
}

// Each operation reads 32 distinct rows to avoid SQLite reusing a parsed
// JSON value across identical rows. The large case measures the cost of
// leaving large report outputs in SQLite while decoding the envelope in Go.
func BenchmarkChildProjection(b *testing.B) {
	for _, kind := range []string{"turn", "outbox", "parent50K", "session50K", "large"} {
		b.Run(kind, func(b *testing.B) {
			c := dtOpen(b, dtDatabase(b, "projection.sqlite"))
			dtMust(c.Exec("CREATE TEMP TABLE session_turn_usage(command_id,session_id,completed_ordinal,body); CREATE TEMP TABLE mailbox_outbox(event_key,target_session_id,accepted_at,unpark,failure,accepted_ordinal,event_json)"))
			for i := range 32 {
				key := fmt.Sprint(i)
				if kind == "turn" {
					dtMust(c.Exec("INSERT INTO session_turn_usage VALUES(?, 'child', ?, ?)", i, i, `{"raw_outcome":{"command_id":"abc`+key+`","completed_ordinal":4,"completed_at_ms":3,"outcome":{"kind":"completed","stop_reason":"done"},"extra":"`+strings.Repeat("x", 512)+`"}}`))
					continue
				}
				var body core.MailboxEventBody
				switch kind {
				case "outbox":
					body = core.MailboxEventBodyParentMessage{Text: strings.Repeat("x", 512)}
				case "parent50K":
					body = core.MailboxEventBodyParentMessage{Text: strings.Repeat("x", 50<<10)}
				case "session50K":
					body = core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderSession, ID: "sender"}, Text: strings.Repeat("x", 50<<10)}
				case "large":
					key = core.SubagentFinishedKeyPrefix + key
					output := strings.Repeat("x", 100<<10)
					body = core.MailboxEventBodySubagentFinished{Report: &core.SubagentFinishedReport{ChildSessionID: "worker", Output: &output}}
				}
				encoded := dtMust(json.Marshal(core.MailboxEvent{Key: key, Source: "mjolnir", CreatedAtMs: uint64(i), Body: body}))
				dtMust(c.Exec("INSERT INTO mailbox_outbox VALUES(?, 'child', 'now',0,NULL,NULL,?)", key, string(encoded)))
			}
			b.ReportAllocs()
			for b.Loop() {
				if kind == "turn" {
					dtMust(projectedTurnSummaries(c, "child"))
				} else {
					dtMust(LoadProjectedMailboxDeliveries(c, "child"))
				}
			}
		})
	}
}

func TestLatestUnreadMatchesSummary(t *testing.T) {
	c := dtOpen(t, dtDatabase(t, "unread.sqlite"))
	dtMust(c.Exec(`CREATE TEMP TABLE materialized_sessions(session_id,last_turn_outcome_json);
 INSERT INTO materialized_sessions VALUES ('s',NULL);
 CREATE TEMP TABLE materialized_transcript_items(session_id,stable_id,position,latest_content_event_ordinal,body_json)`))
	check := func() {
		t.Helper()
		agent, interruptions, err := readMaterializedUnreadOrdinals(c, "s")
		if err != nil {
			t.Fatal(err)
		}
		var want *uint64
		for _, v := range append(agent, interruptions...) {
			if want == nil || v > *want {
				want = &v
			}
		}
		got := dtMust(readLatestUnreadEventOrdinal(c, "s"))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("latest %v, agent %v interruptions %v", got, agent, interruptions)
		}
	}
	check()
	for i, content := range []string{`{"type":"text","text":"   "}`, `{"type":"image"}`, `{"type":"text","text":"answer"}`} {
		dtMust(c.Exec("INSERT INTO materialized_transcript_items VALUES ('s',?,?,?,?)", fmt.Sprint(i), i+1, []int{100, 7, 6}[i], `{"chunks":[{"content":`+content+`}]}`))
		check()
	}
	dtMust(c.Exec("INSERT INTO materialized_transcript_items VALUES ('s',?,9,NULL,'{}')", core.WorkInterruptedItemPrefix+"9"))
	check()
	start := uint64(10)
	body := dtMust(serializeTurnOutcome(&core.MaterializedTurnOutcome{CompletedOrdinal: ^uint64(0), TurnStartPosition: &start, Outcome: core.TurnOutcomeKindInterrupted{Message: "stopped"}}))
	dtMust(c.Exec("UPDATE materialized_sessions SET last_turn_outcome_json=?", body))
	check()
}
