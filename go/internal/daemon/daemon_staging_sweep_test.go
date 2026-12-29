package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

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
	sweep := stagingSweep{unremoved: map[string]bool{path: true}}
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	logs := captureLifecycleLogs(t)
	state.publishStagingWarning(sweep.scan(t.Context(), statusExecutor{}, core.RemoveAllLeftover))
	warning := state.stagingWarning.Load()
	if warning == nil || !strings.Contains(warning.English(), path) {
		t.Fatalf("expected a warning for %s", path)
	}
	for _, name := range []string{"unknown-one", "unknown-two"} {
		if err := os.Mkdir(filepath.Join(filepath.Dir(path), name), 0o700); err != nil {
			t.Fatal(err)
		}
		state.publishStagingWarning(sweep.scan(t.Context(), statusExecutor{}, core.RemoveAllLeftover))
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
	var sweep stagingSweep
	t.Setenv("MJ_INSTANCE", "other")
	checkInventory(nil, nil)
	if path, err := sweep.scan(t.Context(), nil, core.RemoveAllLeftover); err != nil || path != "" {
		t.Fatalf("unexpected warning for named instance: %q, %v", path, err)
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
	if path, err := sweep.scan(t.Context(), nil, core.RemoveAllLeftover); err == nil || path != "" {
		t.Fatalf("expected inspection error for unknown entries, got %q, %v", path, err)
	}
	checkAbsent(unused...)
	for _, path := range append(unknown, live.Path) {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}
