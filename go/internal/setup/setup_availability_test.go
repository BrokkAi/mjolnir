package setup

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A configured profile is present when its own configuration is ready. The
// controller's PATH and profile home are not the selected target's harness
// installation: container images and Mjolnir's pinned managed runtimes supply
// the harness, so a missing local command must not hide the profile.
func TestProfilePresenceDoesNotRequireTheControllerCommand(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindAntigravity, filepath.Join(t.TempDir(), "missing-home"))
	for _, site := range CheckProfile("agy", profile, nil).Sites {
		if site.Failure != nil {
			t.Fatalf("profile presence at %v = %+v, want none missing", site.Site.OS, site.Failure)
		}
	}
}
