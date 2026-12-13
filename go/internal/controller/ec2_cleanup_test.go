package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEc2CleanupReplacedRecordRetainsTombstoneOnCloudFailure(t *testing.T) {
	root := t.TempDir()
	record := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "us-east-1", Account: "123", State: Ec2RecordStateActive}
	if err := Ec2SaveAttempt(record, root); err != nil {
		t.Fatal(err)
	}
	executor := &spotFixtureExecutor{responses: map[string]string{
		"describe-instances":       `{"Reservations":[]}`,
		"describe-addresses":       `{"Addresses":[]}`,
		"describe-security-groups": "ERROR:AccessDenied",
	}}
	if err := Ec2CleanupReplacedRecordLocked(context.Background(), root, "", NewEc2Cloud(nil, nil, executor), record, true); err == nil {
		t.Fatal("cloud failure was ignored")
	}
	saved, _, err := LoadEc2Record(root, record.Operation)
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || !saved.ReplacementTombstone || saved.State != Ec2RecordStateActive {
		t.Fatalf("partial cleanup lost active tombstone: %+v", saved)
	}
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte("version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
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
			root := t.TempDir()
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
				addresses = `{"Addresses":[{"AllocationId":"eipalloc-1"}]}`
			}
			exec := &spotFixtureExecutor{responses: map[string]string{"describe-instances": `{"Reservations":[]}`, "describe-addresses": addresses, "release-address": `{}`, "describe-security-groups": `{"SecurityGroups":[]}`, "describe-key-pairs": `{"KeyPairs":[]}`}}
			cfg := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(cfg, []byte("version = 1\n"), 0600); err != nil {
				t.Fatal(err)
			}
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
			root := t.TempDir()
			rec := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "region", Account: "123", State: Ec2RecordStateActive, Spot: true, AutoReplace: true}
			if err := Ec2SaveAttempt(rec, root); err != nil {
				t.Fatal(err)
			}
			exec := &spotFixtureExecutor{responses: map[string]string{"get-caller-identity": `{"Account":"` + tc.account + `"}`, "describe-addresses": `{"Addresses":[]}`, "describe-security-groups": "ERROR:AccessDenied"}}
			err := Ec2Destroy(t.Context(), root, "", rec.Operation, NewEc2Cloud(tc.region, tc.profile, exec))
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
