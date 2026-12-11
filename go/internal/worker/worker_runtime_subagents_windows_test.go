//go:build windows

package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsMailboxAndKimiRegistrationsUseRootWorker(t *testing.T) {
	root := filepath.Join(t.TempDir(), "worker's space")
	home := filepath.Join(root, "profile")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	staged := `{"hooks":{"PostToolBatch":[{"hooks":[{"type":"command","command":"C:\\Users\\person\\hel.exe","args":["worker","mailbox-hook"]}]},{"hooks":[{"type":"command","command":".local\\share\\hel\\workers\\worker's space\\hel.exe","args":["worker","mailbox-hook","--socket",".local\\share\\hel\\workers\\worker's space\\control.sock","--event","PostToolBatch"]}]}]}}`
	if err := os.WriteFile(filepath.Join(home, "settings.json"), []byte(staged), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if ok, err := configureClaudeMailboxHook(root, "session", home); err != nil || !ok {
			t.Fatalf("Claude hook: %v %v", ok, err)
		}
	}
	body, err := os.ReadFile(filepath.Join(home, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(body, &settings); err != nil {
		t.Fatal(err)
	}
	groups := settings["hooks"].(map[string]any)["PostToolBatch"].([]any)
	if len(groups) != 2 {
		t.Fatalf("groups = %v", groups)
	}
	userHook := groups[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if userHook["command"] != `C:\Users\person\hel.exe` {
		t.Fatalf("user hook changed: %v", userHook)
	}
	hook := groups[1].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	if hook["command"] != filepath.Join(root, "hel.exe") {
		t.Fatalf("hook = %v", hook)
	}
	args := hook["args"].([]any)
	if args[0] != "worker" || args[1] != "mailbox-hook" || args[3] != filepath.Join(root, "control.sock") {
		t.Fatalf("args = %v", args)
	}
	role := core.SubagentMcpRoleParent
	registered, err := configureClaudeSubagentMCPWithGithub(root, "session", home, &role, false, false, false, true, true)
	if err != nil || !registered {
		t.Fatalf("Claude registration: %v %v", registered, err)
	}
	body, err = os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var claude map[string]any
	if err := json.Unmarshal(body, &claude); err != nil {
		t.Fatal(err)
	}
	claudeServers := claude["mcpServers"].(map[string]any)
	for _, name := range []string{core.UtilMCPServer, core.SubagentMCPServer, core.ReviewMCPServer} {
		server, ok := claudeServers[name].(map[string]any)
		if !ok || server["command"] != filepath.Join(root, "hel.exe") {
			t.Fatalf("Claude server %s = %v", name, claudeServers[name])
		}
	}
	if err := configureKimiSubagentMCPWithGithub(root, "session", home, &role, true, false); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(filepath.Join(home, "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var kimi map[string]any
	if err := json.Unmarshal(body, &kimi); err != nil {
		t.Fatal(err)
	}
	servers := kimi["mcpServers"].(map[string]any)
	for _, name := range []string{core.UtilMCPServer, core.SubagentMCPServer, core.ReviewMCPServer} {
		server, ok := servers[name].(map[string]any)
		if !ok || server["command"] != filepath.Join(root, "hel.exe") {
			t.Fatalf("server %s = %v", name, servers[name])
		}
	}
}

func TestWindowsCodexMailboxWaitsForTurnBoundary(t *testing.T) {
	env := map[string]string{}
	if err := configureCodexMailboxHook(t.TempDir(), env); err != nil {
		t.Fatal(err)
	}
	if _, ok := env[subagentsCodexConfigEnv]; ok {
		t.Fatal("Windows configured a shell hook")
	}
	env[subagentsCodexConfigEnv] = `{"hooks":{"PostToolUse":[{"hooks":[{"type":"command","command":"MJOLNIR_MAILBOX_HOOK=1 old"}]}]}}`
	for range 2 {
		if err := configureCodexMailboxHook(t.TempDir(), env); err != nil {
			t.Fatal(err)
		}
	}
	var emptyConfig map[string]any
	if err := json.Unmarshal([]byte(env[subagentsCodexConfigEnv]), &emptyConfig); err != nil {
		t.Fatal(err)
	}
	if groups, ok := emptyConfig["hooks"].(map[string]any)["PostToolUse"].([]any); !ok || len(groups) != 0 {
		t.Fatalf("removed hook must leave an empty array: %v", emptyConfig)
	}
	// A session moved from POSIX may already carry our generated hook. User
	// hooks and their trust entries survive removing it and reindexing.
	env[subagentsCodexConfigEnv] = `{"hooks":{"PostToolUse":[{"hooks":[{"type":"command","command":"MJOLNIR_MAILBOX_HOOK=1 old"}]},{"hooks":[{"type":"command","command":"user one"},{"type":"command","command":"MJOLNIR_MAILBOX_HOOK=1 old"},{"type":"command","command":"user two"}]}],"state":{"/<session-flags>/config.toml:post_tool_use:0:0":{"id":"old"},"/<session-flags>/config.toml:post_tool_use:1:0":{"id":"one"},"/<session-flags>/config.toml:post_tool_use:1:1":{"id":"old"},"/<session-flags>/config.toml:post_tool_use:1:2":{"id":"two"},"other":{"id":"other"}}}}`
	if err := configureCodexMailboxHook(t.TempDir(), env); err != nil {
		t.Fatal(err)
	}
	var cleaned map[string]any
	if err := json.Unmarshal([]byte(env[subagentsCodexConfigEnv]), &cleaned); err != nil {
		t.Fatal(err)
	}
	hooks := cleaned["hooks"].(map[string]any)
	groups := hooks["PostToolUse"].([]any)
	if len(groups) != 1 {
		t.Fatalf("groups = %v", groups)
	}
	handlers := groups[0].(map[string]any)["hooks"].([]any)
	if len(handlers) != 2 || handlers[0].(map[string]any)["command"] != "user one" || handlers[1].(map[string]any)["command"] != "user two" {
		t.Fatalf("user hooks changed: %v", handlers)
	}
	state := hooks["state"].(map[string]any)
	if len(state) != 3 || state["/<session-flags>/config.toml:post_tool_use:0:0"].(map[string]any)["id"] != "one" || state["/<session-flags>/config.toml:post_tool_use:0:1"].(map[string]any)["id"] != "two" {
		t.Fatalf("user hook trust changed: %v", state)
	}
	mode := codexMailboxDeliveryMode(nil)
	if mode != core.MailboxDeliveryModeTurnBoundary {
		t.Fatalf("mode = %v", mode)
	}
	relay := rtMust(openRelayForHarness(t, t.TempDir(), session, "test", core.HarnessKindCodex, nil))
	setVerdictHarness(t, relay, core.HarnessKindCodex)
	relay.SetMailboxDeliveryMode(mode)
	relay.setAcpReady(true)
	queuePrompt(t, relay, "initial-prompt", "work")
	if got := rtMust(relay.ClaimPendingCommands(true)); len(got) != 1 {
		t.Fatalf("initial claim = %#v", got)
	}
	reportText := "child report unique marker"
	report := &core.SubagentFinishedReport{ChildSessionID: "child", TaskName: "task", State: "completed", Finished: true, Output: &reportText}
	child := mailboxFixtureEvent("child-report", true)
	child.Source = "child"
	child.Body = core.MailboxEventBodySubagentFinished{Report: report}
	peer := mailboxFixtureEvent("peer-message", true)
	peer.Source = "peer"
	peer.Body = core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderSession, ID: "peer", Title: "Peer"}, Text: "peer unique marker"}
	for _, event := range []core.MailboxEvent{child, peer} {
		submitRelay(relay, "deliver-"+event.Key, core.RelayCommandDeliverMailboxEvent{Event: event})
	}
	if got := rtMust(relay.ClaimPendingCommands(true)); len(got) != 0 {
		t.Fatalf("claimed during turn: %#v", got)
	}
	if got := len(relay.snapshot.PendingMailboxEvents); got != 2 {
		t.Fatalf("pending = %d", got)
	}
	rtMust(relay.RecordCommandCompleted("initial-prompt", core.RelayCommandOutcomePrompt{StopReason: "EndTurn"}))
	claims := rtMust(relay.ClaimPendingCommands(true))
	if len(claims) != 1 {
		t.Fatalf("turn-end claim = %#v", claims)
	}
	wake, ok := claims[0].Command.(core.RelayCommandMailboxWake)
	if !ok || len(wake.Events) != 2 {
		t.Fatalf("wake = %#v", claims[0].Command)
	}
	if len(relay.snapshot.PendingMailboxEvents) != 0 {
		t.Fatalf("mail still pending: %#v", relay.snapshot.PendingMailboxEvents)
	}
	for _, event := range []core.MailboxEvent{child, peer} {
		if _, ok := relay.snapshot.DeliveredMailboxEventKeys[event.Key]; !ok {
			t.Fatalf("event %s not acknowledged", event.Key)
		}
	}
}
