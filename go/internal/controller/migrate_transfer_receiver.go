// Port of mj-controller/src/migrate/transfer/receiver.rs.

// The destination side of `mj migrate`: stage incoming files, then publish
// them under B's locks with one commit in the store as the activation.

package controller

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Where publication can be made to fail, for crash-recovery tests. A failure
// returned from the hook leaves the staged and published files exactly as a
// crash at that point would.
type PublicationStep int

const (
	// Everything is staged, and the destination has nothing of it yet.
	PublicationStepBeforeStoreLoad PublicationStep = iota
	// The whole store is loaded, still fenced, and nothing else is published.
	PublicationStepBeforeDependencies
	// Everything is published; the store is still fenced.
	PublicationStepBeforeActivation
)

// String is the variant name Rust's derived Debug prints.
func (s PublicationStep) String() string { //l10n:ignore debug form for logs and test failures
	switch s {
	case PublicationStepBeforeStoreLoad:
		return "BeforeStoreLoad"
	case PublicationStepBeforeDependencies:
		return "BeforeDependencies"
	case PublicationStepBeforeActivation:
		return "BeforeActivation"
	}
	return fmt.Sprintf("PublicationStep(%d)", int(s))
}

type PublicationHook = func(PublicationStep) error

type StartDaemon = func() error

type ReceiverConfig struct {
	DataDir   string
	ConfigDir string
	HomeDir   string
	// Start B's daemon while the start lock is still held.
	StartDaemon StartDaemon
	Hook        PublicationHook
	// Progress, which may be nil, hears what takes long.
	Progress func(l10n.Message)
}

var forbiddenDataNames = []string{"controller.lock", "daemon-start.lock", ".mj-migrate-stage"}

// The files of an earlier release's store, which an interrupted migration of
// that release may have staged.
var earlierStoreNames = []string{"mj.sqlite3", "mj.sqlite3-wal", "mj.sqlite3-shm"}

const publicationFile = "publication.json"

// The prefix of a file being received, before it is renamed into place.
const putTemporaryPrefix = ".mj-put-"

// The device and inode of a path this publication created. A path that now
// names a different inode was replaced by someone else.
//
// Rust derives: Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize
type fileIdentity struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

func (f *fileIdentity) UnmarshalJSON(data []byte) error {
	type plain fileIdentity
	return core.SerdeDecodeStruct(data, (*plain)(f), false)
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize, Deserialize
type ownedEntry struct {
	Path     string        `json:"path"`
	Identity *fileIdentity `json:"identity"` // serde(default)
}

func (o *ownedEntry) UnmarshalJSON(data []byte) error {
	type plain ownedEntry
	return core.SerdeDecodeStruct(data, (*plain)(o), false)
}

// What this publication has proven it created on the destination. A
// rolled-back attempt removes exactly these entries, and only while each
// still is the inode that was created, so a file or directory that was already
// there, or that replaced ours, is never deleted. An entry is recorded right
// after its atomic creation, never before.
//
// Rust derives: Debug, Serialize, Deserialize
type publicationRecord struct {
	ExpectedFence store.StoreFenceRecord `json:"expected_fence"`
	// Entries created under the home directory, relative to it.
	OwnedHomeTargets []ownedEntry `json:"owned_home_targets" serde:"default"` // serde(default)
	// Top-level entries created in the data directory.
	OwnedDataEntries []ownedEntry `json:"owned_data_entries" serde:"default"` // serde(default)
	// Top-level entries created in the configuration directory.
	OwnedConfigEntries []ownedEntry `json:"owned_config_entries" serde:"default"` // serde(default)
	// Set once the whole store is in the destination's database. It is fenced
	// there, so one found without a fence was activated by this publication.
	StoreLoaded bool `json:"store_loaded" serde:"default"` // serde(default)
}

func (p *publicationRecord) UnmarshalJSON(data []byte) error {
	type plain publicationRecord
	return core.SerdeDecodeStruct(data, (*plain)(p), false)
}

type owned int

const (
	ownedHome owned = iota
	ownedData
	ownedConfig
)

func (p *publicationRecord) list(which owned) *[]ownedEntry {
	switch which {
	case ownedHome:
		return &p.OwnedHomeTargets
	case ownedData:
		return &p.OwnedDataEntries
	default:
		return &p.OwnedConfigEntries
	}
}

func (p *publicationRecord) owns(which owned, name string) bool {
	return slices.ContainsFunc(*p.list(which), func(entry ownedEntry) bool {
		return core.HostPathEqual(entry.Path, name)
	})
}

// optionalIdentityEqual is `Option<FileIdentity>` equality.
func optionalIdentityEqual(a *fileIdentity, b *fileIdentity) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// identityOfMetadata is `metadata.as_ref().and_then(FileIdentity::of)`.
func identityOfMetadata(metadata os.FileInfo) *fileIdentity {
	if metadata == nil {
		return nil
	}
	identity, ok := fileIdentityOf(metadata)
	if !ok {
		return nil
	}
	return &identity
}

// Refuse a path that no longer is what this publication created.
func verifyOwned(dst string, entry *ownedEntry, found os.FileInfo) error {
	if entry.Identity != nil {
		if actual, ok := fileIdentityOf(found); ok && actual != *entry.Identity {
			return fmt.Errorf("destination path %s was replaced externally since the interrupted migration; clean it manually or choose --dest-instance", dst)
		}
	}
	return nil
}

// Install one entry. One this publication already created is finished
// (merged into if a directory), after checking it is still the one created.
// Anything else must not exist: it is created atomically and recorded as
// ours, with its identity, before more is placed.
func installEntry(stage *stage, record *publicationRecord, which owned, name string, src string, dst string, mode publishMode) error {
	position := slices.IndexFunc(*record.list(which), func(entry ownedEntry) bool {
		return core.HostPathEqual(entry.Path, name)
	})
	if position >= 0 {
		entry := (*record.list(which))[position]
		found, err := symlinkMetadataOpt(dst)
		if err != nil {
			return err
		}
		if found != nil {
			if err := verifyOwned(dst, &entry, found); err != nil {
				return err
			}
			if found.IsDir() {
				return publishEntry(src, dst, mode)
			}
			// A file or link is complete when it is recorded; only the
			// staged source of a move can be left over.
			if mode == publishModeMove {
				if err := removePath(src); err != nil {
					return err
				}
			}
			return nil
		}
		// Removed since; install it afresh under a new identity.
		list := record.list(which)
		*list = slices.Delete(*list, position, position+1)
	}
	return publishEntryNoReplace(src, dst, mode, func() error {
		found, err := symlinkMetadataOpt(dst)
		if err != nil {
			return err
		}
		list := record.list(which)
		*list = append(*list, ownedEntry{Path: name, Identity: identityOfMetadata(found)})
		return stage.writePublication(record)
	})
}

// The top-level names of `raw` that publication moves or copies on.
func publishableNames(raw string, skip func(string) bool) ([]string, error) {
	entries, err := os.ReadDir(raw)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, entry := range entries {
		if !skip(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func skippedDataName(name string) bool {
	return slices.Contains(earlierStoreNames, name) || slices.Contains(forbiddenDataNames, name)
}

func skippedConfigName(name string) bool {
	if name == "config.toml" {
		return true
	}
	classification := core.ClassifyConfigEntry(name)
	return classification.Kind == core.ClassificationKnown && classification.Action == core.MigrateActionSkip
}

func singleNormalName(path string) error {
	if err := ValidateRelativePath(path); err != nil {
		return err
	}
	if len(core.PathComponentTexts(path)) != 1 {
		return fmt.Errorf("recorded entry is not a single name: %s", path)
	}
	return nil
}

// A source directory whose mode lacks owner access, and so could not be filled.
//
// Rust derives: Debug, Serialize, Deserialize
type directoryMode struct {
	Scope   TransferScope `json:"scope"`
	RelPath string        `json:"rel_path"`
	Mode    uint32        `json:"mode"`
}

func (d *directoryMode) UnmarshalJSON(data []byte) error {
	type plain directoryMode
	return core.SerdeDecodeStruct(data, (*plain)(d), false)
}

type stage struct {
	root string
}

// Every scope, in the order the scopes are declared.
var allTransferScopes = []TransferScope{TransferScopeData, TransferScopeConfig, TransferScopeStore, TransferScopeHome}

// writeStageFile is `NamedTempFile::new_in(root)`, `write_all`, `sync_all`
// and `persist(destination)`: the file appears at `destination` whole, and a
// failure leaves no temporary behind.
func writeStageFile(root string, destination string, contents []byte, persist string) error {
	file, err := os.CreateTemp(root, ".tmp")
	if err != nil {
		return err
	}
	discard := func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}
	if _, err := file.Write(contents); err != nil {
		discard()
		return err
	}
	if err := file.Sync(); err != nil {
		discard()
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(file.Name())
		return err
	}
	if err := os.Rename(file.Name(), destination); err != nil {
		_ = os.Remove(file.Name())
		return fmt.Errorf("%s: %w", persist, err)
	}
	return nil
}

// Rust: `Stage::new`.
func newStage(dataDir string) stage {
	return stage{root: core.DataLayoutAt(dataDir).MigrateStage()}
}

func (s *stage) raw(scope TransferScope) string {
	var name string
	switch scope {
	case TransferScopeData:
		name = "data"
	case TransferScopeConfig:
		name = "config"
	case TransferScopeStore:
		name = "store"
	case TransferScopeHome:
		name = "home"
	}
	return filepath.Join(s.root, "raw", name)
}

func (s *stage) rewritten() string {
	return filepath.Join(s.root, "rewritten")
}

// storeCopy is the copy of the store, when it has arrived.
func (s *stage) storeCopy() string {
	return filepath.Join(s.raw(TransferScopeStore), storeCopyName)
}

func (s *stage) publication() string {
	return filepath.Join(s.root, publicationFile)
}

func (s *stage) stageIDFile() string {
	return filepath.Join(s.root, "stage-id")
}

func (s *stage) readStageID() (string, bool, error) {
	id, err := os.ReadFile(s.stageIDFile())
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read migration stage identity: %w", err)
	}
	return strings.TrimSpace(string(id)), true, nil
}

func (s *stage) ensureStageID() (string, error) {
	id, ok, err := s.readStageID()
	if err != nil {
		return "", err
	}
	if ok && id != "" {
		return id, nil
	}
	id, err = core.NewSessionID()
	if err != nil {
		return "", err
	}
	if err := writeStageFile(s.root, s.stageIDFile(), []byte(id), "persist migration stage identity"); err != nil {
		return "", err
	}
	if err := syncDirectory(s.root); err != nil {
		return "", err
	}
	return id, nil
}

func (s *stage) create() error {
	if err := core.CreateOwnerOnlyDirectory(s.rewritten()); err != nil {
		return err
	}
	for _, scope := range allTransferScopes {
		if err := core.CreateOwnerOnlyDirectory(s.raw(scope)); err != nil {
			return err
		}
	}
	_, err := s.ensureStageID()
	return err
}

func (s *stage) dirModesFile() string {
	return filepath.Join(s.root, "dir-modes.json")
}

func (s *stage) readDirectoryModes() ([]directoryMode, error) {
	bytesRead, err := os.ReadFile(s.dirModesFile())
	if errors.Is(err, fs.ErrNotExist) {
		return []directoryMode{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read dir-modes.json: %w", err)
	}
	var modes []directoryMode
	if err := decodeStageJSON(bytesRead, &modes); err != nil {
		return nil, fmt.Errorf("parse dir-modes.json: %w", err)
	}
	if modes == nil {
		return nil, errors.New("parse dir-modes.json: invalid type: null, expected a sequence")
	}
	return modes, nil
}

// decodeStageJSON is `serde_json::from_slice` into a type whose elements
// decode as serde does.
func decodeStageJSON(data []byte, target any) error {
	if err := core.SerdeJSONValueError(data); err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

// Remember the mode a source directory really has when it is not owner
// read-write-search, so publication can restore it after filling the directory.
func (s *stage) recordDirectoryMode(scope TransferScope, relPath string, mode uint32) error {
	modes, err := s.readDirectoryModes()
	if err != nil {
		return err
	}
	before := len(modes)
	modes = slices.DeleteFunc(modes, func(entry directoryMode) bool {
		return entry.Scope == scope && core.HostPathEqual(entry.RelPath, relPath)
	})
	restricted := mode&0o700 != 0o700
	if !restricted && len(modes) == before {
		return nil
	}
	if restricted {
		modes = append(modes, directoryMode{Scope: scope, RelPath: relPath, Mode: mode})
	}
	return s.writeDirectoryModes(modes)
}

func (s *stage) writeDirectoryModes(modes []directoryMode) error {
	encoded, err := core.SerdeJSON(modes)
	if err != nil {
		return err
	}
	return writeStageFile(s.root, s.dirModesFile(), encoded, "persist dir-modes.json")
}

// Forget recorded modes at or under a path that was removed or replaced,
// so a stale entry can never be applied to whatever is there later.
func (s *stage) pruneDirectoryModes(scope TransferScope, relPath string) error {
	modes, err := s.readDirectoryModes()
	if err != nil {
		return err
	}
	before := len(modes)
	modes = slices.DeleteFunc(modes, func(entry directoryMode) bool {
		return entry.Scope == scope && core.PathStartsWith(entry.RelPath, relPath)
	})
	if len(modes) == before {
		return nil
	}
	return s.writeDirectoryModes(modes)
}

func (s *stage) readPublication() (publicationRecord, bool, error) {
	bytesRead, err := os.ReadFile(s.publication())
	if errors.Is(err, fs.ErrNotExist) {
		return publicationRecord{}, false, nil
	}
	if err != nil {
		return publicationRecord{}, false, fmt.Errorf("read publication.json: %w", err)
	}
	var record publicationRecord
	if err := decodeStageJSON(bytesRead, &record); err != nil {
		return publicationRecord{}, false, fmt.Errorf("parse publication.json: %w", err)
	}
	return record, true, nil
}

// Durable before any publication step, so a restart can tell its own
// earlier work from files that were already on the destination.
func (s *stage) writePublication(record *publicationRecord) error {
	encoded, err := core.SerdeJSONPretty(record)
	if err != nil {
		return err
	}
	if err := writeStageFile(s.root, s.publication(), encoded, "persist publication.json"); err != nil {
		return err
	}
	return syncDirectory(s.root)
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

// discard closes and removes the temporary, as dropping a `NamedTempFile` does.
func (p *putState) discard() {
	_ = p.temporary.Close()
	_ = os.Remove(p.temporary.Name())
}

type receiver struct {
	config *ReceiverConfig
	stage  stage
	// Set by `Hello`; `None` until then, `Some(Err)` when the destination refuses.
	ready *async.Result[struct{}]
	put   *putState
	// Held from the first staging request until publication has removed the
	// staging directory: one receiver at a time owns a destination's staging.
	stageLock *core.FileLock
}

// dropFileLock releases a held lock and closes the file under it, as
// dropping a Rust `FileLock` does. The lock must still be held.
func dropFileLock(lock *core.FileLock) {
	file := lock.File()
	lock.Drop()
	_ = file.Close()
}

// finish is what dropping the receiver does: the staging lock is released, a
// file still being received is removed.
func (r *receiver) finish() {
	if r.stageLock != nil {
		dropFileLock(r.stageLock)
		r.stageLock = nil
	}
	if r.put != nil {
		r.put.discard()
		r.put = nil
	}
}

type reply = []struct {
	V0 Response
	V1 []byte
}

// Serve one migration stream until `Done` or the sender disconnects.
func RunReceiver(ctx context.Context, config ReceiverConfig, reader io.Reader, writer io.Writer) error {
	if err := core.EnsureMayControlStore(config.DataDir, "receive a Mjolnir migration"); err != nil {
		return err
	}
	bufferedReader := bufio.NewReaderSize(reader, 256*1024)
	bufferedWriter := bufio.NewWriter(writer)
	receiver := receiver{
		config: &config,
		stage:  newStage(config.DataDir),
	}
	defer receiver.finish()
	for {
		request, payload, found, err := ReadFrame[Request](ctx, bufferedReader)
		if err != nil {
			return err
		}
		if !found {
			slog.Info("migration sender disconnected")
			return nil
		}
		_, done := request.(RequestDone)
		replies, err := receiver.handle(ctx, request, payload)
		if err != nil {
			message := err.Error()
			// The sender may already be gone; the error is returned either way.
			if WriteFrame(ctx, bufferedWriter, ResponseError{Message: message}, nil) == nil {
				_ = bufferedWriter.Flush()
			}
			return err
		}
		for _, answer := range replies {
			if err := WriteFrame(ctx, bufferedWriter, answer.V0, answer.V1); err != nil {
				return err
			}
		}
		if err := bufferedWriter.Flush(); err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

func ack() reply {
	return reply{{V0: ResponseAck{}, V1: nil}}
}

// checkedAdd is `u64::checked_add`.
func checkedAdd(a uint64, b uint64) (uint64, bool) {
	sum := a + b
	return sum, sum >= a
}

// Size of regular files only, without following symlinks.
func stagedFileBytes(path string) (uint64, error) {
	metadata, err := symlinkMetadataOpt(path)
	if err != nil {
		return 0, err
	}
	if metadata == nil {
		return 0, nil
	}
	if metadata.Mode().IsRegular() {
		return uint64(metadata.Size()), nil
	}
	if !metadata.IsDir() {
		return 0, nil
	}
	entries, err := os.ReadDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	var total uint64
	for _, entry := range entries {
		size, err := stagedFileBytes(filepath.Join(path, entry.Name()))
		if err != nil {
			return 0, err
		}
		next, ok := checkedAdd(total, size)
		if !ok {
			return 0, errors.New("staged file sizes exceed u64")
		}
		total = next
	}
	return total, nil
}

func stagedSizes(stage *stage) (dataBytes uint64, configBytes uint64, err error) {
	root, err := symlinkMetadataOpt(stage.root)
	if err != nil {
		return 0, 0, err
	}
	if root == nil || !root.IsDir() {
		return 0, 0, nil
	}
	raw, err := symlinkMetadataOpt(filepath.Join(stage.root, "raw"))
	if err != nil {
		return 0, 0, err
	}
	rawIsDir := raw != nil && raw.IsDir()
	size := func(scope TransferScope) (uint64, error) {
		if rawIsDir {
			return stagedFileBytes(stage.raw(scope))
		}
		return 0, nil
	}
	rewritten, err := stagedFileBytes(stage.rewritten())
	if err != nil {
		return 0, 0, err
	}
	dataSize, err := size(TransferScopeData)
	if err != nil {
		return 0, 0, err
	}
	homeSize, err := size(TransferScopeHome)
	if err != nil {
		return 0, 0, err
	}
	storeSize, err := size(TransferScopeStore)
	if err != nil {
		return 0, 0, err
	}
	data := uint64(0)
	for _, part := range []uint64{dataSize, homeSize, storeSize, rewritten} {
		sum, ok := checkedAdd(data, part)
		if !ok {
			return 0, 0, errors.New("staged data sizes exceed u64")
		}
		data = sum
	}
	configBytes, err = size(TransferScopeConfig)
	return data, configBytes, err
}

func (r *receiver) requireReady() error {
	switch {
	case r.ready == nil:
		return errors.New("the sender must say Hello first")
	case r.ready.Err != nil:
		return r.ready.Err
	}
	return nil
}

func (r *receiver) handle(ctx context.Context, request Request, payload []byte) (reply, error) {
	switch request := request.(type) {
	case RequestHello:
		return r.hello(ctx, request.Value)
	case RequestProbePaths:
		existsMap := map[string]bool{}
		publication, hasPublication, err := r.stage.readPublication()
		if err != nil {
			return nil, err
		}
		for _, path := range request.Paths {
			if !filepath.IsAbs(path) {
				return nil, fmt.Errorf("probe path must be absolute: %s", path)
			}
			metadata, err := symlinkMetadataOpt(path)
			if err != nil {
				return nil, err
			}
			owned := hasPublication && r.pathIsOwned(&publication, path, metadata)
			existsMap[path] = metadata != nil && !owned
		}
		return reply{{V0: ResponseProbePathsAck{Exists: existsMap}, V1: nil}}, nil
	case RequestProbeSsh:
		probe := request.Value
		joined, err := core.SpawnBlockingIn(ctx, func() ProbeSshAck {
			return probeSSH(&probe)
		}).Join(ctx)
		if err != nil {
			return nil, fmt.Errorf("join SSH probe: %w", err)
		}
		return reply{{V0: ResponseProbeSshAck{Value: joined}, V1: nil}}, nil
	case RequestStageManifest:
		if err := r.ensureStagingLocked(); err != nil {
			return nil, err
		}
		// While the source still runs.
		if err := store.PrepareMigratedStore(ctx, r.location(), r.config.Progress); err != nil {
			return nil, fmt.Errorf("prepare the destination's database: %w", err)
		}
		stage := r.stage
		type scanned struct {
			reply reply
			err   error
		}
		joined, err := core.SpawnBlockingIn(ctx, func() scanned {
			manifest, err := stageManifest(&stage, request.Files, request.HashFiles)
			return scanned{reply: manifest, err: err}
		}).Join(ctx)
		if err != nil {
			return nil, fmt.Errorf("join manifest scan: %w", err)
		}
		return joined.reply, joined.err
	case RequestPutFileStart:
		if err := r.ensureStagingLocked(); err != nil {
			return nil, err
		}
		return r.putStart(request.Scope, request.RelPath, request.Kind)
	case RequestPutFileChunk:
		state := r.put
		if state == nil {
			return nil, errors.New("PutFileChunk without PutFileStart")
		}
		raw, err := Decompress(payload, request.RawLen)
		if err != nil {
			return nil, err
		}
		state.hasher.Write(raw)
		if _, err := state.temporary.Write(raw); err != nil {
			return nil, err
		}
		return reply{}, nil
	case RequestPutFileEnd:
		return r.putEnd(request.SHA256)
	case RequestRemoveFile:
		if err := r.ensureStagingLocked(); err != nil {
			return nil, err
		}
		if err := validateScopePath(request.Scope, request.RelPath, false); err != nil {
			return nil, err
		}
		path, found, err := resolveInScope(r.stage.raw(request.Scope), request.RelPath, false)
		if err != nil {
			return nil, err
		}
		if found {
			if err := removePath(path); err != nil {
				return nil, err
			}
		}
		if err := r.stage.pruneDirectoryModes(request.Scope, request.RelPath); err != nil {
			return nil, err
		}
		return ack(), nil
	case RequestCommitPublication:
		if err := r.ensureStagingLocked(); err != nil {
			return nil, err
		}
		if r.put != nil {
			return nil, errors.New("a transfer is still open")
		}
		commitAck, err := r.commit(ctx, *request.Value)
		if err != nil {
			return nil, err
		}
		return reply{{V0: ResponseCommitPublicationAck{Value: commitAck}, V1: nil}}, nil
	case RequestDone:
		return reply{{V0: ResponseDoneAck{}, V1: nil}}, nil
	}
	return nil, fmt.Errorf("unhandled request %T", request)
}

// location is the destination store's (store.DatabasePath).
func (r *receiver) location() string { return core.DataLayoutAt(r.config.DataDir).Database() }

// pathIsOwned is whether a probed path is something this publication created
// on the destination, so a retry does not count it as already there.
func (r *receiver) pathIsOwned(record *publicationRecord, path string, metadata os.FileInfo) bool {
	if record.StoreLoaded && core.HostPathEqual(path, core.DataLayoutAt(r.config.DataDir).StoreRecord()) {
		// The activation wrote it. Until then the store is fenced, so nobody
		// else could.
		return true
	}
	identity := identityOfMetadata(metadata)
	for _, root := range []struct {
		directory string
		entries   []ownedEntry
	}{
		{r.config.HomeDir, record.OwnedHomeTargets},
		{r.config.DataDir, record.OwnedDataEntries},
		{r.config.ConfigDir, record.OwnedConfigEntries},
	} {
		for index := range root.entries {
			entry := &root.entries[index]
			if core.HostPathEqual(core.PathPush(root.directory, entry.Path), path) &&
				identity != nil &&
				optionalIdentityEqual(identity, entry.Identity) &&
				metadata != nil &&
				verifyOwned(path, entry, metadata) == nil {
				return true
			}
		}
	}
	return false
}

// Take the staging lock, create the staging directories, and check the
// destination again under the lock. Called by every request that stages
// or publishes, so a second receiver for the same destination fails here.
func (r *receiver) ensureStagingLocked() error {
	if err := r.requireReady(); err != nil {
		return err
	}
	if r.stageLock != nil {
		return nil
	}
	lockPath := filepath.Join(r.stage.root, "receiver.lock")
	attempts := 0
	var lock *core.FileLock
	for lock == nil {
		attempts++
		if err := core.CreateOwnerOnlyDirectory(r.config.DataDir); err != nil {
			return err
		}
		if err := core.CreateOwnerOnlyDirectory(r.stage.root); err != nil {
			return err
		}
		file, err := openLockFile(lockPath)
		if err != nil {
			return err
		}
		locked, err := core.TryLockFile(file, false)
		if err != nil {
			_ = file.Close()
			return fmt.Errorf("lock %s: %w", lockPath, err)
		}
		if !locked {
			_ = file.Close()
			return errors.New("another migration to this destination is already in progress")
		}
		// A finishing receiver removes the staging directory, lock file
		// included; a lock on a file that is no longer there excludes nobody.
		current, err := lockFileIsCurrent(file, lockPath)
		if err != nil {
			_ = file.Close()
			return err
		}
		if current {
			lock = core.NewFileLock(file)
			break
		}
		_ = file.Close()
		if attempts >= 2 {
			return errors.New("the staging directory kept disappearing while it was locked")
		}
	}
	if err := r.prepareLockedStage(); err != nil {
		dropFileLock(lock)
		return err
	}
	r.stageLock = lock
	return nil
}

// prepareLockedStage is what a receiver does under the staging lock before it
// stages anything.
func (r *receiver) prepareLockedStage() error {
	if err := r.stage.create(); err != nil {
		return err
	}
	// A receiver killed mid-PutFile leaves a temporary behind. Holding the
	// lock, nothing of this session has started, so every one is orphaned.
	for _, scope := range allTransferScopes {
		if err := removeOrphanedPutFiles(r.stage.raw(scope)); err != nil {
			return err
		}
	}
	status, err := destinationStatus(r.config, &r.stage)
	if err != nil {
		return err
	}
	switch status.(type) {
	case DestinationStatusEmpty, DestinationStatusResumablePublication:
		return nil
	default:
		return errors.New("the destination changed while it was being staged; it now holds a store or a container daemon")
	}
}

func (r *receiver) hello(ctx context.Context, hello Hello) (reply, error) {
	config := r.config
	stage := r.stage
	type inspected struct {
		status  DestinationStatus
		staged  [2]uint64
		stageID *string
		err     error
	}
	joined, joinErr := core.SpawnBlockingIn(ctx, func() inspected {
		status, err := destinationStatus(config, &stage)
		if err != nil {
			return inspected{err: err}
		}
		data, configBytes, err := stagedSizes(&stage)
		if err != nil {
			return inspected{err: err}
		}
		id, hasID, err := stage.readStageID()
		if err != nil {
			return inspected{err: err}
		}
		var stageID *string
		if hasID {
			stageID = &id
		}
		return inspected{status: status, staged: [2]uint64{data, configBytes}, stageID: stageID}
	}).Join(ctx)
	if joinErr != nil {
		return nil, fmt.Errorf("join destination inspection: %w", joinErr)
	}
	if joined.err != nil {
		return nil, joined.err
	}
	status := joined.status
	var refusal *string
	switch status.(type) {
	case DestinationStatusEmpty, DestinationStatusResumablePublication:
	case DestinationStatusExistingStore:
		text := "the destination already has sessions or a config.toml; clean it manually or migrate into another instance with --dest-instance"
		refusal = &text
	case DestinationStatusContainerDaemon:
		text := "the destination runs a container-hosted daemon, which migration does not support"
		refusal = &text
	}
	if refusal == nil &&
		(hello.ProtocolVersion != ProtocolVersion ||
			hello.SchemaVersion != store.StoreSchemaVersion() ||
			hello.OSFamily != "unix") {
		text := fmt.Sprintf("the source (protocol %d, schema %d, %s) does not match this destination (protocol %d, schema %d, unix); run the same Mjolnir version on both",
			hello.ProtocolVersion, hello.SchemaVersion, hello.OSFamily, ProtocolVersion, store.StoreSchemaVersion())
		refusal = &text
	}
	// Nothing is created here: Hello, probes and dry runs leave no staging.
	optionalBytes := func(path string) *uint64 {
		bytesFree, ok := availableBytes(path)
		if !ok {
			return nil
		}
		return &bytesFree
	}
	helloAck := &HelloAck{
		StageID:              joined.stageID,
		MjVersion:            core.PackageVersion,
		SchemaVersion:        store.StoreSchemaVersion(),
		ProtocolVersion:      ProtocolVersion,
		OSFamily:             "unix",
		HomeDir:              config.HomeDir,
		DataDir:              config.DataDir,
		ConfigDir:            config.ConfigDir,
		DestinationStatus:    status,
		SessionwikiStatus:    SessionWikiStatusAbsent,
		AvailableBytesData:   optionalBytes(config.DataDir),
		AvailableBytesConfig: optionalBytes(config.ConfigDir),
		StagedBytesData:      joined.staged[0],
		StagedBytesConfig:    joined.staged[1],
	}
	if refusal == nil {
		r.ready = &async.Result[struct{}]{}
	} else {
		r.ready = &async.Result[struct{}]{Err: errors.New(*refusal)}
	}
	return reply{{V0: ResponseHelloAck{Value: helloAck}, V1: nil}}, nil
}

func (r *receiver) putStart(scope TransferScope, relPath string, kind FileKind) (reply, error) {
	if r.put != nil {
		return nil, errors.New("the previous PutFile did not end")
	}
	if err := validateScopePath(scope, relPath, true); err != nil {
		return nil, err
	}
	destination, found, err := resolveInScope(r.stage.raw(scope), relPath, true)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("cannot create the destination path")
	}
	switch kind := kind.(type) {
	case FileKindDirectory:
		existing, err := symlinkMetadataOpt(destination)
		if err != nil {
			return nil, err
		}
		switch {
		case existing != nil && existing.IsDir():
		case existing != nil:
			if err := removePath(destination); err != nil {
				return nil, err
			}
			if err := os.Mkdir(destination, 0o777); err != nil {
				return nil, err
			}
		default:
			if err := os.Mkdir(destination, 0o777); err != nil {
				return nil, err
			}
		}
		// Staged directories stay owner-writable so their children can
		// be placed; the source's mode is applied when publishing.
		if err := setUnixMode(destination, kind.Mode|0o700); err != nil {
			return nil, err
		}
		if err := r.stage.recordDirectoryMode(scope, relPath, kind.Mode); err != nil {
			return nil, err
		}
		return ack(), nil
	case FileKindSymlink:
		if err := removePath(destination); err != nil {
			return nil, err
		}
		if err := r.stage.pruneDirectoryModes(scope, relPath); err != nil {
			return nil, err
		}
		if runtime.GOOS == "windows" {
			return nil, fmt.Errorf("cannot create symlink %s on this platform", kind.Target)
		}
		if err := os.Symlink(kind.Target, destination); err != nil {
			return nil, fmt.Errorf("create symlink %s: %w", destination, err)
		}
		return ack(), nil
	case FileKindRegular:
		directory, ok := core.HostPathParent(destination)
		if !ok {
			return nil, errors.New("file has no parent")
		}
		temporary, err := os.CreateTemp(directory, putTemporaryPrefix+"*")
		if err != nil {
			return nil, err
		}
		r.put = &putState{
			scope:       scope,
			relPath:     relPath,
			temporary:   temporary,
			destination: destination,
			hasher:      sha256.New(),
			mode:        kind.Mode,
			mtimeNs:     kind.MtimeNs,
		}
		return reply{}, nil
	}
	return nil, fmt.Errorf("unhandled file kind %T", kind)
}

func (r *receiver) putEnd(sha256Arg string) (reply, error) {
	state := r.put
	if state == nil {
		return nil, errors.New("PutFileEnd without PutFileStart")
	}
	r.put = nil
	placed := false
	defer func() {
		if !placed {
			state.discard()
		}
	}()
	if Hex(state.hasher.Sum(nil)) != sha256Arg {
		return nil, fmt.Errorf("%s failed its SHA-256 check", state.destination)
	}
	if err := setUnixMode(state.temporary.Name(), state.mode); err != nil {
		return nil, err
	}
	if state.mtimeNs > 0 {
		modified := time.Unix(0, state.mtimeNs)
		// A zero access time leaves it as it is: only the modification time is set.
		if err := os.Chtimes(state.temporary.Name(), time.Time{}, modified); err != nil {
			return nil, err
		}
	}
	if err := state.temporary.Sync(); err != nil {
		return nil, err
	}
	existing, err := symlinkMetadataOpt(state.destination)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.IsDir() {
		if err := removePath(state.destination); err != nil {
			return nil, err
		}
	}
	if err := state.temporary.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(state.temporary.Name(), state.destination); err != nil {
		return nil, fmt.Errorf("place %s: %w", state.destination, err)
	}
	placed = true
	if err := r.stage.pruneDirectoryModes(state.scope, state.relPath); err != nil {
		return nil, err
	}
	return ack(), nil
}

// Which relative paths each scope accepts. The destination's locks and the
// files of its own store are never written.
func validateScopePath(scope TransferScope, relPath string, writing bool) error {
	if err := ValidateRelativePath(relPath); err != nil {
		return err
	}
	first := ""
	if components := core.PathComponentTexts(relPath); len(components) > 0 {
		first = components[0].Text
	}
	switch scope {
	case TransferScopeData:
		if slices.Contains(forbiddenDataNames, first) || writing && skipsOwnStore(first) {
			return fmt.Errorf("%s cannot be transferred into the data directory", first)
		}
	case TransferScopeStore:
		if relPath != storeCopyName {
			return fmt.Errorf("only the copy of the store is transferred there: %s", relPath)
		}
	case TransferScopeConfig, TransferScopeHome:
	}
	return nil
}

// skipsOwnStore is whether a data directory's entry is one that says which
// store the directory has.
func skipsOwnStore(name string) bool {
	layout := core.DataLayoutAt("")
	return name == filepath.Base(layout.StoreRecord()) || name == filepath.Base(layout.Postgres()) ||
		slices.Contains(earlierStoreNames, name)
}

func destinationStatus(config *ReceiverConfig, stage *stage) (DestinationStatus, error) {
	data := core.DataLayoutAt(config.DataDir)
	container, err := fsopsExists(data.DaemonContainer())
	if err != nil {
		return nil, err
	}
	if container {
		return DestinationStatusContainerDaemon{}, nil
	}
	// A private server without a store in it is not a store: an interrupted
	// migration can leave one.
	presence, err := store.PresenceIn(config.DataDir)
	if err != nil {
		return nil, err
	}
	hasDb := presence != store.PresenceNone
	layout := core.ConfigLayoutAt(config.ConfigDir)
	hasConfig, err := fsopsExists(layout.ConfigTOML())
	if err != nil {
		return nil, err
	}
	if !hasConfig {
		hasConfig, err = fsopsExists(layout.SecretsTOML())
		if err != nil {
			return nil, err
		}
	}
	record, found, err := stage.readPublication()
	if err != nil {
		return nil, err
	}
	if found {
		return DestinationStatusResumablePublication{ExpectedFence: record.ExpectedFence}, nil
	}
	if hasDb || hasConfig {
		return DestinationStatusExistingStore{HasDb: hasDb, HasConfig: hasConfig}, nil
	}
	return DestinationStatusEmpty{}, nil
}

func probeSSH(request *ProbeSshRequest) ProbeSshAck {
	executor := core.ProcessExecutor{}
	failures := []string{}
	var sourceUser *string
	if source := request.Source; source != nil {
		user, err := ProbeSourceDirectly(executor, &source.SSH, source.DataRoot, source.ExpectedIdentity, source.Engines, request.ReadOnly)
		if err != nil {
			failures = append(failures, err.Error())
		} else {
			sourceUser = &user
		}
	}
	for index := range request.ThirdHosts {
		if err := ProbeThirdHostDirectly(executor, &request.ThirdHosts[index], request.ReadOnly); err != nil {
			failures = append(failures, err.Error())
		}
	}
	return ProbeSshAck{SourceUser: sourceUser, Failures: failures}
}

func stagedEntries(stage *stage, hashFiles bool) ([]StagedEntry, error) {
	out := []StagedEntry{}
	for _, scope := range allTransferScopes {
		root := stage.raw(scope)
		if err := stagedEntriesVisit(scope, root, root, hashFiles, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Nested in `staged_entries` in Rust.
func stagedEntriesVisit(scope TransferScope, root string, directory string, hashFiles bool, out *[]StagedEntry) error {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(directory, entry.Name())
		metadata, err := os.Lstat(path)
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		// A temporary from an interrupted transfer is not staged content.
		if strings.HasPrefix(entry.Name(), putTemporaryPrefix) {
			continue
		}
		var kind FileKind
		var sha256Hex *string
		switch {
		case metadata.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			kind = FileKindSymlink{Target: target}
		case metadata.IsDir():
			kind = FileKindDirectory{Mode: unixMode(metadata, 0o755)}
		default:
			if hashFiles {
				digest, err := hashFile(path)
				if err != nil {
					return err
				}
				sha256Hex = &digest
			}
			kind = FileKindRegular{
				Size:    uint64(metadata.Size()),
				Mode:    unixMode(metadata, 0o644),
				MtimeNs: mtimeNs(metadata),
			}
		}
		*out = append(*out, StagedEntry{Scope: scope, RelPath: relPath, Kind: kind, SHA256: sha256Hex})
		if metadata.IsDir() {
			if err := stagedEntriesVisit(scope, root, path, hashFiles, out); err != nil {
				return err
			}
		}
	}
	return nil
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	hasher := sha256.New()
	buffer := make([]byte, BlockBytes)
	for {
		count, err := file.Read(buffer)
		hasher.Write(buffer[:count])
		if errors.Is(err, io.EOF) {
			return Hex(hasher.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

func stageManifest(stage *stage, files bool, hashFiles bool) (reply, error) {
	pages := []ManifestPage{}
	if files {
		entries, err := stagedEntries(stage, hashFiles)
		if err != nil {
			return nil, err
		}
		for chunk := range slices.Chunk(entries, ManifestPageItems) {
			pages = append(pages, ManifestPage{Entries: slices.Clone(chunk)})
		}
	}
	if len(pages) == 0 {
		pages = append(pages, ManifestPage{Entries: []StagedEntry{}})
	}
	last := &pages[len(pages)-1]
	last.Last = true
	id, found, err := stage.readStageID()
	if err != nil {
		return nil, err
	}
	if found {
		last.StageID = &id
	}
	answers := make(reply, 0, len(pages))
	for _, page := range pages {
		answers = append(answers, struct {
			V0 Response
			V1 []byte
		}{V0: ResponseStageManifestAck{Value: page}})
	}
	return answers, nil
}

type published struct {
	startLock *core.FileLock
	summary   PublicationSummary
}

func openLockFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	return file, nil
}

// Publish and activate. `Err` is a failure of the stream or the task that
// leaves the outcome unknown; a definite failure before the activation
// commit is `FailedBeforeCommit`.
func (r *receiver) commit(ctx context.Context, request CommitPublication) (CommitPublicationAck, error) {
	config := r.config
	stage := r.stage
	startDaemon := request.StartDaemon
	type outcome struct {
		published published
		err       error
	}
	joined, joinErr := core.SpawnBlockingIn(ctx, func() outcome {
		published, err := publish(ctx, config, &stage, &request)
		return outcome{published: published, err: err}
	}).Join(ctx)
	if joinErr != nil {
		return nil, fmt.Errorf("join publication: %w", joinErr)
	}
	if errors.As(joined.err, new(store.CommitUnknown)) {
		// No answer: the source must not start again while the destination may
		// be the store.
		return nil, joined.err
	}
	if joined.err != nil {
		return CommitPublicationAckFailedBeforeCommit{Error: joined.err.Error()}, nil
	}
	// The staging directory is gone; release its lock with the commit.
	if r.stageLock != nil {
		dropFileLock(r.stageLock)
		r.stageLock = nil
	}
	startLock := joined.published.startLock
	summary := joined.published.summary
	// The store is unfenced. The start lock is still held, so a client on
	// this host cannot start a second daemon before ours.
	daemonStarted := false
	if startDaemon {
		if r.config.StartDaemon != nil {
			if err := r.config.StartDaemon(); err != nil {
				summary.Warnings = append(summary.Warnings, fmt.Sprintf("the destination daemon did not start: %v", err))
			} else {
				daemonStarted = true
			}
		} else {
			summary.Warnings = append(summary.Warnings, "no daemon launcher is configured on the destination")
		}
	}
	startFile := startLock.File()
	if err := startLock.Release(); err != nil {
		summary.Warnings = append(summary.Warnings, fmt.Sprintf("could not release the daemon start lock: %v", err))
	}
	_ = startFile.Close()
	return CommitPublicationAckActivated{Summary: summary, DaemonStarted: daemonStarted}, nil
}

// Every step before the activating commit runs while B's store is absent or
// fenced, under B's start lock and controller lock, so no client can start a
// daemon on a partial store. The last step is the commit.
func publish(ctx context.Context, config *ReceiverConfig, stage *stage, request *CommitPublication) (result published, failure error) {
	hook := func(step PublicationStep) error {
		if config.Hook == nil {
			return nil
		}
		return config.Hook(step)
	}
	spec := &request.RewriteSpec
	if !(core.HostPathEqual(spec.NewDataRoot, config.DataDir) &&
		core.HostPathEqual(spec.NewConfigRoot, config.ConfigDir) &&
		core.HostPathEqual(spec.NewHome, config.HomeDir) &&
		core.HostPathEqual(request.ConfigRewriteSpec.NewConfigRoot, config.ConfigDir) &&
		core.HostPathEqual(request.ConfigRewriteSpec.NewHome, config.HomeDir)) {
		return published{}, errors.New("the rewrite specification does not describe this destination")
	}
	for index := range request.HomeTargets {
		if err := ValidateRelativePath(request.HomeTargets[index].RelPath); err != nil {
			return published{}, err
		}
	}
	data := core.DataLayoutAt(config.DataDir)
	layout := core.ConfigLayoutAt(config.ConfigDir)
	location := data.Database()

	// 1. The start lock, on a stable inode inside the data directory.
	if err := core.CreateOwnerOnlyDirectory(config.DataDir); err != nil {
		return published{}, err
	}
	startFile, err := openLockFile(data.DaemonStartLock())
	if err != nil {
		return published{}, err
	}
	startLock, err := core.AcquireFileLockCancellable(startFile, func() bool { return false })
	if err != nil {
		_ = startFile.Close()
		return published{}, fmt.Errorf("lock the destination daemon start lock: %w", err)
	}
	// The start lock leaves with the result; on a failure it is released here.
	defer func() {
		if failure != nil {
			dropFileLock(startLock)
		}
	}()

	// 2. Re-verify the destination under the lock.
	loaded, hasLoaded, err := stage.readPublication()
	if err != nil {
		return published{}, err
	}
	if hasLoaded && !loaded.ExpectedFence.MatchesSnapshot(&spec.ExpectedFence) {
		// An earlier attempt was rolled back on the source, which then ran on
		// and fenced again, so its fence is not this one. What it created is
		// recorded, so it is provably ours and stale; remove exactly that.
		if err := discardUnfinishedPublication(ctx, config, stage, &loaded); err != nil {
			return published{}, err
		}
		hasLoaded = false
	}
	resuming := hasLoaded
	summary := PublicationSummary{
		HomeTargets: len(request.HomeTargets),
		Warnings:    []string{},
	}
	// Parents before children, and children a copied parent already contains.
	targets := slices.Clone(request.HomeTargets)
	slices.SortStableFunc(targets, func(a HomeTarget, b HomeTarget) int {
		return len(core.PathComponentTexts(a.RelPath)) - len(core.PathComponentTexts(b.RelPath))
	})
	covered := func(target *HomeTarget) bool {
		return slices.ContainsFunc(targets, func(parent HomeTarget) bool {
			return !parent.Private &&
				!core.HostPathEqual(parent.RelPath, target.RelPath) &&
				core.PathStartsWith(target.RelPath, parent.RelPath)
		})
	}
	rawData := stage.raw(TransferScopeData)
	rawConfig := stage.raw(TransferScopeConfig)
	found, err := store.FindMigratedStore(ctx, location, &spec.ExpectedFence)
	if err != nil {
		return published{}, err
	}
	if found == store.MigratedStoreActive {
		// Either the earlier run reached its commit and only its reply was
		// lost, or a client made a store of its own.
		if !resuming || !loaded.StoreLoaded {
			return published{}, errors.New("the destination already has sessions of its own; clean it manually or choose --dest-instance")
		}
		// From here nothing may return `Err`, which would tell the source to
		// unfence and restart.
		if err := removePath(stage.root); err != nil {
			summary.Warnings = append(summary.Warnings, fmt.Sprintf("could not remove the staging directory: %v", err))
		}
		summary.Warnings = append(summary.Warnings, "the destination was already activated")
		return published{startLock: startLock, summary: summary}, nil
	}
	if !resuming {
		// Nothing this migration will create may already exist: it creates
		// entries atomically and never merges into or replaces user data.
		configToml, err := fsopsExists(layout.ConfigTOML())
		if err != nil {
			return published{}, err
		}
		secretsToml := false
		if !configToml {
			secretsToml, err = fsopsExists(layout.SecretsTOML())
			if err != nil {
				return published{}, err
			}
		}
		if configToml || secretsToml {
			return published{}, errors.New("the destination already has a config.toml; clean it manually or choose --dest-instance")
		}
		for index := range targets {
			if covered(&targets[index]) {
				continue
			}
			path := core.PathPush(config.HomeDir, targets[index].RelPath)
			exists, err := fsopsExists(path)
			if err != nil {
				return published{}, err
			}
			if exists {
				return published{}, fmt.Errorf("destination path already exists: %s", path)
			}
		}
		dataNames, err := publishableNames(rawData, skippedDataName)
		if err != nil {
			return published{}, err
		}
		for _, name := range dataNames {
			path := core.PathPush(config.DataDir, name)
			exists, err := fsopsExists(path)
			if err != nil {
				return published{}, err
			}
			if exists {
				return published{}, fmt.Errorf("destination path already exists: %s; remove it or choose --dest-instance", path)
			}
		}
		configNames, err := publishableNames(rawConfig, skippedConfigName)
		if err != nil {
			return published{}, err
		}
		for _, name := range configNames {
			path := core.PathPush(config.ConfigDir, name)
			exists, err := fsopsExists(path)
			if err != nil {
				return published{}, err
			}
			if exists {
				return published{}, fmt.Errorf("destination path already exists: %s; remove it or choose --dest-instance", path)
			}
		}
	}

	// 3. The controller lock, again without creating an instance identity.
	controller, err := AcquireMigrationLockAt(config.DataDir)
	if err != nil {
		return published{}, err
	}
	defer dropFileLock(controller)

	// 4. Durable record that an attempt is under way. It owns nothing yet;
	// entries are added as each one is created.
	var record publicationRecord
	if hasLoaded {
		record = loaded
	} else {
		record = publicationRecord{
			ExpectedFence:      spec.ExpectedFence,
			OwnedHomeTargets:   []ownedEntry{},
			OwnedDataEntries:   []ownedEntry{},
			OwnedConfigEntries: []ownedEntry{},
		}
		if err := stage.writePublication(&record); err != nil {
			return published{}, err
		}
	}

	// 5. The configuration, from the immutable raw copy, so it can repeat.
	rewrittenConfig := filepath.Join(stage.rewritten(), "config.toml")
	mapping, err := RewriteStagedConfigAndFiles(filepath.Join(rawConfig, "config.toml"), rewrittenConfig, &request.ConfigRewriteSpec)
	if err != nil {
		return published{}, fmt.Errorf("rewrite the staged configuration: %w", err)
	}

	// 6. The store, fenced: from here on no daemon starts on this directory
	// until the last step.
	if err := hook(PublicationStepBeforeStoreLoad); err != nil {
		return published{}, err
	}
	if found == store.MigratedStoreAbsent {
		if err := loadStagedStore(ctx, config, stage, location, &spec.ExpectedFence); err != nil {
			return published{}, err
		}
	}
	if !record.StoreLoaded {
		record.StoreLoaded = true
		if err := stage.writePublication(&record); err != nil {
			return published{}, err
		}
	}
	if err := hook(PublicationStepBeforeDependencies); err != nil {
		return published{}, err
	}

	// 7. What the store's records name.
	for index := range targets {
		target := &targets[index]
		src := core.PathPush(stage.raw(TransferScopeHome), target.RelPath)
		dst := core.PathPush(config.HomeDir, target.RelPath)
		if covered(target) {
			// Its parent directory already carried it over.
			present, err := fsopsExists(dst)
			if err != nil {
				return published{}, err
			}
			if !present {
				return published{}, fmt.Errorf("copied home entry is missing: %s", dst)
			}
		} else {
			present, err := fsopsExists(src)
			if err != nil {
				return published{}, err
			}
			if !present && !record.owns(ownedHome, target.RelPath) {
				return published{}, fmt.Errorf("staged home entry is missing: %s", target.RelPath)
			}
			if err := installEntry(stage, &record, ownedHome, target.RelPath, src, dst, publishModeMove); err != nil {
				return published{}, err
			}
		}
		if target.Private {
			if err := setUnixMode(dst, 0o600); err != nil {
				return published{}, err
			}
		}
	}
	if err := createDirectories(config.ConfigDir); err != nil {
		return published{}, err
	}
	configNames, err := publishableNames(rawConfig, skippedConfigName)
	if err != nil {
		return published{}, err
	}
	for _, name := range configNames {
		if err := installEntry(stage, &record, ownedConfig, name, core.PathPush(rawConfig, name), core.PathPush(config.ConfigDir, name), publishModeCopy); err != nil {
			return published{}, err
		}
	}
	publishedData := 0
	dataNames, err := publishableNames(rawData, skippedDataName)
	if err != nil {
		return published{}, err
	}
	for _, name := range dataNames {
		if err := installEntry(stage, &record, ownedData, name, core.PathPush(rawData, name), core.PathPush(config.DataDir, name), publishModeMove); err != nil {
			return published{}, err
		}
		publishedData++
	}
	summary.DataEntries = publishedData
	if err := installEntry(stage, &record, ownedConfig, "config.toml", rewrittenConfig, layout.ConfigTOML(), publishModeCopy); err != nil {
		return published{}, err
	}
	// Directories whose real mode is restrictive were kept writable while
	// they were filled; restore them now, deepest first.
	modes, err := stage.readDirectoryModes()
	if err != nil {
		return published{}, err
	}
	slices.SortStableFunc(modes, func(a directoryMode, b directoryMode) int {
		return len(core.PathComponentTexts(b.RelPath)) - len(core.PathComponentTexts(a.RelPath))
	})
	for _, entry := range modes {
		var base string
		var ours bool
		switch entry.Scope {
		case TransferScopeHome:
			base = config.HomeDir
			ours = slices.ContainsFunc(record.OwnedHomeTargets, func(candidate ownedEntry) bool {
				return core.PathStartsWith(entry.RelPath, candidate.Path)
			})
		case TransferScopeData:
			base = config.DataDir
			ours = firstComponentIsOwned(record.OwnedDataEntries, entry.RelPath)
		case TransferScopeConfig:
			base = config.ConfigDir
			ours = firstComponentIsOwned(record.OwnedConfigEntries, entry.RelPath)
		default:
			continue
		}
		// Only directories this publication created, and only by walking real
		// directories: a link that replaced one must never be followed.
		if !ours {
			continue
		}
		real, err := isRealDirectoryPath(base, entry.RelPath)
		if err != nil {
			return published{}, err
		}
		if real {
			if err := setUnixMode(core.PathPush(base, entry.RelPath), entry.Mode); err != nil {
				return published{}, err
			}
		}
	}
	if err := hook(PublicationStepBeforeActivation); err != nil {
		return published{}, err
	}

	// 8. The single commit point.
	storeSpec := *spec
	storeSpec.SourceTemplates = mapping
	storeSpec.StagedSessionsDir = data.SessionsDir()
	summary.Store, err = store.ApplyStoreMigration(location, &storeSpec)
	if err != nil {
		return published{}, fmt.Errorf("activate the destination store: %w", err)
	}

	// 9. Cleanup is best effort: the destination is already activated.
	if err := removePath(stage.root); err != nil {
		summary.Warnings = append(summary.Warnings, fmt.Sprintf("could not remove the staging directory: %v", err))
	}
	return published{startLock: startLock, summary: summary}, nil
}

// loadStagedStore puts the copy of the store into the destination's database.
func loadStagedStore(ctx context.Context, config *ReceiverConfig, stage *stage, location string, fence *store.StoreFenceRecord) error {
	copied, err := os.Open(stage.storeCopy())
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("the copy of the store is missing; the source must send it again")
	}
	if err != nil {
		return err
	}
	defer copied.Close() //nolint:errcheck // read-only handle
	err = store.LoadMigratedStore(ctx, location, copied, fence, func(percent int64) {
		if config.Progress != nil {
			config.Progress(l10n.Msg("Copying the sessions to another PostgreSQL database: %d%%", percent))
		}
	})
	if err != nil {
		return fmt.Errorf("load the copied store: %w", err)
	}
	return nil
}

// Remove what a rolled-back publication created outside the staging
// directory: its still-fenced store and the entries it recorded as created.
// Anything it did not record was on the destination before it and stays.
func discardUnfinishedPublication(ctx context.Context, config *ReceiverConfig, stage *stage, old *publicationRecord) error {
	// The store last: while it is there the directory is not free for another.
	location := core.DataLayoutAt(config.DataDir).Database()
	switch found, err := store.FindMigratedStore(ctx, location, &old.ExpectedFence); {
	case err != nil:
		return err
	case found == store.MigratedStoreActive:
		return errors.New("the destination store is already active")
	}
	// Check every recorded entry before removing any, so a path someone else
	// replaced stops the cleanup with the rest still in place.
	doomed := []string{}
	for _, group := range []struct {
		entries []ownedEntry
		base    string
	}{
		{old.OwnedHomeTargets, config.HomeDir},
		{old.OwnedDataEntries, config.DataDir},
		{old.OwnedConfigEntries, config.ConfigDir},
	} {
		for index := range group.entries {
			entry := &group.entries[index]
			if core.HostPathEqual(group.base, config.HomeDir) {
				if err := ValidateRelativePath(entry.Path); err != nil {
					return err
				}
			} else if err := singleNormalName(entry.Path); err != nil {
				return err
			}
			if core.HostPathEqual(group.base, config.DataDir) && skippedDataName(entry.Path) {
				return fmt.Errorf("recorded data entry is reserved: %s", entry.Path)
			}
			path := core.PathPush(group.base, entry.Path)
			found, err := symlinkMetadataOpt(path)
			if err != nil {
				return err
			}
			if found != nil {
				if err := verifyOwned(path, entry, found); err != nil {
					return err
				}
				doomed = append(doomed, path)
			}
		}
	}
	for _, path := range doomed {
		if err := removePath(path); err != nil {
			return err
		}
	}
	if err := removePath(stage.rewritten()); err != nil {
		return err
	}
	if err := createDirectories(stage.rewritten()); err != nil {
		return err
	}
	if err := store.DiscardMigratedStore(ctx, location, &old.ExpectedFence); err != nil {
		return err
	}
	return removePath(stage.publication())
}

func removeOrphanedPutFiles(directory string) error {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", directory, err)
	}
	for _, entry := range entries {
		path := filepath.Join(directory, entry.Name())
		if entry.Type().IsDir() {
			if err := removeOrphanedPutFiles(path); err != nil {
				return err
			}
		} else if strings.HasPrefix(entry.Name(), putTemporaryPrefix) {
			if err := removePath(path); err != nil {
				return err
			}
		}
	}
	return nil
}

func firstComponentIsOwned(owned []ownedEntry, relPath string) bool {
	components := core.PathComponentTexts(relPath)
	if len(components) == 0 {
		return false
	}
	return slices.ContainsFunc(owned, func(entry ownedEntry) bool {
		return entry.Path == components[0].Text
	})
}

// Whether every component of `rel_path` under `base`, the last included, is a
// real directory. A symlink anywhere on the way makes it `false`.
func isRealDirectoryPath(base string, relPath string) (bool, error) {
	current := base
	for _, component := range core.PathComponentTexts(relPath) {
		current = core.PathPush(current, component.Text)
		metadata, err := symlinkMetadataOpt(current)
		if err != nil {
			return false, err
		}
		if metadata == nil || !metadata.IsDir() {
			return false, nil
		}
	}
	return true, nil
}
