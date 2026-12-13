//go:build unix

package sessionruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
	if _, err := os.Stat(path(c)); err != nil {
		t.Fatalf("standalone attachment acknowledged crash: %v", err)
	}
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
	// The managed actor probes on its own connection, then uses another
	// connection for the blocked spool write and acknowledgement.
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := core.NewCommandSpec(executable, []string{"-test.run=^TestWorkerCrashRelayProxy$"}).WithPurpose("crash relay proxy")
	spec.Env["MJ_CRASH_PROXY_SOCKET"] = filepath.Join(root, "control.sock")
	spec.Env["MJ_CRASH_PROXY_PID"] = filepath.Join(spoolRoot, "proxy.pid")
	managedTarget := sessiontypes.RelaySessionTarget{SessionID: core.LeasedRelaySession, Spec: spec}
	oldWrite := writeWorkerCrashEvent
	defer func() { writeWorkerCrashEvent = oldWrite }()
	runManaged := func(id string, cancel bool) {
		t.Helper()
		header.Launch = id
		body, err := json.Marshal(header)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(id), append(append([]byte("mj-crash "), body...), []byte("\npanic: x\n")...), 0600); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		writeDone := make(chan struct{})
		enteredWrite := false
		var releaseOnce sync.Once
		releaseWriter := func() { releaseOnce.Do(func() { close(release) }) }
		writeWorkerCrashEvent = func(event telemetry.Event, dest string) error {
			defer close(writeDone)
			close(entered)
			<-release
			return telemetry.WriteActive(event, dest)
		}
		owner := newCrashReportOwner(ctx, core.LeasedRelaySession)
		managedCtx := context.WithValue(ctx, crashReportOwnerKey{}, owner)
		var attached *StandaloneSession
		var task *core.JoinHandle[struct{}]
		defer func() {
			owner.stop()
			releaseWriter()
			if task != nil {
				_, _ = task.Join(context.Background())
			}
			if enteredWrite {
				<-writeDone
			}
			if attached != nil {
				attached.Close()
			}
		}()
		if _, err := SyncActorConnection(managedCtx, core.NewRecoveryGate(), &managedTarget, &attached); err != nil {
			t.Fatal(err)
		}
		<-entered
		enteredWrite = true
		owner.mu.Lock()
		task = owner.task
		owner.mu.Unlock()
		if task == nil {
			t.Fatal("missing crash task")
		}
		if _, err := attached.Client.Status(managedCtx); err != nil {
			t.Fatalf("connection unusable while spool blocked: %v", err)
		}
		if cancel {
			stopped := make(chan struct{})
			go func() { owner.stop(); close(stopped) }()
			<-stopped // stop must return while the writer remains blocked.
			if _, err := os.Stat(path(id)); err != nil {
				t.Fatalf("cancelled report already acknowledged: %v", err)
			}
		}
		releaseWriter()
		if _, err := task.Join(ctx); err != nil {
			t.Fatal(err)
		}
		<-writeDone
		enteredWrite = false
		if cancel {
			if _, err := os.Stat(path(id)); err != nil {
				t.Fatalf("cancelled report lost: %v", err)
			}
		} else if _, err := os.Stat(path(id)); !os.IsNotExist(err) {
			t.Fatalf("report not acknowledged: %v", err)
		}
	}

	telemetry.SetStartDecision(telemetry.Decision{Collect: true, Destination: telemetry.DestinationLocal})
	telemetry.SetActiveSpool(spool, telemetry.DestinationLocal)
	firstManaged := newID()
	logs.Reset()
	runManaged(firstManaged, false)
	events, err = os.ReadDir(local)
	if err != nil || len(events) != 3 {
		t.Fatalf("managed crash event missing: %v %v", events, err)
	}
	if strings.Count(logs.String(), "session worker crashed") != 1 {
		t.Fatalf("managed crash logs: %s", logs.String())
	}
	cancelledID := newID()
	runManaged(cancelledID, true)
	writeWorkerCrashEvent = oldWrite
	reporter := newCrashReportOwner(ctx, core.LeasedRelaySession)
	var reopened *StandaloneSession
	if _, err := SyncActorConnection(context.WithValue(ctx, crashReportOwnerKey{}, reporter), core.NewRecoveryGate(), &managedTarget, &reopened); err != nil {
		t.Fatal(err)
	}
	reporter.mu.Lock()
	task := reporter.task
	reporter.mu.Unlock()
	if task == nil {
		t.Fatal("missing retry task")
	}
	if _, err := task.Join(ctx); err != nil {
		t.Fatal(err)
	}
	reporter.stop()
	reopened.Close()
	if _, err := os.Stat(path(cancelledID)); !os.IsNotExist(err) {
		t.Fatalf("retry not acknowledged: %v", err)
	}
	if strings.Count(logs.String(), "session worker crashed") != 2 {
		t.Fatalf("retry logs: %s", logs.String())
	}
	events, err = os.ReadDir(local)
	if err != nil || len(events) != 4 {
		t.Fatalf("retry event missing: %v %v", events, err)
	}
	// A newer attachment supersedes a blocked reporter, even if its old
	// connection dies before the old write returns.
	func() {
		logs.Reset()
		firstID, secondID := newID(), newID()
		create := func(id string) {
			t.Helper()
			header.Launch = id
			body, err := json.Marshal(header)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path(id), append(append([]byte("mj-crash "), body...), []byte("\npanic: x\n")...), 0600); err != nil {
				t.Fatal(err)
			}
		}
		create(firstID)
		exitPath := filepath.Join(spoolRoot, "proxy-exits")
		if err := syscall.Mkfifo(exitPath, 0600); err != nil {
			t.Fatal(err)
		}
		exits, err := os.OpenFile(exitPath, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer exits.Close()
		supersedeTarget := managedTarget
		supersedeTarget.Spec = managedTarget.Spec.Clone()
		supersedeTarget.Spec.Env["MJ_CRASH_PROXY_EXIT"] = exitPath
		entered, release := make(chan struct{}), make(chan struct{})
		writeDone := make(chan struct{})
		enteredWrite := false
		var releases sync.Once
		releaseWriter := func() { releases.Do(func() { close(release) }) }
		var calls atomic.Int32
		writeWorkerCrashEvent = func(event telemetry.Event, dest string) error {
			if calls.Add(1) == 1 {
				defer close(writeDone)
				close(entered)
				<-release
			}
			return telemetry.WriteActive(event, dest)
		}
		owner := newCrashReportOwner(ctx, core.LeasedRelaySession)
		managedCtx := context.WithValue(ctx, crashReportOwnerKey{}, owner)
		var first, second *StandaloneSession
		var firstTask, secondTask *core.JoinHandle[struct{}]
		defer func() {
			owner.stop()
			releaseWriter()
			if firstTask != nil {
				_, _ = firstTask.Join(context.Background())
			}
			if secondTask != nil {
				_, _ = secondTask.Join(context.Background())
			}
			if enteredWrite {
				<-writeDone
			}
			if first != nil {
				first.Close()
			}
			if second != nil {
				second.Close()
			}
		}()
		if _, err := SyncActorConnection(managedCtx, core.NewRecoveryGate(), &supersedeTarget, &first); err != nil {
			t.Fatal(err)
		}
		<-entered
		enteredWrite = true
		owner.mu.Lock()
		firstTask = owner.task
		owner.mu.Unlock()
		if firstTask == nil {
			t.Fatal("missing original reporter")
		}
		pidText, err := os.ReadFile(spec.Env["MJ_CRASH_PROXY_PID"])
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(string(pidText))
		if err != nil {
			t.Fatal(err)
		}
		create(secondID)
		if _, err := SyncActorConnection(managedCtx, core.NewRecoveryGate(), &supersedeTarget, &second); err != nil {
			t.Fatal(err)
		}
		owner.mu.Lock()
		secondTask = owner.task
		owner.mu.Unlock()
		if secondTask == nil || secondTask == firstTask {
			t.Fatal("new attachment did not supersede reporter")
		}
		// The superseded task returns and its proxy exits before the write is released.
		if _, err := firstTask.Join(ctx); err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(exits)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(line) == strconv.Itoa(pid) {
				break
			}
		}
		if _, err := secondTask.Join(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path(secondID)); !os.IsNotExist(err) {
			t.Fatalf("new crash not acknowledged: %v", err)
		}
		releaseWriter()
		<-writeDone
		enteredWrite = false
		if _, err := os.Stat(path(firstID)); !os.IsNotExist(err) {
			t.Fatalf("old crash not acknowledged: %v", err)
		}
		if count := strings.Count(logs.String(), "session worker crashed"); count != 2 {
			t.Fatalf("overlapping crash logs: %d %s", count, logs.String())
		}
	}()
	// Hold a committed acknowledgement reply in the existing test proxy.
	// Cancellation after the worker's rename must not suppress its log line.
	func() {
		logs.Reset()
		ackID := newID()
		header.Launch = ackID
		data, err := json.Marshal(header)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(ackID), append(append([]byte("mj-crash "), data...), []byte("\npanic: x\n")...), 0600); err != nil {
			t.Fatal(err)
		}
		noticePath, releasePath := filepath.Join(spoolRoot, "ack-notice"), filepath.Join(spoolRoot, "ack-release")
		if err := syscall.Mkfifo(noticePath, 0600); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(releasePath, 0600); err != nil {
			t.Fatal(err)
		}
		notice, err := os.OpenFile(noticePath, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer notice.Close()
		release, err := os.OpenFile(releasePath, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer release.Close()
		ackTarget := managedTarget
		ackTarget.Spec = managedTarget.Spec.Clone()
		ackTarget.Spec.Env["MJ_CRASH_ACK_NOTICE"] = noticePath
		ackTarget.Spec.Env["MJ_CRASH_ACK_RELEASE"] = releasePath
		owner := newCrashReportOwner(ctx, core.LeasedRelaySession)
		var connection *StandaloneSession
		var task *core.JoinHandle[struct{}]
		var releaseOnce sync.Once
		releaseReply := func() { releaseOnce.Do(func() { _, _ = release.Write([]byte{1}) }) }
		defer func() {
			owner.stop()
			releaseReply()
			if task != nil {
				_, _ = task.Join(context.Background())
			}
			if connection != nil {
				connection.Close()
			}
		}()
		if _, err := SyncActorConnection(context.WithValue(ctx, crashReportOwnerKey{}, owner), core.NewRecoveryGate(), &ackTarget, &connection); err != nil {
			t.Fatal(err)
		}
		owner.mu.Lock()
		task = owner.task
		owner.mu.Unlock()
		if task == nil {
			t.Fatal("missing acknowledgement task")
		}
		noticed := make(chan error, 1)
		go func() { var b [1]byte; _, err := io.ReadFull(notice, b[:]); noticed <- err }()
		select {
		case err := <-noticed:
			if err != nil {
				t.Fatal(err)
			}
		case <-task.Done():
			_, _ = notice.Write([]byte{1})
			if err := <-noticed; err != nil {
				t.Fatal(err)
			}
			t.Fatal("reporter ended before acknowledgement barrier")
		}
		if _, err := os.Stat(path(ackID)); !os.IsNotExist(err) {
			t.Fatalf("worker did not retire crash: %v", err)
		}
		owner.stop()
		releaseReply()
		if _, err := task.Join(ctx); err != nil {
			t.Fatal(err)
		}
		if count := strings.Count(logs.String(), "session worker crashed"); count != 1 {
			t.Fatalf("acknowledged crash logged %d times: %s", count, logs.String())
		}
	}()
	// A task panic is reported even though production never joins the task.
	func() {
		logs.Reset()
		panicID := newID()
		header.Launch = panicID
		raw, err := json.Marshal(header)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(panicID), append(append([]byte("mj-crash "), raw...), []byte("\npanic: x\n")...), 0600); err != nil {
			t.Fatal(err)
		}
		writeWorkerCrashEvent = func(telemetry.Event, string) error { panic("test panic") }
		owner := newCrashReportOwner(ctx, core.LeasedRelaySession)
		var connection *StandaloneSession
		var task *core.JoinHandle[struct{}]
		defer func() {
			owner.stop()
			if task != nil {
				_, _ = task.Join(context.Background())
			}
			if connection != nil {
				connection.Close()
			}
		}()
		if _, err := SyncActorConnection(context.WithValue(ctx, crashReportOwnerKey{}, owner), core.NewRecoveryGate(), &managedTarget, &connection); err != nil {
			t.Fatal(err)
		}
		owner.mu.Lock()
		task = owner.task
		owner.mu.Unlock()
		if task == nil {
			t.Fatal("missing panic test task")
		}
		if _, err := task.Join(ctx); err != nil {
			t.Fatal(err)
		}
		if got := logs.String(); strings.Count(got, "session worker crash reporting task panicked") != 1 || !strings.Contains(got, "level=ERROR") {
			t.Fatalf("panic log: %s", got)
		}
		if err := os.Remove(path(panicID)); err != nil {
			t.Fatal(err)
		}
	}()
	writeWorkerCrashEvent = oldWrite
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
	if spy.count("crash_reports") != 0 {
		t.Fatalf("standalone attachment read crash reports: %v", spy.names())
	}
	workerClient := connect(spy)
	if err := reportWorkerCrashes(ctx, workerClient, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	workerClient.Close()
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
	workerClient = connect(spy)
	if err := reportWorkerCrashes(ctx, workerClient, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	workerClient.Close()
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

// Existing paging assertions exercise the page processor with a test client.
func reportWorkerCrashes(ctx context.Context, client *RelayClient, sessionID string) error {
	first, err := client.CrashReports(ctx, []string{}, "")
	if err != nil {
		return err
	}
	return reportWorkerCrashPages(ctx, client, sessionID, first)
}

// TestWorkerCrashRelayProxy is a subprocess that forwards a relay connection.
func TestWorkerCrashRelayProxy(t *testing.T) {
	path, ok := os.LookupEnv("MJ_CRASH_PROXY_SOCKET")
	if !ok {
		return
	}
	if marker := os.Getenv("MJ_CRASH_PROXY_PID"); marker != "" {
		if err := os.WriteFile(marker, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			os.Exit(1)
		}
	}
	connection, err := net.Dial("unix", path)
	if err != nil {
		os.Exit(1)
	}
	go func() { _, _ = io.Copy(connection, os.Stdin); _ = connection.Close() }()
	if noticePath := os.Getenv("MJ_CRASH_ACK_NOTICE"); noticePath != "" {
		reader := bufio.NewReader(connection)
		for {
			line, err := reader.ReadBytes('\n')
			if bytes.Contains(line, []byte(`"acknowledged":["`)) {
				notice, openErr := os.OpenFile(noticePath, os.O_WRONLY, 0)
				if openErr != nil {
					os.Exit(1)
				}
				_, _ = notice.Write([]byte{1})
				_ = notice.Close()
				release, openErr := os.Open(os.Getenv("MJ_CRASH_ACK_RELEASE"))
				if openErr != nil {
					os.Exit(1)
				}
				var b [1]byte
				_, _ = io.ReadFull(release, b[:])
				_ = release.Close()
			}
			if len(line) != 0 {
				_, _ = os.Stdout.Write(line)
			}
			if err != nil {
				break
			}
		}
	} else {
		_, _ = io.Copy(os.Stdout, connection)
	}
	if exitPath := os.Getenv("MJ_CRASH_PROXY_EXIT"); exitPath != "" {
		exit, err := os.OpenFile(exitPath, os.O_WRONLY, 0)
		if err != nil {
			os.Exit(1)
		}
		_, _ = fmt.Fprintln(exit, os.Getpid())
		_ = exit.Close()
	}
	os.Exit(0)
}
