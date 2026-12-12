package controller

import (
	"strings"
	"testing"
)

// The embedded host scripts must travel with the generated user data.
func TestEc2BootstrapEmbedsHostSetup(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		pieces       []string
	}{
		{"podman ebs", Ec2Bootstrap(false), []string{Ec2SSHDScript, Ec2SysctlScript, Ec2EBSScript, Ec2EBSPodmanScript, Ec2ZpoolScript}},
		{"podman nvme", Ec2Bootstrap(true), []string{Ec2SSHDScript, Ec2SysctlScript, Ec2EBSScript, Ec2ZFSScript, Ec2ZpoolScript}},
		{"nitro", Ec2NitroBootstrap("x86_64"), []string{Ec2SSHDScript}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, part := range tc.pieces {
				if part == "" || !strings.Contains(tc.script, part) {
					t.Fatal("host setup missing from user data")
				}
			}
		})
	}
}
