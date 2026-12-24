package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
)

// SpotInterruptionVerdict is the evidence AWS supplied for a host's loss.
//
//sumtype:decl
type SpotInterruptionVerdict interface{ spotInterruptionVerdict() }
type NotTerminated struct{}
type ShuttingDown struct{}
type ConfirmedSpot struct{ ReasonCode string }
type UserOrOtherTermination struct{ ReasonCode string }
type AuthFailed struct {
	Code string
	Err  error
}

func (NotTerminated) spotInterruptionVerdict()          {}
func (ShuttingDown) spotInterruptionVerdict()           {}
func (ConfirmedSpot) spotInterruptionVerdict()          {}
func (UserOrOtherTermination) spotInterruptionVerdict() {}
func (AuthFailed) spotInterruptionVerdict()             {}

func IsEc2AuthError(err error) (string, bool) {
	var failure smithy.APIError
	if !errors.As(err, &failure) {
		return "", false
	}
	switch failure.ErrorCode() {
	case "ExpiredToken", "ExpiredTokenException", "AuthFailure", "AccessDenied", "AccessDeniedException", "UnauthorizedOperation":
		return failure.ErrorCode(), true
	}
	return "", false
}

// ConfirmSpotInterruption requires positive AWS evidence of a Spot interruption.
func ConfirmSpotInterruption(ctx context.Context, record *Ec2Record, cloud *Ec2Cloud) (SpotInterruptionVerdict, error) {
	cloud = cloud.withContext(ctx)
	if record.InstanceID == nil || *record.InstanceID == "" {
		return nil, errors.New("EC2 record has no instance ID")
	}
	instances, err := cloud.DescribeInstances(&ec2.DescribeInstancesInput{InstanceIds: []string{*record.InstanceID}})
	if code, ok := IsEc2AuthError(err); ok {
		return AuthFailed{Code: code, Err: err}, nil
	}
	if err != nil && !Ec2AwsErrorCode(err, "InvalidInstanceID.NotFound") {
		return nil, err
	}
	instanceTerminated := false
	instanceReasonCode := ""
	if err == nil {
		if len(instances) != 1 || aws.ToString(instances[0].InstanceId) != *record.InstanceID {
			return nil, errors.New("AWS returned unexpected instance inventory")
		}
		instance := instances[0]
		if instance.State == nil || instance.State.Name == "" {
			return nil, errors.New("AWS returned no instance state")
		}
		state := string(instance.State.Name)
		switch state {
		case "pending", "running", "stopping", "stopped":
			return NotTerminated{}, nil
		case "shutting-down":
			return ShuttingDown{}, nil
		case "terminated":
			instanceTerminated = true
			code := ""
			if instance.StateReason != nil {
				code = aws.ToString(instance.StateReason.Code)
			}
			if code == "Server.SpotInstanceTermination" {
				return ConfirmedSpot{ReasonCode: code}, nil
			}
			if code != "" && (code != "Client.UserInitiatedShutdown" || record.SpotRequestID == nil || *record.SpotRequestID == "") {
				return UserOrOtherTermination{ReasonCode: code}, nil
			}
			instanceReasonCode = code
		default:
			return nil, fmt.Errorf("unknown EC2 instance state %q", state)
		}
	}
	account, err := cloud.Account(ctx)
	if code, ok := IsEc2AuthError(err); ok {
		return AuthFailed{Code: code, Err: err}, nil
	}
	if err != nil {
		return nil, err
	}
	if record.Account == "" || account != record.Account {
		return AuthFailed{Code: "AccountMismatch", Err: errors.New("AWS caller account does not match EC2 host record")}, nil
	}
	if record.SpotRequestID == nil || *record.SpotRequestID == "" {
		return UserOrOtherTermination{ReasonCode: instanceReasonCode}, nil
	}
	listed, err := cloud.SpotRequests(&ec2.DescribeSpotInstanceRequestsInput{SpotInstanceRequestIds: []string{*record.SpotRequestID}})
	if code, ok := IsEc2AuthError(err); ok {
		return AuthFailed{Code: code, Err: err}, nil
	}
	if Ec2AwsErrorCode(err, "InvalidSpotInstanceRequestID.NotFound") {
		return UserOrOtherTermination{ReasonCode: instanceReasonCode}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(listed) != 1 {
		return UserOrOtherTermination{ReasonCode: instanceReasonCode}, nil
	}
	request := listed[0]
	code := ""
	if request.Status != nil {
		code = aws.ToString(request.Status.Code)
	}
	state := string(request.State)
	matchesRequest := aws.ToString(request.SpotInstanceRequestId) == *record.SpotRequestID && aws.ToString(request.InstanceId) == *record.InstanceID
	if matchesRequest && (state == "closed" || state == "cancelled") && (code == "instance-terminated-no-capacity" || code == "instance-terminated-by-price" || code == "instance-terminated-by-experiment") {
		return ConfirmedSpot{ReasonCode: code}, nil
	}
	if instanceTerminated && matchesRequest && state == "active" && (code == "fulfilled" || code == "marked-for-termination") {
		return ShuttingDown{}, nil
	}
	if code == "" {
		code = instanceReasonCode
	}
	return UserOrOtherTermination{ReasonCode: code}, nil
}

// CheckEc2StandbyRunning revalidates an already bootstrapped instance before
// publishing its address. Only a known terminal or missing instance may skip
// termination during cleanup.
func CheckEc2StandbyRunning(ctx context.Context, cloud *Ec2Cloud, instanceID *string) (running, terminated bool, err error) {
	id := aws.ToString(instanceID)
	if id == "" {
		return false, true, nil
	}
	instances, err := cloud.withContext(ctx).DescribeInstances(&ec2.DescribeInstancesInput{InstanceIds: []string{id}})
	if Ec2AwsErrorCode(err, "InvalidInstanceID.NotFound") {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	if len(instances) == 0 {
		return false, true, nil
	}
	if len(instances) != 1 || aws.ToString(instances[0].InstanceId) != id || instances[0].State == nil || instances[0].State.Name == "" {
		return false, false, errors.New("AWS returned unexpected standby inventory")
	}
	state := instances[0].State.Name
	return state == types.InstanceStateNameRunning, state == types.InstanceStateNameTerminated, nil
}
