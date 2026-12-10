package profilecatalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func credentialEntry(c *ProfileCatalog, config *core.Config, id string) entry {
	in, unlock := c.lock()
	defer unlock()
	return in.entries[cacheKey{identity: config.Profiles[id].CapabilitiesKey(id)}]
}

func TestCredentialChangesReprobeExpiredLoginAndPreserveOtherProfiles(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild("profile_catalog::tests", t.Name(), t.TempDir(), log) {
		return
	}
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls, other := newCalls(), newCalls()
		valid := false
		probe := func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				if id == "other" {
					other.Add(1)
					return core.ProfileConfig{}, DiscoveryUnsupported{}
				}
				calls.Add(1)
				if !valid {
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: &probeFailure{message: "private login error", diagnostics: "private bridge diagnostic"}}
				}
				return TestChoices(id), nil
			}
		}
		catalog := withProbe(shutdown, probe)
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}, {ID: "other", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(context.Background(), &config)
		synctest.Wait()
		if e := credentialEntry(catalog, &config, "parent"); e.kind != entryFailed || e.retryAt != nil {
			t.Fatalf("expired entry: %+v", e)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		expectCalls(t, calls, 1, "expired login has no timer")
		catalog.RereadFailed("parent")
		synctest.Wait()
		expectCalls(t, calls, 2, "a repeated refusal is still in the same episode")
		debug := strings.Join(log.AtOrAbove(slog.LevelDebug), "\n")
		if strings.Count(debug, "profile login still refused") != 1 || strings.Contains(debug, "private login error") || strings.Contains(debug, "private bridge diagnostic") {
			t.Fatalf("repeated refusal logging: %s", debug)
		}
		catalog.NotifyCredentialsChanged("other")
		synctest.Wait()
		expectCalls(t, other, 1, "unsupported discovery ignores credential changes")
		catalog.NotifyCredentialsChanged("parent")
		synctest.Wait()
		expectCalls(t, calls, 3, "changed login is tried once")
		time.Sleep(time.Hour)
		synctest.Wait()
		expectCalls(t, calls, 3, "still expired has no timer")
		events := strings.Join(log.AtOrAbove(slog.LevelWarn), "\n")
		allEvents := strings.Join(log.AtOrAbove(slog.LevelDebug), "\n")
		if strings.Contains(allEvents, "private login error") || strings.Contains(allEvents, "private bridge diagnostic") {
			t.Fatalf("login details appeared in captured logs: %s", allEvents)
		}
		if n := strings.Count(events, "profile login was refused; sign in again to rediscover it"); n != 2 {
			t.Fatalf("expired warnings = %d: %s", n, events)
		}
		valid = true
		catalog.NotifyCredentialsChanged("parent")
		synctest.Wait()
		expectCalls(t, calls, 4, "valid login is tried once")
		if e := credentialEntry(catalog, &config, "parent"); e.kind != entryReady {
			t.Fatalf("entry after sign in: %+v", e)
		}
		expectCalls(t, other, 1, "other profile remains untouched")
	})
}

func TestCredentialChangeDuringProbeDiscardsStaleFailure(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		hold := newGate(false)
		probe := func(id string) ProbeRun {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				if calls.Add(1) == 1 {
					if err := hold.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("old login")}
				}
				return TestChoices(id), nil
			}
		}
		catalog := withProbe(shutdown, probe)
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.Sync(&config)
		synctest.Wait()
		expectCalls(t, calls, 1, "first probe in flight")
		catalog.NotifyCredentialsChanged("parent")
		hold.send(true)
		synctest.Wait()
		expectCalls(t, calls, 2, "stale failure triggers one follow-up")
		if e := credentialEntry(catalog, &config, "parent"); e.kind != entryReady {
			t.Fatalf("follow-up did not settle ready: %+v", e)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		expectCalls(t, calls, 2, "no further probes")
	})
}

func TestTransientRetriesAndReportsTransitionToExpiredLogin(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild("profile_catalog::tests", t.Name(), t.TempDir(), log) {
		return
	}
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		probe := func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				n := calls.Add(1)
				if n <= 3 {
					return core.ProfileConfig{}, fmt.Errorf("temporary failure %d", n)
				}
				return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
			}
		}
		catalog := withProbe(shutdown, probe)
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(context.Background(), &config)
		synctest.Wait()
		for i := 0; i < 3; i++ {
			time.Sleep(retryDelays[i])
			synctest.Wait()
			expectCalls(t, calls, int64(i+2), "backoff retry")
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		expectCalls(t, calls, 4, "expired transition stops retries")
		warns := strings.Join(log.AtOrAbove(slog.LevelWarn), "\n")
		for _, message := range []string{" message=profile discovery failed profile=", "profile login was refused; sign in again to rediscover it"} {
			if n := strings.Count(warns, message); n != 1 {
				t.Fatalf("warning %q count %d, want 1: %s", message, n, warns)
			}
		}
		if strings.Contains(warns, " message=profile discovery still failing") {
			t.Fatalf("repeat failures logged above Debug: %s", warns)
		}
		events := strings.Join(log.AtOrAbove(slog.LevelDebug), "\n")
		for message, want := range map[string]int{" message=profile discovery failed profile=": 1, " message=profile discovery still failing": 2, "profile login was refused; sign in again to rediscover it": 1} {
			if n := strings.Count(events, message); n != want {
				t.Fatalf("%q count %d want %d: %s", message, n, want, events)
			}
		}
	})
}

func TestExpiredLoginKeepsCachedChoicesUntilCredentialRefresh(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild("profile_catalog::tests", t.Name(), t.TempDir(), log) {
		return
	}
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		hold := newGate(false)
		probe := func(id string) ProbeRun {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				switch calls.Add(1) {
				case 1:
					return core.ProfileConfig{Model: stringPointer("old"), ObservedAt: time.Now().Add(-2 * time.Hour).Unix()}, nil
				case 2:
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: &probeFailure{message: "private login error", diagnostics: "private bridge diagnostic"}}
				case 3:
					return core.ProfileConfig{Model: stringPointer("renewed"), ObservedAt: time.Now().Add(-2 * time.Hour).Unix()}, nil
				case 4:
					if err := hold.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("stale login")}
				default:
					return core.ProfileConfig{Model: stringPointer("latest"), ObservedAt: time.Now().Unix()}, nil
				}
			}
		}
		catalog := withProbe(shutdown, probe)
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		catalog.SyncNow(context.Background(), &config)
		time.Sleep(refreshCheckInterval)
		synctest.Wait()
		expectCalls(t, calls, 2, "expired choices refreshed once")
		if e := credentialEntry(catalog, &config, "parent"); e.kind != entryReady || !modelIs(e.choices.Model, "old") {
			t.Fatalf("old choices not served: %+v", e)
		}
		served, err := catalog.UnrestrictedCapabilities(context.Background(), "parent")
		if err != nil || !modelIs(served.Model, "old") {
			t.Fatalf("cached choices read = %+v, %v", served, err)
		}
		warns := strings.Join(log.AtOrAbove(slog.LevelWarn), "\n")
		if strings.Count(warns, "profile login was refused; sign in again to rediscover it") != 1 || strings.Contains(warns, "diagnostics") || strings.Contains(warns, "private bridge diagnostic") || strings.Contains(warns, "private login error") || strings.Contains(warns, " error=") {
			t.Fatalf("login warning leaked diagnostics or missing: %s", warns)
		}
		debug := strings.Join(log.AtOrAbove(slog.LevelDebug), "\n")
		if strings.Contains(debug, "private bridge diagnostic") || strings.Contains(debug, "private login error") || strings.Contains(debug, "profile login refusal details") {
			t.Fatalf("login details appeared in captured logs: %s", debug)
		}
		time.Sleep(4 * refreshCheckInterval)
		synctest.Wait()
		expectCalls(t, calls, 2, "refused login suppresses expiry refreshes")
		catalog.NotifyCredentialsChanged("parent")
		synctest.Wait()
		expectCalls(t, calls, 3, "changed login refreshes once")
		if e := credentialEntry(catalog, &config, "parent"); e.kind != entryReady || !modelIs(e.choices.Model, "renewed") {
			t.Fatalf("renewed choices not served: %+v", e)
		}
		in, unlock := catalog.lock()
		refused := in.loginRefused(cacheKey{identity: config.Profiles["parent"].CapabilitiesKey("parent")})
		unlock()
		if refused {
			t.Fatal("successful refresh did not end failure episode")
		}
		time.Sleep(refreshCheckInterval)
		synctest.Wait()
		expectCalls(t, calls, 4, "next expiry refresh is in flight")
		catalog.NotifyCredentialsChanged("parent")
		hold.send(true)
		synctest.Wait()
		expectCalls(t, calls, 5, "stale refresh failure causes one follow-up")
		if e := credentialEntry(catalog, &config, "parent"); e.kind != entryReady || !modelIs(e.choices.Model, "latest") {
			t.Fatalf("follow-up choices not served: %+v", e)
		}
		time.Sleep(4 * refreshCheckInterval)
		synctest.Wait()
		expectCalls(t, calls, 5, "no extra refresh")
		warns = strings.Join(log.AtOrAbove(slog.LevelWarn), "\n")
		if n := strings.Count(warns, "profile login was refused; sign in again to rediscover it"); n != 1 {
			t.Fatalf("stale failure was reported: %s", warns)
		}
	})
}

func TestCredentialChangeDuringSuccessfulProbeRefreshesChoices(t *testing.T) {
	for _, ready := range []bool{false, true} {
		name := "pending"
		if ready {
			name = "ready"
		}
		t.Run(name, func(t *testing.T) {
			catalogTest(t, func(t *testing.T, shutdown context.Context) {
				calls := newCalls()
				first, follow := newGate(false), newGate(false)
				probe := func(id string) ProbeRun {
					return func(ctx context.Context) (core.ProfileConfig, error) {
						n := calls.Add(1)
						choices := func(model string) core.ProfileConfig {
							if !ready {
								return core.ProfileConfig{Model: stringPointer("shared"), Models: []core.SessionConfigChoice{choice("shared")}, Efforts: []core.SessionConfigChoice{choice(model)}, ObservedAt: time.Now().Unix()}
							}
							return core.ProfileConfig{Model: stringPointer(model), ObservedAt: time.Now().Unix()}
						}
						if ready {
							if n == 1 {
								return choices("old"), nil
							}
							n--
						}
						if n == 1 {
							if err := first.waitOpen(ctx); err != nil {
								return core.ProfileConfig{}, err
							}
							return choices("stale"), nil
						}
						if err := follow.waitOpen(ctx); err != nil {
							return core.ProfileConfig{}, err
						}
						return choices("fresh"), nil
					}
				}
				catalog := withProbe(shutdown, probe)
				config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
				if ready {
					catalog.SyncNow(context.Background(), &config)
					catalog.refresh(everyEntry)
				} else {
					catalog.Sync(&config)
				}
				synctest.Wait()
				wantCalls := int64(1)
				if ready {
					wantCalls++
				}
				expectCalls(t, calls, wantCalls, "probe is gated in flight")
				catalog.NotifyCredentialsChanged("parent")
				first.send(true)
				synctest.Wait()
				expectCalls(t, calls, wantCalls+1, "one follow-up is gated")
				var readResult = make(chan core.ProfileConfig, 1)
				var readErr = make(chan error, 1)
				if ready {
					served, err := catalog.UnrestrictedCapabilities(context.Background(), "parent")
					if err != nil || !modelIs(served.Model, "old") {
						t.Fatalf("while refresh runs got %+v, %v", served, err)
					}
				} else {
					if e := credentialEntry(catalog, &config, "parent"); e.kind != entryPending {
						t.Fatalf("stale success settled: %+v", e)
					}
					identity := config.Profiles["parent"].CapabilitiesKey("parent")
					in, unlock := catalog.lock()
					_, seeded := in.entries[newCacheKey(identity, stringPointer("shared"))]
					unlock()
					if seeded {
						t.Fatal("stale success seeded a model entry")
					}
					go func() {
						choices, err := catalog.UnrestrictedCapabilities(context.Background(), "parent")
						readResult <- choices
						readErr <- err
					}()
					synctest.Wait()
					select {
					case got := <-readResult:
						t.Fatalf("reader received stale choices: %+v", got)
					default:
					}
				}
				follow.send(true)
				synctest.Wait()
				if ready {
					served, err := catalog.UnrestrictedCapabilities(context.Background(), "parent")
					if err != nil || !modelIs(served.Model, "fresh") {
						t.Fatalf("follow-up result %+v, %v", served, err)
					}
				} else {
					served, err := <-readResult, <-readErr
					if err != nil || !modelIs(served.Model, "shared") || len(served.Efforts) != 1 || served.Efforts[0].Value != "fresh" {
						t.Fatalf("follow-up result %+v, %v", served, err)
					}
					identity := config.Profiles["parent"].CapabilitiesKey("parent")
					in, unlock := catalog.lock()
					modelEntry, ok := in.entries[newCacheKey(identity, stringPointer("shared"))]
					unlock()
					if !ok || modelEntry.kind != entryReady || len(modelEntry.choices.Efforts) != 1 || modelEntry.choices.Efforts[0].Value != "fresh" {
						t.Fatalf("model seeded from stale choices: %+v", modelEntry)
					}
				}
				time.Sleep(4 * refreshCheckInterval)
				synctest.Wait()
				expectCalls(t, calls, wantCalls+1, "no further probes")
			})
		})
	}
}

func TestHomeWatchWaitsForAnotherEditAfterLoginRefusal(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "first")
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		calls := newCalls()
		probe := func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				n := calls.Add(1)
				if n == 2 {
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired login")}
				}
				choices, err := readHomeChoices(homes, id)
				choices.Models = nil // One served entry makes every count a home-watch launch.
				choices.ObservedAt = time.Now().Unix()
				return choices, err
			}
		}
		catalog := withProbe(shutdown, probe)
		catalog.SyncNow(context.Background(), &config)
		catalog.watchHomes()
		expectCalls(t, calls, 1, "startup and baseline")
		writeHomeModel(t, root, "solo", "second")
		catalog.watchHomes()
		waitRefreshed(t, catalog)
		expectCalls(t, calls, 2, "edited home refresh was refused")
		served, err := catalog.UnrestrictedCapabilities(context.Background(), "solo")
		if err != nil || !modelIs(served.Model, "first") {
			t.Fatalf("old choices = %+v, %v", served, err)
		}
		for range 4 {
			time.Sleep(homeEditRetryWait + homeWatchInterval)
			catalog.watchHomes()
			waitRefreshed(t, catalog)
			expectCalls(t, calls, 2, "unchanged refused home is not retried")
		}
		writeHomeModel(t, root, "solo", "third")
		catalog.watchHomes()
		waitRefreshed(t, catalog)
		expectCalls(t, calls, 3, "new edit refreshes once")
		served, err = catalog.UnrestrictedCapabilities(context.Background(), "solo")
		if err != nil || !modelIs(served.Model, "third") {
			t.Fatalf("new choices = %+v, %v", served, err)
		}
	})
}

func TestMissingAPIKeyStopsRealDiscoveryRetries(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild("profile_catalog::tests", t.Name(), t.TempDir(), log) {
		return
	}
	if !core.HostRunsWorkers {
		t.Skip("host cannot run discovery workers")
	}
	t.Setenv("DEEPSEEK_API_KEY", "")
	home := t.TempDir()
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		config := core.DefaultConfig()
		config.Profiles["missing-key-test"] = core.NewHarnessProfile(core.HarnessKindDsh, home)
		catalog := NewProfileCatalog(shutdown)
		catalog.SyncNow(context.Background(), &config)
		e := credentialEntry(catalog, &config, "missing-key-test")
		if e.kind != entryFailed || e.failure != failureExpiredLogin || e.retryAt != nil {
			t.Fatalf("missing API key entry: %+v", e)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		after := credentialEntry(catalog, &config, "missing-key-test")
		if after.kind != entryFailed || after.attempt != e.attempt || after.retryAt != nil {
			t.Fatalf("missing API key was re-probed: before %+v, after %+v", e, after)
		}
	})
}

func TestDisabledProfileContinuesARequestedProbeAfterCredentialChange(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls, transient := newCalls(), newCalls()
		hold := newGate(false)
		probe := func(id string) ProbeRun {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				if id == "transient" {
					transient.Add(1)
					return core.ProfileConfig{}, errors.New("offline")
				}
				switch calls.Add(1) {
				case 1, 2:
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
				case 3:
					if err := hold.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("stale login")}
				default:
					return TestChoices(id), nil
				}
			}
		}
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}, {ID: "transient", Kind: core.HarnessKindCodex}})
		for _, id := range []string{"parent", "transient"} {
			profile := config.Profiles[id]
			profile.Enabled = false
			config.Profiles[id] = profile
		}
		catalog := withProbe(shutdown, probe)
		catalog.SyncNow(context.Background(), &config)
		for _, id := range []string{"parent", "transient"} {
			if _, err := catalog.fetchSettled(context.Background(), &config, id, nil); err == nil {
				t.Fatalf("initial %s request should fail", id)
			}
		}
		catalog.NotifyCredentialsChanged("parent")
		catalog.NotifyCredentialsChanged("transient")
		synctest.Wait()
		expectCalls(t, calls, 2, "notification retries idle expired login once")
		expectCalls(t, transient, 1, "notification leaves idle transient failure alone")
		type result struct {
			choices core.ProfileConfig
			err     error
		}
		resultCh := make(chan result, 1)
		go func() {
			choices, err := catalog.fetchSettled(context.Background(), &config, "parent", nil)
			resultCh <- result{choices, err}
		}()
		synctest.Wait()
		expectCalls(t, calls, 3, "second request is gated")
		catalog.NotifyCredentialsChanged("parent")
		hold.send(true)
		synctest.Wait()
		got := <-resultCh
		if got.err != nil || !sameChoices(got.choices, TestChoices("parent")) {
			t.Fatalf("request result %+v, %v", got.choices, got.err)
		}
		expectCalls(t, calls, 4, "stale failure triggers exactly one follow-up")
		time.Sleep(time.Hour)
		synctest.Wait()
		expectCalls(t, calls, 4, "disabled profile starts no further work")
		expectCalls(t, transient, 1, "transient failure has no background retry")
	})
}

func TestDisabledMuseLiveReadRecoversAfterCredentialChange(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		hold := newGate(false)
		first := newGate(false)
		probe := func(id string) ProbeRun {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				if calls.Add(1) == 1 {
					if err := first.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
				}
				if err := hold.waitOpen(ctx); err != nil {
					return core.ProfileConfig{}, err
				}
				return TestChoices(id), nil
			}
		}
		config := TestConfig([]ProfileCandidate{{ID: "muse", Kind: core.HarnessKindMuse}})
		profile := config.Profiles["muse"]
		profile.Enabled = false
		config.Profiles["muse"] = profile
		catalog := withProbe(shutdown, probe)
		catalog.SyncNow(context.Background(), &config)
		initial := make(chan error, 1)
		go func() { _, err := catalog.UnrestrictedCapabilities(context.Background(), "muse"); initial <- err }()
		synctest.Wait()
		first.send(true)
		if err := <-initial; err == nil {
			t.Fatal("initial live read should fail")
		}
		expectCalls(t, calls, 1, "initial live read failed")
		catalog.NotifyCredentialsChanged("muse")
		synctest.Wait()
		expectCalls(t, calls, 2, "notification starts fresh probe")
		type result struct {
			choices core.ProfileConfig
			err     error
		}
		read := make(chan result, 1)
		go func() {
			choices, err := catalog.UnrestrictedCapabilities(context.Background(), "muse")
			read <- result{choices, err}
		}()
		synctest.Wait()
		select {
		case got := <-read:
			t.Fatalf("live read did not join pending probe: %+v", got)
		default:
		}
		hold.send(true)
		synctest.Wait()
		got := <-read
		if got.err != nil || !sameChoices(got.choices, TestChoices("muse")) {
			t.Fatalf("live read = %+v, %v", got.choices, got.err)
		}
		expectCalls(t, calls, 2, "live read shares the notification probe")
	})
}

func TestLiveReadersFollowCredentialChangedPendingDefault(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		defaults, models := newCalls(), newCalls()
		stale, fresh := newGate(false), newGate(false)
		probe := func(id string) ProbeRun {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				if defaults.Add(1) == 1 {
					if err := stale.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("old login")}
				}
				if err := fresh.waitOpen(ctx); err != nil {
					return core.ProfileConfig{}, err
				}
				return TestChoices(id), nil
			}
		}
		modelProbe := func(id, model string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				models.Add(1)
				return TestChoices(id), nil
			}
		}
		catalog := build(shutdown, probe, modelProbe)
		config := TestConfig([]ProfileCandidate{{ID: "muse", Kind: core.HarnessKindMuse}})
		catalog.Sync(&config)
		synctest.Wait()
		expectCalls(t, defaults, 1, "default probe in flight")
		type result struct {
			choices core.ProfileConfig
			err     error
		}
		liveCh, modelCh := make(chan result, 1), make(chan result, 1)
		go func() {
			choices, err := catalog.UnrestrictedCapabilities(context.Background(), "muse")
			liveCh <- result{choices, err}
		}()
		go func() {
			choices, err := catalog.ModelCapabilities(context.Background(), "muse", "requested")
			modelCh <- result{choices, err}
		}()
		synctest.Wait()
		catalog.NotifyCredentialsChanged("muse")
		stale.send(true)
		synctest.Wait()
		expectCalls(t, defaults, 2, "one follow-up default probe is in flight")
		expectCalls(t, models, 0, "model read waits for default")
		for name, ch := range map[string]chan result{"live": liveCh, "model": modelCh} {
			select {
			case got := <-ch:
				t.Fatalf("%s read returned before follow-up: %+v, %v", name, got.choices, got.err)
			default:
			}
		}
		fresh.send(true)
		synctest.Wait()
		for name, ch := range map[string]chan result{"live": liveCh, "model": modelCh} {
			got := <-ch
			if got.err != nil || !sameChoices(got.choices, TestChoices("muse")) {
				t.Fatalf("%s read = %+v, %v", name, got.choices, got.err)
			}
		}
		expectCalls(t, defaults, 2, "stale default has exactly one follow-up")
		expectCalls(t, models, 1, "model read probes after default settles")
	})
}

func TestLiveReadWaitsForFreshChoicesAfterStaleSuccess(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		stale, fresh := newGate(false), newGate(false)
		probe := func(id string) ProbeRun {
			return func(ctx context.Context) (core.ProfileConfig, error) {
				if calls.Add(1) == 1 {
					if err := stale.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					return core.ProfileConfig{Model: stringPointer("stale")}, nil
				}
				if err := fresh.waitOpen(ctx); err != nil {
					return core.ProfileConfig{}, err
				}
				return core.ProfileConfig{Model: stringPointer("fresh")}, nil
			}
		}
		catalog := withProbe(shutdown, probe)
		config := TestConfig([]ProfileCandidate{{ID: "muse", Kind: core.HarnessKindMuse}})
		catalog.Sync(&config)
		synctest.Wait()
		type result struct {
			choices core.ProfileConfig
			err     error
		}
		read := make(chan result, 1)
		go func() {
			choices, err := catalog.UnrestrictedCapabilities(context.Background(), "muse")
			read <- result{choices, err}
		}()
		synctest.Wait()
		catalog.NotifyCredentialsChanged("muse")
		stale.send(true)
		synctest.Wait()
		expectCalls(t, calls, 2, "stale success starts one follow-up")
		select {
		case got := <-read:
			t.Fatalf("live reader received stale answer: %+v, %v", got.choices, got.err)
		default:
		}
		fresh.send(true)
		synctest.Wait()
		got := <-read
		if got.err != nil || !modelIs(got.choices.Model, "fresh") {
			t.Fatalf("live read = %+v, %v", got.choices, got.err)
		}
		expectCalls(t, calls, 2, "exactly one follow-up")
	})
}

func TestExternalCredentialEditRecoversRefusedDiscovery(t *testing.T) {
	for _, mode := range []string{"failed-watch", "ready-watch", "failed-read", "ready-read", "ready-expiry"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			credential := filepath.Join(home, "auth.json")
			if err := os.WriteFile(credential, []byte(`{"token":"old"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			catalogTest(t, func(t *testing.T, shutdown context.Context) {
				calls := newCalls()
				ready := strings.HasPrefix(mode, "ready")
				probe := func(id string) ProbeRun {
					return func(context.Context) (core.ProfileConfig, error) {
						n := calls.Add(1)
						if ready && n == 1 {
							return core.ProfileConfig{Model: stringPointer("old"), ObservedAt: time.Now().Add(-2 * time.Hour).Unix()}, nil
						}
						if (!ready && n == 1) || (ready && n == 2) {
							return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
						}
						return TestChoices(id), nil
					}
				}
				config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
				profile := config.Profiles["parent"]
				profile.Home = home
				config.Profiles["parent"] = profile
				catalog := withProbe(shutdown, probe)
				catalog.SyncNow(context.Background(), &config)
				synctest.Wait()
				if ready {
					catalog.refreshExpired()
					synctest.Wait()
				}
				before := int64(1)
				if ready {
					before = 2
				}
				catalog.watchHomes()
				catalog.refreshExpired()
				synctest.Wait()
				expectCalls(t, calls, before, "unchanged credentials do not retry")
				if err := os.WriteFile(credential, []byte(`{"token":"new"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "failed-watch", "ready-watch":
					catalog.watchHomes()
				case "failed-read", "ready-read":
					_, _ = catalog.UnrestrictedCapabilities(context.Background(), "parent")
				case "ready-expiry":
					catalog.refreshExpired()
				}
				synctest.Wait()
				expectCalls(t, calls, before+1, "external login triggers one retry")
				if e := credentialEntry(catalog, &config, "parent"); e.kind != entryReady || !sameChoices(e.choices, TestChoices("parent")) {
					t.Fatalf("recovered entry: %+v", e)
				}
			})
		})
	}
}

func TestDisabledRefusedCachedChoicesRefreshOnCredentialsChanged(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		probe := func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				switch calls.Add(1) {
				case 1:
					return core.ProfileConfig{Model: stringPointer("old"), ObservedAt: time.Now().Unix()}, nil
				case 2:
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
				default:
					return TestChoices(id), nil
				}
			}
		}
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		profile := config.Profiles["parent"]
		profile.Enabled = false
		config.Profiles["parent"] = profile
		catalog := withProbe(shutdown, probe)
		catalog.SyncNow(context.Background(), &config)
		if _, err := catalog.fetchSettled(context.Background(), &config, "parent", nil); err != nil {
			t.Fatal(err)
		}
		catalog.refreshWhere(func(cacheKey, *core.ProfileConfig) bool { return true }, true)
		synctest.Wait()
		expectCalls(t, calls, 2, "refresh refused")
		catalog.NotifyCredentialsChanged("parent")
		synctest.Wait()
		expectCalls(t, calls, 3, "disabled refused entry refreshed")
		if e := credentialEntry(catalog, &config, "parent"); !sameChoices(e.choices, TestChoices("parent")) {
			t.Fatalf("entry: %+v", e)
		}
	})
}

func TestHealthyChoicesIgnoreCredentialRenewal(t *testing.T) {
	home := t.TempDir()
	credential := filepath.Join(home, "auth.json")
	if err := os.WriteFile(credential, []byte(`{"token":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		defaults, models := newCalls(), newCalls()
		probe := func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) { defaults.Add(1); return TestChoices(id), nil }
		}
		modelProbe := func(id, model string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) { models.Add(1); return TestChoices(id), nil }
		}
		catalog := build(shutdown, probe, modelProbe)
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		profile := config.Profiles["parent"]
		profile.Home = home
		config.Profiles["parent"] = profile
		catalog.SyncNow(context.Background(), &config)
		if _, err := catalog.fetchSettled(context.Background(), &config, "parent", stringPointer("chosen")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		catalog.watchHomes()
		if err := os.WriteFile(credential, []byte(`{"token":"new"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		catalog.watchHomes()
		synctest.Wait()
		if _, err := catalog.fetchSettled(context.Background(), &config, "parent", stringPointer("chosen")); err != nil {
			t.Fatal(err)
		}
		expectCalls(t, defaults, 1, "credential renewal leaves healthy default")
		expectCalls(t, models, 1, "credential renewal keeps per-model cache")
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model = 'other'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, defaults, 2, "structural edit refreshes default")
		if got := models.Load(); got < 2 {
			t.Fatalf("structural edit did not refresh selected model: %d calls", got)
		}
	})
}

func TestClaudeSetupTokenEditWakesRefusedDiscovery(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	home := t.TempDir()
	profileID := "claude-test"
	tokenPath := core.ClaudeOauthTokenPath(profileID)
	if err := core.WriteClaudeOauthToken(tokenPath, []byte("sk-ant-oat01-first")); err != nil {
		t.Fatal(err)
	}
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		probe := func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				if calls.Add(1) <= 2 {
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
				}
				return TestChoices(id), nil
			}
		}
		config := TestConfig([]ProfileCandidate{{ID: profileID, Kind: core.HarnessKindClaude}})
		profile := config.Profiles[profileID]
		profile.Home = home
		config.Profiles[profileID] = profile
		catalog := withProbe(shutdown, probe)
		catalog.SyncNow(context.Background(), &config)
		synctest.Wait()
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, calls, 1, "unchanged token")
		if err := core.WriteClaudeOauthToken(tokenPath, []byte("sk-ant-oat01-second")); err != nil {
			t.Fatal(err)
		}
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, calls, 2, "replaced setup token")
		if err := os.Remove(tokenPath); err != nil {
			t.Fatal(err)
		}
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, calls, 3, "removed setup token")
		if e := credentialEntry(catalog, &config, profileID); e.kind != entryReady {
			t.Fatalf("entry: %+v", e)
		}
	})
}

func TestUnreadableClaudeSetupTokenDoesNotTriggerCatalogRetry(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	id := "claude-unreadable"
	path := core.ClaudeOauthTokenPath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("bad\nmultiline"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		probe := func(string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				calls.Add(1)
				return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
			}
		}
		config := TestConfig([]ProfileCandidate{{ID: id, Kind: core.HarnessKindClaude}})
		profile := config.Profiles[id]
		profile.Home = home
		config.Profiles[id] = profile
		catalog := withProbe(shutdown, probe)
		catalog.SyncNow(context.Background(), &config)
		synctest.Wait()
		for range 3 {
			catalog.watchHomes()
			catalog.refreshExpired()
			synctest.Wait()
		}
		expectCalls(t, calls, 1, "unreadable token is not a credential change")
	})
}

func TestUnreadableCredentialsRecoverAfterBecomingReadable(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	for _, mode := range []string{"watch", "read", "expiry"} {
		for _, remove := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/remove=%t", mode, remove), func(t *testing.T) {
				id := fmt.Sprintf("recover-%s-%t", mode, remove)
				path := core.ClaudeOauthTokenPath(id)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("bad\nmultiline"), 0o600); err != nil {
					t.Fatal(err)
				}
				home := t.TempDir()
				catalogTest(t, func(t *testing.T, shutdown context.Context) {
					calls := newCalls()
					probe := func(id string) ProbeRun {
						return func(context.Context) (core.ProfileConfig, error) {
							if calls.Add(1) == 1 {
								return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
							}
							return TestChoices(id), nil
						}
					}
					config := TestConfig([]ProfileCandidate{{ID: id, Kind: core.HarnessKindClaude}})
					profile := config.Profiles[id]
					profile.Home = home
					config.Profiles[id] = profile
					catalog := withProbe(shutdown, probe)
					catalog.SyncNow(context.Background(), &config)
					synctest.Wait()
					catalog.watchHomes()
					catalog.refreshExpired()
					synctest.Wait()
					expectCalls(t, calls, 1, "still unreadable does not retry")
					if remove {
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
					} else if err := core.WriteClaudeOauthToken(path, []byte("sk-ant-oat01-valid")); err != nil {
						t.Fatal(err)
					}
					switch mode {
					case "watch":
						catalog.watchHomes()
					case "read":
						if _, err := catalog.UnrestrictedCapabilities(context.Background(), id); err != nil {
							t.Fatal(err)
						}
					case "expiry":
						catalog.refreshExpired()
					}
					synctest.Wait()
					expectCalls(t, calls, 2, "readable login retries once")
					if e := credentialEntry(catalog, &config, id); e.kind != entryReady {
						t.Fatalf("entry: %+v", e)
					}
					catalog.watchHomes()
					catalog.refreshExpired()
					synctest.Wait()
					expectCalls(t, calls, 2, "no extra retry")
				})
			})
		}
	}
}

func TestUnreadableCredentialsRecoverRefusedCachedChoices(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	id := "recover-ready"
	path := core.ClaudeOauthTokenPath(id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("bad\nmultiline"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		calls := newCalls()
		probe := func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				switch calls.Add(1) {
				case 1:
					return core.ProfileConfig{Model: stringPointer("old"), ObservedAt: time.Now().Add(-2 * time.Hour).Unix()}, nil
				case 2:
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
				default:
					return TestChoices(id), nil
				}
			}
		}
		config := TestConfig([]ProfileCandidate{{ID: id, Kind: core.HarnessKindClaude}})
		profile := config.Profiles[id]
		profile.Home = home
		config.Profiles[id] = profile
		catalog := withProbe(shutdown, probe)
		catalog.SyncNow(context.Background(), &config)
		synctest.Wait()
		catalog.refreshExpired()
		synctest.Wait()
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, calls, 2, "unreadable refusal stays cached")
		if err := core.WriteClaudeOauthToken(path, []byte("sk-ant-oat01-valid")); err != nil {
			t.Fatal(err)
		}
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, calls, 3, "readable token refreshes refused cached choices")
		if e := credentialEntry(catalog, &config, id); e.kind != entryReady || !sameChoices(e.choices, TestChoices(id)) {
			t.Fatalf("entry: %+v", e)
		}
	})
}

func TestCredentialReconciliationSkipsRetiredDefinition(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		oldHome, newHome := t.TempDir(), t.TempDir()
		var watching atomic.Bool
		var oldReads, newReads atomic.Int64
		probe := func(string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
			}
		}
		catalog := withProbe(shutdown, probe)
		catalog.readCredential = func(id string, profile core.HarnessProfile) ([32]byte, bool) {
			if watching.Load() {
				if profile.Home == oldHome {
					oldReads.Add(1)
				}
				if profile.Home == newHome {
					newReads.Add(1)
				}
			}
			return credentialDigest(id, profile)
		}
		config := TestConfig([]ProfileCandidate{{ID: "parent", Kind: core.HarnessKindCodex}})
		profile := config.Profiles["parent"]
		profile.Home = oldHome
		config.Profiles["parent"] = profile
		catalog.SyncNow(context.Background(), &config)
		synctest.Wait()
		profile.Home = newHome
		config.Profiles["parent"] = profile
		catalog.SyncNow(context.Background(), &config)
		synctest.Wait()
		in, unlock := catalog.lock()
		oldProfile := profile
		oldProfile.Home = oldHome
		_, retained := in.reportedFailures[newCacheKey(oldProfile.CapabilitiesKey("parent"), nil)]
		unlock()
		if !retained {
			t.Fatal("fixture did not retain the old refusal")
		}
		watching.Store(true)
		catalog.reconcileRefusedLogins("")
		synctest.Wait()
		if oldReads.Load() != 0 || newReads.Load() != 1 {
			t.Fatalf("old reads=%d new reads=%d", oldReads.Load(), newReads.Load())
		}
	})
}

func TestCredentialReconciliationGroupsProfilesAndDoesNotBlockHomeWatch(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		var active, changed atomic.Bool
		var blockedReads, goodReads, healthyReads atomic.Int64
		blockedStarted, release := make(chan struct{}, 1), make(chan struct{})
		defer close(release)
		goodProbes, healthyProbes := newCalls(), newCalls()
		probe := func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				switch id {
				case "good":
					if goodProbes.Add(1) == 1 {
						return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
					}
				case "blocked":
					return core.ProfileConfig{}, DiscoveryLoginRefused{Err: errors.New("expired")}
				case "healthy":
					healthyProbes.Add(1)
				}
				return TestChoices(id), nil
			}
		}
		catalog := withProbe(shutdown, probe)
		catalog.readCredential = func(id string, profile core.HarnessProfile) ([32]byte, bool) {
			if !active.Load() {
				return credentialDigest(id, profile)
			}
			if !changed.Load() {
				if id == "good" {
					goodReads.Add(1)
				} else if id == "blocked" {
					blockedReads.Add(1)
				} else {
					healthyReads.Add(1)
				}
				return credentialDigest(id, profile)
			}
			switch id {
			case "blocked":
				blockedReads.Add(1)
				select {
				case blockedStarted <- struct{}{}:
				default:
				}
				<-release
			case "good":
				goodReads.Add(1)
			case "healthy":
				healthyReads.Add(1)
			}
			return [32]byte{1}, true
		}
		config := TestConfig([]ProfileCandidate{{ID: "blocked", Kind: core.HarnessKindCodex}, {ID: "good", Kind: core.HarnessKindCodex}, {ID: "healthy", Kind: core.HarnessKindCodex}})
		for id, profile := range config.Profiles {
			profile.Home = t.TempDir()
			config.Profiles[id] = profile
		}
		catalog.SyncNow(context.Background(), &config)
		synctest.Wait()
		in, unlock := catalog.lock()
		identity := config.Profiles["blocked"].CapabilitiesKey("blocked")
		for _, model := range []string{"one", "two", "three"} {
			failure := newAttemptError(DiscoveryLoginRefused{Err: errors.New("expired")}, nil)
			in.reportProbe(newCacheKey(identity, &model), failure)
		}
		unlock()
		if err := os.WriteFile(filepath.Join(config.Profiles["healthy"].Home, "config.toml"), []byte("model = 'new'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		healthyBefore := healthyProbes.Load()
		active.Store(true)
		_, _ = catalog.UnrestrictedCapabilities(context.Background(), "good")
		if goodReads.Load() != 1 || blockedReads.Load() != 0 || healthyReads.Load() != 0 {
			t.Fatalf("named read checked unrelated profiles: good=%d blocked=%d healthy=%d", goodReads.Load(), blockedReads.Load(), healthyReads.Load())
		}
		goodReads.Store(0)
		changed.Store(true)
		finished := make(chan struct{})
		go func() { catalog.watchHomes(); close(finished) }()
		synctest.Wait()
		select {
		case <-blockedStarted:
		default:
			t.Fatal("blocked profile was not checked")
		}
		select {
		case <-finished:
		default:
			t.Fatal("home watch waited for blocked credential store")
		}
		if got := blockedReads.Load(); got != 1 {
			t.Fatalf("blocked profile read %d times, want once", got)
		}
		if got := goodReads.Load(); got != 1 {
			t.Fatalf("good profile read %d times, want once", got)
		}
		if got := healthyReads.Load(); got != 0 {
			t.Fatalf("healthy profile credential reads=%d", got)
		}
		expectCalls(t, goodProbes, 2, "unblocked profile recovered")
		if healthyProbes.Load() <= healthyBefore {
			t.Fatalf("healthy structural edit did not refresh: before=%d after=%d", healthyBefore, healthyProbes.Load())
		}
	})
}
