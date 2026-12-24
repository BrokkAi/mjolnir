// Port of mj-tui/src/setup/tests/results.rs.

package tui

import (
	"maps"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestResultsFromAClosedSetupDoNotChangeTheNewDraft(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.BeginSetup()
	old := setupDialog(t, dashboard).generation
	dashboard.CancelModal()
	dashboard.BeginSetup()
	fresh := setupDialog(t, dashboard).generation
	original := setupValueClone(setupDialog(t, dashboard).draft)
	detected := *dashboard.config.Get()
	detected.Targets = maps.Clone(detected.Targets)
	detected.Targets["stale-discovery"] = core.TargetTemplateLocalBare{}
	dashboard.SetupDiscovered(old, setupDetection(DetectScopeRuntimes, detected), nil)
	dashboard.SetupSaved(old, *dashboard.config.Get(), false, nil)
	dialog := setupDialog(t, dashboard)
	if dialog.generation != fresh {
		t.Fatalf("generation = %d, want %d", dialog.generation, fresh)
	}
	if !setupValueEqual(dialog.draft, original) {
		t.Fatal("a closed dialog's result changed the new draft")
	}
}

func TestDetectionReportKeepsALongFixReachableUntilSettingsCloses(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.BeginSetup()
	setupChoose(t, dashboard, "targets")
	generation := setupDialog(t, dashboard).generation
	fix := "To enforce them, have systemd delegate the controllers to user sessions: create " +
		"`/etc/systemd/system/user@.service.d/80-delegate.conf` containing `[Service]` and " +
		"`Delegate=pids memory cpu`, run `sudo systemctl daemon-reload`, then log in again. " +
		strings.Repeat("Padding so the report outgrows the band. ", 50) +
		" The tail of the fix is only reachable by scrolling."
	dashboard.SetupDiscovered(generation, SetupDetection{
		ProfileReadiness: map[string]*string{},
		Scope:            DetectScopeRuntimes,
		Config:           core.DefaultConfig(),
		RejectedRuntimes: []wiretypes.RejectedRuntime{{
			Kind:  "podman",
			Label: "Podman on nas",
			Detail: "systemd does not delegate the cpu and memory cgroup controllers to this " +
				"user, so sessions start without them.",
			Remediation: &fix,
		}},
	}, nil)
	// The status line counts and points at the view; it never carries the
	// fix, which a band this size would truncate.
	notice := setupDialog(t, dashboard).notice
	if notice == nil || !strings.Contains(*notice, "1 was left out; Detection results says why.") ||
		strings.Contains(*notice, "delegate") {
		t.Fatalf("notice = %v", notice)
	}

	setupActivate(t, dashboard, SetupControlDetectionResults)
	// The event loop renders between keys; the view's scroll maximum comes
	// from that render.
	if top := strings.Join(drawn(dashboard, 140, 34), "\n"); strings.Contains(top, "only reachable by scrolling") {
		t.Fatalf("the tail must start below the fold:\n%s", top)
	}
	dashboard.HandleKey(key(tea.KeyEnd))
	if shown := strings.Join(drawn(dashboard, 140, 34), "\n"); !strings.Contains(shown, "The tail of the fix is only reachable by scrolling.") {
		t.Fatalf("the end of the report must reach the tail of the fix:\n%s", shown)
	}

	// Esc leaves the report; the page keeps the report until Settings
	// closes.
	dashboard.HandleKey(key(tea.KeyEscape))
	if setupDialog(t, dashboard).report != nil {
		t.Fatal("Esc leaves the report")
	}
	setupActivate(t, dashboard, SetupControlBack)
	setupChoose(t, dashboard, "targets")
	if rejected := setupDialog(t, dashboard).detectionRejected; len(rejected) != 1 {
		t.Fatalf("rejected = %v", rejected)
	}
	setupActivate(t, dashboard, SetupControlDetectionResults)
	if setupDialog(t, dashboard).report == nil {
		t.Fatal("the report opens again")
	}

	// A fresh Settings knows nothing of the previous run's report.
	dashboard.CancelModal()
	dashboard.BeginSetup()
	if rejected := setupDialog(t, dashboard).detectionRejected; len(rejected) != 0 {
		t.Fatalf("rejected = %v", rejected)
	}
}

// A machine is asked what it runs when it is added, and the answer takes as
// long as SSH does. An answer that arrives after the connection was edited
// describes a host the draft no longer names: it must add no runtime to the
// draft and say nothing on the machine's page, which now shows another host.
func TestAMachineAnswerForAnEditedConnectionIsDropped(t *testing.T) {
	t.Run("a setting that is not the connection keeps the answer", aMachineAnswerSurvivesAnEditOfAnotherSetting)
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginAddMachine()
	dashboard.HandlePaste("dev@builder.example.test")
	check, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionDiscoverSetup)
	if !ok || len(check.Machines) != 1 {
		t.Fatalf("adding a machine asks it what it runs, got %#v", check)
	}
	asked, ok := check.Machines[0].Second.(core.MachineSsh)
	if !ok {
		t.Fatal("builder is an SSH machine")
	}

	// The host is corrected while the first one is still being asked.
	setupChoose(t, dashboard, "host")
	dashboard.HandlePaste(".internal")
	dashboard.HandleKey(key(tea.KeyEnter))
	dialog := setupDialog(t, dashboard)
	if host := setupValuePath(dialog.draft, "machines", "builder", "host"); !setupValueEqual(host, "builder.example.test.internal") {
		t.Fatalf("host = %s", setupValueDisplay(host))
	}

	dashboard.SetupDiscovered(check.Generation, SetupDetection{
		ProfileReadiness: map[string]*string{},
		Scope:            DetectScopeRuntimes,
		Config:           core.DefaultConfig(),
		Machines: []wiretypes.MachineRuntimeProbe{{
			MachineID: "builder",
			Machine:   asked,
			Finding: wiretypes.MachineFindingAnswered{
				Runtimes: []wiretypes.DaemonPair[string, core.TargetTemplate]{
					{First: "builder", Second: core.TargetTemplateSshBare{
						SSH:             asked.SSH,
						Permissions:     core.PermissionModeGuardian,
						WorkspacePrefix: core.DefaultWorkspacePrefix,
					}},
				},
			},
		}},
	}, nil)
	dialog = setupDialog(t, dashboard)
	if runtimes := client.MachineRuntimeIDs(dialog.draft, "builder"); len(runtimes) != 0 {
		t.Fatalf("the old host's runtimes were added: %v", runtimes)
	}
	if lines := dialog.machineCheckLines(80); len(lines) != 0 {
		t.Fatalf("the page speaks for a host it no longer names: %v", lines)
	}
	// The question is over, so the corrected host can be asked.
	dialog.form.Focus(SetupControlCheckMachine)
	again, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionDiscoverSetup)
	if !ok {
		t.Fatal("Test asks the corrected host")
	}
	if corrected, ok := again.Machines[0].Second.(core.MachineSsh); !ok || corrected.SSH.Host != "builder.example.test.internal" {
		t.Fatalf("asked %#v", again.Machines[0].Second)
	}
}

// A machine that runs containers but whose workspace directory rules out its
// bare runtime (#2303) says so on its own page, where that directory is set.
func TestAMachinesPageSaysWhyItsBareRuntimeWasLeftOut(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	config := core.DefaultConfig()
	machine := core.MachineSsh{SSH: core.SshConnection{Host: "old.example.test"}, WorkspacePrefix: "./"}
	config.Machines["old"] = machine
	dashboard.SetConfig(config)
	dashboard.BeginSetup()
	setupChoose(t, dashboard, "machines")
	setupChoose(t, dashboard, "old")
	dialog := setupDialog(t, dashboard)
	dialog.form.Focus(SetupControlCheckMachine)
	check, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionDiscoverSetup)
	if !ok {
		t.Fatal("Test asks the machine")
	}
	dashboard.SetupDiscovered(check.Generation, SetupDetection{
		ProfileReadiness: map[string]*string{},
		Scope:            DetectScopeRuntimes,
		Config:           core.DefaultConfig(),
		Machines: []wiretypes.MachineRuntimeProbe{{
			MachineID: "old",
			Machine:   check.Machines[0].Second,
			Finding: wiretypes.MachineFindingAnswered{Runtimes: []wiretypes.DaemonPair[string, core.TargetTemplate]{
				{First: "old", Second: core.TargetTemplateSshBare{SSH: machine.SSH, Permissions: core.PermissionModeGuardian, WorkspacePrefix: "./"}},
				{First: "old-docker", Second: core.TargetTemplateSshDocker{SSH: machine.SSH, ContainerTemplate: core.ContainerTemplate{
					Image: client.DefaultImage, PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
				}}},
			}},
		}},
	}, nil)
	dialog = setupDialog(t, dashboard)
	if runtimes := client.MachineRuntimeIDs(dialog.draft, "old"); !slices.Equal(runtimes, []string{"old-docker"}) {
		t.Fatalf("runtimes = %v", runtimes)
	}
	shown := strings.Join(strings.Fields(strings.NewReplacer("│", " ", "┃", " ").Replace(strings.Join(drawn(dashboard, 140, 40), " "))), " ")
	for _, want := range []string{"Added its runtimes: old-docker.", `workspace_prefix "./" must name a directory`, "Correct the machine's workspace directory"} {
		if !strings.Contains(shown, want) {
			t.Fatalf("the page does not say %q:\n%s", want, shown)
		}
	}
}

// A machine is asked what it runs the moment it is added, and an unreachable
// one takes as long as SSH does to say so. Leaving the changed draft in that
// time asks first, and the answer then arrives while that question is up.
// The answer still belongs to the dialog: dropped, it would leave the dialog,
// once the person chooses to keep editing, asking forever, with Test and
// Detect runtimes switched off behind a detection that had already finished.
func TestAMachineAnswerThatArrivesOverTheDiscardQuestionStillFinishesTheCheck(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginAddMachine()
	dashboard.HandlePaste("dev@builder.example.test")
	check, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionDiscoverSetup)
	if !ok {
		t.Fatal("adding a machine asks it what it runs")
	}
	// Esc leaves the machine's page, then Machines, then Settings, which
	// asks before discarding the new machine.
	for range 3 {
		dashboard.HandleKey(key(tea.KeyEscape))
	}
	confirm, ok := dashboard.mode.(ModeConfirm)
	if !ok {
		t.Fatalf("leaving a changed draft asks first; the dashboard shows %T", dashboard.mode)
	}
	dashboard.SetupDiscovered(check.Generation, SetupDetection{
		ProfileReadiness: map[string]*string{},
		Scope:            DetectScopeRuntimes,
		Config:           core.DefaultConfig(),
		Machines: []wiretypes.MachineRuntimeProbe{{
			MachineID: "builder",
			Machine:   check.Machines[0].Second,
			Finding: wiretypes.MachineFindingUnreachable{
				Detail:      "`ssh dev@builder.example.test true` failed: Connection timed out",
				Remediation: "Check that builder.example.test is up.",
			},
		}},
	}, nil)
	// Keep editing.
	dashboard.activateConfirmationButton(confirm.confirmation, 0)
	dialog := setupDialog(t, dashboard)
	if dialog.discovering || dialog.checkingMachine != nil {
		t.Fatal("the dialog is still waiting for an answer that arrived")
	}
	if _, unreachable := dialog.machineUnreachable("builder"); !unreachable {
		t.Fatal("the answer was dropped")
	}
}

// An answer is about the connection it was asked over. The workspace
// directory is no part of it, so editing it while the machine answers keeps
// the answer: the page says why the machine did not answer, and its build
// cache is not asked over the connection that just failed.
func aMachineAnswerSurvivesAnEditOfAnotherSetting(t *testing.T) {
	dashboard := dashboardWithSession(stoppedSession())
	dashboard.beginAddMachine()
	dashboard.HandlePaste("dev@slow.example.test")
	check, ok := dashboard.HandleKey(key(tea.KeyEnter)).(DashboardActionDiscoverSetup)
	if !ok || len(check.Machines) != 1 {
		t.Fatalf("adding a machine asks it what it runs, got %#v", check)
	}
	setupChoose(t, dashboard, "workspace_prefix")
	dashboard.HandlePaste("-elsewhere")
	dashboard.HandleKey(key(tea.KeyEnter))
	dashboard.SetupDiscovered(check.Generation, SetupDetection{
		ProfileReadiness: map[string]*string{},
		Scope:            DetectScopeRuntimes,
		Config:           core.DefaultConfig(),
		Machines: []wiretypes.MachineRuntimeProbe{{
			MachineID: "slow",
			Machine:   check.Machines[0].Second,
			Finding: wiretypes.MachineFindingUnreachable{
				Detail:      "`ssh dev@slow.example.test true` failed: Connection timed out",
				Remediation: "Check that slow.example.test is up.",
			},
		}},
	}, nil)
	dialog := setupDialog(t, dashboard)
	if _, unreachable := dialog.machineUnreachable("slow"); !unreachable {
		t.Fatal("the answer was dropped for an edit that is not the connection")
	}
	if action := dashboard.HandleKey(key(tea.KeyDown)); !setupActionIsNone(action) {
		t.Fatalf("a machine that did not answer was asked about its build cache: %#v", action)
	}
}
