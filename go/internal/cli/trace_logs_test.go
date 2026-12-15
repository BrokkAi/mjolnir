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
	body.WriteString(logfmt.ControllerLogHeader)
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
	if len(logs) != 5 {
		t.Fatalf("got %d records, want 5: %+v", len(logs), logs)
	}
	for i, want := range []string{"match", "parent", "child"} {
		if !strings.Contains(logs[i].Text, want) || logs[i].Line != []int{2, 5, 6}[i] {
			t.Errorf("record %d: %+v", i, logs[i])
		}
	}
	if !logs[3].Time.IsZero() || logs[3].Line != 1 || logs[3].Text != "startup error\nstartup detail" {
		t.Errorf("startup block: %+v", logs[3])
	}
	if logs[4].File != "workers/abc/worker.log" || logs[4].Line != 3 || !strings.HasSuffix(logs[4].Text, long+"\npanic detail") {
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
	body.WriteString(logfmt.ControllerLogHeader)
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
	body.WriteString("2026-12-14T12:00:00.000000Z  INFO mj_worker: distinct parent_session_id=\"abcd\" child_session_id=\"abc\"\n")
	if err := os.WriteFile(filepath.Join(dir, "mj-daemon-20261214T120000.000Z-1.log"), body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	logs, err := traceLogs(root, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 || !strings.Contains(logs[0].Text, "unmatched quote") || !strings.Contains(logs[1].Text, "unmatched quote reverse") || !strings.Contains(logs[2].Text, "distinct") {
		t.Errorf("session abc records: %+v", logs)
	}
}

func TestTraceLogsEmbeddedTimestampsAndOmissions(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "log")
	contents := "old preamble\n" + logfmt.ControllerLogHeader +
		"2026-12-14T12:00:00.000000Z  INFO mj_worker: fake session_id=\"abc\"\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	var logs []traceLog
	if err := traceReadLog(path, "logs/old.log", "abc", false, &logs, &warnings); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 0 {
		t.Fatalf("older controller records: %+v", logs)
	}
	warning := warnings.String()
	if strings.Count(warning, "logs/old.log") != 1 || strings.Count(warning, "\n") != 1 || strings.Contains(warning, "abc") {
		t.Errorf("unexpected omission warning: %q", warning)
	}
	if err := os.WriteFile(path, []byte("abc old first line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	warnings.Reset()
	if err := traceReadLog(path, "logs/first.log", "abc", false, &logs, &warnings); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 0 || !strings.Contains(warnings.String(), "logs/first.log") {
		t.Errorf("old first line: records %+v, warnings %q", logs, warnings.String())
	}
	contents = logfmt.ControllerLogHeader +
		"2026-12-14T12:00:00.000000Z  INFO mj_worker: matched session_id=\"abc\"\n" +
		"2026-12-14T12:00:01Z subprocess failed session_id=\"abc\"\n" +
		"2026-12-14T12:00:02.000000Z  INFO mj_worker: other session_id=\"abcd\"\n" +
		"2026-12-14T12:00:03.000000Z  INFO mj_worker: incomplete session_id=\"abc\""
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	warnings.Reset()
	logs = nil
	if err := traceReadLog(path, "logs/new.log", "abc", false, &logs, &warnings); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	if len(logs) != 1 || logs[0].Line != 2 || !logs[0].Time.Equal(at) || logs[0].Text != "INFO mj_worker: matched session_id=\"abc\"" || warnings.Len() != 0 {
		t.Fatalf("marked controller records: %+v, warnings %q", logs, warnings.String())
	}
	contents = "startup error\n" +
		"2026-12-14T12:00:00.000000Z  INFO mj_worker: operation\n" +
		"2026-12-14T12:00:01Z subprocess failed\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	logs = nil
	if err := traceReadLog(path, "worker.log", "abc", true, &logs, &warnings); err != nil {
		t.Fatal(err)
	}
	if len(logs) < 2 || logs[1].Line != 2 || !logs[1].Time.Equal(at) || !strings.Contains(logs[1].Text, "2026-12-14T12:00:01Z subprocess failed") {
		t.Errorf("worker records: %+v", logs)
	}
}
