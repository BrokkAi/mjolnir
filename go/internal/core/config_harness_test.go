// Port of the tests in mj-core/src/config/harness.rs.

package core

import (
	"fmt"
	"strings"
	"testing"
)

// The provider keys are OpenCode's own list, so they must come from the
// version Mjolnir runs.
func TestOpencodeProviderEnvironmentWasGeneratedFromThePinnedOpencode(t *testing.T) {
	header, _, _ := strings.Cut(opencodeProviderEnvironment, "\n")
	if !strings.HasPrefix(header, fmt.Sprintf("# OpenCode %s:", OpencodeVersion)) {
		t.Fatalf("regenerate go/internal/core/assets/opencode-provider-environment.txt with scripts/generate-opencode-provider-environment.py for the pinned OpenCode; it starts %q", header)
	}
}

// Hard-won: b50ff0048: a dashboard started before a Codex pin bump showed every Codex profile as discovery pending.
func TestCapabilitiesKeysDoNotDependOnThisBuildsHarnessPins(t *testing.T) {
	for _, kind := range HarnessKindAll {
		inputs, err := serdeJSON(NewHarnessProfile(kind, "/profiles/"+string(kind)).DiscoveryInputs())
		if err != nil {
			t.Fatal(err)
		}
		if install := Pin(kind).InstallID; install != "" && strings.Contains(string(inputs), install) {
			t.Fatalf("%s discovery inputs name this build's pin %q: %s", kind, install, inputs)
		}
	}
}
