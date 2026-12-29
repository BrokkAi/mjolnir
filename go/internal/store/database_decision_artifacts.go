package store

import (
	"database/sql"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// DecisionArtifactJob is an image copy still to make: the row that waits for
// it, the session whose working directory holds the file, and the path the
// agent wrote.
type DecisionArtifactJob struct {
	ArtifactID, SessionID, DecisionID, SourcePath string
}

// ErrDecisionArtifactNotFound is the answer for an artifact that is not ready
// or does not belong to the session and card named.
var ErrDecisionArtifactNotFound = errors.New("decision artifact not found")

// readDecisionArtifacts is the metadata of a card's image copies in creation
// order. It never reads the bytes: they are the last column of the row.
func readDecisionArtifacts(q Queryer, decisionID string) ([]core.DecisionArtifact, error) {
	rows, err := q.Query(`SELECT artifact_id,status,mime_type,width,height,error FROM decision_artifacts WHERE decision_id=?1 ORDER BY rowid ASC`, decisionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var artifacts []core.DecisionArtifact
	for rows.Next() {
		var a core.DecisionArtifact
		if err := rows.Scan(&a.ArtifactID, &a.Status, &a.MimeType, &a.Width, &a.Height, &a.Error); err != nil {
			return nil, err
		}
		artifacts = append(artifacts, a)
	}
	return artifacts, rows.Err()
}

// insertDecisionArtifacts stores a pending row for each image a write added
// to an open card, in the write's transaction.
func insertDecisionArtifacts(tx *Transaction, decisionID string, sources []core.DecisionArtifactSource, nowMs int64) (bool, error) {
	for _, source := range sources {
		if _, err := tx.Exec(`INSERT INTO decision_artifacts(artifact_id,decision_id,source_path,status,created_at_ms) VALUES (?1,?2,?3,?4,?5)`,
			source.ArtifactID, decisionID, source.Path, core.DecisionArtifactStatusPending, nowMs); err != nil {
			return false, err
		}
	}
	return len(sources) > 0, nil
}

// settleDecisionArtifactWith moves a pending copy to its end state. A closed
// card has no row left (the close deleted it), so a late completion matches
// nothing. It reports whether the row changed; only then is the card stamped
// as written, so readers re-read it.
func settleDecisionArtifactWith(conn *Connection, artifactID, update string, args ...any) (bool, error) {
	return decisionTx(conn, func(tx *Transaction) (bool, error) {
		var decisionID string
		err := tx.QueryRow(update, append([]any{artifactID}, args...)...).Scan(&decisionID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, stampDecisionChange(tx, decisionID)
	})
}

const (
	completeDecisionArtifactSQL = `UPDATE decision_artifacts SET status='ready',mime_type=?2,width=?3,height=?4,bytes=?5,error='' WHERE artifact_id=?1 AND status='pending' RETURNING decision_id`
	failDecisionArtifactSQL     = `UPDATE decision_artifacts SET status='failed',error=?2 WHERE artifact_id=?1 AND status='pending' RETURNING decision_id`
)

// CompleteDecisionArtifact stores the optimized copy of a pending image.
func CompleteDecisionArtifact(artifactID, mimeType string, width, height int, data []byte) (bool, error) {
	return submitDatabaseWrite("complete decision artifact", func(conn *Connection) (bool, error) {
		return completeDecisionArtifactWith(conn, artifactID, mimeType, width, height, data)
	})
}

func completeDecisionArtifactWith(conn *Connection, artifactID, mimeType string, width, height int, data []byte) (bool, error) {
	return settleDecisionArtifactWith(conn, artifactID, completeDecisionArtifactSQL, mimeType, width, height, data)
}

// FailDecisionArtifact records why a pending image could not be copied.
func FailDecisionArtifact(artifactID, reason string) (bool, error) {
	return submitDatabaseWrite("fail decision artifact", func(conn *Connection) (bool, error) {
		return failDecisionArtifactWith(conn, artifactID, reason)
	})
}

func failDecisionArtifactWith(conn *Connection, artifactID, reason string) (bool, error) {
	return settleDecisionArtifactWith(conn, artifactID, failDecisionArtifactSQL, reason)
}

// LoadDecisionArtifact reads the bytes and MIME type of a ready copy. All
// three IDs must match: the card's session is read from the card, so a
// session cannot name another session's image.
func LoadDecisionArtifact(sessionID, decisionID, artifactID string) ([]byte, string, error) {
	conn, err := openReader(DatabasePath())
	if err != nil {
		return nil, "", err
	}
	defer conn.Close()
	return loadDecisionArtifactWith(conn, sessionID, decisionID, artifactID)
}

func loadDecisionArtifactWith(q Queryer, sessionID, decisionID, artifactID string) ([]byte, string, error) {
	var data []byte
	var mimeType string
	err := q.QueryRow(`SELECT a.mime_type,a.bytes FROM decision_artifacts a JOIN decision_cards d ON d.decision_id=a.decision_id
 WHERE a.artifact_id=?1 AND a.decision_id=?2 AND d.session_id=?3 AND d.status='open' AND a.status='ready'`, artifactID, decisionID, sessionID).Scan(&mimeType, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrDecisionArtifactNotFound
	}
	if err != nil {
		return nil, "", err
	}
	return data, mimeType, nil
}

// SweepDecisionArtifacts drops copies no open card holds at daemon startup.
func SweepDecisionArtifacts() error {
	_, err := submitDatabaseWrite("sweep decision artifacts", sweepDecisionArtifactsWith)
	return err
}

func sweepDecisionArtifactsWith(conn *Connection) (struct{}, error) {
	_, err := conn.Exec(`DELETE FROM decision_artifacts WHERE NOT EXISTS
 (SELECT 1 FROM decision_cards d WHERE d.decision_id=decision_artifacts.decision_id AND d.status='open')`)
	return struct{}{}, err
}

// PendingDecisionArtifactSessions lists sessions in order of their oldest pending image.
func PendingDecisionArtifactSessions() ([]string, error) {
	conn, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return pendingDecisionArtifactSessionsWith(conn)
}

func pendingDecisionArtifactSessionsWith(q Queryer) ([]string, error) {
	return queryTextColumn(q, `SELECT d.session_id FROM decision_artifacts a
 JOIN decision_cards d ON d.decision_id=a.decision_id
 WHERE a.status='pending' AND d.status='open'
 GROUP BY d.session_id ORDER BY MIN(a.rowid) ASC`)
}

// NextPendingDecisionArtifactForSession returns the session's oldest outstanding copy.
func NextPendingDecisionArtifactForSession(sessionID string) (DecisionArtifactJob, bool, error) {
	conn, err := openReader(DatabasePath())
	if err != nil {
		return DecisionArtifactJob{}, false, err
	}
	defer conn.Close()
	return nextPendingDecisionArtifactWith(conn, sessionID)
}

func nextPendingDecisionArtifactWith(q Queryer, sessionID string) (DecisionArtifactJob, bool, error) {
	var job DecisionArtifactJob
	err := q.QueryRow(`SELECT a.artifact_id,d.session_id,a.decision_id,a.source_path FROM decision_artifacts a
 JOIN decision_cards d ON d.decision_id=a.decision_id WHERE d.session_id=?1 AND a.status='pending' AND d.status='open' ORDER BY a.rowid ASC LIMIT 1`, sessionID).Scan(&job.ArtifactID, &job.SessionID, &job.DecisionID, &job.SourcePath)
	if errors.Is(err, sql.ErrNoRows) {
		return job, false, nil
	}
	return job, err == nil, err
}
