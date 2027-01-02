// Port of mj-worker/src/stand_in_relay.rs.
//
// Stand-in relays for the controller and daemon tests.
//
// A test that needs a worker relay without a worker starts its test binary
// again as the relay: the child runs one exact test that calls a function
// here, which serves the relay protocol on standard input and output from a
// real relay journal. The test binaries of the controller and daemon both
// define those tests, under the names in core's test hooks, so either can
// start the relay. The environment each relay reads is defined there.
//
// Always built, as Rust builds it (#[doc(hidden)]): only a test binary that
// sets the stand-in environment reaches it. JSON fixtures are jsonvalue
// values, so a rewritten fixture keeps the member order serde_json (with
// preserve_order) keeps.
//
// Rust compiles the running prompt, the answered prompts, the journal write
// before a Close and the turn cancellation for Unix only, because only Unix
// tests used them. They are plain relay journal steps, so here a Windows
// test's relay does them as well (#1291).

package worker

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// standInJournalOwner is the leased relay's journal owner lock, held from
// the first session request to this process's exit. A package variable
// keeps the file reachable, so no finalizer closes it and drops the lock.
var standInJournalOwner *os.File //nolint:unused // holds the lock open until exit

// standInWithExtension is Rust's Path::with_extension: path with its file
// name's extension replaced by (or extended with) extension.
func standInWithExtension(path, extension string) string {
	name := filepath.Base(path)
	stem := name
	if dot := strings.LastIndexByte(name, '.'); dot > 0 {
		stem = name[:dot]
	}
	return filepath.Join(filepath.Dir(path), stem+"."+extension)
}

func standInExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func standInMust(err error, what string) {
	if err != nil {
		panic(fmt.Sprintf("%s: %v", what, err))
	}
}

// standInAppendLine appends line and a newline to the file at path,
// creating it.
func standInAppendLine(path, line, what string) {
	log, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o666)
	standInMust(err, what)
	_, err = fmt.Fprintln(log, line)
	standInMust(err, what)
	standInMust(log.Close(), what)
}

// standInSessionUpdate decodes a harness notification from its ACP JSON.
func standInSessionUpdate(text string) acpschema.SessionUpdate {
	var update acpschema.SessionUpdate
	standInMust(json.Unmarshal([]byte(text), &update), "decode a session update")
	return update
}

func standInWrite(writer io.Writer, response core.RelayResponseEnvelope, what string) {
	standInMust(core.WriteRelayFrame(writer, response), what)
}

func standInSubmitted(request core.RelayRequest) (core.RelayCommand, string, bool) {
	submit, ok := request.(core.RelayRequestSubmit)
	if !ok {
		return nil, "", false
	}
	return submit.Command, submit.CommandID, true
}

func standInSubmits[T core.RelayCommand](request core.RelayRequest) bool {
	command, _, ok := standInSubmitted(request)
	if !ok {
		return false
	}
	_, ok = command.(T)
	return ok
}

// latchFrameOutcome is what the stand-in relay does after it served one
// request.
type latchFrameOutcome int

const (
	// latchFrameContinue goes on to the next request.
	latchFrameContinue latchFrameOutcome = iota
	// latchFrameBreak ends the connection.
	latchFrameBreak
	// latchFrameExitAfterFlush flushes the relay and ends the process: the
	// reply is lost with it.
	latchFrameExitAfterFlush
	// latchFrameStallAndExit flushes the relay, keeps the reply back for
	// three seconds, and then ends the process.
	latchFrameStallAndExit
)

// standInPeerConfig is what a proxied connection asks of the stand-in relay
// daemon: the environment its parent test set for the stand-in, sent as the
// handshake header of the connection. MaxProtocol is Rust's Option<u32>: nil
// is written as null, and a peer that sends null speaks the request's own
// version.
type standInPeerConfig struct {
	CheckpointOnly          bool    `json:"checkpoint_only"`
	MaxProtocol             *uint32 `json:"max_protocol"`
	StartupDelayMs          uint64  `json:"startup_delay_ms"`
	RejectRelease           bool    `json:"reject_release"`
	LateWrite               *string `json:"late_write"`
	Running                 bool    `json:"running"`
	AnswerPrompts           bool    `json:"answer_prompts"`
	FreshNative             *string `json:"fresh_native"`
	ReplacedUnused          *string `json:"replaced_unused"`
	QuotaBarrierRace        bool    `json:"quota_barrier_race"`
	RecordSubagentAdmission bool    `json:"record_subagent_admission"`
	DropAdmissionCloseReply bool    `json:"drop_admission_close_reply"`
}

func standInOptionalEnv(name string) *string {
	if value, ok := os.LookupEnv(name); ok {
		return &value
	}
	return nil
}

func standInPeerConfigFromEnv() standInPeerConfig {
	delayMs := uint64(0)
	if value, ok := os.LookupEnv(core.LatchRelayStartupDelayMs); ok {
		parsed, err := strconv.ParseUint(value, 10, 64)
		standInMust(err, "parse the startup delay")
		delayMs = parsed
	}
	_, checkpointOnly := os.LookupEnv(core.LatchCheckpointOnly)
	_, rejectRelease := os.LookupEnv(core.LatchRelayRejectRelease)
	_, running := os.LookupEnv(core.LatchRelayRunning)
	_, answerPrompts := os.LookupEnv(core.LatchRelayAnswerPrompts)
	_, recordSubagentAdmission := os.LookupEnv(core.LatchRecordSubagentAdmission)
	_, dropAdmissionCloseReply := os.LookupEnv(core.LatchDropAdmissionCloseReply)
	maxProtocol := latchMaxProtocol()
	return standInPeerConfig{
		CheckpointOnly:          checkpointOnly,
		MaxProtocol:             &maxProtocol,
		StartupDelayMs:          delayMs,
		RejectRelease:           rejectRelease,
		LateWrite:               standInOptionalEnv(core.LatchRelayJournalsBeforeClose),
		Running:                 running,
		AnswerPrompts:           answerPrompts,
		FreshNative:             standInOptionalEnv(core.LatchRelayFreshNative),
		ReplacedUnused:          standInOptionalEnv(core.LatchRelayReplacedUnused),
		QuotaBarrierRace:        os.Getenv("MJ_TEST_QUOTA_BARRIER_RACE") == "1",
		RecordSubagentAdmission: recordSubagentAdmission,
		DropAdmissionCloseReply: dropAdmissionCloseReply,
	}
}

// latchOpenRelay is the relay a stand-in has open, tagged with the
// checkpoint-only mode it was opened in.
type latchOpenRelay struct {
	checkpointOnly bool
	relay          *DurableRelay
}

// latchRelayState is one stand-in relay: the journal it owns once the first
// request needs it. What the parent test asked of it travels with each
// request (standInPeerConfig).
type latchRelayState struct {
	root            string
	resumeDiscarded bool
	// relay is the open relay, tagged with the checkpoint-only mode it was
	// opened in.
	relay      *latchOpenRelay
	configured bool
}

// drop flushes what the relay holds in memory only, as Rust's Drop for
// LatchRelayState does when the state goes away.
func (s *latchRelayState) drop() {
	if s.relay != nil {
		_ = s.relay.relay.flushForCleanShutdown()
	}
}

func newLatchRelayState(root string) *latchRelayState {
	return &latchRelayState{root: root}
}

// handleRelayRequest answers one request that reaches the relay itself, and
// then runs the one step the worker runtime performs for what it claimed.
func (s *latchRelayState) handleRelayRequest(request *core.RelayRequestEnvelope, cfg *standInPeerConfig, readyAt time.Time, writer io.Writer) latchFrameOutcome {
	root := s.root
	checkpointOnly := cfg.CheckpointOnly
	maxProtocol := cfg.MaxProtocol
	rejectRelease := cfg.RejectRelease
	lateWrite := ""
	if cfg.LateWrite != nil {
		lateWrite = *cfg.LateWrite
	}
	journalsBeforeClose := cfg.LateWrite != nil
	running := cfg.Running
	answerPrompts := cfg.AnswerPrompts
	if s.relay != nil && s.relay.checkpointOnly != checkpointOnly {
		standInMust(s.relay.relay.flushForCleanShutdown(), "flush stand-in relay")
		s.relay.relay.Shutdown()
		s.relay = nil
		s.configured = false
	}
	if reserve, ok := request.Request.(core.RelayRequestReserveIdle); ok && standInExists(filepath.Join(root, "upgrade-goal-peer")) &&
		maxProtocol != nil && *maxProtocol < core.RelayIdleGoalIntentProtocol {
		accepted := false
		if s.relay != nil {
			barrier := s.relay.relay.OperationalState().CheckpointBarrier
			accepted = barrier != nil && *barrier == reserve.CommandID
		}
		if !accepted {
			panic("old worker's initial ReserveIdle rejects goal intent; only accepted-barrier confirmation is valid")
		}
	}
	if s.relay == nil {
		s.relay = &latchOpenRelay{
			checkpointOnly: checkpointOnly,
			relay:          openLatchRelay(root, checkpointOnly, running, cfg.FreshNative, cfg.ReplacedUnused),
		}
	}
	relay := s.relay.relay
	if command, commandID, ok := standInSubmitted(request.Request); ok && commandID == "discard-before-ready" {
		if _, clear := command.(core.RelayCommandClearQueuedPrompts); clear {
			s.resumeDiscarded = true
		}
	}
	discardReady := !standInExists(filepath.Join(root, "resume-discard-before-ready")) || s.resumeDiscarded
	if !checkpointOnly && !s.configured && !time.Now().Before(readyAt) && discardReady {
		// The harness still offers what a test seeded, or nothing.
		options := append([]acpschema.SessionConfigOption{}, relay.OperationalState().ConfigOptions...)
		_, err := relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: options})
		standInMust(err, "record the configured session")
		s.configured = true
	}
	if standInExists(filepath.Join(root, "test-native-not-ready")) {
		relay.setAcpReady(false)
	}
	if standInSubmits[core.RelayCommandBeginCheckpoint](request.Request) {
		state := relay.OperationalState()
		if !checkpointOnly && !state.NativeSessionIsReady() {
			panic("checkpoint submitted before current ACP startup finished")
		}
	}
	if cfg.QuotaBarrierRace {
		_, holding := request.Request.(core.RelayRequestHoldInPlaceMoveDispatch)
		if standInSubmits[core.RelayCommandBeginCheckpoint](request.Request) || holding {
			_, err := relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()})
			standInMust(err, "record a harness turn")
		}
		if standInSubmits[core.RelayCommandCancelTurn](request.Request) {
			panic("automatic quota Move cancelled new work")
		}
	}
	lateTurn := filepath.Join(root, "upgrade-late-turn")
	if standInExists(lateTurn) {
		switch request.Request.(type) {
		case core.RelayRequestStatus, core.RelayRequestAttach:
			standInMust(os.Remove(lateTurn), "remove the late turn marker")
			_, err := relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()})
			standInMust(err, "record a harness turn")
			origin := "test autonomous completion"
			_, err = relay.RecordObservation(core.RelayObservationHarnessTurnSettled{Origin: &origin, PromptInFlight: false})
			standInMust(err, "settle a harness turn")
		default:
		}
	}
	completeReply := filepath.Join(root, "complete-active-prompt-reply")
	if standInExists(completeReply) {
		switch request.Request.(type) {
		case core.RelayRequestStatus, core.RelayRequestAttach:
			if active := relay.OperationalState().ActivePrompt; active != nil {
				standInMust(os.Remove(completeReply), "remove the complete-active-prompt-reply marker")
				_, err := relay.RecordSessionUpdate(standInSessionUpdate(
					`{"sessionUpdate":"agent_message_chunk","messageId":"pre128-reply","content":{"type":"text","text":"finished"}}`))
				standInMust(err, "record the completed reply")
				_, err = relay.RecordCommandCompleted(active.CommandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
				standInMust(err, "complete the active prompt")
				if assessment := relay.OperationalState().Assessment; assessment != nil && assessment.Status == core.StatusPending {
					settled := *assessment
					action := core.AssessmentActionFinished
					settled.Status = core.StatusAssessed
					settled.Action = &action
					settled.Reason = "finished"
					standInMust(relay.storeAssessment(settled), "settle the completed turn assessment")
				}
			}
		default:
		}
	}
	// The harness keeps talking while a checkpoint barrier holds: this
	// lands one write of its own after the daemon's last look and before
	// its Close, through the same relay calls the worker runtime uses.
	if journalsBeforeClose && standInSubmits[core.RelayCommandClose](request.Request) {
		switch lateWrite {
		case core.LateHarnessNotification:
			_, err := relay.RecordSessionUpdate(standInSessionUpdate(
				`{"sessionUpdate":"session_info_update","title":"A title the harness chose after the turn"}`))
			standInMust(err, "record a harness notification")
		case core.LateHarnessQuestion:
			_, err := relay.RecordObservation(core.RelayObservationElicitationRequested{Request: core.ElicitationRequest{
				ID:      "late-question",
				Message: "May I continue?",
				Fields:  []core.ElicitationField{},
			}})
			standInMust(err, "record a harness question")
		default:
			panic(fmt.Sprintf("unknown late write %s", strconv.Quote(lateWrite)))
		}
	}
	if cfg.RecordSubagentAdmission {
		if admission, ok := request.Request.(core.RelayRequestSetSubagentAdmission); ok {
			recordTestSubagentAdmission(root, admission.Open)
			marker := filepath.Join(root, "drop-admission-close-reply-once")
			if !admission.Open && cfg.DropAdmissionCloseReply && !standInExists(marker) {
				standInMust(os.WriteFile(marker, []byte("dropped"), 0o666), "record the dropped close reply")
				return latchFrameBreak
			}
		}
	}
	var response core.RelayResponseEnvelope
	_, reserving := request.Request.(core.RelayRequestReserveIdle)
	_, operatorAway := request.Request.(core.RelayRequestSetOperatorAway)
	readRetiredRequest, readRetired := request.Request.(core.RelayRequestReadRetiredLogins)
	ackRetired, acknowledging := request.Request.(core.RelayRequestAckRetiredLogin)
	restart, restarting := request.Request.(core.RelayRequestRestartHarnessInPlace)
	_, holdingDispatch := request.Request.(core.RelayRequestHoldInPlaceMoveDispatch)
	holdFault := holdingDispatch && (standInExists(filepath.Join(root, "lose-in-place-hold-reply")) ||
		standInExists(filepath.Join(root, "internal-in-place-hold")) ||
		standInExists(filepath.Join(root, "reject-in-place-hold")))
	switch {
	case reserving && standInExists(filepath.Join(root, "upgrade-held-reviewer")):
		response = core.RelayResponseEnvelope{
			RequestID:       request.RequestID,
			ProtocolVersion: request.ProtocolVersion,
			Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadIdleReservation{}},
		}
	case rejectRelease && requestsCheckpointRelease(request):
		response = unparseableRequestResponse(request)
	case operatorAway:
		response = core.RelayResponseEnvelope{
			RequestID:       request.RequestID,
			ProtocolVersion: request.ProtocolVersion,
			Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: relay.OperationalState()}},
		}
	case readRetired || acknowledging:
		workerRoot := root
		if staged, err := os.ReadFile(filepath.Join(root, "staged-worker-root")); err == nil {
			workerRoot = string(staged)
		}
		var payload core.RelayResponsePayload
		if readRetired {
			deferred := relay.inPlaceMoveHoldActive()
			if !deferred {
				walPending, err := retiredLoginsDeferred(workerRoot)
				standInMust(err, "check for a pending reload")
				deferred = walPending
			}
			logins, hasMore := []core.RetiredLoginSnapshot{}, false
			if !deferred {
				var err error
				logins, hasMore, err = readRetiredLoginsPage(workerRoot, readRetiredRequest.After, core.RetiredLoginPageRawBytes)
				standInMust(err, "read retired logins")
			}
			payload = core.RelayResponsePayloadRetiredLogins{Logins: logins, HasMore: hasMore, Deferred: deferred}
		} else {
			standInMust(ackRetiredLogin(workerRoot, ackRetired.ID, ackRetired.Fingerprint), "acknowledge a retired login")
			payload = core.RelayResponsePayloadRetiredLoginAcknowledged{}
		}
		response = core.RelayResponseEnvelope{
			RequestID:       request.RequestID,
			ProtocolVersion: request.ProtocolVersion,
			Body:            core.RelayResponseBodyOk{Payload: payload},
		}
	case holdFault:
		// Fault injection for the dispatch-hold reply. reject refuses
		// before committing; the other two commit the hold in the worker
		// journal and then either lose the reply with the transport or
		// report Internal after the commit, as a failed snapshot persist
		// does.
		protocolVersion := capProtocol(maxProtocol, request.ProtocolVersion)
		reject := filepath.Join(root, "reject-in-place-hold")
		if standInExists(reject) {
			standInMust(os.Remove(reject), "remove the hold rejection marker")
			response = core.RelayResponseEnvelope{
				RequestID:       request.RequestID,
				ProtocolVersion: protocolVersion,
				Body: core.RelayError(core.RelayErrorCodeInvalidState,
					"dispatch is already held by another operation", false, nil),
			}
			break
		}
		response = relay.Handle(*request)
		if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
			panic(fmt.Sprintf("the fault injection must commit the hold first: %#v", response))
		}
		lost := filepath.Join(root, "lose-in-place-hold-reply")
		if standInExists(lost) {
			standInMust(os.Remove(lost), "remove the lost hold reply marker")
			return latchFrameExitAfterFlush
		}
		standInMust(os.Remove(filepath.Join(root, "internal-in-place-hold")), "remove the internal hold marker")
		response.Body = core.RelayError(core.RelayErrorCodeInternal,
			"persist relay snapshot failed after commit", true, nil)
	case restarting:
		var body core.RelayResponseBody
		restarted := core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadHarnessRestartedInPlace{}}
		if standInExists(filepath.Join(root, "supersede-in-place-restart")) {
			// A worker that no longer owes the retry the Move carries.
			body = core.RelayResponseBodyError{Error: core.NewRelayProtocolError(core.RelayErrorCodeInvalidState,
				"the worker no longer owes the authentication retry that authorized this Move", false,
				core.RelayErrorDetailLoginRecoverySuperseded{OperationID: restart.OperationID})}
		} else if standInExists(filepath.Join(root, "reject-in-place-restart")) {
			body = core.RelayError(core.RelayErrorCodeInvalidState,
				"cannot restart harness in place while a turn or effectful command is in progress", true, nil)
		} else {
			decision, refusal := relay.admitInPlaceHarnessRestart(restart.OperationID, restart.ExpectedStoreID)
			switch {
			case refusal != nil:
				body = core.RelayResponseBodyError{Error: *refusal}
			case decision == InPlaceHarnessRestartAlreadyRestarted:
				body = restarted
			default:
				workerRoot := root
				if staged, err := os.ReadFile(filepath.Join(root, "staged-worker-root")); err == nil {
					workerRoot = string(staged)
				}
				promoted := func() error {
					if restart.CandidateID != nil {
						if _, err := validateReloadCandidate(workerRoot, *restart.CandidateID, restart.OperationID, restart.ExpectedStoreID); err != nil {
							return err
						}
						pending := core.PendingInPlaceReload{
							OperationID:     restart.OperationID,
							ExpectedStoreID: restart.ExpectedStoreID,
							CandidateID:     *restart.CandidateID,
						}
						if evidenceLaunchID != "" {
							owner, err := WorkerRootOwnerAcquire(workerRoot)
							if err != nil {
								return err
							}
							defer owner.Release()
							err = owner.AdvanceSettingsRevision()
							if err != nil {
								return err
							}
						}
						if err := commitPendingReload(workerRoot, &pending); err != nil {
							return err
						}
						if err := relay.markInPlaceHarnessCommitted(restart.OperationID, restart.ExpectedStoreID); err != nil {
							return err
						}
						if _, err := applyCommittedReload(workerRoot, &pending); err != nil {
							return err
						}
						// Mirror the worker's post-bridge GC: the apply
						// retires the candidate, and cleanup is a separate
						// worker-owned pass.
						sweepRetiredCandidate(workerRoot, *restart.CandidateID)
						return nil
					}
					return restart.LaunchConfig.Write(filepath.Join(workerRoot, workerRootLayout.Settings))
				}()
				if promoted != nil {
					panic(fmt.Sprintf("stand-in candidate promotion failed: %v", promoted))
				}
				if standInExists(filepath.Join(root, "fail-in-place-after-commit")) {
					message := "replacement harness failed after commit"
					standInMust(relay.markInPlaceHarnessFailedAfterCommit(restart.OperationID, restart.ExpectedStoreID, message),
						"record the failure after commit")
					exit, err := json.Marshal(struct {
						Reason                string `json:"reason"`
						HarnessStartupFailure struct {
							Message string `json:"message"`
						} `json:"harness_startup_failure"`
					}{Reason: message, HarnessStartupFailure: struct {
						Message string `json:"message"`
					}{message}})
					standInMust(err, "encode the worker exit")
					standInMust(os.WriteFile(filepath.Join(workerRoot, workerRootLayout.ExitEvidence), exit, 0o666), "write the worker exit")
					body = core.RelayResponseBodyError{Error: core.NewRelayProtocolError(core.RelayErrorCodeInternal, message, false,
						core.RelayErrorDetailReloadFailedAfterCommit{OperationID: restart.OperationID})}
				} else if err := relay.markInPlaceHarnessRestarted(restart.OperationID, restart.ExpectedStoreID); err != nil {
					body = core.RelayError(core.RelayErrorCodeInternal,
						fmt.Sprintf("complete in-place harness restart: %v", err), false, nil)
				} else {
					lost := filepath.Join(root, "lose-in-place-restart-reply")
					if standInExists(lost) {
						standInMust(os.Remove(lost), "remove the lost reply marker")
						return latchFrameExitAfterFlush
					}
					// The reply is still coming when the controller leaves.
					stalled := filepath.Join(root, "stall-in-place-restart-reply")
					if standInExists(stalled) {
						standInMust(os.Remove(stalled), "remove the stalled reply marker")
						return latchFrameStallAndExit
					}
					body = restarted
				}
			}
		}
		response = core.RelayResponseEnvelope{
			RequestID:       request.RequestID,
			ProtocolVersion: capProtocol(maxProtocol, request.ProtocolVersion),
			Body:            body,
		}
	case parkRequestOf(request.Request) != nil:
		envelope := *request
		envelope.ProtocolVersion = core.RelayProtocolVersion
		response = standInParkAnswer(relay, &envelope, filepath.Join(root, "park-processes"))
		response.ProtocolVersion = capProtocol(maxProtocol, request.ProtocolVersion)
	case standInParkCommit(request.Request):
		relay.unfinishedToolRequests = func() int {
			unfinished := 0
			for _, queued := range standInQueueValues[core.SubagentToolRequest](readTestSubagentQueue(testSubagentQueuePath(root)), "requests") {
				if !queued.Action.SideEffectFree() {
					unfinished++
				}
			}
			return unfinished
		}
		attempt := tryAcceptQuiesce(relay, &runtimeEventGate{}, &quiesceMutationGate{}, request.Request)
		response = core.RelayResponseEnvelope{RequestID: request.RequestID,
			ProtocolVersion: capProtocol(maxProtocol, request.ProtocolVersion), Body: attempt.answer}
	default:
		if queued := subagentConnectionResponse(request); queued != nil {
			response = *queued
			break
		}
		// Run the current durable relay's behavior while speaking the
		// older version negotiated by this test worker.
		envelope := *request
		if maxProtocol != nil {
			envelope.ProtocolVersion = core.RelayProtocolVersion
		}
		response = relay.Handle(envelope)
		if maxProtocol != nil {
			response.ProtocolVersion = min(*maxProtocol, core.RelayProtocolVersion)
			if response.ProtocolVersion < core.RelayLastReplyIDProtocol {
				stripPre128ReplyFields(&response)
			}
		}
	}
	// A parent test can have the worker report a failed harness preparation.
	if body, err := os.ReadFile(filepath.Join(root, "preparation.json")); err == nil {
		preparation, err := core.UnmarshalHarnessPreparationJSON(body)
		standInMust(err, "decode the harness preparation")
		response.Body = withStandInPreparation(response.Body, preparation, filepath.Join(root, "active-user-shell.json"))
	}
	disconnected := core.WriteRelayFrame(writer, response) != nil
	bufferedTurn := filepath.Join(root, "idle-suspend-buffered-turn")
	if reservation, ok := response.Body.(core.RelayResponseBodyOk); ok && standInExists(bufferedTurn) {
		if suspend, ok := reservation.Payload.(core.RelayResponsePayloadSuspendReservation); ok && suspend.Ordinal != nil {
			standInMust(os.Remove(bufferedTurn), "remove the buffered turn marker")
			_, err := relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()})
			standInMust(err, "record a harness turn")
		}
	}
	if checkpointOnly {
		standInMust(relay.DispatchCheckpointOnly(), "dispatch the checkpoint-only relay")
	}
	claimed, err := relay.ClaimPendingCommands(true)
	standInMust(err, "claim relay commands")
	for _, command := range claimed {
		switch command.Command.(type) {
		case core.RelayCommandBeginCheckpoint:
			_, err := relay.RecordCheckpointReady(command.CommandID)
			standInMust(err, "report the checkpoint barrier ready")
		case core.RelayCommandPrompt:
			if !answerPrompts {
				continue
			}
			_, err := relay.RecordSessionUpdate(standInSessionUpdate(fmt.Sprintf(
				`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}`, strconv.Quote(core.LatchRelayAnswer))))
			standInMust(err, "answer the prompt")
			_, err = relay.RecordCommandCompleted(command.CommandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
			standInMust(err, "complete the answered prompt")
		case core.RelayCommandParkQuestion:
			// The agent answers what the file holds, or nothing.
			waitingFor, err := os.ReadFile(filepath.Join(root, "park-waiting-for"))
			if err == nil {
				standInMust(relay.recordParkAnswer(string(waitingFor)), "answer the park question")
			} else if !errors.Is(err, fs.ErrNotExist) {
				standInMust(err, "read the answer to the park question")
			}
			_, err = relay.RecordCommandCompleted(command.CommandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
			standInMust(err, "complete the park question")
		case core.RelayCommandClose:
			if !journalsBeforeClose {
				continue
			}
			_, err := relay.RecordCommandCompleted(command.CommandID, core.RelayCommandOutcomeClosed{})
			standInMust(err, "close the relay")
		case core.RelayCommandCancelTurn:
			active := relay.OperationalState().ActivePrompt
			if active == nil {
				panic("a prompt to cancel")
			}
			promptID := active.CommandID
			_, err := relay.RecordCommandCompleted(command.CommandID, core.RelayCommandOutcomeCancelled{})
			standInMust(err, "complete the cancellation")
			if standInExists(filepath.Join(root, "unsettled-cancellation")) {
				standInMust(os.WriteFile(filepath.Join(root, "cancellation-accepted"), []byte("accepted"), 0o666), "record the accepted cancellation")
				continue
			}
			if steering := relay.OperationalState().Steering; steering != nil && steering.Status == core.SteeringStatusPending {
				_, err = relay.RecordCommandCompleted(steering.CommandID, core.RelayCommandOutcomeSteeringReturned{
					QueuedCommandID: steering.QueuedPromptID,
				})
				standInMust(err, "return the pending steer")
			}
			_, err = relay.RecordCommandCompleted(promptID, core.RelayCommandOutcomePrompt{StopReason: "cancelled"})
			standInMust(err, "complete the cancelled prompt")
		default:
		}
	}
	if disconnected {
		return latchFrameBreak
	}
	return latchFrameContinue
}

// standInParkAnswer answers a reservation nobody asked for, or the question
// that precedes a park, as the worker does. path holds how many processes the
// worker finds running; no file means none.
func standInParkAnswer(relay *DurableRelay, request *core.RelayRequestEnvelope, path string) core.RelayResponseEnvelope {
	// Not closed: that would shut down the relay, which this stand-in keeps
	// using. The cell's idle writer ends with the process.
	cell := NewRelayCell(relay)
	offered := ""
	relay.parkToolBlocker = &offered
	return decidePark(context.Background(), cell, *request, *parkRequestOf(request.Request), nil, &WorkObserver{}, nil,
		func(*WorkObserver) core.Observed[core.ProcessFacts] {
			data, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				return core.ObservedKnown(core.ProcessFacts{})
			}
			standInMust(err, "read the process count")
			running, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32)
			standInMust(err, "parse the process count")
			return core.ObservedKnown(core.ProcessFacts{Running: uint32(running)})
		})
}

func standInParkCommit(request core.RelayRequest) bool {
	quiesce, ok := request.(core.RelayRequestRequestQuiesce)
	return ok && quiesce.Park
}

// capProtocol is `max_protocol.map(|limit| limit.min(RELAY_PROTOCOL_VERSION))
// .unwrap_or(requested)`.
func capProtocol(maxProtocol *uint32, requested uint32) uint32 {
	if maxProtocol == nil {
		return requested
	}
	return min(*maxProtocol, core.RelayProtocolVersion)
}

func stripPre128ReplyFields(response *core.RelayResponseEnvelope) {
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		return
	}
	clearReply := func(state *core.RelayOperationalState) {
		state.LastReplyItemID = ""
		state.LastReplyItemOrdinal = 0
		state.LastReplyItemKnown = false
	}
	switch payload := ok.Payload.(type) {
	case core.RelayResponsePayloadStatus:
		clearReply(&payload.State)
		ok.Payload = payload
		response.Body = ok
	case core.RelayResponsePayloadAttached:
		clearReply(&payload.State)
		if payload.StateDigest != nil {
			if digest, err := core.RelayStateDigest(&payload.State); err == nil {
				payload.StateDigest = &digest
			}
		}
		ok.Payload = payload
		response.Body = ok
	default:
	}
}

// latchMaxProtocol is the newest relay protocol the stand-in speaks.
func latchMaxProtocol() uint32 {
	if value, err := strconv.ParseUint(os.Getenv(core.LatchRelayMaxProtocol), 10, 32); err == nil {
		return uint32(value)
	}
	return core.RelayChangeWaitProtocol
}

// handlePreRelayRequest logs the request for the parent test and answers the
// ones that never reach the relay: the hello, the sub-agent queue requests
// and the connection-only requests. It reports whether it answered.
func handlePreRelayRequest(root string, request *core.RelayRequestEnvelope, maxProtocol uint32, writer io.Writer) bool {
	if _, ok := os.LookupEnv(core.LatchRejectProjectMemory); ok &&
		strings.Contains(core.RelayRequestMethodName(request.Request), "project_memory") {
		panic("idle worker upgrade must not require a project-memory transfer")
	}
	if standInExists(filepath.Join(root, "upgrade-goal-peer")) {
		name := core.RelayRequestMethodName(request.Request)
		switch {
		case standInSubmits[core.RelayCommandBeginCheckpoint](request.Request):
			name = "begin_checkpoint"
		case standInSubmits[core.RelayCommandCancelTurn](request.Request):
			name = "cancel_turn"
		}
		standInAppendLine(filepath.Join(root, "upgrade-requests.log"), name, "log an upgrade request")
	}
	if mode, record := os.LookupEnv("MJ_TEST_RECORD_IN_PLACE_MOVE_REQUESTS"); record {
		name := ""
		switch req := request.Request.(type) {
		case core.RelayRequestHoldInPlaceMoveDispatch, core.RelayRequestDiscardHeldMoveCommands,
			core.RelayRequestSubmitFront, core.RelayRequestReleaseInPlaceMoveDispatch:
			name = core.RelayRequestMethodName(req)
		case core.RelayRequestRestartHarnessInPlace:
			name = core.RelayRequestMethodName(req)
			if mode == "purpose" {
				name += " " + string(req.IdleFor)
				if login := req.LoginRecovery; login != nil {
					name += fmt.Sprintf(" %d/%s", login.CompletedOrdinal, login.RejectedLogin)
				}
			}
		default:
		}
		if standInSubmits[core.RelayCommandInstallPromptContext](request.Request) {
			name = "install_prompt_context"
		}
		if name != "" {
			standInAppendLine(filepath.Join(root, "in-place-move-requests.log"), name, "log an in-place move request")
		}
	}
	// A worker that dies while its harness starts: it has accepted the
	// connection and answered readiness, and then goes away.
	if _, waiting := request.Request.(core.RelayRequestWaitForChange); waiting &&
		standInExists(filepath.Join(root, "exit-while-waiting-for-native")) {
		layout, err := core.LocalWorkerRootLayout(root)
		standInMust(err, "select stand-in layout")
		standInMust(os.Rename(filepath.Join(root, "exit-while-waiting-for-native"), filepath.Join(root, layout.ExitEvidence)), "publish worker exit")
		os.Exit(1)
	}
	var payload core.RelayResponsePayload
	switch hello := request.Request.(type) {
	case core.RelayRequestHello:
		payload = core.RelayResponsePayloadHello{
			Negotiated: min(maxProtocol, hello.Supported.Max),
			// The stand-in always negotiates down to its configured
			// protocol, as the Rust one does.
			RelayVersion: "older-protocol-test",
			SessionID:    core.LatchRelaySession,
		}
	case core.RelayRequestBeginLiveBaseline:
		if _, lost := os.LookupEnv(core.LatchRelayLostHistory); lost {
			payload = core.RelayResponsePayloadLiveBaselineWaiting{Blockers: []string{"a running turn"}}
		}
	case core.RelayRequestPollSubagentQueue, core.RelayRequestWaitForChange, core.RelayRequestSubagentRequests:
		if response := subagentConnectionResponse(request); response != nil {
			payload = response.Body.(core.RelayResponseBodyOk).Payload
		}
	default:
	}
	if payload != nil {
		protocolVersion := request.ProtocolVersion
		if hello, ok := payload.(core.RelayResponsePayloadHello); ok {
			protocolVersion = hello.Negotiated
		}
		standInWrite(writer, core.RelayResponseEnvelope{
			RequestID:       request.RequestID,
			ProtocolVersion: protocolVersion,
			Body:            core.RelayResponseBodyOk{Payload: payload},
		}, "answer a queue or hello request")
		return true
	}
	// Connection-only requests must not open another journal owner while
	// the control connection holds the relay.
	if refusal := connectionOnlyRefusal(request); refusal != nil {
		standInWrite(writer, *refusal, "answer a connection-only request")
		return true
	}
	return false
}

// ServeLatchRelay is the relay server half of the checkpoint latch test.
//
// A durable relay only reports a checkpoint barrier ready once a dispatch
// driver claims it, so this also runs the one step the worker runtime
// performs for a barrier. It does nothing unless a parent test points it at
// a relay journal root.
func ServeLatchRelay() {
	root, ok := os.LookupEnv(core.LatchRelayRoot)
	if !ok {
		return
	}
	layoutRoot := root
	if staged, err := os.ReadFile(filepath.Join(root, "staged-worker-root")); err == nil {
		layoutRoot = string(staged)
	}
	standInMust(SetWorkerRootLayout(layoutRoot), "select stand-in worker layout")
	if os.Getenv("MJ_TEST_FENCED_RELAY") == "1" {
		SetEvidenceLaunchID("stand-in-launch")
	}
	if runLatchRelayDaemonIfAsked(root) {
		return
	}
	serveStandInStdio(func(stdin io.Reader, stdout io.Writer) {
		serveLatchRelayConnection(root, bufio.NewReader(stdin), stdout)
	})
}

// StandInRelayCommand is the command a parent test runs for one connection to
// a stand-in relay: this test binary again, running only childTest, whose body
// calls ServeLatchRelay or ServeLeasedRelay. The binary itself is the whole
// proxy, so a client that kills the proxy ends all of it on every operating
// system; a shell pipeline around it would leave processes behind on Windows,
// which has no process groups (#2175).
func StandInRelayCommand(childTest string) core.CommandSpec {
	executable, err := os.Executable()
	if err != nil {
		panic(fmt.Sprintf("locate the test binary: %v", err))
	}
	return core.NewCommandSpec(executable, []string{"-test.run", "^" + childTest + "$"})
}

// serveStandInStdio runs one stand-in relay connection as the rest of this
// process's life. serve answers requests from stdin with frames on stdout,
// and the relay client parses every stdout line as a frame, so nothing else
// may write there.
//
// StandInRelayCommand runs the child without -test.v, so the test framework
// writes nothing before the child test's body. It writes its verdict when the
// body returns (PASS, or --- FAIL after a panic), and the client can still be
// reading then, waiting for the end of a connection the relay ended. So the
// child never returns to the framework: it exits when serve does, and reports
// a panic on stderr itself.
func serveStandInStdio(serve func(stdin io.Reader, stdout io.Writer)) {
	defer func() {
		if recovered := recover(); recovered != nil {
			fmt.Fprintf(os.Stderr, "panic: %v\n\n%s", recovered, debug.Stack())
			os.Exit(2)
		}
	}()
	if stdin, serves := standInConnectionStarts(); serves {
		serve(stdin, os.Stdout)
	} else {
		// A worker that is not there: its first request goes unanswered.
		_, _ = bufio.NewReader(stdin).ReadString('\n')
	}
	os.Exit(0)
}

// standInConnectionStarts steps the child through the start of its
// connection (see core.StandInRelayStarts and the settings beside it). It
// returns the connection's input and whether the child serves it.
func standInConnectionStarts() (stdin io.Reader, serves bool) {
	stdin = os.Stdin
	if starts, ok := os.LookupEnv(core.StandInRelayStarts); ok {
		standInAppendLine(starts, strconv.Itoa(os.Getpid()), "record this stand-in relay start")
	}
	if hold, ok := os.LookupEnv(core.StandInRelayStartHold); ok && standInExists(hold) {
		standInMust(os.WriteFile(standInWithExtension(hold, "reached"), []byte("held"), 0o666), "record the held stand-in relay start")
		// No deadline: the hold lasts until the test releases it or the
		// client goes. A client that drops the connection kills the child,
		// but one that dies, as a test process does when it fails or a guard
		// exits it, only closes stdin; without watching for that the child
		// would hold for good.
		ahead := readStandInStdinAhead(os.Stdin)
		stdin = ahead
		for release := standInWithExtension(hold, "release"); !standInExists(release); {
			if ahead.ended() {
				os.Exit(0)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if serves, ok := os.LookupEnv(core.StandInRelayServesWhile); ok {
		return stdin, standInExists(serves)
	}
	return stdin, true
}

// standInStdinAhead is stdin read ahead into memory as it arrives, so a held
// child sees it end without taking from the connection what the client sent.
type standInStdinAhead struct {
	mu       sync.Mutex
	buffered []byte
	// err is how stdin ended (io.EOF when the client closed it), nil while
	// it is open.
	err error
	// changed is closed, and replaced, when data arrives or stdin ends.
	changed chan struct{}
}

func readStandInStdinAhead(stdin io.Reader) *standInStdinAhead {
	ahead := &standInStdinAhead{changed: make(chan struct{})}
	go func() {
		chunk := make([]byte, 32*1024)
		for {
			n, err := stdin.Read(chunk)
			ahead.mu.Lock()
			ahead.buffered = append(ahead.buffered, chunk[:n]...)
			if err != nil {
				ahead.err = err
			}
			close(ahead.changed)
			ahead.changed = make(chan struct{})
			ahead.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return ahead
}

func (a *standInStdinAhead) Read(p []byte) (int, error) {
	for {
		a.mu.Lock()
		if len(a.buffered) > 0 {
			n := copy(p, a.buffered)
			a.buffered = a.buffered[n:]
			a.mu.Unlock()
			return n, nil
		}
		if a.err != nil {
			err := a.err
			a.mu.Unlock()
			return 0, err
		}
		changed := a.changed
		a.mu.Unlock()
		<-changed
	}
}

func (a *standInStdinAhead) ended() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.err != nil
}

// recordLatchRelayStart records this start so a parent test can tell a
// reconnect from a reused connection.
func recordLatchRelayStart() {
	if starts, ok := os.LookupEnv(core.LatchRelayStarts); ok {
		standInAppendLine(starts, strconv.Itoa(os.Getpid()), "record this relay start")
	}
}

// The latch relay's journal and staged launch settings live in different
// roots. A test may open the relay before publishing any settings.
func standInLaunchPrefixes(root string) launchPrefixes {
	staged, err := os.ReadFile(filepath.Join(root, "staged-worker-root"))
	if errors.Is(err, fs.ErrNotExist) {
		return launchPrefixes{}
	}
	standInMust(err, "read the stand-in worker root")
	workerRoot := string(staged)
	layout, err := core.LocalWorkerRootLayout(workerRoot)
	standInMust(err, "select the stand-in launch layout")
	settings, err := os.ReadFile(filepath.Join(workerRoot, layout.Settings))
	if errors.Is(err, fs.ErrNotExist) {
		return launchPrefixes{}
	}
	standInMust(err, "read the stand-in launch settings")
	var prefixes launchPrefixes
	standInMust(json.Unmarshal(settings, &prefixes), "decode the stand-in launch settings")
	return prefixes
}

// openLatchRelay opens the latch test's relay journal the first time a
// request needs it, recording what a worker would have recorded by then.
func openLatchRelay(root string, checkpointOnly, running bool, fresh, replacedUnused *string) *DurableRelay {
	var relay *DurableRelay
	var err error
	if checkpointOnly {
		relay, err = DurableRelayOpenForCheckpoint(root, core.LatchRelaySession, "1.0.0")
	} else {
		relay, err = durableRelayOpenWithHarness(root, core.LatchRelaySession, "1.0.0", false, nil, nil, standInLaunchPrefixes(root))
	}
	standInMust(err, "open the test relay journal")
	relay.SetTurnVerdictHarness(core.HarnessKindCodex)
	if os.Getenv("MJ_TEST_CLAUDE_RELAY") == "1" {
		relay.SetTurnVerdictHarness(core.HarnessKindClaude)
	}
	// The harness session starts: the worker claims its Move first.
	standInMust(relay.BeginPendingParkedMove(), "claim the parked Move")
	if relay.OperationalState().NativeSessionID == nil {
		// A launch that names no native session has nothing to load, so the
		// worker opens a new one and has nothing to report.
		launchNamesNative := func() bool {
			layout, err := core.LocalWorkerRootLayout(root)
			standInMust(err, "select stand-in layout")
			settings := layout.Settings
			launch, err := core.WorkerLaunchConfigRead(filepath.Join(root, settings))
			standInMust(err, "read the stand-in worker's launch configuration")
			return launch.NativeSessionID != nil
		}
		switch {
		case fresh != nil && !launchNamesNative():
			_, err := relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: *fresh})
			standInMust(err, "record the opened session")
		case fresh != nil:
			replaced := replacedUnused
			// What a worker restored from a checkpoint journals when the
			// harness cannot reload the archived native session and this
			// session never used it.
			_, err := relay.RecordObservation(core.RelayObservationSessionRestarted{})
			standInMust(err, "record the restarted session")
			_, err = relay.RecordObservation(core.RelayObservationWarning{
				Message: "Claude Code has no native session native-session and this session never used it; continuing in a new empty session",
			})
			standInMust(err, "record the warning")
			_, err = relay.RecordObservation(core.RelayObservationSessionOpened{
				NativeSessionID:               *fresh,
				ReplacedUnusedNativeSessionID: replaced,
			})
			standInMust(err, "record the opened session")
		default:
			_, err := relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native-session", Resumed: true})
			standInMust(err, "record the opened session")
		}
	}
	// The session is open: the Move commits before the harness is configured
	// and before any work.
	standInMust(relay.completeStartupPrefixes(), "apply launch prefixes")
	if state := relay.OperationalState(); !state.Goal.Synchronized() && !checkpointOnly {
		_, err := relay.RecordSessionUpdate(standInSessionUpdate(
			`{"sessionUpdate":"session_info_update","_meta":{"goal":null,"execution":{"version":1,"status":"idle"}}}`))
		standInMust(err, "record the goal")
	}
	if running && relay.OperationalState().ActivePrompt == nil &&
		!standInExists(filepath.Join(root, "cancellation-accepted")) {
		response := relay.Handle(core.RelayRequestEnvelope{
			RequestID:       "seed-running-request",
			ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestSubmit{
				CommandID: "seed-running-prompt",
				Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{
					Kind: acpschema.ContentBlockKindText,
					Text: &acpschema.TextContent{Text: "running"},
				}}},
			},
		})
		ok, isOk := response.Body.(core.RelayResponseBodyOk)
		if _, accepted := ok.Payload.(core.RelayResponsePayloadAccepted); !isOk || !accepted {
			panic(fmt.Sprintf("the running prompt was not accepted: %#v", response.Body))
		}
		claimed, err := relay.ClaimPendingCommands(true)
		standInMust(err, "seed the running prompt")
		if len(claimed) != 1 || claimed[0].CommandID != "seed-running-prompt" {
			panic(fmt.Sprintf("claimed %#v", claimed))
		}
	}
	if _, lost := os.LookupEnv(core.LatchRelayLostHistory); lost {
		response := relay.Handle(core.RelayRequestEnvelope{
			RequestID:       "acknowledge-history",
			ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestAcknowledge{
				ThroughOrdinal: relay.LatestOrdinal(),
				ThroughDigest:  relay.LatestDigest(),
			},
		})
		if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
			panic(fmt.Sprintf("the history was not acknowledged: %#v", response.Body))
		}
	}
	return relay
}

// holdNamedRelayCommand: see core.LatchRelayHoldCommand. Only the first
// matching request waits. Rust runs it on Unix only.
func holdNamedRelayCommand(request core.RelayRequest) {
	command, hasCommand := os.LookupEnv(core.LatchRelayHoldCommand)
	path, hasPath := os.LookupEnv(core.LatchRelayHoldPath)
	if !hasCommand || !hasPath {
		return
	}
	matches := false
	switch {
	case standInSubmits[core.RelayCommandBeginCheckpoint](request):
		matches = command == "begin_checkpoint"
	case command == "read_checkpoint_native_use":
		_, matches = request.(core.RelayRequestReadCheckpointNativeUse)
	case standInSubmits[core.RelayCommandClose](request):
		matches = command == "close"
	}
	reached := standInWithExtension(path, "reached")
	if !matches || standInExists(reached) {
		return
	}
	standInMust(os.WriteFile(reached, []byte("held"), 0o666), "record the held relay command")
	release := standInWithExtension(path, "release")
	deadline := time.Now().Add(30 * time.Second)
	for !standInExists(release) {
		if !time.Now().Before(deadline) {
			panic(fmt.Sprintf("the parent test never released the held %s", command))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testSubagentQueuePath(relayRoot string) string {
	return filepath.Join(filepath.Dir(relayRoot), core.LatchRelaySession, "subagents.json")
}

// emptyTestSubagentQueue is a fixture queue with no requests or results.
func emptyTestSubagentQueue() jsonvalue.Object {
	return standInObject("requests", jsonvalue.Object{}, "results", jsonvalue.Object{})
}

func readTestSubagentQueue(path string) jsonvalue.Object {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return emptyTestSubagentQueue()
	}
	if err != nil {
		panic(fmt.Sprintf("read fixture sub-agent queue: %v", err))
	}
	queue, err := jsonvalue.Parse(data)
	if err != nil {
		panic(fmt.Sprintf("parse fixture sub-agent queue: %v", err))
	}
	object, ok := queue.(jsonvalue.Object)
	if !ok {
		panic("parse fixture sub-agent queue: not an object")
	}
	return object
}

func writeTestSubagentQueue(path string, queue jsonvalue.Object, what string) {
	body, err := jsonvalue.Marshal(queue)
	standInMust(err, what)
	standInMust(core.AtomicWrite(path, body), what)
}

func recordTestSubagentAdmission(relayRoot string, open bool) {
	queuePath := testSubagentQueuePath(relayRoot)
	queue := readTestSubagentQueue(queuePath)
	transitions, ok := standInGet(queue, "admission_transitions")
	if items, isArray := transitions.([]any); ok && isArray {
		queue.Set("admission_transitions", append(slices.Clone(items), open))
	} else {
		queue.Set("admission_transitions", []any{open})
	}
	queue.Set("mutating_admission_open", open)
	writeTestSubagentQueue(queuePath, queue, "persist fake worker sub-agent admission")
}

// connectionOnlyRefusal: project-memory and live-sync connections run beside
// the session's own, which owns the control journal. A worker serves them at
// the connection layer, without the journal; these stand-ins have no such
// endpoints, so they answer as DurableRelay does without opening a second
// journal writer. Opening one is not read-only: it saves the snapshot and
// settles interrupted work, so its journal diverges from the control
// connection's. Nil for any other request.
func connectionOnlyRefusal(request *core.RelayRequestEnvelope) *core.RelayResponseEnvelope {
	switch request.Request.(type) {
	case core.RelayRequestProjectMemorySnapshot, core.RelayRequestProjectMemoryTransfer,
		core.RelayRequestInstallProjectMemorySnapshot, core.RelayRequestReplaceProjectMemoryTree,
		core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync, core.RelayRequestReadSyncRange, core.RelayRequestReleaseSync:
	default:
		return nil
	}
	return &core.RelayResponseEnvelope{
		RequestID:       request.RequestID,
		ProtocolVersion: request.ProtocolVersion,
		Body:            core.RelayError(core.RelayErrorCodeInvalidState, "connection-only requests must be handled by the live relay transport", false, nil),
	}
}

// standInQueueValues decodes each member of the queue's section object.
func standInQueueValues[T any](queue jsonvalue.Object, section string) []T {
	values := []T{}
	members, _ := standInGet(queue, section)
	object, _ := members.(jsonvalue.Object)
	for _, member := range object {
		encoded, err := jsonvalue.Marshal(member.Value)
		standInMust(err, "encode a fixture queue entry")
		var value T
		standInMust(json.Unmarshal(encoded, &value), "decode a fixture queue entry")
		values = append(values, value)
	}
	return values
}

// subagentConnectionResponse answers the sub-agent queue requests from the
// fixture queue beside the relay root; nil for any other request.
func subagentConnectionResponse(request *core.RelayRequestEnvelope) *core.RelayResponseEnvelope {
	var queuePath *string
	if root, ok := os.LookupEnv(core.LatchRelayRoot); ok {
		path := testSubagentQueuePath(root)
		queuePath = &path
	}
	queue := emptyTestSubagentQueue()
	if queuePath != nil {
		queue = readTestSubagentQueue(*queuePath)
	}
	requests := func() []core.SubagentToolRequest {
		return standInQueueValues[core.SubagentToolRequest](queue, "requests")
	}
	results := func() []core.SubagentToolResult { return standInQueueValues[core.SubagentToolResult](queue, "results") }
	var payload core.RelayResponsePayload
	switch r := request.Request.(type) {
	case core.RelayRequestPollSubagentQueue:
		acknowledged := uint64(0)
		if r.Acknowledged != nil {
			acknowledged = *r.Acknowledged
		}
		changes := []core.SubagentQueueChange{}
		for _, queued := range requests() {
			changes = append(changes, core.SubagentQueueChangeRequest{Request: queued})
		}
		for _, result := range results() {
			changes = append(changes, core.SubagentQueueChangeCompleted{Completion: core.SubagentCompletionFrom(&result)})
		}
		payload = core.RelayResponsePayloadSubagentQueue{Page: core.SubagentQueuePage{
			Sequence: acknowledged + 1,
			Changes:  changes,
			HasMore:  false,
		}}
	case core.RelayRequestSubagentRequests:
		payload = core.RelayResponsePayloadSubagentRequests{Requests: requests(), Results: results()}
	case core.RelayRequestClaimSubagentRequests:
		held := map[string]struct{}{}
		for _, queued := range requests() {
			held[queued.RequestID] = struct{}{}
		}
		claimed := []string{}
		for _, id := range r.RequestIDs {
			if _, ok := held[id]; ok {
				claimed = append(claimed, id)
			}
		}
		claimedPayload := core.RelayResponsePayloadSubagentRequestsClaimed{Claimed: claimed}
		if request.ProtocolVersion >= core.RelayPeerDeliveryEvidenceProtocol {
			claimedPayload.PeerMayHaveDeliveredRequestIDs = &[]string{}
		}
		payload = claimedPayload
	case core.RelayRequestCompleteSubagentRequest:
		if queuePath == nil {
			panic("fixture queue root")
		}
		pending, _ := standInGet(queue, "requests")
		pendingObject, _ := pending.(jsonvalue.Object)
		pendingObject = pendingObject.Clone()
		// serde_json's Map::remove with preserve_order swaps the last member
		// into the removed one's place.
		pendingObject.SwapDelete(r.Result.RequestID)
		queue.Set("requests", pendingObject)
		finished, _ := standInGet(queue, "results")
		finishedObject, _ := finished.(jsonvalue.Object)
		finishedObject = finishedObject.Clone()
		encoded, err := json.Marshal(r.Result)
		standInMust(err, "encode the fixture result")
		value, err := jsonvalue.Parse(encoded)
		standInMust(err, "encode the fixture result")
		finishedObject.Set(r.Result.RequestID, value)
		queue.Set("results", finishedObject)
		writeTestSubagentQueue(*queuePath, queue, "persist the fixture queue")
		standInAppendLine(standInWithExtension(*queuePath, "deliveries"), r.Result.RequestID, "record the delivery")
		payload = core.RelayResponsePayloadSubagentRequestCompleted{}
	case core.RelayRequestSetSubagentAdmission:
		payload = core.RelayResponsePayloadSubagentAdmissionChanged{Open: r.Open}
	// This fake's queue never changes and its relay is served elsewhere:
	// hold briefly, as the worker would, and report nothing new.
	case core.RelayRequestWaitForChange:
		time.Sleep(200 * time.Millisecond)
		digest := ""
		if r.StateDigest != nil {
			digest = *r.StateDigest
		}
		payload = core.RelayResponsePayloadChangeObserved{
			LatestOrdinal:        r.AfterOrdinal,
			StateDigest:          digest,
			SubagentQueueChanged: len(requests()) > 0 || len(results()) > 0,
			GitRefsChanged:       false,
		}
	default:
		return nil
	}
	return &core.RelayResponseEnvelope{
		RequestID:       request.RequestID,
		ProtocolVersion: request.ProtocolVersion,
		Body:            core.RelayResponseBodyOk{Payload: payload},
	}
}

func requestsCheckpointRelease(request *core.RelayRequestEnvelope) bool {
	submit, ok := request.Request.(core.RelayRequestSubmit)
	if !ok {
		return false
	}
	_, ok = submit.Command.(core.RelayCommandReleaseCheckpoint)
	return ok
}

// unparseableRequestResponse is the answer a worker gives for a frame its
// own protocol cannot decode. An older RelayCommand has no
// release_checkpoint variant, and the enum denies unknown ones, so the
// request never reaches its relay.
func unparseableRequestResponse(request *core.RelayRequestEnvelope) core.RelayResponseEnvelope {
	return core.RelayResponseEnvelope{
		RequestID:       request.RequestID,
		ProtocolVersion: request.ProtocolVersion,
		Body: core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code:      core.RelayErrorCodeInvalidRequest,
			Message:   "unknown variant `release_checkpoint`",
			Retryable: false,
		}},
	}
}

// standInReadJSON decodes the JSON file at path into a new T.
func standInReadJSON[T any](path string) T {
	data, err := os.ReadFile(path)
	standInMust(err, "read "+path)
	var value T
	standInMust(json.Unmarshal(data, &value), "decode "+path)
	return value
}

// ServeLeasedRelay is the relay server half of the leased-submission tests.
// It does nothing unless a parent test points it at a relay journal root.
func ServeLeasedRelay() {
	if _, ok := os.LookupEnv(core.LeasedRelayRoot); !ok {
		return
	}
	serveStandInStdio(func(stdin io.Reader, stdout io.Writer) {
		ServeLeasedRelayOn(os.LookupEnv, stdin, stdout, nil)
	})
}

// ServeLeasedRelayOn serves one connection of the leased relay: requests
// from stdin, answers to stdout, settings from lookup (the connection's
// environment). killed is nil for the child process ServeLeasedRelay runs
// in, where the process's exit ends the connection and releases what it
// holds. An in-process proxy passes the channel it closes to kill the
// connection: every wait then ends on it, and the journal and its owner
// lock are released when the connection ends, as the process's exit would.
func ServeLeasedRelayOn(lookup func(string) (string, bool), stdin io.Reader, stdout io.Writer, killed <-chan struct{}) {
	root, ok := lookup(core.LeasedRelayRoot)
	if !ok {
		return
	}
	// pause waits d, or less when the connection is killed, which it
	// reports by returning false.
	pause := func(d time.Duration) bool {
		if killed == nil {
			time.Sleep(d)
			return true
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-killed:
			return false
		case <-timer.C:
			return true
		}
	}
	var memoryProtocol *uint32
	if path := filepath.Join(root, "memory-sync-protocol"); standInExists(path) {
		text, err := os.ReadFile(path)
		standInMust(err, "read the memory sync protocol")
		value, err := strconv.ParseUint(string(text), 10, 32)
		standInMust(err, "parse the memory sync protocol")
		protocol := uint32(value)
		memoryProtocol = &protocol
	}
	// The journal opens only together with its owner lock, which is held
	// from the first session request to this process's exit.
	var relay *DurableRelay
	// openRelay opens the journal once this connection owns it; nil when the
	// connection was killed while it waited.
	openRelay := func() *DurableRelay {
		opened, lock := openLeasedRelayFor(root, lookup, func(lock *os.File) bool {
			standInMust(standInLockExclusive(lock), "wait to own the test relay journal")
			return true
		})
		standInJournalOwner = lock
		return opened
	}
	if killed != nil {
		var owner *os.File
		defer func() {
			if relay != nil {
				relay.Shutdown()
			}
			if owner != nil {
				_ = owner.Close()
			}
		}()
		// The owner lock is polled rather than waited on, so the wait is a
		// sleep a killed connection leaves and a synctest bubble can see.
		openRelay = func() *DurableRelay {
			opened, _ := openLeasedRelayFor(root, lookup, func(lock *os.File) bool {
				for {
					owned, err := standInLockExclusiveNow(lock)
					standInMust(err, "wait to own the test relay journal")
					if owned {
						// Released when the connection ends, even if opening
						// the journal fails after this.
						owner = lock
						return true
					}
					if !pause(5 * time.Millisecond) {
						return false
					}
				}
			})
			return opened
		}
	}
	marker, hasMarker := lookup("MJ_TEST_BLOCKED_REVIEWER")
	input := bufio.NewReader(stdin)
	output := stdout
	subagentKnownIDs := map[string]struct{}{}
	// The queue files this connection last reported to a change wait.
	var reportedQueue *[3][]byte
	at := func(name string) string { return filepath.Join(root, name) }
	// An assessment for the session's own connection to record. Until it has,
	// a change wait reports an event the controller does not hold.
	assessment := at("turn-assessment.json")
	for {
		request, err := core.ReadRelayFrame(input)
		standInMust(err, "read a relay request")
		if request == nil {
			return
		}
		if _, poll := request.Request.(core.RelayRequestPollSubagentQueue); poll && standInExists(at("disconnect-subagent-queue")) {
			return
		}
		// One line per request, so a parent test can count round trips.
		standInAppendLine(at(core.RelayRequestLog), core.RelayRequestMethodName(request.Request), "log a relay request")
		if standInExists(at("worker-unreachable")) {
			return
		}
		if core.RelayRequestMethodName(request.Request) == "project_memory_transfer" && standInExists(at("drop-project-memory")) {
			return
		}
		if standInSubmits[core.RelayCommandSetQuotaRecovery](request.Request) {
			if blocked := at("block-quota-submit"); standInExists(blocked) {
				standInMust(os.WriteFile(at("quota-submit-waiting"), []byte("waiting"), 0o666), "record the waiting quota submit")
				for standInExists(blocked) {
					if !pause(5 * time.Millisecond) {
						return
					}
				}
			}
		}
		var preparation core.HarnessPreparation
		if body, err := os.ReadFile(at("preparation.json")); err == nil {
			preparation, err = core.UnmarshalHarnessPreparationJSON(body)
			standInMust(err, "decode the harness preparation")
		}
		if _, admission := request.Request.(core.RelayRequestSetSubagentAdmission); preparation != nil && admission {
			standInWrite(output, core.RelayResponseEnvelope{
				RequestID:       request.RequestID,
				ProtocolVersion: request.ProtocolVersion,
				Body: core.RelayResponseBodyError{Error: core.NewRelayProtocolError(
					core.RelayErrorCodeInvalidState,
					"harness preparation failed at harness-profile: missing staged Claude delegation server",
					false, nil)},
			}, "refuse the sub-agent admission")
			continue
		}
		if wait, ok := request.Request.(core.RelayRequestWaitForChange); ok {
			for standInExists(at("block-change-wait")) {
				if standInExists(at("worker-unreachable")) || !pause(5*time.Millisecond) {
					return
				}
			}
			// Each connection to this fake is its own process, and only the
			// session's own connection may open the relay journal. So this
			// wait reports the relay as the controller named it and holds,
			// like the real worker, until the queue files it rereads change.
			queueFiles := func() [3][]byte {
				var files [3][]byte
				for index, name := range []string{"subagent-request.json", "subagent-result.json", "guardian-request.json"} {
					if body, err := os.ReadFile(at(name)); err == nil {
						files[index] = append([]byte{}, body...)
					}
				}
				return files
			}
			deadline := time.Now().Add(2 * time.Second)
			var queueChanged, guardianQueueChanged bool
			latest := wait.AfterOrdinal
			for {
				if standInExists(at("worker-unreachable")) {
					return
				}
				queue := queueFiles()
				subagent := reportedQueue == nil || !standInSameQueue(reportedQueue[:2], queue[:2])
				guardian := queue[2] != nil && (reportedQueue == nil || !standInSameQueue(reportedQueue[2:], queue[2:]))
				reportedQueue = &queue
				if standInExists(assessment) {
					latest++
				}
				if subagent || guardian || latest != wait.AfterOrdinal || !time.Now().Before(deadline) {
					queueChanged, guardianQueueChanged = subagent, guardian
					break
				}
				if !pause(20 * time.Millisecond) {
					return
				}
			}
			digest := ""
			if wait.StateDigest != nil {
				digest = *wait.StateDigest
			}
			standInWrite(output, core.RelayResponseEnvelope{
				RequestID:       request.RequestID,
				ProtocolVersion: request.ProtocolVersion,
				Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadChangeObserved{
					LatestOrdinal:        latest,
					StateDigest:          digest,
					SubagentQueueChanged: queueChanged,
					GuardianQueueChanged: guardianQueueChanged,
					GitRefsChanged:       false,
				}},
			}, "answer a change wait")
			continue
		}
		var history core.RelayResponsePayload
		switch r := request.Request.(type) {
		case core.RelayRequestHello:
			negotiated := core.RelayProtocolVersion
			if memoryProtocol != nil {
				negotiated = *memoryProtocol
			}
			history = core.RelayResponsePayloadHello{Negotiated: negotiated, RelayVersion: "1.0.0", SessionID: core.LeasedRelaySession}
		case core.RelayRequestCpuUsage:
			var usage *core.SessionCpuUsage
			if path := at("cpu-usage.json"); standInExists(path) {
				read := standInReadJSON[core.SessionCpuUsage](path)
				usage = &read
			}
			history = core.RelayResponsePayloadCpuUsage{Usage: usage}
		case core.RelayRequestSubagentRequests, core.RelayRequestPollSubagentQueue:
			requests := []core.SubagentToolRequest{}
			if path := at("subagent-request.json"); standInExists(path) {
				requests = append(requests, standInReadJSON[core.SubagentToolRequest](path))
			}
			results := []core.SubagentToolResult{}
			if path := at("subagent-result.json"); standInExists(path) {
				results = append(results, standInReadJSON[core.SubagentToolResult](path))
			}
			poll, polling := r.(core.RelayRequestPollSubagentQueue)
			if !polling {
				history = core.RelayResponsePayloadSubagentRequests{Requests: requests, Results: results}
				break
			}
			changes := []core.SubagentQueueChange{}
			for _, queued := range requests {
				changes = append(changes, core.SubagentQueueChangeRequest{Request: queued})
			}
			for _, result := range results {
				changes = append(changes, core.SubagentQueueChangeCompleted{Completion: core.SubagentCompletionFrom(&result)})
			}
			ids := map[string]struct{}{}
			for _, change := range changes {
				ids[change.RequestID()] = struct{}{}
			}
			var retired []string
			for id := range subagentKnownIDs {
				if _, still := ids[id]; !still {
					retired = append(retired, id)
				}
			}
			slices.Sort(retired)
			for _, id := range retired {
				changes = append(changes, core.SubagentQueueChangeRetired{RequestIDValue: id})
			}
			subagentKnownIDs = ids
			acknowledged := uint64(0)
			if poll.Acknowledged != nil {
				acknowledged = *poll.Acknowledged
			}
			history = core.RelayResponsePayloadSubagentQueue{Page: core.SubagentQueuePage{
				Sequence: acknowledged + 1,
				Changes:  changes,
				HasMore:  false,
			}}
		case core.RelayRequestClaimSubagentRequests:
			// This fake holds at most the one request in
			// subagent-request.json, like a worker that claims a request
			// before executing it.
			var held *string
			if path := at("subagent-request.json"); standInExists(path) {
				id := standInReadJSON[core.SubagentToolRequest](path).RequestID
				held = &id
			}
			claimed := []string{}
			for _, id := range r.RequestIDs {
				if held != nil && *held == id {
					claimed = append(claimed, id)
				}
			}
			claimedPayload := core.RelayResponsePayloadSubagentRequestsClaimed{Claimed: claimed}
			if request.ProtocolVersion >= core.RelayPeerDeliveryEvidenceProtocol {
				claimedPayload.PeerMayHaveDeliveredRequestIDs = &[]string{}
			}
			history = claimedPayload
		case core.RelayRequestCompleteSubagentRequest:
			if standInExists(at("slow-delegation-delivery")) && !pause(6*time.Second) {
				return
			}
			body, err := json.Marshal(r.Result)
			standInMust(err, "encode the sub-agent result")
			standInMust(os.WriteFile(at("subagent-result.json"), body, 0o666), "write the sub-agent result")
			if path := at("subagent-request.json"); standInExists(path) {
				standInMust(os.Remove(path), "remove the sub-agent request")
			}
			history = core.RelayResponsePayloadSubagentRequestCompleted{}
		case core.RelayRequestGuardianRequests:
			requests := []core.GuardianReviewRequest{}
			body, err := os.ReadFile(at("guardian-request.json"))
			switch {
			case err == nil:
				var pending core.GuardianReviewRequest
				standInMust(json.Unmarshal(body, &pending), "decode the stand-in guardian request")
				requests = append(requests, pending.ForProtocol(request.ProtocolVersion))
			case !errors.Is(err, fs.ErrNotExist):
				panic(fmt.Sprintf("read stand-in guardian queue: %v", err))
			}
			history = core.RelayResponsePayloadGuardianRequests{Requests: requests}
		case core.RelayRequestCompleteGuardianRequest:
			if path := at("guardian-request.json"); standInExists(path) {
				pending := standInReadJSON[core.GuardianReviewRequest](path)
				if pending.RequestID == r.Result.RequestID {
					body, err := json.Marshal(r.Result)
					standInMust(err, "encode the guardian result")
					standInMust(core.AtomicWrite(at("guardian-result.json"), body), "write the guardian result")
					standInMust(os.Remove(path), "remove the guardian request")
				}
			}
			history = core.RelayResponsePayloadGuardianRequestCompleted{}
		case core.RelayRequestHistoryRequests:
			requests := []core.HistoryRequest{}
			if path := at("history-request.json"); standInExists(path) {
				requests = append(requests, standInReadJSON[core.HistoryRequest](path))
			}
			history = core.RelayResponsePayloadHistoryRequests{Requests: requests}
		case core.RelayRequestSetSubagentAdmission:
			admission := at("subagent-admission.json")
			state := standInObject("open", true, "calls", 0)
			if body, err := os.ReadFile(admission); err == nil {
				if parsed, err := jsonvalue.Parse(body); err == nil {
					if object, ok := parsed.(jsonvalue.Object); ok {
						state = object
					}
				}
			}
			calls := uint64(0)
			switch count, _ := standInGet(state, "calls"); count := count.(type) {
			case int64:
				if count >= 0 {
					calls = uint64(count)
				}
			case uint64:
				calls = count
			}
			state.Set("open", r.Open)
			state.Set("calls", calls+1)
			body, err := jsonvalue.Marshal(state)
			standInMust(err, "encode the sub-agent admission")
			standInMust(os.WriteFile(admission, body, 0o666), "write the sub-agent admission")
			marker := at("drop-admission-open-reply-once")
			if _, drop := lookup(core.DropAdmissionOpenReply); r.Open && drop && !standInExists(marker) {
				standInMust(os.WriteFile(marker, []byte("dropped"), 0o666), "record the dropped open reply")
				return
			}
			history = core.RelayResponsePayloadSubagentAdmissionChanged{Open: r.Open}
		case core.RelayRequestCompleteHistoryRequest:
			body, err := json.Marshal(r.Result)
			standInMust(err, "encode the history result")
			standInMust(os.WriteFile(at("history-result.json"), body, 0o666), "write the history result")
			standInMust(os.Remove(at("history-request.json")), "remove the history request")
			history = core.RelayResponsePayloadHistoryRequestCompleted{}
		default:
		}
		if history != nil {
			protocolVersion := request.ProtocolVersion
			if hello, ok := history.(core.RelayResponsePayloadHello); ok {
				protocolVersion = hello.Negotiated
			}
			standInWrite(output, core.RelayResponseEnvelope{
				RequestID:       request.RequestID,
				ProtocolVersion: protocolVersion,
				Body:            core.RelayResponseBodyOk{Payload: history},
			}, "answer a connection request")
			continue
		}
		if refusal := connectionOnlyRefusal(request); refusal != nil {
			standInWrite(output, *refusal, "answer a project-memory request")
			continue
		}
		// Each connection to this fake is its own process with its own copy
		// of the relay, where the real worker is one process that holds
		// worker.lock. So the session's connection owns the journal the same
		// way, and its successor waits here until the connection it
		// replaced has finished its last request and exited: the client
		// abandons a connection that timed out while the fake is still
		// holding that request. Only the owner opens the journal, so it
		// reads everything earlier owners wrote.
		if relay == nil {
			if relay = openRelay(); relay == nil {
				return
			}
		}
		completeClear := at("complete-clear")
		_, clearControl := lookup(core.ClearMailboxControl)
		if clearControl && standInExists(completeClear) {
			standInMust(os.Remove(completeClear), "remove the clear marker")
			_, err := relay.RecordCommandCompleted("clear-request", core.RelayCommandOutcomeContextCleared{NativeSessionID: "replacement"})
			standInMust(err, "complete the clear")
		}
		if standInExists(assessment) {
			observed := standInReadJSON[core.TurnAssessment](assessment)
			standInMust(relay.storeAssessment(observed), "record the turn assessment")
			standInMust(os.Remove(assessment), "remove the recorded turn assessment")
		}
		startsClear := standInSubmits[core.RelayCommandClearContext](request.Request)
		// This fake edits the state below, after the relay digested it, so
		// it cannot vouch for a digest: every attach gets the whole state.
		envelope := *request
		if attach, ok := envelope.Request.(core.RelayRequestAttach); ok && preparation != nil {
			attach.KnownStateDigest = nil
			envelope.Request = attach
		}
		var response core.RelayResponseEnvelope
		switch r := envelope.Request.(type) {
		case core.RelayRequestReviewer:
			if hasMarker && r.Role != nil && *r.Role == "slow" {
				standInMust(os.WriteFile(marker, []byte("started"), 0o666), "record the started reviewer")
				_, err := io.Copy(io.Discard, input)
				standInMust(err, "wait for the reviewer to disconnect")
				standInMust(os.WriteFile(marker, []byte("disconnected"), 0o666), "record the disconnected reviewer")
				return
			}
			response = core.RelayResponseEnvelope{
				RequestID:       envelope.RequestID,
				ProtocolVersion: envelope.ProtocolVersion,
				Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadReviewBaselineAdvanced{}},
			}
		case core.RelayRequestRespondElicitation:
			// The file holds the ID of the one question still open; the first
			// answer empties it. Without the file the relay refuses the
			// request itself, as it does any request it cannot serve.
			path := at("pending-elicitation")
			if !standInExists(path) {
				response = relay.Handle(envelope)
				break
			}
			pending, err := os.ReadFile(path)
			standInMust(err, "read the pending elicitation")
			response = core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion}
			if string(pending) == r.ElicitationID {
				standInMust(os.WriteFile(path, nil, 0o666), "settle the pending elicitation")
				response.Body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadElicitationResolved{ElicitationID: r.ElicitationID}}
			} else {
				ended := core.ElicitationNotPending{ElicitationID: r.ElicitationID}
				response.Body = core.RelayError(core.RelayErrorCodeInvalidState, ended.Error(), false,
					core.RelayErrorDetailElicitationNotPending{ElicitationID: ended.ElicitationID})
			}
		case core.RelayRequestSetOperatorAway:
			standInAppendLine(at("operator-presence.log"), fmt.Sprintf("%d %t", r.Revision, r.Away), "log the operator presence")
			response = core.RelayResponseEnvelope{
				RequestID:       envelope.RequestID,
				ProtocolVersion: envelope.ProtocolVersion,
				Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: relay.OperationalState()}},
			}
		default:
			wireProtocol := envelope.ProtocolVersion
			if memoryProtocol != nil {
				// This scoped peer speaks its advertised wire version, while
				// the in-process relay retains its strict current protocol.
				envelope.ProtocolVersion = core.RelayProtocolVersion
			}
			response = relay.Handle(envelope)
			if memoryProtocol != nil {
				response.ProtocolVersion = wireProtocol
			}
		}
		if startsClear && clearControl {
			_, err := relay.ClaimPendingCommands(true)
			standInMust(err, "claim the clear")
		}
		if preparation != nil {
			standInMust(relay.DispatchPreparationLifecycle(), "dispatch the preparation lifecycle")
			response.Body = withStandInPreparation(response.Body, preparation, at("active-user-shell.json"))
		}
		standInWrite(output, response, "answer a relay request")
	}
}

// standInSameQueue compares two readings of the queue files; a nil entry
// is a file that could not be read.
func standInSameQueue(a, b [][]byte) bool {
	for index := range a {
		if (a[index] == nil) != (b[index] == nil) || string(a[index]) != string(b[index]) {
			return false
		}
	}
	return true
}

// withStandInPreparation puts preparation, and an active user shell when
// the fixture names one, into a status or attach answer's state.
func withStandInPreparation(body core.RelayResponseBody, preparation core.HarnessPreparation, shellPath string) core.RelayResponseBody {
	ok, isOk := body.(core.RelayResponseBodyOk)
	if !isOk {
		return body
	}
	edit := func(state *core.RelayOperationalState) {
		state.HarnessPreparation = preparation
		if shell, err := os.ReadFile(shellPath); err == nil {
			var active core.ActiveUserShell
			standInMust(json.Unmarshal(shell, &active), "decode the active user shell")
			state.ActiveUserShells = []core.ActiveUserShell{active}
		}
	}
	switch payload := ok.Payload.(type) {
	case core.RelayResponsePayloadStatus:
		edit(&payload.State)
		ok.Payload = payload
	case core.RelayResponsePayloadAttached:
		payload.StateDigest = nil
		edit(&payload.State)
		ok.Payload = payload
	default:
	}
	return ok
}

// openLeasedRelayFor opens the leased test's relay journal at root once
// acquire has taken its owner lock, recording what the test asked a worker to
// have recorded, and returns the journal and the lock file; nil and nil when
// acquire gave up. lookup is the connection's environment.
func openLeasedRelayFor(root string, lookup func(string) (string, bool), acquire func(*os.File) bool) (*DurableRelay, *os.File) {
	lock, err := os.OpenFile(filepath.Join(root, "journal-owner.lock"), os.O_CREATE|os.O_WRONLY, 0o666)
	standInMust(err, "open the test relay journal's owner lock")
	if !acquire(lock) {
		_ = lock.Close()
		return nil, nil
	}
	relay, err := DurableRelayOpen(root, core.LeasedRelaySession, "1.0.0")
	standInMust(err, "open the test relay journal")
	if standInExists(filepath.Join(root, "report-acp-ready")) {
		relay.setAcpReady(true)
	}
	if _, ok := lookup(core.ClearMailboxControl); ok {
		relay.SetTurnVerdictHarness(core.HarnessKindCodex)
		if relay.OperationalState().NativeSessionID == nil {
			_, err := relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "original"})
			standInMust(err, "record the opened session")
		}
	}
	if standInExists(filepath.Join(root, "disconnect-subagent-queue")) {
		relay.SetTurnVerdictHarness(core.HarnessKindClaude)
	}
	if _, ok := lookup(core.RelaySessionConfigured); ok {
		// What a worker records once its harness session is open, so the
		// relay reports no work in flight.
		_, policy := lookup("MJ_TEST_MODEL_POLICY")
		options := []acpschema.SessionConfigOption{}
		if policy {
			options = policyTestOptions()
		}
		_, err := relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: options})
		standInMust(err, "record the configured harness session")
		if policy {
			_, err := relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "policy-native"})
			standInMust(err, "record the opened session")
		}
	}
	return relay, lock
}

func policyTestOptions() []acpschema.SessionConfigOption {
	category := acpschema.SessionConfigOptionCategoryModel
	var choices []acpschema.SessionConfigSelectOption
	for _, value := range []string{"current", "allowed", "hidden"} {
		choices = append(choices, acpschema.SessionConfigSelectOption{Value: acpschema.SessionConfigValueId(value), Name: value})
	}
	return []acpschema.SessionConfigOption{{
		Kind:     acpschema.SessionConfigOptionKindSelect,
		ID:       "provider-model",
		Name:     "Model",
		Category: &category,
		Select: &acpschema.SessionConfigSelect{
			CurrentValue: "current",
			Options:      choices,
		},
	}}
}

// SeedContextClear seeds a completed context clear in a stand-in worker's real
// relay journal.
func SeedContextClear(root, old, new string) {
	relay, err := DurableRelayOpen(root, core.LeasedRelaySession, "test")
	standInMust(err, "open the stand-in relay")
	defer relay.Shutdown()
	_, err = relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: old})
	standInMust(err, "record the opened session")
	relay.SetTurnVerdictHarness(core.HarnessKindCodex)
	relay.setAcpReady(true)
	commandID, err := core.NewCommandID("clear")
	standInMust(err, "make the clear command id")
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "clear-request",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestSubmit{CommandID: commandID, Command: core.RelayCommandClearContext{}},
	})
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		panic(fmt.Sprintf("%+v", response))
	}
	_, err = relay.ClaimPendingCommands(true)
	standInMust(err, "claim the clear")
	_, err = relay.RecordCommandCompleted(commandID, core.RelayCommandOutcomeContextCleared{NativeSessionID: new})
	standInMust(err, "complete the clear")
}

// SeedSourceRelay is the source relay journal an in-place move starts from.
func SeedSourceRelay(workerRoot string) string {
	if os.Getenv("MJ_TEST_FENCED_RELAY") == "1" {
		layout, err := core.LocalWorkerRootLayout(workerRoot)
		standInMust(err, "select fixture layout")
		settings, err := os.ReadFile(filepath.Join(workerRoot, layout.Settings))
		standInMust(err, "read fixture launch settings")
		digest := sha256.Sum256(settings)
		result, err := PublishSettingsLaunch(workerRoot, 0, "", "stand-in-launch", "stand-in-build", settings, hex.EncodeToString(digest[:]))
		standInMust(err, "publish fixture launch")
		if result != LaunchPublished {
			panic(fmt.Sprintf("publish fixture launch: %s", result))
		}
		record, err := ReadLaunchRecord(workerRoot)
		standInMust(err, "read fixture launch")
		owner, err := WorkerRootOwnerAcquire(workerRoot)
		standInMust(err, "acquire fixture worker root")
		result, err = owner.AcceptLaunch(record.Revision, record.OperationID, record.BuildID, record.BootInputs)
		standInMust(err, "accept fixture launch")
		owner.Release()
		if result != LaunchDidAccept {
			panic(fmt.Sprintf("accept fixture launch: %s", result))
		}
	}
	sourceRelay := filepath.Join(filepath.Dir(workerRoot), "source-relay")
	standInMust(os.MkdirAll(sourceRelay, 0o777), "create the source relay")
	standInMust(os.WriteFile(filepath.Join(sourceRelay, "staged-worker-root"), []byte(workerRoot), 0o666),
		"record the staged worker root")
	seed, err := DurableRelayOpen(sourceRelay, core.LatchRelaySession, "1.0.0")
	standInMust(err, "open the source relay")
	// Rust drops the seeding relay, which closes its database.
	defer seed.Shutdown()
	_, err = seed.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "native-session", Resumed: true})
	standInMust(err, "record the opened session")
	_, err = seed.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	standInMust(err, "record the configured session")
	return sourceRelay
}

// SeedInPlaceHold leaves operationID's dispatch hold on the source relay,
// with its reload started when reloadStarted: what a worker holds after a
// Move's reply was lost.
func SeedInPlaceHold(sourceRelay, operationID string, reloadStarted bool) {
	relay, err := DurableRelayOpen(sourceRelay, core.LatchRelaySession, "1.0.0")
	standInMust(err, "open the source relay")
	// Rust drops the relay, which closes its database.
	defer relay.Shutdown()
	store := *relay.OperationalState().StoreID
	held := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "seed-hold",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestHoldInPlaceMoveDispatch{
			OperationID:     operationID,
			ExpectedStoreID: store,
		},
	})
	if _, ok := held.Body.(core.RelayResponseBodyOk); !ok {
		panic(fmt.Sprintf("hold the in-place move dispatch: %#v", held.Body))
	}
	if reloadStarted {
		if _, refusal := relay.admitInPlaceHarnessRestart(operationID, store); refusal != nil {
			panic(fmt.Sprintf("admit the in-place harness restart: %#v", refusal))
		}
		standInMust(relay.markInPlaceHarnessRestarted(operationID, store), "mark the harness restarted")
	}
}

// SeedLegacyRestartedHold leaves operationID's hold as a worker from before
// reload phases recorded it after a restart: the harness is restarted and no
// phase is set.
func SeedLegacyRestartedHold(sourceRelay, operationID string) {
	SeedInPlaceHold(sourceRelay, operationID, true)
	relay, err := DurableRelayOpen(sourceRelay, core.LatchRelaySession, "1.0.0")
	standInMust(err, "open the source relay")
	defer relay.Shutdown()
	relay.snapshot.InPlaceMoveHold.ReloadPhase = nil
	standInMust(relay.persistSnapshot(), "persist the legacy hold")
}

// SeedFailedAfterCommitHold leaves operationID's hold with its reload
// failed after commit.
func SeedFailedAfterCommitHold(sourceRelay, operationID string) {
	SeedInPlaceHold(sourceRelay, operationID, false)
	relay, err := DurableRelayOpen(sourceRelay, core.LatchRelaySession, "1.0.0")
	standInMust(err, "open the source relay")
	// Rust drops the relay, which closes its database.
	defer relay.Shutdown()
	store := *relay.OperationalState().StoreID
	standInMust(relay.markInPlaceHarnessFailedAfterCommit(operationID, store, "startup failed"), "mark the reload failed after commit")
}

// KeepQuestionLive keeps a stand-in harness's real responder registration
// alive across relay requests. The result holds it (Rust: Box<dyn Send>).
func KeepQuestionLive(relay *DurableRelay, question core.ElicitationRequest) any {
	return relay.operatorAway.keepFixtureQuestionLive(question)
}

// standInObject is serde_json's json!({...}) with preserve_order: an object
// whose members are the key and value pairs in order.
func standInObject(pairs ...any) jsonvalue.Object {
	if len(pairs)%2 != 0 {
		panic("standInObject needs key and value pairs")
	}
	object := make(jsonvalue.Object, 0, len(pairs)/2)
	for index := 0; index < len(pairs); index += 2 {
		object = append(object, jsonvalue.Member{Key: pairs[index].(string), Value: pairs[index+1]})
	}
	return object
}

// standInGet is serde_json's Value::get with a key: the member of an
// object, or false for any other value.
func standInGet(value any, key string) (any, bool) {
	switch object := value.(type) {
	case jsonvalue.Object:
		return object.Get(key)
	case map[string]any:
		member, ok := object[key]
		return member, ok
	}
	return nil, false
}

// inspectRelayWithLiveRetry inspects the relay in root, trying again while
// a live stand-in relay holds the database for a moment.
func inspectRelayWithLiveRetry(root string, includeEvents bool) (*relayInspectImage, error) {
	for attempt := 0; ; attempt++ {
		image, err := relayDBInspectReadOnly(root, includeEvents)
		if err == nil {
			return image, nil
		}
		var unsupported InspectUnsupportedError
		switch {
		case errors.As(err, &unsupported):
			return nil, fmt.Errorf("unsupported relay schema version %d", unsupported.Version)
		case errors.Is(err, ErrInspectRootInUse):
			return nil, errors.New("relay root is in use")
		}
		if attempt < 9 && standInExists(filepath.Join(root, core.RelayDBFile)) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		return nil, err
	}
}

// ReadRelaySnapshot reads the authoritative relay snapshot from a worker root
// (SQLite relay.db with read-only WAL copy support, falling back to legacy
// relay-state.json).
func ReadRelaySnapshot(root string) (core.RelaySnapshot, error) {
	image, err := inspectRelayWithLiveRetry(root, false)
	if err != nil {
		return core.RelaySnapshot{}, err
	}
	if image != nil {
		return image.snapshot, nil
	}
	return readRelaySnapshot(filepath.Join(root, core.RelayStateFile))
}

// ReadRelayEvents reads the retained relay events from a worker root (SQLite
// outbox_events with read-only WAL copy support, falling back to legacy
// relay-journal/active.jsonl).
func ReadRelayEvents(root string) ([]core.RelayEvent, error) {
	image, err := inspectRelayWithLiveRetry(root, true)
	if err != nil {
		return nil, err
	}
	if image != nil {
		return image.events, nil
	}
	text, err := os.ReadFile(filepath.Join(root, core.RelayJournalDir, "active.jsonl"))
	if err != nil {
		return nil, err
	}
	var events []core.RelayEvent
	for _, line := range strings.Split(string(text), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var event core.RelayEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

// MutateRelaySnapshot opens the relay at root, applies a test mutation to its
// snapshot, and persists it durably through the active storage engine.
func MutateRelaySnapshot(root, sessionID string, mutate func(*core.RelaySnapshot)) error {
	relay, err := DurableRelayOpen(root, sessionID, "1.0.0")
	if err != nil {
		return err
	}
	defer relay.Shutdown()
	return relay.mutateSnapshotForStandIn(mutate)
}

// StandInDispatchedPrompt prepares a claimed prompt as the ACP session would.
func StandInDispatchedPrompt(root string, claimed core.ClaimedRelayCommand) ([]acpschema.ContentBlock, error) {
	request, ok := acpCommand(&claimed).(CommandRequestPrompt)
	if !ok {
		return nil, fmt.Errorf("expected a prompt, got %T", claimed.Command)
	}
	if dispatchPromptHasReferences(request.Prompt) {
		return resolveAttachments(root, request.Prompt)
	}
	return request.Prompt, nil
}
