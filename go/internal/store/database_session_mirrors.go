// Port of mj-store/src/database/session_mirrors.rs.

// Published generations of a session's live mirror. A mirror counts as a
// checkpoint: a session that has one is never marked lost.

package store

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SessionMirrorRecord is the published generation of one session's mirror.
type SessionMirrorRecord struct {
	SessionID      string
	Generation     int64
	CaptureOrdinal int64
	PublishedAt    string
	BuildDir       string
	ManifestJSON   string
	// IsSealed: the published generation is the one a lifecycle transition
	// sealed as final.
	IsSealed bool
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
func PublishGeneration(sessionID string, generation int64, captureOrdinal int64, buildDir string, manifestJSON string, isFinal bool) (PublishOutcome, error) {
	return submitDatabaseWrite("publish session mirror", func(connection *Connection) (PublishOutcome, error) {
		return publishWith(connection, sessionID, generation, captureOrdinal, buildDir, manifestJSON, isFinal)
	})
}

func publishWith(connection *Connection, sessionID string, generation int64, captureOrdinal int64, buildDir string, manifestJSON string, isFinal bool) (PublishOutcome, error) {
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
	if _, err := tx.Exec("INSERT INTO session_mirrors (session_id, generation, capture_ordinal, published_at, build_dir, manifest_json) VALUES (?1, ?2, ?3, ?4, ?5, ?6) ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation, capture_ordinal=excluded.capture_ordinal, published_at=excluded.published_at, build_dir=excluded.build_dir, manifest_json=excluded.manifest_json WHERE excluded.generation > session_mirrors.generation",
		sessionID, generation, captureOrdinal, publishedAt, buildDir, manifestJSON); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	published := PublishOutcomePublished{Generation: generation, PublishedAtMs: publishedAtMs}
	if found {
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

// LoadPublishedGeneration is the session's published mirror, if it has one.
func LoadPublishedGeneration(sessionID string) (*SessionMirrorRecord, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	var record SessionMirrorRecord
	err = connection.QueryRow("SELECT m.session_id, m.generation, m.capture_ordinal, m.published_at, m.build_dir, m.manifest_json, EXISTS(SELECT 1 FROM session_mirror_seals s WHERE s.session_id=m.session_id AND s.generation=m.generation) FROM session_mirrors m WHERE m.session_id=?1", sessionID).
		Scan(&record.SessionID, &record.Generation, &record.CaptureOrdinal, &record.PublishedAt, &record.BuildDir, &record.ManifestJSON, &record.IsSealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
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
