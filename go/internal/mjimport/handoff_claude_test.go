// Port of the tests in mj-import/src/handoff/claude.rs.

package mjimport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

type claudeRecordingBackend struct {
	CompactionBackendDefaults
	mu      sync.Mutex
	prompts []string
}

func (b *claudeRecordingBackend) Compact(_ context.Context, prompt string) (string, error) {
	b.mu.Lock()
	b.prompts = append(b.prompts, prompt)
	b.mu.Unlock()
	return "<state_snapshot>merged</state_snapshot>", nil
}

func claudeSnapshot(bodies []core.CanonicalTranscriptBody) *core.CanonicalSessionSnapshot {
	activity := int64(900_000)
	items := make([]core.CanonicalTranscriptItem, 0, len(bodies))
	for index, body := range bodies {
		stableID := fmt.Sprintf("entry-%d", index)
		if message, ok := body.(core.CanonicalTranscriptBodyMessage); ok {
			stableID = core.MessageItemID(message.Event.Key)
		}
		items = append(items, core.CanonicalTranscriptItem{
			StableID:        stableID,
			Position:        uint64(index) + 1,
			CreatedAtMs:     900_000,
			LastChangedAtMs: 900_000,
			Body:            body,
		})
	}
	return &core.CanonicalSessionSnapshot{
		EventFrontier:       uint64(len(bodies)) + 10,
		EventFrontierDigest: strings.Repeat("a", 64),
		Session: core.CanonicalSessionState{
			Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
			LastActivityAtMs: &activity,
		},
		Transcript:    items,
		QueuedPrompts: []core.CanonicalQueuedPrompt{},
	}
}

func claudeUser(text string) core.CanonicalTranscriptBody {
	encoded, _ := json.Marshal(map[string]string{"type": "text", "text": text})
	return core.CanonicalTranscriptBodyUser{Content: []json.RawMessage{encoded}}
}

func claudeTool(id string, terminal bool) core.CanonicalTranscriptBody {
	call, _ := json.Marshal(map[string]string{"toolCallId": id, "title": "Run", "kind": "execute", "status": "completed"})
	body := core.CanonicalTranscriptBodyTool{Call: call}
	if terminal {
		body.TerminalRefs = []string{"terminal-1"}
	}
	return body
}

func claudeAgent(text string) core.CanonicalTranscriptBody {
	chunk, _ := json.Marshal(map[string]any{"content": map[string]string{"type": "text", "text": text}})
	return core.CanonicalTranscriptBodyAgent{Chunks: []json.RawMessage{chunk}}
}

func claudeMailboxMessage() core.CanonicalTranscriptBody {
	return core.CanonicalTranscriptBodyMessage{Event: &core.MailboxEvent{
		Key:         "mailbox-1",
		Source:      "parent_message",
		Wake:        true,
		CreatedAtMs: 900_000,
		Body:        core.MailboxEventBodyParentMessage{Text: "mailbox message"},
	}}
}

func claudeToolExchange(id string) []toolEvent {
	return []toolEvent{{id: id, isResult: false}, {id: id, isResult: true}}
}

func nativePriorForEvents(t *testing.T, canonical *core.CanonicalSessionSnapshot, preceding, following []toolEvent) *PriorCompaction {
	t.Helper()
	scanner := newClaudeCompactionScanner(context.Background())
	scanner.events = append(scanner.events, preceding...)
	scanner.compactions = append(scanner.compactions, nativeCompaction{
		summary:     "prior state",
		beforeEvent: len(scanner.events),
	})
	scanner.events = append(scanner.events, following...)
	prior, err := priorCompactionFromTranscript(scanner, canonical)
	if err != nil {
		t.Fatal(err)
	}
	return prior
}

func claudeLines(lines ...string) string { return strings.Join(lines, "\n") }

func TestNativeParserKeepsCompletePairsAndTextBlockSummary(t *testing.T) {
	body := claudeLines(
		`{"type":"user","timestamp":"2026-01-01T00:00:00Z","message":{"content":"work"}}`,
		`{"type":"system","subtype":"compact_boundary","timestamp":"2026-01-01T00:01:00Z"}`,
		`{"type":"user","isCompactSummary":true,"timestamp":"2026-01-01T00:01:01Z","message":{"content":"old state"}}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:02:00Z","message":{"content":[{"type":"tool_use","id":"tool-a"}]}}`,
		`{"type":"user","timestamp":"2026-01-01T00:02:01Z","message":{"content":[{"type":"tool_result","tool_use_id":"tool-a"}]}}`,
		`{"type":"system","subtype":"compact_boundary","timestamp":"2026-01-01T00:03:00Z"}`,
		`{"type":"user","isCompactSummary":true,"timestamp":"2026-01-01T00:03:01Z","message":{"content":[{"type":"text","text":"new state"}]}}`,
		`{"type":"system","subtype":"compact_boundary","timestamp":"2026-01-01T00:04:00Z"}`,
		`{"type":"user","timestamp":"2026-01-01T00:04:01Z","message":{"content":"more work"}}`,
	)
	parsed := newClaudeCompactionScanner(context.Background())
	if _, err := parsed.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := parsed.finish(); err != nil {
		t.Fatal(err)
	}
	if len(parsed.compactions) != 2 {
		t.Fatalf("compactions = %+v", parsed.compactions)
	}
	if parsed.compactions[1].summary != "new state" {
		t.Fatalf("summary = %q", parsed.compactions[1].summary)
	}
	if parsed.compactions[1].beforeEvent != 2 {
		t.Fatalf("before event = %d", parsed.compactions[1].beforeEvent)
	}
}

// cancelMidRead hands out at most 4 KiB per read and cancels once 8 KiB
// have been read.
type cancelMidRead struct {
	inner  *bytes.Reader
	cancel context.CancelFunc
}

func (r *cancelMidRead) position() int64 { return r.inner.Size() - int64(r.inner.Len()) }

func (r *cancelMidRead) Read(buffer []byte) (int, error) {
	count, err := r.inner.Read(buffer[:min(len(buffer), 4096)])
	if r.position() >= 8*1024 {
		r.cancel()
	}
	return count, err
}

func TestNativeParserObservesCancellationBeforeAndDuringALargeLine(t *testing.T) {
	first, err := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
		map[string]string{"type": "tool_result", "tool_use_id": "tool-a", "content": strings.Repeat("x", 70*1024)},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("%s\n", first)
	canonical := claudeSnapshot(nil)
	for _, preCancelled := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		if preCancelled {
			cancel()
		}
		reader := &cancelMidRead{inner: bytes.NewReader([]byte(body)), cancel: cancel}
		_, err := priorCompactionFromReader(ctx, reader, canonical)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("pre-cancelled %t: error = %v", preCancelled, err)
		}
		want := int64(8 * 1024)
		if preCancelled {
			want = 0
		}
		if position := reader.position(); position != want {
			t.Fatalf("pre-cancelled %t: position = %d, want %d", preCancelled, position, want)
		}
	}
}

// The native and relay clocks need not agree; tool identity establishes the
// cut.
func TestNativeToolBarrierReplaysTheSpanningToolAndAgentSuffix(t *testing.T) {
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{
		claudeUser("implement it"),
		claudeAgent("working"),
		claudeTool("tool-a", false),
		claudeAgent("continued"),
	})
	ordinal := uint64(2)
	canonical.Transcript[1].LatestContentEventOrdinal = &ordinal
	prior := nativePriorForEvents(t, canonical, claudeToolExchange("tool-a"), nil)
	if prior == nil {
		t.Fatal("no prior compaction")
	}
	if prior.ThroughPosition != 2 {
		t.Fatalf("through = %d", prior.ThroughPosition)
	}
	if len(prior.RetainedPositions) != 0 {
		t.Fatalf("retained = %v", prior.RetainedPositions)
	}
}

func TestNativeBarrierRetainsUnfinishedToolsLateAgentsAndOnlyTheLatestPlan(t *testing.T) {
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{
		claudeUser("work"),
		claudeTool("tool-a", true),
		claudeMailboxMessage(),
		core.CanonicalTranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[]}`)},
		claudeTool("unfinished", false),
		core.CanonicalTranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[]}`)},
		claudeAgent("late update"),
		claudeTool("tool-b", false),
	})
	ordinal := uint64(10)
	canonical.Transcript[6].LatestContentEventOrdinal = &ordinal
	records := claudeToolExchange("tool-a")
	records = append(records, toolEvent{id: "unfinished", isResult: false})
	records = append(records, claudeToolExchange("tool-b")...)
	prior := nativePriorForEvents(t, canonical, records, nil)
	if prior == nil || prior.ThroughPosition != 7 || !slices.Equal(prior.RetainedPositions, []uint64{5, 6, 7}) {
		t.Fatalf("prior = %+v", prior)
	}
}

func TestRepeatedToolIDAfterBoundaryIsNotASafeAnchor(t *testing.T) {
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{claudeUser("work"), claudeTool("tool-a", false)})
	following := []toolEvent{{id: "tool-a", isResult: false}}
	if prior := nativePriorForEvents(t, canonical, claudeToolExchange("tool-a"), following); prior != nil {
		t.Fatalf("prior = %+v", prior)
	}
}

func TestCurrentContextBoundaryLimitsNativeAnchorSearch(t *testing.T) {
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{
		claudeUser("duplicate"),
		core.CanonicalTranscriptBodySystem{Text: "context cleared"},
		claudeUser("duplicate"),
		claudeTool("tool-a", false),
	})
	canonical.Transcript[1].StableID = "context-cleared:2"
	prior := nativePriorForEvents(t, canonical, claudeToolExchange("tool-a"), nil)
	if prior == nil || prior.ThroughPosition != 3 {
		t.Fatalf("prior = %+v", prior)
	}
}

func TestValidatedHiddenHandoffBoundsNativeLineage(t *testing.T) {
	beforeHandoff := claudeSnapshot([]core.CanonicalTranscriptBody{claudeUser("old harness request")})
	beforeHandoff.EventFrontier = 1
	state, err := transcript.HandoffStateCapture(beforeHandoff, "generic earlier state")
	if err != nil {
		t.Fatal(err)
	}
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{
		claudeUser("old harness request"),
		claudeUser("new request"),
		claudeTool("tool-a", false),
	})
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	canonical.Session.Configuration.Values = map[string]any{transcript.HandoffStateKey: value}
	prior := nativePriorForEvents(t, canonical, claudeToolExchange("tool-a"), nil)
	if prior == nil || prior.ThroughPosition != 2 {
		t.Fatalf("prior = %+v", prior)
	}
}

func TestClaudeHomeSearchUsesOnlyRegularPrimaryProjectTranscripts(t *testing.T) {
	home := t.TempDir()
	projects := filepath.Join(home, "projects")
	slug := filepath.Join(projects, "-work")
	subagents := filepath.Join(projects, "subagents")
	for _, directory := range []string{slug, subagents} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	transcriptText := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-a"}]}}` +
		"\n" +
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-a"}]}}` +
		"\n" +
		`{"type":"system","subtype":"compaction"}` +
		"\n" +
		`{"type":"user","message":{"isCompactSummary":true,"content":"prior state"}}`
	if err := os.WriteFile(filepath.Join(subagents, "native-1.jsonl"), []byte(transcriptText), 0o644); err != nil {
		t.Fatal(err)
	}
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{claudeUser("work"), claudeTool("tool-a", false)})
	readPrior := func() *PriorCompaction {
		t.Helper()
		prior, err := priorCompactionFromHome(context.Background(), home, "native-1", canonical)
		if err != nil {
			t.Fatal(err)
		}
		return prior
	}

	if prior := readPrior(); prior != nil {
		t.Fatalf("a subagent transcript was read: %+v", prior)
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(slug, "native-1.jsonl")
		if err := os.Symlink(filepath.Join(subagents, "native-1.jsonl"), link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(subagents, filepath.Join(projects, "-linked")); err != nil {
			t.Fatal(err)
		}
		if prior := readPrior(); prior != nil {
			t.Fatalf("a symlinked transcript was read: %+v", prior)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(slug, "native-1.jsonl"), []byte(transcriptText), 0o644); err != nil {
		t.Fatal(err)
	}
	prior := readPrior()
	if prior == nil {
		t.Fatal("no prior compaction")
	}
	if prior.ThroughPosition != 1 {
		t.Fatalf("through = %d", prior.ThroughPosition)
	}
	if prior.Summary != "prior state" {
		t.Fatalf("summary = %q", prior.Summary)
	}
}

func TestVerifiedClaudeCheckpointSuppliesSeedAndRetainedPlanToCompactionPrompt(t *testing.T) {
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{
		claudeUser("work"),
		claudeMailboxMessage(),
		core.CanonicalTranscriptBodySystem{Text: "startup notice"},
		core.CanonicalTranscriptBodyThought{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"private thought"}}`)}},
		claudeAgent("old agent text"),
		claudeTool("tool-a", false),
		core.CanonicalTranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[{"content":"keep plan","priority":"high","status":"in_progress"}]}`)},
		claudeTool("tool-b", false),
		claudeAgent("new agent text"),
	})
	five, nine := uint64(5), uint64(9)
	canonical.Transcript[4].LatestContentEventOrdinal = &five
	canonical.Transcript[8].LatestContentEventOrdinal = &nine
	native := claudeLines(
		`{"type":"user","message":{"content":"work"}}`,
		`{"type":"assistant","message":{"content":[`+
			`{"type":"thinking","thinking":"`+strings.Repeat("x", 70*1024)+`"},`+
			`{"type":"tool_use","id":"tool-a","input":{"command":"printf test"}}`+
			`]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-a"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-b"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-b"}]}}`,
		`{"type":"user","message":{"content":"<task-notification>background task done</task-notification>"}}`,
		`{"type":"user","message":{"content":"mailbox message"}}`,
		`{"type":"system","subtype":"compact_boundary","timestamp":"2026-01-01T00:00:00.095Z"}`,
		`{"type":"attachment","attachment":{"type":"queued_command"}}`,
		`{"type":"user","isMeta":true,"message":{"content":"injected context"}}`,
		`{"type":"user","isCompactSummary":true,"timestamp":"2026-01-01T00:00:00Z","message":{"content":"native prior state"}}`,
	)
	input := checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              "session-1",
			Title:           "Work",
			HarnessKind:     core.HarnessKindClaude,
			ProfileID:       "claude",
			NativeSessionID: "native-1",
			CreatedAt:       "2026-01-01T00:00:00Z",
			CheckpointedAt:  "2026-01-01T00:01:00Z",
			HelVersion:      "test",
			RelayVersion:    "test",
			AdapterVersion:  "test",
		},
		Target: core.TargetManifest{
			TemplateID: "test",
			TargetKind: "bare",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                "bundle",
			PrimaryRepository: "repo",
		},
		CanonicalSession: *canonical,
		NativeArtifacts: []core.NativeArtifact{{
			RelativePath: "projects/-work/native-1.jsonl",
			Data:         core.NativeArtifactDataBytes(native),
			Mode:         0o600,
		}},
	}
	path := filepath.Join(t.TempDir(), "checkpoint.zip")
	if _, err := checkpoint.WriteArchiveAtomic(path, &input); err != nil {
		t.Fatal(err)
	}
	verified, err := checkpoint.VerifyArchiveStreaming(path)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := priorCompactionFromArchive(context.Background(), path, &verified.Manifest, &verified.CanonicalSession)
	if err != nil {
		t.Fatal(err)
	}
	if prior == nil || prior.ThroughPosition != 7 || !slices.Equal(prior.RetainedPositions, []uint64{7}) {
		t.Fatalf("prior = %+v", prior)
	}
	backend := &claudeRecordingBackend{}
	if _, err := CompactSnapshotSince(context.Background(), &verified.CanonicalSession, CompactionBudgetUniform(64*1024), backend, prior); err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.prompts) != 1 {
		t.Fatalf("prompts = %d", len(backend.prompts))
	}
	prompt := backend.prompts[0]
	for _, kept := range []string{"native prior state", "keep plan", "tool-b"} {
		if !strings.Contains(prompt, kept) {
			t.Fatalf("prompt lacks %q: %s", kept, prompt)
		}
	}
	for _, dropped := range []string{"old agent text", "private thought"} {
		if strings.Contains(prompt, dropped) {
			t.Fatalf("prompt has %q: %s", dropped, prompt)
		}
	}
}
