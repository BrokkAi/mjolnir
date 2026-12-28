// Port of mj-tui/src/go.rs tests.

package tui

import (
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func goTestMode() GoMode {
	workspace := core.DefaultWorkspaceID
	bundle := "hel"
	createManagedWorktree := false
	return GoMode{
		WorkspaceID:   &workspace,
		Directory:     "/projects/current",
		SaveAsDefault: false,
		Simple:        false,
		Recipe: &core.GoRecipe{
			ProfileID:             "codex-1",
			TargetID:              "podman",
			BundleID:              &bundle,
			CreateManagedWorktree: &createManagedWorktree,
			Subagents: &core.SubagentPolicy{
				Mode:          core.SubagentPolicyMjolnir,
				Orchestrators: false,
			},
			AdditionalMounts: []core.AdditionalMount{},
		},
	}
}

func goTestSimpleMode() GoMode {
	mode := goTestMode()
	mode.Simple = true
	recipe := *mode.Recipe
	recipe.TargetID = simpleTargetID
	recipe.BundleID = nil
	directory := mode.Directory
	recipe.ProjectDirectory = &directory
	recipe.CreateManagedWorktree = nil
	mode.Recipe = &recipe
	return mode
}

// goTestSimpleLaunch is the launch simple mode's recipe begins in its own
// workspace.
func goTestSimpleLaunch(simple GoMode) DashboardActionGoLaunch {
	return DashboardActionGoLaunch{WorkspaceID: *simple.WorkspaceID, Directory: simple.Directory, Simple: true, Recipe: *simple.Recipe}
}

// goTestFolderProject is simple mode's folder accepted as a project, plain
// when it had no Git commit.
func goTestFolderProject(plain bool) *core.ProjectBundleSnapshot {
	folder := "/projects/current"
	project := &core.ProjectBundleSnapshot{
		Bundle: core.ProjectBundle{
			PrimaryRepo:  "folder",
			Repositories: []core.ProjectRepository{{ID: "folder", Local: &folder, Destination: "folder"}},
		},
		Identities:     map[string]core.RepositoryIdentity{"folder": core.RepositoryIdentityLocal{Root: folder}},
		NetworkSources: map[string]core.NetworkGitSource{},
	}
	if plain {
		project.PlainDirectories = []string{"folder"}
	}
	return project
}

// goTestStartup is the session the daemon would choose in these one-session
// fixtures.
func goTestStartup(dashboard *DashboardState) *core.SessionRecord {
	for session := range dashboard.state.Get().Sessions.IntoValues() {
		return &session
	}
	return nil
}

func goTestContext(dashboard *DashboardState) string {
	return strings.Join(dashboard.goContext(), "\n")
}

func TestSwitchingWorkspacesChangesNewAndContextWithoutRebindingTheLaunchDirectory(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	first := goTestMode()
	firstID := *first.WorkspaceID
	second := goTestMode()
	secondID := "project-b"
	second.WorkspaceID = &secondID
	second.Directory = "/projects/second"
	secondRecipe := *second.Recipe
	secondRecipe.TargetID = "other-runtime"
	second.Recipe = &secondRecipe
	dashboard.RegisterGoWorkspaces([]GoMode{second})
	dashboard.BeginGo(first, false, goTestStartup(dashboard))
	dashboard.SetActiveWorkspace(second.WorkspaceID)
	if !strings.Contains(goTestContext(dashboard), "/projects/second") {
		t.Fatalf("context = %q, want the second directory", goTestContext(dashboard))
	}
	if strings.Contains(goTestContext(dashboard), "/projects/current") {
		t.Fatalf("context = %q, must not name the first directory", goTestContext(dashboard))
	}
	if action := dashboard.DispatchCommand(CommandIdNewSessionWizard); !reflect.DeepEqual(action, DashboardActionGoLaunch{WorkspaceID: secondID, Directory: second.Directory, Recipe: *second.Recipe}) {
		t.Fatalf("action = %#v, want the second recipe's launch", action)
	}

	// Preparation from A may finish while B is selected: never overwrite B's
	// recipe.
	prepared := *first.Recipe
	preparedBundle := "prepared-a"
	prepared.BundleID = &preparedBundle
	prepared.Subagents = nil
	action := dashboard.GoLaunchAction(DashboardActionGoLaunch{WorkspaceID: firstID, Directory: first.Directory, Recipe: prepared})
	create, ok := action.(DashboardActionCreateSession)
	if !ok || create.Subagents != nil {
		t.Fatalf("action = %#v, want a launch with no sub-agent policy", action)
	}
	saved := dashboard.RememberGoLaunch(action)
	if saved == nil {
		t.Fatal("the launch should be remembered")
	}
	if saved.Directory != first.Directory {
		t.Fatalf("saved directory = %q, want %q", saved.Directory, first.Directory)
	}
	if saved.Recipe.Subagents != nil {
		t.Fatalf("saved sub-agents = %#v, want none", saved.Recipe.Subagents)
	}
	if !reflect.DeepEqual(dashboard.GoMode().Recipe, second.Recipe) {
		t.Fatalf("go recipe = %#v, want the second recipe", dashboard.GoMode().Recipe)
	}

	unbound := "unbound-workspace"
	dashboard.SetActiveWorkspace(&unbound)
	if dashboard.GoMode() != nil {
		t.Fatal("an unbound workspace has no go mode")
	}
	if len(dashboard.goContext()) != 0 {
		t.Fatalf("context = %q, want none", dashboard.goContext())
	}
	dashboard.DispatchCommand(CommandIdNewSessionWizard)
	if _, ok := dashboard.mode.(ModeNew); !ok {
		t.Fatalf("mode = %T, want the new-session wizard", dashboard.mode)
	}
	dashboard.CancelModal()
	dashboard.SetActiveWorkspace(&firstID)
	if directory := dashboard.GoMode().Directory; directory != first.Directory {
		t.Fatalf("go directory = %q, want %q", directory, first.Directory)
	}
	if action := dashboard.DispatchCommand(CommandIdNewSessionWizard); !reflect.DeepEqual(action, DashboardActionGoLaunch{WorkspaceID: firstID, Directory: first.Directory, Recipe: prepared}) {
		t.Fatalf("action = %#v, want the prepared recipe's launch", action)
	}
}

func TestChangeSetupIsExplicitAndCancellingKeepsThePreviousRecipe(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.BeginGo(goTestMode(), false, goTestStartup(dashboard))
	dashboard.DispatchCommand(CommandIdChangeGoSetup)
	if _, ok := dashboard.mode.(ModeNew); !ok {
		t.Fatalf("mode = %T, want the new-session wizard", dashboard.mode)
	}
	dashboard.CancelModal()
	if action := dashboard.DispatchCommand(CommandIdNewSessionWizard); !reflect.DeepEqual(action, DashboardActionGoLaunch{WorkspaceID: *goTestMode().WorkspaceID, Directory: goTestMode().Directory, Recipe: *goTestMode().Recipe}) {
		t.Fatalf("action = %#v, want the recipe's launch", action)
	}
}

func TestFailedContextProbeReplacesOldLocationInsteadOfClaimingItIsCurrent(t *testing.T) {
	session := runningSession()
	id := session.ID
	dashboard := dashboardWithSession(session)
	dashboard.BeginGo(goTestMode(), false, goTestStartup(dashboard))
	dashboard.SetGoContext(id, client.DaemonOk(wiretypes.DaemonPair[string, string]{First: "/old", Second: "main"}))
	dashboard.SetGoContext(id, client.DaemonErr[wiretypes.DaemonPair[string, string]]("target disconnected"))
	text := goTestContext(dashboard)
	if !strings.Contains(text, "target disconnected") {
		t.Fatalf("context = %q, want the failure", text)
	}
	if strings.Contains(text, "/old") {
		t.Fatalf("context = %q, must not claim the old location", text)
	}
}

func TestSimpleModeLaunchesTheFixedLocalRecipeWithReviewOffAndNoWizard(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	simple := goTestSimpleMode()
	simpleDirectory := simple.Directory
	expected := *simple.Recipe
	if action := dashboard.BeginGo(simple, false, nil); !reflect.DeepEqual(action, goTestSimpleLaunch(simple)) {
		t.Fatalf("action = %#v, want the simple recipe's launch", action)
	}
	if !dashboard.SimpleMode() {
		t.Fatal("simple mode should be on")
	}
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode = %T, want the dashboard", dashboard.mode)
	}
	if dashboard.PrefixPending() {
		t.Fatal("the prefix must not be pending")
	}
	if action := dashboard.DispatchCommand(CommandIdNewSessionWizard); !reflect.DeepEqual(action, goTestSimpleLaunch(simple)) {
		t.Fatalf("action = %#v, want the simple recipe's launch", action)
	}

	action := dashboard.GoLaunchAction(DashboardActionGoLaunch{WorkspaceID: *simple.WorkspaceID, Directory: simple.Directory, Recipe: expected, Simple: true})
	create, ok := action.(DashboardActionCreateSession)
	if !ok {
		t.Fatalf("simple mode should create a session directly: %#v", action)
	}
	if create.TargetTemplateID != simpleTargetID {
		t.Fatalf("target = %q, want %q", create.TargetTemplateID, simpleTargetID)
	}
	if create.ProjectDirectory == nil || *create.ProjectDirectory != simpleDirectory {
		t.Fatalf("project directory = %v, want %q", create.ProjectDirectory, simpleDirectory)
	}
	if create.CreateManagedWorktree != nil || !create.ManagedWorktreeWhenAvailable {
		t.Fatal("simple mode asks for a managed worktree when the folder can have one")
	}
	if !reflect.DeepEqual(create.Subagents, expected.Subagents) {
		t.Fatalf("sub-agents = %#v, want %#v", create.Subagents, expected.Subagents)
	}
	if create.Review == nil {
		t.Fatal("simple mode turns review off")
	}
	if _, off := (*create.Review).(core.SessionReviewOff); !off {
		t.Fatalf("review = %#v, want off", *create.Review)
	}
	if dashboard.RememberGoLaunch(action) != nil {
		t.Fatal("simple mode must not rewrite the normal go-mode recipe")
	}
}

func TestSimpleModeDoesNotReuseALocalSessionThatMayBeReviewed(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	simple := goTestSimpleMode()
	reviewed := goTestStartup(dashboard)
	if reviewed == nil {
		t.Fatal("fixture session")
	}
	reviewed.State = core.SessionStateRunning
	reviewed.TargetTemplateID = simpleTargetID
	createManagedWorktree := true
	reviewed.CreateManagedWorktree = &createManagedWorktree
	reviewed.Review = nil

	if action := dashboard.BeginGo(simple, false, reviewed); !reflect.DeepEqual(action, goTestSimpleLaunch(simple)) {
		t.Fatalf("action = %#v, want the simple recipe's launch", action)
	}
	if _, ok := dashboard.mode.(ModeDashboard); !ok {
		t.Fatalf("mode = %T, want the dashboard", dashboard.mode)
	}
}

// A folder without a Git commit cannot give simple mode a worktree (#2838).
// The header says the conversation edits the folder, also when the next
// `mj simple` reopens it, and a direct session in a committed folder is not
// simple mode's to reopen.
func TestSimpleModeWorksInAFolderWithoutACommitAndReopensThatConversation(t *testing.T) {
	plain := runningSession()
	plain.State = core.SessionStateRunning
	plain.TargetTemplateID = simpleTargetID
	direct := false
	plain.CreateManagedWorktree = &direct
	var off core.SessionReview = core.SessionReviewOff{}
	plain.Review = &off
	plain.Project = goTestFolderProject(true)
	dashboard := dashboardWithSession(plain)
	simple := goTestSimpleMode()
	session := goTestStartup(dashboard)
	if action := dashboard.BeginGo(simple, false, session); reflect.DeepEqual(action, goTestSimpleLaunch(simple)) {
		t.Fatal("simple mode started another conversation instead of reopening the one in the folder")
	}
	if context := goTestContext(dashboard); !strings.Contains(context, "edits the folder directly") || !strings.Contains(context, "first commit") {
		t.Fatalf("context = %q, want it to say the conversation edits the folder", context)
	}

	// A committed folder's direct session is not simple mode's.
	session.Project = goTestFolderProject(false)
	if action := dashboard.BeginGo(simple, false, session); !reflect.DeepEqual(action, goTestSimpleLaunch(simple)) {
		t.Fatalf("action = %#v, want the simple recipe's launch", action)
	}
}

// `mj simple` also opens the saved `mj go` workspaces. A launch keeps the
// mode it began in when the dashboard switches workspaces before it is
// prepared: only a simple launch asks for a worktree when available, turns
// review off and is not remembered as the folder's `mj go` recipe; a saved
// recipe keeps its explicit worktree choice and the review settings, and is
// remembered for its own workspace (#2838, #2890).
func TestASimpleLaunchKeepsItsModeAcrossAWorkspaceSwitch(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	simple := goTestSimpleMode()
	simpleID := *simple.WorkspaceID
	worktree, direct := true, false
	local := goTestMode()
	localID := "saved-local"
	local.WorkspaceID = &localID
	local.Directory = "/projects/local"
	localRecipe := *local.Recipe
	localRecipe.TargetID = simpleTargetID
	localRecipe.BundleID = nil
	localRecipe.ProjectDirectory = &local.Directory
	localRecipe.CreateManagedWorktree = &worktree
	local.Recipe = &localRecipe
	container := goTestMode()
	containerID := "saved-container"
	container.WorkspaceID = &containerID
	containerRecipe := *container.Recipe
	containerRecipe.CreateManagedWorktree = &direct
	container.Recipe = &containerRecipe
	dashboard.RegisterGoWorkspaces([]GoMode{local, container})

	began, ok := dashboard.BeginGo(simple, false, nil).(DashboardActionGoLaunch)
	if !ok || !began.Simple || began.WorkspaceID != simpleID {
		t.Fatalf("launch = %#v, want a simple launch in %q", began, simpleID)
	}
	saved := []GoMode{local, container}
	var launches []DashboardActionGoLaunch
	for _, mode := range saved {
		dashboard.SetActiveWorkspace(mode.WorkspaceID)
		launch, ok := dashboard.DispatchCommand(CommandIdNewSessionWizard).(DashboardActionGoLaunch)
		want := DashboardActionGoLaunch{WorkspaceID: *mode.WorkspaceID, Directory: mode.Directory, Recipe: *mode.Recipe}
		if !ok || !reflect.DeepEqual(launch, want) {
			t.Fatalf("launch = %#v, want %#v", launch, want)
		}
		launches = append(launches, launch)
	}
	// The simple launch is prepared while a saved workspace is selected.
	create := dashboard.GoLaunchAction(began).(DashboardActionCreateSession)
	if !create.ManagedWorktreeWhenAvailable || create.CreateManagedWorktree != nil || create.WorkspaceID != simpleID {
		t.Fatalf("create = %#v, want a worktree when available in %q", create, simpleID)
	}
	if create.Review == nil {
		t.Fatal("a simple launch turns review off")
	}
	if remembered := dashboard.RememberGoLaunch(create); remembered != nil {
		t.Fatalf("remembered = %#v, want a simple launch left out of the folder's recipe", remembered)
	}
	// The saved launches are prepared after a switch back to the simple
	// workspace.
	dashboard.SetActiveWorkspace(&simpleID)
	for i, launch := range launches {
		mode := saved[i]
		create := dashboard.GoLaunchAction(launch).(DashboardActionCreateSession)
		if create.ManagedWorktreeWhenAvailable || !reflect.DeepEqual(create.CreateManagedWorktree, mode.Recipe.CreateManagedWorktree) {
			t.Fatalf("%s: create = %#v, want the saved worktree choice", *mode.WorkspaceID, create)
		}
		if create.Review != nil {
			t.Fatalf("%s: review = %#v, want the saved settings to decide", *mode.WorkspaceID, *create.Review)
		}
		remembered := dashboard.RememberGoLaunch(create)
		if remembered == nil || remembered.Directory != mode.Directory || !reflect.DeepEqual(remembered.Recipe, *mode.Recipe) {
			t.Fatalf("%s: remembered = %#v, want the launch remembered for %q", *mode.WorkspaceID, remembered, mode.Directory)
		}
	}
}

func TestGoFolderLaunchUsesResolvedProjectOnlyForReviewSizing(t *testing.T) {
	fallback := core.HostContainerSize{Cpus: 4, MemoryBytes: 8 << 30}
	large := core.HostContainerSize{Cpus: 6, MemoryBytes: 12 << 30}
	small := core.HostContainerSize{Cpus: 3, MemoryBytes: 6 << 30}
	for _, tc := range []struct {
		name      string
		project   *core.HostContainerSize
		remaining uint64
		refused   bool
	}{
		{"only fallback fits", &large, 10 << 30, true},
		{"only project fits", &small, 7 << 30, false},
		{"no project default", nil, 7 << 30, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := goTestMode()
			mode.Recipe.BundleID = nil
			// Only the daemon knows which alias supplies the default.
			configuration := func(memory string) core.Config {
				cfg := config()
				target := cfg.Targets["podman"].(core.TargetTemplateLocalPodman)
				target.ContainerTemplate.MemoryHardLimit = wzPtr(true)
				cfg.Targets["podman"] = target
				bundle := goTestFolderProject(false).Bundle
				bundle.CPUs, bundle.Memory = wzPtr("6"), wzPtr(memory)
				cfg.Bundles["alias"] = bundle
				return cfg
			}
			dashboard := wzNewDashboard(configuration("12g"), core.NewStateState())
			dashboard.goMode = &mode
			dashboard.changeGoSetup()
			wizard := newWizard(dashboard)
			wizard.step = WizardStepTarget
			if action := dashboard.advanceNewWizardStep(wizard); !wizardActionIsNone(action) || wizard.step != WizardStepReview {
				t.Fatalf("expected review without saving a project, got %T at %v", action, wizard.step)
			}
			setLocalContainerCapacity(dashboard, core.HostContainerSize{Cpus: 12, MemoryBytes: 64 << 30}, core.HostContainerSize{}, core.HostContainerSize{Cpus: 12, MemoryBytes: tc.remaining}, true)
			warning := func() string { return dashboard.wizardSizeWarning(wizard, dashboard.wizardSize(wizard)) }
			generation := dashboard.SessionPreflightGeneration()
			wzDefaultSizeIs(t, dashboard, fallback)
			if !dashboard.projectMayChangeSize(wizard) || warning() != "" {
				t.Fatalf("provisional warning = %q", warning())
			}
			wizard.resourceAllocation = core.SessionResourceAllocationContainer(large)
			if warning() == "" {
				t.Fatal("explicit size needs a warning")
			}
			wizard.resourceAllocation = nil
			dashboard.ApplyRemoteSessionPreflight(generation, nil, nil, wzPtr("offline"))
			if _, known := wizard.ProjectDefaultSize(dashboard); known {
				t.Fatal("failed check resolved a project")
			}
			dashboard.BeginRemoteSessionPreflight(generation)
			dashboard.ApplyRemoteSessionPreflight(generation, nil, tc.project, nil)
			if size, known := wizard.ProjectDefaultSize(dashboard); !known || !wizardOptionalEqual(size, tc.project) {
				t.Fatalf("resolved size = %+v, known = %v", size, known)
			}
			want := fallback
			if tc.project != nil {
				want = *tc.project
			}
			wzDefaultSizeIs(t, dashboard, want)
			if msg := warning(); (msg != "") != tc.refused || tc.refused && !strings.Contains(msg, "This launch would be refused") {
				t.Fatalf("warning = %q, want refused = %v", msg, tc.refused)
			}
			setup := dashboard.createSessionActionWithoutClosing(wizard)
			wizard.resourceAllocation = core.SessionResourceAllocationContainer(fallback)
			if dashboard.wizardSize(wizard) != wizard.resourceAllocation {
				t.Fatal("resolved default replaced an explicit size")
			}
			wizard.resourceAllocation = nil
			dashboard.SetConfig(configuration("14g"))
			wizard = newWizard(dashboard)
			dashboard.ApplyRemoteSessionPreflight(generation, nil, tc.project, nil)
			if wizard.checkedPlan != nil || dashboard.SessionPreflightGeneration() == generation {
				t.Fatal("stale plan survived a size-only config edit")
			}
			dashboard.CancelModal()
			fast := dashboard.GoLaunchAction(DashboardActionGoLaunch{WorkspaceID: *mode.WorkspaceID, Directory: mode.Directory, Recipe: *mode.Recipe})
			for _, action := range []DashboardAction{setup, fast} {
				create := action.(DashboardActionCreateSession)
				if create.BundleID != "" || create.ProjectDirectory == nil || *create.ProjectDirectory != mode.Directory || create.ResourceAllocation != nil {
					t.Fatalf("folder launch = %+v", create)
				}
				saved := dashboard.RememberGoLaunch(action)
				if saved == nil || saved.Recipe.BundleID != nil || saved.Recipe.ProjectDirectory != nil || saved.Recipe.ResourceAllocation != nil {
					t.Fatalf("saved implicit folder recipe = %+v", saved)
				}
			}
		})
	}
}

func TestGoFolderReviewKeepsConfirmedProviderAfterProjectResolution(t *testing.T) {
	mode := goTestMode()
	mode.Recipe.BundleID = nil
	cfg := config()
	cfg.Bundles["saved"] = goTestFolderProject(false).Bundle
	dashboard := wzNewDashboard(cfg, core.NewStateState())
	dashboard.goMode = &mode
	dashboard.changeGoSetup()
	wizard := newWizard(dashboard)
	wizard.step = WizardStepTarget
	dashboard.advanceNewWizardStep(wizard)
	wizard.Mounts().mounts = []core.AdditionalMount{{}}
	wizard.resolvedProfile = &newWizardResolvedProfile{id: mode.Recipe.ProfileID, provider: core.QuotaProviderOther{Value: "provider"}}
	request := wizard.providerSelectionRequest(dashboard)
	if request == nil || request.BundleID != "" || !request.HasAdditionalMounts {
		t.Fatalf("unbound provider request = %+v", request)
	}
	wizard.resolvedProfile.confirmed = providerDraw{*request, dashboard.config.Revision()}
	dashboard.ApplyRemoteSessionPreflight(dashboard.SessionPreflightGeneration(), nil, &core.HostContainerSize{Cpus: 6, MemoryBytes: 12 << 30}, nil)
	if request := wizard.providerSelectionRequest(dashboard); request != nil {
		t.Fatalf("sizing project triggered another provider draw: %+v", request)
	}
}
