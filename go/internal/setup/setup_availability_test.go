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
	// No response is scripted: any command probe would panic.
	executor := newFakeExecutor()
	if failure := ProfilePresence("agy", &profile, executor); failure != nil {
		t.Fatalf("profile presence = %+v, want nil", failure)
	}
}
