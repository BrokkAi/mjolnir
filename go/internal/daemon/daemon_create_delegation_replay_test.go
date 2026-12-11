package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestProviderSelectionAllowsMjolnirGuardianOnRawHosts(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	config := core.DefaultConfig()
	config.Profiles["kimi"] = core.NewHarnessProfile(core.HarnessKindKimi, filepath.Join(core.CurrentDataLayout().Root(), "kimi"))
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	runtime := parityRuntimeState(t, loaded)
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			model := "available-model"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: "Available Model"}}, Efforts: []core.SessionConfigChoice{}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	backend := NewApiBackend(runtime.sessionManager.Client(), noSessionStates, delegationExports{runtime})
	backend = backend.WithProfileCatalog(catalog)
	runtime.installReportBackend(&backend)
	localhost, kimi := "localhost", "kimi"
	for _, target := range []*string{nil, &localhost} {
		for _, profile := range []*string{nil, &kimi} {
			selected, err := runtime.SelectProviderProfile(t.Context(), client.ProviderProfileSelectionRequest{Provider: core.QuotaProviderMoonshot{}, ProfileID: profile, TargetTemplateID: target})
			if err != nil {
				t.Fatal(err)
			}
			if selected != "kimi" {
				t.Fatalf("selected %q", selected)
			}
		}
	}
}

func TestUnconfiguredMjolnirCreationIsRefusedBeforeRegistrationOrProvisioning(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "missing-profile-home"))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("legacy delegation")
	if err != nil {
		t.Fatal(err)
	}
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	legacy := runtimeTestSession("legacy-parent", workspace.ID, core.SessionStateRunning)
	legacy.Subagents = &policy
	if err := store.SaveSession(&legacy); err != nil {
		t.Fatal(err)
	}
	runtime := parityRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
	if !runtime.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
		t.Fatal("catalog already set")
	}
	_, err = runtime.startCreateSession(t.Context(), client.CreateSessionRequest{Subagents: &policy, WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: "missing-bundle", TargetTemplateID: "missing-target", AdditionalMounts: []core.AdditionalMount{}, Title: "must not register"})
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("expected refusal: %v", err)
	}
	if !strings.Contains(refusal.Message(), "[subagents.straightforward]") || !strings.Contains(refusal.Message(), "--subagent-straightforward") {
		t.Fatalf("message: %s", refusal.Message())
	}
	if code, ok := refusal.Code(); !ok || code != core.ChoiceUnavailableCode {
		t.Fatalf("code: %q %v", code, ok)
	}
	if active := runtime.ActiveLifecycles(); len(active) != 0 {
		t.Fatalf("active: %#v", active)
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if state.Sessions.Len() != 1 {
		t.Fatalf("sessions: %#v", state.Sessions)
	}
	got, ok := state.Sessions.Get(legacy.ID)
	if !ok || !reflect.DeepEqual(got, legacy) {
		t.Fatalf("legacy changed: %#v vs %#v", got, legacy)
	}
}

func TestReplayedSpawnDoesNotReprovisionAnExistingChild(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	workspace, err := store.CreateWorkspace("spawn replay")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("parent", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	for index, status := range []core.SessionState{core.SessionStateRunning, core.SessionStateParked, core.SessionStateStopped} {
		id := fmt.Sprintf("child-%d", index)
		child := runtimeTestSession(id, workspace.ID, status)
		relation := runtimeTestSubagent(id, "parent")
		if err := store.SaveSubagentSession(&child, &relation); err != nil {
			t.Fatal(err)
		}
		runtime := parityRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
		if !runtime.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
			t.Fatal("catalog already set")
		}
		replayed, err := runtime.StartSubagentSession(t.Context(), sessiontypes.RegisterSubagentRequest{Kind: core.SubagentKindWorker, ParentSessionID: "parent", TaskName: "must reuse original", ProfileID: "missing-profile", InitialPrompt: "must not resend", RequestKey: relation.RequestKey, Category: "straightforward"})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(replayed, relation) {
			t.Fatalf("replayed: %#v, original: %#v", replayed, relation)
		}
		if active := runtime.ActiveLifecycles(); len(active) != 0 {
			t.Fatalf("active: %#v", active)
		}
		record, err := store.LoadSessionRecord(id)
		if err != nil {
			t.Fatal(err)
		}
		if record == nil || record.State != status {
			t.Fatalf("child: %#v", record)
		}
	}
}

func TestCopiedPlacementRejectsConflictingSelectors(t *testing.T) {
	source := "source"
	for _, request := range []client.CreateSessionRequest{
		{ProviderOfProfile: &source, ProfileID: "other"},
		{ProviderOfProfile: &source, Provider: core.QuotaProviderOpenAI{}},
	} {
		_, err := (&RuntimeState{}).startCreateSession(t.Context(), request)
		if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
			t.Fatalf("conflicting selectors: %v", err)
		}
		if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindUnusable {
			t.Fatalf("expected unusable refusal, got %v", err)
		}
	}
}
