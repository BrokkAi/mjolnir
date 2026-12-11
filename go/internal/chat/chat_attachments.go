// Port of mj-chat/src/chat/attachments.rs.

// Inline attachments for the chat composer.
//
// Images and files occupy tracked byte ranges in PromptPayload.Text.
// Marker-shaped text outside those ranges stays ordinary text.

package chat

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// ChatDraftPrefix is the prefix used for drafts whose payload is encoded as
// JSON.
const ChatDraftPrefix = core.ChatDraftPrefix

// ByteRange is a half-open byte range into a string (Rust's Range<usize>),
// serialized as serde serializes a Range: {"start":..,"end":..}.
type ByteRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// UnmarshalJSON requires both bounds, as serde does.
func (r *ByteRange) UnmarshalJSON(data []byte) error {
	if err := serdejson.RequireFields(data, "start", "end"); err != nil {
		return err
	}
	type plain ByteRange
	return json.Unmarshal(data, (*plain)(r))
}

func (r ByteRange) Len() int {
	if r.End < r.Start {
		return 0
	}
	return r.End - r.Start
}

func (r ByteRange) IsEmpty() bool {
	return r.End <= r.Start
}

// PromptPayload is the text and attachments currently in the composer.
type PromptPayload struct {
	Text   string        `json:"text"`
	Images []PromptImage `json:"images"`
	// Files is omitted from the JSON when empty (serde:
	// skip_serializing_if = "Vec::is_empty").
	Files []PromptFile `json:"files,omitempty"`
}

// MarshalJSON writes images as an array even when there are none, as serde
// writes an empty Vec, and files only when there are some.
func (p PromptPayload) MarshalJSON() ([]byte, error) {
	images := p.Images
	if images == nil {
		images = []PromptImage{}
	}
	return json.Marshal(struct {
		Text   string        `json:"text"`
		Images []PromptImage `json:"images"`
		Files  []PromptFile  `json:"files,omitempty"`
	}{p.Text, images, p.Files})
}

// UnmarshalJSON accepts the historical single-image form as well as the
// current tracked-attachment form, validating either.
func (p *PromptPayload) UnmarshalJSON(data []byte) error {
	if err := serdejson.RequireFields(data, "text"); err != nil {
		return err
	}
	var wire promptPayloadWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if string(bytes.TrimSpace(wire.RawFiles)) == "null" {
		return errors.New("invalid type: null, expected a sequence")
	}
	decoded, err := decodeWire(wire)
	if err != nil {
		return err
	}
	*p = decoded
	return nil
}

// Equal is Rust's derived PartialEq.
func (p *PromptPayload) Equal(other *PromptPayload) bool {
	if p.Text != other.Text || len(p.Images) != len(other.Images) || len(p.Files) != len(other.Files) {
		return false
	}
	for index := range p.Images {
		if !p.Images[index].Equal(&other.Images[index]) {
			return false
		}
	}
	for index := range p.Files {
		if !p.Files[index].Equal(&other.Files[index]) {
			return false
		}
	}
	return true
}

// PromptImage is one image and the marker that displays it in
// PromptPayload.Text.
type PromptImage struct {
	Range  ByteRange      `json:"range"`
	Number uint64         `json:"number"`
	Image  ClipboardImage `json:"image"`
}

// UnmarshalJSON requires every field, as serde does.
func (i *PromptImage) UnmarshalJSON(data []byte) error {
	if err := serdejson.RequireFields(data, "range", "number", "image"); err != nil {
		return err
	}
	type plain PromptImage
	return json.Unmarshal(data, (*plain)(i))
}

// Equal is Rust's derived PartialEq.
func (i *PromptImage) Equal(other *PromptImage) bool {
	return i.Range == other.Range && i.Number == other.Number && i.Image.Equal(&other.Image)
}

// PromptFile is one file and the marker that displays it in
// PromptPayload.Text.
type PromptFile struct {
	Range  ByteRange    `json:"range"`
	Number uint64       `json:"number"`
	File   AttachedFile `json:"file"`
}

// UnmarshalJSON requires every field, as serde does.
func (f *PromptFile) UnmarshalJSON(data []byte) error {
	if err := serdejson.RequireFields(data, "range", "number", "file"); err != nil {
		return err
	}
	type plain PromptFile
	return json.Unmarshal(data, (*plain)(f))
}

// Equal is Rust's derived PartialEq.
func (f *PromptFile) Equal(other *PromptFile) bool {
	return f.Range == other.Range && f.Number == other.Number && f.File.Equal(&other.File)
}

// filePlaceholder is a file marker still uploading or failed. Serialized in
// snake_case.
type filePlaceholder string

const (
	filePlaceholderPending filePlaceholder = "pending"
	filePlaceholderFailed  filePlaceholder = "failed"
)

func (p *filePlaceholder) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err != nil {
		return err
	}
	switch filePlaceholder(name) {
	case filePlaceholderPending, filePlaceholderFailed:
		*p = filePlaceholder(name)
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected `pending` or `failed`", name)
}

// AttachedFile is a file marker's file: its sanitized name and either its
// installed reference or a placeholder. Rust: deny_unknown_fields.
type AttachedFile struct {
	Filename    string                  `json:"filename"`
	Reference   *core.FileAttachmentRef `json:"reference,omitempty"`
	placeholder *filePlaceholder
}

func (f AttachedFile) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Filename    string                  `json:"filename"`
		Reference   *core.FileAttachmentRef `json:"reference,omitempty"`
		Placeholder *filePlaceholder        `json:"placeholder,omitempty"`
	}{f.Filename, f.Reference, f.placeholder})
}

func (f *AttachedFile) UnmarshalJSON(data []byte) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	if members == nil {
		return errors.New("invalid type: null, expected struct AttachedFile")
	}
	for _, name := range slices.Sorted(maps.Keys(members)) {
		if name != "filename" && name != "reference" && name != "placeholder" {
			return fmt.Errorf("unknown field `%s`, expected one of `filename`, `reference`, `placeholder`", name)
		}
	}
	if err := serdejson.RequireFields(data, "filename"); err != nil {
		return err
	}
	var wire struct {
		Filename    string                  `json:"filename"`
		Reference   *core.FileAttachmentRef `json:"reference"`
		Placeholder *filePlaceholder        `json:"placeholder"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*f = AttachedFile{Filename: wire.Filename, Reference: wire.Reference, placeholder: wire.Placeholder}
	return nil
}

// Equal is Rust's derived PartialEq.
func (f *AttachedFile) Equal(other *AttachedFile) bool {
	if f.Filename != other.Filename {
		return false
	}
	if (f.Reference == nil) != (other.Reference == nil) || f.Reference != nil && *f.Reference != *other.Reference {
		return false
	}
	if (f.placeholder == nil) != (other.placeholder == nil) || f.placeholder != nil && *f.placeholder != *other.placeholder {
		return false
	}
	return true
}

// AttachedFilePending is a marker for filename while its upload runs.
func AttachedFilePending(filename string) AttachedFile {
	placeholder := filePlaceholderPending
	return AttachedFile{Filename: core.SanitizeFilename(filename), placeholder: &placeholder}
}

// AttachedFileFailed is a marker for filename whose upload failed.
func AttachedFileFailed(filename string) AttachedFile {
	file := AttachedFilePending(filename)
	placeholder := filePlaceholderFailed
	file.placeholder = &placeholder
	return file
}

// AttachedFileFromReference is a marker for an installed file.
func AttachedFileFromReference(reference core.FileAttachmentRef) (AttachedFile, error) {
	if err := reference.Validate(); err != nil {
		return AttachedFile{}, err
	}
	return AttachedFile{Filename: reference.Filename, Reference: &reference}, nil
}

func (f *AttachedFile) IsPending() bool {
	return f.placeholder != nil && *f.placeholder == filePlaceholderPending
}

func (f *AttachedFile) IsFailed() bool {
	return f.placeholder != nil && *f.placeholder == filePlaceholderFailed
}

func (f *AttachedFile) IsPlaceholder() bool {
	return f.IsPending() || f.IsFailed()
}

type promptPayloadWire struct {
	Text   string          `json:"text"`
	Images *[]PromptImage  `json:"images"`
	Image  *ClipboardImage `json:"image"`
	Files  []PromptFile    `json:"files"`
	// RawFiles tells an explicit null, which serde refuses for a Vec,
	// from an absent member.
	RawFiles json.RawMessage `json:"-"`
}

func (w *promptPayloadWire) UnmarshalJSON(data []byte) error {
	type plain promptPayloadWire
	if err := json.Unmarshal(data, (*plain)(w)); err != nil {
		return err
	}
	var members struct {
		Files json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	w.RawFiles = members.Files
	return nil
}

// PromptPayloadText builds a text-only payload.
func PromptPayloadText(text string) PromptPayload {
	return PromptPayload{Text: text, Images: []PromptImage{}}
}

// PromptPayloadWithImage builds a payload with one image marker appended
// after text.
func PromptPayloadWithImage(text string, image ClipboardImage) PromptPayload {
	start := len(text)
	text += marker(1)
	return PromptPayload{
		Text:   text,
		Images: []PromptImage{{Range: ByteRange{Start: start, End: start + len(marker(1))}, Number: 1, Image: image}},
	}
}

// ContentBlocks builds ACP content while omitting the inline marker bytes
// from text blocks. Only tracked ranges are interpreted as attachments.
//
// The blocks are the stable ACP schema the relay's prompt command carries
// (Rust's agent_client_protocol::v1::schema::ContentBlock).
func (p *PromptPayload) ContentBlocks() []schema.ContentBlock {
	type tracked struct {
		r     ByteRange
		block *schema.ContentBlock
	}
	markers := make([]tracked, 0, len(p.Images)+len(p.Files))
	for _, image := range p.Images {
		var block *schema.ContentBlock
		if !image.Image.isPlaceholder() {
			if image.Image.Reference != nil {
				// core owns the reference block; carry its image fields over
				// to the stable schema.
				reference := image.Image.Reference.ContentBlock()
				block = &schema.ContentBlock{
					Kind: schema.ContentBlockKindImage,
					Image: &schema.ImageContent{
						Data:     reference.Image.Data,
						MimeType: reference.Image.MimeType,
						URI:      reference.Image.URI,
					},
				}
			} else {
				block = &schema.ContentBlock{
					Kind:  schema.ContentBlockKindImage,
					Image: &schema.ImageContent{Data: image.Image.DataBase64, MimeType: image.Image.MimeType},
				}
			}
		}
		markers = append(markers, tracked{image.Range, block})
	}
	for _, file := range p.Files {
		var block *schema.ContentBlock
		if file.File.Reference != nil {
			converted := fileReferenceBlock(file.File.Reference)
			block = &converted
		}
		markers = append(markers, tracked{file.Range, block})
	}
	sort.SliceStable(markers, func(a, b int) bool { return markers[a].r.Start < markers[b].r.Start })
	blocks := []schema.ContentBlock{}
	cursor := 0
	for _, marker := range markers {
		if cursor < marker.r.Start {
			blocks = append(blocks, attachmentTextBlock(p.Text[cursor:marker.r.Start]))
		}
		if marker.block != nil {
			blocks = append(blocks, *marker.block)
		} else {
			blocks = append(blocks, attachmentTextBlock(p.Text[marker.r.Start:marker.r.End]))
		}
		cursor = marker.r.End
	}
	if cursor < len(p.Text) {
		blocks = append(blocks, attachmentTextBlock(p.Text[cursor:]))
	}
	return blocks
}

// fileReferenceBlock is core's resource link for reference in the stable
// schema.
func fileReferenceBlock(reference *core.FileAttachmentRef) schema.ContentBlock {
	link := reference.ContentBlock().ResourceLink
	return schema.ContentBlock{
		Kind: schema.ContentBlockKindResourceLink,
		ResourceLink: &schema.ResourceLink{
			Name:     link.Name,
			URI:      link.URI,
			MimeType: link.MimeType,
			Size:     link.Size,
		},
	}
}

func attachmentTextBlock(text string) schema.ContentBlock {
	return schema.ContentBlock{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}
}

// EncodeDraft encodes a draft for a session record. Text-only drafts retain
// their historical plain-text representation unless the text could be
// mistaken for an encoded envelope.
func (p *PromptPayload) EncodeDraft() string {
	if len(p.Images) == 0 && len(p.Files) == 0 && !strings.HasPrefix(p.Text, ChatDraftPrefix) {
		return p.Text
	}
	// The record holds serde_json's bytes, which escape no <, >, & or
	// U+2028/U+2029; core.SerdeJSON writes them.
	body, err := core.SerdeJSON(p)
	if err != nil {
		panic(fmt.Sprintf("prompt draft serialization cannot fail: %v", err))
	}
	return ChatDraftPrefix + string(body)
}

// PromptPayloadDecodeDraft decodes a session record draft, accepting the
// historical plain-text and single-image forms as well as the current
// tracked-attachment form.
func PromptPayloadDecodeDraft(draft string) (PromptPayload, error) {
	body, ok := strings.CutPrefix(draft, ChatDraftPrefix)
	if !ok {
		return PromptPayloadText(draft), nil
	}
	var payload PromptPayload
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return PromptPayload{}, fmt.Errorf("decode chat draft envelope: %w", err)
	}
	return payload, nil
}

// Trimmed trims surrounding whitespace and shifts attachment ranges with
// the text.
func (p PromptPayload) Trimmed() PromptPayload {
	notSpace := func(character rune) bool { return !unicode.IsSpace(character) }
	leading := strings.IndexFunc(p.Text, notSpace)
	if leading < 0 {
		leading = len(p.Text)
	}
	trailing := 0
	if index := strings.LastIndexFunc(p.Text, notSpace); index >= 0 {
		_, size := utf8.DecodeRuneInString(p.Text[index:])
		trailing = index + size
	}
	if leading == 0 && trailing == len(p.Text) {
		return p
	}
	if leading >= trailing {
		return PromptPayloadText("")
	}
	images := make([]PromptImage, 0, len(p.Images))
	for _, image := range p.Images {
		image.Range = ByteRange{Start: image.Range.Start - leading, End: image.Range.End - leading}
		images = append(images, image)
	}
	files := make([]PromptFile, 0, len(p.Files))
	for _, file := range p.Files {
		file.Range = ByteRange{Start: file.Range.Start - leading, End: file.Range.End - leading}
		files = append(files, file)
	}
	return PromptPayload{Text: p.Text[leading:trailing], Images: images, Files: files}
}

func decodeWire(wire promptPayloadWire) (PromptPayload, error) {
	var payload PromptPayload
	var err error
	switch {
	case wire.Images != nil && wire.Image != nil:
		return PromptPayload{}, errors.New("chat draft contains both images and image fields")
	case wire.Images != nil:
		payload, err = validateImages(wire.Text, *wire.Images)
	case wire.Image != nil:
		image, imageErr := validateImage(*wire.Image)
		if imageErr != nil {
			return PromptPayload{}, fmt.Errorf("validate image in chat draft: %w", imageErr)
		}
		payload = PromptPayloadWithImage(wire.Text, image)
	default:
		payload = PromptPayloadText(wire.Text)
	}
	if err != nil {
		return PromptPayload{}, err
	}
	if len(wire.Files) > core.MaxFiles {
		return PromptPayload{}, fmt.Errorf("a message can contain at most %d files", core.MaxFiles)
	}
	end := 0
	numbers := map[uint64]struct{}{}
	for _, file := range wire.Files {
		filename := file.File.Filename
		_, duplicate := numbers[file.Number]
		numbers[file.Number] = struct{}{}
		overlapsImage := false
		for _, image := range payload.Images {
			if image.Range.Start < file.Range.End && file.Range.Start < image.Range.End {
				overlapsImage = true
			}
		}
		if file.Number == 0 || duplicate || file.Range.Start < end ||
			filename != core.SanitizeFilename(filename) ||
			!attachmentsTextIs(payload.Text, file.Range, core.FileMarker(file.Number, filename)) ||
			(file.File.Reference != nil) == file.File.IsPlaceholder() ||
			overlapsImage {
			return PromptPayload{}, errors.New("chat draft has invalid file attachment")
		}
		if reference := file.File.Reference; reference != nil {
			if err := reference.Validate(); err != nil {
				return PromptPayload{}, err
			}
			if reference.Filename != filename {
				return PromptPayload{}, errors.New("file reference filename does not match the marker")
			}
		}
		end = file.Range.End
	}
	if len(wire.Files) > 0 {
		payload.Files = wire.Files
	}
	return payload, nil
}

// attachmentsTextIs is Rust's `text.get(range) == Some(want)`: false when the
// range is reversed, out of bounds or splits a character.
func attachmentsTextIs(text string, r ByteRange, want string) bool {
	if r.Start < 0 || r.Start > r.End || r.End > len(text) ||
		!attachmentsIsCharBoundary(text, r.Start) || !attachmentsIsCharBoundary(text, r.End) {
		return false
	}
	return text[r.Start:r.End] == want
}

func validateImages(text string, images []PromptImage) (PromptPayload, error) {
	if len(images) > core.MaxImages {
		return PromptPayload{}, fmt.Errorf("a message can contain at most %d images", core.MaxImages)
	}
	previousEnd := 0
	numbers := map[uint64]struct{}{}
	validated := make([]PromptImage, 0, len(images))
	for index, image := range images {
		if image.Number == 0 {
			return PromptPayload{}, fmt.Errorf("chat draft image %d has a non-positive number", index)
		}
		if _, duplicate := numbers[image.Number]; duplicate {
			return PromptPayload{}, fmt.Errorf("chat draft contains duplicate image number %d", image.Number)
		}
		numbers[image.Number] = struct{}{}
		if image.Range.Start >= image.Range.End || image.Range.Start < previousEnd ||
			image.Range.End > len(text) ||
			!attachmentsIsCharBoundary(text, image.Range.Start) ||
			!attachmentsIsCharBoundary(text, image.Range.End) {
			return PromptPayload{}, fmt.Errorf("chat draft image %d has an invalid range", index)
		}
		if text[image.Range.Start:image.Range.End] != marker(image.Number) {
			return PromptPayload{}, fmt.Errorf("chat draft image %d marker does not match its range", image.Number)
		}
		imageBytes, err := validateImage(image.Image)
		if err != nil {
			return PromptPayload{}, fmt.Errorf("validate image %d in chat draft: %w", image.Number, err)
		}
		previousEnd = image.Range.End
		validated = append(validated, PromptImage{Range: image.Range, Number: image.Number, Image: imageBytes})
	}
	return PromptPayload{Text: text, Images: validated}, nil
}

func validateImage(image ClipboardImage) (ClipboardImage, error) {
	if image.isPlaceholder() {
		return image, nil
	}
	if image.Reference != nil {
		if err := image.Reference.Validate(); err != nil {
			return ClipboardImage{}, err
		}
		if image.DataBase64 != "" {
			return ClipboardImage{}, errors.New("attachment references must not carry inline image bytes")
		}
		if image.MimeType != image.Reference.MimeType {
			return ClipboardImage{}, errors.New("attachment reference MIME type does not match image MIME type")
		}
		return image, nil
	}
	return ClipboardImageFromBase64(image.DataBase64, image.MimeType)
}

// installClipboardImage prepares client image bytes for upload. Installation
// belongs to the daemon and must complete before the prompt carries an
// opaque reference. Filesystem and codec work belongs in the caller's
// blocking task.
func installClipboardImage(sessionID string, image ClipboardImage) (ClipboardImage, error) {
	if image.isPlaceholder() {
		return ClipboardImage{}, errors.New("image attachment is still processing or has failed")
	}
	if image.Reference != nil {
		return validateImage(image)
	}
	bytes, err := base64.StdEncoding.Strict().DecodeString(image.DataBase64)
	if err != nil {
		return ClipboardImage{}, fmt.Errorf("decode clipboard image: %w", err)
	}
	return installImageBytes(sessionID, bytes)
}

// AttachmentFailure is why an attachment could not be prepared:
// attachmentNotARegularFile when the path names no regular file (a pasted
// path then silently goes back to text), attachmentError otherwise.
type AttachmentFailure struct {
	notARegularFile bool
	message         string
}

func attachmentFailureError(err any) AttachmentFailure {
	return AttachmentFailure{message: fmt.Sprint(err)}
}

func attachmentNotARegularFile(message string) AttachmentFailure {
	return AttachmentFailure{notARegularFile: true, message: message}
}

func (f AttachmentFailure) Message() string { return f.message }

func (f AttachmentFailure) Error() string { return f.message }

// readPath reads the regular file at path, refusing one over limit bytes.
func readPath(path string, limit int, limitName string) ([]byte, *AttachmentFailure) {
	// format names the operation and takes the path and the error.
	ioError := func(format l10n.Text, err error) *AttachmentFailure {
		message := l10n.F(format, path, core.IOErrorDisplay(err))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			failure := attachmentNotARegularFile(message)
			return &failure
		}
		failure := attachmentFailureError(message)
		return &failure
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, ioError("inspect attachment %s: %s", err)
	}
	if !info.Mode().IsRegular() {
		failure := attachmentNotARegularFile(l10n.F("attachment %s is not a regular file", path))
		return nil, &failure
	}
	exceedsLimit := func() *AttachmentFailure {
		failure := attachmentFailureError(l10n.F("attachment %s exceeds the %s limit", path, limitName))
		return &failure
	}
	if info.Size() > int64(limit) {
		return nil, exceedsLimit()
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, ioError("open attachment %s: %s", err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return nil, ioError("read attachment %s: %s", err)
	}
	if len(data) > limit {
		return nil, exceedsLimit()
	}
	return data, nil
}

// installPath reads and optimizes an image named by `/attach` or a pasted
// path.
func installPath(sessionID string, path string) (ClipboardImage, *AttachmentFailure) {
	data, failure := readPath(path, 64*1024*1024, l10n.T("64 MiB image input"))
	if failure != nil {
		return ClipboardImage{}, failure
	}
	image, err := installImageBytes(sessionID, data)
	if err != nil {
		failure := attachmentFailureError(l10n.F("%s could not be read as an image: %v", path, err))
		return ClipboardImage{}, &failure
	}
	return image, nil
}

// fileUpload is a file read for upload: its sanitized name, bytes and MIME
// type by extension.
type fileUpload struct {
	filename string
	bytes    []byte
	mimeType string
}

func readFile(path string) (fileUpload, *AttachmentFailure) {
	limitName := fmt.Sprintf("%d MiB", core.MaxFileBytes/(1024*1024))
	data, failure := readPath(path, core.MaxFileBytes, limitName)
	if failure != nil {
		return fileUpload{}, failure
	}
	filename := core.SanitizeFilename(rustFileName(path))
	extension := ""
	if dot := strings.LastIndexByte(filename, '.'); dot > 0 {
		extension = strings.ToLower(filename[dot+1:])
	}
	var mimeType string
	switch extension {
	case "txt", "log", "rs", "go", "py", "c", "h", "cpp", "java", "sh", "toml", "ini":
		mimeType = "text/plain"
	case "md", "markdown":
		mimeType = "text/markdown"
	case "csv":
		mimeType = "text/csv"
	case "json":
		mimeType = "application/json"
	case "yaml", "yml":
		mimeType = "application/yaml"
	case "xml":
		mimeType = "application/xml"
	case "html", "htm":
		mimeType = "text/html"
	case "css":
		mimeType = "text/css"
	case "js", "mjs":
		mimeType = "text/javascript"
	case "pdf":
		mimeType = "application/pdf"
	case "png":
		mimeType = "image/png"
	case "jpg", "jpeg":
		mimeType = "image/jpeg"
	case "webp":
		mimeType = "image/webp"
	case "gif":
		mimeType = "image/gif"
	case "svg":
		mimeType = "image/svg+xml"
	case "zip":
		mimeType = "application/zip"
	case "gz":
		mimeType = "application/gzip"
	case "tar":
		mimeType = "application/x-tar"
	default:
		mimeType = "application/octet-stream"
	}
	return fileUpload{filename: filename, bytes: data, mimeType: mimeType}, nil
}

// rustFileName is Rust's `path.file_name().unwrap_or_default()
// .to_string_lossy()`.
func rustFileName(path string) string {
	name, _ := pastedPathFileName(path)
	return strings.ToValidUTF8(name, "\uFFFD")
}

func installImageBytes(sessionID string, bytes []byte) (ClipboardImage, error) {
	optimized, err := client.OptimizeImage(bytes)
	if err != nil {
		return ClipboardImage{}, fmt.Errorf("optimize image attachment: %w", err)
	}
	return ClipboardImageFromBase64(base64.StdEncoding.EncodeToString(optimized.Bytes), optimized.MimeType)
}

// uploadPreparedImage uploads prepared bytes on the attachment task's
// cancellable connection.
func uploadPreparedImage(ctx context.Context, sessionID string, image ClipboardImage) (ClipboardImage, error) {
	if image.Reference != nil {
		return image, nil
	}
	bytes, err := base64.StdEncoding.Strict().DecodeString(image.DataBase64)
	if err != nil {
		return ClipboardImage{}, err
	}
	daemon, err := client.ConnectExisting(ctx)
	if err != nil {
		return ClipboardImage{}, err
	}
	api, err := daemon.HTTP(ctx)
	daemon.Close()
	if err != nil {
		return ClipboardImage{}, err
	}
	reference, err := api.UploadAttachment(ctx, sessionID, bytes, image.MimeType)
	if err != nil {
		return ClipboardImage{}, err
	}
	return ClipboardImageFromReference(reference)
}

// uploadFileAttachment uploads a read file on the attachment task's
// cancellable connection.
func uploadFileAttachment(ctx context.Context, sessionID string, upload fileUpload) (core.FileAttachmentRef, error) {
	daemon, err := client.ConnectExisting(ctx)
	if err != nil {
		return core.FileAttachmentRef{}, err
	}
	api, err := daemon.HTTP(ctx)
	daemon.Close()
	if err != nil {
		return core.FileAttachmentRef{}, err
	}
	return api.UploadFileAttachment(ctx, sessionID, upload.filename, upload.bytes, upload.mimeType)
}

func marker(number uint64) string {
	return "[image " + strconv.FormatUint(number, 10) + "]"
}

// fileMarker formats a tracked file marker for a sanitized filename.
func fileMarker(number uint64, filename string) string {
	return core.FileMarker(number, filename)
}

// markerRanges is every tracked range, images and files, by start.
func markerRanges(images []PromptImage, files []PromptFile) []ByteRange {
	ranges := make([]ByteRange, 0, len(images)+len(files))
	for _, image := range images {
		ranges = append(ranges, image.Range)
	}
	for _, file := range files {
		ranges = append(ranges, file.Range)
	}
	sort.SliceStable(ranges, func(a, b int) bool { return ranges[a].Start < ranges[b].Start })
	return ranges
}

// textWithoutAttachments is the composer text without its tracked markers.
// It is used only for recognizing a command typed beside existing
// attachments; the original text and ranges remain untouched.
func textWithoutAttachments(text string, images []PromptImage, files []PromptFile) string {
	var plain strings.Builder
	for _, r := range untrackedRanges(text, images, files) {
		plain.WriteString(text[r.Start:r.End])
	}
	return plain.String()
}

// untrackedRanges is the ordinary text in the input's original coordinates.
func untrackedRanges(text string, images []PromptImage, files []PromptFile) []ByteRange {
	ranges := []ByteRange{}
	cursor := 0
	for _, r := range markerRanges(images, files) {
		if cursor < r.Start {
			ranges = append(ranges, ByteRange{Start: cursor, End: r.Start})
		}
		cursor = r.End
	}
	if cursor < len(text) {
		ranges = append(ranges, ByteRange{Start: cursor, End: len(text)})
	}
	return ranges
}

// replaceRange replaces a byte range atomically and returns the removed
// tracked content; the int is the cursor after the inserted text.
func replaceRange(text *string, images *[]PromptImage, files *[]PromptFile, r ByteRange, inserted *PromptPayload) (int, PromptPayload) {
	start := floorCharBoundary(*text, min(r.Start, len(*text)))
	end := floorCharBoundary(*text, min(r.End, len(*text)))
	if start > end {
		start, end = end, start
	}
	if start == end {
		start = snapCursor(*images, *files, start, 1)
		end = start
	} else {
		for _, marker := range markerRanges(*images, *files) {
			if marker.End > start && marker.Start < end {
				start = min(start, marker.Start)
				end = max(end, marker.End)
			}
		}
	}

	usedImages := map[uint64]struct{}{}
	var maxImage uint64
	for _, image := range *images {
		if image.Range.End <= start || image.Range.Start >= end {
			usedImages[image.Number] = struct{}{}
			maxImage = max(maxImage, image.Number)
		}
	}
	usedFiles := map[uint64]struct{}{}
	var maxFile uint64
	for _, file := range *files {
		if file.Range.End <= start || file.Range.Start >= end {
			usedFiles[file.Number] = struct{}{}
			maxFile = max(maxFile, file.Number)
		}
	}
	// used.last().unwrap_or(0).wrapping_add(1)
	nextImage := maxImage + 1
	nextFile := maxFile + 1

	replacement := PromptPayloadText("")
	cursor := 0
	for _, tracked := range markerRanges(inserted.Images, inserted.Files) {
		replacement.Text += inserted.Text[cursor:tracked.Start]
		offset := len(replacement.Text)
		if index := slices.IndexFunc(inserted.Images, func(image PromptImage) bool { return image.Range == tracked }); index >= 0 {
			image := inserted.Images[index]
			if _, taken := usedImages[image.Number]; image.Number == 0 || taken {
				image.Number = allocateNumber(usedImages, &nextImage)
			}
			usedImages[image.Number] = struct{}{}
			replacement.Text += marker(image.Number)
			image.Range = ByteRange{Start: start + offset, End: start + len(replacement.Text)}
			replacement.Images = append(replacement.Images, image)
		} else if index := slices.IndexFunc(inserted.Files, func(file PromptFile) bool { return file.Range == tracked }); index >= 0 {
			file := inserted.Files[index]
			if _, taken := usedFiles[file.Number]; file.Number == 0 || taken {
				file.Number = allocateNumber(usedFiles, &nextFile)
			}
			usedFiles[file.Number] = struct{}{}
			replacement.Text += fileMarker(file.Number, file.File.Filename)
			file.Range = ByteRange{Start: start + offset, End: start + len(replacement.Text)}
			replacement.Files = append(replacement.Files, file)
		}
		cursor = tracked.End
	}
	replacement.Text += inserted.Text[cursor:]
	newEnd := start + len(replacement.Text)
	removed := PromptPayloadText((*text)[start:end])
	removed.Images = spliceMarkers(images, replacement.Images, ByteRange{Start: start, End: end}, newEnd,
		func(image *PromptImage) *ByteRange { return &image.Range })
	removed.Files = spliceMarkers(files, replacement.Files, ByteRange{Start: start, End: end}, newEnd,
		func(file *PromptFile) *ByteRange { return &file.Range })
	*text = (*text)[:start] + replacement.Text + (*text)[end:]
	return newEnd, removed
}

// spliceMarkers keeps the markers outside replaced, shifting those after it
// to follow new_end, adds inserted, and returns the markers replaced removed,
// made relative to its start.
func spliceMarkers[T any](markers *[]T, inserted []T, replaced ByteRange, newEnd int, rangeOf func(*T) *ByteRange) []T {
	removed := []T{}
	kept := make([]T, 0, len(*markers)+len(inserted))
	for _, marker := range *markers {
		r := rangeOf(&marker)
		switch {
		case r.End <= replaced.Start:
			kept = append(kept, marker)
		case r.Start >= replaced.End:
			*r = ByteRange{Start: r.Start - replaced.End + newEnd, End: r.End - replaced.End + newEnd}
			kept = append(kept, marker)
		default:
			*r = ByteRange{Start: r.Start - replaced.Start, End: r.End - replaced.Start}
			removed = append(removed, marker)
		}
	}
	kept = append(kept, inserted...)
	sort.SliceStable(kept, func(a, b int) bool { return rangeOf(&kept[a]).Start < rangeOf(&kept[b]).Start })
	*markers = kept
	return removed
}

func allocateNumber(used map[uint64]struct{}, nextNumber *uint64) uint64 {
	candidate := max(*nextNumber, 1)
	for {
		if _, taken := used[candidate]; !taken {
			*nextNumber = max(candidate+1, 1)
			return candidate
		}
		candidate = max(candidate+1, 1)
	}
}

func floorCharBoundary(text string, position int) int {
	for position > 0 && position < len(text) && !attachmentsIsCharBoundary(text, position) {
		position--
	}
	return position
}

// attachmentsIsCharBoundary is Rust's `str::is_char_boundary` for an in-range offset.
func attachmentsIsCharBoundary(text string, position int) bool {
	if position == 0 || position == len(text) {
		return true
	}
	if position < 0 || position > len(text) {
		return false
	}
	return text[position]&0xC0 != 0x80
}

// snapCursor snaps a cursor that lies strictly inside a marker to the marker
// boundary.
func snapCursor(images []PromptImage, files []PromptFile, position int, direction int) int {
	ranges := make([]ByteRange, 0, len(images)+len(files))
	for _, image := range images {
		ranges = append(ranges, image.Range)
	}
	for _, file := range files {
		ranges = append(ranges, file.Range)
	}
	for _, r := range ranges {
		if r.Start < position && position < r.End {
			if direction < 0 {
				return r.Start
			}
			return r.End
		}
	}
	return position
}

func insertImage(text *string, images *[]PromptImage, files *[]PromptFile, position int, number uint64, image ClipboardImage) int {
	inserted := PromptPayloadWithImage("", image)
	inserted.Images[0].Number = number
	cursor, _ := replaceRange(text, images, files, ByteRange{Start: position, End: position}, &inserted)
	return cursor
}

func insertFile(text *string, images *[]PromptImage, files *[]PromptFile, position int, number uint64, file AttachedFile) int {
	inserted := filePayload(number, file)
	cursor, _ := replaceRange(text, images, files, ByteRange{Start: position, End: position}, &inserted)
	return cursor
}

func filePayload(number uint64, file AttachedFile) PromptPayload {
	payload := PromptPayloadText(fileMarker(number, file.Filename))
	payload.Files = append(payload.Files, PromptFile{
		Range:  ByteRange{Start: 0, End: len(payload.Text)},
		Number: number,
		File:   file,
	})
	return payload
}
