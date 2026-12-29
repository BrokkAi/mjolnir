//go:build unix

package workerstaging

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// diskFillingExecutor fills the host's disk just before the command with
// purpose.
type diskFillingExecutor struct {
	core.ProcessExecutor
	fill    func()
	purpose string
}

func (e diskFillingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, nil)
}

func (e diskFillingExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if command.Purpose == e.purpose {
		e.fill()
	}
	if input == nil {
		return e.ProcessExecutor.Execute(command)
	}
	return e.ProcessExecutor.ExecuteWithStdin(command, input)
}

func (e diskFillingExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e diskFillingExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

// A full disk must be recognised on a host that does not use English (#2578).
func TestWorkerFilesOntoAFullForeignLanguageDiskAreRecorded(t *testing.T) {
	type upload func(t *testing.T, host *targets.FullDiskHost, locator *core.TargetsTargetLocator, root string) error
	token := func(_ *testing.T, _ *targets.FullDiskHost, locator *core.TargetsTargetLocator, root string) error {
		return WriteSessionGithubToken("token", core.ProcessExecutor{}, locator, root)
	}
	reload := func(t *testing.T, host *targets.FullDiskHost, locator *core.TargetsTargetLocator, root string) error {
		stage := t.TempDir()
		for _, name := range []string{"launch.json", "peer.json", "manifest.json", "profile/config.toml"} {
			path := filepath.Join(stage, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, path, []byte(name))
		}
		host.SetRoom(t, true)
		executor := diskFillingExecutor{fill: func() { host.SetRoom(t, false) }, purpose: "upload reload candidate manifest"}
		launch := filepath.Join(stage, "launch.json")
		return InstallReloadCandidate(executor, locator, targets.FullDiskSession, root, "candidate", filepath.Join(stage, "manifest.json"),
			StagedWorkerProfile{Launch: launch, Ownership: launch, Profile: filepath.Join(stage, "profile"), SharedPaths: []string{}})
	}
	for name, test := range map[string]struct {
		inContainer bool
		upload      upload
	}{
		"session token on the host":    {false, token},
		"session token in a container": {true, token},
		"reload manifest on the host":  {false, reload},
		"worker settings in a container": {true, func(_ *testing.T, _ *targets.FullDiskHost, locator *core.TargetsTargetLocator, root string) error {
			_, err := targets.ExecuteChecked(core.ProcessExecutor{}, writeLaunchConfigCommand(locator, root+"/settings.json", []byte("{}")))
			return err
		}},
		"mbx policy in a container": {true, func(_ *testing.T, _ *targets.FullDiskHost, locator *core.TargetsTargetLocator, _ string) error {
			_, err := LiveMbx(core.ProcessExecutor{}, locator, containerRoot, nil).StagePolicy("policy")
			return err
		}},
		"mbx policy through the host's script": {true, func(_ *testing.T, _ *targets.FullDiskHost, locator *core.TargetsTargetLocator, root string) error {
			_, err := LiveMbx(core.ProcessExecutor{}, locator, root, nil).StageSSHContainerMbx("policy", nil)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			locator, full := host.Bare(), host.Home
			if test.inContainer {
				locator, full = host.Container(), targets.WholeHost
			}
			root := host.Home + "/worker"
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			host.CheckRecorded(t, test.upload(t, host, locator, root), full)
		})
	}
}

// Programs other than `cat` translate the full disk too (#2599).
func TestWorkerPreparationOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	type prepare func(t *testing.T, executor core.CommandExecutor, host *targets.FullDiskHost, locator *core.TargetsTargetLocator) error
	profile := func(t *testing.T) string {
		source := t.TempDir()
		for _, name := range []string{"shared/skill.md", "naïve café.md"} {
			path := filepath.Join(source, name)
			storeMust(t, os.MkdirAll(filepath.Dir(path), 0o700))
			writeFixture(t, path, []byte(name))
		}
		return source
	}
	shared := []string{"shared"}
	legacy := func(t *testing.T, executor core.CommandExecutor, host *targets.FullDiskHost, _ *core.TargetsTargetLocator) error {
		return uploadLegacyProfileArchive(executor, host.SSH, profile(t), "incoming", shared)
	}
	workerFiles := func(t *testing.T, executor core.CommandExecutor, host *targets.FullDiskHost, locator *core.TargetsTargetLocator) error {
		stage := t.TempDir()
		for _, name := range []string{"launch.json", "ownership.json", core.WorkerPeerFile} {
			writeFixture(t, filepath.Join(stage, name), []byte("{}"))
		}
		return installWorkerProfileFiles(executor, locator, targets.FullDiskSession, "worker", "profile", StagedWorkerProfile{
			Launch: filepath.Join(stage, "launch.json"), Ownership: filepath.Join(stage, "ownership.json"),
			Profile: profile(t), SharedPaths: shared,
		}, "settings.json")
	}
	settings := func(_ *testing.T, executor core.CommandExecutor, host *targets.FullDiskHost, locator *core.TargetsTargetLocator) error {
		launch := core.WorkerLaunchConfig{Harness: core.HarnessKindClaude, HarnessRuntime: core.HarnessRuntimePolicyManaged, HarnessHome: host.Home + "/profile"}
		return PrepareInstalledManagedHarness(executor, locator, host.Home, &launch, []byte("{}"))
	}
	seed := func(t *testing.T, executor core.CommandExecutor, host *targets.FullDiskHost, locator *core.TargetsTargetLocator) error {
		return InstallMemorySeed(executor, locator, targets.FullDiskSession, profile(t), host.Home+"/memory", seedAttempt(1))
	}
	// Without hard links the shared worker is copied. The host's store
	// already holds it.
	worker := func(t *testing.T, executor core.CommandExecutor, host *targets.FullDiskHost, locator *core.TargetsTargetLocator) error {
		source := storeTestSource(t, t.TempDir(), "worker")
		digest, err := core.WorkerExecutableDigest(source)
		storeMust(t, err)
		storeMust(t, ensurePublished(core.ProcessExecutor{}, host.Bare(), targets.FullDiskSession, source, ".local/share/hel/workers/worker-binaries", digest))
		bin := t.TempDir()
		core.InstallScriptOnlyFake(bin, "ln", "exit 1\n")
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		return storeTestInstall(executor, *locator, targets.FullDiskSession, source)
	}
	cachedInContainer := func(t *testing.T, executor core.CommandExecutor, host *targets.FullDiskHost, locator *core.TargetsTargetLocator) error {
		published := filepath.Join(host.Home, "container/workers/worker-binaries")
		storeMust(t, os.MkdirAll(filepath.Dir(published), 0o700))
		storeMust(t, os.Symlink(filepath.Join(host.Home, ".local/share/hel/workers/worker-binaries"), published))
		return worker(t, executor, host, locator)
	}
	for name, test := range map[string]struct {
		inContainer bool
		purpose     string
		prepare     prepare
		wholeHost   bool
	}{
		// The settings and the harness are written by one command.
		"harness settings on the host":    {false, "prepare exact managed harness before worker startup", settings, true},
		"harness settings in a container": {true, "prepare exact managed harness before worker startup", settings, true},
		"memory seed on the host":         {false, "install project memory seed", seed, false},
		"memory seed in a container":      {true, "install project memory seed", seed, true},
		"profile archive":                 {false, "send profile content", legacy, false},
		"shared profile content":          {false, "publish profile content", legacy, false},
		"materialized profile":            {false, "materialize profile content", legacy, false},
		"negotiated profile":              {false, "send negotiated profile content", workerFiles, true},
		"profile home":                    {false, "install SSH harness profile allowlist", workerFiles, false},
		// The command goes on to write in the container.
		"files for a container":     {true, "install remote container worker", workerFiles, true},
		"worker on the host":        {false, "link shared Mjolnir worker into session", worker, false},
		"worker for a container":    {true, "install shared container worker", worker, false},
		"worker within a container": {true, "install shared container worker", cachedInContainer, true},
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			host.SetRoom(t, true)
			locator, full := host.Bare(), host.Home
			if test.inContainer {
				locator = host.Container()
			}
			if test.wholeHost {
				full = targets.WholeHost
			}
			filled := false
			executor := diskFillingExecutor{purpose: test.purpose, fill: func() {
				if !filled {
					host.SetRoom(t, false)
				}
				filled = true
			}}
			host.CheckRecorded(t, test.prepare(t, executor, host, locator), full)
		})
	}
}

// containerRoot is a worker's directory in a container.
const containerRoot = "/var/lib/hel/workers/" + targets.FullDiskSession

// containerInstalls are the scripts on a container's host that mix copies into
// the container with commands in it. A failed step reports its own status.
var containerInstalls = map[string]func(t *testing.T, locator *core.TargetsTargetLocator, source string) error{
	"worker files": func(t *testing.T, locator *core.TargetsTargetLocator, source string) error {
		profile := t.TempDir()
		writeFixture(t, filepath.Join(filepath.Dir(source), core.WorkerPeerFile), []byte("{}"))
		return installWorkerProfileFiles(core.ProcessExecutor{}, locator, targets.FullDiskSession, containerRoot, containerRoot+"/profile",
			StagedWorkerProfile{Launch: source, Ownership: source, Profile: profile}, "settings.json")
	},
	"replacement worker": func(_ *testing.T, locator *core.TargetsTargetLocator, source string) error {
		plan, err := binaryUploadPlan(locator, targets.FullDiskSession, &source, containerRoot+"/hel", &source)
		if err != nil {
			return err
		}
		_, err = targets.ExecuteChecked(core.ProcessExecutor{}, plan.Commands[0])
		return err
	},
	"mbx": func(_ *testing.T, locator *core.TargetsTargetLocator, source string) error {
		_, err := LiveMbx(core.ProcessExecutor{}, locator, containerRoot, nil).StageSSHContainerMbx("policy", &HostMbx{Program: source, Version: "1"})
		return err
	},
}

// `podman cp` names the container's path, and its status is the engine's own
// whatever failed.
func TestCopyIntoAFullContainerHoldsTheWholeHost(t *testing.T) {
	check := func(t *testing.T, install func(t *testing.T, locator *core.TargetsTargetLocator, source string) error) error {
		host := targets.NewFullDiskHost(t)
		host.SetRoom(t, true)
		err := install(t, host.Container(), storeTestSource(t, t.TempDir(), "worker"))
		host.CheckRecorded(t, err, targets.WholeHost)
		return err
	}
	for name, install := range containerInstalls {
		t.Run(name, func(t *testing.T) {
			if err := check(t, install); !strings.Contains(err.Error(), "failed with status 125") {
				t.Errorf("error = %v, want the copy's own status", err)
			}
		})
	}
	t.Run("shared worker", func(t *testing.T) {
		_ = check(t, func(_ *testing.T, locator *core.TargetsTargetLocator, source string) error {
			return storeTestInstall(core.ProcessExecutor{}, *locator, targets.FullDiskSession, source)
		})
	})
}

// The same scripts, when a step fails after a copy that succeeded: the engine
// names its own storage, and the copy of the profile a path in the container.
func TestAFailureAfterACopyIntoAContainerIsPlacedByItsStep(t *testing.T) {
	for name, test := range map[string]struct{ install, podman, full string }{
		"worker files":       {"worker files", "engine", targets.EngineStorageMount},
		"replacement worker": {"replacement worker", "engine", targets.EngineStorageMount},
		"mbx":                {"mbx", "engine", targets.EngineStorageMount},
		"profile copy":       {"worker files", "profile", targets.WholeHost},
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			host.SetRoom(t, true)
			bin := t.TempDir()
			copied := filepath.Join(bin, "copied")
			// `new` answers the inspection of the container's mbx.
			core.InstallScriptOnlyFake(bin, "podman", `case "$1 $2 `+test.podman+`" in
  "cp "*"/profile/. profile") path=/var/lib/hel/file ;;
  "cp "*) : >`+core.PosixQuote(copied)+`; exit 0 ;;
  *" engine") [ -e `+core.PosixQuote(copied)+` ] || { echo new; exit 0; }; path=$HOME/`+core.ContainerStoragePodman.Path()+`/exec ;;
  *) exit 0 ;;
esac
echo "Error: open $path: no space left on device" >&2
exit 125
`)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			err := containerInstalls[test.install](t, host.Container(), storeTestSource(t, t.TempDir(), "worker"))
			host.CheckRecorded(t, err, test.full)
			if _, missing := os.Stat(copied); missing != nil {
				t.Errorf("no copy succeeded before the failure: %v", missing)
			}
		})
	}
}
