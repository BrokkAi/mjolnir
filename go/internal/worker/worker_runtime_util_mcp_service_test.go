package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func startUtilMCPService(workerRoot, cwd string, environment map[string]string, harness core.HarnessKind, relay *RelayCell, dispatchWake *dispatchWakeChannel) (*UtilMCPShutdownGuard, error) {
	return utilMCPStartService(workerRoot, cwd, environment, harness, false, nil, relay, dispatchWake)
}

func TestUtilMcpMonitorUtf8ChunksPreserveIncompleteTail(t *testing.T) {
	emoji := []byte("😀")
	batch := append([]byte("prefix "), emoji[:2]...)
	first, ok := utilMCPTakeUTF8Chunk(&batch, false)
	if !ok || first != "prefix " {
		t.Fatalf("%q", first)
	}
	if _, ok := utilMCPTakeUTF8Chunk(&batch, false); ok {
		t.Fatal("an incomplete tail was taken")
	}
	batch = append(batch, emoji[2:]...)
	if rest, ok := utilMCPTakeUTF8Chunk(&batch, false); !ok || first+rest != "prefix 😀" {
		t.Fatalf("%q", rest)
	}
	batch = append(batch, 0xff, 0xf0, 0x9f)
	if chunk, ok := utilMCPTakeUTF8Chunk(&batch, false); !ok || chunk != "\uFFFD" {
		t.Fatalf("%q", chunk)
	}
	batch = append(batch, 0x98, 0x80)
	if chunk, ok := utilMCPTakeUTF8Chunk(&batch, true); !ok || chunk != "😀" {
		t.Fatalf("%q", chunk)
	}
}

func utilMCPTestRPC(t *testing.T, path, tool string, arguments any) map[string]any {
	t.Helper()
	stream, err := core.ConnectLocalStream(path)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	body, err := json.Marshal(map[string]any{"tool": tool, "arguments": arguments})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write(append(body, '\n')); err != nil {
		t.Fatal(err)
	}
	if err := stream.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stream).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := json.Unmarshal([]byte(line), &reply); err != nil {
		t.Fatal(err)
	}
	if reply["ok"] != true {
		t.Fatalf("%v", reply)
	}
	result, _ := reply["result"].(map[string]any)
	return result
}

func utilMCPTestEnvironment() map[string]string {
	environment := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			environment[key] = value
		}
	}
	return environment
}

func utilMCPTestService(t *testing.T, root string, relay *RelayCell, wake *dispatchWakeChannel) *UtilMCPShutdownGuard {
	t.Helper()
	guard, err := startUtilMCPService(root, root, utilMCPTestEnvironment(), core.HarnessKindCodex, relay, wake)
	if err != nil {
		t.Fatal(err)
	}
	return guard
}

func utilMCPTestRelay(t *testing.T, root string) *RelayCell {
	t.Helper()
	relay, err := openRelay(t, root, "test-session", "test")
	if err != nil {
		t.Fatal(err)
	}
	return NewRelayCell(relay)
}

func TestUtilMcpControllerReconcilesHarnessAndEnvironment(t *testing.T) {
	root := core.ShortTempDir(t)
	controller := newUtilMCPController(root, root, utilMCPTestRelay(t, root), newDispatchWakeChannel())
	guard := &utilMCPControllerGuard{controller: controller}
	reconcile := func(harness core.HarnessKind, environment map[string]string) {
		t.Helper()
		if err := controller.reconcile(harness, environment, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(core.HarnessKindCodex, utilMCPTestEnvironment())
	controller.mu.Lock()
	running := controller.service.service
	controller.mu.Unlock()
	if _, err := running.call(context.Background(), context.Background(), core.UtilMcpRpcRequest{
		Tool:      "gh_subscribe",
		Arguments: json.RawMessage(`{"target":"#42"}`),
	}); err == nil || !strings.Contains(err.Error(), "not enabled") {
		t.Fatalf("a launch without the gate subscribed: %v", err)
	}
	path := filepath.Join(root, UtilMCPSocket)
	utilMCPTestRPC(t, path, "monitor_list", map[string]any{})
	reconcile(core.HarnessKindMuse, map[string]string{"MARKER": "updated"})
	controller.mu.Lock()
	service := controller.service.service
	controller.mu.Unlock()
	service.runtimeMu.Lock()
	harness := service.capabilities.harness
	service.runtimeMu.Unlock()
	if harness != core.HarnessKindMuse || service.environmentSnapshot()["MARKER"] != "updated" {
		t.Fatal("the running service was not updated")
	}
	guard.Shutdown()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the socket stayed: %v", err)
	}
}

func utilMCPTestScheduledWakes(relay *RelayCell) []core.ScheduledWake {
	return RelayReadValue(relay, func(r *DurableRelay) []core.ScheduledWake {
		return slices.Clone(r.snapshot.ScheduledWakes)
	})
}

func TestUtilMcpCronFirstMatchAfterExpiry(t *testing.T) {
	root := t.TempDir()
	relay := utilMCPTestRelay(t, root)
	defer relay.Close()
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()

	date := time.Now().AddDate(0, 0, 14)
	cron := fmt.Sprintf("0 0 %d %d *", date.Day(), date.Month())
	args := jsonvalue.Object{{Key: "cron", Value: cron}, {Key: "prompt", Value: "later"}}
	if _, err := utilMCPCronCreate(guard.service, args); err == nil || !strings.Contains(err.Error(), "7 days") || !strings.Contains(err.Error(), "recurring=false") {
		t.Fatalf("expected actionable recurring expiry error, got %v", err)
	}
	if jobs := utilMCPTestScheduledWakes(relay); len(jobs) != 0 {
		t.Fatalf("rejected cron persisted: %+v", jobs)
	}
	args = append(args, jsonvalue.Member{Key: "recurring", Value: false})
	if _, err := utilMCPCronCreate(guard.service, args); err != nil {
		t.Fatal(err)
	}
	if jobs := utilMCPTestScheduledWakes(relay); len(jobs) != 1 || jobs[0].Recurring || jobs[0].ExpiresAtMs != nil {
		t.Fatalf("expected one non-expiring one-shot cron, got %+v", jobs)
	}
}

func TestUtilMcpCronFiringAndDeletion(t *testing.T) {
	root := t.TempDir()
	relay := utilMCPTestRelay(t, root)
	wake := newDispatchWakeChannel()
	guard := utilMCPTestService(t, root, relay, wake)
	defer guard.Shutdown()
	// Keep the natural deadline away from the test while making each job due.
	cron := fmt.Sprintf("%d * * * *", time.Now().Add(30*time.Minute).Minute())
	for _, recurring := range []bool{false, true} {
		view, err := utilMCPCronCreate(guard.service, jsonvalue.Object{
			{Key: "cron", Value: cron}, {Key: "prompt", Value: "fire"}, {Key: "recurring", Value: recurring},
		})
		if err != nil {
			t.Fatal(err)
		}
		idValue, _ := view.(jsonvalue.Object).Get("id")
		id := idValue.(string)
		jobs := utilMCPTestScheduledWakes(relay)
		if len(jobs) != 1 || jobs[0].ID != id {
			t.Fatalf("expected only cron job %s, got %v", id, jobs)
		}
		job := jobs[0]
		if (job.ExpiresAtMs != nil) != recurring {
			t.Fatalf("expires %v for recurring %v", job.ExpiresAtMs, recurring)
		}
		job.NextFireAtMs = time.Now().UnixMilli() - 1
		if _, err := guard.service.changeSchedule(id, &job); err != nil {
			t.Fatal(err)
		}
		select {
		case <-wake.wakes:
		case <-time.After(2 * time.Second):
			t.Fatal("the job did not fire")
		}
		if recurring {
			jobs = utilMCPTestScheduledWakes(relay)
			if len(jobs) != 1 || jobs[0].ID != id || jobs[0].NextFireAtMs <= job.NextFireAtMs {
				t.Fatal("recurring job was not rescheduled after firing")
			}
			if _, err := utilMCPCronDelete(guard.service, id); err != nil {
				t.Fatal(err)
			}
		}
		remaining := len(utilMCPTestScheduledWakes(relay))
		if remaining != 0 {
			t.Fatalf("%d jobs remain", remaining)
		}
	}
}

func TestCronCalendarRules(t *testing.T) {
	next := func(expression string, at time.Time) time.Time {
		t.Helper()
		schedule, err := utilMCPCronParse(expression)
		if err != nil {
			t.Fatalf("%s: %v", expression, err)
		}
		next, err := utilMCPCronNext(schedule, at)
		if err != nil {
			t.Fatalf("%s: %v", expression, err)
		}
		return next
	}
	leap := next("0 0 29 2 *", time.Date(2025, 3, 1, 0, 0, 0, 0, time.Local))
	if year, month, day := leap.In(time.Local).Date(); year != 2028 || month != time.February || day != 29 {
		t.Fatalf("leap day: %v", leap)
	}
	at := time.Date(2026, 11, 25, 0, 0, 0, 0, time.Local)
	for _, dow := range []int{0, 7} {
		if weekday := next(fmt.Sprintf("0 0 1 * %d", dow), at).In(time.Local).Weekday(); weekday != time.Sunday {
			t.Fatalf("%d: %v", dow, weekday)
		}
	}
	for _, bad := range []string{"* * *", "* * * * * *", "* * * * * * *", "*/0 * * * *", "60 * * * *", "* * 0 * *", "* * * * 8"} {
		if _, err := utilMCPCronParse(bad); err == nil {
			t.Fatal(bad)
		}
	}
}

// Icon fonts put their glyphs at U+E000 and up. Page text holding those code
// points comes through the Markdown conversion unchanged, beside real `<`,
// `>` and `&` and the entity text `&amp;`.
func TestUtilMcpWebFetchMarkdownKeepsPrivateUseText(t *testing.T) {
	got, err := utilMCPHTMLToMarkdown("<p>&#xE001; icon glyph</p><p>\uE000a\uE002b\uE001\uE003 &lt;tag&gt; &amp;amp; x &gt; y</p>")
	if err != nil {
		t.Fatal(err)
	}
	if want := "\uE001 icon glyph\n\n\uE000a\uE002b\uE001\uE003 <tag> &amp; x > y"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestGhSubscribeTakesExactlyOneOfTargetAndQuery(t *testing.T) {
	root := t.TempDir()
	controller := newUtilMCPController(root, root, utilMCPTestRelay(t, root), newDispatchWakeChannel())
	guard := &utilMCPControllerGuard{controller: controller}
	defer guard.Shutdown()
	endpoint, err := SubagentEndpointOpen(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.reconcile(core.HarnessKindClaude, map[string]string{}, true, endpoint); err != nil {
		t.Fatal(err)
	}
	controller.mu.Lock()
	service := controller.service.service
	controller.mu.Unlock()
	for _, arguments := range []string{
		`{}`,
		`{"target": " ", "query": ""}`,
		`{"target": "#1", "query": "is:issue"}`,
	} {
		_, err := service.call(context.Background(), context.Background(), core.UtilMcpRpcRequest{
			Tool:      "gh_subscribe",
			Arguments: json.RawMessage(arguments),
		})
		if err == nil || err.Error() != "gh_subscribe needs exactly one of target or query" {
			t.Fatalf("%s: %v", arguments, err)
		}
	}
	_, err = service.call(context.Background(), context.Background(), core.UtilMcpRpcRequest{
		Tool:      "gh_unsubscribe",
		Arguments: json.RawMessage(`{}`),
	})
	if err == nil || !strings.Contains(err.Error(), "missing subscription_id") {
		t.Fatalf("%v", err)
	}
}

func TestUtilMcpRejectsOversizedScheduledWakes(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()
	s := guard.service
	schedule := func(prompt, reason string) error {
		_, err := s.schedule(jsonvalue.Object{
			{Key: "delay_seconds", Value: int64(3600)},
			{Key: "prompt", Value: prompt},
			{Key: "reason", Value: reason},
		}, time.Minute)
		return err
	}
	checkRejected := func(err error, advice string, want int) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), advice) {
			t.Fatalf("expected error containing %q, got %v", advice, err)
		}
		if pending := len(utilMCPTestScheduledWakes(relay)); pending != want {
			t.Fatalf("got %d scheduled wakes, want %d", pending, want)
		}
	}

	// Each byte expands to six bytes when encoded as JSON.
	oversized := strings.Repeat("\x00", core.RelayCommandByteBudget/6+1)
	const timerAdvice = "shorten the wakeup reason or prompt"
	checkRejected(schedule(oversized, "test"), timerAdvice, 0)
	_, err := utilMCPCronCreate(s, jsonvalue.Object{
		{Key: "cron", Value: "* * * * *"}, {Key: "prompt", Value: oversized},
	})
	checkRejected(err, "shorten the cron expression or prompt", 0)
	if err := schedule("fire", "test"); err != nil {
		t.Fatal(err)
	}
	timer := func() core.ScheduledWake {
		t.Helper()
		jobs := utilMCPTestScheduledWakes(relay)
		if len(jobs) != 1 || jobs[0].Cron != "" {
			t.Fatal("expected one requested wake")
		}
		return jobs[0]
	}
	original := timer()
	checkRejected(schedule("fire", oversized), timerAdvice, 1)
	if timer() != original {
		t.Fatal("rejected replacement disturbed the existing timer")
	}
}

func TestUtilMcpWakeBudgetBoundary(t *testing.T) {
	id := utilMCPID()
	// A full read can arrive when the batch is one byte short of flushing.
	batch := strings.Repeat("\x00", monitorFlushThreshold-1+monitorReadSize)
	for _, tc := range []struct {
		name   string
		format func(string) string
	}{
		{"timer", func(prompt string) string { return scheduledWakeText("test", prompt) }},
		{"cron", func(prompt string) string {
			return cronWakeText(core.ScheduledWake{ID: id, Cron: "* * * * *", Prompt: prompt, Recurring: true})
		}},
		{"monitor", func(description string) string { return monitorOutputPrefix(id, description) + batch }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Every removed ASCII x saves exactly one serialized byte.
			input := strings.Repeat("x", core.RelayCommandByteBudget)
			err := validateUtilityWake(tc.format(input))
			var exceeded *core.RelayBudgetExceeded
			if !errors.As(err, &exceeded) {
				t.Fatalf("expected relay budget error, got %v", err)
			}
			n := len(input) - (exceeded.Size - exceeded.Budget)
			text := tc.format(input[:n])
			if err := validateUtilityWake(text); err != nil {
				t.Fatal(err)
			}
			if err := validateUtilityWake(tc.format(input[:n+1])); !errors.As(err, &exceeded) {
				t.Fatalf("expected budget error one byte over limit, got %v", err)
			}
			relay, err := openRelay(t, t.TempDir(), "test-session", "test")
			if err != nil {
				t.Fatal(err)
			}
			if err := relay.DeliverAgentWake(core.UtilMCPServer, "test-"+id, text); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUtilMcpScheduledWakeRetries(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	log := newRuntimeRelayCapturedLog()
	defer testSupportUseSlog(slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})))()

	prompt := strings.Repeat("x", core.RelayMailboxByteBudget/2)
	var retry scheduledWakeRetry
	deliver := func() bool {
		key := "wakeup-" + utilMCPID()
		err := RelayWriteValue(relay, func(r *DurableRelay) error {
			return r.DeliverAgentWake(core.UtilMCPServer, key, prompt)
		})
		return retry.result(key, err, time.Now())
	}
	op := "move"
	relay.Write(func(r *DurableRelay) { r.setQuiescedOperation(&op) })
	for range 2 {
		if deliver() {
			t.Fatal("wake accepted while quiesced")
		}
	}
	relay.Write(func(r *DurableRelay) {
		r.setQuiescedOperation(nil)
		barrier := "checkpoint"
		r.snapshot.CheckpointBarrier = &barrier
	})
	if deliver() {
		t.Fatal("wake accepted during checkpoint")
	}
	relay.Write(func(r *DurableRelay) { r.snapshot.CheckpointBarrier = nil })
	if !deliver() {
		t.Fatal("wake still refused after checkpoint")
	}
	// The first wake still occupies half the mailbox.
	for range 2 {
		if deliver() {
			t.Fatal("wake accepted into full mailbox")
		}
	}
	relay.Write(func(r *DurableRelay) { r.snapshot.PendingMailboxEvents = nil })
	if !deliver() {
		t.Fatal("wake still refused after mailbox drained")
	}
	got, _ := log.current()
	if utilityWakeLevels(got) != "DEBUG DEBUG DEBUG WARN DEBUG INFO" || !strings.Contains(got, "mailbox is full") {
		t.Fatalf("expected quiet Move and checkpoint waits, then full mailbox retries and recovery, got %s", got)
	}
}

func TestUtilMcpScheduledWakeRetriesPerJob(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	log := newRuntimeRelayCapturedLog()
	defer testSupportUseSlog(slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})))()

	prompt := strings.Repeat("x", core.RelayMailboxByteBudget/2)
	if err := RelayWriteValue(relay, func(r *DurableRelay) error {
		return r.DeliverAgentWake(core.UtilMCPServer, "seed", prompt)
	}); err != nil {
		t.Fatal(err)
	}
	// Both are due on startup, but only the second fits beside the seed.
	relay.Write(func(r *DurableRelay) {
		r.snapshot.ScheduledWakes = []core.ScheduledWake{
			{ID: "large", Cron: "* * * * *", Prompt: prompt, NextFireAtMs: 1},
			{ID: "small", Cron: "* * * * *", Prompt: "ok", NextFireAtMs: 1},
		}
	})
	guard := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
	defer guard.Shutdown()
	timeout := time.After(10 * time.Second)
	for {
		got, changed := log.current()
		if strings.Count(got, "key=large") >= 2 {
			if jobs := utilMCPTestScheduledWakes(relay); len(jobs) != 1 || jobs[0].ID != "large" {
				t.Fatal("only the large wake should remain pending")
			}
			if utilityWakeLevels(got) != "WARN DEBUG" || !strings.Contains(got, "mailbox is full") {
				t.Fatalf("expected only the large wake to log a warning and a quiet retry, got %s", got)
			}
			return
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("waiting for large wake retry, got %s", got)
		}
	}
}

func TestUtilMcpScheduledWakeRetryDoesNotDelayEarlierJob(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	prompt := strings.Repeat("x", core.RelayMailboxByteBudget/2)
	if err := RelayWriteValue(relay, func(r *DurableRelay) error {
		return r.DeliverAgentWake(core.UtilMCPServer, "seed", prompt)
	}); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(10, 0)
	now := start
	fireAt := now.Add(150 * time.Millisecond).UnixMilli()
	expiresAt := now.Add(500 * time.Millisecond).UnixMilli()
	// large fails immediately on mailbox space; small becomes due and expires
	// before large's one-second retry interval elapses.
	relay.Write(func(r *DurableRelay) {
		r.snapshot.ScheduledWakes = []core.ScheduledWake{
			{ID: "large", Cron: "* * * * *", Prompt: prompt, NextFireAtMs: 1},
			{ID: "small", Cron: "* * * * *", Prompt: "deliver before expiry", NextFireAtMs: fireAt, ExpiresAtMs: &expiresAt},
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deadlines := []time.Time{time.UnixMilli(1), time.UnixMilli(fireAt), start.Add(time.Second)}
	service := utilMCPService{
		ctx: ctx, relay: relay, dispatch: newDispatchWakeChannel(),
		now: func() time.Time { return now },
		waitTimer: func(deadline time.Time) (<-chan time.Time, func()) {
			if !deadline.Equal(deadlines[0]) {
				t.Fatalf("scheduler deadline = %v, want %v", deadline, deadlines[0])
			}
			deadlines = deadlines[1:]
			if len(deadlines) == 0 {
				// The next timer is large's retry. Stop before it fires.
				cancel()
				return nil, func() {}
			}
			if deadline.After(now) {
				now = deadline
			}
			tick := make(chan time.Time, 1)
			tick <- now
			return tick, func() {}
		},
	}
	service.runScheduledWakes()
	if len(deadlines) != 0 {
		t.Fatalf("missing deadlines %v", deadlines)
	}
	if jobs := utilMCPTestScheduledWakes(relay); len(jobs) != 1 || jobs[0].ID != "large" {
		t.Fatal("only large should remain in backoff")
	}
	wantKey := fmt.Sprintf("small-%d", fireAt)
	if !RelayReadValue(relay, func(r *DurableRelay) bool {
		return slices.ContainsFunc(r.snapshot.PendingMailboxEvents, func(event core.MailboxEvent) bool { return event.Key == wantKey })
	}) {
		t.Fatal("small wake was not delivered during large wake retry backoff")
	}
}

func utilityWakeLevels(got string) string {
	var levels []string
	for line := range strings.Lines(got) {
		if strings.Contains(line, "utility wake") {
			_, level, _ := strings.Cut(line, "level=")
			levels = append(levels, strings.Fields(level)[0])
		}
	}
	return strings.Join(levels, " ")
}

func utilMCPBlockMonitorLookup(t *testing.T, root string) (*UtilMCPShutdownGuard, func()) {
	t.Helper()
	guard := utilMCPTestService(t, root, utilMCPTestRelay(t, root), newDispatchWakeChannel())
	t.Cleanup(guard.Shutdown)
	gate := &utilMCPMonitorGate{reached: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(gate.release) })
	guard.service.monitorBeforeResolveMu.Lock()
	guard.service.monitorBeforeResolve = gate
	guard.service.monitorBeforeResolveMu.Unlock()
	return guard, func() {
		t.Helper()
		select {
		case <-gate.reached:
		case <-time.After(10 * time.Second):
			t.Fatal("monitor did not reach shell lookup")
		}
	}
}

func TestUtilMcpMonitorShutdownDuringShellLookup(t *testing.T) {
	root := core.ShortTempDir(t)
	guard, waitForLookup := utilMCPBlockMonitorLookup(t, root)
	client, err := core.ConnectLocalStream(filepath.Join(root, UtilMCPSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Write([]byte(`{"tool":"monitor","arguments":{"description":"blocked","command":"true"}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	waitForLookup()
	done := make(chan struct{})
	go func() {
		guard.Shutdown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited for monitor shell lookup")
	}
}

func TestUtilMcpMonitorCallerCancellationDuringShellLookup(t *testing.T) {
	guard, waitForLookup := utilMCPBlockMonitorLookup(t, core.ShortTempDir(t))
	ctx, cancel := context.WithCancel(guard.service.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := utilMCPMonitorStart(ctx, guard.service, jsonvalue.Object{
			{Key: "description", Value: "blocked"}, {Key: "command", Value: "true"},
		})
		done <- err
	}()
	waitForLookup()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("monitor start returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled caller waited for monitor shell lookup")
	}
}
