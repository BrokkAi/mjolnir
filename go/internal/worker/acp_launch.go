// Port of mj-worker/src/acp/launch.rs.

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workermcp"
)

// ClaudeLoginIdentity is one observed identity shared by credential
// installation and prompt dispatch. Sampling supplemental recovery evidence
// never performs filesystem I/O. Share it by pointer: the zero value is ready
// (Rust's Default), and copies of the pointer share the state as Rust's
// clones share their Arc.
type ClaudeLoginIdentity struct {
	state ClaudeLoginState
}

// ClaudeLoginState is the state a ClaudeLoginIdentity shares.
type ClaudeLoginState struct {
	// installation serializes credential installation (Rust's
	// tokio::sync::Mutex<()>).
	installation sync.Mutex
	// observedMu guards the observed (revision, fingerprint) pair.
	observedMu          sync.Mutex
	observedRevision    uint64
	observedFingerprint *string
	fileFingerprintMu   sync.Mutex
	fileFingerprint     *string
}

func (c *ClaudeLoginIdentity) snapshot() (uint64, *string) {
	c.state.observedMu.Lock()
	defer c.state.observedMu.Unlock()
	return c.state.observedRevision, c.state.observedFingerprint
}

func (c *ClaudeLoginIdentity) observe(expected uint64, fingerprint *string) {
	c.state.observedMu.Lock()
	defer c.state.observedMu.Unlock()
	if c.state.observedRevision == expected {
		c.state.observedFingerprint = fingerprint
	}
}

func (c *ClaudeLoginIdentity) installed(fingerprint *string) {
	c.state.observedMu.Lock()
	defer c.state.observedMu.Unlock()
	if c.state.observedRevision == ^uint64(0) {
		panic("Claude login revision exhausted")
	}
	c.state.observedRevision++
	c.state.observedFingerprint = fingerprint
}

func (c *ClaudeLoginIdentity) fileFingerprint() *string {
	c.state.fileFingerprintMu.Lock()
	defer c.state.fileFingerprintMu.Unlock()
	return c.state.fileFingerprint
}

func (c *ClaudeLoginIdentity) observeFile(fingerprint *string) {
	c.state.fileFingerprintMu.Lock()
	defer c.state.fileFingerprintMu.Unlock()
	c.state.fileFingerprint = fingerprint
}

// installation takes the credential installation lock and returns the
// function that releases it (Rust's guard).
func (c *ClaudeLoginIdentity) installation() func() {
	c.state.installation.Lock()
	return c.state.installation.Unlock
}

// fileReadOffRuntime is core.FileReadOffRuntime.
func fileReadOffRuntime[T any](ctx context.Context, name string, read func() (T, error)) (T, error) {
	return core.FileReadOffRuntime(ctx, name, read)
}

func readClaudeLoginFingerprint(ctx context.Context, path string) (*string, error) {
	return fileReadOffRuntime(ctx, "claude-login-read", func() (*string, error) {
		_, bytes, err := core.ReadCredentialFile(core.HarnessKindClaude, path)
		if err != nil {
			return nil, err
		}
		fingerprint, ok := core.ClaudeAccessTokenFingerprint(bytes)
		if !ok {
			return nil, nil
		}
		return &fingerprint, nil
	})
}

// UtilMcpSocket is the worker's `mj-util` utility socket and whether the
// harness's staged profile already registers the server.
type UtilMcpSocket struct {
	Path                string
	GithubSubscribe     bool
	ProfileRegistration bool
}

// SubagentMcpSocket is the worker's sub-agent socket and the `mj-agents`
// role it backs: a parent delegates through it, a child only hands its
// report back.
type SubagentMcpSocket struct {
	Path                 string
	Role                 core.SubagentMcpRole
	Oracle               bool
	OrchestratorsEnabled bool
	// SubtleSubagents says whether a parent's spawn tool offers the subtle
	// task type.
	SubtleSubagents bool
	// ReviewTools says whether this launch offers the `mj-review` server
	// beside `mj-agents`.
	ReviewTools bool
	// ProfileRegistration is the actual profile registration outcome.
	// Legacy shared Codex homes use ACP; shared Claude homes skip these
	// tools entirely.
	ProfileRegistration bool
}

// toolNames are the `mj-agents` tools this socket's server lists, and so the
// tools a harness that asks before an MCP tool is allowed: Rust's
// `socket.role.tool_names(socket.oracle, socket.orchestrators_enabled)`.
// core's SubagentMcpRole.ToolNames takes the oracle and orchestrator flags
// once the mj-core sync ports them; until then it lists the base role's
// tools.
func (s *SubagentMcpSocket) toolNames() []string {
	return slices.Clone(s.Role.ToolNames(s.Oracle, s.OrchestratorsEnabled))
}

// givesAgentTools reports whether the harness gets mj-agents. Claude only
// gets it through a private profile. Other harnesses can also use ACP.
func (s *SubagentMcpSocket) givesAgentTools(harness core.HarnessKind) bool {
	return s != nil && (s.ProfileRegistration || harness != core.HarnessKindClaude)
}

func (s *LaunchSpec) offersDecisions() bool {
	socket := s.SubagentMCPSocket
	return socket.givesAgentTools(s.Harness) && socket.Role.OffersDecisions()
}

func (s *SubagentMcpSocket) givesReviewTools(harness core.HarnessKind) bool {
	return s.givesAgentTools(harness) && s.ReviewTools
}

// launchSubagentPolicy is the sub-agent policy a launch configuration gives
// the harness: none for a hand-back child, the configured one otherwise.
func launchSubagentPolicy(config *core.WorkerLaunchConfig) core.SubagentPolicy {
	if config.HandbackTool {
		return core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	}
	return config.Subagents
}

// launchExtraMcpServers are the configured MCP servers a launch
// configuration exposes, in name order: the global `[mcp]` servers and a
// reviewer launch's own.
func launchExtraMcpServers(config *core.WorkerLaunchConfig) []ReviewerMcpServer {
	// Reviewer-specific entries win over a global server of the same name:
	// the review launch is the more specific configuration.
	byName := map[string]core.ReviewMcpServer{}
	for _, server := range config.McpServers {
		byName[server.Name] = server
	}
	if config.ReviewerLaunch != nil {
		for _, server := range config.ReviewerLaunch.MCPServers {
			byName[server.Name] = server
		}
	}
	var servers []ReviewerMcpServer
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		servers = append(servers, NewReviewerMcpServer(byName[name]))
	}
	return servers
}

// ReviewerMcpServer is one configured MCP server exposed to the reviewer
// harness.
type ReviewerMcpServer struct {
	server core.ReviewMcpServer
}

func NewReviewerMcpServer(server core.ReviewMcpServer) ReviewerMcpServer {
	return ReviewerMcpServer{server: server}
}

// LaunchSpec is everything one ACP runtime needs to start and restart its
// bridge.
type LaunchSpec struct {
	guardianReviewTimeout time.Duration
	// goalControlAfterReceipt is a test hook that holds a goal control's
	// acknowledgement timeout until the adapter has received the request, then
	// returns the timeout to use.
	goalControlAfterReceipt func() time.Duration
	// planAfterPromptAnswer is a test hook that queues an approval after the
	// prompt answer wins selection and before the turn-end decision.
	planAfterPromptAnswer func(*planImplementationQueue)
	LoginIdentity         *ClaudeLoginIdentity
	// OperatorAway is live availability shared with the worker control
	// connection.
	OperatorAway        *OperatorAway
	ClearContextRequest *ContextReset
	// The relay supplies the Plan requirement for the next bridge.
	RestorePlan core.PlanRequirement
	// ContextRestore holds the settings to restore when a failed clear
	// reloads the old conversation.
	ContextRestore        *ContextReset
	GoalRecovery          *Shared[core.GoalRecoveryContext]
	Command               string
	Args                  []string
	Environment           map[string]string
	Cwd                   string
	AdditionalDirectories []string
	ToolCacheDirectories  []string
	ProjectMemory         *core.ProjectMemoryLaunchConfig
	// KimiRulesStaged is whether the session's private Kimi home allows the
	// tools of Mjolnir's servers.
	KimiRulesStaged bool

	// ExtraMCPServers are the configured stdio MCP servers this session gets
	// beyond Mjolnir's own: those of the global `[mcp]` configuration, and for
	// a reviewer also its own.
	ExtraMCPServers []ReviewerMcpServer
	// SubagentPolicy independently controls native tool suppression.
	SubagentPolicy core.SubagentPolicy
	// ManagedSubagent: this session belongs to another Mjolnir session,
	// independently of its MCP role.
	ManagedSubagent bool
	// TaskName is the managed child's task name from its peer identity,
	// when it has one. A new Codex session opened for such a child is
	// titled with it before its first prompt (see renameNewCodexSession).
	TaskName        *string
	InstructionRole *core.InstructionRole
	// SubagentMCPSocket is the private Mjolnir socket: parent delegation or
	// child handback.
	SubagentMCPSocket *SubagentMcpSocket
	UtilMCPSocket     *UtilMcpSocket
	// BridgeSpecPath is the supervisor spec the bridge command reads, when
	// this launch has one. It is rewritten from AcceptedConfig before every
	// bridge start, so a harness that can only take a selector before it
	// opens a session gets the value this session accepted at *this* launch
	// rather than the one it held when the worker started.
	BridgeSpecPath *string
	ResumeSession  *string
	// NativeSessionHistory is the history evidence for the native thread
	// named by ResumeSession.
	NativeSessionHistory NativeSessionHistory
	// AcceptedConfig holds the accepted selectors for this logical session,
	// shared across native bridge replacements. Workers seed this from their
	// durable relay.
	AcceptedConfig *Shared[core.AcceptedSessionConfig]
	// InitialModel is the model this session was created for, from the
	// launch config. See StartupModel.
	InitialModel *string
	Harness      core.HarnessKind
	// ImportedLogins is, for OpenCode, the staged logins this bridge's launch
	// imported; the idle session reloads once they change. Set when the
	// bridge starts.
	ImportedLogins  *ImportedLogins
	ExecutionPolicy core.ExecutionPolicy
	// Discovery: a discovery probe enumerates choices without selecting a
	// policy mode.
	Discovery bool
	// ApprovalChoices are the profile's approval choices from the launch
	// config: the Claude permission mode, read only through
	// sessionEnforcement, and whether the Mjolnir guardian reviews, read only
	// through guardianForLaunch.
	ApprovalChoices core.ApprovalChoices
	ACPActivity     core.AcpActivityClock
	// StepClock is when the step the agent is on began. Marked from the same
	// handlers as ACPActivity, but only where a new step actually starts.
	StepClock *core.StepClock
	// ToolsInFlight are the tool calls the agent has open, shared with the
	// durable relay that records them. The turn stall watchdog reads this: a
	// turn blocked in a long tool call is working, however silent the
	// protocol is (#1020).
	ToolsInFlight *core.ToolsInFlight
	// TerminalOwner: primary workers admit terminals and native resumes
	// through the cut owner. Scratch ACP connections have no relay and leave
	// this nil; a non-nil pointer whose value is gone means the owner went
	// away.
	TerminalOwner *weak.Pointer[RelayCell]
	// OwnChildren records the guardian's reviewer as Mjolnir's own process,
	// so no scan reports it as the agent's work. Nil on a connection whose
	// processes nothing scans.
	OwnChildren *ObserverChildren
	TurnContext *transcript.TurnContext
	// Verdict is retained for source compatibility. Active ACP turns never
	// consult Jev; completed-turn classification belongs to the durable relay
	// coordinator.
	Verdict     VerdictSource
	StallPolicy *core.StallPolicy
}

// launchTaskName is this worker's task name from its peer identity file,
// or nil when it has none (not a managed child, or an older launch that
// recorded none). A missing name only ever skips the explicit titling of
// a new Codex session; it never fails startup.
func launchTaskName(root string) *string {
	var peer core.WorkerPeerInfo
	if !readOptionalJSON(filepath.Join(root, core.WorkerPeerFile), &peer) {
		return nil
	}
	return peer.TaskName
}

// Clone is LaunchSpec's derived Clone: the copy shares the handles Rust
// shares through an Arc and owns its own collections.
func (s *LaunchSpec) Clone() LaunchSpec {
	clone := *s
	clone.Args = slices.Clone(s.Args)
	clone.Environment = maps.Clone(s.Environment)
	clone.AdditionalDirectories = slices.Clone(s.AdditionalDirectories)
	clone.ToolCacheDirectories = slices.Clone(s.ToolCacheDirectories)
	clone.ExtraMCPServers = slices.Clone(s.ExtraMCPServers)
	return clone
}

// workerRoot is the worker root this launch belongs to: the directory of its
// supervisor spec. It is false for a launch without one.
func (s *LaunchSpec) workerRoot() (string, bool) {
	if s.BridgeSpecPath == nil {
		return "", false
	}
	return workerRuntimePathParent(*s.BridgeSpecPath)
}

// StartupModel is the model the harness opens its session on: the one this
// session accepted, else the one it was created for.
//
// A harness that can only take its model before the session opens (Codex
// through `CODEX_CONFIG`, Claude through `session/new`) otherwise starts a
// new session on the profile default and is switched before its first turn.
// Codex prewarms its Responses connection with the default, and a
// sub-agent's first request for another model over that connection was
// refused (issue 1217). The accepted model wins as soon as there is one, so
// a model chosen later is never replaced by the one the session was created
// with.
func (s *LaunchSpec) StartupModel() *string {
	accepted, unlock := s.AcceptedConfig.Lock()
	defer unlock()
	model := accepted.Model
	if model == nil {
		model = s.InitialModel
	}
	if model == nil {
		return nil
	}
	copied := *model
	return &copied
}

// memoryMCPServer is the project-history server's name.
const memoryMCPServer = core.MemoryMcpServer

// stdioMCPServer is McpServer::Stdio(McpServerStdio::new(name,
// command).args(args).env(env)): the environment is whatever the caller
// set, which serializes as `[]` when there is none (the owned servers have
// none; a configured one passes its resolved variables).
func stdioMCPServer(server schema.McpServerStdio) schema.McpServer {
	if server.Args == nil {
		server.Args = []string{}
	}
	if server.Env == nil {
		server.Env = []schema.EnvVariable{}
	}
	return schema.McpServer{Stdio: &server}
}

func projectHistoryMCP(spec *LaunchSpec) []schema.McpServer {
	memory := spec.ProjectMemory
	// Older Kimi launches stored profile delivery. ACP registration takes
	// precedence over a same-named project server on every session open.
	if memory == nil || (spec.Harness != core.HarnessKindKimi && memory.MCPDelivery == core.ProjectMemoryMcpDeliveryHarnessProfile) {
		return nil
	}
	if spec.Harness == core.HarnessKindClaude && memory.HistorySocket == nil {
		return nil
	}
	args := []string{"worker", "memory-mcp"}
	if memory.HistorySocket != nil {
		args = append(args, "--history-socket", *memory.HistorySocket)
	}
	return []schema.McpServer{stdioMCPServer(approveOwnedMCP(spec, schema.McpServerStdio{
		Name: memoryMCPServer, Command: spec.Command, Args: args,
	}))}
}

func sessionRequestMeta(spec *LaunchSpec, includeHistoryTools bool, reopening bool) schema.Meta {
	if spec.Harness == core.HarnessKindCodex {
		// Codex can start an active stored goal during native open, before
		// Mjolnir can deliver its queued prompts.
		pauseGoal := reopening
		if !pauseGoal {
			goal, unlock := spec.GoalRecovery.Lock()
			pauseGoal = goal.Asking()
			unlock()
		}
		resumePolicy := "preserve"
		if pauseGoal {
			resumePolicy = "pause"
		}
		meta := schema.Meta{{Key: "jetbrains", Value: jsonvalue.Object{{Key: "air", Value: jsonvalue.Object{
			{Key: "goal", Value: jsonvalue.Object{{Key: "resumePolicy", Value: resumePolicy}}},
		}}}}}
		// The launch policy owns suppression independently of MCP exposure:
		// None and children suppress native delegation without a parent
		// socket.
		if spec.SubagentPolicy.SuppressesNative() {
			meta.Set("codex", jsonvalue.Object{{Key: "options", Value: jsonvalue.Object{
				{Key: "disallowedTools", Value: []any{"spawn_agent"}},
			}}})
		}
		return meta
	}
	if spec.Harness == core.HarnessKindAntigravity {
		return antigravityEagerServers(ownedACPMCPTools(spec))
	}
	if spec.Harness != core.HarnessKindClaude {
		return nil
	}
	// Raw results cover cycles without an AIR task. Foreground prompts end
	// at PromptResponse, and announced autonomous turns at their task end.
	claudeCode := jsonvalue.Object{{Key: "emitRawSDKMessages", Value: []any{
		jsonvalue.Object{{Key: "type", Value: "result"}},
	}}}
	options := jsonvalue.Object{{Key: "perTaskStopAffordance", Value: true}}
	// Claude builds its resume catalogue before ACP selector restoration.
	// With setup-token auth, only an explicit startup pin retains the 1M
	// model row.
	if model := spec.StartupModel(); model != nil {
		options.Set("model", *model)
	}
	if enforcement := sessionEnforcement(spec); enforcement != nil {
		if enabled, ok := enforcement.SessionSandbox(); ok {
			options.Set("sandbox", jsonvalue.Object{{Key: "enabled", Value: enabled}})
		}
	}
	// Hide native discovery, messaging/resumption and workflow
	// orchestration too. TaskStop stays because it also manages background
	// shell commands.
	var disallowed []any
	if spec.SubagentPolicy.SuppressesNative() {
		disallowed = []any{"Agent", "Task", "ListAgents", "SendMessage", "Workflow"}
	}
	if spec.offersDecisions() {
		disallowed = append(disallowed, "AskUserQuestion")
	}
	if len(disallowed) > 0 {
		options.Set("disallowedTools", disallowed)
	}
	if spec.ExecutionPolicy == core.ExecutionPolicyConfiguredApprovals {
		// A harness whose approval destination is this request supplies the
		// rule here, so the grant is scoped to the session even when the home
		// is not one Mjolnir staged (see HarnessKind.GhApproval).
		var allowed []any
		if _, ok := spec.Harness.GhApproval().(core.GhApprovalSessionOptions); ok {
			allowed = append(allowed, core.HarnessKindClaudeGhRule)
		}
		if includeHistoryTools {
			for _, server := range projectHistoryMCP(spec) {
				if server.Stdio != nil {
					allowed = append(allowed, fmt.Sprintf("mcp__%s__*", server.Stdio.Name))
				}
			}
		}
		if socket := spec.SubagentMCPSocket; socket != nil {
			for _, tool := range socket.toolNames() {
				allowed = append(allowed, fmt.Sprintf("mcp__%s__%s", core.SubagentMCPServer, tool))
			}
			if socket.ReviewTools {
				for _, tool := range core.ReviewMCPTools {
					allowed = append(allowed, fmt.Sprintf("mcp__%s__%s", core.ReviewMCPServer, tool))
				}
			}
		}
		if socket := spec.UtilMCPSocket; socket != nil {
			for _, tool := range core.UtilMcpCapabilitiesForLaunch(spec.Harness, socket.GithubSubscribe).ToolNames() {
				allowed = append(allowed, fmt.Sprintf("mcp__%s__%s", core.UtilMCPServer, tool))
			}
		}
		if len(allowed) > 0 {
			options.Set("allowedTools", allowed)
		}
	}
	claudeCode.Set("options", options)
	return schema.Meta{{Key: "claudeCode", Value: claudeCode}}
}

// antigravityEagerServers asks agy to offer the tools of Mjolnir's own servers
// to the model directly. Since 1.5.26 `agy acp` otherwise offers an ACP
// client's MCP tools only through its own `call_mcp_tool`, so a call by the
// tool's name is refused as unknown. agy does not keep the choice with the
// conversation: every request that opens a session asks again. Configured
// servers keep agy's default, so large ones do not fill the prompt.
func antigravityEagerServers(owned []ownedMcpServerTools) schema.Meta {
	names := []any{}
	for _, server := range owned {
		names = append(names, server.server)
	}
	if len(names) == 0 {
		return nil
	}
	return schema.Meta{{Key: "antigravity", Value: jsonvalue.Object{{Key: "eagerMcpServers", Value: names}}}}
}

// extraMCP is the servers a launch registers over ACP besides project
// history: the configured ones and Mjolnir's own. Claude and Kimi take the
// configured ones from their staged profile instead.
func extraMCP(spec *LaunchSpec) []schema.McpServer {
	var servers []schema.McpServer
	if core.ReviewMcpDeliveryForHarness(spec.Harness) == core.ReviewMcpDeliveryAcp {
		for _, entry := range spec.ExtraMCPServers {
			server := entry.server
			env := []schema.EnvVariable{}
			for _, name := range slices.Sorted(maps.Keys(server.Env)) {
				env = append(env, schema.EnvVariable{Name: name, Value: server.Env[name]})
			}
			servers = append(servers, stdioMCPServer(schema.McpServerStdio{
				Name: server.Name, Command: server.Command, Args: slices.Clone(server.Args), Env: env,
			}))
		}
	}
	if server := subagentACPMCP(spec); server != nil {
		servers = append(servers, *server)
	}
	if server := reviewACPMCP(spec); server != nil {
		servers = append(servers, *server)
	}
	if server := claudeACPMCP(spec); server != nil {
		servers = append(servers, *server)
	}
	return servers
}

// claudeACPMCP is the `mj-util` server, when this launch delivers it over
// ACP rather than through the staged profile.
func claudeACPMCP(spec *LaunchSpec) *schema.McpServer {
	socket := spec.UtilMCPSocket
	if socket == nil || socket.ProfileRegistration {
		return nil
	}
	server := stdioMCPServer(approveOwnedMCP(spec, schema.McpServerStdio{
		Name: core.UtilMCPServer, Command: workerExecutable(), Args: core.UtilMcpServerArgs(socket.Path, spec.Harness, socket.GithubSubscribe),
	}))
	return &server
}

// workerExecutable is the worker program the MCP servers it hosts run as:
// Rust's `std::env::current_exe()`, or `hel` when it cannot be found.
func workerExecutable() string {
	executable, err := os.Executable()
	if err != nil {
		return "hel"
	}
	return executable
}

// subagentACPMCP is the `mj-agents` server, when this launch delivers it
// over ACP. The worker decides delivery after checking profile ownership.
// Legacy shared Codex homes keep ACP delivery until the controller restages
// them.
func subagentACPMCP(spec *LaunchSpec) *schema.McpServer {
	if spec.Harness == core.HarnessKindClaude {
		return nil
	}
	socket := spec.SubagentMCPSocket
	if socket == nil || socket.ProfileRegistration {
		return nil
	}
	args := []string{
		"worker",
		"subagent-mcp",
		"--socket",
		socket.Path,
		// The server bounds a `wait` by what this harness's own MCP client
		// will hold open.
		"--harness",
		spec.Harness.ID(),
		"--role",
		socket.Role.ID(),
	}
	if !socket.SubtleSubagents {
		// Only the non-default value is passed, for older workers.
		args = append(args, "--subtle-subagents", "false")
	}
	server := stdioMCPServer(approveOwnedMCP(spec, schema.McpServerStdio{
		Name: core.SubagentMCPServer, Command: workerExecutable(), Args: args,
	}))
	return &server
}

// reviewACPMCP is the `mj-review` server, when this launch offers it and
// delivers it over ACP, on the same terms as `mj-agents`.
func reviewACPMCP(spec *LaunchSpec) *schema.McpServer {
	if spec.Harness == core.HarnessKindClaude {
		return nil
	}
	socket := spec.SubagentMCPSocket
	if socket == nil || socket.ProfileRegistration || !socket.ReviewTools {
		return nil
	}
	args := socket.Role.ReviewServerArgs(socket.Path, spec.Harness.ID())
	server := stdioMCPServer(approveOwnedMCP(spec, schema.McpServerStdio{
		Name: core.ReviewMCPServer, Command: workerExecutable(), Args: args,
	}))
	return &server
}

// ownedMcpServerTools is one Mjolnir-owned MCP server and the tools it lists.
type ownedMcpServerTools struct {
	server string
	tools  []string
}

// ownedACPMCPTools is the Mjolnir-owned MCP servers this launch registers
// over ACP, each with the tools it lists: project history, delegation and
// review. Servers a person configured are not Mjolnir's, so they are never
// in this list.
func ownedACPMCPTools(spec *LaunchSpec) []ownedMcpServerTools {
	var owned []ownedMcpServerTools
	for _, server := range projectHistoryMCP(spec) {
		if server.Stdio == nil {
			continue
		}
		// The history server lists its tools only with a history socket.
		var tools []string
		if spec.ProjectMemory != nil && spec.ProjectMemory.HistorySocket != nil {
			tools = workermcp.ToolNames()
		}
		owned = append(owned, ownedMcpServerTools{server: server.Stdio.Name, tools: tools})
	}
	if server := subagentACPMCP(spec); server != nil && server.Stdio != nil && spec.SubagentMCPSocket != nil {
		owned = append(owned, ownedMcpServerTools{
			server: server.Stdio.Name, tools: spec.SubagentMCPSocket.toolNames(),
		})
	}
	if server := reviewACPMCP(spec); server != nil && server.Stdio != nil {
		owned = append(owned, ownedMcpServerTools{server: server.Stdio.Name, tools: slices.Clone(core.ReviewMCPTools)})
	}
	if server := claudeACPMCP(spec); server != nil && server.Stdio != nil {
		owned = append(owned, ownedMcpServerTools{
			server: server.Stdio.Name, tools: core.UtilMcpCapabilitiesForLaunch(spec.Harness, spec.UtilMCPSocket.GithubSubscribe).ToolNames(),
		})
	}
	return owned
}

// parkToolBlockerForLaunch is why the agent of this launch cannot call the park
// tool, or not without a person's approval, or "". mcpAvailable is whether its
// bridge takes the servers it is offered.
func parkToolBlockerForLaunch(spec *LaunchSpec, mcpAvailable bool) string {
	const approval = "a person would have to approve the agent's answer"
	if spec.UtilMCPSocket == nil || !mcpAvailable {
		return "the agent is not offered the park tool"
	}
	if spec.ExecutionPolicy != core.ExecutionPolicyConfiguredApprovals {
		return ""
	}
	switch spec.Harness {
	// Mjolnir's servers are trusted by the session's allowed tools (Claude),
	// the server's approval mode (Codex), a grant (Antigravity) and the
	// worker's own answer (DSH). Muse's reviewer answers, never a person.
	case core.HarnessKindClaude, core.HarnessKindCodex, core.HarnessKindAntigravity, core.HarnessKindDsh, core.HarnessKindMuse:
		return ""
	case core.HarnessKindKimi:
		if spec.KimiRulesStaged {
			return ""
		}
		return approval
	// These send the call to Mjolnir as a permission request, which a person
	// may have to answer.
	case core.HarnessKindOpenCode, core.HarnessKindGrok, core.HarnessKindCopilot, core.HarnessKindVibe,
		core.HarnessKindMcode, core.HarnessKindMuseNative:
		return approval
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(spec.Harness)))
}

// approveOwnedMCP: only owned registrations opt in; yolo and other
// harnesses stay unchanged.
func approveOwnedMCP(spec *LaunchSpec, server schema.McpServerStdio) schema.McpServerStdio {
	if spec.Harness == core.HarnessKindCodex && spec.ExecutionPolicy == core.ExecutionPolicyConfiguredApprovals {
		server.Meta = jsonvalue.Object{{
			Key:   "codex",
			Value: jsonvalue.Object{{Key: "defaultToolsApprovalMode", Value: "approve"}},
		}}
	}
	return server
}

// antigravityProjectID is the project agy runs every ACP conversation in
// (its log says "Conversation using project ID: default-cli-project"). agy
// reads that project's permission grants from `config/projects/<id>.json`
// under its `--gemini-dir`.
const antigravityProjectID = "default-cli-project"

// antigravityGhGrant is agy's rule for commands whose first word is `gh`. Its
// Auto mode sends a `gh` call that leaves the sandbox to its reviewer, and
// the worker grants the command so an agent's GitHub work does not interrupt
// a person. agy keeps a person's own `deny` rules above this one.
const antigravityGhGrant = "command(gh)"

// stageAntigravityGrants trusts the Mjolnir-owned MCP servers this launch
// registered over ACP, for agy in its guardian (Auto) mode, which asks a
// person before every MCP tool call. agy names a call `mcp_<server>_<tool>`
// and the request says nothing more, so the title cannot tell
// `mj-agents`/`send_message` from a foreign server `mj-agents_send`/`message`.
// agy's own grant rule `mcp(<server>/*)` names the server, and agy matches it
// against the server that owns the tool, so the lookalike still asks (checked
// against agy 1.5.15; `tests/e2e/antigravity_owned_mcp_grants.py` repeats the
// check). That is the whole mechanism: the worker answers none of agy's
// permission requests for these servers. Claude's allowed tools and Codex's
// server approval mode do the same for those harnesses.
//
// Also grant reads below the home directory agy sees in its launch
// environment. A trailing directory separator allows nested files and keeps
// sibling paths outside the grant (checked against agy 1.5.15). This grants
// no home writes or commands; agy keeps applying its Auto-mode policy to
// those tools. One command grant is staged: `command(gh)`, Mjolnir's GitHub
// CLI approval, so an agent's issue and pull-request work reaches no person.
// A person's own `deny` rules stay above it.
//
// Also grant `write_file(<dir>/)` for each of the session's additional
// directories. In agy's terminal sandbox (1.5.15) the working directory stays
// writable but an additional directory is read-only unless such a grant
// exists, so a borrowed child's owner clone, extra repositories, mounts,
// project memory, and tool caches would otherwise be read-only there. A
// directory's own `.git` stays read-only whatever agy is granted (checked
// against agy 1.5.15).
//
// Unconstrained targets run agy with `--dangerously-skip-permissions`, which
// already approves every call.
func stageAntigravityGrants(spec *LaunchSpec) error {
	if spec.Harness != core.HarnessKindAntigravity || spec.ExecutionPolicy != core.ExecutionPolicyConfiguredApprovals {
		return nil
	}
	homeValue, ok := core.LookupEnvironment(spec.Environment, spec.Harness.HomeEnv())
	if !ok {
		return fmt.Errorf("the Antigravity launch has no %s, so its permission grants cannot be staged", spec.Harness.HomeEnv())
	}
	home := spec.Harness.HomeFromEnvironment(homeValue)
	// agy uses Go's os.UserHomeDir: USERPROFILE on Windows, HOME elsewhere.
	// Its process receives exactly spec.Environment, without worker
	// inheritance.
	homeVariable := "HOME"
	if runtime.GOOS == "windows" {
		homeVariable = "USERPROFILE"
	}
	userHome, ok := core.LookupEnvironment(spec.Environment, homeVariable)
	if !ok {
		return fmt.Errorf("the Antigravity launch has no %s, so its home read grant cannot be staged", homeVariable)
	}
	if !filepath.IsAbs(userHome) || filepath.Dir(filepath.Clean(userHome)) == filepath.Clean(userHome) {
		return fmt.Errorf("Antigravity %s must name an absolute home directory below the filesystem root: %s", homeVariable, userHome)
	}
	path := filepath.Join(home, "config", "projects", antigravityProjectID+".json")
	var existing *any
	if bytes, err := os.ReadFile(path); err == nil {
		value, err := jsonvalue.Parse(bytes)
		if err != nil {
			return fmt.Errorf("parse Antigravity project file %s: %w", path, err)
		}
		existing = &value
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read Antigravity project file %s: %w", path, err)
	}
	// Every home read rule a launch has staged into this profile, so a later
	// launch with another home removes the earlier rule instead of keeping
	// both homes readable. It is written before the project file, so a rule
	// can never reach the project file without being recorded here first. It
	// lives outside agy's config directory, which agy reads as its own.
	stagedPath := filepath.Join(home, "mj-home-read-grants.json")
	stagedReads, err := readStagedRules(stagedPath)
	if err != nil {
		return err
	}
	readRule, err := homeReadRule(userHome)
	if err != nil {
		return err
	}
	if !slices.Contains(stagedReads, readRule) {
		stagedReads = append(stagedReads, readRule)
		if err := writeStagedRules(stagedPath, stagedReads); err != nil {
			return err
		}
	}
	// The write rules follow the same ordering for the same reason: recorded
	// first, so a launch with other directories later removes them. Each
	// launch records the union with the earlier rules before the project
	// file changes, and trims the record to its own rules after. A rule the
	// project file already holds that no launch recorded is a person's own:
	// it stays in `allow` and is never recorded, so no later launch removes it.
	stagedWritesPath := filepath.Join(home, "mj-staged-write-grants.json")
	stagedWrites, err := readStagedRules(stagedWritesPath)
	if err != nil {
		return err
	}
	recorded := slices.Clone(stagedWrites)
	allowed := antigravityAllowedRules(existing)
	var writeRules []string
	for _, directory := range spec.AdditionalDirectories {
		rule, err := directoryWriteRule(directory)
		if err != nil {
			return err
		}
		personsOwn := !slices.Contains(stagedWrites, rule) && slices.ContainsFunc(allowed, func(entry any) bool {
			text, ok := entry.(string)
			return ok && text == rule
		})
		if !personsOwn && !slices.Contains(writeRules, rule) {
			writeRules = append(writeRules, rule)
		}
	}
	for _, rule := range writeRules {
		if !slices.Contains(stagedWrites, rule) {
			stagedWrites = append(stagedWrites, rule)
		}
	}
	if !slices.Equal(stagedWrites, recorded) {
		if err := writeStagedRules(stagedWritesPath, stagedWrites); err != nil {
			return err
		}
		recorded = slices.Clone(stagedWrites)
	}
	var servers []string
	for _, owned := range ownedACPMCPTools(spec) {
		servers = append(servers, owned.server)
	}
	project, err := withAntigravityGrants(existing, servers, readRule, stagedReads, writeRules, stagedWrites)
	if err != nil {
		return fmt.Errorf("update Antigravity project file %s: %w", path, err)
	}
	project = append(project, '\n')
	if err := core.AtomicWrite(path, project); err != nil {
		return fmt.Errorf("write Antigravity project file %s: %w", path, err)
	}
	if !slices.Equal(recorded, writeRules) {
		if err := writeStagedRules(stagedWritesPath, writeRules); err != nil {
			return err
		}
	}
	return nil
}

// antigravityAllowedRules is serde_json's
// `pointer("/permissionGrants/permissionGrants/allow").as_array()` over the
// existing project file: nil when any step is missing or of another type.
func antigravityAllowedRules(existing *any) []any {
	if existing == nil {
		return nil
	}
	root, ok := (*existing).(jsonvalue.Object)
	if !ok {
		return nil
	}
	grants, ok := root.Get("permissionGrants")
	if !ok {
		return nil
	}
	grantsObject, ok := grants.(jsonvalue.Object)
	if !ok {
		return nil
	}
	config, ok := grantsObject.Get("permissionGrants")
	if !ok {
		return nil
	}
	configObject, ok := config.(jsonvalue.Object)
	if !ok {
		return nil
	}
	allow, ok := configObject.Get("allow")
	if !ok {
		return nil
	}
	entries, _ := allow.([]any)
	return entries
}

// readStagedRules is the rules a launch has staged into the profile, in
// path; none if no launch has staged any yet. It lives outside agy's config
// directory, which agy reads as its own.
func readStagedRules(path string) ([]string, error) {
	bytes, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var rules []string
	if err := json.Unmarshal(bytes, &rules); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if rules == nil {
		return nil, fmt.Errorf("parse %s: invalid type: null, expected a sequence", path)
	}
	return rules, nil
}

func writeStagedRules(path string, rules []string) error {
	if rules == nil {
		rules = []string{}
	}
	bytes, err := acpMarshalPretty(rules)
	if err != nil {
		return fmt.Errorf("serialize the staged Antigravity grants: %w", err)
	}
	bytes = append(bytes, '\n')
	if err := core.AtomicWrite(path, bytes); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// directoryWriteRule is agy's rule for writes below an additional
// directory, with the same trailing-separator boundary as homeReadRule. A
// relative directory or the filesystem root fails visibly instead of
// granting writes elsewhere.
func directoryWriteRule(directory string) (string, error) {
	// A root is its own parent on every platform (`/`, `C:\`).
	if clean := filepath.Clean(directory); !filepath.IsAbs(directory) || filepath.Dir(clean) == clean {
		return "", fmt.Errorf("an Antigravity additional directory must be an absolute path below the filesystem root: %s", directory)
	}
	joined := directory
	if !strings.HasSuffix(joined, string(filepath.Separator)) {
		joined += string(filepath.Separator)
	}
	if !utf8.ValidString(joined) {
		return "", fmt.Errorf("Antigravity additional directory is not UTF-8: %s", strings.ToValidUTF8(directory, "\uFFFD"))
	}
	return "write_file(" + joined + ")", nil
}

// acpMarshalPretty is serde_json::to_vec_pretty of a value: two spaces of
// indentation, `": "` after a key, `[]` and `{}` when empty, and no HTML
// escaping.
func acpMarshalPretty(value any) ([]byte, error) {
	compact, err := jsonvalue.Marshal(value)
	if err != nil {
		return nil, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		return nil, err
	}
	return pretty.Bytes(), nil
}

// homeReadRule is agy's rule for reads below userHome. The trailing
// separator keeps same-prefix siblings such as `/home/al2` outside a grant
// for `/home/al`.
func homeReadRule(userHome string) (string, error) {
	directory := userHome
	if !strings.HasSuffix(directory, string(filepath.Separator)) {
		directory += string(filepath.Separator)
	}
	if !utf8.ValidString(directory) {
		return "", errors.New("Antigravity home is not UTF-8")
	}
	return "read_file(" + directory + ")", nil
}

// withAntigravityGrants is agy's project file with `mcp(<server>/*)` allowed
// for servers and for no other Mjolnir server, plus readRule and writeRules
// and none of the earlier stagedReads or stagedWrites. Other project entries
// and grants, including a person's own `write_file` rules, are preserved.
// existing is the decoded project file, nil when there is none (a non-nil
// pointer to nil is a file holding JSON null).
func withAntigravityGrants(existing *any, servers []string, readRule string, stagedReads, writeRules, stagedWrites []string) ([]byte, error) {
	object := func(parent jsonvalue.Object, key string) (jsonvalue.Object, error) {
		value, ok := parent.Get(key)
		if !ok {
			return jsonvalue.Object{}, nil
		}
		child, ok := value.(jsonvalue.Object)
		if !ok {
			return nil, fmt.Errorf("%s is not a JSON object", key)
		}
		return child.Clone(), nil
	}
	rule := func(server string) string { return "mcp(" + server + "/*)" }
	var project any = jsonvalue.Object{}
	if existing != nil {
		project = *existing
	}
	root, ok := project.(jsonvalue.Object)
	if !ok {
		return nil, errors.New("the project file is not a JSON object")
	}
	root = root.Clone()
	grants, err := object(root, "permissionGrants")
	if err != nil {
		return nil, err
	}
	config, err := object(grants, "permissionGrants")
	if err != nil {
		return nil, err
	}
	var allow []any
	if value, ok := config.Get("allow"); ok {
		entries, ok := value.([]any)
		if !ok {
			return nil, errors.New("allow is not a JSON array")
		}
		allow = slices.Clone(entries)
	}
	owned := make([]string, len(core.ReservedMcpServerNames))
	for i, server := range core.ReservedMcpServerNames {
		owned[i] = rule(server)
	}
	allow = slices.DeleteFunc(allow, func(entry any) bool {
		text, ok := entry.(string)
		return ok && (text == readRule || text == antigravityGhGrant ||
			slices.Contains(stagedReads, text) || slices.Contains(stagedWrites, text) ||
			slices.Contains(writeRules, text) || slices.Contains(owned, text))
	})
	for _, server := range servers {
		allow = append(allow, rule(server))
	}
	allow = append(allow, readRule)
	for _, rule := range writeRules {
		allow = append(allow, rule)
	}
	allow = append(allow, antigravityGhGrant)
	config.Set("allow", allow)
	grants.Set("permissionGrants", config)
	root.Set("permissionGrants", grants)
	encoded, err := acpMarshalPretty(root)
	if err != nil {
		return nil, fmt.Errorf("serialize the project file: %w", err)
	}
	return encoded, nil
}

func sessionMCP(spec *LaunchSpec, includeHistoryTools bool) []schema.McpServer {
	servers := extraMCP(spec)
	if includeHistoryTools {
		servers = append(servers, projectHistoryMCP(spec)...)
	}
	return servers
}

// toolCacheDirectoryVariables are the environment variables that name
// Mjolnir's build-tool cache directories. The worker adds these to the
// session's additional directories, and the notice for directories a harness
// cannot take uses them to say what was dropped.
var toolCacheDirectoryVariables = [3]string{"MJ_TOOL_CACHE_DIR", "MJ_NX_HOME_DIR", "MJ_TOOL_CACHE_HOME"}

// SessionDirectories is the additional directories one ACP connection can
// take, and what could not be passed.
//
// An agent that accepts `additionalDirectories` says so in
// `sessionCapabilities`. One that does not rejects a non-empty list and
// fails session creation (Grok Build: "a session works only in its cwd",
// #1433), so the list is withheld from it and the session starts with its
// working directory alone.
type SessionDirectories struct {
	Accepted []string
	// Notice is set when directories were withheld: what the person should
	// know.
	Notice *l10n.Message
}

// sessionDirectoriesNegotiate decides which of spec's additional directories
// the session request carries. grokShell is the `grokShell` flag of the
// agent's `initialize` `_meta`, nil when it is missing or not a boolean.
//
// Grok Build 2.0 (`grokShell: false`) takes additional directories without
// advertising the capability, within its own limits (grokNewSessionDirectories,
// grokResumeDirectories). Every other agent without the capability gets none.
func sessionDirectoriesNegotiate(spec *LaunchSpec, capabilities *schema.SessionCapabilities, grokShell *bool) SessionDirectories {
	if (capabilities != nil && capabilities.AdditionalDirectories != nil) || len(spec.AdditionalDirectories) == 0 {
		return SessionDirectories{Accepted: slices.Clone(spec.AdditionalDirectories)}
	}
	if spec.Harness == core.HarnessKindGrok && grokShell != nil && !*grokShell {
		if spec.ResumeSession != nil {
			return grokResumeDirectories(spec, *spec.ResumeSession)
		}
		return grokNewSessionDirectories(spec)
	}
	notice := l10n.Msg("%s does not accept additional directories over ACP and limits a session to its working directory, so this session starts without them: %s. The agent may not be able to read or write these directories.",
		spec.Harness.DisplayName(), describeSessionDirectories(spec, spec.AdditionalDirectories))
	return SessionDirectories{Accepted: []string{}, Notice: &notice}
}

// describeSessionDirectories names each directory by what it is for.
func describeSessionDirectories(spec *LaunchSpec, directories []string) l10n.Message {
	toolCache := spec.ToolCacheDirectories
	if toolCache == nil {
		var existingWritable []string
		if spec.Cwd != "" {
			existingWritable = []string{spec.Cwd}
		}
		toolCache = toolCacheWritableDirectories(spec.Environment, existingWritable, false)
	}
	var described l10n.Message
	for index, directory := range directories {
		var words l10n.Message
		switch {
		case spec.ProjectMemory != nil && samePath(spec.ProjectMemory.Root, directory):
			words = l10n.Msg("project memory %s", directory)
		case slices.ContainsFunc(toolCache, func(cache string) bool { return samePath(cache, directory) }):
			words = l10n.Msg("tool cache %s", directory)
		default:
			words = l10n.Msg("workspace directory %s", directory)
		}
		if index == 0 {
			described = words
		} else {
			described = l10n.Msg("%s; %s", described, words)
		}
	}
	return described
}

// grokNewSessionDirectories is what Grok Build 2.0 takes on `session/new`.
// It resolves symlinks and refuses, with -32602, a list in which two
// directories overlap (equal, or one inside the other) or in which the
// working directory and every additional directory sit directly in one
// parent directory. The directories that would be refused are withheld and
// the person is told; the rest are passed.
func grokNewSessionDirectories(spec *LaunchSpec) SessionDirectories {
	resolve := func(path string) string {
		if resolved, err := core.EvalSymlinks(path); err == nil {
			return filepath.Clean(resolved)
		}
		return filepath.Clean(path)
	}
	accepted := []string{}
	resolved := []string{resolve(spec.Cwd)}
	var overlapping []string
	for _, directory := range spec.AdditionalDirectories {
		candidate := resolve(directory)
		if slices.ContainsFunc(resolved, func(kept string) bool { return pathWithin(kept, candidate) || pathWithin(candidate, kept) }) {
			overlapping = append(overlapping, directory)
			continue
		}
		accepted = append(accepted, directory)
		resolved = append(resolved, candidate)
	}
	var siblings []string
	if len(accepted) > 0 {
		parent := filepath.Dir(resolved[0])
		if parent != "" && parent != "." && !slices.ContainsFunc(resolved, func(path string) bool { return !samePath(filepath.Dir(path), parent) }) {
			siblings, accepted = accepted, []string{}
		}
	}
	result := SessionDirectories{Accepted: accepted}
	name := spec.Harness.DisplayName()
	switch {
	case len(overlapping) > 0 && len(siblings) > 0:
		notice := l10n.Msg("%s refuses overlapping additional directories (%s) and additional directories that all share the working directory's parent (%s), so this session starts without them. The agent may not be able to read or write these directories.",
			name, describeSessionDirectories(spec, overlapping), describeSessionDirectories(spec, siblings))
		result.Notice = &notice
	case len(overlapping) > 0:
		notice := l10n.Msg("%s refuses additional directories that are the same as, inside, or around the working directory or another additional directory, so this session starts without: %s. The agent may not be able to read or write these directories.",
			name, describeSessionDirectories(spec, overlapping))
		result.Notice = &notice
	case len(siblings) > 0:
		notice := l10n.Msg("%s refuses additional directories when the working directory and all of them sit directly in the same parent directory, so this session starts without: %s. The agent may not be able to read or write these directories.",
			name, describeSessionDirectories(spec, siblings))
		result.Notice = &notice
	}
	return result
}

// grokResumeDirectories is what Grok Build 2.0 takes on `session/resume` and
// `session/load`. It fixes a session's directories when the session is
// created and refuses, with -32602, any non-empty list that differs from
// them; an empty list keeps the recorded ones. So nothing is passed, and the
// person is told about the additional directories the session did not record.
func grokResumeDirectories(spec *LaunchSpec, sessionID string) SessionDirectories {
	recorded, known := grokRecordedWorkspacePaths(spec, sessionID)
	var missing []string
	for _, directory := range spec.AdditionalDirectories {
		if !known || !slices.ContainsFunc(recorded, func(path string) bool { return sameDirectory(path, directory) }) {
			missing = append(missing, directory)
		}
	}
	result := SessionDirectories{Accepted: []string{}}
	if len(missing) > 0 {
		notice := l10n.Msg("%s keeps the directories a resumed session was created with, so this session continues without these additional directories: %s. The agent may not be able to read or write them.",
			spec.Harness.DisplayName(), describeSessionDirectories(spec, missing))
		result.Notice = &notice
	}
	return result
}

// grokRecordedWorkspacePaths is the `workspacePaths` Grok Build 2.0 recorded
// for a session in `$GROK_HOME/agent-host/sessions/<id>/meta.json`; known is
// false when they cannot be read.
func grokRecordedWorkspacePaths(spec *LaunchSpec, sessionID string) (paths []string, known bool) {
	if sessionID == "" || sessionID != filepath.Base(sessionID) || !filepath.IsLocal(sessionID) {
		return nil, false
	}
	home, ok := core.LookupEnvironment(spec.Environment, "GROK_HOME")
	if !ok || home == "" {
		userHome, hasHome := core.LookupEnvironment(spec.Environment, "HOME")
		if !hasHome || userHome == "" {
			userHome, hasHome = core.LookupEnvironment(spec.Environment, "USERPROFILE")
		}
		if !hasHome || userHome == "" {
			var err error
			userHome, err = os.UserHomeDir()
			if err != nil {
				return nil, false
			}
		}
		home = filepath.Join(userHome, ".grok")
	}
	raw, err := os.ReadFile(filepath.Join(home, "agent-host", "sessions", sessionID, "meta.json"))
	if err != nil {
		return nil, false
	}
	var meta struct {
		WorkspacePaths []string `json:"workspacePaths"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return nil, false
	}
	return meta.WorkspacePaths, true
}

// sameDirectory is whether a and b name one directory, following symlinks
// where both resolve.
func sameDirectory(a, b string) bool {
	if samePath(a, b) {
		return true
	}
	resolvedA, errA := core.EvalSymlinks(a)
	resolvedB, errB := core.EvalSymlinks(b)
	return errA == nil && errB == nil && samePath(resolvedA, resolvedB)
}

// pathComponents are the parts of path that tell it apart from another: a
// trailing separator or a `.` part does not.
func pathComponents(path string) []string {
	var parts []string
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	return parts
}

// samePath is Rust's PathBuf equality: paths compare by their components, so
// a trailing separator or a `.` component does not tell them apart.
func samePath(a, b string) bool {
	return filepath.IsAbs(a) == filepath.IsAbs(b) && slices.Equal(pathComponents(a), pathComponents(b))
}

// pathWithin is whether path is dir or inside it, by components.
func pathWithin(dir, path string) bool {
	dirParts, pathParts := pathComponents(dir), pathComponents(path)
	return filepath.IsAbs(dir) == filepath.IsAbs(path) && len(dirParts) <= len(pathParts) &&
		slices.Equal(dirParts, pathParts[:len(dirParts)])
}

// SystemPromptAppend keeps vendor prompt shapes at the ACP request boundary.
//
//sumtype:decl
type SystemPromptAppend interface {
	isSystemPromptAppend()
}

type SystemPromptAppendStandard struct {
	Value schema.SystemPrompt
}

type SystemPromptAppendAntigravity struct {
	Value string
}

func (SystemPromptAppendStandard) isSystemPromptAppend()    {}
func (SystemPromptAppendAntigravity) isSystemPromptAppend() {}

func systemPromptParameters(meta schema.Meta, prompt SystemPromptAppend) (schema.Meta, *schema.SystemPrompt) {
	switch prompt := prompt.(type) {
	case SystemPromptAppendStandard:
		systemPrompt := prompt.Value
		return meta, &systemPrompt
	case SystemPromptAppendAntigravity:
		meta = meta.Clone()
		if meta == nil {
			meta = schema.Meta{}
		}
		vendor := jsonvalue.Object{}
		if value, ok := meta.Get("antigravity"); ok {
			existing, ok := value.(jsonvalue.Object)
			if !ok {
				panic("Antigravity metadata must be an object")
			}
			vendor = existing.Clone()
		}
		vendor.Set("systemPrompt", jsonvalue.Object{{Key: "append", Value: prompt.Value}})
		meta.Set("antigravity", vendor)
		return meta, nil
	}
	return meta, nil
}

func newSessionRequest(spec *LaunchSpec, directories []string, includeHistoryTools bool, systemPrompt SystemPromptAppend) schema.NewSessionRequest {
	meta, prompt := systemPromptParameters(sessionRequestMeta(spec, includeHistoryTools, false), systemPrompt)
	return schema.NewSessionRequest{
		Cwd:                   spec.Cwd,
		AdditionalDirectories: slices.Clone(directories),
		MCPServers:            sessionMCP(spec, includeHistoryTools),
		SystemPrompt:          prompt,
		Meta:                  meta,
	}
}

func loadSessionRequest(spec *LaunchSpec, directories []string, sessionID schema.SessionId, systemPrompt SystemPromptAppend) schema.LoadSessionRequest {
	meta, prompt := systemPromptParameters(sessionRequestMeta(spec, true, true), systemPrompt)
	return schema.LoadSessionRequest{
		SessionID:             sessionID,
		Cwd:                   spec.Cwd,
		AdditionalDirectories: slices.Clone(directories),
		// The servers Mjolnir owns travel on every launch, because a bridge
		// that opens the session again is a new harness process: Codex builds
		// the resumed thread's MCP set from this request and recovers nothing
		// it was not given (#1085). Replay filtering belongs to the
		// notification handler; omitting history here removes its tools after
		// restart.
		MCPServers:   sessionMCP(spec, true),
		SystemPrompt: prompt,
		Meta:         meta,
	}
}

func resumeSessionRequest(spec *LaunchSpec, directories []string, sessionID schema.SessionId, systemPrompt SystemPromptAppend) schema.ResumeSessionRequest {
	meta, prompt := systemPromptParameters(sessionRequestMeta(spec, true, true), systemPrompt)
	return schema.ResumeSessionRequest{
		SessionID:             sessionID,
		Cwd:                   spec.Cwd,
		AdditionalDirectories: slices.Clone(directories),
		MCPServers:            sessionMCP(spec, true),
		SystemPrompt:          prompt,
		Meta:                  meta,
	}
}

// ContextReset is the settings captured from the old native conversation
// before retiring it.
type ContextReset struct {
	RequestID string
	Selectors [][2]string
	Mode      *string
}

func durationOr(value, fallback time.Duration) time.Duration {
	if value == 0 {
		return fallback
	}
	return value
}
