// Port of the sub-agent tests of mj-controller/src/controller/tests.rs:
// project memory of a child, the delivery of its assignment, the opt-outs a
// child inherits, reviewer and oracle children, and the review tools.

package controller

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func mjolnirPolicy() *core.SubagentPolicy {
	return &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: false}
}

func workerRootOf(id string) string {
	return core.CurrentDataLayout().WorkerRoot(id)
}

func localBareLocator(id string) core.TargetsTargetLocator {
	return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRootOf(id)}
}

func workerRequest(parentID string, taskName string, requestKey string, prompt string) sessiontypes.RegisterSubagentRequest {
	return sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                core.SubagentKindWorker,
		Orchestrator:        false,
		ReviewerLaunch:      nil,
		ParentSessionID:     parentID,
		TaskName:            taskName,
		ProfileID:           "codex",
		Model:               nil,
		Effort:              nil,
		FastMode:            false,
		WorkingDirectory:    "",
		InitialPrompt:       prompt,
		RequestKey:          requestKey,
		ReportRoot:          nil,
		Category:            "straightforward",
	}
}

// A parent working in a managed clone of `project`, as an isolated session does.
func isolatedParent(t *testing.T, controller *Controller, project string, parentID string) (clone string) {
	t.Helper()
	clone = filepath.Join(project, ".mj/clones", parentID)
	requireNoError(t, os.MkdirAll(clone, 0o755))
	parent := store.CheckpointTestSession(parentID)
	parent.TargetTemplateID = "localhost"
	parent.ProjectDirectory = &clone
	parent.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: project,
		SourceRepository:       project,
		WorktreeRoot:           clone,
		Branch:                 "master",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             nil,
	}
	parent.Subagents = mjolnirPolicy()
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRootOf(parentID)}
	controller.State.Sessions.Insert(parentID, parent)
	saveFixtureState(t, controller)
	return clone
}

// A sub-agent's project memory follows its parent's. An isolated session
// (a managed clone) used to give its child an empty index: the child's own
// path named no repository, while the parent had the project's memory. A
// child must read the memory its parent reads, and its writes must reconcile
// into the same canonical store.
// Hard-won: 1023368e708e: isolated-session children received an empty project-memory index.
func TestASubagentOfAnIsolatedSessionSharesItsParentsProjectMemory(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inRegistrationChild(t, "MJ_TEST_SUBAGENT_PROJECT_MEMORY_CHILD") {
		return
	}
	installIsolatedWriter(t)
	project := t.TempDir()
	config := launchRegistrationConfig(t)
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	controller := registrationController(config)
	parentID := "0123456789abcdef0123456789abcdef"
	clone := isolatedParent(t, controller, project, parentID)

	request := workerRequest(parentID, "Review calc.py", "review-calc", "Review calc.py")
	request.ReportRoot = ctlStr("/reports")
	child, err := controller.RegisterSubagent(request)
	requireNoError(t, err)
	childID := child.ChildSessionID
	groupID := child.StartupGroupID()
	initial, err := store.LoadStartupGroup(childID, groupID)
	requireNoError(t, err)
	if len(initial) == 0 {
		t.Fatal("registration saved no startup steps")
	}
	step, err := store.UnmarshalStartupStep([]byte(initial[len(initial)-1].StepJSON))
	requireNoError(t, err)
	prompt, ok := step.(store.StartupStepApiPrompt)
	if !ok || prompt.Text != child.InitialPrompt {
		t.Fatalf("the last startup step is %#v", step)
	}
	// A previous daemon could have committed registration but crashed before
	// writing input. Recovery restores the same brief without rewriting a
	// group that a retry already supplied, even if defaults changed meanwhile.
	connection, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	_, err = connection.Exec("DELETE FROM startup_steps WHERE session_id=?1", childID)
	requireNoError(t, err)
	requireNoError(t, connection.Close())
	requireNoError(t, RecoverRegisteredSubagentStartup(&child, false))
	restored, err := store.LoadStartupGroup(childID, groupID)
	requireNoError(t, err)
	if !reflect.DeepEqual(restored, initial) {
		t.Fatalf("%+v != %+v", restored, initial)
	}
	requireNoError(t, RecoverRegisteredSubagentStartup(&child, true))
	restored, err = store.LoadStartupGroup(childID, groupID)
	requireNoError(t, err)
	if !reflect.DeepEqual(restored, initial) {
		t.Fatalf("%+v != %+v", restored, initial)
	}
	// The child is told its own directory under the parent's report root, and
	// the store remembers it for the parent's wait.
	reportDir := fmt.Sprintf("/reports/%s", childID)
	if !strings.Contains(child.InitialPrompt, reportDir) {
		t.Fatalf("%s", child.InitialPrompt)
	}
	report, err := store.LoadSubagentReport(childID)
	requireNoError(t, err)
	if report.ReportDir == nil || *report.ReportDir != reportDir {
		t.Fatalf("report dir = %v", report.ReportDir)
	}
	// The child records no checkout of its own: it works in its parent's
	// clone, which `State::checkout` derives from the parent's descriptor.
	if controller.State.Sessions.Index(childID).ProjectDirectory != nil {
		t.Fatal("the child records a checkout of its own")
	}
	checkout, err := controller.State.Checkout(childID)
	requireNoError(t, err)
	if directory, ok := checkout.ProjectDirectory(); !ok || directory != clone {
		t.Fatalf("the child works in its parent's clone: %q, %v", directory, ok)
	}

	// Writes reconcile into the parent's canonical store.
	childTarget, ok, err := controller.ProjectMemorySyncTarget(childID)
	requireNoError(t, err)
	if !ok {
		t.Fatal("the child has no project memory target")
	}
	parentTarget, ok, err := controller.ProjectMemorySyncTarget(parentID)
	requireNoError(t, err)
	if !ok {
		t.Fatal("the parent has no project memory target")
	}
	if childTarget.CanonicalRoot != parentTarget.CanonicalRoot {
		t.Fatalf("%q != %q", childTarget.CanonicalRoot, parentTarget.CanonicalRoot)
	}
	// The child's worker is handed the parent's memory identity.
	memoryKey := func(id string) string {
		backend := localBareLocator(id)
		launch, err := controller.currentWorkerLaunchConfig(id, &backend)
		requireNoError(t, err)
		if launch.ProjectMemory == nil {
			t.Fatal("Codex receives project memory")
		}
		return launch.ProjectMemory.ProjectKey
	}
	if memoryKey(childID) != memoryKey(parentID) {
		t.Fatalf("%q != %q", memoryKey(childID), memoryKey(parentID))
	}
}

// A restore deletes the worker's command receipts, so the history decides
// whether a child's assignment is sent again. A prompt that was only queued
// never ran and is still delivered; one that started is not.
// Hard-won: #1535: a Restart re-sent a finished sub-agent's assignment and froze its view.
func TestALaunchDeliversAChildsAssignmentOnlyUntilItsHistoryShowsItStarted(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inRegistrationChild(t, "MJ_TEST_CHILD_ASSIGNMENT_ONCE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		config := launchRegistrationConfig(t)
		config.Targets["localhost"] = core.TargetTemplateLocalBare{}
		controller := registrationController(config)
		parentID := "0123456789abcdef0123456789abcdef"
		isolatedParent(t, controller, t.TempDir(), parentID)
		child, err := controller.RegisterSubagent(workerRequest(parentID, "Review calc.py", "review-calc", "Review calc.py"))
		requireNoError(t, err)
		childID := child.ChildSessionID
		promptID := store.StartupStepID(child.StartupGroupID(), "prompt")
		backend := localBareLocator(childID)
		snapshot := func(items []core.CanonicalTranscriptItem, queued []core.CanonicalQueuedPrompt) core.CanonicalSessionSnapshot {
			return core.CanonicalSessionSnapshot{
				EventFrontier:       uint64(len(items)),
				EventFrontierDigest: strings.Repeat("0", 64),
				Session: core.CanonicalSessionState{
					Execution:     core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
					Configuration: core.SessionConfiguration{},
				},
				Transcript:    items,
				QueuedPrompts: queued,
			}
		}
		textContent := []json.RawMessage{json.RawMessage(`{"type":"text","text":"Review calc.py"}`)}
		assignmentItem := core.CanonicalTranscriptItem{
			StableID:        "user:" + promptID,
			Position:        1,
			CreatedAtMs:     0,
			LastChangedAtMs: 0,
			Body:            core.CanonicalTranscriptBodyUser{Content: textContent},
		}
		queuedAssignment := core.CanonicalQueuedPrompt{
			CommandID:  promptID,
			Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
			Content:    textContent,
			QueuedAtMs: 0,
		}
		initialCommandIDs := func(history workerstaging.LaunchHistory) []string {
			launch, _, _, err := controller.sessionLaunchConfig(childID, &backend, history)
			requireNoError(t, err)
			ids := []string{}
			for _, command := range launch.InitialCommands {
				ids = append(ids, command.CommandID)
			}
			return ids
		}

		// Queued at the checkpoint but never started: the assignment is still owed.
		queuedOnly := snapshot(nil, []core.CanonicalQueuedPrompt{queuedAssignment})
		owed := initialCommandIDs(workerstaging.LaunchHistoryRestored{Snapshot: &queuedOnly})
		if len(owed) == 0 || owed[len(owed)-1] != promptID {
			t.Fatalf("%v", owed)
		}
		// Never started, and nothing queued either (a discarded queue).
		empty := snapshot(nil, nil)
		if got := initialCommandIDs(workerstaging.LaunchHistoryRestored{Snapshot: &empty}); !reflect.DeepEqual(got, owed) {
			t.Fatalf("%v != %v", got, owed)
		}
		if got := initialCommandIDs(workerstaging.LaunchHistoryStored{}); !reflect.DeepEqual(got, owed) {
			t.Fatalf("%v != %v", got, owed)
		}

		// Started: the conversation holds the assignment, so nothing is re-sent.
		started := snapshot([]core.CanonicalTranscriptItem{assignmentItem}, nil)
		if got := initialCommandIDs(workerstaging.LaunchHistoryRestored{Snapshot: &started}); len(got) != 0 {
			t.Fatalf("%v", got)
		}
		// Hard-won: 6f0f854: live-cut recovery must retain the startup delivery fact across
		// the archive format and the fresh relay created by a later resume.
		for _, step := range []struct {
			name      string
			delivered bool
		}{
			{"queued", false},
			{"removed", false},
			{"interrupted", true},
			{"completed", true},
		} {
			assignmentSurvivesALiveCut(t, controller, childID, &backend, promptID, step.name, step.delivered)
		}
		connection, err := sql.Open("sqlite", store.DatabasePath())
		requireNoError(t, err)
		_, err = connection.Exec(fmt.Sprintf(
			"INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES ('%[1]s');"+
				"INSERT INTO materialized_transcript_items(session_id, stable_id, position,"+
				" created_at_ms, last_changed_at_ms, body_json)"+
				" VALUES ('%[1]s', 'user:%[2]s', 1, 0, 0, '{\"kind\":\"user\",\"content\":[]}');", childID, promptID))
		requireNoError(t, err)
		requireNoError(t, connection.Close())
		if got := initialCommandIDs(workerstaging.LaunchHistoryStored{}); len(got) != 0 {
			t.Fatalf("%v", got)
		}
	})
}

// One case of the live-cut loop of the test above: a child's brief, a worker
// relay that holds it in the state `name` says, the cut taken from it, the
// archive written from that cut, and a resume from the archive.
func assignmentSurvivesALiveCut(t *testing.T, controller *Controller, childID string, backend *core.TargetsTargetLocator, promptID string, name string, delivered bool) {
	t.Helper()
	directory := t.TempDir()
	original, _, _, err := controller.sessionLaunchConfig(childID, backend, workerstaging.LaunchHistoryStored{})
	requireNoError(t, err)
	brief := original.InitialCommands[len(original.InitialCommands)-1]
	initial := []core.InitialWorkerCommand{brief}
	if !delivered {
		// Startup's selector occupies dispatch, keeping its brief queued.
		initial = slices.Insert(initial, 0, core.InitialWorkerCommand{
			CommandID: "test-selector",
			Command:   core.RelayCommandSetConfig{Key: "model", Value: "test-model"},
			Optional:  false,
		})
	}
	relay, err := worker.DurableRelayOpenForHarness(directory, childID, "test", core.HarnessKindCodex, initial)
	requireNoError(t, err)
	if name == "removed" {
		response := relay.Handle(core.RelayRequestEnvelope{
			RequestID:       "remove-startup-brief",
			ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestSubmit{
				CommandID: "remove-startup-brief",
				Command:   core.RelayCommandRemoveQueuedPrompt{QueuedCommandID: promptID},
			},
		})
		if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
			t.Fatalf("%+v", response.Body)
		}
	} else if delivered {
		claimed, err := relay.ClaimPendingCommands(true)
		requireNoError(t, err)
		if !slices.ContainsFunc(claimed, func(command core.ClaimedRelayCommand) bool { return command.CommandID == promptID }) {
			t.Fatalf("%s: the brief was not claimed", name)
		}
		if name == "interrupted" {
			_, err = relay.RecordCommandInterrupted(promptID, core.OutcomeReasonRuntimeFailure, "interrupted after start")
			requireNoError(t, err)
		} else if name == "completed" {
			_, err = relay.RecordCommandCompleted(promptID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
			requireNoError(t, err)
		}
	}
	var cut core.LiveSessionBaseline
	if delivered {
		cut, err = relay.LiveSessionBaseline()
		requireNoError(t, err)
	} else {
		// A live cut waits for startup's selector to finish while it
		// holds the queue, so the brief is still queued at the cut.
		receiver := relay.ReserveLiveBaseline()
		if _, ready := receiver.TryRecv(); ready {
			t.Fatalf("%s: the cut was ready", name)
		}
		claimed, err := relay.ClaimPendingCommands(true)
		requireNoError(t, err)
		if len(claimed) != 1 || claimed[0].CommandID != "test-selector" {
			t.Fatalf("%s: %+v", name, claimed)
		}
		_, err = relay.RecordCommandCompleted("test-selector", core.RelayCommandOutcomeConfigured{})
		requireNoError(t, err)
		result, ready := receiver.TryRecv()
		if !ready {
			t.Fatalf("%s: the cut did not arrive", name)
		}
		cut, err = result.Baseline, result.Err
		requireNoError(t, err)
	}
	projection, err := transcript.MaterializedSessionFromLiveBaseline(&cut)
	requireNoError(t, err)
	hasPrompt := slices.ContainsFunc(projection.Transcript, func(item *core.TranscriptItem) bool {
		return item.StableID == "user:"+promptID
	})
	if hasPrompt != delivered {
		t.Fatalf("%s: transcript has the assignment = %v", name, hasPrompt)
	}
	if delivered {
		if projection.Transcript[0].Position >= projection.Transcript[1].Position {
			t.Fatalf("%s: the transcript is out of order", name)
		}
		if !reflect.DeepEqual(cut.DeliveredInitialPrompts[0].Command, brief.Command) {
			t.Fatalf("%s: delivered %#v", name, cut.DeliveredInitialPrompts[0].Command)
		}
		blocks, ok := core.RelayCommandPromptBlocks(brief.Command)
		if !ok {
			t.Fatalf("%s: the brief is not a prompt", name)
		}
		expected := []json.RawMessage{}
		for _, block := range blocks {
			encoded, err := json.Marshal(block)
			requireNoError(t, err)
			expected = append(expected, encoded)
		}
		user, ok := projection.Transcript[0].Body.(core.TranscriptBodyUser)
		if !ok {
			t.Fatalf("%s: first item is %#v", name, projection.Transcript[0].Body)
		}
		if !jsonSlicesEqual(user.Content, expected) {
			t.Fatalf("%s: %v != %v", name, user.Content, expected)
		}
	}
	// Suspend settles the live turn before it writes the canonical archive.
	projection.Execution = core.MaterializedExecutionStateIdle{}
	projection.ActiveTurn = nil
	canonical, err := transcript.CanonicalSessionFromMaterialized(&projection)
	requireNoError(t, err)
	input := CheckpointArchiveInput(childID, canonical.EventFrontier, nil, nil)
	input.CanonicalSession = canonical
	archive := WriteCheckpointArchiveInput(directory, childID, input)
	verified, err := checkpoint.ReadArchiveVerified(archive.ArchivePath)
	requireNoError(t, err)
	restored, err := verified.CanonicalSession()
	requireNoError(t, err)
	// A resume that discards the queue must still deliver an unstarted brief.
	launch, _, _, err := controller.sessionLaunchConfig(childID, backend, workerstaging.LaunchHistoryRestored{Snapshot: &restored})
	requireNoError(t, err)
	owed := slices.ContainsFunc(launch.InitialCommands, func(command core.InitialWorkerCommand) bool { return command.CommandID == promptID })
	if owed != !delivered {
		t.Fatalf("%s: the brief is owed = %v", name, owed)
	}
	fresh := filepath.Join(directory, "resumed-worker")
	resumed, err := worker.DurableRelayOpenForHarness(fresh, childID, "test", core.HarnessKindCodex, launch.InitialCommands)
	requireNoError(t, err)
	deliveries := 0
	// Complete the finite startup prefix, then prove a reopen submits none.
	for {
		claimed, err := resumed.ClaimPendingCommands(true)
		requireNoError(t, err)
		if len(claimed) == 0 {
			break
		}
		for _, command := range claimed {
			if command.CommandID == promptID {
				deliveries++
				_, err = resumed.RecordCommandCompleted(command.CommandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
			} else {
				_, err = resumed.RecordCommandCompleted(command.CommandID, core.RelayCommandOutcomeConfigured{})
			}
			requireNoError(t, err)
		}
	}
	want := 0
	if !delivered {
		want = 1
	}
	if deliveries != want {
		t.Fatalf("%s: deliveries = %d, want %d", name, deliveries, want)
	}
	frontier := resumed.LatestOrdinal()
	resumed.Shutdown()
	reopened, err := worker.DurableRelayOpenForHarness(fresh, childID, "test", core.HarnessKindCodex, launch.InitialCommands)
	requireNoError(t, err)
	if reopened.LatestOrdinal() != frontier {
		t.Fatalf("%s: %d != %d", name, reopened.LatestOrdinal(), frontier)
	}
	claimed, err := reopened.ClaimPendingCommands(true)
	requireNoError(t, err)
	if len(claimed) != 0 {
		t.Fatalf("%s: a reopen claimed %d commands", name, len(claimed))
	}
	reopened.Shutdown()
	relay.Shutdown()
}

// sameJSON compares two values by their serialized form: Go keeps a nil
// and an empty list apart where Rust's derived equality does not.
func sameJSON(t *testing.T, left any, right any) bool {
	t.Helper()
	first, err := json.Marshal(left)
	requireNoError(t, err)
	second, err := json.Marshal(right)
	requireNoError(t, err)
	return string(first) == string(second)
}

func jsonSlicesEqual(left []json.RawMessage, right []json.RawMessage) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		var a, b any
		if json.Unmarshal(left[i], &a) != nil || json.Unmarshal(right[i], &b) != nil || !reflect.DeepEqual(a, b) {
			return false
		}
	}
	return true
}

// `mj new --no-project-memory --no-github-events` is per session: the session and
// its children inherit both flags. Project memory is absent while peer
// messaging remains available regardless of the GitHub target opt-out.
func TestASubagentOfAnOptedOutSessionGetsNoProjectMemoryAndNoGithubEvents(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inRegistrationChild(t, "MJ_TEST_SUBAGENT_OPT_OUT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	project := t.TempDir()
	config := launchRegistrationConfig(t)
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	mailboxes := true
	controller := registrationController(config)
	session := func(id string, optedOut bool) core.SessionRecord {
		record := store.CheckpointTestSession(id)
		record.TargetTemplateID = "localhost"
		record.ProjectDirectory = &project
		record.Subagents = mjolnirPolicy()
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRootOf(id)}
		record.NoProjectMemory = optedOut
		record.NoGithubEvents = optedOut
		record.NoGithubCredentials = optedOut
		return record
	}
	optedOutID := "0123456789abcdef0123456789abcdef"
	ordinaryID := "fedcba9876543210fedcba9876543210"
	controller.State.Sessions.Insert(optedOutID, session(optedOutID, true))
	controller.State.Sessions.Insert(ordinaryID, session(ordinaryID, false))
	saveFixtureState(t, controller)

	request := workerRequest(optedOutID, "Review calc.py", "review-calc", "Review calc.py")
	request.ReportRoot = ctlStr("/reports")
	registered, err := controller.RegisterSubagent(request)
	requireNoError(t, err)
	childID := registered.ChildSessionID
	childRecord := controller.State.Sessions.Index(childID)
	if !childRecord.NoProjectMemory || !childRecord.NoGithubEvents || !childRecord.NoGithubCredentials {
		t.Fatalf("%+v", childRecord)
	}
	durable, err := store.ReadDurableSessionRecord(childID)
	requireNoError(t, err)
	if durable == nil || !durable.NoGithubCredentials {
		t.Fatal("the opt-out of credentials was not durable")
	}

	launch := func(id string) core.WorkerLaunchConfig {
		backend := localBareLocator(id)
		config, err := controller.currentWorkerLaunchConfig(id, &backend)
		requireNoError(t, err)
		return config
	}
	for _, id := range []string{optedOutID, childID} {
		config := launch(id)
		if config.ProjectMemory != nil {
			t.Fatalf("%s: project memory", id)
		}
		if !config.AgentMailboxesEnabled {
			t.Fatalf("%s: mailboxes are off", id)
		}
		if !config.NoGithubCredentials {
			t.Fatalf("%s: GitHub credentials", id)
		}
		if _, ok, err := controller.ProjectMemorySyncTarget(id); err != nil || ok {
			t.Fatalf("%s: sync target %v, %v", id, ok, err)
		}
	}
	ordinary := launch(ordinaryID)
	if ordinary.ProjectMemory == nil {
		t.Fatal("the ordinary session has no project memory")
	}
	if ordinary.NoGithubCredentials {
		t.Fatal("the ordinary session has no GitHub credentials")
	}
	if ordinary.AgentMailboxesEnabled != mailboxes {
		t.Fatalf("mailboxes = %v", ordinary.AgentMailboxesEnabled)
	}
	if _, ok, err := controller.ProjectMemorySyncTarget(ordinaryID); err != nil || !ok {
		t.Fatalf("the ordinary session has no sync target: %v, %v", ok, err)
	}
}

// Hard-won: 10e9fd277: managed children could not register their requested reviewer sessions.
func TestReviewerChildrenUseTheResolvedProfileWithoutDelegationPolicyOrCapacity(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inRegistrationChild(t, "MJ_TEST_REVIEWER_CHILD_REGISTRATION") {
		return
	}
	installIsolatedWriter(t)
	project := t.TempDir()
	config := launchRegistrationConfig(t)
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	config.Subagents.MaxConcurrent = 0
	effort := "high"
	config.Subagents.Oracle = []core.SubagentChoice{{Model: "oracle-model", Effort: &effort}}
	config.Profiles["resolved-reviewer"] = config.Profiles["codex"]
	parentID := "0123456789abcdef0123456789abcdef"
	parent := store.CheckpointTestSession(parentID)
	parent.TargetTemplateID = "localhost"
	parent.ProjectDirectory = &project
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRootOf(parentID)}
	controller := registrationController(config)
	controller.State.Sessions.Insert(parentID, parent)
	saveFixtureState(t, controller)
	launch, err := controller.ReviewerLaunchConfig(parentID, "resolved-reviewer", 0, nil)
	requireNoError(t, err)
	launch.Model = ctlStr("resolved-model")
	launch.Effort = ctlStr("high")
	request := sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                core.SubagentKindReviewer,
		Orchestrator:        false,
		ReviewerLaunch:      &launch,
		ParentSessionID:     parentID,
		TaskName:            "review",
		ProfileID:           "resolved-reviewer",
		Model:               launch.Model,
		Effort:              launch.Effort,
		FastMode:            false,
		WorkingDirectory:    "",
		InitialPrompt:       "Review and hand back JSON",
		RequestKey:          "same-request",
		ReportRoot:          nil,
		Category:            "reviewer",
	}
	child, err := controller.RegisterSubagent(request)
	requireNoError(t, err)
	again, err := controller.RegisterSubagent(request)
	requireNoError(t, err)
	// Rust compares the records by value, where an empty list and an absent
	// one are the same; the records are compared by their serialized form.
	if !sameJSON(t, again, child) {
		t.Fatalf("registration is idempotent: %+v != %+v", again, child)
	}
	if child.Kind != core.SubagentKindReviewer {
		t.Fatalf("kind = %v", child.Kind)
	}
	// A reviewer carries no project memory even though its parent does: the
	// staged profile then holds none (#1580, memory was 99.96% of its upload).
	if controller.State.Sessions.Index(parentID).NoProjectMemory || !controller.State.Sessions.Index(child.ChildSessionID).NoProjectMemory {
		t.Fatal("a reviewer must carry no project memory while its parent does")
	}
	if child.ProfileID != "resolved-reviewer" {
		t.Fatalf("profile = %q", child.ProfileID)
	}
	if child.Model == nil || *child.Model != "resolved-model" {
		t.Fatalf("model = %v", child.Model)
	}
	if !child.HandbackTool {
		t.Fatal("the reviewer has no handback tool")
	}
	report, err := store.LoadSubagentReport(child.ChildSessionID)
	requireNoError(t, err)
	if report.ReportDir != nil {
		t.Fatalf("report dir = %v", report.ReportDir)
	}
	// Review is on, so the launch files show who may request it.
	controller.Config.Review = core.ReviewConfigLegacyDefault()
	backend := localBareLocator(child.ChildSessionID)
	workerLaunch, err := controller.currentWorkerLaunchConfig(child.ChildSessionID, &backend)
	requireNoError(t, err)
	if workerLaunch.ReviewerLaunch == nil || !sameJSON(t, *workerLaunch.ReviewerLaunch, launch) {
		t.Fatalf("reviewer launch = %+v", workerLaunch.ReviewerLaunch)
	}
	if workerLaunch.ExecutionPolicy != launch.ExecutionPolicy {
		t.Fatalf("execution policy = %v, want %v", workerLaunch.ExecutionPolicy, launch.ExecutionPolicy)
	}
	if !reflect.DeepEqual(workerLaunch.InitialModel, launch.Model) {
		t.Fatalf("initial model = %v", workerLaunch.InitialModel)
	}
	if workerLaunch.ReviewCapture {
		t.Fatal("a reviewer captures review")
	}
	if workerLaunch.ReviewTools() {
		t.Fatal("a reviewer never requests review")
	}
	if role, ok := workerLaunch.SubagentMCPRole(); !ok || role != core.SubagentMcpRoleChild {
		t.Fatalf("role = %v, %v", role, ok)
	}
	if _, present := workerLaunch.Environment[core.ChildReportDirEnv]; present {
		t.Fatal("a reviewer has a report directory")
	}
	if !strings.Contains(workerLaunch.HarnessHome, child.ChildSessionID) {
		t.Fatalf("harness home = %q", workerLaunch.HarnessHome)
	}
	oracleRequest := sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                core.SubagentKindOracle,
		Orchestrator:        false,
		ReviewerLaunch:      nil,
		ParentSessionID:     parentID,
		TaskName:            "oracle",
		ProfileID:           "resolved-reviewer",
		Model:               ctlStr("oracle-model"),
		Effort:              ctlStr("high"),
		FastMode:            false,
		WorkingDirectory:    "",
		InitialPrompt:       "Question:\nWhich option?",
		RequestKey:          "oracle-first",
		ReportRoot:          ctlStr("/reports"),
		Category:            "oracle",
	}
	oracle, err := controller.RegisterSubagent(oracleRequest)
	requireNoError(t, err)
	wantPrompt := fmt.Sprintf("Your report directory is /reports/%s.\n\n%s\n\nQuestion:\nWhich option?",
		oracle.ChildSessionID, core.ReadOnlyTaskScope)
	if oracle.InitialPrompt != wantPrompt {
		t.Fatalf("%q != %q", oracle.InitialPrompt, wantPrompt)
	}
	if oracle.Model == nil || *oracle.Model != "oracle-model" || oracle.Effort == nil || *oracle.Effort != "high" {
		t.Fatalf("model %v effort %v", oracle.Model, oracle.Effort)
	}
	if !oracle.HandbackTool {
		t.Fatal("the oracle has no handback tool")
	}
	oracleBackend := localBareLocator(oracle.ChildSessionID)
	oracleLaunch, err := controller.currentWorkerLaunchConfig(oracle.ChildSessionID, &oracleBackend)
	requireNoError(t, err)
	if oracleLaunch.ReviewTools() {
		t.Fatal("the oracle never requests review")
	}
	oracleSession := controller.State.Sessions.Index(oracle.ChildSessionID)
	if oracleSession.Subagents == nil || oracleSession.Subagents.Mode != core.SubagentPolicyNone {
		t.Fatalf("oracle policy = %+v", oracleSession.Subagents)
	}
	museParentID := "fedcba9876543210fedcba9876543210"
	museParent := *controller.State.Sessions.Index(parentID)
	museParent.ID = museParentID
	museParent.HarnessKind = core.HarnessKindKimi
	museParent.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRootOf(museParentID)}
	requireNoError(t, store.SaveSession(&museParent))
	museOwner, err := store.SessionEnvironmentOwner(museParentID)
	requireNoError(t, err)
	if museOwner == nil {
		t.Fatal("saving a session binds it to an environment")
	}
	controller.State.EnvironmentOwners.Insert(museParentID, *museOwner)
	controller.State.Sessions.Insert(museParentID, museParent)
	museProfile := controller.Config.Profiles["resolved-reviewer"]
	museProfile.Kind = core.HarnessKindMuse
	controller.Config.Profiles["oracle-muse"] = museProfile
	museOracle, err := controller.RegisterSubagent(sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                core.SubagentKindOracle,
		Orchestrator:        false,
		ReviewerLaunch:      nil,
		ParentSessionID:     museParentID,
		TaskName:            "oracle",
		ProfileID:           "oracle-muse",
		Model:               ctlStr("muse-model"),
		Effort:              nil,
		FastMode:            false,
		WorkingDirectory:    "",
		InitialPrompt:       "Question:\nWhy?",
		RequestKey:          "muse-oracle",
		ReportRoot:          ctlStr("/reports"),
		Category:            "oracle",
	})
	requireNoError(t, err)
	if museOracle.HandbackTool {
		t.Fatal("a Muse oracle has a handback tool")
	}
	if !strings.HasSuffix(museOracle.InitialPrompt, "Question:\nWhy?") {
		t.Fatalf("%q", museOracle.InitialPrompt)
	}
	if !strings.Contains(museOracle.InitialPrompt, "Your report directory is /reports/") {
		t.Fatalf("%q", museOracle.InitialPrompt)
	}
	controller.State.Sessions.GetMut(oracle.ChildSessionID).State = core.SessionStateRunning
	controller.Config.Subagents.MaxConcurrent = 1
	requireNoError(t, controller.ensureSubagentSlotAvailable(parentID, core.SubagentKindWorker, nil))
	// The reviewer holds processes but consumes no ordinary delegation slot.
	controller.State.Sessions.GetMut(child.ChildSessionID).State = core.SessionStateRunning
	requireNoError(t, controller.ensureSubagentSlotAvailable(parentID, core.SubagentKindWorker, nil))
	controller.State.Sessions.GetMut(parentID).Subagents = mjolnirPolicy()
	workerRecord, err := controller.RegisterSubagent(workerRequest(parentID, "ordinary child", "same-request", "work"))
	requireNoError(t, err)
	if workerRecord.ChildSessionID == child.ChildSessionID {
		t.Fatal("kind belongs to the idempotent key")
	}
	// An ordinary sub-agent is neither offered the review tools nor push-gated.
	workerBackend := localBareLocator(workerRecord.ChildSessionID)
	ordinaryLaunch, err := controller.currentWorkerLaunchConfig(workerRecord.ChildSessionID, &workerBackend)
	requireNoError(t, err)
	if ordinaryLaunch.ReviewTools() || ordinaryLaunch.ReviewGate() {
		t.Fatal("an ordinary sub-agent is offered review")
	}
	childRecord := controller.State.Sessions.GetMut(workerRecord.ChildSessionID)
	childRecord.State = core.SessionStateRunning
	childRecord.Subagents = mjolnirPolicy()
	requireNoError(t, store.SaveSession(childRecord))
	nestedRequest := sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                core.SubagentKindReviewer,
		Orchestrator:        false,
		ReviewerLaunch:      &launch,
		ParentSessionID:     workerRecord.ChildSessionID,
		TaskName:            "child's review",
		ProfileID:           "resolved-reviewer",
		Model:               nil,
		Effort:              nil,
		FastMode:            false,
		WorkingDirectory:    "",
		InitialPrompt:       "Review the child's commits",
		RequestKey:          "nested-review",
		ReportRoot:          nil,
		Category:            "reviewer",
	}
	nested, err := controller.RegisterSubagent(nestedRequest)
	requireNoError(t, err)
	if nested.ParentSessionID != workerRecord.ChildSessionID {
		t.Fatalf("parent = %q", nested.ParentSessionID)
	}
	stored, err := store.LoadSubagent(nested.ChildSessionID)
	requireNoError(t, err)
	if stored == nil || stored.ParentSessionID != workerRecord.ChildSessionID {
		t.Fatalf("stored = %+v", stored)
	}
	nestedRequest.Kind = core.SubagentKindWorker
	nestedRequest.ReviewerLaunch = nil
	_, err = controller.RegisterSubagent(nestedRequest)
	requireErrorContains(t, err, "sub-agent sessions cannot spawn their own sub-agents")
	controller.State.Subagents.GetMut(workerRecord.ChildSessionID).ParentSessionID = nested.ChildSessionID
	err = controller.State.ValidateSubagent(nested.ChildSessionID)
	requireErrorContains(t, err, "cycle")
}

func TestOrdinaryChildrenGetNoReviewToolsWhenTheParentReviews(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inRegistrationChild(t, "MJ_TEST_CHILD_EFFECTIVE_REVIEW") {
		return
	}
	installIsolatedWriter(t)
	project := t.TempDir()
	config := launchRegistrationConfig(t)
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	// Global review is off; the parent enables it with a session selection.
	config.Review = core.ReviewConfig{}
	controller := registrationController(config)
	parentID := "0123456789abcdef0123456789abcdef"
	parent := store.CheckpointTestSession(parentID)
	parent.TargetTemplateID = "localhost"
	parent.ProjectDirectory = &project
	parent.Subagents = mjolnirPolicy()
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRootOf(parentID)}
	var review core.SessionReview = core.SessionReviewPush{Reviewers: &[]core.SubagentChoice{{Model: "review-model"}}}
	parent.Review = &review
	controller.State.Sessions.Insert(parentID, parent)
	saveFixtureState(t, controller)

	child, err := controller.RegisterSubagent(workerRequest(parentID, "review-enabled", "review-enabled", "work"))
	requireNoError(t, err)
	backend := localBareLocator(child.ChildSessionID)
	launch, err := controller.currentWorkerLaunchConfig(child.ChildSessionID, &backend)
	requireNoError(t, err)
	if launch.ReviewTools() {
		t.Fatal("a sub-agent never requests review, whatever its parent's choice")
	}
}

// skipLocalBareOnWindows skips a test whose fixture records a local bare
// session, a worker on the controller's own machine, in its POSIX form.
// #1291: the test runs on Windows once Milestone 5 of
// .agents/plans/windows-local-sessions.md gives it a Windows fixture.
func skipLocalBareOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("#1291: records a local bare session in its POSIX form; its Windows fixture is Milestone 5 of .agents/plans/windows-local-sessions.md")
	}
}

type recordedPlacement []string

func (p *recordedPlacement) Commit(id string) { *p = append(*p, id) }
func (p *recordedPlacement) Release()         {}

func TestSubagentReplayCommitsOnlyTheRegisteredPlacement(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inRegistrationChild(t, "MJ_TEST_SUBAGENT_REPLAY_PLACEMENT") {
		return
	}
	installIsolatedWriter(t)
	config := launchRegistrationConfig(t)
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	config.Profiles["other"] = config.Profiles["codex"]
	controller := registrationController(config)
	parentID := "0123456789abcdef0123456789abcdef"
	isolatedParent(t, controller, t.TempDir(), parentID)

	controller.Config.Subagents.MaxConcurrent = 1
	var first, retry recordedPlacement
	request := workerRequest(parentID, "original", "same-request", "work")
	request.Placement = &first
	child, created, err := controller.RegisterSubagentWithManager(request, nil)
	requireNoError(t, err)

	if !created {
		t.Fatal("first registration reported replay")
	}
	request.Placement = &retry
	request.ProfileID = "other"
	request.TaskName = "changed"
	again, created, err := controller.RegisterSubagentWithManager(request, nil)
	requireNoError(t, err)
	if created || !sameJSON(t, again, child) || len(first) != 1 || first[0] != child.ChildSessionID || len(retry) != 0 {
		t.Fatalf("registered %+v with placements %v, replayed %+v with placements %v", child, first, again, retry)
	}

	// A concurrent retry missed the first lookup before the winner filled the last slot.
	late, created, err := controller.registerSubagentAfterLookup(request, nil, nil)
	requireNoError(t, err)
	if created || !sameJSON(t, late, child) || len(retry) != 0 {
		t.Fatalf("late replay = %+v, created = %v, placements = %v", late, created, retry)
	}
}

func TestPreparedSubagentRejectsChangedHarness(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inRegistrationChild(t, "MJ_TEST_EXPECTED_HARNESS_CHILD") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	controller := registrationController(config)
	parentID := "0123456789abcdef0123456789abcdef"
	isolatedParent(t, controller, t.TempDir(), parentID)
	request := workerRequest(parentID, "test", "changed-harness", "work")
	expected := core.HarnessKindAntigravity
	request.ExpectedHarness = &expected
	if _, err := controller.RegisterSubagent(request); err == nil || !strings.Contains(err.Error(), "harness changed") {
		t.Fatalf("expected changed harness error, got %v", err)
	}
}
