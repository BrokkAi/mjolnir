// Port of mj-worker/src/worker_runtime/project_memory.rs. Rust builds the
// module on Unix only; its callers run it only there.

package worker

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const projectMemoryRecordFile = ".hel-memory-record.json"

func retainMemoryDocuments(tree *core.ProjectMemorySnapshot) {
	maps.DeleteFunc(tree.Files, func(_ string, content string) bool { return !core.IsMemoryDocument(content) })
}

func snapshotMemoryDocuments(root string) (core.ProjectMemorySnapshot, error) {
	store := core.NewProjectMemoryStore(root)
	tree, err := store.Snapshot()
	if err != nil {
		return core.ProjectMemorySnapshot{}, err
	}
	retainMemoryDocuments(&tree)
	return tree, nil
}

// memoryHandout is the tree last handed to the daemon, by snapshot id.
type memoryHandout struct {
	ID   string                     `json:"id"`
	Tree core.ProjectMemorySnapshot `json:"tree"`
}

func (h *memoryHandout) UnmarshalJSON(data []byte) error {
	type plain memoryHandout
	return core.SerdeDecodeStruct(data, (*plain)(h), false)
}

// memoryRecord is the worker's durable project-memory record: the base the
// replica was last synchronized from, the handout awaiting delivery, and a
// delivery not yet rendered into the replica.
type memoryRecord struct {
	Base        core.ProjectMemorySnapshot  `json:"base"`
	BaseVersion *core.TreeVersion           `json:"base_version"`
	Handout     *memoryHandout              `json:"handout"`
	Incoming    *core.ProjectMemorySnapshot `json:"incoming"`
}

func (r *memoryRecord) UnmarshalJSON(data []byte) error {
	type plain memoryRecord
	return core.SerdeDecodeStruct(data, (*plain)(r), false)
}

// MemoryReplicaCheck describes the seed a parked worker would receive.
// The record stores the base tree, but only the previous launch and ownership
// marker can identify its project, session and profile.
type MemoryReplicaCheck struct {
	WorkerRoot, SessionID, ProfileID string
	Harness                          core.HarnessKind
	HarnessHome                      string
	ProjectKey, Root, BaselineRoot   string
	Version                          core.TreeVersion
}

// Intact is read-only. Unlike startup it must neither migrate a legacy
// baseline nor recover an interrupted delivery. A pending seed needs to be
// replaced by normal publication, even if the replica itself is current.
func (c MemoryReplicaCheck) Intact() bool {
	var owner core.WorkerOwnership
	data, err := os.ReadFile(filepath.Join(c.WorkerRoot, peerOwnershipFile))
	if err != nil || json.Unmarshal(data, &owner) != nil || owner.Version != core.WorkerOwnershipVersion ||
		owner.SessionID != c.SessionID || owner.ProfileID != c.ProfileID {
		return false
	}
	path, err := core.CurrentLocalWorkerSettingsPath(c.WorkerRoot)
	if err != nil {
		return false
	}
	launch, err := core.WorkerLaunchConfigRead(path)
	memory := launch.ProjectMemory
	if err != nil || launch.SessionID != c.SessionID || launch.Harness != c.Harness ||
		launch.HarnessHome != c.HarnessHome || memory == nil ||
		memory.ProjectKey != c.ProjectKey || memory.Root != c.Root || memory.BaselineRoot != c.BaselineRoot {
		return false
	}
	if _, err := os.Lstat(core.ProjectMemorySeedRoot(memory.BaselineRoot)); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	for _, root := range []string{launch.HarnessHome, memory.Root, memory.BaselineRoot} {
		if info, err := os.Lstat(root); err != nil || !info.IsDir() {
			return false
		}
	}
	recordPath := filepath.Join(memory.BaselineRoot, projectMemoryRecordFile)
	if info, err := os.Lstat(recordPath); err != nil || !info.Mode().IsRegular() {
		return false
	}
	record, err := readMemoryRecord(recordPath)
	if err != nil || record.Handout != nil || record.Incoming != nil || record.Base.Files == nil ||
		record.Base.Version() != c.Version {
		return false
	}
	replica, err := snapshotMemoryDocuments(memory.Root)
	// Legacy and recovered records may lack the optional cached version.
	// The digest of the complete base was verified above.
	if record.BaseVersion == nil {
		record.BaseVersion = &c.Version
	}
	return err == nil && record.inSync(replica, c.Version)
}

func (r *memoryRecord) inSync(replica core.ProjectMemorySnapshot, version core.TreeVersion) bool {
	return r.BaseVersion != nil && *r.BaseVersion == version && maps.Equal(replica.Files, r.Base.Files)
}

func readMemoryRecord(path string) (memoryRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return memoryRecord{}, err
	}
	var record memoryRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return memoryRecord{}, fmt.Errorf("decode project memory record: %w", err)
	}
	return record, nil
}

func loadMemoryRecord(memory *core.ProjectMemoryLaunchConfig) (memoryRecord, error) {
	path := filepath.Join(memory.BaselineRoot, projectMemoryRecordFile)
	record, err := readMemoryRecord(path)
	switch {
	case err == nil:
		retainMemoryDocuments(&record.Base)
		if record.Handout != nil {
			retainMemoryDocuments(&record.Handout.Tree)
		}
		if record.Incoming != nil {
			retainMemoryDocuments(record.Incoming)
		}
		return record, nil
	case errors.Is(err, fs.ErrNotExist):
		base, err := snapshotMemoryDocuments(memory.BaselineRoot)
		if err != nil {
			return memoryRecord{}, err
		}
		record := memoryRecord{Base: base}
		if err := record.save(memory); err != nil {
			return memoryRecord{}, err
		}
		return record, nil
	default:
		return memoryRecord{}, fmt.Errorf("read project memory record: %w", err)
	}
}

// prepareSave writes the record to a temporary file beside it and returns
// the file's path; persistRecord publishes it.
func (r *memoryRecord) prepareSave(memory *core.ProjectMemoryLaunchConfig) (string, error) {
	if err := os.MkdirAll(memory.BaselineRoot, 0o777); err != nil {
		return "", err
	}
	temporary, err := os.CreateTemp(memory.BaselineRoot, ".tmp")
	if err != nil {
		return "", err
	}
	encoded, err := core.SerdeJSON(r)
	if err == nil {
		_, err = temporary.Write(encoded)
	}
	if err == nil {
		if err = temporary.Sync(); err != nil {
			err = fmt.Errorf("sync project memory record: %w", err)
		}
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		core.RemoveLeftover(temporary.Name(), core.LeftoverScratch)
		return "", err
	}
	return temporary.Name(), nil
}

func (r *memoryRecord) save(memory *core.ProjectMemoryLaunchConfig) error {
	temporary, err := r.prepareSave(memory)
	if err != nil {
		return err
	}
	return persistRecord(temporary, memory)
}

// persistRecord renames a prepared record over the record file; the
// temporary file is removed when that fails.
func persistRecord(temporary string, memory *core.ProjectMemoryLaunchConfig) error {
	if err := os.Rename(temporary, filepath.Join(memory.BaselineRoot, projectMemoryRecordFile)); err != nil {
		core.RemoveLeftover(temporary, core.LeftoverScratch)
		return err
	}
	return core.SyncDirectory(memory.BaselineRoot)
}

func (r *memoryRecord) finishIncoming(memory *core.ProjectMemoryLaunchConfig) error {
	if r.Incoming == nil {
		return nil
	}
	tree := core.ProjectMemorySnapshot{Files: maps.Clone(r.Incoming.Files)}
	if r.Handout == nil {
		return errors.New("pending project-memory delivery has no handout")
	}
	handout, err := core.PrepareMemoryTree(&r.Handout.Tree)
	if err != nil {
		return err
	}
	incoming, err := core.PrepareMemoryTree(&tree)
	if err != nil {
		return err
	}
	store := core.NewProjectMemoryStore(memory.Root)
	applied, err := store.ApplyDelivery(&handout, &incoming, core.MemoryApplyModePreserveEdits)
	if err != nil {
		return err
	}
	base, err := verifiedMemoryBase(memory, &tree, applied)
	if err != nil {
		return err
	}
	r.Base = base
	r.BaseVersion = nil
	r.Handout = nil
	r.Incoming = nil
	return r.save(memory)
}

// memoryTurnSnapshot is a turn snapshot: the base, the handout's id and its
// tree.
type memoryTurnSnapshot struct {
	base core.ProjectMemorySnapshot
	id   string
	tree core.ProjectMemorySnapshot
}

// projectMemorySnapshot hands the replica to the daemon for a turn sync; nil
// when the replica and its base are in sync with headVersion. absorbed is
// the handout the daemon last acknowledged, nil for none.
func projectMemorySnapshot(memory *core.ProjectMemoryLaunchConfig, absorbed *string, headVersion core.TreeVersion) (*memoryTurnSnapshot, error) {
	record, err := loadMemoryRecord(memory)
	if err != nil {
		return nil, err
	}
	if err := record.finishIncoming(memory); err != nil {
		return nil, err
	}
	if record.Handout != nil && absorbed != nil && record.Handout.ID == *absorbed {
		record.Base = record.Handout.Tree
		record.Handout = nil
		record.BaseVersion = nil
		if err := record.save(memory); err != nil {
			return nil, err
		}
	}
	if handout := record.Handout; handout != nil && !maps.Equal(handout.Tree.Files, record.Base.Files) {
		return &memoryTurnSnapshot{
			base: record.Base,
			id:   handout.ID,
			tree: core.ProjectMemorySnapshot{Files: maps.Clone(handout.Tree.Files)},
		}, nil
	}
	replica, err := snapshotMemoryDocuments(memory.Root)
	if err != nil {
		return nil, err
	}
	if record.inSync(replica, headVersion) {
		return nil, nil
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("generate project memory snapshot id: %w", err)
	}
	id := core.LowerHex(nonce[:])
	record.Handout = &memoryHandout{ID: id, Tree: core.ProjectMemorySnapshot{Files: maps.Clone(replica.Files)}}
	if err := record.save(memory); err != nil {
		return nil, err
	}
	return &memoryTurnSnapshot{base: record.Base, id: id, tree: replica}, nil
}

// projectMemoryDeliver renders the daemon's merged tree into the replica when
// the replica still holds the handout id named and no tool call is in
// flight.
func projectMemoryDeliver(memory *core.ProjectMemoryLaunchConfig, id string, tree core.ProjectMemorySnapshot, version core.TreeVersion, tools *core.ToolsInFlight) (core.ProjectMemoryDeliveryOutcome, error) {
	return projectMemoryDeliverWithApply(memory, id, tree, version, tools, func(root string, handout, incoming *core.PreparedMemoryTree) (core.MemoryApplyResult, error) {
		store := core.NewProjectMemoryStore(root)
		return store.ApplyDelivery(handout, incoming, core.MemoryApplyModeDelivery)
	})
}

func projectMemoryDeliverWithApply(memory *core.ProjectMemoryLaunchConfig, id string, tree core.ProjectMemorySnapshot, version core.TreeVersion, tools *core.ToolsInFlight, apply func(string, *core.PreparedMemoryTree, *core.PreparedMemoryTree) (core.MemoryApplyResult, error)) (core.ProjectMemoryDeliveryOutcome, error) {
	prepared, err := core.PrepareMemoryTree(&tree)
	if err != nil {
		return "", err
	}
	record, err := loadMemoryRecord(memory)
	if err != nil {
		return "", err
	}
	if !tools.IsEmpty() {
		return core.ProjectMemoryDeliveryOutcomeBusy, nil
	}
	if err := record.finishIncoming(memory); err != nil {
		return "", err
	}
	handout := record.Handout
	if handout == nil || handout.ID != id {
		return core.ProjectMemoryDeliveryOutcomeStale, nil
	}
	handoutTree := handout.Tree
	preparedHandout, err := core.PrepareMemoryTree(&handoutTree)
	if err != nil {
		return "", err
	}
	record.Incoming = &core.ProjectMemorySnapshot{Files: maps.Clone(tree.Files)}
	pending, err := record.prepareSave(memory)
	if err != nil {
		return "", err
	}
	if !tools.IsEmpty() {
		core.RemoveLeftover(pending, core.LeftoverScratch)
		return core.ProjectMemoryDeliveryOutcomeBusy, nil
	}
	replica, err := snapshotMemoryDocuments(memory.Root)
	if err != nil {
		core.RemoveLeftover(pending, core.LeftoverScratch)
		return "", err
	}
	if !maps.Equal(replica.Files, handoutTree.Files) {
		core.RemoveLeftover(pending, core.LeftoverScratch)
		record.Base = handoutTree
		record.BaseVersion = nil
		record.Handout = nil
		record.Incoming = nil
		if err := record.save(memory); err != nil {
			return "", err
		}
		return core.ProjectMemoryDeliveryOutcomeDirty, nil
	}
	if err := persistRecord(pending, memory); err != nil {
		return "", err
	}
	applied, err := apply(memory.Root, &preparedHandout, &prepared)
	if err != nil {
		return "", err
	}
	base, err := verifiedMemoryBase(memory, &tree, applied)
	if err != nil {
		return "", err
	}
	record.BaseVersion = nil
	if maps.Equal(base.Files, tree.Files) {
		record.BaseVersion = &version
	}
	record.Base = base
	record.Handout = nil
	record.Incoming = nil
	if err := record.save(memory); err != nil {
		return "", err
	}
	return core.ProjectMemoryDeliveryOutcomeDelivered, nil
}

// verifiedMemoryBase is the applied base with every incoming path set to
// what the replica's snapshot sees, except the agent edits the apply
// preserved.
func verifiedMemoryBase(memory *core.ProjectMemoryLaunchConfig, incoming *core.ProjectMemorySnapshot, applied core.MemoryApplyResult) (core.ProjectMemorySnapshot, error) {
	replica, err := snapshotMemoryDocuments(memory.Root)
	if err != nil {
		return core.ProjectMemorySnapshot{}, err
	}
	for path := range incoming.Files {
		// A deliberately preserved agent edit keeps the handout as its common
		// three-way base. Every other incoming path uses the snapshot-visible
		// value, so aliases, obstructions and other surprises cannot look like
		// a deletion or claim that an incoming note was written when it
		// wasn't.
		if _, preserved := applied.PreservedEdits[path]; preserved {
			continue
		}
		if content, ok := replica.Files[path]; ok {
			applied.Base.Files[path] = content
		} else {
			delete(applied.Base.Files, path)
		}
	}
	return applied.Base, nil
}

// ensureProjectMemoryReplica seeds an absent replica and baseline. The
// worker is the only seeder; a retained or restored replica always wins.
func ensureProjectMemoryReplica(memory *core.ProjectMemoryLaunchConfig) error {
	seed := core.ProjectMemorySeedRoot(memory.BaselineRoot)
	if !projectMemoryPathExists(memory.Root) {
		parent := filepath.Dir(memory.Root)
		if parent == memory.Root {
			return errors.New("project memory root has no parent")
		}
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return err
		}
		temporary, err := os.MkdirTemp(parent, ".tmp")
		if err != nil {
			return err
		}
		defer core.RemoveAllLeftover(temporary, core.LeftoverScratch)
		if info, err := os.Stat(seed); err == nil && info.IsDir() {
			if projectMemoryPathExists(memory.BaselineRoot) {
				if err := core.RemoveDirAllChecked(memory.BaselineRoot); err != nil {
					return fmt.Errorf("remove project memory baseline %s: %w", memory.BaselineRoot, err)
				}
			}
			baseline, err := os.MkdirTemp(parent, ".tmp")
			if err != nil {
				return err
			}
			defer core.RemoveAllLeftover(baseline, core.LeftoverScratch)
			if err := copyReloadOverlay(seed, temporary); err != nil {
				return err
			}
			if err := core.ReachTestHook("memory_seed_replica_copied"); err != nil {
				return err
			}
			if err := copyReloadOverlay(temporary, baseline); err != nil {
				return err
			}
			if err := os.Rename(baseline, memory.BaselineRoot); err != nil {
				return err
			}
		} else {
			record, err := loadMemoryRecord(memory)
			if err != nil {
				return err
			}
			if err := core.RenderMemoryTree(temporary, &record.Base, false); err != nil {
				return err
			}
		}
		if err := os.Rename(temporary, memory.Root); err != nil {
			return err
		}
	} else if !projectMemoryPathExists(memory.BaselineRoot) {
		parent := filepath.Dir(memory.BaselineRoot)
		if parent == memory.BaselineRoot {
			return errors.New("project memory baseline has no parent")
		}
		if err := os.MkdirAll(parent, 0o777); err != nil {
			return err
		}
		baseline, err := os.MkdirTemp(parent, ".tmp")
		if err != nil {
			return err
		}
		defer core.RemoveAllLeftover(baseline, core.LeftoverScratch)
		tree, err := snapshotMemoryDocuments(memory.Root)
		if err != nil {
			return err
		}
		if err := core.RenderMemoryTree(baseline, &tree, false); err != nil {
			return err
		}
		if err := os.Rename(baseline, memory.BaselineRoot); err != nil {
			return err
		}
	}
	if projectMemoryPathExists(seed) {
		if err := retireSeed(seed); err != nil {
			return err
		}
	}
	return nil
}

const retiredSeedsDir = ".retired-memory-seeds"

// retireSeed moves a seed into a retired directory on the seed's own
// filesystem before any cleanup. The sibling directory is never read as a
// seed; startup only seeds from the exact seed path. A failed rename fails
// closed.
func retireSeed(seed string) error {
	parent := filepath.Dir(seed)
	if parent == seed {
		return fmt.Errorf("project memory seed %s has no parent", seed)
	}
	retiredRoot := filepath.Join(parent, retiredSeedsDir)
	if err := os.Mkdir(retiredRoot, 0o777); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create retired project memory seed directory %s: %w", retiredRoot, err)
	}
	nonce := time.Now().UnixNano()
	if nonce < 0 {
		nonce = 0
	}
	// uint64 wraps as Rust's wrapping_add does.
	for sequence := uint64(0); ; sequence++ {
		retired := fmt.Sprintf("seed-%d-%d-%d", os.Getpid(), nonce, sequence)
		destination := filepath.Join(retiredRoot, retired)
		retiredDir, err := core.OpenDirNoFollow(retiredRoot)
		if err != nil {
			return fmt.Errorf("open retired project memory seed directory %s: %w", retiredRoot, err)
		}
		err = renameIntoDir(seed, retiredDir, retired)
		switch {
		case err == nil:
			retiredDir.Close() //nolint:errcheck // directory handle: nothing is written through it
			sharedRetiredSeedSweeper.request(retiredRoot)
			return nil
		case errors.Is(err, fs.ErrNotExist):
			// Another owner consumed it first.
			retiredDir.Close() //nolint:errcheck // directory handle: nothing is written through it
			return nil
		case errors.Is(err, fs.ErrExist), errors.Is(err, syscall.ENOTEMPTY):
			retiredDir.Close() //nolint:errcheck // directory handle: nothing is written through it
			// Retry only when the destination really exists; any other
			// error with this shape is a failure for this seed.
			if projectMemoryPathExists(destination) {
				continue
			}
			return fmt.Errorf("retire project memory seed %s: %w", seed, err)
		default:
			retiredDir.Close() //nolint:errcheck // directory handle: nothing is written through it
			return fmt.Errorf("retire project memory seed %s: %w", seed, err)
		}
	}
}

// sweepRetiredMemorySeeds is the best-effort cleanup of the seed's sibling
// retired directory. Every entry there was placed by retireSeed; the live
// seed path is never touched. The directory is opened without following a
// symlink.
func sweepRetiredMemorySeeds(root string) {
	directory, err := core.OpenDirNoFollow(root)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		slog.Warn("could not open retired project memory seeds", "path", root, "error", err.Error())
		return
	}
	defer directory.Close() //nolint:errcheck // directory handle: nothing is written through it
	// Collect before deleting for the same readdir-offset reason as the
	// candidate sweep.
	entries, err := directory.ReadDir(-1)
	if err != nil {
		slog.Warn("could not read retired project memory seeds", "path", root, "error", err.Error())
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		outcome, err := core.RemoveDirAllIn(directory, name)
		switch {
		case err != nil:
			slog.Warn("could not remove a retired project memory seed; the next start will retry",
				"name", name, "error", err.Error())
		case outcome.IsLeftovers():
			slog.Warn("could not empty a retired project memory seed; the next start will retry",
				"path", outcome.LeftoversPath)
		}
	}
}

// retiredSeedSweeper sweeps retired seeds detached: they are consumed
// garbage, and a large or stalled tree must not delay startup. The detached
// goroutine loses its work at process exit, and the next start tries again.
// One sweep runs per directory at a time; requests that arrive while it
// runs are coalesced into one more pass.
type retiredSeedSweeper struct {
	mu sync.Mutex
	// active holds each directory being swept, and whether another pass was
	// requested meanwhile.
	active map[string]bool
}

// sharedRetiredSeedSweeper is the process's one sweeper (Rust's static
// OnceLock).
var sharedRetiredSeedSweeper = &retiredSeedSweeper{}

func (s *retiredSeedSweeper) request(root string) {
	s.requestWith(root, sweepRetiredMemorySeeds)
}

func (s *retiredSeedSweeper) requestWith(root string, sweep func(string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == nil {
		s.active = map[string]bool{}
	}
	if _, running := s.active[root]; running {
		s.active[root] = true
		return
	}
	s.active[root] = false
	go func() {
		for {
			sweep(root)
			s.mu.Lock()
			if dirty := s.active[root]; dirty {
				s.active[root] = false
				s.mu.Unlock()
				continue
			}
			delete(s.active, root)
			s.mu.Unlock()
			return
		}
	}()
}

// projectMemoryPathExists is Rust's Path::exists: the path resolves, and an
// error reading it counts as absent.
func projectMemoryPathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// prepareProjectMemory prepares the replica for startup; a failed recovery
// is retried by a snapshot.
func prepareProjectMemory(memory *core.ProjectMemoryLaunchConfig, sessionID string) error {
	seed := core.ProjectMemorySeedRoot(memory.BaselineRoot)
	if parent := filepath.Dir(seed); parent != seed {
		sharedRetiredSeedSweeper.request(filepath.Join(parent, retiredSeedsDir))
	}
	if err := ensureProjectMemoryReplica(memory); err != nil {
		return err
	}
	if err := recoverProjectMemory(memory); err != nil {
		slog.Warn("project-memory recovery failed; will retry on snapshot",
			"session_id", sessionID, "error", err.Error())
	}
	return nil
}

// recoverProjectMemory recovers a pending delivery before the worker accepts
// any requests.
func recoverProjectMemory(memory *core.ProjectMemoryLaunchConfig) error {
	record, err := loadMemoryRecord(memory)
	if err != nil {
		return err
	}
	return record.finishIncoming(memory)
}
