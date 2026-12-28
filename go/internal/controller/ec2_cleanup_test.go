package controller

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func ec2CleanupTestPaths(t *testing.T) (root, configPath string) {
	t.Helper()
	// Retiring the host snapshot cache looks for an existing database in
	// the current data directory, independently of the EC2 record path (#2142).
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	isolateConfigDirectory(t)
	config := core.CurrentConfigLayout()
	if err := os.WriteFile(config.ConfigTOML(), []byte("version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.EC2Dir(), config.ConfigTOML()
}

func TestEc2CleanupReplacedRecordRetainsRecordOnCloudFailure(t *testing.T) {
	root, configPath := ec2CleanupTestPaths(t)
	record := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "us-east-1", Account: "123", State: Ec2RecordStateActive}
	if err := Ec2SaveAttempt(record, root); err != nil {
		t.Fatal(err)
	}
	executor := &spotFixtureExecutor{responses: map[string]string{
		"describe-instances":       `<Response><reservationSet/></Response>`,
		"describe-addresses":       `<Response><addressesSet/></Response>`,
		"describe-security-groups": "ERROR:AccessDenied",
	}}
	if err := Ec2CleanupReplacedRecordLocked(context.Background(), root, configPath, executor.cloud(t), record); err == nil {
		t.Fatal("cloud failure was ignored")
	}
	saved, _, err := LoadEc2Record(root, record.Operation)
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || saved.State != Ec2RecordStateActive {
		t.Fatalf("partial cleanup lost active record: %+v", saved)
	}
	executor.responses["describe-security-groups"] = `<Response><securityGroupInfo/></Response>`
	executor.responses["describe-key-pairs"] = `<Response/>`
	if err := Ec2CleanupReplacedRecordLocked(t.Context(), root, configPath, executor.cloud(t), saved); err == nil {
		t.Fatal("missing key pair inventory was accepted as empty")
	}
	saved, _, err = LoadEc2Record(root, record.Operation)
	if err != nil || saved == nil || saved.State != Ec2RecordStateActive {
		t.Fatalf("missing key pair inventory lost active record: %+v %v", saved, err)
	}
	executor.responses["describe-key-pairs"] = `<Response><keySet/></Response>`
	if err := Ec2CleanupReplacedRecordLocked(context.Background(), root, configPath, executor.cloud(t), saved); err != nil {
		t.Fatal(err)
	}
	saved, found, err := LoadEc2Record(root, record.Operation)
	if err != nil || found {
		t.Fatalf("cleanup retained record: %+v %v", saved, err)
	}
}

func TestEc2CleanupPendingAllocation(t *testing.T) {
	for _, found := range []bool{false, true} {
		t.Run(map[bool]string{false: "unresolved", true: "released"}[found], func(t *testing.T) {
			root, cfg := ec2CleanupTestPaths(t)
			rec := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "region", Account: "123", State: Ec2RecordStateActive, EipAllocationPending: true}
			if err := Ec2SaveAttempt(rec, root); err != nil {
				t.Fatal(err)
			}
			dir, err := rec.Directory(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "id_ed25519"), []byte("key"), 0600); err != nil {
				t.Fatal(err)
			}
			addresses := `<Response><addressesSet/></Response>`
			if found {
				addresses = fmt.Sprintf(`<Response><addressesSet><item><allocationId>eipalloc-1</allocationId><tagSet><item><key>mj:managed-by</key><value>mj-ec2</value></item><item><key>mj:operation</key><value>%s</value></item></tagSet></item></addressesSet></Response>`, rec.Operation)
			}
			exec := &spotFixtureExecutor{responses: map[string]string{"describe-instances": `<Response><reservationSet/></Response>`, "describe-addresses": addresses, "release-address": `<Response/>`, "describe-security-groups": `<Response><securityGroupInfo/></Response>`, "describe-key-pairs": `<Response><keySet/></Response>`}}
			err = Ec2CleanupReplacedRecordLocked(t.Context(), root, cfg, exec.cloud(t), rec)
			saved, exists, e := LoadEc2Record(root, rec.Operation)
			if e != nil || (!found && !exists) {
				t.Fatalf("record missing: %v", e)
			}
			if !found {
				if err == nil || !saved.EipAllocationPending {
					t.Fatalf("unresolved: %+v %v", saved, err)
				}
				if _, e := os.Stat(filepath.Join(dir, "id_ed25519")); e != nil {
					t.Fatalf("key lost: %v", e)
				}
				if len(exec.calls) != 2 {
					t.Fatalf("unexpected calls: %v", exec.calls)
				}
			} else if err != nil || exists {
				t.Fatalf("released: %+v %v calls=%v", saved, err, exec.calls)
			}
		})
	}
}

func TestEc2DestroyValidatesBeforeDisarming(t *testing.T) {
	for _, tc := range []struct {
		name            string
		region, profile *string
		account         string
		wantMarked      bool
	}{
		{name: "region", region: ptrEc2Test("wrong")}, {name: "profile", profile: ptrEc2Test("wrong")}, {name: "account", account: "999"}, {name: "cleanup", account: "123", wantMarked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, cfg := ec2CleanupTestPaths(t)
			rec := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "region", Account: "123", State: Ec2RecordStateActive, Spot: true, AutoReplace: true}
			if err := Ec2SaveAttempt(rec, root); err != nil {
				t.Fatal(err)
			}
			exec := &spotFixtureExecutor{responses: map[string]string{"get-caller-identity": `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>` + tc.account + `</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`, "describe-addresses": `<Response><addressesSet/></Response>`, "describe-spot-instance-requests": `<Response><spotInstanceRequestSet/></Response>`, "describe-instances": `<Response><reservationSet/></Response>`, "describe-security-groups": "ERROR:AccessDenied"}}
			err := Ec2Destroy(t.Context(), root, cfg, rec.Operation, func() *Ec2Cloud { c := exec.cloud(t); c.Region, c.AwsProfile = tc.region, tc.profile; return c }())
			if err == nil {
				t.Fatal("expected failure")
			}
			saved, _, e := LoadEc2Record(root, rec.Operation)
			if e != nil || saved.DestroyRequested != tc.wantMarked {
				t.Fatalf("saved=%+v err=%v", saved, e)
			}
		})
	}
}
func ptrEc2Test(s string) *string { return &s }

type replayAddressExecutor struct {
	core.ProcessExecutor
	t                                      *testing.T
	root, operation                        string
	released, failGroup, foreign, retagged bool
	described                              int
}

func (e *replayAddressExecutor) cloud(t *testing.T) *Ec2Cloud {
	return ec2FixtureCloud(t, e, func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		op := r.Form.Get("Action")
		ownerTags := fmt.Sprintf(`<tagSet><item><key>mj:managed-by</key><value>%s</value></item><item><key>mj:operation</key><value>%s</value></item></tagSet>`, ec2Manager, e.operation)
		response := func(body string) (*http.Response, error) { return ec2FixtureResponse(r, 200, body), nil }
		address := func(extra string) string {
			return `<Response><addressesSet><item><allocationId>eipalloc-1</allocationId>` + extra + `</item></addressesSet></Response>`
		}
		switch op {
		case "DescribeInstances":
			return response(`<Response><reservationSet/></Response>`)
		case "DescribeAddresses":
			if r.Form.Get("AllocationId.1") != "" {
				if e.released {
					return ec2FixtureResponse(r, 400, `<Response><Errors><Error><Code>InvalidAllocationID.NotFound</Code></Error></Errors></Response>`), nil
				}
				if e.retagged {
					return response(address(`<tagSet><item><key>mj:managed-by</key><value>other</value></item></tagSet>`))
				}
				if e.foreign {
					return response(address(`<associationId>assoc</associationId><instanceId>i-other</instanceId>` + ownerTags))
				}
				return response(address(ownerTags))
			}
			e.described++
			if e.described == 1 && !e.released {
				return response(address(ownerTags))
			}
			return response(`<Response><addressesSet/></Response>`)
		case "ReleaseAddress":
			saved, ok, err := LoadEc2Record(e.root, e.operation)
			if err != nil || !ok || saved.EipAllocationPending || saved.EipAllocationID == nil || *saved.EipAllocationID != "eipalloc-1" {
				e.t.Fatalf("allocation not saved before release: %+v %v", saved, err)
			}
			e.released = true
			return response(`<Response/>`)
		case "DescribeSecurityGroups":
			if e.failGroup {
				return ec2FixtureResponse(r, 400, `<Response><Errors><Error><Code>AccessDenied</Code></Error></Errors></Response>`), nil
			}
			return response(`<Response><securityGroupInfo/></Response>`)
		case "DescribeKeyPairs":
			return response(`<Response><keySet/></Response>`)
		default:
			t.Fatalf("unexpected AWS action %s", op)
			return nil, nil
		}
	})
}
func TestEc2CleanupSavedAllocationReplayAndAssociation(t *testing.T) {
	for _, tc := range []struct {
		name              string
		foreign, retagged bool
		wantErr           string
	}{
		{name: "replay"},
		{name: "foreign", foreign: true, wantErr: "unexpected instance"},
		{name: "retagged", retagged: true, wantErr: "without expected ownership tags"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, cfg := ec2CleanupTestPaths(t)
			rec := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "region", State: Ec2RecordStateActive, EipAllocationPending: true}
			if err := Ec2SaveAttempt(rec, root); err != nil {
				t.Fatal(err)
			}
			exec := &replayAddressExecutor{t: t, root: root, operation: rec.Operation, failGroup: true, foreign: tc.foreign, retagged: tc.retagged}
			err := Ec2CleanupReplacedRecordLocked(t.Context(), root, cfg, exec.cloud(t), rec)
			if err == nil {
				t.Fatal("expected failure")
			}
			if tc.wantErr != "" {
				if exec.released || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("%s EIP: %v released=%v", tc.name, err, exec.released)
				}
				return
			}
			if !exec.released {
				t.Fatalf("not released: %v", err)
			}
			saved, ok, err := LoadEc2Record(root, rec.Operation)
			if err != nil || !ok || saved.EipAllocationPending || saved.EipAllocationID == nil {
				t.Fatalf("record: %+v %v", saved, err)
			}
			exec.failGroup = false
			if err := Ec2CleanupReplacedRecordLocked(t.Context(), root, cfg, exec.cloud(t), saved); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEc2CleanupListedTerminatedSpotStandbyWithoutPreWrite(t *testing.T) {
	root, cfg := ec2CleanupTestPaths(t)
	op := strings.Repeat("b", 32)
	id := "i-standby-reclaimed"
	spotReq := "sir-standby"
	rec := &Ec2Record{
		Operation:          op,
		Target:             "box",
		Region:             "us-east-1",
		Account:            "123",
		InstanceID:         &id,
		SpotRequestID:      &spotReq,
		State:              Ec2RecordStateActive,
		Spot:               true,
		LaunchAcknowledged: true,
		HostReady:          true,
		InstanceTerminated: false,
	}
	if err := Ec2SaveAttempt(rec, root); err != nil {
		t.Fatal(err)
	}
	dir, err := rec.Directory(root)
	if err != nil {
		t.Fatal(err)
	}
	instances := fmt.Sprintf(
		`<Response><reservationSet><item><instancesSet><item><instanceId>%s</instanceId><instanceState><name>terminated</name></instanceState><tagSet><item><key>mj:managed-by</key><value>%s</value></item><item><key>mj:operation</key><value>%s</value></item></tagSet></item></instancesSet></item></reservationSet></Response>`,
		id, ec2Manager, op,
	)
	exec := &spotFixtureExecutor{responses: map[string]string{
		"describe-instances":            instances,
		"cancel-spot-instance-requests": "ERROR:IncorrectState",
		"describe-addresses":            `<Response><addressesSet/></Response>`,
		"describe-security-groups":      `<Response><securityGroupInfo/></Response>`,
		"describe-key-pairs":            `<Response><keySet/></Response>`,
	}}
	if err := Ec2CleanupReplacedRecordLocked(t.Context(), root, cfg, exec.cloud(t), rec); err != nil {
		t.Fatalf("cleanup of listed terminated standby failed: %v", err)
	}
	for _, call := range exec.calls {
		if strings.Contains(call, "terminate-instances") {
			t.Fatalf("unexpected TerminateInstances on already-terminated standby: %v", exec.calls)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("standby directory survived cleanup: %v", err)
	}
}

func TestEc2CleanupFirstBootDuringCloudCleanup(t *testing.T) {
	root, cfg := ec2CleanupTestPaths(t)
	record := &Ec2Record{Operation: strings.Repeat("b", 32), Target: "box", Region: "region", State: Ec2RecordStateActive, InstanceTerminated: true, DestroyRequested: true}
	if err := record.Save(root); err != nil {
		t.Fatal(err)
	}
	cloud := ec2FixtureCloud(t, core.ProcessExecutor{}, func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		var response string
		switch r.Form.Get("Action") {
		case "DescribeInstances":
			response = "<reservationSet/>"
		case "DescribeAddresses":
			response = "<addressesSet/>"
		case "DescribeSecurityGroups":
			response = "<securityGroupInfo/>"
		case "DescribeKeyPairs":
			if _, err := os.Stat(store.DatabasePath()); !os.IsNotExist(err) {
				t.Fatalf("early proof created store: %v", err)
			}
			fence, locked, err := core.TryAcquireFileLock(core.CurrentDataLayout().DaemonStoreFenceLock())
			if err != nil || !locked {
				t.Fatalf("store fence unavailable during cloud call: %v", err)
			}
			defer fence.Drop()
			writer := store.InstallIsolatedTestWriter()
			t.Cleanup(func() {
				if err := writer.Shutdown(); err != nil {
					t.Error(err)
				}
			})
			if err := store.RecordEc2DestroyRequested(record.Operation, record.Target); err != nil {
				return nil, err
			}
			response = "<keySet/>"
		default:
			t.Fatalf("unexpected AWS action %s", r.Form.Get("Action"))
		}
		return ec2FixtureResponse(r, 200, "<Response>"+response+"</Response>"), nil
	})
	if err := Ec2CleanupDestroyLocked(t.Context(), root, cfg, cloud, record, false); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.IsEc2OperationTerminated(record.Operation); err != nil || !ok {
		t.Fatalf("missing SQLite proof: %v %v", ok, err)
	}
	if _, found, err := LoadEc2Record(root, record.Operation); err != nil || found {
		t.Fatalf("retained record: %v %v", found, err)
	}
}
