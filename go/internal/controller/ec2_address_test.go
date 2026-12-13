package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type ec2AddressExecutor struct {
	core.ProcessExecutor
	t               *testing.T
	root, operation string
	inventory       string
	allocationError string
	calls           []string
}

func (e *ec2AddressExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	op := ""
	for _, v := range cmd.Args {
		if v == "describe-addresses" || v == "allocate-address" {
			op = v
			break
		}
	}
	e.calls = append(e.calls, op)
	if op == "allocate-address" && cmd.Env["AWS_MAX_ATTEMPTS"] != "1" {
		e.t.Fatal("allocation can retry")
	}
	if op == "describe-addresses" {
		if _, ok := cmd.Env["AWS_MAX_ATTEMPTS"]; ok {
			e.t.Fatal("inventory retry overridden")
		}
	}
	if op == "describe-addresses" {
		return core.CommandOutput{Stdout: []byte(e.inventory)}, nil
	}
	if op == "allocate-address" {
		if e.allocationError == "transport" {
			return core.CommandOutput{}, fmt.Errorf("network failed")
		}
		if e.allocationError != "" {
			return core.CommandOutput{Status: 1, Stderr: []byte("An error occurred (" + e.allocationError + ") when calling Test: denied")}, nil
		}
		body, err := os.ReadFile(filepath.Join(e.root, e.operation, "resources.json"))
		if err != nil {
			e.t.Fatal(err)
		}
		var r Ec2Record
		if err := json.Unmarshal(body, &r); err != nil || !r.EipAllocationPending {
			e.t.Fatalf("pending not persisted before allocation: %+v %v", r, err)
		}
		return core.CommandOutput{Stdout: []byte(`{"AllocationId":"eipalloc-1","PublicIp":"192.0.2.1"}`)}, nil
	}
	e.t.Fatalf("unexpected command: %+v", cmd)
	return core.CommandOutput{}, nil
}
func TestEc2AddressAllocationReconcilesPendingAndSavedID(t *testing.T) {
	root := t.TempDir()
	record := Ec2Record{Operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Target: "box", Region: "us-east-1", Account: "123", State: Ec2RecordStateActive}
	if err := Ec2SaveAttempt(&record, root); err != nil {
		t.Fatal(err)
	}
	executor := &ec2AddressExecutor{t: t, root: root, operation: record.Operation, inventory: `{"Addresses":[]}`}
	cloud := NewEc2Cloud(nil, nil, executor)
	allocation, ip, err := Ec2AllocateAddressLocked(cloud, &record, root)
	if err != nil || allocation != "eipalloc-1" || ip != "192.0.2.1" || record.EipAllocationPending {
		t.Fatalf("allocation %s %s %+v %v", allocation, ip, record, err)
	}
	executor.calls = nil
	record.EipAllocationPending = true
	record.EipAllocationID = nil
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err == nil || slices.Contains(executor.calls, "allocate-address") {
		t.Fatalf("uncertain allocation retried: %v %v", executor.calls, err)
	}
	id := "eipalloc-1"
	record.EipAllocationID = &id
	record.PublicIP = nil
	executor.calls = nil
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err == nil || slices.Contains(executor.calls, "allocate-address") {
		t.Fatalf("saved allocation replaced: %v %v", executor.calls, err)
	}
	ipSaved := "192.0.2.1"
	record.PublicIP = &ipSaved
	executor.calls = nil
	if got, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err != nil || got != id || slices.Contains(executor.calls, "allocate-address") {
		t.Fatalf("saved identity: %s %v %v", got, executor.calls, err)
	}
	executor.inventory = `{"Addresses":[{"AllocationId":"eipalloc-other","PublicIp":"192.0.2.2"}]}`
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err == nil || *record.EipAllocationID != id {
		t.Fatalf("accepted a different allocation: %+v %v", record, err)
	}
	executor.inventory = `{"Addresses":[{"AllocationId":"eipalloc-1","PublicIp":"192.0.2.1","Tags":[{"Key":"mj:managed-by","Value":"mj-ec2"},{"Key":"mj:operation","Value":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}]}`
	executor.calls = nil
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err != nil || slices.Contains(executor.calls, "allocate-address") || record.EipAllocationPending {
		t.Fatalf("saved allocation not recovered: %v %v", executor.calls, err)
	}
}

func TestEc2AddressAllocationFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		code                      string
		pending, postLaunch, auth bool
	}{{"AddressLimitExceeded", false, true, false}, {"ExpiredToken", false, false, true}, {"InternalError", true, false, false}, {"transport", true, false, false}} {
		t.Run(tc.code, func(t *testing.T) {
			root := t.TempDir()
			rec := Ec2Record{Operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Target: "box", Region: "region", State: Ec2RecordStateActive}
			if err := Ec2SaveAttempt(&rec, root); err != nil {
				t.Fatal(err)
			}
			e := &ec2AddressExecutor{t: t, root: root, operation: rec.Operation, inventory: `{"Addresses":[]}`, allocationError: tc.code}
			_, _, err := Ec2AllocateAddressLocked(NewEc2Cloud(nil, nil, e), &rec, root)
			saved, _, loadErr := LoadEc2Record(root, rec.Operation)
			_, auth := IsEc2AuthError(err)
			if err == nil || loadErr != nil || saved.EipAllocationPending != tc.pending || errors.Is(err, ErrEc2ProvisionPostLaunch) != tc.postLaunch || auth != tc.auth {
				t.Fatalf("record=%+v err=%v load=%v auth=%v", saved, err, loadErr, auth)
			}
		})
	}
}

func TestEc2AddressSavedIdentityOwnershipAndAssociation(t *testing.T) {
	for _, tc := range []struct {
		name, manager, operation, association, instance string
		expected                                        *string
		accepted                                        bool
	}{
		{name: "missing manager", operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, {name: "wrong operation", manager: "mj-ec2", operation: "other"},
		{name: "foreign instance", manager: "mj-ec2", operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", association: "assoc", instance: "i-other", expected: ptrEc2Test("i-1")},
		{name: "no instance", manager: "mj-ec2", operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", association: "assoc", instance: "i-other"},
		{name: "matching instance", manager: "mj-ec2", operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", association: "assoc", instance: "i-1", expected: ptrEc2Test("i-1"), accepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			id, oldIP := "eipalloc-1", "192.0.2.2"
			rec := Ec2Record{Operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Target: "box", Region: "region", State: Ec2RecordStateActive, EipAllocationID: &id, PublicIP: &oldIP, InstanceID: tc.expected}
			if err := Ec2SaveAttempt(&rec, root); err != nil {
				t.Fatal(err)
			}
			inventory := fmt.Sprintf(`{"Addresses":[{"AllocationId":"eipalloc-1","PublicIp":"192.0.2.1","AssociationId":%q,"InstanceId":%q,"Tags":[{"Key":"mj:managed-by","Value":%q},{"Key":"mj:operation","Value":%q}]}]}`, tc.association, tc.instance, tc.manager, tc.operation)
			e := &ec2AddressExecutor{t: t, root: root, operation: rec.Operation, inventory: inventory}
			_, _, err := Ec2AllocateAddressLocked(NewEc2Cloud(nil, nil, e), &rec, root)
			if (err == nil) != tc.accepted || slices.Contains(e.calls, "allocate-address") {
				t.Fatalf("error %v calls %v", err, e.calls)
			}
			saved, _, err := LoadEc2Record(root, rec.Operation)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.accepted && (saved.PublicIP == nil || *saved.PublicIP != oldIP) {
				t.Fatalf("adopted address: %+v", saved)
			}
		})
	}
}
