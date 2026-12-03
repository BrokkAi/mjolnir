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

func TestClaudeMcpSocketTimersPersistenceAndMonitorPipes(t *testing.T) {
	root := t.TempDir()
	relay := claudeMCPTestRelay(t, root)
	wake := newDispatchWakeChannel()
	guard := claudeMCPTestService(t, root, relay, wake)
	path := filepath.Join(root, ClaudeMCPSocket)
	job := claudeMCPTestRPC(t, path, "cron_create", map[string]any{"cron": "0 0 29 2 *", "prompt": "leap", "durable": true})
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
	var jobs []any
	for range 100 {
		if jobs = claudeMCPTestRPC(t, path, "cron_list", map[string]any{})["jobs"].([]any); len(jobs) > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if len(jobs) == 0 || jobs[0].(map[string]any)["id"] != job["id"] {
		t.Fatalf("%v", jobs)
	}
	timed := claudeMCPTestRPC(t, path, "monitor", map[string]any{"description": "timeout", "command": "sleep 30", "timeout_ms": 5})
	claudeMCPTestWaitGone(t, guard, timed["task_id"].(string), 3*time.Second)
}

func TestCronCalendarRules(t *testing.T) {
	at := time.Date(2025, 3, 1, 0, 0, 0, 0, time.Local)
	schedule, err := claudeMCPParseSchedule("0 0 29 2 *")
	if err != nil {
		t.Fatal(err)
	}
	leap, ok := schedule.nextFireAfter(at)
	if !ok || leap.Year() != 2028 || leap.Month() != time.February || leap.Day() != 29 {
		t.Fatalf("%v", leap)
	}
	at = time.Date(2026, 11, 25, 0, 0, 0, 0, time.Local)
	for _, dow := range []int{0, 7} {
		schedule, err := claudeMCPParseSchedule(fmt.Sprintf("0 0 1 * %d", dow))
		if err != nil {
			t.Fatal(err)
		}
		next, ok := schedule.nextFireAfter(at)
		if !ok || next.Weekday() != time.Sunday {
			t.Fatalf("%d: %v", dow, next)
		}
	}
	schedule, err = claudeMCPParseSchedule("10-30/10 * * * *")
	if err != nil {
		t.Fatal(err)
	}
	if next, ok := schedule.nextFireAfter(at); !ok || next.Minute() != 10 {
		t.Fatalf("%v", next)
	}
	for _, bad := range []string{"* * *", "*/0 * * * *", "60 * * * *", "* * 0 * *", "* * * * 8"} {
		if _, err := claudeMCPParseSchedule(bad); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestClaudeMcpMonitorStopAndDropKillDescendants(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		root := t.TempDir()
		guard := claudeMCPTestService(t, root, claudeMCPTestRelay(t, root), newDispatchWakeChannel())
		result, err := claudeMCPMonitorStart(guard.service, jsonvalue.Object{
			{Key: "description", Value: "descendant"},
			{Key: "command", Value: "sleep 30 & echo $! > descendant.pid; wait"},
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
		if explicit {
			id, _ := result.(jsonvalue.Object).Get("task_id")
			if _, err := claudeMCPMonitorStop(context.Background(), guard.service, id.(string)); err != nil {
				t.Fatal(err)
			}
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
			for n := range 3 {
				stream, err := listener.Accept()
				if err != nil {
					return err
				}
				request := make([]byte, 4096)
				if read, err := stream.Read(request); err != nil || read == 0 {
					return fmt.Errorf("read request: %v", err)
				}
				body := "<html><script src='ignored' /><h1>hé😀</h1><p><a data-href='https://wrong.example' href='https://example.com'>link &amp; more</a><code>x</code></p><script>bad</script></html>"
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
	for _, wanted := range []string{"# hé😀", "[link & more](https://example.com)", "`x`"} {
		if !strings.Contains(text.(string), wanted) {
			t.Fatalf("%q lacks %q", text, wanted)
		}
	}
	if strings.Contains(text.(string), "bad") {
		t.Fatal(text)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if _, err := claudeMCPWebFetch(context.Background(), jsonvalue.Object{{Key: "url", Value: "file:///etc/passwd"}}); err == nil {
		t.Fatal("a file URL was fetched")
	}
}
