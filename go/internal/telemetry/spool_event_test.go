package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func sampleFor(t *testing.T, h CrashHeader, body string) []byte {
	t.Helper()
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	return append(append([]byte("mj-crash "), b...), []byte("\n"+body)...)
}

func TestCrashEventBoundary(t *testing.T) {
	h := CrashHeader{Schema: 1, Version: "1.2.3", Revision: "abcdef0", Channel: "release", OS: "linux", Arch: "amd64", Launch: "canary-launch", Capture: CaptureUpload, Consent: strings.Repeat("a", 32)}
	current := Decision{Collect: true, Upload: true, Consent: h.Consent}
	sample := sampleFor(t, h, "panic: canary-secret\nforged canary-frame\n")
	e, dest, ok := CrashEvent(sample, "worker", current)
	if !ok || dest != DestinationPending {
		t.Fatalf("got %v %s", ok, dest)
	}
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "canary") || e.Exception.Values[0].Type != "panic" {
		t.Fatalf("bad event: %s", data)
	}
	for _, field := range []string{"version", "revision", "os"} {
		bad := h
		switch field {
		case "version":
			bad.Version = "canary"
		case "revision":
			bad.Revision = "canary"
		case "os":
			bad.OS = "canary"
		}
		if _, _, ok := CrashEvent(sampleFor(t, bad, "panic: x\n"), "worker", current); ok {
			t.Errorf("accepted %s", field)
		}
	}
	cases := []struct {
		name       string
		header     CrashHeader
		decision   Decision
		body, dest string
		ok         bool
	}{
		{"local", func() CrashHeader { x := h; x.Capture = CaptureLocal; return x }(), current, "panic: x\n", DestinationLocal, true},
		{"old consent", h, Decision{Collect: true, Upload: true, Consent: strings.Repeat("b", 32)}, "panic: x\n", DestinationLocal, true},
		{"off", h, Decision{}, "panic: x\n", "", false},
		{"signal", h, current, "SIGQUIT: quit\n", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, dest, ok := CrashEvent(sampleFor(t, tc.header, tc.body), "worker", tc.decision)
			if dest != tc.dest || ok != tc.ok {
				t.Fatalf("got %s %v", dest, ok)
			}
		})
	}
}

func TestSpoolPersistence(t *testing.T) {
	root := t.TempDir()
	s, err := OpenSpool(root, strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	for i, dir := range spoolDirs {
		id := fmt.Sprintf("%032x", i+1)
		path := filepath.Join(root, "telemetry", dir, id+".json")
		if dir == DestinationPending {
			path = filepath.Join(root, "telemetry", dir, strings.Repeat("b", 32), id+".json")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.writeNow(Event{EventID: id}, DestinationLocal); err != nil {
			t.Fatal(err)
		}
		if dir != DestinationLocal {
			if _, err := os.Stat(filepath.Join(root, "telemetry", DestinationLocal, id+".json")); !os.IsNotExist(err) {
				t.Fatalf("duplicate in local: %v", err)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	for i := 0; i < 100; i++ {
		s.Queue(Event{EventID: fmt.Sprintf("%032x", 100+i)}, DestinationLocal)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		entries, err := os.ReadDir(filepath.Join(root, "telemetry", DestinationLocal))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) == 101 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d files", len(entries))
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	path := filepath.Join(root, "telemetry", "sent", fmt.Sprintf("%032x.json", 3))
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("old file remains: %v", err)
	}
	if err := s.writeNow(Event{EventID: fmt.Sprintf("%032x", 999)}, DestinationPending); err != nil {
		t.Fatal(err)
	}
	if err := s.DiscardPending(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "telemetry", "pending"))
	if err != nil || len(entries) != 1 || entries[0].Name() != s.consent {
		t.Fatalf("pending: %v %v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(root, "telemetry", "pending", s.consent, fmt.Sprintf("%032x.json", 999))); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #1310: on Windows a file in the spool directory's place counted
// as an empty spool.
func TestPendingCountCountsPublishedEventsOnly(t *testing.T) {
	root := t.TempDir()
	consent := strings.Repeat("a", 32)
	spool, err := OpenSpool(root, consent)
	if err != nil {
		t.Fatal(err)
	}
	if err := spool.writeNow(Event{EventID: fmt.Sprintf("%032x", 1)}, DestinationPending); err != nil {
		t.Fatal(err)
	}
	generation := filepath.Join(root, "telemetry", DestinationPending, consent)
	for _, name := range []string{".partial.json.tmp", "notes.txt", "stray.json"} {
		if err := os.WriteFile(filepath.Join(generation, name), []byte("not an event"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	strayDir := filepath.Join(root, "telemetry", DestinationPending, "not-a-generation")
	if err := os.MkdirAll(strayDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(strayDir, fmt.Sprintf("%032x.json", 2)), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	count, err := PendingCount(root)
	if err != nil || count != 1 {
		t.Fatalf("pending count = %d, %v; want 1, nil", count, err)
	}
	if count, err := PendingCount(filepath.Join(root, "missing")); err != nil || count != 0 {
		t.Fatalf("missing spool count = %d, %v; want 0, nil", count, err)
	}
	unreadable := t.TempDir()
	if err := os.WriteFile(SpoolPath(unreadable), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	status := CurrentStatus(unreadable)
	if status.PendingEvents != nil || status.PendingError == "" {
		t.Fatalf("unreadable spool status = %+v", status)
	}
}

func TestPendingConsentGeneration(t *testing.T) {
	root := t.TempDir()
	old := strings.Repeat("a", 32)
	current := strings.Repeat("b", 32)
	previous, err := OpenSpool(root, old)
	if err != nil {
		t.Fatal(err)
	}
	next, err := OpenSpool(root, current)
	if err != nil {
		t.Fatal(err)
	}
	oldEvent := Event{EventID: fmt.Sprintf("%032x", 1)}
	currentEvent := Event{EventID: fmt.Sprintf("%032x", 2)}
	if err := previous.writeNow(oldEvent, DestinationPending); err != nil {
		t.Fatal(err)
	}
	if err := next.writeNow(currentEvent, DestinationPending); err != nil {
		t.Fatal(err)
	}
	if err := next.DiscardPending(); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(root, "telemetry", "pending", old, oldEvent.EventID+".json")
	currentPath := filepath.Join(root, "telemetry", "pending", current, currentEvent.EventID+".json")
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old event remains: %v", err)
	}
	if _, err := os.Stat(currentPath); err != nil {
		t.Fatal(err)
	}
	// An old writer that finishes after cleanup can only recreate its old generation.
	if err := previous.writeNow(oldEvent, DestinationPending); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatal(err)
	}
	if err := next.DiscardPending(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("late old event remains: %v", err)
	}
	if _, err := os.Stat(currentPath); err != nil {
		t.Fatal(err)
	}
}

func TestDiscardPendingDoesNotFollowLinks(t *testing.T) {
	data := t.TempDir()
	outside := t.TempDir()
	kept := filepath.Join(outside, "kept.json")
	if err := os.WriteFile(kept, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(data, "telemetry"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := core.InstallDirectoryLink(outside, filepath.Join(data, "telemetry", DestinationPending)); err != nil {
		t.Fatal(err)
	}
	// The link itself may be refused or removed, but what it points to stays.
	_ = DiscardPendingExisting(data, "")
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("a file behind the link was removed: %v", err)
	}
}

func TestSpoolWarningsRepeatOnlyAfterPublish(t *testing.T) {
	if classifySpoolFailure(fmt.Errorf("first.json: %w", syscall.EACCES)) != classifySpoolFailure(fmt.Errorf("second.json: %w", syscall.EACCES)) {
		t.Fatal("file names split the same failure cause")
	}
	root := t.TempDir()
	spool, err := OpenSpool(root, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "telemetry", "local")
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	event := func(i int) Event { return Event{EventID: fmt.Sprintf("%032x", i)} }
	for _, i := range []int{1, 2} {
		if err := spool.writeNow(event(i), DestinationLocal); err == nil {
			t.Fatal("write succeeded")
		}
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, event(3).EventID+".json"), []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := spool.writeNow(event(3), DestinationLocal); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := spool.writeNow(event(4), DestinationLocal); err == nil {
		t.Fatal("write succeeded")
	}
	if got := strings.Count(logs.String(), "telemetry spool write failed"); got != 1 {
		t.Fatalf("warnings before recovery: %d: %s", got, logs.String())
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := spool.writeNow(event(5), DestinationLocal); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := spool.writeNow(event(6), DestinationLocal); err == nil {
		t.Fatal("write succeeded")
	}
	if got := strings.Count(logs.String(), "telemetry spool write failed"); got != 2 {
		t.Fatalf("warnings after recovery: %d: %s", got, logs.String())
	}
}

func TestPruneExistingExpiresEventsWithoutCreatingTheSpool(t *testing.T) {
	missing := t.TempDir()
	if err := PruneExisting(missing, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(missing, "telemetry")); !os.IsNotExist(err) {
		t.Fatalf("pruning created the spool: %v", err)
	}
	data := t.TempDir()
	local := filepath.Join(data, "telemetry", DestinationLocal)
	if err := os.MkdirAll(local, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(local, "old.json")
	if err := os.WriteFile(old, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	if err := PruneExisting(data, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("an expired event survived: %v", err)
	}
}

// A stalled writer cannot retain callers after their own or its lifetime ends.
func TestSpoolWriterCancellationWhilePublishBlocked(t *testing.T) {
	spool, err := OpenSpool(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	entered, release, written := make(chan struct{}), make(chan struct{}), make(chan struct{})
	restore := SetPublishHookForTest(func() func() { close(entered); <-release; return func() { close(written) } })
	defer restore()
	stop := StartSpool(context.Background(), spool, DestinationLocal)
	var releaseOnce sync.Once
	defer func() { stop(); releaseOnce.Do(func() { close(release) }); <-written }()
	first := make(chan error, 1)
	go func() {
		first <- WriteActive(context.Background(), Event{EventID: fmt.Sprintf("%032x", 1)}, DestinationLocal)
	}()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	waiting := make(chan error, 1)
	go func() { waiting <- WriteActive(ctx, Event{EventID: fmt.Sprintf("%032x", 2)}, DestinationLocal) }()
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting write: %v", err)
	}
	stop()
	if err := <-first; err == nil {
		t.Fatal("stalled request survived writer shutdown")
	}
	releaseOnce.Do(func() { close(release) })
	<-written
	if err := WriteActive(context.Background(), Event{EventID: fmt.Sprintf("%032x", 3)}, DestinationLocal); err == nil {
		t.Fatal("write accepted after shutdown")
	}
}

func TestSpoolWriterFailureReleasesRequests(t *testing.T) {
	spool, err := OpenSpool(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	restore := SetPublishHookForTest(func() func() { panic("test writer failure") })
	defer restore()
	stop := StartSpool(context.Background(), spool, DestinationLocal)
	defer stop()
	if err := WriteActive(context.Background(), Event{EventID: fmt.Sprintf("%032x", 1)}, DestinationLocal); err == nil {
		t.Fatal("write succeeded after writer failed")
	}
	if err := WriteActive(context.Background(), Event{EventID: fmt.Sprintf("%032x", 2)}, DestinationLocal); err == nil {
		t.Fatal("failed writer remained available")
	}
}
