// Port of the tests of mj-controller/src/controller/subagents.rs.

package controller

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// subagentsInChild runs the calling test alone in a child with its own store
// (Rust: `IsolatedTest::new(test_name(module_path!(), ..)).env(MARKER, "1")
// .isolated_store(..).run()`) and reports whether this is that child.
func subagentsInChild(t *testing.T, marker string, configure func(test *targets.IsolatedTest)) bool {
	t.Helper()
	if _, ok := os.LookupEnv(marker); ok {
		return true
	}
	test := targets.NewIsolatedTest(targets.TestName("controller::subagents::tests", t.Name())).
		Env(marker, "1").
		IsolatedStore(t.TempDir())
	if configure != nil {
		configure(test)
	}
	runIsolatedChild(t, test)
	return false
}

// Hard-won: #1331: report cleanup must not escape into unrelated reports or symlink targets.
func TestReportCleanupPreservesOtherChildrenAndRefusesPathAndSymlinkEscapes(t *testing.T) {
	skipLocalBareOnWindows(t)
	temp := t.TempDir()
	root := filepath.Join(temp, ".mj/agents")
	outside := filepath.Join(temp, "outside")
	requireNoError(t, os.MkdirAll(filepath.Join(root, "aa"), 0o755))
	requireNoError(t, os.MkdirAll(filepath.Join(root, "bb"), 0o755))
	requireNoError(t, os.MkdirAll(outside, 0o755))
	requireNoError(t, os.WriteFile(filepath.Join(outside, "keep"), []byte("outside report"), 0o644))
	requireNoError(t, core.InstallDirectoryLink(outside, filepath.Join(root, "cc")))
	cleanup := subagentReportCleanup{
		backend: core.TargetsTargetLocator{
			Kind:       core.TargetsTargetLocatorLocalBare,
			WorkerRoot: filepath.Join(temp, "0123456789abcdef0123456789abcdef"),
		},
		sessionID: "0123456789abcdef0123456789abcdef",
		root:      root,
		childIDs:  []string{"aa", "cc"},
	}
	executor := &core.ProcessExecutor{}
	requireNoError(t, cleanup.execute(executor))
	requirePathAbsent(t, filepath.Join(root, "aa"))
	requirePathAbsent(t, filepath.Join(root, "cc"))
	if info, err := os.Stat(filepath.Join(root, "bb")); err != nil || !info.IsDir() {
		t.Fatal("another parent's child survives")
	}
	if info, err := os.Stat(filepath.Join(outside, "keep")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("child symlinks are never followed")
	}

	cleanup.childIDs = []string{"../outside"}
	if cleanup.execute(executor) == nil {
		t.Fatal("a child id with a path was accepted")
	}
	cleanup.childIDs = []string{"bb"}
	cleanup.root = temp + "/../.mj/agents"
	if cleanup.execute(executor) == nil {
		t.Fatal("a root with a traversal was accepted")
	}
	cleanup.root = outside
	if cleanup.execute(executor) == nil {
		t.Fatal("a root that is not a report root was accepted")
	}

	// A symlinked `.mj` or report root is refused.
	elsewhere := filepath.Join(temp, "elsewhere")
	requireNoError(t, os.MkdirAll(filepath.Join(elsewhere, "agents/bb"), 0o755))
	linkedProject := filepath.Join(temp, "linked-project")
	requireNoError(t, os.Mkdir(linkedProject, 0o755))
	requireNoError(t, core.InstallDirectoryLink(elsewhere, filepath.Join(linkedProject, ".mj")))
	cleanup.root = filepath.Join(linkedProject, ".mj/agents")
	if cleanup.execute(executor) == nil {
		t.Fatal("a symlinked .mj was accepted")
	}
	requireDirectory(t, filepath.Join(elsewhere, "agents/bb"))
	linkedRoot := filepath.Join(temp, "linked-root")
	requireNoError(t, os.MkdirAll(linkedRoot, 0o755))
	requireNoError(t, core.InstallDirectoryLink(filepath.Join(elsewhere, "agents"), filepath.Join(linkedRoot, ".mj-agents")))
	cleanup.root = filepath.Join(linkedRoot, ".mj-agents")
	if cleanup.execute(executor) == nil {
		t.Fatal("a symlinked report root was accepted")
	}
	requireDirectory(t, filepath.Join(elsewhere, "agents/bb"))

	// A symlinked ancestor above the root is ordinary and allowed.
	alias := filepath.Join(temp, "alias")
	requireNoError(t, core.InstallDirectoryLink(temp, alias))
	requireNoError(t, os.Mkdir(filepath.Join(root, "dd"), 0o755))
	cleanup.root = filepath.Join(alias, ".mj/agents")
	cleanup.childIDs = []string{"dd"}
	requireNoError(t, cleanup.execute(executor))
	requirePathAbsent(t, filepath.Join(root, "dd"))
	requireDirectory(t, filepath.Join(root, "bb"))
	cleanup.childIDs = []string{"bb"}

	cleanup.root = root
	requireNoError(t, cleanup.execute(executor))
	requirePathAbsent(t, filepath.Join(root, "bb"))
	requireDirectory(t, root)
	requireNoError(t, cleanup.execute(executor))
	if info, err := os.Stat(filepath.Join(outside, "keep")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("the outside report was removed")
	}
}

func requirePathAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("%s still exists", path)
	}
}

func requireDirectory(t *testing.T, path string) {
	t.Helper()
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Fatalf("%s is not a directory", path)
	}
}

func runPrepareScript(t *testing.T, directory string, excludeIn *string) string {
	t.Helper()
	const id = "0123456789abcdef0123456789abcdef"
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(t.TempDir(), id)}
	result, err := targets.OperationsFor(&locator, workerstaging.ControlWorker{}).EnsurePrivateDirectory(core.ProcessExecutor{}, id, directory, excludeIn)
	requireNoError(t, err)
	return result
}

// A bare project's report root is inside the project, so the script
// lists it in the repository's `info/exclude` exactly once and the
// project's `git status` stays clean.
// Hard-won: #2105: Windows shell paths may use short directory names.
func TestTheReportDirectoryScriptCreatesTheDirectoryAndKeepsGitStatusClean(t *testing.T) {
	temp := t.TempDir()
	project := filepath.Join(temp, "project")
	requireNoError(t, os.MkdirAll(project, 0o755))
	git := func(args ...string) string { return store.TestGit(project, args) }
	git("init", "-q")
	// An exclude file without a trailing newline must not have its last
	// line joined to the new one.
	requireNoError(t, os.WriteFile(filepath.Join(project, ".git/info/exclude"), []byte("*.tmp"), 0o644))
	root := filepath.Join(project, core.ProjectReportRootDir)
	printed := runPrepareScript(t, root, &project)
	printed, err := core.EvalSymlinks(printed)
	requireNoError(t, err)
	canonical, err := core.EvalSymlinks(root)
	requireNoError(t, err)
	if printed != canonical {
		t.Fatalf("the script prints the absolute directory: %q != %q", printed, canonical)
	}
	runPrepareScript(t, root, &project)
	requireNoError(t, os.WriteFile(filepath.Join(root, "report.md"), []byte("details"), 0o644))
	exclude, err := os.ReadFile(filepath.Join(project, ".git/info/exclude"))
	requireNoError(t, err)
	if string(exclude) != "*.tmp\n/.mj/agents/\n" {
		t.Fatalf("exclude = %q", exclude)
	}
	if status := git("status", "--porcelain", "--ignored=no"); status != "" {
		t.Fatalf("git status is not clean: %q", status)
	}

	// Outside a repository there is no exclude to write.
	plain := filepath.Join(temp, "plain")
	requireNoError(t, os.MkdirAll(plain, 0o755))
	reports := filepath.Join(plain, ".mj/agents/child")
	runPrepareScript(t, reports, &plain)
	requireDirectory(t, reports)
}

func TestAReportRootIsUnderTheWorkspaceOrInsideABareProject(t *testing.T) {
	parent := store.CheckpointTestSession("parent-1")
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Os: core.SshHostOsPosix}, Workspace: "/var/lib/hel/workers/parent-1"}
	parent.ProjectDirectory = nil
	root, excludeIn := subagentReportRoot(&parent, &backend, parent.RecordCheckout())
	if root != "/var/lib/hel/workers/parent-1/.mj-agents" || excludeIn != nil {
		t.Fatalf("%q %v", root, excludeIn)
	}
	project := "/home/dev/project/"
	parent.ProjectDirectory = &project
	root, excludeIn = subagentReportRoot(&parent, &backend, parent.RecordCheckout())
	if root != "/home/dev/project/.mj/agents" || excludeIn == nil || *excludeIn != "/home/dev/project" {
		t.Fatalf("%q %v", root, excludeIn)
	}
}

// Hard-won: 5cea6d11569a: a container child inherited its parent's locator and was refused before starting.
func TestAContainerChildBorrowsItsParentsContainer(t *testing.T) {
	parentID := "0123456789abcdef0123456789abcdef"
	childID := "fedcba9876543210fedcba9876543210"
	container, err := core.ResourceName(parentID)
	requireNoError(t, err)

	local, err := borrowedLocator(core.TargetLocatorLocalPodman{
		ContainerID:      container,
		WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "parent-volume"},
		BorrowedFrom:     nil,
	}, parentID, childID)
	requireNoError(t, err)
	wantLocal := core.TargetLocatorLocalPodman{
		ContainerID:      container,
		WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: "parent-volume"},
		BorrowedFrom:     &parentID,
	}
	if !reflect.DeepEqual(local, wantLocal) {
		t.Fatalf("%#v != %#v", local, wantLocal)
	}

	remote, err := borrowedLocator(core.TargetLocatorSshPodman{
		Host:             "builder",
		ContainerID:      container,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		BorrowedFrom:     nil,
	}, parentID, childID)
	requireNoError(t, err)
	wantRemote := core.TargetLocatorSshPodman{
		Host:             "builder",
		ContainerID:      container,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		BorrowedFrom:     &parentID,
	}
	if !reflect.DeepEqual(remote, wantRemote) {
		t.Fatalf("%#v != %#v", remote, wantRemote)
	}
	reviewerID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, locator := range []core.TargetLocator{local, remote} {
		reviewer, err := borrowedLocator(locator, childID, reviewerID)
		requireNoError(t, err)
		if !reflect.DeepEqual(reviewer, locator) {
			t.Fatalf("a child's reviewer must retain the original container owner: %#v != %#v", reviewer, locator)
		}
	}
}

func TestAParentUsingNativeDelegationCannotSpawnMjolnirChildren(t *testing.T) {
	parent := func(choice *bool) *core.SessionRecord {
		session := store.CheckpointTestSession("parent")
		session.Subagents = nil
		if choice != nil {
			policy := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
			if *choice {
				policy = core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: false}
			}
			session.Subagents = &policy
		}
		return &session
	}
	no, yes := false, true
	for _, choice := range []*bool{&no, nil} {
		err := ensureParentMayDelegate(parent(choice), false)
		if err == nil || err.Error() != "this session does not allow Mjolnir sub-agents" {
			t.Fatalf("%v", err)
		}
	}
	requireNoError(t, ensureParentMayDelegate(parent(&yes), false))
}

func subagentWorkerRecord(id string, parentID string, title string, requestKey string, createdAt string, orchestrator bool) core.SubagentRecord {
	return core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ResumeWithParent: false,
		Kind:             core.SubagentKindWorker,
		ReviewerLaunch:   nil,
		ChildSessionID:   id,
		ParentSessionID:  parentID,
		TaskName:         title,
		ProfileID:        "codex",
		Model:            nil,
		Effort:           nil,
		WorkingDirectory: "",
		InitialPrompt:    "do it",
		RequestKey:       requestKey,
		CreatedAt:        createdAt,
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     true,
		Orchestrator:     orchestrator,
	}
}

// #1161: idle children held the processes that exhausted their parent's
// container, yet did not count against the cap. Every child that holds
// processes counts now; a parked one does not. The refusal is what the
// parent model reads, so it names the live children and how to free a
// slot.
// Hard-won: 6927da2ba976: the live-child cap ignored idle workers until their shared container ran out of process slots.
func TestTheCapCountsEveryChildHoldingProcessesAndNamesThem(t *testing.T) {
	if !subagentsInChild(t, "MJ_TEST_SUBAGENT_CAP_CHILD", nil) {
		return
	}
	installIsolatedWriter(t)
	parent := store.CheckpointTestSession("parent-1")
	requireNoError(t, store.SaveSession(&parent))
	for _, child := range []struct {
		id    string
		title string
		state core.SessionState
	}{
		{"aaaaaaaa-idle", "Audit the lockfile", core.SessionStateRunning},
		{"bbbbbbbb-busy", "Run the suite", core.SessionStateRunning},
		{"cccccccc-park", "Map the parser", core.SessionStateParked},
		{"dddddddd-done", "Old task", core.SessionStateStopped},
	} {
		session := store.CheckpointTestSession(child.id)
		session.State = child.state
		title := child.title
		session.SessionTitleOverride = &title
		record := subagentWorkerRecord(child.id, "parent-1", child.title, "request-"+child.id, "2026-09-25T00:00:00Z", false)
		requireNoError(t, store.SaveSubagentSession(&session, &record))
	}
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	controller.Config.Subagents.MaxConcurrent = 2

	// Two live children fill a cap of two, idle or not.
	err = controller.ensureSubagentSlotAvailable("parent-1", core.SubagentKindWorker, nil)
	if err == nil {
		t.Fatal("the cap did not refuse")
	}
	refusal := err.Error()
	if !strings.Contains(refusal, "already has 2 live sub-agents and the maximum is 2") {
		t.Fatalf("%s", refusal)
	}
	if !strings.Contains(refusal, "aaaaaaaa \"Audit the lockfile\"") || !strings.Contains(refusal, "bbbbbbbb \"Run the suite\"") {
		t.Fatalf("the refusal names every live child: %s", refusal)
	}
	if strings.Contains(refusal, "Map the parser") || strings.Contains(refusal, "Old task") {
		t.Fatalf("parked and stopped children hold no processes: %s", refusal)
	}
	if !strings.Contains(refusal, "hands back") || !strings.Contains(refusal, "parked") || !strings.Contains(refusal, "close it") {
		t.Fatalf("the refusal says how a slot frees up: %s", refusal)
	}
	// Starting the parked child again is refused the same way.
	if controller.EnsureSubagentRestartSlot("cccccccc-park") == nil {
		t.Fatal("restarting the parked child was not refused")
	}
	// Input to a live child starts nothing, so the cap never refuses it.
	requireNoError(t, controller.EnsureSubagentRestartSlot("aaaaaaaa-idle"))

	// Once one live child is parked, a spawn and a restart both fit.
	controller.State.Sessions.GetMut("aaaaaaaa-idle").State = core.SessionStateParked
	requireNoError(t, controller.ensureSubagentSlotAvailable("parent-1", core.SubagentKindWorker, nil))
	requireNoError(t, controller.EnsureSubagentRestartSlot("cccccccc-park"))
}

func TestOwningOrchestratorUsesOneParentSlotAndHasItsOwnWorkerSlots(t *testing.T) {
	if !subagentsInChild(t, "MJ_TEST_ORCHESTRATOR_SLOT_ACCOUNTING", nil) {
		return
	}
	installIsolatedWriter(t)
	parent := store.CheckpointTestSession("root")
	requireNoError(t, store.SaveSession(&parent))

	saveChild := func(id string, parentID string, orchestrator bool) {
		child := store.CheckpointTestSession(id)
		child.State = core.SessionStateRunning
		title := id
		child.SessionTitleOverride = &title
		record := subagentWorkerRecord(id, parentID, id, "req-"+id, "2026-11-21T00:00:00Z", orchestrator)
		requireNoError(t, store.RegisterSubagentWithStartup(&child, &record, nil, nil, nil, orchestrator))
	}
	saveChild("orchestrator", "root", true)
	saveChild("depth-two-a", "orchestrator", false)
	saveChild("depth-two-b", "orchestrator", false)

	state, err := store.LoadState()
	requireNoError(t, err)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	if controller.Config.Subagents.MaxConcurrent != 8 {
		t.Fatalf("max_concurrent = %d", controller.Config.Subagents.MaxConcurrent)
	}
	if owner, ok := controller.State.EnvironmentOwnerID("depth-two-a"); !ok || owner != "orchestrator" {
		t.Fatalf("owner = %q, %v", owner, ok)
	}
	controller.Config.Subagents.MaxConcurrent = 2
	requireNoError(t, controller.ensureSubagentSlotAvailable("root", core.SubagentKindWorker, nil))
	err = controller.ensureSubagentSlotAvailable("orchestrator", core.SubagentKindWorker, nil)
	if err == nil {
		t.Fatal("the orchestrator's own cap did not refuse")
	}
	refusal := err.Error()
	if !strings.Contains(refusal, "maximum is 2") {
		t.Fatalf("%s", refusal)
	}
	if !strings.Contains(refusal, "depth-two-a") || !strings.Contains(refusal, "depth-two-b") {
		t.Fatalf("%s", refusal)
	}

	saveChild("root-worker", "root", false)
	state, err = store.LoadState()
	requireNoError(t, err)
	controller.State = state
	if controller.ensureSubagentSlotAvailable("root", core.SubagentKindWorker, nil) == nil {
		t.Fatal("the root's cap did not refuse")
	}
}

func TestReviewerRegistrationPreloadsInitialInputAndPreservesLegacyGroups(t *testing.T) {
	skipLocalBareOnWindows(t)
	root := t.TempDir()
	if !subagentsInChild(t, "MJ_TEST_REVIEWER_INITIAL_INPUT", func(test *targets.IsolatedTest) {
		test.Env("MJ_INSTANCE", "slice-b-reviewer-registration")
	}) {
		return
	}
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, root)
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	parent := store.CheckpointTestSession("11111111111111111111111111111111")
	parent.State = core.SessionStateRunning
	parent.TargetTemplateID = "localhost"
	parent.ProjectDirectory = &root
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parent.ID)}
	requireNoError(t, store.SaveSession(&parent))
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := Controller{Config: config, State: state}
	model, effort := "test-model", "high"
	relation, err := controller.RegisterSubagent(sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: false,
		Kind:                core.SubagentKindReviewer,
		Orchestrator:        false,
		ReviewerLaunch:      nil,
		ParentSessionID:     parent.ID,
		TaskName:            "Review",
		ProfileID:           "codex",
		Model:               &model,
		Effort:              &effort,
		FastMode:            true,
		WorkingDirectory:    root,
		InitialPrompt:       "Review the change",
		RequestKey:          "review-request",
		ReportRoot:          nil,
		Category:            "reviewer",
	})
	requireNoError(t, err)
	id := relation.ChildSessionID
	group := relation.StartupGroupID()
	steps, err := store.LoadStartupGroup(id, group)
	requireNoError(t, err)
	if len(steps) != 4 {
		t.Fatalf("steps = %d", len(steps))
	}
	state, err = store.LoadState()
	requireNoError(t, err)
	backend, _, err := workerlaunch.WorkerPlacement(context.Background(), &controller.Config, &state, id)
	requireNoError(t, err)
	launch, _, _, err := workerlaunch.SessionLaunchConfig(&controller.Config, &state, id, &backend, workerstaging.LaunchHistoryStored{})
	requireNoError(t, err)
	var launched, stored []string
	for _, command := range launch.InitialCommands {
		launched = append(launched, command.CommandID)
	}
	for _, step := range steps {
		stored = append(stored, step.CommandID)
	}
	if !reflect.DeepEqual(launched, stored) {
		t.Fatalf("%v != %v", launched, stored)
	}
	if _, ok := launch.InitialCommands[len(launch.InitialCommands)-1].Command.(core.RelayCommandPrompt); !ok {
		t.Fatalf("the last initial command is %#v", launch.InitialCommands[len(launch.InitialCommands)-1].Command)
	}

	legacyChild := *state.Sessions.Index(id)
	legacyChild.ID = "22222222222222222222222222222222"
	legacyChild.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, legacyChild.ID)}
	legacyRelation := relation
	legacyRelation.ChildSessionID = legacyChild.ID
	legacyRelation.RequestKey = "legacy-review-request"
	stepJSON, err := core.SerdeJSON(store.StartupStepApiPrompt{Text: legacyRelation.InitialPrompt})
	requireNoError(t, err)
	legacyGroup := legacyRelation.RequestKey
	legacyPrompt := store.StartupDelivery{
		SessionID:       legacyChild.ID,
		CommandID:       store.StartupStepID(legacyRelation.RequestKey, "prompt"),
		StepJSON:        string(stepJSON),
		Phase:           "pending",
		GroupID:         &legacyGroup,
		AcceptedOrdinal: nil,
		Error:           nil,
	}
	requireNoError(t, store.RegisterSubagentWithStartup(&legacyChild, &legacyRelation, []store.StartupDelivery{legacyPrompt}, nil, nil, false))
	requireNoError(t, RecoverRegisteredSubagentStartup(&legacyRelation, true))
	modern := legacyRelation.StartupGroupID()
	modernGroup, err := store.LoadStartupGroup(legacyChild.ID, modern)
	requireNoError(t, err)
	if len(modernGroup) != 0 {
		t.Fatalf("the legacy group was replaced by %d modern steps", len(modernGroup))
	}
	next, err := store.NextStartupDelivery(legacyChild.ID)
	requireNoError(t, err)
	if next == nil || next.CommandID != legacyPrompt.CommandID {
		t.Fatalf("next delivery = %+v", next)
	}
}

func TestRegisterSubagentEnforcesOrchestratorAndDepthTwoRules(t *testing.T) {
	if !subagentsInChild(t, "MJ_TEST_REGISTER_ORCHESTRATOR_DEPTH_RULES", nil) {
		return
	}
	installIsolatedWriter(t)
	workdir := t.TempDir()
	config := core.DefaultConfig()
	config.Subagents.MaxConcurrent = 4
	config.Profiles["codex"] = loggedInCodexProfile(t, workdir)
	config.Targets["localhost"] = core.TargetTemplateLocalPodman{}
	makePrimary := func(id string, orchestrators bool) {
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateRunning
		session.TargetTemplateID = "localhost"
		session.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: orchestrators}
		session.ProjectDirectory = &workdir
		session.Target = core.TargetLocatorLocalPodman{ContainerID: "container-" + id}
		requireNoError(t, store.SaveSession(&session))
	}
	makePrimary("primary-enabled", true)
	makePrimary("primary-disabled", false)

	state, err := store.LoadState()
	requireNoError(t, err)
	controller := &Controller{Config: config, State: state}

	makeRequest := func(parent string, task string, kind core.SubagentKind, orchestrator bool) sessiontypes.RegisterSubagentRequest {
		category := "straightforward"
		if orchestrator {
			category = "orchestrator"
		}
		return sessiontypes.RegisterSubagentRequest{
			SpawnWorktree:       nil,
			NoGithubCredentials: false,
			Kind:                kind,
			Orchestrator:        orchestrator,
			ReviewerLaunch:      nil,
			ParentSessionID:     parent,
			TaskName:            task,
			ProfileID:           "codex",
			Model:               nil,
			Effort:              nil,
			FastMode:            false,
			WorkingDirectory:    workdir,
			InitialPrompt:       "do work",
			RequestKey:          "req-" + parent + "-" + task,
			ReportRoot:          nil,
			Category:            category,
		}
	}

	// Top-level with orchestrators = false refuses orchestrator: true.
	if _, err := controller.RegisterSubagent(makeRequest("primary-disabled", "sup-denied", core.SubagentKindWorker, true)); err == nil {
		t.Fatal("a parent without orchestrators spawned one")
	}

	// Top-level with orchestrators = true spawns depth-1 orchestrator.
	sup, err := controller.RegisterSubagent(makeRequest("primary-enabled", "sup-1", core.SubagentKindWorker, true))
	if err != nil {
		t.Fatalf("depth-1 orchestrator should register: %v", err)
	}
	if !sup.Orchestrator {
		t.Fatal("the orchestrator is not one")
	}
	if sup.TaskType == nil || *sup.TaskType != "orchestrator" {
		t.Fatalf("task type = %v", sup.TaskType)
	}
	if sup.SpawnWorktree == nil || sup.SpawnWorktree.Worktree.Known() != nil {
		t.Fatalf("spawn worktree = %+v", sup.SpawnWorktree)
	}
	stored, err := store.LoadSubagent(sup.ChildSessionID)
	requireNoError(t, err)
	if stored == nil {
		t.Fatal("the orchestrator was not stored")
	}
	if !reflect.DeepEqual(stored.TaskType, sup.TaskType) {
		t.Fatalf("%v != %v", stored.TaskType, sup.TaskType)
	}
	if !reflect.DeepEqual(stored.SpawnWorktree, sup.SpawnWorktree) {
		t.Fatalf("%+v != %+v", stored.SpawnWorktree, sup.SpawnWorktree)
	}
	if owns, known := controller.State.OwnsEnvironment(sup.ChildSessionID); !known || owns {
		t.Fatalf("owns = %v, known = %v", owns, known)
	}
	if controller.State.Sessions.Index(sup.ChildSessionID).OracleChoice != nil {
		t.Fatal("the orchestrator has an oracle choice")
	}
	github := "https://example.com/test.git"
	placement := OrchestratorPlacement{
		TargetID: "localhost",
		BundleID: "accepted-project",
		Project: &core.ProjectBundleSnapshot{
			Bundle: core.ProjectBundle{
				PrimaryRepo: "test",
				Repositories: []core.ProjectRepository{{
					ID:          "test",
					Github:      &github,
					Destination: "test",
				}},
			},
			Identities:       map[string]core.RepositoryIdentity{"test": core.RepositoryIdentityFromRemote(github)},
			NetworkSources:   map[string]core.NetworkGitSource{},
			PlainDirectories: nil,
		},
		Directory:  &workdir,
		Allocation: nil,
	}
	t.Run("orchestrator without delegation", func(t *testing.T) {
		controller.Config.Profiles["muse"] = core.NewHarnessProfile(core.HarnessKindMuse, workdir)
		request := makeRequest("primary-enabled", "unsupported", core.SubagentKindWorker, true)
		request.ProfileID = "muse"
		harness := core.HarnessKindMuse
		request.ExpectedHarness = &harness
		_, err := controller.RegisterOrchestratorWithManager(request, placement, nil)
		requireUnusableRefusal(t, err, harness.DisplayName()+" does not support Mjolnir delegation. Choose an orchestrator profile that supports delegation.")
		if refusal, _ := core.RefusalOf(err); refusal.Words().IsZero() {
			t.Fatal("missing localized delegation refusal")
		}
	})
	// The stale controller sees only the first child. Once the owner
	// commits, the writer must refuse a second launch at the same cap.
	staleController := &Controller{Config: cloneConfigForTest(controller.Config), State: controller.State}
	staleController.Config.Subagents.MaxConcurrent = 2
	owner, _, err := controller.registerSubagentInner(makeRequest("primary-enabled", "owning", core.SubagentKindWorker, true), &placement, nil)
	requireNoError(t, err)
	requireNoError(t, staleController.ensureSubagentSlotAvailable("primary-enabled", core.SubagentKindWorker, nil))
	_, _, err = staleController.registerSubagentInner(
		makeRequest("primary-enabled", "over-cap", core.SubagentKindWorker, true),
		&OrchestratorPlacement{
			TargetID:   "localhost",
			BundleID:   "accepted-project",
			Project:    controller.State.Sessions.Index(owner.ChildSessionID).Project,
			Directory:  &workdir,
			Allocation: nil,
		},
		nil,
	)
	if err == nil {
		t.Fatal("the stale controller launched past the cap")
	}
	if !strings.Contains(err.Error(), "the maximum is 2") {
		t.Fatalf("%v", err)
	}
	// The refusal names what the write counted, including the child that
	// won, not what the stale controller remembered.
	if !strings.Contains(err.Error(), "already has 2 live sub-agents") {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(err.Error(), core.ShortID(owner.ChildSessionID)) {
		t.Fatalf("%v", err)
	}
	stored2, err := store.LoadState()
	requireNoError(t, err)
	ownerRecord := stored2.Sessions.Index(owner.ChildSessionID)
	if owns, known := stored2.OwnsEnvironment(owner.ChildSessionID); !known || !owns {
		t.Fatalf("owns = %v, known = %v", owns, known)
	}
	if !ownerRecord.NotificationsIgnored || !ownerRecord.NoGithubEvents {
		t.Fatalf("%+v", ownerRecord)
	}
	if ownerRecord.Subagents == nil || !ownerRecord.Subagents.UsesMjolnir() {
		t.Fatalf("subagents = %+v", ownerRecord.Subagents)
	}
	if ownerRecord.Subagents.OrchestratorsEnabled() {
		t.Fatal("the owner may spawn orchestrators")
	}
	if ownerRecord.WorkspaceID != stored2.Sessions.Index("primary-enabled").WorkspaceID {
		t.Fatalf("%q != %q", ownerRecord.WorkspaceID, stored2.Sessions.Index("primary-enabled").WorkspaceID)
	}
	if ownerRecord.Target != nil {
		t.Fatal("create provisions the owner target")
	}
	requireNoError(t, core.ValidateSubagentParent(&owner, true, core.SubagentKindOracle, false))
	if core.ValidateSubagentParent(&owner, true, core.SubagentKindWorker, true) == nil {
		t.Fatal("an owner accepted an orchestrator child")
	}

	// Depth-1 orchestrator spawns depth-2 non-orchestrator worker.
	d2, err := controller.RegisterSubagent(makeRequest(sup.ChildSessionID, "d2-worker", core.SubagentKindWorker, false))
	if err != nil {
		t.Fatalf("depth-2 worker under orchestrator should register: %v", err)
	}
	if d2.Orchestrator {
		t.Fatal("the depth-2 worker is an orchestrator")
	}

	stored2, err = store.LoadState()
	requireNoError(t, err)
	if !stored2.Sessions.Index(sup.ChildSessionID).NotificationsIgnored {
		t.Fatal("the orchestrator raises notifications")
	}
	if !stored2.Sessions.Index(d2.ChildSessionID).NotificationsIgnored {
		t.Fatal("the depth-2 worker raises notifications")
	}
	if stored2.Sessions.Index("primary-enabled").NotificationsIgnored {
		t.Fatal("the primary session ignores notifications")
	}

	// Depth-1 orchestrator refuses depth-2 orchestrator.
	if _, err := controller.RegisterSubagent(makeRequest(sup.ChildSessionID, "d2-sup-denied", core.SubagentKindWorker, true)); err == nil {
		t.Fatal("a depth-2 orchestrator was accepted")
	}
	// Depth-1 orchestrator refuses depth-2 oracle.
	if _, err := controller.RegisterSubagent(makeRequest(sup.ChildSessionID, "d2-oracle-denied", core.SubagentKindOracle, false)); err == nil {
		t.Fatal("a depth-2 oracle was accepted")
	}
	// Depth-2 worker refuses depth-3 worker.
	if _, err := controller.RegisterSubagent(makeRequest(d2.ChildSessionID, "d3-denied", core.SubagentKindWorker, false)); err == nil {
		t.Fatal("a depth-3 worker was accepted")
	}
}

func TestOrchestratorRegistrationRejectsCurrentWindowsTemplate(t *testing.T) {
	if !inRegistrationChild(t, "MJ_ORCHESTRATOR_WINDOWS_TARGET") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Targets["destination"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian}
	controller := registrationController(config)
	parent := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	parent.State = core.SessionStateRunning
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), parent.ID)}
	parent.TargetTemplateID = "local"
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	controller.State.Sessions.Insert(parent.ID, parent)
	saveFixtureState(t, controller)
	request := workerRequest(parent.ID, "orchestrator", "current-template", "work")
	request.Orchestrator = true
	_, err := controller.RegisterOrchestratorWithManager(request, OrchestratorPlacement{TargetID: "destination"}, nil)
	if err == nil || !strings.Contains(err.Error(), "#1791") {
		t.Fatalf("registration error = %v", err)
	}
	ids, err := store.ListSubagentIDs(parent.ID)
	if err != nil || len(ids) != 0 {
		t.Fatalf("registered children = %v, %v", ids, err)
	}
}

// A borrowed child opens its parent's workspace roots, read from the parent's
// own project snapshot and attached directories and, for a child that
// borrows in turn, from the environment's owner.
func TestBorrowedMuseRegistrationRefusesAParentWithMoreThanOneRoot(t *testing.T) {
	if !subagentsInChild(t, "MJ_TEST_BORROWED_MUSE_WORKSPACE_ROOTS", nil) {
		return
	}
	installIsolatedWriter(t)
	workdir := t.TempDir()
	config := core.DefaultConfig()
	config.Subagents.MaxConcurrent = 8
	config.Profiles["codex"] = loggedInCodexProfile(t, workdir)
	config.Profiles["muse"] = core.NewHarnessProfile(core.HarnessKindMuse, workdir)
	config.Targets["localhost"] = core.TargetTemplateLocalPodman{}
	first, second := "example/first", "example/second"
	twoRepositories := core.ProjectBundle{PrimaryRepo: "first", Repositories: []core.ProjectRepository{
		{ID: "first", Github: &first, Destination: "first"},
		{ID: "second", Github: &second, Destination: "second"},
	}}
	oneRepository := core.ProjectBundle{PrimaryRepo: "first", Repositories: twoRepositories.Repositories[:1]}
	// The configured bundle was edited to one repository after the parents
	// launched with two.
	config.Bundles["project"] = oneRepository
	makePrimary := func(id string, project *core.ProjectBundle, mounts []core.AdditionalMount) {
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateRunning
		session.TargetTemplateID = "localhost"
		session.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
		session.BundleID = "project"
		identities := map[string]core.RepositoryIdentity{}
		for _, repository := range project.Repositories {
			identities[repository.ID] = core.RepositoryIdentityGithub{Owner: "example", Repository: repository.ID}
		}
		session.Project = &core.ProjectBundleSnapshot{Bundle: *project, Identities: identities, NetworkSources: map[string]core.NetworkGitSource{}}
		session.AdditionalMounts = mounts
		session.Target = core.TargetLocatorLocalPodman{ContainerID: "container-" + id}
		requireNoError(t, store.SaveSession(&session))
	}
	attached := []core.AdditionalMount{{Source: workdir, Destination: "/extra", Access: core.MountAccessRo}}
	makePrimary("two-repositories", &twoRepositories, nil)
	makePrimary("attached", &oneRepository, attached)
	makePrimary("one-root", &oneRepository, nil)
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := &Controller{Config: config, State: state}
	register := func(parent, profile string) (core.SubagentRecord, error) {
		return controller.RegisterSubagent(sessiontypes.RegisterSubagentRequest{
			Kind:             core.SubagentKindWorker,
			ParentSessionID:  parent,
			TaskName:         profile,
			ProfileID:        profile,
			WorkingDirectory: workdir,
			InitialPrompt:    "do work",
			RequestKey:       "req-" + parent + "-" + profile,
			Category:         "straightforward",
		})
	}
	const spanish = "El ACP de Muse Code admite una sola raíz de espacio de trabajo; usa un bundle de un solo repositorio sin directorios adjuntos"
	for _, parent := range []string{"two-repositories", "attached"} {
		_, err := register(parent, "muse")
		requireUnusableRefusal(t, err, "Muse Code ACP supports one workspace root")
		if refusal, _ := core.RefusalOf(err); refusal.Words().In(l10n.For("es")) != spanish {
			t.Fatalf("%s: refusal words = %q", parent, refusal.Words().In(l10n.For("es")))
		}
	}
	if _, err := register("one-root", "muse"); err != nil {
		t.Fatalf("a single-root parent refused Muse Code ACP: %v", err)
	}

	// A child that borrows an environment opens its owner's roots as they
	// now are, not the copy its own record took at registration.
	child, err := register("one-root", "codex")
	requireNoError(t, err)
	owner, _ := controller.State.Sessions.Get("one-root")
	owner.Project = &core.ProjectBundleSnapshot{Bundle: twoRepositories}
	owner.AdditionalMounts = attached
	controller.State.Sessions.Insert(owner.ID, owner)
	record, _ := controller.State.Sessions.Get(child.ChildSessionID)
	checkout, err := controller.State.Checkout(child.ChildSessionID)
	requireNoError(t, err)
	if bundle, attached := record.WorkspaceRoots(checkout, &controller.Config); bundle == nil || len(bundle.Repositories) != 2 || !attached {
		t.Fatalf("borrowed child roots = %+v, attached %v", bundle, attached)
	}
}

// A child's launch is checked under its own GitHub credential policy, which is
// its parent's, the request's or the configuration's: a custom provider whose
// env_key is a GitHub Enterprise token is refused when that policy withholds
// credentials, because the worker removes the variable (#3378).
func TestSubagentRegistrationAppliesTheChildsGithubCredentialPolicyToTheProfilesKey(t *testing.T) {
	if !subagentsInChild(t, "MJ_TEST_SUBAGENT_GITHUB_CREDENTIAL_POLICY_KEY", nil) {
		return
	}
	installIsolatedWriter(t)
	for _, name := range core.GithubAuthenticationEnvironment {
		t.Setenv(name, "")
	}
	workdir := t.TempDir()
	proxy := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	proxy.Environment = core.EnvironmentFromMap(map[string]string{"GH_ENTERPRISE_TOKEN": "ghes_secret"})
	requireNoError(t, os.WriteFile(filepath.Join(proxy.Home, "config.toml"), []byte("model_provider = 'proxy'\n[model_providers.proxy]\nname = 'Proxy'\nbase_url = 'https://example.com/v1'\nwire_api = 'responses'\nenv_key = 'GH_ENTERPRISE_TOKEN'\n"), 0o600))
	config := core.DefaultConfig()
	config.Subagents.MaxConcurrent = 8
	config.Profiles["codex"] = loggedInCodexProfile(t, workdir)
	config.Profiles["proxy"] = proxy
	config.Targets["localhost"] = core.TargetTemplateLocalPodman{}
	for _, id := range []string{"credentialed", "credential-free"} {
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateRunning
		session.TargetTemplateID = "localhost"
		session.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
		session.NoGithubCredentials = id == "credential-free"
		session.Target = core.TargetLocatorLocalPodman{ContainerID: "container-" + id}
		requireNoError(t, store.SaveSession(&session))
	}
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := &Controller{Config: config, State: state}
	for _, tc := range []struct {
		name, parent    string
		request, config bool
		refused         bool
	}{
		{"parent with credentials", "credentialed", false, false, false},
		{"parent without credentials", "credential-free", false, false, true},
		{"request asks to withhold", "credentialed", true, false, true},
		{"configuration withholds", "credentialed", false, true, true},
	} {
		controller.Config.Github.SessionCredentials = !tc.config
		_, err := controller.RegisterSubagent(sessiontypes.RegisterSubagentRequest{
			Kind:                core.SubagentKindWorker,
			ParentSessionID:     tc.parent,
			TaskName:            tc.name,
			ProfileID:           "proxy",
			WorkingDirectory:    workdir,
			InitialPrompt:       "do work",
			RequestKey:          "req-" + tc.name,
			Category:            "straightforward",
			NoGithubCredentials: tc.request,
		})
		if refused := err != nil && strings.Contains(err.Error(), "withholds GitHub credentials"); refused != tc.refused {
			t.Errorf("%s: refused for the withheld key = %v, want %v: %v", tc.name, refused, tc.refused, err)
		}
	}
}

func TestStandaloneOrchestratorRefusesAProjectRemovedBeforeItIsRecorded(t *testing.T) {
	if !subagentsInChild(t, "MJ_TEST_ORCHESTRATOR_PROJECT_REMOVAL", nil) {
		return
	}
	installIsolatedWriter(t)
	dir := t.TempDir()
	config := registrationConfig()
	config.Targets["remote"] = core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: containerTarget("image", core.ImagePullPolicyAuto)}
	config.Profiles["codex"] = loggedInCodexProfile(t, dir)
	parent := store.CheckpointTestSession("parent")
	parent.BundleID = "parent-project"
	parent.State = core.SessionStateRunning
	parent.TargetTemplateID = "podman"
	parent.Target = core.TargetLocatorLocalPodman{ContainerID: "parent-container"}
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	parent.ProjectDirectory = &dir
	requireNoError(t, store.SaveSession(&parent))
	state, err := store.LoadState()
	requireNoError(t, err)
	c := &Controller{Config: config, State: state}
	bundle := config.Bundles["project"]
	saveProject(t, "project", bundle)
	project, shown := catalogShows(t, "project")
	if !shown {
		t.Fatal("missing project")
	}
	placement := OrchestratorPlacement{TargetID: "remote", MachineFingerprint: "child-machine", BundleID: "project", Bundle: &bundle, Project: &project}
	registerChild := func(task string) error {
		relation, _, err := c.registerSubagentInner(sessiontypes.RegisterSubagentRequest{
			ParentSessionID: parent.ID, TaskName: task, ProfileID: "codex", WorkingDirectory: dir,
			InitialPrompt: "do work", RequestKey: "req-" + task,
			Kind: core.SubagentKindWorker, Orchestrator: true, Category: "orchestrator",
		}, &placement, nil)
		if err == nil {
			child, readErr := store.ReadDurableSessionRecord(relation.ChildSessionID)
			requireNoError(t, readErr)
			if child == nil || child.TargetRuntime == nil || child.TargetRuntime.MachineFingerprint != placement.MachineFingerprint {
				t.Fatal("orchestrator lost its admitted machine")
			}
		}
		return err
	}
	_, err = RemoveBundle("project")
	requireNoError(t, err)
	err = registerChild("removed")
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "was removed while the session was starting") {
		t.Errorf("expected refusal for removed project, got %v", err)
	}
	durable, err := store.LoadState()
	requireNoError(t, err)
	if durable.Sessions.Len() != 1 {
		t.Fatalf("expected only parent, found %d sessions", durable.Sessions.Len())
	}
	saveProject(t, "project", bundle)
	requireNoError(t, registerChild("saved"))
	_, err = RemoveBundle("project")
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "saved") {
		t.Fatalf("expected removal refusal naming child, got %v", err)
	}
}
