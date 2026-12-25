//go:build !darwin

package setup

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// With Podman running, a switched-off `local-podman` runtime's image is not
// checked; only the built-in target's is (#2901). A Mac has no local Podman
// preflight that passes (targets.VerifyLocalPodman refuses there), so this
// path does not exist on macOS.
func TestASwitchedOffPodmanRuntimeHasNoImageCheck(t *testing.T) {
	config := f2LoadConfig(t, "[targets.box-podman]\nkind = \"podman\"\nimage = \"ghcr.io/example/off:1\"\nenabled = false\n")
	running := newFakeExecutor(
		respond(output("podman version 5.4.2\n")),
		respond(output(rootlessPodmanInfo(t))),
		respond(failed("")),
		respond(output("")),
	)
	linux := targets.ApplePlatform{Kind: targets.ApplePlatformLinux}

	checks := podmanChecks(f2StatusOf(config), running, false, &linux)

	if got, want := f2CheckIDs(checks), []string{"runtime.podman", "runtime.podman.image:podman"}; !slices.Equal(got, want) || !AllReady(checks) {
		t.Fatalf("%q, want %q: %+v", got, want, checks)
	}
}
