// Port of mj-core/src/relay/protocol.rs.
//
// Wire protocol for the durable ACP relay: request/response envelopes, error
// shapes, and newline-delimited JSON framing. This module is pure serde plus
// byte-oriented framing; it has no filesystem or state-machine concerns of its
// own.

package core

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// LiveSyncNativePrefix is the mirror namespace for checkpoint
// NativeArtifact paths.
const LiveSyncNativePrefix = "native/"

// RelayVersionRange refuses unknown fields.
type RelayVersionRange struct {
	Min uint32 `json:"min"`
	Max uint32 `json:"max"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does.
func (r *RelayVersionRange) UnmarshalJSON(data []byte) error {
	type plain RelayVersionRange
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(r))
}

// RelayVersionRangeCurrent is the range this build speaks.
var RelayVersionRangeCurrent = RelayVersionRange{Min: RelayMinProtocolVersion, Max: RelayProtocolVersion}

func (r RelayVersionRange) Contains(version uint32) bool {
	return r.Min <= version && version <= r.Max
}

// Negotiate is the highest version both ranges contain, if any.
func (r RelayVersionRange) Negotiate(peer RelayVersionRange) (uint32, bool) {
	minimum := max(r.Min, peer.Min)
	maximum := min(r.Max, peer.Max)
	return maximum, minimum <= maximum
}

// SyncType is how a file is synchronized: an append log, a compressed
// append log, a whole file or the pages of a SQLite database.
type SyncType string

const (
	SyncTypeAppendLog           SyncType = "append_log"
	SyncTypeCompressedAppendLog SyncType = "compressed_append_log"
	SyncTypeWholeFile           SyncType = "whole_file"
	SyncTypeSqlitePages         SyncType = "sqlite_pages"
)

// UnmarshalJSON accepts only the snake_case variants, as serde does.
func (t *SyncType) UnmarshalJSON(data []byte) error {
	syncType, err := relayDecodeVariantName(data, SyncTypeAppendLog, SyncTypeCompressedAppendLog, SyncTypeWholeFile, SyncTypeSqlitePages)
	if err == nil {
		*t = syncType
	}
	return err
}

// KnownFile is a file already present in the daemon mirror. The inode
// detects replacement even when the tail happens to be identical.
type KnownFile struct {
	Path     string         `json:"path"`
	SyncType SyncType       `json:"sync_type"`
	Inode    *string        `json:"inode"`
	State    KnownFileState `json:"state"`
}

// UnmarshalJSON decodes as serde's derive does: path, sync_type and state
// are required (inode is an Option) and the state goes through its
// variant decoder.
func (f *KnownFile) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Path     string          `json:"path"`
		SyncType SyncType        `json:"sync_type"`
		Inode    *string         `json:"inode"`
		State    json.RawMessage `json:"state"`
	}
	if err := SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	state, err := unmarshalKnownFileStateJSON(decoded.State)
	if err != nil {
		return err
	}
	*f = KnownFile{Path: decoded.Path, SyncType: decoded.SyncType, Inode: decoded.Inode, State: state}
	return nil
}

// KnownFileState is what the daemon mirror holds of a known file: an append
// log (its length and the hash of its tail), a whole file (its hash) or
// the pages of a database. Internally tagged by "type".
//
//sumtype:decl
type KnownFileState interface {
	json.Marshaler
	isKnownFileState()
}

type KnownFileStateAppend struct {
	Len        uint64 `json:"len"`
	TailSha256 string `json:"tail_sha256"`
}

func (KnownFileStateAppend) isKnownFileState() {}

// MarshalJSON writes the serde-tagged form of KnownFileStateAppend.
func (v KnownFileStateAppend) MarshalJSON() ([]byte, error) {
	type plain KnownFileStateAppend
	return relayInternalJSON("type", "append", plain(v))
}

type KnownFileStateWhole struct {
	Sha256 string `json:"sha256"`
}

func (KnownFileStateWhole) isKnownFileState() {}

// MarshalJSON writes the serde-tagged form of KnownFileStateWhole.
func (v KnownFileStateWhole) MarshalJSON() ([]byte, error) {
	type plain KnownFileStateWhole
	return relayInternalJSON("type", "whole", plain(v))
}

type KnownFileStatePages struct {
	PageSize   uint32   `json:"page_size"`
	PageHashes []string `json:"page_hashes"`
}

func (KnownFileStatePages) isKnownFileState() {}

// MarshalJSON writes the serde-tagged form of KnownFileStatePages.
func (v KnownFileStatePages) MarshalJSON() ([]byte, error) {
	type plain KnownFileStatePages
	v.PageHashes = relayNonNil(v.PageHashes)
	return relayInternalJSON("type", "pages", plain(v))
}

// UnmarshalKnownFileStateJSON decodes the serde-tagged form of KnownFileState.
func UnmarshalKnownFileStateJSON(data []byte) (KnownFileState, error) {
	return relayChecked(data, unmarshalKnownFileStateJSON)
}

// unmarshalKnownFileStateJSON is UnmarshalKnownFileStateJSON for data known to be valid JSON.
func unmarshalKnownFileStateJSON(data []byte) (KnownFileState, error) {
	name, err := relaySplitInternal(data, "type")
	if err != nil {
		return nil, fmt.Errorf("decode KnownFileState: %w", err)
	}
	switch name {
	case "append":
		var v KnownFileStateAppend
		return v, SerdeDecodeStruct(data, &v, false)
	case "whole":
		var v KnownFileStateWhole
		return v, SerdeDecodeStruct(data, &v, false)
	case "pages":
		var v KnownFileStatePages
		return v, SerdeDecodeStruct(data, &v, false)
	}
	return nil, serdeUnknownVariant(name, "append", "whole", "pages")
}

// SyncFile is one file of a prepared sync and what the daemon must fetch to
// bring its copy up to date.
type SyncFile struct {
	Path     string        `json:"path"`
	SyncType SyncType      `json:"sync_type"`
	Inode    *string       `json:"inode"`
	Delta    SyncFileDelta `json:"delta"`
}

// UnmarshalJSON decodes as serde's derive does: path, sync_type and delta
// are required (inode is an Option) and the delta goes through its variant
// decoder.
func (f *SyncFile) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Path     string          `json:"path"`
		SyncType SyncType        `json:"sync_type"`
		Inode    *string         `json:"inode"`
		Delta    json.RawMessage `json:"delta"`
	}
	if err := SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	delta, err := unmarshalSyncFileDeltaJSON(decoded.Delta)
	if err != nil {
		return err
	}
	*f = SyncFile{Path: decoded.Path, SyncType: decoded.SyncType, Inode: decoded.Inode, Delta: delta}
	return nil
}

// SyncRepository is a daemon-owned repository location and capture policy
// on the worker target.
type SyncRepository struct {
	ID             string         `json:"id"`
	Checkout       string         `json:"checkout"`
	Primary        bool           `json:"primary"`
	Managed        bool           `json:"managed,omitempty"`
	Borrowed       bool           `json:"borrowed,omitempty"`
	OriginOverride *string        `json:"origin_override"`
	AcceptedOrigin AcceptedOrigin `json:"accepted_origin,omitzero" serde:"default"`
	Cutoff         *[]string      `json:"cutoff"`
}

// AcceptedOriginKind names the variant of an AcceptedOrigin. The zero value
// is NotAccepted, Rust's #[default].
type AcceptedOriginKind uint8

const (
	AcceptedOriginKindNotAccepted AcceptedOriginKind = iota
	AcceptedOriginKindURL
	AcceptedOriginKindNoOrigin
	AcceptedOriginKindPresentURLUnknown
)

// AcceptedOrigin is serde's adjacently tagged enum (tag "type", content
// "url"): NotAccepted, Url(String), NoOrigin and PresentUrlUnknown. It is one
// struct with a kind, so that the zero value is the Rust default; URL is set
// only for the URL kind.
type AcceptedOrigin struct {
	Kind AcceptedOriginKind
	URL  string
}

// IsZero is Rust's is_not_accepted: it lets omitzero skip the default.
func (o AcceptedOrigin) IsZero() bool { return o.Kind == AcceptedOriginKindNotAccepted }

// MarshalJSONTo writes the serde-tagged form.
func (o AcceptedOrigin) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch o.Kind {
	case AcceptedOriginKindNotAccepted:
		return relayWriteAdjacent(enc, "type", "url", "not_accepted", nil)
	case AcceptedOriginKindURL:
		return relayWriteAdjacent(enc, "type", "url", "url", o.URL)
	case AcceptedOriginKindNoOrigin:
		return relayWriteAdjacent(enc, "type", "url", "no_origin", nil)
	case AcceptedOriginKindPresentURLUnknown:
		return relayWriteAdjacent(enc, "type", "url", "present_url_unknown", nil)
	}
	return fmt.Errorf("unknown accepted origin kind %d", o.Kind)
}

// UnmarshalJSON reads the serde-tagged form: a unit variant takes no content
// (null is accepted), and Url takes a string.
func (o *AcceptedOrigin) UnmarshalJSON(data []byte) error {
	name, content, err := relaySplitAdjacent(data, "type", "url", false)
	if err != nil {
		return fmt.Errorf("decode AcceptedOrigin: %w", err)
	}
	if name == "url" {
		var url *string
		if len(content) == 0 {
			return missingField("url")
		}
		if err := json.Unmarshal(content, &url); err != nil {
			return err
		}
		if url == nil {
			return errors.New("invalid type: null, expected a string")
		}
		*o = AcceptedOrigin{Kind: AcceptedOriginKindURL, URL: *url}
		return nil
	}
	var kind AcceptedOriginKind
	switch name {
	case "not_accepted":
		kind = AcceptedOriginKindNotAccepted
	case "no_origin":
		kind = AcceptedOriginKindNoOrigin
	case "present_url_unknown":
		kind = AcceptedOriginKindPresentURLUnknown
	default:
		return serdeUnknownVariant(name, "not_accepted", "url", "no_origin", "present_url_unknown")
	}
	if len(content) > 0 && string(bytes.TrimSpace(content)) != "null" {
		return errors.New("invalid type: unit variant content, expected unit")
	}
	*o = AcceptedOrigin{Kind: kind}
	return nil
}

// MarshalJSON writes a present empty cutoff as [], as serde does.
func (r SyncRepository) MarshalJSON() ([]byte, error) {
	type plain SyncRepository
	if r.Cutoff != nil && *r.Cutoff == nil {
		empty := []string{}
		r.Cutoff = &empty
	}
	return relayMarshalJSON(plain(r))
}

// UnmarshalJSON decodes as serde's derive does: id, checkout and primary are
// required; origin_override and cutoff are Options.
func (r *SyncRepository) UnmarshalJSON(data []byte) error {
	type plain SyncRepository
	var decoded plain
	if err := SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	*r = SyncRepository(decoded)
	return nil
}

// RepositoryGitCapture is the outcome of capturing one repository.
type RepositoryGitCapture struct {
	ID      string     `json:"id"`
	Capture GitCapture `json:"capture"`
}

// UnmarshalJSON decodes as serde's derive does: both fields are required and
// the capture goes through its variant decoder.
func (c *RepositoryGitCapture) UnmarshalJSON(data []byte) error {
	var decoded struct {
		ID      string          `json:"id"`
		Capture json.RawMessage `json:"capture"`
	}
	if err := SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	capture, err := unmarshalGitCaptureJSON(decoded.Capture)
	if err != nil {
		return err
	}
	*c = RepositoryGitCapture{ID: decoded.ID, Capture: capture}
	return nil
}

// GitCapture is the outcome of capturing this worker's checkout. Failed
// captures inherit the previously published Git part; an initial owned
// capture must succeed. Internally tagged by "type".
//
//sumtype:decl
type GitCapture interface {
	json.Marshaler
	isGitCapture()
}

type GitCaptureBorrowed struct{}

func (GitCaptureBorrowed) isGitCapture() {}

// MarshalJSON writes the serde-tagged form of GitCaptureBorrowed.
func (v GitCaptureBorrowed) MarshalJSON() ([]byte, error) {
	return relayInternalJSON("type", "borrowed", nil)
}

type GitCaptureCaptured struct{}

func (GitCaptureCaptured) isGitCapture() {}

// MarshalJSON writes the serde-tagged form of GitCaptureCaptured.
func (v GitCaptureCaptured) MarshalJSON() ([]byte, error) {
	return relayInternalJSON("type", "captured", nil)
}

// GitCaptureRetained is Rust's GitCapture::Retained { checkout }.
type GitCaptureRetained struct {
	Checkout string `json:"checkout"`
}

func (GitCaptureRetained) isGitCapture() {}

// MarshalJSON writes the serde-tagged form of GitCaptureRetained.
func (v GitCaptureRetained) MarshalJSON() ([]byte, error) {
	type plain GitCaptureRetained
	return relayInternalJSON("type", "retained", plain(v))
}

type GitCaptureFailed struct {
	Error string `json:"error"`
}

func (GitCaptureFailed) isGitCapture() {}

// MarshalJSON writes the serde-tagged form of GitCaptureFailed.
func (v GitCaptureFailed) MarshalJSON() ([]byte, error) {
	type plain GitCaptureFailed
	return relayInternalJSON("type", "failed", plain(v))
}

// UnmarshalGitCaptureJSON decodes the serde-tagged form of GitCapture.
func UnmarshalGitCaptureJSON(data []byte) (GitCapture, error) {
	return relayChecked(data, unmarshalGitCaptureJSON)
}

// unmarshalGitCaptureJSON is UnmarshalGitCaptureJSON for data known to be valid JSON.
func unmarshalGitCaptureJSON(data []byte) (GitCapture, error) {
	name, err := relaySplitInternal(data, "type")
	if err != nil {
		return nil, fmt.Errorf("decode GitCapture: %w", err)
	}
	switch name {
	case "borrowed":
		return GitCaptureBorrowed{}, nil
	case "captured":
		return GitCaptureCaptured{}, nil
	case "retained":
		var v GitCaptureRetained
		return v, SerdeDecodeStruct(data, &v, false)
	case "failed":
		var v GitCaptureFailed
		return v, SerdeDecodeStruct(data, &v, false)
	}
	return nil, serdeUnknownVariant(name, "borrowed", "captured", "retained", "failed")
}

// SyncFileDelta is the change a worker reports for one file. Internally
// tagged by "type".
//
//sumtype:decl
type SyncFileDelta interface {
	json.Marshaler
	isSyncFileDelta()
}

type SyncFileDeltaUnchanged struct{}

func (SyncFileDeltaUnchanged) isSyncFileDelta() {}

// MarshalJSON writes the serde-tagged form of SyncFileDeltaUnchanged.
func (v SyncFileDeltaUnchanged) MarshalJSON() ([]byte, error) {
	return relayInternalJSON("type", "unchanged", nil)
}

type SyncFileDeltaAppend struct {
	From        uint64 `json:"from"`
	To          uint64 `json:"to"`
	RangeSha256 string `json:"range_sha256"`
}

func (SyncFileDeltaAppend) isSyncFileDelta() {}

// MarshalJSON writes the serde-tagged form of SyncFileDeltaAppend.
func (v SyncFileDeltaAppend) MarshalJSON() ([]byte, error) {
	type plain SyncFileDeltaAppend
	return relayInternalJSON("type", "append", plain(v))
}

type SyncFileDeltaWhole struct {
	Len    uint64 `json:"len"`
	Sha256 string `json:"sha256"`
}

func (SyncFileDeltaWhole) isSyncFileDelta() {}

// MarshalJSON writes the serde-tagged form of SyncFileDeltaWhole.
func (v SyncFileDeltaWhole) MarshalJSON() ([]byte, error) {
	type plain SyncFileDeltaWhole
	return relayInternalJSON("type", "whole", plain(v))
}

type SyncFileDeltaPages struct {
	PageSize  uint32   `json:"page_size"`
	PageCount uint32   `json:"page_count"`
	Changed   []uint32 `json:"changed"`
}

func (SyncFileDeltaPages) isSyncFileDelta() {}

// MarshalJSON writes the serde-tagged form of SyncFileDeltaPages.
func (v SyncFileDeltaPages) MarshalJSON() ([]byte, error) {
	type plain SyncFileDeltaPages
	v.Changed = relayNonNil(v.Changed)
	return relayInternalJSON("type", "pages", plain(v))
}

// UnmarshalSyncFileDeltaJSON decodes the serde-tagged form of SyncFileDelta.
func UnmarshalSyncFileDeltaJSON(data []byte) (SyncFileDelta, error) {
	return relayChecked(data, unmarshalSyncFileDeltaJSON)
}

// unmarshalSyncFileDeltaJSON is UnmarshalSyncFileDeltaJSON for data known to be valid JSON.
func unmarshalSyncFileDeltaJSON(data []byte) (SyncFileDelta, error) {
	name, err := relaySplitInternal(data, "type")
	if err != nil {
		return nil, fmt.Errorf("decode SyncFileDelta: %w", err)
	}
	switch name {
	case "unchanged":
		return SyncFileDeltaUnchanged{}, nil
	case "append":
		var v SyncFileDeltaAppend
		return v, SerdeDecodeStruct(data, &v, false)
	case "whole":
		var v SyncFileDeltaWhole
		return v, SerdeDecodeStruct(data, &v, false)
	case "pages":
		var v SyncFileDeltaPages
		return v, SerdeDecodeStruct(data, &v, false)
	}
	return nil, serdeUnknownVariant(name, "unchanged", "append", "whole", "pages")
}

// ProjectMemoryWireTree is a connection-only memory tree. Plain trees retain
// the pre-44 wire shape. Compression and expansion must run on a blocking
// thread; expansion has no size cap because both endpoints are trusted mj
// processes. Serialized untagged; unknown fields are refused.
//
//sumtype:decl
type ProjectMemoryWireTree interface {
	json.Marshaler
	isProjectMemoryWireTree()
}

type ProjectMemoryWireTreePlain struct {
	Snapshot ProjectMemorySnapshot
}

func (ProjectMemoryWireTreePlain) isProjectMemoryWireTree() {}

// MarshalJSON writes the plain tree exactly as the snapshot.
func (t ProjectMemoryWireTreePlain) MarshalJSON() ([]byte, error) {
	return relayMarshalJSON(t.Snapshot)
}

type ProjectMemoryWireTreeGzip struct {
	Gzip string `json:"gzip"`
}

func (ProjectMemoryWireTreeGzip) isProjectMemoryWireTree() {}

// MarshalJSON writes {"gzip": ...}.
func (t ProjectMemoryWireTreeGzip) MarshalJSON() ([]byte, error) {
	type plain ProjectMemoryWireTreeGzip
	return relayMarshalJSON(plain(t))
}

// UnmarshalProjectMemoryWireTreeJSON decodes the untagged form: the first
// variant whose fields match, plain before gzip.
func UnmarshalProjectMemoryWireTreeJSON(data []byte) (ProjectMemoryWireTree, error) {
	return relayChecked(data, unmarshalProjectMemoryWireTreeJSON)
}

// unmarshalProjectMemoryWireTreeJSON is UnmarshalProjectMemoryWireTreeJSON for data known to be valid JSON.
func unmarshalProjectMemoryWireTreeJSON(data []byte) (ProjectMemoryWireTree, error) {
	if relayRejectUnknownFields(data, reflect.TypeFor[ProjectMemorySnapshot](), "") == nil {
		var plain ProjectMemoryWireTreePlain
		if err := json.Unmarshal(data, &plain.Snapshot); err == nil {
			return plain, nil
		}
	}
	type gzipFields ProjectMemoryWireTreeGzip
	if relayRejectUnknownFields(data, reflect.TypeFor[gzipFields](), "") == nil {
		var compressed gzipFields
		if err := json.Unmarshal(data, &compressed); err == nil {
			return ProjectMemoryWireTreeGzip(compressed), nil
		}
	}
	return nil, errors.New("data did not match any variant of untagged enum ProjectMemoryWireTree")
}

func ProjectMemoryWireTreeEncode(tree ProjectMemorySnapshot, protocol uint32) (ProjectMemoryWireTree, error) {
	if protocol < RelayCompressedProjectMemoryProtocol {
		return ProjectMemoryWireTreePlain{Snapshot: tree}, nil
	}
	var compressed bytes.Buffer
	encoder := gzip.NewWriter(&compressed)
	files, err := relayMarshalJSON(tree.Files)
	if err == nil {
		_, err = encoder.Write(files)
	}
	if err != nil {
		return nil, fmt.Errorf("compress project memory files: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("finish project memory gzip: %w", err)
	}
	return ProjectMemoryWireTreeGzip{Gzip: base64.StdEncoding.EncodeToString(compressed.Bytes())}, nil
}

func ProjectMemoryWireTreeDecode(tree ProjectMemoryWireTree) (ProjectMemorySnapshot, error) {
	switch tree := tree.(type) {
	case ProjectMemoryWireTreePlain:
		return tree.Snapshot, nil
	case ProjectMemoryWireTreeGzip:
		compressed, err := base64.StdEncoding.DecodeString(tree.Gzip)
		if err != nil {
			return ProjectMemorySnapshot{}, fmt.Errorf("decode project memory base64: %w", err)
		}
		var snapshot ProjectMemorySnapshot
		decoder, err := gzip.NewReader(bytes.NewReader(compressed))
		if err == nil {
			err = json.NewDecoder(decoder).Decode(&snapshot.Files)
		}
		if err != nil {
			return ProjectMemorySnapshot{}, fmt.Errorf("decompress project memory files: %w", err)
		}
		return snapshot, nil
	}
	return ProjectMemorySnapshot{}, fmt.Errorf("unknown project memory wire tree %T", tree)
}

// ProjectMemoryWireSnapshot is the complete connection-only project-memory
// snapshot transferred in protocol 59. Serializing this value once gives
// every page the same frozen baseline and replica, even if either tree
// changes while pages are read. Unknown fields are refused.
type ProjectMemoryWireSnapshot struct {
	Baseline ProjectMemoryWireTree `json:"baseline"`
	Replica  ProjectMemoryWireTree `json:"replica"`
}

// UnmarshalJSON refuses unknown fields and decodes both trees.
func (s *ProjectMemoryWireSnapshot) UnmarshalJSON(data []byte) error {
	var wire struct {
		Baseline json.RawMessage `json:"baseline"`
		Replica  json.RawMessage `json:"replica"`
	}
	if err := relayRejectUnknownFields(data, reflect.TypeOf(wire), ""); err != nil {
		return err
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	baseline, err := unmarshalProjectMemoryWireTreeJSON(wire.Baseline)
	if err != nil {
		return fmt.Errorf("baseline: %w", err)
	}
	replica, err := unmarshalProjectMemoryWireTreeJSON(wire.Replica)
	if err != nil {
		return fmt.Errorf("replica: %w", err)
	}
	s.Baseline, s.Replica = baseline, replica
	return nil
}

// ProjectMemoryTurnSnapshot is a turn snapshot handed out by a worker: the
// base the replica was synchronized from, the handout's id, and the replica
// tree. Unknown fields are refused.
type ProjectMemoryTurnSnapshot struct {
	Base ProjectMemoryWireTree `json:"base"`
	ID   string                `json:"id"`
	Tree ProjectMemoryWireTree `json:"tree"`
}

// UnmarshalJSON refuses unknown fields and decodes both trees.
func (s *ProjectMemoryTurnSnapshot) UnmarshalJSON(data []byte) error {
	var wire struct {
		Base json.RawMessage `json:"base"`
		ID   string          `json:"id"`
		Tree json.RawMessage `json:"tree"`
	}
	if err := SerdeDecodeStruct(data, &wire, true); err != nil {
		return err
	}
	base, err := unmarshalProjectMemoryWireTreeJSON(wire.Base)
	if err != nil {
		return fmt.Errorf("base: %w", err)
	}
	tree, err := unmarshalProjectMemoryWireTreeJSON(wire.Tree)
	if err != nil {
		return fmt.Errorf("tree: %w", err)
	}
	s.Base, s.ID, s.Tree = base, wire.ID, tree
	return nil
}

// ProjectMemoryTurnManifest is the manifests of a turn snapshot (protocol
// 111). Tree is nil when the replica equals Base, so a worker that made no
// edits sends one manifest. Unknown fields are refused.
type ProjectMemoryTurnManifest struct {
	ID   string                 `json:"id"`
	Base ProjectMemoryManifest  `json:"base"`
	Tree *ProjectMemoryManifest `json:"tree"`
}

// MarshalJSON writes an absent manifest as an empty object.
func (m ProjectMemoryTurnManifest) MarshalJSON() ([]byte, error) {
	type plain ProjectMemoryTurnManifest
	if m.Base == nil {
		m.Base = ProjectMemoryManifest{}
	}
	if m.Tree != nil && *m.Tree == nil {
		empty := ProjectMemoryManifest{}
		m.Tree = &empty
	}
	return relayMarshalJSON(plain(m))
}

// UnmarshalJSON refuses unknown fields and a missing `id` or `base`.
func (m *ProjectMemoryTurnManifest) UnmarshalJSON(data []byte) error {
	type plain ProjectMemoryTurnManifest
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireFields(data, reflect.TypeFor[plain]()); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(m))
}

// ProjectMemoryBlobBatch is file contents keyed by their SHA-256 digest.
// Unknown fields are refused.
type ProjectMemoryBlobBatch struct {
	Blobs map[string]string `json:"blobs"`
}

// MarshalJSON writes an absent map as an empty object.
func (b ProjectMemoryBlobBatch) MarshalJSON() ([]byte, error) {
	type plain ProjectMemoryBlobBatch
	if b.Blobs == nil {
		b.Blobs = map[string]string{}
	}
	return relayMarshalJSON(plain(b))
}

// UnmarshalJSON refuses unknown fields and a missing `blobs`.
func (b *ProjectMemoryBlobBatch) UnmarshalJSON(data []byte) error {
	type plain ProjectMemoryBlobBatch
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireFields(data, reflect.TypeFor[plain]()); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(b))
}

// ProjectMemoryDeliverDelta is the merged tree as a manifest, with only the
// contents the worker does not already hold from its frozen snapshot.
// Unknown fields are refused.
type ProjectMemoryDeliverDelta struct {
	Manifest ProjectMemoryManifest `json:"manifest"`
	Blobs    map[string]string     `json:"blobs"`
}

// MarshalJSON writes absent maps as empty objects.
func (d ProjectMemoryDeliverDelta) MarshalJSON() ([]byte, error) {
	type plain ProjectMemoryDeliverDelta
	if d.Manifest == nil {
		d.Manifest = ProjectMemoryManifest{}
	}
	if d.Blobs == nil {
		d.Blobs = map[string]string{}
	}
	return relayMarshalJSON(plain(d))
}

// UnmarshalJSON refuses unknown fields and a missing member.
func (d *ProjectMemoryDeliverDelta) UnmarshalJSON(data []byte) error {
	type plain ProjectMemoryDeliverDelta
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireFields(data, reflect.TypeFor[plain]()); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(d))
}

// EncodeGzipJSON serializes value as gzip-compressed JSON bytes. Run on a
// blocking goroutine.
func EncodeGzipJSON(value any) ([]byte, error) {
	encoded, err := relayMarshalJSON(value)
	if err != nil {
		return nil, fmt.Errorf("compress project-memory transfer: %w", err)
	}
	var buffer bytes.Buffer
	// flate2::Compression::fast() is level 1.
	encoder, err := gzip.NewWriterLevel(&buffer, gzip.BestSpeed)
	if err != nil {
		return nil, fmt.Errorf("compress project-memory transfer: %w", err)
	}
	if _, err := encoder.Write(encoded); err != nil {
		return nil, fmt.Errorf("compress project-memory transfer: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("finish project-memory gzip: %w", err)
	}
	return buffer.Bytes(), nil
}

// DecodeGzipJSON is the inverse of EncodeGzipJSON into target. Run on a
// blocking goroutine; expansion has no size cap because both endpoints are
// trusted mj processes.
func DecodeGzipJSON(data []byte, target any) error {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("decompress project-memory transfer: %w", err)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		return fmt.Errorf("decompress project-memory transfer: %w", err)
	}
	if err := json.Unmarshal(decoded, target); err != nil {
		return fmt.Errorf("decompress project-memory transfer: %w", err)
	}
	return nil
}

func ProjectMemoryWireSnapshotEncode(baseline, replica ProjectMemorySnapshot, protocol uint32) ([]byte, error) {
	encodedBaseline, err := ProjectMemoryWireTreeEncode(baseline, protocol)
	if err != nil {
		return nil, err
	}
	encodedReplica, err := ProjectMemoryWireTreeEncode(replica, protocol)
	if err != nil {
		return nil, err
	}
	encoded, err := relayMarshalJSON(ProjectMemoryWireSnapshot{Baseline: encodedBaseline, Replica: encodedReplica})
	if err != nil {
		return nil, fmt.Errorf("serialize project memory transfer snapshot: %w", err)
	}
	return encoded, nil
}

func ProjectMemoryWireSnapshotDecode(data []byte) (ProjectMemorySnapshot, ProjectMemorySnapshot, error) {
	var snapshot ProjectMemoryWireSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return ProjectMemorySnapshot{}, ProjectMemorySnapshot{}, fmt.Errorf("parse project memory transfer snapshot: %w", err)
	}
	baseline, err := ProjectMemoryWireTreeDecode(snapshot.Baseline)
	if err != nil {
		return ProjectMemorySnapshot{}, ProjectMemorySnapshot{}, err
	}
	replica, err := ProjectMemoryWireTreeDecode(snapshot.Replica)
	return baseline, replica, err
}

// ProjectMemoryTransferRequestChunkBytes is the largest raw byte slice that
// fits in a protocol-59 append request, using the exact serialized envelope
// overhead and base64 expansion.
func ProjectMemoryTransferRequestChunkBytes(protocolVersion uint32, requestID string) (int, error) {
	return RelayTransferChunkCapacity(RelayRequestEnvelope{
		RequestID:       requestID,
		ProtocolVersion: protocolVersion,
		Request: RelayRequestProjectMemoryTransfer{Action: ProjectMemoryTransferActionAppendUpload{
			TransferID: ^uint64(0),
			Offset:     ^uint64(0),
		}},
	})
}

// ProjectMemoryTransferResponseChunkBytes is the largest raw byte slice that
// fits in a protocol-59 snapshot-page response, using the exact serialized
// envelope overhead and base64 expansion.
func ProjectMemoryTransferResponseChunkBytes(protocolVersion uint32, requestID string) (int, error) {
	return RelayTransferChunkCapacity(RelayResponseEnvelope{
		RequestID:       requestID,
		ProtocolVersion: protocolVersion,
		Body: RelayResponseBodyOk{Payload: RelayResponsePayloadProjectMemoryTransfer{
			Result: ProjectMemoryTransferResultSnapshotPage{
				TransferID: ^uint64(0),
				Offset:     ^uint64(0),
				NextOffset: ^uint64(0),
			},
		}},
	})
}

// ProjectMemoryReadBlobsMaxDigests is the most digests a protocol-111
// `ReadTurnBlobs` request can carry, from the exact serialized envelope
// overhead and the frame budget. Each digest adds 64 characters, two quotes and
// a comma.
func ProjectMemoryReadBlobsMaxDigests(protocolVersion uint32, requestID, handoutID string) (int, error) {
	const digestBytes = 64 + 3
	envelope := RelayRequestEnvelope{
		RequestID:       requestID,
		ProtocolVersion: protocolVersion,
		Request: RelayRequestProjectMemoryTransfer{Action: ProjectMemoryTransferActionReadTurnBlobs{
			ID:      handoutID,
			Digests: []string{},
		}},
	}
	encoded, err := relayMarshalJSON(envelope)
	if err != nil {
		return 0, err
	}
	overhead := len(encoded) + 1
	if overhead > MaxFrameBytes {
		return 0, errors.New("blob request envelope exceeds relay frame budget")
	}
	most := (MaxFrameBytes - overhead) / digestBytes
	if most < 1 {
		return 0, errors.New("blob request envelope leaves no room for a digest")
	}
	return most, nil
}

func RelayTransferChunkCapacity(envelope any) (int, error) {
	// The base64 field is empty in the serialized template, so its encoded
	// length can be added without JSON escaping. Include the newline because
	// the worker's bounded reader counts it against the frame budget.
	encoded, err := relayMarshalJSON(envelope)
	if err != nil {
		return 0, err
	}
	overhead := len(encoded) + 1
	if overhead > MaxFrameBytes {
		return 0, errors.New("snapshot transfer envelope exceeds relay frame budget")
	}
	capacity := ((MaxFrameBytes - overhead) / 4) * 3
	if capacity <= 0 {
		return 0, errors.New("snapshot transfer envelope leaves no room for a chunk")
	}
	return capacity, nil
}

type CaptureScope string

const CaptureScopePushableCommits CaptureScope = "pushable_commits"
const CaptureScopeOverrideTrees CaptureScope = "override_trees"

// RepoDelta is what one repository contributed to a cumulative review delta.
// Unknown fields are refused.
type RepoDelta struct {
	// Stacked is the published prerequisite the review base was stacked on.
	Stacked    *string `json:"stacked,omitempty"`
	Root       string  `json:"root"`
	BaseCommit *string `json:"base_commit,omitempty"`
	HeadCommit *string `json:"head_commit,omitempty"`
	BaseKind   *string `json:"base_kind,omitempty"`
	// The tree-ish Patch is diffed from: the baseline, with every change
	// the turn did not write already in it (see MergedIn). Nil when
	// there is no usable baseline and coverage starts at this capture.
	BaselineTree *string `json:"baseline_tree"`
	// The capture, which a completed review records as the next baseline: a
	// Git tag naming the captured tree and the HEAD it was taken at, or a
	// bare tree id from an earlier worker. Either is a tree-ish.
	CurrentTree string `json:"current_tree"`
	// Unified diff, bounded worker-side; an empty patch means this repository
	// has nothing to review.
	Patch string `json:"patch"`
	// Human-readable file and line totals, computed from the untruncated
	// patch so bounding cannot make a change look smaller than it is.
	Diffstat     string `json:"diffstat"`
	ChangedLines int    `json:"changed_lines"`
	// Lines added and removed in each changed file, from git diff --numstat
	// between the baseline and the captured tree. Like Diffstat it is
	// computed from the whole change, so it lists every file even when
	// Patch was cut short. Empty when there is no usable baseline, and from
	// a worker that predates it.
	Files []FileLineChange `json:"files,omitempty"`
	// Commits of other history the turn merged, pulled or switched to. Their
	// changes are part of BaselineTree, so Patch holds only the turn's
	// own commits, how it resolved its merges, and its uncommitted edits.
	// Empty from a worker that predates it.
	MergedIn []string `json:"merged_in,omitempty"`
	// Why the worker could not tell the turn's commits from other history,
	// so Patch may hold changes the turn pulled, merged or switched to.
	// Nil when it could, and from a worker that predates it.
	Unattributed *string `json:"unattributed,omitempty"`
	// Reason a push was recorded without review because Git cannot construct
	// the merged review point. Older workers omit this field.
	PushReviewWarning *string `json:"push_review_warning,omitempty"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does.
func (d *RepoDelta) UnmarshalJSON(data []byte) error {
	type plain RepoDelta
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(d))
}

// FileLineChange is one changed file's line counts in a review capture.
// Unknown fields are refused.
type FileLineChange struct {
	// The file's path in the captured tree, relative to the repository root.
	Path string `json:"path"`
	// The path it was renamed or copied from, when Git detected one.
	OldPath    *string `json:"old_path,omitempty"`
	Insertions int     `json:"insertions"`
	Deletions  int     `json:"deletions"`
	// Git reports no line counts for a binary file.
	Binary bool `json:"binary,omitempty"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does.
func (c *FileLineChange) UnmarshalJSON(data []byte) error {
	type plain FileLineChange
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(c))
}

func ReviewerRequestActionName(request ReviewerRequest) string {
	switch request.(type) {
	case ReviewerRequestCaptureDelta:
		return "reviewer_capture_delta"
	case ReviewerRequestRecordReviewed:
		return "reviewer_record_reviewed"
	case ReviewerRequestRecordOverridden:
		return "reviewer_record_overridden"
	case ReviewerRequestSetReviewBase:
		return "reviewer_set_review_base"
	case ReviewerRequestResolveRepositories:
		return "reviewer_resolve_repositories"
	}
	panic(fmt.Sprintf("unknown reviewer request %T", request))
}

func RelayRequestMethodName(request RelayRequest) string {
	switch request := request.(type) {
	case RelayRequestRequestQuiesce:
		return "request_quiesce"
	case RelayRequestSubmitPeerMailbox:
		return "submit_peer_mailbox"
	case RelayRequestClaimSubagentRequests:
		return "claim_subagent_requests"
	case RelayRequestHello:
		return "hello"
	case RelayRequestAntigravityStop:
		return "antigravity_stop"
	case RelayRequestAttach:
		return "attach"
	case RelayRequestAcknowledge:
		return "acknowledge"
	case RelayRequestSubmit:
		return "submit"
	case RelayRequestHoldInPlaceMoveDispatch:
		return "hold_in_place_move_dispatch"
	case RelayRequestDiscardHeldMoveCommands:
		return "discard_held_move_commands"
	case RelayRequestSubmitFront:
		return "submit_front"
	case RelayRequestReleaseInPlaceMoveDispatch:
		return "release_in_place_move_dispatch"
	case RelayRequestRestartHarnessInPlace:
		return "restart_harness_in_place"
	case RelayRequestReadPendingElicitation:
		return "read_pending_elicitation"
	case RelayRequestReadQueuedCommand:
		return "read_queued_command"
	case RelayRequestReadCheckpointMailbox:
		return "read_checkpoint_mailbox"
	case RelayRequestReadCheckpointMailboxPage:
		return "read_checkpoint_mailbox_page"
	case RelayRequestReadCheckpointQuotaInput:
		return "read_checkpoint_quota_input"
	case RelayRequestReadCheckpointNativeUse:
		return "read_checkpoint_native_use"
	case RelayRequestBeginLiveBaseline:
		return "begin_live_baseline"
	case RelayRequestReadLiveBaselinePage:
		return "read_live_baseline_page"
	case RelayRequestAbortLiveBaseline:
		return "abort_live_baseline"
	case RelayRequestCommandRetentionStatus:
		return "command_retention_status"
	case RelayRequestUpdateCommandRetention:
		return "update_command_retention"
	case RelayRequestStatus:
		return "status"
	case RelayRequestDrainMailbox:
		return "drain_mailbox"
	case RelayRequestAckMailbox:
		return "ack_mailbox"
	case RelayRequestReserveIdle:
		return "reserve_idle"
	case RelayRequestReserveSuspendIdle:
		return "reserve_suspend_idle"
	case RelayRequestInstallPromptContext:
		return "install_prompt_context"
	case RelayRequestKeepS3Scan:
		return "keep_s3_scan"
	case RelayRequestKeepS3Upload:
		return "keep_s3_upload"
	case RelayRequestPrepareSync:
		return "prepare_sync"
	case RelayRequestReadSyncRange:
		return "read_sync_range"
	case RelayRequestReleaseSync:
		return "release_sync"
	case RelayRequestProjectMemorySnapshot:
		return "project_memory_snapshot"
	case RelayRequestInstallProjectMemorySnapshot:
		return "install_project_memory_snapshot"
	case RelayRequestReplaceProjectMemoryTree:
		return "replace_project_memory_tree"
	case RelayRequestProjectMemoryTransfer:
		return "project_memory_transfer"
	case RelayRequestAttachmentPresent:
		return "attachment_present"
	case RelayRequestInstallAttachment:
		return "install_attachment"
	case RelayRequestReadAttachment:
		return "read_attachment"
	case RelayRequestFileAttachmentPresent:
		return "file_attachment_present"
	case RelayRequestInstallFileAttachment:
		return "install_file_attachment"
	case RelayRequestReadFileAttachment:
		return "read_file_attachment"
	case RelayRequestWorkerLogReports:
		return "worker_log_reports"
	case RelayRequestCrashReports:
		return "crash_reports"
	case RelayRequestCpuUsage:
		return "cpu_usage"
	case RelayRequestSessionTerminal:
		return "session_terminal"
	case RelayRequestCredentialState:
		return "credential_state"
	case RelayRequestReadCredentials:
		return "read_credentials"
	case RelayRequestReadRetiredLogins:
		return "read_retired_logins"
	case RelayRequestAckRetiredLogin:
		return "ack_retired_login"
	case RelayRequestRetireFinishedKeys:
		return "retire_finished_keys"
	case RelayRequestListPinnedFinishedKeys:
		return "list_pinned_finished_keys"
	case RelayRequestInstallCredentials:
		return "install_credentials"
	case RelayRequestSkillsState:
		return "skills_state"
	case RelayRequestInstallSkills:
		return "install_skills"
	case RelayRequestGithubTokenState:
		return "github_token_state"
	case RelayRequestInstallGithubToken:
		return "install_github_token"
	case RelayRequestRemoveGithubToken:
		return "remove_github_token"
	case RelayRequestAwsCredentialsState:
		return "aws_credentials_state"
	case RelayRequestInstallAwsCredentials:
		return "install_aws_credentials"
	case RelayRequestRemoveAwsCredentials:
		return "remove_aws_credentials"
	case RelayRequestAwsCredentialsScope:
		return "aws_credentials_scope"
	case RelayRequestSlopcopLoginState:
		return "slopcop_login_state"
	case RelayRequestInstallSlopcopLogin:
		return "install_slopcop_login"
	case RelayRequestRemoveSlopcopLogin:
		return "remove_slopcop_login"
	case RelayRequestRespondElicitation:
		return "respond_elicitation"
	case RelayRequestStopBackgroundTask:
		return "stop_background_task"
	case RelayRequestSubagentRequests:
		return "subagent_requests"
	case RelayRequestPollSubagentQueue:
		return "poll_subagent_queue"
	case RelayRequestWaitForChange:
		return "wait_for_change"
	case RelayRequestSetSubagentAdmission:
		return "set_subagent_admission"
	case RelayRequestSetOperatorAway:
		return "set_operator_away"
	case RelayRequestHistoryQuery:
		return "history_query"
	case RelayRequestHistoryRequests:
		return "history_requests"
	case RelayRequestCompleteHistoryRequest:
		return "complete_history_request"
	case RelayRequestGuardianRequests:
		return "guardian_requests"
	case RelayRequestCompleteGuardianRequest:
		return "complete_guardian_request"
	case RelayRequestCompleteSubagentRequest:
		return "complete_subagent_request"
	case RelayRequestReviewer:
		return ReviewerRequestActionName(request.Request)
	}
	panic(fmt.Sprintf("unknown relay request %T", request))
}

// LoginRecoveryMoveProtocol is the oldest relay protocol whose worker can carry
// this harness's owed authentication retry through a login_recovery Move.
// 137 understands the purpose (MovePurpose.MinimumProtocol is that wire
// capability); a Codex worker names its ChatGPT login by access token only from
// 138, before that it reports a file hash the retry cannot be bound to.
func (k HarnessKind) LoginRecoveryMoveProtocol() uint32 {
	if k == HarnessKindCodex {
		return RelayCodexTokenIdentityProtocol
	}
	return RelayLoginRecoveryMoveProtocol
}

// RelayRequestMinimumProtocol is the oldest protocol that understands this
// method or command payload. Form answers landed in protocol 2, hidden
// context in 3, project-memory sync in 4, user shell commands in 5, the
// reviewer sidecar in 6, the non-steering turn cancellation in 7, and
// project-memory replacement in protocol 31.
func RelayRequestMinimumProtocol(request RelayRequest) uint32 {
	switch request := request.(type) {
	case RelayRequestKeepS3Scan, RelayRequestKeepS3Upload:
		return RelayKeepS3Protocol
	case RelayRequestRequestQuiesce:
		if request.IdleFor != "" {
			return request.IdleFor.MinimumProtocol()
		}
		if request.Park {
			return RelayParkCommitProtocol
		}
		if request.IdleSuspend {
			return RelaySkipCheckoutHoldersProtocol
		}
		return RelayCutCheckedQuiesceProtocol
	case RelayRequestReadRetiredLogins, RelayRequestAckRetiredLogin:
		return RelayRetiredLoginAndContinuityProtocol
	case RelayRequestRetireFinishedKeys, RelayRequestListPinnedFinishedKeys:
		return RelayRetireFinishedKeysProtocol
	case RelayRequestAntigravityStop:
		return RelayAntigravityStopHookProtocol
	case RelayRequestAwsCredentialsState, RelayRequestInstallAwsCredentials:
		return RelayAwsCredentialsProtocol
	case RelayRequestRemoveAwsCredentials, RelayRequestAwsCredentialsScope:
		return RelayAwsCredentialsRemovalProtocol
	case RelayRequestSlopcopLoginState, RelayRequestInstallSlopcopLogin, RelayRequestRemoveSlopcopLogin:
		return RelaySlopcopLoginProtocol
	case RelayRequestWorkerLogReports:
		return RelayWorkerLogReportsProtocol
	case RelayRequestCrashReports:
		return RelayCrashReportsProtocol
	case RelayRequestCpuUsage:
		return RelayCpuUsageProtocol
	case RelayRequestSessionTerminal:
		return RelaySessionTerminalProtocol
	case RelayRequestDrainMailbox, RelayRequestAckMailbox:
		return 33
	case RelayRequestReserveIdle:
		if request.Park != nil {
			return RelayIdleParkProtocol
		}
		return 21
	case RelayRequestReserveSuspendIdle:
		return RelayAtomicSuspendProtocol
	case RelayRequestHistoryQuery:
		protocol, _ := HistoryQueryProtocolRequirement(request.Query)
		return protocol
	case RelayRequestHistoryRequests, RelayRequestCompleteHistoryRequest:
		return 16
	case RelayRequestGuardianRequests, RelayRequestCompleteGuardianRequest:
		return RelayGuardianReviewProtocol
	case RelayRequestAttachmentPresent, RelayRequestInstallAttachment, RelayRequestReadAttachment:
		return 8
	case RelayRequestFileAttachmentPresent, RelayRequestInstallFileAttachment, RelayRequestReadFileAttachment:
		return RelayFileAttachmentProtocol
	case RelayRequestStopBackgroundTask:
		if request.IfIdle != nil {
			return RelayUnrequestedProcessCheckProtocol
		}
		return 9
	case RelayRequestSubagentRequests, RelayRequestCompleteSubagentRequest:
		return 12
	case RelayRequestSubmitPeerMailbox, RelayRequestClaimSubagentRequests:
		return RelayColocatedP2PProtocol
	case RelayRequestPollSubagentQueue:
		return RelaySubagentFeedProtocol
	case RelayRequestWaitForChange:
		return RelayChangeWaitProtocol
	case RelayRequestSetSubagentAdmission:
		return 32
	case RelayRequestSetOperatorAway:
		return RelayOperatorAwayProtocol
	case RelayRequestRespondElicitation:
		return 2
	case RelayRequestInstallPromptContext:
		return 3
	case RelayRequestPrepareSync, RelayRequestReadSyncRange, RelayRequestReleaseSync:
		return RelayLiveSyncProtocol
	case RelayRequestProjectMemorySnapshot, RelayRequestInstallProjectMemorySnapshot:
		return 4
	case RelayRequestReplaceProjectMemoryTree:
		return RelayProjectMemoryReplaceProtocol
	case RelayRequestProjectMemoryTransfer:
		switch action := request.Action.(type) {
		case ProjectMemoryTransferActionBeginTurnManifest, ProjectMemoryTransferActionReadTurnBlobs:
			return RelayProjectMemoryDeltaProtocol
		case ProjectMemoryTransferActionBeginTurnSnapshot:
			return RelayProjectMemoryTurnSyncProtocol
		case ProjectMemoryTransferActionBeginUpload:
			switch action.Kind.(type) {
			case ProjectMemoryUploadKindDeliverDelta:
				return RelayProjectMemoryDeltaProtocol
			case ProjectMemoryUploadKindDeliver:
				return RelayProjectMemoryTurnSyncProtocol
			default:
			}
		default:
		}
		return RelayProjectMemoryTransferProtocol
	case RelayRequestBeginLiveBaseline, RelayRequestReadLiveBaselinePage, RelayRequestAbortLiveBaseline:
		return RelayLiveBaselineProtocol
	case RelayRequestReadPendingElicitation, RelayRequestReadQueuedCommand, RelayRequestCommandRetentionStatus,
		RelayRequestUpdateCommandRetention:
		return RelayCommandRetentionProtocol
	case RelayRequestReadCheckpointMailbox:
		return RelayCheckpointMailboxProtocol
	case RelayRequestReadCheckpointQuotaInput:
		return RelayCheckpointQuotaInputProtocol
	case RelayRequestReadCheckpointMailboxPage:
		return RelayCheckpointMailboxPagesProtocol
	case RelayRequestReadCheckpointNativeUse:
		return RelayNativeUseEvidenceProtocol
	case RelayRequestRestartHarnessInPlace:
		if role, _ := request.LaunchConfig.SubagentMCPRole(); role == SubagentMcpRoleChild && request.LaunchConfig.Oracle {
			return RelayChildOracleProtocol
		}
		if request.IdleFor != "" {
			return request.IdleFor.MinimumProtocol()
		}
		return RelayInPlaceMoveProtocol
	case RelayRequestHoldInPlaceMoveDispatch, RelayRequestDiscardHeldMoveCommands, RelayRequestSubmitFront,
		RelayRequestReleaseInPlaceMoveDispatch:
		return RelayInPlaceMoveProtocol
	case RelayRequestSubmit:
		return RelayCommandMinimumProtocol(request.Command)
	case RelayRequestReviewer:
		switch reviewer := request.Request.(type) {
		case ReviewerRequestCaptureDelta:
			if reviewer.Scope == CaptureScopeOverrideTrees {
				return RelayOverrideTreesProtocol
			}
			if len(reviewer.ChainHeads) > 0 {
				return RelayReviewLandingProtocol
			}
			if reviewer.DefaultBase {
				return RelayStackedReviewProtocol
			}
			if reviewer.Repositories != nil {
				return RelayWorktreeReviewProtocol
			}
			if reviewer.Scope == CaptureScopePushableCommits {
				return RelayPushReviewProtocol
			}
		case ReviewerRequestRecordOverridden:
			if len(reviewer.Stacked) != 0 {
				return RelayStackedReviewProtocol
			}
			return RelayReviewBaseProtocol
		case ReviewerRequestSetReviewBase:
			return RelayReviewBaseProtocol
		case ReviewerRequestResolveRepositories:
			return RelayConcurrentReviewProtocol
		case ReviewerRequestRecordReviewed:
			if len(reviewer.Stacked) != 0 {
				return RelayStackedReviewProtocol
			}
			return RelayPushReviewProtocol
		}
	default:
	}
	return RelayMinProtocolVersion
}

func RelayRequestSupportedAt(request RelayRequest, protocolVersion uint32) bool {
	return RelayVersionRangeCurrent.Contains(protocolVersion) && protocolVersion >= RelayRequestMinimumProtocol(request)
}

// RelayProtocolRejection is the worker-side protocol rule, applied once where
// requests arrive: a relay serves only RelayProtocolVersion. Hello is exempt
// because it is how the two sides discover each other's versions. Nil means
// the request is accepted.
func RelayProtocolRejection(envelope *RelayRequestEnvelope) RelayResponseBody {
	if _, hello := envelope.Request.(RelayRequestHello); hello || envelope.ProtocolVersion == RelayProtocolVersion {
		return nil
	}
	return IncompatibleRequestProtocol(envelope.ProtocolVersion)
}

func IncompatibleRequestProtocol(protocolVersion uint32) RelayResponseBody {
	return RelayError(
		RelayErrorCodeIncompatibleProtocol,
		fmt.Sprintf("request uses protocol %d, relay supports protocol %d", protocolVersion, RelayProtocolVersion),
		false,
		nil,
	)
}

// RelayRequestEnvelope refuses unknown fields. A protocol-33 envelope is
// written with mailbox commands in their legacy text representation.
type RelayRequestEnvelope struct {
	RequestID       string       `json:"request_id"`
	ProtocolVersion uint32       `json:"protocol_version"`
	Request         RelayRequest `json:"request"`
}

// MarshalJSONTo writes the envelope, rewriting mailbox commands for a
// protocol-33 peer.
func (e RelayRequestEnvelope) MarshalJSONTo(enc *jsontext.Encoder) error {
	request, err := e.requestForPeer()
	if err != nil {
		return err
	}
	return relayEncode(enc, struct {
		RequestID       string `json:"request_id"`
		ProtocolVersion uint32 `json:"protocol_version"`
		Request         any    `json:"request"`
	}{e.RequestID, e.ProtocolVersion, request})
}

// requestForPeer is the request itself, or its JSON with the edits that turn
// it into the form a peer of an older protocol reads.
func (e RelayRequestEnvelope) requestForPeer() (any, error) {
	edits := relayOlderPeerEdits(e.Request, e.ProtocolVersion)
	if len(edits) == 0 {
		return e.Request, nil
	}
	request, err := relayMarshalJSON(e.Request)
	for _, edit := range edits {
		if err != nil {
			return nil, err
		}
		request, err = edit(request)
	}
	return json.RawMessage(request), err
}

// relayOlderPeerEdits is what has to change in a request's JSON for a peer of
// this protocol, in order: removing a member can reorder the others.
func relayOlderPeerEdits(request RelayRequest, protocol uint32) (edits []func([]byte) ([]byte, error)) {
	removeParams := func(keys ...string) {
		edits = append(edits, func(request []byte) ([]byte, error) {
			return relayRewritePath(request, []string{"params"}, func(params json.RawMessage) (json.RawMessage, error) {
				return relaySwapRemove(params, keys...)
			})
		})
	}
	removeFromRepositories := func(key string) {
		edits = append(edits, func(request []byte) ([]byte, error) {
			return relayRewriteRepositories(request, func(repository json.RawMessage) (json.RawMessage, error) {
				return relaySwapRemove(repository, key)
			})
		})
	}
	switch request.(type) {
	case RelayRequestPrepareSync, *RelayRequestPrepareSync:
		if protocol < RelaySyncReportDirectoriesProtocol {
			removeParams("report_directories")
			removeFromRepositories("accepted_origin")
		}
		if protocol < RelayManagedWorktreeSyncProtocol {
			removeFromRepositories("managed")
		}
		if protocol < RelaySyncRepositoryBorrowedProtocol {
			removeFromRepositories("borrowed")
		}
	case RelayRequestSessionTerminal, *RelayRequestSessionTerminal:
		if protocol < RelaySessionTerminalInputProtocol {
			removeParams("input_attachment", "input_sequence")
		}
	default:
	}
	if protocol == RelayLegacyMailboxProtocol {
		edits = append(edits, rewriteProtocol33MailboxCommands)
	}
	return edits
}

// UnmarshalJSON refuses unknown fields and decodes the request by its method.
func (e *RelayRequestEnvelope) UnmarshalJSON(data []byte) error {
	var wire struct {
		RequestID       *string         `json:"request_id"`
		ProtocolVersion *uint32         `json:"protocol_version"`
		Request         json.RawMessage `json:"request"`
	}
	if err := relayRejectUnknownFields(data, reflect.TypeOf(wire), ""); err != nil {
		return err
	}
	if err := relayUnmarshalRaw(data, &wire); err != nil {
		return err
	}
	switch {
	case wire.RequestID == nil:
		return errors.New("missing field `request_id`")
	case wire.ProtocolVersion == nil:
		return errors.New("missing field `protocol_version`")
	case wire.Request == nil:
		return errors.New("missing field `request`")
	}
	request, err := unmarshalRelayRequestJSON(wire.Request)
	if err != nil {
		return err
	}
	*e = RelayRequestEnvelope{RequestID: *wire.RequestID, ProtocolVersion: *wire.ProtocolVersion, Request: request}
	return nil
}

// rewriteProtocol33MailboxCommands rewrites a serialized request's mailbox
// commands into the protocol-33 legacy event representation, keeping every
// other byte and key order as written.
func rewriteProtocol33MailboxCommands(request []byte) ([]byte, error) {
	method, err := relayObjectPath(request, "method")
	if err != nil {
		return nil, err
	}
	var commandPath []string
	switch relayJSONString(method) {
	case "submit":
		commandPath = []string{"params", "command"}
	case "reviewer":
		action, err := relayObjectPath(request, "params", "request", "action")
		if err != nil {
			return nil, err
		}
		if relayJSONString(action) == "submit" {
			commandPath = []string{"params", "request", "params", "command"}
		}
	}
	if commandPath == nil {
		return request, nil
	}
	return relayRewritePath(request, commandPath, func(command json.RawMessage) (json.RawMessage, error) {
		commandType, err := relayObjectPath(command, "type")
		if err != nil {
			return nil, err
		}
		switch relayJSONString(commandType) {
		case "deliver_mailbox_event":
			return relayRewritePath(command, []string{"data", "event"}, rewriteProtocol33Event)
		case "mailbox_wake":
			return relayRewritePath(command, []string{"data", "events"}, func(events json.RawMessage) (json.RawMessage, error) {
				var items []json.RawMessage
				if err := json.Unmarshal(events, &items); err != nil || items == nil {
					return events, nil
				}
				for i, event := range items {
					rewritten, err := rewriteProtocol33Event(event)
					if err != nil {
						return nil, err
					}
					items[i] = rewritten
				}
				return relayMarshalJSON(items)
			})
		}
		return command, nil
	})
}

// relayJSONString is the string a raw JSON value holds; empty when it holds
// another kind of value or nothing.
func relayJSONString(value json.RawMessage) string {
	var text string
	if json.Unmarshal(value, &text) != nil {
		return ""
	}
	return text
}

// relayObjectPath is the raw value at path through nested objects; nil when a
// step is absent or not an object.
func relayObjectPath(value json.RawMessage, path ...string) (json.RawMessage, error) {
	for _, key := range path {
		members, _, err := serdejson.Members(value)
		if err != nil || members == nil {
			return nil, err
		}
		value = nil
		for _, member := range members {
			if member.Name == key {
				value = member.Value
			}
		}
		if value == nil {
			return nil, nil
		}
	}
	return value, nil
}

// relayRewritePath replaces the value at path through nested objects with
// rewrite's result, keeping every other member and its order. A missing step
// leaves value unchanged.
func relayRewritePath(value json.RawMessage, path []string, rewrite func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error) {
	if len(path) == 0 {
		return rewrite(value)
	}
	members, _, err := serdejson.Members(value)
	if err != nil || members == nil {
		return value, err
	}
	for i, member := range members {
		if member.Name != path[0] {
			continue
		}
		rewritten, err := relayRewritePath(member.Value, path[1:], rewrite)
		if err != nil {
			return nil, err
		}
		members[i].Value = rewritten
		var b bytes.Buffer
		b.WriteByte('{')
		for j, member := range members {
			if j > 0 {
				b.WriteByte(',')
			}
			relayWriteKey(&b, member.Name)
			b.Write(member.Value)
		}
		b.WriteByte('}')
		return b.Bytes(), nil
	}
	return value, nil
}

// relaySwapRemove removes keys, in order, from a serialized object as serde_json's
// Map::remove does with preserve_order: it swaps the last member into the
// removed member's place, so the order of the others can change. An absent
// key, or a value that is not an object, leaves it unchanged.
func relaySwapRemove(object json.RawMessage, keys ...string) (json.RawMessage, error) {
	members, _, err := serdejson.Members(object)
	if err != nil || members == nil {
		return object, err
	}
	removed := false
	for _, key := range keys {
		if index := slices.IndexFunc(members, func(member serdejson.Member) bool { return member.Name == key }); index >= 0 {
			last := len(members) - 1
			members[index] = members[last]
			members, removed = members[:last], true
		}
	}
	if !removed {
		return object, nil
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for i, member := range members {
		if i > 0 {
			b.WriteByte(',')
		}
		relayWriteKey(&b, member.Name)
		b.Write(member.Value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// relayRewriteRepositories applies rewrite to each element of
// params.repositories, as the serialized request has it; a missing or
// non-array value is left alone.
func relayRewriteRepositories(request json.RawMessage, rewrite func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error) {
	return relayRewritePath(request, []string{"params", "repositories"}, func(repositories json.RawMessage) (json.RawMessage, error) {
		var items []json.RawMessage
		if err := json.Unmarshal(repositories, &items); err != nil || items == nil {
			return repositories, nil
		}
		for i, item := range items {
			rewritten, err := rewrite(item)
			if err != nil {
				return nil, err
			}
			items[i] = rewritten
		}
		return relayMarshalJSON(items)
	})
}

func rewriteProtocol33Event(value json.RawMessage) (json.RawMessage, error) {
	var event MailboxEvent
	if err := json.Unmarshal(value, &event); err != nil {
		return nil, err
	}
	return relayMarshalJSON(event.legacyRepresentation())
}

// RelayChangeWaitBound is how long a worker holds RelayRequestWaitForChange
// when nothing changes. It matches the controller's 10 s worker CPU reading,
// so a quiet session's waiting connection is proven alive as often as its
// main one.
const RelayChangeWaitBound = 10 * time.Second

// RelayResponseEnvelope is serialized with Body flattened into it.
type RelayResponseEnvelope struct {
	RequestID       string            `json:"request_id"`
	ProtocolVersion uint32            `json:"protocol_version"`
	Body            RelayResponseBody `json:"-"`
}

// MarshalJSONTo writes request_id and protocol_version, then the body's
// result tag and its payload or error.
func (e RelayResponseEnvelope) MarshalJSONTo(enc *jsontext.Encoder) error {
	if body := reflect.ValueOf(e.Body); !body.IsValid() || body.Kind() == reflect.Pointer && body.IsNil() {
		return errors.New("relay response body is not an object")
	}
	return relayWriteObject(enc, append(
		[]relayMember{{"request_id", e.RequestID}, {"protocol_version", e.ProtocolVersion}}, e.Body.responseMembers()...)...)
}

// UnmarshalJSON decodes the flattened wire form directly. Payload can only
// belong to Ok and error only to Error, so each decodes straight into its
// type in whatever order the fields arrive; result must agree. Unknown fields
// are ignored.
func (e *RelayResponseEnvelope) UnmarshalJSON(data []byte) error {
	fields, err := relayMembers(data)
	if err != nil {
		return err
	}
	payload, hasPayload := fields["payload"]
	failure, hasError := fields["error"]
	if hasPayload && hasError {
		return errors.New("relay response has more than one payload or error")
	}
	var body RelayResponseBody
	decoded := ""
	switch {
	case hasPayload:
		value, err := unmarshalRelayResponsePayloadJSON(payload)
		if err != nil {
			return err
		}
		body, decoded = RelayResponseBodyOk{Payload: value}, "ok"
	case hasError:
		var value RelayProtocolError
		if err := relayUnmarshal(failure, &value); err != nil {
			return err
		}
		body, decoded = RelayResponseBodyError{Error: value}, "error"
	default:
		return errors.New("missing field `payload`")
	}
	rawResult, ok := fields["result"]
	if !ok {
		return errors.New("missing field `result`")
	}
	var result string
	if err := json.Unmarshal(rawResult, &result); err != nil || (result != "ok" && result != "error") {
		return fmt.Errorf("unknown relay response result %s", rawResult)
	}
	if result != decoded {
		return errors.New("relay response result does not match its body")
	}
	var envelope struct {
		RequestID       *string         `json:"request_id"`
		ProtocolVersion *uint32         `json:"protocol_version"`
		Payload         json.RawMessage `json:"payload"`
		Error           json.RawMessage `json:"error"`
	}
	if err := relayUnmarshalRaw(data, &envelope); err != nil {
		return err
	}
	if envelope.RequestID == nil {
		return errors.New("missing field `request_id`")
	}
	if envelope.ProtocolVersion == nil {
		return errors.New("missing field `protocol_version`")
	}
	*e = RelayResponseEnvelope{RequestID: *envelope.RequestID, ProtocolVersion: *envelope.ProtocolVersion, Body: body}
	return nil
}

type MailboxHookContext struct {
	Key  string `json:"key"`
	Text string `json:"text"`
}

type RelayProtocolError struct {
	Code      RelayErrorCode   `json:"code"`
	Message   string           `json:"message"`
	Retryable bool             `json:"retryable"`
	Detail    RelayErrorDetail `json:"detail,omitempty"`
}

// UnmarshalJSON decodes Detail through its variant table.
func (e *RelayProtocolError) UnmarshalJSON(data []byte) error {
	type plain RelayProtocolError
	aux := struct {
		*plain
		Detail json.RawMessage `json:"detail"`
	}{plain: (*plain)(e)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	e.Detail = nil
	if len(aux.Detail) > 0 && string(aux.Detail) != "null" {
		detail, err := unmarshalRelayErrorDetailJSON(aux.Detail)
		if err != nil {
			return err
		}
		e.Detail = detail
	}
	return nil
}

type RelayErrorCode string

const (
	RelayErrorCodeIncompatibleProtocol RelayErrorCode = "incompatible_protocol"
	RelayErrorCodeInvalidRequest       RelayErrorCode = "invalid_request"
	RelayErrorCodeInvalidState         RelayErrorCode = "invalid_state"
	RelayErrorCodeDesynchronized       RelayErrorCode = "desynchronized"
	RelayErrorCodeInternal             RelayErrorCode = "internal"
)

// NewRelayProtocolError is Rust's relay_protocol_error, renamed because the
// Go name would collide with the RelayProtocolError type.
func NewRelayProtocolError(code RelayErrorCode, message string, retryable bool, detail RelayErrorDetail) RelayProtocolError {
	return RelayProtocolError{Code: code, Message: message, Retryable: retryable, Detail: detail}
}

func RelayError(code RelayErrorCode, message string, retryable bool, detail RelayErrorDetail) RelayResponseBody {
	return RelayResponseBodyError{Error: NewRelayProtocolError(code, message, retryable, detail)}
}

func UnsupportedRelayMethodResponse(requestID string, protocolVersion uint32, method string) RelayResponseEnvelope {
	return RelayResponseEnvelope{
		RequestID:       requestID,
		ProtocolVersion: protocolVersion,
		Body:            RelayError(RelayErrorCodeInvalidRequest, fmt.Sprintf("relay does not support method %s", rustDebugString(method)), false, nil),
	}
}

func InvalidRelayRequestResponse(requestID string, protocolVersion uint32, message string) RelayResponseEnvelope {
	return RelayResponseEnvelope{
		RequestID:       requestID,
		ProtocolVersion: protocolVersion,
		Body:            RelayError(RelayErrorCodeInvalidRequest, message, false, nil),
	}
}

// RustDebugString renders text as Rust's {:?} does for a str.
func RustDebugString(text string) string { return rustDebugString(text) }

// rustDebugString renders text as Rust's {:?} does for a str.
func rustDebugString(text string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i, r := range text {
		switch {
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '"':
			b.WriteString(`\"`)
		case r == 0:
			b.WriteString(`\0`)
		case r == utf8.RuneError && !strings.HasPrefix(text[i:], "�"):
			// Invalid UTF-8 cannot occur in a Rust str; keep the byte visible.
			fmt.Fprintf(&b, `\u{%x}`, text[i])
		case rustEscapesInDebug(r):
			fmt.Fprintf(&b, `\u{%x}`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// rustEscapesInDebug is whether char::escape_debug writes r as `\u{..}`: it
// is not printable (letters, marks, numbers, punctuation and symbols are; the
// control, format, surrogate, private-use, unassigned, line and paragraph
// separator and space separator characters other than the space are not), it
// extends a grapheme (every nonspacing and enclosing mark, and the spacing
// marks and other characters Unicode lists as Other_Grapheme_Extend), or it
// is one of the default-ignorable letters the printable table leaves out (the
// Hangul fillers). The set is the one Rust 1.99.1 prints for every scalar
// value, checked exhaustively against its output; the halfwidth katakana
// voiced sound marks U+FF9E and U+FF9F, which Unicode's Other_Grapheme_Extend
// lists, are the one place Rust's table does not follow it.
func rustEscapesInDebug(r rune) bool {
	if r == 0xFF9E || r == 0xFF9F {
		return false
	}
	return !unicode.IsPrint(r) ||
		unicode.In(r, unicode.Mn, unicode.Me, unicode.Other_Grapheme_Extend, unicode.Other_Default_Ignorable_Code_Point)
}

// ReadRelayFrame reads one request frame; nil at a clean end of stream.
func ReadRelayFrame(reader *bufio.Reader) (*RelayRequestEnvelope, error) {
	var line []byte
	read, _, err := ReadBoundedLine(reader, &line, MaxFrameBytes)
	if err != nil {
		return nil, fmt.Errorf("read relay protocol frame: %w", err)
	}
	if read == 0 {
		return nil, nil
	}
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) == 0 {
		return nil, errors.New("empty relay protocol frame")
	}
	var envelope RelayRequestEnvelope
	if err := json.Unmarshal(line, &envelope); err != nil {
		return nil, fmt.Errorf("parse relay protocol request: %w", err)
	}
	return &envelope, nil
}

func WriteRelayFrame(writer io.Writer, response RelayResponseEnvelope) error {
	encoded, err := relayMarshalJSON(response)
	if err != nil {
		return err
	}
	if _, err := writer.Write(append(encoded, '\n')); err != nil {
		return err
	}
	if flusher, ok := writer.(interface{ Flush() error }); ok {
		return flusher.Flush()
	}
	return nil
}

// ReadBoundedLine reads one line into *line, without its newline, refusing to
// buffer more than maximumBytes. It returns the bytes consumed (newline
// included) and whether a newline ended the line.
func ReadBoundedLine(reader *bufio.Reader, line *[]byte, maximumBytes int) (int, bool, error) {
	*line = (*line)[:0]
	consumed := 0
	for {
		if _, err := reader.Peek(1); err != nil {
			if errors.Is(err, io.EOF) {
				return consumed, false, nil
			}
			return consumed, false, err
		}
		available, _ := reader.Peek(reader.Buffered())
		newline := bytes.IndexByte(available, '\n')
		content := len(available)
		if newline >= 0 {
			content = newline
		}
		if err := EnsureByteBudget(len(*line)+content, maximumBytes, "relay journal event"); err != nil {
			return consumed, false, err
		}
		*line = append(*line, available[:content]...)
		step := content
		if newline >= 0 {
			step++
		}
		if _, err := reader.Discard(step); err != nil {
			return consumed, false, err
		}
		consumed += step
		if newline >= 0 {
			return consumed, true, nil
		}
	}
}

func reviewBaseChangedDefault() bool {
	return true
}

// UnmarshalJSON defaults Changed to true when absent.
func (v *RelayResponsePayloadReviewBaseSet) UnmarshalJSON(data []byte) error {
	type plain RelayResponsePayloadReviewBaseSet
	decoded := plain{Changed: reviewBaseChangedDefault()}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*v = RelayResponsePayloadReviewBaseSet(decoded)
	return nil
}

// ProjectMemoryTransferAction is an action carried by the protocol-59
// connection-only project-memory transfer method. Chunk fields contain
// standard-base64 encoded serialized bytes.
//
//sumtype:decl
type ProjectMemoryTransferAction interface {
	jsonv2.MarshalerTo
	isProjectMemoryTransferAction()
}

type ProjectMemoryTransferActionBeginSnapshot struct{}

func (ProjectMemoryTransferActionBeginSnapshot) isProjectMemoryTransferAction() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferActionBeginSnapshot.
func (v ProjectMemoryTransferActionBeginSnapshot) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "action", "params", "begin_snapshot", nil)
}

type ProjectMemoryTransferActionBeginTurnSnapshot struct {
	Absorbed    *string     `json:"absorbed"`
	HeadVersion TreeVersion `json:"head_version"`
}

func (ProjectMemoryTransferActionBeginTurnSnapshot) isProjectMemoryTransferAction() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferActionBeginTurnSnapshot.
func (v ProjectMemoryTransferActionBeginTurnSnapshot) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferActionBeginTurnSnapshot
	return relayWriteAdjacent(enc, "action", "params", "begin_turn_snapshot", plain(v))
}

// ProjectMemoryTransferActionBeginTurnManifest (protocol 111) is
// BeginTurnSnapshot answered with a ProjectMemoryTurnManifest instead of both
// trees.
type ProjectMemoryTransferActionBeginTurnManifest struct {
	Absorbed    *string     `json:"absorbed"`
	HeadVersion TreeVersion `json:"head_version"`
}

func (ProjectMemoryTransferActionBeginTurnManifest) isProjectMemoryTransferAction() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferActionBeginTurnManifest.
func (v ProjectMemoryTransferActionBeginTurnManifest) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferActionBeginTurnManifest
	return relayWriteAdjacent(enc, "action", "params", "begin_turn_manifest", plain(v))
}

// ProjectMemoryTransferActionReadTurnBlobs (protocol 111) reads the contents
// of the frozen turn snapshot, by digest.
type ProjectMemoryTransferActionReadTurnBlobs struct {
	ID      string   `json:"id"`
	Digests []string `json:"digests"`
}

func (ProjectMemoryTransferActionReadTurnBlobs) isProjectMemoryTransferAction() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferActionReadTurnBlobs.
func (v ProjectMemoryTransferActionReadTurnBlobs) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferActionReadTurnBlobs
	v.Digests = relayNonNil(v.Digests)
	return relayWriteAdjacent(enc, "action", "params", "read_turn_blobs", plain(v))
}

type ProjectMemoryTransferActionReadSnapshotPage struct {
	TransferID uint64 `json:"transfer_id"`
	Offset     uint64 `json:"offset"`
}

func (ProjectMemoryTransferActionReadSnapshotPage) isProjectMemoryTransferAction() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferActionReadSnapshotPage.
func (v ProjectMemoryTransferActionReadSnapshotPage) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferActionReadSnapshotPage
	return relayWriteAdjacent(enc, "action", "params", "read_snapshot_page", plain(v))
}

type ProjectMemoryTransferActionBeginUpload struct {
	Kind       ProjectMemoryUploadKind `json:"kind"`
	TotalBytes uint64                  `json:"total_bytes"`
}

func (ProjectMemoryTransferActionBeginUpload) isProjectMemoryTransferAction() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferActionBeginUpload.
func (v ProjectMemoryTransferActionBeginUpload) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferActionBeginUpload
	return relayWriteAdjacent(enc, "action", "params", "begin_upload", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *ProjectMemoryTransferActionBeginUpload) UnmarshalJSON(data []byte) error {
	type plain ProjectMemoryTransferActionBeginUpload
	aux := struct {
		*plain
		Kind json.RawMessage `json:"kind"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Kind) > 0 && string(aux.Kind) != "null" {
		decoded, err := unmarshalProjectMemoryUploadKindJSON(aux.Kind)
		if err != nil {
			return err
		}
		v.Kind = decoded
	}
	return nil
}

type ProjectMemoryTransferActionAppendUpload struct {
	TransferID uint64 `json:"transfer_id"`
	Offset     uint64 `json:"offset"`
	Chunk      string `json:"chunk"`
}

func (ProjectMemoryTransferActionAppendUpload) isProjectMemoryTransferAction() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferActionAppendUpload.
func (v ProjectMemoryTransferActionAppendUpload) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferActionAppendUpload
	return relayWriteAdjacent(enc, "action", "params", "append_upload", plain(v))
}

type ProjectMemoryTransferActionCommitUpload struct {
	TransferID uint64 `json:"transfer_id"`
}

func (ProjectMemoryTransferActionCommitUpload) isProjectMemoryTransferAction() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferActionCommitUpload.
func (v ProjectMemoryTransferActionCommitUpload) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferActionCommitUpload
	return relayWriteAdjacent(enc, "action", "params", "commit_upload", plain(v))
}

type ProjectMemoryTransferActionAbort struct {
	TransferID uint64 `json:"transfer_id"`
}

func (ProjectMemoryTransferActionAbort) isProjectMemoryTransferAction() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferActionAbort.
func (v ProjectMemoryTransferActionAbort) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferActionAbort
	return relayWriteAdjacent(enc, "action", "params", "abort", plain(v))
}

// projectMemoryTransferActionVariants decodes each ProjectMemoryTransferAction variant by its wire name.
var projectMemoryTransferActionVariants = map[string]func(json.RawMessage) (ProjectMemoryTransferAction, error){
	"begin_snapshot":      relayVariant[ProjectMemoryTransferActionBeginSnapshot, ProjectMemoryTransferAction](true),
	"begin_turn_snapshot": relayRequiredVariant[ProjectMemoryTransferActionBeginTurnSnapshot, ProjectMemoryTransferAction](),
	"begin_turn_manifest": relayRequiredVariant[ProjectMemoryTransferActionBeginTurnManifest, ProjectMemoryTransferAction](),
	"read_turn_blobs":     relayRequiredVariant[ProjectMemoryTransferActionReadTurnBlobs, ProjectMemoryTransferAction](),
	"read_snapshot_page":  relayVariant[ProjectMemoryTransferActionReadSnapshotPage, ProjectMemoryTransferAction](true),
	"begin_upload":        relayVariant[ProjectMemoryTransferActionBeginUpload, ProjectMemoryTransferAction](true),
	"append_upload":       relayVariant[ProjectMemoryTransferActionAppendUpload, ProjectMemoryTransferAction](true),
	"commit_upload":       relayVariant[ProjectMemoryTransferActionCommitUpload, ProjectMemoryTransferAction](true),
	"abort":               relayVariant[ProjectMemoryTransferActionAbort, ProjectMemoryTransferAction](true),
}

// UnmarshalProjectMemoryTransferActionJSON decodes the serde-tagged form of ProjectMemoryTransferAction.
func UnmarshalProjectMemoryTransferActionJSON(data []byte) (ProjectMemoryTransferAction, error) {
	return relayChecked(data, unmarshalProjectMemoryTransferActionJSON)
}

// unmarshalProjectMemoryTransferActionJSON is UnmarshalProjectMemoryTransferActionJSON for data known to be valid JSON.
func unmarshalProjectMemoryTransferActionJSON(data []byte) (ProjectMemoryTransferAction, error) {
	name, body, err := relaySplitAdjacent(data, "action", "params", true)
	if err != nil {
		return nil, fmt.Errorf("decode ProjectMemoryTransferAction: %w", err)
	}
	decode, ok := projectMemoryTransferActionVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode ProjectMemoryTransferAction: unknown variant %q", name)
	}
	return decode(body)
}

// ProjectMemoryUploadKind is the semantics applied when a complete
// project-memory upload is committed.
//
//sumtype:decl
type ProjectMemoryUploadKind interface {
	jsonv2.MarshalerTo
	isProjectMemoryUploadKind()
}

type ProjectMemoryUploadKindInstallSnapshot struct{}

func (ProjectMemoryUploadKindInstallSnapshot) isProjectMemoryUploadKind() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryUploadKindInstallSnapshot.
func (v ProjectMemoryUploadKindInstallSnapshot) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "kind", "params", "install_snapshot", nil)
}

type ProjectMemoryUploadKindReplaceTree struct {
	ExpectedReplica TreeVersion `json:"expected_replica"`
}

func (ProjectMemoryUploadKindReplaceTree) isProjectMemoryUploadKind() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryUploadKindReplaceTree.
func (v ProjectMemoryUploadKindReplaceTree) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryUploadKindReplaceTree
	return relayWriteAdjacent(enc, "kind", "params", "replace_tree", plain(v))
}

type ProjectMemoryUploadKindDeliver struct {
	ID      string      `json:"id"`
	Version TreeVersion `json:"version"`
}

func (ProjectMemoryUploadKindDeliver) isProjectMemoryUploadKind() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryUploadKindDeliver.
func (v ProjectMemoryUploadKindDeliver) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryUploadKindDeliver
	return relayWriteAdjacent(enc, "kind", "params", "deliver", plain(v))
}

// ProjectMemoryUploadKindDeliverDelta (protocol 111): the upload is a
// ProjectMemoryDeliverDelta.
type ProjectMemoryUploadKindDeliverDelta struct {
	ID      string      `json:"id"`
	Version TreeVersion `json:"version"`
}

func (ProjectMemoryUploadKindDeliverDelta) isProjectMemoryUploadKind() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryUploadKindDeliverDelta.
func (v ProjectMemoryUploadKindDeliverDelta) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryUploadKindDeliverDelta
	return relayWriteAdjacent(enc, "kind", "params", "deliver_delta", plain(v))
}

// ProjectMemoryDeliveryOutcome is a worker's answer to a delivery: the tree
// was rendered (delivered), the replica changed since the handout (dirty),
// the handout is not the current one (stale), or a tool call is in flight
// (busy).
type ProjectMemoryDeliveryOutcome string

const (
	ProjectMemoryDeliveryOutcomeDelivered ProjectMemoryDeliveryOutcome = "delivered"
	ProjectMemoryDeliveryOutcomeDirty     ProjectMemoryDeliveryOutcome = "dirty"
	ProjectMemoryDeliveryOutcomeStale     ProjectMemoryDeliveryOutcome = "stale"
	ProjectMemoryDeliveryOutcomeBusy      ProjectMemoryDeliveryOutcome = "busy"
)

func (o *ProjectMemoryDeliveryOutcome) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch ProjectMemoryDeliveryOutcome(text) {
	case ProjectMemoryDeliveryOutcomeDelivered, ProjectMemoryDeliveryOutcomeDirty,
		ProjectMemoryDeliveryOutcomeStale, ProjectMemoryDeliveryOutcomeBusy:
		*o = ProjectMemoryDeliveryOutcome(text)
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected one of `delivered`, `dirty`, `stale`, `busy`", text)
}

// projectMemoryUploadKindVariants decodes each ProjectMemoryUploadKind variant by its wire name.
var projectMemoryUploadKindVariants = map[string]func(json.RawMessage) (ProjectMemoryUploadKind, error){
	"install_snapshot": relayVariant[ProjectMemoryUploadKindInstallSnapshot, ProjectMemoryUploadKind](true),
	"replace_tree":     relayVariant[ProjectMemoryUploadKindReplaceTree, ProjectMemoryUploadKind](true),
	"deliver":          relayRequiredVariant[ProjectMemoryUploadKindDeliver, ProjectMemoryUploadKind](),
	"deliver_delta":    relayRequiredVariant[ProjectMemoryUploadKindDeliverDelta, ProjectMemoryUploadKind](),
}

// UnmarshalProjectMemoryUploadKindJSON decodes the serde-tagged form of ProjectMemoryUploadKind.
func UnmarshalProjectMemoryUploadKindJSON(data []byte) (ProjectMemoryUploadKind, error) {
	return relayChecked(data, unmarshalProjectMemoryUploadKindJSON)
}

// unmarshalProjectMemoryUploadKindJSON is UnmarshalProjectMemoryUploadKindJSON for data known to be valid JSON.
func unmarshalProjectMemoryUploadKindJSON(data []byte) (ProjectMemoryUploadKind, error) {
	name, body, err := relaySplitAdjacent(data, "kind", "params", true)
	if err != nil {
		return nil, fmt.Errorf("decode ProjectMemoryUploadKind: %w", err)
	}
	decode, ok := projectMemoryUploadKindVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode ProjectMemoryUploadKind: unknown variant %q", name)
	}
	return decode(body)
}

// ProjectMemoryTransferResult is a result returned by protocol-59
// project-memory transfer actions.
//
//sumtype:decl
type ProjectMemoryTransferResult interface {
	jsonv2.MarshalerTo
	isProjectMemoryTransferResult()
}

type ProjectMemoryTransferResultInSync struct{}

func (ProjectMemoryTransferResultInSync) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultInSync.
func (v ProjectMemoryTransferResultInSync) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "action", "data", "in_sync", nil)
}

type ProjectMemoryTransferResultBusy struct{}

func (ProjectMemoryTransferResultBusy) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultBusy.
func (v ProjectMemoryTransferResultBusy) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "action", "data", "busy", nil)
}

type ProjectMemoryTransferResultSnapshotStarted struct {
	TransferID uint64 `json:"transfer_id"`
	TotalBytes uint64 `json:"total_bytes"`
}

func (ProjectMemoryTransferResultSnapshotStarted) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultSnapshotStarted.
func (v ProjectMemoryTransferResultSnapshotStarted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferResultSnapshotStarted
	return relayWriteAdjacent(enc, "action", "data", "snapshot_started", plain(v))
}

type ProjectMemoryTransferResultSnapshotPage struct {
	TransferID uint64 `json:"transfer_id"`
	Offset     uint64 `json:"offset"`
	NextOffset uint64 `json:"next_offset"`
	Complete   bool   `json:"complete"`
	Chunk      string `json:"chunk"`
}

func (ProjectMemoryTransferResultSnapshotPage) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultSnapshotPage.
func (v ProjectMemoryTransferResultSnapshotPage) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferResultSnapshotPage
	return relayWriteAdjacent(enc, "action", "data", "snapshot_page", plain(v))
}

type ProjectMemoryTransferResultUploadStarted struct {
	TransferID uint64 `json:"transfer_id"`
}

func (ProjectMemoryTransferResultUploadStarted) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultUploadStarted.
func (v ProjectMemoryTransferResultUploadStarted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferResultUploadStarted
	return relayWriteAdjacent(enc, "action", "data", "upload_started", plain(v))
}

type ProjectMemoryTransferResultUploadProgress struct {
	TransferID uint64 `json:"transfer_id"`
	NextOffset uint64 `json:"next_offset"`
}

func (ProjectMemoryTransferResultUploadProgress) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultUploadProgress.
func (v ProjectMemoryTransferResultUploadProgress) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferResultUploadProgress
	return relayWriteAdjacent(enc, "action", "data", "upload_progress", plain(v))
}

type ProjectMemoryTransferResultInstalled struct{}

func (ProjectMemoryTransferResultInstalled) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultInstalled.
func (v ProjectMemoryTransferResultInstalled) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "action", "data", "installed", nil)
}

type ProjectMemoryTransferResultReplaced struct {
	Outcome ReplicaReplaceOutcome `json:"outcome"`
}

func (ProjectMemoryTransferResultReplaced) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultReplaced.
func (v ProjectMemoryTransferResultReplaced) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferResultReplaced
	return relayWriteAdjacent(enc, "action", "data", "replaced", plain(v))
}

type ProjectMemoryTransferResultDelivered struct {
	Outcome ProjectMemoryDeliveryOutcome `json:"outcome"`
}

func (ProjectMemoryTransferResultDelivered) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultDelivered.
func (v ProjectMemoryTransferResultDelivered) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferResultDelivered
	return relayWriteAdjacent(enc, "action", "data", "delivered", plain(v))
}

type ProjectMemoryTransferResultAborted struct {
	TransferID uint64 `json:"transfer_id"`
}

func (ProjectMemoryTransferResultAborted) isProjectMemoryTransferResult() {}

// MarshalJSONTo writes the serde-tagged form of ProjectMemoryTransferResultAborted.
func (v ProjectMemoryTransferResultAborted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ProjectMemoryTransferResultAborted
	return relayWriteAdjacent(enc, "action", "data", "aborted", plain(v))
}

// projectMemoryTransferResultVariants decodes each ProjectMemoryTransferResult variant by its wire name.
var projectMemoryTransferResultVariants = map[string]func(json.RawMessage) (ProjectMemoryTransferResult, error){
	"in_sync":          relayVariant[ProjectMemoryTransferResultInSync, ProjectMemoryTransferResult](true),
	"busy":             relayVariant[ProjectMemoryTransferResultBusy, ProjectMemoryTransferResult](true),
	"snapshot_started": relayVariant[ProjectMemoryTransferResultSnapshotStarted, ProjectMemoryTransferResult](true),
	"snapshot_page":    relayVariant[ProjectMemoryTransferResultSnapshotPage, ProjectMemoryTransferResult](true),
	"upload_started":   relayVariant[ProjectMemoryTransferResultUploadStarted, ProjectMemoryTransferResult](true),
	"upload_progress":  relayVariant[ProjectMemoryTransferResultUploadProgress, ProjectMemoryTransferResult](true),
	"installed":        relayVariant[ProjectMemoryTransferResultInstalled, ProjectMemoryTransferResult](true),
	"replaced":         relayVariant[ProjectMemoryTransferResultReplaced, ProjectMemoryTransferResult](true),
	"delivered":        relayRequiredVariant[ProjectMemoryTransferResultDelivered, ProjectMemoryTransferResult](),
	"aborted":          relayVariant[ProjectMemoryTransferResultAborted, ProjectMemoryTransferResult](true),
}

// UnmarshalProjectMemoryTransferResultJSON decodes the serde-tagged form of ProjectMemoryTransferResult.
func UnmarshalProjectMemoryTransferResultJSON(data []byte) (ProjectMemoryTransferResult, error) {
	return relayChecked(data, unmarshalProjectMemoryTransferResultJSON)
}

// unmarshalProjectMemoryTransferResultJSON is UnmarshalProjectMemoryTransferResultJSON for data known to be valid JSON.
func unmarshalProjectMemoryTransferResultJSON(data []byte) (ProjectMemoryTransferResult, error) {
	name, body, err := relaySplitAdjacent(data, "action", "data", true)
	if err != nil {
		return nil, fmt.Errorf("decode ProjectMemoryTransferResult: %w", err)
	}
	decode, ok := projectMemoryTransferResultVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode ProjectMemoryTransferResult: unknown variant %q", name)
	}
	return decode(body)
}

// RelayRequest is a request on the new controller-to-relay boundary. ACP
// payloads remain ACP payloads; only durability and queue-control operations
// are Hel-specific.
//
//sumtype:decl
type RelayRequest interface {
	jsonv2.MarshalerTo
	isRelayRequest()
}

// RelayRequestRequestQuiesce is Rust's RelayRequest::RequestQuiesce.
// Protocol 107 for quota Move. Protocol 121 also checks idle Suspend
// consent under the same admission lock. Protocol 125 extends the worker
// activity check to Move. The persisted acceptance alone
// determines whether the checkout may be shared.
type RelayRequestRequestQuiesce struct {
	IdleFor     MovePurpose `json:"idle_for,omitempty"`
	IdleSuspend bool        `json:"idle_suspend,omitempty"`
	// Park: the session is about to be parked, so the caller stops the worker
	// itself. The worker leaves no suspend request, needs no checkout, and
	// also refuses over an unfinished tool request. A worker that accepted
	// never takes work again: it ends by itself when the connection that
	// asked ends first. Protocol RelayParkCommitProtocol.
	Park             bool        `json:"park,omitempty"`
	Operation        string      `json:"operation"`
	Checkout         string      `json:"checkout"`
	ChildSessions    []string    `json:"child_sessions"`
	BarrierCommandID string      `json:"barrier_command_id"`
	Expected         RelayCursor `json:"expected"`
}

func (RelayRequestRequestQuiesce) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestRequestQuiesce.
func (v RelayRequestRequestQuiesce) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestRequestQuiesce
	v.ChildSessions = relayNonNil(v.ChildSessions)
	return relayWriteAdjacent(enc, "method", "params", "request_quiesce", plain(v))
}

// RelayRequestPrepareSync asks the worker for the changes to its live sync
// files since what the daemon mirror already holds. Protocol 104.
type RelayRequestPrepareSync struct {
	Known        []KnownFile      `json:"known"`
	Repositories []SyncRepository `json:"repositories"`
	// ReportDirectories is Rust's Option<Vec<PathBuf>>: nil for none, which
	// is skipped on the wire. Protocol 105.
	ReportDirectories *[]string `json:"report_directories,omitempty"`
}

func (RelayRequestPrepareSync) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestPrepareSync.
func (v RelayRequestPrepareSync) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestPrepareSync
	v.Known = relayNonNil(v.Known)
	v.Repositories = relayNonNil(v.Repositories)
	if v.ReportDirectories != nil && *v.ReportDirectories == nil {
		empty := []string{}
		v.ReportDirectories = &empty
	}
	return relayWriteAdjacent(enc, "method", "params", "prepare_sync", plain(v))
}

// RelayRequestReadSyncRange reads bytes of a prepared sync file.
type RelayRequestReadSyncRange struct {
	PrepareID string `json:"prepare_id"`
	File      string `json:"file"`
	Offset    uint64 `json:"offset"`
	Len       uint64 `json:"len"`
}

func (RelayRequestReadSyncRange) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadSyncRange.
func (v RelayRequestReadSyncRange) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadSyncRange
	return relayWriteAdjacent(enc, "method", "params", "read_sync_range", plain(v))
}

// RelayRequestReleaseSync releases a prepared sync.
type RelayRequestReleaseSync struct {
	PrepareID string `json:"prepare_id"`
}

func (RelayRequestReleaseSync) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReleaseSync.
func (v RelayRequestReleaseSync) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReleaseSync
	return relayWriteAdjacent(enc, "method", "params", "release_sync", plain(v))
}

// RelayRequestSubmitPeerMailbox delivers a mailbox event from a colocated
// peer worker.
type RelayRequestSubmitPeerMailbox struct {
	CommandID      string       `json:"command_id"`
	Event          MailboxEvent `json:"event"`
	AfterEventKeys []string     `json:"after_event_keys,omitempty"`
}

func (RelayRequestSubmitPeerMailbox) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestSubmitPeerMailbox.
func (v RelayRequestSubmitPeerMailbox) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestSubmitPeerMailbox
	return relayWriteAdjacent(enc, "method", "params", "submit_peer_mailbox", plain(v))
}

// RelayRequestClaimSubagentRequests durably claims queued sub-agent
// requests before the daemon executes them.
type RelayRequestClaimSubagentRequests struct {
	RequestIDs []string `json:"request_ids"`
}

func (RelayRequestClaimSubagentRequests) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestClaimSubagentRequests.
func (v RelayRequestClaimSubagentRequests) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestClaimSubagentRequests
	v.RequestIDs = relayNonNil(v.RequestIDs)
	return relayWriteAdjacent(enc, "method", "params", "claim_subagent_requests", plain(v))
}

type RelayRequestHello struct {
	ControllerVersion string            `json:"controller_version"`
	Supported         RelayVersionRange `json:"supported"`
}

func (RelayRequestHello) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestHello.
func (v RelayRequestHello) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestHello
	return relayWriteAdjacent(enc, "method", "params", "hello", plain(v))
}

// RelayRequestAntigravityStop reports an Antigravity native Stop hook firing
// to the owning worker. Protocol 84.
type RelayRequestAntigravityStop struct {
	ConversationID    *string `json:"conversation_id,omitempty"`
	FullyIdle         *bool   `json:"fully_idle,omitempty"`
	TerminationReason *string `json:"termination_reason,omitempty"`
}

func (RelayRequestAntigravityStop) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestAntigravityStop.
func (v RelayRequestAntigravityStop) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestAntigravityStop
	return relayWriteAdjacent(enc, "method", "params", "antigravity_stop", plain(v))
}

type RelayRequestAttach struct {
	AfterOrdinal uint64 `json:"after_ordinal"`
	AfterDigest  string `json:"after_digest"`
	// The digest of the operational state the controller holds, from
	// RelayResponsePayloadAttached. Protocol 57.
	KnownStateDigest *string `json:"known_state_digest,omitempty"`
}

func (RelayRequestAttach) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestAttach.
func (v RelayRequestAttach) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestAttach
	return relayWriteAdjacent(enc, "method", "params", "attach", plain(v))
}

type RelayRequestAcknowledge struct {
	ThroughOrdinal uint64 `json:"through_ordinal"`
	ThroughDigest  string `json:"through_digest"`
}

func (RelayRequestAcknowledge) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestAcknowledge.
func (v RelayRequestAcknowledge) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestAcknowledge
	return relayWriteAdjacent(enc, "method", "params", "acknowledge", plain(v))
}

type RelayRequestSubmit struct {
	CommandID string       `json:"command_id"`
	Command   RelayCommand `json:"command"`
}

func (RelayRequestSubmit) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestSubmit.
func (v RelayRequestSubmit) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestSubmit
	return relayWriteAdjacent(enc, "method", "params", "submit", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayRequestSubmit) UnmarshalJSON(data []byte) error {
	type plain RelayRequestSubmit
	aux := struct {
		*plain
		Command json.RawMessage `json:"command"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Command) > 0 && string(aux.Command) != "null" {
		decoded, err := unmarshalRelayCommandJSON(aux.Command)
		if err != nil {
			return err
		}
		v.Command = decoded
	}
	return nil
}

// RelayRequestHoldInPlaceMoveDispatch atomically holds queue dispatch for a
// same-target in-place Move, bound to ExpectedStoreID, and returns the
// pending command IDs captured when the hold was taken. Idempotent by
// OperationID. Protocol 81.
type RelayRequestHoldInPlaceMoveDispatch struct {
	OperationID     string `json:"operation_id"`
	ExpectedStoreID string `json:"expected_store_id"`
}

func (RelayRequestHoldInPlaceMoveDispatch) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestHoldInPlaceMoveDispatch.
func (v RelayRequestHoldInPlaceMoveDispatch) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestHoldInPlaceMoveDispatch
	return relayWriteAdjacent(enc, "method", "params", "hold_in_place_move_dispatch", plain(v))
}

// RelayRequestDiscardHeldMoveCommands idempotently discards held pending
// commands for an active in-place Move hold matching OperationID and
// ExpectedStoreID. Protocol 81.
type RelayRequestDiscardHeldMoveCommands struct {
	OperationID     string   `json:"operation_id"`
	ExpectedStoreID string   `json:"expected_store_id"`
	CommandIDs      []string `json:"command_ids"`
}

func (RelayRequestDiscardHeldMoveCommands) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestDiscardHeldMoveCommands.
func (v RelayRequestDiscardHeldMoveCommands) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestDiscardHeldMoveCommands
	v.CommandIDs = relayNonNil(v.CommandIDs)
	return relayWriteAdjacent(enc, "method", "params", "discard_held_move_commands", plain(v))
}

// RelayRequestSubmitFront submits a continuation command to the head
// (index 0) of the pending queue while OperationID holds dispatch on
// ExpectedStoreID. Protocol 81.
type RelayRequestSubmitFront struct {
	OperationID     string       `json:"operation_id"`
	ExpectedStoreID string       `json:"expected_store_id"`
	CommandID       string       `json:"command_id"`
	Command         RelayCommand `json:"command"`
}

func (RelayRequestSubmitFront) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestSubmitFront.
func (v RelayRequestSubmitFront) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestSubmitFront
	return relayWriteAdjacent(enc, "method", "params", "submit_front", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayRequestSubmitFront) UnmarshalJSON(data []byte) error {
	type plain RelayRequestSubmitFront
	aux := struct {
		*plain
		Command json.RawMessage `json:"command"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Command) > 0 && string(aux.Command) != "null" {
		decoded, err := unmarshalRelayCommandJSON(aux.Command)
		if err != nil {
			return err
		}
		v.Command = decoded
	}
	return nil
}

// RelayRequestReleaseInPlaceMoveDispatch idempotently releases an in-place
// Move dispatch hold for OperationID on ExpectedStoreID and resumes queue
// promotion. Protocol 81.
type RelayRequestReleaseInPlaceMoveDispatch struct {
	// ExpectedHarnessRestarted, when set, is whether the requester saw the
	// harness restarted; the release is refused when the reload has since
	// moved on.
	ExpectedHarnessRestarted *bool  `json:"expected_harness_restarted,omitempty"`
	OperationID              string `json:"operation_id"`
	ExpectedStoreID          string `json:"expected_store_id"`
}

func (RelayRequestReleaseInPlaceMoveDispatch) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReleaseInPlaceMoveDispatch.
func (v RelayRequestReleaseInPlaceMoveDispatch) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReleaseInPlaceMoveDispatch
	return relayWriteAdjacent(enc, "method", "params", "release_in_place_move_dispatch", plain(v))
}

// RelayRequestRestartHarnessInPlace restarts only the harness bridge process
// under a new launch configuration without stopping the worker daemon or its
// non-harness processes. Protocol 81.
type RelayRequestRestartHarnessInPlace struct {
	OperationID     string             `json:"operation_id"`
	ExpectedStoreID string             `json:"expected_store_id"`
	LaunchConfig    WorkerLaunchConfig `json:"launch_config"`
	CandidateID     *string            `json:"candidate_id,omitempty"`
	// Empty for an acknowledged interruption or a legacy request.
	IdleFor MovePurpose `json:"idle_for,omitempty"`
	// LoginRecovery is the failed turn an expired-login Move carries. The
	// worker refuses the reload, in the decision that checks IdleFor, unless
	// it still owes that turn's authentication retry. Protocol 137.
	LoginRecovery *MoveLoginRecovery `json:"login_recovery,omitempty"`
}

func (RelayRequestRestartHarnessInPlace) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestRestartHarnessInPlace.
func (v RelayRequestRestartHarnessInPlace) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestRestartHarnessInPlace
	return relayWriteAdjacent(enc, "method", "params", "restart_harness_in_place", plain(v))
}

type RelayRequestCommandRetentionStatus struct{}

func (RelayRequestCommandRetentionStatus) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestCommandRetentionStatus.
func (v RelayRequestCommandRetentionStatus) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "command_retention_status", nil)
}

// Freeze a coherent current-state recovery cut on this connection.
type RelayRequestBeginLiveBaseline struct{}

func (RelayRequestBeginLiveBaseline) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestBeginLiveBaseline.
func (v RelayRequestBeginLiveBaseline) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "begin_live_baseline", nil)
}

type RelayRequestReadLiveBaselinePage struct {
	Offset uint64 `json:"offset"`
}

func (RelayRequestReadLiveBaselinePage) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadLiveBaselinePage.
func (v RelayRequestReadLiveBaselinePage) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadLiveBaselinePage
	return relayWriteAdjacent(enc, "method", "params", "read_live_baseline_page", plain(v))
}

type RelayRequestAbortLiveBaseline struct{}

func (RelayRequestAbortLiveBaseline) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestAbortLiveBaseline.
func (v RelayRequestAbortLiveBaseline) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "abort_live_baseline", nil)
}

type RelayRequestReadQueuedCommand struct {
	CommandID string `json:"command_id"`
}

func (RelayRequestReadQueuedCommand) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadQueuedCommand.
func (v RelayRequestReadQueuedCommand) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadQueuedCommand
	return relayWriteAdjacent(enc, "method", "params", "read_queued_command", plain(v))
}

// RelayRequestReadCheckpointMailbox asks for the mail the relay holds at the
// cut of a ready checkpoint barrier. Refused unless that barrier is ready at
// exactly Cut and nothing has been journaled since, so the answer describes
// the archived cut. Protocol 75.
type RelayRequestReadCheckpointMailbox struct {
	BarrierCommandID string      `json:"barrier_command_id"`
	Cut              RelayCursor `json:"cut"`
}

func (RelayRequestReadCheckpointMailbox) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadCheckpointMailbox.
func (v RelayRequestReadCheckpointMailbox) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadCheckpointMailbox
	return relayWriteAdjacent(enc, "method", "params", "read_checkpoint_mailbox", plain(v))
}

// RelayRequestReadCheckpointQuotaInput pages quota-interrupted input
// serialized as UTF-8 JSON at the checkpoint cut. Protocol 96; a controller
// at protocol 97 reads it, with the rest of the mailbox, through
// RelayRequestReadCheckpointMailboxPage.
type RelayRequestReadCheckpointQuotaInput struct {
	BarrierCommandID string      `json:"barrier_command_id"`
	Cut              RelayCursor `json:"cut"`
	Offset           uint64      `json:"offset"`
}

func (RelayRequestReadCheckpointQuotaInput) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadCheckpointQuotaInput.
func (v RelayRequestReadCheckpointQuotaInput) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadCheckpointQuotaInput
	return relayWriteAdjacent(enc, "method", "params", "read_checkpoint_quota_input", plain(v))
}

// RelayRequestReadCheckpointMailboxPage is one page of a
// CheckpointMailboxRead serialized as UTF-8 JSON: the whole mailbox at the
// cut of a ready checkpoint barrier and the prompts of the mailbox wakes
// queued there. The relay serializes the cut once and serves every page from
// that text. Refused unless that barrier is ready at exactly Cut and nothing
// has been journaled since. Protocol 97.
type RelayRequestReadCheckpointMailboxPage struct {
	BarrierCommandID string      `json:"barrier_command_id"`
	Cut              RelayCursor `json:"cut"`
	Offset           uint64      `json:"offset"`
}

func (RelayRequestReadCheckpointMailboxPage) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadCheckpointMailboxPage.
func (v RelayRequestReadCheckpointMailboxPage) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadCheckpointMailboxPage
	return relayWriteAdjacent(enc, "method", "params", "read_checkpoint_mailbox_page", plain(v))
}

// RelayRequestReadCheckpointNativeUse asks for the worker-owned
// native-session-use evidence at the cut of a ready checkpoint barrier.
// Refused unless that barrier is ready at exactly Cut and nothing has been
// journaled since. Protocol 80.
type RelayRequestReadCheckpointNativeUse struct {
	BarrierCommandID string      `json:"barrier_command_id"`
	Cut              RelayCursor `json:"cut"`
	// PendingContextOffset is the UTF-8 byte offset into pending context;
	// absent starts at zero. Each page uses the same barrier and cut.
	PendingContextOffset *uint64 `json:"pending_context_offset,omitempty"`
}

func (RelayRequestReadCheckpointNativeUse) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadCheckpointNativeUse.
func (v RelayRequestReadCheckpointNativeUse) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadCheckpointNativeUse
	return relayWriteAdjacent(enc, "method", "params", "read_checkpoint_native_use", plain(v))
}

type RelayRequestReadPendingElicitation struct {
	ElicitationID string `json:"elicitation_id"`
}

func (RelayRequestReadPendingElicitation) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadPendingElicitation.
func (v RelayRequestReadPendingElicitation) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadPendingElicitation
	return relayWriteAdjacent(enc, "method", "params", "read_pending_elicitation", plain(v))
}

// Register operation-owned retry receipts before submitting any of its commands.
type RelayRequestUpdateCommandRetention struct {
	OperationID *string `json:"operation_id"`
	// Sorted and unique (a Rust BTreeSet).
	CommandIds []string `json:"command_ids"`
	// Consume upgrade protection once; a late reconciliation cannot undo newer pins.
	ReconcileLegacy bool `json:"reconcile_legacy"`
}

func (RelayRequestUpdateCommandRetention) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestUpdateCommandRetention.
func (v RelayRequestUpdateCommandRetention) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestUpdateCommandRetention
	return relayWriteAdjacent(enc, "method", "params", "update_command_retention", plain(v))
}

type RelayRequestStatus struct{}

func (RelayRequestStatus) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestStatus.
func (v RelayRequestStatus) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "status", nil)
}

// Atomically lease pending mailbox events to a harness tool hook.
type RelayRequestDrainMailbox struct {
	HookEvent       string  `json:"hook_event"`
	ConversationID  *string `json:"conversation_id,omitempty"`
	InitialNumSteps *int64  `json:"initial_num_steps,omitempty"`
}

func (RelayRequestDrainMailbox) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestDrainMailbox.
func (v RelayRequestDrainMailbox) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestDrainMailbox
	return relayWriteAdjacent(enc, "method", "params", "drain_mailbox", plain(v))
}

// Confirm that a hook wrote and flushed the leased events to its output.
type RelayRequestAckMailbox struct {
	LeaseID string `json:"lease_id"`
}

func (RelayRequestAckMailbox) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestAckMailbox.
func (v RelayRequestAckMailbox) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestAckMailbox
	return relayWriteAdjacent(enc, "method", "params", "ack_mailbox", plain(v))
}

// Atomically admit a checkpoint barrier only when no work would be lost.
// Uses the existing barrier journal and connection-disconnect cleanup.
type RelayRequestReserveIdle struct {
	CommandID string `json:"command_id"`
	// Unrequested marks an automatic upgrade or a finished child's park
	// from RelaySessionTerminalProtocol on. A live terminal shell or a
	// pending utility wakeup or cron job blocks the reservation. Protocol
	// 136 adds an atomic process check unless the agent never ran. For
	// older workers the daemon can only observe managed children's reported
	// liveness. Top-level sessions take their first upgrade without a scan.
	Unrequested bool `json:"unrequested,omitempty"`
	// Park requests stricter idle parking rules regardless of Unrequested.
	// These include a process check since RelayIdleParkProtocol, even before
	// protocol 136. The worker answers each command ID only once.
	Park *IdleParkTerms `json:"park,omitempty"`
}

// IdleParkTerms is what an idle session must meet before it is parked without
// a word from its agent: before the agent is asked, and before a session that
// never had a turn is parked.
type IdleParkTerms struct {
	// MinIdleMs is how long the session must have been idle, measured by the
	// worker from the later of its own start and the end of its last work.
	MinIdleMs uint64 `json:"min_idle_ms"`
}

func (RelayRequestReserveIdle) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReserveIdle.
func (v RelayRequestReserveIdle) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReserveIdle
	return relayWriteAdjacent(enc, "method", "params", "reserve_idle", plain(v))
}

// RelayRequestReserveSuspendIdle is Rust's RelayRequest::ReserveSuspendIdle.
// Protocol 106.
type RelayRequestReserveSuspendIdle struct {
	CommandID string `json:"command_id"`
}

func (RelayRequestReserveSuspendIdle) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReserveSuspendIdle.
func (v RelayRequestReserveSuspendIdle) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReserveSuspendIdle
	return relayWriteAdjacent(enc, "method", "params", "reserve_suspend_idle", plain(v))
}

type RelayRequestAttachmentPresent struct {
	Reference AttachmentRef `json:"reference"`
}

func (RelayRequestAttachmentPresent) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestAttachmentPresent.
func (v RelayRequestAttachmentPresent) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestAttachmentPresent
	return relayWriteAdjacent(enc, "method", "params", "attachment_present", plain(v))
}

type RelayRequestInstallAttachment struct {
	Reference AttachmentRef `json:"reference"`
	Data      string        `json:"data"`
}

func (RelayRequestInstallAttachment) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestInstallAttachment.
func (v RelayRequestInstallAttachment) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestInstallAttachment
	return relayWriteAdjacent(enc, "method", "params", "install_attachment", plain(v))
}

type RelayRequestReadAttachment struct {
	Reference AttachmentRef `json:"reference"`
}

func (RelayRequestReadAttachment) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadAttachment.
func (v RelayRequestReadAttachment) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadAttachment
	return relayWriteAdjacent(enc, "method", "params", "read_attachment", plain(v))
}

type RelayRequestFileAttachmentPresent struct {
	Reference FileAttachmentRef `json:"reference"`
}

func (RelayRequestFileAttachmentPresent) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestFileAttachmentPresent.
func (v RelayRequestFileAttachmentPresent) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestFileAttachmentPresent
	return relayWriteAdjacent(enc, "method", "params", "file_attachment_present", plain(v))
}

type RelayRequestInstallFileAttachment struct {
	Reference FileAttachmentRef `json:"reference"`
	Data      string            `json:"data"`
}

func (RelayRequestInstallFileAttachment) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestInstallFileAttachment.
func (v RelayRequestInstallFileAttachment) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestInstallFileAttachment
	return relayWriteAdjacent(enc, "method", "params", "install_file_attachment", plain(v))
}

type RelayRequestReadFileAttachment struct {
	Reference FileAttachmentRef `json:"reference"`
}

func (RelayRequestReadFileAttachment) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadFileAttachment.
func (v RelayRequestReadFileAttachment) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadFileAttachment
	return relayWriteAdjacent(enc, "method", "params", "read_file_attachment", plain(v))
}

// Add hidden background context attached to the next real prompt.
// This mutates only the relay-private snapshot and is never projected as
// conversation history.
type RelayRequestInstallPromptContext struct {
	Text string `json:"text"`
}

func (RelayRequestInstallPromptContext) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestInstallPromptContext.
func (v RelayRequestInstallPromptContext) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestInstallPromptContext
	return relayWriteAdjacent(enc, "method", "params", "install_prompt_context", plain(v))
}

// Read the session-private memory replica and the baseline it was seeded
// from. Connection-only: memory content never enters the relay journal.
type RelayRequestProjectMemorySnapshot struct{}

func (RelayRequestProjectMemorySnapshot) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestProjectMemorySnapshot.
func (v RelayRequestProjectMemorySnapshot) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "project_memory_snapshot", nil)
}

// Install a controller-reconciled tree into both the replica and its
// baseline for the next three-way synchronization.
type RelayRequestInstallProjectMemorySnapshot struct {
	Snapshot ProjectMemoryWireTree `json:"snapshot"`
}

func (RelayRequestInstallProjectMemorySnapshot) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestInstallProjectMemorySnapshot.
func (v RelayRequestInstallProjectMemorySnapshot) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestInstallProjectMemorySnapshot
	return relayWriteAdjacent(enc, "method", "params", "install_project_memory_snapshot", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayRequestInstallProjectMemorySnapshot) UnmarshalJSON(data []byte) error {
	type plain RelayRequestInstallProjectMemorySnapshot
	aux := struct {
		*plain
		Snapshot json.RawMessage `json:"snapshot"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Snapshot) > 0 && string(aux.Snapshot) != "null" {
		decoded, err := unmarshalProjectMemoryWireTreeJSON(aux.Snapshot)
		if err != nil {
			return err
		}
		v.Snapshot = decoded
	}
	return nil
}

// Replace the complete session replica and baseline only if the replica
// still matches the tree the controller read.
type RelayRequestReplaceProjectMemoryTree struct {
	ExpectedReplica TreeVersion           `json:"expected_replica"`
	Tree            ProjectMemoryWireTree `json:"tree"`
}

func (RelayRequestReplaceProjectMemoryTree) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReplaceProjectMemoryTree.
func (v RelayRequestReplaceProjectMemoryTree) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReplaceProjectMemoryTree
	return relayWriteAdjacent(enc, "method", "params", "replace_project_memory_tree", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayRequestReplaceProjectMemoryTree) UnmarshalJSON(data []byte) error {
	type plain RelayRequestReplaceProjectMemoryTree
	aux := struct {
		*plain
		Tree json.RawMessage `json:"tree"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Tree) > 0 && string(aux.Tree) != "null" {
		decoded, err := unmarshalProjectMemoryWireTreeJSON(aux.Tree)
		if err != nil {
			return err
		}
		v.Tree = decoded
	}
	return nil
}

// Transfer a frozen project-memory snapshot or a compare-and-replace tree
// over bounded connection-only pages. Protocol 59.
type RelayRequestProjectMemoryTransfer struct {
	Action ProjectMemoryTransferAction `json:"action"`
}

func (RelayRequestProjectMemoryTransfer) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestProjectMemoryTransfer.
func (v RelayRequestProjectMemoryTransfer) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestProjectMemoryTransfer
	return relayWriteAdjacent(enc, "method", "params", "project_memory_transfer", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayRequestProjectMemoryTransfer) UnmarshalJSON(data []byte) error {
	type plain RelayRequestProjectMemoryTransfer
	aux := struct {
		*plain
		Action json.RawMessage `json:"action"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Action) > 0 && string(aux.Action) != "null" {
		decoded, err := unmarshalProjectMemoryTransferActionJSON(aux.Action)
		if err != nil {
			return err
		}
		v.Action = decoded
	}
	return nil
}

type RelayRequestWorkerLogReports struct {
	Acknowledge []string `json:"acknowledge"`
	After       string   `json:"after,omitempty"`
}

func (RelayRequestWorkerLogReports) isRelayRequest() {}
func (v RelayRequestWorkerLogReports) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestWorkerLogReports
	return relayWriteAdjacent(enc, "method", "params", "worker_log_reports", plain(v))
}

type RelayRequestCrashReports struct {
	Acknowledge []string `json:"acknowledge"`
	After       string   `json:"after,omitempty"`
}

func (RelayRequestCrashReports) isRelayRequest() {}
func (v RelayRequestCrashReports) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestCrashReports
	return relayWriteAdjacent(enc, "method", "params", "crash_reports", plain(v))
}

// Connection-only CPU measurement; never journaled.
type RelayRequestCpuUsage struct{}

func (RelayRequestCpuUsage) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestCpuUsage.
func (v RelayRequestCpuUsage) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "cpu_usage", nil)
}

// RelaySessionTerminalOperation is what a RelayRequestSessionTerminal asks
// of the session's terminal.
type RelaySessionTerminalOperation string

const (
	// RelaySessionTerminalEnsure answers the session's live shell, starting
	// one of the given size when there is none. The worker decides, so two
	// viewers cannot start two.
	RelaySessionTerminalEnsure RelaySessionTerminalOperation = "ensure"
	// RelaySessionTerminalRead answers output after an offset, waiting up to
	// RelayChangeWaitBound for some.
	RelaySessionTerminalRead RelaySessionTerminalOperation = "read"
	// RelaySessionTerminalWrite types Data into the shell.
	RelaySessionTerminalWrite RelaySessionTerminalOperation = "write"
	// RelaySessionTerminalResize tells the shell the viewer's window size.
	RelaySessionTerminalResize RelaySessionTerminalOperation = "resize"
	// RelaySessionTerminalClose ends the shell and forgets it.
	RelaySessionTerminalClose RelaySessionTerminalOperation = "close"
)

// RelayRequestSessionTerminal is one operation on the session terminal: the
// shell a person holds open in the session's working directory. The worker
// owns the shell and the tail of its output, so both outlive the daemon; a
// daemon only relays between a viewer and this request. Connection-only and
// never journaled: nothing a terminal carries belongs in the transcript.
//
// One request type carries every operation because they share one handler
// and one admission class. Fields an operation does not use are zero.
type RelayRequestSessionTerminal struct {
	Operation RelaySessionTerminalOperation `json:"operation"`
	// TerminalID names the shell; empty for ensure.
	TerminalID string `json:"terminal_id"`
	// Cols and Rows are the viewer's window, for ensure and resize.
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
	// After is the offset of the first output byte the reader lacks.
	After uint64 `json:"after"`
	// Data is base64 of the bytes a write types.
	Data string `json:"data"`
	// InputAttachment names the viewer document that sent a write, and
	// InputSequence is that document's input number. A retried write keeps
	// the pair so the worker can drop a duplicate after a lost response.
	// Both are absent from controllers before RelaySessionTerminalInputProtocol.
	InputAttachment string `json:"input_attachment,omitempty"`
	InputSequence   uint64 `json:"input_sequence,omitempty"`
}

func (RelayRequestSessionTerminal) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestSessionTerminal.
func (v RelayRequestSessionTerminal) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestSessionTerminal
	return relayWriteAdjacent(enc, "method", "params", "session_terminal", plain(v))
}

// Report non-secret metadata for this session's harness credentials.
// The runtime handles credential requests on the connection and never
// passes them through the durable relay.
type RelayRequestCredentialState struct{}

func (RelayRequestCredentialState) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestCredentialState.
func (v RelayRequestCredentialState) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "credential_state", nil)
}

// Read this session's harness credential file as base64. The payload is
// connection-only and must never enter relay state or observations.
type RelayRequestReadCredentials struct{}

func (RelayRequestReadCredentials) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadCredentials.
func (v RelayRequestReadCredentials) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "read_credentials", nil)
}

type RelayRequestReadRetiredLogins struct {
	After *string `json:"after,omitempty"`
}

func (RelayRequestReadRetiredLogins) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReadRetiredLogins.
func (v RelayRequestReadRetiredLogins) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReadRetiredLogins
	return relayWriteAdjacent(enc, "method", "params", "read_retired_logins", plain(v))
}

type RelayRequestAckRetiredLogin struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}

func (RelayRequestAckRetiredLogin) isRelayRequest() {}

// UnmarshalJSON refuses a null or missing id or fingerprint, as serde does,
// and reads only exactly named keys.
func (v *RelayRequestAckRetiredLogin) UnmarshalJSON(data []byte) error {
	members, err := serdeStructMembers(data, "AckRetiredLogin")
	if err != nil {
		return err
	}
	var request RelayRequestAckRetiredLogin
	if err := serdeStructMember(members, "id", &request.ID, true); err != nil {
		return err
	}
	if err := serdeStructMember(members, "fingerprint", &request.Fingerprint, true); err != nil {
		return err
	}
	*v = request
	return nil
}

// MarshalJSONTo writes the serde-tagged form of RelayRequestAckRetiredLogin.
func (v RelayRequestAckRetiredLogin) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestAckRetiredLogin
	return relayWriteAdjacent(enc, "method", "params", "ack_retired_login", plain(v))
}

// RelayRequestRetireFinishedKeys tells a parent worker that the daemon has
// settled these child finish reports: it holds the parent's acceptance of
// each exact key and will not deliver it again, so the worker can release
// the pinned delivered keys into its rolling window. The worker releases only
// keys it currently pins; a repeat
// changes nothing.
type RelayRequestListPinnedFinishedKeys struct {
	AfterKey string `json:"after_key"`
}

func (RelayRequestListPinnedFinishedKeys) isRelayRequest() {}
func (v *RelayRequestListPinnedFinishedKeys) UnmarshalJSON(data []byte) error {
	members, err := serdeStructMembers(data, "ListPinnedFinishedKeys")
	if err != nil {
		return err
	}
	var request RelayRequestListPinnedFinishedKeys
	if err := serdeStructMember(members, "after_key", &request.AfterKey, true); err != nil {
		return err
	}
	*v = request
	return nil
}
func (v RelayRequestListPinnedFinishedKeys) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestListPinnedFinishedKeys
	return relayWriteAdjacent(enc, "method", "params", "list_pinned_finished_keys", plain(v))
}

type RelayRequestRetireFinishedKeys struct {
	Pins []FinishedKeyPin `json:"pins"`
}

func (RelayRequestRetireFinishedKeys) isRelayRequest() {}

func (v *RelayRequestRetireFinishedKeys) UnmarshalJSON(data []byte) error {
	members, err := serdeStructMembers(data, "RetireFinishedKeys")
	if err != nil {
		return err
	}
	var request RelayRequestRetireFinishedKeys
	if err := serdeStructMember(members, "pins", &request.Pins, true); err != nil {
		return err
	}
	*v = request
	return nil
}

func (v RelayRequestRetireFinishedKeys) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestRetireFinishedKeys
	value := plain(v)
	value.Pins = relayNonNil(value.Pins)
	return relayWriteAdjacent(enc, "method", "params", "retire_finished_keys", value)
}

// Install a base64-encoded credential file into this session's harness
// home. The destination path is fixed by the worker launch config.
type RelayRequestInstallCredentials struct {
	Data string `json:"data"`
}

func (RelayRequestInstallCredentials) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestInstallCredentials.
func (v RelayRequestInstallCredentials) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestInstallCredentials
	return relayWriteAdjacent(enc, "method", "params", "install_credentials", plain(v))
}

// Report non-secret metadata for this session's synced skills trees.
// Handled on the connection like credential requests; the durable relay
// never sees them.
type RelayRequestSkillsState struct{}

func (RelayRequestSkillsState) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestSkillsState.
func (v RelayRequestSkillsState) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "skills_state", nil)
}

// Replace this session's synced skills trees with a base64-encoded
// skills archive. The destination directories are fixed by the
// worker launch config and the harness skills whitelist.
type RelayRequestInstallSkills struct {
	Data string `json:"data"`
}

func (RelayRequestInstallSkills) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestInstallSkills.
func (v RelayRequestInstallSkills) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestInstallSkills
	return relayWriteAdjacent(enc, "method", "params", "install_skills", plain(v))
}

// Report whether this worker has a synchronized GitHub CLI token and its
// non-secret fingerprint. This request is connection-only.
type RelayRequestGithubTokenState struct{}

func (RelayRequestGithubTokenState) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestGithubTokenState.
func (v RelayRequestGithubTokenState) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "github_token_state", nil)
}

// Install the controller's current GitHub CLI token into worker-private
// runtime storage. The token never enters durable relay state.
type RelayRequestInstallGithubToken struct {
	Data string `json:"data"`
}

func (RelayRequestInstallGithubToken) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestInstallGithubToken.
func (v RelayRequestInstallGithubToken) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestInstallGithubToken
	return relayWriteAdjacent(enc, "method", "params", "install_github_token", plain(v))
}

// Remove the worker's synchronized GitHub CLI token.
type RelayRequestRemoveGithubToken struct{}

func (RelayRequestRemoveGithubToken) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestRemoveGithubToken.
func (v RelayRequestRemoveGithubToken) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "remove_github_token", nil)
}

// AWS credentials stay on the control connection, outside the journal.
type RelayRequestAwsCredentialsState struct{}

func (RelayRequestAwsCredentialsState) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestAwsCredentialsState.
func (v RelayRequestAwsCredentialsState) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "aws_credentials_state", nil)
}

type RelayRequestInstallAwsCredentials struct {
	Data string `json:"data"`
	// Which role and session Mjolnir issued these credentials for, kept
	// beside the secret. Sent only to workers at protocol 55 or later.
	Scope *AwsCredentialScope `json:"scope,omitempty"`
}

func (RelayRequestInstallAwsCredentials) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestInstallAwsCredentials.
func (v RelayRequestInstallAwsCredentials) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestInstallAwsCredentials
	return relayWriteAdjacent(enc, "method", "params", "install_aws_credentials", plain(v))
}

// Delete the session's AWS credentials.
type RelayRequestRemoveAwsCredentials struct{}

func (RelayRequestRemoveAwsCredentials) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestRemoveAwsCredentials.
func (v RelayRequestRemoveAwsCredentials) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "remove_aws_credentials", nil)
}

// The scope recorded beside the session's AWS credentials, if any, and
// the AWS profile the session was staged with.
type RelayRequestAwsCredentialsScope struct{}

func (RelayRequestAwsCredentialsScope) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestAwsCredentialsScope.
func (v RelayRequestAwsCredentialsScope) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "aws_credentials_scope", nil)
}

// The host's slopcop login, like the GitHub token, stays on the control
// connection, outside the journal.
type RelayRequestSlopcopLoginState struct{}

func (RelayRequestSlopcopLoginState) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestSlopcopLoginState.
func (v RelayRequestSlopcopLoginState) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "slopcop_login_state", nil)
}

type RelayRequestInstallSlopcopLogin struct {
	Data string `json:"data"`
}

func (RelayRequestInstallSlopcopLogin) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestInstallSlopcopLogin.
func (v RelayRequestInstallSlopcopLogin) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestInstallSlopcopLogin
	return relayWriteAdjacent(enc, "method", "params", "install_slopcop_login", plain(v))
}

type RelayRequestRemoveSlopcopLogin struct{}

func (RelayRequestRemoveSlopcopLogin) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestRemoveSlopcopLogin.
func (v RelayRequestRemoveSlopcopLogin) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "remove_slopcop_login", nil)
}

// Resolve one in-flight form. Only its rendered, masked reply is journaled.
type RelayRequestRespondElicitation struct {
	ElicitationID string              `json:"elicitation_id"`
	Response      ElicitationResponse `json:"response"`
}

func (RelayRequestRespondElicitation) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestRespondElicitation.
func (v RelayRequestRespondElicitation) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestRespondElicitation
	return relayWriteAdjacent(enc, "method", "params", "respond_elicitation", plain(v))
}

// StopBackgroundTaskIfIdle conditions a stop on the relay's own idle state.
type StopBackgroundTaskIfIdle struct {
	// ExpectedCompletedOrdinal identifies the turn the caller judged. The
	// worker refuses if it accepted a prompt or started a turn since then.
	ExpectedCompletedOrdinal uint64 `json:"expected_completed_ordinal"`
	RequireUnneeded          bool   `json:"require_unneeded,omitempty"`
}

// Stop one task from the current process-local background-work level.
// The opaque id must come from RelayOperationalState.BackgroundCommands.
type RelayRequestStopBackgroundTask struct {
	IfIdle           *StopBackgroundTaskIfIdle `json:"if_idle,omitempty"`
	BackgroundTaskID string                    `json:"background_task_id"`
}

func (RelayRequestStopBackgroundTask) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestStopBackgroundTask.
func (v RelayRequestStopBackgroundTask) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestStopBackgroundTask
	return relayWriteAdjacent(enc, "method", "params", "stop_background_task", plain(v))
}

// Fetch controller work queued by the parent session's private MCP
// socket. Connection-only: request payloads do not enter chat history.
type RelayRequestSubagentRequests struct{}

func (RelayRequestSubagentRequests) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestSubagentRequests.
func (v RelayRequestSubagentRequests) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "subagent_requests", nil)
}

// Acknowledge the previous page and fetch bounded changes on this connection.
type RelayRequestPollSubagentQueue struct {
	Acknowledged *uint64 `json:"acknowledged"`
}

func (RelayRequestPollSubagentQueue) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestPollSubagentQueue.
func (v RelayRequestPollSubagentQueue) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestPollSubagentQueue
	return relayWriteAdjacent(enc, "method", "params", "poll_subagent_queue", plain(v))
}

// Answer once the worker's latest event ordinal or operational state
// digest differs from these, or this connection's sub-agent queue has
// changes it has not polled, or after RelayChangeWaitBound with
// none of them. Connection-only. Protocol 58.
type RelayRequestWaitForChange struct {
	AfterOrdinal uint64  `json:"after_ordinal"`
	StateDigest  *string `json:"state_digest"`
}

func (RelayRequestWaitForChange) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestWaitForChange.
func (v RelayRequestWaitForChange) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestWaitForChange
	return relayWriteAdjacent(enc, "method", "params", "wait_for_change", plain(v))
}

// Connection-only operator-away control; never journaled as a command.
type RelayRequestSetOperatorAway struct {
	Away     bool   `json:"away"`
	Revision uint64 `json:"revision"`
}

func (RelayRequestSetOperatorAway) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestSetOperatorAway.
func (v RelayRequestSetOperatorAway) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestSetOperatorAway
	return relayWriteAdjacent(enc, "method", "params", "set_operator_away", plain(v))
}

// Open or close worker-owned admission for requests that change child
// state. Closing is serialized with the private MCP queue's enqueue lock.
type RelayRequestSetSubagentAdmission struct {
	Open bool `json:"open"`
}

func (RelayRequestSetSubagentAdmission) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestSetSubagentAdmission.
func (v RelayRequestSetSubagentAdmission) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestSetSubagentAdmission
	return relayWriteAdjacent(enc, "method", "params", "set_subagent_admission", plain(v))
}

// Connection-only history queries; never part of the durable transcript.
type RelayRequestHistoryQuery struct {
	Query HistoryQuery `json:"query"`
}

func (RelayRequestHistoryQuery) isRelayRequest() {}

// UnmarshalJSON reads the variant's fields; Query is a sealed interface
// decoded by DecodeHistoryQuery.
func (v *RelayRequestHistoryQuery) UnmarshalJSON(data []byte) error {
	var wire struct {
		Query json.RawMessage `json:"query"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Query == nil {
		return fmt.Errorf("missing field `query`")
	}
	query, err := DecodeHistoryQuery(wire.Query)
	if err != nil {
		return err
	}
	v.Query = query
	return nil
}

// MarshalJSONTo writes the serde-tagged form of RelayRequestHistoryQuery.
func (v RelayRequestHistoryQuery) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestHistoryQuery
	return relayWriteAdjacent(enc, "method", "params", "history_query", plain(v))
}

type RelayRequestHistoryRequests struct{}

func (RelayRequestHistoryRequests) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestHistoryRequests.
func (v RelayRequestHistoryRequests) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "history_requests", nil)
}

type RelayRequestCompleteHistoryRequest struct {
	Result HistoryResult `json:"result"`
}

func (RelayRequestCompleteHistoryRequest) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestCompleteHistoryRequest.
func (v RelayRequestCompleteHistoryRequest) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestCompleteHistoryRequest
	return relayWriteAdjacent(enc, "method", "params", "complete_history_request", plain(v))
}

// RelayRequestGuardianRequests asks for the guardian reviews queued on this
// connection. Protocol 82.
type RelayRequestGuardianRequests struct{}

func (RelayRequestGuardianRequests) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestGuardianRequests.
func (v RelayRequestGuardianRequests) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "method", "params", "guardian_requests", nil)
}

// RelayRequestCompleteGuardianRequest answers one guardian review.
// Protocol 82.
type RelayRequestCompleteGuardianRequest struct {
	Result GuardianReviewResult `json:"result"`
}

func (RelayRequestCompleteGuardianRequest) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestCompleteGuardianRequest.
func (v RelayRequestCompleteGuardianRequest) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestCompleteGuardianRequest
	return relayWriteAdjacent(enc, "method", "params", "complete_guardian_request", plain(v))
}

// Acknowledge a completed MCP request and cache its bounded answer for
// subsequent tool calls and restart recovery.
type RelayRequestCompleteSubagentRequest struct {
	Result SubagentToolResult `json:"result"`
}

func (RelayRequestCompleteSubagentRequest) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestCompleteSubagentRequest.
func (v RelayRequestCompleteSubagentRequest) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestCompleteSubagentRequest
	return relayWriteAdjacent(enc, "method", "params", "complete_subagent_request", plain(v))
}

// Capture repository changes or advance their review baseline.
type RelayRequestReviewer struct {
	// Legacy routing field retained for older workers; capture uses no role.
	Role    *string         `json:"role,omitempty"`
	Request ReviewerRequest `json:"request"`
}

func (RelayRequestReviewer) isRelayRequest() {}

// MarshalJSONTo writes the serde-tagged form of RelayRequestReviewer.
func (v RelayRequestReviewer) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestReviewer
	return relayWriteAdjacent(enc, "method", "params", "reviewer", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayRequestReviewer) UnmarshalJSON(data []byte) error {
	type plain RelayRequestReviewer
	aux := struct {
		*plain
		Request json.RawMessage `json:"request"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Request) > 0 && string(aux.Request) != "null" {
		decoded, err := unmarshalReviewerRequestJSON(aux.Request)
		if err != nil {
			return err
		}
		v.Request = decoded
	}
	return nil
}

// relayRequestVariants decodes each RelayRequest variant by its wire name.
var relayRequestVariants = map[string]func(json.RawMessage) (RelayRequest, error){
	"request_quiesce":                 relayContentVariant[RelayRequestRequestQuiesce, RelayRequest]("params", true),
	"keep_s3_scan":                    relayContentVariant[RelayRequestKeepS3Scan, RelayRequest]("params", true),
	"keep_s3_upload":                  relayContentVariant[RelayRequestKeepS3Upload, RelayRequest]("params", true),
	"prepare_sync":                    relayContentVariant[RelayRequestPrepareSync, RelayRequest]("params", true),
	"read_sync_range":                 relayContentVariant[RelayRequestReadSyncRange, RelayRequest]("params", true),
	"release_sync":                    relayContentVariant[RelayRequestReleaseSync, RelayRequest]("params", true),
	"submit_peer_mailbox":             relayContentVariant[RelayRequestSubmitPeerMailbox, RelayRequest]("params", true),
	"claim_subagent_requests":         relayContentVariant[RelayRequestClaimSubagentRequests, RelayRequest]("params", true),
	"hello":                           relayRequiredVariant[RelayRequestHello, RelayRequest](),
	"antigravity_stop":                relayRequiredVariant[RelayRequestAntigravityStop, RelayRequest](),
	"attach":                          relayRequiredVariant[RelayRequestAttach, RelayRequest](),
	"acknowledge":                     relayRequiredVariant[RelayRequestAcknowledge, RelayRequest](),
	"submit":                          relayRequiredVariant[RelayRequestSubmit, RelayRequest](),
	"hold_in_place_move_dispatch":     relayRequiredVariant[RelayRequestHoldInPlaceMoveDispatch, RelayRequest](),
	"discard_held_move_commands":      relayRequiredVariant[RelayRequestDiscardHeldMoveCommands, RelayRequest](),
	"submit_front":                    relayRequiredVariant[RelayRequestSubmitFront, RelayRequest](),
	"release_in_place_move_dispatch":  relayRequiredVariant[RelayRequestReleaseInPlaceMoveDispatch, RelayRequest](),
	"restart_harness_in_place":        relayRequiredVariant[RelayRequestRestartHarnessInPlace, RelayRequest](),
	"read_checkpoint_native_use":      relayRequiredVariant[RelayRequestReadCheckpointNativeUse, RelayRequest](),
	"guardian_requests":               relayRequiredVariant[RelayRequestGuardianRequests, RelayRequest](),
	"complete_guardian_request":       relayRequiredVariant[RelayRequestCompleteGuardianRequest, RelayRequest](),
	"command_retention_status":        relayRequiredVariant[RelayRequestCommandRetentionStatus, RelayRequest](),
	"begin_live_baseline":             relayRequiredVariant[RelayRequestBeginLiveBaseline, RelayRequest](),
	"read_live_baseline_page":         relayRequiredVariant[RelayRequestReadLiveBaselinePage, RelayRequest](),
	"abort_live_baseline":             relayRequiredVariant[RelayRequestAbortLiveBaseline, RelayRequest](),
	"read_queued_command":             relayRequiredVariant[RelayRequestReadQueuedCommand, RelayRequest](),
	"read_pending_elicitation":        relayRequiredVariant[RelayRequestReadPendingElicitation, RelayRequest](),
	"read_checkpoint_mailbox":         relayRequiredVariant[RelayRequestReadCheckpointMailbox, RelayRequest](),
	"read_checkpoint_quota_input":     relayRequiredVariant[RelayRequestReadCheckpointQuotaInput, RelayRequest](),
	"read_checkpoint_mailbox_page":    relayRequiredVariant[RelayRequestReadCheckpointMailboxPage, RelayRequest](),
	"update_command_retention":        relayRequiredVariant[RelayRequestUpdateCommandRetention, RelayRequest](),
	"status":                          relayRequiredVariant[RelayRequestStatus, RelayRequest](),
	"drain_mailbox":                   relayRequiredVariant[RelayRequestDrainMailbox, RelayRequest](),
	"ack_mailbox":                     relayRequiredVariant[RelayRequestAckMailbox, RelayRequest](),
	"reserve_idle":                    relayRequiredVariant[RelayRequestReserveIdle, RelayRequest](),
	"reserve_suspend_idle":            relayRequiredVariant[RelayRequestReserveSuspendIdle, RelayRequest](),
	"attachment_present":              relayRequiredVariant[RelayRequestAttachmentPresent, RelayRequest](),
	"install_attachment":              relayRequiredVariant[RelayRequestInstallAttachment, RelayRequest](),
	"read_attachment":                 relayRequiredVariant[RelayRequestReadAttachment, RelayRequest](),
	"file_attachment_present":         relayRequiredVariant[RelayRequestFileAttachmentPresent, RelayRequest](),
	"install_file_attachment":         relayRequiredVariant[RelayRequestInstallFileAttachment, RelayRequest](),
	"read_file_attachment":            relayRequiredVariant[RelayRequestReadFileAttachment, RelayRequest](),
	"install_prompt_context":          relayRequiredVariant[RelayRequestInstallPromptContext, RelayRequest](),
	"project_memory_snapshot":         relayRequiredVariant[RelayRequestProjectMemorySnapshot, RelayRequest](),
	"install_project_memory_snapshot": relayRequiredVariant[RelayRequestInstallProjectMemorySnapshot, RelayRequest](),
	"replace_project_memory_tree":     relayRequiredVariant[RelayRequestReplaceProjectMemoryTree, RelayRequest](),
	"project_memory_transfer":         relayRequiredVariant[RelayRequestProjectMemoryTransfer, RelayRequest](),
	"worker_log_reports":              relayRequiredVariant[RelayRequestWorkerLogReports, RelayRequest](),
	"crash_reports":                   relayRequiredVariant[RelayRequestCrashReports, RelayRequest](),
	"cpu_usage":                       relayRequiredVariant[RelayRequestCpuUsage, RelayRequest](),
	"session_terminal":                relayRequiredVariant[RelayRequestSessionTerminal, RelayRequest](),
	"credential_state":                relayRequiredVariant[RelayRequestCredentialState, RelayRequest](),
	"read_credentials":                relayRequiredVariant[RelayRequestReadCredentials, RelayRequest](),
	"read_retired_logins":             relayRequiredVariant[RelayRequestReadRetiredLogins, RelayRequest](),
	"ack_retired_login":               relayRequiredVariant[RelayRequestAckRetiredLogin, RelayRequest](),
	"retire_finished_keys":            relayRequiredVariant[RelayRequestRetireFinishedKeys, RelayRequest](),
	"list_pinned_finished_keys":       relayRequiredVariant[RelayRequestListPinnedFinishedKeys, RelayRequest](),
	"install_credentials":             relayRequiredVariant[RelayRequestInstallCredentials, RelayRequest](),
	"skills_state":                    relayRequiredVariant[RelayRequestSkillsState, RelayRequest](),
	"install_skills":                  relayRequiredVariant[RelayRequestInstallSkills, RelayRequest](),
	"github_token_state":              relayRequiredVariant[RelayRequestGithubTokenState, RelayRequest](),
	"install_github_token":            relayRequiredVariant[RelayRequestInstallGithubToken, RelayRequest](),
	"remove_github_token":             relayRequiredVariant[RelayRequestRemoveGithubToken, RelayRequest](),
	"aws_credentials_state":           relayRequiredVariant[RelayRequestAwsCredentialsState, RelayRequest](),
	"install_aws_credentials":         relayRequiredVariant[RelayRequestInstallAwsCredentials, RelayRequest](),
	"remove_aws_credentials":          relayRequiredVariant[RelayRequestRemoveAwsCredentials, RelayRequest](),
	"aws_credentials_scope":           relayRequiredVariant[RelayRequestAwsCredentialsScope, RelayRequest](),
	"slopcop_login_state":             relayRequiredVariant[RelayRequestSlopcopLoginState, RelayRequest](),
	"install_slopcop_login":           relayRequiredVariant[RelayRequestInstallSlopcopLogin, RelayRequest](),
	"remove_slopcop_login":            relayRequiredVariant[RelayRequestRemoveSlopcopLogin, RelayRequest](),
	"respond_elicitation":             relayRequiredVariant[RelayRequestRespondElicitation, RelayRequest](),
	"stop_background_task":            relayRequiredVariant[RelayRequestStopBackgroundTask, RelayRequest](),
	"subagent_requests":               relayRequiredVariant[RelayRequestSubagentRequests, RelayRequest](),
	"poll_subagent_queue":             relayRequiredVariant[RelayRequestPollSubagentQueue, RelayRequest](),
	"wait_for_change":                 relayRequiredVariant[RelayRequestWaitForChange, RelayRequest](),
	"set_operator_away":               relayRequiredVariant[RelayRequestSetOperatorAway, RelayRequest](),
	"set_subagent_admission":          relayRequiredVariant[RelayRequestSetSubagentAdmission, RelayRequest](),
	"history_query":                   relayRequiredVariant[RelayRequestHistoryQuery, RelayRequest](),
	"history_requests":                relayRequiredVariant[RelayRequestHistoryRequests, RelayRequest](),
	"complete_history_request":        relayRequiredVariant[RelayRequestCompleteHistoryRequest, RelayRequest](),
	"complete_subagent_request":       relayRequiredVariant[RelayRequestCompleteSubagentRequest, RelayRequest](),
	"reviewer":                        relayRequiredVariant[RelayRequestReviewer, RelayRequest](),
}

// UnmarshalRelayRequestJSON decodes the serde-tagged form of RelayRequest.
func UnmarshalRelayRequestJSON(data []byte) (RelayRequest, error) {
	return relayChecked(data, unmarshalRelayRequestJSON)
}

// unmarshalRelayRequestJSON is UnmarshalRelayRequestJSON for data known to be valid JSON.
func unmarshalRelayRequestJSON(data []byte) (RelayRequest, error) {
	name, body, err := relaySplitAdjacent(data, "method", "params", true)
	if err != nil {
		return nil, fmt.Errorf("decode RelayRequest: %w", err)
	}
	decode, ok := relayRequestVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode RelayRequest: unknown variant %q", name)
	}
	return decode(body)
}

// ReviewerRequest is a worker-owned repository operation used by the review host.
//
//sumtype:decl
type ReviewerRequest interface {
	jsonv2.MarshalerTo
	isReviewerRequest()
}

// Capture committed changes since the push review base. Scope and
// Baselines remain on the wire for older workers.
type ReviewerRequestCaptureDelta struct {
	Repositories *[]string         `json:"repositories,omitempty"`
	Scope        CaptureScope      `json:"scope"`
	Baselines    map[string]string `json:"baselines"`
	DefaultBase  bool              `json:"default_base,omitempty"`
	// ChainHeads is the commit each tracked review chain last reported at
	// HEAD. The worker checks whether it has landed on the remote default
	// branch. Absent from controllers that predate it.
	ChainHeads map[string]string `json:"chain_heads,omitempty"`
}

func (ReviewerRequestCaptureDelta) isReviewerRequest() {}

// MarshalJSONTo writes the serde-tagged form of ReviewerRequestCaptureDelta.
func (v ReviewerRequestCaptureDelta) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ReviewerRequestCaptureDelta
	return relayWriteAdjacent(enc, "action", "params", "capture_delta", plain(v))
}

// UnmarshalJSON applies serde's `#[serde(default)]` to a missing scope, which
// older turn captures leave out.
func (v *ReviewerRequestCaptureDelta) UnmarshalJSON(data []byte) error {
	type plain ReviewerRequestCaptureDelta
	decoded := plain{Scope: CaptureScopePushableCommits}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*v = ReviewerRequestCaptureDelta(decoded)
	return nil
}

// Record Trees, the current_tree ids of a reviewed capture, as the new
// review baselines, pinning each so a later git gc cannot collect it.
type ReviewerRequestRecordReviewed struct {
	Trees   map[string][2]string `json:"trees"`
	Stacked map[string]string    `json:"stacked,omitempty"`
}

func (ReviewerRequestRecordReviewed) isReviewerRequest() {}

// MarshalJSONTo writes the serde-tagged form of ReviewerRequestRecordReviewed.
func (v ReviewerRequestRecordReviewed) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ReviewerRequestRecordReviewed
	return relayWriteAdjacent(enc, "action", "params", "record_reviewed", plain(v))
}

// Record Trees as overridden: a push of that tree is allowed, but unlike
// RecordReviewed it does not become the base of the next push review.
type ReviewerRequestRecordOverridden struct {
	Trees   map[string][2]string `json:"trees"`
	Stacked map[string]string    `json:"stacked,omitempty"`
}

func (ReviewerRequestRecordOverridden) isReviewerRequest() {}

// MarshalJSONTo writes the serde-tagged form of ReviewerRequestRecordOverridden.
func (v ReviewerRequestRecordOverridden) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ReviewerRequestRecordOverridden
	return relayWriteAdjacent(enc, "action", "params", "record_overridden", plain(v))
}

// Make Commit the base of the next push review of one repository. The
// worker resolves Path like a scoped capture (the working directory when
// absent) and Commit as any revision, and refuses unless the commit's
// tree was recorded as reviewed or overridden.
type ReviewerRequestSetReviewBase struct {
	Path   *string `json:"path,omitempty"`
	Commit string  `json:"commit"`
}

func (ReviewerRequestSetReviewBase) isReviewerRequest() {}

// MarshalJSONTo writes the serde-tagged form of ReviewerRequestSetReviewBase.
func (v ReviewerRequestSetReviewBase) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ReviewerRequestSetReviewBase
	return relayWriteAdjacent(enc, "action", "params", "set_review_base", plain(v))
}

// ReviewerRequestResolveRepositories names the repository root each of
// Paths selects, as a scoped capture resolves them (a relative path is read
// against the working directory), and changes nothing: no ref is written and
// no capture is taken.
type ReviewerRequestResolveRepositories struct {
	Paths []string `json:"paths"`
}

func (ReviewerRequestResolveRepositories) isReviewerRequest() {}

// MarshalJSONTo writes the serde-tagged form of ReviewerRequestResolveRepositories.
func (v ReviewerRequestResolveRepositories) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain ReviewerRequestResolveRepositories
	v.Paths = relayNonNil(v.Paths)
	return relayWriteAdjacent(enc, "action", "params", "resolve_repositories", plain(v))
}

// reviewerRequestVariants decodes each ReviewerRequest variant by its wire name.
var reviewerRequestVariants = map[string]func(json.RawMessage) (ReviewerRequest, error){
	"capture_delta":        relayVariant[ReviewerRequestCaptureDelta, ReviewerRequest](false),
	"record_reviewed":      relayVariant[ReviewerRequestRecordReviewed, ReviewerRequest](false),
	"record_overridden":    relayVariant[ReviewerRequestRecordOverridden, ReviewerRequest](false),
	"set_review_base":      relayVariant[ReviewerRequestSetReviewBase, ReviewerRequest](false),
	"resolve_repositories": relayVariant[ReviewerRequestResolveRepositories, ReviewerRequest](false),
}

// UnmarshalReviewerRequestJSON decodes the serde-tagged form of ReviewerRequest.
func UnmarshalReviewerRequestJSON(data []byte) (ReviewerRequest, error) {
	return relayChecked(data, unmarshalReviewerRequestJSON)
}

// unmarshalReviewerRequestJSON is UnmarshalReviewerRequestJSON for data known to be valid JSON.
func unmarshalReviewerRequestJSON(data []byte) (ReviewerRequest, error) {
	name, body, err := relaySplitAdjacent(data, "action", "params", false)
	if err != nil {
		return nil, fmt.Errorf("decode ReviewerRequest: %w", err)
	}
	decode, ok := reviewerRequestVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode ReviewerRequest: unknown variant %q", name)
	}
	return decode(body)
}

// RelayResponseBody is the flattened outcome of a relay response.
//
//sumtype:decl
type RelayResponseBody interface {
	jsonv2.MarshalerTo
	// responseMembers is the wire form: the result tag, then the payload or error.
	responseMembers() []relayMember
}

type RelayResponseBodyOk struct {
	Payload RelayResponsePayload `json:"payload"`
}

func (v RelayResponseBodyOk) responseMembers() []relayMember {
	return []relayMember{{"result", "ok"}, {"payload", v.Payload}}
}

// MarshalJSONTo writes the serde-tagged form of RelayResponseBodyOk.
func (v RelayResponseBodyOk) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteObject(enc, v.responseMembers()...)
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayResponseBodyOk) UnmarshalJSON(data []byte) error {
	type plain RelayResponseBodyOk
	aux := struct {
		*plain
		Payload json.RawMessage `json:"payload"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Payload) > 0 && string(aux.Payload) != "null" {
		decoded, err := unmarshalRelayResponsePayloadJSON(aux.Payload)
		if err != nil {
			return err
		}
		v.Payload = decoded
	}
	return nil
}

type RelayResponseBodyError struct {
	Error RelayProtocolError `json:"error"`
}

func (v RelayResponseBodyError) responseMembers() []relayMember {
	return []relayMember{{"result", "error"}, {"error", v.Error}}
}

// MarshalJSONTo writes the serde-tagged form of RelayResponseBodyError.
func (v RelayResponseBodyError) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteObject(enc, v.responseMembers()...)
}

// relayResponseBodyVariants decodes each RelayResponseBody variant by its wire name.
var relayResponseBodyVariants = map[string]func(json.RawMessage) (RelayResponseBody, error){
	"ok":    relayInternalVariant[RelayResponseBodyOk, RelayResponseBody]("result", false),
	"error": relayInternalVariant[RelayResponseBodyError, RelayResponseBody]("result", false),
}

// UnmarshalRelayResponseBodyJSON decodes the serde-tagged form of RelayResponseBody.
func UnmarshalRelayResponseBodyJSON(data []byte) (RelayResponseBody, error) {
	return relayChecked(data, unmarshalRelayResponseBodyJSON)
}

// unmarshalRelayResponseBodyJSON is UnmarshalRelayResponseBodyJSON for data known to be valid JSON.
func unmarshalRelayResponseBodyJSON(data []byte) (RelayResponseBody, error) {
	name, err := relaySplitInternal(data, "result")
	body := json.RawMessage(data)
	if err != nil {
		return nil, fmt.Errorf("decode RelayResponseBody: %w", err)
	}
	decode, ok := relayResponseBodyVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode RelayResponseBody: unknown variant %q", name)
	}
	return decode(body)
}

// RelayResponsePayload is the successful answer to a RelayRequest.
//
//sumtype:decl
type RelayResponsePayload interface {
	jsonv2.MarshalerTo
	isRelayResponsePayload()
}

// RelayResponsePayloadLiveSyncProgress is an interim reply on a bulk
// connection. It has the request ID and protocol of the pending sync call.
type RelayResponsePayloadLiveSyncProgress struct {
	// Sequence advances with completed work in this request. Updates may be coalesced.
	Sequence uint64 `json:"sequence"`
}

func (RelayResponsePayloadLiveSyncProgress) isRelayResponsePayload() {}

func (v RelayResponsePayloadLiveSyncProgress) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadLiveSyncProgress
	return relayWriteAdjacent(enc, "type", "data", "live_sync_progress", plain(v))
}

// RelayResponsePayloadSyncPrepared answers PrepareSync.
type RelayResponsePayloadSyncPrepared struct {
	PrepareID           string                 `json:"prepare_id"`
	Files               []SyncFile             `json:"files"`
	WorkerFieldsOrdinal uint64                 `json:"worker_fields_ordinal"`
	Git                 []RepositoryGitCapture `json:"git"`
}

func (RelayResponsePayloadSyncPrepared) isRelayResponsePayload() {}

// UnmarshalJSON decodes as serde's derive does: every field is required.
func (v *RelayResponsePayloadSyncPrepared) UnmarshalJSON(data []byte) error {
	type plain RelayResponsePayloadSyncPrepared
	var decoded plain
	if err := SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	*v = RelayResponsePayloadSyncPrepared(decoded)
	return nil
}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSyncPrepared.
func (v RelayResponsePayloadSyncPrepared) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSyncPrepared
	v.Files = relayNonNil(v.Files)
	v.Git = relayNonNil(v.Git)
	return relayWriteAdjacent(enc, "type", "data", "sync_prepared", plain(v))
}

// RelayResponsePayloadSyncRange answers ReadSyncRange with the bytes,
// base64-encoded.
type RelayResponsePayloadSyncRange struct {
	Data string `json:"data"`
}

func (RelayResponsePayloadSyncRange) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSyncRange.
func (v RelayResponsePayloadSyncRange) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSyncRange
	return relayWriteAdjacent(enc, "type", "data", "sync_range", plain(v))
}

// RelayResponsePayloadQuiesceAccepted answers RequestQuiesce.
type RelayResponsePayloadQuiesceAccepted struct{}

func (RelayResponsePayloadQuiesceAccepted) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadQuiesceAccepted.
func (v RelayResponsePayloadQuiesceAccepted) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "quiesce_accepted", nil)
}

// RelayResponsePayloadSyncReleased answers ReleaseSync.
type RelayResponsePayloadSyncReleased struct{}

func (RelayResponsePayloadSyncReleased) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSyncReleased.
func (v RelayResponsePayloadSyncReleased) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "sync_released", nil)
}

// RelayResponsePayloadPeerMailboxAccepted answers SubmitPeerMailbox.
type RelayResponsePayloadPeerMailboxAccepted struct {
	CommandID       string               `json:"command_id"`
	Ordinal         uint64               `json:"ordinal"`
	MailboxDelivery *MailboxDeliveryMode `json:"mailbox_delivery,omitempty"`
}

func (RelayResponsePayloadPeerMailboxAccepted) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadPeerMailboxAccepted.
func (v RelayResponsePayloadPeerMailboxAccepted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadPeerMailboxAccepted
	return relayWriteAdjacent(enc, "type", "data", "peer_mailbox_accepted", plain(v))
}

// RelayResponsePayloadSubagentRequestsClaimed answers ClaimSubagentRequests
// with the IDs the worker durably recorded as claimed.
type RelayResponsePayloadSubagentRequestsClaimed struct {
	Claimed []string `json:"claimed"`
	// PeerAcceptedRequestIDs are the claimed IDs already committed to the
	// peer mailbox route, returned atomically with the claim so the daemon
	// never needs a stale queue snapshot to choose the route.
	PeerAcceptedRequestIDs []string `json:"peer_accepted_request_ids,omitempty"`
	// PeerMayHaveDeliveredRequestIDs is Rust's Option<Vec<String>>: nil for a
	// worker that cannot tell a refused peer attempt from an accepted one.
	PeerMayHaveDeliveredRequestIDs *[]string `json:"peer_may_have_delivered_request_ids,omitempty"`
	// PeerEventKeys maps a claimed request ID to the mailbox event key its peer
	// attempt used.
	PeerEventKeys map[string]string `json:"peer_event_keys,omitempty"`
}

func (RelayResponsePayloadSubagentRequestsClaimed) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSubagentRequestsClaimed.
func (v RelayResponsePayloadSubagentRequestsClaimed) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSubagentRequestsClaimed
	v.Claimed = relayNonNil(v.Claimed)
	if v.PeerMayHaveDeliveredRequestIDs != nil {
		ids := relayNonNil(*v.PeerMayHaveDeliveredRequestIDs)
		v.PeerMayHaveDeliveredRequestIDs = &ids
	}
	return relayWriteAdjacent(enc, "type", "data", "subagent_requests_claimed", plain(v))
}

// relayContentVariant decodes a variant whose content serde requires: a
// missing body is refused naming content, as serde names the adjacent
// content key, and so are a missing field and a null for a field that is
// not an Option; strict also refuses unknown fields (deny_unknown_fields).
func relayContentVariant[T any, I any](content string, strict bool) func(json.RawMessage) (I, error) {
	decode := relayVariant[T, I](strict)
	return func(body json.RawMessage) (I, error) {
		if err := relayRequireVariantContent(body, reflect.TypeFor[T](), content); err != nil {
			var zero I
			return zero, err
		}
		return decode(body)
	}
}

// RelayResponsePayloadAntigravityStopObserved acknowledges an
// AntigravityStop report.
type RelayResponsePayloadAntigravityStopObserved struct{}

func (RelayResponsePayloadAntigravityStopObserved) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadAntigravityStopObserved.
func (v RelayResponsePayloadAntigravityStopObserved) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "antigravity_stop_observed", nil)
}

type RelayResponsePayloadCommandRetentionUpdated struct{}

func (RelayResponsePayloadCommandRetentionUpdated) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadCommandRetentionUpdated.
func (v RelayResponsePayloadCommandRetentionUpdated) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "command_retention_updated", nil)
}

type RelayResponsePayloadCommandRetentionState struct {
	LegacyPending bool `json:"legacy_pending"`
	// Sorted and unique (a Rust BTreeSet).
	OperationIds []string `json:"operation_ids"`
}

func (RelayResponsePayloadCommandRetentionState) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadCommandRetentionState.
func (v RelayResponsePayloadCommandRetentionState) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadCommandRetentionState
	return relayWriteAdjacent(enc, "type", "data", "command_retention_state", plain(v))
}

// Ordinal nil means work won the race; no barrier or other mutation occurred.
type RelayResponsePayloadIdleReservation struct {
	Ordinal *uint64 `json:"ordinal"`
	// Refused says, in English for logs, why a reservation with park terms
	// was refused. Nil for every other answer.
	Refused *string `json:"refused,omitempty"`
}

func (RelayResponsePayloadIdleReservation) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadIdleReservation.
func (v RelayResponsePayloadIdleReservation) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadIdleReservation
	return relayWriteAdjacent(enc, "type", "data", "idle_reservation", plain(v))
}

// RelayResponsePayloadSuspendReservation answers ReserveSuspendIdle: a nil
// Refused with a non-nil Ordinal is the reservation, a Refused says why work
// won the race.
type RelayResponsePayloadSuspendReservation struct {
	Ordinal *uint64 `json:"ordinal"`
	// Refused is Rust's Option<SuspendBusyReason>: nil for none.
	Refused SuspendBusyReason `json:"refused"`
}

func (RelayResponsePayloadSuspendReservation) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSuspendReservation.
func (v RelayResponsePayloadSuspendReservation) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSuspendReservation
	return relayWriteAdjacent(enc, "type", "data", "suspend_reservation", plain(v))
}

// UnmarshalJSON decodes Refused through its variant decoder; a missing or
// null one is none, as for any Option.
func (v *RelayResponsePayloadSuspendReservation) UnmarshalJSON(data []byte) error {
	var wire struct {
		Ordinal *uint64         `json:"ordinal"`
		Refused json.RawMessage `json:"refused"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*v = RelayResponsePayloadSuspendReservation{Ordinal: wire.Ordinal}
	if len(wire.Refused) > 0 && string(bytes.TrimSpace(wire.Refused)) != "null" {
		refused, err := unmarshalSuspendBusyReasonJSON(wire.Refused)
		if err != nil {
			return err
		}
		v.Refused = refused
	}
	return nil
}

type RelayResponsePayloadHello struct {
	Negotiated   uint32 `json:"negotiated"`
	RelayVersion string `json:"relay_version"`
	SessionID    string `json:"session_id"`
	// Worker-input compatibility identity of the worker that answered.
	// Absent from a worker built before the field existed, which counts
	// as outdated.
	WorkerBuild *string `json:"worker_build,omitempty"`
}

func (RelayResponsePayloadHello) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadHello.
func (v RelayResponsePayloadHello) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadHello
	return relayWriteAdjacent(enc, "type", "data", "hello", plain(v))
}

type RelayResponsePayloadAttached struct {
	State          RelayOperationalState `json:"state"`
	Events         []RelayEvent          `json:"events"`
	ThroughOrdinal uint64                `json:"through_ordinal"`
	ThroughDigest  string                `json:"through_digest"`
	// RelayStateDigest of State, for a controller that negotiated protocol 57
	// to name in its next attach.
	StateDigest *string `json:"state_digest,omitempty"`
	// WorkerTimeMs is the worker's clock when it answered. The controller
	// converts the worker's times in this answer to its own clock with it. It
	// is outside State, so it does not change the digest. Older workers omit it.
	WorkerTimeMs *int64 `json:"worker_time_ms,omitempty"`
}

func (RelayResponsePayloadAttached) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadAttached.
func (v RelayResponsePayloadAttached) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadAttached
	return relayWriteAdjacent(enc, "type", "data", "attached", plain(v))
}

// The answer to RelayRequestWaitForChange: the worker's latest event
// ordinal and state digest now, and whether the sub-agent or guardian queue
// has changes to poll. An unchanged frontier with no queue changes means the
// wait ran out.
type RelayResponsePayloadChangeObserved struct {
	LatestOrdinal        uint64 `json:"latest_ordinal"`
	StateDigest          string `json:"state_digest"`
	SubagentQueueChanged bool   `json:"subagent_queue_changed"`
	GuardianQueueChanged bool   `json:"guardian_queue_changed,omitempty"`
	// GitRefsChanged is a connection-only, coalesced ref-change
	// notification (protocol 104).
	GitRefsChanged bool `json:"git_refs_changed,omitempty"`
}

func (RelayResponsePayloadChangeObserved) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadChangeObserved.
func (v RelayResponsePayloadChangeObserved) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadChangeObserved
	return relayWriteAdjacent(enc, "type", "data", "change_observed", plain(v))
}

// An attach whose known_state_digest still matches: the state is the
// one the controller holds, so only the events are sent. Protocol 57.
type RelayResponsePayloadAttachedWithKnownState struct {
	Events         []RelayEvent `json:"events"`
	ThroughOrdinal uint64       `json:"through_ordinal"`
	ThroughDigest  string       `json:"through_digest"`
	// WorkerTimeMs is as in RelayResponsePayloadAttached.
	WorkerTimeMs *int64 `json:"worker_time_ms,omitempty"`
}

func (RelayResponsePayloadAttachedWithKnownState) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadAttachedWithKnownState.
func (v RelayResponsePayloadAttachedWithKnownState) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadAttachedWithKnownState
	return relayWriteAdjacent(enc, "type", "data", "attached_with_known_state", plain(v))
}

type RelayResponsePayloadAcknowledged struct {
	ThroughOrdinal uint64 `json:"through_ordinal"`
	ThroughDigest  string `json:"through_digest"`
}

func (RelayResponsePayloadAcknowledged) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadAcknowledged.
func (v RelayResponsePayloadAcknowledged) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadAcknowledged
	return relayWriteAdjacent(enc, "type", "data", "acknowledged", plain(v))
}

type RelayResponsePayloadAccepted struct {
	CommandID string `json:"command_id"`
	Ordinal   uint64 `json:"ordinal"`
}

func (RelayResponsePayloadAccepted) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadAccepted.
func (v RelayResponsePayloadAccepted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadAccepted
	return relayWriteAdjacent(enc, "type", "data", "accepted", plain(v))
}

// RelayResponsePayloadInPlaceMoveDispatchHeld answers
// HoldInPlaceMoveDispatch with the pending commands the hold captured.
type RelayResponsePayloadInPlaceMoveDispatchHeld struct {
	CapturedPendingCommandIDs []string `json:"captured_pending_command_ids"`
}

func (RelayResponsePayloadInPlaceMoveDispatchHeld) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadInPlaceMoveDispatchHeld.
func (v RelayResponsePayloadInPlaceMoveDispatchHeld) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadInPlaceMoveDispatchHeld
	v.CapturedPendingCommandIDs = relayNonNil(v.CapturedPendingCommandIDs)
	return relayWriteAdjacent(enc, "type", "data", "in_place_move_dispatch_held", plain(v))
}

type RelayResponsePayloadHeldMoveCommandsDiscarded struct{}

func (RelayResponsePayloadHeldMoveCommandsDiscarded) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadHeldMoveCommandsDiscarded.
func (v RelayResponsePayloadHeldMoveCommandsDiscarded) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "held_move_commands_discarded", nil)
}

type RelayResponsePayloadInPlaceMoveDispatchReleased struct{}

func (RelayResponsePayloadInPlaceMoveDispatchReleased) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadInPlaceMoveDispatchReleased.
func (v RelayResponsePayloadInPlaceMoveDispatchReleased) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "in_place_move_dispatch_released", nil)
}

type RelayResponsePayloadHarnessRestartedInPlace struct{}

func (RelayResponsePayloadHarnessRestartedInPlace) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadHarnessRestartedInPlace.
func (v RelayResponsePayloadHarnessRestartedInPlace) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "harness_restarted_in_place", nil)
}

type RelayResponsePayloadStatus struct {
	State RelayOperationalState
}

func (RelayResponsePayloadStatus) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadStatus.
func (v RelayResponsePayloadStatus) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "status", v.State)
}

type RelayResponsePayloadLiveBaselineWaiting struct {
	// Words is Blockers in pieces, for the daemon to word in the language of
	// the client that adopts. An older worker sends Blockers alone, and an
	// older daemon ignores Words.
	Words    []l10n.Message `json:"words,omitempty"`
	Blockers []string       `json:"blockers"`
}

func (RelayResponsePayloadLiveBaselineWaiting) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadLiveBaselineWaiting.
func (v RelayResponsePayloadLiveBaselineWaiting) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadLiveBaselineWaiting
	return relayWriteAdjacent(enc, "type", "data", "live_baseline_waiting", plain(v))
}

type RelayResponsePayloadLiveBaselineStarted struct {
	TotalBytes uint64 `json:"total_bytes"`
}

func (RelayResponsePayloadLiveBaselineStarted) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadLiveBaselineStarted.
func (v RelayResponsePayloadLiveBaselineStarted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadLiveBaselineStarted
	return relayWriteAdjacent(enc, "type", "data", "live_baseline_started", plain(v))
}

type RelayResponsePayloadLiveBaselinePage struct {
	Page FrozenSnapshotPage `json:"page"`
}

func (RelayResponsePayloadLiveBaselinePage) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadLiveBaselinePage.
func (v RelayResponsePayloadLiveBaselinePage) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadLiveBaselinePage
	return relayWriteAdjacent(enc, "type", "data", "live_baseline_page", plain(v))
}

type RelayResponsePayloadLiveBaselineAborted struct{}

func (RelayResponsePayloadLiveBaselineAborted) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadLiveBaselineAborted.
func (v RelayResponsePayloadLiveBaselineAborted) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "live_baseline_aborted", nil)
}

type RelayResponsePayloadQueuedCommand struct {
	Command         RelayCommand `json:"command"`
	AcceptedOrdinal *uint64      `json:"accepted_ordinal"`
}

func (RelayResponsePayloadQueuedCommand) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadQueuedCommand.
func (v RelayResponsePayloadQueuedCommand) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadQueuedCommand
	return relayWriteAdjacent(enc, "type", "data", "queued_command", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayResponsePayloadQueuedCommand) UnmarshalJSON(data []byte) error {
	type plain RelayResponsePayloadQueuedCommand
	aux := struct {
		*plain
		Command json.RawMessage `json:"command"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Command) > 0 && string(aux.Command) != "null" {
		decoded, err := unmarshalRelayCommandJSON(aux.Command)
		if err != nil {
			return err
		}
		v.Command = decoded
	}
	return nil
}

// RelayResponsePayloadCheckpointMailbox is the mail at a ready checkpoint
// cut (protocol 75).
type RelayResponsePayloadCheckpointMailbox struct {
	Mailbox CanonicalMailbox `json:"mailbox"`
}

func (RelayResponsePayloadCheckpointMailbox) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadCheckpointMailbox.
func (v RelayResponsePayloadCheckpointMailbox) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadCheckpointMailbox
	return relayWriteAdjacent(enc, "type", "data", "checkpoint_mailbox", plain(v))
}

// RelayResponsePayloadCheckpointQuotaInput is one UTF-8 page of the
// quota-interrupted input at a checkpoint cut (protocol 96); NextOffset is
// nil on the last page.
type RelayResponsePayloadCheckpointQuotaInput struct {
	Page       string  `json:"page"`
	NextOffset *uint64 `json:"next_offset"`
}

func (RelayResponsePayloadCheckpointQuotaInput) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadCheckpointQuotaInput.
func (v RelayResponsePayloadCheckpointQuotaInput) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadCheckpointQuotaInput
	return relayWriteAdjacent(enc, "type", "data", "checkpoint_quota_input", plain(v))
}

// RelayResponsePayloadCheckpointMailboxPage is one UTF-8 page of a
// CheckpointMailboxRead (protocol 97).
type RelayResponsePayloadCheckpointMailboxPage struct {
	Page string `json:"page"`
	// NextOffset is the absolute UTF-8 byte offset of the next page, at a
	// character boundary and strictly greater than the requested offset;
	// nil when complete.
	NextOffset *uint64 `json:"next_offset"`
}

func (RelayResponsePayloadCheckpointMailboxPage) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadCheckpointMailboxPage.
func (v RelayResponsePayloadCheckpointMailboxPage) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadCheckpointMailboxPage
	return relayWriteAdjacent(enc, "type", "data", "checkpoint_mailbox_page", plain(v))
}

// CheckpointMailboxRead is everything a checkpoint reads from a worker's
// mailbox at one cut: the mailbox and the prompts of the queued mailbox
// wakes. Pages of its JSON text travel in CheckpointMailboxPage responses.
type CheckpointMailboxRead struct {
	Mailbox CanonicalMailbox `json:"mailbox"`
	// WakePrompts is the prompt blocks of each queued mailbox wake, by
	// command ID.
	WakePrompts map[string][]json.RawMessage `json:"wake_prompts"`
}

// MarshalJSON writes the read as serde does: the map sorted, and {} when
// empty.
func (r CheckpointMailboxRead) MarshalJSON() ([]byte, error) {
	type plain CheckpointMailboxRead
	return SerdeJSON(plain(r))
}

// UnmarshalJSON requires both fields and refuses unknown ones, as serde's
// deny_unknown_fields derive does.
func (r *CheckpointMailboxRead) UnmarshalJSON(data []byte) error {
	type plain CheckpointMailboxRead
	var decoded plain
	if err := historyStrictDecode(data, &decoded, true); err != nil {
		return err
	}
	var prompts struct {
		WakePrompts map[string]*[]json.RawMessage `json:"wake_prompts"`
	}
	if err := json.Unmarshal(data, &prompts); err != nil {
		return err
	}
	for _, blocks := range prompts.WakePrompts {
		if blocks == nil {
			return errors.New("invalid type: null, expected a sequence")
		}
	}
	*r = CheckpointMailboxRead(decoded)
	return nil
}

// SyncSteeringState records whether steering held the queue at the sync ordinal.
type SyncSteeringState struct {
	Uncertain *CanonicalUncertainSteering `json:"uncertain,omitempty"`
}

// SyncWorkerFields are the worker-owned restore fields read atomically with
// the relay ordinal. AssessmentState is nil when the worker has none.
type SyncWorkerFields struct {
	Ordinal              uint64                    `json:"ordinal"`
	AssessmentState      json.RawMessage           `json:"assessment_state"`
	NotificationStack    *NotificationStack        `json:"notification_stack"`
	Mailbox              CheckpointMailboxRead     `json:"mailbox"`
	NativeUseEvidence    *NativeSessionUseEvidence `json:"native_use_evidence"`
	PendingPromptContext *string                   `json:"pending_prompt_context"`
	// QueuedPrompts is the worker's queued commands captured atomically at
	// Ordinal (S). Nil on legacy mirrors written before this field existed.
	QueuedPrompts *[]CanonicalQueuedPrompt `json:"queued_prompts,omitempty"`
	// Legacy mirrors omit Steering. An empty object means no queue hold.
	Steering *SyncSteeringState `json:"steering,omitempty"`
	// ActivePromptID is the prompt currently executing on the worker at
	// Ordinal (S), if any.
	ActivePromptID *string `json:"active_prompt_id,omitempty"`
}

// UnmarshalJSON decodes as serde's derive does: ordinal and mailbox are
// required and the other fields are Options, so a missing member or a null
// is None.
func (f *SyncWorkerFields) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Ordinal              uint64                    `json:"ordinal"`
		AssessmentState      *json.RawMessage          `json:"assessment_state"`
		NotificationStack    *NotificationStack        `json:"notification_stack"`
		Mailbox              CheckpointMailboxRead     `json:"mailbox"`
		NativeUseEvidence    *NativeSessionUseEvidence `json:"native_use_evidence"`
		PendingPromptContext *string                   `json:"pending_prompt_context"`
		QueuedPrompts        *[]CanonicalQueuedPrompt  `json:"queued_prompts"`
		Steering             *SyncSteeringState        `json:"steering"`
		ActivePromptID       *string                   `json:"active_prompt_id"`
	}
	if err := SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	*f = SyncWorkerFields{
		Ordinal:              decoded.Ordinal,
		NotificationStack:    decoded.NotificationStack,
		Mailbox:              decoded.Mailbox,
		NativeUseEvidence:    decoded.NativeUseEvidence,
		PendingPromptContext: decoded.PendingPromptContext,
		QueuedPrompts:        decoded.QueuedPrompts,
		Steering:             decoded.Steering,
		ActivePromptID:       decoded.ActivePromptID,
	}
	if decoded.AssessmentState != nil {
		f.AssessmentState = *decoded.AssessmentState
	}
	return nil
}

// RelayResponsePayloadCheckpointNativeUse is the native-session-use evidence
// at a ready checkpoint cut (protocol 80); nil when the worker has none.
type RelayResponsePayloadCheckpointNativeUse struct {
	NativeUseEvidence *NativeSessionUseEvidence `json:"native_use_evidence"`
	// PendingPromptContext is a UTF-8 page, present at protocol 95 when
	// context is pending at the cut. An empty string remains distinct from
	// absent context.
	PendingPromptContext *string `json:"pending_prompt_context,omitempty"`
	// NextContextOffset is the absolute UTF-8 byte offset of the next page,
	// at a character boundary and strictly greater than the requested
	// offset; absent when complete.
	NextContextOffset *uint64 `json:"next_context_offset,omitempty"`
}

func (RelayResponsePayloadCheckpointNativeUse) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadCheckpointNativeUse.
func (v RelayResponsePayloadCheckpointNativeUse) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadCheckpointNativeUse
	return relayWriteAdjacent(enc, "type", "data", "checkpoint_native_use", plain(v))
}

type RelayResponsePayloadPendingElicitation struct {
	Request *ElicitationRequest `json:"request"`
}

func (RelayResponsePayloadPendingElicitation) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadPendingElicitation.
func (v RelayResponsePayloadPendingElicitation) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadPendingElicitation
	return relayWriteAdjacent(enc, "type", "data", "pending_elicitation", plain(v))
}

type RelayResponsePayloadMailboxDrained struct {
	// Present when mailbox events or a Claude boundary steer are leased.
	LeaseID *string `json:"lease_id,omitempty"`
	Text    *string `json:"text"`
	// Number of context items leased to the hook.
	Count int `json:"count"`
	// Per-event identities and rendering for durable harness inboxes.
	// Additive response data; older hook clients still use Text.
	Contexts []MailboxHookContext `json:"contexts,omitempty"`
}

func (RelayResponsePayloadMailboxDrained) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadMailboxDrained.
func (v RelayResponsePayloadMailboxDrained) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadMailboxDrained
	return relayWriteAdjacent(enc, "type", "data", "mailbox_drained", plain(v))
}

type RelayResponsePayloadMailboxAcknowledged struct {
	Acknowledged bool `json:"acknowledged"`
}

func (RelayResponsePayloadMailboxAcknowledged) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadMailboxAcknowledged.
func (v RelayResponsePayloadMailboxAcknowledged) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadMailboxAcknowledged
	return relayWriteAdjacent(enc, "type", "data", "mailbox_acknowledged", plain(v))
}

type RelayResponsePayloadAttachmentPresent struct {
	Present bool `json:"present"`
}

func (RelayResponsePayloadAttachmentPresent) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadAttachmentPresent.
func (v RelayResponsePayloadAttachmentPresent) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadAttachmentPresent
	return relayWriteAdjacent(enc, "type", "data", "attachment_present", plain(v))
}

type RelayResponsePayloadAttachmentInstalled struct{}

func (RelayResponsePayloadAttachmentInstalled) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadAttachmentInstalled.
func (v RelayResponsePayloadAttachmentInstalled) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "attachment_installed", nil)
}

type RelayResponsePayloadAttachmentData struct {
	Data string `json:"data"`
}

func (RelayResponsePayloadAttachmentData) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadAttachmentData.
func (v RelayResponsePayloadAttachmentData) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadAttachmentData
	return relayWriteAdjacent(enc, "type", "data", "attachment_data", plain(v))
}

type RelayResponsePayloadPromptContextInstalled struct{}

func (RelayResponsePayloadPromptContextInstalled) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadPromptContextInstalled.
func (v RelayResponsePayloadPromptContextInstalled) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "prompt_context_installed", nil)
}

type RelayResponsePayloadProjectMemorySnapshot struct {
	Baseline ProjectMemoryWireTree `json:"baseline"`
	Replica  ProjectMemoryWireTree `json:"replica"`
}

func (RelayResponsePayloadProjectMemorySnapshot) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadProjectMemorySnapshot.
func (v RelayResponsePayloadProjectMemorySnapshot) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadProjectMemorySnapshot
	return relayWriteAdjacent(enc, "type", "data", "project_memory_snapshot", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayResponsePayloadProjectMemorySnapshot) UnmarshalJSON(data []byte) error {
	type plain RelayResponsePayloadProjectMemorySnapshot
	aux := struct {
		*plain
		Baseline json.RawMessage `json:"baseline"`
		Replica  json.RawMessage `json:"replica"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Baseline) > 0 && string(aux.Baseline) != "null" {
		decoded, err := unmarshalProjectMemoryWireTreeJSON(aux.Baseline)
		if err != nil {
			return err
		}
		v.Baseline = decoded
	}
	if len(aux.Replica) > 0 && string(aux.Replica) != "null" {
		decoded, err := unmarshalProjectMemoryWireTreeJSON(aux.Replica)
		if err != nil {
			return err
		}
		v.Replica = decoded
	}
	return nil
}

type RelayResponsePayloadProjectMemorySnapshotInstalled struct{}

func (RelayResponsePayloadProjectMemorySnapshotInstalled) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadProjectMemorySnapshotInstalled.
func (v RelayResponsePayloadProjectMemorySnapshotInstalled) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "project_memory_snapshot_installed", nil)
}

type RelayResponsePayloadProjectMemoryTreeReplaced struct {
	Outcome ReplicaReplaceOutcome `json:"outcome"`
}

func (RelayResponsePayloadProjectMemoryTreeReplaced) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadProjectMemoryTreeReplaced.
func (v RelayResponsePayloadProjectMemoryTreeReplaced) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadProjectMemoryTreeReplaced
	return relayWriteAdjacent(enc, "type", "data", "project_memory_tree_replaced", plain(v))
}

type RelayResponsePayloadProjectMemoryTransfer struct {
	Result ProjectMemoryTransferResult `json:"result"`
}

func (RelayResponsePayloadProjectMemoryTransfer) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadProjectMemoryTransfer.
func (v RelayResponsePayloadProjectMemoryTransfer) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadProjectMemoryTransfer
	return relayWriteAdjacent(enc, "type", "data", "project_memory_transfer", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayResponsePayloadProjectMemoryTransfer) UnmarshalJSON(data []byte) error {
	type plain RelayResponsePayloadProjectMemoryTransfer
	aux := struct {
		*plain
		Result json.RawMessage `json:"result"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Result) > 0 && string(aux.Result) != "null" {
		decoded, err := unmarshalProjectMemoryTransferResultJSON(aux.Result)
		if err != nil {
			return err
		}
		v.Result = decoded
	}
	return nil
}

// Fingerprint and freshness of a session's harness credentials. Neither
// value is secret.
// RelayResponsePayloadSessionTerminal answers every session terminal
// operation: which shell, and for a read, output from Offset on.
type RelayResponsePayloadSessionTerminal struct {
	TerminalID string `json:"terminal_id"`
	// Offset is the position of the first byte of Data in everything the
	// shell has printed, and where the next read continues when Data is
	// empty.
	Offset uint64 `json:"offset"`
	// End is how much the shell had printed when this was answered. A
	// viewer that attaches treats output before it as history: it shows it,
	// and does not answer the terminal queries in it.
	End uint64 `json:"end"`
	// Data is base64 of the output.
	Data string `json:"data"`
	// Reset: output between the reader's offset and Offset was dropped from
	// the retained tail, so what the reader holds is no longer continuous.
	Reset bool `json:"reset"`
	// Exited: the shell has ended and Data is the last of its output.
	Exited   bool   `json:"exited"`
	ExitCode uint32 `json:"exit_code"`
	// Failure is why the terminal could not run, when it could not.
	Failure *string `json:"failure"`
}

func (RelayResponsePayloadSessionTerminal) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSessionTerminal.
func (v RelayResponsePayloadSessionTerminal) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSessionTerminal
	return relayWriteAdjacent(enc, "type", "data", "session_terminal", plain(v))
}

type RelayCrashReport struct {
	Attempt string `json:"attempt"`
	Sample  string `json:"sample"`
}
type RelayWorkerLogReport struct {
	Nonce        string            `json:"nonce"`
	Capture      string            `json:"capture"`
	Consent      string            `json:"consent"`
	Version      string            `json:"version"`
	Revision     string            `json:"revision"`
	Channel      string            `json:"channel"`
	OS           string            `json:"os"`
	Arch         string            `json:"arch"`
	Timestamp    string            `json:"timestamp"`
	Function     string            `json:"function"`
	File         string            `json:"file"`
	Line         int               `json:"line"`
	ErrorClasses []string          `json:"error_classes"`
	Fields       map[string]string `json:"fields"`
}
type RelayResponsePayloadWorkerLogReports struct {
	Reports      []RelayWorkerLogReport `json:"reports"`
	Acknowledged []string               `json:"acknowledged"`
}

func (RelayResponsePayloadWorkerLogReports) isRelayResponsePayload() {}
func (v RelayResponsePayloadWorkerLogReports) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadWorkerLogReports
	return relayWriteAdjacent(enc, "type", "data", "worker_log_reports", plain(v))
}

type RelayResponsePayloadCrashReports struct {
	Reports      []RelayCrashReport `json:"reports"`
	Acknowledged []string           `json:"acknowledged"`
}

func (RelayResponsePayloadCrashReports) isRelayResponsePayload() {}
func (v RelayResponsePayloadCrashReports) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadCrashReports
	return relayWriteAdjacent(enc, "type", "data", "crash_reports", plain(v))
}

type RelayResponsePayloadCpuUsage struct {
	Usage *SessionCpuUsage `json:"usage"`
}

func (RelayResponsePayloadCpuUsage) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadCpuUsage.
func (v RelayResponsePayloadCpuUsage) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadCpuUsage
	return relayWriteAdjacent(enc, "type", "data", "cpu_usage", plain(v))
}

type RelayResponsePayloadCredentialState struct {
	Present          bool   `json:"present"`
	Fingerprint      string `json:"fingerprint"`
	FreshnessEpochMs *int64 `json:"freshness_epoch_ms"`
}

func (RelayResponsePayloadCredentialState) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadCredentialState.
func (v RelayResponsePayloadCredentialState) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadCredentialState
	return relayWriteAdjacent(enc, "type", "data", "credential_state", plain(v))
}

// The scope recorded beside a session's AWS credentials, and the AWS
// profile the session was staged with (the section name in its AWS
// configuration, which survives the credentials being withdrawn). Not
// secret.
type RelayResponsePayloadAwsCredentialsScope struct {
	Scope   *AwsCredentialScope `json:"scope"`
	Profile *string             `json:"profile,omitempty"`
}

func (RelayResponsePayloadAwsCredentialsScope) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadAwsCredentialsScope.
func (v RelayResponsePayloadAwsCredentialsScope) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadAwsCredentialsScope
	return relayWriteAdjacent(enc, "type", "data", "aws_credentials_scope", plain(v))
}

// Base64 of a session's credential file. Sent only on the connection
// socket, never recorded.
type RelayResponsePayloadCredentials struct {
	Data string `json:"data"`
}

func (RelayResponsePayloadCredentials) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadCredentials.
func (v RelayResponsePayloadCredentials) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadCredentials
	return relayWriteAdjacent(enc, "type", "data", "credentials", plain(v))
}

type RelayResponsePayloadRetiredLogins struct {
	Logins   []RetiredLoginSnapshot `json:"logins"`
	HasMore  bool                   `json:"has_more"`
	Deferred bool                   `json:"deferred"`
}

func (RelayResponsePayloadRetiredLogins) isRelayResponsePayload() {}

// UnmarshalJSON refuses what serde refuses: missing logins, a null field
// (has_more and deferred default only when absent), and it reads only
// exactly named keys.
func (v *RelayResponsePayloadRetiredLogins) UnmarshalJSON(data []byte) error {
	members, err := serdeStructMembers(data, "RetiredLogins")
	if err != nil {
		return err
	}
	var payload RelayResponsePayloadRetiredLogins
	if err := serdeStructMember(members, "logins", &payload.Logins, true); err != nil {
		return err
	}
	if err := serdeStructMember(members, "has_more", &payload.HasMore, false); err != nil {
		return err
	}
	if err := serdeStructMember(members, "deferred", &payload.Deferred, false); err != nil {
		return err
	}
	if payload.Logins == nil {
		payload.Logins = []RetiredLoginSnapshot{}
	}
	*v = payload
	return nil
}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadRetiredLogins.
func (v RelayResponsePayloadRetiredLogins) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadRetiredLogins
	if v.Logins == nil {
		v.Logins = []RetiredLoginSnapshot{}
	}
	return relayWriteAdjacent(enc, "type", "data", "retired_logins", plain(v))
}

type RelayResponsePayloadRetiredLoginAcknowledged struct{}

func (RelayResponsePayloadRetiredLoginAcknowledged) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadRetiredLoginAcknowledged.
func (v RelayResponsePayloadRetiredLoginAcknowledged) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "retired_login_acknowledged", nil)
}

type RelayResponsePayloadPinnedFinishedKeys struct {
	Pins      []FinishedKeyPin `json:"pins"`
	NextAfter string           `json:"next_after"`
}

func (RelayResponsePayloadPinnedFinishedKeys) isRelayResponsePayload() {}
func (v RelayResponsePayloadPinnedFinishedKeys) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadPinnedFinishedKeys
	v.Pins = relayNonNil(v.Pins)
	return relayWriteAdjacent(enc, "type", "data", "pinned_finished_keys", plain(v))
}

type RelayResponsePayloadFinishedKeysRetired struct{}

func (RelayResponsePayloadFinishedKeysRetired) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadFinishedKeysRetired.
func (v RelayResponsePayloadFinishedKeysRetired) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "finished_keys_retired", nil)
}

// Fingerprint of a session's synced skills trees. Not secret.
type RelayResponsePayloadSkillsState struct {
	Present     bool   `json:"present"`
	Fingerprint string `json:"fingerprint"`
}

func (RelayResponsePayloadSkillsState) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSkillsState.
func (v RelayResponsePayloadSkillsState) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSkillsState
	return relayWriteAdjacent(enc, "type", "data", "skills_state", plain(v))
}

// Presence and fingerprint of the worker-private GitHub CLI token.
type RelayResponsePayloadGithubTokenState struct {
	Present     bool   `json:"present"`
	Fingerprint string `json:"fingerprint"`
}

func (RelayResponsePayloadGithubTokenState) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadGithubTokenState.
func (v RelayResponsePayloadGithubTokenState) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadGithubTokenState
	return relayWriteAdjacent(enc, "type", "data", "github_token_state", plain(v))
}

type RelayResponsePayloadElicitationResolved struct {
	ElicitationID string `json:"elicitation_id"`
}

func (RelayResponsePayloadElicitationResolved) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadElicitationResolved.
func (v RelayResponsePayloadElicitationResolved) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadElicitationResolved
	return relayWriteAdjacent(enc, "type", "data", "elicitation_resolved", plain(v))
}

type RelayResponsePayloadBackgroundTaskStopRequested struct {
	BackgroundTaskID string `json:"background_task_id"`
}

func (RelayResponsePayloadBackgroundTaskStopRequested) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadBackgroundTaskStopRequested.
func (v RelayResponsePayloadBackgroundTaskStopRequested) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadBackgroundTaskStopRequested
	return relayWriteAdjacent(enc, "type", "data", "background_task_stop_requested", plain(v))
}

type RelayResponsePayloadSubagentRequests struct {
	Requests []SubagentToolRequest `json:"requests"`
	Results  []SubagentToolResult  `json:"results"`
}

func (RelayResponsePayloadSubagentRequests) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSubagentRequests.
func (v RelayResponsePayloadSubagentRequests) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSubagentRequests
	return relayWriteAdjacent(enc, "type", "data", "subagent_requests", plain(v))
}

type RelayResponsePayloadSubagentQueue struct {
	Page SubagentQueuePage `json:"page"`
}

func (RelayResponsePayloadSubagentQueue) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSubagentQueue.
func (v RelayResponsePayloadSubagentQueue) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSubagentQueue
	return relayWriteAdjacent(enc, "type", "data", "subagent_queue", plain(v))
}

type RelayResponsePayloadSubagentAdmissionChanged struct {
	Open bool `json:"open"`
}

func (RelayResponsePayloadSubagentAdmissionChanged) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSubagentAdmissionChanged.
func (v RelayResponsePayloadSubagentAdmissionChanged) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSubagentAdmissionChanged
	return relayWriteAdjacent(enc, "type", "data", "subagent_admission_changed", plain(v))
}

type RelayResponsePayloadSubagentRequestCompleted struct{}

func (RelayResponsePayloadSubagentRequestCompleted) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSubagentRequestCompleted.
func (v RelayResponsePayloadSubagentRequestCompleted) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "subagent_request_completed", nil)
}

// Newer peers report whether the result reached a live tool caller. The
// original unit response remains valid and is treated as delivered.
type RelayResponsePayloadSubagentRequestCompletedWithDelivery struct {
	DeliveredToWaiter bool `json:"delivered_to_waiter"`
}

func (RelayResponsePayloadSubagentRequestCompletedWithDelivery) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadSubagentRequestCompletedWithDelivery.
func (v RelayResponsePayloadSubagentRequestCompletedWithDelivery) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadSubagentRequestCompletedWithDelivery
	return relayWriteAdjacent(enc, "type", "data", "subagent_request_completed_with_delivery", plain(v))
}

type RelayResponsePayloadHistoryRequests struct {
	Requests []HistoryRequest `json:"requests"`
}

func (RelayResponsePayloadHistoryRequests) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadHistoryRequests.
func (v RelayResponsePayloadHistoryRequests) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadHistoryRequests
	return relayWriteAdjacent(enc, "type", "data", "history_requests", plain(v))
}

type RelayResponsePayloadGuardianRequests struct {
	Requests []GuardianReviewRequest `json:"requests"`
}

func (RelayResponsePayloadGuardianRequests) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadGuardianRequests.
func (v RelayResponsePayloadGuardianRequests) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadGuardianRequests
	v.Requests = relayNonNil(v.Requests)
	return relayWriteAdjacent(enc, "type", "data", "guardian_requests", plain(v))
}

type RelayResponsePayloadHistoryResult struct {
	Result HistoryResult `json:"result"`
}

func (RelayResponsePayloadHistoryResult) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadHistoryResult.
func (v RelayResponsePayloadHistoryResult) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadHistoryResult
	return relayWriteAdjacent(enc, "type", "data", "history_result", plain(v))
}

type RelayResponsePayloadHistoryRequestCompleted struct{}

func (RelayResponsePayloadHistoryRequestCompleted) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadHistoryRequestCompleted.
func (v RelayResponsePayloadHistoryRequestCompleted) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "history_request_completed", nil)
}

type RelayResponsePayloadGuardianRequestCompleted struct{}

func (RelayResponsePayloadGuardianRequestCompleted) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadGuardianRequestCompleted.
func (v RelayResponsePayloadGuardianRequestCompleted) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "guardian_request_completed", nil)
}

// What every workspace repository changed since the stored baselines.
type RelayResponsePayloadReviewDelta struct {
	Repositories []RepoDelta `json:"repositories"`
	// LandedRoots are the repositories among the request's chain heads whose
	// commit is already part of the remote default branch. Absent from
	// workers that predate it.
	LandedRoots []string `json:"landed_roots,omitempty"`
}

func (RelayResponsePayloadReviewDelta) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadReviewDelta.
func (v RelayResponsePayloadReviewDelta) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadReviewDelta
	return relayWriteAdjacent(enc, "type", "data", "review_delta", plain(v))
}

// The review baselines now name the trees the controller sent.
// Acknowledges RecordReviewed and RecordOverridden.
type RelayResponsePayloadReviewBaselineAdvanced struct{}

func (RelayResponsePayloadReviewBaselineAdvanced) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadReviewBaselineAdvanced.
func (v RelayResponsePayloadReviewBaselineAdvanced) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "review_baseline_advanced", nil)
}

// The repository, commit and tree SetReviewBase made the review base.
type RelayResponsePayloadReviewBaseSet struct {
	Root   string `json:"root"`
	Commit string `json:"commit"`
	Tree   string `json:"tree"`
	// Absent on the wire means true (serde default review_base_changed_default).
	Changed bool `json:"changed"`
}

func (RelayResponsePayloadReviewBaseSet) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadReviewBaseSet.
func (v RelayResponsePayloadReviewBaseSet) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadReviewBaseSet
	return relayWriteAdjacent(enc, "type", "data", "review_base_set", plain(v))
}

// RelayResponsePayloadReviewRepositories is the repository roots
// ResolveRepositories selected, in request order with duplicates removed.
type RelayResponsePayloadReviewRepositories struct {
	Roots []string `json:"roots"`
}

func (RelayResponsePayloadReviewRepositories) isRelayResponsePayload() {}

// MarshalJSONTo writes the serde-tagged form of RelayResponsePayloadReviewRepositories.
func (v RelayResponsePayloadReviewRepositories) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadReviewRepositories
	v.Roots = relayNonNil(v.Roots)
	return relayWriteAdjacent(enc, "type", "data", "review_repositories", plain(v))
}

// relayResponsePayloadVariants decodes each RelayResponsePayload variant by its wire name.
var relayResponsePayloadVariants = map[string]func(json.RawMessage) (RelayResponsePayload, error){
	"keep_s3_scanned":           relayContentVariant[RelayResponsePayloadKeepS3Scanned, RelayResponsePayload]("data", false),
	"keep_s3_uploaded":          relayContentVariant[RelayResponsePayloadKeepS3Uploaded, RelayResponsePayload]("data", false),
	"live_sync_progress":        relayContentVariant[RelayResponsePayloadLiveSyncProgress, RelayResponsePayload]("data", false),
	"sync_prepared":             relayContentVariant[RelayResponsePayloadSyncPrepared, RelayResponsePayload]("data", false),
	"sync_range":                relayContentVariant[RelayResponsePayloadSyncRange, RelayResponsePayload]("data", false),
	"sync_released":             relayVariant[RelayResponsePayloadSyncReleased, RelayResponsePayload](false),
	"peer_mailbox_accepted":     relayContentVariant[RelayResponsePayloadPeerMailboxAccepted, RelayResponsePayload]("data", false),
	"subagent_requests_claimed": relayContentVariant[RelayResponsePayloadSubagentRequestsClaimed, RelayResponsePayload]("data", false),
	"antigravity_stop_observed": relayVariant[RelayResponsePayloadAntigravityStopObserved, RelayResponsePayload](false),
	"command_retention_updated": relayVariant[RelayResponsePayloadCommandRetentionUpdated, RelayResponsePayload](false),
	"command_retention_state":   relayVariant[RelayResponsePayloadCommandRetentionState, RelayResponsePayload](false),
	"idle_reservation":          relayVariant[RelayResponsePayloadIdleReservation, RelayResponsePayload](false),
	"suspend_reservation":       relayVariant[RelayResponsePayloadSuspendReservation, RelayResponsePayload](false),
	"quiesce_accepted":          relayVariant[RelayResponsePayloadQuiesceAccepted, RelayResponsePayload](false),
	"hello":                     relayVariant[RelayResponsePayloadHello, RelayResponsePayload](false),
	"attached":                  relayVariant[RelayResponsePayloadAttached, RelayResponsePayload](false),
	"change_observed":           relayVariant[RelayResponsePayloadChangeObserved, RelayResponsePayload](false),
	"attached_with_known_state": relayVariant[RelayResponsePayloadAttachedWithKnownState, RelayResponsePayload](false),
	"acknowledged":              relayVariant[RelayResponsePayloadAcknowledged, RelayResponsePayload](false),
	"accepted":                  relayVariant[RelayResponsePayloadAccepted, RelayResponsePayload](false),
	"status": func(body json.RawMessage) (RelayResponsePayload, error) {
		var v RelayResponsePayloadStatus
		err := json.Unmarshal(body, &v.State)
		return v, err
	},
	"in_place_move_dispatch_held":     relayVariant[RelayResponsePayloadInPlaceMoveDispatchHeld, RelayResponsePayload](false),
	"held_move_commands_discarded":    relayVariant[RelayResponsePayloadHeldMoveCommandsDiscarded, RelayResponsePayload](false),
	"in_place_move_dispatch_released": relayVariant[RelayResponsePayloadInPlaceMoveDispatchReleased, RelayResponsePayload](false),
	"harness_restarted_in_place":      relayVariant[RelayResponsePayloadHarnessRestartedInPlace, RelayResponsePayload](false),
	"checkpoint_native_use":           relayVariant[RelayResponsePayloadCheckpointNativeUse, RelayResponsePayload](false),
	"guardian_requests":               relayVariant[RelayResponsePayloadGuardianRequests, RelayResponsePayload](false),
	"guardian_request_completed":      relayVariant[RelayResponsePayloadGuardianRequestCompleted, RelayResponsePayload](false),
	"review_repositories":             relayVariant[RelayResponsePayloadReviewRepositories, RelayResponsePayload](false),
	"live_baseline_waiting":           relayVariant[RelayResponsePayloadLiveBaselineWaiting, RelayResponsePayload](false),
	"live_baseline_started":           relayVariant[RelayResponsePayloadLiveBaselineStarted, RelayResponsePayload](false),
	"live_baseline_page":              relayVariant[RelayResponsePayloadLiveBaselinePage, RelayResponsePayload](false),
	"live_baseline_aborted":           relayVariant[RelayResponsePayloadLiveBaselineAborted, RelayResponsePayload](false),
	"queued_command":                  relayVariant[RelayResponsePayloadQueuedCommand, RelayResponsePayload](false),
	"pending_elicitation":             relayVariant[RelayResponsePayloadPendingElicitation, RelayResponsePayload](false),
	"checkpoint_mailbox":              relayVariant[RelayResponsePayloadCheckpointMailbox, RelayResponsePayload](false),
	"checkpoint_mailbox_page": func(body json.RawMessage) (RelayResponsePayload, error) {
		// serde requires `page`; `next_offset` is an Option.
		if err := relayRequireKeys(body, reflect.TypeFor[RelayResponsePayloadCheckpointMailboxPage](), "page"); err != nil {
			return nil, err
		}
		return relayVariant[RelayResponsePayloadCheckpointMailboxPage, RelayResponsePayload](false)(body)
	},
	"checkpoint_quota_input": func(body json.RawMessage) (RelayResponsePayload, error) {
		// serde requires `page`; `next_offset` is an Option.
		if err := relayRequireKeys(body, reflect.TypeFor[RelayResponsePayloadCheckpointQuotaInput](), "page"); err != nil {
			return nil, err
		}
		return relayVariant[RelayResponsePayloadCheckpointQuotaInput, RelayResponsePayload](false)(body)
	},
	"mailbox_drained":                          relayVariant[RelayResponsePayloadMailboxDrained, RelayResponsePayload](false),
	"mailbox_acknowledged":                     relayVariant[RelayResponsePayloadMailboxAcknowledged, RelayResponsePayload](false),
	"attachment_present":                       relayVariant[RelayResponsePayloadAttachmentPresent, RelayResponsePayload](false),
	"attachment_installed":                     relayVariant[RelayResponsePayloadAttachmentInstalled, RelayResponsePayload](false),
	"attachment_data":                          relayVariant[RelayResponsePayloadAttachmentData, RelayResponsePayload](false),
	"prompt_context_installed":                 relayVariant[RelayResponsePayloadPromptContextInstalled, RelayResponsePayload](false),
	"project_memory_snapshot":                  relayVariant[RelayResponsePayloadProjectMemorySnapshot, RelayResponsePayload](false),
	"project_memory_snapshot_installed":        relayVariant[RelayResponsePayloadProjectMemorySnapshotInstalled, RelayResponsePayload](false),
	"project_memory_tree_replaced":             relayVariant[RelayResponsePayloadProjectMemoryTreeReplaced, RelayResponsePayload](false),
	"project_memory_transfer":                  relayVariant[RelayResponsePayloadProjectMemoryTransfer, RelayResponsePayload](false),
	"worker_log_reports":                       relayVariant[RelayResponsePayloadWorkerLogReports, RelayResponsePayload](false),
	"crash_reports":                            relayVariant[RelayResponsePayloadCrashReports, RelayResponsePayload](false),
	"cpu_usage":                                relayVariant[RelayResponsePayloadCpuUsage, RelayResponsePayload](false),
	"session_terminal":                         relayVariant[RelayResponsePayloadSessionTerminal, RelayResponsePayload](false),
	"credential_state":                         relayVariant[RelayResponsePayloadCredentialState, RelayResponsePayload](false),
	"aws_credentials_scope":                    relayVariant[RelayResponsePayloadAwsCredentialsScope, RelayResponsePayload](false),
	"credentials":                              relayVariant[RelayResponsePayloadCredentials, RelayResponsePayload](false),
	"retired_logins":                           relayVariant[RelayResponsePayloadRetiredLogins, RelayResponsePayload](false),
	"retired_login_acknowledged":               relayVariant[RelayResponsePayloadRetiredLoginAcknowledged, RelayResponsePayload](false),
	"finished_keys_retired":                    relayVariant[RelayResponsePayloadFinishedKeysRetired, RelayResponsePayload](false),
	"pinned_finished_keys":                     relayRequiredVariant[RelayResponsePayloadPinnedFinishedKeys, RelayResponsePayload](),
	"skills_state":                             relayVariant[RelayResponsePayloadSkillsState, RelayResponsePayload](false),
	"github_token_state":                       relayVariant[RelayResponsePayloadGithubTokenState, RelayResponsePayload](false),
	"elicitation_resolved":                     relayVariant[RelayResponsePayloadElicitationResolved, RelayResponsePayload](false),
	"background_task_stop_requested":           relayVariant[RelayResponsePayloadBackgroundTaskStopRequested, RelayResponsePayload](false),
	"subagent_requests":                        relayVariant[RelayResponsePayloadSubagentRequests, RelayResponsePayload](false),
	"subagent_queue":                           relayVariant[RelayResponsePayloadSubagentQueue, RelayResponsePayload](false),
	"subagent_admission_changed":               relayVariant[RelayResponsePayloadSubagentAdmissionChanged, RelayResponsePayload](false),
	"subagent_request_completed":               relayVariant[RelayResponsePayloadSubagentRequestCompleted, RelayResponsePayload](false),
	"subagent_request_completed_with_delivery": relayVariant[RelayResponsePayloadSubagentRequestCompletedWithDelivery, RelayResponsePayload](false),
	"history_requests":                         relayVariant[RelayResponsePayloadHistoryRequests, RelayResponsePayload](false),
	"history_result":                           relayVariant[RelayResponsePayloadHistoryResult, RelayResponsePayload](false),
	"history_request_completed":                relayVariant[RelayResponsePayloadHistoryRequestCompleted, RelayResponsePayload](false),
	"review_delta":                             relayVariant[RelayResponsePayloadReviewDelta, RelayResponsePayload](false),
	"review_baseline_advanced":                 relayVariant[RelayResponsePayloadReviewBaselineAdvanced, RelayResponsePayload](false),
	"review_base_set":                          relayVariant[RelayResponsePayloadReviewBaseSet, RelayResponsePayload](false),
}

// UnmarshalRelayResponsePayloadJSON decodes the serde-tagged form of RelayResponsePayload.
func UnmarshalRelayResponsePayloadJSON(data []byte) (RelayResponsePayload, error) {
	return relayChecked(data, unmarshalRelayResponsePayloadJSON)
}

// unmarshalRelayResponsePayloadJSON is UnmarshalRelayResponsePayloadJSON for data known to be valid JSON.
func unmarshalRelayResponsePayloadJSON(data []byte) (RelayResponsePayload, error) {
	name, body, err := relaySplitAdjacent(data, "type", "data", false)
	if err != nil {
		return nil, fmt.Errorf("decode RelayResponsePayload: %w", err)
	}
	decode, ok := relayResponsePayloadVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode RelayResponsePayload: unknown variant %q", name)
	}
	return decode(body)
}

// RelayErrorDetail is the structured detail of a relay protocol error.
//
//sumtype:decl
type RelayErrorDetail interface {
	json.Marshaler
	isRelayErrorDetail()
}

// RelayErrorDetailReloadInProgress: an in-place reload of the operation is
// already running or has committed and is starting its harness.
type RelayErrorDetailReloadInProgress struct {
	OperationID string `json:"operation_id"`
}

func (RelayErrorDetailReloadInProgress) isRelayErrorDetail() {}

// MarshalJSON writes the serde-tagged form of RelayErrorDetailReloadInProgress.
func (v RelayErrorDetailReloadInProgress) MarshalJSON() ([]byte, error) {
	type plain RelayErrorDetailReloadInProgress
	return relayInternalJSON("kind", "reload_in_progress", plain(v))
}

// UnmarshalJSON requires operation_id, as serde does. A bare null is a
// no-op, as for any Go Unmarshaler; UnmarshalRelayErrorDetailJSON refuses it
// before this runs, for want of a "kind".
func (v *RelayErrorDetailReloadInProgress) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		return nil
	}
	if err := relayRequireKeys(data, reflect.TypeFor[RelayErrorDetailReloadInProgress](), "operation_id"); err != nil {
		return err
	}
	type plain RelayErrorDetailReloadInProgress
	return json.Unmarshal(data, (*plain)(v))
}

// RelayErrorDetailReloadFailedAfterCommit: the in-place reload committed the
// staged candidate, and the destination harness then failed to start.
type RelayErrorDetailReloadFailedAfterCommit struct {
	OperationID string `json:"operation_id"`
}

func (RelayErrorDetailReloadFailedAfterCommit) isRelayErrorDetail() {}

// MarshalJSON writes the serde-tagged form of
// RelayErrorDetailReloadFailedAfterCommit.
func (v RelayErrorDetailReloadFailedAfterCommit) MarshalJSON() ([]byte, error) {
	type plain RelayErrorDetailReloadFailedAfterCommit
	return relayInternalJSON("kind", "reload_failed_after_commit", plain(v))
}

// UnmarshalJSON requires operation_id, as serde does. A bare null is a
// no-op, as for any Go Unmarshaler; UnmarshalRelayErrorDetailJSON refuses it
// before this runs, for want of a "kind".
func (v *RelayErrorDetailReloadFailedAfterCommit) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		return nil
	}
	if err := relayRequireKeys(data, reflect.TypeFor[RelayErrorDetailReloadFailedAfterCommit](), "operation_id"); err != nil {
		return err
	}
	type plain RelayErrorDetailReloadFailedAfterCommit
	return json.Unmarshal(data, (*plain)(v))
}

// RelayErrorDetailLoginRecoverySuperseded: an expired-login Move's reload was
// refused before it committed because the worker no longer owes the
// authentication retry that authorized it. The session keeps its profile.
type RelayErrorDetailLoginRecoverySuperseded struct {
	OperationID string `json:"operation_id"`
}

func (RelayErrorDetailLoginRecoverySuperseded) isRelayErrorDetail() {}

// MarshalJSON writes the serde-tagged form of
// RelayErrorDetailLoginRecoverySuperseded.
func (v RelayErrorDetailLoginRecoverySuperseded) MarshalJSON() ([]byte, error) {
	type plain RelayErrorDetailLoginRecoverySuperseded
	return relayInternalJSON("kind", "login_recovery_superseded", plain(v))
}

// UnmarshalJSON requires operation_id. A bare null is a no-op, as for any Go
// Unmarshaler; UnmarshalRelayErrorDetailJSON refuses it before this runs, for
// want of a "kind".
func (v *RelayErrorDetailLoginRecoverySuperseded) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		return nil
	}
	if err := relayRequireKeys(data, reflect.TypeFor[RelayErrorDetailLoginRecoverySuperseded](), "operation_id"); err != nil {
		return err
	}
	type plain RelayErrorDetailLoginRecoverySuperseded
	return json.Unmarshal(data, (*plain)(v))
}

type RelayErrorDetailDesynchronized struct {
	RequestedAfter    uint64 `json:"requested_after"`
	RequestedDigest   string `json:"requested_digest"`
	EarliestAvailable uint64 `json:"earliest_available"`
	EarliestDigest    string `json:"earliest_digest"`
	Latest            uint64 `json:"latest"`
	LatestDigest      string `json:"latest_digest"`
	// UnreadableHistory marks a refusal whose cause is journal damage the
	// worker itself detected in one self-invalid event:
	// EarliestAvailable/EarliestDigest name that event by its ordinal and
	// stored row digest, so the daemon can tombstone exactly it and resume
	// after it. Other damage, whose refusal names a recovery cursor past
	// the unreadable run, leaves it false, as does ordinary
	// desynchronization (cursor behind retention or unknown). Absent
	// decodes as false, so older workers keep the ordinary meaning.
	UnreadableHistory bool `json:"unreadable_history,omitempty"`
}

func (RelayErrorDetailDesynchronized) isRelayErrorDetail() {}

// MarshalJSON writes the serde-tagged form of RelayErrorDetailDesynchronized.
func (v RelayErrorDetailDesynchronized) MarshalJSON() ([]byte, error) {
	type plain RelayErrorDetailDesynchronized
	return relayInternalJSON("kind", "desynchronized", plain(v))
}

// RelayErrorDetailStoreMismatch: an in-place Move request named a relay
// store other than the one the worker holds.
type RelayErrorDetailStoreMismatch struct {
	ExpectedStoreID string  `json:"expected_store_id"`
	ActualStoreID   *string `json:"actual_store_id"`
}

func (RelayErrorDetailStoreMismatch) isRelayErrorDetail() {}

// MarshalJSON writes the serde-tagged form of RelayErrorDetailStoreMismatch.
func (v RelayErrorDetailStoreMismatch) MarshalJSON() ([]byte, error) {
	type plain RelayErrorDetailStoreMismatch
	return relayInternalJSON("kind", "store_mismatch", plain(v))
}

// RelayErrorDetailElicitationNotPending: the answered elicitation had already
// ended on the worker (answered elsewhere, withdrawn, or expired). A worker
// from before this variant says so only in its message.
type RelayErrorDetailElicitationNotPending struct {
	ElicitationID string `json:"elicitation_id"`
}

func (RelayErrorDetailElicitationNotPending) isRelayErrorDetail() {}

// MarshalJSON writes the serde-tagged form of RelayErrorDetailElicitationNotPending.
func (v RelayErrorDetailElicitationNotPending) MarshalJSON() ([]byte, error) {
	type plain RelayErrorDetailElicitationNotPending
	return relayInternalJSON("kind", "elicitation_not_pending", plain(v))
}

// RelayErrorDetailTurnChanged: Cancel on a permission form asked to stop a
// turn that no longer runs, so the form is still open. PromptOpen is as in
// TurnChanged.
type RelayErrorDetailTurnChanged struct {
	PromptOpen bool `json:"prompt_open"`
}

func (RelayErrorDetailTurnChanged) isRelayErrorDetail() {}

// MarshalJSON writes the serde-tagged form of RelayErrorDetailTurnChanged.
func (v RelayErrorDetailTurnChanged) MarshalJSON() ([]byte, error) {
	type plain RelayErrorDetailTurnChanged
	return relayInternalJSON("kind", "turn_changed", plain(v))
}

// ElicitationNotPending is the worker's refusal of an answer to an
// elicitation that had already ended. Readers decide by the type.
type ElicitationNotPending struct{ ElicitationID string }

func (e ElicitationNotPending) Error() string {
	return fmt.Sprintf("elicitation %s is no longer pending", rustDebugString(e.ElicitationID))
}

// relayErrorDetailVariants decodes each RelayErrorDetail variant by its wire name.
var relayErrorDetailVariants = map[string]func(json.RawMessage) (RelayErrorDetail, error){
	"reload_in_progress":         relayInternalVariant[RelayErrorDetailReloadInProgress, RelayErrorDetail]("kind", false),
	"reload_failed_after_commit": relayInternalVariant[RelayErrorDetailReloadFailedAfterCommit, RelayErrorDetail]("kind", false),
	"login_recovery_superseded":  relayInternalVariant[RelayErrorDetailLoginRecoverySuperseded, RelayErrorDetail]("kind", false),
	"desynchronized":             relayInternalVariant[RelayErrorDetailDesynchronized, RelayErrorDetail]("kind", false),
	"store_mismatch":             relayInternalVariant[RelayErrorDetailStoreMismatch, RelayErrorDetail]("kind", false),
	"elicitation_not_pending":    relayInternalVariant[RelayErrorDetailElicitationNotPending, RelayErrorDetail]("kind", false),
	"turn_changed":               relayInternalVariant[RelayErrorDetailTurnChanged, RelayErrorDetail]("kind", false),
}

// UnmarshalRelayErrorDetailJSON decodes the serde-tagged form of RelayErrorDetail.
func UnmarshalRelayErrorDetailJSON(data []byte) (RelayErrorDetail, error) {
	return relayChecked(data, unmarshalRelayErrorDetailJSON)
}

// unmarshalRelayErrorDetailJSON is UnmarshalRelayErrorDetailJSON for data known to be valid JSON.
func unmarshalRelayErrorDetailJSON(data []byte) (RelayErrorDetail, error) {
	name, err := relaySplitInternal(data, "kind")
	body := json.RawMessage(data)
	if err != nil {
		return nil, fmt.Errorf("decode RelayErrorDetail: %w", err)
	}
	decode, ok := relayErrorDetailVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode RelayErrorDetail: unknown variant %q", name)
	}
	return decode(body)
}

// SuspendBusyReason is why a worker refused ReserveSuspendIdle: the work that
// would be lost. Internally tagged by "kind".
//
//sumtype:decl
type SuspendBusyReason interface {
	json.Marshaler
	fmt.Stringer
	isSuspendBusyReason()
}

type SuspendBusyReasonLiveMonitor struct {
	Count       int     `json:"count"`
	Description *string `json:"description"`
}

type SuspendBusyReasonBackgroundTask struct {
	Detail string `json:"detail"`
}

// The variants below carry an optional Detail that replaces the variant's
// fixed text when displayed, so it must read on its own as the reason. Only
// workers that predate it send none.
type SuspendBusyReasonUnknownBackgroundWork struct {
	Detail *string `json:"detail,omitempty"`
}

type SuspendBusyReasonRunningOrStartingTurn struct {
	Detail *string `json:"detail,omitempty"`
}

type SuspendBusyReasonQueuedPrompts struct {
	Count  int     `json:"count"`
	Detail *string `json:"detail,omitempty"`
}

type SuspendBusyReasonUndeliveredMailbox struct {
	Count  int     `json:"count"`
	Detail *string `json:"detail,omitempty"`
}

type SuspendBusyReasonReviewInProgress struct {
	Detail *string `json:"detail,omitempty"`
}

type SuspendBusyReasonActiveCheckpointBarrier struct {
	Detail *string `json:"detail,omitempty"`
}

func (SuspendBusyReasonLiveMonitor) isSuspendBusyReason()             {}
func (SuspendBusyReasonBackgroundTask) isSuspendBusyReason()          {}
func (SuspendBusyReasonUnknownBackgroundWork) isSuspendBusyReason()   {}
func (SuspendBusyReasonRunningOrStartingTurn) isSuspendBusyReason()   {}
func (SuspendBusyReasonQueuedPrompts) isSuspendBusyReason()           {}
func (SuspendBusyReasonUndeliveredMailbox) isSuspendBusyReason()      {}
func (SuspendBusyReasonReviewInProgress) isSuspendBusyReason()        {}
func (SuspendBusyReasonActiveCheckpointBarrier) isSuspendBusyReason() {}

// MarshalJSON writes the serde-tagged form of SuspendBusyReasonLiveMonitor.
func (v SuspendBusyReasonLiveMonitor) MarshalJSON() ([]byte, error) {
	type plain SuspendBusyReasonLiveMonitor
	return relayInternalJSON("kind", "live_monitor", plain(v))
}

// MarshalJSON writes the serde-tagged form of SuspendBusyReasonBackgroundTask.
func (v SuspendBusyReasonBackgroundTask) MarshalJSON() ([]byte, error) {
	type plain SuspendBusyReasonBackgroundTask
	return relayInternalJSON("kind", "background_task", plain(v))
}

// MarshalJSON writes the serde-tagged form of SuspendBusyReasonUnknownBackgroundWork.
func (v SuspendBusyReasonUnknownBackgroundWork) MarshalJSON() ([]byte, error) {
	type plain SuspendBusyReasonUnknownBackgroundWork
	return relayInternalJSON("kind", "unknown_background_work", plain(v))
}

// MarshalJSON writes the serde-tagged form of SuspendBusyReasonRunningOrStartingTurn.
func (v SuspendBusyReasonRunningOrStartingTurn) MarshalJSON() ([]byte, error) {
	type plain SuspendBusyReasonRunningOrStartingTurn
	return relayInternalJSON("kind", "running_or_starting_turn", plain(v))
}

// MarshalJSON writes the serde-tagged form of SuspendBusyReasonQueuedPrompts.
func (v SuspendBusyReasonQueuedPrompts) MarshalJSON() ([]byte, error) {
	type plain SuspendBusyReasonQueuedPrompts
	return relayInternalJSON("kind", "queued_prompts", plain(v))
}

// MarshalJSON writes the serde-tagged form of SuspendBusyReasonUndeliveredMailbox.
func (v SuspendBusyReasonUndeliveredMailbox) MarshalJSON() ([]byte, error) {
	type plain SuspendBusyReasonUndeliveredMailbox
	return relayInternalJSON("kind", "undelivered_mailbox", plain(v))
}

// MarshalJSON writes the serde-tagged form of SuspendBusyReasonReviewInProgress.
func (v SuspendBusyReasonReviewInProgress) MarshalJSON() ([]byte, error) {
	type plain SuspendBusyReasonReviewInProgress
	return relayInternalJSON("kind", "review_in_progress", plain(v))
}

// MarshalJSON writes the serde-tagged form of SuspendBusyReasonActiveCheckpointBarrier.
func (v SuspendBusyReasonActiveCheckpointBarrier) MarshalJSON() ([]byte, error) {
	type plain SuspendBusyReasonActiveCheckpointBarrier
	return relayInternalJSON("kind", "active_checkpoint_barrier", plain(v))
}

// UnmarshalSuspendBusyReasonJSON decodes the serde-tagged form of
// SuspendBusyReason.
func UnmarshalSuspendBusyReasonJSON(data []byte) (SuspendBusyReason, error) {
	return relayChecked(data, unmarshalSuspendBusyReasonJSON)
}

// unmarshalSuspendBusyReasonJSON is UnmarshalSuspendBusyReasonJSON for data known to be valid JSON.
func unmarshalSuspendBusyReasonJSON(data []byte) (SuspendBusyReason, error) {
	name, err := relaySplitInternal(data, "kind")
	if err != nil {
		return nil, fmt.Errorf("decode SuspendBusyReason: %w", err)
	}
	switch name {
	case "live_monitor":
		var v SuspendBusyReasonLiveMonitor
		return v, SerdeDecodeStruct(data, &v, false)
	case "background_task":
		var v SuspendBusyReasonBackgroundTask
		return v, SerdeDecodeStruct(data, &v, false)
	case "unknown_background_work":
		var v SuspendBusyReasonUnknownBackgroundWork
		return v, SerdeDecodeStruct(data, &v, false)
	case "running_or_starting_turn":
		var v SuspendBusyReasonRunningOrStartingTurn
		return v, SerdeDecodeStruct(data, &v, false)
	case "queued_prompts":
		var v SuspendBusyReasonQueuedPrompts
		return v, SerdeDecodeStruct(data, &v, false)
	case "undelivered_mailbox":
		var v SuspendBusyReasonUndeliveredMailbox
		return v, SerdeDecodeStruct(data, &v, false)
	case "review_in_progress":
		var v SuspendBusyReasonReviewInProgress
		return v, SerdeDecodeStruct(data, &v, false)
	case "active_checkpoint_barrier":
		var v SuspendBusyReasonActiveCheckpointBarrier
		return v, SerdeDecodeStruct(data, &v, false)
	}
	return nil, serdeUnknownVariant(name, "live_monitor", "background_task", "unknown_background_work",
		"running_or_starting_turn", "queued_prompts", "undelivered_mailbox", "review_in_progress",
		"active_checkpoint_barrier")
}

func (v SuspendBusyReasonLiveMonitor) String() string { //l10n:ignore the worker's English reason, carried by the relay
	description := ""
	if v.Description != nil {
		description = ": " + *v.Description
	}
	return fmt.Sprintf("%d live monitor(s)%s", v.Count, description)
}

func (v SuspendBusyReasonBackgroundTask) String() string { //l10n:ignore the worker's English reason, carried by the relay
	return "background work: " + v.Detail
}

func (v SuspendBusyReasonUnknownBackgroundWork) String() string { //l10n:ignore the worker's English reason, carried by the relay
	if v.Detail != nil {
		return *v.Detail
	}
	return "background work inventory is unknown"
}

func (v SuspendBusyReasonRunningOrStartingTurn) String() string { //l10n:ignore the worker's English reason, carried by the relay
	if v.Detail != nil {
		return *v.Detail
	}
	return "a turn is running or starting"
}

func (v SuspendBusyReasonQueuedPrompts) String() string { //l10n:ignore the worker's English reason, carried by the relay
	if v.Detail != nil {
		return *v.Detail
	}
	return fmt.Sprintf("%d queued prompt(s)", v.Count)
}

func (v SuspendBusyReasonUndeliveredMailbox) String() string { //l10n:ignore the worker's English reason, carried by the relay
	if v.Detail != nil {
		return *v.Detail
	}
	return fmt.Sprintf("%d undelivered mailbox event(s)", v.Count)
}

func (v SuspendBusyReasonReviewInProgress) String() string { //l10n:ignore the worker's English reason, carried by the relay
	if v.Detail != nil {
		return *v.Detail
	}
	return "a review is in progress"
}

func (v SuspendBusyReasonActiveCheckpointBarrier) String() string { //l10n:ignore the worker's English reason, carried by the relay
	if v.Detail != nil {
		return *v.Detail
	}
	return "a checkpoint barrier is active"
}

// KeepS3KnownFile caches a file hash for a worker scan.
// KeepS3MaxFramePayloadBytes leaves room for relay envelopes within MaxFrameBytes.
const KeepS3MaxFramePayloadBytes = MaxFrameBytes / 4

type KeepS3KnownFile struct {
	Unreadable bool   `json:"unreadable,omitempty"`
	Unstable   bool   `json:"unstable,omitempty"`
	Path       string `json:"path"`
	Size       uint64 `json:"size"`
	MtimeNs    int64  `json:"mtime_ns"`
	CtimeNs    int64  `json:"ctime_ns,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	Inode      uint64 `json:"inode"`
	SHA256     string `json:"sha256"`
}
type KeepS3ScannedFile = KeepS3KnownFile
type KeepS3UploadPart struct {
	PartNumber int    `json:"part_number"`
	Offset     uint64 `json:"offset"`
	Size       uint64 `json:"size"`
	URL        string `json:"url"`
}

func (KeepS3UploadPart) String() string     { return "KeepS3UploadPart{redacted}" } //l10n:ignore debug formatting
func (v KeepS3UploadPart) GoString() string { return v.String() }

type KeepS3UploadItem struct {
	MtimeNs   int64              `json:"mtime_ns,omitempty"`
	CtimeNs   int64              `json:"ctime_ns,omitempty"`
	Inode     uint64             `json:"inode,omitempty"`
	HashState []byte             `json:"hash_state,omitempty"`
	Final     bool               `json:"final,omitempty"`
	Path      string             `json:"path"`
	Size      uint64             `json:"size"`
	SHA256    string             `json:"sha256"`
	URL       string             `json:"url"`
	Parts     []KeepS3UploadPart `json:"parts"`
}

func (v KeepS3UploadItem) MarshalJSON() ([]byte, error) {
	type plain KeepS3UploadItem
	v.Parts = relayNonNil(v.Parts)
	return json.Marshal(plain(v))
}
func (KeepS3UploadItem) String() string     { return "KeepS3UploadItem{redacted}" } //l10n:ignore debug formatting
func (v KeepS3UploadItem) GoString() string { return v.String() }

type KeepS3UploadedPart struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
}
type KeepS3UploadedItem struct {
	HashState []byte               `json:"hash_state,omitempty"`
	Path      string               `json:"path"`
	ETag      string               `json:"etag"`
	Parts     []KeepS3UploadedPart `json:"parts"`
	Changed   bool                 `json:"changed,omitempty"`
}

func (v KeepS3UploadedItem) MarshalJSON() ([]byte, error) {
	type plain KeepS3UploadedItem
	v.Parts = relayNonNil(v.Parts)
	return json.Marshal(plain(v))
}

type RelayRequestKeepS3Scan struct {
	After string            `json:"after,omitempty"`
	Known []KeepS3KnownFile `json:"known"`
}

func (RelayRequestKeepS3Scan) isRelayRequest() {}
func (v RelayRequestKeepS3Scan) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestKeepS3Scan
	v.Known = relayNonNil(v.Known)
	return relayWriteAdjacent(enc, "method", "params", "keep_s3_scan", plain(v))
}
func (v *RelayRequestKeepS3Scan) UnmarshalJSON(data []byte) error {
	type plain RelayRequestKeepS3Scan
	var p plain
	if err := SerdeDecodeStruct(data, &p, false); err != nil {
		return err
	}
	*v = RelayRequestKeepS3Scan(p)
	return nil
}

type RelayRequestKeepS3Upload struct {
	Uploads []KeepS3UploadItem `json:"uploads"`
}

func (RelayRequestKeepS3Upload) isRelayRequest()    {}
func (RelayRequestKeepS3Upload) String() string     { return "RelayRequestKeepS3Upload{redacted}" } //l10n:ignore debug formatting
func (v RelayRequestKeepS3Upload) GoString() string { return v.String() }
func (v RelayRequestKeepS3Upload) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayRequestKeepS3Upload
	v.Uploads = relayNonNil(v.Uploads)
	return relayWriteAdjacent(enc, "method", "params", "keep_s3_upload", plain(v))
}
func (v *RelayRequestKeepS3Upload) UnmarshalJSON(data []byte) error {
	type plain RelayRequestKeepS3Upload
	var p plain
	if err := SerdeDecodeStruct(data, &p, false); err != nil {
		return err
	}
	*v = RelayRequestKeepS3Upload(p)
	return nil
}

type RelayResponsePayloadKeepS3Scanned struct {
	RootID          string              `json:"root_id,omitempty"`
	SkippedInvalid  uint64              `json:"skipped_invalid,omitempty"`
	Truncated       bool                `json:"truncated,omitempty"`
	Files           []KeepS3ScannedFile `json:"files"`
	SkippedSymlinks uint64              `json:"skipped_symlinks"`
}

func (RelayResponsePayloadKeepS3Scanned) isRelayResponsePayload() {}
func (v RelayResponsePayloadKeepS3Scanned) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadKeepS3Scanned
	v.Files = relayNonNil(v.Files)
	return relayWriteAdjacent(enc, "type", "data", "keep_s3_scanned", plain(v))
}
func (v *RelayResponsePayloadKeepS3Scanned) UnmarshalJSON(data []byte) error {
	type plain RelayResponsePayloadKeepS3Scanned
	var p plain
	if err := SerdeDecodeStruct(data, &p, false); err != nil {
		return err
	}
	*v = RelayResponsePayloadKeepS3Scanned(p)
	return nil
}

type RelayResponsePayloadKeepS3Uploaded struct {
	Uploads []KeepS3UploadedItem `json:"uploads"`
}

func (RelayResponsePayloadKeepS3Uploaded) isRelayResponsePayload() {}
func (v RelayResponsePayloadKeepS3Uploaded) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayResponsePayloadKeepS3Uploaded
	v.Uploads = relayNonNil(v.Uploads)
	return relayWriteAdjacent(enc, "type", "data", "keep_s3_uploaded", plain(v))
}
func (v *RelayResponsePayloadKeepS3Uploaded) UnmarshalJSON(data []byte) error {
	type plain RelayResponsePayloadKeepS3Uploaded
	var p plain
	if err := SerdeDecodeStruct(data, &p, false); err != nil {
		return err
	}
	*v = RelayResponsePayloadKeepS3Uploaded(p)
	return nil
}

func (v *KeepS3KnownFile) UnmarshalJSON(data []byte) error {
	type plain KeepS3KnownFile
	var p plain
	if err := SerdeDecodeStruct(data, &p, false); err != nil {
		return err
	}
	*v = KeepS3KnownFile(p)
	return nil
}
func (v *KeepS3UploadPart) UnmarshalJSON(data []byte) error {
	type plain KeepS3UploadPart
	var p plain
	if err := SerdeDecodeStruct(data, &p, false); err != nil {
		return err
	}
	*v = KeepS3UploadPart(p)
	return nil
}
func (v *KeepS3UploadItem) UnmarshalJSON(data []byte) error {
	type plain KeepS3UploadItem
	var p plain
	if err := SerdeDecodeStruct(data, &p, false); err != nil {
		return err
	}
	*v = KeepS3UploadItem(p)
	return nil
}
func (v *KeepS3UploadedPart) UnmarshalJSON(data []byte) error {
	type plain KeepS3UploadedPart
	var p plain
	if err := SerdeDecodeStruct(data, &p, false); err != nil {
		return err
	}
	*v = KeepS3UploadedPart(p)
	return nil
}
func (v *KeepS3UploadedItem) UnmarshalJSON(data []byte) error {
	type plain KeepS3UploadedItem
	var p plain
	if err := SerdeDecodeStruct(data, &p, false); err != nil {
		return err
	}
	*v = KeepS3UploadedItem(p)
	return nil
}

func (v KeepS3UploadPart) LogValue() slog.Value { return slog.StringValue(v.String()) }

func (v KeepS3UploadItem) LogValue() slog.Value { return slog.StringValue(v.String()) }

func (v RelayRequestKeepS3Upload) LogValue() slog.Value { return slog.StringValue(v.String()) }
