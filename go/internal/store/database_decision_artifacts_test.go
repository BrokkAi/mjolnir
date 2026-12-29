package store

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func decisionArtifactConn(t *testing.T) *Connection {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	for _, id := range []string{"lead", "other"} {
		r := session(id, "project")
		r.State = core.SessionStateRunning
		if err := SaveSessionTo(path, &r); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func imageProposal(request string, evidence ...core.DecisionEvidenceBlock) ProposeDecisionInput {
	return ProposeDecisionInput{SessionID: "lead", RequestID: request, Proposal: core.DecisionProposalInput{
		Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}, Evidence: evidence,
	}}
}

func decisionSequence(t *testing.T, conn *Connection) int64 {
	t.Helper()
	seq, err := decisionChangeSeq(conn)
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func artifactRows(t *testing.T, conn *Connection) int {
	t.Helper()
	return dtQuery[int](t, conn, "SELECT count(*) FROM decision_artifacts")
}

// The migration from the revision before images creates the table and the
// close trigger, and raises the compatibility floor: an older reader cannot
// decode the new evidence blocks.
func TestDecisionArtifactsMigrationRaisesTheFloor(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, ec2DestroyRequestsRevision)
	db := schemaTestOpen(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), ec2DestroyRequestsRevision, unconfirmedResizeRevision)
	dtOK(t, db.Close())
	db = schemaTestWriter(t, path)
	defer db.Close()
	state := schemaTestState(t, db)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)
	schemaTestIncompatible(t, state.ensureSupportedBy(ec2DestroyRequestsRevision), minimumCompatibleVersion)
	if n := dtQuery[int](t, db, "SELECT count(*) FROM sqlite_schema WHERE name IN ('decision_artifacts','decision_artifacts_card_closed','idx_decision_artifacts_decision')"); n != 3 {
		t.Fatalf("table, trigger and index: %d of 3", n)
	}
}

// Every way a card closes deletes its image copies in the same transaction,
// and nothing a close deleted is claimed by the card the close returns.
func TestDecisionImagesEndWithTheirCard(t *testing.T) {
	conn := decisionArtifactConn(t)
	evidence := []core.DecisionEvidenceBlock{
		core.DecisionEvidenceImage{Path: "a.png"},
		core.DecisionEvidenceImagePair{Left: core.DecisionImageRef{Path: "l.png"}, Right: core.DecisionImageRef{Path: "r.png"}},
	}
	in := imageProposal("img", evidence...)
	out, err := proposeDecisionWith(conn, in)
	if err != nil {
		t.Fatal(err)
	}
	job, ok, err := nextPendingDecisionArtifactWith(conn, "lead")
	if err != nil || !ok || job != (DecisionArtifactJob{"dec_img-a1", "lead", "dec_img", "a.png"}) {
		t.Fatalf("first job: %+v %v", job, err)
	}
	if !out.NewArtifacts || len(out.Card.Artifacts) != 3 || out.Card.Artifacts[0].Status != core.DecisionArtifactStatusPending {
		t.Fatalf("proposal: %+v", out)
	}
	if ref := out.Card.Evidence[1].(core.DecisionEvidenceImagePair).Right.ArtifactID; ref != "dec_img-a3" {
		t.Fatalf("stored evidence names %q", ref)
	}
	if in.Proposal.Evidence[0].(core.DecisionEvidenceImage).ArtifactID != "" {
		t.Fatal("the caller's evidence was changed")
	}
	reread, err := readDecision(conn, "lead", "dec_img")
	if err != nil || !reflect.DeepEqual(reread.Artifacts, out.Card.Artifacts) || !reflect.DeepEqual(reread.Evidence, out.Card.Evidence) {
		t.Fatalf("a reread differs from the proposal: %+v %v", reread, err)
	}

	// A retry of the same request asks for nothing and stores nothing.
	retry, err := proposeDecisionWith(conn, in)
	if err != nil || retry.NewArtifacts || artifactRows(t, conn) != 3 {
		t.Fatalf("retry: %+v rows %d %v", retry, artifactRows(t, conn), err)
	}
	// An append continues the numbering; its retry asks for nothing.
	appendIn := AppendDecisionContextInput{SessionID: "lead", DecisionID: "dec_img", RequestID: "more", Append: core.DecisionAppendInput{Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceImage{Path: "b.png"}}}}
	appended, err := appendDecisionContextWith(conn, appendIn)
	if err != nil || !appended.NewArtifacts || len(appended.Card.Artifacts) != 4 || appended.Card.Artifacts[3].ArtifactID != "dec_img-a4" {
		t.Fatalf("append: %+v %v", appended, err)
	}
	if again, err := appendDecisionContextWith(conn, appendIn); err != nil || again.NewArtifacts || artifactRows(t, conn) != 4 {
		t.Fatalf("append retry: %+v %v", again, err)
	}
	// An agent cannot name its own artifact.
	named := imageProposal("named", core.DecisionEvidenceImage{Path: "a.png", ArtifactID: "x"})
	if _, err := proposeDecisionWith(conn, named); err == nil {
		t.Fatal("an agent-supplied artifact_id was accepted")
	}

	// Completion before the close is deleted by it.
	if changed, err := completeDecisionArtifactWith(conn, "dec_img-a1", "image/png", 2, 3, []byte("png")); err != nil || !changed {
		t.Fatalf("complete: %v %v", changed, err)
	}
	card, err := readDecision(conn, "lead", "dec_img")
	if err != nil || card.Artifacts[0].Status != core.DecisionArtifactStatusReady || card.Artifacts[0].Width != 2 || card.Artifacts[1].Status != core.DecisionArtifactStatusPending {
		t.Fatalf("after completion: %+v %v", card.Artifacts, err)
	}

	// A close that rolls back leaves the copies.
	tx, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	schemaTestExec(t, tx, "UPDATE decision_cards SET status='withdrawn' WHERE decision_id='dec_img'")
	if n := dtQuery[int](t, tx, "SELECT count(*) FROM decision_artifacts"); n != 0 {
		t.Fatalf("the close left %d copies", n)
	}
	dtOK(t, tx.Rollback())
	if artifactRows(t, conn) != 4 {
		t.Fatalf("a rolled-back close lost copies: %d", artifactRows(t, conn))
	}

	// Answering deletes them and returns a card that claims none.
	answered, err := respondDecisionWith(conn, RespondDecisionInput{SessionID: "lead", DecisionID: "dec_img", Kind: core.DecisionResponseKindOption, OptionID: "a"})
	if err != nil || len(answered.Card.Artifacts) != 0 || artifactRows(t, conn) != 0 {
		t.Fatalf("answer: %+v rows %d %v", answered.Card.Artifacts, artifactRows(t, conn), err)
	}
	// The late completion of a copy still in flight matches nothing and
	// does not stamp the card as written.
	seq := decisionSequence(t, conn)
	if changed, err := completeDecisionArtifactWith(conn, "dec_img-a2", "image/png", 1, 1, []byte("late")); err != nil || changed || decisionSequence(t, conn) != seq {
		t.Fatalf("late completion: %v %v", changed, err)
	}
	if changed, err := failDecisionArtifactWith(conn, "dec_img-a2", "late"); err != nil || changed {
		t.Fatalf("late failure: %v %v", changed, err)
	}

	// Withdrawal, and a session that goes away, close the same way.
	for _, tc := range []struct {
		request string
		close   func() error
	}{
		{"withdraw", func() error { _, err := withdrawDecisionWith(conn, "lead", "dec_withdraw"); return err }},
		{"destroyed", func() error {
			_, err := conn.Exec("UPDATE sessions SET state='destroyed-with-data-loss' WHERE session_id='lead'")
			return err
		}},
	} {
		if _, err := conn.Exec("UPDATE sessions SET state='running' WHERE session_id='lead'"); err != nil {
			t.Fatal(err)
		}
		out, err := proposeDecisionWith(conn, imageProposal(tc.request, core.DecisionEvidenceImage{Path: "a.png"}))
		if err != nil || artifactRows(t, conn) != 1 {
			t.Fatalf("%s: %+v rows %d %v", tc.request, out, artifactRows(t, conn), err)
		}
		if err := tc.close(); err != nil || artifactRows(t, conn) != 0 {
			t.Fatalf("%s: rows %d %v", tc.request, artifactRows(t, conn), err)
		}
	}
}

// A close that comes first wins over a completion: the bytes of a ready copy
// are deleted with the card, and nothing is served afterwards.
func TestDecisionImageIsServedOnlyWhileReady(t *testing.T) {
	conn := decisionArtifactConn(t)
	if _, err := proposeDecisionWith(conn, imageProposal("img", core.DecisionEvidenceImage{Path: "a.png"})); err != nil {
		t.Fatal(err)
	}
	load := func(session, decision, artifact string) error {
		_, _, err := loadDecisionArtifactWith(conn, session, decision, artifact)
		return err
	}
	if err := load("lead", "dec_img", "dec_img-a1"); !errors.Is(err, ErrDecisionArtifactNotFound) {
		t.Fatalf("pending: %v", err)
	}
	if changed, err := failDecisionArtifactWith(conn, "dec_img-a1", "broken"); err != nil || !changed {
		t.Fatalf("fail: %v %v", changed, err)
	}
	card, _ := readDecision(conn, "lead", "dec_img")
	if card.Artifacts[0].Status != core.DecisionArtifactStatusFailed || card.Artifacts[0].Error != "broken" {
		t.Fatalf("failed copy: %+v", card.Artifacts)
	}
	if changed, err := completeDecisionArtifactWith(conn, "dec_img-a1", "image/png", 1, 1, []byte("x")); err != nil || changed {
		t.Fatalf("a settled copy settled again: %v %v", changed, err)
	}
	if _, err := proposeDecisionWith(conn, imageProposal("two", core.DecisionEvidenceImage{Path: "b.png"})); err != nil {
		t.Fatal(err)
	}
	if changed, err := completeDecisionArtifactWith(conn, "dec_two-a1", "image/jpeg", 4, 5, []byte("jpeg bytes")); err != nil || !changed {
		t.Fatalf("complete: %v %v", changed, err)
	}
	data, mimeType, err := loadDecisionArtifactWith(conn, "lead", "dec_two", "dec_two-a1")
	if err != nil || string(data) != "jpeg bytes" || mimeType != "image/jpeg" {
		t.Fatalf("ready: %q %q %v", data, mimeType, err)
	}
	for _, tc := range [][3]string{
		{"other", "dec_two", "dec_two-a1"}, {"lead", "dec_img", "dec_two-a1"}, {"lead", "dec_two", "dec_two-a9"},
	} {
		if err := load(tc[0], tc[1], tc[2]); !errors.Is(err, ErrDecisionArtifactNotFound) {
			t.Fatalf("%v: %v", tc, err)
		}
	}
	if _, err := withdrawDecisionWith(conn, "lead", "dec_two"); err != nil {
		t.Fatal(err)
	}
	if err := load("lead", "dec_two", "dec_two-a1"); !errors.Is(err, ErrDecisionArtifactNotFound) {
		t.Fatalf("closed: %v", err)
	}
}

// Startup deletes copies no open card holds (whatever left them) and returns
// the pending ones for the new daemon to start again.
func TestSweepDecisionArtifactsDeletesOrphansAndKeepsPending(t *testing.T) {
	conn := decisionArtifactConn(t)
	if _, err := proposeDecisionWith(conn, imageProposal("open", core.DecisionEvidenceImage{Path: "p.png"}, core.DecisionEvidenceImage{Path: "q.png"})); err != nil {
		t.Fatal(err)
	}
	if _, err := completeDecisionArtifactWith(conn, "dec_open-a2", "image/png", 1, 1, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := proposeDecisionWith(conn, imageProposal("closed")); err != nil {
		t.Fatal(err)
	}
	schemaTestExec(t, conn, "UPDATE decision_cards SET status='answered' WHERE decision_id='dec_closed'")
	// What the trigger would have deleted, as an older or interrupted write
	// could have left it.
	schemaTestExec(t, conn, "INSERT INTO decision_artifacts(artifact_id,decision_id,source_path,status,created_at_ms) VALUES('stale','dec_closed','s.png','pending',1)")
	if _, ok, err := nextPendingDecisionArtifactWith(conn, "other"); err != nil || ok {
		t.Fatalf("other session inherited pending image: %v %v", ok, err)
	}
	if _, err := sweepDecisionArtifactsWith(conn); err != nil {
		t.Fatal(err)
	}
	job, ok, err := nextPendingDecisionArtifactWith(conn, "lead")
	if err != nil || !ok || job != (DecisionArtifactJob{"dec_open-a1", "lead", "dec_open", "p.png"}) {
		t.Fatalf("pending: %+v %v", job, err)
	}
	if ids := dtQueryColumn[string](t, conn, "SELECT artifact_id FROM decision_artifacts ORDER BY rowid"); !reflect.DeepEqual(ids, []string{"dec_open-a1", "dec_open-a2"}) {
		t.Fatalf("kept: %v", ids)
	}
	other := imageProposal("other", core.DecisionEvidenceImage{Path: "a.png"}, core.DecisionEvidenceImage{Path: "b.png"})
	other.SessionID = "other"
	if _, err := proposeDecisionWith(conn, other); err != nil {
		t.Fatal(err)
	}
	if ids, err := pendingDecisionArtifactSessionsWith(conn); err != nil || !reflect.DeepEqual(ids, []string{"lead", "other"}) {
		t.Fatalf("sessions: %v %v", ids, err)
	}
	if job, ok, err := nextPendingDecisionArtifactWith(conn, "other"); err != nil || !ok || job.ArtifactID != "dec_other-a1" {
		t.Fatalf("other session: %+v %v", job, err)
	}
}
