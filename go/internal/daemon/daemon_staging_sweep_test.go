package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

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
	checkAbsent(normal, companion)

	stale := fmt.Sprintf("p%d-1-234", os.Getpid())
	dead := []string{filepath.Join(normal, stale), filepath.Join(companion, stale)}
	legacy := []string{filepath.Join(normal, "123456789")}
	unused := slices.Concat(dead, legacy)
	for _, path := range unused {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	executor := core.NewBoundedProcessExecutor(15 * time.Second)
	t.Setenv("MJ_INSTANCE", "other")
	checkInventory(nil, nil)
	removeLeftoverStaging(t.Context(), executor)
	t.Setenv("MJ_INSTANCE", "")
	checkInventory(dead, legacy)

	live, err := core.CreateSecretStaging()
	if err != nil {
		t.Fatal(err)
	}
	defer live.Drop()
	decimal := filepath.Join(companion, "123456789")
	if err := os.Mkdir(decimal, 0o700); err != nil {
		t.Fatal(err)
	}
	removeLeftoverStaging(t.Context(), executor)
	checkAbsent(unused...)
	for _, path := range []string{live.Path, decimal} {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}
