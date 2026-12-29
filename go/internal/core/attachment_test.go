// Port of the tests in mj-core/src/attachment.rs.

package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	acp "github.com/BrokkAi/acp-go/schema/unstable"
)

func attachmentTestPhoto() []byte {
	photo := []byte("\x89PNG\r\n\x1a\n")
	return append(photo, bytes.Repeat([]byte{7}, MaxImageBytes-len(photo))...)
}

func attachmentTestReference(t *testing.T, photo []byte) AttachmentRef {
	t.Helper()
	reference, err := NewAttachmentRef(photo, "image/png", 100, 100)
	if err != nil {
		t.Fatal(err)
	}
	return reference
}

func attachmentTestBlocks(reference *AttachmentRef, count int) []acp.ContentBlock {
	blocks := make([]acp.ContentBlock, count)
	for i := range blocks {
		blocks[i] = reference.ContentBlock()
	}
	return blocks
}

func TestTenLargeImagesResolveWithoutLargeControlMessages(t *testing.T) {
	store := NewAttachmentStore(filepath.Join(t.TempDir(), "images"))
	photo := attachmentTestPhoto()
	reference := attachmentTestReference(t, photo)
	if err := store.Install(&reference, photo); err != nil {
		t.Fatal(err)
	}
	if err := store.Install(&reference, photo); err != nil {
		t.Fatal(err)
	}
	prompt := attachmentTestBlocks(&reference, 10)
	encoded, err := transcriptMarshal(prompt)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) >= 8192 {
		t.Fatalf("the prompt is %d bytes", len(encoded))
	}
	if err := store.Resolve(prompt); err != nil {
		t.Fatal(err)
	}
	for _, block := range prompt {
		if block.Image == nil {
			t.Fatal("not an image")
		}
		decoded, err := base64.StdEncoding.DecodeString(block.Image.Data)
		if err != nil || !bytes.Equal(decoded, photo) {
			t.Fatal("the image bytes differ")
		}
	}
	prompt = append(prompt, reference.ContentBlock())
	if _, err := References(prompt); err == nil {
		t.Fatal("eleven images were accepted")
	}
}

func TestDeletedSessionRejectsLateUploadCompletion(t *testing.T) {
	store := AttachmentStoreWorker(t.TempDir())
	photo := attachmentTestPhoto()
	reference := attachmentTestReference(t, photo)
	if err := store.Install(&reference, photo); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveSessionData(); err != nil {
		t.Fatal(err)
	}
	if store.Install(&reference, photo) == nil {
		t.Fatal("a late upload was installed")
	}
	if _, err := os.Stat(store.Root()); !os.IsNotExist(err) {
		t.Fatalf("the store exists: %v", err)
	}
}

func TestReferencesAndStoredBytesAreVerified(t *testing.T) {
	store := NewAttachmentStore(filepath.Join(t.TempDir(), "images"))
	photo := attachmentTestPhoto()
	reference := attachmentTestReference(t, photo)
	parsed, err := AttachmentRefFromURI(reference.URI())
	if err != nil || parsed == nil || !reflect.DeepEqual(*parsed, reference) {
		t.Fatalf("got %+v %v", parsed, err)
	}
	if contains, err := store.Contains(&reference); err != nil || contains {
		t.Fatalf("got %v %v", contains, err)
	}
	if err := store.Install(&reference, photo); err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Clone(photo)
	corrupt[100] ^= 1
	if err := os.WriteFile(filepath.Join(store.Root(), reference.Sha256), corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Read(&reference); err == nil {
		t.Fatal("a corrupt blob was read")
	}
	if contains, err := store.Contains(&reference); err != nil || contains {
		t.Fatalf("got %v %v", contains, err)
	}
	if err := store.Install(&reference, photo); err != nil {
		t.Fatal(err)
	}
	if read, err := store.Read(&reference); err != nil || !bytes.Equal(read, photo) {
		t.Fatalf("read: %v", err)
	}
	bad := reference
	bad.Sha256 = "../escape"
	if _, err := store.Contains(&bad); err == nil {
		t.Fatal("an escaping digest was accepted")
	}
}

func TestLegacyInlineImageListsAreAcceptedButReferencedListsAreBounded(t *testing.T) {
	inline := make([]acp.ContentBlock, 11)
	for i := range inline {
		inline[i] = acp.ContentBlock{Image: &acp.ImageContent{Data: "legacy", MimeType: "image/png"}}
	}
	if _, err := References(inline); err != nil {
		t.Fatal(err)
	}
	photo := attachmentTestPhoto()
	reference := attachmentTestReference(t, photo)
	if _, err := References(attachmentTestBlocks(&reference, 11)); err == nil {
		t.Fatal("eleven referenced images were accepted")
	}
}

func TestFileAttachmentNamesAndMetadataAreSafe(t *testing.T) {
	for _, c := range []struct{ raw, expected string }{
		{"../../etc/passwd", "passwd"},
		{`C:\foo\bar.txt`, "bar.txt"},
		{"C:relative.txt", "relative.txt"},
		{" foo\x00\n\u007f.txt ", "foo.txt"},
		{".", "attachment"},
		{"..", "attachment"},
		{"", "attachment"},
	} {
		if got := SanitizeFilename(c.raw); got != c.expected {
			t.Errorf("SanitizeFilename(%q) = %q, want %q", c.raw, got, c.expected)
		}
	}
	long := SanitizeFilename(strings.Repeat("界", 200) + ".pdf")
	if want := strings.Repeat("界", 41) + ".pdf"; long != want {
		t.Fatalf("long name %q, want %q", long, want)
	}
	reference, err := NewFileAttachmentRef([]byte("abc"), long, " text/plain ")
	if err != nil {
		t.Fatal(err)
	}
	if reference.MimeType != "text/plain" {
		t.Fatalf("MIME type %q", reference.MimeType)
	}
	decoded, err := FileAttachmentRefFromURI(reference.URI())
	if err != nil {
		t.Fatal(err)
	}
	if decoded == nil || *decoded != reference {
		t.Fatalf("round trip %+v, want %+v", decoded, reference)
	}
	blocks := make([]acp.ContentBlock, MaxFiles+1)
	for i := range blocks {
		blocks[i] = reference.ContentBlock()
	}
	if _, err := FileReferences(blocks); err == nil {
		t.Fatal("more than MaxFiles file references were accepted")
	}
	if _, err := FileAttachmentRefFromURI(fileURIPrefix + strings.Repeat("x", 2048)); err == nil {
		t.Fatal("an oversized reference was accepted")
	}
	if reference.Verify([]byte("xyz")) == nil {
		t.Fatal("other bytes of the same size verified")
	}
	if reference.Verify([]byte("abcd")) == nil {
		t.Fatal("longer bytes verified")
	}
	if _, err := NewFileAttachmentRef(nil, "empty", "text/plain\r\n"); err == nil {
		t.Fatal("a MIME type with control characters was accepted")
	}
	bad := reference
	bad.Sha256 = strings.ToUpper(bad.Sha256)
	if bad.Validate() == nil {
		t.Fatal("an uppercase digest validated")
	}
	bad = reference
	bad.Size = MaxFileBytes + 1
	if bad.Validate() == nil {
		t.Fatal("an oversized reference validated")
	}
}

func TestVisitArchiveArtifactsCancellationDuringBlob(t *testing.T) {
	store := NewAttachmentStore(t.TempDir())
	data := bytes.Repeat([]byte("blob"), 64<<10)
	path := filepath.Join(store.Root(), LowerHex(attachmentDigest(data)))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reports := 0
	ctx = WithLiveSyncProgress(ctx, func() {
		reports++
		// One directory entry, then multiple reads before the visitor runs.
		if reports == 3 {
			cancel()
		}
	})
	visited := false
	err := store.VisitArchiveArtifactsContext(ctx, func(NativeArtifact) error {
		visited = true
		return nil
	})
	if !errors.Is(err, context.Canceled) || reports != 3 || visited {
		t.Fatalf("reports=%d visited=%t err=%v, want cancellation during the read", reports, visited, err)
	}
}

func TestVisitArchiveArtifactsStopsBeforeCorruptBlob(t *testing.T) {
	store := NewAttachmentStore(t.TempDir())
	first := LowerHex(attachmentDigest(nil))
	for _, name := range []string{first, strings.Repeat("f", 64)} {
		if err := os.WriteFile(filepath.Join(store.Root(), name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	stop := errors.New("stop")
	err := store.VisitArchiveArtifactsContext(t.Context(), func(a NativeArtifact) error {
		if a.RelativePath != filepath.Join(ArchiveAttachmentDir, first) {
			t.Fatalf("visited %q", a.RelativePath)
		}
		return stop
	})
	if err != stop {
		t.Fatalf("got %v, want callback error unchanged", err)
	}
	if _, err := os.Stat(attachmentWithExtension(store.Root(), "lock")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected no lock file after archive read, got %v", err)
	}
}

func TestVisitArchiveArtifactsRejectsInvalidBlobs(t *testing.T) {
	check := func(want string, create func(string) error) {
		t.Helper()
		store := NewAttachmentStore(t.TempDir())
		if err := create(filepath.Join(store.Root(), LowerHex(attachmentDigest(nil)))); err != nil {
			t.Fatal(err)
		}
		err := store.VisitArchiveArtifacts(func(a NativeArtifact) error {
			t.Fatalf("visited invalid blob %q", a.RelativePath)
			return nil
		})
		if err == nil || err.Error() != want {
			t.Fatalf("got %v, want %q", err, want)
		}
	}
	check("attachment is not a regular file", func(path string) error { return os.Mkdir(path, 0700) })
	if runtime.GOOS != "windows" {
		check("attachment is not a regular file", func(path string) error { return os.Symlink("missing", path) })
	}
	check("attachment exceeds file budget", func(path string) error { return os.WriteFile(path, make([]byte, MaxFileBytes+1), 0600) })
	check("corrupt attachment in checkpoint", func(path string) error { return os.WriteFile(path, []byte("changed"), 0600) })
}

func TestFileAttachmentCheckpointPreservesBlobsAndResolvesWorkerPath(t *testing.T) {
	store := AttachmentStoreWorker(t.TempDir())
	restored := AttachmentStoreWorker(t.TempDir())
	data := bytes.Repeat([]byte{0xa5}, MaxFileBytes)
	reference, err := NewFileAttachmentRef(data, "input.bin", "application/octet-stream")
	if err != nil {
		t.Fatal(err)
	}
	empty, err := NewFileAttachmentRef([]byte{}, "empty.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if present, err := store.ContainsFile(&reference); err != nil || present {
		t.Fatalf("contains before install: %v, %v", present, err)
	}
	if err := store.InstallFile(&reference, data); err != nil {
		t.Fatal(err)
	}
	if err := store.InstallFile(&empty, []byte{}); err != nil {
		t.Fatal(err)
	}
	path, err := store.MaterializeFile(&reference)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, len(data)), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := store.MaterializeFile(&reference)
	if err != nil {
		t.Fatal(err)
	}
	if again != path {
		t.Fatalf("materialized at %q, then %q", path, again)
	}
	if written, err := os.ReadFile(path); err != nil || !bytes.Equal(written, data) {
		t.Fatalf("materialized file was not repaired: %v", err)
	}

	if err := os.WriteFile(filepath.Join(store.Root(), ".tmp123"), data[:1], 0600); err != nil {
		t.Fatal(err)
	}
	count := 0
	err = store.VisitArchiveArtifacts(func(artifact NativeArtifact) error {
		count++
		blob, ok := artifact.Data.(NativeArtifactDataBytes)
		if !ok || artifact.Mode != 0600 || artifact.RelativePath != filepath.Join(ArchiveAttachmentDir, LowerHex(attachmentDigest(blob))) {
			t.Fatalf("unexpected attachment %q (%T, %o)", artifact.RelativePath, artifact.Data, artifact.Mode)
		}
		installed, err := restored.RestoreArtifact(artifact.RelativePath, blob)
		if err == nil && !installed {
			t.Fatalf("artifact %s was not restored", artifact.RelativePath)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("%d artifacts", count)
	}
	read, err := restored.ReadFile(&empty)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read, []byte{}) {
		t.Fatalf("empty file read %v", read)
	}
	prompt := []acp.ContentBlock{reference.ContentBlock()}
	if !HasReferences(prompt) {
		t.Fatal("a file reference is not a reference")
	}
	if err := restored.Resolve(prompt); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(restored.Root(), "files", reference.Sha256[:16], "input.bin")
	if prompt[0].Text == nil || !strings.HasSuffix(prompt[0].Text.Text, " at "+path) {
		t.Fatalf("resolved prompt %+v", prompt[0])
	}
	if written, err := os.ReadFile(path); err != nil || !bytes.Equal(written, data) {
		t.Fatalf("resolved file differs: %v", err)
	}

	if err := restored.RemoveSessionData(); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.ContainsFile(&reference); err == nil {
		t.Fatal("a deleted store answered contains")
	}
	if _, err := restored.ReadFile(&reference); err == nil {
		t.Fatal("a deleted store answered a read")
	}
	if _, err := restored.MaterializeFile(&reference); err == nil {
		t.Fatal("a deleted store materialized a file")
	}
	if err := restored.InstallFile(&reference, data); err == nil {
		t.Fatal("a deleted store installed a file")
	}
	if _, err := os.Stat(restored.Root()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the deleted store's root remains: %v", err)
	}
}

// serde refuses null for every member of a file reference; a URI or relay
// request carrying one must not decode as a zero-sized file.
func TestFileAttachmentRefsRefuseNullMembersAsSerdeDoes(t *testing.T) {
	empty := sha256.Sum256(nil)
	digest := hex.EncodeToString(empty[:])
	body := `{"sha256":"` + digest + `","filename":"empty","mime_type":"text/plain","size":null}`
	var reference FileAttachmentRef
	if err := json.Unmarshal([]byte(body), &reference); err == nil {
		t.Fatalf("a null size decoded as %+v", reference)
	}
	if decoded, err := FileAttachmentRefFromURI(fileURIPrefix + base64.RawURLEncoding.EncodeToString([]byte(body))); err == nil {
		t.Fatalf("a URI with a null size decoded as %+v", decoded)
	}
	valid := strings.Replace(body, `"size":null`, `"size":0`, 1)
	if err := json.Unmarshal([]byte(valid), &reference); err != nil || reference.Size != 0 || reference.Sha256 != digest {
		t.Fatalf("the zero-size reference = %+v, %v", reference, err)
	}
}

// Rust's URL_SAFE_NO_PAD refuses a line break inside a file reference URI,
// which Go's decoders would skip.
func TestFileAttachmentURIsWithALineBreakAreInvalid(t *testing.T) {
	reference, err := NewFileAttachmentRef([]byte("abc"), "notes.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	uri := reference.URI()
	split := len(fileURIPrefix) + 8
	for _, linebreak := range []string{"\n", "\r\n"} {
		broken := uri[:split] + linebreak + uri[split:]
		if decoded, err := FileAttachmentRefFromURI(broken); err == nil {
			t.Fatalf("a URI with %q decoded as %+v", linebreak, decoded)
		}
	}
	if decoded, err := FileAttachmentRefFromURI(uri); err != nil || *decoded != reference {
		t.Fatalf("the intact URI = %+v, %v", decoded, err)
	}
}

func TestAttachmentStoreCopyArtifacts(t *testing.T) {
	s, err := AttachmentStoreControllerAt(DataLayoutAt(t.TempDir()), "test")
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "attachments")
	if n, d, e := s.CopyArtifactsTo(dst); n != 0 || d || e != nil {
		t.Fatal(n, d, e)
	}
	if err := os.MkdirAll(s.Root(), 0700); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("photo"), 20000)
	name := LowerHex(attachmentDigest(data))
	for _, file := range []string{name, ".temp"} {
		if err := os.WriteFile(filepath.Join(s.Root(), file), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if n, d, e := s.CopyArtifactsTo(dst); n != 1 || d || e != nil {
		t.Fatal(n, d, e)
	}
	if got, err := os.ReadFile(filepath.Join(dst, name)); err != nil || !bytes.Equal(got, data) {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Root(), name), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CopyArtifactsTo(t.TempDir()); err == nil {
		t.Fatal("accepted corruption")
	}
	if err := s.RemoveSessionData(); err != nil {
		t.Fatal(err)
	}
	if n, d, e := s.CopyArtifactsTo(dst); n != 0 || !d || e != nil {
		t.Fatal(n, d, e)
	}
}
