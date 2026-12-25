package tui

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func coveredCandidates() client.ResumeCandidates {
	session, cfg := stoppedSession(), config()
	return client.ResumeCandidates{Candidates: []client.ResumeCandidate{client.ResumeCandidateOf(&session, &cfg)}}
}

// openedSessions is the Sessions dialog waiting for its stopped sessions and
// the scan of its one profile.
func openedSessions(t *testing.T) *DashboardState {
	t.Helper()
	dashboard := resumeNewDashboard(config(), resumeStateWith(nil))
	dashboard.ShowResumeDialog(2, []ImportProfileOption{resumeCodexProfile(nil)})
	request, _ := dashboard.ResumeSearchRequestID()
	dashboard.ApplyWikiSearch(request, client.WikiSearchPage{Status: client.WikiStatus{State: client.WikiIndexStateReady}})
	return dashboard
}

// coveredAnswer is a background result and the screen that waits for it.
type coveredAnswer struct {
	open   func(*testing.T) *DashboardState
	answer func(*DashboardState)
}

// dialogAnswers are the results that dialogs other than the session wizards
// wait for.
func dialogAnswers() map[string]coveredAnswer {
	failed := errors.New("offline")
	settings := func(t *testing.T) *DashboardState {
		dashboard := dashboardWithSession(runningSession())
		dashboard.BeginSetup()
		return dashboard
	}
	saving := func(t *testing.T) *DashboardState {
		dashboard := settings(t)
		setupDialog(t, dashboard).saving = true
		return dashboard
	}
	underSetup := func(d *DashboardState, run func(uint64)) {
		var generation uint64
		d.underConfirmations(func() { generation = d.mode.(ModeSetup).generation })
		run(generation)
	}
	web := func(*testing.T) *DashboardState {
		dashboard := dashboardWithSession(runningSession())
		dashboard.OpenWebDialog()
		return dashboard
	}
	var request uint64
	suspending := func(t *testing.T) *DashboardState {
		dashboard := dashboardWithSession(runningSession())
		dashboard.FocusSessions()
		request = suspendPreflightRequest(t, dashboard.DispatchCommand(CommandIdSuspendSession), "session-1")
		return dashboard
	}
	var listing *DashboardActionListKeep
	identity := func(*testing.T) *DashboardState {
		dashboard := dashboardWithSession(runningSession())
		dialog := newGitIdentityDialog(GitIdentityResumeBeginNew{}, nil, nil)
		dialog.saving = true
		dashboard.mode = ModeGitIdentity{&dialog}
		return dashboard
	}
	container := func(t *testing.T) *DashboardState {
		dashboard, _ := savingContainerEditor(t)
		return dashboard
	}
	recreate := core.ContainerUpgradePreview{SessionID: "session-1", Available: true, Settings: &core.ContainerSettingsChange{}}
	return map[string]coveredAnswer{
		"container settings: saved":       {container, func(d *DashboardState) { d.ContainerSettingsSaved(1) }},
		"container settings: save failed": {container, func(d *DashboardState) { d.ContainerSettingsFailed(1, failed) }},
		"container settings: recreate":    {container, func(d *DashboardState) { d.ContainerSettingsNeedRecreation(1, recreate) }},
		"sessions: stopped sessions": {func(t *testing.T) *DashboardState {
			dashboard := openedSessions(t)
			resumeSwitchToHel(t, dashboard)
			return dashboard
		}, func(d *DashboardState) { d.ApplyResumeCandidates(2, coveredCandidates(), nil) }},
		"sessions: stopped sessions failed": {func(t *testing.T) *DashboardState {
			dashboard := openedSessions(t)
			resumeSwitchToHel(t, dashboard)
			return dashboard
		}, func(d *DashboardState) { d.ApplyResumeCandidates(2, client.ResumeCandidates{}, failed) }},
		"sessions: profile scan": {func(t *testing.T) *DashboardState {
			dashboard := openedSessions(t)
			dashboard.ApplyResumeCandidates(2, client.ResumeCandidates{}, nil)
			resumeSwitchToImport(t, dashboard)
			return dashboard
		}, func(d *DashboardState) {
			d.ApplyResumeProfiles(2, []ImportProfileOption{resumeCodexProfile([]ImportSessionOption{resumeNative("free", "Importable", resumeNewerThanTheCheckpoint)})})
		}},
		"sessions: history search": {func(t *testing.T) *DashboardState {
			dashboard := openedSessions(t)
			dashboard.ApplyResumeCandidates(2, client.ResumeCandidates{}, nil)
			return dashboard
		}, func(d *DashboardState) {
			d.ApplyWikiSearchResult(d.wikiSearchGeneration, client.WikiSearchPage{}, failed)
		}},
		"sessions: record to resume": {func(t *testing.T) *DashboardState {
			dashboard := openedSessions(t)
			dashboard.ApplyResumeCandidates(2, coveredCandidates(), nil)
			resumeSwitchToHel(t, dashboard)
			opening := "session-1"
			dashboard.mode.(ModeResumeDialog).opening = &opening
			return dashboard
		}, func(d *DashboardState) {
			d.ApplyResumeRecord("session-1", &client.SessionRecordWithVerdict{
				Record: stoppedSession(), Verdict: wiretypes.SessionVerdict{Resume: wiretypes.SessionOfferReady},
			}, nil)
		}},
		"target test": {func(*testing.T) *DashboardState {
			dashboard := dashboardWithSession(runningSession())
			dashboard.beginTargetActions()
			testing := DashboardActionTestTarget{TargetID: "podman", Run: 1}
			dashboard.mode.(ModeTargetActions).testing = &testing
			return dashboard
		}, func(d *DashboardState) { d.ApplyTargetTest(1, nil, failed) }},
		"web: access": {web, func(d *DashboardState) {
			d.ApplyWebAccess(client.WebViewerAccessReady{ViewerURL: "http://localhost:1234", ViewerCode: "123-456"})
		}},
		"web: failed": {web, func(d *DashboardState) { d.ApplyWebError("offline") }},
		"web: listeners": {func(t *testing.T) *DashboardState {
			dashboard := web(t)
			dashboard.ApplyWebAccess(client.WebViewerAccessFailed{Address: netip.MustParseAddrPort("127.0.0.1:1234"), Message: "in use", PortConflict: true})
			return dashboard
		}, func(d *DashboardState) { d.ApplyWebListeners(nil, failed) }},
		"usage": {func(*testing.T) *DashboardState {
			dashboard := dashboardWithSession(runningSession())
			dashboard.beginSessionUsageReport(nil)
			return dashboard
		}, func(d *DashboardState) {
			d.ApplySessionUsageResult(d.usageRequestGeneration, core.SessionUsageReport{}, failed)
		}},
		"suspend: checked": {suspending, func(d *DashboardState) {
			d.ApplySuspendPreflight(request, core.SuspendPreflight{SessionID: "session-1", KeepDirs: []core.KeepDir{{SessionID: "session-1", Title: "This session", Path: "/repo/.mj/keep/session-1"}}})
		}},
		"suspend: check failed": {suspending, func(d *DashboardState) { d.DismissSuspendPreflight("session-1", request) }},
		"suspend: listing": {func(t *testing.T) *DashboardState {
			dashboard, first := suspendWithKeep(t)
			listing = first
			return dashboard
		}, func(d *DashboardState) { d.ApplyKeepListing(listing, wiretypes.SessionListing{}, failed) }},
		"git identity: saved":       {identity, func(d *DashboardState) { d.ApplyGitIdentitySave(client.GitIdentity{}, nil) }},
		"git identity: save failed": {identity, func(d *DashboardState) { d.ApplyGitIdentitySave(client.GitIdentity{}, failed) }},
		"settings: saved": {saving, func(d *DashboardState) {
			underSetup(d, func(generation uint64) { d.SetupSaved(generation, *d.config.Get(), false, nil) })
		}},
		"settings: save failed": {saving, func(d *DashboardState) {
			underSetup(d, func(generation uint64) { d.SetupSaved(generation, core.Config{}, false, failed) })
		}},
		"settings: login finished": {settings, func(d *DashboardState) {
			underSetup(d, func(generation uint64) { d.SetupLoginFinished(generation, "codex-1", SetupLoginOutcomeCancelled{}) })
		}},
		"settings: Guardian statistics": {func(t *testing.T) *DashboardState {
			dashboard := settings(t)
			setupDialog(t, dashboard).openPage([]string{"guardian"})
			if _, ok := dashboard.TakeGuardianStatsRequest(); !ok {
				t.Fatal("no request")
			}
			return dashboard
		}, func(d *DashboardState) {
			var generation uint64
			d.underConfirmations(func() { generation = d.mode.(ModeSetup).guardianRequest })
			d.GuardianStatsFinished(generation, core.GuardianStatsResponse{}, failed)
		}},
		"welcome: checked": {func(*testing.T) *DashboardState {
			dashboard := welcomeDashboard()
			dashboard.BeginWelcome()
			return dashboard
		}, func(d *DashboardState) { d.WelcomeChecked([]string{"offline"}) }},
		"welcome: not needed": {func(*testing.T) *DashboardState {
			dashboard := welcomeDashboard()
			dashboard.BeginWelcome()
			return dashboard
		}, func(d *DashboardState) { d.WelcomeNotNeeded() }},
		"import: progress": {func(*testing.T) *DashboardState {
			dashboard := dashboardWithSession(runningSession())
			dashboard.ShowImportProgress("Chosen session")
			return dashboard
		}, func(d *DashboardState) { d.UpdateImportProgress(2, nil, "Reading the session…") }},
		"import: registering": {func(*testing.T) *DashboardState {
			dashboard := dashboardWithSession(runningSession())
			dashboard.ShowImportProgress("Chosen session")
			return dashboard
		}, func(d *DashboardState) { d.ShowImportRegistration() }},
		"import: question": {func(*testing.T) *DashboardState {
			dashboard := dashboardWithSession(runningSession())
			dashboard.ShowImportProgress("Chosen session")
			return dashboard
		}, func(d *DashboardState) {
			d.ShowImportBundleConfirmation(nil, nil, nil, nil, core.ManagedWorktreeOptions{}, "/work/repo")
		}},
		"import: finished": {func(*testing.T) *DashboardState {
			dashboard := dashboardWithSession(runningSession())
			dashboard.ShowImportProgress("Chosen session")
			return dashboard
		}, func(d *DashboardState) { d.FinishImport() }},
	}
}

// The question that destroys a stopped session also covers Sessions.
func TestStoppedSessionsArriveUnderTheDestroyQuestion(t *testing.T) {
	dashboard := resumeNewDashboard(config(), resumeStateWith(nil))
	openResumeDialog(dashboard, 2, nil)
	dashboard.ApplyResumeCandidates(2, coveredCandidates(), nil)
	resumeSwitchToHel(t, dashboard)
	dashboard.destroySelectedResumeRow()
	if _, ok := dashboard.mode.(ModeConfirm); !ok {
		t.Fatalf("mode %T", dashboard.mode)
	}
	if !dashboard.ApplyResumeCandidates(2, client.ResumeCandidates{}, nil) {
		t.Error("the answer was dropped")
	}
	dashboard.HandleKey(key(tea.KeyEscape))
	if rows := resumeTestRows(t, dashboard); len(rows) != 0 {
		t.Errorf("rows %q", resumeTitles(rows))
	}
}

// Asking to delete a session ends a resume that still waits for its record:
// both answers return to Sessions, whenever the record arrives.
func TestDeletingASessionEndsItsPendingResume(t *testing.T) {
	for _, order := range []string{"record first", "answer first"} {
		for button, name := range []string{"cancel", "delete"} {
			t.Run(order+", "+name, func(t *testing.T) {
				dashboard := openedSessions(t)
				dashboard.ApplyResumeCandidates(2, coveredCandidates(), nil)
				resumeSwitchToHel(t, dashboard)
				action := dashboard.activateSelectedResumeRow(dashboard.selectedResumeRow())
				resumeAssertAction(t, action, DashboardActionLoadResumeRecord{SessionID: "session-1"})
				dashboard.destroySelectedResumeRow()
				record := func() {
					dashboard.ApplyResumeRecord("session-1", &client.SessionRecordWithVerdict{
						Record: stoppedSession(), Verdict: wiretypes.SessionVerdict{Resume: wiretypes.SessionOfferReady},
					}, nil)
				}
				if order == "record first" {
					record()
				}
				dashboard.activateConfirmationButton(dashboard.mode.(ModeConfirm).confirmation, button)
				record()
				if _, ok := dashboard.mode.(ModeResumeDialog); !ok {
					t.Errorf("mode %T", dashboard.mode)
				}
			})
		}
	}
}

// A restart question opens on the dashboard only. It neither replaces what the
// person has opened since nor waits beneath a failure, whose Settings button
// would discard it unseen; a notice then says how to ask again.
func TestALateRestartQuestionKeepsWhatIsOpen(t *testing.T) {
	image := "sha256:next"
	preview := core.ContainerUpgradePreview{SessionID: "session-1", Available: true, TargetImageID: &image}
	settings := preview
	settings.Settings = &core.ContainerSettingsChange{Mounts: []core.AdditionalMount{}}
	for name, test := range map[string]struct {
		ask  func(*DashboardState)
		want string
	}{
		"restart":            {func(d *DashboardState) { d.ShowNormalRestart("session-1") }, "Restart agent"},
		"upgrade":            {func(d *DashboardState) { d.ShowContainerUpgradePreview(preview, true) }, "Upgrade container"},
		"restart upgrade":    {func(d *DashboardState) { d.ShowContainerUpgradePreview(preview, false) }, "Restart agent"},
		"container settings": {func(d *DashboardState) { d.ContainerSettingsNeedRecreation(1, settings) }, "were not saved: they need the container recreated. Choose Container settings again."},
	} {
		t.Run(name, func(t *testing.T) {
			for _, covered := range []bool{false, true} {
				dashboard := dashboardWithSession(runningSession())
				readyOpenNewWizard(dashboard)
				if covered {
					coverWizard(dashboard)
				}
				dashboard.notices.ClearAny()
				test.ask(dashboard)
				notice, _ := dashboard.Notice()
				if !strings.Contains(notice, test.want) {
					t.Errorf("covered %v: notice %q", covered, notice)
				}
				if covered {
					uncoverWizard(dashboard)
				}
				if dashboard.openWizard() == nil {
					t.Errorf("covered %v: the question replaced the wizard: %T", covered, dashboard.mode)
				}
			}
			dashboard := dashboardWithSession(runningSession())
			dashboard.ShowLaunchFailure("failed", nil)
			test.ask(dashboard)
			notice, _ := dashboard.Notice()
			if !strings.Contains(notice, test.want) {
				t.Errorf("under a failed launch: notice %q", notice)
			}
			dashboard.HandleKey(key(tea.KeyEscape))
			if _, ok := dashboard.mode.(ModeDashboard); !ok {
				t.Errorf("under a failed launch: the question appears later: %T", dashboard.mode)
			}
			test.ask(dashboard)
			if _, ok := dashboard.mode.(ModeConfirm); !ok {
				t.Errorf("on the dashboard: %T", dashboard.mode)
			}
		})
	}
}

// Settings on a failed launch does not discard the dialog beneath, which may
// be the only place that shows a result.
func TestSettingsOnAFailedLaunchKeepsTheDialogBeneath(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.BeginSetup()
	dialog := setupDialog(t, dashboard)
	dialog.saving = true
	dashboard.ShowLaunchFailure("failed", nil)
	dashboard.SetupSaved(dialog.generation, core.Config{}, false, errors.New("disk full"))
	dashboard.HandleKey(key('s'))
	if setupDialog(t, dashboard) != dialog {
		t.Error("the Settings that failed to save were replaced")
	}
	if screen := strings.Join(drawn(dashboard, 120, 40), "\n"); !strings.Contains(screen, "disk full") {
		t.Errorf("the failure is not shown:\n%s", screen)
	}

	dashboard = dashboardWithSession(runningSession())
	dashboard.ShowLaunchFailure("failed", nil)
	dashboard.HandleKey(key('s'))
	if !isMode[ModeSetup](dashboard.mode) {
		t.Errorf("Settings did not open over the dashboard: %T", dashboard.mode)
	}
}

// A failure that has just taken the bar keeps it. A result reported meanwhile
// shows nowhere else when its wizard does not open, so the log has it.
func TestAResultReportedUnderAFreshFailureIsLogged(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.ShowLaunchFailure("failed", nil)
	failure, _ := dashboard.Notice()
	drawn := dashboard.notices.Generation()
	dashboard.SetNotice("Imported codex session native.")
	if dashboard.notices.Generation() == drawn {
		t.Error("an open log is not drawn again")
	}
	if notice, _ := dashboard.Notice(); notice != failure {
		t.Errorf("the bar shows %q", notice)
	}
	var logged []string
	for _, record := range dashboard.notices.History() {
		logged = append(logged, record.Text)
	}
	if !slices.Equal(logged, []string{"Imported codex session native.", failure}) {
		t.Errorf("log %q", logged)
	}
}
