package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestProviderFailedChildReportNamesItsTurnProfileAndBackoff(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	code := "limit"
	diagnostic := core.TurnDiagnostic{Message: "exceeded retry limit, last status: 429 Too Many Requests", Code: &code}
	conversation := core.MaterializedSessionEmpty("child-1")
	conversation.AppliedEventOrdinal = 9
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 9)
	turn := finishedTurnOutcome("task")
	turn.Outcome = core.TurnOutcomeKindRejected{Message: diagnostic.Message}
	turn.Diagnostic = &diagnostic
	conversation.LastTurnOutcome = &turn
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const profile = "provider_failed_child_report_names_its_turn_profile_and_backoff"
	if _, err := conn.Exec(`INSERT INTO session_turn_selections(session_id,command_id,profile,model) VALUES ('child-1','task',?1,'sol')`, profile); err != nil {
		t.Fatal(err)
	}
	backend, _ := activeReportBackend(nil)
	now := time.Now()
	health := accounts.ProfileHealthShared()
	health.Lock()
	health.Health.Record(profile, "sol", accounts.ProfileFaultRateLimited, &diagnostic, now)
	unhealthy := health.Health.Unhealthy(profile, "sol", now)
	if unhealthy == nil {
		health.Unlock()
		t.Fatal("missing backoff")
	}
	description := unhealthy.Describe()
	health.Unlock()
	expected := fmt.Sprintf("profile %s is %s.", profile, description)
	if err := backend.reconcileParentReports(t.Context(), "parent-1"); err != nil {
		t.Fatal(err)
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %#v, %v", events, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(events[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	body, ok := event.Body.(core.MailboxEventBodySubagentFinished)
	if !ok || body.Report.Output == nil || *body.Report.Output != expected {
		t.Fatalf("event = %#v, expected %q", event, expected)
	}
	var failure map[string]any
	if err := json.Unmarshal(body.Report.Failure, &failure); err != nil {
		t.Fatal(err)
	}
	if failure["summary"] != expected {
		t.Fatalf("failure = %#v", failure)
	}
	if !strings.Contains(core.RenderMailboxEvent(&event), "Failure: "+expected) {
		t.Fatalf("rendered = %s", core.RenderMailboxEvent(&event))
	}
}
