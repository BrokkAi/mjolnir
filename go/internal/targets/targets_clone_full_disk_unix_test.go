//go:build unix

package targets

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// `git` translates the full disk too (#2621).
func TestCheckoutOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	type plan func(host *FullDiskHost, bundle *core.ProjectBundleSpec) (core.CommandPlan, error)
	commit := "0123456789abcdef0123456789abcdef01234567"
	bundle := func(cutoff *core.HistoryCutoff) *core.ProjectBundleSpec {
		spec := testBundle()
		spec.Repositories = spec.Repositories[:1]
		spec.Repositories[0].URL = stringPointer("https://github.com/example/app.git")
		spec.Repositories[0].HistoryCutoff = cutoff
		return &spec
	}
	onHost := func(host *FullDiskHost, bundle *core.ProjectBundleSpec) (core.CommandPlan, error) {
		template := core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshBare, SSH: host.SSH, WorkspacePrefix: ".local/share/hel/workspaces"}
		return ProvisionPlan(&template, FullDiskSession, "test-instance", bundle, nil, nil)
	}
	for name, test := range map[string]struct {
		plan    plan
		purpose string
		cutoff  *core.HistoryCutoff
		full    string // "" is the host's home
	}{
		"clone on the host": {onHost, "clone app", nil, ""},
		"clone in a container": {func(host *FullDiskHost, bundle *core.ProjectBundleSpec) (core.CommandPlan, error) {
			template := core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateSshPodman, SSH: host.SSH, Container: &core.TargetsContainerTemplate{Image: "image"}}
			return ProvisionPlan(&template, FullDiskSession, "test-instance", bundle, nil, nil)
		}, "clone app", nil, "container"},
		"clone with a token on an instance": {func(host *FullDiskHost, bundle *core.ProjectBundleSpec) (core.CommandPlan, error) {
			locator := awsLocator()
			locator.SSH, locator.Workspace = host.SSH, ".local/share/hel/workspaces/"+FullDiskSession
			return ProvisionOnLocatorPlan(locator, FullDiskSession, bundle, core.FixedGithubToken(stringPointer("token")))
		}, "clone app", nil, ""},
		"recovered checkout on the host": {func(host *FullDiskHost, bundle *core.ProjectBundleSpec) (core.CommandPlan, error) {
			return RecoverCheckoutPlan(host.Bare(), FullDiskSession, bundle, host.Home+"/recovered", nil, nil)
		}, "clone app", nil, ""},
		"recovered checkout in a container": {func(host *FullDiskHost, bundle *core.ProjectBundleSpec) (core.CommandPlan, error) {
			return RecoverCheckoutPlan(host.Container(), FullDiskSession, bundle, "/workspace/recovered", core.FixedGithubToken(stringPointer("token")), nil)
		}, "clone app", nil, "container"},
		"history up to a commit":  {onHost, "fetch app history up to " + commit, &core.HistoryCutoff{Head: commit}, ""},
		"checkout of that commit": {onHost, "check out app at " + commit, &core.HistoryCutoff{Head: commit}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			host := NewFullDiskHost(t)
			plan, err := test.plan(host, bundle(test.cutoff))
			if err != nil {
				t.Fatal(err)
			}
			full := host.Home
			if test.full != "" {
				full = WholeHost
			}
			_, err = ExecuteChecked(core.ProcessExecutor{}, *findPurpose(t, plan.Commands, test.purpose))
			host.CheckRecorded(t, err, full)
		})
	}
}

// The worker that restores a checkpoint reports its Git's errors (#2621).
func TestRestoreOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	for name, workerRoot := range map[string]string{
		"host":      core.RemoteWorkersDirectory,
		"container": "container/workers",
	} {
		t.Run(name, func(t *testing.T) {
			host := NewFullDiskHost(t)
			locator := host.Bare()
			if name == "container" {
				locator = host.Container()
			}
			bin := filepath.Join(host.Home, workerRoot, FullDiskSession)
			if err := os.MkdirAll(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			core.InstallScriptOnlyFake(bin, "hel", `exec git -C "$HOME" fetch bundle`+"\n")
			command, err := OperationsFor(locator, nil).WorkerStdinCommand(FullDiskSession, "hel", "restore-checkpoint", false)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ExecuteChecked(core.ProcessExecutor{}, command)
			// A restore also writes the worker's files, so it states no path.
			host.CheckRecorded(t, err, WholeHost)
		})
	}
}
