package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const interruptedRemovalResumeChild = "MJ_TEST_INTERRUPTED_REMOVAL_RESUME_CHILD"

// fakeInterruptedPodman has one container, the file $FAKE_STATE/removing,
// whose removal was interrupted. Like Podman it lists it, cannot inspect it,
// refuses its name to a new container until `rm --force` has finished the
// removal, and logs each call. A `run` whose name is free fails too, which
// ends the resume there.
const fakeInterruptedPodman = `#!/bin/sh
echo "$*" >>"$FAKE_STATE/log"
case "$1 $2" in
    'container ls')
        if [ ! -f "$FAKE_STATE/removing" ]; then echo '[]'
        elif [ "$6" = json ]; then
            printf '[{"ID":"` + fixtureEngineID + `","Names":["%s"],"Labels":{"dev.mj.managed":"true","dev.mj.session":"` + failedSessionID + `"},"State":"removing"}]' "$(cat "$FAKE_STATE/removing")"
        else echo "` + fixtureEngineID + ` $(cat "$FAKE_STATE/removing")|removing"; fi ;;
    'container inspect') echo 'Error: layer not known' >&2; exit 125 ;;
    'volume inspect') printf 'true|0123456789abcdef0123456789abcdef' ;;
    'rm --force') rm -f "$FAKE_STATE/removing" ;;
    'run '*)
        if [ -f "$FAKE_STATE/removing" ]; then echo 'the container name is already in use' >&2
        else echo 'fake run with a free name' >&2; fi
        exit 125 ;;
esac
`

// A session without a workspace volume is restored from its archive into a new
// container of the same name. The old container, whose removal was
// interrupted, holds that name until the restore finishes the removal.
func TestResumeFromArchiveFinishesAnInterruptedPodmanRemoval(t *testing.T) {
	if _, inChild := os.LookupEnv(interruptedRemovalResumeChild); !inChild {
		directory := t.TempDir()
		runIsolatedChild(t, failedIsolatedTest(t).
			Env(interruptedRemovalResumeChild, "1").
			// A remote target needs a portable worker; any existing file
			// satisfies the preflight so the test reaches provisioning.
			Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).
			Env("MJ_DATA_DIR", filepath.Join(directory, "data")).
			Env("MJ_CONFIG_DIR", filepath.Join(directory, "config")).
			Env("GH_TOKEN", "test-token"))
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	const sessionID = failedSessionID
	name, err := core.ResourceName(sessionID)
	requireNoError(t, err)
	archives := filepath.Join(os.Getenv("MJ_DATA_DIR"), "archives")
	requireNoError(t, os.MkdirAll(archives, 0o777))
	archived := WriteNetworkCheckpointArchive(archives, sessionID, 7)
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.Checkpoint = &archived
	session.Target = core.TargetLocatorSshPodman{Host: "builder.example.test", ContainerID: name, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	session.TargetTemplateID = "podman"

	config := ResumeCompatibilityConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
	// Over SSH, so that the test does not need local Podman support.
	config.Targets["podman"] = core.TargetTemplateSshPodman{
		SSH: core.SshConnection{Host: "builder.example.test", ExtraArgs: []string{}},
		ContainerTemplate: core.ContainerTemplate{
			Image:            "example.invalid/hel-test:latest",
			PullPolicy:       core.ImagePullPolicyNever,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStorageContainerLayer{},
		},
	}
	controller := preflightController(config, session)
	requireNoError(t, store.SaveState(&controller.State))

	host, tools := t.TempDir(), t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(host, "removing"), []byte(name), 0o666))
	core.InstallFakeCommand(tools, "podman", fakeInterruptedPodman)
	t.Setenv("FAKE_STATE", filepath.ToSlash(host))
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	shell, err := core.POSIXShellKeepingPATH()
	requireNoError(t, err)
	// The SSH host is this shell. It runs only what drives Podman; without
	// the rest the restore goes on without its caches.
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "ssh" || !strings.Contains(command.Args[len(command.Args)-1], "podman") {
			return core.CommandOutput{Status: 1, Stderr: []byte("not on this host")}, nil
		}
		remote := core.NewCommandSpec(shell, []string{"-c", command.Args[len(command.Args)-1]})
		if input, ok := command.SensitiveStdin(); ok {
			remote = remote.WithSensitiveStdin(input)
		}
		return core.ProcessExecutor{}.Execute(&remote)
	}}
	err = store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.ResumeSessionControlled(ctx, sessionID, "codex", "podman", store.SessionResumeOptions{}, executor)
		return err
	})
	log, logErr := os.ReadFile(filepath.Join(host, "log"))
	requireNoError(t, logErr)
	if err == nil || !strings.Contains(alternateErrorText(err), "fake run with a free name") {
		t.Fatalf("resume did not create the container: %s\n%s", alternateErrorText(err), log)
	}
}
