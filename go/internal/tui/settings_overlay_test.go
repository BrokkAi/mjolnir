package tui

import (
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func openSettingsFromLaunchFailure(t *testing.T, d *DashboardState) {
	t.Helper()
	d.ShowLaunchFailure("failed", nil)
	d.HandleKey(key('s'))
	if !isMode[ModeSetup](d.mode) {
		t.Fatalf("Settings did not open: %T", d.mode)
	}
}

func TestSettingsOverlayReturnsToImportQuestion(t *testing.T) {
	for _, exit := range []string{"Save", "Discard"} {
		t.Run(exit, func(t *testing.T) {
			d := dashboardWithSession(stoppedSession())
			d.ShowImportProgress("Chosen session")
			d.ShowImportBundleConfirmation(nil, nil, nil, nil, core.ManagedWorktreeOptions{}, "/work/repo")
			openSettingsFromLaunchFailure(t, d)
			setupChoose(t, d, "phone")
			setupChoose(t, d, "enabled")
			d.HandleKey(key(tea.KeyEscape))
			if exit == "Save" {
				save, saved := setupSave(t, d, "Save and Close")
				d.SetupSaved(save.Generation, saved, false, nil)
			} else {
				d.HandleKey(key(tea.KeyEscape))
				if !isMode[ModeConfirm](d.mode) {
					t.Fatalf("expected discard prompt, got %T", d.mode)
				}
				d.HandleKey(key(tea.KeyRight))
				d.HandleKey(key(tea.KeyEnter))
			}
			action := d.HandleKey(key(tea.KeyEnter))
			answer, ok := action.(DashboardActionConfirmImportBundle)
			if !ok || !answer.Accepted || answer.ProjectRoot != "/work/repo" {
				t.Fatalf("expected Continue on original import, got %#v", action)
			}
		})
	}
}

func TestSettingsOverlayDeliversResumeFailure(t *testing.T) {
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	d := attachedWizards(t, configuration)["resume"]
	wizard := resumeWizard(d)
	d.openWizard().Form().Focus(WizardControlSubmit)
	if check := readyKey(d, key(tea.KeyEnter)); !isValidateSessionMounts(check) {
		t.Fatalf("launch check %s", wzDebug(check))
	}
	openSettingsFromLaunchFailure(t, d)
	d.FailResumePreflight("offline")
	if !isMode[ModeSetup](d.mode) {
		t.Errorf("result closed Settings: %T", d.mode)
	}
	if wizard.preflightError == nil || *wizard.preflightError != "offline" {
		t.Error("Resume did not receive its preflight failure")
	}
	d.HandleKey(key(tea.KeyEscape))
	if mode, ok := d.mode.(ModeResume); !ok || mode.ResumeWizard != wizard {
		t.Errorf("expected original Resume after closing Settings, got %T", d.mode)
	}
}

func TestRemoteRepairUnderSettings(t *testing.T) {
	for _, dialog := range []string{"confirmation", "failure"} {
		for _, change := range []string{"unchanged", "unknown save", "target replaced", "project removed", "project edited", "no targets"} {
			t.Run(dialog+"/"+change, func(t *testing.T) {
				configuration := config()
				configuration.Targets["podman"] = containerTarget("alpha", "image")
				d := attachedWizards(t, configuration)["new session"]
				draft := newWizard(d)
				if check, _ := d.TakePrerequisiteCheck(); !isValidateSessionMounts(check) {
					t.Fatalf("launch check %s", wzDebug(check))
				}
				generation := d.SessionPreflightGeneration()
				d.BeginRemoteSessionPreflight(generation)
				openSettingsFromLaunchFailure(t, d)
				retry := DashboardActionPreflightCreateSession{Launch: d.createSessionActionWithoutClosing(draft)}
				failure := "Git tracking needs repair"
				d.ApplyRemoteSessionPreflight(generation, nil, nil, &failure)
				if dialog == "confirmation" {
					d.ShowRemoteRepairConfirmation("hel", []core.LocalRemoteRepair{dialogsTestRepair()}, retry)
				} else {
					d.ShowLaunchFailure("no remote", retry)
				}
				changed := configuration
				switch change {
				case "unknown save":
					d.RetireWizardLaunchChecks()
				case "target replaced", "no targets":
					changed = config()
					delete(changed.Targets, "podman")
					if change == "target replaced" {
						changed.Targets["spare"] = containerTarget("", "image")
					}
				case "project removed":
					changed = wzConfigWithoutBundle(&configuration, "hel")
				case "project edited":
					changed.Bundles = config().Bundles
					changed.Bundles["hel"].Repositories[0].Github = new("someone/else")
				}
				d.SetConfig(changed)
				if !isMode[ModeSetup](d.mode) {
					t.Fatalf("lost Settings, got %T", d.mode)
				}
				if action := d.HandleKey(key(tea.KeyEscape)); !wizardActionIsNone(action) {
					t.Fatalf("closing Settings dispatched %T", action)
				}
				if change == "unchanged" {
					mode, ok := d.mode.(ModeConfirm)
					if !ok || !d.LaunchCheckCurrent(generation) {
						t.Fatalf("lost repair dialog or check, got %T", d.mode)
					}
					if dialog == "confirmation" {
						if _, ok := mode.confirmation.(ConfirmationRepairRepositoryRemotes); !ok {
							t.Fatalf("got %T", mode.confirmation)
						}
					} else if _, ok := mode.confirmation.(ConfirmationLaunchFailed); !ok {
						t.Fatalf("got %T", mode.confirmation)
					}
					return
				}
				if d.LaunchCheckCurrent(generation) {
					t.Error("obsolete launch check survived")
				}
				if change == "no targets" {
					if d.ModalOpen() {
						t.Fatalf("want dashboard, got %T", d.mode)
					}
					return
				}
				if mode, ok := d.mode.(ModeNew); !ok || mode.NewWizard != draft {
					t.Fatalf("want original New draft, got %T", d.mode)
				}
				switch change {
				case "target replaced":
					if draft.Step() != WizardStepTarget || draft.TargetID(d) != "spare" {
						t.Fatal("expected replacement target")
					}
				case "project removed":
					if draft.Step() != WizardStepBundle || draft.bundle != "" {
						t.Fatal("expected project selection without the removed project")
					}
				case "project edited", "unknown save":
					if draft.Step() != WizardStepReview || draft.remotePreflightError != nil {
						t.Fatal("expected a fresh check of the edited project")
					}
				}
			})
		}
	}
}

func TestRawConversionUnderSettings(t *testing.T) {
	d := dashboardWithSession(stoppedSession())
	launch := resumeLaunch(t, pressResume(t, d))
	draft := resumeWizard(d)
	openSettingsFromLaunchFailure(t, d)
	d.ShowRawConversionConfirmation(launch, resumeReceipt(), rawConversionPreview())
	changed := config()
	changed.Targets["podman"] = containerTarget("elsewhere", "image")
	d.SetupSaved(d.mode.(ModeSetup).generation, changed, false, nil)
	if mode, ok := d.mode.(ModeResume); !ok || mode.ResumeWizard != draft || draft.step != WizardStepTarget {
		t.Fatalf("stale conversion after target change: got %T at step %v", d.mode, draft.step)
	}
}

func acceptedHelProject(cfg core.Config) *core.ProjectBundleSnapshot {
	return &core.ProjectBundleSnapshot{
		Bundle:     cfg.Bundles["hel"],
		Identities: map[string]core.RepositoryIdentity{"hel": core.RepositoryIdentityGithub{Owner: "BrokkAi", Repository: "hel"}},
	}
}

func TestRawConversionProjectChangesUnderSettings(t *testing.T) {
	for _, scenario := range []string{"already open", "arrives under Settings", "covered by confirmation", "skipped Review", "unchanged", "sizing only", "unrelated project", "pinned project"} {
		t.Run(scenario, func(t *testing.T) {
			session := stoppedSession()
			before, after := config(), config()
			keep := true
			switch scenario {
			case "unchanged":
			case "sizing only":
				b := after.Bundles["hel"]
				b.CPUs, b.Memory = new("6"), new("12g")
				after.Bundles["hel"] = b
			case "unrelated project":
				after = twoProjectConfig()
			case "pinned project":
				session.Project = acceptedHelProject(before)
				after.Bundles["hel"].Repositories[0].Destination = "moved"
			default:
				after.Bundles["hel"].Repositories[0].Destination = "moved"
				keep = false
			}

			d := dashboardWithSession(session)
			d.SetConfig(before)
			launch := resumeLaunch(t, pressResume(t, d))
			draft := resumeWizard(d)
			if scenario == "skipped Review" {
				draft.step = WizardStepLaunching
				draft.profileStepSkipped, draft.targetStepSkipped = true, true
			}
			if scenario == "arrives under Settings" {
				openSettingsFromLaunchFailure(t, d)
			}
			d.ShowRawConversionConfirmation(launch, resumeReceipt(), rawConversionPreview())
			generation := d.SessionPreflightGeneration()
			if scenario == "covered by confirmation" {
				d.ShowImportFailure("offline")
			}
			if scenario != "arrives under Settings" {
				openSettingsFromLaunchFailure(t, d)
			}
			d.SetupSaved(d.mode.(ModeSetup).generation, after, false, nil)
			if keep {
				if !d.LaunchCheckCurrent(generation) {
					t.Fatal("retired a current preview")
				}
				readyKey(d, key(tea.KeyTab))
				wzAction(t, readyKey(d, key(tea.KeyEnter)), DashboardActionConfirmRawConversion{Launch: launch, Receipt: resumeReceipt()})
				return
			}
			if d.SessionPreflightGeneration() == generation {
				t.Error("stale preview generation survived")
			}
			if scenario == "covered by confirmation" {
				mode, ok := d.mode.(ModeConfirm)
				if !ok {
					t.Fatalf("lost import failure, got %T", d.mode)
				}
				if failure, ok := mode.confirmation.(ConfirmationImportFailed); !ok || failure.Error != "offline" {
					t.Fatalf("expected original import failure, got %#v", mode.confirmation)
				}
				d.HandleKey(key(tea.KeyEscape))
			}
			if d.openWizard() != draft || draft.SkipsReview() || draft.step != WizardStepReview {
				t.Fatalf("expected original Resume at Review, got %T at %v", d.mode, draft.step)
			}
			resumeLaunch(t, readyKey(d, key(tea.KeyEnter)))
		})
	}
}

func TestResumeOriginSettings(t *testing.T) {
	for _, exit := range []string{"Save", "Discard", "failed Save"} {
		t.Run(exit, func(t *testing.T) {
			d, draft := resumeOrigin(t, false)
			d.HandlePaste("/srv/b")
			d.HandleKey(dialogsControlKey(' '))
			context := d.PathInputContext()
			openSettingsFromLaunchFailure(t, d)
			d.ApplyPathCompletions(context, "/srv/b", core.PathCompletion{Candidates: []string{"/srv/bifrost/", "/srv/bridge/"}}, nil)
			setupChoose(t, d, "phone")
			setupChoose(t, d, "enabled")
			d.HandleKey(key(tea.KeyEscape))
			if exit != "Discard" {
				save, saved := setupSave(t, d, "Save and Close")
				if exit == "Save" {
					d.SetupSaved(save.Generation, saved, false, nil)
				} else {
					d.SetupSaved(save.Generation, saved, false, errors.New("offline"))
					if !isMode[ModeSetup](d.mode) {
						t.Fatal("failed Save closed Settings")
					}
				}
			}
			if exit != "Save" {
				d.HandleKey(key(tea.KeyEscape))
				d.HandleKey(key(tea.KeyRight))
				d.HandleKey(key(tea.KeyEnter))
			}
			origin := dialogsRepositoryOrigin(t, d)
			if origin.replacement.Value() != "/srv/b" || !origin.replacement.IsCompleting() {
				t.Fatal("lost typed path or its completion")
			}
			d.underOverlays(func() {
				if d.openWizard() != draft {
					t.Errorf("expected Resume under origin, got %T", d.mode)
				}
			})
		})
	}
}

func TestRetireWizardLaunchChecks(t *testing.T) {
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	for _, name := range []string{"new session", "resume"} {
		t.Run(name, func(t *testing.T) {
			d := attachedWizards(t, configuration)[name]
			draft := d.openWizard()
			profile := draft.Profile(d)
			generation := d.SessionPreflightGeneration()
			switch w := draft.(type) {
			case *NewWizard:
				d.BeginRemoteSessionPreflight(generation)
			case *ResumeWizard:
				d.beginResumePreflight(w)
			default:
				t.Fatal("unexpected wizard")
			}
			draft.FormMut().SetSubmissionPending(true)
			openSettingsFromLaunchFailure(t, d)
			d.RetireWizardLaunchChecks()
			d.ApplyRemoteSessionPreflight(generation, nil, nil, nil)
			if !isMode[ModeSetup](d.mode) || d.LaunchCheckCurrent(generation) || d.resumePreflightInFlight() {
				t.Fatal("lost Settings or kept the launch check")
			}
			d.HandleKey(key(tea.KeyEscape))
			if d.openWizard() != draft || draft.Profile(d) != profile || draft.TargetID(d) != "podman" ||
				len(draft.Mounts().mounts) != 1 || draft.Mounts().mounts[0].Source != cacheMount().Source || draft.Form().SubmissionPending() {
				t.Fatal("expected the same editable draft")
			}
			var check DashboardAction
			if name == "new session" {
				check, _ = d.TakePrerequisiteCheck()
			} else {
				draft.FormMut().Focus(WizardControlSubmit)
				check = readyKey(d, key(tea.KeyEnter))
			}
			if !isValidateSessionMounts(check) {
				t.Fatalf("expected fresh mount check, got %T", check)
			}
		})
	}
}

func TestRetireSkippedResumeUnderSettings(t *testing.T) {
	for _, prompt := range []string{"origin", "conversion", "none"} {
		t.Run(prompt, func(t *testing.T) {
			d := dashboardWithSession(stoppedSession())
			launch := resumeLaunch(t, pressResume(t, d))
			w := resumeWizard(d)
			w.step = WizardStepLaunching
			w.profileStepSkipped, w.targetStepSkipped = true, true
			openSettingsFromLaunchFailure(t, d)
			switch prompt {
			case "origin":
				d.ShowRepositoryOriginDialog("session-1", "hel", "b41dc78", "old", "configured", launch)
			case "conversion":
				d.ShowRawConversionConfirmation(launch, resumeReceipt(), rawConversionPreview())
			}
			d.RetireWizardLaunchChecks()
			d.HandleKey(key(tea.KeyEscape))
			if d.openWizard() != w || w.SkipsReview() || w.step != WizardStepReview || d.resumePreflightInFlight() {
				t.Fatal("expected explicit Resume review")
			}
			resumeLaunch(t, readyKey(d, key(tea.KeyEnter)))
		})
	}
}

func TestRetireSkippedNewUnderSettings(t *testing.T) {
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	d := attachedWizards(t, configuration)["new session"]
	w := newWizard(d)
	w.mounts.mounts = nil
	w.step = WizardStepLaunching
	w.profileStepSkipped, w.targetStepSkipped = true, true
	d.ApplyRemoteSessionPreflight(d.SessionPreflightGeneration(), nil, nil, nil)
	openSettingsFromLaunchFailure(t, d)
	d.RetireWizardLaunchChecks()
	d.HandleKey(key(tea.KeyEscape))
	if d.openWizard() != w || w.SkipsReview() || w.step != WizardStepReview || w.checkedPlan != nil {
		t.Fatal("expected explicit New review without the old plan")
	}
	check, _ := d.TakePrerequisiteCheck()
	if _, ok := check.(DashboardActionPreflightCreateSession); !ok {
		t.Fatalf("expected a fresh check before Create, got %T", check)
	}
}

func TestResumeOriginBundleChangeUnderSettings(t *testing.T) {
	for _, change := range []string{"repository", "size"} {
		t.Run(change, func(t *testing.T) {
			d, draft := resumeOrigin(t, false)
			profile, target := draft.Profile(d), draft.TargetID(d)
			d.HandlePaste("owner/repo")
			openSettingsFromLaunchFailure(t, d)
			changed := config()
			bundle := changed.Bundles["hel"]
			if change == "size" {
				bundle.CPUs, bundle.Memory = new("6"), new("12g")
			} else {
				bundle.Repositories[0].Github = new("someone/else")
			}
			changed.Bundles["hel"] = bundle
			d.SetupSaved(d.mode.(ModeSetup).generation, changed, false, nil)
			if change == "size" {
				if dialogsRepositoryOrigin(t, d).replacement.Value() != "owner/repo" {
					t.Fatal("sizing change lost the typed origin")
				}
				return
			}
			if mode, ok := d.mode.(ModeResume); !ok || mode.ResumeWizard != draft || draft.step != WizardStepReview || draft.SkipsReview() {
				t.Fatalf("expected original Resume at Review, got %T at %v", d.mode, draft.step)
			}
			if draft.Profile(d) != profile || draft.TargetID(d) != target {
				t.Fatal("repository change reset the Resume destination")
			}
		})
	}
}

func TestSubmittedResumeOrigin(t *testing.T) {
	for _, result := range []string{"next repository", "same repository failure"} {
		t.Run(result, func(t *testing.T) {
			d, _ := resumeOrigin(t, false)
			d.HandlePaste("owner/repo")
			submit, ok := d.HandleKey(key(tea.KeyEnter)).(DashboardActionReplaceResumeRepositoryOrigin)
			if !ok {
				t.Fatal("replacement not submitted")
			}
			generation := d.SessionPreflightGeneration()
			d.HandleKey(key('x'))
			d.HandlePaste("extra")
			if value := dialogsRepositoryOrigin(t, d).replacement.Value(); value != "owner/repo" {
				t.Fatalf("pending replacement changed to %q", value)
			}
			if action := d.HandleKey(key(tea.KeyEnter)); !wizardActionIsNone(action) {
				t.Fatalf("duplicate submit dispatched %T", action)
			}
			repo, want := "hel", "owner/repo2"
			if result == "next repository" {
				changed := config()
				changed.Bundles["hel"].Repositories[0].Github = &submit.Replacement
				d.SetConfig(changed)
				if !d.LaunchCheckCurrent(generation) {
					t.Fatal("replacement's own config change retired its result")
				}
				repo, want = "other", "owner/other"
				d.ShowRepositoryOriginDialog(submit.SessionID, repo, "abc", "old", "configured", submit.Launch)
				d.HandlePaste(want)
			} else {
				d.ApplyRepositoryOriginFailure(submit.RepositoryID, "missing commit")
				d.HandleKey(key('2'))
			}
			action := d.HandleKey(key(tea.KeyEnter))
			if next, ok := action.(DashboardActionReplaceResumeRepositoryOrigin); !ok || next.RepositoryID != repo || next.Replacement != want {
				t.Fatalf("expected %s replacement %q, got %#v", repo, want, action)
			}
		})
	}
}

func resumeOriginWithConfig(t *testing.T, session core.SessionRecord, cfg core.Config, replacement string, submit bool) *DashboardState {
	t.Helper()
	d := dashboardWithSession(session)
	d.SetConfig(cfg)
	launch := resumeLaunch(t, pressResume(t, d))
	d.ShowRepositoryOriginDialog(session.ID, "hel", "b41dc78", "old", "configured", launch)
	d.HandlePaste(replacement)
	if submit {
		if _, ok := d.HandleKey(key(tea.KeyEnter)).(DashboardActionReplaceResumeRepositoryOrigin); !ok {
			t.Fatal("replacement not submitted")
		}
	}
	return d
}

func TestResumeOriginUnrelatedProjectChanges(t *testing.T) {
	for _, state := range []string{"editable", "submitted"} {
		for _, change := range []string{"edit", "add", "delete", "pinned", "pinned merged ID"} {
			t.Run(state+"/"+change, func(t *testing.T) {
				session := stoppedSession()
				before, after := config(), config()
				other := func() core.ProjectBundle {
					return core.ProjectBundle{PrimaryRepo: "other", Repositories: []core.ProjectRepository{
						{ID: "other", Destination: "other", Github: new("owner/other")},
					}}
				}
				switch change {
				case "edit":
					before.Bundles["other"], after.Bundles["other"] = other(), other()
					after.Bundles["other"].Repositories[0].Github = new("someone/other")
				case "add":
					after.Bundles["other"] = other()
				case "delete":
					before.Bundles["other"] = other()
				case "pinned", "pinned merged ID":
					session.Project = acceptedHelProject(before)
					if change == "pinned merged ID" {
						session.BundleID = "merged"
						before.Bundles["merged"], after.Bundles["merged"] = other(), other()
						after.Bundles["merged"].Repositories[0].Github = new("someone/other")
					}
					after.Bundles["hel"].Repositories[0].Github = new("someone/hel")
				}
				submit := state == "submitted"
				d := resumeOriginWithConfig(t, session, before, "owner/repo", submit)
				generation := d.SessionPreflightGeneration()
				d.SetConfig(after)
				origin := dialogsRepositoryOrigin(t, d)
				if origin.replacement.Value() != "owner/repo" || origin.submitting != submit || !d.LaunchCheckCurrent(generation) {
					t.Fatal("unrelated project change disturbed the Resume origin prompt or check")
				}
			})
		}
	}
}

func TestSubmittedResumeOriginBundleChanges(t *testing.T) {
	bundleConfig := func() core.Config {
		cfg := config()
		b := cfg.Bundles["hel"]
		b.Repositories = append(b.Repositories, core.ProjectRepository{ID: "other", Destination: "other", Github: new("owner/other")})
		cfg.Bundles["pair"] = b
		delete(cfg.Bundles, "hel")
		return cfg
	}
	for _, change := range []string{"github", "local", "other", "both", "primary", "remove", "add", "git ref", "destination", "namespace", "delete bundle", "restore bundle"} {
		t.Run(change, func(t *testing.T) {
			session := stoppedSession()
			session.BundleID = "pair"
			replacement := "owner/repo"
			if change == "local" {
				replacement = "/srv/repo"
			}
			before := bundleConfig()
			if change == "restore bundle" {
				delete(before.Bundles, session.BundleID)
			}
			d := resumeOriginWithConfig(t, session, before, replacement, true)
			generation := d.SessionPreflightGeneration()
			after := bundleConfig()
			b := after.Bundles[session.BundleID]
			a := &b.Repositories[0]
			switch change {
			case "github":
				a.Github = &replacement
			case "local":
				a.Github, a.Local = nil, &replacement
			case "other", "both":
				if change == "both" {
					a.Github = &replacement
				}
				b.Repositories[1].Github = new("someone/other")
			case "primary":
				b.PrimaryRepo = "other"
			case "remove":
				b.Repositories = b.Repositories[:1]
			case "add":
				b.Repositories = append(b.Repositories, core.ProjectRepository{ID: "third", Destination: "third", Github: new("owner/third")})
			case "git ref":
				a.GitRef = new("feature")
			case "destination":
				a.Destination = "elsewhere"
			case "namespace":
				a.MbxNamespace = new("owner/cache")
			}
			after.Bundles[session.BundleID] = b
			if change == "delete bundle" {
				delete(after.Bundles, session.BundleID)
			}
			d.SetConfig(after)
			if change == "github" || change == "local" {
				if !d.LaunchCheckCurrent(generation) || !dialogsRepositoryOrigin(t, d).submitting {
					t.Fatal("own origin change retired the submission")
				}
			} else if d.LaunchCheckCurrent(generation) || !isMode[ModeResume](d.mode) || resumeWizard(d).step != WizardStepReview {
				t.Fatal("bundle change should retire the submission and return to Resume review")
			}
		})
	}
}
