// Port of the model allow-list, admission and Muse tests in
// mj-profile-catalog/src/profile_catalog.rs. Rust's `futures::poll!` of a
// pinned future, which starts it and reports whether it is still pending, is
// a goroutine plus synctest.Wait here.

package profilecatalog

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The `models` allow-list reaches every reader through the two exits of the
// catalogue, and an edit applies without a new probe.
func TestAModelsAllowListFiltersTheSnapshotAndReadsUntilTheConfigChanges(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		probes := newCalls()
		catalog := withProbe(shutdown, func(profile string) ProbeRun {
			probes.Add(1)
			return func(context.Context) (core.ProfileConfig, error) {
				choices := TestChoices(profile)
				for index := 1; index < 4; index++ {
					choices.Models = append(choices.Models, choice("m"+strconv.Itoa(index)))
				}
				for _, value := range []string{"claude-opus", "gpt-5", "gemini-3"} {
					choices.Models = append(choices.Models, choice(value))
				}
				return choices, nil
			}
		})
		config := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindAntigravity}})
		key := config.Profiles["p"].CapabilitiesKey("p")
		snapshotModels := func() []string {
			t.Helper()
			entry := catalog.Snapshot().Get().Profiles[key]
			if entry.Choices.Kind != core.CapabilityStateReady {
				t.Fatalf("not ready: %+v", entry.Choices)
			}
			return choiceValues(entry.Choices.Value.Models)
		}
		readDefault := func() []string {
			t.Helper()
			choices, err := catalog.Capabilities(ctx, []string{"p"})
			if err != nil {
				t.Fatal(err)
			}
			return choiceValues(choices[0].Models)
		}
		setProfile := func(edit func(profile *core.HarnessProfile)) {
			profile := config.Profiles["p"]
			edit(&profile)
			config.Profiles["p"] = profile
		}
		everything := []string{"p-model", "m1", "m2", "m3", "claude-opus", "gpt-5", "gemini-3"}
		catalog.SyncNow(ctx, &config)
		if got := snapshotModels(); !slices.Equal(got, everything) {
			t.Fatalf("snapshot %v", got)
		}

		// The current model stays offered although the list omits it.
		setProfile(func(profile *core.HarnessProfile) { profile.Models = []string{"m2", "unadvertised"} })
		if config.Profiles["p"].CapabilitiesKey("p") != key {
			t.Fatal("the allow-list is not part of the cache key")
		}
		probed := probes.Load()
		catalog.SyncNow(ctx, &config)
		if got := snapshotModels(); !slices.Equal(got, []string{"p-model", "m2"}) {
			t.Fatalf("snapshot %v", got)
		}
		if got := readDefault(); !slices.Equal(got, []string{"p-model", "m2"}) {
			t.Fatalf("read %v", got)
		}
		modelRead, err := catalog.ModelCapabilities(ctx, "p", "m2")
		if err != nil {
			t.Fatal(err)
		}
		if got := choiceValues(modelRead.Models); !slices.Equal(got, []string{"p-model", "m2"}) {
			t.Fatalf("model read %v", got)
		}
		unrestricted, err := catalog.UnrestrictedCapabilities(ctx, "p")
		if err != nil {
			t.Fatal(err)
		}
		if got := choiceValues(unrestricted.Models); !slices.Equal(got, everything) {
			t.Fatalf("unrestricted %v", got)
		}
		if got := catalog.ModelOffer("p").Models; !slices.Equal(got, []string{"m2", "unadvertised"}) {
			t.Fatalf("offer %v", got)
		}
		expectCalls(t, probes, probed, "editing the allow-list does not rediscover")

		setProfile(func(profile *core.HarnessProfile) { profile.Enabled = false })
		catalog.SyncNow(ctx, &config)
		if got := readDefault(); !slices.Equal(got, []string{"p-model", "m2"}) {
			t.Fatalf("read %v", got)
		}
		if got := catalog.ModelOffer("p").Models; !slices.Equal(got, []string{"m2", "unadvertised"}) {
			t.Fatalf("offer %v", got)
		}
		setProfile(func(profile *core.HarnessProfile) { profile.Models = nil })
		catalog.SyncNow(ctx, &config)
		if got := readDefault(); !slices.Equal(got, everything) {
			t.Fatalf("read %v", got)
		}
		setProfile(func(profile *core.HarnessProfile) {
			profile.Enabled = true
			profile.ThirdPartyModels = false
		})
		catalog.SyncNow(ctx, &config)
		if got := snapshotModels(); !slices.Equal(got, []string{"p-model", "m1", "m2", "m3", "gemini-3"}) {
			t.Fatalf("snapshot %v", got)
		}
	})
}

func TestAdmissionSharesPendingMuseWarmupAndRetainsItsResult(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		probes := newCalls()
		catalog := withProbe(shutdown, CountingProbe(probes))
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}, {ID: "p", Kind: core.HarnessKindMuse}})
		selected := core.SubagentChoice{Model: "p-model"}
		config.Subagents.Straightforward = []core.SubagentChoice{selected}
		config.Subagents.Subtle = []core.SubagentChoice{selected}
		catalog.Sync(&config)
		straightforward, subtle := config.Subagents.Straightforward[0], config.Subagents.Subtle[0]
		policy := core.SubagentPolicy{
			Mode:            core.SubagentPolicyMjolnir,
			Orchestrators:   false,
			Straightforward: &straightforward,
			Subtle:          &subtle,
		}
		for range 2 {
			if err := ValidateSessionSubagentPolicy(context.Background(), catalog, &config, "parent", &policy, "localhost"); err != nil {
				t.Fatal(err)
			}
		}
		expectCalls(t, probes, 2, "one startup probe per profile across both validations")
	})
}

// Hard-won: dfbb210a5: restricted Muse reads restarted default discovery.
func TestRestrictedModelReadReusesCachedDefault(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		probes := newCalls()
		catalog := build(shutdown, CountingProbe(probes), func(id string, model string) ProbeRun {
			probes.Add(1)
			return func(context.Context) (core.ProfileConfig, error) {
				choices := TestChoices(id)
				choices.Model = &model
				return choices, nil
			}
		})
		config := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindMuse}})
		profile := config.Profiles["p"]
		profile.Models = []string{"allowed"}
		config.Profiles["p"] = profile
		catalog.SyncNow(ctx, &config)
		probes.Store(0)
		choices, err := catalog.ModelCapabilities(ctx, "p", "allowed")
		if err != nil {
			t.Fatal(err)
		}
		expectCalls(t, probes, 1, "only the model read probes")
		if !slices.Contains(choiceValues(choices.Models), "p-model") {
			t.Fatalf("models %v", choiceValues(choices.Models))
		}
	})
}

// Hard-won: 9120b5643: an explicit read of a Muse profile disabled after discovery joined its retired owner and failed.
func TestADisabledMuseProfileGetsAFreshOwnerOnRequest(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		ctx := context.Background()
		probes := newCalls()
		catalog := withProbe(shutdown, CountingProbe(probes))
		config := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindMuse}})
		catalog.SyncNow(ctx, &config)
		profile := config.Profiles["p"]
		profile.Enabled = false
		config.Profiles["p"] = profile
		catalog.SyncNow(ctx, &config)
		if _, err := catalog.fetch(ctx, &config, "p", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := catalog.fetch(ctx, &config, "p", stringPointer("p-model")); err != nil {
			t.Fatal(err)
		}
	})
}

// Hard-won: a2afafcb3: a pending read applied its starting allowlist.
func TestAPendingDiscoveryUsesTheCurrentModelsSetting(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		started := async.NewUnbounded[struct{}]()
		release := newGate(false)
		catalog := withProbe(shutdown, func(id string) ProbeRun {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				if err := started.Send(struct{}{}); err != nil {
					return core.ProfileConfig{}, err
				}
				if err := release.waitOpen(ctx); err != nil {
					return core.ProfileConfig{}, err
				}
				choices := TestChoices(id)
				choices.Models = append(choices.Models, choice("old"), choice("new"))
				return choices, nil
			}
		})
		config := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
		profile := config.Profiles["p"]
		profile.Models = []string{"old"}
		config.Profiles["p"] = profile
		catalog.Sync(&config)
		if _, ok := started.Recv(context.Background()); !ok {
			t.Fatal("the started channel closed")
		}
		type read struct {
			choices core.ProfileConfig
			err     error
		}
		reader := make(chan read, 1)
		readerConfig := cloneConfig(&config)
		go func() {
			choices, err := catalog.fetch(context.Background(), &readerConfig, "p", nil)
			reader <- read{choices: choices, err: err}
		}()
		synctest.Wait()
		profile.Models = []string{"new"}
		config.Profiles["p"] = profile
		catalog.Sync(&config)
		release.send(true)
		result := <-reader
		if result.err != nil {
			t.Fatal(result.err)
		}
		if got := choiceValues(result.choices.Models); !slices.Equal(got, []string{"p-model", "new"}) {
			t.Fatalf("models %v", got)
		}
	})
}

func TestCopiedPolicyValidationDoesNotReviveRetiredOwners(t *testing.T) {
	for _, duringEffort := range []bool{false, true} {
		name := "retired before default read"
		if duringEffort {
			name = "retired during effort read"
		}
		t.Run(name, func(t *testing.T) {
			catalogTest(t, func(t *testing.T, shutdown context.Context) {
				started := async.NewUnbounded[string]()
				release := newGate(false)
				catalog := build(shutdown, func(id string) ProbeRun {
					return func(context.Context) (core.ProfileConfig, error) {
						choices := TestChoices(id)
						choices.Models = append(choices.Models, choice("pinned"))
						return choices, nil
					}
				}, func(id, model string) ProbeRun {
					return func(ctx context.Context) (core.ProfileConfig, error) {
						if err := started.Send(id); err != nil {
							return core.ProfileConfig{}, err
						}
						if err := release.waitOpen(ctx); err != nil {
							return core.ProfileConfig{}, err
						}
						choices := TestChoices(id)
						choices.Model = &model
						return choices, nil
					}
				})
				config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
				catalog.Sync(&config)
				if _, err := catalog.CapabilitiesFor(shutdown, &config, "parent"); err != nil {
					t.Fatal(err)
				}
				old := cloneConfig(&config)
				effort := "high"
				policy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Straightforward: &core.SubagentChoice{Model: "pinned", Effort: &effort}}
				result := make(chan error, 1)
				if duringEffort {
					go func() { result <- ValidateSessionSubagentPolicyFor(shutdown, catalog, &old, "parent", &policy, "") }()
					if _, ok := started.Recv(shutdown); !ok {
						t.Fatal("model probe did not start")
					}
				}
				newer := cloneConfig(&config)
				profile := newer.Profiles["parent"]
				profile.Home += "-new"
				newer.Profiles["parent"] = profile
				catalog.Sync(&newer)
				if !duringEffort {
					go func() { result <- ValidateSessionSubagentPolicyFor(shutdown, catalog, &old, "parent", &policy, "") }()
				}
				err := <-result
				refusal, ok := core.RefusalOf(err)
				if !ok || refusal.Kind() != core.RefusalKindPrecondition {
					t.Fatalf("expected placement precondition, got %v", err)
				}
				if code, ok := refusal.Code(); ok && code == core.ChoiceUnavailableCode {
					t.Fatalf("unexpected choice-unavailable code: %s", code)
				}
				in, unlock := catalog.lock()
				oldDef, oldExists := in.definitions[old.Profiles["parent"].CapabilitiesKey("parent")]
				newDef, newExists := in.definitions[profile.CapabilitiesKey("parent")]
				if oldExists && oldDef.cancellation.Err() == nil {
					unlock()
					t.Fatal("retired owner was revived")
				}
				if !newExists || !newDef.config.Profiles["parent"].Equal(profile) {
					unlock()
					t.Fatal("current owner was overwritten")
				}
				unlock()
			})
		})
	}
}

func TestCopiedPolicyValidationDoesNotOverwriteChangedOwner(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		catalog := withProbe(shutdown, CountingProbe(newCalls()))
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.Sync(&config)
		if _, err := catalog.CapabilitiesFor(shutdown, &config, "parent"); err != nil {
			t.Fatal(err)
		}
		old := cloneConfig(&config)
		newer := cloneConfig(&config)
		profile := newer.Profiles["parent"]
		profile.Models = []string{"new-model"}
		newer.Profiles["parent"] = profile
		catalog.Sync(&newer)
		policy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Straightforward: &core.SubagentChoice{Model: "parent-model"}}
		err := ValidateSessionSubagentPolicyFor(shutdown, catalog, &old, "parent", &policy, "")
		refusal, ok := core.RefusalOf(err)
		if !ok || refusal.Kind() != core.RefusalKindPrecondition {
			t.Fatalf("expected placement precondition, got %v", err)
		}
		in, unlock := catalog.lock()
		def, found := in.definitions[profile.CapabilitiesKey("parent")]
		if !found || !def.config.Profiles["parent"].Equal(profile) {
			unlock()
			t.Fatal("current model offer was overwritten")
		}
		unlock()
	})
}
