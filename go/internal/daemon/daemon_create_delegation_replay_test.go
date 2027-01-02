package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestProviderSelectionForReviewerMoveKeepsHarness(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	root := core.CurrentDataLayout().Root()
	codexHome, openCodeHome := filepath.Join(root, "codex"), filepath.Join(root, "opencode")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(openCodeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(openCodeHome, "opencode.json"), []byte(`{"model":"openai/gpt-5"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{
		"codex":       core.NewHarnessProfile(core.HarnessKindCodex, codexHome),
		"opencode":    core.NewHarnessProfile(core.HarnessKindOpenCode, openCodeHome),
		"muse":        core.NewHarnessProfile(core.HarnessKindMuse, filepath.Join(root, "muse")),
		"muse-native": core.NewHarnessProfile(core.HarnessKindMuseNative, filepath.Join(root, "native", "muse")),
	}
	first, second := "example/first", "example/second"
	config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "first", Repositories: []core.ProjectRepository{
		{ID: "first", Github: &first, Destination: "first"},
		{ID: "second", Github: &second, Destination: "second"},
	}}
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	// The sessions' own target: a Move that omits its target keeps it.
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("reviewer selection")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("selection-parent", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("selection-reviewer", workspace.ID, core.SessionStateRunning)
	relation := runtimeTestSubagent(child.ID, parent.ID)
	relation.Kind = core.SubagentKindReviewer
	relation.ReviewerLaunch = &core.ReviewerLaunchConfig{ProfileID: "codex", Harness: core.HarnessKindCodex, ExecutionPolicy: core.ExecutionPolicyConfiguredApprovals}
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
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
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, Efforts: []core.SessionConfigChoice{}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	backend := NewApiBackend(runtime.sessionManager.Client(), noSessionStates, delegationExports{runtime})
	backend = backend.WithProfileCatalog(catalog)
	runtime.installReportBackend(&backend)
	candidates, err := backend.SessionProfileCandidates(t.Context(), server.CandidateHost{}, server.SessionProfileFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"codex", "opencode"} {
		if !slices.ContainsFunc(candidates.Offered, func(candidate accounts.SubagentCandidate) bool { return candidate.ProfileID == id }) || config.Profiles[id].QuotaProvider() != (core.QuotaProviderOpenAI{}) {
			t.Fatalf("%s is not an offered OpenAI candidate: %+v", id, candidates)
		}
	}
	request := client.ProviderProfileSelectionRequest{Provider: core.QuotaProviderOpenAI{}, MoveSessionID: &child.ID}
	selected, err := runtime.SelectProviderProfile(t.Context(), request)
	if err != nil || selected != "codex" {
		t.Fatalf("reviewer selection = %q, %v; want codex", selected, err)
	}
	wrong := "opencode"
	request.ProfileID = &wrong
	if _, err := runtime.SelectProviderProfile(t.Context(), request); err == nil {
		t.Fatal("reviewer move accepted an incompatible pinned harness")
	}
	request.MoveSessionID = &parent.ID
	if got, err := runtime.SelectProviderProfile(t.Context(), request); err != nil || got != wrong {
		t.Fatalf("ordinary move should accept the same provider's other harness: %q, %v", got, err)
	}
	request.Provider = core.QuotaProviderAnthropic{}
	if _, err := runtime.SelectProviderProfile(t.Context(), request); err == nil {
		t.Fatal("move accepted a pinned profile from a different provider")
	}
	museProvider := config.Profiles["muse"].QuotaProvider()
	if museProvider != config.Profiles["muse-native"].QuotaProvider() {
		t.Fatal("Muse profiles should share their provider")
	}
	for _, id := range []string{"muse", "muse-native"} {
		if !slices.ContainsFunc(candidates.Offered, func(candidate accounts.SubagentCandidate) bool { return candidate.ProfileID == id }) {
			t.Fatalf("%s is not an offered candidate: %+v", id, candidates)
		}
	}
	request.Provider, request.ProfileID = museProvider, nil
	if got, err := runtime.SelectProviderProfile(t.Context(), request); err != nil || got != "muse-native" {
		t.Fatalf("multi-root move selection = %q, %v; want muse-native", got, err)
	}
	request.MoveSessionID = &child.ID
	if _, err := runtime.SelectProviderProfile(t.Context(), request); err == nil {
		t.Fatal("reviewer selection accepted a provider with no eligible harness")
	}
	// A new session's previous account is a preference: one from another
	// provider is drawn again within the selected provider, where the
	// two-repository project leaves only Muse Code native.
	fresh := client.ProviderProfileSelectionRequest{Provider: museProvider, ProfileID: &wrong, BundleID: "project"}
	if got, err := runtime.SelectProviderProfile(t.Context(), fresh); err != nil || got != "muse-native" {
		t.Fatalf("new-session pin from another provider = %q, %v; want muse-native", got, err)
	}
}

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

// A new session's profile drawn before its target was chosen is checked again
// there. A Codex profile without auth.json whose key is spelled
// `OpenAI_Api_Key`, or a custom provider whose `env_key = "MY_KEY"` is supplied
// as `my_key`, is usable on a Windows runtime only, so another OpenAI profile
// is drawn for a POSIX target. A Move keeps the profile it names: whether it
// keeps its recorded runtime is decided when it is prepared, and the launch
// checks the profile there.
func TestPreDrawnProviderProfileIsCheckedAtTheChosenTarget(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	for _, name := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"} {
		t.Setenv(name, "")
	}
	root := core.CurrentDataLayout().Root()
	windowsOnly := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "codex-windows"))
	windowsOnly.Environment = core.EnvironmentFromMap(map[string]string{"OpenAI_Api_Key": "key"})
	signedIn := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "codex-signed-in"))
	proxy := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "codex-proxy"))
	proxy.Environment = core.EnvironmentFromMap(map[string]string{"my_key": "key"})
	for _, home := range []string{windowsOnly.Home, signedIn.Home, proxy.Home} {
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(signedIn.Home, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proxy.Home, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'MY_KEY'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MY_KEY", "")
	config := core.DefaultConfig()
	signedIn.Models = []string{"restricted-model"}
	windowsOnly.Models = []string{"available-model"}
	proxy.Models = []string{"available-model"}
	config.Profiles = map[string]core.HarnessProfile{"codex-windows": windowsOnly, "codex-signed-in": signedIn, "codex-proxy": proxy}
	config.Targets["win"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win", Os: core.SshHostOsWindows}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	config.Targets["pos"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "pos", Os: core.SshHostOsPosix}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("pre-drawn selection")
	if err != nil {
		t.Fatal(err)
	}
	moved := runtimeTestSession("moved", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&moved); err != nil {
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
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}, {Value: "restricted-model", Name: "restricted-model"}}, Efforts: []core.SessionConfigChoice{}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	backend := NewApiBackend(runtime.sessionManager.Client(), noSessionStates, delegationExports{runtime})
	backend = backend.WithProfileCatalog(catalog)
	runtime.installReportBackend(&backend)
	selectAt := func(profile, target string, move *string) (string, error) {
		provider := config.Profiles[profile].QuotaProvider()
		return runtime.SelectProviderProfile(t.Context(), client.ProviderProfileSelectionRequest{Provider: provider, ProfileID: &profile, TargetTemplateID: &target, MoveSessionID: move})
	}
	for _, move := range []*string{nil, &moved.ID} {
		for _, profile := range []string{"codex-windows", "codex-proxy"} {
			if got, err := selectAt(profile, "win", move); err != nil || got != profile {
				t.Errorf("move %v of %s to win: selected %q, %v", move != nil, profile, got, err)
			}
		}
	}
	if got, err := selectAt("codex-windows", "pos", nil); err != nil || got != "codex-signed-in" {
		t.Errorf("new session to pos: selected %q, %v; want codex-signed-in", got, err)
	}
	for _, profile := range []string{"codex-windows", "codex-proxy"} {
		if got, err := selectAt(profile, "pos", &moved.ID); err != nil || got != profile {
			t.Errorf("move of %s to pos: selected %q, %v; want the named profile", profile, got, err)
		}
	}
	// Save without reloading either the controller or catalog.
	runtime.profileCatalog.Set(catalog)
	config.Targets["win"] = config.Targets["pos"]
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	request := client.CreateSessionRequest{WorkspaceID: workspace.ID, TargetTemplateID: "win", ProfileID: "codex-windows", Provider: windowsOnly.QuotaProvider()}
	if _, err := runtime.startCreateSession(t.Context(), request); err == nil || !strings.Contains(err.Error(), "codex-windows") {
		t.Errorf("repointed target should reject Windows login before registration: %v", err)
	}
	config.Subagents.Primary = []core.SubagentChoice{{Model: "restricted-model"}}
	signedIn.Models = []string{"other-model"}
	config.Profiles["codex-signed-in"] = signedIn
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	request.Provider = nil
	request.ProfileID = ""
	if _, err := runtime.startCreateSession(t.Context(), request); err == nil || !strings.Contains(err.Error(), "restricted-model") {
		t.Errorf("primary should reject model excluded on disk before registration: %v", err)
	}
}

// A new session's previous account is kept only when a draw for the same host
// would consider it. An account the provider holds until its owner verifies
// it, or whose login the provider refused, fails at launch, so another account
// of the provider is drawn instead, before a target is chosen and at one. A
// Move that would launch such an account is refused with what to do when it
// is prepared and when it is confirmed. A Move that launches nothing is not
// refused for the account it keeps, when its choice is checked, prepared or
// confirmed.
func TestPreDrawnProviderProfileIsDrawnAgainWhenItsLoginCannotBeUsed(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	root := core.CurrentDataLayout().Root()
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{}
	for _, id := range []string{"held", "other"} {
		home := filepath.Join(root, id)
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"auth_mode":"chatgpt","last_refresh":"2026-09-25T20:00:00.000Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	}
	config.Targets["ssh-bare"] = controller.ResumeCompatibilityConfig().Targets["ssh-bare"]
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("held login")
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(root, "checkout")
	if err := os.MkdirAll(checkout, 0o700); err != nil {
		t.Fatal(err)
	}
	// moved switches to the held account; kept already uses it.
	parked := func(id, profile string) core.SessionRecord {
		session := runtimeTestSession(id, workspace.ID, core.SessionStateParked)
		session.LastProfile, session.TargetTemplateID = profile, "ssh-bare"
		session.ProjectDirectory, session.Target = &checkout, core.TargetLocatorSshBare{Host: "builder", Workspace: ".local/share/hel/workspaces/" + id}
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
		return session
	}
	moved, kept := parked("moved-session", "other"), parked("kept-session", "held")
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	runtime := parityRuntimeState(t, loaded)
	// A confirmation loads the store as the daemon does.
	runtime.controllerLoader = controller.ControllerLoad
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			model := "available-model"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, Efforts: []core.SessionConfigChoice{}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	if !runtime.profileCatalog.Set(catalog) {
		t.Fatal("profile catalog was already installed")
	}
	registry := &sessionruntime.DeliveryRegistry{}
	backend := NewApiBackend(runtime.sessionManager.Client(), noSessionStates, delegationExports{runtime})
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.WithRejectedLogins(registry)
	runtime.installReportBackend(&backend)
	held, sshBare := "held", "ssh-bare"
	// prepareMove prepares a Move as the HTTP route does.
	prepareMove := func(selection core.MoveSelection) (core.MovePreparation, error) {
		result, err := backend.PrepareMove(t.Context(), selection, true)
		switch {
		case err != nil:
			return core.MovePreparation{}, err
		case result.Failed && result.Err != nil:
			return core.MovePreparation{}, result.Err
		case result.Failed:
			return core.MovePreparation{}, errors.New("move preparation failed without a refusal")
		}
		return result.Value, nil
	}
	// hint is what a refused Move must say to do; empty when it is accepted.
	expect := func(want, hint string) {
		t.Helper()
		for _, target := range []*string{nil, &sshBare} {
			got, err := runtime.SelectProviderProfile(t.Context(), client.ProviderProfileSelectionRequest{Provider: core.QuotaProviderOpenAI{}, ProfileID: &held, TargetTemplateID: target})
			if err != nil || got != want {
				t.Errorf("target %v: selected %q, %v; want %s", target != nil, got, err, want)
			}
			got, err = runtime.SelectProviderProfile(t.Context(), client.ProviderProfileSelectionRequest{Provider: core.QuotaProviderOpenAI{}, ProfileID: &held, TargetTemplateID: target, MoveSessionID: &kept.ID})
			if err != nil || got != held {
				t.Errorf("unchanged Move, target %v: selected %q, %v; want %s", target != nil, got, err, held)
			}
			_, err = prepareMove(core.MoveSelection{SessionID: moved.ID, ProfileID: &held, TargetTemplateID: target})
			if hint == "" && err != nil {
				t.Errorf("Move preparation, target %v: %v", target != nil, err)
			}
			if hint != "" && (err == nil || !strings.Contains(err.Error(), hint)) {
				t.Errorf("Move preparation, target %v: %v; want a refusal saying %q", target != nil, err, hint)
			}
			// Named or implied, the account kept by a Move that changes
			// nothing is not launched.
			for _, profile := range []*string{&held, nil} {
				if target == nil && profile == nil {
					continue
				}
				if _, err := prepareMove(core.MoveSelection{SessionID: kept.ID, ProfileID: profile, TargetTemplateID: target}); err != nil {
					t.Errorf("unchanged Move preparation, target %v, profile %v: %v", target != nil, profile != nil, err)
				}
			}
		}
	}
	// confirm confirms the Move prepared while the account was usable.
	confirmed, err := prepareMove(core.MoveSelection{SessionID: moved.ID, ProfileID: &held, TargetTemplateID: &sshBare})
	if err != nil {
		t.Fatal(err)
	}
	confirm := func(hint string) {
		t.Helper()
		if _, err := runtime.MoveSession(t.Context(), core.MoveSessionRequest{Preparation: confirmed}); err == nil || !strings.Contains(err.Error(), hint) {
			t.Errorf("Move confirmation: %v; want a refusal saying %q", err, hint)
		}
		unchanged, err := prepareMove(core.MoveSelection{SessionID: kept.ID, ProfileID: &held, TargetTemplateID: &sshBare})
		if err != nil {
			t.Fatal(err)
		}
		if outcome, err := runtime.MoveSession(t.Context(), core.MoveSessionRequest{Preparation: unchanged}); err != nil || outcome.Outcome != "unchanged" {
			t.Errorf("unchanged Move confirmation: %+v, %v; want unchanged", outcome, err)
		}
	}
	expect(held, "")
	publish := func(page *string) {
		t.Helper()
		reports := backend.quotaReports.Lock()
		defer backend.quotaReports.Unlock()
		report := quotaReport(held, core.HarnessKindCodex, 60, 55)
		if page != nil {
			failure := "account verification required"
			report.Windows, report.Error, report.AccountVerificationURL = nil, &failure, page
		}
		(*reports)[held] = accounts.QuotaReportPublication{CacheIdentity: "held-identity", Report: &report}
	}
	page := "https://accounts.google.com/v3/signin/continue"
	publish(&page)
	expect("other", "mj quota --profile held")
	confirm("mj quota --profile held")
	publish(nil)
	expect(held, "")
	profile := config.Profiles[held]
	snapshot, err := core.LoginFingerprintReadFile(core.HarnessKindCodex, filepath.Join(profile.Home, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	refused := core.CredentialSyncResult{ProfileID: held, Trigger: &core.CredentialSyncCause{SessionID: "session-1", Ordinal: 1, Reason: core.CredentialSyncReasonAuthenticationFailure}, Outcomes: []core.CredentialSyncOutcome{{SessionID: "session-1", UnchangedLogin: snapshot, Actions: []core.CredentialSyncAction{}, StepFailures: []core.StepFailure{}}}}
	registry.Logins.Observe(&refused, &profile)
	expect("other", "mj login --profile held")
	confirm("mj login --profile held")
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
		backend := &ApiBackend{exports: delegationExports{runtime}}
		miss, err := backend.ReplaySubagent(t.Context(), "parent", relation.Kind, "unknown")
		if err != nil || miss != nil {
			t.Fatalf("unknown registration = %+v, %v", miss, err)
		}
		existing, err := backend.ReplaySubagent(t.Context(), "parent", relation.Kind, relation.RequestKey)
		if err != nil || !reflect.DeepEqual(existing, &relation) {
			t.Fatalf("HTTP replay = %+v, %v, want %+v", existing, err, relation)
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

func TestTerminalAutoPrimaryRejectsChangedHarness(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	root := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", "fresh_create_after_capacity")
	t.Setenv("MJ_TEST_HOOK_DIR", root)
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "profile"))
	if err := os.MkdirAll(filepath.Join(root, "profile"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profile", "auth.json"), []byte(`{"auth_mode":"chatgpt"}`), 0600); err != nil {
		t.Fatal(err)
	}
	config.Subagents.Primary = []core.SubagentChoice{{Model: "available-model"}}
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("auto primary harness")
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
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	state.profileCatalog.Set(catalog)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)
	project := t.TempDir()
	no := false
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	result := make(chan error, 1)
	go func() {
		_, err := state.startCreateSession(t.Context(), client.CreateSessionRequest{WorkspaceID: workspace.ID, BundleID: core.RawProjectContextID(project), ProjectDirectory: &project, TargetTemplateID: "localhost", Subagents: &policy, CreateManagedWorktree: &no, AdditionalMounts: []core.AdditionalMount{}, Title: "auto primary"})
		result <- err
	}()
	pollDaemonTest(t, daemonTestWait, "capacity admission", func() bool {
		select {
		case err := <-result:
			t.Fatalf("create failed before admission: %v", err)
		default:
		}
		_, err := os.Stat(filepath.Join(root, "fresh_create_after_capacity.reached"))
		return err == nil
	})
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(root, "profile"))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "fresh_create_after_capacity.continue"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err == nil || !strings.Contains(err.Error(), "harness changed") {
		t.Fatalf("expected harness changed, got %v", err)
	}
}

func TestMuseWorkspaceSelection(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	root := core.CurrentDataLayout().Root()
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{
		"muse":        core.NewHarnessProfile(core.HarnessKindMuse, filepath.Join(root, "muse")),
		"muse-native": core.NewHarnessProfile(core.HarnessKindMuseNative, filepath.Join(root, "native", "muse")),
	}
	first, second := "example/first", "example/second"
	config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "first", Repositories: []core.ProjectRepository{
		{ID: "first", Github: &first, Destination: "first"},
		{ID: "second", Github: &second, Destination: "second"},
	}}
	config.Bundles["single"] = core.ProjectBundle{PrimaryRepo: "first", Repositories: config.Bundles["project"].Repositories[:1]}
	config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "test"}}
	config.Subagents.Primary = []core.SubagentChoice{{Model: "available-model"}}
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	config.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "nitro"}, ContainerTemplate: core.ContainerTemplate{Image: "test"}}
	config.Targets["reconfigured"] = config.Targets["nitro"]
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("auto primary harness")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("selection-single", workspace.ID, core.SessionStateRunning)
	session.TargetTemplateID = "podman"
	session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	session.BundleID = "single"
	session.AdditionalMounts = []core.AdditionalMount{{Source: root, Destination: "/extra", Access: core.MountAccessRo}}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	// The template changed to Nitro while this Podman container was running.
	live := session
	live.ID = "selection-live"
	live.TargetTemplateID = "reconfigured"
	live.Target = core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("b", 64), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	recorded := core.TargetRuntimeSettingsFromTemplate(config.Targets["podman"])
	recorded.ContainerSettings = &core.ContainerSettings{AdditionalMounts: live.AdditionalMounts, ResourceAllocation: live.ResourceAllocation}
	live.TargetRuntime = &recorded
	if err := store.SaveSession(&live); err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	state.controllerLoader = controller.ControllerLoad
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			model := "available-model"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	state.profileCatalog.Set(catalog)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)

	provider := config.Profiles["muse"].QuotaProvider()
	for _, name := range []string{"primary", "attached", "provider"} {
		t.Run(name, func(t *testing.T) {
			req := client.CreateSessionRequest{WorkspaceID: workspace.ID, BundleID: "project", TargetTemplateID: "podman", Title: "test", Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyNone}}
			if name == "attached" {
				req.BundleID = "single"
				req.AdditionalMounts = []core.AdditionalMount{{Source: root, Destination: "/extra", Access: core.MountAccessRo}}
			}
			if name == "provider" {
				req.Provider = provider
			}
			host := server.NewSessionHost(req.TargetTemplateID, req.BundleID, req.ProjectDirectory, req.AdditionalMounts, req.NoGithubCredentials)
			pool, err := backend.SessionProfileCandidates(t.Context(), host, server.SessionProfileFilter{})
			if err != nil || len(pool.Offered) != 1 || pool.Offered[0].ProfileID != "muse-native" || len(pool.Unavailable) != 1 || pool.Unavailable[0].ProfileID != "muse" {
				t.Fatalf("pool = %+v, %v", pool, err)
			}
			got, err := state.startCreateSession(t.Context(), req)
			if err != nil || got.Session.LastProfile != "muse-native" {
				t.Fatalf("draw = %s, %v", got.Session.LastProfile, err)
			}
		})
	}
	acp := "muse"
	for _, req := range []client.ProviderProfileSelectionRequest{
		{Provider: provider, BundleID: "project"},
		{Provider: provider, BundleID: "project", ProfileID: &acp},
		{Provider: provider, HasAdditionalMounts: true, ProfileID: &acp},
	} {
		if got, err := state.SelectProviderProfile(t.Context(), req); err != nil || got != "muse-native" {
			t.Fatalf("select %+v = %q, %v", req, got, err)
		}
	}
	// A bare target opens one folder, whatever bundle or mounts the form
	// still holds, so the pinned ACP profile stays.
	bare := "localhost"
	keep := client.ProviderProfileSelectionRequest{Provider: provider, BundleID: "project", HasAdditionalMounts: true, ProfileID: &acp, TargetTemplateID: &bare}
	if got, err := state.SelectProviderProfile(t.Context(), keep); err != nil || got != acp {
		t.Fatalf("bare select = %q, %v", got, err)
	}
	for _, host := range []server.CandidateHost{
		server.NewSessionHost("localhost", "project", &root, nil, false),
		server.NewSessionHost("podman", "single", nil, nil, false),
		server.NewSessionHost("nitro", "single", nil, session.AdditionalMounts, false),
	} {
		pool, err := backend.SessionProfileCandidates(t.Context(), host, server.SessionProfileFilter{Harnesses: []core.HarnessKind{core.HarnessKindMuse}})
		if err != nil || len(pool.Offered) != 1 || pool.Offered[0].ProfileID != acp {
			t.Fatalf("one root %+v = %+v, %v", host, pool, err)
		}
	}
	checkRefusal := func(t *testing.T, err error, status int) {
		t.Helper()
		if err == nil {
			t.Fatal("expected workspace refusal")
		}
		failure := server.ApiFailureFromError(t.Context(), err)
		if failure.Status != status || failure.Words.In(l10n.For("es")) != "El ACP de Muse Code admite una sola raíz de espacio de trabajo; usa un bundle de un solo repositorio sin directorios adjuntos" {
			t.Fatalf("workspace refusal = %+v", failure)
		}
	}
	_, err = state.startCreateSession(t.Context(), client.CreateSessionRequest{WorkspaceID: workspace.ID, BundleID: "project", TargetTemplateID: "podman", Provider: provider, ProfileID: acp})
	checkRefusal(t, err, 400)
	kind := core.HarnessKindMuse
	_, err = server.ResolvePrimarySessionSelection(t.Context(), server.CandidateHost{BundleID: "project"}, &backend, nil, []core.SubagentChoice{{Model: "available-model", Harness: &kind}}, nil)
	checkRefusal(t, err, 400)
	for _, tc := range []struct {
		name, target string
		size         core.SessionResourceAllocation
	}{
		{name: "podman", target: "podman"},
		{name: "nitro", target: "nitro"},
		{name: "localhost", target: "localhost"},
		{name: "resize retaining directories", target: "podman", size: core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}},
		{name: "reconfigured-podman", target: live.TargetTemplateID},
	} {
		t.Run("move-"+tc.name, func(t *testing.T) {
			id := session.ID
			if tc.target == live.TargetTemplateID {
				id = live.ID
			}
			target := tc.target
			req := client.ProviderProfileSelectionRequest{Provider: provider, MoveSessionID: &id, TargetTemplateID: &target, ResourceAllocation: tc.size}
			if target != "localhost" {
				if got, err := state.SelectProviderProfile(t.Context(), req); err != nil || (got != "muse-native" && !(target == "nitro" && got == acp)) {
					t.Errorf("move draw = %q, %v", got, err)
				}
			}
			req.ProfileID = &acp
			got, err := state.SelectProviderProfile(t.Context(), req)
			if target == "localhost" || target == "nitro" {
				if err != nil || got != acp {
					t.Fatalf("single root move = %q, %v", got, err)
				}
			} else {
				checkRefusal(t, err, 409)
			}
		})
	}
	target := "podman"
	req := client.ProviderProfileSelectionRequest{Provider: provider, MoveSessionID: &session.ID, TargetTemplateID: &target, HasAdditionalMounts: true}
	// Only ACP refuses the workspace. Removing directories would not
	// resolve the native account's verification failure.
	report := quotaReport("muse-native", core.HarnessKindMuseNative, 60, 55)
	page := "https://example.com/verify"
	report.AccountVerificationURL = &page
	reports := backend.quotaReports.Lock()
	(*reports)["muse-native"] = accounts.QuotaReportPublication{Report: &report}
	backend.quotaReports.Unlock()
	_, err = state.SelectProviderProfile(t.Context(), req)
	if err == nil {
		t.Fatal("expected mixed refusal")
	}
	if failure := server.ApiFailureFromError(t.Context(), err); failure.Code != nil {
		t.Errorf("mixed refusal: %+v", failure)
	}

	delete(config.Profiles, "muse-native")
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	catalog.SyncNow(t.Context(), &config)
	for _, id := range []*string{nil, &acp} {
		req.ProfileID = id
		_, err := state.SelectProviderProfile(t.Context(), req)
		if err == nil {
			t.Fatal("expected workspace refusal")
		}
		failure := server.ApiFailureFromError(t.Context(), err)
		if failure.Code == nil || *failure.Code != "workspace_launch_refused" {
			t.Errorf("pinned %t: workspace refusal missing code: %+v", id != nil, failure)
		}
	}
	req.ProfileID = nil
	req.Provider = core.QuotaProviderOpenAI{}
	_, err = state.SelectProviderProfile(t.Context(), req)
	if err == nil {
		t.Fatal("expected missing provider refusal")
	}
	if failure := server.ApiFailureFromError(t.Context(), err); failure.Status != 400 || failure.Code != nil {
		t.Errorf("missing provider refusal: %+v", failure)
	}

}

// A sub-agent, oracle or reviewer borrows its parent's workspace, so a draw
// for it leaves out Muse Code ACP when that workspace has more than one root,
// read from the parent's own bundle snapshot and attached directories.
func TestMuseWorkspaceSelectionForBorrowedChildren(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	root := core.CurrentDataLayout().Root()
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{
		"muse":        core.NewHarnessProfile(core.HarnessKindMuse, filepath.Join(root, "muse")),
		"muse-native": core.NewHarnessProfile(core.HarnessKindMuseNative, filepath.Join(root, "native", "muse")),
	}
	first, second := "example/first", "example/second"
	config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "first", Repositories: []core.ProjectRepository{
		{ID: "first", Github: &first, Destination: "first"},
		{ID: "second", Github: &second, Destination: "second"},
	}}
	config.Bundles["single"] = core.ProjectBundle{PrimaryRepo: "first", Repositories: config.Bundles["project"].Repositories[:1]}
	config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "test"}}
	config.Subagents.Straightforward = []core.SubagentChoice{{Model: "available-model"}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("borrowed workspace")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	state.controllerLoader = controller.ControllerLoad
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			model := "available-model"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	state.profileCatalog.Set(catalog)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)

	native := "muse-native"
	parent := func(t *testing.T, bundle string, mounts []core.AdditionalMount) core.SessionRecord {
		t.Helper()
		created, err := state.startCreateSession(t.Context(), client.CreateSessionRequest{
			WorkspaceID: workspace.ID, BundleID: bundle, TargetTemplateID: "podman", Title: bundle,
			ProfileID: native, AdditionalMounts: mounts,
			Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir},
		})
		if err != nil {
			t.Fatal(err)
		}
		return created.Session
	}
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	choices := []core.SubagentChoice{{Model: "available-model"}}
	// Each draw must leave the ACP account out, whatever the ranking picks.
	checkDraws := func(t *testing.T, host server.CandidateHost) {
		t.Helper()
		pool, err := backend.SubagentCandidates(t.Context(), host, nil)
		if err != nil {
			t.Fatal(err)
		}
		var offered []string
		for _, candidate := range pool.Offered {
			offered = append(offered, candidate.ProfileID)
		}
		if len(offered) != 1 || offered[0] != native {
			t.Errorf("pool offered %v, unavailable %v", offered, pool.Unavailable)
		}
		reviewers, err := backend.ReviewerCandidates(t.Context(), host, nil)
		if err != nil || len(reviewers.Offered) != 1 || reviewers.Offered[0].ProfileID != native {
			t.Errorf("reviewer pool = %+v, %v", reviewers, err)
		}
		drawn := map[string]int{}
		for range 8 {
			spawn, err := server.ResolveSubagentPolicySelection(t.Context(), host, &backend, native, &policy, core.SubagentTaskTypeStraightforward)
			if err != nil {
				t.Fatal(err)
			}
			spawn.Reservation.Release()
			oracle, err := server.ResolveOracleSelection(t.Context(), host, &backend, native, choices)
			if err != nil {
				t.Fatal(err)
			}
			oracle.Reservation.Release()
			drawn["spawn "+spawn.ProfileID]++
			drawn["oracle "+oracle.ProfileID]++
		}
		if drawn["spawn "+native] != 8 || drawn["oracle "+native] != 8 {
			t.Errorf("draws = %v", drawn)
		}
	}
	extra := []core.AdditionalMount{{Source: root, Destination: "/extra", Access: core.MountAccessRo}}
	t.Run("multi-repository bundle", func(t *testing.T) {
		checkDraws(t, server.CandidateHost{SessionID: parent(t, "project", nil).ID})
	})
	t.Run("attached directory", func(t *testing.T) {
		checkDraws(t, server.CandidateHost{SessionID: parent(t, "single", extra).ID})
	})
	// editLive edits the configuration the runtime places launches with; the
	// profile catalogue keeps what it saw.
	editLive := func(edit func(live *core.Config)) {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			live := &owner.controller().Config
			live.Profiles = maps.Clone(live.Profiles)
			live.Bundles = maps.Clone(live.Bundles)
			edit(live)
			return struct{}{}
		})
	}
	t.Run("bundle edited after launch", func(t *testing.T) {
		// The parent keeps the two repositories it launched with.
		host := server.CandidateHost{SessionID: parent(t, "project", nil).ID}
		editLive(func(live *core.Config) { live.Bundles["project"] = config.Bundles["single"] })
		defer editLive(func(live *core.Config) { live.Bundles["project"] = config.Bundles["project"] })
		checkDraws(t, host)
	})
	t.Run("harness changed since the catalogue saw it", func(t *testing.T) {
		host := server.CandidateHost{SessionID: parent(t, "project", nil).ID}
		setKind := func(id string, kind core.HarnessKind) {
			editLive(func(live *core.Config) {
				profile := live.Profiles[id]
				profile.Kind = kind
				live.Profiles[id] = profile
			})
		}
		defer setKind("muse-native", core.HarnessKindMuseNative)
		defer setKind("muse", core.HarnessKindMuse)
		reasons := func(err error) map[string]string {
			t.Helper()
			var none *server.NoAvailableProfilesError
			if !errors.As(err, &none) {
				t.Fatalf("pool error = %v; want no available profile", err)
			}
			out := map[string]string{}
			for _, entry := range none.Unavailable {
				out[entry.ProfileID] = entry.Reason.English()
			}
			return out
		}
		// Changed to Muse Code ACP: the catalogue's harness no longer
		// launches it, so it is not drawn into a multi-root workspace.
		setKind("muse-native", core.HarnessKindMuse)
		_, err := backend.SubagentCandidates(t.Context(), host, nil)
		got := reasons(err)
		words := server.ApiFailureFromError(t.Context(), err).Words
		for lang, parts := range map[l10n.Language][]string{
			"en": {"no sub-agent profile is available: muse (Muse Code ACP supports one workspace root; use a single-repository bundle without attached directories); muse-native (its harness changed from muse-native to muse)"},
			"fr": {"aucun profil de sous-agent", "son harness", "une seule racine"},
			"es": {"ningún perfil de subagente", "su harness", "una sola raíz"},
		} {
			answer := words.In(l10n.For(lang))
			for _, part := range parts {
				if !strings.Contains(answer, part) {
					t.Errorf("%s missing %s in %v (%v)", lang, part, answer, err)
				}
			}
		}
		if !strings.Contains(got["muse-native"], "harness changed") || !strings.Contains(got["muse"], "one workspace root") {
			t.Fatalf("changed to Muse Code ACP: unavailable = %v", got)
		}
		// Changed from Muse Code ACP: the profile is not refused for the
		// workspace its old harness could not open.
		setKind("muse-native", core.HarnessKindMuseNative)
		setKind("muse", core.HarnessKindMuseNative)
		_, err = backend.SubagentCandidates(t.Context(), host, []core.HarnessKind{core.HarnessKindMuse})
		if got := reasons(err); len(got) != 1 || !strings.Contains(got["muse"], "harness changed") {
			t.Fatalf("changed from Muse Code ACP: unavailable = %v", got)
		}
	})
	t.Run("one root keeps the ACP account", func(t *testing.T) {
		host := server.CandidateHost{SessionID: parent(t, "single", nil).ID}
		pool, err := backend.SubagentCandidates(t.Context(), host, []core.HarnessKind{core.HarnessKindMuse})
		if err != nil || len(pool.Offered) != 1 || pool.Offered[0].ProfileID != "muse" {
			t.Fatalf("pool = %+v, %v", pool, err)
		}
	})
	t.Run("only the ACP account offers the choice", func(t *testing.T) {
		host := server.CandidateHost{SessionID: parent(t, "project", nil).ID}
		acp := core.HarnessKindMuse
		pinned := policy
		pinned.Straightforward = &core.SubagentChoice{Model: "available-model", Harness: &acp}
		spawn, err := server.ResolveSubagentPolicySelection(t.Context(), host, &backend, native, &pinned, core.SubagentTaskTypeStraightforward)
		if err == nil {
			spawn.Reservation.Release()
			t.Fatalf("spawn drew %s; want a workspace refusal", spawn.ProfileID)
		}
		failure := server.ApiFailureFromError(t.Context(), err)
		want := "reemplazo --subagent-straightforward de la sesión: El ACP de Muse Code admite una sola raíz de espacio de trabajo; usa un bundle de un solo repositorio sin directorios adjuntos"
		if failure.Status != 409 || failure.Words.In(l10n.For("es")) != want {
			t.Fatalf("spawn refusal = %+v (%q)", failure, failure.Words.In(l10n.For("es")))
		}
		oracle, err := server.ResolveOracleSelection(t.Context(), host, &backend, native, []core.SubagentChoice{*pinned.Straightforward})
		if err == nil {
			oracle.Reservation.Release()
			t.Fatalf("oracle drew %s; want a workspace refusal", oracle.ProfileID)
		}
		failure = server.ApiFailureFromError(t.Context(), err)
		if failure.Status != 400 || failure.Words.In(l10n.For("es")) != "El ACP de Muse Code admite una sola raíz de espacio de trabajo; usa un bundle de un solo repositorio sin directorios adjuntos" {
			t.Fatalf("oracle refusal = %+v", failure)
		}
	})
}

// Antigravity and DSH have no launch on a Windows host yet
// (core.TargetLaunchRefusal), so every automatic draw for a Windows runtime
// leaves them out: Auto (Primary), a single model choice (the candidate
// source model-first `mj new --model` shares), Auto (provider), and a
// sub-agent or the oracle of a session that runs there. A POSIX runtime
// still draws them. When only they could take the launch, the draw answers
// with the refusal itself.
func TestWindowsTargetSelectionLeavesOutHarnessesWithoutALaunch(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	root := core.CurrentDataLayout().Root()
	codex := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "codex"))
	codex.Environment = core.EnvironmentFromMap(map[string]string{"OPENAI_API_KEY": "key"})
	dsh := core.NewHarnessProfile(core.HarnessKindDsh, filepath.Join(root, "dsh"))
	dsh.Environment = core.EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "key"})
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{
		"antigravity":   core.NewHarnessProfile(core.HarnessKindAntigravity, filepath.Join(root, "antigravity")),
		"antigravity-2": core.NewHarnessProfile(core.HarnessKindAntigravity, filepath.Join(root, "antigravity-2")),
		"dsh":           dsh,
		"codex":         codex,
	}
	config.Targets["win"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win", Os: core.SshHostOsWindows}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	config.Targets["pos"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "pos", Os: core.SshHostOsPosix}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	config.Subagents.Primary = []core.SubagentChoice{{Model: "available-model"}}
	config.Subagents.Straightforward = []core.SubagentChoice{{Model: "available-model"}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("windows harness draws")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	state.controllerLoader = controller.ControllerLoad
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			model := "available-model"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	state.profileCatalog.Set(catalog)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)

	offered := func(t *testing.T, host server.CandidateHost) []string {
		t.Helper()
		pool, err := backend.SessionProfileCandidates(t.Context(), host, server.SessionProfileFilter{})
		if err != nil {
			t.Fatalf("pool for %+v: %v", host, err)
		}
		var ids []string
		for _, candidate := range pool.Offered {
			ids = append(ids, candidate.ProfileID)
		}
		slices.Sort(ids)
		return ids
	}
	if got := offered(t, server.NewSessionHost("pos", "", nil, nil, false)); !slices.Equal(got, []string{"antigravity", "antigravity-2", "codex", "dsh"}) {
		t.Errorf("POSIX pool offered %v", got)
	}
	if got := offered(t, server.NewSessionHost("win", "", nil, nil, false)); !slices.Equal(got, []string{"codex"}) {
		t.Errorf("Windows pool offered %v", got)
	}

	// Each draw must leave Antigravity and DSH out, whatever the ranking
	// picks.
	win := server.NewSessionHost("win", "", nil, nil, false)
	antigravityKind, dshKind := core.HarnessKindAntigravity, core.HarnessKindDsh
	several := []core.SubagentChoice{{Model: "available-model", Harness: &antigravityKind}, {Model: "available-model", Harness: &dshKind}, {Model: "available-model"}}
	single := []core.SubagentChoice{{Model: "available-model"}}
	provider := config.Profiles["codex"].QuotaProvider()
	drawn := map[string]int{}
	for range 8 {
		for name, choices := range map[string][]core.SubagentChoice{"primary": several, "model": single} {
			selected, err := server.ResolvePrimarySessionSelection(t.Context(), win, &backend, nil, choices, nil)
			if err != nil {
				t.Fatalf("%s draw for Windows: %v", name, err)
			}
			selected.Reservation.Release()
			drawn[name+" "+selected.ProfileID]++
		}
		selected, err := server.ResolveProviderSessionSelection(t.Context(), &backend, &config, provider, nil, win)
		if err != nil {
			t.Fatalf("provider draw for Windows: %v", err)
		}
		selected.Reservation.Release()
		drawn["provider "+selected.ProfileID]++
	}
	if want := map[string]int{"primary codex": 8, "model codex": 8, "provider codex": 8}; !maps.Equal(drawn, want) {
		t.Errorf("draws for Windows = %v; want %v", drawn, want)
	}
	// A POSIX runtime still draws Antigravity when the choice names it.
	selected, err := server.ResolvePrimarySessionSelection(t.Context(), server.NewSessionHost("pos", "", nil, nil, false), &backend, nil, several[:1], nil)
	if err != nil || !strings.HasPrefix(selected.ProfileID, "antigravity") {
		t.Fatalf("Antigravity draw for POSIX = %q, %v", selected.ProfileID, err)
	}
	selected.Reservation.Release()

	// Only Antigravity (two profiles, one reason) or only DSH can take the
	// launch: the draw is refused with the reason, in the reader's language.
	checkRefusal := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil {
			t.Error("expected the Windows launch refusal")
			return
		}
		failure := server.ApiFailureFromError(t.Context(), err)
		if failure.Status != 400 || !strings.Contains(failure.Message, want) || !strings.Contains(failure.Words.In(l10n.For("es")), "aún no están disponibles en destinos Windows") {
			t.Errorf("refusal = %d %q", failure.Status, failure.Words.In(l10n.For("es")))
		}
	}
	for _, choice := range several[:2] {
		refused, err := server.ResolvePrimarySessionSelection(t.Context(), win, &backend, nil, []core.SubagentChoice{choice}, nil)
		if err == nil {
			refused.Reservation.Release()
		}
		checkRefusal(t, err, "sessions are not yet supported on Windows targets")
	}
	refused, err := server.ResolveProviderSessionSelection(t.Context(), &backend, &config, config.Profiles["antigravity"].QuotaProvider(), nil, win)
	if err == nil {
		refused.Reservation.Release()
	}
	checkRefusal(t, err, "Antigravity sessions are not yet supported on Windows targets")
	// Antigravity and DSH together are refused for different reasons, so the
	// answer keeps each profile's own.
	mixed, err := server.ResolvePrimarySessionSelection(t.Context(), win, &backend, nil, several[:2], nil)
	if err == nil {
		mixed.Reservation.Release()
		t.Errorf("Antigravity and DSH draw for Windows = %q", mixed.ProfileID)
	} else {
		message := server.ApiFailureFromError(t.Context(), err).Message
		for _, want := range []string{"antigravity (Antigravity sessions are not yet supported", "antigravity-2 (Antigravity sessions are not yet supported", "dsh (DSH sessions are not yet supported"} {
			if !strings.Contains(message, want) {
				t.Errorf("mixed refusal %q lacks %q", message, want)
			}
		}
	}
	// A copy of an Antigravity session to the Windows runtime leaves the
	// provider, which holds no profile that launches there, and says why.
	for _, source := range []string{"antigravity", "removed"} {
		copied, notice, err := server.ResolveCopiedSessionPlacement(t.Context(), &backend, &config, source, nil, win)
		if err != nil || copied.ProfileID != "codex" || (source == "antigravity" && (notice == nil || !strings.Contains(notice.English(), "not yet supported on Windows"))) {
			t.Errorf("copy of %s to Windows = %q, %v, %v", source, copied.ProfileID, notice, err)
		}
		if err == nil {
			copied.Reservation.Release()
		}
	}

	// A sub-agent or the oracle of a session on the Windows runtime runs
	// there too.
	record := runtimeTestSession("windows-parent", workspace.ID, core.SessionStateRunning)
	record.TargetTemplateID, record.BundleID = "win", ""
	record.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		live := &owner.controller().State
		live.Sessions.Insert(record.ID, record)
		live.EnvironmentOwners.Insert(record.ID, record.ID)
		return struct{}{}
	})
	parent := server.CandidateHost{SessionID: record.ID}
	pool, err := backend.SubagentCandidates(t.Context(), parent, nil)
	if err != nil || len(pool.Offered) != 1 || pool.Offered[0].ProfileID != "codex" {
		t.Errorf("sub-agent pool offered %d profiles, unavailable %v, %v", len(pool.Offered), pool.Unavailable, err)
	}
	oracles := map[string]int{}
	for range 8 {
		oracle, err := server.ResolveOracleSelection(t.Context(), parent, &backend, "codex", several)
		if err != nil {
			t.Fatalf("oracle draw: %v", err)
		}
		oracle.Reservation.Release()
		oracles[oracle.ProfileID]++
	}
	if oracles["codex"] != 8 {
		t.Errorf("oracle draws for a Windows parent = %v", oracles)
	}
}

type moveDrawExports struct{ ExportRuntime }

func (moveDrawExports) CandidatePlacement(server.CandidateHost) (CandidatePlacing, error) {
	return CandidatePlacing{}, errors.New("Move draw read a second placement snapshot")
}

// A Move's draw checks profiles where the Move's launch runs. A Move that
// keeps the session's environment (in place) launches at its recorded
// runtime, so a key the session's container was given counts even after its
// template lost it; any other Move launches from the destination template. A
// Move that omits its target keeps the session's own, as preparation has it,
// rather than being checked by this machine's rules, which would refuse both
// profiles here. A Move that changes the container's size or attached
// directories rebuilds it, so it is checked from the template whichever target
// it names; the draw decides that from the same selection preparation seals.
func TestMoveDrawIsCheckedWhereTheMoveLaunches(t *testing.T) {
	if !isolatedTestStore(t, "mj_daemon::daemon::create::delegation_replay_tests") {
		return
	}
	for _, name := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "MY_KEY", "SECOND_KEY"} {
		t.Setenv(name, "")
	}
	root := core.CurrentDataLayout().Root()
	windowsOnly := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "codex-windows"))
	windowsOnly.Environment = core.EnvironmentFromMap(map[string]string{"OpenAI_Api_Key": "key"})
	proxy := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "codex-proxy"))
	for _, home := range []string{windowsOnly.Home, proxy.Home} {
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	second := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	for home, key := range map[string]string{proxy.Home: "MY_KEY", second.Home: "SECOND_KEY"} {
		config := fmt.Sprintf("model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = '%s'\n", key)
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	container := func(environment map[string]string) core.TargetTemplateLocalPodman {
		return core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "example.test/dev:1", Environment: core.EnvironmentFromMap(environment)}}
	}
	keyed := map[string]string{"MY_KEY": "key"}
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"codex-windows": windowsOnly, "codex-proxy": proxy}
	config.Profiles["second"] = second
	disabled := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "disabled"))
	disabled.Enabled = false
	config.Profiles["disabled"] = disabled
	config.Targets["second"] = container(map[string]string{"SECOND_KEY": "key"})
	config.Targets["win"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win", Os: core.SshHostOsWindows}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	config.Profiles["dsh"] = core.NewHarnessProfile(core.HarnessKindDsh, filepath.Join(root, "dsh"))
	config.Targets["unix"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "unix"}, WorkspacePrefix: ".local/share/hel/workspaces", Permissions: core.PermissionModeGuardian}
	// The session's container was created with the key; its template has
	// since lost it.
	recorded := core.TargetRuntimeSettingsFromTemplate(container(keyed))
	config.Targets["box"] = container(nil)
	config.Targets["keyed"] = container(keyed)
	config.Targets["other"] = container(nil)
	off := container(keyed)
	off.ContainerTemplate.MemoryHardLimit = ptrTo(true)
	config.Targets["off"] = off
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("move draw site")
	if err != nil {
		t.Fatal(err)
	}
	onWindows := runtimeTestSession("on-windows", workspace.ID, core.SessionStateRunning)
	onWindows.TargetTemplateID = "win"
	// The template now points at a different host, but this Move keeps the Windows runtime.
	oldWindows := runtimeTestSession("old-windows", workspace.ID, core.SessionStateRunning)
	oldWindows.TargetTemplateID = "unix"
	oldWindows.Target = core.TargetLocatorSshBare{Host: "win", Workspace: "workspaces/" + oldWindows.ID}
	windowsRuntime := core.TargetRuntimeSettingsFromTemplate(config.Targets["win"])
	oldWindows.TargetRuntime = &windowsRuntime
	boxed := func(id string, state core.SessionState) core.SessionRecord {
		session := runtimeTestSession(id, workspace.ID, state)
		session.TargetTemplateID = "box"
		session.Target = core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("b", 64), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		session.TargetRuntime = &recorded
		return session
	}
	running, stopped := boxed("boxed", core.SessionStateRunning), boxed("boxed-stopped", core.SessionStateStopped)
	// Parked containers with a size and an attached directory. One was given
	// the key its template has since lost, the other lacks the key its
	// template has, so the recorded runtime and the template never agree.
	size, mounted := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}, []core.AdditionalMount{{Source: "/data/a", Destination: "/data/a", Access: core.MountAccessRo}}
	parked := func(id, template string, runtime core.TargetRuntimeSettings) core.SessionRecord {
		session := boxed(id, core.SessionStateParked)
		session.TargetTemplateID, session.TargetRuntime = template, &runtime
		session.ResourceAllocation, session.AdditionalMounts = size, mounted
		return session
	}
	recordedKey, templateKey := parked("parked-recorded-key", "box", recorded), parked("parked-template-key", "keyed", core.TargetRuntimeSettingsFromTemplate(container(nil)))
	// A session whose runtime was turned off is refused as preparation
	// refuses it, even in place.
	turnedOff := boxed("turned-off", core.SessionStateRunning)
	turnedOff.TargetTemplateID = "off"
	config.DisabledTargets = map[string]struct{}{"off": {}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	// Both accounts work in the retained runtime of the first two sessions.
	// The edited templates allow either no accounts or only the other one.
	// The third session's retained runtime lacks the current account's key.
	resize := func(id, target string, environment map[string]string) core.SessionRecord {
		applied := core.TargetRuntimeSettingsFromTemplate(container(environment))
		applied.ContainerSettings = &core.ContainerSettings{ResourceAllocation: size, AdditionalMounts: mounted}
		session := parked(id, target, applied)
		session.State, session.LastProfile = core.SessionStateRunning, "codex-proxy"
		name, err := core.ResourceName(id)
		if err != nil {
			t.Fatal(err)
		}
		session.Target = core.TargetLocatorLocalPodman{ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "workspace"}}
		return session
	}
	both := map[string]string{"MY_KEY": "key", "SECOND_KEY": "key"}
	lost, alternate, keyless := resize("lost-key", "box", both), resize("alternate", "second", both), resize("keyless-runtime", "second", map[string]string{"SECOND_KEY": "key"})
	// An earlier unconfirmed update requires replacement. A fresh resize
	// needs neither a replacement probe nor a new login.
	alternate.TargetRuntime.ContainerSettings.UnconfirmedResize = &size
	keyless.TargetRuntime.ContainerSettings.UnconfirmedResize = &size
	live := resize("resize-keyless", "second", map[string]string{"SECOND_KEY": "key"})
	// The launch-time variable is no longer available to the daemon.
	t.Setenv("RESIZE_LAUNCH_KEY", "")
	live.TargetRuntime.EnvironmentReferences = map[string]core.EnvironmentValue{"MY_KEY": core.EnvironmentValueFromEnv{Value: "RESIZE_LAUNCH_KEY"}}
	ineligible := resize("resize-disabled", "second", both)
	ineligible.LastProfile = "disabled"
	for _, session := range []*core.SessionRecord{&live, &ineligible, &lost, &alternate, &keyless, &oldWindows, &onWindows, &running, &stopped, &turnedOff, &recordedKey, &templateKey} {
		if err := store.SaveSession(session); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	runtime := parityRuntimeState(t, loaded)
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			model := "available-model"
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, Efforts: []core.SessionConfigChoice{}, ObservedAt: time.Now().Unix()}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	backend := NewApiBackend(runtime.sessionManager.Client(), noSessionStates, moveDrawExports{delegationExports{runtime}})
	backend = backend.WithProfileCatalog(catalog)
	runtime.installReportBackend(&backend)
	t.Run("pinned recorded OS", func(t *testing.T) {
		id := "dsh"
		got, err := runtime.SelectProviderProfile(t.Context(), client.ProviderProfileSelectionRequest{Provider: config.Profiles[id].QuotaProvider(), ProfileID: &id, MoveSessionID: &oldWindows.ID})
		if err == nil || !strings.Contains(err.Error(), "DSH sessions are not yet supported on Windows") {
			t.Fatalf("pinned %q, %v; want Windows launch refusal", got, err)
		}
	})
	win, box, keyedID, other := "win", "box", "keyed", "other"
	bigger := core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	// The script dispatcher uses /bin/sh.
	if os.PathSeparator == '/' {
		dir := t.TempDir()
		core.InstallScriptOnlyFake(dir, "podman", `#!/bin/sh
case "$*" in
 "container inspect "*)
   if [ -n "$INSPECT_ERROR" ]; then echo "$INSPECT_ERROR" >&2; exit 1; fi
   echo '[{"Id":"'"$3"'","Name":"'"$3"'","Image":"sha256:image","HostConfig":{},"Mounts":[{"Type":"volume","Name":"workspace","Source":"/volume","Destination":"/workspace","RW":true},{"Type":"bind","Source":"/data/a","Destination":"/data/a","RW":false}],"Config":{"Image":"example.test/dev:1","Cmd":["sleep","infinity"],"Labels":{"dev.mj.managed":"true","dev.mj.session":"'"$TEST_SESSION"'"}},"State":{"Running":true,"Status":"running"}}]' ;;
 "image inspect "*) echo sha256:image ;;
 *) echo "--one-file-system --unlink-first --strip-components --no-recursion --occurrence" ;;
esac
`)
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		for _, tc := range []struct {
			name                         string
			session                      *core.SessionRecord
			provider, inspectError, want string
			// The error a draw that returns no account reports.
			failure string
			// The request names the session's current account, as a client
			// that revalidates a draw sends it.
			pinned bool
			// The current account has no quota headroom.
			exhausted bool
		}{
			{"live resize without a login", &live, "codex-proxy", "no replacement probe", "codex-proxy", "", false, false},
			{"pinned live resize", &live, "codex-proxy", "no replacement probe", "codex-proxy", "", true, false},
			{"live resize with wrong provider", &live, "dsh", "no replacement probe", "", "does not belong to the selected provider", true, false},
			{"live resize with disabled account", &ineligible, "disabled", "no replacement probe", "", "not eligible for this Move", true, false},
			{"lost key", &lost, "codex-proxy", "", "codex-proxy", "", false, false},
			{"another account", &alternate, "codex-proxy", "", "codex-proxy", "", false, false},
			{"another provider", &alternate, "dsh", "", "", "", false, false},
			{"query failure", &alternate, "codex-proxy", "connection refused", "", "connection refused", false, false},
			// The replacement planner checks the current account where the
			// replacement relaunches it, for a draw and a pinned request alike,
			// and the draw does not fall back to another account.
			{"current account unusable in the retained runtime", &keyless, "codex-proxy", "", "", "The variable named by `env_key`", false, false},
			{"pinned current account unusable in the retained runtime", &keyless, "codex-proxy", "", "", "The variable named by `env_key`", true, false},
			// The relaunch keeps the current account whatever its quota, as a
			// pinned or named Move does.
			{"current account without quota headroom", &lost, "codex-proxy", "", "codex-proxy", "", false, true},
			{"missing container", &alternate, "codex-proxy", "no such container", "second", "", false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("TEST_SESSION", tc.session.ID)
				t.Setenv("INSPECT_ERROR", tc.inspectError)
				if tc.exhausted {
					health := accounts.ProfileHealthShared()
					health.Lock()
					health.Health.Record(tc.session.LastProfile, "available-model", accounts.ProfileFaultQuotaExhausted, &core.TurnDiagnostic{Message: "quota exhausted"}, time.Now())
					health.Unlock()
					t.Cleanup(func() { health.Lock(); health.Health = accounts.ProfileHealth{}; health.Unlock() })
				}
				request := client.ProviderProfileSelectionRequest{Provider: config.Profiles[tc.provider].QuotaProvider(), MoveSessionID: &tc.session.ID, ResourceAllocation: bigger}
				if tc.pinned {
					request.ProfileID = &tc.session.LastProfile
				}
				got, err := runtime.SelectProviderProfile(t.Context(), request)
				switch {
				case tc.provider == "dsh" && !tc.pinned:
					refusal, _ := core.RefusalOf(err)
					if code, _ := refusal.Code(); code != "container-settings-with-profile-move" {
						t.Fatalf("got %q, %v (code %q)", got, err, code)
					}
				case tc.want == "":
					if err == nil || !strings.Contains(err.Error(), tc.failure) {
						t.Fatalf("got %q, %v; want %s", got, err, tc.failure)
					}
				default:
					if got != tc.want || err != nil {
						t.Fatalf("got %q, %v; want %q", got, err, tc.want)
					}
				}
			})
		}
	}
	swapped := []core.AdditionalMount{{Source: "/data/b", Destination: "/data/b", Access: core.MountAccessRo}}
	for _, tc := range []struct {
		name    string
		session *core.SessionRecord
		target  *string
		mounts  bool
		// The Move's settings as a client that names them sends them.
		attached *[]core.AdditionalMount
		size     core.SessionResourceAllocation
		want     string
	}{
		{name: "omitted target on Windows", session: &onWindows, want: "codex-windows"},
		{name: "named target on Windows", session: &onWindows, target: &win, want: "codex-windows"},
		{name: "omitted target in place", session: &running, want: "codex-proxy"},
		{name: "named target in place", session: &running, target: &box, want: "codex-proxy"},
		{name: "mount flag alone does not attach directories", session: &running, target: &box, mounts: true, want: "codex-proxy"},
		{name: "stopped session", session: &stopped, target: &box},
		{name: "another target without the key", session: &running, target: &other},
		{name: "another target with the key", session: &running, target: &keyedID, want: "codex-proxy"},
		{name: "turned-off runtime", session: &turnedOff},
		// A request that names the Move's size and directories is decided as
		// preparation decides it: keeping both is in place, and the recorded
		// runtime answers. Either change rebuilds the container, and the
		// template answers instead, on the same target.
		{name: "keeping size and directories", session: &recordedKey, target: &box, mounts: true, attached: &mounted, size: size, want: "codex-proxy"},
		{name: "keeping size and directories without the recorded key", session: &templateKey, target: &keyedID, mounts: true, attached: &mounted, size: size},
		{name: "resizing a container whose template lost the key", session: &recordedKey, target: &box, mounts: true, attached: &mounted, size: bigger},
		{name: "resizing a container whose template has the key", session: &templateKey, target: &keyedID, mounts: true, attached: &mounted, size: bigger, want: "codex-proxy"},
		{name: "swapping a directory of a container whose template lost the key", session: &recordedKey, target: &box, mounts: true, attached: &swapped, size: size},
		{name: "swapping a directory of a container whose template has the key", session: &templateKey, target: &keyedID, mounts: true, attached: &swapped, size: size, want: "codex-proxy"},
		{name: "detaching directories of a container whose template has the key", session: &templateKey, target: &keyedID, attached: &[]core.AdditionalMount{}, size: size, want: "codex-proxy"},
		// Omitted directories are inherited even when the size changes.
		{name: "omitted mounts keep the recorded key", session: &recordedKey, target: &box, want: "codex-proxy"},
		{name: "omitted mounts keep the runtime without a key", session: &templateKey, target: &keyedID},
		{name: "same size alone keeps the recorded key", session: &recordedKey, target: &box, size: size, want: "codex-proxy"},
		{name: "same size alone keeps the runtime without a key", session: &templateKey, target: &keyedID, size: size},
		{name: "resizing alone uses the template key", session: &templateKey, target: &keyedID, size: bigger, want: "codex-proxy"},
	} {
		profile := tc.want
		if profile == "" {
			profile = "codex-proxy"
		}
		got, err := runtime.SelectProviderProfile(t.Context(), client.ProviderProfileSelectionRequest{
			Provider: config.Profiles[profile].QuotaProvider(), TargetTemplateID: tc.target, MoveSessionID: &tc.session.ID, HasAdditionalMounts: tc.mounts,
			AdditionalMounts: tc.attached, ResourceAllocation: tc.size,
		})
		if tc.want == "" {
			if err == nil {
				t.Errorf("%s: drew %q; want no profile", tc.name, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: drew %q, %v; want %s", tc.name, got, err, tc.want)
		}
	}
	t.Run("disabled destination before capacity", func(t *testing.T) {
		_, readings := async.NewWatch(capacityReadings{})
		if !runtime.capacity.Set(capacityFeed{
			states: readings,
			collect: func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
				t.Error("probed capacity for a disabled Move destination")
				return core.DeploymentCapacityUsage{}, false, errors.New("unreachable")
			},
		}) {
			t.Fatal("capacity feed already installed")
		}
		_, err := runtime.SelectProviderProfile(t.Context(), client.ProviderProfileSelectionRequest{
			Provider:      config.Profiles["codex-proxy"].QuotaProvider(),
			MoveSessionID: &running.ID, TargetTemplateID: &turnedOff.TargetTemplateID, ClearResourceAllocation: true,
		})
		if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), "is turned off") {
			t.Fatalf("draw returned %v, want disabled runtime refusal", err)
		}
	})
}

func TestFailedLaunchRetryNoticeCommands(t *testing.T) {
	for instance, prefix := range map[string]string{"": "mj", "-qa": "mj --instance=-qa"} {
		t.Setenv(core.InstanceEnv, instance)
		got := failedLaunchRetryNotice("abc", true).English()
		for _, suffix := range []string{"", " --prompt-file ORIGINAL_PROMPT_FILE"} {
			if want := "`" + prefix + " message --session abc" + suffix + "`"; !strings.Contains(got, want) {
				t.Errorf("missing %q in %q", want, got)
			}
		}
	}
}

// #1911: a managed parent must spawn a sibling clone from the selected source directory.
func TestBareOrchestratorInheritsManagedSource(t *testing.T) {
	for _, mode := range []string{"managed", "legacy", "plain"} {
		t.Run(mode, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			repo, err := filepath.EvalSymlinks(controller.CommittedRepository(t))
			resumeMust(t, err)
			source := filepath.Join(repo, "nested")
			f := configuredCapacityCommitFixture(t, core.SessionStateRunning, func(config *core.Config, parent *core.SessionRecord) {
				config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
				config.Targets["bare"] = core.TargetTemplateLocalBare{}
				parent.TargetTemplateID = "bare"
				parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), parent.ID)}
				runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets["bare"])
				parent.TargetRuntime = &runtime
				parent.ResourceAllocation = nil
				if mode == "plain" {
					parent.ProjectDirectory = ptrTo(t.TempDir())
					return
				}
				parent.ManagedWorktree = controller.ManagedCloneSession(repo, parent.ID).ManagedWorktree
				parent.ManagedWorktree.SourceProjectDirectory = source
				if mode == "legacy" {
					parent.ProjectDirectory = ptrTo(filepath.Join(parent.ManagedWorktree.WorktreeRoot, "nested"))
					return
				}
				id, project, err := mjimport.AcceptDirectory(config.Targets["bare"], source, &core.ProcessExecutor{})
				resumeMust(t, err)
				parent.BundleID, parent.Project = id, &project
			})
			request := core.SubagentToolRequest{RequestID: "spawn", Action: core.SubagentToolActionSpawnOrchestrator{
				TaskName: "orchestrate", Instructions: "coordinate", Target: ptrTo("bare"),
			}}
			prepared := store.PreparedDelegation{Spawn: &store.PreparedSpawn{ProfileID: "codex", Model: "test", Prompt: "work"}}
			registered, err := f.state.startOrchestratorSession(t.Context(), f.session.ID, request, &prepared)
			if mode == "plain" {
				if err == nil || !strings.Contains(err.Error(), "no cloneable project") {
					t.Fatalf("expected plain directory refusal, got %v", err)
				}
				return
			}
			resumeMust(t, err)
			child, ok := f.state.SessionRecord(registered.Relation.ChildSessionID)
			if !ok || child.CreateManagedWorktree == nil || !*child.CreateManagedWorktree {
				t.Fatal("expected a managed clone registration")
			}
			// Provisioning may already have replaced the path with a descriptor.
			if got := core.SourceProjectDirectory(child.RecordCheckout()); got == nil || !core.HostPathEqual(*got, source) {
				t.Fatalf("child checkout = %#v, want source %q", child.RecordCheckout(), source)
			}
		})
	}
}

func TestBareExplicitProjectDirectory(t *testing.T) {
	for _, entry := range []string{"spawn_orchestrator", "new_at"} {
		t.Run(entry, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			project, err := filepath.EvalSymlinks(controller.CommittedRepository(t))
			resumeMust(t, err)
			f := configuredCapacityCommitFixture(t, core.SessionStateRunning, func(config *core.Config, parent *core.SessionRecord) {
				config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
				config.Targets["localhost"] = core.TargetTemplateLocalBare{}
				config.Targets["other-bare"] = core.TargetTemplateLocalBare{}
				parent.TargetTemplateID = "localhost"
				parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), parent.ID)}
				runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets["localhost"])
				parent.TargetRuntime = &runtime
				parent.ResourceAllocation = nil
				parent.ProjectDirectory = ptrTo(controller.CommittedRepository(t))
			})
			if entry == "new_at" {
				at := store.TestGit(project, []string{"rev-parse", "HEAD"})
				registered, err := f.state.startCreateSession(t.Context(), client.CreateSessionRequest{
					WorkspaceID: f.session.WorkspaceID, ProfileID: "codex", TargetTemplateID: "localhost",
					ProjectDirectory: &project, At: &at, Title: "exact checkout",
					Subagents: &core.SubagentPolicy{Mode: core.SubagentPolicyNative},
				})
				resumeMust(t, err)
				if checkout := registered.Session.Checkout; checkout == nil || checkout.Commit != at {
					t.Fatalf("checkout = %#v, want commit %s", checkout, at)
				}
				return
			}
			raw := fmt.Sprintf(`{"request_id":"spawn","created_at_ms":1,"action":{"action":"spawn_orchestrator","params":{"task_name":"orchestrate","instructions":"coordinate","target":"localhost","project_directory":%q}}}`, project)
			var request core.SubagentToolRequest
			resumeMust(t, json.Unmarshal([]byte(raw), &request))
			prepared := store.PreparedDelegation{Spawn: &store.PreparedSpawn{ProfileID: "codex", Model: "test", Prompt: "work"}}
			base := request.Action.(core.SubagentToolActionSpawnOrchestrator)
			refuse := func(name, id string, mutate func(*core.SubagentToolActionSpawnOrchestrator), want string) {
				t.Helper()
				action := base
				mutate(&action)
				req := request
				req.RequestID = id
				req.Action = action
				if _, err := f.state.startOrchestratorSession(t.Context(), f.session.ID, req, &prepared); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("%s: %v; want a refusal containing %q", name, err, want)
				}
			}
			refuse("other bare target", "spawn-other-bare", func(action *core.SubagentToolActionSpawnOrchestrator) {
				action.Target = ptrTo("other-bare")
			}, "requires the parent's target")
			refuse("repos with project_directory", "spawn-repos", func(action *core.SubagentToolActionSpawnOrchestrator) {
				action.Repos = &[]string{"https://github.com/example/p1.git"}
			}, "mutually exclusive")
			refuse("relative project_directory", "spawn-relative", func(action *core.SubagentToolActionSpawnOrchestrator) {
				action.ProjectDirectory = ptrTo("checkout")
			}, "absolute path")
			refuse("non-bare target", "spawn-non-bare", func(action *core.SubagentToolActionSpawnOrchestrator) {
				action.Target = ptrTo("podman")
			}, "require a bare target")
			at := store.TestGit(project, []string{"rev-parse", "HEAD"})
			branch := "exact-checkout"
			action := base
			action.At, action.Branch = &at, &branch
			request.Action = action
			registered, err := f.state.startOrchestratorSession(t.Context(), f.session.ID, request, &prepared)
			resumeMust(t, err)
			child, ok := f.state.SessionRecord(registered.Relation.ChildSessionID)
			if !ok || child.CreateManagedWorktree == nil || !*child.CreateManagedWorktree {
				t.Fatal("expected a managed clone registration")
			}
			if child.Checkout == nil {
				t.Fatal("expected child.Checkout to be set from at and branch")
			}
			if got := core.SourceProjectDirectory(child.RecordCheckout()); got == nil || !core.HostPathEqual(*got, project) {
				t.Fatalf("child checkout = %#v, want source %q", child.RecordCheckout(), project)
			}
		})
	}
}
