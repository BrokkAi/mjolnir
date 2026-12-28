package daemon

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// saveIdleWindowsClaude stores a Claude session on a Windows host whose work
// ended two hours ago, past an idle limit of 50 minutes, and pins a Windows
// worker for the daemon. The host does not have that worker yet.
func saveIdleWindowsClaude(t *testing.T, id string) (core.SessionRecord, *core.MaterializedSession) {
	t.Helper()
	configureTopLevel(t, core.HarnessKindClaude)
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	if _, _, err := core.ConfigUpdate(func(c *core.Config) (struct{}, error) {
		minutes := uint32(50)
		c.Advanced.IdleParkAfterMinutes = &minutes
		c.Targets["win"] = template
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	record.HarnessKind = core.HarnessKindClaude
	record.TargetTemplateID = "win"
	record.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + id}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	record.TargetRuntime = &runtime
	project := `C:\work\repo`
	record.ProjectDirectory = &project
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	projection := core.MaterializedSessionEmpty(id)
	projection.AppliedEventOrdinal = 9
	projection.AppliedEventDigest = strings.Repeat("1", 64)
	projection.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "first", CompletedOrdinal: 7, CompletedAtMs: 1, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
	if err := store.SaveMaterializedSession(&projection); err != nil {
		t.Fatal(err)
	}
	decideWorkComplete(t, id, store.WorkCompleteStateOpen, 7, 2*time.Hour)
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	return record, &projection
}

// windowsHelperHost is a Windows host that can run the pinned helper only
// after an upload has published it.
type windowsHelperHost struct {
	core.ProcessExecutor
	unreachable, published bool
	schedule               string
	commands, uploads      int
	onUpload               func() error
}

func (h *windowsHelperHost) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	h.commands++
	line := strings.Join(command.Args, " ")
	switch {
	case command.Purpose == "detect target platform":
		return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
	case h.unreachable:
		return core.CommandOutput{Status: 255}, nil
	case command.Purpose == "publish and link Mjolnir worker":
		h.published = true
	case strings.Contains(line, "--hel-run") && !h.published:
		return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
	case strings.Contains(line, "claude-jobs"):
		return core.CommandOutput{Stdout: []byte(h.schedule + "\n"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}
	return core.CommandOutput{}, nil
}

func (h *windowsHelperHost) ExecuteWithStdin(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	h.uploads++
	if _, err := io.Copy(io.Discard, input); err != nil || h.onUpload == nil {
		return core.CommandOutput{}, err
	}
	return core.CommandOutput{}, h.onUpload()
}

func (h *windowsHelperHost) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return h.ExecuteWithStdin(command, input)
}

// The first upgrade after an upgrade of mj finds no helper on a Windows host
// (#2259). It uploads the helper to learn whether Claude has saved jobs, but
// only for a session that is otherwise ready to park, and then checks again.
// Recovery offers its park under the worker's permit and never uploads.
func TestUpgradeParkPutsTheMissingHelperOnWindows(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = "session-1"
	record, projection := saveIdleWindowsClaude(t, id)
	state := testRuntimeStateLoadingTheStore(t)
	save := func(queued ...core.MaterializedQueuedPrompt) error {
		projection.QueuedPrompts = queued
		return store.SaveMaterializedSession(projection)
	}
	const upgrade, dead = controller.IdleParkInsteadOfUpgrade, controller.IdleParkDeadWorker
	for _, tc := range []struct {
		name        string
		mode        controller.IdleParkMode
		host        windowsHelperHost
		idle        time.Duration
		wantOffer   bool
		wantUploads int
		untouched   bool
	}{
		{name: "no saved jobs", mode: upgrade, idle: 2 * time.Hour, wantOffer: true, wantUploads: 1,
			host: windowsHelperHost{schedule: "absent", onUpload: func() error {
				if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
					t.Errorf("the upload held upgrade admission: %v", labels)
				}
				return nil
			}}},
		{name: "helper already there", mode: upgrade, idle: 2 * time.Hour, wantOffer: true, host: windowsHelperHost{schedule: "absent", published: true}},
		{name: "saved jobs", mode: upgrade, idle: 2 * time.Hour, wantUploads: 1, host: windowsHelperHost{schedule: "present"}},
		{name: "prompt queued during the upload", mode: upgrade, idle: 2 * time.Hour, wantUploads: 1,
			host: windowsHelperHost{schedule: "absent", onUpload: func() error {
				return save(core.MaterializedQueuedPrompt{CommandID: "next", Content: []any{}, QueuedAtMs: core.EpochMillis()})
			}}},
		{name: "upload fails", mode: upgrade, idle: 2 * time.Hour, wantUploads: 1,
			host: windowsHelperHost{schedule: "absent", onUpload: func() error { return errors.New("disk full") }}},
		{name: "host unreachable", mode: upgrade, idle: 2 * time.Hour, host: windowsHelperHost{unreachable: true}},
		{name: "not idle for the limit", mode: upgrade, idle: time.Minute, untouched: true, host: windowsHelperHost{schedule: "absent"}},
		{name: "dead worker", mode: dead, idle: 2 * time.Hour, host: windowsHelperHost{schedule: "absent"}},
	} {
		if err := save(); err != nil {
			t.Fatal(err)
		}
		decideWorkComplete(t, id, store.WorkCompleteStateOpen, 7, tc.idle)
		loaded, err := controller.ControllerLoad()
		if err != nil {
			t.Fatal(err)
		}
		host := tc.host
		offered := state.offerReplacementPark(t.Context(), &loaded, id, record.Target, tc.mode, &host) != nil
		if offered != tc.wantOffer || host.uploads != tc.wantUploads || (host.commands == 0) != tc.untouched {
			t.Errorf("%s: offered=%v uploads=%d commands=%d", tc.name, offered, host.uploads, host.commands)
		}
	}
}
