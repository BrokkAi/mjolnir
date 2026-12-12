//go:build unix

package sessionruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestWorkerCrashReportsOnAttach(t *testing.T) {
	if !isolatedProjectionChild(t, "MJ_TEST_CRASH_REPORTS_CHILD") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := writableTempDir(t)
	relay, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationClosed{}); err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	owner, err := worker.WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Release()
	owner.PrepareCrashOutput(false)
	current := owner.Attempt()
	path := func(id string) string { return filepath.Join(root, "worker-crash-"+id+".txt") }
	currentBefore, err := os.ReadFile(path(current))
	if err != nil {
		t.Fatal(err)
	}
	newID := func() string {
		id, err := core.NewSessionID()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	write := func(id, body string) []byte {
		header, err := json.Marshal(telemetry.NewCrashHeader("worker", id))
		if err != nil {
			t.Fatal(err)
		}
		data := []byte("mj-crash " + string(header) + "\n" + body)
		if err := os.WriteFile(path(id), data, 0600); err != nil {
			t.Fatal(err)
		}
		return data
	}
	a, b := newID(), newID()
	evidence := write(a, "SIGQUIT: quit\ngoroutine 1\n")
	write(b, "")
	data, err := core.SerdeJSON(map[string]any{"session_id": core.LeasedRelaySession, "harness": "codex", "harness_home": root, "bridge_command": "/usr/bin/false", "bridge_args": []any{}, "environment": map[string]any{}, "cwd": root, "execution_policy": true})
	if err != nil {
		t.Fatal(err)
	}
	var config core.WorkerLaunchConfig
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.RunDaemonOwned(ctx, owner, config) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	connect := func() *RelayClient {
		deadline := time.Now().Add(10 * time.Second)
		for {
			stream, err := net.Dial("unix", filepath.Join(root, "control.sock"))
			if err == nil {
				return deltaSpiedClient(t, stream, &deltaSpy{})
			}
			if time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	first, second := connect(), connect()
	defer first.Close()
	defer second.Close()
	for _, client := range []*RelayClient{first, second} {
		reports, err := client.CrashReports(ctx, []string{})
		if err != nil {
			t.Fatal(err)
		}
		if len(reports.Reports) != 1 || reports.Reports[0].Attempt != a {
			t.Fatalf("reports: %+v", reports)
		}
	}
	if _, err := os.Stat(path(b)); !os.IsNotExist(err) {
		t.Fatalf("header-only file: %v", err)
	}
	type ackResult struct {
		reply core.RelayResponsePayloadCrashReports
		err   error
	}
	results := make(chan ackResult, 2)
	start := make(chan struct{})
	go func() {
		<-start
		reply, err := first.CrashReports(ctx, []string{a, current, "../invalid"})
		results <- ackResult{reply, err}
	}()
	go func() { <-start; reply, err := second.CrashReports(ctx, []string{a}); results <- ackResult{reply, err} }()
	close(start)
	firstResult, secondResult := <-results, <-results
	if firstResult.err != nil || secondResult.err != nil {
		t.Fatalf("ack: %v %v", firstResult.err, secondResult.err)
	}
	one, two := firstResult.reply, secondResult.reply

	if len(one.Acknowledged)+len(two.Acknowledged) != 1 {
		t.Fatalf("acknowledgements: %+v %+v", one, two)
	}
	previous, err := os.ReadFile(filepath.Join(root, "worker-crash.previous.txt"))
	if err != nil || !bytes.Equal(previous, evidence) {
		t.Fatalf("previous: %s %v", previous, err)
	}
	after, err := os.ReadFile(path(current))
	if err != nil || !bytes.Equal(after, currentBefore) {
		t.Fatalf("current changed: %v", err)
	}
	c := newID()
	write(c, "SIGQUIT: quit\ngoroutine 1\n")
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	target := sessiontypes.RelaySessionTarget{SessionID: core.LeasedRelaySession}
	connection, err := connectStandaloneInner(ctx, &target, first, nil)
	if err != nil {
		t.Fatal(err)
	}
	connection.Close()
	if err := reportWorkerCrashes(ctx, second, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); strings.Count(got, "session worker crashed") != 1 || !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "category=signal/SIGQUIT") || !strings.Contains(got, "session_id="+core.LeasedRelaySession) {
		t.Fatalf("logs: %s", got)
	}
}
