// Port of mj-core/src/attachment.rs.
//
// Session-private immutable attachment blobs resolved at the ACP boundary.

package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"

	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

const MaxImages = 10
const MaxImageBytes = 700 * 1024
const MaxFiles = 10

// MaxFileBytes: a 5 MiB payload expands to about 6.67 MiB in base64, leaving
// room for the JSON envelope within the relay's MaxFrameBytes (8 MiB).
const MaxFileBytes = 5 * 1024 * 1024
const AttachmentDir = "attachments"
const ArchiveAttachmentDir = "mj-attachments"
const uriPrefix = "mj-attachment:"
const fileURIPrefix = "mj-file-attachment:"

type AttachmentRef struct {
	Sha256   string `json:"sha256"`
	MimeType string `json:"mime_type"`
	Size     int    `json:"size"`
	Width    uint32 `json:"width"`
	Height   uint32 `json:"height"`
}

func (r *AttachmentRef) UnmarshalJSON(data []byte) error {
	type plain AttachmentRef
	return transcriptStrictDecode(data, (*plain)(r), true)
}

func NewAttachmentRef(bytes []byte, mimeType string, width, height uint32) (AttachmentRef, error) {
	reference := AttachmentRef{
		Sha256:   LowerHex(attachmentDigest(bytes)),
		MimeType: mimeType,
		Size:     len(bytes),
		Width:    width,
		Height:   height,
	}
	if err := reference.Verify(bytes); err != nil {
		return AttachmentRef{}, err
	}
	return reference, nil
}

func attachmentDigest(bytes []byte) []byte {
	sum := sha256.Sum256(bytes)
	return sum[:]
}

// attachmentIsDigest reports a lowercase hex SHA-256 digest.
func attachmentIsDigest(text string) bool {
	if len(text) != 64 {
		return false
	}
	for i := 0; i < len(text); i++ {
		if b := text[i]; !(b >= '0' && b <= '9') && !(b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

func (r *AttachmentRef) Validate() error {
	if !attachmentIsDigest(r.Sha256) {
		return errors.New("invalid attachment digest")
	}
	if !(r.Size > 0 && r.Size <= MaxImageBytes) {
		return errors.New("image must be at most 700 KiB")
	}
	switch r.MimeType {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return errors.New("unsupported attachment format")
	}
	if !(r.Width > 0 && r.Height > 0 && uint64(r.Width)*uint64(r.Height) <= 64*1024*1024) {
		return errors.New("invalid attachment dimensions")
	}
	return nil
}

func (r *AttachmentRef) Verify(data []byte) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if len(data) != r.Size || LowerHex(attachmentDigest(data)) != r.Sha256 {
		return errors.New("attachment data does not match its digest or size")
	}
	correctFormat := false
	switch r.MimeType {
	case "image/png":
		correctFormat = bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n"))
	case "image/jpeg":
		correctFormat = bytes.HasPrefix(data, []byte("\xff\xd8\xff"))
	case "image/webp":
		correctFormat = bytes.HasPrefix(data, []byte("RIFF")) && len(data) >= 12 && string(data[8:12]) == "WEBP"
	}
	if !correctFormat {
		return errors.New("attachment media type does not match its data")
	}
	return nil
}

func (r *AttachmentRef) URI() string {
	encoded, err := transcriptMarshal(r)
	if err != nil {
		panic("attachment metadata serializes")
	}
	return uriPrefix + base64.RawURLEncoding.EncodeToString(encoded)
}

// AttachmentRefFromURI reads an attachment reference URI. It returns nil
// for a URI that is not one.
func AttachmentRefFromURI(uri string) (*AttachmentRef, error) {
	encoded, ok := strings.CutPrefix(uri, uriPrefix)
	if !ok {
		return nil, nil
	}
	if len(encoded) > 1024 {
		return nil, errors.New("attachment reference is too large")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode attachment reference: %w", err)
	}
	var reference AttachmentRef
	if err := json.Unmarshal(decoded, &reference); err != nil {
		return nil, err
	}
	if err := reference.Validate(); err != nil {
		return nil, err
	}
	return &reference, nil
}

func (r *AttachmentRef) ContentBlock() acp.ContentBlock {
	uri := r.URI()
	return acp.ContentBlock{Kind: acp.ContentBlockKindImage, Image: &acp.ImageContent{Data: "", MimeType: r.MimeType, URI: &uri}}
}

type FileAttachmentRef struct {
	Sha256   string `json:"sha256"`
	Filename string `json:"filename"`
	MimeType string `json:"mime_type"`
	Size     int    `json:"size"`
}

func (r *FileAttachmentRef) UnmarshalJSON(data []byte) error {
	type plain FileAttachmentRef
	// serde refuses null for every member; encoding/json would leave the
	// field at its zero value.
	if err := serdejson.Decode(data, (*plain)(r), serdejson.Options{Deny: true, RejectNull: true}); err != nil {
		return err
	}
	if r.Size < 0 {
		return fmt.Errorf("invalid value: integer `%d`, expected usize", r.Size)
	}
	return nil
}

// SanitizeFilename reduces name to one safe path segment: its last
// component, without a drive prefix, control characters or colons, trimmed
// and at most 128 bytes long (keeping its extension). An empty or dot-only
// result is "attachment".
func SanitizeFilename(name string) string {
	const maxFilenameBytes = 128
	if index := strings.LastIndexAny(name, "/\\"); index >= 0 {
		name = name[index+1:]
	}
	if len(name) >= 2 && name[1] == ':' && (name[0] >= 'a' && name[0] <= 'z' || name[0] >= 'A' && name[0] <= 'Z') {
		name = name[2:]
	}
	var cleaned strings.Builder
	for _, ch := range name {
		if ch < 0x20 || ch == 0x7f {
			continue
		}
		if ch == ':' {
			ch = '_'
		}
		cleaned.WriteRune(ch)
	}
	name = strings.TrimSpace(cleaned.String())
	if name == "" || name == "." || name == ".." {
		return "attachment"
	}
	if len(name) <= maxFilenameBytes {
		return name
	}
	stem, extension := name, ""
	if index := strings.LastIndexByte(name, '.'); index > 0 && len(name)-index < maxFilenameBytes {
		stem, extension = name[:index], name[index:]
	}
	end := maxFilenameBytes - len(extension)
	if end >= len(stem) {
		end = len(stem)
	} else {
		for end > 0 && !utf8RuneStart(stem[end]) {
			end--
		}
	}
	truncated := strings.TrimRightFunc(stem[:end], unicode.IsSpace) + extension
	if truncated == "" || truncated == "." || truncated == ".." {
		return "attachment"
	}
	return truncated
}

// fileAttachmentMimeHasControl is Rust's `chars().any(char::is_control)`.
func fileAttachmentMimeHasControl(mimeType string) bool {
	return strings.IndexFunc(mimeType, unicode.IsControl) >= 0
}

func NewFileAttachmentRef(bytes []byte, filename, mimeType string) (FileAttachmentRef, error) {
	if fileAttachmentMimeHasControl(mimeType) {
		return FileAttachmentRef{}, errors.New("invalid file attachment MIME type")
	}
	if len(bytes) > MaxFileBytes {
		return FileAttachmentRef{}, errors.New("file attachment exceeds 5 MiB")
	}
	reference := FileAttachmentRef{
		Sha256:   LowerHex(attachmentDigest(bytes)),
		Filename: SanitizeFilename(filename),
		MimeType: strings.TrimSpace(mimeType),
		Size:     len(bytes),
	}
	if err := reference.Verify(bytes); err != nil {
		return FileAttachmentRef{}, err
	}
	return reference, nil
}

func (r *FileAttachmentRef) Validate() error {
	if !attachmentIsDigest(r.Sha256) {
		return errors.New("invalid attachment digest")
	}
	if r.Size > MaxFileBytes {
		return errors.New("file attachment exceeds 5 MiB")
	}
	if r.Filename != SanitizeFilename(r.Filename) {
		return errors.New("invalid attachment filename")
	}
	if !(r.MimeType != "" && len(r.MimeType) <= 128 && strings.TrimSpace(r.MimeType) == r.MimeType &&
		!fileAttachmentMimeHasControl(r.MimeType)) {
		return errors.New("invalid file attachment MIME type")
	}
	return nil
}

func (r *FileAttachmentRef) Verify(data []byte) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if len(data) != r.Size || LowerHex(attachmentDigest(data)) != r.Sha256 {
		return errors.New("attachment data does not match its digest or size")
	}
	return nil
}

func (r *FileAttachmentRef) URI() string {
	encoded, err := transcriptMarshal(r)
	if err != nil {
		panic("attachment metadata serializes")
	}
	return fileURIPrefix + base64.RawURLEncoding.EncodeToString(encoded)
}

// FileAttachmentRefFromURI reads a file attachment reference URI. It returns
// nil for a URI that is not one.
func FileAttachmentRefFromURI(uri string) (*FileAttachmentRef, error) {
	encoded, ok := strings.CutPrefix(uri, fileURIPrefix)
	if !ok {
		return nil, nil
	}
	if len(uri) > 2048 {
		return nil, errors.New("file attachment reference is too large")
	}
	// Go's decoders skip CR and LF even in strict mode; Rust's
	// URL_SAFE_NO_PAD refuses them.
	if strings.ContainsAny(encoded, "\r\n") {
		return nil, errors.New("decode file attachment reference: invalid byte: line break")
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode file attachment reference: %w", err)
	}
	var reference FileAttachmentRef
	if err := json.Unmarshal(decoded, &reference); err != nil {
		return nil, err
	}
	if err := reference.Validate(); err != nil {
		return nil, err
	}
	return &reference, nil
}

func (r *FileAttachmentRef) ContentBlock() acp.ContentBlock {
	mimeType := r.MimeType
	size := int64(r.Size)
	return acp.ContentBlock{Kind: acp.ContentBlockKindResourceLink, ResourceLink: &acp.ResourceLink{
		Name:     r.Filename,
		URI:      r.URI(),
		MimeType: &mimeType,
		Size:     &size,
	}}
}

// FileReference reads the file attachment reference a resource link
// carries, if any.
func FileReference(link *acp.ResourceLink) (*FileAttachmentRef, error) {
	reference, err := FileAttachmentRefFromURI(link.URI)
	if err != nil {
		return nil, err
	}
	if reference != nil && !(link.Name == reference.Filename &&
		(link.MimeType == nil || *link.MimeType == reference.MimeType) &&
		(link.Size == nil || *link.Size == int64(reference.Size))) {
		return nil, errors.New("attachment reference conflicts with resource link")
	}
	return reference, nil
}

func FileReferences(prompt []acp.ContentBlock) ([]FileAttachmentRef, error) {
	result := []FileAttachmentRef{}
	for i := range prompt {
		if prompt[i].ResourceLink == nil {
			continue
		}
		reference, err := FileReference(prompt[i].ResourceLink)
		if err != nil {
			return nil, err
		}
		if reference == nil {
			continue
		}
		if len(result) >= MaxFiles {
			return nil, errors.New("a message can contain at most 10 files")
		}
		result = append(result, *reference)
	}
	return result, nil
}

func HasFileReferences(prompt []acp.ContentBlock) bool {
	for _, block := range prompt {
		if block.ResourceLink != nil && strings.HasPrefix(block.ResourceLink.URI, fileURIPrefix) {
			return true
		}
	}
	return false
}

// ImageReference reads the attachment reference an image carries, if any.
func ImageReference(image *acp.ImageContent) (*AttachmentRef, error) {
	if image.URI == nil {
		return nil, nil
	}
	reference, err := AttachmentRefFromURI(*image.URI)
	if err != nil {
		return nil, err
	}
	if reference != nil && !(image.Data == "" && image.MimeType == reference.MimeType) {
		return nil, errors.New("attachment reference conflicts with image data")
	}
	return reference, nil
}

func References(prompt []acp.ContentBlock) ([]AttachmentRef, error) {
	images := 0
	result := []AttachmentRef{}
	for i := range prompt {
		if prompt[i].Image == nil {
			continue
		}
		images++
		reference, err := ImageReference(prompt[i].Image)
		if err != nil {
			return nil, err
		}
		if reference != nil {
			result = append(result, *reference)
		}
	}
	// Older workers could persist prompts with more inline images. Keep those
	// historical prompts readable during replay; the limit applies to the
	// content-addressed attachment form introduced by this protocol.
	if len(result) != 0 && images > MaxImages {
		return nil, errors.New("a message can contain at most 10 images")
	}
	return result, nil
}

func HasReferences(prompt []acp.ContentBlock) bool {
	if HasFileReferences(prompt) {
		return true
	}
	for _, block := range prompt {
		if block.Image != nil && block.Image.URI != nil && strings.HasPrefix(*block.Image.URI, uriPrefix) {
			return true
		}
	}
	return false
}

type AttachmentStore struct {
	root string
}

func NewAttachmentStore(root string) AttachmentStore {
	return AttachmentStore{root: root}
}

func AttachmentStoreController(sessionID string) (AttachmentStore, error) {
	return AttachmentStoreControllerAt(CurrentDataLayout(), sessionID)
}

func AttachmentStoreControllerAt(layout DataLayout, sessionID string) (AttachmentStore, error) {
	if err := ValidateID("session", sessionID); err != nil {
		return AttachmentStore{}, err
	}
	return NewAttachmentStore(layout.SessionAttachmentsDir(sessionID)), nil
}

func AttachmentStoreWorker(root string) AttachmentStore {
	return NewAttachmentStore(filepath.Join(root, AttachmentDir))
}

func (s *AttachmentStore) Root() string { return s.root }

// lock takes the store's file lock. Release it by closing the result.
func (s *AttachmentStore) lock() (*FileLock, error) {
	parent := filepath.Dir(s.root)
	if parent == s.root {
		return nil, errors.New("attachment store has no parent")
	}
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(attachmentWithExtension(s.root, "lock"), os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		return nil, err
	}
	if err := attachmentLockFile(file); err != nil {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, fmt.Errorf("lock attachment store: %w", err)
	}
	return NewFileLock(file), nil
}

// attachmentWithExtension is Rust's Path::with_extension: path with its file
// name's extension replaced by (or extended with) extension.
func attachmentWithExtension(path, extension string) string {
	name := filepath.Base(path)
	stem := name
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		stem = name[:dot]
	}
	return filepath.Join(filepath.Dir(path), stem+"."+extension)
}

func (s *AttachmentStore) ensureOpen() error {
	_, err := os.Lstat(attachmentWithExtension(s.root, "deleted"))
	if err == nil {
		return errAttachmentDeleted
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveSessionData writes a tombstone that prevents a late
// clipboard/upload task recreating a deleted session's store. The lock also
// coordinates native and daemon processes.
func (s *AttachmentStore) RemoveSessionData() error {
	lock, err := s.lock()
	if err != nil {
		return err
	}
	defer lock.Drop()
	tombstone, err := os.Create(attachmentWithExtension(s.root, "deleted"))
	if err != nil {
		return err
	}
	syncErr := tombstone.Sync()
	tombstone.Close() //nolint:errcheck // empty tombstone already synced: its existence is the record
	if syncErr != nil {
		return syncErr
	}
	if err := RemoveDirAllChecked(s.root); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return attachmentSyncDir(filepath.Dir(s.root))
	}
	return nil
}

// attachmentSyncDir makes a directory's entries durable (Unix only).
func attachmentSyncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close() //nolint:errcheck // read-only handle
	return dir.Sync()
}

// attachmentPersist writes data to a temporary file in dir, syncs it and
// renames it over path in one step, as tempfile's persist does.
func attachmentPersist(dir, path string, data []byte) error {
	file, err := os.CreateTemp(dir, ".tmp")
	if err != nil {
		return err
	}
	name := file.Name()
	if _, err := file.Write(data); err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		RemoveLeftover(name, LeftoverScratch)
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		RemoveLeftover(name, LeftoverScratch)
		return err
	}
	if err := file.Close(); err != nil {
		RemoveLeftover(name, LeftoverScratch)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		RemoveLeftover(name, LeftoverScratch)
		return err
	}
	if runtime.GOOS != "windows" {
		return attachmentSyncDir(dir)
	}
	return nil
}

func (s *AttachmentStore) Install(reference *AttachmentRef, data []byte) error {
	lock, err := s.lock()
	if err != nil {
		return err
	}
	defer lock.Drop()
	if err := s.ensureOpen(); err != nil {
		return err
	}
	if err := reference.Verify(data); err != nil {
		return err
	}
	if err := os.MkdirAll(s.root, 0o777); err != nil {
		return fmt.Errorf("create image attachment store: %w", err)
	}
	path := filepath.Join(s.root, reference.Sha256)
	valid, err := s.existingAttachmentValid(reference)
	if err != nil {
		return err
	}
	if valid != nil && *valid {
		return nil
	}
	return writeAttachment(path, data)
}

func (s *AttachmentStore) Read(reference *AttachmentRef) ([]byte, error) {
	if err := reference.Validate(); err != nil {
		return nil, err
	}
	path := filepath.Join(s.root, reference.Sha256)
	data, found, err := readAttachment(path, reference.Size)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("missing image attachment %s", reference.Sha256)
	}
	if err := reference.Verify(data); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *AttachmentStore) Contains(reference *AttachmentRef) (bool, error) {
	if err := reference.Validate(); err != nil {
		return false, err
	}
	valid, err := s.existingAttachmentValid(reference)
	if err != nil {
		return false, err
	}
	return valid != nil && *valid, nil
}

func (s *AttachmentStore) existingAttachmentValid(reference *AttachmentRef) (*bool, error) {
	return existingAttachmentValid(filepath.Join(s.root, reference.Sha256), reference.Size, reference.Verify)
}

func (s *AttachmentStore) InstallFile(reference *FileAttachmentRef, data []byte) error {
	lock, err := s.lock()
	if err != nil {
		return err
	}
	defer lock.Drop()
	if err := s.ensureOpen(); err != nil {
		return err
	}
	if err := reference.Verify(data); err != nil {
		return err
	}
	if err := ensureAttachmentDirectory(s.root); err != nil {
		return err
	}
	path := filepath.Join(s.root, reference.Sha256)
	valid, err := existingAttachmentValid(path, reference.Size, reference.Verify)
	if err != nil {
		return err
	}
	if valid == nil || !*valid {
		return writeAttachment(path, data)
	}
	return nil
}

func (s *AttachmentStore) ReadFile(reference *FileAttachmentRef) ([]byte, error) {
	lock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer lock.Drop()
	if err := s.ensureOpen(); err != nil {
		return nil, err
	}
	return s.readFileBlob(reference)
}

func (s *AttachmentStore) readFileBlob(reference *FileAttachmentRef) ([]byte, error) {
	if err := reference.Validate(); err != nil {
		return nil, err
	}
	path := filepath.Join(s.root, reference.Sha256)
	exists, err := attachmentDirectoryExists(s.root)
	if err != nil {
		return nil, err
	}
	var data []byte
	found := false
	if exists {
		if data, found, err = readAttachment(path, reference.Size); err != nil {
			return nil, err
		}
	}
	if !found {
		return nil, fmt.Errorf("missing file attachment %s", reference.Sha256)
	}
	if err := reference.Verify(data); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *AttachmentStore) ContainsFile(reference *FileAttachmentRef) (bool, error) {
	lock, err := s.lock()
	if err != nil {
		return false, err
	}
	defer lock.Drop()
	if err := s.ensureOpen(); err != nil {
		return false, err
	}
	if err := reference.Validate(); err != nil {
		return false, err
	}
	exists, err := attachmentDirectoryExists(s.root)
	if err != nil || !exists {
		return false, err
	}
	valid, err := existingAttachmentValid(filepath.Join(s.root, reference.Sha256), reference.Size, reference.Verify)
	if err != nil {
		return false, err
	}
	return valid != nil && *valid, nil
}

// MaterializeFile writes reference's blob as a readable file named after it,
// under files/<digest prefix>/, and returns its path. No level of that path
// may be a symlink.
func (s *AttachmentStore) MaterializeFile(reference *FileAttachmentRef) (string, error) {
	lock, err := s.lock()
	if err != nil {
		return "", err
	}
	defer lock.Drop()
	if err := s.ensureOpen(); err != nil {
		return "", err
	}
	data, err := s.readFileBlob(reference)
	if err != nil {
		return "", err
	}
	files := filepath.Join(s.root, "files")
	if err := ensureAttachmentDirectory(files); err != nil {
		return "", err
	}
	digestDir := filepath.Join(files, reference.Sha256[:16])
	if err := ensureAttachmentDirectory(digestDir); err != nil {
		return "", err
	}
	path := filepath.Join(digestDir, reference.Filename)
	valid, err := existingAttachmentValid(path, reference.Size, reference.Verify)
	if err != nil {
		return "", err
	}
	if valid == nil || !*valid {
		if err := writeAttachment(path, data); err != nil {
			return "", err
		}
	}
	return path, nil
}

// VisitArchiveArtifacts visits verified blobs in digest order, independently
// of prompt references. Writers publish by rename, so readers can ignore
// unfinished temporary files and verify each digest without a store lock.
func (s *AttachmentStore) VisitArchiveArtifacts(visit func(NativeArtifact) error) error {
	return s.VisitArchiveArtifactsContext(context.Background(), visit)
}

// VisitArchiveArtifactsContext observes cancellation and live sync progress
// while scanning entries and reading each blob.
func (s *AttachmentStore) VisitArchiveArtifactsContext(ctx context.Context, visit func(NativeArtifact) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := LiveSyncProgress(ctx); err != nil {
			return err
		}
		digest := entry.Name()
		if !attachmentIsDigest(digest) {
			continue
		}
		if !entry.Type().IsRegular() {
			return errors.New("attachment is not a regular file")
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Size() > MaxFileBytes {
			return errors.New("attachment exceeds file budget")
		}
		file, err := os.Open(filepath.Join(s.root, digest))
		if err != nil {
			return err
		}
		data, err := io.ReadAll(LiveSyncReader(ctx, file))
		file.Close() //nolint:errcheck // read-only handle
		if err != nil {
			return err
		}
		if LowerHex(attachmentDigest(data)) != digest {
			return errors.New("corrupt attachment in checkpoint")
		}
		if err := visit(NativeArtifact{
			RelativePath: filepath.Join(ArchiveAttachmentDir, digest),
			Data:         NativeArtifactDataBytes(data),
			Mode:         0o600,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *AttachmentStore) RestoreArtifact(relativePath string, data []byte) (bool, error) {
	lock, err := s.lock()
	if err != nil {
		return false, err
	}
	defer lock.Drop()
	if err := s.ensureOpen(); err != nil {
		return false, err
	}
	relative, ok := attachmentStripPrefix(relativePath, ArchiveAttachmentDir)
	if !ok {
		return false, nil
	}
	if len(relative) != 1 {
		return false, errors.New("invalid archived attachment path")
	}
	digest := relative[0]
	if !(len(data) <= MaxFileBytes && LowerHex(attachmentDigest(data)) == digest) {
		return false, errors.New("archived attachment failed integrity check")
	}
	if err := os.MkdirAll(s.root, 0o777); err != nil {
		return false, err
	}
	if err := writeAttachment(filepath.Join(s.root, digest), data); err != nil {
		return false, err
	}
	return true, nil
}

// attachmentStripPrefix is Rust's Path::strip_prefix by component: the
// normal components of path after prefix, and whether path starts with it.
func attachmentStripPrefix(path, prefix string) ([]string, bool) {
	components := attachmentComponents(path)
	prefixComponents := attachmentComponents(prefix)
	if len(components) < len(prefixComponents) {
		return nil, false
	}
	for i, component := range prefixComponents {
		if components[i] != component {
			return nil, false
		}
	}
	return components[len(prefixComponents):], true
}

// attachmentComponents splits a relative path into its components as Rust's
// Path::components does: empty and "." components after the first are
// dropped.
func attachmentComponents(path string) []string {
	var components []string
	for i, part := range strings.FieldsFunc(filepath.ToSlash(path), func(r rune) bool { return r == '/' }) {
		if part == "." && i > 0 {
			continue
		}
		components = append(components, part)
	}
	return components
}

func (s *AttachmentStore) Resolve(prompt []acp.ContentBlock) error {
	if _, err := References(prompt); err != nil {
		return err
	}
	if _, err := FileReferences(prompt); err != nil {
		return err
	}
	for i := range prompt {
		if image := prompt[i].Image; image != nil {
			reference, err := ImageReference(image)
			if err != nil {
				return err
			}
			if reference == nil {
				continue
			}
			data, err := s.Read(reference)
			if err != nil {
				return err
			}
			// Replace the image rather than writing through the pointer, which
			// other blocks or the caller may share.
			resolved := *image
			resolved.Data = base64.StdEncoding.EncodeToString(data)
			resolved.URI = nil
			prompt[i].Image = &resolved
		} else if link := prompt[i].ResourceLink; link != nil {
			reference, err := FileReference(link)
			if err != nil {
				return err
			}
			if reference == nil {
				continue
			}
			path, err := s.MaterializeFile(reference)
			if err != nil {
				return err
			}
			prompt[i] = acp.ContentBlock{Kind: acp.ContentBlockKindText, Text: &acp.TextContent{Text: fmt.Sprintf(
				"Attached file: %s (%s, %s) at %s",
				reference.Filename, reference.MimeType, formatByteSize(reference.Size), path,
			)}}
		}
	}
	return nil
}

func ensureAttachmentDirectory(path string) error {
	err := os.Mkdir(path, 0o777)
	switch {
	case err == nil:
		if runtime.GOOS != "windows" {
			parent := filepath.Dir(path)
			if parent == path {
				return errors.New("attachment directory has no parent")
			}
			return attachmentSyncDir(parent)
		}
	case errors.Is(err, fs.ErrExist):
		exists, err := attachmentDirectoryExists(path)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("attachment directory disappeared: %s", path)
		}
	default:
		return fmt.Errorf("create %s: %w", path, err)
	}
	return nil
}

func attachmentDirectoryExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("attachment directory is not a regular directory: %s", path)
	}
	return true, nil
}

// attachmentMetadata is path's own metadata (a symlink is not followed); nil
// when it does not exist. Anything but a regular file is an error.
func attachmentMetadata(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("attachment is not a regular file: %s", path)
	}
	return info, nil
}

// readAttachment reads the blob at path; found is false when it does not
// exist.
func readAttachment(path string, size int) (data []byte, found bool, err error) {
	info, err := attachmentMetadata(path)
	if err != nil || info == nil {
		return nil, false, err
	}
	if info.Size() != int64(size) {
		return nil, false, errors.New("attachment has incorrect size")
	}
	data, err = os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	return data, true, nil
}

// existingAttachmentValid reports whether path holds a valid copy (nil when
// it does not exist). A missing or corrupt blob is a cache miss. Filesystem
// errors and unsafe paths must be reported to the caller.
func existingAttachmentValid(path string, size int, verify func([]byte) error) (*bool, error) {
	info, err := attachmentMetadata(path)
	if err != nil || info == nil {
		return nil, err
	}
	valid := false
	if info.Size() != int64(size) {
		return &valid, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	valid = verify(data) == nil
	return &valid, nil
}

// writeAttachment replaces path with data in one rename. The store lock
// serializes writers.
func writeAttachment(path string, data []byte) error {
	return attachmentPersist(filepath.Dir(path), path, data)
}

func formatByteSize(size int) string {
	switch {
	case size < 1024:
		return fmt.Sprintf("%d B", size)
	case size < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(size)/1024.0)
	default:
		return fmt.Sprintf("%.1f MiB", float64(size)/(1024.0*1024.0))
	}
}

var errAttachmentDeleted = errors.New("this session was deleted; the attachment was not saved")

func (s *AttachmentStore) CopyArtifactsTo(destRoot string) (int, bool, error) {
	lock, err := s.lock()
	if err != nil {
		return 0, false, err
	}
	defer lock.Drop()
	if err := s.ensureOpen(); err != nil {
		if errors.Is(err, errAttachmentDeleted) {
			return 0, true, nil
		}
		return 0, false, err
	}
	if err := RejectSymlinks(filepath.Dir(s.root), filepath.Base(s.root), true); err != nil {
		return 0, false, err
	}
	var dst *ConfinedDir
	defer func() {
		if dst != nil {
			dst.Close() //nolint:errcheck // WriteAtomically syncs the directory.
		}
	}()
	copied := 0
	err = s.VisitArchiveArtifacts(func(f NativeArtifact) error {
		if dst == nil {
			var createErr error
			dst, createErr = ConfinedDirCreateRoot(destRoot)
			if createErr != nil {
				return createErr
			}
		}
		data, err := NativeArtifactDataBytesOf(f.Data)
		if err != nil {
			return err
		}
		if err := dst.WriteAtomically(filepath.Base(f.RelativePath), data, PublishCreateNew); err != nil {
			return err
		}
		copied++
		return nil
	})
	return copied, false, err
}
