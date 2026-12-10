package controller

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWindowsRawLaunchCleanupUsesVerbatimPaths(t *testing.T) {
	config := windowsTargetConfig()
	session := store.CheckpointTestSession("session-test")
	session.TargetTemplateID = "winbox"
	path := `C:\` + strings.Repeat(`directory\`, 30) + `repo`
	session.ProjectDirectory = &path
	controller := Controller{Config: config, State: core.NewStateState()}
	executor := &ctlTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if !command.IsWindowsCommand() {
			t.Fatal("cleanup was not a Windows command")
		}
		script, err := core.DecodePowershellCommand(command.Args[len(command.Args)-1])
		if err != nil {
			t.Fatal(err)
		}
		for _, fragment := range []string{core.WindowsVerbatimPathPowerShell, "[IO.File]::Delete", "$common=V $common", "catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }", "if ($gitStatus -ne 0) { exit 0 }", path} {
			if !strings.Contains(script, fragment) {
				t.Fatalf("cleanup lacks %q", fragment)
			}
		}
		return core.CommandOutput{}, nil
	}
	if err := controller.removeRawLaunchRecord(&session, executor); err != nil {
		t.Fatal(err)
	}
}
