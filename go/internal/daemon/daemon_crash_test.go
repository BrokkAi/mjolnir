package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// The previous daemon may die after writing the event and before the rename.
func testDaemonCrashScan(t *testing.T, failFirst, unavailable bool) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	if err := os.MkdirAll(logs, 0700); err != nil {
		t.Fatal(err)
	}
	decision := telemetry.Decision{Collect: true, Destination: telemetry.DestinationLocal}
	oldDecision := telemetry.StartDecision()
	telemetry.SetStartDecision(decision)
	t.Cleanup(func() { telemetry.SetStartDecision(oldDecision) })
	spool, err := telemetry.OpenSpool(root, "")
	if err != nil {
		t.Fatal(err)
	}
	stopSpool := telemetry.StartSpool(context.Background(), spool, decision.Destination)
	t.Cleanup(stopSpool)
	header := telemetry.CrashHeader{Schema: 1, Process: "daemon", Version: "1.2.3", Revision: "abcdef0", Channel: "development", OS: "linux", Arch: "amd64", Launch: "20261211T000000Z-123", Capture: telemetry.CaptureLocal}
	b, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	sample := append(append([]byte("mj-crash "), b...), []byte("\npanic: runtime error: invalid memory address or nil pointer dereference\n")...)
	crash := filepath.Join(logs, "mj-daemon-20261211T000000Z-123.crash")
	if err := os.WriteFile(crash, sample, 0600); err != nil {
		t.Fatal(err)
	}
	event, destination, ok := telemetry.CrashEvent(sample, "daemon", decision)
	if !ok {
		t.Fatal("no crash event")
	}
	if !failFirst && !unavailable {
		if err := telemetry.WriteActive(context.Background(), event, destination); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(root, "telemetry", "local", event.EventID+".json")
	var before []byte
	if !failFirst && !unavailable {
		before, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	var log bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(oldLogger) })
	if unavailable {
		telemetry.SetStartDecision(telemetry.Decision{Unavailable: true})
		setupDaemonCrashCapture(context.Background(), logs, nil)
		if _, err := os.Stat(crash); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(log.String(), "previous daemon crashed") {
			t.Fatal(log.String())
		}
		telemetry.SetStartDecision(decision)
	}
	if failFirst {
		if err := os.Remove(filepath.Dir(path)); err != nil {
			t.Fatal(err)
		}
		setupDaemonCrashCapture(context.Background(), logs, nil)
		if _, err := os.Stat(crash); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(log.String(), "previous daemon crashed") {
			t.Fatal(log.String())
		}
		if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	setupDaemonCrashCapture(context.Background(), logs, nil)
	setupDaemonCrashCapture(context.Background(), logs, nil)
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if (!failFirst && !unavailable && !bytes.Equal(before, after)) || len(entries) != 1 {
		t.Fatalf("event duplicated or rewritten: %v", entries)
	}
	if _, err := os.Stat(crash + ".handled"); err != nil {
		t.Fatal(err)
	}
	if strings.Count(log.String(), "previous daemon crashed") != 1 {
		t.Fatalf("crash log: %s", log.String())
	}
}

func TestDaemonCrashScanAfterEventWritten(t *testing.T)  { testDaemonCrashScan(t, false, false) }
func TestDaemonCrashScanRetriesFailedWrite(t *testing.T) { testDaemonCrashScan(t, true, false) }

func TestDaemonCrashScanRetriesUnavailableSpool(t *testing.T) { testDaemonCrashScan(t, false, true) }
