// Port of the Move preparation, retry and handoff-yield tests of
// mj-controller/src/controller/move_session/tests.rs (lines 25-101 and
// 634-1497): each prepares or runs a whole Move in an isolated child with
// its own store.

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

type moveProviderChangeExecutor struct {
	*RecordingProcessExecutor
	change func()
}

func (e *moveProviderChangeExecutor) StageStarted(stage core.ProvisionStage) {
	if stage.Kind == core.ProvisionStageVerifying {
		e.change()
	}
	e.RecordingProcessExecutor.StageStarted(stage)
}

func TestMoveRejectsChangedProviderAfterPreflightBeforeAcceptance(t *testing.T) {
	testMoveRejectsChangedProviderAfterPreflight(t, "provider")
}

func TestMoveRejectsDisabledProfileAfterPreflightBeforeAcceptance(t *testing.T) {
	testMoveRejectsChangedProviderAfterPreflight(t, "disabled")
}

func TestMoveRejectsChangedProfileHomeAfterPreflightBeforeAcceptance(t *testing.T) {
	testMoveRejectsChangedProviderAfterPreflight(t, "home")
}

func testMoveRejectsChangedProviderAfterPreflight(t *testing.T, changeKind string) {
	t.Helper()
	skipLocalBareOnWindows(t)
	if !taInChild(t, "MJ_MOVE_PROVIDER_CONFIRMATION_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindCodex, core.HarnessKindCodex)
	defer fixture.Drop()
	controller := &fixture.Controller
	requireNoError(t, controller.Config.Save())
	profile := controller.Config.Profiles[InPlaceDestinationProfile]
	configPath := filepath.Join(profile.Home, "config.toml")
	requireNoError(t, os.WriteFile(configPath, []byte(""), 0o600))
	selection := InPlaceOperation(controller, InPlaceDestinationProfile).Selection
	requireProviderRefusal := func(selection *core.MoveSelection) {
		t.Helper()
		_, err := validateMoveExpectedProvider(&controller.Config, selection, core.QuotaProviderOpenAI{})
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatal("expected provider refusal")
		}
		if code, ok := refusal.Code(); !ok || code != core.MoveProviderChangedCode {
			t.Fatalf("refusal code %q, present %t", code, ok)
		}
	}
	missing := selection
	missing.ProfileID = nil
	requireProviderRefusal(&missing)
	disabled := controller.Config.Profiles[InPlaceDestinationProfile]
	disabled.Enabled = false
	controller.Config.Profiles[InPlaceDestinationProfile] = disabled
	requireProviderRefusal(&selection)
	controller.Config.Profiles[InPlaceDestinationProfile] = profile
	catalog := profilecatalog.NewProfileCatalog(ctx)
	preparation, err := controller.PrepareMoveSessionControlled(ctx, catalog, selection, core.ProcessExecutor{}, nil, nil)
	requireNoError(t, err)
	before, err := store.ReadDurableSessionRecord(selection.SessionID)
	requireNoError(t, err)
	change := func() {
		if changeKind == "provider" {
			requireNoError(t, os.WriteFile(configPath, []byte("model_provider = \"ollama\"\n"), 0o600))
			return
		}
		_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			profile := config.Profiles[InPlaceDestinationProfile]
			if changeKind == "disabled" {
				profile.Enabled = false
			} else {
				profile.Home = t.TempDir()
			}
			config.Profiles[InPlaceDestinationProfile] = profile
			return struct{}{}, nil
		})
		requireNoError(t, err)
	}
	executor := &moveProviderChangeExecutor{RecordingProcessExecutor: NewRecordingProcessExecutor(WorkerCheckpoint{}), change: change}
	admission := store.SessionAdmission(selection.SessionID)
	defer admission.Release()
	channels := StartSourceRelayManager(ctx, worker.SeedSourceRelay(fixture.WorkerRoot))
	defer shutdownLatchSessionManager(ctx, t, channels)
	accepted := false
	_, err = controller.MoveSessionManagedControlledWithAdmission(ctx, &admission, catalog, core.MoveSessionRequest{
		Preparation: preparation, ExpectedProvider: core.QuotaProviderOpenAI{}, AcknowledgeInterruption: true,
	}, nil, executor, &channels.Control, func() { accepted = true }, LifecycleWorker{}, nil)
	if changeKind == "home" {
		if err == nil || !strings.Contains(err.Error(), "prepare and confirm Move again") {
			t.Fatalf("expected reprepare refusal, got %v", err)
		}
	} else {
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("expected coded refusal, got %v", err)
		}
		if code, ok := refusal.Code(); !ok || code != core.MoveProviderChangedCode {
			t.Fatalf("refusal code %q, present %t", code, ok)
		}
	}
	if accepted {
		t.Fatal("changed provider was accepted")
	}
	operation, err := store.LoadMoveOperation(selection.SessionID)
	requireNoError(t, err)
	if operation != nil || executor.MoveStopCallsField.Load() != 0 {
		t.Fatalf("refused Move mutated state: operation=%+v stop_calls=%d", operation, executor.MoveStopCallsField.Load())
	}
	after, err := store.ReadDurableSessionRecord(selection.SessionID)
	requireNoError(t, err)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("refused Move changed its session: before=%+v after=%+v", before, after)
	}
}

func TestBareDestinationExplicitSizingStillRefuses(t *testing.T) {
	if !taInChild(t, "MJ_BARE_EXPLICIT_SIZE_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	dir := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, dir)
	// An SSH bare target is a bare target with fixed resources like the local
	// one, and unlike the local one it is a POSIX host on every controller: a
	// Windows target refuses a Move before it reads the size (#1795).
	config.Targets["bare"] = lifecycleDSSHBareTemplate("builder", "agent")
	session := store.CheckpointTestSession("explicit-size")
	session.State = core.SessionStateRunning
	session.LastProfile = "codex"
	session.TargetTemplateID = "bare"
	project := "/srv/project"
	session.ProjectDirectory = &project
	requireNoError(t, store.SaveSession(&session))
	controller := Controller{Config: config, State: core.NewStateState()}
	controller.State.EnvironmentOwners.Insert(session.ID, session.ID)
	controller.State.Sessions.Insert(session.ID, session)
	bare := "bare"
	selection := core.MoveSelection{
		SessionID:        session.ID,
		ProfileID:        nil,
		TargetTemplateID: &bare,
		ResourceAllocation: core.SessionResourceAllocationContainer{
			Cpus:        2,
			MemoryBytes: 1024 * 1024 * 1024,
		},
		ClearResourceAllocation: false,
		AdditionalMounts:        nil,
		Consent:                 core.SuspendConsent{},
		SkipKeepPaths:           []string{},
		Subagents:               nil,

		OracleChoice: nil,
	}
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	_, err := controller.PrepareMoveSessionControlled(context.Background(), catalog, selection, core.ProcessExecutor{}, nil, nil)
	if err == nil {
		t.Fatal("an explicit size for a bare target must be refused")
	}
	refusal, refused := core.RefusalOf(err)
	if code, _ := refusal.Code(); !refused || code != core.BareTargetFixedResourcesCode {
		t.Fatalf("%s", alternateErrorText(err))
	}
}

type noticeRecorder struct {
	core.ProcessExecutor
	notices []string
}

func (r *noticeRecorder) NotifyNotice(notice l10n.Message) {
	r.notices = append(r.notices, notice.English())
}

func bareMoveFixture(t *testing.T, dir string, executor core.CommandExecutor) (*Controller, core.SessionRecord, func(*[]core.AdditionalMount) (core.MovePreparation, error)) {
	t.Helper()
	installIsolatedWriter(t)
	store.TestGit(dir, []string{"init", "-q"})
	store.TestGit(dir, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "--allow-empty", "-m", "initial"})
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	requireNoError(t, os.WriteFile(filepath.Join(config.Profiles["codex"].Home, "auth.json"), []byte("{}"), 0o600))
	config.Targets["bare"] = core.TargetTemplateLocalBare{}
	config.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: containerTarget("ghcr.io/example/dev:latest", core.ImagePullPolicyAuto),
	}
	config.Bundles["project"] = store.LocalBundle(dir)
	session := store.CheckpointTestSession("bare-no-mounts")
	session.State = core.SessionStateRunning
	session.LastProfile = "codex"
	session.TargetTemplateID = "podman"
	session.AdditionalMounts = []core.AdditionalMount{{Source: dir, Destination: "/attached", Access: core.MountAccessRo}}
	requireNoError(t, store.SaveSession(&session))
	controller := Controller{Config: config, State: core.NewStateState()}
	controller.State.EnvironmentOwners.Insert(session.ID, session.ID)
	controller.State.Sessions.Insert(session.ID, session)
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	bare := "bare"
	prepare := func(mounts *[]core.AdditionalMount) (core.MovePreparation, error) {
		selection := core.MoveSelection{
			SessionID:               session.ID,
			TargetTemplateID:        &bare,
			ClearResourceAllocation: true,
			AdditionalMounts:        mounts,
			SkipKeepPaths:           []string{},
		}
		return controller.PrepareMoveSessionControlled(context.Background(), catalog, selection, executor, nil, nil)
	}
	return &controller, session, prepare
}

// The Move wizard and the daemon have to agree on what a bare target takes. A
// list that names the session's directories is refused; without a list the
// daemon drops them and says so.
func TestMoveOntoABareTargetDropsDirectoriesOnlyWithoutAList(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !taInChild(t, "MJ_BARE_NO_MOUNTS_CHILD", core.TestWorkerExecutable()) {
		return
	}
	dir := t.TempDir()
	controller, session, prepare := bareMoveFixture(t, dir, core.ProcessExecutor{})
	if _, err := prepare(&session.AdditionalMounts); err == nil || !strings.Contains(alternateErrorText(err), "attached resources are unsupported") {
		t.Fatalf("a list with a directory: %v", err)
	}
	preparation, err := prepare(nil)
	if err != nil {
		t.Fatalf("without a list: %s", alternateErrorText(err))
	}
	if mounts := preparation.Selection.AdditionalMounts; mounts == nil || len(*mounts) != 0 {
		t.Fatalf("the prepared Move keeps %v", mounts)
	}
	if preparation.DroppedSettingsMessage == nil || !strings.Contains(preparation.DroppedSettings, dir) {
		t.Fatalf("missing mount notice for %s in preparation: %q", dir, preparation.DroppedSettings)
	}
	profile := "muse"
	controller.Config.Profiles[profile] = core.NewHarnessProfile(core.HarnessKindMuse, t.TempDir())
	controller.Config.Targets["other"] = core.TargetTemplateSshDocker{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: containerTarget("image", core.ImagePullPolicyAuto)}
	controller.Config.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: containerTarget("image", core.ImagePullPolicyAuto)}
	remote := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "detect target platform":
			return core.CommandOutput{}, fmt.Errorf("stop at remote preflight")
		case "verify SSH connectivity":
			return core.CommandOutput{}, nil
		case "verify control-state transfer support":
			return core.CommandOutput{Stdout: []byte("--one-file-system --unlink-first --strip-components --no-recursion --occurrence")}, nil
		}
		return core.CommandOutput{}, fmt.Errorf("unexpected %s", command.Purpose)
	}}
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	for _, tc := range []struct {
		target  string
		mounts  *[]core.AdditionalMount
		refused bool
	}{
		{"nitro", nil, false}, {"other", nil, true}, {"other", &[]core.AdditionalMount{}, false}, {"bare", nil, false},
	} {
		selection := core.MoveSelection{SessionID: session.ID, ProfileID: &profile, TargetTemplateID: &tc.target, AdditionalMounts: tc.mounts, ClearResourceAllocation: true}
		var executor core.CommandExecutor = core.ProcessExecutor{}
		if tc.target != "bare" {
			executor = remote
		}
		_, err := controller.PrepareMoveSessionControlled(t.Context(), catalog, selection, executor, nil, nil)
		if tc.refused {
			reason, _ := core.WorkspaceLaunchRefusal(core.HarnessKindMuse, nil, true)
			if err == nil || err.Error() != reason.English() {
				t.Errorf("inherited directories: %v", err)
			}
		} else if tc.target == "nitro" {
			requireErrorContains(t, err, "stop at remote preflight")
		} else if err != nil {
			t.Errorf("without directories on %s: %v", tc.target, err)
		}
	}
	t.Run("reconfigured-podman", func(t *testing.T) {
		live := session
		live.Target = core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("b", 64), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		runtimeSettings := core.TargetRuntimeSettingsFromTemplate(controller.Config.Targets["podman"])
		runtimeSettings.ContainerSettings = &core.ContainerSettings{AdditionalMounts: live.AdditionalMounts}
		live.TargetRuntime = &runtimeSettings
		requireNoError(t, store.SaveSession(&live))
		controller.State.Sessions.Insert(live.ID, live)
		controller.Config.Targets["podman"] = controller.Config.Targets["nitro"]
		selection := core.MoveSelection{SessionID: live.ID, TargetTemplateID: &live.TargetTemplateID, ProfileID: &profile}
		resolved, err := controller.ResolveMoveEnvironment(&live, selection, nil, nil)
		requireNoError(t, err)
		if !resolved.InPlace {
			t.Fatal("profile-only Move should keep the live Podman container")
		}
		_, err = controller.PrepareMoveSessionControlled(t.Context(), catalog, selection, remote, nil, nil)
		reason, _ := core.WorkspaceLaunchRefusal(core.HarnessKindMuse, nil, true)
		if err == nil || err.Error() != reason.English() {
			t.Errorf("live directories: %v", err)
		}
	})
}

// A live resize needs no login. Replacement still relaunches the current
// profile, which would wake a parked session with the profile it leaves.
func TestAParkedSessionResizesByMoveWithoutBeingWoken(t *testing.T) {
	if !taInChild(t, "MJ_PARKED_RESIZE_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	home := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o600))
	config.Profiles["source"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	config.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	template := core.TargetTemplateSshDocker{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: containerTarget("image", core.ImagePullPolicyAuto)}
	config.Targets["docker"] = template
	name, err := core.ResourceName("resized-session")
	requireNoError(t, err)
	session := store.CheckpointTestSession("resized-session")
	session.HarnessKind = core.HarnessKindCodex
	session.LastProfile = "source"
	session.TargetTemplateID = "docker"
	session.Target = core.TargetLocatorSshDocker{Host: "builder", ContainerID: name}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	runtime.ContainerSettings = &core.ContainerSettings{AdditionalMounts: []core.AdditionalMount{}}
	session.TargetRuntime = &runtime
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "verify SSH connectivity":
			return core.CommandOutput{}, nil
		case "probe retained environment directory":
			return core.CommandOutput{Stdout: []byte("present\n")}, nil
		case "inspect retained session container":
			return core.CommandOutput{Stdout: []byte(`[{"Id":"id","Name":"` + name + `","Image":"sha256:image","ImageName":"image","HostConfig":{},` +
				`"Mounts":[{"Type":"volume","Name":"workspace","Source":"/volume","Destination":"/workspace","RW":true}],` +
				`"Config":{"Image":"image","Cmd":["sleep","infinity"],"Labels":{"dev.mj.managed":"true","dev.mj.session":"resized-session"}},` +
				`"State":{"Running":true,"Status":"running"}}]`)}, nil
		case "verify control-state transfer support":
			return core.CommandOutput{Stdout: []byte("--one-file-system --unlink-first --strip-components --no-recursion --occurrence")}, nil
		case "inspect selected upgrade image":
			return core.CommandOutput{Stdout: []byte("sha256:image\n")}, nil
		}
		return core.CommandOutput{}, fmt.Errorf("the SSH host of this test does not answer %q", command.Purpose)
	}}
	t.Run("clear unconfirmed resize on unlimited target", func(t *testing.T) {
		live := session
		live.State = core.SessionStateRunning
		recorded := runtime
		recorded.ContainerSettings = &core.ContainerSettings{
			UnconfirmedResize: &core.SessionResourceAllocationContainer{Cpus: 3, MemoryBytes: 8 << 30},
		}
		live.TargetRuntime = &recorded
		controller := Controller{Config: config, State: core.NewStateState()}
		controller.State.EnvironmentOwners.Insert(live.ID, live.ID)
		controller.State.Sessions.Insert(live.ID, live)
		_, replace, err := controller.PlanContainerSettingsReplacement(live.ID, "op", &core.ContainerSettingsChange{}, executor, nil)
		requireNoError(t, err)
		if !replace {
			t.Fatal("clearing a possibly applied limit requires replacing the container")
		}
	})
	// The replacement relaunches the current profile in the retained runtime,
	// and the planner refuses it when that profile cannot log in there: its
	// key is set in neither the retained runtime nor the host.
	t.Setenv("RESIZE_KEY", "")
	keylessHome := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(keylessHome, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'RESIZE_KEY'\n"), 0o600))
	config.Profiles["keyless"] = core.NewHarnessProfile(core.HarnessKindCodex, keylessHome)
	prepare := func(source core.SessionRecord, selection core.MoveSelection, holds AccountHolds) (core.MovePreparation, error) {
		t.Helper()
		requireNoError(t, store.SaveSession(&source))
		controller := Controller{Config: config, State: core.NewStateState()}
		controller.State.EnvironmentOwners.Insert(source.ID, source.ID)
		controller.State.Sessions.Insert(source.ID, source)
		return controller.PrepareMoveSessionControlled(t.Context(), catalog, selection, executor, nil, holds)
	}
	resize := core.MoveSelection{
		SessionID:          session.ID,
		ResourceAllocation: core.SessionResourceAllocationContainer{Cpus: 3, MemoryBytes: 8 << 30},
		SkipKeepPaths:      []string{},
	}
	holds := AccountHolds(func(id string) (l10n.Message, bool) {
		return l10n.Msg("%s", "verification required"), id == "source"
	})
	checkMixedRefusal := func(err error) {
		t.Helper()
		refusal, _ := core.RefusalOf(err)
		if code, _ := refusal.Code(); code != "container-settings-with-profile-move" {
			t.Errorf("%s session should refuse combined resize and profile or policy change, got %v", session.State, err)
		}
	}
	for _, state := range []core.SessionState{core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateParked} {
		session.State = state
		small := resize
		small.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 1, MemoryBytes: 4 << 30}
		if _, err := prepare(session, small, nil); err == nil {
			t.Errorf("%s Move offered an undersized resize", state)
		} else if refusal, ok := core.RefusalOf(err); !ok {
			t.Errorf("%s expected a size refusal, got %v", state, err)
		} else if code, _ := refusal.Code(); code != "container-size-too-small" {
			t.Errorf("%s unexpected resize refusal: %v", state, err)
		}
		for _, profile := range []string{"source", "keyless"} {
			session.LastProfile = profile
			selection := resize
			selection.ProfileID = &profile
			prepared, err := prepare(session, selection, holds)
			if err != nil {
				t.Errorf("%s size-only Move with %s: %s", state, profile, alternateErrorText(err))
				continue
			}
			if !prepared.ContainerResize || prepared.ContainerUpgrade != nil || prepared.StopsSubagents || prepared.RoutePreview != nil ||
				prepared.Active || len(prepared.QueuedCommands) != 0 || prepared.SuspendPreflight != nil ||
				prepared.SuspendPreflightFailure != nil || prepared.Conversion != nil {
				t.Errorf("%s size-only Move with %s would disrupt the session: %+v", state, profile, prepared)
			}
		}

		session.LastProfile = "source"
		other := "other"
		mixed := resize
		mixed.ProfileID = &other
		prepared, err := prepare(session, mixed, nil)
		if state == core.SessionStateParked {
			requireNoError(t, err)
			if prepared.ContainerResize || prepared.ContainerUpgrade != nil || prepared.InPlace {
				t.Errorf("parked profile change should move without waking the old profile: %+v", prepared)
			}
		} else {
			checkMixedRefusal(err)
		}
	}
	session.State = core.SessionStateRunning
	mixed := resize
	mixed.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	_, err = prepare(session, mixed, nil)
	checkMixedRefusal(err)

	// An earlier resize could still land, so these changes require replacement.
	runtime.ContainerSettings.UnconfirmedResize = &core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	_, err = prepare(session, resize, holds)
	if want := holds.Refusal(session.LastProfile).Error(); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("replacement with held profile: %v, want %q", err, want)
	}
	session.LastProfile = "keyless"
	_, err = prepare(session, resize, nil)
	if err == nil || !strings.Contains(err.Error(), "The variable named by `env_key`") || strings.Contains(err.Error(), "RESIZE_KEY") {
		t.Errorf("replacement with a profile that cannot log in at the retained runtime: %v", err)
	}
}

// A sub-agent in its parent's container moves only in place, so a Move that
// names no size or directories keeps that environment, whatever Container
// Settings saved on the sub-agent's record for a later container (#3066).
// The saved settings stay out of the sealed selection, so accepting the Move
// leaves them saved. A request that names a different environment is still
// refused, and the draw of the Move's account and capacity admission decide
// the same environment as preparation.
func TestASubagentMoveWithoutSettingsKeepsItsEnvironment(t *testing.T) {
	if !taInChild(t, "MJ_SUBAGENT_KEEPS_ENVIRONMENT_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	home := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o600))
	config.Profiles["source"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	template := core.TargetTemplateSshDocker{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: containerTarget("image", core.ImagePullPolicyAuto)}
	config.Targets["docker"] = template
	config.Targets["bare"] = lifecycleDSSHBareTemplate("builder", "agent")
	parent := store.CheckpointTestSession("keeps-parent")
	requireNoError(t, store.SaveSession(&parent))
	applied := core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	appliedMounts := []core.AdditionalMount{{Source: "/applied", Destination: "/applied", Access: core.MountAccessRo}}
	savedSize := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	savedMounts := []core.AdditionalMount{{Source: "/saved", Destination: "/saved", Access: core.MountAccessRo}}
	other := core.SessionResourceAllocationContainer{Cpus: 6, MemoryBytes: 12 << 30}
	otherMounts := []core.AdditionalMount{{Source: "/other", Destination: "/other", Access: core.MountAccessRo}}
	profile := "source"
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, fmt.Errorf("an in-place Move of a sub-agent runs no command, but ran %q", command.Purpose)
	}}
	cases := []struct {
		name        string
		bare        bool
		savedSize   core.SessionResourceAllocation
		appliedSize core.SessionResourceAllocation
		size        core.SessionResourceAllocation
		mounts      *[]core.AdditionalMount
		clear       bool
		refusal     string
	}{
		{name: "nothing named", appliedSize: applied},
		{name: "nothing named, applied size unknown", appliedSize: nil},
		// A bare environment has no size or directories, and the saved ones
		// are not its to drop.
		{name: "nothing named on a bare target", bare: true},
		// A bare target refuses an inherited EC2 size, but a sub-agent
		// inherits none.
		{name: "nothing named on a bare target, saved EC2 size", bare: true,
			savedSize: core.SessionResourceAllocationAwsEc2{InstanceType: "m7i.xlarge", Vcpus: 4, MemoryBytes: 16 << 30}},
		{name: "the applied settings named", appliedSize: applied, size: applied, mounts: &appliedMounts},
		{name: "the saved size named", appliedSize: applied, size: savedSize, refusal: "resource allocation changed"},
		{name: "another size named", appliedSize: applied, size: other, refusal: "resource allocation changed"},
		{name: "other directories named", appliedSize: applied, mounts: &otherMounts, refusal: "attached mounts changed"},
		{name: "size cleared, applied size unknown", appliedSize: nil, clear: true, refusal: "resource allocation changed"},
	}
	var relation core.SubagentRecord
	requireNoError(t, json.Unmarshal(taSubagentJSON("keeps-child", parent.ID, "keeps", "keeps", parent.CreatedAt), &relation))
	for i, tc := range cases {
		session := store.CheckpointTestSession("keeps-child")
		session.HarnessKind = core.HarnessKindCodex
		session.LastProfile = profile
		session.State = core.SessionStateRunning
		target := "docker"
		session.Target = core.TargetLocatorSshDocker{Host: "builder", ContainerID: "parent-container", BorrowedFrom: &parent.ID}
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		runtime.ContainerSettings = &core.ContainerSettings{AdditionalMounts: appliedMounts, ResourceAllocation: tc.appliedSize}
		environmentMounts := appliedMounts
		if tc.bare {
			target = "bare"
			session.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: ".local/share/hel/workspaces/" + session.ID}
			runtime = core.TargetRuntimeSettingsFromTemplate(config.Targets[target])
			environmentMounts = nil
		}
		session.TargetTemplateID = target
		session.TargetRuntime = &runtime
		session.ResourceAllocation = savedSize
		if tc.savedSize != nil {
			session.ResourceAllocation = tc.savedSize
		}
		session.AdditionalMounts = savedMounts
		session.Subagents = nil
		session.OracleChoice = nil
		if i == 0 {
			requireNoError(t, store.SaveSubagentSession(&session, &relation))
		} else {
			requireNoError(t, store.SaveSession(&session))
		}
		controller := Controller{Config: config, State: core.NewStateState()}
		controller.State.Sessions.Insert(parent.ID, parent)
		controller.State.Sessions.Insert(session.ID, session)
		controller.State.EnvironmentOwners.Insert(parent.ID, parent.ID)
		controller.State.EnvironmentOwners.Insert(session.ID, parent.ID)
		controller.State.Subagents.Insert(session.ID, core.SubagentMetadataFrom(&relation))
		selection := core.MoveSelection{
			SessionID:               session.ID,
			ProfileID:               &profile,
			ResourceAllocation:      tc.size,
			AdditionalMounts:        tc.mounts,
			ClearResourceAllocation: tc.clear,
			SkipKeepPaths:           []string{},
		}
		prepared, err := controller.PrepareMoveSessionControlled(t.Context(), catalog, selection, executor, nil, nil)
		if tc.refusal != "" {
			if err == nil || !strings.Contains(taOuterMessage(err), "sub-agent sessions can only move in place on their current target: "+tc.refusal) {
				t.Errorf("%s: got %v, want the refusal %q", tc.name, err, tc.refusal)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %s", tc.name, alternateErrorText(err))
			continue
		}
		if !prepared.InPlace {
			t.Errorf("%s: the sub-agent did not move in place", tc.name)
		}
		if tc.size == nil && tc.mounts == nil && (prepared.Selection.ResourceAllocation != nil || prepared.Selection.AdditionalMounts != nil || prepared.Selection.ClearResourceAllocation) {
			t.Errorf("%s: the sealed selection names settings that accepting it would save: %+v", tc.name, prepared.Selection)
		}
		if prepared.DroppedSettings != "" {
			t.Errorf("%s: the Move says it drops saved settings: %s", tc.name, prepared.DroppedSettings)
		}
		// A retained Move shows its destination from what acceptance
		// captured, so recovery shows the environment a retry keeps.
		accepted := core.MoveOperation{Selection: prepared.Selection}
		accepted.CaptureContainerSettings(&session, controller.State.MoveInheritedSettings(&session))
		environment := core.AppliedContainerSettingsOf(&session)
		if destination := accepted.DestinationContainerSettings(); !reflect.DeepEqual(destination.ResourceAllocation, environment.ResourceAllocation) || !slices.Equal(destination.AdditionalMounts, environment.AdditionalMounts) {
			t.Errorf("%s: recovery would show the destination %v with %v", tc.name, destination.ResourceAllocation, destination.AdditionalMounts)
		}
		if tc.size == nil && tc.mounts == nil {
			requireNoError(t, store.AcceptUnchangedMove(prepared.OperationID, &prepared.Selection, nil))
			accepted, err := store.LoadSessionRecord(session.ID)
			requireNoError(t, err)
			if !reflect.DeepEqual(accepted.ResourceAllocation, session.ResourceAllocation) || !slices.Equal(accepted.AdditionalMounts, savedMounts) {
				t.Errorf("%s: accepting the Move changed the saved settings to %v and %v", tc.name, accepted.ResourceAllocation, accepted.AdditionalMounts)
			}
		}
		draw := selection
		draw.TargetTemplateID = &target
		resolved, err := controller.ResolveMoveEnvironment(&session, draw, nil, nil)
		requireNoError(t, err)
		if !resolved.InPlace || !slices.Equal(resolved.Mounts, environmentMounts) {
			t.Errorf("%s: the draw decided in place %v with directories %v", tc.name, resolved.InPlace, resolved.Mounts)
		}
		admitted, err := MoveInPlaceForRecord(&controller.State, &session, &prepared.Selection, controller.Config.Targets, nil)
		requireNoError(t, err)
		if !admitted {
			t.Errorf("%s: capacity admission decided a new environment", tc.name)
		}
	}
}

// The Resume wizard says that a session starts without its saved directories on
// a bare target, not that it loses them. That holds only while accepting a
// Resume without a list leaves the stored ones alone.
func TestAcceptingAResumeWithoutAListKeepsTheSavedDirectories(t *testing.T) {
	if !taInChild(t, "MJ_RESUME_KEEPS_MOUNTS_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	session := store.CheckpointTestSession("resume-keeps-mounts")
	session.State = core.SessionStateStopped
	saved := []core.AdditionalMount{{Source: "/old", Destination: "/old", Access: core.MountAccessRo}}
	session.AdditionalMounts = saved
	requireNoError(t, store.SaveSession(&session))
	session.State = core.SessionStateProvisioning
	session.AdditionalMounts = []core.AdditionalMount{}
	requireNoError(t, store.AcceptResumedSession(&session, &store.SessionResumeOptions{}))
	accepted, err := store.LoadSessionRecord(session.ID)
	requireNoError(t, err)
	if !reflect.DeepEqual(accepted.AdditionalMounts, saved) {
		t.Fatalf("saved directories = %v, want %v", accepted.AdditionalMounts, saved)
	}
}

// A cross-target Move that clears its size takes the destination's
// default, clamped to the destination host's published totals (the
// limits the daemon passes in). When those totals are below the launch
// minimum, preparation must refuse with the minimum-size error a new
// launch gets, instead of sealing a size nobody can run.
func TestMoveClearingSizeOntoBelowMinimumHostIsRefused(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_MINIMUM_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	dir := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, dir)
	config.Targets["bare"] = core.TargetTemplateLocalBare{}
	config.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: containerTarget("ghcr.io/example/dev:latest", core.ImagePullPolicyAuto),
	}
	session := store.CheckpointTestSession("clear-size")
	session.State = core.SessionStateRunning
	session.LastProfile = "codex"
	session.TargetTemplateID = "bare"
	session.ProjectDirectory = &dir
	session.ResourceAllocation = core.SessionResourceAllocationContainer{
		Cpus:        4,
		MemoryBytes: 8 * 1024 * 1024 * 1024,
	}
	requireNoError(t, store.SaveSession(&session))
	controller := Controller{Config: config, State: core.NewStateState()}
	controller.State.EnvironmentOwners.Insert(session.ID, session.ID)
	controller.State.Sessions.Insert(session.ID, session)
	podman := "podman"
	selection := core.MoveSelection{
		SessionID:               session.ID,
		TargetTemplateID:        &podman,
		ClearResourceAllocation: true,
		SkipKeepPaths:           []string{},
	}
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	for _, limits := range []struct {
		size *core.HostContainerSize
		want string
	}{
		{&core.HostContainerSize{Cpus: 1, MemoryBytes: 8 * 1024 * 1024 * 1024}, "need at least 2 CPUs"},
		{&core.HostContainerSize{Cpus: 8, MemoryBytes: 3 * 1024 * 1024 * 1024}, "need at least 4 GiB of RAM"},
	} {
		lookup := func(string) (*core.HostContainerSize, error) { return limits.size, nil }
		_, err := controller.PrepareMoveSessionControlled(context.Background(), catalog, selection, core.ProcessExecutor{}, lookup, nil)
		requireUnusableRefusal(t, err, limits.want)
	}
}

// A session on a bare target can keep a size and directories for a later
// container. They are not part of what runs there, so a Move that stays on the
// target stays in place. A Move to a container still takes them over. A
// sub-agent inherits the bare environment it runs in, which has nothing to
// drop, so its saved settings stay saved (#3066).
func TestMoveOnABareTargetIgnoresTheSavedContainerSettings(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !taInChild(t, "MJ_BARE_SAVED_SETTINGS_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	dir := t.TempDir()
	store.TestGit(dir, []string{"init", "-q"})
	store.TestGit(dir, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "--allow-empty", "-m", "initial"})
	config := core.DefaultConfig()
	home := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o600))
	config.Profiles["source"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	config.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	config.Targets["bare"] = core.TargetTemplateLocalBare{}
	config.Bundles["project"] = store.LocalBundle(dir)
	size := core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	mounts := []core.AdditionalMount{{Source: dir, Destination: "/attached", Access: core.MountAccessRo}}
	parent := store.CheckpointTestSession("parent")
	requireNoError(t, store.SaveSession(&parent))
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	bare, container, other := "bare", "podman", "other"
	for name, change := range map[string]func(*core.SessionRecord){
		"nothing":     func(*core.SessionRecord) {},
		"size":        func(session *core.SessionRecord) { session.ResourceAllocation = size },
		"directories": func(session *core.SessionRecord) { session.AdditionalMounts = mounts },
		"both":        func(session *core.SessionRecord) { session.ResourceAllocation, session.AdditionalMounts = size, mounts },
		"ec2": func(session *core.SessionRecord) {
			session.ResourceAllocation = core.SessionResourceAllocationAwsEc2{InstanceType: "m7i.xlarge", Vcpus: 4, MemoryBytes: 16 << 30}
		},
	} {
		for _, child := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/child=%t", name, child), func(t *testing.T) {
				session := store.CheckpointTestSession(fmt.Sprintf("bare-%s-%t", name, child))
				session.State = core.SessionStateRunning
				session.HarnessKind = core.HarnessKindCodex
				session.LastProfile = "source"
				session.TargetTemplateID = "bare"
				session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dir, "worker", session.ID)}
				session.ProjectDirectory = &dir
				change(&session)
				requireNoError(t, store.SaveSession(&session))
				controller := Controller{Config: config, State: core.NewStateState()}
				controller.State.EnvironmentOwners.Insert(session.ID, session.ID)
				controller.State.Sessions.Insert(session.ID, session)
				if child {
					var relation core.SubagentRecord
					requireNoError(t, json.Unmarshal(taSubagentJSON(session.ID, "parent", session.ID, session.ID, session.CreatedAt), &relation))
					requireNoError(t, store.SaveSubagentSession(&session, &relation))
					controller.State.Subagents.Insert(session.ID, core.SubagentMetadataFrom(&relation))
				}
				prepare := func(selection core.MoveSelection) core.MovePreparation {
					t.Helper()
					selection.SessionID, selection.ProfileID, selection.SkipKeepPaths = session.ID, &other, []string{}
					preparation, err := controller.PrepareMoveSessionControlled(context.Background(), catalog, selection, core.ProcessExecutor{}, nil, nil)
					if err != nil {
						t.Fatal(alternateErrorText(err))
					}
					return preparation
				}
				want := map[string]string{
					"nothing":     "",
					"size":        "This Move drops this session's saved size, which doesn't apply on a bare target.",
					"directories": "This Move drops this session's attached directories " + dir + ", which don't apply on a bare target.",
					"both":        "This Move drops this session's saved size and attached directories " + dir + ", which don't apply on a bare target.",
					"ec2":         "This Move drops this session's saved size, which doesn't apply on a bare target.",
				}[name]
				if child {
					want = ""
				}
				clear := core.MoveSelection{TargetTemplateID: &bare, ClearResourceAllocation: true}
				selections := []core.MoveSelection{{}, clear, {AdditionalMounts: &[]core.AdditionalMount{}}}
				// A bare target refuses an inherited EC2 size, so only a
				// Move that clears it reaches the target.
				if name == "ec2" && !child {
					selections = []core.MoveSelection{clear}
				}
				for _, selection := range selections {
					first := prepare(selection)
					if first.DroppedSettings != want {
						t.Fatalf("preview for %+v = %q, want %q", selection, first.DroppedSettings, want)
					}
					if !first.InPlace {
						t.Fatalf("a Move with %+v leaves the target", selection)
					}
				}
				first := prepare(selections[0])
				retained := core.MoveOperation{
					OperationID: first.OperationID, Selection: first.Selection, AcceptedPreparation: &first,
					SourceTarget: session.Target, SourceProfileID: session.LastProfile, SourceTargetTemplateID: session.TargetTemplateID,
					InPlace: true, Phase: core.MovePhaseFailed, Queue: core.ResumeQueueDispositionDiscard,
					InPlaceState: core.InPlaceMoveState{Kind: core.InPlaceMoveStateHoldingDispatch, ExpectedStoreID: "source"},
				}
				requireNoError(t, store.SaveMoveOperation(&retained))
				if retry := prepare(first.Selection); retry.DroppedSettings != first.DroppedSettings {
					t.Fatalf("sealed preview changed to %q", retry.DroppedSettings)
				}
				if child {
					return
				}
				operation := core.MoveOperation{Selection: core.MoveSelection{TargetTemplateID: &container}}
				operation.CaptureContainerSettings(&session, controller.State.MoveInheritedSettings(&session))
				if operation.SourceResourceAllocation != nil || len(operation.SourceAdditionalMounts) != 0 {
					t.Fatalf("the bare source is recorded with %v and %v", operation.SourceResourceAllocation, operation.SourceAdditionalMounts)
				}
				destination := operation.DestinationContainerSettings()
				if destination.ResourceAllocation != session.ResourceAllocation || !slices.Equal(destination.AdditionalMounts, session.AdditionalMounts) {
					t.Fatalf("the container gets %+v", destination)
				}
			})
		}
	}
}

func TestPreparingCrossHarnessMoveWithoutUtilityProfilesSucceeds(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !taInChild(t, "MJ_MOVE_NO_UTILITY_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	dir := t.TempDir()
	checkout := filepath.Join(dir, "checkout")
	sourceHome := filepath.Join(dir, "source-home")
	destinationHome := filepath.Join(dir, "destination-home")
	for _, path := range []string{checkout, sourceHome, destinationHome} {
		requireNoError(t, os.MkdirAll(path, 0o777))
	}

	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{}
	config.Profiles["source"] = core.NewHarnessProfile(core.HarnessKindClaude, sourceHome)
	config.Profiles["destination"] = core.NewHarnessProfile(core.HarnessKindOpenCode, destinationHome)
	config.Profiles["kimi"] = core.NewHarnessProfile(core.HarnessKindKimi, destinationHome)
	config.Targets["local-bare"] = core.TargetTemplateLocalBare{}

	session := store.CheckpointTestSession("sess-no-utility")
	session.HarnessKind = core.HarnessKindClaude
	session.State = core.SessionStateRunning
	session.LastProfile = "source"
	session.TargetTemplateID = "local-bare"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dir, "worker", session.ID)}
	session.ProjectDirectory = &checkout
	requireNoError(t, store.SaveSession(&session))

	controller := Controller{Config: config, State: core.NewStateState()}
	controller.State.Sessions.Insert(session.ID, session)
	controller.State.EnvironmentOwners.Insert(session.ID, session.ID)

	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	executor := core.ProcessExecutor{}
	destination := "destination"
	selection := core.MoveSelection{
		Consent:                 core.SuspendConsent{},
		SkipKeepPaths:           []string{},
		ClearResourceAllocation: false,
		SessionID:               session.ID,
		ProfileID:               &destination,
		TargetTemplateID:        nil,
		AdditionalMounts:        nil,
		ResourceAllocation:      nil,
		Subagents:               nil,

		OracleChoice: nil,
	}
	preparation, err := controller.PrepareMoveSessionControlled(ctx, catalog, selection, executor, nil, nil)
	requireNoError(t, err)
	if !preparation.CrossHarness {
		t.Fatal("the preparation is not cross-harness")
	}
	if !preparation.InPlace {
		t.Fatal("the preparation is not in place")
	}
	savedPolicy := &core.SubagentPolicy{
		Mode:            core.SubagentPolicyMjolnir,
		Straightforward: &core.SubagentChoice{Model: "destination-model"},
		Subtle:          &core.SubagentChoice{Model: "destination-model"},
	}
	controller.State.Sessions.GetMut(selection.SessionID).Subagents = savedPolicy
	controller.Config.Subagents.Straightforward = []core.SubagentChoice{{Model: "destination-model"}}
	for _, orchestrators := range []bool{false, true} {
		requestedPolicy := &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: orchestrators}
		requested := selection
		requested.Subagents = requestedPolicy
		requested.InheritWorkerChoices = true
		if !orchestrators {
			requested.OracleChoice = &core.SubagentChoice{Model: "destination-model"}
		}
		prepared, err := controller.PrepareMoveSessionControlled(ctx, catalog, requested, executor, nil, nil)
		requireNoError(t, err)
		expected := *savedPolicy
		expected.Orchestrators = orchestrators
		if !reflect.DeepEqual(prepared.Selection.Subagents, &expected) || requestedPolicy.Straightforward != nil || requestedPolicy.Subtle != nil || !reflect.DeepEqual(controller.State.Sessions.Index(selection.SessionID).Subagents, savedPolicy) {
			t.Fatalf("inherited policy=%+v request=%+v source=%+v", prepared.Selection.Subagents, requestedPolicy, controller.State.Sessions.Index(selection.SessionID).Subagents)
		}
		if prepared.Selection.InheritWorkerChoices {
			t.Fatal("inheritance intent leaked into the prepared selection")
		}
		reprepared, err := controller.PrepareMoveSessionControlled(ctx, catalog, prepared.Selection, executor, nil, nil)
		requireNoError(t, err)
		if !reflect.DeepEqual(reprepared.Selection.Subagents, &expected) || reprepared.Selection.InheritWorkerChoices {
			t.Fatalf("re-prepared policy = %+v", reprepared.Selection.Subagents)
		}
		if !orchestrators {
			changed := *savedPolicy
			changed.Orchestrators = true
			controller.State.Sessions.GetMut(selection.SessionID).Subagents = &changed
			rechecked, err := controller.PrepareMoveSessionControlled(ctx, catalog, prepared.Selection, executor, nil, nil)
			requireNoError(t, err)
			if rechecked.Fingerprint == prepared.Fingerprint {
				t.Fatal("source policy change did not invalidate the prepared Move")
			}
			controller.State.Sessions.GetMut(selection.SessionID).Subagents = savedPolicy
		}
	}
	plain := selection
	plain.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	plainPrepared, err := controller.PrepareMoveSessionControlled(ctx, catalog, plain, executor, nil, nil)
	requireNoError(t, err)
	if !reflect.DeepEqual(plainPrepared.Selection.Subagents, plain.Subagents) {
		t.Fatalf("plain Mjolnir request inherited choices: %+v", plainPrepared.Selection.Subagents)
	}
	for _, orchestrators := range []bool{false, true} {
		reset := selection
		reset.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: orchestrators}
		reset.OracleChoice = &core.SubagentChoice{Model: "destination-model"}
		prepared, err := controller.PrepareMoveSessionControlled(ctx, catalog, reset, executor, nil, nil)
		requireNoError(t, err)
		if !reflect.DeepEqual(prepared.Selection.Subagents, reset.Subagents) {
			t.Fatalf("explicit reset inherited worker choices: %+v", prepared.Selection.Subagents)
		}
	}
	// A different oracle is validated even if the delegation policy and harness stay the same.
	oracleMove := selection
	sourceProfile := "source"
	oracleMove.ProfileID = &sourceProfile
	oracleMove.OracleChoice = &core.SubagentChoice{Model: "unavailable-model"}
	if _, err := controller.PrepareMoveSessionControlled(ctx, catalog, oracleMove, executor, nil, nil); err == nil {
		t.Fatal("same-policy Move accepted an unavailable oracle")
	}
	controller.State.Sessions.GetMut(selection.SessionID).OracleChoice = oracleMove.OracleChoice
	if _, err := controller.PrepareMoveSessionControlled(ctx, catalog, oracleMove, executor, nil, nil); err == nil || !strings.Contains(err.Error(), "[subagents.oracle]") {
		t.Fatalf("explicitly reselecting an unavailable oracle: %v", err)
	}
	controller.State.Sessions.GetMut(selection.SessionID).OracleChoice = nil
	kimi := "kimi"
	unsupported := selection
	unsupported.ProfileID = &kimi
	unsupported.Subagents = savedPolicy
	unsupported.OracleChoice = &core.SubagentChoice{Model: "destination-model"}
	if _, err := controller.PrepareMoveSessionControlled(ctx, catalog, unsupported, executor, nil, nil); err == nil || !strings.Contains(err.Error(), "Mjolnir sub-agents need") {
		t.Fatalf("unsupported explicit delegation: %v", err)
	}
	// An unmodified Move can retain a historical incompatible policy.
	unsupported.Subagents = nil
	unsupported.OracleChoice = nil
	_, err = controller.PrepareMoveSessionControlled(ctx, catalog, unsupported, executor, nil, nil)
	requireNoError(t, err)
	current := controller.State.Sessions.GetMut(selection.SessionID)
	current.HarnessKind = core.HarnessKindKimi
	current.LastProfile = kimi
	current.OracleChoice = &core.SubagentChoice{Model: "destination-model"}
	for _, explicit := range []string{"policy", "oracle"} {
		requested := unsupported
		if explicit == "policy" {
			requested.Subagents = savedPolicy
		} else {
			requested.OracleChoice = current.OracleChoice
		}
		if _, err := controller.PrepareMoveSessionControlled(ctx, catalog, requested, executor, nil, nil); err == nil || !strings.Contains(err.Error(), "Mjolnir sub-agents need") {
			t.Fatalf("unsupported unchanged %s: %v", explicit, err)
		}
	}
	for _, mode := range []core.SubagentPolicyMode{core.SubagentPolicyNative, core.SubagentPolicyNone} {
		requested := unsupported
		requested.Subagents = &core.SubagentPolicy{Mode: mode}
		requested.OracleChoice = current.OracleChoice
		if _, err := controller.PrepareMoveSessionControlled(ctx, catalog, requested, executor, nil, nil); err != nil {
			t.Fatalf("dormant oracle with %s: %v", mode, err)
		}
	}
	current.HarnessKind = core.HarnessKindClaude
	current.LastProfile = "source"
	current.OracleChoice = nil
	controller.State.Sessions.GetMut(selection.SessionID).Subagents = nil
	none := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	choice := core.SubagentChoice{Model: "advisor"}
	// A stored dormant choice is not an explicit override in this Move.
	sessionRecord := controller.State.Sessions.GetMut(selection.SessionID)
	sessionRecord.Subagents = &none
	sessionRecord.OracleChoice = &choice
	_, err = controller.PrepareMoveSessionControlled(ctx, catalog, selection, executor, nil, nil)
	requireNoError(t, err)
	activate := selection
	activate.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	if _, err := controller.PrepareMoveSessionControlled(ctx, catalog, activate, executor, nil, nil); err == nil {
		t.Fatal("Move activated an unavailable dormant oracle")
	}
	activate.InheritWorkerChoices = true
	controller.State.Sessions.GetMut(selection.SessionID).OracleChoice = nil
	activated, err := controller.PrepareMoveSessionControlled(ctx, catalog, activate, executor, nil, nil)
	requireNoError(t, err)
	if activated.Selection.InheritWorkerChoices {
		t.Fatal("inheritance intent leaked when the source has no Mjolnir policy")
	}
	sessionRecord.Subagents = nil
	sessionRecord.OracleChoice = nil
	var relation core.SubagentRecord
	requireNoError(t, json.Unmarshal(taSubagentJSON(session.ID, "parent", "move child", "move-child", session.CreatedAt), &relation))
	parent := store.CheckpointTestSession("parent")
	requireNoError(t, store.SaveSession(&parent))
	requireNoError(t, store.SaveSubagentSession(&session, &relation))
	controller.State.Subagents.Insert(session.ID, core.SubagentMetadataFrom(&relation))
	for _, state := range []core.SessionState{core.SessionStateRunning, core.SessionStateParked} {
		controller.State.Sessions.GetMut(session.ID).State = state
		selection := preparation.Selection
		prepared, err := controller.PrepareMoveSessionControlled(ctx, catalog, selection, executor, nil, nil)
		requireNoError(t, err)
		if !prepared.InPlace {
			t.Fatalf("a sub-agent in state %v must move in place", state)
		}
		selection.OracleChoice = &core.SubagentChoice{Model: "other"}
		_, err = controller.PrepareMoveSessionControlled(ctx, catalog, selection, executor, nil, nil)
		if err == nil || !strings.Contains(taOuterMessage(err), "cannot change delegation or oracle") {
			t.Fatalf("a sub-agent changed its oracle choice: %v", err)
		}

	}

	other, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman"}`))
	requireNoError(t, err)
	controller.Config.Targets["other-target"] = other
	for change, obstacle := range []string{
		"target changed",
		"attached mounts changed",
		"resource allocation changed",
	} {
		selection := preparation.Selection
		switch change {
		case 0:
			otherTarget := "other-target"
			selection.TargetTemplateID = &otherTarget
		case 1:
			mounts := []core.AdditionalMount{{
				Source:      dir,
				Destination: "/attached",
				Access:      core.MountAccessRo,
			}}
			selection.AdditionalMounts = &mounts
		default:
			selection.ResourceAllocation = core.SessionResourceAllocationContainer{
				Cpus:        2,
				MemoryBytes: 1024 * 1024 * 1024,
			}
		}
		_, err := controller.PrepareMoveSessionControlled(ctx, catalog, selection, executor, nil, nil)
		if err == nil {
			t.Fatalf("%s: the change was accepted", obstacle)
		}
		if !strings.Contains(taOuterMessage(err), obstacle) {
			t.Fatalf("%s", alternateErrorText(err))
		}
	}

	controller.Config.Targets["local-bare-yolo"] = core.TargetTemplateLocalBare{}
	aliasSelection := preparation.Selection
	alias := "local-bare-yolo"
	aliasSelection.TargetTemplateID = &alias
	_, err = controller.PrepareMoveSessionControlled(ctx, catalog, aliasSelection, executor, nil, nil)
	if err == nil {
		t.Fatal("a sub-agent moved to another target template")
	}
	if !strings.Contains(taOuterMessage(err), "sub-agent sessions can only move in place on their current target: target changed") {
		t.Fatalf("%s", alternateErrorText(err))
	}

	reviewer := relation
	reviewer.Kind = core.SubagentKindReviewer
	launch, err := controller.ReviewerLaunchConfig(session.ID, "source", 0, []core.ReviewMcpServer{})
	requireNoError(t, err)
	reviewer.ReviewerLaunch = &launch
	taUpdateSubagentRecord(t, session.ID, &reviewer)
	_, err = controller.PrepareMoveSessionControlled(ctx, catalog, preparation.Selection, executor, nil, nil)
	if err == nil {
		t.Fatal("a reviewer moved to a different harness")
	}
	if !strings.Contains(taOuterMessage(err), "reviewer sessions cannot move to a different harness") {
		t.Fatalf("%s", alternateErrorText(err))
	}
	sameHarness := preparation.Selection
	source := "source"
	sameHarness.ProfileID = &source
	prepared, err := controller.PrepareMoveSessionControlled(ctx, catalog, sameHarness, executor, nil, nil)
	requireNoError(t, err)
	if !prepared.InPlace {
		t.Fatal("a reviewer's same-harness profile switch must move in place")
	}

	orchestrator := relation
	orchestrator.Orchestrator = true
	taUpdateSubagentRecord(t, session.ID, &orchestrator)
	controller.State.Subagents.Insert(session.ID, core.SubagentMetadataFrom(&orchestrator))
	controller.State.EnvironmentOwners.Insert(session.ID, session.ID)
	controller.State.Sessions.GetMut(session.ID).Subagents = &core.SubagentPolicy{
		Mode:          core.SubagentPolicyMjolnir,
		Orchestrators: true,
		Straightforward: &core.SubagentChoice{
			Model:  "destination-model",
			Effort: nil,
		},
		Subtle: nil,
	}
	prepared, err = controller.PrepareMoveSessionControlled(ctx, catalog, preparation.Selection, executor, nil, nil)
	requireNoError(t, err)
	if !prepared.InPlace {
		t.Fatal("an orchestrator's cross-harness Move must stay in place")
	}

	for _, state := range []core.SessionState{core.SessionStateRunning, core.SessionStateParked} {
		controller.State.Sessions.GetMut(session.ID).State = state
		controller.State.EnvironmentOwners.Insert(session.ID, session.ID)
		cross := preparation.Selection
		otherTarget := "local-bare-yolo"
		cross.TargetTemplateID = &otherTarget
		_, err := controller.PrepareMoveSessionControlled(ctx, catalog, cross, executor, nil, nil)
		requireNoError(t, err)
		// A different target kind reaches normal destination validation too.
		otherTarget = "other-target"
		_, err = controller.PrepareMoveSessionControlled(ctx, catalog, cross, executor, nil, nil)
		if err == nil || !strings.Contains(taOuterMessage(err), "raw session has no accepted project bundle") {
			t.Fatalf("owning orchestrator in state %v did not reach destination validation: %v", state, err)
		}
		controller.State.Sessions.Insert(parent.ID, parent)
		controller.State.EnvironmentOwners.Insert(parent.ID, parent.ID)
		controller.State.EnvironmentOwners.Insert(session.ID, parent.ID)
		_, err = controller.PrepareMoveSessionControlled(ctx, catalog, cross, executor, nil, nil)
		if err == nil || !strings.Contains(taOuterMessage(err), "sub-agent sessions can only move in place on their current target: target changed") {
			t.Fatalf("borrowed orchestrator in state %v: got %v", state, err)
		}
	}
}

// taSubagentJSON is the relation record the Rust tests decode from `json!`.
func taSubagentJSON(childID string, parentID string, taskName string, requestKey string, createdAt string) []byte {
	encoded, err := json.Marshal(map[string]any{
		"child_session_id":  childID,
		"parent_session_id": parentID,
		"task_name":         taskName,
		"profile_id":        "source",
		"working_directory": "",
		"initial_prompt":    "work",
		"request_key":       requestKey,
		"created_at":        createdAt,
	})
	if err != nil {
		panic(err)
	}
	return encoded
}

// taUpdateSubagentRecord is the `UPDATE subagent_sessions SET record_json=?2
// WHERE child_session_id=?1` the Rust tests run through rusqlite.
func taUpdateSubagentRecord(t *testing.T, childID string, record *core.SubagentRecord) {
	t.Helper()
	encoded, err := core.SerdeJSON(record)
	requireNoError(t, err)
	connection, err := openTestStoreDB()
	requireNoError(t, err)
	_, err = connection.Exec("UPDATE subagent_sessions SET record_json=?2 WHERE child_session_id=?1", childID, string(encoded))
	requireNoError(t, err)
	requireNoError(t, connection.Close())
}

// Hard-won: #1631: retrying a partially started Move without --queue defaulted to Discard and was refused.
func TestRetryingPartiallyStartedMoveWithoutQueuePreservesOriginalChoice(t *testing.T) {
	if !taInChild(t, "MJ_RETRY_LOCKED_QUEUE_CHILD", FakeWorkerDispatcher()) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	dir := t.TempDir()
	sourceHome := filepath.Join(dir, "source-home")
	destHome := filepath.Join(dir, "dest-home")
	requireNoError(t, os.MkdirAll(sourceHome, 0o777))
	requireNoError(t, os.MkdirAll(destHome, 0o777))
	config := core.DefaultConfig()
	config.Profiles["source"] = core.NewHarnessProfile(core.HarnessKindClaude, sourceHome)
	config.Profiles["destination"] = core.NewHarnessProfile(core.HarnessKindClaude, destHome)
	config.Subagents.Straightforward = []core.SubagentChoice{{Model: "source-model"}}
	// An SSH bare target, not the local one: the Move is the subject, and a
	// Windows controller refuses a Move to or from its own machine (#1795).
	config.Targets["ssh-bare"] = lifecycleDSSHBareTemplate("builder", "agent")
	session := store.CheckpointTestSession("sess-locked-queue")
	session.HarnessKind = core.HarnessKindClaude
	session.State = core.SessionStateStopped
	session.LastProfile = "source"
	session.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Straightforward: &core.SubagentChoice{Model: "source-model"}}
	session.TargetTemplateID = "ssh-bare"
	session.Target = nil
	checkout := "/srv/project"
	session.ProjectDirectory = &checkout
	requireNoError(t, store.SaveSession(&session))
	controller := Controller{Config: config, State: core.NewStateState()}
	controller.State.Sessions.Insert(session.ID, session)

	controller.State.EnvironmentOwners.Insert(session.ID, session.ID)

	failed := SourceRecoveryOperation(&session)
	failed.Selection.TargetTemplateID = &session.TargetTemplateID
	// A retry keeps the accepted empty worker choices, not the source's pins.
	failed.Selection.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	failed.Selection.OracleChoice = &core.SubagentChoice{Model: "unavailable-model"}
	failed.Phase = core.MovePhaseFailed
	failed.Queue = core.ResumeQueueDispositionStart
	failed.QueueAdmissionStarted = true
	failed.QueueAdmissionFinished = false
	failed.SourceSnapshot = &core.MoveSourceSnapshot{
		ArchivePath:       filepath.Join(dir, "missing-snapshot.hel.zip"),
		Sha256:            strings.Repeat("a", 64),
		Manifest:          nil,
		QueuedPrompts:     []core.CanonicalQueuedPrompt{},
		Mailbox:           nil,
		UncertainSteering: nil,
	}
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	// The SSH host is a stand-in that answers what preparing the Move asks
	// about the project and the host, and nothing after: the Move stops
	// where it first needs the host, once it was accepted.
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "verify SSH connectivity", "validate bare SSH Git project":
			return core.CommandOutput{Status: 0}, nil
		case "detect target platform":
			return core.CommandOutput{Stdout: []byte("Linux x86_64\n")}, nil
		case "read current branch":
			return core.CommandOutput{Stdout: []byte("main\n")}, nil
		case "list Git remotes":
			return core.CommandOutput{Stdout: []byte("origin\n")}, nil
		case "read Git fetch URL", "read Git push URL":
			return core.CommandOutput{Stdout: []byte("https://example.invalid/project.git\n")}, nil
		}
		if strings.HasPrefix(command.Purpose, "read Git configuration key") {
			return core.CommandOutput{Status: 1}, nil
		}
		return core.CommandOutput{}, fmt.Errorf("the SSH host of this test does not answer %q", command.Purpose)
	}}
	admission := store.SessionAdmission(session.ID)

	// A retained source accepts its sealed oracle even when that model is no
	// longer offered, but a changed delegation policy needs fresh validation.
	retained := failed
	retained.QueueAdmissionStarted = false
	retained.RecoverySession = &session
	requireNoError(t, store.SaveMoveOperation(&retained))
	retainedSelection := retained.Selection
	retainedSelection.InheritWorkerChoices = true
	_, err = controller.PrepareMoveSessionControlled(ctx, catalog, retainedSelection, executor, nil, nil)
	requireNoError(t, err)
	changed := retained.Selection
	changed.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	if _, err := controller.PrepareMoveSessionControlled(ctx, catalog, changed, executor, nil, nil); err == nil {
		t.Fatal("changed retry delegation accepted an unavailable oracle")
	}

	// 1) Empty captured queue: explicit conflicting choice is still refused;
	//    omitted queue inherits the locked Start choice.
	requireNoError(t, store.SaveMoveOperation(&failed))
	retrySelection := failed.Selection
	retrySelection.InheritWorkerChoices = true
	preparation, err := controller.PrepareMoveSessionControlled(ctx, catalog, retrySelection, executor, nil, nil)
	requireNoError(t, err)
	if preparation.Selection.InheritWorkerChoices {
		t.Fatal("retry kept the preparation-only inheritance intent")
	}
	if preparation.Selection.OracleChoice == nil || preparation.Selection.OracleChoice.Model != "unavailable-model" {
		t.Fatalf("retry lost oracle choice: %+v", preparation.Selection.OracleChoice)
	}
	if preparation.Selection.Subagents.Straightforward != nil {
		t.Fatalf("retry inherited source workers: %+v", preparation.Selection.Subagents)
	}
	if len(preparation.QueuedCommands) != 0 {
		t.Fatalf("queued commands = %d, want none", len(preparation.QueuedCommands))
	}
	if preparation.LockedQueue == nil || *preparation.LockedQueue != core.ResumeQueueDispositionStart {
		t.Fatalf("locked queue = %v, want Start", preparation.LockedQueue)
	}

	var rejectedAccepted atomic.Bool
	discard := core.ResumeQueueDispositionDiscard
	_, mismatch := controller.MoveSessionManagedControlledWithAdmission(
		ctx,
		&admission,
		catalog,
		core.MoveSessionRequest{
			Preparation:             preparation,
			Queue:                   &discard,
			AcknowledgeInterruption: true,
		},
		nil,
		executor,
		&channels.Control,
		func() { rejectedAccepted.Store(true) },
		LifecycleWorker{},
		nil,
	)
	if mismatch == nil {
		t.Fatal("a conflicting queue choice on a locked retry must be refused")
	}
	if !strings.Contains(alternateErrorText(mismatch), "queued work may already have run") {
		t.Fatalf("%s", alternateErrorText(mismatch))
	}
	if rejectedAccepted.Load() {
		t.Fatal("a refused request must not publish acceptance")
	}

	var omittedAccepted atomic.Bool
	// Rust: `let _ = ...await;`: the Move's own outcome is not asserted here,
	// only that the request was accepted with the locked choice.
	_, _ = controller.MoveSessionManagedControlledWithAdmission(
		ctx,
		&admission,
		catalog,
		core.MoveSessionRequest{
			Preparation:             preparation,
			Queue:                   nil,
			AcknowledgeInterruption: true,
		},
		nil,
		executor,
		&channels.Control,
		func() {
			omittedAccepted.Store(true)
			stored, err := store.LoadMoveOperation(session.ID)
			if err != nil || stored == nil {
				t.Errorf("the accepted Move is not stored: %v, %v", stored, err)
				return
			}
			if stored.Queue != core.ResumeQueueDispositionStart {
				t.Errorf("stored queue = %v, want Start", stored.Queue)
			}
		},
		LifecycleWorker{},
		nil,
	)
	if !omittedAccepted.Load() {
		t.Fatal("omitting queue on a locked retry should inherit the original Start choice")
	}

	// 2) Non-empty captured queue: omitting queue on a locked retry also
	//    inherits Start without demanding a redundant queue choice.
	failed.SourceSnapshot.QueuedPrompts = append(failed.SourceSnapshot.QueuedPrompts, core.CanonicalQueuedPrompt{
		CommandID:  "queued-1",
		Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
		Content:    []json.RawMessage{json.RawMessage(`{"type": "text", "text": "continue"}`)},
		QueuedAtMs: 1,
	})
	requireNoError(t, store.SaveMoveOperation(&failed))
	preparation, err = controller.PrepareMoveSessionControlled(ctx, catalog, failed.Selection, executor, nil, nil)
	requireNoError(t, err)
	if len(preparation.QueuedCommands) != 1 {
		t.Fatalf("queued commands = %d, want 1", len(preparation.QueuedCommands))
	}
	if preparation.LockedQueue == nil || *preparation.LockedQueue != core.ResumeQueueDispositionStart {
		t.Fatalf("locked queue = %v, want Start", preparation.LockedQueue)
	}
	var queuedOmittedAccepted atomic.Bool
	_, _ = controller.MoveSessionManagedControlledWithAdmission(
		ctx,
		&admission,
		catalog,
		core.MoveSessionRequest{
			Preparation:             preparation,
			Queue:                   nil,
			AcknowledgeInterruption: true,
		},
		nil,
		executor,
		&channels.Control,
		func() {
			queuedOmittedAccepted.Store(true)
			stored, err := store.LoadMoveOperation(session.ID)
			if err != nil || stored == nil {
				t.Errorf("the accepted Move is not stored: %v, %v", stored, err)
				return
			}
			if stored.Queue != core.ResumeQueueDispositionStart {
				t.Errorf("stored queue = %v, want Start", stored.Queue)
			}
		},
		LifecycleWorker{},
		nil,
	)
	if !queuedOmittedAccepted.Load() {
		t.Fatal("omitting queue on a locked retry with captured prompts should inherit Start")
	}

	requireNoError(t, channels.Shutdown.Shutdown(ctx))
}

// handoffObservingExecutor fails every command at its purpose, and records
// which daemon-upgrade admissions were held when it ran (Rust:
// `HandoffObservingExecutor`).
type handoffObservingExecutor struct {
	core.CommandExecutorDefaults
	t                   *testing.T
	gate                *core.Gate
	work                async.Mutex[*core.UpgradeWork]
	shutdown            atomic.Bool
	observedLabels      async.Mutex[[][]string]
	closeOnStopChildren bool
}

func newHandoffObservingExecutor(t *testing.T, closeOnStopChildren bool) *handoffObservingExecutor {
	gate := core.NewGate()
	work, err := gate.Enter("session lifecycle")
	requireNoError(t, err)
	executor := &handoffObservingExecutor{t: t, gate: gate, closeOnStopChildren: closeOnStopChildren}
	executor.work.With(func(held **core.UpgradeWork) { *held = work })
	return executor
}

func (h *handoffObservingExecutor) labels() [][]string {
	var observed [][]string
	h.observedLabels.With(func(labels *[][]string) { observed = append([][]string{}, (*labels)...) })
	return observed
}

func (h *handoffObservingExecutor) observe() {
	active := h.gate.ActiveLabels()
	if active == nil {
		active = []string{}
	}
	h.observedLabels.With(func(labels *[][]string) { *labels = append(*labels, active) })
}

func (h *handoffObservingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	h.observe()
	return core.CommandOutput{}, fmt.Errorf("stopped in test at %s", command.Purpose)
}

func (h *handoffObservingExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return h.Execute(command)
}

func (h *handoffObservingExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return h.ExecuteCleanup(command)
}

func (h *handoffObservingExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return h.Execute(command)
}

func (h *handoffObservingExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	return h.Execute(command)
}

func (h *handoffObservingExecutor) CancellationRequestedWithoutDeadline() bool {
	return h.ShutdownInterrupted()
}

func (h *handoffObservingExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (h *handoffObservingExecutor) BeginResumableWork() error {
	h.work.With(func(held **core.UpgradeWork) {
		// Dropping the taken work releases its admission.
		(*held).Release()
		*held = nil
	})
	return nil
}

func (h *handoffObservingExecutor) EndResumableWork(label string) error {
	work, err := h.gate.EnterAfterDraining(label)
	if err != nil {
		h.shutdown.Store(true)
		return err
	}
	h.work.With(func(held **core.UpgradeWork) {
		(*held).Release()
		*held = work
	})
	return nil
}

func (h *handoffObservingExecutor) ShutdownInterrupted() bool {
	return h.shutdown.Load()
}

func (h *handoffObservingExecutor) StopBorrowedWorkersBeforeQuiesce(context.Context) error {
	h.observe()
	if h.closeOnStopChildren {
		// Gate must be empty so try_close succeeds immediately.
		if !h.gate.TryClose() {
			h.t.Errorf("stop_borrowed_workers_before_quiesce still held handoff admission")
		}
	}
	return nil
}

// Hard-won: #1639: cross-target Move held daemon upgrade admission across resumable phases.
func TestCrossTargetMoveYieldsHandoffAdmissionDuringSourceStopAndTransfer(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_HANDOFF_YIELD_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	dir := t.TempDir()
	checkout := filepath.Join(dir, "checkout")
	sourceHome := filepath.Join(dir, "source-home")
	destHome := filepath.Join(dir, "dest-home")
	for _, path := range []string{checkout, sourceHome, destHome} {
		requireNoError(t, os.MkdirAll(path, 0o777))
	}
	config := core.DefaultConfig()
	config.Profiles["source"] = core.NewHarnessProfile(core.HarnessKindClaude, sourceHome)
	config.Profiles["destination"] = core.NewHarnessProfile(core.HarnessKindClaude, destHome)
	config.Targets["local-bare"] = core.TargetTemplateLocalBare{}

	session := store.CheckpointTestSession("sess-move-yield")
	session.HarnessKind = core.HarnessKindClaude
	session.State = core.SessionStateRunning
	session.LastProfile = "source"
	session.TargetTemplateID = "local-bare"
	session.ProjectDirectory = &checkout
	requireNoError(t, store.SaveSession(&session))

	controller := Controller{Config: config, State: core.NewStateState()}
	controller.State.Sessions.Insert(session.ID, session)

	operation := SourceRecoveryOperation(&session)
	// The interrupting path stops borrowers before touching the source.
	operation.AcknowledgeInterruption = true
	operation.InPlace = false
	operation.Phase = core.MovePhaseCapturing
	requireNoError(t, store.SaveMoveOperation(&operation))

	executor := newHandoffObservingExecutor(t, true)

	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(session.ID)

	// Handoff closes the gate during stop_borrowed_workers_before_quiesce without waiting;
	// execute_move fails on end_resumable_work, and finish_move_result
	// preserves the durable Move as "interrupted" instead of Failed.
	result := controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{})
	if result == nil {
		t.Fatal("the Move must fail when the handoff has closed the gate")
	}
	if !executor.shutdown.Load() {
		t.Fatal("the executor must have been marked interrupted")
	}
	if observed := executor.labels(); len(observed) != 1 || len(observed[0]) != 0 {
		t.Fatalf("observed labels = %v, want [[]]", observed)
	}

	// finish_move_result preserves the durable Move as "interrupted" when
	// shutdown_interrupted() is set even if the process-global gate is open.
	outcome, err := controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: result}, executor)
	requireNoError(t, err)
	if outcome.Outcome != "interrupted" {
		t.Fatalf("outcome = %+v", outcome)
	}
	stored, err := store.LoadMoveOperation(session.ID)
	requireNoError(t, err)
	if stored == nil {
		t.Fatal("the interrupted Move is not stored")
	}
	if !stored.IsActive() {
		t.Fatalf("interrupted cross-target Move must remain active for recovery: %+v", stored)
	}

	// Next daemon's startup recovery resumes the interrupted Capturing Move
	// by re-entering execute_move (running stop_borrowed_workers_before_quiesce again)
	// instead of failing and demanding an explicit retry.
	recoveryExecutor := newHandoffObservingExecutor(t, true)
	recovered, err := controller.RecoverMoveManagedControlled(ctx, &admission, *stored, recoveryExecutor, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	if recovered.Outcome != "interrupted" {
		t.Fatalf("recovered = %+v", recovered)
	}
	if observed := recoveryExecutor.labels(); len(observed) != 1 || len(observed[0]) != 0 {
		t.Fatalf("recovery must resume execute_move through stop_borrowed_workers_before_quiesce: %v", observed)
	}

	// An interrupted Transferring cross-target Move (with Stopped source
	// and retained snapshot) also resumes transfer on recovery instead of
	// rolling back to Failed, while a user-cancelled one still rolls back.
	stopped := session
	stopped.State = core.SessionStateStopped
	stopped.Target = nil
	requireNoError(t, store.SaveSession(&stopped))
	controller.State.Sessions.Insert(stopped.ID, stopped)
	transferring := SourceRecoveryOperation(&stopped)
	transferring.InPlace = false
	transferring.Phase = core.MovePhaseTransferring
	recoverySession := stopped
	transferring.RecoverySession = &recoverySession
	transferring.SourceSnapshot = &core.MoveSourceSnapshot{
		ArchivePath:       filepath.Join(dir, "missing-snapshot.hel.zip"),
		Sha256:            strings.Repeat("a", 64),
		Manifest:          nil,
		QueuedPrompts:     []core.CanonicalQueuedPrompt{},
		Mailbox:           nil,
		UncertainSteering: nil,
	}
	requireNoError(t, store.SaveMoveOperation(&transferring))
	transferExecutor := newHandoffObservingExecutor(t, false)
	resumedTransfer, err := controller.RecoverMoveManagedControlled(ctx, &admission, transferring, transferExecutor, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	resumedError := ""
	if resumedTransfer.Error != nil {
		resumedError = *resumedTransfer.Error
	}
	if strings.Contains(resumedError, "destination restoration was interrupted") {
		t.Fatalf("non-cancelled Transferring recovery must continue into execute_move rather than rolling back: %+v", resumedTransfer)
	}

	transferring.CancellationRequested = true
	requireNoError(t, store.SaveMoveOperation(&transferring))
	cancelledTransfer, err := controller.RecoverMoveManagedControlled(ctx, &admission, transferring, transferExecutor, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	if cancelledTransfer.Outcome != "cancelled" {
		t.Fatalf("cancelled transfer = %+v", cancelledTransfer)
	}

	requireNoError(t, channels.Shutdown.Shutdown(ctx))
}

func TestRecoveringAReadyCrossTargetMoveRetiresClosedSourceTranscripts(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !taInChild(t, "MJ_MOVE_CLOSED_CHILD_RECOVERY", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	root := t.TempDir()
	sessionID := "recovering-move-parent"
	parent := store.CheckpointTestSession(sessionID)
	parent.State = core.SessionStateRunning
	parent.LastProfile = "source"
	parent.TargetTemplateID = "local-bare"
	// This source has a registered environment and no worker to retire.
	parent.Target = nil
	parent.Checkpoint = nil
	requireNoError(t, store.SaveSession(&parent))
	register := func(id string) {
		record := parent
		record.ID = id
		record.State = core.SessionStateStopped
		var relation core.SubagentRecord
		requireNoError(t, json.Unmarshal(taSubagentRegistrationJSON(id, sessionID, parent.CreatedAt), &relation))
		requireNoError(t, store.SaveSubagentSession(&record, &relation))
	}
	register("source-borrower")
	operation := SourceRecoveryOperation(&parent)
	operation.RecoverySession = &parent
	operation.Phase = core.MovePhaseDestinationStarting
	requireNoError(t, store.SaveMoveOperation(&operation))

	destination := parent
	destination.LastProfile = "destination"
	destination.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, sessionID)}
	// Reserve a distinct destination using the same environment transition
	// as resuming a reclaimed source with a new worker placement.
	source, err := store.SessionEnvironment(sessionID)
	requireNoError(t, err)
	if source == nil {
		t.Fatal("the source has no registered environment")
	}
	_, _, err = store.BeginEnvironmentRetirement(source.ID)
	requireNoError(t, err)
	requireNoError(t, store.FinishEnvironmentRetirement(source.ID))
	destination.State = core.SessionStateProvisioning
	requireNoError(t, store.SaveSession(&destination))
	destination.State = core.SessionStateRunning
	requireNoError(t, store.SaveLifecycleSession(&destination))
	register("destination-borrower")
	current, err := store.SessionEnvironment(sessionID)
	requireNoError(t, err)
	if current == nil || current.ID == source.ID {
		t.Fatalf("the destination did not reserve a distinct environment: %+v", current)
	}

	controller, err := ControllerLoad()
	requireNoError(t, err)
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(sessionID)
	// Recovery will fail at queue admission because there is no relay fixture
	// on the ready destination. The ownership cut precedes queue admission.
	_, err = controller.RecoverMoveManagedControlled(ctx, &admission, operation, core.ProcessExecutor{}, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	stored, err := store.LoadMoveOperation(sessionID)
	requireNoError(t, err)
	if stored == nil {
		t.Fatal("the Move is no longer stored")
	}
	if !stored.QueueAdmissionStarted {
		t.Fatalf("%+v", stored)
	}
	gone, err := store.LoadSessionRecord("source-borrower")
	requireNoError(t, err)
	if gone != nil {
		t.Fatalf("the source borrower's transcript survived: %+v", gone)
	}
	kept, err := store.LoadSessionRecord("destination-borrower")
	requireNoError(t, err)
	if kept == nil {
		t.Fatal("the destination borrower was retired")
	}
}

// taSubagentRegistrationJSON is the relation of the closed-source recovery
// test, which differs from taSubagentJSON in its task name and prompt.
func taSubagentRegistrationJSON(childID string, parentID string, createdAt string) []byte {
	encoded, err := json.Marshal(map[string]any{
		"child_session_id":  childID,
		"parent_session_id": parentID,
		"task_name":         "test",
		"profile_id":        "source",
		"working_directory": "",
		"initial_prompt":    "test",
		"request_key":       childID,
		"created_at":        createdAt,
	})
	if err != nil {
		panic(err)
	}
	return encoded
}

func TestParkedWindowsSSHChildInPlaceMoveIsPreparedButCrossTargetMoveIsRefused(t *testing.T) {
	if !taInChild(t, "MJ_PARKED_WINDOWS_MOVE_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	const id = "0123456789abcdef0123456789abcdef"
	const parentID = "1123456789abcdef0123456789abcdef"
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	config := core.DefaultConfig()
	config.Targets["windows"] = template
	config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
	config.Profiles["other"] = loggedInCodexProfile(t, t.TempDir())
	project := `C:\work\repo`
	record := func(sessionID string) core.SessionRecord {
		session := store.CheckpointTestSession(sessionID)
		session.TargetTemplateID, session.TargetRuntime = "windows", &runtime
		session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: "workspaces/" + sessionID, WorkerID: ctlStr(sessionID)}
		session.ProjectDirectory = &project
		return session
	}
	parent, child := record(parentID), record(id)
	requireNoError(t, store.SaveSession(&parent))
	relation := core.SubagentRecord{Kind: core.SubagentKindWorker, ChildSessionID: id, ParentSessionID: parentID, TaskName: "child", ProfileID: "codex",
		WorkingDirectory: project, RequestKey: "child", CreatedAt: child.CreatedAt, InitialPrompt: "work"}
	requireNoError(t, store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, false))
	child.State = core.SessionStateParked
	requireNoError(t, store.SaveSession(&child))
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := Controller{Config: config, State: state}
	executor := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Program == "ssh" && cmd.Args[len(cmd.Args)-1] == "echo %PROCESSOR_ARCHITECTURE%" {
			return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
		}
		t.Fatalf("unexpected Windows command: %+v", cmd)
		return core.CommandOutput{}, nil
	}}
	profile := "other"
	prepared, err := controller.PrepareMoveSessionControlled(context.Background(), nil, core.MoveSelection{SessionID: id, ProfileID: &profile}, executor, nil, nil)
	requireNoError(t, err)
	if !prepared.InPlace {
		t.Fatalf("a profile switch on the child's own Windows target is not in place: %+v", prepared)
	}
	// Moving to another target is not supported where a Windows host is involved.
	config.Targets["elsewhere"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "other.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian}
	controller.Config = config
	elsewhere := "elsewhere"
	_, err = controller.PrepareMoveSessionControlled(context.Background(), nil, core.MoveSelection{SessionID: id, ProfileID: &profile, TargetTemplateID: &elsewhere}, executor, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "#1795") {
		t.Fatalf("parked Windows cross-target Move: %v", err)
	}
	operation, err := store.LoadMoveOperation(id)
	if err != nil || operation != nil {
		t.Fatalf("Move intent after preparation = %+v, %v", operation, err)
	}
}

type moveInventoryExecutor struct {
	core.ProcessExecutor
	inventory core.WorkerSuspendPreflightResult
}

func (e *moveInventoryExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if cmd.Program == "podman" {
		switch strings.Join(cmd.Args, " ") {
		case "--version":
			return core.CommandOutput{Stdout: []byte("podman version 5.4.0\n")}, nil
		case "system connection list --format json":
			return core.CommandOutput{Stdout: []byte("[]")}, nil
		case "info --format json":
			return core.CommandOutput{Stdout: []byte(`{"host":{"security":{"rootless":true},"serviceIsRemote":false,"idMappings":{"uidmap":[{"container_id":0,"host_id":100000,"size":65536}]}}}`)}, nil
		}
		if slices.Contains(cmd.Args, "mj-read-suspend-origins") {
			return core.CommandOutput{Stdout: []byte(teProbeFrame("accepted", "", 44) + teProbeFrame("origin0", "https://example.org/project", 0))}, nil
		}
		if strings.Contains(strings.Join(cmd.Args, " "), "present") {
			return core.CommandOutput{Stdout: []byte("present")}, nil
		}
		return core.CommandOutput{Stdout: []byte(core.WorkerBuildID())}, nil
	}
	return e.ProcessExecutor.Execute(cmd)
}

func (e *moveInventoryExecutor) ExecuteWithStdin(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	var spec core.WorkerSuspendPreflightSpec
	if err := json.NewDecoder(input).Decode(&spec); err != nil {
		return core.CommandOutput{}, err
	}
	e.inventory.AcceptedOrigins = map[string]*string{}
	for _, repo := range spec.Repositories {
		e.inventory.AcceptedOrigins[repo.ID] = nil
	}
	data, err := json.Marshal(e.inventory)
	return core.CommandOutput{Stdout: data}, err
}

func TestMoveRefusesLateUntrackedBeforeAcceptance(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_LATE_CHILD", core.TestWorkerExecutable()) {
		return
	}
	executor := &moveInventoryExecutor{}
	controller, session, prepare := bareMoveFixture(t, t.TempDir(), executor)
	if runtime.GOOS == "windows" {
		// A Windows client cannot move a session to its own bare checkout.
		controller.Config.Targets["bare"] = core.TargetTemplateLocalPodman{
			ContainerTemplate: containerTarget("ghcr.io/example/other:latest", core.ImagePullPolicyAuto),
		}
	}
	session.State = core.SessionStateParked
	session.Target = core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("a", 64), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	controller.State.Sessions.Insert(session.ID, session)
	requireNoError(t, store.SaveSession(&session))
	prepared, err := prepare(nil)
	requireNoError(t, err)
	if prepared.SuspendPreflight == nil || prepared.SuspendPreflight.UntrackedDiscardCount() != 0 {
		t.Fatalf("expected clean inventory: %+v", prepared.SuspendPreflightFailure)
	}
	executor.inventory.Untracked = []core.UntrackedPath{{Checkout: core.CheckoutKey{RepositoryID: "project"}, Path: "late.txt"}}
	admission := store.SessionAdmission(session.ID)
	defer admission.Release()
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	_, err = controller.MoveSessionManagedControlledWithAdmission(context.Background(), &admission, catalog, core.MoveSessionRequest{Preparation: prepared, AcknowledgeInterruption: true}, nil, executor, nil, func() { t.Fatal("Move accepted without discard consent") }, LifecycleWorker{}, nil)
	refusal, ok := core.RefusalOf(err)
	if code, _ := refusal.Code(); !ok || code != "move_consent_required" || !strings.Contains(refusal.Error(), "late.txt") {
		t.Fatalf("missing late file refusal: %v", err)
	}

	// Capture still checks for files arriving after acceptance, but one yes
	// covers even those files the refreshed preview didn't name.
	keep := &core.MoveKeepSpec{}
	_, err = controller.checkOriginDeltaPreflight(session.ID, &core.SuspendConsent{}, keep, nil, CheckpointRetryAfterRepair, executor)
	refusal, ok = core.RefusalOf(err)
	if _, coded := refusal.Code(); !ok || coded || !strings.Contains(refusal.Error(), "late.txt") {
		t.Fatalf("unexpected capture refusal: %v", err)
	}
	executor.inventory.Untracked = append(executor.inventory.Untracked, core.UntrackedPath{Checkout: core.CheckoutKey{RepositoryID: "project"}, Path: "later.txt"})
	_, err = controller.checkOriginDeltaPreflight(session.ID, &core.SuspendConsent{DiscardUntracked: true}, keep, nil, CheckpointRetryAfterRepair, executor)
	requireNoError(t, err)
}

func TestMoveConfirmationPreservesConversionDestinations(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	preview := core.RawConversionPreview{
		FetchURL: "git@github.com:o/r.git",
		PushURLs: []string{"https://github.com/o/r.git?token=x"},
	}
	fingerprint := func() string {
		confirmed, err := fixture.Controller.moveConfirmation(&operation.Selection, &preview)
		requireNoError(t, err)
		return confirmed.fingerprint
	}
	before := fingerprint()
	_ = preview.SummaryLine()
	_, err := json.Marshal(preview)
	requireNoError(t, err)
	if fingerprint() != before {
		t.Fatal("display changed the confirmation fingerprint")
	}
	preview.PushURLs[0] = "https://github.com/o/r.git?token=y"
	if fingerprint() == before {
		t.Fatal("confirmation ignored a change hidden by redaction")
	}
}

// Only the worker can see the attached checkout and contact origin.
type attachedMoveExecutor struct {
	*FixtureRemoteExecutor
	t                *testing.T
	recorded, source string
	unavailable      bool
	calls, lookups   int
}

func (e *attachedMoveExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if cmd.Program == "git" && slices.Equal(cmd.Args, []string{"config", "--get", "core.sshCommand"}) {
		return core.CommandOutput{Status: 1}, nil
	}
	if cmd.Purpose == "check remote Podman prerequisites" {
		return core.CommandOutput{Stdout: targets.SSHPodmanProbeFixture([]targets.ProbeFixture{
			{Name: "platform", Stdout: "Linux"},
			{Name: "version", Stdout: "podman version 5.4.2"},
			{Name: "info", Stdout: `{"host":{"security":{"rootless":true},"serviceIsRemote":false,"idMappings":{"uidmap":[{"container_id":0,"host_id":100000,"size":65536}]}}}`},
		})}, nil
	}
	if cmd.Program == "ssh" {
		if cmd.Purpose == "verify SSH connectivity" {
			return core.CommandOutput{}, nil
		}
		if cmd.Purpose == "resolve checkout top level for session keep directory" {
			args := strings.Join(cmd.Args, " ")
			root, prefix := e.recorded, ""
			if filepath.Base(e.recorded) == "nested" {
				root, prefix = filepath.Dir(e.recorded), "nested/"
			}
			if strings.Contains(args, e.recorded) && strings.Contains(args, "rev-parse") {
				if strings.Contains(args, "--show-toplevel") {
					return core.CommandOutput{Stdout: []byte(root + "\n")}, nil
				}
				if strings.Contains(args, "--show-prefix") {
					return core.CommandOutput{Stdout: []byte(prefix + "\n")}, nil
				}
			}
		}
		if cmd.Purpose == "identify worker preflight protocol" {
			return core.CommandOutput{Stdout: []byte(core.WorkerBuildID() + "\n")}, nil
		}
		if out, ok := batchedSuspendProbeAnswer(cmd, func(string) ([]byte, bool) { return nil, false }, func() bool { return true }, FixtureFetchURL); ok {
			return out, nil
		}
	}
	e.t.Errorf("unexpected daemon command %s %q (%s)", cmd.Program, cmd.Args, cmd.Purpose)
	return core.CommandOutput{}, fmt.Errorf("unexpected daemon command")
}

func (e *attachedMoveExecutor) ExecuteWithStdin(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if cmd.Program != "ssh" || cmd.Purpose != "suspend preflight target" {
		e.t.Errorf("unexpected stdin command %s %q", cmd.Program, cmd.Args)
		return core.CommandOutput{}, fmt.Errorf("unexpected stdin command")
	}
	var spec core.WorkerSuspendPreflightSpec
	if err := json.NewDecoder(input).Decode(&spec); err != nil {
		return core.CommandOutput{}, err
	}
	if len(spec.Repositories) != 1 || !spec.Repositories[0].Raw || spec.Repositories[0].Path != e.recorded {
		e.t.Errorf("expected attached checkout %q, got %+v", e.recorded, spec.Repositories)
		return core.CommandOutput{}, fmt.Errorf("wrong source checkout")
	}
	e.calls++
	if e.unavailable {
		return core.CommandOutput{}, fmt.Errorf("source worker unavailable")
	}
	spec.Repositories[0].Path = e.source
	result, err := checkpoint.SuspendPreflight(&spec, e)
	if err != nil {
		return core.CommandOutput{}, err
	}
	data, err := json.Marshal(result)
	return core.CommandOutput{Stdout: data}, err
}

// Apply insteadOf only during transport. A persistent rewrite also changes
// the origin reported by Git during local URL validation.
func (e *attachedMoveExecutor) Run(repo string, cmd *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	args := cmd.Arguments
	if i := slices.Index(args, "ls-remote"); i >= 0 && !slices.Contains(args, "--get-url") {
		if e.remote == "" || repo != e.source {
			e.t.Errorf("unexpected worker lookup in %q: %q", repo, args)
			return checkpoint.GitOutput{}, fmt.Errorf("unexpected worker lookup")
		}
		lookup := args[i+1:]
		switch {
		case slices.Equal(lookup, []string{"--symref", "--", "origin", "HEAD"}):
			e.lookups++
		case slices.Equal(lookup, []string{"--heads", "--", "origin"}):
		case len(lookup) == 1 && strings.HasPrefix(lookup[0], "mj-checkpoint-"):
			// The independent size estimate uses a synthetic remote.
			return checkpoint.GitOutput{Status: 128}, nil
		default:
			e.t.Errorf("unexpected worker lookup: %q", args)
			return checkpoint.GitOutput{}, fmt.Errorf("unexpected worker lookup")
		}
		if !slices.Contains(cmd.Env, [2]string{"GIT_TERMINAL_PROMPT", "0"}) {
			e.t.Error("worker origin probe permits credential prompts")
		}
		url := store.TestGit(repo, []string{"config", "--get", "remote.origin.url"})
		copyCmd := *cmd
		copyCmd.Arguments = append([]string{"-c", "url." + filepath.ToSlash(e.remote) + ".insteadOf=" + url}, args...)
		cmd = &copyCmd
	}
	out, err := (checkpoint.SystemGit{}).Run(repo, cmd)
	if slices.Contains(args, "--heads") {
		// The only shared tip can have a branch name that isn't UTF-8.
		out.Stdout = bytes.ReplaceAll(out.Stdout, []byte("refs/heads/shared"), []byte("refs/heads/\xff"))
	}
	return out, err
}

func (e *attachedMoveExecutor) ExecuteWithoutDeadline(cmd *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(cmd)
}
func (e *attachedMoveExecutor) ExecuteWithStdinWithoutDeadline(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(cmd, input)
}

func prepareAttachedMove(t *testing.T, c *Controller, session core.SessionRecord, source, remote string, unavailable bool) (core.MovePreparation, error) {
	t.Helper()
	session.State = core.SessionStateRunning
	c.State.Sessions.Insert(session.ID, session)
	c.State.EnvironmentOwners.Insert(session.ID, session.ID)
	requireNoError(t, store.SaveSession(&session))
	home := t.TempDir()
	c.Config.Targets["podman"] = core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "destination.test"}, ContainerTemplate: containerTarget("example.invalid/test:latest", core.ImagePullPolicyAuto)}
	c.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	requireNoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0600))
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	executor := &attachedMoveExecutor{FixtureRemoteExecutor: &FixtureRemoteExecutor{remote: remote}, t: t, recorded: *session.ProjectDirectory, source: source, unavailable: unavailable}
	prepared, err := c.PrepareMoveSessionControlled(context.Background(), catalog, core.MoveSelection{SessionID: session.ID, TargetTemplateID: ctlStr("podman"), SkipKeepPaths: []string{}}, executor, nil, nil)
	if executor.calls == 0 {
		t.Errorf("Move did not query the source worker: %v", err)
	}
	if err == nil {
		if executor.lookups == 0 || prepared.Conversion == nil || prepared.SuspendPreflight == nil || prepared.SuspendPreflightFailure != nil {
			t.Fatalf("incomplete Move preview: lookups=%d conversion=%+v failure=%+v", executor.lookups, prepared.Conversion, prepared.SuspendPreflightFailure)
		}
	}
	return prepared, err
}

func TestMoveLiveSSHAttachedWithMirror(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_LIVE_SSH_MIRROR_CHILD", core.TestWorkerExecutable()) {
		return
	}
	c, id, checkout, remote, _ := mirroredRawHost(t)
	session := *c.State.Sessions.GetShared(id)
	recorded := *session.ProjectDirectory
	session.Project = nil // Legacy attachment without an accepted snapshot.
	source := filepath.Join(t.TempDir(), "worker")
	requireNoError(t, os.Rename(checkout, source))
	store.TestGit(source, []string{"checkout", "-b", "after-mirror"})
	prepared, err := prepareAttachedMove(t, c, session, source, remote, false)
	requireNoError(t, err)
	p := prepared.Conversion
	if p.Branch == nil || *p.Branch != "after-mirror" || p.Checkout != recorded || !strings.HasSuffix(p.Destination, "/destination") || p.FetchURL != FixtureFetchURL || p.DefaultBranch != "master" || !p.HostCheckoutRetained {
		t.Fatalf("expected live checkout and accepted destination, got %+v", p)
	}
	_, err = prepareAttachedMove(t, c, session, source, remote, true)
	refusal, ok := core.RefusalOf(err)
	if !ok || !strings.Contains(refusal.Message(), "Could not inspect the checkout") || !strings.Contains(refusal.Message(), "gone.example.test") || strings.Contains(alternateErrorText(err), "source worker unavailable") || strings.Contains(alternateErrorText(err), recorded) {
		t.Fatalf("expected worker failure despite mirror, got %v", err)
	}
}

func TestMoveLiveSSHAttached(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_LIVE_SSH_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	providePortableLinuxWorker(t)
	for i, name := range []string{"origin", "tracking-and-push", "unfetched-origin/independent", "unfetched-origin/shared", "private", "missing-head", "no-origin", "local-origin", "changed-origin", "subdirectory", "dirty-nested-submodule"} {
		t.Run(name, func(t *testing.T) {
			recorded, _, remote := CheckoutWithNetworkRemote(t)
			session := RawSessionOn("ssh-bare", recorded)
			session.ID = fmt.Sprintf("%032x", i+1)
			session.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: "workspaces/" + session.ID, WorkerID: ctlStr(session.ID)}
			config := ResumeCompatibilityConfig()
			bundle := store.LocalBundle(recorded)
			project, err := mjimport.Snapshot(&bundle, &FixtureRemoteExecutor{remote: remote}, false)
			requireNoError(t, err)
			session.Project = &project
			config.Bundles[session.BundleID] = bundle
			store.TestGit(remote, []string{"branch", "trunk", "master"})
			store.TestGit(remote, []string{"symbolic-ref", "HEAD", "refs/heads/trunk"})
			source := filepath.Join(t.TempDir(), "source-only")
			requireNoError(t, os.Rename(recorded, source))
			git := func(args ...string) { store.TestGit(source, args) }

			const otherURL = "https://other.example.test/other.git"
			var refusal string
			switch name {
			case "unfetched-origin/independent", "unfetched-origin/shared":
				source = CommittedRepository(t)
				if name == "unfetched-origin/independent" {
					git("commit", "--amend", "-m", "independent root")
				} else {
					git("push", remote, "HEAD:refs/heads/shared")
					git("commit", "--allow-empty", "-m", "first local")
				}
				git("remote", "add", "origin", FixtureFetchURL)
				if refs := store.TestGit(source, []string{"for-each-ref", "refs/remotes/origin/"}); refs != "" {
					t.Fatalf("unexpected initial origin refs: %q", refs)
				}
			case "private":
				git("remote", "set-url", "origin", "https://user:origin-secret@fetch.example.test/repo.git")
				remote = filepath.Join(t.TempDir(), "private-token")
				refusal = "could not inspect"
			case "missing-head":
				store.TestGit(remote, []string{"symbolic-ref", "HEAD", "refs/heads/missing"})
				refusal = "default branch"
			case "local-origin", "no-origin":
				if name == "local-origin" {
					git("remote", "set-url", "origin", remote)
				} else {
					git("remote", "remove", "origin")
				}
				remote = ""
				refusal = "no git origin"
			case "tracking-and-push":
				git("remote", "set-url", "origin", "https://user:origin-secret@fetch.example.test/repo.git")
				git("remote", "add", "upstream", "https://user:private-token@upstream.example.test/other.git")
				git("config", "branch.master.remote", "upstream")
				git("remote", "add", "publish", "https://user:private-token@publish.example.test/fork.git")
				git("config", "branch.master.pushRemote", "publish")
			case "changed-origin":
				git("remote", "add", "upstream", FixtureFetchURL)
				git("config", "branch.master.remote", "upstream")
				git("remote", "set-url", "origin", otherURL)
				refusal = "different git repository"
			case "subdirectory":
				remote = ""
				session.ProjectDirectory = ctlStr(filepath.Join(recorded, "nested"))
				source = filepath.Join(source, "nested")
				refusal = "subdirectory"
			case "dirty-nested-submodule":
				remote = ""
				child := CommittedRepository(t)
				store.TestGit(child, []string{"-c", "protocol.file.allow=always", "submodule", "add", CommittedRepository(t), "inner"})
				store.TestGit(child, []string{"commit", "-m", "inner"})
				git("-c", "protocol.file.allow=always", "submodule", "add", child, "outer")
				git("commit", "-m", "outer")
				git("-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
				nested := filepath.Join(source, "outer", "inner", "nested", "file.txt")
				_, err := os.Stat(nested)
				requireNoError(t, err)
				requireNoError(t, os.WriteFile(nested, []byte("dirty"), 0600))
				refusal = "outer/inner"
			}
			if refusal == "" {
				git("commit", "--allow-empty", "-m", "local")
				tracked := filepath.Join(source, "nested", "file.txt")
				requireNoError(t, os.WriteFile(tracked, []byte("staged"), 0600))
				git("add", "nested/file.txt")
				requireNoError(t, os.WriteFile(tracked, []byte("modified"), 0600))
				requireNoError(t, os.WriteFile(filepath.Join(source, "new.txt"), []byte("payload"), 0600))
			}
			prepared, err := prepareAttachedMove(t, preflightController(config, session), session, source, remote, false)
			if refusal != "" {
				r, ok := core.RefusalOf(err)
				if !ok || !strings.Contains(strings.ToLower(r.Message()), refusal) {
					t.Fatalf("expected %s refusal, got %v", refusal, err)
				}
				for _, private := range []string{recorded, source, otherURL, "origin-secret", "private-token"} {
					if strings.Contains(alternateErrorText(err), private) {
						t.Fatalf("Move refusal disclosed %q", private)
					}
				}
				return
			}
			requireNoError(t, err)
			p := prepared.Conversion
			if p.Checkout != recorded || p.Branch == nil || *p.Branch != "master" || p.FetchURL != FixtureFetchURL || p.DefaultBranch != "trunk" || !p.HostCheckoutRetained || p.StagedFiles != 1 || p.UnstagedFiles != 1 || p.UntrackedFiles != 1 || p.UntrackedBytes != 7 {
				t.Fatalf("wrong source preview: %+v", p)
			}
			if strings.HasPrefix(name, "unfetched-origin/") {
				refs := store.TestGit(source, []string{"for-each-ref", "refs/remotes/origin/"})
				if p.UnpushedCommits != 2 || refs != "" {
					t.Fatalf("unpushed commits = %d, tracking refs = %q", p.UnpushedCommits, refs)
				}
			}
			if name == "origin" && p.UnpushedCommits != 1 {
				t.Fatalf("unpushed commits = %d", p.UnpushedCommits)
			}
			if len(p.PushURLs) != 0 {
				t.Fatalf("push URLs = %v", p.PushURLs)
			}
			origin := prepared.SuspendPreflight.AcceptedOrigins[HostCheckoutRepository]
			if origin.Kind != core.AcceptedOriginKindURL || origin.URL != p.FetchURL {
				t.Fatalf("preview and accepted origin differ")
			}
			wire, err := json.Marshal(prepared)
			requireNoError(t, err)
			if strings.Contains(string(wire), "origin-secret") || strings.Contains(string(wire), "private-token") {
				t.Fatal("Move preparation leaked Git credentials")
			}
		})
	}
}
