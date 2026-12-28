//go:build unix

// The fake SSH host below runs the directory probe's real sh script on this
// machine, which a Windows host cannot.

package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A Nitro sandbox attaches no host directory, so a saved directory whose
// source exists on the Nitro host is not a retained checkout: once the sandbox
// is gone, Resume finds the environment absent. A Docker container that
// attached the same directory still finds its checkout retained there. The
// session's own sandbox decides, not a target edited since (#3226).
func TestResumeIgnoresSavedDirectoriesANitroSandboxNeverAttached(t *testing.T) {
	config := sshDockerRegistrationConfig(t)
	docker, ok := config.Targets["docker"].(core.TargetTemplateSshDocker)
	if !ok {
		t.Fatalf("the docker target is %T", config.Targets["docker"])
	}
	nitro := core.TargetTemplateSshNitro{SSH: docker.SSH, ContainerTemplate: docker.ContainerTemplate}
	// The saved directory's source exists on the host the probe reaches.
	source := t.TempDir()
	saved := []core.AdditionalMount{{Source: source, Destination: core.ContainerWorkspaceRoot(nil), Access: core.MountAccessRw}}
	// The sandbox or container is gone; the directory probe runs on this
	// machine in place of the SSH host.
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch {
		case command.Purpose == "check for Mjolnir Docker session container":
			return core.CommandOutput{}, nil
		case command.Purpose == "check for remote Mjolnir session sandbox":
			return core.CommandOutput{Status: 1}, nil
		case command.Purpose == "probe retained environment directory":
			local := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
			return core.ProcessExecutor{}.Execute(&local)
		}
		return core.CommandOutput{}, fmt.Errorf("unexpected operation %q", command.Purpose)
	}}
	id := "0123456789abcdef0123456789abcdef"
	name, err := core.ResourceName(id)
	requireNoError(t, err)
	for _, tc := range []struct {
		name       string
		ran        core.TargetTemplate
		configured core.TargetTemplate
		retained   bool
	}{
		{"nitro", nitro, nitro, false},
		{"nitro whose target now names docker", nitro, docker, false},
		{"docker", docker, docker, true},
		{"docker whose target now names nitro", docker, nitro, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := store.CheckpointTestSession(id)
			session.State = core.SessionStateError
			session.TargetTemplateID = "target"
			session.AdditionalMounts = saved
			if _, ok := tc.ran.(core.TargetTemplateSshNitro); ok {
				session.Target = core.TargetLocatorSshNitro{Host: "builder", ContainerID: name}
			} else {
				session.Target = core.TargetLocatorSshDocker{Host: "builder", ContainerID: name}
			}
			runtime := core.TargetRuntimeSettingsFromTemplate(tc.ran)
			session.TargetRuntime = &runtime
			config.Targets["target"] = tc.configured
			controller := preflightController(config, session)
			ctx := context.Background()
			condition := classifyResumeEnvironment(ctx, controller, id, executor)
			switch condition.(type) {
			case resumeEnvironmentRetainedContainerMissing:
				if !tc.retained {
					t.Errorf("the saved directory was taken for a retained checkout")
				}
			case resumeEnvironmentAbsent:
				if tc.retained {
					t.Errorf("the attached directory's retained checkout was not found")
				}
			default:
				t.Fatalf("%#v", condition)
			}
			want := observationAbsent
			if tc.retained {
				want = observationRetained
			}
			if got := controller.observeResume(ctx, &session, "target", executor, false); got != want {
				t.Errorf("observed %v, want %v", got, want)
			}
		})
	}
}
