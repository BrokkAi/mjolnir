//go:build unix

package sessionruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	owner.PrepareCrashOutput("", "")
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
	connect := func(spy *deltaSpy) *RelayClient {
		deadline := time.Now().Add(10 * time.Second)
		for {
			stream, err := net.Dial("unix", filepath.Join(root, "control.sock"))
			if err == nil {
				return deltaSpiedClient(t, stream, spy)
			}
			if time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	first, second := connect(&deltaSpy{}), connect(&deltaSpy{})
	defer first.Close()
	defer second.Close()
	for _, client := range []*RelayClient{first, second} {
		reports, err := client.CrashReports(ctx, []string{}, "")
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
		reply, err := first.CrashReports(ctx, []string{a, current, "../invalid"}, "")
		results <- ackResult{reply, err}
	}()
	go func() {
		<-start
		reply, err := second.CrashReports(ctx, []string{a}, "")
		results <- ackResult{reply, err}
	}()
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

	// A failed spool write leaves the report for the next attachment.
	spoolRoot := t.TempDir()
	spool, err := telemetry.OpenSpool(spoolRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	oldDecision := telemetry.StartDecision()
	telemetry.SetStartDecision(telemetry.Decision{Collect: true, Destination: telemetry.DestinationLocal})
	telemetry.SetActiveSpool(spool, telemetry.DestinationLocal)
	defer func() { telemetry.SetStartDecision(oldDecision); telemetry.SetActiveSpool(nil, "") }()
	retryID := newID()
	header := telemetry.NewCrashHeader("worker", retryID)
	header.Version, header.Revision, header.Channel = "1.2.3", "abcdef0", "development"
	header.Capture = telemetry.CaptureLocal
	raw, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path(retryID), append(append([]byte("mj-crash "), raw...), []byte("\npanic: x\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(spoolRoot, "telemetry", "local")
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	if err := reportWorkerCrashes(ctx, second, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path(retryID)); err != nil {
		t.Fatalf("failed write acknowledged crash: %v", err)
	}
	if err := os.Mkdir(local, 0700); err != nil {
		t.Fatal(err)
	}
	if err := reportWorkerCrashes(ctx, second, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path(retryID)); !os.IsNotExist(err) {
		t.Fatalf("retry not acknowledged: %v", err)
	}
	events, err := os.ReadDir(local)
	if err != nil || len(events) != 1 {
		t.Fatalf("retry events %v: %v", events, err)
	}
	// An unavailable collection decision also retains a report for later.
	unavailableID := newID()
	header.Launch = unavailableID
	raw, err = json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path(unavailableID), append(append([]byte("mj-crash "), raw...), []byte("\npanic: x\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	telemetry.SetStartDecision(telemetry.Decision{Unavailable: true})
	telemetry.SetActiveSpool(nil, "")
	if err := reportWorkerCrashes(ctx, second, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path(unavailableID)); err != nil {
		t.Fatalf("unavailable collection acknowledged crash: %v", err)
	}
	telemetry.SetStartDecision(telemetry.Decision{Collect: true, Destination: telemetry.DestinationLocal})
	telemetry.SetActiveSpool(spool, telemetry.DestinationLocal)
	if err := reportWorkerCrashes(ctx, second, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path(unavailableID)); !os.IsNotExist(err) {
		t.Fatalf("unavailable retry not acknowledged: %v", err)
	}
	events, err = os.ReadDir(local)
	if err != nil || len(events) != 2 {
		t.Fatalf("unavailable retry events %v: %v", events, err)
	}
	telemetry.SetStartDecision(telemetry.Decision{})
	telemetry.SetActiveSpool(nil, "")

	// 4 KiB samples made of control bytes expand sixfold in JSON. Together
	// they exceed one relay frame even though their files are much smaller.
	const total = 400
	for i := range total {
		id := fmt.Sprintf("page%08d", i)
		if i == 1 {
			id = "page00000000-aaa"
		}
		write(id, "SIGQUIT: quit\n"+strings.Repeat("\x01", 4096))
	}
	page, err := second.CrashReports(ctx, []string{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Reports) == 0 || len(page.Reports) >= total {
		t.Fatalf("expected a partial page, got %d reports", len(page.Reports))
	}
	next, err := second.CrashReports(ctx, []string{}, page.Reports[len(page.Reports)-1].Attempt)
	if err != nil || len(next.Reports) == 0 {
		t.Fatalf("next page: %d, %v", len(next.Reports), err)
	}
	ordered, err := second.CrashReports(ctx, []string{}, "page00000000-aaa")
	if err != nil || len(ordered.Reports) == 0 || ordered.Reports[0].Attempt != "page00000000" {
		t.Fatalf("basename cursor order: %+v %v", ordered, err)
	}
	if _, err := second.CrashReports(ctx, []string{}, "../bad"); err == nil {
		t.Fatal("invalid cursor accepted")
	}

	previousPath := filepath.Join(root, "worker-crash.previous.txt")
	if err := os.Remove(previousPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(previousPath, 0700); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	spy := &deltaSpy{}
	blocked, err := connectStandaloneInner(ctx, &target, connect(spy), nil)
	if err != nil {
		t.Fatalf("attach with unrenamable crashes: %v", err)
	}
	blocked.Close()
	if spy.count("crash_reports") < 5 {
		t.Fatalf("did not page through failures: %v", spy.names())
	}
	if strings.Contains(logs.String(), "session worker crashed") {
		t.Fatalf("logged unacknowledged crashes: %s", logs.String())
	}
	if err := os.Remove(previousPath); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	spy = &deltaSpy{}
	attached, err := connectStandaloneInner(ctx, &target, connect(spy), nil)
	if err != nil {
		t.Fatal(err)
	}
	attached.Close()
	if spy.count("crash_reports") < 5 {
		t.Fatalf("did not page through crashes: %v", spy.names())
	}
	if got := strings.Count(logs.String(), "session worker crashed"); got != total {
		t.Fatalf("logged %d crashes, want %d", got, total)
	}
	if got := strings.Count(logs.String(), "category=signal/SIGQUIT"); got != total {
		t.Fatalf("logged %d signal categories, want %d", got, total)
	}
	for i := range total {
		id := fmt.Sprintf("page%08d", i)
		if i == 1 {
			id = "page00000000-aaa"
		}
		if _, err := os.Stat(path(id)); !os.IsNotExist(err) {
			t.Fatalf("crash %s remains: %v", id, err)
		}
	}
	logs.Reset()
	again, err := connectStandaloneInner(ctx, &target, connect(&deltaSpy{}), nil)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
	if strings.Contains(logs.String(), "session worker crashed") {
		t.Fatalf("logged crashes again: %s", logs.String())
	}

}
