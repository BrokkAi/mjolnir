package telemetry

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func genericLog[T any](l *slog.Logger, value T) {
	l.Error("canary message", "secret", value, "operation", "create", "error", fmt.Errorf("canary error: %w", io.EOF))
}

func TestWorkerLogPrivacy(t *testing.T) {
	var captured Event
	l := slog.New(NewHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), func(e Event) { captured = e }, core.BuildIdentity{BuildID: "1.2.3+abcdef0"}, "worker"))
	genericLog(l, "canary value")
	generation := strings.Repeat("a", 32)
	d := Decision{Collect: true, Upload: true, Consent: generation}
	r := WorkerLogReport(captured, CaptureUpload, generation)
	e, dest, ok, field := WorkerLogEvent(r, d)
	if !ok || field != "" || dest != DestinationPending || e.Tags.Process != "worker" || !slices.Equal(e.Fingerprint, []string{"log", "internal/telemetry", "genericLog"}) || e.Contexts.Mj.File != "worker_log_test.go" || e.Contexts.Mj.Fields["operation"] != "create" || !slices.Equal(e.Contexts.Mj.ErrorClasses, []string{"eof"}) {
		t.Fatalf("event %+v destination %s field %q", e, dest, field)
	}
	for _, v := range []any{e, r} {
		data, err := core.SerdeJSON(v)
		if err != nil || bytes.Contains(data, []byte("canary")) {
			t.Fatalf("leak %s %v", data, err)
		}
	}
	for _, tc := range []struct {
		field  string
		change func(*core.RelayWorkerLogReport)
	}{
		{"function", func(r *core.RelayWorkerLogReport) { r.Function = "canary value" }},
		{"file", func(r *core.RelayWorkerLogReport) { r.File = "../canary.go" }},
		{"line", func(r *core.RelayWorkerLogReport) { r.Line = 0 }},
		{"version", func(r *core.RelayWorkerLogReport) { r.Version = "canary" }},
		{"revision", func(r *core.RelayWorkerLogReport) { r.Revision = "canary" }},
		{"channel", func(r *core.RelayWorkerLogReport) { r.Channel = "canary" }},
		{"os", func(r *core.RelayWorkerLogReport) { r.OS = "canary" }},
		{"arch", func(r *core.RelayWorkerLogReport) { r.Arch = "canary" }},
		{"capture", func(r *core.RelayWorkerLogReport) { r.Capture = "canary" }},
		{"consent", func(r *core.RelayWorkerLogReport) { r.Consent = "canary" }},
		{"nonce", func(r *core.RelayWorkerLogReport) { r.Nonce = strings.Repeat("A", 32) }},
		{"timestamp", func(r *core.RelayWorkerLogReport) { r.Timestamp = "2026-01-01T00:00:00+00:00" }},
		{"error_classes", func(r *core.RelayWorkerLogReport) { r.ErrorClasses = []string{"canary"} }},
		{"error_classes", func(r *core.RelayWorkerLogReport) { r.ErrorClasses = []string{"eof", "eof"} }},
		{"error_classes", func(r *core.RelayWorkerLogReport) { r.ErrorClasses = []string{"other", "eof"} }},
		{"fields", func(r *core.RelayWorkerLogReport) { r.Fields = map[string]string{"operation": "canary"} }},
		{"fields", func(r *core.RelayWorkerLogReport) { r.Fields = map[string]string{"canary": "create"} }},
	} {
		bad := r
		tc.change(&bad)
		if _, _, ok, field := WorkerLogEvent(bad, d); ok || field != tc.field {
			t.Errorf("forged %s accepted or reported as %s", tc.field, field)
		}
	}
	for _, tc := range []struct {
		capture, consent string
		current          Decision
		want             string
	}{
		{CaptureLocal, generation, d, DestinationLocal}, {CaptureUpload, strings.Repeat("b", 32), d, DestinationLocal}, {CaptureOff, generation, d, ""}, {CaptureUpload, generation, Decision{}, ""},
	} {
		r.Capture, r.Consent = tc.capture, tc.consent
		if _, got, ok, field := WorkerLogEvent(r, tc.current); got != tc.want || ok != (got != "") || field != "" {
			t.Errorf("destination %q for %+v", got, tc)
		}
	}
}

// Stopping never waits for a stalled publication: it drops what is still
// queued, and the write in flight cannot recreate a removed root.
func TestWorkerLogWriterShutdown(t *testing.T) {
	root := t.TempDir()
	entered, release, written := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	stall := sync.OnceFunc(func() { close(entered); <-release })
	defer SetPublishHookForTest(func() func() { stall(); return sync.OnceFunc(func() { close(written) }) })()
	defer workerLogsStarted.Store(false)
	stop := StartWorkerLogs(root, CaptureLocal, "")
	defer stop()
	defer unblock()
	logger := slog.New(NewHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), QueueWorkerLog, core.BuildIdentity{BuildID: "1.2.3+abcdef0"}, "worker"))
	logger.Error("first error")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no publication")
	}
	logged := make(chan struct{})
	go func() { logger.Error("second error"); stop(); logger.Error("third error"); close(logged) }()
	select {
	case <-logged:
	case <-time.After(5 * time.Second):
		t.Fatal("slog or stop waited for a stalled publication")
	}
	if workerLogs.Load() != nil {
		t.Fatal("stop left the sink active")
	}
	unblock()
	<-written
	gone := filepath.Join(root, "gone")
	if err := publishWorkerLog(gone, core.RelayWorkerLogReport{Nonce: strings.Repeat("c", 32)}); err == nil {
		t.Fatal("published into a removed root")
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Fatalf("a late write recreated the root: %v", err)
	}
	dir := filepath.Join(root, "worker-errors")
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("files %v: %v", files, err)
	}
	info, err := files[0].Info()
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v %v", info, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, files[0].Name()))
	var r core.RelayWorkerLogReport
	if err != nil || core.SerdeDecodeStruct(data, &r, true) != nil || r.Nonce+".json" != files[0].Name() || r.Capture != CaptureLocal || r.ErrorClasses == nil || r.Fields == nil {
		t.Fatalf("report %s: %v", data, err)
	}
}
