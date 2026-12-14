package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const (
	ec2KeepS3MultipartThreshold = 16 * 1024 * 1024
	ec2KeepS3PartSize           = 16 * 1024 * 1024
	ec2KeepS3PresignTTL         = 10 * time.Minute
)

var ec2KeepS3Hooks = struct {
	endpoint           string
	httpClient         *http.Client
	executor           core.CommandExecutor
	now                func() time.Time
	multipartThreshold uint64
	partSize           uint64
	exportCredentials  func(context.Context, *string, core.CommandExecutor) (core.S3Credentials, error)
	restoreViaWorker   func(*core.TargetsTargetLocator, string, []byte, core.CommandExecutor) error
	lookupEc2Host      func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool)
}{
	multipartThreshold: ec2KeepS3MultipartThreshold,
	partSize:           ec2KeepS3PartSize,
	exportCredentials:  targets.ExportAwsProcessCredentials,
	restoreViaWorker:   targets.RestoreKeepS3ViaWorker,
	lookupEc2Host:      core.LookupEc2HostForLocator,
}

var ec2KeepS3DefaultBuckets = struct {
	sync.Mutex
	verified map[ec2KeepS3BucketKey]struct{}
}{verified: map[ec2KeepS3BucketKey]struct{}{}}

type ec2KeepS3BucketKey struct{ endpoint, account, region, bucket string }

func ec2KeepS3Now() time.Time {
	if ec2KeepS3Hooks.now != nil {
		return ec2KeepS3Hooks.now()
	}
	return time.Now()
}

func ec2KeepS3Executor(executor core.CommandExecutor) core.CommandExecutor {
	if executor != nil {
		return executor
	}
	if ec2KeepS3Hooks.executor != nil {
		return ec2KeepS3Hooks.executor
	}
	return core.ProcessExecutor{}
}

func ec2KeepS3Client(region string, credentials core.S3Credentials, expectedOwner string) core.S3Client {
	return core.S3Client{
		Region:        region,
		Endpoint:      ec2KeepS3Hooks.endpoint,
		Credentials:   credentials,
		ExpectedOwner: expectedOwner,
		HTTPClient:    ec2KeepS3Hooks.httpClient,
		Now:           ec2KeepS3Now,
	}
}

func (c *Controller) resolveSessionKeepS3Policy(sessionID string) (core.Ec2KeepS3Policy, error) {
	session, err := store.LoadSessionRecord(sessionID)
	if err != nil {
		return core.Ec2KeepS3Policy{}, err
	}
	if session == nil || session.Target == nil {
		return core.Ec2KeepS3Policy{}, nil
	}
	template, ok := c.Config.Targets[session.TargetTemplateID]
	if !ok {
		return core.Ec2KeepS3Policy{}, nil
	}
	locator, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return core.Ec2KeepS3Policy{}, err
	}
	ec2Ref, found := ec2KeepS3Hooks.lookupEc2Host(&locator)
	if !found {
		return core.Ec2KeepS3Policy{}, nil
	}
	return core.ResolveEc2KeepS3Policy(template, &ec2Ref)
}

type keepS3RelayClient interface {
	ProtocolVersion() uint32
	Call(context.Context, core.RelayRequest) (core.RelayResponsePayload, error)
}

func (c *Controller) SyncSessionKeepToS3(ctx context.Context, sessionID string, client *sessionruntime.RelayClient) error {
	return c.syncSessionKeepToS3(ctx, sessionID, client)
}

func (c *Controller) syncSessionKeepToS3(ctx context.Context, sessionID string, client keepS3RelayClient) error {
	policy, err := c.resolveSessionKeepS3Policy(sessionID)
	if err != nil || !policy.Enabled || client.ProtocolVersion() < core.RelayKeepS3Protocol {
		return err
	}
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil {
		return err
	}
	prefix := policy.SessionPrefix(sessionID)
	matchingSaved := saved != nil && saved.Bucket == policy.Bucket && saved.Prefix == prefix
	var known []core.KeepS3KnownFile
	if matchingSaved {
		known = make([]core.KeepS3KnownFile, 0, len(saved.Manifest.Files))
		for _, file := range saved.Manifest.Files {
			known = append(known, core.KeepS3KnownFile{Path: file.Path, Size: file.Size, MtimeNs: file.MtimeNs, Inode: file.Inode, SHA256: file.SHA256})
		}
	}
	response, err := client.Call(ctx, core.RelayRequestKeepS3Scan{Known: known})
	if err != nil {
		return err
	}
	scanned, ok := response.(core.RelayResponsePayloadKeepS3Scanned)
	if !ok {
		return errors.New("unexpected keep S3 scan response")
	}
	if len(scanned.Files) == 0 {
		if saved == nil {
			return nil
		}
		if err := deleteKeepS3Record(ctx, saved, ec2KeepS3Executor(nil)); err != nil {
			return err
		}
		return store.DeleteSessionKeepS3(sessionID)
	}

	previous := map[string]store.KeepS3ManifestFile{}
	if matchingSaved {
		for _, file := range saved.Manifest.Files {
			previous[file.Path] = file
		}
	}
	current := map[string]core.KeepS3ScannedFile{}
	for _, file := range scanned.Files {
		current[file.Path] = file
	}
	var toUpload []core.KeepS3ScannedFile
	for _, file := range scanned.Files {
		old, found := previous[file.Path]
		if !found || old.SHA256 != file.SHA256 || old.Size != file.Size {
			toUpload = append(toUpload, file)
		}
	}
	var toDelete []string
	if matchingSaved {
		for _, file := range saved.Manifest.Files {
			if _, found := current[file.Path]; !found {
				toDelete = append(toDelete, file.Path)
			}
		}
	}
	if len(toUpload) == 0 && len(toDelete) == 0 {
		metadataChanged := saved == nil
		files := make([]store.KeepS3ManifestFile, 0, len(scanned.Files))
		for _, file := range scanned.Files {
			old := previous[file.Path]
			metadataChanged = metadataChanged || old.MtimeNs != file.MtimeNs || old.Inode != file.Inode
			files = append(files, store.KeepS3ManifestFile{Path: file.Path, Size: file.Size, MtimeNs: file.MtimeNs, Inode: file.Inode, SHA256: file.SHA256, ETag: old.ETag})
		}
		if !metadataChanged {
			return nil
		}
		return store.SaveSessionKeepS3(&store.SessionKeepS3Record{
			SessionID: sessionID, Bucket: policy.Bucket, Prefix: prefix, Region: policy.Region,
			Account: policy.ExpectedAccount, AwsProfile: policy.AwsProfile, IsDefaultBucket: policy.IsDefaultBucket,
			Manifest: store.KeepS3Manifest{Files: files}, UpdatedAtMs: ec2KeepS3Now().UnixMilli(),
		})
	}

	executor := ec2KeepS3Executor(nil)
	credentials, err := ec2KeepS3Hooks.exportCredentials(ctx, policy.AwsProfile, executor)
	if err != nil {
		return err
	}
	expectedOwner := ""
	if policy.IsDefaultBucket {
		expectedOwner = policy.ExpectedAccount
	}
	s3 := ec2KeepS3Client(policy.Region, credentials, expectedOwner)
	if policy.IsDefaultBucket && len(toUpload) > 0 {
		if err := ensureDefaultKeepBucket(ctx, &s3, policy); err != nil {
			return err
		}
	}

	manifest := map[string]store.KeepS3ManifestFile{}
	for path, file := range previous {
		if _, found := current[path]; found {
			manifest[path] = file
		}
	}
	uploads, active, err := planKeepS3Uploads(ctx, &s3, policy.Bucket, prefix, toUpload)
	if err != nil {
		return err
	}
	defer abortKeepS3Uploads(&s3, policy.Bucket, active)

	uploadedByPath := map[string]core.KeepS3UploadedItem{}
	if len(uploads) > 0 {
		response, err := client.Call(ctx, core.RelayRequestKeepS3Upload{Uploads: uploads})
		if err != nil {
			return err
		}
		uploaded, ok := response.(core.RelayResponsePayloadKeepS3Uploaded)
		if !ok {
			return errors.New("unexpected keep S3 upload response")
		}
		for _, item := range uploaded.Uploads {
			uploadedByPath[item.Path] = item
		}
		if len(uploadedByPath) != len(uploaded.Uploads) || len(uploadedByPath) != len(uploads) {
			return errors.New("keep S3 upload response did not match the request")
		}
	}
	uploadChanged := false
	for _, planned := range uploads {
		file := current[planned.Path]
		uploaded, found := uploadedByPath[planned.Path]
		if !found {
			return errors.New("keep S3 upload response did not match the request")
		}
		if uploaded.Changed {
			uploadChanged = true
			if upload := active[planned.Path]; upload != nil {
				abortKeepS3Upload(&s3, policy.Bucket, upload)
			}
			continue
		}
		etag := uploaded.ETag
		if upload := active[planned.Path]; upload != nil {
			parts := make([]core.S3CompletedPart, 0, len(uploaded.Parts))
			for _, part := range uploaded.Parts {
				parts = append(parts, core.S3CompletedPart{PartNumber: part.PartNumber, ETag: part.ETag})
			}
			if err := s3.CompleteMultipartUpload(ctx, policy.Bucket, upload.key, upload.id, parts); err != nil {
				return err
			}
			upload.done = true
		}
		manifest[planned.Path] = store.KeepS3ManifestFile{Path: file.Path, Size: file.Size, MtimeNs: file.MtimeNs, Inode: file.Inode, SHA256: file.SHA256, ETag: etag}
	}
	if saved != nil && !matchingSaved && uploadChanged {
		return nil
	}
	if len(toDelete) > 0 {
		keys := make([]string, 0, len(toDelete))
		for _, path := range toDelete {
			keys = append(keys, prefix+path)
		}
		if err := s3.DeleteObjects(ctx, policy.Bucket, keys); err != nil {
			return err
		}
	}
	files := make([]store.KeepS3ManifestFile, 0, len(manifest))
	for _, file := range manifest {
		files = append(files, file)
	}
	slices.SortFunc(files, func(a, b store.KeepS3ManifestFile) int { return strings.Compare(a.Path, b.Path) })
	if len(files) == 0 {
		if err := store.DeleteSessionKeepS3(sessionID); err != nil {
			return err
		}
	} else if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{
		SessionID: sessionID, Bucket: policy.Bucket, Prefix: prefix, Region: policy.Region,
		Account: policy.ExpectedAccount, AwsProfile: policy.AwsProfile, IsDefaultBucket: policy.IsDefaultBucket,
		Manifest: store.KeepS3Manifest{Files: files}, UpdatedAtMs: ec2KeepS3Now().UnixMilli(),
	}); err != nil {
		return err
	}
	if saved != nil && !matchingSaved {
		if err := deleteKeepS3Record(ctx, saved, executor); err != nil {
			slog.Warn("could not delete the previous EC2 keep S3 destination", "session_id", sessionID, "error", err)
		}
	}
	return nil
}

type ec2KeepS3ActiveUpload struct {
	key  string
	id   string
	done bool
}

func planKeepS3Uploads(ctx context.Context, s3 *core.S3Client, bucket, prefix string, files []core.KeepS3ScannedFile) ([]core.KeepS3UploadItem, map[string]*ec2KeepS3ActiveUpload, error) {
	uploads := make([]core.KeepS3UploadItem, 0, len(files))
	active := map[string]*ec2KeepS3ActiveUpload{}
	for _, file := range files {
		item := core.KeepS3UploadItem{Path: file.Path, Size: file.Size, SHA256: file.SHA256, Parts: []core.KeepS3UploadPart{}}
		key := prefix + file.Path
		if file.Size > ec2KeepS3Hooks.multipartThreshold {
			uploadID, err := s3.CreateMultipartUpload(ctx, bucket, key)
			if err != nil {
				abortKeepS3Uploads(s3, bucket, active)
				return nil, nil, err
			}
			state := &ec2KeepS3ActiveUpload{key: key, id: uploadID}
			active[file.Path] = state
			partSize := ec2KeepS3Hooks.partSize
			if partSize == 0 {
				abortKeepS3Uploads(s3, bucket, active)
				return nil, nil, errors.New("keep S3 multipart part size is zero")
			}
			if file.Size/partSize >= 10000 {
				partSize = (file.Size + 9999) / 10000
				if partSize <= ec2KeepS3Hooks.partSize {
					partSize = ec2KeepS3Hooks.partSize + 1
				}
			}
			for offset, number := uint64(0), 1; offset < file.Size; number++ {
				size := min(partSize, file.Size-offset)
				url, err := s3.PresignUploadPart(bucket, key, uploadID, number, ec2KeepS3PresignTTL)
				if err != nil {
					abortKeepS3Uploads(s3, bucket, active)
					return nil, nil, err
				}
				item.Parts = append(item.Parts, core.KeepS3UploadPart{PartNumber: number, Offset: offset, Size: size, URL: url})
				offset += size
			}
		} else {
			url, err := s3.PresignPutObject(bucket, key, ec2KeepS3PresignTTL)
			if err != nil {
				abortKeepS3Uploads(s3, bucket, active)
				return nil, nil, err
			}
			item.URL = url
		}
		uploads = append(uploads, item)
	}
	return uploads, active, nil
}

func abortKeepS3Upload(s3 *core.S3Client, bucket string, upload *ec2KeepS3ActiveUpload) {
	if upload == nil || upload.done {
		return
	}
	upload.done = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s3.AbortMultipartUpload(ctx, bucket, upload.key, upload.id); err != nil && !isMissingKeepS3Bucket(err) {
		slog.Warn("could not abort an incomplete EC2 keep S3 multipart upload", "error", err)
	}
}

func abortKeepS3Uploads(s3 *core.S3Client, bucket string, uploads map[string]*ec2KeepS3ActiveUpload) {
	for _, upload := range uploads {
		abortKeepS3Upload(s3, bucket, upload)
	}
}

func ensureDefaultKeepBucket(ctx context.Context, s3 *core.S3Client, policy core.Ec2KeepS3Policy) error {
	key := ec2KeepS3BucketKey{endpoint: s3.Endpoint, account: policy.ExpectedAccount, region: policy.Region, bucket: policy.Bucket}
	ec2KeepS3DefaultBuckets.Lock()
	_, cached := ec2KeepS3DefaultBuckets.verified[key]
	ec2KeepS3DefaultBuckets.Unlock()
	if cached {
		return nil
	}
	if err := s3.HeadBucket(ctx, policy.Bucket); err != nil {
		if !isMissingKeepS3Bucket(err) {
			return err
		}
		if err := s3.CreateBucket(ctx, policy.Bucket); err != nil {
			var s3Err *core.S3Error
			if errors.As(err, &s3Err) && s3Err.Code == "BucketAlreadyExists" {
				return errors.New("the default EC2 keep S3 bucket name belongs to another AWS account; set keep_bucket = \"s3://<your-bucket>\" on the target")
			}
			if !errors.As(err, &s3Err) || s3Err.Code != "BucketAlreadyOwnedByYou" {
				return err
			}
		}
	}
	if err := s3.PutPublicAccessBlock(ctx, policy.Bucket); err != nil {
		return err
	}
	if err := s3.PutBucketEncryption(ctx, policy.Bucket); err != nil {
		return err
	}
	if err := s3.PutBucketLifecycleConfiguration(ctx, policy.Bucket); err != nil {
		return err
	}
	if err := s3.PutBucketTagging(ctx, policy.Bucket, map[string]string{"mjolnir:managed": "true", "mjolnir:purpose": "keep"}); err != nil {
		return err
	}
	ec2KeepS3DefaultBuckets.Lock()
	ec2KeepS3DefaultBuckets.verified[key] = struct{}{}
	ec2KeepS3DefaultBuckets.Unlock()
	return nil
}

func (c *Controller) RestoreSessionKeepFromS3(ctx context.Context, sessionID string, destLocator *core.TargetsTargetLocator, destKeepDir string, executor core.CommandExecutor) error {
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil || saved == nil || len(saved.Manifest.Files) == 0 {
		return err
	}
	executor = ec2KeepS3Executor(executor)
	credentials, err := ec2KeepS3Hooks.exportCredentials(ctx, saved.AwsProfile, executor)
	if err != nil {
		return err
	}
	expectedOwner := ""
	if saved.IsDefaultBucket {
		expectedOwner = saved.Account
	}
	s3 := ec2KeepS3Client(saved.Region, credentials, expectedOwner)
	spec := checkpoint.KeepS3RestoreSpec{DestinationKeepDir: destKeepDir, Files: make([]checkpoint.KeepS3RestoreFile, 0, len(saved.Manifest.Files))}
	for _, file := range saved.Manifest.Files {
		url, err := s3.PresignGetObject(saved.Bucket, saved.Prefix+file.Path, ec2KeepS3PresignTTL)
		if err != nil {
			return err
		}
		spec.Files = append(spec.Files, checkpoint.KeepS3RestoreFile{Path: file.Path, Size: file.Size, SHA256: file.SHA256, URL: url})
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("encode keep S3 restore spec: %w", err)
	}
	return ec2KeepS3Hooks.restoreViaWorker(destLocator, sessionID, encoded, executor)
}

func (c *Controller) DeleteSessionKeepFromS3(ctx context.Context, sessionID string, executor core.CommandExecutor) error {
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil || saved == nil {
		return err
	}
	if err := deleteKeepS3Record(ctx, saved, ec2KeepS3Executor(executor)); err != nil {
		return fmt.Errorf("delete EC2 keep S3 prefix s3://%s/%s: %w", saved.Bucket, saved.Prefix, err)
	}
	return store.DeleteSessionKeepS3(sessionID)
}

func deleteKeepS3Record(ctx context.Context, saved *store.SessionKeepS3Record, executor core.CommandExecutor) error {
	credentials, err := ec2KeepS3Hooks.exportCredentials(ctx, saved.AwsProfile, executor)
	if err != nil {
		return err
	}
	expectedOwner := ""
	if saved.IsDefaultBucket {
		expectedOwner = saved.Account
	}
	s3 := ec2KeepS3Client(saved.Region, credentials, expectedOwner)
	uploads, err := s3.ListMultipartUploads(ctx, saved.Bucket, saved.Prefix)
	if err != nil && !isMissingKeepS3Bucket(err) {
		return err
	}
	for _, upload := range uploads {
		if err := s3.AbortMultipartUpload(ctx, saved.Bucket, upload.Key, upload.UploadID); err != nil && !isMissingKeepS3Bucket(err) {
			return err
		}
	}
	keys, err := s3.ListObjectsV2(ctx, saved.Bucket, saved.Prefix)
	if err != nil && !isMissingKeepS3Bucket(err) {
		return err
	}
	if len(keys) > 0 {
		if err := s3.DeleteObjects(ctx, saved.Bucket, keys); err != nil && !isMissingKeepS3Bucket(err) {
			return err
		}
	}
	return nil
}

func isMissingKeepS3Bucket(err error) bool {
	var s3Err *core.S3Error
	return errors.As(err, &s3Err) && (s3Err.Status == http.StatusNotFound || s3Err.Code == "NoSuchBucket" || s3Err.Code == "NotFound" || s3Err.Code == "NoSuchUpload")
}

func (c *Controller) deleteSessionKeepS3BestEffort(ctx context.Context, sessionID string, executor core.CommandExecutor, operation string) {
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil {
		slog.Warn("could not load EC2 keep S3 record", "session_id", sessionID, "operation", operation, "error", err)
		return
	}
	if saved == nil {
		return
	}
	if err := deleteKeepS3Record(ctx, saved, ec2KeepS3Executor(executor)); err != nil {
		slog.Warn("could not delete EC2 keep S3 prefix", "session_id", sessionID, "operation", operation, "prefix", fmt.Sprintf("s3://%s/%s", saved.Bucket, saved.Prefix), "error", err)
	}
	if err := store.DeleteSessionKeepS3(sessionID); err != nil {
		slog.Warn("could not delete EC2 keep S3 record", "session_id", sessionID, "operation", operation, "error", err)
	}
}

func (c *Controller) CleanupSessionKeepS3AfterMove(ctx context.Context, sessionID string, destTargetTemplate core.TargetTemplate, destLocator *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil || saved == nil {
		return err
	}
	ec2Ref, found := ec2KeepS3Hooks.lookupEc2Host(destLocator)
	if found {
		policy, err := core.ResolveEc2KeepS3Policy(destTargetTemplate, &ec2Ref)
		if err != nil {
			return err
		}
		if policy.Enabled {
			return nil
		}
	}
	deleteErr := deleteKeepS3Record(ctx, saved, ec2KeepS3Executor(executor))
	if deleteErr != nil {
		deleteErr = fmt.Errorf("delete EC2 keep S3 prefix s3://%s/%s: %w", saved.Bucket, saved.Prefix, deleteErr)
	}
	return errors.Join(deleteErr, store.DeleteSessionKeepS3(sessionID))
}
