package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/BrokkAi/acp-go/jsonvalue"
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
	var failure *Ec2AwsFailure
	if !errors.As(err, &failure) || failure.code == nil {
		return "", false
	}
	switch *failure.code {
	case "ExpiredToken", "ExpiredTokenException", "AuthFailure", "AccessDenied", "AccessDeniedException", "UnauthorizedOperation":
		return *failure.code, true
	}
	return "", false
}

// ConfirmSpotInterruption requires positive AWS evidence of a Spot interruption.
func ConfirmSpotInterruption(ctx context.Context, record *Ec2Record, cloud *Ec2Cloud) (SpotInterruptionVerdict, error) {
	cloud = cloud.withContext(ctx)
	if record.InstanceID == nil || *record.InstanceID == "" {
		return nil, errors.New("EC2 record has no instance ID")
	}
	call := func(service, operation string, request any) (any, SpotInterruptionVerdict, error) {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		response, err := cloud.Call(service, []string{operation}, request)
		if code, ok := IsEc2AuthError(err); ok {
			return nil, AuthFailed{Code: code, Err: err}, nil
		}
		return response, nil, err
	}
	response, verdict, err := call("ec2", "describe-instances", Ec2Object("InstanceIds", []any{*record.InstanceID}))
	if verdict != nil {
		return verdict, nil
	}
	if err != nil && !Ec2AwsErrorCode(err, "InvalidInstanceID.NotFound") {
		return nil, err
	}
	instanceTerminated := false
	instanceReasonCode := ""
	if err == nil {
		encoded, err := jsonvalue.Marshal(response)
		if err != nil {
			return nil, err
		}
		instance, state, err := strictEc2Instance(encoded, *record.InstanceID)
		if err != nil {
			return nil, err
		}
		switch state {
		case "pending", "running", "stopping", "stopped":
			return NotTerminated{}, nil
		case "shutting-down":
			return ShuttingDown{}, nil
		case "terminated":
			instanceTerminated = true
			code, _ := jsonString(jsonField(jsonField(instance, "StateReason"), "Code"))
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
	identity, verdict, err := call("sts", "get-caller-identity", Ec2Object())
	if verdict != nil {
		return verdict, nil
	}
	if err != nil {
		return nil, err
	}
	account, _ := ValueString(ValueMember(identity, "Account"))
	if record.Account == "" || account != record.Account {
		return AuthFailed{Code: "AccountMismatch", Err: errors.New("AWS caller account does not match EC2 host record")}, nil
	}
	if record.SpotRequestID == nil || *record.SpotRequestID == "" {
		return UserOrOtherTermination{ReasonCode: instanceReasonCode}, nil
	}
	requests, verdict, err := call("ec2", "describe-spot-instance-requests", Ec2Object("SpotInstanceRequestIds", []any{*record.SpotRequestID}))
	if verdict != nil {
		return verdict, nil
	}
	if Ec2AwsErrorCode(err, "InvalidSpotInstanceRequestID.NotFound") {
		return UserOrOtherTermination{ReasonCode: instanceReasonCode}, nil
	}
	if err != nil {
		return nil, err
	}
	listed, ok := ValueArray(ValueMember(requests, "SpotInstanceRequests"))
	if !ok || len(listed) != 1 {
		return UserOrOtherTermination{ReasonCode: instanceReasonCode}, nil
	}
	request := listed[0]
	code, _ := ValueString(ValueMember(ValueMember(request, "Status"), "Code"))
	state, _ := ValueString(ValueMember(request, "State"))
	matchesRequest := ValueIs(ValueMember(request, "SpotInstanceRequestId"), *record.SpotRequestID) && ValueIs(ValueMember(request, "InstanceId"), *record.InstanceID)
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
