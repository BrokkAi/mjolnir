package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type spotFixtureExecutor struct {
	core.ProcessExecutor
	responses map[string]string
	calls     []string
}

func (e *spotFixtureExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	for _, arg := range cmd.Args {
		if response, ok := e.responses[arg]; ok {
			e.calls = append(e.calls, arg)
			if strings.HasPrefix(response, "ERROR:") {
				return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (" + strings.TrimPrefix(response, "ERROR:") + ") when calling Test: denied")}, nil
			}
			return core.CommandOutput{Stdout: []byte(response)}, nil
		}
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command %v", cmd.Args)
}
func TestConfirmSpotInterruptionOnlyAcceptsDocumentedAwsSpotReasons(t *testing.T) {
	id, request := "i-1", "sir-1"
	record := &Ec2Record{InstanceID: &id, SpotRequestID: &request, Account: "123"}
	for _, tc := range []struct{ name, instance, identity, spot, want string }{
		{"running", `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"running"}}]}]}`, "", "", "running"},
		{"shutting", `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"shutting-down"}}]}]}`, "", "", "shutting"},
		{"reason", `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"terminated"},"StateReason":{"Code":"Server.SpotInstanceTermination"}}]}]}`, "", "", "spot"},
		{"user", `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"terminated"},"StateReason":{"Code":"Client.UserInitiatedShutdown"}}]}]}`, "", "", "other"},
		{"expired", "ERROR:ExpiredToken", "", "", "auth"},
		{"account", "ERROR:InvalidInstanceID.NotFound", `{"Account":"456"}`, "", "auth"},
		{"capacity", "ERROR:InvalidInstanceID.NotFound", `{"Account":"123"}`, `{"SpotInstanceRequests":[{"SpotInstanceRequestId":"sir-1","InstanceId":"i-1","State":"closed","Status":{"Code":"instance-terminated-no-capacity"}}]}`, "spot"},
		{"unknown", "ERROR:InvalidInstanceID.NotFound", `{"Account":"123"}`, `{"SpotInstanceRequests":[{"SpotInstanceRequestId":"sir-1","InstanceId":"i-1","State":"closed","Status":{"Code":"made-up"}}]}`, "other"},
		{"price absent reason", `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"terminated"}}]}]}`, `{"Account":"123"}`, `{"SpotInstanceRequests":[{"SpotInstanceRequestId":"sir-1","InstanceId":"i-1","State":"cancelled","Status":{"Code":"instance-terminated-by-price"}}]}`, "spot"},
		{"user spot status", "ERROR:InvalidInstanceID.NotFound", `{"Account":"123"}`, `{"SpotInstanceRequests":[{"SpotInstanceRequestId":"sir-1","InstanceId":"i-1","State":"closed","Status":{"Code":"instance-terminated-by-user"}}]}`, "other"},
		{"wrong instance", "ERROR:InvalidInstanceID.NotFound", `{"Account":"123"}`, `{"SpotInstanceRequests":[{"SpotInstanceRequestId":"sir-1","InstanceId":"i-other","State":"closed","Status":{"Code":"instance-terminated-no-capacity"}}]}`, "other"},
		{"nonterminal request", "ERROR:InvalidInstanceID.NotFound", `{"Account":"123"}`, `{"SpotInstanceRequests":[{"SpotInstanceRequestId":"sir-1","InstanceId":"i-1","State":"active","Status":{"Code":"instance-terminated-no-capacity"}}]}`, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &spotFixtureExecutor{responses: map[string]string{"describe-instances": tc.instance, "get-caller-identity": tc.identity, "describe-spot-instance-requests": tc.spot}}
			v, err := ConfirmSpotInterruption(context.Background(), record, NewEc2Cloud(nil, nil, e))
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			switch v.(type) {
			case NotTerminated:
				got = "running"
			case ShuttingDown:
				got = "shutting"
			case ConfirmedSpot:
				got = "spot"
			case UserOrOtherTermination:
				got = "other"
			case AuthFailed:
				got = "auth"
			}
			if got != tc.want {
				t.Fatalf("got %T, want %s", v, tc.want)
			}
		})
	}
}

type eipReleaseExecutor struct {
	core.ProcessExecutor
	calls     []string
	describes int
	unrelated bool
}

func (e *eipReleaseExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	for _, arg := range cmd.Args {
		switch arg {
		case "describe-addresses":
			e.calls = append(e.calls, arg)
			e.describes++
			instance := "i-1"
			if e.unrelated || e.describes > 1 {
				instance = "i-other"
			}
			return core.CommandOutput{Stdout: []byte(fmt.Sprintf(`{"Addresses":[{"AllocationId":"eipalloc-1","AssociationId":"assoc-1","InstanceId":%q,"Tags":[{"Key":"mj:managed-by","Value":"mj-ec2"},{"Key":"mj:operation","Value":"op"}]}]}`, instance))}, nil
		case "disassociate-address":
			e.calls = append(e.calls, arg)
			return core.CommandOutput{}, nil
		case "release-address":
			e.calls = append(e.calls, arg)
			return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (InvalidIPAddress.InUse) when calling ReleaseAddress: busy")}, nil
		}
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command %v", cmd.Args)
}
func TestReleaseEc2OperationEIPsHandlesInUseBackoffAndRefusesUnrelatedAssociation(t *testing.T) {
	for _, unrelated := range []bool{true, false} {
		e := &eipReleaseExecutor{unrelated: unrelated}
		err := ReleaseEc2OperationEIPs(context.Background(), NewEc2Cloud(nil, nil, e), "op", "i-1")
		if err == nil {
			t.Fatal("accepted unrelated association")
		}
		if unrelated && len(e.calls) != 1 {
			t.Fatalf("mutated unrelated address: %v", e.calls)
		}
		if !unrelated && (e.describes != 2 || len(e.calls) != 4) {
			t.Fatalf("did not recheck ownership: %v", e.calls)
		}
	}
}

func TestIsEc2AuthError(t *testing.T) {
	for _, code := range []string{"ExpiredToken", "ExpiredTokenException", "AuthFailure", "AccessDenied", "AccessDeniedException", "UnauthorizedOperation"} {
		err := &Ec2AwsFailure{code: &code}
		if got, ok := IsEc2AuthError(err); !ok || got != code {
			t.Fatalf("%s: %q %v", code, got, ok)
		}
	}
	if _, ok := IsEc2AuthError(errors.New("AccessDenied")); ok {
		t.Fatal("classified text as AWS auth error")
	}
}

func TestEc2SpotOperationsRespectCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	executor := &spotFixtureExecutor{responses: map[string]string{}}
	cloud := NewEc2Cloud(nil, nil, executor)
	id := "i-1"
	if _, err := ConfirmSpotInterruption(ctx, &Ec2Record{InstanceID: &id}, cloud); !errors.Is(err, context.Canceled) {
		t.Fatalf("confirmation: %v", err)
	}
	if err := ReleaseEc2OperationEIPs(ctx, cloud, "operation", id); !errors.Is(err, context.Canceled) {
		t.Fatalf("release: %v", err)
	}
	if len(executor.calls) != 0 {
		t.Fatalf("cancelled work invoked AWS: %v", executor.calls)
	}
}
