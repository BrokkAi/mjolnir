package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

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

func (e *ec2AddressExecutor) cloud() *Ec2Cloud {
	return ec2FixtureCloud(e.t, e, func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			e.t.Fatal(err)
		}
		op := r.Form.Get("Action")
		e.calls = append(e.calls, op)
		if r.Header.Get("Authorization") == "" {
			e.t.Fatal("unsigned AWS request")
		}
		switch op {
		case "DescribeAddresses":
			return ec2FixtureResponse(r, 200, `<DescribeAddressesResponse><addressesSet>`+e.inventory+`</addressesSet></DescribeAddressesResponse>`), nil
		case "AllocateAddress":
			body, err := os.ReadFile(filepath.Join(e.root, e.operation, "resources.json"))
			if err != nil {
				e.t.Fatal(err)
			}
			var rec Ec2Record
			if err := json.Unmarshal(body, &rec); err != nil || !rec.EipAllocationPending {
				e.t.Fatalf("pending not persisted before allocation: %+v %v", rec, err)
			}
			if e.allocationError == "transport" {
				return nil, fmt.Errorf("network failed")
			}
			if e.allocationError != "" {
				return ec2FixtureResponse(r, 400, `<Response><Errors><Error><Code>`+e.allocationError+`</Code><Message>denied</Message></Error></Errors></Response>`), nil
			}
			return ec2FixtureResponse(r, 200, `<AllocateAddressResponse><allocationId>eipalloc-1</allocationId><publicIp>192.0.2.1</publicIp></AllocateAddressResponse>`), nil
		default:
			e.t.Fatalf("unexpected AWS action %s", op)
			return nil, nil
		}
	})
}
func TestEc2AddressAllocationReconcilesPendingAndSavedID(t *testing.T) {
	root := t.TempDir()
	record := Ec2Record{Operation: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Target: "box", Region: "us-east-1", Account: "123", State: Ec2RecordStateActive}
	if err := Ec2SaveAttempt(&record, root); err != nil {
		t.Fatal(err)
	}
	executor := &ec2AddressExecutor{t: t, root: root, operation: record.Operation, inventory: ``}
	cloud := executor.cloud()
	allocation, ip, err := Ec2AllocateAddressLocked(cloud, &record, root)
	if err != nil || allocation != "eipalloc-1" || ip != "192.0.2.1" || record.EipAllocationPending {
		t.Fatalf("allocation %s %s %+v %v", allocation, ip, record, err)
	}
	executor.calls = nil
	record.EipAllocationPending = true
	record.EipAllocationID = nil
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err == nil || slices.Contains(executor.calls, "AllocateAddress") {
		t.Fatalf("uncertain allocation retried: %v %v", executor.calls, err)
	}
	id := "eipalloc-1"
	record.EipAllocationID = &id
	record.PublicIP = nil
	executor.calls = nil
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err == nil || slices.Contains(executor.calls, "AllocateAddress") {
		t.Fatalf("saved allocation replaced: %v %v", executor.calls, err)
	}
	ipSaved := "192.0.2.1"
	record.PublicIP = &ipSaved
	executor.calls = nil
	if got, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err != nil || got != id || slices.Contains(executor.calls, "AllocateAddress") {
		t.Fatalf("saved identity: %s %v %v", got, executor.calls, err)
	}
	executor.inventory = `<item><allocationId>eipalloc-other</allocationId><publicIp>192.0.2.2</publicIp></item>`
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err == nil || *record.EipAllocationID != id {
		t.Fatalf("accepted a different allocation: %+v %v", record, err)
	}
	executor.inventory = `<item><allocationId>eipalloc-1</allocationId><publicIp>192.0.2.1</publicIp><tagSet><item><key>mj:managed-by</key><value>mj-ec2</value></item><item><key>mj:operation</key><value>aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa</value></item></tagSet></item>`
	executor.calls = nil
	if _, _, err := Ec2AllocateAddressLocked(cloud, &record, root); err != nil || slices.Contains(executor.calls, "AllocateAddress") || record.EipAllocationPending {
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
			e := &ec2AddressExecutor{t: t, root: root, operation: rec.Operation, inventory: ``, allocationError: tc.code}
			_, _, err := Ec2AllocateAddressLocked(e.cloud(), &rec, root)
			if count := len(e.calls) - 1; count != 1 {
				t.Fatalf("allocation requests = %d, calls %v", count, e.calls)
			}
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
			inventory := fmt.Sprintf(`<item><allocationId>eipalloc-1</allocationId><publicIp>192.0.2.1</publicIp><associationId>%s</associationId><instanceId>%s</instanceId><tagSet><item><key>mj:managed-by</key><value>%s</value></item><item><key>mj:operation</key><value>%s</value></item></tagSet></item>`, tc.association, tc.instance, tc.manager, tc.operation)
			e := &ec2AddressExecutor{t: t, root: root, operation: rec.Operation, inventory: inventory}
			_, _, err := Ec2AllocateAddressLocked(e.cloud(), &rec, root)
			if (err == nil) != tc.accepted || slices.Contains(e.calls, "AllocateAddress") {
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
