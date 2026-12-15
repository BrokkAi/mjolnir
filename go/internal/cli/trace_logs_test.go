package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/logfmt"
)

func TestTraceLogsSessionFieldsAndWorkerContinuation(t *testing.T) {
	root := t.TempDir()
	layout := core.DataLayoutAt(root)
	for _, dir := range []string{layout.LogsDir(), layout.WorkerRoot("abc")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var body bytes.Buffer
	handler, err := logfmt.NewTracingHandler("info", &body)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	writeRecord := func(message string, attrs ...slog.Attr) {
		t.Helper()
		record := slog.NewRecord(at, slog.LevelInfo, message, 0)
		record.AddAttrs(attrs...)
		if err := handler.Handle(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	writeRecord("match", slog.String("session_id", "abc"))
	writeRecord("embedded", slog.String("error", `bad \" session_id=\"abc\"`))
	writeRecord("other", slog.String("session_id", "abcd"))
	writeRecord("parent", slog.String("parent_session_id", "abc"))
	writeRecord("child", slog.String("child_session_id", "abc"))
	// Historical logs wrote errors verbatim, including physical newlines.
	body.WriteString("2026-12-14T12:00:00.000000Z  INFO mj_worker: error first error=unbalanced \" error\nsecond line session_id=\"abc\"\n")
	body.WriteString("2026-12-14T12:00:00.000000Z  INFO mj_worker: session first session_id=\"abc\" error=first line\nsecond line\n")
	if err := os.WriteFile(filepath.Join(layout.LogsDir(), "mj-daemon-20261214T120000.000Z-1.1.log"), body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 100_000)
	worker := "startup error\nstartup detail\n2026-12-14T12:00:01.000000Z ERROR mj_worker: " + long + "\npanic detail\n"
	if err := os.WriteFile(filepath.Join(layout.WorkerRoot("abc"), "worker.log"), []byte(worker), 0o600); err != nil {
		t.Fatal(err)
	}
	logs, err := traceLogs(root, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 7 {
		t.Fatalf("got %d records, want 7: %+v", len(logs), logs)
	}
	for i, want := range []string{"match", "parent", "child"} {
		if !strings.Contains(logs[i].Text, want) || logs[i].Line != []int{1, 4, 5}[i] {
			t.Errorf("record %d: %+v", i, logs[i])
		}
	}
	if logs[3].Line != 6 || !strings.Contains(logs[3].Text, "unbalanced \" error\nsecond line session_id=\"abc\"") {
		t.Errorf("error first: %+v", logs[3])
	}
	if logs[4].Line != 8 || !strings.Contains(logs[4].Text, "first line\nsecond line") {
		t.Errorf("session first: %+v", logs[4])
	}
	if !logs[5].Time.IsZero() || logs[5].Line != 1 || logs[5].Text != "startup error\nstartup detail" {
		t.Errorf("startup block: %+v", logs[5])
	}
	if logs[6].File != "workers/abc/worker.log" || logs[6].Line != 3 || !strings.HasSuffix(logs[6].Text, long+"\npanic detail") {
		t.Error("worker record lost its long line, path, or continuation")
	}
}

func TestTraceLogsErrorFieldsDoNotImpersonateSessions(t *testing.T) {
	root := t.TempDir()
	dir := core.DataLayoutAt(root).LogsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	handler, err := logfmt.NewTracingHandler("info", &body)
	if err != nil {
		t.Fatal(err)
	}
	write := func(message, errorText, session string, sessionFirst bool) {
		t.Helper()
		record := slog.NewRecord(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), slog.LevelInfo, message, 0)
		errorAttr, sessionAttr := slog.Any("error", errors.New(errorText)), slog.String("session_id", session)
		if sessionFirst {
			record.AddAttrs(sessionAttr, errorAttr)
		} else {
			record.AddAttrs(errorAttr, sessionAttr)
		}
		if err := handler.Handle(context.Background(), record); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body.String(), "error="+core.RustDebugString(errorText)) {
			t.Errorf("error with special characters was not quoted: %q", body.String())
		}
	}
	write("fake field", `failure session_id="abc"`, "abcd", false)
	write("fake field reverse", `failure session_id="abc"`, "abcd", true)
	write("unmatched quote", `failure "`, "abc", false)
	write("unmatched quote reverse", `failure "`, "abc", true)
	write("fake after newline", "failure\nsession_id=\"abc\"", "abcd", false)
	message := slog.NewRecord(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), slog.LevelInfo, `fake message session_id="abc"`, 0)
	if err := handler.Handle(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	// Older unquoted errors cannot be reconstructed; conflicting values of
	// the same key are excluded even when they appear on different lines.
	body.WriteString("2026-12-14T12:00:00.000000Z  INFO mj_worker: conflict error=bad session_id=\"abc\"\nsession_id=\"abcd\"\n")
	body.WriteString("2026-12-14T12:00:00.000000Z  INFO mj_worker: distinct parent_session_id=\"abcd\" child_session_id=\"abc\"\n")
	body.WriteString("2026-12-14T12:00:00.000000Z  INFO mj_worker: legacy error=unmatched \" quote session_id=\"abc\"\n")
	if err := os.WriteFile(filepath.Join(dir, "mj-daemon-20261214T120000.000Z-1.log"), body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	logs, err := traceLogs(root, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 4 || !strings.Contains(logs[0].Text, "unmatched quote") || !strings.Contains(logs[1].Text, "unmatched quote reverse") || !strings.Contains(logs[2].Text, "distinct") || !strings.Contains(logs[3].Text, "legacy") {
		t.Errorf("session abc records: %+v", logs)
	}
}
