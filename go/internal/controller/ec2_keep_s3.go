package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	ec2KeepS3BatchBytes         = 64 * 1024 * 1024
)

var ec2KeepS3Hooks = struct {
	endpoint            string
	httpClient          *http.Client
	executor            core.CommandExecutor
	now                 func() time.Time
	maxFrameBytes       int
	batchBytes          uint64
	credRefreshInterval time.Duration
	multipartThreshold  uint64
	partSize            uint64
	exportCredentials   func(context.Context, *string, core.CommandExecutor) (core.S3Credentials, error)
	restoreViaWorker    func(*core.TargetsTargetLocator, string, []byte, core.CommandExecutor) error
	lookupEc2Host       func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool, error)
}{
	maxFrameBytes:       core.KeepS3MaxFramePayloadBytes,
	batchBytes:          ec2KeepS3BatchBytes,
	credRefreshInterval: 4 * time.Minute,
	multipartThreshold:  ec2KeepS3MultipartThreshold,
	partSize:            ec2KeepS3PartSize,
	exportCredentials:   targets.ExportAwsProcessCredentials,
	restoreViaWorker:    targets.RestoreKeepS3ViaWorker,
	lookupEc2Host:       core.LookupEc2HostForLocatorChecked,
}

var ec2KeepS3DefaultBuckets = struct {
	sync.Mutex
	verified map[ec2KeepS3BucketKey]struct{}
	inflight map[ec2KeepS3BucketKey]chan struct{}
}{verified: map[ec2KeepS3BucketKey]struct{}{}, inflight: map[ec2KeepS3BucketKey]chan struct{}{}}

var ec2KeepS3BucketRegions = struct {
	sync.Mutex
	regions map[struct{ endpoint, bucket string }]string
}{regions: map[struct{ endpoint, bucket string }]string{}}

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

func (c *Controller) resolveSessionKeepS3Policy(sessionID string) (core.Ec2KeepS3Policy, bool, error) {
	session, err := store.LoadSessionRecord(sessionID)
	if err != nil {
		return core.Ec2KeepS3Policy{}, false, err
	}
	if session == nil || session.Target == nil {
		return core.Ec2KeepS3Policy{}, false, nil
	}
	template, ok := c.Config.Targets[session.TargetTemplateID]
	if !ok {
		return core.Ec2KeepS3Policy{}, false, nil
	}
	locator, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return core.Ec2KeepS3Policy{}, true, err
	}
	if owns, known := c.State.OwnsEnvironment(sessionID); (known && !owns) || core.IsBorrowed(&locator) {
		return core.Ec2KeepS3Policy{}, false, nil
	}
	ec2Ref, found, err := ec2KeepS3Hooks.lookupEc2Host(&locator)
	if err != nil {
		return core.Ec2KeepS3Policy{}, true, err
	}
	if !found {
		return core.Ec2KeepS3Policy{}, true, nil
	}
	policy, err := core.ResolveEc2KeepS3Policy(template, &ec2Ref)
	return policy, true, err
}

type keepS3RelayClient interface {
	ProtocolVersion() uint32
	Call(context.Context, core.RelayRequest) (core.RelayResponsePayload, error)
}

func (c *Controller) SyncSessionKeepToS3(ctx context.Context, sessionID string, client *sessionruntime.RelayClient) error {
	return c.syncSessionKeepToS3(ctx, sessionID, client)
}

func (c *Controller) syncSessionKeepToS3(ctx context.Context, sessionID string, client keepS3RelayClient) error {
	policy, resolved, err := c.resolveSessionKeepS3Policy(sessionID)
	if err != nil {
		return err
	}
	if !resolved {
		return nil
	}
	if !policy.Enabled {
		return c.retireSessionKeepS3(ctx, sessionID, nil)
	}
	if client.ProtocolVersion() < core.RelayKeepS3Protocol {
		return nil
	}
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil {
		return err
	}
	prefix := policy.SessionPrefix(sessionID)
	matchingSaved := saved != nil && saved.Bucket == policy.Bucket && saved.Prefix == prefix
	resolvedRegion := policy.Region
	if matchingSaved && !policy.IsDefaultBucket && saved.Region != "" {
		resolvedRegion = saved.Region
	}
	var known []core.KeepS3KnownFile
	if matchingSaved {
		known = make([]core.KeepS3KnownFile, 0, len(saved.Manifest.Files))
		for _, file := range saved.Manifest.Files {
			known = append(known, core.KeepS3KnownFile{Path: file.Path, Size: file.Size, MtimeNs: file.MtimeNs, CtimeNs: file.CtimeNs, Executable: file.Executable, Inode: file.Inode, SHA256: file.SHA256})
		}
	}
	slices.SortFunc(known, func(a, b core.KeepS3KnownFile) int { return strings.Compare(a.Path, b.Path) })
	scanned := core.RelayResponsePayloadKeepS3Scanned{}
	after := ""
	for {
		req := core.RelayRequestKeepS3Scan{After: after}
		frame, err := json.Marshal(req)
		if err != nil {
			return err
		}
		frameBytes := len(frame)
		for _, file := range known {
			if file.Path <= after {
				continue
			}
			encoded, err := json.Marshal(file)
			if err != nil {
				return err
			}
			additional := len(encoded)
			if len(req.Known) > 0 {
				additional++
			}
			if frameBytes+additional > ec2KeepS3Hooks.maxFrameBytes {
				break
			}
			req.Known = append(req.Known, file)
			frameBytes += additional
		}

		response, err := client.Call(ctx, req)
		if err != nil {
			return err
		}
		page, ok := response.(core.RelayResponsePayloadKeepS3Scanned)
		if !ok {
			return errors.New("unexpected keep S3 scan response")
		}
		cursor := after
		for _, file := range page.Files {
			pathText := file.Path
			if (file.Unreadable || file.Unstable) && strings.HasSuffix(pathText, "/") {
				pathText = strings.TrimSuffix(pathText, "/")
			}
			if !core.ValidateKeepS3ManifestPath(pathText) || (file.Unreadable && file.Unstable) {
				return errors.New("invalid keep scan path")
			}
			if !file.Unreadable && !file.Unstable && (file.Size >= math.MaxInt64 || !core.IsLowerHexSha256(file.SHA256)) {
				return errors.New("invalid keep scan metadata")
			}
			if file.Path <= cursor {
				return errors.New("keep S3 scan did not advance")
			}
			cursor = file.Path
		}
		if page.Truncated && cursor == after {
			return errors.New("keep S3 scan did not advance")
		}
		scanned.Files = append(scanned.Files, page.Files...)
		scanned.SkippedSymlinks += page.SkippedSymlinks
		scanned.SkippedInvalid += page.SkippedInvalid
		if !page.Truncated {
			break
		}
		after = cursor
	}

	if scanned.SkippedSymlinks > 0 {
		slog.Warn("skipped symlinks inside EC2 keep directory during S3 sync", "session_id", sessionID, "count", scanned.SkippedSymlinks)
	}
	if scanned.SkippedInvalid > 0 {
		slog.Warn("skipped unsupported filenames inside EC2 keep directory during S3 sync", "session_id", sessionID, "count", scanned.SkippedInvalid)
	}
	stableFiles := make([]core.KeepS3ScannedFile, 0, len(scanned.Files))
	unstableRoots := map[string]bool{}
	unreadableRoots := map[string]bool{}
	for _, file := range scanned.Files {
		switch {
		case file.Unreadable:
			unreadableRoots[strings.TrimSuffix(file.Path, "/")] = true
		case file.Unstable:
			unstableRoots[strings.TrimSuffix(file.Path, "/")] = true
		default:
			stableFiles = append(stableFiles, file)
		}
	}
	hasRoot := func(p string, roots map[string]bool) bool {
		for p != "." {
			if roots[p] {
				return true
			}
			p = path.Dir(p)
		}
		return false
	}
	if len(unreadableRoots) > 0 {
		slog.Warn("skipped unreadable entries inside EC2 keep directory during S3 sync", "session_id", sessionID, "count", len(unreadableRoots))
	}
	if len(scanned.Files) == 0 {
		return c.retireSessionKeepS3(ctx, sessionID, nil)
	}
	if saved == nil && len(stableFiles) == 0 && len(unstableRoots) == 0 {
		return nil
	}
	if saved != nil && !matchingSaved {
		for _, old := range saved.Manifest.Files {
			if hasRoot(old.Path, unreadableRoots) {
				slog.Warn("EC2 keep S3 destination change deferred; readable files continue syncing to the current destination", "session_id", sessionID)
				policy.Bucket, policy.Region, policy.ExpectedAccount = saved.Bucket, saved.Region, saved.Account
				policy.AwsProfile = nil
				if saved.AwsProfile != nil {
					profile := *saved.AwsProfile
					policy.AwsProfile = &profile
				}
				policy.IsDefaultBucket = saved.IsDefaultBucket
				prefix, resolvedRegion, matchingSaved = saved.Prefix, saved.Region, true
				break
			}
		}
		if !matchingSaved && len(stableFiles) == 0 && len(unstableRoots) == 0 {
			return c.retireSessionKeepS3(ctx, sessionID, nil)
		}
	}

	if len(unstableRoots) > 0 && ((saved != nil && !matchingSaved) || (saved == nil && len(stableFiles) == 0)) {
		return errors.New("EC2 keep file changed during scan; retrying")
	}

	previous := map[string]store.KeepS3ManifestFile{}
	previousBlobs := map[string]string{}
	if matchingSaved {
		for _, file := range saved.Manifest.Files {
			previous[file.Path] = file
			previousBlobs[file.SHA256] = file.ETag
		}
	}
	candidatesByHash := map[string][]core.KeepS3ScannedFile{}
	var toUpload []core.KeepS3ScannedFile
	byPath := map[string]core.KeepS3ScannedFile{}
	for _, file := range stableFiles {
		byPath[file.Path] = file
		if _, found := previousBlobs[file.SHA256]; found {
			continue
		}
		candidates := candidatesByHash[file.SHA256]
		if len(candidates) == 0 {
			toUpload = append(toUpload, file)
		}
		candidatesByHash[file.SHA256] = append(candidates, file)
	}

	makeFile := func(file core.KeepS3ScannedFile, etag string) store.KeepS3ManifestFile {
		return store.KeepS3ManifestFile{Path: file.Path, Size: file.Size, MtimeNs: file.MtimeNs, CtimeNs: file.CtimeNs, Inode: file.Inode, Executable: file.Executable, SHA256: file.SHA256, ETag: etag}
	}
	if matchingSaved && len(toUpload) == 0 {
		byName := map[string]store.KeepS3ManifestFile{}
		for p, old := range previous {
			if hasRoot(p, unreadableRoots) || hasRoot(p, unstableRoots) {
				byName[p] = old
			}
		}
		for _, file := range stableFiles {
			byName[file.Path] = makeFile(file, previousBlobs[file.SHA256])
		}
		files := make([]store.KeepS3ManifestFile, 0, len(byName))
		for _, file := range byName {
			files = append(files, file)
		}
		if len(files) == 0 && len(unstableRoots) == 0 {
			return c.retireSessionKeepS3(ctx, sessionID, nil)
		}

		slices.SortFunc(files, func(a, b store.KeepS3ManifestFile) int { return strings.Compare(a.Path, b.Path) })
		metadataChanged := saved.Account != policy.ExpectedAccount || saved.IsDefaultBucket != policy.IsDefaultBucket || (saved.AwsProfile == nil) != (policy.AwsProfile == nil)
		if saved.AwsProfile != nil && policy.AwsProfile != nil && *saved.AwsProfile != *policy.AwsProfile {
			metadataChanged = true
		}
		if metadataChanged {
			saved.Account = policy.ExpectedAccount
			saved.IsDefaultBucket = policy.IsDefaultBucket
			saved.AwsProfile = nil
			if policy.AwsProfile != nil {
				profile := *policy.AwsProfile
				saved.AwsProfile = &profile
			}
		}
		executor := ec2KeepS3Executor(nil)
		var cleanupErr error
		if slices.Equal(files, saved.Manifest.Files) && !metadataChanged {
			if saved.Manifest.PrunePending || len(saved.Manifest.PendingCleanup) > 0 {
				live := map[string]bool{}
				for _, file := range files {
					live[file.SHA256] = true
				}
				cleanupErr = retryKeepS3Cleanup(ctx, saved, live, executor)
			}
		} else {
			saved.Manifest.Files = files
			saved.UpdatedAtMs = ec2KeepS3Now().UnixMilli()
			cleanupErr = commitAndPruneKeepS3(ctx, saved, previousBlobs, true, executor)
		}
		if cleanupErr != nil {
			return cleanupErr
		}
		if len(unstableRoots) > 0 {
			return errors.New("EC2 keep files changed during sync; stable files saved, retrying")
		}
		return nil
	}

	executor := ec2KeepS3Executor(nil)
	expectedOwner := ""
	if policy.IsDefaultBucket {
		expectedOwner = policy.ExpectedAccount
	}
	creds := &keepS3CredSession{profile: policy.AwsProfile, region: resolvedRegion, expectedOwner: expectedOwner, executor: executor}
	s3, err := creds.client(ctx)
	if err != nil {
		return err
	}
	if !policy.IsDefaultBucket && !(matchingSaved && saved.Region != "") {
		key := struct{ endpoint, bucket string }{s3.Endpoint, policy.Bucket}
		ec2KeepS3BucketRegions.Lock()
		region := ec2KeepS3BucketRegions.regions[key]
		ec2KeepS3BucketRegions.Unlock()
		if region == "" {
			if s3.Region == "" {
				s3.Region = "us-east-1"
			}
			region, err = s3.ResolveBucketRegion(ctx, policy.Bucket)
			if err != nil {
				return err
			}
			ec2KeepS3BucketRegions.Lock()
			ec2KeepS3BucketRegions.regions[key] = region
			ec2KeepS3BucketRegions.Unlock()
		}
		resolvedRegion = region
		creds.region = region
		s3 = ec2KeepS3Client(region, creds.creds, expectedOwner)
	}
	if policy.IsDefaultBucket && len(toUpload) > 0 {
		if err := ensureDefaultKeepBucket(ctx, &s3, policy); err != nil {
			return err
		}
	}

	newDestination := store.KeepS3Destination{Bucket: policy.Bucket, Prefix: prefix, Region: resolvedRegion, Account: policy.ExpectedAccount, AwsProfile: policy.AwsProfile, IsDefaultBucket: policy.IsDefaultBucket}
	hadPriorPrune := false
	if saved == nil {
		placeholder := &store.SessionKeepS3Record{SessionID: sessionID, Bucket: policy.Bucket, Prefix: prefix, Region: resolvedRegion, Account: policy.ExpectedAccount, AwsProfile: policy.AwsProfile, IsDefaultBucket: policy.IsDefaultBucket, Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{}, PrunePending: true}, UpdatedAtMs: ec2KeepS3Now().UnixMilli()}
		if err := store.SaveSessionKeepS3(placeholder); err != nil {
			return err
		}
		saved = placeholder
		matchingSaved = true
	} else if matchingSaved {
		hadPriorPrune = saved.Manifest.PrunePending
		if !hadPriorPrune || saved.Manifest.Retired {
			saved.Manifest.PrunePending = true
			saved.Manifest.Retired = false
			if err := store.SaveSessionKeepS3(saved); err != nil {
				return err
			}
		}
	} else {
		hadPriorPrune = keepS3HasPending(saved, newDestination)
		saved.Manifest.Retired = false
		keepS3AddPending(saved, newDestination)
		if err := store.SaveSessionKeepS3(saved); err != nil {
			return err
		}
	}

	manifest := map[string]store.KeepS3ManifestFile{}
	uploadedBlobs := map[string]string{}
	changedPaths := map[string]bool{}

	for len(toUpload) > 0 {
		uploaded, changed, err := uploadKeepS3Batches(ctx, client, creds, policy.Bucket, prefix, toUpload)
		if err != nil {
			return err
		}
		for hash, etag := range uploaded {
			uploadedBlobs[hash] = etag
		}
		var next []core.KeepS3ScannedFile
		for _, p := range changed {
			changedPaths[p] = true
			hash := byPath[p].SHA256
			candidates := candidatesByHash[hash]
			if len(candidates) > 0 {
				candidates = candidates[1:]
				candidatesByHash[hash] = candidates
			}
			if len(candidates) > 0 {
				if _, ok := uploadedBlobs[hash]; !ok {
					next = append(next, candidates[0])
				}
			}
		}
		toUpload = next
	}

	if saved != nil && !matchingSaved && len(changedPaths) > 0 {
		return errors.New("EC2 keep files changed during sync; retrying")
	}
	for p, old := range previous {
		if hasRoot(p, unreadableRoots) || hasRoot(p, unstableRoots) {
			manifest[p] = old
		}
	}
	for _, file := range stableFiles {
		if changedPaths[file.Path] {
			if old, ok := previous[file.Path]; ok {
				manifest[file.Path] = old
			}
			continue
		}
		if etag, ok := uploadedBlobs[file.SHA256]; ok {
			manifest[file.Path] = makeFile(file, etag)
		} else if etag, ok := previousBlobs[file.SHA256]; ok {
			manifest[file.Path] = makeFile(file, etag)
		} else if old, ok := previous[file.Path]; ok {
			manifest[file.Path] = old
		}
	}

	files := make([]store.KeepS3ManifestFile, 0, len(manifest))
	for _, file := range manifest {
		files = append(files, file)
	}
	slices.SortFunc(files, func(a, b store.KeepS3ManifestFile) int { return strings.Compare(a.Path, b.Path) })
	if matchingSaved && len(files) == 0 && len(unstableRoots) == 0 && len(changedPaths) == 0 {
		return c.retireSessionKeepS3(ctx, sessionID, nil)
	}
	newRecord := &store.SessionKeepS3Record{SessionID: sessionID, Bucket: policy.Bucket, Prefix: prefix, Region: resolvedRegion, Account: policy.ExpectedAccount, AwsProfile: policy.AwsProfile, IsDefaultBucket: policy.IsDefaultBucket, Manifest: store.KeepS3Manifest{Files: files}, UpdatedAtMs: ec2KeepS3Now().UnixMilli()}
	newRecord.Manifest.PrunePending = hadPriorPrune || len(changedPaths) > 0
	if saved != nil {
		for _, dest := range saved.Manifest.PendingCleanup {
			keepS3AddPending(newRecord, dest)
		}
		if !matchingSaved {
			keepS3AddPending(newRecord, keepS3RecordDestination(saved))
		}
	}
	if err := commitAndPruneKeepS3(ctx, newRecord, previousBlobs, matchingSaved, executor); err != nil {
		return err
	}

	if len(unstableRoots) > 0 || len(changedPaths) > 0 {
		return errors.New("EC2 keep files changed during sync; stable files saved, retrying")
	}

	return nil
}

func keepS3BlobKey(prefix, hash string) string { return prefix + "blobs/" + hash }

type keepS3CredSession struct {
	profile               *string
	region, expectedOwner string
	executor              core.CommandExecutor
	creds                 core.S3Credentials
	exportedAt            time.Time
	initialized           bool
}

func (c *keepS3CredSession) client(ctx context.Context) (core.S3Client, error) {
	now := ec2KeepS3Now()
	if !c.initialized || now.Sub(c.exportedAt) >= ec2KeepS3Hooks.credRefreshInterval || (c.creds.Expiration != nil && now.Add(2*time.Minute).After(*c.creds.Expiration)) {
		creds, err := ec2KeepS3Hooks.exportCredentials(ctx, c.profile, c.executor)
		if err != nil {
			return core.S3Client{}, err
		}
		c.creds, c.exportedAt, c.initialized = creds, now, true
	}
	return ec2KeepS3Client(c.region, c.creds, c.expectedOwner), nil
}

func keepS3UploadCall(ctx context.Context, relay keepS3RelayClient, items []core.KeepS3UploadItem) (map[string]core.KeepS3UploadedItem, error) {
	response, err := relay.Call(ctx, core.RelayRequestKeepS3Upload{Uploads: items})
	if err != nil {
		return nil, err
	}
	uploaded, ok := response.(core.RelayResponsePayloadKeepS3Uploaded)
	if !ok || len(uploaded.Uploads) != len(items) {
		return nil, errors.New("keep S3 upload response did not match the request")
	}
	result := make(map[string]core.KeepS3UploadedItem, len(items))
	for _, item := range uploaded.Uploads {
		if _, exists := result[item.Path]; exists {
			return nil, errors.New("duplicate keep S3 upload response")
		}
		result[item.Path] = item
	}
	for _, item := range items {
		if _, ok := result[item.Path]; !ok {
			return nil, errors.New("missing keep S3 upload response")
		}
	}
	return result, nil
}

func uploadKeepS3Batches(ctx context.Context, relay keepS3RelayClient, creds *keepS3CredSession, bucket, prefix string, files []core.KeepS3ScannedFile) (map[string]string, []string, error) {
	uploaded := map[string]string{}
	var changed []string
	for i := 0; i < len(files); {
		file := files[i]
		s3, err := creds.client(ctx)
		if err != nil {
			return nil, nil, err
		}
		if file.Size <= ec2KeepS3Hooks.multipartThreshold {
			var items []core.KeepS3UploadItem
			var batchBytes uint64
			baseFrame, err := json.Marshal(core.RelayRequestKeepS3Upload{Uploads: []core.KeepS3UploadItem{}})
			if err != nil {
				return nil, nil, err
			}
			frameBytes := len(baseFrame)
			start := i
			for i < len(files) && files[i].Size <= ec2KeepS3Hooks.multipartThreshold {
				f := files[i]
				if len(items) > 0 && (f.Size > ec2KeepS3Hooks.batchBytes || batchBytes > ec2KeepS3Hooks.batchBytes-f.Size) {
					break
				}
				url, err := s3.PresignPutObject(bucket, keepS3BlobKey(prefix, f.SHA256), ec2KeepS3PresignTTL)
				if err != nil {
					return nil, nil, err
				}
				item := core.KeepS3UploadItem{Path: f.Path, Size: f.Size, SHA256: f.SHA256, URL: url}
				encodedItem, err := json.Marshal(item)
				if err != nil {
					return nil, nil, err
				}
				additional := len(encodedItem)
				if len(items) > 0 {
					additional++
				}
				if frameBytes+additional > ec2KeepS3Hooks.maxFrameBytes {
					if len(items) == 0 {
						return nil, nil, errors.New("keep S3 upload item exceeds relay budget")
					}
					break
				}
				items = append(items, item)
				frameBytes += additional
				batchBytes += f.Size
				i++
			}
			response, err := keepS3UploadCall(ctx, relay, items)
			if err != nil {
				return nil, nil, err
			}
			for _, f := range files[start:i] {
				item := response[f.Path]
				if item.Changed {
					changed = append(changed, f.Path)
				} else {
					uploaded[f.SHA256] = item.ETag
				}
			}
			continue
		}
		key := keepS3BlobKey(prefix, file.SHA256)
		id, err := s3.CreateMultipartUpload(ctx, bucket, key)
		if err != nil {
			return nil, nil, err
		}
		active := &ec2KeepS3ActiveUpload{key: key, id: id}
		err = func() error {
			defer func() {
				if !active.done {
					abortCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					client := s3
					if fresh, err := creds.client(abortCtx); err == nil {
						client = fresh
					}
					abortKeepS3Upload(&client, bucket, active)
				}
			}()
			partSize := ec2KeepS3Hooks.partSize
			if partSize == 0 {
				return errors.New("keep S3 multipart part size is zero")
			}
			if file.Size/partSize >= 10000 {
				partSize = (file.Size + 9999) / 10000
			}
			var offset uint64
			number := 1
			var hashState []byte
			var completed []core.S3CompletedPart
			for offset < file.Size {
				s3, err = creds.client(ctx)
				if err != nil {
					return err
				}
				item := core.KeepS3UploadItem{Path: file.Path, Size: file.Size, SHA256: file.SHA256, MtimeNs: file.MtimeNs, CtimeNs: file.CtimeNs, Inode: file.Inode, HashState: hashState}
				var batchBytes uint64
				for offset < file.Size {
					size := min(partSize, file.Size-offset)
					if len(item.Parts) > 0 && batchBytes+size > ec2KeepS3Hooks.batchBytes {
						break
					}
					url, err := s3.PresignUploadPart(bucket, key, id, number, ec2KeepS3PresignTTL)
					if err != nil {
						return err
					}
					part := core.KeepS3UploadPart{PartNumber: number, Offset: offset, Size: size, URL: url}
					candidate := item
					candidate.Parts = append(append([]core.KeepS3UploadPart(nil), item.Parts...), part)
					candidate.Final = offset+size == file.Size
					encoded, err := json.Marshal(core.RelayRequestKeepS3Upload{Uploads: []core.KeepS3UploadItem{candidate}})
					if err != nil {
						return err
					}
					if len(encoded) > ec2KeepS3Hooks.maxFrameBytes {
						if len(item.Parts) == 0 {
							return errors.New("keep S3 part exceeds relay budget")
						}
						break
					}
					item = candidate
					offset += size
					number++
					batchBytes += size
				}
				result, err := keepS3UploadCall(ctx, relay, []core.KeepS3UploadItem{item})
				if err != nil {
					return err
				}
				entry := result[file.Path]
				if entry.Changed {
					changed = append(changed, file.Path)
					return nil
				}
				if len(entry.Parts) != len(item.Parts) {
					return errors.New("keep S3 part response did not match the request")
				}
				for j, part := range entry.Parts {
					if part.PartNumber != item.Parts[j].PartNumber || part.ETag == "" {
						return errors.New("keep S3 part response did not match the request")
					}
					completed = append(completed, core.S3CompletedPart{PartNumber: part.PartNumber, ETag: part.ETag})
				}
				hashState = entry.HashState
				if !item.Final && len(hashState) == 0 {
					return errors.New("missing keep S3 hash state")
				}
			}
			s3, err = creds.client(ctx)
			if err != nil {
				return err
			}
			if err := s3.CompleteMultipartUpload(ctx, bucket, key, id, completed); err != nil {
				return err
			}
			active.done = true
			uploaded[file.SHA256] = ""
			return nil
		}()
		if err != nil {
			return nil, nil, err
		}
		i++
	}
	return uploaded, changed, nil
}

type ec2KeepS3ActiveUpload struct {
	key  string
	id   string
	done bool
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

func lockDefaultKeepBucket(ctx context.Context, key ec2KeepS3BucketKey) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ec2KeepS3DefaultBuckets.Lock()
		if wait := ec2KeepS3DefaultBuckets.inflight[key]; wait != nil {
			ec2KeepS3DefaultBuckets.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-wait:
				continue
			}
		}
		if ec2KeepS3DefaultBuckets.inflight == nil {
			ec2KeepS3DefaultBuckets.inflight = map[ec2KeepS3BucketKey]chan struct{}{}
		}
		done := make(chan struct{})
		ec2KeepS3DefaultBuckets.inflight[key] = done
		ec2KeepS3DefaultBuckets.Unlock()
		return func() {
			ec2KeepS3DefaultBuckets.Lock()
			delete(ec2KeepS3DefaultBuckets.inflight, key)
			close(done)
			ec2KeepS3DefaultBuckets.Unlock()
		}, nil
	}
}

func ensureDefaultKeepBucket(ctx context.Context, s3 *core.S3Client, policy core.Ec2KeepS3Policy) error {
	key := ec2KeepS3BucketKey{endpoint: s3.Endpoint, account: policy.ExpectedAccount, region: policy.Region, bucket: policy.Bucket}
	unlock, err := lockDefaultKeepBucket(ctx, key)
	if err != nil {
		return err
	}
	defer unlock()
	ec2KeepS3DefaultBuckets.Lock()
	_, cached := ec2KeepS3DefaultBuckets.verified[key]
	ec2KeepS3DefaultBuckets.Unlock()
	if cached {
		return nil
	}
	cache := func() {
		ec2KeepS3DefaultBuckets.Lock()
		ec2KeepS3DefaultBuckets.verified[key] = struct{}{}
		ec2KeepS3DefaultBuckets.Unlock()
	}
	encoded, err := json.Marshal([4]string{s3.Endpoint, policy.ExpectedAccount, policy.Region, policy.Bucket})
	if err != nil {
		return err
	}
	setupKey := string(encoded)
	pending, err := store.HasPendingKeepS3BucketSetup(setupKey)
	if err != nil {
		return err
	}
	headErr := s3.HeadBucket(ctx, policy.Bucket)
	if headErr == nil {
		if !pending {
			cache()
			return nil
		}
	} else if !isMissingKeepS3Bucket(headErr) {
		return headErr
	} else {
		if !pending {
			if err := store.MarkPendingKeepS3BucketSetup(setupKey, ec2KeepS3Now().UnixMilli()); err != nil {
				return err
			}
		}
		if createErr := s3.CreateBucket(ctx, policy.Bucket); createErr != nil {
			var s3Err *core.S3Error
			if errors.As(createErr, &s3Err) && s3Err.Code == "BucketAlreadyExists" {
				_ = store.ClearPendingKeepS3BucketSetup(setupKey)
				return errors.New("the default EC2 keep S3 bucket name belongs to another AWS account; set keep_bucket = \"s3://<your-bucket>\" on the target")
			}
			if errors.As(createErr, &s3Err) && s3Err.Code == "BucketAlreadyOwnedByYou" {
				if !pending {
					if err := store.ClearPendingKeepS3BucketSetup(setupKey); err != nil {
						return err
					}
					cache()
					return nil
				}
			} else {
				if errors.As(createErr, &s3Err) && s3Err.Status >= 400 && s3Err.Status < 500 {
					if err := store.ClearPendingKeepS3BucketSetup(setupKey); err != nil {
						return errors.Join(createErr, err)
					}
				}
				return createErr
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
	if err := store.ClearPendingKeepS3BucketSetup(setupKey); err != nil {
		return err
	}
	cache()
	return nil
}

func (c *Controller) RestoreSessionKeepFromS3(ctx context.Context, sessionID string, destLocator *core.TargetsTargetLocator, destKeepDir string, executor core.CommandExecutor) error {
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil || saved == nil || saved.Manifest.Retired || len(saved.Manifest.Files) == 0 {
		return err
	}
	executor = ec2KeepS3Executor(executor)
	expectedOwner := ""
	if saved.IsDefaultBucket {
		expectedOwner = saved.Account
	}
	creds := &keepS3CredSession{profile: saved.AwsProfile, region: saved.Region, expectedOwner: expectedOwner, executor: executor}
	var total uint64
	fitsBytes := true
	for _, file := range saved.Manifest.Files {
		if file.Size > ec2KeepS3Hooks.batchBytes || total > ec2KeepS3Hooks.batchBytes-file.Size {
			fitsBytes = false
			break
		}
		total += file.Size
	}
	if fitsBytes || len(saved.Manifest.Files) == 1 {
		s3, err := creds.client(ctx)
		if err != nil {
			return err
		}
		single := checkpoint.KeepS3RestoreSpec{DestinationKeepDir: destKeepDir, Files: make([]checkpoint.KeepS3RestoreFile, 0, len(saved.Manifest.Files))}
		for _, file := range saved.Manifest.Files {
			url, err := s3.PresignGetObject(saved.Bucket, keepS3BlobKey(saved.Prefix, file.SHA256), ec2KeepS3PresignTTL)
			if err != nil {
				return err
			}
			single.Files = append(single.Files, checkpoint.KeepS3RestoreFile{Path: file.Path, Size: file.Size, SHA256: file.SHA256, Executable: file.Executable, URL: url})
		}
		encodedSingle, err := json.Marshal(single)
		if err != nil {
			return fmt.Errorf("encode keep S3 restore spec: %w", err)
		}
		if len(encodedSingle) <= ec2KeepS3Hooks.maxFrameBytes {
			return ec2KeepS3Hooks.restoreViaWorker(destLocator, sessionID, encodedSingle, executor)
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	hostOS := core.SshHostOsPosix
	if destLocator != nil {
		hostOS = destLocator.HostOS()
	}
	stage := core.JoinForSSH(hostOS, core.ParentForSSH(hostOS, destKeepDir), ".mj-keep-s3-stage-"+hex.EncodeToString(random[:]))
	defer func() {
		if stage != "" {
			payload, _ := json.Marshal(checkpoint.KeepS3RestoreSpec{DestinationKeepDir: destKeepDir, StageDir: stage, StageMode: "abort"})
			if err := ec2KeepS3Hooks.restoreViaWorker(destLocator, sessionID, payload, executor); err != nil {
				slog.Warn("could not remove staged EC2 keep restore", "session_id", sessionID, "error", err)
			}
		}
	}()
	files := saved.Manifest.Files
	for i := 0; i < len(files); {
		s3, err := creds.client(ctx)
		if err != nil {
			return err
		}
		spec := checkpoint.KeepS3RestoreSpec{DestinationKeepDir: destKeepDir, StageDir: stage, StageMode: "commit", Files: []checkpoint.KeepS3RestoreFile{}}
		baseFrame, err := json.Marshal(spec)
		if err != nil {
			return fmt.Errorf("encode keep S3 restore spec: %w", err)
		}
		frameBytes := len(baseFrame)
		var batchBytes uint64
		for i < len(files) {
			file := files[i]
			if len(spec.Files) > 0 && (file.Size > ec2KeepS3Hooks.batchBytes || batchBytes > ec2KeepS3Hooks.batchBytes-file.Size) {
				break
			}
			url, err := s3.PresignGetObject(saved.Bucket, keepS3BlobKey(saved.Prefix, file.SHA256), ec2KeepS3PresignTTL)
			if err != nil {
				return err
			}
			rf := checkpoint.KeepS3RestoreFile{Path: file.Path, Size: file.Size, SHA256: file.SHA256, Executable: file.Executable, URL: url}
			encodedItem, err := json.Marshal(rf)
			if err != nil {
				return fmt.Errorf("encode keep S3 restore spec: %w", err)
			}
			additional := len(encodedItem)
			if len(spec.Files) > 0 {
				additional++
			}
			if frameBytes+additional > ec2KeepS3Hooks.maxFrameBytes {
				if len(spec.Files) == 0 {
					return errors.New("keep S3 restore item exceeds frame budget")
				}
				break
			}
			spec.Files = append(spec.Files, rf)
			frameBytes += additional
			batchBytes += file.Size
			i++
		}
		if i < len(files) {
			spec.StageMode = "stage"
		}
		encoded, err := json.Marshal(spec)
		if err != nil {
			return fmt.Errorf("encode keep S3 restore spec: %w", err)
		}
		if err := ec2KeepS3Hooks.restoreViaWorker(destLocator, sessionID, encoded, executor); err != nil {
			return err
		}
	}
	stage = ""
	return nil
}

func keepS3RecordDestination(record *store.SessionKeepS3Record) store.KeepS3Destination {
	return store.KeepS3Destination{Bucket: record.Bucket, Prefix: record.Prefix, Region: record.Region, Account: record.Account, AwsProfile: record.AwsProfile, IsDefaultBucket: record.IsDefaultBucket}
}

func keepS3HasPending(record *store.SessionKeepS3Record, dest store.KeepS3Destination) bool {
	for _, existing := range record.Manifest.PendingCleanup {
		if existing.Bucket == dest.Bucket && existing.Prefix == dest.Prefix {
			return true
		}
	}
	return false
}

func keepS3AddPending(record *store.SessionKeepS3Record, dest store.KeepS3Destination) {
	if record.Bucket == dest.Bucket && record.Prefix == dest.Prefix {
		return
	}
	for i, existing := range record.Manifest.PendingCleanup {
		if existing.Bucket == dest.Bucket && existing.Prefix == dest.Prefix {
			record.Manifest.PendingCleanup[i] = dest
			return
		}
	}
	record.Manifest.PendingCleanup = append(record.Manifest.PendingCleanup, dest)
}

// Persist successful removals so failed cleanup is retried without losing its destination.
func drainKeepS3Pending(ctx context.Context, saved *store.SessionKeepS3Record, executor core.CommandExecutor) error {
	var remaining []store.KeepS3Destination
	var errs []error
	for _, dest := range saved.Manifest.PendingCleanup {
		if err := deleteKeepS3Destination(ctx, dest, executor); err != nil {
			remaining = append(remaining, dest)
			errs = append(errs, fmt.Errorf("delete EC2 keep S3 prefix s3://%s/%s: %w", dest.Bucket, dest.Prefix, err))
		}
	}
	if len(remaining) != len(saved.Manifest.PendingCleanup) {
		saved.Manifest.PendingCleanup = remaining
		if err := store.SaveSessionKeepS3(saved); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *Controller) DeleteSessionKeepFromS3(ctx context.Context, sessionID string, executor core.CommandExecutor) error {
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil || saved == nil {
		return err
	}
	executor = ec2KeepS3Executor(executor)
	if err := drainKeepS3Pending(ctx, saved, executor); err != nil {
		return err
	}
	if err := deleteKeepS3Destination(ctx, keepS3RecordDestination(saved), executor); err != nil {
		return fmt.Errorf("delete EC2 keep S3 prefix s3://%s/%s: %w", saved.Bucket, saved.Prefix, err)
	}
	return store.DeleteSessionKeepS3(sessionID)
}

func keepS3OwnedBlobHash(prefix, key string) (string, bool) {
	suffix, ok := strings.CutPrefix(key, keepS3BlobKey(prefix, ""))
	if !ok || !core.IsLowerHexSha256(suffix) {
		return "", false
	}
	return suffix, true
}

func deleteKeepS3Destination(ctx context.Context, dest store.KeepS3Destination, executor core.CommandExecutor) error {
	return pruneKeepS3Destination(ctx, dest, nil, executor)
}

func pruneKeepS3Destination(ctx context.Context, dest store.KeepS3Destination, keepHashes map[string]bool, executor core.CommandExecutor) error {
	credentials, err := ec2KeepS3Hooks.exportCredentials(ctx, dest.AwsProfile, executor)
	if err != nil {
		return err
	}
	owner := ""
	if dest.IsDefaultBucket {
		owner = dest.Account
	}
	s3 := ec2KeepS3Client(dest.Region, credentials, owner)
	prefix := keepS3BlobKey(dest.Prefix, "")
	remove := func(key string) bool {
		hash, ok := keepS3OwnedBlobHash(dest.Prefix, key)
		return ok && !keepHashes[hash]
	}
	uploads, err := s3.ListMultipartUploads(ctx, dest.Bucket, prefix)
	if isMissingKeepS3Bucket(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, upload := range uploads {
		if _, owned := keepS3OwnedBlobHash(dest.Prefix, upload.Key); owned {
			if err := s3.AbortMultipartUpload(ctx, dest.Bucket, upload.Key, upload.UploadID); err != nil && !isMissingKeepS3Bucket(err) {
				return err
			}
		}
	}
	versioning, err := s3.GetBucketVersioning(ctx, dest.Bucket)
	if isMissingKeepS3Bucket(err) {
		return nil
	}
	if err == nil && versioning == "" {
		keys, err := s3.ListObjectsV2(ctx, dest.Bucket, prefix)
		if isMissingKeepS3Bucket(err) {
			return nil
		}
		if err != nil {
			return err
		}
		keys = slices.DeleteFunc(keys, func(key string) bool { return !remove(key) })
		if err := s3.DeleteObjects(ctx, dest.Bucket, keys); err != nil && !isMissingKeepS3Bucket(err) {
			return err
		}
		return nil
	}
	if (err == nil && (versioning == "Enabled" || versioning == "Suspended")) || isAccessDeniedKeepS3(err) {
		versions, err := s3.ListObjectVersions(ctx, dest.Bucket, prefix)
		if isMissingKeepS3Bucket(err) {
			return nil
		}
		if isAccessDeniedKeepS3(err) {
			return fmt.Errorf("bucket versioning could not be verified; requires s3:GetBucketVersioning or s3:ListBucketVersions: %w", err)
		}
		if err != nil {
			return fmt.Errorf("list EC2 keep S3 object versions: %w", err)
		}
		versions = slices.DeleteFunc(versions, func(v core.S3ObjectVersion) bool { return !remove(v.Key) })
		if err := s3.DeleteObjectVersions(ctx, dest.Bucket, versions); err != nil && !isMissingKeepS3Bucket(err) {
			return err
		}
		return nil
	}
	return err
}

// Publish the manifest before pruning objects, and retain cleanup work on failure.
func commitAndPruneKeepS3(ctx context.Context, record *store.SessionKeepS3Record, previousBlobs map[string]string, matchingSaved bool, executor core.CommandExecutor) error {
	entries := make([]core.KeepS3ManifestEntry, 0, len(record.Manifest.Files))
	for _, file := range record.Manifest.Files {
		entries = append(entries, core.KeepS3ManifestEntry{Path: file.Path, Size: file.Size, SHA256: file.SHA256})
	}
	if err := core.ValidateKeepS3ManifestEntries(entries); err != nil {
		return err
	}
	live := make(map[string]bool, len(record.Manifest.Files))
	for _, file := range record.Manifest.Files {
		live[file.SHA256] = true
	}
	if matchingSaved {
		for hash := range previousBlobs {
			if !live[hash] {
				record.Manifest.PrunePending = true
				break
			}
		}
	}
	if err := store.SaveSessionKeepS3(record); err != nil {
		return err
	}
	return retryKeepS3Cleanup(ctx, record, live, executor)
}

func retryKeepS3Cleanup(ctx context.Context, record *store.SessionKeepS3Record, live map[string]bool, executor core.CommandExecutor) error {
	pendingErr := drainKeepS3Pending(ctx, record, executor)
	var pruneErr error
	if record.Manifest.PrunePending {
		pruneErr = pruneKeepS3Destination(ctx, keepS3RecordDestination(record), live, executor)
		if pruneErr == nil {
			record.Manifest.PrunePending = false
			record.UpdatedAtMs = ec2KeepS3Now().UnixMilli()
			pruneErr = store.SaveSessionKeepS3(record)
		}
	}
	return errors.Join(pendingErr, pruneErr)
}

func isAccessDeniedKeepS3(err error) bool {
	var s3Err *core.S3Error
	return errors.As(err, &s3Err) && (s3Err.Status == http.StatusForbidden || s3Err.Code == "AccessDenied")
}

func isMissingKeepS3Bucket(err error) bool {
	var s3Err *core.S3Error
	return errors.As(err, &s3Err) && (s3Err.Status == http.StatusNotFound || s3Err.Code == "NoSuchBucket" || s3Err.Code == "NotFound" || s3Err.Code == "NoSuchUpload")
}

func (c *Controller) retireSessionKeepS3(ctx context.Context, sessionID string, executor core.CommandExecutor) error {
	found, err := store.RetireSessionKeepS3(sessionID)
	if err != nil || !found {
		return err
	}
	return c.DeleteSessionKeepFromS3(ctx, sessionID, executor)
}

func PurgeRetiredSessionKeepS3(ctx context.Context, sessionID string, gate *core.RecoveryGate, executor core.CommandExecutor) (bool, error) {
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if gate != nil {
		guard, turnCtx, ok := gate.ProjectMemorySyncSlot(sessionID).StartTurn()
		if !ok {
			return true, nil
		}
		defer guard.Release()
		stop := context.AfterFunc(turnCtx, cancel)
		defer stop()
	}
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil || saved == nil || !saved.Manifest.Retired {
		return false, err
	}
	if executor == nil {
		executor = core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(workCtx)
	}
	if err := drainKeepS3Pending(workCtx, saved, executor); err != nil {
		return false, err
	}
	if err := deleteKeepS3Destination(workCtx, keepS3RecordDestination(saved), executor); err != nil {
		return false, err
	}
	return false, store.DeleteSessionKeepS3IfRetired(sessionID)
}

func (c *Controller) CleanupSessionKeepS3AfterMove(ctx context.Context, sessionID string, destTargetTemplate core.TargetTemplate, destLocator *core.TargetsTargetLocator, executor core.CommandExecutor) error {
	saved, err := store.LoadSessionKeepS3(sessionID)
	if err != nil || saved == nil {
		return err
	}
	ec2Ref, found, err := ec2KeepS3Hooks.lookupEc2Host(destLocator)
	if err != nil {
		return err
	}
	if found {
		policy, err := core.ResolveEc2KeepS3Policy(destTargetTemplate, &ec2Ref)
		if err != nil {
			return err
		}
		if policy.Enabled {
			return nil
		}
	}
	_, err = store.RetireSessionKeepS3(sessionID)
	return err
}
