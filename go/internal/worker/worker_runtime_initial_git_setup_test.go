package worker

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestInitialACPSetupPublishesGitGeneration(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	defer relay.Close()
	generation, err := newGitSetup(root)
	if err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{"GIT_CONFIG_GLOBAL": filepath.Join(generation.path, "gitconfig")}
	setup, err := buildACPSetup(acpPreparationSetup{
		root: root, relay: relay, config: launchConfig(root),
		gitSetup: generation, sessionEnvironment: environment,
		supervisorSpec:  AcpSupervisorSpec{Environment: environment},
		sharedSubagents: newSharedSubagents(nil, nil),
		dispatchWake:    newDispatchWakeChannel(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer setup.releaseSockets()

	current, err := currentGitSetupPath(root)
	if err != nil {
		t.Fatal(err)
	}
	if current != generation.path {
		t.Fatalf("session Git setup resolves to %q, want launch generation %q", current, generation.path)
	}
}
