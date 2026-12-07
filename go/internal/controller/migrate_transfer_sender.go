// Port of mj-controller/src/migrate/transfer/sender.rs.

// The source side of `mj migrate`.
//
// Phase 1 runs while daemon A is live: it copies every file that is not a
// SQLite database, then streams the databases while a separate process pins
// their WAL read marks. Phase 2 is the cutover: with A stopped and fenced it
// sends only the pinned WALs and what changed since Phase 1, then asks B to
// publish. A failure before B's activation commit restores A.

package controller

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type scanKey = struct {
	V0 TransferScope
	V1 string
}

const mainDbFile = "mj.sqlite3"

const wikiDbFile = "index.db"

// What the source's `mj migrate` hands to the transfer engine.
type SenderPlan struct {
	DataDir       string
	ConfigDir     string
	SessionwikiDb string
	HomeCopies    []HomeCopy
	// Credential symlinks inside the configuration directory, relative to it,
	// sent as regular mode-0600 files.
	DereferenceConfigPaths map[string]struct{}
	IncludeLogs            bool
	MigrateSessionwiki     bool
	// Stream each database unpinned first when B holds none, so the pinned
	// pass has little left to send.
	WarmBasePass bool
	// The command that runs `mj migrate-pin --db <path>`.
	PinCommand func(string) *exec.Cmd
}

// The source's side of the cutover. `mj migrate` implements it with its
// daemon start lock, controller guard and daemon control; tests implement it
// directly. All locks stay inside the implementation.
type CutoverHooks interface {
	// Stop daemon A and take its start lock and controller lock.
	StopAndLock(ctx context.Context) error
	// Under those locks, check that nothing changed that blocks migration.
	// `pinned_user_version` is the schema revision the pins saw.
	Recheck(ctx context.Context, pinnedUserVersion int64) error
	// Write the fence on A's store and return it.
	Fence(ctx context.Context, stageID *string) (store.StoreFenceRecord, error)
	// Remove the fence this migration wrote.
	ClearFence(ctx context.Context) error
	// Capture the authoritative metadata from the fenced store and build the
	// publication request.
	BuildCommit(ctx context.Context, fence *store.StoreFenceRecord, destination *HelloAck, homeTargets []HomeTarget) (CommitPublication, error)
	// Failure before B committed: release the locks and restart daemon A.
	// This is also called when `stop_and_lock` failed partway, so an
	// implementation must handle a partly stopped daemon and partly taken
	// locks, and must be safe to call when nothing was done.
	Rollback(ctx context.Context) error
	// B committed: finish on A (detach shared Codex logins, log failures) and
	// release the locks, leaving A fenced for good.
	Activated(ctx context.Context, summary *PublicationSummary) error
}

type SenderOutcome struct {
	Summary       PublicationSummary
	DaemonStarted bool
}

type link[R any, W any] struct {
	reader  *bufio.Reader
	writer  *bufio.Writer
	pending int
}

func (l *link[R, W]) send(ctx context.Context, request Request, payload []byte) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Link::send")
}

func (l *link[R, W]) recv(ctx context.Context) (Response, []byte, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Link::recv")
}

// Read every outstanding acknowledgement.
func (l *link[R, W]) drain(ctx context.Context) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Link::drain")
}

// One data operation was sent whole; its Ack is collected later, so a
// round trip does not separate every small file.
func (l *link[R, W]) operationSent(ctx context.Context) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Link::operation_sent")
}

func (l *link[R, W]) request(ctx context.Context, request Request) (Response, []byte, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Link::request")
}

// A preflight conversation that keeps the same buffered link for transfer.
type MigrationStream[R any, W any] struct {
	link link[R, W]
}

// Rust: `MigrationStream::new`.
func NewMigrationStream[R io.Reader, W io.Writer](reader R, writer W) MigrationStream[R, W] {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs MigrationStream::new")
}

func (m *MigrationStream[R, W]) Hello(ctx context.Context) (HelloAck, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs MigrationStream::hello")
}

func (m *MigrationStream[R, W]) ProbePaths(ctx context.Context, paths []string) (map[string]bool, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs MigrationStream::probe_paths")
}

func (m *MigrationStream[R, W]) ProbeSSH(ctx context.Context, request ProbeSshRequest) (ProbeSshAck, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs MigrationStream::probe_ssh")
}

func (m *MigrationStream[R, W]) Done(ctx context.Context) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs MigrationStream::done")
}

func (m *MigrationStream[R, W]) IntoSender(plan SenderPlan) Sender[R, W] {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs MigrationStream::into_sender")
}

type origin interface{ isOrigin() }

type originNothing struct{}

type originFile struct {
	value string
}

// A consistent `rusqlite` backup of a live SQLite file.
type originSnapshot struct {
	value string
}

func (originNothing) isOrigin()  {}
func (originFile) isOrigin()     {}
func (originSnapshot) isOrigin() {}

type sourceEntry struct {
	kind   FileKind
	origin origin
}

type pin struct {
	target     DbTarget
	handle     PinHandle
	dbPath     string
	initialWal WalIdentity
}

func hello(ctx context.Context, link *link[io.Reader, io.Writer]) (HelloAck, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs hello")
}

// The state Phase 1 leaves for Phase 2.
type Phase1 struct {
	destination HelloAck
	stageID     *string
	homeTargets []HomeTarget
	sent        map[scanKey]FileKind
	pins        []pin
}

type stagedManifest = struct {
	V0 []StagedEntry
	V1 map[DbTarget][][]byte
	V2 *string
}

type Sender[R any, W any] struct {
	link link[R, W]
	plan SenderPlan
}

// Rust: `Sender::new`.
func NewSender[R io.Reader, W io.Writer](plan SenderPlan, reader R, writer W) Sender[R, W] {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::new")
}

func (s *Sender[R, W]) Hello(ctx context.Context) (HelloAck, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::hello")
}

// Phase 1, with daemon A running.
func (s *Sender[R, W]) Phase1(ctx context.Context) (Phase1, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::phase1")
}

func (s *Sender[R, W]) Phase1WithHello(ctx context.Context, destination HelloAck) (Phase1, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::phase1_with_hello")
}

// Phase 2, the cutover. The fence on A is cleared and A restarted on any
// failure before B's activation commit. When the outcome of the commit is
// unknown, A stays fenced.
func (s *Sender[R, W]) Phase2(ctx context.Context, phase1 Phase1, hooks *CutoverHooks) (SenderOutcome, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::phase2")
}

func (s *Sender[R, W]) cutover(ctx context.Context, phase1 *Phase1, hooks *CutoverHooks, state *cutoverState) (CommitPublication, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::cutover")
}

func (s *Sender[R, W]) dbPath(target DbTarget) string {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::db_path")
}

func (s *Sender[R, W]) homeTargets(destinationHome string) ([]HomeTarget, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::home_targets")
}

func (s *Sender[R, W]) manifest(ctx context.Context, files bool, blocks []DbTarget) (stagedManifest, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::manifest")
}

func (s *Sender[R, W]) removeStaged(ctx context.Context, scope TransferScope, relPath string) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::remove_staged")
}

// Compare the live database with `staged` block digests and send the
// blocks that differ. With no digests every block is sent.
func (s *Sender[R, W]) patchPass(ctx context.Context, target DbTarget, staged *[][]byte) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::patch_pass")
}

// The complete WAL of a pinned database, or its removal when A has none.
func (s *Sender[R, W]) sendWal(ctx context.Context, target DbTarget, dbPath string) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::send_wal")
}

// Bring B's staged non-database files in line with the source now.
func (s *Sender[R, W]) syncFiles(ctx context.Context, sent map[scanKey]FileKind, homeTargets []HomeTarget) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::sync_files")
}

// Stream one regular file, finishing validly with the SHA-256 of the
// bytes actually read even when the file changed size under the read.
func (s *Sender[R, W]) putRegular(ctx context.Context, scope TransferScope, relPath string, kind FileKind, path string, limit *uint64) (putOutcome, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs Sender::put_regular")
}

type putOutcome int

const (
	// Sent, and as many bytes as the scan announced.
	putOutcomeSentExact putOutcome = iota
	// Sent, but the file's size differed from the scan: it is still changing.
	putOutcomeSentChangedSize
	// Gone before it was opened; nothing was sent.
	putOutcomeVanished
)

// Rust derives: Default
type cutoverState struct {
	locked bool
	fenced bool
}

func uncertain(errorArg error) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs uncertain")
}

// Undo the cutover on A after a failure that happened before B committed.
func senderRestoreSource(ctx context.Context, hooks *CutoverHooks, state *cutoverState, errorArg error) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs restore_source")
}

func readFull(ctx context.Context, file *io.Reader, buffer []byte) (int, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs read_full")
}

// Staged names the file sync must leave to the database transfer.
func protectedNames(plan *SenderPlan) map[scanKey]struct{} {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs protected_names")
}

// Staged WAL and shared-memory files of the databases, removed before pinning.
func databaseSideFiles(plan *SenderPlan) []scanKey {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs database_side_files")
}

// unported value: b"SQLite format 3\0"
var sqliteMagic []byte

func isSqliteFile(path string) bool {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs is_sqlite_file")
}

// A consistent copy of a SQLite database that another process may be
// writing. The `-wal` and `-shm` files are not copied; the snapshot is whole.
func snapshotSqlite(path string) (*os.File, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs snapshot_sqlite")
}

func scanSource(ctx context.Context, plan *SenderPlan, homeTargets []HomeTarget) (map[scanKey]sourceEntry, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs scan_source")
}

// One copied home entry: a dereferenced credential file, or a tree whose
// symlinks stay symlinks and whose `opencode.db` is snapshotted, not copied.
func scanHome(source string, relPath string, private bool, out map[scanKey]sourceEntry) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs scan_home")
}

// Nested in `scan_home` in Rust.
func scanHomeVisit(absolute string, relative string, out map[scanKey]sourceEntry) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs scan_home::visit")
}

// A scan failure names the directory: the person has to find and fix it,
// and a bare "Permission denied" does not say where.
func readDirectory(path string) ([]os.DirEntry, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs read_directory")
}

func directoryError(path string, errorArg error) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs directory_error")
}

func regularKind(metadata os.FileInfo, mode *uint32) FileKind {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs regular_kind")
}

// Walk `root` and record what `include` accepts, by path relative to `root`.
// Directories are always recorded so empty ones and their modes survive.
func scanLayout(root string, scope TransferScope, include func(string) bool, excludedAbsolute map[string]struct{}, dereference map[string]struct{}, out map[scanKey]sourceEntry) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs scan_layout")
}

// Nested in `scan_layout` in Rust.
func scanLayoutVisit(root string, relative string, scope TransferScope, include func(string) bool, excludedAbsolute map[string]struct{}, dereference map[string]struct{}, out map[scanKey]sourceEntry) error {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs scan_layout::visit")
}

// Run both phases in order.
func RunMigrationSender(ctx context.Context, plan SenderPlan, reader io.Reader, writer io.Writer, hooks *CutoverHooks) (SenderOutcome, error) {
	panic("unported: mj-controller/src/migrate/transfer/sender.rs run_migration_sender")
}
