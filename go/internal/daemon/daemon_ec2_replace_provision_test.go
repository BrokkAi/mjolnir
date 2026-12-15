package daemon

import (
	"context"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestEc2ReplacementProvisionMissingAttemptPauses(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	op := "0123456789abcdef0123456789abcdef"
	launching := core.Ec2AttemptLaunching
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", OldOperation: "old", Region: "us-east-1", Account: "123", Phase: core.Ec2ReplacementPhaseProvisioning, CurrentAttemptOperation: &op, CurrentAttemptDisposition: &launching, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, _, err := store.ClaimEc2HostReplacement(row); err != nil {
		t.Fatal(err)
	}
	var notice string
	got, changed, err := runEc2ReplacementProvisionPhase(context.Background(), nil, row, ec2ProvisionDeps{recordsRoot: t.TempDir(), notify: func(s string) { notice = s }})
	if err != nil || changed || got.Phase != core.Ec2ReplacementPhasePaused {
		t.Fatalf("got phase %s changed %v error %v", got.Phase, changed, err)
	}
	if !strings.Contains(notice, "mj ec2 destroy "+op+" --region us-east-1") || !strings.Contains(notice, "123") {
		t.Fatalf("notice: %s", notice)
	}
}

func TestEc2ReplacementProvisionCancellationPreservesAttempt(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	op := "0123456789abcdef0123456789abcdef"
	launching := core.Ec2AttemptLaunching
	row := core.Ec2HostReplacementRecord{TargetName: "host", ReplacementID: "replacement", Phase: core.Ec2ReplacementPhaseProvisioning, CurrentAttemptOperation: &op, CurrentAttemptDisposition: &launching}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, changed, err := runEc2ReplacementProvisionPhase(ctx, nil, row, ec2ProvisionDeps{})
	if err != nil || changed || got.Phase != row.Phase || got.CurrentAttemptOperation != row.CurrentAttemptOperation || got.CurrentAttemptDisposition != row.CurrentAttemptDisposition {
		t.Fatalf("got %#v changed %v error %v", got, changed, err)
	}
}

type ec2ProvisionTestExecutor struct {
	core.ProcessExecutor
	responses map[string]string
	calls     []string
}

func (e *ec2ProvisionTestExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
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

func ec2ProvisionFixture(t *testing.T) (core.Ec2HostReplacementRecord, ec2ProvisionDeps, *ec2ProvisionTestExecutor) {
	t.Helper()
	root := t.TempDir()
	target := "box" + strings.ToLower(filepath.Base(t.Name()))
	oldOp := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key := filepath.Join(root, oldOp, "id_ed25519")
	cfg := core.DefaultConfig()
	ssh := core.SshConnection{Host: "example", IdentityFile: &key}
	cfg.Machines[core.MachineID(target)] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	cfg.Targets[target] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "alpine"}}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := cfg.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	spec := &controller.Ec2LaunchSpec{InstanceTypes: []string{"c7i.large"}, Runtime: "podman", CPUs: 2, MemoryGiB: 4, DiskGiB: 200}
	old := controller.Ec2Record{Operation: oldOp, Target: target, Region: "us-east-1", Account: "123", State: controller.Ec2RecordStateActive, AutoReplace: true, LaunchSpec: spec}
	if err := controller.Ec2SaveAttempt(&old, root); err != nil {
		t.Fatal(err)
	}
	row := core.Ec2HostReplacementRecord{TargetName: target, ReplacementID: "job", OldOperation: oldOp, Region: "us-east-1", Account: "123", Phase: core.Ec2ReplacementPhaseProvisioning, StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", Placements: []core.Ec2PlacementAttempt{{Zone: "z1", InstanceType: "c7i.large"}, {Zone: "z2", InstanceType: "c7i.large"}, {Zone: "z3", InstanceType: "c7i.large"}}}
	_, ok, err := store.ClaimEc2HostReplacement(row)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	executor := &ec2ProvisionTestExecutor{responses: map[string]string{"get-caller-identity": `{"Account":"123"}`, "describe-instances": `{"Reservations":[]}`, "describe-spot-instance-requests": `{"SpotInstanceRequests":[]}`, "describe-addresses": `{"Addresses":[]}`, "run-instances": "ERROR:InsufficientInstanceCapacity"}}
	ec2ReplacementAWSFixture(t, executor)
	d := ec2ProvisionDeps{recordsRoot: root, configPath: path, executorFactory: func(context.Context) core.CommandExecutor { return executor }}
	return row, d, executor
}

func TestEc2ReplacementUncertainLaunchNeverCreatesDuplicatePaidVm(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	row, d, executor := ec2ProvisionFixture(t)
	ids := []string{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccc"}
	d.newID = func() (string, error) { id := ids[0]; ids = ids[1:]; return id, nil }
	d.provisionLocked = func(ctx context.Context, root string, cloud *controller.Ec2Cloud, _ core.CommandExecutor, opts controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
		rec, _, err := controller.LoadEc2Record(root, opts.OperationID)
		if err != nil {
			return controller.Ec2Record{}, err
		}
		if opts.Zone == "z1" {
			executor.calls = append(executor.calls, "run-instances")
			err = &smithy.OperationError{ServiceID: "EC2", OperationName: "RunInstances", Err: &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusBadRequest}}, Err: &smithy.GenericAPIError{Code: "InsufficientInstanceCapacity", Message: "denied"}}}}
			return *rec, err
		}
		rec.LaunchUncertain = true
		if err = rec.Save(root); err != nil {
			return *rec, err
		}
		return *rec, context.Canceled
	}
	d.cleanupLocked = func(_ context.Context, root, _ string, _ *controller.Ec2Cloud, rec *controller.Ec2Record, _ bool) error {
		return os.RemoveAll(filepath.Join(root, rec.Operation))
	}
	got, _, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
	if err != nil || got.CurrentAttemptIndex != 1 || got.CurrentAttemptDisposition == nil || *got.CurrentAttemptDisposition != core.Ec2AttemptLaunching {
		t.Fatalf("first: %#v %v", got, err)
	}
	d.provisionLocked = nil
	var notice string
	d.notify = func(s string) { notice = s }
	got, _, err = runEc2ReplacementProvisionPhase(t.Context(), nil, got, d)
	if err != nil || got.Phase != core.Ec2ReplacementPhasePaused || !strings.Contains(notice, "mj ec2 destroy "+ec2ProvisionTestOp(got)+" --region us-east-1") {
		t.Fatalf("restart: %#v %s %v", got, notice, err)
	}
	n := 0
	for _, call := range executor.calls {
		if call == "run-instances" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("run instances count %d, calls %v", n, executor.calls)
	}
}
func ec2ProvisionTestOp(r core.Ec2HostReplacementRecord) string {
	if r.CurrentAttemptOperation == nil {
		return ""
	}
	return *r.CurrentAttemptOperation
}

func TestEc2ReplacementProvisioningCrashRecoveryAndAccountGuard(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Run("orphan", func(t *testing.T) {
		row, d, _ := ec2ProvisionFixture(t)
		orphan := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		job := "job:0"
		old, _, _ := controller.LoadEc2Record(d.recordsRoot, row.OldOperation)
		if _, err := controller.Ec2PrepareInertAttemptLocked(d.recordsRoot, orphan, row.TargetName, row.Region, row.Account, nil, job, old.LaunchSpec); err != nil {
			t.Fatal(err)
		}
		op := "cccccccccccccccccccccccccccccccc"
		d.newID = func() (string, error) { return op, nil }
		d.provisionLocked = func(_ context.Context, _ string, _ *controller.Ec2Cloud, _ core.CommandExecutor, _ controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
			return controller.Ec2Record{HostReady: true}, nil
		}
		got, changed, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
		if err != nil || !changed || got.Phase != core.Ec2ReplacementPhaseSwappingTarget || ec2ProvisionTestOp(got) != op || got.CompletedNewOperation == nil || *got.CompletedNewOperation != op || *got.CurrentAttemptDisposition != core.Ec2AttemptReady {
			t.Fatalf("got %#v %v", got, err)
		}
		if _, found, err := controller.LoadEc2Record(d.recordsRoot, orphan); err != nil || found {
			t.Fatalf("orphan found %v %v", found, err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		row, d, _ := ec2ProvisionFixture(t)
		op := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		disp := core.Ec2AttemptLaunching
		row.CurrentAttemptOperation = &op
		row.CurrentAttemptDisposition = &disp
		row, _, _ = store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(r *core.Ec2HostReplacementRecord) error {
			r.CurrentAttemptOperation = &op
			r.CurrentAttemptDisposition = &disp
			return nil
		})
		var msg string
		d.notify = func(s string) { msg = s }
		got, _, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
		if err != nil || got.Phase != core.Ec2ReplacementPhasePaused || !strings.Contains(msg, "mj ec2 destroy "+op+" --region "+row.Region) {
			t.Fatalf("%#v %s %v", got, msg, err)
		}
	})
	t.Run("refused-cleanup-complete", func(t *testing.T) {
		row, d, _ := ec2ProvisionFixture(t)
		op := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		disp := core.Ec2AttemptRefusedCleaning
		row, _, _ = store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(r *core.Ec2HostReplacementRecord) error {
			r.CurrentAttemptOperation = &op
			r.CurrentAttemptDisposition = &disp
			return nil
		})
		newOp := "cccccccccccccccccccccccccccccccc"
		d.newID = func() (string, error) { return newOp, nil }
		d.provisionLocked = func(_ context.Context, _ string, _ *controller.Ec2Cloud, _ core.CommandExecutor, _ controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
			return controller.Ec2Record{HostReady: true}, nil
		}
		got, _, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
		if err != nil || got.CurrentAttemptIndex != 1 || ec2ProvisionTestOp(got) != newOp {
			t.Fatalf("%#v %v", got, err)
		}
	})
	t.Run("post-launch", func(t *testing.T) {
		row, d, _ := ec2ProvisionFixture(t)
		op := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		d.newID = func() (string, error) { return op, nil }
		d.provisionLocked = func(_ context.Context, _ string, _ *controller.Ec2Cloud, _ core.CommandExecutor, _ controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
			return controller.Ec2Record{}, controller.ErrEc2ProvisionPostLaunch
		}
		cleaned := false
		d.cleanupLocked = func(_ context.Context, root, _ string, _ *controller.Ec2Cloud, rec *controller.Ec2Record, _ bool) error {
			cleaned = true
			return os.RemoveAll(filepath.Join(root, rec.Operation))
		}
		var msg string
		d.notify = func(s string) { msg = s }
		got, _, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
		if err != nil || got.Phase != core.Ec2ReplacementPhaseFailed || !cleaned || msg == "" {
			t.Fatalf("%#v cleaned %v notice %s err %v", got, cleaned, msg, err)
		}
	})
	t.Run("exhausted", func(t *testing.T) {
		row, d, _ := ec2ProvisionFixture(t)
		row, _, _ = store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(r *core.Ec2HostReplacementRecord) error { r.CurrentAttemptIndex = len(r.Placements); return nil })
		var msg string
		d.notify = func(s string) { msg = s }
		got, _, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
		if err != nil || got.Phase != core.Ec2ReplacementPhaseFailed || !strings.Contains(msg, row.TargetName) || !strings.Contains(msg, row.Region) {
			t.Fatalf("%#v %s %v", got, msg, err)
		}
	})
	t.Run("account", func(t *testing.T) {
		row, d, executor := ec2ProvisionFixture(t)
		executor.responses["get-caller-identity"] = `{"Account":"456"}`
		op := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		d.newID = func() (string, error) { return op, nil }
		called := false
		d.provisionLocked = func(_ context.Context, _ string, _ *controller.Ec2Cloud, _ core.CommandExecutor, _ controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
			called = true
			return controller.Ec2Record{}, nil
		}
		got, _, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
		if err != nil || got.Phase != core.Ec2ReplacementPhasePaused || called {
			t.Fatalf("%#v called %v %v", got, called, err)
		}
	})
	for _, name := range []string{"pending-eip", "known-eip", "tagged-eip"} {
		t.Run(name, func(t *testing.T) {
			row, d, executor := ec2ProvisionFixture(t)
			op := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			job := "job:0"
			old, _, err := controller.LoadEc2Record(d.recordsRoot, row.OldOperation)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := controller.Ec2PrepareInertAttemptLocked(d.recordsRoot, op, row.TargetName, row.Region, row.Account, nil, job, old.LaunchSpec)
			if err != nil {
				t.Fatal(err)
			}
			instance := "i-1"
			rec.InstanceID = &instance
			rec.EipAllocationPending = true
			if name == "known-eip" {
				allocation, ip := "eipalloc-1", "192.0.2.1"
				rec.EipAllocationID = &allocation
				rec.PublicIP = &ip
			}
			if name == "tagged-eip" {
				executor.responses["describe-addresses"] = `{"Addresses":[{"AllocationId":"eipalloc-1","PublicIp":"192.0.2.1"}]}`
			}
			if err := rec.Save(d.recordsRoot); err != nil {
				t.Fatal(err)
			}
			disp := core.Ec2AttemptLaunching
			row, _, err = store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, row.Phase, func(r *core.Ec2HostReplacementRecord) error {
				r.CurrentAttemptOperation = &op
				r.CurrentAttemptDisposition = &disp
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			d.provisionLocked = func(ctx context.Context, root string, cloud *controller.Ec2Cloud, executor core.CommandExecutor, opts controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
				r, _, err := controller.LoadEc2Record(root, op)
				if err != nil {
					return controller.Ec2Record{}, err
				}
				r.HostReady = true
				if err := r.Save(root); err != nil {
					return controller.Ec2Record{}, err
				}
				return controller.Ec2ProvisionPlacementLocked(ctx, root, cloud, executor, opts)
			}
			got, _, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
			want := core.Ec2ReplacementPhasePaused
			if name != "pending-eip" {
				want = core.Ec2ReplacementPhaseSwappingTarget
			}
			if err != nil || got.Phase != want {
				t.Fatalf("got %#v error %v calls %v", got, err, executor.calls)
			}
			for _, call := range executor.calls {
				if call == "allocate-address" {
					t.Fatal("allocated twice")
				}
			}
		})
	}

	t.Run("cancel", func(t *testing.T) {
		row, d, _ := ec2ProvisionFixture(t)
		op := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		d.newID = func() (string, error) { return op, nil }
		d.provisionLocked = func(_ context.Context, _ string, _ *controller.Ec2Cloud, _ core.CommandExecutor, _ controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
			return controller.Ec2Record{}, context.Canceled
		}
		got, _, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
		if err != nil || got.Phase != core.Ec2ReplacementPhaseProvisioning || ec2ProvisionTestOp(got) != op || got.CurrentAttemptDisposition == nil || *got.CurrentAttemptDisposition != core.Ec2AttemptLaunching {
			t.Fatalf("%#v %v", got, err)
		}
	})
	t.Run("drain", func(t *testing.T) {
		row, d, _ := ec2ProvisionFixture(t)
		op := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		d.newID = func() (string, error) { return op, nil }
		d.provisionLocked = func(ctx context.Context, _ string, _ *controller.Ec2Cloud, _ core.CommandExecutor, _ controller.Ec2ProvisionPlacementOptions) (controller.Ec2Record, error) {
			core.UpgradeGate().BeginDraining()
			<-ctx.Done()
			return controller.Ec2Record{}, ctx.Err()
		}
		defer core.UpgradeGate().ExpireDrainForTest()
		got, _, err := runEc2ReplacementProvisionPhase(t.Context(), nil, row, d)
		if err != nil || got.Phase != core.Ec2ReplacementPhaseProvisioning || ec2ProvisionTestOp(got) != op || got.CurrentAttemptDisposition == nil || *got.CurrentAttemptDisposition != core.Ec2AttemptLaunching {
			t.Fatalf("%#v %v", got, err)
		}
	})

}
