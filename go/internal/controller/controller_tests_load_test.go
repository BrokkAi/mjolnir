// Port of the rest of the tests of mj-controller/src/controller/tests.rs that
// exercise controller.rs: loading and reloading with legacy and surviving
// targets, the refusal of an unloadable configuration, the native
// sub-agent default, the profile rename lock and the profile homes.

package controller

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// saveFixtureState persists the fixture records and reads their bindings
// from the environment ledger.
func saveFixtureState(t *testing.T, controller *Controller) {
	t.Helper()
	requireNoError(t, store.SaveState(&controller.State))
	state, err := store.LoadState()
	requireNoError(t, err)
	controller.State.EnvironmentOwners = state.EnvironmentOwners
}

func durableRemoteTemplate(t *testing.T, host string) core.TargetTemplate {
	t.Helper()
	template, err := core.UnmarshalTargetTemplateJSON([]byte(fmt.Sprintf(
		`{"kind": "ssh-podman", "host": %q, "user": "builder", "identity_file": "/keys/original key", "extra_args": ["-p", "2222"], "image": "test", "environment": {"TARGET_SETTING": "original"}}`,
		host)))
	requireNoError(t, err)
	return template
}

// Launch finding R3-7 (a leftover of J-21): after a machine's `extra_args`
// changed and `mj daemon restart`, running SSH-bare sessions reconnected
// their relays with the ssh options recorded when they were provisioned,
// until each was resumed. The relay the daemon starts on recovery follows the
// machine's current options; only where the worker lives stays as recorded.
// Hard-won: 1110352dea43: daemon recovery restarted SSH relays with stale provisioning-time options.
func TestARecoveredSSHRelayUsesTheMachinesCurrentSSHOptions(t *testing.T) {
	sshBare := func(host string, extraArgs ...string) core.TargetTemplate {
		quoted := make([]string, 0, len(extraArgs))
		for _, argument := range extraArgs {
			quoted = append(quoted, fmt.Sprintf("%q", argument))
		}
		template, err := core.UnmarshalTargetTemplateJSON([]byte(fmt.Sprintf(
			`{"kind": "ssh-bare", "host": %q, "user": "ubuntu", "extra_args": [%s], "permissions": "guardian"}`,
			host, strings.Join(quoted, ","))))
		requireNoError(t, err)
		return template
	}
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.TargetTemplateID = "ec2"
	runtime := core.TargetRuntimeSettingsFromTemplate(sshBare("ec2.test", "-o", "ServerAliveCountMax=3"))
	session.TargetRuntime = &runtime
	session.Target = core.TargetLocatorSshBare{
		Host:      "ec2.test",
		Workspace: ".local/share/hel/workspaces/0123456789abcdef0123456789abcdef",
		WorkerID:  nil,
	}
	controller := registrationController(registrationConfig())
	controller.State.Sessions.Insert(session.ID, session)
	relayWith := func(template core.TargetTemplate) core.CommandSpec {
		t.Helper()
		controller.Config.Targets["ec2"] = template
		command, err := controller.ReconnectCommand(session.ID)
		requireNoError(t, err)
		return command
	}

	relay := relayWith(sshBare("ec2.test", "-o", "ServerAliveInterval=15"))
	if !slices.Contains(relay.Args, "ServerAliveInterval=15") {
		t.Fatalf("%+v", relay)
	}
	if slices.Contains(relay.Args, "ServerAliveCountMax=3") {
		t.Fatalf("%+v", relay)
	}
	// It still runs as one counted session on the machine's shared
	// connection, so the daemon places it on a ControlPath shard.
	shared := relay.SSHSession
	if shared == nil {
		t.Fatal("a shared-connection session")
	}
	if !slices.Contains(shared.Target.SSHArgs, "ServerAliveInterval=15") {
		t.Fatalf("%+v", shared)
	}

	// A machine that now names another host is not where this worker lives;
	// the relay keeps the recorded access.
	relay = relayWith(sshBare("elsewhere.test", "-o", "ServerAliveInterval=15"))
	if !slices.Contains(relay.Args, "ServerAliveCountMax=3") {
		t.Fatalf("%+v", relay)
	}
	if !slices.ContainsFunc(relay.Args, func(argument string) bool { return strings.Contains(argument, "ec2.test") }) {
		t.Fatalf("%+v", relay)
	}
}

// durableTargetExecutor records every command and answers 0, or 255 while
// fail is set.
type durableTargetExecutor struct {
	ctlTestExecutor
	mu       sync.Mutex
	commands []core.CommandSpec
	failing  bool
}

func newDurableTargetExecutor() *durableTargetExecutor {
	executor := &durableTargetExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		defer executor.mu.Unlock()
		executor.commands = append(executor.commands, *command)
		status := 0
		if executor.failing {
			status = 255
		}
		return core.CommandOutput{Status: status, Stdout: []byte{}, Stderr: []byte("test connection unavailable")}, nil
	}
	return executor
}

// Restart prepares again whenever the launch settings differ from those it
// prepared for, so settings nobody changed must compare equal after a reload.
func TestUnchangedLaunchSettingsCompareEqualAcrossLoads(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_UNCHANGED_LAUNCH_SETTINGS_CHILD") {
		return
	}
	installIsolatedWriter(t)
	config := launchRegistrationConfig(t)
	config.Targets["podman"] = durableRemoteTemplate(t, "original.test")
	controller := registrationController(config)
	options := launchOptions(nil)
	options.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	parentID := register(t, controller, "parent", options)
	parent := controller.State.Sessions.GetMut(parentID)
	parent.State = core.SessionStateRunning
	container, err := core.ResourceName(parentID)
	requireNoError(t, err)
	parent.Target = core.TargetLocatorSshPodman{
		Host:             "original.test",
		ContainerID:      container,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	parent.BuildCache = &core.SessionBuildCache{Host: "original.test", Directory: "/srv/mbx-cache"}
	requireNoError(t, store.SaveSession(parent))
	requireNoError(t, controller.Config.Save())
	request := workerRequest(parentID, "child", "unchanged-settings", "test child")
	registered, err := controller.RegisterSubagent(request)
	requireNoError(t, err)

	for _, id := range []string{parentID, registered.ChildSessionID} {
		var launches [2]core.WorkerLaunchConfig
		for i := range launches {
			loaded, err := ControllerLoad()
			requireNoError(t, err)
			if id == parentID && loaded.State.Sessions.Index(id).BuildCache == nil {
				t.Fatal("the build cache was not saved")
			}
			layout, err := loaded.SessionExportLayout(id, newDurableTargetExecutor())
			requireNoError(t, err)
			launches[i], err = loaded.currentWorkerLaunchConfig(id, &layout.Backend)
			requireNoError(t, err)
		}
		equal, err := workerLaunchConfigsEqual(&launches[0], &launches[1])
		requireNoError(t, err)
		if !equal {
			t.Fatalf("%s: unchanged settings differ:\n%+v\n%+v", id, launches[0], launches[1])
		}
	}
}

func TestSavedTargetSurvivesConfigRemovalRestartAndFailedCleanup(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_DURABLE_TARGET_CHILD") {
		return
	}
	installIsolatedWriter(t)
	controller := registrationController(launchRegistrationConfig(t))
	controller.Config.Targets["podman"] = durableRemoteTemplate(t, "original.test")
	options := launchOptions(nil)
	// Set at creation, since a lifecycle transition does not own this
	// column (see `update_lifecycle_fields`); this test reloads the
	// controller before registering a child, and the child registration
	// below needs the parent's own choice.
	options.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	id := register(t, controller, "durable target", options)
	state, err := store.LoadState()
	requireNoError(t, err)
	runtime := state.Sessions.Index(id).TargetRuntime
	if runtime == nil {
		t.Fatal("the target runtime was not recorded")
	}
	if got := runtime.Environment["TARGET_SETTING"]; got != "original" {
		t.Fatalf("TARGET_SETTING = %q", got)
	}
	if controller.State.Sessions.Index(id).Target != nil {
		t.Fatal("access is durable before creating a resource")
	}
	record := controller.State.Sessions.GetMut(id)
	record.State = core.SessionStateRunning
	resource, err := core.ResourceName(id)
	requireNoError(t, err)
	record.Target = core.TargetLocatorSshPodman{
		Host:             "original.test",
		ContainerID:      resource,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		BorrowedFrom:     nil,
	}
	requireNoError(t, controller.persistSessionState(id))
	controller.Config.Targets = map[string]core.TargetTemplate{}
	requireNoError(t, controller.Config.Save())
	loaded, err := ControllerLoad()
	requireNoError(t, err)
	controller = &loaded
	executor := newDurableTargetExecutor()
	layout, err := controller.SessionExportLayout(id, executor)
	requireNoError(t, err)
	originalBackend := layout.Backend
	launch, err := controller.currentWorkerLaunchConfig(id, &originalBackend)
	requireNoError(t, err)
	if got := launch.Environment["TARGET_SETTING"]; got != "original" {
		t.Fatalf("TARGET_SETTING = %q", got)
	}
	controller.Config.Targets["podman"] = durableRemoteTemplate(t, "replacement.test")
	requireNoError(t, controller.Config.Save())
	requireNoError(t, controller.Reload())
	layout, err = controller.SessionExportLayout(id, executor)
	requireNoError(t, err)
	backend := layout.Backend
	if !reflect.DeepEqual(backend, originalBackend) {
		t.Fatalf("%+v != %+v", backend, originalBackend)
	}
	// The branch-export worker command uses the same resolved destination as checkpoint/bundle export.
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, &backend, id,
		[]string{"hel", "worker", "push-branch"}, "branch export")
	requireNoError(t, err)
	_, err = executor.Execute(&command)
	requireNoError(t, err)
	child, err := controller.RegisterSubagent(sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                core.SubagentKindWorker,
		Orchestrator:        false,
		ReviewerLaunch:      nil,
		ParentSessionID:     id,
		TaskName:            "child",
		ProfileID:           "codex",
		Model:               nil,
		Effort:              nil,
		FastMode:            false,
		WorkingDirectory:    "/workspace/project",
		InitialPrompt:       "test child",
		RequestKey:          "durable-child",
		ReportRoot:          nil,
		Category:            "straightforward",
	})
	requireNoError(t, err)
	childRuntime := controller.State.Sessions.Index(child.ChildSessionID).TargetRuntime
	if childRuntime == nil || !reflect.DeepEqual(*childRuntime, *runtime) {
		t.Fatalf("the child records the parent's runtime: %+v != %+v", childRuntime, runtime)
	}
	ctx := context.Background()
	requireNoError(t, store.WorkerTestScope(ctx, child.ChildSessionID, func(ctx context.Context) error {
		_, err := controller.ForceDestroySession(ctx, child.ChildSessionID, executor, BranchDispositionKeep)
		return err
	}))
	if !controller.State.Sessions.ContainsKey(id) {
		t.Fatal("the parent session is gone")
	}
	executor.mu.Lock()
	for _, command := range executor.commands {
		if strings.Contains(command.Args[len(command.Args)-1], "'podman' 'rm'") {
			t.Fatalf("borrowed cleanup must retain the parent container: %+v", command)
		}
	}
	executor.mu.Unlock()
	executor.mu.Lock()
	executor.failing = true
	executor.mu.Unlock()
	stopErr := store.WorkerTestScope(ctx, id, func(ctx context.Context) error {
		_, err := controller.StopSubagent(ctx, id, executor)
		return err
	})
	if stopErr == nil {
		t.Fatal("stopping with a failing target succeeded")
	}
	saved, err := store.LoadState()
	requireNoError(t, err)
	savedRuntime := saved.Sessions.Index(id).TargetRuntime
	if savedRuntime == nil || !reflect.DeepEqual(*savedRuntime, *runtime) {
		t.Fatalf("the saved runtime changed: %+v", savedRuntime)
	}
	if saved.Sessions.Index(id).Target == nil {
		t.Fatal("the saved target was dropped")
	}
	executor.mu.Lock()
	executor.failing = false
	executor.mu.Unlock()
	requireNoError(t, store.WorkerTestScope(ctx, id, func(ctx context.Context) error {
		_, err := controller.ForceDestroySession(ctx, id, executor, BranchDispositionKeep)
		return err
	}))
	after, err := store.LoadState()
	requireNoError(t, err)
	if after.Sessions.ContainsKey(id) {
		t.Fatal("the destroyed session is still stored")
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	removed := false
	for _, command := range executor.commands {
		if strings.Contains(command.Args[len(command.Args)-1], "rm") {
			removed = true
		}
	}
	if !removed {
		t.Fatal("no command removed the container")
	}
	for _, command := range executor.commands {
		if command.Program != "ssh" {
			t.Fatalf("%+v", command)
		}
		if !slices.Contains(command.Args, "builder@original.test") {
			t.Fatalf("%+v", command)
		}
		if !slices.Contains(command.Args, "/keys/original key") {
			t.Fatalf("%+v", command)
		}
		adjacent := false
		for i := 0; i+1 < len(command.Args); i++ {
			adjacent = adjacent || (command.Args[i] == "-p" && command.Args[i+1] == "2222")
		}
		if !adjacent {
			t.Fatalf("%+v", command)
		}
	}
}

func TestLegacyAccessBackfillsBeforeReloadAndRefusesAnUnrecoverableHost(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_TARGET_BACKFILL_CHILD") {
		return
	}
	installIsolatedWriter(t)
	controller := registrationController(registrationConfig())
	controller.Config.Targets["podman"] = durableRemoteTemplate(t, "original.test")
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.Target = core.TargetLocatorSshPodman{
		Host:             "original.test",
		ContainerID:      "original-container",
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		BorrowedFrom:     nil,
	}
	controller.State.Sessions.Insert(session.ID, session)
	saveFixtureState(t, controller)
	edited := cloneConfigForTest(controller.Config)
	edited.Targets = map[string]core.TargetTemplate{}
	requireNoError(t, edited.Save())
	requireNoError(t, controller.Reload())
	state, err := store.LoadState()
	requireNoError(t, err)
	saved := state.Sessions.Index(session.ID).TargetRuntime
	if saved == nil {
		t.Fatal("the target runtime was not backfilled")
	}
	original := core.TargetRuntimeSettingsFromTemplate(durableRemoteTemplate(t, "original.test"))
	if !reflect.DeepEqual(*saved, original) {
		t.Fatalf("saved = %+v, want %+v", *saved, original)
	}
	replacement := core.TargetRuntimeSettingsFromTemplate(durableRemoteTemplate(t, "different.test"))
	winner, err := store.BackfillTargetRuntime(session.ID, "podman", &replacement)
	requireNoError(t, err)
	if winner == nil || !reflect.DeepEqual(*winner, *saved) {
		t.Fatalf("backfill must return the winning snapshot without overwriting it: %+v", winner)
	}
	loaded, err := ControllerLoad()
	requireNoError(t, err)
	controller = &loaded
	_, err = controller.SessionExportLayout(session.ID, unusedExecutor())
	requireNoError(t, err)
	// Simulate a pre-upgrade remote record whose template was already removed.
	session.ID = "abcdef0123456789abcdef0123456789"
	requireNoError(t, store.SaveSession(&session))
	owner, err := store.SessionEnvironmentOwner(session.ID)
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("saving a session binds it to an environment")
	}
	controller.State.EnvironmentOwners.Insert(session.ID, *owner)
	controller.State.Sessions.Insert(session.ID, session)
	_, err = controller.SessionExportLayout(session.ID, unusedExecutor())
	if err == nil {
		t.Fatal("the layout of an unrecoverable host resolved")
	}
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("not a refusal: %v", err)
	}
	if refusal.Kind() != core.RefusalKindPrecondition {
		t.Fatalf("kind = %v", refusal.Kind())
	}
	if !strings.Contains(refusal.Message(), session.ID) || !strings.Contains(refusal.Message(), "podman") {
		t.Fatalf("%s", refusal.Message())
	}
	stopErr := store.WorkerTestScope(context.Background(), session.ID, func(ctx context.Context) error {
		_, err := controller.StopSubagent(ctx, session.ID, unusedExecutor())
		return err
	})
	if stopErr == nil {
		t.Fatal("stopping an unrecoverable host succeeded")
	}
	stored, err := store.LoadState()
	requireNoError(t, err)
	if !stored.Sessions.ContainsKey(session.ID) {
		t.Fatal("the record was removed")
	}
	controller.Config.Targets["podman"] = durableRemoteTemplate(t, "different.test")
	if _, err := controller.SessionExportLayout(session.ID, unusedExecutor()); err == nil {
		t.Fatal("a template naming another host resolved the layout")
	}
	// A legacy local locator is self-contained even with no template.
	controller.State.Sessions.GetMut(session.ID).Target = core.TargetLocatorLocalDocker{
		ContainerID:  "local-container",
		BorrowedFrom: nil,
	}
	controller.Config.Targets = map[string]core.TargetTemplate{}
	if _, err := controller.SessionExportLayout(session.ID, unusedExecutor()); err != nil {
		t.Fatal(err)
	}
}

// Revision 160 leaves SSH placements without a machine. Loading the daemon
// state fills each from the machine its target template names, fills local
// placements by kind, and leaves a placement whose template was removed
// unknown rather than guessing a host. So does one whose template now names
// another host than the placement recorded.
func TestLoadFillsPlacementMachinesFromSurvivingTemplatesOnly(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PLACEMENT_MACHINE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	for _, machine := range []struct{ id, host string }{{"builder", "builder.test"}, {"other", "other.test"}} {
		ssh := templateSSH(durableRemoteTemplate(t, machine.host))
		machineID, err := core.NewMachineID(machine.id)
		requireNoError(t, err)
		config.Machines[machineID] = core.MachineSsh{
			SSH:              ssh,
			WorkspacePrefix:  core.DefaultWorkspacePrefix,
			TargetBuildCache: nil,
		}
	}
	config.Targets["podman"] = durableRemoteTemplate(t, "builder.test")
	// Repointed after the placement below was made on builder.test.
	config.Targets["repointed"] = durableRemoteTemplate(t, "other.test")
	requireNoError(t, config.Save())
	controller := registrationController(config)
	type placement struct {
		id       string
		template string
		target   core.TargetLocator
		machine  *string
	}
	sshPodman := func(host string, container string) core.TargetLocator {
		return core.TargetLocatorSshPodman{
			Host:             host,
			ContainerID:      container,
			WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
			BorrowedFrom:     nil,
		}
	}
	placements := []placement{
		{"0123456789abcdef0123456789abcde1", "local-docker", core.TargetLocatorLocalDocker{ContainerID: "local-container", BorrowedFrom: nil}, ctlStr("local")},
		{"0123456789abcdef0123456789abcde2", "podman", sshPodman("builder.test", "kept-container"), ctlStr("builder")},
		{"0123456789abcdef0123456789abcde3", "removed", sshPodman("removed.test", "removed-container"), nil},
		{"0123456789abcdef0123456789abcde4", "repointed", sshPodman("builder.test", "repointed-container"), nil},
	}
	for _, p := range placements {
		session := store.CheckpointTestSession(p.id)
		session.TargetTemplateID = p.template
		session.Target = p.target
		// The access settings recorded when the placement was made, on the
		// host its locator names.
		if locator, ok := p.target.(core.TargetLocatorSshPodman); ok {
			runtime := core.TargetRuntimeSettingsFromTemplate(durableRemoteTemplate(t, locator.Host))
			session.TargetRuntime = &runtime
		}
		// These rows are what revision 160 leaves: placements with no machine.
		session.MachineID = nil
		controller.State.Sessions.Insert(session.ID, session)
	}
	saveFixtureState(t, controller)
	machines := func(state *core.StateState) []*string {
		var found []*string
		for _, p := range placements {
			var machine *string
			if id := state.Sessions.Index(p.id).MachineID; id != nil {
				text := string(*id)
				machine = &text
			}
			found = append(found, machine)
		}
		return found
	}
	var expected []*string
	for _, p := range placements {
		expected = append(expected, p.machine)
	}

	loaded, err := ControllerLoad()
	requireNoError(t, err)
	if got := machines(&loaded.State); !reflect.DeepEqual(got, []*string{nil, nil, nil, nil}) {
		t.Fatalf("machines = %v", got)
	}
	requireNoError(t, loaded.PreparePersistedSessions())
	if got := machines(&loaded.State); !reflect.DeepEqual(got, expected) {
		t.Fatalf("machines = %v, want %v", got, expected)
	}
	stored, err := store.LoadState()
	requireNoError(t, err)
	if got := machines(&stored); !reflect.DeepEqual(got, expected) {
		t.Fatalf("the filled machines are stored, not only held in memory: %v", got)
	}
	// Environment retirement reads the machine back from the lease.
	for index, p := range placements {
		environment, err := store.SessionEnvironment(p.id)
		requireNoError(t, err)
		if environment == nil {
			t.Fatalf("no environment for %s", p.id)
		}
		var machine *string
		if id := environment.Placement.MachineID; id != nil {
			text := string(*id)
			machine = &text
		}
		if !reflect.DeepEqual(machine, expected[index]) {
			t.Fatalf("environment machine = %v, want %v", machine, expected[index])
		}
		workers, err := store.EnvironmentWorkers(environment.ID)
		requireNoError(t, err)
		var workerMachines []*string
		for _, worker := range workers {
			var workerMachine *string
			if id := worker.MachineID; id != nil {
				text := string(*id)
				workerMachine = &text
			}
			workerMachines = append(workerMachines, workerMachine)
		}
		if !reflect.DeepEqual(workerMachines, []*string{expected[index]}) {
			t.Fatalf("worker machines = %v, want %v", workerMachines, expected[index])
		}
	}
	// The environment's worker leases follow the same rule as the sessions.
	connection, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer connection.Close()
	rows, err := connection.Query("SELECT worker_session_id, machine_id FROM environment_workers ORDER BY worker_session_id")
	requireNoError(t, err)
	defer rows.Close()
	type worker struct {
		session string
		machine *string
	}
	var workers []worker
	for rows.Next() {
		var entry worker
		var machine sql.NullString
		requireNoError(t, rows.Scan(&entry.session, &machine))
		if machine.Valid {
			entry.machine = &machine.String
		}
		workers = append(workers, entry)
	}
	requireNoError(t, rows.Err())
	var wantWorkers []worker
	for index, p := range placements {
		wantWorkers = append(wantWorkers, worker{p.id, expected[index]})
	}
	if !reflect.DeepEqual(workers, wantWorkers) {
		t.Fatalf("workers = %+v, want %+v", workers, wantWorkers)
	}
}

func TestBackfillUsesTheRecordedPlacementAfterATargetRepoint(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_BACKFILL_REPOINT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	config := ResumeCompatibilityConfig()
	controller := registrationController(config)
	session := RawSessionOn("box", t.TempDir())
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.CurrentDataLayout().WorkerRoot(session.ID)}
	requireNoError(t, store.SaveSession(&session))
	environment, err := store.SessionEnvironment(session.ID)
	requireNoError(t, err)
	if environment == nil {
		t.Fatal("saving the session created no environment")
	}
	if environment.Placement.Runtime != nil {
		t.Fatal("the fixture unexpectedly recorded a target runtime")
	}
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	requireNoError(t, err)
	requireNoError(t, store.FinishEnvironmentRetirement(environment.ID))
	// A suspended legacy record has no runtime or live locator; only the
	// reclaimed environment remembers where its checkout ran.
	stopped := session
	stopped.State = core.SessionStateStopped
	stopped.Target = nil
	stopped.TargetRuntime = nil
	requireNoError(t, store.SaveSession(&stopped))
	controller.Config.Targets["box"] = controller.Config.Targets["ssh-bare"]
	controller.State.Sessions.Insert(stopped.ID, stopped)
	requireNoError(t, controller.backfillTargetRuntime())
	got := controller.State.Sessions.GetShared(stopped.ID).TargetRuntime
	if got == nil || got.Kind != (core.TargetTemplateLocalBare{}).KindName() {
		t.Fatalf("backfilled runtime = %+v, want recorded local-bare placement", got)
	}
	if _, local := got.Connection.(core.TargetConnectionLocal); !local {
		t.Fatalf("backfilled connection = %T, want local", got.Connection)
	}

	remoteSession := RawSessionOn("remote-box", "/srv/project")
	remoteSession.Target = core.TargetLocatorSshBare{
		Host:      "builder",
		Workspace: ".local/share/hel/workspaces/" + remoteSession.ID,
	}
	requireNoError(t, store.SaveSession(&remoteSession))
	environment, err = store.SessionEnvironment(remoteSession.ID)
	requireNoError(t, err)
	if environment == nil {
		t.Fatal("saving the remote session created no environment")
	}
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	requireNoError(t, err)
	requireNoError(t, store.FinishEnvironmentRetirement(environment.ID))
	stoppedRemote := remoteSession
	stoppedRemote.State = core.SessionStateStopped
	stoppedRemote.Target = nil
	stoppedRemote.TargetRuntime = nil
	requireNoError(t, store.SaveSession(&stoppedRemote))
	controller.Config.Targets["remote-box"] = controller.Config.Targets["local-bare"]
	controller.State.Sessions.Insert(stoppedRemote.ID, stoppedRemote)
	requireNoError(t, controller.backfillTargetRuntime())
	got = controller.State.Sessions.GetShared(stoppedRemote.ID).TargetRuntime
	if got == nil || got.Kind != (core.TargetTemplateSshBare{}).KindName() {
		t.Fatalf("backfilled remote runtime = %+v, want recorded ssh-bare placement", got)
	}
	if _, ssh := got.Connection.(core.TargetConnectionSsh); !ssh {
		t.Fatalf("backfilled remote connection = %T, want SSH", got.Connection)
	}

	damagedSession := RawSessionOn("box", "/home/dev/project")
	damagedSession.Target = core.TargetLocatorLocalBare{WorkerRoot: core.CurrentDataLayout().WorkerRoot(damagedSession.ID)}
	requireNoError(t, store.SaveSession(&damagedSession))
	environment, err = store.SessionEnvironment(damagedSession.ID)
	requireNoError(t, err)
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	requireNoError(t, err)
	requireNoError(t, store.FinishEnvironmentRetirement(environment.ID))
	stoppedDamaged := damagedSession
	stoppedDamaged.State = core.SessionStateStopped
	stoppedDamaged.Target = nil
	stoppedDamaged.TargetRuntime = nil
	requireNoError(t, store.SaveSession(&stoppedDamaged))
	execDatabase(t, "UPDATE environments SET placement_json='{}' WHERE environment_id='"+environment.ID+"'")
	controller.State.Sessions.Insert(stoppedDamaged.ID, stoppedDamaged)
	// Hard-won: ee02c72e6: one environment record the daemon could not read
	// stopped it from starting.
	requireNoError(t, controller.backfillTargetRuntime())
	if got := controller.State.Sessions.GetShared(stoppedDamaged.ID).TargetRuntime; got != nil {
		t.Fatalf("backfilled runtime = %+v without reading the saved environment", got)
	}
}

func TestTargetBackfillDoesNotBlockReloadAfterAConcurrentDeletion(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_TARGET_BACKFILL_DELETE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	controller := registrationController(registrationConfig())
	requireNoError(t, controller.Config.Save())
	session := store.CheckpointTestSession("deleted-session")
	requireNoError(t, store.SaveSession(&session))
	runtime := core.TargetRuntimeSettingsFromTemplate(controller.Config.Targets["podman"])
	winner, err := store.BackfillTargetRuntime(session.ID, "retargeted-name", &runtime)
	requireNoError(t, err)
	if winner != nil {
		t.Fatalf("a retargeted session was backfilled: %+v", winner)
	}
	controller.State.Sessions.Insert(session.ID, session)
	requireNoError(t, store.DeleteSession(session.ID))
	requireNoError(t, controller.Reload())
	if controller.State.Sessions.ContainsKey(session.ID) {
		t.Fatal("the deleted session survived the reload")
	}
}

// Test-and-fix C-8: a running daemon whose configuration file gained an
// entry it could not use answered `mj new` with an opaque 500. The reason is
// the person's to fix, so it must travel as a refusal. (A missing secret no
// longer stops the load at all; its profile refuses instead.)
// Hard-won: 31b14d516871: an unusable live config surfaced as an opaque HTTP 500 instead of a refusal.
func TestAConfigurationThatCannotLoadIsARefusalNotAnInternalFailure(t *testing.T) {
	const marker = "MJ_TEST_UNLOADABLE_CONFIG_CHILD"
	if _, ok := os.LookupEnv(marker); !ok {
		directory := t.TempDir()
		requireNoError(t, os.WriteFile(filepath.Join(directory, "config.toml"), []byte(fmt.Sprintf(
			"version = %d\n\n[profiles.codex]\nkind = \"codex\"\nhome = \"/home/me/.codex\"\n\n"+
				"[profiles.codex.environment]\nFAKE_TOKEN = { from_secret = \"\" }\n",
			core.ConfigVersion)), 0o666))
		runRegistrationChild(t, marker, directory)
		return
	}
	_, err := ControllerLoad()
	if err == nil {
		t.Fatal("the config cannot load")
	}
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("the failure is a refusal: %v", err)
	}
	if !strings.Contains(refusal.Message(), "from_secret names nothing") {
		t.Fatal(refusal.Message())
	}
	if refusal.Kind() != core.RefusalKindPrecondition {
		t.Fatalf("kind = %v", refusal.Kind())
	}
}

func TestRegistrationDefaultsToNativeInsteadOfTheLastSession(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PROFILE_SUBAGENT_DEFAULT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	fixed := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	controller := registrationController(registrationConfig())
	controller.State.LastSubagentPolicies = map[string]core.SubagentPolicy{"codex": fixed}
	native := register(t, controller, "native", launchOptions(nil))
	policyOf := func(state *core.StateState, id string) core.SubagentPolicy {
		t.Helper()
		policy := state.Sessions.Index(id).Subagents
		if policy == nil {
			t.Fatalf("session %s has no delegation policy", id)
		}
		return *policy
	}
	if got := policyOf(&controller.State, native); got.Mode != core.SubagentPolicyNative {
		t.Fatalf("policy = %+v", got)
	}
	mjolnirOptions := launchOptions(nil)
	mjolnirOptions.Subagents = &fixed
	single := register(t, controller, "mjolnir", mjolnirOptions)
	if got := policyOf(&controller.State, single); !reflect.DeepEqual(got, fixed) {
		t.Fatalf("policy = %+v", got)
	}
	overrideOptions := launchOptions(nil)
	overrideOptions.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	overridden := register(t, controller, "override", overrideOptions)
	if got := policyOf(&controller.State, overridden); got.Mode != core.SubagentPolicyNative {
		t.Fatalf("policy = %+v", got)
	}
	disabledOptions := launchOptions(nil)
	disabledOptions.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	disabled := register(t, controller, "disabled", disabledOptions)
	if got := policyOf(&controller.State, disabled); got.Mode != core.SubagentPolicyNone {
		t.Fatalf("policy = %+v", got)
	}
	state, err := store.LoadState()
	requireNoError(t, err)
	if got := policyOf(&state, native); got.Mode != core.SubagentPolicyNative {
		t.Fatalf("policy = %+v", got)
	}
	after := cloneConfigForTest(controller.Config)
	after.Subagents.Straightforward = []core.SubagentChoice{{Model: "next", Effort: nil}}
	requireNoError(t, controller.State.ValidateSetupUpdate(&controller.Config, &after))
	requireNoError(t, after.Save())
	requireNoError(t, controller.Reload())
	if got := policyOf(&controller.State, native); got.Mode != core.SubagentPolicyNative {
		t.Fatalf("policy = %+v", got)
	}
	if got := policyOf(&controller.State, single); !reflect.DeepEqual(got, fixed) {
		t.Fatalf("policy = %+v", got)
	}
	if got := policyOf(&controller.State, disabled); got.Mode != core.SubagentPolicyNone {
		t.Fatalf("policy = %+v", got)
	}
	newSession := register(t, controller, "new default", launchOptions(nil))
	if got := policyOf(&controller.State, newSession); got.Mode != core.SubagentPolicyNative {
		t.Fatalf("policy = %+v", got)
	}
	legacy := *controller.State.Sessions.Index(native)
	legacy.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	requireNoError(t, store.SaveResumedSession(&legacy, nil))
	restarted, err := ControllerLoad()
	requireNoError(t, err)
	if got := policyOf(&restarted.State, native); !reflect.DeepEqual(got, fixed) {
		t.Fatalf("policy = %+v", got)
	}
	if got := policyOf(&restarted.State, single); !reflect.DeepEqual(got, fixed) {
		t.Fatalf("policy = %+v", got)
	}
}

// Hard-won: 7a9a7ec: rename released the config lock before migrating session rows.
func TestProfileRenameHoldsConfigurationThroughReferenceMigration(t *testing.T) {
	core.EnableTestHooks()
	const child = "MJ_PROFILE_RENAME_LOCK_CHILD"
	if _, ok := os.LookupEnv(child); !ok {
		for _, kind := range []string{"profile", "target"} {
			root := t.TempDir()
			hooks := filepath.Join(root, "hooks")
			requireNoError(t, os.Mkdir(hooks, 0o777))
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).
				Env(child, "1").
				Env("MJ_RENAME_LOCK_KIND", kind).
				IsolatedStore(root).
				Env("MJ_TEST_HOOK", "config_replacement_before_reference_migration").
				Env("MJ_TEST_HOOK_DIR", hooks).
				Env("MJ_CHAOS_ISOLATED", "1"))
		}
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	requireNoError(t, config.Save())
	profile := os.Getenv("MJ_RENAME_LOCK_KIND") == "profile"
	record := store.CheckpointTestSession("renaming-session")
	record.TargetTemplateID = "podman"
	requireNoError(t, store.SaveSession(&record))
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := &Controller{Config: config, State: state}
	hooks := os.Getenv("MJ_TEST_HOOK_DIR")
	reached := filepath.Join(hooks, "config_replacement_before_reference_migration.reached")
	continuation := filepath.Join(hooks, "config_replacement_before_reference_migration.continue")
	renaming := make(chan error, 1)
	go func() {
		if profile {
			renaming <- controller.RenameProfileID("codex", "renamed")
		} else {
			renaming <- controller.RenameTargetID("podman", "renamed")
		}
	}()
	observed := false
	for range 1000 {
		if _, err := os.Stat(reached); err == nil {
			observed = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	type observation struct {
		consistent bool
		name       string
	}
	started := make(chan struct{})
	received := make(chan observation, 1)
	readerFailed := make(chan error, 1)
	go func() {
		close(started)
		config, owner, err := core.ConfigLoadLocked()
		if err != nil {
			readerFailed <- err
			return
		}
		defer owner.Close()
		record, err := store.ReadDurableSessionRecord("renaming-session")
		if err != nil || record == nil {
			readerFailed <- fmt.Errorf("read the durable session: %v", err)
			return
		}
		if profile {
			_, known := config.Profiles[record.LastProfile]
			received <- observation{known, record.LastProfile}
		} else {
			_, known := config.Targets[record.TargetTemplateID]
			received <- observation{known, record.TargetTemplateID}
		}
	}()
	<-started
	var premature *observation
	select {
	case early := <-received:
		premature = &early
	case err := <-readerFailed:
		t.Fatalf("the reader failed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	// Release and join both owners before assertions, even if the regression returns.
	requireNoError(t, os.WriteFile(continuation, []byte("continue"), 0o666))
	requireNoError(t, <-renaming)
	if !observed {
		t.Fatal("rename never reached its save/migrate boundary")
	}
	if premature != nil {
		t.Fatal("a dependent reader entered before reference migration")
	}
	select {
	case final := <-received:
		if !final.consistent {
			t.Fatalf("the reader saw %q, which the config lacks", final.name)
		}
		if final.name != "renamed" {
			t.Fatalf("the reader saw %q", final.name)
		}
	case err := <-readerFailed:
		t.Fatalf("the reader failed: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the reader never finished")
	}
}

const profileHomesSession = "018f9dd2-a3b4-7c8d-9000-123456789abc"

func profileHomesProfile(kind core.HarnessKind, home string) core.HarnessProfile {
	profile := core.NewHarnessProfile(kind, home)
	profile.Enabled = true
	profile.MjolnirGuardian = true
	return profile
}

// Which profile directory belongs to one session, and so may be deleted when
// its harness is replaced in place. Every session owns one, on every target.
func TestRemovableProfileRootNamesAPerSessionProfileDirectoryForEveryHarness(t *testing.T) {
	workerRoot := "/var/lib/hel/workers/" + profileHomesSession
	local := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	container := core.TargetsTargetLocator{
		Kind:             core.TargetsTargetLocatorLocalPodman,
		BorrowedFrom:     nil,
		ContainerID:      mustResourceName(t, profileHomesSession),
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{},
	}

	// Every harness without a nested home runs from a staged copy under the
	// worker root on this machine, macOS included, and never from the profile
	// home itself.
	for _, entry := range []struct {
		kind core.HarnessKind
		home string
	}{
		{core.HarnessKindClaude, "/home/dev/.claude"},
		{core.HarnessKindCodex, "/home/dev/.codex"},
		{core.HarnessKindKimi, "/home/dev/.kimi-code"},
		{core.HarnessKindGrok, "/home/dev/.grok"},
	} {
		profile := profileHomesProfile(entry.kind, entry.home)
		if got := targets.RemovableProfileRoot(&local, profileHomesSession, &profile); got != workerRoot+"/profile" {
			t.Fatalf("%v: %q", entry.kind, got)
		}
	}
	// A harness with an XDG-nested home owns a per-session root under the
	// data directory, and the whole root is removable, not just the named
	// directory inside it.
	for _, entry := range []struct {
		kind core.HarnessKind
		home string
	}{
		{core.HarnessKindMuse, "/home/dev/.muse"},
		{core.HarnessKindOpenCode, "/home/dev/.config/opencode"},
	} {
		profile := profileHomesProfile(entry.kind, entry.home)
		root := targets.RemovableProfileRoot(&local, profileHomesSession, &profile)
		want := filepath.Join(core.CurrentDataLayout().ProfilesDir(), profileHomesSession)
		if root != want {
			t.Fatalf("%v: %q, want %q", entry.kind, root, want)
		}
		if strings.HasSuffix(root, entry.kind.ID()) {
			t.Fatalf("%v: %s", entry.kind, root)
		}
	}

	for _, kind := range []core.HarnessKind{
		core.HarnessKindClaude,
		core.HarnessKindCodex,
		core.HarnessKindMuse,
		core.HarnessKindOpenCode,
	} {
		profile := profileHomesProfile(kind, "/home/dev/.codex")
		if got := targets.RemovableProfileRoot(&container, profileHomesSession, &profile); got != "/var/lib/hel/profiles/"+profileHomesSession {
			t.Fatalf("%v stages its own profile home inside a container: %q", kind, got)
		}
	}
}

func mustResourceName(t *testing.T, sessionID string) string {
	t.Helper()
	name, err := core.ResourceName(sessionID)
	requireNoError(t, err)
	return name
}

// Installing a staged profile copies it over `target_profile_home`, so that
// home must never be the profile home itself: the files would land on the
// user's own harness configuration, and teardown, which removes only what
// `removable_profile_root` names, would leave them there.
func TestASessionNeverRunsFromTheProfileHomeItself(t *testing.T) {
	local := core.TargetsTargetLocator{
		Kind:       core.TargetsTargetLocatorLocalBare,
		WorkerRoot: "/var/lib/hel/workers/" + profileHomesSession,
	}
	container := core.TargetsTargetLocator{
		Kind:             core.TargetsTargetLocatorLocalPodman,
		BorrowedFrom:     nil,
		ContainerID:      mustResourceName(t, profileHomesSession),
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{},
	}

	for _, locator := range []*core.TargetsTargetLocator{&local, &container} {
		for _, entry := range []struct {
			kind core.HarnessKind
			home string
		}{
			{core.HarnessKindClaude, "/home/dev/.claude"},
			{core.HarnessKindCodex, "/home/dev/.codex"},
			{core.HarnessKindKimi, "/home/dev/.kimi-code"},
			{core.HarnessKindGrok, "/home/dev/.grok"},
			{core.HarnessKindMuse, "/home/dev/.config/muse"},
			{core.HarnessKindOpenCode, "/home/dev/.config/opencode"},
		} {
			profile := profileHomesProfile(entry.kind, entry.home)
			if got := targets.TargetProfileHome(locator, profileHomesSession, &profile); got == entry.home {
				t.Fatalf("%v on %v", entry.kind, locator.Kind)
			}
		}
	}
}

// A relaunch rewrites `launch.json`. It must carry the session's delegation
// choice, or the new worker never serves the sub-agent socket (#1067).
// Hard-won: 7f8ae32394f7: a relaunched worker lost sub-agent socket settings and refused child requests.
func TestARelaunchConfigKeepsTheSessionsSubagentTools(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_RELAUNCH_SUBAGENT_TOOLS_CHILD") {
		return
	}
	installIsolatedWriter(t)
	controller := registrationController(registrationConfig())
	options := launchOptions(nil)
	options.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	id := register(t, controller, "delegating", options)
	resource, err := core.ResourceName(id)
	requireNoError(t, err)
	backend := core.TargetsTargetLocator{
		Kind:             core.TargetsTargetLocatorLocalPodman,
		BorrowedFrom:     nil,
		ContainerID:      resource,
		WorkspaceStorage: core.TargetsPodmanWorkspaceLocator{},
	}

	relaunch, err := controller.currentWorkerLaunchConfig(id, &backend)
	requireNoError(t, err)

	if !relaunch.Subagents.UsesMjolnir() {
		t.Fatalf("subagents = %+v", relaunch.Subagents)
	}
}
