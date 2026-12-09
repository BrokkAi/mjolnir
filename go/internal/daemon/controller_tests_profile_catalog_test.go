package daemon

import (
	"context"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"testing"
)

// Hard-won: a2afafcb3: a model probe exempted its requested hidden model.
func TestAModelProbeCannotExemptAHiddenRequestedModel(t *testing.T) {
	probe := func(id string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			choices := profilecatalog.TestChoices(id)
			choices.Models = append(choices.Models, core.SessionConfigChoice{Value: "hidden", Name: "hidden"})
			return choices, nil
		}
	}
	catalog := profilecatalog.BuildProfileCatalog(t.Context(), probe, func(id, model string) profilecatalog.ProbeRun {
		return func(ctx context.Context) (core.ProfileConfig, error) {
			choices, err := probe(id)(ctx)
			if err != nil {
				return choices, err
			}
			choices.Model = &model
			return choices, nil
		}
	})
	config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
	profile := config.Profiles["p"]
	profile.Models = []string{"allowed"}
	config.Profiles["p"] = profile
	catalog.SyncNow(t.Context(), &config)
	choices, err := catalog.ModelCapabilities(t.Context(), "p", "hidden")
	if err != nil {
		t.Fatal(err)
	}
	hidden := "hidden"
	if err := server.ValidateSelectors(&choices, &hidden, nil); err == nil {
		t.Fatal("hidden model accepted")
	}
	for _, choice := range choices.Models {
		if choice.Value == "p-model" {
			return
		}
	}
	t.Fatalf("missing p-model: %#v", choices.Models)
}
