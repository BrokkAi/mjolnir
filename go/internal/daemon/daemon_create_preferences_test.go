package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Hard-won: #1562: a cancelled create stayed unfinished when cached eligibility omitted its durable record.
func TestOnlyInteractiveCreateRemembersDefaultRecentAndSubagents(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	project := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "unused-profile-home"))
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("launch choices")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
		t.Fatal("catalog already set")
	}
	path := core.GoPreferencesPath()
	key, ok := config.Profiles["codex"].QuotaProvider().LaunchPreferenceKey()
	if !ok {
		t.Fatal("missing preference key")
	}
	var stale core.SessionRecord
	for _, remember := range []bool{false, true, false} {
		before, readErr := os.ReadFile(path)
		if readErr != nil && !os.IsNotExist(readErr) {
			t.Fatal(readErr)
		}
		view, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		recentBefore := view.Metadata.RecentLaunch
		beforeState, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		policyBefore, found := beforeState.RememberedSubagentPolicyFor("codex", &key)
		if !found {
			policyBefore = core.SubagentPolicy{Mode: core.SubagentPolicyNative}
		}
		policy := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
		managed := false
		request := client.CreateSessionRequest{RememberLaunchChoices: remember, CreateManagedWorktree: &managed, Subagents: &policy, WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(project), ProjectDirectory: &project, TargetTemplateID: "localhost", AdditionalMounts: []core.AdditionalMount{}, Title: "launch choices"}
		publisher, publication := async.NewOneshot[async.Result[struct{}]]()
		control := NewLifecycleControl()
		registered, _, _, err := state.StartCreateSessionControlled(t.Context(), request, control, publication)
		if err != nil {
			publisher.Drop()
			t.Fatal(err)
		}
		stale = registered.Session
		loadedState, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		policyAfter, found := loadedState.RememberedSubagentPolicyFor("codex", &key)
		if !found {
			policyAfter = core.SubagentPolicy{Mode: core.SubagentPolicyNative}
		}
		view, err = state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		if remember {
			saved, err := core.GoPreferencesLoad(path)
			if err != nil {
				t.Fatal(err)
			}
			if saved.Default == nil || saved.Default.ProfileID != "codex" || saved.Default.TargetID != "localhost" {
				t.Fatalf("default: %#v", saved.Default)
			}
			recent := &core.RecentLaunch{ProfileID: "codex", TargetID: "localhost", BundleID: registered.Session.BundleID, ProjectDirectory: registered.Session.ProjectDirectory}
			if !reflect.DeepEqual(saved.Recent, recent) || !reflect.DeepEqual(view.Metadata.RecentLaunch, saved.Recent) || !reflect.DeepEqual(policyAfter, policy) {
				t.Fatalf("recent or policy: %#v %#v %#v", saved.Recent, view.Metadata.RecentLaunch, policyAfter)
			}
		} else {
			after, afterErr := os.ReadFile(path)
			if afterErr != nil && !os.IsNotExist(afterErr) {
				t.Fatal(afterErr)
			}
			if (readErr == nil) != (afterErr == nil) || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(recentBefore, view.Metadata.RecentLaunch) || !reflect.DeepEqual(policyBefore, policyAfter) {
				t.Fatal("noninteractive create changed preferences")
			}
		}
		control.RequestCancel("create test cancelled")
		publisher.Drop()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		outcome := state.waitCreateOutcome(ctx, registered.Session.ID)
		cancel()
		if failed, ok := outcome.(createWaitFailed); !ok {
			t.Fatalf("cancelled create: %#v", outcome)
		} else if failed.value == nil {
			t.Fatal("missing failure")
		}
	}
	stale.ID = "77777777777777777777777777777777"
	if err := store.SaveNewSession(&stale, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	staleState := parityRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
	exists := withOwner(staleState, func(owner *runtimeStateOwner) bool {
		return owner.controller().State.Sessions.GetShared(stale.ID) != nil
	})
	if exists {
		t.Fatal("stale state saw the pending record")
	}
	staleState.failUnfinishedProvisioning(t.Context(), stale.ID, "cancelled before admission with a stale publication")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	result := staleState.waitCreateOutcome(ctx, stale.ID)
	failed, ok := result.(createWaitFailed)
	if !ok || failed.value == nil || !strings.Contains(failed.value.Error(), "stale publication") {
		t.Fatalf("outcome: %#v", result)
	}
}

func TestCreateResolvesOmittedDelegationBeforePersistingSessionAndPreferences(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	project := t.TempDir()
	config := core.DefaultConfig()
	for name, kind := range map[string]core.HarnessKind{"codex": core.HarnessKindCodex, "codex-second": core.HarnessKindCodex, "codex-proxy": core.HarnessKindCodex, "dsh": core.HarnessKindDsh, "kimi": core.HarnessKindKimi} {
		config.Profiles[name] = core.NewHarnessProfile(kind, filepath.Join(core.CurrentDataLayout().Root(), name))
	}
	proxyHome := config.Profiles["codex-proxy"].Home
	if err := os.MkdirAll(proxyHome, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proxyHome, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nbase_url = 'https://proxy.example.invalid/v1'\nenv_key = 'TEST_PROXY_API_KEY'\nwire_api = 'responses'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	config.Subagents.Oracle = []core.SubagentChoice{{Model: "available-model"}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("create delegation")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			model := "available-model"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: "Available Model"}}, Efforts: []core.SessionConfigChoice{}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("catalog already set")
	}
	request := func(profile string, policy *core.SubagentPolicy, remember bool) client.CreateSessionRequest {
		no := false
		return client.CreateSessionRequest{Oracle: &no, RememberLaunchChoices: remember, CreateManagedWorktree: &no, Subagents: policy, WorkspaceID: workspace.ID, ProfileID: profile, BundleID: core.RawProjectContextID(project), ProjectDirectory: &project, TargetTemplateID: "localhost", AdditionalMounts: []core.AdditionalMount{}, Title: "create delegation"}
	}
	mjolnir := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	native := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	none := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	cases := []struct {
		profile, model   string
		supplied         *core.SubagentPolicy
		effective        core.SubagentPolicy
		fallback, reason string
		remembered       *core.SubagentPolicy
	}{
		{"codex", "", nil, native, "native", "[subagents.straightforward]", nil}, {"dsh", "", nil, native, "native", "[subagents.straightforward]", nil}, {"kimi", "available-model", nil, native, "native", "Kimi", nil}, {"kimi", "available-model", &mjolnir, native, "native", "Kimi", nil},
		{"codex", "available-model", nil, mjolnir, "", "", &mjolnir}, {"codex", "unavailable-model", nil, mjolnir, "", "", &mjolnir}, {"codex", "available-model", &none, none, "", "", &none}, {"codex-second", "available-model", nil, none, "", "", &none}, {"codex-proxy", "available-model", nil, mjolnir, "", "", &mjolnir},
	}
	for _, c := range cases {
		config.Subagents.Straightforward = []core.SubagentChoice{}
		if c.model != "" {
			config.Subagents.Straightforward = append(config.Subagents.Straightforward, core.SubagentChoice{Model: c.model})
		}
		if err := config.Save(); err != nil {
			t.Fatal(err)
		}
		publisher, publication := async.NewOneshot[async.Result[struct{}]]()
		control := NewLifecycleControl()
		launch := request(c.profile, c.supplied, true)
		if c.profile == "kimi" && c.supplied != nil {
			launch.ProviderOfProfile = &c.profile
		}
		explicitEnable := c.profile == "codex" && c.supplied != nil && c.supplied.Mode == core.SubagentPolicyNone
		if c.profile == "codex-second" || c.profile == "codex-proxy" {
			launch.Oracle = nil
		} else {
			launch.Oracle = &explicitEnable
		}
		registered, _, notice, err := state.StartCreateSessionControlled(t.Context(), launch, control, publication)
		if err != nil {
			publisher.Drop()
			t.Fatalf("%s %s: %v", c.profile, c.model, err)
		}
		stored, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		persisted, ok := stored.Sessions.Get(registered.Session.ID)
		if !ok {
			t.Fatal("missing session")
		}
		if !reflect.DeepEqual(registered.Session.Subagents, &c.effective) || !reflect.DeepEqual(persisted.Subagents, &c.effective) {
			t.Fatalf("%s policy: %#v %#v expected %#v", c.profile, registered.Session.Subagents, persisted.Subagents, c.effective)
		}
		key, ok := config.Profiles[c.profile].QuotaProvider().LaunchPreferenceKey()
		if !ok {
			t.Fatal("missing key")
		}
		remembered, found := stored.LastSubagentPolicies[key]
		if found != (c.remembered != nil) || (found && !reflect.DeepEqual(remembered, *c.remembered)) {
			t.Fatalf("%s remembered: %#v %v", c.profile, remembered, found)
		}
		expectedOracle := explicitEnable || c.profile == "codex-second"
		if registered.Session.Oracle != expectedOracle {
			t.Fatalf("%s oracle: %v", c.profile, registered.Session.Oracle)
		}
		choice, found := stored.LastOracleChoices[key]
		if !found || choice != expectedOracle {
			t.Fatalf("%s remembered oracle: %v %v", c.profile, choice, found)
		}
		if c.fallback != "" {
			if notice == nil || !strings.Contains(*notice, "mode "+c.fallback) || !strings.Contains(*notice, c.reason) {
				t.Fatalf("%s notice: %v", c.profile, notice)
			}
		} else if notice != nil {
			t.Fatalf("unexpected notice: %s", *notice)
		}
		control.RequestCancel("create delegation test cancelled")
		publisher.Drop()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		outcome := state.waitCreateOutcome(ctx, registered.Session.ID)
		cancel()
		if _, ok := outcome.(createWaitFailed); !ok {
			t.Fatalf("outcome: %#v", outcome)
		}
	}
	before, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	beforeSessions := map[string]core.SessionRecord{}
	for id, record := range before.Sessions.All() {
		beforeSessions[id] = *record
	}
	pinned := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Straightforward: &core.SubagentChoice{Model: "unavailable-model"}}
	_, err = state.startCreateSession(t.Context(), request("codex", &pinned, true))
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("expected refusal: %v", err)
	}
	code, ok := refusal.Code()
	if !ok || code != core.ChoiceUnavailableCode || !strings.HasPrefix(refusal.Message(), "[subagents.straightforward]:") || !strings.Contains(refusal.Message(), "unavailable-model") {
		t.Fatalf("refusal: %v", refusal)
	}
	after, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	afterSessions := map[string]core.SessionRecord{}
	for id, record := range after.Sessions.All() {
		afterSessions[id] = *record
	}
	if !reflect.DeepEqual(beforeSessions, afterSessions) {
		t.Fatal("refused create changed sessions")
	}
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	control := NewLifecycleControl()
	registered, _, notice, err := state.startCreateSessionInner(t.Context(), request("codex", nil, false), control, publication, createDefaultsHarness, nil)
	if err != nil {
		publisher.Drop()
		t.Fatal(err)
	}
	if notice != nil {
		t.Fatalf("notice: %s", *notice)
	}
	stored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	session, ok := stored.Sessions.Get(registered.Session.ID)
	if !ok || !reflect.DeepEqual(session.Subagents, &native) {
		t.Fatalf("archive policy: %#v", session.Subagents)
	}
	control.RequestCancel("archive delegation test cancelled")
	publisher.Drop()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if outcome := state.waitCreateOutcome(ctx, registered.Session.ID); outcome == nil {
		t.Fatal("missing outcome")
	} else if _, ok := outcome.(createWaitFailed); !ok {
		t.Fatalf("outcome: %#v", outcome)
	}
}

func TestCopiedPlacementRegistersDowngradedPoliciesAndNotices(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	project := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["antigravity"] = core.NewHarnessProfile(core.HarnessKindAntigravity, filepath.Join(core.CurrentDataLayout().Root(), "antigravity"))
	config.Profiles["kimi"] = core.NewHarnessProfile(core.HarnessKindKimi, filepath.Join(core.CurrentDataLayout().Root(), "kimi"))
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("copied placement")
	if err != nil {
		t.Fatal(err)
	}
	googleKey, ok := config.Profiles["antigravity"].QuotaProvider().LaunchPreferenceKey()
	if !ok {
		t.Fatal("missing Google preference key")
	}
	remembered := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	seed := runtimeTestSession("remembered-google-policy", workspace.ID, core.SessionStateStopped)
	seed.HarnessKind = core.HarnessKindCodex
	seed.Subagents = &remembered
	seed.Oracle = true
	if err := store.SaveNewSession(&seed, nil, &googleKey, false); err != nil {
		t.Fatal(err)
	}
	before, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		profile, source     string
		requested, expected core.SubagentPolicyMode
		notice, extraNotice string
		// removedByEdit is a profile deleted from the saved configuration
		// after the runtime loaded it and adopted by the profile catalog:
		// placement follows the catalog's configuration, not the runtime's
		// older copy.
		removedByEdit string
		// disabledOnDisk is a profile disabled in the saved configuration
		// only, after the catalog adopted it: admission must refuse the
		// profile placement drew instead of registering a disabled one.
		disabledOnDisk, refusal string
		// pinned is the copied policy's straightforward model override.
		pinned string
	}{
		{"kimi", "kimi", core.SubagentPolicyMjolnir, core.SubagentPolicyNative, "does not support Mjolnir delegation", "", "", "", "", ""},
		{"antigravity", "antigravity", core.SubagentPolicyNative, core.SubagentPolicyNone, "Disabled native sub-agents", "", "", "", "", ""},
		// The fixture configures no straightforward choice, so admission's
		// check rules Mjolnir out and the copy draws again as Native.
		{"kimi", "missing", core.SubagentPolicyMjolnir, core.SubagentPolicyNative, "no longer configured", "does not support Mjolnir delegation", "", "", "", ""},
		// A pinned straightforward model satisfies configuration but is not
		// offered: admission's check still rules Mjolnir out, so the copy
		// prefers the native-capable profile over Antigravity (None).
		{"kimi", "missing", core.SubagentPolicyMjolnir, core.SubagentPolicyNative, "no longer configured", "does not support Mjolnir delegation", "", "", "", "gone-model"},
		// The remaining cases edit the saved configuration.
		{"antigravity", "kimi", core.SubagentPolicyNative, core.SubagentPolicyNone, "Profile kimi is no longer configured", "Disabled native sub-agents", "kimi", "", "", ""},
		{"antigravity", "antigravity", core.SubagentPolicyNative, core.SubagentPolicyNone, "", "", "", "antigravity", "was disabled or removed while this session was being placed", ""},
	} {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			t.Fatal(err)
		}
		state := parityRuntimeState(t, loaded)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := state.cancelAndWaitLifecycles(ctx); err != nil {
				t.Errorf("stop lifecycles: %v", err)
			}
		})
		catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				model := "available-model"
				return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: time.Now().Unix()}, nil
			}
		})
		catalog.SyncNow(t.Context(), &config)
		if !state.profileCatalog.Set(catalog) {
			t.Fatal("catalog already set")
		}
		backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
		backend = backend.WithProfileCatalog(catalog)
		state.installReportBackend(&backend)
		if tc.removedByEdit != "" {
			edited, err := controller.ControllerLoad()
			if err != nil {
				t.Fatal(err)
			}
			delete(edited.Config.Profiles, tc.removedByEdit)
			if err := edited.Config.Save(); err != nil {
				t.Fatal(err)
			}
			catalog.Sync(&edited.Config)
		}
		if tc.disabledOnDisk != "" {
			edited, err := controller.ControllerLoad()
			if err != nil {
				t.Fatal(err)
			}
			profile := edited.Config.Profiles[tc.disabledOnDisk]
			profile.Enabled = false
			edited.Config.Profiles[tc.disabledOnDisk] = profile
			if err := edited.Config.Save(); err != nil {
				t.Fatal(err)
			}
		}
		no := false
		policy := core.SubagentPolicy{Mode: tc.requested}
		if tc.pinned != "" {
			policy.Straightforward = &core.SubagentChoice{Model: tc.pinned}
		}
		registered, err := state.startCreateSession(t.Context(), client.CreateSessionRequest{
			ProviderOfProfile: &tc.source, Subagents: &policy, Oracle: &no, RememberLaunchChoices: true,
			CreateManagedWorktree: &no, WorkspaceID: workspace.ID, BundleID: core.RawProjectContextID(project), ProjectDirectory: &project,
			TargetTemplateID: "localhost", AdditionalMounts: []core.AdditionalMount{}, Title: "copied placement",
		})
		if tc.refusal != "" {
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("%s: registered %+v, err %v; expected a refusal with %q", tc.profile, registered.Session.ID, err, tc.refusal)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.profile, err)
		}
		var pushed []string
		state.notices.With(func(notices *[]surfaceNotice) {
			for _, entry := range *notices {
				if entry.notice.SessionID == registered.Session.ID {
					pushed = append(pushed, entry.notice.Text)
				}
			}
		})
		if registered.Session.LastProfile != tc.profile || registered.Session.Subagents == nil || registered.Session.Subagents.Mode != tc.expected {
			t.Fatalf("%s: profile=%s policy=%+v notices=%q", tc.profile, registered.Session.LastProfile, registered.Session.Subagents, pushed)
		}
		if len(pushed) != 1 || !strings.Contains(pushed[0], tc.notice) || (tc.extraNotice != "" && !strings.Contains(pushed[0], tc.extraNotice)) {
			t.Fatalf("%s: notices = %q, expected one with %q and %q", tc.source, pushed, tc.notice, tc.extraNotice)
		}
		if tc.profile == "antigravity" {
			after, err := store.LoadState()
			if err != nil {
				t.Fatal(err)
			}
			if choice, ok := after.LastOracleChoices[googleKey]; !ok || !choice {
				t.Fatalf("fallback overwrote Google Oracle preference: %v, present %v", choice, ok)
			}
		}
		if tc.profile == "kimi" || tc.source == "antigravity" {
			after, err := store.LoadState()
			if err != nil {
				t.Fatal(err)
			}
			key, ok := config.Profiles[tc.profile].QuotaProvider().LaunchPreferenceKey()
			if !ok {
				t.Fatal("missing key")
			}
			old, oldOK := before.LastSubagentPolicies[key]
			current, currentOK := after.LastSubagentPolicies[key]
			if tc.source == "antigravity" && (!oldOK || !reflect.DeepEqual(old, remembered)) {
				t.Fatalf("Google preference was not seeded: %+v %v", old, oldOK)
			}
			if oldOK != currentOK || !reflect.DeepEqual(old, current) {
				t.Fatalf("remembered policy changed: %+v -> %+v", old, current)
			}
		}
	}
}

func TestCopiedCreatePreservesUnavailableProfilesConflict(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	catalog := profilecatalog.NewProfileCatalog(t.Context())
	catalog.SyncNow(t.Context(), &config)
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("catalog already set")
	}
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)
	source := "missing"
	_, err = state.TerminalStartCreateSession(t.Context(), client.CreateSessionRequest{ProviderOfProfile: &source})
	var failure *server.ApiFailure
	if !errors.As(err, &failure) || failure.Status != http.StatusConflict {
		t.Fatalf("expected conflict, got %v", err)
	}
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	_, err = api.HTTP.StartCreateSession(t.Context(), client.CreateSessionRequest{ProviderOfProfile: &source, AdditionalMounts: []core.AdditionalMount{}})
	var httpFailure *client.HttpApiError
	if !errors.As(err, &httpFailure) || httpFailure.Status != http.StatusConflict {
		t.Fatalf("HTTP create: expected conflict, got %v", err)
	}
	for _, request := range []client.CreateSessionRequest{
		{ProviderOfProfile: &source, ProfileID: "other", AdditionalMounts: []core.AdditionalMount{}},
		{ProviderOfProfile: &source, Provider: core.QuotaProviderOpenAI{}, AdditionalMounts: []core.AdditionalMount{}},
	} {
		_, err := api.HTTP.StartCreateSession(t.Context(), request)
		var failure *client.HttpApiError
		if !errors.As(err, &failure) || failure.Status != http.StatusBadRequest {
			t.Fatalf("conflicting selectors: %v", err)
		}
	}
}

func TestCopiedPlacementRejectsChangedProfile(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"source": core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(t.TempDir(), "original"))}
	home := config.Profiles["source"].Home
	if err := os.MkdirAll(home, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			model := "model"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("catalog already set")
	}
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	for _, tc := range []struct {
		name   string
		change func(*core.HarnessProfile)
	}{
		{"removed", nil},
		{"harness", func(p *core.HarnessProfile) { p.Kind = core.HarnessKindKimi }},
		{"provider", func(p *core.HarnessProfile) {
			p.Home = filepath.Join(t.TempDir(), "proxy")
			if err := os.MkdirAll(p.Home, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(p.Home, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nbase_url = 'https://proxy.example.invalid/v1'\nenv_key = 'TEST_PROXY_API_KEY'\nwire_api = 'responses'\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edited := config
			edited.Profiles = map[string]core.HarnessProfile{}
			profile := config.Profiles["source"]
			if tc.change != nil {
				tc.change(&profile)
				edited.Profiles["source"] = profile
			}
			if err := edited.Save(); err != nil {
				t.Fatal(err)
			}
			source := "source"
			policy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
			_, err := api.HTTP.StartCreateSession(t.Context(), client.CreateSessionRequest{ProviderOfProfile: &source, Subagents: &policy, TargetTemplateID: "localhost", AdditionalMounts: []core.AdditionalMount{}})
			var failure *client.HttpApiError
			expected := "changed while"
			if tc.change == nil {
				expected = "disabled or removed"
			}
			if !errors.As(err, &failure) || failure.Status != http.StatusConflict || !strings.Contains(failure.Message, expected) || !strings.Contains(failure.Message, "Start the copy again") {
				t.Fatalf("expected profile conflict with retry guidance, got %v", err)
			}
		})
	}
}

func TestCopiedPlacementDetectsProviderFileEdit(t *testing.T) {
	home := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	identity := &server.CopiedPlacementIdentity{Profile: profile, Provider: profile.QuotaProvider()}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nbase_url = 'https://proxy.example.invalid/v1'\nenv_key = 'TEST_PROXY_API_KEY'\nwire_api = 'responses'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !copiedPlacementChanged("source", profile, identity) {
		t.Fatal("provider edit went undetected")
	}
}

func TestCopiedPlacementDoesNotWaitForOtherProviders(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{
		"source": core.NewHarnessProfile(core.HarnessKindKimi, t.TempDir()),
		"other":  core.NewHarnessProfile(core.HarnessKindDsh, t.TempDir()),
	}
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once, releaseOnce sync.Once
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(id string) profilecatalog.ProbeRun {
		return func(ctx context.Context) (core.ProfileConfig, error) {
			if id == "other" {
				defer close(finished)
				once.Do(func() { close(started) })
				select {
				case <-release:
				case <-ctx.Done():
					return core.ProfileConfig{}, ctx.Err()
				}
			}
			model := "model"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		select {
		case <-started:
			<-finished
		default:
		}
	})
	catalog.Sync(&config)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("unrelated discovery did not start")
	}
	if _, err := catalog.CapabilitiesFor(t.Context(), &config, "source"); err != nil {
		t.Fatal(err)
	}
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("catalog already set")
	}
	api := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	api = api.WithProfileCatalog(catalog)
	backend := &copiedPlacementBackend{SubagentBackend: &api, api: &api, config: &config}
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	type result struct {
		selected server.ProviderSessionSelection
		notice   *string
		err      error
	}
	resultCh := make(chan result, 1)
	go func() {
		selected, notice, err := server.ResolveCopiedSessionPlacementValidated(t.Context(), backend, &config, "source", &policy, "localhost", nil)
		resultCh <- result{selected, notice, err}
	}()
	select {
	case got := <-resultCh:
		if got.err != nil || got.notice != nil || got.selected.ProfileID != "source" {
			t.Fatalf("placement: %+v notice=%v err=%v", got.selected, got.notice, got.err)
		}
		got.selected.Reservation.Release()
		if _, checked := backend.seen["other"]; checked {
			t.Fatal("other provider was scanned")
		}
		releaseOnce.Do(func() { close(release) })
		<-finished
		all := map[string]struct{}{"source": {}, "other": {}}
		for range 2 {
			candidates, err := backend.SessionProfileCandidatesForPool(t.Context(), all)
			if err != nil || len(candidates.Offered) != 2 || len(backend.seen) != 2 {
				t.Fatalf("widened pool: candidates=%+v seen=%v err=%v", candidates, backend.seen, err)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("same-provider placement waited for unrelated discovery")
	}
}
