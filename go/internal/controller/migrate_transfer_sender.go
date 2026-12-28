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
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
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
	case TransferScopeSessionWiki:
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

// The size of the buffers around the migration stream.
const streamBufferBytes = 256 * 1024

// What the source's `mj migrate` hands to the transfer engine.
type SenderPlan struct {
	migrationSourceLayout
	HomeCopies         []HomeCopy
	MigrateSessionwiki bool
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
	Recheck(ctx context.Context, pinnedUserVersion int64, layout *migrationSourceLayout) error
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

type pin struct {
	target     DbTarget
	handle     PinHandle
	dbPath     string
	initialWal WalIdentity
}

// dropPins is what dropping a `Vec<Pin>` does: each helper's process group is
// killed, without waiting for it.
func dropPins(pins []pin) {
	for index := range pins {
		if child := pins[index].handle.child; child != nil {
			child.Close()
		}
	}
}

func hello[R any, W any](ctx context.Context, link *link[R, W]) (HelloAck, error) {
	reply, _, err := link.request(ctx, RequestHello{Value: Hello{
		MjVersion:       core.PackageVersion,
		SchemaVersion:   store.StoreSchemaVersion,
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
		return HelloAck{}, errors.New("the destination already has an mj.sqlite3 or config.toml; clean it manually or migrate into another instance with --dest-instance")
	case DestinationStatusContainerDaemon:
		return HelloAck{}, errors.New("the destination runs a container-hosted daemon, which migration does not support")
	}
	if !(ack.OSFamily == "unix" && ack.ProtocolVersion == ProtocolVersion) {
		return HelloAck{}, fmt.Errorf("the destination speaks another migration protocol (protocol %d, %s)", ack.ProtocolVersion, ack.OSFamily)
	}
	if ack.SchemaVersion != store.StoreSchemaVersion {
		return HelloAck{}, fmt.Errorf("the destination's store schema is %d but this host's is %d; run the same Mjolnir version on both", ack.SchemaVersion, store.StoreSchemaVersion)
	}
	return *ack, nil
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

func (s *Sender[R, W]) Phase1WithHello(ctx context.Context, destination HelloAck) (result Phase1, failure error) {
	homeTargets, err := s.homeTargets(destination.HomeDir)
	if err != nil {
		return Phase1{}, err
	}
	targets := []DbTarget{DbTargetMain}
	if s.plan.MigrateSessionwiki {
		targets = append(targets, DbTargetSessionWiki)
	}

	// Everything that is not a database first, so no pin is held while the
	// bulk of sessions/ and tool-details/ moves.
	manifest, err := s.manifest(ctx, true, nil)
	if err != nil {
		return Phase1{}, err
	}
	stageID := manifest.V2
	sent := map[scanKey]FileKind{}
	for _, entry := range manifest.V0 {
		sent[scanKey{V0: entry.Scope, V1: entry.RelPath}] = entry.Kind
	}
	if err := s.syncFiles(ctx, destination, sent, homeTargets); err != nil {
		return Phase1{}, err
	}
	// A WAL left by an earlier run belongs to that run's pin generation.
	for _, name := range databaseSideFiles(&s.plan) {
		if err := s.removeStaged(ctx, name.V0, name.V1); err != nil {
			return Phase1{}, err
		}
		delete(sent, name)
	}

	if s.plan.WarmBasePass {
		manifest, err := s.manifest(ctx, false, targets)
		if err != nil {
			return Phase1{}, err
		}
		for _, target := range targets {
			if _, held := manifest.V1[target]; !held {
				if err := s.patchPass(ctx, target, nil); err != nil {
					return Phase1{}, err
				}
			}
		}
	}

	pins := []pin{}
	// The helpers go with a failure, as dropping the vector kills them.
	defer func() {
		if failure != nil {
			dropPins(pins)
		}
	}()
	for _, target := range targets {
		dbPath := s.dbPath(target)
		command := s.plan.PinCommand(dbPath)
		handle, err := PinHandleSpawn(ctx, command)
		if err != nil {
			return Phase1{}, fmt.Errorf("pin %s: %w", dbPath, err)
		}
		initialWal, err := WalIdentityInspect(dbPath)
		if err != nil {
			dropPins([]pin{{handle: handle}})
			return Phase1{}, err
		}
		pins = append(pins, pin{target: target, handle: handle, dbPath: dbPath, initialWal: initialWal})
	}
	// Under the pins: always hash the live source against what B holds now.
	manifest, err = s.manifest(ctx, false, targets)
	if err != nil {
		return Phase1{}, err
	}
	for index, target := range targets {
		var staged *[][]byte
		if digests, held := manifest.V1[target]; held {
			staged = &digests
		}
		if err := s.patchPass(ctx, target, staged); err != nil {
			return Phase1{}, err
		}
		if err := pins[index].handle.EnsureAlive(); err != nil {
			return Phase1{}, err
		}
	}
	if err := s.link.drain(ctx); err != nil {
		return Phase1{}, err
	}
	return Phase1{
		destination: destination,
		stageID:     stageID,
		homeTargets: homeTargets,
		sent:        sent,
		pins:        pins,
	}, nil
}

// Phase 2, the cutover. The fence on A is cleared and A restarted on any
// failure before B's activation commit. When the outcome of the commit is
// unknown, A stays fenced.
func (s *Sender[R, W]) Phase2(ctx context.Context, phase1 Phase1, hooks CutoverHooks) (SenderOutcome, error) {
	state := cutoverState{}
	commit, err := s.cutover(ctx, &phase1, hooks, &state)
	if err != nil {
		// Drop the pins (and kill their helpers) before A restarts.
		dropPins(phase1.pins)
		phase1.pins = nil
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
		dropPins(phase1.pins)
		phase1.pins = nil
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
	if len(phase1.pins) == 0 {
		return CommitPublication{}, errors.New("no database is pinned")
	}
	userVersion := phase1.pins[0].handle.UserVersion()
	if err := hooks.Recheck(ctx, userVersion, &s.plan.migrationSourceLayout); err != nil {
		return CommitPublication{}, err
	}
	fence, err := hooks.Fence(ctx, phase1.stageID)
	if err != nil {
		return CommitPublication{}, err
	}
	state.fenced = true
	for index := range phase1.pins {
		pin := &phase1.pins[index]
		if err := pin.handle.EnsureAlive(); err != nil {
			return CommitPublication{}, err
		}
		current, err := WalIdentityInspect(pin.dbPath)
		if err != nil {
			return CommitPublication{}, err
		}
		if !pin.initialWal.IsValidContinuation(&current) {
			return CommitPublication{}, fmt.Errorf("the write-ahead log of %s changed identity during the migration; the pinned copy cannot be completed", pin.dbPath)
		}
	}
	commit, err := hooks.BuildCommit(ctx, &fence, &phase1.destination, phase1.homeTargets)
	if err != nil {
		return CommitPublication{}, err
	}
	commit.RewriteSpec.SharedSourceRoot = s.plan.shared
	// The WALs, then whatever else changed. Neither `-shm` is ever sent.
	for index := range phase1.pins {
		if err := s.sendWal(ctx, phase1.pins[index].target, phase1.pins[index].dbPath); err != nil {
			return CommitPublication{}, err
		}
	}
	if err := s.syncFiles(ctx, phase1.destination, phase1.sent, phase1.homeTargets); err != nil {
		return CommitPublication{}, err
	}
	if err := s.link.drain(ctx); err != nil {
		return CommitPublication{}, err
	}
	// Sending the WALs and files took time; the pins must have held throughout.
	for index := range phase1.pins {
		pin := &phase1.pins[index]
		if err := pin.handle.EnsureAlive(); err != nil {
			return CommitPublication{}, err
		}
		current, err := WalIdentityInspect(pin.dbPath)
		if err != nil {
			return CommitPublication{}, err
		}
		if !pin.initialWal.IsValidContinuation(&current) {
			return CommitPublication{}, fmt.Errorf("the write-ahead log of %s changed identity while it was copied", pin.dbPath)
		}
	}
	pins := phase1.pins
	phase1.pins = nil
	for index := range pins {
		if err := pins[index].handle.Release(ctx); err != nil {
			// The helpers not yet released are dropped with the vector.
			dropPins(pins[index+1:])
			return CommitPublication{}, err
		}
	}
	return commit, nil
}

func (s *Sender[R, W]) dbPath(target DbTarget) string {
	if target == DbTargetMain {
		return core.DataLayoutAt(s.plan.dataDir).Database()
	}
	return s.plan.sessionwikiDb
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

func (s *Sender[R, W]) manifest(ctx context.Context, files bool, blocks []DbTarget) (stagedManifest, error) {
	if err := s.link.drain(ctx); err != nil {
		return stagedManifest{}, err
	}
	requested := slices.Clone(blocks)
	if requested == nil {
		requested = []DbTarget{}
	}
	if err := s.link.send(ctx, RequestStageManifest{Files: files, HashFiles: false, Blocks: requested}, nil); err != nil {
		return stagedManifest{}, err
	}
	entries := []StagedEntry{}
	digests := map[DbTarget][][]byte{}
	for {
		reply, payload, err := s.link.recv(ctx)
		if err != nil {
			return stagedManifest{}, err
		}
		ackReply, ok := reply.(ResponseStageManifestAck)
		if !ok {
			return stagedManifest{}, fmt.Errorf("expected a manifest page, got %+v", reply)
		}
		page := ackReply.Value
		entries = append(entries, page.Entries...)
		if blockPage := page.Blocks; blockPage != nil {
			target := digests[blockPage.Target]
			if uint64(len(target)) != blockPage.FirstBlock || len(payload)%32 != 0 {
				return stagedManifest{}, errors.New("manifest digest pages arrived out of order")
			}
			for offset := 0; offset+32 <= len(payload); offset += 32 {
				target = append(target, slices.Clone(payload[offset:offset+32]))
			}
			digests[blockPage.Target] = target
		}
		if page.Last {
			return stagedManifest{V0: entries, V1: digests, V2: page.StageID}, nil
		}
	}
}

func (s *Sender[R, W]) removeStaged(ctx context.Context, scope TransferScope, relPath string) error {
	if err := s.link.send(ctx, RequestRemoveFile{Scope: scope, RelPath: relPath}, nil); err != nil {
		return err
	}
	return s.link.operationSent(ctx)
}

// Compare the live database with `staged` block digests and send the
// blocks that differ. With no digests every block is sent.
func (s *Sender[R, W]) patchPass(ctx context.Context, target DbTarget, staged *[][]byte) error {
	path := s.dbPath(target)
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	metadata, err := file.Stat()
	if err != nil {
		return err
	}
	totalSize := uint64(metadata.Size())
	if err := s.link.send(ctx, RequestPatchBlocksBegin{Target: target, TotalSize: totalSize}, nil); err != nil {
		return err
	}
	buffer := make([]byte, BlockBytes)
	var offset, index uint64
	for offset < totalSize {
		want := min(uint64(BlockBytes), totalSize-offset)
		filled, err := readFull(ctx, file, buffer[:want])
		if err != nil {
			return err
		}
		if filled == 0 {
			break
		}
		block := buffer[:filled]
		digest := sha256.Sum256(block)
		unchanged := staged != nil && index < uint64(len(*staged)) && bytes.Equal((*staged)[index], digest[:])
		if !unchanged {
			payload, err := Compress(block)
			if err != nil {
				return err
			}
			request := RequestPatchBlock{Index: index, RawLen: uint32(filled), SHA256: Hex(digest[:])}
			if err := s.link.send(ctx, request, payload); err != nil {
				return err
			}
		}
		offset += uint64(filled)
		index++
	}
	if err := s.link.send(ctx, RequestPatchBlocksEnd{}, nil); err != nil {
		return err
	}
	return s.link.operationSent(ctx)
}

// The complete WAL of a pinned database, or its removal when A has none.
func (s *Sender[R, W]) sendWal(ctx context.Context, target DbTarget, dbPath string) error {
	scope, name := TransferScopeData, mainWal
	if target == DbTargetSessionWiki {
		scope, name = TransferScopeSessionWiki, wikiWal
	}
	wal := WalPath(dbPath)
	metadata, err := os.Lstat(wal)
	switch {
	case err == nil:
		length := uint64(metadata.Size())
		kind := FileKindRegular{Size: length, Mode: 0o600, MtimeNs: mtimeNs(metadata)}
		// Exactly the length present at the cutover: a WAL that another
		// process keeps appending to is cut at that boundary, and one
		// that shrank or vanished is an error.
		outcome, err := s.putRegular(ctx, scope, name, kind, wal, &length)
		if err != nil {
			return err
		}
		if outcome != putOutcomeSentExact {
			return fmt.Errorf("the write-ahead log %s changed while it was copied (%s)", wal, outcome)
		}
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return s.removeStaged(ctx, scope, name)
	}
	return fmt.Errorf("inspect %s: %w", wal, err)
}

// Rebuild a shared source's internal links from their published locations.
// Only links between separate destination roots need an absolute target.
func (l migrationSourceLayout) relocateLink(key scanKey, link FileKindSymlink, source map[scanKey]sourceEntry, destination HelloAck) (FileKindSymlink, error) {
	if key.V0 != TransferScopeData && key.V0 != TransferScopeConfig {
		return link, nil
	}
	suffix := l.sharedLinkSuffix(key, link.Target)
	if suffix == "" {
		return link, nil
	}
	// A link to the root itself stays in its own tree if the destination splits.
	owner := key.V0
	if suffix != "." {
		suffix = filepath.Clean(suffix)
		owner = l.scope(core.PathComponents(suffix)[0])
		if !publishesLinkTarget(owner, suffix, source) {
			return link, nil
		}
	}
	if owner == key.V0 || destination.sharedRoots() {
		relative, err := filepath.Rel(filepath.Dir(key.V1), suffix)
		if err != nil {
			return link, fmt.Errorf("relocate migration link %s: %w", key.V1, err)
		}
		link.Target = filepath.ToSlash(relative)
	} else if owner == TransferScopeData {
		link.Target = core.PathPush(destination.DataDir, suffix)
	} else {
		link.Target = core.PathPush(destination.ConfigDir, suffix)
	}
	return link, nil
}

// Return "." for the root, or the suffix below its deepest alias. Keep a
// named leaf intact even when it is itself a symlink to the root.
func (l migrationSourceLayout) sharedLinkSuffix(key scanKey, target string) string {
	if filepath.IsAbs(target) {
		return ""
	}
	// Cleaning ".." can hide a missing or non-directory path component.
	parent := core.PathPush(l.root(key.V0), filepath.Dir(key.V1))
	raw := core.PathPush(parent, target)
	rawInfo, err := os.Lstat(raw)
	if err != nil {
		return ""
	}
	root, err := os.Stat(l.dataDir)
	if err != nil {
		return ""
	}
	if os.SameFile(root, rawInfo) {
		return "."
	}
	path := core.ResolveParentSteps(raw)
	for dir, ok := core.HostPathParent(path); ok; dir, ok = core.HostPathParent(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(root, info) {
			suffix, _ := core.StripNormalPrefix(path, dir)
			return suffix
		}
	}
	if rawInfo.Mode()&os.ModeSymlink != 0 {
		if info, err := os.Stat(raw); err == nil && os.SameFile(root, info) {
			return "."
		}
	}
	return ""
}

// The main database is published separately from the scanned files. A
// directory link is scanned only at its own name, never at its children.
func publishesLinkTarget(scope TransferScope, suffix string, source map[scanKey]sourceEntry) bool {
	if scope == TransferScopeData && suffix == mainDb {
		return true
	}
	for name := suffix; name != "."; name = filepath.Dir(name) {
		if entry, found := source[scanKey{scope, name}]; found {
			_, alias := entry.kind.(FileKindSymlink)
			return name == suffix || alias
		}
	}
	return false
}

// Bring B's staged non-database files in line with the source now.
func (s *Sender[R, W]) syncFiles(ctx context.Context, destination HelloAck, sent map[scanKey]FileKind, homeTargets []HomeTarget) error {
	source, err := scanSource(ctx, &s.plan, homeTargets)
	if err != nil {
		return err
	}
	protected := protectedNames(&s.plan)
	for _, key := range sortedScanKeys(source) {
		entry := source[key]
		if link, ok := entry.kind.(FileKindSymlink); ok && s.plan.shared {
			entry.kind, err = s.plan.relocateLink(key, link, source, destination)
			if err != nil {
				return err
			}
		}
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
			outcome, err := s.putRegular(ctx, key.V0, key.V1, entry.kind, origin.value, nil)
			if err != nil {
				return err
			}
			// Still changing while read: B holds a valid copy of some
			// moment, but it is not recorded as current, so the next
			// scan sends the file again.
			if _, required := s.plan.RequiredFiles[key]; required && outcome == putOutcomeVanished {
				return fmt.Errorf("required migration file disappeared: %s", origin.value)
			}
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
			outcome, err := s.putRegular(ctx, key.V0, key.V1, entry.kind, taken.file.Name(), nil)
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
		_, isProtected := protected[key]
		_, isParent := parents[key]
		if !inSource && !isProtected && !isParent {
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
func (s *Sender[R, W]) putRegular(ctx context.Context, scope TransferScope, relPath string, kind FileKind, path string, limit *uint64) (putOutcome, error) {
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
	hasher := sha256.New()
	buffer := make([]byte, BlockBytes)
	var bytesSent uint64
	for {
		// A fixed boundary: a file that another process keeps appending to
		// is sent only up to the length that was announced.
		want := uint64(len(buffer))
		if limit != nil {
			remaining := uint64(0)
			if *limit > bytesSent {
				remaining = *limit - bytesSent
			}
			want = min(want, remaining)
		}
		if want == 0 {
			break
		}
		filled, err := readFull(ctx, file, buffer[:want])
		if err != nil {
			return 0, err
		}
		if filled == 0 {
			break
		}
		bytesSent += uint64(filled)
		hasher.Write(buffer[:filled])
		payload, err := Compress(buffer[:filled])
		if err != nil {
			return 0, err
		}
		if err := s.link.send(ctx, RequestPutFileChunk{RawLen: uint32(filled)}, payload); err != nil {
			return 0, err
		}
	}
	if err := s.link.send(ctx, RequestPutFileEnd{SHA256: Hex(hasher.Sum(nil))}, nil); err != nil {
		return 0, err
	}
	if err := s.link.operationSent(ctx); err != nil {
		return 0, err
	}
	if announced == nil || *announced == bytesSent {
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

// Staged names the file sync must leave to the database transfer.
func protectedNames(plan *SenderPlan) map[scanKey]struct{} {
	names := map[scanKey]struct{}{
		{V0: TransferScopeData, V1: mainDb}:  {},
		{V0: TransferScopeData, V1: mainWal}: {},
	}
	if plan.MigrateSessionwiki {
		names[scanKey{V0: TransferScopeSessionWiki, V1: wikiDb}] = struct{}{}
		names[scanKey{V0: TransferScopeSessionWiki, V1: wikiWal}] = struct{}{}
	}
	return names
}

// Staged WAL and shared-memory files of the databases, removed before pinning.
func databaseSideFiles(plan *SenderPlan) []scanKey {
	names := []scanKey{
		{V0: TransferScopeData, V1: mainWal},
		{V0: TransferScopeData, V1: mainShm},
	}
	if plan.MigrateSessionwiki {
		names = append(names,
			scanKey{V0: TransferScopeSessionWiki, V1: wikiWal},
			scanKey{V0: TransferScopeSessionWiki, V1: wikiShm})
	}
	return names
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
	layout := plan.migrationSourceLayout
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
		err := layout.visit(func(scope TransferScope, name string) error {
			return layout.scanLayoutVisit(name, scope, out)
		})
		if err != nil {
			return scanned{err: err}
		}
		for key := range layout.RequiredFiles {
			if _, regular := out[key].kind.(FileKindRegular); regular {
				continue
			}
			// On a case-insensitive source the configured spelling can differ
			// from the name returned by ReadDir.
			path := core.PathPush(layout.root(key.V0), key.V1)
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() || !layout.includes(key.V0, key.V1) {
				return scanned{err: fmt.Errorf("required migration file missing or not regular: %s", path)}
			}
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

func (l migrationSourceLayout) scanLayoutVisit(relative string, scope TransferScope, out map[scanKey]sourceEntry) error {
	if !l.includes(scope, relative) {
		return nil
	}
	absolute := core.PathPush(l.root(scope), relative)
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
		if _, required := l.RequiredFiles[key]; required {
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
		children, err := readDirectory(absolute)
		if err != nil {
			return err
		}
		before := len(out)
		for _, child := range children {
			if err := l.scanLayoutVisit(core.PathPush(relative, child.Name()), scope, out); err != nil {
				return err
			}
		}
		// Omit `ec2/` when every child inside it was host-local metadata (such as
		// `.owner` / `.owner.lock`), matching preflight inventory so a destination
		// with an existing `ec2/` does not collide on an empty directory.
		if scope == TransferScopeConfig && core.PathEqual(relative, "ec2") && len(children) > 0 && len(out) == before {
			return nil
		}
		out[key] = sourceEntry{kind: FileKindDirectory{Mode: unixMode(metadata, 0o755)}, origin: originNothing{}}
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
