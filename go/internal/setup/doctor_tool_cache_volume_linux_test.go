package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A comparison that fails is reported, so a doctor run that says nothing
// means the caches share a filesystem. Here mbx answers, but a file stands
// where the default tool cache directory's parent belongs.
func TestDoctorReportsAToolCacheVolumeComparisonThatFailed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".cache", "mjolnir"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
	mbx := newFakeExecutor(
		respond(output("/usr/local/bin/mbx\nmbx 1.22.0")),
		respond(output(`{"version":1,"store":"/dev/mbx-cache/actions"}`)),
	)
	checks := toolCacheVolumeChecks(configStatus{Value: &config}, mbx)
	if len(checks) != 1 {
		t.Fatalf("%+v", checks)
	}
	check := checks[0]
	if check.ID != "build-cache.tools-volume:local" || check.Status != CheckStatusWarning ||
		!strings.HasPrefix(check.Detail, "Could not compare native tool cache and mbx cache volumes: ") ||
		!strings.Contains(check.Detail, filepath.Join(home, ".cache", "mjolnir")) {
		t.Fatalf("%+v", check)
	}
}
