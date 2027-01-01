//go:build !darwin

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// loginMoveLog records the login-recovery Moves a fixture's daemon prepared
// and started, in place of the Move controller slice W owns.
type loginMoveLog struct {
	mu       sync.Mutex
	prepared []string
	started  chan string
	// refuse names a destination whose preparation fails.
	refuse map[string]bool
	// begun is every Move the fixture started, by destination.
	begun []string
	// busy makes every preparation find the source working.
	busy bool
	// hold, when set, keeps the next started Move running until it is
	// closed; the Move then fails with holdErr.
	hold    chan struct{}
	holdErr error
	// prepares counts every preparation, refused or not.
	prepares int
	// onPrepare runs inside each preparation, before it answers.
	onPrepare func()
	// deferStart makes the next started Move find work that began after its
	// preparation: the controller's deferred outcome.
	deferStart bool
	// structural names a destination whose preparation is refused for a lasting
	// reason: the typed refusal of a Move that cannot take the session as it is.
	structural map[string]bool
	// outcome, when set, is what the next started Move ends with instead of
	// "completed".
	outcome string
	// superseded makes every preparation find that the worker no longer owes
	// the retry.
	superseded bool
}

func (l *loginMoveLog) moves() loginRecoveryMoves {
	return loginRecoveryMoves{
		prepare: func(_ context.Context, sessionID, profileID string, recovery core.MoveLoginRecovery) (core.MoveSessionRequest, error) {
			l.mu.Lock()
			onPrepare := l.onPrepare
			l.mu.Unlock()
			if onPrepare != nil {
				onPrepare()
			}
			l.mu.Lock()
			defer l.mu.Unlock()
			l.prepares++
			if l.superseded {
				return core.MoveSessionRequest{}, controller.ErrLoginRecoveryMoveSuperseded
			}
			if l.busy {
				return core.MoveSessionRequest{}, controller.ErrLoginRecoveryMoveBusy
			}
			if l.structural[profileID] {
				return core.MoveSessionRequest{}, core.RefusalPrecondition("the environment would change").WithCode(controller.QuotaMoveSafetyRefusal)
			}
			if l.refuse[profileID] {
				return core.MoveSessionRequest{}, fmt.Errorf("Move to %s refused", profileID)
			}
			l.prepared = append(l.prepared, fmt.Sprintf("%s>%s@%d/%s", sessionID, profileID, recovery.CompletedOrdinal, recovery.RejectedLogin))
			return core.MoveSessionRequest{Preparation: core.MovePreparation{OperationID: "move-" + profileID}}, nil
		},
		start: func(_ context.Context, request core.MoveSessionRequest, _ string, admission *core.UpgradeWork) (core.MoveOutcome, error) {
			admission.Release()
			l.mu.Lock()
			l.begun = append(l.begun, request.Preparation.OperationID)
			hold, holdErr, deferred, outcome := l.hold, l.holdErr, l.deferStart, l.outcome
			l.hold, l.holdErr, l.deferStart, l.outcome = nil, nil, false, ""
			l.mu.Unlock()
			l.started <- request.Preparation.OperationID
			if deferred {
				return core.MoveOutcome{Outcome: controller.QuotaMoveDeferred}, nil
			}
			if hold != nil {
				<-hold
				if holdErr != nil {
					return core.MoveOutcome{}, holdErr
				}
			}
			if outcome != "" {
				return core.MoveOutcome{Outcome: outcome}, nil
			}
			return core.MoveOutcome{Outcome: "completed"}, nil
		},
	}
}

func (l *loginMoveLog) startedMoves() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.begun...)
}

// loginFixture is a daemon with a session "one" of a harness whose session
// copies omit the refresh token (Claude, unless the fixture is built for
// another) on profile "alpha", whose last turn failed authentication on the
// login alpha holds.
type loginFixture struct {
	t       *testing.T
	harness core.HarnessKind
	state   *RuntimeState
	reports *async.Mutex[accounts.QuotaReportMap]
	config  core.Config
	moves   *loginMoveLog
	remote  *sessionruntime.RemoteSessionManagerChannels
	// alpha is the failed turn of the session on alpha.
	alpha failedLogin
	// claim replaces the daemon's claim on the session when set.
	claim func(string) claim
	// gate replaces the process's upgrade gate when set.
	gate    *core.Gate
	catalog *profilecatalog.ProfileCatalog
	// discoveryFails makes reading the candidate profiles fail.
	discoveryFails *atomic.Bool
}

// failingCandidatePlacement is the daemon's candidate placement, failing
// while failing is set: what a read of the candidate profiles fails on.
type failingCandidatePlacement struct {
	delegationExports
	failing *atomic.Bool
}

func (p failingCandidatePlacement) CandidatePlacement(host server.CandidateHost) (CandidatePlacing, error) {
	if p.failing.Load() {
		return CandidatePlacing{}, errors.New("the candidate placement is unavailable")
	}
	return p.delegationExports.CandidatePlacement(host)
}

// failedLogin is a turn that failed authentication on a profile's login.
type failedLogin struct {
	profile     string
	token       string
	fingerprint string
	ordinal     uint64
}

const (
	loginFixtureSession = "one"
	loginFixtureModel   = "claude-opus-5-5"
	loginFixtureOrdinal = uint64(9)
)

// loginHarnesses are the harnesses whose failed turns the failover handles.
var loginHarnesses = []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindCodex}

// writeLogin writes home's login of harness with an expired access token that
// carries token and no refresh token, as a session's copy holds it, and returns
// its fingerprint.
func writeLogin(t *testing.T, harness core.HarnessKind, home, token string) string {
	t.Helper()
	var encoded []byte
	if harness == core.HarnessKindCodex {
		encoded = codexLoginFile(t, token, 1_700_000_000_000, "")
	} else {
		var err error
		encoded, err = json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"accessToken": token, "expiresAt": 1}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(core.HarnessAuthenticationMarker(harness, home), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	identity, ok := core.LoginIdentity(harness, encoded).(core.LoginFingerprintAccessToken)
	if !ok {
		t.Fatal("no fingerprint for the login")
	}
	return identity.Value
}

// newLoginFixture builds the daemon: alpha and each destination are Claude
// profiles that offer the session's model, and each destination has quota.
func newLoginFixture(t *testing.T, destinations ...string) *loginFixture {
	t.Helper()
	return newLoginFixtureFor(t, core.HarnessKindClaude, destinations...)
}

// newLoginFixtureFor is newLoginFixture for the profiles and session of harness.
func newLoginFixtureFor(t *testing.T, harness core.HarnessKind, destinations ...string) *loginFixture {
	t.Helper()
	return newLoginFixtureForWhereDiscoveryFails(t, harness, nil, destinations...)
}

// newLoginFixtureWhereDiscoveryFails is newLoginFixture whose catalog fails
// the model discovery of each profile in failing, as a probe that cannot run
// does: the catalog keeps the failure and retries it on its own.
func newLoginFixtureWhereDiscoveryFails(t *testing.T, failing []string, destinations ...string) *loginFixture {
	t.Helper()
	return newLoginFixtureForWhereDiscoveryFails(t, core.HarnessKindClaude, failing, destinations...)
}

func newLoginFixtureForWhereDiscoveryFails(t *testing.T, harness core.HarnessKind, failing []string, destinations ...string) *loginFixture {
	t.Helper()
	root := t.TempDir()
	config := core.DefaultConfig()
	config.Targets["local"] = controller.ResumeCompatibilityConfig().Targets["ssh-bare"]
	// The worker's authentication retry the failover carries runs without Jev.
	config.Jev.Enabled = false
	for _, id := range append([]string{"alpha"}, destinations...) {
		home := filepath.Join(root, id)
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		config.Profiles[id] = core.NewHarnessProfile(harness, home)
		if id != "alpha" && harness == core.HarnessKindCodex {
			// A Codex profile with no login is not a candidate. Claude's
			// destinations hold none and stay candidates.
			if err := os.WriteFile(core.HarnessAuthenticationMarker(harness, home), codexLoginFile(t, id+"-token", 4_102_444_800_000, ""), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	alphaLogin := failedLogin{profile: "alpha", token: "alpha-expired-token", ordinal: loginFixtureOrdinal}
	alphaLogin.fingerprint = writeLogin(t, harness, config.Profiles["alpha"].Home, alphaLogin.token)
	session := runtimeTestSession(loginFixtureSession, core.DefaultWorkspaceID, core.SessionStateRunning)
	session.HarnessKind = harness
	session.LastProfile = "alpha"
	session.Target = quotaChildPlacement(session.ID)
	session.ProjectDirectory = &root
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: loaded})
	// Closing the gate ends the worker-upgrade supervisor, so a test in a
	// synctest bubble can finish.
	t.Cleanup(state.sessionGateField.Close)
	model := loginFixtureModel
	probe := func(id string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			if slices.Contains(failing, id) {
				return core.ProfileConfig{}, errors.New("the harness could not be started")
			}
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: 1}, nil
		}
	}
	// The catalog's background loops end with the test, so a test in a
	// synctest bubble can finish.
	catalogContext, stopCatalog := context.WithCancel(t.Context())
	t.Cleanup(stopCatalog)
	catalog := profilecatalog.BuildProfileCatalog(catalogContext, probe, func(profile string, _ string) profilecatalog.ProbeRun {
		return probe(profile)
	})
	catalog.SyncNow(t.Context(), &config)
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("catalog already installed")
	}
	now := core.EpochMillis() / 1000
	reset, duration := now+86400, int64(604800)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	reports := accounts.QuotaReportMap{}
	for _, id := range append([]string{"alpha"}, destinations...) {
		percent := uint8(60)
		profile := config.Profiles[id]
		request := accounts.QuotaRefreshRequestForProfile(id, &profile, cwd)
		report := wiretypes.ProfileQuota{ProfileID: id, Harness: harness, Windows: []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &percent, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}}, RefreshedAtEpochSeconds: uint64(now)}
		reports[id] = accounts.QuotaReportPublication{CacheIdentity: request.CacheIdentity(), Report: &report}
	}
	guarded := async.NewMutex(reports)
	discoveryFails := new(atomic.Bool)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, failingCandidatePlacement{delegationExports: delegationExports{state}, failing: discoveryFails})
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.withQuotaReports(guarded)
	backend = backend.WithRejectedLogins(state.rejectedLogins)
	state.installReportBackend(&backend)
	log := &loginMoveLog{started: make(chan string, 8), refuse: map[string]bool{}}
	state.loginMoves = log.moves()
	if config.QuotaRecoveryEnabled() {
		t.Fatal("the failover must not need quota recovery (Jev) to be on")
	}
	log.structural = map[string]bool{}
	return &loginFixture{t: t, harness: harness, state: state, reports: guarded, config: config, moves: log, remote: continuationRemote(t), alpha: alphaLogin, catalog: catalog, discoveryFails: discoveryFails}
}

// fail writes profile's login with token and returns the failed turn.
func (f *loginFixture) fail(profile, token string, ordinal uint64) failedLogin {
	f.t.Helper()
	return failedLogin{profile: profile, token: token, ordinal: ordinal, fingerprint: writeLogin(f.t, f.harness, f.config.Profiles[profile].Home, token)}
}

// refuse is what a credential reconciliation of the failed turn concludes
// when it finds the login unchanged and the worker still owes its retry:
// the failure verdict is Refused.
func (f *loginFixture) refuse(turn failedLogin) {
	f.t.Helper()
	profile := f.config.Profiles[turn.profile]
	login, err := os.ReadFile(core.HarnessAuthenticationMarker(f.harness, profile.Home))
	if err != nil {
		f.t.Fatal(err)
	}
	fingerprint := turn.fingerprint
	cause := &core.CredentialSyncCause{SessionID: loginFixtureSession, Ordinal: turn.ordinal, Reason: core.CredentialSyncReasonAuthenticationFailure, LoginFingerprint: &fingerprint}
	snapshot := core.LoginIdentity(f.harness, login)
	// Only Claude's sync reads the locked access token; Codex's outcome names
	// the failed token through the staged login alone.
	var current *string
	if f.harness == core.HarnessKindClaude {
		current = &fingerprint
	}
	result := core.CredentialSyncResult{ProfileID: turn.profile, Trigger: cause, Outcomes: []core.CredentialSyncOutcome{{
		SessionID: loginFixtureSession, UnchangedLogin: snapshot, CurrentAccessToken: current,
		Actions: []core.CredentialSyncAction{}, StepFailures: []core.StepFailure{},
	}}}
	registry := f.state.rejectedLogins.Lock()
	registry.Accept(turn.profile, cause)
	registry.Observe(&result, &profile)
	publication := core.NewWorkerPublication(&fingerprint, &fingerprint, turn.ordinal)
	registry.ObserveWorker(turn.profile, loginFixtureSession, &publication)
	f.state.rejectedLogins.Unlock()
}

// grant records a daemon grant check of the profile that covered the failed
// login, as the policy does when a check's result arrives.
func (f *loginFixture) grant(turn failedLogin, check accounts.GrantCheck) {
	f.t.Helper()
	reports := f.reports.Lock()
	publication := (*reports)[turn.profile]
	publication.ObserveGrant(turn.profile, f.harness, check, map[string]struct{}{turn.fingerprint: {}})
	(*reports)[turn.profile] = publication
	f.reports.Unlock()
	// The policy notes the publication; so does this.
	f.state.noteLoginEvidence()
}

// quota sets what the profile's last quota reading shows.
func (f *loginFixture) quota(profile string, remaining uint8) {
	f.t.Helper()
	reports := f.reports.Lock()
	publication := (*reports)[profile]
	report := *publication.Report
	report.Windows = []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &remaining, ResetsAtEpochSeconds: report.Windows[0].ResetsAtEpochSeconds, DurationSeconds: report.Windows[0].DurationSeconds}}
	publication.Report = &report
	(*reports)[profile] = publication
	f.reports.Unlock()
	f.state.noteLoginEvidence()
}

// moveSession records that the session now runs on profile.
func (f *loginFixture) moveSession(profile string) {
	f.t.Helper()
	record := withOwner(f.state, func(owner *runtimeStateOwner) core.SessionRecord {
		record, _ := owner.controller().State.Sessions.Get(loginFixtureSession)
		record.LastProfile = profile
		owner.controller().State.Sessions.Insert(loginFixtureSession, record)
		return record
	})
	if err := store.SaveSession(&record); err != nil {
		f.t.Fatal(err)
	}
}

// view is the session's view after the failed turn: connected, on a worker
// that offers login-recovery Moves, still owing its authentication retry.
func (f *loginFixture) view(turn failedLogin) client.ManagedSessionView {
	return loginViewForHarness(f.harness, turn)
}

// loginViewFor is the view of a Claude session after turn failed.
func loginViewFor(turn failedLogin) client.ManagedSessionView {
	return loginViewForHarness(core.HarnessKindClaude, turn)
}

// loginViewForHarness is the view of a session of harness after turn failed,
// on the oldest worker that can carry its retry through a Move.
func loginViewForHarness(harness core.HarnessKind, turn failedLogin) client.ManagedSessionView {
	view := continuationTestView(loginFixtureSession, true)
	operational := view.Snapshot.Operational.Mut()
	protocol := harness.LoginRecoveryMoveProtocol()
	operational.RelayProtocolVersion = &protocol
	operational.Config = map[string]string{"model": loginFixtureModel}
	fingerprint := turn.fingerprint
	operational.AuthenticationRetryIntent = &fingerprint
	native := "native-one"
	operational.NativeSessionID = &native
	outcome := view.Snapshot.Materialized.LastTurnOutcome
	code := "Authentication required"
	outcome.CompletedOrdinal = turn.ordinal
	outcome.CommandID = fmt.Sprintf("turn-%d", turn.ordinal)
	operational.Continuation.CompletedCommandID = &outcome.CommandID
	operational.Continuation.UserCommandID = &outcome.CommandID
	operational.TurnCompletion = &core.TurnCompletion{CommandID: outcome.CommandID, CompletedOrdinal: turn.ordinal}
	outcome.Outcome = core.TurnOutcomeKindCompleted{StopReason: "error"}
	outcome.Diagnostic = &core.TurnDiagnostic{Message: "Authentication required", Code: &code, LoginFingerprint: &fingerprint}
	return view
}

// withoutIntent is view once the worker no longer owes the retry.
func withoutIntent(view client.ManagedSessionView) client.ManagedSessionView {
	view.Snapshot.Operational.Mut().AuthenticationRetryIntent = nil
	return view
}

// run starts the continuation service against the fixture's daemon and
// publishes view to it.
func (f *loginFixture) run(view client.ManagedSessionView) (publish func(client.ManagedSessionView)) {
	f.t.Helper()
	environment := continuationEnvironment(f.remote)
	environment.profile = func(id string) (string, bool) {
		record, found := f.state.SessionRecord(id)
		return record.LastProfile, found
	}
	environment.login = f.state.loginSeams()
	if f.claim != nil {
		environment.login.claim = f.claim
	}
	cancellation, cancel := context.WithCancel(f.t.Context())
	gate := f.gate
	if gate == nil {
		gate = core.UpgradeGate()
	}
	updates, task := spawnWithGate(environment, *f.remote.Updates, cancellation, gate)
	f.t.Cleanup(func() {
		cancel()
		if result, err := task.Join(context.Background()); err != nil || result.Err != nil {
			f.t.Errorf("the continuation service ended with %v / %v", err, result.Err)
		}
		if err := f.remote.Shutdown.Shutdown(context.Background()); err != nil {
			f.t.Errorf("shut the session manager down: %v", err)
		}
	})
	go func() {
		for {
			if _, ok := updates.Recv(cancellation); !ok {
				return
			}
		}
	}()
	publish = func(view client.ManagedSessionView) {
		f.t.Helper()
		if err := f.remote.Publisher.Publish(f.t.Context(), loginFixtureSession, view); err != nil {
			f.t.Fatal(err)
		}
	}
	publish(view)
	return publish
}

// awaitMove waits for the next Move the daemon started.
func (f *loginFixture) awaitMove() (string, bool) {
	f.t.Helper()
	select {
	case operation := <-f.moves.started:
		return operation, true
	case <-time.After(3 * time.Second):
		return "", false
	}
}

// loginSettle is how long the service gets to act on what it was told before
// a test says it did nothing.
const loginSettle = 400 * time.Millisecond

// requireNoMove fails when a Move starts or is prepared within loginSettle.
func (f *loginFixture) requireNoMove(why string) {
	f.t.Helper()
	f.moves.mu.Lock()
	before := len(f.moves.prepared)
	f.moves.mu.Unlock()
	select {
	case operation := <-f.moves.started:
		f.t.Fatalf("%s: the session was moved (%s)", why, operation)
	case <-time.After(loginSettle):
	}
	f.moves.mu.Lock()
	defer f.moves.mu.Unlock()
	if len(f.moves.prepared) != before {
		f.t.Fatalf("%s: a Move was prepared: %v", why, f.moves.prepared[before:])
	}
}

// requireNoMoveStarted fails when a Move starts within loginSettle. Unlike
// requireNoMove it allows preparations.
func (f *loginFixture) requireNoMoveStarted(why string) {
	f.t.Helper()
	select {
	case operation := <-f.moves.started:
		f.t.Fatalf("%s: the session was moved (%s)", why, operation)
	case <-time.After(loginSettle):
	}
}

// blockedReports drains what the failover owner reported as blocked, as
// "profile:session,session" in order.
func (f *loginFixture) blockedReports() []string {
	var reports []string
	for {
		update, ok, _ := f.state.loginBlockedFeed.TryRecv()
		if !ok {
			return reports
		}
		line := update.profile + ":"
		for index, session := range update.sessions {
			if index > 0 {
				line += ","
			}
			line += session
		}
		reports = append(reports, line)
	}
}

// awaitBlocked waits for the next blocked report.
func (f *loginFixture) awaitBlocked() string {
	f.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if reports := f.blockedReports(); len(reports) > 0 {
			return reports[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Fatal("no blocked report arrived")
	return ""
}

func (f *loginFixture) requireOneMove(destination string, turn failedLogin) {
	f.t.Helper()
	operation, ok := f.awaitMove()
	if !ok {
		f.t.Fatal("no login-recovery Move was started")
	}
	if operation != "move-"+destination {
		f.t.Fatalf("the Move went to %s, want %s", operation, destination)
	}
	want := fmt.Sprintf("%s>%s@%d/%s", loginFixtureSession, destination, turn.ordinal, turn.fingerprint)
	f.moves.mu.Lock()
	prepared := append([]string(nil), f.moves.prepared...)
	f.moves.mu.Unlock()
	if len(prepared) != 1 || prepared[0] != want {
		f.t.Fatalf("prepared = %v, want [%s]", prepared, want)
	}
}

// preparations is how many Move preparations the daemon made.
func (f *loginFixture) preparations() int {
	f.moves.mu.Lock()
	defer f.moves.mu.Unlock()
	return f.moves.prepares
}

// sleepUntil advances the bubble's clock to d after start and lets the service
// act on it.
func sleepUntil(start time.Time, d time.Duration) {
	time.Sleep(d - time.Since(start))
	synctest.Wait()
}

// Today a session whose login the provider refused for good is left to wait
// for the user: nothing moves it to the healthy profile next to it.
func TestAConfirmedExpiredLoginMovesTheSessionToAHealthyProfile(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	for _, harness := range loginHarnesses {
		// Both kinds of final evidence: a refused renewal, and an expired
		// login with no refresh token to renew it.
		for _, cause := range []string{accounts.GrantCauseRefused, accounts.GrantCauseExpired} {
			t.Run(string(harness)+"/"+cause, func(t *testing.T) {
				f := newLoginFixtureFor(t, harness, "bravo")
				f.refuse(f.alpha)
				f.grant(f.alpha, accounts.GrantCheckFailed{Cause: cause, Detail: "the login cannot be renewed"})
				view := f.view(f.alpha)
				publish := f.run(view)
				f.requireOneMove("bravo", f.alpha)
				// The same failed turn, seen again, is not decided again.
				publish(view)
				f.state.noteLoginEvidence()
				f.requireNoMove("a second view of the same failed turn")
				if got := f.moves.startedMoves(); len(got) != 1 {
					t.Fatalf("started Moves = %v, want one", got)
				}
			})
		}
	}
}

// A view that comes while the Move is starting is not lost: here the user
// cancels the turn, the worker withdraws its retry, and the Move is refused
// as superseded. The entry ends on that view, so the next failure of the
// turn is decided afresh instead of being swallowed by a stale entry.
func TestAViewThatEndsTheRetryWhileTheMoveStartsEndsTheFailover(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	release := make(chan struct{})
	f.moves.mu.Lock()
	f.moves.hold, f.moves.holdErr = release, controller.ErrLoginRecoveryMoveSuperseded
	f.moves.mu.Unlock()
	view := f.view(f.alpha)
	publish := f.run(view)
	if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
		t.Fatalf("started Move = %q (%v), want move-bravo", operation, ok)
	}
	publish(withoutIntent(f.view(f.alpha)))
	// The service takes the view in while the Move still runs.
	time.Sleep(loginSettle)
	close(release)
	f.requireNoMove("the worker no longer owes the retry")
	// Had the entry outlived the withdrawn retry, it would swallow this view
	// of the same binding; ended, the view opens a fresh decision.
	publish(view)
	if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
		t.Fatalf("started Move = %q (%v), want a fresh move-bravo", operation, ok)
	}
}

// A session found working is neither blocked nor retried while its work
// runs: the first view whose work has ended decides again.
func TestABusySessionIsDecidedAgainWhenItsWorkEnds(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.moves.mu.Lock()
	f.moves.busy = true
	f.moves.mu.Unlock()
	working := f.view(f.alpha)
	working.Snapshot.Operational.Mut().BackgroundCommands = []core.BackgroundCommand{{ID: "task", StartedAtMs: 1_000}}
	if !working.Snapshot.Operational.Get().MoveWorkInFlight(core.MovePurposeLoginRecovery) {
		t.Fatal("the fixture's background command is not work in flight")
	}
	publish := f.run(working)
	f.requireNoMove("the session is working")
	if got := f.blockedReports(); len(got) != 0 {
		t.Fatalf("a working session was reported blocked: %v", got)
	}
	// Another view while the work still runs decides nothing.
	stillWorking := f.view(f.alpha)
	stillWorking.Snapshot.Operational.Mut().BackgroundCommands = []core.BackgroundCommand{{ID: "task", StartedAtMs: 1_000}, {ID: "task-2", StartedAtMs: 2_000}}
	publish(stillWorking)
	f.requireNoMove("the session is still working")
	f.moves.mu.Lock()
	f.moves.busy = false
	f.moves.mu.Unlock()
	publish(f.view(f.alpha))
	f.requireOneMove("bravo", f.alpha)
}

// A -> B -> A is impossible: once the session is on bravo and bravo's login is
// refused too, alpha is not a destination, whatever its cached quota shows.
func TestAFailedOverSessionNeverMovesBackToTheRefusedProfile(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	publish := f.run(f.view(f.alpha))
	f.requireOneMove("bravo", f.alpha)
	f.blockedReports()

	f.moveSession("bravo")
	bravo := f.fail("bravo", "bravo-expired-token", loginFixtureOrdinal+1)
	f.refuse(bravo)
	f.grant(bravo, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	publish(f.view(bravo))
	f.requireNoMove("bravo's login is refused and alpha's renewal was refused")
	if got := f.awaitBlocked(); got != "bravo:one" {
		t.Fatalf("blocked report = %q, want bravo:one", got)
	}
}

// Nothing authorizes a failover except all of: the reconciliation refusing
// the current login, the daemon's renewal refused for good, and the worker
// still owing the retry.
func TestAnUnconfirmedLoginIsNotFailedOver(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	refusedForGood := accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused}
	for _, scenario := range []struct {
		name  string
		setup func(f *loginFixture) client.ManagedSessionView
	}{
		{"the daemon's renewal delivered a fresh login", func(f *loginFixture) client.ManagedSessionView {
			// Concurrent renewal: the login on disk is no longer the failed one.
			f.refuse(f.alpha)
			f.grant(f.alpha, refusedForGood)
			f.fail("alpha", "alpha-renewed-token", loginFixtureOrdinal)
			f.grant(f.alpha, accounts.GrantCheckRenewed{})
			return f.view(f.alpha)
		}},
		{"a stale refusal while the login was replaced", func(f *loginFixture) client.ManagedSessionView {
			f.refuse(f.alpha)
			f.grant(f.alpha, refusedForGood)
			f.fail("alpha", "alpha-renewed-token", loginFixtureOrdinal)
			return f.view(f.alpha)
		}},
		{"the renewal failed transiently", func(f *loginFixture) client.ManagedSessionView {
			f.refuse(f.alpha)
			f.grant(f.alpha, accounts.GrantCheckFailed{Cause: "refresh"})
			return f.view(f.alpha)
		}},
		{"the login source was unreadable", func(f *loginFixture) client.ManagedSessionView {
			f.refuse(f.alpha)
			f.grant(f.alpha, accounts.GrantCheckFailed{Cause: "login_source"})
			return f.view(f.alpha)
		}},
		{"the renewal waits with no due time", func(f *loginFixture) client.ManagedSessionView {
			f.refuse(f.alpha)
			f.grant(f.alpha, accounts.GrantCheckWaiting{})
			return f.view(f.alpha)
		}},
		{"the renewal was deferred by a handoff", func(f *loginFixture) client.ManagedSessionView {
			f.refuse(f.alpha)
			f.grant(f.alpha, accounts.GrantCheckDeferred{})
			return f.view(f.alpha)
		}},
		{"the reconciliation has not concluded", func(f *loginFixture) client.ManagedSessionView {
			f.grant(f.alpha, refusedForGood)
			return f.view(f.alpha)
		}},
		{"the renewal was not refused", func(f *loginFixture) client.ManagedSessionView {
			f.refuse(f.alpha)
			return f.view(f.alpha)
		}},
		{"the worker no longer owes the retry", func(f *loginFixture) client.ManagedSessionView {
			f.refuse(f.alpha)
			f.grant(f.alpha, refusedForGood)
			return withoutIntent(f.view(f.alpha))
		}},
		{"the worker cannot carry the retry through a Move", func(f *loginFixture) client.ManagedSessionView {
			f.refuse(f.alpha)
			f.grant(f.alpha, refusedForGood)
			view := f.view(f.alpha)
			// Claude's retry is carried from 137, Codex's from 138: a Codex
			// worker at 137 names its login by a file hash the retry cannot
			// be bound to.
			older := core.RelayLoginRecoveryMoveProtocol - 1
			if f.harness == core.HarnessKindCodex {
				older = core.RelayCodexTokenIdentityProtocol - 1
			}
			view.Snapshot.Operational.Mut().RelayProtocolVersion = &older
			return view
		}},
	} {
		for _, harness := range loginHarnesses {
			t.Run(string(harness)+"/"+scenario.name, func(t *testing.T) {
				f := newLoginFixtureFor(t, harness, "bravo")
				f.run(scenario.setup(f))
				f.requireNoMove(scenario.name)
			})
		}
	}
}

// A transient failure is not a verdict: the session waits for the renewal's
// refusal to become final, and moves when it does.
func TestATransientRenewalFailureWaitsForTheFinalRefusal(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	for _, harness := range loginHarnesses {
		t.Run(string(harness), func(t *testing.T) {
			f := newLoginFixtureFor(t, harness, "bravo")
			f.refuse(f.alpha)
			f.grant(f.alpha, accounts.GrantCheckFailed{Cause: "refresh"})
			f.run(f.view(f.alpha))
			f.requireNoMove("a transient renewal failure")
			f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
			f.requireOneMove("bravo", f.alpha)
		})
	}
}

// With no healthy destination the session settles: one report, no Move, no
// retry. It moves when a profile becomes healthy, and is freed when the login
// is replaced.
func TestWithNoHealthyProfileTheSessionSettlesBlockedAndMovesWhenOneRecovers(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	for _, harness := range loginHarnesses {
		t.Run(string(harness), func(t *testing.T) {
			f := newLoginFixtureFor(t, harness, "bravo")
			f.quota("bravo", 0)
			f.refuse(f.alpha)
			f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
			f.run(f.view(f.alpha))
			if got := f.awaitBlocked(); got != "alpha:one" {
				t.Fatalf("blocked report = %q, want alpha:one", got)
			}
			f.requireNoMove("no profile has quota")
			if extra := f.blockedReports(); len(extra) != 0 {
				t.Fatalf("a settled session reported again: %v", extra)
			}
			f.quota("bravo", 60)
			f.requireOneMove("bravo", f.alpha)
			if got := f.awaitBlocked(); got != "alpha:" {
				t.Fatalf("blocked report after the Move = %q, want alpha with none", got)
			}
		})
	}
}

func TestANewLoginFreesABlockedSession(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	for _, harness := range loginHarnesses {
		t.Run(string(harness), func(t *testing.T) {
			f := newLoginFixtureFor(t, harness, "bravo")
			f.quota("bravo", 0)
			f.refuse(f.alpha)
			f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
			f.run(f.view(f.alpha))
			if got := f.awaitBlocked(); got != "alpha:one" {
				t.Fatalf("blocked report = %q, want alpha:one", got)
			}
			// The user signs in again: the renewal succeeds on the new login.
			f.fail("alpha", "alpha-new-token", loginFixtureOrdinal)
			f.grant(f.alpha, accounts.GrantCheckWaiting{DueAtMs: new(int64)})
			if got := f.awaitBlocked(); got != "alpha:" {
				t.Fatalf("blocked report after the new login = %q, want alpha with none", got)
			}
			f.quota("bravo", 60)
			f.requireNoMove("the login was replaced")
		})
	}
}

// A cancellation or a newer turn ends what the worker owes: the failover is
// dropped at once.
func TestAnEndedRetryIntentEndsTheFailover(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.quota("bravo", 0)
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	view := f.view(f.alpha)
	publish := f.run(view)
	if got := f.awaitBlocked(); got != "alpha:one" {
		t.Fatalf("blocked report = %q, want alpha:one", got)
	}
	publish(withoutIntent(f.view(f.alpha)))
	if got := f.awaitBlocked(); got != "alpha:" {
		t.Fatalf("blocked report after the cancellation = %q, want alpha with none", got)
	}
	f.quota("bravo", 60)
	f.requireNoMove("the worker no longer owes the retry")
}

// A Move, or another lifecycle operation, that owns the session defers the
// failover until it ends.
func TestAFailoverWaitsForTheOperationThatOwnsTheSession(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	var owned atomic.Bool
	owned.Store(true)
	f.claim = func(string) claim {
		if owned.Load() {
			return claimMove
		}
		return claimAllowed
	}
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.run(f.view(f.alpha))
	f.requireNoMove("a Move owns the session")
	owned.Store(false)
	f.requireOneMove("bravo", f.alpha)
}

// After a daemon restart the failover is rebuilt from the fresh worker views
// and the failed turn's re-accepted reconciliation: until then the verdict is
// not Refused, and nothing moves.
func TestAfterARestartTheFailoverWaitsForTheFailedTurnToBeReaccepted(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	// The restarted daemon's renewal is refused again at once, but its
	// registry holds nothing about the failed turn.
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	view := f.view(f.alpha)
	f.run(view)
	f.requireNoMove("the failed turn was not accepted by the restarted daemon")

	// The delegation feed observes the connected session's failed turn, as it
	// does for every session on connect, and the reconciliation concludes.
	observation, ok := sessionruntime.DelegationObservationFromView(&view)
	if !ok || observation.Outcome == nil {
		t.Fatal("the failed turn is not observable from the session's view")
	}
	credentials := core.CredentialSyncHandle{Targets: async.NewWatchCell([]core.CredentialSyncTarget{}), Triggers: async.NewUnbounded[core.SyncTrigger]()}
	var tracker CredentialSyncSignalTracker
	scheduleObservedCredentialSyncs(&tracker, &credentials, f.state.rejectedLogins, loginFixtureSession, "alpha", observation)
	trigger, ok, _ := credentials.Triggers.TryRecv()
	if !ok || trigger.Cause == nil || trigger.Cause.Ordinal != f.alpha.ordinal {
		t.Fatalf("the failed turn was not reconciled again: %#v", trigger)
	}
	f.refuse(f.alpha)
	f.requireOneMove("bravo", f.alpha)
}

// A profile whose login the provider refused is not a candidate, however
// fresh its cached quota is, and it is one again as soon as its login changes:
// the refusal is checked against the login the profile holds now, so a
// renewal or a new sign-in never leaves a stale hold behind.
func TestARefusedProfileIsNotACandidateUntilItsLoginChanges(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	for _, harness := range loginHarnesses {
		t.Run(string(harness), func(t *testing.T) {
			f := newLoginFixtureFor(t, harness, "bravo")
			f.refuse(f.alpha)
			f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
			backend := f.state.quotaReportBackend()
			offered := func() []string {
				t.Helper()
				candidates, err := backend.SessionProfileCandidates(t.Context(), server.CandidateHost{SessionID: loginFixtureSession}, server.SessionProfileFilter{Harnesses: []core.HarnessKind{harness}})
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, candidate := range candidates.Offered {
					ids = append(ids, candidate.ProfileID)
				}
				slices.Sort(ids)
				return ids
			}
			if reason, refused := backend.accountRefusal("alpha"); !refused || reason.English() == "" {
				t.Fatalf("alpha is not refused as an account: %q", reason.English())
			}
			if got := offered(); !slices.Equal(got, []string{"bravo"}) {
				t.Fatalf("offered = %v, want [bravo]", got)
			}
			// The user signs in again before any grant check runs.
			f.fail("alpha", "alpha-new-token", loginFixtureOrdinal)
			if _, refused := backend.accountRefusal("alpha"); refused {
				t.Fatal("alpha is still refused after its login changed")
			}
			if got := offered(); !slices.Equal(got, []string{"alpha", "bravo"}) {
				t.Fatalf("offered after the new login = %v, want [alpha bravo]", got)
			}
		})
	}
}

// reservations is how many destination reservations the daemon's quota
// scheduler holds or has committed.
func (f *loginFixture) reservations() int {
	total := 0
	for _, placements := range f.state.quotaTelemetry.Snapshot().RecentPlacements {
		total += len(placements)
	}
	return total
}

// The user signs in again while the Move is prepared. The worker still
// publishes the old retry intent until the new login reaches it, so the
// controller's own checks pass: only the daemon's facts can stop the Move.
func TestALoginReplacedWhileTheMoveIsPreparedDoesNotStartTheMove(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	for _, harness := range loginHarnesses {
		t.Run(string(harness), func(t *testing.T) {
			f := newLoginFixtureFor(t, harness, "bravo")
			f.refuse(f.alpha)
			f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
			var replaced atomic.Bool
			f.moves.mu.Lock()
			f.moves.onPrepare = func() {
				if replaced.CompareAndSwap(false, true) {
					f.fail("alpha", "alpha-new-token", loginFixtureOrdinal)
				}
			}
			f.moves.mu.Unlock()
			f.run(f.view(f.alpha))
			f.requireNoMoveStarted("the login was replaced while the Move was prepared")
			if !replaced.Load() {
				t.Fatal("the Move was never prepared")
			}
			if got := f.reservations(); got != 0 {
				t.Fatalf("reservations held after the Move was dropped = %d", got)
			}
			if got := f.blockedReports(); len(got) != 0 {
				t.Fatalf("a session on a usable login was reported blocked: %v", got)
			}
		})
	}
}

// Work that starts after the Move was prepared makes the controller defer the
// Move, which is not a failure and not a person's cancellation: the failover
// waits, nothing is blocked, and it moves when the session's input changes
// (here the worker reconnects).
func TestAMoveDeferredByWorkThatStartedAfterPreparationWaitsForAChange(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.moves.mu.Lock()
	f.moves.deferStart = true
	f.moves.mu.Unlock()
	publish := f.run(f.view(f.alpha))
	if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
		t.Fatalf("started Move = %q (%v), want move-bravo", operation, ok)
	}
	// The view the decision read shows no work: nothing is decided again on it.
	f.requireNoMove("the same view that the deferred Move was decided on")
	if got := f.reservations(); got != 0 {
		t.Fatalf("reservations held after the deferred Move = %d", got)
	}
	if got := f.blockedReports(); len(got) != 0 {
		t.Fatalf("a deferred Move was reported blocked: %v", got)
	}
	reconnected := f.view(f.alpha)
	reconnected.ConnectionGeneration++
	publish(reconnected)
	if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
		t.Fatalf("started Move = %q (%v), want move-bravo after the worker reconnected", operation, ok)
	}
}

// Discovering the destinations and preparing the Move can take long and a
// handoff cancels them, so they hold no upgrade admission. A handoff that
// begins before the Move starts leaves the session owed, not failed or
// blocked, and it moves once the gate admits work again.
func TestTheFailoverPreparesOutsideTheUpgradeAdmissionAndYieldsToAHandoff(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.gate = core.NewGate()
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	var held atomic.Value
	f.moves.mu.Lock()
	f.moves.onPrepare = func() {
		held.Store(f.gate.ActiveLabels())
		f.gate.BeginDraining()
	}
	f.moves.mu.Unlock()
	f.run(f.view(f.alpha))
	f.requireNoMoveStarted("a handoff is waiting")
	if labels, _ := held.Load().([]string); len(labels) != 0 {
		t.Fatalf("the admission was held while the Move was prepared: %v", labels)
	}
	if got := f.reservations(); got != 0 {
		t.Fatalf("reservations held while the handoff waits = %d", got)
	}
	if got := f.blockedReports(); len(got) != 0 {
		t.Fatalf("a handoff blocked the session: %v", got)
	}
	f.moves.mu.Lock()
	f.moves.onPrepare = nil
	prepares := f.moves.prepares
	f.moves.mu.Unlock()
	if prepares != 1 {
		t.Fatalf("preparations while the handoff waits = %d, want 1", prepares)
	}
	f.gate.ExpireDrainForTest()
	if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
		t.Fatalf("started Move = %q (%v), want move-bravo once the gate admits work", operation, ok)
	}
}

// A blocker the Move's execution refuses on, such as a foreign checkpoint
// barrier, is not work that ends on its own: the failover decides again only
// on a view that came after the one it read and that the execution would
// accept. The same view, or another that still holds the barrier, retries
// nothing.
func TestABusyMoveWaitsForANewerViewThatCanRun(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.moves.mu.Lock()
	f.moves.busy = true
	f.moves.mu.Unlock()
	barrier := "another checkpoint"
	held := f.view(f.alpha)
	held.Snapshot.Operational.Mut().CheckpointBarrier = &barrier
	if held.Snapshot.Operational.Get().MoveWorkInFlight(core.MovePurposeLoginRecovery) {
		t.Fatal("a foreign barrier is not work in flight")
	}
	if held.Snapshot.Operational.Get().SafeToMove(core.HarnessKindClaude, core.MovePurposeLoginRecovery) {
		t.Fatal("a foreign barrier does not stop the Move")
	}
	publish := f.run(held)
	prepares := func() int {
		f.moves.mu.Lock()
		defer f.moves.mu.Unlock()
		return f.moves.prepares
	}
	f.requireNoMoveStarted("the barrier is held")
	if got := prepares(); got != 1 {
		t.Fatalf("preparations on the view that holds the barrier = %d, want 1", got)
	}
	stillHeld := f.view(f.alpha)
	stillHeld.Snapshot.Operational.Mut().CheckpointBarrier = &barrier
	publish(stillHeld)
	f.requireNoMoveStarted("a newer view still holds the barrier")
	if got := prepares(); got != 1 {
		t.Fatalf("preparations after a newer view that holds the barrier = %d, want 1", got)
	}
	f.moves.mu.Lock()
	f.moves.busy = false
	f.moves.mu.Unlock()
	publish(f.view(f.alpha))
	if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
		t.Fatalf("started Move = %q (%v), want move-bravo once the barrier cleared", operation, ok)
	}
}

// Candidate discovery that fails is not an absence of destinations: the
// session is not blocked. It backs off, and the catalog publishing again is
// read when the backoff ends, not before: a change of the destinations is not
// a change of the session.
func TestASessionIsNotBlockedWhileTheCandidateProfilesCannotBeRead(t *testing.T) {
	isolatedStoreInBubble(t, quotaTestsModule, func(t *testing.T) {
		f := newLoginFixture(t, "bravo")
		f.refuse(f.alpha)
		f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
		f.discoveryFails.Store(true)
		start := time.Now()
		f.run(f.view(f.alpha))
		f.requireNoMove("the candidate profiles cannot be read")
		if got := f.blockedReports(); len(got) != 0 {
			t.Fatalf("a failed discovery blocked the session: %v", got)
		}
		f.discoveryFails.Store(false)
		before := f.catalog.Revision()
		// Any configuration the catalog adopts anew is a publication.
		changed := f.config
		changed.Jev.Enabled = true
		f.catalog.Sync(&changed)
		if f.catalog.Revision() == before {
			t.Fatal("the catalog did not publish")
		}
		sleepUntil(start, 20*time.Second)
		f.requireNoMove("the backoff has not ended")
		sleepUntil(start, 31*time.Second)
		f.requireOneMove("bravo", f.alpha)
	})
}

// fakeLogin is the failover's seams with no daemon behind them, for the tests
// of its waiting rules on a fake clock: what a decision reads is the input it
// is handed, and what it ends with is what move answers.
type fakeLogin struct {
	mu      sync.Mutex
	moves   []loginDecisionInput
	move    func(input loginDecisionInput) (loginMoveResult, error)
	blocked []string
	// stamp is the evidence the decisions read; a test advances it.
	stamp atomic.Uint64
	// confirm replaces the confirmation, which confirms, when set.
	confirm func(ctx context.Context, id string, input loginDecisionInput) (loginConfirmation, error)
}

func (l *fakeLogin) seams() *loginSeams {
	confirm := func(context.Context, string, loginDecisionInput) (loginConfirmation, error) {
		return loginConfirmation{kind: loginConfirmed}, nil
	}
	if l.confirm != nil {
		confirm = l.confirm
	}
	return &loginSeams{
		claim:    func(string) claim { return claimAllowed },
		evidence: func() loginEvidenceStamp { return loginEvidenceStamp{events: l.stamp.Load()} },
		harness:  func(string) (core.HarnessKind, bool) { return core.HarnessKindClaude, true },
		confirm:  confirm,
		move: func(_ context.Context, _ string, input loginDecisionInput, _ func() (*core.UpgradeWork, error), _ func() bool) (loginMoveResult, error) {
			l.mu.Lock()
			l.moves = append(l.moves, input)
			move := l.move
			l.mu.Unlock()
			return move(input)
		},
		blocked: func(profile string, sessions []string) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.blocked = append(l.blocked, fmt.Sprintf("%s:%v", profile, sessions))
		},
	}
}

func (l *fakeLogin) decisions() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.moves)
}

// runFakeLogin runs the continuation service with the fake seams, in the
// caller's synctest bubble, and publishes view.
func runFakeLogin(t *testing.T, l *fakeLogin, view client.ManagedSessionView) (publish func(client.ManagedSessionView), finish func()) {
	t.Helper()
	remote := continuationRemote(t)
	environment := continuationEnvironment(remote)
	environment.profile = func(string) (string, bool) { return "alpha", true }
	environment.login = l.seams()
	ctx, cancel := context.WithCancel(t.Context())
	_, task := spawnIn(environment, *remote.Updates, ctx)
	publish = func(view client.ManagedSessionView) {
		t.Helper()
		if err := remote.Publisher.Publish(ctx, loginFixtureSession, core.DeepClone(view)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
	}
	publish(view)
	return publish, func() { continuationFinish(t, remote, cancel, task) }
}

// A failure that no event ends (every drawn preparation failed for a reason
// that may pass, or the Move could not start) is neither a block nor a wait for
// a change that may never come: the decision runs again when the backoff is
// due, and again later, each time after twice as long, whatever the views
// repeat meanwhile. It is quota's cadence with its own count.
func TestAFailureNothingEndsIsDecidedAgainAfterTheBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLogin{move: func(loginDecisionInput) (loginMoveResult, error) {
			return loginMoveResult{kind: loginMoveRetries, reason: "a destination's Move could not be prepared"}, nil
		}}
		turn := failedLogin{profile: "alpha", fingerprint: "fp", ordinal: loginFixtureOrdinal}
		view := loginViewFor(turn)
		start := time.Now()
		publish, finish := runFakeLogin(t, l, view)
		defer finish()
		for _, step := range []struct {
			at   time.Duration
			want int
		}{{29 * time.Second, 1}, {35 * time.Second, 2}, {85 * time.Second, 2}, {95 * time.Second, 3}, {205 * time.Second, 3}, {215 * time.Second, 4}} {
			// The same view again is no change.
			publish(view)
			sleepUntil(start, step.at)
			if got := l.decisions(); got != step.want {
				t.Fatalf("decisions at %v = %d, want %d", step.at, got, step.want)
			}
		}
		if len(l.blocked) != 0 {
			t.Fatalf("a failure was reported as a block: %v", l.blocked)
		}
	})
}

// Every accepted quota report from any profile changes the evidence, so a
// backoff wait must not read it: reports that arrive during the wait neither
// start an attempt nor reset the growth of the delay. A change of the session's
// own facts ends the wait at once and starts the delay again.
func TestABackoffIgnoresEvidenceChangesAndEndsOnASessionChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLogin{move: func(loginDecisionInput) (loginMoveResult, error) {
			return loginMoveResult{}, errors.New("the candidates could not be read")
		}}
		turn := failedLogin{profile: "alpha", fingerprint: "fp", ordinal: loginFixtureOrdinal}
		view := loginViewFor(turn)
		start := time.Now()
		publish, finish := runFakeLogin(t, l, view)
		defer finish()
		// The delays are 30, 60 and 120 seconds; a report arrives every 5.
		decisions := func(at time.Duration, want int) {
			t.Helper()
			for next := time.Since(start) + 5*time.Second; next <= at; next += 5 * time.Second {
				l.stamp.Add(1)
				sleepUntil(start, next)
			}
			sleepUntil(start, at)
			if got := l.decisions(); got != want {
				t.Fatalf("decisions at %v = %d, want %d", at, got, want)
			}
		}
		decisions(29*time.Second, 1)
		decisions(35*time.Second, 2)
		decisions(85*time.Second, 2)
		decisions(95*time.Second, 3)
		decisions(205*time.Second, 3)
		decisions(215*time.Second, 4)
		// A new relay connection is a change of the session: decided at once,
		// and the delay starts again at 30 seconds.
		changed := time.Since(start)
		view.ConnectionGeneration++
		publish(view)
		if got := l.decisions(); got != 5 {
			t.Fatalf("decisions after the session changed = %d, want 5", got)
		}
		sleepUntil(start, changed+29*time.Second)
		if got := l.decisions(); got != 5 {
			t.Fatalf("decisions before the restarted backoff = %d, want 5", got)
		}
		sleepUntil(start, changed+35*time.Second)
		if got := l.decisions(); got != 6 {
			t.Fatalf("decisions after the restarted backoff = %d, want 6", got)
		}
	})
}

// A session blocked because every destination was refused for a lasting reason
// is counted once and not decided again on a timer, however long it waits: only
// a change of the input ends the wait.
func TestABlockedFailoverIsDecidedAgainOnlyWhenTheEvidenceChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLogin{}
		l.move = func(input loginDecisionInput) (loginMoveResult, error) {
			if l.stamp.Load() == 0 {
				return loginMoveResult{kind: loginMoveNoDestination, reason: "no destination can take this session as it is",
					refusals: []loginRefusal{{destination: "bravo", text: "refused", structural: true}}}, nil
			}
			return loginMoveResult{kind: loginMoved, destination: "bravo"}, nil
		}
		turn := failedLogin{profile: "alpha", fingerprint: "fp", ordinal: loginFixtureOrdinal}
		view := loginViewFor(turn)
		_, finish := runFakeLogin(t, l, view)
		defer finish()
		time.Sleep(3 * quotaRetryBackoffCeiling)
		synctest.Wait()
		l.mu.Lock()
		blocked := slices.Clone(l.blocked)
		l.mu.Unlock()
		if got := l.decisions(); got != 1 || !slices.Equal(blocked, []string{"alpha:[one]"}) {
			t.Fatalf("decisions = %d, blocked = %v after the longest backoff, want 1 and one report", got, blocked)
		}
		l.stamp.Add(1)
		time.Sleep(time.Second)
		synctest.Wait()
		if got := l.decisions(); got != 2 {
			t.Fatalf("decisions after the evidence changed = %d, want 2", got)
		}
	})
}

// A busy refusal on a view that looks runnable means a blocker only the worker
// sees, which no view will show: the failover backs off like any failure.
func TestABusyRefusalOnAViewThatLooksRunnableBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLogin{move: func(input loginDecisionInput) (loginMoveResult, error) {
			if !input.session.safeToMove {
				t.Error("the fixture's view is not safe to move")
			}
			return loginMoveResult{}, controller.ErrLoginRecoveryMoveBusy
		}}
		turn := failedLogin{profile: "alpha", fingerprint: "fp", ordinal: loginFixtureOrdinal}
		start := time.Now()
		_, finish := runFakeLogin(t, l, loginViewFor(turn))
		defer finish()
		if got := l.decisions(); got != 1 {
			t.Fatalf("decisions = %d, want 1", got)
		}
		sleepUntil(start, 29*time.Second)
		if got := l.decisions(); got != 1 {
			t.Fatalf("decisions before the backoff = %d, want 1", got)
		}
		sleepUntil(start, 35*time.Second)
		if got := l.decisions(); got != 2 {
			t.Fatalf("decisions after the backoff = %d, want 2", got)
		}
		if len(l.blocked) != 0 {
			t.Fatalf("a busy session was reported blocked: %v", l.blocked)
		}
	})
}

// A busy refusal on a view that shows the blocker (here a foreign checkpoint
// barrier) waits for a change of the view, however long that takes: a backoff
// would retry a blocker the view already says is there. The first view that
// can run decides again.
func TestABusyRefusalOnAViewThatShowsTheBlockerWaitsForAViewThatCanRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLogin{move: func(input loginDecisionInput) (loginMoveResult, error) {
			if !input.session.safeToMove {
				return loginMoveResult{}, controller.ErrLoginRecoveryMoveBusy
			}
			return loginMoveResult{kind: loginMoved, destination: "bravo"}, nil
		}}
		turn := failedLogin{profile: "alpha", fingerprint: "fp", ordinal: loginFixtureOrdinal}
		barrier := "another checkpoint"
		held := loginViewFor(turn)
		held.Snapshot.Operational.Mut().CheckpointBarrier = &barrier
		publish, finish := runFakeLogin(t, l, held)
		defer finish()
		if got := l.decisions(); got != 1 {
			t.Fatalf("decisions = %d, want 1", got)
		}
		// Far beyond the longest backoff, with the barrier shown again.
		time.Sleep(3 * quotaRetryBackoffCeiling)
		publish(held)
		time.Sleep(3 * quotaRetryBackoffCeiling)
		synctest.Wait()
		if got := l.decisions(); got != 1 {
			t.Fatalf("decisions while the view shows the barrier = %d, want 1", got)
		}
		publish(loginViewFor(turn))
		if got := l.decisions(); got != 2 {
			t.Fatalf("decisions on a view without the barrier = %d, want 2", got)
		}
		if len(l.blocked) != 0 {
			t.Fatalf("a session held by a barrier was reported blocked: %v", l.blocked)
		}
	})
}

// The session's model can be unknown at first (the harness has not published
// its configuration): the failover waits silently, and the view that supplies
// the model decides again with no other change.
func TestAnUnknownModelWaitsInSilenceAndTheViewThatSuppliesItMovesTheSession(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	unknown := f.view(f.alpha)
	unknown.Snapshot.Operational.Mut().Config = nil
	if effective := core.EffectiveSessionConfigFromOperational(unknown.Snapshot.Operational.Get().Config, unknown.Snapshot.Operational.Get().ConfigOptions); effective.Model != nil {
		t.Fatalf("the fixture's model is known: %v", *effective.Model)
	}
	publish := f.run(unknown)
	f.requireNoMove("the session's model is unknown")
	if got := f.blockedReports(); len(got) != 0 {
		t.Fatalf("an unknown model blocked the session: %v", got)
	}
	publish(f.view(f.alpha))
	f.requireOneMove("bravo", f.alpha)
}

// Evidence that changes while the Move starts is not lost: the start fails and
// backs off, the change is not acted on before the backoff ends, and the
// decision that runs then reads it.
func TestEvidenceThatChangesWhileTheMoveStartsIsTakenInWhenTheBackoffEnds(t *testing.T) {
	isolatedStoreInBubble(t, quotaTestsModule, func(t *testing.T) {
		f := newLoginFixture(t, "bravo")
		f.refuse(f.alpha)
		f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
		release := make(chan struct{})
		f.moves.mu.Lock()
		f.moves.hold, f.moves.holdErr = release, errors.New("the Move could not start")
		f.moves.mu.Unlock()
		start := time.Now()
		f.run(f.view(f.alpha))
		if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
			t.Fatalf("started Move = %q (%v), want move-bravo", operation, ok)
		}
		// Bravo's quota runs out while the Move is starting.
		f.quota("bravo", 0)
		close(release)
		sleepUntil(start, 20*time.Second)
		if got := f.blockedReports(); len(got) != 0 {
			t.Fatalf("the quota change was acted on before the backoff ended: %v", got)
		}
		sleepUntil(start, 31*time.Second)
		if got := f.awaitBlocked(); got != "alpha:one" {
			t.Fatalf("blocked report = %q, want alpha:one: the quota change was not read when the backoff ended", got)
		}
		f.requireNoMove("bravo has no quota")
		if got := f.preparations(); got != 1 {
			t.Fatalf("preparations = %d, want 1: the change was decided on without a Move to prepare", got)
		}
		if extra := f.blockedReports(); len(extra) != 0 {
			t.Fatalf("a settled session reported again: %v", extra)
		}
	})
}

// A view that ends the failed turn the Move is starting for cannot replace the
// failover: the Move finishes first, and the new failed turn is decided
// afterwards. Replacing the failover would start a second Move beside the
// first.
func TestANewFailedTurnWhileTheMoveStartsWaitsForTheStartingMove(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	refusedForGood := accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused}
	f.grant(f.alpha, refusedForGood)
	release := make(chan struct{})
	f.moves.mu.Lock()
	f.moves.hold = release
	f.moves.mu.Unlock()
	publish := f.run(f.view(f.alpha))
	if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
		t.Fatalf("started Move = %q (%v), want move-bravo", operation, ok)
	}
	next := f.fail("alpha", "alpha-expired-again", loginFixtureOrdinal+1)
	f.refuse(next)
	f.grant(next, refusedForGood)
	publish(f.view(next))
	f.requireNoMoveStarted("the first Move is still starting")
	if got := f.moves.startedMoves(); len(got) != 1 {
		t.Fatalf("started Moves while the first one starts = %v, want one", got)
	}
	close(release)
	if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
		t.Fatalf("started Move = %q (%v), want a second Move for the new failed turn", operation, ok)
	}
	f.moves.mu.Lock()
	prepared := append([]string(nil), f.moves.prepared...)
	f.moves.mu.Unlock()
	want := []string{
		fmt.Sprintf("%s>bravo@%d/%s", loginFixtureSession, f.alpha.ordinal, f.alpha.fingerprint),
		fmt.Sprintf("%s>bravo@%d/%s", loginFixtureSession, next.ordinal, next.fingerprint),
	}
	if !slices.Equal(prepared, want) {
		t.Fatalf("prepared = %v, want %v", prepared, want)
	}
}

// A person who cancelled the accepted Move stopped it: the failover does not
// start another for the same failed turn, whatever changes afterwards.
func TestAMoveThePersonCancelledIsNotStartedAgainForTheFailedTurn(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.moves.mu.Lock()
	f.moves.outcome = "cancelled"
	f.moves.mu.Unlock()
	publish := f.run(f.view(f.alpha))
	if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
		t.Fatalf("started Move = %q (%v), want move-bravo", operation, ok)
	}
	f.requireNoMove("the person cancelled the Move")
	// Evidence changes, and the worker reconnects.
	f.quota("bravo", 70)
	reconnected := f.view(f.alpha)
	reconnected.ConnectionGeneration++
	publish(reconnected)
	f.requireNoMove("a change after the person cancelled the Move")
	if got := f.moves.startedMoves(); len(got) != 1 {
		t.Fatalf("started Moves = %v, want one", got)
	}
	if got := f.reservations(); got != 0 {
		t.Fatalf("reservations held after the cancelled Move = %d", got)
	}
	if got := f.blockedReports(); len(got) != 0 {
		t.Fatalf("a cancelled Move was reported blocked: %v", got)
	}
}

// A Move the person cancelled before it was accepted ends with a cancellation
// error instead of an outcome. It is the same stop: its reservation is
// released and the failed turn is not tried again, after the backoff or on any
// change.
func TestAMoveThePersonCancelledBeforeItWasAcceptedIsNotStartedAgainForTheFailedTurn(t *testing.T) {
	isolatedStoreInBubble(t, quotaTestsModule, func(t *testing.T) {
		f := newLoginFixture(t, "bravo")
		f.refuse(f.alpha)
		f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
		cancelled := make(chan struct{})
		close(cancelled)
		f.moves.mu.Lock()
		f.moves.hold, f.moves.holdErr = cancelled, core.OperationCancelled("login recovery Move was cancelled before it started")
		f.moves.mu.Unlock()
		start := time.Now()
		publish := f.run(f.view(f.alpha))
		if operation, ok := f.awaitMove(); !ok || operation != "move-bravo" {
			t.Fatalf("started Move = %q (%v), want move-bravo", operation, ok)
		}
		// Past every backoff the failure could have started, then a change.
		sleepUntil(start, 2*quotaRetryBackoffCeiling)
		f.quota("bravo", 70)
		reconnected := f.view(f.alpha)
		reconnected.ConnectionGeneration++
		publish(reconnected)
		sleepUntil(start, 3*quotaRetryBackoffCeiling)
		f.requireNoMove("the person cancelled the Move before it was accepted")
		if got := f.moves.startedMoves(); len(got) != 1 {
			t.Fatalf("started Moves = %v, want one", got)
		}
		if got := f.preparations(); got != 1 {
			t.Fatalf("preparations = %d, want 1", got)
		}
		if got := f.reservations(); got != 0 {
			t.Fatalf("reservations held after the cancelled Move = %d", got)
		}
		if got := f.blockedReports(); len(got) != 0 {
			t.Fatalf("a cancelled Move was reported blocked: %v", got)
		}
	})
}

// storeLoginMove records the Move the previous daemon left for the session's
// failed turn.
func (f *loginFixture) storeLoginMove(phase core.MovePhase, cancellationRequested bool) {
	f.t.Helper()
	operation := core.MoveOperation{
		OperationID:           "earlier-login-move",
		Selection:             core.MoveSelection{SessionID: loginFixtureSession},
		InPlace:               true,
		Queue:                 core.ResumeQueueDispositionStart,
		Phase:                 phase,
		CancellationRequested: cancellationRequested,
		LoginRecovery:         &core.MoveLoginRecovery{CompletedOrdinal: f.alpha.ordinal, RejectedLogin: f.alpha.fingerprint},
	}
	if err := store.SaveMoveOperation(&operation); err != nil {
		f.t.Fatal(err)
	}
}

// The next daemon knows what the person cancelled from the stored Move, which
// keeps the failed turn it carried.
func TestAfterARestartACancelledMoveIsNotRepeated(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.storeLoginMove(core.MovePhaseCancelled, true)
	f.run(f.view(f.alpha))
	f.requireNoMove("the earlier daemon's Move was cancelled by the person")
	if got := f.blockedReports(); len(got) != 0 {
		t.Fatalf("a cancelled Move was reported blocked: %v", got)
	}
}

// A Move deferred for work, which the store also records as cancelled but
// with no request, is not a cancellation: the next daemon decides it again.
func TestAfterARestartAMoveDeferredForWorkIsDecidedAgain(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.storeLoginMove(core.MovePhaseCancelled, false)
	f.run(f.view(f.alpha))
	f.requireOneMove("bravo", f.alpha)
}

// A pool that was read and holds no destination that can take the session is
// blocked: none drawn, or every one refused by the typed safety refusal, which
// no retry changes. A preparation refused for a reason that may pass is retried
// instead (and holds no reservation meanwhile). The classification reads the
// refusal's code, not its words.
func TestARefusedPreparationBlocksOnlyWhenNoDestinationCanTakeTheSession(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	input, drawn := f.decider()
	decide := func() loginMoveResult {
		t.Helper()
		result := drawn()
		if got := f.reservations(); got != 0 {
			t.Fatalf("reservations held after the decision = %d", got)
		}
		return result
	}
	f.moves.mu.Lock()
	f.moves.refuse["bravo"] = true
	f.moves.mu.Unlock()
	if got := decide(); got.kind != loginMoveRetries || len(got.refusals) != 1 || got.refusals[0].structural {
		t.Fatalf("a preparation that failed for no typed reason = %+v, want a retry", got)
	}
	f.moves.mu.Lock()
	f.moves.refuse["bravo"] = false
	f.moves.structural["bravo"] = true
	f.moves.mu.Unlock()
	if got := decide(); got.kind != loginMoveNoDestination || len(got.refusals) != 1 || !got.refusals[0].structural {
		t.Fatalf("a preparation refused by the safety refusal = %+v, want blocked, with the refusal kept", got)
	}
	f.moves.mu.Lock()
	f.moves.structural["bravo"] = false
	f.moves.mu.Unlock()
	f.quota("bravo", 0)
	if got := decide(); got.kind != loginMoveNoDestination || len(got.refusals) != 0 {
		t.Fatalf("a pool with no healthy destination = %+v, want blocked", got)
	}
	input.session.hasModel = false
	if got := decide(); got.kind != loginMoveWaits {
		t.Fatalf("an unknown model = %+v, want a wait for a change", got)
	}
}

// decider is one decision of the failover for the fixture's failed turn, run
// directly: it fails the test on an error.
func (f *loginFixture) decider() (*loginDecisionInput, func() loginMoveResult) {
	input := &loginDecisionInput{session: loginSessionInput{
		binding:       loginBinding{profile: "alpha", ordinal: f.alpha.ordinal, fingerprint: f.alpha.fingerprint},
		turnCommandID: fmt.Sprintf("turn-%d", f.alpha.ordinal),
		connected:     true, model: loginFixtureModel, hasModel: true, safeToMove: true,
	}}
	admit := func() (*core.UpgradeWork, error) { return core.UpgradeGate().EnterUnlessDraining("test") }
	begin := func() bool { return true }
	return input, func() loginMoveResult {
		f.t.Helper()
		result, err := f.state.moveForExpiredLogin(f.t.Context(), loginFixtureSession, *input, admit, begin)
		if err != nil {
			f.t.Fatal(err)
		}
		return result
	}
}

// A destination refused for a lasting reason is skipped: the draw goes on to
// the next candidate, so a healthy profile is never left unused behind it, and
// the refused one's reservation is released (the session is not moved to it,
// nor back to the refused profile). The draw is random, so the decision is run
// until the refused one has been drawn first.
func TestAStructurallyRefusedDestinationIsSkippedForAHealthyOne(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo", "charlie")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.moves.started = make(chan string, 128)
	f.moves.mu.Lock()
	f.moves.structural["bravo"] = true
	f.moves.mu.Unlock()
	_, decide := f.decider()
	skipped := 0
	for range 40 {
		got := decide()
		if got.kind != loginMoved || got.destination != "charlie" {
			t.Fatalf("a decision with a healthy destination behind a refused one = %+v, want a Move to charlie", got)
		}
		if len(got.refusals) == 1 && got.refusals[0].destination == "bravo" && got.refusals[0].structural {
			skipped++
		}
	}
	if skipped == 0 {
		t.Fatal("bravo was never drawn first in 40 decisions")
	}
	// One placement per session: charlie's, committed; the refused bravo's
	// reservation was released each time.
	if got := f.reservations(); got != 1 {
		t.Fatalf("reservations = %d, want 1", got)
	}
	if moved := f.moves.startedMoves(); slices.Contains(moved, "move-bravo") {
		t.Fatalf("the session was moved to the refused destination: %v", moved)
	}
}

// When every candidate is refused for a lasting reason the session is blocked,
// like an empty pool: one report, no timer, and it is decided again only when
// the input changes (here a destination's login, noted as evidence), which a
// healthy destination turns into a Move. A refusal that may pass among them is
// a backoff instead: nothing would end it but time.
func TestEveryDestinationRefusedForALastingReasonBlocksTheSessionUntilAChange(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo", "charlie")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.moves.mu.Lock()
	f.moves.structural["bravo"] = true
	f.moves.refuse["charlie"] = true
	f.moves.mu.Unlock()
	_, decide := f.decider()
	if got := decide(); got.kind != loginMoveRetries || len(got.refusals) != 2 {
		t.Fatalf("one refusal that may pass among lasting ones = %+v, want a retry", got)
	}
	f.moves.mu.Lock()
	f.moves.refuse["charlie"] = false
	f.moves.structural["charlie"] = true
	f.moves.mu.Unlock()
	f.run(f.view(f.alpha))
	if got := f.awaitBlocked(); got != "alpha:one" {
		t.Fatalf("blocked report = %q, want alpha:one", got)
	}
	f.requireNoMove("every destination is refused for a lasting reason")
	if extra := f.blockedReports(); len(extra) != 0 {
		t.Fatalf("a blocked session reported again: %v", extra)
	}
	// Charlie's login is replaced: its preparation now succeeds.
	f.moves.mu.Lock()
	f.moves.structural["charlie"] = false
	f.moves.mu.Unlock()
	f.state.noteLoginEvidence()
	f.requireOneMove("charlie", f.alpha)
}

// A destination's refusal repeats on every decision while it stays the same;
// it is news, and so logged at INFO, only the first time and when it changes.
func TestARepeatedRefusalOfADestinationIsLoggedAtInfoOnce(t *testing.T) {
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	service := &continuationService{ctx: t.Context()}
	entry := &loginEntry{refused: map[string]string{}}
	log := func(destination, text string) {
		service.logLoginRefusals(entry, &loginResult{session: "one", refusals: []loginRefusal{{destination: destination, text: text}}})
	}
	log("bravo", "no")
	log("bravo", "no")
	log("bravo", "no")
	log("bravo", "still no")
	log("charlie", "no")
	log("bravo", "still no")
	var levels []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		for _, level := range []string{"INFO", "DEBUG"} {
			if strings.Contains(line, "level="+level) {
				levels = append(levels, level)
			}
		}
	}
	if want := []string{"INFO", "DEBUG", "DEBUG", "INFO", "INFO", "DEBUG"}; !slices.Equal(levels, want) {
		t.Fatalf("levels = %v, want %v\n%s", levels, want, out.String())
	}
}

// A failed turn the worker no longer owes is the same for every destination: a
// preparation that finds it ends the draw at once and the failover settles,
// instead of preparing each destination, refused one by one.
func TestASupersededFailedTurnEndsThePreparationForEveryDestination(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo", "charlie")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.moves.mu.Lock()
	f.moves.superseded = true
	f.moves.mu.Unlock()
	f.run(f.view(f.alpha))
	f.requireNoMove("the worker no longer owes the retry")
	if got := f.preparations(); got != 1 {
		t.Fatalf("preparations = %d, want 1: the draw went on after the failed turn was superseded", got)
	}
	if got := f.blockedReports(); len(got) != 0 {
		t.Fatalf("a superseded failed turn blocked the session: %v", got)
	}
	if got := f.reservations(); got != 0 {
		t.Fatalf("reservations held after the superseded preparation = %d", got)
	}
}

// A decision that found nothing to draw on an input that has changed since
// says nothing about the session as it is: it is not published as a block, and
// the next decision, on the input now, decides.
func TestADecisionThatReadAnOutdatedInputIsNotPublishedAsABlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
		release := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
		l := &fakeLogin{}
		l.move = func(loginDecisionInput) (loginMoveResult, error) {
			call := l.decisions() - 1
			if call < 2 {
				close(started[call])
				<-release[call]
			}
			return loginMoveResult{kind: loginMoveNoDestination}, nil
		}
		turn := failedLogin{profile: "alpha", fingerprint: "fp", ordinal: loginFixtureOrdinal}
		publish, finish := runFakeLogin(t, l, loginViewFor(turn))
		defer finish()
		<-started[0]
		// The worker reconnected while the decision looked for a destination.
		reconnected := loginViewFor(turn)
		reconnected.ConnectionGeneration++
		publish(reconnected)
		close(release[0])
		<-started[1]
		l.mu.Lock()
		stale := append([]string(nil), l.blocked...)
		l.mu.Unlock()
		if len(stale) != 0 {
			t.Fatalf("a decision that read an outdated input was published as a block: %v", stale)
		}
		close(release[1])
		synctest.Wait()
		l.mu.Lock()
		reports := append([]string(nil), l.blocked...)
		l.mu.Unlock()
		if want := []string{"alpha:[one]"}; !slices.Equal(reports, want) {
			t.Fatalf("blocked reports = %v, want %v", reports, want)
		}
	})
}

// A blocked session has no timer: it is decided again because every accepted
// quota report notes evidence, whether or not its content changed. The poller
// reports each profile every accounts.QuotaRefreshInterval, so a fact the
// input does not version (a quota reset passing on the clock) is read again
// within that interval.
func TestABlockedFailoverIsDecidedAgainAfterAnAcceptedQuotaReportThatChangedNothing(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.moves.structural["bravo"] = true
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	f.run(f.view(f.alpha))
	if got := f.awaitBlocked(); got != "alpha:one" {
		t.Fatalf("blocked report = %q, want alpha:one", got)
	}
	f.requireNoMoveStarted("the only destination is refused")
	if got := f.preparations(); got != 1 {
		t.Fatalf("preparations before any report = %d, want 1", got)
	}
	// The report of the poller's next check of bravo, with the content it had.
	reports := f.reports.Lock()
	publication := (*reports)["bravo"]
	f.reports.Unlock()
	tx, rx := async.NewWatch(accounts.QuotaReportMap{})
	defer rx.Close()
	p := policy{state: f.state, reports: f.reports, quotasTx: tx, catalogReports: new(profilecatalog.QuotaReports),
		probing: map[string]struct{}{}, pendingFaultProbes: map[string]struct{ V0, V1 uint64 }{}}
	p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{CacheIdentity: publication.CacheIdentity, Report: *publication.Report}})
	deadline := time.Now().Add(3 * time.Second)
	for f.preparations() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	f.requireNoMoveStarted("the only destination is refused")
	if got := f.preparations(); got != 2 {
		t.Fatalf("preparations after an unchanged report = %d, want exactly 2", got)
	}
}

// A candidate whose discovery failed for a reason that may pass is not an
// absence of destinations: the pool is not known to be empty, so the decision
// backs off and the session is not blocked. Only a pool read whole and found
// without a destination blocks.
func TestACandidateWhoseDiscoveryFailedIsNotAnEmptyPool(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	t.Run("every candidate failed", func(t *testing.T) {
		f := newLoginFixtureWhereDiscoveryFails(t, []string{"alpha", "bravo"}, "bravo")
		f.refuse(f.alpha)
		f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
		_, drawn := f.decider()
		if got := drawn(); got.kind != loginMoveRetries {
			t.Fatalf("a pool whose every discovery failed = %+v, want a retry", got)
		}
		f.run(f.view(f.alpha))
		f.requireNoMove("no candidate could be read")
		if got := f.blockedReports(); len(got) != 0 {
			t.Fatalf("a failed discovery blocked the session: %v", got)
		}
	})
	t.Run("the others are refused for a lasting reason", func(t *testing.T) {
		f := newLoginFixtureWhereDiscoveryFails(t, []string{"charlie"}, "bravo", "charlie")
		f.moves.structural["bravo"] = true
		f.refuse(f.alpha)
		f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
		_, drawn := f.decider()
		if got := drawn(); got.kind != loginMoveRetries || len(got.refusals) != 1 || !got.refusals[0].structural {
			t.Fatalf("a refused destination beside one whose discovery failed = %+v, want a retry", got)
		}
	})
	t.Run("control: only lasting refusals", func(t *testing.T) {
		f := newLoginFixture(t, "bravo", "charlie")
		f.moves.structural["bravo"] = true
		f.moves.structural["charlie"] = true
		f.refuse(f.alpha)
		f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
		_, drawn := f.decider()
		if got := drawn(); got.kind != loginMoveNoDestination {
			t.Fatalf("every destination refused for a lasting reason = %+v, want blocked", got)
		}
	})
}

// A login that cannot be read is an error, not "no login": confirming reports
// the read failure instead of "the credential reconciliation has not refused
// the login", and confirms once the same login reads again. The read is the
// real one: the profile's credentials are not a regular file.
func TestConfirmingAFailoverReportsALoginThatCannotBeRead(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	f := newLoginFixture(t, "bravo")
	f.refuse(f.alpha)
	f.grant(f.alpha, accounts.GrantCheckFailed{Cause: accounts.GrantCauseRefused})
	input, _ := f.decider()
	login := core.HarnessAuthenticationMarker(f.harness, f.config.Profiles["alpha"].Home)
	saved, err := os.ReadFile(login)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(login); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(login, 0700); err != nil {
		t.Fatal(err)
	}
	if confirmation, err := f.state.confirmLoginFailover(t.Context(), loginFixtureSession, *input); err == nil {
		t.Fatalf("a login that cannot be read = %+v, want the read error", confirmation)
	}
	if err := os.Remove(login); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(login, saved, 0600); err != nil {
		t.Fatal(err)
	}
	confirmation, err := f.state.confirmLoginFailover(t.Context(), loginFixtureSession, *input)
	if err != nil || confirmation.kind != loginConfirmed {
		t.Fatalf("the same login read again = %+v, %v, want confirmed", confirmation, err)
	}
}

// A confirmation that fails is a failure no event ends, even when the evidence
// stays the same: the decision backs off, is not blocked, and decides again
// when the backoff is due.
func TestAFailedConfirmationBacksOffAndDecidesAgainWithTheEvidenceUnchanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &fakeLogin{move: func(loginDecisionInput) (loginMoveResult, error) {
			return loginMoveResult{kind: loginMoved, destination: "bravo"}, nil
		}}
		var confirmations atomic.Int32
		l.confirm = func(context.Context, string, loginDecisionInput) (loginConfirmation, error) {
			if confirmations.Add(1) == 1 {
				return loginConfirmation{}, errors.New("the login cannot be read")
			}
			return loginConfirmation{kind: loginConfirmed}, nil
		}
		turn := failedLogin{profile: "alpha", fingerprint: "fp", ordinal: loginFixtureOrdinal}
		view := loginViewFor(turn)
		start := time.Now()
		publish, finish := runFakeLogin(t, l, view)
		defer finish()
		publish(view)
		sleepUntil(start, 29*time.Second)
		if got, moves := confirmations.Load(), l.decisions(); got != 1 || moves != 0 {
			t.Fatalf("confirmations = %d, moves = %d before the backoff ended, want 1 and 0", got, moves)
		}
		sleepUntil(start, 35*time.Second)
		if got, moves := confirmations.Load(), l.decisions(); got != 2 || moves != 1 {
			t.Fatalf("confirmations = %d, moves = %d after the backoff, want 2 and 1", got, moves)
		}
		if len(l.blocked) != 0 {
			t.Fatalf("a failed confirmation was reported as a block: %v", l.blocked)
		}
	})
}
