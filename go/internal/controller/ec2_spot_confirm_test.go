package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/aws/smithy-go"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type spotFixtureExecutor struct {
	core.ProcessExecutor
	responses map[string]string
	calls     []string
}

func (e *spotFixtureExecutor) cloud(t *testing.T) *Ec2Cloud {
	return ec2FixtureCloud(t, e, func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		actions := map[string]string{"DescribeInstances": "describe-instances", "GetCallerIdentity": "get-caller-identity", "DescribeSpotInstanceRequests": "describe-spot-instance-requests", "DescribeAddresses": "describe-addresses", "ReleaseAddress": "release-address", "DescribeSecurityGroups": "describe-security-groups", "DescribeKeyPairs": "describe-key-pairs", "DescribeInstanceTypeOfferings": "describe-instance-type-offerings", "DescribeInstanceTypes": "describe-instance-types", "DescribeSubnets": "describe-subnets", "DescribeImages": "describe-images", "AuthorizeSecurityGroupIngress": "authorize-security-group-ingress", "RunInstances": "run-instances"}
		op := actions[r.Form.Get("Action")]
		if r.Header.Get("X-Amz-Target") == "AmazonSSM.GetParameter" {
			op = "get-parameter"
		}
		response, ok := e.responses[op]
		if !ok || op == "" {
			t.Fatalf("unexpected action %s", r.Form.Get("Action"))
		}
		e.calls = append(e.calls, op)
		if strings.HasPrefix(response, "ERROR:") {
			return ec2FixtureResponse(r, 400, `<Response><Errors><Error><Code>`+strings.TrimPrefix(response, "ERROR:")+`</Code><Message>denied</Message></Error></Errors></Response>`), nil
		}
		return ec2FixtureResponse(r, 200, response), nil
	})
}
func TestConfirmSpotInterruptionOnlyAcceptsDocumentedAwsSpotReasons(t *testing.T) {
	id, request := "i-1", "sir-1"
	record := &Ec2Record{InstanceID: &id, SpotRequestID: &request, Account: "123"}
	for _, tc := range []struct{ name, instance, identity, spot, want string }{
		{"running", `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>running</name></instanceState></item></instancesSet></item></reservationSet></Response>`, "", "", "running"},
		{"shutting", `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>shutting-down</name></instanceState></item></instancesSet></item></reservationSet></Response>`, "", "", "shutting"},
		{"reason", `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>terminated</name></instanceState><stateReason><code>Server.SpotInstanceTermination</code></stateReason></item></instancesSet></item></reservationSet></Response>`, "", "", "spot"},
		{"user", `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>terminated</name></instanceState><stateReason><code>Client.UserInitiatedShutdown</code></stateReason></item></instancesSet></item></reservationSet></Response>`, `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, `<Response><spotInstanceRequestSet><item><spotInstanceRequestId>sir-1</spotInstanceRequestId><instanceId>i-1</instanceId><state>closed</state><status><code>instance-terminated-by-user</code></status></item></spotInstanceRequestSet></Response>`, "other"},
		{"expired", "ERROR:ExpiredToken", "", "", "auth"},
		{"account", "ERROR:InvalidInstanceID.NotFound", `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>456</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, "", "auth"},
		{"capacity", "ERROR:InvalidInstanceID.NotFound", `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, `<Response><spotInstanceRequestSet><item><spotInstanceRequestId>sir-1</spotInstanceRequestId><instanceId>i-1</instanceId><state>closed</state><status><code>instance-terminated-no-capacity</code></status></item></spotInstanceRequestSet></Response>`, "spot"},
		{"unknown", "ERROR:InvalidInstanceID.NotFound", `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, `<Response><spotInstanceRequestSet><item><spotInstanceRequestId>sir-1</spotInstanceRequestId><instanceId>i-1</instanceId><state>closed</state><status><code>made-up</code></status></item></spotInstanceRequestSet></Response>`, "other"},
		{"price absent reason", `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>terminated</name></instanceState></item></instancesSet></item></reservationSet></Response>`, `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, `<Response><spotInstanceRequestSet><item><spotInstanceRequestId>sir-1</spotInstanceRequestId><instanceId>i-1</instanceId><state>cancelled</state><status><code>instance-terminated-by-price</code></status></item></spotInstanceRequestSet></Response>`, "spot"},
		{"user spot status", "ERROR:InvalidInstanceID.NotFound", `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, `<Response><spotInstanceRequestSet><item><spotInstanceRequestId>sir-1</spotInstanceRequestId><instanceId>i-1</instanceId><state>closed</state><status><code>instance-terminated-by-user</code></status></item></spotInstanceRequestSet></Response>`, "other"},
		{"wrong instance", "ERROR:InvalidInstanceID.NotFound", `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, `<Response><spotInstanceRequestSet><item><spotInstanceRequestId>sir-1</spotInstanceRequestId><instanceId>i-other</instanceId><state>closed</state><status><code>instance-terminated-no-capacity</code></status></item></spotInstanceRequestSet></Response>`, "other"},
		{"nonterminal request", "ERROR:InvalidInstanceID.NotFound", `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, `<Response><spotInstanceRequestSet><item><spotInstanceRequestId>sir-1</spotInstanceRequestId><instanceId>i-1</instanceId><state>active</state><status><code>instance-terminated-no-capacity</code></status></item></spotInstanceRequestSet></Response>`, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &spotFixtureExecutor{responses: map[string]string{"describe-instances": tc.instance, "get-caller-identity": tc.identity, "describe-spot-instance-requests": tc.spot}}
			v, err := ConfirmSpotInterruption(context.Background(), record, e.cloud(t))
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

func (e *eipReleaseExecutor) cloud(t *testing.T) *Ec2Cloud {
	return ec2FixtureCloud(t, e, func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		op := r.Form.Get("Action")
		e.calls = append(e.calls, op)
		switch op {
		case "DescribeAddresses":
			e.describes++
			instance := "i-1"
			if e.unrelated || e.describes > 1 {
				instance = "i-other"
			}
			return ec2FixtureResponse(r, 200, fmt.Sprintf(`<Response><addressesSet><item><allocationId>eipalloc-1</allocationId><associationId>assoc-1</associationId><instanceId>%s</instanceId><tagSet><item><key>mj:managed-by</key><value>mj-ec2</value></item><item><key>mj:operation</key><value>op</value></item></tagSet></item></addressesSet></Response>`, instance)), nil
		case "DisassociateAddress":
			return ec2FixtureResponse(r, 200, `<Response/>`), nil
		case "ReleaseAddress":
			return ec2FixtureResponse(r, 400, `<Response><Errors><Error><Code>InvalidIPAddress.InUse</Code><Message>busy</Message></Error></Errors></Response>`), nil
		default:
			t.Fatalf("unexpected action %s", op)
			return nil, nil
		}
	})
}
func TestReleaseEc2OperationEIPsHandlesInUseBackoffAndRefusesUnrelatedAssociation(t *testing.T) {
	for _, unrelated := range []bool{true, false} {
		e := &eipReleaseExecutor{unrelated: unrelated}
		err := ReleaseEc2OperationEIPs(context.Background(), e.cloud(t), "op", "i-1")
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
		err := &smithy.GenericAPIError{Code: code, Message: "denied"}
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
	cloud := executor.cloud(t)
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

func TestConfirmSpotInterruptionFISAndUserTermination(t *testing.T) {
	const user = `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>terminated</name></instanceState><stateReason><code>Client.UserInitiatedShutdown</code></stateReason></item></instancesSet></item></reservationSet></Response>`
	const initiated = `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>terminated</name></instanceState><stateReason><code>Client.InstanceInitiatedShutdown</code></stateReason></item></instancesSet></item></reservationSet></Response>`
	for _, tc := range []struct {
		name, instance, requestState, requestStatus, wantReason string
		noRequest, wantSpot, wantShuttingDown, noFurther        bool
	}{
		{name: "manual user", instance: user, requestState: "closed", requestStatus: "instance-terminated-by-user", wantReason: "instance-terminated-by-user"},
		{name: "FIS user reason", instance: user, requestState: "closed", requestStatus: "instance-terminated-by-experiment", wantSpot: true},
		{name: "FIS missing instance", instance: "ERROR:InvalidInstanceID.NotFound", requestState: "closed", requestStatus: "instance-terminated-by-experiment", wantSpot: true},
		{name: "transitional active fulfilled", instance: user, requestState: "active", requestStatus: "fulfilled", wantShuttingDown: true},
		{name: "transitional active marked", instance: user, requestState: "active", requestStatus: "marked-for-termination", wantShuttingDown: true},
		{name: "request gone", instance: user, requestStatus: "ERROR:InvalidSpotInstanceRequestID.NotFound", wantReason: "Client.UserInitiatedShutdown"},
		{name: "instance initiated", instance: initiated, wantReason: "Client.InstanceInitiatedShutdown", noFurther: true},
		{name: "user no request", instance: user, noRequest: true, wantReason: "Client.UserInitiatedShutdown", noFurther: true},
		{name: "no status", instance: user, requestState: "closed", requestStatus: "empty-status", wantReason: "Client.UserInitiatedShutdown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, request := "i-1", "sir-1"
			rec := &Ec2Record{InstanceID: &id, SpotRequestID: &request, Account: "123"}
			if tc.noRequest {
				rec.SpotRequestID = nil
			}
			spot := tc.requestStatus
			if !strings.HasPrefix(spot, "ERROR:") {
				if spot == "empty-status" {
					spot = ""
				}
				state := tc.requestState
				if state == "" {
					state = "closed"
				}
				spot = fmt.Sprintf(`<Response><spotInstanceRequestSet><item><spotInstanceRequestId>sir-1</spotInstanceRequestId><instanceId>i-1</instanceId><state>%s</state><status><code>%s</code></status></item></spotInstanceRequestSet></Response>`, state, spot)
			}
			exec := &spotFixtureExecutor{responses: map[string]string{"describe-instances": tc.instance, "get-caller-identity": `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, "describe-spot-instance-requests": spot}}
			verdict, err := ConfirmSpotInterruption(t.Context(), rec, exec.cloud(t))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantSpot {
				if _, ok := verdict.(ConfirmedSpot); !ok {
					t.Fatalf("verdict %T %+v", verdict, verdict)
				}
			} else if tc.wantShuttingDown {
				if _, ok := verdict.(ShuttingDown); !ok {
					t.Fatalf("verdict %T %+v", verdict, verdict)
				}
			} else {
				other, ok := verdict.(UserOrOtherTermination)
				if !ok || other.ReasonCode != tc.wantReason {
					t.Fatalf("verdict %T %+v", verdict, verdict)
				}
			}
			if tc.noFurther && len(exec.calls) != 1 {
				t.Fatalf("unexpected AWS calls %v", exec.calls)
			}
		})
	}
}

func TestEc2StandbyRunningRequiresPositiveInventory(t *testing.T) {
	id := "i-1"
	instance := func(id, state string) string {
		return fmt.Sprintf(`<Response><reservationSet><item><instancesSet><item><instanceId>%s</instanceId><instanceState><name>%s</name></instanceState></item></instancesSet></item></reservationSet></Response>`, id, state)
	}
	for _, tc := range []struct {
		name, reply                  string
		running, terminated, wantErr bool
	}{
		{"running", instance(id, "running"), true, false, false},
		{"shutting-down", instance(id, "shutting-down"), false, false, false},
		{"stopped", instance(id, "stopped"), false, false, false},
		{"terminated", instance(id, "terminated"), false, true, false},
		{"missing", "ERROR:InvalidInstanceID.NotFound", false, true, false},
		{"empty", `<Response><reservationSet/></Response>`, false, true, false},
		{"wrong instance", instance("i-other", "running"), false, false, true},
		{"expired", "ERROR:ExpiredToken", false, false, true},
		{"transient", "ERROR:InternalError", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &spotFixtureExecutor{responses: map[string]string{"describe-instances": tc.reply}}
			running, terminated, err := CheckEc2StandbyRunning(t.Context(), fixture.cloud(t), &id)
			if running != tc.running || terminated != tc.terminated || (err != nil) != tc.wantErr {
				t.Fatalf("running %v terminated %v error %v", running, terminated, err)
			}
			if tc.name == "expired" {
				if _, ok := IsEc2AuthError(err); !ok {
					t.Fatal("lost auth error", err)
				}
			}
		})
	}
}
