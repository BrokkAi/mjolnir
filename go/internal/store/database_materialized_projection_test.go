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
	for _, raw := range []string{
		`{"key":"k","source":"s","wake":true,"created_at_ms":2,"body":{"type":"session_message","from":{"type":"session","id":"sender","title":"title"},"text":"message"}}`,
		`{"key":"k","source":"s","wake":true,"created_at_ms":3,"body":{"type":"parent_message","text":"message"}}`,
		`{"key":"k","source":"s","wake":true,"created_at_ms":4,"text":"legacy"}`,
		`{"created_at_ms":3,"body":null}`,
		`{"created_at_ms":-1}`, `{"created_at_ms":3,"body":{"type":"session_message","from":{}}}`, `{"body":`,
	} {
		var full core.MailboxEvent
		wantErr := json.Unmarshal([]byte(raw), &full)
		created, parent, sender, ok := projectedMailboxEnvelope([]byte(raw))
		var err error
		if !ok {
			created, parent, sender, err = fullMailboxEnvelope([]byte(raw))
		}
		var wantSender *string
		if body, ok := full.Body.(core.MailboxEventBodySessionMessage); ok && body.From.Type == core.SenderSession {
			wantSender = &body.From.ID
		}
		if fmt.Sprint(wantErr) != fmt.Sprint(err) || created != full.CreatedAtMs || parent != full.IsParentMessage() || !reflect.DeepEqual(sender, wantSender) {
			t.Fatalf("%s: got %d %v %v %v, full %v %v", raw, created, parent, sender, err, full, wantErr)
		}
	}
	c := dtOpen(t, dtDatabase(t, "projection.sqlite"))
	dtMust(c.Exec("CREATE TEMP TABLE mailbox_outbox(event_key,target_session_id,accepted_at,unpark,failure,accepted_ordinal,event_json)"))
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
	for _, kind := range []string{"turn", "outbox", "large"} {
		b.Run(kind, func(b *testing.B) {
			c := dtOpen(b, dtDatabase(b, "projection.sqlite"))
			dtMust(c.Exec("CREATE TEMP TABLE session_turn_usage(command_id,session_id,completed_ordinal,body); CREATE TEMP TABLE mailbox_outbox(event_key,target_session_id,accepted_at,unpark,failure,accepted_ordinal,event_json)"))
			n := 512
			if kind == "large" {
				n = 100 << 10
			}
			for i := range 32 {
				if kind == "turn" {
					dtMust(c.Exec("INSERT INTO session_turn_usage VALUES(?, 'child', ?, ?)", i, i, `{"raw_outcome":{"command_id":"abc`+fmt.Sprint(i)+`","completed_ordinal":4,"completed_at_ms":3,"outcome":{"kind":"completed","stop_reason":"done"},"extra":"`+strings.Repeat("x", n)+`"}}`))
				} else {
					key := fmt.Sprint(i)
					if kind == "large" {
						key = core.SubagentFinishedKeyPrefix + key
					}
					dtMust(c.Exec("INSERT INTO mailbox_outbox VALUES(?, 'child', NULL,0,NULL,NULL,?)", key, `{"created_at_ms":3,"body":{"type":"subagent_finished","report":{"output":"`+fmt.Sprint(i)+strings.Repeat("x", n)+`"}}}`))
				}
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
