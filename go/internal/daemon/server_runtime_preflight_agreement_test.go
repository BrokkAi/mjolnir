package daemon

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Resume preflights must answer as Resume does (#3242). Two preflights exist:
// the web and phone one (ApiBackend.PreflightResume, which reads the daemon's
// published projection) and the terminal one
// (RuntimeState.ResumeRepositoryPreflight, which reads the store). Each test
// runs in a child with its own store, saves sessions in the states Resume
// answers specially, and asks all three entry points for the same request.
//
// Resume's own words are the reference:
//   - parked, changed placement: startResumeSession (daemon_resume.go);
//   - failed first launch, changed placement: validateFailedLaunchRequest;
//   - an unfinished Move holding the source environment: the same
//     MoveEnvironmentHeldRefusal as the dashboard draws.
const (
	parkedResumeFormat        = "This session is parked, and Resume starts it where it is. Use `%s` to change its profile, target, mounts or size, or change its workspace once it runs."
	failedLaunchResumeRefusal = "Retry launch uses the session's stored launch request. Retry without changing its settings."
	moveRetainedResumeRefusal = "Move still holds this environment. Retry Move with the same destination."
)

const (
	agreementKeptTarget    = "local-bare"
	agreementChangedTarget = "podman"
	agreementKeptProfile   = "codex"
	agreementOtherProfile  = "other"
)

// preflightAnswer is what one entry point told the person, reduced to what
// the surfaces must agree on.
type preflightAnswer struct {
	// kind is "ready", "refused", "failure", "converting" or
	// "missing-directory".
	kind string
	// words is the refusal's English words, or the failure's message.
	words string
	// final: the refusal tells the person retrying cannot help. Only the
	// terminal surface reports it.
	final bool
	// receipt is the advisory receipt a ready terminal answer carries.
	receipt *core.ResumeRepositorySourceReceipt
}

func (a preflightAnswer) String() string {
	return fmt.Sprintf("%s %q", a.kind, a.words)
}

func webAnswer(result resumePreflightResult) preflightAnswer {
	if result.Failed {
		switch failure := result.Err.(type) {
		case server.PreflightFailureController:
			return preflightAnswer{kind: "failure", words: failure.Message}
		default:
			return preflightAnswer{kind: "failure", words: fmt.Sprintf("%#v", result.Err)}
		}
	}
	switch value := result.Value.(type) {
	case server.PreflightResumeReady:
		return preflightAnswer{kind: "ready"}
	case server.PreflightResumeUnavailable:
		return preflightAnswer{kind: "refused", words: value.Words.English()}
	case server.PreflightResumeConvertingRawCheckout:
		return preflightAnswer{kind: "converting"}
	case server.PreflightResumeMissingDirectory:
		return preflightAnswer{kind: "missing-directory", words: value.OriginalDirectory}
	default:
		return preflightAnswer{kind: "failure", words: fmt.Sprintf("%#v", result.Value)}
	}
}

func tuiAnswer(preflight core.ResumeRepositorySourcePreflight, err error) preflightAnswer {
	if err != nil {
		if refusal, ok := core.RefusalOf(err); ok {
			return preflightAnswer{kind: "refused", words: refusal.Message(), final: refusal.IsFinal()}
		}
		return preflightAnswer{kind: "failure", words: err.Error()}
	}
	switch value := preflight.(type) {
	case core.ResumeRepositorySourcePreflightReady:
		receipt := value.Value
		return preflightAnswer{kind: "ready", receipt: &receipt}
	case core.ResumeRepositorySourcePreflightConvertingRawCheckout:
		return preflightAnswer{kind: "converting"}
	case core.ResumeRepositorySourcePreflightMissingDirectory:
		receipt := value.Receipt
		return preflightAnswer{kind: "missing-directory", words: value.OriginalDirectory, receipt: &receipt}
	default:
		return preflightAnswer{kind: "failure", words: fmt.Sprintf("%#v", preflight)}
	}
}

// resumeAnswer is what Resume itself refused with, or "accepted" for an error
// that is not a refusal (the test never lets Resume run on).
func resumeAnswer(err error) preflightAnswer {
	if refusal, ok := core.RefusalOf(err); ok {
		return preflightAnswer{kind: "refused", words: refusal.Message(), final: refusal.IsFinal()}
	}
	if err == nil {
		return preflightAnswer{kind: "ready"}
	}
	return preflightAnswer{kind: "failure", words: err.Error()}
}

type agreementFixture struct {
	t       *testing.T
	state   *RuntimeState
	backend *ApiBackend
}

// saveAgreementSessions saves a config and sessions into the child's store.
func saveAgreementSessions(t *testing.T, sessions ...core.SessionRecord) {
	t.Helper()
	saveAgreementSessionsIn(t, func(*core.Config) {}, sessions...)
}

// saveAgreementSessionsIn is saveAgreementSessions with a change to the
// configuration before it is saved.
func saveAgreementSessionsIn(t *testing.T, configure func(*core.Config), sessions ...core.SessionRecord) {
	t.Helper()
	config := controller.ResumeCompatibilityConfig()
	for _, id := range []string{agreementKeptProfile, agreementOtherProfile} {
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	}
	config.Bundles["project"] = store.LocalBundle(t.TempDir())
	configure(&config)
	resumeMust(t, config.Save())
	for i := range sessions {
		resumeSaveSession(t, &sessions[i])
	}
}

func agreementSession(id string, state core.SessionState) core.SessionRecord {
	session := runtimeTestSession(id, core.DefaultWorkspaceID, state)
	session.TargetTemplateID = agreementKeptTarget
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(id)}
	return session
}

// startAgreementRuntime starts a runtime that follows the store as the daemon
// does, once the sessions are saved, so saved Moves reach the published
// projection.
func startAgreementRuntime(t *testing.T) *agreementFixture {
	t.Helper()
	state, _ := resumeStoreRuntimeWithManager(t)
	followActiveTestStore(t, state)
	resumeMust(t, state.ReloadController(t.Context()))
	return &agreementFixture{
		t:       t,
		state:   state,
		backend: &ApiBackend{preflightSlots: async.NewSemaphore(1), exports: delegationExports{state}},
	}
}

// holdAccount makes the daemon hold profileID's account, as a provider that
// requires verification does (controller.AccountHolds), and returns the
// words Resume refuses with.
func (f *agreementFixture) holdAccount(profileID string) string {
	f.t.Helper()
	verification := "https://example.invalid/verify"
	reports := async.NewMutex(accounts.QuotaReportMap{profileID: {Report: &wiretypes.ProfileQuota{ProfileID: profileID, AccountVerificationURL: &verification}}})
	backend := NewApiBackend(f.state.sessionManager.Client(), noSessionStates, delegationExports{f.state})
	backend = backend.withQuotaReports(reports)
	f.state.installReportBackend(&backend)
	f.backend = &backend
	err := f.state.accountHolds().Refusal(profileID)
	refusal, ok := core.RefusalOf(err)
	if !ok || !strings.HasPrefix(refusal.Message(), "profile "+profileID+" is unavailable: ") {
		f.t.Fatalf("the fixture's account is not held: %v", err)
	}
	return refusal.Message()
}

// web is the daemon's answer to the web server's resume preflight
// (ApiBackend.PreflightResume). The web server asks it only after its own
// check of the Resume action's placement passes.
func (f *agreementFixture) web(sessionID string, profile *string, target string) preflightAnswer {
	f.t.Helper()
	result, err := f.backend.PreflightResume(f.t.Context(), sessionID, profile, target)
	if err != nil {
		f.t.Fatalf("web preflight: %v", err)
	}
	return webAnswer(result)
}

func (f *agreementFixture) tui(sessionID string, profile *string, target string) preflightAnswer {
	f.t.Helper()
	return tuiAnswer(f.state.ResumeRepositoryPreflight(f.t.Context(), client.ResumeRepositoryPreflightRequest{
		SessionID: sessionID,
		ProfileID: profile,
		TargetID:  target,
	}))
}

func (f *agreementFixture) resume(request client.ResumeSessionRequest) preflightAnswer {
	f.t.Helper()
	_, err := f.state.startResumeSession(f.t.Context(), request, NewLifecycleControl())
	return resumeAnswer(err)
}

func (f *agreementFixture) verdict(sessionID string) wiretypes.SessionVerdict {
	f.t.Helper()
	projection, found, err := f.state.RuntimeProjection()
	if err != nil || !found {
		f.t.Fatalf("projection: found %t, %v", found, err)
	}
	verdict, ok := projection.Verdicts.Get(sessionID)
	if !ok {
		f.t.Fatalf("no verdict for %s", sessionID)
	}
	return verdict
}

func wantRefusal(t *testing.T, surface string, got preflightAnswer, words string) {
	t.Helper()
	if got.kind != "refused" || got.words != words {
		t.Errorf("%s answered %s, want a refusal %q", surface, got, words)
	}
}

func wantReady(t *testing.T, surface string, got preflightAnswer) {
	t.Helper()
	if got.kind != "ready" {
		t.Errorf("%s answered %s, want ready", surface, got)
	}
}

// wantAdvisoryReceipt is the receipt a retained or retried launch shows: it
// names the session and carries no checkpoint, because none is restored.
func wantAdvisoryReceipt(t *testing.T, surface string, got preflightAnswer, sessionID string) {
	t.Helper()
	if got.receipt == nil {
		return
	}
	if got.receipt.SessionID != sessionID || got.receipt.CheckpointSha256 != "" {
		t.Errorf("%s receipt = %+v, want one for %s with no checkpoint", surface, *got.receipt, sessionID)
	}
}

func request(session core.SessionRecord, profile, target string) client.ResumeSessionRequest {
	return resumeRequest(session.ID, session.WorkspaceID, profile, target)
}

// changes are the placements that differ from the record: a profile and a
// target.
type placementChange struct {
	name    string
	profile string
	target  string
}

var agreementChanges = []placementChange{
	{"changed profile", agreementOtherProfile, agreementKeptTarget},
	{"changed target", agreementKeptProfile, agreementChangedTarget},
}

func TestResumePreflightsAgreeWithResumeForAParkedTopLevelSession(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parked := agreementSession("a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", core.SessionStateParked)
	saveAgreementSessions(t, parked)
	f := startAgreementRuntime(t)
	kept := parked.LastProfile

	for _, change := range agreementChanges {
		t.Run(change.name, func(t *testing.T) {
			f.t = t
			profile := change.profile
			// Resume refuses before it does any work, in startResumeSession.
			wantRefusal(t, "Resume", f.resume(request(parked, change.profile, change.target)), parkedResumeRefusal())
			wantRefusal(t, "web preflight", f.web(parked.ID, &profile, change.target), parkedResumeRefusal())
			wantRefusal(t, "terminal preflight", f.tui(parked.ID, &profile, change.target), parkedResumeRefusal())
		})
	}
	t.Run("kept placement", func(t *testing.T) {
		f.t = t
		wantReady(t, "web preflight", f.web(parked.ID, &kept, parked.TargetTemplateID))
		tui := f.tui(parked.ID, &kept, parked.TargetTemplateID)
		wantReady(t, "terminal preflight", tui)
		wantAdvisoryReceipt(t, "terminal preflight", tui, parked.ID)
	})
}

// An attached session whose directory is confirmed gone (#2429): both
// preflights ask for another directory, whether the session is stopped with a
// recovery copy or kept its environment. Resume refuses it in its admitted
// lifecycle, not at the request, so the refusal itself is checked where that
// runs. A stopped session without a recovery copy has nothing another
// directory could restore, so all three surfaces refuse alike.
func TestResumePreflightsAgreeWithResumeForAMissingAttachedDirectory(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	gone := filepath.Join(t.TempDir(), "gone")
	stopped := agreementSession("a8a8a8a8a8a8a8a8a8a8a8a8a8a8a8a1", core.SessionStateStopped)
	stopped.Target = nil
	archive := controller.WriteCheckpointGateArchive(t.TempDir(), stopped.ID, 7)
	stopped.Checkpoint = &archive
	retained := agreementSession("a8a8a8a8a8a8a8a8a8a8a8a8a8a8a8a2", core.SessionStateError)
	retainedArchive := controller.WriteCheckpointGateArchive(t.TempDir(), retained.ID, 7)
	retained.Checkpoint = &retainedArchive
	// Its environment is confirmed gone too, so nothing but a copy can be restored.
	retainedUncopied := agreementSession("a8a8a8a8a8a8a8a8a8a8a8a8a8a8a8a4", core.SessionStateError)
	retainedUncopied.Checkpoint = nil
	uncopied := agreementSession("a8a8a8a8a8a8a8a8a8a8a8a8a8a8a8a3", core.SessionStateStopped)
	uncopied.Target = nil
	uncopied.Checkpoint = nil
	for _, session := range []*core.SessionRecord{&stopped, &retained, &uncopied, &retainedUncopied} {
		session.ProjectDirectory = &gone
	}
	saveAgreementSessions(t, stopped, retained, uncopied, retainedUncopied)
	f := startAgreementRuntime(t)
	for _, session := range []core.SessionRecord{uncopied, retainedUncopied} {
		t.Run(string(session.State)+" without a recovery copy", func(t *testing.T) {
			f.t = t
			profile := session.LastProfile
			web := f.web(session.ID, &profile, session.TargetTemplateID)
			tui := f.tui(session.ID, &profile, session.TargetTemplateID)
			if web.kind != "refused" || tui.kind != "refused" || web.words != tui.words || !tui.final {
				t.Fatalf("web preflight answered %s and terminal preflight %s (final %t); want the same final refusal", web, tui, tui.final)
			}
			// Resume refuses as the preflights do, where its admission decides.
			if got := f.resume(request(session, profile, session.TargetTemplateID)); got.kind == "refused" && got.words != web.words {
				t.Errorf("Resume answered %s, want %s", got, web)
			}
		})
	}
	for _, session := range []core.SessionRecord{stopped, retained} {
		t.Run(string(session.State), func(t *testing.T) {
			f.t = t
			profile := session.LastProfile
			for surface, got := range map[string]preflightAnswer{
				"web preflight":      f.web(session.ID, &profile, session.TargetTemplateID),
				"terminal preflight": f.tui(session.ID, &profile, session.TargetTemplateID),
			} {
				if got.kind != "missing-directory" || got.words != gone {
					t.Errorf("%s answered %s, want a request for another directory than %q", surface, got, gone)
				}
			}
			// Another target is not an in-place resume of the same directory.
			if got := f.web(session.ID, &profile, agreementChangedTarget); got.kind == "missing-directory" {
				t.Errorf("web preflight on another target answered %s", got)
			}
			if got := f.tui(session.ID, &profile, agreementChangedTarget); got.kind == "missing-directory" {
				t.Errorf("terminal preflight on another target answered %s", got)
			}
		})
	}
}

func TestResumePreflightDoesNotRequireWorkerForDisconnectedRemoteInspection(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const sshTarget = "ssh-bare"
	session := agreementSession("a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5", core.SessionStateDisconnected)
	session.TargetTemplateID = sshTarget
	session.Target = core.TargetLocatorSshBare{Host: "missing-worker-host", Workspace: "/workers/" + session.ID}
	archive := controller.WriteNetworkCheckpointArchive(t.TempDir(), session.ID, 7)
	session.Checkpoint = &archive
	saveAgreementSessions(t, session)
	// Inspecting a disconnected remote target does not launch a worker. Make
	// the worker source unavailable to prove preflight does not check it.
	t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "missing-worker"))
	f := startAgreementRuntime(t)
	profile := session.LastProfile
	wantReady(t, "web preflight", f.web(session.ID, &profile, agreementChangedTarget))
	wantReady(t, "terminal preflight", f.tui(session.ID, &profile, agreementChangedTarget))
}

// A parked session whose close is in flight is not woken by Resume
// (unparkable is false), so it must not get the parked answer.
func TestResumePreflightsDoNotCallAParkedSessionWithACloseInFlightParked(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parked := agreementSession("a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4", core.SessionStateParked)
	saveAgreementSessions(t, parked)
	f := startAgreementRuntime(t)
	guard := f.state.sessionGate().AcquireCloseKind(parked.ID, core.CloseKindClose)
	defer guard.Release()
	if withOwner(f.state, func(owner *runtimeStateOwner) bool {
		_, _, waking := owner.unparkable(parked.ID)
		return waking
	}) {
		t.Fatal("the daemon would still wake a session whose close is in flight")
	}
	profile := agreementOtherProfile
	for surface, answer := range map[string]preflightAnswer{
		"web preflight":      f.web(parked.ID, &profile, agreementKeptTarget),
		"terminal preflight": f.tui(parked.ID, &profile, agreementKeptTarget),
	} {
		if strings.Contains(answer.words, "This session is parked") {
			t.Errorf("%s answered %s for a session being closed", surface, answer)
		}
	}
}

func TestResumePreflightsAgreeWithResumeForAFailedFirstLaunch(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	failed := agreementSession("a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2", core.SessionStateError)
	failed.Target = nil
	saveAgreementSessions(t, failed)
	f := startAgreementRuntime(t)
	if _, listed := func() (struct{}, bool) {
		projection, _, err := f.state.RuntimeProjection()
		resumeMust(t, err)
		_, listed := projection.Metadata.FailedLaunchRetries[failed.ID]
		return struct{}{}, listed
	}(); !listed {
		t.Fatal("the fixture is not a failed first launch in the published projection")
	}
	kept := failed.LastProfile

	for _, change := range agreementChanges {
		t.Run(change.name, func(t *testing.T) {
			f.t = t
			profile := change.profile
			// Resume refuses in validateFailedLaunchRequest, before any host.
			wantRefusal(t, "Resume", f.resume(request(failed, change.profile, change.target)), failedLaunchResumeRefusal)
			wantRefusal(t, "web preflight", f.web(failed.ID, &profile, change.target), failedLaunchResumeRefusal)
			wantRefusal(t, "terminal preflight", f.tui(failed.ID, &profile, change.target), failedLaunchResumeRefusal)
		})
	}
	t.Run("kept placement", func(t *testing.T) {
		f.t = t
		wantReady(t, "web preflight", f.web(failed.ID, &kept, failed.TargetTemplateID))
		tui := f.tui(failed.ID, &kept, failed.TargetTemplateID)
		wantReady(t, "terminal preflight", tui)
		wantAdvisoryReceipt(t, "terminal preflight", tui, failed.ID)
	})
	t.Run("kept placement with unusable worker override", func(t *testing.T) {
		f.t = t
		target := failed.TargetTemplateID
		t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "private-worker"))
		want := resumeAnswer(checkLaunchWorkerSource(target, failed.BundleID))
		if want.kind != "refused" || !strings.Contains(want.words, "unset MJ_WORKER_BINARY") || strings.Contains(want.words, "private-worker") {
			t.Fatalf("expected actionable worker guidance without the private path, got %s", want)
		}
		wantRefusal(t, "web preflight", f.web(failed.ID, &kept, target), want.words)
		wantRefusal(t, "terminal preflight", f.tui(failed.ID, &kept, target), want.words)
		control := NewLifecycleControl()
		started, err := f.state.startResumeSession(t.Context(), request(failed, kept, target), control)
		if err == nil {
			defer func() {
				control.RequestCancel("test complete")
				if _, err := waitStartedLifecycle(t.Context(), started); err != nil {
					t.Log(err)
				}
			}()
		}
		wantRefusal(t, "Resume", resumeAnswer(err), want.words)
		record, err := store.ReadFailedLaunchRecord(failed.ID)
		resumeMust(t, err)
		if record == nil {
			t.Error("retry consumed the failed launch")
		}
		intents, err := store.LoadSessionCreateIntents()
		resumeMust(t, err)
		if len(intents) != 0 {
			t.Errorf("retry created %d launch intents", len(intents))
		}
	})
}

// Retry Launch compares the target's access settings with the ones the failed
// launch recorded before it contacts a host
// (controller.ValidateRetryLaunchPlacement, through
// prepareRecoveringCreateHosts), and refuses when they changed (#3401). The
// preflights must give the same refusal instead of offering a Retry that is
// refused, and must still offer the retry while the settings are unchanged.
func TestResumePreflightsAgreeWithResumeForAFailedFirstLaunchWhoseTargetAccessChanged(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const sshTarget = "ssh-bare"
	recordedOn := func(id string) core.SessionRecord {
		session := agreementSession(id, core.SessionStateError)
		session.TargetTemplateID = sshTarget
		session.Target = nil
		recorded := core.TargetRuntimeSettingsFromTemplate(controller.ResumeCompatibilityConfig().Targets[sshTarget])
		session.TargetRuntime = &recorded
		return session
	}
	changed := recordedOn("a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a1")
	unchanged := recordedOn("a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a2")
	// The same template with another SSH user: what the changed launch
	// recorded no longer matches it.
	changedUser := "ops"
	changedRuntime := core.TargetRuntimeSettingsFromTemplate(controller.ResumeCompatibilityConfig().Targets[sshTarget])
	ssh := changedRuntime.Connection.(core.TargetConnectionSsh)
	ssh.SSH.User = &changedUser
	changedRuntime.Connection = ssh
	changed.TargetRuntime = &changedRuntime
	saveAgreementSessions(t, changed, unchanged)
	f := startAgreementRuntime(t)
	const accessChanged = "Target access settings changed before provisioning. Destroy the session and create it again."

	t.Run("changed access settings", func(t *testing.T) {
		f.t = t
		profile := changed.LastProfile
		wantRefusal(t, "Resume", f.resume(request(changed, changed.LastProfile, sshTarget)), accessChanged)
		wantRefusal(t, "web preflight", f.web(changed.ID, &profile, sshTarget), accessChanged)
		wantRefusal(t, "terminal preflight", f.tui(changed.ID, &profile, sshTarget), accessChanged)
	})
	// Control: settings that still match are not refused.
	t.Run("unchanged access settings", func(t *testing.T) {
		f.t = t
		profile := unchanged.LastProfile
		wantReady(t, "web preflight", f.web(unchanged.ID, &profile, sshTarget))
		tui := f.tui(unchanged.ID, &profile, sshTarget)
		wantReady(t, "terminal preflight", tui)
		wantAdvisoryReceipt(t, "terminal preflight", tui, unchanged.ID)
	})
}

// An unfinished cross-target Move that holds the source environment makes
// Resume refuse even when the dashboard offers no action for an active
// session. A local running worker needs no restore, and a parked wake keeps
// its own placement rules.
func TestResumePreflightsAgreeWithResumeForAnUnfinishedMoveHoldingTheSource(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	// No-op and held-Move answers take precedence over a missing worker.
	t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "missing-worker"))
	errored := agreementSession("a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a1", core.SessionStateError)
	stopped := agreementSession("a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a2", core.SessionStateStopped)
	running := agreementSession("a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3", core.SessionStateRunning)
	parked := agreementSession("a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a4", core.SessionStateParked)
	disconnected := agreementSession("a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a5", core.SessionStateDisconnected)
	remote := agreementSession("a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a6", core.SessionStateRunning)
	remote.TargetTemplateID = "ssh-bare"
	remote.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: "/workers/" + remote.ID}
	sessions := []core.SessionRecord{errored, stopped, running, parked, disconnected, remote}
	saveAgreementSessions(t, sessions...)
	for _, session := range sessions {
		move := retainedStartupTestMove(&session)
		move.OperationID = "move-" + session.ID
		move.Phase = core.MovePhaseFailed
		move.QueueAdmissionStarted = false
		if !move.HoldsSourceEnvironment() {
			t.Fatalf("fixture Move does not hold its source environment: %+v", move)
		}
		resumeMust(t, store.SaveMoveOperation(&move))
	}
	f := startAgreementRuntime(t)

	for _, session := range []core.SessionRecord{errored, stopped, disconnected, remote, parked} {
		wantOffer := wiretypes.SessionOfferMoveEnvironmentRetained
		if session.State == core.SessionStateDisconnected || session.State == core.SessionStateRunning || session.State == core.SessionStateParked {
			wantOffer = wiretypes.SessionOfferActive
		}
		if got := f.verdict(session.ID).Resume; got != wantOffer {
			t.Fatalf("%s verdict = %v, want %v", session.State, got, wantOffer)
		}
		placements := append([]placementChange{{"kept placement", session.LastProfile, session.TargetTemplateID}}, agreementChanges...)
		for _, placement := range placements {
			t.Run(fmt.Sprintf("%s, %s", session.State, placement.name), func(t *testing.T) {
				f.t = t
				want, translated := moveRetainedResumeRefusal, l10n.For("es").T(moveRetainedResumeRefusal)
				if session.State == core.SessionStateParked && (placement.profile != session.LastProfile || placement.target != session.TargetTemplateID) {
					want, translated = parkedResumeRefusal(), l10n.For("es").F(parkedResumeFormat, core.MjCommand("move"))
				}
				profile := placement.profile
				web := f.web(session.ID, &profile, placement.target)
				wantRefusal(t, "web preflight", web, want)
				tui := f.tui(session.ID, &profile, placement.target)
				wantRefusal(t, "terminal preflight", tui, want)
				if !tui.final {
					t.Errorf("terminal preflight refusal is not final")
				}
				// Wait for the lifecycle's answer, including the checks under the permit.
				err := f.state.ResumeSession(t.Context(), request(session, placement.profile, placement.target))
				resume := resumeAnswer(err)
				wantRefusal(t, "Resume", resume, want)
				if !resume.final {
					t.Errorf("Resume refusal is not final")
				}
				if refusal, ok := core.RefusalOf(err); ok && refusal.MessageIn(l10n.For("es")) != translated {
					t.Errorf("Resume refusal is not worded in the reader's language: %q", refusal.MessageIn(l10n.For("es")))
				}
			})
		}
	}
	// A published attachment can go stale while the request waits. Preflight
	// sees a no-op, but admission must use the manager's current answer.
	t.Run("remote attachment changed", func(t *testing.T) {
		f.t = t
		feedWithOwner(f.state, func(owner *runtimeStateOwner) {
			owner.publishView(remote.ID, client.ManagedSessionView{Connected: true})
		})
		f.state.publishRevision()
		wantReady(t, "web preflight", f.web(remote.ID, nil, remote.TargetTemplateID))
		tui := f.tui(remote.ID, nil, remote.TargetTemplateID)
		wantReady(t, "terminal preflight", tui)
		wantAdvisoryReceipt(t, "terminal preflight", tui, remote.ID)
		err := f.state.ResumeSession(t.Context(), request(remote, remote.LastProfile, remote.TargetTemplateID))
		wantRefusal(t, "Resume", resumeAnswer(err), moveRetainedResumeRefusal)
	})
	// A running worker remains a no-op control; the Move rule must not refuse it.
	t.Run("running session is not refused by the Move", func(t *testing.T) {
		f.t = t
		profile := running.LastProfile
		wantReady(t, "web preflight", f.web(running.ID, &profile, running.TargetTemplateID))
		wantReady(t, "terminal preflight", f.tui(running.ID, &profile, running.TargetTemplateID))
		wantReady(t, "Resume", resumeAnswer(f.state.ResumeSession(t.Context(), request(running, profile, running.TargetTemplateID))))
	})
}

// Resume refuses a launch on a held account right after its placement check,
// for the wake of a parked session (startResumeSession) and for the retry of
// a failed first launch (startResumeSessionOrigin), both before any host is
// touched. The preflights must say so instead of offering a Resume that is
// refused.
func TestResumePreflightsAgreeWithResumeForAHeldAccount(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	parked := agreementSession("a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a1", core.SessionStateParked)
	failed := agreementSession("a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a2", core.SessionStateError)
	failed.Target = nil
	saveAgreementSessions(t, parked, failed)
	f := startAgreementRuntime(t)
	held := f.holdAccount(agreementKeptProfile)

	for _, session := range []core.SessionRecord{parked, failed} {
		t.Run(fmt.Sprint(session.State), func(t *testing.T) {
			f.t = t
			profile := session.LastProfile
			wantRefusal(t, "Resume", f.resume(request(session, session.LastProfile, session.TargetTemplateID)), held)
			wantRefusal(t, "web preflight", f.web(session.ID, &profile, session.TargetTemplateID), held)
			wantRefusal(t, "terminal preflight", f.tui(session.ID, &profile, session.TargetTemplateID), held)
		})
	}
	// The placement refusal comes first, as in Resume.
	t.Run("changed placement is refused for the placement", func(t *testing.T) {
		f.t = t
		profile := agreementOtherProfile
		wantRefusal(t, "Resume", f.resume(request(parked, agreementOtherProfile, parked.TargetTemplateID)), parkedResumeRefusal())
		wantRefusal(t, "web preflight", f.web(parked.ID, &profile, parked.TargetTemplateID), parkedResumeRefusal())
		wantRefusal(t, "terminal preflight", f.tui(parked.ID, &profile, parked.TargetTemplateID), parkedResumeRefusal())
	})
}

// webResumeAnswer is what the web server's preflight answers: its own check of
// the Resume action's placement against the daemon's newest view, then the
// daemon's preflight (server.preflightResume). incompatible asserts that the
// view lists target as one the session cannot resume on.
func (f *agreementFixture) webResumeAnswer(id, profile, target string, incompatible bool) preflightAnswer {
	views, err := f.state.browserViews(nil)
	resumeMust(f.t, err)
	if incompatible && !slices.Contains(views.Current.Sessions.Rows.GetShared(id).IncompatibleResumeTargets, target) {
		f.t.Fatal("fixture target is compatible")
	}
	if err := server.ValidateResumePreflight(id, &profile, target, views.Current); err != nil {
		words, ok := server.CallerFailureWords(err)
		if !ok {
			f.t.Fatal(err)
		}
		return preflightAnswer{kind: "refused", words: words.English()}
	}
	return f.web(id, &profile, target)
}

// The terminal and the web must give one answer for a parked wake and a
// failed-launch retry whose target or profile changed (#3400): the web
// preflight, the terminal preflight and Resume itself. A parked wake places no
// new work, so like every other wake it is not refused for its target or
// profile. A retry provisions a new environment, so a deleted profile and a
// target that is unknown or turned off refuse it, in the configuration's own
// words and before the failed launch is consumed. Neither checks checkout
// compatibility, and an engine that is not installed is reported by the
// launch, not refused in advance.
func TestResumeSurfacesAgreeOnTheTargetAndProfileOfAParkedWakeOrAFailedLaunch(t *testing.T) {
	for name, state := range map[string]core.SessionState{"parked": core.SessionStateParked, "failed": core.SessionStateError} {
		for _, problem := range []string{"disabled", "missing", "deleted", "removed", "incompatible"} {
			t.Run(name+"/"+problem, func(t *testing.T) {
				if !isolatedTestStore(t, daemonTestsModule) {
					return
				}
				s := agreementSession("a6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a1", state)
				failed := state == core.SessionStateError
				if problem == "disabled" || problem == "missing" {
					s.TargetTemplateID = "podman"
					s.Target = core.TargetLocatorLocalPodman{ContainerID: s.ID, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
				}
				if problem == "removed" {
					s.TargetTemplateID = "removed"
				}
				if problem == "incompatible" && !failed {
					dir := t.TempDir()
					s.ProjectDirectory = &dir
					s.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: "/workspace/" + s.ID}
				}
				if failed {
					s.Target = nil
				}
				saveAgreementSessionsIn(t, func(c *core.Config) {
					switch problem {
					case "disabled":
						c.DisabledTargets = map[string]struct{}{"podman": {}}
					case "incompatible":
						if failed {
							// Local bare cannot restore a multi-repository bundle.
							b := c.Bundles[s.BundleID]
							dir := t.TempDir()
							b.Repositories = append(b.Repositories, core.ProjectRepository{ID: "extra", Destination: "extra", Local: &dir})
							c.Bundles[s.BundleID] = b
						}
					case "deleted":
						delete(c.Profiles, s.LastProfile)
					}
				}, s)
				if problem == "missing" {
					t.Setenv("PATH", t.TempDir())
				}
				f := startAgreementRuntime(t)
				projection, _, err := f.state.RuntimeProjection()
				resumeMust(t, err)
				if _, listed := projection.Metadata.FailedLaunchRetries[s.ID]; listed != failed {
					t.Fatal("wrong failed launch status")
				}
				profile, target := s.LastProfile, s.TargetTemplateID
				web := f.webResumeAnswer(s.ID, profile, target, problem == "incompatible")
				terminal := f.tui(s.ID, &profile, target)
				// Keep the operation handle to cancel and drain accepted work.
				control := NewLifecycleControl()
				started, err := f.state.startResumeSession(t.Context(), request(s, profile, target), control)
				resume := resumeAnswer(err)
				if err == nil {
					control.RequestCancel("test complete")
					if _, err := waitStartedLifecycle(t.Context(), started); err != nil {
						t.Log(err)
					}
				}
				want := resumeAnswer(nil)
				if failed {
					config := projection.Metadata.InstalledConfig()
					switch problem {
					case "disabled", "removed":
						_, err := config.EnsureTargetEnabled(target)
						want = resumeAnswer(err)
					case "deleted":
						_, err := config.NamedProfile(profile)
						want = resumeAnswer(err)
					}
				}
				if want.kind == "refused" {
					record, err := store.ReadFailedLaunchRecord(s.ID)
					resumeMust(t, err)
					if record == nil {
						t.Fatal("retry refusal consumed the failed launch")
					}
				} else {
					wantAdvisoryReceipt(t, "terminal preflight", terminal, s.ID)
				}
				for surface, answer := range map[string]preflightAnswer{"web": web, "terminal": terminal, "Resume": resume} {
					if answer.kind != want.kind || answer.words != want.words {
						t.Errorf("%s = %s, want %s", surface, answer, want)
					}
				}
			})
		}
	}
}

func TestResumePreflightsAgreeWithResumeForSelectedHeldProfile(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	session := agreementSession("a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a6", core.SessionStateStopped)
	// The stopped session has no live placement, so its recorded settings say
	// which operating system it ran on.
	settings := core.TargetRuntimeSettingsFromTemplate(controller.ResumeCompatibilityConfig().Targets[session.TargetTemplateID])
	session.TargetRuntime = &settings
	session.Target = nil
	source := controller.CommittedRepository(t)
	head := store.TestGit(source, []string{"rev-parse", "HEAD"})
	repo := controller.NetworkCheckpointRepository(session.ID)
	repo.Metadata.BaseCommit, repo.Metadata.HeadCommit = head, head
	input := controller.CheckpointArchiveInput(session.ID, 7, []checkpoint.RepositorySnapshot{repo}, nil)
	archive := controller.WriteCheckpointArchiveInput(t.TempDir(), session.ID, input)
	session.Checkpoint = &archive
	saveAgreementSessionsIn(t, func(config *core.Config) {
		config.Bundles["project"] = store.LocalBundle(source)
	}, session)
	f := startAgreementRuntime(t)
	profile, target := agreementOtherProfile, session.TargetTemplateID
	held := f.holdAccount(profile)

	wantReady(t, "web with stored profile", f.web(session.ID, nil, target))
	wantReady(t, "terminal with stored profile", f.tui(session.ID, nil, target))
	wantRefusal(t, "web preflight", f.web(session.ID, &profile, target), held)
	wantRefusal(t, "terminal preflight", f.tui(session.ID, &profile, target), held)
	wantRefusal(t, "Resume", resumeAnswer(f.state.ResumeSession(t.Context(), request(session, profile, target))), held)

	// Only preflight defaults an omitted profile. Direct Resume launches
	// the requested profile, so a hold on the stored one cannot apply.
	blank := ""
	direct := request(session, blank, target)
	unheld := resumeAnswer(f.state.ResumeSession(t.Context(), direct))
	if unheld.kind != "refused" || !strings.Contains(unheld.words, `unknown profile ""`) {
		t.Fatalf("Resume with blank profile answered %s", unheld)
	}
	held = f.holdAccount(session.LastProfile)
	wantRefusal(t, "web with omitted profile", f.web(session.ID, nil, target), held)
	wantRefusal(t, "terminal with blank profile", f.tui(session.ID, &blank, target), held)
	wantRefusal(t, "Resume with blank profile", resumeAnswer(f.state.ResumeSession(t.Context(), direct)), unheld.words)
}

func parkedResumeRefusal() string { return fmt.Sprintf(parkedResumeFormat, core.MjCommand("move")) }
