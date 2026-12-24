package daemon

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const goneWindowsConfig = "[machines.gone]\nkind = \"ssh\"\nhost = \"gone.invalid\"\nos = \"windows\"\n[targets.gone]\nkind = \"bare\"\nmachine = \"gone\"\n"

// startupCleanupWarnings reads only each line's message: the test's own name is
// in its data directory, so any error that names a path mentions a cleanup.
func startupCleanupWarnings(logs *lockedBuffer) []string {
	var warnings []string
	for line := range strings.Lines(logs.String()) {
		_, text, _ := strings.Cut(line, `level=WARN msg="`)
		message, _, _ := strings.Cut(text, `"`)
		if strings.Contains(message, "leanup") {
			warnings = append(warnings, line)
		}
	}
	return warnings
}

// Hard-won: #2426: an attempt that failed before it saved the session was repeated every second.
func TestStartupCleanupWaitsAfterAnAttemptThatSavedNothing(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	writeGoneHostConfig(t, goneWindowsConfig)
	windows := goneHostSession(t, "windows-start", core.SessionStateStartupCleanup)
	windows.Target = core.TargetLocatorSshBare{Host: "gone.invalid", Workspace: `.local\share\hel\workspaces\windows-start`}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "gone.invalid", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	windows.TargetRuntime = &settings
	linux := goneHostSession(t, "linux-start", core.SessionStateStartupCleanup)
	for _, session := range []*core.SessionRecord{&windows, &linux} {
		session.UpdatedAt = "2000-01-01T00:00:00Z"
		resumeSaveSession(t, session)
	}
	state := testRuntimeStateLoadingTheStore(t)
	logs := startupRetryLogs(t)
	idle := func() bool {
		attempt, refusal := state.sessionGate().TryStart(windows.ID, core.BackgroundWorkWorkerPreparation)
		if refusal != nil {
			return false
		}
		attempt.Release()
		return withOwner(state, func(owner *runtimeStateOwner) bool { return len(owner.lifecycle) == 0 })
	}
	readable, err := os.ReadFile(core.ConfigPath())
	resumeMust(t, err)
	resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("invalid = ["), 0o600))
	for range 3 {
		state.resumeStartupCleanups(t.Context(), t.Context(), false)
		startupTestWaitUntil(t, 60*time.Second, "both attempts to be reported", func() bool { return len(startupCleanupWarnings(logs)) >= 2 && idle() })
	}
	if warnings := startupCleanupWarnings(logs); len(warnings) != 2 {
		t.Fatalf("three ticks in a row = %d warnings, want one for each session:\n%s", len(warnings), strings.Join(warnings, ""))
	}
	if attempts := strings.Count(logs.String(), `msg="lifecycle cleanup will retry"`); attempts != 1 {
		t.Fatalf("three ticks in a row ran %d Linux attempts, want 1", attempts)
	}

	// A configured host that only stops answering is retried, and each cause
	// is reported once.
	resumeMust(t, os.WriteFile(core.ConfigPath(), readable, 0o600))
	for want := 3; want <= 7; want += 2 {
		state.resumeStartupCleanups(t.Context(), t.Context(), true)
		startupTestWaitUntil(t, 60*time.Second, "the cleanups of the offline host to end", func() bool {
			return strings.Count(logs.String(), `msg="lifecycle cleanup will retry"`) >= want && idle()
		})
	}
	if got := strings.Count(logs.String(), `level=WARN msg="could not prepare Windows cleanup worker"`); got != 1 {
		t.Errorf("%d warnings about preparing an offline Windows host, want 1", got)
	}
	if got := len(startupCleanupWarnings(logs)); got != 5 {
		t.Errorf("%d warnings in all, want 5", got)
	}
}
