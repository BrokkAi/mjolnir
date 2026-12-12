package cli

import (
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type ec2AwsFailure = controller.Ec2AwsFailure
type ec2PlacementUnavailable = controller.Ec2PlacementUnavailable
type ec2Refusal = controller.Ec2Refusal

const (
	ec2RefusalPlacement    = controller.Ec2RefusalPlacement
	ec2RefusalInstanceType = controller.Ec2RefusalInstanceType
	ec2RefusalRegion       = controller.Ec2RefusalRegion
)

var (
	ec2Object                    = controller.Ec2Object
	valueMember                  = controller.ValueMember
	valueElement                 = controller.ValueElement
	valueString                  = controller.ValueString
	valueArray                   = controller.ValueArray
	valueIs                      = controller.ValueIs
	valueUnsigned                = controller.ValueUnsigned
	requiredString               = controller.RequiredString
	requiredArray                = controller.RequiredArray
	ec2DefinitiveLaunchRejection = controller.Ec2DefinitiveLaunchRejection
	ec2RefusalOf                 = controller.Ec2RefusalOf
	ec2Checked                   = controller.Ec2Checked
	ec2Tag                       = controller.Ec2Tag
	ec2Tags                      = controller.Ec2Tags
	ec2AwsErrorCode              = controller.Ec2AwsErrorCode
	ec2AwsPermissionDenied       = controller.Ec2AwsPermissionDenied
)

type ec2Cloud struct{ options ec2AwsArgs }

func newEc2Cloud(options ec2AwsArgs) *ec2Cloud { return &ec2Cloud{options: options} }
func (c *ec2Cloud) cloud() *controller.Ec2Cloud {
	return controller.NewEc2Cloud(c.options.region, c.options.awsProfile, core.ProcessExecutor{})
}
func (c *ec2Cloud) call(service string, operation []string, request any) (any, error) {
	return c.cloud().Call(service, operation, request)
}
func (c *ec2Cloud) ec2(operation string, request any) (any, error) {
	return c.cloud().Ec2(operation, request)
}
func (c *ec2Cloud) instances() ([]any, error) { return c.cloud().Instances() }
