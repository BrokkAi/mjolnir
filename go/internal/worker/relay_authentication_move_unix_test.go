//go:build unix

package worker

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"weak"

	acp "github.com/BrokkAi/acp-go"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const codexF = `{"auth_mode":"chatgpt","tokens":{"access_token":"token-F","refresh_token":""}}`
const codexG = `{"auth_mode":"chatgpt","tokens":{"access_token":"token-G","refresh_token":""}}`

// A turn that failed on login F is still owed its retry after an
// in-place Move to a profile holding login G: the move does not withdraw the
// intent, and once the hold is released the worker submits the generated
// authentication retry once. A destination that holds F again retries nothing.
// An idle-checked Move (manual or quota retry) is refused while the retry is
// owed; a login recovery Move is the idle-checked Move that carries it, so its
// bridge retirement, reload request and release all go through.
func TestAuthenticationRetryContinuesTurnAfterInPlaceProfileMove(t *testing.T) {
	const claudeF = `{"claudeAiOauth":{"accessToken":"token-F","expiresAt":1000}}`
	const operationID = "move-auth"
	for _, test := range []struct {
		name        string
		kind        core.HarnessKind
		source      string
		destination string
		wantRetry   bool
	}{
		{"Claude new login", core.HarnessKindClaude, claudeF, `{"claudeAiOauth":{"accessToken":"token-G","expiresAt":2000}}`, true},
		{"Claude same login", core.HarnessKindClaude, claudeF, `{"claudeAiOauth":{"accessToken":"token-F","expiresAt":2000}}`, false},
		{"Codex new login", core.HarnessKindCodex, codexF, codexG, true},
		{"Codex same login", core.HarnessKindCodex, codexF, codexF, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			sourceHome, destinationHome := filepath.Join(root, "source"), filepath.Join(root, "destination")
			login := func(home, body string) {
				t.Helper()
				if err := os.MkdirAll(home, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(core.HarnessAuthenticationMarker(test.kind, home), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			sourceLogin := test.source
			login(sourceHome, sourceLogin)
			login(destinationHome, test.destination)
			fingerprintOf := func(body string) string {
				fingerprint, ok := core.LoginIdentity(test.kind, []byte(body)).(core.LoginFingerprintAccessToken)
				if !ok {
					t.Fatalf("no access token in %s", body)
				}
				return fingerprint.Value
			}
			rejected, destinationFingerprint := fingerprintOf(sourceLogin), fingerprintOf(test.destination)

			launchFor := func(home string) core.WorkerLaunchConfig {
				launch := launchConfig(root)
				prepareReloadLaunch(t, root, &launch)
				launch.Cwd = root
				launch.Harness = test.kind
				launch.HarnessHome = home
				key := "CLAUDE_CONFIG_DIR"
				if test.kind == core.HarnessKindCodex {
					key = "CODEX_HOME"
				}
				launch.Environment = map[string]string{key: home}
				return launch
			}
			source, destination := launchFor(sourceHome), launchFor(destinationHome)

			durable, err := openRelay(t, root, source.SessionID, "1.0.0")
			if err != nil {
				t.Fatal(err)
			}
			setVerdictHarness(t, durable, test.kind)
			relay := NewRelayCell(durable)
			endpoint, endpointErr := credentialEndpoint(&source)
			if endpointErr != nil {
				t.Fatal(endpointErr)
			}
			var storeID string
			var ordinal uint64
			relay.Write(func(guard *DurableRelay) {
				if _, err := guard.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native"}); err != nil {
					t.Fatal(err)
				}
				if _, err := guard.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
					t.Fatal(err)
				}
				guard.setAcpReady(true)
				if test.kind == core.HarnessKindCodex {
					guard.snapshot.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Version: 1, Status: "idle"}}
				}
				storeID = *guard.OperationalState().StoreID
				// The worker holds F, as its startup read of the login records.
				path := core.HarnessAuthenticationMarker(test.kind, sourceHome)
				guard.authenticationLoginPath = &path
				if err := observeInitialLogin(context.Background(), &endpoint, guard.loginIdentity); err != nil {
					t.Fatal(err)
				}
				submitRelay(guard, "user-request", prompt("finish this task"))
				authenticationClaim(t, guard)
				authenticationFailure(t, guard, "user-request", rejected)
				var owed bool
				if ordinal, _, owed = guard.authenticationRetryIntent(); !owed {
					t.Fatal("the authentication failure leaves no retry intent")
				}
			})
			retryID := core.GeneratedPromptAuthenticationRetry.CommandID(ordinal)
			const notice = "The login changed after an authentication failure. Automatically continuing the interrupted work."
			retries := func() (submitted, notices int) {
				relay.Read(func(guard *DurableRelay) {
					_, found := guard.snapshot.Dispatches[retryID]
					if _, handled := guard.snapshot.HandledCommands[retryID]; handled {
						found = true
					}
					if found {
						submitted = 1
					}
					for _, event := range holdJournal(t, guard) {
						if n, ok := event.Observation.(core.RelayObservationNotice); ok && n.Message == notice {
							notices++
						}
					}
				})
				return submitted, notices
			}
			intent := func() (uint64, string, bool) {
				var ordinal uint64
				var rejected string
				var owed bool
				relay.Read(func(guard *DurableRelay) { ordinal, rejected, owed = guard.authenticationRetryIntent() })
				return ordinal, rejected, owed
			}
			recoverLogin := func() {
				t.Helper()
				if err := recoverAuthentication(relay); err != nil {
					t.Fatal(err)
				}
			}

			// Before the Move: the same login is never retried, and an
			// idle-checked Move is refused because the retry is owed, unless
			// it is the login recovery Move that carries the retry.
			recoverLogin()
			if submitted, _ := retries(); submitted != 0 {
				t.Fatal("the rejected login was retried before any Move")
			}
			for _, purpose := range []core.MovePurpose{core.MovePurposeManual, core.MovePurposeQuotaRetry} {
				relay.Read(func(guard *DurableRelay) {
					if guard.safeToMove(test.kind, purpose, nil, nil) {
						t.Errorf("%s Move is allowed while the authentication retry is owed", purpose)
					}
					idle := core.NewMoveIdleContext(test.kind, purpose)
					state := guard.OperationalState()
					if reasons := state.IdleFor(&idle).Reasons(); !slices.ContainsFunc(reasons, func(reason string) bool {
						return strings.Contains(reason, "an authentication retry is waiting")
					}) {
						t.Errorf("%s Move blockers = %q", purpose, reasons)
					}
				})
			}

			relay.Read(func(guard *DurableRelay) {
				if !guard.safeToMove(test.kind, core.MovePurposeLoginRecovery, nil, nil) {
					t.Error("login recovery Move is refused while the authentication retry is owed")
				}
			})

			// The login recovery Move: hold dispatch, retire the bridge, restart
			// the harness on the staged destination login, then the harness
			// opens its session.
			relay.Write(func(guard *DurableRelay) {
				response := guard.Handle(relayRequest("hold", core.RelayRequestHoldInPlaceMoveDispatch{OperationID: operationID, ExpectedStoreID: storeID}))
				if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
					t.Fatalf("hold = %#v", response.Body)
				}
			})
			events, _ := newRuntimeEventChannel(1)
			owner := weak.Make(relay)
			bridge := servedSession{spec: &LaunchSpec{TerminalOwner: &owner, Harness: test.kind}, events: events.forBridge()}
			for _, purpose := range []core.MovePurpose{core.MovePurposeManual, core.MovePurposeQuotaRetry} {
				if bridge.tryRetireBridge(purpose, nil) == bridgeRetired {
					t.Fatalf("%s Move retired the bridge while the authentication retry is owed", purpose)
				}
			}
			if bridge.tryRetireBridge(core.MovePurposeLoginRecovery, nil) != bridgeRetired {
				t.Fatal("login recovery Move could not retire the bridge while the authentication retry is owed")
			}
			credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint})
			commands := newCommandChannel(1)
			shared := &sharedSubagents{}
			defer shared.stop()
			applied := core.Spawn(func() error {
				reload, ok := recvTest(commands.rx).(CommandRequestReloadLaunchConfig)
				if !ok {
					return os.ErrInvalid
				}
				if reload.Leases != nil {
					defer reload.Leases.Release()
				}
				if reload.IdleFor != core.MovePurposeLoginRecovery {
					reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionRefusedBeforeCommit, Message: "unexpected idle purpose " + string(reload.IdleFor)})
					return os.ErrInvalid
				}
				if _, err := applyHarnessReloadTransition(context.Background(), relay, &taskMonitors{}, reload.OnRestart); err != nil {
					reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionRefusedBeforeCommit, Message: err.Error()})
					return err
				}
				reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionStarted})
				return nil
			})
			response := restartHarnessInPlaceResponse(context.Background(), core.RelayRequestEnvelope{
				RequestID:       "reload",
				ProtocolVersion: 90,
				Request:         core.RelayRequestRestartHarnessInPlace{OperationID: operationID, ExpectedStoreID: storeID, LaunchConfig: destination, IdleFor: core.MovePurposeLoginRecovery},
			}, commands, relay, credentials, root, shared, nil)
			if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
				t.Fatalf("restart = %#v", response.Body)
			}
			if err, joinErr := applied.Join(context.Background()); joinErr != nil || err != nil {
				t.Fatal(joinErr, err)
			}
			relay.Write(func(guard *DurableRelay) {
				inFlight := map[string]core.RelayCommand{}
				for _, event := range []core.RuntimeEvent{
					core.RuntimeEventSessionStarted{NativeSessionID: "native", Resumed: true},
					core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}},
				} {
					if _, err := recordRuntimeEventWithFactsLocked(guard, inFlight, event, nil); err != nil {
						t.Fatal(err)
					}
				}
				guard.setAcpReady(true)
				if test.kind == core.HarnessKindCodex {
					guard.snapshot.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Version: 1, Status: "idle"}}
				}
			})

			// The Move left the intent alone and the worker reads the staged login.
			if got, rejectedNow, owed := intent(); !owed || got != ordinal || rejectedNow != rejected {
				t.Fatalf("after the restart the intent is (%d, %q, %v), want (%d, %q, true)", got, rejectedNow, owed, ordinal, rejected)
			}
			relay.Read(func(guard *DurableRelay) {
				if withdrawn := guard.snapshot.Continuation.WithdrawnOrdinal; withdrawn != nil {
					t.Errorf("the Move withdrew continuation at ordinal %d", *withdrawn)
				}
				if held := guard.OperationalState().HeldLoginFingerprint; held == nil || *held != destinationFingerprint {
					t.Errorf("held login = %v, want %s", held, destinationFingerprint)
				}
			})

			// The coordinator calls recoverAuthentication on every runtime
			// event and wake; the release itself is a dispatch wake.
			recoverLogin()
			relay.Write(func(guard *DurableRelay) {
				response := guard.Handle(relayRequest("release", core.RelayRequestReleaseInPlaceMoveDispatch{OperationID: operationID, ExpectedStoreID: storeID}))
				if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
					t.Fatalf("release = %#v", response.Body)
				}
			})
			recoverLogin()
			recoverLogin()

			submitted, notices := retries()
			var claimed []core.ClaimedRelayCommand
			relay.Write(func(guard *DurableRelay) { claimed = authenticationClaim(t, guard) })
			var claimedRetries []core.ClaimedRelayCommand
			for _, command := range claimed {
				if command.CommandID == retryID {
					claimedRetries = append(claimedRetries, command)
				}
			}
			if !test.wantRetry {
				if submitted != 0 || notices != 0 || len(claimedRetries) != 0 {
					t.Fatalf("the rejected login was retried: submitted %d, notices %d, claimed %d", submitted, notices, len(claimedRetries))
				}
				if _, _, owed := intent(); !owed {
					t.Fatal("the retry owed on the rejected login was withdrawn")
				}
				return
			}
			if submitted != 1 || notices != 1 || len(claimedRetries) != 1 {
				t.Fatalf("authentication retry submitted %d, notices %d, claimed %d; want one of each (claimed %v)", submitted, notices, len(claimedRetries), claimed)
			}
			if blocks, _ := core.RelayCommandPromptBlocks(claimedRetries[0].Command); !reflect.DeepEqual(blocks, core.PromptBlocks()) {
				t.Fatalf("retry prompt = %#v", blocks)
			}
		})
	}
}

// The source cut of a login recovery Move: the worker accepts the quiescence
// request at its checkpoint barrier while the authentication retry is owed,
// and refuses the same request for a manual or quota retry Move.
func TestLoginRecoveryMoveQuiescesWhileTheAuthenticationRetryIsOwed(t *testing.T) {
	root := t.TempDir()
	relay, err := openRelay(t, root, "login-recovery", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	setVerdictHarness(t, relay, core.HarnessKindClaude)
	if _, err := relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native"}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
		t.Fatal(err)
	}
	relay.setAcpReady(true)
	submitRelay(relay, "user-request", prompt("finish this task"))
	authenticationClaim(t, relay)
	authenticationFailure(t, relay, "user-request", "rejected-login")
	if _, _, owed := relay.authenticationRetryIntent(); !owed {
		t.Fatal("the authentication failure leaves no retry intent")
	}
	cut := readyCheckpoint(relay, "barrier-1")
	for purpose, accepted := range map[core.MovePurpose]bool{
		core.MovePurposeManual:        false,
		core.MovePurposeQuotaRetry:    false,
		core.MovePurposeLoginRecovery: true,
	} {
		request := quiesceTestRequest(root, "barrier-1", cut)
		request.IdleFor = purpose
		answer := quiescePrecheck(relay, request, nil)
		if accepted != (answer == nil) {
			t.Errorf("%s Move quiescence answer = %#v, accepted %v", purpose, answer, accepted)
		}
	}
	if _, _, owed := relay.authenticationRetryIntent(); !owed {
		t.Fatal("the quiescence checks withdrew the retry intent")
	}
}

// A login recovery Move is authorized by the retry the worker owes for the
// failed turn, and the worker checks that at its reload admission, in the
// decision that checks it is idle: a prompt accepted after the daemon's last
// look, behind the dispatch hold, ends the retry, and the worker refuses the
// reload with a typed refusal instead of switching the profile under the new
// prompt. A fresh login the worker holds ends the Move too: the worker
// submits the retry itself on it. Where the retry is still owed the same
// reload proceeds.
func TestLoginRecoveryReloadIsRefusedWhenANewerPromptWasAcceptedBehindTheHold(t *testing.T) {
	const operationID = "move-superseded"
	for _, test := range []struct {
		name        string
		newerPrompt bool
		freshLogin  bool
	}{
		{"the retry is still owed", false, false},
		{"a newer prompt was accepted behind the hold", true, false},
		{"the worker holds a fresh login behind the hold", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			sourceHome, destinationHome := filepath.Join(root, "source"), filepath.Join(root, "destination")
			login := func(home, token string) string {
				t.Helper()
				body := `{"claudeAiOauth":{"accessToken":"` + token + `","expiresAt":1000}}`
				if err := os.MkdirAll(home, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(core.HarnessAuthenticationMarker(core.HarnessKindClaude, home), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				fingerprint, ok := core.ClaudeAccessTokenFingerprint([]byte(body))
				if !ok {
					t.Fatalf("no access token in %s", body)
				}
				return fingerprint
			}
			rejected, destinationFingerprint := login(sourceHome, "token-F"), login(destinationHome, "token-G")
			launchFor := func(home string) core.WorkerLaunchConfig {
				launch := launchConfig(root)
				prepareReloadLaunch(t, root, &launch)
				launch.Cwd = root
				launch.Harness = core.HarnessKindClaude
				launch.HarnessHome = home
				launch.Environment = map[string]string{"CLAUDE_CONFIG_DIR": home}
				return launch
			}
			source, destination := launchFor(sourceHome), launchFor(destinationHome)
			durable, err := openRelay(t, root, source.SessionID, "1.0.0")
			if err != nil {
				t.Fatal(err)
			}
			setVerdictHarness(t, durable, core.HarnessKindClaude)
			relay := NewRelayCell(durable)
			endpoint, err := credentialEndpoint(&source)
			if err != nil {
				t.Fatal(err)
			}
			var storeID string
			var binding core.MoveLoginRecovery
			var freshFingerprint string
			relay.Write(func(guard *DurableRelay) {
				if _, err := guard.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native"}); err != nil {
					t.Fatal(err)
				}
				if _, err := guard.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
					t.Fatal(err)
				}
				guard.setAcpReady(true)
				storeID = *guard.OperationalState().StoreID
				path := core.HarnessAuthenticationMarker(core.HarnessKindClaude, sourceHome)
				guard.authenticationLoginPath = &path
				if err := observeInitialLogin(context.Background(), &endpoint, guard.loginIdentity); err != nil {
					t.Fatal(err)
				}
				submitRelay(guard, "user-request", prompt("finish this task"))
				authenticationClaim(t, guard)
				authenticationFailure(t, guard, "user-request", rejected)
				state := guard.OperationalState()
				binding = core.MoveLoginRecovery{CompletedOrdinal: state.TurnCompletion.CompletedOrdinal, RejectedLogin: rejected}
				if !binding.OwedBy(&state) {
					t.Fatal("the authentication failure leaves no retry intent")
				}
				// The daemon's last look, the hold and a prompt that is accepted
				// after it.
				response := guard.Handle(relayRequest("hold", core.RelayRequestHoldInPlaceMoveDispatch{OperationID: operationID, ExpectedStoreID: storeID}))
				if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
					t.Fatalf("hold = %#v", response.Body)
				}
				if test.newerPrompt {
					submitRelay(guard, "newer-prompt", prompt("a different request"))
					if state := guard.OperationalState(); binding.OwedBy(&state) {
						t.Fatal("a prompt accepted behind the hold did not end the retry")
					}
				}
				if test.freshLogin {
					freshFingerprint = login(sourceHome, "token-H")
					// What credential installation does once the file is written.
					if err := observeInitialLogin(context.Background(), &endpoint, guard.loginIdentity); err != nil {
						t.Fatal(err)
					}
					if state := guard.OperationalState(); binding.OwedBy(&state) {
						t.Fatal("a fresh login held behind the hold did not end the Move")
					}
				}
			})
			events, _ := newRuntimeEventChannel(1)
			owner := weak.Make(relay)
			bridge := servedSession{spec: &LaunchSpec{TerminalOwner: &owner, Harness: core.HarnessKindClaude}, events: events.forBridge()}
			credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint})
			commands := newCommandChannel(1)
			shared := &sharedSubagents{}
			defer shared.stop()
			// The session's coordinator, which serves the reload.
			served := core.Spawn(func() error {
				reload, ok := recvTest(commands.rx).(CommandRequestReloadLaunchConfig)
				if !ok {
					return os.ErrInvalid
				}
				if reload.Leases != nil {
					defer reload.Leases.Release()
				}
				if reload.LoginRecovery == nil || *reload.LoginRecovery != binding {
					reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionRefusedBeforeCommit, Message: "the reload does not carry the binding"})
					return os.ErrInvalid
				}
				restart, _, err := bridge.command(reload)
				if err != nil || restart == nil {
					return err
				}
				if _, err := applyHarnessReloadTransition(context.Background(), relay, &taskMonitors{}, reload.OnRestart); err != nil {
					reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionRefusedBeforeCommit, Message: err.Error()})
					return err
				}
				reload.Resolved.answer(ReloadResolution{Kind: ReloadResolutionStarted})
				return nil
			})
			response := restartHarnessInPlaceResponse(context.Background(), core.RelayRequestEnvelope{
				RequestID:       "reload",
				ProtocolVersion: 90,
				Request: core.RelayRequestRestartHarnessInPlace{
					OperationID: operationID, ExpectedStoreID: storeID, LaunchConfig: destination,
					IdleFor: core.MovePurposeLoginRecovery, LoginRecovery: &binding,
				},
			}, commands, relay, credentials, root, shared, nil)
			if err, joinErr := served.Join(context.Background()); joinErr != nil || err != nil {
				t.Fatal(joinErr, err)
			}
			held := func() string {
				var fingerprint string
				relay.Read(func(guard *DurableRelay) {
					if state := guard.OperationalState(); state.HeldLoginFingerprint != nil {
						fingerprint = *state.HeldLoginFingerprint
					}
				})
				return fingerprint
			}
			if !test.newerPrompt && !test.freshLogin {
				if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
					t.Fatalf("restart = %#v", response.Body)
				}
				if got := held(); got != destinationFingerprint {
					t.Fatalf("held login = %q, want the destination's %q", got, destinationFingerprint)
				}
				return
			}
			refused, ok := response.Body.(core.RelayResponseBodyError)
			if !ok {
				t.Fatalf("restart = %#v, want a refusal", response.Body)
			}
			if detail, ok := refused.Error.Detail.(core.RelayErrorDetailLoginRecoverySuperseded); !ok || detail.OperationID != operationID || refused.Error.Retryable {
				t.Fatalf("refusal = %+v, want the typed, final superseded refusal", refused.Error)
			}
			// The session keeps its profile and login, and runs the new prompt.
			wantHeld := rejected
			if test.freshLogin {
				wantHeld = freshFingerprint
			}
			if got := held(); got != wantHeld {
				t.Fatalf("held login = %q, want the source's %q", got, wantHeld)
			}
			if test.freshLogin {
				return
			}
			relay.Write(func(guard *DurableRelay) {
				response := guard.Handle(relayRequest("release", core.RelayRequestReleaseInPlaceMoveDispatch{OperationID: operationID, ExpectedStoreID: storeID}))
				if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
					t.Fatalf("release = %#v", response.Body)
				}
				claimed := authenticationClaim(t, guard)
				if len(claimed) != 1 || claimed[0].CommandID != "newer-prompt" {
					t.Fatalf("claimed after the refusal = %v, want the newer prompt", claimed)
				}
			})
		})
	}
}

func TestCodexAuthenticationRetryAfterLoginChange(t *testing.T) {
	for _, name := range []string{"startup", "CredentialState", "API key"} {
		restart := name != "API key"
		login := `{"auth_mode":"apikey","OPENAI_API_KEY":"key"}`
		if restart {
			login = codexG
		}
		t.Run(name, func(t *testing.T) {
			root := relayTempDir(t)
			open := func() *DurableRelay {
				r, err := openRelayForHarness(t, root, session, "test", core.HarnessKindCodex, nil)
				if err != nil {
					t.Fatal(err)
				}
				r.SetTurnVerdictHarness(core.HarnessKindCodex)
				if _, err := r.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
					t.Fatal(err)
				}
				return r
			}
			r := open()
			submitRelay(r, "original", prompt("finish this task"))
			authenticationClaim(t, r)
			authenticationFailure(t, r, "original", core.LoginIdentity(core.HarnessKindCodex, []byte(codexF)).Hash())
			if restart {
				r.Shutdown()
				r = open()
			}
			ordinal, _, owed := r.authenticationRetryIntent()
			if !owed {
				t.Fatal("missing retry intent")
			}
			relay := NewRelayCell(r)
			defer relay.Close()
			home := t.TempDir()
			endpoint := CredentialEndpoint{Harness: core.HarnessKindCodex, Home: home, Marker: core.HarnessAuthenticationMarker(core.HarnessKindCodex, home)}
			wakes := newDispatchWakeChannel()
			if name == "CredentialState" {
				publishInitialLogin(t.Context(), relay, endpoint, wakes)
				wakes = newDispatchWakeChannel()
			}
			if err := os.WriteFile(endpoint.Marker, []byte(login), 0600); err != nil {
				t.Fatal(err)
			}
			if restart {
				// Let the coordinator check for work before the startup read finishes.
				if err := recoverAuthentication(relay); err != nil {
					t.Fatal(err)
				}
				if name == "startup" {
					publishInitialLogin(t.Context(), relay, endpoint, wakes)
				} else {
					server, client := runtimeUnixStreamPair(t)
					credentials := newSharedCredentials(credentialEndpointResult{endpoint: endpoint})
					handler := core.Spawn(func() error {
						return serveClientWithSharedCredentials(t.Context(), server, relay, wakes, credentials, defaultConnectionRuntime(), make(chan error, 1))
					})
					runtimeUnixSend(t, client, "state", core.RelayRequestCredentialState{})
					response := runtimeUnixReceive(t, bufio.NewReader(client), client)
					_ = client.CloseWrite()
					if err, joinErr := handler.Join(t.Context()); err != nil || joinErr != nil {
						t.Fatalf("handler: %v %v", err, joinErr)
					}
					if state, ok := runtimeUnixPayload(t, response).(core.RelayResponsePayloadCredentialState); !ok || !state.Present {
						t.Fatalf("credential state %#v", response.Body)
					}
				}
				select {
				case <-wakes.receive():
				default:
					t.Fatal("login observation did not wake dispatch")
				}
			} else if err := observeInitialLogin(t.Context(), &endpoint, r.loginIdentity); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := recoverAuthentication(relay); err != nil {
					t.Fatal(err)
				}
			}
			claimed := authenticationClaim(t, r)
			if len(claimed) != 1 || claimed[0].CommandID != core.GeneratedPromptAuthenticationRetry.CommandID(ordinal) {
				t.Fatalf("claimed %v, want one retry", claimed)
			}
			if _, _, owed := r.authenticationRetryIntent(); owed {
				t.Fatal("retry still owed")
			}
			if restart {
				return
			}
			_, token := r.loginIdentity.snapshot()
			diagnostic := core.TurnDiagnosticFromACP(core.HarnessKindCodex, &acp.RPCError{Code: acp.ErrorCodeAuthRequired, Message: "Authentication required"})
			diagnostic.LoginFingerprint = token
			if _, err := r.RecordCommandCompleted(claimed[0].CommandID, core.RelayCommandOutcomePrompt{StopReason: "error", Diagnostic: &diagnostic}); err != nil {
				t.Fatal(err)
			}
			if _, _, owed := r.authenticationRetryIntent(); owed {
				t.Fatal("API key failure created a retry")
			}
		})
	}
}
