// Port of the tests in mj-store/src/database/startup.rs.

package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func startupTestDelivery(commandID string, groupID *string) StartupDelivery {
	return StartupDelivery{
		SessionID: "session-1",
		CommandID: commandID,
		StepJSON:  fmt.Sprintf(`{"Prompt":{"text":"%s"}}`, commandID),
		Phase:     "pending",
		GroupID:   groupID,
	}
}

func startupTestRemaining(t *testing.T) []string {
	t.Helper()
	connection, err := openReader(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	remaining, err := valuesQueryMap(connection, "SELECT command_id FROM startup_steps ORDER BY sequence", nil,
		func(rows *sql.Rows) (string, error) {
			var id string
			err := rows.Scan(&id)
			return id, err
		})
	if err != nil {
		t.Fatal(err)
	}
	return remaining
}

func TestSettledStepsLeaveTheTableOnceNothingWillReadThem(t *testing.T) {
	const child = "MJ_TEST_STARTUP_PRUNING"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::startup::tests",
			"TestSettledStepsLeaveTheTableOnceNothingWillReadThem",
		)).
			Env(child, "1").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	group := "group-1"
	if _, err := EnqueueStartupDeliveries([]StartupDelivery{startupTestDelivery("startup-ungrouped", nil)}); err != nil {
		t.Fatal(err)
	}
	if _, err := EnqueueStartupDeliveries([]StartupDelivery{startupTestDelivery("startup-grouped", &group)}); err != nil {
		t.Fatal(err)
	}
	ordinal := uint64(3)
	for _, id := range []string{"startup-ungrouped", "startup-grouped"} {
		if err := SetStartupDeliveryPhase(id, "delivering", nil); err != nil {
			t.Fatal(err)
		}
		if err := SetStartupDeliveryAccepted(id, &ordinal); err != nil {
			t.Fatal(err)
		}
		if err := SetStartupDeliveryPhase(id, "done", nil); err != nil {
			t.Fatal(err)
		}
	}
	if remaining := startupTestRemaining(t); !slices.Equal(remaining, []string{"startup-grouped"}) {
		t.Fatalf("an ungrouped step has no status reader once done; a group keeps its status for the API: %v", remaining)
	}
	if err := DismissStartupGroup("session-1", "group-1"); err != nil {
		t.Fatal(err)
	}
	if remaining := startupTestRemaining(t); len(remaining) != 0 {
		t.Fatalf("a dismissed group is gone: %v", remaining)
	}

	// A store upgraded from a build that kept settled rows is pruned at
	// start.
	connection, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec(`INSERT INTO startup_steps(session_id,group_id,command_id,step_json,phase)
                 VALUES ('session-1',NULL,'startup-legacy-done','{}','done'),
                        ('session-1','old','startup-legacy-dismissed','{}','dismissed'),
                        ('session-1','older','startup-superseded-done','{}','done'),
                        ('session-1','old','startup-legacy-failed','{}','failed'),
                        ('session-2','only','startup-latest-done','{}','done'),
                        ('session-3','prior','startup-exposed-done','{}','done'),
                        ('session-3','newest','startup-newest-dismissed','{}','dismissed'),
                        ('session-4','mixed','startup-mixed-done','{}','done'),
                        ('session-4','mixed','startup-mixed-pending','{}','pending'),
                        ('session-4','newer','startup-newer-pending','{}','pending'),
                        ('session-5',NULL,'prompt-done','{"Prompt":{"prompt":[]}}','done'),
                        ('session-5',NULL,'prompt-failed','{"Prompt":{"prompt":[]}}','failed'),
                        ('session-5',NULL,'prompt-dismissed','{"Prompt":{"prompt":[]}}','dismissed')`); err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
	if removed, err := PruneSettledStartupDeliveries(); err != nil || removed != 5 {
		t.Fatalf("first prune removed %d: %v", removed, err)
	}
	if removed, err := PruneSettledStartupDeliveries(); err != nil || removed != 0 {
		t.Fatalf("second prune removed %d: %v", removed, err)
	}
	if remaining := startupTestRemaining(t); !slices.Equal(remaining, []string{
		"startup-legacy-failed", "startup-latest-done", "startup-exposed-done",
		"startup-mixed-pending", "startup-newer-pending", "prompt-done", "prompt-failed", "prompt-dismissed",
	}) {
		t.Fatalf("a session's latest API group keeps its status until its client dismisses it; older settled groups are never read again: %v", remaining)
	}
}

func TestStartupStepPromptPreservesNilPromptAsNull(t *testing.T) {
	nilPromptJSON, err := json.Marshal(StartupStepPrompt{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nilPromptJSON), `"prompt":null`) {
		t.Fatalf("nil StartupStepPrompt.Prompt must encode as null, got %s", nilPromptJSON)
	}
	decodedNil, err := UnmarshalStartupStep(nilPromptJSON)
	if err != nil {
		t.Fatal(err)
	}
	promptNil, ok := decodedNil.(StartupStepPrompt)
	if !ok || promptNil.Text != "first" || promptNil.Prompt != nil {
		t.Fatalf("round-trip nil Prompt = %#v, want Prompt == nil", decodedNil)
	}

	emptyPromptJSON, err := json.Marshal(StartupStepPrompt{Text: "second", Prompt: []acpschema.ContentBlock{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(emptyPromptJSON), `"prompt":[]`) {
		t.Fatalf("non-nil empty StartupStepPrompt.Prompt must encode as [], got %s", emptyPromptJSON)
	}
	decodedEmpty, err := UnmarshalStartupStep(emptyPromptJSON)
	if err != nil {
		t.Fatal(err)
	}
	promptEmpty, ok := decodedEmpty.(StartupStepPrompt)
	if !ok || promptEmpty.Text != "second" || promptEmpty.Prompt == nil || len(promptEmpty.Prompt) != 0 {
		t.Fatalf("round-trip empty Prompt = %#v, want non-nil empty Prompt", decodedEmpty)
	}
}

func TestStartupStepPromptDismissPriorityItemRoundTripAndCompatibility(t *testing.T) {
	withoutItem, err := json.Marshal(StartupStepPrompt{Text: "ordinary"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(withoutItem), `"dismiss_priority_item"`) {
		t.Fatalf("ordinary startup prompt gained a dismissal field: %s", withoutItem)
	}

	item := "reply:session-1:message:with:colons"
	encoded, err := json.Marshal(StartupStepPrompt{Text: "quick reply", DismissPriorityItem: &item})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"dismiss_priority_item":"`+item+`"`) {
		t.Fatalf("startup prompt lost its dismissal subject: %s", encoded)
	}
	decoded, err := UnmarshalStartupStep(encoded)
	if err != nil {
		t.Fatal(err)
	}
	prompt, ok := decoded.(StartupStepPrompt)
	if !ok || prompt.DismissPriorityItem == nil || *prompt.DismissPriorityItem != item {
		t.Fatalf("round-trip dismissal subject = %#v", decoded)
	}
}

func startupRefusalImageDraft(images int) string {
	var text strings.Builder
	entries := []string{}
	for number := 1; number <= images; number++ {
		marker := fmt.Sprintf("[image %d]", number)
		entries = append(entries, fmt.Sprintf(`{"range":{"start":%d,"end":%d},"number":%d,"image":{}}`, text.Len(), text.Len()+len(marker), number))
		text.WriteString(marker)
	}
	return fmt.Sprintf(`%s{"text":%q,"images":[%s]}`, core.ChatDraftPrefix, text.String(), strings.Join(entries, ","))
}

func TestRefusedStartupInputEndsItsStepAndIsNeverLost(t *testing.T) {
	const child = "MJ_TEST_STARTUP_REFUSAL"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::startup::tests",
			"TestRefusedStartupInputEndsItsStepAndIsNeverLost",
		)).
			Env(child, "1").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	raw := dtRaw(t, DatabasePath())
	promptJSON := func(text, draft string) string {
		return string(dtMust(json.Marshal(StartupStepPrompt{Text: text, EncodedDraft: &draft})))
	}
	enqueue := func(sessionID, commandID, stepJSON string) {
		t.Helper()
		dtMust(EnqueueStartupDeliveries([]StartupDelivery{{SessionID: sessionID, CommandID: commandID, StepJSON: stepJSON}}))
	}
	sevenImages := startupRefusalImageDraft(7)
	malformed := `{"Prompt":{"text":"cut off`
	// The session's draft still lists this step and another as queued.
	queuedBeside := core.ChatDraftPrefix + strings.Replace(strings.TrimPrefix(sevenImages, core.ChatDraftPrefix), "{",
		`{"pending":[{"id":"command-listed-as-queued","startup_origin":{}},{"id":"other","startup_origin":{}}],`, 1)
	// Only the receipt list is damaged; the attached image is not.
	oneImage := startupRefusalImageDraft(1)
	damagedReceipts := core.ChatDraftPrefix + strings.Replace(strings.TrimPrefix(oneImage, core.ChatDraftPrefix), "{", `{"pending":5,`, 1)
	mergedDrafts := map[string]string{
		"merged":                    "typed since\n\nqueued",
		"damaged-receipts":          dtMust(core.MergeDrafts("typed since", oneImage)),
		"damaged-receipts-in-draft": dtMust(core.MergeDrafts(oneImage, "queued")),
	}
	for _, tc := range []struct{ name, sessionDraft, stepJSON, saved string }{
		{"merged", "typed since", promptJSON("queued", "queued"), ""},
		{"damaged-receipts", "typed since", promptJSON("[image 1]", damagedReceipts), ""},
		{"damaged-receipts-in-draft", damagedReceipts, promptJSON("queued", "queued"), ""},
		{"too-many-images", sevenImages, promptJSON("seven more", sevenImages), sevenImages},
		{"listed-as-queued", queuedBeside, promptJSON("seven more", sevenImages), sevenImages},
		{"empty-encoded-draft", core.ChatDraftPrefix + "broken", promptJSON("plain words", ""), "plain words"},
		{"unreadable-session-draft", core.ChatDraftPrefix + "broken", promptJSON("queued", "queued"), "queued"},
		{"unreadable-both", core.ChatDraftPrefix + "broken", promptJSON("plain words", core.ChatDraftPrefix+"also broken"), "plain words\n\n" + core.ChatDraftPrefix + "also broken"},
		{"malformed-step", "typed since", malformed, malformed},
		{"unknown-step", "typed since", `{"FromTheFuture":{"text":"words"}}`, `{"FromTheFuture":{"text":"words"}}`},
		{"empty-step", "typed since", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := session(tc.name, "project")
			record.DraftInput = tc.sessionDraft
			dtOK(t, SaveSession(&record))
			enqueue(tc.name, "command-"+tc.name, tc.stepJSON)
			// Losing the last write must leave nothing behind, so that the
			// same call can be repeated.
			dtMust(raw.Exec(`CREATE TRIGGER refuse_settlement BEFORE UPDATE OF phase ON startup_steps
				WHEN NEW.phase IN ('failed','dismissed') BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`))
			if _, err := RefuseStartupPrompt("command-"+tc.name, "refused"); err == nil {
				t.Fatal("a refusal that could not be saved reported success")
			}
			dtMust(raw.Exec("DROP TRIGGER refuse_settlement"))
			if step := dtMust(LoadStartupDelivery("command-" + tc.name)); step == nil || step.Phase != "pending" {
				t.Fatalf("a failed refusal changed the step: %+v", step)
			}
			drafts := func() (saved []string) {
				for _, draft := range dtMust(ListAllDetachedDrafts()) {
					if draft.SessionID != nil && *draft.SessionID == tc.name {
						saved = append(saved, dtMust(ReadDetachedDraft(draft.ID)).Text)
					}
				}
				return saved
			}
			if saved := drafts(); len(saved) != 0 || len(dtMust(LoadSessionNotices(tc.name))) != 0 {
				t.Fatalf("a failed refusal saved %q", saved)
			}

			refusal := dtMust(RefuseStartupPrompt("command-"+tc.name, "refused"))
			wantDraft, wantSaved := tc.sessionDraft, []string{}
			switch {
			case tc.saved != "":
				wantSaved = []string{tc.saved}
				if tc.name == "listed-as-queued" {
					wantDraft = dtMust(core.RemoveStartupReceipt(tc.sessionDraft, "command-"+tc.name))
				}
			case mergedDrafts[tc.name] != "":
				wantDraft = mergedDrafts[tc.name]
			}
			dtEqual(t, drafts(), wantSaved)
			var draft string
			dtOK(t, raw.QueryRow("SELECT draft_input FROM sessions WHERE session_id=?1", tc.name).Scan(&draft))
			if draft != wantDraft {
				t.Fatalf("session draft = %q, want %q", draft, wantDraft)
			}
			notices := dtMust(LoadSessionNotices(tc.name))
			if told := tc.saved != ""; refusal == nil || (refusal.Notice != nil) != told || (len(notices) == 1) != told {
				t.Fatalf("refusal %+v with notices %+v, want a notice: %v", refusal, notices, told)
			}
			if next := dtMust(NextStartupDelivery(tc.name)); next != nil {
				t.Fatalf("the refused step is still queued: %+v", next)
			}
			// Another caller that decided the same thing finds it done.
			if again := dtMust(RefuseStartupPrompt("command-"+tc.name, "refused")); again != nil {
				t.Fatalf("a settled step was refused again: %+v", again)
			}
			dtEqual(t, drafts(), wantSaved)
		})
	}
	// A step whose session is gone has nobody to return its input to.
	enqueue("deleted-session", "orphan", promptJSON("queued", "queued"))
	if refusal := dtMust(RefuseStartupPrompt("orphan", "refused")); refusal != nil {
		t.Fatalf("an orphaned step was refused: %+v", refusal)
	}
	if next := dtMust(NextStartupDelivery("deleted-session")); next != nil {
		t.Fatalf("an orphaned step stayed queued: %+v", next)
	}
}

func TestAFailedMoveReturnsItsPromptsOnceBesideUnreadableSteps(t *testing.T) {
	const child = "MJ_TEST_STARTUP_MOVE_REFUSAL"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::startup::tests",
			"TestAFailedMoveReturnsItsPromptsOnceBesideUnreadableSteps",
		)).
			Env(child, "1").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("moving", "project")
	record.DraftInput = core.ChatDraftPrefix + "broken"
	dtOK(t, SaveSession(&record))
	operation := moveTestOperation(&record)
	origin, other := operation.OperationID, "another-move"
	for _, step := range []struct{ id, json string }{
		{"unreadable", `{"Prompt":{"text":"cut off`},
		{"moved", string(dtMust(json.Marshal(StartupStepPrompt{Text: "for the destination", MoveOperationID: &origin})))},
		{"other", string(dtMust(json.Marshal(StartupStepPrompt{Text: "for another Move", MoveOperationID: &other})))},
	} {
		dtMust(EnqueueStartupDeliveries([]StartupDelivery{{SessionID: record.ID, CommandID: step.id, StepJSON: step.json}}))
	}
	operation.Phase = core.MovePhaseFailed
	for range 2 {
		dtOK(t, SaveMoveOperation(&operation))
		dtOK(t, RefusePendingMoveStartupPrompts(record.ID, origin, "Move failed"))
		saved := dtMust(ListAllDetachedDrafts())
		if len(saved) != 1 || saved[0].Text != "for the destination" {
			t.Fatalf("detached drafts = %+v, want the Move's prompt once", saved)
		}
	}
	dtEqual(t, startupTestRemaining(t), []string{"unreadable", "other"})
}

func TestMalformedSettledStepsDoNotStopStartupPruning(t *testing.T) {
	const child = "MJ_TEST_STARTUP_MALFORMED_PRUNING"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::startup::tests",
			"TestMalformedSettledStepsDoNotStopStartupPruning",
		)).
			Env(child, "1").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	raw := dtRaw(t, DatabasePath())
	group := "group-1"
	for _, step := range []struct {
		phase string
		group *string
	}{{"done", nil}, {"failed", nil}, {"dismissed", nil}, {"dismissed", &group}} {
		id := fmt.Sprintf("%s-%v", step.phase, step.group != nil)
		dtMust(EnqueueStartupDeliveries([]StartupDelivery{{SessionID: "session-1", CommandID: id, StepJSON: `{"Prompt":`, GroupID: step.group}}))
		dtMust(raw.Exec("UPDATE startup_steps SET phase=?2 WHERE command_id=?1", id, step.phase))
	}
	dtMust(EnqueueStartupDeliveries([]StartupDelivery{startupTestDelivery("still-pending", nil)}))
	if removed := dtMust(PruneSettledStartupDeliveries()); removed != 4 {
		t.Fatalf("pruned %d malformed steps, want 4", removed)
	}
	dtEqual(t, startupTestRemaining(t), []string{"still-pending"})
}
