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
	for _, changed := range []string{"missing machine", "redirected machine", "missing target", "wrong target type", "redirected target"} {
		t.Run(changed, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "config.toml")
			old := filepath.Join(root, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "id_ed25519")
			ssh := core.SshConnection{Host: "old", IdentityFile: &old}
			_, _, err := core.ConfigUpdateTo(path, func(c *core.Config) (struct{}, error) {
				c.Machines["box"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
				c.Targets["box"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
				switch changed {
				case "missing machine":
					delete(c.Machines, "box")
				case "redirected machine":
					m := c.Machines["box"].(core.MachineSsh)
					m.SSH.Host = "elsewhere"
					c.Machines["box"] = m
				case "missing target":
					delete(c.Targets, "box")
				case "wrong target type":
					c.Targets["box"] = core.TargetTemplateLocalBare{}
				case "redirected target":
					v := c.Targets["box"].(core.TargetTemplateSshPodman)
					v.SSH.Host = "elsewhere"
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
