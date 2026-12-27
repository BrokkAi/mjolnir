package controller

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// ec2Manager is the value of the `mj:managed-by` tag on every resource
// `mj ec2` owns.
const ec2Manager = "mj-ec2"

// awsServiceResponse accepts only a response owned by the outer service
// operation, not an error returned while obtaining its credentials.
func awsServiceResponse(err error, service string) (string, *smithyhttp.ResponseError) {
	var operation *smithy.OperationError
	for err != nil {
		if op, ok := err.(*smithy.OperationError); ok {
			if operation != nil || op.ServiceID != service {
				return "", nil
			}
			operation = op
		} else if operation != nil {
			if service == s3.ServiceID {
				if response, ok := err.(interface {
					s3.ResponseError
					HTTPResponse() *smithyhttp.Response
				}); ok {
					var httpResponse *smithyhttp.ResponseError
					if errors.As(response, &httpResponse) {
						return operation.OperationName, httpResponse
					}
					return "", nil
				}
			} else if response, ok := err.(*awshttp.ResponseError); ok {
				return operation.OperationName, response.ResponseError
			}
			if _, ok := err.(smithy.APIError); ok {
				return "", nil
			}
		}
		err = errors.Unwrap(err)
	}
	return "", nil
}

// awsServiceFailure classifies only API errors carried by the service response.
func awsServiceFailure(err error, service string) (string, smithy.APIError) {
	operation, response := awsServiceResponse(err, service)
	if response == nil {
		return "", nil
	}
	for cause := response.Err; cause != nil; cause = errors.Unwrap(cause) {
		if _, nested := cause.(*smithy.OperationError); nested {
			return "", nil
		}
		if api, ok := cause.(smithy.APIError); ok {
			return operation, api
		}
	}
	return "", nil
}

func ec2Refusal(err error) (string, smithy.APIError) {
	return awsServiceFailure(err, ec2.ServiceID)
}

func awsOperationCode(err error, service, operation, code string) bool {
	found, api := awsServiceFailure(err, service)
	return found == operation && api != nil && api.ErrorCode() == code
}

func awsPermissionDenied(api smithy.APIError) bool {
	if api == nil {
		return false
	}
	switch api.ErrorCode() {
	case "AccessDenied", "AccessDeniedException", "UnauthorizedOperation":
		return true
	}
	return false
}

// StableAwsErrorKey is err's text with each AWS request ID and S3 host ID it
// carries replaced by a placeholder, so failures that differ only in those
// per-call identifiers compare equal. Other errors keep their text.
func StableAwsErrorKey(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	var visit func(error)
	visit = func(err error) {
		if id, ok := err.(interface{ ServiceRequestID() string }); ok && id.ServiceRequestID() != "" {
			text = strings.ReplaceAll(text, id.ServiceRequestID(), "<request-id>")
		}
		if id, ok := err.(interface{ ServiceHostID() string }); ok && id.ServiceHostID() != "" {
			text = strings.ReplaceAll(text, id.ServiceHostID(), "<host-id>")
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() []error }:
			for _, cause := range wrapped.Unwrap() {
				visit(cause)
			}
		case interface{ Unwrap() error }:
			if cause := wrapped.Unwrap(); cause != nil {
				visit(cause)
			}
		}
	}
	visit(err)
	return text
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
	operation, failure := ec2Refusal(err)
	if operation != "RunInstances" {
		return false
	}
	switch failure.ErrorCode() {
	case "UnauthorizedOperation", "AuthFailure", "AccessDenied", "AccessDeniedException",
		"InvalidParameterValue", "InvalidParameterCombination", "MissingParameter",
		"InvalidAMIID.NotFound", "InvalidSubnetID.NotFound", "InvalidGroup.NotFound",
		"InvalidKeyPair.NotFound", "OptInRequired":
		return true
	}
	return false
}

func ec2DefinitiveAddressAllocationRejection(err error) bool {
	operation, failure := ec2Refusal(err)
	if operation != "AllocateAddress" {
		return false
	}
	switch failure.ErrorCode() {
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
	operation, failure := ec2Refusal(err)
	if failure == nil {
		return 0, false
	}
	launching := operation == "RunInstances"
	switch failure.ErrorCode() {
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
			message := strings.ToLower(failure.ErrorMessage())
			if strings.Contains(message, "instance type") &&
				(strings.Contains(message, "availability zone") || strings.Contains(message, "region")) {
				return Ec2RefusalPlacement, true
			}
		}
	}
	return 0, false
}

// Ec2Cloud scopes clients to one region, profile and operation context.
// Executor runs local provisioning tools and SSH.
type Ec2Cloud struct {
	Region, AwsProfile *string
	Executor           core.CommandExecutor
	ctx                context.Context
	loadConfig         func(context.Context, *string, string) (aws.Config, error)
	shared             *atomic.Pointer[ec2Clients]
}

type ec2Clients struct {
	ec2 *ec2.Client
	sts *sts.Client
	iam *iam.Client
	ssm *ssm.Client
}

func NewEc2Cloud(region, profile *string, executor core.CommandExecutor) *Ec2Cloud {
	if executor == nil {
		executor = core.ProcessExecutor{}
	}
	return &Ec2Cloud{
		Region: region, AwsProfile: profile, Executor: executor, ctx: context.Background(),
		loadConfig: targets.LoadAWSConfig, shared: new(atomic.Pointer[ec2Clients]),
	}
}

// Initialize with the caller's context. A cancelled load must neither
// block another operation nor poison its credentials.
func (c *Ec2Cloud) clients(ctx context.Context) (*ec2Clients, error) {
	if clients := c.shared.Load(); clients != nil {
		return clients, nil
	}
	cfg, err := c.loadConfig(ctx, c.AwsProfile, aws.ToString(c.Region))
	if err != nil {
		return nil, err
	}
	clients := &ec2Clients{ec2: ec2.NewFromConfig(cfg), sts: sts.NewFromConfig(cfg), iam: iam.NewFromConfig(cfg), ssm: ssm.NewFromConfig(cfg)}
	c.shared.CompareAndSwap(nil, clients)
	return c.shared.Load(), nil
}

func (c *Ec2Cloud) Account(ctx context.Context) (string, error) {
	clients, err := c.clients(ctx)
	if err != nil {
		return "", err
	}
	out, err := clients.sts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}
	if aws.ToString(out.Account) == "" {
		return "", errors.New("AWS returned no account")
	}
	return *out.Account, nil
}

func (c *Ec2Cloud) AvailabilityZones() ([]string, error) {
	clients, err := c.clients(c.ctx)
	if err != nil {
		return nil, err
	}
	out, err := clients.ec2.DescribeAvailabilityZones(c.ctx, &ec2.DescribeAvailabilityZonesInput{Filters: []types.Filter{
		{Name: aws.String("zone-type"), Values: []string{"availability-zone"}},
		{Name: aws.String("state"), Values: []string{"available"}},
	}})
	if err != nil {
		return nil, err
	}
	var zones []string
	for _, z := range out.AvailabilityZones {
		if aws.ToString(z.ZoneName) == "" {
			return nil, errors.New("AWS returned no zone name")
		}
		zones = append(zones, *z.ZoneName)
	}
	return zones, nil
}

func (c *Ec2Cloud) Instances() ([]types.Instance, error) {
	return c.DescribeInstances(&ec2.DescribeInstancesInput{Filters: Ec2ManagedFilters(nil)})
}

func (c *Ec2Cloud) DescribeInstances(input *ec2.DescribeInstancesInput) ([]types.Instance, error) {
	clients, err := c.clients(c.ctx)
	if err != nil {
		return nil, err
	}
	pages := ec2.NewDescribeInstancesPaginator(clients.ec2, input)
	var instances []types.Instance
	for pages.HasMorePages() {
		page, err := pages.NextPage(c.ctx)
		if err != nil {
			return nil, err
		}
		if page.Reservations == nil {
			return nil, errors.New("AWS returned no reservation set")
		}
		for _, r := range page.Reservations {
			if r.Instances == nil {
				return nil, errors.New("AWS returned no instance set in reservation")
			}
			instances = append(instances, r.Instances...)
		}
	}
	return instances, nil
}

func (c *Ec2Cloud) SpotRequests(input *ec2.DescribeSpotInstanceRequestsInput) ([]types.SpotInstanceRequest, error) {
	clients, err := c.clients(c.ctx)
	if err != nil {
		return nil, err
	}
	pages := ec2.NewDescribeSpotInstanceRequestsPaginator(clients.ec2, input)
	var requests []types.SpotInstanceRequest
	for pages.HasMorePages() {
		page, err := pages.NextPage(c.ctx)
		if err != nil {
			return nil, err
		}
		if page.SpotInstanceRequests == nil {
			return nil, errors.New("AWS returned no spot instance request set")
		}
		requests = append(requests, page.SpotInstanceRequests...)
	}
	return requests, nil
}

func (c *Ec2Cloud) SecurityGroups(input *ec2.DescribeSecurityGroupsInput) ([]types.SecurityGroup, error) {
	clients, err := c.clients(c.ctx)
	if err != nil {
		return nil, err
	}
	return ec2SecurityGroups(c.ctx, clients.ec2, input)
}

func ec2SecurityGroups(ctx context.Context, client ec2.DescribeSecurityGroupsAPIClient, input *ec2.DescribeSecurityGroupsInput) ([]types.SecurityGroup, error) {
	pages := ec2.NewDescribeSecurityGroupsPaginator(client, input)
	var groups []types.SecurityGroup
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		if page.SecurityGroups == nil {
			return nil, errors.New("AWS returned no security group set")
		}
		groups = append(groups, page.SecurityGroups...)
	}
	return groups, nil
}

// Match the EC2 CLI running and terminated waiters (40 polls, 15 seconds apart).
const ec2PollInterval = 15 * time.Second
const ec2WaitDuration = 40 * ec2PollInterval

func (c *Ec2Cloud) WaitRunning(ids []string) error {
	clients, err := c.clients(c.ctx)
	if err != nil {
		return err
	}
	w := ec2.NewInstanceRunningWaiter(clients.ec2, func(o *ec2.InstanceRunningWaiterOptions) { o.MaxDelay = ec2PollInterval })
	return w.Wait(c.ctx, &ec2.DescribeInstancesInput{InstanceIds: ids}, ec2WaitDuration)
}

func (c *Ec2Cloud) WaitTerminated(ids []string) error {
	clients, err := c.clients(c.ctx)
	if err != nil {
		return err
	}
	w := ec2.NewInstanceTerminatedWaiter(clients.ec2, func(o *ec2.InstanceTerminatedWaiterOptions) { o.MaxDelay = ec2PollInterval })
	return w.Wait(c.ctx, &ec2.DescribeInstancesInput{InstanceIds: ids}, ec2WaitDuration)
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

func Ec2Tag(tags []types.Tag, key string) (string, bool) {
	for _, t := range tags {
		if aws.ToString(t.Key) == key && t.Value != nil {
			return *t.Value, true
		}
	}
	return "", false
}

func Ec2ManagedFilters(operation *string) []types.Filter {
	filters := []types.Filter{{Name: aws.String("tag:mj:managed-by"), Values: []string{ec2Manager}}}
	if operation != nil {
		filters = append(filters, types.Filter{Name: aws.String("tag:mj:operation"), Values: []string{*operation}})
	}
	return filters
}

func Ec2Tags(record *Ec2Record, resource types.ResourceType) types.TagSpecification {
	return types.TagSpecification{ResourceType: resource, Tags: []types.Tag{
		{Key: aws.String("mj:managed-by"), Value: aws.String(ec2Manager)},
		{Key: aws.String("mj:operation"), Value: &record.Operation},
		{Key: aws.String("mj:target"), Value: &record.Target},
		{Key: aws.String("Name"), Value: &record.Target},
	}}
}

func Ec2AwsErrorCode(err error, code string) bool {
	_, api := ec2Refusal(err)
	return api != nil && api.ErrorCode() == code
}

// Keep one set of clients and credentials across the account check and
// subsequent requests. Only the operation context and subprocesses change.
func (c *Ec2Cloud) withContext(ctx context.Context) *Ec2Cloud {
	copy := *c
	copy.ctx = ctx
	switch executor := c.Executor.(type) {
	case core.ProcessExecutor:
		copy.Executor = core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(ctx)
	case core.CancellableProcessExecutor:
		copy.Executor = executor.WithCancellation(ctx)
	}
	return &copy
}
