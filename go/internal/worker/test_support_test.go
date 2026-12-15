// Port of mj-worker/src/test_support.rs.

// Fixtures shared by more than one test file in this package.

package worker

import (
	"fmt"
	"log"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// testSupportWaitFor is test_support::wait_for: a hang detector for fixtures
// that perform real filesystem, process, or socket I/O. It runs future on its
// own goroutine and panics when it takes longer than ioTimeout. Tests of
// application deadlines use their own controlled clock.
//
// Rust awaits future on the test's own task, so a panic in it fails the test
// and unwinds through its cleanup. A panic on another goroutine would end the
// test binary instead, skipping every cleanup (TempDir removal, process
// teardown), so future's panic is raised again on the caller's goroutine.
func testSupportWaitFor[T any](description string, future func() T) T {
	type outcome struct {
		value    T
		panicked bool
		payload  any
	}
	done := make(chan outcome, 1)
	go func() {
		finished := false
		defer func() {
			if !finished {
				// recover is nil only for runtime.Goexit.
				done <- outcome{panicked: true, payload: recover()}
			}
		}()
		value := future()
		finished = true
		done <- outcome{value: value}
	}()
	select {
	case result := <-done:
		if result.panicked {
			if result.payload == nil {
				panic(fmt.Sprintf("waiting for %s: the waiting goroutine exited without a result", description))
			}
			panic(result.payload)
		}
		return result.value
	case <-time.After(ioTimeout):
		panic(fmt.Sprintf("timed out waiting for %s", description))
	}
}

// testSupportGit is test_support::git: run Git in repository and return its
// trimmed standard output. It panics when Git cannot run or fails.
//
// Every test that builds a repository needs this, so it lives here rather
// than once per test file. Callers that only need the side effect discard
// the returned text.
func testSupportGit(repository string, arguments ...string) string {
	command := exec.Command("git", arguments...)
	command.Dir = repository
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		panic(fmt.Sprintf("git %q: %v", arguments, err))
	}
	if !output.Status.Success() {
		panic(fmt.Sprintf("git %q: %s", arguments, fromUTF8Lossy(output.Stderr)))
	}
	return strings.TrimSpace(string(output.Stdout))
}

// scopedLogCaptureSeesEveryCallsite is test_support's tracing workaround.
// tracing-core caches each callsite's interest process-wide, so the Rust
// tests install a global subscriber that keeps every callsite asking the
// scoped one. log/slog has no callsite cache, so there is nothing to do.
func scopedLogCaptureSeesEveryCallsite() {}

// testSupportUseSlog replaces the global logger until restore runs. slog.SetDefault
// with a custom handler also rewires the standard log package's output, and
// restoring the default slog.Logger does not undo that, so restore must put
// log's writer and flags back as well; otherwise later tests log into this
// test's handler (and a synctest test would replace its channels with
// bubble-owned ones).
func testSupportUseSlog(logger *slog.Logger) (restore func()) {
	previousLogger := slog.Default()
	previousWriter := log.Writer()
	previousFlags := log.Flags()
	slog.SetDefault(logger)
	return func() {
		slog.SetDefault(previousLogger)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	}
}

// launchConfig is a Codex launch whose harness home is profileHome, shared by
// the tests on every platform.
func launchConfig(profileHome string) core.WorkerLaunchConfig {
	const sessionID = "018f9dd2-a3b4-7c8d-9000-123456789abc"
	return core.WorkerLaunchConfig{
		CPUAccounting:         core.CpuAccountingModeProcessTree,
		NoGithubCredentials:   false,
		Oracle:                false,
		InitialCommands:       []core.InitialWorkerCommand{},
		ReviewerLaunch:        nil,
		Subagents:             core.SubagentPolicy{Mode: core.SubagentPolicyNative},
		HandbackTool:          false,
		SubagentKind:          nil,
		AgentMailboxesEnabled: true,
		SubtleSubagents:       true,
		InitialModel:          nil,
		ReviewTrigger:         core.ReviewTriggerOff,
		ReviewCapture:         false,
		GoalResumeRequest:     nil,
		TargetEnvironment:     map[string]string{},
		SeedImageEnvironment:  false,
		RunMode:               core.WorkerRunModeHarness,
		SessionID:             sessionID,
		Harness:               core.HarnessKindCodex,
		HarnessHome:           profileHome,
		AuthenticationMarker:  nil,
		BridgeCommand:         "/usr/bin/false",
		BridgeArgs:            []string{},
		HarnessRuntime:        core.HarnessRuntimePolicyAmbient,
		Environment:           map[string]string{"CODEX_HOME": profileHome},
		ExcludedEnvironment:   []string{},
		Cwd:                   ".local/share/hel/workspaces/session/repo",
		AdditionalDirectories: []string{},
		NativeSessionID:       nil,
		ProjectMemory:         nil,
		ExecutionPolicy:       core.ExecutionPolicyUnconstrained,
		ClaudePermissionMode:  core.ClaudePermissionModeAuto,
		MjolnirGuardian:       true,
		ObservePolicy:         nil,
	}
}
