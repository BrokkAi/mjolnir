// Port of the model allow-list, admission and Muse tests in
// mj-profile-catalog/src/profile_catalog.rs. Rust's `futures::poll!` of a
// pinned future, which starts it and reports whether it is still pending, is
// a goroutine plus synctest.Wait here.

package profilecatalog

import (
	"context"
	"errors"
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
			if err := ValidateSessionSubagentPolicy(context.Background(), catalog, &config, "parent", &policy, nil); err != nil {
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

func TestRecheckProbesTheDefaultEntryBeforeItsStillOfferedModels(t *testing.T) {
	for _, tc := range []struct {
		name           string
		disabled, fail bool
	}{
		{name: "overlapping requests share one follow-up"},
		{name: "failed default leaves models alone", fail: true},
		{name: "disabled profile skips all probes", disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalogTest(t, func(t *testing.T, ctx context.Context) {
				hold := newGate(false)
				defaults := newCalls()
				// Record attempts when claimed, so serial probe execution can't hide
				// model refreshes queued behind a blocked default.
				var models []string
				catalog := build(ctx, func(profile string) ProbeRun {
					first := defaults.Add(1) == 1
					return func(ctx context.Context) (core.ProfileConfig, error) {
						choices := TestChoices(profile)
						choices.Model = nil
						choices.Models = []core.SessionConfigChoice{choice("a"), choice("b")}
						if !first {
							if err := hold.waitOpen(ctx); err != nil {
								return core.ProfileConfig{}, err
							}
							if tc.fail {
								return core.ProfileConfig{}, errors.New("default unavailable")
							}
							choices.Models = choices.Models[:1]
						}
						return choices, nil
					}
				}, func(profile, model string) ProbeRun {
					models = append(models, model)
					effort := "low"
					if defaults.Load() > 1 {
						effort = "high"
					}
					return func(context.Context) (core.ProfileConfig, error) {
						choices := TestChoices(profile)
						choices.Model = &model
						choices.Models = []core.SessionConfigChoice{choice(model)}
						choices.Efforts = []core.SessionConfigChoice{choice(effort)}
						return choices, nil
					}
				})
				config := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
				if tc.disabled {
					profile := config.Profiles["p"]
					profile.Enabled = false
					config.Profiles["p"] = profile
				}
				catalog.SyncNow(ctx, &config)
				if _, err := catalog.Capabilities(ctx, []string{"p"}); err != nil {
					t.Fatal(err)
				}
				for _, model := range []string{"a", "b"} {
					if _, err := catalog.ModelCapabilities(ctx, "p", model); err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				if !slices.Equal(models, []string{"a", "b"}) {
					t.Fatalf("initial probes %v", models)
				}
				models = nil
				checkEffort := func(want string) {
					t.Helper()
					if got, ok := catalog.CachedModelEfforts("p", "a"); !ok || !slices.Equal(choiceValues(got), []string{want}) {
						t.Fatalf("cached efforts %v, ready %v, want %s", got, ok, want)
					}
				}
				// The later rechecks may come from refusals after the running
				// probe read the provider: they share one follow-up.
				catalog.Recheck("p")
				synctest.Wait()
				catalog.Recheck("p")
				catalog.Recheck("p")
				synctest.Wait()
				if len(models) != 0 {
					t.Fatalf("premature model probes %v", models)
				}
				checkEffort("low")
				if tc.disabled {
					expectCalls(t, defaults, 1, "disabled profile")
					return
				}
				expectCalls(t, defaults, 2, "one running default refresh")
				hold.send(true)
				synctest.Wait()
				expectCalls(t, defaults, 3, "one follow-up for the later rechecks")
				if tc.fail {
					if len(models) != 0 {
						t.Fatalf("model probes after failed defaults %v", models)
					}
					checkEffort("low")
					return
				}
				// A successful default the rechecks claimed re-probes a, never b.
				// The two defaults' model passes can share a's probe.
				if len(models) == 0 || slices.ContainsFunc(models, func(model string) bool { return model != "a" }) {
					t.Fatalf("model refreshes %v, want only a", models)
				}
				checkEffort("high")
			})
		})
	}
}

// A refresh already running when a refusal arrives may have read the
// provider before the model was withdrawn: whether it succeeds or fails,
// the recheck probes the default entry again, and only a probe it claimed
// decides which model entries follow. A recheck during that probe owes one
// more, and the model entries are still re-probed after each.
func TestRecheckProbesTheDefaultAgainAfterARefreshThatPredatesIt(t *testing.T) {
	t.Run("stale refresh succeeds", func(t *testing.T) { testRecheckAfterAnOlderRefresh(t, false) })
	t.Run("stale refresh fails", func(t *testing.T) { testRecheckAfterAnOlderRefresh(t, true) })
}

func testRecheckAfterAnOlderRefresh(t *testing.T, staleFails bool) {
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		stale, fresh, again := newGate(false), newGate(false), newGate(false)
		defaults := newCalls()
		var models []string
		catalog := build(ctx, func(profile string) ProbeRun {
			call := defaults.Add(1)
			return func(ctx context.Context) (core.ProfileConfig, error) {
				choices := TestChoices(profile)
				choices.Model = nil
				choices.Models = []core.SessionConfigChoice{choice("a"), choice("b")}
				switch call {
				case 1:
				case 2:
					// Read before the withdrawal; answers after the refusal.
					if err := stale.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					if staleFails {
						return core.ProfileConfig{}, errors.New("provider unavailable")
					}
				default:
					gate := fresh
					if call > 3 {
						gate = again
					}
					if err := gate.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					choices.Models = choices.Models[:1]
				}
				return choices, nil
			}
		}, func(profile, model string) ProbeRun {
			models = append(models, model)
			return func(context.Context) (core.ProfileConfig, error) {
				choices := TestChoices(profile)
				choices.Model = &model
				choices.Models = []core.SessionConfigChoice{choice(model)}
				return choices, nil
			}
		})
		config := TestConfig([]ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(ctx, &config)
		if _, err := catalog.Capabilities(ctx, []string{"p"}); err != nil {
			t.Fatal(err)
		}
		for _, model := range []string{"a", "b"} {
			if _, err := catalog.ModelCapabilities(ctx, "p", model); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		models = nil
		offered := func() []string {
			choices, err := catalog.Capabilities(ctx, []string{"p"})
			if err != nil {
				t.Fatal(err)
			}
			return choiceValues(choices[0].Models)
		}

		catalog.refresh(func(key cacheKey, _ *core.ProfileConfig) bool { return !key.hasModel })
		synctest.Wait()
		catalog.Recheck("p")
		catalog.Recheck("p")
		synctest.Wait()
		expectCalls(t, defaults, 2, "the running refresh is not duplicated")

		stale.send(true)
		synctest.Wait()
		expectCalls(t, defaults, 3, "one fresh default probe after the stale refresh")
		if got := offered(); !slices.Equal(got, []string{"a", "b"}) {
			t.Fatalf("the older refresh served %v", got)
		}
		if len(models) != 0 {
			t.Fatalf("model probes from the older refresh %v", models)
		}
		catalog.Recheck("p")
		catalog.Recheck("p")
		synctest.Wait()
		expectCalls(t, defaults, 3, "rechecks during the fresh probe wait for it")

		fresh.send(true)
		synctest.Wait()
		if got := offered(); !slices.Equal(got, []string{"a"}) {
			t.Fatalf("fresh default served %v, want [a]", got)
		}
		expectCalls(t, defaults, 4, "one follow-up for the rechecks during the fresh probe")
		// The owed follow-up does not hold back the still-offered model.
		if !slices.Equal(models, []string{"a"}) {
			t.Fatalf("model refreshes %v while the follow-up runs, want [a]", models)
		}
		again.send(true)
		synctest.Wait()
		expectCalls(t, defaults, 4, "no default probe without another recheck")
		if !slices.Equal(models, []string{"a", "a"}) {
			t.Fatalf("model refreshes %v, want a after each fresh default", models)
		}
	})
}
