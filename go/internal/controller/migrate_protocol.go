// Port of mj-controller/src/migrate/protocol.rs.

// The stream protocol between `mj migrate` (source) and `mj migrate-receive`
// (destination).
//
// A frame is a `u32` big-endian length followed by that many bytes: a `u32`
// big-endian JSON header length, the JSON header, then a raw payload. The
// payload carries compressed file or block bytes, so file data is never
// base64-encoded. A frame never exceeds [`MAX_FRAME_BYTES`].
//
// Only three requests move data: `PutFile` (start, chunks, end), `PatchBlocks`
// (begin, blocks, end) and `RemoveFile`. Everything else is control.

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const ProtocolVersion uint32 = 1

// The largest frame either side accepts, and the bound on what it allocates for one.
const MaxFrameBytes int = 8 * 1024 * 1024

// Database block and file chunk size. A compressed block never exceeds
// `MAX_FRAME_BYTES`: zstd's worst case is the input plus a small fraction.
const BlockBytes int = 1024 * 1024

const ZstdLevel int32 = 1

// The sender reads acknowledgements once this many are outstanding. An
// acknowledgement frame is about thirty bytes, so a full window stays far
// below the smallest pipe buffer (4 KiB) and the receiver never blocks writing
// one while the sender is blocked writing data.
const AckWindow int = 64

// Digests and entries per manifest page, chosen so a page stays well under
// `MAX_FRAME_BYTES` (32-byte digests, short JSON entries).
const ManifestPageItems int = 4096

// serdeEnumVariantError is serde's message for a tag naming no variant of an
// enum.
func serdeEnumVariantError(name string, variants ...string) error {
	quoted := make([]string, len(variants))
	for i, variant := range variants {
		quoted[i] = "`" + variant + "`"
	}
	expected := quoted[0]
	switch len(quoted) {
	case 1:
	case 2:
		expected = quoted[0] + " or " + quoted[1]
	default:
		expected = "one of " + strings.Join(quoted, ", ")
	}
	return fmt.Errorf("unknown variant `%s`, expected %s", name, expected)
}

// serdeUnitEnumUnmarshal decodes a JSON string naming one variant of a unit
// enum, as serde does.
func serdeUnitEnumUnmarshal(data []byte, variants ...string) (string, error) {
	var name string
	if err := json.Unmarshal(data, &name); err != nil {
		return "", fmt.Errorf("invalid type: expected a variant name: %w", err)
	}
	if !slices.Contains(variants, name) {
		return "", serdeEnumVariantError(name, variants...)
	}
	return name, nil
}

// Rust: #[serde(rename_all = "snake_case")]
type TransferScope string

const (
	// Under the destination data directory.
	TransferScopeData TransferScope = "data"
	// Under the destination configuration directory.
	TransferScopeConfig TransferScope = "config"
	// Beside the destination SessionWiki index.
	TransferScopeSessionWiki TransferScope = "session_wiki"
	// Under the destination user's home directory.
	TransferScopeHome TransferScope = "home"
)

func (s *TransferScope) UnmarshalJSON(data []byte) error {
	name, err := serdeUnitEnumUnmarshal(data, "data", "config", "session_wiki", "home")
	if err != nil {
		return err
	}
	*s = TransferScope(name)
	return nil
}

// Rust: #[serde(rename_all = "snake_case")]
type DbTarget string

const (
	// `mj.sqlite3`
	DbTargetMain DbTarget = "main"
	// SessionWiki's `index.db`
	DbTargetSessionWiki DbTarget = "session_wiki"
)

func (d *DbTarget) UnmarshalJSON(data []byte) error {
	name, err := serdeUnitEnumUnmarshal(data, "main", "session_wiki")
	if err != nil {
		return err
	}
	*d = DbTarget(name)
	return nil
}

// serdeTagged encodes a variant of an internally tagged enum as serde does:
// the tag member first, then the members of the variant's content, which is a
// struct (a struct variant, or the struct a newtype variant holds).
func serdeTagged(tag string, variant string, content any) ([]byte, error) {
	body := []byte("{}")
	if content != nil {
		encoded, err := core.SerdeJSON(content)
		if err != nil {
			return nil, err
		}
		if len(encoded) == 0 || encoded[0] != '{' {
			return nil, fmt.Errorf("cannot serialize the %s variant: its content is not a struct", variant)
		}
		body = encoded
	}
	head, err := core.SerdeJSON(map[string]string{tag: variant})
	if err != nil {
		return nil, err
	}
	if len(body) <= 2 {
		return head, nil
	}
	// head is {"tag":"variant"} and body {"member":...}: join the members.
	joined := make([]byte, 0, len(head)+len(body))
	joined = append(joined, head[:len(head)-1]...)
	joined = append(joined, ',')
	joined = append(joined, body[1:]...)
	return joined, nil
}

// serdeTagName reads the tag of an internally tagged enum's object.
func serdeTagName(data []byte, tag string) (string, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		if syntax := core.SerdeJSONValueError(data); syntax != nil {
			return "", syntax
		}
		return "", fmt.Errorf("invalid type: expected internally tagged enum: %w", err)
	}
	raw, found := members[tag]
	if !found {
		return "", fmt.Errorf("missing field `%s`", tag)
	}
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return "", fmt.Errorf("invalid type for `%s`: expected a string: %w", tag, err)
	}
	return name, nil
}

// Rust: #[serde(tag = "kind", rename_all = "snake_case")]
//
//sumtype:decl
type FileKind interface{ isFileKind() }

type FileKindRegular struct {
	Size    uint64 `json:"size"`
	Mode    uint32 `json:"mode"`
	MtimeNs int64  `json:"mtime_ns"`
}

type FileKindSymlink struct {
	Target string `json:"target"`
}

type FileKindDirectory struct {
	Mode uint32 `json:"mode"`
}

func (FileKindRegular) isFileKind()   {}
func (FileKindSymlink) isFileKind()   {}
func (FileKindDirectory) isFileKind() {}

func (k FileKindRegular) MarshalJSON() ([]byte, error) {
	type plain FileKindRegular
	return serdeTagged("kind", "regular", plain(k))
}

func (k FileKindSymlink) MarshalJSON() ([]byte, error) {
	type plain FileKindSymlink
	return serdeTagged("kind", "symlink", plain(k))
}

func (k FileKindDirectory) MarshalJSON() ([]byte, error) {
	type plain FileKindDirectory
	return serdeTagged("kind", "directory", plain(k))
}

// UnmarshalFileKind decodes a [`FileKind`] as serde's derived internally
// tagged Deserialize does.
func UnmarshalFileKind(data []byte) (FileKind, error) {
	name, err := serdeTagName(data, "kind")
	if err != nil {
		return nil, err
	}
	switch name {
	case "regular":
		var kind FileKindRegular
		err = core.SerdeDecodeStruct(data, &kind, false)
		return kind, err
	case "symlink":
		var kind FileKindSymlink
		err = core.SerdeDecodeStruct(data, &kind, false)
		return kind, err
	case "directory":
		var kind FileKindDirectory
		err = core.SerdeDecodeStruct(data, &kind, false)
		return kind, err
	}
	return nil, serdeEnumVariantError(name, "regular", "symlink", "directory")
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type Hello struct {
	MjVersion       string `json:"mj_version"`
	SchemaVersion   int64  `json:"schema_version"`
	ProtocolVersion uint32 `json:"protocol_version"`
	OSFamily        string `json:"os_family"`
}

func (h *Hello) UnmarshalJSON(data []byte) error {
	type plain Hello
	return core.SerdeDecodeStruct(data, (*plain)(h), false)
}

// Rust: #[serde(tag = "status", rename_all = "snake_case")]
//
//sumtype:decl
type DestinationStatus interface{ isDestinationStatus() }

type DestinationStatusEmpty struct{}

type DestinationStatusExistingStore struct {
	HasDb     bool `json:"has_db"`
	HasConfig bool `json:"has_config"`
}

type DestinationStatusContainerDaemon struct{}

// An earlier `CommitPublication` began and did not finish.
type DestinationStatusResumablePublication struct {
	ExpectedFence store.StoreFenceRecord `json:"expected_fence"`
}

func (DestinationStatusEmpty) isDestinationStatus()                {}
func (DestinationStatusExistingStore) isDestinationStatus()        {}
func (DestinationStatusContainerDaemon) isDestinationStatus()      {}
func (DestinationStatusResumablePublication) isDestinationStatus() {}

func (DestinationStatusEmpty) MarshalJSON() ([]byte, error) {
	return serdeTagged("status", "empty", nil)
}

func (s DestinationStatusExistingStore) MarshalJSON() ([]byte, error) {
	type plain DestinationStatusExistingStore
	return serdeTagged("status", "existing_store", plain(s))
}

func (DestinationStatusContainerDaemon) MarshalJSON() ([]byte, error) {
	return serdeTagged("status", "container_daemon", nil)
}

func (s DestinationStatusResumablePublication) MarshalJSON() ([]byte, error) {
	type plain DestinationStatusResumablePublication
	return serdeTagged("status", "resumable_publication", plain(s))
}

// UnmarshalDestinationStatus decodes a [`DestinationStatus`] as serde's
// derived internally tagged Deserialize does.
func UnmarshalDestinationStatus(data []byte) (DestinationStatus, error) {
	name, err := serdeTagName(data, "status")
	if err != nil {
		return nil, err
	}
	switch name {
	case "empty":
		return DestinationStatusEmpty{}, nil
	case "existing_store":
		var status DestinationStatusExistingStore
		err = core.SerdeDecodeStruct(data, &status, false)
		return status, err
	case "container_daemon":
		return DestinationStatusContainerDaemon{}, nil
	case "resumable_publication":
		var status DestinationStatusResumablePublication
		err = core.SerdeDecodeStruct(data, &status, false)
		return status, err
	}
	return nil, serdeEnumVariantError(name, "empty", "existing_store", "container_daemon", "resumable_publication")
}

// Rust: #[serde(rename_all = "snake_case")]
type SessionWikiStatus string

const (
	SessionWikiStatusAbsent   SessionWikiStatus = "absent"
	SessionWikiStatusExisting SessionWikiStatus = "existing"
)

func (s *SessionWikiStatus) UnmarshalJSON(data []byte) error {
	name, err := serdeUnitEnumUnmarshal(data, "absent", "existing")
	if err != nil {
		return err
	}
	*s = SessionWikiStatus(name)
	return nil
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type HelloAck struct {
	StageID                   *string           `json:"stage_id"` // serde(default)
	MjVersion                 string            `json:"mj_version"`
	SchemaVersion             int64             `json:"schema_version"`
	ProtocolVersion           uint32            `json:"protocol_version"`
	OSFamily                  string            `json:"os_family"`
	HomeDir                   string            `json:"home_dir"`
	DataDir                   string            `json:"data_dir"`
	ConfigDir                 string            `json:"config_dir"`
	SharedRoots               bool              `json:"shared_roots"`
	reportsSharedRoots        bool              // Older receivers cannot rewrite data aliases.
	SessionwikiDb             string            `json:"sessionwiki_db"`
	DestinationStatus         DestinationStatus `json:"destination_status"`
	SessionwikiStatus         SessionWikiStatus `json:"sessionwiki_status"`
	AvailableBytesData        *uint64           `json:"available_bytes_data"`
	AvailableBytesConfig      *uint64           `json:"available_bytes_config"`
	AvailableBytesSessionwiki *uint64           `json:"available_bytes_sessionwiki"`
	StagedBytesData           uint64            `json:"staged_bytes_data" serde:"default"`
	StagedBytesConfig         uint64            `json:"staged_bytes_config" serde:"default"`
	StagedBytesSessionwiki    uint64            `json:"staged_bytes_sessionwiki" serde:"default"`
}

func (a *HelloAck) UnmarshalJSON(data []byte) error {
	type wire struct {
		StageID                   *string           `json:"stage_id"`
		MjVersion                 string            `json:"mj_version"`
		SchemaVersion             int64             `json:"schema_version"`
		ProtocolVersion           uint32            `json:"protocol_version"`
		OSFamily                  string            `json:"os_family"`
		HomeDir                   string            `json:"home_dir"`
		DataDir                   string            `json:"data_dir"`
		ConfigDir                 string            `json:"config_dir"`
		SharedRoots               *bool             `json:"shared_roots"`
		SessionwikiDb             string            `json:"sessionwiki_db"`
		DestinationStatus         json.RawMessage   `json:"destination_status"`
		SessionwikiStatus         SessionWikiStatus `json:"sessionwiki_status"`
		AvailableBytesData        *uint64           `json:"available_bytes_data"`
		AvailableBytesConfig      *uint64           `json:"available_bytes_config"`
		AvailableBytesSessionwiki *uint64           `json:"available_bytes_sessionwiki"`
		StagedBytesData           uint64            `json:"staged_bytes_data" serde:"default"`
		StagedBytesConfig         uint64            `json:"staged_bytes_config" serde:"default"`
		StagedBytesSessionwiki    uint64            `json:"staged_bytes_sessionwiki" serde:"default"`
	}
	var decoded wire
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	status, err := UnmarshalDestinationStatus(decoded.DestinationStatus)
	if err != nil {
		return err
	}
	*a = HelloAck{
		SharedRoots:               decoded.SharedRoots != nil && *decoded.SharedRoots,
		reportsSharedRoots:        decoded.SharedRoots != nil,
		StageID:                   decoded.StageID,
		MjVersion:                 decoded.MjVersion,
		SchemaVersion:             decoded.SchemaVersion,
		ProtocolVersion:           decoded.ProtocolVersion,
		OSFamily:                  decoded.OSFamily,
		HomeDir:                   decoded.HomeDir,
		DataDir:                   decoded.DataDir,
		ConfigDir:                 decoded.ConfigDir,
		SessionwikiDb:             decoded.SessionwikiDb,
		DestinationStatus:         status,
		SessionwikiStatus:         decoded.SessionwikiStatus,
		AvailableBytesData:        decoded.AvailableBytesData,
		AvailableBytesConfig:      decoded.AvailableBytesConfig,
		AvailableBytesSessionwiki: decoded.AvailableBytesSessionwiki,
		StagedBytesData:           decoded.StagedBytesData,
		StagedBytesConfig:         decoded.StagedBytesConfig,
		StagedBytesSessionwiki:    decoded.StagedBytesSessionwiki,
	}
	return nil
}

// Probe SSH from the destination, using the OpenSSH configuration and keys
// effective there.
//
// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type ProbeSshRequest struct {
	// Avoid writing SSH host-key files during a dry run.
	ReadOnly   bool             `json:"read_only,omitempty"` // serde(skip_serializing_if = std::ops::Not::not, default)
	Source     *SourceProbe     `json:"source"`
	ThirdHosts []core.SshTarget `json:"third_hosts"`
}

func (p *ProbeSshRequest) UnmarshalJSON(data []byte) error {
	type plain ProbeSshRequest
	return core.SerdeDecodeStruct(data, (*plain)(p), false)
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type SourceProbe struct {
	SSH              core.SshTarget `json:"ssh"`
	DataRoot         string         `json:"data_root"`
	ExpectedIdentity string         `json:"expected_identity"`
	Engines          []string       `json:"engines"`
}

func (s *SourceProbe) UnmarshalJSON(data []byte) error {
	type plain SourceProbe
	return core.SerdeDecodeStruct(data, (*plain)(s), false)
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type ProbeSshAck struct {
	// The user name the destination reached on the source.
	SourceUser *string `json:"source_user"`
	// One message per probe that failed.
	Failures []string `json:"failures"`
}

func (p *ProbeSshAck) UnmarshalJSON(data []byte) error {
	type plain ProbeSshAck
	return core.SerdeDecodeStruct(data, (*plain)(p), false)
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type StagedEntry struct {
	Scope   TransferScope `json:"scope"`
	RelPath string        `json:"rel_path"`
	Kind    FileKind      `json:"kind"`
	// Present only when the request asked for file hashes.
	SHA256 *string `json:"sha256"`
}

func (e *StagedEntry) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Scope   TransferScope   `json:"scope"`
		RelPath string          `json:"rel_path"`
		Kind    json.RawMessage `json:"kind"`
		SHA256  *string         `json:"sha256"`
	}
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	kind, err := UnmarshalFileKind(decoded.Kind)
	if err != nil {
		return err
	}
	*e = StagedEntry{Scope: decoded.Scope, RelPath: decoded.RelPath, Kind: kind, SHA256: decoded.SHA256}
	return nil
}

// One page of a staging manifest. Digests, when present, are the 32-byte
// SHA-256 of consecutive 1 MiB blocks of `target` starting at `first_block`,
// concatenated in the frame payload.
//
// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type ManifestPage struct {
	StageID *string       `json:"stage_id"` // serde(default)
	Entries []StagedEntry `json:"entries"`
	Blocks  *BlockPage    `json:"blocks"`
	Last    bool          `json:"last"`
}

func (m *ManifestPage) UnmarshalJSON(data []byte) error {
	type plain ManifestPage
	return core.SerdeDecodeStruct(data, (*plain)(m), false)
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type BlockPage struct {
	Target     DbTarget `json:"target"`
	TotalSize  uint64   `json:"total_size"`
	FirstBlock uint64   `json:"first_block"`
}

func (b *BlockPage) UnmarshalJSON(data []byte) error {
	type plain BlockPage
	return core.SerdeDecodeStruct(data, (*plain)(b), false)
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type HomeTarget struct {
	// Relative to the destination home directory.
	RelPath string `json:"rel_path"`
	// A single credential file, published with mode 0600.
	Private bool `json:"private"`
}

func (h *HomeTarget) UnmarshalJSON(data []byte) error {
	type plain HomeTarget
	return core.SerdeDecodeStruct(data, (*plain)(h), false)
}

// Rust derives: Debug, Clone, Serialize, Deserialize
type CommitPublication struct {
	RewriteSpec          store.MigrationRewriteSpec `json:"rewrite_spec"`
	ConfigRewriteSpec    StagedConfigRewriteSpec    `json:"config_rewrite_spec"`
	HomeTargets          []HomeTarget               `json:"home_targets"`
	MigrateSessionwiki   bool                       `json:"migrate_sessionwiki"`
	OverwriteSessionwiki bool                       `json:"overwrite_sessionwiki"`
	StartDaemon          bool                       `json:"start_daemon"`
}

func (c *CommitPublication) UnmarshalJSON(data []byte) error {
	type plain CommitPublication
	return core.SerdeDecodeStruct(data, (*plain)(c), false)
}

// Rust derives: Debug, Clone, Default, Serialize, Deserialize
type PublicationSummary struct {
	Store       store.StoreRewriteSummary `json:"store"`
	HomeTargets int                       `json:"home_targets"`
	DataEntries int                       `json:"data_entries"`
	Sessionwiki bool                      `json:"sessionwiki"`
	Warnings    []string                  `json:"warnings"`
}

func (s *PublicationSummary) UnmarshalJSON(data []byte) error {
	type plain PublicationSummary
	return core.SerdeDecodeStruct(data, (*plain)(s), false)
}

// Rust: #[serde(tag = "outcome", rename_all = "snake_case")]
//
//sumtype:decl
type CommitPublicationAck interface{ isCommitPublicationAck() }

// The destination store is unfenced. The source must stay fenced.
type CommitPublicationAckActivated struct {
	Summary       PublicationSummary `json:"summary"`
	DaemonStarted bool               `json:"daemon_started"`
}

// Nothing was activated; the destination store is still fenced or absent.
type CommitPublicationAckFailedBeforeCommit struct {
	Error string `json:"error"`
}

func (CommitPublicationAckActivated) isCommitPublicationAck()          {}
func (CommitPublicationAckFailedBeforeCommit) isCommitPublicationAck() {}

func (a CommitPublicationAckActivated) MarshalJSON() ([]byte, error) {
	type plain CommitPublicationAckActivated
	return serdeTagged("outcome", "activated", plain(a))
}

func (a CommitPublicationAckFailedBeforeCommit) MarshalJSON() ([]byte, error) {
	type plain CommitPublicationAckFailedBeforeCommit
	return serdeTagged("outcome", "failed_before_commit", plain(a))
}

// UnmarshalCommitPublicationAck decodes a [`CommitPublicationAck`] as serde's
// derived internally tagged Deserialize does.
func UnmarshalCommitPublicationAck(data []byte) (CommitPublicationAck, error) {
	name, err := serdeTagName(data, "outcome")
	if err != nil {
		return nil, err
	}
	switch name {
	case "activated":
		var ack CommitPublicationAckActivated
		err = core.SerdeDecodeStruct(data, &ack, false)
		return ack, err
	case "failed_before_commit":
		var ack CommitPublicationAckFailedBeforeCommit
		err = core.SerdeDecodeStruct(data, &ack, false)
		return ack, err
	}
	return nil, serdeEnumVariantError(name, "activated", "failed_before_commit")
}

// Rust: #[serde(tag = "type", rename_all = "snake_case")]
//
//sumtype:decl
type Request interface{ isRequest() }

type RequestHello struct {
	Value Hello `json:"0"`
}

type RequestProbePaths struct {
	Paths []string `json:"paths"`
}

type RequestProbeSsh struct {
	Value ProbeSshRequest `json:"0"`
}

type RequestStageManifest struct {
	// Include the staged file list.
	Files bool `json:"files"`
	// Compute whole-file SHA-256 for staged regular files.
	HashFiles bool `json:"hash_files"`
	// Databases whose staged 1 MiB block digests are wanted.
	Blocks []DbTarget `json:"blocks"`
}

// Regular files continue with `PutFileChunk` and `PutFileEnd`; symlinks
// and directories are complete in this request.
type RequestPutFileStart struct {
	Scope   TransferScope `json:"scope"`
	RelPath string        `json:"rel_path"`
	Kind    FileKind      `json:"kind"`
}

// The payload is zstd-compressed; `raw_len` is its decompressed length.
type RequestPutFileChunk struct {
	RawLen uint32 `json:"raw_len"`
}

type RequestPutFileEnd struct {
	SHA256 string `json:"sha256"`
}

type RequestPatchBlocksBegin struct {
	Target    DbTarget `json:"target"`
	TotalSize uint64   `json:"total_size"`
}

// The payload is the zstd-compressed block.
type RequestPatchBlock struct {
	Index  uint64 `json:"index"`
	RawLen uint32 `json:"raw_len"`
	SHA256 string `json:"sha256"`
}

type RequestPatchBlocksEnd struct{}

type RequestRemoveFile struct {
	Scope   TransferScope `json:"scope"`
	RelPath string        `json:"rel_path"`
}

type RequestCommitPublication struct {
	Value *CommitPublication `json:"0"`
}

type RequestDone struct{}

func (RequestHello) isRequest()             {}
func (RequestProbePaths) isRequest()        {}
func (RequestProbeSsh) isRequest()          {}
func (RequestStageManifest) isRequest()     {}
func (RequestPutFileStart) isRequest()      {}
func (RequestPutFileChunk) isRequest()      {}
func (RequestPutFileEnd) isRequest()        {}
func (RequestPatchBlocksBegin) isRequest()  {}
func (RequestPatchBlock) isRequest()        {}
func (RequestPatchBlocksEnd) isRequest()    {}
func (RequestRemoveFile) isRequest()        {}
func (RequestCommitPublication) isRequest() {}
func (RequestDone) isRequest()              {}

func (r RequestHello) MarshalJSON() ([]byte, error) { return serdeTagged("type", "hello", r.Value) }

func (r RequestProbePaths) MarshalJSON() ([]byte, error) {
	type plain RequestProbePaths
	return serdeTagged("type", "probe_paths", plain(r))
}

func (r RequestProbeSsh) MarshalJSON() ([]byte, error) {
	return serdeTagged("type", "probe_ssh", r.Value)
}

func (r RequestStageManifest) MarshalJSON() ([]byte, error) {
	type plain RequestStageManifest
	return serdeTagged("type", "stage_manifest", plain(r))
}

func (r RequestPutFileStart) MarshalJSON() ([]byte, error) {
	type plain RequestPutFileStart
	return serdeTagged("type", "put_file_start", plain(r))
}

func (r RequestPutFileChunk) MarshalJSON() ([]byte, error) {
	type plain RequestPutFileChunk
	return serdeTagged("type", "put_file_chunk", plain(r))
}

func (r RequestPutFileEnd) MarshalJSON() ([]byte, error) {
	type plain RequestPutFileEnd
	return serdeTagged("type", "put_file_end", plain(r))
}

func (r RequestPatchBlocksBegin) MarshalJSON() ([]byte, error) {
	type plain RequestPatchBlocksBegin
	return serdeTagged("type", "patch_blocks_begin", plain(r))
}

func (r RequestPatchBlock) MarshalJSON() ([]byte, error) {
	type plain RequestPatchBlock
	return serdeTagged("type", "patch_block", plain(r))
}

func (RequestPatchBlocksEnd) MarshalJSON() ([]byte, error) {
	return serdeTagged("type", "patch_blocks_end", nil)
}

func (r RequestRemoveFile) MarshalJSON() ([]byte, error) {
	type plain RequestRemoveFile
	return serdeTagged("type", "remove_file", plain(r))
}

func (r RequestCommitPublication) MarshalJSON() ([]byte, error) {
	return serdeTagged("type", "commit_publication", r.Value)
}

func (RequestDone) MarshalJSON() ([]byte, error) { return serdeTagged("type", "done", nil) }

func (r *RequestPutFileStart) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Scope   TransferScope   `json:"scope"`
		RelPath string          `json:"rel_path"`
		Kind    json.RawMessage `json:"kind"`
	}
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	kind, err := UnmarshalFileKind(decoded.Kind)
	if err != nil {
		return err
	}
	*r = RequestPutFileStart{Scope: decoded.Scope, RelPath: decoded.RelPath, Kind: kind}
	return nil
}

// UnmarshalRequest decodes a [`Request`] as serde's derived internally tagged
// Deserialize does.
func UnmarshalRequest(data []byte) (Request, error) {
	name, err := serdeTagName(data, "type")
	if err != nil {
		return nil, err
	}
	// A newtype variant holds the struct its members are flattened from.
	switch name {
	case "hello":
		var hello Hello
		err = core.SerdeDecodeStruct(data, &hello, false)
		return RequestHello{Value: hello}, err
	case "probe_paths":
		var request RequestProbePaths
		err = core.SerdeDecodeStruct(data, &request, false)
		return request, err
	case "probe_ssh":
		var probe ProbeSshRequest
		err = core.SerdeDecodeStruct(data, &probe, false)
		return RequestProbeSsh{Value: probe}, err
	case "stage_manifest":
		var request RequestStageManifest
		err = core.SerdeDecodeStruct(data, &request, false)
		return request, err
	case "put_file_start":
		var request RequestPutFileStart
		err = request.UnmarshalJSON(data)
		return request, err
	case "put_file_chunk":
		var request RequestPutFileChunk
		err = core.SerdeDecodeStruct(data, &request, false)
		return request, err
	case "put_file_end":
		var request RequestPutFileEnd
		err = core.SerdeDecodeStruct(data, &request, false)
		return request, err
	case "patch_blocks_begin":
		var request RequestPatchBlocksBegin
		err = core.SerdeDecodeStruct(data, &request, false)
		return request, err
	case "patch_block":
		var request RequestPatchBlock
		err = core.SerdeDecodeStruct(data, &request, false)
		return request, err
	case "patch_blocks_end":
		return RequestPatchBlocksEnd{}, nil
	case "remove_file":
		var request RequestRemoveFile
		err = core.SerdeDecodeStruct(data, &request, false)
		return request, err
	case "commit_publication":
		commit := new(CommitPublication)
		err = core.SerdeDecodeStruct(data, commit, false)
		return RequestCommitPublication{Value: commit}, err
	case "done":
		return RequestDone{}, nil
	}
	return nil, serdeEnumVariantError(name, "hello", "probe_paths", "probe_ssh", "stage_manifest",
		"put_file_start", "put_file_chunk", "put_file_end", "patch_blocks_begin", "patch_block",
		"patch_blocks_end", "remove_file", "commit_publication", "done")
}

// Rust: #[serde(tag = "type", rename_all = "snake_case")]
//
//sumtype:decl
type Response interface{ isResponse() }

type ResponseHelloAck struct {
	Value *HelloAck `json:"0"`
}

type ResponseProbePathsAck struct {
	Exists map[string]bool `json:"exists"`
}

type ResponseProbeSshAck struct {
	Value ProbeSshAck `json:"0"`
}

type ResponseStageManifestAck struct {
	Value ManifestPage `json:"0"`
}

type ResponseAck struct{}

type ResponseCommitPublicationAck struct {
	Value CommitPublicationAck `json:"0"`
}

type ResponseDoneAck struct{}

// The request failed and the destination ends the stream.
type ResponseError struct {
	Message string `json:"message"`
}

func (ResponseHelloAck) isResponse()             {}
func (ResponseProbePathsAck) isResponse()        {}
func (ResponseProbeSshAck) isResponse()          {}
func (ResponseStageManifestAck) isResponse()     {}
func (ResponseAck) isResponse()                  {}
func (ResponseCommitPublicationAck) isResponse() {}
func (ResponseDoneAck) isResponse()              {}
func (ResponseError) isResponse()                {}

func (r ResponseHelloAck) MarshalJSON() ([]byte, error) {
	return serdeTagged("type", "hello_ack", r.Value)
}

// MarshalJSON writes the map as serde writes a `BTreeMap<PathBuf, bool>`: in
// `Path` order, and `{}` when empty.
func (r ResponseProbePathsAck) MarshalJSON() ([]byte, error) {
	paths := make([]string, 0, len(r.Exists))
	for path := range r.Exists {
		paths = append(paths, path)
	}
	slices.SortFunc(paths, core.ComparePaths)
	var exists bytes.Buffer
	exists.WriteByte('{')
	for i, path := range paths {
		if i > 0 {
			exists.WriteByte(',')
		}
		key, err := core.SerdeJSON(path)
		if err != nil {
			return nil, err
		}
		exists.Write(key)
		exists.WriteByte(':')
		if r.Exists[path] {
			exists.WriteString("true")
		} else {
			exists.WriteString("false")
		}
	}
	exists.WriteByte('}')
	head, err := core.SerdeJSON(map[string]string{"type": "probe_paths_ack"})
	if err != nil {
		return nil, err
	}
	encoded := append(head[:len(head)-1:len(head)-1], []byte(`,"exists":`)...)
	encoded = append(encoded, exists.Bytes()...)
	return append(encoded, '}'), nil
}

func (r ResponseProbeSshAck) MarshalJSON() ([]byte, error) {
	return serdeTagged("type", "probe_ssh_ack", r.Value)
}

func (r ResponseStageManifestAck) MarshalJSON() ([]byte, error) {
	return serdeTagged("type", "stage_manifest_ack", r.Value)
}

func (ResponseAck) MarshalJSON() ([]byte, error) { return serdeTagged("type", "ack", nil) }

func (r ResponseCommitPublicationAck) MarshalJSON() ([]byte, error) {
	// A newtype variant of an internally tagged enum holding another
	// internally tagged enum: both tags appear, the outer one first.
	return serdeTagged("type", "commit_publication_ack", r.Value)
}

func (ResponseDoneAck) MarshalJSON() ([]byte, error) { return serdeTagged("type", "done_ack", nil) }

func (r ResponseError) MarshalJSON() ([]byte, error) {
	type plain ResponseError
	return serdeTagged("type", "error", plain(r))
}

// UnmarshalResponse decodes a [`Response`] as serde's derived internally
// tagged Deserialize does.
func UnmarshalResponse(data []byte) (Response, error) {
	name, err := serdeTagName(data, "type")
	if err != nil {
		return nil, err
	}
	switch name {
	case "hello_ack":
		ack := new(HelloAck)
		err = ack.UnmarshalJSON(data)
		return ResponseHelloAck{Value: ack}, err
	case "probe_paths_ack":
		var ack struct {
			Exists map[string]bool `json:"exists"`
		}
		err = core.SerdeDecodeStruct(data, &ack, false)
		return ResponseProbePathsAck{Exists: ack.Exists}, err
	case "probe_ssh_ack":
		var ack ProbeSshAck
		err = core.SerdeDecodeStruct(data, &ack, false)
		return ResponseProbeSshAck{Value: ack}, err
	case "stage_manifest_ack":
		var page ManifestPage
		err = page.UnmarshalJSON(data)
		return ResponseStageManifestAck{Value: page}, err
	case "ack":
		return ResponseAck{}, nil
	case "commit_publication_ack":
		ack, err := UnmarshalCommitPublicationAck(data)
		return ResponseCommitPublicationAck{Value: ack}, err
	case "done_ack":
		return ResponseDoneAck{}, nil
	case "error":
		var response ResponseError
		err = core.SerdeDecodeStruct(data, &response, false)
		return response, err
	}
	return nil, serdeEnumVariantError(name, "hello_ack", "probe_paths_ack", "probe_ssh_ack",
		"stage_manifest_ack", "ack", "commit_publication_ack", "done_ack", "error")
}

// Reject any relative path that is not made only of plain names: `..`, `.`,
// root, prefixes and empty paths could all leave the directory a path is
// meant to stay inside.
func ValidateRelativePath(path string) error {
	if path == "" {
		return errors.New("empty relative path")
	}
	for _, component := range core.PathComponentTexts(path) {
		if !component.Normal {
			return fmt.Errorf("path escapes its directory: %s", path)
		}
		if !utf8.ValidString(component.Text) || strings.ContainsRune(component.Text, 0) {
			return fmt.Errorf("path component is not valid text: %s", path)
		}
	}
	return nil
}

func SHA256Hex(bytesArg []byte) string {
	digest := sha256.Sum256(bytesArg)
	return Hex(digest[:])
}

func Hex(bytesArg []byte) string {
	return core.LowerHex(bytesArg)
}

// zstdTransfer holds the process-wide zstd codecs. Both are safe for
// concurrent use through EncodeAll and DecodeAll.
var zstdTransfer struct {
	once    sync.Once
	encoder *zstd.Encoder
	decoder *zstd.Decoder
	err     error
}

func zstdTransferCodecs() (*zstd.Encoder, *zstd.Decoder, error) {
	zstdTransfer.once.Do(func() {
		zstdTransfer.encoder, zstdTransfer.err = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(int(ZstdLevel))), zstd.WithEncoderConcurrency(1))
		if zstdTransfer.err != nil {
			return
		}
		// A chunk is at most one block (checked against `raw_len` before
		// decoding), so a payload that expands past it is refused while it is
		// decoded, as zstd's bulk decompression with that capacity does.
		zstdTransfer.decoder, zstdTransfer.err = zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(BlockBytes)))
	})
	return zstdTransfer.encoder, zstdTransfer.decoder, zstdTransfer.err
}

func Compress(raw []byte) ([]byte, error) {
	encoder, _, err := zstdTransferCodecs()
	if err != nil {
		return nil, fmt.Errorf("compress transfer chunk: %w", err)
	}
	return encoder.EncodeAll(raw, make([]byte, 0, len(raw)/2+64)), nil
}

// Decompress a chunk that must be exactly `raw_len` bytes and at most one block.
func Decompress(payload []byte, rawLen uint32) ([]byte, error) {
	if int(rawLen) > BlockBytes {
		return nil, fmt.Errorf("transfer chunk of %d bytes exceeds the block size", rawLen)
	}
	_, decoder, err := zstdTransferCodecs()
	if err != nil {
		return nil, fmt.Errorf("decompress transfer chunk: %w", err)
	}
	// The raw length bounds what a payload may expand to, as zstd's bulk
	// decompression capacity does: a payload with more is an error, never a
	// larger allocation.
	raw, err := decoder.DecodeAll(payload, make([]byte, 0, rawLen))
	if err != nil {
		return nil, fmt.Errorf("decompress transfer chunk: %w", err)
	}
	if len(raw) != int(rawLen) {
		return nil, fmt.Errorf("transfer chunk decompressed to %d bytes, expected %d", len(raw), rawLen)
	}
	return raw, nil
}

func WriteFrame(ctx context.Context, writer io.Writer, header any, payload []byte) error {
	encoded, err := core.SerdeJSON(header)
	if err != nil {
		return fmt.Errorf("encode frame header: %w", err)
	}
	length := 4 + len(encoded) + len(payload)
	if length > MaxFrameBytes {
		return fmt.Errorf("frame of %d bytes exceeds the %d byte limit", length, MaxFrameBytes)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	prefix := make([]byte, 8, 8+len(encoded))
	binary.BigEndian.PutUint32(prefix[0:4], uint32(length))
	binary.BigEndian.PutUint32(prefix[4:8], uint32(len(encoded)))
	prefix = append(prefix, encoded...)
	if _, err := writer.Write(prefix); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := writer.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

// frameHeaderDecoder is how a header type that serde reads through its own
// Deserialize impl decodes: one function per header type ReadFrame serves.
func decodeFrameHeader[T any](data []byte) (T, error) {
	var header T
	switch target := any(&header).(type) {
	case *Request:
		request, err := UnmarshalRequest(data)
		if err != nil {
			return header, err
		}
		*target = request
		return header, nil
	case *Response:
		response, err := UnmarshalResponse(data)
		if err != nil {
			return header, err
		}
		*target = response
		return header, nil
	}
	if syntax := core.SerdeJSONValueError(data); syntax != nil {
		return header, syntax
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return header, err
	}
	return header, nil
}

// Read one frame. `Ok(None)` means the stream ended cleanly between frames.
func ReadFrame[T any](ctx context.Context, reader io.Reader) (T, []byte, bool, error) {
	var zero T
	var lengthBytes [4]byte
	if _, err := io.ReadFull(reader, lengthBytes[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return zero, nil, false, nil
		}
		return zero, nil, false, fmt.Errorf("read frame length: %w", err)
	}
	length := int(binary.BigEndian.Uint32(lengthBytes[:]))
	if length < 4 || length > MaxFrameBytes {
		return zero, nil, false, fmt.Errorf("frame length %d is outside 4..=%d", length, MaxFrameBytes)
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(reader, body); err != nil {
		return zero, nil, false, fmt.Errorf("stream ended inside a frame: %w", err)
	}
	headerLen := int(binary.BigEndian.Uint32(body[0:4]))
	if headerLen > length-4 {
		return zero, nil, false, fmt.Errorf("frame header length %d exceeds its frame", headerLen)
	}
	header, err := decodeFrameHeader[T](body[4 : 4+headerLen])
	if err != nil {
		return zero, nil, false, fmt.Errorf("decode frame header: %w", err)
	}
	return header, body[4+headerLen:], true, nil
}
