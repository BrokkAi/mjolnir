package core

import (
	"errors"
	"math"
	"net"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

type KeepS3ManifestEntry struct {
	Path   string
	Size   uint64
	SHA256 string
}

func ValidateKeepS3ManifestPath(p string) bool {
	return utf8.ValidString(p) && p != "" && p != "." && p != ".." && !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "../") && !strings.ContainsAny(p, "\\\x00") && path.Clean(p) == p
}

func ValidateKeepS3ManifestEntries(entries []KeepS3ManifestEntry) error {
	paths := make(map[string]bool, len(entries))
	for _, e := range entries {
		if !ValidateKeepS3ManifestPath(e.Path) {
			return errors.New("invalid keep path")
		}
		if paths[e.Path] {
			return errors.New("duplicate keep path")
		}
		if e.Size >= math.MaxInt64 {
			return errors.New("keep file too large")
		}
		if !IsLowerHexSha256(e.SHA256) {
			return errors.New("invalid keep hash")
		}
		paths[e.Path] = true
	}
	for p := range paths {
		for parent := path.Dir(p); parent != "."; parent = path.Dir(parent) {
			if paths[parent] {
				return errors.New("colliding keep paths")
			}
		}
	}
	return nil
}

type Ec2KeepS3Policy struct {
	Enabled         bool
	Bucket          string
	BasePrefix      string
	IsDefaultBucket bool
	Region          string
	ExpectedAccount string
	AwsProfile      *string
}

// InstanceSessionPrefix separates copies of the same session in different stores.
func (p Ec2KeepS3Policy) InstanceSessionPrefix(instanceID, sessionID string) string {
	return p.SessionPrefix(instanceID + "/" + sessionID)
}

// SessionPrefix is the legacy location for sessions already saved before instance scoping.
func (p Ec2KeepS3Policy) SessionPrefix(sessionID string) string {
	prefix := sessionID + "/"
	if p.BasePrefix != "" {
		return p.BasePrefix + "/" + prefix
	}
	return prefix
}

func ParseEc2KeepBucket(raw string) (off bool, bucket string, prefix string, err error) {
	if raw == "off" {
		return true, "", "", nil
	}
	location, ok := strings.CutPrefix(raw, "s3://")
	if !ok {
		return false, "", "", errors.New("keep_bucket must be off or an s3:// bucket location")
	}
	bucket, prefix, _ = strings.Cut(location, "/")
	if !ValidMbxS3Bucket(bucket) || strings.Contains(bucket, "..") || net.ParseIP(bucket) != nil || strings.HasPrefix(bucket, "xn--") || strings.HasPrefix(bucket, "sthree-") || strings.HasPrefix(bucket, "amzn-s3-demo-") || strings.HasSuffix(bucket, "-s3alias") || strings.HasSuffix(bucket, "--ol-s3") || strings.HasSuffix(bucket, ".mrap") || strings.HasSuffix(bucket, "--x-s3") || strings.HasSuffix(bucket, "--table-s3") {
		return false, "", "", errors.New("invalid keep_bucket S3 bucket name")
	}
	prefix = strings.Trim(prefix, "/")
	if !utf8.ValidString(prefix) || strings.IndexFunc(prefix, unicode.IsControl) >= 0 || strings.ContainsAny(prefix, "\ufffe\uffff") {
		return false, "", "", errors.New("keep_bucket prefix contains unsupported control or non-XML characters")
	}
	if strings.ContainsAny(prefix, "*?%") {
		return false, "", "", errors.New("keep_bucket prefix contains a wildcard or percent escape")
	}
	for _, segment := range strings.Split(prefix, "/") {
		if segment == "." || segment == ".." {
			return false, "", "", errors.New("keep_bucket prefix contains a dot segment")
		}
	}
	return false, bucket, prefix, nil
}

func ResolveEc2KeepS3Policy(template TargetTemplate, ec2Ref *Ec2InstanceRef) (Ec2KeepS3Policy, error) {
	var p Ec2KeepS3Policy
	if ec2Ref == nil {
		return p, nil
	}
	p.Region, p.AwsProfile = ec2Ref.Region, ec2Ref.AwsProfile
	if ec2Ref.Account != nil {
		p.ExpectedAccount = *ec2Ref.Account
	}
	c := targetTemplateContainer(template)
	if c != nil && c.KeepBucket != nil {
		off, bucket, prefix, err := ParseEc2KeepBucket(*c.KeepBucket)
		if err != nil {
			return p, err
		}
		if off {
			return p, nil
		}
		p.Enabled, p.Bucket, p.BasePrefix = true, bucket, prefix
		return p, nil
	}
	p.Enabled = ec2Ref.Spot
	if c != nil && c.KeepS3 != nil {
		p.Enabled = *c.KeepS3
	}
	if p.Enabled {
		if p.ExpectedAccount == "" || p.Region == "" {
			return Ec2KeepS3Policy{}, errors.New("default keep S3 bucket requires EC2 account and region")
		}
		p.Bucket = "mj-keep-" + p.ExpectedAccount + "-" + p.Region
		p.IsDefaultBucket = true
	}
	return p, nil
}
