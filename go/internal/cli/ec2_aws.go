package cli

import (
	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type ec2Refusal = controller.Ec2Refusal

const (
	ec2RefusalPlacement    = controller.Ec2RefusalPlacement
	ec2RefusalInstanceType = controller.Ec2RefusalInstanceType
	ec2RefusalRegion       = controller.Ec2RefusalRegion
)

var (
	ec2DefinitiveLaunchRejection = controller.Ec2DefinitiveLaunchRejection
	ec2RefusalOf                 = controller.Ec2RefusalOf
	ec2Checked                   = controller.Ec2Checked
	ec2Tag                       = controller.Ec2Tag
)

func newEc2Cloud(options ec2AwsArgs) *controller.Ec2Cloud {
	return controller.NewEc2Cloud(options.region, options.awsProfile, core.ProcessExecutor{})
}

// EC2 list and create retain the field order of the CLI JSON output.
func ec2Object(pairs ...any) jsonvalue.Object {
	if len(pairs)%2 != 0 {
		panic("ec2Object takes key and value pairs")
	}
	object := make(jsonvalue.Object, 0, len(pairs)/2)
	for index := 0; index < len(pairs); index += 2 {
		object = append(object, jsonvalue.Member{Key: pairs[index].(string), Value: pairs[index+1]})
	}
	return object
}

func valueMember(value any, key string) any {
	if object, ok := value.(jsonvalue.Object); ok {
		member, _ := object.Get(key)
		return member
	}
	return nil
}

func valueString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

func valueArray(value any) ([]any, bool) {
	array, ok := value.([]any)
	return array, ok
}

func valueIs(value any, text string) bool {
	found, ok := value.(string)
	return ok && found == text
}
