package controller

import (
	"encoding/json"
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
	if op == "describe-addresses" {
		return core.CommandOutput{Stdout: []byte(e.inventory)}, nil
	}
	if op == "allocate-address" {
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
	executor.calls = nil
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err == nil || slices.Contains(executor.calls, "allocate-address") {
		t.Fatalf("saved allocation replaced: %v %v", executor.calls, err)
	}
	executor.inventory = `{"Addresses":[{"AllocationId":"eipalloc-other","PublicIp":"192.0.2.2"}]}`
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err == nil || *record.EipAllocationID != id {
		t.Fatalf("accepted a different allocation: %+v %v", record, err)
	}
	executor.inventory = `{"Addresses":[{"AllocationId":"eipalloc-1","PublicIp":"192.0.2.1"}]}`
	executor.calls = nil
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err != nil || slices.Contains(executor.calls, "allocate-address") || record.EipAllocationPending {
		t.Fatalf("saved allocation not recovered: %v %v", executor.calls, err)
	}
}
