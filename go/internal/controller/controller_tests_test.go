// Port of the parts of mj-controller/src/controller/tests.rs that exercise
// controller.rs, backend.rs and test_support.rs: project sources, session
// registration, container settings, the id renames and the store guard.
//
// The tests of the other modules in that file (path completion, sub-agents,
// reviewer children, recovery through a durable target) wait for those
// modules' bodies; see the unit report.

package controller

import (
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// runIsolatedChild runs test in its child process and fails t with the
// child's output when the child fails (Rust: `IsolatedTest::run`).
//
// A child that skips exits with status 0, so the parent reads its report: a
// skipped child skips its parent, with the child's reason.
func runIsolatedChild(t *testing.T, test *targets.IsolatedTest) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	test.Env("MJ_TEST_FENCE_READ_WORKER", executable)
	report := string(test.Run(t).Stdout)
	if index := strings.Index(report, "--- SKIP: "+t.Name()+" "); index >= 0 {
		lines := strings.Split(strings.TrimSpace(report[:index]), "\n")
		reason := strings.TrimSpace(lines[len(lines)-1])
		if _, after, found := strings.Cut(reason, ".go:"); found {
			if _, text, found := strings.Cut(after, ": "); found {
				reason = text
			}
		}
		t.Skip(reason)
	}
}

// runRegistrationChild is `run_registration_child`: MJ_DATA_DIR is
// process-global, so every test that reaches the controller database runs in
// an exact child with its own data directory.
func runRegistrationChild(t *testing.T, marker string, dataDirectory string) {
	t.Helper()
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).
		Env(marker, "1").
		Env("MJ_DATA_DIR", dataDirectory).
		Env("MJ_CONFIG_DIR", dataDirectory))
}

// inRegistrationChild reports whether the caller is the child of its own
// run; in the parent it runs the child and reports false.
func inRegistrationChild(t *testing.T, marker string) bool {
	t.Helper()
	if _, ok := os.LookupEnv(marker); ok {
		return true
	}
	runRegistrationChild(t, marker, t.TempDir())
	return false
}

// installIsolatedWriter installs the one database writer of an isolated
// child and removes it when the test ends.
func installIsolatedWriter(t *testing.T) {
	t.Helper()
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Errorf("shut the isolated writer down: %v", err)
		}
	})
}

func ctlStr(value string) *string { return &value }

// cloneConfigForTest is `Config::clone` for the maps these tests edit.
func cloneConfigForTest(config core.Config) core.Config {
	clone := config
	clone.Profiles = maps.Clone(config.Profiles)
	clone.Bundles = cloneBundles(config.Bundles)
	clone.Targets = maps.Clone(config.Targets)
	clone.Machines = maps.Clone(config.Machines)
	clone.DefaultTargets = maps.Clone(config.DefaultTargets)
	clone.DisabledTargets = maps.Clone(config.DisabledTargets)
	return clone
}

func loggedInCodexProfile(t *testing.T, home string) core.HarnessProfile {
	t.Helper()
	requireNoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"OPENAI_API_KEY":"test-key"}`), 0o600))
	return core.NewHarnessProfile(core.HarnessKindCodex, home)
}

func launchRegistrationConfig(t *testing.T) core.Config {
	t.Helper()
	config := registrationConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
	return config
}

// registrationConfig: one profile, one bundle with nothing checked out
// locally, and one container target, which is all
// `register_session_with_resources` reads.
func registrationConfig() core.Config {
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/home/dev/.codex")
	config.Bundles["project"] = core.ProjectBundle{
		PrimaryRepo: "project",
		Repositories: []core.ProjectRepository{{
			ID:          "project",
			Github:      ctlStr("owner/project"),
			Local:       nil,
			Destination: "project",
			GitRef:      nil,
		}},
	}
	config.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			Image:            "example.invalid/hel-test:latest",
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}
	return config
}

func registrationController(config core.Config) *Controller {
	return &Controller{Config: config, State: core.NewStateState()}
}

// launchController is registrationController with config's bundles saved,
// as a daemon's controller is loaded from the saved config: a launch records
// its session only while the saved config still defines its bundle
// (recordLaunch).
func launchController(t *testing.T, config core.Config) *Controller {
	t.Helper()
	saveBundles(t, config.Bundles)
	return registrationController(config)
}

// saveBundles makes bundles the saved config's whole bundle list.
func saveBundles(t *testing.T, bundles map[string]core.ProjectBundle) {
	t.Helper()
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Bundles = cloneBundles(bundles)
		return struct{}{}, nil
	})
	requireNoError(t, err)
}

func launchOptions(additionalMounts []core.AdditionalMount) SessionLaunchOptions {
	key, ok := core.QuotaProviderOpenAI{}.LaunchPreferenceKey()
	var providerKey *string
	if ok {
		providerKey = &key
	}
	return SessionLaunchOptions{

		OracleChoice:          nil,
		RememberLaunchChoices: true,
		ProviderKey:           providerKey,
		SubagentPreference:    store.SubagentPreferenceWriteReplace,
		RememberContainerSize: true,
		Review:                nil,
		NoProjectMemory:       false,
		NoGithubEvents:        false,
		NoGithubCredentials:   false,
		NotificationsIgnored:  false,
		At:                    nil,
		Branch:                nil,
		Base:                  nil,
		NoLaterHistory:        false,
		Subagents:             nil,
		CreateManagedWorktree: nil,
		InitialPrompt:         nil,
		WorkspaceID:           core.DefaultWorkspaceID,
		AdditionalMounts:      additionalMounts,
		ResourceAllocation:    nil,
		ProjectDirectory:      nil,
		SessionTitleOverride:  nil,
	}
}

// register is `register_session_with_resources` for the codex profile and
// the fixture project on the podman target.
func register(t *testing.T, controller *Controller, title string, options SessionLaunchOptions) string {
	t.Helper()
	id, err := controller.RegisterSessionWithResources("codex", "project", "podman", title, options)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func requireErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error; want one containing %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err.Error(), want)
	}
}

// requireUnusableRefusal: a request the caller has to change is an
// unusable refusal, which the daemon API answers with a 4xx and the
// refusal's own sentence; any other error is answered as a 500 (#2841).
func requireUnusableRefusal(t *testing.T, err error, want string) {
	t.Helper()
	requireErrorContains(t, err, want)
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindUnusable {
		t.Fatalf("error %q is not an unusable refusal", err.Error())
	}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestBundleCreationCombinesSourcesWithFirstPrimaryAndStableCollisions(t *testing.T) {
	config := core.DefaultConfig()
	sources := []string{"example/app", "other/app"}

	bundleID, err := CreateBundleFromSourcesInConfig(&config, sources)
	requireNoError(t, err)
	bundle := config.Bundles[bundleID]
	if bundleID != "app" {
		t.Fatalf("bundle id = %q", bundleID)
	}
	if bundle.PrimaryRepo != "app" {
		t.Fatalf("primary = %q", bundle.PrimaryRepo)
	}
	var ids, destinations []string
	for _, repository := range bundle.Repositories {
		ids = append(ids, repository.ID)
		destinations = append(destinations, repository.Destination)
	}
	if !slices.Equal(ids, []string{"app", "app-2"}) {
		t.Fatalf("ids = %v", ids)
	}
	if !slices.Equal(destinations, []string{"app", "app-2"}) {
		t.Fatalf("destinations = %v", destinations)
	}
	if got := bundle.Repositories[0].Github; got == nil || *got != "example/app" {
		t.Fatalf("github = %v", got)
	}
	if got := bundle.Repositories[1].Github; got == nil || *got != "other/app" {
		t.Fatalf("github = %v", got)
	}
}

func TestBundleCreationCombinesLocalAndGithubSourcesAndRejectsLocalAliases(t *testing.T) {
	directory := t.TempDir()
	root := filepath.Join(directory, "app")
	requireNoError(t, os.MkdirAll(root, 0o777))
	store.TestGit(root, []string{"init"})
	nested := filepath.Join(root, "nested")
	requireNoError(t, os.Mkdir(nested, 0o777))
	config := core.DefaultConfig()
	sources := []string{root, "example/shared"}
	id, err := CreateBundleFromSourcesInConfig(&config, sources)
	requireNoError(t, err)
	bundle := config.Bundles[id]
	canonical, err := core.EvalSymlinks(root)
	requireNoError(t, err)
	if got := bundle.Primary().Local; got == nil || *got != canonical {
		t.Fatalf("local = %v, want %q", got, canonical)
	}
	if got := bundle.Repositories[1].Github; got == nil || *got != "example/shared" {
		t.Fatalf("github = %v", got)
	}
	before := cloneConfigForTest(config)
	aliases := []string{root, nested}
	_, err = CreateBundleFromSourcesInConfig(&config, aliases)
	requireUnusableRefusal(t, err, "duplicate repository source")
	if !reflect.DeepEqual(config, before) {
		t.Fatal("a refused alias changed the config")
	}
}

func TestDirectoryDiscoveryKeepsTheSavedTransportForAnExistingIdentity(t *testing.T) {
	config := core.DefaultConfig()
	saved, err := CreateQuickBundleInConfig(&config, "ssh://git@github.com/BrokkAi/hel.git")
	requireNoError(t, err)
	before := cloneConfigForTest(config)
	discovered, _, err := addProjectSources(&config, []string{"https://github.com/BrokkAi/hel.git"}, true, &core.ProcessExecutor{})
	requireNoError(t, err)
	if discovered != saved {
		t.Fatalf("discovered %q, saved %q", discovered, saved)
	}
	if !reflect.DeepEqual(config, before) {
		t.Fatal("discovery changed the config")
	}
}

// Hard-won: 85ee0a63d: matching a network identity silently reused a different SSH login.
func TestProjectSelectionRefusesADifferentSSHLoginOnTheSameIdentity(t *testing.T) {
	config := core.DefaultConfig()
	saved, err := CreateQuickBundleInConfig(&config, "alice@git.example:hel.git")
	requireNoError(t, err)
	before := cloneConfigForTest(config)
	for _, discovered := range []bool{false, true} {
		_, _, err := addProjectSources(&config, []string{"bob@git.example:hel.git"}, discovered, &core.ProcessExecutor{})
		if err == nil {
			t.Fatal("a different login was accepted")
		}
		refusal, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("not a refusal: %v", err)
		}
		if !strings.Contains(refusal.Message(), saved) {
			t.Fatal(refusal.Message())
		}
		if !strings.Contains(refusal.Message(), "alice") {
			t.Fatal(refusal.Message())
		}
		if !reflect.DeepEqual(config, before) {
			t.Fatal("a refused login changed the config")
		}
	}
}

func TestSelectingALinkedCheckoutReusesIdentityAndRetainsItsPushSettings(t *testing.T) {
	checkout := CommittedRepository(t)
	worktreeParent := t.TempDir()
	worktree := filepath.Join(worktreeParent, "linked")
	git := func(path string, args ...string) {
		t.Helper()
		command := core.NewCommandSpec("git", args)
		command.Cwd = &path
		output, err := core.ProcessExecutor{}.Execute(&command)
		requireNoError(t, err)
		if output.Status != 0 {
			t.Fatal(core.LossyUTF8(output.Stderr))
		}
	}
	git(checkout, "remote", "add", "origin", "https://github.com/acme/app.git")
	git(checkout, "remote", "set-url", "--push", "origin", "git@github.com:main-owner/app.git")
	git(checkout, "worktree", "add", "-q", "-b", "feature", worktree)
	git(checkout, "config", "extensions.worktreeConfig", "true")
	git(worktree, "config", "--worktree", "remote.origin.pushurl", "git@github.com:feature-owner/app.git")
	config := core.DefaultConfig()
	mainID, err := CreateQuickBundleInConfig(&config, checkout)
	requireNoError(t, err)
	linkedID, err := CreateQuickBundleInConfig(&config, filepath.Join(worktree, "nested"))
	requireNoError(t, err)
	if linkedID != mainID {
		t.Fatalf("linked %q, main %q", linkedID, mainID)
	}
	if len(config.Bundles) != 1 {
		t.Fatalf("bundles = %d", len(config.Bundles))
	}
	bundle := config.Bundles[linkedID]
	source := bundle.Primary()
	canonical, err := core.EvalSymlinks(worktree)
	requireNoError(t, err)
	if source.Local == nil || *source.Local != canonical {
		t.Fatalf("local = %v, want %q", source.Local, canonical)
	}
	resolved, err := core.ResolveRepository(source, core.ProcessExecutor{})
	requireNoError(t, err)
	if resolved.FetchURL != "https://github.com/acme/app.git" {
		t.Fatalf("fetch url = %q", resolved.FetchURL)
	}
	if !slices.Contains(resolved.PushURLs, "git@github.com:feature-owner/app.git") {
		t.Fatalf("push urls = %v", resolved.PushURLs)
	}
}

func TestBundleCreationRejectsDuplicateNormalizedSourcesAtomically(t *testing.T) {
	config := core.DefaultConfig()
	before := cloneConfigForTest(config)
	sources := []string{"example/app", "https://github.com/EXAMPLE/APP.git"}

	_, err := CreateBundleFromSourcesInConfig(&config, sources)
	requireUnusableRefusal(t, err, "duplicate repository source")
	if !reflect.DeepEqual(config, before) {
		t.Fatal("a refused request changed the config")
	}
}

func TestBundleCreationValidatesEverySourceBeforeMutatingConfig(t *testing.T) {
	config := core.DefaultConfig()
	before := cloneConfigForTest(config)
	invalidDirectory := t.TempDir()
	sources := []string{"example/app", invalidDirectory}

	_, err := CreateBundleFromSourcesInConfig(&config, sources)
	requireErrorContains(t, err, "not a Git repository")
	if !reflect.DeepEqual(config, before) {
		t.Fatal("a refused request changed the config")
	}
}

func TestBundleCreationReusesAnExactSourceSetAndRejectsObsoletePins(t *testing.T) {
	config := core.DefaultConfig()
	config.Bundles["all"] = core.ProjectBundle{
		PrimaryRepo: "app",
		Repositories: []core.ProjectRepository{
			{ID: "app", Github: ctlStr("example/app"), Local: nil, Destination: "app", GitRef: nil},
			{ID: "shared", Github: ctlStr("example/shared"), Local: nil, Destination: "shared", GitRef: nil},
		},
	}

	oneSource := []string{"example/app"}
	created, err := CreateBundleFromSourcesInConfig(&config, oneSource)
	requireNoError(t, err)
	if created != "app" {
		t.Fatalf("created = %q", created)
	}
	if got := len(config.Bundles[created].Repositories); got != 1 {
		t.Fatalf("repositories = %d", got)
	}
	again, err := CreateBundleFromSourcesInConfig(&config, oneSource)
	requireNoError(t, err)
	if again != "app" {
		t.Fatalf("again = %q", again)
	}

	exactSources := []string{"example/app", "example/shared"}
	exact, err := CreateBundleFromSourcesInConfig(&config, exactSources)
	requireNoError(t, err)
	if exact != "all" {
		t.Fatalf("exact = %q", exact)
	}
	if len(config.Bundles) != 2 {
		t.Fatalf("bundles = %d", len(config.Bundles))
	}
	all := config.Bundles["all"]
	all.Repositories = slices.Clone(all.Repositories)
	all.Repositories[0].GitRef = ctlStr("release")
	config.Bundles["all"] = all
	before := cloneConfigForTest(config)
	_, err = CreateBundleFromSourcesInConfig(&config, exactSources)
	requireErrorContains(t, err, "git_ref is no longer supported")
	if !reflect.DeepEqual(config, before) {
		t.Fatal("a refused request changed the config")
	}
}

const staleConfiguredRepositoryChild = "MJ_TEST_STALE_CONFIGURED_REPOSITORY_CHILD"

// Hard-won: #1226: an unreadable local repository in another bundle aborted source lookup.
func TestBundleCreationSkipsUnreadableConfiguredRepositories(t *testing.T) {
	if _, ok := os.LookupEnv(staleConfiguredRepositoryChild); !ok {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).
			Env(staleConfiguredRepositoryChild, "1").
			IsolatedStore(t.TempDir()))
		return
	}

	staleLocal := t.TempDir()
	config := core.DefaultConfig()
	config.Bundles["a-stale"] = core.ProjectBundle{
		PrimaryRepo: "stale",
		Repositories: []core.ProjectRepository{{
			ID: "stale", Github: nil, Local: &staleLocal, Destination: "stale", GitRef: nil,
		}},
	}
	config.Bundles["z-existing"] = core.ProjectBundle{
		PrimaryRepo: "existing",
		Repositories: []core.ProjectRepository{{
			ID: "existing", Github: ctlStr("owner/existing"), Local: nil, Destination: "existing", GitRef: nil,
		}},
	}

	reused, err := CreateBundleFromSourcesInConfig(&config, []string{"owner/existing"})
	requireNoError(t, err)
	if reused != "z-existing" {
		t.Fatalf("reused = %q", reused)
	}

	created, err := CreateBundleFromSourcesInConfig(&config, []string{"owner/new-project"})
	requireNoError(t, err)
	if created != "new-project" {
		t.Fatalf("created = %q", created)
	}
	bundle := config.Bundles[created]
	if got := bundle.Primary().Github; got == nil || *got != "owner/new-project" {
		t.Fatalf("github = %v", got)
	}

	requireNoError(t, config.Save())
	invalidLocal := t.TempDir()
	_, err = CreateBundleFromSources([]string{invalidLocal})
	requireUnusableRefusal(t, err, "not a Git repository")
}

func TestGithubCredentialsCreationDefaultIsResolvedOnceAndChildrenCanOptOut(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_GITHUB_CREDENTIALS_CHOICE") {
		return
	}
	installIsolatedWriter(t)
	controller := launchController(t, launchRegistrationConfig(t))
	type accepted struct {
		id       string
		expected bool
	}
	var acceptedSessions []accepted
	for _, step := range []struct{ globalDefault, explicit, expected bool }{
		{true, false, false},
		{true, true, true},
		{false, false, true},
	} {
		controller.Config.Github.SessionCredentials = step.globalDefault
		options := launchOptions(nil)
		options.NoGithubCredentials = step.explicit
		id := register(t, controller, "credentials", options)
		if got := controller.State.Sessions.Index(id).NoGithubCredentials; got != step.expected {
			t.Fatalf("no_github_credentials = %v, want %v", got, step.expected)
		}
		acceptedSessions = append(acceptedSessions, accepted{id, step.expected})
	}
	controller.Config.Github.SessionCredentials = true
	state, err := store.LoadState()
	requireNoError(t, err)
	controller.State = state
	for _, session := range acceptedSessions {
		if got := controller.State.Sessions.Index(session.id).NoGithubCredentials; got != session.expected {
			t.Fatalf("no_github_credentials = %v, want %v", got, session.expected)
		}
	}
	parentID := acceptedSessions[0].id
	parent := controller.State.Sessions.GetMut(parentID)
	parent.State = core.SessionStateRunning
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	parent.Target = core.TargetLocatorLocalPodman{
		ContainerID:      "credential-test-container",
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		BorrowedFrom:     nil,
	}
	requireNoError(t, store.SaveSession(parent))
	child, err := controller.RegisterSubagent(sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       nil,
		NoGithubCredentials: true,
		Kind:                core.SubagentKindWorker,
		Orchestrator:        false,
		ReviewerLaunch:      nil,
		ParentSessionID:     parentID,
		TaskName:            "without credentials",
		ProfileID:           "codex",
		Model:               nil,
		Effort:              nil,
		FastMode:            false,
		WorkingDirectory:    "",
		InitialPrompt:       "Inspect the source",
		RequestKey:          "credential-child",
		ReportRoot:          nil,
		Category:            "straightforward",
	})
	requireNoError(t, err)
	childID := child.ChildSessionID
	restored, err := store.LoadState()
	requireNoError(t, err)
	if !restored.Sessions.Index(childID).NoGithubCredentials {
		t.Fatal("the child did not keep its opt-out")
	}
	if restored.Sessions.Index(parentID).NoGithubCredentials {
		t.Fatal("the parent lost its credentials")
	}
}

func TestRegistrationPreservesOracleChoice(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_ORACLE_REGISTRATION_NOTICE") {
		return
	}
	installIsolatedWriter(t)
	controller := launchController(t, registrationConfig())
	options := launchOptions(nil)
	options.OracleChoice = &core.SubagentChoice{Model: "advisor"}
	registration, err := controller.RegisterSessionReportingReview("codex", "project", "podman", "oracle choice", options)
	requireNoError(t, err)
	state, err := store.LoadState()
	requireNoError(t, err)
	if got := state.Sessions.Index(registration.ID).OracleChoice; got == nil || got.Model != "advisor" {
		t.Fatalf("oracle choice = %v", got)
	}
}

func TestRegistrationAllowsDisabledProfileButRejectsRetiredTarget(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_DISABLED_PROFILE_REGISTRATION") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	profile := config.Profiles["codex"]
	profile.Enabled = false
	config.Profiles["codex"] = profile
	controller := launchController(t, config)

	id := register(t, controller, "disabled", launchOptions(nil))
	if !controller.State.Sessions.ContainsKey(id) {
		t.Fatal("the session was not registered")
	}
	if _, ok := controller.Config.EnabledProfile("codex"); ok {
		t.Fatal("the profile is enabled")
	}
	controller.State.Sessions.Clear()
	retired, err := core.UnmarshalTargetTemplateJSON([]byte(
		`{"kind": "aws-ec2", "region": "us-east-1", "launch_template": "lt-old", "ssh_user": "ubuntu"}`))
	requireNoError(t, err)
	controller.Config.Targets["retired-ec2"] = retired
	_, err = controller.RegisterSessionWithResources("codex", "project", "retired-ec2", "retired", launchOptions(nil))
	requireErrorContains(t, err, core.LegacyEC2TargetRefusal().Message())
	if controller.State.Sessions.Len() != 0 {
		t.Fatal("a refused registration left a session")
	}
}

func TestRegistrationRejectsABaseOrBranchItCannotHonour(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_BASE_OR_BRANCH_REGISTRATION") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	controller := launchController(t, config)

	options := launchOptions(nil)
	options.Base = ctlStr("   ")
	_, err := controller.RegisterSessionWithResources("codex", "project", "podman", "blank", options)
	requireUnusableRefusal(t, err, "`base` must not be empty")

	// A raw project without a managed worktree runs in the selected
	// directory as it stands, so there is nowhere to apply the base, or the
	// branch (#2839).
	no := false
	directory := CommittedRepository(t)
	for _, tc := range []struct {
		base, branch *string
		want         string
	}{
		{base: ctlStr("HEAD~1"), want: "`base` chooses where"},
		{branch: ctlStr("topic"), want: "`branch` names the branch"},
	} {
		options = launchOptions(nil)
		options.ProjectDirectory = &directory
		options.Base = tc.base
		options.Branch = tc.branch
		options.CreateManagedWorktree = &no
		_, err = controller.RegisterSessionWithResources("codex", "", "local", "no worktree", options)
		requireUnusableRefusal(t, err, tc.want)
	}
	if controller.State.Sessions.Len() != 0 {
		t.Fatal("a refused registration left a session")
	}

	// A container checks out its own workspace at the branch and base
	// whatever the raw-project worktree choice says.
	options = launchOptions(nil)
	options.Base = ctlStr("HEAD~1")
	options.Branch = ctlStr("topic")
	options.CreateManagedWorktree = &no
	id, err := controller.RegisterSessionWithResources("codex", "project", "podman", "container", options)
	requireNoError(t, err)
	session, _ := controller.State.Sessions.Get(id)
	if session.LaunchBranch == nil || *session.LaunchBranch != "topic" || session.LaunchBase == nil || *session.LaunchBase != "HEAD~1" {
		t.Fatalf("container session recorded branch %v and base %v", session.LaunchBranch, session.LaunchBase)
	}
}

func TestMuseRegistrationRejectsMoreThanOneWorkspaceRootBeforePersisting(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_MUSE_ROOT_REGISTRATION") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	profile := config.Profiles["codex"]
	profile.Kind = core.HarnessKindMuse
	config.Profiles["codex"] = profile
	config.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: containerTarget("image", core.ImagePullPolicyAuto)}
	single := config.Bundles["project"]
	bundle := single
	second := bundle.Repositories[0]
	second.ID = "second"
	second.Destination = "second"
	bundle.Repositories = append(slices.Clone(bundle.Repositories), second)
	config.Bundles["project"] = bundle
	controller := launchController(t, config)

	_, err := controller.RegisterSessionWithResources("codex", "project", "podman", "unsupported", launchOptions(nil))

	requireUnusableRefusal(t, err, "one workspace root")
	controller.Config.Bundles["project"] = single
	saveBundles(t, controller.Config.Bundles)
	mounts := []core.AdditionalMount{{Source: "/host/models", Destination: "/mnt/models", Access: core.MountAccessRo}}
	_, err = controller.RegisterSessionWithResources("codex", "project", "podman", "attached", launchOptions(mounts))
	requireUnusableRefusal(t, err, "one workspace root")
	if controller.State.Sessions.Len() != 0 {
		t.Fatal("a refused registration left a session")
	}
	id, err := controller.RegisterSessionWithResources("codex", "project", "nitro", "saved", launchOptions(mounts))
	requireNoError(t, err)
	session, _ := controller.State.Sessions.Get(id)
	if session.HarnessKind != core.HarnessKindMuse || !slices.Equal(session.AdditionalMounts, mounts) {
		t.Fatalf("registered %v with mounts %v", session.HarnessKind, session.AdditionalMounts)
	}
}

func TestRegistrationRejectsAStartCommitItCannotHonour(t *testing.T) {
	for _, name := range []string{"short_sha", "bad_branch", "invalid_branch", "raw", "no_isolated_workspace"} {
		controller := registrationController(registrationConfig())
		controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
		options := launchOptions(nil)
		options.At = ctlStr(strings.Repeat("a", 40))
		options.Branch = ctlStr("town/run-123")
		target := "podman"
		if name == "raw" {
			target = "local"
		}
		var expected string
		switch name {
		case "short_sha":
			options.At = ctlStr("abcdef0")
			expected = "`at` must be a full nonzero commit object ID"
		case "bad_branch":
			options.Branch = ctlStr("HEAD")
			expected = "`branch` cannot be HEAD"
		case "invalid_branch":
			options.Branch = ctlStr("town..run")
			expected = "`branch` \"town..run\" is not a valid Git branch name"
		case "raw":
			// Only `at` is under test. A Windows target refuses `branch`
			// before it reads `at` (#1791), which its own tests cover.
			options.Branch = nil
			options.ProjectDirectory = ctlStr(core.LocalPathFixture("/project"))
			expected = "`at` requires `bundle_id`"
		case "no_isolated_workspace":
			no := false
			options.CreateManagedWorktree = &no
			expected = "`at` checks out its commit in an isolated workspace"
		}
		_, err := controller.RegisterSessionWithResources("codex", "project", target, "exact", options)
		requireUnusableRefusal(t, err, expected)
		if controller.State.Sessions.Len() != 0 {
			t.Fatalf("%s: a refused registration left a session", name)
		}
	}
}

// Hard-won: d81795bc9: creation probed Git separately and forgot to record a
// plain local project, leaving a session whose bundle ID described nothing.
func TestRegistrationRecordsAPlainLocalDirectoryAsItsProject(t *testing.T) {
	skipLocalBareOnWindows(t)
	// #1291: local bare fixture; a Windows controller runs no local bare sessions.
	if !inRegistrationChild(t, "MJ_TEST_PLAIN_PROJECT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	workspace := t.TempDir()
	expected, err := core.EvalSymlinks(workspace)
	requireNoError(t, err)
	config := registrationConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Review.Reviewers = []core.SubagentChoice{{Model: "gpt-6-astra", Effort: nil}}
	controller := registrationController(config)
	// A session that asked for review off already has it, so registration
	// reports no change for the caller to announce.
	options := launchOptions(nil)
	options.ProjectDirectory = &workspace
	options.Review = core.SessionReviewOff{}
	explicit, err := controller.RegisterSessionReportingReview("codex", "project", "local", "plain", options)
	requireNoError(t, err)
	if explicit.ReviewNotice != nil {
		t.Fatalf("review notice = %q", *explicit.ReviewNotice)
	}

	options = launchOptions(nil)
	options.ProjectDirectory = &workspace
	registration, err := controller.RegisterSessionReportingReview("codex", "project", "local", "plain", options)
	requireNoError(t, err)
	if registration.ReviewNotice == nil || registration.ReviewNotice.English() != core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository).English() {
		t.Fatalf("review notice = %v", registration.ReviewNotice)
	}
	id := registration.ID

	stored := controller.State.Sessions.Index(id)
	// The automatic rule is not stored as the user's choice.
	if stored.Review != nil {
		t.Fatalf("review = %v", stored.Review)
	}
	if stored.ProjectDirectory == nil || *stored.ProjectDirectory != workspace {
		t.Fatalf("project directory = %v", stored.ProjectDirectory)
	}
	if stored.ManagedWorktree != nil {
		t.Fatal("a managed worktree was recorded")
	}
	project := stored.Project
	if project == nil {
		t.Fatal("plain project was recorded")
	}
	if reason, ok := project.PrimaryPlainDirectory(); !ok || reason != core.PlainDirectoryNoRepository {
		t.Fatalf("plain reason = %q", reason)
	}
	if got := project.Bundle.Repositories[0].Local; got == nil || *got != expected {
		t.Fatalf("local = %v, want %q", got, expected)
	}
	if _, err := project.Key(); err != nil {
		t.Fatal(err)
	}
	controller.Config.Review.Reviewers = nil
	options = launchOptions(nil)
	options.ProjectDirectory = &workspace
	options.Review = core.SessionReviewPush{Reviewers: nil}
	noReviewers, err := controller.RegisterSessionReportingReview("codex", "project", "local", "plain", options)
	requireNoError(t, err)
	if noReviewers.ReviewNotice == nil || noReviewers.ReviewNotice.English() != core.NoReviewersReviewOff().English() {
		t.Fatalf("review notice = %v", noReviewers.ReviewNotice)
	}
	if got := controller.State.Sessions.Index(noReviewers.ID).Review; got == nil || !reflect.DeepEqual(*got, core.SessionReview(core.SessionReviewPush{Reviewers: nil})) {
		t.Fatalf("review = %#v", got)
	}
	// The record is also a plain directory, so the launch rule keeps review
	// off for it however the global list changes.
	effective := controller.State.EffectiveReviewConfig(&controller.Config.Review, noReviewers.ID)
	if effective.Trigger() != core.ReviewTriggerOff {
		t.Fatalf("trigger = %v", effective.Trigger())
	}

	// The API shape `{"mode":"turn","reviewers":[]}` is an explicitly empty
	// list; it gets the same treatment even with a global list present.
	controller.Config.Review.Reviewers = []core.SubagentChoice{{Model: "gpt-6-astra", Effort: nil}}
	options = launchOptions(nil)
	options.ProjectDirectory = &workspace
	review, err := core.UnmarshalSessionReviewJSON([]byte(`{"mode":"turn","reviewers":[]}`))
	requireNoError(t, err)
	options.Review = review
	emptyList, err := controller.RegisterSessionReportingReview("codex", "project", "local", "plain", options)
	requireNoError(t, err)
	if emptyList.ReviewNotice == nil || emptyList.ReviewNotice.English() != core.NoReviewersReviewOff().English() {
		t.Fatalf("review notice = %v", emptyList.ReviewNotice)
	}
	want, err := core.UnmarshalSessionReviewJSON([]byte(`{"mode":"turn","reviewers":[]}`))
	requireNoError(t, err)
	if got := controller.State.Sessions.Index(emptyList.ID).Review; got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("review = %#v, want %#v", got, want)
	}
}

func TestRegistrationWithAStartCommitStoresAnExactCheckoutOfThePrimaryRepository(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_START_COMMIT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	// A second repository that is not the primary one: `at` must not pick it.
	bundle := config.Bundles["project"]
	second := bundle.Repositories[0]
	second.ID = "second"
	second.Github = ctlStr("owner/second")
	second.Destination = "second"
	bundle.Repositories = append([]core.ProjectRepository{second}, bundle.Repositories...)
	config.Bundles["project"] = bundle
	controller := launchController(t, config)
	at := "0123456789abcdef0123456789abcdef01234567"
	options := launchOptions(nil)
	options.At = ctlStr(strings.ToUpper(at))
	options.Branch = ctlStr("town/run-1")
	id := register(t, controller, "start commit", options)
	state, err := store.LoadState()
	requireNoError(t, err)
	stored := *state.Sessions.Index(id)
	wantCheckout := &core.ExactCheckout{
		RepositoryID:   "project",
		Commit:         at,
		Branch:         ctlStr("town/run-1"),
		NoLaterHistory: false,
	}
	if !reflect.DeepEqual(stored.Checkout, wantCheckout) {
		t.Fatalf("checkout = %+v", stored.Checkout)
	}
	// The checkout owns the branch, and the base is left to default to `at`.
	if stored.LaunchBase != nil || stored.LaunchBranch != nil {
		t.Fatalf("launch base %v, branch %v", stored.LaunchBase, stored.LaunchBranch)
	}
	wantSelection := core.StartSelection{At: &at, Branch: ctlStr("town/run-1"), Base: &at, NoLaterHistory: false}
	if got := controller.State.Sessions.Index(id).StartSelection(); !reflect.DeepEqual(got, wantSelection) {
		t.Fatalf("selection = %+v", got)
	}

	options = launchOptions(nil)
	options.At = &at
	options.Base = ctlStr("v1.0")
	id = register(t, controller, "start commit with base", options)
	state, err = store.LoadState()
	requireNoError(t, err)
	wantSelection = core.StartSelection{At: &at, Branch: nil, Base: ctlStr("v1.0"), NoLaterHistory: false}
	if got := state.Sessions.Index(id).StartSelection(); !reflect.DeepEqual(got, wantSelection) {
		t.Fatalf("selection = %+v", got)
	}
}

func TestRegistrationWithoutLaterHistoryRecordsACutoffAndRefusesWhatItCannotHonor(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_NO_LATER_HISTORY_CHILD") {
		return
	}
	installIsolatedWriter(t)
	controller := launchController(t, registrationConfig())
	at := "0123456789abcdef0123456789abcdef01234567"
	base := "89abcdef0123456789abcdef0123456789abcdef"
	refusal := func(options SessionLaunchOptions, expected string) {
		t.Helper()
		_, err := controller.RegisterSessionWithResources("codex", "project", "podman", "without later history", options)
		requireUnusableRefusal(t, err, expected)
	}
	options := launchOptions(nil)
	options.NoLaterHistory = true
	refusal(options, "`no_later_history` requires `at`")
	// A name would have to resolve against remote refs the workspace lacks.
	options = launchOptions(nil)
	options.At = &at
	options.Base = ctlStr("origin/main")
	options.NoLaterHistory = true
	refusal(options, "`base` must be a full commit object ID")

	options = launchOptions(nil)
	options.At = ctlStr(strings.ToUpper(at))
	options.Base = ctlStr(strings.ToUpper(base))
	options.Branch = ctlStr("review/run-1")
	options.NoLaterHistory = true
	id := register(t, controller, "without later history", options)
	state, err := store.LoadState()
	requireNoError(t, err)
	stored := *state.Sessions.Index(id)
	wantCheckout := &core.ExactCheckout{
		RepositoryID:   "project",
		Commit:         at,
		Branch:         ctlStr("review/run-1"),
		NoLaterHistory: true,
	}
	if !reflect.DeepEqual(stored.Checkout, wantCheckout) {
		t.Fatalf("checkout = %+v", stored.Checkout)
	}
	if stored.LaunchBase == nil || *stored.LaunchBase != base {
		t.Fatalf("launch base = %v", stored.LaunchBase)
	}
	if !stored.StartSelection().NoLaterHistory {
		t.Fatal("the start selection lost no_later_history")
	}
	cutoff, ok, err := sessionHistoryCutoff(&stored)
	requireNoError(t, err)
	if !ok || cutoff.Head != at || cutoff.Base == nil || *cutoff.Base != base {
		t.Fatalf("cutoff = %+v, %v", cutoff, ok)
	}

	// Any other repository in the bundle would start with its whole history.
	bundle := controller.Config.Bundles["project"]
	second := bundle.Repositories[0]
	second.ID = "second"
	second.Github = ctlStr("owner/second")
	second.Destination = "second"
	bundle.Repositories = append(slices.Clone(bundle.Repositories), second)
	controller.Config.Bundles["project"] = bundle
	options = launchOptions(nil)
	options.At = &at
	options.NoLaterHistory = true
	_, err = controller.RegisterSessionWithResources("codex", "project", "podman", "without later history", options)
	requireUnusableRefusal(t, err, "single-repository bundle")
}

func TestRegistrationSavesTheInitialTaskBeforeProvisioning(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_INITIAL_TASK_CHILD") {
		return
	}
	installIsolatedWriter(t)
	controller := launchController(t, registrationConfig())
	prompt := "Initial task\n" + strings.Repeat("x", 70_000) + "\n\tPreserve indentation and λ"
	options := launchOptions(nil)
	options.InitialPrompt = &prompt
	id := register(t, controller, "fresh task", options)
	saved, err := store.LoadState()
	requireNoError(t, err)
	if got := saved.Sessions.Index(id).DraftInput; got != prompt {
		t.Fatalf("draft input differs: %d bytes", len(got))
	}
	if got := saved.Sessions.Index(id).State; got != core.SessionStateProvisioning {
		t.Fatalf("state = %v", got)
	}
	requireNoError(t, store.SeedSessionDraftInput(id, "a newer draft"))
	requireNoError(t, store.ClearSessionDraftInputIfMatches(id, prompt))
	state, err := store.LoadState()
	requireNoError(t, err)
	if got := state.Sessions.Index(id).DraftInput; got != "a newer draft" {
		t.Fatalf("draft input = %q", got)
	}
	requireNoError(t, store.ClearSessionDraftInputIfMatches(id, "a newer draft"))
	state, err = store.LoadState()
	requireNoError(t, err)
	if got := state.Sessions.Index(id).DraftInput; got != "" {
		t.Fatalf("draft input = %q", got)
	}
}

func TestRemovingASavedProjectKeepsAcceptedSessionDefinitions(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_MISSING_BUNDLE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	controller := registrationController(registrationConfig())
	bundle := controller.Config.Bundles["project"]
	controller.Config.Bundles["other"] = bundle
	requireNoError(t, controller.Config.Save())
	affected := register(t, controller, "affected", launchOptions(nil))
	healthy, err := controller.RegisterSessionWithResources("codex", "other", "podman", "healthy", launchOptions(nil))
	requireNoError(t, err)
	delete(controller.Config.Bundles, "project")
	requireNoError(t, controller.Config.Save())
	loaded, err := ControllerLoad()
	requireNoError(t, err)
	if loaded.State.Sessions.Len() != 2 {
		t.Fatalf("sessions = %d", loaded.State.Sessions.Len())
	}
	if issue, found := loaded.State.Sessions.Index(healthy).ConfigurationIssue(&loaded.Config); found {
		t.Fatal(issue)
	}
	_, err = loaded.ReconnectCommand(affected)
	requireErrorContains(t, err, "session has no target")
	if issue, found := loaded.State.Sessions.Index(affected).ConfigurationIssue(&loaded.Config); found {
		t.Fatal(issue)
	}
	if got := loaded.State.Sessions.Index(affected).Project.Bundle; !reflect.DeepEqual(got, bundle) {
		t.Fatalf("accepted bundle = %+v, want %+v", got, bundle)
	}
	// Loading must not turn a configuration problem into a persisted lifecycle failure.
	if !reflect.DeepEqual(*loaded.State.Sessions.Index(affected), *controller.State.Sessions.Index(affected)) {
		t.Fatal("loading changed the session")
	}
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Bundles["project"] = bundle
		return struct{}{}, nil
	})
	requireNoError(t, err)
	repaired, err := ControllerLoad()
	requireNoError(t, err)
	if issue, found := repaired.State.Sessions.Index(affected).ConfigurationIssue(&repaired.Config); found {
		t.Fatal(issue)
	}
}

func TestConfigurationIDRenameRewritesDurableSessionReferences(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_CONFIG_ID_RENAME_CHILD") {
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	config := registrationConfig()
	// A prefix no new session can use is not the rename's to refuse (#2303).
	config.Targets["old-prefix"] = core.TargetTemplateSshBare{
		SSH: core.SshConnection{Host: "old.test"}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: "./",
	}
	controller := registrationController(config)
	requireNoError(t, controller.Config.Save())
	options := launchOptions(nil)
	options.OracleChoice = &core.SubagentChoice{Model: "advisor", Effort: nil}
	sessionID := register(t, controller, "rename references", options)
	key, ok := core.QuotaProviderOpenAI{}.LaunchPreferenceKey()
	if !ok {
		t.Fatal("no launch preference key")
	}

	requireNoError(t, controller.RenameProfileID("codex", "codex-renamed"))
	state, err := store.LoadState()
	requireNoError(t, err)
	if got, found := state.LastSubagentPolicies[key]; !found || got.Mode != core.SubagentPolicyNative {
		t.Fatalf("last subagent policies = %v", state.LastSubagentPolicies)
	}
	if _, found := controller.State.LastSubagentPolicies["codex"]; found {
		t.Fatal("the old profile kept its subagent policy")
	}
	// Hard-won: #1370: a runtime switched off came back on under its new name.
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.DisabledTargets["podman"] = struct{}{}
		return struct{}{}, nil
	})
	requireNoError(t, err)
	requireNoError(t, controller.RenameTargetID("podman", "podman-renamed"))
	requireNoError(t, controller.RenameTargetID("old-prefix", "old-prefix-renamed"))

	loaded, err := ControllerLoad()
	requireNoError(t, err)
	session := loaded.State.Sessions.Index(sessionID)
	if session.LastProfile != "codex-renamed" {
		t.Fatalf("last profile = %q", session.LastProfile)
	}
	if session.TargetTemplateID != "podman-renamed" {
		t.Fatalf("target template = %q", session.TargetTemplateID)
	}
	if _, found := loaded.Config.Profiles["codex-renamed"]; !found {
		t.Fatal("the renamed profile is missing")
	}
	if _, found := loaded.Config.Targets["podman-renamed"]; !found {
		t.Fatal("the renamed target is missing")
	}
	if renamed, ok := loaded.Config.Targets["old-prefix-renamed"].(core.TargetTemplateSshBare); !ok || renamed.WorkspacePrefix != "./" {
		t.Fatalf("the renamed SSH target = %+v", loaded.Config.Targets["old-prefix-renamed"])
	}
	if _, enabled := loaded.Config.EnabledTarget("podman-renamed"); enabled {
		t.Fatal("the renamed target is enabled")
	}
	if _, err := os.Stat(configRenameJournalPath()); err == nil {
		t.Fatal("the rename journal is still there")
	}
}

const builtInTargetRenameRecoveryChild = "MJ_TEST_BUILT_IN_TARGET_RENAME_RECOVERY_CHILD"

// Hard-won: f161f18e76a0: recovering a rename of built-in localhost refused to start the daemon.
func TestRenameRecoveryFinishesAfterABuiltInTargetWasRenamedAway(t *testing.T) {
	if !inRegistrationChild(t, builtInTargetRenameRecoveryChild) {
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	// The crash landed after the config replacement: the file already holds
	// the new id and no longer holds `localhost`, which the standard local
	// targets would otherwise supply again.
	config := registrationConfig()
	config.Targets["local-renamed"] = core.TargetTemplateLocalBare{}
	requireNoError(t, config.Save())
	requireNoError(t, writeConfigRenameJournal(&configRenameJournal{
		Kind:  configRenameKindTarget,
		OldID: "localhost",
		NewID: "local-renamed",
	}))

	recovered, err := ControllerRecoverConfigIDRename()
	requireNoError(t, err)
	if !recovered {
		t.Fatal("the rename was not recovered")
	}

	loaded, err := core.ConfigLoad()
	requireNoError(t, err)
	if got, found := loaded.Targets["local-renamed"]; !found || !reflect.DeepEqual(got, core.TargetTemplate(core.TargetTemplateLocalBare{})) {
		t.Fatalf("local-renamed = %#v", got)
	}
	if _, err := os.Stat(configRenameJournalPath()); err == nil {
		t.Fatal("the rename journal is still there")
	}
}

const unpersistableSessionChild = "MJ_TEST_UNPERSISTABLE_SESSION_CHILD"

// Hard-won: 91163d55803f: a failed session write left an unpersisted phantom in the live controller.
func TestASessionTheDatabaseRejectsIsNeverLeftInMemory(t *testing.T) {
	if !inRegistrationChild(t, unpersistableSessionChild) {
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	controller := launchController(t, registrationConfig())
	// The store has to be healthy enough to open before it can reject a
	// write: this test is about a write the database refuses, not about a
	// store that cannot be opened at all, which now fails earlier and
	// louder when the writer is installed. The first registration builds
	// the schema the second one then loses.
	if _, err := controller.RegisterSessionWithResources("codex", "project", "podman", "first", launchOptions(nil)); err != nil {
		t.Fatalf("a healthy store registers a session: %v", err)
	}
	execDatabase(t, "DROP TABLE sessions")

	_, err := controller.RegisterSessionWithResources("codex", "project", "podman", "unpersistable", launchOptions(nil))
	if err == nil {
		t.Fatal("a store that rejects the write cannot register a session")
	}
	if !strings.Contains(err.Error(), "sessions") {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := controller.State.Sessions.Len(); got != 1 {
		t.Fatalf("a session the database never accepted stayed in controller memory (%d sessions)", got)
	}
	for _, session := range controller.State.Sessions.All() {
		if session.Title == "unpersistable" {
			t.Fatal("the rejected session is the one that stayed")
		}
	}
}

// Launch finding J-24: Container settings accepted a mount whose host
// directory did not exist, and Docker then created it, owned by root, when
// the container was recreated. A new attached directory is checked where the
// container will read it when the settings are saved, and the refusal names
// the path.
// Hard-won: 768b3599aa7d: Docker created a missing bind source as a root-owned host directory.
func TestContainerSettingsRefuseANewMountWhoseSourceDoesNotExist(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_CONTAINER_MOUNT_SOURCE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	controller := launchController(t, registrationConfig())
	id := register(t, controller, "mounts", launchOptions(nil))
	mount := func(source string) core.AdditionalMount {
		return core.AdditionalMount{Source: source, Destination: "/mnt/extra", Access: core.MountAccessRo}
	}
	scratch := t.TempDir()
	missing := filepath.Join(scratch, "nonexistent-r3")

	err := controller.UpdateSessionContainerSettings(id, nil, []core.AdditionalMount{mount(missing)}, nil, core.ProcessExecutor{})
	requireErrorContains(t, err, missing)
	if got := controller.State.Sessions.Index(id).AdditionalMounts; len(got) != 0 {
		t.Fatalf("mounts = %v", got)
	}
	state, err := store.LoadState()
	requireNoError(t, err)
	if got := state.Sessions.Index(id).AdditionalMounts; len(got) != 0 {
		t.Fatalf("stored mounts = %v", got)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("the check must not create the directory")
	}

	present := filepath.Join(scratch, "present")
	requireNoError(t, os.Mkdir(present, 0o777))
	requireNoError(t, controller.UpdateSessionContainerSettings(id, nil, []core.AdditionalMount{mount(present)}, nil, core.ProcessExecutor{}))
	// A directory already attached is not checked again, so a size change
	// still saves after it has gone away; the check is for what is added.
	requireNoError(t, os.Remove(present))
	requireNoError(t, controller.UpdateSessionContainerSettings(
		id,
		core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30},
		[]core.AdditionalMount{mount(present)},
		nil,
		core.ProcessExecutor{},
	))
}

func TestRegistrationRemembersLaunchSizeButSessionOverridesDoNotReplaceIt(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_CONTAINER_SIZE_HISTORY_CHILD") {
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	controller := launchController(t, registrationConfig())
	options := launchOptions(nil)
	options.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 12, MemoryBytes: 48 * 1024 * 1024 * 1024}
	// Provisioning uses the same allocation registration remembers for the host.
	id := register(t, controller, "sized", options)
	record := controller.State.Sessions.Index(id)
	backend, err := backendTarget(controller.Config.Targets["podman"], record.ResourceAllocation, containerOverridesForSession(record))
	requireNoError(t, err)
	if backend.Kind != core.TargetsTargetTemplateLocalPodman {
		t.Fatal("a podman target")
	}
	if !slices.Contains(backend.Container.ExtraRunArgs, "--cpus=12") {
		t.Fatalf("run args = %v", backend.Container.ExtraRunArgs)
	}
	if !slices.Contains(backend.Container.ExtraRunArgs, "--memory="+"51539607552") {
		t.Fatalf("run args = %v", backend.Container.ExtraRunArgs)
	}
	expected := core.HostContainerSize{Cpus: 12, MemoryBytes: 48 * 1024 * 1024 * 1024}
	if got, found := controller.State.ContainerSizes.Get("local"); !found || got != expected {
		t.Fatalf("container size = %+v, %v", got, found)
	}
	state, err := store.LoadState()
	requireNoError(t, err)
	if got, found := state.ContainerSizes.Get("local"); !found || got != expected {
		t.Fatalf("stored container size = %+v, %v", got, found)
	}

	requireNoError(t, controller.UpdateSessionContainerSettings(
		id,
		core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30},
		nil,
		nil,
		core.ProcessExecutor{},
	))
	state, err = store.LoadState()
	requireNoError(t, err)
	if got, found := state.ContainerSizes.Get("local"); !found || got != expected {
		t.Fatalf("stored container size = %+v, %v", got, found)
	}
}

// Hard-won: 91163d55803f: a failed mount-history write incorrectly failed an otherwise persisted session.
func TestAFailedMountHistoryWriteDoesNotFailTheRegisteredSession(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_MOUNT_HISTORY_FAILURE_CHILD") {
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	controller := launchController(t, registrationConfig())
	// The first registration builds the schema this test then breaks.
	if _, err := controller.RegisterSessionWithResources("codex", "project", "podman", "first", launchOptions(nil)); err != nil {
		t.Fatalf("a healthy store registers a session: %v", err)
	}
	execDatabase(t, "DROP TABLE mount_history")

	id, err := controller.RegisterSessionWithResources("codex", "project", "podman", "attached", launchOptions([]core.AdditionalMount{{
		Source:      "/host/models",
		Destination: "/mnt/models",
		Access:      core.MountAccessCow,
	}}))
	if err != nil {
		t.Fatalf("a suggestion list that cannot be written must not fail a registration: %v", err)
	}

	if got := countSessionRows(t, id); got != 1 {
		t.Fatalf("the registered session was not committed (%d rows)", got)
	}
	if !controller.State.MountHistory.IsEmpty() {
		t.Fatal("controller memory remembered mount sources the database never stored")
	}
}

func TestControllerStoreLockExcludesASecondProcessOwner(t *testing.T) {
	directory := t.TempDir()
	first, err := controllerStoreGuardAcquireAt(directory)
	requireNoError(t, err)
	runControllerLockProbe(t, directory, true)
	requireNoError(t, first.Release())
	runControllerLockProbe(t, directory, false)
}

func TestControllerLockIsFreeDoesNotCreateOrValidateIdentity(t *testing.T) {
	directory := t.TempDir()
	root := filepath.Join(directory, "absent")
	free, err := controllerStoreGuardLockIsFreeAt(root)
	requireNoError(t, err)
	if !free {
		t.Fatal("an absent store is not free")
	}
	if _, err := os.Stat(root); err == nil {
		t.Fatal("probing created the directory")
	}

	requireNoError(t, os.Mkdir(root, 0o777))
	layout := core.DataLayoutAt(root)
	requireNoError(t, os.WriteFile(layout.InstanceIdentity(), []byte("invalid identity"), 0o666))
	file, err := os.Create(layout.ControllerLock())
	requireNoError(t, err)
	defer file.Close()
	free, err = controllerStoreGuardLockIsFreeAt(root)
	requireNoError(t, err)
	if !free {
		t.Fatal("an unlocked store is not free")
	}
	locked, err := core.TryLockFile(file, false)
	requireNoError(t, err)
	if !locked {
		t.Fatal("the test could not take the lock")
	}
	lock := core.NewFileLock(file)
	free, err = controllerStoreGuardLockIsFreeAt(root)
	requireNoError(t, err)
	if free {
		t.Fatal("a held store is free")
	}
	requireNoError(t, lock.Release())
	free, err = controllerStoreGuardLockIsFreeAt(root)
	requireNoError(t, err)
	if !free {
		t.Fatal("a released store is not free")
	}
	content, err := os.ReadFile(layout.InstanceIdentity())
	requireNoError(t, err)
	if string(content) != "invalid identity" {
		t.Fatalf("identity = %q", content)
	}
}

// A corrupt or unreadable ownership identity must stop the controller from
// starting. Replacing it would orphan every worker stamped with the old value.
func TestControllerStoreGuardFailsClosedOnACorruptInstanceIdentity(t *testing.T) {
	directory := t.TempDir()
	identity := core.DataLayoutAt(directory).InstanceIdentity()
	for _, corrupt := range [][]byte{[]byte("../escape"), {}, []byte("two words"), {0xff, 0xfe}} {
		requireNoError(t, os.WriteFile(identity, corrupt, 0o666))
		guard, err := controllerStoreGuardAcquireAt(directory)
		if err == nil {
			guard.Drop()
			t.Fatalf("a corrupt identity %q must fail the acquisition", corrupt)
		}
		if !strings.Contains(err.Error(), identity) {
			t.Fatalf("the error must name the file: %v", err)
		}
		content, readErr := os.ReadFile(identity)
		requireNoError(t, readErr)
		if string(content) != string(corrupt) {
			t.Fatalf("identity = %q, want it left untouched as %q", content, corrupt)
		}
	}
	// A directory where the file belongs is unreadable, not absent.
	requireNoError(t, os.Remove(identity))
	requireNoError(t, os.Mkdir(identity, 0o777))
	guard, err := controllerStoreGuardAcquireAt(directory)
	if err == nil {
		guard.Drop()
		t.Fatal("a directory in place of the identity was accepted")
	}
	requireErrorContains(t, err, "instance-identity")
}

// The data store holds every session record; it must not be traversable by
// other local users (#1409).
func TestANewControllerDataDirectoryIsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions")
	}
	parent := t.TempDir()
	directory := filepath.Join(parent, "store")
	guard, err := controllerStoreGuardAcquireAt(directory)
	requireNoError(t, err)
	defer guard.Drop()
	info, err := os.Stat(directory)
	requireNoError(t, err)
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Fatalf("mode = %o", mode)
	}
}

func runControllerLockProbe(t *testing.T, directory string, expectLocked bool) {
	t.Helper()
	expected := "available"
	if expectLocked {
		expected = "locked"
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::tests", "TestControllerStoreLockSubprocessProbe")).
		Env("MJ_CONTROLLER_LOCK_PROBE", directory).
		Env("MJ_CONTROLLER_LOCK_EXPECTED", expected))
}

func TestControllerStoreLockSubprocessProbe(t *testing.T) {
	directory, ok := os.LookupEnv("MJ_CONTROLLER_LOCK_PROBE")
	if !ok {
		return
	}
	expected := os.Getenv("MJ_CONTROLLER_LOCK_EXPECTED")
	guard, err := controllerStoreGuardAcquireAt(directory)
	switch expected {
	case "locked":
		if err == nil {
			guard.Drop()
			t.Fatal("a second process acquired the controller store")
		}
		if !strings.Contains(err.Error(), "another Mjolnir controller") {
			t.Fatal(err)
		}
	case "available":
		if err != nil {
			t.Fatalf("released controller store stayed locked: %v", err)
		}
		guard.Drop()
	default:
		t.Fatalf("unexpected lock probe expectation %q", expected)
	}
}

// execDatabase runs a statement against the isolated child's store, as the
// Rust tests do with a second rusqlite connection.
func execDatabase(t *testing.T, statement string) {
	t.Helper()
	connection, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer connection.Close()
	if _, err := connection.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

// countSessionRows is `SELECT count(*) FROM sessions WHERE session_id = ?1`.
func countSessionRows(t *testing.T, sessionID string) int {
	t.Helper()
	connection, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer connection.Close()
	var count int
	requireNoError(t, connection.QueryRow("SELECT count(*) FROM sessions WHERE session_id = ?1", sessionID).Scan(&count))
	return count
}

func TestPersistProjectSourcesCredentialNotice(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PROJECT_NOTICE") {
		return
	}
	installIsolatedWriter(t)
	sources := []string{"https://user:secret@github.com/org/repo.git", "https://u2:s2@github.com/org/other.git"}
	for range 2 {
		created, err := PersistProjectSources(sources, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(created.Notices) != 1 || created.Notices[0].English() != core.GitURLCredentialsRemoved().English() {
			t.Fatal("expected one credential removal notice")
		}
		config, err := core.ConfigLoad()
		if err != nil {
			t.Fatal(err)
		}
		repos := config.Bundles[created.BundleID].Repositories
		if len(repos) != 2 {
			t.Fatal("expected both repositories")
		}
		for i, want := range []string{"https://github.com/org/repo.git", "https://github.com/org/other.git"} {
			if repos[i].Github == nil || *repos[i].Github != want {
				t.Errorf("repository %d did not store the sanitized URL", i)
			}
		}
	}
}

func TestRegistrationPersistsAdmittedMachineThroughProvisioningValidation(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_REGISTRATION_MACHINE") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	template := core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: containerTarget("image", core.ImagePullPolicyAuto)}
	config.Targets["remote"] = template
	c := launchController(t, config)
	options := launchOptions(nil)
	options.MachineFingerprint = "first-machine"
	id, err := c.RegisterSessionWithResources("codex", "project", "remote", "saved", options)
	requireNoError(t, err)
	session, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	if session == nil || session.TargetRuntime == nil || session.TargetRuntime.MachineFingerprint != options.MachineFingerprint {
		t.Fatal("registration lost the admitted machine")
	}
	runtime, err := validatedProvisioningTargetRuntime(&c.Config, session, template)
	requireNoError(t, err)
	if runtime.MachineFingerprint != options.MachineFingerprint {
		t.Fatal("provisioning lost the admitted machine")
	}
	template.SSH.Host = "other"
	if _, err := validatedProvisioningTargetRuntime(&c.Config, session, template); err == nil {
		t.Fatal("provisioning accepted a changed SSH destination")
	}
}
