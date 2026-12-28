// Port of the tests in mj-core/src/continuation.rs.

package core

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The mining script keeps its own copy of the rules, so the two sides
// can drift without either failing to compile.
// Hard-won: 7c195cfd8: hashed recovery IDs lost the carried command's identity.
func TestRestartIdentitySurvivesRepeatedRecoveryAndMaximumRootIDs(t *testing.T) {
	root := strings.Repeat("r", 128)
	id := root
	for generation := 1; generation <= 11; generation++ {
		next := RestartContinuationID(id)
		if next != RestartContinuationID(id) {
			t.Fatal("restart id is not deterministic")
		}
		if want := fmt.Sprintf("auto-continue-restart-%d-%s", generation, root); next != want {
			t.Fatalf("next = %q, want %q", next, want)
		}
		if CarriedCommand(next) != root {
			t.Fatalf("carried = %q", CarriedCommand(next))
		}
		if !ValidCommandID(next) {
			t.Fatalf("%q is not valid", next)
		}
		id = next
	}
	if ValidCommandID(strings.Repeat("r", 129)) {
		t.Fatal("129-byte id is valid")
	}
	if ValidCommandID("auto-continue-restart-01-original-turn") {
		t.Fatal("zero-padded generation is valid")
	}
}

func TestMirrorReplayIdentityPreservesGeneratedAndSubagentMetadata(t *testing.T) {
	root := strings.Repeat("m", 128)
	id := root
	for generation := 1; generation <= 11; generation++ {
		next := MirrorReplayCommandID(id)
		if want := fmt.Sprintf("mirror-replay-%d-%s", generation, root); next != want {
			t.Fatalf("next = %q, want %q", next, want)
		}
		if CarriedCommand(next) != root || !ValidCommandID(next) || IsRestartContinuation(next) || !IsMirrorReplayCommand(next) {
			t.Fatalf("invalid replay id %q", next)
		}
		id = next
	}
	// Legacy caller-supplied IDs (<=128 bytes) that happen to start with
	// mirror-replay- must remain valid ordinary command IDs both directly and
	// after replay or restart.
	for _, legacy := range []string{
		"mirror-replay-draft",
		"mirror-replay-01-foo",
		"mirror-replay-1-abc",
		"mirror-replay-1-mirror-replay-2-original-turn",
		"mirror-replay-1-auto-continue-restart-1-original-turn",
	} {
		if !ValidCommandID(legacy) {
			t.Fatalf("legacy caller ID %q rejected", legacy)
		}
		if restartedLegacy := RestartContinuationID(legacy); !ValidCommandID(restartedLegacy) {
			t.Fatalf("restarted legacy ID %q rejected", restartedLegacy)
		}
		if replayedLegacy := MirrorReplayCommandID(legacy); !ValidCommandID(replayedLegacy) {
			t.Fatalf("replayed legacy ID %q rejected", replayedLegacy)
		}
	}
	if ValidCommandID("mirror-replay-1-" + strings.Repeat("m", 129)) {
		t.Fatal("129-byte replay root is valid")
	}
	if ValidCommandID("auto-continue-restart-1-mirror-replay-1-auto-continue-restart-1-" + strings.Repeat("m", 100)) {
		t.Fatal("oversized nested restart+replay+restart is valid")
	}
	if ValidCommandID("auto-continue-restart-1-auto-continue-restart-1-original-turn") {
		t.Fatal("directly nested restart is valid")
	}

	// Restarting a replayed prompt keeps the mirror-replay envelope inside the
	// restart continuation so it stays distinct from earlier restarts of the
	// original command while CarriedCommand still returns the original root.
	replayed := MirrorReplayCommandID("original-turn")
	restart1 := RestartContinuationID(replayed)
	if want := "auto-continue-restart-1-mirror-replay-1-original-turn"; restart1 != want {
		t.Fatalf("RestartContinuationID(replayed) = %q, want %q", restart1, want)
	}
	if !ValidCommandID(restart1) || !IsRestartContinuation(restart1) || IsMirrorReplayCommand(restart1) || CarriedCommand(restart1) != "original-turn" {
		t.Fatalf("invalid restart of replayed prompt %q", restart1)
	}
	restart2 := RestartContinuationID(restart1)
	if want := "auto-continue-restart-2-mirror-replay-1-original-turn"; restart2 != want {
		t.Fatalf("second restart = %q, want %q", restart2, want)
	}
	if !ValidCommandID(restart2) || CarriedCommand(restart2) != "original-turn" {
		t.Fatalf("invalid second restart %q", restart2)
	}
	maxReplayRestart := RestartContinuationID(MirrorReplayCommandID(root))
	if !ValidCommandID(maxReplayRestart) || CarriedCommand(maxReplayRestart) != root {
		t.Fatalf("max-length replay restart %q invalid", maxReplayRestart)
	}

	// User prompts remain user-authored.
	userReplay := MirrorReplayCommandID("user-turn-1")
	if IsGeneratedPrompt(userReplay) || !IsUserAuthoredMessage(&userReplay, "hello") {
		t.Fatalf("user replay %q misclassified as generated", userReplay)
	}

	// Subagent assignments, reminders, hold follow-ups, retries, and wakes all
	// keep their exact classification and parsed ordinals.
	assign := GeneratedPromptSubagentSpawnID("req-12345")
	assignReplay := MirrorReplayCommandID(assign)
	if !GeneratedPromptIsSubagentAssignment(assignReplay) || !ReportAnswers(assignReplay, assign) {
		t.Fatalf("assignment replay %q lost identity", assignReplay)
	}
	reminder := HandbackReminderCommandID(42)
	reminderReplay := MirrorReplayCommandID(reminder)
	if ord, ok := RemindedTurnOrdinal(reminderReplay); !ok || ord != 42 {
		t.Fatalf("reminder replay %q ordinal = (%d, %v)", reminderReplay, ord, ok)
	}
	hold := HoldFollowUpCommandID(HoldFollowUpKindProcessesExited, 77)
	holdReplay := MirrorReplayCommandID(hold)
	if kind, ord, ok := HoldFollowUpOf(holdReplay); !ok || kind != HoldFollowUpKindProcessesExited || ord != 77 {
		t.Fatalf("hold replay %q = (%v, %d, %v)", holdReplay, kind, ord, ok)
	}
	retry := GeneratedPromptServerRetry.CommandID(9)
	retryReplay := MirrorReplayCommandID(retry)
	if prod, ok := GeneratedPromptOf(retryReplay); !ok || prod != GeneratedPromptServerRetry {
		t.Fatalf("retry replay %q producer = (%v, %v)", retryReplay, prod, ok)
	}
	if ord, ok := GeneratedPromptServerRetry.RetryOrdinal(retryReplay); !ok || ord != 9 {
		t.Fatalf("retry replay %q ordinal = (%d, %v)", retryReplay, ord, ok)
	}
	wake := GeneratedPromptMailboxWake.CommandID("abc12345")
	wakeReplay := MirrorReplayCommandID(wake)
	if !CarriesMailboxWake(wakeReplay) || IsRestartContinuation(wakeReplay) {
		t.Fatalf("wake replay %q lost wake classification", wakeReplay)
	}
}

func TestJevExtractScriptListsTheSameGeneratedPromptPrefixes(t *testing.T) {
	data, err := os.ReadFile("../../../scripts/jev-scenarios-extract.py")
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	quotedList := func(name string) []string {
		_, rest, ok := strings.Cut(script, "\n"+name+" = (")
		if !ok {
			t.Fatalf("%s missing from the script", name)
		}
		body, _, _ := strings.Cut(rest, ")")
		parts := strings.Split(body, `"`)
		var out []string
		for i := 1; i < len(parts); i += 2 {
			out = append(out, parts[i])
		}
		return out
	}
	expected := func(keep func(GeneratedPrompt) bool) []string {
		var out []string
		for _, producer := range GeneratedPromptAll {
			if keep(producer) {
				out = append(out, producer.Prefix())
			}
		}
		return out
	}
	if got, want := quotedList("GENERATED_PROMPT_PREFIXES"), expected(func(GeneratedPrompt) bool { return true }); !reflect.DeepEqual(got, want) {
		t.Fatalf("GENERATED_PROMPT_PREFIXES = %q, want %q", got, want)
	}
	got := quotedList("ORDINAL_PREFIXES")
	want := expected(GeneratedPrompt.IsRetry)
	slices.Sort(got)
	got = slices.Compact(got)
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ORDINAL_PREFIXES = %q, want %q", got, want)
	}
	wantReplayLine := fmt.Sprintf("MIRROR_REPLAY_PREFIX = %q", mirrorReplayPrefix)
	if !strings.Contains(script, wantReplayLine) {
		t.Fatalf("scripts/jev-scenarios-extract.py missing %s", wantReplayLine)
	}
}

func TestParentWaitNoticeIsGeneratedPromptText(t *testing.T) {
	if !IsGeneratedPromptText(ParentWaitPromptText) {
		t.Fatal("notice is not generated")
	}
	if !IsGeneratedPromptText(" " + ParentWaitPromptText + "\n") {
		t.Fatal("padded notice is not generated")
	}
	if IsGeneratedPromptText("One or more sub-agents finished.") {
		t.Fatal("partial notice is generated")
	}
}

func TestIncompleteAndOversizedEvidenceIsRejected(t *testing.T) {
	e := ContinuationEvidence{
		Messages: []EvidenceMessage{
			{ID: "u", Role: "user", Text: "Implement it and test it"},
			{ID: "a", Role: "assistant", Text: "Implemented. Shall I test?"},
		},
	}
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
	e.Messages[0].Text = strings.Repeat("x", UserBytes+1)
	if e.Validate() == nil {
		t.Fatal("oversized user text accepted")
	}
	e.Messages = e.Messages[1:]
	if e.Validate() == nil {
		t.Fatal("evidence without a user message accepted")
	}
}

func TestPreparedRestartWire(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		q := CanonicalQueuedPrompt{CommandID: RestartContinuationID("task-root"), Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"task"}`)}, PreparedRestart: prepared}
		raw, err := json.Marshal(q)
		if err != nil || strings.Contains(string(raw), "prepared_restart") != prepared {
			t.Fatalf("queue %s: %v", raw, err)
		}
		var restored CanonicalQueuedPrompt
		if err := json.Unmarshal(raw, &restored); err != nil {
			t.Fatal(err)
		}
		cmd, err := restored.RelayCommand()
		if err != nil {
			t.Fatal(err)
		}
		raw, err = SerdeJSON(cmd)
		if err != nil || strings.Contains(string(raw), "prepared_restart") != prepared {
			t.Fatalf("command %s: %v", raw, err)
		}
		cmd, err = UnmarshalRelayCommandJSON(raw)
		if err != nil {
			t.Fatal(err)
		}
		blocks, ok := RelayCommandPromptBlocksForCommand(cmd, restored.CommandID)
		want := RestartRecoveryNote
		if prepared {
			want = "task"
		}
		if !ok || len(blocks) != 1 || !reflect.DeepEqual(blocks[0], relayTextBlock(want)) {
			t.Fatalf("prepared %v: %+v", prepared, blocks)
		}
	}
}
