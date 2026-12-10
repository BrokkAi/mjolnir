package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: cba38b09c: ordinary report limits rejected a complete reviewer report.
func TestAChildHandsBackOneReportPerTurn(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	child, err := store.LoadSessionRecord("child-1")
	if err != nil || child == nil {
		t.Fatalf("child = %#v, %v", child, err)
	}
	child.Title = "child"
	if err := store.SaveSession(child); err != nil {
		t.Fatal(err)
	}
	view := continuationTestView("child-1", false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	accepted := uint64(3)
	view.Snapshot.Materialized.ActiveTurn = &core.MaterializedTurn{CommandID: "task", AcceptedOrdinal: &accepted, TurnStartPosition: 3, StartedAtMs: 1}
	backendFor := func(id string) *ApiBackend {
		view := core.DeepClone(view)
		script := &parkingScript{submitted: async.NewUnbounded[parkingSubmission]()}
		session := &parkingScriptedSession{parkingViewSession: parkingViewSession{id: id, view: view}, script: script, ordinal: 1}
		backend := NewApiBackend(client.NewSessionControl(parkingScriptedControl{session: session}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, newParkingTestExports(core.SessionStateRunning, nil, false))
		return &backend
	}
	call := func(backend *ApiBackend, id, request, message string) core.SubagentToolResult {
		closed := childReviewClosed
		return backend.executeSubagentToolPrepared(t.Context(), id, core.SubagentToolRequest{RequestID: request, Action: core.SubagentToolActionHandback{Message: message}}, nil, &closed, core.PeerEvidenceFromMailbox(false), nil)
	}
	backend := backendFor("child-1")
	message := strings.Repeat("é", core.MaxHandbackChars)
	first := call(backend, "child-1", "request", message)
	if first.IsError || !strings.Contains(first.Message, `"delivered": true`) {
		t.Fatalf("first = %#v", first)
	}
	recorded, err := store.LoadSubagentReport("child-1")
	if err != nil {
		t.Fatal(err)
	}
	if recorded.Handback == nil || recorded.Handback.CommandID != "task" || recorded.Handback.Message != message {
		t.Fatalf("recorded = %#v", recorded)
	}
	second := call(backend, "child-1", "request", "a second report")
	if second.IsError || !strings.Contains(second.Message, "already delivered") {
		t.Fatalf("second = %#v", second)
	}
	empty := call(backend, "child-1", "request", "  ")
	if !empty.IsError || !strings.Contains(empty.Message, "cannot be empty") {
		t.Fatalf("empty = %#v", empty)
	}
	long := call(backend, "child-1", "request", strings.Repeat("é", core.MaxHandbackChars+1))
	if !long.IsError || !strings.Contains(long.Message, "report directory") || !strings.Contains(long.Message, "4000") {
		t.Fatalf("long = %#v", long)
	}
	stranger := call(backend, "parent-1", "request", "a report")
	if !stranger.IsError || !strings.Contains(stranger.Message, "only for a Mjolnir sub-agent") {
		t.Fatalf("stranger = %#v", stranger)
	}
	for _, spec := range []struct {
		id   string
		kind core.SubagentKind
	}{{"reviewer-1", core.SubagentKindReviewer}, {"oracle-1", core.SubagentKindOracle}} {
		advisor := apiParentRecord(spec.id, "helper")
		relation, err := store.LoadSubagent("child-1")
		if err != nil || relation == nil {
			t.Fatalf("relation = %#v, %v", relation, err)
		}
		relation.Kind = spec.kind
		relation.ChildSessionID = spec.id
		relation.RequestKey = spec.id + "-request"
		if err := store.SaveSubagentSession(&advisor, relation); err != nil {
			t.Fatal(err)
		}
		advisorBackend := backendFor(spec.id)
		tooLong := call(advisorBackend, spec.id, spec.id+"-report", strings.Repeat("é", 65537))
		if !tooLong.IsError || !strings.Contains(tooLong.Message, "65536") {
			t.Fatalf("%s too long = %#v", spec.id, tooLong)
		}
		report, err := store.LoadSubagentReport(spec.id)
		if err != nil || report.Handback != nil {
			t.Fatalf("%s premature report = %#v, %v", spec.id, report, err)
		}
		title := "- [P1] Preserve the complete finding — src/lib.rs:1\n"
		full := title + strings.Repeat("é", 65536-len([]rune(title)))
		answer := call(advisorBackend, spec.id, spec.id+"-report", full)
		if answer.IsError {
			t.Fatalf("%s answer = %#v", spec.id, answer)
		}
		report, err = store.LoadSubagentReport(spec.id)
		if err != nil || report.Handback == nil || report.Handback.Message != full {
			t.Fatalf("%s report mismatch: %v", spec.id, err)
		}
		if spec.kind == core.SubagentKindReviewer {
			if _, ok := review.ReviewOutputVerdict(report.Handback.Message).(core.ReviewVerdictFindings); !ok {
				t.Fatal("review finding lost")
			}
		}
	}
}
