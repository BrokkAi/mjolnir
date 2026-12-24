// Port of the standalone-connection tests of
// mj-session-runtime/src/session_manager/tests.rs: connecting, submitting and
// catching up.

//go:build unix

package sessionruntime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: 91163d55: A failed reconnect must not load a large projection before the cheap connection check.
func TestConnectingToAnAbsentWorkerNeverReadsTheProjection(t *testing.T) {
	const child = "MJ_TEST_UNREADABLE_PROJECTION_CHILD"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", "TestConnectingToAnAbsentWorkerNeverReadsTheProjection")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	empty := core.MaterializedSessionEmpty(core.LeasedRelaySession)
	if err := store.SaveMaterializedSession(&empty); err != nil {
		t.Fatal(err)
	}
	database, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Exec("DROP TABLE materialized_transcript_items"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.LoadMaterializedActorProjectionWithGeneration(core.LeasedRelaySession); err == nil {
		t.Fatal("the projection is still readable")
	}
	target := reconcileTestTarget("hel-relay-program-that-does-not-exist")
	target.SessionID = core.LeasedRelaySession
	_, err = ConnectStandaloneSession(ctx, &target)
	if err == nil {
		t.Fatal("a relay program that does not exist cannot connect")
	}
	if !strings.Contains(err.Error(), "session relay proxy") {
		t.Fatalf("%v", err)
	}
}

// Catching the local projection up to an accepted command is the expensive
// half of a submit, and a caller waiting to hear that the relay took the
// command should not wait for it. The two are separate calls, so the cheap
// one can answer first.
//
// Hard-won: 0db1a867: Relay acceptance must not wait on catch-up and invite retrying an accepted command.
// Hard-won: 1d746fab4: every empty catch-up deeply copied unchanged operational JSON.
// Hard-won: daemon heap profile: publishing snapshots undid the relay's shared-state cache.
func TestSubmittingDoesNotCatchTheProjectionUpUntilAsked(t *testing.T) {
	const child = "MJ_TEST_SUBMIT_WITHOUT_SYNC_CHILD"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("session_manager::tests", "TestSubmittingDoesNotCatchTheProjectionUpUntilAsked")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	ctx := context.Background()
	// Alone in this child process, so it installs the one writer.
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	target := LeasedRelayTarget(smRelayRoot(t))
	connection, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatalf("connect to the live test relay: %v", err)
	}
	defer connection.Close()
	before := connection.Materialized.AppliedEventOrdinal

	commandID, err := client.NewCommandID("prompt")
	if err != nil {
		t.Fatal(err)
	}
	ordinal, err := connection.SubmitAccepted(ctx, commandID, core.RelayCommandPrompt{
		Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "hello"}}},
	})
	if err != nil {
		t.Fatalf("the relay accepted the command: %v", err)
	}
	if ordinal <= before {
		t.Fatalf("the relay reported where it accepted it: %d, before %d", ordinal, before)
	}
	if connection.Materialized.AppliedEventOrdinal != before {
		t.Fatal("the caller was answered without paying for the catch-up")
	}

	// Handoff can win after the command was accepted and before a poll
	// projects it. The relay must retain the event for an explicit sync.
	gate := core.NewRecoveryGate()
	poll := context.WithValue(ctx, pollingGateKey{}, gate)
	gate.Close()
	memoryBefore, liveBefore := connection.memorySyncTrigger, connection.liveSyncTrigger
	late := RelayEventPage{Events: []core.RelayEvent{{Ordinal: before + 1, Observation: core.RelayObservationHarnessTurnSettled{}}}}
	if _, err := connection.ApplyEventPage(poll, late); !errors.Is(err, errPollingStopped) {
		t.Fatalf("late relay page during shutdown: %v", err)
	}
	if connection.memorySyncTrigger != memoryBefore || connection.liveSyncTrigger != liveBefore {
		t.Fatal("late relay page scheduled another sync during shutdown")
	}
	if _, err := connection.Sync(poll); !errors.Is(err, errPollingStopped) {
		t.Fatalf("automatic catch-up during shutdown: %v", err)
	}
	actor := sessionActor{ctx: ctx, connection: connection, updates: CoalescedUpdateSender{SessionGate: gate}}
	if err := actor.catchUpForLiveSync(ProjectionRequest{Ordinal: ordinal}); !isSyncCancelled(err) {
		t.Fatalf("ordinary live sync during shutdown: %v", err)
	}
	if connection.Materialized.AppliedEventOrdinal != before {
		t.Fatal("automatic catch-up advanced the cursor after shutdown")
	}
	if err := actor.catchUpForLiveSync(ProjectionRequest{Ordinal: ordinal, Final: true}); err != nil {
		t.Fatalf("final sync during shutdown: %v", err)
	}
	if connection.Materialized.AppliedEventOrdinal <= before {
		t.Fatal("the catch-up is what advances the projection")
	}
	held := connection.Operational
	published := connection.Snapshot()
	if !held.PtrEq(published.Operational) {
		t.Fatal("the snapshot copied the operational state")
	}
	if !connection.SubagentRequests.PtrEq(published.SubagentRequests) {
		t.Fatal("the snapshot copied the sub-agent requests")
	}
	if !connection.SubagentCompletions.PtrEq(published.SubagentCompletions) {
		t.Fatal("the snapshot copied the sub-agent completions")
	}
	encoded, err := json.Marshal(held.Get())
	if err != nil {
		t.Fatal(err)
	}
	publishedEncoded, err := json.Marshal(published.Operational.Get())
	if err != nil {
		t.Fatal(err)
	}
	if string(publishedEncoded) != string(encoded) {
		t.Fatalf("published state %s, held %s", publishedEncoded, encoded)
	}
	attachmentJSON := `{"state":` + string(encoded) + `,"events":[],"through_ordinal":0,"through_digest":""}`
	var attachment client.RelayAttachment
	if err := json.Unmarshal([]byte(attachmentJSON), &attachment); err != nil {
		t.Fatal(err)
	}
	if !core.ValueEqual(*attachment.State.Get(), *held.Get()) {
		t.Fatal("the attachment state differs from the held state")
	}
	changed := published
	nativeID := "changed-copy"
	changed.Operational.Mut().NativeSessionID = &nativeID
	again, err := json.Marshal(published.Operational.Get())
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(encoded) {
		t.Fatalf("editing a copy changed the published state: %s", again)
	}
	if changed.Operational.PtrEq(held) {
		t.Fatal("the edited copy still shares the held state")
	}
	for range 3 {
		if _, err := connection.SyncInPlace(ctx); err != nil {
			t.Fatal(err)
		}
		if !held.PtrEq(connection.Operational) {
			t.Fatal("an empty catch-up must retain its operational publication")
		}
	}
	// Model the actor committing and ACKing while a standalone connection
	// still holds an older projection. Both views share the durable store.
	stale := cloneMaterializedSession(&connection.Materialized)
	noticeID, err := client.NewCommandID("actor-notice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Submit(ctx, noticeID, core.RelayCommandRecordNotice{Text: "another connection advanced the durable projection"}); err != nil {
		t.Fatal(err)
	}
	durable := cloneMaterializedSession(&connection.Materialized)
	connection.Materialized = stale
	connection.Window = core.ProjectionWindowOf(&connection.Materialized)
	// Hard-won: 363ef03: a concurrent ACK sent standalone repair below the retained cursor.
	if _, err := connection.SyncInPlace(ctx); err != nil {
		t.Fatal(err)
	}
	if connection.Materialized.AppliedEventOrdinal != durable.AppliedEventOrdinal {
		t.Fatalf("ordinal %d, want %d", connection.Materialized.AppliedEventOrdinal, durable.AppliedEventOrdinal)
	}
	if connection.Materialized.AppliedEventDigest != durable.AppliedEventDigest {
		t.Fatalf("digest %s, want %s", connection.Materialized.AppliedEventDigest, durable.AppliedEventDigest)
	}
	if err := connection.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}
