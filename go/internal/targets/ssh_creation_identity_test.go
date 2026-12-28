//go:build unix

package targets

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestSSHCreationChecksAdmittedMachine(t *testing.T) {
	podman := sshContainerTarget(core.TargetsTargetTemplateSshPodman,
		containerTemplate("fake:image", core.ImagePullPolicyMissing, nil,
			core.TargetsPodmanWorkspaceStorage{Kind: core.TargetsPodmanWorkspaceStoragePodmanVolume}))
	nitro := sshDockerTemplate()
	nitro.Kind = core.TargetsTargetTemplateSshNitro
	admitted := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	for _, host := range []struct {
		engine, platform string
		target           *core.TargetsTargetTemplate
	}{
		{"docker", "Linux", sshDockerTemplate()},
		{"container", "Darwin", sshAppleContainerTemplate()},
		{"sudo", "Linux", nitro},
		{"podman", "Linux", podman},
	} {
		for _, tc := range []struct {
			name, expected, actual string
			refuse                 bool
		}{
			{"matched", admitted, admitted, false},
			{"unknown", "", "", false},
			{"redirected", admitted, other, true},
			{"unreadable", admitted, "", true},
		} {
			t.Run(host.engine+"/"+tc.name, func(t *testing.T) {
				root := fakeSSHPodmanEnvironment(t)
				bin := filepath.Join(root, "bin")
				fake := func(name, body string) {
					core.InstallScriptOnlyFake(bin, name, "#!/bin/sh\n"+body+"\n")
				}
				fake("uname", "echo "+host.platform)
				fake("cat", `if [ "$1" = /etc/machine-id ]; then
    [ -n "$DIGEST" ] || exit 1
    echo 0123456789abcdef0123456789abcdef
else /bin/cat "$@"; fi`)
				fake("ioreg", `[ -n "$DIGEST" ] && echo '"IOPlatformUUID" = "01234567-89AB-CDEF-0123-456789ABCDEF"'`)
				for _, hash := range []string{"sha256sum", "shasum"} {
					fake(hash, `/bin/cat >/dev/null; echo "$DIGEST  -"`)
				}
				if host.target != podman {
					fake(host.engine, `echo "$*" >>"$HOME/fake-podman/invocations"
[ "$MJ_TEST_SECRET" = 'secret $value' ] || exit 42
case "$1" in -n|run) echo fake-container-id ;; *) exec podman "$@" ;; esac`)
				}
				name := mustResourceName(t, testSession)
				bundle := testBundle()
				options := ProvisionOptions{MachineFingerprint: tc.expected}
				plan, err := ProvisionPlanNamed(host.target, testSession, "test-instance", &bundle, nil, nil, name, options)
				if err != nil {
					t.Fatal(err)
				}
				if err := plan.ProvideTargetEnvironmentSecret(host.target, "MJ_TEST_SECRET", "secret $value"); err != nil {
					t.Fatal(err)
				}
				creation, _, ok := plan.SplitAtTargetCreation()
				if !ok {
					t.Fatal("missing creation command")
				}
				command := creation.Commands[len(creation.Commands)-1]
				destination := host.target.SSH.Destination
				if command.Program != "ssh" || !command.CreatesTarget ||
					command.SSHSession == nil || command.SSHSession.Target.Destination != destination ||
					command.SSHDestination == nil || *command.SSHDestination != destination {
					t.Fatal(command)
				}
				input, ok := command.SensitiveStdin()
				if !ok {
					t.Fatal("missing sensitive stdin")
				}
				// Run the remote script locally without requesting an SSH session.
				remote := core.NewCommandSpec("sh", []string{"-c", lastArg(&command)}).WithSensitiveStdin(input)
				run := func(digest, image string) core.CommandOutput {
					return executeWithFakeDocker(t, root, &remote, environmentVariable{"DIGEST", digest},
						environmentVariable{"FAKE_IMAGE", image}, environmentVariable{"FAKE_SESSION", testSession},
						environmentVariable{"FAKE_TMP_VOLUME", name + "-tmp"})
				}
				if host.target == podman && tc.expected != "" {
					miss := run(admitted, "absent")
					if !ImageIsMissing(&miss) {
						t.Fatalf("lost image miss: %+v", miss)
					}
				}
				before := len(fakePodmanInvocations(root))
				out := run(tc.actual, "present")
				if tc.refuse {
					diagnostic := strings.ToLower(string(out.Stderr))
					if calls := fakePodmanInvocations(root); len(calls) != before || out.Status == 0 || ImageIsMissing(&out) ||
						!strings.Contains(diagnostic, "retry") || strings.Contains(diagnostic, admitted) || strings.Contains(diagnostic, other) {
						t.Fatalf("expected refusal before engine invocation, got %+v, calls %q", out, calls)
					}
				} else if out.Status != 0 || !strings.HasPrefix(string(out.Stdout), "fake-container-id\n") {
					t.Fatalf("creation failed: %+v", out)
				}
			})
		}
	}
}
