// Port of the fixture probes and helpers of
// mj-profile-catalog/src/profile_catalog.rs's tests: flag_probe and
// gated_probe (which the Rust file declares beside `mod tests`), and the
// helpers inside `mod tests`.
//
// Tokio's `#[tokio::test]` runs every task on the test's one thread, so
// tasks the catalog spawns run only when the test awaits, and
// `tokio::task::yield_now().await` lets them run until they block; with
// `start_paused = true` the clock is virtual and moves only when every task
// waits. testing/synctest is the Go equivalent of both: a catalog test runs
// in a bubble whose clock is virtual (it advances when every goroutine is
// durably blocked) and synctest.Wait is the yield, so a test is
// deterministic wherever the Rust test depends on task order. Rust's
// `ProfileCatalog::new`/`with_probe` pass `CancellationToken::new()`, which
// nothing cancels until the test's runtime drops its tasks; a bubble must end
// every goroutine, so catalogTest hands each test a shutdown context that
// ends when the body returns, and a test builds its catalog from it
// (BuildProfileCatalog/NewProfileCatalog; NewProfileCatalogWithProbe passes
// context.Background() and would leave its supervisors running).

package profilecatalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// catalogTest runs body in a synctest bubble with the catalog's shutdown
// token: cancelled when body returns, as dropping the test's runtime ends
// every task it spawned.
func catalogTest(t *testing.T, body func(t *testing.T, shutdown context.Context)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		shutdown, cancel := context.WithCancel(context.Background())
		defer cancel()
		body(t, shutdown)
	})
}

func newCalls() *atomic.Int64 { return new(atomic.Int64) }

func stringPointer(value string) *string { return &value }

// choice is a SessionConfigChoice named like its value.
func choice(value string) core.SessionConfigChoice {
	return core.SessionConfigChoice{Value: value, Name: value}
}

func choiceValues(choices []core.SessionConfigChoice) []string {
	values := []string{}
	for _, choice := range choices {
		values = append(values, choice.Value)
	}
	return values
}

// build is Rust's `ProfileCatalog::build` with the test's shutdown token.
func build(shutdown context.Context, probe Probe, modelProbe ModelProbe) *ProfileCatalog {
	return BuildProfileCatalog(shutdown, probe, modelProbe)
}

// Each read sees one immutable login environment, or nil for a failed shell.
type loginShell struct {
	env async.WatchCell[map[string]string]
}

func (s *loginShell) observe(ctx context.Context, id string, profile *core.HarnessProfile) (accounts.CredentialObservation, error) {
	return accounts.ProfileCredentialFingerprintWithEnv(ctx, id, profile, func(context.Context) (map[string]string, error) {
		env := s.env.Borrow()
		if env == nil {
			return nil, errors.New("login shell unavailable")
		}
		return env, nil
	})
}

// withProbe is Rust's `ProfileCatalog::with_probe` with the test's shutdown
// token: the model-specific probe is `probe` too.
func withProbe(shutdown context.Context, probe Probe) *ProfileCatalog {
	return build(shutdown, probe, sameProbe(probe))
}

// sameProbe answers model-specific probes with probe, as
// `Arc::new(move |profile, _| probe(profile))` does.
func sameProbe(probe Probe) ModelProbe {
	return func(profile string, _ string) ProbeRun { return probe(profile) }
}

// gate is the `tokio::sync::watch` channel of a bool a fixture probe waits
// on: a release sent before a waiter arrives is still observed.
type gate struct{ watch *async.WatchCell[bool] }

func newGate(open bool) *gate { return &gate{watch: async.NewWatchCell(open)} }

func (g *gate) send(open bool) { g.watch.SendReplace(open) }

// wait is `if !*gate.borrow_and_update() { gate.changed().await }`. ctx
// ending stands for Rust dropping the waiting future; the caller then
// reports ctx's error.
func (g *gate) wait(ctx context.Context) {
	changed, stop := g.watch.Subscribe()
	defer stop()
	if g.watch.Borrow() {
		return
	}
	select {
	case <-changed:
	case <-ctx.Done():
	}
}

// waitOpen is wait followed by the check a probe makes before it answers: a
// probe whose definition retired while it waited gives up.
func (g *gate) waitOpen(ctx context.Context) error {
	g.wait(ctx)
	return ctx.Err()
}

// waitUntil is Rust's `loop { if done { return } tokio::task::yield_now().await }`
// under `tokio::time::timeout(10 s)`: synctest.Wait lets every goroutine the
// catalog spawned run until it blocks, and when nothing is left to run the
// bubble's clock moves on, so the deadline counts virtual time.
func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		synctest.Wait()
		if done() {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// flagProbe is a probe that fails while the flag is set and counts its
// calls, so a test can drive the background pass, the call that retries
// after it, and the cache in between. It counts when the probe runs (Rust:
// inside the async block).
func flagProbe(fails *atomic.Bool, calls *atomic.Int64) Probe {
	return func(profile string) ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			calls.Add(1)
			if fails.Load() {
				return core.ProfileConfig{}, errors.New("harness is not installed")
			}
			return TestChoices(profile), nil
		}
	}
}

// heldProbe is probe whose work waits for hold to open. Rust spawns a
// supervisor but runs it only when the spawning task awaits, so the steps a
// request takes right after it claims an entry never see that entry's probe
// already finished; a goroutine starts running at once, so a test that
// asserts what such a request does before it waits holds the probe until the
// request is parked (synctest.Wait), then opens hold. The probe itself is
// called when the catalog builds the attempt, as before.
func heldProbe(hold *gate, probe Probe) Probe {
	return func(profile string) ProbeRun {
		run := probe(profile)
		return func(ctx context.Context) (core.ProfileConfig, error) {
			if err := hold.waitOpen(ctx); err != nil {
				return core.ProfileConfig{}, err
			}
			return run(ctx)
		}
	}
}

// gatedProbe is a probe that reports each discovery it starts and then
// waits for the test to release it, so a test can hold a discovery in
// flight and see who shares it. It counts and reports when the probe runs.
func gatedProbe(calls *atomic.Int64, started *async.Unbounded[string], release *gate) Probe {
	return func(profile string) ProbeRun {
		return func(ctx context.Context) (core.ProfileConfig, error) {
			calls.Add(1)
			_ = started.Send(profile)
			if err := release.waitOpen(ctx); err != nil {
				return core.ProfileConfig{}, err
			}
			return TestChoices(profile), nil
		}
	}
}

// receive is `started.recv().await.unwrap()`.
func receive(t *testing.T, started *async.Unbounded[string]) string {
	t.Helper()
	value, ok := started.Recv(context.Background())
	if !ok {
		t.Fatal("the started channel closed")
	}
	return value
}

// homesConfig is a configuration whose profile homes are real directories
// under root, so the home watch has files to observe, together with the
// id-to-home map the fixture probe answers from.
func homesConfig(root string, profiles []ProfileCandidate) (core.Config, map[string]string) {
	config := core.DefaultConfig()
	homes := map[string]string{}
	for _, profile := range profiles {
		home := filepath.Join(root, profile.ID)
		homes[profile.ID] = home
		config.Profiles[profile.ID] = core.NewHarnessProfile(profile.Kind, home)
	}
	return config, homes
}

// writeHomeModel writes the profile home's `config.toml`. The file's
// modification time is the bubble's "now", as a file the test just wrote has
// the clock's now in Rust: the home watch re-hashes a recently written file
// on every pass, and the bubble's clock is not the file system's.
func writeHomeModel(t *testing.T, root, profile, model string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, profile), 0o777); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, profile, "config.toml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("model = \"%s\"\n", model)), 0o666); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
}

// setModified is Rust's `File::set_modified` on an open, writable handle.
func setModified(t *testing.T, path string, modified time.Time) {
	t.Helper()
	if err := os.Chtimes(path, time.Time{}, modified); err != nil {
		t.Fatal(err)
	}
}

// readHomeChoices is the choices the profile home's `config.toml`
// advertises: the `model =` line, read the way the real probe reads the
// staged copy.
func readHomeChoices(homes map[string]string, profile string) (core.ProfileConfig, error) {
	home, ok := homes[profile]
	if !ok {
		panic("fixture home")
	}
	text, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		return core.ProfileConfig{}, fmt.Errorf("read the %s home config.toml: %w", profile, err)
	}
	rest, prefixed := strings.CutPrefix(strings.TrimSpace(string(text)), `model = "`)
	model, quoted := strings.CutSuffix(rest, `"`)
	if !prefixed || !quoted {
		return core.ProfileConfig{}, errors.New("the home config.toml names a model")
	}
	choices := TestChoices(profile)
	choices.Model = &model
	choices.Models = []core.SessionConfigChoice{{Value: model, Name: model}}
	return choices, nil
}

// flakyModelProbe is a probe for model-specific entries that fails while
// the flag is set, so a test can make one entry's re-probe fail while its
// sibling's succeeds. It counts when the catalog calls it (Rust: in the
// closure body).
func flakyModelProbe(homes map[string]string, calls *atomic.Int64, failing *atomic.Bool) ModelProbe {
	return func(profile string, _ string) ProbeRun {
		calls.Add(1)
		return func(context.Context) (core.ProfileConfig, error) {
			if failing.Load() {
				return core.ProfileConfig{}, errors.New("model report failed")
			}
			return readHomeChoices(homes, profile)
		}
	}
}

// homeModelProbe is a probe that answers from the profile home's
// `config.toml`. It counts when the catalog calls it.
func homeModelProbe(homes map[string]string, calls *atomic.Int64) Probe {
	return func(profile string) ProbeRun {
		calls.Add(1)
		return func(context.Context) (core.ProfileConfig, error) {
			return readHomeChoices(homes, profile)
		}
	}
}

// flakyHomeModelProbe is a home-reading probe that fails while the flag is
// set, so a test can drive a failed edit re-probe and its retry. It counts
// when the catalog calls it.
func flakyHomeModelProbe(homes map[string]string, calls *atomic.Int64, failing *atomic.Bool) Probe {
	return func(profile string) ProbeRun {
		calls.Add(1)
		return func(context.Context) (core.ProfileConfig, error) {
			if failing.Load() {
				return core.ProfileConfig{}, errors.New("provider is offline")
			}
			return readHomeChoices(homes, profile)
		}
	}
}

// heldHomeModelProbe is a home-reading probe that can be held after it has
// read the home, so a test keeps a re-probe in flight — as an expiry
// refresh can be when a home edit lands — and then releases it. The call
// count increments after the read, when the probe runs, so reaching a count
// proves what the in-flight probes answered from.
func heldHomeModelProbe(homes map[string]string, calls *atomic.Int64, release *gate) Probe {
	return func(profile string) ProbeRun {
		return func(ctx context.Context) (core.ProfileConfig, error) {
			choices, err := readHomeChoices(homes, profile)
			if err != nil {
				return core.ProfileConfig{}, err
			}
			calls.Add(1)
			if err := release.waitOpen(ctx); err != nil {
				return core.ProfileConfig{}, err
			}
			return choices, nil
		}
	}
}

// currentModel is the default model the catalog serves for profile, nil
// when the read fails.
func currentModel(catalog *ProfileCatalog, profile string) *string {
	choices, err := catalog.Capabilities(context.Background(), []string{profile})
	if err != nil || len(choices) == 0 {
		return nil
	}
	return choices[len(choices)-1].Model
}

func modelIs(model *string, want string) bool { return model != nil && *model == want }

// convergeOn waits until the catalog serves model as the profile's default,
// so the spawned refresh supervisors have run.
func convergeOn(t *testing.T, catalog *ProfileCatalog, profile, model string) {
	t.Helper()
	waitUntil(t, fmt.Sprintf("%s did not converge on %s", profile, model), func() bool {
		return modelIs(currentModel(catalog, profile), model)
	})
}

// waitRefreshed is `while !catalog.lock().refreshing.is_empty() { yield_now }`.
func waitRefreshed(t *testing.T, catalog *ProfileCatalog) {
	t.Helper()
	waitUntil(t, "a refresh is still in flight", func() bool {
		in, unlock := catalog.lock()
		defer unlock()
		return len(in.refreshing) == 0
	})
}

func expectCalls(t *testing.T, calls *atomic.Int64, want int64, why string) {
	t.Helper()
	if got := calls.Load(); got != want {
		t.Fatalf("%d calls, want %d: %s", got, want, why)
	}
}

func everyEntry(cacheKey, *core.ProfileConfig) bool { return true }
func noEntry(cacheKey, *core.ProfileConfig) bool    { return false }
