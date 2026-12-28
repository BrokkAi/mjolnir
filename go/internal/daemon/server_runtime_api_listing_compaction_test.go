package daemon

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Completed children 0–6 lack a matching accepted report, 7 has a
// correction, and 8–10 have ordinary reports with different work facts.
const (
	listingCorrection    = 7
	listingLookup        = 10
	listingRunning       = listingLookup + 1
	listingLaunchError   = listingRunning + 1
	listingStopped       = listingLaunchError + 1
	listingFailedCarrier = listingStopped + 1
	listingChildCount    = listingFailedCarrier + 2 // with and without a pre-notice failure
)

func listingChildID(i int) string { return fmt.Sprintf("a081be22%024x", i) }

func listingCompactionFixture(t *testing.T) (*ApiBackend, string, string) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	parent := apiParentRecord("ef81281ad78401fc9ed5b13359abc321", "claude-lead")
	check(store.SaveSession(&parent))
	conn, err := store.OpenConnection(store.DatabasePath())
	check(err)
	defer conn.Close()
	exec := func(q string, a ...any) { t.Helper(); _, err := conn.Exec(q, a...); check(err) }
	encode := func(a any) string { b, e := json.Marshal(a); check(e); return string(b) }
	model, effort := "gpt-5.4", "high"
	now := uint64(core.EpochMillis())
	for i := range listingChildCount {
		id := listingChildID(i)
		r := apiParentRecord(id, "codex-primary")
		r.TargetTemplateID = "linux-builder"
		task := fmt.Sprintf("Check mailbox replay after restart, shard %03d", i)
		r.Title = fmt.Sprintf("Verify checkpoint delivery on Linux %03d", i)
		r.State = core.SessionStateRunning
		switch {
		case i < listingRunning:
			r.State = core.SessionStateParked
		case i == listingLaunchError:
			r.State = core.SessionStateError
			msg := "Failed to resume workspace on linux-builder: worker connection closed during startup"
			r.LastError = &msg
		case i == listingStopped:
			r.State = core.SessionStateStopped
		}
		rel := core.SubagentRecord{Kind: core.SubagentKindWorker, ParentSessionID: parent.ID, ChildSessionID: id, TaskName: task, ProfileID: r.LastProfile, RequestKey: fmt.Sprintf("%032x", 5000+i), Model: &model, Effort: &effort, HandbackTool: true, InitialPrompt: task, CreatedAt: "2026-12-24T12:00:00Z"}
		if i < listingRunning && i != 5 {
			rel.ReportedFinish = &core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTurn, StartPosition: 3, CompletedOrdinal: 99, State: "completed"}
		}
		check(store.SaveSubagentSession(&r, &rel))
		if i == listingLaunchError || i == listingStopped {
			continue
		}
		c := core.MaterializedSessionEmpty(id)
		c.AppliedEventOrdinal = 99
		c.AppliedEventDigest = fmt.Sprintf("%064x", i+1)
		cmd := "mailbox-wake-" + id
		turn := finishedTurnOutcome(cmd)
		turn.CompletedOrdinal = 99
		turn.CompletedAtMs = int64(now) - 5000
		if i < listingRunning {
			facts := observedWorkFixture()
			w := core.WorktreeFacts{Directory: "/workspace/" + id + "/mjolnir", Branch: facts.Worktree.Known().Branch, Head: facts.Worktree.Known().Head}
			p := core.ProcessFacts{}
			if i%4 == 0 {
				for j := range 4 {
					proc := facts.Processes.Known().Shown[0]
					proc.Pid += uint32(j)
					proc.Detached = j%2 == 0
					proc.Command = fmt.Sprintf("go test -race -count=%d ./internal/daemon -run %s", j+1, strings.Repeat("TestCheckpointDeliveryAfterRestart|", 5))[:core.CommandChars]
					p.Shown = append(p.Shown, proc)
					p.Running++
				}
			}
			if i%4 < 2 {
				w.Changed = 11
				w.Modified = 11
				w.Omitted = 3
				for j := range core.ShownPaths {
					w.Shown = append(w.Shown, core.ChangedPath{Status: "M", Path: fmt.Sprintf("go/internal/daemon/server_runtime_api_mailbox_%d_test.go", j)})
				}
			}
			facts.Worktree = core.ObservedKnown(w)
			facts.Processes = core.ObservedKnown(p)
			turn.WorkFacts = &facts
			// Seven exceptions to the usual accepted report with identical facts.
			if i != 5 {
				observed := facts
				report := core.SubagentFinishedReport{ChildSessionID: id, TaskName: task, State: "completed", Finished: true, Facts: &observed}
				var accepted, ordinal, failure any
				accepted, ordinal = "2026-12-24T13:00:00Z", i+1
				switch i {
				case 0:
					accepted, ordinal = nil, nil // still queued
				case 1:
					report.Facts = nil // older report format
				case 2:
					observed.ObservedAtMs--
				case 4:
					accepted, ordinal, failure = nil, nil, "delivery failed"
				case 6:
					report.Oracle = true
				}
				key := core.SubagentReportKey(parent.ID, id, rel.ReportedFinish)
				if i == listingCorrection {
					key = core.SubagentUnansweredCorrectionKey(parent.ID, id, rel.ReportedFinish)
				}
				event := core.MailboxEvent{Key: key, Source: "child", Wake: true, CreatedAtMs: now, Body: core.MailboxEventBodySubagentFinished{Report: &report}}
				exec("INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at,accepted_at,accepted_ordinal,failure) VALUES (?,?,?,1,?,?,?,?)", key, parent.ID, encode(event), "2026-12-24T12:59:59Z", accepted, ordinal, failure)
				if i == 3 {
					exec("INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms,discarded_reason) VALUES (?,?,?,?)", parent.ID, key, now, store.MailboxClearedReason)
				}
			}
			c.LastTurnOutcome = &turn
		} else if i == listingRunning {
			c.ActiveTurn = &core.MaterializedTurn{CommandID: cmd, AcceptedOrdinal: turn.AcceptedOrdinal, TurnStartPosition: 4, StartedAtMs: int64(now) - 10000}
		} else {
			turn.Outcome = core.TurnOutcomeKindRejected{Message: "ACP prompt returned no session updates"}
			c.LastTurnOutcome = &turn
		}
		check(store.SaveMaterializedSession(&c))
		if i < listingRunning {
			ok, e := store.RecordSubagentHandback(id, &core.SubagentHandback{CommandID: cmd, Message: "Verified replay and ran the targeted suite.", RecordedAtMs: int64(now) - 5100})
			check(e)
			if !ok {
				t.Fatal("missing handback")
			}
		}
		usage := func(turn core.MaterializedTurnOutcome) {
			exec("INSERT OR REPLACE INTO session_turn_usage VALUES (?,?,?,?,?)", id, turn.CommandID, turn.CompletedOrdinal, turn.TurnStartPosition, encode(map[string]any{"raw_outcome": turn}))
		}
		n := 0
		mail := func(path, carrier any, ack, queued bool) {
			n++
			key := fmt.Sprintf("subagent-message-%032x", i*100+n)
			event := core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: now - 100000 + uint64(n), Body: core.MailboxEventBodyParentMessage{Text: "Check the restart case too."}}
			var accepted, ord any
			if !queued {
				accepted = "2026-12-24T13:00:00Z"
				ord = n
			}
			exec("INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at,accepted_at,accepted_ordinal) VALUES (?,?,?,1,1,?,?,?)", key, id, encode(event), "2026-12-24T12:59:59Z", accepted, ord)
			if !queued {
				exec("INSERT INTO mailbox_delivery_state(session_id,event_key,from_parent,delivery_path,carrier_command_id,explicitly_acknowledged,updated_at_ms,accepted_ordinal) VALUES (?,?,1,?,?,?,?,?)", id, key, path, carrier, ack, now, ord)
			}
		}
		switch {
		case i < listingRunning:
			for range 4 + i%7 {
				mail("tool_hook", nil, true, false)
			}
			old := finishedTurnOutcome("mailbox-wake-" + fmt.Sprintf("%032x", 1000+i))
			old.Outcome = core.TurnOutcomeKindCompleted{StopReason: core.PromptUnansweredStopReason}
			usage(old)
			mail("wake", old.CommandID, false, false)
			if i%2 == 0 {
				mail("wake", old.CommandID, false, false)
			}
			if i%6 == 0 {
				old.CommandID += "f"
				old.CompletedOrdinal = 25
				old.Outcome = core.TurnOutcomeKindRejected{Message: "Worker disconnected during prompt"}
				usage(old)
				mail("wake", old.CommandID, false, false)
			}
		case i == listingRunning:
			mail("wake", cmd, false, false)
			mail(nil, nil, false, false)
			for range 2 {
				mail(nil, nil, false, true)
			}
		default:
			if i == listingFailedCarrier {
				// Delivery failed before its notice could be queued.
				mail(nil, nil, false, true)
				exec("UPDATE mailbox_outbox SET failure=? WHERE target_session_id=?", "recipient closed", id)
			}
			usage(turn)
			mail("wake", cmd, false, false)
			interrupted := finishedTurnOutcome("mailbox-wake-" + fmt.Sprintf("%032x", 900+i))
			interrupted.Outcome = core.TurnOutcomeKindInterrupted{Message: "stopped"}
			usage(interrupted)
			mail("wake", interrupted.CommandID, false, false)
		}
	}
	backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, listingExports{projection: listingProjection(t, 1)})
	return &backend, parent.ID, listingChildID(listingLookup)
}

// Hard-won: #1871: delivery history and repeated finish facts overflowed the relay frame.
func TestListAgentsOfManyChildrenLeavesOutOnlyWhatTheParentAlreadyHas(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, parent, lookup := listingCompactionFixture(t)
	type delivery struct{ Status, Error string }
	type entry struct {
		ID            string            `json:"child_session_id"`
		Spawn         string            `json:"spawn_request_id"`
		Messages      []json.RawMessage `json:"message_deliveries"`
		Inputs        []json.RawMessage `json:"input_deliveries"`
		Pending       []string          `json:"pending_messages"`
		PendingInputs []string          `json:"pending_inputs"`
		Omitted       *int              `json:"omitted_delivered_count"`
		Facts         struct {
			Finish struct {
				Age      *int `json:"observed_secs_ago"`
				InReport bool `json:"in_report"`
				Lines    []string
			}
		}
		Worktree json.RawMessage
	}
	list := func(action core.SubagentToolActionListAgents, want int) map[string]entry {
		t.Helper()
		res := backend.executeSubagentToolPrepared(t.Context(), parent, core.SubagentToolRequest{RequestID: "list", Action: action}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
		if res.IsError {
			t.Fatal(res.Message)
		}
		var listing struct{ Agents []entry }
		if err := json.Unmarshal([]byte(res.Message), &listing); err != nil {
			t.Fatal(err)
		}
		entries := map[string]entry{}
		for _, a := range listing.Agents {
			if !reflect.DeepEqual(a.Messages, a.Inputs) || !reflect.DeepEqual(a.Pending, a.PendingInputs) {
				t.Fatalf("%s: delivery aliases differ", a.ID)
			}
			entries[a.ID] = a
		}
		if len(entries) != want {
			t.Fatalf("got %d entries, want %d", len(entries), want)
		}
		return entries
	}
	counts := func(a entry) map[string]int {
		got := map[string]int{}
		for _, raw := range a.Messages {
			var d delivery
			if err := json.Unmarshal(raw, &d); err != nil {
				t.Fatal(err)
			}
			got[d.Status]++
			if d.Status == "failed" {
				got[d.Error]++
			}
		}
		return got
	}
	entries := list(core.SubagentToolActionListAgents{}, listingChildCount-1)
	for i := range listingChildCount {
		if i == listingStopped {
			continue
		}
		a, ok := entries[listingChildID(i)]
		if !ok {
			t.Fatalf("child %d missing", i)
		}
		want := map[string]int{}
		switch {
		case i < listingRunning:
			finish := a.Facts.Finish
			if finish.Age == nil || a.Worktree == nil || finish.InReport != (i >= listingCorrection) || (i >= listingCorrection && finish.Lines != nil) || (i < listingCorrection && len(finish.Lines) == 0) {
				t.Errorf("child %d: in_report=%v lines=%d", i, finish.InReport, len(finish.Lines))
			}
			if a.Omitted == nil || *a.Omitted != 4+i%7 {
				t.Errorf("child %d: expected %d omitted successes", i, 4+i%7)
			}
			want["unanswered"] = 2 - i%2
			if i%6 == 0 {
				want["failed"] = 1
				want["Worker disconnected during prompt"] = 1
			}
		case i == listingRunning:
			want = map[string]int{"sent": 1, "accepted": 1, "queued": 2}
			if len(a.Pending) != 2 {
				t.Errorf("child %d pending=%v", i, a.Pending)
			}
		case i >= listingFailedCarrier:
			want = map[string]int{"unknown": 1, "failed": 1, "ACP prompt returned no session updates": 1}
			if i == listingFailedCarrier {
				want["failed"]++
				want["recipient closed"] = 1
			}
		}
		if got := counts(a); !reflect.DeepEqual(got, want) {
			t.Errorf("child %d deliveries %v, want %v", i, got, want)
		}
	}
	spawn := entries[lookup].Spawn
	for _, action := range []core.SubagentToolActionListAgents{{ChildSessionID: &lookup}, {SpawnRequestID: &spawn}} {
		a := list(action, 1)[lookup]
		var ordinals []int
		for _, raw := range a.Messages {
			var row struct {
				Status  string
				Ordinal int `json:"accepted_ordinal"`
			}
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			if row.Status == "acknowledged" {
				ordinals = append(ordinals, row.Ordinal)
			}
		}
		if !reflect.DeepEqual(ordinals, []int{5, 6, 7}) || a.Omitted == nil || *a.Omitted != 4 || a.Facts.Finish.InReport || len(a.Facts.Finish.Lines) == 0 || !reflect.DeepEqual(counts(a), map[string]int{"acknowledged": 3, "unanswered": 2}) {
			t.Errorf("identity lookup for child %s: %v, acknowledged ordinals=%v, lines=%d", a.ID, counts(a), ordinals, len(a.Facts.Finish.Lines))
		}
	}
}
