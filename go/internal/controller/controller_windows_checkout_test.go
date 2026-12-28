package controller

import (
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsAttachedCheckoutPositionUsesEncodedGit(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_CHECKOUT_GIT"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	digest := strings.Repeat("a", 64)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: digest}}}})
	path := `C:\Projects\100% project`
	var calls int
	executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		line := strings.Join(command.Args, " ")
		parts := strings.Split(line, `"`)
		var encoded string
		for i, part := range parts {
			if part == "--request" && i+2 < len(parts) {
				encoded = parts[i+2]
			}
		}
		request, err := core.DecodeWindowsGitRequest(encoded)
		if err != nil || len(request.Args) < 4 || request.Args[1] != path {
			t.Fatalf("request=%+v err=%v line=%s", request, err, line)
		}
		calls++
		text := "0123456789abcdef\n"
		if request.Args[2] == "symbolic-ref" {
			text = "refs/heads/main\n"
		}
		return core.CommandOutput{Stdout: []byte(text), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}}
	config := windowsTargetConfig()
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.TargetTemplateID = "winbox"
	settings := core.TargetRuntimeSettingsFromTemplate(config.Targets["winbox"])
	session.TargetRuntime = &settings
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\test`}
	result, err := rawCheckoutPositionWithCheckout(&session, core.CheckoutAttached{Path: path}, &config, path, false, executor)
	if err != nil {
		t.Fatal(err)
	}
	if result.headCommit != "0123456789abcdef" || result.branch == nil || *result.branch != "main" || calls != 2 {
		t.Fatalf("position=%+v calls=%d", result, calls)
	}
}
