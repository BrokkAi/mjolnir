// Port of the adapter, sync and destroy tests of the `tests` module of
// mj-sessionwiki/src/sessionwiki.rs (the ones that write checkpoint archives
// and run the Mjolnir adapter: from `item` to `a_rename_moves_a_session_change_token`,
// and from `block_on` to `adapters_cover_every_supported_harness_and_no_unsupported_tool`).
//
// Tests that need package brokksessionwiki (the real index, the adapters, tool
// summaries) start with `defer SkipWhileBrokkSessionwikiUnported(t)`: they skip
// while a function of that package still panics as unported, and run in full
// afterwards.

package sessionwiki

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// adapterTestItem is Rust's `item`.
func adapterTestItem(position uint64, body core.CanonicalTranscriptBody) core.CanonicalTranscriptItem {
	// Only an agent message carries a content ordinal; the snapshot
	// validator rejects one on any other item and demands one here.
	var ordinal *uint64
	if _, streamed := body.(core.CanonicalTranscriptBodyAgent); streamed {
		ordinal = &position
	}
	return core.CanonicalTranscriptItem{
		StableID:                  "item-" + strconv.FormatUint(position, 10),
		Position:                  position,
		LatestContentEventOrdinal: ordinal,
		CreatedAtMs:               1_700_000_000_000 + int64(position),
		LastChangedAtMs:           1_700_000_000_000 + int64(position),
		Body:                      body,
	}
}

// adapterTestWriteArchive is Rust's `write_archive`: a managed checkpoint
// with one prompt, one reply, one tool call, and one thought, which is every
// transcript shape the adapter decides about.
func adapterTestWriteArchive(t testing.TB, directory string, sessionID string, frontier uint64) {
	t.Helper()
	path := filepath.Join(directory, sessionID+"-"+strconv.FormatUint(frontier, 10)+"-archive-"+strings.Repeat("0", 32)+".hel.zip")
	lastActivity := int64(1_700_000_000_007)
	title := "snapshot title"
	input := checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              sessionID,
			Title:           "indexed session",
			HarnessKind:     core.HarnessKindCodex,
			ProfileID:       "codex",
			NativeSessionID: "native-session",
			CreatedAt:       "2026-09-01T00:00:00Z",
			CheckpointedAt:  "2026-09-01T01:00:00Z",
			HelVersion:      "test",
			RelayVersion:    "test",
			AdapterVersion:  "test",
		},
		Target: core.TargetManifest{TemplateID: "local", TargetKind: "local-bare", Details: map[string]string{}},
		Bundle: core.BundleManifest{ID: "project", PrimaryRepository: "project"},
		CanonicalSession: core.CanonicalSessionSnapshot{
			EventFrontier:       7,
			EventFrontierDigest: strings.Repeat("a", 64),
			Session: core.CanonicalSessionState{
				Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
				LastActivityAtMs: &lastActivity,
				SessionTitle:     &title,
			},
			Transcript: []core.CanonicalTranscriptItem{
				adapterTestItem(1, core.CanonicalTranscriptBodyUser{
					Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"index this session"}`)},
				}),
				adapterTestItem(2, core.CanonicalTranscriptBodyThought{
					Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"pondering"}}`)},
				}),
				adapterTestItem(3, core.CanonicalTranscriptBodyTool{
					Call: json.RawMessage(`{"toolCallId":"call-1","title":"Edit config.toml","kind":"edit","status":"completed","locations":[{"path":"/old/container/config.toml"}]}`),
				}),
				adapterTestItem(4, core.CanonicalTranscriptBodyAgent{
					Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"done"}}`)},
				}),
				adapterTestItem(5, core.CanonicalTranscriptBodyPlan{
					Plan: json.RawMessage(`{"entries":[{"content":"zephyr plan step","priority":"high","status":"in_progress"}]}`),
				}),
				adapterTestItem(6, core.CanonicalTranscriptBodyPlanProposal{ProposalID: "proposal-1", Plan: "Approve zephyr plan"}),
				adapterTestItem(7, core.CanonicalTranscriptBodySystem{Text: "zephyr history unavailable"}),
			},
			QueuedPrompts: []core.CanonicalQueuedPrompt{},
		},
		NativeArtifacts: []core.NativeArtifact{},
		Repositories:    []checkpoint.RepositorySnapshot{},
	}
	if _, err := checkpoint.WriteArchiveAtomic(path, &input); err != nil {
		t.Fatalf("write the archive: %v", err)
	}
}

// adapterTestRecordTemplate is Rust's `record_template`.
func adapterTestRecordTemplate() core.SessionRecord {
	nativeSessionID := "native-session"
	acpSessionTitle := "the harness title"
	projectDirectory := "/home/dev/project"
	return core.SessionRecord{
		Oracle:           true,
		WorkspaceID:      core.DefaultWorkspaceID,
		ID:               "0123456789abcdef0123456789abcdef",
		Title:            "indexed session",
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex",
		BundleID:         "project",
		ProjectDirectory: &projectDirectory,
		TargetTemplateID: "local-bare",
		AdditionalMounts: []core.AdditionalMount{},
		State:            core.SessionStateStopped,
		NativeSessionID:  &nativeSessionID,
		ACPSessionTitle:  &acpSessionTitle,
		CreatedAt:        "2026-09-01T00:00:00Z",
		UpdatedAt:        "2026-09-01T01:00:00Z",
	}
}

// adapterTestAdapter is Rust's `adapter`.
func adapterTestAdapter(directory string, sessionID string) *MjolnirAdapter {
	return adapterTestAdapterWithLive(directory, sessionID, map[string]int64{})
}

// adapterTestAdapterWithLive is Rust's `adapter_with_live`.
func adapterTestAdapterWithLive(directory string, sessionID string, live map[string]int64) *MjolnirAdapter {
	record := adapterTestRecordTemplate()
	record.Project = nil
	record.ID = sessionID
	var records core.SnapshotMap[string, core.SessionRecord]
	records.Insert(sessionID, record)
	for id := range live {
		liveRecord := adapterTestRecordTemplate()
		liveRecord.ID = id
		records.Insert(id, liveRecord)
	}
	project := "/home/dev/project"
	return &MjolnirAdapter{
		sessionsDir: directory,
		sessions: indexedSessions{
			records:            records,
			ownership:          topLevelSnapshot{},
			projectDirectories: map[string]indexedProjectDirectoryResult{sessionID: {path: &project}},
			live:               live,
			activityError:      false,
		},
		reload: false,
	}
}

// adapterTestAdapterForState is Rust's `adapter_for_state`.
func adapterTestAdapterForState(directory string, state *core.StateState, config *core.Config) *MjolnirAdapter {
	return &MjolnirAdapter{
		sessionsDir: directory,
		sessions: indexedSessions{
			records:            state.Sessions,
			ownership:          topLevelSnapshotFromState(state, store.NativeConversations{}),
			projectDirectories: projectDirectoriesOf(state, config),
			live:               map[string]int64{},
			activityError:      false,
		},
		reload: false,
	}
}

// adapterTestSync is Rust's `sync_adapter`.
func adapterTestSync(t testing.TB, connection *store.Connection, source *MjolnirAdapter) {
	t.Helper()
	if err := brokksessionwiki.SyncWith(connection, []brokksessionwiki.Adapter{source}, nil); err != nil {
		t.Fatalf("sync the adapter: %v", err)
	}
}

// adapterTestIndexedProject is Rust's `indexed_project`.
func adapterTestIndexedProject(t testing.TB, connection store.Queryer, sessionID string) string {
	t.Helper()
	var project string
	if err := connection.QueryRow("SELECT project FROM files WHERE session_id = ?1", sessionID).Scan(&project); err != nil {
		t.Fatalf("read the indexed project: %v", err)
	}
	return project
}

// adapterTestIndexedMtime is Rust's `indexed_mtime`.
func adapterTestIndexedMtime(t testing.TB, connection store.Queryer, sessionID string) int64 {
	t.Helper()
	var mtime int64
	if err := connection.QueryRow("SELECT mtime FROM files WHERE session_id = ?1", sessionID).Scan(&mtime); err != nil {
		t.Fatalf("read the indexed mtime: %v", err)
	}
	return mtime
}

// adapterTestBundleConfig is Rust's `bundle_config`.
func adapterTestBundleConfig() core.Config {
	github := "BrokkAi/bifrost"
	config := core.DefaultConfig()
	config.Bundles["project"] = core.ProjectBundle{
		PrimaryRepo: "bifrost",
		Repositories: []core.ProjectRepository{{
			ID:          "bifrost",
			Github:      &github,
			Destination: "bifrost",
		}},
	}
	return config
}

// adapterTestBundleRecord is Rust's `bundle_record`.
func adapterTestBundleRecord(sessionID string) core.SessionRecord {
	record := adapterTestRecordTemplate()
	record.ID = sessionID
	record.ProjectDirectory = nil
	container := "/workspace/" + sessionID
	record.ContainerWorkspace = &container
	record.Target = core.TargetLocatorLocalPodman{
		ContainerID:      "test-container",
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	return record
}

// adapterTestStateWithRecord is Rust's `state_with_record`.
func adapterTestStateWithRecord(sessionID string, record core.SessionRecord) core.StateState {
	var state core.StateState
	state.Sessions.Insert(sessionID, record)
	state.EnvironmentOwners.Insert(sessionID, sessionID)
	return state
}

func adapterTestKeys(keys []brokksessionwiki.StoreKey) []string {
	names := make([]string, len(keys))
	for i, key := range keys {
		names[i] = key.Key
	}
	return names
}

func TestChildrenHaveNoStoreKeysMetadataOrPreDestroyWork(t *testing.T) {
	TagsTestingLock(t)
	TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	parent := "0123456789abcdef0123456789abcdef"
	child := "fedcba9876543210fedcba9876543210"
	adapterTestWriteArchive(t, directory, parent, 1)
	adapterTestWriteArchive(t, directory, child, 1)
	source := adapterTestAdapterWithLive(directory, parent, map[string]int64{parent: 1_900_000_000, child: 1_900_000_001})
	func() {
		source.mu.Lock()
		defer source.mu.Unlock()
		source.sessions.ownership = topLevelSnapshot{childSessionIDs: map[string]struct{}{child: {}}}
		childRecord := adapterTestRecordTemplate()
		childRecord.ID = child
		source.sessions.records.Insert(child, childRecord)
	}()
	listed := source.Store()
	if listed == nil {
		t.Fatal("the adapter is a shared store")
	}
	if len(listed.Keys) != 1 {
		t.Fatalf("keys = %v, want one", listed.Keys)
	}
	if listed.Keys[0].Key != source.keyFor(parent) {
		t.Errorf("key = %q, want %q", listed.Keys[0].Key, source.keyFor(parent))
	}
	if len(listed.Files) != 1 {
		t.Errorf("files = %v, want one", listed.Files)
	}
	tagged := source.IndexedTags()
	if ids := slices.Sorted(maps.Keys(tagged)); !slices.Equal(ids, []string{parent}) {
		t.Errorf("indexed tags of %v, want only %s", ids, parent)
	}
	pending, err := unindexed(source, []string{parent, child})
	if err != nil {
		t.Fatalf("unindexed: %v", err)
	}
	if !slices.Equal(pending, []string{parent}) {
		t.Errorf("unindexed = %v, want [%s]", pending, parent)
	}
	if _, err := source.ParseKey(source.keyFor(child)); err == nil || !strings.Contains(err.Error(), "sub-agent") {
		t.Errorf("parsing a child's key = %v, want a sub-agent error", err)
	}
	// Stopped children are excluded as well, even when their checkpoint remains.
	source.mu.Lock()
	clear(source.sessions.live)
	source.mu.Unlock()
	if after := source.Store(); len(after.Keys) != 1 {
		t.Errorf("keys of stopped sessions = %v, want one", after.Keys)
	}
}

func TestTheNewestCheckpointOfEachSessionIsOneIndexedKey(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	adapterTestWriteArchive(t, directory, sessionID, 7)
	adapter := adapterTestAdapter(directory, sessionID)

	listed := adapter.Store()
	if listed == nil {
		t.Fatal("the adapter is a shared store")
	}
	key := directory + "/" + sessionID
	if got := adapterTestKeys(listed.Keys); !slices.Equal(got, []string{key}) {
		t.Errorf("keys = %v, want [%s]", got, key)
	}
	if listed.HadError {
		t.Error("the listing had an error")
	}
	if len(listed.Files) != 1 {
		t.Fatalf("files = %v, want one", listed.Files)
	}
	if !strings.Contains(filepath.Base(listed.Files[0]), "-7-archive-") {
		t.Errorf("the newest checkpoint is the one indexed: %v", listed.Files[0])
	}
	if scope, ok := adapter.ReconcileScope(); !ok || scope != directory+"/" {
		t.Errorf("reconcile scope = %q, %v, want %q", scope, ok, directory+"/")
	}

	session, err := brokksessionwiki.ParseSessionKey(adapter, key)
	if err != nil {
		t.Fatalf("parse the session key: %v", err)
	}
	if session.ID != sessionID {
		t.Errorf("id = %q, want %q", session.ID, sessionID)
	}
	if session.Tool != "mjolnir" {
		t.Errorf("tool = %q", session.Tool)
	}
	if session.Path != key {
		t.Errorf("path = %q, want %q", session.Path, key)
	}
	if session.Project != "/home/dev/project" {
		t.Errorf("project = %q", session.Project)
	}
	if session.Title != "the harness title" {
		t.Errorf("title = %q", session.Title)
	}
	if session.Subagent {
		t.Error("the session is a sub-agent")
	}
	var roles []brokksessionwiki.Role
	for _, message := range session.Messages {
		roles = append(roles, message.Role)
	}
	wantRoles := []brokksessionwiki.Role{
		brokksessionwiki.RoleUser,
		brokksessionwiki.RoleAssistant,
		brokksessionwiki.RoleTool,
		brokksessionwiki.RoleAssistant,
		brokksessionwiki.RoleAssistant,
		brokksessionwiki.RoleAssistant,
		brokksessionwiki.RoleTool,
	}
	if !slices.Equal(roles, wantRoles) {
		t.Fatalf("roles = %v, want %v", roles, wantRoles)
	}
	wantTexts := []string{
		"index this session",
		"pondering",
		"→ edit(Edit config.toml) ⇒ ok · 0 lines",
		"done",
		"[running] zephyr plan step",
		"Approve zephyr plan",
		"zephyr history unavailable",
	}
	for i, want := range wantTexts {
		if session.Messages[i].Text != want {
			t.Errorf("message %d = %q, want %q", i, session.Messages[i].Text, want)
		}
	}
}

func TestStoppedMirrorAndLegacyTranscriptsAreDiscoveredAndRendered(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	directory := t.TempDir()
	mirror := "cdef0123456789abcdef0123456789ab"
	legacy := "abcdef0123456789abcdef0123456789"
	mirrorRecord := adapterTestRecordTemplate()
	mirrorRecord.ID = mirror
	publishedMirrorAtMs := int64(1_700_000_000_000)
	mirrorRecord.PublishedMirrorAtMs = &publishedMirrorAtMs
	mirrorRecord.LifecycleGenerationPinned = false
	legacyRecord := adapterTestRecordTemplate()
	legacyRecord.ID = legacy
	database := filepath.Join(directory, "wiki-test.sqlite3")
	if err := store.SaveSessionTo(database, &mirrorRecord); err != nil {
		t.Fatalf("save the mirror record: %v", err)
	}
	projection := core.MaterializedSessionEmpty(mirror)
	lastActivity := int64(1_900_000_000_000)
	projection.LastActivityAtMs = &lastActivity
	projection.AppliedEventOrdinal = 1
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID:        "mirror-prompt",
		Position:        1,
		CreatedAtMs:     1000,
		LastChangedAtMs: 1000,
		Body: core.TranscriptBodyUser{
			Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"mirror conversation"}`)},
		},
	})
	if err := store.SaveMaterializedSessionTo(database, &projection); err != nil {
		t.Fatalf("save the mirror projection: %v", err)
	}
	adapterTestWriteArchive(t, directory, legacy, 1)
	var state core.StateState
	state.Sessions.Insert(mirror, mirrorRecord)
	state.Sessions.Insert(legacy, legacyRecord)
	state.EnvironmentOwners.Insert(mirror, mirror)
	state.EnvironmentOwners.Insert(legacy, legacy)
	activity, err := store.LoadTranscribedSessionActivityFrom(database)
	if err != nil {
		t.Fatalf("load the session activity: %v", err)
	}
	live := map[string]int64{}
	for id, at := range activity {
		var watermark int64
		if at != nil {
			watermark = *at
		}
		live[id] = watermark / 1000
	}
	source := &MjolnirAdapter{
		sessionsDir: directory,
		sessions: indexedSessions{
			records:            state.Sessions,
			ownership:          topLevelSnapshotFromState(&state, store.NativeConversations{}),
			projectDirectories: projectDirectoriesOf(&state, nil),
			live:               live,
			activityError:      false,
		},
		reload:       false,
		databasePath: &database,
	}
	listed := source.Store()
	keys := adapterTestKeys(listed.Keys)
	if !slices.Contains(keys, source.keyFor(mirror)) {
		t.Errorf("keys %v lack the mirror", keys)
	}
	if !slices.Contains(keys, source.keyFor(legacy)) {
		t.Errorf("keys %v lack the legacy session", keys)
	}
	mirrorSession, err := source.ParseKey(source.keyFor(mirror))
	if err != nil {
		t.Fatalf("parse the mirror: %v", err)
	}
	if got := mirrorSession.Messages[0].Text; got != "mirror conversation" {
		t.Errorf("mirror message = %q", got)
	}
	legacySession, err := source.ParseKey(source.keyFor(legacy))
	if err != nil {
		t.Fatalf("parse the legacy session: %v", err)
	}
	if got := legacySession.Messages[0].Text; got != "index this session" {
		t.Errorf("legacy message = %q", got)
	}
}

// adapterTestRetentionCall is the in-progress call of the retention test.
func adapterTestRetentionCall(t testing.TB, withTerminal bool, rawExit *int64) json.RawMessage {
	t.Helper()
	big := strings.Repeat("x", 96*1024)
	content := []any{
		jsonvalue.Object{
			{Key: "type", Value: "content"},
			{Key: "content", Value: jsonvalue.Object{
				{Key: "type", Value: "text"},
				{Key: "text", Value: "  \n  error[E0063]: missing field  \n" + big},
			}},
		},
		jsonvalue.Object{{Key: "type", Value: "diff"}, {Key: "path", Value: "src\\new.rs"}, {Key: "newText", Value: "new line\n"}},
		jsonvalue.Object{
			{Key: "type", Value: "diff"},
			{Key: "path", Value: "src/unchanged.rs"},
			{Key: "newText", Value: ""},
			{Key: "_meta", Value: jsonvalue.Object{{Key: core.DiffPatchMetaKey, Value: jsonvalue.Object{
				{Key: "text", Value: ""},
				{Key: "insertions", Value: int64(0)},
				{Key: "deletions", Value: int64(0)},
				{Key: "truncated", Value: true},
			}}}},
		},
	}
	if withTerminal {
		content = append(content, jsonvalue.Object{{Key: "type", Value: "terminal"}, {Key: "terminalId", Value: "term-1"}})
	}
	var exit any
	if rawExit != nil {
		exit = *rawExit
	}
	encoded, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "toolCallId", Value: "call-9"},
		{Key: "title", Value: "cargo test"},
		{Key: "kind", Value: "execute"},
		{Key: "status", Value: "in_progress"},
		{Key: "content", Value: content},
		{Key: "rawInput", Value: jsonvalue.Object{{Key: "command", Value: "cargo test " + big}}},
		{Key: "rawOutput", Value: jsonvalue.Object{{Key: "exit_code", Value: exit}, {Key: "diagnostics", Value: big}}},
		{Key: "_meta", Value: jsonvalue.Object{{Key: "extra", Value: "large payload"}}},
	})
	if err != nil {
		t.Fatalf("encode the call: %v", err)
	}
	return encoded
}

// adapterTestCloneItem is TranscriptItem::clone: a copy that shares nothing
// with the original.
func adapterTestCloneItem(t testing.TB, item *core.TranscriptItem) core.TranscriptItem {
	t.Helper()
	encoded, err := json.Marshal(item.Body)
	if err != nil {
		t.Fatalf("encode the body: %v", err)
	}
	body, err := core.DecodeTranscriptBody(encoded)
	if err != nil {
		t.Fatalf("decode the body: %v", err)
	}
	copied := *item
	copied.Body = body
	return copied
}

func TestToolRetentionPreservesWikiSummaryAndCompactsRawDetails(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	exit101 := uint32(101)
	rawExit101 := int64(101)
	for _, attempt := range []struct {
		status       string
		terminalExit *uint32
		rawExit      *int64
		lines        uint64
	}{
		{"failed", nil, nil, 3},
		{"completed", &exit101, nil, 6},
		{"completed", nil, &rawExit101, 3},
	} {
		projection := core.MaterializedSessionEmpty("retained-tool")
		relay := func(observation core.RelayObservation) {
			t.Helper()
			event := core.RelayEvent{
				Format:         core.RelayEventFormatV1,
				Ordinal:        projection.AppliedEventOrdinal + 1,
				PreviousDigest: projection.AppliedEventDigest,
				RecordedAtMs:   1234,
				Observation:    observation,
			}
			digest, err := core.RelayEventDigest(&event)
			if err != nil {
				t.Fatalf("digest the event: %v", err)
			}
			event.Digest = digest
			projected, err := transcript.ProjectRelayEvent(&projection, &event)
			if err != nil {
				t.Fatalf("project the event: %v", err)
			}
			if err := transcript.ApplyCommittedProjectionEvent(&projection, &event, projected.Mutation); err != nil {
				t.Fatalf("apply the event: %v", err)
			}
		}
		sessionUpdate := func(kind string, fields json.RawMessage) core.RelayObservation {
			t.Helper()
			var object jsonvalue.Object
			if err := json.Unmarshal(fields, &object); err != nil {
				t.Fatalf("decode the update: %v", err)
			}
			object = append(jsonvalue.Object{{Key: "sessionUpdate", Value: kind}}, object...)
			encoded, err := jsonvalue.Marshal(object)
			if err != nil {
				t.Fatalf("encode the update: %v", err)
			}
			var update acpschema.SessionUpdate
			if err := json.Unmarshal(encoded, &update); err != nil {
				t.Fatalf("decode the session update: %v", err)
			}
			return core.RelayObservationSessionUpdate{Update: update}
		}

		relay(sessionUpdate("tool_call", adapterTestRetentionCall(t, attempt.terminalExit != nil, attempt.rawExit)))
		pending, ok := projection.Transcript[0].Body.(core.TranscriptBodyTool)
		if !ok || pending.Presentation == nil {
			t.Fatal("missing pending presentation")
		}
		if pending.Presentation.Source.IsEmpty() {
			t.Error("the pending presentation has no source")
		}
		if pending.Presentation.OutputLineCount != nil {
			t.Errorf("pending output line count = %d, want none", *pending.Presentation.OutputLineCount)
		}

		relay(sessionUpdate("tool_call_update", json.RawMessage(`{"toolCallId":"call-9","status":"`+attempt.status+`"}`)))
		if attempt.terminalExit != nil {
			old, err := projectedTranscriptOf(&projection)
			if err != nil {
				t.Fatalf("projected transcript: %v", err)
			}
			if !strings.Contains(old.messages[0].Text, " ⇒ ok · ") {
				t.Errorf("before the terminal output the call is ok: %q", old.messages[0].Text)
			}
			relay(core.RelayObservationTerminalOutput{
				TerminalID: "term-1",
				Output:     "stdout\nstderr",
				Truncated:  false,
				ExitCode:   attempt.terminalExit,
			})
		}
		settled, ok := projection.Transcript[0].Body.(core.TranscriptBodyTool)
		if !ok || settled.Presentation == nil {
			t.Fatal("missing settled presentation")
		}
		if !settled.Presentation.Source.IsEmpty() {
			t.Error("the settled presentation keeps its source")
		}
		if settled.Presentation.OutputLineCount == nil || *settled.Presentation.OutputLineCount != attempt.lines {
			t.Errorf("settled output line count = %v, want %d", settled.Presentation.OutputLineCount, attempt.lines)
		}
		if settled.Presentation.OutputIsError == nil || !*settled.Presentation.OutputIsError {
			t.Errorf("settled output is error = %v, want true", settled.Presentation.OutputIsError)
		}
		if settled.Presentation.ErrorSnippet == nil || *settled.Presentation.ErrorSnippet != "error[E0063]: missing field" {
			t.Errorf("settled error snippet = %v, want the first error line", settled.Presentation.ErrorSnippet)
		}
		if settled.Presentation.FirstErrorLine != nil {
			t.Errorf("settled legacy first line = %q, want none", *settled.Presentation.FirstErrorLine)
		}

		before, err := projectedTranscriptOf(&projection)
		if err != nil {
			t.Fatalf("projected transcript: %v", err)
		}
		wantText := "→ execute(cargo test) ⇒ error · " + strconv.FormatUint(attempt.lines, 10) + " lines — error[E0063]: missing field"
		if before.messages[0].Text != wantText {
			t.Errorf("before = %q, want %q", before.messages[0].Text, wantText)
		}
		// Verify the old raw fallback produces the same result and
		// compacting a legacy row fills in the missing metadata.
		modern := adapterTestCloneItem(t, projection.Transcript[0])
		legacy := adapterTestCloneItem(t, &modern)
		legacyBody := legacy.Body.(core.TranscriptBodyTool)
		legacyBody.Presentation = nil
		legacy.Body = legacyBody
		stored := legacy
		projection.Transcript[0] = &stored
		raw, err := projectedTranscriptOf(&projection)
		if err != nil {
			t.Fatalf("projected transcript: %v", err)
		}
		if raw.messages[0].Text != before.messages[0].Text {
			t.Errorf("the raw fallback = %q, want %q", raw.messages[0].Text, before.messages[0].Text)
		}

		for _, item := range []core.TranscriptItem{modern, legacy} {
			item := adapterTestCloneItem(t, &item)
			if !transcript.CompactToolCallForRetention(&item.Body) {
				t.Error("compacting changed nothing")
			}
			if transcript.CompactToolCallForRetention(&item.Body) {
				t.Error("compacting twice changed something")
			}
			compactJSON, err := json.Marshal(item.Body)
			if err != nil {
				t.Fatalf("encode the compacted body: %v", err)
			}
			if len(compactJSON) >= 1024 {
				t.Errorf("%d bytes", len(compactJSON))
			}
			item.Body, err = core.DecodeTranscriptBody(compactJSON)
			if err != nil {
				t.Fatalf("decode the compacted body: %v", err)
			}
			trimmed, ok := item.Body.(core.TranscriptBodyTool)
			if !ok || trimmed.Presentation == nil {
				t.Fatal("missing compacted presentation")
			}
			if !trimmed.Presentation.Source.IsEmpty() || !trimmed.Presentation.DetailTrimmed {
				t.Errorf("compacted presentation = %+v", trimmed.Presentation)
			}
			projection.Transcript[0] = &item
			after, err := projectedTranscriptOf(&projection)
			if err != nil {
				t.Fatalf("projected transcript: %v", err)
			}
			if after.messages[0].Text != before.messages[0].Text {
				t.Errorf("after = %q, want %q", after.messages[0].Text, before.messages[0].Text)
			}
		}
	}
}

// Retention-compacted mj-agents rows index from their spilled detail:
// the identifier fields and the send_message outcome survive compaction,
// the instructions and message do not reach the index. A legacy trimmed
// row with no spill indexes title-only. A settled inline send_message
// (compact presentation, result only in content) also keeps its outcome.
func TestProjectedTranscriptRendersCompactedMjolnirToolsFromSpilledDetail(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	directory := t.TempDir()
	path := filepath.Join(directory, "mj.sqlite3")
	sessionID := "mj-detail-session"
	record := store.TestSession(sessionID, "project")
	if err := store.SaveSessionTo(path, &record); err != nil {
		t.Fatalf("save the session: %v", err)
	}
	padding := strings.Repeat("padding ", 800)
	toolItem := func(stableID string, position uint64, call string) *core.TranscriptItem {
		return &core.TranscriptItem{
			StableID:        stableID,
			Position:        position,
			CreatedAtMs:     int64(position) * 1000,
			LastChangedAtMs: int64(position) * 1000,
			Body: core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(json.RawMessage(call)),
			},
		}
	}
	spawn := toolItem("tool:spawn", 1, `{"toolCallId":"c1","title":"mcp__mj-agents__spawn_worker","kind":"other","status":"completed","rawInput":{"task_name":"fix-parser","task_type":"straightforward","instructions":"SENTINEL-INSTRUCTIONS `+padding+`"}}`)
	send := toolItem("tool:send", 2, `{"toolCallId":"c2","title":"mcp_mj-agents_send_message","kind":"other","status":"completed","rawInput":{"session_id":"0123456789abcdef0123","message":"SENTINEL-MESSAGE `+padding+`"},"rawOutput":{"status":"accepted","via":"mailbox"}}`)
	legacy := toolItem("tool:fetch", 3, `{"toolCallId":"c3","title":"Run mcp_mj-agents_fetch","kind":"other","status":"completed","rawInput":{"session_id":"aaaaaaaaaaaaaaaa","path":"/tmp/x","instructions":"SENTINEL-FETCH"}}`)
	legacyBody := legacy.Body
	if !transcript.CompactToolCallForRetention(&legacyBody) {
		t.Fatal("compacting the legacy row changed nothing")
	}
	legacy.Body = legacyBody
	inline := toolItem("tool:send-inline", 4, `{"toolCallId":"c4","title":"mcp__mj-agents__send_message","kind":"other","status":"completed","rawInput":{"session_id":"fedcba9876543210","message":"SENTINEL-INLINE"},"content":[{"type":"content","content":{"type":"text","text":"{\"status\":\"accepted\",\"via\":\"mailbox\"}"}}]}`)
	inlineLines := uint64(1)
	inlineOK := false
	inlineBody := inline.Body.(core.TranscriptBodyTool)
	inlineBody.Presentation = &core.ToolCallPresentation{OutputLineCount: &inlineLines, OutputIsError: &inlineOK}
	inline.Body = inlineBody
	dsh := toolItem("tool:fetch-dsh", 5, `{"toolCallId":"c5","title":"mcp  mj-agents  fetch /repo/y","kind":"other","status":"completed","rawInput":{"session_id":"bbbbbbbbbbbbbbbb","path":"/repo/y"}}`)
	dshBody := dsh.Body
	if !transcript.CompactToolCallForRetention(&dshBody) {
		t.Fatal("compacting the dsh row changed nothing")
	}
	dsh.Body = dshBody
	rawFirst := toolItem("tool:send-rawfirst", 6, `{"toolCallId":"c6","title":"mcp__mj-agents__send_message","kind":"other","status":"completed","rawInput":{"session_id":"0badc0de12345678","message":"SENTINEL-RAW"},"rawOutput":"queued elsewhere","content":[{"type":"content","content":{"type":"text","text":"{\"status\":\"accepted\",\"via\":\"mailbox\"}"}}]}`)
	rawFirstBody := rawFirst.Body.(core.TranscriptBodyTool)
	rawFirstBody.Presentation = &core.ToolCallPresentation{OutputLineCount: &inlineLines, OutputIsError: &inlineOK}
	rawFirst.Body = rawFirstBody

	envelope := toolItem("tool:fetch-codex", 7, `{"toolCallId":"c7","title":"mcp.mj_agents.fetch","kind":"other","status":"completed","rawInput":{"server":"mj_agents","tool":"fetch","arguments":{"session_id":"1111222233334444","path":"/repo/codex.go","instructions":"SENTINEL-ENVELOPE"}}}`)
	envelopeBody := envelope.Body.(core.TranscriptBodyTool)
	envelopeBody.Presentation = &core.ToolCallPresentation{OutputLineCount: &inlineLines, OutputIsError: &inlineOK}
	envelope.Body = envelopeBody
	resultEnvelope := toolItem("tool:send-result", 8, `{"toolCallId":"c8","title":"mcp__mj-agents__send_message","kind":"other","status":"completed","rawInput":{"session_id":"2222333344445555","message":"SENTINEL-RESULT"},"rawOutput":{"result":{"content":[{"type":"text","text":"{\"status\":\"accepted\",\"via\":\"mailbox\"}"}]},"error":null}}`)
	resultBody := resultEnvelope.Body.(core.TranscriptBodyTool)
	resultBody.Presentation = &core.ToolCallPresentation{OutputLineCount: &inlineLines, OutputIsError: &inlineOK}
	resultEnvelope.Body = resultBody
	stringRaw := toolItem("tool:send-string", 9, `{"toolCallId":"c9","title":"mcp__mj-agents__send_message","kind":"other","status":"completed","rawInput":{"session_id":"3333444455556666","message":"SENTINEL-STRING"},"rawOutput":"{\"status\":\"accepted\",\"via\":\"mailbox\"}"}`)
	stringBody := stringRaw.Body.(core.TranscriptBodyTool)
	stringBody.Presentation = &core.ToolCallPresentation{OutputLineCount: &inlineLines, OutputIsError: &inlineOK}
	stringRaw.Body = stringBody

	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 9
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	projection.Transcript = []*core.TranscriptItem{spawn, send, legacy, inline, dsh, rawFirst, envelope, resultEnvelope, stringRaw}
	if err := store.SaveMaterializedSessionTo(path, &projection); err != nil {
		t.Fatalf("save the projection: %v", err)
	}
	spilled, err := store.SpillAndTrimSettledToolsThroughFrom(path, sessionID, 9)
	if err != nil {
		t.Fatalf("spill settled tools: %v", err)
	}
	if len(spilled) != 2 {
		t.Fatalf("spilled %d rows, want the spawn and send_message rows", len(spilled))
	}

	adapter := adapterTestAdapterWithLive(directory, sessionID, map[string]int64{sessionID: 1})
	adapter.databasePath = &path
	indexed, err := adapter.projectedTranscript(sessionID)
	if err != nil {
		t.Fatalf("project the transcript: %v", err)
	}
	var texts []string
	for _, message := range indexed.messages {
		texts = append(texts, message.Text)
	}
	want := []string{
		"→ mj-agents.spawn_worker(fix-parser, straightforward) ⇒ ok · 0 lines",
		"→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 0 lines",
		"→ mj-agents.fetch() ⇒ ok · 0 lines",
		"→ mj-agents.send_message(fedcba98, accepted via mailbox) ⇒ ok · 1 line",
		"→ mj-agents.fetch() ⇒ ok · 0 lines",
		"→ mj-agents.send_message(0badc0de, accepted via mailbox) ⇒ ok · 1 line",
		"→ mj-agents.fetch(11112222, /repo/codex.go) ⇒ ok · 1 line",
		"→ mj-agents.send_message(22223333, accepted via mailbox) ⇒ ok · 1 line",
		"→ mj-agents.send_message(33334444, accepted via mailbox) ⇒ ok · 1 line",
	}
	if !reflect.DeepEqual(texts, want) {
		t.Fatalf("got %q, want %q", texts, want)
	}
	// The send_message outcomes behind those lines live only in
	// Outcome: Output (what full-output storage persists) stays
	// untouched, and Args holds only the projected allowlist fields.
	for _, index := range []int{1, 3, 5, 7, 8} {
		event, ok := indexed.messages[index].Tool.(*brokksessionwiki.ToolEventSummary)
		if !ok {
			t.Fatalf("message %d tool = %T", index, indexed.messages[index].Tool)
		}
		if event.Summary.Output != nil {
			t.Errorf("message %d Output = %q, want nil", index, *event.Summary.Output)
		}
		if event.Summary.Outcome != "accepted via mailbox" {
			t.Errorf("message %d Outcome = %q, want accepted via mailbox", index, event.Summary.Outcome)
		}
	}
	for _, sentinel := range []string{"SENTINEL-INSTRUCTIONS", "SENTINEL-MESSAGE", "SENTINEL-FETCH", "SENTINEL-INLINE", "SENTINEL-RAW", "SENTINEL-ENVELOPE", "SENTINEL-RESULT", "SENTINEL-STRING", "padding"} {
		for _, text := range texts {
			if strings.Contains(text, sentinel) {
				t.Errorf("line %q carries %q", text, sentinel)
			}
		}
	}
}

// A compacted mj row before a context reset is never read: its missing
// spill cannot fail indexing, and only retained rows index. The same
// unreadable spill on a retained row indexes title-only.
func TestProjectedTranscriptSkipsDetailReadsBeforeContextBoundary(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	build := func(sessionID string, boundary bool) *MjolnirAdapter {
		t.Helper()
		directory := t.TempDir()
		path := filepath.Join(directory, "mj.sqlite3")
		record := store.TestSession(sessionID, "project")
		if err := store.SaveSessionTo(path, &record); err != nil {
			t.Fatalf("save the session: %v", err)
		}
		padding := strings.Repeat("padding ", 800)
		transcriptItems := []*core.TranscriptItem{{
			StableID: "tool:fetch", Position: 1, CreatedAtMs: 1000, LastChangedAtMs: 1000,
			Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(
				`{"toolCallId":"c1","title":"mcp__mj-agents__fetch","kind":"other","status":"completed","rawInput":{"session_id":"0123456789abcdef","path":"/repo/x","instructions":"` + padding + `"}}`))},
		}}
		position := uint64(1)
		if boundary {
			position++
			transcriptItems = append(transcriptItems, &core.TranscriptItem{
				StableID: core.ContextBoundaryPrefix + "clear-1", Position: position,
				CreatedAtMs: int64(position) * 1000, LastChangedAtMs: int64(position) * 1000,
				Body: core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"cleared"}`)}},
			})
		}
		position++
		transcriptItems = append(transcriptItems, &core.TranscriptItem{
			StableID: "item:after", Position: position, LatestContentEventOrdinal: &position,
			CreatedAtMs: int64(position) * 1000, LastChangedAtMs: int64(position) * 1000,
			Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"after reset"}}`)}},
		})
		projection := core.MaterializedSessionEmpty(sessionID)
		projection.AppliedEventOrdinal = position
		projection.AppliedEventDigest = strings.Repeat("a", 64)
		projection.Transcript = transcriptItems
		if err := store.SaveMaterializedSessionTo(path, &projection); err != nil {
			t.Fatalf("save the projection: %v", err)
		}
		spilled, err := store.SpillAndTrimSettledToolsThroughFrom(path, sessionID, position)
		if err != nil {
			t.Fatalf("spill settled tools: %v", err)
		}
		if len(spilled) != 1 {
			t.Fatalf("spilled %d rows, want the fetch row", len(spilled))
		}
		frame := filepath.Join(directory, "tool-details", sessionID+".mjtd")
		if err := os.Remove(frame); err != nil {
			t.Fatalf("remove the spill frame: %v", err)
		}
		adapter := adapterTestAdapterWithLive(directory, sessionID, map[string]int64{sessionID: 1})
		adapter.databasePath = &path
		return adapter
	}

	adapter := build("mj-before-boundary", true)
	indexed, err := adapter.projectedTranscript("mj-before-boundary")
	if err != nil {
		t.Fatalf("projecting past a reset hid the row: %v", err)
	}
	var texts []string
	for _, message := range indexed.messages {
		texts = append(texts, message.Text)
	}
	if want := []string{"after reset"}; !reflect.DeepEqual(texts, want) {
		t.Fatalf("got %q, want %q", texts, want)
	}

	adapter = build("mj-after-boundary", false)
	indexed, err = adapter.projectedTranscript("mj-after-boundary")
	if err != nil {
		t.Fatalf("projecting with an unreadable spill: %v", err)
	}
	texts = texts[:0]
	for _, message := range indexed.messages {
		texts = append(texts, message.Text)
	}
	if want := []string{"→ mj-agents.fetch() ⇒ ok · 0 lines", "after reset"}; !reflect.DeepEqual(texts, want) {
		t.Fatalf("got %q, want %q", texts, want)
	}
}

// A trimmed mj row whose summary shows no input field (handback) never
// queues a spill read; a trimmed fetch row does.
func TestOnlyMjolnirToolsWithSummaryFieldsReadTheirSpill(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	index := newTranscriptIndex[core.TerminalOutputRecord]()
	for i, call := range []string{
		`{"toolCallId":"h","title":"mcp__mj-agents__handback","kind":"other","status":"completed","rawInput":{"message":"report"},"content":[{"type":"content","content":{"type":"text","text":"ok"}}]}`,
		`{"toolCallId":"f","title":"mcp__mj-agents__fetch","kind":"other","status":"completed","rawInput":{"session_id":"0123456789abcdef","path":"/repo/x"},"content":[{"type":"content","content":{"type":"text","text":"ok"}}]}`,
	} {
		item := &core.TranscriptItem{
			StableID: "tool:" + strconv.Itoa(i), Position: uint64(i + 1), CreatedAtMs: 1000, LastChangedAtMs: 1000,
			Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(call))},
		}
		if !transcript.CompactToolCallForRetention(&item.Body) {
			t.Fatalf("compacting %s changed nothing", item.StableID)
		}
		body := item.Body.(core.TranscriptBodyTool)
		index.tool(item.StableID, item.Position, item.CreatedAtMs, body.Call.Value(), body.Presentation, nil, nil, item)
	}
	if len(index.pendingDetails) != 1 || index.pendingDetails[0].tool.Tool != "fetch" {
		t.Fatalf("pending spill reads = %+v, want only the fetch row", index.pendingDetails)
	}
}

func TestATrimmedToolRowShowsTheUnwrappedErrorMessage(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	call := json.RawMessage(`{"toolCallId":"c1","title":"Run mcp_mj-agents_fetch","kind":"other","status":"failed","rawInput":{"session_id":"0123456789abcdef","path":"/repo/x"},"content":[{"type":"content","content":{"type":"text","text":"{\n  \"message\": \"backend exploded\",\n  \"is_error\": true\n}"}}]}`)
	item := &core.TranscriptItem{
		StableID:        "tool:c1",
		Position:        1,
		CreatedAtMs:     1000,
		LastChangedAtMs: 1000,
		Body:            core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(call)},
	}
	if !transcript.CompactToolCallForRetention(&item.Body) {
		t.Fatal("compaction changed nothing")
	}
	trimmed, ok := item.Body.(core.TranscriptBodyTool)
	if !ok || trimmed.Presentation == nil || !trimmed.Presentation.DetailTrimmed {
		t.Fatalf("missing trimmed presentation: %T %+v", item.Body, trimmed.Presentation)
	}
	if trimmed.Presentation.ErrorSnippet == nil || *trimmed.Presentation.ErrorSnippet != "backend exploded" {
		t.Fatalf("stored snippet %v, want the unwrapped message", trimmed.Presentation.ErrorSnippet)
	}
	if trimmed.Presentation.FirstErrorLine != nil {
		t.Fatalf("legacy first line kept: %q", *trimmed.Presentation.FirstErrorLine)
	}
	projection := core.MaterializedSessionEmpty("trimmed-envelope")
	projection.Transcript = append(projection.Transcript, item)
	indexed, err := projectedTranscriptOf(&projection)
	if err != nil {
		t.Fatalf("projected transcript: %v", err)
	}
	messages := indexed.messages
	if len(messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(messages))
	}
	want := "→ mj-agents.fetch() ⇒ error · 4 lines — backend exploded"
	if messages[0].Text != want {
		t.Fatalf("got %q, want %q", messages[0].Text, want)
	}
}

// Rows settled before ErrorSnippet existed: an untrimmed failed row
// still has its full output, so the legacy "{" first line must not
// win; a legacy trimmed row has only its raw first line, which renders
// collapsed and capped as older builds rendered it.
func TestUntrimmedLegacyAndLegacyTrimmedToolRowsRenderTheirErrorText(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	envelopeCall := json.RawMessage(`{"toolCallId":"c1","title":"Run mcp_mj-agents_fetch","kind":"other","status":"failed","rawInput":{"session_id":"0123456789abcdef","path":"/repo/x"},"content":[{"type":"content","content":{"type":"text","text":"{\n  \"message\": \"backend exploded\",\n  \"is_error\": true\n}"}}]}`)
	brace := "{"
	fourLines := uint64(4)
	failed := true
	rawLine := "   alpha\t beta   " + strings.Repeat("y", 130)
	threeLines := uint64(3)
	jsonLine := `{"message": "fragment", "code": 7}`
	twoLines := uint64(2)
	for _, c := range []struct {
		name string
		item *core.TranscriptItem
		want string
	}{
		{
			"untrimmed legacy row renders its full output",
			&core.TranscriptItem{
				StableID: "tool:c1", Position: 1, CreatedAtMs: 1000, LastChangedAtMs: 1000,
				Body: core.TranscriptBodyTool{
					Call: core.OpaqueToolCallFromValue(envelopeCall),
					Presentation: &core.ToolCallPresentation{
						OutputLineCount: &fourLines, OutputIsError: &failed, FirstErrorLine: &brace,
					},
				},
			},
			"→ mj-agents.fetch(01234567, /repo/x) ⇒ error · 4 lines — backend exploded",
		},
		{
			"legacy trimmed row renders its raw line collapsed and capped",
			&core.TranscriptItem{
				StableID: "tool:c2", Position: 1, CreatedAtMs: 1000, LastChangedAtMs: 1000,
				Body: core.TranscriptBodyTool{
					Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"c2","title":"Run mcp_mj-agents_fetch","kind":"other","status":"failed"}`)),
					Presentation: &core.ToolCallPresentation{
						OutputLineCount: &threeLines, OutputIsError: &failed, FirstErrorLine: &rawLine, DetailTrimmed: true,
					},
				},
			},
			"→ mj-agents.fetch() ⇒ error · 3 lines — alpha beta " + strings.Repeat("y", 108) + "…",
		},
		{
			"legacy trimmed row with a json first line renders it whole",
			&core.TranscriptItem{
				StableID: "tool:c3", Position: 1, CreatedAtMs: 1000, LastChangedAtMs: 1000,
				Body: core.TranscriptBodyTool{
					Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"c3","title":"Run mcp_mj-agents_fetch","kind":"other","status":"failed"}`)),
					Presentation: &core.ToolCallPresentation{
						OutputLineCount: &twoLines, OutputIsError: &failed, FirstErrorLine: &jsonLine, DetailTrimmed: true,
					},
				},
			},
			`→ mj-agents.fetch() ⇒ error · 2 lines — {"message": "fragment", "code": 7}`,
		},
	} {
		projection := core.MaterializedSessionEmpty("legacy-" + c.item.StableID)
		projection.Transcript = append(projection.Transcript, c.item)
		indexed, err := projectedTranscriptOf(&projection)
		if err != nil {
			t.Fatalf("%s: projected transcript: %v", c.name, err)
		}
		messages := indexed.messages
		if len(messages) != 1 {
			t.Fatalf("%s: messages = %d, want 1", c.name, len(messages))
		}
		if messages[0].Text != c.want {
			t.Fatalf("%s: got %q, want %q", c.name, messages[0].Text, c.want)
		}
	}
}

func TestProjectedTranscriptIndexesPlanThoughtsAndSystemNotices(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	projection := core.MaterializedSessionEmpty("transcript-events")
	for _, entry := range []struct {
		position uint64
		body     core.TranscriptBody
	}{
		{1, core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"plan the work"}`)}}},
		{2, core.TranscriptBodyThought{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"consider zephyr"}}`)}}},
		{3, core.TranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[{"content":"zephyr plan step","priority":"high","status":"in_progress"}]}`)}},
		{4, core.TranscriptBodyPlanProposal{ProposalID: "proposal-1", Plan: "Approve zephyr plan"}},
		{5, core.TranscriptBodySystem{Text: "zephyr history unavailable"}},
	} {
		projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
			StableID:        "item-" + strconv.FormatUint(entry.position, 10),
			Position:        entry.position,
			CreatedAtMs:     int64(entry.position) * 1000,
			LastChangedAtMs: int64(entry.position) * 1000,
			Body:            entry.body,
		})
	}

	indexed, err := projectedTranscriptOf(&projection)
	if err != nil {
		t.Fatalf("projected transcript: %v", err)
	}

	type roleText struct {
		role brokksessionwiki.Role
		text string
	}
	var got []roleText
	for _, message := range indexed.messages {
		got = append(got, roleText{message.Role, message.Text})
	}
	want := []roleText{
		{brokksessionwiki.RoleUser, "plan the work"},
		{brokksessionwiki.RoleAssistant, "consider zephyr"},
		{brokksessionwiki.RoleAssistant, "[running] zephyr plan step"},
		{brokksessionwiki.RoleAssistant, "Approve zephyr plan"},
		{brokksessionwiki.RoleTool, "zephyr history unavailable"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("messages = %v, want %v", got, want)
	}
}

func TestOpeningForSyncKeepsToolOutputAsSummaries(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	if _, err := brokksessionwiki.SetToolOutputMode(connection, brokksessionwiki.ToolOutputModeFull); err != nil {
		t.Fatalf("set the full mode: %v", err)
	}
	connection.Close()

	reopened, err := openForSync()
	if err != nil {
		t.Fatalf("open for sync: %v", err)
	}
	defer reopened.Close()

	mode, err := brokksessionwiki.ReadToolOutputMode(reopened)
	if err != nil {
		t.Fatalf("read the mode: %v", err)
	}
	if mode != brokksessionwiki.ToolOutputModeSummary {
		t.Errorf("tool output mode = %q, want %q", mode, brokksessionwiki.ToolOutputModeSummary)
	}
}

// An older `sessionwiki` command rebuilt the shared index at its own schema
// after Mjolnir's last full pass, through SessionWiki's real rebuild.
//
// Hard-won: 4ce2f9a78: an index an older SessionWiki wrote was refused for good, and nothing else rebuilt it.
// Hard-won: acd65766f: a coalesced later incremental success hid a failed full pass.
func TestAFailedFullSyncCarriesCoverageIntoItsRequestedSuccessor(t *testing.T) {
	wiki := InertWikiIndexer()
	func() {
		state := wiki.inner.lock()
		defer wiki.inner.mu.Unlock()
		lastSuccess := int64(1_700_000_000)
		state.lastSuccess = &lastSuccess
	}()
	// Rust's waiter is a future that only runs when polled, and this test
	// does not poll it between publications: its watch coalesces them. The
	// request is made at its first poll and the wait afterwards, so the
	// request comes first and the wait last.
	target := wiki.RequestSync(true)
	pending, cancel := context.WithCancel(context.Background())
	cancel()
	if err := wiki.waitCovered(pending, target); !errors.Is(err, context.Canceled) {
		t.Fatalf("the waiter is not pending: %v", err)
	}
	first, full, since, ok := wiki.inner.startNextPass()
	if !ok {
		t.Fatal("the requested pass did not start")
	}
	if !full {
		t.Error("the first pass is not full")
	}
	if since != nil {
		t.Errorf("since = %d, want none", *since)
	}
	next := wiki.RequestSync(false)
	finish := func(generation uint64, full bool, startedEpoch int64, result error) {
		state := wiki.inner.lock()
		defer wiki.inner.mu.Unlock()
		state.finishPass(generation, full, startedEpoch, result)
		wiki.inner.publish(state)
	}
	finish(first, full, 1_700_000_001, errors.New("full pass failed"))
	second, full, since, ok := wiki.inner.startNextPass()
	if !ok {
		t.Fatal("the queued pass did not start")
	}
	if second != next {
		t.Errorf("second generation = %d, want %d", second, next)
	}
	if !full {
		t.Error("the queued ordinary request must cover the failed full pass")
	}
	if since != nil {
		t.Errorf("a valid prior full pass must not narrow this retry: since = %d", *since)
	}
	finish(second, full, 1_700_000_002, nil)
	if err := wiki.waitCovered(context.Background(), target); err != nil {
		t.Fatalf("the waiter: %v", err)
	}
	if _, _, _, ok := wiki.inner.startNextPass(); ok {
		t.Error("failure did not schedule a hidden generation")
	}
	// With no successor request, a failure remains terminal and does not run.
	third := wiki.RequestSync(true)
	_, full, _, ok = wiki.inner.startNextPass()
	if !ok {
		t.Fatal("the third pass did not start")
	}
	finish(third, full, 1_700_000_003, errors.New("still unavailable"))
	if _, _, _, ok := wiki.inner.startNextPass(); ok {
		t.Error("a failure with no successor request ran again")
	}
	fourth := wiki.RequestSync(false)
	generation, full, since, ok := wiki.inner.startNextPass()
	if !ok {
		t.Fatal("the fourth pass did not start")
	}
	if generation != fourth {
		t.Errorf("fourth generation = %d, want %d", generation, fourth)
	}
	if !full {
		t.Error("the fourth pass is not full")
	}
	if since != nil {
		t.Errorf("since = %d, want none", *since)
	}
}

func TestAnIndexAnOlderSessionwikiWroteIsUpgradedOrRebuiltAndNeedsAFullPass(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	source := adapterTestAdapter(directory, sessionID)
	marker := filepath.Join(directory, "sessionwiki-built")
	adapterTestSync(t, connection, source)
	filled, err := indexStampOf(connection)
	if err != nil {
		t.Fatalf("read the stamp: %v", err)
	}
	recordFullPass(marker, filled)
	adapterTestSync(t, connection, source)
	again, err := indexStampOf(connection)
	if err != nil {
		t.Fatalf("read the stamp: %v", err)
	}
	if again != filled {
		t.Errorf("a pass must not move the generation incremental passes are judged by: %v then %v", filled, again)
	}
	if !fullPassHolds(marker, filled) {
		t.Fatal("the marker does not hold")
	}

	// One schema behind upgrades in place and keeps the indexed rows; two
	// behind is rebuilt and loses them. Both need a full pass afterwards.
	for _, step := range []struct {
		behind    int64
		keepsRows bool
	}{{1, true}, {2, false}} {
		older := brokksessionwiki.SchemaVersion - step.behind
		if step.behind == 1 {
			// A real schema-9 index still holds the provenance tables the
			// in-place upgrade drops; dropping them moves the schema cookie.
			if _, err := connection.Exec(`CREATE TABLE touched(session_id TEXT NOT NULL, path TEXT NOT NULL);
                         CREATE TABLE edits(session_id TEXT NOT NULL, path TEXT NOT NULL);`); err != nil {
				t.Fatalf("create the provenance tables: %v", err)
			}
		}
		if _, err := connection.Exec("PRAGMA user_version = " + strconv.FormatInt(older, 10)); err != nil {
			t.Fatalf("set the schema: %v", err)
		}
		connection.Close()
		if version := currentIndexVersion(); version != (indexVersion{kind: indexVersionOlder, found: older}) {
			t.Fatalf("index version = %+v, want older %d", version, older)
		}
		if state := IndexState(); state != client.WikiIndexStateIndexing {
			t.Errorf("index state = %v, want indexing", state)
		}
		readable, err := readableIndex()
		if err != nil || readable != nil {
			if readable != nil {
				readable.Close()
			}
			t.Fatalf("readable index = %v, %v, want none", readable, err)
		}
		pending, err := unindexed(source, []string{sessionID})
		if err != nil {
			t.Fatalf("unindexed: %v", err)
		}
		if !slices.Equal(pending, []string{sessionID}) {
			t.Errorf("a row in a cache the next write may drop does not count as indexed: %v", pending)
		}
		if !indexIsWritable() {
			t.Error("an older index is not writable")
		}

		connection, err = openForSync()
		if err != nil {
			t.Fatalf("open for sync: %v", err)
		}
		upgraded, err := indexStampOf(connection)
		if err != nil {
			t.Fatalf("read the stamp: %v", err)
		}
		if upgraded.schema != brokksessionwiki.SchemaVersion {
			t.Errorf("schema = %d, want %d", upgraded.schema, brokksessionwiki.SchemaVersion)
		}
		if fullPassHolds(marker, upgraded) {
			t.Errorf("an upgraded cache must get a full pass (schema %d -> %d)", older, brokksessionwiki.SchemaVersion)
		}
		found, err := wikiSessionForTest(sessionID, map[string]struct{}{})
		if err != nil {
			t.Fatalf("find the session: %v", err)
		}
		if (found != nil) != step.keepsRows {
			t.Errorf("schema %d -> %d: the session is found = %v, want %v", older, brokksessionwiki.SchemaVersion, found != nil, step.keepsRows)
		}
	}

	// A newer index is the one case left alone.
	if _, err := connection.Exec("PRAGMA user_version = " + strconv.FormatInt(brokksessionwiki.SchemaVersion+1, 10)); err != nil {
		t.Fatalf("set the schema: %v", err)
	}
	connection.Close()
	if state := IndexState(); state != client.WikiIndexStateVersionMismatch {
		t.Errorf("index state = %v, want version mismatch", state)
	}
	if indexIsWritable() {
		t.Error("a newer index is writable")
	}
	refusal, refused := checkIndexWrite()
	if !refused {
		t.Fatal("no refusal for a newer index")
	}
	text := refusal.String()
	if !strings.Contains(text, "index schema "+strconv.FormatInt(brokksessionwiki.SchemaVersion+1, 10)) {
		t.Errorf("%s", text)
	}
	if !strings.Contains(text, "supports schema "+strconv.FormatInt(brokksessionwiki.SchemaVersion, 10)) {
		t.Errorf("%s", text)
	}
	if readable, err := readableIndex(); err != nil || readable != nil {
		if readable != nil {
			readable.Close()
		}
		t.Errorf("readable index = %v, %v, want none", readable, err)
	}
}

// Hard-won: a0eaab301: the documented install stayed at schema-8 sessionwiki 0.33.1, which rebuilt the daemon's schema-9 index down.
func TestTheDocumentedSessionwikiInstallIsTheLinkedVersion(t *testing.T) {
	// The library is the port in internal/brokksessionwiki, which names the
	// release it is a port of; the page is read from the repository.
	docsBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "src", "content", "docs", "sessions.md"))
	if err != nil {
		t.Fatalf("read sessions.md: %v", err)
	}
	const crate = "brokk-sessionwiki"
	linked := brokksessionwiki.PortedVersion
	for _, line := range []string{
		"`" + crate + "` crate, version " + linked + ".",
		"cargo install --locked " + crate + "@" + linked + "\n",
	} {
		if !strings.Contains(string(docsBytes), line) {
			t.Errorf("sessions.md must say %s", core.RustDebugString(line))
		}
	}
}

func TestABundleSessionIsIndexedAndSearchableByItsPrimaryRepositoryAndID(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	state := adapterTestStateWithRecord(sessionID, adapterTestBundleRecord(sessionID))
	config := adapterTestBundleConfig()
	source := adapterTestAdapterForState(directory, &state, &config)

	adapterTestSync(t, connection, source)

	if got, want := adapterTestIndexedProject(t, connection, sessionID), "/workspace/"+sessionID+"/bifrost"; got != want {
		t.Errorf("indexed project = %q, want %q", got, want)
	}
	rows, err := queryRowsForTest("bifrost", 10, false)
	if err != nil {
		t.Fatalf("query by repository: %v", err)
	}
	if !slices.ContainsFunc(rows, func(row client.WikiRow) bool { return row.ID == sessionID }) {
		t.Error("the indexed bundle session is found by its repository name")
	}
	pasted := strings.ToUpper(sessionID[:core.ShortIDLen])
	rows, err = queryRowsForTest(pasted, 10, false)
	if err != nil {
		t.Fatalf("query by id: %v", err)
	}
	if len(rows) == 0 || rows[0].ID != sessionID {
		t.Errorf("a pasted session id prefix finds the session first: %v", rows)
	}
}

func TestHistorySearchFindsPlanThoughtAndSystemEvents(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	adapterTestSync(t, connection, adapterTestAdapter(directory, sessionID))

	finds := func(query string, includeToolMatches bool) bool {
		rows, err := queryRowsForTest(query, 10, includeToolMatches)
		if err != nil {
			t.Fatalf("query the index: %v", err)
		}
		return slices.ContainsFunc(rows, func(row client.WikiRow) bool { return row.ID == sessionID })
	}
	// Plans, plan proposals, and thoughts are assistant content.
	for _, query := range []string{"pondering", "zephyr plan step", "Approve zephyr"} {
		if !finds(query, false) {
			t.Errorf("conversational search misses %s", core.RustDebugString(query))
		}
	}
	// System notices are not dialogue, and the default search still finds them.
	if finds("history unavailable", false) {
		t.Error("a conversational search finds a system notice")
	}
	if !finds("history unavailable", true) {
		t.Error("the default search misses a system notice")
	}
}

func TestARawLocalSessionKeepsItsDirectoryWhenIndexed(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "fedcba9876543210fedcba9876543210"
	projectDirectory := "/home/jonathan/Projects/bifrost"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	record := adapterTestRecordTemplate()
	record.ID = sessionID
	record.ProjectDirectory = &projectDirectory
	state := adapterTestStateWithRecord(sessionID, record)
	config := core.DefaultConfig()
	source := adapterTestAdapterForState(directory, &state, &config)

	adapterTestSync(t, connection, source)

	if got := adapterTestIndexedProject(t, connection, sessionID); got != projectDirectory {
		t.Errorf("indexed project = %q, want %q", got, projectDirectory)
	}
}

func TestARowFromThePreviousParseFormatIsReparsedOnce(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	record := adapterTestBundleRecord(sessionID)
	record.UpdatedAt = "2099-01-01T00:00:00Z"
	// The token a build with parse format 5 wrote for the same timestamp.
	// Pinning it here makes a revert of sessionParseFormatVersion stop the
	// reparse this test expects.
	const previousParseFormatVersion int64 = 5
	updated, ok := parseTime(record.UpdatedAt)
	if !ok {
		t.Fatal("the timestamp does not parse")
	}
	previousToken := core.SaturatingAddInt64(
		core.SaturatingAddInt64(
			core.SaturatingMulInt64(updated.Unix(), int64(1)<<(changeTokenSlotBits*2)),
			int64(transcript.SummaryVersion)<<changeTokenSlotBits,
		),
		previousParseFormatVersion,
	)
	state := adapterTestStateWithRecord(sessionID, record)
	config := adapterTestBundleConfig()
	source := adapterTestAdapterForState(directory, &state, &config)
	key := source.keyFor(sessionID)
	TagsTestingIndexRow(t, connection, sessionID, mjolnirTool)
	if _, err := connection.Exec("UPDATE files SET path = ?1, project = '', mtime = ?2 WHERE session_id = ?3", key, previousToken, sessionID); err != nil {
		t.Fatalf("seed the previous row: %v", err)
	}

	adapterTestSync(t, connection, source)

	parsedToken := adapterTestIndexedMtime(t, connection, sessionID)
	if got, want := adapterTestIndexedProject(t, connection, sessionID), "/workspace/"+sessionID+"/bifrost"; got != want {
		t.Errorf("indexed project = %q, want %q", got, want)
	}
	var current int64
	for _, listing := range source.Store().Keys {
		if listing.Key == key {
			current = listing.Token
		}
	}
	if parsedToken != current {
		t.Errorf("parsed token = %d, want %d", parsedToken, current)
	}

	// If the unchanged second sync calls ParseKey again, it will fail.
	unexpected := "unexpected second parse"
	source.mu.Lock()
	source.sessions.projectDirectories[sessionID] = indexedProjectDirectoryResult{err: &unexpected}
	source.mu.Unlock()
	adapterTestSync(t, connection, source)

	if got := adapterTestIndexedMtime(t, connection, sessionID); got != parsedToken {
		t.Errorf("indexed mtime = %d, want %d", got, parsedToken)
	}
	if got, want := adapterTestIndexedProject(t, connection, sessionID), "/workspace/"+sessionID+"/bifrost"; got != want {
		t.Errorf("indexed project = %q, want %q", got, want)
	}
}

// A running session is listed under the same key as a stopped one, with its
// own change token, so it is searchable before it is ever closed and
// reconciliation never archives it. When it stops, the key stays and the
// checkpoint becomes its source.
func TestARunningSessionIsListedWithItsOwnChangeToken(t *testing.T) {
	directory := t.TempDir()
	running := "0123456789abcdef0123456789abcdef"
	neverCheckpointed := "fedcba9876543210fedcba9876543210"
	adapterTestWriteArchive(t, directory, running, 3)
	live := adapterTestAdapterWithLive(directory, running, map[string]int64{running: 1_900_000_000, neverCheckpointed: 1_900_000_001})

	listed := live.Store()
	if listed == nil {
		t.Fatal("the adapter is a shared store")
	}
	keyOf := func(sessionID string) string { return directory + "/" + sessionID }
	want := []brokksessionwiki.StoreKey{
		{Key: keyOf(running), Token: sessionChangeToken(1_900_000_000)},
		{Key: keyOf(neverCheckpointed), Token: sessionChangeToken(1_900_000_001)},
	}
	if !slices.Equal(listed.Keys, want) {
		t.Errorf("a live session's own token replaces the checkpoint's: keys = %v, want %v", listed.Keys, want)
	}

	// Once it stops it leaves the live set, and the checkpoint's own
	// modification time is the token again.
	stopped := adapterTestAdapter(directory, running)
	keys := stopped.Store().Keys
	if len(keys) != 1 {
		t.Fatalf("keys = %v, want one", keys)
	}
	if keys[0].Key != keyOf(running) {
		t.Errorf("key = %q, want %q", keys[0].Key, keyOf(running))
	}
	if keys[0].Token == 1_900_000_000 {
		t.Errorf("token = %d, want the checkpoint's", keys[0].Token)
	}
	defer SkipWhileBrokkSessionwikiUnported(t)
	session, err := stopped.ParseKey(keyOf(running))
	if err != nil {
		t.Fatalf("parse the stopped session: %v", err)
	}
	if session.Title != "the harness title" {
		t.Errorf("a stopped session is parsed from its checkpoint: title = %q", session.Title)
	}
}

// Renaming a session leaves its conversation untouched, so only the record's
// own last update can tell the index the title moved.
func TestARenameMovesASessionChangeToken(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	adapter := adapterTestAdapter(directory, sessionID)
	before := adapter.Store().Keys[0].Token

	func() {
		adapter.mu.Lock()
		defer adapter.mu.Unlock()
		record := adapter.sessions.records.GetMut(sessionID)
		newName := "the new name"
		record.SessionTitleOverride = &newName
		record.UpdatedAt = "2099-01-01T00:00:00Z"
	}()
	after := adapter.Store().Keys[0].Token
	if after <= before {
		t.Errorf("a renamed session is re-indexed: %d then %d", before, after)
	}
	session, err := adapter.ParseKey(directory + "/" + sessionID)
	if err != nil {
		t.Fatalf("parse the renamed session: %v", err)
	}
	if session.Title != "the new name" {
		t.Errorf("title = %q, want the new name", session.Title)
	}

	// Cross the durable index boundary, then discard both the source record
	// and checkpoint, as destruction after archiving does.
	adapterTestSync(t, connection, adapter)
	if err := os.RemoveAll(directory); err != nil {
		t.Fatalf("remove the checkpoints: %v", err)
	}
	row, err := rowByID(connection, sessionID)
	if err != nil || row == nil {
		t.Fatalf("the row is indexed: %v, %v", row, err)
	}
	archived, err := archivedSessionFromRow(connection, row)
	if err != nil {
		t.Fatalf("restore the archived session: %v", err)
	}
	if archived.Title != "the new name" {
		t.Errorf("archived title = %q", archived.Title)
	}
	if got := archived.Snapshot.Session.SessionTitle; got == nil || *got != "the new name" {
		t.Errorf("snapshot title = %v, want the new name", got)
	}
}

// R2-11's fallback. A destroy that outwaits a running sync pass, such as a
// first build, indexes the session on its own from the rows the pass would
// write, and does not wait for the pass. The session is then found by its id
// with no record left, as after the destroy.
//
// Hard-won: ab7d7f49: A session destroyed between sync passes must remain searchable by its ID.
func TestADestroyIndexesTheSessionItselfWhenTheSyncOutlastsTheWait(t *testing.T) {
	TagsTestingLock(t)
	TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	source := adapterTestAdapter(directory, sessionID)

	// The pass that never ends: Rust's `future::pending`.
	forever := make(chan struct{})
	t.Cleanup(func() { close(forever) })
	started := time.Now()
	outcome := indexBeforeDestroyWith(
		context.Background(),
		func() error { <-forever; return nil },
		200*time.Millisecond,
		func() ([]capturedSession, error) { return captureSessionsFrom(source, []string{sessionID}) },
		50*time.Millisecond,
	)

	if outcome != (IndexedBeforeDestroyWrittenDirectly{}) {
		t.Fatalf("outcome = %#v, want written directly", outcome)
	}
	if elapsed := time.Since(started); elapsed >= 10*time.Second {
		t.Errorf("the destroy must not wait for the pass: %v", elapsed)
	}
	found, err := wikiSessionForTest(sessionID, map[string]struct{}{})
	if err != nil || found == nil {
		t.Fatalf("the session is found by its id: %v, %v", found, err)
	}
	if found.Status != client.WikiSessionStatusArchived {
		t.Errorf("status = %v, want archived", found.Status)
	}
	if found.Tool != mjolnirTool {
		t.Errorf("tool = %q", found.Tool)
	}
	if want := directory + "/" + sessionID; found.Path != want {
		t.Errorf("path = %q, want %q", found.Path, want)
	}
	if found.Title != "the harness title" {
		t.Errorf("title = %q", found.Title)
	}
	if found.Harness == nil || *found.Harness != core.HarnessKindCodex {
		t.Errorf("the session's metadata is written beside its row: harness = %v", found.Harness)
	}
	if found.NothingToRestore {
		t.Error("the session has nothing to restore")
	}
}

// While another writer holds the index, as a first build does while it
// parses one tool's sessions, the destroy goes ahead and the rows it read are
// written once the index is free.
//
// Hard-won: ab7d7f49: A busy SessionWiki writer must not make a destroyed session disappear from search.
func TestABusyIndexTakesTheDestroyedSessionOnceItIsFree(t *testing.T) {
	TagsTestingLock(t)
	writer := TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	source := adapterTestAdapter(directory, sessionID)

	forever := make(chan struct{})
	t.Cleanup(func() { close(forever) })
	if _, err := writer.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("hold the index: %v", err)
	}
	outcome := indexBeforeDestroyWith(
		context.Background(),
		func() error { <-forever; return nil },
		50*time.Millisecond,
		func() ([]capturedSession, error) { return captureSessionsFrom(source, []string{sessionID}) },
		50*time.Millisecond,
	)
	if outcome != (IndexedBeforeDestroyDeferred{}) {
		t.Fatalf("outcome = %#v, want deferred", outcome)
	}
	found, err := wikiSessionForTest(sessionID, map[string]struct{}{})
	if err != nil {
		t.Fatalf("look for the session: %v", err)
	}
	if found != nil {
		t.Error("nothing is written while the other writer holds the index")
	}

	if _, err := writer.Exec("COMMIT"); err != nil {
		t.Fatalf("free the index: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		found, err := wikiSessionForTest(sessionID, map[string]struct{}{})
		if err != nil {
			t.Fatalf("look for the session: %v", err)
		}
		if found != nil {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("the deferred row never reached the index")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A destroy of a session the index already holds as it is now runs no sync
// pass, so destroying a workspace or a parent with sub-agents costs one pass
// at most. The token compared is the one SessionWiki stored.
func TestASessionTheIndexHoldsAsItIsNowNeedsNoIndexing(t *testing.T) {
	TagsTestingLock(t)
	TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	neverPrompted := "fedcba9876543210fedcba9876543210"
	adapterTestWriteArchive(t, directory, sessionID, 1)
	source := adapterTestAdapter(directory, sessionID)
	ids := []string{sessionID, neverPrompted}

	pending, err := unindexed(source, ids)
	if err != nil {
		t.Fatalf("unindexed: %v", err)
	}
	if !slices.Equal(pending, []string{sessionID}) {
		t.Errorf("a session with no conversation has nothing to index: %v", pending)
	}
	captured, err := captureSessionsFrom(source, ids)
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if err := writeCaptured(captured); err != nil {
		t.Fatalf("write the captured rows: %v", err)
	}
	pending, err = unindexed(source, ids)
	if err != nil {
		t.Fatalf("unindexed: %v", err)
	}
	if len(pending) != 0 {
		t.Errorf("unindexed after writing = %v, want none", pending)
	}

	// A rename moves the change token, so the row is stale again.
	func() {
		source.mu.Lock()
		defer source.mu.Unlock()
		source.sessions.records.GetMut(sessionID).UpdatedAt = "2099-01-01T00:00:00Z"
	}()
	pending, err = unindexed(source, ids)
	if err != nil {
		t.Fatalf("unindexed: %v", err)
	}
	if !slices.Equal(pending, []string{sessionID}) {
		t.Errorf("unindexed after a rename = %v, want [%s]", pending, sessionID)
	}
}

// Hard-won: #1259: the stock Aider adapter walks $HOME at startup looking for history files.
func TestAdaptersCoverEverySupportedHarnessAndNoUnsupportedTool(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	directory := t.TempDir()
	config := core.DefaultConfig()
	for index, kind := range core.HarnessKindAll {
		home := filepath.Join(directory, "home-"+strconv.Itoa(index))
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatalf("create a home: %v", err)
		}
		config.Profiles["profile-"+strconv.Itoa(index)] = core.NewHarnessProfile(kind, home)
	}
	var names []string
	for _, adapter := range nativeAdapters(&config) {
		names = append(names, adapter.Name())
	}
	slices.Sort(names)
	want := []string{
		"antigravity",
		"claude-code",
		"codex",
		"codex",
		"codex",
		"dsh",
		"grok-build",
		"kimi-code",
		"muse",
		"muse",
		"opencode",
	}
	if !slices.Equal(names, want) {
		t.Errorf("all stores of supported harnesses, none for tools Mjolnir cannot run: %v, want %v", names, want)
	}
	// Both adapters read one native session root, so profiles that name the
	// same home produce one store rather than two.
	museHome := config.Profiles["profile-4"].Home
	profile := config.Profiles["profile-5"]
	profile.Home = museHome
	config.Profiles["profile-5"] = profile
	museAdapters := 0
	for _, adapter := range nativeAdapters(&config) {
		if adapter.Name() == "muse" {
			museAdapters++
		}
	}
	if museAdapters != 1 {
		t.Errorf("muse adapters = %d, want 1", museAdapters)
	}
}

// ended is the newest message's timestamp. The record's UpdatedAt moves only
// on lifecycle changes, so taking ended from it froze a running session's
// header days behind its conversation. Lifecycle changes that re-index the
// row without a new message (a restart adds a timestamped notice and moves
// the activity watermark, a rename moves UpdatedAt) must not move ended
// either; UpdatedAt is only the fallback when no message carries a
// timestamp.
func TestEndedFollowsTheNewestMessageAndNotLifecycleChanges(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	database := filepath.Join(directory, "wiki-test.sqlite3")

	record := adapterTestRecordTemplate()
	record.ID = sessionID
	record.State = core.SessionStateRunning
	if err := store.SaveSessionTo(database, &record); err != nil {
		t.Fatalf("save the record: %v", err)
	}
	var state core.StateState
	state.Sessions.Insert(sessionID, record)
	state.EnvironmentOwners.Insert(sessionID, sessionID)

	item := func(position uint64, createdAtMs int64, text string) *core.TranscriptItem {
		return &core.TranscriptItem{
			StableID:        "prompt-" + strconv.FormatUint(position, 10),
			Position:        position,
			CreatedAtMs:     createdAtMs,
			LastChangedAtMs: createdAtMs,
			Body: core.TranscriptBodyUser{
				Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"` + text + `"}`)},
			},
		}
	}
	ordinal := uint64(0)
	saveProjection := func(watermarkMs int64, items ...*core.TranscriptItem) {
		t.Helper()
		ordinal++
		projection := core.MaterializedSessionEmpty(sessionID)
		projection.LastActivityAtMs = &watermarkMs
		projection.AppliedEventOrdinal = ordinal
		projection.AppliedEventDigest = strings.Repeat("a", 64)
		projection.Transcript = append(projection.Transcript, items...)
		if err := store.SaveMaterializedSessionTo(database, &projection); err != nil {
			t.Fatalf("save the projection: %v", err)
		}
	}
	liveOf := func() map[string]int64 {
		t.Helper()
		activity, err := store.LoadTranscribedSessionActivityFrom(database)
		if err != nil {
			t.Fatalf("load the session activity: %v", err)
		}
		live := map[string]int64{}
		for id, at := range activity {
			var watermark int64
			if at != nil {
				watermark = *at
			}
			live[id] = watermark / 1000
		}
		return live
	}

	const (
		firstMs  = int64(1_900_000_000_000)
		secondMs = int64(1_900_200_000_000)
	)
	saveProjection(firstMs, item(1, firstMs, "first prompt"))
	adapter := &MjolnirAdapter{
		sessionsDir: directory,
		sessions: indexedSessions{
			records:            state.Sessions,
			ownership:          topLevelSnapshotFromState(&state, store.NativeConversations{}),
			projectDirectories: projectDirectoriesOf(&state, nil),
			live:               liveOf(),
			activityError:      false,
		},
		reload:       false,
		databasePath: &database,
	}
	parse := func(step, value string) time.Time {
		t.Helper()
		at, ok := parseTime(value)
		if !ok {
			t.Fatalf("%s: %q does not parse as a time", step, value)
		}
		return at
	}
	var lastIndexedAt time.Time
	// sync re-indexes the session and checks that the row was rewritten
	// (indexed_at advanced) and that ended is wantEnded.
	sync := func(step string, wantEnded time.Time, wantMessages int64) {
		t.Helper()
		adapter.mu.Lock()
		adapter.sessions.records = state.Sessions
		adapter.sessions.live = liveOf()
		adapter.mu.Unlock()
		adapterTestSync(t, connection, adapter)
		var ended, indexedAt string
		var msgCount int64
		if err := connection.QueryRow(
			"SELECT ended, indexed_at, msg_count FROM files WHERE session_id = ?1", sessionID,
		).Scan(&ended, &indexedAt, &msgCount); err != nil {
			t.Fatalf("%s: read the indexed row: %v", step, err)
		}
		if msgCount != wantMessages {
			t.Fatalf("%s: msg_count = %d, want %d", step, msgCount, wantMessages)
		}
		indexed := parse(step+" indexed_at", indexedAt)
		if !indexed.After(lastIndexedAt) {
			t.Fatalf("%s: indexed_at = %v, want after %v (the row was not rewritten)", step, indexed, lastIndexedAt)
		}
		lastIndexedAt = indexed
		if got := parse(step+" ended", ended); got.Unix() != wantEnded.Unix() {
			t.Errorf("%s: ended = %v, want %v", step, got, wantEnded)
		}
	}

	sync("first sync", time.UnixMilli(firstMs), 1)

	// A restart moves the activity watermark and adds a timestamped
	// notice, as the projector does, but no conversation message.
	restartMs := firstMs + 3_600_000
	restart := &core.TranscriptItem{
		StableID:        core.SessionRestartItemPrefix + "2",
		Position:        2,
		CreatedAtMs:     restartMs,
		LastChangedAtMs: restartMs,
		Body:            core.TranscriptBodySystem{Text: core.SessionRestartText},
	}
	saveProjection(restartMs, item(1, firstMs, "first prompt"), restart)
	sync("after a restart", time.UnixMilli(firstMs), 2)

	// A new turn moves ended to its message.
	saveProjection(secondMs, item(1, firstMs, "first prompt"), restart, item(3, secondMs, "second prompt"))
	sync("after a new turn", time.UnixMilli(secondMs), 3)

	// A rename moves UpdatedAt (and the change token) and adds no message.
	renamed := record
	renamed.UpdatedAt = core.FormatChronoRFC3339(time.UnixMilli(secondMs + 3_600_000))
	state.Sessions.Insert(sessionID, renamed)
	sync("after a rename", time.UnixMilli(secondMs), 3)

	// A context reset hides the earlier messages from the index but not
	// from the conversation: ended keeps the last message before it. The
	// watermark passes UpdatedAt so the change token moves.
	clearMs := secondMs + 5_400_000
	cleared := &core.TranscriptItem{
		StableID:        core.ContextBoundaryPrefix + "clear-1",
		Position:        4,
		CreatedAtMs:     clearMs,
		LastChangedAtMs: clearMs,
		Body:            core.TranscriptBodySystem{Text: "context cleared"},
	}
	saveProjection(clearMs, item(1, firstMs, "first prompt"), restart, item(3, secondMs, "second prompt"), cleared)
	sync("after a context reset", time.UnixMilli(secondMs), 0)

	// Messages without a timestamp of their own leave only the fallback.
	// The watermark passes UpdatedAt so the change token moves.
	saveProjection(secondMs+7_200_000, item(1, 0, "first prompt"), restart, item(3, 0, "second prompt"))
	sync("without message timestamps", parse("UpdatedAt", renamed.UpdatedAt), 3)
}
