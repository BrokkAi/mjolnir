// Port of the home watch tests in mj-profile-catalog/src/profile_catalog.rs.
// The retry windows of the failed-re-probe tests are measured on the
// bubble's virtual clock: Rust's `tokio::time::sleep(60 ms)` against a 50 ms
// window is real time there, and a loaded machine could blur it; here the
// window has elapsed exactly when the test sleeps past it.

package profilecatalog

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func pollHome(t *testing.T, home string, kind core.HarnessKind, previous *homeFiles) homeFiles {
	t.Helper()
	files, ok := pollHomeFiles(homeKey{path: home, kind: kind}, previous)
	if !ok {
		t.Fatal("the home could not be polled")
	}
	return files
}

func TestHomeWatchDigestTracksContentNotMetadata(t *testing.T) {
	home := t.TempDir()
	absent := pollHome(t, home, core.HarnessKindCodex, nil)
	unchanged := pollHome(t, home, core.HarnessKindCodex, &absent)
	if absent.digest != unchanged.digest {
		t.Fatal("no edit, no change")
	}

	config := filepath.Join(home, "config.toml")
	if err := os.WriteFile(config, []byte("model = \"one\"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	written := pollHome(t, home, core.HarnessKindCodex, &absent)
	if absent.digest == written.digest {
		t.Fatal("a new catalog input is an edit")
	}

	if err := os.WriteFile(config, []byte("model = \"one\"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	if written.digest != pollHome(t, home, core.HarnessKindCodex, &written).digest {
		t.Fatal("rewriting identical content is metadata, not an edit")
	}

	if err := os.WriteFile(config, []byte("model = \"two\"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	if written.digest == pollHome(t, home, core.HarnessKindCodex, &written).digest {
		t.Fatal("changed content is an edit")
	}

	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if written.digest == pollHome(t, home, core.HarnessKindCodex, &written).digest {
		t.Fatal("a deleted input is an edit")
	}
}

func TestHomeWatchTellsMissingUnreadableAndRegularInputsApart(t *testing.T) {
	home := t.TempDir()
	patch := filepath.Join(home, core.DshSdkPatchFile)
	if err := os.MkdirAll(filepath.Dir(patch), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(patch, []byte("[]\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	setModified(t, patch, time.Now().Add(-2*recentEditWindow))
	kind := core.HarnessKindDsh
	index := slices.Index(kind.CatalogInputPaths(), core.DshSdkPatchFile)
	if index < 0 {
		t.Fatal("DSH does not watch its SDK patch")
	}
	read := pollHome(t, home, kind, nil)
	if read.inputs[index].kind != watchedRegular {
		t.Fatalf("%+v", read.inputs[index])
	}

	// The state an unreadable pass left. The file is old and its stat
	// matches, so only an unreadable input never being reused brings the
	// content back once its permissions are fixed.
	unreadable := homeFiles{inputs: slices.Clone(read.inputs), digest: read.digest}
	unreadable.inputs[index] = watchedInput{kind: watchedUnreadable}
	unreadable.digest = homeDigest(kind.CatalogInputPaths(), unreadable.inputs)
	repaired := pollHome(t, home, kind, &unreadable)
	if repaired.inputs[index] != read.inputs[index] {
		t.Fatalf("%+v != %+v", repaired.inputs[index], read.inputs[index])
	}
	if repaired.digest == unreadable.digest {
		t.Fatal("repairing the input did not change the digest")
	}
	if repaired.digest != read.digest {
		t.Fatal("the repaired digest differs from the first read")
	}

	// A directory in the file's place is unreadable, digests apart from the
	// file and from nothing at all, and stays so until it goes.
	if err := os.Remove(patch); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(patch, 0o777); err != nil {
		t.Fatal(err)
	}
	directoryState := pollHome(t, home, kind, &read)
	if directoryState.inputs[index] != (watchedInput{kind: watchedUnreadable}) {
		t.Fatalf("%+v", directoryState.inputs[index])
	}
	if directoryState.digest == read.digest {
		t.Fatal("a directory digests like the file")
	}
	if pollHome(t, home, kind, &directoryState).digest != directoryState.digest {
		t.Fatal("an unchanged directory is an edit")
	}
	if err := os.Remove(patch); err != nil {
		t.Fatal(err)
	}
	missing := pollHome(t, home, kind, &directoryState)
	if missing.inputs[index] != (watchedInput{kind: watchedMissing}) {
		t.Fatalf("%+v", missing.inputs[index])
	}
	if missing.digest == directoryState.digest || missing.digest == read.digest {
		t.Fatal("a missing input digests like another state")
	}
}

// Hard-won: d9efe7006: Windows timestamp fixtures need writable handles.
func TestHomeWatchRehashCatchesASameSizeRewriteWithAnUnchangedStat(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, "config.toml")
	if err := os.WriteFile(config, []byte("model = \"one\"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	first := pollHome(t, home, core.HarnessKindCodex, nil)
	if first.inputs[0].kind != watchedRegular {
		t.Fatal("the written file is a regular input")
	}
	stat := first.inputs[0].stat
	if !stat.hasMtime {
		t.Fatalf("the first poll recorded no mtime: %+v", stat)
	}
	storedMtime := time.Unix(0, stat.mtime)

	// A rewrite that keeps the byte length and restores the mtime is
	// invisible to the stat; only the recency re-hash catches it, the way a
	// same-second edit lands on a one-second-granularity filesystem.
	if err := os.WriteFile(config, []byte("model = \"two\"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	setModified(t, config, storedMtime)
	rewritten := pollHome(t, home, core.HarnessKindCodex, &first)
	if rewritten.inputs[0].kind != watchedRegular || rewritten.inputs[0].stat != stat {
		t.Fatalf("stat %+v, want %+v", rewritten.inputs[0], stat)
	}
	if first.digest == rewritten.digest {
		t.Fatal("a same-size rewrite with an unchanged stat is still an edit")
	}
}

// Hard-won: #1337 review: a timestamp-preserving rewrite hid from the
// poll while a probe recorded the fresh digest, so the identity looked
// stale every pass and re-probed forever.
// Hard-won: d9efe7006: Windows timestamp fixtures need writable handles.
func TestAStatHiddenRewriteConvergesOnceAProbeReadsIt(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		old := time.Now().Add(-120 * time.Second)
		writeHomeModel(t, root, "solo", "aaa")
		config := filepath.Join(root, "solo", "config.toml")
		setModified(t, config, old)
		calls := newCalls()
		profiles, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		catalog := withProbe(shutdown, homeModelProbe(homes, calls))
		catalog.SyncNow(context.Background(), &profiles)
		expectCalls(t, calls, 1, "startup probe")
		catalog.watchHomes()

		// A timestamp-preserving rewrite of the same length is invisible to
		// the stat poll and stays undetected while no probe reads the home.
		writeHomeModel(t, root, "solo", "bbb")
		setModified(t, config, old)
		catalog.watchHomes()
		expectCalls(t, calls, 1, "a stat-hidden rewrite stays undetected until something reads the home")

		// A probe reads the whole home — the guaranteed one-hour expiry
		// refresh is one — and records the fresh digest. The poll, still
		// blind, must catch up from the probe's read instead of churning a
		// re-probe every pass.
		catalog.refresh(everyEntry)
		waitRefreshed(t, catalog)
		if model := currentModel(catalog, "solo"); !modelIs(model, "bbb") {
			t.Fatalf("model %v", model)
		}
		for range 3 {
			catalog.watchHomes()
			waitRefreshed(t, catalog)
		}
		expectCalls(t, calls, 3, "the poll reconciles with the probe's read and stays quiet")
	})
}

// Hard-won: #1337: editing a profile's harness home never reached the catalog.
func TestAnEditedHomeRepublishesWithinOneWatchPassAndReprimesOnlyThatHome(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "alpha", "alpha-first")
		writeHomeModel(t, root, "beta", "beta-first")
		calls := newCalls()
		config, homes := homesConfig(root, []ProfileCandidate{
			{ID: "alpha", Kind: core.HarnessKindCodex},
			{ID: "beta", Kind: core.HarnessKindCodex},
		})
		catalog := withProbe(shutdown, homeModelProbe(homes, calls))
		catalog.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 2, "startup probes")

		// The first pass only baselines the homes; nothing is re-probed.
		catalog.watchHomes()
		expectCalls(t, calls, 2, "baselining launches no probe")

		// Rewriting identical content (new mtime, same bytes) is not an edit.
		writeHomeModel(t, root, "alpha", "alpha-first")
		catalog.watchHomes()
		expectCalls(t, calls, 2, "a metadata-only rewrite re-probes nothing")

		writeHomeModel(t, root, "alpha", "alpha-second")
		catalog.watchHomes()
		expectCalls(t, calls, 4, "the edited home's default and current-model entries re-probe; beta stays warm")
		convergeOn(t, catalog, "alpha", "alpha-second")
		if model := currentModel(catalog, "beta"); !modelIs(model, "beta-first") {
			t.Fatalf("beta model %v", model)
		}
		expectCalls(t, calls, 4, "nothing else re-probes")
	})
}

func TestAHomeSharedByTwoProfilesReprimesEachOfThemAndNoOthers(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "one", "shared-first")
		writeHomeModel(t, root, "other", "other-first")
		calls := newCalls()
		config, homes := homesConfig(root, []ProfileCandidate{
			{ID: "one", Kind: core.HarnessKindCodex},
			{ID: "two", Kind: core.HarnessKindCodex},
			{ID: "other", Kind: core.HarnessKindCodex},
		})
		// Two profiles install the same home; editing it must re-probe both.
		two := config.Profiles["two"]
		two.Home = filepath.Join(root, "one")
		config.Profiles["two"] = two
		homes["two"] = filepath.Join(root, "one")
		catalog := withProbe(shutdown, homeModelProbe(homes, calls))
		catalog.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 3, "startup probes")

		catalog.watchHomes()
		expectCalls(t, calls, 3, "baselining launches no probe")
		writeHomeModel(t, root, "one", "shared-second")
		catalog.watchHomes()
		expectCalls(t, calls, 7, "both profiles of the edited home re-probe, each entry they serve")
		convergeOn(t, catalog, "one", "shared-second")
		convergeOn(t, catalog, "two", "shared-second")
		if model := currentModel(catalog, "other"); !modelIs(model, "other-first") {
			t.Fatalf("other model %v", model)
		}
		expectCalls(t, calls, 7, "nothing else re-probes")
	})
}

// Hard-won: #1337: a home edit detected while another re-probe was in
// flight settled on the pre-edit answer that probe published.
func TestAChangeDetectedDuringAnInFlightReprobeIsNotLost(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		release := newGate(true)
		catalog := withProbe(shutdown, heldHomeModelProbe(homes, calls, release))
		catalog.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 1, "startup probe")
		catalog.watchHomes()

		// An expiry refresh starts and reads the home before the edit; held
		// in flight, it will publish the pre-edit answer when released.
		release.send(false)
		catalog.refresh(everyEntry)
		waitUntil(t, "the held probes read the home", func() bool { return calls.Load() >= 3 })
		writeHomeModel(t, root, "solo", "solo-second")
		catalog.watchHomes()
		expectCalls(t, calls, 3, "entries already re-probing are joined, not doubled")

		// The held probes publish the pre-edit answer.
		release.send(true)
		waitRefreshed(t, catalog)
		if model := currentModel(catalog, "solo"); !modelIs(model, "solo-first") {
			t.Fatalf("the in-flight probe published what it read, got %v", model)
		}
		expectCalls(t, calls, 3, "no new probe")

		// The completing probes record the digest they read, which predates
		// the edit, so the edit stays pending: the next pass re-detects it
		// and re-probes from the current home. This pass's probes are
		// spawned, so convergence proves they ran.
		catalog.watchHomes()
		convergeOn(t, catalog, "solo", "solo-second")
		expectCalls(t, calls, 5, "the edit re-probes both entries")
	})
}

// Hard-won: #1337 review: an edit landing while one entry's probe was
// in flight re-armed the retry window at launch, so the lagging entry
// — which never failed — waited out the window behind its sibling.
func TestALaggingEntryReprimesOnTheNextPassAfterItsSiblingLaunched(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		defaultLaunches := newCalls()
		modelLaunches := newCalls()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		release := newGate(true)
		catalog := build(shutdown,
			func(profile string) ProbeRun {
				defaultLaunches.Add(1)
				return func(ctx context.Context) (core.ProfileConfig, error) {
					// Count after the read so a test can tell the home was
					// read before it edits the file.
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
			},
			func(profile string, model string) ProbeRun {
				modelLaunches.Add(1)
				calls.Add(1)
				return func(context.Context) (core.ProfileConfig, error) {
					choices, err := readHomeChoices(homes, profile)
					if err != nil {
						return core.ProfileConfig{}, err
					}
					choices.Model = &model
					return choices, nil
				}
			})
		catalog.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 1, "startup probe")
		catalog.watchHomes()

		// An expiry-style refresh holds the default entry's probe in flight,
		// having read the home before the edit.
		release.send(false)
		catalog.refresh(func(key cacheKey, _ *core.ProfileConfig) bool { return !key.hasModel })
		waitUntil(t, "the held probe read the home", func() bool { return calls.Load() >= 2 })
		writeHomeModel(t, root, "solo", "solo-second")
		catalog.watchHomes()
		// The pass joins the held probe and launches only the sibling.
		expectCalls(t, defaultLaunches, 2, "joined held default probe without relaunching")
		expectCalls(t, modelLaunches, 1, "only the sibling launches")
		expectCalls(t, calls, 3, "only the sibling launches")
		// Let the held probe publish the pre-edit answer it already read; the
		// sibling publishes the edit.
		release.send(true)
		waitRefreshed(t, catalog)
		// The held probe published the pre-edit answer; the sibling
		// published the edit. Nothing failed, so no window bounds the
		// lagging entry: the next pass re-probes it. Check the synchronous
		// launch counters rather than `calls` immediately because the newly
		// launched default probe runs on another goroutine and can read and
		// increment `calls` before this line executes.
		catalog.watchHomes()
		expectCalls(t, defaultLaunches, 3, "the next pass launches the lagging entry's re-probe at once")
		expectCalls(t, modelLaunches, 2, "the next pass also refreshes the sibling")
		convergeOn(t, catalog, "solo", "solo-second")
		expectCalls(t, calls, 5, "the lagging entry re-probed")
	})
}

// Hard-won: #1337: a failed edit re-probe recorded nothing, so the edit
// looked settled until the one-hour expiry refresh.
func TestAFailedHomeEditReprobeIsRetriedUntilItSucceeds(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		failing := new(atomic.Bool)
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		flaky := flakyHomeModelProbe(homes, calls, failing)
		catalog := build(shutdown, flaky, sameProbe(flaky))
		catalog.homeEditRetryWait = 50 * time.Millisecond
		catalog.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 1, "startup probe")
		catalog.watchHomes()

		failing.Store(true)
		writeHomeModel(t, root, "solo", "solo-second")
		catalog.watchHomes()
		expectCalls(t, calls, 3, "the edit re-probes every served entry at once")
		// Let the launched probes run, and confirm they ran while the flag
		// was set: they fail, the old choices stay, and nothing settles.
		waitRefreshed(t, catalog)
		if model := currentModel(catalog, "solo"); !modelIs(model, "solo-first") {
			t.Fatalf("a failed re-probe keeps serving the old choices, got %v", model)
		}

		// The failure recorded nothing, so the edit stays pending; only the
		// retry cadence keeps a persistent failure from probing every pass.
		catalog.watchHomes()
		expectCalls(t, calls, 3, "the failed re-probe waits for its retry window")

		failing.Store(false)
		waitUntil(t, "the failed re-probe is retried until the edit converges", func() bool {
			catalog.watchHomes()
			return modelIs(currentModel(catalog, "solo"), "solo-second")
		})
		expectCalls(t, calls, 5, "the retry re-probes both entries once")
	})
}

// Hard-won: #1337 review: a follow-up edit right after a successful
// re-probe stalled behind the failed-reprobe retry window.
func TestAFollowUpEditReprimesWithoutWaitingForTheRetryWindow(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		catalog := withProbe(shutdown, homeModelProbe(homes, calls))
		catalog.homeEditRetryWait = 60 * time.Second
		catalog.SyncNow(context.Background(), &config)
		catalog.watchHomes()

		// The first edit re-probes and succeeds, all before the retry window
		// that arming recorded could matter.
		writeHomeModel(t, root, "solo", "solo-second")
		catalog.watchHomes()
		expectCalls(t, calls, 3, "the edit re-probes both entries")
		waitRefreshed(t, catalog)
		if model := currentModel(catalog, "solo"); !modelIs(model, "solo-second") {
			t.Fatalf("model %v", model)
		}

		// A follow-up edit is a new change: it must re-probe on the next
		// pass, not wait out the previous launch's retry window. Every served
		// entry re-probes: the default, the previous model's, and the current
		// model's.
		writeHomeModel(t, root, "solo", "solo-third")
		catalog.watchHomes()
		expectCalls(t, calls, 6, "a new edit re-probes on the next pass even inside the retry window")
		convergeOn(t, catalog, "solo", "solo-third")
	})
}

// Hard-won: #1337 review: an identity-level settled digest let one
// entry's failed re-probe hide behind a sibling's success.
func TestAFailedEntryReprimesEvenWhenItsSiblingReprobeSucceeded(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		failing := new(atomic.Bool)
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		catalog := build(shutdown, homeModelProbe(homes, calls), flakyModelProbe(homes, calls, failing))
		catalog.homeEditRetryWait = 50 * time.Millisecond
		catalog.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 1, "startup probe")
		catalog.watchHomes()

		// The edit re-probes every served entry; the default entry's probe
		// succeeds and the model entry's fails.
		failing.Store(true)
		writeHomeModel(t, root, "solo", "solo-second")
		catalog.watchHomes()
		expectCalls(t, calls, 3, "the edit re-probes both entries")
		waitRefreshed(t, catalog)
		if model := currentModel(catalog, "solo"); !modelIs(model, "solo-second") {
			t.Fatalf("the default entry's re-probe published the edit, got %v", model)
		}

		// The failed model entry keeps serving its pre-edit copy; its
		// sibling's success must not settle it. The failure re-arms the
		// retry window, so the next pass waits it out instead of re-probing
		// the whole identity every poll.
		catalog.watchHomes()
		expectCalls(t, calls, 3, "the failed re-probe re-arms the retry window")
		time.Sleep(60 * time.Millisecond)
		catalog.watchHomes()
		expectCalls(t, calls, 6, "a failed entry re-probes after the window even when its sibling's re-probe succeeded")
		// That round fails too (the flag is still set), re-arming the
		// window; let the failures land before allowing success.
		waitRefreshed(t, catalog)

		failing.Store(false)
		for range 4 {
			catalog.watchHomes()
			waitRefreshed(t, catalog)
			time.Sleep(60 * time.Millisecond)
		}
		if model := currentModel(catalog, "solo"); !modelIs(model, "solo-second") {
			t.Fatalf("model %v", model)
		}
		expectCalls(t, calls, 9, "the retry re-probes each entry once")
	})
}

// Hard-won: #1337 review: a still-pending entry kept its identity stale,
// re-probing the healthy entries every retry window.
func TestAPendingEntryDoesNotKeepReprimingItsHealthySiblings(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		config.Subagents.Straightforward = []core.SubagentChoice{{Model: "extra"}}
		// The selected model's probe waits for a release the test controls,
		// standing for a harness launch that has not finished.
		release := newGate(false)
		// The default probe runs only after the assertion on the calls made
		// right after Sync: Rust's spawned supervisor does not run before the
		// test awaits (see heldProbe).
		hold := newGate(false)
		catalog := build(shutdown,
			heldProbe(hold, func(profile string) ProbeRun {
				calls.Add(1)
				return func(context.Context) (core.ProfileConfig, error) {
					choices, err := readHomeChoices(homes, profile)
					if err != nil {
						return core.ProfileConfig{}, err
					}
					choices.Models = append(choices.Models, choice("extra"))
					return choices, nil
				}
			}),
			func(profile string, model string) ProbeRun {
				calls.Add(1)
				return func(ctx context.Context) (core.ProfileConfig, error) {
					if err := release.waitOpen(ctx); err != nil {
						return core.ProfileConfig{}, err
					}
					choices, err := readHomeChoices(homes, profile)
					if err != nil {
						return core.ProfileConfig{}, err
					}
					choices.Model = &model
					return choices, nil
				}
			})
		catalog.Sync(&config)
		// The default probe launches at once; the selected model's probe is
		// claimed when it publishes, and the test holds it in flight, its
		// entry still Pending.
		expectCalls(t, calls, 1, "the default probe launches at once")
		hold.send(true)
		convergeOn(t, catalog, "solo", "solo-first")
		expectCalls(t, calls, 2, "the selected model's probe is claimed")

		// The Pending entry neither settles nor blocks convergence: passes
		// stay quiet, with no re-probes of the healthy default.
		catalog.watchHomes()
		catalog.watchHomes()
		expectCalls(t, calls, 2, "a pending entry does not keep its identity stale")

		// Once the probe finishes and records its digest, the identity
		// settles at one digest and stays quiet.
		release.send(true)
		waitUntil(t, "the held probe publishes", func() bool {
			in, unlock := catalog.lock()
			defer unlock()
			for _, e := range in.entries {
				if e.kind != entryReady {
					return false
				}
			}
			return true
		})
		catalog.watchHomes()
		expectCalls(t, calls, 2, "the settled identity stays quiet")
	})
}

// Hard-won: #1337 review: a fresh edit after a failed re-probe waited
// out the retry window instead of re-probing on the next pass.
func TestAFreshEditBypassesTheRetryWindowOfAnEarlierFailure(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		failing := new(atomic.Bool)
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		flaky := flakyHomeModelProbe(homes, calls, failing)
		catalog := build(shutdown, flaky, sameProbe(flaky))
		catalog.homeEditRetryWait = 60 * time.Second
		catalog.SyncNow(context.Background(), &config)
		catalog.watchHomes()

		// The first edit's re-probe fails, arming the window.
		failing.Store(true)
		writeHomeModel(t, root, "solo", "solo-second")
		catalog.watchHomes()
		expectCalls(t, calls, 3, "the edit re-probes both entries")
		waitRefreshed(t, catalog)
		if model := currentModel(catalog, "solo"); !modelIs(model, "solo-first") {
			t.Fatalf("model %v", model)
		}

		// A fresh edit is a new digest, not the failure the window is
		// retrying: it re-probes on the next pass, inside the window.
		writeHomeModel(t, root, "solo", "solo-third")
		catalog.watchHomes()
		expectCalls(t, calls, 5, "a fresh edit bypasses the earlier failure's retry window")
	})
}

// Hard-won: #1337 review: a failure outside a watch launch (the routine
// expiry refresh) armed the window against every digest, so a fresh
// edit waited out the window too.
func TestAFreshEditBypassesTheWindowOfAnUnrelatedFailure(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		failing := new(atomic.Bool)
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		flaky := flakyHomeModelProbe(homes, calls, failing)
		catalog := build(shutdown, flaky, sameProbe(flaky))
		catalog.homeEditRetryWait = 50 * time.Millisecond
		catalog.SyncNow(context.Background(), &config)
		catalog.watchHomes()

		// A routine expiry refresh fails once, arming the window against
		// the state the probe was correcting.
		failing.Store(true)
		catalog.refresh(everyEntry)
		waitRefreshed(t, catalog)
		expectCalls(t, calls, 3, "the expiry refresh re-probed every served entry and failed")

		// The failure's window is about the old digest; a fresh edit is a
		// new digest and re-probes on the next pass, inside the window.
		writeHomeModel(t, root, "solo", "solo-second")
		catalog.watchHomes()
		expectCalls(t, calls, 5, "a fresh edit bypasses the window armed by an unrelated failure")
		waitRefreshed(t, catalog)

		// The bypassed re-probe failed too, and the window adopted the
		// edit's digest: the same state now retries at the bounded cadence
		// instead of re-probing every pass.
		catalog.watchHomes()
		expectCalls(t, calls, 5, "a failed fresh edit waits out the window it re-armed")

		failing.Store(false)
		for range 4 {
			catalog.watchHomes()
			waitRefreshed(t, catalog)
			time.Sleep(60 * time.Millisecond)
		}
		if model := currentModel(catalog, "solo"); !modelIs(model, "solo-second") {
			t.Fatalf("model %v", model)
		}
		expectCalls(t, calls, 7, "the retry re-probes both entries once")
	})
}

// Hard-won: #1337 review: a permanently failed entry kept its identity
// stale, re-probing the healthy entries every pass.
func TestAFailedEntryDoesNotKeepReprimingItsHealthySiblings(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		config.Subagents.Straightforward = []core.SubagentChoice{{Model: "extra"}}
		catalog := build(shutdown,
			func(profile string) ProbeRun {
				calls.Add(1)
				return func(context.Context) (core.ProfileConfig, error) {
					choices, err := readHomeChoices(homes, profile)
					if err != nil {
						return core.ProfileConfig{}, err
					}
					choices.Models = append(choices.Models, choice("extra"))
					return choices, nil
				}
			},
			func(profile string, model string) ProbeRun {
				calls.Add(1)
				return func(context.Context) (core.ProfileConfig, error) {
					// The delisted model's probe fails for good; other models
					// answer from the home like the default probe does.
					if model == "extra" {
						return core.ProfileConfig{}, DiscoveryUnsupported{}
					}
					choices, err := readHomeChoices(homes, profile)
					if err != nil {
						return core.ProfileConfig{}, err
					}
					choices.Model = &model
					return choices, nil
				}
			})
		catalog.SyncNow(context.Background(), &config)
		// SyncNow claimed the default and the current model, and the selected
		// model's probe failed permanently.
		expectCalls(t, calls, 2, "the default and the selected model probed")

		// The failed entry neither settles nor blocks convergence: passes
		// stay quiet, with no re-probes of the healthy entries.
		catalog.watchHomes()
		catalog.watchHomes()
		expectCalls(t, calls, 2, "a failed entry does not keep its identity stale")

		// A home edit still re-probes the healthy entries, and convergence
		// returns once they record the new digest.
		writeHomeModel(t, root, "solo", "solo-second")
		catalog.watchHomes()
		expectCalls(t, calls, 4, "the healthy entries re-probe")
		convergeOn(t, catalog, "solo", "solo-second")
		catalog.watchHomes()
		expectCalls(t, calls, 4, "the identity converged")
	})
}

// Hard-won: #1337: an edit made while the daemon was stopped stayed stale after start.
func TestANewCatalogGenerationDiscoversTheCurrentHome(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		writeHomeModel(t, root, "solo", "solo-first")
		calls := newCalls()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		first := withProbe(shutdown, homeModelProbe(homes, calls))
		first.SyncNow(context.Background(), &config)
		if model := currentModel(first, "solo"); !modelIs(model, "solo-first") {
			t.Fatalf("model %v", model)
		}

		// Capability entries and the process-global probe cache live only as
		// long as the daemon process, so a daemon that stopped and started
		// again discovers fresh. A new catalog over the same configuration is
		// what such a start looks like from inside one test process.
		writeHomeModel(t, root, "solo", "solo-second")
		second := withProbe(shutdown, homeModelProbe(homes, calls))
		second.SyncNow(context.Background(), &config)
		expectCalls(t, calls, 2, "a fresh generation probes instead of serving the previous generation's answer")
		if model := currentModel(second, "solo"); !modelIs(model, "solo-second") {
			t.Fatalf("model %v", model)
		}
	})
}

func TestDshCatalogTracksInheritedInstructionsAndProfileOverrides(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	kind := core.HarnessKindDsh
	profile := t.TempDir()
	canonical := filepath.Join(home, ".dsh")
	if err := os.Mkdir(canonical, 0o700); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-2 * recentEditWindow)
	write := func(dir, text string) {
		t.Helper()
		path := filepath.Join(dir, "AGENTS.md")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		setModified(t, path, stamp)
	}
	check := func(previous *homeFiles) homeFiles {
		t.Helper()
		files := pollHome(t, profile, kind, previous)
		if pollHome(t, profile, kind, nil).digest != files.digest {
			t.Fatal("probe and watcher disagree")
		}
		return files
	}
	write(canonical, "\xff")
	invalid := check(nil)
	write(canonical, "ok")
	repaired := check(&invalid)
	if invalid.digest == repaired.digest {
		t.Fatal("repairing inherited instructions must invalidate discovery")
	}
	write(profile, "ab")
	own := check(&repaired)
	if own.digest == repaired.digest {
		t.Fatal("same-size override reused the default file's hash")
	}
	write(canonical, "ignored")
	if check(&own).digest != own.digest {
		t.Fatal("shadowed default changed discovery")
	}
}

func TestDshCatalogTracksCompatibilityGrantsAndRevocations(t *testing.T) {
	home := t.TempDir()
	kind := core.HarnessKindDsh
	absent := pollHome(t, home, kind, nil)
	for _, sdk := range []string{"profiles/sdk", "dsh-home/profiles/sdk"} {
		path := filepath.Join(home, sdk, "compatibility.json")
		if err := core.AtomicWrite(path, []byte(`{"mine@1.0.0":["0.2.2-rc.5"]}`)); err != nil {
			t.Fatal(err)
		}
		granted := pollHome(t, home, kind, &absent)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		revoked := pollHome(t, home, kind, &granted)
		if granted.digest == absent.digest || revoked.digest != absent.digest {
			t.Errorf("discovery did not track the grant and revocation in %s", sdk)
		}
	}
}

// An outage can give way to an expired login reported only on stderr.
func TestDiscoveryRetryWaitsForNewCredentialsAfterLoginExpires(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild(t, "profile_catalog::tests", t.Name(), t.TempDir(), log) {
		return
	}
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		config, homes := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		writeCodexAuthJSON(t, homes["solo"], "expired")
		calls := newCalls()
		catalog := withProbe(shutdown, func(profile string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				switch calls.Add(1) {
				case 1:
					return core.ProfileConfig{}, errors.New("network is unreachable")
				case 2:
					return core.ProfileConfig{}, &probeFailure{message: "worker exited", diagnostics: expiredLoginProbeError}
				}
				return TestChoices(profile), nil
			}
		})
		catalog.SyncNow(shutdown, &config)
		synctest.Wait()
		expectCalls(t, calls, 1, "startup failed offline")
		time.Sleep(retryDelays[0])
		synctest.Wait()
		expectCalls(t, calls, 2, "the retry hit an expired login")
		time.Sleep(2 * core.SyncInterval)
		synctest.Wait()
		expectCalls(t, calls, 2, "rejected credentials stay parked")
		warnings := strings.Join(log.At(slog.LevelWarn), "\n")
		if strings.Count(warnings, " message=profile discovery waiting for new credentials ") != 1 {
			t.Fatalf("want one credential warning, got %s", warnings)
		}

		writeCodexAuthJSON(t, homes["solo"], "renewed")
		time.Sleep(core.SyncInterval)
		synctest.Wait()
		expectCalls(t, calls, 3, "credential polling retried discovery")
		key := config.Profiles["solo"].CapabilitiesKey("solo")
		if catalog.Snapshot().Get().Profiles[key].Choices.Kind != core.CapabilityStateReady {
			t.Fatal("discovery did not publish the recovered profile")
		}
	})
}

func TestHomeEditRetriesRejectedLogin(t *testing.T) {
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		writeHomeModel(t, root, "solo", "wrong")
		calls := newCalls()
		catalog := withProbe(shutdown, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				if calls.Add(1) == 1 {
					return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
				}
				return readHomeChoices(homes, id)
			}
		})
		catalog.SyncNow(shutdown, &config)
		synctest.Wait()
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, calls, 1, "the rejected configuration has not changed")
		writeHomeModel(t, root, "solo", "corrected")
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, calls, 2, "the configuration changed without a new login")
		if !modelIs(currentModel(catalog, "solo"), "corrected") {
			t.Fatal("the new configuration did not recover discovery")
		}
	})
}

// A login refusal must also pause refreshes while stale choices are served.
func TestExpiredChoicesWaitForNewCredentialsAfterRefreshRefusal(t *testing.T) {
	log := core.NewCapturedLog()
	if !targets.GlobalLogInIsolatedChild(t, "profile_catalog::tests", t.Name(), t.TempDir(), log) {
		return
	}
	catalogTest(t, func(t *testing.T, shutdown context.Context) {
		root := t.TempDir()
		config, homes := homesConfig(root, []ProfileCandidate{{ID: "solo", Kind: core.HarnessKindCodex}})
		writeHomeModel(t, root, "solo", "old")
		writeCodexAuthJSON(t, homes["solo"], "expired")
		calls := newCalls()
		catalog := withProbe(shutdown, func(profile string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				switch calls.Add(1) {
				case 2, 3, 4, 5: // default and current model, before and after the edit
					return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
				}
				choices, err := readHomeChoices(homes, profile)
				choices.ObservedAt = time.Now().Add(-ChoicesLifetime).Unix()
				return choices, err
			}
		})
		catalog.SyncNow(shutdown, &config)
		synctest.Wait()
		time.Sleep(refreshCheckInterval)
		synctest.Wait()
		expectCalls(t, calls, 3, "both expiry refreshes failed")
		if got := strings.Count(strings.Join(log.At(slog.LevelWarn), "\n"), " message=profile discovery waiting for new credentials "); got != 1 {
			t.Fatalf("two entries rejected the same login, got %d warnings", got)
		}
		time.Sleep(refreshCheckInterval)
		synctest.Wait()
		if !modelIs(currentModel(catalog, "solo"), "old") {
			t.Fatal("the failed refresh must keep serving the old choices")
		}
		expectCalls(t, calls, 3, "expiry alone cannot retry rejected credentials")
		writeHomeModel(t, root, "solo", "new")
		catalog.watchHomes()
		synctest.Wait()
		expectCalls(t, calls, 5, "a new configuration refreshes both entries")
		time.Sleep(homeEditRetryWait + homeWatchInterval)
		synctest.Wait()
		expectCalls(t, calls, 5, "the same rejected edit must not retry on a timer")

		writeCodexAuthJSON(t, homes["solo"], "renewed")
		time.Sleep(core.SyncInterval)
		synctest.Wait()
		expectCalls(t, calls, 7, "credential polling refreshed both entries")
		if !modelIs(currentModel(catalog, "solo"), "new") {
			t.Fatal("the refresh did not publish the edited model")
		}
	})
}

func TestCodexOverlayEditWakesOnlyItsRejectedProfile(t *testing.T) {
	catalogTest(t, func(t *testing.T, ctx context.Context) {
		home := t.TempDir()
		config := TestConfig(nil)
		calls := map[string]*atomic.Int64{"a": newCalls(), "b": newCalls()}
		write := func(name, endpoint string) {
			t.Helper()
			path := filepath.Join(home, name+core.OverlaySuffix)
			text := "[model_providers.proxy]\nbase_url = 'https://" + endpoint + ".example/v1'\n"
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			setModified(t, path, time.Now())
		}
		const base = "model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://base.example/v1'\nwire_api = 'responses'\nenv_key = 'PROXY_KEY'\n"
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(base), 0o600); err != nil {
			t.Fatal(err)
		}
		for id := range calls {
			profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
			profile.CodexProfile = stringPointer(id)
			profile.Environment = core.EnvironmentFromMap(map[string]string{"PROXY_KEY": "unchanged"})
			config.Profiles[id] = profile
			write(id, "wrong")
		}
		catalog := withProbe(ctx, func(id string) ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				calls[id].Add(1)
				return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
			}
		})
		catalog.Sync(&config)
		synctest.Wait()
		check := func(want int64) {
			t.Helper()
			catalog.watchHomes()
			synctest.Wait()
			expectCalls(t, calls["a"], want, "selected overlay")
			expectCalls(t, calls["b"], 1, "unrelated overlay in the same home")
		}
		check(1)
		write("a", "fixed")
		check(2)
		write("a", "fixed")
		check(2)
		if err := os.Remove(filepath.Join(home, "a"+core.OverlaySuffix)); err != nil {
			t.Fatal(err)
		}
		check(3)
		write("a", "again")
		check(4)
	})
}

func TestCodexOverlayEditWaitsForExplicitRead(t *testing.T) {
	for _, mode := range []string{"disabled", "draft"} {
		t.Run(mode, func(t *testing.T) {
			catalogTest(t, func(t *testing.T, ctx context.Context) {
				config, homes := homesConfig(t.TempDir(), []ProfileCandidate{{ID: "p", Kind: core.HarnessKindCodex}})
				if err := os.MkdirAll(homes["p"], 0o700); err != nil {
					t.Fatal(err)
				}
				draft := mode == "draft"
				calls := newCalls()
				catalog := withProbe(ctx, func(id string) ProbeRun {
					return func(context.Context) (core.ProfileConfig, error) {
						calls.Add(1)
						return core.ProfileConfig{}, errors.New(expiredLoginProbeError)
					}
				})
				profile := config.Profiles["p"]
				profile.Enabled = draft
				profile.CodexProfile = stringPointer("selected")
				config.Profiles["p"] = profile
				if draft {
					live := cloneConfig(&config)
					profile.CodexProfile = stringPointer("live")
					live.Profiles["p"] = profile
					catalog.Sync(&live)
				} else {
					catalog.Sync(&config)
				}
				synctest.Wait()
				before := calls.Load()
				read := func() {
					t.Helper()
					if _, err := catalog.fetchSettledFor(ctx, &config, "p", nil, draft); err == nil {
						t.Fatal("expected rejection")
					}
					synctest.Wait()
				}
				read()
				if err := os.WriteFile(filepath.Join(homes["p"], "selected"+core.OverlaySuffix), []byte("model = 'edited'\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				catalog.watchHomes()
				synctest.Wait()
				expectCalls(t, calls, before+1, "unsaved or disabled selection must stay idle")
				read()
				read()
				expectCalls(t, calls, before+2, "one explicit retry after the overlay edit")
			})
		})
	}
}
