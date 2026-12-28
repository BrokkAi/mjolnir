package controller

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// acceptedCommandTerminals reads each accepted command's terminal ordinal;
// a command with no terminal maps to 0.
func acceptedCommandTerminals(t *testing.T, id string) map[string]uint64 {
	t.Helper()
	database, err := store.OpenConnectionReadOnly(store.DatabasePath())
	requireNoError(t, err)
	defer database.Close()
	rows, err := database.Query("SELECT command_id, terminal_ordinal FROM materialized_accepted_commands WHERE session_id = ?1", id)
	requireNoError(t, err)
	defer rows.Close()
	terminals := map[string]uint64{}
	for rows.Next() {
		var commandID string
		var terminal *uint64
		requireNoError(t, rows.Scan(&commandID, &terminal))
		terminals[commandID] = 0
		if terminal != nil {
			terminals[commandID] = *terminal
		}
	}
	requireNoError(t, rows.Err())
	return terminals
}

// Restoring a mirror replaces the target, and the new worker neither has nor
// replays a control command the lost one never finished. The restore settles
// each as interrupted, so its row, its transcript line and a waiter on a
// /clear all end, and leaves alone what the queue, the active turn and the
// worker's own commit already finish.
func TestMirrorRestoreSettlesControlCommandsTheLostTargetNeverFinished(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_UNFINISHED_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	// swept lists the commands the restore must settle. Every other accepted
	// command is settled by its own owner or stays as it is.
	swept := []string{
		"clear", "goal", "shell", "cancel-shell", "steer",
		"cancel-turn", "cancel-turn-for", "cancel-turn-target", "apply-queued-for",
	}
	for _, tc := range []struct {
		name string
		// late accepts one more control after the capture, so the projection
		// stands past it.
		late bool
	}{{"at-the-cut", false}, {"after-the-cut", true}} {
		t.Run(tc.name, func(t *testing.T) {
			id := "unfinished-" + tc.name
			state := core.NewStateState()
			state.Sessions.Insert(id, store.CheckpointTestSession(id))
			requireNoError(t, store.SaveState(&state))
			projection := core.MaterializedSessionEmpty(id)
			requireNoError(t, store.SaveMaterializedSession(&projection))
			project := func(observation core.RelayObservation) uint64 {
				return mirrorCanonicalProject(t, id, observation)
			}
			accept := func(commandID string, command core.RelayCommand, started bool) uint64 {
				ordinal := project(core.RelayObservationCommandQueued{CommandID: commandID, Command: command, CreatedAtMs: 100})
				if started {
					project(core.RelayObservationCommandStarted{CommandID: commandID, StartedAtMs: 101})
				}
				return ordinal
			}
			prompt := core.RelayCommandPrompt{Prompt: textPrompt("work")}
			accept("active-prompt", prompt, true)
			accept("steer-target", core.RelayCommandPrompt{Prompt: textPrompt("later")}, false)
			accept("hook-queued", core.RelayCommandPrompt{Prompt: textPrompt("steered by the hook")}, false)
			accept("set-config", core.RelayCommandSetConfig{Key: "model", Value: "opus"}, false)
			accept("begin-checkpoint", core.RelayCommandBeginCheckpoint{}, true)
			clearAccepted := accept("clear", core.RelayCommandClearContext{}, true)
			accept("goal", core.RelayCommandGoalControl{Action: core.GoalControlActionResume}, true)
			accept("shell", core.RelayCommandRunUserShell{Command: "sleep 60"}, true)
			accept("cancel-shell", core.RelayCommandCancelUserShell{ShellCommandID: "shell"}, true)
			accept("steer", core.RelayCommandSteer{ActivePromptID: "active-prompt", QueuedPromptID: "steer-target"}, true)
			accept("cancel-turn", core.RelayCommandCancelTurn{}, true)
			accept("cancel-turn-for", core.RelayCommandCancelTurnFor{ActivePromptID: "active-prompt"}, true)
			accept("cancel-turn-target", core.RelayCommandCancelTurnTarget{Target: core.TurnInterruptTargetActivePrompt{CommandID: "active-prompt"}}, true)
			accept("apply-queued-for", core.RelayCommandApplyQueuedFor{ActivePromptID: "active-prompt", QueuedCommandID: "steer-target"}, true)
			// A hook delivered this steer and its prompt in one commit, so the
			// worker finished both before the cut.
			accept("hook-steer", core.RelayCommandSteer{ActivePromptID: "active-prompt", QueuedPromptID: "hook-queued"}, true)
			steering := core.MailboxHookSteering{CommandID: "hook-steer", ActivePromptID: "active-prompt", QueuedPromptID: "hook-queued"}
			project(core.RelayObservationMailboxEventsDelivered{Path: core.MailboxDeliveryPathToolHook, EventKeys: []string{}, Steering: &steering})

			cutProjection, err := store.LoadMaterializedSession(id)
			requireNoError(t, err)
			cutCanonical, err := transcript.CanonicalSessionFromMaterializedOwned(*cutProjection)
			requireNoError(t, err)
			queue := cutCanonical.QueuedPrompts
			active := "active-prompt"
			opened := uint64(0)
			fields := core.SyncWorkerFields{
				Ordinal:           cutProjection.AppliedEventOrdinal,
				QueuedPrompts:     &queue,
				ActivePromptID:    &active,
				NativeUseEvidence: &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "native", OpenedOrdinal: &opened, Usage: core.NativeSessionUseUnused},
			}
			want := slices.Clone(swept)
			if tc.late {
				accept("late-shell", core.RelayCommandRunUserShell{Command: "echo late"}, true)
				want = append(want, "late-shell")
			}
			before, err := store.LoadMaterializedSession(id)
			requireNoError(t, err)
			beforeTerminals := acceptedCommandTerminals(t, id)

			result, err := prepareMirrorCanonicalWithFields(id, fields, false)
			requireNoError(t, err)
			requireNoError(t, result.Canonical.Validate())
			saved, err := store.LoadMaterializedSession(id)
			requireNoError(t, err)
			terminals := acceptedCommandTerminals(t, id)

			for _, commandID := range want {
				if beforeTerminals[commandID] != 0 {
					t.Fatalf("%s: terminal %d before the restore", commandID, beforeTerminals[commandID])
				}
				if terminal := terminals[commandID]; terminal <= before.AppliedEventOrdinal || terminal > saved.AppliedEventOrdinal {
					t.Fatalf("%s: terminal ordinal %d, want one the restore wrote in (%d, %d]", commandID, terminal, before.AppliedEventOrdinal, saved.AppliedEventOrdinal)
				}
			}
			for _, commandID := range []string{"set-config", "begin-checkpoint"} {
				if terminals[commandID] != 0 {
					t.Fatalf("%s: the restore settled it at %d; its owner restores or has already failed it", commandID, terminals[commandID])
				}
			}
			for _, commandID := range []string{"hook-steer", "hook-queued"} {
				if terminal := terminals[commandID]; terminal == 0 || terminal > fields.Ordinal {
					t.Fatalf("%s: terminal ordinal %d, want the hook's commit at or before the cut %d", commandID, terminal, fields.Ordinal)
				}
			}
			if terminals["active-prompt"] <= before.AppliedEventOrdinal {
				t.Fatalf("the active turn was not settled by the restore: terminal %d", terminals["active-prompt"])
			}

			if !result.SettledInterruptedTurn || saved.ActiveTurn != nil {
				t.Fatalf("the active turn did not settle: settled %v, active %+v", result.SettledInterruptedTurn, saved.ActiveTurn)
			}
			if _, idle := saved.Execution.(core.MaterializedExecutionStateIdle); !idle {
				t.Fatalf("execution = %+v, want idle", saved.Execution)
			}
			var shell *core.TranscriptItem
			for _, item := range saved.Transcript {
				if item.StableID == core.UserShellItemPrefix+"shell" {
					shell = item
				}
			}
			if shell == nil {
				t.Fatal("the shell item is missing")
			}
			if body, ok := shell.Body.(core.TranscriptBodySystem); !ok || !strings.Contains(body.Text, "interrupted") {
				t.Fatalf("shell item = %+v, want it interrupted", shell.Body)
			}
			// A caller waiting on the /clear it was handed an ordinal for reads
			// this result, so it must survive the restore's own commit.
			if saved.LastCommandResult == nil || saved.LastCommandResult.AcceptedOrdinal == nil ||
				*saved.LastCommandResult.AcceptedOrdinal != clearAccepted || saved.LastCommandResult.CommandID != "clear" {
				t.Fatalf("last command result = %+v, want the /clear accepted at %d", saved.LastCommandResult, clearAccepted)
			}
			// A control accepted at or before the cut may have reached the
			// native session after it, so a restore that settles one never
			// trusts the native evidence, whatever the frontier.
			if !result.EvidenceDowngraded || result.Canonical.NativeUseEvidence == nil ||
				result.Canonical.NativeUseEvidence.Usage != core.NativeSessionUseUnknown {
				t.Fatalf("native evidence = %+v (downgraded %v), want unknown", result.Canonical.NativeUseEvidence, result.EvidenceDowngraded)
			}

			retry, err := prepareMirrorCanonicalWithFields(id, fields, false)
			requireNoError(t, err)
			after, err := store.LoadMaterializedSession(id)
			requireNoError(t, err)
			if after.AppliedEventOrdinal != saved.AppliedEventOrdinal || after.AppliedEventDigest != saved.AppliedEventDigest ||
				retry.Canonical.EventFrontier != result.Canonical.EventFrontier ||
				retry.ContinuationID != result.ContinuationID ||
				retry.EvidenceDowngraded != result.EvidenceDowngraded ||
				!reflect.DeepEqual(retry.Canonical.NativeUseEvidence, result.Canonical.NativeUseEvidence) {
				t.Fatalf("the retry wrote or changed something: frontier %d -> %d, retry %+v", saved.AppliedEventOrdinal, after.AppliedEventOrdinal, retry)
			}
		})
	}
}

// A /clear that was open when the target was lost leaves the session Running
// with no active prompt. Settling the /clear idles the session, but the
// restore still decides on the state it found: the restart event clears the
// questions the old worker asked and adds the restart line. Both settlements
// commit in one page, so a retry finds either none or all of them.
func TestMirrorRestoreKeepsTheRestartOfAnOpenClearInOnePage(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_OPEN_CLEAR_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	const id = "open-clear"
	state := core.NewStateState()
	state.Sessions.Insert(id, store.CheckpointTestSession(id))
	requireNoError(t, store.SaveState(&state))
	projection := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "clear", Command: core.RelayCommandClearContext{}, CreatedAtMs: 100})
	mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "clear", StartedAtMs: 101})
	cut := mirrorCanonicalProject(t, id, core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{ID: "question", Message: "continue?", Fields: []core.ElicitationField{}}})
	queue := []core.CanonicalQueuedPrompt{}
	opened := uint64(0)
	fields := core.SyncWorkerFields{
		Ordinal:           cut,
		QueuedPrompts:     &queue,
		NativeUseEvidence: &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "native", OpenedOrdinal: &opened, Usage: core.NativeSessionUseUnused},
	}
	before, err := store.LoadMaterializedSession(id)
	requireNoError(t, err)
	if _, running := before.Execution.(core.MaterializedExecutionStateRunning); !running || len(before.PendingElicitations) != 1 {
		t.Fatalf("fixture: execution %+v, %d questions; want running with one", before.Execution, len(before.PendingElicitations))
	}

	result, err := prepareMirrorCanonicalWithFields(id, fields, false)
	requireNoError(t, err)
	saved, err := store.LoadMaterializedSession(id)
	requireNoError(t, err)
	if saved.AppliedEventOrdinal != before.AppliedEventOrdinal+2 {
		t.Fatalf("applied %d, want the /clear's interruption and the restart after %d", saved.AppliedEventOrdinal, before.AppliedEventOrdinal)
	}
	if len(saved.PendingElicitations) != 0 {
		t.Fatalf("questions of the lost worker remain: %+v", saved.PendingElicitations)
	}
	restartLine := false
	for _, item := range saved.Transcript {
		restartLine = restartLine || strings.HasPrefix(item.StableID, core.SessionRestartItemPrefix)
	}
	if !restartLine {
		t.Fatal("the restart line is missing")
	}
	if terminals := acceptedCommandTerminals(t, id); terminals["clear"] == 0 {
		t.Fatal("the /clear was not settled")
	}

	retry, err := prepareMirrorCanonicalWithFields(id, fields, false)
	requireNoError(t, err)
	after, err := store.LoadMaterializedSession(id)
	requireNoError(t, err)
	if after.AppliedEventOrdinal != saved.AppliedEventOrdinal || after.AppliedEventDigest != saved.AppliedEventDigest ||
		retry.Canonical.EventFrontier != result.Canonical.EventFrontier ||
		retry.EvidenceDowngraded != result.EvidenceDowngraded || !result.EvidenceDowngraded ||
		!reflect.DeepEqual(retry.Canonical.NativeUseEvidence, result.Canonical.NativeUseEvidence) {
		t.Fatalf("the retry wrote or changed something: frontier %d -> %d, retry %+v", saved.AppliedEventOrdinal, after.AppliedEventOrdinal, retry)
	}
}

// Revision 237 could settle the turn before a failed install. Migration
// 238 then identified open shell and /clear commands for the next restore.
func TestMirrorRestoreSweepsControlsAfterAnOlderSettlement(t *testing.T) {
	if !checkpointTestsInChild(t, "MJ_MIRROR_PRIOR_CHILD", func(test *targets.IsolatedTest, root string) { test.IsolatedStore(root) }) {
		return
	}
	installIsolatedWriter(t)
	for _, id := range []string{"older-turn", "older-restart"} {
		t.Run(id, func(t *testing.T) {
			state := core.NewStateState()
			state.Sessions.Insert(id, store.CheckpointTestSession(id))
			requireNoError(t, store.SaveState(&state))
			projection := core.MaterializedSessionEmpty(id)
			requireNoError(t, store.SaveMaterializedSession(&projection))
			fields := core.SyncWorkerFields{QueuedPrompts: &[]core.CanonicalQueuedPrompt{}}
			var prior core.RelayObservation = core.RelayObservationSessionRestarted{}
			var wantContinuation string
			if id == "older-turn" {
				active := "first-prompt"
				mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: active, Command: core.RelayCommandPrompt{Prompt: textPrompt("work")}, CreatedAtMs: 100})
				mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: active, StartedAtMs: 101})
				fields.ActivePromptID = &active
				wantContinuation = core.RestartContinuationID(active)
				reason := core.OutcomeReasonWorkerRestarted
				prior = core.RelayObservationCommandInterrupted{CommandID: active, Command: core.RelayCommandKindPrompt, Message: mirrorRestoreInterruptedMessage, Reason: &reason}
			}
			mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "clear", Command: core.RelayCommandClearContext{}, CreatedAtMs: 102})
			mirrorCanonicalProject(t, id, core.RelayObservationCommandStarted{CommandID: "clear", StartedAtMs: 103})
			cut := mirrorCanonicalProject(t, id, core.RelayObservationCommandQueued{CommandID: "shell", Command: core.RelayCommandRunUserShell{Command: "echo work"}, CreatedAtMs: 104})
			fields.Ordinal = cut
			current, generation, err := store.LoadMaterializedSessionWithGeneration(id)
			requireNoError(t, err)
			_, _, err = applyMirrorSettlements(id, generation, *current, []core.RelayObservation{prior}, true, mirrorRestoreEventCommandID)
			requireNoError(t, err)

			for range 2 {
				result, err := prepareMirrorCanonicalWithFields(id, fields, true)
				requireNoError(t, err)
				terminals := acceptedCommandTerminals(t, id)
				if fields.ActivePromptID != nil && terminals[*fields.ActivePromptID] != cut+1 {
					t.Fatalf("turn settled twice: %v", terminals)
				}
				if terminals["clear"] != cut+2 || terminals["shell"] != cut+3 || !result.EvidenceDowngraded ||
					result.Canonical.EventFrontier != cut+3 || result.ContinuationID != wantContinuation {
					t.Fatalf("terminals %v, frontier %d, continuation %q, downgraded %v", terminals, result.Canonical.EventFrontier, result.ContinuationID, result.EvidenceDowngraded)
				}
			}
		})
	}
}
