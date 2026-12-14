package store

import (
	"encoding/json"
	"fmt"
	"strings"
)

type KeepS3ManifestFile struct {
	Path       string `json:"path"`
	Size       uint64 `json:"size"`
	MtimeNs    int64  `json:"mtime_ns"`
	CtimeNs    int64  `json:"ctime_ns,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	Inode      uint64 `json:"inode"`
	SHA256     string `json:"sha256"`
	ETag       string `json:"etag,omitempty"`
}

type KeepS3Destination struct {
	Bucket          string  `json:"bucket"`
	Prefix          string  `json:"prefix"`
	Region          string  `json:"region"`
	Account         string  `json:"account,omitempty"`
	AwsProfile      *string `json:"aws_profile,omitempty"`
	IsDefaultBucket bool    `json:"is_default_bucket,omitempty"`
}

type KeepS3Manifest struct {
	PrunePending   bool                 `json:"prune_pending,omitempty"`
	PendingCleanup []KeepS3Destination  `json:"pending_cleanup,omitempty"`
	Files          []KeepS3ManifestFile `json:"files"`
}

type SessionKeepS3Record struct {
	SessionID, Bucket, Prefix, Region, Account string
	AwsProfile                                 *string
	IsDefaultBucket                            bool
	Manifest                                   KeepS3Manifest
	UpdatedAtMs                                int64
}

func LoadSessionKeepS3(sessionID string) (*SessionKeepS3Record, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	var record SessionKeepS3Record
	var manifest string
	found, err := valuesOptional(connection.QueryRow(`SELECT session_id, bucket, prefix, region, account, aws_profile, is_default_bucket, manifest_json, updated_at_ms FROM session_keep_s3 WHERE session_id=?1`, sessionID).Scan(&record.SessionID, &record.Bucket, &record.Prefix, &record.Region, &record.Account, &record.AwsProfile, &record.IsDefaultBucket, &manifest, &record.UpdatedAtMs))
	if err != nil || !found {
		return nil, err
	}
	if err := json.Unmarshal([]byte(manifest), &record.Manifest); err != nil {
		return nil, fmt.Errorf("decode keep S3 manifest: %w", err)
	}
	if record.Manifest.Files == nil {
		record.Manifest.Files = []KeepS3ManifestFile{}
	}
	return &record, nil
}

func SaveSessionKeepS3(record *SessionKeepS3Record) error {
	if record == nil {
		return fmt.Errorf("keep S3 record is nil")
	}
	for _, value := range []string{record.SessionID, record.Bucket, record.Prefix, record.Region} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("keep S3 session ID, bucket, prefix and region must be non-empty")
		}
	}
	if record.IsDefaultBucket && strings.TrimSpace(record.Account) == "" {
		return fmt.Errorf("keep S3 default bucket requires a non-empty account")
	}
	manifest := record.Manifest
	if manifest.Files == nil {
		manifest.Files = []KeepS3ManifestFile{}
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode keep S3 manifest: %w", err)
	}
	_, err = submitDatabaseWrite("save session keep S3", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`INSERT INTO session_keep_s3 (session_id, bucket, prefix, region, account, aws_profile, is_default_bucket, manifest_json, updated_at_ms)
 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)
 ON CONFLICT(session_id) DO UPDATE SET bucket=excluded.bucket, prefix=excluded.prefix, region=excluded.region, account=excluded.account, aws_profile=excluded.aws_profile, is_default_bucket=excluded.is_default_bucket, manifest_json=excluded.manifest_json, updated_at_ms=excluded.updated_at_ms`, record.SessionID, record.Bucket, record.Prefix, record.Region, record.Account, record.AwsProfile, record.IsDefaultBucket, string(encoded), record.UpdatedAtMs)
		return struct{}{}, err
	})
	return err
}

func DeleteSessionKeepS3(sessionID string) error {
	_, err := submitDatabaseWrite("delete session keep S3", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`DELETE FROM session_keep_s3 WHERE session_id=?1`, sessionID)
		return struct{}{}, err
	})
	return err
}
