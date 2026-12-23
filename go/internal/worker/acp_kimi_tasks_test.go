// Port of mj-worker/src/acp/kimi_tasks.rs: its test-only items and tests.

package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// FullScan parses the complete main-agent wire stream.
func FullScan(wirePath string) (KimiTaskSnapshot, error) {
	bytes, err := os.ReadFile(wirePath)
	if err != nil {
		return KimiTaskSnapshot{}, fmt.Errorf("read Kimi wire stream %s: %w", wirePath, err)
	}
	tracker, _, err := parseComplete(bytes, wirePath)
	if err != nil {
		return KimiTaskSnapshot{}, err
	}
	return tracker.snapshot(), nil
}

// parseComplete parses every complete line of bytes; it returns the tracker
// and the number of lines read.
func parseComplete(bytes []byte, path string) (TaskTracker, uint64, error) {
	var tracker TaskTracker
	var lineCount uint64
	lines, err := completeLines(bytes, path)
	if err != nil {
		return TaskTracker{}, 0, err
	}
	for _, line := range lines {
		if err := parseLine(&tracker, line.line, line.number, path, &turnChanges{}, &[]string{}); err != nil {
			return TaskTracker{}, 0, err
		}
		lineCount = line.number + 1
	}
	return tracker, lineCount, nil
}

func kimiSessionFixture(t *testing.T) (string, string, string) {
	temp := t.TempDir()
	sessionID := "session-test"
	sessionDir := filepath.Join(temp, "sessions/workspace", sessionID)
	if err := os.MkdirAll(filepath.Join(sessionDir, "agents/main"), 0o755); err != nil {
		t.Fatal(err)
	}
	kimiWriteJSON(t, filepath.Join(sessionDir, stateFile), map[string]any{"version": 2, "id": sessionID})
	return temp, sessionID, sessionDir
}

func kimiWriteJSON(t *testing.T, path string, value any) {
	t.Helper()
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
}

func kimiWriteIndex(t *testing.T, home string, rows []any) {
	t.Helper()
	contents := make([]string, len(rows))
	for i, row := range rows {
		encoded, err := jsonvalue.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		contents[i] = string(encoded)
	}
	if err := os.WriteFile(filepath.Join(home, sessionIndexFile), []byte(strings.Join(contents, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
}

func kimiLifecycle(t *testing.T, eventType, taskID string, parentToolCallID *string, detached bool, kind string) jsonvalue.Object {
	status := "completed"
	if strings.HasSuffix(eventType, "started") {
		status = "running"
	}
	info := jsonvalue.Object{
		{Key: "taskId", Value: taskID},
		{Key: "description", Value: "background work"},
		{Key: "status", Value: status},
		{Key: "detached", Value: detached},
		{Key: "startedAt", Value: int64(1234)},
		{Key: "endedAt", Value: nil},
		{Key: "kind", Value: kind},
		{Key: "agentId", Value: "main"},
	}
	if parentToolCallID != nil {
		info.Set("parentToolCallId", *parentToolCallID)
	}
	return jsonvalue.Object{{Key: "type", Value: eventType}, {Key: "agentId", Value: "main"}, {Key: "info", Value: info}}
}

func kimiRecordText(t *testing.T, record any) string {
	t.Helper()
	encoded, err := jsonvalue.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func kimiAppendJSONL(t *testing.T, path string, records []any) {
	t.Helper()
	lines := make([]string, len(records))
	for i, record := range records {
		lines[i] = kimiRecordText(t, record)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// kimiAppendLines appends each record as its own line.
func kimiAppendLines(t *testing.T, path string, records []any) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, record := range records {
		if _, err := file.WriteString(kimiRecordText(t, record) + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func kimiOpen(t *testing.T, path string) *KimiWireFollower {
	t.Helper()
	follower, err := KimiWireFollowerOpen(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	return follower
}

func kimiRefresh(t *testing.T, follower *KimiWireFollower) KimiWireRefresh {
	t.Helper()
	refresh, err := follower.Refresh()
	if err != nil {
		t.Fatal(err)
	}
	return refresh
}

func kimiSettled(t *testing.T, follower *KimiWireFollower, since int64, want bool) {
	t.Helper()
	settled, known := follower.TurnSettledSince(since)
	if !known || settled != want {
		t.Fatalf("turn settled since %d: %v (known %v), want %v", since, settled, known, want)
	}
}

// Records captured from a real Kimi session wire stream.
//
// Hard-won: 59191cd: Kimi usage stayed empty because the bridge emits turn usage in journal records.
func TestTurnUsageSumsTheTurnScopedRecordsKimiJournalled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	kimiAppendJSONL(t, path, []any{
		acpFeaturesJSON(t, `{"type":"turn.started","agentId":"main","turnId":0,"time":1787697600000}`),
		acpFeaturesJSON(t, `{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":12504,"output":416,"inputCacheRead":11264,"inputCacheCreation":0},"usageScope":"turn","time":1787697646392}`),
		// A second model request in the same turn.
		acpFeaturesJSON(t, `{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":717,"output":25,"inputCacheRead":23552,"inputCacheCreation":128},"usageScope":"turn","time":1787697675995}`),
		// Out-of-turn work Kimi does for itself is not this turn's spend.
		acpFeaturesJSON(t, `{"type":"usage.record","model":"kimi-code/k2","usage":{"inputOther":900,"output":50,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"session","time":1787697675996}`),
		acpFeaturesJSON(t, `{"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed"}`),
	})
	follower := kimiOpen(t, path)
	kimiSettled(t, follower, 1787697600000, true)
	usage := follower.TurnUsageSince(1787697600000)
	if usage == nil {
		t.Fatal("no usage")
	}
	if usage.Scope != core.UsageScopeTurn {
		t.Fatalf("scope %v", usage.Scope)
	}
	if usage.InputTokens != 12504+717+11264+23552+128 {
		t.Fatalf("input %d", usage.InputTokens)
	}
	if usage.OutputTokens != 416+25 {
		t.Fatalf("output %d", usage.OutputTokens)
	}
	if *usage.CachedReadTokens != 11264+23552 || *usage.CachedWriteTokens != 128 {
		t.Fatalf("cache %d %d", *usage.CachedReadTokens, *usage.CachedWriteTokens)
	}
	if usage.ThoughtTokens != nil {
		t.Fatal("thought tokens")
	}
	if usage.TotalTokens != usage.InputTokens+usage.OutputTokens {
		t.Fatalf("total %d", usage.TotalTokens)
	}
	details := usage.ProviderDetails
	if models := slices.Sorted(func(yield func(string) bool) {
		for model := range details.ModelUsage {
			if !yield(model) {
				return
			}
		}
	}); !reflect.DeepEqual(models, []string{"kimi-code/k3"}) {
		t.Fatalf("models %v", models)
	}
	if details.ModelUsage["kimi-code/k3"].OutputTokens != usage.OutputTokens {
		t.Fatal("model output differs")
	}
	// A prompt that started after this turn did not spend these tokens.
	if follower.TurnUsageSince(1787697700000) != nil {
		t.Fatal("a later prompt has this turn's usage")
	}
}

func TestANewTurnStartsItsOwnUsageAndAnUnreadableRecordIsNotCountedAsWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	kimiAppendJSONL(t, path, []any{
		acpFeaturesJSON(t, `{"type":"turn.started","agentId":"main","turnId":0,"time":100}`),
		acpFeaturesJSON(t, `{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":5,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":110}`),
		acpFeaturesJSON(t, `{"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed"}`),
		acpFeaturesJSON(t, `{"type":"turn.started","agentId":"main","turnId":1,"time":200}`),
		acpFeaturesJSON(t, `{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":7,"output":3,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":210}`),
	})
	follower := kimiOpen(t, path)
	kimiSettled(t, follower, 200, false)
	usage := follower.TurnUsageSince(200)
	if usage.InputTokens != 7 || usage.OutputTokens != 3 {
		t.Fatalf("counts %d %d", usage.InputTokens, usage.OutputTokens)
	}
	if usage.Scope != core.UsageScopeTurn {
		t.Fatalf("scope %v", usage.Scope)
	}

	// A counter this build cannot read leaves a floor, never a total a
	// session sum would trust.
	kimiAppendLines(t, path, []any{acpFeaturesJSON(t,
		`{"type":"usage.record","model":"kimi-code/k3","usage":{"output":"lots"},"usageScope":"turn","time":220}`)})
	kimiRefresh(t, follower)
	usage = follower.TurnUsageSince(200)
	if usage.InputTokens != 7 || usage.OutputTokens != 3 {
		t.Fatalf("counts %d %d", usage.InputTokens, usage.OutputTokens)
	}
	if usage.Scope != core.UsageScopeUnspecified {
		t.Fatalf("scope %v", usage.Scope)
	}
}

func TestDiagnosticsFollowOnlyTheCurrentMatchingMainTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	failure := acpFeaturesJSON(t, `{"type":"turn.ended", "agentId":"main", "turnId":1,"reason":"failed", "error":{
            "message":"Five-hour usage limit exceeded. Resets at 23:00 UTC.", "code":"provider.auth_error", "details":{"statusCode":403}
        }}`)
	kimiAppendLines(t, path, []any{
		acpFeaturesJSON(t, `{"type":"turn.started","agentId":"main","turnId":1,"time":100}`),
		failure,
	})
	follower := kimiOpen(t, path)
	diagnostic := follower.TurnDiagnosticSince(90)
	if diagnostic == nil || !diagnostic.IsUsageLimit() {
		t.Fatalf("diagnostic %+v", diagnostic)
	}
	if diagnostic.HTTPStatus == nil || *diagnostic.HTTPStatus != 403 {
		t.Fatalf("status %v", diagnostic.HTTPStatus)
	}
	if follower.TurnDiagnosticSince(101) != nil {
		t.Fatal("an older failure describes a newer prompt")
	}
	kimiAppendLines(t, path, []any{
		acpFeaturesJSON(t, `{"type":"turn.started","agentId":"main","turnId":2,"time":200}`),
		failure,
		acpFeaturesJSON(t, `{"type":"turn.ended","agentId":"child","turnId":2,"reason":"failed","error":{"message":"quota exhausted"}}`),
	})
	kimiRefresh(t, follower)
	if follower.TurnDiagnosticSince(190) != nil {
		t.Fatal("another turn's failure was taken")
	}
	next := acpFeaturesSet(t, failure, int64(2), "turnId")
	// An incomplete JSONL append must not produce a diagnostic.
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(kimiRecordText(t, next)); err != nil {
		t.Fatal(err)
	}
	kimiRefresh(t, follower)
	if follower.TurnDiagnosticSince(190) != nil {
		t.Fatal("a partial line produced a diagnostic")
	}
	if _, err := file.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	kimiRefresh(t, follower)
	if follower.TurnDiagnosticSince(190) == nil {
		t.Fatal("the completed line produced no diagnostic")
	}
	kimiAppendLines(t, path, []any{
		acpFeaturesJSON(t, `{"type":"turn.started","agentId":"main","turnId":3,"time":300}`),
		acpFeaturesJSON(t, `{"type":"turn.ended","agentId":"main","turnId":3,"reason":"completed"}`),
	})
	kimiRefresh(t, follower)
	if follower.TurnDiagnosticSince(290) != nil {
		t.Fatal("a completed turn has a diagnostic")
	}
}

// #1132: Kimi Code 2.0.2 journals no `turn.started`; that event is
// observable only and never reaches `wire.jsonl`. The durable record that
// opens a main-agent turn is `turn.prompt`. These are the records of a turn
// whose stored OAuth token was refused, in the order Kimi writes them (keys
// and shapes from a real session wire stream and the issue).
//
// Hard-won: 8d4f80a: Kimi login failures were misreported as unanswered prompts, prompting futile resends.
func TestATurnOpenedByItsPromptRecordCarriesTheNativeFailure(t *testing.T) {
	temp := t.TempDir()
	path := filepath.Join(temp, "wire.jsonl")
	kimiAppendJSONL(t, path, []any{
		acpFeaturesJSON(t, `{"type":"agent.turn.started","turnId":0,"queueItemId":"q","time":1000,"kind":"event"}`),
		acpFeaturesJSON(t, `{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_1","turnId":0,"time":1001}`),
		acpFeaturesJSON(t, `{"type":"agent.turn.ended","turnId":0,"outcome":"failed","errorMessage":"OAuthUnauthorizedError: Stored token for \"kimi-code\" was rejected; re-login required.","time":1003,"kind":"event"}`),
		acpFeaturesJSON(t, `{"type":"turn.ended","agentId":"main","turnId":0,"reason":"failed","error":{"code":"internal","message":"Stored token for \"kimi-code\" was rejected; re-login required.","name":"OAuthUnauthorizedError","retryable":false},"durationMs":3,"time":1004}`),
		acpFeaturesJSON(t, `{"type":"prompt.completed","agentId":"main","promptId":"msg_1","reason":"failed","time":1005}`),
	})
	follower := kimiOpen(t, path)
	kimiSettled(t, follower, 1000, true)
	diagnostic := follower.TurnDiagnosticSince(1000)
	if diagnostic == nil {
		t.Fatal("the refused login is the turn's failure")
	}
	if diagnostic.Message != `Stored token for "kimi-code" was rejected; re-login required.` {
		t.Fatalf("message %q", diagnostic.Message)
	}
	if !core.TurnDiagnosticReportsAuthFailure(diagnostic) {
		t.Fatal("not an auth failure")
	}
	if follower.TurnDiagnosticSince(1002) != nil {
		t.Fatal("a later prompt has the failure")
	}

	// An earlier Kimi wrote neither `agentId` nor, on the prompt, a `turnId`
	// (a real wire stream from 2026-09-05).
	older := filepath.Join(temp, "older.jsonl")
	kimiAppendJSONL(t, older, []any{
		acpFeaturesJSON(t, `{"type":"turn.prompt","input":[],"origin":{"kind":"user"},"time":2000}`),
		acpFeaturesJSON(t, `{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":2,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":2001}`),
		acpFeaturesJSON(t, `{"type":"turn.ended","turnId":1,"reason":"completed","durationMs":1,"time":2002}`),
	})
	follower = kimiOpen(t, older)
	kimiSettled(t, follower, 2000, true)
	if usage := follower.TurnUsageSince(2000); usage == nil || usage.OutputTokens != 2 {
		t.Fatalf("usage %+v", usage)
	}

	// A child agent's records in the main stream are not the main turn's.
	child := filepath.Join(temp, "child.jsonl")
	kimiAppendJSONL(t, child, []any{
		acpFeaturesJSON(t, `{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":4,"time":3000}`),
		acpFeaturesJSON(t, `{"type":"turn.prompt","agentId":"agent-2","input":[],"origin":{"kind":"user"},"turnId":0,"time":3001}`),
		acpFeaturesJSON(t, `{"type":"turn.ended","agentId":"agent-2","turnId":0,"reason":"failed","error":{"message":"quota exhausted"}}`),
	})
	follower = kimiOpen(t, child)
	kimiSettled(t, follower, 3000, false)
	if follower.TurnDiagnosticSince(3000) != nil {
		t.Fatal("a child's failure is the main turn's")
	}
}

func TestResolveUsesLastMatchingIndexRowAndValidatesState(t *testing.T) {
	temp, sessionID, sessionDir := kimiSessionFixture(t)
	second := filepath.Join(temp, "sessions/other", sessionID)
	if err := os.MkdirAll(second, 0o755); err != nil {
		t.Fatal(err)
	}
	kimiWriteJSON(t, filepath.Join(second, stateFile), map[string]any{"id": sessionID})
	kimiWriteIndex(t, temp, []any{
		map[string]any{"sessionId": sessionID, "sessionDir": sessionDir},
		map[string]any{"sessionId": sessionID, "sessionDir": second},
	})
	resolved, err := ResolveSessionDir(temp, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	want, err := core.EvalSymlinks(second)
	if err != nil {
		t.Fatal(err)
	}
	if resolved != want {
		t.Fatalf("resolved %s, want %s", resolved, want)
	}
}

func TestResolveRejectsSessionPathOutsideHome(t *testing.T) {
	temp, sessionID, _ := kimiSessionFixture(t)
	outside := t.TempDir()
	outsideSession := filepath.Join(outside, "session")
	if err := os.MkdirAll(outsideSession, 0o755); err != nil {
		t.Fatal(err)
	}
	kimiWriteJSON(t, filepath.Join(outsideSession, stateFile), map[string]any{"id": sessionID})
	kimiWriteIndex(t, temp, []any{map[string]any{"sessionId": sessionID, "sessionDir": outsideSession}})
	_, err := ResolveSessionDir(temp, sessionID)
	if err == nil || !strings.Contains(err.Error(), "escapes Kimi home") {
		t.Fatalf("error %v", err)
	}
}

func TestResolveRejectsStateIDMismatch(t *testing.T) {
	temp, sessionID, sessionDir := kimiSessionFixture(t)
	kimiWriteJSON(t, filepath.Join(sessionDir, stateFile), map[string]any{"id": "other"})
	kimiWriteIndex(t, temp, []any{map[string]any{"sessionId": sessionID, "sessionDir": sessionDir}})
	_, err := ResolveSessionDir(temp, sessionID)
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("error %v", err)
	}
}

func TestDuplicateStartsAreIdempotentAndTerminalStatusIsIgnored(t *testing.T) {
	wire := filepath.Join(t.TempDir(), "wire.jsonl")
	start := kimiLifecycle(t, taskStarted, "same", nil, true, "agent")
	terminate := kimiLifecycle(t, taskTerminated, "same", nil, true, "agent")
	info, _ := terminate.Get("info")
	infoObject := info.(jsonvalue.Object)
	infoObject.Set("status", "aborted")
	terminate.Set("info", infoObject)
	kimiAppendJSONL(t, wire, []any{start, start, terminate})
	snapshot, err := FullScan(wire)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Tasks) != 0 {
		t.Fatalf("tasks %v", snapshot.Tasks)
	}
}

// Hard-won: 492a4bd: Kimi background shells were invisible and could not be stopped while the turn ran.
func TestDetachedProcessTaskIsTrackedUntilItTerminates(t *testing.T) {
	wire := filepath.Join(t.TempDir(), "wire.jsonl")
	// Kimi's process records carry no info.agentId and may omit timeoutMs.
	parent := "tool_bash"
	withoutInfoAgent := func(record jsonvalue.Object) jsonvalue.Object {
		info, _ := record.Get("info")
		infoObject := info.(jsonvalue.Object).Clone()
		infoObject.Delete("agentId")
		record = record.Clone()
		record.Set("info", infoObject)
		return record
	}
	start := withoutInfoAgent(kimiLifecycle(t, taskStarted, "bash-r5ae", &parent, true, "process"))
	terminate := withoutInfoAgent(kimiLifecycle(t, taskTerminated, "bash-r5ae", &parent, true, "process"))
	kimiAppendJSONL(t, wire, []any{start})

	snapshot, err := FullScan(wire)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, task := range snapshot.Tasks {
		ids = append(ids, task.TaskID)
	}
	if !reflect.DeepEqual(ids, []string{"bash-r5ae"}) {
		t.Fatalf("tasks %v", ids)
	}
	if task := snapshot.Task("bash-r5ae"); task.ParentToolCallID == nil || *task.ParentToolCallID != "tool_bash" {
		t.Fatalf("parent %v", task.ParentToolCallID)
	}

	kimiAppendJSONL(t, wire, []any{start, terminate})
	snapshot, err = FullScan(wire)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Tasks) != 0 {
		t.Fatalf("tasks %v", snapshot.Tasks)
	}
}

func TestLegacyTerminationAliasRemovesTask(t *testing.T) {
	wire := filepath.Join(t.TempDir(), "wire.jsonl")
	kimiAppendJSONL(t, wire, []any{
		kimiLifecycle(t, legacyTaskStarted, "legacy", nil, true, "agent"),
		kimiLifecycle(t, legacyTaskTerminated, "legacy", nil, true, "agent"),
	})
	snapshot, err := FullScan(wire)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Tasks) != 0 {
		t.Fatalf("tasks %v", snapshot.Tasks)
	}
}

func TestFollowerRetainsPartialLineUntilCompletion(t *testing.T) {
	temp := t.TempDir()
	wire := filepath.Join(temp, "wire.jsonl")
	line := kimiRecordText(t, kimiLifecycle(t, taskStarted, "partial", nil, true, "agent"))
	if err := os.WriteFile(wire, []byte(line[:len(line)/2]), 0o644); err != nil {
		t.Fatal(err)
	}
	follower := kimiOpen(t, wire)
	if len(follower.Snapshot().Tasks) != 0 {
		t.Fatal("a partial line produced a task")
	}
	appendBytes := func(path string, parts ...[]byte) {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		for _, part := range parts {
			if _, err := file.Write(part); err != nil {
				t.Fatal(err)
			}
		}
	}
	appendBytes(wire, []byte(line[len(line)/2:]), []byte("\n"))
	if _, ok := kimiRefresh(t, follower).(KimiWireRefreshUpdated); !ok {
		t.Fatal("refresh did not update")
	}
	if tasks := follower.Snapshot().Tasks; len(tasks) == 0 || tasks[0].TaskID != "partial" {
		t.Fatalf("tasks %v", tasks)
	}

	// A partial task line can begin exactly after bytes consumed from an
	// unrelated complete record; keep this offset case with the same
	// partial-line completion invariant.
	equalWire := filepath.Join(temp, "equal-tail.jsonl")
	complete := []byte("{\"type\":\"unknown\"}\n")
	partial := kimiRecordText(t, kimiLifecycle(t, taskStarted, "equal-tail", nil, true, "agent"))
	if len(partial) < len(complete) {
		t.Fatal("fixture too short")
	}
	prefix := append(slices.Clone(complete), partial[:len(complete)]...)
	if err := os.WriteFile(equalWire, prefix, 0o644); err != nil {
		t.Fatal(err)
	}
	follower = kimiOpen(t, equalWire)
	if len(follower.Snapshot().Tasks) != 0 {
		t.Fatal("a partial line produced a task")
	}
	appendBytes(equalWire, []byte(partial[len(complete):]), []byte("\n"))
	kimiRefresh(t, follower)
	if tasks := follower.Snapshot().Tasks; len(tasks) == 0 || tasks[0].TaskID != "equal-tail" {
		t.Fatalf("tasks %v", tasks)
	}
}

func TestMalformedRelevantLineFailsClosed(t *testing.T) {
	wire := filepath.Join(t.TempDir(), "wire.jsonl")
	if err := os.WriteFile(wire, []byte("{\"type\":\"task.started\",\"agentId\":\"main\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := FullScan(wire)
	if err == nil || !strings.Contains(err.Error(), "task lifecycle") {
		t.Fatalf("error %v", err)
	}
}

func TestFollowerDetectsTruncationAndReplacement(t *testing.T) {
	wire := filepath.Join(t.TempDir(), "wire.jsonl")
	kimiAppendJSONL(t, wire, []any{acpFeaturesJSON(t, `{"type":"unknown"}`)})
	follower := kimiOpen(t, wire)
	if err := os.WriteFile(wire, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ensure filesystems with coarse timestamp granularity still expose the
	// replacement through the Unix inode identity or prefix sample.
	time.Sleep(2 * time.Millisecond)
	if _, ok := kimiRefresh(t, follower).(KimiWireRefreshRescanRequired); !ok {
		t.Fatal("the replacement was not detected")
	}
}

// kimiRecords is Rust's slice of json! records.
func kimiRecords(t *testing.T, texts ...string) []any {
	t.Helper()
	records := make([]any, 0, len(texts))
	for _, text := range texts {
		records = append(records, acpFeaturesJSON(t, text))
	}
	return records
}

func kimiCurrentTurn(t *testing.T, follower *KimiWireFollower, what string) KimiNativeTurn {
	t.Helper()
	turn := follower.CurrentTurn()
	if turn == nil {
		t.Fatalf("no current turn: %s", what)
	}
	return *turn
}

func kimiAssertBatch(t *testing.T, follower *KimiWireFollower, want []KimiNativeTurn) {
	t.Helper()
	if got := follower.TakeTurnBatch(); !reflect.DeepEqual(got, want) {
		t.Fatalf("batch %#v\nwant %#v", got, want)
	}
}

// The record order #1705 reports: the prompt's turn ends, its prompt
// completes, and Kimi's own notification turn opens and later ends.
func TestCurrentTurnReportsTheIssueTurnSequenceAndItsNotificationSuccessor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	kimiAppendJSONL(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_0","turnId":0,"time":1000}`,
		`{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":5,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1001}`,
		`{"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed","durationMs":2,"time":1002}`,
		`{"type":"prompt.completed","agentId":"main","promptId":"msg_0","reason":"completed","time":1003}`))
	follower := kimiOpen(t, path)
	turn := kimiCurrentTurn(t, follower, "the prompt turn")
	if !reflect.DeepEqual(turn.ID, KimiNativeTurnNumber(0)) || turn.StartedAtMs != 1000 || !turn.Ended || turn.Failed || turn.Diagnostic != nil {
		t.Fatalf("turn %#v", turn)
	}
	if !turn.Baseline {
		t.Fatal("a complete scan materialized this turn")
	}
	if turn.Notification {
		t.Fatal("the prompt turn is not a notification")
	}
	if turn.NotificationTaskID != nil {
		t.Fatalf("task id %v", *turn.NotificationTaskID)
	}
	if usage := follower.TurnUsageSince(1000); usage == nil || usage.OutputTokens != 5 {
		t.Fatalf("usage attribution is unchanged: %#v", usage)
	}
	// The baseline scan reports its turn.
	kimiAssertBatch(t, follower, []KimiNativeTurn{turn})

	// The notification opener carries the origin that tells the relay this
	// turn is Kimi's own, not one of Mjolnir's prompts.
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-r5ae","status":"completed","notificationId":"task:bash-r5ae:completed"},"trigger":"notify","promptId":"task:bash-r5ae:completed","turnId":1,"time":1019}`))
	kimiRefresh(t, follower)
	turn = kimiCurrentTurn(t, follower, "the notification turn")
	if !reflect.DeepEqual(turn.ID, KimiNativeTurnNumber(1)) || turn.StartedAtMs != 1019 || turn.Ended || !turn.Notification {
		t.Fatalf("turn %#v", turn)
	}
	if turn.NotificationTaskID == nil || *turn.NotificationTaskID != "bash-r5ae" {
		t.Fatalf("task id %v", turn.NotificationTaskID)
	}
	if turn.Baseline {
		t.Fatal("an incremental append opened this turn")
	}
	if follower.TurnUsageSince(1019) != nil {
		t.Fatal("no usage yet")
	}
	kimiAssertBatch(t, follower, []KimiNativeTurn{turn})

	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":7,"output":3,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1030}`,
		`{"type":"turn.ended","agentId":"main","turnId":1,"reason":"failed","error":{"message":"quota exhausted"},"time":1031}`,
		`{"type":"prompt.completed","agentId":"main","promptId":"task:bash-r5ae:completed","reason":"failed","time":1032}`))
	kimiRefresh(t, follower)
	turn = kimiCurrentTurn(t, follower, "the failed notification turn")
	if !reflect.DeepEqual(turn.ID, KimiNativeTurnNumber(1)) || !turn.Ended || !turn.Failed || turn.Diagnostic == nil || turn.Diagnostic.Message != "quota exhausted" {
		t.Fatalf("turn %#v", turn)
	}
	if usage := follower.TurnUsageSince(1019); usage == nil || usage.OutputTokens != 3 {
		t.Fatalf("usage %#v", usage)
	}
	kimiAssertBatch(t, follower, []KimiNativeTurn{turn})

	// `failed` stays true even when the closing record carries no error this
	// build can parse.
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":2,"time":1040}`,
		`{"type":"turn.ended","agentId":"main","turnId":2,"reason":"failed","time":1041}`))
	kimiRefresh(t, follower)
	turn = kimiCurrentTurn(t, follower, "the unparsed failure")
	if !reflect.DeepEqual(turn.ID, KimiNativeTurnNumber(2)) || !turn.Ended || !turn.Failed || turn.Diagnostic != nil {
		t.Fatalf("turn %#v", turn)
	}
	if turn.NotificationTaskID != nil {
		t.Fatalf("task id %v", *turn.NotificationTaskID)
	}
	kimiAssertBatch(t, follower, []KimiNativeTurn{turn})
}

// One append can close a notification turn and open the wake prompt it
// deferred. Both must be reported together so a relay can settle the old
// turn and start the new one under one lock hold, before the queue is
// promoted.
func TestBatchKeepsTheEndedTurnBeforeItsDeferredWakeSuccessor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	follower := kimiOpen(t, path)
	if follower.CurrentTurn() != nil || len(follower.TakeTurnBatch()) != 0 {
		t.Fatal("an empty stream has no turn")
	}
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-681xsupq","status":"completed","notificationId":"task:bash-681xsupq:completed"},"trigger":"notify","promptId":"task:bash-681xsupq:completed","turnId":1,"time":1000}`))
	kimiRefresh(t, follower)
	if got := len(follower.TakeTurnBatch()); got != 1 {
		t.Fatalf("batch %d", got)
	}

	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.ended","agentId":"main","turnId":1,"reason":"completed","durationMs":8025,"time":1005}`,
		`{"type":"prompt.completed","agentId":"main","promptId":"task:bash-681xsupq:completed","reason":"completed","time":1006}`,
		// The wake prompt Kimi deferred, now running as an ordinary user
		// turn.
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"trigger":"normal","promptId":"msg_wake","turnId":2,"time":1007}`))
	kimiRefresh(t, follower)
	batch := follower.TakeTurnBatch()
	if len(batch) != 2 {
		t.Fatalf("the replaced turn is preserved before its successor: %#v", batch)
	}
	settled := batch[0]
	if !reflect.DeepEqual(settled.ID, KimiNativeTurnNumber(1)) || settled.StartedAtMs != 1000 || !settled.Ended ||
		settled.Failed || settled.Diagnostic != nil || !settled.Notification || settled.Baseline {
		t.Fatalf("settled %#v", settled)
	}
	current := batch[1]
	if !reflect.DeepEqual(current.ID, KimiNativeTurnNumber(2)) || current.StartedAtMs != 1007 || current.Ended || current.Notification {
		t.Fatalf("current %#v", current)
	}
	if settled.IsSameTurn(&current) {
		t.Fatal("two turns")
	}
	if got := kimiCurrentTurn(t, follower, "the wake turn"); !reflect.DeepEqual(got, current) {
		t.Fatalf("current turn %#v", got)
	}

	// A poll with no new records reports no change.
	kimiRefresh(t, follower)
	if len(follower.TakeTurnBatch()) != 0 {
		t.Fatal("no change")
	}
	if got := kimiCurrentTurn(t, follower, "still the wake turn"); !reflect.DeepEqual(got.ID, KimiNativeTurnNumber(2)) {
		t.Fatalf("current %#v", got)
	}

	// A second settle-then-start batch behaves the same way.
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.ended","agentId":"main","turnId":2,"reason":"completed","time":1010}`,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":3,"time":1011}`))
	kimiRefresh(t, follower)
	batch = follower.TakeTurnBatch()
	if len(batch) != 2 || !reflect.DeepEqual(batch[0].ID, KimiNativeTurnNumber(2)) || !batch[0].Ended ||
		!reflect.DeepEqual(batch[1].ID, KimiNativeTurnNumber(3)) || batch[1].Ended {
		t.Fatalf("batch %#v", batch)
	}
}

// A turn that opens and closes between two polls is still reported, and
// stays current until a newer opener replaces it so a consumer can settle it
// exactly once.
func TestTurnOpenedAndClosedBetweenPollsIsReportedUntilReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	follower := kimiOpen(t, path)
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","turnId":7,"time":2000}`,
		`{"type":"turn.ended","agentId":"main","turnId":7,"reason":"completed","time":2001}`))
	kimiRefresh(t, follower)
	turn := kimiCurrentTurn(t, follower, "the between-polls turn")
	if !reflect.DeepEqual(turn.ID, KimiNativeTurnNumber(7)) || !turn.Ended || turn.Baseline {
		t.Fatalf("turn %#v", turn)
	}
	kimiAssertBatch(t, follower, []KimiNativeTurn{turn})

	kimiRefresh(t, follower)
	again := kimiCurrentTurn(t, follower, "the retained turn")
	if !reflect.DeepEqual(again.ID, KimiNativeTurnNumber(7)) || !again.Ended {
		t.Fatalf("the ended turn stays current across polls: %#v", again)
	}
	if len(follower.TakeTurnBatch()) != 0 {
		t.Fatal("no change")
	}

	// The ended turn was already reported, so its later replacement does
	// not settle it a second time.
	kimiAppendLines(t, path, kimiRecords(t, `{"type":"turn.prompt","agentId":"main","turnId":8,"time":2010}`))
	kimiRefresh(t, follower)
	batch := follower.TakeTurnBatch()
	if len(batch) != 1 || !reflect.DeepEqual(batch[0].ID, KimiNativeTurnNumber(8)) || batch[0].Ended {
		t.Fatalf("batch %#v", batch)
	}
	if got := kimiCurrentTurn(t, follower, "the replacement"); !reflect.DeepEqual(got.ID, KimiNativeTurnNumber(8)) {
		t.Fatalf("current %#v", got)
	}
}

func TestBaselineMarksScanHistoryAndPreservesALiveTurnAcrossRescan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	kimiAppendJSONL(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","turnId":0,"time":100}`,
		`{"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed","time":101}`))
	follower := kimiOpen(t, path)
	if !kimiCurrentTurn(t, follower, "history").Baseline {
		t.Fatal("the scanned turn is baseline")
	}
	if got := len(follower.TakeTurnBatch()); got != 1 {
		t.Fatalf("batch %d", got)
	}

	kimiAppendLines(t, path, kimiRecords(t, `{"type":"turn.prompt","agentId":"main","turnId":1,"time":200}`))
	kimiRefresh(t, follower)
	if kimiCurrentTurn(t, follower, "live").Baseline {
		t.Fatal("an appended turn is live")
	}
	if got := len(follower.TakeTurnBatch()); got != 1 {
		t.Fatalf("batch %d", got)
	}

	// A rescan preserves the live provenance of a turn it has seen open.
	if _, err := follower.Rescan(); err != nil {
		t.Fatal(err)
	}
	if kimiCurrentTurn(t, follower, "rescanned").Baseline {
		t.Fatal("the rescan kept the live provenance")
	}
	if got := len(follower.TakeTurnBatch()); got != 1 {
		t.Fatalf("batch %d", got)
	}

	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.ended","agentId":"main","turnId":1,"reason":"completed","time":201}`,
		`{"type":"turn.prompt","agentId":"main","turnId":2,"time":202}`))
	kimiRefresh(t, follower)
	batch := follower.TakeTurnBatch()
	if len(batch) != 2 || !reflect.DeepEqual(batch[0].ID, KimiNativeTurnNumber(1)) || !batch[0].Ended ||
		!reflect.DeepEqual(batch[1].ID, KimiNativeTurnNumber(2)) || batch[1].Baseline {
		t.Fatalf("batch %#v", batch)
	}

	// A different turn materialized by a complete scan is history again.
	kimiAppendJSONL(t, path, kimiRecords(t, `{"type":"turn.prompt","agentId":"main","turnId":9,"time":300}`))
	if _, err := follower.Rescan(); err != nil {
		t.Fatal(err)
	}
	turn := kimiCurrentTurn(t, follower, "the new history")
	if !reflect.DeepEqual(turn.ID, KimiNativeTurnNumber(9)) || !turn.Baseline {
		t.Fatalf("turn %#v", turn)
	}
	batch = follower.TakeTurnBatch()
	if len(batch) != 1 || !batch[0].Baseline {
		t.Fatalf("batch %#v", batch)
	}
}

// A complete scan after a transient read failure still proves how the turn
// a relay already attributes ended, and reports every boundary that
// happened while the follower was catching up.
func TestRescanReportsTheObservedFailedTurnAndItsLaterBoundariesInOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	follower := kimiOpen(t, path)
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":0,"time":1000}`))
	kimiRefresh(t, follower)
	if kimiCurrentTurn(t, follower, "the opened turn").Baseline {
		t.Fatal("a live opener is not baseline")
	}
	if got := len(follower.TakeTurnBatch()); got != 1 {
		t.Fatalf("batch %d", got)
	}

	// The follower cannot read incrementally; the journal advances before a
	// complete scan recovers it.
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":5,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1001}`,
		`{"type":"turn.ended","agentId":"main","turnId":0,"reason":"failed","error":{"message":"quota exhausted"},"time":1002}`,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":1,"time":1003}`,
		`{"type":"turn.ended","agentId":"main","turnId":1,"reason":"completed","time":1004}`))
	if _, err := follower.Rescan(); err != nil {
		t.Fatal(err)
	}
	batch := follower.TakeTurnBatch()
	if len(batch) != 2 {
		t.Fatalf("the observed turn and its successor: %#v", batch)
	}
	failed := batch[0]
	if !reflect.DeepEqual(failed.ID, KimiNativeTurnNumber(0)) {
		t.Fatalf("failed id %#v", failed.ID)
	}
	if !failed.Ended || !failed.Failed {
		t.Fatalf("failed turn %#v", failed)
	}
	if failed.Diagnostic == nil || failed.Diagnostic.Message != "quota exhausted" {
		t.Fatalf("failed diagnostic %#v", failed.Diagnostic)
	}
	if failed.Baseline {
		t.Fatal("the relay already observed this turn live")
	}
	successor := batch[1]
	if !reflect.DeepEqual(successor.ID, KimiNativeTurnNumber(1)) {
		t.Fatalf("successor id %#v", successor.ID)
	}
	if !successor.Ended || successor.Failed {
		t.Fatalf("successor %#v", successor)
	}
	if successor.Baseline {
		t.Fatal("a later boundary is not history")
	}
	if current := kimiCurrentTurn(t, follower, "the successor"); !reflect.DeepEqual(current, successor) {
		t.Fatalf("current %#v\nwant %#v", current, successor)
	}

	// The retained scan still serves the observed turn's final usage and
	// diagnostic after CurrentTurn moved on.
	known := follower.TurnFor(&failed)
	if known == nil || !known.Ended || !known.Failed {
		t.Fatalf("known %#v", known)
	}
	if known.Diagnostic == nil || known.Diagnostic.Message != "quota exhausted" {
		t.Fatalf("known diagnostic %#v", known.Diagnostic)
	}
	if usage := follower.TurnUsageFor(&failed); usage == nil || usage.OutputTokens != 5 {
		t.Fatalf("usage %#v", usage)
	}

	// A second scan proves the same final state and replays nothing.
	if _, err := follower.Rescan(); err != nil {
		t.Fatal(err)
	}
	if batch := follower.TakeTurnBatch(); len(batch) != 0 {
		t.Fatalf("replayed %#v", batch)
	}
}

// A truncated stream that happens to contain the observed identity is not
// continuity: replaying it could publish a rewritten history, so only the
// current turn is baselined.
func TestRescanWithATruncatedStreamBaselinesInsteadOfReplaying(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	follower := kimiOpen(t, path)
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","turnId":0,"time":1000}`,
		`{"type":"unknown","padding":"`+strings.Repeat("x", 256)+`"}`))
	kimiRefresh(t, follower)
	if kimiCurrentTurn(t, follower, "the opened turn").Baseline {
		t.Fatal("a live opener is not baseline")
	}
	if got := len(follower.TakeTurnBatch()); got != 1 {
		t.Fatalf("batch %d", got)
	}

	// The same observed identity, but the stream is now shorter than the
	// offset this follower committed: a rewrite, not an append.
	kimiAppendJSONL(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","turnId":0,"time":1000}`,
		`{"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed","time":1001}`))
	if _, err := follower.Rescan(); err != nil {
		t.Fatal(err)
	}
	batch := follower.TakeTurnBatch()
	if len(batch) != 1 {
		t.Fatalf("batch %#v", batch)
	}
	if !reflect.DeepEqual(batch[0].ID, KimiNativeTurnNumber(0)) {
		t.Fatalf("id %#v", batch[0].ID)
	}
	if !batch[0].Ended {
		t.Fatal("the turn ended")
	}
	if !batch[0].Baseline {
		t.Fatal("a truncated stream is history")
	}
}

// The clock can be set back around a restart, and Kimi can rewrite its journal
// when it loads it. Neither changes which work the dead process left open.
func TestOnlyWorkTheDeadProcessLeftOpenIsEndedByAFullScan(t *testing.T) {
	home, sessionID, sessionDir := kimiSessionFixture(t)
	kimiWriteIndex(t, home, []any{map[string]any{"sessionId": sessionID, "sessionDir": sessionDir}})
	path := kimiMainWirePath(sessionDir)
	dropped := `{"type":"plan.revision","path":"legacy","time":4999}`
	dead := []string{
		`{"type":"turn.prompt","agentId":"main","turnId":4,"trigger":"normal","time":5000}`,
		kimiMonitorTaskStarted("bash-dead", 5_001),
		kimiMonitorTaskStarted("agent-reused", 5_002),
	}
	kimiAppendJSONL(t, path, kimiRecords(t, append([]string{dropped}, dead...)...))
	left, err := readKimiOpenWork(&LaunchSpec{
		Harness:       core.HarnessKindKimi,
		Environment:   map[string]string{core.HarnessKindKimi.HomeEnv(): home},
		ResumeSession: &sessionID,
	})
	if err != nil {
		t.Fatal(err)
	}

	// The next process rewrites the journal without the old plan record.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	kimiAppendJSONL(t, path, kimiRecords(t, dead...))
	follower, err := KimiWireFollowerOpen(path, left)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot := follower.Snapshot(); !kimiCurrentTurn(t, follower, "the dead turn").Ended || !snapshot.IsEmpty() {
		t.Fatalf("dead work is still open: %#v", snapshot)
	}

	// It then starts work of its own, stamped earlier by a clock set back.
	kimiAppendJSONL(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","turnId":5,"trigger":"notify","time":3000}`,
		kimiMonitorTaskStarted("bash-live", 3_001),
		kimiMonitorTaskStarted("agent-reused", 3_002)))
	snapshot, err := follower.Rescan()
	if err != nil {
		t.Fatal(err)
	}
	if kimiCurrentTurn(t, follower, "the live turn").Ended || len(snapshot.Tasks) != 2 ||
		snapshot.Task("bash-live") == nil || snapshot.Task("agent-reused") == nil {
		t.Fatalf("live work was ended: %#v", snapshot)
	}
}

func TestATurnWithoutATurnIDUsesItsOpenerTimeAsIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	kimiAppendJSONL(t, path, kimiRecords(t,
		`{"type":"turn.prompt","input":[],"origin":{"kind":"user"},"time":2000}`,
		`{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":2,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":2001}`,
		`{"type":"turn.ended","turnId":1,"reason":"completed","durationMs":1,"time":2002}`))
	follower := kimiOpen(t, path)
	first := kimiCurrentTurn(t, follower, "the first turn")
	if first.ID != nil {
		t.Fatalf("the closing record's id is not the opener's: %#v", first.ID)
	}
	if first.StartedAtMs != 2000 || !first.Ended || !first.Baseline {
		t.Fatalf("first %#v", first)
	}
	kimiAssertBatch(t, follower, []KimiNativeTurn{first})

	kimiAppendLines(t, path, kimiRecords(t, `{"type":"turn.prompt","input":[],"origin":{"kind":"user"},"time":3000}`))
	kimiRefresh(t, follower)
	second := kimiCurrentTurn(t, follower, "the second turn")
	if second.ID != nil || second.StartedAtMs != 3000 || first.IsSameTurn(&second) {
		t.Fatalf("second %#v", second)
	}
	kimiAssertBatch(t, follower, []KimiNativeTurn{second})
}

func TestRepeatedStringTurnIDKeepsTheTurnAndMergesTheNotification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	kimiAppendJSONL(t, path, kimiRecords(t,
		`{"type":"turn.started","agentId":"main","turnId":"turn-a","time":100}`,
		`{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":5,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":101}`,
		// A later opener for the same turn adds the notification origin the
		// first record did not carry.
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-r5ae"},"trigger":"notify","promptId":"task:bash-r5ae:completed","turnId":"turn-a","time":102}`))
	follower := kimiOpen(t, path)
	turn := kimiCurrentTurn(t, follower, "the string turn")
	if !reflect.DeepEqual(turn.ID, KimiNativeTurnText("turn-a")) {
		t.Fatalf("id %#v", turn.ID)
	}
	if turn.StartedAtMs != 100 {
		t.Fatalf("the repeated opener does not restart it: %d", turn.StartedAtMs)
	}
	if turn.Ended || !turn.Notification {
		t.Fatalf("turn %#v", turn)
	}
	if turn.NotificationTaskID == nil || *turn.NotificationTaskID != "bash-r5ae" {
		t.Fatalf("task id %v", turn.NotificationTaskID)
	}
	if usage := follower.TurnUsageSince(100); usage == nil || usage.OutputTokens != 5 {
		t.Fatalf("usage %#v", usage)
	}
	kimiAssertBatch(t, follower, []KimiNativeTurn{turn})
}

// The boundary scan can end a prompt's turn and open its successor in the
// same append. The successor replaces CurrentTurn, so the prompt's final
// usage and diagnostic must be readable from the scan that materialized
// them.
func TestRetainedScanReportsTheReplacedPromptTurnsFinalUsageAndDiagnostic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	follower := kimiOpen(t, path)
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_prompt","turnId":1,"time":1000}`))
	kimiRefresh(t, follower)
	if got := len(follower.TakeTurnBatch()); got != 1 {
		t.Fatalf("batch %d", got)
	}
	open := kimiCurrentTurn(t, follower, "the open prompt turn")
	if open.Ended {
		t.Fatal("the turn is open")
	}
	if follower.TurnUsageFor(&open) != nil {
		t.Fatal("no usage yet")
	}

	// Usage records alone do not change the turn identity or the retained
	// scan, but the still-current turn has accumulated them.
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":2,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1001}`))
	kimiRefresh(t, follower)
	if len(follower.TakeTurnBatch()) != 0 {
		t.Fatal("usage alone changes no turn")
	}
	if usage := follower.TurnUsageFor(&open); usage == nil || usage.InputTokens != 10 || usage.OutputTokens != 2 {
		t.Fatalf("the current turn carries its accumulated usage: %#v", usage)
	}

	// One append: the prompt's turn ends, then Kimi's notification turn
	// opens. CurrentTurn moves to the notification turn before the monitor
	// can read the prompt turn again.
	kimiAppendLines(t, path, kimiRecords(t,
		`{"type":"turn.ended","agentId":"main","turnId":1,"reason":"failed","error":{"message":"prompt provider failure"},"time":1002}`,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-1","status":"completed","notificationId":"task:bash-1:completed"},"promptId":"task:bash-1:completed","turnId":2,"trigger":"notify","time":1003}`,
		`{"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":700,"output":70,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1004}`))
	kimiRefresh(t, follower)
	if got := len(follower.TakeTurnBatch()); got != 2 {
		t.Fatalf("batch %d", got)
	}
	current := kimiCurrentTurn(t, follower, "the notification turn")
	if !reflect.DeepEqual(current.ID, KimiNativeTurnNumber(2)) || !current.Notification {
		t.Fatalf("current %#v", current)
	}

	issued := follower.LastScanPromptTurnSince(1000)
	if issued == nil {
		t.Fatal("the prompt-owned turn from the boundary scan")
	}
	if !reflect.DeepEqual(issued.ID, KimiNativeTurnNumber(1)) || !issued.Ended || !issued.Failed {
		t.Fatalf("issued %#v", issued)
	}
	if issued.Diagnostic == nil || issued.Diagnostic.Message != "prompt provider failure" {
		t.Fatalf("diagnostic %#v", issued.Diagnostic)
	}
	if got := follower.TurnFor(issued); !reflect.DeepEqual(got, issued) {
		t.Fatalf("the retained final view is the tracked identity's latest state: %#v", got)
	}
	if got := follower.TurnFor(&current); !reflect.DeepEqual(got, &current) {
		t.Fatalf("current view %#v", got)
	}
	usage := follower.TurnUsageFor(issued)
	if usage == nil || usage.InputTokens != 10 || usage.OutputTokens != 2 || usage.Scope != core.UsageScopeTurn {
		t.Fatalf("usage %#v", usage)
	}
	// The successor's own usage is not the prompt's.
	successor := follower.TurnUsageFor(&current)
	if successor == nil || successor.InputTokens != 700 || successor.OutputTokens != 70 {
		t.Fatalf("successor usage %#v", successor)
	}

	// A scan with no turn change keeps the boundary scan's final data.
	kimiRefresh(t, follower)
	if len(follower.TakeTurnBatch()) != 0 {
		t.Fatal("no change")
	}
	retained := follower.LastScanPromptTurnSince(1000)
	if retained == nil || retained.Diagnostic == nil || retained.Diagnostic.Message != "prompt provider failure" {
		t.Fatalf("retained %#v", retained)
	}
	if usage := follower.TurnUsageFor(issued); usage == nil || usage.OutputTokens != 2 {
		t.Fatalf("usage %#v", usage)
	}
}

func TestNotificationTaskIdentityMergesAndFallsBackToTheNotificationID(t *testing.T) {
	temp := t.TempDir()
	path := filepath.Join(temp, "wire.jsonl")
	kimiAppendJSONL(t, path, kimiRecords(t,
		`{"type":"turn.started","agentId":"main","turnId":"turn-n","time":100}`,
		// No `origin.taskId`; the notification id states the task.
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","notificationId":"task:agent-7:completed"},"trigger":"notify","promptId":"task:agent-7:completed","turnId":"turn-n","time":101}`))
	turn := kimiCurrentTurn(t, kimiOpen(t, path), "the split turn")
	if !turn.Notification || turn.NotificationTaskID == nil || *turn.NotificationTaskID != "agent-7" {
		t.Fatalf("turn %#v", turn)
	}

	// The prompt id is the last fallback when the opener has no origin task
	// identity at all.
	fallback := filepath.Join(temp, "fallback.jsonl")
	kimiAppendJSONL(t, fallback, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task"},"trigger":"notify","promptId":"task:bash-9:completed","turnId":9,"time":200}`))
	if turn := kimiCurrentTurn(t, kimiOpen(t, fallback), "the fallback turn"); turn.NotificationTaskID == nil || *turn.NotificationTaskID != "bash-9" {
		t.Fatalf("turn %#v", turn)
	}

	// A non-notification turn never gets a task identity, even with a
	// task-shaped prompt id.
	user := filepath.Join(temp, "user.jsonl")
	kimiAppendJSONL(t, user, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"trigger":"normal","promptId":"task:fake:completed","turnId":10,"time":300}`))
	if turn := kimiCurrentTurn(t, kimiOpen(t, user), "the user turn"); turn.NotificationTaskID != nil {
		t.Fatalf("turn %#v", turn)
	}
}

// A task can start and terminate between two polls: no task-level snapshot
// ever contains it, so the termination record itself must reach the caller
// for the delayed notification turn that answers it.
func TestATaskThatStartsAndTerminatesBetweenPollsIsEmittedForItsNotification(t *testing.T) {
	wire := filepath.Join(t.TempDir(), "wire.jsonl")
	if err := os.WriteFile(wire, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	follower := kimiOpen(t, wire)
	if len(follower.TakeTaskTerminations()) != 0 {
		t.Fatal("no terminations yet")
	}

	// Both records land in one append, so the active task level is empty
	// before and after: the usual set difference cannot see the
	// termination.
	kimiAppendLines(t, wire, []any{
		kimiLifecycle(t, taskStarted, "bash-one-scan", nil, true, "process"),
		kimiLifecycle(t, taskTerminated, "bash-one-scan", nil, true, "process"),
	})
	kimiRefresh(t, follower)
	if snapshot := follower.Snapshot(); len(snapshot.Tasks) != 0 {
		t.Fatalf("tasks %#v", snapshot.Tasks)
	}
	if got := follower.TakeTaskTerminations(); !slices.Equal(got, []string{"bash-one-scan"}) {
		t.Fatalf("terminations %v", got)
	}

	// The notification turn arrives in a later scan and names the same
	// task, which is how the relay matches it to the held termination.
	kimiAppendLines(t, wire, kimiRecords(t,
		`{"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-one-scan","status":"completed","notificationId":"task:bash-one-scan:completed"},"trigger":"notify","promptId":"task:bash-one-scan:completed","turnId":1,"time":1000}`))
	kimiRefresh(t, follower)
	if len(follower.TakeTaskTerminations()) != 0 {
		t.Fatal("no new termination")
	}
	turn := kimiCurrentTurn(t, follower, "the notification turn")
	if !turn.Notification || turn.NotificationTaskID == nil || *turn.NotificationTaskID != "bash-one-scan" {
		t.Fatalf("turn %#v", turn)
	}
	kimiAssertBatch(t, follower, []KimiNativeTurn{turn})

	// A complete scan is history: it must not re-emit the termination.
	if _, err := follower.Rescan(); err != nil {
		t.Fatal(err)
	}
	if len(follower.TakeTaskTerminations()) != 0 {
		t.Fatal("a rescan re-emitted the termination")
	}

	// An append-only termination after a rescan is still fresh. Detached
	// agents are reported the same way as processes.
	kimiAppendLines(t, wire, []any{
		kimiLifecycle(t, taskStarted, "bash-after-rescan", nil, true, "agent"),
		kimiLifecycle(t, taskTerminated, "bash-after-rescan", nil, true, "agent"),
	})
	kimiRefresh(t, follower)
	if got := follower.TakeTaskTerminations(); !slices.Equal(got, []string{"bash-after-rescan"}) {
		t.Fatalf("terminations %v", got)
	}
	if len(follower.TakeTaskTerminations()) != 0 {
		t.Fatal("drained")
	}
}
