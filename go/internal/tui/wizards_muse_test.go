package tui

import (
	"errors"
	"maps"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const (
	museProjectConflict = "so it cannot open a multi"
	museMountsConflict  = "so it cannot use attached directories"
)

// museReviewDashboard opens the new-session review for profileID and
// bundleID on targetID, with mounts in the draft. The configuration adds a
// Muse Code (ACP) and a Muse Code native profile, a two-repository project
// "pair", and a bare SSH target "machine" beside config()'s Podman target.
func museReviewDashboard(t *testing.T, profileID, targetID, bundleID string, mounts []core.AdditionalMount) *DashboardState {
	t.Helper()
	configuration := config()
	configuration.Profiles["muse-1"] = core.NewHarnessProfile(core.HarnessKindMuse, "/profiles/muse")
	configuration.Profiles["muse-native-1"] = core.NewHarnessProfile(core.HarnessKindMuseNative, "/profiles/muse-native")
	brokk := "BrokkAi/brokk"
	hel := configuration.Bundles["hel"]
	configuration.Bundles["pair"] = core.ProjectBundle{
		PrimaryRepo: "hel",
		Repositories: append(append([]core.ProjectRepository(nil), hel.Repositories...),
			core.ProjectRepository{ID: "brokk", Github: &brokk, Destination: "brokk"}),
	}
	configuration.Targets["machine"] = bareSshTarget()
	dashboard := wzNewDashboard(configuration, core.NewStateState())
	dashboard.quotaProviders.settle()
	openNewSessionWizard(dashboard)
	wizard := newWizard(dashboard)
	wizard.setProfileChoice(profileChoiceProfile(profileID))
	wizard.mounts.mounts = mounts
	dashboard.mode = ModeDashboard{}
	dashboard.advanceNewWizard(wizard)
	if wizard.step != WizardStepTarget {
		t.Fatalf("step %v, want Target", wizard.step)
	}
	wizard.target = targetID
	dashboard.mode = ModeDashboard{}
	dashboard.advanceNewWizard(wizard)
	if core.IsBareProjectTarget(configuration.Targets[targetID]) {
		// A bare target reviews a checked project directory.
		wizard.projectDirectory.SetValue("/srv/hel")
		dashboard.ApplyProjectDirectoryValidation("/srv/hel", nil)
	} else {
		wizard.bundle = bundleID
		dashboard.mode = ModeDashboard{}
		dashboard.advanceNewWizard(wizard)
	}
	if wizard.step != WizardStepReview {
		t.Fatalf("step %v, want Review", wizard.step)
	}
	return dashboard
}

func museReviewText(dashboard *DashboardState) string {
	terminal := newWizardsTerminal(220, 40)
	terminal.draw(dashboard)
	return strings.Join(terminal.lines(), "\n")
}

func museMounts() []core.AdditionalMount {
	return []core.AdditionalMount{{Source: "/opt/cache", Destination: "/mnt/cache", Access: core.MountAccessRo}}
}

// assertMuseBlocked checks that the review names each conflict, starts no
// prerequisite check (whose repair dialog would ask to change checkouts for a
// launch registration refuses), and does not launch on Create.
func assertMuseBlocked(t *testing.T, dashboard *DashboardState, conflicts ...string) {
	t.Helper()
	text := museReviewText(dashboard)
	for _, conflict := range conflicts {
		wzContains(t, text, conflict)
	}
	if check, ok := dashboard.TakePrerequisiteCheck(); ok {
		t.Fatalf("a launch registration refuses starts no check, got %s", wzDebug(check))
	}
	newWizard(dashboard).form.Focus(WizardControlSubmit)
	if action := readyKey(dashboard, key(tea.KeyEnter)); !wizardActionIsNone(action) {
		t.Fatalf("Create launched a refused draft: %s", wzDebug(action))
	}
	if newWizard(dashboard).step != WizardStepReview {
		t.Fatal("the review stays open")
	}
}

// assertMuseAllowed checks that the review names no conflict and goes on to
// its prerequisite check.
func assertMuseAllowed(t *testing.T, dashboard *DashboardState) {
	t.Helper()
	text := museReviewText(dashboard)
	wzNotContains(t, text, museProjectConflict)
	wzNotContains(t, text, museMountsConflict)
	if check, ok := dashboard.TakePrerequisiteCheck(); !ok || check == nil {
		t.Fatal("the review starts its prerequisite check")
	}
}

// Registration refuses Muse Code over ACP a second workspace root: a
// multi-repository project or an attached directory the launch sends
// (controller.go). The review says so before Create, as the web form does.
func TestNewSessionReviewRefusesMuseCodeACPASecondWorkspaceRoot(t *testing.T) {
	t.Run("multi-repository project", func(t *testing.T) {
		assertMuseBlocked(t, museReviewDashboard(t, "muse-1", "podman", "pair", nil), museProjectConflict)
	})
	t.Run("attached directory", func(t *testing.T) {
		assertMuseBlocked(t, museReviewDashboard(t, "muse-1", "podman", "hel", museMounts()), museMountsConflict)
	})
	t.Run("both", func(t *testing.T) {
		assertMuseBlocked(t, museReviewDashboard(t, "muse-1", "podman", "pair", museMounts()),
			museProjectConflict, museMountsConflict)
	})
	t.Run("single repository without attached directories", func(t *testing.T) {
		assertMuseAllowed(t, museReviewDashboard(t, "muse-1", "podman", "hel", nil))
	})
	t.Run("Muse Code native", func(t *testing.T) {
		assertMuseAllowed(t, museReviewDashboard(t, "muse-native-1", "podman", "pair", museMounts()))
	})
	t.Run("Auto provider drawing Muse Code", func(t *testing.T) {
		// Profile and Target both pick ACP before the project is chosen.
		dashboard := museReviewDashboard(t, "muse-1", "podman", "pair", nil)
		museBack(t, dashboard, WizardStepProfile)
		wizard := newWizard(dashboard)
		wizard.focusedProvider = newWizardProviderForProfile(dashboard, "muse-1")
		wizard.bundle = "hel"
		for range 2 {
			dashboard.mode = ModeDashboard{}
			draw, ok := dashboard.advanceNewWizard(wizard).(DashboardActionSelectProviderProfile)
			if !ok {
				t.Fatalf("step %v: the provider is drawn before the next step", wizard.step)
			}
			dashboard.ApplyProviderProfileSelection(draw.Generation, "muse-1", nil)
		}
		wizard.bundle = "pair"
		museAdvance(t, dashboard)
		draw := func(mounts bool) uint64 {
			action, _ := dashboard.TakePrerequisiteCheck()
			check, ok := action.(DashboardActionSelectProviderProfile)
			if !ok || check.Request.BundleID != "pair" || check.Request.HasAdditionalMounts != mounts || check.Request.ProfileID == nil || *check.Request.ProfileID != "muse-1" {
				t.Fatalf("want workspace redraw, got %#v", action)
			}
			return check.Generation
		}
		dashboard.ApplyProviderProfileSelection(draw(false), "", errors.New("offline"))
		if _, ok := dashboard.TakePrerequisiteCheck(); ok {
			t.Fatal("retried without input")
		}
		wzContains(t, museReviewText(dashboard), "Retry")
		dashboard.preflightCreateSessionAction(wizard)
		wizard.mounts.mounts = museMounts()
		late := draw(true)
		wizard.mounts.mounts = nil
		dashboard.ApplyProviderProfileSelection(late, "muse-native-1", nil)
		if wizard.profile.ID != "muse-1" {
			t.Fatal("accepted stale reply")
		}
		wizard.mounts.mounts = museMounts()
		dashboard.ApplyProviderProfileSelection(draw(true), "muse-native-1", nil)
		assertMuseAllowed(t, dashboard)
		// The same project ID can now describe different repositories.
		configuration := *dashboard.config.Get()
		configuration.Bundles = maps.Clone(configuration.Bundles)
		configuration.Bundles["pair"] = configuration.Bundles["hel"]
		dashboard.SetConfig(configuration)
		action, _ := dashboard.TakePrerequisiteCheck()
		recheck, ok := action.(DashboardActionSelectProviderProfile)
		if !ok || recheck.Request.ProfileID == nil || *recheck.Request.ProfileID != "muse-native-1" {
			t.Fatalf("reload should recheck the native account, got %#v", action)
		}
		dashboard.ApplyProviderProfileSelection(recheck.Generation, "muse-native-1", nil)
		assertMuseAllowed(t, dashboard)
		dashboard.ApplyRemoteSessionPreflight(dashboard.SessionPreflightGeneration(), wzRemoteHel(), nil)
		create := dashboard.preflightCreateSessionAction(wizard).(DashboardActionCreateSession)
		if create.ProfileID != "muse-native-1" || len(create.AdditionalMounts) != 1 {
			t.Fatalf("wrong launch %#v", create)
		}
	})
	t.Run("bare target", func(t *testing.T) {
		// A bare target opens one directory and sends no attached directories.
		dashboard := museReviewDashboard(t, "muse-1", "machine", "", museMounts())
		assertMuseAllowed(t, dashboard)
		museBack(t, dashboard, WizardStepProfile)
		wizard := newWizard(dashboard)
		wizard.focusedProvider = newWizardProviderForProfile(dashboard, "muse-1")
		dashboard.mode = ModeDashboard{}
		draw := dashboard.advanceNewWizard(wizard).(DashboardActionSelectProviderProfile)
		dashboard.ApplyProviderProfileSelection(draw.Generation, "muse-1", nil)
		wizard.bundle = "pair"
		dashboard.mode = ModeDashboard{}
		draw = dashboard.advanceNewWizard(wizard).(DashboardActionSelectProviderProfile)
		if draw.Request.BundleID != "" || draw.Request.HasAdditionalMounts {
			t.Fatalf("bare draw sent workspace: %#v", draw.Request)
		}
	})
}

// museBack presses Back on the review until the wizard shows step.
func museBack(t *testing.T, dashboard *DashboardState, step WizardStep) {
	t.Helper()
	wizard := newWizard(dashboard)
	for wizard.step != step {
		wizard.form.Focus(WizardControlBack)
		readyKey(dashboard, key(tea.KeyEnter))
		if wizard.step == WizardStepProfile && step != WizardStepProfile {
			t.Fatalf("no step %v before the profile step", step)
		}
	}
}

// museAdvance presses Next until the review.
func museAdvance(t *testing.T, dashboard *DashboardState) {
	t.Helper()
	wizard := newWizard(dashboard)
	for range 3 {
		if wizard.step == WizardStepReview {
			return
		}
		dashboard.mode = ModeDashboard{}
		dashboard.advanceNewWizard(wizard)
	}
	if wizard.step != WizardStepReview {
		t.Fatalf("step %v, want Review", wizard.step)
	}
}

// museChooseProfile goes back to the profile step, chooses profileID and
// returns to the review.
func museChooseProfile(t *testing.T, dashboard *DashboardState, profileID string) {
	t.Helper()
	museBack(t, dashboard, WizardStepProfile)
	newWizard(dashboard).setProfileChoice(profileChoiceProfile(profileID))
	museAdvance(t, dashboard)
}

// Changing the profile, the project or the attached directories clears the
// conflict without clearing any other choice, and changing back brings it
// back.
func TestNewSessionMuseCodeConflictKeepsTheChoices(t *testing.T) {
	dashboard := museReviewDashboard(t, "muse-1", "podman", "pair", museMounts())
	assertMuseBlocked(t, dashboard, museProjectConflict, museMountsConflict)
	wizard := newWizard(dashboard)

	// Another profile: the project and directories stay.
	museChooseProfile(t, dashboard, "muse-native-1")
	if wizard.bundle != "pair" || len(wizard.mounts.mounts) != 1 {
		t.Fatalf("bundle %q, mounts %v: the choices stay", wizard.bundle, wizard.mounts.mounts)
	}
	assertMuseAllowed(t, dashboard)

	// Back to Muse Code over ACP: the conflict returns.
	museChooseProfile(t, dashboard, "muse-1")
	assertMuseBlocked(t, dashboard, museProjectConflict, museMountsConflict)

	// A single-repository project leaves only the directories.
	museBack(t, dashboard, WizardStepBundle)
	wizard.bundle = "hel"
	museAdvance(t, dashboard)
	assertMuseBlocked(t, dashboard, museMountsConflict)
	wzNotContains(t, museReviewText(dashboard), museProjectConflict)

	// Removing the directory on the review clears the conflict and starts the
	// check there.
	wizard.mounts.mounts = nil
	assertMuseAllowed(t, dashboard)
	if wizard.bundle != "hel" || wizard.profile.ID != "muse-1" {
		t.Fatalf("bundle %q, profile %q: the choices stay", wizard.bundle, wizard.profile.ID)
	}
}

// A conflict that appears after the check finished, here through a
// configuration change that gives the project a second repository, still
// blocks Create, and Create is not offered as Retry of a failed check.
func TestNewSessionMuseCodeConflictAfterTheCheckBlocksCreate(t *testing.T) {
	for _, failed := range []bool{false, true} {
		dashboard := museReviewDashboard(t, "muse-1", "podman", "hel", nil)
		wizard := newWizard(dashboard)
		assertMuseAllowed(t, dashboard)
		generation := dashboard.SessionPreflightGeneration()
		if failed {
			dashboard.ApplyRemoteSessionPreflight(generation, nil, errors.New("remote unavailable"))
			wzContains(t, museReviewText(dashboard), "Retry")
		} else {
			dashboard.ApplyRemoteSessionPreflight(generation, wzRemoteHel(), nil)
		}

		configuration := *dashboard.config.Get()
		configuration.Bundles = maps.Clone(configuration.Bundles)
		configuration.Bundles["hel"] = configuration.Bundles["pair"]
		dashboard.SetConfig(configuration)
		if wizard.step != WizardStepReview || wizard.bundle != "hel" {
			t.Fatalf("step %v, bundle %q: the review stays on its project", wizard.step, wizard.bundle)
		}
		wzNotContains(t, museReviewText(dashboard), "Retry")
		assertMuseBlocked(t, dashboard, museProjectConflict)
		dashboard.mode = ModeDashboard{}
		if action := dashboard.preflightCreateSessionAction(wizard); !wizardActionIsNone(action) {
			t.Fatalf("failed=%t: submitted a refused draft: %s", failed, wzDebug(action))
		}
	}
}
