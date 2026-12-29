package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestPrepareMoveLaunchSite(t *testing.T) {
	if !taInChild(t, "MJ_MOVE_LAUNCH_SITE_CHILD", core.TestWorkerExecutable()) {
		return
	}
	installIsolatedWriter(t)
	for _, tc := range []struct {
		name                                             string
		crossTarget, recordedKey, templateKey, unchanged bool
		// The destination profile's custom provider takes its key from the
		// GitHub Enterprise variable the target supplies; the worker removes
		// that variable from a session that withholds GitHub credentials.
		enterpriseKey, noGithubCredentials bool
	}{
		{name: "missing login"},
		// A Move that changes nothing launches nothing, so it is not refused.
		{name: "unchanged", unchanged: true},
		{name: "recorded key", recordedKey: true},
		{name: "new target loses recorded key", crossTarget: true, recordedKey: true},
		{name: "new target supplies key", crossTarget: true, templateKey: true},
		{name: "enterprise key, credential-free session", recordedKey: true, enterpriseKey: true, noGithubCredentials: true},
		{name: "enterprise key, session with credentials", recordedKey: true, enterpriseKey: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"} {
				t.Setenv(name, "")
			}
			fixture := TestFixturesInPlaceFixtureInContainer(core.HarnessKindCodex, core.HarnessKindCodex, t.TempDir())
			defer fixture.Drop()
			c := &fixture.Controller
			profileID := InPlaceDestinationProfile
			if tc.unchanged {
				profileID = InPlaceSourceProfile
			}
			home := c.Config.Profiles[profileID].Home
			requireNoError(t, os.Remove(filepath.Join(home, "auth.json")))
			selection := InPlaceOperation(c, profileID).Selection
			source := c.State.Sessions.GetMut(selection.SessionID)
			source.ProjectDirectory = nil // A container uses the workspace checkout.
			runtime := core.TargetRuntimeSettingsFromTemplate(c.Config.Targets[source.TargetTemplateID])
			key := map[string]string{"OPENAI_API_KEY": "test-key"}
			if tc.enterpriseKey {
				requireNoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'GH_ENTERPRISE_TOKEN'\n"), 0o600))
				key = map[string]string{"GH_ENTERPRISE_TOKEN": "ghes_secret"}
				source.NoGithubCredentials = tc.noGithubCredentials
			}
			if tc.recordedKey {
				runtime.Environment = key
			}
			source.TargetRuntime = &runtime
			requireNoError(t, store.SaveSession(source))
			hasKey := tc.recordedKey
			if tc.crossTarget {
				target := parkContainerTemplate()
				if tc.templateKey {
					target.ContainerTemplate.Environment = core.EnvironmentFromMap(key)
				}
				c.Config.Targets["other"] = target
				selection.TargetTemplateID = fixtureStr("other")
				hasKey = tc.templateKey
			}
			ctx := t.Context()
			_, err := c.PrepareMoveSessionControlled(ctx, profilecatalog.NewProfileCatalog(ctx), selection, failingExecutor{}, nil, nil)
			// Cross-target moves reach the destination probe after checking the login.
			if tc.crossTarget && hasKey {
				if err == nil || !strings.Contains(err.Error(), "teardown unavailable") {
					t.Fatalf("expected destination probe, got %v", err)
				}
				return
			}
			if tc.enterpriseKey {
				// A session with credentials reaches the later steps, which
				// this fixture's engine cannot run.
				refusal, ok := core.RefusalOf(err)
				if refused := ok && refusal.Kind() == core.RefusalKindPrecondition && strings.Contains(err.Error(), "withholds GitHub credentials"); refused != tc.noGithubCredentials {
					t.Fatalf("refused for the withheld Enterprise key = %v, want %v: %v", refused, tc.noGithubCredentials, err)
				}
				return
			}
			if hasKey || tc.unchanged {
				requireNoError(t, err)
				return
			}
			refusal, ok := core.RefusalOf(err)
			if !ok || refusal.Kind() != core.RefusalKindPrecondition {
				t.Fatalf("expected missing Codex login refusal, got %v", err)
			}
			fr := refusal.Words().In(l10n.For("fr"))
			want := "le profil " + profileID + " ne peut pas être lancé sur la cible " + *selection.TargetTemplateID + " : Le fichier de connexion Codex auth.json est absent"
			if !strings.HasPrefix(fr, want) {
				t.Fatalf("expected %q, got %q", want, fr)
			}
		})
	}
}

func TestMoveWorkerSource(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	wake := newWakeTarget(t)
	var fixture InPlaceFixture
	if wake.container != nil {
		fixture = TestFixturesInPlaceFixtureInContainer(core.HarnessKindCodex, core.HarnessKindCodex, wake.container.root)
	} else {
		fixture = TestFixturesInPlaceFixture(core.HarnessKindCodex, core.HarnessKindCodex)
	}
	defer fixture.Drop()
	c := &fixture.Controller
	ctx := t.Context()
	catalog := profilecatalog.NewProfileCatalog(ctx)
	changed := InPlaceOperation(c, InPlaceDestinationProfile).Selection
	source := c.State.Sessions.GetMut(changed.SessionID)
	if wake.container != nil {
		source.ProjectDirectory = nil
	}
	requireNoError(t, store.SaveSession(source))
	prepare := func(s core.MoveSelection) (core.MovePreparation, error) {
		return c.PrepareMoveSessionControlled(ctx, catalog, s, failingExecutor{}, nil, nil)
	}
	missing := filepath.Join(t.TempDir(), "private-worker")
	requireRefusal := func(err error) {
		t.Helper()
		r, ok := core.RefusalOf(err)
		if !ok || r.Kind() != core.RefusalKindUnusable || !strings.Contains(err.Error(), "Fix or unset MJ_WORKER_BINARY") || strings.Contains(err.Error(), "private-worker") {
			t.Fatalf("expected actionable worker refusal without private path, got %v", err)
		}
	}
	// A live worker can switch profiles even if its binary is no longer available.
	t.Setenv("MJ_WORKER_BINARY", missing)
	_, err := prepare(changed)
	requireNoError(t, err)
	if wake.container != nil {
		c.Config.Targets["other"] = parkContainerTemplate()
		reconstruct := changed
		reconstruct.TargetTemplateID = fixtureStr("other")
		_, err = prepare(reconstruct)
		requireRefusal(err)
	}
	source.State = core.SessionStateParked
	requireNoError(t, store.SaveSession(source))
	_, err = prepare(InPlaceOperation(c, InPlaceSourceProfile).Selection)
	requireNoError(t, err)
	if wake.container == nil {
		// A bare target must have a host worker before the Move is accepted.
		t.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable())
		prepared, err := prepare(changed)
		requireNoError(t, err)
		t.Setenv("MJ_WORKER_BINARY", missing)
		admission := store.SessionAdmission(changed.SessionID)
		_, err = c.MoveSessionManagedControlledWithAdmission(ctx, &admission, catalog, core.MoveSessionRequest{
			Preparation: prepared, AcknowledgeInterruption: true,
		}, nil, failingExecutor{}, nil, func() {
			t.Fatal("accepted parked Move without a worker")
		}, LifecycleWorker{}, nil)
		requireRefusal(err)
		return
	}
	// The configured image changed after parking. The stopped container
	// still has the matching worker that wake will find when it starts.
	wake.container.owner = source.ID
	wake.container.setStatus("exited")
	target := parkContainerTemplate()
	target.ContainerTemplate.Platform = fixtureStr("linux/amd64")
	c.Config.Targets[source.TargetTemplateID] = target
	c.Config.Bundles[source.BundleID] = store.LocalBundle(t.TempDir())
	c.Config.Images.Bundles = map[string]map[string]string{source.BundleID: {"linux/amd64": "custom:new"}}
	_, err = c.PrepareMoveSessionControlled(ctx, catalog, changed, wake, nil, nil)
	requireNoError(t, err)
	prepared := c.PrepareWake(ctx, source.ID, wake)
	defer prepared.Close()
	requireNoError(t, prepared.Err)

	cross := TestFixturesInPlaceFixtureInContainer(core.HarnessKindCodex, core.HarnessKindClaude, t.TempDir())
	defer cross.Drop()
	selection := InPlaceOperation(&cross.Controller, InPlaceDestinationProfile).Selection
	live := cross.Controller.State.Sessions.GetMut(selection.SessionID)
	live.ProjectDirectory = nil
	requireNoError(t, store.SaveSession(live))
	_, err = cross.Controller.PrepareMoveSessionControlled(ctx, catalog, selection, failingExecutor{}, nil, nil)
	requireRefusal(err)
}
