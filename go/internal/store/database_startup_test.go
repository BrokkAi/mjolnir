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
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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

// Hard-won: #2996: steps that older builds left behind deleted sessions stayed for good, and every start read them.
func TestStepsLeftByDeletedSessionsAreRemovedInBatches(t *testing.T) {
	const child = "MJ_TEST_STARTUP_ORPHANS"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::startup::tests",
			"TestStepsLeftByDeletedSessionsAreRemovedInBatches",
		)).
			Env(child, "1").
			IsolatedStore(root).
			Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	live := session("live", "project")
	dtOK(t, SaveSession(&live))
	raw := dtRaw(t, DatabasePath())
	dtMust(raw.Exec(`INSERT INTO startup_steps(session_id,group_id,command_id,step_json,phase)
             VALUES ('gone-1','a','gone-done','{}','done'),
                    ('gone-1','a','gone-failed','{}','failed'),
                    ('gone-1','a','gone-dismissed','{}','dismissed'),
                    ('gone-2',NULL,'gone-pending','{}','pending'),
                    ('gone-2',NULL,'gone-receipt','{"Prompt":{"prompt":[]}}','done'),
                    ('zz-gone','c','last-gone','{}','done')`))
	// An existing session with far more steps than one batch may touch.
	dtMust(raw.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<50)
             INSERT INTO startup_steps(session_id,command_id,step_json,phase)
             SELECT 'live','live-'||i,'{"Prompt":{"prompt":[]}}','done' FROM n`))
	after := ""
	for batch, want := range []struct {
		next    string
		removed int
		more    bool
	}{
		{"", 2, true},       // the budget ends inside gone-1
		{"gone-1", 1, true}, // the rest of gone-1, then gone-2 has no budget left
		{"live", 1, true},   // gone-2 keeps its unfinished step, and one seek passes live
		{"zz-gone", 1, false},
	} {
		next, removed, more, err := PruneOrphanedStartupSteps(after, 3)
		dtOK(t, err)
		if next != want.next || removed != want.removed || more != want.more {
			t.Fatalf("batch %d = (%q, %d, %v), want %+v", batch, next, removed, more, want)
		}
		after = next
	}
	remaining := startupTestRemaining(t)
	// An unfinished step is recovery's to settle, whatever its session.
	if len(remaining) != 51 || remaining[0] != "gone-pending" || slices.Contains(remaining, "last-gone") {
		t.Fatalf("remaining steps = %v", remaining)
	}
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

func startupDetachedTexts(sessionID string) []string {
	var texts []string
	for _, draft := range dtMust(ListAllDetachedDrafts()) {
		if draft.SessionID != nil && *draft.SessionID == sessionID {
			texts = append(texts, dtMust(ReadDetachedDraft(draft.ID)).Text)
		}
	}
	slices.Sort(texts)
	return texts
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
	cleanImage := dtMust(core.RemoveStartupReceipt(damagedReceipts, "unused"))
	cleanQueued := dtMust(core.RemoveStartupReceipt(queuedBeside, "command-listed-as-queued"))
	for _, tc := range []struct{ name, sessionDraft, stepJSON, saved string }{
		{"unrelated-edit", "typed since", promptJSON("queued", "queued"), "queued"},
		{"damaged-receipts", "typed since", promptJSON("[image 1]", damagedReceipts), cleanImage},
		{"damaged-receipts-in-draft", damagedReceipts, promptJSON("queued", "queued"), "queued"},
		{"too-many-images", sevenImages, promptJSON("seven more", sevenImages), sevenImages},
		{"listed-as-queued", queuedBeside, promptJSON("seven more", queuedBeside), cleanQueued},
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
			if _, err := RefuseStartupPrompt("command-"+tc.name, "refused", l10n.Msg("%s", "refused")); err == nil {
				t.Fatal("a refusal that could not be saved reported success")
			}
			dtMust(raw.Exec("DROP TRIGGER refuse_settlement"))
			if step := dtMust(LoadStartupDelivery("command-" + tc.name)); step == nil || step.Phase != "pending" {
				t.Fatalf("a failed refusal changed the step: %+v", step)
			}
			if saved := startupDetachedTexts(tc.name); len(saved) != 0 || len(dtMust(LoadSessionNotices(tc.name))) != 0 {
				t.Fatalf("a failed refusal saved %q", saved)
			}

			refusal := dtMust(RefuseStartupPrompt("command-"+tc.name, "refused", l10n.Msg("%s", "refused")))
			wantDraft, wantSaved := tc.sessionDraft, []string{}
			if tc.saved != "" {
				wantSaved = []string{tc.saved}
			}
			switch tc.name {
			case "listed-as-queued":
				wantDraft = cleanQueued
			case "damaged-receipts-in-draft":
				wantDraft = cleanImage
			}
			dtEqual(t, startupDetachedTexts(tc.name), wantSaved)
			var draft string
			dtOK(t, raw.QueryRow("SELECT draft_input FROM sessions WHERE session_id=?1", tc.name).Scan(&draft))
			if draft != wantDraft {
				t.Fatalf("session draft = %q, want %q", draft, wantDraft)
			}
			// Wherever the input went, the conversation is told once, in a
			// fixed sentence that never holds the refusal, and a step with no
			// input tells nothing.
			notices := dtMust(LoadSessionNotices(tc.name))
			if told := tc.name != "empty-step"; refusal == nil || (refusal.Notice != nil) != told || (len(notices) == 1) != told {
				t.Fatalf("refusal %+v with notices %+v, want a notice: %v", refusal, notices, told)
			}
			if next := dtMust(NextStartupDelivery(tc.name)); next != nil {
				t.Fatalf("the refused step is still queued: %+v", next)
			}
			// Another caller that decided the same thing finds it done.
			if again := dtMust(RefuseStartupPrompt("command-"+tc.name, "refused", l10n.Msg("%s", "refused"))); again != nil {
				t.Fatalf("a settled step was refused again: %+v", again)
			}
			dtEqual(t, startupDetachedTexts(tc.name), wantSaved)
		})
	}
	for _, tc := range []struct {
		name     string
		inherits bool
	}{
		{"new", false},
		{"inherited", true},
	} {
		t.Run("acceptance retry after failed Move with identical "+tc.name+" prompt", func(t *testing.T) {
			record := session("retry-"+tc.name, "project")
			record.DraftInput = "same text"
			dtOK(t, SaveSession(&record))
			a := StartupStepPrompt{Text: record.DraftInput, EncodedDraft: &record.DraftInput, InheritedDraft: &record.DraftInput}
			id := "A-" + tc.name
			enqueue(record.ID, id, string(dtMust(json.Marshal(a))))
			dtOK(t, SetStartupDeliveryPhase(id, "delivering", nil))

			// The worker accepted A, but its ordinal cannot yet be recorded.
			ordinal := uint64(1)
			dtMust(raw.Exec(`CREATE TRIGGER block_acceptance BEFORE UPDATE OF phase ON startup_steps
			WHEN NEW.phase='accepted'
			BEGIN SELECT RAISE(ABORT, 'injected acceptance failure'); END`))
			t.Cleanup(func() { _, _ = raw.Exec("DROP TRIGGER IF EXISTS block_acceptance") })
			for range 2 {
				if err := SetStartupDeliveryAccepted(id, &ordinal); err == nil || !strings.Contains(err.Error(), "injected acceptance failure") {
					t.Fatalf("recording A's acceptance returned %v", err)
				}
			}

			operation := moveTestOperation(&record)
			operation.OperationID = "move-" + tc.name
			dtOK(t, SaveMoveOperation(&operation))
			b := StartupStepPrompt{Text: record.DraftInput, EncodedDraft: &record.DraftInput, MoveOperationID: &operation.OperationID}
			wantSeed := record.DraftInput
			if tc.inherits {
				b.InheritedDraft = &record.DraftInput
				wantSeed = ""
			}
			enqueue(record.ID, "B-"+tc.name, string(dtMust(json.Marshal(b))))
			operation.Phase = core.MovePhaseFailed
			dtOK(t, SaveMoveOperation(&operation))
			check := func(stage, want string) {
				t.Helper()
				seed := dtMust(LoadSessionRecord(record.ID)).DraftInput
				detached := startupDetachedTexts(record.ID)
				t.Logf("%s: seed=%q detached=%q", stage, seed, detached)
				dtEqual(t, seed, want)
				dtEqual(t, detached, []string{b.Text})
			}
			check("after Move failure", wantSeed)

			// A's retry clears any remaining inherited seed. B is independently recoverable.
			dtMust(raw.Exec("DROP TRIGGER block_acceptance"))
			dtOK(t, SetStartupDeliveryAccepted(id, &ordinal))
			check("after A's acceptance retry", "")
		})
	}
	t.Run("delayed first terminal save", func(t *testing.T) {
		record := session("inherited", "project")
		record.DraftInput = "queued"
		dtOK(t, SaveSession(&record))
		step := StartupStepPrompt{Text: record.DraftInput, InheritedDraft: &record.DraftInput}
		enqueue(record.ID, "inherited-command", string(dtMust(json.Marshal(step))))
		dtMust(RefuseStartupPrompt("inherited-command", "refused", l10n.Msg("%s", "refused")))
		if seed := dtMust(LoadSessionRecord(record.ID)).DraftInput; seed != "" {
			t.Fatalf("inherited draft still present after refusal: %q", seed)
		}
		// The terminal sent its first empty save when it queued the seed.
		dtOK(t, SaveTerminalDraft(record.ID, "terminal", 1234, 1, core.DetachedSessionDraft{InheritedInput: &record.DraftInput}))
		dtEqual(t, startupDetachedTexts(record.ID), []string{record.DraftInput})
	})
	// A step whose session is gone has nobody to return its input to.
	enqueue("deleted-session", "orphan", promptJSON("queued", "queued"))
	if refusal := dtMust(RefuseStartupPrompt("orphan", "refused", l10n.Msg("%s", "refused"))); refusal != nil {
		t.Fatalf("an orphaned step was refused: %+v", refusal)
	}
	if next := dtMust(NextStartupDelivery("deleted-session")); next != nil {
		t.Fatalf("an orphaned step stayed queued: %+v", next)
	}
}

// Saving a failed or cancelled Move saves each prompt and notice once.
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
	noticeText := l10n.For("fr").T("A queued prompt was refused and saved as a detached draft. To recover it, open Workspaces in the terminal dashboard, select this workspace, and choose Drafts.")
	for _, test := range []struct {
		id, draft string
		phase     core.MovePhase
	}{
		{"failed", core.ChatDraftPrefix + "broken", core.MovePhaseFailed},
		{"cancelled", "", core.MovePhaseCancelled},
	} {
		record := session(test.id, "project")
		record.DraftInput = test.draft
		dtOK(t, SaveSession(&record))
		operation := moveTestOperation(&record)
		operation.OperationID = "move-" + test.id
		origin, other := operation.OperationID, "another-move"
		for _, step := range []struct{ id, json string }{
			{test.id + "-unreadable", `{"Prompt":{"text":"cut off`},
			{test.id + "-moved", string(dtMust(json.Marshal(StartupStepPrompt{Text: "for the destination", MoveOperationID: &origin})))},
			{test.id + "-other", string(dtMust(json.Marshal(StartupStepPrompt{Text: "for another Move", MoveOperationID: &other})))},
		} {
			dtMust(EnqueueStartupDeliveries([]StartupDelivery{{SessionID: record.ID, CommandID: step.id, StepJSON: step.json}}))
		}
		operation.Phase = test.phase
		// The Move's error is its raw diagnostic, which the conversation is
		// never shown.
		raw := "ssh: exit status 255: /var/lib/mjolnir/workers/" + test.id
		operation.Error = &raw
		for range 2 {
			dtOK(t, SaveMoveOperation(&operation))
			// Saving the failure already returned the prompt; nothing is left.
			dtOK(t, RefusePendingMoveStartupPrompts(record.ID, origin, "Move failed", l10n.Msg("%s", "Move failed")))
			saved := dtMust(LoadSessionRecord(record.ID))
			dtEqual(t, startupDetachedTexts(record.ID), []string{"for the destination"})
			dtEqual(t, saved.DraftInput, test.draft)
			var told []string
			for _, notice := range dtMust(LoadSessionNotices(record.ID)) {
				told = append(told, notice.Words.In(l10n.For("fr")))
			}
			dtEqual(t, told, []string{noticeText})
		}
		if test.phase == core.MovePhaseFailed {
			// A notice stored before the sentence was fixed still names the
			// merge error and still reads in each reader's language.
			legacy := l10n.Msg("A queued prompt could not be added to your draft: %s. It was saved as a detached draft. To recover it, open Workspaces in the terminal dashboard, select this workspace, and choose Drafts.", "merge error")
			for _, lang := range []l10n.Language{"fr", "es", "pt-BR"} {
				if got := legacy.In(l10n.For(lang)); got == legacy.English() || !strings.Contains(got, "merge error") {
					t.Fatalf("a stored detached-draft notice reads %q in %s", got, lang)
				}
			}
		}
		if test.phase != core.MovePhaseCancelled {
			continue
		}
		first := dtMust(LoadSessionNotices(record.ID))
		returnLate := func(id string) {
			t.Helper()
			step := string(dtMust(json.Marshal(StartupStepPrompt{Text: id, MoveOperationID: &origin})))
			dtMust(EnqueueStartupDeliveries([]StartupDelivery{{SessionID: record.ID, CommandID: id, StepJSON: step}}))
		}
		// A prompt queued late for the same Move is returned by the lifecycle
		// while the first line is still undelivered. It is its own return, told
		// by its own line.
		returnLate("late")
		dtOK(t, RefusePendingMoveStartupPrompts(record.ID, origin, "Move failed", l10n.Msg("%s", "Move failed")))
		dtEqual(t, startupDetachedTexts(record.ID), []string{"for the destination", "late"})
		both := dtMust(LoadSessionNotices(record.ID))
		if len(both) != 2 || both[0].CommandID != first[0].CommandID || both[1].CommandID == first[0].CommandID || both[1].Words.In(l10n.For("fr")) != noticeText {
			t.Fatalf("notices after the late return = %+v, want the first and one new %q", both, noticeText)
		}
		// Once those lines are recorded, a retry of the same Move that fails
		// again is told again, under a new identity.
		for _, notice := range both {
			dtOK(t, DeleteSessionNotice(notice.CommandID))
		}
		returnLate("retry")
		dtOK(t, SaveMoveOperation(&operation))
		retold := dtMust(LoadSessionNotices(record.ID))
		if len(retold) != 1 || retold[0].CommandID == both[0].CommandID || retold[0].CommandID == both[1].CommandID || retold[0].Words.In(l10n.For("fr")) != noticeText {
			t.Fatalf("notices after the retry = %+v, want one new %q", retold, noticeText)
		}
		// A return with nothing left to return tells nothing.
		dtOK(t, RefusePendingMoveStartupPrompts(record.ID, origin, "Move failed", l10n.Msg("%s", "Move failed")))
		dtEqual(t, dtMust(LoadSessionNotices(record.ID)), retold)
	}
	dtEqual(t, startupTestRemaining(t), []string{"failed-unreadable", "failed-other", "cancelled-unreadable", "cancelled-other"})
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

// A refused prompt stored before revision 231 reads in English. A Move that
// fails or is cancelled now records its refusal's words beside the unchanged
// English error, so the terminal words it in its own language.
func TestRefusedStartupPromptWordsForwardMigration(t *testing.T) {
	const child = "MJ_TEST_STARTUP_REFUSAL_WORDS"
	if _, ok := os.LookupEnv(child); !ok {
		root := t.TempDir()
		targets.NewIsolatedTest(targets.TestName(
			"mj_store::database::startup::tests",
			"TestRefusedStartupPromptWordsForwardMigration",
		)).
			Env(child, "1").
			IsolatedStore(root).
			Run(t)
		return
	}
	promptJSON := func(text string, origin *string) string {
		return string(dtMust(json.Marshal(StartupStepPrompt{
			Text:            text,
			Prompt:          []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}},
			EncodedDraft:    &text,
			MoveOperationID: origin,
		})))
	}
	const oldReason = "Move failed: the destination was not ready"
	previous, err := openWriter(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	dtMust(previous.Exec("INSERT INTO startup_steps(session_id,command_id,step_json,phase,error) VALUES('old','old-refused',?1,'failed',?2)",
		promptJSON("before the upgrade", nil), oldReason))
	dtMust(previous.Exec("ALTER TABLE startup_steps DROP COLUMN error_words"))
	rewindSchemaMetadata(t, previous, startupRefusalWordsRevision-1)
	dtOK(t, previous.Close())

	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	french := l10n.For("fr")
	refused := func(sessionID, commandID string) wiretypes.StartupPromptOutcomeRefused {
		t.Helper()
		outcome := dtMust(StartupPromptOutcomes(sessionID, []string{commandID}))[commandID]
		decoded := dtMust(wiretypes.UnmarshalStartupPromptOutcomeJSON(dtMust(json.Marshal(outcome))))
		refused, ok := decoded.(wiretypes.StartupPromptOutcomeRefused)
		if !ok {
			t.Fatalf("%s outcome = %#v", commandID, decoded)
		}
		return refused
	}
	if old := refused("old", "old-refused"); old.EncodedDraft != "before the upgrade" || old.Reason != oldReason || old.Words != nil || old.ReasonIn(french) != oldReason {
		t.Fatalf("a refusal stored before the migration = %#v", old)
	}

	failedMove := func(sessionID, draft string, phase core.MovePhase, failure *string) string {
		t.Helper()
		record := session(sessionID, "project")
		record.DraftInput = draft
		dtOK(t, SaveSession(&record))
		operation := moveTestOperation(&record)
		operation.OperationID = sessionID + "-move"
		commandID := sessionID + "-prompt"
		dtMust(EnqueueStartupDeliveries([]StartupDelivery{{SessionID: sessionID, CommandID: commandID, StepJSON: promptJSON("for the destination", &operation.OperationID)}}))
		operation.Phase, operation.Error = phase, failure
		dtOK(t, SaveMoveOperation(&operation))
		return commandID
	}

	failed := refused("failed", failedMove("failed", "", core.MovePhaseFailed, nil))
	if failed.Reason != oldReason || failed.EncodedDraft != "" {
		t.Fatalf("a failed Move's refusal = %#v", failed)
	}
	if want := french.F("Move failed: %s", french.T("the destination was not ready")); failed.ReasonIn(french) != want {
		t.Fatalf("a failed Move's refusal reads %q in French, want %q", failed.ReasonIn(french), want)
	}

	// A damaged session seed still has a private diagnostic.
	cause := "the destination profile was refused"
	cancelled := refused("cancelled", failedMove("cancelled", core.ChatDraftPrefix+"broken", core.MovePhaseCancelled, &cause))
	prefix := "Move was cancelled: " + cause + "; it was saved as a detached draft because "
	unmerged, ok := strings.CutPrefix(cancelled.Reason, prefix)
	if !ok || unmerged == "" || cancelled.EncodedDraft != "" {
		t.Fatalf("a cancelled Move's refusal = %#v, want reason starting %q", cancelled, prefix)
	}
	want := french.F("%s; it was saved as a detached draft because %s", french.F("Move was cancelled: %s", cause), unmerged)
	if got := cancelled.ReasonIn(french); got != want || strings.Contains(got, "Move was cancelled") {
		t.Fatalf("a cancelled Move's refusal reads %q in French, want %q", got, want)
	}
}
