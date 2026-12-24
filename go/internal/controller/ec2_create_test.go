package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/aws/aws-sdk-go-v2/aws"
)

func ec2PlacementCloud(t *testing.T) *Ec2Cloud {
	return ec2FixtureCloud(t, nil, func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("Action") != "DescribeSubnets" {
			t.Fatalf("unexpected action %s", r.Form.Get("Action"))
		}
		return ec2FixtureResponse(r, 200, `<Response><subnetSet><item><availabilityZone>z3</availabilityZone></item></subnetSet></Response>`), nil
	})
}

func TestEc2ReplacementPlacements(t *testing.T) {
	spec := &Ec2LaunchSpec{InstanceTypes: []string{"a", "b"}, Zones: []string{"z1", "z2"}, CreatedZone: "z1"}
	got, err := Ec2BuildReplacementPlacements(context.Background(), ec2PlacementCloud(t), spec)
	want := []core.Ec2PlacementAttempt{{Zone: "z2", InstanceType: "a"}, {Zone: "z1", InstanceType: "a"}, {Zone: "z2", InstanceType: "b"}, {Zone: "z1", InstanceType: "b"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v", got, err)
	}
	subnet := "subnet-1"
	spec.Subnet = &subnet
	got, err = Ec2BuildReplacementPlacements(context.Background(), ec2PlacementCloud(t), spec)
	want = []core.Ec2PlacementAttempt{{Zone: "z3", InstanceType: "a"}, {Zone: "z3", InstanceType: "b"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestEc2SweepInertAttempts(t *testing.T) {
	root := t.TempDir()
	job := "job:0"
	spec := &Ec2LaunchSpec{InstanceTypes: []string{"a"}}
	ops := []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccc", "dddddddddddddddddddddddddddddddd"}
	for _, op := range ops {
		if _, err := Ec2PrepareInertAttemptLocked(root, op, "box", "region", "account", nil, job, spec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Ec2PrepareInertAttemptLocked(root, ops[0], "box", "region", "account", nil, job, spec); err == nil {
		t.Fatal("overwrote attempt")
	}
	record, _, err := LoadEc2Record(root, ops[2])
	if err != nil {
		t.Fatal(err)
	}
	record.LaunchUncertain = true
	if err = record.Save(root); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, ops[3], "id_ed25519"), []byte("key"), 0600); err != nil {
		t.Fatal(err)
	}
	corrupt := filepath.Join(root, strings.Repeat("f", 32))
	if err := os.MkdirAll(corrupt, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corrupt, "resources.json"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = Ec2SweepUnlinkedInertAttemptsLocked(root, "box", job, &ops[1]); err != nil {
		t.Fatal(err)
	}
	for i, op := range ops {
		_, found, err := LoadEc2Record(root, op)
		if err != nil || found != (i != 0) {
			t.Fatalf("%s found=%v err=%v", op, found, err)
		}
	}
}

func ec2ProvisionTestRecord(t *testing.T) (string, Ec2Record, Ec2ProvisionPlacementOptions) {
	t.Helper()
	root := t.TempDir()
	spec := &Ec2LaunchSpec{InstanceTypes: []string{"c7i.large"}, Runtime: "podman", CPUs: 2, MemoryGiB: 4, DiskGiB: 200}
	record := Ec2Record{Operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Target: "box", Region: "us-east-1", Account: "123", State: Ec2RecordStatePreparing, LaunchSpec: spec, Spot: true, AutoReplace: true, Attempts: []Ec2Attempt{}}
	if err := Ec2SaveAttempt(&record, root); err != nil {
		t.Fatal(err)
	}
	return root, record, Ec2ProvisionPlacementOptions{OperationID: record.Operation, TargetName: record.Target, Region: record.Region, ExpectedAccount: record.Account, Zone: "us-east-1b", InstanceType: "c7i.large", LaunchSpec: spec, Spot: true, AutoReplace: true}
}

func TestEc2ProvisionRecoveryGuards(t *testing.T) {
	t.Run("account mismatch", func(t *testing.T) {
		root, _, opts := ec2ProvisionTestRecord(t)
		e := &spotFixtureExecutor{responses: map[string]string{"get-caller-identity": `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>456</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`}}
		_, err := Ec2ProvisionPlacementLocked(context.Background(), root, e.cloud(t), e, opts)
		if err == nil || len(e.calls) != 1 {
			t.Fatalf("error %v calls %v", err, e.calls)
		}
	})
	t.Run("uncertain launch", func(t *testing.T) {
		root, r, opts := ec2ProvisionTestRecord(t)
		r.LaunchUncertain = true
		if err := r.Save(root); err != nil {
			t.Fatal(err)
		}
		e := &spotFixtureExecutor{responses: map[string]string{"get-caller-identity": `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, "describe-instances": `<Response><reservationSet></reservationSet></Response>`, "describe-spot-instance-requests": `<Response><spotInstanceRequestSet></spotInstanceRequestSet></Response>`}}
		_, err := Ec2ProvisionPlacementLocked(context.Background(), root, e.cloud(t), e, opts)
		if !errors.Is(err, ErrEc2ProvisionUncertainEmpty) || slices.Contains(e.calls, "run-instances") {
			t.Fatalf("error %v calls %v", err, e.calls)
		}
	})
	t.Run("pending address", func(t *testing.T) {
		root, r, opts := ec2ProvisionTestRecord(t)
		id := "i-1"
		r.InstanceID = &id
		r.EipAllocationPending = true
		r.HostReady = true
		if err := r.Save(root); err != nil {
			t.Fatal(err)
		}
		e := &spotFixtureExecutor{responses: map[string]string{"get-caller-identity": `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, "describe-instances": `<Response><reservationSet></reservationSet></Response>`, "describe-addresses": `<Response><addressesSet></addressesSet></Response>`}}
		_, err := Ec2ProvisionPlacementLocked(context.Background(), root, e.cloud(t), e, opts)
		if !errors.Is(err, ErrEc2ProvisionUncertainEmpty) || slices.Contains(e.calls, "allocate-address") {
			t.Fatalf("error %v calls %v", err, e.calls)
		}
		e.responses["describe-addresses"] = `<Response><addressesSet><item><allocationId>eipalloc-1</allocationId><publicIp>192.0.2.1</publicIp></item></addressesSet></Response>`
		got, err := Ec2ProvisionPlacementLocked(context.Background(), root, e.cloud(t), e, opts)
		if err != nil || got.EipAllocationPending || got.EipAllocationID == nil || *got.EipAllocationID != "eipalloc-1" || slices.Contains(e.calls, "allocate-address") {
			t.Fatalf("record %+v error %v calls %v", got, err, e.calls)
		}
	})
	t.Run("persisted IDs and excluded operations", func(t *testing.T) {
		root, r, opts := ec2ProvisionTestRecord(t)
		id, alloc, ip := "i-1", "eipalloc-1", "192.0.2.1"
		r.InstanceID = &id
		r.EipAllocationID = &alloc
		r.EipAllocationPending = true
		r.PublicIP = &ip
		r.LaunchUncertain = true
		r.HostReady = true
		if err := r.Save(root); err != nil {
			t.Fatal(err)
		}
		key := filepath.Join(root, r.Operation, "id_ed25519")
		if err := os.WriteFile(key, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		opts.ExcludeOperations = []string{"old"}
		e := &spotFixtureExecutor{responses: map[string]string{"get-caller-identity": `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, "describe-addresses": `<Response><addressesSet></addressesSet></Response>`, "describe-instances": `<Response><reservationSet><item><instancesSet><item><instanceId>i-old</instanceId><instanceState><name>running</name></instanceState><tagSet><item><key>mj:target</key><value>box</value></item><item><key>mj:operation</key><value>old</value></item></tagSet></item></instancesSet></item></reservationSet></Response>`}}
		got, err := Ec2ProvisionPlacementLocked(context.Background(), root, e.cloud(t), e, opts)
		contents, readErr := os.ReadFile(key)
		if err != nil || readErr != nil || string(contents) != "keep" || *got.InstanceID != id || *got.EipAllocationID != alloc || slices.Contains(e.calls, "run-instances") || slices.Contains(e.calls, "allocate-address") {
			t.Fatalf("record %+v error %v key %q calls %v", got, err, contents, e.calls)
		}
	})
	t.Run("tagged current operation", func(t *testing.T) {
		root, r, opts := ec2ProvisionTestRecord(t)
		r.LaunchUncertain = true
		r.HostReady = true
		if err := r.Save(root); err != nil {
			t.Fatal(err)
		}
		e := &spotFixtureExecutor{responses: map[string]string{
			"get-caller-identity":             `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`,
			"describe-instances":              `<Response><reservationSet><item><instancesSet><item><instanceId>i-recovered</instanceId><instanceState><name>running</name></instanceState><spotInstanceRequestId>sir-1</spotInstanceRequestId><tagSet><item><key>mj:target</key><value>box</value></item><item><key>mj:operation</key><value>aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa</value></item></tagSet></item></instancesSet></item></reservationSet></Response>`,
			"describe-spot-instance-requests": `<Response><spotInstanceRequestSet></spotInstanceRequestSet></Response>`,
			"describe-addresses":              `<Response><addressesSet></addressesSet></Response>`,
		}}
		got, err := Ec2ProvisionPlacementLocked(context.Background(), root, e.cloud(t), e, opts)
		if err != nil || got.InstanceID == nil || *got.InstanceID != "i-recovered" || got.LaunchUncertain || slices.Contains(e.calls, "run-instances") {
			t.Fatalf("record %+v error %v calls %v", got, err, e.calls)
		}
	})
	t.Run("supervisor cancellation", func(t *testing.T) {
		root, _, opts := ec2ProvisionTestRecord(t)
		flag := &atomic.Bool{}
		flag.Store(true)
		executor := core.NewCancellableProcessExecutor(flag)
		_, err := Ec2ProvisionPlacementLocked(context.Background(), root, NewEc2Cloud(nil, nil, executor), executor, opts)
		if !errors.Is(err, core.ErrOperationCancelled) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		root, _, opts := ec2ProvisionTestRecord(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		e := &spotFixtureExecutor{}
		_, err := Ec2ProvisionPlacementLocked(ctx, root, e.cloud(t), e, opts)
		if !errors.Is(err, context.Canceled) || len(e.calls) != 0 {
			t.Fatalf("error %v calls %v", err, e.calls)
		}
	})
}

func TestEc2ProvisionPlacementRefusal(t *testing.T) {
	root, r, opts := ec2ProvisionTestRecord(t)
	cidr := "192.0.2.1/32"
	opts.LaunchSpec.SSHCIDR = &cidr
	for _, name := range []string{"id_ed25519", "id_ed25519.pub"} {
		if err := os.WriteFile(filepath.Join(root, r.Operation, name), []byte("key"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	e := &spotFixtureExecutor{responses: map[string]string{
		"get-caller-identity": `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, "describe-instances": `<Response><reservationSet></reservationSet></Response>`, "describe-spot-instance-requests": `<Response><spotInstanceRequestSet></spotInstanceRequestSet></Response>`, "describe-addresses": `<Response><addressesSet></addressesSet></Response>`,
		"describe-instance-type-offerings": `<Response><instanceTypeOfferingSet><item></item></instanceTypeOfferingSet></Response>`, "describe-instance-types": `<Response><instanceTypeSet><item><processorInfo><supportedArchitectures><item>x86_64</item></supportedArchitectures></processorInfo></item></instanceTypeSet></Response>`,
		"describe-subnets": `<Response><subnetSet><item><availabilityZone>us-east-1b</availabilityZone><subnetId>subnet-1</subnetId><vpcId>vpc-1</vpcId></item></subnetSet></Response>`,
		"get-parameter":    `{"Parameter":{"Value":"ami-1"}}`, "describe-images": `<Response><imagesSet><item><rootDeviceName>/dev/sda1</rootDeviceName></item></imagesSet></Response>`,
		"describe-key-pairs": `<Response><keySet><item></item></keySet></Response>`, "describe-security-groups": `<Response><securityGroupInfo><item><groupId>sg-1</groupId></item></securityGroupInfo></Response>`, "authorize-security-group-ingress": `<Response></Response>`, "run-instances": "ERROR:InsufficientInstanceCapacity",
	}}
	got, err := Ec2ProvisionPlacementLocked(context.Background(), root, e.cloud(t), e, opts)
	if !IsEc2PlacementRefusal(err) || got.InstanceID != nil {
		t.Fatalf("record %+v error %v calls %v", got, err, e.calls)
	}
	key, err := os.ReadFile(filepath.Join(root, r.Operation, "id_ed25519"))
	if err != nil || string(key) != "key" {
		t.Fatalf("key %q error %v", key, err)
	}
}

type ec2HappyExecutor struct {
	quota bool
	core.ProcessExecutor
	calls       []string
	failPurpose string
}

func ec2TestFrame(name, value string, status int) string {
	return fmt.Sprintf("__mj_probe_begin__ %s.stderr\n\n__mj_probe_end__\n__mj_probe_begin__ %s.stdout\n%s\n__mj_probe_end__\n__mj_probe_status__ %s %d\n", name, name, value, name, status)
}
func (e *ec2HappyExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if cmd.Purpose != "" && cmd.Purpose == e.failPurpose {
		return core.CommandOutput{}, errors.New("fixture failure")
	}
	switch cmd.Purpose {
	case "wait for EC2 SSH availability":
		return core.CommandOutput{}, nil
	case "run EC2 host bootstrap command":
		return core.CommandOutput{Stdout: []byte("true:overlay\n")}, nil
	case "discover the mbx installation host":
		return core.CommandOutput{Stdout: []byte(ec2TestFrame("platform", "Linux x86_64", 0) + ec2TestFrame("arch", "x86_64", 0) + ec2TestFrame("home", "/home/ubuntu\n/home/ubuntu/.local/share/mbx/bin", 0) + ec2TestFrame("native", "", 1))}, nil
	case "publish and configure the pinned mbx binary":
		return core.CommandOutput{Stdout: []byte(ec2TestFrame("publish", "", 0) + ec2TestFrame("setup", "", 0) + ec2TestFrame("profile", "unchanged\n/home/ubuntu/.profile\nposix\n/home/ubuntu/.local/share/mbx/bin", 0) + ec2TestFrame("native", "/home/ubuntu/.local/bin/mbx\nmbx "+core.MbxVersion, 0))}, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected command %s %s", cmd.Program, cmd.Purpose)
}
func (e *ec2HappyExecutor) cloud(t *testing.T) *Ec2Cloud {
	return ec2FixtureCloud(t, e, func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		op := r.Form.Get("Action")
		if r.Header.Get("X-Amz-Target") == "AmazonSSM.GetParameter" {
			op = "GetParameter"
		}
		e.calls = append(e.calls, op)
		if op == "AllocateAddress" && e.quota {
			return ec2FixtureResponse(r, 400, `<Response><Errors><Error><Code>AddressLimitExceeded</Code><Message>quota</Message></Error></Errors></Response>`), nil
		}
		replies := map[string]string{
			"GetCallerIdentity": `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`,
			"DescribeInstances": `<Response><reservationSet/></Response>`, "DescribeSpotInstanceRequests": `<Response><spotInstanceRequestSet/></Response>`, "DescribeAddresses": `<Response><addressesSet/></Response>`,
			"DescribeInstanceTypeOfferings": `<Response><instanceTypeOfferingSet><item/></instanceTypeOfferingSet></Response>`,
			"DescribeInstanceTypes":         `<Response><instanceTypeSet><item><processorInfo><supportedArchitectures><item>x86_64</item></supportedArchitectures></processorInfo><instanceStorageInfo><totalSizeInGB>100</totalSizeInGB><nvmeSupport>required</nvmeSupport></instanceStorageInfo></item></instanceTypeSet></Response>`,
			"DescribeSubnets":               `<Response><subnetSet><item><availabilityZone>us-east-1b</availabilityZone><subnetId>subnet-1</subnetId><vpcId>vpc-1</vpcId></item></subnetSet></Response>`,
			"GetParameter":                  `{"Parameter":{"Value":"ami-1"}}`, "DescribeImages": `<Response><imagesSet><item><rootDeviceName>/dev/sda1</rootDeviceName></item></imagesSet></Response>`,
			"DescribeKeyPairs": `<Response><keySet><item/></keySet></Response>`, "DescribeSecurityGroups": `<Response><securityGroupInfo><item><groupId>sg-1</groupId></item></securityGroupInfo></Response>`,
			"AuthorizeSecurityGroupIngress": `<Response/>`, "RunInstances": `<Response><instancesSet><item><instanceId>i-1</instanceId><spotInstanceRequestId>sir-1</spotInstanceRequestId></item></instancesSet></Response>`,
			"AllocateAddress": `<Response><allocationId>eipalloc-1</allocationId><publicIp>192.0.2.7</publicIp></Response>`, "AssociateAddress": `<Response/>`,
		}
		if op == "DescribeInstances" && r.Form.Get("InstanceId.1") != "" {
			return ec2FixtureResponse(r, 200, `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>running</name></instanceState><ipAddress>192.0.2.2</ipAddress></item></instancesSet></item></reservationSet></Response>`), nil
		}
		response, ok := replies[op]
		if !ok {
			t.Fatalf("unexpected AWS action %s", op)
		}
		return ec2FixtureResponse(r, 200, response), nil
	})

}
func (e *ec2HappyExecutor) ExecuteWithStdin(cmd *core.CommandSpec, _ io.Reader) (core.CommandOutput, error) {
	if cmd.Purpose == "upload the pinned mbx binary to the SSH host" {
		return core.CommandOutput{}, nil
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected stdin command %s", cmd.Purpose)
}

func TestEc2ProvisionHappyPathPersistsReadyHost(t *testing.T) {
	testEc2ProvisionReady(t, false)
}
func TestEc2ProvisionDeferredEIP(t *testing.T) {
	testEc2ProvisionReady(t, true)
}
func testEc2ProvisionReady(t *testing.T, quota bool) {
	data := t.TempDir()
	t.Setenv("MJ_DATA_DIR", data)
	mbx := filepath.Join(core.CurrentDataLayout().MbxDir(), core.MbxVersion, "x86_64", "mbx")
	if err := os.MkdirAll(filepath.Dir(mbx), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mbx, []byte("binary"), 0700); err != nil {
		t.Fatal(err)
	}
	root, r, opts := ec2ProvisionTestRecord(t)
	cidr := "192.0.2.1/32"
	opts.LaunchSpec.SSHCIDR = &cidr
	for _, name := range []string{"id_ed25519", "id_ed25519.pub"} {
		if err := os.WriteFile(filepath.Join(root, r.Operation, name), []byte("key"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	executor := &ec2HappyExecutor{quota: quota}
	if quota {
		opts.DeferEipOnLimit = true
		_, err := Ec2ProvisionPlacementLocked(t.Context(), root, executor.cloud(t), executor, opts)
		if !errors.Is(err, ErrEc2ProvisionEipDeferred) {
			t.Fatal(err)
		}
		saved, found, err := LoadEc2Record(root, r.Operation)
		if err != nil || !found || saved.EipAllocationPending || saved.EipAllocationID != nil || saved.HostReady || aws.ToString(saved.InstanceID) != "i-1" || !saved.LaunchAcknowledged {
			t.Fatalf("deferred: %+v %v", saved, err)
		}
		opts.DeferEipOnLimit = false
		executor.quota = false
	}
	got, err := Ec2ProvisionPlacementLocked(context.Background(), root, executor.cloud(t), executor, opts)
	if err != nil {
		t.Fatalf("%v; calls %v", err, executor.calls)
	}
	counts := map[string]int{}
	for _, call := range executor.calls {
		counts[call]++
	}
	if counts["RunInstances"] != 1 || counts["AssociateAddress"] != 1 || quota && counts["AllocateAddress"] != 2 {
		t.Fatal(executor.calls)
	}
	saved, found, err := LoadEc2Record(root, r.Operation)
	if err != nil || !found || !saved.HostReady || !saved.AutoReplace || !saved.LocalNVMe || saved.Platform == nil || *saved.Platform != "linux/amd64" || saved.PublicIP == nil || *saved.PublicIP != "192.0.2.7" || saved.EipAllocationID == nil || *saved.EipAllocationID != "eipalloc-1" || saved.LaunchSpec.CreatedZone != "us-east-1b" || !got.HostReady {
		t.Fatalf("got %+v saved %+v error %v", got, saved, err)
	}
}

func TestEc2ProvisionPostLaunchFailure(t *testing.T) {
	root, r, opts := ec2ProvisionTestRecord(t)
	cidr := "192.0.2.1/32"
	opts.LaunchSpec.SSHCIDR = &cidr
	for _, name := range []string{"id_ed25519", "id_ed25519.pub"} {
		if err := os.WriteFile(filepath.Join(root, r.Operation, name), []byte("key"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	executor := &ec2HappyExecutor{failPurpose: "run EC2 host bootstrap command"}
	got, err := Ec2ProvisionPlacementLocked(context.Background(), root, executor.cloud(t), executor, opts)
	if !errors.Is(err, ErrEc2ProvisionPostLaunch) || got.InstanceID == nil || *got.InstanceID != "i-1" || got.EipAllocationPending {
		t.Fatalf("record %+v error %v", got, err)
	}
}

func TestEc2ProvisionWaitFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name, wait, probe string
		post, auth        bool
	}{
		{"terminated", "ERROR:WaiterFailure", `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>terminated</name></instanceState></item></instancesSet></item></reservationSet></Response>`, true, false},
		{"shutting-down", "ERROR:WaiterFailure", `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>shutting-down</name></instanceState></item></instancesSet></item></reservationSet></Response>`, true, false},
		{"running", "ERROR:WaiterFailure", `<Response><reservationSet><item><instancesSet><item><instanceId>i-1</instanceId><instanceState><name>running</name></instanceState></item></instancesSet></item></reservationSet></Response>`, false, false},
		{"probe error", "ERROR:WaiterFailure", "ERROR:InternalError", false, false},
		{"auth", "ERROR:ExpiredToken", "ERROR:InternalError", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			id := "i-1"
			rec := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", InstanceID: &id, State: Ec2RecordStateActive}
			calls := 0
			cloud := ec2FixtureCloud(t, nil, func(r *http.Request) (*http.Response, error) {
				if err := r.ParseForm(); err != nil {
					t.Fatal(err)
				}
				switch r.Form.Get("Action") {
				case "DescribeInstanceTypes":
					return ec2FixtureResponse(r, 200, `<Response><instanceTypeSet><item><processorInfo><supportedArchitectures><item>x86_64</item></supportedArchitectures></processorInfo></item></instanceTypeSet></Response>`), nil
				case "DescribeInstances":
					calls++
					response := tc.probe
					if calls == 1 {
						response = tc.wait
					}
					if strings.HasPrefix(response, "ERROR:") {
						return ec2FixtureResponse(r, 400, `<Response><Errors><Error><Code>`+strings.TrimPrefix(response, "ERROR:")+`</Code><Message>failure</Message></Error></Errors></Response>`), nil
					}
					return ec2FixtureResponse(r, 200, response), nil
				default:
					t.Fatalf("unexpected action %s", r.Form.Get("Action"))
					return nil, nil
				}
			})
			originalLoad := cloud.loadConfig
			cloud.loadConfig = func(ctx context.Context, profile *string, region string) (aws.Config, error) {
				cfg, err := originalLoad(ctx, profile, region)
				cfg.RetryMaxAttempts = 1
				return cfg, err
			}
			_, err := ec2ProvisionBody(t.Context(), &ec2ProvisionArgs{runtime: Ec2Runtime("podman")}, ec2ProvisionPlacement{instanceType: "m5", zone: "z"}, cloud, core.ProcessExecutor{}, rec, root, nil, nil)
			_, auth := IsEc2AuthError(err)
			if err == nil || errors.Is(err, ErrEc2ProvisionPostLaunch) != tc.post || auth != tc.auth {
				t.Fatalf("err %v calls %d", err, calls)
			}
			if tc.auth && calls != 1 {
				t.Fatalf("auth probed: %d", calls)
			}
		})
	}
}
