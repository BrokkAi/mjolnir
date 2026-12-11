package controller

import (
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWindowsChildGateRefusesReportChildrenBeforePreparationOrRegistration(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_WINDOWS_CHILD_GATE") {
		return
	}
	installIsolatedWriter(t)
	const parentID = "0123456789abcdef0123456789abcdef"
	config := registrationConfig()
	windows := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "windows.test", Os: core.SshHostOsWindows}}
	posix := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posix.test", Os: core.SshHostOsPosix}}
	config.Targets["windows"] = windows
	config.Targets["posix"] = posix
	controller := registrationController(config)
	parent := store.CheckpointTestSession(parentID)
	parent.State = core.SessionStateRunning
	parent.TargetTemplateID = "windows"
	parent.Target = core.TargetLocatorSshBare{Host: "windows.test", Workspace: `workspaces\` + parentID}
	settings := core.TargetRuntimeSettingsFromTemplate(windows)
	parent.TargetRuntime = &settings
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	controller.State.Sessions.Insert(parentID, parent)
	saveFixtureState(t, controller)
	for _, kind := range []core.SubagentKind{core.SubagentKindWorker, core.SubagentKindOracle} {
		request := workerRequest(parentID, "test", "gate-"+string(kind), "work")
		request.Kind = kind
		if _, err := controller.RegisterSubagent(request); err == nil || !strings.Contains(err.Error(), "Windows sub-agents") {
			t.Fatalf("%s registration: %v", kind, err)
		}
	}
	if _, err := controller.PrepareSubagentReportRoot(parentID, unusedExecutor()); err == nil || !strings.Contains(err.Error(), "Windows sub-agents") {
		t.Fatalf("report preparation: %v", err)
	}
	orchestrator := workerRequest(parentID, "orchestrator", "orchestrator", "work")
	orchestrator.Orchestrator = true
	if _, err := controller.RegisterOrchestratorWithManager(orchestrator, OrchestratorPlacement{TargetID: "windows"}, nil); err == nil || !strings.Contains(err.Error(), "Windows sub-agents") {
		t.Fatalf("orchestrator registration: %v", err)
	}
	if err := controller.RequireChildReportSession(parentID); err == nil || !strings.Contains(err.Error(), "Windows sub-agents") {
		t.Fatalf("wake: %v", err)
	}
	launch, err := controller.ReviewerLaunchConfig(parentID, "codex", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	withReport := workerRequest(parentID, "review", "review-with-report", "review")
	withReport.Kind = core.SubagentKindReviewer
	withReport.ReviewerLaunch = &launch
	withReport.ReportRoot = ctlStr(`C:\reports`)
	if _, err := controller.RegisterSubagent(withReport); err == nil || !strings.Contains(err.Error(), "Windows sub-agents") {
		t.Fatalf("report-bearing reviewer registration: %v", err)
	}
	for _, role := range []core.ReviewChildRole{core.ReviewChildRoleReviewer, core.ReviewChildRoleBriefWriter} {
		reviewer := workerRequest(parentID, "review", "review-"+strconv.Itoa(int(role)), "review")
		reviewer.Kind = core.SubagentKindReviewer
		copy := launch
		copy.Role = role
		reviewer.ReviewerLaunch = &copy
		if _, err := controller.RegisterSubagent(reviewer); err != nil {
			t.Fatalf("Windows %v registration: %v", role, err)
		}
	}
	parent.TargetTemplateID = "posix"
	parent.Target = core.TargetLocatorSshBare{Host: "posix.test", Workspace: "workspaces/" + parentID}
	settings = core.TargetRuntimeSettingsFromTemplate(posix)
	parent.TargetRuntime = &settings
	controller.State.Sessions.Insert(parentID, parent)
	if err := controller.RequireChildReportSession(parentID); err != nil {
		t.Fatalf("POSIX child target: %v", err)
	}
}
