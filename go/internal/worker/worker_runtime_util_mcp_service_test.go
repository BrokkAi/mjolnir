package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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

func TestUtilMcpCronFiringAndDeletion(t *testing.T) {
	root := t.TempDir()
	relay, err := openRelay(t, root, "cron-test", "test")
	if err != nil {
		t.Fatal(err)
	}
	wake := newDispatchWakeChannel()
	guard := utilMCPTestService(t, root, NewRelayCell(relay), wake)
	defer guard.Shutdown()
	for _, recurring := range []bool{false, true} {
		view, err := utilMCPCronCreate(guard.service, jsonvalue.Object{
			{Key: "cron", Value: "* * * * *"}, {Key: "prompt", Value: "fire"}, {Key: "recurring", Value: recurring},
		})
		if err != nil {
			t.Fatal(err)
		}
		idValue, _ := view.(jsonvalue.Object).Get("id")
		id := idValue.(string)
		guard.service.jobsMu.Lock()
		job := guard.service.jobs[id]
		if (job.ExpiresAtMs != nil) != recurring {
			t.Fatalf("expires %v for recurring %v", job.ExpiresAtMs, recurring)
		}
		job.task()
		job.NextFireAtMs = time.Now().UnixMilli() - 1
		job.task, err = utilMCPCronArm(guard.service, id)
		guard.service.jobsMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-wake.wakes:
		case <-time.After(2 * time.Second):
			t.Fatal("the job did not fire")
		}
		if recurring {
			guard.service.jobsMu.Lock()
			_, kept := guard.service.jobs[id]
			guard.service.jobsMu.Unlock()
			if !kept {
				t.Fatal("a recurring job was dropped after firing")
			}
			if _, err := utilMCPCronDelete(guard.service, id); err != nil {
				t.Fatal(err)
			}
		}
		// The wake is delivered under jobsMu, and the job is removed in the
		// same hold, so the map is empty as soon as the lock is free.
		guard.service.jobsMu.Lock()
		remaining := len(guard.service.jobs)
		guard.service.jobsMu.Unlock()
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

func TestUtilMcpOversizedScheduledWakeStops(t *testing.T) {
	for _, kind := range []string{"timer", "cron"} {
		t.Run(kind, func(t *testing.T) {
			root := core.ShortTempDir(t)
			relay := utilMCPTestRelay(t, root)
			wake := newDispatchWakeChannel()
			log := newRuntimeRelayCapturedLog()
			defer testSupportUseSlog(slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})))()
			guard := utilMCPTestService(t, root, relay, wake)
			defer guard.Shutdown()
			s := guard.service
			prompt := strings.Repeat("x", core.RelayCommandByteBudget)
			if kind == "cron" {
				id := utilMCPID()
				s.jobsMu.Lock()
				task, err := utilMCPCronArm(s, id)
				if err == nil {
					s.jobs[id] = &utilMCPJob{ID: id, Cron: "* * * * *", Prompt: prompt, Recurring: true, NextFireAtMs: time.Now().UnixMilli() - 1, task: task}
				}
				s.jobsMu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
			} else if _, err := s.schedule(jsonvalue.Object{
				{Key: "delay_seconds", Value: int64(60)},
				{Key: "prompt", Value: prompt},
				{Key: "reason", Value: "test"},
			}, 0); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				s.supervisors.Wait()
				close(done)
			}()
			select {
			case <-time.After(ioTimeout):
				got, _ := log.current()
				t.Fatalf("scheduler retained oversized wake: %s", got)
			case <-done:
			}
			got, _ := log.current()
			if utilityWakeLevels(got) != "ERROR" {
				t.Fatalf("expected one permanent failure: %s", got)
			}
			if pending := RelayWriteValue(relay, func(r *DurableRelay) int { return r.scheduledWakes }); pending != 0 {
				t.Fatalf("%d scheduled wakes still owned", pending)
			}
			s.jobsMu.Lock()
			jobs := len(s.jobs)
			s.jobsMu.Unlock()
			if jobs != 0 {
				t.Fatalf("%d cron jobs still registered", jobs)
			}
			select {
			case <-wake.wakes:
				t.Fatal("oversized wake signaled dispatch")
			default:
			}
		})
	}
}

func TestUtilMcpScheduledWakeRetries(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	wake := newDispatchWakeChannel()
	guard := utilMCPTestService(t, root, relay, wake)
	defer guard.Shutdown()

	log := newRuntimeRelayCapturedLog()
	defer testSupportUseSlog(slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug})))()

	prompt := strings.Repeat("x", core.RelayMailboxByteBudget/2)
	retry := scheduledWakeRetry{interval: time.Second}
	deliver := func() scheduledWakeOutcome {
		return retry.deliver(guard.service, "wakeup-"+utilMCPID(), prompt)
	}
	op := "move"
	relay.Write(func(r *DurableRelay) { r.setQuiescedOperation(&op) })
	for range 2 {
		if deliver() != wakeRetry {
			t.Fatal("wake accepted while quiesced")
		}
	}
	relay.Write(func(r *DurableRelay) {
		r.setQuiescedOperation(nil)
		barrier := "checkpoint"
		r.snapshot.CheckpointBarrier = &barrier
	})
	if deliver() != wakeRetry {
		t.Fatal("wake accepted during checkpoint")
	}
	relay.Write(func(r *DurableRelay) { r.snapshot.CheckpointBarrier = nil })
	if deliver() != wakeDelivered {
		t.Fatal("wake still refused after checkpoint")
	}
	select {
	case <-wake.wakes:
	default:
		t.Fatal("accepted wake did not signal dispatch")
	}
	// The first wake still occupies half the mailbox.
	for range 2 {
		if deliver() != wakeRetry {
			t.Fatal("wake accepted into full mailbox")
		}
	}
	relay.Write(func(r *DurableRelay) { r.snapshot.PendingMailboxEvents = nil })
	if deliver() != wakeDelivered {
		t.Fatal("wake still refused after mailbox drained")
	}
	got, _ := log.current()
	if utilityWakeLevels(got) != "WARN DEBUG DEBUG INFO WARN DEBUG INFO" || !strings.Contains(got, "mailbox is full") {
		t.Fatalf("expected retries and recovery for checkpoint and full mailbox, got %s", got)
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
