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
