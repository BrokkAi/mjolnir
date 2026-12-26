package store

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestSessionKeepS3Schema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	db := schemaTestWriter(t, path)
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if got := schemaTestInt(t, db, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='ec2_keep_s3_bucket_setup'"); got != 1 {
		t.Fatalf("fresh bucket setup table count = %d", got)
	}
	owner := session("keep-upgrade", "project")
	schemaTestMust(t, SaveSessionTo(path, &owner))
	schemaTestExec(t, db, "DROP TABLE session_keep_s3")
	schemaTestExec(t, db, "DROP TABLE ec2_keep_s3_bucket_setup")
	db.Close()
	stampSchemaVersion(t, path, startupStepsMetadataIndexRevision)
	db = schemaTestWriter(t, path)
	defer db.Close()
	schemaTestExpectState(t, schemaTestState(t, db), schemaVersion, minimumCompatibleVersion)
	if got := schemaTestInt(t, db, "SELECT count(*) FROM sessions WHERE session_id=?", owner.ID); got != 1 {
		t.Fatalf("existing session count = %d", got)
	}
	if got := schemaTestInt(t, db, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='ec2_keep_s3_bucket_setup'"); got != 1 {
		t.Fatalf("bucket setup table count = %d", got)
	}
	if got := schemaTestInt(t, db, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='session_keep_s3'"); got != 1 {
		t.Fatalf("table count = %d", got)
	}
}

func TestSessionKeepS3Persistence(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_KEEP_S3", "keep-s3", "TestSessionKeepS3Persistence") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	owner := session("keep-owner", "project")
	schemaTestMust(t, SaveSession(&owner))
	got, err := LoadSessionKeepS3(owner.ID)
	if err != nil || got != nil {
		t.Fatalf("missing: %+v %v", got, err)
	}
	record := SessionKeepS3Record{SessionID: owner.ID, Bucket: "bucket", Prefix: "prefix", Region: "region", Account: "account", UpdatedAtMs: 1}
	schemaTestMust(t, SaveSessionKeepS3(&record))
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || got == nil || got.Manifest.Files == nil || len(got.Manifest.Files) != 0 || got.AwsProfile != nil || got.IsDefaultBucket {
		t.Fatalf("insert: %+v %v", got, err)
	}
	profile := "profile"
	record.AwsProfile = &profile
	record.IsDefaultBucket = true
	record.UpdatedAtMs = 2
	record.Manifest.PrunePending = true
	record.Manifest.PendingCleanup = []KeepS3Destination{{Bucket: "previous", Prefix: "prefix/", Region: "region", AwsProfile: &profile}}
	record.Manifest.Files = []KeepS3ManifestFile{{Path: "a", Size: 42, MtimeNs: 7, Inode: 9, SHA256: "sha", ETag: "etag"}}
	schemaTestMust(t, SaveSessionKeepS3(&record))
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || !reflect.DeepEqual(got, &record) {
		t.Fatalf("update: %+v %v", got, err)
	}
	schemaTestMust(t, DeleteSessionKeepS3(owner.ID))
	schemaTestMust(t, DeleteSessionKeepS3(owner.ID))
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || got != nil {
		t.Fatalf("deleted: %+v %v", got, err)
	}
	schemaTestMust(t, SaveSessionKeepS3(&record))
	_, err = submitDatabaseWrite("delete keep owner", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec("DELETE FROM sessions WHERE session_id=?", owner.ID)
		return struct{}{}, err
	})
	schemaTestMust(t, err)
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || got != nil {
		t.Fatalf("cascade: %+v %v", got, err)
	}
	for _, bad := range []*SessionKeepS3Record{nil, {}, {SessionID: owner.ID, Bucket: "bucket", Prefix: "prefix", Region: "region", IsDefaultBucket: true}} {
		if err := SaveSessionKeepS3(bad); err == nil {
			t.Fatalf("accepted invalid record: %+v", bad)
		}
	}
	customNoAccount := SessionKeepS3Record{SessionID: owner.ID, Bucket: "custom", Prefix: "prefix", Region: "region", UpdatedAtMs: 3}
	schemaTestMust(t, SaveSession(&owner))
	schemaTestMust(t, SaveSessionKeepS3(&customNoAccount))
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || got == nil || got.Account != "" || got.Bucket != "custom" || got.Manifest.Files == nil {
		t.Fatalf("custom without account: %+v %v", got, err)
	}
}

func TestKeepS3BucketSetup(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_KEEP_BUCKET_SETUP", "keep-bucket-setup", "TestKeepS3BucketSetup") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	found, err := HasPendingKeepS3BucketSetup("bucket")
	if err != nil || found {
		t.Fatalf("initial %v %v", found, err)
	}
	if err := MarkPendingKeepS3BucketSetup("bucket", 123); err != nil {
		t.Fatal(err)
	}
	found, err = HasPendingKeepS3BucketSetup("bucket")
	if err != nil || !found {
		t.Fatalf("marked %v %v", found, err)
	}
	if err := ClearPendingKeepS3BucketSetup("bucket"); err != nil {
		t.Fatal(err)
	}
	found, err = HasPendingKeepS3BucketSetup("bucket")
	if err != nil || found {
		t.Fatalf("cleared %v %v", found, err)
	}
}

func TestSessionKeepS3Settlement(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_KEEP_SETTLE", "keep-settle", "TestSessionKeepS3Settlement") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, tc := range []struct {
		name   string
		retain bool
		run    func(*core.SessionRecord) error
	}{
		{"closed stopped", false, func(s *core.SessionRecord) error { return SaveClosedSessionWithCloseKind(s, core.CloseKindSuspend) }},
		{"suspended", false, func(s *core.SessionRecord) error { return SaveSuspendedSessionWithCloseKind(s, core.CloseKindSuspend) }},
		{"already stopped", false, func(s *core.SessionRecord) error {
			if err := SaveSession(s); err != nil {
				return err
			}
			return SettleStoppedSuspend(s.ID)
		}},
		{"temporary", true, func(s *core.SessionRecord) error { return SaveTemporaryClose(s) }},
		{"destroying", true, func(s *core.SessionRecord) error {
			s.State = core.SessionStateDestroying
			return SaveClosedSessionWithCloseKind(s, core.CloseKindSuspend)
		}},
		{"superseded", false, func(s *core.SessionRecord) error {
			op := moveTestOperation(s)
			if err := AcceptMoveOperation(&op, true, nil); err != nil {
				return err
			}
			op.Phase = core.MovePhaseCancelled
			if err := SaveMoveOperation(&op); err != nil {
				return err
			}
			return SettleSupersededMoveSourceWithCloseKind(s, nil, op.OperationID, true, core.CloseKindSuspend)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := session("keep-"+strings.ReplaceAll(tc.name, " ", "-"), "project")
			owner.State = core.SessionStateStopped
			if err := SaveSession(&owner); err != nil {
				t.Fatal(err)
			}
			if err := SaveSessionKeepS3(&SessionKeepS3Record{SessionID: owner.ID, Bucket: "bucket", Prefix: owner.ID + "/", Region: "region", Manifest: KeepS3Manifest{Files: []KeepS3ManifestFile{{Path: "a", SHA256: "sha"}}}}); err != nil {
				t.Fatal(err)
			}
			if err := tc.run(&owner); err != nil {
				t.Fatal(err)
			}
			record, err := LoadSessionKeepS3(owner.ID)
			if err != nil || record == nil {
				t.Fatalf("record %+v %v", record, err)
			}
			if tc.retain {
				if len(record.Manifest.Files) != 1 || record.Manifest.PrunePending {
					t.Fatalf("unexpected retirement %+v", record)
				}
			} else if len(record.Manifest.Files) != 0 || !record.Manifest.PrunePending {
				t.Fatalf("not retired %+v", record)
			}
		})
	}
}

func TestSessionKeepS3SettlementRollback(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_KEEP_SETTLE_ROLLBACK", "keep-settle-rollback", "TestSessionKeepS3SettlementRollback") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	owner := session("keep-rollback", "project")
	owner.State = core.SessionStateRunning
	if err := SaveSession(&owner); err != nil {
		t.Fatal(err)
	}
	record := SessionKeepS3Record{SessionID: owner.ID, Bucket: "bucket", Prefix: "prefix/", Region: "region", Manifest: KeepS3Manifest{Files: []KeepS3ManifestFile{{Path: "a", SHA256: "hash"}}}}
	if err := SaveSessionKeepS3(&record); err != nil {
		t.Fatal(err)
	}
	_, err := submitDatabaseWrite("inject keep failure", func(c *Connection) (struct{}, error) {
		_, err := c.Exec(`CREATE TRIGGER fail_keep_retirement BEFORE UPDATE ON session_keep_s3 BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		return struct{}{}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	owner.State = core.SessionStateStopped
	if err := SaveClosedSessionWithCloseKind(&owner, core.CloseKindSuspend); err == nil {
		t.Fatal("expected rollback")
	}
	saved, err := LoadSessionRecord(owner.ID)
	if err != nil || saved.State != core.SessionStateRunning {
		t.Fatalf("session %+v %v", saved, err)
	}
	keep, err := LoadSessionKeepS3(owner.ID)
	if err != nil || len(keep.Manifest.Files) != 1 || keep.Manifest.PrunePending {
		t.Fatalf("keep %+v %v", keep, err)
	}
}

func TestSessionKeepS3RetiredListingAndConditionalDelete(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_KEEP_S3_RETIRED", "keep-s3-retired", "TestSessionKeepS3RetiredListingAndConditionalDelete") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	owner := session("keep-retired", "project")
	schemaTestMust(t, SaveSession(&owner))
	rec := &SessionKeepS3Record{SessionID: owner.ID, Bucket: "b", Prefix: "p", Region: "r", Manifest: KeepS3Manifest{PrunePending: true}}
	schemaTestMust(t, SaveSessionKeepS3(rec))
	ids, err := ListRetiredSessionKeepS3()
	if err != nil || len(ids) != 0 {
		t.Fatalf("placeholder: %v %v", ids, err)
	}
	schemaTestMust(t, DeleteSessionKeepS3IfRetired(owner.ID))
	found, err := RetireSessionKeepS3(owner.ID)
	if err != nil || !found {
		t.Fatalf("retire: %v %v", found, err)
	}
	got, err := LoadSessionKeepS3(owner.ID)
	if err != nil || got == nil || !got.Manifest.Retired || !got.Manifest.PrunePending {
		t.Fatalf("record: %+v %v", got, err)
	}
	ids, err = ListRetiredSessionKeepS3()
	if err != nil || len(ids) != 1 || ids[0] != owner.ID {
		t.Fatalf("list: %v %v", ids, err)
	}
	got.Manifest.Retired = false
	schemaTestMust(t, SaveSessionKeepS3(got))
	schemaTestMust(t, DeleteSessionKeepS3IfRetired(owner.ID))
	got, err = LoadSessionKeepS3(owner.ID)
	if err != nil || got == nil {
		t.Fatalf("active deleted: %+v %v", got, err)
	}
}

func TestDecisionDiscardSettlementPaths(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_DECISION_SETTLE", "decision-settle", "TestDecisionDiscardSettlementPaths") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, tc := range []struct {
		name     string
		preserve bool
		run      func(*core.SessionRecord) error
	}{
		{"suspend", false, func(s *core.SessionRecord) error { return SaveSuspendedSession(s) }},
		{"closed", false, func(s *core.SessionRecord) error { return SaveClosedSessionWithCloseKind(s, core.CloseKindSuspend) }},
		{"stopped", false, func(s *core.SessionRecord) error {
			if err := SaveSession(s); err != nil {
				return err
			}
			return SettleStoppedSuspend(s.ID)
		}},
		{"archive", false, func(s *core.SessionRecord) error { return SetSessionArchived(s.ID, true) }},
		{"startup-archive", false, func(s *core.SessionRecord) error { return SaveStartupCleanupOutcome(s, true, nil) }},
		{"temporary", true, func(s *core.SessionRecord) error { return SaveTemporaryClose(s) }},
		{"superseded", false, func(s *core.SessionRecord) error {
			op := moveTestOperation(s)
			if err := AcceptMoveOperation(&op, true, nil); err != nil {
				return err
			}
			op.Phase = core.MovePhaseCancelled
			if err := SaveMoveOperation(&op); err != nil {
				return err
			}
			return SettleSupersededMoveSourceWithCloseKind(s, nil, op.OperationID, true, core.CloseKindSuspend)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := session("decision-"+tc.name, "project")
			record.State = core.SessionStateRunning
			if err := SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			c, err := open(DatabasePath())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			input := ProposeDecisionInput{SessionID: record.ID, RequestID: tc.name, Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}}
			if _, err = proposeDecisionWith(c, input); err != nil {
				t.Fatal(err)
			}
			if _, err = makeReviewCheckinCard(c, record.ID, tc.name+"-review", "/repo", 3, "findings"); err != nil {
				t.Fatal(err)
			}
			if _, err = c.Exec("UPDATE materialized_sessions SET applied_event_ordinal=17 WHERE session_id=?", record.ID); err != nil {
				t.Fatal(err)
			}
			if _, err = c.Exec("INSERT INTO session_work_complete(session_id,state,episode_id,reply_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms) VALUES (?,'open','ep','reply',1,1,1,1,1)", record.ID); err != nil {
				t.Fatal(err)
			}
			record.State = core.SessionStateStopped
			if err = tc.run(&record); err != nil {
				t.Fatal(err)
			}
			var open, withdrawn, watermark int
			if err = c.QueryRow("SELECT (SELECT count(*) FROM decision_cards WHERE session_id=?1 AND status='open'),(SELECT count(*) FROM decision_cards WHERE session_id=?1 AND status='withdrawn'),decisions_discarded_through_ordinal FROM sessions WHERE session_id=?1", record.ID).Scan(&open, &withdrawn, &watermark); err != nil {
				t.Fatal(err)
			}
			var state, ep, reply string
			if err = c.QueryRow("SELECT state,episode_id,reply_id FROM session_work_complete WHERE session_id=?", record.ID).Scan(&state, &ep, &reply); err != nil {
				t.Fatal(err)
			}
			if tc.preserve {
				if open != 2 || withdrawn != 0 || watermark != 0 || state != "open" || ep != "ep" || reply != "reply" {
					t.Fatalf("preserve: %d %d %d %s %q %q", open, withdrawn, watermark, state, ep, reply)
				}
			} else if open != 0 || withdrawn != 2 || watermark != 17 || state != "dismissed" || ep != "" || reply != "" {
				t.Fatalf("discard: %d %d %d %s %q %q", open, withdrawn, watermark, state, ep, reply)
			}
		})
	}
}

func TestWorkCompleteTemporaryStopIsAtomic(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_WORK_TEMP_STOP", "work-temp-stop", "TestWorkCompleteTemporaryStopIsAtomic") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	for _, tc := range []struct {
		name string
		open bool
		run  func(*core.SessionRecord) error
	}{
		{"close-armed", false, func(s *core.SessionRecord) error { return SaveTemporaryClose(s) }},
		{"lifecycle-armed", false, func(s *core.SessionRecord) error { return SaveLifecycleSession(s) }},
		{"source-armed", false, func(s *core.SessionRecord) error {
			o := moveTestOperation(s)
			o.OperationID = "move-" + s.ID
			return SaveMoveSourceCut(&o)
		}},
		{"close-open", true, func(s *core.SessionRecord) error { return SaveTemporaryClose(s) }},
		{"lifecycle-open", true, func(s *core.SessionRecord) error { return SaveLifecycleSession(s) }},
		{"source-open", true, func(s *core.SessionRecord) error {
			o := moveTestOperation(s)
			o.OperationID = "move-" + s.ID
			return SaveMoveSourceCut(&o)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := session("temporary-"+tc.name, "project")
			record.State = core.SessionStateRunning
			if err := SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			c, err := open(DatabasePath())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err = c.Exec("UPDATE materialized_sessions SET applied_event_ordinal=10 WHERE session_id=?", record.ID); err != nil {
				t.Fatal(err)
			}
			state, episode := "armed", ""
			if tc.open {
				state, episode = "open", "episode"
			}
			if _, err = c.Exec(`INSERT INTO session_work_complete(session_id,state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms) VALUES (?,?,?,5,5,0,5,5)`, record.ID, state, episode); err != nil {
				t.Fatal(err)
			}
			record.State = core.SessionStateStopped
			if err = tc.run(&record); err != nil {
				t.Fatal(err)
			}
			var got, ep string
			var ordinal, epoch, watermark uint64
			if err = c.QueryRow(`SELECT w.state,w.episode_id,w.completed_ordinal,s.decisions_epoch,s.decisions_discarded_through_ordinal FROM session_work_complete w JOIN sessions s USING(session_id) WHERE w.session_id=?`, record.ID).Scan(&got, &ep, &ordinal, &epoch, &watermark); err != nil {
				t.Fatal(err)
			}
			if epoch != 0 || watermark != 0 {
				t.Fatalf("temporary stop changed discard identity %d %d", epoch, watermark)
			}
			if tc.open {
				if got != "open" || ep != "episode" || ordinal != 5 {
					t.Fatalf("open %s %q %d", got, ep, ordinal)
				}
			} else if got != "dismissed" || ep != "" || ordinal != 10 {
				t.Fatalf("baseline %s %q %d", got, ep, ordinal)
			}
		})
	}
}

func TestDecisionStoppedFailedMoveRejectsNewProposal(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_FAILED_MOVE_DECISION", "failed-move-decision", "TestDecisionStoppedFailedMoveRejectsNewProposal") {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("failed-move", "project")
	record.State = core.SessionStateRunning
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	input := ProposeDecisionInput{SessionID: record.ID, RequestID: "first", Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}}
	if _, err := ProposeDecision(input); err != nil {
		t.Fatal(err)
	}
	conn, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.Exec(`INSERT INTO activity_feed_entries(seq,state,event_key,entry_json) VALUES (1,'retained','pending-answer','{"session_id":"failed-move","completion":{"completed_ordinal":12,"relevance":{"answer":true}}}')`); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(`INSERT INTO session_work_complete(session_id,state,episode_id,completed_ordinal,completed_at_ms,idle_since_ms,armed_at_ms,updated_at_ms) VALUES ('failed-move','open','episode',5,5,0,5,5)`); err != nil {
		t.Fatal(err)
	}
	op := moveTestOperation(&record)
	op.Phase = core.MovePhaseFailed
	if err := SaveMoveOperation(&op); err != nil {
		t.Fatal(err)
	}
	record.State = core.SessionStateStopped
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	if err := SettleStoppedSuspend(record.ID); err != nil {
		t.Fatal(err)
	}
	var watermark uint64
	var state, episode string
	if err = conn.QueryRow(`SELECT s.decisions_discarded_through_ordinal,w.state,w.episode_id FROM sessions s JOIN session_work_complete w USING(session_id) WHERE s.session_id=?`, record.ID).Scan(&watermark, &state, &episode); err != nil || watermark != 12 || state != "dismissed" || episode != "" {
		t.Fatalf("discarded answer/work: %d %s %q %v", watermark, state, episode, err)
	}
	if _, err := ProposeDecision(input); err != nil {
		t.Fatalf("retry: %v", err)
	}
	input.RequestID = "late"
	if _, err := ProposeDecision(input); err == nil {
		t.Fatal("failed move accepted a new decision")
	}
	cards, err := LoadOpenDecisionCards()
	if err != nil || len(cards) != 0 {
		t.Fatalf("open cards: %+v %v", cards, err)
	}
}
