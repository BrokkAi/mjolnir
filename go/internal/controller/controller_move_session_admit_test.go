package controller

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The refusal of a host-only Git origin names the machine the source runs
// on. An SSH host may be named `local`, the name the storage owner gives the
// daemon's own machine; it is still the SSH host, and `hostname` on the
// daemon's machine would name the wrong one.
func TestMoveBundleSourceRefusalNamesAnSSHHostNamedLocal(t *testing.T) {
	destination := "podman"
	controller := Controller{Config: core.DefaultConfig()}
	controller.Config.Targets = map[string]core.TargetTemplate{
		destination: core.TargetTemplateLocalPodman{ContainerTemplate: containerTarget("ghcr.io/example/dev:latest", core.ImagePullPolicyAuto)},
	}
	manifest := core.ArchiveManifest{Repositories: []core.RepositoryManifest{{Metadata: core.RepositoryMetadata{Origin: "/srv/git/project.git"}}}}
	for _, test := range []struct {
		name   string
		source core.TargetLocator
		host   string
		runs   bool
	}{
		{name: "ssh podman named local", source: core.TargetLocatorSshPodman{Host: "local", ContainerID: "c"}, host: "local"},
		{name: "ssh bare user at local", source: core.TargetLocatorSshBare{Host: "dev@local", Workspace: "w"}, host: "local"},
		{name: "ssh podman", source: core.TargetLocatorSshPodman{Host: "dev@builder", ContainerID: "c"}, host: "builder"},
		{name: "local podman", source: core.TargetLocatorLocalPodman{ContainerID: "c"}, host: "daemon-machine", runs: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ran := false
			executor := &checkpointTestsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				ran = true
				return core.CommandOutput{Stdout: []byte("daemon-machine\n")}, nil
			}}
			operation := core.MoveOperation{SourceTarget: test.source}
			operation.Selection.SessionID = "session"
			operation.Selection.TargetTemplateID = &destination
			err := controller.validateMoveBundleSources(&operation, &manifest, executor)
			if err == nil {
				t.Fatal("host-only origin was accepted")
			}
			if want := "reachable only from " + test.host + ","; !strings.Contains(err.Error(), want) {
				t.Fatalf("refusal %q does not contain %q", err.Error(), want)
			}
			if ran != test.runs {
				t.Fatalf("hostname ran = %v, want %v", ran, test.runs)
			}
		})
	}
}
