// Port of the tests in mj-worker/src/worker_runtime/subagents.rs (its
// `tests` and `review_gate_tests` modules) and their test-only helpers.

//go:build unix || windows

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workermcp"
)

func expectedTestWorker(root string) string {
	name := "hel"
	if runtime.GOOS == "windows" {
		name = "hel.exe"
	}
	return filepath.Join(root, name)
}

func assertClaudeMailboxHandler(t *testing.T, handler any, root string) {
	t.Helper()
	command, _ := subagentsGet(handler, "command").(string)
	if runtime.GOOS == "windows" {
		want := []string{"worker", "mailbox-hook", "--socket", filepath.Join(root, "control.sock"), "--event", "PostToolBatch"}
		if command != expectedTestWorker(root) || !slices.Equal(subagentsStrings(subagentsGet(handler, "args")), want) {
			t.Fatalf("Windows mailbox hook = %v", handler)
		}
		return
	}
	want := fmt.Sprintf("%s%s worker mailbox-hook --socket %s --event PostToolBatch", claudeMailboxHookMarker, core.PosixQuote(subagentsExecutable(t)), core.PosixQuote(filepath.Join(root, "control.sock")))
	if command != want {
		t.Fatalf("mailbox command = %q, want %q", command, want)
	}
}

// configureCodexMCP registers the owned server in Codex's session-private
// profile (Rust's test-only configure_codex_mcp).
func configureCodexMCP(root string, home string, role *core.SubagentMcpRole, policy core.ExecutionPolicy) (bool, error) {
	return configureCodexMCPProfile(root, "", home, role, policy, true, false, false, false, false, nil)
}

// configureClaudeSubagentMCP is the launch without GitHub subscription
// (Rust's test-only configure_claude_subagent_mcp).
func configureClaudeSubagentMCP(root string, sessionID string, home string, role *core.SubagentMcpRole, oracle bool, orchestratorsEnabled bool, subtleSubagents bool, reviewTools bool) (bool, error) {
	return configureClaudeSubagentMCPWithGithub(root, sessionID, home, role, oracle, orchestratorsEnabled, subtleSubagents, reviewTools, false)
}

// ensureServing opens the endpoint and serves its socket (Rust's test-only
// SharedSubagents::ensure_serving).
func (s *sharedSubagents) ensureServing(runtime *core.Runtime, root string, relay *RelayCell, _ core.HarnessKind, subagentKind *core.SubagentKind, handbackTool bool, preparation *async.WatchCell[preparationSnapshot]) (*SubagentEndpoint, error) {
	return s.ensureEndpoint(runtime, root, relay, subagentKind, handbackTool, true, preparation)
}

// snapshot is the queued requests and the completed results (Rust's
// test-only SubagentEndpoint::snapshot).
func (e *SubagentEndpoint) snapshot() ([]core.SubagentToolRequest, []core.SubagentToolResult) {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	requests := []core.SubagentToolRequest{}
	for _, id := range subagentsSortedKeys(e.state.state.requests) {
		requests = append(requests, e.state.state.requests[id])
	}
	results := []core.SubagentToolResult{}
	for _, id := range subagentsSortedKeys(e.state.state.completions) {
		result, err := e.readResult(&e.state.state, id)
		if err != nil {
			panic(err)
		}
		if result != nil {
			results = append(results, *result)
		}
	}
	return requests, results
}

func subagentsSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// recordCollection counts one daemon read of the queue (Rust's test-only
// record_collection).
func (e *SubagentEndpoint) recordCollection() {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	e.state.state.collections.count++
	now := time.Now()
	e.state.state.collections.last = &now
}

// enqueue queues request and returns any result already recorded for it.
func (e *SubagentEndpoint) enqueue(request core.SubagentToolRequest) (*core.SubagentToolResult, error) {
	_, result, _, err := e.enqueueMarked(request)
	return result, err
}

// enqueueMarked queues request; it also returns whether it was accepted and
// the daemon reads that happened before it joined the queue.
func (e *SubagentEndpoint) enqueueMarked(request core.SubagentToolRequest) (bool, *core.SubagentToolResult, uint64, error) {
	return e.enqueueMarkedAtOrigin(request, nil)
}

// enqueueMarkedAtOrigin is Rust's test-only enqueue_marked_at_origin:
// enqueueMarkedAtOriginWith without a peer send.
func (e *SubagentEndpoint) enqueueMarkedAtOrigin(request core.SubagentToolRequest, capturedOrigin *string) (bool, *core.SubagentToolResult, uint64, error) {
	accepted, result, mark, _, err := e.enqueueMarkedAtOriginWith(context.Background(), nil, request, capturedOrigin, nil)
	return accepted, result, mark, err
}

func subagentsTestRequest(id string) core.SubagentToolRequest {
	return core.SubagentToolRequest{RequestID: id, CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{}}
}

func subagentsTestDone(id string) core.SubagentToolResult {
	return core.SubagentToolResult{RequestID: id, CompletedAtMs: 2, IsError: false, Message: "done"}
}

func subagentsRole(role core.SubagentMcpRole) *core.SubagentMcpRole { return &role }

func subagentsMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func subagentsWrite(t *testing.T, path string, body string) {
	t.Helper()
	subagentsMust(t, os.WriteFile(path, []byte(body), 0o666))
}

func subagentsRead(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	subagentsMust(t, err)
	return string(body)
}

// subagentsJSONFile decodes a JSON file as generic values.
func subagentsJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	var value map[string]any
	subagentsMust(t, json.Unmarshal([]byte(subagentsRead(t, path)), &value))
	return value
}

// subagentsGet walks keys through nested objects; nil when one is missing.
func subagentsGet(value any, keys ...any) any {
	for _, key := range keys {
		switch key := key.(type) {
		case string:
			object, _ := value.(map[string]any)
			value = object[key]
		case int:
			array, _ := value.([]any)
			if key >= len(array) {
				return nil
			}
			value = array[key]
		}
	}
	return value
}

func subagentsStrings(value any) []string {
	var strings []string
	for _, item := range value.([]any) {
		strings = append(strings, item.(string))
	}
	return strings
}

func subagentsExecutable(t *testing.T) string {
	t.Helper()
	worker, err := os.Executable()
	subagentsMust(t, err)
	return worker
}

// subagentsSocketPair is Rust's UnixStream::pair.
func subagentsSocketPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	client, server := testUnixStreamPair(t)
	return client, server
}

// subagentsServeOnce runs subagentsServeOne on its own goroutine; the
// channel delivers its result.
func subagentsServeOnce(stream net.Conn, endpoint *SubagentEndpoint) <-chan error {
	served := make(chan error, 1)
	go func() { served <- subagentsServeOne(context.Background(), stream, endpoint) }()
	return served
}

func TestSubscribeEndpointSharesQueueCompletionAndAcknowledgement(t *testing.T) {
	root := t.TempDir()
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	changed := endpoint.generations().Changed()
	type outcome struct {
		result *core.SubagentToolResult
		err    error
	}
	pending := make(chan outcome, 1)
	caller := endpoint.clone()
	go func() {
		result, err := caller.execute(context.Background(), core.SubagentToolActionSubscribeGithub{Target: subscribeTarget("#42")})
		pending <- outcome{result, err}
	}()
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the queue")
	}
	requests, _ := endpoint.snapshot()
	if len(requests) != 1 {
		t.Fatalf("requests = %v", requests)
	}
	if action, ok := requests[0].Action.(core.SubagentToolActionSubscribeGithub); !ok || action.Target == nil || *action.Target != "#42" {
		t.Fatalf("action = %#v", requests[0].Action)
	}
	requestID := requests[0].RequestID
	if _, err := endpoint.claimRequests([]string{requestID}); err != nil {
		t.Fatal(err)
	}
	if _, err := endpoint.Complete(core.SubagentToolResult{
		RequestID:     requestID,
		CompletedAtMs: core.EpochMillis(),
		IsError:       false,
		Message:       "{}",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case done := <-pending:
		if done.err != nil || done.result.Message != "{}" {
			t.Fatalf("result = %+v, %v", done.result, done.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the subscription never completed")
	}
}

func TestConfigureCodexUtilMcpIndependentRegistration(t *testing.T) {
	root := t.TempDir()
	config := map[string]any{}
	for _, role := range []*core.SubagentMcpRole{new(core.SubagentMcpRoleParent), nil} {
		if _, err := configureCodexMCPServers(config, filepath.Join(root, "config.toml"), root, role,
			core.ExecutionPolicyConfiguredApprovals, true, true, true, false); err != nil {
			t.Fatal(err)
		}
		server := config["mcp_servers"].(map[string]any)["mj-util"].(map[string]any)
		if server["default_tools_approval_mode"] != "approve" {
			t.Fatalf("%v", server)
		}
		if _, ok := server["omit_tools_from"]; ok {
			t.Fatalf("%v", server)
		}
		if got := subagentsStrings(server["args"]); !slices.Equal(got,
			core.UtilMcpServerArgs(filepath.Join(root, UtilMCPSocket), core.HarnessKindCodex, false)) {
			t.Fatalf("args = %q", got)
		}
	}
	if _, err := configureCodexMCPServers(config, filepath.Join(root, "config.toml"), root, nil,
		core.ExecutionPolicyConfiguredApprovals, true, true, false, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := config["mcp_servers"].(map[string]any)["mj-util"]; ok {
		t.Fatal("mj-util stayed registered")
	}
}

func TestKimiPrivateProfileRemovesLegacyOwnedServers(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "profile")
	subagentsMust(t, os.Mkdir(home, 0o777))
	body := `{"setting":true,"mcpServers":{"mj-memory":{},"mj-util":{},"mj-claude":{},"mj-agents":{},"mj-review":{},"person":{"command":"keep"}}}`
	subagentsWrite(t, filepath.Join(home, "mcp.json"), body)
	subagentsMust(t, configureExtraMCPProfile(root, "session", home, core.HarnessKindKimi, nil))
	config := subagentsJSONFile(t, filepath.Join(home, "mcp.json"))
	for _, name := range core.ReservedMcpServerNames {
		if subagentsGet(config, "mcpServers", name) != nil {
			t.Fatalf("legacy server %s remains: %v", name, config)
		}
	}
	if subagentsGet(config, "mcpServers", "person", "command") != "keep" || config["setting"] != true {
		t.Fatalf("user configuration changed: %v", config)
	}
	outside := t.TempDir()
	subagentsWrite(t, filepath.Join(outside, "mcp.json"), body)
	subagentsMust(t, configureExtraMCPProfile(root, "session", outside, core.HarnessKindKimi, nil))
	if got, err := os.ReadFile(filepath.Join(outside, "mcp.json")); err != nil || string(got) != body {
		t.Fatalf("user profile changed: %s, %v", got, err)
	}
}

func TestSubscribeProfilesRemoveLegacyRegistrationAndPassGate(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	config := map[string]any{"mcp_servers": map[string]any{"mj-claude": map[string]any{"command": "old"}}}
	if _, err := configureCodexMCPServers(config, filepath.Join(home, "config.toml"), root, nil,
		core.ExecutionPolicyConfiguredApprovals, true, false, true, true); err != nil {
		t.Fatal(err)
	}
	servers := config["mcp_servers"].(map[string]any)
	if _, ok := servers["mj-claude"]; ok {
		t.Fatal("the legacy Codex server stayed")
	}
	if !slices.Contains(subagentsStrings(servers["mj-util"].(map[string]any)["args"]), "--github-subscribe") {
		t.Fatalf("servers = %v", servers)
	}
	servers["mj-claude"] = map[string]any{}
	if _, err := configureCodexMCPServers(config, filepath.Join(home, "config.toml"), root, nil,
		core.ExecutionPolicyConfiguredApprovals, true, false, false, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := servers["mj-claude"]; ok {
		t.Fatal("the legacy Codex server stayed")
	}
	if _, ok := servers["mj-util"]; ok {
		t.Fatal("mj-util stayed registered")
	}
}

// Hard-won: #1473: OpenCode must retain each message before acknowledging the relay lease.
func TestOpencodeMailboxPluginRetainsBeforeAckAndDeduplicatesRetries(t *testing.T) {
	skipOnWindows(t, windowsPosixIntegrationFixture)
	root := core.ShortTempDir(t)
	environment := map[string]string{
		"OPENCODE_CONFIG_CONTENT": "{ // keep user plugins\n\"plugins\": [\"user-plugin\"], \"permissions\": [] }",
	}
	subagentsMust(t, configureOpencodeMailboxHook(root, environment))
	once := make(map[string]string)
	for key, value := range environment {
		once[key] = value
	}
	subagentsMust(t, configureOpencodeMailboxHook(root, environment))
	if !reflect.DeepEqual(environment, once) {
		t.Fatalf("a repeat registration changed the environment:\n%v\n%v", once, environment)
	}
	if !strings.Contains(environment["OPENCODE_CONFIG_CONTENT"], "user-plugin") {
		t.Fatal(environment["OPENCODE_CONFIG_CONTENT"])
	}
	transport := filepath.Join(root, "transport.mjs")
	subagentsWrite(t, transport, `#!/usr/bin/env node
import { createConnection } from "node:net";
let input = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", chunk => input += chunk);
process.stdin.on("end", () => {
  const connection = createConnection(process.argv.at(-1));
  let reply = "";
  connection.setEncoding("utf8");
  connection.on("connect", () => connection.write(JSON.stringify({
    request_id: "test", protocol_version: 1, request: JSON.parse(input),
  }) + "\n"));
  connection.on("data", chunk => reply += chunk);
  connection.on("end", () => {
    if (reply) process.stdout.write(JSON.stringify(JSON.parse(reply).payload));
    else process.exitCode = 1;
  });
});
`)
	subagentsMust(t, os.Chmod(transport, 0o755))
	pluginPath := filepath.Join(root, "opencode-mailbox/index.js")
	workerJSON, err := jsonvalue.Marshal(subagentsExecutable(t))
	subagentsMust(t, err)
	transportJSON, err := jsonvalue.Marshal(transport)
	subagentsMust(t, err)
	script := strings.ReplaceAll(subagentsRead(t, pluginPath), string(workerJSON), string(transportJSON))
	subagentsWrite(t, pluginPath, script)
	command := exec.Command("node", "--input-type=module", "-")
	command.Env = append(os.Environ(), "MJ_HOOK_PLUGIN="+pluginPath, "MJ_HOOK_SOCKET="+filepath.Join(root, "control.sock"))
	output, err := core.RunWithInput(command, []byte(`
import assert from "node:assert/strict";
import { createServer } from "node:net";
import { pathToFileURL } from "node:url";
const plugin = (await import(pathToFileURL(process.env.MJ_HOOK_PLUGIN))).default;
const retained = new Map();
const first = {key: "oracle", text: "mailbox:" + "界\u{1f680}".repeat(20 * 1024)};
const second = {key: "child", text: "second message"};
let contexts = [first];
let drains = 0;
let acknowledgements = 0;
let rejectRetention = true;
let loseAcknowledgement = true;
const server = createServer(connection => {
  let input = "";
  connection.setEncoding("utf8");
  connection.on("data", chunk => {
    input += chunk;
    if (!input.includes("\n")) return;
    const request = JSON.parse(input.slice(0, input.indexOf("\n")));
    let payload;
    if (request.request.method === "drain_mailbox") {
      drains++;
      payload = {type: "mailbox_drained", data: {lease_id: "lease-" + drains, contexts}};
    } else {
      assert.equal(request.request.method, "ack_mailbox");
      assert.ok(contexts.every(context => [...retained.values()].includes(context.text)),
        "every message must already be retained when the relay is acknowledged");
      acknowledgements++;
      if (loseAcknowledgement) {
        loseAcknowledgement = false;
        connection.end();
        return;
      }
      payload = {type: "mailbox_acknowledged", data: {acknowledged: true}};
    }
    connection.end(JSON.stringify({request_id: request.request_id,
      protocol_version: request.protocol_version, result: "ok", payload}) + "\n");
  });
});
await new Promise(resolve => server.listen(process.env.MJ_HOOK_SOCKET, resolve));
let hook;
let disposed = false;
try {
  const cleanup = await plugin.setup({
    session: {
      get: async ({sessionID}) => ({parentID: sessionID === "native-child" ? "lead" : undefined}),
      synthetic: async ({id, text, delivery, resume}) => {
        assert.equal(delivery, "steer");
        assert.equal(resume, false);
        if (rejectRetention) {
          rejectRetention = false;
          throw new Error("retention failed");
        }
        if (retained.has(id)) assert.equal(retained.get(id), text);
        retained.set(id, text);
      },
    },
    tool: {hook: async (name, callback) => {
      assert.equal(name, "execute.after");
      hook = callback;
      return {dispose: () => {disposed = true}};
    }},
  });
  const event = {sessionID: "lead", status: "completed", result: {content: "tool output", output: {ok: true}}};
  await assert.rejects(hook(event), /retention failed/);
  assert.equal(acknowledgements, 0);
  await assert.rejects(hook(event), /mailbox request exited/);
  assert.equal(retained.size, 1);
  // An expired unacknowledged lease can include newer events on retry.
  contexts = [first, second];
  await hook(event);
  assert.equal(retained.size, 2);
  assert.deepEqual(event.result, {content: "tool output", output: {ok: true}});
  const child = {sessionID: "native-child", status: "completed", result: {content: "child output"}};
  await hook(child);
  assert.equal(drains, 3);
  assert.equal(acknowledgements, 2);
  await cleanup();
  assert.ok(disposed);
} finally {
  await new Promise(resolve => server.close(resolve));
}
console.log("OpenCode durable mailbox bridge passed");
`))
	subagentsMust(t, err)
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stderr)
	}
	if got := strings.TrimSpace(string(output.Stdout)); got != "OpenCode durable mailbox bridge passed" {
		t.Fatalf("stdout = %q", got)
	}
}

// Hard-won: a602a316a: a symlinked data ancestor disabled Claude messaging and native steering.
func TestClaudeProfileRepairAcceptsSymlinkedAncestorsWithDifferentPathSpellings(t *testing.T) {
	temp := t.TempDir()
	data := filepath.Join(temp, "data")
	alias := filepath.Join(temp, "data-link")
	stagedRoot := filepath.Join(data, "workers/session")
	subagentsMust(t, os.MkdirAll(filepath.Join(stagedRoot, "profile"), 0o777))
	subagentsMust(t, core.InstallDirectoryLink(data, alias))
	aliasRoot := filepath.Join(alias, "workers/session")
	owner, err := WorkerRootOwnerAcquire(aliasRoot)
	subagentsMust(t, err)
	defer owner.Release()
	canonicalRoot := owner.Root()

	for _, pair := range [][2]string{
		{canonicalRoot, filepath.Join(aliasRoot, "profile")},
		{aliasRoot, filepath.Join(canonicalRoot, "profile")},
	} {
		root, home := pair[0], pair[1]
		subagentsWrite(t, filepath.Join(home, ".claude.json"), "{}")
		subagentsWrite(t, filepath.Join(home, "settings.json"), "{}")
		_, err := configureClaudeSubagentMCP(root, "session", home, subagentsRole(core.SubagentMcpRoleMessageOnly), true, true, true, false)
		subagentsMust(t, err)
		hooked, err := configureClaudeMailboxHook(root, "session", home)
		subagentsMust(t, err)
		if !hooked {
			t.Fatalf("%s: the hook must be installed", home)
		}
		config := subagentsJSONFile(t, filepath.Join(home, ".claude.json"))
		if subagentsGet(config, "mcpServers", "mj-agents", "command") != expectedTestWorker(root) {
			t.Fatalf("config = %v", config)
		}
		settings := subagentsJSONFile(t, filepath.Join(home, "settings.json"))
		// A message-only session is top-level, so it also has the Decision
		// Card tools; every tool its server lists has a rule.
		if got := subagentsStrings(subagentsGet(settings, "permissions", "allow")); !slices.Equal(got, []string{
			"mcp__mj-agents__send_message", "mcp__mj-agents__fetch", "mcp__mj-agents__read_remote",
			"mcp__mj-agents__propose_decision", "mcp__mj-agents__append_decision_context", "mcp__mj-agents__withdraw_decision",
			"mcp__mj-agents__ask_oracle", "mcp__mj-util__park",
		}) {
			t.Fatalf("allow = %q", got)
		}
		assertClaudeMailboxHandler(t, subagentsGet(settings, "hooks", "PostToolBatch", 0, "hooks", 0), root)
	}
}

// Hard-won: 3c8973b87: the check expected <root>/profile/.claude, so it refused every real Claude home and steering was never offered.
func TestClaudeMailboxHookResolvesTheWorkerSocketAndPreservesProfileSettings(t *testing.T) {
	workerRoot := t.TempDir()
	stagedHome := filepath.Join(workerRoot, "profile")
	subagentsMust(t, os.MkdirAll(stagedHome, 0o777))
	remoteRoot := ".local/share/hel/workers/session"
	path := filepath.Join(stagedHome, "settings.json")
	userHook := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "user-hook"}}}
	relativeCommand := fmt.Sprintf("MJOLNIR_MAILBOX_HOOK=1 %s worker mailbox-hook --socket %s --event PostToolBatch",
		core.PosixQuote(remoteRoot+"/hel"), core.PosixQuote(remoteRoot+"/control.sock"))
	initial, err := json.Marshal(map[string]any{
		"model": "opus",
		"hooks": map[string]any{"PostToolBatch": []any{
			userHook,
			map[string]any{"hooks": []any{map[string]any{"type": "command", "command": relativeCommand, "timeout": 10}}},
		}},
	})
	subagentsMust(t, err)
	subagentsWrite(t, path, string(initial))

	hooked, err := configureClaudeMailboxHook(workerRoot, "session", stagedHome)
	subagentsMust(t, err)
	if !hooked {
		t.Fatal("the hook must be installed")
	}
	first := subagentsRead(t, path)
	hooked, err = configureClaudeMailboxHook(workerRoot, "session", stagedHome)
	subagentsMust(t, err)
	if !hooked || subagentsRead(t, path) != first {
		t.Fatal("a repeat repair must leave the settings as they are")
	}

	var settings map[string]any
	subagentsMust(t, json.Unmarshal([]byte(first), &settings))
	if settings["model"] != "opus" {
		t.Fatalf("settings = %v", settings)
	}
	groups := subagentsGet(settings, "hooks", "PostToolBatch").([]any)
	if !reflect.DeepEqual(groups[0], userHook) {
		t.Fatalf("user hook = %v", groups[0])
	}
	var mailboxHooks []map[string]any
	for _, group := range groups {
		hooks, _ := subagentsGet(group, "hooks").([]any)
		for _, hook := range hooks {
			command, _ := subagentsGet(hook, "command").(string)
			if strings.HasPrefix(command, claudeMailboxHookMarker) || (runtime.GOOS == "windows" && command == expectedTestWorker(workerRoot)) {
				mailboxHooks = append(mailboxHooks, hook.(map[string]any))
			}
		}
	}
	if len(mailboxHooks) != 1 {
		t.Fatalf("mailbox hooks = %v", mailboxHooks)
	}
	if mailboxHooks[0]["timeout"] != float64(core.MailboxHookTimeoutSecs) {
		t.Fatalf("timeout = %v", mailboxHooks[0]["timeout"])
	}
	assertClaudeMailboxHandler(t, mailboxHooks[0], workerRoot)

	subagentsWrite(t, path, `{"model":"opus"}`)
	hooked, err = configureClaudeMailboxHook(workerRoot, "session", stagedHome)
	subagentsMust(t, err)
	if !hooked {
		t.Fatal("the hook must be installed")
	}
	repaired := subagentsJSONFile(t, path)
	if repaired["model"] != "opus" {
		t.Fatalf("repaired = %v", repaired)
	}
	assertClaudeMailboxHandler(t, subagentsGet(repaired, "hooks", "PostToolBatch", 0, "hooks", 0), workerRoot)

	// An earlier local session ran from the person's own home, and its
	// staged path links there. Neither path may be edited.
	sourceHome := t.TempDir()
	sourceSettings := filepath.Join(sourceHome, "settings.json")
	subagentsWrite(t, sourceSettings, `{"user":"source"}`)
	legacyRoot := t.TempDir()
	linkedHome := filepath.Join(legacyRoot, "profile")
	subagentsMust(t, core.InstallDirectoryLink(sourceHome, linkedHome))
	for _, home := range []string{sourceHome, linkedHome} {
		hooked, err := configureClaudeMailboxHook(legacyRoot, "session", home)
		subagentsMust(t, err)
		if hooked {
			t.Fatalf("%s must not be edited", home)
		}
	}
	if got := subagentsRead(t, sourceSettings); got != `{"user":"source"}` {
		t.Fatalf("source = %s", got)
	}
}

// Hard-won: 3c8973b87: a remote profile outside the worker root kept its home-relative hook command.
func TestClaudeMailboxHookRepairsARemoteProfileOutsideTheWorkerRoot(t *testing.T) {
	login := t.TempDir()
	root := filepath.Join(login, ".local/share/hel/workers/worker-7")
	home := filepath.Join(login, ".local/share/hel/profiles/session-7")
	subagentsMust(t, os.MkdirAll(root, 0o777))
	subagentsMust(t, os.MkdirAll(home, 0o777))
	// The controller wrote a home-relative command, which Claude would run
	// from the checkout.
	subagentsWrite(t, filepath.Join(home, "settings.json"),
		`{"hooks":{"PostToolBatch":[{"hooks":[{"type":"command","command":"MJOLNIR_MAILBOX_HOOK=1 '.local/share/hel/workers/worker-7/hel' worker mailbox-hook"}]}]}}`)

	hooked, err := configureClaudeMailboxHook(root, "session-7", home)
	subagentsMust(t, err)
	if !hooked {
		t.Fatal("the hook must be repaired")
	}
	settings := subagentsJSONFile(t, filepath.Join(home, "settings.json"))
	assertClaudeMailboxHandler(t, subagentsGet(settings, "hooks", "PostToolBatch", 0, "hooks", 0), root)

	// Another session's profile, or one that is not under `profiles`, is
	// not this session's.
	hooked, err = configureClaudeMailboxHook(root, "session-8", home)
	subagentsMust(t, err)
	if hooked {
		t.Fatal("another session's profile must not be edited")
	}
	elsewhere := filepath.Join(login, "session-7")
	subagentsMust(t, os.Mkdir(elsewhere, 0o777))
	hooked, err = configureClaudeMailboxHook(root, "session-7", elsewhere)
	subagentsMust(t, err)
	if hooked {
		t.Fatal("a profile outside `profiles` must not be edited")
	}
}

func TestClaudeChildSettingsExcludeTheDefaultInstructionsAndDropNoiseOnce(t *testing.T) {
	login := t.TempDir()
	root := filepath.Join(login, "worker")
	home := filepath.Join(root, "profile")
	subagentsMust(t, os.MkdirAll(home, 0o777))
	subagentsWrite(t, filepath.Join(home, "settings.json"),
		`{"model":"opus","claudeMdExcludes":["/work/CLAUDE.md"],"remoteControlAtStartup":true,"promptSuggestionEnabled":true,"outputStyle":"Explanatory"}`)

	for range 2 {
		subagentsMust(t, excludeDefaultClaudeInstructions(root, "session", home, &login))
		subagentsMust(t, configureClaudeSettings(root, "session", home, true))
	}
	settings := subagentsJSONFile(t, filepath.Join(home, "settings.json"))
	expected := map[string]any{
		"model":                  "opus",
		"remoteControlAtStartup": false,
		"disableRemoteControl":   true,
		"claudeMdExcludes":       []any{"/work/CLAUDE.md", filepath.Join(login, ".claude/CLAUDE.md")},
		// The child overrides the person's explicit setting.
		"promptSuggestionEnabled":   false,
		"disableClaudeAiConnectors": true,
		"outputStyle":               "Concise",
	}
	if !reflect.DeepEqual(settings, expected) {
		t.Fatalf("settings = %v", settings)
	}

	// A home that is not this session's staged profile is never edited.
	own := filepath.Join(login, ".claude")
	subagentsMust(t, os.MkdirAll(own, 0o777))
	subagentsMust(t, excludeDefaultClaudeInstructions(root, "session", own, &login))
	subagentsMust(t, configureClaudeSettings(root, "session", own, true))
	if _, err := os.Stat(filepath.Join(own, "settings.json")); err == nil {
		t.Fatal("the person's own settings must not be written")
	}
}

// Hard-won: #1302: a nested staging link allowed writes to the source profile.
func TestClaudeMailboxRepairRejectsNestedSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	home := filepath.Join(root, "profile")
	subagentsMust(t, core.InstallDirectoryLink(outside, home))
	path := filepath.Join(outside, "settings.json")
	// Check both missing hooks and a hook that the startup repair would
	// refresh.
	for _, settings := range []string{`{}`, `{"hooks":{"PostToolBatch":[{"hooks":[{"type":"command","command":"MJOLNIR_MAILBOX_HOOK=1 old"}]}]}}`} {
		subagentsWrite(t, path, settings)
		hooked, err := configureClaudeMailboxHook(root, "session", home)
		subagentsMust(t, err)
		if hooked || subagentsRead(t, path) != settings {
			t.Fatal("a linked profile must not be edited")
		}
	}
	subagentsMust(t, os.Remove(home))
	subagentsMust(t, os.Mkdir(home, 0o777))
	_, err := core.InstallObstructingLink(path, filepath.Join(home, "settings.json"))
	subagentsMust(t, err)
	before := subagentsRead(t, path)
	hooked, err := configureClaudeMailboxHook(root, "session", home)
	subagentsMust(t, err)
	if hooked || subagentsRead(t, path) != before {
		t.Fatal("linked settings must not be edited")
	}

	// A root that is itself a link stays unsafe, even when the home is
	// spelled through the real directory. Unrelated profiles stay unsafe.
	subagentsMust(t, os.Remove(filepath.Join(home, "settings.json")))
	linkedRoot := filepath.Join(outside, "worker-link")
	subagentsMust(t, core.InstallDirectoryLink(root, linkedRoot))
	unrelatedHome := filepath.Join(outside, "profile")
	subagentsMust(t, os.Mkdir(unrelatedHome, 0o777))
	for _, pair := range [][2]string{
		{linkedRoot, home},
		{linkedRoot, filepath.Join(linkedRoot, "profile")},
		{root, unrelatedHome},
	} {
		root, home := pair[0], pair[1]
		for _, name := range []string{"settings.json", ".claude.json"} {
			subagentsWrite(t, filepath.Join(home, name), "{}")
		}
		hooked, err := configureClaudeMailboxHook(root, "session", home)
		subagentsMust(t, err)
		if hooked {
			t.Fatalf("%s %s must not be edited", root, home)
		}
		_, err = configureClaudeSubagentMCP(root, "session", home, subagentsRole(core.SubagentMcpRoleMessageOnly), true, true, true, false)
		subagentsMust(t, err)
		for _, name := range []string{"settings.json", ".claude.json"} {
			if got := subagentsRead(t, filepath.Join(home, name)); got != "{}" {
				t.Fatalf("%s = %s", name, got)
			}
		}
	}
}

func TestCodexThreadMailboxHookPreservesOverridesAndTrustsOnlyItsHandler(t *testing.T) {
	workerRoot := t.TempDir()
	userHook := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "user-hook"}}}
	initial, err := json.Marshal(map[string]any{
		"model": "session-model",
		"hooks": map[string]any{"PostToolUse": []any{userHook}},
	})
	subagentsMust(t, err)
	environment := map[string]string{subagentsCodexConfigEnv: string(initial)}

	subagentsMust(t, configureCodexMailboxHook(workerRoot, environment))
	first := environment[subagentsCodexConfigEnv]
	subagentsMust(t, configureCodexMailboxHook(workerRoot, environment))
	if environment[subagentsCodexConfigEnv] != first {
		t.Fatal("a repeat installation must not change CODEX_CONFIG")
	}

	var config map[string]any
	subagentsMust(t, json.Unmarshal([]byte(first), &config))
	if config["model"] != "session-model" {
		t.Fatalf("config = %v", config)
	}
	groups := subagentsGet(config, "hooks", "PostToolUse").([]any)
	if runtime.GOOS == "windows" {
		if len(groups) != 1 || !reflect.DeepEqual(groups[0], userHook) || subagentsGet(config, "hooks", "state") != nil {
			t.Fatalf("Windows must preserve only the user hook: %v", config)
		}
		return
	}
	if !reflect.DeepEqual(groups[0], userHook) || len(groups) != 2 {
		t.Fatalf("groups = %v", groups)
	}
	hook := subagentsGet(groups[1], "hooks", 0)
	if subagentsGet(hook, "type") != "command" || subagentsGet(hook, "timeout") != float64(core.MailboxHookTimeoutSecs) {
		t.Fatalf("hook = %v", hook)
	}
	expectedCommand := fmt.Sprintf("%s%s worker mailbox-hook --socket %s --event PostToolUse",
		codexMailboxHookMarker, core.PosixQuote(subagentsExecutable(t)), core.PosixQuote(filepath.Join(workerRoot, "control.sock")))
	if subagentsGet(hook, "command") != expectedCommand {
		t.Fatalf("command = %v", subagentsGet(hook, "command"))
	}
	expectedHash, err := codexMailboxHookHash(expectedCommand)
	subagentsMust(t, err)
	state := subagentsGet(config, "hooks", "state", "/<session-flags>/config.toml:post_tool_use:1:0")
	if subagentsGet(state, "enabled") != true || subagentsGet(state, "trusted_hash") != expectedHash {
		t.Fatalf("state = %v", state)
	}
	if states := subagentsGet(config, "hooks", "state").(map[string]any); len(states) != 1 {
		t.Fatalf("states = %v", states)
	}
	if _, ok := config["bypass_hook_trust"]; ok {
		t.Fatal("the global trust bypass must stay off")
	}
}

func TestMailboxHooksReplaceOldHandlersAndPreserveUserHandlers(t *testing.T) {
	claudeRoot := t.TempDir()
	claudeHome := filepath.Join(claudeRoot, "profile")
	subagentsMust(t, os.MkdirAll(claudeHome, 0o777))
	claudeSettingsPath := filepath.Join(claudeHome, "settings.json")
	subagentsWrite(t, claudeSettingsPath, `{"hooks":{"PostToolBatch":[{"hooks":[{"type":"command","command":"user-hook"},{"type":"command","command":"MJOLNIR_MAILBOX_HOOK=1 old-worker worker mailbox-hook"}]}]}}`)
	_, err := configureClaudeMailboxHook(claudeRoot, "session", claudeHome)
	subagentsMust(t, err)
	claude := subagentsJSONFile(t, claudeSettingsPath)
	claudeHooks := subagentsGet(claude, "hooks", "PostToolBatch", 0, "hooks").([]any)
	if len(claudeHooks) != 2 || subagentsGet(claudeHooks[0], "command") != "user-hook" {
		t.Fatalf("hooks = %v", claudeHooks)
	}
	assertClaudeMailboxHandler(t, claudeHooks[1], claudeRoot)

	codexRoot := t.TempDir()
	userHook := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "user-hook"}}}
	initial, err := json.Marshal(map[string]any{"hooks": map[string]any{
		"PostToolUse": []any{userHook, map[string]any{"hooks": []any{
			map[string]any{"type": "command", "command": "MJOLNIR_MAILBOX_HOOK=1 old-worker worker mailbox-hook"},
		}}},
		"state": map[string]any{"/<session-flags>/config.toml:post_tool_use:1:0": map[string]any{"enabled": true}},
	}})
	subagentsMust(t, err)
	environment := map[string]string{subagentsCodexConfigEnv: string(initial)}
	subagentsMust(t, configureCodexMailboxHook(codexRoot, environment))
	var codex map[string]any
	subagentsMust(t, json.Unmarshal([]byte(environment[subagentsCodexConfigEnv]), &codex))
	groups := subagentsGet(codex, "hooks", "PostToolUse").([]any)
	if runtime.GOOS == "windows" {
		if len(groups) != 1 || !reflect.DeepEqual(groups[0], userHook) || len(subagentsGet(codex, "hooks", "state").(map[string]any)) != 0 {
			t.Fatalf("Windows must retain only the user hook: %v", codex)
		}
		return
	}
	if len(groups) != 2 || !reflect.DeepEqual(groups[0], userHook) {
		t.Fatalf("groups = %v", groups)
	}
	if command := subagentsGet(groups[1], "hooks", 0, "command").(string); !strings.HasPrefix(command, codexMailboxHookMarker) {
		t.Fatalf("command = %s", command)
	}
	if states := subagentsGet(codex, "hooks", "state").(map[string]any); len(states) != 1 {
		t.Fatalf("states = %v", states)
	}
}

func TestClaudeDelegationLaunchesFromACheckoutAfterRemoteProfileRepair(t *testing.T) {
	skipOnWindows(t, windowsPosixIntegrationFixture)
	for _, check := range []struct {
		role    core.SubagentMcpRole
		oldRoot string
	}{
		{core.SubagentMcpRoleParent, ".local/share/hel/profiles/session"},
		{core.SubagentMcpRoleParent, ".local/share/hel/workers/session"},
		{core.SubagentMcpRoleChild, "/previous-target/workers/session"},
		{core.SubagentMcpRoleMessageOnly, "/previous-target/workers/session"},
	} {
		// The fake server connects to the socket by its full path, so the
		// directory is short as Rust's tempdir is (sun_path holds 108 bytes).
		temp, err := os.MkdirTemp(testShortTempRoot(), "mj-delegation")
		subagentsMust(t, err)
		t.Cleanup(func() { os.RemoveAll(temp) })
		root := filepath.Join(temp, "worker with spaces")
		home := filepath.Join(root, "profile")
		checkout := filepath.Join(temp, "checkout")
		for _, directory := range []string{root, home, checkout} {
			subagentsMust(t, os.Mkdir(directory, 0o777))
		}
		worker := filepath.Join(root, "hel")
		subagentsWrite(t, worker, `#!/usr/bin/env python3
import socket, sys
assert sys.argv[1:3] == ['worker', 'subagent-mcp']
assert sys.argv[sys.argv.index('--harness') + 1] == 'claude'
with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as connection:
    connection.connect(sys.argv[sys.argv.index('--socket') + 1])
    assert connection.recv(64) == b'connected'
print(sys.argv[sys.argv.index('--role') + 1])
`)
		subagentsMust(t, os.Chmod(worker, 0o700))
		// A registration an earlier controller staged with home-relative
		// paths from another target.
		original := map[string]any{
			"userSetting": "retained",
			"mcpServers": map[string]any{
				"user-server": map[string]any{"command": "user-tool"},
				"mj-agents": map[string]any{
					"type":       "stdio",
					"alwaysLoad": true,
					"command":    filepath.Join(check.oldRoot, "hel"),
					"args": []any{"worker", "subagent-mcp", "--socket",
						filepath.Join(check.oldRoot, SubagentSocket),
						"--harness", "claude", "--role", "parent"},
				},
			},
		}
		path := filepath.Join(home, ".claude.json")
		body, err := json.Marshal(original)
		subagentsMust(t, err)
		subagentsWrite(t, path, string(body))
		configure := func() {
			_, err := configureClaudeSubagentMCP(root, "session", home, subagentsRole(check.role), true, true, true, false)
			subagentsMust(t, err)
		}
		configure()
		first := subagentsRead(t, path)
		configure()
		if subagentsRead(t, path) != first {
			t.Fatal("a repeat registration must leave the profile as it is")
		}
		var config map[string]any
		subagentsMust(t, json.Unmarshal([]byte(first), &config))
		if config["userSetting"] != "retained" {
			t.Fatalf("config = %v", config)
		}
		if !reflect.DeepEqual(subagentsGet(config, "mcpServers", "user-server"), subagentsGet(original, "mcpServers", "user-server")) {
			t.Fatalf("config = %v", config)
		}
		server := subagentsGet(config, "mcpServers", "mj-agents")
		if subagentsGet(server, "alwaysLoad") != true {
			t.Fatalf("server = %v", server)
		}
		socket, err := core.BindUnixListener(filepath.Join(root, SubagentSocket))
		subagentsMust(t, err)
		command := exec.Command(subagentsGet(server, "command").(string), subagentsStrings(subagentsGet(server, "args"))...)
		command.Dir = checkout
		accepted := make(chan error, 1)
		go func() {
			subagentsMust(t, socket.SetDeadline(time.Now().Add(10*time.Second)))
			connection, err := socket.Accept()
			if err != nil {
				accepted <- err
				return
			}
			defer connection.Close()
			_, err = connection.Write([]byte("connected"))
			accepted <- err
		}()
		output, err := core.RunBounded(context.Background(), command, 64*1024, 10*time.Second)
		subagentsMust(t, err)
		subagentsMust(t, <-accepted)
		socket.Close()
		if !output.Status.Success() {
			t.Fatalf("%s", output.Stderr)
		}
		if got := strings.TrimSpace(string(output.Stdout)); got != check.role.ID() {
			t.Fatalf("role = %s", got)
		}
	}
}

func TestConfiguredMcpServersReplaceOnlyTheEntriesMjolnirWrote(t *testing.T) {
	server := func(name string) core.ReviewMcpServer {
		return core.ReviewMcpServer{Name: name, Command: "npx", Args: []string{"-y"}, Env: map[string]string{"MCP_KEY": "value"}}
	}
	for _, entry := range []struct {
		harness core.HarnessKind
		file    string
	}{
		{core.HarnessKindClaude, ".claude.json"},
		{core.HarnessKindKimi, "mcp.json"},
	} {
		root := t.TempDir()
		home := filepath.Join(root, "profile")
		subagentsMust(t, os.Mkdir(home, 0o777))
		subagentsWrite(t, filepath.Join(home, entry.file), `{"mcpServers":{"person":{"command":"keep"}}}`)
		subagentsMust(t, configureExtraMCPProfile(root, "session", home, entry.harness, []core.ReviewMcpServer{server("context7")}))
		config := subagentsJSONFile(t, filepath.Join(home, entry.file))
		if got := subagentsGet(config, "mcpServers", "person", "command"); got != "keep" {
			t.Fatalf("%v: the person's entry was lost: %v", entry.harness, config)
		}
		if got := subagentsGet(config, "mcpServers", "context7", "command"); got != "npx" {
			t.Fatalf("%v: %v", entry.harness, config)
		}
		if got := subagentsGet(config, "mcpServers", "context7", "env", "MCP_KEY"); got != "value" {
			t.Fatalf("%v: %v", entry.harness, config)
		}
		if entry.harness == core.HarnessKindKimi {
			if subagentsGet(config, "mcpServers", "context7", "transport") != "stdio" ||
				subagentsGet(config, "mcpServers", "context7", "runtime_id") != "local" {
				t.Fatalf("kimi entry: %v", config)
			}
		} else if subagentsGet(config, "mcpServers", "context7", "type") != "stdio" {
			t.Fatalf("claude entry: %v", config)
		}

		// A later configuration replaces the record instead of leaving the
		// removed server behind, and the person's entry survives.
		subagentsMust(t, configureExtraMCPProfile(root, "session", home, entry.harness, []core.ReviewMcpServer{server("playwright")}))
		config = subagentsJSONFile(t, filepath.Join(home, entry.file))
		if subagentsGet(config, "mcpServers", "context7") != nil {
			t.Fatalf("%v: the removed server stayed: %v", entry.harness, config)
		}
		if got := subagentsGet(config, "mcpServers", "playwright", "command"); got != "npx" {
			t.Fatalf("%v: %v", entry.harness, config)
		}
		if got := subagentsGet(config, "mcpServers", "person", "command"); got != "keep" {
			t.Fatalf("%v: %v", entry.harness, config)
		}

		subagentsMust(t, configureExtraMCPProfile(root, "session", home, entry.harness, nil))
		config = subagentsJSONFile(t, filepath.Join(home, entry.file))
		servers, _ := subagentsGet(config, "mcpServers").(map[string]any)
		if len(servers) != 1 || subagentsGet(config, "mcpServers", "person", "command") != "keep" {
			t.Fatalf("%v: %v", entry.harness, config)
		}
	}
}

// A record serde would refuse (a null, or a null among the names) counts as
// empty, so the entries it half-names stay: Rust warns and keeps them, where
// encoding/json read `[null,"a"]` as the names "" and "a" and removed `a`.
func TestAnUnreadableMcpServerRecordIsTreatedAsEmpty(t *testing.T) {
	for _, record := range []string{`null`, `[null,"a"]`, `["a",`, `["a"] trailing`, `{"a":1}`} {
		root := t.TempDir()
		home := filepath.Join(root, "profile")
		subagentsMust(t, os.Mkdir(home, 0o777))
		subagentsWrite(t, filepath.Join(home, ".claude.json"), `{"mcpServers":{"a":{"command":"keep"},"person":{"command":"keep"}}}`)
		subagentsWrite(t, filepath.Join(home, managedMCPServersFile), record)
		subagentsMust(t, configureExtraMCPProfile(root, "session", home, core.HarnessKindClaude, nil))
		config := subagentsJSONFile(t, filepath.Join(home, ".claude.json"))
		for _, name := range []string{"a", "person"} {
			if got := subagentsGet(config, "mcpServers", name, "command"); got != "keep" {
				t.Fatalf("record %s: the entry %s was removed: %v", record, name, config)
			}
		}
	}
}

// subagentsClaudeAllow is the profile's permissions.allow rules.
func subagentsClaudeAllow(t *testing.T, home string) []string {
	t.Helper()
	settings := subagentsJSONFile(t, filepath.Join(home, "settings.json"))
	return subagentsStrings(subagentsGet(settings, "permissions", "allow"))
}

// Hard-won: adc0d368: an upgraded worker failed preparation on a profile staged without the message-only server.
// Hard-won: f9a3130c: a profile staged before message-only sessions kept no send_message through every upgrade.
func TestAMessageOnlySessionGetsSendMessageOnAProfileStagedWithoutIt(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "profile")
	subagentsMust(t, os.Mkdir(home, 0o777))
	// What a controller from before message-only sessions staged: other
	// servers, no `mj-agents`, and no rule for it.
	path := filepath.Join(home, ".claude.json")
	subagentsWrite(t, path, `{"mcpServers":{"other":{"command":"x"}}}`)
	_, err := configureClaudeSubagentMCP(root, "session", home, subagentsRole(core.SubagentMcpRoleMessageOnly), true, true, true, false)
	subagentsMust(t, err)
	config := subagentsJSONFile(t, path)
	if subagentsGet(config, "mcpServers", "other", "command") != "x" {
		t.Fatalf("config = %v", config)
	}
	args := subagentsStrings(subagentsGet(config, "mcpServers", "mj-agents", "args"))
	role := slices.Index(args, "--role") + 1
	if args[role] != "message_only" {
		t.Fatalf("args = %q", args)
	}
	// A message-only session is top-level, so it also has the Decision Card
	// tools; every tool its server lists has a rule.
	if allow := subagentsClaudeAllow(t, home); !slices.Equal(allow, []string{
		"mcp__mj-agents__send_message", "mcp__mj-agents__fetch", "mcp__mj-agents__read_remote",
		"mcp__mj-agents__propose_decision", "mcp__mj-agents__append_decision_context", "mcp__mj-agents__withdraw_decision",
		"mcp__mj-agents__ask_oracle", "mcp__mj-util__park",
	}) {
		t.Fatalf("allow = %q", allow)
	}

	// Losing the role removes the server; the person's servers stay.
	_, err = configureClaudeSubagentMCP(root, "session", home, nil, true, true, true, false)
	subagentsMust(t, err)
	config = subagentsJSONFile(t, path)
	if subagentsGet(config, "mcpServers", "mj-agents") != nil || subagentsGet(config, "mcpServers", "other", "command") != "x" {
		t.Fatalf("config = %v", config)
	}

	// A session with no role gets only the utility server.
	bare := t.TempDir()
	bareHome := filepath.Join(bare, "profile")
	subagentsMust(t, os.Mkdir(bareHome, 0o777))
	_, err = configureClaudeSubagentMCP(bare, "session", bareHome, nil, true, true, true, false)
	subagentsMust(t, err)
	servers := subagentsGet(subagentsJSONFile(t, filepath.Join(bareHome, ".claude.json")), "mcpServers").(map[string]any)
	if allow := subagentsClaudeAllow(t, bareHome); len(servers) != 1 || servers["mj-util"] == nil || !slices.Equal(allow, []string{"mcp__mj-util__park"}) {
		t.Fatalf("servers = %v, allow = %q", servers, allow)
	}
}

// TestTheClaudeProfileAllowsItsOwnSubAgentTools: launch finding R11-1: a
// Claude child on a model without Auto mode ran in Accept edits, and Claude
// asked a person before it would run the child's own `handback`, so the
// child could not report without one. The settings allow every tool the
// role's `mj-agents` server lists, whatever the mode, and keep the person's
// own settings and rules.
//
// Hard-won: 91244ea: a Claude child asked the person for permission before its own handback
func TestTheClaudeProfileAllowsItsOwnSubAgentTools(t *testing.T) {
	profile := func() string {
		root := t.TempDir()
		subagentsMust(t, os.Mkdir(filepath.Join(root, "profile"), 0o777))
		return root
	}
	configure := func(root string, role core.SubagentMcpRole, subtle bool) (map[string]any, map[string]any, []string) {
		home := filepath.Join(root, "profile")
		// Only a session that owns its workspace is granted the oracle
		// (OracleLaunchEnabled), which an ordinary child does not.
		oracle := role != core.SubagentMcpRoleChild
		_, err := configureClaudeSubagentMCP(root, "session", home, &role, oracle, true, subtle, false)
		subagentsMust(t, err)
		settings := subagentsJSONFile(t, filepath.Join(home, "settings.json"))
		config := subagentsJSONFile(t, filepath.Join(home, ".claude.json"))
		return settings, config, subagentsStrings(subagentsGet(settings, "permissions", "allow"))
	}

	// Children can hand back and fetch without asking the person.
	root := profile()
	subagentsWrite(t, filepath.Join(root, "profile/settings.json"), `{"model":"opus","permissions":{"allow":["Bash(ls:*)"],"deny":["WebFetch"]}}`)
	settings, _, allow := configure(root, core.SubagentMcpRoleChild, true)
	if !slices.Equal(allow, []string{"Bash(ls:*)", "mcp__mj-agents__handback", "mcp__mj-agents__fetch", "mcp__mj-agents__read_remote", "mcp__mj-agents__send_message", "mcp__mj-util__park"}) {
		t.Fatalf("allow = %q", allow)
	}
	if !reflect.DeepEqual(subagentsGet(settings, "permissions", "deny"), []any{"WebFetch"}) || settings["model"] != "opus" {
		t.Fatalf("settings = %v", settings)
	}

	// A parent delegates without asking; a rule the person already has is
	// kept once, in its place.
	root = profile()
	subagentsWrite(t, filepath.Join(root, "profile/settings.json"), `{"permissions":{"allow":["mcp__mj-agents__wait"]}}`)
	_, config, allow := configure(root, core.SubagentMcpRoleParent, true)
	if slices.Contains(subagentsStrings(subagentsGet(config, "mcpServers", "mj-agents", "args")), "--subtle-subagents") {
		t.Fatal("the default stays off the command line")
	}
	if allow[0] != "mcp__mj-agents__wait" {
		t.Fatalf("allow = %q", allow)
	}
	count := 0
	for _, rule := range allow {
		if rule == "mcp__mj-agents__wait" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("allow = %q", allow)
	}
	for _, tool := range []string{"spawn_worker", "spawn_orchestrator", "list_agents", "list_targets", "send_message", "close", "fetch", "read_remote"} {
		if !slices.Contains(allow, "mcp__mj-agents__"+tool) {
			t.Fatalf("%s: %q", tool, allow)
		}
	}
	if slices.ContainsFunc(allow, func(rule string) bool { return strings.HasSuffix(rule, "__handback") }) {
		t.Fatalf("a parent has no handback: %q", allow)
	}

	// With only the straightforward type configured, the parent's server is
	// told so and offers no task type.
	root = profile()
	_, config, _ = configure(root, core.SubagentMcpRoleParent, false)
	args := subagentsStrings(subagentsGet(config, "mcpServers", "mj-agents", "args"))
	if !slices.Equal(args[len(args)-2:], []string{"--subtle-subagents", "false"}) {
		t.Fatalf("args = %q", args)
	}
}

// Hard-won: 5fc951f2e: skipped shared-home registration must report tools unavailable.
func TestTheClaudeRegistrationNeverEditsAProfileThatMayBeThePersonsOwn(t *testing.T) {
	root := t.TempDir()
	own := t.TempDir()
	subagentsWrite(t, filepath.Join(own, ".claude.json"), "{}")
	// An earlier local session linked its profile to the person's home.
	subagentsMust(t, core.InstallDirectoryLink(own, filepath.Join(root, "profile")))
	home := filepath.Join(root, "profile")
	for _, role := range []core.SubagentMcpRole{core.SubagentMcpRoleParent, core.SubagentMcpRoleChild} {
		if _, err := configureClaudeSubagentMCP(root, "session", home, &role, true, true, true, false); err == nil {
			t.Fatalf("%s cannot start without its tools", role)
		}
	}
	registered, err := configureClaudeSubagentMCP(root, "session", home, subagentsRole(core.SubagentMcpRoleMessageOnly), true, true, true, false)
	subagentsMust(t, err)
	if registered {
		t.Fatal("a message-only session starts without its server there")
	}
	if got := subagentsRead(t, filepath.Join(own, ".claude.json")); got != "{}" {
		t.Fatalf("own = %s", got)
	}
	if _, err := os.Stat(filepath.Join(own, "settings.json")); err == nil {
		t.Fatal("the person's settings must not be written")
	}

	// Invalid JSON in a private profile is reported, not replaced.
	root = t.TempDir()
	home = filepath.Join(root, "profile")
	subagentsMust(t, os.Mkdir(home, 0o777))
	for _, broken := range []string{"{", "[]", `{"mcpServers":[]}`} {
		subagentsWrite(t, filepath.Join(home, ".claude.json"), broken)
		if _, err := configureClaudeSubagentMCP(root, "session", home, subagentsRole(core.SubagentMcpRoleMessageOnly), true, true, true, false); err == nil {
			t.Fatalf("%s must be refused", broken)
		}
		if got := subagentsRead(t, filepath.Join(home, ".claude.json")); got != broken {
			t.Fatalf("broken = %s", got)
		}
	}
}

// subagentsTOMLFile decodes a TOML file as generic values.
func subagentsTOMLFile(t *testing.T, path string) map[string]any {
	t.Helper()
	table, err := core.TOMLTableFromStr(subagentsRead(t, path))
	subagentsMust(t, err)
	return table
}

// Hard-won: #1287: direct exposure still allowed blocking waits inside code-mode exec cells.
func TestCodexDelegationProfilePreservesOtherServersAndHandlesUpgradesAndDisable(t *testing.T) {
	for _, role := range []core.SubagentMcpRole{
		core.SubagentMcpRoleParent,
		core.SubagentMcpRoleParent,
		core.SubagentMcpRoleMessageOnly,
		core.SubagentMcpRoleChild,
	} {
		for _, policy := range []core.ExecutionPolicy{core.ExecutionPolicyConfiguredApprovals, core.ExecutionPolicyUnconstrained} {
			root := t.TempDir()
			home := filepath.Join(root, "profile")
			subagentsMust(t, os.Mkdir(home, 0o777))
			path := filepath.Join(home, "config.toml")
			rules := filepath.Join(home, "rules")
			subagentsMust(t, os.Mkdir(rules, 0o777))
			userRule := "prefix_rule(pattern=[\"git\"], decision=\"prompt\")\n"
			subagentsWrite(t, filepath.Join(rules, "user.rules"), userRule)
			originalText := `
model = "parent-model"
[features]
hooks = true
apps = true
[features.code_mode]
enabled = false
excluded_tool_namespaces = ["mcp__user_hidden"]
direct_only_tool_namespaces = ["mcp__user_direct"]
[mcp_servers.user-server]
command = "user-tool"
omit_tools_from = ["direct"]
[mcp_servers.mj-agents]
url = "https://obsolete.invalid"
enabled = false
`
			subagentsWrite(t, path, originalText)
			worker := subagentsExecutable(t)
			if runtime.GOOS == "windows" {
				worker = expectedTestWorker(root)
			}
			socket := filepath.Join(root, SubagentSocket)
			staged, err := configureCodexMCP(root, home, &role, policy)
			subagentsMust(t, err)
			if !staged {
				t.Fatal("the private profile must be configured")
			}
			first := subagentsRead(t, path)
			staged, err = configureCodexMCP(root, home, &role, policy)
			subagentsMust(t, err)
			if !staged || subagentsRead(t, path) != first {
				t.Fatal("a repeat configuration must leave the profile as it is")
			}
			if got := subagentsRead(t, filepath.Join(rules, "user.rules")); got != userRule {
				t.Fatalf("user rule = %s", got)
			}
			config, err := core.TOMLTableFromStr(first)
			subagentsMust(t, err)
			original, err := core.TOMLTableFromStr(originalText)
			subagentsMust(t, err)
			if config["model"] != original["model"] || subagentsGet(config, "features", "hooks") != subagentsGet(original, "features", "hooks") {
				t.Fatalf("config = %v", config)
			}
			// A top-level session keeps the user's features.
			if subagentsGet(config, "features", "apps") != true || subagentsGet(config, "features", "plugins") != nil {
				t.Fatalf("features = %v", config["features"])
			}
			codeMode := subagentsGet(config, "features", "code_mode")
			if subagentsGet(codeMode, "enabled") != false {
				t.Fatalf("code mode = %v", codeMode)
			}
			if !reflect.DeepEqual(subagentsGet(codeMode, "excluded_tool_namespaces"), subagentsGet(original, "features", "code_mode", "excluded_tool_namespaces")) {
				t.Fatalf("code mode = %v", codeMode)
			}
			if got := subagentsStrings(subagentsGet(codeMode, "direct_only_tool_namespaces")); !slices.Equal(got, []string{"mcp__user_direct", "mcp__mj_agents"}) {
				t.Fatalf("namespaces = %q", got)
			}
			if !reflect.DeepEqual(subagentsGet(config, "mcp_servers", "user-server"), subagentsGet(original, "mcp_servers", "user-server")) {
				t.Fatalf("servers = %v", config["mcp_servers"])
			}
			server := subagentsGet(config, "mcp_servers", "mj-agents")
			if subagentsGet(server, "command") != worker {
				t.Fatalf("server = %v", server)
			}
			if got := subagentsStrings(subagentsGet(server, "omit_tools_from")); !slices.Equal(got, []string{"deferred"}) {
				t.Fatalf("server = %v", server)
			}
			if subagentsGet(server, "url") != nil || subagentsGet(server, "enabled") != nil {
				t.Fatalf("server = %v", server)
			}
			expectedArgs := []string{"worker", "subagent-mcp", "--socket", socket, "--harness", "codex", "--role", role.ID()}
			if got := subagentsStrings(subagentsGet(server, "args")); !slices.Equal(got, expectedArgs) {
				t.Fatalf("args = %q", got)
			}
			approval, hasApproval := subagentsGet(server, "default_tools_approval_mode").(string)
			if hasApproval != (policy == core.ExecutionPolicyConfiguredApprovals) || (hasApproval && approval != "approve") {
				t.Fatalf("server = %v", server)
			}
			if role == core.SubagentMcpRoleChild {
				child := func() {
					staged, err := configureCodexMCPProfile(root, "", home, &role, policy, true, false, true, false, false, nil)
					subagentsMust(t, err)
					if !staged {
						t.Fatal("the private profile must be configured")
					}
				}
				child()
				stagedText := subagentsRead(t, path)
				child()
				if subagentsRead(t, path) != stagedText {
					t.Fatal("a repeat child configuration must leave the profile as it is")
				}
				config, err := core.TOMLTableFromStr(stagedText)
				subagentsMust(t, err)
				// The child overrides even the user's explicit setting.
				for _, feature := range codexSubagentDisabledFeatures {
					if subagentsGet(config, "features", feature) != false {
						t.Fatalf("%s = %v", feature, subagentsGet(config, "features", feature))
					}
				}
				if subagentsGet(config, "features", "hooks") != true {
					t.Fatalf("features = %v", config["features"])
				}
				if !reflect.DeepEqual(subagentsGet(config, "mcp_servers", "user-server"), subagentsGet(original, "mcp_servers", "user-server")) {
					t.Fatalf("servers = %v", config["mcp_servers"])
				}
			}
			staged, err = configureCodexMCP(root, home, nil, policy)
			subagentsMust(t, err)
			if !staged {
				t.Fatal("the private profile must be configured")
			}
			disabled := subagentsTOMLFile(t, path)
			if subagentsGet(disabled, "mcp_servers", "mj-agents") != nil {
				t.Fatalf("servers = %v", disabled["mcp_servers"])
			}
			if got := subagentsRead(t, filepath.Join(rules, "user.rules")); got != userRule {
				t.Fatalf("user rule = %s", got)
			}
			if !reflect.DeepEqual(subagentsGet(disabled, "mcp_servers", "user-server"), subagentsGet(original, "mcp_servers", "user-server")) {
				t.Fatalf("servers = %v", disabled["mcp_servers"])
			}
		}
	}
}

func TestCodexDelegationProfileHandlesMissingAndInvalidConfiguration(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "profile")
	subagentsMust(t, os.Mkdir(home, 0o777))
	path := filepath.Join(home, "config.toml")
	configure := func(role *core.SubagentMcpRole) error {
		_, err := configureCodexMCP(root, home, role, core.ExecutionPolicyUnconstrained)
		return err
	}
	subagentsMust(t, configure(nil))
	if _, err := os.Stat(path); err == nil {
		t.Fatal("no role writes no configuration")
	}
	subagentsMust(t, configure(subagentsRole(core.SubagentMcpRoleChild)))
	config := subagentsTOMLFile(t, path)
	if subagentsGet(config, "mcp_servers", "mj-agents", "omit_tools_from", 0) != "deferred" {
		t.Fatalf("config = %v", config)
	}
	if subagentsGet(config, "features", "code_mode", "direct_only_tool_namespaces", 0) != "mcp__mj_agents" {
		t.Fatalf("config = %v", config)
	}
	for _, enabled := range []bool{false, true} {
		subagentsWrite(t, path, fmt.Sprintf("[features]\ncode_mode = %v\n", enabled))
		subagentsMust(t, configure(subagentsRole(core.SubagentMcpRoleParent)))
		config := subagentsTOMLFile(t, path)
		if subagentsGet(config, "features", "code_mode", "enabled") != enabled {
			t.Fatalf("config = %v", config)
		}
		if subagentsGet(config, "features", "code_mode", "direct_only_tool_namespaces", 0) != "mcp__mj_agents" {
			t.Fatalf("config = %v", config)
		}
	}
	for _, broken := range []string{
		"[",
		"mcp_servers = 3",
		"features = 3",
		"[features]\ncode_mode = 3",
		"[features.code_mode]\ndirect_only_tool_namespaces = 3",
	} {
		subagentsWrite(t, path, broken)
		if err := configure(subagentsRole(core.SubagentMcpRoleParent)); err == nil {
			t.Fatalf("%q must be refused", broken)
		}
		if got := subagentsRead(t, path); got != broken {
			t.Fatalf("broken = %q", got)
		}
	}
	remote := filepath.Join(root, "profiles/session")
	subagentsMust(t, os.MkdirAll(remote, 0o777))
	for _, policy := range []core.ExecutionPolicy{core.ExecutionPolicyConfiguredApprovals, core.ExecutionPolicyUnconstrained} {
		for _, role := range []*core.SubagentMcpRole{
			nil,
			subagentsRole(core.SubagentMcpRoleParent),
			subagentsRole(core.SubagentMcpRoleMessageOnly),
			subagentsRole(core.SubagentMcpRoleChild),
		} {
			staged, err := configureCodexMCPProfile(root, "session", remote, role, policy, true, false, false, false, false, nil)
			subagentsMust(t, err)
			if !staged {
				t.Fatal("the session's remote profile is private")
			}
		}
	}
	staged, err := configureCodexMCPProfile(root, "different-session", remote, nil, core.ExecutionPolicyConfiguredApprovals, true, false, false, false, false, nil)
	subagentsMust(t, err)
	if staged {
		t.Fatal("another session's profile is not this session's")
	}
}

// Hard-won: a602a316a5: a linked profiles parent let private-profile writes reach a source profile.
func TestLegacyCodexHomesStayOnAcpWithoutWritingTheUsersProfile(t *testing.T) {
	root := t.TempDir()
	source := t.TempDir()
	path := filepath.Join(source, "config.toml")
	original := "model = \"original\"\n"
	subagentsWrite(t, path, original)
	configure := func(home string, role *core.SubagentMcpRole) bool {
		staged, err := configureCodexMCP(root, home, role, core.ExecutionPolicyConfiguredApprovals)
		subagentsMust(t, err)
		return staged
	}
	sourceUntouched := func() {
		t.Helper()
		if got := subagentsRead(t, path); got != original {
			t.Fatalf("source = %s", got)
		}
		if _, err := os.Stat(filepath.Join(source, "rules")); err == nil {
			t.Fatal("no rules may be written to the source")
		}
	}
	if configure(source, subagentsRole(core.SubagentMcpRoleParent)) {
		t.Fatal("the person's home is not a staged profile")
	}
	staged := filepath.Join(root, "profile")
	subagentsMust(t, core.InstallDirectoryLink(source, staged))
	for _, home := range []string{source, staged} {
		for _, role := range []*core.SubagentMcpRole{subagentsRole(core.SubagentMcpRoleParent), subagentsRole(core.SubagentMcpRoleChild), nil} {
			if configure(home, role) {
				t.Fatalf("%s must not be configured", home)
			}
			sourceUntouched()
		}
	}
	subagentsMust(t, os.Remove(staged))
	subagentsMust(t, os.Mkdir(staged, 0o777))
	if configure(source, subagentsRole(core.SubagentMcpRoleParent)) {
		t.Fatal("the person's home is not a staged profile")
	}
	if got := subagentsRead(t, path); got != original {
		t.Fatalf("source = %s", got)
	}
	if !configure(staged, subagentsRole(core.SubagentMcpRoleParent)) {
		t.Fatal("the real staged profile is configured")
	}
	if info, err := os.Stat(filepath.Join(staged, "config.toml")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("the staged configuration must be written")
	}
	sourceUntouched()

	sourceSession := filepath.Join(source, "session")
	subagentsMust(t, os.Mkdir(sourceSession, 0o777))
	sourceConfig := filepath.Join(sourceSession, "config.toml")
	subagentsWrite(t, sourceConfig, original)
	profiles := filepath.Join(root, "profiles")
	subagentsMust(t, core.InstallDirectoryLink(source, profiles))
	remoteHome := filepath.Join(profiles, "session")
	for _, role := range []*core.SubagentMcpRole{nil, subagentsRole(core.SubagentMcpRoleParent), subagentsRole(core.SubagentMcpRoleChild)} {
		if privateStagedHome(root, "session", remoteHome) {
			t.Fatal("a linked profiles directory is not private")
		}
		staged, err := configureCodexMCPProfile(root, "session", remoteHome, role, core.ExecutionPolicyConfiguredApprovals, true, false, false, false, false, nil)
		subagentsMust(t, err)
		if staged {
			t.Fatal("a linked profiles directory must not be configured")
		}
		if got := subagentsRead(t, sourceConfig); got != original {
			t.Fatalf("source = %s", got)
		}
		if _, err := os.Stat(filepath.Join(sourceSession, "rules")); err == nil {
			t.Fatal("no rules may be written to the source")
		}
	}

	// A link above the real profiles directory still names a private home.
	subagentsMust(t, os.Remove(profiles))
	subagentsMust(t, os.MkdirAll(remoteHome, 0o777))
	ancestor := filepath.Join(source, "worker-alias")
	subagentsMust(t, core.InstallDirectoryLink(root, ancestor))
	if !privateStagedHome(root, "session", filepath.Join(ancestor, "profiles/session")) {
		t.Fatal("a linked ancestor still names a private home")
	}
}

func TestClosedMutationAdmissionRejectsChangesButKeepsObservationsOpen(t *testing.T) {
	root := t.TempDir()
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	if !endpoint.state.state.mutatingAdmissionOpen {
		t.Fatal("admission starts open")
	}
	subagentsMust(t, endpoint.SetMutatingAdmission(false))
	reopened, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	if reopened.state.state.mutatingAdmissionOpen {
		t.Fatal("a closed gate survives reopening")
	}

	mutations := []core.SubagentToolAction{
		core.SubagentToolActionSpawn{
			NoGithubCredentials: false,
			TaskType:            core.SubagentTaskTypeStraightforward,
			TaskName:            "task",
			Instructions:        "work",
			WorkingDirectory:    "",
		},
		core.SubagentToolActionSendInput{ChildSessionID: "child", Message: "continue"},
		core.SubagentToolActionSendMessage{ChildSessionID: "child", Message: "note"},
		core.SubagentToolActionSpawnOrchestrator{
			NoGithubCredentials: false,
			TaskName:            "coordinate",
			Instructions:        "delegate the work",
		},
		core.SubagentToolActionCloseAgent{ChildSessionID: "child"},
	}
	for index, action := range mutations {
		request := subagentsTestRequest(fmt.Sprintf("mutation-%d", index))
		request.Action = action
		accepted, result, _, err := reopened.enqueueMarked(request)
		subagentsMust(t, err)
		if accepted || result == nil || !result.IsError {
			t.Fatalf("%T must be refused: %v %v", action, accepted, result)
		}
	}
	for _, pair := range []struct {
		id     string
		action core.SubagentToolAction
	}{
		{"list", core.SubagentToolActionListAgents{}},
		{"wait", core.SubagentToolActionLegacyWaitAgents{}},
	} {
		request := subagentsTestRequest(pair.id)
		request.Action = pair.action
		accepted, result, _, err := reopened.enqueueMarked(request)
		subagentsMust(t, err)
		if !accepted || result != nil {
			t.Fatalf("%s must be accepted", pair.id)
		}
	}
	if queued, _ := reopened.snapshot(); len(queued) != 2 {
		t.Fatalf("queued = %v", queued)
	}
	subagentsMust(t, reopened.SetMutatingAdmission(true))
	request := subagentsTestRequest("reopened")
	request.Action = core.SubagentToolActionSendMessage{ChildSessionID: "child", Message: "note"}
	accepted, _, _, err := reopened.enqueueMarked(request)
	subagentsMust(t, err)
	if !accepted {
		t.Fatal("a reopened gate accepts mutations")
	}
}

func TestAcceptedMutationRetryRemainsAttachedAfterAdmissionCloses(t *testing.T) {
	root := t.TempDir()
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	accepted := subagentsTestRequest("accepted-before-close")
	accepted.Action = core.SubagentToolActionCloseAgent{ChildSessionID: "child"}
	admitted, _, _, err := endpoint.enqueueMarked(accepted)
	subagentsMust(t, err)
	if !admitted {
		t.Fatal("an open gate accepts the mutation")
	}
	subagentsMust(t, endpoint.SetMutatingAdmission(false))

	admitted, result, _, err := endpoint.enqueueMarked(accepted)
	subagentsMust(t, err)
	if !admitted || result != nil {
		t.Fatal("the retry stays attached to the queued operation")
	}
	queued, _ := endpoint.snapshot()
	if len(queued) != 1 || queued[0].RequestID != "accepted-before-close" {
		t.Fatalf("queued = %v", queued)
	}

	newRequest := subagentsTestRequest("new-after-close")
	newRequest.Action = core.SubagentToolActionCloseAgent{ChildSessionID: "child"}
	admitted, result, _, err = endpoint.enqueueMarked(newRequest)
	subagentsMust(t, err)
	if admitted || result == nil || !result.IsError {
		t.Fatal("a new mutation is refused while the gate is closed")
	}
}

func TestAdmissionStampsWorkerTurnAndReplayCannotRetargetIt(t *testing.T) {
	root := t.TempDir()
	durable, err := openRelay(t, root, "session-123", "test")
	subagentsMust(t, err)
	relay := NewRelayCell(durable)
	func() {
		relay.Write(func(owner *DurableRelay) {

			_, err := owner.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: nil})
			subagentsMust(t, err)
			submitRelay(owner, "original-turn", prompt("first"))
			_, err = owner.ClaimPendingCommands(true)
			subagentsMust(t, err)
		})
	}()
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	endpoint.relay = relay
	report := subagentsTestRequest("handback-request")
	report.Action = core.SubagentToolActionHandback{Message: "original report"}
	forged := "untrusted-forged-turn"
	report.OriginatingCommandID = &forged
	_, err = endpoint.enqueue(report)
	subagentsMust(t, err)
	func() {
		relay.Write(func(owner *DurableRelay) {

			_, err := owner.RecordCommandCompleted("original-turn", core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
			subagentsMust(t, err)
			submitRelay(owner, "replacement-turn", prompt("second"))
			_, err = owner.ClaimPendingCommands(true)
			subagentsMust(t, err)
		})
	}()
	_, err = endpoint.enqueue(report)
	subagentsMust(t, err)
	reopened, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	pending, _ := reopened.snapshot()
	if len(pending) != 1 || pending[0].OriginatingCommandID == nil || *pending[0].OriginatingCommandID != "original-turn" {
		t.Fatalf("pending = %v", pending)
	}
}

// Hard-won: #1450: a handback from a Monitor-woken turn was refused for lack of a turn id.
func TestHandbackAdmissionOwnsTheHarnessTurnInEitherOrder(t *testing.T) {
	for _, opened := range []bool{false, true} {
		root := t.TempDir()
		durable, err := openRelay(t, root, "session-123", "test")
		subagentsMust(t, err)
		relay := NewRelayCell(durable)
		func() {
			relay.Write(func(owner *DurableRelay) {

				owner.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
				_, err := owner.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: nil})
				subagentsMust(t, err)
				if opened {
					subagentsMust(t, owner.openHarnessTurnIfAllowed())
				}
			})
		}()
		endpoint, err := SubagentEndpointOpen(root)
		subagentsMust(t, err)
		endpoint.relay = relay
		report := subagentsTestRequest("harness-handback")
		report.Action = core.SubagentToolActionHandback{Message: "report"}
		_, err = endpoint.enqueue(report)
		subagentsMust(t, err)
		var expected string
		var ok bool
		relay.Write(func(owner *DurableRelay) {
			expected, ok = owner.originatingCommandID()
		})
		if !ok || !strings.HasPrefix(expected, "harness-turn-") {
			t.Fatalf("origin = %q", expected)
		}
		queued, _ := endpoint.snapshot()
		if queued[0].OriginatingCommandID == nil || *queued[0].OriginatingCommandID != expected {
			t.Fatalf("queued = %v", queued)
		}
	}
}

func TestFailedPersistenceNeverPublishesAdmissionOrCompletion(t *testing.T) {
	root := t.TempDir()
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	valid := endpoint.path
	endpoint.path = root // Atomic rename cannot replace a directory.
	if _, err := endpoint.enqueue(subagentsTestRequest("failed-admission")); err == nil {
		t.Fatal("the failed write must be reported")
	}
	if queued, _ := endpoint.snapshot(); len(queued) != 0 {
		t.Fatalf("queued = %v", queued)
	}
	endpoint.path = valid
	_, err = endpoint.enqueue(subagentsTestRequest("accepted-request"))
	subagentsMust(t, err)
	endpoint.path = root
	if _, err := endpoint.Complete(subagentsTestDone("accepted-request")); err == nil {
		t.Fatal("the failed write must be reported")
	}
	pending, results := endpoint.snapshot()
	if len(pending) != 1 || len(results) != 0 {
		t.Fatalf("pending = %v results = %v", pending, results)
	}
}

func TestLegacyQueueDeliveryBitsDecodeWithoutAffectingCompletions(t *testing.T) {
	var queue queueState
	subagentsMust(t, json.Unmarshal([]byte(`{
		"delivered_to_waiter": {"old-wait": false},
		"requests": {"old-wait": {"request_id":"old-wait", "created_at_ms":1, "action":{"action":"wait_agents"}}}
	}`), &queue))
	if _, ok := queue.requests["old-wait"].Action.(core.SubagentToolActionLegacyWaitAgents); !ok {
		t.Fatalf("action = %#v", queue.requests["old-wait"].Action)
	}
	encoded, err := json.Marshal(queue)
	subagentsMust(t, err)
	var value map[string]any
	subagentsMust(t, json.Unmarshal(encoded, &value))
	if _, ok := value["delivered_to_waiter"]; ok {
		t.Fatalf("value = %s", encoded)
	}
}

func TestQueueSurvivesReopenAndReturnsCachedCompletionIdempotently(t *testing.T) {
	directory := t.TempDir()
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	result, err := endpoint.enqueue(subagentsTestRequest("request-1"))
	subagentsMust(t, err)
	if result != nil {
		t.Fatalf("result = %v", result)
	}
	if queued, _ := endpoint.snapshot(); !reflect.DeepEqual(queued, []core.SubagentToolRequest{subagentsTestRequest("request-1")}) {
		t.Fatalf("queued = %v", queued)
	}

	completed := core.SubagentToolResult{RequestID: "request-1", CompletedAtMs: 2, IsError: false, Message: "done"}
	_, err = endpoint.Complete(completed)
	subagentsMust(t, err)

	reopened, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	if queued, _ := reopened.snapshot(); len(queued) != 0 {
		t.Fatalf("queued = %v", queued)
	}
	cached, err := reopened.enqueue(subagentsTestRequest("request-1"))
	subagentsMust(t, err)
	if cached == nil || *cached != completed {
		t.Fatalf("cached = %v", cached)
	}

	subagentsWrite(t, filepath.Join(directory, subagentQueue), `{"requests":{
		"legacy-message":{"originating_command_id":null,"request_id":"legacy-message","created_at_ms":1,
			"action":{"action":"send_message","params":{"child_session_id":"child","message":"continue"}}},
		"cached-input":{"originating_command_id":null,"request_id":"cached-input","created_at_ms":2,
			"action":{"action":"send_input","params":{"child_session_id":"child","message":"continue through the cached alias"}}}
	}}`)
	legacyQueue, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	requests, _ := legacyQueue.snapshot()
	find := func(id string) core.SubagentToolAction {
		for _, request := range requests {
			if request.RequestID == id {
				return request.Action
			}
		}
		t.Fatalf("%s is missing", id)
		return nil
	}
	if action := find("legacy-message"); action != (core.SubagentToolActionSendMessage{ChildSessionID: "child", Message: "continue"}) {
		t.Fatalf("action = %#v", action)
	}
	if action := find("cached-input"); action != (core.SubagentToolActionSendInput{ChildSessionID: "child", Message: "continue through the cached alias"}) {
		t.Fatalf("action = %#v", action)
	}
}

func TestSendInputAcknowledgesStorageWithoutCompletingTheRequest(t *testing.T) {
	directory := t.TempDir()
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	input := subagentsTestRequest("input-1")
	input.Action = core.SubagentToolActionSendInput{ChildSessionID: "starting-child", Message: strings.Repeat("x", 128*1024)}
	client, server := subagentsSocketPair(t)
	defer client.Close()
	served := subagentsServeOnce(server, endpoint.clone())
	body, err := json.Marshal(input)
	subagentsMust(t, err)
	go func() { _, _ = client.Write(append(body, '\n')) }()
	subagentsMust(t, client.SetReadDeadline(time.Now().Add(2*time.Second)))
	line, err := bufio.NewReader(client).ReadString('\n')
	subagentsMust(t, err)
	subagentsMust(t, <-served)
	var reply map[string]any
	subagentsMust(t, json.Unmarshal([]byte(line), &reply))
	var payload map[string]any
	subagentsMust(t, json.Unmarshal([]byte(subagentsGet(reply, "result", "message").(string)), &payload))
	if payload["status"] != "queued" || payload["child_session_id"] != "starting-child" {
		t.Fatalf("payload = %v", payload)
	}
	if _, ok := payload["turn_id"]; ok {
		t.Fatalf("payload = %v", payload)
	}
	reopened, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	queued, results := reopened.snapshot()
	if !reflect.DeepEqual(queued, []core.SubagentToolRequest{input}) || len(results) != 0 {
		t.Fatalf("snapshot = %v %v", queued, results)
	}
	cached, err := reopened.enqueue(input)
	subagentsMust(t, err)
	if cached != nil {
		t.Fatalf("cached = %v", cached)
	}
	completed := subagentsTestDone("input-1")
	_, err = reopened.Complete(completed)
	subagentsMust(t, err)
	final, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	cached, err = final.enqueue(input)
	subagentsMust(t, err)
	if cached == nil || *cached != completed {
		t.Fatalf("cached = %v", cached)
	}
}

// Hard-won: 131223a: sub-agent MCP calls returned accepted placeholders instead of their daemon result.
func TestAResultThatLandsAtOnceAnswersTheSocketCall(t *testing.T) {
	directory := t.TempDir()
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	client, server := subagentsSocketPair(t)
	defer client.Close()
	served := subagentsServeOnce(server, endpoint.clone())
	body, err := json.Marshal(subagentsTestRequest("r1"))
	subagentsMust(t, err)
	_, err = client.Write(append(body, '\n'))
	subagentsMust(t, err)
	deadline := time.Now().Add(2 * time.Second)
	for {
		queued, _ := endpoint.snapshot()
		if slices.ContainsFunc(queued, func(request core.SubagentToolRequest) bool { return request.RequestID == "r1" }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the request never became visible")
		}
		time.Sleep(time.Millisecond)
	}
	completion, err := endpoint.Complete(subagentsTestDone("r1"))
	subagentsMust(t, err)
	if !completion.delivered {
		t.Fatal("the waiting caller receives the result")
	}
	subagentsMust(t, client.SetReadDeadline(time.Now().Add(2*time.Second)))
	line, err := bufio.NewReader(client).ReadString('\n')
	subagentsMust(t, err)
	subagentsMust(t, <-served)
	var reply socketReply
	subagentsMust(t, json.Unmarshal([]byte(line), &reply))
	if reply.Result == nil || *reply.Result != subagentsTestDone("r1") {
		t.Fatalf("reply = %v", reply)
	}
}

// TestAnUnansweredRequestIsAnsweredHereWithWhetherTheDaemonPickedItUp: #1197:
// the MCP server gives up after workermcp.ReplyTimeout. This worker answers
// first, and says whether the daemon has read the queue since the request
// joined it; a read before the request does not count. Rust runs this on tokio's paused
// clock; here the reply budget is shortened instead.
//
// Hard-won: dfd2e32: a stalled daemon launched a queued child after the parent had moved on.
// Hard-won: #1866: a reply completed after the pending answer kept its
// receipt forever, filling the 512-slot admission bound.
func TestAnUnansweredRequestIsAnsweredHereWithWhetherTheDaemonPickedItUp(t *testing.T) {
	for _, daemonReadsIt := range []bool{false, true} {
		directory, err := os.MkdirTemp(testShortTempRoot(), "")
		subagentsMust(t, err)
		t.Cleanup(func() { os.RemoveAll(directory) })
		endpoint, err := SubagentEndpointOpen(directory)
		subagentsMust(t, err)
		endpoint.recordCollection()
		listener := testListenLocal(t, filepath.Join(directory, "test.sock"))
		served := make(chan error, 1)
		go func() {
			stream, err := listener.Accept()
			if err != nil {
				served <- err
				return
			}
			served <- subagentsServeOne(context.Background(), stream, endpoint.clone())
		}()
		client, err := core.ConnectLocalStream(filepath.Join(directory, "test.sock"))
		subagentsMust(t, err)
		request := subagentsTestRequest("r-list")
		ms := time.Now().Add(workermcp.WorkerReplyMargin + 300*time.Millisecond).UnixMilli()
		request.ReplyDeadlineMs = &ms
		body, err := json.Marshal(request)
		subagentsMust(t, err)
		_, err = client.Write(append(body, '\n'))
		subagentsMust(t, err)
		started := time.Now()
		localReportWaitForQueued(t, endpoint, request.RequestID)
		if daemonReadsIt {
			endpoint.recordCollection()
		}
		line, err := bufio.NewReader(client).ReadString('\n')
		subagentsMust(t, err)
		subagentsMust(t, <-served)
		client.Close()
		listener.Close()
		if elapsed := time.Since(started); elapsed >= workermcp.ReplyTimeout {
			t.Fatalf("the worker must answer before the MCP server gives up, took %v", elapsed)
		}
		var reply map[string]any
		subagentsMust(t, json.Unmarshal([]byte(strings.TrimSpace(line)), &reply))
		if reply["accepted"] != true {
			t.Fatalf("reply = %v", reply)
		}
		if _, ok := reply["result"]; ok {
			t.Fatalf("reply = %v", reply)
		}
		daemon, err := json.Marshal(reply["daemon"])
		subagentsMust(t, err)
		var contact workermcp.DaemonContact
		subagentsMust(t, json.Unmarshal(daemon, &contact))
		if contact.PickedUp != daemonReadsIt || contact.LastCollectedSecondsAgo == nil {
			t.Fatalf("reply = %v", reply)
		}
		// The call has ended and nobody will acknowledge the late reply,
		// so it retires on the daemon's acknowledgement alone (#1866).
		_, err = endpoint.Complete(subagentsTestDone("r-list"))
		subagentsMust(t, err)
		subagentsMust(t, endpoint.acknowledgeReplies([]string{"r-list"}))
		if _, err := os.Stat(endpoint.resultPath("r-list")); err == nil {
			t.Fatal("a reply completed after the pending answer still retires")
		}
		endpoint.state.mu.Lock()
		_, callerAcknowledged := endpoint.state.state.callerAcknowledged["r-list"]
		_, daemonAcknowledged := endpoint.state.state.daemonAcknowledged["r-list"]
		endpoint.state.mu.Unlock()
		if !callerAcknowledged || !daemonAcknowledged {
			t.Fatal("a retired reply no longer counts against the admission bound")
		}
	}
}

var subagentsReviewRules = [3]string{
	"mcp__mj-review__request_review",
	"mcp__mj-review__override_review",
	"mcp__mj-review__set_baseline",
}

// subagentsStartCall serves one socket call on its own goroutine and sends
// request on it.
func subagentsStartCall(t *testing.T, endpoint *SubagentEndpoint, request core.SubagentToolRequest) (<-chan error, net.Conn) {
	t.Helper()
	client, server := subagentsSocketPair(t)
	t.Cleanup(func() { client.Close() })
	served := subagentsServeOnce(server, endpoint.clone())
	body, err := json.Marshal(request)
	subagentsMust(t, err)
	_, err = client.Write(append(body, '\n'))
	subagentsMust(t, err)
	return served, client
}

// subagentsReadReply is the test's await of the worker's reply: the timers
// the paused clock reached fire first.
func subagentsReadReply(t *testing.T, client net.Conn, clock *pausedClock) map[string]any {
	t.Helper()
	if clock != nil {
		clock.settle()
	}
	subagentsMust(t, client.SetReadDeadline(time.Now().Add(ioTimeout)))
	line, err := bufio.NewReader(client).ReadString('\n')
	subagentsMust(t, err)
	var reply map[string]any
	subagentsMust(t, json.Unmarshal([]byte(strings.TrimSpace(line)), &reply))
	return reply
}

func subagentsWaitQueued(endpoint *SubagentEndpoint, requestID string) {
	for {
		queued, _ := endpoint.snapshot()
		if slices.ContainsFunc(queued, func(request core.SubagentToolRequest) bool { return request.RequestID == requestID }) {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func subagentsRefusalPayload(t *testing.T, reply map[string]any) map[string]any {
	t.Helper()
	message, ok := subagentsGet(reply, "result", "message").(string)
	if !ok {
		t.Fatalf("a refusal carries the structured payload: %v", reply)
	}
	var payload map[string]any
	subagentsMust(t, json.Unmarshal([]byte(message), &payload))
	return payload
}

func subagentsJoin(t *testing.T, served <-chan error) {
	t.Helper()
	select {
	case err := <-served:
		subagentsMust(t, err)
	case <-time.After(ioTimeout):
		t.Fatal("the socket call did not end")
	}
}

func subagentsFinished(served <-chan error) bool {
	return len(served) > 0
}

// The daemon has been silent for the whole grace, so a daemon-only call is
// refused in 0 ms without joining requests, and one durable incident
// records what was deferred.
func TestDaemonPresenceRefusesAnUnavailableQueueBeforeEnqueue(t *testing.T) {
	directory := t.TempDir()
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	endpoint.presence = presence
	clock.advance(45 * time.Second)

	served, client := subagentsStartCall(t, endpoint, subagentsTestRequest("refused"))
	reply := subagentsReadReply(t, client, clock)
	subagentsJoin(t, served)
	if reply["accepted"] != false {
		t.Fatalf("%v", reply)
	}
	payload := subagentsRefusalPayload(t, reply)
	if payload["status"] != "daemon_unavailable" || payload["tool"] != "list_agents" || payload["accepted"] != false {
		t.Fatalf("%v", payload)
	}
	if seconds, _ := payload["daemon_disconnected_seconds"].(float64); seconds < 45 {
		t.Fatalf("%v", payload)
	}
	if payload["will_notify_on_return"] != true {
		t.Fatalf("%v", payload)
	}
	if text, _ := payload["error"].(string); !strings.Contains(text, "returned no result and changed nothing") {
		t.Fatalf("%v", payload)
	}
	if queued, _ := endpoint.snapshot(); len(queued) != 0 {
		t.Fatalf("nothing was queued: %v", queued)
	}
	if _, err := os.Stat(filepath.Join(directory, DaemonReturnNoticeFile)); err != nil {
		t.Fatal(err)
	}
}

// A 30-second daemon restart stays transparent; a request is withdrawn only
// after the whole 45-second grace, and its send/review bookkeeping leaves
// with it.
func TestDaemonPresenceWithdrawsAnUnclaimedRequestOnlyAfterTheGrace(t *testing.T) {
	directory := t.TempDir()
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	endpoint.presence = presence
	served, client := subagentsStartCall(t, endpoint, subagentsTestRequest("withdraw-me"))
	subagentsWaitQueued(endpoint, "withdraw-me")
	endpoint.state.mu.Lock()
	state := &endpoint.state.state
	state.unconfirmedSendOrder["child"] = append(state.unconfirmedSendOrder["child"], [2]string{"withdraw-me", "event"})
	state.pendingLocalReviewRequests["withdraw-me"] = struct{}{}
	endpoint.state.mu.Unlock()

	clock.advance(30 * time.Second)
	clock.settle()
	if subagentsFinished(served) {
		t.Fatal("a routine 30 s restart must not withdraw a request")
	}
	clock.advance(15 * time.Second)
	reply := subagentsReadReply(t, client, clock)
	subagentsJoin(t, served)
	if reply["accepted"] != false {
		t.Fatalf("%v", reply)
	}
	payload := subagentsRefusalPayload(t, reply)
	if payload["status"] != "daemon_unavailable" {
		t.Fatalf("%v", payload)
	}
	if seconds, _ := payload["daemon_disconnected_seconds"].(float64); seconds < 45 {
		t.Fatalf("%v", payload)
	}
	if queued, _ := endpoint.snapshot(); len(queued) != 0 {
		t.Fatalf("the request was withdrawn: %v", queued)
	}
	endpoint.state.mu.Lock()
	defer endpoint.state.mu.Unlock()
	if len(state.unconfirmedSendOrder) != 0 || len(state.pendingLocalReviewRequests) != 0 || len(state.answeredWithoutAck) != 0 {
		t.Fatalf("%+v", *state)
	}
	if _, err := os.Stat(filepath.Join(directory, DaemonReturnNoticeFile)); err != nil {
		t.Fatal(err)
	}
}

func subagentsSpawnRequest(id string) core.SubagentToolRequest {
	return core.SubagentToolRequest{
		RequestID:   id,
		CreatedAtMs: 1,
		Action: core.SubagentToolActionSpawn{
			NoGithubCredentials: false,
			TaskName:            "upgrade-probe",
			Instructions:        "do the work",
			TaskType:            core.SubagentTaskTypeStraightforward,
			WorkingDirectory:    "",
			Files:               []core.FileSourceRanges{},
		},
	}
}

func subagentsTestRelay(t *testing.T, directory string) *RelayCell {
	t.Helper()
	relay, err := openRelay(t, directory, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "test")
	subagentsMust(t, err)
	return NewRelayCell(relay)
}

// subagentsWoken is tokio's try_recv on the dispatch wake: whether a wake
// is waiting, taking it.
func subagentsWoken(wake *dispatchWakeChannel) bool {
	select {
	case <-wake.wakes:
		return true
	default:
		return false
	}
}

// subagentsReturnedEvents are the journaled daemon-return wakes.
func subagentsReturnedEvents(relay *RelayCell) []core.MailboxEvent {
	return RelayWriteValue(relay, func(owner *DurableRelay) []core.MailboxEvent {

		var returned []core.MailboxEvent
		for _, event := range owner.pendingMailboxEvents() {
			if strings.HasPrefix(event.Key, "daemon-returned-") {
				returned = append(returned, event)
			}
		}
		return returned
	})
}

// A routine daemon upgrade takes up to 35 seconds and must stay invisible
// at the worker: a daemon-only call admitted while the link is down
// completes normally after the reconnect, and nothing arms a return notice
// or journals a wake.
func TestDaemonPresenceKeepsAThirtySecondUpgradeTransparentAtTheWorker(t *testing.T) {
	directory := t.TempDir()
	relay := subagentsTestRelay(t, directory)
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	endpoint.relay = relay
	endpoint.presence = presence
	served, client := subagentsStartCall(t, endpoint, subagentsSpawnRequest("upgrading"))
	subagentsWaitQueued(endpoint, "upgrading")

	// Opening SQLite plus recovery plus SSH connect takes 10-35 s.
	clock.advance(30 * time.Second)
	clock.settle()
	if subagentsFinished(served) {
		t.Fatal("a 30 s routine restart must keep the caller waiting")
	}

	wake := newDispatchWakeChannel()
	connection := presence.connect()
	daemonQueueResumed(presence, connection.ConnectionID(), true, relay, wake)
	_, err = endpoint.Complete(subagentsTestDone("upgrading"))
	subagentsMust(t, err)
	reply := subagentsReadReply(t, client, clock)
	subagentsJoin(t, served)
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	if subagentsGet(reply, "result", "request_id") != "upgrading" {
		t.Fatalf("the caller receives the real completion, not a refusal: %v", reply)
	}
	if subagentsWoken(wake) {
		t.Fatal("a transparent upgrade must not journal a return wake")
	}
	if _, err := os.Stat(filepath.Join(directory, DaemonReturnNoticeFile)); err == nil {
		t.Fatal("no return notice is armed")
	}
	var pending int
	relay.Write(func(owner *DurableRelay) {
		pending = len(owner.pendingMailboxEvents())
	})
	if pending != 0 {
		t.Fatalf("pending mailbox events = %d", pending)
	}
}

// A controller connection that stays open but sends nothing (a half-open
// SSH proxy) is detected at the grace boundary. The unclaimed call is
// withdrawn, the next call refuses immediately, and reconnecting drains both
// refused tools in one coalesced wake.
func TestDaemonPresenceWithdrawsThroughAHalfOpenLinkAndWakesOnceOnReturn(t *testing.T) {
	directory := t.TempDir()
	relay := subagentsTestRelay(t, directory)
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	// The connection stays open; only heartbeats are missing.
	connection := presence.connect()
	presence.queueDrained(connection.ConnectionID())
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	endpoint.relay = relay
	endpoint.presence = presence
	served, client := subagentsStartCall(t, endpoint, subagentsSpawnRequest("half-open"))
	subagentsWaitQueued(endpoint, "half-open")

	clock.advance(44 * time.Second)
	// No settle before this check: settling would hand the reached timers
	// their firing, and the only pending timer is the grace boundary itself.
	if subagentsFinished(served) {
		t.Fatal("44 s of silence is still inside the grace")
	}
	clock.advance(time.Second)
	reply := subagentsReadReply(t, client, clock)
	subagentsJoin(t, served)
	payload := subagentsRefusalPayload(t, reply)
	if payload["status"] != "daemon_unavailable" || payload["tool"] != "spawn_worker" || payload["accepted"] != false {
		t.Fatalf("%v", payload)
	}
	noticeFile := filepath.Join(directory, DaemonReturnNoticeFile)
	notice := readDaemonReturnNotice(t, noticeFile)
	if !slices.Equal(notice.BlockedTools, []string{"spawn_worker"}) {
		t.Fatalf("blocked tools = %q", notice.BlockedTools)
	}

	// A second daemon-only call is refused before it joins the queue, so it
	// never waits out another grace period.
	served, client = subagentsStartCall(t, endpoint, subagentsTestRequest("list-now"))
	reply = subagentsReadReply(t, client, clock)
	subagentsJoin(t, served)
	queued, _ := endpoint.snapshot()
	if slices.ContainsFunc(queued, func(request core.SubagentToolRequest) bool { return request.RequestID == "list-now" }) {
		t.Fatal("a refused call never joins the durable queue")
	}
	payload = subagentsRefusalPayload(t, reply)
	if payload["status"] != "daemon_unavailable" || payload["tool"] != "list_agents" {
		t.Fatalf("%v", payload)
	}
	notice = readDaemonReturnNotice(t, noticeFile)
	if !slices.Equal(notice.BlockedTools, []string{"list_agents", "spawn_worker"}) {
		t.Fatalf("both refused tools belong to one incident: %q", notice.BlockedTools)
	}

	// One drain takes the whole incident and journals one wake.
	wake := newDispatchWakeChannel()
	reconnected := presence.connect()
	daemonQueueResumed(presence, reconnected.ConnectionID(), true, relay, wake)
	if noticeExists(noticeFile) {
		t.Fatal("the flushed incident is removed")
	}
	if !subagentsWoken(wake) {
		t.Fatal("the dispatcher was poked")
	}
	returned := subagentsReturnedEvents(relay)
	if len(returned) != 1 {
		t.Fatalf("returned wakes = %d", len(returned))
	}
	plain, ok := returned[0].Body.(core.MailboxEventBodyPlainText)
	if !ok {
		t.Fatal("the return wake is plain text")
	}
	if !strings.Contains(plain.Text, "spawn_worker") || !strings.Contains(plain.Text, "list_agents") {
		t.Fatal(plain.Text)
	}
	if !strings.Contains(plain.Text, "can now be retried") {
		t.Fatal(plain.Text)
	}

	// A second drain cannot journal the taken incident again.
	daemonQueueResumed(presence, reconnected.ConnectionID(), true, relay, wake)
	if subagentsWoken(wake) {
		t.Fatal("a second drain pokes nothing")
	}
	if got := len(subagentsReturnedEvents(relay)); got != 1 {
		t.Fatalf("returned wakes = %d", got)
	}
}

// A request behind a healthy connected daemon's busy lane is never
// withdrawn: the ordinary 110-second worker wait still applies.
func TestDaemonPresenceKeepsWaitingBehindAConnectedBusyLane(t *testing.T) {
	directory := t.TempDir()
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	queue := presence.connect()
	presence.queueDrained(queue.ConnectionID())
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	endpoint.presence = presence
	served, client := subagentsStartCall(t, endpoint, subagentsTestRequest("busy-lane"))
	subagentsWaitQueued(endpoint, "busy-lane")

	// The observer keeps refreshing its live connection while the daemon's
	// busy lane holds the request. Five 15-second steps prove the 60-second
	// mark is crossed, not merely approached.
	for range 5 {
		clock.advance(15 * time.Second)
		presence.queueWaitSeen(queue.ConnectionID())
		presence.requestSeen(queue.ConnectionID())
		clock.settle()
		if subagentsFinished(served) {
			t.Fatal("a fresh connected link must keep today's wait for lane queueing")
		}
		queued, _ := endpoint.snapshot()
		if !slices.ContainsFunc(queued, func(request core.SubagentToolRequest) bool { return request.RequestID == "busy-lane" }) {
			t.Fatalf("an unclaimed request behind a connected lane stays queued past 60 s: %v", queued)
		}
	}
	if presence.isQueueUnavailableNow() {
		t.Fatal("a connected lane keeps the queue available")
	}
	_, err = endpoint.Complete(subagentsTestDone("busy-lane"))
	subagentsMust(t, err)
	reply := subagentsReadReply(t, client, clock)
	subagentsJoin(t, served)
	if subagentsGet(reply, "result", "request_id") != "busy-lane" {
		t.Fatalf("%v", reply)
	}
}

// The queue wait can wake just before a daemon poll takes the queue lock.
// The serialized decision must then observe that live poll and keep waiting
// instead of withdrawing a request the daemon is already reading.
func TestDaemonPresenceKeepsWaitingWhenAPollReconnectsBeforeWithdrawal(t *testing.T) {
	directory := t.TempDir()
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	endpoint.presence = presence
	_, err = endpoint.enqueue(subagentsTestRequest("still-connected"))
	subagentsMust(t, err)
	clock.advance(45 * time.Second)
	if !presence.isQueueUnavailableNow() {
		t.Fatal("the queue is unavailable after the grace")
	}

	// The daemon's poll started between the wait waking and this decision.
	poll := presence.connect()
	presence.queuePollStarted(poll.ConnectionID())
	reply, err := endpoint.answerUnavailable("still-connected", "list_agents", presence, false)
	subagentsMust(t, err)
	if _, ok := reply.(unavailableReplyStillConnected); !ok {
		t.Fatalf("%#v", reply)
	}
	endpoint.state.mu.Lock()
	defer endpoint.state.mu.Unlock()
	state := &endpoint.state.state
	_, queued := state.requests["still-connected"]
	_, answered := state.answeredWithoutAck["still-connected"]
	_, claimed := state.claimedRequests["still-connected"]
	if !queued || answered || claimed {
		t.Fatalf("queued %v answered %v claimed %v", queued, answered, claimed)
	}
}

// A claimed request that may have taken effect survives a worker restart, is
// never withdrawn, and its outcome-unknown answer transfers the caller
// receipt so the reply retires once the daemon acknowledges it.
func TestDaemonPresenceNeverWithdrawsAClaimedRequestAndRetiresItsReceipt(t *testing.T) {
	directory := t.TempDir()
	endpoint, err := SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	_, err = endpoint.enqueue(subagentsContentFetch("claimed"))
	subagentsMust(t, err)
	claims, err := endpoint.claimRequests([]string{"claimed"})
	subagentsMust(t, err)
	if !slices.Equal(claims.claimed, []string{"claimed"}) || len(claims.peerAcceptedRequestIDs) != 0 {
		t.Fatalf("%+v", claims)
	}
	endpoint, err = SubagentEndpointOpen(directory)
	subagentsMust(t, err)
	endpoint.state.mu.Lock()
	_, durable := endpoint.state.state.claimedRequests["claimed"]
	endpoint.state.mu.Unlock()
	if !durable {
		t.Fatal("a claim is durable across a worker restart")
	}
	relay := subagentsTestRelay(t, directory)
	endpoint.relay = relay
	clock := newPausedClock()
	presence := openDaemonPresenceOn(directory, 45*time.Second, clock)
	endpoint.presence = presence
	clock.advance(45 * time.Second)

	served, client := subagentsStartCall(t, endpoint, subagentsContentFetch("claimed"))
	reply := subagentsReadReply(t, client, clock)
	subagentsJoin(t, served)
	if reply["accepted"] != true {
		t.Fatalf("%v", reply)
	}
	payload := subagentsRefusalPayload(t, reply)
	if payload["status"] != "daemon_unavailable_outcome_unknown" || payload["accepted"] != true ||
		payload["claimed"] != true || payload["request_id"] != "claimed" {
		t.Fatalf("%v", payload)
	}
	queued, _ := endpoint.snapshot()
	if !slices.ContainsFunc(queued, func(request core.SubagentToolRequest) bool { return request.RequestID == "claimed" }) {
		t.Fatal("a claimed request stays queued for the returning daemon")
	}
	endpoint.state.mu.Lock()
	_, answered := endpoint.state.state.answeredWithoutAck["claimed"]
	endpoint.state.mu.Unlock()
	if !answered {
		t.Fatal("the outcome-unknown answer is recorded")
	}
	// The return notice says the outcome is unknown, not that the call is
	// safe to blind-retry.
	noticeFile := filepath.Join(directory, DaemonReturnNoticeFile)
	notice := readDaemonReturnNotice(t, noticeFile)
	if len(notice.BlockedTools) != 0 {
		t.Fatalf("blocked tools = %q", notice.BlockedTools)
	}
	if !slices.Equal(notice.UnknownOutcomeTools, []string{"fetch"}) {
		t.Fatalf("unknown-outcome tools = %q", notice.UnknownOutcomeTools)
	}
	if !notice.NeedsSubagentQueue {
		t.Fatal("the notice needs the sub-agent queue")
	}

	_, err = endpoint.Complete(subagentsTestDone("claimed"))
	subagentsMust(t, err)
	endpoint.state.mu.Lock()
	_, acknowledged := endpoint.state.state.callerAcknowledged["claimed"]
	_, stillAnswered := endpoint.state.state.answeredWithoutAck["claimed"]
	remainingClaims := len(endpoint.state.state.claimedRequests)
	endpoint.state.mu.Unlock()
	if !acknowledged || stillAnswered || remainingClaims != 0 {
		t.Fatalf("acknowledged %v, answered %v, claims %d", acknowledged, stillAnswered, remainingClaims)
	}
	subagentsMust(t, endpoint.acknowledgeReplies([]string{"claimed"}))
	if _, err := os.Stat(endpoint.resultPath("claimed")); err == nil {
		t.Fatal("the receipt retires once both acknowledgements are present")
	}

	// The returning daemon delivers exactly one coalesced wake and its file
	// is removed only after that wake is journaled.
	wake := newDispatchWakeChannel()
	reconnected := presence.connect()
	daemonQueueResumed(presence, reconnected.ConnectionID(), true, relay, wake)
	if noticeExists(noticeFile) {
		t.Fatal("the flushed incident is removed")
	}
	if !subagentsWoken(wake) {
		t.Fatal("the dispatcher was poked")
	}
	returned := subagentsReturnedEvents(relay)
	if len(returned) != 1 {
		t.Fatalf("returned wakes = %d", len(returned))
	}
	plain, ok := returned[0].Body.(core.MailboxEventBodyPlainText)
	if !ok {
		t.Fatal("the return wake is plain text")
	}
	if !strings.Contains(plain.Text, "fetch") || !strings.Contains(plain.Text, "outcome is unknown") {
		t.Fatal(plain.Text)
	}
	daemonQueueResumed(presence, reconnected.ConnectionID(), true, relay, wake)
	if subagentsWoken(wake) {
		t.Fatal("a second drain pokes nothing")
	}
}

func reviewGateStagedProfile(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "profile")
	subagentsMust(t, os.Mkdir(home, 0o777))
	return root, home
}

func reviewGateClaudeFiles(t *testing.T, home string) (map[string]any, []string) {
	t.Helper()
	config := subagentsJSONFile(t, filepath.Join(home, ".claude.json"))
	return config, subagentsClaudeAllow(t, home)
}

func reviewGateCodexServers(t *testing.T, home string) map[string]any {
	t.Helper()
	config := subagentsTOMLFile(t, filepath.Join(home, "config.toml"))
	return config["mcp_servers"].(map[string]any)
}

func TestClaudePrivateProfileSubscribeIsDeferredAndCleansStaleServers(t *testing.T) {
	root, home := reviewGateStagedProfile(t)
	subagentsMust(t, os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"mj-claude":{"command":"old"}}}`), 0o666))
	registered, err := configureClaudeSubagentMCPWithGithub(root, "session", home, nil, false, false, true, false, true)
	subagentsMust(t, err)
	if !registered {
		t.Fatal("a subscribing launch registered no server")
	}
	config, allow := reviewGateClaudeFiles(t, home)
	servers := config["mcpServers"].(map[string]any)
	if _, ok := servers["mj-claude"]; ok {
		t.Fatal("the legacy server stayed")
	}
	if _, ok := servers["mj-util"].(map[string]any)["alwaysLoad"]; ok {
		t.Fatal("the utility server is always loaded")
	}
	if !slices.Contains(subagentsStrings(subagentsGet(servers, "mj-util", "args")), "--github-subscribe") {
		t.Fatalf("servers = %v", servers)
	}
	if !slices.Contains(allow, "mcp__mj-util__gh_subscribe") {
		t.Fatalf("allow = %q", allow)
	}
	registered, err = configureClaudeSubagentMCPWithGithub(root, "session", home, nil, false, false, true, false, false)
	subagentsMust(t, err)
	if !registered {
		t.Fatal("the utility server went away with the gate")
	}
	config, allow = reviewGateClaudeFiles(t, home)
	if slices.Contains(subagentsStrings(subagentsGet(config, "mcpServers", "mj-util", "args")), "--github-subscribe") {
		t.Fatal("the subscription tools stayed offered")
	}
	if slices.Contains(allow, "mcp__mj-util__gh_subscribe") || !slices.Contains(allow, "mcp__mj-util__park") {
		t.Fatalf("allow = %q", allow)
	}
}

// Hard-won: 32d96d199: review registration required granting the delegation role.
func TestTheReviewServerIsRegisteredForEveryRoleWhenTheLaunchOffersReviewTools(t *testing.T) {
	for _, role := range []core.SubagentMcpRole{
		core.SubagentMcpRoleParent,
		core.SubagentMcpRoleChild,
		core.SubagentMcpRoleMessageOnly,
		core.SubagentMcpRoleFetchOnly,
	} {
		for _, tools := range []bool{false, true} {
			expected := tools
			root, home := reviewGateStagedProfile(t)
			_, err := configureClaudeSubagentMCP(root, "session", home, &role, true, true, true, tools)
			subagentsMust(t, err)
			config, allow := reviewGateClaudeFiles(t, home)
			servers := config["mcpServers"].(map[string]any)
			// Delegation tools stay always loaded and carry no review state.
			if subagentsGet(servers, "mj-agents", "alwaysLoad") != true {
				t.Fatalf("servers = %v", servers)
			}
			agents := subagentsStrings(subagentsGet(servers, "mj-agents", "args"))
			if slices.Contains(agents, "--review-gate") || slices.Contains(agents, "--review-server") {
				t.Fatalf("agents = %q", agents)
			}
			if slices.ContainsFunc(allow, func(rule string) bool {
				return strings.HasSuffix(rule, "__request_review") && strings.HasPrefix(rule, "mcp__mj-agents__")
			}) {
				t.Fatalf("allow = %q", allow)
			}
			if _, ok := servers["mj-review"]; ok != expected {
				t.Fatalf("%s %v", role, tools)
			}
			for _, rule := range subagentsReviewRules {
				if slices.Contains(allow, rule) != expected {
					t.Fatalf("%s %v: %q", role, tools, allow)
				}
			}
			socketPath := filepath.Join(root, SubagentSocket)
			reviewArgs := func(harness string) []string {
				args := []string{"worker", "subagent-mcp", "--socket", socketPath, "--harness", harness, "--review-server"}
				// Only a managed child names its role, for its instructions.
				if role == core.SubagentMcpRoleChild || role == core.SubagentMcpRoleFetchOnly {
					args = append(args, "--role", role.ID())
				}
				return args
			}
			if expected {
				review := servers["mj-review"].(map[string]any)
				if review["type"] != "stdio" {
					t.Fatalf("review = %v", review)
				}
				// No alwaysLoad: Claude defers these tools until needed.
				if _, ok := review["alwaysLoad"]; ok {
					t.Fatalf("review = %v", review)
				}
				if review["command"] != expectedTestWorker(root) {
					t.Fatalf("review = %v", review)
				}
				if got := subagentsStrings(review["args"]); !slices.Equal(got, reviewArgs("claude")) {
					t.Fatalf("args = %q", got)
				}
			}

			for _, policy := range []core.ExecutionPolicy{core.ExecutionPolicyConfiguredApprovals, core.ExecutionPolicyUnconstrained} {
				_, err := configureCodexMCPProfile(root, "", home, &role, policy, true, tools, false, false, false, nil)
				subagentsMust(t, err)
				servers := reviewGateCodexServers(t, home)
				agents := subagentsStrings(subagentsGet(servers, "mj-agents", "args"))
				if slices.Contains(agents, "--review-gate") || slices.Contains(agents, "--review-server") {
					t.Fatalf("agents = %q", agents)
				}
				if _, ok := servers["mj-review"]; ok != expected {
					t.Fatalf("%s %v", role, tools)
				}
				if expected {
					review := servers["mj-review"].(map[string]any)
					if got := subagentsStrings(review["args"]); !slices.Equal(got, reviewArgs("codex")) {
						t.Fatalf("args = %q", got)
					}
					// Codex may defer these tools; mj-agents opts out of that.
					if _, ok := review["omit_tools_from"]; ok {
						t.Fatalf("review = %v", review)
					}
					if subagentsGet(servers, "mj-agents", "omit_tools_from") == nil {
						t.Fatalf("servers = %v", servers)
					}
					if _, ok := review["default_tools_approval_mode"]; ok != (policy == core.ExecutionPolicyConfiguredApprovals) {
						t.Fatalf("review = %v", review)
					}
				}
			}
		}
	}
}

// TestAProfileStagedWithReviewToolsUnderMjAgentsIsUpgradedOnStart: a profile
// staged by the previous build lists the review tools under `mj-agents`. The
// next worker start rewrites it, whatever the gate says.
func TestAProfileStagedWithReviewToolsUnderMjAgentsIsUpgradedOnStart(t *testing.T) {
	root, home := reviewGateStagedProfile(t)
	socket := filepath.Join(root, SubagentSocket)
	staged, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"other": map[string]any{"command": "x"},
		"mj-agents": map[string]any{"type": "stdio", "alwaysLoad": true, "command": filepath.Join(root, "hel"),
			"args": []any{"worker", "subagent-mcp", "--socket", socket, "--role", "parent", "--review-gate"}},
	}})
	subagentsMust(t, err)
	subagentsWrite(t, filepath.Join(home, ".claude.json"), string(staged))
	subagentsWrite(t, filepath.Join(home, "settings.json"), `{"permissions":{"allow":["mcp__mj-agents__request_review","mcp__mj-agents__override_review"]}}`)
	subagentsWrite(t, filepath.Join(home, "config.toml"), fmt.Sprintf(
		"[mcp_servers.mj-agents]\ncommand = \"/old/hel\"\nargs = [\"worker\", \"subagent-mcp\", \"--socket\", %q, \"--role\", \"parent\", \"--review-gate\"]\n",
		socket))
	parent := subagentsRole(core.SubagentMcpRoleParent)

	_, err = configureClaudeSubagentMCP(root, "session", home, parent, true, true, true, true)
	subagentsMust(t, err)
	config, allow := reviewGateClaudeFiles(t, home)
	if subagentsGet(config, "mcpServers", "other", "command") != "x" {
		t.Fatalf("config = %v", config)
	}
	if slices.Contains(subagentsStrings(subagentsGet(config, "mcpServers", "mj-agents", "args")), "--review-gate") {
		t.Fatalf("config = %v", config)
	}
	if _, ok := subagentsGet(config, "mcpServers", "mj-review").(map[string]any); !ok {
		t.Fatalf("config = %v", config)
	}
	for _, rule := range subagentsReviewRules {
		if !slices.Contains(allow, rule) {
			t.Fatalf("allow = %q", allow)
		}
	}

	_, err = configureCodexMCPProfile(root, "", home, parent, core.ExecutionPolicyConfiguredApprovals, true, true, false, false, false, nil)
	subagentsMust(t, err)
	servers := reviewGateCodexServers(t, home)
	if slices.Contains(subagentsStrings(subagentsGet(servers, "mj-agents", "args")), "--review-gate") {
		t.Fatalf("servers = %v", servers)
	}
	if _, ok := servers["mj-review"]; !ok {
		t.Fatalf("servers = %v", servers)
	}

	// Turning the gate off, or losing the role, removes the review server.
	_, err = configureClaudeSubagentMCP(root, "session", home, parent, true, true, true, false)
	subagentsMust(t, err)
	config, _ = reviewGateClaudeFiles(t, home)
	if subagentsGet(config, "mcpServers", "mj-review") != nil {
		t.Fatalf("config = %v", config)
	}
	if _, ok := subagentsGet(config, "mcpServers", "mj-agents").(map[string]any); !ok {
		t.Fatalf("config = %v", config)
	}
	_, err = configureCodexMCPProfile(root, "", home, parent, core.ExecutionPolicyConfiguredApprovals, true, false, false, false, false, nil)
	subagentsMust(t, err)
	servers = reviewGateCodexServers(t, home)
	if _, ok := servers["mj-review"]; ok {
		t.Fatalf("servers = %v", servers)
	}
	if _, ok := servers["mj-agents"]; !ok {
		t.Fatalf("servers = %v", servers)
	}

	_, err = configureClaudeSubagentMCP(root, "session", home, parent, true, true, true, true)
	subagentsMust(t, err)
	_, err = configureClaudeSubagentMCP(root, "session", home, nil, true, true, true, true)
	subagentsMust(t, err)
	config, _ = reviewGateClaudeFiles(t, home)
	if subagentsGet(config, "mcpServers", "mj-review") != nil || subagentsGet(config, "mcpServers", "mj-agents") != nil {
		t.Fatalf("config = %v", config)
	}
	if subagentsGet(config, "mcpServers", "other", "command") != "x" {
		t.Fatalf("config = %v", config)
	}
	_, err = configureCodexMCPProfile(root, "", home, parent, core.ExecutionPolicyConfiguredApprovals, true, true, false, false, false, nil)
	subagentsMust(t, err)
	_, err = configureCodexMCPProfile(root, "", home, nil, core.ExecutionPolicyConfiguredApprovals, true, true, false, false, false, nil)
	subagentsMust(t, err)
	servers = reviewGateCodexServers(t, home)
	if len(servers) != 0 {
		t.Fatalf("servers = %v", servers)
	}
}

func TestConfigureAntigravityMailboxHookWritesAndProtectsPrivatePlugin(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "profile")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}

	configured, err := configureAntigravityMailboxHook(root, "session-1", home)
	if err != nil || !configured {
		t.Fatalf("configure = %v, %v", configured, err)
	}

	pluginDir := filepath.Join(home, "config", "plugins", "mjolnir-mailbox")
	readJSON := func(path string) any {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		value, err := jsonvalue.Parse(body)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	if plugin := readJSON(filepath.Join(pluginDir, "plugin.json")); !jsonvalue.Equal(plugin, jsonvalue.Object{{Key: "name", Value: "mjolnir-mailbox"}}) {
		t.Fatalf("plugin.json = %#v", plugin)
	}

	hooksJSON := readJSON(filepath.Join(pluginDir, "hooks.json"))
	hooks := hooksJSON.(jsonvalue.Object)
	plugin, _ := hooks.Get("mjolnir-mailbox")
	for _, pair := range [][2]string{{"PreInvocation", "PostToolBatch"}, {"Stop", "Stop"}} {
		entries, _ := plugin.(jsonvalue.Object).Get(pair[0])
		hook := entries.([]any)[0].(jsonvalue.Object)
		if kind, _ := hook.Get("type"); kind != "command" {
			t.Fatalf("type = %v", kind)
		}
		if timeout, _ := hook.Get("timeout"); !jsonvalue.Equal(timeout, int64(core.MailboxHookTimeoutSecs)) {
			t.Fatalf("timeout = %v", timeout)
		}
		value, _ := hook.Get("command")
		command := value.(string)
		if !strings.HasPrefix(command, "MJOLNIR_MAILBOX_HOOK=1 ") {
			t.Fatal(command)
		}
		if !strings.Contains(command, "worker mailbox-hook --socket ") ||
			!strings.Contains(command, fmt.Sprintf("--event %s --format antigravity", pair[1])) {
			t.Fatal(command)
		}
	}

	// Stale worker path in hooks.json is overwritten on re-run.
	if err := os.WriteFile(filepath.Join(pluginDir, "hooks.json"),
		[]byte(`{"mjolnir-mailbox":{"PreInvocation":[{"type":"command","command":"stale"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if configured, err := configureAntigravityMailboxHook(root, "session-1", home); err != nil || !configured {
		t.Fatalf("reconfigure = %v, %v", configured, err)
	}
	if refreshed := readJSON(filepath.Join(pluginDir, "hooks.json")); !jsonvalue.Equal(refreshed, hooksJSON) {
		t.Fatalf("hooks.json = %#v", refreshed)
	}

	// Refuses non-private home.
	if configured, err := configureAntigravityMailboxHook(root, "session-1", t.TempDir()); err != nil || configured {
		t.Fatalf("configure elsewhere = %v, %v", configured, err)
	}

	// Refuses symlinked plugin file.
	outside := t.TempDir()
	targetFile := filepath.Join(outside, "target.json")
	if err := os.WriteFile(targetFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(pluginDir, "hooks.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := core.InstallObstructingLink(targetFile, filepath.Join(pluginDir, "hooks.json")); err != nil {
		t.Fatal(err)
	}
	if configured, err := configureAntigravityMailboxHook(root, "session-1", home); err != nil || configured {
		t.Fatalf("configure through a symlinked file = %v, %v", configured, err)
	}

	// Refuses symlinked plugin directory.
	if err := os.RemoveAll(pluginDir); err != nil {
		t.Fatal(err)
	}
	outsideDir := filepath.Join(outside, "plugin-dir")
	if err := os.MkdirAll(outsideDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := core.InstallDirectoryLink(outsideDir, pluginDir); err != nil {
		t.Fatal(err)
	}
	if configured, err := configureAntigravityMailboxHook(root, "session-1", home); err != nil || configured {
		t.Fatalf("configure through a symlinked directory = %v, %v", configured, err)
	}
}

// subscribeTarget is the item a gh_subscribe test action follows.
func subscribeTarget(target string) *string { return &target }

// Run the real stdio server in a child so its stdin and stdout are private.
func TestSubagentControlPressure(t *testing.T) {
	if socket := os.Getenv("MJ_TEST_CONTROL_SOCKET"); socket != "" {
		subagentsMust(t, workermcp.SubagentMCPRunMCPStdio(socket, nil, core.SubagentMcpRoleParent, workermcp.DefaultParentTools()))
		return
	}
	for _, tc := range []struct {
		name, params string
		count        int
	}{
		{"single", `{"name":"list_agents","arguments":{}}`, 1},
		{"batch", `{"name":"send_message","arguments":{"session_ids":["first-recipient","second-recipient"],"message":"hello"}}`, 2},
		{"quiesce", `{"name":"list_agents","arguments":{}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := core.ShortTempDir(t)
			endpoint, err := SubagentEndpointOpen(root)
			subagentsMust(t, err)
			if tc.count == 0 {
				endpoint.relay = utilMCPTestRelay(t, root)
				defer endpoint.relay.Close()
				endpoint.relay.mutationGate.quiesced = true
			}
			socket := filepath.Join(root, SubagentSocket)
			listener, guard, err := core.BindOwnedLocalListener(socket)
			subagentsMust(t, err)
			defer guard.Drop()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			// Observe each distinct request's refusal before freeing the lane.
			lane := endpoint.admission.control
			for range cap(lane) {
				lane <- struct{}{}
			}
			cmd := exec.Command(subagentsExecutable(t), "-test.run=^TestSubagentControlPressure$")
			cmd.Env = append(os.Environ(), "MJ_TEST_CONTROL_SOCKET="+socket)
			done := make(chan string, 1)
			go func() {
				// Stdin stays open until the response arrives: the server stops
				// retrying a full lane once stdin closes. Stdout is read at once
				// and the supervisor drains stderr, so no pipe can fill.
				fail := func(format string, args ...any) { done <- "MCP failed: " + fmt.Sprintf(format, args...) }
				child, err := core.SupervisedPipeChildSpawn(cmd)
				if err != nil {
					fail("%v", err)
					return
				}
				stdin, stdout := child.TakeStdin(), child.TakeStdout()
				defer stdout.Close()
				defer stdin.Close()
				// Kills the process group if the test ends before the reply.
				closeChild := sync.OnceFunc(child.Close)
				defer context.AfterFunc(ctx, closeChild)()
				defer closeChild()
				request := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + tc.params + "}\n"
				if _, err := io.WriteString(stdin, request); err != nil {
					fail("write request: %v %s", err, child.Stderr())
					return
				}
				reader := bufio.NewReader(stdout)
				response, readErr := reader.ReadString('\n')
				_ = stdin.Close()
				rest, restErr := io.ReadAll(reader)
				state, err := child.Wait(ctx)
				if err != nil || !state.Success() || (readErr != nil && !errors.Is(readErr, io.EOF)) || restErr != nil {
					fail("%v %v %v %s %s%s", err, readErr, restErr, child.Stderr(), response, rest)
					return
				}
				done <- response + string(rest)
			}()
			seen := map[string]bool{}
			// Keep the accept loop independent of an outstanding request.
			arrived := make(chan core.SubagentToolRequest)
			failures := make(chan error, 1)
			var tasks sync.WaitGroup
			var refused atomic.Int32
			tasks.Go(func() {
				for {
					pending, err := listener.AcceptPending()
					if err != nil {
						return
					}
					tasks.Go(func() {
						stream := finishMCPConnection(ctx, pending)
						if stream == nil {
							return
						}
						defer stream.Close()
						var request core.SubagentToolRequest
						err := json.NewDecoder(stream).Decode(&request)
						if err == nil {
							var reply socketReply
							reply, err = subagentsExecuteRequest(ctx, request, endpoint)
							if err == nil {
								err = subagentsWriteReply(ctx, stream, reply)
							}
						}
						if err != nil && tc.count == 0 && strings.Contains(err.Error(), "quiescing") {
							refused.Add(1)
							return
						}
						if err != nil {
							select {
							case failures <- err:
							case <-ctx.Done():
							}
							return
						}
						select {
						case arrived <- request:
						case <-ctx.Done():
						}
					})
				}
			})
			defer func() { cancel(); listener.Close(); tasks.Wait() }()
			completed := 0
			for {
				changed := endpoint.generations().Changed()
				queued, _ := endpoint.snapshot()
				for _, request := range queued {
					if request.ReplyDeadlineMs != nil {
						t.Fatal("socket deadline leaked into the queue")
					}
					if !seen[request.RequestID] {
						t.Fatalf("retry changed ID: %v", request)
					}
					result := subagentsTestDone(request.RequestID)
					result.Message = `{"status":"accepted","child_session_id":"delivered"}`
					_, err := endpoint.Complete(result)
					subagentsMust(t, err)
					completed++
				}
				select {
				case <-changed:
				case err := <-failures:
					t.Fatal(err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case request := <-arrived:
					if tc.count == 0 {
						t.Fatal("quiescing worker accepted a call")
					}
					if seen[request.RequestID] {
						continue
					}
					seen[request.RequestID] = true
					if len(seen) == tc.count {
						checkSpawnUnderControlPressure(t, endpoint)
						for range cap(lane) {
							<-lane
						}
					}
				case result := <-done:
					if tc.count == 0 {
						if refused.Load() != 1 || !strings.Contains(result, "closed without a reply") {
							t.Fatalf("quiesce: %s", result)
						}
					} else {
						var reply struct {
							Result struct {
								StructuredContent json.RawMessage
								IsError           bool
							}
						}
						subagentsMust(t, json.NewDecoder(strings.NewReader(result)).Decode(&reply))
						if completed == tc.count && !reply.Result.IsError && strings.Count(string(reply.Result.StructuredContent), "delivered") == tc.count {
							return
						}
						t.Fatalf("%d/%d completed: %s", completed, tc.count, result)
					}
					return
				}
			}
		})
	}
}

func checkSpawnUnderControlPressure(t *testing.T, endpoint *SubagentEndpoint) {
	t.Helper()
	req := subagentsTestRequest("spawn")
	req.Action = core.SubagentToolActionSpawn{TaskName: "test", Instructions: "test"}
	changed := endpoint.generations().Changed()
	served, client := subagentsStartCall(t, endpoint, req)
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("spawn blocked behind control calls")
	}
	_, err := endpoint.Complete(subagentsTestDone(req.RequestID))
	subagentsMust(t, err)
	if reply := subagentsReadReply(t, client, nil); reply["accepted"] != true {
		t.Fatalf("spawn: %v", reply)
	}
	subagentsJoin(t, served)
	subagentsMust(t, endpoint.acknowledgeReplies([]string{req.RequestID}))
	if _, err := os.Stat(endpoint.resultPath(req.RequestID)); !os.IsNotExist(err) {
		t.Fatalf("spawn reply not retired: %v", err)
	}
}

// Only retries carry a deadline. A retry can age while the relay is busy,
// after taking the lane but before durable admission.
func TestSubagentAdmissionDeadline(t *testing.T) {
	root := t.TempDir()
	endpoint, err := SubagentEndpointOpen(root)
	subagentsMust(t, err)
	request := subagentsTestRequest("late")
	request.Action = core.SubagentToolActionSendInput{ChildSessionID: "child", Message: "once"}
	for _, remaining := range []time.Duration{-time.Second, workermcp.WorkerReplyMargin / 2} {
		ms := time.Now().Add(remaining).UnixMilli()
		request.ReplyDeadlineMs = &ms
		served, client := subagentsStartCall(t, endpoint, request)
		reply := subagentsReadReply(t, client, nil)
		subagentsJoin(t, served)
		if reply["accepted"] != false || reply["control_lane_full"] != nil || subagentsGet(reply, "result", "is_error") != true {
			t.Fatalf("late retry: %v", reply)
		}
		accepted, result, _, err := endpoint.enqueueMarked(request)
		subagentsMust(t, err)
		if accepted || result == nil || !result.IsError {
			t.Fatalf("expired during admission: %v %v", accepted, result)
		}
	}
	if queued, _ := endpoint.snapshot(); len(queued) != 0 {
		t.Fatalf("expired retries queued: %v", queued)
	}
	// The legacy first frame's creation timestamp is not a deadline.
	request.ReplyDeadlineMs = nil
	served, client := subagentsStartCall(t, endpoint, request)
	reply := subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	if queued, _ := endpoint.snapshot(); reply["accepted"] != true || !reflect.DeepEqual(queued, []core.SubagentToolRequest{request}) {
		t.Fatalf("legacy request: reply %v queue %v", reply, queued)
	}
}

func TestHandbackRefusesWithoutRetryOnFullControlLane(t *testing.T) {
	endpoint, err := SubagentEndpointOpen(t.TempDir())
	subagentsMust(t, err)
	for range cap(endpoint.admission.control) {
		endpoint.admission.control <- struct{}{}
	}
	reply := <-handbackCall(t, endpoint, handbackReport("busy"))
	if reply["accepted"] != false || reply["control_lane_full"] != nil || subagentsGet(reply, "result", "is_error") != true {
		t.Fatalf("handback refusal: %v", reply)
	}
}

func TestSubagentRetryFrameBudget(t *testing.T) {
	endpoint, err := SubagentEndpointOpen(t.TempDir())
	subagentsMust(t, err)
	request := subagentsTestRequest("boundary")
	action := core.SubagentToolActionSendInput{ChildSessionID: "child", Message: "x"}
	request.Action = action
	body, err := json.Marshal(request)
	subagentsMust(t, err)
	action.Message += strings.Repeat("x", core.RelayCommandByteBudget-len(body))
	request.Action = action
	body, err = json.Marshal(request)
	subagentsMust(t, err)
	if len(body) != core.RelayCommandByteBudget {
		t.Fatalf("first frame has %d bytes", len(body))
	}
	for range cap(endpoint.admission.control) {
		endpoint.admission.control <- struct{}{}
	}
	served, client := subagentsStartCall(t, endpoint, request)
	reply := subagentsReadReply(t, client, nil)
	subagentsJoin(t, served)
	if reply["accepted"] != false || reply["control_lane_full"] != true {
		t.Fatalf("expected retryable refusal, got %v", reply)
	}
	<-endpoint.admission.control
	ms := time.Now().Add(time.Minute).UnixMilli()
	request.ReplyDeadlineMs = &ms
	t.Run("retry", func(t *testing.T) {
		served, client := subagentsStartCall(t, endpoint, request)
		subagentsJoin(t, served)
		if reply := subagentsReadReply(t, client, nil); reply["accepted"] != true {
			t.Fatalf("retry: %v", reply)
		}
	})

	// Only the live retry deadline is outside the command budget.
	action.Message += "x"
	request.Action = action
	request.ReplyDeadlineMs = nil
	over, err := json.Marshal(request)
	subagentsMust(t, err)
	for name, frame := range map[string]string{
		"plain":      string(over),
		"deadline":   fmt.Sprintf(`{"reply_deadline_ms":%d,%s`, ms, over[1:]),
		"null":       `{"reply_deadline_ms":null,` + string(body[1:]),
		"whitespace": fmt.Sprintf(`{"reply_deadline_ms": %d,%s`, ms, body[1:]),
	} {
		t.Run(name, func(t *testing.T) {
			client, server := subagentsSocketPair(t)
			defer client.Close()
			served := subagentsServeOnce(server, endpoint.clone())
			subagentsMust(t, client.SetWriteDeadline(time.Now().Add(ioTimeout)))
			_, writeErr := io.WriteString(client, frame+"\n")
			select {
			case err := <-served:
				if err == nil || err.Error() != "relay request frame is too large" {
					t.Fatalf("oversized frame: %v (write: %v)", err, writeErr)
				}
			case <-time.After(ioTimeout):
				t.Fatal("oversized frame did not finish")
			}
		})
	}
}
