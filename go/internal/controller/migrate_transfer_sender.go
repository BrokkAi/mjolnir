// Port of mj-controller/src/migrate/transfer/sender.rs.

// The source side of `mj migrate`.
//
// Phase 1 runs while daemon A is live: it copies every file. Phase 2 is the
// cutover: with A stopped and fenced it sends what changed since Phase 1 and a
// copy of the store, then asks B to publish. A failure before B's activation
// commit restores A.

package controller

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type scanKey = struct {
	V0 TransferScope
	V1 string
}

// transferScopeRank is the position of a scope in Rust's `TransferScope`
// declaration, which its derived `Ord` follows.
func transferScopeRank(scope TransferScope) int {
	switch scope {
	case TransferScopeData:
		return 0
	case TransferScopeConfig:
		return 1
	case TransferScopeStore:
		return 2
	case TransferScopeHome:
		return 3
	}
	panic(fmt.Sprintf("unclassified transfer scope %v", scope))
}

// compareScanKeys is `(TransferScope, PathBuf)` ordering: the scope, then the
// path component by component.
func compareScanKeys(a scanKey, b scanKey) int {
	if order := transferScopeRank(a.V0) - transferScopeRank(b.V0); order != 0 {
		return order
	}
	return core.ComparePaths(a.V1, b.V1)
}

// sortedScanKeys is the keys of a `BTreeMap<ScanKey, _>`, in its order.
func sortedScanKeys[V any](entries map[scanKey]V) []scanKey {
	keys := make([]scanKey, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, compareScanKeys)
	return keys
}

// pathSetContains is `BTreeSet<PathBuf>::contains`: the same components, not
// the same text.
func pathSetContains(set map[string]struct{}, path string) bool {
	if _, ok := set[path]; ok {
		return true
	}
	for member := range set {
		if core.HostPathEqual(member, path) {
			return true
		}
	}
	return false
}

// storeCopyName is the copy of the store in TransferScopeStore.
const storeCopyName = "copy"

// The size of the buffers around the migration stream.
const streamBufferBytes = 256 * 1024

// What the source's `mj migrate` hands to the transfer engine.
type SenderPlan struct {
	DataDir   string
	ConfigDir string
	// SessionwikiDb is the source's external history index, which stays there.
	SessionwikiDb string
	HomeCopies    []HomeCopy
	// Credential symlinks inside the configuration directory, relative to it,
	// sent as regular mode-0600 files.
	DereferenceConfigPaths map[string]struct{}
	IncludeLogs            bool
}

// The source's side of the cutover. `mj migrate` implements it with its
// daemon start lock, controller guard and daemon control; tests implement it
// directly. All locks stay inside the implementation.
type CutoverHooks interface {
	// Stop daemon A and take its start lock and controller lock.
	StopAndLock(ctx context.Context) error
	// Under those locks, check that nothing changed that blocks migration.
	Recheck(ctx context.Context) error
	// Write the fence on A's store and return it.
	Fence(ctx context.Context, stageID *string) (store.StoreFenceRecord, error)
	// Remove the fence this migration wrote.
	ClearFence(ctx context.Context) error
	// Capture the authoritative metadata from the fenced store and build the
	// publication request.
	BuildCommit(ctx context.Context, fence *store.StoreFenceRecord, destination *HelloAck, homeTargets []HomeTarget) (CommitPublication, error)
	// Write a copy of the whole fenced store.
	CopyStore(ctx context.Context, out io.Writer) error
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

// newLink buffers both ends of a stream as Rust's `Link` does.
func newLink[R io.Reader, W io.Writer](reader R, writer W) link[R, W] {
	return link[R, W]{
		reader:  bufio.NewReaderSize(reader, streamBufferBytes),
		writer:  bufio.NewWriterSize(writer, streamBufferBytes),
		pending: 0,
	}
}

func (l *link[R, W]) send(ctx context.Context, request Request, payload []byte) error {
	err := WriteFrame(ctx, l.writer, request, payload)
	if err == nil {
		return nil
	}
	// A destination that refused a request says why before it closes.
	_ = l.writer.Flush()
	if refusal, _, found, readErr := ReadFrame[Response](ctx, l.reader); readErr == nil && found {
		if refused, ok := refusal.(ResponseError); ok {
			return fmt.Errorf("destination: %s", refused.Message)
		}
	}
	return err
}

func (l *link[R, W]) recv(ctx context.Context) (Response, []byte, error) {
	if err := l.writer.Flush(); err != nil {
		return nil, nil, err
	}
	reply, payload, found, err := ReadFrame[Response](ctx, l.reader)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, errors.New("the destination closed the connection")
	}
	if refused, ok := reply.(ResponseError); ok {
		return nil, nil, fmt.Errorf("destination: %s", refused.Message)
	}
	return reply, payload, nil
}

// Read every outstanding acknowledgement.
func (l *link[R, W]) drain(ctx context.Context) error {
	for l.pending > 0 {
		reply, _, err := l.recv(ctx)
		if err != nil {
			return err
		}
		if _, ok := reply.(ResponseAck); !ok {
			return fmt.Errorf("expected an Ack, got %+v", reply)
		}
		l.pending--
	}
	return nil
}

// One data operation was sent whole; its Ack is collected later, so a
// round trip does not separate every small file.
func (l *link[R, W]) operationSent(ctx context.Context) error {
	if err := l.writer.Flush(); err != nil {
		return err
	}
	l.pending++
	if l.pending >= AckWindow {
		return l.drain(ctx)
	}
	return nil
}

func (l *link[R, W]) request(ctx context.Context, request Request) (Response, []byte, error) {
	if err := l.drain(ctx); err != nil {
		return nil, nil, err
	}
	if err := l.send(ctx, request, nil); err != nil {
		return nil, nil, err
	}
	return l.recv(ctx)
}

// A preflight conversation that keeps the same buffered link for transfer.
type MigrationStream[R any, W any] struct {
	link link[R, W]
}

// Rust: `MigrationStream::new`.
func NewMigrationStream[R io.Reader, W io.Writer](reader R, writer W) MigrationStream[R, W] {
	return MigrationStream[R, W]{link: newLink(reader, writer)}
}

func (m *MigrationStream[R, W]) Hello(ctx context.Context) (HelloAck, error) {
	return hello(ctx, &m.link)
}

func (m *MigrationStream[R, W]) ProbePaths(ctx context.Context, paths []string) (map[string]bool, error) {
	reply, _, err := m.link.request(ctx, RequestProbePaths{Paths: paths})
	if err != nil {
		return nil, err
	}
	ack, ok := reply.(ResponseProbePathsAck)
	if !ok {
		return nil, fmt.Errorf("expected ProbePathsAck, got %+v", reply)
	}
	return ack.Exists, nil
}

func (m *MigrationStream[R, W]) ProbeSSH(ctx context.Context, request ProbeSshRequest) (ProbeSshAck, error) {
	reply, _, err := m.link.request(ctx, RequestProbeSsh{Value: request})
	if err != nil {
		return ProbeSshAck{}, err
	}
	ack, ok := reply.(ResponseProbeSshAck)
	if !ok {
		return ProbeSshAck{}, fmt.Errorf("expected ProbeSshAck, got %+v", reply)
	}
	return ack.Value, nil
}

func (m *MigrationStream[R, W]) Done(ctx context.Context) error {
	reply, _, err := m.link.request(ctx, RequestDone{})
	if err != nil {
		return err
	}
	if _, ok := reply.(ResponseDoneAck); !ok {
		return fmt.Errorf("expected DoneAck, got %+v", reply)
	}
	return nil
}

func (m *MigrationStream[R, W]) IntoSender(plan SenderPlan) Sender[R, W] {
	return Sender[R, W]{link: m.link, plan: plan}
}

//sumtype:decl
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

func hello[R any, W any](ctx context.Context, link *link[R, W]) (HelloAck, error) {
	reply, _, err := link.request(ctx, RequestHello{Value: Hello{
		MjVersion:       core.PackageVersion,
		SchemaVersion:   store.StoreSchemaVersion(),
		ProtocolVersion: ProtocolVersion,
		OSFamily:        "unix",
	}})
	if err != nil {
		return HelloAck{}, err
	}
	helloAck, ok := reply.(ResponseHelloAck)
	if !ok {
		return HelloAck{}, fmt.Errorf("expected HelloAck, got %+v", reply)
	}
	ack := helloAck.Value
	switch ack.DestinationStatus.(type) {
	case DestinationStatusEmpty, DestinationStatusResumablePublication:
	case DestinationStatusExistingStore:
		return HelloAck{}, errors.New("the destination already has sessions or a config.toml; clean it manually or migrate into another instance with --dest-instance")
	case DestinationStatusContainerDaemon:
		return HelloAck{}, errors.New("the destination runs a container-hosted daemon, which migration does not support")
	}
	if !(ack.OSFamily == "unix" && ack.ProtocolVersion == ProtocolVersion) {
		return HelloAck{}, fmt.Errorf("the destination speaks another migration protocol (protocol %d, %s)", ack.ProtocolVersion, ack.OSFamily)
	}
	if ack.SchemaVersion != store.StoreSchemaVersion() {
		return HelloAck{}, fmt.Errorf("the destination's store schema is %d but this host's is %d; run the same Mjolnir version on both", ack.SchemaVersion, store.StoreSchemaVersion())
	}
	return *ack, nil
}

// The state Phase 1 leaves for Phase 2.
type Phase1 struct {
	destination HelloAck
	stageID     *string
	homeTargets []HomeTarget
	sent        map[scanKey]FileKind
}

type Sender[R any, W any] struct {
	link link[R, W]
	plan SenderPlan
}

// Rust: `Sender::new`.
func NewSender[R io.Reader, W io.Writer](plan SenderPlan, reader R, writer W) Sender[R, W] {
	return Sender[R, W]{link: newLink(reader, writer), plan: plan}
}

func (s *Sender[R, W]) Hello(ctx context.Context) (HelloAck, error) {
	return hello(ctx, &s.link)
}

// Phase 1, with daemon A running.
func (s *Sender[R, W]) Phase1(ctx context.Context) (Phase1, error) {
	destination, err := s.Hello(ctx)
	if err != nil {
		return Phase1{}, err
	}
	return s.Phase1WithHello(ctx, destination)
}

func (s *Sender[R, W]) Phase1WithHello(ctx context.Context, destination HelloAck) (Phase1, error) {
	homeTargets, err := s.homeTargets(destination.HomeDir)
	if err != nil {
		return Phase1{}, err
	}
	entries, stageID, err := s.manifest(ctx)
	if err != nil {
		return Phase1{}, err
	}
	sent := map[scanKey]FileKind{}
	for _, entry := range entries {
		sent[scanKey{V0: entry.Scope, V1: entry.RelPath}] = entry.Kind
	}
	if err := s.syncFiles(ctx, sent, homeTargets); err != nil {
		return Phase1{}, err
	}
	return Phase1{destination: destination, stageID: stageID, homeTargets: homeTargets, sent: sent}, nil
}

// Phase 2, the cutover. The fence on A is cleared and A restarted on any
// failure before B's activation commit. When the outcome of the commit is
// unknown, A stays fenced.
func (s *Sender[R, W]) Phase2(ctx context.Context, phase1 Phase1, hooks CutoverHooks) (SenderOutcome, error) {
	state := cutoverState{}
	commit, err := s.cutover(ctx, &phase1, hooks, &state)
	if err != nil {
		return SenderOutcome{}, senderRestoreSource(ctx, hooks, &state, err)
	}
	reply, _, err := s.link.request(ctx, RequestCommitPublication{Value: &commit})
	if err != nil {
		return SenderOutcome{}, uncertain(err)
	}
	ackReply, ok := reply.(ResponseCommitPublicationAck)
	if !ok {
		return SenderOutcome{}, uncertain(fmt.Errorf("unexpected reply %+v", reply))
	}
	switch ack := ackReply.Value.(type) {
	case CommitPublicationAckActivated:
		if err := hooks.Activated(ctx, &ack.Summary); err != nil {
			slog.Warn("source cleanup after activation failed", "error", err.Error())
		}
		if _, _, err := s.link.request(ctx, RequestDone{}); err != nil {
			slog.Debug("destination closed without DoneAck", "error", err.Error())
		}
		return SenderOutcome{Summary: ack.Summary, DaemonStarted: ack.DaemonStarted}, nil
	case CommitPublicationAckFailedBeforeCommit:
		return SenderOutcome{}, senderRestoreSource(ctx, hooks, &state,
			fmt.Errorf("the destination could not activate the migration: %s", ack.Error))
	}
	return SenderOutcome{}, uncertain(fmt.Errorf("unexpected reply %+v", ackReply.Value))
}

func (s *Sender[R, W]) cutover(ctx context.Context, phase1 *Phase1, hooks CutoverHooks, state *cutoverState) (CommitPublication, error) {
	state.locked = true
	if err := hooks.StopAndLock(ctx); err != nil {
		return CommitPublication{}, err
	}
	if err := hooks.Recheck(ctx); err != nil {
		return CommitPublication{}, err
	}
	fence, err := hooks.Fence(ctx, phase1.stageID)
	if err != nil {
		return CommitPublication{}, err
	}
	state.fenced = true
	commit, err := hooks.BuildCommit(ctx, &fence, &phase1.destination, phase1.homeTargets)
	if err != nil {
		return CommitPublication{}, err
	}
	if err := s.syncFiles(ctx, phase1.sent, phase1.homeTargets); err != nil {
		return CommitPublication{}, err
	}
	if err := s.sendStore(ctx, hooks); err != nil {
		return CommitPublication{}, err
	}
	return commit, s.link.drain(ctx)
}

func (s *Sender[R, W]) homeTargets(destinationHome string) ([]HomeTarget, error) {
	targets := make([]HomeTarget, 0, len(s.plan.HomeCopies))
	for _, copy := range s.plan.HomeCopies {
		relPath, ok := core.PathStripPrefix(copy.Destination, destinationHome)
		if !ok {
			return nil, fmt.Errorf("%s is not under the destination home %s: prefix not found", copy.Destination, destinationHome)
		}
		if err := ValidateRelativePath(relPath); err != nil {
			return nil, err
		}
		targets = append(targets, HomeTarget{RelPath: relPath, Private: copy.Private})
	}
	return targets, nil
}

// manifest is what B has staged already, and the identity of its staging.
func (s *Sender[R, W]) manifest(ctx context.Context) ([]StagedEntry, *string, error) {
	if err := s.link.drain(ctx); err != nil {
		return nil, nil, err
	}
	if err := s.link.send(ctx, RequestStageManifest{Files: true, HashFiles: false}, nil); err != nil {
		return nil, nil, err
	}
	entries := []StagedEntry{}
	for {
		reply, _, err := s.link.recv(ctx)
		if err != nil {
			return nil, nil, err
		}
		page, ok := reply.(ResponseStageManifestAck)
		if !ok {
			return nil, nil, fmt.Errorf("expected a manifest page, got %+v", reply)
		}
		entries = append(entries, page.Value.Entries...)
		if page.Value.Last {
			return entries, page.Value.StageID, nil
		}
	}
}

func (s *Sender[R, W]) removeStaged(ctx context.Context, scope TransferScope, relPath string) error {
	if err := s.link.send(ctx, RequestRemoveFile{Scope: scope, RelPath: relPath}, nil); err != nil {
		return err
	}
	return s.link.operationSent(ctx)
}

// sendStore sends the store as its server writes it out.
func (s *Sender[R, W]) sendStore(ctx context.Context, hooks CutoverHooks) error {
	// How long it is shows only at its end.
	if err := s.link.send(ctx, RequestPutFileStart{
		Scope: TransferScopeStore, RelPath: storeCopyName, Kind: FileKindRegular{Mode: 0o600},
	}, nil); err != nil {
		return err
	}
	chunks := &chunkSender{hasher: sha256.New(), send: func(request Request, payload []byte) error {
		return s.link.send(ctx, request, payload)
	}}
	buffered := bufio.NewWriterSize(chunks, BlockBytes)
	if err := hooks.CopyStore(ctx, buffered); err != nil {
		return fmt.Errorf("copy the store: %w", err)
	}
	if err := buffered.Flush(); err != nil {
		return err
	}
	if err := chunks.end(); err != nil {
		return err
	}
	return s.link.operationSent(ctx)
}

// chunkSender sends what is written to it as the chunks of one file.
type chunkSender struct {
	send   func(Request, []byte) error
	hasher hash.Hash
	sent   uint64
}

func (c *chunkSender) Write(data []byte) (int, error) {
	written := 0
	for chunk := range slices.Chunk(data, BlockBytes) {
		payload, err := Compress(chunk)
		if err != nil {
			return written, err
		}
		if err := c.send(RequestPutFileChunk{RawLen: uint32(len(chunk))}, payload); err != nil {
			return written, err
		}
		c.hasher.Write(chunk)
		c.sent += uint64(len(chunk))
		written += len(chunk)
	}
	return written, nil
}

func (c *chunkSender) end() error {
	return c.send(RequestPutFileEnd{SHA256: Hex(c.hasher.Sum(nil))}, nil)
}

// Bring B's staged files in line with the source now.
func (s *Sender[R, W]) syncFiles(ctx context.Context, sent map[scanKey]FileKind, homeTargets []HomeTarget) error {
	source, err := scanSource(ctx, &s.plan, homeTargets)
	if err != nil {
		return err
	}
	for _, key := range sortedScanKeys(source) {
		entry := source[key]
		// A live SQLite file's newest pages can sit in its WAL without
		// changing the file's size or time, so a snapshot is never skipped.
		_, snapshot := entry.origin.(originSnapshot)
		if known, held := sent[key]; !snapshot && held && known == entry.kind {
			continue
		}
		_, regular := entry.kind.(FileKindRegular)
		switch origin := entry.origin.(type) {
		case originFile:
			if !regular {
				break
			}
			outcome, err := s.putRegular(ctx, key.V0, key.V1, entry.kind, origin.value)
			if err != nil {
				return err
			}
			// Still changing while read: B holds a valid copy of some
			// moment, but it is not recorded as current, so the next
			// scan sends the file again.
			if outcome == putOutcomeSentChangedSize || outcome == putOutcomeVanished {
				continue
			}
			sent[key] = entry.kind
			continue
		case originSnapshot:
			if !regular {
				break
			}
			path := origin.value
			type snapshotResult struct {
				file *os.File
				err  error
			}
			taken, err := core.SpawnBlockingIn(ctx, func() snapshotResult {
				file, err := snapshotSqlite(path)
				return snapshotResult{file: file, err: err}
			}).Join(ctx)
			if err != nil {
				return fmt.Errorf("join SQLite snapshot: %w", err)
			}
			if taken.err != nil {
				return taken.err
			}
			// The announced stamp covers the database and its WAL, so
			// the snapshot's own size is never equal to it.
			outcome, err := s.putRegular(ctx, key.V0, key.V1, entry.kind, taken.file.Name())
			_ = taken.file.Close()
			_ = os.Remove(taken.file.Name())
			if err != nil {
				return err
			}
			if outcome == putOutcomeVanished {
				continue
			}
			sent[key] = entry.kind
			continue
		case originNothing:
		}
		if err := s.link.send(ctx, RequestPutFileStart{Scope: key.V0, RelPath: key.V1, Kind: entry.kind}, nil); err != nil {
			return err
		}
		if err := s.link.operationSent(ctx); err != nil {
			return err
		}
		sent[key] = entry.kind
	}
	// B creates the parent directories of what it receives (for example
	// `.secrets/` above a copied credential); they are not stale.
	parents := map[scanKey]struct{}{}
	for key := range source {
		for ancestor, ok := core.HostPathParent(key.V1); ok && ancestor != ""; ancestor, ok = core.HostPathParent(ancestor) {
			parents[scanKey{V0: key.V0, V1: ancestor}] = struct{}{}
		}
	}
	stale := []scanKey{}
	for _, key := range sortedScanKeys(sent) {
		_, inSource := source[key]
		_, isParent := parents[key]
		if !inSource && !isParent {
			stale = append(stale, key)
		}
	}
	for _, key := range stale {
		if err := s.removeStaged(ctx, key.V0, key.V1); err != nil {
			return err
		}
		delete(sent, key)
	}
	return s.link.drain(ctx)
}

// Stream one regular file, finishing validly with the SHA-256 of the
// bytes actually read even when the file changed size under the read.
func (s *Sender[R, W]) putRegular(ctx context.Context, scope TransferScope, relPath string, kind FileKind, path string) (putOutcome, error) {
	var announced *uint64
	if regular, ok := kind.(FileKindRegular); ok {
		announced = &regular.Size
	}
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return putOutcomeVanished, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	if err := s.link.send(ctx, RequestPutFileStart{Scope: scope, RelPath: relPath, Kind: kind}, nil); err != nil {
		return 0, err
	}
	chunks := &chunkSender{hasher: sha256.New(), send: func(request Request, payload []byte) error {
		return s.link.send(ctx, request, payload)
	}}
	buffer := make([]byte, BlockBytes)
	for {
		filled, err := readFull(ctx, file, buffer)
		if err != nil {
			return 0, err
		}
		if filled == 0 {
			break
		}
		if _, err := chunks.Write(buffer[:filled]); err != nil {
			return 0, err
		}
	}
	if err := chunks.end(); err != nil {
		return 0, err
	}
	if err := s.link.operationSent(ctx); err != nil {
		return 0, err
	}
	if announced == nil || *announced == chunks.sent {
		return putOutcomeSentExact, nil
	}
	return putOutcomeSentChangedSize, nil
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

// String is the variant name Rust's derived Debug prints.
func (p putOutcome) String() string { //l10n:ignore debug form for logs and test failures
	switch p {
	case putOutcomeSentExact:
		return "SentExact"
	case putOutcomeSentChangedSize:
		return "SentChangedSize"
	case putOutcomeVanished:
		return "Vanished"
	}
	return fmt.Sprintf("putOutcome(%d)", int(p))
}

// Rust derives: Default
type cutoverState struct {
	locked bool
	fenced bool
}

func uncertain(errorArg error) error {
	return fmt.Errorf("the destination may or may not have activated the migration; this host stays fenced. Run `mj daemon status` on the destination before taking any manual action: %w", errorArg)
}

// Undo the cutover on A after a failure that happened before B committed.
func senderRestoreSource(ctx context.Context, hooks CutoverHooks, state *cutoverState, errorArg error) error {
	notes := []string{}
	if state.fenced {
		if err := hooks.ClearFence(ctx); err != nil {
			notes = append(notes, fmt.Sprintf("could not clear the fence: %v", err))
		}
	}
	if state.locked {
		if err := hooks.Rollback(ctx); err != nil {
			notes = append(notes, fmt.Sprintf("could not restart the daemon: %v", err))
		}
	}
	if len(notes) == 0 {
		return fmt.Errorf("the migration was rolled back and the source daemon restarted: %w", errorArg)
	}
	return fmt.Errorf("the migration failed and the source could not be fully restored: %s: %w", strings.Join(notes, "; "), errorArg)
}

// readFull fills `buffer` from `file` unless the file ends first, and says
// how many bytes it read.
func readFull(ctx context.Context, file io.Reader, buffer []byte) (int, error) {
	filled := 0
	for filled < len(buffer) {
		if err := ctx.Err(); err != nil {
			return filled, err
		}
		count, err := file.Read(buffer[filled:])
		filled += count
		if errors.Is(err, io.EOF) || (err == nil && count == 0) {
			break
		}
		if err != nil {
			return filled, err
		}
	}
	return filled, nil
}

var sqliteMagic = []byte("SQLite format 3\x00")

func isSqliteFile(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close() //nolint:errcheck // read-only handle
	magic := make([]byte, len(sqliteMagic))
	if _, err := io.ReadFull(file, magic); err != nil {
		return false
	}
	return bytes.Equal(magic, sqliteMagic)
}

// SQLite's primary result codes for a database another connection holds.
const (
	sqliteResultBusy   = 5
	sqliteResultLocked = 6
)

// A consistent copy of a SQLite database that another process may be
// writing. The `-wal` and `-shm` files are not copied; the snapshot is whole.
func snapshotSqlite(path string) (*os.File, error) {
	source, err := sql.Open("sqlite", core.SQLiteFileURI(path, "mode=ro"))
	if err != nil {
		return nil, fmt.Errorf("open %s for a snapshot: %w", path, err)
	}
	defer source.Close()
	ctx := context.Background()
	connection, err := source.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("open %s for a snapshot: %w", path, err)
	}
	defer connection.Close()
	if _, err := connection.ExecContext(ctx, "PRAGMA busy_timeout = 5000"); err != nil {
		return nil, err
	}
	snapshot, err := os.CreateTemp("", "mj-snapshot-")
	if err != nil {
		return nil, err
	}
	discard := func() {
		_ = snapshot.Close()
		_ = os.Remove(snapshot.Name())
	}
	err = connection.Raw(func(driverConn any) error {
		backuper, ok := driverConn.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("the SQLite driver cannot back up a database")
		}
		backup, err := backuper.NewBackup(core.SQLiteFileURI(snapshot.Name(), ""))
		if err != nil {
			return err
		}
		// `run_to_completion(256, 50ms)`: 256 pages a step, a pause after every
		// step that leaves pages or finds a writer.
		for {
			more, err := backup.Step(256)
			if err == nil && !more {
				return backup.Finish()
			}
			if err != nil {
				var failure *sqlite.Error
				if !errors.As(err, &failure) || (failure.Code()&0xff != sqliteResultBusy && failure.Code()&0xff != sqliteResultLocked) {
					_ = backup.Finish()
					return err
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	if err != nil {
		discard()
		return nil, fmt.Errorf("snapshot %s: %w", path, err)
	}
	return snapshot, nil
}

func scanSource(ctx context.Context, plan *SenderPlan, homeTargets []HomeTarget) (map[scanKey]sourceEntry, error) {
	if len(plan.HomeCopies) != len(homeTargets) {
		return nil, errors.New("home copies and targets differ in number")
	}
	dataDir := plan.DataDir
	configDir := plan.ConfigDir
	sessionwikiDb := plan.SessionwikiDb
	includeLogs := plan.IncludeLogs
	dereference := plan.DereferenceConfigPaths
	type home struct {
		source  string
		relPath string
		private bool
	}
	homes := make([]home, 0, len(plan.HomeCopies))
	for index, copy := range plan.HomeCopies {
		homes = append(homes, home{source: copy.Source, relPath: homeTargets[index].RelPath, private: homeTargets[index].Private})
	}
	type scanned struct {
		out map[scanKey]sourceEntry
		err error
	}
	joined, err := core.SpawnBlockingIn(ctx, func() scanned {
		out := map[scanKey]sourceEntry{}
		// The external history index stays on this host.
		excluded := map[string]struct{}{}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			excluded[sessionwikiDb+suffix] = struct{}{}
		}
		excluded[core.PathPush(dataDir, "sessionwiki")] = struct{}{}
		err := scanLayout(dataDir, TransferScopeData, func(relative string) bool {
			classification := core.ClassifyDataEntry(relative)
			switch {
			case classification.Kind == core.ClassificationUnknown:
				return true
			case classification.Kind == core.ClassificationKnown && classification.Action == core.MigrateActionCopy:
				return true
			case classification.Kind == core.ClassificationKnown && classification.Action == core.MigrateActionCopyOptional:
				return includeLogs
			}
			return false
		}, excluded, map[string]struct{}{}, out)
		if err != nil {
			return scanned{err: err}
		}
		err = scanLayout(configDir, TransferScopeConfig, func(relative string) bool {
			classification := core.ClassifyConfigEntry(relative)
			switch {
			case classification.Kind == core.ClassificationUnknown:
				return true
			case classification.Kind == core.ClassificationKnown && classification.Action == core.MigrateActionCopy:
				return true
			case classification.Kind == core.ClassificationKnown && classification.Action == core.MigrateActionCopyOptional:
				return includeLogs
			}
			return false
		}, map[string]struct{}{}, dereference, out)
		if err != nil {
			return scanned{err: err}
		}
		for _, entry := range homes {
			if err := scanHome(entry.source, entry.relPath, entry.private, out); err != nil {
				return scanned{err: err}
			}
		}
		return scanned{out: out}
	}).Join(ctx)
	if err != nil {
		return nil, fmt.Errorf("join source scan: %w", err)
	}
	return joined.out, joined.err
}

// One copied home entry: a dereferenced credential file, or a tree whose
// symlinks stay symlinks and whose `opencode.db` is snapshotted, not copied.
func scanHome(source string, relPath string, private bool, out map[scanKey]sourceEntry) error {
	if private {
		metadata, err := os.Stat(source)
		if err != nil {
			return fmt.Errorf("credential %s does not resolve: %w", source, err)
		}
		if !metadata.Mode().IsRegular() {
			return fmt.Errorf("credential %s is not a regular file", source)
		}
		mode := uint32(0o600)
		out[scanKey{V0: TransferScopeHome, V1: relPath}] = sourceEntry{
			kind:   regularKind(metadata, &mode),
			origin: originFile{value: source},
		}
		return nil
	}
	// A profile home that is itself a symlink to a directory is carried as a
	// real directory (its target's contents); links inside it stay links.
	root, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("profile home %s does not resolve: %w", source, err)
	}
	if !root.IsDir() {
		return scanHomeVisit(source, relPath, out)
	}
	out[scanKey{V0: TransferScopeHome, V1: relPath}] = sourceEntry{
		kind:   FileKindDirectory{Mode: unixMode(root, 0o755)},
		origin: originNothing{},
	}
	children, err := readDirectory(source)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := scanHomeVisit(core.PathPush(source, child.Name()), core.PathPush(relPath, child.Name()), out); err != nil {
			return err
		}
	}
	return nil
}

// Nested in `scan_home` in Rust.
func scanHomeVisit(absolute string, relative string, out map[scanKey]sourceEntry) error {
	metadata, err := os.Lstat(absolute)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", absolute, err)
	}
	key := scanKey{V0: TransferScopeHome, V1: relative}
	switch {
	case metadata.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(absolute)
		if err != nil {
			return fmt.Errorf("read link %s: %w", absolute, err)
		}
		out[key] = sourceEntry{kind: FileKindSymlink{Target: target}, origin: originNothing{}}
	case metadata.IsDir():
		out[key] = sourceEntry{kind: FileKindDirectory{Mode: unixMode(metadata, 0o755)}, origin: originNothing{}}
		children, err := readDirectory(absolute)
		if err != nil {
			return err
		}
		for _, child := range children {
			if err := scanHomeVisit(core.PathPush(absolute, child.Name()), core.PathPush(relative, child.Name()), out); err != nil {
				return err
			}
		}
	case metadata.Mode().IsRegular():
		name, hasName := core.HostPathFileName(absolute)
		parent, _ := core.HostPathParent(absolute)
		siblingDatabase := func(suffix string) (string, bool) {
			stem, found := strings.CutSuffix(name, suffix)
			if !hasName || !found {
				return "", false
			}
			return core.PathPush(parent, stem), true
		}
		switch {
		case hasName && name == "opencode.db" && isSqliteFile(absolute):
			// The live database's newest pages may still be in its WAL.
			wal := core.PathPush(parent, "opencode.db-wal")
			walMetadata, walErr := os.Stat(wal)
			size := uint64(metadata.Size())
			modified := mtimeNs(metadata)
			if walErr == nil {
				size += uint64(walMetadata.Size())
				modified = max(modified, mtimeNs(walMetadata))
			}
			out[key] = sourceEntry{
				kind: FileKindRegular{
					Size:    size,
					Mode:    unixMode(metadata, 0o644),
					MtimeNs: modified,
				},
				origin: originSnapshot{value: absolute},
			}
		case slices.ContainsFunc([]string{"-wal", "-shm"}, func(suffix string) bool {
			database, found := siblingDatabase(suffix)
			if !found {
				return false
			}
			databaseName, hasDatabaseName := core.HostPathFileName(database)
			return hasDatabaseName && databaseName == "opencode.db" && isSqliteFile(database)
		}):
			// Covered by the snapshot.
		default:
			out[key] = sourceEntry{kind: regularKind(metadata, nil), origin: originFile{value: absolute}}
		}
	}
	return nil
}

// A scan failure names the directory: the person has to find and fix it,
// and a bare "Permission denied" does not say where.
func readDirectory(path string) ([]os.DirEntry, error) {
	directory, err := os.Open(path)
	if err != nil {
		return nil, directoryError(path, err)
	}
	defer directory.Close() //nolint:errcheck // read-only handle
	entries, err := directory.ReadDir(-1)
	// An entry that vanished while the directory was read is skipped.
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, directoryError(path, err)
	}
	return entries, nil
}

func directoryError(path string, errorArg error) error {
	return fmt.Errorf("read directory %s: %w", path, errorArg)
}

func regularKind(metadata os.FileInfo, mode *uint32) FileKind {
	permissions := unixMode(metadata, 0o644)
	if mode != nil {
		permissions = *mode
	}
	return FileKindRegular{
		Size:    uint64(metadata.Size()),
		Mode:    permissions,
		MtimeNs: mtimeNs(metadata),
	}
}

// Walk `root` and record what `include` accepts, by path relative to `root`.
// Directories are always recorded so empty ones and their modes survive.
func scanLayout(root string, scope TransferScope, include func(string) bool, excludedAbsolute map[string]struct{}, dereference map[string]struct{}, out map[scanKey]sourceEntry) error {
	directory, err := os.Open(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", root, err)
	}
	entries, err := directory.ReadDir(-1)
	directory.Close() //nolint:errcheck // read-only handle
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return directoryError(root, err)
	}
	for _, entry := range entries {
		if err := scanLayoutVisit(root, entry.Name(), scope, include, excludedAbsolute, dereference, out); err != nil {
			return err
		}
	}
	return nil
}

// Nested in `scan_layout` in Rust.
func scanLayoutVisit(root string, relative string, scope TransferScope, include func(string) bool, excludedAbsolute map[string]struct{}, dereference map[string]struct{}, out map[scanKey]sourceEntry) error {
	absolute := core.PathPush(root, relative)
	if pathSetContains(excludedAbsolute, absolute) || !include(relative) {
		return nil
	}
	metadata, err := os.Lstat(absolute)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", absolute, err)
	}
	key := scanKey{V0: scope, V1: relative}
	switch {
	case metadata.Mode()&fs.ModeSymlink != 0:
		if pathSetContains(dereference, relative) {
			target, err := os.Stat(absolute)
			switch {
			case err != nil:
				return fmt.Errorf("credential link %s does not resolve: %w", absolute, err)
			case !target.Mode().IsRegular():
				return fmt.Errorf("credential %s is not a regular file", absolute)
			}
			mode := uint32(0o600)
			out[key] = sourceEntry{kind: regularKind(target, &mode), origin: originFile{value: absolute}}
			return nil
		}
		target, err := os.Readlink(absolute)
		if err != nil {
			return fmt.Errorf("read link %s: %w", absolute, err)
		}
		out[key] = sourceEntry{kind: FileKindSymlink{Target: target}, origin: originNothing{}}
	case metadata.IsDir():
		out[key] = sourceEntry{kind: FileKindDirectory{Mode: unixMode(metadata, 0o755)}, origin: originNothing{}}
		children, err := readDirectory(absolute)
		if err != nil {
			return err
		}
		for _, child := range children {
			if err := scanLayoutVisit(root, core.PathPush(relative, child.Name()), scope, include, excludedAbsolute, dereference, out); err != nil {
				return err
			}
		}
	case metadata.Mode().IsRegular():
		out[key] = sourceEntry{kind: regularKind(metadata, nil), origin: originFile{value: absolute}}
	}
	return nil
}

// Run both phases in order.
func RunMigrationSender(ctx context.Context, plan SenderPlan, reader io.Reader, writer io.Writer, hooks CutoverHooks) (SenderOutcome, error) {
	sender := NewSender(plan, reader, writer)
	phase1, err := sender.Phase1(ctx)
	if err != nil {
		return SenderOutcome{}, err
	}
	return sender.Phase2(ctx, phase1, hooks)
}
