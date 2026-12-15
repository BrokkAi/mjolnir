package checkpoint

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
	t.Run("executable permissions", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "keep")
		executable := file("executable", "/empty", "")
		executable.Executable = true
		spec := KeepS3RestoreSpec{DestinationKeepDir: dest, Files: []KeepS3RestoreFile{executable, file("plain", "/empty", "")}}
		if err := RestoreKeepS3(context.Background(), &spec, nil); err != nil {
			t.Fatal(err)
		}
		modes := map[string]os.FileMode{"executable": 0700, "plain": 0600}
		if runtime.GOOS == "windows" {
			// Windows has no permission bits beyond read-only: a writable
			// file reports 0666 whatever Chmod was asked for.
			modes = map[string]os.FileMode{"executable": 0666, "plain": 0666}
		}
		for name, mode := range modes {
			info, err := os.Stat(filepath.Join(dest, name))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != mode {
				t.Fatalf("%s: got %o, want %o", name, info.Mode().Perm(), mode)
			}
		}
	})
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
		{"invalid UTF-8", func(s *KeepS3RestoreSpec) { s.Files[0].Path = "bad\x80" }},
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

func TestRestoreKeepS3Staging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("data")) }))
	defer srv.Close()
	root := t.TempDir()
	dest := filepath.Join(root, "keep")
	stage := filepath.Join(root, ".mj-keep-s3-stage-1234")
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("data")))
	entry := func(name string) KeepS3RestoreFile {
		return KeepS3RestoreFile{Path: name, Size: 4, SHA256: sum, URL: srv.URL}
	}
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "old"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	spec := KeepS3RestoreSpec{DestinationKeepDir: dest, StageDir: stage, StageMode: "stage", Files: []KeepS3RestoreFile{entry("a")}}
	if err := RestoreKeepS3(t.Context(), &spec, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "old")); err != nil {
		t.Fatal(err)
	}
	spec.StageMode = "commit"
	spec.Files = []KeepS3RestoreFile{entry("b")}
	if err := RestoreKeepS3(t.Context(), &spec, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if data, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(data) != "data" {
			t.Fatalf("%s: %s %v", name, data, err)
		}
	}
	spec.StageMode = "stage"
	spec.Files = []KeepS3RestoreFile{entry("c")}
	if err := RestoreKeepS3(t.Context(), &spec, nil); err != nil {
		t.Fatal(err)
	}
	spec.StageMode = "abort"
	spec.Files = nil
	if err := RestoreKeepS3(t.Context(), &spec, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("stage remains: %v", err)
	}
	spec.StageDir = filepath.Join(root, "..", ".mj-keep-s3-stage-escape")
	if err := RestoreKeepS3(t.Context(), &spec, nil); err == nil {
		t.Fatal("accepted stage outside parent")
	}
	spec.StageDir = stage
	if err := os.Symlink(dest, stage); err != nil {
		t.Fatal(err)
	}
	if err := RestoreKeepS3(t.Context(), &spec, nil); err == nil {
		t.Fatal("accepted symlink stage")
	}
	if err := classifyKeepS3RestoreIOError(errors.New("write /work/a: no space left on device")); err == nil || err.Error() != keepS3RestoreNoSpaceMessage {
		t.Fatalf("unexpected no-space classification: %v", err)
	}
	other := errors.New("other error")
	if err := classifyKeepS3RestoreIOError(other); !errors.Is(err, other) {
		t.Fatalf("expected passthrough error, got %v", err)
	}
	t.Run("home-relative paths and staging", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)

		relDest := "mjolnir-workspaces/sess/.mj/keep/sess"
		relStage := "mjolnir-workspaces/sess/.mj/keep/.mj-keep-s3-stage-rel"
		stageSpec := KeepS3RestoreSpec{DestinationKeepDir: relDest, StageDir: relStage, StageMode: "stage", Files: []KeepS3RestoreFile{entry("a")}}
		if err := RestoreKeepS3(t.Context(), &stageSpec, nil); err != nil {
			t.Fatal(err)
		}
		commitSpec := KeepS3RestoreSpec{DestinationKeepDir: relDest, StageDir: relStage, StageMode: "commit", Files: []KeepS3RestoreFile{entry("b")}}
		if err := RestoreKeepS3(t.Context(), &commitSpec, nil); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a", "b"} {
			got, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(relDest), name))
			if err != nil || string(got) != "data" {
				t.Fatalf("%s: %q %v", name, got, err)
			}
		}

		tildeDest := "~/mjolnir-workspaces/sess2/.mj/keep/sess2"
		tildeSpec := KeepS3RestoreSpec{DestinationKeepDir: tildeDest, Files: []KeepS3RestoreFile{entry("c")}}
		if err := RestoreKeepS3(t.Context(), &tildeSpec, nil); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(home, "mjolnir-workspaces", "sess2", ".mj", "keep", "sess2", "c")); err != nil || string(got) != "data" {
			t.Fatalf("tilde restore: %q %v", got, err)
		}

		bad := KeepS3RestoreSpec{DestinationKeepDir: "../escape", Files: []KeepS3RestoreFile{entry("d")}}
		if err := RestoreKeepS3(t.Context(), &bad, nil); err == nil {
			t.Fatal("accepted parent traversal in relative destination")
		}
	})
}
