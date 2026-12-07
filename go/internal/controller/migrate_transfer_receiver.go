// Port of mj-controller/src/migrate/transfer/receiver.rs.

// The destination side of `mj migrate`: stage incoming files, then publish
// them under B's locks with one SQLite commit as the activation.

package controller

import (
	"context"
	"hash"
	"io"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Where publication can be made to fail, for crash-recovery tests. A failure
// returned from the hook leaves the staged and published files exactly as a
// crash at that point would.
type PublicationStep int

const (
	// The rewritten store is complete in the raw staging directory.
	PublicationStepBeforeStoreRename PublicationStep = iota
	// Everything else is published; the store is still staged.
	PublicationStepBeforeStorePlacement
	// The fenced store is in its final place.
	PublicationStepBeforeUnfence
)

type PublicationHook = func(PublicationStep) error

type StartDaemon = func() error

type ReceiverConfig struct {
	DataDir       string
	ConfigDir     string
	HomeDir       string
	SessionwikiDb string
	// Start B's daemon while the start lock is still held.
	StartDaemon StartDaemon
	Hook        PublicationHook
}

var forbiddenDataNames = []string{"controller.lock", "daemon-start.lock", ".mj-migrate-stage"}

const mainDb = "mj.sqlite3"

const mainWal = "mj.sqlite3-wal"

const mainShm = "mj.sqlite3-shm"

const wikiDb = "index.db"

const wikiWal = "index.db-wal"

const wikiShm = "index.db-shm"

const publicationFile = "publication.json"

// The device and inode of a path this publication created. A path that now
// names a different inode was replaced by someone else.
//
// Rust derives: Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize
type fileIdentity struct {
	dev uint64 `json:"dev"`
	ino uint64 `json:"ino"`
}

// Rust: `FileIdentity::of`.
func fileIdentityOf(metadata os.FileInfo) (fileIdentity, bool) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs FileIdentity::of")
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type ownedEntry struct {
	path     string        `json:"path"`
	identity *fileIdentity `json:"identity"` // serde(default)
}

// What this publication has proven it created on the destination. A
// rolled-back attempt removes exactly these entries, and only while each
// still is the inode that was created, so a file or directory that was already
// there, or that replaced ours, is never deleted. An entry is recorded right
// after its atomic creation, never before.
//
// Rust derives: Debug, Serialize, Deserialize
type publicationRecord struct {
	expectedFence store.StoreFenceRecord `json:"expected_fence"`
	// Entries created under the home directory, relative to it.
	ownedHomeTargets []ownedEntry `json:"owned_home_targets"` // serde(default)
	// Top-level entries created in the data directory.
	ownedDataEntries []ownedEntry `json:"owned_data_entries"` // serde(default)
	// Top-level entries created in the configuration directory.
	ownedConfigEntries []ownedEntry `json:"owned_config_entries"` // serde(default)
	// The migrated SessionWiki index is installed beside the destination's
	// index path and renamed into place only after the activation commit, so
	// nothing can open it, and nothing of the destination's is touched, before.
	sessionwikiPending         bool          `json:"sessionwiki_pending"`          // serde(default)
	sessionwikiPendingIdentity *fileIdentity `json:"sessionwiki_pending_identity"` // serde(default)
	// Set once the fenced store is in its final place.
	finalDbPlaced bool `json:"final_db_placed"` // serde(default)
	// The inode of the store this publication placed. An unfenced
	// `mj.sqlite3` is "already activated" only if it is this one.
	finalDbIdentity *fileIdentity `json:"final_db_identity"` // serde(default)
}

type owned int

const (
	ownedHome owned = iota
	ownedData
	ownedConfig
)

func (p *publicationRecord) list(which owned) *[]ownedEntry {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs PublicationRecord::list")
}

func (p *publicationRecord) owns(which owned, name string) bool {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs PublicationRecord::owns")
}

// Refuse a path that no longer is what this publication created.
func verifyOwned(dst string, entry *ownedEntry, found os.FileInfo) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs verify_owned")
}

// Install one entry. One this publication already created is finished
// (merged into if a directory), after checking it is still the one created.
// Anything else must not exist: it is created atomically and recorded as
// ours, with its identity, before more is placed.
func installEntry(stage *stage, record *publicationRecord, which owned, name string, src string, dst string, mode publishMode) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs install_entry")
}

// The top-level names of `raw` that publication moves or copies on.
func publishableNames(raw string, skip func(string) bool) ([]string, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs publishable_names")
}

func skippedDataName(name string) bool {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs skipped_data_name")
}

func skippedConfigName(name string) bool {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs skipped_config_name")
}

func singleNormalName(path string) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs single_normal_name")
}

// A source directory whose mode lacks owner access, and so could not be filled.
//
// Rust derives: Debug, Serialize, Deserialize
type directoryMode struct {
	scope   TransferScope `json:"scope"`
	relPath string        `json:"rel_path"`
	mode    uint32        `json:"mode"`
}

type stage struct {
	root string
}

// Rust: `Stage::new`.
func newStage(dataDir string) stage {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::new")
}

func (s *stage) raw(scope TransferScope) string {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::raw")
}

func (s *stage) rewritten() string {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::rewritten")
}

func (s *stage) publication() string {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::publication")
}

func (s *stage) stageIDFile() string {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::stage_id_file")
}

func (s *stage) readStageID() (string, bool, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::read_stage_id")
}

func (s *stage) ensureStageID() (string, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::ensure_stage_id")
}

func (s *stage) create() error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::create")
}

func (s *stage) dirModesFile() string {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::dir_modes_file")
}

func (s *stage) readDirectoryModes() ([]directoryMode, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::read_directory_modes")
}

// Remember the mode a source directory really has when it is not owner
// read-write-search, so publication can restore it after filling the directory.
func (s *stage) recordDirectoryMode(scope TransferScope, relPath string, mode uint32) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::record_directory_mode")
}

// Forget recorded modes at or under a path that was removed or replaced,
// so a stale entry can never be applied to whatever is there later.
func (s *stage) pruneDirectoryModes(scope TransferScope, relPath string) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::prune_directory_modes")
}

func (s *stage) readPublication() (publicationRecord, bool, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::read_publication")
}

// Durable before any publication step, so a restart can tell its own
// earlier work from files that were already on the destination.
func (s *stage) writePublication(record *publicationRecord) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Stage::write_publication")
}

type putState struct {
	scope       TransferScope
	relPath     string
	temporary   *os.File
	destination string
	hasher      hash.Hash
	mode        uint32
	mtimeNs     int64
}

type patchState struct {
	file      *os.File
	totalSize uint64
}

type receiver struct {
	config *ReceiverConfig
	stage  stage
	// Set by `Hello`; `None` until then, `Some(Err)` when the destination refuses.
	ready *sessionruntime.Result[struct{}]
	put   *putState
	patch *patchState
	// Held from the first staging request until publication has removed the
	// staging directory: one receiver at a time owns a destination's staging.
	stageLock *core.FileLock
}

type reply = []struct {
	V0 Response
	V1 []byte
}

// Serve one migration stream until `Done` or the sender disconnects.
func RunReceiver(ctx context.Context, config ReceiverConfig, reader io.Reader, writer io.Writer) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs run_receiver")
}

func ack() reply {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs ack")
}

// Size of regular files only, without following symlinks.
func stagedFileBytes(path string) (uint64, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs staged_file_bytes")
}

func stagedSizes(config *ReceiverConfig, stage *stage) (uint64, uint64, uint64, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs staged_sizes")
}

func (r *receiver) requireReady() error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Receiver::require_ready")
}

func (r *receiver) handle(ctx context.Context, request Request, payload []byte) (reply, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Receiver::handle")
}

// Take the staging lock, create the staging directories, and check the
// destination again under the lock. Called by every request that stages
// or publishes, so a second receiver for the same destination fails here.
func (r *receiver) ensureStagingLocked() error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Receiver::ensure_staging_locked")
}

func (r *receiver) hello(ctx context.Context, hello Hello) (reply, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Receiver::hello")
}

func (r *receiver) putStart(scope TransferScope, relPath string, kind FileKind) (reply, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Receiver::put_start")
}

func (r *receiver) putEnd(sha256Arg string) (reply, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Receiver::put_end")
}

// Which relative paths each scope accepts. Database base files and the
// destination's locks are never written through the file transfer.
func validateScopePath(scope TransferScope, relPath string, writing bool) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs validate_scope_path")
}

func destinationStatus(config *ReceiverConfig, stage *stage) (DestinationStatus, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs destination_status")
}

func probeSSH(request *ProbeSshRequest) ProbeSshAck {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs probe_ssh")
}

func stagedEntries(stage *stage, hashFiles bool) ([]StagedEntry, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs staged_entries")
}

// Nested in `staged_entries` in Rust.
func stagedEntriesVisit(scope TransferScope, root string, directory string, hashFiles bool, out *[]StagedEntry) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs staged_entries::visit")
}

func hashFile(path string) (string, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs hash_file")
}

func blockDigests(path string) (uint64, []byte, bool, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs block_digests")
}

func stageManifest(stage *stage, files bool, hashFiles bool, blocks []DbTarget) (reply, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs stage_manifest")
}

type published struct {
	startLock core.FileLock
	summary   PublicationSummary
}

func lockFileIsCurrent(file *os.File, path string) (bool, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs lock_file_is_current")
}

func openLockFile(path string) (*os.File, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs open_lock_file")
}

// Publish and activate. `Err` is a failure of the stream or the task that
// leaves the outcome unknown; a definite failure before the activation
// commit is `FailedBeforeCommit`.
func (r *receiver) commit(ctx context.Context, request CommitPublication) (CommitPublicationAck, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs Receiver::commit")
}

// Every step before the unfence commit runs while B's store is absent or
// fenced, under B's start lock and controller lock, so no client can start a
// daemon on a partial store. The last step is the commit.
func publish(config *ReceiverConfig, stage *stage, request *CommitPublication) (published, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs publish")
}

// Remove what a rolled-back publication created outside the staging
// directory: its still-fenced store and the entries it recorded as created.
// Anything it did not record was on the destination before it and stays.
func discardUnfinishedPublication(config *ReceiverConfig, stage *stage, old *publicationRecord) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs discard_unfinished_publication")
}

func removeOrphanedPutFiles(directory string) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs remove_orphaned_put_files")
}

func firstComponentIsOwned(owned []ownedEntry, relPath string) bool {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs first_component_is_owned")
}

// Whether every component of `rel_path` under `base`, the last included, is a
// real directory. A symlink anywhere on the way makes it `false`.
func isRealDirectoryPath(base string, relPath string) (bool, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs is_real_directory_path")
}

func removeEmptyFile(path string) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs remove_empty_file")
}

// The migrated index waiting beside the destination's index path, and the
// exclusive hold on an existing destination index that keeps anyone from
// opening it until the rename.
type pendingSessionWiki struct {
	pendingPath string
	inUse       *store.Connection
}

// Where the migrated index waits until the activation commit.
func sessionwikiPendingPath(db string) string {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs sessionwiki_pending_path")
}

func sessionwikiSidecarPaths(db string) []string {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs sessionwiki_sidecar_paths")
}

// A fresh destination must have no index and no journal files of one: a
// stale `-wal` would be replayed into the index placed next to it.
func ensureNoSessionwiki(db string) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs ensure_no_sessionwiki")
}

// Fold the staged index's WAL into it so the index moves as one file. The
// staged `-shm` is never carried.
func foldStagedSessionwiki(raw string, staged string) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs fold_staged_sessionwiki")
}

// Stage the migrated session history index beside its destination path, to be
// renamed into place after the activation commit. Until then the destination
// path is untouched: an index the user asked to overwrite stays as it is,
// exclusively locked, and a fresh destination stays empty, so nothing can
// open the migrated index and write to it only to lose those writes when a
// failed attempt is rolled back.
func publishSessionwiki(config *ReceiverConfig, stage *stage, request *CommitPublication, record *publicationRecord) (pendingSessionWiki, bool, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs publish_sessionwiki")
}

// Put the migrated index at its destination path. `replace_existing` is true
// only when the caller holds the destination's existing index exclusively:
// its leftover journal files are then dropped and the rename goes over it.
// Otherwise nothing may be there, and the install is atomic and refuses an
// index that appeared meanwhile, however the user asked to overwrite.
func installPendingSessionwiki(config *ReceiverConfig, pending string, replaceExisting bool) error {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs install_pending_sessionwiki")
}

// Take the destination's SessionWiki index exclusively, or fail because
// another process has it open. Switching a WAL database to rollback-journal
// mode needs the lock that every other WAL connection prevents, so success
// means no other connection exists.
func lockExistingSessionwiki(path string) (*store.Connection, error) {
	panic("unported: mj-controller/src/migrate/transfer/receiver.rs lock_existing_sessionwiki")
}
