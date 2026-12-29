package core

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestEc2KeepS3Parse(t *testing.T) {
	tests := []struct {
		raw, bucket, prefix string
		off, bad            bool
	}{
		{raw: "off", off: true}, {raw: "s3://my-bucket/one/two/", bucket: "my-bucket", prefix: "one/two"},
		{raw: "s3://my.bucket", bucket: "my.bucket"}, {raw: "bucket", bad: true},
		{raw: "s3://bad..bucket", bad: true}, {raw: "s3://192.168.1.1", bad: true},
		{raw: "s3://bucket/a/../b", bad: true}, {raw: "s3://bucket/a%20b", bad: true}, {raw: "s3://bucket/*", bad: true},
		{raw: "s3://bucket/a\x01b", bad: true}, {raw: "s3://bucket/a\x7fb", bad: true}, {raw: "s3://bucket/a\nb", bad: true},
		{raw: "s3://bucket/a\ufffeb", bad: true}, {raw: "s3://bucket/a\uffffb", bad: true}, {raw: "s3://bucket/a\xffb", bad: true},
		{raw: "s3://bucket/données/日本語/", bucket: "bucket", prefix: "données/日本語"},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			off, bucket, prefix, err := ParseEc2KeepBucket(tt.raw)
			if (err != nil) != tt.bad || off != tt.off || bucket != tt.bucket || prefix != tt.prefix {
				t.Fatalf("got %v %q %q %v", off, bucket, prefix, err)
			}
		})
	}
}

func TestEc2KeepS3Policy(t *testing.T) {
	yes, no := true, false
	off, custom := "off", "s3://my-bucket/base"
	account := "123456789012"
	ref := &Ec2InstanceRef{Spot: true, Region: "us-east-1", Account: &account}
	cases := []struct {
		name                   string
		config                 ContainerTemplate
		ref                    *Ec2InstanceRef
		enabled, defaultBucket bool
		bucket, prefix         string
	}{
		{"spot", ContainerTemplate{}, ref, true, true, "mj-keep-123456789012-us-east-1", ""},
		{"explicit false", ContainerTemplate{KeepS3: &no}, ref, false, false, "", ""},
		{"off wins", ContainerTemplate{KeepS3: &yes, KeepBucket: &off}, ref, false, false, "", ""},
		{"custom wins", ContainerTemplate{KeepS3: &no, KeepBucket: &custom}, ref, true, false, "my-bucket", "base"},
		{"no ec2", ContainerTemplate{KeepS3: &yes}, nil, false, false, "", ""},
		{"on demand", ContainerTemplate{}, &Ec2InstanceRef{}, false, false, "", ""},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			p, err := ResolveEc2KeepS3Policy(TargetTemplateSshPodman{ContainerTemplate: tt.config}, tt.ref)
			if err != nil || p.Enabled != tt.enabled || p.IsDefaultBucket != tt.defaultBucket || p.Bucket != tt.bucket || p.BasePrefix != tt.prefix {
				t.Fatalf("%+v %v", p, err)
			}
			want := "instance/abc/"
			if tt.prefix != "" {
				want = "base/" + want
			}
			if got := p.InstanceSessionPrefix("instance", "abc"); got != want {
				t.Fatalf("prefix %q, want %q", got, want)
			}
			if tt.prefix != "" && p.SessionPrefix("abc") != "base/abc/" {
				t.Fatal(p.SessionPrefix("abc"))
			}
		})
	}
}

func TestEc2KeepS3ConfigJSON(t *testing.T) {
	var c ContainerTemplate
	if err := json.Unmarshal([]byte(`{"keep_s3":false,"keep_bucket":"s3://bucket/base"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.KeepS3 == nil || *c.KeepS3 || c.KeepBucket == nil {
		t.Fatalf("%+v", c)
	}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err = json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got["keep_s3"] != false || got["keep_bucket"] != "s3://bucket/base" {
		t.Fatal(string(data))
	}
}

func TestEc2RecordSpot(t *testing.T) {
	for _, tt := range []struct {
		input       string
		spot, valid bool
	}{
		{`{"operation":"op","region":"us-east-1"}`, false, true},
		{`{"operation":"op","region":"us-east-1","spot":true}`, true, true},
		{`{"operation":"op","region":"us-east-1","spot":null}`, false, false},
		{`{"operation":"op","region":"us-east-1","spot":"true"}`, false, false},
	} {
		record, ok := decodeEc2StoredRecord([]byte(tt.input))
		if ok != tt.valid || record.spot != tt.spot {
			t.Errorf("%s: spot=%v valid=%v", tt.input, record.spot, ok)
		}
	}
}

func TestValidateKeepS3ManifestEntries(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name  string
		paths []string
		valid bool
	}{
		{"valid", []string{"reports-old", "reports/latest.txt"}, true},
		{"nonadjacent collision", []string{"reports", "reports-old", "reports/latest.txt"}, false},
		{"duplicate", []string{"x", "x"}, false}, {"root", []string{"/"}, false}, {"unclean", []string{"a//b"}, false}, {"invalid utf8", []string{"bad\x80"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var entries []KeepS3ManifestEntry
			for _, p := range tc.paths {
				entries = append(entries, KeepS3ManifestEntry{Path: p, Size: 1, SHA256: hash})
			}
			err := ValidateKeepS3ManifestEntries(entries)
			if (err == nil) != tc.valid {
				t.Fatalf("error %v", err)
			}
		})
	}
	for _, entry := range []KeepS3ManifestEntry{{Path: "x", Size: math.MaxInt64, SHA256: hash}, {Path: "x", Size: 1, SHA256: "BAD"}} {
		if ValidateKeepS3ManifestEntries([]KeepS3ManifestEntry{entry}) == nil {
			t.Fatal("invalid metadata accepted")
		}
	}
}
