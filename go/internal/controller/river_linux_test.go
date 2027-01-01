package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRiverMigrationRejectsOverlappingHomes(t *testing.T) {
	home := t.TempDir()
	alias := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	p := core.NewHarnessProfile(core.HarnessKindRiver, t.TempDir())
	p.Environment = core.EnvironmentFromMap(map[string]string{"RIVER_PILOT_HOME": filepath.Join(home, "pilot")})
	cfg := core.DefaultConfig()
	cfg.Profiles["river"] = p
	cfg.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	for _, source := range []string{home, alias} {
		if err := checkRiverMigrationSources(&cfg, t.TempDir(), t.TempDir(), []HomeCopy{{Source: source}}); err == nil {
			t.Fatal("unrelated profile would copy River state")
		}
	}
	if err := checkRiverMigrationSources(&cfg, t.TempDir(), t.TempDir(), []HomeCopy{{Source: p.Home}}); err != nil {
		t.Fatal(err)
	}
}
