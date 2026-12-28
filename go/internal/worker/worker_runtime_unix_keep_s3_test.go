//go:build unix

package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestKeepS3Scan(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keep")
	files, _, _, err := keepS3Scan(context.Background(), dir, nil)
	if err != nil || len(files) != 0 {
		t.Fatalf("missing: %v %v", files, err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	files, _, _, err = keepS3Scan(context.Background(), dir, nil)
	if err != nil || len(files) != 0 {
		t.Fatalf("empty: %v %v", files, err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	files, _, _, err = keepS3Scan(context.Background(), dir, nil)
	if err != nil || len(files) != 1 {
		t.Fatalf("scan: %v %v", files, err)
	}
	known := []core.KeepS3KnownFile{files[0]}
	known[0].SHA256 = "cached"
	files, _, _, err = keepS3Scan(context.Background(), dir, known)
	if err != nil || files[0].SHA256 != "cached" {
		t.Fatalf("cache: %v %v", files, err)
	}
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(file, later, later); err != nil {
		t.Fatal(err)
	}
	files, _, _, err = keepS3Scan(context.Background(), dir, known)
	if err != nil || files[0].SHA256 == "cached" {
		t.Fatalf("rehash: %v %v", files, err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	files, _, _, err = keepS3Scan(context.Background(), dir, nil)
	if err != nil || len(files) != 1 {
		t.Fatalf("fifo: %v %v", files, err)
	}
	if err := os.Symlink(file, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	files, skipped, _, err := keepS3Scan(context.Background(), dir, nil)
	if err != nil || skipped != 1 || len(files) != 1 {
		t.Fatalf("symlink scan: %v %d %v", files, skipped, err)
	}
}

func TestKeepS3Upload(t *testing.T) {
	dir := t.TempDir()
	contents := []byte("abcdef")
	if err := os.WriteFile(filepath.Join(dir, "file"), contents, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	server := newKeepS3TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.ContentLength != int64(len(data)) {
			t.Errorf("length %d vs %d", r.ContentLength, len(data))
		}
		switch r.URL.Path {
		case "/forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "/redirect":
			http.Redirect(w, r, "/target", http.StatusFound)
		case "/target":
			t.Error("redirect followed")
		case "/part1":
			if string(data) != "abc" {
				t.Errorf("part1 %q", data)
			}
			w.Header().Set("ETag", "one")
		case "/part2":
			if string(data) != "def" {
				t.Errorf("part2 %q", data)
			}
			w.Header().Set("ETag", "two")
		default:
			w.Header().Set("ETag", "single")
		}
	}))
	defer server.Close()
	items := []core.KeepS3UploadItem{{Path: "empty", SHA256: sum(nil), URL: server.URL}, {Path: "file", Size: 6, SHA256: sum(contents), URL: server.URL}, {Path: "file", Size: 6, SHA256: sum(contents), Final: true, Parts: []core.KeepS3UploadPart{{PartNumber: 1, Size: 3, URL: server.URL + "/part1"}, {PartNumber: 2, Offset: 3, Size: 3, URL: server.URL + "/part2"}}}}
	got, err := keepS3Upload(context.Background(), dir, items)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ETag != "single" || got[1].ETag != "single" || len(got[2].Parts) != 2 || got[2].Parts[1].ETag != "two" {
		t.Fatalf("results %+v", got)
	}
	for _, tc := range []struct{ endpoint, want string }{{"/forbidden?secret=hidden", "403"}, {"/redirect?secret=hidden", "302"}} {
		item := items[1]
		item.URL = server.URL + tc.endpoint
		_, err = keepS3Upload(context.Background(), dir, []core.KeepS3UploadItem{item})
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "hidden") || strings.Contains(err.Error(), server.URL) {
			t.Fatalf("sanitization: %v", err)
		}
	}
	bad := items[2]
	bad.Parts[1].Offset = 4
	if _, err = keepS3Upload(context.Background(), dir, []core.KeepS3UploadItem{bad}); err == nil {
		t.Fatal("accepted gap")
	}
	changed := items[1]
	changed.Size = 7
	got, err = keepS3Upload(context.Background(), dir, []core.KeepS3UploadItem{changed})
	if err != nil || !got[0].Changed {
		t.Fatalf("changed: %+v %v", got, err)
	}
	changed = items[1]
	changed.Path = "missing"
	got, err = keepS3Upload(context.Background(), dir, []core.KeepS3UploadItem{changed})
	if err != nil || !got[0].Changed {
		t.Fatalf("missing: %+v %v", got, err)
	}
}

func TestKeepS3UploadMutation(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	data := []byte("abc")
	sum := sha256.Sum256(data)
	if err := os.WriteFile(file, []byte("xyz"), 0600); err != nil {
		t.Fatal(err)
	}
	requests := 0
	server := newKeepS3TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = io.Copy(io.Discard, r.Body)
		if err := os.Remove(file); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(file, []byte("xyz"), 0600); err != nil {
			t.Error(err)
		}
		w.Header().Set("ETag", "tag")
	}))
	defer server.Close()
	item := core.KeepS3UploadItem{Path: "file", Size: 3, SHA256: hex.EncodeToString(sum[:]), URL: server.URL}
	got, err := keepS3Upload(context.Background(), dir, []core.KeepS3UploadItem{item})
	if err != nil || !got[0].Changed || requests != 0 {
		t.Fatalf("single mutation: %+v requests=%d %v", got, requests, err)
	}
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	item.URL = ""
	item.Parts = []core.KeepS3UploadPart{{PartNumber: 1, Offset: 0, Size: 3, URL: server.URL}}
	got, err = keepS3Upload(context.Background(), dir, []core.KeepS3UploadItem{item})
	if err != nil || !got[0].Changed || requests != 1 {
		t.Fatalf("multipart mutation: %+v requests=%d %v", got, requests, err)
	}
}

func TestKeepS3UploadCancellation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("x"))
	started := make(chan struct{})
	server := newKeepS3TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := keepS3Upload(ctx, dir, []core.KeepS3UploadItem{{Path: "file", Size: 1, SHA256: hex.EncodeToString(sum[:]), URL: server.URL}})
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

type keepS3RoundTripFunc func(*http.Request) (*http.Response, error)

func (f keepS3RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type keepS3TestServer struct{ URL string }

func (s keepS3TestServer) Close() {}
func newKeepS3TestServer(t *testing.T, handler http.Handler) keepS3TestServer {
	t.Helper()
	old := keepS3HTTPClient
	keepS3HTTPClient = &http.Client{Transport: keepS3RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return recorder.Result(), nil
	})}
	t.Cleanup(func() { keepS3HTTPClient = old })
	return keepS3TestServer{URL: "http://keep.test"}
}

func TestKeepS3Symlinks(t *testing.T) {
	for _, component := range []string{".mj", ".mj/keep", ".mj/keep/session"} {
		t.Run(component, func(t *testing.T) {
			cwd := t.TempDir()
			link := filepath.Join(cwd, component)
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), link); err != nil {
				t.Fatal(err)
			}
			if _, err := core.ResolveSessionKeepDir(t.Context(), cwd, "session"); err == nil {
				t.Fatal("accepted symlink")
			}
			if _, _, _, err := keepS3Scan(context.Background(), filepath.Join(cwd, ".mj", "keep", "session"), nil); err == nil {
				t.Fatal("scan followed keep path symlink")
			}
		})
	}
	for _, isDir := range []bool{false, true} {
		t.Run(fmt.Sprint(isDir), func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(t.TempDir(), "target")
			if isDir {
				if err := os.Mkdir(target, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(target, []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "regular"), []byte("ok"), 0600); err != nil {
				t.Fatal(err)
			}
			files, skipped, _, err := keepS3Scan(context.Background(), dir, nil)
			if err != nil || skipped != 1 || len(files) != 1 || files[0].Path != "regular" {
				t.Fatalf("scan: %v %d %v", files, skipped, err)
			}
			if _, err := keepS3Upload(context.Background(), dir, []core.KeepS3UploadItem{{Path: "link", URL: "http://keep.test"}}); err == nil {
				t.Fatal("upload accepted symlink")
			}
		})
	}
}

func TestKeepS3InvalidUpload(t *testing.T) {
	for _, name := range []string{"", "/absolute", "../escape", "a/../b", "a\\b", "a//b", "a\x00b"} {
		if err := keepS3Validate(core.KeepS3UploadItem{Path: name, URL: "http://keep.test"}); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, raw := range []string{"", "file:///tmp/a", "https:///nohost", "http://user:secret@host"} {
		if err := keepS3Validate(core.KeepS3UploadItem{Path: "a", URL: raw}); err == nil {
			t.Errorf("accepted URL %q", raw)
		}
	}
}

func TestKeepS3Response(t *testing.T) {
	root := t.TempDir()
	cwd := t.TempDir()
	id := runtimeRelayTestsSessionID
	launch := map[string]any{"session_id": id, "harness": "antigravity", "harness_home": t.TempDir(), "bridge_command": "bridge", "bridge_args": []string{}, "environment": map[string]string{}, "cwd": cwd, "execution_policy": "configured_approvals"}
	encoded, err := json.Marshal(launch)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, runtimeReloadLayout().settings), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	relay := runtimeRelayCell(t, root, "fixture")
	request := func(r core.RelayRequest) core.RelayRequestEnvelope {
		return core.RelayRequestEnvelope{RequestID: "test", ProtocolVersion: core.RelayProtocolVersion, Request: r}
	}
	response, frame := keepS3Response(context.Background(), relay, request(core.RelayRequestKeepS3Scan{}), nil)
	if frame != nil {
		t.Fatal("unexpected frame")
	}
	ok, valid := response.Body.(core.RelayResponseBodyOk)
	if !valid {
		t.Fatalf("response: %+v", response.Body)
	}
	if scan, isScan := ok.Payload.(core.RelayResponsePayloadKeepS3Scanned); !isScan || len(scan.Files) != 0 {
		t.Fatalf("scan: %+v", ok.Payload)
	}
	keepDir := filepath.Join(cwd, ".mj", "keep", id)
	if err = os.MkdirAll(keepDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(keepDir, "f"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	server := newKeepS3TestServer(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer server.Close()
	sum := sha256.Sum256([]byte("x"))
	frames := make(chan connectionFrame)
	done := make(chan *connectionFrame, 1)
	go func() {
		_, interrupted := keepS3Response(context.Background(), relay, request(core.RelayRequestKeepS3Upload{Uploads: []core.KeepS3UploadItem{{Path: "f", Size: 1, SHA256: hex.EncodeToString(sum[:]), URL: server.URL}}}), frames)
		done <- interrupted
	}()
	<-started
	frames <- connectionFrame{ok: false}
	if got := <-done; got == nil || got.ok {
		t.Fatalf("missing disconnect: %+v", got)
	}
}

func TestKeepS3ScanChangedContentWithRestoredMtime(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "file")
	if err := os.WriteFile(name, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	first, _, _, err := keepS3Scan(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Ensure the filesystem records a distinct change time for the overwrite.
	time.Sleep(20 * time.Millisecond)
	f, err := os.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("new")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(name, original.ModTime(), original.ModTime()); err != nil {
		t.Fatal(err)
	}
	second, _, _, err := keepS3Scan(context.Background(), dir, first)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("new"))
	if second[0].SHA256 != hex.EncodeToString(sum[:]) || second[0].Inode != first[0].Inode {
		t.Fatalf("incorrect scan: %+v", second[0])
	}
	if err := os.Chmod(name, 0700); err != nil {
		t.Fatal(err)
	}
	third, _, _, err := keepS3Scan(context.Background(), dir, second)
	if err != nil {
		t.Fatal(err)
	}
	if first[0].Executable || !third[0].Executable {
		t.Fatalf("incorrect executable bits: %+v %+v", first[0], third[0])
	}
}

func TestKeepS3ScanPageOrder(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "a"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a-b", "a/b", "z"} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(p), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	after := ""
	rootID := ""
	for {
		page, err := keepS3ScanPage(t.Context(), dir, nil, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		if page.RootID == "" || (rootID != "" && page.RootID != rootID) {
			t.Fatalf("unexpected root ID: got %q want %q", page.RootID, rootID)
		}
		rootID = page.RootID
		if len(page.Files) != 1 {
			t.Fatalf("page: %+v", page.Files)
		}
		names = append(names, page.Files[0].Path)
		after = page.Files[0].Path
		if !page.Truncated {
			break
		}
	}
	replacement := t.TempDir()
	page2, err := keepS3ScanPage(t.Context(), replacement, nil, "", 1)
	if err != nil || page2.RootID == "" || page2.RootID == rootID {
		t.Fatalf("replacement root ID: %q vs %q err=%v", page2.RootID, rootID, err)
	}
	if strings.Join(names, ",") != "a-b,a/b,z" {
		t.Fatal(names)
	}
}

func TestKeepS3MultipartWindows(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "file")
	if err := os.WriteFile(name, []byte("abcdef"), 0600); err != nil {
		t.Fatal(err)
	}
	files, _, _, err := keepS3Scan(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := newKeepS3TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("ETag", "part")
	}))
	file := files[0]
	item := core.KeepS3UploadItem{Path: file.Path, Size: file.Size, SHA256: file.SHA256, Inode: file.Inode, MtimeNs: file.MtimeNs, CtimeNs: file.CtimeNs, Parts: []core.KeepS3UploadPart{{PartNumber: 1, Size: 3, URL: srv.URL}}}
	result, err := keepS3Upload(t.Context(), dir, []core.KeepS3UploadItem{item})
	if err != nil || len(result[0].HashState) == 0 {
		t.Fatalf("first batch: %+v %v", result, err)
	}
	item.HashState = result[0].HashState
	item.Final = true
	item.Parts = []core.KeepS3UploadPart{{PartNumber: 2, Offset: 3, Size: 3, URL: srv.URL}}
	result, err = keepS3Upload(t.Context(), dir, []core.KeepS3UploadItem{item})
	if err != nil || result[0].Changed {
		t.Fatalf("final batch: %+v %v", result, err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := os.WriteFile(name, []byte("xyzdef"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err = keepS3Upload(t.Context(), dir, []core.KeepS3UploadItem{item})
	if err != nil || !result[0].Changed {
		t.Fatalf("mutation: %+v %v", result, err)
	}
}

func TestKeepS3ScanGrowingFileIsUnstable(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := keepS3ScanBeforeHash
	keepS3ScanBeforeHash = func(name string) {
		if name == "a" {
			f, err := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.Write(bytes.Repeat([]byte("x"), 70000)); err != nil {
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	defer func() { keepS3ScanBeforeHash = old }()
	files, _, _, err := keepS3Scan(t.Context(), dir, nil)
	if err != nil || len(files) != 2 || !files[0].Unstable || files[0].SHA256 != "" || files[1].Unstable || files[1].SHA256 == "" {
		t.Fatalf("scan %+v %v", files, err)
	}
}

func TestKeepS3ScanSkipsUnsupportedNames(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"good.txt", `bad\name`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, "good.txt"), filepath.Join(dir, `link\name`)); err != nil {
		t.Fatal(err)
	}
	files, symlinks, invalid, err := keepS3Scan(t.Context(), dir, nil)
	if err != nil || len(files) != 1 || files[0].Path != "good.txt" || symlinks != 1 || invalid != 1 {
		t.Fatalf("files=%+v symlinks=%d invalid=%d err=%v", files, symlinks, invalid, err)
	}
	if _, err := keepS3Upload(t.Context(), dir, []core.KeepS3UploadItem{{Path: `bad\name`, URL: "https://example.com"}}); err == nil {
		t.Fatal("accepted unsupported upload name")
	}
}

func TestKeepS3ScanSkippedNamesCountedOnceAcrossPages(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a", `b\bad`, "z"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, "a"), filepath.Join(dir, `c\link`)); err != nil {
		t.Fatal(err)
	}
	page, err := keepS3ScanPage(t.Context(), dir, nil, "", 1)
	if err != nil || !page.Truncated || len(page.Files) != 1 || page.Files[0].Path != "a" || page.SkippedSymlinks != 0 || page.SkippedInvalid != 0 {
		t.Fatalf("first page %+v %v", page, err)
	}
	page, err = keepS3ScanPage(t.Context(), dir, nil, "a", 1)
	if err != nil || page.Truncated || len(page.Files) != 1 || page.Files[0].Path != "z" || page.SkippedSymlinks != 1 || page.SkippedInvalid != 1 {
		t.Fatalf("second page %+v %v", page, err)
	}
}

func TestKeepS3ScanSkipsInvalidUTF8AcrossPages(t *testing.T) {
	dir := t.TempDir()
	// macOS's file system refuses to create a name that is not valid UTF-8
	// (EILSEQ), so no such name can sit in a keep directory there and there
	// is nothing for a scan to skip; the upload check below needs no file.
	invalidNamesExist := true
	for _, name := range []string{"a.txt", "bad\x80", "bad\x81", "good.txt"} {
		err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0600)
		if errors.Is(err, syscall.EILSEQ) && !utf8.ValidString(name) {
			invalidNamesExist = false
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if invalidNamesExist {
		var names []string
		var invalid uint64
		after := ""
		for {
			page, err := keepS3ScanPage(t.Context(), dir, nil, after, 1)
			if err != nil {
				t.Fatal(err)
			}
			invalid += page.SkippedInvalid
			for _, file := range page.Files {
				if file.Path <= after {
					t.Fatal("cursor did not advance")
				}
				names = append(names, file.Path)
				after = file.Path
			}
			if !page.Truncated {
				break
			}
		}
		if strings.Join(names, ",") != "a.txt,good.txt" || invalid != 2 {
			t.Fatalf("files %v skipped %d", names, invalid)
		}
	}
	if _, err := keepS3Upload(t.Context(), dir, []core.KeepS3UploadItem{{Path: "bad\x80", URL: "https://example.com"}}); err == nil {
		t.Fatal("accepted invalid UTF-8 upload")
	}
}

func TestKeepS3UnreadableDirectoryPagingAndUpload(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "a"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a-b", "z"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := keepS3OpenHook
	keepS3OpenHook = func(name string) error {
		if name == "a" {
			return fs.ErrPermission
		}
		return nil
	}
	defer func() { keepS3OpenHook = old }()
	var names []string
	after := ""
	for {
		page, err := keepS3ScanPage(t.Context(), dir, nil, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Files) != 1 {
			t.Fatalf("page %+v", page.Files)
		}
		names = append(names, page.Files[0].Path)
		if page.Files[0].Path == "a/" && !page.Files[0].Unreadable {
			t.Fatal("directory marker not unreadable")
		}
		after = page.Files[0].Path
		if !page.Truncated {
			break
		}
	}
	if strings.Join(names, ",") != "a-b,a/,z" {
		t.Fatalf("order %v", names)
	}
	if _, err := keepS3ScanPage(t.Context(), dir, nil, "a/file", 1); err == nil {
		t.Fatal("accepted backward directory marker")
	}
	keepS3OpenHook = func(name string) error {
		if name == "a-b" {
			return fs.ErrPermission
		}
		return nil
	}
	result, err := keepS3Upload(t.Context(), dir, []core.KeepS3UploadItem{{Path: "a-b", URL: "http://keep.test"}})
	if err != nil || len(result) != 1 || !result[0].Changed {
		t.Fatalf("permission loss %+v %v", result, err)
	}
}

func TestKeepS3MultipartHTTP403RemainsErrorWhenFileChanges(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "file")
	if err := os.WriteFile(name, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	srv := newKeepS3TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if err := os.WriteFile(name, []byte("more"), 0600); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	sum := sha256.Sum256([]byte("data"))
	_, err := keepS3Upload(t.Context(), dir, []core.KeepS3UploadItem{{Path: "file", Size: 4, SHA256: hex.EncodeToString(sum[:]), Final: true, Parts: []core.KeepS3UploadPart{{PartNumber: 1, Size: 4, URL: srv.URL}}}})
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected HTTP 403 error, got %v", err)
	}
}

func TestKeepS3ScanVanishedEntryPreservesSiblings(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{"gone.tmp", "good.txt"} {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "vanished-dir"), 0700); err != nil {
		t.Fatal(err)
	}
	old := keepS3OpenHook
	defer func() { keepS3OpenHook = old }()
	keepS3OpenHook = func(name string) error {
		if name == "gone.tmp" || name == "vanished-dir" {
			return fs.ErrNotExist
		}
		return nil
	}
	files, _, _, err := keepS3Scan(t.Context(), dir, nil)
	if err != nil {
		t.Fatalf("scan failed on vanished entry: %v", err)
	}
	if len(files) != 3 || files[0].Path != "gone.tmp" || !files[0].Unstable || files[1].Path != "good.txt" || files[1].Unstable || files[1].SHA256 == "" || files[2].Path != "vanished-dir/" || !files[2].Unstable {
		t.Fatalf("unexpected scan results: %+v", files)
	}
	if _, err := keepS3ScanPage(t.Context(), dir, nil, "vanished-dir/child", 1); err == nil {
		t.Fatal("accepted backward vanished directory marker")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if page, err := keepS3ScanPage(t.Context(), missing, nil, "", 1); err != nil || page.Truncated || len(page.Files) != 0 || page.RootID != "" {
		t.Fatalf("first page missing root: %+v %v", page, err)
	}
	if _, err := keepS3ScanPage(t.Context(), missing, nil, "a.txt", 1); err == nil {
		t.Fatal("accepted missing root on continuation page")
	}
}
