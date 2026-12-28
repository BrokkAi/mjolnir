// Port of the action validation tests of mj-server/src/server/tests.rs. The
// sample snapshot is the sample's projection, or the hand-built equivalent
// while the projection is unported (see sampleSnapshot).

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// validationStatus is the status of the refusal validateAction returned, and
// the refusal itself; the test fails when the error is not an *apiError.
func validationRefusal(t *testing.T, err error) *apiError {
	t.Helper()
	var refusal *apiError
	if !errors.As(err, &refusal) {
		t.Fatalf("validation = %v, want an *apiError refusal", err)
	}
	return refusal
}

func newAction(targetID, bundleID string, projectDirectory *string, allocation core.SessionResourceAllocation) ControllerActionNew {
	title := "New work"
	action := ControllerActionNew{
		RememberLaunchChoices: true,
		RememberContainerSize: true,
		ProfileID:             "codex-1",
		BundleID:              bundleID,
		TargetID:              targetID,
		Title:                 &title,
		ProjectDirectory:      projectDirectory,
	}
	if allocation != nil {
		action.ResourceAllocation = &allocation
	}
	return action
}

func TestTerminalSessionActionsValidateAgainstTheirPublishedCapabilities(t *testing.T) {
	// Refusing a Restart asks the store whether a container upgrade is held.
	if !inIsolatedStore(t, "TestTerminalSessionActionsValidateAgainstTheirPublishedCapabilities") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	snapshot := sampleSnapshot()
	for _, id := range []string{"workspace-1", "workspace-2"} {
		snapshot.Workspaces = append(snapshot.Workspaces, ViewerWorkspace{ID: id, Name: id})
	}
	changeWorkspace := func(workspaceID string) ControllerAction {
		return ControllerActionChangeWorkspace{SessionID: "session-1", WorkspaceID: workspaceID}
	}
	containerSettings := ControllerActionSetContainerSettings{SessionID: "session-1"}
	restart := ControllerActionRestart{SessionID: "session-1"}
	interruptAll := ControllerActionInterruptAll{SessionID: "session-1"}

	// Without the capabilities every one is refused, interrupt all with the
	// same 409 the terminal's "nothing is running" answer maps to.
	if validateAction(changeWorkspace("workspace-2"), &snapshot) == nil {
		t.Fatal("change workspace was accepted without its capability")
	}
	if validateAction(containerSettings, &snapshot) == nil {
		t.Fatal("container settings were accepted without their capability")
	}
	if validateAction(restart, &snapshot) == nil {
		t.Fatal("restart was accepted without its capability")
	}
	// A suspended session is told to resume, unless it is already changing state.
	suspended := snapshot.Sessions.Rows.GetMut("session-1")
	before := *suspended
	suspended.State, suspended.HasCheckpoint, suspended.Transitioning, suspended.MoveRecovery = "suspended", true, false, nil
	suspended.ResumeSource = true
	suspended.Verdict.Restart = wiretypes.SessionOfferHidden
	refusal := validationRefusal(t, validateAction(restart, &snapshot))
	if refusal.status != http.StatusBadRequest || !strings.Contains(refusal.message, "`mj resume --session session-1`") {
		t.Fatalf("restart of a suspended session = %d %q, want 400 naming Resume", refusal.status, refusal.message)
	}
	suspended.Transitioning = true
	if refusal = validationRefusal(t, validateAction(restart, &snapshot)); strings.Contains(refusal.message, "mj resume") {
		t.Fatalf("restart of a session changing state = %q, want no advice to resume", refusal.message)
	}
	// A failed session can be resumed from the environment it kept. A container
	// upgrade restarts the agent too, so it is refused in the same words.
	suspended.State, suspended.HasCheckpoint, suspended.ResumeSource, suspended.Transitioning = "error", false, true, false
	upgrade := ControllerActionUpgradeContainer{Request: core.ContainerUpgradeRequest{
		Selection:                    core.ContainerUpgradePreview{SessionID: "session-1"},
		AcknowledgeWritableLayerLoss: true,
	}}
	for name, action := range map[string]ControllerAction{"restart": restart, "container upgrade": upgrade} {
		refusal = validationRefusal(t, validateAction(action, &snapshot))
		if refusal.status != http.StatusBadRequest || !strings.Contains(refusal.message, "`mj resume --session session-1`") {
			t.Fatalf("%s of a failed session = %d %q, want 400 naming Resume", name, refusal.status, refusal.message)
		}
	}
	// While startup cleanup runs, Resume takes the session only as a failed
	// first launch, so a recovery copy alone must not bring Resume advice.
	suspended.State, suspended.ResumeSource = string(core.SessionStateStartupCleanup), true
	for failedLaunch, wantResume := range map[bool]bool{false: false, true: true} {
		suspended.FailedLaunchRetry = failedLaunch
		for name, action := range map[string]ControllerAction{"restart": restart, "container upgrade": upgrade} {
			refusal = validationRefusal(t, validateAction(action, &snapshot))
			resume := strings.Contains(refusal.message, "`mj resume --session session-1`")
			if refusal.status != http.StatusBadRequest || resume != wantResume || strings.Contains(refusal.message, "still cleaning up") == wantResume {
				t.Fatalf("%s during startup cleanup, failed launch %v = %d %q, want 400 naming Resume: %v", name, failedLaunch, refusal.status, refusal.message, wantResume)
			}
		}
	}
	suspended.FailedLaunchRetry = false
	// A session that is starting or resuming is told to wait. While a Move or a
	// teardown owns it, waiting for it to start would be wrong.
	suspended.State, suspended.ResumeSource, suspended.Transitioning = "provisioning", false, true
	for transition, wait := range map[core.SessionTransitionKind]bool{
		core.SessionTransitionKindStarting: true, core.SessionTransitionKindResuming: true,
		core.SessionTransitionKindMoving: false, core.SessionTransitionKindStopping: false,
	} {
		suspended.Verdict.Transition = &transition
		for name, action := range map[string]ControllerAction{"restart": restart, "container upgrade": upgrade} {
			refusal = validationRefusal(t, validateAction(action, &snapshot))
			if refusal.status != http.StatusBadRequest || strings.Contains(refusal.message, "Wait for it to start") != wait {
				t.Fatalf("%s while %s = %d %q, want 400, told to wait: %v", name, transition, refusal.status, refusal.message, wait)
			}
		}
	}
	*suspended = before
	refusal = validationRefusal(t, validateAction(interruptAll, &snapshot))
	if refusal.status != http.StatusConflict {
		t.Fatalf("interrupt all status = %d, want 409", refusal.status)
	}

	session := snapshot.Sessions.Rows.GetMut("session-1")
	session.Capabilities.ChangeWorkspace = true
	session.Capabilities.ContainerSettings = true
	session.Capabilities.Restart = true
	session.Capabilities.InterruptAll = true
	for name, action := range map[string]ControllerAction{
		"change workspace":   changeWorkspace("workspace-2"),
		"container settings": containerSettings,
		"restart":            restart,
		"interrupt all":      interruptAll,
	} {
		if err := validateAction(action, &snapshot); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// An unknown session is still unknown.
	refusal = validationRefusal(t, validateAction(ControllerActionRestart{SessionID: "not-managed"}, &snapshot))
	if refusal.status != http.StatusNotFound {
		t.Fatalf("unknown session status = %d, want 404", refusal.status)
	}
}

// A teardown that began under a kept container upgrade leaves only Destroy.
// While the record still says it is closing, the session looks like it is
// changing state; once it failed, it still has a resume source. Neither may
// send the person to wait or to Resume.
func TestRestartOfASessionWhoseTeardownBeganUnderAnUpgradeIsToldToDestroy(t *testing.T) {
	if !inIsolatedStore(t, "TestRestartOfASessionWhoseTeardownBeganUnderAnUpgradeIsToldToDestroy") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	const id = "session-1"
	plan := targets.ContainerUpgradeTestPlan(id)
	plan.ImagePinReserved = true
	session := store.CheckpointTestSession(id)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: plan.Name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginContainerUpgrade(id, plan.OperationID, new(atomic.Bool), plan, nil); err != nil {
		t.Fatal(err)
	}
	if outcome, err := store.TryCommitContainerUpgrade(id, plan.OperationID, nil); err != nil {
		t.Fatal(err)
	} else if _, ok := outcome.(store.ContainerUpgradeCommitCommitted); !ok {
		t.Fatalf("commit = %#v", outcome)
	}
	heldView := func(view string, transitioning bool) ViewerSnapshot {
		snapshot := sampleSnapshot()
		row := snapshot.Sessions.Rows.GetMut(id)
		row.State, row.HasCheckpoint, row.ResumeSource, row.Transitioning, row.MoveRecovery = view, false, true, transitioning, nil
		row.Verdict.Restart = wiretypes.SessionOfferHidden
		row.Capabilities.Restart = false
		return snapshot
	}
	upgrade := func(acknowledged bool) ControllerAction {
		return ControllerActionUpgradeContainer{Request: core.ContainerUpgradeRequest{
			Selection:                    core.ContainerUpgradePreview{SessionID: id, Available: true},
			AcknowledgeWritableLayerLoss: acknowledged,
		}}
	}

	// Before any teardown, a failed session's committed upgrade may be
	// retried although it has no worker to restart; the daemon decides
	// whether the selection matches. The acknowledgment is still required.
	session.State = core.SessionStateError
	if err := store.SaveLifecycleSession(&session); err != nil {
		t.Fatal(err)
	}
	snapshot := heldView("error", false)
	if err := validateAction(upgrade(true), &snapshot); err != nil {
		t.Fatalf("retry of a committed upgrade = %v, want it passed to the daemon", err)
	}
	if refusal := validationRefusal(t, validateAction(upgrade(false), &snapshot)); refusal.status != http.StatusBadRequest {
		t.Fatalf("unacknowledged retry of a committed upgrade = %d %q, want 400", refusal.status, refusal.message)
	}

	if _, err := store.BeginSessionDestroy(id); err != nil {
		t.Fatal(err)
	}
	refusesWithDestroy := func(view string, transitioning bool) {
		t.Helper()
		snapshot := heldView(view, transitioning)
		actions := map[string]ControllerAction{
			"restart": ControllerActionRestart{SessionID: id},
			"upgrade": upgrade(true),
		}
		for name, action := range actions {
			refusal := validationRefusal(t, validateAction(action, &snapshot))
			if refusal.status != http.StatusBadRequest || strings.Contains(refusal.message, "mj resume") ||
				!strings.Contains(refusal.message, "`mj destroy --session session-1`") {
				t.Errorf("%s of a held %s session = %d %q, want 400 naming Destroy", name, view, refusal.status, refusal.message)
			}
		}
	}
	refusesWithDestroy("destroying", true)
	session.State = core.SessionStateError
	if err := store.SaveLifecycleSession(&session); err != nil {
		t.Fatal(err)
	}
	refusesWithDestroy("error", false)
}

func TestShellActionValidationReservesBangPromptsAndChecksCancellationIds(t *testing.T) {
	snapshot := sampleSnapshot()
	if validateAction(ControllerActionPrompt{SessionID: "session-1", Text: "!cargo test"}, &snapshot) == nil {
		t.Fatal("a ! prompt was accepted")
	}
	if err := validateAction(ControllerActionRunShell{SessionID: "session-1", Command: "cargo test"}, &snapshot); err != nil {
		t.Fatal(err)
	}
	cancel := ControllerActionCancelShell{SessionID: "session-1", ShellCommandID: "shell-1"}
	if validateAction(cancel, &snapshot) == nil {
		t.Fatal("cancelling an unknown shell was accepted")
	}

	started := int64(10)
	session := snapshot.Sessions.Rows.GetMut("session-1")
	session.ActiveUserShells = append(session.ActiveUserShells, ViewerUserShell{ID: "shell-1", Command: "cargo test", StartedAtMs: &started})
	if err := validateAction(cancel, &snapshot); err != nil {
		t.Fatal(err)
	}
}

func TestNewActionRequiresProjectDirectoryExactlyForBareTargets(t *testing.T) {
	snapshot := sampleSnapshot()
	directory := func(path string) *string { return &path }

	if err := validateAction(newAction("podman", "hel", nil, nil), &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, refused := range []ControllerActionNew{
		newAction("podman", "hel", directory("/work"), nil),
		newAction("raw", "hel", nil, nil),
		newAction("raw", "hel", directory("relative"), nil),
		newAction("raw", "hel", directory("/work/../secret"), nil),
	} {
		refusal := validationRefusal(t, validateAction(refused, &snapshot))
		if refusal.status != http.StatusBadRequest {
			t.Fatalf("target %s directory %v: status = %d, want 400", refused.TargetID, refused.ProjectDirectory, refusal.status)
		}
	}
	if err := validateAction(newAction("raw", "hel", directory("/work/project"), nil), &snapshot); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #1615: missing or invalid bundle_id on a container target names bundle_id instead of a bare invalid id
func TestContainerTargetMissingOrInvalidBundleIdNamesField(t *testing.T) {
	snapshot := sampleSnapshot()
	directory := "/work/repo"

	withDirectory := validationRefusal(t, validateAction(newAction("podman", "", &directory, nil), &snapshot))
	if withDirectory.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", withDirectory.status)
	}
	if withDirectory.message != "container targets require `bundle_id`, not `project_directory`" {
		t.Fatalf("message = %q", withDirectory.message)
	}

	withoutDirectory := validationRefusal(t, validateAction(newAction("podman", "", nil, nil), &snapshot))
	if withoutDirectory.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", withoutDirectory.status)
	}
	if withoutDirectory.message != "`bundle_id` is required for container targets" {
		t.Fatalf("message = %q", withoutDirectory.message)
	}

	badID := validationRefusal(t, validateAction(newAction("podman", "bad id", nil, nil), &snapshot))
	if badID.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", badID.status)
	}
	if badID.message != "invalid `bundle_id`; use 1-64 ASCII letters, digits, '.', '-' or '_'" {
		t.Fatalf("message = %q", badID.message)
	}
}

func TestMinimumContainerSizeRefusalsReachBothAPIs(t *testing.T) {
	snapshot := sampleSnapshot()
	for _, tc := range []struct {
		size core.SessionResourceAllocationContainer
		want string
	}{
		{core.SessionResourceAllocationContainer{Cpus: 1, MemoryBytes: 4 << 30}, "au moins 2 CPU"},
		{core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 3 << 30}, "au moins 4 Gio de RAM"},
	} {
		for path, err := range map[string]error{
			"controller": tc.size.ValidateMinimumUsefulContainer(),
			"new action": validateAction(newAction("podman", "hel", nil, tc.size), &snapshot),
		} {
			if err == nil {
				t.Fatalf("%s accepted %+v", path, tc.size)
			}
			answer := ApiFailureFromError(t.Context(), err).wordedIn(l10n.For("fr"))
			if answer.Status != http.StatusBadRequest || answer.Code == nil || *answer.Code != "container-size-too-small" || !strings.Contains(answer.Message, tc.want) {
				t.Errorf("%s: got %v, want 400 with container-size-too-small and %q", path, answer, tc.want)
			}
		}
	}
}

// Hard-won: #1375: the HTTP pre-check refused cgroup ceilings and CPU overcommit.
func TestNewActionValidatesAllocationKindAndReportedContainerLimits(t *testing.T) {
	snapshot := sampleSnapshot()
	const gib = uint64(1024 * 1024 * 1024)
	podman := func() *ViewerTarget {
		for i := range snapshot.Targets {
			if snapshot.Targets[i].ID == "podman" {
				return &snapshot.Targets[i]
			}
		}
		t.Fatal("the sample has no podman target")
		return nil
	}
	podman().ContainerHostLimits = &core.HostContainerSize{Cpus: 8, MemoryBytes: 32 * gib}
	podman().ContainerCapacity = &core.HostContainerCapacity{
		Total:     core.HostContainerSize{Cpus: 8, MemoryBytes: 32 * gib},
		Reserved:  core.HostContainerSize{Cpus: 0, MemoryBytes: 0},
		Committed: core.HostContainerSize{Cpus: 4, MemoryBytes: 12 * gib},
		Remaining: core.HostContainerSize{Cpus: 4, MemoryBytes: 20 * gib},
		Complete:  true,
	}
	sized := func(target string, allocation core.SessionResourceAllocation) ControllerActionNew {
		action := newAction(target, "hel", nil, allocation)
		title := "Sized work"
		action.Title = &title
		return action
	}

	withinLimits := core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 16 * gib}
	if err := validateAction(sized("podman", withinLimits), &snapshot); err != nil {
		t.Fatal(err)
	}
	// The refusals keep their code and their words, so each caller reads
	// them in its own language (#2879).
	bare := validationRefusal(t, validateAction(sized("raw", withinLimits), &snapshot))
	if code := bare.code; bare.status != http.StatusBadRequest || code == nil || *code != core.BareTargetFixedResourcesCode ||
		bare.words.In(l10n.For("fr")) != "les cibles bare ont les ressources fixes de leur hôte" {
		t.Fatalf("a size on a bare target answered %+v", bare)
	}
	mismatched := validationRefusal(t, validateAction(sized("podman", core.SessionResourceAllocationAwsEc2{InstanceType: "c7i.2xlarge", Vcpus: 8, MemoryBytes: 16 * gib}), &snapshot))
	if mismatched.status != http.StatusBadRequest ||
		!strings.HasPrefix(mismatched.words.In(l10n.For("fr")), "cette allocation de ressources ne correspond pas") {
		t.Fatalf("an EC2 size on a container target answered %+v", mismatched)
	}
	if validateAction(sized("podman", core.SessionResourceAllocationContainer{Cpus: 9, MemoryBytes: 16 * gib}), &snapshot) == nil {
		t.Fatal("a size above the host's CPUs was accepted")
	}
	if err := validateAction(sized("podman", core.SessionResourceAllocationContainer{Cpus: 5, MemoryBytes: 8 * gib}), &snapshot); err != nil {
		t.Fatal(err)
	}
	// Opting into a hard RAM limit changes aggregate memory admission.
	ramOvercommit := core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 24 << 30}
	if err := validateAction(sized("podman", ramOvercommit), &snapshot); err != nil {
		t.Fatal(err)
	}
	reason := core.MemoryHardLimitReasonTargetSetting.Explanation()
	podman().ContainerMemoryHardLimitReason = &reason
	refusal := validationRefusal(t, validateAction(sized("podman", ramOvercommit), &snapshot))
	if refusal.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", refusal.status)
	}
	if !strings.Contains(refusal.message, "20 GiB left") {
		t.Fatalf("message %q does not name the RAM left", refusal.message)
	}
	if !strings.Contains(refusal.message, "this target is configured to enforce RAM limits") {
		t.Fatalf("message %q does not name the reason", refusal.message)
	}
	if strings.Contains(refusal.message, "macOS") {
		t.Fatalf("message %q names macOS", refusal.message)
	}
	cpuOvercommit := core.SessionResourceAllocationContainer{Cpus: 5, MemoryBytes: 8 << 30}
	if err := validateAction(sized("podman", cpuOvercommit), &snapshot); err != nil {
		t.Fatal(err)
	}
}

func TestActionValidationAcceptsCrossHarnessResumeAndRejectsUnknown(t *testing.T) {
	config, state := sampleConfigState()
	config.Profiles["claude-1"] = core.NewHarnessProfile(core.HarnessKindClaude, "/secret/claude")
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	snapshot.Workspaces = append(snapshot.Workspaces, ViewerWorkspace{ID: "workspace-1", Name: "One"})
	if err := validateAction(ControllerActionResume{
		SessionID:   "session-1",
		WorkspaceID: "workspace-1",
		ProfileID:   "claude-1",
		TargetID:    "podman",
		Queue:       core.ResumeQueueDispositionStart,
	}, &snapshot); err != nil {
		t.Fatal(err)
	}

	refusal := validationRefusal(t, validateAction(ControllerActionSuspend{SessionID: "not-managed"}, &snapshot))
	if refusal.status != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", refusal.status)
	}
}

func TestResumeActionRefusesATargetTheSessionCannotUse(t *testing.T) {
	config, state := sampleConfigState()
	// A project that only exists on GitHub cannot become a checkout on this
	// machine, so the bare target stays out of reach for its sessions.
	bundle := config.Bundles["hel"]
	bundle.Repositories[0].Local = nil
	config.Bundles["hel"] = bundle
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	snapshot.Workspaces = append(snapshot.Workspaces, ViewerWorkspace{ID: "workspace-1", Name: "One"})
	session := snapshot.Sessions.Rows.GetShared("session-1")
	if len(session.IncompatibleResumeTargets) != 1 || session.IncompatibleResumeTargets[0] != "raw" {
		t.Fatalf("incompatible targets = %v, want [raw]", session.IncompatibleResumeTargets)
	}

	refusal := validationRefusal(t, validateAction(ControllerActionResume{
		SessionID:   "session-1",
		WorkspaceID: "workspace-1",
		ProfileID:   "codex-1",
		TargetID:    "raw",
		Queue:       core.ResumeQueueDispositionStart,
	}, &snapshot))

	if refusal.status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", refusal.status)
	}
	// The refusal names the target and carries the controller's reason, but
	// the wire projection still publishes ids only.
	record, _ := state.Sessions.Get("session-1")
	_, err := client.ResumeCompatibility(&record, &config, "raw")
	if err == nil {
		t.Fatal("the sample session can resume on the bare target")
	}
	reason := err.Error()
	if !strings.Contains(refusal.message, `"raw"`) {
		t.Fatalf("message %q does not name the target", refusal.message)
	}
	if !strings.Contains(refusal.message, reason) {
		t.Fatalf("message %q does not carry the reason %q", refusal.message, reason)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), reason) {
		t.Fatal("the reason must not leave the process")
	}
}

// Move and Resume refuse a runtime that is turned off, or whose kind takes no
// new sessions, before they look at the checkout (#3265). A chooser that
// offers it leads to that refusal, so the projection lists it as
// incompatible, with the refusal's words for the reader's language.
func TestTurnedOffAndLaunchRefusedTargetsAreIncompatibleResumeTargets(t *testing.T) {
	t.Setenv(core.InstanceEnv, "")
	config, state := sampleConfigState()
	config.Targets["off"] = config.Targets["podman"]
	config.DisabledTargets = map[string]struct{}{"off": {}}
	config.Targets["legacy-ec2"] = core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "fixture", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePublicDNS}
	snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
	session := snapshot.Sessions.Rows.GetShared("session-1")
	if want := []string{"podman", "raw"}; !slices.Equal(session.CompatibleResumeTargets, want) {
		t.Fatalf("compatible targets = %v, want %v", session.CompatibleResumeTargets, want)
	}
	if want := []string{"legacy-ec2", "off"}; !slices.Equal(session.IncompatibleResumeTargets, want) {
		t.Fatalf("incompatible targets = %v, want %v", session.IncompatibleResumeTargets, want)
	}
	for _, tc := range []struct{ target, language, want string }{
		{"off", "en", `runtime "off" is turned off; turn it on in Settings › Runtimes or choose another`},
		{"off", "fr", `l'environnement d'exécution "off" est désactivé ; activez-le dans Paramètres › Environnements d'exécution ou choisissez-en un autre`},
		{"legacy-ec2", "en", core.LegacyEC2TargetRefusal().Message()},
		{"legacy-ec2", "fr", "Les cibles EC2 par session ont été supprimées. Choisissez une cible Podman persistante ou créez-en une avec `mj ec2 create <instance-type> --zone <zone> --cpus <count> --memory-gib <GiB>`."},
	} {
		words, ok := session.ResumeRefusals[tc.target]
		if !ok {
			t.Fatalf("no resume refusal for %s: %v", tc.target, session.ResumeRefusals)
		}
		if got := words.In(l10n.For(l10n.Language(tc.language))); got != tc.want {
			t.Fatalf("%s refusal in %s = %q, want %q", tc.target, tc.language, got, tc.want)
		}
	}
}

// A Move or Resume onto a configured runtime that is turned off, or whose
// kind takes no new sessions, is refused with the session's reason for it, in
// the caller's language (#3284). Such a runtime is left out of the
// snapshot's targets, which once made the refusal a bare "unknown target";
// that answer stays for an id nothing configures.
func TestMoveAndResumeRefuseATargetThatTakesNoWorkWithItsReason(t *testing.T) {
	const (
		offEnglish = `this session cannot resume on target "off": runtime "off" is turned off; turn it on in Settings › Runtimes or choose another`
		offFrench  = `cette session ne peut pas reprendre sur la cible « off » : l'environnement d'exécution "off" est désactivé ; activez-le dans Paramètres › Environnements d'exécution ou choisissez-en un autre`
	)
	legacyEnglish := `this session cannot resume on target "legacy-ec2": ` + core.LegacyEC2TargetRefusal().Message()
	for _, sessionState := range []core.SessionState{
		core.SessionStateStopped, core.SessionStateError, core.SessionStateParked,
		core.SessionStateRunning, core.SessionStateDisconnected,
	} {
		for _, failedLaunchRetry := range []bool{false, true} {
			config, state := sampleConfigState()
			config.Targets["off"] = config.Targets["podman"]
			config.DisabledTargets = map[string]struct{}{"off": {}}
			config.Targets["legacy-ec2"] = core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "fixture", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePublicDNS}
			record, _ := state.Sessions.Get("session-1")
			record.State = sessionState
			state.Sessions.Insert("session-1", record)
			snapshot := ViewerSnapshotFromConfigState(&config, &state, 1)
			snapshot.Workspaces = append(snapshot.Workspaces, ViewerWorkspace{ID: "workspace-1", Name: "One"})
			session := snapshot.Sessions.Rows.GetMut("session-1")
			session.Capabilities.MoveSession = true
			// A retry keeps the session's stored launch request, so it can
			// only name the session's own target.
			session.FailedLaunchRetry = failedLaunchRetry
			for _, tc := range []struct{ target, english, french string }{
				{"off", offEnglish, offFrench},
				{"legacy-ec2", legacyEnglish, ""},
				{"nowhere", "unknown target", "cible inconnue"},
			} {
				name := fmt.Sprintf("%s/retry=%v/%s", sessionState, failedLaunchRetry, tc.target)
				target := tc.target
				resume := ControllerActionResume{
					SessionID: "session-1", WorkspaceID: "workspace-1", ProfileID: "codex-1",
					TargetID: target, Queue: core.ResumeQueueDispositionStart,
				}
				if failedLaunchRetry {
					session.TargetID, session.WorkspaceID, session.ProfileID = target, "workspace-1", "codex-1"
				}
				answers := map[string]error{
					"resume": validateAction(resume, &snapshot),
					"move":   validateMoveSelection(&core.MoveSelection{SessionID: "session-1", TargetTemplateID: &target}, &snapshot),
				}
				for operation, err := range answers {
					if operation == "resume" && (failedLaunchRetry || sessionState == core.SessionStateParked) {
						if err != nil {
							t.Errorf("%s Resume should reach daemon: %v", name, err)
						}
						continue
					}
					refusal := validationRefusal(t, err)
					if refusal.status != http.StatusBadRequest || refusal.message != tc.english {
						t.Errorf("%s %s answered %d %q, want 400 %q", name, operation, refusal.status, refusal.message, tc.english)
					}
					if tc.french != "" {
						if got := refusal.words.In(l10n.For("fr")); got != tc.french {
							t.Errorf("%s %s in French = %q, want %q", name, operation, got, tc.french)
						}
					}
				}
			}
		}
	}
}

func TestMoveConfirmationDefersQueueAndInterruptionToTheController(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.Sessions.Rows.GetMut("session-1").Capabilities.MoveSession = true
	profile, target := "codex-1", "podman"
	preparation := core.MovePreparation{
		StopsSubagents: true,
		Selection: core.MoveSelection{
			SessionID:        "session-1",
			ProfileID:        &profile,
			TargetTemplateID: &target,
		},
		SourceProfileID:        "codex-1",
		SourceTargetTemplateID: "podman",
		Active:                 true,
		QueuedCommands: []core.MaterializedQueuedPrompt{{
			CommandID:  "command-1",
			Kind:       core.QueuedCommandKindPrompt{},
			Content:    []any{map[string]any{"type": "text", "text": "continue"}},
			QueuedAtMs: 1,
		}},
		Fingerprint: "fingerprint",
		OperationID: "move-1",
	}
	move := func(preparation core.MovePreparation, queue *core.ResumeQueueDisposition, acknowledgeInterruption bool) ControllerAction {
		return ControllerActionMove{Request: &core.MoveSessionRequest{
			Preparation:             preparation,
			Queue:                   queue,
			AcknowledgeInterruption: acknowledgeInterruption,
		}}
	}
	if err := validateAction(move(preparation, nil, false), &snapshot); err != nil {
		t.Fatal(err)
	}
	// A recovery notice refuses confirmation and gives the Resume command.
	recovery := preparation
	recovery.Active = false
	recovery.SourceRecovery = &core.MoveRecoveryNotice{CreatedAt: "2026-01-01T00:00:00Z", LiveCheckpoint: true}
	discard := core.ResumeQueueDispositionDiscard
	refusal := validationRefusal(t, validateAction(move(recovery, &discard, false), &snapshot))
	if !strings.Contains(refusal.message, "mj resume --session session-1 --target <target>") {
		t.Fatalf("message %q does not give the Resume command", refusal.message)
	}
	locked := preparation
	start := core.ResumeQueueDispositionStart
	locked.LockedQueue = &start
	if err := validateAction(move(locked, nil, true), &snapshot); err != nil {
		t.Fatal(err)
	}
}

func sampleElicitation(t *testing.T) core.ElicitationRequest {
	t.Helper()
	request, err := core.ElicitationRequestFromACPParams("elicitation-1", json.RawMessage(`{
		"sessionId": "session-1",
		"mode": "form",
		"message": "Which CI architecture should the workflow use?",
		"requestedSchema": {
			"type": "object",
			"required": ["question_0"],
			"properties": {
				"question_0": {
					"type": "string",
					"title": "CI architecture",
					"oneOf": [
						{"const": "reusable", "title": "Reusable workflow"},
						{"const": "matrix", "title": "Matrix job"}
					]
				},
				"question_0_custom": {
					"type": "string",
					"title": "Other",
					"_meta": {"jetbrains": {"air": {"version": 1, "customAnswer": {
						"questionId": "question_0",
						"isCustomAnswer": true
					}}}}
				}
			}
		}
	}`))
	if err != nil {
		t.Fatalf("sample elicitation parses: %v", err)
	}
	return request
}

func accept(pairs ...[2]string) core.ElicitationResponse {
	content := map[string]core.ElicitationValue{}
	for _, pair := range pairs {
		content[pair[0]] = core.ElicitationValueString(pair[1])
	}
	return core.ElicitationResponse{Action: core.ElicitationResponseAccept, Content: content}
}

func pendingElicitationSnapshot(t *testing.T) ViewerSnapshot {
	t.Helper()
	snapshot := sampleSnapshot()
	snapshot.Sessions.Rows.GetMut("session-1").PendingElicitations = []core.ElicitationRequest{sampleElicitation(t)}
	return snapshot
}

func TestElicitationAnswersAreCheckedAgainstTheRequestTheAgentAsked(t *testing.T) {
	snapshot := pendingElicitationSnapshot(t)
	respond := func(response core.ElicitationResponse) ControllerAction {
		return ControllerActionRespondElicitation{SessionID: "session-1", ElicitationID: "elicitation-1", Response: response}
	}

	if err := validateAction(respond(accept([2]string{"question_0", "matrix"})), &snapshot); err != nil {
		t.Fatal(err)
	}
	// Declining and cancelling never carry content, so they are always
	// answerable.
	if err := validateAction(respond(core.ElicitationResponse{Action: core.ElicitationResponseDecline}), &snapshot); err != nil {
		t.Fatal(err)
	}
	// An option the agent never offered, a field it never published, and a
	// missing required answer are all refused.
	if validateAction(respond(accept([2]string{"question_0", "cron"})), &snapshot) == nil {
		t.Fatal("an option the agent never offered was accepted")
	}
	if validateAction(respond(accept([2]string{"smuggled", "yes"})), &snapshot) == nil {
		t.Fatal("a field the agent never published was accepted")
	}
	if validateAction(respond(accept()), &snapshot) == nil {
		t.Fatal("a missing required answer was accepted")
	}
	// A free-text answer answers the select it belongs to, exactly as the chat
	// form submits it; the harness then gets it in the select's field.
	if err := validateAction(respond(accept([2]string{"question_0_custom", "a monorepo pipeline"})), &snapshot); err != nil {
		t.Fatal(err)
	}
}

func TestOversizedElicitationAnswersAreRefused(t *testing.T) {
	snapshot := pendingElicitationSnapshot(t)
	long := strings.Repeat("x", core.MaxElicitationBytes)
	if validateAction(ControllerActionRespondElicitation{
		SessionID:     "session-1",
		ElicitationID: "elicitation-1",
		Response:      accept([2]string{"question_0_custom", long}),
	}, &snapshot) == nil {
		t.Fatal("an oversized answer was accepted")
	}
}

func TestPromptActionValidatesDismissPriorityItemAgainstItsSession(t *testing.T) {
	snapshot := sampleSnapshot()
	for _, item := range []*string{nil, validationStringPointer("reply:session-1:message:with:colons"), validationStringPointer("answer:session-1:7"), validationStringPointer("turn:session-1:episode:with:colons")} {
		action := ControllerActionPrompt{SessionID: "session-1", Text: "continue", DismissPriorityItem: item}
		if err := validateAction(action, &snapshot); err != nil {
			t.Fatalf("valid dismissal subject %v: %v", item, err)
		}
	}
	for _, item := range []string{"", "garbage", "answer:session-1:0", "reply:another-session:message", "turn:session-1:"} {
		action := ControllerActionPrompt{SessionID: "session-1", Text: "continue", DismissPriorityItem: &item}
		refusal := validationRefusal(t, validateAction(action, &snapshot))
		if refusal.status != http.StatusBadRequest || refusal.message != "invalid priority item" {
			t.Fatalf("invalid dismissal subject %q: status %d, message %q", item, refusal.status, refusal.message)
		}
	}
}

func validationStringPointer(value string) *string { return &value }

// A new session or archive restore on a configured runtime that is turned
// off, or whose kind takes no new sessions, is refused with
// Config.EnsureTargetEnabled's reason, in the caller's language, with the
// status and finality the controller gives it: a runtime that is only turned
// off is a 409 that can be retried once it is turned on, a removed kind a
// final 400 (#3293). The snapshot's targets leave such a runtime out, which
// once made the refusal a bare "unknown target"; that answer stays for an id
// nothing configures, whether the request or the saved default named it.
func TestNewSessionAndRestoreRefuseATargetThatTakesNoWorkWithItsReason(t *testing.T) {
	const (
		offEnglish = `runtime "off" is turned off; turn it on in Settings › Runtimes or choose another`
		offFrench  = `l'environnement d'exécution "off" est désactivé ; activez-le dans Paramètres › Environnements d'exécution ou choisissez-en un autre`
	)
	withUnavailableTargets := func(snapshot *ViewerSnapshot) {
		config, state := sampleConfigState()
		config.Targets["off"] = config.Targets["podman"]
		config.DisabledTargets = map[string]struct{}{"off": {}}
		config.Targets["legacy-ec2"] = core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "fixture", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePublicDNS}
		rebuilt := ViewerSnapshotFromConfigState(&config, &state, 1)
		rebuilt.Sessions = snapshot.Sessions
		*snapshot = rebuilt
	}
	type answer struct {
		status  int
		english string
		french  string
		final   bool
	}
	for _, tc := range []struct {
		target string
		want   answer
		// saved is the answer when the saved default names the target.
		saved answer
	}{
		{"off", answer{http.StatusConflict, offEnglish, offFrench, false}, answer{http.StatusConflict, offEnglish, offFrench, false}},
		{"legacy-ec2", answer{http.StatusBadRequest, core.LegacyEC2TargetRefusal().Message(), "Les cibles EC2 par session ont été supprimées.", true}, answer{http.StatusBadRequest, core.LegacyEC2TargetRefusal().Message(), "Les cibles EC2 par session ont été supprimées.", true}},
		{"nowhere", answer{http.StatusBadRequest, "unknown target", "cible inconnue", false}, answer{http.StatusBadRequest, `the saved default names an unknown target "nowhere"; name a ` + "`target_id`", "", false}},
	} {
		snapshot := sampleSnapshot()
		withUnavailableTargets(&snapshot)
		for operation, err := range map[string]error{
			"new action": validateAction(newAction(tc.target, "hel", nil, nil), &snapshot),
			"preflight":  newActionHTTPError(ValidateNewPreflight(&client.NewSessionPreflightRequest{ProfileID: "codex-1", BundleID: "hel", TargetID: tc.target}, &snapshot)),
		} {
			refusal := validationRefusal(t, err)
			if refusal.status != tc.want.status || refusal.message != tc.want.english || refusal.final != tc.want.final {
				t.Errorf("%s %s answered %d %q final=%t, want %d %q final=%t", tc.target, operation, refusal.status, refusal.message, refusal.final, tc.want.status, tc.want.english, tc.want.final)
			}
			if got := refusal.words.In(l10n.For("fr")); !strings.Contains(got, tc.want.french) {
				t.Errorf("%s %s in French = %q, want %q", tc.target, operation, got, tc.want.french)
			}
		}

		preferencesPath := filepath.Join(t.TempDir(), "go.json")
		saveGlobalDefault(t, preferencesPath, "codex-1", tc.target)
		backend := &FakeBackend{}
		app, server := apiAppWithPreferences(t, backend, withUnavailableTargets, preferencesPath)
		for _, call := range []struct {
			operation, path, body string
			want                  answer
		}{
			{"create", "/api/v1/sessions", `{"profile_id":"codex-1","target_id":"` + tc.target + `","bundle_id":"hel"}`, tc.want},
			{"create from the saved default", "/api/v1/sessions", `{"bundle_id":"hel"}`, tc.saved},
			{"restore", "/api/v1/wiki/sessions/archive%2Fsession/restore", `{"profile_id":"codex-1","target_id":"` + tc.target + `"}`, tc.want},
		} {
			for language, want := range map[string]string{"": call.want.english, "fr": call.want.french} {
				if want == "" {
					continue
				}
				headers := map[string]string{"Content-Type": "application/json", "Accept-Language": language}
				for name, value := range apiBearer {
					headers[name] = value
				}
				response := request(app, http.MethodPost, call.path, headers, call.body)
				body, _ := jsonValue(t, response.Body.String()).(map[string]any)
				final, _ := body["final"].(bool)
				if response.Code != call.want.status || !strings.Contains(fmt.Sprint(body["error"]), want) || final != call.want.final {
					t.Errorf("%s %s in %q answered %d %s, want %d %q final=%t", tc.target, call.operation, language, response.Code, response.Body.String(), call.want.status, want, call.want.final)
				}
			}
		}
		if !noAction(server.actions) {
			t.Errorf("%s: a refused create reached the controller", tc.target)
		}
		if got := len(backend.wikiRestoreRequests.All()); got != 0 {
			t.Errorf("%s: %d restores reached the daemon, want none", tc.target, got)
		}
	}
}
