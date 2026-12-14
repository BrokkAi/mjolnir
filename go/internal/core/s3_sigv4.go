package core

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// S3Credentials are resolved on the daemon and never sent to a worker.
type S3Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expiration      *time.Time
}

func (S3Credentials) String() string         { return "S3Credentials{redacted}" } //l10n:ignore debug formatting
func (c S3Credentials) GoString() string     { return c.String() }
func (c S3Credentials) LogValue() slog.Value { return slog.StringValue(c.String()) }

// S3Client performs S3 control operations with daemon-owned credentials.
type S3Client struct {
	Region        string
	Endpoint      string
	Credentials   S3Credentials
	ExpectedOwner string
	HTTPClient    *http.Client
	Now           func() time.Time
}

func (S3Client) String() string         { return "S3Client{redacted}" } //l10n:ignore debug formatting
func (c S3Client) GoString() string     { return c.String() }
func (c S3Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

type S3CompletedPart struct {
	PartNumber int
	ETag       string
}
type S3MultipartUpload struct {
	Key      string
	UploadID string
}
type S3Error struct {
	Status  int
	Code    string
	Message string
}

func (e *S3Error) Error() string {
	return fmt.Sprintf("S3 request failed (HTTP %d, code %s)", e.Status, e.Code)
}
func (c *S3Client) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}
func s3encode(s string, slash bool) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		x := s[i]
		if x >= 'a' && x <= 'z' || x >= 'A' && x <= 'Z' || x >= '0' && x <= '9' || strings.ContainsRune("-_.~", rune(x)) || slash && x == '/' {
			b.WriteByte(x)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[x>>4])
			b.WriteByte(hex[x&15])
		}
	}
	return b.String()
}
func s3query(q url.Values) string {
	var entries []string
	for k, vals := range q {
		for _, v := range vals {
			entries = append(entries, s3encode(k, false)+"="+s3encode(v, false))
		}
	}
	sort.Strings(entries)
	return strings.Join(entries, "&")
}
func s3Domain(region string) string {
	if strings.HasPrefix(region, "cn-") {
		return "amazonaws.com.cn"
	}
	return "amazonaws.com"
}

func (c *S3Client) objectURL(bucket, key string) (*url.URL, error) {
	var endpoint string
	if c.Endpoint != "" {
		endpoint = c.Endpoint
	} else if strings.Contains(bucket, ".") {
		endpoint = "https://s3." + c.Region + "." + s3Domain(c.Region)
	} else {
		endpoint = "https://" + bucket + ".s3." + c.Region + "." + s3Domain(c.Region)
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid S3 endpoint")
	}
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	if c.Endpoint != "" || strings.Contains(bucket, ".") {
		path += "/" + s3encode(bucket, false)
	}
	path += "/" + s3encode(key, true)
	decoded, err := url.PathUnescape(path)
	if err != nil {
		return nil, errors.New("invalid S3 path")
	}
	u.Path = decoded
	u.RawPath = path
	return u, nil
}
func s3hash(s []byte) string { h := sha256.Sum256(s); return hex.EncodeToString(h[:]) }
func s3hmac(key []byte, s string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(s))
	return h.Sum(nil)
}
func (c *S3Client) signingKey(date string) []byte {
	k := s3hmac([]byte("AWS4"+c.Credentials.SecretAccessKey), date)
	k = s3hmac(k, c.Region)
	k = s3hmac(k, "s3")
	return s3hmac(k, "aws4_request")
}
func (c *S3Client) scope(t time.Time) string {
	return t.Format("20060102") + "/" + c.Region + "/s3/aws4_request"
}
func (c *S3Client) signature(t time.Time, canonical string) string {
	scope := c.scope(t)
	str := "AWS4-HMAC-SHA256\n" + t.Format("20060102T150405Z") + "\n" + scope + "\n" + s3hash([]byte(canonical))
	return hex.EncodeToString(s3hmac(c.signingKey(t.Format("20060102")), str))
}
func (c *S3Client) presign(method, bucket, key string, query url.Values, duration time.Duration) (string, error) {
	t := c.now()
	seconds := int64(duration / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	if seconds > 900 {
		seconds = 900
	}
	if c.Credentials.Expiration != nil {
		remain := int64(c.Credentials.Expiration.Sub(t)/time.Second) - 30
		if remain < 1 {
			return "", errors.New("AWS credentials expire too soon")
		}
		if seconds > remain {
			seconds = remain
		}
	}
	u, err := c.objectURL(bucket, key)
	if err != nil {
		return "", err
	}
	if query == nil {
		query = url.Values{}
	}
	query.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	query.Set("X-Amz-Credential", c.Credentials.AccessKeyID+"/"+c.scope(t))
	query.Set("X-Amz-Date", t.Format("20060102T150405Z"))
	query.Set("X-Amz-Expires", strconv.FormatInt(seconds, 10))
	query.Set("X-Amz-SignedHeaders", "host")
	if c.Credentials.SessionToken != "" {
		query.Set("X-Amz-Security-Token", c.Credentials.SessionToken)
	}
	if c.ExpectedOwner != "" {
		query.Set("x-amz-expected-bucket-owner", c.ExpectedOwner)
	}
	canonical := method + "\n" + u.EscapedPath() + "\n" + s3query(query) + "\nhost:" + u.Host + "\n\nhost\nUNSIGNED-PAYLOAD"
	query.Set("X-Amz-Signature", c.signature(t, canonical))
	u.RawQuery = s3query(query)
	return u.String(), nil
}
func (c *S3Client) PresignGetObject(bucket, key string, duration time.Duration) (string, error) {
	return c.presign(http.MethodGet, bucket, key, nil, duration)
}
func (c *S3Client) PresignPutObject(bucket, key string, duration time.Duration) (string, error) {
	return c.presign(http.MethodPut, bucket, key, nil, duration)
}
func (c *S3Client) PresignUploadPart(bucket, key, uploadID string, part int, duration time.Duration) (string, error) {
	return c.presign(http.MethodPut, bucket, key, url.Values{"uploadId": {uploadID}, "partNumber": {strconv.Itoa(part)}}, duration)
}

func (c *S3Client) request(ctx context.Context, method, bucket, key string, query url.Values, body []byte, md5Required bool) ([]byte, error) {
	return c.requestWithResponse(ctx, method, bucket, key, query, body, md5Required, nil)
}

func (c *S3Client) requestWithResponse(ctx context.Context, method, bucket, key string, query url.Values, body []byte, md5Required bool, observe func(*http.Response)) ([]byte, error) {
	u, err := c.objectURL(bucket, key)
	if err != nil {
		return nil, err
	}
	u.RawQuery = s3query(query)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid S3 request")
	}
	t := c.now()
	hash := s3hash(body)
	req.Header.Set("X-Amz-Date", t.Format("20060102T150405Z"))
	req.Header.Set("X-Amz-Content-Sha256", hash)
	if c.Credentials.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", c.Credentials.SessionToken)
	}
	if c.ExpectedOwner != "" {
		req.Header.Set("X-Amz-Expected-Bucket-Owner", c.ExpectedOwner)
	}
	if md5Required {
		sum := md5.Sum(body)
		req.Header.Set("Content-Md5", base64.StdEncoding.EncodeToString(sum[:]))
	}
	names := []string{"host"}
	headers := map[string]string{"host": u.Host}
	for name, values := range req.Header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-") || lower == "content-md5" {
			names = append(names, lower)
			headers[lower] = strings.Join(values, ",")
		}
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, name := range names {
		canonHeaders.WriteString(name + ":" + strings.Join(strings.Fields(headers[name]), " ") + "\n")
	}
	signed := strings.Join(names, ";")
	canonical := method + "\n" + u.EscapedPath() + "\n" + u.RawQuery + "\n" + canonHeaders.String() + "\n" + signed + "\n" + hash
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.Credentials.AccessKeyID+"/"+c.scope(t)+", SignedHeaders="+signed+", Signature="+c.signature(t, canonical))
	var client http.Client
	if c.HTTPClient != nil {
		client = *c.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("S3 request failed")
	}
	defer resp.Body.Close()
	if observe != nil {
		observe(resp)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.New("could not read S3 response")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var result struct {
			Code string `xml:"Code"`
		}
		_ = xml.Unmarshal(data, &result)
		// AWS error text and reflected values can contain presigned URLs or secrets.
		return nil, &S3Error{Status: resp.StatusCode, Code: c.errorCode(result.Code), Message: "S3 request failed"}
	}
	return data, nil
}

// ResolveBucketRegion probes a bucket without following redirects or trusting an invalid header.
func (c *S3Client) ResolveBucketRegion(ctx context.Context, bucket string) (string, error) {
	var region string
	var status int
	_, err := c.requestWithResponse(ctx, http.MethodHead, bucket, "", nil, nil, false, func(resp *http.Response) {
		region = strings.TrimSpace(resp.Header.Get("X-Amz-Bucket-Region"))
		status = resp.StatusCode
	})
	valid := len(region) > 0 && len(region) <= 64
	for i := 0; i < len(region); i++ {
		ch := region[i]
		alnum := ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9'
		if !alnum && (ch != '-' || i == 0 || i == len(region)-1) {
			valid = false
		}
	}
	if status == http.StatusNotFound {
		return "", &S3Error{Status: status, Code: "NoSuchBucket", Message: "S3 request failed"}
	}
	if valid {
		return region, nil
	}
	if status >= 200 && status < 300 && region == "" {
		return c.Region, nil
	}
	if err != nil {
		return "", err
	}
	return "", &S3Error{Status: status, Code: "InvalidBucketRegion", Message: "S3 request failed"}
}

func (c *S3Client) HeadBucket(ctx context.Context, bucket string) error {
	_, e := c.request(ctx, http.MethodHead, bucket, "", nil, nil, false)
	return e
}
func (c *S3Client) CreateBucket(ctx context.Context, bucket string) error {
	var body []byte
	if c.Region != "us-east-1" {
		body = []byte("<CreateBucketConfiguration xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><LocationConstraint>" + s3xml(c.Region) + "</LocationConstraint></CreateBucketConfiguration>")
	}
	_, e := c.request(ctx, http.MethodPut, bucket, "", nil, body, false)
	return e
}
func s3xml(value string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}
func (c *S3Client) PutPublicAccessBlock(ctx context.Context, bucket string) error {
	body := []byte("<PublicAccessBlockConfiguration xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><BlockPublicAcls>true</BlockPublicAcls><IgnorePublicAcls>true</IgnorePublicAcls><BlockPublicPolicy>true</BlockPublicPolicy><RestrictPublicBuckets>true</RestrictPublicBuckets></PublicAccessBlockConfiguration>")
	_, e := c.request(ctx, http.MethodPut, bucket, "", url.Values{"publicAccessBlock": {""}}, body, true)
	return e
}
func (c *S3Client) PutBucketEncryption(ctx context.Context, bucket string) error {
	body := []byte("<ServerSideEncryptionConfiguration xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><Rule><ApplyServerSideEncryptionByDefault><SSEAlgorithm>AES256</SSEAlgorithm></ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>")
	_, e := c.request(ctx, http.MethodPut, bucket, "", url.Values{"encryption": {""}}, body, false)
	return e
}
func (c *S3Client) PutBucketLifecycleConfiguration(ctx context.Context, bucket string) error {
	body := []byte("<LifecycleConfiguration xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><Rule><ID>abort-incomplete-multipart</ID><Filter><Prefix></Prefix></Filter><Status>Enabled</Status><AbortIncompleteMultipartUpload><DaysAfterInitiation>1</DaysAfterInitiation></AbortIncompleteMultipartUpload></Rule></LifecycleConfiguration>")
	_, e := c.request(ctx, http.MethodPut, bucket, "", url.Values{"lifecycle": {""}}, body, true)
	return e
}
func (c *S3Client) PutBucketTagging(ctx context.Context, bucket string, tags map[string]string) error {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("<Tagging xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><TagSet>")
	for _, k := range keys {
		b.WriteString("<Tag><Key>" + s3xml(k) + "</Key><Value>" + s3xml(tags[k]) + "</Value></Tag>")
	}
	b.WriteString("</TagSet></Tagging>")
	_, e := c.request(ctx, http.MethodPut, bucket, "", url.Values{"tagging": {""}}, []byte(b.String()), true)
	return e
}
func (c *S3Client) CreateMultipartUpload(ctx context.Context, bucket, key string) (string, error) {
	data, e := c.request(ctx, http.MethodPost, bucket, key, url.Values{"uploads": {""}}, nil, false)
	if e != nil {
		return "", e
	}
	var v struct {
		UploadID string `xml:"UploadId"`
	}
	if xml.Unmarshal(data, &v) != nil || v.UploadID == "" {
		return "", errors.New("invalid S3 multipart response")
	}
	return v.UploadID, nil
}
func (c *S3Client) CompleteMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []S3CompletedPart) error {
	var b strings.Builder
	b.WriteString("<CompleteMultipartUpload>")
	for _, p := range parts {
		fmt.Fprintf(&b, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", p.PartNumber, s3xml(p.ETag))
	}
	b.WriteString("</CompleteMultipartUpload>")
	data, e := c.request(ctx, http.MethodPost, bucket, key, url.Values{"uploadId": {uploadID}}, []byte(b.String()), false)
	if e != nil {
		return e
	}
	var result struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
	}
	if xml.Unmarshal(data, &result) != nil {
		return errors.New("invalid S3 multipart completion response")
	}
	if result.XMLName.Local == "Error" {
		return &S3Error{Status: 200, Code: c.errorCode(result.Code), Message: "S3 multipart completion failed"}
	}
	return nil
}
func (c *S3Client) AbortMultipartUpload(ctx context.Context, bucket, key, uploadID string) error {
	_, e := c.request(ctx, http.MethodDelete, bucket, key, url.Values{"uploadId": {uploadID}}, nil, false)
	return e
}
func (c *S3Client) ListObjectsV2(ctx context.Context, bucket, prefix string) ([]string, error) {
	var keys []string
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		data, e := c.request(ctx, http.MethodGet, bucket, "", q, nil, false)
		if e != nil {
			return nil, e
		}
		var v struct {
			Contents []struct {
				Key string `xml:"Key"`
			} `xml:"Contents"`
			Truncated bool   `xml:"IsTruncated"`
			Next      string `xml:"NextContinuationToken"`
		}
		if xml.Unmarshal(data, &v) != nil {
			return nil, errors.New("invalid S3 list response")
		}
		for _, o := range v.Contents {
			keys = append(keys, o.Key)
		}
		if !v.Truncated {
			return keys, nil
		}
		if v.Next == "" || v.Next == token {
			return nil, errors.New("invalid S3 continuation token")
		}
		token = v.Next
	}
}
func (c *S3Client) ListMultipartUploads(ctx context.Context, bucket, prefix string) ([]S3MultipartUpload, error) {
	var uploads []S3MultipartUpload
	keyMarker, idMarker := "", ""
	for {
		q := url.Values{"uploads": {""}, "prefix": {prefix}}
		if keyMarker != "" {
			q.Set("key-marker", keyMarker)
		}
		if idMarker != "" {
			q.Set("upload-id-marker", idMarker)
		}
		data, e := c.request(ctx, http.MethodGet, bucket, "", q, nil, false)
		if e != nil {
			return nil, e
		}
		var v struct {
			Uploads []struct {
				Key      string `xml:"Key"`
				UploadID string `xml:"UploadId"`
			} `xml:"Upload"`
			Truncated bool   `xml:"IsTruncated"`
			NextKey   string `xml:"NextKeyMarker"`
			NextID    string `xml:"NextUploadIdMarker"`
		}
		if xml.Unmarshal(data, &v) != nil {
			return nil, errors.New("invalid S3 multipart list response")
		}
		for _, u := range v.Uploads {
			uploads = append(uploads, S3MultipartUpload{Key: u.Key, UploadID: u.UploadID})
		}
		if !v.Truncated {
			return uploads, nil
		}
		if v.NextKey == "" || v.NextKey == keyMarker && v.NextID == idMarker {
			return nil, errors.New("invalid S3 multipart marker")
		}
		keyMarker, idMarker = v.NextKey, v.NextID
	}
}

type S3ObjectVersion struct {
	Key            string
	VersionID      string
	IsDeleteMarker bool
}

func (c *S3Client) GetBucketVersioning(ctx context.Context, bucket string) (string, error) {
	data, err := c.request(ctx, http.MethodGet, bucket, "", url.Values{"versioning": {""}}, nil, false)
	if err != nil {
		return "", err
	}
	var result struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
		Status  string   `xml:"Status"`
	}
	if xml.Unmarshal(data, &result) != nil || (result.Status != "" && result.Status != "Enabled" && result.Status != "Suspended") {
		return "", errors.New("invalid S3 versioning response")
	}
	return result.Status, nil
}

func (c *S3Client) ListObjectVersions(ctx context.Context, bucket, prefix string) ([]S3ObjectVersion, error) {
	var result []S3ObjectVersion
	key, id := "", ""
	seen := map[struct{ key, id string }]bool{}
	for {
		query := url.Values{"versions": {""}, "prefix": {prefix}}
		if key != "" {
			query.Set("key-marker", key)
		}
		if id != "" {
			query.Set("version-id-marker", id)
		}
		data, err := c.request(ctx, http.MethodGet, bucket, "", query, nil, false)
		if err != nil {
			return nil, err
		}
		var page struct {
			XMLName  xml.Name `xml:"ListVersionsResult"`
			Versions []struct {
				Key string `xml:"Key"`
				ID  string `xml:"VersionId"`
			} `xml:"Version"`
			Markers []struct {
				Key string `xml:"Key"`
				ID  string `xml:"VersionId"`
			} `xml:"DeleteMarker"`
			Truncated bool   `xml:"IsTruncated"`
			NextKey   string `xml:"NextKeyMarker"`
			NextID    string `xml:"NextVersionIdMarker"`
		}
		if xml.Unmarshal(data, &page) != nil {
			return nil, errors.New("invalid S3 version list response")
		}
		for _, v := range page.Versions {
			result = append(result, S3ObjectVersion{Key: v.Key, VersionID: v.ID})
		}
		for _, v := range page.Markers {
			result = append(result, S3ObjectVersion{Key: v.Key, VersionID: v.ID, IsDeleteMarker: true})
		}
		if !page.Truncated {
			return result, nil
		}
		next := struct{ key, id string }{page.NextKey, page.NextID}
		if next.key == "" || next.key < key || (next.key == key && next.id == id) || seen[next] {
			return nil, errors.New("invalid S3 version list marker")
		}
		seen[next] = true
		key, id = next.key, next.id
	}
}

func (c *S3Client) DeleteObjects(ctx context.Context, bucket string, keys []string) error {
	versions := make([]S3ObjectVersion, 0, len(keys))
	for _, key := range keys {
		versions = append(versions, S3ObjectVersion{Key: key})
	}
	return c.DeleteObjectVersions(ctx, bucket, versions)
}
func (c *S3Client) DeleteObjectVersions(ctx context.Context, bucket string, versions []S3ObjectVersion) error {
	for len(versions) > 0 {
		n := min(1000, len(versions))
		var b strings.Builder
		b.WriteString("<Delete><Quiet>true</Quiet>")
		for _, item := range versions[:n] {
			b.WriteString("<Object><Key>" + s3xml(item.Key) + "</Key>")
			if item.VersionID != "" {
				b.WriteString("<VersionId>" + s3xml(item.VersionID) + "</VersionId>")
			}
			b.WriteString("</Object>")
		}
		b.WriteString("</Delete>")
		data, e := c.request(ctx, http.MethodPost, bucket, "", url.Values{"delete": {""}}, []byte(b.String()), true)
		if e != nil {
			return e
		}
		var v struct {
			Errors []struct {
				Code string `xml:"Code"`
			} `xml:"Error"`
		}
		if xml.Unmarshal(data, &v) != nil {
			return errors.New("invalid S3 delete response")
		}
		if len(v.Errors) > 0 {
			return errors.New("S3 failed to delete one or more objects")
		}
		versions = versions[n:]
	}
	return nil
}

func (c *S3Client) errorCode(code string) string {
	if len(code) > 128 || strings.Trim(code, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		return ""
	}
	for _, secret := range []string{c.Credentials.AccessKeyID, c.Credentials.SecretAccessKey, c.Credentials.SessionToken} {
		if secret != "" && strings.Contains(code, secret) {
			return ""
		}
	}
	return code
}
