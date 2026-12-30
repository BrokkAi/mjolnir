// Port of mj-store/src/database/session_mirrors.rs.

// Published generations of a session's live mirror. A mirror counts as a
// checkpoint: a session that has one is never marked lost.

package store

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SessionMirrorRecord is the published generation of one session's mirror.
type SessionMirrorRecord struct {
	SessionID          string
	Generation         int64
	CaptureOrdinal     int64
	PublishedAt        string
	BuildDir           string
	LegacyManifestJSON string
	manifestSHA256     sql.NullString
	// IsSealed: the published generation is the one a lifecycle transition
	// sealed as final.
	IsSealed bool
	// Capture is the harness and profile whose worker wrote the generation's
	// native history; nil for a generation an older daemon published.
	Capture *MirrorCapture
}

// MirrorCapture is the harness and profile the session named when it
// published a mirror generation. They are the ones whose worker wrote the
// generation's native history: every change of them happens under the
// session's sync exclusion and is saved before a worker that runs under them
// can sync. HarnessKind is the stored text, which can name a harness this
// build no longer supports.
type MirrorCapture struct {
	HarnessKind string
	ProfileID   string
}

// MirrorManifestSHA256 identifies the exact encoded inventory, before any
// filtering for a partial restore.
func MirrorManifestSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return core.LowerHex(sum[:])
}

// ReadManifest verifies the inventory of this particular generation. File
// failures belong to the restore candidate, not the database lookup.
func (m *SessionMirrorRecord) ReadManifest() ([]byte, string, error) {
	return m.ReadManifestAt(core.CurrentDataLayout())
}

func (m *SessionMirrorRecord) ReadManifestAt(layout core.DataLayout) ([]byte, string, error) {
	if !m.manifestSHA256.Valid {
		data := []byte(m.LegacyManifestJSON)
		return data, MirrorManifestSHA256(data), nil
	}
	digest := m.manifestSHA256.String
	if !core.IsLowerHexSha256(digest) {
		return nil, "", errors.New("invalid mirror manifest SHA-256")
	}
	data, err := m.readManifestFile(layout)
	if err != nil {
		return nil, "", fmt.Errorf("read mirror manifest for %s/%s: %w", m.SessionID, m.BuildDir, err)
	}
	if MirrorManifestSHA256(data) != digest {
		return nil, "", errors.New("mirror manifest SHA-256 mismatch")
	}
	return data, digest, nil
}

func validMirrorDirectory(sessionID, build string) bool {
	return core.ValidateWorkerRootFileName(sessionID) == nil && core.ValidateWorkerRootFileName(build) == nil &&
		!strings.EqualFold(build, core.SessionMirrorLiveDir)
}

func (m *SessionMirrorRecord) readManifestFile(layout core.DataLayout) ([]byte, error) {
	if !validMirrorDirectory(m.SessionID, m.BuildDir) {
		return nil, errors.New("invalid mirror directory")
	}
	root, err := core.ConfinedDirOpenRoot(layout.SessionMirrorBuildDir("", ""))
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, fs.ErrNotExist
	}
	defer root.Close() //nolint:errcheck // read-only directory
	build, err := root.OpenDir(filepath.Join(m.SessionID, m.BuildDir))
	if err != nil {
		return nil, err
	}
	if build == nil {
		return nil, fs.ErrNotExist
	}
	defer build.Close() //nolint:errcheck // read-only directory
	data, err := build.ReadBytes("manifest.json")
	if err == nil && data == nil {
		return nil, fs.ErrNotExist
	}
	return data, err
}

func (m *SessionMirrorRecord) Identity() *core.MirrorIdentity {
	if m == nil {
		return nil
	}
	return &core.MirrorIdentity{Generation: m.Generation, BuildDir: m.BuildDir, IsSealed: m.IsSealed}
}

func (m *SessionMirrorRecord) RecoverySHA256(checkpoint *core.CheckpointMetadata) string {
	return m.Identity().RecoverySHA256(checkpoint)
}

// PublishOutcome is the result of publishing a generation: PublishOutcomePublished
// or PublishOutcomeStale.
//
//sumtype:decl
type PublishOutcome interface{ isPublishOutcome() }

// PublishOutcomePublished is a publication that took effect; ReplacedBuildDir
// is the build directory of the generation it replaced, and Generation and
// PublishedAtMs identify the publication that was stored.
type PublishOutcomePublished struct {
	ReplacedBuildDir *string
	RetiredArchive   bool
	Generation       int64
	PublishedAtMs    int64
}

// PublishOutcomeStale is a publication refused because the stored generation
// is the same or newer.
type PublishOutcomeStale struct{}

func (PublishOutcomePublished) isPublishOutcome() {}
func (PublishOutcomeStale) isPublishOutcome()     {}

// PublishGeneration records generation as the session's published mirror
// unless the stored one is the same or newer.
func PublishGeneration(sessionID string, generation int64, captureOrdinal int64, buildDir string, manifestSHA256 string, isFinal bool) (PublishOutcome, error) {
	return PublishGenerationWithArchive(sessionID, generation, captureOrdinal, buildDir, manifestSHA256, isFinal, nil)
}

// PublishGenerationWithArchive retires an observed archive only for an ordinary
// capture known to cover the workspace. Final captures await lifecycle validation.
func PublishGenerationWithArchive(sessionID string, generation, captureOrdinal int64, buildDir, manifestSHA256 string, isFinal bool, archive *core.CheckpointMetadata) (PublishOutcome, error) {
	if !validMirrorDirectory(sessionID, buildDir) {
		return nil, errors.New("invalid mirror directory")
	}
	if !core.IsLowerHexSha256(manifestSHA256) {
		return nil, errors.New("invalid mirror manifest SHA-256")
	}
	return submitDatabaseWrite("publish session mirror", func(connection *Connection) (PublishOutcome, error) {
		return publishWith(connection, sessionID, generation, captureOrdinal, buildDir, manifestSHA256, isFinal, archive)
	})
}

func publishWith(connection *Connection, sessionID string, generation int64, captureOrdinal int64, buildDir string, manifestSHA256 string, isFinal bool, archive *core.CheckpointMetadata) (PublishOutcome, error) {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// A rollback may restart the source before its Running transition clears
	// the intent. Capturing may retry a final sync; later Move phases can
	// retry the destination because no prompt is admitted before Running.
	if !isFinal {
		var intent bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM session_suspend_generations WHERE session_id=?1)", sessionID).Scan(&intent); err != nil {
			return nil, err
		}
		if intent {
			return PublishOutcomeStale{}, nil
		}
	}
	var oldGeneration int64
	var oldBuildDir string
	err = tx.QueryRow("SELECT generation, build_dir FROM session_mirrors WHERE session_id=?1", sessionID).
		Scan(&oldGeneration, &oldBuildDir)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if found && oldGeneration >= generation {
		return PublishOutcomeStale{}, nil
	}
	publishedAtMs := time.Now().UnixMilli()
	publishedAtTime := time.UnixMilli(publishedAtMs)
	if seconds := publishedAtTime.Unix(); seconds < core.ChronoMinUnix || seconds > core.ChronoMaxUnix {
		return nil, errors.New("mirror publication timestamp out of range")
	}
	publishedAt := core.FormatChronoRFC3339(publishedAtTime)
	if _, err := tx.Exec("INSERT INTO session_mirrors (session_id, generation, capture_ordinal, published_at, build_dir, manifest_json, manifest_sha256) VALUES (?1, ?2, ?3, ?4, ?5, '', ?6) ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation, capture_ordinal=excluded.capture_ordinal, published_at=excluded.published_at, build_dir=excluded.build_dir, manifest_json=excluded.manifest_json, manifest_sha256=excluded.manifest_sha256 WHERE excluded.generation > session_mirrors.generation",
		sessionID, generation, captureOrdinal, publishedAt, buildDir, manifestSHA256); err != nil {
		return nil, err
	}
	// The session's stored harness and profile are the ones its worker runs
	// under (see MirrorCapture).
	captured, err := changedRows(tx.Exec("INSERT INTO session_mirror_captures (session_id, generation, harness_kind, profile_id) SELECT session_id, ?2, harness_kind, last_profile FROM sessions WHERE session_id=?1 ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation, harness_kind=excluded.harness_kind, profile_id=excluded.profile_id",
		sessionID, generation))
	if err != nil {
		return nil, err
	}
	if captured != 1 {
		return nil, errors.New("mirror session is missing")
	}
	var retired bool
	if !isFinal && archive != nil {
		retired, err = retireArchive(tx, sessionID, archive, publishedAt)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	published := PublishOutcomePublished{Generation: generation, PublishedAtMs: publishedAtMs, RetiredArchive: retired}
	// Never give cleanup an invalid directory from a damaged prior row.
	if found && validMirrorDirectory(sessionID, oldBuildDir) {
		published.ReplacedBuildDir = &oldBuildDir
	}
	return published, nil
}

// SealPublishedGeneration seals only the currently published generation, in
// the lifecycle owner's transaction. False when generation is no longer the
// published one.
func SealPublishedGeneration(tx Queryer, sessionID string, generation int64) (bool, error) {
	changed, err := changedRows(tx.Exec("INSERT INTO session_mirror_seals (session_id, generation) SELECT session_id, generation FROM session_mirrors WHERE session_id=?1 AND generation=?2 ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation", sessionID, generation))
	return changed != 0, err
}

// SuspendGeneration is the final generation a suspend recorded: Rust's enum
// has the single variant Published, the published generation's number and
// whether it is a history-only capture.
type SuspendGeneration struct {
	Generation  int64
	HistoryOnly bool
}

// RecordSuspendGeneration persists the final publication identity, only while
// the session is closing.
func RecordSuspendGeneration(sessionID string, generation int64, historyOnly bool) error {
	if generation <= 0 {
		return errors.New("invalid suspend generation")
	}
	_, err := submitDatabaseWrite("record suspend generation", func(connection *Connection) (unitResult, error) {
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			return unitResult{}, err
		}
		defer tx.Rollback()
		changed, err := changedRows(tx.Exec("INSERT INTO session_suspend_generations (session_id, generation, history_only) SELECT s.session_id, m.generation, ?3 FROM sessions s JOIN session_mirrors m ON m.session_id=s.session_id WHERE s.session_id=?1 AND s.state IN ('closing','destroying') AND m.generation=?2 ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation, history_only=excluded.history_only", sessionID, generation, historyOnly))
		if err != nil {
			return unitResult{}, err
		}
		if changed != 1 {
			return unitResult{}, errors.New("suspend generation is no longer published or session is not closing")
		}
		return unitResult{}, tx.Commit()
	})
	return err
}

// LoadSuspendGeneration is the generation recorded as the session's final
// publication, if any.
func LoadSuspendGeneration(sessionID string) (*SuspendGeneration, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	var generation int64
	var historyOnly bool
	err = connection.QueryRow("SELECT generation, history_only FROM session_suspend_generations WHERE session_id=?1", sessionID).Scan(&generation, &historyOnly)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Zero was the unpublished intent written by older daemons. Recovery
	// treats it like an absent publication and repeats the capture.
	if generation <= 0 {
		return nil, nil
	}
	return &SuspendGeneration{Generation: generation, HistoryOnly: historyOnly}, nil
}

// MirrorPublication is the generation and time, without the inventory.
type MirrorPublication struct {
	Generation  int64
	PublishedAt string
}

func LoadMirrorPublication(sessionID string) (*MirrorPublication, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	var p MirrorPublication
	err = connection.QueryRow("SELECT generation, published_at FROM session_mirrors WHERE session_id=?1", sessionID).Scan(&p.Generation, &p.PublishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// LoadPublishedGeneration is the session's published mirror, if it has one.
func LoadPublishedGeneration(sessionID string) (*SessionMirrorRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return publishedGenerationWith(connection, sessionID)
}

func publishedGenerationWith(connection Queryer, sessionID string) (*SessionMirrorRecord, error) {
	var record SessionMirrorRecord
	var harness, profile sql.NullString
	err := connection.QueryRow("SELECT m.session_id, m.generation, m.capture_ordinal, m.published_at, m.build_dir, m.manifest_json, m.manifest_sha256, EXISTS(SELECT 1 FROM session_mirror_seals s WHERE s.session_id=m.session_id AND s.generation=m.generation), c.harness_kind, c.profile_id FROM session_mirrors m LEFT JOIN session_mirror_captures c ON c.session_id=m.session_id AND c.generation=m.generation WHERE m.session_id=?1", sessionID).
		Scan(&record.SessionID, &record.Generation, &record.CaptureOrdinal, &record.PublishedAt, &record.BuildDir, &record.LegacyManifestJSON, &record.manifestSHA256, &record.IsSealed, &harness, &profile)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if harness.Valid && profile.Valid {
		record.Capture = &MirrorCapture{HarnessKind: harness.String, ProfileID: profile.String}
	}
	return &record, nil
}

// SessionMirrorBuild is one published build: the session that owns it and
// its directory under the session's mirror directory.
type SessionMirrorBuild struct {
	SessionID string
	BuildDir  string
}

// compareSessionMirrorBuilds orders builds as Rust's BTreeSet of
// (session_id, build_dir) tuples does.
func compareSessionMirrorBuilds(a, b SessionMirrorBuild) int {
	if order := strings.Compare(a.SessionID, b.SessionID); order != 0 {
		return order
	}
	return strings.Compare(a.BuildDir, b.BuildDir)
}

// ReferencedBuildDirs is every published build, in (session, directory)
// order (Rust's BTreeSet).
func ReferencedBuildDirs() ([]SessionMirrorBuild, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return queryMirrorBuilds(connection)
}

func queryMirrorBuilds(connection Queryer) ([]SessionMirrorBuild, error) {
	rows, err := connection.Query("SELECT session_id, build_dir FROM session_mirrors")
	if err != nil {
		return nil, err
	}
	builds := []SessionMirrorBuild{}
	for rows.Next() {
		var build SessionMirrorBuild
		if err := rows.Scan(&build.SessionID, &build.BuildDir); err != nil {
			rows.Close()
			return nil, err
		}
		builds = append(builds, build)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	slices.SortFunc(builds, compareSessionMirrorBuilds)
	return slices.CompactFunc(builds, func(a, b SessionMirrorBuild) bool { return a == b }), nil
}

// SessionMirrorSweepSnapshot is the sessions that exist and the builds that
// are published, read together. Both are sorted and unique (Rust's
// BTreeSets).
type SessionMirrorSweepSnapshot struct {
	Sessions []string
	Builds   []SessionMirrorBuild
}

// ReadSessionMirrorSweepSnapshot reads sweep ownership and publications from
// one database snapshot (Rust's session_mirror_sweep_snapshot).
func ReadSessionMirrorSweepSnapshot() (SessionMirrorSweepSnapshot, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return SessionMirrorSweepSnapshot{}, err
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		return SessionMirrorSweepSnapshot{}, err
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT session_id FROM sessions")
	if err != nil {
		return SessionMirrorSweepSnapshot{}, err
	}
	sessions := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return SessionMirrorSweepSnapshot{}, err
		}
		sessions = append(sessions, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return SessionMirrorSweepSnapshot{}, err
	}
	slices.Sort(sessions)
	sessions = slices.Compact(sessions)
	builds, err := queryMirrorBuilds(tx)
	if err != nil {
		return SessionMirrorSweepSnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return SessionMirrorSweepSnapshot{}, err
	}
	return SessionMirrorSweepSnapshot{Sessions: sessions, Builds: builds}, nil
}

// hasCheckpointWith reports whether the session has either checkpoint form:
// a legacy archive or a published mirror.
func hasCheckpointWith(connection Queryer, sessionID string) (bool, error) {
	var exists bool
	err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM session_checkpoints WHERE session_id=?1 UNION ALL SELECT 1 FROM session_mirrors WHERE session_id=?1)", sessionID).Scan(&exists)
	return exists, err
}

// retireArchive drops only the observed pointer. The startup archive sweep
// owns files, including references held independently by Move and Restart.
// A verified selection may reject even a newer archive. Publication and
// seal instead pass the timestamp of the complete mirror that supersedes it.
func retireArchive(tx Queryer, id string, archive *core.CheckpointMetadata, publishedAt string) (bool, error) {
	if publishedAt != "" {
		published, valid := core.ParseChronoRFC3339(publishedAt)
		created, ok := core.ParseChronoRFC3339(archive.CreatedAt)
		if !valid || !ok || created.After(published) {
			return false, nil
		}
	}
	move, err := loadMoveOperationWith(tx, id)
	if err != nil || move != nil && !move.IsResolved() {
		return false, err
	}
	changed, err := changedRows(tx.Exec(`DELETE FROM session_checkpoints
 WHERE session_id=?1 AND archive_path=?2 AND sha256=?3 AND created_at=?4
 AND NOT EXISTS (SELECT 1 FROM session_restart_intents WHERE session_id=?1)`,
		id, checkpointArchiveBlob(archive.ArchivePath, configuredSessionsRoot()), archive.Sha256, archive.CreatedAt))
	return changed != 0, err
}

// RecoveryRetirement identifies only copies rejected by a restore selection.
// Its zero value leaves both copies alone.
type RecoveryRetirement struct {
	Archive                       *core.CheckpointMetadata
	Mirror                        *SessionMirrorRecord
	OnCommit                      func(id string, archive, mirror bool)
	retiredArchive, retiredMirror bool
	retiredBuild                  string
}

func (r *RecoveryRetirement) apply(tx Queryer, id string) error {
	if r.Archive != nil {
		var err error
		r.retiredArchive, err = retireArchive(tx, id, r.Archive, "")
		if err != nil {
			return err
		}
	}
	m := r.Mirror
	if m == nil {
		return nil
	}
	changed, err := changedRows(tx.Exec("DELETE FROM session_mirrors WHERE session_id=?1 AND generation=?2 AND build_dir=?3", id, m.Generation, m.BuildDir))
	if err != nil || changed == 0 {
		return err
	}
	if _, err := tx.Exec("DELETE FROM session_suspend_generations WHERE session_id=?1", id); err != nil {
		return err
	}
	r.retiredMirror = true
	if validMirrorDirectory(id, m.BuildDir) {
		r.retiredBuild = m.BuildDir
	}
	return nil
}

// finish runs on the caller after the writer has acknowledged the commit,
// while the lifecycle still holds the session's sync exclusion.
func (r RecoveryRetirement) finish(id string, commitErr error) error {
	if commitErr != nil {
		return commitErr
	}
	if r.OnCommit != nil && (r.retiredArchive || r.retiredMirror) {
		r.OnCommit(id, r.retiredArchive, r.retiredMirror)
	}
	if r.retiredBuild != "" {
		if err := os.RemoveAll(core.CurrentDataLayout().SessionMirrorBuildDir(id, r.retiredBuild)); err != nil {
			slog.Warn("retired mirror cleanup failed; startup sweep will retry", "session_id", id, "build", r.retiredBuild, "error", err)
		}
	}
	return nil
}
