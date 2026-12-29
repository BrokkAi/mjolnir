package controller

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const (
	fakeKeepS3AccessKey = "AKIDEXAMPLE"
	fakeKeepS3Secret    = "fake-secret"
	fakeKeepS3Token     = "fake-token"
	fakeKeepS3Region    = "us-west-2"
	fakeKeepS3Account   = "123456789012"
)

type fakeKeepS3Upload struct {
	key   string
	parts map[int][]byte
}

type fakeKeepS3Bucket struct {
	versioned         bool
	versions          []s3ObjectVersion
	publicAccessBlock string
	encryption        string
	lifecycle         string
	tagging           string
	objects           map[string][]byte
	etags             map[string]string
	uploads           map[string]*fakeKeepS3Upload
}

type fakeKeepS3Server struct {
	mu               sync.Mutex
	server           *httptest.Server
	buckets          map[string]*fakeKeepS3Bucket
	calls            map[string]int
	authFailures     int
	head404          bool
	createResult     string
	createCalls      int
	setupWrites      int
	lifecycleFail    bool
	lifecycleStarted chan struct{}
	lifecycleRelease chan struct{}
	list500          bool
	delete500        bool
	emptyDelete      bool
	emptyList        bool
	lastDelete       string
	versionDenied    bool
	versionsDenied   bool
	download500      map[string]bool
	corruptDownload  map[string]bool
	nextUpload       int
	loseCreateReply  bool
	region           string
}

func newFakeKeepS3Server(t *testing.T) *fakeKeepS3Server {
	t.Helper()
	fake := &fakeKeepS3Server{
		buckets:         map[string]*fakeKeepS3Bucket{},
		calls:           map[string]int{},
		download500:     map[string]bool{},
		corruptDownload: map[string]bool{},
	}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	t.Cleanup(fake.server.Close)
	return fake
}

func fakeKeepS3Encode(value string, slash bool) string {
	const digits = "0123456789ABCDEF"
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.ContainsRune("-_.~", rune(b)) || slash && b == '/' {
			out.WriteByte(b)
		} else {
			out.WriteByte('%')
			out.WriteByte(digits[b>>4])
			out.WriteByte(digits[b&15])
		}
	}
	return out.String()
}

func fakeKeepS3Query(query url.Values) string {
	var entries []string
	for key, values := range query {
		for _, value := range values {
			entries = append(entries, fakeKeepS3Encode(key, false)+"="+fakeKeepS3Encode(value, false))
		}
	}
	sort.Strings(entries)
	return strings.Join(entries, "&")
}

func fakeKeepS3HMAC(key []byte, value string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(value))
	return h.Sum(nil)
}

func fakeKeepS3Signature(date, canonical, region string) string {
	day := strings.Split(date, "T")[0]
	scope := day + "/" + region + "/s3/aws4_request"
	key := fakeKeepS3HMAC([]byte("AWS4"+fakeKeepS3Secret), day)
	key = fakeKeepS3HMAC(key, region)
	key = fakeKeepS3HMAC(key, "s3")
	key = fakeKeepS3HMAC(key, "aws4_request")
	hash := sha256.Sum256([]byte(canonical))
	stringToSign := "AWS4-HMAC-SHA256\n" + date + "\n" + scope + "\n" + hex.EncodeToString(hash[:])
	return hex.EncodeToString(fakeKeepS3HMAC(key, stringToSign))
}

func fakeKeepS3VerifySignature(r *http.Request, body []byte, region string) bool {
	if r.URL.Query().Get("X-Amz-Algorithm") != "" {
		query := r.URL.Query()
		supplied := query.Get("X-Amz-Signature")
		query.Del("X-Amz-Signature")
		credential := query.Get("X-Amz-Credential")
		if !strings.HasPrefix(credential, fakeKeepS3AccessKey+"/") || query.Get("X-Amz-Security-Token") != fakeKeepS3Token || query.Get("X-Amz-SignedHeaders") != "host" {
			return false
		}
		date := query.Get("X-Amz-Date")
		when, err := time.Parse("20060102T150405Z", date)
		expiry, expiryErr := strconv.Atoi(query.Get("X-Amz-Expires"))
		if err != nil || expiryErr != nil || expiry <= 0 || ec2KeepS3Now().After(when.Add(time.Duration(expiry)*time.Second)) {
			return false
		}
		canonical := r.Method + "\n" + r.URL.EscapedPath() + "\n" + fakeKeepS3Query(query) + "\nhost:" + r.Host + "\n\nhost\nUNSIGNED-PAYLOAD"
		return hmac.Equal([]byte(fakeKeepS3Signature(date, canonical, region)), []byte(supplied))
	}
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, "AWS4-HMAC-SHA256 Credential="+fakeKeepS3AccessKey+"/") || r.Header.Get("X-Amz-Security-Token") != fakeKeepS3Token {
		return false
	}
	var signedHeaders, supplied string
	for _, part := range strings.Split(authorization, ", ") {
		if value, ok := strings.CutPrefix(part, "SignedHeaders="); ok {
			signedHeaders = value
		}
		if value, ok := strings.CutPrefix(part, "Signature="); ok {
			supplied = value
		}
	}
	if signedHeaders == "" || supplied == "" {
		return false
	}
	var canonicalHeaders strings.Builder
	for _, name := range strings.Split(signedHeaders, ";") {
		value := r.Header.Get(name)
		if name == "host" {
			value = r.Host
		}
		canonicalHeaders.WriteString(name + ":" + strings.Join(strings.Fields(value), " ") + "\n")
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	bodyHash := sha256.Sum256(body)
	if payloadHash != hex.EncodeToString(bodyHash[:]) {
		return false
	}
	date := r.Header.Get("X-Amz-Date")
	canonical := r.Method + "\n" + r.URL.EscapedPath() + "\n" + r.URL.RawQuery + "\n" + canonicalHeaders.String() + "\n" + signedHeaders + "\n" + payloadHash
	return hmac.Equal([]byte(fakeKeepS3Signature(date, canonical, region)), []byte(supplied))
}

func fakeKeepS3Error(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
}

func fakeKeepS3Path(r *http.Request) (string, string) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	bucket, key, _ := strings.Cut(path, "/")
	decodedBucket, _ := url.PathUnescape(bucket)
	decodedKey, _ := url.PathUnescape(key)
	return decodedBucket, decodedKey
}

func (f *fakeKeepS3Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fakeKeepS3Error(w, http.StatusBadRequest, "InvalidRequest")
		return
	}
	bucketName, key := fakeKeepS3Path(r)
	if r.Method == http.MethodPut && r.URL.Query().Has("lifecycle") && f.lifecycleStarted != nil {
		close(f.lifecycleStarted)
		<-f.lifecycleRelease
	}
	operation := r.Method + " " + key
	f.mu.Lock()
	f.calls[operation]++
	region := f.region
	if region == "" {
		region = fakeKeepS3Region
	}
	if f.region != "" && r.Method == http.MethodHead && key == "" && strings.Contains(r.Header.Get("Authorization"), "/"+fakeKeepS3Region+"/s3/") {
		f.mu.Unlock()
		w.Header().Set("X-Amz-Bucket-Region", region)
		w.WriteHeader(http.StatusMovedPermanently)
		return
	}
	if !fakeKeepS3VerifySignature(r, body, region) {
		f.authFailures++
		f.mu.Unlock()
		fakeKeepS3Error(w, http.StatusForbidden, "SignatureDoesNotMatch")
		return
	}
	if r.Header.Get("X-Amz-Expected-Bucket-Owner") != "" && r.Header.Get("X-Amz-Expected-Bucket-Owner") != fakeKeepS3Account || r.URL.Query().Get("x-amz-expected-bucket-owner") != "" && r.URL.Query().Get("x-amz-expected-bucket-owner") != fakeKeepS3Account {
		f.authFailures++
		f.mu.Unlock()
		fakeKeepS3Error(w, http.StatusForbidden, "AccessDenied")
		return
	}
	f.mu.Unlock()

	query := r.URL.Query()
	if bucketName == "" {
		fakeKeepS3Error(w, http.StatusBadRequest, "InvalidRequest")
		return
	}
	if key == "" {
		f.serveBucket(w, r, bucketName, body, query)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	bucket := f.buckets[bucketName]
	if bucket == nil {
		fakeKeepS3Error(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	switch {
	case r.Method == http.MethodPost && query.Has("uploads"):
		f.nextUpload++
		id := fmt.Sprintf("upload-%d", f.nextUpload)
		bucket.uploads[id] = &fakeKeepS3Upload{key: key, parts: map[int][]byte{}}
		if f.loseCreateReply {
			f.loseCreateReply = false
			fakeKeepS3Error(w, http.StatusServiceUnavailable, "SlowDown")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
	case r.Method == http.MethodPut && query.Has("uploadId"):
		upload := bucket.uploads[query.Get("uploadId")]
		part, _ := strconv.Atoi(query.Get("partNumber"))
		if upload == nil || upload.key != key || part < 1 {
			fakeKeepS3Error(w, http.StatusNotFound, "NoSuchUpload")
			return
		}
		upload.parts[part] = bytes.Clone(body)
		etag := fmt.Sprintf("\"part-%d-%d\"", len(upload.parts), part)
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && query.Has("uploadId"):
		id := query.Get("uploadId")
		upload := bucket.uploads[id]
		if upload == nil || upload.key != key {
			fakeKeepS3Error(w, http.StatusNotFound, "NoSuchUpload")
			return
		}
		var completion struct {
			Parts []struct {
				Number int    `xml:"PartNumber"`
				ETag   string `xml:"ETag"`
			} `xml:"Part"`
		}
		if xml.Unmarshal(body, &completion) != nil || len(completion.Parts) != len(upload.parts) {
			fakeKeepS3Error(w, http.StatusBadRequest, "InvalidPart")
			return
		}
		var object []byte
		for index, part := range completion.Parts {
			data, found := upload.parts[part.Number]
			if !found || part.Number != index+1 {
				fakeKeepS3Error(w, http.StatusBadRequest, "InvalidPart")
				return
			}
			object = append(object, data...)
		}
		bucket.objects[key] = object
		bucket.etags[key] = fmt.Sprintf("\"object-%d\"", len(bucket.objects))
		delete(bucket.uploads, id)
		_, _ = io.WriteString(w, "<CompleteMultipartUploadResult></CompleteMultipartUploadResult>")
	case r.Method == http.MethodDelete && query.Has("uploadId"):
		id := query.Get("uploadId")
		if bucket.uploads[id] == nil {
			fakeKeepS3Error(w, http.StatusNotFound, "NoSuchUpload")
			return
		}
		delete(bucket.uploads, id)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		bucket.objects[key] = bytes.Clone(body)
		etag := fmt.Sprintf("\"object-%d\"", len(bucket.objects))
		bucket.etags[key] = etag
		w.Header().Set("ETag", etag)
	case r.Method == http.MethodGet:
		if f.download500[key] {
			fakeKeepS3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		object, found := bucket.objects[key]
		if !found {
			fakeKeepS3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		if f.corruptDownload[key] {
			object = append(bytes.Clone(object), 'X')
		}
		w.Header().Set("ETag", bucket.etags[key])
		_, _ = w.Write(object)
	default:
		fakeKeepS3Error(w, http.StatusBadRequest, "InvalidRequest")
	}
}

func (f *fakeKeepS3Server) serveBucket(w http.ResponseWriter, r *http.Request, name string, body []byte, query url.Values) {
	f.mu.Lock()
	defer f.mu.Unlock()
	bucket := f.buckets[name]
	if bucket == nil && !(r.Method == http.MethodPut && len(query) == 0) && !(r.Method == http.MethodHead && f.head404) {
		fakeKeepS3Error(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if (r.Method == http.MethodPut && (query.Has("publicAccessBlock") || query.Has("encryption") || query.Has("lifecycle") || query.Has("tagging"))) || (r.Method == http.MethodPost && query.Has("delete")) {
		sum := md5.Sum(body)
		checksum := r.Header.Get("X-Amz-Checksum-Crc32")
		var crc [4]byte
		binary.BigEndian.PutUint32(crc[:], crc32.ChecksumIEEE(body))
		if r.Header.Get("Content-Md5") != base64.StdEncoding.EncodeToString(sum[:]) && checksum != base64.StdEncoding.EncodeToString(crc[:]) {
			fakeKeepS3Error(w, http.StatusBadRequest, "InvalidDigest")
			return
		}
	}
	switch {
	case r.Method == http.MethodHead:
		if f.head404 || bucket == nil {
			fakeKeepS3Error(w, http.StatusNotFound, "NotFound")
			return
		}
	case r.Method == http.MethodPut && len(query) == 0:
		f.createCalls++
		if f.createResult == "denied" {
			fakeKeepS3Error(w, http.StatusForbidden, "AccessDenied")
			return
		}
		if f.createResult == "exists" {
			fakeKeepS3Error(w, http.StatusConflict, "BucketAlreadyExists")
			return
		}
		if f.createResult == "owned" {
			f.createResult = ""
			if bucket == nil {
				f.buckets[name] = &fakeKeepS3Bucket{objects: map[string][]byte{}, etags: map[string]string{}, uploads: map[string]*fakeKeepS3Upload{}}
			}
			fakeKeepS3Error(w, http.StatusConflict, "BucketAlreadyOwnedByYou")
			return
		}
		f.buckets[name] = &fakeKeepS3Bucket{objects: map[string][]byte{}, etags: map[string]string{}, uploads: map[string]*fakeKeepS3Upload{}}
	case r.Method == http.MethodPut && query.Has("publicAccessBlock"):
		f.setupWrites++
		bucket.publicAccessBlock = string(body)
	case r.Method == http.MethodPut && query.Has("encryption"):
		f.setupWrites++
		bucket.encryption = string(body)
	case r.Method == http.MethodPut && query.Has("lifecycle"):
		f.setupWrites++
		if f.lifecycleFail {
			fakeKeepS3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		bucket.lifecycle = string(body)
	case r.Method == http.MethodPut && query.Has("tagging"):
		f.setupWrites++
		bucket.tagging = string(body)
	case r.Method == http.MethodGet && query.Has("versioning"):
		if f.versionDenied {
			fakeKeepS3Error(w, http.StatusForbidden, "AccessDenied")
			return
		}
		if bucket.versioned {
			_, _ = io.WriteString(w, "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>")
		} else {
			_, _ = io.WriteString(w, "<VersioningConfiguration/>")
		}
	case r.Method == http.MethodGet && query.Has("versions"):
		if f.versionsDenied {
			fakeKeepS3Error(w, http.StatusForbidden, "AccessDenied")
			return
		}
		_, _ = io.WriteString(w, "<ListVersionsResult>")
		for _, v := range bucket.versions {
			if strings.HasPrefix(v.Key, query.Get("prefix")) {
				tag := "Version"
				if v.IsDeleteMarker {
					tag = "DeleteMarker"
				}
				_, _ = fmt.Fprintf(w, "<%s><Key>%s</Key><VersionId>%s</VersionId></%s>", tag, v.Key, v.VersionID, tag)
			}
		}
		_, _ = io.WriteString(w, "</ListVersionsResult>")
	case r.Method == http.MethodGet && query.Has("uploads"):
		if f.list500 {
			fakeKeepS3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		f.serveMultipartList(w, bucket, query)
	case r.Method == http.MethodGet && query.Get("list-type") == "2":
		if f.emptyList {
			w.WriteHeader(http.StatusOK)
			return
		}
		if f.list500 {
			fakeKeepS3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		f.serveObjectList(w, bucket, query)
	case r.Method == http.MethodPost && query.Has("delete"):
		f.lastDelete = string(body)
		if f.emptyDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		if f.delete500 {
			fakeKeepS3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		var deletion struct {
			Objects []struct {
				Key       string `xml:"Key"`
				VersionID string `xml:"VersionId"`
			} `xml:"Object"`
		}
		if xml.Unmarshal(body, &deletion) != nil {
			fakeKeepS3Error(w, http.StatusBadRequest, "MalformedXML")
			return
		}
		for _, object := range deletion.Objects {
			if object.VersionID != "" {
				bucket.versions = slices.DeleteFunc(bucket.versions, func(v s3ObjectVersion) bool { return v.Key == object.Key && v.VersionID == object.VersionID })
			}
			delete(bucket.objects, object.Key)
			delete(bucket.etags, object.Key)
		}
		_, _ = io.WriteString(w, "<DeleteResult></DeleteResult>")
	default:
		fakeKeepS3Error(w, http.StatusBadRequest, "InvalidRequest")
	}
}

func (f *fakeKeepS3Server) serveObjectList(w http.ResponseWriter, bucket *fakeKeepS3Bucket, query url.Values) {
	var keys []string
	for key := range bucket.objects {
		if strings.HasPrefix(key, query.Get("prefix")) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	start := 0
	if token := query.Get("continuation-token"); token != "" {
		start, _ = strconv.Atoi(token)
	}
	if start > len(keys) {
		start = len(keys)
	}
	end := min(start+1, len(keys))
	truncated := end < len(keys)
	_, _ = fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%t</IsTruncated>", truncated)
	for _, key := range keys[start:end] {
		_, _ = fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", key)
	}
	if truncated {
		_, _ = fmt.Fprintf(w, "<NextContinuationToken>%d</NextContinuationToken>", end)
	}
	_, _ = io.WriteString(w, "</ListBucketResult>")
}

func (f *fakeKeepS3Server) serveMultipartList(w http.ResponseWriter, bucket *fakeKeepS3Bucket, query url.Values) {
	var ids []string
	for id, upload := range bucket.uploads {
		if strings.HasPrefix(upload.key, query.Get("prefix")) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	start := 0
	if marker := query.Get("upload-id-marker"); marker != "" {
		if index := slices.Index(ids, marker); index >= 0 {
			start = index + 1
		}
	}
	end := min(start+1, len(ids))
	truncated := end < len(ids)
	_, _ = fmt.Fprintf(w, "<ListMultipartUploadsResult><IsTruncated>%t</IsTruncated>", truncated)
	for _, id := range ids[start:end] {
		_, _ = fmt.Fprintf(w, "<Upload><Key>%s</Key><UploadId>%s</UploadId></Upload>", bucket.uploads[id].key, id)
	}
	if truncated {
		_, _ = fmt.Fprintf(w, "<NextKeyMarker>%s</NextKeyMarker><NextUploadIdMarker>%s</NextUploadIdMarker>", bucket.uploads[ids[end-1]].key, ids[end-1])
	}
	_, _ = io.WriteString(w, "</ListMultipartUploadsResult>")
}

func (f *fakeKeepS3Server) createBucket(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buckets[name] = &fakeKeepS3Bucket{objects: map[string][]byte{}, etags: map[string]string{}, uploads: map[string]*fakeKeepS3Upload{}}
}

func (f *fakeKeepS3Server) putObject(bucket, key string, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buckets[bucket].objects[key] = bytes.Clone(body)
	f.buckets[bucket].etags[key] = "\"seed\""
}

func (f *fakeKeepS3Server) addUpload(bucket, id, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buckets[bucket].uploads[id] = &fakeKeepS3Upload{key: key, parts: map[int][]byte{}}
}

func (f *fakeKeepS3Server) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, count := range f.calls {
		total += count
	}
	return total
}

func (f *fakeKeepS3Server) snapshotBucket(name string) fakeKeepS3Bucket {
	f.mu.Lock()
	defer f.mu.Unlock()
	bucket := *f.buckets[name]
	return bucket
}

type fakeKeepS3Relay struct {
	protocol       uint32
	data           map[string][]byte
	mtime          map[string]int64
	changed        map[string]bool
	executable     map[string]bool
	scanCalls      int
	uploadCalls    int
	known          [][]core.KeepS3KnownFile
	uploads        []core.RelayRequestKeepS3Upload
	httpClient     *http.Client
	unstable       map[string]bool
	extraScanned   []core.KeepS3ScannedFile
	failPath       string
	requestError   error
	afterUpload    func()
	beforeUpload   func()
	skippedInvalid uint64
	scanLimit      int
	frameLimit     int
	rootID         string
	afterScanPage  func(after string)
}

func (r *fakeKeepS3Relay) ProtocolVersion() uint32 { return r.protocol }

func (r *fakeKeepS3Relay) scanned() []core.KeepS3ScannedFile {
	paths := make([]string, 0, len(r.data))
	for path := range r.data {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	files := make([]core.KeepS3ScannedFile, 0, len(paths))
	for _, path := range paths {
		body := r.data[path]
		hash := sha256.Sum256(body)
		item := core.KeepS3ScannedFile{Path: path, Size: uint64(len(body)), MtimeNs: r.mtime[path], Executable: r.executable[path], Inode: 7, SHA256: hex.EncodeToString(hash[:])}
		if r.unstable[path] {
			item.Unstable = true
			item.SHA256 = ""
		}
		files = append(files, item)
	}
	files = append(files, r.extraScanned...)
	slices.SortFunc(files, func(a, b core.KeepS3ScannedFile) int { return strings.Compare(a.Path, b.Path) })
	return files
}

func (r *fakeKeepS3Relay) Call(_ context.Context, request core.RelayRequest) (core.RelayResponsePayload, error) {
	if r.requestError != nil {
		return nil, r.requestError
	}
	switch request := request.(type) {
	case core.RelayRequestKeepS3Scan:
		r.scanCalls++
		r.known = append(r.known, request.Known)
		if r.frameLimit > 0 {
			encoded, _ := json.Marshal(request)
			if len(encoded) > r.frameLimit {
				return nil, errors.New("scan frame too large")
			}
		}
		var files []core.KeepS3ScannedFile
		truncated := false
		for _, file := range r.scanned() {
			if file.Path <= request.After {
				continue
			}
			if r.scanLimit > 0 && len(files) >= r.scanLimit {
				truncated = true
				break
			}
			files = append(files, file)
		}
		rootID := r.rootID
		if rootID == "" {
			rootID = "fake-root-1"
		}
		result := core.RelayResponsePayloadKeepS3Scanned{RootID: rootID, Files: files, Truncated: truncated, SkippedInvalid: r.skippedInvalid}
		if r.afterScanPage != nil {
			r.afterScanPage(request.After)
		}
		if r.frameLimit > 0 {
			encoded, _ := json.Marshal(result)
			if len(encoded) > r.frameLimit {
				return nil, errors.New("scan response too large")
			}
		}
		return result, nil
	case core.RelayRequestKeepS3Upload:
		r.uploadCalls++
		if r.beforeUpload != nil {
			r.beforeUpload()
		}
		if r.frameLimit > 0 {
			encoded, _ := json.Marshal(request)
			if len(encoded) > r.frameLimit {
				return nil, errors.New("upload frame too large")
			}
		}
		if r.afterUpload != nil {
			defer r.afterUpload()
		}
		r.uploads = append(r.uploads, request)
		response := core.RelayResponsePayloadKeepS3Uploaded{}
		for _, item := range request.Uploads {
			if item.Path == r.failPath {
				return nil, errors.New("injected upload failure")
			}
			uploaded := core.KeepS3UploadedItem{Path: item.Path}
			if len(item.Parts) == 0 {
				if !r.changed[item.Path] {
					req, err := http.NewRequest(http.MethodPut, item.URL, bytes.NewReader(r.data[item.Path]))
					if err != nil {
						return nil, err
					}
					resp, err := r.httpClient.Do(req)
					if err != nil {
						return nil, err
					}
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						return nil, fmt.Errorf("single upload status %d", resp.StatusCode)
					}
					uploaded.ETag = resp.Header.Get("ETag")
				}
			} else {
				h := sha256.New()
				if len(item.HashState) > 0 {
					if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(item.HashState); err != nil {
						return nil, err
					}
				}
				for _, part := range item.Parts {
					end := part.Offset + part.Size
					if end > uint64(len(r.data[item.Path])) {
						return nil, errors.New("invalid fake part range")
					}
					_, _ = h.Write(r.data[item.Path][part.Offset:end])
					req, err := http.NewRequest(http.MethodPut, part.URL, bytes.NewReader(r.data[item.Path][part.Offset:end]))
					if err != nil {
						return nil, err
					}
					resp, err := r.httpClient.Do(req)
					if err != nil {
						return nil, err
					}
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						return nil, fmt.Errorf("part upload status %d", resp.StatusCode)
					}
					uploaded.Parts = append(uploaded.Parts, core.KeepS3UploadedPart{PartNumber: part.PartNumber, ETag: resp.Header.Get("ETag")})
					if r.changed[item.Path] {
						break
					}
				}
			}
			if len(item.Parts) > 0 && !item.Final && !r.changed[item.Path] {
				state, err := hStateForFake(item, r.data[item.Path])
				if err != nil {
					return nil, err
				}
				uploaded.HashState = state
			}
			uploaded.Changed = r.changed[item.Path]
			response.Uploads = append(response.Uploads, uploaded)
		}
		return response, nil
	default:
		return nil, fmt.Errorf("unexpected relay request %T", request)
	}
}

type ec2KeepS3TestFixture struct {
	controller        *Controller
	fake              *fakeKeepS3Server
	relay             *fakeKeepS3Relay
	session           core.SessionRecord
	template          core.TargetTemplateSshPodman
	locator           core.TargetsTargetLocator
	bucket            string
	credentialExports int
}

func newEc2KeepS3TestFixture(t *testing.T) *ec2KeepS3TestFixture {
	t.Helper()
	if !inRegistrationChild(t, "MJ_EC2_KEEP_S3_TEST") {
		return nil
	}
	return setupEc2KeepS3Fixture(t, newFakeKeepS3Server(t))
}

func setupEc2KeepS3Fixture(t *testing.T, fake *fakeKeepS3Server) *ec2KeepS3TestFixture {
	t.Helper()
	installIsolatedWriter(t)
	oldHooks := ec2KeepS3Hooks
	oldRegions := ec2KeepS3BucketRegions.regions
	ec2KeepS3BucketRegions.regions = map[struct{ endpoint, bucket string }]string{}
	fixture := &ec2KeepS3TestFixture{fake: fake, bucket: "mj-keep-" + fakeKeepS3Account + "-" + fakeKeepS3Region}
	ec2KeepS3Hooks.endpoint = fake.server.URL
	ec2KeepS3Hooks.httpClient = fake.server.Client()
	ec2KeepS3Hooks.executor = nil
	ec2KeepS3Hooks.now = func() time.Time { return time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC) }
	ec2KeepS3Hooks.multipartThreshold = 64 * 1024
	ec2KeepS3Hooks.partSize = 32 * 1024
	ec2KeepS3Hooks.loadConfig = func(context.Context, *string) (aws.Config, error) {
		fixture.credentialExports++
		return aws.Config{Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(fakeKeepS3AccessKey, fakeKeepS3Secret, fakeKeepS3Token))}, nil
	}
	ec2KeepS3Hooks.lookupEc2Host = core.LookupEc2HostForLocatorChecked
	t.Cleanup(func() {
		ec2KeepS3Hooks = oldHooks
		ec2KeepS3BucketRegions.regions = oldRegions
	})

	root := core.Ec2RecordsDir()
	op := strings.Repeat("a", 32)
	instance := "i-keep"
	record := Ec2Record{Operation: op, Target: "spot", Region: fakeKeepS3Region, Account: fakeKeepS3Account, InstanceID: &instance, State: Ec2RecordStateActive, Spot: true, LaunchSpec: &Ec2LaunchSpec{Runtime: "podman"}}
	if err := record.Save(root); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(root, op, "id_ed25519")
	ssh := core.SshConnection{Host: "example", IdentityFile: &key}
	config := core.DefaultConfig()
	config.Machines["spot"] = core.MachineSsh{SSH: ssh, WorkspacePrefix: "work"}
	template := core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: core.ContainerTemplate{Image: "image", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}}}
	config.Targets["spot"] = template
	session := core.SessionRecord{ID: "session", WorkspaceID: core.DefaultWorkspaceID, Title: "session", HarnessKind: core.HarnessKindCodex, LastProfile: "codex", BundleID: "project", TargetTemplateID: "spot", State: core.SessionStateRunning, CreatedAt: "2026-12-14T00:00:00Z", UpdatedAt: "2026-12-14T00:00:00Z"}
	session.Target = core.TargetLocatorSshPodman{Host: "example", ContainerID: "container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	locator, err := targets.BackendLocator(session.Target, &session, &config)
	if err != nil {
		t.Fatal(err)
	}
	fixture.controller = &Controller{Config: config}
	fixture.session = session
	fixture.template = template
	fixture.locator = locator
	fixture.relay = &fakeKeepS3Relay{protocol: core.RelayKeepS3Protocol, data: map[string][]byte{}, mtime: map[string]int64{}, changed: map[string]bool{}, httpClient: fake.server.Client()}
	return fixture
}

func (f *ec2KeepS3TestFixture) sync(t *testing.T) error {
	t.Helper()
	return f.controller.syncSessionKeepToS3(t.Context(), f.session.ID, f.relay)
}

func TestEc2KeepS3DisabledOldProtocolAndEmptyKeepAvoidAWS(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if f.relay.scanCalls != 1 || f.credentialExports != 0 || f.fake.callCount() != 0 {
		t.Fatalf("empty keep scan=%d credentials=%d S3=%d", f.relay.scanCalls, f.credentialExports, f.fake.callCount())
	}
	f.relay.protocol = core.RelayKeepS3Protocol - 1
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if f.relay.scanCalls != 1 {
		t.Fatal("old worker was scanned")
	}
	f.relay.protocol = core.RelayKeepS3Protocol
	enabled := false
	f.template.ContainerTemplate.KeepS3 = &enabled
	f.controller.Config.Targets["spot"] = f.template
	f.relay.data["ignored"] = []byte("not uploaded")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if f.relay.scanCalls != 1 || f.credentialExports != 0 || f.fake.callCount() != 0 {
		t.Fatal("disabled target performed keep S3 work")
	}
	originalLookup := ec2KeepS3Hooks.lookupEc2Host
	ec2KeepS3Hooks.lookupEc2Host = func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool, error) {
		return core.Ec2InstanceRef{}, false, nil
	}
	f.template.ContainerTemplate.KeepS3 = nil
	f.controller.Config.Targets["spot"] = f.template
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	ec2KeepS3Hooks.lookupEc2Host = originalLookup
	if f.relay.scanCalls != 1 {
		t.Fatal("non-EC2 target was scanned")
	}
}

func TestEc2KeepS3SyncCreatesBucketUploadsDiffsAndDeletes(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	small := bytes.Repeat([]byte("small"), 100)
	large := bytes.Repeat([]byte("large"), 20000)
	f.relay.data["small.txt"] = small
	f.relay.data["nested/large.bin"] = large
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	bucket := f.fake.snapshotBucket(f.bucket)
	if !strings.Contains(bucket.publicAccessBlock, "<BlockPublicAcls>true</BlockPublicAcls>") || !strings.Contains(bucket.encryption, "<SSEAlgorithm>AES256</SSEAlgorithm>") || !strings.Contains(bucket.lifecycle, "<DaysAfterInitiation>1</DaysAfterInitiation>") || !strings.Contains(bucket.tagging, "mjolnir:managed") || !strings.Contains(bucket.tagging, "mjolnir:purpose") {
		t.Fatalf("bucket settings were not applied: %+v", bucket)
	}
	prefix := testInstancePrefix(t, f.session.ID)
	if !bytes.Equal(bucket.objects[testKeepS3Key(prefix, small)], small) || !bytes.Equal(bucket.objects[testKeepS3Key(prefix, large)], large) {
		t.Fatal("uploaded object bytes differ")
	}
	if len(bucket.uploads) != 0 || f.relay.uploadCalls != 2 || f.fake.authFailures != 0 {
		t.Fatalf("uploads=%d calls=%d auth failures=%d", len(bucket.uploads), f.relay.uploadCalls, f.fake.authFailures)
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 2 {
		t.Fatalf("saved manifest %+v, %v", saved, err)
	}
	credentials, calls := f.credentialExports, f.fake.callCount()
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if f.credentialExports != credentials || f.fake.callCount() != calls || f.relay.uploadCalls != 2 {
		t.Fatal("unchanged resync reached AWS")
	}
	f.relay.mtime["small.txt"] = 99
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if f.credentialExports != credentials || f.fake.callCount() != calls {
		t.Fatal("metadata-only resync reached AWS")
	}
	delete(f.relay.data, "small.txt")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	bucket = f.fake.snapshotBucket(f.bucket)
	if _, found := bucket.objects[testKeepS3Key(prefix, small)]; found {
		t.Fatal("deleted local file remains in S3")
	}
	delete(f.relay.data, "nested/large.bin")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.LoadSessionKeepS3(f.session.ID); err != nil || saved != nil {
		t.Fatalf("empty manifest row remains: %+v %v", saved, err)
	}
}

func TestEc2KeepS3BucketCreationIsIdempotentAndConflictIsActionable(t *testing.T) {
	t.Run("already owned", func(t *testing.T) {
		f := newEc2KeepS3TestFixture(t)
		if f == nil {
			return
		}
		f.fake.createResult = "owned"
		f.fake.head404 = true
		f.relay.data["file"] = []byte("contents")
		if err := f.sync(t); err != nil {
			t.Fatal(err)
		}
		if f.fake.snapshotBucket(f.bucket).objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("contents"))] == nil {
			t.Fatal("idempotent create did not continue to upload")
		}
	})
	t.Run("owned by another account", func(t *testing.T) {
		f := newEc2KeepS3TestFixture(t)
		if f == nil {
			return
		}
		f.fake.createResult = "exists"
		f.relay.data["file"] = []byte("contents")
		err := f.sync(t)
		if err == nil || !strings.Contains(err.Error(), "keep_bucket") {
			t.Fatalf("bucket conflict error = %v", err)
		}
	})
}

func TestEc2KeepS3ChangedMultipartUploadAbortsAndKeepsPreviousManifest(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	old := store.KeepS3ManifestFile{Path: "large", Size: 3, MtimeNs: 1, Inode: 7, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("old"))), ETag: "old"}
	if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true, Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{old}}, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	f.fake.createBucket(f.bucket)
	f.relay.data["large"] = bytes.Repeat([]byte("x"), 100000)
	f.relay.changed["large"] = true
	if err := f.sync(t); err == nil {
		t.Fatal("expected retry error")
	}
	bucket := f.fake.snapshotBucket(f.bucket)
	if len(bucket.uploads) != 0 {
		t.Fatal("changed multipart upload was not aborted")
	}
	if _, found := bucket.objects[f.session.ID+"/large"]; found {
		t.Fatal("changed multipart upload was completed")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 1 || saved.Manifest.Files[0].SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("old"))) {
		t.Fatalf("previous manifest was not retained: %+v %v", saved, err)
	}
}

func TestEc2KeepS3CustomBucketUploadDoesNotCreateDefaultBucket(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	location := "s3://custom/prefix"
	f.template.ContainerTemplate.KeepBucket = &location
	f.controller.Config.Targets["spot"] = f.template
	f.fake.createBucket("custom")
	f.relay.data["file"] = []byte("contents")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if _, found := f.fake.buckets[f.bucket]; found {
		t.Fatal("default bucket was created for custom policy")
	}
	if !bytes.Equal(f.fake.snapshotBucket("custom").objects["prefix/"+testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("contents"))], []byte("contents")) {
		t.Fatal("custom bucket object is missing")
	}
}

func TestEc2KeepS3RestoreVerifiesEveryObjectAndRetainsManifestOnFailure(t *testing.T) {
	for _, failure := range []string{"", "corrupt", "500"} {
		t.Run(failure, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.fake.createBucket(f.bucket)
			prefix := f.session.ID + "/"
			objects := map[string][]byte{"one": []byte("first"), "nested/two": bytes.Repeat([]byte("second"), 100)}
			var files []store.KeepS3ManifestFile
			for path, body := range objects {
				hash := sha256.Sum256(body)
				files = append(files, store.KeepS3ManifestFile{Path: path, Size: uint64(len(body)), SHA256: hex.EncodeToString(hash[:])})
				f.fake.putObject(f.bucket, testKeepS3Key(prefix, body), body)
			}
			if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: prefix, Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true, Manifest: store.KeepS3Manifest{Files: files}, UpdatedAtMs: 1}); err != nil {
				t.Fatal(err)
			}
			f.fake.download500[testKeepS3Key(prefix, objects["one"])] = failure == "500"
			f.fake.corruptDownload[testKeepS3Key(prefix, objects["one"])] = failure == "corrupt"
			destination := filepath.Join(t.TempDir(), "checkout", ".mj", "keep", f.session.ID)
			workerStarted := false
			ec2KeepS3Hooks.restoreViaWorker = func(_ *core.TargetsTargetLocator, _ string, specJSON []byte, _ core.CommandExecutor) error {
				var spec checkpoint.KeepS3RestoreSpec
				if err := json.Unmarshal(specJSON, &spec); err != nil {
					return err
				}
				if err := checkpoint.RestoreKeepS3(t.Context(), &spec, f.fake.server.Client()); err != nil {
					return err
				}
				workerStarted = true
				return nil
			}
			err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, destination, nil)
			if failure == "" {
				if err != nil || !workerStarted {
					t.Fatalf("restore failed: %v", err)
				}
				for path, want := range objects {
					got, readErr := os.ReadFile(filepath.Join(destination, filepath.FromSlash(path)))
					if readErr != nil || !bytes.Equal(got, want) {
						t.Fatalf("restored %s: %v", path, readErr)
					}
				}
			} else {
				if err == nil || workerStarted {
					t.Fatalf("failed restore started worker: %v", err)
				}
				if _, statErr := os.Stat(filepath.Join(destination, "one")); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("failed restore published destination: %v", statErr)
				}
			}
			if saved, loadErr := store.LoadSessionKeepS3(f.session.ID); loadErr != nil || saved == nil {
				t.Fatalf("restore failure removed manifest: %+v %v", saved, loadErr)
			}
		})
	}
}

func TestEc2KeepS3DeleteAbortsUploadsAndMoveCleanupPreservesOnlySameDestination(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.fake.createBucket(f.bucket)
	prefix := f.session.ID + "/"
	for index := range 3 {
		body := []byte(fmt.Sprintf("data-%d", index))
		f.fake.putObject(f.bucket, testKeepS3Key(prefix, body), body)
	}
	f.fake.addUpload(f.bucket, "incomplete-1", testKeepS3Key(prefix, []byte("large-1")))
	f.fake.addUpload(f.bucket, "incomplete-2", testKeepS3Key(prefix, []byte("large-2")))
	manifest := store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{{Path: "file-0", Size: 4, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("hash")))}}}
	if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: prefix, Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true, Manifest: manifest, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := f.controller.CleanupSessionKeepS3AfterMove(t.Context(), f.session.ID, f.template, &f.locator, nil); err != nil {
		t.Fatal(err)
	}
	if f.credentialExports != 0 || len(f.fake.snapshotBucket(f.bucket).objects) != 3 {
		t.Fatal("same-destination Move deleted or contacted S3")
	}
	if _, err := store.RetireSessionKeepS3(f.session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := PurgeRetiredSessionKeepS3(t.Context(), f.session.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	bucket := f.fake.snapshotBucket(f.bucket)
	if len(bucket.objects) != 0 || len(bucket.uploads) != 0 {
		t.Fatalf("cleanup left objects=%d uploads=%d", len(bucket.objects), len(bucket.uploads))
	}
	if saved, err := store.LoadSessionKeepS3(f.session.ID); err != nil || saved != nil {
		t.Fatalf("cleanup left durable row: %+v %v", saved, err)
	}
	exports := f.credentialExports
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil || f.credentialExports != exports {
		t.Fatalf("idempotent cleanup exported credentials: %v", err)
	}
}

func TestEc2KeepS3SpotLossLeavesSavedPrefixIntact(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.fake.createBucket(f.bucket)
	f.fake.putObject(f.bucket, testKeepS3Key(f.session.ID+"/", []byte("retained")), []byte("retained"))
	if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true, Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{{Path: "evidence", Size: 8, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("hash")))}}}, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	// Spot fencing performs no intentional keep cleanup; only Resume may pull it.
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(f.fake.snapshotBucket(f.bucket).objects) != 1 || f.fake.callCount() != 0 {
		t.Fatalf("Spot loss changed keep state: %+v %v", saved, err)
	}
}

func TestEc2KeepS3ChangedSinglePutKeepsPreviousManifest(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	old := store.KeepS3ManifestFile{Path: "small", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("old"))), ETag: "old"}
	if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true, Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{old}}, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	f.fake.createBucket(f.bucket)
	f.relay.data["small"] = []byte("new")
	f.relay.changed["small"] = true
	if err := f.sync(t); err == nil {
		t.Fatal("expected retry error")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 1 || saved.Manifest.Files[0].SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("old"))) {
		t.Fatalf("previous manifest was not retained: %+v %v", saved, err)
	}
}

func TestEc2KeepS3MoveToDifferentDestinationCleanup(t *testing.T) {
	for _, destination := range []string{"different-bucket", "non-ec2", "disabled"} {
		t.Run(destination, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.fake.createBucket(f.bucket)
			f.fake.putObject(f.bucket, testKeepS3Key(f.session.ID+"/", []byte("old")), []byte("old"))
			if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true, Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{{Path: "evidence", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("hash")))}}}, UpdatedAtMs: 1}); err != nil {
				t.Fatal(err)
			}
			if destination == "different-bucket" {
				location := "s3://another/prefix"
				f.template.ContainerTemplate.KeepBucket = &location
			} else if destination == "non-ec2" {
				ec2KeepS3Hooks.lookupEc2Host = func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool, error) {
					return core.Ec2InstanceRef{}, false, nil
				}
			} else {
				disabled := false
				f.template.ContainerTemplate.KeepS3 = &disabled
			}
			if err := f.controller.CleanupSessionKeepS3AfterMove(t.Context(), f.session.ID, f.template, &f.locator, nil); err != nil {
				t.Fatal(err)
			}
			saved, err := store.LoadSessionKeepS3(f.session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if destination == "different-bucket" {
				if saved == nil || len(f.fake.snapshotBucket(f.bucket).objects) != 1 {
					t.Fatal("old destination was not preserved")
				}
				f.fake.createBucket("another")
				f.controller.Config.Targets["spot"] = f.template
				f.relay.data["evidence"] = []byte("new")
				if err := f.sync(t); err != nil {
					t.Fatal(err)
				}
				if len(f.fake.snapshotBucket(f.bucket).objects) != 0 || !bytes.Equal(f.fake.snapshotBucket("another").objects[testKeepS3Key("prefix/"+testInstancePrefix(t, f.session.ID), []byte("new"))], []byte("new")) {
					t.Fatal("new sync did not replace old destination")
				}
			} else {
				if saved == nil || !saved.Manifest.Retired || len(saved.Manifest.Files) != 0 {
					t.Fatalf("not retired: %+v", saved)
				}
				if _, err := PurgeRetiredSessionKeepS3(t.Context(), f.session.ID, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestEc2KeepS3ChangedUploadToNewDestinationPreservesOldManifest(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	oldBucket := "old-keep-bucket"
	f.fake.createBucket(oldBucket)
	f.fake.putObject(oldBucket, testKeepS3Key("old/", []byte("old")), []byte("old"))
	saved := &store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: oldBucket, Prefix: "old/", Region: fakeKeepS3Region, Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{{Path: "session", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("old")))}}}, UpdatedAtMs: 1}
	if err := store.SaveSessionKeepS3(saved); err != nil {
		t.Fatal(err)
	}
	f.relay.data["session"] = bytes.Repeat([]byte("new"), 30000)
	f.relay.changed["session"] = true
	if err := f.sync(t); err == nil {
		t.Fatal("expected retry error")
	}
	current, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || current == nil || current.Bucket != oldBucket || len(f.fake.snapshotBucket(oldBucket).objects) != 1 {
		t.Fatalf("old destination was not retained: %+v %v", current, err)
	}
}

func TestEc2KeepS3DeleteFailureRetainsDurableRecord(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.fake.createBucket(f.bucket)
	f.fake.putObject(f.bucket, testKeepS3Key(f.session.ID+"/", []byte("old")), []byte("old"))
	if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true, Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{{Path: "evidence", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("hash")))}}}, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	f.fake.list500 = true
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err == nil {
		t.Fatal("transient S3 failure was ignored")
	}
	if saved, err := store.LoadSessionKeepS3(f.session.ID); err != nil || saved == nil {
		t.Fatalf("failed cleanup removed durable row: %+v %v", saved, err)
	}
	if _, err := store.RetireSessionKeepS3(f.session.ID); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.LoadSessionKeepS3(f.session.ID); err != nil || saved == nil || len(saved.Manifest.Files) != 0 {
		t.Fatalf("suspend cleanup record: %+v %v", saved, err)
	}
	exports := f.credentialExports
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, filepath.Join(t.TempDir(), "keep"), nil); err != nil || f.credentialExports != exports {
		t.Fatal("empty record restored S3")
	}
	f.fake.list500 = false
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.LoadSessionKeepS3(f.session.ID); err != nil || saved != nil || len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatalf("retry: %+v %v", saved, err)
	}
}

func TestEc2KeepS3EmptySuccessRetainsCleanupRecord(t *testing.T) {
	for _, operation := range []string{"delete", "list"} {
		t.Run(operation, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.fake.createBucket(f.bucket)
			key := testKeepS3Key(f.session.ID+"/", []byte("retained"))
			f.fake.putObject(f.bucket, key, []byte("retained"))
			record := &store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true}
			if err := store.SaveSessionKeepS3(record); err != nil {
				t.Fatal(err)
			}
			f.fake.emptyDelete = operation == "delete"
			f.fake.emptyList = operation == "list"
			cleanupErr := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil)
			saved, err := store.LoadSessionKeepS3(f.session.ID)
			if cleanupErr == nil || err != nil || saved == nil {
				t.Fatalf("empty %s: cleanup=%v record=%+v load=%v", operation, cleanupErr, saved, err)
			}
			if _, ok := f.fake.snapshotBucket(f.bucket).objects[key]; !ok {
				t.Fatal("fixture unexpectedly deleted object")
			}
			f.fake.emptyDelete, f.fake.emptyList = false, false
			if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil {
				t.Fatal(err)
			}
			saved, err = store.LoadSessionKeepS3(f.session.ID)
			if err != nil || saved != nil || len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
				t.Fatalf("retry: record=%+v error=%v objects=%v", saved, err, f.fake.snapshotBucket(f.bucket).objects)
			}
		})
	}
}

func TestEc2KeepS3EmptyAfterDestinationChangeDeletesOldPrefix(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["evidence"] = []byte("old")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	delete(f.relay.data, "evidence")
	location := "s3://another/prefix"
	f.template.ContainerTemplate.KeepBucket = &location
	f.controller.Config.Targets["spot"] = f.template
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.LoadSessionKeepS3(f.session.ID); err != nil || saved != nil {
		t.Fatalf("row remains: %+v %v", saved, err)
	}
	if len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatal("old objects remain")
	}
}

func TestEc2KeepS3MoveFailureClearsRecord(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["evidence"] = []byte("old")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	f.fake.list500 = true
	ec2KeepS3Hooks.lookupEc2Host = func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool, error) {
		return core.Ec2InstanceRef{}, false, nil
	}
	if err := f.controller.CleanupSessionKeepS3AfterMove(t.Context(), f.session.ID, f.template, &f.locator, nil); err != nil {
		t.Fatalf("cleanup error: %v", err)
	}
	if saved, err := store.LoadSessionKeepS3(f.session.ID); err != nil || saved == nil || len(saved.Manifest.Files) != 0 {
		t.Fatalf("move cleanup record: %+v %v", saved, err)
	}
	exports := f.credentialExports
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, filepath.Join(t.TempDir(), "keep"), nil); err != nil || f.credentialExports != exports {
		t.Fatal("empty record restored S3")
	}
	f.fake.list500 = false
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.LoadSessionKeepS3(f.session.ID); err != nil || saved != nil || len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatalf("retry: %+v %v", saved, err)
	}
}

func TestEc2KeepS3DestroyFailureOrdering(t *testing.T) {
	skipLocalBareOnWindows(t)
	for _, mode := range []struct {
		name    string
		cleanup destroyCleanup
	}{{"required", destroyCleanupRequired}, {"best-effort", destroyCleanupBestEffort}} {
		t.Run(mode.name, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			sessionID := "0123456789abcdef0123456789abcdef"
			dir := t.TempDir()
			archive := WriteCheckpointGateArchive(dir, sessionID, 7)
			repository := CommittedRepository(t)
			workerRoot := filepath.Join(dir, sessionID)
			if err := os.MkdirAll(workerRoot, 0700); err != nil {
				t.Fatal(err)
			}
			c := runningManagedCloneController(repository, workerRoot, sessionID)
			c.State.Sessions.IndexMut(sessionID).Checkpoint = &archive
			PersistControllerFixture(&c)
			if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: sessionID, Bucket: f.bucket, Prefix: sessionID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true, Manifest: store.KeepS3Manifest{}, UpdatedAtMs: 1}); err != nil {
				t.Fatal(err)
			}
			f.fake.createBucket(f.bucket)
			f.fake.list500 = true
			outcome, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (DestroyOutcome, error) {
				return c.forceDestroySessionSteps(ctx, sessionID, core.ProcessExecutor{}, BranchDispositionKeep, store.DeleteSession, mode.cleanup, nil)
			})
			if mode.cleanup == destroyCleanupRequired {
				if err == nil {
					t.Fatal("required cleanup succeeded")
				}
				if !lifecycleAExists(archive.ArchivePath) {
					t.Fatal("checkpoint deleted")
				}
				if saved, e := store.LoadSessionKeepS3(sessionID); e != nil || saved == nil {
					t.Fatalf("record lost: %+v %v", saved, e)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if len(outcome.Warnings) == 0 || !strings.Contains(strings.Join(outcome.Warnings, " "), "s3://"+f.bucket+"/") {
					t.Fatalf("warnings: %v", outcome.Warnings)
				}
			}
		})
	}
}

func TestEc2KeepS3ExecutableMetadataWithoutUpload(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["script"] = []byte("content")
	f.relay.executable = map[string]bool{}
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	uploads, calls := f.relay.uploadCalls, f.fake.callCount()
	f.relay.executable["script"] = true
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 1 || !saved.Manifest.Files[0].Executable {
		t.Fatalf("manifest: %+v, %v", saved, err)
	}
	if f.relay.uploadCalls != uploads || f.fake.callCount() != calls {
		t.Fatal("metadata-only change reached S3")
	}
}

func testInstancePrefix(t *testing.T, sessionID string) string {
	t.Helper()
	id, err := store.DaemonInstanceID()
	requireNoError(t, err)
	return id + "/" + sessionID + "/"
}

func testKeepS3Key(prefix string, data []byte) string {
	sum := sha256.Sum256(data)
	return keepS3BlobKey(prefix, hex.EncodeToString(sum[:]))
}

func TestEc2KeepS3SharedBlobSurvivesRenameAndDeletion(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("shared")
	f.relay.data["b"] = []byte("shared")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	key := testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("shared"))
	if len(f.relay.uploads[0].Uploads) != 1 || len(f.fake.snapshotBucket(f.bucket).objects) != 1 {
		t.Fatal("shared blob uploaded more than once")
	}
	calls := f.fake.callCount()
	delete(f.relay.data, "a")
	f.relay.data["c"] = []byte("shared")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if f.fake.callCount() != calls {
		t.Fatal("rename reached S3")
	}
	delete(f.relay.data, "b")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.fake.snapshotBucket(f.bucket).objects[key]; !ok {
		t.Fatal("shared blob was deleted")
	}
	delete(f.relay.data, "c")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatal("unreferenced blob remains")
	}
}

func hStateForFake(item core.KeepS3UploadItem, data []byte) ([]byte, error) {
	h := sha256.New()
	if len(item.HashState) > 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(item.HashState); err != nil {
			return nil, err
		}
	}
	for _, part := range item.Parts {
		_, _ = h.Write(data[part.Offset : part.Offset+part.Size])
	}
	return h.(encoding.BinaryMarshaler).MarshalBinary()
}

func TestEc2KeepS3FailedUpdatePreservesPreviousSnapshot(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("old a")
	f.relay.data["b"] = []byte("old b")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	before, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("old a"))
	f.relay.data["a"] = []byte("new a")
	f.relay.data["b"] = []byte("new b")
	f.relay.failPath = "b"
	if err := f.sync(t); err == nil {
		t.Fatal("expected upload failure")
	}
	before.Manifest.PrunePending = true
	after, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("manifest changed: %+v %v", after, err)
	}
	if !bytes.Equal(f.fake.snapshotBucket(f.bucket).objects[oldKey], []byte("old a")) {
		t.Fatal("old blob changed")
	}
	dest := filepath.Join(t.TempDir(), "keep")
	ec2KeepS3Hooks.restoreViaWorker = func(_ *core.TargetsTargetLocator, _ string, body []byte, _ core.CommandExecutor) error {
		var spec checkpoint.KeepS3RestoreSpec
		if err := json.Unmarshal(body, &spec); err != nil {
			return err
		}
		return checkpoint.RestoreKeepS3(t.Context(), &spec, f.fake.server.Client())
	}
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, dest, nil); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a": "old a", "b": "old b"} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %s %v", name, got, err)
		}
	}
}

func TestEc2KeepS3CustomBucketRegion(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.fake.region = "eu-central-1"
	location := "s3://custom/prefix/"
	f.template.ContainerTemplate.KeepBucket = &location
	f.controller.Config.Targets["spot"] = f.template
	f.fake.createBucket("custom")
	f.relay.data["a"] = []byte("contents")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Region != "eu-central-1" {
		t.Fatalf("region: %+v %v", saved, err)
	}
	lookup := ec2KeepS3Hooks.lookupEc2Host
	ec2KeepS3Hooks.lookupEc2Host = func(locator *core.TargetsTargetLocator) (core.Ec2InstanceRef, bool, error) {
		ref, ok, err := lookup(locator)
		ref.Region = "ap-southeast-2"
		return ref, ok, err
	}
	f.relay.data["b"] = []byte("after move")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err = store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved.Region != "eu-central-1" {
		t.Fatalf("region after move: %+v %v", saved, err)
	}
	dest := filepath.Join(t.TempDir(), "keep")
	ec2KeepS3Hooks.restoreViaWorker = func(_ *core.TargetsTargetLocator, _ string, body []byte, _ core.CommandExecutor) error {
		var spec checkpoint.KeepS3RestoreSpec
		if err := json.Unmarshal(body, &spec); err != nil {
			return err
		}
		return checkpoint.RestoreKeepS3(t.Context(), &spec, f.fake.server.Client())
	}
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, dest, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "a")); err != nil || string(b) != "contents" {
		t.Fatalf("restore %s %v", b, err)
	}
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil {
		t.Fatal(err)
	}
	if f.fake.authFailures != 0 {
		t.Fatalf("signature failures: %d", f.fake.authFailures)
	}
}

func TestEc2KeepS3BatchesUploadAndRestore(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	ec2KeepS3Hooks.batchBytes = 8
	ec2KeepS3Hooks.multipartThreshold = 16
	ec2KeepS3Hooks.partSize = 8
	ec2KeepS3Hooks.maxFrameBytes = 1400
	f.relay.scanLimit = 1
	f.relay.frameLimit = ec2KeepS3Hooks.maxFrameBytes
	f.relay.data["a"] = []byte("small a")
	f.relay.data["b"] = []byte("small b")
	f.relay.data["c"] = bytes.Repeat([]byte("x"), 30)
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if f.relay.scanCalls < 3 || f.relay.uploadCalls < 5 || f.credentialExports < 1 {
		t.Fatalf("scans %d uploads %d exports %d", f.relay.scanCalls, f.relay.uploadCalls, f.credentialExports)
	}
	// The fixture's host is POSIX, so the controller derives the stage
	// directory beside the destination by POSIX rules; the stand-in worker
	// below restores on this machine. Spell the destination with slashes, as
	// a POSIX host would, so both sides read it the same on Windows.
	dest := filepath.ToSlash(filepath.Join(t.TempDir(), "keep"))
	restores := 0
	ec2KeepS3Hooks.restoreViaWorker = func(_ *core.TargetsTargetLocator, _ string, body []byte, _ core.CommandExecutor) error {
		restores++
		var spec checkpoint.KeepS3RestoreSpec
		if err := json.Unmarshal(body, &spec); err != nil {
			return err
		}
		err := checkpoint.RestoreKeepS3(t.Context(), &spec, f.fake.server.Client())
		return err
	}
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, dest, nil); err != nil {
		t.Fatal(err)
	}
	if restores < 3 || f.fake.authFailures != 0 {
		t.Fatalf("restore calls %d auth failures %d", restores, f.fake.authFailures)
	}
	for name, want := range f.relay.data {
		data, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || !bytes.Equal(data, want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestEc2KeepS3FirstFailedSyncTracksCleanup(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("first")
	f.relay.data["b"] = []byte("second")
	f.relay.failPath = "b"
	if err := f.sync(t); err == nil {
		t.Fatal("expected failed upload")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 0 {
		t.Fatalf("placeholder %+v %v", saved, err)
	}
	if len(f.fake.snapshotBucket(f.bucket).objects) != 1 {
		t.Fatal("expected one partially uploaded blob")
	}
	calls := 0
	oldRestore := ec2KeepS3Hooks.restoreViaWorker
	ec2KeepS3Hooks.restoreViaWorker = func(*core.TargetsTargetLocator, string, []byte, core.CommandExecutor) error {
		calls++
		return errors.New("unexpected restore")
	}
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, filepath.Join(t.TempDir(), "keep"), nil); err != nil || calls != 0 {
		t.Fatalf("placeholder restore: %v, calls=%d", err, calls)
	}
	ec2KeepS3Hooks.restoreViaWorker = oldRestore

	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil {
		t.Fatal(err)
	}
	saved, err = store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved != nil || len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatalf("cleanup %+v %v", saved, err)
	}
}

func TestEc2KeepS3FailedDestinationChangeTracksBoth(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("old a")
	f.relay.data["b"] = []byte("old b")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	f.fake.createBucket("other")
	location := "s3://other/prefix/"
	f.template.ContainerTemplate.KeepBucket = &location
	f.controller.Config.Targets["spot"] = f.template
	f.relay.data["a"] = []byte("new a")
	f.relay.data["b"] = []byte("new b")
	f.relay.failPath = "b"
	if err := f.sync(t); err == nil {
		t.Fatal("expected failed upload")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Bucket != f.bucket || len(saved.Manifest.PendingCleanup) != 1 {
		t.Fatalf("saved %+v %v", saved, err)
	}
	dest := filepath.Join(t.TempDir(), "keep")
	ec2KeepS3Hooks.restoreViaWorker = func(_ *core.TargetsTargetLocator, _ string, body []byte, _ core.CommandExecutor) error {
		var spec checkpoint.KeepS3RestoreSpec
		if err := json.Unmarshal(body, &spec); err != nil {
			return err
		}
		return checkpoint.RestoreKeepS3(t.Context(), &spec, f.fake.server.Client())
	}
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, dest, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dest, "a")); err != nil || string(b) != "old a" {
		t.Fatalf("restore %s %v", b, err)
	}
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.fake.snapshotBucket(f.bucket).objects) != 0 || len(f.fake.snapshotBucket("other").objects) != 0 {
		t.Fatal("partial destination remains")
	}
}

func TestEc2KeepS3EmptyRetryKeepsCleanupRecord(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("data")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	delete(f.relay.data, "a")
	f.fake.list500 = true
	if err := f.sync(t); err == nil {
		t.Fatal("expected cleanup failure")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 0 {
		t.Fatalf("saved %+v %v", saved, err)
	}
	f.fake.list500 = false
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err = store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved != nil || len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatalf("cleanup %+v %v", saved, err)
	}
}

func TestEc2KeepS3DuplicateRetriesUnchangedPath(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a.txt"] = []byte("same")
	f.relay.data["b.txt"] = []byte("same")
	f.relay.changed["a.txt"] = true
	if err := f.sync(t); err == nil {
		t.Fatal("expected retry error")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 1 || saved.Manifest.Files[0].Path != "b.txt" || f.relay.uploadCalls != 2 {
		t.Fatalf("saved %+v calls %d err %v", saved, f.relay.uploadCalls, err)
	}
}

func TestEc2KeepS3DeletesVersionsAndDeleteMarkers(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.fake.createBucket(f.bucket)
	bucket := f.fake.buckets[f.bucket]
	bucket.versioned = true
	bucket.versions = []s3ObjectVersion{{Key: testKeepS3Key(f.session.ID+"/", []byte("versioned")), VersionID: "v1"}, {Key: testKeepS3Key(f.session.ID+"/", []byte("versioned")), VersionID: "v2"}, {Key: testKeepS3Key(f.session.ID+"/", []byte("versioned")), VersionID: "v3", IsDeleteMarker: true}, {Key: "unrelated/x", VersionID: "outside"}}
	if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true}); err != nil {
		t.Fatal(err)
	}
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil {
		t.Fatal(err)
	}
	if len(bucket.versions) != 1 || bucket.versions[0].VersionID != "outside" {
		t.Fatalf("versions remain: %+v", bucket.versions)
	}
}

func TestEc2KeepS3VersioningPermissionPaths(t *testing.T) {
	for _, tc := range []struct {
		name                                               string
		versioned, denyVersioning, denyVersions, wantError bool
	}{
		{"double denied", false, true, true, true}, {"known versioned", true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.fake.createBucket(f.bucket)
			f.fake.buckets[f.bucket].versioned = tc.versioned
			f.fake.versionDenied = tc.denyVersioning
			f.fake.versionsDenied = tc.denyVersions
			f.fake.putObject(f.bucket, testKeepS3Key(f.session.ID+"/", []byte("data")), []byte("data"))
			if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true}); err != nil {
				t.Fatal(err)
			}
			err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil)
			if (err != nil) != tc.wantError {
				t.Fatalf("delete: %v", err)
			}
			record, err := store.LoadSessionKeepS3(f.session.ID)
			if err != nil || ((record != nil) != tc.wantError) {
				t.Fatalf("record %+v %v", record, err)
			}
		})
	}
}

func TestEc2KeepS3PendingCleanupRetriedAfterPromotion(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("old")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	f.fake.createBucket("other")
	location := "s3://other/prefix/"
	f.template.ContainerTemplate.KeepBucket = &location
	f.controller.Config.Targets["spot"] = f.template
	f.relay.data["a"] = []byte("new")
	f.relay.afterUpload = func() { f.fake.list500 = true }
	if err := f.sync(t); err == nil {
		t.Fatal("expected cleanup retry error")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Bucket != "other" || len(saved.Manifest.PendingCleanup) != 1 || saved.Manifest.PendingCleanup[0].Bucket != f.bucket {
		t.Fatalf("pending %+v %v", saved, err)
	}
	f.fake.list500 = false
	f.relay.afterUpload = nil
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err = store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.PendingCleanup) != 0 || len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatalf("after retry %+v %v", saved, err)
	}
}

func TestEc2KeepS3PruneNestedPrefixes(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.fake.createBucket("shared")
	bucket := f.fake.buckets["shared"]
	bucket.versioned = true
	a := "a/"
	b1 := a + "blobs/team/b/"
	b2 := a + "team/b/"
	keys := []string{testKeepS3Key(a, []byte("a")), testKeepS3Key(b1, []byte("b1")), testKeepS3Key(b2, []byte("b2"))}
	for i, key := range keys {
		bucket.objects[key] = []byte("object")
		bucket.versions = append(bucket.versions, s3ObjectVersion{Key: key, VersionID: fmt.Sprintf("v%d", i)}, s3ObjectVersion{Key: key, VersionID: fmt.Sprintf("d%d", i), IsDeleteMarker: true})
		f.fake.addUpload("shared", fmt.Sprintf("up%d", i), key)
	}
	dest := store.KeepS3Destination{Bucket: "shared", Prefix: a, Region: fakeKeepS3Region}
	if err := pruneKeepS3Destination(t.Context(), dest, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := bucket.objects[keys[0]]; ok {
		t.Fatalf("own object survived, versions=%+v delete=%s calls=%v", bucket.versions, f.fake.lastDelete, f.fake.calls)
	}
	for _, key := range keys[1:] {
		if _, ok := bucket.objects[key]; !ok {
			t.Fatal("nested object removed")
		}
	}
	if len(bucket.versions) != 4 || len(bucket.uploads) != 2 {
		t.Fatalf("versions %v uploads %v", bucket.versions, bucket.uploads)
	}
}

func TestEc2KeepS3VersionPermissionStrict(t *testing.T) {
	for _, test := range []struct {
		name         string
		denyVersions bool
	}{{"double denied", true}, {"null version", false}} {
		t.Run(test.name, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.fake.createBucket(f.bucket)
			f.fake.versionDenied = true
			f.fake.versionsDenied = test.denyVersions
			key := testKeepS3Key(f.session.ID+"/", []byte("x"))
			bucket := f.fake.buckets[f.bucket]
			bucket.objects[key] = []byte("x")
			bucket.versions = []s3ObjectVersion{{Key: key, VersionID: "null"}}
			if err := store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true}); err != nil {
				t.Fatal(err)
			}
			err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil)
			if test.denyVersions {
				if err == nil || f.fake.lastDelete != "" {
					t.Fatalf("cleanup %v delete %q", err, f.fake.lastDelete)
				}
				saved, _ := store.LoadSessionKeepS3(f.session.ID)
				if saved == nil {
					t.Fatal("lost cleanup record")
				}
			} else if err != nil || !strings.Contains(f.fake.lastDelete, "<VersionId>null</VersionId>") {
				t.Fatalf("cleanup %v delete %q", err, f.fake.lastDelete)
			}
		})
	}
}

func TestEc2KeepS3PruneRetryProtectsLiveHashes(t *testing.T) {
	for _, reintroduce := range []bool{false, true} {
		t.Run(fmt.Sprint(reintroduce), func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.relay.data["a"] = []byte("a")
			f.relay.data["b"] = []byte("b")
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			delete(f.relay.data, "a")
			f.fake.delete500 = true
			if err := f.sync(t); err == nil {
				t.Fatal("expected prune error")
			}
			saved, err := store.LoadSessionKeepS3(f.session.ID)
			if err != nil || saved == nil || !saved.Manifest.PrunePending {
				t.Fatalf("prune pending %+v %v", saved, err)
			}
			if reintroduce {
				f.relay.data["a"] = []byte("a")
			}
			f.fake.delete500 = false
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			saved, err = store.LoadSessionKeepS3(f.session.ID)
			if err != nil || saved.Manifest.PrunePending {
				t.Fatalf("prune still pending %+v %v", saved, err)
			}
			_, exists := f.fake.snapshotBucket(f.bucket).objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("a"))]
			if exists != reintroduce {
				t.Fatalf("live object exists=%v", exists)
			}
			calls := f.fake.callCount()
			if err := f.sync(t); err != nil || f.fake.callCount() != calls {
				t.Fatalf("unchanged sync reached AWS: %v", err)
			}
		})
	}
}

func TestEc2KeepS3UnstableScanPreservesPriorSnapshot(t *testing.T) {
	for _, scenario := range []string{"sole", "stable sibling", "destination change"} {
		t.Run(scenario, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.relay.data["a"] = []byte("old")
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			f.relay.unstable = map[string]bool{"a": true}
			f.relay.data["a"] = []byte("changed")
			if scenario == "stable sibling" {
				f.relay.data["b"] = []byte("new")
			}
			if scenario == "destination change" {
				f.fake.createBucket("other")
				loc := "s3://other/prefix"
				f.template.ContainerTemplate.KeepBucket = &loc
				f.controller.Config.Targets["spot"] = f.template
			}
			if err := f.sync(t); err == nil {
				t.Fatal("expected retry")
			}
			saved, err := store.LoadSessionKeepS3(f.session.ID)
			if err != nil || saved == nil || saved.Bucket != f.bucket {
				t.Fatalf("saved %+v %v", saved, err)
			}
			old := testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("old"))
			if _, ok := f.fake.snapshotBucket(f.bucket).objects[old]; !ok {
				t.Fatal("old blob removed")
			}
			if len(saved.Manifest.Files) == 0 || saved.Manifest.Files[0].Path != "a" || saved.Manifest.Files[0].SHA256 != strings.TrimPrefix(old, saved.Prefix+"blobs/") {
				t.Fatalf("old manifest %+v", saved.Manifest.Files)
			}
			if scenario == "stable sibling" && (len(saved.Manifest.Files) != 2 || saved.Manifest.Files[1].Path != "b") {
				t.Fatalf("stable file not committed %+v", saved.Manifest.Files)
			}
		})
	}
}

func TestEc2KeepS3ArchiveTemporaryStopPreservesKeep(t *testing.T) {
	for _, settlement := range []SuspendSettlement{SuspendSettlementTemporaryStop, SuspendSettlementSuspend} {
		t.Run(fmt.Sprint(settlement), func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			sessionID := "archive-session"
			dir := t.TempDir()
			root := filepath.Join(dir, sessionID)
			requireNoError(t, os.MkdirAll(root, 0700))
			controller := failedSubagentController(root, sessionID)
			metadata := WriteCheckpointGateArchive(dir, sessionID, 7)
			session := controller.State.Sessions.IndexMut(sessionID)
			session.State = core.SessionStateClosing
			session.Checkpoint = &metadata
			PersistControllerFixture(&controller)
			f.fake.createBucket(f.bucket)
			f.fake.putObject(f.bucket, testKeepS3Key(sessionID+"/", []byte("keep")), []byte("keep"))
			requireNoError(t, store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: sessionID, Bucket: f.bucket, Prefix: sessionID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true, Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{{Path: "x", SHA256: strings.TrimPrefix(testKeepS3Key(sessionID+"/", []byte("keep")), sessionID+"/blobs/")}}}}))
			_, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (bool, error) {
				return controller.destroyAfterVerifiedSourceWith(ctx, sessionID, verifiedSuspendSourceArchive{value: &metadata}, core.ProcessExecutor{}, func(*core.SessionRecord) error {
					if settlement.IsSuspendLike() {
						_, err := store.RetireSessionKeepS3(sessionID)
						return err
					}
					return nil
				}, settlement.IsSuspendLike())
			})
			requireNoError(t, err)
			saved, err := store.LoadSessionKeepS3(sessionID)
			requireNoError(t, err)
			retained := settlement == SuspendSettlementTemporaryStop
			if saved == nil || saved.Manifest.Retired == retained || len(f.fake.snapshotBucket(f.bucket).objects) != 1 {
				t.Fatalf("retained=%v saved=%+v", retained, saved)
			}
		})
	}
}

func TestEc2KeepS3OnlyNewUnstableFileDoesNotCreateRecord(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["new"] = []byte("changing")
	f.relay.unstable = map[string]bool{"new": true}
	if err := f.sync(t); err == nil {
		t.Fatal("expected retry error")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved != nil || f.credentialExports != 0 || f.fake.callCount() != 0 {
		t.Fatalf("saved=%+v error=%v credentials=%d calls=%d", saved, err, f.credentialExports, f.fake.callCount())
	}
}

func TestEc2KeepS3ExistingDefaultBucketSettingsSurviveRestart(t *testing.T) {
	for _, mode := range []string{"existing", "already owned"} {
		t.Run(mode, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.fake.createBucket(f.bucket)
			bucket := f.fake.buckets[f.bucket]
			bucket.encryption = "custom KMS"
			bucket.lifecycle = "custom lifecycle"
			bucket.tagging = "custom tags"
			bucket.publicAccessBlock = "custom policy"
			if mode == "already owned" {
				f.fake.head404 = true
				f.fake.createResult = "owned"
			}
			f.relay.data["a"] = []byte("data")
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			got := f.fake.snapshotBucket(f.bucket)
			if got.encryption != "custom KMS" || got.lifecycle != "custom lifecycle" || got.tagging != "custom tags" || got.publicAccessBlock != "custom policy" || len(got.objects) != 1 {
				t.Fatalf("bucket settings overwritten: %+v", got)
			}
		})
	}
}

func TestEc2KeepS3CrashDuringUploadMarksPruneBeforePut(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			if existing {
				f.relay.data["base"] = []byte("base")
				if err := f.sync(t); err != nil {
					t.Fatal(err)
				}
			}
			f.relay.data["a"] = []byte("abandoned")
			f.relay.data["b"] = []byte("b")
			f.relay.failPath = "b"
			f.relay.beforeUpload = func() {
				saved, err := store.LoadSessionKeepS3(f.session.ID)
				if err != nil || saved == nil || !saved.Manifest.PrunePending {
					t.Fatalf("prune not recorded before PUT: %+v %v", saved, err)
				}
			}
			if err := f.sync(t); err == nil {
				t.Fatal("expected interrupted upload")
			}
			saved, err := store.LoadSessionKeepS3(f.session.ID)
			if err != nil || saved == nil || !saved.Manifest.PrunePending {
				t.Fatalf("record %+v %v", saved, err)
			}
			abandoned := testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("abandoned"))
			if _, ok := f.fake.snapshotBucket(f.bucket).objects[abandoned]; !ok {
				t.Fatal("first PUT missing")
			}
			f.relay.failPath = ""
			f.relay.beforeUpload = nil
			f.relay.data["a"] = []byte("replacement")
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			saved, err = store.LoadSessionKeepS3(f.session.ID)
			if err != nil || saved.Manifest.PrunePending {
				t.Fatalf("prune not cleared: %+v %v", saved, err)
			}
			if _, ok := f.fake.snapshotBucket(f.bucket).objects[abandoned]; ok {
				t.Fatal("abandoned blob survived")
			}
		})
	}
}

func TestEc2KeepS3RetriedMigrationPrunesAbandonedBlob(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("old")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	f.fake.createBucket("other")
	location := "s3://other/prefix"
	f.template.ContainerTemplate.KeepBucket = &location
	f.controller.Config.Targets["spot"] = f.template
	f.relay.data["a"] = []byte("abandoned")
	f.relay.data["b"] = []byte("b")
	f.relay.failPath = "b"
	if err := f.sync(t); err == nil {
		t.Fatal("expected interrupted upload")
	}
	prefix := "prefix/" + testInstancePrefix(t, f.session.ID)
	key := testKeepS3Key(prefix, []byte("abandoned"))
	if _, ok := f.fake.snapshotBucket("other").objects[key]; !ok {
		t.Fatal("first PUT missing")
	}
	f.relay.failPath = ""
	f.relay.data["a"] = []byte("replacement")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Bucket != "other" || saved.Manifest.PrunePending || len(saved.Manifest.PendingCleanup) != 0 {
		t.Fatalf("saved %+v %v", saved, err)
	}
	if _, ok := f.fake.snapshotBucket("other").objects[key]; ok {
		t.Fatal("abandoned destination blob survived")
	}
	if len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatal("old destination not drained")
	}
}

func TestEc2KeepS3DisableRetiresSnapshot(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.relay.data["a"] = []byte("data")
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			enabled := false
			f.template.ContainerTemplate.KeepS3 = &enabled
			f.controller.Config.Targets["spot"] = f.template
			f.fake.list500 = fail
			f.relay.protocol = core.RelayKeepS3Protocol - 1
			scans := f.relay.scanCalls
			err := f.sync(t)
			if (err != nil) != fail || f.relay.scanCalls != scans {
				t.Fatalf("disable error=%v scans=%d", err, f.relay.scanCalls)
			}
			saved, err := store.LoadSessionKeepS3(f.session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if fail {
				if saved == nil || len(saved.Manifest.Files) != 0 || !saved.Manifest.PrunePending {
					t.Fatalf("cleanup record %+v", saved)
				}
				exports := f.credentialExports
				if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, filepath.Join(t.TempDir(), "keep"), nil); err != nil || f.credentialExports != exports {
					t.Fatal("empty record restored S3")
				}
				f.fake.list500 = false
				if err := f.sync(t); err != nil {
					t.Fatal(err)
				}
			} else if saved != nil {
				t.Fatalf("record remains %+v", saved)
			}
			saved, err = store.LoadSessionKeepS3(f.session.ID)
			if err != nil || saved != nil || len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
				t.Fatalf("retirement %+v %v", saved, err)
			}
		})
	}
}

func TestEc2KeepS3ReenableAfterFailedRetirementPrunesOldBlob(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("retired")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	oldKey := testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("retired"))
	disabled := false
	f.template.ContainerTemplate.KeepS3 = &disabled
	f.controller.Config.Targets["spot"] = f.template
	f.fake.list500 = true
	if err := f.sync(t); err == nil {
		t.Fatal("expected retirement failure")
	}
	enabled := true
	f.template.ContainerTemplate.KeepS3 = &enabled
	f.controller.Config.Targets["spot"] = f.template
	f.fake.list500 = false
	delete(f.relay.data, "a")
	f.relay.data["b"] = []byte("fresh")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.fake.snapshotBucket(f.bucket).objects[oldKey]; ok {
		t.Fatal("retired blob survived re-enable on same destination")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Manifest.PrunePending || len(saved.Manifest.Files) != 1 || saved.Manifest.Files[0].Path != "b" {
		t.Fatalf("saved %+v %v", saved, err)
	}
}

func TestEc2KeepS3SkippedUnsupportedFilenameStillSyncs(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.skippedInvalid = 1
	f.relay.data["good.txt"] = []byte("data")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 1 || saved.Manifest.Files[0].Path != "good.txt" {
		t.Fatalf("saved %+v %v", saved, err)
	}
}

func TestEc2KeepS3CleanAdditionAvoidsPruneListings(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("a")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	calls := f.fake.callCount()
	f.fake.mu.Lock()
	headBefore := f.fake.calls["HEAD "]
	getBefore := f.fake.calls["GET "]
	f.fake.mu.Unlock()
	f.relay.data["b"] = []byte("b")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	f.fake.mu.Lock()
	headAfter := f.fake.calls["HEAD "]
	getAfter := f.fake.calls["GET "]
	f.fake.mu.Unlock()
	if delta := f.fake.callCount() - calls; delta != 2 || headAfter-headBefore != 1 || getAfter != getBefore {
		t.Fatalf("clean addition made %d S3 calls (HEAD=%d, GET=%d), want one HEAD and one PUT with zero listings", delta, headAfter-headBefore, getAfter-getBefore)
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Manifest.PrunePending {
		t.Fatalf("prune pending %+v %v", saved, err)
	}
}

func TestEc2KeepS3StoppedCommitSurvivesCrashBeforeCleanup(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["a"] = []byte("data")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	stopped := f.session
	stopped.State = core.SessionStateStopped
	if err := store.SaveClosedSessionWithCloseKind(&stopped, core.CloseKindSuspend); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadSessionKeepS3(stopped.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 0 || !saved.Manifest.PrunePending {
		t.Fatalf("retired %+v %v", saved, err)
	}
	exports := f.credentialExports
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), stopped.ID, &f.locator, filepath.Join(t.TempDir(), "keep"), nil); err != nil || f.credentialExports != exports {
		t.Fatal("discarded snapshot restored")
	}
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), stopped.ID, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatal("cleanup left blobs")
	}
}

func TestEc2KeepS3RetiredMoveRecoveryFinishesCleanup(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.relay.data["a"] = []byte("data")
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			dest := f.session
			dest.TargetTemplateID = "local"
			dest.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), dest.ID)}
			runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
			dest.TargetRuntime = &runtime
			f.controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
			f.controller.State = core.NewStateState()
			f.controller.State.Sessions.Insert(dest.ID, dest)
			f.fake.list500 = fail
			op := core.MoveOperation{Phase: core.MovePhaseSourceRetired, Selection: core.MoveSelection{SessionID: dest.ID}}
			if err := f.controller.retireMoveSourceIfNeeded(t.Context(), &op, core.ProcessExecutor{}); err != nil {
				t.Fatal(err)
			}
			saved, err := store.LoadSessionKeepS3(dest.ID)
			if err != nil {
				t.Fatal(err)
			}
			if saved == nil || !saved.Manifest.Retired || len(saved.Manifest.Files) != 0 {
				t.Fatalf("record %+v", saved)
			}
			if _, err := PurgeRetiredSessionKeepS3(t.Context(), dest.ID, nil, nil); (err != nil) != fail {
				t.Fatalf("purge error: %v", err)
			}
			f.fake.list500 = false
			if _, err := PurgeRetiredSessionKeepS3(t.Context(), dest.ID, nil, nil); err != nil {
				t.Fatal(err)
			}
			if len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
				t.Fatal("cleanup left blobs")
			}
		})
	}
}

func TestEc2KeepS3BucketSetupRetriesAfterRestart(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.fake.lifecycleFail = true
	f.relay.data["a"] = []byte("data")
	if err := f.sync(t); err == nil {
		t.Fatal("expected setup failure")
	}
	policy, _, err := f.controller.resolveSessionKeepS3Policy(f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := json.Marshal([4]string{f.fake.server.URL, policy.ExpectedAccount, policy.Region, policy.Bucket})
	pending, err := store.HasPendingKeepS3BucketSetup(string(key))
	if err != nil || !pending {
		t.Fatalf("pending=%v %v", pending, err)
	}
	f.fake.lifecycleFail = false
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	pending, err = store.HasPendingKeepS3BucketSetup(string(key))
	if err != nil || pending {
		t.Fatalf("pending=%v %v", pending, err)
	}
	if f.fake.setupWrites < 7 || f.fake.createCalls != 1 {
		t.Fatalf("setup calls=%d creates=%d", f.fake.setupWrites, f.fake.createCalls)
	}
	writes := f.fake.setupWrites
	f.relay.data["b"] = []byte("new")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if f.fake.setupWrites != writes {
		t.Fatal("reconfigured previously completed bucket")
	}
}

func TestEc2KeepS3BucketSetupSerializesConcurrentCallers(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.fake.lifecycleStarted = make(chan struct{})
	f.fake.lifecycleRelease = make(chan struct{})
	defer func() {
		select {
		case <-f.fake.lifecycleRelease:
		default:
			close(f.fake.lifecycleRelease)
		}
	}()
	ec2KeepS3Hooks.loadConfig = func(context.Context, *string) (aws.Config, error) {
		return aws.Config{Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(fakeKeepS3AccessKey, fakeKeepS3Secret, fakeKeepS3Token))}, nil
	}
	secondSession := f.session
	secondSession.ID = "session-two"
	if err := store.SaveSession(&secondSession); err != nil {
		t.Fatal(err)
	}
	f.relay.data["a"] = []byte("first")
	secondRelay := &fakeKeepS3Relay{protocol: core.RelayKeepS3Protocol, data: map[string][]byte{"b": []byte("second")}, mtime: map[string]int64{}, changed: map[string]bool{}, httpClient: f.fake.server.Client()}
	first := make(chan error, 1)
	second := make(chan error, 1)
	started := make(chan struct{})
	go func() { first <- f.controller.syncSessionKeepToS3(t.Context(), f.session.ID, f.relay) }()
	select {
	case <-f.fake.lifecycleStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("bucket setup did not reach lifecycle")
	}
	go func() {
		close(started)
		second <- f.controller.syncSessionKeepToS3(t.Context(), secondSession.ID, secondRelay)
	}()
	<-started
	select {
	case err := <-second:
		t.Fatalf("second sync returned before setup: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(f.fake.lifecycleRelease)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if f.fake.createCalls != 1 || f.fake.setupWrites != 4 {
		t.Fatalf("creates=%d setup=%d", f.fake.createCalls, f.fake.setupWrites)
	}
	bucket := f.fake.snapshotBucket(f.bucket)
	if !bytes.Equal(bucket.objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("first"))], []byte("first")) || !bytes.Equal(bucket.objects[testKeepS3Key(testInstancePrefix(t, secondSession.ID), []byte("second"))], []byte("second")) {
		t.Fatal("both sessions did not upload")
	}
}

func TestEc2KeepS3BucketSetupDeniedDoesNotClaimExisting(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.fake.createResult = "denied"
	f.relay.data["a"] = []byte("data")
	if err := f.sync(t); err == nil {
		t.Fatal("expected denied")
	}
	policy, _, err := f.controller.resolveSessionKeepS3Policy(f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := json.Marshal([4]string{f.fake.server.URL, policy.ExpectedAccount, policy.Region, policy.Bucket})
	pending, err := store.HasPendingKeepS3BucketSetup(string(key))
	if err != nil || pending {
		t.Fatalf("pending=%v %v", pending, err)
	}
	f.fake.createResult = ""
	f.fake.createBucket(f.bucket)
	bucket := f.fake.buckets[f.bucket]
	bucket.encryption = "custom KMS"
	bucket.tagging = "admin"
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if bucket.encryption != "custom KMS" || bucket.tagging != "admin" || f.fake.setupWrites != 0 {
		t.Fatal("admin settings overwritten")
	}
}

func TestEc2KeepS3LostMultipartCreateReplyPrunesOrphan(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	live := []byte("live")
	f.relay.data["live"] = live
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	large := bytes.Repeat([]byte("multipart"), 10000)
	f.relay.data["large"] = large
	f.fake.loseCreateReply = true
	if err := f.sync(t); err == nil {
		t.Fatal("expected lost create reply to fail sync")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || !saved.Manifest.PrunePending {
		t.Fatalf("cleanup not persisted: %+v %v", saved, err)
	}
	bucket := f.fake.snapshotBucket(f.bucket)
	if f.fake.nextUpload != 1 || len(bucket.uploads) != 1 {
		t.Fatalf("create requests=%d orphan uploads=%v", f.fake.nextUpload, bucket.uploads)
	}
	for _, upload := range bucket.uploads {
		if upload.key != testKeepS3Key(testInstancePrefix(t, f.session.ID), large) {
			t.Fatalf("unexpected orphan key %q", upload.key)
		}
	}

	delete(f.relay.data, "large")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	bucket = f.fake.snapshotBucket(f.bucket)
	if len(bucket.uploads) != 0 || !bytes.Equal(bucket.objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), live)], live) {
		t.Fatalf("uploads=%v live object=%q", bucket.uploads, bucket.objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), live)])
	}
	saved, err = store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Manifest.PrunePending {
		t.Fatalf("cleanup not cleared: %+v %v", saved, err)
	}
	if f.fake.nextUpload != 1 {
		t.Fatalf("create requests=%d", f.fake.nextUpload)
	}
}

func TestEc2KeepS3PruneAbortsOrphanForLiveHash(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	data := []byte("live")
	f.relay.data["a"] = data
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	key := testKeepS3Key(testInstancePrefix(t, f.session.ID), data)
	f.fake.addUpload(f.bucket, "orphan", key)
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	saved.Manifest.PrunePending = true
	if err := store.SaveSessionKeepS3(saved); err != nil {
		t.Fatal(err)
	}
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	bucket := f.fake.snapshotBucket(f.bucket)
	if len(bucket.uploads) != 0 || !bytes.Equal(bucket.objects[key], data) {
		t.Fatalf("uploads=%v object=%q", bucket.uploads, bucket.objects[key])
	}
	saved, err = store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved.Manifest.PrunePending {
		t.Fatalf("pending %+v %v", saved, err)
	}
}

func TestEc2KeepS3UnchangedSnapshotRefreshesAWSProfile(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	current := "old-prof"
	lookup := ec2KeepS3Hooks.lookupEc2Host
	ec2KeepS3Hooks.lookupEc2Host = func(locator *core.TargetsTargetLocator) (core.Ec2InstanceRef, bool, error) {
		ref, ok, err := lookup(locator)
		ref.AwsProfile = &current
		return ref, ok, err
	}
	var exports []string
	ec2KeepS3Hooks.loadConfig = func(_ context.Context, profile *string) (aws.Config, error) {
		if profile == nil {
			exports = append(exports, "")
		} else {
			exports = append(exports, *profile)
		}
		return aws.Config{Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(fakeKeepS3AccessKey, fakeKeepS3Secret, fakeKeepS3Token))}, nil
	}
	f.relay.data["a"] = []byte("data")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	calls := f.fake.callCount()
	current = "new-prof"
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	if f.fake.callCount() != calls {
		t.Fatal("unchanged metadata reached S3")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved.AwsProfile == nil || *saved.AwsProfile != "new-prof" {
		t.Fatalf("record %+v %v", saved, err)
	}
	ec2KeepS3Hooks.restoreViaWorker = func(*core.TargetsTargetLocator, string, []byte, core.CommandExecutor) error { return nil }
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, filepath.Join(t.TempDir(), "keep"), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil {
		t.Fatal(err)
	}
	if len(exports) < 3 || exports[len(exports)-1] != "new-prof" || exports[len(exports)-2] != "new-prof" {
		t.Fatalf("profiles %v", exports)
	}
}

func TestEc2KeepS3BucketSetupLockCancellation(t *testing.T) {
	key := ec2KeepS3BucketKey{bucket: "cancelled-test"}
	unlock, err := lockDefaultKeepBucket(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := lockDefaultKeepBucket(ctx, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("lock cancellation: %v", err)
	}
}

func TestEc2KeepS3RejectsCrossPageManifestCollision(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["original"] = []byte("old")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	before, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil {
		t.Fatal(err)
	}
	delete(f.relay.data, "original")
	f.relay.data["reports"] = []byte("one")
	f.relay.data["reports-old"] = []byte("two")
	f.relay.data["reports/latest.txt"] = []byte("three")
	f.relay.scanLimit = 1
	if err := f.sync(t); err == nil {
		t.Fatal("accepted colliding manifest")
	}
	after, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || after == nil || !slices.Equal(after.Manifest.Files, before.Manifest.Files) || !after.Manifest.PrunePending {
		t.Fatalf("prior snapshot changed: %+v %v", after, err)
	}
	delete(f.relay.data, "reports")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	after, err = store.LoadSessionKeepS3(f.session.ID)
	if err != nil || after == nil || len(after.Manifest.Files) != 2 || after.Manifest.PrunePending {
		t.Fatalf("clean rescan %+v %v", after, err)
	}
}

func TestEc2KeepS3UnreadableEntries(t *testing.T) {
	for _, scenario := range []string{"sibling and deletion", "new only", "protected switch", "unrelated switch", "retire deleted"} {
		t.Run(scenario, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			if scenario != "new only" {
				f.relay.data["a/old"] = []byte("old")
				f.relay.data["deleted"] = []byte("deleted")
				if err := f.sync(t); err != nil {
					t.Fatal(err)
				}
			}
			f.relay.extraScanned = []core.KeepS3ScannedFile{{Path: "a/", Unreadable: true}}
			switch scenario {
			case "sibling and deletion":
				delete(f.relay.data, "a/old")
				delete(f.relay.data, "deleted")
				f.relay.data["readable"] = []byte("new")
			case "new only":
				f.relay.extraScanned = []core.KeepS3ScannedFile{{Path: "new", Unreadable: true}}
			case "protected switch":
				delete(f.relay.data, "a/old")
				delete(f.relay.data, "deleted")
				f.fake.createBucket("other")
				loc := "s3://other/prefix"
				f.template.ContainerTemplate.KeepBucket = &loc
				f.controller.Config.Targets["spot"] = f.template
			case "unrelated switch":
				f.relay.extraScanned = []core.KeepS3ScannedFile{{Path: "new", Unreadable: true}}
				f.fake.createBucket("other")
				loc := "s3://other/prefix"
				f.template.ContainerTemplate.KeepBucket = &loc
				f.controller.Config.Targets["spot"] = f.template
			case "retire deleted":
				delete(f.relay.data, "a/old")
				delete(f.relay.data, "deleted")
				f.relay.extraScanned = []core.KeepS3ScannedFile{{Path: "new", Unreadable: true}}
			}
			calls := f.fake.callCount()
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			saved, err := store.LoadSessionKeepS3(f.session.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "new only":
				if saved != nil || f.fake.callCount() != calls {
					t.Fatal("unreadable new file contacted AWS")
				}
			case "protected switch":
				if saved == nil || saved.Bucket != f.bucket || len(saved.Manifest.Files) != 1 {
					t.Fatalf("old snapshot not retained %+v", saved)
				}
			case "unrelated switch":
				if saved == nil || saved.Bucket != "other" {
					t.Fatalf("switch not promoted %+v", saved)
				}
			case "retire deleted":
				if saved != nil {
					t.Fatalf("removed snapshot retained %+v", saved)
				}
			case "sibling and deletion":
				if saved == nil || len(saved.Manifest.Files) != 2 || saved.Manifest.Files[0].Path != "a/old" || saved.Manifest.Files[1].Path != "readable" {
					t.Fatalf("incorrect manifest %+v", saved)
				}
				if _, ok := f.fake.snapshotBucket(f.bucket).objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("deleted"))]; ok {
					t.Fatal("deleted blob retained")
				}
			}
		})
	}
}

func TestEc2KeepS3RejectsMalformedScanBeforeAWS(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.extraScanned = []core.KeepS3ScannedFile{{Path: "file", Size: 1, SHA256: "../../bad"}}
	if err := f.sync(t); err == nil {
		t.Fatal("accepted invalid hash")
	}
	if f.fake.callCount() != 0 || f.credentialExports != 0 {
		t.Fatal("invalid scan reached AWS")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved != nil {
		t.Fatalf("record %+v %v", saved, err)
	}
}

func TestEc2KeepS3UnreadableReplacements(t *testing.T) {
	for _, tc := range []struct{ old, marker string }{{"out", "out/"}, {"out/a.txt", "out"}} {
		t.Run(strings.ReplaceAll(tc.old, "/", "_"), func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			f.relay.data[tc.old] = []byte("old")
			f.relay.data["out-2"] = []byte("deleted")
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			delete(f.relay.data, tc.old)
			delete(f.relay.data, "out-2")
			f.relay.extraScanned = []core.KeepS3ScannedFile{{Path: tc.marker, Unreadable: true}}
			if err := f.sync(t); err != nil {
				t.Fatal(err)
			}
			saved, err := store.LoadSessionKeepS3(f.session.ID)
			if err != nil || saved == nil || len(saved.Manifest.Files) != 1 || saved.Manifest.Files[0].Path != tc.old {
				t.Fatalf("snapshot: %+v %v", saved, err)
			}
			if _, ok := f.fake.snapshotBucket(f.bucket).objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("old"))]; !ok {
				t.Fatal("protected blob deleted")
			}
		})
	}
}

func TestEc2KeepS3LookupFailurePreservesSnapshot(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["file"] = []byte("data")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	ec2KeepS3Hooks.lookupEc2Host = func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool, error) {
		return core.Ec2InstanceRef{}, false, errors.New("bad EC2 record")
	}
	before := f.fake.callCount()
	if err := f.sync(t); err == nil {
		t.Fatal("sync ignored lookup error")
	}
	if err := f.controller.CleanupSessionKeepS3AfterMove(t.Context(), f.session.ID, f.template, &f.locator, nil); err == nil {
		t.Fatal("move ignored lookup error")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 1 || f.fake.callCount() != before {
		t.Fatalf("lost snapshot: %+v %v", saved, err)
	}
}

func TestEc2KeepS3DeferredDestinationSyncsReadableFiles(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["secret"] = []byte("secret")
	f.relay.data["notes"] = []byte("old notes")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	f.fake.createBucket("other")
	loc := "s3://other/prefix"
	f.template.ContainerTemplate.KeepBucket = &loc
	f.controller.Config.Targets["spot"] = f.template
	delete(f.relay.data, "secret")
	f.relay.extraScanned = []core.KeepS3ScannedFile{{Path: "secret", Unreadable: true}}
	f.relay.data["notes"] = []byte("new notes")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Bucket != f.bucket || len(saved.Manifest.Files) != 2 {
		t.Fatalf("deferred: %+v %v", saved, err)
	}
	if _, ok := f.fake.snapshotBucket(f.bucket).objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("new notes"))]; !ok {
		t.Fatal("updated notes not uploaded")
	}
	f.relay.extraScanned = nil
	f.relay.data["secret"] = []byte("secret")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err = store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Bucket != "other" || len(saved.Manifest.Files) != 2 {
		t.Fatalf("migrated: %+v %v", saved, err)
	}
	if len(f.fake.snapshotBucket(f.bucket).objects) != 0 {
		t.Fatal("old bucket not drained")
	}
}

type keepS3BlockingTransport struct {
	base    http.RoundTripper
	started chan struct{}
}

func (b keepS3BlockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Query().Has("delete") {
		close(b.started)
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	return b.base.RoundTrip(req)
}

func TestEc2KeepS3RetiredPurgePreemptedAndActiveProtected(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["data"] = []byte("contents")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	calls := f.fake.callCount()
	if busy, err := PurgeRetiredSessionKeepS3(t.Context(), f.session.ID, gate, nil); err != nil || busy || f.fake.callCount() != calls {
		t.Fatalf("active purge: %v %v", busy, err)
	}
	if _, err := store.RetireSessionKeepS3(f.session.ID); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan error, 1)
	originalClient := ec2KeepS3Hooks.httpClient
	ec2KeepS3Hooks.httpClient = &http.Client{Transport: keepS3BlockingTransport{base: http.DefaultTransport, started: started}}
	go func() { _, err := PurgeRetiredSessionKeepS3(t.Context(), f.session.ID, gate, nil); done <- err }()
	<-started
	if busy, err := PurgeRetiredSessionKeepS3(t.Context(), f.session.ID, gate, nil); !busy || err != nil {
		t.Fatalf("busy %v %v", busy, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	guard, err := gate.ProjectMemorySyncSlot(f.session.ID).Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	guard.Release()
	if err := <-done; err == nil {
		t.Fatal("purge was not cancelled")
	}
	ec2KeepS3Hooks.httpClient = originalClient
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || !saved.Manifest.Retired {
		t.Fatalf("row %+v %v", saved, err)
	}
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	saved, err = store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Manifest.Retired {
		t.Fatalf("reactivation %+v %v", saved, err)
	}
	if busy, err := PurgeRetiredSessionKeepS3(t.Context(), f.session.ID, gate, nil); busy || err != nil {
		t.Fatalf("active purge: %v %v", busy, err)
	}
	if len(f.fake.snapshotBucket(f.bucket).objects) != 1 {
		t.Fatal("active blob deleted")
	}
}

func TestEc2KeepS3SkipsBorrowedChildrenAndAllowsStandaloneChild(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	parentID := f.session.ID
	f.controller.State.Sessions.Insert(parentID, f.session)
	f.controller.State.EnvironmentOwners.Insert(parentID, parentID)

	borrowedLocator := f.session
	borrowedLocator.ID = "borrowed-locator-child"
	borrowedLocator.Target = core.TargetLocatorSshPodman{
		Host:             "example",
		ContainerID:      "container",
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		BorrowedFrom:     &parentID,
	}
	if err := store.SaveSession(&borrowedLocator); err != nil {
		t.Fatal(err)
	}

	borrowedState := f.session
	borrowedState.ID = "borrowed-state-child"
	if err := store.SaveSession(&borrowedState); err != nil {
		t.Fatal(err)
	}
	f.controller.State.Sessions.Insert(borrowedState.ID, borrowedState)
	f.controller.State.EnvironmentOwners.Insert(borrowedState.ID, parentID)

	standalone := f.session
	standalone.ID = "standalone-child"
	if err := store.SaveSession(&standalone); err != nil {
		t.Fatal(err)
	}
	f.controller.State.Sessions.Insert(standalone.ID, standalone)
	f.controller.State.EnvironmentOwners.Insert(standalone.ID, standalone.ID)

	f.relay.data["artifact"] = []byte("evidence")
	for _, id := range []string{borrowedLocator.ID, borrowedState.ID} {
		if err := f.controller.syncSessionKeepToS3(t.Context(), id, f.relay); err != nil {
			t.Fatalf("%s sync failed: %v", id, err)
		}
		saved, err := store.LoadSessionKeepS3(id)
		if err != nil || saved != nil {
			t.Fatalf("%s unexpectedly saved keep record: %+v %v", id, saved, err)
		}
	}
	if f.relay.scanCalls != 0 || f.credentialExports != 0 || f.fake.callCount() != 0 {
		t.Fatalf("borrowed children touched relay or AWS: scan=%d creds=%d s3=%d", f.relay.scanCalls, f.credentialExports, f.fake.callCount())
	}

	if err := f.controller.syncSessionKeepToS3(t.Context(), standalone.ID, f.relay); err != nil {
		t.Fatalf("standalone sync failed: %v", err)
	}
	saved, err := store.LoadSessionKeepS3(standalone.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 1 || saved.Manifest.Files[0].Path != "artifact" {
		t.Fatalf("standalone keep record missing: %+v %v", saved, err)
	}
}

func TestEc2KeepS3UnstableDirectoryPreservesSubtreeSnapshot(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["reports/a.txt"] = []byte("report-a")
	f.relay.data["reports/nested/b.txt"] = []byte("report-b")
	f.relay.data["sibling.txt"] = []byte("v1")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	delete(f.relay.data, "reports/a.txt")
	delete(f.relay.data, "reports/nested/b.txt")
	f.relay.data["sibling.txt"] = []byte("v2")
	f.relay.extraScanned = []core.KeepS3ScannedFile{{Path: "reports/", Unstable: true}}
	if err := f.sync(t); err == nil {
		t.Fatal("expected retryable error for unstable directory")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 3 {
		t.Fatalf("expected subtree preserved alongside updated sibling: %+v %v", saved, err)
	}
	objects := f.fake.snapshotBucket(f.bucket).objects
	for _, content := range [][]byte{[]byte("report-a"), []byte("report-b"), []byte("v2")} {
		if _, ok := objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), content)]; !ok {
			t.Fatalf("missing blob for %q", content)
		}
	}

	// Fast path (no uploads): unstable directory still retains subtree without pruning.
	if err := f.sync(t); err == nil {
		t.Fatal("expected retryable error on fast path")
	}
	if len(f.fake.snapshotBucket(f.bucket).objects) != 3 {
		t.Fatal("fast path pruned blobs under unstable directory")
	}
}

func TestEc2KeepS3RecreatesExternallyDeletedEmptyDefaultBucket(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["first"] = []byte("one")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	delete(f.relay.data, "first")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	f.fake.mu.Lock()
	delete(f.fake.buckets, f.bucket)
	f.fake.mu.Unlock()

	f.relay.data["second"] = []byte("two")
	if err := f.sync(t); err != nil {
		t.Fatalf("sync after external empty bucket deletion failed: %v", err)
	}
	if f.fake.createCalls != 2 {
		t.Fatalf("expected bucket recreation, createCalls=%d", f.fake.createCalls)
	}
	got := f.fake.snapshotBucket(f.bucket)
	if got.encryption == "" || got.lifecycle == "" || got.publicAccessBlock == "" || got.tagging == "" {
		t.Fatalf("recreated bucket missing setup: %+v", got)
	}
	if _, ok := got.objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), []byte("two"))]; !ok {
		t.Fatal("new blob missing from recreated bucket")
	}
}

func TestEc2KeepS3PagedScanRejectsRootReplacement(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	f.relay.data["m"] = []byte("middle")
	f.relay.data["z"] = []byte("last")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	f.relay.scanLimit = 1
	f.relay.afterScanPage = func(after string) {
		if after == "" {
			f.relay.data = map[string][]byte{"a": []byte("replacement")}
			f.relay.rootID = "fake-root-2"
		}
	}
	if err := f.sync(t); err == nil {
		t.Fatal("expected paged scan to fail after keep root replacement")
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || len(saved.Manifest.Files) != 2 || saved.Manifest.Files[0].Path != "m" || saved.Manifest.Files[1].Path != "z" {
		t.Fatalf("manifest modified after root replacement: %+v %v", saved, err)
	}
	objects := f.fake.snapshotBucket(f.bucket).objects
	for _, content := range [][]byte{[]byte("middle"), []byte("last")} {
		if _, ok := objects[testKeepS3Key(testInstancePrefix(t, f.session.ID), content)]; !ok {
			t.Fatalf("pruned blob for %q after root replacement", content)
		}
	}
}

func TestKeepS3ConfigReportsMFAWithoutProviderDiagnostics(t *testing.T) {
	old := ec2KeepS3Hooks.loadConfig
	defer func() { ec2KeepS3Hooks.loadConfig = old }()
	ec2KeepS3Hooks.loadConfig = func(context.Context, *string) (aws.Config, error) {
		return aws.Config{}, fmt.Errorf("private details: %w", targets.ErrAWSProfileMFA)
	}
	if _, err := new(keepS3CredSession).client(t.Context()); err != targets.ErrAWSProfileMFA {
		t.Fatalf("upload config error = %v", err)
	}
	if err := deleteKeepS3Destination(t.Context(), store.KeepS3Destination{}); err != targets.ErrAWSProfileMFA {
		t.Fatalf("prune config error = %v", err)
	}
}

func TestEc2KeepS3CredentialErrorsRetainCleanupRecord(t *testing.T) {
	for _, tc := range keepS3CredentialFailureCases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newEc2KeepS3TestFixture(t)
			if f == nil {
				return
			}
			record := &store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: f.bucket, Prefix: f.session.ID + "/", Region: fakeKeepS3Region, Account: fakeKeepS3Account, IsDefaultBucket: true}
			if err := store.SaveSessionKeepS3(record); err != nil {
				t.Fatal(err)
			}
			provider := tc.provider(t)
			ec2KeepS3Hooks.loadConfig = func(context.Context, *string) (aws.Config, error) {
				return aws.Config{Credentials: provider}, nil
			}
			if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err == nil {
				t.Fatal("credential failure accepted as successful cleanup")
			}
			saved, err := store.LoadSessionKeepS3(f.session.ID)
			if err != nil || saved == nil {
				t.Fatalf("cleanup row lost: %+v %v", saved, err)
			}
		})
	}
}

// A custom bucket can be in a different region from the profile's AssumeRole endpoint.
func TestEc2KeepS3AssumeRoleUsesProfileRegionForAllOperations(t *testing.T) {
	f := newEc2KeepS3TestFixture(t)
	if f == nil {
		return
	}
	const profileRegion = "eu-west-1"
	const bucketRegion = "eu-central-1"
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config")
	credentialsFile := filepath.Join(dir, "credentials")
	config := `[profile keep-role]
region = eu-west-1
role_arn = arn:aws:iam::123456789012:role/test
source_profile = source
`
	if err := os.WriteFile(configFile, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentialsFile, []byte("[source]\naws_access_key_id = sourcekey\naws_secret_access_key = sourcesecret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stsMu sync.Mutex
	var stsAuth []string
	stsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stsMu.Lock()
		stsAuth = append(stsAuth, r.Header.Get("Authorization"))
		stsMu.Unlock()
		if err := r.ParseForm(); err != nil || r.Form.Get("Action") != "AssumeRole" {
			t.Errorf("invalid STS request: %v %v", r.Form, err)
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = fmt.Fprintf(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>%s</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`, fakeKeepS3AccessKey, fakeKeepS3Secret, fakeKeepS3Token)
	}))
	defer stsServer.Close()
	for k, v := range map[string]string{"AWS_CONFIG_FILE": configFile, "AWS_SHARED_CREDENTIALS_FILE": credentialsFile, "AWS_EC2_METADATA_DISABLED": "true", "AWS_ENDPOINT_URL_STS": stsServer.URL, "AWS_REGION": "", "AWS_DEFAULT_REGION": "", "AWS_PROFILE": "", "AWS_DEFAULT_PROFILE": "", "AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "", "AWS_WEB_IDENTITY_TOKEN_FILE": "", "AWS_ROLE_ARN": "", "AWS_CONTAINER_CREDENTIALS_FULL_URI": "", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "", "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS": "false"} {
		t.Setenv(k, v)
	}
	ec2KeepS3Hooks.loadConfig = targets.LoadAWSProfileConfig
	profile := "keep-role"
	lookup := ec2KeepS3Hooks.lookupEc2Host
	ec2KeepS3Hooks.lookupEc2Host = func(locator *core.TargetsTargetLocator) (core.Ec2InstanceRef, bool, error) {
		ref, ok, err := lookup(locator)
		ref.AwsProfile = &profile
		return ref, ok, err
	}
	f.fake.region = bucketRegion
	location := "s3://custom/prefix/"
	f.template.ContainerTemplate.KeepBucket = &location
	f.controller.Config.Targets["spot"] = f.template
	f.fake.createBucket("custom")
	f.relay.data["a"] = []byte("contents")
	if err := f.sync(t); err != nil {
		t.Fatal(err)
	}
	stsMu.Lock()
	afterSync := len(stsAuth)
	stsMu.Unlock()
	if afterSync == 0 {
		t.Fatal("sync did not assume role")
	}
	for _, request := range f.relay.uploads {
		for _, item := range request.Uploads {
			u, err := url.Parse(item.URL)
			if err != nil || !strings.Contains(u.Query().Get("X-Amz-Credential"), "/"+bucketRegion+"/s3/") {
				t.Fatalf("upload S3 region: %v %v", u, err)
			}
		}
	}
	saved, err := store.LoadSessionKeepS3(f.session.ID)
	if err != nil || saved == nil || saved.Region != bucketRegion {
		t.Fatalf("saved destination: %+v %v", saved, err)
	}
	dest := filepath.ToSlash(filepath.Join(dir, "restored"))
	ec2KeepS3Hooks.restoreViaWorker = func(_ *core.TargetsTargetLocator, _ string, body []byte, _ core.CommandExecutor) error {
		var spec checkpoint.KeepS3RestoreSpec
		if err := json.Unmarshal(body, &spec); err != nil {
			return err
		}
		for _, file := range spec.Files {
			u, err := url.Parse(file.URL)
			if err != nil || !strings.Contains(u.Query().Get("X-Amz-Credential"), "/"+bucketRegion+"/s3/") {
				return fmt.Errorf("restore S3 region: %v %v", u, err)
			}
		}
		return checkpoint.RestoreKeepS3(t.Context(), &spec, f.fake.server.Client())
	}
	if err := f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, dest, nil); err != nil {
		t.Fatal(err)
	}
	stsMu.Lock()
	afterRestore := len(stsAuth)
	stsMu.Unlock()
	if afterRestore <= afterSync {
		t.Fatal("restore did not assume role")
	}
	got, err := os.ReadFile(filepath.Join(dest, "a"))
	if err != nil || string(got) != "contents" {
		t.Fatalf("restore %q: %v", got, err)
	}
	beforeDelete := f.fake.callCount()
	if err := f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil); err != nil {
		t.Fatal(err)
	}
	if f.fake.callCount() <= beforeDelete || len(f.fake.snapshotBucket("custom").objects) != 0 || f.fake.authFailures != 0 {
		t.Fatalf("cleanup calls=%d auth failures=%d", f.fake.callCount()-beforeDelete, f.fake.authFailures)
	}
	stsMu.Lock()
	defer stsMu.Unlock()
	if len(stsAuth) <= afterRestore {
		t.Fatal("cleanup did not assume role")
	}
	for _, auth := range stsAuth {
		if !strings.Contains(auth, "Credential=sourcekey/") || !strings.Contains(auth, "/"+profileRegion+"/sts/") {
			t.Fatalf("incorrect STS signing region or identity: %s", auth)
		}
	}
}

// The writer belongs to one instance at a time. Reopen each store in turn
// against the same bucket, as two daemons with copies of a session would.
func TestEc2KeepS3SeparateInstances(t *testing.T) {
	if !inRegistrationChild(t, "MJ_EC2_KEEP_S3_TEST") {
		return
	}
	fake := newFakeKeepS3Server(t)
	fake.createBucket("shared")
	first, second := t.TempDir(), t.TempDir()
	open := func(t *testing.T, root string) *ec2KeepS3TestFixture {
		t.Helper()
		t.Setenv("MJ_DATA_DIR", root)
		f := setupEc2KeepS3Fixture(t, fake)
		f.template.ContainerTemplate.KeepBucket = ctlStr("s3://shared/base")
		f.controller.Config.Targets["spot"] = f.template
		return f
	}
	upload := func(t *testing.T, root, content string) string {
		t.Helper()
		f := open(t, root)
		f.relay.data["file"] = []byte(content)
		requireNoError(t, f.sync(t))
		saved, err := store.LoadSessionKeepS3(f.session.ID)
		requireNoError(t, err)
		want := "base/" + testInstancePrefix(t, f.session.ID)
		if saved == nil || saved.Prefix != want {
			t.Fatalf("saved %+v, want %q", saved, want)
		}
		return want
	}
	var a, b string
	t.Run("first", func(t *testing.T) { a = upload(t, first, "original") })
	t.Run("second", func(t *testing.T) { b = upload(t, second, "copy") })
	if a == b || len(fake.snapshotBucket("shared").objects) != 2 {
		t.Fatalf("overlapping snapshots %q and %q", a, b)
	}
	t.Run("delete first", func(t *testing.T) {
		f := open(t, first)
		requireNoError(t, f.controller.DeleteSessionKeepFromS3(t.Context(), f.session.ID, nil))
		objects := fake.snapshotBucket("shared").objects
		if len(objects) != 1 || string(objects[testKeepS3Key(b, []byte("copy"))]) != "copy" {
			t.Fatalf("remaining objects %v", objects)
		}
	})
	t.Run("restore second", func(t *testing.T) {
		f := open(t, second)
		ec2KeepS3Hooks.restoreViaWorker = func(_ *core.TargetsTargetLocator, _ string, raw []byte, _ core.CommandExecutor) error {
			var spec checkpoint.KeepS3RestoreSpec
			if err := json.Unmarshal(raw, &spec); err != nil {
				return err
			}
			return checkpoint.RestoreKeepS3(t.Context(), &spec, fake.server.Client())
		}
		dest := filepath.Join(t.TempDir(), "checkout", ".mj", "keep", f.session.ID)
		requireNoError(t, f.controller.RestoreSessionKeepFromS3(t.Context(), f.session.ID, &f.locator, dest, nil))
		got, err := os.ReadFile(filepath.Join(dest, "file"))
		requireNoError(t, err)
		if string(got) != "copy" {
			t.Fatalf("restored %q", got)
		}
	})
	t.Run("legacy", func(t *testing.T) {
		f := open(t, t.TempDir())
		prefix := "base/" + f.session.ID + "/"
		requireNoError(t, store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: f.session.ID, Bucket: "shared", Prefix: prefix, Region: fakeKeepS3Region, Account: fakeKeepS3Account}))
		f.relay.data["file"] = []byte("legacy")
		requireNoError(t, f.sync(t))
		saved, err := store.LoadSessionKeepS3(f.session.ID)
		requireNoError(t, err)
		if saved == nil || saved.Prefix != prefix || string(fake.snapshotBucket("shared").objects[testKeepS3Key(prefix, []byte("legacy"))]) != "legacy" {
			t.Fatalf("legacy prefix changed: %+v", saved)
		}
	})
}
