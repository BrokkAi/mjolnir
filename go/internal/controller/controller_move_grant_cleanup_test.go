package controller

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

type cleanupGrantCall struct {
	name              string
	started, deadline time.Time
	hasDeadline       bool
	contextErr        error
	previousErr       error
	value             any
}

type cleanupGrantSDK struct {
	ingressSDKFixture
	previous    context.Context
	mu          sync.Mutex
	calls       []cleanupGrantCall
	authorize   func(context.Context) error
	onCall      func(context.Context, string) error
	description string
}

func (f *cleanupGrantSDK) record(ctx context.Context, name string) error {
	deadline, ok := ctx.Deadline()
	call := cleanupGrantCall{name: name, started: time.Now(), deadline: deadline, hasDeadline: ok, contextErr: ctx.Err(), value: ctx.Value(cleanupContextKey{})}
	f.mu.Lock()
	if f.previous != nil {
		call.previousErr = f.previous.Err()
	}
	f.previous = ctx
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	if f.onCall != nil {
		return f.onCall(ctx, name)
	}
	return nil
}
func (f *cleanupGrantSDK) snapshot() []cleanupGrantCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cleanupGrantCall(nil), f.calls...)
}
func (f *cleanupGrantSDK) AuthorizeSecurityGroupIngress(ctx context.Context, _ *ec2.AuthorizeSecurityGroupIngressInput, _ ...func(*ec2.Options)) (*ec2.AuthorizeSecurityGroupIngressOutput, error) {
	if f.authorize != nil {
		return nil, f.authorize(ctx)
	}
	return &ec2.AuthorizeSecurityGroupIngressOutput{}, nil
}
func (f *cleanupGrantSDK) DescribeSecurityGroups(ctx context.Context, _ *ec2.DescribeSecurityGroupsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	if err := f.record(ctx, "describe"); err != nil {
		return nil, err
	}
	return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []types.SecurityGroup{{IpPermissions: []types.IpPermission{{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(22), ToPort: aws.Int32(22), IpRanges: []types.IpRange{{CidrIp: aws.String("192.0.2.1/32"), Description: aws.String(f.description)}}}}}}}, nil
}
func (f *cleanupGrantSDK) RevokeSecurityGroupIngress(ctx context.Context, _ *ec2.RevokeSecurityGroupIngressInput, _ ...func(*ec2.Options)) (*ec2.RevokeSecurityGroupIngressOutput, error) {
	if err := f.record(ctx, "revoke"); err != nil {
		return nil, err
	}
	return &ec2.RevokeSecurityGroupIngressOutput{}, nil
}

type cleanupContextKey struct{}

func cleanupGrantManager(ctx context.Context, shutdown context.Context, fixture *cleanupGrantSDK) (*Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient], *InMemoryGrantStore) {
	executor := core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(ctx).WithShutdownCancellation(shutdown)
	client := newMoveGrantClient(ctx, executor)
	client.newClient = func(_, _ *string) (ec2IngressAPI, error) { return fixture, nil }
	store := NewInMemoryGrantStore()
	var sdk Ec2SecurityGroupClient = &client
	manager := NewEc2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient](&store, sdk, "daemon", ec2FastConfig())
	return &manager, &store
}

func TestMoveGrantCleanupUsesFreshDeadlinesAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), cleanupContextKey{}, "retained"))
	defer cancel()
	shutdown, stop := context.WithCancel(context.Background())
	defer stop()
	fixture := &cleanupGrantSDK{description: GrantDescription("daemon")}
	fixture.authorize = func(context.Context) error { cancel(); return context.Canceled }
	manager, store := cleanupGrantManager(ctx, shutdown, fixture)
	key := Ec2GrantKeySSH("sg-test", "192.0.2.1/32")
	target := ec2TestTarget(key)
	outcome, err := manager.Acquire(&target, "move")
	if err != nil || outcome != AcquireOutcomeGranted {
		t.Fatalf("acquire %v: %v", outcome, err)
	}
	if err := manager.Release(&key, "move"); err != nil {
		t.Fatal(err)
	}
	calls := fixture.snapshot()
	if len(calls) != 3 || calls[0].name != "describe" || calls[1].name != "describe" || calls[2].name != "revoke" {
		t.Fatalf("calls: %+v", calls)
	}
	for i, call := range calls {
		remaining := call.deadline.Sub(call.started)
		if !call.hasDeadline || call.contextErr != nil || call.value != "retained" || remaining < moveSourceCleanupTimeout-time.Second || remaining > moveSourceCleanupTimeout {
			t.Errorf("call %d lacks a fresh cleanup context: %+v remaining %s", i, call, remaining)
		}
		if i > 0 && call.previousErr != context.Canceled {
			t.Errorf("previous cleanup context still active: %+v", calls)
		}
	}
	if len(store.Snapshot()) != 0 {
		t.Fatalf("grant not removed: %+v", store.Snapshot())
	}
}

func TestMoveGrantCleanupShutdownRetainsRecovery(t *testing.T) {
	for _, stage := range []string{"install describe", "release describe", "release revoke"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			shutdown, stop := context.WithCancel(context.Background())
			defer stop()
			started := make(chan struct{})
			fixture := &cleanupGrantSDK{description: GrantDescription("daemon")}
			if stage == "install describe" {
				fixture.authorize = func(context.Context) error { cancel(); return context.Canceled }
			}
			fixture.onCall = func(ctx context.Context, name string) error {
				if stage == "install describe" && name == "describe" || stage == "release describe" && name == "describe" || stage == "release revoke" && name == "revoke" {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}
			manager, store := cleanupGrantManager(ctx, shutdown, fixture)
			key := Ec2GrantKeySSH("sg-test", "192.0.2.1/32")
			if stage != "install describe" {
				ec2Seed(t, store, Ec2GrantRecord{Key: key, State: Ec2GrantStateInstalled, AttemptID: 1, Users: ec2Users("move")})
				cancel()
			}
			done := make(chan error, 1)
			go func() {
				if stage == "install describe" {
					target := ec2TestTarget(key)
					_, err := manager.Acquire(&target, "move")
					done <- err
					return
				}
				done <- manager.Release(&key, "move")
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("cleanup did not start")
			}
			stop()
			select {
			case err := <-done:
				if stage != "install describe" && err == nil {
					t.Error("shutdown did not interrupt release")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("shutdown did not interrupt cleanup")
			}
			record, ok := store.Snapshot()[key]
			want := Ec2GrantStateRemoving
			if stage == "install describe" {
				want = Ec2GrantStateInstalling
			}
			if !ok || record.State != want || len(record.Users) != 0 {
				t.Fatalf("recovery state = %+v, present %v", record, ok)
			}
			calls := fixture.snapshot()
			if stage != "release revoke" {
				for _, call := range calls {
					if call.name == "revoke" {
						t.Fatalf("revoked without completing ownership check: %+v", calls)
					}
				}
			}
		})
	}
}

func TestMoveGrantCleanupRecoveredReconciliation(t *testing.T) {
	for _, stage := range []string{"complete", "lookup", "verification", "revoke"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), cleanupContextKey{}, "retained"))
			defer cancel()
			fixture := &cleanupGrantSDK{description: GrantDescription("daemon")}
			started := make(chan struct{})
			count := 0
			fixture.onCall = func(ctx context.Context, name string) error {
				count++
				if stage == "lookup" && count == 1 || stage == "verification" && count == 2 || stage == "revoke" && name == "revoke" {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}
			client := NewAwsEc2Client(ctx)
			client.newClient = func(_, _ *string) (ec2IngressAPI, error) { return fixture, nil }
			store := NewInMemoryGrantStore()
			key := Ec2GrantKeySSH("sg-test", "192.0.2.1/32")
			ec2Seed(t, &store, Ec2GrantRecord{Key: key, State: Ec2GrantStateInstalled, AttemptID: 1})
			done := make(chan error, 1)
			go func() { _, err := ReconcileEC2GrantsLive(&store, &client, "daemon"); done <- err }()
			if stage != "complete" {
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("cleanup did not start")
				}
				cancel()
			}
			select {
			case err := <-done:
				if stage == "complete" && err != nil {
					t.Fatal(err)
				}
				if stage != "complete" && err == nil {
					t.Fatal("cancellation did not interrupt reconciliation")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("reconciliation did not finish")
			}
			calls := fixture.snapshot()
			if stage == "complete" && (len(calls) != 3 || calls[0].name != "describe" || calls[1].name != "describe" || calls[2].name != "revoke") {
				t.Fatalf("calls: %+v", calls)
			}
			for i, call := range calls {
				remaining := call.deadline.Sub(call.started)
				if !call.hasDeadline || call.contextErr != nil || call.value != "retained" || remaining < moveSourceCleanupTimeout-time.Second || remaining > moveSourceCleanupTimeout {
					t.Errorf("call %d: %+v", i, call)
				}
				if i > 0 && call.previousErr != context.Canceled {
					t.Errorf("previous call still active: %+v", calls)
				}
			}
			if stage == "complete" && len(store.Snapshot()) != 0 {
				t.Fatalf("grant remains: %+v", store.Snapshot())
			}
		})
	}
}
