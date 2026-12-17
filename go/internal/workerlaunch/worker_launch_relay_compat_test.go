package workerlaunch

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type rev119SubagentChoice struct {
	Model  string  `json:"model"`
	Effort *string `json:"effort,omitempty"`
}

func (c *rev119SubagentChoice) UnmarshalJSON(data []byte) error {
	type plain rev119SubagentChoice
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*plain)(c))
}

type rev119SubagentPolicy struct {
	Mode            core.SubagentPolicyMode `json:"mode"`
	Straightforward *rev119SubagentChoice   `json:"straightforward,omitempty"`
	Subtle          *rev119SubagentChoice   `json:"subtle,omitempty"`
	Orchestrators   bool                    `json:"orchestrators,omitempty"`
	Model           *string                 `json:"model,omitempty"`
	Effort          *string                 `json:"effort,omitempty"`
}

func decodeRev119SubagentPolicy(t *testing.T, data json.RawMessage) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"straightforward", "subtle"} {
		if _, found := fields[field]; found {
			t.Fatalf("rev-119 launch contains %s: %s", field, data)
		}
	}
	var policy rev119SubagentPolicy
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		t.Fatalf("rev-119 strict policy decode: %v\n%s", err, data)
	}
}

func decodeRev119WorkerLaunch(t *testing.T, data []byte) {
	t.Helper()
	var launch struct {
		Subagents json.RawMessage `json:"subagents"`
	}
	if err := json.Unmarshal(data, &launch); err != nil {
		t.Fatal(err)
	}
	decodeRev119SubagentPolicy(t, launch.Subagents)
}

func TestHarnessQualifiedPoliciesStayCompatibleWithRev119Workers(t *testing.T) {
	if core.RelayProtocolVersion < 119 {
		t.Fatalf("relay protocol = %d, want at least the frozen 119 compatibility boundary", core.RelayProtocolVersion)
	}
	claude, antigravity := core.HarnessKindClaude, core.HarnessKindAntigravity
	policy := core.SubagentPolicy{
		Mode:            core.SubagentPolicyMjolnir,
		Straightforward: &core.SubagentChoice{Harness: &claude, Model: "opus"},
		Subtle:          &core.SubagentChoice{Harness: &antigravity, Model: "claude-opus-5-5"},
		Orchestrators:   true,
		NoOracle:        true,
	}
	launch := core.WorkerLaunchConfig{
		SessionID:             "session",
		ReviewTrigger:         core.ReviewTriggerOff,
		ClaudePermissionMode:  core.ClaudePermissionModeAuto,
		ExecutionPolicy:       core.ExecutionPolicyConfiguredApprovals,
		HarnessRuntime:        core.HarnessRuntimePolicyManaged,
		Subagents:             policy.ForLaunch(core.HarnessKindClaude, nil).ForWorkerLaunch(),
		SubtleSubagents:       true,
		AgentMailboxesEnabled: true,
		Harness:               core.HarnessKindClaude,
		BridgeArgs:            []string{},
		Environment:           map[string]string{},
		Cwd:                   "/workspace",
		MjolnirGuardian:       true,
	}
	encoded, err := json.Marshal(launch)
	if err != nil {
		t.Fatal(err)
	}
	decodeRev119WorkerLaunch(t, encoded)

	restart := core.RelayRequestRestartHarnessInPlace{
		OperationID:     "move",
		ExpectedStoreID: "store",
		LaunchConfig:    launch,
	}
	if !core.RelayRequestSupportedAt(restart, 119) {
		t.Fatal("harness-qualified restart no longer supports rev-119 workers")
	}
	encoded, err = json.Marshal(restart)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Params struct {
			LaunchConfig json.RawMessage `json:"launch_config"`
		} `json:"params"`
	}
	if err := json.Unmarshal(encoded, &request); err != nil {
		t.Fatal(err)
	}
	decodeRev119WorkerLaunch(t, request.Params.LaunchConfig)

	policy.NoWorkers, policy.NoOracle, policy.Orchestrators = true, false, false
	launch.Subagents = policy.ForWorkerLaunch()
	launch.Oracle = policy.OracleEnabled()
	encoded, err = json.Marshal(launch)
	if err != nil {
		t.Fatal(err)
	}
	decodeRev119WorkerLaunch(t, encoded)
	var restored core.WorkerLaunchConfig
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	role, ok := restored.SubagentMCPRole()
	if !ok || role != core.SubagentMcpRoleMessageOnly || !restored.Oracle || !restored.Subagents.SuppressesNative() {
		t.Fatalf("oracle-only launch lost its grants: role %q, oracle %t, policy %+v", role, restored.Oracle, restored.Subagents)
	}
	restart.LaunchConfig = restored
	if !core.RelayRequestSupportedAt(restart, 119) {
		t.Fatal("top-level Oracle-only launches already work on rev-119")
	}
	// Earlier workers exclude ask_oracle from the child role even if
	// the launch has Oracle enabled. They cannot honor both grants.
	restart.LaunchConfig.Environment = map[string]string{core.SessionManagedSubagentEnv: "1"}
	restart.LaunchConfig.HandbackTool = true
	if core.RelayRequestSupportedAt(restart, 119) || core.RelayRequestSupportedAt(restart, core.RelayChildOracleProtocol-1) ||
		!core.RelayRequestSupportedAt(restart, core.RelayChildOracleProtocol) {
		t.Fatal("Oracle with handback needs a worker that supports both tools")
	}
}
