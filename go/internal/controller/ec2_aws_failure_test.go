package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func TestEc2InventoryMissingSets(t *testing.T) {
	for _, operation := range []struct {
		name, set, item string
		list            func(*Ec2Cloud) (int, error)
	}{
		{"instances", "reservationSet", "<instancesSet><item/></instancesSet>", func(c *Ec2Cloud) (int, error) { v, err := c.Instances(); return len(v), err }},
		{"spot requests", "spotInstanceRequestSet", "", func(c *Ec2Cloud) (int, error) {
			v, err := c.SpotRequests(&ec2.DescribeSpotInstanceRequestsInput{})
			return len(v), err
		}},
		{"security groups", "securityGroupInfo", "", func(c *Ec2Cloud) (int, error) {
			v, err := c.SecurityGroups(&ec2.DescribeSecurityGroupsInput{})
			return len(v), err
		}},
		{"move security groups", "securityGroupInfo", "", func(c *Ec2Cloud) (int, error) {
			clients, err := c.clients(c.ctx)
			if err != nil {
				return 0, err
			}
			a := AwsEc2Client{ctx: c.ctx, newClient: func(*string, *string) (ec2IngressAPI, error) { return clients.ec2, nil }}
			v, err := a.securityGroups("sg-1", nil, nil)
			return len(v), err
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			set := "<" + operation.set + "/>"
			item := "<" + operation.set + "><item>" + operation.item + "</item></" + operation.set + ">"
			for _, tc := range []struct {
				name      string
				bodies    []string
				wantCount int
				wantErr   bool
			}{
				{"empty body", []string{""}, 0, true},
				{"missing set", []string{"<Response/>"}, 0, true},
				{"empty set", []string{"<Response>" + set + "</Response>"}, 0, false},
				{"populated set", []string{"<Response>" + item + "</Response>"}, 1, false},
				{"missing later page", []string{"<Response><nextToken>next</nextToken>" + item + "</Response>", "<Response/>"}, 0, true},
				{"service error", []string{"ERROR"}, 0, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					calls := 0
					cloud := ec2FixtureCloud(t, nil, func(r *http.Request) (*http.Response, error) {
						if err := r.ParseForm(); err != nil {
							t.Fatal(err)
						}
						if calls >= len(tc.bodies) {
							t.Fatal("unexpected extra request")
						}
						if calls == 1 && r.Form.Get("NextToken") != "next" {
							t.Fatalf("missing page token: %v", r.Form)
						}
						body := tc.bodies[calls]
						calls++
						if body == "ERROR" {
							return ec2FixtureResponse(r, 403, `<Response><Errors><Error><Code>AccessDenied</Code><Message>denied</Message></Error></Errors></Response>`), nil
						}
						return ec2FixtureResponse(r, 200, body), nil
					})
					count, err := operation.list(cloud)
					if (err != nil) != tc.wantErr || count != tc.wantCount || calls != len(tc.bodies) {
						t.Fatalf("count=%d err=%v calls=%d", count, err, calls)
					}
					if tc.name == "service error" && !Ec2AwsErrorCode(err, "AccessDenied") {
						t.Fatalf("lost service error: %v", err)
					}
				})
			}
		})
	}
}

func TestEc2InventoryMissingNestedInstances(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantErr    bool
	}{
		{"missing", `<Response><reservationSet><item/></reservationSet></Response>`, true},
		{"empty", `<Response><reservationSet><item><instancesSet/></item></reservationSet></Response>`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := ec2FixtureCloud(t, nil, func(r *http.Request) (*http.Response, error) {
				if err := r.ParseForm(); err != nil {
					t.Fatal(err)
				}
				return ec2FixtureResponse(r, 200, tc.body), nil
			})
			instances, err := cloud.Instances()
			if (err != nil) != tc.wantErr || len(instances) != 0 {
				t.Fatalf("instances=%v err=%v", instances, err)
			}
		})
	}
}

func serviceFailure(service, operation, code string) error {
	return &smithy.OperationError{ServiceID: service, OperationName: operation, Err: &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}},
		Err:      &smithy.GenericAPIError{Code: code, Message: "denied"},
	}}}
}

func TestEc2MutationRefusalRequiresDirectServiceError(t *testing.T) {
	nested := func(operation, code string) error {
		return fmt.Errorf("caller: %w", &smithy.OperationError{ServiceID: ec2.ServiceID, OperationName: operation, Err: fmt.Errorf("credentials: %w", serviceFailure(sts.ServiceID, "AssumeRole", code))})
	}
	for _, tc := range []struct {
		name                      string
		err                       error
		launch, allocate, refusal bool
	}{
		{"real launch denial", fmt.Errorf("wrapped: %w", serviceFailure(ec2.ServiceID, "RunInstances", "AccessDenied")), true, false, false},
		{"real launch capacity", serviceFailure(ec2.ServiceID, "RunInstances", "InsufficientInstanceCapacity"), false, false, true},
		{"real allocation denial", serviceFailure(ec2.ServiceID, "AllocateAddress", "AccessDenied"), false, true, false},
		{"STS denial during launch", nested("RunInstances", "AccessDenied"), false, false, false},
		{"STS capacity during launch", nested("RunInstances", "InsufficientInstanceCapacity"), false, false, false},
		{"STS denial during allocation", nested("AllocateAddress", "AccessDenied"), false, false, false},
		{"other service", serviceFailure(sts.ServiceID, "RunInstances", "AccessDenied"), false, false, false},
		{"bare API error", &smithy.GenericAPIError{Code: "AccessDenied"}, false, false, false},
		{"transport", errors.New("lost acknowledgement"), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, refusal := Ec2RefusalOf(tc.err, true)
			if got := Ec2DefinitiveLaunchRejection(tc.err); got != tc.launch {
				t.Errorf("launch rejection = %v", got)
			}
			if got := ec2DefinitiveAddressAllocationRejection(tc.err); got != tc.allocate {
				t.Errorf("allocation rejection = %v", got)
			}
			if refusal != tc.refusal {
				t.Errorf("placement refusal = %v", refusal)
			}
		})
	}
}

func TestAwsFailureSeparatesIAMAndEC2FromCredentialProviders(t *testing.T) {
	for _, tc := range []struct{ service, operation, code string }{
		{iam.ServiceID, "GetRole", "NoSuchEntity"},
		{iam.ServiceID, "CreateRole", "EntityAlreadyExists"},
		{iam.ServiceID, "AddRoleToInstanceProfile", "LimitExceeded"},
		{ec2.ServiceID, "AuthorizeSecurityGroupIngress", "InvalidPermission.Duplicate"},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			actual := serviceFailure(tc.service, tc.operation, tc.code)
			if !awsOperationCode(actual, tc.service, tc.operation, tc.code) {
				t.Fatal("real service response not classified")
			}
			nested := &smithy.OperationError{ServiceID: tc.service, OperationName: tc.operation, Err: fmt.Errorf("credentials: %w", serviceFailure(sts.ServiceID, "AssumeRole", tc.code))}
			if awsOperationCode(nested, tc.service, tc.operation, tc.code) {
				t.Fatal("nested credential provider response classified as service response")
			}
			if tc.service == ec2.ServiceID && Ec2AwsErrorCode(nested, tc.code) {
				t.Fatal("nested error classified as EC2 error")
			}
		})
	}
	nested := &smithy.OperationError{ServiceID: iam.ServiceID, OperationName: "GetRole", Err: serviceFailure(sts.ServiceID, "AssumeRole", "AccessDenied")}
	_, failure := awsServiceFailure(nested, iam.ServiceID)
	if awsPermissionDenied(failure) {
		t.Fatal("credential denial classified as IAM setup denial")
	}
}

func TestEc2LaunchDoesNotRetryWithoutProfileOnCredentialFailure(t *testing.T) {
	calls := 0
	cloud := NewEc2Cloud(nil, nil, nil)
	cloud.loadConfig = func(_ context.Context, _ *string, _ string) (aws.Config, error) {
		return aws.Config{Region: "us-east-1", Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			calls++
			return aws.Credentials{}, serviceFailure(sts.ServiceID, "AssumeRole", "AccessDenied")
		}), HTTPClient: &http.Client{Transport: ec2FixtureTransport(func(*http.Request) (*http.Response, error) { t.Fatal("request reached EC2"); return nil, nil })}}, nil
	}
	profile := "cache-profile"
	_, _, err := ec2LaunchInstance(t.Context(), cloud, &ec2.RunInstancesInput{MinCount: aws.Int32(1), MaxCount: aws.Int32(1)}, &profile, nil)
	if err == nil || calls != 1 {
		t.Fatalf("error=%v credential calls=%d, want one attempt", err, calls)
	}
	if Ec2DefinitiveLaunchRejection(err) {
		t.Fatalf("credential failure settled launch uncertainty: %v", err)
	}
}

func TestEc2AllocationKeepsPendingAfterCredentialFailure(t *testing.T) {
	root := t.TempDir()
	record := Ec2Record{Operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Target: "box", Region: "us-east-1", State: Ec2RecordStateActive}
	if err := Ec2SaveAttempt(&record, root); err != nil {
		t.Fatal(err)
	}
	calls := 0
	provider := endpointcreds.New("http://credentials.invalid", func(o *endpointcreds.Options) {
		o.Retryer = aws.NopRetryer{}
		o.HTTPClient = &http.Client{Transport: ec2FixtureTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 403, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"code":"AccessDenied","message":"denied"}`)), Request: r}, nil
		})}
	})
	credentialCalls := 0
	source := aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		credentialCalls++
		if credentialCalls == 1 {
			return aws.Credentials{AccessKeyID: "key", SecretAccessKey: "secret"}, nil
		}
		return provider.Retrieve(ctx)
	})
	cloud := NewEc2Cloud(nil, nil, nil)
	cloud.loadConfig = func(context.Context, *string, string) (aws.Config, error) {
		return aws.Config{Region: "us-east-1", Credentials: source, Retryer: func() aws.Retryer { return aws.NopRetryer{} }, HTTPClient: &http.Client{Transport: ec2FixtureTransport(func(r *http.Request) (*http.Response, error) {
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("Action") != "DescribeAddresses" {
				t.Fatalf("unexpected AWS request %s", r.Form.Get("Action"))
			}
			return ec2FixtureResponse(r, 200, `<DescribeAddressesResponse><addressesSet/></DescribeAddressesResponse>`), nil
		})}}, nil
	}
	_, _, err := Ec2AllocateAddressLocked(cloud, &record, root)
	saved, found, loadErr := LoadEc2Record(root, record.Operation)
	if err == nil || loadErr != nil || !found || !saved.EipAllocationPending || calls != 1 || credentialCalls != 2 {
		t.Fatalf("err=%v load=%v record=%+v credential requests=%d", err, loadErr, saved, calls)
	}
}

// An endpoint credential failure has an API code but no nested SDK operation.
func TestEndpointCredentialsErrorsAreNotEC2OrIAMResponses(t *testing.T) {
	for _, code := range []string{"AccessDenied", "NoSuchEntity"} {
		t.Run(code, func(t *testing.T) {
			endpointCalls := 0
			provider := endpointcreds.New("http://credentials.invalid", func(o *endpointcreds.Options) {
				o.Retryer = aws.NopRetryer{}
				o.HTTPClient = &http.Client{Transport: ec2FixtureTransport(func(r *http.Request) (*http.Response, error) {
					endpointCalls++
					return &http.Response{StatusCode: 403, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"code":"` + code + `","message":"denied"}`)), Request: r}, nil
				})}
			})
			cloud := NewEc2Cloud(nil, nil, nil)
			cloud.loadConfig = func(context.Context, *string, string) (aws.Config, error) {
				return aws.Config{Region: "us-east-1", Credentials: provider, Retryer: func() aws.Retryer { return aws.NopRetryer{} }, HTTPClient: &http.Client{Transport: ec2FixtureTransport(func(*http.Request) (*http.Response, error) { t.Fatal("service request reached AWS"); return nil, nil })}}, nil
			}
			profile := "cache-role"
			_, _, launchErr := ec2LaunchInstance(t.Context(), cloud, &ec2.RunInstancesInput{MinCount: aws.Int32(1), MaxCount: aws.Int32(1)}, &profile, nil)
			if launchErr == nil || Ec2DefinitiveLaunchRejection(launchErr) || endpointCalls != 1 {
				t.Fatalf("launch err=%v credential requests=%d", launchErr, endpointCalls)
			}
			if operation, response := awsServiceResponse(launchErr, ec2.ServiceID); operation != "" || response != nil {
				t.Fatalf("credential error classified as EC2 response: %s %+v", operation, response)
			}
			identity := &sts.GetCallerIdentityOutput{Arn: aws.String("arn:aws:iam::123456789012:user/example")}
			_, iamErr := ec2PrepareMbxInstanceProfile(cloud, identity, "s3://test-bucket/cache")
			if iamErr == nil || endpointCalls != 2 {
				t.Fatalf("IAM err=%v credential requests=%d", iamErr, endpointCalls)
			}
			if operation, failure := awsServiceFailure(iamErr, iam.ServiceID); operation != "" || failure != nil {
				t.Fatalf("credential error classified as IAM response: %s %v", operation, failure)
			}
		})
	}
}
