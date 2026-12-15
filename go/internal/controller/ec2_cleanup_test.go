package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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

func TestEc2CleanupReplacedRecordRetainsTombstoneOnCloudFailure(t *testing.T) {
	root, configPath := ec2CleanupTestPaths(t)
	record := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "us-east-1", Account: "123", State: Ec2RecordStateActive}
	if err := Ec2SaveAttempt(record, root); err != nil {
		t.Fatal(err)
	}
	executor := &spotFixtureExecutor{responses: map[string]string{
		"describe-instances":       `{"Reservations":[]}`,
		"describe-addresses":       `{"Addresses":[]}`,
		"describe-security-groups": "ERROR:AccessDenied",
	}}
	if err := Ec2CleanupReplacedRecordLocked(context.Background(), root, configPath, NewEc2Cloud(nil, nil, executor), record, true); err == nil {
		t.Fatal("cloud failure was ignored")
	}
	saved, _, err := LoadEc2Record(root, record.Operation)
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || !saved.ReplacementTombstone || saved.State != Ec2RecordStateActive {
		t.Fatalf("partial cleanup lost active tombstone: %+v", saved)
	}
	executor.responses["describe-security-groups"] = `{"SecurityGroups":[]}`
	executor.responses["describe-key-pairs"] = `{"KeyPairs":[]}`
	if err := Ec2CleanupReplacedRecordLocked(context.Background(), root, configPath, NewEc2Cloud(nil, nil, executor), saved, true); err != nil {
		t.Fatal(err)
	}
	saved, found, err := LoadEc2Record(root, record.Operation)
	if err != nil || !found || !saved.ReplacementTombstone || saved.State != Ec2RecordStateCleanedUp {
		t.Fatalf("cleanup lost tombstone: %+v %v", saved, err)
	}
}

func TestEc2CleanupPendingAllocation(t *testing.T) {
	for _, found := range []bool{false, true} {
		t.Run(map[bool]string{false: "unresolved", true: "released"}[found], func(t *testing.T) {
			root, cfg := ec2CleanupTestPaths(t)
			rec := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "region", Account: "123", State: Ec2RecordStateActive, EipAllocationPending: true, ReplacementTombstone: true}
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
			addresses := `{"Addresses":[]}`
			if found {
				addresses = fmt.Sprintf(`{"Addresses":[{"AllocationId":"eipalloc-1","Tags":[{"Key":"mj:managed-by","Value":"mj-ec2"},{"Key":"mj:operation","Value":%q}]}]}`, rec.Operation)
			}
			exec := &spotFixtureExecutor{responses: map[string]string{"describe-instances": `{"Reservations":[]}`, "describe-addresses": addresses, "release-address": `{}`, "describe-security-groups": `{"SecurityGroups":[]}`, "describe-key-pairs": `{"KeyPairs":[]}`}}
			err = Ec2CleanupReplacedRecordLocked(t.Context(), root, cfg, NewEc2Cloud(nil, nil, exec), rec, true)
			saved, exists, e := LoadEc2Record(root, rec.Operation)
			if e != nil || !exists {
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
			} else if err != nil || saved.EipAllocationPending || saved.State != Ec2RecordStateCleanedUp {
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
			exec := &spotFixtureExecutor{responses: map[string]string{"get-caller-identity": `{"Account":"` + tc.account + `"}`, "describe-addresses": `{"Addresses":[]}`, "describe-security-groups": "ERROR:AccessDenied"}}
			err := Ec2Destroy(t.Context(), root, cfg, rec.Operation, NewEc2Cloud(tc.region, tc.profile, exec))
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

func (e *replayAddressExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	args := strings.Join(cmd.Args, " ")
	result := func(s string) (core.CommandOutput, error) { return core.CommandOutput{Stdout: []byte(s)}, nil }
	ownerTags := fmt.Sprintf(`"Tags":[{"Key":"mj:managed-by","Value":"%s"},{"Key":"mj:operation","Value":"%s"}]`, ec2Manager, e.operation)
	switch {
	case strings.Contains(args, "describe-instances"):
		return result(`{"Reservations":[]}`)
	case strings.Contains(args, "describe-addresses"):
		if strings.Contains(args, "AllocationIds") {
			if e.released {
				return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (InvalidAllocationID.NotFound) when calling Test: gone")}, nil
			}
			if e.retagged {
				return result(`{"Addresses":[{"AllocationId":"eipalloc-1","Tags":[{"Key":"mj:managed-by","Value":"other"}]}]}`)
			}
			if e.foreign {
				return result(`{"Addresses":[{"AllocationId":"eipalloc-1","AssociationId":"assoc","InstanceId":"i-other",` + ownerTags + `}]}`)
			}
			return result(`{"Addresses":[{"AllocationId":"eipalloc-1",` + ownerTags + `}]}`)
		}
		e.described++
		if e.described == 1 && !e.released {
			return result(`{"Addresses":[{"AllocationId":"eipalloc-1",` + ownerTags + `}]}`)
		}
		return result(`{"Addresses":[]}`)
	case strings.Contains(args, "release-address"):
		saved, ok, err := LoadEc2Record(e.root, e.operation)
		if err != nil || !ok || saved.EipAllocationPending || saved.EipAllocationID == nil || *saved.EipAllocationID != "eipalloc-1" {
			e.t.Fatalf("allocation not saved before release: %+v %v", saved, err)
		}
		e.released = true
		return result(`{}`)
	case strings.Contains(args, "describe-security-groups"):
		if e.failGroup {
			return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (AccessDenied) when calling Test: denied")}, nil
		}
		return result(`{"SecurityGroups":[]}`)
	case strings.Contains(args, "describe-key-pairs"):
		return result(`{"KeyPairs":[]}`)
	}
	return core.CommandOutput{}, fmt.Errorf("unexpected AWS command %s", args)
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
			rec := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "region", State: Ec2RecordStateActive, ReplacementTombstone: true, EipAllocationPending: true}
			if err := Ec2SaveAttempt(rec, root); err != nil {
				t.Fatal(err)
			}
			exec := &replayAddressExecutor{t: t, root: root, operation: rec.Operation, failGroup: true, foreign: tc.foreign, retagged: tc.retagged}
			err := Ec2CleanupReplacedRecordLocked(t.Context(), root, cfg, NewEc2Cloud(nil, nil, exec), rec, true)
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
			if err := Ec2CleanupReplacedRecordLocked(t.Context(), root, cfg, NewEc2Cloud(nil, nil, exec), saved, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}
