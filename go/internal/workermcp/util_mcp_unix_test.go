// Port of the tests of mj-worker-mcp/src/util_mcp.rs (`cfg(all(test, unix))`).

//go:build unix

package workermcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func utilMCPExchange(t *testing.T, socket string, harness core.HarnessKind, method string, params any) map[string]any {
	t.Helper()
	return utilMCPExchangeWithGithub(t, socket, harness, false, method, params)
}

func utilMCPExchangeWithGithub(t *testing.T, socket string, harness core.HarnessKind, githubSubscribe bool, method string, params any) map[string]any {
	t.Helper()
	server, client := unixStreamPair(t)
	defer client.Close()
	if err := client.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	serving := make(chan error, 1)
	go func() {
		defer server.Close()
		serving <- utilMCPServe(socket, harness, githubSubscribe, server, server)
	}()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(append(body, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(client).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := <-serving; err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := json.Unmarshal([]byte(line), &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestSubscribeAdvertisementAndForwardingFollowLaunchGate(t *testing.T) {
	socket := filepath.Join(core.ShortTempDir(t), "util.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	disabled := utilMCPExchangeWithGithub(t, socket, core.HarnessKindClaude, false, "tools/list", map[string]any{})
	if tools := mcpField(disabled, "result", "tools").([]any); len(tools) != 0 {
		t.Fatalf("a launch without the gate advertised %v", tools)
	}
	for _, name := range []string{"gh_subscribe", "gh_unsubscribe", "gh_subscriptions"} {
		rejected := utilMCPExchangeWithGithub(t, socket, core.HarnessKindClaude, false, "tools/call",
			map[string]any{"name": name, "arguments": map[string]any{"target": "#1", "subscription_id": "ghq-1"}})
		if mcpField(rejected, "result", "isError") != true {
			t.Fatalf("%s: %v", name, rejected)
		}
	}
	enabled := utilMCPExchangeWithGithub(t, socket, core.HarnessKindClaude, true, "tools/list", map[string]any{})
	tools := mcpField(enabled, "result", "tools").([]any)
	names := []string{}
	for _, entry := range tools {
		names = append(names, mcpField(entry, "name").(string))
	}
	if !reflect.DeepEqual(names, []string{"gh_subscribe", "gh_unsubscribe", "gh_subscriptions"}) {
		t.Fatalf("%v", names)
	}
	annotations := mcpField(tools[0], "annotations").(map[string]any)
	if annotations["readOnlyHint"] != false || annotations["destructiveHint"] != false || annotations["idempotentHint"] != true ||
		len(annotations) != 3 {
		t.Fatalf("annotations %v", annotations)
	}
	// Either of target or query, so neither is required by the schema.
	if required := mcpField(tools[0], "inputSchema", "required").([]any); len(required) != 0 {
		t.Fatalf("required %v", required)
	}
	if required := mcpField(tools[1], "inputSchema", "required").([]any); !reflect.DeepEqual(required, []any{"subscription_id"}) {
		t.Fatalf("required %v", required)
	}
	if annotations := mcpField(tools[2], "annotations").(map[string]any); !reflect.DeepEqual(annotations, map[string]any{"readOnlyHint": true}) {
		t.Fatalf("annotations %v", annotations)
	}
	worker := make(chan error, 1)
	go func() {
		worker <- func() error {
			stream, err := listener.Accept()
			if err != nil {
				return err
			}
			defer stream.Close()
			if err := stream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return err
			}
			line, err := bufio.NewReader(stream).ReadString('\n')
			if err != nil {
				return err
			}
			var request struct {
				Tool      string         `json:"tool"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal([]byte(line), &request); err != nil {
				return err
			}
			if request.Tool != "gh_subscribe" || request.Arguments["target"] != "#1" {
				return errors.New("unexpected request " + line)
			}
			_, err = stream.Write([]byte(`{"ok":true,"result":{"number":1}}` + "\n"))
			return err
		}()
	}()
	reply := utilMCPExchangeWithGithub(t, socket, core.HarnessKindClaude, true, "tools/call",
		map[string]any{"name": "gh_subscribe", "arguments": map[string]any{"target": "#1"}})
	if mcpField(reply, "result", "isError") == true {
		t.Fatalf("%v", reply)
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
}

func TestUtilMcpStdioSelectivelyAdvertisesToolsAndInstructions(t *testing.T) {
	full := []string{"monitor", "monitor_stop", "monitor_list", "cron_create", "cron_list", "cron_delete", "schedule_wakeup"}
	for _, check := range []struct {
		harness  core.HarnessKind
		expected []string
	}{
		{core.HarnessKindCodex, append([]string{"web_fetch"}, full...)},
		{core.HarnessKindAntigravity, []string{"web_fetch", "monitor", "monitor_stop", "monitor_list"}},
		{core.HarnessKindKimi, []string{"monitor", "monitor_stop", "monitor_list", "schedule_wakeup"}},
		{core.HarnessKindMuse, []string{"schedule_wakeup"}},
		{core.HarnessKindClaude, []string{}},
		{core.HarnessKindOpenCode, full},
		{core.HarnessKindDsh, full},
		{core.HarnessKindGrok, full},
	} {
		reply := utilMCPExchange(t, "/missing.sock", check.harness, "tools/list", map[string]any{})
		actual := []string{}
		for _, tool := range mcpField(reply, "result", "tools").([]any) {
			actual = append(actual, mcpField(tool, "name").(string))
		}
		if !slices.Equal(actual, check.expected) {
			t.Fatalf("%s: %q, want %q", check.harness, actual, check.expected)
		}
		initialized := utilMCPExchange(t, "/missing.sock", check.harness, "initialize", map[string]any{"protocolVersion": "2025-03-26"})
		if mcpField(initialized, "result", "serverInfo", "name") != "mj-util" {
			t.Fatalf("%v", initialized)
		}
		if mcpField(initialized, "result", "protocolVersion") != "2025-03-26" {
			t.Fatalf("%v", initialized)
		}
		instructions := mcpField(initialized, "result", "instructions").(string)
		for _, name := range []string{"web_fetch", "monitor", "cron_create", "schedule_wakeup"} {
			if strings.Contains(instructions, name) != slices.Contains(check.expected, name) {
				t.Fatalf("%s: instructions %q and %s", check.harness, instructions, name)
			}
		}
	}
}

func TestUtilMcpStdioRoundTripsWorkerResultsAndRefusesDisabledTools(t *testing.T) {
	socket := filepath.Join(core.ShortTempDir(t), "claude.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, check := range []struct {
		harness core.HarnessKind
		name    string
	}{{core.HarnessKindKimi, "web_fetch"}, {core.HarnessKindAntigravity, "cron_create"}} {
		reply := utilMCPExchange(t, socket, check.harness, "tools/call", map[string]any{"name": check.name, "arguments": map[string]any{}})
		if mcpField(reply, "result", "isError") != true {
			t.Fatalf("%v", reply)
		}
		text := mcpField(reply, "result", "content").([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(text, "not enabled") {
			t.Fatal(text)
		}
		// Nothing reached the worker.
		if err := listener.SetDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if _, err := listener.Accept(); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("a refused call reached the worker: %v", err)
		}
		if err := listener.SetDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	worker := make(chan error, 1)
	go func() {
		worker <- func() error {
			for _, ok := range []bool{true, false} {
				stream, err := listener.Accept()
				if err != nil {
					return err
				}
				if err := stream.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
					return err
				}
				line, err := bufio.NewReader(stream).ReadString('\n')
				if err != nil {
					return err
				}
				var request struct {
					Tool      string         `json:"tool"`
					Arguments map[string]any `json:"arguments"`
				}
				if err := json.Unmarshal([]byte(line), &request); err != nil {
					return err
				}
				if request.Tool != "web_fetch" || len(request.Arguments) != 1 || request.Arguments["url"] != "https://example.com" {
					return errors.New("unexpected request " + line)
				}
				response := map[string]any{"ok": ok}
				if ok {
					response["result"] = map[string]any{"content": strings.Repeat("x", 128*1024)}
				} else {
					response["error"] = "fetch failed"
				}
				body, err := json.Marshal(response)
				if err != nil {
					return err
				}
				if _, err := stream.Write(append(body, '\n')); err != nil {
					return err
				}
				stream.Close()
			}
			return nil
		}()
	}()
	for _, ok := range []bool{true, false} {
		reply := utilMCPExchange(t, socket, core.HarnessKindCodex, "tools/call",
			map[string]any{"name": "web_fetch", "arguments": map[string]any{"url": "https://example.com"}})
		if mcpField(reply, "result", "isError") != !ok {
			t.Fatalf("%v", reply)
		}
		text := mcpField(reply, "result", "content").([]any)[0].(map[string]any)["text"].(string)
		var content map[string]any
		if err := json.Unmarshal([]byte(text), &content); err != nil {
			t.Fatal(err)
		}
		if ok {
			if len(content["content"].(string)) != 128*1024 {
				t.Fatal("the large result was cut")
			}
		} else if content["error"] != "fetch failed" {
			t.Fatalf("%v", content)
		}
	}
	if err := <-worker; err != nil {
		t.Fatal(err)
	}
}
