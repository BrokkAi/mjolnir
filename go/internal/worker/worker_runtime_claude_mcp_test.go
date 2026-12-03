// Port of the tests in mj-worker/src/worker_runtime/claude_mcp/mod.rs,
// cron.rs, monitor.rs and web_fetch.rs.

//go:build unix

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// startClaudeMCPService starts a service for a test (Rust's test-only
// start_claude_mcp_service).
func startClaudeMCPService(workerRoot, cwd string, environment map[string]string, harness core.HarnessKind, relay *RelayCell, dispatchWake *dispatchWakeChannel) (*ClaudeMCPShutdownGuard, error) {
	return claudeMCPStartService(workerRoot, cwd, environment, harness, relay, dispatchWake)
}

func TestClaudeMcpMonitorUtf8ChunksPreserveIncompleteTail(t *testing.T) {
	emoji := []byte("😀")
	batch := append([]byte("prefix "), emoji[:2]...)
	first, ok := claudeMCPTakeUTF8Chunk(&batch, false)
	if !ok || first != "prefix " {
		t.Fatalf("%q", first)
	}
	if _, ok := claudeMCPTakeUTF8Chunk(&batch, false); ok {
		t.Fatal("an incomplete tail was taken")
	}
	batch = append(batch, emoji[2:]...)
	if rest, ok := claudeMCPTakeUTF8Chunk(&batch, false); !ok || first+rest != "prefix 😀" {
		t.Fatalf("%q", rest)
	}
	batch = append(batch, 0xff, 0xf0, 0x9f)
	if chunk, ok := claudeMCPTakeUTF8Chunk(&batch, false); !ok || chunk != "\uFFFD" {
		t.Fatalf("%q", chunk)
	}
	batch = append(batch, 0x98, 0x80)
	if chunk, ok := claudeMCPTakeUTF8Chunk(&batch, true); !ok || chunk != "😀" {
		t.Fatalf("%q", chunk)
	}
}

func claudeMCPTestRPC(t *testing.T, path, tool string, arguments any) map[string]any {
	t.Helper()
	stream, err := net.Dial("unix", path)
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

func claudeMCPTestEnvironment() map[string]string {
	environment := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			environment[key] = value
		}
	}
	return environment
}

func claudeMCPTestService(t *testing.T, root string, relay *RelayCell, wake *dispatchWakeChannel) *ClaudeMCPShutdownGuard {
	t.Helper()
	guard, err := startClaudeMCPService(root, root, claudeMCPTestEnvironment(), core.HarnessKindCodex, relay, wake)
	if err != nil {
		t.Fatal(err)
	}
	return guard
}

func claudeMCPTestRelay(t *testing.T, root string) *RelayCell {
	t.Helper()
	relay, err := DurableRelayOpen(root, "test-session", "test")
	if err != nil {
		t.Fatal(err)
	}
	return NewRelayCell(relay)
}

func claudeMCPTestWaitGone(t *testing.T, guard *ClaudeMCPShutdownGuard, id string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		guard.service.monitorsMu.Lock()
		_, running := guard.service.monitors[id]
		guard.service.monitorsMu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("monitor %s still running", id)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClaudeMcpControllerReconcilesHarnessAndEnvironment(t *testing.T) {
	root := t.TempDir()
	controller := newClaudeMCPController(root, root, claudeMCPTestRelay(t, root), newDispatchWakeChannel())
	guard := &claudeMCPControllerGuard{controller: controller}
	reconcile := func(harness core.HarnessKind, environment map[string]string) bool {
		t.Helper()
		active, err := controller.reconcile(harness, environment)
		if err != nil {
			t.Fatal(err)
		}
		return active
	}
	if reconcile(core.HarnessKindClaude, map[string]string{}) {
		t.Fatal("Claude got the utility service")
	}
	if !reconcile(core.HarnessKindCodex, claudeMCPTestEnvironment()) {
		t.Fatal("Codex got no utility service")
	}
	path := filepath.Join(root, ClaudeMCPSocket)
	claudeMCPTestRPC(t, path, "monitor_list", map[string]any{})
	if !reconcile(core.HarnessKindMuse, map[string]string{"MARKER": "updated"}) {
		t.Fatal("Muse got no utility service")
	}
	controller.mu.Lock()
	service := controller.service.service
	controller.mu.Unlock()
	if service.currentHarness() != core.HarnessKindMuse || service.environmentSnapshot()["MARKER"] != "updated" {
		t.Fatal("the running service was not updated")
	}
	if reconcile(core.HarnessKindClaude, map[string]string{}) {
		t.Fatal("Claude got the utility service")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the socket stayed: %v", err)
	}
	if !reconcile(core.HarnessKindCodex, claudeMCPTestEnvironment()) {
		t.Fatal("Codex got no utility service")
	}
	guard.Shutdown()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the socket stayed: %v", err)
	}
}

func TestClaudeMcpSocketTimersSessionCronAndMonitorPipes(t *testing.T) {
	root := t.TempDir()
	relay := claudeMCPTestRelay(t, root)
	wake := newDispatchWakeChannel()
	guard := claudeMCPTestService(t, root, relay, wake)
	path := filepath.Join(root, ClaudeMCPSocket)
	claudeMCPTestRPC(t, path, "cron_create", map[string]any{"cron": "0 0 29 2 *", "prompt": "leap"})
	observed := relay.Lock()
	ordinal, digest := observed.LatestOrdinal(), observed.LatestDigest()
	observed.Unlock()
	if _, err := guard.service.schedule(jsonvalue.Object{{Key: "delay_seconds", Value: int64(60)}, {Key: "prompt", Value: "replaced"}, {Key: "reason", Value: "test"}}, 30*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if _, err := guard.service.schedule(jsonvalue.Object{{Key: "delay_seconds", Value: int64(60)}, {Key: "prompt", Value: "kept"}, {Key: "reason", Value: "test"}}, 5*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake.wakes:
	case <-time.After(2 * time.Second):
		t.Fatal("no dispatch wake")
	}
	reader := relay.Lock()
	events, err := reader.EventsAfter(ordinal, digest)
	reader.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	if !strings.Contains(text, "kept") || strings.Contains(text, "replaced") || !strings.Contains(text, `"wake":true`) {
		t.Fatal(text)
	}
	claudeMCPTestRPC(t, path, "schedule_wakeup", map[string]any{"stop": true})
	if jobs := claudeMCPTestRPC(t, path, "cron_list", map[string]any{})["jobs"].([]any); len(jobs) != 1 {
		t.Fatalf("%v", jobs)
	}
	monitor := claudeMCPTestRPC(t, path, "monitor", map[string]any{"description": "pipes", "command": "head -c 131072 /dev/zero & head -c 131072 /dev/zero >&2; wait"})
	claudeMCPTestWaitGone(t, guard, monitor["task_id"].(string), 10*time.Second)
	guard.Shutdown()

	guard = claudeMCPTestService(t, root, relay, wake)
	defer guard.Shutdown()
	if jobs := claudeMCPTestRPC(t, path, "cron_list", map[string]any{})["jobs"].([]any); len(jobs) != 0 {
		t.Fatalf("session cron jobs outlived their service: %v", jobs)
	}
	timed := claudeMCPTestRPC(t, path, "monitor", map[string]any{"description": "timeout", "command": "sleep 30", "timeout_ms": 5})
	claudeMCPTestWaitGone(t, guard, timed["task_id"].(string), 3*time.Second)
}

func TestClaudeMcpCronFiringAndDeletion(t *testing.T) {
	root := t.TempDir()
	relay, err := DurableRelayOpen(root, "cron-test", "test")
	if err != nil {
		t.Fatal(err)
	}
	wake := newDispatchWakeChannel()
	guard := claudeMCPTestService(t, root, NewRelayCell(relay), wake)
	defer guard.Shutdown()
	for _, recurring := range []bool{false, true} {
		view, err := claudeMCPCronCreate(guard.service, jsonvalue.Object{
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
		job.task = claudeMCPCronArm(guard.service, id)
		guard.service.jobsMu.Unlock()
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
			if _, err := claudeMCPCronDelete(guard.service, id); err != nil {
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
		schedule, err := claudeMCPCronParse(expression)
		if err != nil {
			t.Fatalf("%s: %v", expression, err)
		}
		next, err := claudeMCPCronNext(schedule, at)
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
		if _, err := claudeMCPCronParse(bad); err == nil {
			t.Fatal(bad)
		}
	}
}

// Icon fonts put their glyphs at U+E000 and up. Page text holding those code
// points comes through the Markdown conversion unchanged, beside real `<`,
// `>` and `&` and the entity text `&amp;`.
func TestClaudeMcpWebFetchMarkdownKeepsPrivateUseText(t *testing.T) {
	got, err := claudeMCPHTMLToMarkdown("<p>&#xE001; icon glyph</p><p>\uE000a\uE002b\uE001\uE003 &lt;tag&gt; &amp;amp; x &gt; y</p>")
	if err != nil {
		t.Fatal(err)
	}
	if want := "\uE001 icon glyph\n\n\uE000a\uE002b\uE001\uE003 <tag> &amp; x > y"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestClaudeMcpMonitorStopDrainsEscapedDescendantPipes(t *testing.T) {
	root := t.TempDir()
	guard := claudeMCPTestService(t, root, claudeMCPTestRelay(t, root), newDispatchWakeChannel())
	defer guard.Shutdown()
	result, err := claudeMCPMonitorStart(guard.service, jsonvalue.Object{
		{Key: "description", Value: "escaped pipes"},
		{Key: "command", Value: `python3 -c 'import os,time; os.setsid(); open("escaped.pid","w").write(str(os.getpid())); time.sleep(30)' & wait`},
		{Key: "persistent", Value: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := 0
	for deadline := time.Now().Add(3 * time.Second); pid == 0; {
		if text, err := os.ReadFile(filepath.Join(root, "escaped.pid")); err == nil {
			if parsed, err := strconv.Atoi(string(text)); err == nil {
				pid = parsed
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no escaped pid")
		}
		time.Sleep(5 * time.Millisecond)
	}
	id, _ := result.(jsonvalue.Object).Get("task_id")
	stopped := make(chan error, 1)
	go func() {
		_, err := claudeMCPMonitorStop(context.Background(), guard.service, id.(string))
		stopped <- err
	}()
	var stopErr error
	timedOut := false
	select {
	case stopErr = <-stopped:
	case <-time.After(2 * time.Second):
		timedOut = true
	}
	// The escaped session is intentionally outside the monitor's process
	// group.
	syscall.Kill(pid, syscall.SIGKILL)
	if timedOut {
		t.Fatal("monitor_stop waited on the escaped descendant's pipes")
	}
	if stopErr != nil {
		t.Fatal(stopErr)
	}
}

func TestClaudeMcpMonitorStopAndDropKillDescendants(t *testing.T) {
	for mode := range 3 {
		root := t.TempDir()
		guard := claudeMCPTestService(t, root, claudeMCPTestRelay(t, root), newDispatchWakeChannel())
		command := "sleep 30 & echo $! > descendant.pid; wait"
		if mode == 2 {
			command = "sleep 30 & echo $! > descendant.pid"
		}
		result, err := claudeMCPMonitorStart(guard.service, jsonvalue.Object{
			{Key: "description", Value: "descendant"},
			{Key: "command", Value: command},
			{Key: "persistent", Value: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, "descendant.pid")
		pid := 0
		for deadline := time.Now().Add(3 * time.Second); pid == 0; {
			if text, err := os.ReadFile(file); err == nil {
				if parsed, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil {
					pid = parsed
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("no descendant pid")
			}
			time.Sleep(5 * time.Millisecond)
		}
		id, _ := result.(jsonvalue.Object).Get("task_id")
		if mode == 0 {
			if _, err := claudeMCPMonitorStop(context.Background(), guard.service, id.(string)); err != nil {
				t.Fatal(err)
			}
		}
		if mode == 2 {
			// The shell exits on its own; its group goes with it.
			claudeMCPTestWaitGone(t, guard, id.(string), 3*time.Second)
		}
		guard.Shutdown()
		for deadline := time.Now().Add(3 * time.Second); ; {
			dead := syscall.Kill(pid, 0) != nil
			// Linux may retain an orphan zombie until PID 1 reaps it: it is
			// no longer running.
			zombie := false
			if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
				fields := strings.Fields(string(stat))
				zombie = len(fields) > 2 && fields[2] == "Z"
			}
			if dead || zombie {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("descendant %d survived", pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// Shutdown returns only after every monitor has killed and reaped its
// process group, so a worker that exits right after leaves no persistent
// monitor running (Rust kills the group when the runtime drops the task).
func TestClaudeMcpShutdownJoinsPersistentMonitorProcessGroups(t *testing.T) {
	root := t.TempDir()
	guard := claudeMCPTestService(t, root, claudeMCPTestRelay(t, root), newDispatchWakeChannel())
	defer guard.Shutdown()
	if _, err := claudeMCPMonitorStart(guard.service, jsonvalue.Object{
		{Key: "description", Value: "persistent"},
		{Key: "command", Value: "echo $$ > leader.pid; exec tail -f /dev/null"},
		{Key: "persistent", Value: true},
	}); err != nil {
		t.Fatal(err)
	}
	group := 0
	for deadline := time.Now().Add(3 * time.Second); group == 0; {
		if text, err := os.ReadFile(filepath.Join(root, "leader.pid")); err == nil {
			if parsed, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil {
				group = parsed
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("no monitor pid")
		}
		time.Sleep(5 * time.Millisecond)
	}
	guard.Shutdown()
	if err := syscall.Kill(-group, 0); err != syscall.ESRCH {
		syscall.Kill(-group, syscall.SIGKILL)
		t.Fatalf("the monitor's process group %d outlived Shutdown: %v", group, err)
	}
}

func TestClaudeMcpHttpRedirectHtmlUnicodePaging(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address := listener.Addr().String()
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			for n := range 5 {
				stream, err := listener.Accept()
				if err != nil {
					return err
				}
				request := make([]byte, 4096)
				if read, err := stream.Read(request); err != nil || read == 0 {
					return fmt.Errorf("read request: %v", err)
				}
				body := "<html><script src='ignored'></script><h1>hé😀</h1><p><a data-href='https://wrong.example' href='https://example.com'>link &amp; more</a><code>x</code></p><script>bad; if (a < b) { console.log(1); }</script><p>after x < y</p><a title=\"a > b\" href=\"/docs\">Docs</a></html>"
				reply := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
				if n == 0 {
					reply = fmt.Sprintf("HTTP/1.1 302 Found\r\nLocation: http://%s/final\r\nContent-Length: 0\r\n\r\n", address)
				}
				if _, err := stream.Write([]byte(reply)); err != nil {
					return err
				}
				stream.Close()
			}
			return nil
		}()
	}()
	result, err := claudeMCPWebFetch(context.Background(), jsonvalue.Object{
		{Key: "url", Value: "http://" + address + "/"}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(3)},
	})
	if err != nil {
		t.Fatal(err)
	}
	object := result.(jsonvalue.Object)
	content, _ := object.Get("content")
	next, _ := object.Get("next_offset")
	final, _ := object.Get("final_url")
	if content != "hé😀" || next != uint64(5) || !strings.HasSuffix(final.(string), "/final") {
		t.Fatalf("%v", object)
	}
	whole, err := claudeMCPWebFetch(context.Background(), jsonvalue.Object{{Key: "url", Value: "http://" + address + "/final"}})
	if err != nil {
		t.Fatal(err)
	}
	text, _ := whole.(jsonvalue.Object).Get("content")
	for _, wanted := range []string{"# hé😀", "[link & more](https://example.com)", "`x`", "[Docs](/docs \"a > b\")", "x < y"} {
		if !strings.Contains(text.(string), wanted) {
			t.Fatalf("%q lacks %q", text, wanted)
		}
	}
	if strings.Contains(text.(string), "bad") || strings.Contains(text.(string), "console.log") || !strings.Contains(text.(string), "after") ||
		strings.Contains(text.(string), `b" href=`) {
		t.Fatal(text)
	}
	plain, err := claudeMCPWebFetch(context.Background(), jsonvalue.Object{{Key: "url", Value: "http://" + address + "/final"}, {Key: "format", Value: "text"}})
	if err != nil {
		t.Fatal(err)
	}
	plainText, _ := plain.(jsonvalue.Object).Get("content")
	if p := plainText.(string); !strings.Contains(p, "hé😀") || !strings.Contains(p, "Docs") || !strings.Contains(p, "x < y") ||
		strings.Contains(p, "[Docs]") || strings.Contains(p, "console.log") {
		t.Fatalf("%q", p)
	}
	raw, err := claudeMCPWebFetch(context.Background(), jsonvalue.Object{{Key: "url", Value: "http://" + address + "/final"}, {Key: "format", Value: "raw"}})
	if err != nil {
		t.Fatal(err)
	}
	if rawText, _ := raw.(jsonvalue.Object).Get("content"); !strings.Contains(rawText.(string), "<script>bad;") {
		t.Fatalf("%q", rawText)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if _, err := claudeMCPWebFetch(context.Background(), jsonvalue.Object{{Key: "url", Value: "file:///etc/passwd"}}); err == nil {
		t.Fatal("a file URL was fetched")
	}
}
