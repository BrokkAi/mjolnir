// Port of the tests of mj-daemon/src/pollers/tests.rs that exercise the
// session target pollers, the lifecycle recovery lists, the worker
// diagnosis tracker, and the credential sync targets (re-exported by the
// pollers module). The tests of the projection convergence and of the remote
// handle belong to dmn-u02's files.

package daemon

import (
	"iter"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func InterruptedSuspendSessionIDs(c *controller.Controller) []string {
	return interruptedSuspendSessionIDs(c.State.Sessions.Values())
}

func interruptedDestroySessionIDs(t *testing.T, sessions iter.Seq[*core.SessionRecord]) []string {
	t.Helper()
	_, ids, err := new(RuntimeState).partitionRestarts(t.Context(), sessions, core.NewSnapshotMap[string, core.CloseKind](), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func UnownedInterruptedLifecycles(c *controller.Controller, owned map[string]struct{}) []struct{ V0, V1 string } {
	return unownedInterruptedLifecycles(c.State.Sessions.Values(), owned)
}

func TestRecoverableErrorSessionStaysOutOfLiveTargetPollers(t *testing.T) {
	isolateTestStore(t)
	running := podmanController(core.SessionStateRunning)
	if got := len(DashboardWorkerTargets(&running)); got != 1 {
		t.Fatalf("a running session is polled: %d targets", got)
	}
	if got := len(controller.CredentialSyncTargets(&running)); got != 1 {
		t.Fatalf("a running session is synced: %d targets", got)
	}

	recoverableError := podmanController(core.SessionStateError)
	for _, session := range recoverableError.State.Sessions.All() {
		if session.Target == nil {
			t.Fatal("the test session keeps its target so the exclusion is about its state")
		}
	}
	for _, session := range recoverableError.State.Sessions.All() {
		if sessionruntime.SessionTargetIsPollable(session) {
			t.Fatal("an errored session is not dialed even while its target exists")
		}
	}
	if targets := DashboardWorkerTargets(&recoverableError); len(targets) != 0 {
		t.Fatalf("an errored session is polled: %v", targets)
	}
	if targets := controller.CredentialSyncTargets(&recoverableError); len(targets) != 0 {
		t.Fatalf("an errored session is synced: %v", targets)
	}
}

// #1161: a parked sub-agent's worker was stopped on purpose. Nothing that
// dials, samples or credentials live workers may reach it, and the startup
// repair of interrupted lifecycles leaves it parked.
//
// Hard-won: 6927da2b: stopped parked children consumed container process slots and were restarted
func TestAParkedSubAgentStaysOutOfLiveTargetPollersAndStartupRepair(t *testing.T) {
	isolateTestStore(t)
	parked := podmanController(core.SessionStateParked)
	for _, session := range parked.State.Sessions.All() {
		if session.Target == nil || !session.State.IsActive() {
			t.Fatal("the parked session keeps its target and its place on the dashboard")
		}
	}
	for _, session := range parked.State.Sessions.All() {
		if sessionruntime.SessionTargetIsPollable(session) {
			t.Fatal("a parked session is pollable")
		}
	}
	if targets := DashboardWorkerTargets(&parked); len(targets) != 0 {
		t.Fatalf("a parked session is polled: %v", targets)
	}
	if targets := controller.CredentialSyncTargets(&parked); len(targets) != 0 {
		t.Fatalf("a parked session is synced: %v", targets)
	}
	if ids := InterruptedSuspendSessionIDs(&parked); len(ids) != 0 {
		t.Fatalf("a parked session is an interrupted close: %v", ids)
	}
	if unowned := UnownedInterruptedLifecycles(&parked, map[string]struct{}{}); len(unowned) != 0 {
		t.Fatalf("a parked session has an interrupted lifecycle: %v", unowned)
	}
}

// I2-9: a destroy that failed leaves the session `Error` with its target and
// the recorded destruction failure; startup finishes it, and nothing else in
// `Error` is destroyed on the person's behalf.
//
// Hard-won: 4119688f: failed destroy left the session Running and caused repeated relay spawns
func TestStartupFinishesOnlyDestroysThatFailed(t *testing.T) {
	failed := podmanController(core.SessionStateError)
	id := "0123456789abcdef0123456789abcdef"
	destruction := core.DestructionFailurePrefix + "; the daemon log records the reason"
	failed.State.Sessions.GetMut(id).SetLastFailure(core.SessionFailureDestruction, destruction)
	if got := len(interruptedDestroySessionIDs(t, failed.State.Sessions.Values())); got != 1 {
		t.Fatalf("a failed destroy is finished at startup: %d", got)
	}
	closing := core.CloseFailurePrefix + "; the daemon log records the reason"
	failed.State.Sessions.GetMut(id).SetLastFailure(core.SessionFailureClose, closing)
	if ids := interruptedDestroySessionIDs(t, failed.State.Sessions.Values()); len(ids) != 0 {
		t.Fatalf("a failed close is not destroyed on the person's behalf: %v", ids)
	}
	running := podmanController(core.SessionStateRunning)
	if ids := interruptedDestroySessionIDs(t, running.State.Sessions.Values()); len(ids) != 0 {
		t.Fatalf("a running session is not destroyed: %v", ids)
	}
}

func TestStartupRecoveryUsesFrozenActiveMembership(t *testing.T) {
	state := core.NewStateState()
	target := core.TargetLocatorLocalPodman{ContainerID: "container"}
	for _, entry := range []struct {
		id    string
		state core.SessionState
		host  bool
	}{
		{"a-provisioning", core.SessionStateProvisioning, false},
		{"b-move-owned", core.SessionStateProvisioning, false},
		{"c-closing", core.SessionStateClosing, true},
		{"d-closing-orphan", core.SessionStateClosing, false},
		{"e-destroying", core.SessionStateDestroying, true},
		{"f-destroying-orphan", core.SessionStateDestroying, false},
		{"g-failed-destroy", core.SessionStateError, true},
		{"h-failed-close", core.SessionStateError, true},
		{"i-cleanup", core.SessionStateStartupCleanup, true},
		{"j-stopped", core.SessionStateStopped, true},
		{"k-tombstone", core.SessionStateDestroyedWithDataLoss, false},
		{"l-parked", core.SessionStateParked, true},
		{"m-lost", core.SessionStateLost, false},
		{"n-running", core.SessionStateRunning, true},
		{"o-disconnected", core.SessionStateDisconnected, true},
		{"p-checkpointing", core.SessionStateCheckpointing, true},
	} {
		record := runtimeTestSession(entry.id, "workspace", entry.state)
		if entry.host {
			record.Target = target
		}
		switch entry.id {
		case "g-failed-destroy":
			record.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
		case "h-failed-close":
			record.SetLastFailure(core.SessionFailureClose, "close failed")
		}
		state.Sessions.Insert(entry.id, record)
	}
	loaded := controller.Controller{Config: core.DefaultConfig(), State: state}
	owner := newRuntimeStateOwner(loaded, func(string, l10n.Message) {})
	owned := map[string]struct{}{"b-move-owned": {}}
	sessions := owner.activeRecords()
	if got, want := interruptedSuspendSessionIDs(sessions), InterruptedSuspendSessionIDs(&loaded); !slices.Equal(got, want) || !slices.Equal(got, []string{"c-closing", "e-destroying"}) {
		t.Fatalf("interrupted closes = %v, full scan = %v", got, want)
	}
	if got, want := interruptedDestroySessionIDs(t, sessions), interruptedDestroySessionIDs(t, loaded.State.Sessions.Values()); !slices.Equal(got, want) || !slices.Equal(got, []string{"g-failed-destroy"}) {
		t.Fatalf("interrupted destroys = %v, full scan = %v", got, want)
	}
	if got, want := unownedInterruptedLifecycles(sessions, owned), UnownedInterruptedLifecycles(&loaded, owned); !reflect.DeepEqual(got, want) || len(got) != 3 || got[0].V0 != "a-provisioning" || got[1].V0 != "d-closing-orphan" || got[2].V0 != "f-destroying-orphan" {
		t.Fatalf("unowned = %v, full scan = %v", got, want)
	}
	// Later runtime transitions cannot change the snapshot used for recovery.
	owner.controllerField.State.Sessions.GetMut("c-closing").State = core.SessionStateStopped
	owner.indexes.active.Remove("c-closing")
	if got := interruptedSuspendSessionIDs(sessions); !slices.Equal(got, []string{"c-closing", "e-destroying"}) {
		t.Fatalf("startup snapshot changed after runtime update: %v", got)
	}
}

// R7-3: a bare target has no container to sample, so the resource poller
// has nothing to ask it. It must skip the session without a warning: the
// dashboard rebuilds these targets on every poll, and each bare session
// used to log one warning each time (455 in 15 minutes with 12 sessions).
// Its worker is still polled.
//
// Hard-won: e53a282f: polling raced worker installation and hit ETXTBSY
func TestAProvisioningSessionIsNotPolledBeforeItsWorkerExists(t *testing.T) {
	isolateTestStore(t)
	provisioning := podmanController(core.SessionStateProvisioning)
	for _, session := range provisioning.State.Sessions.All() {
		if session.Target == nil {
			t.Fatal("the provisioning session has its target")
		}
	}

	if targets := DashboardWorkerTargets(&provisioning); len(targets) != 0 {
		t.Fatalf("a provisioning session is polled: %v", targets)
	}

	// Provisioning connects to its own worker and then marks the session
	// running, which is when there is something to poll.
	running := podmanController(core.SessionStateRunning)
	if got := len(DashboardWorkerTargets(&running)); got != 1 {
		t.Fatalf("a running session is polled: %d targets", got)
	}
}

func TestFailedDestructionStaysOutOfPollersWithoutAnActiveLifecycle(t *testing.T) {
	isolateTestStore(t)
	destroying := podmanController(core.SessionStateDestroying)
	ids := []string{}
	for id := range destroying.State.Sessions.Keys() {
		ids = append(ids, id)
	}
	for _, id := range ids {
		retryable := "verified checkpoint retained; cleanup is safely retryable"
		destroying.State.Sessions.GetMut(id).LastError = &retryable
	}
	// No in-flight lifecycle exclusion survives a failed close or restart.
	excluded := map[string]struct{}{}
	for range 3 {
		if targets := DashboardWorkerTargetsExcluding(&destroying, excluded); len(targets) != 0 {
			t.Fatalf("a failed destruction is polled: %v", targets)
		}
		if targets := controller.CredentialSyncTargets(&destroying); len(targets) != 0 {
			t.Fatalf("a failed destruction is synced: %v", targets)
		}
	}
	closing := podmanController(core.SessionStateClosing)
	if got := len(DashboardWorkerTargets(&closing)); got != 1 {
		t.Fatalf("a closing session is polled: %d targets", got)
	}
}

func TestWorkerDiagnosisIsCoalescedForOneUnreachableEpisode(t *testing.T) {
	var tracker daemonfeed.WorkerDiagnosisTracker
	refused := "connection refused"
	episode, ok := tracker.Observe("session-1", false, &refused)
	if !ok {
		t.Fatal("the first failure starts an episode")
	}

	unreachable := "still unreachable"
	if got, ok := tracker.Observe("session-1", false, &unreachable); ok {
		t.Fatalf("a second poll of the same episode is diagnosed again: %d", got)
	}
	wantCompletion := daemonfeed.WorkerDiagnosisCompletion{DisplayError: &unreachable}
	if got := tracker.Finish("session-1", episode); !reflect.DeepEqual(got, wantCompletion) {
		t.Fatalf("finish = %+v, want %+v", got, wantCompletion)
	}
	third := "third poll"
	if got, ok := tracker.Observe("session-1", false, &third); ok {
		t.Fatalf("a diagnosed episode is diagnosed again: %d", got)
	}
}

func TestStaleWorkerDiagnosisIsNotPublishedAfterReconnect(t *testing.T) {
	var tracker daemonfeed.WorkerDiagnosisTracker
	firstOutage := "first outage"
	first, ok := tracker.Observe("session-1", false, &firstOutage)
	if !ok {
		t.Fatal("the first failure starts an episode")
	}
	if got, ok := tracker.Observe("session-1", true, nil); ok {
		t.Fatalf("a reconnect starts an episode: %d", got)
	}
	newOutage := "new outage"
	if got, ok := tracker.Observe("session-1", false, &newOutage); ok {
		t.Fatalf("a new outage is diagnosed while the first diagnosis is pending: %d", got)
	}

	completion := tracker.Finish("session-1", first)
	if completion.DisplayError != nil {
		t.Fatalf("a stale diagnosis is published: %s", *completion.DisplayError)
	}
	if completion.RestartEpisode == nil {
		t.Fatal("the new outage is diagnosed next")
	}
	second := *completion.RestartEpisode
	if got := tracker.Finish("session-1", second).DisplayError; got == nil || *got != "new outage" {
		t.Fatalf("display error = %v, want the new outage", got)
	}
}

func TestStaleWorkerDiagnosisIsNotPublishedAfterATerminalPollError(t *testing.T) {
	var tracker daemonfeed.WorkerDiagnosisTracker
	failed := "relay failed"
	episode, ok := tracker.Observe("session-1", false, &failed)
	if !ok {
		t.Fatal("the first failure starts an episode")
	}

	if got, ok := tracker.Observe("session-1", false, nil); ok {
		t.Fatalf("a terminal poll error starts an episode: %d", got)
	}
	if got := tracker.Finish("session-1", episode); !reflect.DeepEqual(got, daemonfeed.WorkerDiagnosisCompletion{}) {
		t.Fatalf("finish = %+v, want nothing", got)
	}
}

// Hard-won: #1432: removing a PAT override left its old copy in local workers.
func TestCredentialSyncCoversEveryHarnessOnThisMachineAsInAContainer(t *testing.T) {
	directory := t.TempDir()
	for _, kind := range core.HarnessKindAll {
		ctrl := podmanController(core.SessionStateRunning)
		home := filepath.Join(directory, kind.ID())
		requireNoError(t, os.MkdirAll(home, 0o777))
		profile := core.NewHarnessProfile(kind, home)
		profile.MjolnirGuardian = true
		ctrl.Config.Profiles[kind.ID()] = profile
		ctrl.Config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
		session := ctrl.State.Sessions.FirstValueMut()
		session.HarnessKind = kind
		session.LastProfile = kind.ID()
		sessionID := session.ID

		inContainer := controller.CredentialSyncTargets(&ctrl)
		if len(inContainer) != 1 {
			t.Fatalf("%v: %d targets in a container", kind, len(inContainer))
		}
		if inContainer[0].ProfileHome != home {
			t.Fatalf("%v: profile home %q, want %q", kind, inContainer[0].ProfileHome, home)
		}
		if inContainer[0].Harness != kind {
			t.Fatalf("%v: harness %v", kind, inContainer[0].Harness)
		}
		if !inContainer[0].SyncGithubToken {
			t.Fatalf("%v: a container session does not sync the GitHub token", kind)
		}
		if inContainer[0].SkillsScope != core.SkillsScopeIsolated {
			t.Fatalf("%v: skills scope %v", kind, inContainer[0].SkillsScope)
		}

		if runtime.GOOS == "windows" {
			// The local bare worker root below is a POSIX one; its Windows form
			// is Milestone 5 of .agents/plans/windows-local-sessions.md.
			continue
		}
		workerRoot := filepath.Join(directory, "workers", kind.ID(), sessionID)
		requireNoError(t, os.MkdirAll(filepath.Join(workerRoot, "profile"), 0o777))
		session = ctrl.State.Sessions.GetMut(sessionID)
		session.TargetTemplateID = "local-bare"
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}

		onThisMachine := controller.CredentialSyncTargets(&ctrl)
		if len(onThisMachine) != 1 {
			t.Fatalf("%v: %d targets on this machine", kind, len(onThisMachine))
		}
		if onThisMachine[0].ProfileHome != home {
			t.Fatalf("%v: profile home %q, want %q", kind, onThisMachine[0].ProfileHome, home)
		}
		if onThisMachine[0].Harness != kind {
			t.Fatalf("%v: harness %v", kind, onThisMachine[0].Harness)
		}
		if onThisMachine[0].SkipsLoginFileSync != inContainer[0].SkipsLoginFileSync {
			t.Fatalf("%v: login file sync differs between the container and this machine", kind)
		}
		if !onThisMachine[0].SyncGithubToken {
			t.Fatalf("%v: a local session does not sync the GitHub token", kind)
		}
		token := filepath.Join(directory, "agent-pat")
		ctrl.Config.Github.SessionTokenPath = &token
		withPat := controller.CredentialSyncTargets(&ctrl)
		if !withPat[0].SyncGithubToken {
			t.Fatalf("%v: a PAT override stops the GitHub token sync", kind)
		}
		if reflect.DeepEqual(withPat, onThisMachine) {
			t.Fatalf("%v: config reload must publish the new source", kind)
		}
		if onThisMachine[0].SkillsScope != core.SkillsScopeLocalhost {
			t.Fatalf("%v: skills scope %v", kind, onThisMachine[0].SkillsScope)
		}

		// A nested home (Muse, OpenCode) always ran from a per-session root
		// under the data directory, so it has no linked form.
		if runtime.GOOS != "windows" && !kind.NestedHome() {
			requireNoError(t, os.Remove(filepath.Join(workerRoot, "profile")))
			requireNoError(t, os.Symlink(home, filepath.Join(workerRoot, "profile")))
			if targets := controller.CredentialSyncTargets(&ctrl); len(targets) != 0 {
				t.Fatalf("%v: a staged home linked to the profile home is synced: %v", kind, targets)
			}
		}
	}
}

// A local Codex session whose login file links to the profile's own has no
// copy to reconcile, so the sync leaves its login file alone. A push would be
// refused at the link, and a pull could replace a login another Codex process
// just refreshed. A session staged with a copy is still reconciled, and a
// harness that cannot share its login keeps its sync whatever its file is.
func TestCredentialSyncSkipsALocalLoginFileLinkedToTheProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows session never links its login: LinkSharedLogin refuses there")
	}
	directory := t.TempDir()
	for _, kind := range []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindClaude} {
		ctrl := podmanController(core.SessionStateRunning)
		home := filepath.Join(directory, kind.ID())
		requireNoError(t, os.MkdirAll(home, 0o777))
		login := core.HarnessAuthenticationMarker(kind, home)
		requireNoError(t, os.WriteFile(login, []byte("{}"), 0o666))
		profile := core.NewHarnessProfile(kind, home)
		profile.MjolnirGuardian = true
		ctrl.Config.Profiles[kind.ID()] = profile
		ctrl.Config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
		session := ctrl.State.Sessions.FirstValueMut()
		workerRoot := filepath.Join(directory, "workers", kind.ID(), session.ID)
		staged := filepath.Join(workerRoot, "profile")
		requireNoError(t, os.MkdirAll(staged, 0o777))
		session.HarnessKind = kind
		session.LastProfile = kind.ID()
		session.TargetTemplateID = "local-bare"
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}

		stagedLogin := core.HarnessAuthenticationMarker(kind, staged)
		requireNoError(t, os.WriteFile(stagedLogin, []byte("{}"), 0o666))
		copied := controller.CredentialSyncTargets(&ctrl)
		if len(copied) != 1 {
			t.Fatalf("%v: %d targets for a copied login", kind, len(copied))
		}
		if copied[0].SkipsLoginFileSync {
			t.Fatalf("%v: a copied login file is not reconciled", kind)
		}

		requireNoError(t, os.Remove(stagedLogin))
		requireNoError(t, os.Symlink(login, stagedLogin))
		linked := controller.CredentialSyncTargets(&ctrl)
		if len(linked) != 1 {
			t.Fatalf("%v: %d targets for a linked login", kind, len(linked))
		}
		if linked[0].SkipsLoginFileSync != kind.SharesLocalLogin() {
			t.Fatalf("%v: skips login file sync = %v, want %v", kind, linked[0].SkipsLoginFileSync, kind.SharesLocalLogin())
		}
	}
}

// #1160: after `mj login` for codex4, the refreshed login has to reach every
// live session of the profile, including a sub-agent child that runs inside
// another session's container on a remote machine. Every such session is on
// the credential sync's list, and the child's entry reaches the child's own
// worker inside its parent's container, where its staged home is.
func TestEveryLiveSessionOfAProfileIsSyncedIncludingAChildInARemoteContainer(t *testing.T) {
	home := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"auth_mode":"chatgpt"}`), 0o666))
	ctrl := podmanController(core.SessionStateRunning)
	ctrl.Config.Profiles["codex4"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	ctrl.Config.Targets["morannon-podman"] = core.TargetTemplateSshPodman{
		SSH: core.SshConnection{Host: "morannon"},
		ContainerTemplate: core.ContainerTemplate{
			Image: "ghcr.io/brokkai/mjolnir/session-base:latest",
		},
	}
	parentID := "0123456789abcdef0123456789abcdef"
	childID := "1123456789abcdef0123456789abcdef"
	siblingID := "2123456789abcdef0123456789abcdef"
	parentContainer := strings.Repeat("c", 64)
	onMorannon := func(borrowedFrom *string, containerID string) core.TargetLocator {
		return core.TargetLocatorSshPodman{
			BorrowedFrom:     borrowedFrom,
			Host:             "morannon",
			ContainerID:      containerID,
			WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		}
	}
	// A Claude parent on morannon, its Codex child in the same container,
	// and another codex4 session in a container of its own.
	parent, found := ctrl.State.Sessions.Remove(parentID)
	if !found {
		t.Fatal("the fixture session is missing")
	}
	parent.HarnessKind = core.HarnessKindClaude
	parent.TargetTemplateID = "morannon-podman"
	parent.Target = onMorannon(nil, parentContainer)
	child := parent
	child.ID = childID
	child.HarnessKind = core.HarnessKindCodex
	child.LastProfile = "codex4"
	child.Target = onMorannon(&parentID, parentContainer)
	sibling := child
	sibling.ID = siblingID
	sibling.Target = onMorannon(nil, strings.Repeat("d", 64))
	for _, session := range []core.SessionRecord{parent, child, sibling} {
		ctrl.State.Sessions.Insert(session.ID, session)
	}

	var targets []core.CredentialSyncTarget
	for _, target := range controller.CredentialSyncTargets(&ctrl) {
		if target.ProfileID == "codex4" {
			targets = append(targets, target)
		}
	}
	sessionIDs := []string{}
	for _, target := range targets {
		sessionIDs = append(sessionIDs, target.SessionID)
	}
	if want := []string{childID, siblingID}; !slices.Equal(sessionIDs, want) {
		t.Fatalf("synced sessions %v, want %v", sessionIDs, want)
	}
	for _, target := range targets {
		if target.ProfileHome != home {
			t.Fatalf("profile home %q, want %q", target.ProfileHome, home)
		}
		if target.SkipsLoginFileSync {
			t.Fatal("a codex4 session skips its login file sync")
		}
	}
	childCommand := strings.Join(append([]string{targets[0].Spec.Program}, targets[0].Spec.Args...), " ")
	if !strings.Contains(childCommand, "morannon") {
		t.Fatalf("%s", childCommand)
	}
	if !strings.Contains(childCommand, parentContainer) {
		t.Fatalf("%s", childCommand)
	}
	if !strings.Contains(childCommand, "workers/"+childID) {
		t.Fatalf("%s", childCommand)
	}
}

func TestGithubTokensSyncToEverySessionTarget(t *testing.T) {
	address := "example.invalid"
	remotes := []core.TargetLocator{
		core.TargetLocatorLocalPodman{ContainerID: "podman", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}},
		core.TargetLocatorAppleContainer{ContainerID: "apple"},
		core.TargetLocatorAwsEc2{InstanceID: "i-123", Address: &address},
		core.TargetLocatorSshBare{Host: "ssh.example", Workspace: "/workspace"},
		core.TargetLocatorSshPodman{Host: "ssh.example", ContainerID: "remote-podman", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}},
		core.TargetLocatorSshDocker{Host: "ssh.example", ContainerID: "remote-docker"},
	}
	for _, target := range remotes {
		if !sessionruntime.TargetSyncsGithubToken(target) {
			t.Fatalf("%#v does not sync the GitHub token", target)
		}
	}
	if !sessionruntime.TargetSyncsGithubToken(core.TargetLocatorLocalBare{WorkerRoot: "/tmp/worker"}) {
		t.Fatal("a local bare target does not sync the GitHub token")
	}
	if sessionruntime.TargetSyncsGithubToken(nil) {
		t.Fatal("no target syncs the GitHub token")
	}
}

func TestQuotaRefreshRequestsExcludeDisabledProfiles(t *testing.T) {
	ctrl := podmanController(core.SessionStateStopped)
	disabled := ctrl.Config.Profiles["codex"]
	disabled.Enabled = false
	ctrl.Config.Profiles["reserve"] = disabled

	requests := QuotaRefreshProfiles(&ctrl)

	ids := []string{}
	for _, request := range requests {
		ids = append(ids, request.ProfileID)
	}
	if want := []string{"codex"}; !slices.Equal(ids, want) {
		t.Fatalf("quota refresh requests %v, want %v", ids, want)
	}
}

// Hard-won: c8d27f3c: a stale coordinator tried a parked worker after the daemon replaced it
func TestCredentialSyncRejectsTargetsCapturedBeforeParkingOrReplacement(t *testing.T) {
	running := podmanController(core.SessionStateRunning)
	targets := controller.CredentialSyncTargets(&running)
	target := targets[len(targets)-1]
	// The daemon admits a sync only for a target in the list it publishes
	// (`target_admission`'s `published`), which is built from these records.
	published := func(source controller.Controller) bool {
		return slices.ContainsFunc(controller.CredentialSyncTargets(&source), func(candidate core.CredentialSyncTarget) bool {
			return reflect.DeepEqual(candidate, target)
		})
	}
	if !published(running) {
		t.Fatal("a running session's target is current")
	}
	if published(podmanController(core.SessionStateParked)) {
		t.Fatal("a parked session's target is current")
	}
	replaced := podmanController(core.SessionStateRunning)
	replaced.State.Sessions.GetMut(target.SessionID).Target = core.TargetLocatorLocalPodman{
		ContainerID:      strings.Repeat("b", 64),
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	if published(replaced) {
		t.Fatal("a replaced container's target is current")
	}
}
