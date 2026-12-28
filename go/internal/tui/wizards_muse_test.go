package tui

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/client"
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
		dashboard := museAutoReview(t, "pair", nil)
		wizard := newWizard(dashboard)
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
		dashboard.ApplyRemoteSessionPreflight(dashboard.SessionPreflightGeneration(), wzRemoteHel(), nil, nil)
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
			dashboard.ApplyRemoteSessionPreflight(generation, nil, nil, wzPtr("remote unavailable"))
			wzContains(t, museReviewText(dashboard), "Retry")
		} else {
			dashboard.ApplyRemoteSessionPreflight(generation, wzRemoteHel(), nil, nil)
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

func museAutoReview(t *testing.T, bundle string, mounts []core.AdditionalMount) *DashboardState {
	t.Helper()
	// Profile and Target both pick ACP before the project is chosen.
	dashboard := museReviewDashboard(t, "muse-1", "podman", bundle, mounts)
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
	wizard.bundle = bundle
	museAdvance(t, dashboard)
	return dashboard
}

func TestMuseAutoReviewMountChanges(t *testing.T) {
	draw := func(t *testing.T, d *DashboardState, mounted bool) uint64 {
		t.Helper()
		a, _ := d.TakePrerequisiteCheck()
		pick, ok := a.(DashboardActionSelectProviderProfile)
		if !ok || pick.Request.HasAdditionalMounts != mounted || pick.Request.BundleID != "hel" || pick.Request.ProfileID == nil || *pick.Request.ProfileID != "muse-1" {
			t.Fatalf("expected mounted=%v draw, got %#v", mounted, a)
		}
		if _, again := d.TakePrerequisiteCheck(); again {
			t.Fatal("duplicate draw")
		}
		return pick.Generation
	}
	refuse := func(t *testing.T, d *DashboardState) {
		t.Helper()
		d.ApplyProviderProfileSelection(draw(t, d, true), "", errors.New("no matching account"))
		if _, again := d.TakePrerequisiteCheck(); again {
			t.Fatal("unexpected retry")
		}
		view := museReviewText(d)
		wzContains(t, view, "no matching account")
		wzContains(t, view, "Retry")
	}
	remove := func(t *testing.T, d *DashboardState) {
		t.Helper()
		w := newWizard(d)
		w.form.Focus(WizardControlReviewAttachments)
		readyKey(d, key(tea.KeyDelete))
		if len(w.mounts.mounts) != 0 {
			t.Fatal("Delete kept the attachment")
		}
		view := museReviewText(d)
		wzNotContains(t, view, "no matching account")
		wzNotContains(t, view, "Retry")
	}
	add := func(t *testing.T, d *DashboardState) {
		t.Helper()
		w := newWizard(d)
		w.form.Focus(WizardControlAdd)
		readyKey(d, key(tea.KeyEnter))
		setWizardMountHistory(d, "/opt/cache")
		w.form.Focus(WizardControlMountHistory)
		if !isValidateMountSource(readyKey(d, key(tea.KeyEnter))) {
			t.Fatal("expected mount validation")
		}
		d.ApplyMountSourceValidation("/opt/cache", nil, nil)
	}
	t.Run("return to confirmed workspace", func(t *testing.T) {
		d := museAutoReview(t, "hel", nil)
		configuration := *d.config.Get()
		configuration.Profiles = maps.Clone(configuration.Profiles)
		delete(configuration.Profiles, "muse-native-1")
		d.SetConfig(configuration)
		d.ApplyProviderProfileSelection(draw(t, d, false), "muse-1", nil)
		add(t, d)
		refuse(t, d)
		remove(t, d)
		if a, ok := d.TakePrerequisiteCheck(); !ok || newWizard(d).SelectionPending() {
			t.Fatalf("expected ordinary check, got %#v", a)
		}
		d.ApplyRemoteSessionPreflight(d.SessionPreflightGeneration(), wzRemoteHel(), nil, nil)
		w := newWizard(d)
		if w.profile.ID != "muse-1" || !w.reviewSubmitEnabled(d, nil) {
			t.Fatal("confirmed account unavailable")
		}
		add(t, d)
		draw(t, d, true)
		remove(t, d)
		if _, ok := d.TakePrerequisiteCheck(); !ok || w.SelectionPending() {
			t.Fatal("pending selection blocked confirmed account")
		}
		if notice, _ := d.Notice(); strings.Contains(notice, "Selecting profile") {
			t.Fatal("obsolete selection notice")
		}
	})
	t.Run("unconfirmed workspace", func(t *testing.T) {
		d := museAutoReview(t, "hel", museMounts())
		refuse(t, d)
		remove(t, d)
		draw(t, d, false)
	})
	t.Run("retry and reload", func(t *testing.T) {
		d := museAutoReview(t, "hel", museMounts())
		refuse(t, d)
		newWizard(d).form.Focus(WizardControlSubmit)
		readyKey(d, key(tea.KeyEnter))
		refuse(t, d)
		configuration := *d.config.Get()
		configuration.Bundles = maps.Clone(configuration.Bundles)
		delete(configuration.Bundles, "pair")
		d.SetConfig(configuration)
		draw(t, d, true)
	})
	t.Run("pending", func(t *testing.T) {
		d := museAutoReview(t, "hel", museMounts())
		late := draw(t, d, true)
		remove(t, d)
		draw(t, d, false)
		before := *newWizard(d)
		for _, err := range []error{nil, errors.New("late")} {
			d.ApplyProviderProfileSelection(late, "muse-native-1", err)
			if !before.equal(newWizard(d)) {
				t.Fatal("late reply changed draft")
			}
		}
	})
	t.Run("previous prerequisite failed", func(t *testing.T) {
		d := museAutoReview(t, "hel", museMounts())
		newWizard(d).remotePreflightError = wzPtr("mount validation failed")
		draw(t, d, true)
	})
}

func TestMoveMuseAutoReviewMountChanges(t *testing.T) {
	begin := func(t *testing.T, saved, fixed, native bool, target string) (*DashboardState, uint64) {
		t.Helper()
		session := runningSession()
		session.HarnessKind = core.HarnessKindMuse
		session.LastProfile = "muse-1"
		if saved {
			session.AdditionalMounts = museMounts()
		}
		if fixed {
			session.TargetTemplateID = target
		}
		d := dashboardWithSession(session)
		d.config.Mut().Targets["nitro"] = core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "nitro-host"}}
		profiles := d.config.Mut().Profiles
		profiles["muse-1"] = core.NewHarnessProfile(core.HarnessKindMuse, "/profiles/muse")
		if native {
			profiles["muse-native-1"] = core.NewHarnessProfile(core.HarnessKindMuseNative, "/profiles/muse-native")
		}
		if fixed {
			state := *d.state.Get()
			state.Subagents.Insert(session.ID, wzWorkerRelation(&session, "parent"))
			d.SetState(state)
		}
		d.FocusSessions()
		wzAction(t, d.beginMove(), DashboardActionNone{})
		w := resumeWizard(d)
		w.picker.profile = ProfileChoice{}
		w.picker.focusedProvider = newWizardProviderForProfile(d, "muse-1")
		if !fixed {
			wzAction(t, readyKey(d, key(tea.KeyEnter)), DashboardActionNone{})
			if w.step != WizardStepTarget {
				t.Fatalf("step %v", w.step)
			}
			d.selectWizardTarget(w, target)
		} else if w.step != WizardStepProfile {
			t.Fatalf("step %v", w.step)
		}
		action := readyKey(d, key(tea.KeyEnter))
		draw, ok := action.(DashboardActionSelectProviderProfile)
		if !ok || draw.Request.HasAdditionalMounts != saved {
			t.Fatalf("initial draw %#v step %v picker %+v", action, w.step, w.picker)
		}
		return d, draw.Generation
	}
	redraw := func(t *testing.T, d *DashboardState, mounted bool) uint64 {
		t.Helper()
		a, _ := d.TakePrerequisiteCheck()
		draw, ok := a.(DashboardActionSelectProviderProfile)
		w := resumeWizard(d)
		if !ok || draw.Request.HasAdditionalMounts != mounted || w.step != WizardStepReview || w.submitEnabled(d) {
			t.Fatalf("redraw %#v step %v", a, w.step)
		}
		if _, again := d.TakePrerequisiteCheck(); again {
			t.Fatal("duplicate draw")
		}
		return draw.Generation
	}
	t.Run("unrelated refusal stays on Target", func(t *testing.T) {
		d, g := begin(t, true, false, false, "podman")
		err := &client.HttpApiError{Status: 400, Message: "no matching account"}
		wzAction(t, d.ApplyProviderProfileSelection(g, "", err), DashboardActionNone{})
		if w := resumeWizard(d); w.step != WizardStepTarget || w.drawRefusal != nil {
			t.Errorf("step %v refusal %v", w.step, w.drawRefusal)
		}
		if notice, ok := d.notices.Current(); !ok || notice != err.Message {
			t.Errorf("notice %q", notice)
		}
	})
	code := core.WorkspaceLaunchRefusedCode
	refuse := func(t *testing.T, d *DashboardState, g uint64) {
		t.Helper()
		wzAction(t, d.ApplyProviderProfileSelection(g, "", &client.HttpApiError{Status: 400, Code: &code, Message: "blocked"}), DashboardActionNone{})
		w := resumeWizard(d)
		if w.step != WizardStepReview || w.preparing || !w.submitEnabled(d) {
			t.Fatalf("expected Retry on Review, step %v", w.step)
		}
		for range 2 {
			if a, again := d.TakePrerequisiteCheck(); again {
				t.Fatalf("automatic retry %#v", a)
			}
		}
		view := museReviewText(d)
		wzContains(t, view, "blocked")
		if strings.Contains(view, "HTTP 400") || strings.Contains(view, "Could not select profile") {
			t.Errorf("Move profile: %s", view)
		}
		wzContains(t, view, "Retry")
	}
	prepare := func(t *testing.T, d *DashboardState, g uint64, id string) DashboardActionMoveSession {
		t.Helper()
		a := d.ApplyProviderProfileSelection(g, id, nil)
		move, ok := a.(DashboardActionMoveSession)
		if !ok || move.PreparationRequestID == nil || *move.ProfileID != id || resumeWizard(d).step != WizardStepReview {
			t.Fatalf("prepare %s: %#v", id, a)
		}
		return move
	}
	t.Run("Target", func(t *testing.T) {
		d, g := begin(t, true, false, false, "podman")
		refuse(t, d, g)
		resumeWizard(d).form.Focus(WizardControlReviewAttachments)
		readyKey(d, key(tea.KeyDelete))
		prepare(t, d, redraw(t, d, false), "muse-1")
	})
	// A sub-agent moves only in place on its parent's target, and preparation
	// refuses any change to the directories of the environment it keeps. Its
	// failed draw stays on Profile and says why, and Review shows the saved
	// directories without offering to change them.
	for _, target := range []string{"podman", "nitro"} {
		t.Run("sub-agent draw refused on "+target, func(t *testing.T) {
			d, g := begin(t, true, true, false, target)
			wzAction(t, d.ApplyProviderProfileSelection(g, "", errors.New("no matching account")), DashboardActionNone{})
			if w := resumeWizard(d); w.step != WizardStepProfile || w.drawRefusal != nil {
				t.Fatalf("a failed draw must stay on Profile: step %v refusal %v", w.step, w.drawRefusal)
			}
			if notice, ok := d.notices.Current(); !ok || !strings.Contains(notice, "Could not select profile: no matching account") {
				t.Fatalf("notice %q %t", notice, ok)
			}
			if a, again := d.TakePrerequisiteCheck(); again {
				t.Fatalf("automatic retry %#v", a)
			}
		})
		t.Run("sub-agent Review keeps saved directories on "+target, func(t *testing.T) {
			d, g := begin(t, true, true, true, target)
			move := prepare(t, d, g, "muse-native-1")
			// The daemon keeps the directories of a Move that names none.
			if move.AdditionalMounts != nil {
				t.Fatalf("a sub-agent's Move names directories: %#v", *move.AdditionalMounts)
			}
			w := resumeWizard(d)
			view := museReviewText(d)
			wzContains(t, view, "/opt/cache → /mnt/cache")
			wzNotContains(t, view, "Add directory")
			if w.form.IsEnabled(WizardControlReviewAttachments) || w.form.IsEnabled(WizardControlAdd) {
				t.Fatalf("Review offers directory edits: list %t, add %t", w.form.IsEnabled(WizardControlReviewAttachments), w.form.IsEnabled(WizardControlAdd))
			}
			w.form.Focus(WizardControlReviewAttachments)
			readyKey(d, key(tea.KeyEnter))
			readyKey(d, key(tea.KeyDelete))
			if w.step != WizardStepReview || !slices.Equal(w.mounts.mounts, museMounts()) {
				t.Fatalf("Review changed the directories: step %v mounts %#v", w.step, w.mounts.mounts)
			}
		})
	}
	for _, native := range []bool{false, true} {
		name := "Retry"
		if native {
			name = "reload"
		}
		t.Run(name, func(t *testing.T) {
			d, g := begin(t, false, false, native, "podman")
			prepare(t, d, g, "muse-1")
			w := resumeWizard(d)
			addMoveReviewDirectory(t, d)
			g = redraw(t, d, true)
			if native {
				cfg := *d.config.Get()
				cfg.Targets = maps.Clone(cfg.Targets)
				cfg.Targets["extra"] = bareSshTarget()
				d.SetConfig(cfg)
				fresh := redraw(t, d, true)
				wzAction(t, d.ApplyProviderProfileSelection(g, "", errors.New("stale")), DashboardActionNone{})
				prepare(t, d, fresh, "muse-native-1")
			} else {
				refuse(t, d, g)
				w.form.Focus(WizardControlSubmit)
				retry, ok := readyKey(d, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile)
				if !ok || retry.Generation == g || !retry.Request.HasAdditionalMounts {
					t.Fatalf("retry %#v", retry)
				}
				refuse(t, d, retry.Generation)
				pressBack(t, d)
				if w.step != WizardStepTarget || w.drawRefusal != nil {
					t.Fatal("Back kept the refusal")
				}
			}
		})
	}
	// A Nitro sandbox cannot attach directories, but a Move there keeps the
	// session's saved ones, so Review removes them and never adds one.
	t.Run("Nitro keeps saved directories", func(t *testing.T) {
		d, g := begin(t, true, false, false, "nitro")
		refuse(t, d, g)
		w := resumeWizard(d)
		wzContains(t, museReviewText(d), "The session starts without these:")
		if !w.form.IsEnabled(WizardControlReviewAttachments) || w.form.IsEnabled(WizardControlAdd) {
			t.Fatalf("Review must remove saved directories and add none: list %t, add %t", w.form.IsEnabled(WizardControlReviewAttachments), w.form.IsEnabled(WizardControlAdd))
		}
		w.form.Focus(WizardControlReviewAttachments)
		readyKey(d, key(tea.KeyEnter))
		if w.step != WizardStepReview {
			t.Fatalf("Enter opened the directory editor: step %v", w.step)
		}
		readyKey(d, key(tea.KeyDelete))
		museReviewText(d)
		if focused, ok := w.form.Focused(); w.form.IsEnabled(WizardControlReviewAttachments) || !ok || !w.form.IsEnabled(focused) {
			t.Fatalf("empty list still offered or focus %v left on a control that is gone", focused)
		}
		move := prepare(t, d, redraw(t, d, false), "muse-1")
		if move.AdditionalMounts == nil || len(*move.AdditionalMounts) != 0 {
			t.Fatalf("Move must name no directories, got %#v", move.AdditionalMounts)
		}
	})
	t.Run("Nitro without saved directories", func(t *testing.T) {
		d, g := begin(t, false, false, false, "nitro")
		prepare(t, d, g, "muse-1")
		museReviewText(d)
		if w := resumeWizard(d); w.form.IsEnabled(WizardControlReviewAttachments) || w.form.IsEnabled(WizardControlAdd) {
			t.Fatalf("Review offers directory edits: list %t, add %t", w.form.IsEnabled(WizardControlReviewAttachments), w.form.IsEnabled(WizardControlAdd))
		}
	})
}
