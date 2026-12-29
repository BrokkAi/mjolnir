package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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
		registered, _, _, err := state.StartCreateSessionControlled(t.Context(), request, control, publication, nil, false, core.ContainerSizeOverride{}, false)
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
	for name, kind := range map[string]core.HarnessKind{"codex": core.HarnessKindCodex, "codex-second": core.HarnessKindCodex, "codex-proxy": core.HarnessKindCodex, "dsh": core.HarnessKindDsh, "kimi": core.HarnessKindKimi, "antigravity": core.HarnessKindAntigravity} {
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
		return client.CreateSessionRequest{RememberLaunchChoices: remember, CreateManagedWorktree: &no, Subagents: policy, WorkspaceID: workspace.ID, ProfileID: profile, BundleID: core.RawProjectContextID(project), ProjectDirectory: &project, TargetTemplateID: "localhost", AdditionalMounts: []core.AdditionalMount{}, Title: "create delegation"}
	}
	mjolnir := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	native := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	none := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	config.Subagents.Straightforward = []core.SubagentChoice{{Model: "available-model"}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	{
		publisher, publication := async.NewOneshot[async.Result[struct{}]]()
		invalidOracle := request("codex", &mjolnir, false)
		invalidOracle.OracleChoice = &core.SubagentChoice{Model: "unavailable-model"}
		_, _, _, err = state.startCreateSessionInner(t.Context(), invalidOracle, NewLifecycleControl(), publication, createDefaultsInteractive, false, nil, core.ContainerSizeOverride{}, false)
		publisher.Drop()
		if err == nil || !strings.Contains(err.Error(), "[subagents.oracle]") {
			t.Fatalf("unavailable oracle accepted: %v", err)
		}
	}
	cases := []struct {
		profile, model   string
		supplied         *core.SubagentPolicy
		effective        core.SubagentPolicy
		fallback, reason string
		remembered       *core.SubagentPolicy
		neverSetUp       bool
	}{
		// Nobody set up or asked for Mjolnir delegation: no notice, and the
		// fallback is still not remembered as a choice.
		{"codex", "", nil, native, "", "", nil, true}, {"kimi", "", nil, native, "", "", nil, true}, {"antigravity", "", nil, none, "", "", nil, true},
		{"codex", "", nil, native, "native", "[subagents.straightforward]", nil, false}, {"dsh", "", nil, native, "native", "[subagents.straightforward]", nil, false}, {"kimi", "available-model", nil, native, "native", "Kimi", nil, false}, {"kimi", "available-model", &mjolnir, native, "native", "Kimi", nil, false}, {"antigravity", "", nil, none, "none", "ask_oracle", nil, false},
		{"codex", "available-model", nil, mjolnir, "", "", &mjolnir, false}, {"codex", "unavailable-model", nil, mjolnir, "", "", &mjolnir, false}, {"codex", "available-model", &none, none, "", "", &none, false}, {"codex-second", "available-model", nil, none, "", "", &none, false}, {"codex-proxy", "available-model", nil, mjolnir, "", "", &mjolnir, false}, {"codex", "available-model", &native, native, "", "", &native, false}, {"codex-second", "available-model", nil, native, "", "", &native, false},
	}
	for _, c := range cases {
		config.Subagents.Straightforward = []core.SubagentChoice{}
		config.Subagents.Oracle = []core.SubagentChoice{{Model: "available-model"}}
		if c.neverSetUp {
			config.Subagents.Oracle = nil
		}
		if c.model != "" {
			config.Subagents.Straightforward = append(config.Subagents.Straightforward, core.SubagentChoice{Model: c.model})
		}
		if err := config.Save(); err != nil {
			t.Fatal(err)
		}
		publisher, publication := async.NewOneshot[async.Result[struct{}]]()
		control := NewLifecycleControl()
		launch := request(c.profile, c.supplied, true)
		explicitOracle := c.fallback == "" && !c.effective.UsesMjolnir() && !c.neverSetUp
		if explicitOracle {
			launch.OracleChoice = &core.SubagentChoice{Model: "available-model"}
		}
		// Auto (Primary) selected the only eligible harness. Its fallback
		// must be announced and must not replace the requested preferences.
		expected := config.Profiles[c.profile].Kind
		registered, _, notices, err := state.StartCreateSessionControlled(t.Context(), launch, control, publication, &expected, c.profile == "kimi" && c.supplied != nil, core.ContainerSizeOverride{}, false)
		notice := englishNotices(notices)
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
		if c.fallback != "" {
			if notice == nil || !strings.Contains(*notice, "mode "+c.fallback) || !strings.Contains(*notice, c.reason) {
				t.Fatalf("%s notice: %v", c.profile, notice)
			}
			if !strings.Contains(*notice, "oracle (ask_oracle) requires Mjolnir delegation") {
				t.Fatalf("fallback did not report disabled oracle: %s", *notice)
			}
			// Each notice stays in pieces, so the request that delivers it
			// words it for its reader.
			for _, created := range notices {
				if created.In(l10n.For("fr")) == created.English() {
					t.Fatalf("%s notice %q is not worded for a French reader", c.profile, created.English())
				}
			}
		} else if explicitOracle {
			if notice == nil || !strings.Contains(*notice, "oracle (ask_oracle) requires Mjolnir delegation") || !reflect.DeepEqual(persisted.OracleChoice, launch.OracleChoice) {
				t.Fatalf("%s dormant oracle: notice=%v choice=%v", c.profile, notice, persisted.OracleChoice)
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
	registered, _, notice, err := state.startCreateSessionInner(t.Context(), request("codex", nil, false), control, publication, createDefaultsHarness, false, nil, core.ContainerSizeOverride{}, false)
	if err != nil {
		publisher.Drop()
		t.Fatal(err)
	}
	if len(notice) != 0 {
		t.Fatalf("notice: %v", notice)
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

	// An external edit changes the identity used for a pinned choice. Even
	// when fallback is allowed, the first request must stop and publish the
	// new controller revision for the delegation loop.
	state.controllerLoader = controller.ControllerLoad
	if err := state.ReloadController(t.Context()); err != nil {
		t.Fatal(err)
	}
	pol := policy{state: state, catalog: catalog}
	pol.Sync(false)
	revisions := state.revisions.subscribe()
	defer revisions.Close()
	edited := config.Profiles["codex"]
	edited.Home += "-edited"
	config.Profiles["codex"] = edited
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	pinned.Straightforward = &core.SubagentChoice{Model: "available-model"}
	launch := request("codex", &pinned, false)
	create := func() (client.RegisteredSession, error) {
		publisher, publication := async.NewOneshot[async.Result[struct{}]]()
		defer publisher.Drop()
		control := NewLifecycleControl()
		defer control.RequestCancel("edited profile test cancelled")
		registered, _, _, err := state.StartCreateSessionControlled(t.Context(), launch, control, publication, nil, true, core.ContainerSizeOverride{}, false)
		return registered, err
	}
	_, err = create()
	refusal, ok = core.RefusalOf(err)
	if code, _ := refusal.Code(); !profilecatalog.IsStaleConfiguration(err) || !ok || refusal.Kind() != core.RefusalKindPrecondition || code != "" {
		t.Fatalf("expected stale precondition without fallback, got %v", err)
	}
	// Drive the real policy's revision handler synchronously in this fixture.
	if changed, err := revisions.HasChanged(); err != nil || !changed {
		t.Fatalf("missing reload revision: %v", err)
	}
	pol.Sync(false)
	live, err := catalog.Live()
	if err != nil || live.Profiles["codex"].Home != edited.Home {
		t.Fatalf("catalog did not adopt edited profile: %v", err)
	}
	registered, err = create()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(registered.Session.Subagents, &pinned) {
		t.Fatalf("changed policy: %+v", registered.Session.Subagents)
	}
	if outcome := state.waitCreateOutcome(t.Context(), registered.Session.ID); outcome == nil {
		t.Fatal("missing outcome")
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
	config.Subagents.Oracle = []core.SubagentChoice{{Model: "available-model"}}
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
		oracle              bool
	}{
		{"kimi", "kimi", core.SubagentPolicyMjolnir, core.SubagentPolicyNative, "does not support Mjolnir delegation", "oracle (ask_oracle) requires Mjolnir delegation", false},
		{"antigravity", "antigravity", core.SubagentPolicyNative, core.SubagentPolicyNone, "Disabled native sub-agents", "", false},
		{"antigravity", "antigravity", core.SubagentPolicyNative, core.SubagentPolicyNone, "Disabled native sub-agents", "oracle (ask_oracle) requires Mjolnir delegation", true},
		{"antigravity", "antigravity", core.SubagentPolicyMjolnir, core.SubagentPolicyNone, "Mjolnir delegation is unavailable", "oracle (ask_oracle) requires Mjolnir delegation", false},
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
		no := false
		policy := core.SubagentPolicy{Mode: tc.requested}
		request := client.CreateSessionRequest{
			ProviderOfProfile: &tc.source, Subagents: &policy, RememberLaunchChoices: false,
			CreateManagedWorktree: &no, WorkspaceID: workspace.ID, BundleID: core.RawProjectContextID(project), ProjectDirectory: &project,
			TargetTemplateID: "localhost", AdditionalMounts: []core.AdditionalMount{}, Title: "copied placement",
		}
		if tc.oracle {
			request.OracleChoice = &core.SubagentChoice{Model: "available-model"}
		}
		registered, err := state.startCreateSession(t.Context(), request)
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
		if tc.extraNotice == "" && strings.Contains(pushed[0], "oracle (ask_oracle)") {
			t.Fatalf("unexpected oracle notice: %q", pushed)
		}
		if tc.oracle && !reflect.DeepEqual(registered.Session.OracleChoice, request.OracleChoice) {
			t.Fatalf("copied oracle choice = %+v", registered.Session.OracleChoice)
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

type failedStartupExports struct{ delegationExports }

func (failedStartupExports) QueueStartup(context.Context, string, string, store.StartFollowup) error {
	return errors.New("startup queue unavailable")
}

// With no quota reports Antigravity is unknown (tier 1) and OpenCode is
// usage-priced (tier 5), so the original Mjolnir draw always chose Antigravity.
func TestCopiedPlacementPrefersNativeWhenMjolnirUnavailable(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	project := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["a-antigravity"] = core.NewHarnessProfile(core.HarnessKindAntigravity, filepath.Join(core.CurrentDataLayout().Root(), "anti"))
	openCodeHome := filepath.Join(core.CurrentDataLayout().Root(), "opencode")
	if err := os.MkdirAll(openCodeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(openCodeHome, "opencode.json"), []byte(`{"model":"google/gemini"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	config.Profiles["z-opencode"] = core.NewHarnessProfile(core.HarnessKindOpenCode, openCodeHome)
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	config.Subagents.Straightforward = nil
	config.Subagents.Primary = []core.SubagentChoice{{Model: "available-model"}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("copied native preference")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	state.controllerLoader = controller.ControllerLoad
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := state.cancelAndWaitLifecycles(ctx); err != nil {
			t.Error(err)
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
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, failedStartupExports{delegationExports{state}})
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)
	source := "a-antigravity"
	no := false
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	registered, err := state.startCreateSession(t.Context(), client.CreateSessionRequest{ProviderOfProfile: &source, Subagents: &policy, CreateManagedWorktree: &no, WorkspaceID: workspace.ID, BundleID: core.RawProjectContextID(project), ProjectDirectory: &project, TargetTemplateID: "localhost", AdditionalMounts: []core.AdditionalMount{}, Title: "copied native"})
	if err != nil {
		t.Fatal(err)
	}
	state.pushNotice(registered.Session.ID, "Waiting for a worker")
	publication, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	var notices []string
	var creationID uint64
	for _, notice := range publication.Metadata.Notices {
		if notice.SessionID == registered.Session.ID {
			if len(notices) == 0 {
				creationID = notice.ID
			}
			notices = append(notices, notice.Text)
		}
	}
	if !reflect.DeepEqual(publication.Metadata.CreationNoticeIDs, []uint64{creationID}) {
		t.Fatalf("creation notices %v, want only %d", publication.Metadata.CreationNoticeIDs, creationID)
	}
	if registered.Session.LastProfile != "z-opencode" || registered.Session.Subagents == nil || registered.Session.Subagents.Mode != core.SubagentPolicyNative {
		t.Fatalf("profile=%s policy=%+v notices=%q", registered.Session.LastProfile, registered.Session.Subagents, notices)
	}
	if len(notices) != 2 || notices[1] != "Waiting for a worker" || !strings.Contains(notices[0], "Mjolnir delegation is unavailable") || !strings.Contains(notices[0], "native") {
		t.Fatalf("downgrade notice: %q", notices)
	}

	// Auto (Primary) can register successfully even when applying the model fails.
	project = t.TempDir()
	primary, err := state.startCreateSession(t.Context(), client.CreateSessionRequest{
		WorkspaceID: workspace.ID, BundleID: core.RawProjectContextID(project), ProjectDirectory: &project,
		TargetTemplateID: "localhost", ManagedWorktreeWhenAvailable: true, AdditionalMounts: []core.AdditionalMount{},
		Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyNone}, Title: "auto primary",
	})
	if err != nil {
		t.Fatal(err)
	}
	publication, err = state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	notices = nil
	for _, notice := range publication.Metadata.Notices {
		if notice.SessionID == primary.Session.ID {
			notices = append(notices, notice.Text)
			if !slices.Contains(publication.Metadata.CreationNoticeIDs, notice.ID) {
				t.Errorf("notice %d missing from creation notices %v", notice.ID, publication.Metadata.CreationNoticeIDs)
			}
		}
	}
	if len(notices) != 1 || !strings.HasPrefix(notices[0], "No Git repo:") || !strings.Contains(notices[0], "applying primary model available-model failed (startup queue unavailable). Select the model manually in the session.") {
		t.Fatalf("primary creation notices: %q", notices)
	}
}

func TestPrimaryCreateRejectsChangedHarness(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, "mj_daemon::daemon::create::expected_harness") {
		return
	}
	project := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "unused-profile-home"))
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("harness continuity")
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
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	managed := false
	request := client.CreateSessionRequest{CreateManagedWorktree: &managed, Subagents: &policy, WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(project), ProjectDirectory: &project, TargetTemplateID: "localhost", Title: "harness continuity"}
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	defer publisher.Drop()
	expected := core.HarnessKindClaude
	_, _, _, err = state.StartCreateSessionControlled(t.Context(), request, NewLifecycleControl(), publication, &expected, false, core.ContainerSizeOverride{}, false)
	if err == nil || !strings.Contains(err.Error(), "harness changed") {
		t.Fatalf("expected harness mismatch, got %v", err)
	}
}

func TestCreateSessionPreservesWorkCompleteIgnoredPreference(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, "mj_daemon::daemon::create::work_complete_ignored") {
		return
	}
	project := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "unused-profile-home"))
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("work complete ignored")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
		t.Fatal("catalog already set")
	}

	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	managed := false
	for i, wantIgnored := range []bool{true, false} {
		title := "create preference"
		action := server.ControllerActionNew{
			CreateManagedWorktree: &managed,
			Subagents:             &policy,
			WorkCompleteIgnored:   wantIgnored,
			WorkspaceID:           workspace.ID,
			ProfileID:             "codex",
			BundleID:              core.RawProjectContextID(project),
			TargetID:              "localhost",
			ProjectDirectory:      &project,
			Title:                 &title,
		}
		control := phoneActionControlForAction(action)
		started := async.NewUnbounded[phoneActionStarted]()
		actionCtx, cancelAction := context.WithCancel(t.Context())
		defer cancelAction()
		actionErr := make(chan error, 1)
		go func() {
			defer started.Close()
			actionErr <- applyPhoneAction(actionCtx, &loaded, phoneActionServices{
				sessions:      &state.sessionManager,
				daemonRuntime: state,
			}, action, uint64(i+1), started, &control)
		}()
		waitCtx, cancelWait := context.WithTimeout(t.Context(), 30*time.Second)
		startedMsg, ok := started.Recv(waitCtx)
		cancelWait()
		if !ok {
			started.Close()
			control.requestCancel("create test timed out")
			cancelAction()
			if late, gotLate, _ := started.TryRecv(); gotLate {
				late.published.Drop()
			}
			select {
			case err := <-actionErr:
				t.Fatalf("wantIgnored=%v: create action did not publish session (err=%v)", wantIgnored, err)
			case <-time.After(5 * time.Second):
				t.Fatalf("wantIgnored=%v: create action timed out waiting to publish session", wantIgnored)
			}
		}
		sessionID := startedMsg.sessionID

		stored, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		record := stored.Sessions.GetShared(sessionID)
		if record == nil {
			t.Fatalf("wantIgnored=%v: stored session %s missing", wantIgnored, sessionID)
		}
		if record.WorkCompleteIgnored != wantIgnored || record.NotificationsIgnored {
			t.Fatalf("wantIgnored=%v: stored flags = (notifications=%v, work_complete=%v)",
				wantIgnored, record.NotificationsIgnored, record.WorkCompleteIgnored)
		}
		published := feedMustChanges(t, state, nil, false).Projection.Records.GetShared(sessionID)
		if published == nil || published.WorkCompleteIgnored != wantIgnored || published.NotificationsIgnored {
			t.Fatalf("wantIgnored=%v: published record = %+v", wantIgnored, published)
		}
		// Subsequent full-record saves must not clear the creation-time flag,
		// while the scoped toggle clears it cleanly.
		updated := *record
		updated.Title = "renamed"
		if err := store.SaveSession(&updated); err != nil {
			t.Fatal(err)
		}
		reloaded, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		if got := reloaded.Sessions.GetShared(sessionID); got == nil || got.WorkCompleteIgnored != wantIgnored {
			t.Fatalf("wantIgnored=%v: after SaveSession = %+v", wantIgnored, got)
		}
		if wantIgnored {
			if err := state.SetSessionNotificationsIgnored(t.Context(), sessionID, core.NotificationIgnoreChange{
				Ignored:          false,
				WorkCompleteOnly: true,
			}); err != nil {
				t.Fatal(err)
			}
			cleared, err := store.LoadState()
			if err != nil {
				t.Fatal(err)
			}
			if got := cleared.Sessions.GetShared(sessionID); got == nil || got.WorkCompleteIgnored {
				t.Fatalf("after scoped undo: work_complete_ignored = %+v, want false", got)
			}
		}

		control.requestCancel("create test cancelled")
		startedMsg.published.Drop()
		cancelAction()
		select {
		case <-actionErr: //nolint:errcheck // cancelled above; only its exit matters
		case <-time.After(30 * time.Second):
			t.Fatalf("wantIgnored=%v: applyPhoneAction did not exit after cancel", wantIgnored)
		}
	}
}

// englishNotices is creation's notices as an English reader reads them, one
// per line, or nil for none.
func englishNotices(notices []l10n.Message) *string {
	if len(notices) == 0 {
		return nil
	}
	lines := make([]string, 0, len(notices))
	for _, notice := range notices {
		lines = append(lines, notice.English())
	}
	joined := strings.Join(lines, "\n")
	return &joined
}
