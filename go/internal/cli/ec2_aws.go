// Port of mj-cli/src/ec2.rs: the AWS CLI boundary of `mj ec2` (the failures
// the CLI reports, the classification of a refused launch, and the calls)
// and the JSON values its requests and answers are made of.

package cli

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ec2Manager is the value of the `mj:managed-by` tag on every resource
// `mj ec2` owns.
const ec2Manager = "mj-ec2"

// ec2Object is `json!({...})`: the members in the order written, as
// serde_json holds them (it is built with preserve_order).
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

// valueMember is `value[key]`: the member, or null when value is not an
// object or has no such member.
func valueMember(value any, key string) any {
	if object, ok := value.(jsonvalue.Object); ok {
		member, _ := object.Get(key)
		return member
	}
	return nil
}

// valueElement is `value[index]`: the element, or null when value is not an
// array or is shorter.
func valueElement(value any, index int) any {
	if array, ok := value.([]any); ok && index < len(array) {
		return array[index]
	}
	return nil
}

// valueString is Value::as_str.
func valueString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// valueArray is Value::as_array.
func valueArray(value any) ([]any, bool) {
	array, ok := value.([]any)
	return array, ok
}

// valueIs is `value == "text"`.
func valueIs(value any, text string) bool {
	found, ok := value.(string)
	return ok && found == text
}

// valueUnsigned is Value::as_u64.
func valueUnsigned(value any) (uint64, bool) {
	switch number := value.(type) {
	case int64:
		if number >= 0 {
			return uint64(number), true
		}
	case uint64:
		return number, true
	}
	return 0, false
}

// requiredString is `value.as_str().context(message)?`.
func requiredString(value any, message string) (string, error) {
	text, ok := valueString(value)
	if !ok {
		return "", errors.New(message)
	}
	return text, nil
}

// requiredArray is `value.as_array().context(message)?`.
func requiredArray(value any, message string) ([]any, error) {
	array, ok := valueArray(value)
	if !ok {
		return nil, errors.New(message)
	}
	return array, nil
}

// ec2AwsFailure is an AWS CLI call that exited with an error.
type ec2AwsFailure struct {
	service   string
	operation string
	// code is the service's error code, when the CLI's service-error format
	// named one.
	code    *string
	message string
}

func (f *ec2AwsFailure) Error() string {
	return fmt.Sprintf("aws %s %s: %s", f.service, f.operation, f.message)
}

// ec2PlacementUnavailable is a placement that cannot work, found before
// anything was launched.
type ec2PlacementUnavailable string

func (p ec2PlacementUnavailable) Error() string { return string(p) }

// ec2Refusal is what a refused placement lets the search skip.
type ec2Refusal int

const (
	ec2RefusalPlacement ec2Refusal = iota + 1
	ec2RefusalInstanceType
	ec2RefusalRegion
)

// ec2DefinitiveLaunchRejection is whether the error is EC2's refusal of the
// launch request itself, so no instance can have started.
func ec2DefinitiveLaunchRejection(err error) bool {
	var failure *ec2AwsFailure
	if !errors.As(err, &failure) {
		return false
	}
	if failure.service != "ec2" || failure.operation != "run-instances" || failure.code == nil {
		return false
	}
	switch *failure.code {
	case "UnauthorizedOperation", "AuthFailure", "AccessDenied", "AccessDeniedException",
		"InvalidParameterValue", "InvalidParameterCombination", "MissingParameter",
		"InvalidAMIID.NotFound", "InvalidSubnetID.NotFound", "InvalidGroup.NotFound",
		"InvalidKeyPair.NotFound", "OptInRequired":
		return true
	}
	return false
}

// ec2RefusalOf is what the search may skip after err, or false when err ends
// it.
func ec2RefusalOf(err error, spot bool) (ec2Refusal, bool) {
	var placement ec2PlacementUnavailable
	if errors.As(err, &placement) {
		return ec2RefusalPlacement, true
	}
	var failure *ec2AwsFailure
	if !errors.As(err, &failure) {
		return 0, false
	}
	if failure.service != "ec2" || failure.code == nil {
		return 0, false
	}
	launching := failure.operation == "run-instances"
	switch *failure.code {
	case "OptInRequired":
		return ec2RefusalRegion, true
	case "VcpuLimitExceeded", "InstanceLimitExceeded":
		if launching {
			if spot {
				return ec2RefusalInstanceType, true
			}
			return ec2RefusalRegion, true
		}
	case "MaxSpotInstanceCountExceeded":
		if spot && launching {
			return ec2RefusalInstanceType, true
		}
	// SpotMaxPriceTooLow is absent on purpose: AWS leaves that request
	// open, so it may still launch and the launch stays uncertain.
	case "InsufficientInstanceCapacity", "InsufficientInstanceCapacityException",
		"UnfulfillableCapacity", "UnfulfillableCapacityException",
		"CapacityNotAvailable", "capacity-not-available", "unfulfillable":
		if launching {
			return ec2RefusalPlacement, true
		}
	case "Unsupported", "InvalidParameterValue":
		if launching {
			message := strings.ToLower(failure.message)
			if strings.Contains(message, "instance type") &&
				(strings.Contains(message, "availability zone") || strings.Contains(message, "region")) {
				return ec2RefusalPlacement, true
			}
		}
	}
	return 0, false
}

// ec2Cloud is the AWS CLI, for one region and credential profile.
type ec2Cloud struct {
	options ec2AwsArgs
	program string
}

func newEc2Cloud(options ec2AwsArgs) *ec2Cloud {
	return &ec2Cloud{options: options, program: "aws"}
}

// call runs one AWS CLI operation with request as its input and returns its
// JSON answer.
func (c *ec2Cloud) call(service string, operation []string, request any) (any, error) {
	body, err := jsonvalue.Marshal(request)
	if err != nil {
		return nil, err
	}
	arguments := []string{"--no-cli-pager", "--output", "json", "--cli-binary-format", "base64"}
	if c.options.region != nil {
		arguments = append(arguments, "--region", *c.options.region)
	}
	if c.options.awsProfile != nil {
		arguments = append(arguments, "--profile", *c.options.awsProfile)
	}
	arguments = append(arguments, service)
	arguments = append(arguments, operation...)
	arguments = append(arguments, "--cli-input-json", string(body))
	output, err := core.RunWithInput(exec.Command(c.program, arguments...), nil)
	if err != nil {
		return nil, fmt.Errorf("aws %s %s: %w", service, strings.Join(operation, " "), err) //l10n:ignore names the aws command that failed, then its cause
	}
	if !output.Status.Success() {
		stderr := core.LossyUTF8(output.Stderr)
		message := core.LossyUTF8(output.Stdout) + stderr
		// The AWS CLI's service-error format is stable; an unrecognized
		// response (including a lost acknowledgement) never permits retry.
		var code *string
		if _, rest, found := strings.Cut(stderr, "An error occurred ("); found {
			if name, _, found := strings.Cut(rest, ") when calling "); found {
				code = &name
			}
		}
		return nil, &ec2AwsFailure{
			service:   service,
			operation: strings.Join(operation, " "),
			code:      code,
			message:   client.ExitStatusDisplay(output.Status) + ": " + strings.TrimSpace(message),
		}
	}
	if ec2AllASCIIWhitespace(output.Stdout) {
		return nil, nil
	}
	answer, err := jsonvalue.Parse(output.Stdout)
	if err != nil {
		return nil, l10n.Errorf("decode AWS CLI JSON response: %w", err)
	}
	return answer, nil
}

// ec2AllASCIIWhitespace is Rust's `bytes.iter().all(u8::is_ascii_whitespace)`.
func ec2AllASCIIWhitespace(bytes []byte) bool {
	for _, b := range bytes {
		if b != ' ' && b != '\t' && b != '\n' && b != '\x0c' && b != '\r' {
			return false
		}
	}
	return true
}

func (c *ec2Cloud) ec2(operation string, request any) (any, error) {
	return c.call("ec2", []string{operation}, request)
}

// instances is every instance mj manages in the region.
func (c *ec2Cloud) instances() ([]any, error) {
	response, err := c.ec2("describe-instances", ec2Object("Filters", ec2ManagedFilters(nil)))
	if err != nil {
		return nil, err
	}
	reservations, err := requiredArray(valueMember(response, "Reservations"), "AWS returned no Reservations")
	if err != nil {
		return nil, err
	}
	var instances []any
	for _, reservation := range reservations {
		listed, err := requiredArray(valueMember(reservation, "Instances"), "AWS returned no Instances")
		if err != nil {
			return nil, err
		}
		instances = append(instances, listed...)
	}
	return instances, nil
}

// ec2Checked runs a command and requires it to succeed.
func ec2Checked(command *exec.Cmd, input []byte) (core.ProcessOutput, error) {
	output, err := core.RunWithInput(command, input)
	if err != nil {
		return core.ProcessOutput{}, err
	}
	if !output.Status.Success() {
		return core.ProcessOutput{}, l10n.Errorf("%s exited with %s: %s%s",
			command.Args[0], client.ExitStatusDisplay(output.Status), core.LossyUTF8(output.Stdout), core.LossyUTF8(output.Stderr))
	}
	return output, nil
}

// ec2Tag is the value of the tag key on an instance or resource.
func ec2Tag(value any, key string) (string, bool) {
	tags, ok := valueArray(valueMember(value, "Tags"))
	if !ok {
		return "", false
	}
	for _, tag := range tags {
		if valueIs(valueMember(tag, "Key"), key) {
			return valueString(valueMember(tag, "Value"))
		}
	}
	return "", false
}

// ec2ManagedFilters selects the resources mj owns, of one operation when
// given.
func ec2ManagedFilters(operation *string) []any {
	filters := []any{ec2Object("Name", "tag:mj:managed-by", "Values", []any{ec2Manager})}
	if operation != nil {
		filters = append(filters, ec2Object("Name", "tag:mj:operation", "Values", []any{*operation}))
	}
	return filters
}

// ec2Tags is the tag specification that makes a resource of the record's
// operation findable.
func ec2Tags(record *ec2Record, resource string) any {
	return ec2Object("ResourceType", resource, "Tags", []any{
		ec2Object("Key", "mj:managed-by", "Value", ec2Manager),
		ec2Object("Key", "mj:operation", "Value", record.Operation),
		ec2Object("Key", "mj:target", "Value", record.Target),
		ec2Object("Key", "Name", "Value", record.Target),
	})
}

// ec2AwsErrorCode is whether err is an AWS failure with exactly this code.
func ec2AwsErrorCode(err error, code string) bool {
	var failure *ec2AwsFailure
	return errors.As(err, &failure) && failure.code != nil && *failure.code == code
}

// ec2AwsPermissionDenied is whether err is AWS refusing the caller's
// permissions.
func ec2AwsPermissionDenied(err error) bool {
	var failure *ec2AwsFailure
	if !errors.As(err, &failure) || failure.code == nil {
		return false
	}
	switch *failure.code {
	case "AccessDenied", "AccessDeniedException", "UnauthorizedOperation":
		return true
	}
	return false
}
