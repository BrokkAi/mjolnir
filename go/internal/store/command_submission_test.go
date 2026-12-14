package store

import (
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestCommandSubmissionDurableAcceptance(t *testing.T) {
	const child = "MJ_TEST_COMMAND_SUBMISSION_DURABLE"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestCommandSubmissionDurableAcceptance")).Env(child, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("session", "project")
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	db, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mailboxTestExec(t, db, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('session','historical',30,'{"accepted_ordinal":17}')`)
	mailboxTestExec(t, db, `INSERT INTO materialized_queued_prompts(session_id,ordinal,command_id,content_json,queued_at_ms) VALUES ('session',0,'mixed','[]',1), ('session',1,'queued-legacy','[]',1)`)
	mailboxTestExec(t, db, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('session','mixed',31,'{"accepted_ordinal":19}'), ('session','usage-legacy',32,'{}')`)
	for i, id := range []string{"user:legacy", core.HarnessTurnItemPrefix + "steered", core.ClearContextQueuedItemPrefix + "clear", core.ContextBoundaryPrefix + "oldclear", core.UserShellItemPrefix + "shell"} {
		mailboxTestExec(t, db, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json) VALUES ('session',?1,?2,1,1,'{}')`, id, i+40)
	}
	prompt := core.RelayCommandPrompt{}
	cases := []struct {
		id      string
		command core.RelayCommand
		want    CommandSubmissionState
	}{
		{"historical", prompt, CommandSubmissionStateAccepted{Value: 17}},
		{"mixed", prompt, CommandSubmissionStateAccepted{Value: 19}},
		{"queued-legacy", prompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"usage-legacy", prompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"legacy", prompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"steered", prompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"clear", prompt, CommandSubmissionStateAccepted{Value: 42}},
		{"clear", core.RelayCommandClearContext{}, CommandSubmissionStateAccepted{Value: 42}},
		{"oldclear", prompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"oldclear", core.RelayCommandClearContext{}, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"shell", core.RelayCommandRunUserShell{}, CommandSubmissionStateAccepted{Value: 44}},
		{"new", prompt, CommandSubmissionStatePending{}},
	}
	for _, tc := range cases {
		snapshot, err := ActorSubmissionCheckForCommand("session", nil, tc.id, tc.command)
		if err != nil || snapshot.Command != tc.want {
			t.Errorf("%s %T: got %#v, %v; want %#v", tc.id, tc.command, snapshot.Command, err, tc.want)
		}
		if _, ok := tc.command.(core.RelayCommandPrompt); ok {
			ordinal, found, err := LoadPromptAcceptance("session", tc.id)
			switch want := tc.want.(type) {
			case CommandSubmissionStateAccepted:
				if err != nil || !found || ordinal != want.Value {
					t.Errorf("%s load: %d %v %v", tc.id, ordinal, found, err)
				}
			case CommandSubmissionStateDeliveredWithoutOrdinal:
				if err == nil || err.Error() != DeliveredWithoutOrdinalMessage || found {
					t.Errorf("%s load: %d %v %v", tc.id, ordinal, found, err)
				}
			case CommandSubmissionStatePending:
				if err != nil || found {
					t.Errorf("%s load: %d %v %v", tc.id, ordinal, found, err)
				}
			}
		}
	}
}
