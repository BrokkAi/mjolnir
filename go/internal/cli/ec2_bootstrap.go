package cli

import "github.com/BrokkAi/mjolnir/go/internal/controller"

var (
	ec2EBSScript       = controller.Ec2EBSScript
	ec2EBSPodmanScript = controller.Ec2EBSPodmanScript
	ec2SSHDScript      = controller.Ec2SSHDScript
	ec2SysctlScript    = controller.Ec2SysctlScript
	ec2ZFSScript       = controller.Ec2ZFSScript
	ec2ZpoolScript     = controller.Ec2ZpoolScript
	ec2Bootstrap       = controller.Ec2Bootstrap
	ec2NitroBootstrap  = controller.Ec2NitroBootstrap
)
