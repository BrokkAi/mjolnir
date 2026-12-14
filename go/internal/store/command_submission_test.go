package store

import (
	"encoding/json"
	"os"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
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
	// The historical rows below are all within this projected frontier.
	db, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mailboxTestExec(t, db, `UPDATE materialized_sessions SET applied_event_ordinal=100 WHERE session_id='session'`)

	mailboxTestExec(t, db, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('session','historical',30,'{"accepted_ordinal":17}')`)
	mailboxTestExec(t, db, `INSERT INTO materialized_queued_prompts(session_id,ordinal,command_id,content_json,queued_at_ms) VALUES ('session',0,'mixed','[]',1), ('session',1,'queued-legacy','[]',1)`)
	mailboxTestExec(t, db, `INSERT INTO materialized_queued_prompts(session_id,ordinal,command_id,content_json,queued_at_ms,kind_json) VALUES ('session',2,'config','[]',1,'{"set_config":{"key":"model","value":"x"}}')`)
	mailboxTestExec(t, db, `INSERT INTO materialized_queued_prompts(session_id,ordinal,command_id,content_json,queued_at_ms,kind_json) VALUES ('session',3,'config-history','[]',1,'{"set_config":{"key":"model","value":"x"}}')`)
	mailboxTestExec(t, db, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('session','config-history',30,'{}')`)
	mailboxTestExec(t, db, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('session','mixed',31,'{"accepted_ordinal":19}'), ('session','usage-legacy',32,'{}')`)
	for i, id := range []string{"user:legacy", core.HarnessTurnItemPrefix + "steered", core.ClearContextQueuedItemPrefix + "clear", core.ContextBoundaryPrefix + "oldclear", core.UserShellItemPrefix + "shell"} {
		mailboxTestExec(t, db, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json) VALUES ('session',?1,?2,1,1,'{}')`, id, i+40)
	}
	mailboxTestExec(t, db, `UPDATE materialized_transcript_items SET body_json='{"kind":"user","content":[]}' WHERE stable_id='user:legacy'`)
	mailboxTestExec(t, db, `UPDATE materialized_transcript_items SET body_json='{"kind":"system","text":"Shell · queued\n$ "}' WHERE stable_id='shell:shell'`)
	words := l10n.Msg("Shell · %s\n$ %s%s%s%s", "done", "echo words", "", "", "")
	body, err := json.Marshal(core.TranscriptBodySystem{Text: words.English(), Words: &words})
	if err != nil {
		t.Fatal(err)
	}
	mailboxTestExec(t, db, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json) VALUES ('session','shell:words',45,1,1,?1), ('session','shell:old',46,1,1,?2)`, string(body), `{"kind":"system","text":"Shell · done\n$ echo old\n\nstdout:\nhello\n\nstderr:\nnoise"}`)
	heredoc := "cat <<'EOF'\n\nstdout:\ninside\nEOF"
	heredocBody, err := json.Marshal(core.TranscriptBodySystem{Text: "Shell · done\n$ " + heredoc + "\n\nstdout:\nactual"})
	if err != nil {
		t.Fatal(err)
	}
	mailboxTestExec(t, db, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json) VALUES ('session','shell:heredoc',47,1,1,?1)`, string(heredocBody))
	prompt := core.RelayCommandPrompt{}
	textPrompt := func(text string) core.RelayCommandPrompt {
		return core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}}}
	}
	clearPrompt := textPrompt("/clear")
	for _, row := range []struct {
		id      string
		command core.RelayCommand
		ordinal int
	}{
		{"pending-clear", core.RelayCommandClearQueuedPrompts{}, 53}, {"removed", textPrompt("hello"), 50}, {"clear-all", core.RelayCommandClearQueuedPrompts{}, 51}, {"new-clear", core.RelayCommandClearContext{}, 52},
	} {
		digest, err := core.RelayCommandIdentityDigest(row.command)
		if err != nil {
			t.Fatal(err)
		}
		mailboxTestExec(t, db, `INSERT INTO materialized_accepted_commands(session_id,command_id,accepted_ordinal,command_digest) VALUES ('session',?1,?2,?3)`, row.id, row.ordinal, digest)
	}
	mailboxTestExec(t, db, `UPDATE materialized_accepted_commands SET terminal_ordinal=55 WHERE command_id='clear-all'`)
	mailboxTestExec(t, db, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('session','old-prompt',60,'{"accepted_ordinal":59}')`)
	mailboxTestExec(t, db, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json) VALUES ('session','user:old-prompt',60,1,1,'{"kind":"user","content":[{"type":"text","text":"old"}]}')`)
	mailboxTestExec(t, db, `INSERT INTO api_config_results(session_id,command_id,error) VALUES ('session','config-success',NULL), ('session','config-error','rejected')`)
	cases := []struct {
		id      string
		command core.RelayCommand
		want    CommandSubmissionState
	}{
		{"config-success", core.RelayCommandSetConfig{Key: "model", Value: "old"}, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"config-success", core.RelayCommandRestoreExecutionMode{}, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"config-success", prompt, CommandSubmissionStateConflict{}},
		{"config-error", core.RelayCommandSetConfig{}, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"config-error", core.RelayCommandRestoreExecutionMode{}, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"config-error", prompt, CommandSubmissionStateConflict{}},
		{"fresh-config", core.RelayCommandSetConfig{}, CommandSubmissionStatePending{}},
		{"historical", prompt, CommandSubmissionStateAccepted{Value: 17}},
		{"mixed", prompt, CommandSubmissionStateAccepted{Value: 19}},
		{"queued-legacy", prompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"usage-legacy", prompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"config", prompt, CommandSubmissionStateConflict{}},
		{"config", core.RelayCommandSetConfig{Key: "model", Value: "x"}, CommandSubmissionStatePending{}},
		{"config-history", core.RelayCommandSetConfig{Key: "model", Value: "x"}, CommandSubmissionStateConflict{}},
		{"legacy", prompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"steered", prompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"clear", clearPrompt, CommandSubmissionStateAccepted{Value: 42}},
		{"clear", core.RelayCommandClearContext{}, CommandSubmissionStateAccepted{Value: 42}},
		{"oldclear", clearPrompt, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"oldclear", core.RelayCommandClearContext{}, CommandSubmissionStateDeliveredWithoutOrdinal{}},
		{"shell", core.RelayCommandRunUserShell{}, CommandSubmissionStateUnverifiable{}},
		{"words", core.RelayCommandRunUserShell{Command: "echo words"}, CommandSubmissionStateAccepted{Value: 45}},
		{"words", core.RelayCommandRunUserShell{Command: "other"}, CommandSubmissionStateConflict{}},
		{"old", core.RelayCommandRunUserShell{Command: "echo old"}, CommandSubmissionStateUnverifiable{}},
		{"old", core.RelayCommandRunUserShell{Command: "other"}, CommandSubmissionStateUnverifiable{}},
		{"heredoc", core.RelayCommandRunUserShell{Command: heredoc}, CommandSubmissionStateUnverifiable{}},
		{"heredoc", core.RelayCommandRunUserShell{Command: "different"}, CommandSubmissionStateUnverifiable{}},
		{"pending-clear", core.RelayCommandClearQueuedPrompts{}, CommandSubmissionStatePending{}},
		{"pending-clear", textPrompt("different"), CommandSubmissionStateConflict{}},
		{"new", prompt, CommandSubmissionStatePending{}},
		{"removed", textPrompt("hello"), CommandSubmissionStateAccepted{Value: 50}},
		{"removed", textPrompt("different"), CommandSubmissionStateConflict{}},
		{"clear-all", core.RelayCommandClearQueuedPrompts{}, CommandSubmissionStateAccepted{Value: 51}},
		{"clear-all", textPrompt("hello"), CommandSubmissionStateConflict{}},
		{"new-clear", clearPrompt, CommandSubmissionStateAccepted{Value: 52}},
		{"new-clear", textPrompt("hello"), CommandSubmissionStateConflict{}},
		{"old-prompt", textPrompt("different"), CommandSubmissionStateConflict{}},
	}
	for _, id := range []string{"steered", "historical"} {
		for _, command := range []core.RelayCommand{core.RelayCommandClearQueuedPrompts{}, core.RelayCommandSetConfig{}, core.RelayCommandRunUserShell{}} {
			snapshot, err := ActorSubmissionCheckForCommand("session", nil, id, command)
			if err != nil || snapshot.Command != (CommandSubmissionStateConflict{}) {
				t.Errorf("%s %T: %#v %v", id, command, snapshot.Command, err)
			}
		}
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
			case CommandSubmissionStateConflict, CommandSubmissionStateUnverifiable:
				continue
			case CommandSubmissionStatePending:
				if err != nil || found {
					t.Errorf("%s load: %d %v %v", tc.id, ordinal, found, err)
				}
			}
		}
	}
}

func TestAcceptedCommandsSurviveQueueRemoval(t *testing.T) {
	database := dtDatabase(t, "acceptance.sqlite")
	record := session("acceptance", "project")
	if err := SaveSessionTo(database, &record); err != nil {
		t.Fatal(err)
	}
	command := core.RelayCommandClearQueuedPrompts{}
	digest, err := core.RelayCommandIdentityDigest(command)
	if err != nil {
		t.Fatal(err)
	}
	queue := []core.MaterializedQueuedPrompt{{CommandID: "queued", Content: []any{}, QueuedAtMs: 1}}
	first := core.MaterializedSessionMutation{QueuedPrompts: &queue, AcceptedCommands: []core.MaterializedAcceptedCommand{{CommandID: "clear", AcceptedOrdinal: 1, CommandDigest: digest}}}
	if _, err := applyProjectionEventTest(database, "acceptance", 1, core.RelayEventGenesisDigest, EventDigest(1), &first); err != nil {
		t.Fatal(err)
	}
	empty := []core.MaterializedQueuedPrompt{}
	second := core.MaterializedSessionMutation{QueuedPrompts: &empty, CompletedCommands: []core.MaterializedCompletedCommand{{CommandID: "clear", TerminalOrdinal: 2}}}
	if _, err := applyProjectionEventTest(database, "acceptance", 2, EventDigest(1), EventDigest(2), &second); err != nil {
		t.Fatal(err)
	}
	db, err := open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err := loadCommandAcceptanceStateWith(db, "acceptance", "clear", command)
	if err != nil || got != (CommandSubmissionStateAccepted{Value: 1}) {
		t.Fatalf("acceptance = %#v, %v", got, err)
	}
}

func TestProjectedPromptAcceptanceSurvivesQueueRemoval(t *testing.T) {
	database := dtDatabase(t, "projected.sqlite")
	record := session("projected", "project")
	if err := SaveSessionTo(database, &record); err != nil {
		t.Fatal(err)
	}
	command := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "queued text"}}}}
	current := core.MaterializedSessionEmpty("projected")
	event := core.RelayEvent{Format: core.RelayEventFormatV1, Ordinal: 1, PreviousDigest: core.RelayEventGenesisDigest, Observation: core.RelayObservationCommandQueued{CommandID: "queued", Command: command, CreatedAtMs: 1}}
	var err error
	event.Digest, err = core.RelayEventDigest(&event)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := transcript.ProjectRelayEvent(&current, &event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyProjectionEventTest(database, "projected", 1, event.PreviousDigest, event.Digest, &projected.Mutation); err != nil {
		t.Fatal(err)
	}
	empty := []core.MaterializedQueuedPrompt{}
	removal := core.MaterializedSessionMutation{QueuedPrompts: &empty}
	if _, err := applyProjectionEventTest(database, "projected", 2, event.Digest, EventDigest(2), &removal); err != nil {
		t.Fatal(err)
	}
	db, err := open(database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err := loadCommandAcceptanceStateWith(db, "projected", "queued", command)
	if err != nil || got != (CommandSubmissionStateAccepted{Value: 1}) {
		t.Fatalf("acceptance = %#v, %v", got, err)
	}
}

func TestAcceptedCommandRollbackAndReplay(t *testing.T) {
	const child = "MJ_TEST_ACCEPTED_COMMAND_ROLLBACK"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestAcceptedCommandRollbackAndReplay")).Env(child, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("rollback", "project")
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	local := core.RelayCommandClearQueuedPrompts{}
	prompt := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "hello"}}}}
	localDigest, err := core.RelayCommandIdentityDigest(local)
	if err != nil {
		t.Fatal(err)
	}
	promptDigest, err := core.RelayCommandIdentityDigest(prompt)
	if err != nil {
		t.Fatal(err)
	}
	config := core.RelayCommandSetConfig{Key: "model", Value: "x"}
	configDigest, err := core.RelayCommandIdentityDigest(config)
	if err != nil {
		t.Fatal(err)
	}
	first := core.MaterializedSessionMutation{AcceptedCommands: []core.MaterializedAcceptedCommand{{CommandID: "kept", AcceptedOrdinal: 1, CommandDigest: localDigest}, {CommandID: "prompt", AcceptedOrdinal: 1, CommandDigest: promptDigest}, {CommandID: "prompt-kept", AcceptedOrdinal: 1, CommandDigest: promptDigest}, {CommandID: "config-kept", AcceptedOrdinal: 1, CommandDigest: configDigest}, {CommandID: "config-completed-late", AcceptedOrdinal: 1, CommandDigest: configDigest}}}
	if _, err := applyProjectionEventTest(DatabasePath(), "rollback", 1, core.RelayEventGenesisDigest, EventDigest(1), &first); err != nil {
		t.Fatal(err)
	}
	second := core.MaterializedSessionMutation{AcceptedCommands: []core.MaterializedAcceptedCommand{{CommandID: "dropped", AcceptedOrdinal: 2, CommandDigest: localDigest}, {CommandID: "prompt", AcceptedOrdinal: 2, CommandDigest: promptDigest}, {CommandID: "prompt-late", AcceptedOrdinal: 2, CommandDigest: promptDigest}, {CommandID: "config-late", AcceptedOrdinal: 2, CommandDigest: configDigest}}, CompletedCommands: []core.MaterializedCompletedCommand{{CommandID: "kept", TerminalOrdinal: 2}, {CommandID: "prompt", TerminalOrdinal: 1}, {CommandID: "config-kept", TerminalOrdinal: 1}, {CommandID: "config-completed-late", TerminalOrdinal: 2}, {CommandID: "config-late", TerminalOrdinal: 2}}}
	if _, err := applyProjectionEventTest(DatabasePath(), "rollback", 2, EventDigest(1), EventDigest(2), &second); err != nil {
		t.Fatal(err)
	}
	snapshot, err := ActorSubmissionCheckForCommand("rollback", nil, "prompt", prompt)
	if err != nil || snapshot.Command != (CommandSubmissionStateAccepted{Value: 2}) {
		t.Fatalf("replayed prompt = %#v, %v", snapshot.Command, err)
	}
	ordinal, found, err := LoadPromptAcceptance("rollback", "prompt")
	if err != nil || !found || ordinal != 2 {
		t.Fatalf("replayed prompt load = %d, %v, %v", ordinal, found, err)
	}
	db, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	mailboxTestExec(t, db, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('rollback','prompt-kept',1,'{"accepted_ordinal":1}'), ('rollback','prompt-legacy-kept',1,'{"accepted_ordinal":1}'), ('rollback','prompt-late',2,'{"accepted_ordinal":2}'), ('rollback','prompt-ordinal-late',1,'{"accepted_ordinal":2}')`)
	mailboxTestExec(t, db, `INSERT INTO api_config_results(session_id,command_id,error) VALUES ('rollback','config-kept',NULL), ('rollback','config-late',NULL), ('rollback','config-completed-late','error'), ('rollback','config-legacy',NULL)`)
	var terminal *uint64
	if err := db.QueryRow(`SELECT terminal_ordinal FROM materialized_accepted_commands WHERE session_id='rollback' AND command_id='prompt'`).Scan(&terminal); err != nil || terminal != nil {
		t.Fatalf("replayed terminal = %v, %v", terminal, err)
	}
	db.Close()
	cut, err := LoadMaterializedSession("rollback")
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveMaterializedSession(cut); err != nil {
		t.Fatal(err)
	}
	unchanged, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	var legacyCount int
	if err := unchanged.QueryRow(`SELECT count(*) FROM api_config_results WHERE session_id='rollback' AND command_id='config-legacy'`).Scan(&legacyCount); err != nil || legacyCount != 1 {
		t.Fatalf("pre-ledger result on same-frontier save: %d %v", legacyCount, err)
	}
	unchanged.Close()
	cut.AppliedEventOrdinal = 1
	cut.AppliedEventDigest = EventDigest(1)
	if err := SaveRestoredMaterializedSession(cut, false, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id      string
		want    CommandSubmissionState
		ordinal uint64
		found   bool
	}{
		{"prompt-kept", CommandSubmissionStateAccepted{Value: 1}, 1, true}, {"prompt-legacy-kept", CommandSubmissionStateAccepted{Value: 1}, 1, true}, {"prompt-late", CommandSubmissionStatePending{}, 0, false},
	} {
		snapshot, err := ActorSubmissionCheckForCommand("rollback", nil, tc.id, prompt)
		if err != nil || snapshot.Command != tc.want {
			t.Errorf("%s: %#v %v", tc.id, snapshot.Command, err)
		}
		ordinal, found, err := LoadPromptAcceptance("rollback", tc.id)
		if err != nil || ordinal != tc.ordinal || found != tc.found {
			t.Errorf("%s load: %d %v %v", tc.id, ordinal, found, err)
		}
	}
	// A historical row whose acceptance itself lies after the cut cannot supply an ordinal.
	if _, found, err := LoadPromptAcceptance("rollback", "prompt-ordinal-late"); found || err == nil {
		t.Errorf("future acceptance with earlier completion: found %v, err %v", found, err)
	}
	checkDB, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer checkDB.Close()
	var count int
	if err := checkDB.QueryRow(`SELECT count(*) FROM session_turn_usage WHERE session_id='rollback' AND command_id='prompt-late'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("usage retained: %d %v", count, err)
	}
	if _, done, err := LoadConfigResult("rollback", "config-legacy"); err != nil || !done {
		t.Fatalf("legacy config result: done %v, %v", done, err)
	}
	for _, tc := range []struct {
		id       string
		want     CommandSubmissionState
		retained int
	}{
		{"config-kept", CommandSubmissionStateAccepted{Value: 1}, 1}, {"config-late", CommandSubmissionStatePending{}, 0}, {"config-completed-late", CommandSubmissionStateAccepted{Value: 1}, 0}, {"config-legacy", CommandSubmissionStateDeliveredWithoutOrdinal{}, 1},
	} {
		snapshot, err := ActorSubmissionCheckForCommand("rollback", nil, tc.id, config)
		if err != nil || snapshot.Command != tc.want {
			t.Errorf("%s: %#v %v", tc.id, snapshot.Command, err)
		}
		if err := checkDB.QueryRow(`SELECT count(*) FROM api_config_results WHERE session_id='rollback' AND command_id=?1`, tc.id).Scan(&count); err != nil || count != tc.retained {
			t.Errorf("%s result count = %d %v", tc.id, count, err)
		}
	}
	for _, id := range []string{"kept", "dropped"} {
		snapshot, err := ActorSubmissionCheckForCommand("rollback", nil, id, local)
		if err != nil || snapshot.Command != (CommandSubmissionStatePending{}) {
			t.Errorf("%s after rewind = %#v, %v", id, snapshot.Command, err)
		}
	}
}

func TestRolledBackTurnStaysDiscardedUntilReplayed(t *testing.T) {
	const child = "MJ_TEST_ROLLED_BACK_TURN_TOMBSTONE"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestRolledBackTurnStaysDiscardedUntilReplayed")).Env(child, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("tombstone", "project")
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	prompt := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "repeat"}}}}
	digest, err := core.RelayCommandIdentityDigest(prompt)
	if err != nil {
		t.Fatal(err)
	}
	advance := func(ordinal uint64, mutation core.MaterializedSessionMutation) {
		t.Helper()
		previous := core.RelayEventGenesisDigest
		if ordinal > 1 {
			previous = EventDigest(ordinal - 1)
		}
		if _, err := applyProjectionEventTest(DatabasePath(), "tombstone", ordinal, previous, EventDigest(ordinal), &mutation); err != nil {
			t.Fatalf("event %d: %v", ordinal, err)
		}
	}
	for i := uint64(1); i <= 20; i++ {
		mutation := core.MaterializedSessionMutation{}
		if i == 19 {
			mutation.AcceptedCommands = []core.MaterializedAcceptedCommand{{CommandID: "retained", AcceptedOrdinal: 19, CommandDigest: digest}}
		}
		advance(i, mutation)
	}
	cut, err := LoadMaterializedSession("tombstone")
	if err != nil {
		t.Fatal(err)
	}
	for i := uint64(21); i <= 30; i++ {
		mutation := core.MaterializedSessionMutation{}
		if i == 25 {
			mutation.AcceptedCommands = []core.MaterializedAcceptedCommand{{CommandID: "turn", AcceptedOrdinal: 25, CommandDigest: digest}}
		}
		if i == 30 {
			mutation.CompletedCommands = []core.MaterializedCompletedCommand{{CommandID: "turn", TerminalOrdinal: 30}}
		}
		advance(i, mutation)
	}
	db, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	mailboxTestExec(t, db, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('tombstone','turn',30,'{"accepted_ordinal":25}'), ('tombstone','retained',30,'{"accepted_ordinal":19}')`)
	db.Close()
	if err := SaveRestoredMaterializedSession(cut, false, nil); err != nil {
		t.Fatal(err)
	}
	// A second restore at the same cut must retain discarded-command markers.
	if err := SaveRestoredMaterializedSession(cut, false, nil); err != nil {
		t.Fatal(err)
	}
	for i := uint64(21); i <= 40; i++ {
		advance(i, core.MaterializedSessionMutation{})
	}
	retained, err := ActorSubmissionCheckForCommand("tombstone", nil, "retained", prompt)
	if err != nil || retained.Command != (CommandSubmissionStateAccepted{Value: 19}) {
		t.Fatalf("retained = %#v, %v", retained.Command, err)
	}
	snapshot, err := ActorSubmissionCheckForCommand("tombstone", nil, "turn", prompt)
	if err != nil || snapshot.Command != (CommandSubmissionStatePending{}) {
		t.Fatalf("discarded = %#v, %v", snapshot.Command, err)
	}
	ordinal, found, err := LoadPromptAcceptance("tombstone", "turn")
	if err != nil || found {
		t.Fatalf("discarded prompt: %d %v %v", ordinal, found, err)
	}
	db, err = open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM session_turn_usage WHERE session_id='tombstone' AND command_id='turn'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("usage retained: %d %v", count, err)
	}
	db.Close()
	advance(41, core.MaterializedSessionMutation{AcceptedCommands: []core.MaterializedAcceptedCommand{{CommandID: "turn", AcceptedOrdinal: 41, CommandDigest: digest}}})
	snapshot, err = ActorSubmissionCheckForCommand("tombstone", nil, "turn", prompt)
	if err != nil || snapshot.Command != (CommandSubmissionStateAccepted{Value: 41}) {
		t.Fatalf("replayed = %#v, %v", snapshot.Command, err)
	}
	ordinal, found, err = LoadPromptAcceptance("tombstone", "turn")
	if err != nil || !found || ordinal != 41 {
		t.Fatalf("replayed prompt: %d %v %v", ordinal, found, err)
	}
}
