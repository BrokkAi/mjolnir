package cli

import (
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type ec2Record = controller.Ec2Record
type ec2LaunchSpec = controller.Ec2LaunchSpec
type ec2RecordState = controller.Ec2RecordState
type ec2Attempt = controller.Ec2Attempt

const (
	ec2RecordStatePreparing = controller.Ec2RecordStatePreparing
	ec2RecordStateActive    = controller.Ec2RecordStateActive
	ec2RecordStateCleanedUp = controller.Ec2RecordStateCleanedUp
)

var (
	ec2Records           = controller.Ec2Records
	ec2NewRecord         = controller.Ec2NewRecord
	ec2SaveAttempt       = controller.Ec2SaveAttempt
	ec2LockTargetContext = controller.Ec2LockTargetContext
	ec2Connection        = controller.Ec2Connection
	ec2ConnectionForUser = controller.Ec2ConnectionForUser
)

func ec2ExecuteSSH(ssh *core.SshConnection, script string, input []byte) (core.CommandOutput, error) {
	return controller.Ec2ExecuteSSH(core.ProcessExecutor{}, ssh, script, input)
}
