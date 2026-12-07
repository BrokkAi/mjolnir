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
	"context"
	"io"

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

// Rust: #[serde(rename_all = "snake_case")]
type DbTarget string

const (
	// `mj.sqlite3`
	DbTargetMain DbTarget = "main"
	// SessionWiki's `index.db`
	DbTargetSessionWiki DbTarget = "session_wiki"
)

// Rust: #[serde(tag = "kind", rename_all = "snake_case")]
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

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type Hello struct {
	MjVersion       string `json:"mj_version"`
	SchemaVersion   int64  `json:"schema_version"`
	ProtocolVersion uint32 `json:"protocol_version"`
	OSFamily        string `json:"os_family"`
}

// Rust: #[serde(tag = "status", rename_all = "snake_case")]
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

// Rust: #[serde(rename_all = "snake_case")]
type SessionWikiStatus string

const (
	SessionWikiStatusAbsent   SessionWikiStatus = "absent"
	SessionWikiStatusExisting SessionWikiStatus = "existing"
)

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
	SessionwikiDb             string            `json:"sessionwiki_db"`
	DestinationStatus         DestinationStatus `json:"destination_status"`
	SessionwikiStatus         SessionWikiStatus `json:"sessionwiki_status"`
	AvailableBytesData        *uint64           `json:"available_bytes_data"`
	AvailableBytesConfig      *uint64           `json:"available_bytes_config"`
	AvailableBytesSessionwiki *uint64           `json:"available_bytes_sessionwiki"`
	StagedBytesData           uint64            `json:"staged_bytes_data"`        // serde(default)
	StagedBytesConfig         uint64            `json:"staged_bytes_config"`      // serde(default)
	StagedBytesSessionwiki    uint64            `json:"staged_bytes_sessionwiki"` // serde(default)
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

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type SourceProbe struct {
	SSH              core.SshTarget `json:"ssh"`
	DataRoot         string         `json:"data_root"`
	ExpectedIdentity string         `json:"expected_identity"`
	Engines          []string       `json:"engines"`
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type ProbeSshAck struct {
	// The user name the destination reached on the source.
	SourceUser *string `json:"source_user"`
	// One message per probe that failed.
	Failures []string `json:"failures"`
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type StagedEntry struct {
	Scope   TransferScope `json:"scope"`
	RelPath string        `json:"rel_path"`
	Kind    FileKind      `json:"kind"`
	// Present only when the request asked for file hashes.
	SHA256 *string `json:"sha256"`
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

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type BlockPage struct {
	Target     DbTarget `json:"target"`
	TotalSize  uint64   `json:"total_size"`
	FirstBlock uint64   `json:"first_block"`
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type HomeTarget struct {
	// Relative to the destination home directory.
	RelPath string `json:"rel_path"`
	// A single credential file, published with mode 0600.
	Private bool `json:"private"`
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

// Rust derives: Debug, Clone, Default, Serialize, Deserialize
type PublicationSummary struct {
	Store       store.StoreRewriteSummary `json:"store"`
	HomeTargets int                       `json:"home_targets"`
	DataEntries int                       `json:"data_entries"`
	Sessionwiki bool                      `json:"sessionwiki"`
	Warnings    []string                  `json:"warnings"`
}

// Rust: #[serde(tag = "outcome", rename_all = "snake_case")]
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

// Rust: #[serde(tag = "type", rename_all = "snake_case")]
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

// Rust: #[serde(tag = "type", rename_all = "snake_case")]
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

// Reject any relative path that is not made only of plain names: `..`, `.`,
// root, prefixes and empty paths could all leave the directory a path is
// meant to stay inside.
func ValidateRelativePath(path string) error {
	panic("unported: mj-controller/src/migrate/protocol.rs validate_relative_path")
}

func SHA256Hex(bytesArg []byte) string {
	panic("unported: mj-controller/src/migrate/protocol.rs sha256_hex")
}

func Hex(bytesArg []byte) string {
	panic("unported: mj-controller/src/migrate/protocol.rs hex")
}

func Compress(raw []byte) ([]byte, error) {
	panic("unported: mj-controller/src/migrate/protocol.rs compress")
}

// Decompress a chunk that must be exactly `raw_len` bytes and at most one block.
func Decompress(payload []byte, rawLen uint32) ([]byte, error) {
	panic("unported: mj-controller/src/migrate/protocol.rs decompress")
}

func WriteFrame(ctx context.Context, writer *io.Writer, header any, payload []byte) error {
	panic("unported: mj-controller/src/migrate/protocol.rs write_frame")
}

// Read one frame. `Ok(None)` means the stream ended cleanly between frames.
func ReadFrame[T any](ctx context.Context, reader *io.Reader) (T, []byte, bool, error) {
	panic("unported: mj-controller/src/migrate/protocol.rs read_frame")
}
