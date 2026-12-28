package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type ec2ClaimEIPTestExecutor struct {
	core.ProcessExecutor
	responses map[string]string
	// instanceResponses answers describe-instances for one instance ID.
	instanceResponses map[string]string
	addressByID       string
	onCall            func(string)
	calls             []string
}

func (e *ec2ClaimEIPTestExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if e.addressByID != "" && strings.Contains(strings.Join(cmd.Args, " "), "AllocationIds") {
		e.calls = append(e.calls, "describe-addresses-by-id")
		if e.onCall != nil {
			e.onCall("describe-addresses")
		}
		return core.CommandOutput{Stdout: []byte(e.addressByID)}, nil
	}
	if len(cmd.Args) > 1 && cmd.Args[0] == "describe-instances" {
		for id, response := range e.instanceResponses {
			if strings.Contains(cmd.Args[1]+"&", "="+id+"&") {
				e.calls = append(e.calls, "describe-instances")
				return core.CommandOutput{Stdout: []byte(response)}, nil
			}
		}
	}
	for _, a := range cmd.Args {
		if response, ok := e.responses[a]; ok {
			e.calls = append(e.calls, a)
			if e.onCall != nil {
				e.onCall(a)
			}
			if strings.HasPrefix(response, "ERROR:") {
				return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (" + strings.TrimPrefix(response, "ERROR:") + ") when calling Test: denied")}, nil
			}
			return core.CommandOutput{Stdout: []byte(response)}, nil
		}
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected AWS command %v", cmd.Args)
}
func TestEc2ReplacementClaimAndReleaseEIP(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	op := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key := filepath.Join(root, op, "id_ed25519")
	instance := "i-1"
	profile := "test-profile"
	rec := controller.Ec2Record{Operation: op, Target: "spot", Region: "region", Account: "123", AwsProfile: &profile, InstanceID: &instance, Spot: true, AutoReplace: true, State: controller.Ec2RecordStateActive, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman", InstanceTypes: []string{"m5"}, Zones: []string{"z1", "z2"}, CreatedZone: "z1"}}
	if err := os.MkdirAll(filepath.Dir(key), 0700); err != nil {
		t.Fatal(err)
	}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	cfg := core.DefaultConfig()
	ssh := core.SshConnection{Host: "example", IdentityFile: &key}
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	config := filepath.Join(t.TempDir(), "config.toml")
	if err := cfg.SaveTo(config); err != nil {
		t.Fatal(err)
	}
	exec := &ec2ClaimEIPTestExecutor{responses: map[string]string{"describe-instances": `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"terminated"},"StateReason":{"Code":"Server.SpotInstanceTermination"}}]}]}`}}
	ec2ReplacementAWSFixture(t, exec)
	d := ec2ClaimEIPDeps{recordsRoot: root, configPath: config, executorFactory: func(context.Context) core.CommandExecutor { return exec }, newID: func() (string, error) { return "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", nil }}
	r := testRuntimeState(t)

	t.Run("persisted confirmation", func(t *testing.T) {
		op2 := "cccccccccccccccccccccccccccccccc"
		key2 := filepath.Join(root, op2, "id_ed25519")
		ssh2 := core.SshConnection{Host: "example2", IdentityFile: &key2}
		cfg.Machines["persisted"] = core.MachineSsh{SSH: ssh2, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
		cfg.Targets["persisted"] = core.TargetTemplateSshPodman{SSH: ssh2, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
		if err := cfg.SaveTo(config); err != nil {
			t.Fatal(err)
		}
		saved := rec
		saved.Target = "persisted"
		saved.Operation = op2
		saved.InstanceTerminated = true
		resumeMust(t, controller.RecordEc2HostTermination(&saved))
		saved.DestroyRequested = true
		if err := os.MkdirAll(filepath.Dir(key2), 0700); err != nil {
			t.Fatal(err)
		}
		if err := saved.Save(root); err != nil {
			t.Fatal(err)
		}
		got, err := claimEc2HostReplacement(t.Context(), r, op2, false, d)
		if err != nil || got.Claimed {
			t.Fatalf("destroyed: %+v %v", got, err)
		}
		saved.DestroyRequested = false
		if err := saved.Save(root); err != nil {
			t.Fatal(err)
		}
		exec.calls = nil
		got, err = claimEc2HostReplacement(t.Context(), r, op2, false, d)
		if err != nil || !got.Claimed || len(exec.calls) != 0 {
			t.Fatalf("persisted: %+v calls=%v err=%v", got, exec.calls, err)
		}
		for _, phase := range []core.Ec2HostReplacementPhase{core.Ec2ReplacementPhaseFailed, core.Ec2ReplacementPhasePaused, core.Ec2ReplacementPhaseCancelled} {
			previous := got.Row.Phase
			_, changed, err := store.UpdateEc2HostReplacementCAS("persisted", got.Row.ReplacementID, previous, func(row *core.Ec2HostReplacementRecord) error { row.Phase = phase; return nil })
			if err != nil || !changed {
				t.Fatal(err)
			}
			blocked, err := claimEc2HostReplacement(t.Context(), r, op2, true, d)
			if err != nil || blocked.Claimed {
				t.Fatalf("phase %s: %+v %v", phase, blocked, err)
			}
			got.Row.Phase = phase
		}
	})
	t.Run("detection verdicts", func(t *testing.T) {
		for _, tc := range []struct {
			name, response     string
			schedule, suppress bool
			notice             string
		}{
			{"shutting down", `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"shutting-down"}}]}]}`, true, false, ""},
			{"user termination", `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"terminated"},"StateReason":{"Code":"Client.UserInitiatedShutdown"}}]}]}`, false, true, "Client.UserInitiatedShutdown"},
			{"expired token", "ERROR:ExpiredToken", false, true, "ExpiredToken"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				exec.responses["describe-instances"] = tc.response
				local := d
				var scheduled time.Duration
				suppressed := false
				notice := ""
				local.scheduleRecheck = func(_ string, delay time.Duration) { scheduled = delay }
				local.suppress = func(string) { suppressed = true }
				local.notify = func(s string) { notice = s }
				got, err := claimEc2HostReplacement(t.Context(), r, op, true, local)
				if err != nil || got.Claimed || (scheduled == 15*time.Second) != tc.schedule || suppressed != tc.suppress || !strings.Contains(notice, tc.notice) {
					t.Fatalf("result=%+v err=%v delay=%v suppressed=%v notice=%s", got, err, scheduled, suppressed, notice)
				}
				if tc.name == "expired token" && (!strings.Contains(notice, "spot") || !strings.Contains(notice, "region") || !strings.Contains(notice, profile)) {
					t.Fatal(notice)
				}
			})
		}
		exec.responses["describe-instances"] = `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"terminated"},"StateReason":{"Code":"Server.SpotInstanceTermination"}}]}]}`
	})

	t.Run("attached session prevents claim", func(t *testing.T) {
		session := runtimeTestSession("ec2-attached", core.DefaultWorkspaceID, core.SessionStateRunning)
		session.Target = core.TargetLocatorSshBare{Host: "example", Workspace: "/work/ec2-attached"}
		runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		runtime.Kind = core.LocatorKindName(session.Target)
		runtime.Connection = core.TargetConnectionSsh{SSH: ssh}
		session.TargetRuntime = &runtime
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
		local := d
		local.isAttached = func(context.Context, string) (bool, error) { return true, nil }
		got, err := claimEc2HostReplacement(t.Context(), r, op, true, local)
		if err != nil || got.Claimed {
			t.Fatalf("%+v %v", got, err)
		}
		session.Target = nil
		session.TargetRuntime = nil
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("fresh confirmation", func(t *testing.T) {
		got, err := claimEc2HostReplacement(t.Context(), r, op, true, d)
		if err != nil || !got.Claimed {
			t.Fatalf("claim: %+v %v", got, err)
		}
		if got.Row.Phase != core.Ec2ReplacementPhaseFencing || len(got.Row.Placements) != 2 || got.Row.Placements[1].Zone != "z1" {
			t.Fatalf("placements: %+v", got.Row)
		}
		if !withOwner(r, func(o *runtimeStateOwner) bool {
			_, ok := o.deadConfiguredEc2Operations[canonicalEc2Identity(key)]
			return ok
		}) {
			t.Fatal("old operation was not marked dead")
		}
		if dead, err := store.IsEc2OperationTerminated(op); err != nil || !dead {
			t.Fatalf("missing termination proof: %v", err)
		}
		saved, found, err := controller.LoadEc2Record(root, op)
		if err != nil || !found || !saved.InstanceTerminated {
			t.Fatalf("record: %+v %v", saved, err)
		}
	})
	t.Run("same operation cannot reclaim", func(t *testing.T) {
		got, err := claimEc2HostReplacement(t.Context(), r, op, true, d)
		if err != nil || got.Claimed {
			t.Fatalf("claim %+v %v", got, err)
		}
	})
	t.Run("release", func(t *testing.T) {
		_, changed, err := store.UpdateEc2HostReplacementCAS("spot", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", core.Ec2ReplacementPhaseFencing, func(row *core.Ec2HostReplacementRecord) error {
			row.Phase = core.Ec2ReplacementPhaseReleasingOldEIP
			return nil
		})
		if err != nil || !changed {
			t.Fatal(err)
		}
		row, err := store.LoadEc2HostReplacement("spot")
		if err != nil {
			t.Fatal(err)
		}

		t.Run("destroy requested", func(t *testing.T) {
			saved, _, err := controller.LoadEc2Record(root, op)
			if err != nil {
				t.Fatal(err)
			}
			saved.DestroyRequested = true
			if err := saved.Save(root); err != nil {
				t.Fatal(err)
			}
			got, changed, err := runEc2ReplacementReleaseEIPPhase(t.Context(), r, *row, d)
			if err != nil || changed || got.Phase != core.Ec2ReplacementPhaseCancelled {
				t.Fatalf("%+v %v %v", got, changed, err)
			}
			saved.DestroyRequested = false
			if err := saved.Save(root); err != nil {
				t.Fatal(err)
			}
			_, changed, err = store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, core.Ec2ReplacementPhaseCancelled, func(current *core.Ec2HostReplacementRecord) error {
				current.Phase = core.Ec2ReplacementPhaseReleasingOldEIP
				return nil
			})
			if err != nil || !changed {
				t.Fatal(err)
			}
		})
		t.Run("cancel", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			got, changed, err := runEc2ReplacementReleaseEIPPhase(ctx, r, *row, d)
			if err != nil || changed || got.Phase != core.Ec2ReplacementPhaseReleasingOldEIP {
				t.Fatalf("%+v %v %v", got, changed, err)
			}
		})

		for _, tc := range []struct {
			name, identity, address string
			phase                   core.Ec2HostReplacementPhase
		}{
			{"expired", "ERROR:ExpiredToken", "", core.Ec2ReplacementPhasePaused},
			{"account mismatch", `{"Account":"other"}`, "", core.Ec2ReplacementPhasePaused},
			{"fatal", `{"Account":"123"}`, "ERROR:InternalError", core.Ec2ReplacementPhaseFailed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				exec.responses["get-caller-identity"] = tc.identity
				exec.responses["describe-addresses"] = tc.address
				got, changed, err := runEc2ReplacementReleaseEIPPhase(t.Context(), r, *row, d)
				if err != nil || changed || got.Phase != tc.phase {
					t.Fatalf("%+v %v %v", got, changed, err)
				}
				_, changed, err = store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, tc.phase, func(current *core.Ec2HostReplacementRecord) error {
					current.Phase = core.Ec2ReplacementPhaseReleasingOldEIP
					return nil
				})
				if err != nil || !changed {
					t.Fatal(err)
				}
			})
		}
		for _, owned := range []bool{true, false} {
			t.Run(fmt.Sprintf("saved-id-owned-%v", owned), func(t *testing.T) {
				saved, _, err := controller.LoadEc2Record(root, op)
				if err != nil {
					t.Fatal(err)
				}
				allocation := "eipalloc-1"
				saved.EipAllocationID = &allocation
				if err := saved.Save(root); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					saved.EipAllocationID = nil
					if err := saved.Save(root); err != nil {
						t.Error(err)
					}
					exec.addressByID = ""
				})
				manager := "mj-ec2"
				if !owned {
					manager = "other"
				}
				exec.calls = nil
				exec.responses["get-caller-identity"] = `{"Account":"123"}`
				exec.responses["describe-addresses"] = `{"Addresses":[]}`
				exec.responses["release-address"] = `{}`
				exec.addressByID = fmt.Sprintf(`{"Addresses":[{"AllocationId":"eipalloc-1","Tags":[{"Key":"mj:managed-by","Value":%q},{"Key":"mj:operation","Value":%q}]}]}`, manager, op)
				got, changed, err := runEc2ReplacementReleaseEIPPhase(t.Context(), r, *row, d)
				want := core.Ec2ReplacementPhaseFailed
				if owned {
					want = core.Ec2ReplacementPhaseProvisioning
				}
				if err != nil || got.Phase != want || changed != owned || !strings.Contains(strings.Join(exec.calls, ","), "describe-addresses-by-id") || strings.Contains(strings.Join(exec.calls, ","), "release-address") != owned {
					t.Fatalf("row %+v changed=%v error=%v calls=%v", got, changed, err, exec.calls)
				}
				if _, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, want, func(current *core.Ec2HostReplacementRecord) error {
					current.Phase = core.Ec2ReplacementPhaseReleasingOldEIP
					return nil
				}); err != nil || !changed {
					t.Fatalf("reset: %v", err)
				}
			})
		}
		for _, kind := range []string{"success", "failure", "cancellation"} {
			t.Run("lock-"+kind, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				exec.calls = nil
				exec.responses["get-caller-identity"] = `{"Account":"123"}`
				exec.responses["describe-addresses"] = fmt.Sprintf(`{"Addresses":[{"AllocationId":"eipalloc-1","Tags":[{"Key":"mj:managed-by","Value":"mj-ec2"},{"Key":"mj:operation","Value":%q}]}]}`, op)
				exec.responses["release-address"] = `{}`
				if kind == "failure" {
					exec.responses["release-address"] = "ERROR:InternalError"
				}
				lockPath := filepath.Join(root, "locks", "spot.lock")
				exec.onCall = func(name string) {
					probe, ok, err := core.TryAcquireFileLock(lockPath)
					if err != nil {
						t.Fatal(err)
					}
					if ok {
						probe.Drop()
						t.Fatalf("lock not held during %s", name)
					}
					if kind == "cancellation" && name == "get-caller-identity" {
						cancel()
					}
				}
				got, _, err := runEc2ReplacementReleaseEIPPhase(ctx, r, *row, d)
				exec.onCall = nil
				if err != nil {
					t.Fatal(err)
				}
				probe, ok, err := core.TryAcquireFileLock(lockPath)
				if err != nil || !ok {
					t.Fatalf("lock retained after %s: %v", kind, err)
				}
				probe.Drop()
				want := core.Ec2ReplacementPhaseProvisioning
				if kind == "failure" {
					want = core.Ec2ReplacementPhaseFailed
				}
				if kind == "cancellation" {
					want = core.Ec2ReplacementPhaseReleasingOldEIP
				}
				if got.Phase != want {
					t.Fatalf("phase %s", got.Phase)
				}
				if kind != "cancellation" {
					if _, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, want, func(current *core.Ec2HostReplacementRecord) error {
						current.Phase = core.Ec2ReplacementPhaseReleasingOldEIP
						return nil
					}); err != nil || !changed {
						t.Fatalf("reset %v", err)
					}
				}
			})
		}
		t.Run("manual destroy wins lock", func(t *testing.T) {
			held, err := controller.Ec2LockTargetContext(t.Context(), root, "spot")
			if err != nil {
				t.Fatal(err)
			}
			exec.calls = nil
			started := make(chan struct{})
			done := make(chan struct {
				row core.Ec2HostReplacementRecord
				err error
			}, 1)
			go func() {
				close(started)
				got, _, err := runEc2ReplacementReleaseEIPPhase(t.Context(), r, *row, d)
				done <- struct {
					row core.Ec2HostReplacementRecord
					err error
				}{got, err}
			}()
			<-started
			saved, _, err := controller.LoadEc2Record(root, op)
			if err != nil {
				t.Fatal(err)
			}
			saved.DestroyRequested = true
			if err := saved.Save(root); err != nil {
				t.Fatal(err)
			}
			held.Drop()
			result := <-done
			if result.err != nil || result.row.Phase != core.Ec2ReplacementPhaseCancelled || len(exec.calls) != 0 {
				t.Fatalf("result %+v calls %v", result, exec.calls)
			}
			saved.DestroyRequested = false
			if err := saved.Save(root); err != nil {
				t.Fatal(err)
			}
			if _, changed, err := store.UpdateEc2HostReplacementCAS(row.TargetName, row.ReplacementID, core.Ec2ReplacementPhaseCancelled, func(current *core.Ec2HostReplacementRecord) error {
				current.Phase = core.Ec2ReplacementPhaseReleasingOldEIP
				return nil
			}); err != nil || !changed {
				t.Fatalf("reset: %v", err)
			}
		})
		t.Run("success", func(t *testing.T) {
			exec.calls = nil
			exec.responses["get-caller-identity"] = `{"Account":"123"}`
			exec.responses["describe-addresses"] = fmt.Sprintf(`{"Addresses":[{"AllocationId":"eipalloc-1","Tags":[{"Key":"mj:managed-by","Value":"mj-ec2"},{"Key":"mj:operation","Value":%q}]}]}`, row.OldOperation)
			exec.responses["release-address"] = `{}`
			got, changed, err := runEc2ReplacementReleaseEIPPhase(t.Context(), r, *row, d)
			if !strings.Contains(strings.Join(exec.calls, ","), "release-address") {
				t.Fatalf("address not released: %v", exec.calls)
			}
			if err != nil || !changed || got.Phase != core.Ec2ReplacementPhaseProvisioning {
				t.Fatalf("%+v %v %v", got, changed, err)
			}
		})
	})
}

func TestEc2ReplacementClaimsBeforePlacementFailure(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	op := strings.Repeat("a", 32)
	key := filepath.Join(root, op, "id_ed25519")
	instance, subnet := "i-1", "subnet-deleted"
	rec := controller.Ec2Record{Operation: op, Target: "spot", Region: "region", Account: "123", InstanceID: &instance, Spot: true, AutoReplace: true, State: controller.Ec2RecordStateActive, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman", Subnet: &subnet, InstanceTypes: []string{"m5"}}}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	cfg := core.DefaultConfig()
	ssh := core.SshConnection{Host: "example", IdentityFile: &key}
	cfg.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "workspaces"}
	cfg.Targets["spot"] = core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	config := filepath.Join(t.TempDir(), "config.toml")
	if err := cfg.SaveTo(config); err != nil {
		t.Fatal(err)
	}
	exec := &ec2ClaimEIPTestExecutor{responses: map[string]string{"describe-instances": `{"Reservations":[{"Instances":[{"InstanceId":"i-1","State":{"Name":"terminated"},"StateReason":{"Code":"Server.SpotInstanceTermination"}}]}]}`, "describe-subnets": "ERROR:InvalidSubnetID.NotFound"}}
	ec2ReplacementAWSFixture(t, exec)
	d := ec2ClaimEIPDeps{recordsRoot: root, configPath: config, executorFactory: func(context.Context) core.CommandExecutor { return exec }, newID: func() (string, error) { return strings.Repeat("b", 32), nil }}
	r := testRuntimeState(t)
	result, err := claimEc2HostReplacement(t.Context(), r, op, true, d)
	if err != nil || !result.Claimed || result.Row.Phase != core.Ec2ReplacementPhaseFencing || len(result.Row.Placements) != 0 || result.Row.LastError == nil || !strings.Contains(*result.Row.LastError, "InvalidSubnetID.NotFound") {
		t.Fatalf("claim: %+v %v", result, err)
	}
	saved, ok, err := controller.LoadEc2Record(root, op)
	if err != nil || !ok || !saved.InstanceTerminated {
		t.Fatalf("record: %+v %v", saved, err)
	}
	blocked := withOwner(r, func(o *runtimeStateOwner) bool {
		_, ok := o.deadConfiguredEc2Operations[canonicalEc2Identity(key)]
		return ok
	})
	if !blocked {
		t.Fatal("admission not blocked")
	}
	row, changed, err := store.UpdateEc2HostReplacementCAS("spot", result.Row.ReplacementID, result.Row.Phase, func(row *core.Ec2HostReplacementRecord) error {
		row.Phase = core.Ec2ReplacementPhaseProvisioning
		return nil
	})
	if err != nil || !changed {
		t.Fatalf("advance: %v", err)
	}
	failed, _, err := runEc2ReplacementProvisionPhase(t.Context(), r, row, ec2ProvisionDeps{recordsRoot: root, configPath: config})
	if err != nil || failed.Phase != core.Ec2ReplacementPhaseFailed || failed.LastError == nil || *failed.LastError != *result.Row.LastError {
		t.Fatalf("provision: %+v %v", failed, err)
	}
}

const (
	renamedClaimSpotTerminated = `{"Reservations":[{"Instances":[{"InstanceId":"%s","State":{"Name":"terminated"},"StateReason":{"Code":"Server.SpotInstanceTermination"}}]}]}`
	renamedClaimRunning        = `{"Reservations":[{"Instances":[{"InstanceId":"%s","State":{"Name":"running"}}]}]}`
)

// renamedClaimHost saves an active auto-replace Spot record whose Target is
// the name the host had when it was created and returns its identity file.
func renamedClaimHost(t *testing.T, root, op, createdAs, instance string) string {
	t.Helper()
	key := filepath.Join(root, op, "id_ed25519")
	profile := "test-profile"
	rec := controller.Ec2Record{Operation: op, Target: createdAs, Region: "region", Account: "123", AwsProfile: &profile, InstanceID: &instance, Spot: true, AutoReplace: true, State: controller.Ec2RecordStateActive, LaunchSpec: &controller.Ec2LaunchSpec{Runtime: "podman", InstanceTypes: []string{"m5"}, Zones: []string{"z1"}, CreatedZone: "z1"}}
	if err := os.MkdirAll(filepath.Dir(key), 0700); err != nil {
		t.Fatal(err)
	}
	if err := rec.Save(root); err != nil {
		t.Fatal(err)
	}
	return key
}

func renamedClaimMachine(host, key string) (core.MachineSsh, core.TargetTemplateSshPodman) {
	ssh := core.SshConnection{Host: host, IdentityFile: &key}
	return core.MachineSsh{SSH: ssh, WorkspacePrefix: ".local/share/mjolnir/workspaces"},
		core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "example/image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
}

func renamedClaimDeps(t *testing.T, root string, cfg core.Config, exec *ec2ClaimEIPTestExecutor) ec2ClaimEIPDeps {
	t.Helper()
	config := filepath.Join(t.TempDir(), "config.toml")
	if err := cfg.SaveTo(config); err != nil {
		t.Fatal(err)
	}
	ec2ReplacementAWSFixture(t, exec)
	return ec2ClaimEIPDeps{recordsRoot: root, configPath: config, executorFactory: func(context.Context) core.CommandExecutor { return exec }, newID: func() (string, error) { return "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", nil }}
}

// expectClaim claims operation's host and requires the replacement row to
// belong to the lineage the record names.
func expectClaim(t *testing.T, r *RuntimeState, op, lineage string, d ec2ClaimEIPDeps) {
	t.Helper()
	got, err := claimEc2HostReplacement(t.Context(), r, op, true, d)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Claimed || got.Row.TargetName != lineage || got.Row.OldOperation != op {
		t.Fatalf("claim of %s: claimed=%v target=%q old operation=%q, want a claim of it under %q", op, got.Claimed, got.Row.TargetName, got.Row.OldOperation, lineage)
	}
}

// The machine was renamed in the configuration after the host was created.
// The record, the lock and the replacement row keep the lineage name, and the
// termination recheck wakes the host by its operation.
func TestEc2ReplacementClaimsAHostWhoseMachineWasRenamed(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	op := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	key := renamedClaimHost(t, root, op, "spot", "i-1")
	cfg := core.DefaultConfig()
	machine, template := renamedClaimMachine("example", key)
	cfg.Machines["renamed"] = machine
	cfg.Targets["spot"] = template
	if id, ok := cfg.TemplateMachineID("spot"); !ok || id != "renamed" {
		t.Fatalf("fixture: template resolves to machine %q (%v), want renamed", id, ok)
	}
	exec := &ec2ClaimEIPTestExecutor{responses: map[string]string{"describe-instances": fmt.Sprintf(renamedClaimSpotTerminated, "i-1")}}
	d := renamedClaimDeps(t, root, cfg, exec)
	r := testRuntimeState(t)

	expectClaim(t, r, op, "spot", d)
	if row, err := store.LoadEc2HostReplacementForOperation(op); err != nil || row == nil || row.TargetName != "spot" {
		t.Fatalf("stored replacement: %+v %v", row, err)
	}
}

// After a host was renamed, its old machine name can belong to a different
// host, which also has its own lineage. Claiming one host never touches the
// other.
func TestEc2ReplacementDoesNotMixAReusedMachineNameWithTheRenamedHost(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	op1, op2 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "cccccccccccccccccccccccccccccccc"
	key1 := renamedClaimHost(t, root, op1, "spot", "i-1")
	key2 := renamedClaimHost(t, root, op2, "fresh", "i-2")
	cfg := core.DefaultConfig()
	machine1, template1 := renamedClaimMachine("example", key1)
	cfg.Machines["renamed"] = machine1
	cfg.Targets["spot"] = template1
	machine2, template2 := renamedClaimMachine("example2", key2)
	cfg.Machines["spot"] = machine2
	cfg.Targets["fresh"] = template2
	exec := &ec2ClaimEIPTestExecutor{instanceResponses: map[string]string{
		"i-1": fmt.Sprintf(renamedClaimSpotTerminated, "i-1"),
		"i-2": fmt.Sprintf(renamedClaimRunning, "i-2"),
	}}
	d := renamedClaimDeps(t, root, cfg, exec)
	r := testRuntimeState(t)

	t.Run("the host that took the old machine name", func(t *testing.T) {
		got, err := claimEc2HostReplacement(t.Context(), r, op2, true, d)
		if err != nil || got.Claimed {
			t.Fatalf("claim: %+v %v", got, err)
		}
		for _, op := range []string{op1, op2} {
			if dead, err := store.IsEc2OperationTerminated(op); err != nil || dead {
				t.Fatalf("operation %s recorded as terminated (%v) %v", op, dead, err)
			}
		}
	})
	t.Run("the renamed host", func(t *testing.T) {
		expectClaim(t, r, op1, "spot", d)
	})
	t.Run("replacement rows", func(t *testing.T) {
		rows, err := store.ListInFlightEc2HostReplacements()
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].OldOperation != op1 || rows[0].TargetName != "spot" {
			t.Fatalf("rows: %+v", rows)
		}
	})
}

// The successor of a replaced host loses its Spot capacity while the
// replacement of its predecessor still runs in the same lineage. The runner of
// the successor retries its claim instead of dropping the wake, and never
// drives the predecessor's row.
func TestEc2ReplacementRetriesTheClaimOfASuccessorWhileThePredecessorIsReplaced(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := core.Ec2RecordsDir()
	predecessor, successor := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "cccccccccccccccccccccccccccccccc"
	renamedClaimHost(t, root, predecessor, "spot", "i-1")
	key := renamedClaimHost(t, root, successor, "spot", "i-2")
	cfg := core.DefaultConfig()
	machine, template := renamedClaimMachine("example", key)
	cfg.Machines["renamed"] = machine
	cfg.Targets["spot"] = template
	exec := &ec2ClaimEIPTestExecutor{instanceResponses: map[string]string{"i-2": fmt.Sprintf(renamedClaimSpotTerminated, "i-2")}}
	d := renamedClaimDeps(t, root, cfg, exec)
	row := core.Ec2HostReplacementRecord{TargetName: "spot", ReplacementID: "rep", OldOperation: predecessor, CompletedNewOperation: &successor, Phase: core.Ec2ReplacementPhaseResumingSessions, Account: "123", Region: "region", StartedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z"}
	if _, ok, err := store.ClaimEc2HostReplacement(row); err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	r := testRuntimeState(t)

	got, err := claimEc2HostReplacement(t.Context(), r, successor, true, d)
	if err != nil || got.Claimed || !got.Busy {
		t.Fatalf("claim: %+v %v", got, err)
	}
	if dead, err := store.IsEc2OperationTerminated(successor); err != nil || dead {
		t.Fatalf("successor recorded as terminated (%v) %v", dead, err)
	}

	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{recordsRoot: root, configPath: d.configPath, retryBaseBackoff: time.Hour, retryMaxBackoff: time.Hour, executorFactory: d.executorFactory, isAttached: func(context.Context, string) (bool, error) { return false, nil }})
	defer s.stop()
	s.runOperation(t.Context(), successor, true)
	s.wakes.mu.Lock()
	wake := s.wakes.operations[successor]
	retried := wake != nil && wake.retryTimer != nil
	s.wakes.mu.Unlock()
	if !retried {
		t.Fatal("the successor's wake was dropped, not retried")
	}
	if current, err := store.LoadEc2HostReplacement("spot"); err != nil || current == nil || current.ReplacementID != "rep" || current.Phase != core.Ec2ReplacementPhaseResumingSessions {
		t.Fatalf("the predecessor's row changed: %+v %v", current, err)
	}
}
