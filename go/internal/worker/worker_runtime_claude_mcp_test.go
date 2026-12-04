// Port of the tests in mj-worker/src/worker_runtime/claude_mcp/mod.rs,
// cron.rs, monitor.rs and web_fetch.rs.

//go:build unix

package worker

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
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
	cache := newClaudeMCPFetchCache()
	result, err := claudeMCPWebFetch(context.Background(), cache, jsonvalue.Object{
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
	if _, ok := object.Get("notice"); ok {
		t.Fatalf("%v", object)
	}
	whole, err := claudeMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: "http://" + address + "/final"}})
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
	plain, err := claudeMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: "http://" + address + "/final"}, {Key: "format", Value: "text"}})
	if err != nil {
		t.Fatal(err)
	}
	plainText, _ := plain.(jsonvalue.Object).Get("content")
	if p := plainText.(string); !strings.Contains(p, "hé😀") || !strings.Contains(p, "Docs") || !strings.Contains(p, "x < y") ||
		strings.Contains(p, "[Docs]") || strings.Contains(p, "console.log") {
		t.Fatalf("%q", p)
	}
	raw, err := claudeMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: "http://" + address + "/final"}, {Key: "format", Value: "raw"}})
	if err != nil {
		t.Fatal(err)
	}
	if rawText, _ := raw.(jsonvalue.Object).Get("content"); !strings.Contains(rawText.(string), "<script>bad;") {
		t.Fatalf("%q", rawText)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if _, err := claudeMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: "file:///etc/passwd"}}); err == nil {
		t.Fatal("a file URL was fetched")
	}
}

// claudeMCPTestResponse is one canned answer: the status line and headers
// after "HTTP/1.1 ", and the body.
type claudeMCPTestResponse struct {
	headers string
	body    []byte
}

// claudeMCPTestServed is what claudeMCPTestServe saw: the lowercased
// requests, in order, or the error that ended the server.
type claudeMCPTestServed struct {
	requests []string
	err      error
}

// claudeMCPTestServe answers one request per response, in order, each on its
// own connection, and returns the URL and the channel that yields the
// requests it saw (Rust's test-only serve).
func claudeMCPTestServe(t *testing.T, responses []claudeMCPTestResponse) (string, <-chan claudeMCPTestServed) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	served := make(chan claudeMCPTestServed, 1)
	go func() {
		var requests []string
		for _, response := range responses {
			stream, err := listener.Accept()
			if err != nil {
				served <- claudeMCPTestServed{err: err}
				return
			}
			request := make([]byte, 4096)
			n, err := stream.Read(request)
			if err != nil {
				stream.Close()
				served <- claudeMCPTestServed{err: err}
				return
			}
			requests = append(requests, strings.ToLower(string(request[:n])))
			head := fmt.Sprintf("HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", response.headers, len(response.body))
			_, err = stream.Write(append([]byte(head), response.body...))
			stream.Close()
			if err != nil {
				served <- claudeMCPTestServed{err: err}
				return
			}
		}
		served <- claudeMCPTestServed{requests: requests}
	}()
	return "http://" + listener.Addr().String() + "/", served
}

func claudeMCPTestFinish(t *testing.T, served <-chan claudeMCPTestServed) []string {
	t.Helper()
	result := <-served
	if result.err != nil {
		t.Fatal(result.err)
	}
	return result.requests
}

func claudeMCPTestFetch(t *testing.T, cache *claudeMCPFetchCache, arguments jsonvalue.Object) jsonvalue.Object {
	t.Helper()
	result, err := claudeMCPWebFetch(context.Background(), cache, arguments)
	if err != nil {
		t.Fatal(err)
	}
	return result.(jsonvalue.Object)
}

func claudeMCPTestField(t *testing.T, object jsonvalue.Object, key string) any {
	t.Helper()
	value, ok := object.Get(key)
	if !ok {
		t.Fatalf("%v has no %q", object, key)
	}
	return value
}

// claudeMCPTestCacheEntries is the number of keys the cache holds.
func claudeMCPTestCacheEntries(cache *claudeMCPFetchCache) int {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return len(cache.state.entries)
}

func TestClaudeMcpHttpNegotiationAndDecoding(t *testing.T) {
	// Both compressed bodies decode to <html><h1>Compressed</h1></html>.
	gzipBody := []byte{
		31, 139, 8, 0, 0, 0, 0, 0, 2, 255, 179, 201, 40, 201, 205, 177, 179, 201, 48, 180, 115,
		206, 207, 45, 40, 74, 45, 46, 78, 77, 177, 209, 7, 114, 129, 4, 72, 6, 0, 186, 80, 81,
		108, 32, 0, 0, 0,
	}
	brotliBody := []byte{
		139, 15, 128, 60, 104, 116, 109, 108, 62, 60, 104, 49, 62, 67, 111, 109, 112, 114, 101,
		115, 115, 101, 100, 60, 47, 104, 49, 62, 60, 47, 104, 116, 109, 108, 62, 3,
	}
	// reqwest decodes the first gzip member or brotli stream and ignores what
	// follows it: trailing bytes are not an error, and a second member is not
	// read.
	var secondMember bytes.Buffer
	secondWriter := gzip.NewWriter(&secondMember)
	if _, err := secondWriter.Write([]byte("<html><h1>Second</h1></html>")); err != nil || secondWriter.Close() != nil {
		t.Fatal("compress the second member")
	}
	withTrailer := func(body []byte, trailer ...byte) []byte {
		return append(slices.Clone(body), trailer...)
	}
	markdown := []byte("<html Markdown remains unchanged")
	url, served := claudeMCPTestServe(t, []claudeMCPTestResponse{
		{"200 OK\r\nContent-Type: text/markdown", markdown},
		{"200 OK\r\nContent-Type: TEXT/HTML; charset=utf-8\r\nContent-Encoding: gzip", gzipBody},
		{"200 OK\r\nContent-Type: text/html\r\nContent-Encoding: br", brotliBody},
		{"200 OK\r\nContent-Type: TEXT/HTML; charset=utf-8\r\nContent-Encoding: gzip", withTrailer(gzipBody, 'j', 'u', 'n', 'k')},
		{"200 OK\r\nContent-Type: text/html\r\nContent-Encoding: br", withTrailer(brotliBody, 'j')},
		{"200 OK\r\nContent-Type: TEXT/HTML; charset=utf-8\r\nContent-Encoding: gzip", withTrailer(gzipBody, secondMember.Bytes()...)},
		{"200 OK\r\nContent-Type: text/plain", []byte("raw")},
	})
	cache := newClaudeMCPFetchCache()
	first := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}})
	if got := claudeMCPTestField(t, first, "content"); got != string(markdown) {
		t.Fatalf("%q", got)
	}
	for range 5 {
		result := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}})
		if content := claudeMCPTestField(t, result, "content").(string); !strings.Contains(content, "# Compressed") {
			t.Fatalf("%q", content)
		}
		if got := claudeMCPTestField(t, result, "bytes"); got != int64(32) {
			t.Fatalf("%v", got)
		}
	}
	claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "format", Value: "raw"}})
	requests := claudeMCPTestFinish(t, served)
	if len(requests) != 7 {
		t.Fatalf("%d requests", len(requests))
	}
	if !strings.Contains(requests[0], "accept: text/markdown, text/html;q=0.9") {
		t.Fatal(requests[0])
	}
	if !strings.Contains(requests[0], "accept-language: en-us,en;q=0.9") {
		t.Fatal(requests[0])
	}
	if !strings.Contains(requests[6], "accept: text/html, application/xhtml+xml") {
		t.Fatal(requests[6])
	}
	if strings.Contains(requests[6], "text/markdown") {
		t.Fatal(requests[6])
	}
}

func TestClaudeMcpHttpPaginationCacheRefreshAndEviction(t *testing.T) {
	response := claudeMCPTestResponse{"200 OK\r\nContent-Type: text/plain", []byte("abcdefghij")}
	url, served := claudeMCPTestServe(t, []claudeMCPTestResponse{response, response, response})
	cache := newClaudeMCPFetchCache()
	first := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(4)}})
	if got := claudeMCPTestField(t, first, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	second := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(4)}, {Key: "max_chars", Value: int64(4)}})
	if got := claudeMCPTestField(t, second, "content"); got != "efgh" {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestField(t, second, "cached"); got != true {
		t.Fatalf("%v", got)
	}
	last := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(8)}, {Key: "max_chars", Value: int64(4)}})
	if got := claudeMCPTestField(t, last, "cached"); got != true {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestField(t, last, "truncated"); got != false {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
	fresh := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(4)}})
	if got := claudeMCPTestField(t, fresh, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	refresh := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}})
	if got := claudeMCPTestField(t, refresh, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
	if got := len(claudeMCPTestFinish(t, served)); got != 3 {
		t.Fatalf("%d requests", got)
	}
}

func TestClaudeMcpHttpNoticesForStubsAndBlocks(t *testing.T) {
	cases := []struct{ status, body, expected string }{
		{
			"200 OK",
			"<html><meta property=\"og:title\" content=\"chat\"><body><a href=\"/\">Check out this chat</a></body></html>",
			"stub",
		},
		{
			"200 OK",
			"<html><div id=\"root\"></div><script src=\"app.js\"></script></html>",
			"shell",
		},
		{
			"200 OK",
			"<html><p>You need to enable JavaScript</p></html>",
			"JavaScript",
		},
		{"403 Forbidden", "forbidden", "blocked"},
		{"401 Unauthorized", "unauthorized", "authentication"},
		{"429 Too Many Requests", "slow down", "rate-limited"},
		{"503 Service Unavailable", "Just a moment", "challenge"},
	}
	responses := make([]claudeMCPTestResponse, 0, len(cases))
	for _, c := range cases {
		responses = append(responses, claudeMCPTestResponse{c.status + "\r\nContent-Type: text/html", []byte(c.body)})
	}
	url, served := claudeMCPTestServe(t, responses)
	cache := newClaudeMCPFetchCache()
	for _, c := range cases {
		result := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}})
		notice, ok := result.Get("notice")
		if !ok || !strings.Contains(notice.(string), c.expected) {
			t.Fatalf("%v", result)
		}
	}
	claudeMCPTestFinish(t, served)
}

func TestClaudeMcpHttpOlderFetchCannotReplaceNewerCache(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	url := "http://" + listener.Addr().String() + "/"
	firstAccepted := make(chan struct{})
	releaseOld := make(chan struct{})
	server := make(chan error, 1)
	go func() {
		server <- func() error {
			buffer := make([]byte, 4096)
			old, err := listener.Accept()
			if err != nil {
				return err
			}
			defer old.Close()
			if n, err := old.Read(buffer); err != nil || n == 0 {
				return fmt.Errorf("the old request was not read: %v", err)
			}
			close(firstAccepted)
			newer, err := listener.Accept()
			if err != nil {
				return err
			}
			defer newer.Close()
			if n, err := newer.Read(buffer); err != nil || n == 0 {
				return fmt.Errorf("the new request was not read: %v", err)
			}
			if _, err := newer.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 11\r\nConnection: close\r\n\r\nnew-content")); err != nil {
				return err
			}
			<-releaseOld
			_, err = old.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 3\r\nConnection: close\r\n\r\nold"))
			return err
		}()
	}()
	cache := newClaudeMCPFetchCache()
	oldResult := make(chan jsonvalue.Object, 1)
	go func() {
		result, err := claudeMCPWebFetch(context.Background(), cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(4)}})
		if err != nil {
			t.Error(err)
			close(oldResult)
			return
		}
		oldResult <- result.(jsonvalue.Object)
	}()
	<-firstAccepted
	newer := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(4)}})
	if got := claudeMCPTestField(t, newer, "content"); got != "new-" {
		t.Fatalf("%v", got)
	}
	close(releaseOld)
	old, ok := <-oldResult
	if !ok {
		t.FailNow()
	}
	if got := claudeMCPTestField(t, old, "content"); got != "old" {
		t.Fatalf("%v", got)
	}
	page := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(4)}, {Key: "max_chars", Value: int64(10)}})
	if got := claudeMCPTestField(t, page, "cached"); got != true {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestField(t, page, "content"); got != "content" {
		t.Fatalf("%v", got)
	}
	if err := <-server; err != nil {
		t.Fatal(err)
	}
	if got := claudeMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
}

func TestClaudeMcpHttpExpiredCacheRefetches(t *testing.T) {
	response := claudeMCPTestResponse{"200 OK\r\nContent-Type: text/plain", []byte("abcdefghij")}
	url, served := claudeMCPTestServe(t, []claudeMCPTestResponse{response, response})
	// Zero TTL expires entries immediately on the next access.
	cache := newClaudeMCPFetchCache()
	cache.ttl = 0
	claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(2)}})
	page := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}})
	if got := claudeMCPTestField(t, page, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestField(t, page, "content"); got != "cd" {
		t.Fatalf("%v", got)
	}
	if got := len(claudeMCPTestFinish(t, served)); got != 2 {
		t.Fatalf("%d requests", got)
	}
}

func TestClaudeMcpHttpCacheLruEntryAndByteLimits(t *testing.T) {
	response := claudeMCPTestResponse{"200 OK\r\nContent-Type: text/plain", []byte("abcdefghij")}
	responses := make([]claudeMCPTestResponse, 6)
	for i := range responses {
		responses[i] = response
	}
	base, served := claudeMCPTestServe(t, responses)
	cache := newClaudeMCPFetchCache()
	cache.maxEntries = 2
	cache.maxBytes = 20
	a, b, c := base+"a", base+"b", base+"c"
	for _, url := range []string{a, b} {
		claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(2)}})
	}
	hit := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: a}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}})
	if got := claudeMCPTestField(t, hit, "cached"); got != true {
		t.Fatalf("%v", got)
	}
	claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: c}, {Key: "max_chars", Value: int64(2)}})
	cache.mu.Lock()
	if len(cache.state.entries) != 2 {
		t.Fatalf("%d entries", len(cache.state.entries))
	}
	if _, ok := cache.state.entries[claudeMCPFetchKey{b, "markdown"}]; ok {
		t.Fatal("the least recently used entry was kept")
	}
	cache.mu.Unlock()
	if got := claudeMCPTestField(t, claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: a}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}}), "cached"); got != true {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestField(t, claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: b}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}}), "cached"); got != false {
		t.Fatalf("%v", got)
	}
	// Byte pressure evicts older documents even when the entry limit allows more.
	byteCache := newClaudeMCPFetchCache()
	byteCache.maxEntries = 4
	byteCache.maxBytes = 15
	claudeMCPTestFetch(t, byteCache, jsonvalue.Object{{Key: "url", Value: a}, {Key: "max_chars", Value: int64(2)}})
	claudeMCPTestFetch(t, byteCache, jsonvalue.Object{{Key: "url", Value: b}, {Key: "max_chars", Value: int64(2)}})
	byteCache.mu.Lock()
	if len(byteCache.state.entries) != 1 {
		t.Fatalf("%d entries", len(byteCache.state.entries))
	}
	if _, ok := byteCache.state.entries[claudeMCPFetchKey{b, "markdown"}]; !ok {
		t.Fatal("the newest entry was evicted")
	}
	byteCache.mu.Unlock()
	if got := len(claudeMCPTestFinish(t, served)); got != 6 {
		t.Fatalf("%d requests", got)
	}
}

func TestClaudeMcpHttpOversizedDocumentIsServedWithoutRetention(t *testing.T) {
	response := claudeMCPTestResponse{"200 OK\r\nContent-Type: text/plain", []byte("abcdefghij")}
	url, served := claudeMCPTestServe(t, []claudeMCPTestResponse{response, response})
	cache := newClaudeMCPFetchCache()
	cache.maxBytes = 5
	page := claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "max_chars", Value: int64(2)}})
	if got := claudeMCPTestField(t, page, "content"); got != "ab" {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestField(t, page, "truncated"); got != true {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
	page = claudeMCPTestFetch(t, cache, jsonvalue.Object{{Key: "url", Value: url}, {Key: "offset", Value: int64(2)}, {Key: "max_chars", Value: int64(2)}})
	if got := claudeMCPTestField(t, page, "content"); got != "cd" {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestField(t, page, "cached"); got != false {
		t.Fatalf("%v", got)
	}
	if got := claudeMCPTestCacheEntries(cache); got != 0 {
		t.Fatalf("%d entries", got)
	}
	if got := len(claudeMCPTestFinish(t, served)); got != 2 {
		t.Fatalf("%d requests", got)
	}
}
