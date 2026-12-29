package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestStagingProbeDeadlineStartsAfterInventory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sweep := newStagingSweep()
		sweep.inspect = func() (core.SecretStagingInventory, error) {
			time.Sleep(30 * time.Second)
			return core.SecretStagingInventory{Dead: []string{"dead"}}, nil
		}
		checked := false
		sweep.check = func(probe core.CommandExecutor, paths []string) ([]string, []string, error) {
			checked = true
			time.Sleep(14 * time.Second)
			if probe.CancellationRequested() {
				t.Error("inventory consumed the process listing deadline")
			}
			time.Sleep(time.Second)
			if !probe.CancellationRequested() {
				t.Error("process listing outlived its 15-second deadline")
			}
			return nil, paths, nil
		}
		sweep.scan(t.Context(), &RuntimeState{revisions: newRuntimeRevisions(0)})
		if !checked {
			t.Fatal("process listing did not run")
		}
	})
}

func TestStagingWarningPrecedesBlockedRemoval(t *testing.T) {
	for _, source := range []string{"live owner", "earlier removal", "resolved"} {
		t.Run(source, func(t *testing.T) {
			first := deadStagingEntry(t)
			state := RuntimeState{revisions: newRuntimeRevisions(0)}
			sweep := newStagingSweep()
			blocked := first
			want := first
			if source == "live owner" {
				stage, err := core.CreateSecretStaging()
				if err != nil {
					t.Fatal(err)
				}
				defer stage.Drop()
				want = filepath.Dir(stage.Path)
				if err := os.Remove(stage.Path); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(stage.Path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if stage.Release() == nil {
					t.Fatal("expected cleanup to fail")
				}
			} else {
				if source == "resolved" {
					sweep.remove = func(string, core.Leftover) bool { return false }
					sweep.scan(t.Context(), &state)
					if warning := state.stagingWarning.Load(); warning == nil || !strings.Contains(warning.English(), first) {
						t.Fatal("missing initial warning")
					}
					if err := os.Remove(first); err != nil {
						t.Fatal(err)
					}
					want = ""
				}
				blocked = first + "5"
				if err := os.Mkdir(blocked, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			started, release := make(chan struct{}), make(chan struct{})
			sweep.remove = func(path string, _ core.Leftover) bool {
				if path == blocked {
					close(started)
					<-release
				}
				return false
			}
			ctx, cancel := context.WithCancel(t.Context())
			var work sync.WaitGroup
			work.Go(func() { state.removeLeftoverStaging(ctx, sweep) })
			t.Cleanup(func() {
				cancel()
				close(release)
				work.Wait()
			})
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("removal never started")
			}
			warning := state.stagingWarning.Load()
			if want == "" {
				if warning != nil {
					t.Fatalf("resolved warning still visible during unrelated removal: %s", warning.English())
				}
			} else if warning == nil || !strings.Contains(warning.English(), want) {
				t.Fatalf("expected warning for %s before removing %s", want, blocked)
			}
		})
	}
}

func deadStagingEntry(t *testing.T) string {
	t.Helper()
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	path := filepath.Join(core.CurrentDataLayout().StagingDir(), fmt.Sprintf("p%d-1-234", os.Getpid()))
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStagingLogsInspectionChangesBehindTheSameWarning(t *testing.T) {
	path := deadStagingEntry(t)
	// An earlier removal failed. The same path stays on the dashboard.
	sweep := newStagingSweep()
	sweep.unremoved[path] = true
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	logs := captureLifecycleLogs(t)
	sweep.scan(t.Context(), &state)
	warning := state.stagingWarning.Load()
	if warning == nil || !strings.Contains(warning.English(), path) {
		t.Fatalf("expected a warning for %s", path)
	}
	for _, name := range []string{"unknown-one", "unknown-two"} {
		if err := os.Mkdir(filepath.Join(filepath.Dir(path), name), 0o700); err != nil {
			t.Fatal(err)
		}
		sweep.scan(t.Context(), &state)
		if state.stagingWarning.Load() != warning || !strings.Contains(logs.String(), name) {
			t.Fatalf("expected the same banner and an immediate log for %s, got %s", name, logs)
		}
	}
}

func TestStartupSweepsDefaultAndDevStaging(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "LocalAppData", "XDG_DATA_HOME"} {
		t.Setenv(key, home)
	}
	t.Setenv("MJ_DATA_DIR", "")
	if err := os.Unsetenv("MJ_DATA_DIR"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_INSTANCE", "")
	layout := core.CurrentDataLayout()
	normal, companion := layout.StagingDir(), layout.Root()+"-dev-staging"
	checkInventory := func(dead, legacy []string) {
		t.Helper()
		got, err := core.InspectSecretStaging()
		slices.Sort(got.Dead)
		slices.Sort(dead)
		if err != nil || !slices.Equal(got.Dead, dead) || !slices.Equal(got.Legacy, legacy) || len(got.Failed) != 0 {
			t.Errorf("inventory = %+v, %v; want dead %v and legacy %v", got, err, dead, legacy)
		}
	}
	checkAbsent := func(paths ...string) {
		t.Helper()
		for _, path := range paths {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Errorf("expected %s absent, got %v", path, err)
			}
		}
	}
	checkInventory(nil, nil)
	checkAbsent(normal, companion, layout.LegacyStagingDir())

	stale := fmt.Sprintf("p%d-1-234", os.Getpid())
	dead := []string{filepath.Join(normal, stale), filepath.Join(companion, stale)}
	legacy := []string{filepath.Join(layout.LegacyStagingDir(), "123456789")}
	unused := slices.Concat(dead, legacy)
	for _, path := range unused {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sweep := newStagingSweep()
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	t.Setenv("MJ_INSTANCE", "other")
	checkInventory(nil, nil)
	sweep.scan(t.Context(), &state)
	if warning := state.stagingWarning.Load(); warning != nil {
		t.Fatalf("unexpected warning for named instance: %q", warning.English())
	}
	t.Setenv("MJ_INSTANCE", "")
	checkInventory(dead, legacy)

	live, err := core.CreateSecretStaging()
	if err != nil {
		t.Fatal(err)
	}
	defer live.Drop()
	// A valid name in the wrong directory gives no authority to delete it.
	unknown := []string{
		filepath.Join(normal, "123456789"),
		filepath.Join(companion, "123456789"),
		filepath.Join(layout.LegacyStagingDir(), stale),
	}
	for _, path := range unknown {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sweep.scan(t.Context(), &state)
	if warning := state.stagingWarning.Load(); warning == nil || !strings.Contains(warning.English(), "Could not check") {
		t.Fatal("expected inspection error for unknown entries")
	}
	checkAbsent(unused...)
	for _, path := range append(unknown, live.Path) {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}
