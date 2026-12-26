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
	"math"
	"os"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"
	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// relayDBStagingFile is the database a replacement is built in, renamed over
// relay.db only once it is complete.
const relayDBStagingFile = "relay.db.new"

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
	// relayDBSourceLegacyState is a legacy relay-state.json and its journal.
	relayDBSourceLegacyState
	// relayDBSourceSeed is a restore seed, with whatever journal sits beside
	// it.
	relayDBSourceSeed
	// relayDBSourceJournalOnly is a legacy journal with no snapshot.
	relayDBSourceJournalOnly
)

// relayDBSourceDigest hashes the files an import reads, so a later open can
// tell that the source it imported from has not changed.
func relayDBSourceDigest(root string, source relayDBSource) (string, error) {
	hash := sha256.New()
	hashFile := func(path string, includeLength bool) error {
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close() //nolint:errcheck // read-only handle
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
	switch source {
	case relayDBSourceLegacyState:
		hash.Write([]byte("state\x00"))
		if err := hashFile(filepath.Join(root, core.RelayStateFile), true); err != nil {
			return "", err
		}
	case relayDBSourceSeed:
		hash.Write([]byte("seed\x00"))
		if err := hashFile(filepath.Join(root, core.RestoredRelaySeedFile), true); err != nil {
			return "", err
		}
	case relayDBSourceJournalOnly:
		hash.Write([]byte("journal\x00"))
	case relayDBSourceNone:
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
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// relayDBHasLegacyJournal is whether the root holds a legacy journal file.
func relayDBHasLegacyJournal(root string) (bool, error) {
	dir := filepath.Join(root, core.RelayJournalDir)
	if !relayPathExists(dir) {
		return false, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() &&
			(entry.Name() == core.RelayActiveSegment || filepath.Ext(path) == ".gz") {
			return true, nil
		}
	}
	return false, nil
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

// relayDBIsCorrupt is whether err says the file is not a database or is
// corrupt (SQLITE_NOTADB, SQLITE_CORRUPT): the only failures that justify
// replacing an existing relay.db. A busy or locked database has another owner
// and an unreadable one may be fine; both fail loudly.
func relayDBIsCorrupt(err error) bool {
	var failure *sqlite.Error
	if !errors.As(err, &failure) {
		return false
	}
	switch failure.Code() & 0xff {
	case sqlite3.SQLITE_NOTADB, sqlite3.SQLITE_CORRUPT:
		return true
	}
	return false
}

func relayDBRemoveFileIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func relayDBRemoveStagingFiles(root string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := relayDBRemoveFileIfPresent(filepath.Join(root, relayDBStagingFile+suffix)); err != nil {
			return err
		}
	}
	return nil
}

// relayDBJournalFile is a journal file and the first and last ordinal it holds.
type relayDBJournalFile struct {
	path        string
	first, last uint64
}

// relayDBScanJournalFiles reads each journal file's range, leaving out the
// files that end at or below neededFloor. A sealed segment's range comes from
// its name, so an obsolete one is never opened, damaged or not.
func relayDBScanJournalFiles(root string, neededFloor uint64) ([]relayDBJournalFile, error) {
	var files []relayDBJournalFile
	journal := filepath.Join(root, core.RelayJournalDir)
	if !relayPathExists(journal) {
		return files, nil
	}
	paths, err := relayDBSortedEntries(journal)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		if filepath.Base(path) != core.RelayActiveSegment {
			if filepath.Ext(path) == ".gz" {
				span, err := sealedRelayJournalMetadata(path)
				if err != nil {
					return nil, err
				}
				if span.fileLastOrdinal > neededFloor {
					files = append(files, relayDBJournalFile{path, span.fileFirstOrdinal, span.fileLastOrdinal})
				}
			}
			continue
		}
		var first, last *uint64
		if err := visitRelayJournalFile(path, func(event core.RelayEvent, _ int) (bool, error) {
			if first == nil {
				ordinal := event.Ordinal
				first = &ordinal
			}
			ordinal := event.Ordinal
			last = &ordinal
			return false, nil
		}); err != nil {
			return nil, err
		}
		if first != nil && last != nil && *last > neededFloor {
			files = append(files, relayDBJournalFile{path, *first, *last})
		}
	}
	return files, nil
}

// relayDBWalkJournalRange hands each event after the start cursor, up to
// targetLast, to onEvent, validating continuity, and returns the cursor it
// reached. The file reaching furthest serves each ordinal, the active one
// over a sealed copy that ends at the same ordinal; among equals the last
// listed.
func relayDBWalkJournalRange(files []relayDBJournalFile, startOrdinal uint64, startDigest string, targetLast uint64, onEvent func(core.RelayEvent) error) (uint64, string, error) {
	ordinal := startOrdinal
	digest := startDigest
	for ordinal < targetLast {
		if ordinal == ^uint64(0) {
			return 0, "", errors.New("relay event ordinal exhausted")
		}
		wanted := ordinal + 1
		var chosen *relayDBJournalFile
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
			return 0, "", errors.New("relay journal gap")
		}
		boundary := ordinal
		boundaryVerified := chosen.first == wanted
		if err := visitRelayJournalFile(chosen.path, func(event core.RelayEvent, _ int) (bool, error) {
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
			if err := onEvent(event); err != nil {
				return false, err
			}
			return ordinal >= targetLast, nil
		}); err != nil {
			return 0, "", err
		}
		if ordinal != min(chosen.last, targetLast) {
			return 0, "", errors.New("relay journal ended before its declared frontier")
		}
	}
	return ordinal, digest, nil
}

func relayDBIsActive(path string) int {
	if filepath.Base(path) == core.RelayActiveSegment {
		return 1
	}
	return 0
}

// relayDBReadLegacy reads the legacy snapshot, upgrades it to the current
// schema and replays its journal over it, copying every retained event into
// the outbox, and recovers the evidence only the journal still holds.
func relayDBReadLegacy(root, sessionID string, source relayDBSource, tx relayDBExecer) (core.RelaySnapshot, error) {
	var snapshot core.RelaySnapshot
	var err error
	switch source {
	case relayDBSourceLegacyState:
		snapshot, err = readRelaySnapshot(filepath.Join(root, core.RelayStateFile))
		if err != nil {
			return core.RelaySnapshot{}, err
		}
		if snapshot.FormatVersion > core.RelayStateVersion {
			return core.RelaySnapshot{}, fmt.Errorf("relay state schema %d is newer than supported schema %d", snapshot.FormatVersion, core.RelayStateVersion)
		}
		if snapshot.SessionID != sessionID {
			return core.RelaySnapshot{}, fmt.Errorf("relay state belongs to session %s, not %s", snapshot.SessionID, sessionID)
		}
		upgradeRelaySnapshot(&snapshot)
	case relayDBSourceSeed:
		snapshot, err = restoredRelaySnapshot(root, sessionID)
		if err != nil {
			return core.RelaySnapshot{}, err
		}
	default:
		snapshot = core.NewRelaySnapshot(sessionID)
	}
	if _, err := snapshot.CompactTerminalCommands(); err != nil {
		return core.RelaySnapshot{}, err
	}
	if err := core.ValidateRelaySnapshotFrontiers(&snapshot); err != nil {
		return core.RelaySnapshot{}, err
	}
	originalOrdinal := snapshot.LatestOrdinal
	upgradingNative := snapshot.NativeSessionID != nil && snapshot.NativeUseEvidence == nil
	initialMissingQuestions := missingLegacyElicitations(&snapshot)
	upgradingQuestions := len(initialMissingQuestions) != 0
	neededFloor := snapshot.RetainedThrough()
	if upgradingNative || upgradingQuestions {
		neededFloor = min(snapshot.AcknowledgedThrough, snapshot.RecoveryFloorOrdinal)
	}
	files, err := relayDBScanJournalFiles(root, neededFloor)
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	retainedThrough := snapshot.RetainedThrough()
	retainedDigest := snapshot.RetainedDigest()
	for _, frontier := range []struct {
		name    string
		ordinal uint64
		digest  string
	}{
		{"snapshot", snapshot.LatestOrdinal, snapshot.LatestDigest},
		{"acknowledgement", snapshot.AcknowledgedThrough, snapshot.AcknowledgedDigest},
		{"recovery floor", snapshot.RecoveryFloorOrdinal, snapshot.RecoveryFloorDigest},
	} {
		if frontier.ordinal == retainedThrough && frontier.digest != retainedDigest {
			return core.RelaySnapshot{}, fmt.Errorf("relay %s digest conflicts with retained frontier", frontier.name)
		}
	}
	last := retainedThrough
	for _, file := range files {
		last = max(last, file.last)
	}
	if last < originalOrdinal {
		return core.RelaySnapshot{}, errors.New("snapshot frontier ahead of journal")
	}
	recoveredQuestions := map[string]core.ElicitationRequest{}
	// Phase A: pre-snapshot retained history (retainedThrough..=originalOrdinal).
	// Sealed segments strictly at or before the intact snapshot may be damaged
	// without blocking startup; skip unreadable sealed segments so Attach can
	// resynchronize past the gap to newer readable history.
	cursor := retainedThrough
	type validEvent struct {
		ordinal uint64
		digest  string
	}
	previousValid := &validEvent{retainedThrough, retainedDigest}
	for cursor < originalOrdinal {
		if cursor == math.MaxUint64 {
			return core.RelaySnapshot{}, errors.New("relay event ordinal exhausted")
		}
		wanted := cursor + 1
		var chosen *relayDBJournalFile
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
		isSealedHistorical := relayDBIsActive(chosen.path) == 0 && chosen.last <= originalOrdinal
		spanEnd := min(chosen.last, originalOrdinal)
		readSpan := func() ([]core.RelayEvent, error) {
			boundary := cursor
			boundaryVerified := chosen.first == wanted || previousValid == nil
			var expected *validEvent
			if previousValid != nil {
				copied := *previousValid
				expected = &copied
			}
			var collected []core.RelayEvent
			if err := visitRelayJournalFile(chosen.path, func(event core.RelayEvent, _ int) (bool, error) {
				if event.Ordinal < boundary {
					return false, nil
				}
				if event.Ordinal == boundary {
					if expected != nil && event.Digest != expected.digest {
						return false, errors.New("overlapping journal boundary conflicts")
					}
					boundaryVerified = true
					return false, nil
				}
				if event.Ordinal > originalOrdinal {
					return true, nil
				}
				if !boundaryVerified {
					return false, errors.New("overlapping journal is missing its boundary")
				}
				if expected != nil {
					if err := core.ValidateRelayEvent(expected.ordinal, expected.digest, &event); err != nil {
						return false, err
					}
				} else if err := core.ValidateRelayEventSelf(&event); err != nil {
					return false, err
				}
				expected = &validEvent{event.Ordinal, event.Digest}
				collected = append(collected, event)
				return event.Ordinal >= spanEnd, nil
			}); err != nil {
				return nil, err
			}
			if len(collected) == 0 || collected[len(collected)-1].Ordinal != spanEnd {
				return nil, errors.New("relay journal ended before its declared frontier")
			}
			return collected, nil
		}
		events, err := readSpan()
		switch {
		case err == nil:
			for index := range events {
				event := &events[index]
				if event.Ordinal == originalOrdinal && event.Digest != snapshot.LatestDigest {
					return core.RelaySnapshot{}, errors.New("snapshot frontier digest conflicts")
				}
				if requested, ok := event.Observation.(core.RelayObservationElicitationRequested); ok && len(initialMissingQuestions) != 0 {
					if _, wanted := initialMissingQuestions[requested.Request.ID]; wanted {
						recoveredQuestions[requested.Request.ID] = requested.Request
					}
				}
				payload, err := core.SerdeJSON(event)
				if err != nil {
					return core.RelaySnapshot{}, err
				}
				if _, err := tx.Exec("INSERT OR IGNORE INTO outbox_events VALUES(?1,?2,?3,?4,?5,?6,?7)",
					event.Ordinal, event.Format, event.PreviousDigest, event.Digest, event.RecordedAtMs, event.CommandID, payload); err != nil {
					return core.RelaySnapshot{}, err
				}
				previousValid = &validEvent{event.Ordinal, event.Digest}
			}
		case isSealedHistorical:
			slog.Warn("skipping unreadable historical sealed relay segment during SQLite migration",
				"session_id", snapshot.SessionID, "path", chosen.path, "first", chosen.first, "end", chosen.last,
				"error", err.Error())
			previousValid = nil
		default:
			return core.RelaySnapshot{}, err
		}
		cursor = spanEnd
	}
	// Phase B: the unpersisted crash tail (above originalOrdinal) replays
	// strictly.
	if last > originalOrdinal {
		// A mode change accepted outside the queue by an older worker may
		// start in the tail, and a start requires a queue entry.
		adoptUnqueuedQueueCommands(&snapshot)
		latestDigest := snapshot.LatestDigest
		if _, _, err := relayDBWalkJournalRange(files, originalOrdinal, latestDigest, last, func(event core.RelayEvent) error {
			if requested, ok := event.Observation.(core.RelayObservationElicitationRequested); ok && len(initialMissingQuestions) != 0 {
				if _, wanted := initialMissingQuestions[requested.Request.ID]; wanted {
					recoveredQuestions[requested.Request.ID] = requested.Request
				}
			}
			_, stateful := core.RelayObservationStateful(event.Observation)
			if _, isUpdate := event.Observation.(core.RelayObservationSessionUpdate); stateful || isUpdate {
				snapshot.IdleSinceMs = nil
				snapshot.ActivityWasIdle = nil
			}
			if err := core.ApplyRelayEvent(&snapshot, &event); err != nil {
				return err
			}
			payload, err := core.SerdeJSON(&event)
			if err != nil {
				return err
			}
			_, err = tx.Exec("INSERT INTO outbox_events VALUES(?1,?2,?3,?4,?5,?6,?7)",
				event.Ordinal, event.Format, event.PreviousDigest, event.Digest, event.RecordedAtMs, event.CommandID, payload)
			return err
		}); err != nil {
			return core.RelaySnapshot{}, err
		}
	}
	migrateLegacyRetryAssessment(&snapshot)
	// Recover pre-v28 native-use evidence and legacy pending questions before
	// cleanup removes the sealed journal segments they depend on.
	needsNativeScan := snapshot.NativeSessionID != nil && snapshot.NativeUseEvidence == nil && !snapshot.NativeSessionUsed &&
		!(snapshot.NativeSessionOpenedOrdinal != nil && *snapshot.NativeSessionOpenedOrdinal > snapshot.RecoveryFloorOrdinal)
	missingQuestions := missingLegacyElicitations(&snapshot)
	for id := range recoveredQuestions {
		if _, missing := missingQuestions[id]; !missing {
			delete(recoveredQuestions, id)
		}
	}
	stillMissingQuestions := false
	for id := range missingQuestions {
		if _, recovered := recoveredQuestions[id]; !recovered {
			stillMissingQuestions = true
		}
	}
	if needsNativeScan || stillMissingQuestions {
		startOrdinal := min(snapshot.AcknowledgedThrough, snapshot.RecoveryFloorOrdinal)
		startDigest := snapshot.RecoveryFloorDigest
		if startOrdinal == snapshot.AcknowledgedThrough {
			startDigest = snapshot.AcknowledgedDigest
		}
		var evidence NativeHistoryEvidence
		_, _, scanErr := relayDBWalkJournalRange(files, startOrdinal, startDigest, snapshot.LatestOrdinal, func(event core.RelayEvent) error {
			if requested, ok := event.Observation.(core.RelayObservationElicitationRequested); ok && stillMissingQuestions {
				if _, wanted := missingQuestions[requested.Request.ID]; wanted {
					if _, known := recoveredQuestions[requested.Request.ID]; !known {
						recoveredQuestions[requested.Request.ID] = requested.Request
					}
				}
			}
			if needsNativeScan {
				evidence.observe(event, snapshot.Dispatches)
			}
			return nil
		})
		if needsNativeScan {
			applyRecoveredNativeHistoryEvidence(&snapshot, evidence, scanErr)
		}
		if len(missingQuestions) != 0 {
			if scanErr != nil {
				slog.Warn("could not read legacy pending question history; preserving recovered and unavailable IDs", "error", scanErr,
					"session_id", snapshot.SessionID)
			}
			applyRecoveredPendingElicitations(&snapshot, missingQuestions, recoveredQuestions)
		}
	} else {
		if len(missingQuestions) != 0 {
			applyRecoveredPendingElicitations(&snapshot, missingQuestions, recoveredQuestions)
		}
		if snapshot.NativeSessionID != nil && snapshot.NativeUseEvidence == nil {
			applyRecoveredNativeHistoryEvidence(&snapshot, NativeHistoryEvidence{}, nil)
		}
	}
	if err := core.ValidateRelaySnapshotFrontiers(&snapshot); err != nil {
		return core.RelaySnapshot{}, err
	}
	return snapshot, nil
}

// relayDBStateFormatVersion is the format_version of the relay-state.json at
// statePath.
func relayDBStateFormatVersion(statePath string) (uint64, error) {
	content, err := os.ReadFile(statePath)
	if err != nil {
		return 0, err
	}
	header, err := jsonvalue.Parse(content)
	if err != nil {
		// Rust reads the state with serde_json, whose error names what it
		// found and where; Parse says only that the text is not a value.
		if serde := core.SerdeJSONValueError(content); serde != nil {
			return 0, serde
		}
		return 0, err
	}
	if object, ok := header.(jsonvalue.Object); ok {
		if value, has := object.Get("format_version"); has {
			switch number := value.(type) {
			case int64:
				if number >= 0 {
					return uint64(number), nil
				}
			case uint64:
				return number, nil
			}
		}
	}
	return 0, errors.New("missing relay state version")
}

// relayDBInspectionSourceDigest is the digest of the legacy source an open
// would import from, or nil when it would import nothing: what a read-only
// inspection compares with the digest the database was imported from.
func relayDBInspectionSourceDigest(root string) (*string, error) {
	state := relayDBStateMissing
	statePath := filepath.Join(root, core.RelayStateFile)
	if relayPathExists(statePath) {
		version, err := relayDBStateFormatVersion(statePath)
		if err != nil {
			return nil, err
		}
		if version == relayDBDowngradeFenceVersion {
			state = relayDBStateFence
		} else {
			state = relayDBStateLegacy
		}
	}
	source := relayDBSourceNone
	switch {
	case state == relayDBStateLegacy:
		source = relayDBSourceLegacyState
	case relayPathExists(filepath.Join(root, core.RestoredRelaySeedFile)):
		source = relayDBSourceSeed
	case state == relayDBStateMissing:
		journal, err := relayDBHasLegacyJournal(root)
		if err != nil {
			return nil, err
		}
		if journal {
			source = relayDBSourceJournalOnly
		}
	}
	if source == relayDBSourceNone {
		return nil, nil
	}
	digest, err := relayDBSourceDigest(root, source)
	if err != nil {
		return nil, err
	}
	return &digest, nil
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
		version, err := relayDBStateFormatVersion(statePath)
		if err != nil {
			return nil, core.RelaySnapshot{}, err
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
		source = relayDBSourceLegacyState
	case seed:
		source = relayDBSourceSeed
	default:
		if state == relayDBStateMissing {
			journal, err := relayDBHasLegacyJournal(root)
			if err != nil {
				return nil, core.RelaySnapshot{}, err
			}
			if journal {
				source = relayDBSourceJournalOnly
			}
		}
	}
	mayRecoverCorruptDB := source != relayDBSourceNone
	var existing *relayDBConnection
	if relayPathExists(dbPath) {
		conn, err := relayDBOpenConnection(root)
		switch {
		case err == nil:
			existing = conn
		case mayRecoverCorruptDB && relayDBIsCorrupt(err):
			slog.Warn("discarding corrupt partial relay database while recovery source exists", "error", err,
				"session_id", sessionID, "root", root)
		default:
			return nil, core.RelaySnapshot{}, err
		}
	}
	complete := false
	var storedDigest *string
	if existing != nil {
		// The schema version is checked before any column only schema 1 has is
		// read, so a newer database that alters `meta` is refused loudly
		// rather than taken for a corrupt partial import.
		discard := func(err error) error {
			if mayRecoverCorruptDB && relayDBIsCorrupt(err) {
				slog.Warn("discarding corrupt partial relay database while recovery source exists", "error", err,
					"session_id", sessionID, "root", root)
				return nil
			}
			existing.Close()
			return err
		}
		version, found, err := relayDBProbeVersion(existing)
		hasSchemaV1Row := false
		switch {
		case err != nil:
			if err := discard(err); err != nil {
				return nil, core.RelaySnapshot{}, err
			}
		case found:
			if version != 1 {
				existing.Close()
				return nil, core.RelaySnapshot{}, fmt.Errorf("unsupported relay database schema %d", version)
			}
			hasSchemaV1Row = true
		}
		if hasSchemaV1Row {
			migrationState, digest, present, err := relayDBProbeState(existing)
			switch {
			case err != nil:
				if err := discard(err); err != nil {
					return nil, core.RelaySnapshot{}, err
				}
			case present:
				if migrationState != "complete" && migrationState != "in_progress" {
					existing.Close()
					return nil, core.RelaySnapshot{}, fmt.Errorf("unknown relay database migration state %s", migrationState)
				}
				complete = migrationState == "complete"
				storedDigest = digest
			}
		}
	}
	var sourceHash *string
	if source != relayDBSourceNone {
		hash, err := relayDBSourceDigest(root, source)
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
		if _, err := existing.Exec(relayDBRatingsSchema); err != nil {
			existing.Close()
			return nil, core.RelaySnapshot{}, err
		}
		if err := relayDBRemoveStagingFiles(root); err != nil {
			existing.Close()
			return nil, core.RelaySnapshot{}, err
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
	// Build and validate the replacement database in a staging file first so
	// any invalid legacy state, seed error, or journal gap leaves an existing
	// committed relay.db intact.
	if err := relayDBRemoveStagingFiles(root); err != nil {
		if existing != nil {
			existing.Close()
		}
		return nil, core.RelaySnapshot{}, err
	}
	stagingPath := filepath.Join(root, relayDBStagingFile)
	snapshot, err := relayDBStageReplacement(root, sessionID, stagingPath, source, sourceHash)
	if err != nil {
		_ = relayDBRemoveStagingFiles(root)
		if existing != nil {
			existing.Close()
		}
		return nil, core.RelaySnapshot{}, err
	}
	if existing != nil {
		existing.Close()
	}
	for _, sidecar := range []string{core.RelayDBWALFile, core.RelayDBSHMFile, core.RelayDBJournalFile} {
		if err := relayDBRemoveFileIfPresent(filepath.Join(root, sidecar)); err != nil {
			return nil, core.RelaySnapshot{}, err
		}
	}
	if err := os.Rename(stagingPath, dbPath); err != nil {
		return nil, core.RelaySnapshot{}, fmt.Errorf("replace %s with %s: %w", dbPath, stagingPath, err)
	}
	if err := core.SyncDirectory(root); err != nil {
		return nil, core.RelaySnapshot{}, err
	}
	conn, err := relayDBOpenConnection(root)
	if err != nil {
		return nil, core.RelaySnapshot{}, err
	}
	if err := relayDBFinishCleanup(root, state, source); err != nil {
		conn.Close()
		return nil, core.RelaySnapshot{}, err
	}
	committed := snapshot.Clone()
	return &relayDB{root: root, conn: conn, committed: &committed}, snapshot, nil
}

// relayDBStageReplacement builds the complete database for the import in the
// staging file and syncs it, and returns the snapshot it holds.
func relayDBStageReplacement(root, sessionID, stagingPath string, source relayDBSource, sourceHash *string) (core.RelaySnapshot, error) {
	staging, err := relayDBOpenConnectionAt(stagingPath)
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	closed := false
	defer func() {
		if !closed {
			staging.Close()
		}
	}()
	tx, err := staging.begin(true)
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	finished := false
	defer func() {
		if !finished {
			_ = tx.Rollback()
		}
	}()
	if err := relayDBCreateSchema(tx); err != nil {
		return core.RelaySnapshot{}, err
	}
	snapshot := core.NewRelaySnapshot(sessionID)
	if source != relayDBSourceNone {
		snapshot, err = relayDBReadLegacy(root, sessionID, source, tx)
	}
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	if _, err := ensureStoreID(&snapshot); err != nil {
		return core.RelaySnapshot{}, err
	}
	if _, err := tx.Exec("INSERT INTO meta VALUES(1,1,'in_progress',?1,?2,?3,?4,?5,?6,?7,?8,?9)",
		sourceHash, snapshot.StoreID, snapshot.SessionID, snapshot.LatestOrdinal, snapshot.LatestDigest,
		snapshot.AcknowledgedThrough, snapshot.AcknowledgedDigest, snapshot.RecoveryFloorOrdinal, snapshot.RecoveryFloorDigest); err != nil {
		return core.RelaySnapshot{}, err
	}
	if _, err := relayDBPersistSnapshotDiff(tx, nil, &snapshot); err != nil {
		return core.RelaySnapshot{}, err
	}
	if _, err := tx.Exec("UPDATE meta SET migration_state='complete' WHERE id=1"); err != nil {
		return core.RelaySnapshot{}, err
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return core.RelaySnapshot{}, fmt.Errorf("worker root %s is missing", root)
	}
	finished = true
	if err := tx.Commit(); err != nil {
		return core.RelaySnapshot{}, err
	}
	var busy, logFrames, checkpointed int64
	if err := staging.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return core.RelaySnapshot{}, err
	}
	if busy != 0 {
		return core.RelaySnapshot{}, errors.New("relay database checkpoint was blocked")
	}
	closed = true
	if err := staging.Close(); err != nil {
		return core.RelaySnapshot{}, err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := relayDBRemoveFileIfPresent(filepath.Join(root, relayDBStagingFile+suffix)); err != nil {
			return core.RelaySnapshot{}, err
		}
	}
	// Opened for writing: on Windows, FlushFileBuffers needs write access.
	file, err := os.OpenFile(stagingPath, os.O_WRONLY, 0)
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	defer file.Close() //nolint:errcheck // opened only to fsync, which is checked; nothing is written through it
	if err := file.Sync(); err != nil {
		return core.RelaySnapshot{}, err
	}
	return snapshot, nil
}

// relayDBProbeVersion reads the database's schema version: PRAGMA
// user_version when it is newer than 1, else the meta row's. found is false
// for a database with no meta row.
func relayDBProbeVersion(conn *relayDBConnection) (version uint32, found bool, err error) {
	var userVersion uint32
	if err = conn.QueryRow("PRAGMA user_version").Scan(&userVersion); err != nil {
		return
	}
	if userVersion > 1 {
		return userVersion, true, nil
	}
	var hasMeta bool
	if err = conn.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='meta')").Scan(&hasMeta); err != nil {
		return
	}
	if !hasMeta {
		return
	}
	err = conn.QueryRow("SELECT schema_version FROM meta WHERE id=1").Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return version, err == nil, err
}

// relayDBProbeState reads the schema-1 columns of the meta row: its
// migration state and import source digest. present is false without a row.
func relayDBProbeState(conn *relayDBConnection) (state string, digest *string, present bool, err error) {
	err = conn.QueryRow("SELECT migration_state,import_source_digest FROM meta WHERE id=1").Scan(&state, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, nil
	}
	return state, digest, err == nil, err
}

// relayDBFinishCleanup removes what the import made redundant and fences
// relay-state.json, so no older worker reads the legacy files.
func relayDBFinishCleanup(root string, state relayDBStateFile, source relayDBSource) error {
	seed := filepath.Join(root, core.RestoredRelaySeedFile)
	if source == relayDBSourceLegacyState && relayPathExists(seed) {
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
		if err := core.SyncDirectory(root); err != nil {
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
