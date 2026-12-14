package store

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestSessionKeepS3Schema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	db := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), 201, 193)
	owner := session("keep-upgrade", "project")
	schemaTestMust(t, SaveSessionTo(path, &owner))
	schemaTestExec(t, db, "DROP TABLE session_keep_s3")
	db.Close()
	stampSchemaVersion(t, path, 200)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), 201, 193)
	if got := schemaTestInt(t, db, "SELECT count(*) FROM sessions WHERE session_id=?", owner.ID); got != 1 {
		t.Fatalf("existing session count = %d", got)
	}
	if got := schemaTestInt(t, db, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='session_keep_s3'"); got != 1 {
		t.Fatalf("table count = %d", got)
	}
}

func TestSessionKeepS3Persistence(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_KEEP_S3", "keep-s3", "TestSessionKeepS3Persistence") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	owner := session("keep-owner", "project")
	schemaTestMust(t, SaveSession(&owner))
	got, err := LoadSessionKeepS3(owner.ID)
	if err != nil || got != nil {
		t.Fatalf("missing: %+v %v", got, err)
	}
	record := SessionKeepS3Record{SessionID: owner.ID, Bucket: "bucket", Prefix: "prefix", Region: "region", Account: "account", UpdatedAtMs: 1}
	schemaTestMust(t, SaveSessionKeepS3(&record))
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || got == nil || got.Manifest.Files == nil || len(got.Manifest.Files) != 0 || got.AwsProfile != nil || got.IsDefaultBucket {
		t.Fatalf("insert: %+v %v", got, err)
	}
	profile := "profile"
	record.AwsProfile = &profile
	record.IsDefaultBucket = true
	record.UpdatedAtMs = 2
	record.Manifest.PrunePending = true
	record.Manifest.PendingCleanup = []KeepS3Destination{{Bucket: "previous", Prefix: "prefix/", Region: "region", AwsProfile: &profile}}
	record.Manifest.Files = []KeepS3ManifestFile{{Path: "a", Size: 42, MtimeNs: 7, Inode: 9, SHA256: "sha", ETag: "etag"}}
	schemaTestMust(t, SaveSessionKeepS3(&record))
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || !reflect.DeepEqual(got, &record) {
		t.Fatalf("update: %+v %v", got, err)
	}
	schemaTestMust(t, DeleteSessionKeepS3(owner.ID))
	schemaTestMust(t, DeleteSessionKeepS3(owner.ID))
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || got != nil {
		t.Fatalf("deleted: %+v %v", got, err)
	}
	schemaTestMust(t, SaveSessionKeepS3(&record))
	_, err = submitDatabaseWrite("delete keep owner", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DELETE FROM sessions WHERE session_id=?", owner.ID)
		return struct{}{}, err
	})
	schemaTestMust(t, err)
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || got != nil {
		t.Fatalf("cascade: %+v %v", got, err)
	}
	for _, bad := range []*SessionKeepS3Record{nil, {}, {SessionID: owner.ID, Bucket: "bucket", Prefix: "prefix", Region: "region", IsDefaultBucket: true}} {
		if err := SaveSessionKeepS3(bad); err == nil {
			t.Fatalf("accepted invalid record: %+v", bad)
		}
	}
	customNoAccount := SessionKeepS3Record{SessionID: owner.ID, Bucket: "custom", Prefix: "prefix", Region: "region", UpdatedAtMs: 3}
	schemaTestMust(t, SaveSession(&owner))
	schemaTestMust(t, SaveSessionKeepS3(&customNoAccount))
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || got == nil || got.Account != "" || got.Bucket != "custom" || got.Manifest.Files == nil {
		t.Fatalf("custom without account: %+v %v", got, err)
	}
}
