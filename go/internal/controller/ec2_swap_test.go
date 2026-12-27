package controller

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestEc2SwapPreservesRuntimeConfigurationAndRejectsRedirect(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	old := filepath.Join(root, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "id_ed25519")
	known := filepath.Join(filepath.Dir(old), "known_hosts")
	ssh := core.SshConnection{Host: "old", IdentityFile: &old, ExtraArgs: []string{"-o", "UserKnownHostsFile=" + known, "-o", "ServerAliveInterval=42"}}
	cache := "/custom/cache"
	_, _, err := core.ConfigUpdateTo(path, func(c *core.Config) (struct{}, error) {
		c.Machines["box"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work", TargetBuildCache: &core.TargetBuildCache{Directory: &cache}}
		c.Targets["box"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
		c.Targets["box-raw"] = core.TargetTemplateSshBare{SSH: ssh, WorkspacePrefix: "work", Permissions: core.PermissionModeGuardian}
		c.DisabledTargets["box-raw"] = struct{}{}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ip, platform := "203.0.113.9", "linux/arm64"
	record := Ec2Record{Operation: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", PublicIP: &ip, Platform: &platform, LocalNVMe: true}
	swap := func() error { return Ec2SwapTargetConfigLocked(context.Background(), root, path, "box", old, &record) }
	if err := swap(); err != nil {
		t.Fatal(err)
	}
	if err := swap(); err != nil {
		t.Fatal(err)
	}
	c, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	m := c.Machines["box"].(core.MachineSsh)
	pod := c.Targets["box"].(core.TargetTemplateSshPodman)
	if m.SSH.Host != ip || *m.TargetBuildCache.Directory != cache || pod.ContainerTemplate.Image != "example/image" || *pod.ContainerTemplate.Platform != platform || m.SSH.ExtraArgs[3] != "ServerAliveInterval=42" {
		t.Fatalf("customization lost: %+v %+v", m, pod)
	}
	if _, ok := c.DisabledTargets["box-raw"]; !ok {
		t.Fatal("disabled raw runtime lost")
	}
	_, _, err = core.ConfigUpdateTo(path, func(c *core.Config) (struct{}, error) { delete(c.Targets, "box"); return struct{}{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if err = swap(); !errors.Is(err, ErrEc2SwapTargetChanged) {
		t.Fatalf("missing target: %v", err)
	}
}

func TestEc2SwapRejectsMissingOrRedirectedConfiguration(t *testing.T) {
	for _, changed := range []string{"missing target", "wrong target type", "disabled target", "target on another key"} {
		t.Run(changed, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "config.toml")
			old := filepath.Join(root, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "id_ed25519")
			ssh := core.SshConnection{Host: "old", IdentityFile: &old}
			_, _, err := core.ConfigUpdateTo(path, func(c *core.Config) (struct{}, error) {
				c.Machines["box"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
				c.Targets["box"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
				switch changed {
				case "missing target":
					delete(c.Targets, "box")
				case "wrong target type":
					c.Targets["box"] = core.TargetTemplateLocalBare{}
				case "disabled target":
					c.DisabledTargets["box"] = struct{}{}
				case "target on another key":
					other := filepath.Join(root, "cccccccccccccccccccccccccccccccc", "id_ed25519")
					v := c.Targets["box"].(core.TargetTemplateSshPodman)
					v.SSH.IdentityFile = &other
					c.Targets["box"] = v
				}
				return struct{}{}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			ip, platform := "203.0.113.9", "linux/amd64"
			record := Ec2Record{Operation: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", PublicIP: &ip, Platform: &platform}
			if err := Ec2SwapTargetConfigLocked(context.Background(), root, path, "box", old, &record); !errors.Is(err, ErrEc2SwapTargetChanged) {
				t.Fatalf("swap: %v", err)
			}
		})
	}
}

// The machine was renamed after the host was created. The lineage still names
// the template, and the swap rewrites the machine the template reaches, with
// every runtime on it, under its new name.
func TestEc2SwapFollowsARenamedMachine(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	old := filepath.Join(root, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "id_ed25519")
	ssh := core.SshConnection{Host: "old", IdentityFile: &old}
	_, _, err := core.ConfigUpdateTo(path, func(c *core.Config) (struct{}, error) {
		c.Machines["renamed"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
		c.Targets["box"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
		c.Targets["box-raw"] = core.TargetTemplateSshBare{SSH: ssh, WorkspacePrefix: "work", Permissions: core.PermissionModeGuardian}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ip, platform := "203.0.113.9", "linux/arm64"
	record := Ec2Record{Operation: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", PublicIP: &ip, Platform: &platform}
	if err := Ec2SwapTargetConfigLocked(context.Background(), root, path, "box", old, &record); err != nil {
		t.Fatal(err)
	}
	c, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(root, record.Operation, "id_ed25519")
	machine := c.Machines["renamed"].(core.MachineSsh)
	pod := c.Targets["box"].(core.TargetTemplateSshPodman)
	raw := c.Targets["box-raw"].(core.TargetTemplateSshBare)
	if _, added := c.Machines["box"]; added || machine.SSH.Host != ip || *machine.SSH.IdentityFile != next || *pod.SSH.IdentityFile != next || *raw.SSH.IdentityFile != next {
		t.Fatalf("swap: machines %+v %+v %+v %+v", c.Machines, machine, pod, raw)
	}
}
