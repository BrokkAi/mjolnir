package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// An empty HTTP body is not an empty EC2 inventory: accepting it can lose
// cleanup ownership or authorize a second, non-idempotent allocation.
func TestEc2AddressEmptyHTTPInventory(t *testing.T) {
	const valid = `<DescribeAddressesResponse><addressesSet/></DescribeAddressesResponse>`
	for _, tc := range []struct {
		name, invalid string
		cleanup       bool
	}{
		{name: "pre-allocation invalid", invalid: "tag"},
		{name: "pre-allocation valid empty"},
		{name: "cleanup tag lookup invalid", invalid: "tag", cleanup: true},
		{name: "cleanup saved ID lookup invalid", invalid: "id", cleanup: true},
		{name: "cleanup valid empty", cleanup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfg := ""
			if tc.cleanup {
				root, cfg = ec2CleanupTestPaths(t)
			}
			id := "eipalloc-1"
			rec := &Ec2Record{Operation: strings.Repeat("a", 32), Target: "box", Region: "us-east-1", State: Ec2RecordStateActive, ReplacementTombstone: tc.cleanup}
			if tc.cleanup {
				rec.EipAllocationID = &id
			}
			if err := Ec2SaveAttempt(rec, root); err != nil {
				t.Fatal(err)
			}
			var calls []string
			cloud := ec2FixtureCloud(t, nil, func(r *http.Request) (*http.Response, error) {
				if err := r.ParseForm(); err != nil {
					t.Fatal(err)
				}
				action := r.Form.Get("Action")
				calls = append(calls, action)
				switch action {
				case "DescribeInstances":
					return ec2FixtureResponse(r, 200, `<DescribeInstancesResponse><reservationSet/></DescribeInstancesResponse>`), nil
				case "DescribeAddresses":
					byID := r.Form.Get("AllocationId.1") != ""
					if (byID && tc.invalid == "id") || (!byID && tc.invalid == "tag") {
						return ec2FixtureResponse(r, 200, ""), nil
					}
					return ec2FixtureResponse(r, 200, valid), nil
				case "AllocateAddress":
					return ec2FixtureResponse(r, 200, `<AllocateAddressResponse><allocationId>eipalloc-new</allocationId><publicIp>192.0.2.1</publicIp></AllocateAddressResponse>`), nil
				case "DescribeSecurityGroups":
					return ec2FixtureResponse(r, 200, `<DescribeSecurityGroupsResponse><securityGroupInfo/></DescribeSecurityGroupsResponse>`), nil
				case "DescribeKeyPairs":
					return ec2FixtureResponse(r, 200, `<DescribeKeyPairsResponse><keySet/></DescribeKeyPairsResponse>`), nil
				case "ReleaseAddress":
					t.Errorf("unexpected address release")
					return ec2FixtureResponse(r, 200, `<ReleaseAddressResponse/>`), nil
				default:
					t.Fatalf("unexpected action %s", action)
					return nil, nil
				}
			})
			var err error
			if tc.cleanup {
				err = Ec2CleanupReplacedRecordLocked(context.Background(), root, cfg, cloud, rec, true)
			} else {
				_, _, err = Ec2AllocateAddressLocked(cloud, rec, root)
			}
			saved, found, loadErr := LoadEc2Record(root, rec.Operation)
			if loadErr != nil || !found {
				t.Fatalf("record found=%v err=%v", found, loadErr)
			}
			if tc.invalid != "" {
				if err == nil || slices.Contains(calls, "AllocateAddress") || slices.Contains(calls, "ReleaseAddress") || (tc.cleanup && (saved.State != Ec2RecordStateActive || saved.EipAllocationID == nil || *saved.EipAllocationID != id)) {
					t.Fatalf("invalid inventory accepted: err=%v calls=%v record=%+v", err, calls, saved)
				}
			} else if err != nil || (tc.cleanup && saved.State != Ec2RecordStateCleanedUp) || (!tc.cleanup && !slices.Contains(calls, "AllocateAddress")) {
				t.Fatalf("valid empty inventory: err=%v calls=%v record=%+v", err, calls, saved)
			}
		})
	}
}
