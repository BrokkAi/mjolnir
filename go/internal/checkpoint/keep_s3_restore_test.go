package checkpoint

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreKeepS3(t *testing.T) {
	data := strings.Repeat("x", 70000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Path == "/bad" {
			w.WriteHeader(500)
			return
		}
		if r.URL.Path != "/empty" {
			_, _ = fmt.Fprint(w, data)
		}
	}))
	defer server.Close()
	file := func(p, endpoint, content string) KeepS3RestoreFile {
		return KeepS3RestoreFile{Path: p, Size: uint64(len(content)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(content))), URL: server.URL + endpoint + "?secret=presigned"}
	}
	t.Run("success", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), ".mj", "keep", "id")
		spec := KeepS3RestoreSpec{DestinationKeepDir: dest, Files: []KeepS3RestoreFile{file("nested/big", "/big", data), file("empty", "/empty", "")}}
		if err := RestoreKeepS3(context.Background(), &spec, nil); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dest, "nested", "big"))
		if err != nil || string(got) != data {
			t.Fatalf("bad file: %v", err)
		}
	})
	cases := []struct {
		name  string
		alter func(*KeepS3RestoreSpec)
	}{
		{"hash", func(s *KeepS3RestoreSpec) { s.Files[0].SHA256 = strings.Repeat("0", 64) }}, {"short", func(s *KeepS3RestoreSpec) { s.Files[0].Size++ }}, {"long", func(s *KeepS3RestoreSpec) { s.Files[0].Size-- }}, {"http", func(s *KeepS3RestoreSpec) { s.Files[0].URL = server.URL + "/bad?secret=presigned" }}, {"not found", func(s *KeepS3RestoreSpec) { s.Files[0].URL = server.URL + "/missing?secret=presigned" }},
		{"backslash", func(s *KeepS3RestoreSpec) { s.Files[0].Path = `a\b` }},
		{"traversal", func(s *KeepS3RestoreSpec) { s.Files[0].Path = "../escape" }}, {"absolute", func(s *KeepS3RestoreSpec) { s.Files[0].Path = "/escape" }}, {"duplicate", func(s *KeepS3RestoreSpec) { s.Files = append(s.Files, s.Files[0]) }}, {"collision", func(s *KeepS3RestoreSpec) { s.Files = append(s.Files, file("a/b", "/empty", "")) }}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), ".mj", "keep", "id")
			if err := os.MkdirAll(dest, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dest, "original"), []byte("kept"), 0600); err != nil {
				t.Fatal(err)
			}
			spec := KeepS3RestoreSpec{DestinationKeepDir: dest, Files: []KeepS3RestoreFile{file("a", "/big", data)}}
			tc.alter(&spec)
			err := RestoreKeepS3(context.Background(), &spec, nil)
			if err == nil || strings.Contains(err.Error(), "presigned") {
				t.Fatalf("bad error: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dest, "original")); err != nil {
				t.Fatal(err)
			}
			stages, _ := filepath.Glob(filepath.Join(filepath.Dir(dest), ".mj-keep-s3-stage-*"))
			if len(stages) != 0 {
				t.Fatal(stages)
			}
		})
	}
	t.Run("cancel", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), ".mj", "keep", "id")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		spec := KeepS3RestoreSpec{DestinationKeepDir: dest, Files: []KeepS3RestoreFile{file("a", "/big", data)}}
		if RestoreKeepS3(ctx, &spec, nil) == nil {
			t.Fatal("expected cancellation")
		}
		stages, _ := filepath.Glob(filepath.Join(filepath.Dir(dest), ".mj-keep-s3-stage-*"))
		if len(stages) != 0 {
			t.Fatal(stages)
		}
	})
	for _, link := range []string{".mj", ".mj/keep", ".mj/keep/id"} {
		t.Run("symlink/"+link, func(t *testing.T) {
			root := t.TempDir()
			linkPath := filepath.Join(root, filepath.FromSlash(link))
			if err := os.MkdirAll(filepath.Dir(linkPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), linkPath); err != nil {
				t.Skip(err)
			}
			spec := KeepS3RestoreSpec{DestinationKeepDir: filepath.Join(root, ".mj", "keep", "id")}
			if RestoreKeepS3(context.Background(), &spec, nil) == nil {
				t.Fatal("accepted symlink")
			}
		})
	}
}
