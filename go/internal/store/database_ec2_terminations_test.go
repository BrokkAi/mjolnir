package store

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestEc2Termination(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	record := Ec2TerminatedOperationRecord{Operation: "old"}
	if err := RecordEc2Termination(Ec2TerminatedOperationRecord{}); err == nil {
		t.Fatal("accepted missing operation")
	}
	schemaTestMust(t, RecordEc2Termination(record))
	if found, err := IsEc2OperationTerminated(record.Operation); err != nil || found {
		t.Fatalf("missing store: %v, %v", found, err)
	}
	if _, err := os.Stat(DatabasePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected store: %v", err)
	}
	db := schemaTestWriter(t, DatabasePath())
	schemaTestMust(t, db.Close())
	schemaTestMust(t, RecordEc2Termination(record))
	old, found, err := LoadEc2TerminatedOperation(record.Operation)
	schemaTestMust(t, err)
	if !found {
		t.Fatal("missing CLI write")
	}
	_, err = time.Parse(time.RFC3339Nano, old.RecordedAt)
	schemaTestMust(t, err)
	owner := InstallIsolatedTestWriter()
	defer func() { schemaTestMust(t, owner.Shutdown()) }()
	record.InstanceID, record.Region, record.Account, record.TargetName = "i-old", "west", "123", "box"
	schemaTestMust(t, RecordEc2Termination(record))
	schemaTestMust(t, RecordEc2Termination(record))
	for _, bad := range []Ec2TerminatedOperationRecord{{Operation: "old", InstanceID: "other"}, {Operation: "old", Region: "other"}, {Operation: "old", Account: "other"}} {
		if err := RecordEc2Termination(bad); err == nil {
			t.Fatalf("accepted conflict %+v", bad)
		}
	}
	record.RecordedAt = old.RecordedAt
	if got, ok, err := LoadEc2TerminatedOperation(record.Operation); err != nil || !ok || got != record {
		t.Fatalf("got %+v %v %v, want %+v", got, ok, err, record)
	}
	record.Operation = "separate"
	if found, err := IsEc2OperationTerminated(record.Operation); err != nil || found {
		t.Fatalf("unexpected proof %v %v", found, err)
	}
	other, err := open(DatabasePath())
	schemaTestMust(t, err)
	defer other.Close()
	schemaTestMust(t, recordEc2TerminationWith(other, record))
	if got, ok, err := LoadEc2TerminatedOperation(record.Operation); err != nil || !ok || got != record {
		t.Fatalf("cross-connection read %+v %v %v", got, ok, err)
	}
}
