// Port of the tests in mj-import/src/handoff/antigravity.rs.

package mjimport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func antigravityTool(t *testing.T, id, status string) core.CanonicalTranscriptBody {
	t.Helper()
	call, err := json.Marshal(jsonvalue.Object{
		{Key: "toolCallId", Value: id},
		{Key: "title", Value: "Run"},
		{Key: "kind", Value: "execute"},
		{Key: "status", Value: status},
	})
	if err != nil {
		t.Fatal(err)
	}
	return core.CanonicalTranscriptBodyTool{Call: call}
}

func antigravityReply(text string) jsonvalue.Object {
	return jsonvalue.Object{
		{Key: "type", Value: "PLANNER_RESPONSE"},
		{Key: "status", Value: "DONE"},
		{Key: "content", Value: text},
		{Key: "thinking", Value: "x"},
	}
}

func antigravityCheckpoint(summary string) jsonvalue.Object {
	return jsonvalue.Object{
		{Key: "type", Value: "CHECKPOINT"},
		{Key: "status", Value: "DONE"},
		{Key: "content", Value: summary},
	}
}

func antigravityJSONL(t *testing.T, lines ...jsonvalue.Object) string {
	t.Helper()
	encoded := make([]string, 0, len(lines))
	for _, line := range lines {
		data, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		encoded = append(encoded, string(data))
	}
	return strings.Join(encoded, "\n")
}

func antigravityPriorFor(t *testing.T, canonical *core.CanonicalSessionSnapshot, lines ...jsonvalue.Object) *PriorCompaction {
	t.Helper()
	prior, err := antigravityPriorCompactionFromReader(context.Background(), strings.NewReader(antigravityJSONL(t, lines...)), canonical)
	if err != nil {
		t.Fatal(err)
	}
	return prior
}

func antigravityOrdinal(value uint64) *uint64 { return &value }

func TestCheckpointAnchorsToTheUniqueReplyAndRetainsUnsummarizedHistory(t *testing.T) {
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{
		claudeUser("work"),
		claudeAgent("first answer"),
		antigravityTool(t, "done", "completed"),
		antigravityTool(t, "running", "in_progress"),
		claudeAgent("late answer"),
		core.CanonicalTranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[]}`)},
		core.CanonicalTranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[]}`)},
		claudeAgent("anchor answer"),
		claudeUser("more"),
		claudeAgent("after"),
	})
	canonical.Transcript[1].LatestContentEventOrdinal = antigravityOrdinal(2)
	canonical.Transcript[4].LatestContentEventOrdinal = antigravityOrdinal(20)
	canonical.Transcript[7].LatestContentEventOrdinal = antigravityOrdinal(8)
	canonical.Transcript[9].LatestContentEventOrdinal = antigravityOrdinal(10)
	prior := antigravityPriorFor(t, canonical,
		antigravityReply("first answer"),
		antigravityReply("late answer"),
		antigravityReply("anchor answer"),
		antigravityCheckpoint("older summary"),
		antigravityReply("after"),
		antigravityCheckpoint("  newest valid summary  "),
		jsonvalue.Object{
			{Key: "type", Value: "CHECKPOINT"},
			{Key: "status", Value: "DONE"},
			{Key: "content", Value: "cut off"},
			{Key: "truncated_fields", Value: []any{"content"}},
		},
		jsonvalue.Object{{Key: "type", Value: "CHECKPOINT"}, {Key: "status", Value: "RUNNING"}, {Key: "content", Value: "unfinished"}},
		jsonvalue.Object{{Key: "type", Value: "CHECKPOINT"}, {Key: "status", Value: "DONE"}, {Key: "content", Value: "  "}},
	)
	want := &PriorCompaction{
		ThroughPosition:   9,
		Summary:           "newest valid summary",
		RetainedPositions: []uint64{4, 5, 7},
	}
	if !reflect.DeepEqual(prior, want) {
		t.Fatalf("prior = %+v, want %+v", prior, want)
	}
}

func TestAmbiguousOrRecurringRepliesAreNotAnchors(t *testing.T) {
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{
		claudeUser("work"),
		claudeAgent("once"),
		claudeAgent("twice"),
		claudeAgent("twice"),
	})
	// The reply occurs twice before the checkpoint.
	if prior := antigravityPriorFor(t, canonical, antigravityReply("twice"), antigravityReply("twice"), antigravityCheckpoint("summary")); prior != nil {
		t.Fatalf("a reply repeated before the checkpoint anchored it: %+v", prior)
	}
	// The reply is not unique in canonical history.
	if prior := antigravityPriorFor(t, canonical, antigravityReply("twice"), antigravityCheckpoint("summary")); prior != nil {
		t.Fatalf("a reply repeated in canonical history anchored it: %+v", prior)
	}
	// The reply recurs after the checkpoint.
	if prior := antigravityPriorFor(t, canonical, antigravityReply("once"), antigravityCheckpoint("summary"), antigravityReply("once")); prior != nil {
		t.Fatalf("a reply recurring after the checkpoint anchored it: %+v", prior)
	}
	if prior := antigravityPriorFor(t, canonical, antigravityReply("once"), antigravityCheckpoint("summary")); prior == nil {
		t.Fatal("a unique reply did not anchor the checkpoint")
	}
}

func TestClearAndGenericHandoffBoundTheAnchorSearch(t *testing.T) {
	cleared := claudeSnapshot([]core.CanonicalTranscriptBody{
		claudeUser("work"),
		claudeAgent("repeated"),
		claudeAgent("before clear"),
		core.CanonicalTranscriptBodySystem{Text: "context cleared"},
		claudeUser("again"),
		claudeAgent("repeated"),
	})
	cleared.Transcript[3].StableID = "context-cleared:4"
	// Only the post-clear copy counts, so the reply is unique.
	prior := antigravityPriorFor(t, cleared, antigravityReply("repeated"), antigravityCheckpoint("summary"))
	if prior == nil {
		t.Fatal("the post-clear reply did not anchor the checkpoint")
	}
	if prior.ThroughPosition != 5 {
		t.Fatalf("through = %d", prior.ThroughPosition)
	}
	if prior := antigravityPriorFor(t, cleared, antigravityReply("before clear"), antigravityCheckpoint("summary")); prior != nil {
		t.Fatalf("a reply before the clear anchored the checkpoint: %+v", prior)
	}

	beforeHandoff := claudeSnapshot([]core.CanonicalTranscriptBody{claudeUser("old"), claudeAgent("old answer")})
	beforeHandoff.EventFrontier = 2
	state, err := transcript.HandoffStateCapture(beforeHandoff, "generic earlier state")
	if err != nil {
		t.Fatal(err)
	}
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{claudeUser("old"), claudeAgent("old answer"), claudeUser("new")})
	lines := []jsonvalue.Object{antigravityReply("old answer"), antigravityCheckpoint("summary")}
	if prior := antigravityPriorFor(t, canonical, lines...); prior == nil {
		t.Fatal("the reply did not anchor the checkpoint without a handoff")
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if canonical.Session.Configuration.Values == nil {
		canonical.Session.Configuration.Values = map[string]any{}
	}
	canonical.Session.Configuration.Values[transcript.HandoffStateKey] = value
	if prior := antigravityPriorFor(t, canonical, lines...); prior != nil {
		t.Fatalf("a reply the generic handoff covers anchored the checkpoint: %+v", prior)
	}
}

func TestVerifiedArchiveSuppliesTheCheckpointToTheCompactionPrompt(t *testing.T) {
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{
		claudeUser("work"),
		claudeAgent("old agent text"),
		antigravityTool(t, "running", "in_progress"),
		claudeAgent("anchor answer"),
		claudeUser("more"),
	})
	canonical.Transcript[1].LatestContentEventOrdinal = antigravityOrdinal(2)
	canonical.Transcript[3].LatestContentEventOrdinal = antigravityOrdinal(4)
	full := antigravityJSONL(t,
		antigravityReply("old agent text"),
		antigravityReply("anchor answer"),
		antigravityCheckpoint("native prior state"),
	)
	truncated := antigravityJSONL(t,
		antigravityReply("old agent text"),
		antigravityReply("anchor answer"),
		jsonvalue.Object{
			{Key: "type", Value: "CHECKPOINT"},
			{Key: "status", Value: "DONE"},
			{Key: "content", Value: "cut"},
			{Key: "truncated_fields", Value: []any{"content"}},
		},
	)
	nativePath := func(name string) string {
		return fmt.Sprintf("antigravity-cli/brain/native-1/.system_generated/logs/%s.jsonl", name)
	}
	input := checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              "session-1",
			Title:           "Work",
			HarnessKind:     core.HarnessKindAntigravity,
			ProfileID:       "antigravity",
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
		NativeArtifacts: []core.NativeArtifact{
			{
				RelativePath: nativePath("transcript_full"),
				Data:         core.NativeArtifactDataBytes(full),
				Mode:         0o600,
			},
			{
				RelativePath: nativePath("transcript"),
				Data:         core.NativeArtifactDataBytes(truncated),
				Mode:         0o600,
			},
		},
	}
	path := filepath.Join(t.TempDir(), "checkpoint.zip")
	if _, err := checkpoint.WriteArchiveAtomic(path, &input); err != nil {
		t.Fatal(err)
	}
	verified, err := checkpoint.VerifyArchiveStreaming(path)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := antigravityPriorCompactionFromArchive(context.Background(), path, &verified.Manifest, &verified.CanonicalSession)
	if err != nil {
		t.Fatal(err)
	}
	want := &PriorCompaction{
		ThroughPosition:   3,
		Summary:           "native prior state",
		RetainedPositions: []uint64{3},
	}
	if !reflect.DeepEqual(prior, want) {
		t.Fatalf("prior = %+v, want %+v", prior, want)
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
	for _, kept := range []string{"native prior state", "running"} {
		if !strings.Contains(prompt, kept) {
			t.Fatalf("prompt lacks %q: %s", kept, prompt)
		}
	}
	if strings.Contains(prompt, "old agent text") {
		t.Fatalf("prompt has the summarized agent text: %s", prompt)
	}
}

func TestHomeSearchReadsOnlyTheRegularFullTranscript(t *testing.T) {
	home := t.TempDir()
	canonical := claudeSnapshot([]core.CanonicalTranscriptBody{claudeUser("work"), claudeAgent("answer")})
	readPrior := func() *PriorCompaction {
		t.Helper()
		prior, err := antigravityPriorCompactionFromHome(context.Background(), home, "native-1", canonical)
		if err != nil {
			t.Fatal(err)
		}
		return prior
	}
	logs := filepath.Join(home, "antigravity-cli", "brain", "native-1", ".system_generated", "logs")
	file := filepath.Join(logs, antigravityTranscriptFile)
	body := []byte(antigravityJSONL(t, antigravityReply("answer"), antigravityCheckpoint("home summary")))
	mustNotRead := func(what string) {
		t.Helper()
		if prior := readPrior(); prior != nil {
			t.Fatalf("%s: prior = %+v", what, prior)
		}
	}

	mustNotRead("no session directory")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	mustNotRead("no transcript")
	// The truncating transcript is never read.
	if err := os.WriteFile(filepath.Join(logs, "transcript.jsonl"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	mustNotRead("only the truncating transcript")
	if err := os.WriteFile(file, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if prior := readPrior(); prior == nil || prior.Summary != "home summary" {
		t.Fatalf("prior = %+v", prior)
	}
	escaped, err := antigravityPriorCompactionFromHome(context.Background(), home, "../native-1", canonical)
	if err != nil {
		t.Fatal(err)
	}
	if escaped != nil {
		t.Fatalf("a session id leaving the brain directory was read: %+v", escaped)
	}

	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		// A linked file.
		target := filepath.Join(outside, "elsewhere.jsonl")
		if err := os.WriteFile(target, body, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, file); err != nil {
			t.Fatal(err)
		}
		mustNotRead("a linked transcript")
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, body, 0o644); err != nil {
			t.Fatal(err)
		}

		// Each linked directory level.
		relink := func(directory string) {
			t.Helper()
			moved := filepath.Join(outside, filepath.Base(directory))
			if err := os.Rename(directory, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, directory); err != nil {
				t.Fatal(err)
			}
			mustNotRead("a linked " + filepath.Base(directory))
			if err := os.Remove(directory); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(moved, directory); err != nil {
				t.Fatal(err)
			}
		}
		session := filepath.Join(home, "antigravity-cli", "brain", "native-1")
		relink(session)
		relink(filepath.Join(session, ".system_generated"))
		if prior := readPrior(); prior == nil {
			t.Fatal("the restored transcript was not read")
		}
	}
}

func TestParserObservesCancellationBeforeAndDuringALargeLine(t *testing.T) {
	line, err := json.Marshal(antigravityReply(strings.Repeat("x", 70*1024)))
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("%s\n", line)
	canonical := claudeSnapshot(nil)
	for _, preCancelled := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		if preCancelled {
			cancel()
		}
		reader := &cancelMidRead{inner: bytes.NewReader([]byte(body)), cancel: cancel}
		_, err := antigravityPriorCompactionFromReader(ctx, reader, canonical)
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
