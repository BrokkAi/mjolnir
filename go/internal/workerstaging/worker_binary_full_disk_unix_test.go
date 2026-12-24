//go:build unix

package workerstaging

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// diskFillingExecutor fills the host's disk just before the upload with
// purpose.
type diskFillingExecutor struct {
	core.ProcessExecutor
	fill    func()
	purpose string
}

func (e diskFillingExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if command.Purpose == e.purpose {
		e.fill()
	}
	return e.ProcessExecutor.ExecuteWithStdin(command, input)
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
			_, err := StageMbxConfiguration(core.ProcessExecutor{}, locator, "policy", nil)
			return err
		}},
		"mbx policy through the host's script": {true, func(_ *testing.T, _ *targets.FullDiskHost, locator *core.TargetsTargetLocator, root string) error {
			_, err := StageSSHContainerMbx(core.ProcessExecutor{}, locator, root, "policy", nil, nil)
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
