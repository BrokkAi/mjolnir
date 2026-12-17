package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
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
	Retired        bool                 `json:"retired,omitempty"`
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
	found, err := valuesOptional(connection.QueryRow(`SELECT session_id, bucket, prefix, region, account, aws_profile, is_default_bucket, manifest_json, updated_at_ms FROM session_keep_s3 WHERE session_id=$1`, sessionID).Scan(&record.SessionID, &record.Bucket, &record.Prefix, &record.Region, &record.Account, &record.AwsProfile, &record.IsDefaultBucket, &manifest, &record.UpdatedAtMs))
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
 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
 ON CONFLICT(session_id) DO UPDATE SET bucket=excluded.bucket, prefix=excluded.prefix, region=excluded.region, account=excluded.account, aws_profile=excluded.aws_profile, is_default_bucket=excluded.is_default_bucket, manifest_json=excluded.manifest_json, updated_at_ms=excluded.updated_at_ms`, record.SessionID, record.Bucket, record.Prefix, record.Region, record.Account, record.AwsProfile, record.IsDefaultBucket, string(encoded), record.UpdatedAtMs)
		return struct{}{}, err
	})
	return err
}

func DeleteSessionKeepS3(sessionID string) error {
	_, err := submitDatabaseWrite("delete session keep S3", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`DELETE FROM session_keep_s3 WHERE session_id=$1`, sessionID)
		return struct{}{}, err
	})
	return err
}

func retireSessionKeepS3InTx(tx *Transaction, sessionID string) error {
	var raw string
	err := tx.QueryRow("SELECT manifest_json FROM session_keep_s3 WHERE session_id=$1", sessionID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var manifest KeepS3Manifest
	if err := json.Unmarshal([]byte(raw), &manifest); err != nil {
		return fmt.Errorf("decode keep S3 manifest: %w", err)
	}
	if len(manifest.Files) == 0 && manifest.PrunePending && manifest.Retired {
		return nil
	}
	manifest.Files = []KeepS3ManifestFile{}
	manifest.PrunePending = true
	manifest.Retired = true
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	_, err = tx.Exec("UPDATE session_keep_s3 SET manifest_json=$1, updated_at_ms=$2 WHERE session_id=$3", string(encoded), time.Now().UnixMilli(), sessionID)
	return err
}

func HasPendingKeepS3BucketSetup(bucketKey string) (bool, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return false, err
	}
	defer done()
	var found bool
	err = connection.QueryRow("SELECT EXISTS(SELECT 1 FROM ec2_keep_s3_bucket_setup WHERE bucket_key=$1)", bucketKey).Scan(&found)
	return found, err
}
func MarkPendingKeepS3BucketSetup(bucketKey string, createdAtMs int64) error {
	_, err := submitDatabaseWrite("mark keep S3 bucket setup", func(c *Connection) (struct{}, error) {
		_, err := c.Exec("INSERT INTO ec2_keep_s3_bucket_setup(bucket_key, created_at_ms) VALUES ($1,$2) ON CONFLICT(bucket_key) DO UPDATE SET created_at_ms=excluded.created_at_ms", bucketKey, createdAtMs)
		return struct{}{}, err
	})
	return err
}
func ClearPendingKeepS3BucketSetup(bucketKey string) error {
	_, err := submitDatabaseWrite("clear keep S3 bucket setup", func(c *Connection) (struct{}, error) {
		_, err := c.Exec("DELETE FROM ec2_keep_s3_bucket_setup WHERE bucket_key=$1", bucketKey)
		return struct{}{}, err
	})
	return err
}

func RetireSessionKeepS3(sessionID string) (bool, error) {
	return submitDatabaseWrite("retire keep S3", func(c *Connection) (bool, error) {
		tx, err := c.Begin()
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		var found bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM session_keep_s3 WHERE session_id=$1)", sessionID).Scan(&found); err != nil {
			return false, err
		}
		if found {
			if err := retireSessionKeepS3InTx(tx, sessionID); err != nil {
				return false, err
			}
		}
		return found, tx.Commit()
	})
}
func ListRetiredSessionKeepS3() ([]string, error) {
	c, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := c.Query("SELECT session_id, manifest_json FROM session_keep_s3 ORDER BY updated_at_ms ASC, session_id ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var m KeepS3Manifest
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, err
		}
		if m.Retired {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}
func DeleteSessionKeepS3IfRetired(sessionID string) error {
	_, err := submitDatabaseWrite("delete retired keep S3", func(c *Connection) (struct{}, error) {
		tx, err := c.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		var raw string
		err = tx.QueryRow("SELECT manifest_json FROM session_keep_s3 WHERE session_id=$1", sessionID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return struct{}{}, tx.Commit()
		}
		if err != nil {
			return struct{}{}, err
		}
		var m KeepS3Manifest
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return struct{}{}, err
		}
		if m.Retired {
			if _, err := tx.Exec("DELETE FROM session_keep_s3 WHERE session_id=$1", sessionID); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, tx.Commit()
	})
	return err
}
