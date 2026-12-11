// Port of the tests in mj-worker/src/worker_runtime/harness_launch.rs.

//go:build unix

package worker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

func TestDshNodeEntrypointIsFrozenOutsideProjectCwd(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(bin, "dsh-acp")
	if err := os.WriteFile(entry, []byte("#!/usr/bin/env node\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	launch := PreparedHarnessLaunch{
		managedNode: &harnessinstall.ManagedNodeRuntime{Node: filepath.Join(bin, "node")},
		Spec: AcpSupervisorSpec{
			Command:             entry,
			Args:                []string{},
			Environment:         map[string]string{},
			ExcludedEnvironment: []string{},
			Cwd:                 filepath.Join(root, "missing-project"),
		},
		environment: map[string]string{"PATH": bin},
	}
	setup := t.TempDir()
	if err := freezeNodeEntrypoints(context.Background(), setup, &launch); err != nil {
		t.Fatal(err)
	}
	if launch.Spec.Command != filepath.Join(bin, "node") {
		t.Fatal(launch.Spec.Command)
	}
	if !slices.Equal(launch.Spec.Args, []string{entry}) {
		t.Fatal(launch.Spec.Args)
	}
}

// Hard-won: dsh-acp 0.8 always drives the JavaScript DSH runtime.
func TestDshAlwaysPreparesACompatibleNodeRuntime(t *testing.T) {
	ctx := context.Background()
	needed, err := needsNodeRuntime(ctx, core.HarnessKindDsh, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if !needed {
		t.Fatal("a missing PATH must select the managed Node fallback, not fail discovery")
	}

	tools := t.TempDir()
	current := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'dsh-acp %s'; fi\n", core.DshACPVersion)
	core.InstallFakeCommand(tools, "dsh-acp", current)
	environment := map[string]string{"PATH": tools}
	needed, err = needsNodeRuntime(ctx, core.HarnessKindDsh, environment)
	if err != nil {
		t.Fatal(err)
	}
	if !needed {
		t.Fatal("even a current ambient dsh-acp needs the JavaScript DSH runtime")
	}
}

func TestReviewerAndPrimaryHomesReadTheSameReplacedMachinePolicy(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	if err := os.Mkdir(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(shared, "config.toml")
	if err := core.AtomicWrite(policy, []byte("[target]\nmax_size = '100GiB'\n")); err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{"primary", "reviewer"} {
		environment := map[string]string{
			"MJ_MBX_CONFIG_DIR": shared,
			"XDG_CONFIG_HOME":   filepath.Join(root, home),
		}
		if err := linkBuildCacheConfiguration(context.Background(), environment); err != nil {
			t.Fatal(err)
		}
		if environment["XDG_CONFIG_HOME"] != filepath.Join(root, home) {
			t.Fatalf("XDG_CONFIG_HOME = %s", environment["XDG_CONFIG_HOME"])
		}
	}
	if err := core.AtomicWrite(policy, []byte("[target]\nmax_size = '300GiB'\n")); err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{"primary", "reviewer"} {
		body, err := os.ReadFile(filepath.Join(root, home, "mbx/config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != "[target]\nmax_size = '300GiB'\n" {
			t.Fatalf("%s reads %q", home, body)
		}
	}
}

// TestAMissingMachinePolicyDoesNotRefuseTheHarness: a failed optional cache
// must not refuse the harness. The controller deliberately starts a session
// without the shared cache when it cannot verify the in-container mbx copy,
// but the worker then refused to start because the unpublished policy was
// absent.
func TestAMissingMachinePolicyDoesNotRefuseTheHarness(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	missing := filepath.Join(root, "missing")
	if err := os.MkdirAll(filepath.Join(home, "mbx"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(missing, "config.toml"), filepath.Join(home, "mbx/config.toml")); err != nil {
		t.Fatal(err)
	}
	environment := map[string]string{
		"MJ_MBX_CONFIG_DIR": missing,
		"XDG_CONFIG_HOME":   home,
	}
	if err := linkBuildCacheConfiguration(context.Background(), environment); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "mbx/config.toml")); err == nil {
		t.Fatal("no machine policy may be visible")
	}
}

// Hard-won: #1849: a sibling test seeded the shared login environment from the session's process, prepending its tool-cache bin to PATH
func TestHarnessLaunchResolvesEmptyPathEntryInBridgeCwd(t *testing.T) {
	workerCwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.CreateTemp(workerCwd, "mj-bridge-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(other.Name())
	defer other.Close()
	name := filepath.Base(other.Name())
	if err := os.Chmod(other.Name(), 0o755); err != nil {
		t.Fatal(err)
	}
	// The launch resolves the command through the filesystem, so compare
	// canonical paths: on macOS a tempdir's `/var` is `/private/var`.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	expected := filepath.Join(root, name)
	if err := os.WriteFile(expected, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	core.InstallFakeCommand(tools, "node", "#!/bin/sh\necho v"+core.NodeVersion+"\n")
	core.InstallFakeCommand(tools, "npm", "#!/bin/sh\nexit 0\n")
	core.InstallFakeCommand(tools, "npx", "#!/bin/sh\nexit 0\n")
	spec := AcpSupervisorSpec{
		Command:             name,
		Args:                []string{},
		Environment:         map[string]string{"PATH": ":" + tools},
		ExcludedEnvironment: []string{},
		Cwd:                 root,
	}
	prepared, err := prepareHarnessPrivateLaunch(context.Background(), core.HarnessKindCodex, core.HarnessRuntimePolicyImage, core.ExecutionPolicyConfiguredApprovals, spec)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Spec.Command != expected {
		t.Fatalf("command %q, want %q", prepared.Spec.Command, expected)
	}
	entries := filepath.SplitList(prepared.environment["PATH"])
	if len(entries) == 0 || filepath.Clean(entries[0]) != root {
		t.Fatalf("PATH %q", prepared.environment["PATH"])
	}
}
