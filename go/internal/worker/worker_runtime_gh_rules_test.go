// Port of the tests in mj-worker/src/worker_runtime/gh_rules.rs.

//go:build unix || windows

package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const ghRulesSession = "gh-policy-session"

func ghRulesStagedProfile(t *testing.T) (string, string) {
	t.Helper()
	temp := t.TempDir()
	root := filepath.Join(temp, "worker")
	home := filepath.Join(root, "profile")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	return root, home
}

func ghRulesConfigure(root, sessionID, home string, harness core.HarnessKind, policy core.ExecutionPolicy, environment map[string]string) error {
	return configureNativeRules(root, sessionID, home, harness, policy, openCodeDenials{nativeSubagent: false}, environment)
}

func ghRulesRead(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func ghRulesWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o666); err != nil {
		t.Fatal(err)
	}
}

func TestCodexProfilePrepInstallsTheRuleUnderEveryPolicy(t *testing.T) {
	skipOnWindows(t, windowsLacksGhRules)
	for _, policy := range []core.ExecutionPolicy{core.ExecutionPolicyConfiguredApprovals, core.ExecutionPolicyUnconstrained} {
		root, home := ghRulesStagedProfile(t)
		rules := filepath.Join(home, "rules")
		if err := os.Mkdir(rules, 0o777); err != nil {
			t.Fatal(err)
		}
		user := "prefix_rule(pattern=[\"git\"], decision=\"prompt\")\n"
		ghRulesWrite(t, filepath.Join(rules, "user.rules"), user)
		environment := map[string]string{}
		if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindCodex, policy, environment); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(home, "rules/mj-gh.rules")
		if got := ghRulesRead(t, path); got != codexGhRule {
			t.Fatalf("rule = %q", got)
		}
		if got := ghRulesRead(t, filepath.Join(rules, "user.rules")); got != user {
			t.Fatalf("user rule = %q", got)
		}
		ghRulesWrite(t, path, "obsolete managed rule")
		if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindCodex, policy, environment); err != nil {
			t.Fatal(err)
		}
		if got := ghRulesRead(t, path); got != codexGhRule {
			t.Fatalf("rule = %q", got)
		}
	}
}

// TestClaudeProfileSettingsAreNeverEditedForTheGhApproval: Claude's approval
// rides the session-open request, so its staged settings — whether Mjolnir
// staged them or they are the person's own — are never edited for it.
func TestClaudeProfileSettingsAreNeverEditedForTheGhApproval(t *testing.T) {
	root, home := ghRulesStagedProfile(t)
	path := filepath.Join(home, "settings.json")
	original := `{"model":"opus","permissions":{"allow":["Bash(ls:*)"],"deny":["WebFetch"]}}`
	ghRulesWrite(t, path, original)
	environment := map[string]string{}
	if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindClaude, core.ExecutionPolicyConfiguredApprovals, environment); err != nil {
		t.Fatal(err)
	}
	if got := ghRulesRead(t, path); got != original {
		t.Fatalf("settings = %q", got)
	}
	if len(environment) != 0 {
		t.Fatalf("environment = %v", environment)
	}
	if core.HarnessKindClaude.GhApproval() != (core.GhApprovalSessionOptions{}) {
		t.Fatal("Claude takes its approval in the session options")
	}
}

func TestNonGuardianLaunchesLeaveTheJSONConfigurationAlone(t *testing.T) {
	root, home := ghRulesStagedProfile(t)
	settings := filepath.Join(home, "settings.json")
	ghRulesWrite(t, settings, "{}")
	environment := map[string]string{}
	if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindKimi, core.ExecutionPolicyUnconstrained, environment); err != nil {
		t.Fatal(err)
	}
	if got := ghRulesRead(t, settings); got != "{}" {
		t.Fatalf("settings = %q", got)
	}
	if _, err := os.Stat(filepath.Join(home, "config.toml")); err == nil {
		t.Fatal("no configuration may be written")
	}
	if len(environment) != 0 {
		t.Fatalf("environment = %v", environment)
	}
}

// TestOpencodeRulesReachTheDocumentMjolnirSuppliesLast: a YOLO OpenCode
// launch keeps the denials it needs in the document Mjolnir supplies last.
// Neither launch adds a `gh` allow or writes to the staged home.
func TestOpencodeRulesReachTheDocumentMjolnirSuppliesLast(t *testing.T) {
	root, home := ghRulesStagedProfile(t)
	for _, policy := range []core.ExecutionPolicy{core.ExecutionPolicyUnconstrained, core.ExecutionPolicyConfiguredApprovals} {
		environment := map[string]string{}
		if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindOpenCode, policy, environment); err != nil {
			t.Fatal(err)
		}
		content := environment["OPENCODE_CONFIG_CONTENT"]
		if strings.Contains(content, `"gh"`) {
			t.Fatalf("%v: %s", policy, content)
		}
		if !strings.Contains(content, `"execute"`) {
			t.Fatalf("%v: %s", policy, content)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "opencode.json")); err == nil {
		t.Fatal("the staged configuration file is not rewritten")
	}
}

func TestKimiProfilePrepPreservesConfiguredRulesAndIsIdempotent(t *testing.T) {
	skipOnWindows(t, windowsLacksGhRules)
	root, home := ghRulesStagedProfile(t)
	path := filepath.Join(home, "config.toml")
	ghRulesWrite(t, path, `
                [agent]
                name = "reviewer"
                [permission]
                allow = ["Read"]
                deny = ["Bash(rm *)"]
                ask = ["Bash(git push *)"]
                [permission.rules]
                decision = "deny"
                pattern = "Bash(gh *)"
            `)
	environment := map[string]string{}
	if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindKimi, core.ExecutionPolicyConfiguredApprovals, environment); err != nil {
		t.Fatal(err)
	}
	once := ghRulesRead(t, path)
	if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindKimi, core.ExecutionPolicyConfiguredApprovals, environment); err != nil {
		t.Fatal(err)
	}
	if got := ghRulesRead(t, path); got != once {
		t.Fatalf("second preparation changed the file:\n%s\n%s", once, got)
	}
	config, err := core.TOMLTableFromStr(once)
	if err != nil {
		t.Fatal(err)
	}
	permission := config["permission"].(map[string]any)
	for _, pair := range [][2]string{{"deny", "Bash(rm *)"}, {"ask", "Bash(git push *)"}} {
		if permission[pair[0]].([]any)[0] != pair[1] {
			t.Fatalf("%s = %v", pair[0], permission[pair[0]])
		}
	}
	if config["agent"].(map[string]any)["name"] != "reviewer" {
		t.Fatalf("agent = %v", config["agent"])
	}
	found := false
	for _, rule := range permission["rules"].([]any) {
		table := rule.(map[string]any)
		if table["decision"] == "allow" && table["pattern"] == "Bash(gh)" {
			found = true
		}
	}
	if !found {
		t.Fatalf("rules = %v", permission["rules"])
	}
}

// Hard-won: 3ab26c4b9: Kimi prompted for its own project history tools.
func TestKimiMCPRulesFollowLaunchAndPreserveUserRules(t *testing.T) {
	t.Run("native question follows decision grant", func(t *testing.T) {
		_, home := ghRulesStagedProfile(t)
		path := filepath.Join(home, "config.toml")
		original := "[tools]\nother = true\ndisabled = ['Write']\n"
		ghRulesWrite(t, path, original)
		parent := workerSocket(core.SubagentMcpRoleParent)
		child := workerSocket(core.SubagentMcpRoleChild)
		spec := LaunchSpec{Harness: core.HarnessKindKimi, ExecutionPolicy: core.ExecutionPolicyUnconstrained}
		apply := func(socket *SubagentMcpSocket) {
			t.Helper()
			spec.SubagentMCPSocket = socket
			if err := configureKimiMCPRules(home, &spec); err != nil {
				t.Fatal(err)
			}
		}
		check := func(home, want string) {
			t.Helper()
			got, err := readStagedTOML(filepath.Join(home, "config.toml"), "read config")
			if err != nil {
				t.Fatal(err)
			}
			expected, err := core.TOMLTableFromStr(want)
			if err != nil || !reflect.DeepEqual(got["tools"], expected["tools"]) {
				t.Fatalf("tools %v, want %s (%v)", got["tools"], want, err)
			}
		}
		apply(&parent)
		apply(&parent)
		check(home, "[tools]\nother = true\ndisabled = ['Write', 'AskUserQuestion']\nmjolnir_disabled_question = true")
		env := map[string]string{"KIMI_CODE_HOME": home}
		if err := reviewerStageHome(t.TempDir(), &spec, env, nil); err != nil {
			t.Fatal(err)
		}
		check(env["KIMI_CODE_HOME"], original)
		apply(&child)
		check(home, original)
		for _, user := range []string{"['AskUserQuestion']", "'malformed'", "[123]"} {
			before := "[tools]\ndisabled = " + user + "\n"
			ghRulesWrite(t, path, before)
			apply(&parent)
			apply(nil)
			if got := ghRulesRead(t, path); got != before {
				t.Fatalf("user config %q changed to %q", before, got)
			}
		}
	})
	t.Run("single rule table", func(t *testing.T) {
		_, home := ghRulesStagedProfile(t)
		path := filepath.Join(home, "config.toml")
		original := "[permission.rules]\ndecision = 'deny'\npattern = 'Other'\n"
		ghRulesWrite(t, path, original)
		spec := LaunchSpec{Harness: core.HarnessKindKimi, ExecutionPolicy: core.ExecutionPolicyUnconstrained}
		if err := configureKimiMCPRules(home, &spec); err != nil {
			t.Fatal(err)
		}
		if got := ghRulesRead(t, path); got != original {
			t.Fatalf("unconstrained config changed: %q", got)
		}
		spec.ExecutionPolicy = core.ExecutionPolicyConfiguredApprovals
		spec.ProjectMemory = &core.ProjectMemoryLaunchConfig{HistorySocket: acpTestsStringPointer("/worker/history.sock"), MCPDelivery: core.ProjectMemoryMcpDeliveryAcp}
		if err := configureKimiMCPRules(home, &spec); err != nil {
			t.Fatal(err)
		}
		config, err := core.TOMLTableFromStr(ghRulesRead(t, path))
		if err != nil {
			t.Fatal(err)
		}
		rules := config["permission"].(map[string]any)["rules"].([]any)
		if rules[0].(map[string]any)["decision"] != "deny" || !strings.Contains(ghRulesRead(t, path), "mcp__mj-memory__read_session") {
			t.Fatalf("rules %v", rules)
		}
	})
	root, home := ghRulesStagedProfile(t)
	path := filepath.Join(home, "config.toml")
	ghRulesWrite(t, path, `[agent]
name = "reviewer"
[permission]
rules = [
  { decision = "allow", pattern = "mcp__mj-memory__search_history" },
  { decision = "ask", pattern = "mcp__mj-agents__spawn_worker", reason = "Mjolnir managed MCP tool" },
  { decision = "deny", pattern = "Other", reason = "Mjolnir managed MCP tool" },
  { decision = "allow", pattern = "mcp__other__run", reason = "Mjolnir managed MCP tool" },
]
`)
	spec := reloadFallbackSpec(core.HarnessKindKimi)
	bridgePath := filepath.Join(root, "acp-supervisor.json")
	bridge := AcpSupervisorSpec{Command: "kimi", Cwd: root, Environment: map[string]string{"KIMI_CODE_HOME": home, "MJ_SESSION_ID": ghRulesSession}}
	if err := bridge.writeSpec(bridgePath); err != nil {
		t.Fatal(err)
	}
	spec.BridgeSpecPath = &bridgePath
	spec.ExecutionPolicy = core.ExecutionPolicyConfiguredApprovals
	socket := workerSocket(core.SubagentMcpRoleParent)
	socket.ReviewTools = true
	spec.SubagentMCPSocket = &socket
	spec.UtilMCPSocket = &UtilMcpSocket{Path: "/worker/util.sock", GithubSubscribe: true}
	spec.ProjectMemory = &core.ProjectMemoryLaunchConfig{HistorySocket: acpTestsStringPointer("/worker/history.sock"), ProjectKey: "project", Root: "/memory", BaselineRoot: "/baseline", RepositoryRoots: map[string]string{}, MCPDelivery: core.ProjectMemoryMcpDeliveryAcp}
	spec.ExtraMCPServers = []ReviewerMcpServer{NewReviewerMcpServer(core.ReviewMcpServer{Name: "third-party", Command: "server"})}
	readRules := func() ([]any, map[string]bool) {
		t.Helper()
		config, err := core.TOMLTableFromStr(ghRulesRead(t, path))
		if err != nil {
			t.Fatal(err)
		}
		if config["agent"].(map[string]any)["name"] != "reviewer" {
			t.Fatal("lost user settings")
		}
		var user []any
		managed := map[string]bool{}
		for _, rule := range config["permission"].(map[string]any)["rules"].([]any) {
			table := rule.(map[string]any)
			if table["reason"] == kimiManagedMCPRule && table["decision"] == "allow" && table["pattern"] != "mcp__other__run" {
				managed[table["pattern"].(string)] = true
			} else {
				user = append(user, rule)
			}
		}
		return user, managed
	}
	original, _ := readRules()
	if err := finalizeSessionBridge(&spec); err != nil {
		t.Fatal(err)
	}
	user, managed := readRules()
	if !reflect.DeepEqual(user, original) {
		t.Fatalf("user rules changed: %v", user)
	}
	for _, pattern := range []string{"mcp__mj-memory__search_history", "mcp__mj-memory__read_session", "mcp__mj-memory__list_sessions", "mcp__mj-memory__list_actions", "mcp__mj-memory__summarize_actions", "mcp__mj-agents__spawn_worker", "mcp__mj-review__request_review", "mcp__mj-util__gh_subscribe"} {
		if !managed[pattern] {
			t.Errorf("missing %s", pattern)
		}
	}
	if managed["mcp__mj-util__web_fetch"] || managed["mcp__mj-memory__*"] || managed["mcp__third-party__run"] {
		t.Fatalf("unexpected managed rules: %v", managed)
	}
	once := ghRulesRead(t, path)
	stamp := time.Unix(1_000_000_000, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := finalizeSessionBridge(&spec); err != nil {
		t.Fatal(err)
	}
	if got := ghRulesRead(t, path); got != once {
		t.Fatalf("repeated preparation changed config: %s", got)
	}
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Equal(stamp) {
		t.Fatalf("repeated preparation rewrote config: %v, %v", info, err)
	}
	child := workerSocket(core.SubagentMcpRoleChild)
	spec.SubagentMCPSocket = &child
	spec.ProjectMemory = nil
	spec.UtilMCPSocket = nil
	if err := finalizeSessionBridge(&spec); err != nil {
		t.Fatal(err)
	}
	user, managed = readRules()
	if !reflect.DeepEqual(user, original) {
		t.Fatalf("user rules changed after launch change: %v", user)
	}
	for _, pattern := range []string{"mcp__mj-memory__search_history", "mcp__mj-memory__read_session", "mcp__mj-memory__list_sessions", "mcp__mj-memory__list_actions", "mcp__mj-memory__summarize_actions", "mcp__mj-agents__spawn_worker", "mcp__mj-review__request_review", "mcp__mj-util__gh_subscribe"} {
		if managed[pattern] {
			t.Errorf("stale grant %s", pattern)
		}
	}
	if !managed["mcp__mj-agents__handback"] {
		t.Fatalf("missing child handback: %v", managed)
	}
	spec.ExecutionPolicy = core.ExecutionPolicyUnconstrained
	if err := finalizeSessionBridge(&spec); err != nil {
		t.Fatal(err)
	}
	user, managed = readRules()
	if !reflect.DeepEqual(user, original) || len(managed) != 0 {
		t.Fatalf("unconstrained rules: user %v, managed %v", user, managed)
	}
}

func TestGrokProfilePrepPreservesDenyAndAskRules(t *testing.T) {
	root, home := ghRulesStagedProfile(t)
	path := filepath.Join(home, "config.toml")
	ghRulesWrite(t, path, `[permission]
allow = ["Read"]
deny = ["Bash(rm *)"]
ask = ["Bash(git push *)"]
rules = [{ decision = "deny", pattern = "Bash(gh)" }]
`)
	environment := map[string]string{}
	if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindGrok, core.ExecutionPolicyConfiguredApprovals, environment); err != nil {
		t.Fatal(err)
	}
	config, err := core.TOMLTableFromStr(ghRulesRead(t, path))
	if err != nil {
		t.Fatal(err)
	}
	permission := config["permission"].(map[string]any)
	for _, pair := range [][2]string{{"allow", "Read"}, {"deny", "Bash(rm *)"}, {"ask", "Bash(git push *)"}} {
		if permission[pair[0]].([]any)[0] != pair[1] {
			t.Fatalf("%s = %v", pair[0], permission[pair[0]])
		}
	}
}

func TestMuseProfilePrepAddsTheGhPrefixOnce(t *testing.T) {
	root, home := ghRulesStagedProfile(t)
	// The table names where each harness accepts the approval; the writer
	// must use that same variable.
	if core.HarnessKindMuse.GhApproval() != (core.GhApprovalAdapterEnvironment{Value: musePrefixes}) {
		t.Fatal("Muse takes its approval in the adapter environment")
	}
	environment := map[string]string{musePrefixes: `[["gh","pr"]]`}
	if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindMuse, core.ExecutionPolicyConfiguredApprovals, environment); err != nil {
		t.Fatal(err)
	}
	var prefixes [][]string
	if err := json.Unmarshal([]byte(environment[musePrefixes]), &prefixes); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(prefixes, [][]string{{"gh", "pr"}, {"gh"}}) {
		t.Fatalf("prefixes = %v", prefixes)
	}
	if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindMuse, core.ExecutionPolicyConfiguredApprovals, environment); err != nil {
		t.Fatal(err)
	}
	var again [][]string
	if err := json.Unmarshal([]byte(environment[musePrefixes]), &again); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again, prefixes) {
		t.Fatalf("prefixes = %v", again)
	}
}

func TestProfileAndConfigSymlinksAreNeverModified(t *testing.T) {
	skipOnWindows(t, windowsLacksGhRules)
	temp := t.TempDir()
	root := filepath.Join(temp, "worker")
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(temp, "source-profile")
	if err := os.Mkdir(source, 0o777); err != nil {
		t.Fatal(err)
	}
	sourceConfig := filepath.Join(source, "config.toml")
	original := "[permission]\ndeny = [\"Bash(rm *)\"]\n"
	ghRulesWrite(t, sourceConfig, original)
	if err := core.InstallDirectoryLink(source, filepath.Join(root, "profile")); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{}
	if err := ghRulesConfigure(root, ghRulesSession, filepath.Join(root, "profile"), core.HarnessKindKimi, core.ExecutionPolicyConfiguredApprovals, environment); err != nil {
		t.Fatal(err)
	}
	if got := ghRulesRead(t, sourceConfig); got != original {
		t.Fatalf("source = %q", got)
	}

	home := filepath.Join(root, "profiles", ghRulesSession)
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(temp, "outside.toml")
	ghRulesWrite(t, outside, original)
	if err := os.Symlink(outside, filepath.Join(home, "config.toml")); err != nil {
		t.Fatal(err)
	}
	if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindKimi, core.ExecutionPolicyConfiguredApprovals, environment); err == nil {
		t.Fatal("a linked configuration must be refused")
	}
	if got := ghRulesRead(t, outside); got != original {
		t.Fatalf("outside = %q", got)
	}

	// Claude's approval never touches the settings file, so even a linked
	// one — including the person's own — is left exactly as it was.
	outsideSettings := filepath.Join(temp, "outside-settings.json")
	ghRulesWrite(t, outsideSettings, "{}")
	if err := os.Symlink(outsideSettings, filepath.Join(home, "settings.json")); err != nil {
		t.Fatal(err)
	}
	if err := ghRulesConfigure(root, ghRulesSession, home, core.HarnessKindClaude, core.ExecutionPolicyConfiguredApprovals, environment); err != nil {
		t.Fatal(err)
	}
	if got := ghRulesRead(t, outsideSettings); got != "{}" {
		t.Fatalf("settings = %q", got)
	}
}
