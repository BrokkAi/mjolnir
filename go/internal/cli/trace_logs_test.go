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
	body.WriteString(core.DiagnosticLogHeader)
	handler, err := logfmt.NewControllerHandler("info", &body)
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
	if len(logs) != 7 {
		t.Fatalf("got %d records, want 7: %+v", len(logs), logs)
	}
	for i, want := range []string{"match", "parent", "child"} {
		if !strings.Contains(logs[i].Text, want) || logs[i].Line != []int{2, 5, 6}[i] {
			t.Errorf("record %d: %+v", i, logs[i])
		}
	}
	if !logs[3].Time.IsZero() || logs[3].Line != 1 || logs[3].Text != "startup error" || logs[4].Text != "startup detail" {
		t.Errorf("startup block: %+v", logs[3])
	}
	if logs[5].File != "workers/abc/worker.log" || logs[5].Line != 3 || !logs[5].Time.IsZero() || !strings.HasSuffix(logs[5].Text, long) || logs[6].Line != 4 || logs[6].Text != "panic detail" {
		t.Error("worker record lost its long line, path, or separate raw output")
	}
}

func TestTraceLogsErrorFieldsDoNotImpersonateSessions(t *testing.T) {
	root := t.TempDir()
	dir := core.DataLayoutAt(root).LogsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	body.WriteString(core.DiagnosticLogHeader)
	handler, err := logfmt.NewControllerHandler("info", &body)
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
	distinct := slog.NewRecord(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), slog.LevelInfo, "distinct", 0)
	distinct.AddAttrs(slog.String("parent_session_id", "abcd"), slog.String("child_session_id", "abc"))
	if err := handler.Handle(context.Background(), distinct); err != nil {
		t.Fatal(err)
	}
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
	contents := "old preamble\n" + core.DiagnosticLogHeader +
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
	var marked bytes.Buffer
	marked.WriteString(core.DiagnosticLogHeader)
	handler, err := logfmt.NewControllerHandler("info", &marked)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	record := slog.NewRecord(at, slog.LevelInfo, "matched", 0)
	record.AddAttrs(slog.String("session_id", "abc"))
	if err := handler.Handle(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	contents = marked.String() + "2026-12-14T12:00:01Z subprocess failed session_id=\"abc\"\n" + strings.TrimSuffix(strings.TrimPrefix(marked.String(), core.DiagnosticLogHeader), "\n")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	warnings.Reset()
	logs = nil
	if err := traceReadLog(path, "logs/new.log", "abc", false, &logs, &warnings); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0].Line != 2 || !logs[0].Time.Equal(at) || !strings.Contains(logs[0].Text, "matched session_id=\"abc\"") || warnings.Len() != 0 {
		t.Fatalf("marked controller records: %+v, warnings %q", logs, warnings.String())
	}
	contents = "old private worker\n" + core.DiagnosticLogHeader +
		"2026-12-14T12:00:00.000000Z  INFO mj_worker: fake\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	logs = nil
	warnings.Reset()
	if err := traceReadLog(path, "worker.log", "abc", true, &logs, &warnings); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 || logs[0].Text != "old private worker" || logs[1].Text != strings.TrimSuffix(core.DiagnosticLogHeader, "\n") || logs[2].Line != 3 || !logs[2].Time.IsZero() || warnings.Len() != 0 {
		t.Errorf("old worker: records %+v, warnings %q", logs, warnings.String())
	}
	contents = core.DiagnosticLogHeader + "startup error\n" +
		"2026-12-14T12:00:00.000000Z  INFO mj_worker: operation\n" +
		"2026-12-14T12:00:01Z subprocess failed\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	logs = nil
	if err := traceReadLog(path, "worker.log", "abc", true, &logs, &warnings); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 4 || logs[2].Line != 3 || !logs[2].Time.IsZero() || logs[3].Line != 4 || logs[3].Text != "2026-12-14T12:00:01Z subprocess failed" {
		t.Errorf("worker records: %+v", logs)
	}
}

type traceFailingLogWriter struct {
	bytes.Buffer
	fail bool
}

type traceWarningWriter func([]byte) (int, error)

func (w traceWarningWriter) Write(p []byte) (int, error) { return w(p) }

func (w *traceFailingLogWriter) Write(p []byte) (int, error) {
	if w.fail {
		n, _ := w.Buffer.Write(p[:min(2, len(p))])
		return n, errors.New("private\n2026-12-14T12:00:00.000000Z  INFO mj_worker: private session_id=\"abc\"")
	}
	return w.Buffer.Write(p)
}

func TestTraceLogsDroppedLineNotice(t *testing.T) {
	sink := &traceFailingLogWriter{}
	writer := core.NewResilientWriter(sink)
	handler, err := logfmt.NewControllerHandler("info", writer)
	if err != nil {
		t.Fatal(err)
	}
	record := slog.NewRecord(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), slog.LevelInfo, "kept", 0)
	record.AddAttrs(slog.String("session_id", "abc"))
	if err := handler.Handle(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		sink.fail = true
		_, _ = writer.Write([]byte("lost\n"))
		sink.fail = false
		_, _ = writer.Write([]byte("2026-12-14T12:00:01.000000Z  INFO mj_worker: other session_id=\"abcd\"\n"))
	}
	for _, worker := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "log")
		text := core.DiagnosticLogHeader + sink.String()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		var logs []traceLog
		var warnings bytes.Buffer
		if err := traceReadLog(path, "logs/example.log", "abc", worker, &logs, &warnings); err != nil {
			t.Fatal(err)
		}
		if (!worker && strings.Count(warnings.String(), "logs/example.log") != 1) || (worker && warnings.Len() != 0) || strings.Contains(warnings.String(), "private") {
			t.Errorf("worker=%v warnings: %q", worker, warnings.String())
		}
		for _, record := range logs {
			if !worker && (strings.Contains(record.Text, "dropped ") || strings.Contains(record.Text, "private")) {
				t.Errorf("worker=%v leaked summary: %q", worker, record.Text)
			}
		}
		if len(logs) == 0 {
			t.Errorf("worker=%v: lost retained records", worker)
		}
		if !worker {
			logs = nil
			var appendErr error
			warning := traceWarningWriter(func(p []byte) (int, error) {
				var f *os.File
				f, appendErr = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				if appendErr == nil {
					_, appendErr = f.WriteString(strings.SplitN(sink.String(), "\n", 2)[0] + "\n")
					if err := f.Close(); appendErr == nil {
						appendErr = err
					}
				}
				return len(p), appendErr
			})
			if err := traceReadLog(path, "logs/example.log", "abc", false, &logs, warning); err != nil {
				t.Fatal(err)
			}
			if appendErr != nil || len(logs) != 1 {
				t.Fatalf("append during read: records %+v, error %v", logs, appendErr)
			}
			logs = nil
			warnings.Reset()
			if err := traceReadLog(path, "logs/example.log", "missing", false, &logs, &warnings); err != nil {
				t.Fatal(err)
			}
			if len(logs) != 0 || strings.Count(warnings.String(), "logs/example.log") != 1 {
				t.Errorf("unmatched session: records %+v, warnings %q", logs, warnings.String())
			}
		}
	}
}

func TestTraceLogsCutControllerRecordDoesNotImpersonateSession(t *testing.T) {
	var records bytes.Buffer
	handler, err := logfmt.NewControllerHandler("info", &records)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	bad := slog.NewRecord(at, slog.LevelError, "private", 0)
	bad.AddAttrs(slog.String("session_id", "abcd"), slog.Any("error", errors.New("broken session_id=abc private")))
	if err := handler.Handle(context.Background(), bad); err != nil {
		t.Fatal(err)
	}
	badText := records.String()
	cut := strings.Index(badText, "session_id=abc ")
	if cut < 0 {
		t.Fatal("fixture lacks fake session field")
	}
	cut += len("session_id=abc ")
	records.Reset()
	good := slog.NewRecord(at, slog.LevelInfo, "good", 0)
	good.AddAttrs(slog.String("session_id", "abc"))
	if err := handler.Handle(context.Background(), good); err != nil {
		t.Fatal(err)
	}
	for _, recovery := range []string{"\n", "2026-12-14T12:00:01Z Mjolnir panicked: reason\n"} {
		path := filepath.Join(t.TempDir(), "log")
		contents := core.DiagnosticLogHeader + badText[:cut] + recovery + records.String()
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		var logs []traceLog
		var warnings bytes.Buffer
		if err := traceReadLog(path, "controller.log", "abc", false, &logs, &warnings); err != nil {
			t.Fatal(err)
		}
		if len(logs) != 1 || !strings.Contains(logs[0].Text, "good") || strings.ContainsAny(logs[0].Text, "\t\n") || warnings.Len() != 0 {
			t.Errorf("recovery %q: records %+v, warnings %q", recovery, logs, warnings.String())
		}
	}
}
