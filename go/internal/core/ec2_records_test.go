// Port of the tests in mj-core/src/ec2_records.rs.

package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const ec2RecordsOperation = "0123456789abcdef0123456789abcdef"

func ec2RecordsSSH(args ...string) *SshTarget {
	return &SshTarget{Destination: "ubuntu@203.0.113.9", SSHArgs: append([]string{}, args...)}
}

func ec2RecordsPodman(args ...string) *TargetsTargetLocator {
	return &TargetsTargetLocator{Kind: TargetsTargetLocatorSshPodman, SSH: ec2RecordsSSH(args...), ContainerID: "c1"}
}

func ec2WriteRecord(t *testing.T, root, directory, body string) string {
	t.Helper()
	path := filepath.Join(root, directory)
	if err := os.MkdirAll(path, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "resources.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(path, "id_ed25519")
}

func ec2Record(t *testing.T, operation string, state, instance *string) string {
	t.Helper()
	value := map[string]any{
		"operation": operation, "target": "box", "region": "eu-west-1",
		"account": "123", "aws_profile": "team",
	}
	if state != nil {
		value["state"] = *state
	}
	if instance != nil {
		value["instance_id"] = *instance
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func ec2Ptr(value string) *string { return &value }

func TestAwsEc2LocatorNamesItsOwnInstanceWithoutReadingRecords(t *testing.T) {
	locator := &TargetsTargetLocator{
		Kind: TargetsTargetLocatorAwsEc2, Profile: "", Region: "us-west-2", InstanceID: "i-own",
		SSH: ec2RecordsSSH(), Workspace: "/w",
	}
	found, ok := LookupEc2HostForLocatorIn(locator, "/nonexistent")
	if !ok || !reflect.DeepEqual(found, Ec2InstanceRef{InstanceID: "i-own", Region: "us-west-2", Account: nil, AwsProfile: nil}) {
		t.Fatalf("%+v %v", found, ok)
	}
}

func TestContainerAndBareTargetsResolveThroughTheManagedIdentityKey(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ec2")
	key := ec2WriteRecord(t, root, ec2RecordsOperation, ec2Record(t, ec2RecordsOperation, ec2Ptr("active"), ec2Ptr("i-1")))
	expected := Ec2InstanceRef{InstanceID: "i-1", Region: "eu-west-1", Account: ec2Ptr("123"), AwsProfile: ec2Ptr("team")}
	for _, locator := range []*TargetsTargetLocator{
		ec2RecordsPodman("-i", key),
		ec2RecordsPodman("-i" + key),
		{Kind: TargetsTargetLocatorSshNitro, SSH: ec2RecordsSSH("-o", "IdentitiesOnly=yes", "-i", key), ContainerID: "vm"},
		{Kind: TargetsTargetLocatorSshBare, SSH: ec2RecordsSSH("-i", key), Workspace: "/w"},
		{Kind: TargetsTargetLocatorSshHostBare, SSH: ec2RecordsSSH("-i", key), DataRoot: "/old"},
	} {
		found, ok := LookupEc2HostForLocatorIn(locator, root)
		if !ok || !reflect.DeepEqual(found, expected) {
			t.Fatalf("%+v: %+v %v", locator, found, ok)
		}
	}
}

func TestRecordsThatDoNotProveALiveInstanceAreIgnored(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ec2")
	other := "fedcba9876543210fedcba9876543210"
	lookup := func(key string) (Ec2InstanceRef, bool) {
		return LookupEc2HostForLocatorIn(ec2RecordsPodman("-i", key), root)
	}

	cleaned := ec2WriteRecord(t, root, ec2RecordsOperation, ec2Record(t, ec2RecordsOperation, ec2Ptr("cleaned_up"), ec2Ptr("i-1")))
	if found, ok := lookup(cleaned); ok {
		t.Fatalf("cleaned-up record: %+v", found)
	}

	preparing := ec2WriteRecord(t, root, other, ec2Record(t, other, ec2Ptr("preparing"), ec2Ptr("i-2")))
	if found, ok := lookup(preparing); ok {
		t.Fatalf("preparing record: %+v", found)
	}

	renamed := ec2WriteRecord(t, root, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ec2Record(t, ec2RecordsOperation, nil, ec2Ptr("i-3")))
	if found, ok := lookup(renamed); ok {
		t.Fatalf("operation does not match directory: %+v", found)
	}

	noInstance := ec2WriteRecord(t, root, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ec2Record(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", nil, nil))
	if found, ok := lookup(noInstance); ok {
		t.Fatalf("record without an instance: %+v", found)
	}

	legacy := ec2WriteRecord(t, root, "cccccccccccccccccccccccccccccccc", ec2Record(t, "cccccccccccccccccccccccccccccccc", nil, ec2Ptr("i-4")))
	if found, ok := lookup(legacy); !ok || found.InstanceID != "i-4" {
		t.Fatalf("legacy record without a state is active: %+v %v", found, ok)
	}
}

func TestEc2IdentityFindsConfirmedTerminatedRecords(t *testing.T) {
	for _, state := range []string{"active", "cleaned_up"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			body := `{"operation":"` + ec2RecordsOperation + `","region":"eu-west-1","instance_id":"i-1","instance_terminated":true,"state":"` + state + `"}`
			key := ec2WriteRecord(t, root, ec2RecordsOperation, body)
			ref, ok := LookupEc2HostForIdentity(key, root)
			if !ok || !ref.ConfirmedTerminated || ref.InstanceID != "i-1" {
				t.Fatalf("confirmed record: %+v, found %v", ref, ok)
			}
		})
	}
}

func TestIdentityKeysOutsideTheRecordsRootNeverNameARecord(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "ec2")
	key := ec2WriteRecord(t, root, ec2RecordsOperation, ec2Record(t, ec2RecordsOperation, ec2Ptr("active"), ec2Ptr("i-1")))
	lookup := func(key string) bool {
		_, ok := LookupEc2HostForLocatorIn(ec2RecordsPodman("-i", key), root)
		return ok
	}
	if !lookup(key) {
		t.Fatal("the managed key names no record")
	}

	// A different key name in a real record directory.
	if lookup(filepath.Join(filepath.Dir(key), "id_rsa")) {
		t.Fatal("id_rsa names a record")
	}
	// Traversal that lexically lands on a record directory.
	traversal := root + "/../ec2/" + ec2RecordsOperation + "/id_ed25519"
	if lookup(traversal) {
		t.Fatal("a traversal names a record")
	}
	// A copy of the record under an unrelated directory.
	elsewhere := ec2WriteRecord(t, dir, "unrelated", ec2Record(t, "unrelated", ec2Ptr("active"), ec2Ptr("i-9")))
	if lookup(elsewhere) {
		t.Fatal("a record outside the root names a record")
	}
	// One level too deep.
	deep := ec2WriteRecord(t, filepath.Join(root, "nested"), ec2RecordsOperation, ec2Record(t, ec2RecordsOperation, ec2Ptr("active"), ec2Ptr("i-8")))
	if lookup(deep) {
		t.Fatal("a nested record names a record")
	}
}

// No Rust counterpart: serde's derived StoredRecord refuses a known field
// given twice but skips a repeated unknown member, and Path::parent of a key
// written `<op>/id_ed25519/.` is still `<op>`.
func TestRecordDecodingRefusesDuplicateFieldsAndFindsTheRecordBesideAKeyWithTrailingDot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ec2")
	good := ec2Record(t, ec2RecordsOperation, ec2Ptr("active"), ec2Ptr("i-1"))
	key := ec2WriteRecord(t, root, ec2RecordsOperation, good)
	lookup := func(key string) bool {
		_, ok := LookupEc2HostForLocatorIn(ec2RecordsPodman("-i", key), root)
		return ok
	}
	if !lookup(key + "/.") {
		t.Fatal("a key written with a trailing `.` names the record beside it")
	}
	const prefix = `{"operation":"` + ec2RecordsOperation + `","region":"eu-west-1","instance_id":"i-1"`
	for name, body := range map[string]string{
		"state twice":       prefix + `,"state":"cleaned_up","state":"active"}`,
		"instance_id twice": prefix + `,"instance_id":"i-2"}`,
		"operation twice":   prefix + `,"operation":"` + ec2RecordsOperation + `"}`,
	} {
		if err := os.WriteFile(filepath.Join(filepath.Dir(key), "resources.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if lookup(key) {
			t.Errorf("%s: a record with a repeated field was accepted", name)
		}
	}
	unknownTwice := prefix + `,"target":"a","target":"b"}`
	if err := os.WriteFile(filepath.Join(filepath.Dir(key), "resources.json"), []byte(unknownTwice), 0o644); err != nil {
		t.Fatal(err)
	}
	if !lookup(key) {
		t.Error("a repeated unknown member is ignored by serde")
	}
}

func TestLookupEc2CheckedRejectsInvalidManagedRecord(t *testing.T) {
	root := t.TempDir()
	key := filepath.Join(root, ec2RecordsOperation, "id_ed25519")
	if _, ok, err := LookupEc2HostForIdentityChecked(key, root); err == nil || ok {
		t.Fatalf("missing: %v %v", ok, err)
	}
	ec2WriteRecord(t, root, ec2RecordsOperation, "invalid json")
	if _, ok, err := LookupEc2HostForLocatorCheckedIn(ec2RecordsPodman("-i", key), root); err == nil || ok {
		t.Fatalf("corrupt: %v %v", ok, err)
	}
	if _, ok, err := LookupEc2HostForIdentityChecked(filepath.Join(root, "other-key"), root); err != nil || ok {
		t.Fatalf("unmanaged: %v %v", ok, err)
	}
}
