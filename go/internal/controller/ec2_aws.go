// Port of mj-cli/src/ec2.rs: the AWS CLI boundary of `mj ec2` (the failures
// the CLI reports, the classification of a refused launch, and the calls)
// and the JSON values its requests and answers are made of.

package controller

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync/atomic"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ec2Manager is the value of the `mj:managed-by` tag on every resource
// `mj ec2` owns.
const ec2Manager = "mj-ec2"

// Ec2Object is `json!({...})`: the members in the order written, as
// serde_json holds them (it is built with preserve_order).
func Ec2Object(pairs ...any) jsonvalue.Object {
	if len(pairs)%2 != 0 {
		panic("Ec2Object takes key and value pairs")
	}
	object := make(jsonvalue.Object, 0, len(pairs)/2)
	for index := 0; index < len(pairs); index += 2 {
		object = append(object, jsonvalue.Member{Key: pairs[index].(string), Value: pairs[index+1]})
	}
	return object
}

// ValueMember is `value[key]`: the member, or null when value is not an
// object or has no such member.
func ValueMember(value any, key string) any {
	if object, ok := value.(jsonvalue.Object); ok {
		member, _ := object.Get(key)
		return member
	}
	return nil
}

// ValueElement is `value[index]`: the element, or null when value is not an
// array or is shorter.
func ValueElement(value any, index int) any {
	if array, ok := value.([]any); ok && index < len(array) {
		return array[index]
	}
	return nil
}

// ValueString is Value::as_str.
func ValueString(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

// ValueArray is Value::as_array.
func ValueArray(value any) ([]any, bool) {
	array, ok := value.([]any)
	return array, ok
}

// ValueIs is `value == "text"`.
func ValueIs(value any, text string) bool {
	found, ok := value.(string)
	return ok && found == text
}

// ValueUnsigned is Value::as_u64.
func ValueUnsigned(value any) (uint64, bool) {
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

// RequiredString is `value.as_str().context(message)?`.
func RequiredString(value any, message string) (string, error) {
	text, ok := ValueString(value)
	if !ok {
		return "", errors.New(message)
	}
	return text, nil
}

// RequiredArray is `value.as_array().context(message)?`.
func RequiredArray(value any, message string) ([]any, error) {
	array, ok := ValueArray(value)
	if !ok {
		return nil, errors.New(message)
	}
	return array, nil
}

// Ec2AwsFailure is an AWS CLI call that exited with an error.
type Ec2AwsFailure struct {
	service   string
	Operation string
	// code is the service's error code, when the CLI's service-error format
	// named one.
	code    *string
	message string
}

func (f *Ec2AwsFailure) Error() string {
	return fmt.Sprintf("aws %s %s: %s", f.service, f.Operation, f.message)
}

// Ec2PlacementUnavailable is a placement that cannot work, found before
// anything was launched.
type Ec2PlacementUnavailable string

func (p Ec2PlacementUnavailable) Error() string { return string(p) }

// Ec2Refusal is what a refused placement lets the search skip.
type Ec2Refusal int

const (
	Ec2RefusalPlacement Ec2Refusal = iota + 1
	Ec2RefusalInstanceType
	Ec2RefusalRegion
)

// Ec2DefinitiveLaunchRejection is whether the error is EC2's refusal of the
// launch request itself, so no instance can have started.
func Ec2DefinitiveLaunchRejection(err error) bool {
	var failure *Ec2AwsFailure
	if !errors.As(err, &failure) {
		return false
	}
	if failure.service != "ec2" || failure.Operation != "run-instances" || failure.code == nil {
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

func ec2DefinitiveAddressAllocationRejection(err error) bool {
	var failure *Ec2AwsFailure
	if !errors.As(err, &failure) || failure.service != "ec2" || failure.Operation != "allocate-address" || failure.code == nil {
		return false
	}
	switch *failure.code {
	case "AddressLimitExceeded", "UnauthorizedOperation", "AuthFailure", "AccessDenied", "AccessDeniedException", "ExpiredToken", "ExpiredTokenException", "InvalidParameterValue", "InvalidParameterCombination", "MissingParameter", "OptInRequired", "InvalidTag.Malformed", "TagLimitExceeded":
		return true
	}
	return false
}

// Ec2RefusalOf is what the search may skip after err, or false when err ends
// it.
func Ec2RefusalOf(err error, spot bool) (Ec2Refusal, bool) {
	var placement Ec2PlacementUnavailable
	if errors.As(err, &placement) {
		return Ec2RefusalPlacement, true
	}
	var failure *Ec2AwsFailure
	if !errors.As(err, &failure) {
		return 0, false
	}
	if failure.service != "ec2" || failure.code == nil {
		return 0, false
	}
	launching := failure.Operation == "run-instances"
	switch *failure.code {
	case "OptInRequired":
		return Ec2RefusalRegion, true
	case "VcpuLimitExceeded", "InstanceLimitExceeded":
		if launching {
			if spot {
				return Ec2RefusalInstanceType, true
			}
			return Ec2RefusalRegion, true
		}
	case "MaxSpotInstanceCountExceeded":
		if spot && launching {
			return Ec2RefusalInstanceType, true
		}
	// SpotMaxPriceTooLow is absent on purpose: AWS leaves that request
	// open, so it may still launch and the launch stays uncertain.
	case "InsufficientInstanceCapacity", "InsufficientInstanceCapacityException",
		"UnfulfillableCapacity", "UnfulfillableCapacityException",
		"CapacityNotAvailable", "capacity-not-available", "unfulfillable":
		if launching {
			return Ec2RefusalPlacement, true
		}
	case "Unsupported", "InvalidParameterValue":
		if launching {
			message := strings.ToLower(failure.message)
			if strings.Contains(message, "instance type") &&
				(strings.Contains(message, "availability zone") || strings.Contains(message, "region")) {
				return Ec2RefusalPlacement, true
			}
		}
	}
	return 0, false
}

// Ec2Cloud is the AWS CLI, for one region and credential profile.
type Ec2Cloud struct {
	Region     *string
	AwsProfile *string
	Executor   core.CommandExecutor
}

// NewEc2Cloud builds an AWS CLI client using the supplied executor.
func NewEc2Cloud(region, profile *string, executor core.CommandExecutor) *Ec2Cloud {
	if executor == nil {
		executor = core.ProcessExecutor{}
	}
	return &Ec2Cloud{Region: region, AwsProfile: profile, Executor: executor}
}

// call runs one AWS CLI operation with request as its input and returns its
// JSON answer.
func (c *Ec2Cloud) Call(service string, operation []string, request any) (any, error) {
	body, err := jsonvalue.Marshal(request)
	if err != nil {
		return nil, err
	}
	arguments := []string{"--no-cli-pager", "--output", "json", "--cli-binary-format", "base64"}
	if c.Region != nil {
		arguments = append(arguments, "--region", *c.Region)
	}
	if c.AwsProfile != nil {
		arguments = append(arguments, "--profile", *c.AwsProfile)
	}
	arguments = append(arguments, service)
	arguments = append(arguments, operation...)
	arguments = append(arguments, "--cli-input-json", string(body))
	command := core.NewCommandSpec("aws", arguments)
	if service == "ec2" && len(operation) == 1 && operation[0] == "allocate-address" {
		command.Env["AWS_MAX_ATTEMPTS"] = "1"
	}
	output, err := c.Executor.Execute(&command)
	if err != nil {
		return nil, fmt.Errorf("aws %s %s: %w", service, strings.Join(operation, " "), err)
	}
	if output.Status != 0 {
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
		return nil, &Ec2AwsFailure{
			service:   service,
			Operation: strings.Join(operation, " "),
			code:      code,
			message:   fmt.Sprintf("exit status: %d: %s", output.Status, strings.TrimSpace(message)),
		}
	}
	if Ec2AllASCIIWhitespace(output.Stdout) {
		return nil, nil
	}
	answer, err := jsonvalue.Parse(output.Stdout)
	if err != nil {
		return nil, l10n.Errorf("decode AWS CLI JSON response: %w", err)
	}
	return answer, nil
}

// Ec2AllASCIIWhitespace is Rust's `bytes.iter().all(u8::is_ascii_whitespace)`.
func Ec2AllASCIIWhitespace(bytes []byte) bool {
	for _, b := range bytes {
		if b != ' ' && b != '\t' && b != '\n' && b != '\x0c' && b != '\r' {
			return false
		}
	}
	return true
}

func (c *Ec2Cloud) Ec2(operation string, request any) (any, error) {
	return c.Call("ec2", []string{operation}, request)
}

// instances is every instance mj manages in the region.
func (c *Ec2Cloud) Instances() ([]any, error) {
	response, err := c.Ec2("describe-instances", Ec2Object("Filters", Ec2ManagedFilters(nil)))
	if err != nil {
		return nil, err
	}
	reservations, err := RequiredArray(ValueMember(response, "Reservations"), "AWS returned no Reservations")
	if err != nil {
		return nil, err
	}
	var instances []any
	for _, reservation := range reservations {
		listed, err := RequiredArray(ValueMember(reservation, "Instances"), "AWS returned no Instances")
		if err != nil {
			return nil, err
		}
		instances = append(instances, listed...)
	}
	return instances, nil
}

// Ec2Checked runs a command and requires it to succeed.
func Ec2Checked(command *exec.Cmd, input []byte) (core.ProcessOutput, error) {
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

// Ec2Tag is the value of the tag key on an instance or resource.
func Ec2Tag(value any, key string) (string, bool) {
	tags, ok := ValueArray(ValueMember(value, "Tags"))
	if !ok {
		return "", false
	}
	for _, tag := range tags {
		if ValueIs(ValueMember(tag, "Key"), key) {
			return ValueString(ValueMember(tag, "Value"))
		}
	}
	return "", false
}

// Ec2ManagedFilters selects the resources mj owns, of one operation when
// given.
func Ec2ManagedFilters(operation *string) []any {
	filters := []any{Ec2Object("Name", "tag:mj:managed-by", "Values", []any{ec2Manager})}
	if operation != nil {
		filters = append(filters, Ec2Object("Name", "tag:mj:operation", "Values", []any{*operation}))
	}
	return filters
}

// Ec2Tags is the tag specification that makes a resource of the record's
// operation findable.
func Ec2Tags(record *Ec2Record, resource string) any {
	return Ec2Object("ResourceType", resource, "Tags", []any{
		Ec2Object("Key", "mj:managed-by", "Value", ec2Manager),
		Ec2Object("Key", "mj:operation", "Value", record.Operation),
		Ec2Object("Key", "mj:target", "Value", record.Target),
		Ec2Object("Key", "Name", "Value", record.Target),
	})
}

// Ec2AwsErrorCode is whether err is an AWS failure with exactly this code.
func Ec2AwsErrorCode(err error, code string) bool {
	var failure *Ec2AwsFailure
	return errors.As(err, &failure) && failure.code != nil && *failure.code == code
}

// Ec2AwsPermissionDenied is whether err is AWS refusing the caller's
// permissions.
func Ec2AwsPermissionDenied(err error) bool {
	var failure *Ec2AwsFailure
	if !errors.As(err, &failure) || failure.code == nil {
		return false
	}
	switch *failure.code {
	case "AccessDenied", "AccessDeniedException", "UnauthorizedOperation":
		return true
	}
	return false
}

// withContext keeps a caller's executor while making real subprocesses cancellable.
func (c *Ec2Cloud) withContext(ctx context.Context) *Ec2Cloud {
	copy := *c
	switch executor := c.Executor.(type) {
	case core.ProcessExecutor:
		copy.Executor = core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(ctx)
	case core.CancellableProcessExecutor:
		copy.Executor = executor.WithCancellation(ctx)
	}
	return &copy
}
