// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/dsh/native.rs.

package nativeparser

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func dshFixture(t *testing.T, id string) (tmp, dir string, header cdaObject) {
	t.Helper()
	tmp = t.TempDir()
	dir = filepath.Join(tmp, "sessions/--work--", dshEncodeSegment(id))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	header = cdaObject{
		"type": "session", "version": 2, "id": id, "cwd": "/work",
		"createdAt": int64(1_700_000_000_000), "isSeeded": false, "delegationDepth": 0,
	}
	return tmp, dir, header
}

func dshWriteRows(t *testing.T, path string, rows ...cdaObject) {
	t.Helper()
	var text strings.Builder
	for _, row := range rows {
		text.WriteString(cdaJSON(t, row))
		text.WriteString("\n")
	}
	cdaWriteFile(t, path, text.String())
}

func dshEvent(kind string, seq int, data cdaObject) cdaObject {
	return cdaObject{"type": kind, "seq": seq, "time": int64(1_700_000_000_001) + int64(seq), "data": data}
}

func dshUser(seq int, text string) cdaObject {
	return dshEvent("user/message", seq, cdaObject{
		"role": "user", "id": fmt.Sprintf("u%d", seq), "source": cdaObject{"kind": "user"},
		"content": []any{cdaObject{"type": "text", "text": text}},
	})
}

func dshCall(t *testing.T, seq int, id, name string, args any) cdaObject {
	return dshEvent("tool/call", seq, cdaObject{
		"turn": 1, "step": 1, "callId": id, "name": name, "arguments": cdaJSON(t, args),
	})
}

func dshResult(seq int, id, text string, isError bool) cdaObject {
	return dshEvent("tool/result", seq, cdaObject{"turn": 1, "step": 1, "message": cdaObject{
		"id": fmt.Sprintf("r%d", seq), "role": "user", "source": cdaObject{"kind": "tool", "callId": id},
		"content": []any{cdaObject{
			"type": "tool-result", "toolCallId": id, "isError": isError,
			"content": []any{cdaObject{"type": "text", "text": text}},
		}},
	}})
}

func dshParsed(t *testing.T, dir string) *Session {
	t.Helper()
	session, err := DshDefault().Parse(dir)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

// dshFrames is one zstd frame per row, concatenated: what DeepSeek appends.
func dshFrames(t *testing.T, rows []cdaObject) []byte {
	t.Helper()
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	var frames []byte
	for _, row := range rows {
		frames = append(frames, encoder.EncodeAll([]byte(cdaJSON(t, row)+"\n"), nil)...)
	}
	return frames
}

func TestReadsNativeMessagesMetadataToolsAndAppliedEditsOnce(t *testing.T) {
	_, dir, header := dshFixture(t, "native")
	header["origin"] = "subagent"
	header["parentSession"] = "parent"
	callArgs := cdaObject{"file_path": "/work/a.rs", "content": "let fixed = true;"}
	rows := []cdaObject{
		header,
		dshUser(0, "Fix the parser"),
		dshEvent("assistant/chunk", 1, cdaObject{"chunk": cdaObject{"type": "text-delta", "text": "duplicate"}}),
		dshEvent("assistant/message", 2, cdaObject{"message": cdaObject{"role": "assistant", "content": []any{
			cdaObject{"type": "text", "text": "I will fix it."},
			cdaObject{"type": "tool-call", "id": "c1", "name": "write", "arguments": cdaJSON(t, callArgs)},
		}}, "stream": []any{cdaObject{"type": "text-chunks", "texts": []any{"duplicate"}}}}),
		dshCall(t, 3, "c1", "write", callArgs),
		dshResult(4, "c1", "Created file", false),
		dshCall(t, 5, "c2", "edit", cdaObject{"file_path": "/work/failed.rs", "new_string": "oops"}),
		dshResult(6, "c2", "permission denied", true),
		dshEvent("session/title", 7, cdaObject{"title": "First title"}),
		dshEvent("session/title", 8, cdaObject{"title": "Final title"}),
		dshEvent("turn/end", 9, cdaObject{"turn": 1, "reason": cdaObject{"kind": "completed"}}),
	}
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"), rows...)
	session := dshParsed(t, dir)
	if session.ID != ShortID(dir) {
		t.Fatalf("id = %q", session.ID)
	}
	if session.Path != dir {
		t.Fatalf("path = %q", session.Path)
	}
	if session.Tool != "dsh" {
		t.Fatalf("tool = %q", session.Tool)
	}
	if session.Project != "/work" {
		t.Fatalf("project = %q", session.Project)
	}
	if session.Title != "Final title" {
		t.Fatalf("title = %q", session.Title)
	}
	if !session.Subagent {
		t.Fatal("origin subagent")
	}
	if session.Started == nil || session.Started.UnixMilli() != 1_700_000_000_000 {
		t.Fatalf("started = %v", session.Started)
	}
	if session.Ended == nil || session.Ended.UnixMilli() != 1_700_000_000_010 {
		t.Fatalf("ended = %v", session.Ended)
	}
	if len(session.Messages) != 6 {
		t.Fatalf("messages = %d", len(session.Messages))
	}
	if session.Messages[1].Text != "I will fix it." {
		t.Fatalf("message 1 = %q", session.Messages[1].Text)
	}
	FoldToolParts(session)
	if len(session.Messages) != 4 {
		t.Fatalf("messages after folding = %d", len(session.Messages))
	}
	event, ok := session.Messages[2].Tool.(*ToolEventSummary)
	if !ok {
		t.Fatal("unpaired tool")
	}
	if event.Summary.Name != "write" {
		t.Fatalf("tool = %q", event.Summary.Name)
	}
	if event.Summary.Output == nil || *event.Summary.Output != "Created file" {
		t.Fatalf("output = %v", event.Summary.Output)
	}
}

func TestLatestGenerationIsOneStableDirectoryKeyAndChangesToken(t *testing.T) {
	tmp, dir, header := dshFixture(t, "migration")
	header["version"] = 0
	delete(header, "isSeeded")
	dshWriteRows(t, filepath.Join(dir, "session.jsonl"), cdaClone(header), dshUser(0, "old snapshot"))
	first := dshSources(filepath.Join(tmp, "sessions"))
	before := dshParsed(t, dir)
	if len(first.Keys) != 1 {
		t.Fatalf("keys = %v", first.Keys)
	}
	if first.HadError {
		t.Fatal("had error")
	}
	if !slices.Equal(first.Files, []string{filepath.Join(dir, "session.jsonl")}) {
		t.Fatalf("files = %v", first.Files)
	}
	header["version"] = 1
	dshWriteRows(t, filepath.Join(dir, "session.v1.jsonl"), cdaClone(header), dshUser(0, "current snapshot"))
	second := dshSources(filepath.Join(tmp, "sessions"))
	if first.Keys[0].Key != second.Keys[0].Key {
		t.Fatalf("keys differ: %q, %q", first.Keys[0].Key, second.Keys[0].Key)
	}
	if first.Keys[0].Token == second.Keys[0].Token {
		t.Fatal("the token must change with the generation")
	}
	session := dshParsed(t, dir)
	if session.ID != before.ID {
		t.Fatalf("id = %q, was %q", session.ID, before.ID)
	}
	if session.Title != "current snapshot" {
		t.Fatalf("title = %q", session.Title)
	}
	if len(session.Messages) != 1 {
		t.Fatalf("messages = %d", len(session.Messages))
	}
	if !slices.Equal(second.Files, []string{filepath.Join(dir, "session.v1.jsonl")}) {
		t.Fatalf("files = %v", second.Files)
	}
	// The token lies outside chrono's timestamp range, so it is never read as
	// a date (DateTime::from_timestamp_millis is None).
	if second.Keys[0].Token <= 8_210_266_876_799_999 {
		t.Fatalf("token %d is a valid timestamp", second.Keys[0].Token)
	}
}

func TestGenerationAndSizeChangesAreDetectedEvenWithIdenticalMtimes(t *testing.T) {
	tmp, dir, header := dshFixture(t, "mtime")
	header["version"] = 1
	old := filepath.Join(dir, "session.v1.jsonl")
	dshWriteRows(t, old, cdaClone(header), dshUser(0, "same bytes"))
	oldInfo, err := os.Stat(old)
	if err != nil {
		t.Fatal(err)
	}
	modified := oldInfo.ModTime()
	first := dshSources(filepath.Join(tmp, "sessions"))
	header["version"] = 2
	fresh := filepath.Join(dir, "session.v2.jsonl")
	dshWriteRows(t, fresh, header, dshUser(0, "same bytes"))
	cdaSetMtime(t, fresh, modified)
	freshInfo, err := os.Stat(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if oldInfo.Size() != freshInfo.Size() {
		t.Fatalf("sizes differ: %d, %d", oldInfo.Size(), freshInfo.Size())
	}
	second := dshSources(filepath.Join(tmp, "sessions"))
	if first.Keys[0].Token == second.Keys[0].Token {
		t.Fatal("a new generation must change the token")
	}
	file, err := os.OpenFile(fresh, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	cdaSetMtime(t, fresh, modified)
	third := dshSources(filepath.Join(tmp, "sessions"))
	if second.Keys[0].Token == third.Keys[0].Token {
		t.Fatal("a size change must change the token")
	}
}

func TestModifiedAtUsesTheSelectedGenerationInsteadOfTheChangeToken(t *testing.T) {
	_, dir, header := dshFixture(t, "activity")
	header["version"] = 1
	older := filepath.Join(dir, "session.v1.jsonl")
	dshWriteRows(t, older, cdaClone(header))
	oldTime := time.Unix(1_700_000_002, 0)
	cdaSetMtime(t, older, oldTime)
	if got, ok := dshModifiedAt(dir); !ok || !got.Equal(oldTime) {
		t.Fatalf("modified at = %v, %v", got, ok)
	}
	header["version"] = 2
	latest := filepath.Join(dir, "session.v2.jsonl")
	dshWriteRows(t, latest, header)
	// Generation order, rather than the newest mtime, selects the log.
	latestTime := time.Unix(1_700_000_001, 0)
	cdaSetMtime(t, latest, latestTime)
	if got, ok := dshModifiedAt(dir); !ok || !got.Equal(latestTime) {
		t.Fatalf("modified at = %v, %v", got, ok)
	}
	cdaWriteFile(t, filepath.Join(dir, "session.v2.jsonl.zstd"), "ambiguous")
	if got, ok := dshModifiedAt(dir); ok {
		t.Fatalf("an ambiguous generation has no activity time: %v", got)
	}
	if got, ok := dshModifiedAt(filepath.Join(dir, "missing")); ok {
		t.Fatalf("a missing session has no activity time: %v", got)
	}
}

func TestFallbackTitlePrefersTheHumanPromptOverInjectedContext(t *testing.T) {
	_, dir, header := dshFixture(t, "title-context")
	injected := dshUser(0, "Synthetic environment snapshot")
	injected["data"].(cdaObject)["source"] = cdaObject{"kind": "plugin", "plugin": "environment"}
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"), header, injected, dshUser(1, "My actual task"))
	if got := dshParsed(t, dir).Title; got != "My actual task" {
		t.Fatalf("title = %q", got)
	}
}

func TestCanonicalGenerationNamesMatchTheNativePersistenceTests(t *testing.T) {
	for name, version := range map[string]uint64{
		"session.jsonl":          0,
		"session.v1.jsonl":       1,
		"session.v27.jsonl.zstd": 27,
		"session.v2.jsonl.zst":   2,
	} {
		if got, ok := dshGenerationVersion(name); !ok || got != version {
			t.Fatalf("%s: %d, %v", name, got, ok)
		}
	}
	for _, name := range []string{
		"session.v0.jsonl",
		"session.v01.jsonl",
		"session.V2.jsonl",
		"session.v.jsonl",
		"session.v1.backup.jsonl",
		"session.v2.jsonl.123.tmp",
		"session.v9007199254740992.jsonl",
		"v2.jsonl",
		"metadata.json",
		"session.lock",
	} {
		if got, ok := dshGenerationVersion(name); ok {
			t.Fatalf("%s: %d", name, got)
		}
	}
}

func TestNewestFutureCorruptAndAmbiguousGenerationsNeverFallBack(t *testing.T) {
	tmp, dir, header := dshFixture(t, "bad-newest")
	header["version"] = 1
	dshWriteRows(t, filepath.Join(dir, "session.v1.jsonl"), cdaClone(header), dshUser(0, "stale"))
	header["version"] = 3
	dshWriteRows(t, filepath.Join(dir, "session.v3.jsonl"), cdaClone(header), dshUser(0, "future"))
	if _, err := DshDefault().Parse(dir); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("err = %v", err)
	}
	if got := len(dshSources(filepath.Join(tmp, "sessions")).Keys); got != 1 {
		t.Fatalf("keys = %d", got)
	}
	if err := os.Remove(filepath.Join(dir, "session.v3.jsonl")); err != nil {
		t.Fatal(err)
	}
	cdaWriteFile(t, filepath.Join(dir, "session.v2.jsonl"), "corrupt\n")
	if _, err := DshDefault().Parse(dir); err == nil {
		t.Fatal("a corrupt newest generation parsed")
	}
	header["version"] = 1 // Filename/header disagreement also refuses.
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"), cdaClone(header))
	if _, err := DshDefault().Parse(dir); err == nil {
		t.Fatal("a header that disagrees with its file name parsed")
	}
	header["version"] = 2
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"), header, dshUser(0, "latest"))
	cdaWriteFile(t, filepath.Join(dir, "session.v2.jsonl.zstd"), "alternate")
	if _, err := DshDefault().Parse(dir); err == nil {
		t.Fatal("an ambiguous newest generation parsed")
	}
	store := dshSources(filepath.Join(tmp, "sessions"))
	if !store.HadError {
		t.Fatal("an ambiguous generation is a listing error")
	}
	if len(store.Keys) != 0 {
		t.Fatalf("keys = %v", store.Keys)
	}
}

func TestCompressedNativeHeaderAndAppendFramesAreAllRead(t *testing.T) {
	_, dir, header := dshFixture(t, "compressed")
	for _, suffix := range []string{"zstd", "zst"} {
		path := filepath.Join(dir, "session.v2.jsonl."+suffix)
		rows := []cdaObject{
			header,
			dshUser(0, "compressed prompt"),
			dshEvent("assistant/message", 1, cdaObject{"message": cdaObject{"content": []any{
				cdaObject{"type": "text", "text": "appended answer"},
			}}}),
		}
		frames := dshFrames(t, rows)
		if err := os.WriteFile(path, frames, 0o644); err != nil {
			t.Fatal(err)
		}
		session := dshParsed(t, dir)
		if len(session.Messages) != 2 {
			t.Fatalf("messages = %d", len(session.Messages))
		}
		if session.Messages[1].Text != "appended answer" {
			t.Fatalf("message 1 = %q", session.Messages[1].Text)
		}
		torn := append(slices.Clone(frames), 0x28, 0xb5)
		if err := os.WriteFile(path, torn, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := DshDefault().Parse(dir); err == nil {
			t.Fatal("a torn frame parsed")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNestedDispatchesExtractEditsAndPairResultsWithoutDuplicateCalls(t *testing.T) {
	_, dir, header := dshFixture(t, "nested")
	args := cdaObject{"file_path": "/work/a.rs", "new_string": "new value"}
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"),
		header,
		dshEvent("tool/code-dispatch-start", 0, cdaObject{"subCallId": "nested:0", "name": "edit", "arguments": args}),
		dshEvent("tool/code-dispatch", 1, cdaObject{
			"subCallId": "nested:0", "name": "edit", "arguments": args, "isError": false,
			"content": []any{cdaObject{"type": "text", "text": "updated"}},
		}),
		// Settlement-only historical nested dispatches are still useful.
		dshEvent("tool/code-dispatch", 2, cdaObject{
			"subCallId": "nested:1", "name": "write",
			"arguments": cdaObject{"file_path": "/work/b.rs", "content": "created"},
			"isError":   false, "content": []any{cdaObject{"type": "text", "text": "created"}},
		}),
	)
	session := dshParsed(t, dir)
	if len(session.Messages) != 4 {
		t.Fatalf("messages = %d", len(session.Messages))
	}
	FoldToolParts(session)
	if len(session.Messages) != 2 {
		t.Fatalf("messages after folding = %d", len(session.Messages))
	}
}

func TestValuesAreRedactedBeforeTitleAndOutputBounds(t *testing.T) {
	_, dir, header := dshFixture(t, "redaction")
	secret := "sk-" + strings.Repeat("A", 140)
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"),
		header,
		dshUser(0, "Token "+secret),
		dshCall(t, 1, "c", "write", cdaObject{
			"file_path": "/work/a", "content": secret,
			"nested": cdaObject{"list": []any{secret}},
		}),
		dshResult(2, "c", secret+" "+strings.Repeat("x", 12000), false),
		dshEvent("session/title", 3, cdaObject{"title": "Title " + secret}),
	)
	session := dshParsed(t, dir)
	serialized := cdaSessionJSON(t, session)
	if strings.Contains(serialized, secret) {
		t.Fatal("the secret survived")
	}
	if !strings.Contains(serialized, "[redacted:") {
		t.Fatal("no redaction marker")
	}
	part, ok := session.Messages[2].Tool.(*ToolEventPart)
	if !ok {
		t.Fatal("missing result")
	}
	result, ok := part.Part.(ToolPartResult)
	if !ok {
		t.Fatal("missing result")
	}
	if len(result.Result.Text) > 8192 {
		t.Fatalf("result text is %d bytes", len(result.Result.Text))
	}
	if strings.Contains(session.Title, "sk-AAAA") {
		t.Fatalf("title = %q", session.Title)
	}
}

func TestForkLineageIsNotItselfSubagentMetadataAndEncodedIdsAreSupported(t *testing.T) {
	_, dir, header := dshFixture(t, "child/한😀~")
	header["parentSession"] = "fork-parent"
	header["isSeeded"] = true
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"), cdaClone(header), dshUser(0, "fork prompt"))
	if dshParsed(t, dir).Subagent {
		t.Fatal("fork lineage is not subagent metadata")
	}
	header["delegationDepth"] = 1
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"), cdaClone(header))
	if !dshParsed(t, dir).Subagent {
		t.Fatal("a delegated session is a subagent")
	}
	header["id"] = "wrong-directory"
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"), header)
	if _, err := DshDefault().Parse(dir); err == nil {
		t.Fatal("a header id that does not match its directory parsed")
	}
}

func TestListingIsMetadataOnlyAndAbsentOrUnreadableRootsAreDistinguished(t *testing.T) {
	tmp, dir, _ := dshFixture(t, "listing")
	// Discovery must not parse headers or read the session's large body.
	file, err := os.Create(filepath.Join(dir, "session.v2.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(int64(MaxSessionFileBytes) + 1); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	store := dshSources(filepath.Join(tmp, "sessions"))
	if len(store.Keys) != 1 {
		t.Fatalf("keys = %v", store.Keys)
	}
	if store.HadError {
		t.Fatal("had error")
	}
	if dshSources(filepath.Join(tmp, "missing")).HadError {
		t.Fatal("a missing root is not an error")
	}
	if !dshSources(filepath.Join(dir, "session.v2.jsonl")).HadError {
		t.Fatal("a file as the root is an error")
	}
}

func TestStreamKeepsAllPrompts(t *testing.T) {
	_, dir, header := dshFixture(t, "stream")
	rows := []cdaObject{header, dshUser(0, "first prompt")}
	for n := 1; n < 100; n++ {
		rows = append(rows, dshUser(n, fmt.Sprintf("middle %s %d", strings.Repeat("x", 50), n)))
	}
	rows = append(rows, dshUser(100, "last prompt"))
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"), rows...)

	session, err := DshDefault().Parse(dir)

	if err != nil {
		t.Fatal(err)
	}
	if session.Incomplete {
		t.Fatal("expected a complete conversation")
	}
	if !strings.HasPrefix(session.Title, "first prompt") {
		t.Fatalf("title = %q", session.Title)
	}
	if session.Messages[0].Text != "first prompt" {
		t.Fatalf("first message = %q", session.Messages[0].Text)
	}
	if session.Messages[len(session.Messages)-1].Text != "last prompt" {
		t.Fatalf("last message = %q", session.Messages[len(session.Messages)-1].Text)
	}
	if len(session.Messages) != 101 {
		t.Fatalf("messages = %d", len(session.Messages))
	}
}

func TestStreamKeepsMiddleEditProvenanceAndFailures(t *testing.T) {
	_, dir, header := dshFixture(t, "window-provenance")
	secret := "sk-" + strings.Repeat("A", 100)
	rows := []cdaObject{
		header,
		dshUser(0, "first prompt"),
		dshCall(t, 1, "head-failed", "write", cdaObject{"file_path": "/work/head-failed.rs", "content": "never applied"}),
	}
	for n := 2; n < 30; n++ {
		rows = append(rows, dshUser(n, fmt.Sprintf("padding %s %d", strings.Repeat("x", 100), n)))
	}
	rows = append(rows,
		dshCall(t, 30, "middle-ok", "write", cdaObject{"file_path": "/work/middle.rs", "content": secret}),
		dshResult(31, "middle-ok", "created", false),
		dshCall(t, 32, "middle-failed", "edit", cdaObject{"file_path": "/work/middle-failed.rs", "new_string": "refused"}),
		dshResult(33, "middle-failed", "denied", true),
		dshEvent("tool/code-dispatch-start", 34, cdaObject{
			"subCallId": "nested-ok", "name": "edit",
			"arguments": cdaObject{"file_path": "/work/nested.rs", "new_string": "nested fix"},
		}),
		dshEvent("tool/code-dispatch", 35, cdaObject{
			"subCallId": "nested-ok", "name": "edit",
			"arguments": cdaObject{"file_path": "/work/nested.rs", "new_string": "nested fix"},
			"isError":   false, "content": []any{cdaObject{"type": "text", "text": "updated"}},
		}),
		dshCall(t, 36, "pending", "write", cdaObject{"file_path": "/work/pending.rs", "content": "pending"}),
		dshResult(37, "head-failed", "failed outside the head", true),
	)
	for n := 38; n < 100; n++ {
		rows = append(rows, dshUser(n, fmt.Sprintf("padding %s %d", strings.Repeat("x", 100), n)))
	}
	rows = append(rows, dshUser(100, "last prompt"))
	for _, compressed := range []bool{false, true} {
		path := filepath.Join(dir, "session.v2.jsonl")
		if compressed {
			path = filepath.Join(dir, "session.v2.jsonl.zstd")
			if err := os.WriteFile(path, dshFrames(t, rows), 0o644); err != nil {
				t.Fatal(err)
			}
		} else {
			dshWriteRows(t, path, rows...)
		}

		session, err := DshDefault().Parse(dir)

		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(cdaSessionJSON(t, session), secret) {
			t.Fatal("the secret survived")
		}
		if session.Incomplete {
			t.Fatal("expected a complete conversation")
		}
		if !strings.HasPrefix(session.Title, "first prompt") {
			t.Fatalf("title = %q", session.Title)
		}
		if session.Messages[len(session.Messages)-1].Text != "last prompt" {
			t.Fatalf("last message = %q", session.Messages[len(session.Messages)-1].Text)
		}
		found := false
		for _, message := range session.Messages {
			if part, ok := message.Tool.(*ToolEventPart); ok {
				if call, ok := part.Part.(ToolPartCall); ok && call.Call.ID != nil && *call.Call.ID == "middle-ok" {
					found = true
				}
			}
		}
		if !found {
			t.Fatal("missing middle call")
		}
		if !slices.Equal(session.OperationalEditedPaths, []string{"/work/middle.rs", "/work/nested.rs", "/work/pending.rs"}) {
			t.Fatalf("edits: %v", session.OperationalEditedPaths)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSymlinkedProjectsSessionsAndGenerationsNeverEscapeTheStore(t *testing.T) {
	tmp, dir, header := dshFixture(t, "safe")
	outside := t.TempDir()
	log := filepath.Join(outside, "session.v2.jsonl")
	dshWriteRows(t, log, header)
	if _, err := core.InstallObstructingLink(log, filepath.Join(dir, "session.v2.jsonl")); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(tmp, "sessions")
	if !dshSources(root).HadError {
		t.Fatal("a symlinked generation is a listing error")
	}
	if len(dshSources(root).Keys) != 0 {
		t.Fatal("a symlinked generation is listed")
	}
	if _, err := DshDefault().Parse(dir); err == nil {
		t.Fatal("a symlinked generation parsed")
	}
	if err := os.Remove(filepath.Join(dir, "session.v2.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := core.InstallDirectoryLink(outside, filepath.Join(filepath.Dir(dir), "escaped-session")); err != nil {
		t.Fatal(err)
	}
	if err := core.InstallDirectoryLink(outside, filepath.Join(root, "escaped-project")); err != nil {
		t.Fatal(err)
	}
	if !dshSources(root).HadError {
		t.Fatal("symlinked directories are a listing error")
	}
	if len(dshSources(root).Keys) != 0 {
		t.Fatal("symlinked directories are listed")
	}
	if _, err := DshDefault().Parse(filepath.Join(filepath.Dir(dir), "escaped-session")); err == nil {
		t.Fatal("a symlinked session parsed")
	}
	rootLink := filepath.Join(tmp, "root-link")
	if err := core.InstallDirectoryLink(root, rootLink); err != nil {
		t.Fatal(err)
	}
	if !dshSources(rootLink).HadError {
		t.Fatal("a symlinked root is a listing error")
	}
}

func TestPermissionDeniedPartialListingIsReported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits do not apply on Windows")
	}
	tmp, dir, header := dshFixture(t, "readable")
	dshWriteRows(t, filepath.Join(dir, "session.v2.jsonl"), header)
	denied := filepath.Join(tmp, "sessions/denied")
	if err := os.Mkdir(denied, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(denied, 0o000); err != nil {
		t.Fatal(err)
	}
	_, readErr := os.ReadDir(denied)
	actuallyDenied := readErr != nil
	store := dshSources(filepath.Join(tmp, "sessions"))
	if err := os.Chmod(denied, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(store.Keys) != 1 {
		t.Fatalf("keys = %v", store.Keys)
	}
	// Root can list a mode-000 directory; exercise this on ordinary users.
	if actuallyDenied && !store.HadError {
		t.Fatal("a directory that cannot be read is a listing error")
	}
}
