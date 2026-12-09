package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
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
