package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWindowsChildGateStopsDaemonCreationAndWake(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	windows := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "windows.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	config := core.DefaultConfig()
	config.Targets["windows"] = windows
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/home/test/.codex")
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("child gate")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "0123456789abcdef0123456789abcdef"
	const childID = "1123456789abcdef0123456789abcdef"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.TargetTemplateID = "windows"
	parent.Target = core.TargetLocatorSshBare{Host: "windows.test", Workspace: `workspaces\` + parentID}
	settings := core.TargetRuntimeSettingsFromTemplate(windows)
	parent.TargetRuntime = &settings
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateParked)
	child.TargetTemplateID = "windows"
	childWorkerID := childID
	child.Target = core.TargetLocatorSshBare{Host: "windows.test", Workspace: `workspaces\` + parentID, WorkerID: &childWorkerID}
	child.TargetRuntime = &settings
	relation := runtimeTestSubagent(childID, parentID)
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	runtime := testRuntimeStateLoadingTheStore(t)
	for _, kind := range []core.SubagentKind{core.SubagentKindWorker, core.SubagentKindOracle} {
		request := sessiontypes.RegisterSubagentRequest{Kind: kind, ParentSessionID: parentID, TaskName: "task", ProfileID: "codex", InitialPrompt: "work", RequestKey: "new-" + string(kind)}
		if _, err := runtime.StartSubagentSession(t.Context(), request); err == nil || !strings.Contains(err.Error(), "Windows sub-agents") {
			t.Fatalf("%s creation: %v", kind, err)
		}
		if found, err := store.LookupSubagentRequest(parentID, kind.RequestKey(request.RequestKey)); err != nil || found != nil {
			t.Fatalf("%s unexpectedly registered: %v %v", kind, found, err)
		}
	}
	reportRoot := `C:\reports`
	withReport := sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindReviewer, ParentSessionID: parentID, TaskName: "review", ProfileID: "codex", InitialPrompt: "review", RequestKey: "review-with-report", ReportRoot: &reportRoot}
	if _, err := runtime.StartSubagentSession(t.Context(), withReport); err == nil || !strings.Contains(err.Error(), "Windows sub-agents") {
		t.Fatalf("report-bearing reviewer creation: %v", err)
	}
	target := "windows"
	request := core.SubagentToolRequest{RequestID: "new-orchestrator", Action: core.SubagentToolActionSpawnOrchestrator{TaskName: "orchestrator", Instructions: "work", Target: &target}}
	if _, err := runtime.startOrchestratorSession(t.Context(), parentID, request, nil); err == nil || !strings.Contains(err.Error(), "Windows sub-agents") {
		t.Fatalf("orchestrator creation: %v", err)
	}
	if err := runtime.UnparkSubagent(t.Context(), childID); err == nil || !strings.Contains(err.Error(), "Windows sub-agents") {
		t.Fatalf("parked child wake: %v", err)
	}
	record, err := store.ReadDurableSessionRecord(childID)
	if err != nil || record == nil || record.State != core.SessionStateParked {
		t.Fatalf("child after refused wake: %+v, %v", record, err)
	}
}
