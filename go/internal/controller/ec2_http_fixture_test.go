package controller

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

type ec2FixtureTransport func(*http.Request) (*http.Response, error)

func (f ec2FixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func ec2FixtureCloud(t *testing.T, executor core.CommandExecutor, transport ec2FixtureTransport) *Ec2Cloud {
	t.Helper()
	c := NewEc2Cloud(nil, nil, executor)
	c.loadConfig = func(_ context.Context, _ *string, region string) (aws.Config, error) {
		if region == "" {
			region = "us-east-1"
		}
		endpoint := "https://fixture.invalid"
		return aws.Config{Region: region, BaseEndpoint: &endpoint, Credentials: credentials.NewStaticCredentialsProvider("fixture", "secret", ""), HTTPClient: &http.Client{Transport: transport}}, nil
	}
	return c
}

func ec2FixtureResponse(r *http.Request, status int, body string) *http.Response {
	if status == 200 && r.Form.Get("Action") != "" {
		root := r.Form.Get("Action") + "Response"
		body = strings.Replace(body, "<Response>", "<"+root+">", 1)
		body = strings.Replace(body, "</Response>", "</"+root+">", 1)
		body = strings.Replace(body, "<Response/>", "<"+root+"/>", 1)
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func TestEc2InstancesFollowsPagination(t *testing.T) {
	calls := 0
	cloud := ec2FixtureCloud(t, nil, func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("Action") != "DescribeInstances" {
			t.Fatalf("action %q", r.Form.Get("Action"))
		}
		calls++
		switch calls {
		case 1:
			if r.Form.Get("NextToken") != "" {
				t.Fatal("first request has a token")
			}
			return ec2FixtureResponse(r, 200, `<Response><nextToken>second-page</nextToken><reservationSet><item><instancesSet><item><instanceId>i-first</instanceId></item></instancesSet></item></reservationSet></Response>`), nil
		case 2:
			if r.Form.Get("NextToken") != "second-page" {
				t.Fatalf("token %q", r.Form.Get("NextToken"))
			}
			return ec2FixtureResponse(r, 200, `<Response><reservationSet><item><instancesSet><item><instanceId>i-second</instanceId></item></instancesSet></item></reservationSet></Response>`), nil
		default:
			t.Fatalf("unexpected request %d", calls)
			return nil, nil
		}
	})
	instances, err := cloud.Instances()
	if err != nil || len(instances) != 2 || aws.ToString(instances[0].InstanceId) != "i-first" || aws.ToString(instances[1].InstanceId) != "i-second" || calls != 2 {
		t.Fatalf("instances %+v calls %d err %v", instances, calls, err)
	}
}

func TestEc2ConfigUsesOperationContext(t *testing.T) {
	cloud := NewEc2Cloud(nil, nil, nil)
	loads := 0
	cloud.loadConfig = func(ctx context.Context, _ *string, _ string) (aws.Config, error) {
		loads++
		if loads <= 2 && ctx.Err() == nil {
			t.Fatal("configuration loaded without caller cancellation")
		}
		return aws.Config{Region: "us-east-1"}, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cloud.withContext(ctx).Instances(); err != context.Canceled {
		t.Fatalf("list after cancellation: %v", err)
	}
	if _, err := cloud.Account(ctx); err != context.Canceled {
		t.Fatalf("account after cancellation: %v", err)
	}
	first, err := cloud.clients(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	second, err := cloud.withContext(t.Context()).clients(t.Context())
	if err != nil || first != second || loads != 3 {
		t.Fatalf("expected a shared successful initialization after two cancelled attempts, loads=%d err=%v", loads, err)
	}
}
