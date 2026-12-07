// Port of mj-worker/src/relay/db/migrate.rs.
//
// Opening the relay database: importing the legacy snapshot and journal, or
// a checkpoint seed, into it once, and fencing the old files so an older
// worker cannot open them.

package worker

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// relayDBDowngradeFenceVersion is the format version of the stub left in
// relay-state.json: an older worker refuses it as newer than it supports.
const relayDBDowngradeFenceVersion = 1036

const relayDBFence = `{"format_version":1036,"session_id":"migrated-to-relay-db","execution":"idle","latest_ordinal":0,"latest_digest":"","acknowledged_through":0,"acknowledged_digest":"","recovery_floor_ordinal":0,"recovery_floor_digest":"","config_options":[],"available_commands":[],"config":{},"queued_prompts":[],"handled_commands":{},"dispatches":{}}`

// relayDBStateFile is what relay-state.json is.
type relayDBStateFile int

const (
	relayDBStateMissing relayDBStateFile = iota
	relayDBStateFence
	relayDBStateLegacy
)

// relayDBSource is where the database is imported from, if anywhere.
type relayDBSource int

const (
	relayDBSourceNone relayDBSource = iota
	relayDBSourceLegacy
	relayDBSourceSeed
)

// relayDBSourceDigest hashes the files an import reads, so a later open can
// tell that the source it imported from has not changed.
func relayDBSourceDigest(root string, seed bool) (string, error) {
	hash := sha256.New()
	hashFile := func(path string, includeLength bool) error {
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		if includeLength {
			info, err := file.Stat()
			if err != nil {
				return err
			}
			var length [8]byte
			binary.BigEndian.PutUint64(length[:], uint64(info.Size()))
			hash.Write(length[:])
		}
		_, err = io.Copy(hash, file)
		return err
	}
	if seed {
		if err := hashFile(filepath.Join(root, core.RestoredRelaySeedFile), false); err != nil {
			return "", err
		}
	} else {
		if err := hashFile(filepath.Join(root, core.RelayStateFile), true); err != nil {
			return "", err
		}
		dir := filepath.Join(root, core.RelayJournalDir)
		if relayPathExists(dir) {
			paths, err := relayDBSortedEntries(dir)
			if err != nil {
				return "", err
			}
			for _, path := range paths {
				info, err := os.Stat(path)
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
				name := filepath.Base(path)
				if name != core.RelayActiveSegment && filepath.Ext(path) != ".gz" {
					continue
				}
				var length [8]byte
				binary.BigEndian.PutUint64(length[:], uint64(len(name)))
				hash.Write(length[:])
				hash.Write([]byte(name))
				if err := hashFile(path, true); err != nil {
					return "", err
				}
			}
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// relayDBSortedEntries lists a directory's entries as paths in the order
// Rust sorts a PathBuf list.
func relayDBSortedEntries(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(entries))
	for index, entry := range entries {
		paths[index] = filepath.Join(dir, entry.Name())
	}
	slices.Sort(paths)
	return paths, nil
}

// relayDBReadLegacy reads the legacy snapshot and replays its journal over
// it, copying every retained event into the outbox.
func relayDBReadLegacy(root, sessionID string, tx relayDBExecer) (core.RelaySnapshot, error) {
	snapshot, err := readRelaySnapshot(filepath.Join(root, core.RelayStateFile))
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	if snapshot.SessionID != sessionID {
		return core.RelaySnapshot{}, fmt.Errorf("relay state belongs to session %s, not %s", snapshot.SessionID, sessionID)
	}
	if err := core.ValidateRelaySnapshotFrontiers(&snapshot); err != nil {
		return core.RelaySnapshot{}, err
	}
	originalOrdinal := snapshot.LatestOrdinal
	type journalFile struct {
		path        string
		first, last uint64
	}
	var files []journalFile
	journal := filepath.Join(root, core.RelayJournalDir)
	if relayPathExists(journal) {
		paths, err := relayDBSortedEntries(journal)
		if err != nil {
			return core.RelaySnapshot{}, err
		}
		for _, path := range paths {
			if filepath.Base(path) != core.RelayActiveSegment && filepath.Ext(path) != ".gz" {
				continue
			}
			var first, last *uint64
			if _, err := visitRelayJournalFile(path, JournalReadModeStrict, func(event core.RelayEvent, _ int) (bool, error) {
				if first == nil {
					ordinal := event.Ordinal
					first = &ordinal
				}
				ordinal := event.Ordinal
				last = &ordinal
				return false, nil
			}); err != nil {
				return core.RelaySnapshot{}, err
			}
			if first != nil && last != nil {
				files = append(files, journalFile{path, *first, *last})
			}
		}
	}
	ordinal := snapshot.RetainedThrough()
	digest := snapshot.RetainedDigest()
	last := ordinal
	for _, file := range files {
		last = max(last, file.last)
	}
	for ordinal < last {
		if ordinal == ^uint64(0) {
			return core.RelaySnapshot{}, errors.New("relay event ordinal exhausted")
		}
		wanted := ordinal + 1
		// The file reaching furthest wins, the active one over a sealed copy
		// that ends at the same ordinal; among equals the last listed.
		var chosen *journalFile
		for index := range files {
			candidate := &files[index]
			if candidate.first > wanted || candidate.last < wanted {
				continue
			}
			if chosen == nil || candidate.last > chosen.last ||
				(candidate.last == chosen.last && relayDBIsActive(candidate.path) >= relayDBIsActive(chosen.path)) {
				chosen = candidate
			}
		}
		if chosen == nil {
			return core.RelaySnapshot{}, errors.New("relay journal gap")
		}
		boundary := ordinal
		boundaryVerified := chosen.first == wanted
		if _, err := visitRelayJournalFile(chosen.path, JournalReadModeStrict, func(event core.RelayEvent, _ int) (bool, error) {
			if event.Ordinal < boundary {
				return false, nil
			}
			if event.Ordinal == boundary {
				if event.Digest != digest {
					return false, errors.New("overlapping journal boundary conflicts")
				}
				boundaryVerified = true
				return false, nil
			}
			if !boundaryVerified {
				return false, errors.New("overlapping journal is missing its boundary")
			}
			if err := core.ValidateRelayEvent(ordinal, digest, &event); err != nil {
				return false, err
			}
			ordinal = event.Ordinal
			digest = event.Digest
			if event.Ordinal == originalOrdinal && event.Digest != snapshot.LatestDigest {
				return false, errors.New("snapshot frontier digest conflicts")
			}
			if event.Ordinal > originalOrdinal {
				if _, isUpdate := event.Observation.(core.RelayObservationSessionUpdate); core.ObservationChangesState(event.Observation) || isUpdate {
					snapshot.IdleSinceMs = nil
					snapshot.ActivityWasIdle = nil
				}
				if err := core.ApplyRelayEvent(&snapshot, &event); err != nil {
					return false, err
				}
			}
			payload, err := core.SerdeJSON(&event)
			if err != nil {
				return false, err
			}
			_, err = tx.Exec("INSERT INTO outbox_events VALUES(?1,?2,?3,?4,?5,?6,?7)",
				event.Ordinal, event.Format, event.PreviousDigest, event.Digest, event.RecordedAtMs, event.CommandID, payload)
			return false, err
		}); err != nil {
			return core.RelaySnapshot{}, err
		}
		if ordinal != chosen.last {
			return core.RelaySnapshot{}, errors.New("relay journal ended before its declared frontier")
		}
	}
	if ordinal < originalOrdinal {
		return core.RelaySnapshot{}, errors.New("snapshot frontier ahead of journal")
	}
	if err := core.ValidateRelaySnapshotFrontiers(&snapshot); err != nil {
		return core.RelaySnapshot{}, err
	}
	return snapshot, nil
}

func relayDBIsActive(path string) int {
	if filepath.Base(path) == core.RelayActiveSegment {
		return 1
	}
	return 0
}

// relayDBOpenOrMigrate opens the root's relay database, importing the legacy
// snapshot, journal or restore seed into it first when the database is
// missing, incomplete, or was imported from something else. A complete
// database is the authority over a legacy file that still matches what it
// was imported from.
func relayDBOpenOrMigrate(root, sessionID string) (*relayDB, core.RelaySnapshot, error) {
	statePath := filepath.Join(root, core.RelayStateFile)
	seedPath := filepath.Join(root, core.RestoredRelaySeedFile)
	dbPath := filepath.Join(root, core.RelayDBFile)
	state := relayDBStateMissing
	if relayPathExists(statePath) {
		content, err := os.ReadFile(statePath)
		if err != nil {
			return nil, core.RelaySnapshot{}, err
		}
		header, err := jsonvalue.Parse(content)
		if err != nil {
			return nil, core.RelaySnapshot{}, err
		}
		var version uint64
		found := false
		if object, ok := header.(jsonvalue.Object); ok {
			if value, has := object.Get("format_version"); has {
				switch number := value.(type) {
				case int64:
					if number >= 0 {
						version, found = uint64(number), true
					}
				case uint64:
					version, found = number, true
				}
			}
		}
		if !found {
			return nil, core.RelaySnapshot{}, errors.New("missing relay state version")
		}
		if version == relayDBDowngradeFenceVersion {
			state = relayDBStateFence
		} else {
			if version > uint64(core.RelayStateVersion) {
				return nil, core.RelaySnapshot{}, fmt.Errorf("relay state schema %d is newer than supported schema %d", version, core.RelayStateVersion)
			}
			state = relayDBStateLegacy
		}
	}
	seed := relayPathExists(seedPath)
	source := relayDBSourceNone
	switch {
	case state == relayDBStateLegacy:
		source = relayDBSourceLegacy
	case seed:
		source = relayDBSourceSeed
	}
	mayReinitialize := source != relayDBSourceNone || state == relayDBStateMissing
	var existing *relayDBConnection
	if relayPathExists(dbPath) {
		conn, err := relayDBOpenConnection(root)
		switch {
		case err == nil:
			existing = conn
		case mayReinitialize:
			slog.Warn(fmt.Sprintf("discarding unreadable partial relay database while recovery source exists: %v", err),
				"session_id", sessionID, "root", root)
		default:
			return nil, core.RelaySnapshot{}, err
		}
	}
	complete := false
	var storedDigest *string
	if existing != nil {
		version, migrationState, digest, present, err := relayDBProbe(existing)
		switch {
		case err == nil && present:
			if version != 1 {
				existing.Close()
				return nil, core.RelaySnapshot{}, fmt.Errorf("unsupported relay database schema %d", version)
			}
			if migrationState != "complete" && migrationState != "in_progress" {
				existing.Close()
				return nil, core.RelaySnapshot{}, fmt.Errorf("unknown relay database migration state %s", migrationState)
			}
			complete = migrationState == "complete"
			storedDigest = digest
		case err == nil:
		case mayReinitialize:
			slog.Warn(fmt.Sprintf("discarding corrupt partial relay database while recovery source exists: %v", err),
				"session_id", sessionID, "root", root)
		default:
			existing.Close()
			return nil, core.RelaySnapshot{}, err
		}
	}
	var sourceHash *string
	if source != relayDBSourceNone {
		hash, err := relayDBSourceDigest(root, source == relayDBSourceSeed)
		if err != nil {
			if existing != nil {
				existing.Close()
			}
			return nil, core.RelaySnapshot{}, err
		}
		sourceHash = &hash
	}
	keep := false
	switch {
	case complete && sourceHash != nil:
		keep = storedDigest != nil && *storedDigest == *sourceHash
	case complete:
		keep = true
	}
	if keep {
		snapshot, err := relayDBLoadSnapshot(existing)
		if err != nil {
			existing.Close()
			return nil, core.RelaySnapshot{}, err
		}
		if snapshot.SessionID != sessionID {
			existing.Close()
			return nil, core.RelaySnapshot{}, fmt.Errorf("relay state belongs to session %s, not %s", snapshot.SessionID, sessionID)
		}
		if err := relayDBFinishCleanup(root, state, source); err != nil {
			existing.Close()
			return nil, core.RelaySnapshot{}, err
		}
		committed := snapshot.Clone()
		return &relayDB{root: root, conn: existing, committed: &committed}, snapshot, nil
	}
	if source == relayDBSourceNone && state == relayDBStateFence {
		if existing != nil {
			existing.Close()
		}
		return nil, core.RelaySnapshot{}, errors.New("relay database missing or incomplete with downgrade fence and no recovery source")
	}
	if existing != nil {
		existing.Close()
	}
	for _, name := range []string{core.RelayDBFile, core.RelayDBWALFile, core.RelayDBSHMFile, core.RelayDBJournalFile} {
		if err := os.Remove(filepath.Join(root, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, core.RelaySnapshot{}, err
		}
	}
	conn, err := relayDBOpenConnection(root)
	if err != nil {
		return nil, core.RelaySnapshot{}, err
	}
	fail := func(err error) (*relayDB, core.RelaySnapshot, error) {
		conn.Close()
		return nil, core.RelaySnapshot{}, err
	}
	tx, err := conn.begin(true)
	if err != nil {
		return fail(err)
	}
	rollback := func(err error) (*relayDB, core.RelaySnapshot, error) {
		_ = tx.Rollback()
		return fail(err)
	}
	if err := relayDBCreateSchema(tx); err != nil {
		return rollback(err)
	}
	var snapshot core.RelaySnapshot
	switch source {
	case relayDBSourceLegacy:
		snapshot, err = relayDBReadLegacy(root, sessionID, tx)
	case relayDBSourceSeed:
		snapshot, err = restoredRelaySnapshot(root, sessionID)
	default:
		snapshot = core.NewRelaySnapshot(sessionID)
	}
	if err != nil {
		return rollback(err)
	}
	if _, err := tx.Exec("INSERT INTO meta VALUES(1,1,'in_progress',?1,?2,?3,?4,?5,?6,?7,?8,?9)",
		sourceHash, snapshot.StoreID, snapshot.SessionID, snapshot.LatestOrdinal, snapshot.LatestDigest,
		snapshot.AcknowledgedThrough, snapshot.AcknowledgedDigest, snapshot.RecoveryFloorOrdinal, snapshot.RecoveryFloorDigest); err != nil {
		return rollback(err)
	}
	if err := relayDBPersistSnapshotDiff(tx, nil, &snapshot); err != nil {
		return rollback(err)
	}
	if _, err := tx.Exec("UPDATE meta SET migration_state='complete' WHERE id=1"); err != nil {
		return rollback(err)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return rollback(fmt.Errorf("worker root %s is missing", root))
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	var busy, logFrames, checkpointed int64
	if err := conn.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fail(err)
	}
	if busy != 0 {
		return fail(errors.New("relay database checkpoint was blocked"))
	}
	if err := core.SyncDirectory(root); err != nil {
		return fail(err)
	}
	if err := relayDBFinishCleanup(root, state, source); err != nil {
		return fail(err)
	}
	committed := snapshot.Clone()
	return &relayDB{root: root, conn: conn, committed: &committed}, snapshot, nil
}

// relayDBProbe reads the database's meta row: its schema version, migration
// state and import source digest. present is false for a database with no
// meta row.
func relayDBProbe(conn *relayDBConnection) (version uint32, state string, digest *string, present bool, err error) {
	var hasMeta bool
	if err = conn.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='meta')").Scan(&hasMeta); err != nil {
		return
	}
	if !hasMeta {
		return
	}
	err = conn.QueryRow("SELECT schema_version,migration_state,import_source_digest FROM meta WHERE id=1").Scan(&version, &state, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil, false, nil
	}
	present = err == nil
	return
}

// relayDBFinishCleanup removes what the import made redundant and fences
// relay-state.json, so no older worker reads the legacy files.
func relayDBFinishCleanup(root string, state relayDBStateFile, source relayDBSource) error {
	seed := filepath.Join(root, core.RestoredRelaySeedFile)
	if source == relayDBSourceLegacy && relayPathExists(seed) {
		if err := os.Remove(seed); err != nil {
			return err
		}
		if err := core.SyncDirectory(root); err != nil {
			return err
		}
	}
	if state != relayDBStateFence {
		if err := core.AtomicWriteExisting(filepath.Join(root, core.RelayStateFile), []byte(relayDBFence)); err != nil {
			return err
		}
	}
	if source == relayDBSourceSeed && relayPathExists(seed) {
		if err := os.Remove(seed); err != nil {
			return err
		}
	}
	journal := filepath.Join(root, core.RelayJournalDir)
	if relayPathExists(journal) {
		if err := os.RemoveAll(journal); err != nil {
			return err
		}
	}
	return core.SyncDirectory(root)
}
