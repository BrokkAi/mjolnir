// Port of mj-worker/src/acp/goal.rs: its tests module (cfg(all(test,
// unix))).

//go:build unix || windows

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

const goalRecoveryScript = `
import json, os, sys, time
parent = os.getppid()
asking = os.environ['ASKING'] == 'true'
running = os.environ['RUNNING'] == 'true'
open_method = 'session/' + os.environ['OPEN_METHOD']
pause_supported = os.environ['PAUSE_SUPPORTED'] == 'true'
goal_free = os.environ['GOAL_FREE'] == 'true'
def emit(x): print(json.dumps(x), flush=True)
def update(meta): emit({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'session_info_update','_meta':meta}}})
goal = {'objective':'finish campaign','status':'active','createdAt':123,'tokenBudget':900,'tokensUsed':100,'controlMethod':'_session/goal'}
for line in sys.stdin:
    r = json.loads(line); method=r.get('method'); ident=r.get('id'); p=r.get('params',{})
    if ident is None: continue
    if method == 'initialize':
        result={'protocolVersion':1,'agentCapabilities':{'loadSession':True,'sessionCapabilities':{'resume':{}} if open_method == 'session/resume' else {}},'_meta':{'jetbrains':{'air':{'goal':{'version':1,'controlMethod':'_session/goal','actions':['resume','pause'],'resumePolicies':['pause','preserve'] if pause_supported else ['preserve']}}},'execution':{'version':1}}}
    elif method in ('session/load', 'session/resume'):
        assert method == open_method and (pause_supported or goal_free)
        assert p['_meta']['jetbrains']['air']['goal']['resumePolicy'] == 'pause'
        # For ordinary reopen, deliberately report the pre-pause status. Even
        # with an active snapshot Mjolnir must not issue a second resume.
        goal['status']='paused' if asking and os.environ['GOAL_STATUS']=='active' else os.environ['GOAL_STATUS']
        result={'modes':{'currentModeId':'agent','availableModes':[{'id':'agent','name':'Guardian'},{'id':'auto','name':'Auto'}]},'_meta':{'jetbrains':{'air':{} if goal_free else {'goal':goal}},'execution':{'version':1,'status':'running' if running else 'idle','turnId':'native-turn' if running else None}}}
        # Live output is legal before the resume response and exceeds a pipe buffer.
        if running:
            emit({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'x'*80000}}}})
    elif method == 'session/prompt':
        assert p['prompt'][0]['text'] == 'queued work'
        assert not os.path.exists('resumes'), 'queued prompt was overtaken by a resume'
        emit({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':{'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'queued work done'}}}})
        result={'stopReason':'end_turn'}
    elif method == '_session/goal':
        if p['action']=='resume':
            assert p['expectedGoal']=={'objective':'finish campaign','createdAt':123}
            with open('resumes','a') as f: f.write('resume\n')
            if os.environ.get('WAIT_FOR_CUT') == 'true':
                # Also ends once the test removed the directory, or died.
                while os.path.exists('resumes') and os.getppid() == parent and not os.path.exists('release-resume'): time.sleep(0.01)
            if os.environ.get('REJECT_CODE'):
                emit({'jsonrpc':'2.0','id':ident,'error':{'code':int(os.environ['REJECT_CODE']),'message':'recorded rejection'}})
                continue
            goal['status']='active'; update({'jetbrains':{'air':{'goal':goal}},'execution':{'version':1,'status':'running','turnId':'resumed'}})
        else:
            goal['status']='paused'; update({'jetbrains':{'air':{'goal':goal}}})
        result={}
    else: result={}
    emit({'jsonrpc':'2.0','id':ident,'result':result})
`

const goalControlsScript = `
import json, os, sys
def emit(x): print(json.dumps(x), flush=True)
def result(i): emit({'jsonrpc':'2.0','id':i,'result':{}})
def update(x): emit({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':x}})
def goal(status): update({'sessionUpdate':'session_info_update','_meta':{'jetbrains':{'air':{'goal':None if status is None else {'objective':'finish','status':status,'createdAt':123,'tokensUsed':42,'tokenBudget':900}}}}})
def text(s): update({'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':s}})
codex = os.environ['CODEX'] == 'true'
held = None
clears = 0
for line in sys.stdin:
    r=json.loads(line); m=r.get('method'); i=r.get('id'); p=r.get('params',{})
    if i is None: continue
    if m=='initialize':
        emit({'jsonrpc':'2.0','id':i,'result':{'protocolVersion':1,'agentCapabilities':{},'_meta':{'jetbrains':{'air':{'goal':{'version':1,'controlMethod':'_session/goal','actions':['pause','resume','clear'] if codex else ['set','clear']}}}}}})
    elif m=='session/new':
        emit({'jsonrpc':'2.0','id':i,'result':{'sessionId':'native','modes':{'currentModeId':'agent','availableModes':[{'id':'agent','name':'Guardian'},{'id':'auto','name':'Auto'}]},'_meta':{'jetbrains':{'air':{'goal':{'objective':'finish','status':'active','createdAt':123,'tokensUsed':42,'tokenBudget':900}}}}}})
    elif m=='session/prompt':
        assert p['prompt'][0]['text']=='work'
        text('prompt-started')
        # Leave the foreground prompt open until close.
    elif m=='_session/goal':
        assert 'expectedGoal' not in p
        action=p['action']
        if action=='resume':
            assert codex
            held=i
            goal('active')
            text('resume-pending')
        elif action=='pause':
            assert codex
            goal('paused')
            text('x'*100000)
            result(i)
        elif action=='clear':
            clears += 1
            if clears > 1:
                emit({'jsonrpc':'2.0','id':i,'error':{'code':-32603,'message':'control denied by test adapter'}})
                continue
            goal(None)
            text('x'*100000)
            result(i)
            if held is not None: result(held); held=None
        else: raise AssertionError(action)
    else: result(i)
`

// goalUpdateText is `update.pointer("/content/text")` of a session update's
// text, "" when it has none.
func goalUpdateText(update json.RawMessage) string {
	var decoded struct {
		Content struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	_ = json.Unmarshal(update, &decoded)
	return decoded.Content.Text
}

// goalNext waits up to limit for the next runtime event; ok is false when
// the channel closed.
func goalNext(t *testing.T, events *async.MpscReceiver[core.RuntimeEvent], limit time.Duration) (core.RuntimeEvent, bool) {
	t.Helper()
	select {
	case <-events.Ready():
		event, ok, _ := events.TryRecv()
		return event, ok
	case <-time.After(limit):
		t.Fatal("the runtime must make progress")
		return nil, false
	}
}

func goalRecord(t *testing.T, relay *RelayCell, inFlight map[string]core.RelayCommand, event core.RuntimeEvent) {
	t.Helper()
	if _, err := recordRuntimeEvent(relay, inFlight, event); err != nil {
		t.Fatal(err)
	}
}

func goalFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// goalAwaitStopped is Rust's `drop(tx); while receive.recv().await.is_some()
// {}` followed by the bounded wait for the runtime task: Run never closes
// events, so the drain ends when Run returns rather than outliving the test.
func goalAwaitStopped(t *testing.T, requests *commandChannel, events *async.MpscReceiver[core.RuntimeEvent], runtime <-chan error) {
	t.Helper()
	requests.rx.Close()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case <-events.Ready():
			events.TryRecv()
		case err := <-runtime:
			if err != nil {
				t.Fatal(err)
			}
			return
		case <-deadline:
			t.Fatal("the runtime did not stop")
		}
	}
}

// Hard-won: 5c9e20e: guarded Codex identity rejection uses invalidRequest.
func TestStoredGoalsPauseOnReopenAndOnlyResumeOnExplicitIntent(t *testing.T) {
	type reopenKind int
	const (
		reopenQueuedWork reopenKind = iota
		reopenRunning
		reopenForm
		reopenSavedAnswer
		reopenResumeTimedOut
		reopenResumeRejected
		reopenPauseUnsupported
		reopenGoalFreePauseUnsupported
	)
	// reopen is Rust's Reopen enum: QueuedWork(method, status), Running,
	// Form(answer, status), SavedAnswer, ResumeTimedOut,
	// ResumeRejected(code), PauseUnsupported and GoalFreePauseUnsupported.
	type reopen struct {
		kind   reopenKind
		method string
		status string
		answer *bool
		code   int
	}
	yes, no := true, false
	queuedWork := func(method, status string) reopen {
		return reopen{kind: reopenQueuedWork, method: method, status: status}
	}
	form := func(answer *bool, status string) reopen {
		return reopen{kind: reopenForm, answer: answer, status: status}
	}
	rejected := func(code int) reopen { return reopen{kind: reopenResumeRejected, code: code} }
	for _, tc := range []reopen{
		queuedWork("resume", "active"),
		queuedWork("load", "active"),
		{kind: reopenRunning},
		form(&yes, "active"),
		form(&no, "active"),
		// Hard-won: ba25f84: an unanswered command-loop goal form must survive adoption until bridge exit.
		form(nil, "active"),
		queuedWork("resume", "paused"),
		queuedWork("resume", "blocked"),
		queuedWork("resume", "limited"),
		queuedWork("resume", "complete"),
		form(nil, "complete"),
		{kind: reopenSavedAnswer},
		{kind: reopenResumeTimedOut},
		// Hard-won: 655be2b: only proven peer rejection releases its own resume.
		rejected(-32600),
		rejected(-32602),
		rejected(-32601),
		rejected(-32603),
		{kind: reopenPauseUnsupported},
		{kind: reopenGoalFreePauseUnsupported},
	} {
		method, status := "resume", "active"
		switch tc.kind {
		case reopenQueuedWork:
			method, status = tc.method, tc.status
		case reopenForm:
			status = tc.status
		case reopenSavedAnswer:
			status = "paused"
		default:
		}
		timedOut := tc.kind == reopenResumeTimedOut
		var rejectCode *int
		if tc.kind == reopenResumeRejected {
			rejectCode = &tc.code
		}
		var answer *bool
		switch tc.kind {
		case reopenForm:
			answer = tc.answer
		case reopenResumeTimedOut, reopenResumeRejected:
			answer = &yes
		default:
		}
		asking := tc.kind == reopenForm || tc.kind == reopenResumeTimedOut || tc.kind == reopenResumeRejected
		running := tc.kind == reopenRunning
		decision := tc.kind == reopenSavedAnswer
		goalFree := tc.kind == reopenGoalFreePauseUnsupported
		refuseOpen := tc.kind == reopenPauseUnsupported
		queuedPrompt := tc.kind == reopenQueuedWork || goalFree
		pauseSupported := !refuseOpen && !goalFree
		root := t.TempDir()
		script := filepath.Join(root, "goal.py")
		if err := os.WriteFile(script, []byte(goalRecoveryScript), 0o644); err != nil {
			t.Fatal(err)
		}
		recovery := core.GoalRecoveryContext{}
		if asking {
			request := "explicit-1"
			recovery.Request = &request
		}
		if refuseOpen {
			var goal core.GoalSnapshot
			if err := json.Unmarshal([]byte(`{"objective":"finish campaign","status":"active","createdAt":123,"controlMethod":"_session/goal"}`), &goal); err != nil {
				t.Fatal(err)
			}
			recovery.State.Snapshot = &goal
		}
		if decision {
			var goal core.GoalSnapshot
			if err := json.Unmarshal([]byte(`{"objective":"finish campaign","status":"paused","createdAt":123,"controlMethod":"_session/goal"}`), &goal); err != nil {
				t.Fatal(err)
			}
			recovery.State.Decision = &core.GoalDecision{Goal: goal, Resume: true}
		}
		context := NewShared(recovery)
		trackCut := answer != nil && *answer
		durable, err := openRelay(t, filepath.Join(root, "relay"), session, "test")
		if err != nil {
			t.Fatal(err)
		}
		durable.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
		relay := NewRelayCell(durable)
		var operatorAway *OperatorAway
		relay.Read(func(observed *DurableRelay) {
			operatorAway = observed.operatorAway
		})
		rejectCodeText := ""
		if rejectCode != nil {
			rejectCodeText = strconv.Itoa(*rejectCode)
		}
		resume := "native"
		spec := acpFeaturesSpec(core.TestPython(), []string{script}, map[string]string{
			"ASKING":          strconv.FormatBool(asking),
			"OPEN_METHOD":     method,
			"PAUSE_SUPPORTED": strconv.FormatBool(pauseSupported),
			"GOAL_FREE":       strconv.FormatBool(goalFree),
			"WAIT_FOR_CUT":    strconv.FormatBool(trackCut),
			"REJECT_CODE":     rejectCodeText,
			"RUNNING":         strconv.FormatBool(running),
			"GOAL_STATUS":     status,
		}, root)
		spec.OperatorAway = operatorAway
		spec.GoalRecovery = context
		spec.ResumeSession = &resume
		spec.NativeSessionHistory = NativeSessionHistoryMayHaveHistory
		spec.Harness = core.HarnessKindCodex
		if timedOut {
			spec.goalControlAfterReceipt = func() time.Duration {
				deadline := time.Now().Add(10 * time.Second)
				for !goalFileExists(filepath.Join(root, "resumes")) {
					if time.Now().After(deadline) {
						t.Error("the adapter never received the goal resume")
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				return 100 * time.Millisecond
			}
		}
		if trackCut {
			owner := weak.Make(relay)
			spec.TerminalOwner = &owner
		}
		requests := newCommandChannel(8)
		eventsQueue := newRuntimeEventQueue(8)
		events := eventsQueue.rx
		if queuedPrompt {
			sendTestCommand(requests, CommandRequestPrompt{RequestID: "queued-work", Prompt: []schema.ContentBlock{acpTestsText("queued work")}})
		}
		runtime := make(chan error, 1)
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			runtime <- Run(spec, requests.rx, RuntimeEventSenderFrom(eventsQueue))
		}()
		// A failed test stops the runtime and its bridge before their
		// directory is removed.
		t.Cleanup(func() {
			select {
			case <-ended:
				return
			default:
			}
			_ = os.WriteFile(filepath.Join(root, "release-resume"), nil, 0o644)
			requests.rx.Close()
			deadline := time.After(ioTimeout)
			for {
				select {
				case <-events.Ready():
					events.TryRecv()
				case <-ended:
					return
				case <-deadline:
					t.Error("the runtime did not stop during cleanup")
					return
				}
			}
		})
		if refuseOpen {
			// Rust reads events until the runtime drops its sender; Run never
			// closes events, so read until it returns and then drain what it
			// left buffered.
			refused := false
			observe := func(event core.RuntimeEvent) {
				if _, ok := event.(core.RuntimeEventSessionStarted); ok {
					t.Fatal("a session that cannot pause its goal must not start")
				}
				if fault, ok := event.(core.RuntimeEventSessionFault); ok {
					if !strings.Contains(fault.Message, "cannot pause a stored goal") {
						t.Fatal(fault.Message)
					}
					refused = true
				}
			}
			deadline := time.After(10 * time.Second)
		refusing:
			for {
				select {
				case <-events.Ready():
					event, _, _ := events.TryRecv()
					observe(event)
				case err := <-runtime:
					for drained := false; !drained; {
						select {
						case <-events.Ready():
							event, _, _ := events.TryRecv()
							observe(event)
						default:
							drained = true
						}
					}
					if err == nil {
						t.Fatal("the runtime must fail when the adapter cannot pause a stored goal")
					}
					break refusing
				case <-deadline:
					t.Fatal("the runtime must refuse the reopen")
				}
			}
			if !refused {
				t.Fatal("the refusal must be reported as a session fault")
			}
			continue
		}
		inFlight := map[string]core.RelayCommand{}
		bytes := 0
		if asking && status == "active" {
			var request core.ElicitationRequest
			var words *core.ElicitationWords
			deadline := time.Now().Add(10 * time.Second)
			for {
				event, _ := goalNext(t, events, time.Until(deadline))
				if requested, ok := event.(core.RuntimeEventElicitationRequested); ok {
					request, words = requested.Request, requested.Words
					break
				}
				goalRecord(t, relay, inFlight, event)
			}
			if request.ID != core.RecoveryID {
				t.Fatalf("question %s", request.ID)
			}
			if goalFileExists(filepath.Join(root, "resumes")) {
				t.Fatal("a resume was sent before the person answered")
			}
			{
				var cut core.LiveSessionBaseline
				var err error
				relay.Write(func(state *DurableRelay) {
					state.operatorAway.set(core.OperatorPresence{Away: true, Revision: 1})
					if _, err := state.RecordObservation(core.RelayObservationElicitationRequested{Request: request}); err != nil {

						t.Fatal(err)
					}
					cut, err = state.LiveSessionBaseline()
				})
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(cut.Questions, []core.ElicitationRequest{request}) {
					t.Fatalf("questions %+v", cut.Questions)
				}
				adopted, err := transcript.MaterializedSessionFromLiveBaseline(&cut)
				if err != nil {
					t.Fatal(err)
				}
				// The question is English in the worker, and its words reach
				// the daemon beside it, on the event and on adoption.
				worded := request
				worded.Words = words
				if words == nil || request.Words != nil || !reflect.DeepEqual(adopted.PendingElicitations, []core.ElicitationRequest{worded}) {
					t.Fatalf("pending %+v, want %+v in the words %+v", adopted.PendingElicitations, request, words)
				}
				goalRequireWorded(t, worded)
			}
			if answer != nil {
				response := core.ElicitationResponse{Action: core.ElicitationResponseDecline}
				if *answer {
					response = core.ElicitationResponse{
						Action:  core.ElicitationResponseAccept,
						Content: map[string]core.ElicitationValue{"action": core.ElicitationValueString("resume")},
					}
				}
				resolved := make(chan error, 1)
				sendTestCommand(requests, CommandRequestResolveElicitation{ElicitationID: core.RecoveryID, Response: response, Resolved: resolved})

				var cut *LiveBaselineReceiver
				if trackCut {
					// Even an explicit form answer cannot reach ACP until the
					// relay has applied its reservation in FIFO order.
					var reservation core.RuntimeEvent
					deadline := time.Now().Add(10 * time.Second)
					for reservation == nil {
						event, _ := goalNext(t, events, time.Until(deadline))
						if _, ok := event.(core.RuntimeEventNativeGoalResumeSent); ok {
							reservation = event
							break
						}
						goalRecord(t, relay, inFlight, event)
					}
					time.Sleep(50 * time.Millisecond)
					if goalFileExists(filepath.Join(root, "resumes")) {
						t.Fatal("_session/goal must wait for the relay reservation")
					}
					goalRecord(t, relay, inFlight, reservation)
					relay.Write(func(guard *DurableRelay) {
						cut = guard.ReserveLiveBaseline()
					})
					if _, ok := cut.TryRecv(); ok {
						t.Fatal("the reservation must block the adoption cut")
					}
					var blockers []string
					relay.Read(func(observed *DurableRelay) {
						blockers = englishBlockers(observed.adoptionBlockers())
					})
					if !slices.ContainsFunc(blockers, func(blocker string) bool { return strings.Contains(blocker, "goal resume") }) {
						t.Fatalf("blockers %v", blockers)
					}
					deadline = time.Now().Add(10 * time.Second)
					for !goalFileExists(filepath.Join(root, "resumes")) {
						if time.Now().After(deadline) {
							t.Fatal("the resume must reach the peer")
						}
						time.Sleep(10 * time.Millisecond)
					}
					if !timedOut {
						if err := os.WriteFile(filepath.Join(root, "release-resume"), nil, 0o644); err != nil {
							t.Fatal(err)
						}
					}
				}

				// The timed-out case starts its short acknowledgement timeout
				// only after the adapter has received the request, so the
				// external bridge cannot race the deadline.
				limit := 10 * time.Second
				if timedOut {
					limit = 45 * time.Second
				}
				var result error
				deadline := time.After(limit)
			acknowledging:
				for {
					select {
					case result = <-resolved:
						break acknowledging
					case <-events.Ready():
						event, _, _ := events.TryRecv()
						goalRecord(t, relay, inFlight, event)
					case err := <-runtime:
						t.Fatalf("the runtime stopped before answering: %v", err)
					case <-deadline:
						t.Fatal("the answer must be acknowledged")
					}
				}
				if cut != nil {
					switch {
					case timedOut || (rejectCode != nil && *rejectCode == -32603):
						expected := "recorded rejection"
						if timedOut {
							expected = "acknowledgement timed out"
						}
						if result == nil || !strings.Contains(result.Error(), expected) {
							t.Fatalf("answer result %v, want %q", result, expected)
						}
						if _, ok := cut.TryRecv(); ok {
							t.Fatal("an ambiguous resume failure must retain its reservation")
						}
						if timedOut {
							if err := os.WriteFile(filepath.Join(root, "release-resume"), nil, 0o644); err != nil {
								t.Fatal(err)
							}
						}
					case rejectCode != nil:
						if result == nil || !strings.Contains(result.Error(), "recorded rejection") {
							t.Fatalf("answer result %v", result)
						}
						deadline := time.After(10 * time.Second)
					releasing:
						for {
							select {
							case baseline := <-cut.C():
								if baseline.Err != nil {
									t.Fatal(baseline.Err)
								}
								break releasing
							case <-events.Ready():
								event, _, _ := events.TryRecv()
								goalRecord(t, relay, inFlight, event)
							case <-deadline:
								t.Fatal("a proven rejection must release its reservation")
							}
						}
					default:
						if result != nil {
							t.Fatal(result)
						}
						deadline := time.Now().Add(10 * time.Second)
						for {
							var inProgress bool
							relay.Read(func(observed *DurableRelay) {
								inProgress = observed.turnInProgress()
							})
							if inProgress {
								break
							}
							event, _ := goalNext(t, events, time.Until(deadline))
							goalRecord(t, relay, inFlight, event)
						}
						if _, ok := cut.TryRecv(); ok {
							t.Fatal("the cut was taken while the resumed turn ran")
						}
						var err error
						relay.Write(func(guard *DurableRelay) {
							_, err = guard.RecordObservation(core.RelayObservationHarnessTurnSettled{})
						})
						if err != nil {
							t.Fatal(err)
						}
						if baseline, ok := cut.TryRecv(); !ok || baseline.Err != nil {
							t.Fatal("the cut was not taken after the turn settled")
						}
					}
				} else if result != nil {
					t.Fatal(result)
				}
				recovery, unlock := context.Lock()
				answered := recovery.State.AnsweredResume
				unlock()
				if answered == nil || *answered != "explicit-1" {
					t.Fatalf("answered resume %v", answered)
				}
			}
		}
		if queuedPrompt {
			deadline := time.Now().Add(10 * time.Second)
		prompting:
			for {
				event, _ := goalNext(t, events, time.Until(deadline))
				switch event := event.(type) {
				case core.RuntimeEventPromptFinished:
					if event.RequestID != "queued-work" {
						t.Fatalf("finished %s", event.RequestID)
					}
					if completion := core.ClassifyPromptCompletion(event.StopReason); completion != core.PromptCompletionFinished {
						t.Fatalf("completion %v", completion)
					}
					break prompting
				case core.RuntimeEventElicitationRequested:
					t.Fatal("ordinary reopen must not ask to resume the goal")
				default:
				}
			}
		}
		sendTestCommand(requests, CommandRequestClose{RequestID: "close"})
	closing:
		for {
			event, ok := goalNext(t, events, 10*time.Second)
			if !ok {
				break
			}
			switch event := event.(type) {
			case core.RuntimeEventSessionUpdate:
				bytes += len(goalUpdateText(event.Update))
			case core.RuntimeEventCloseApplied:
				break closing
			case core.RuntimeEventElicitationRequested:
				t.Fatal("automatic recovery must not ask")
			default:
			}
		}
		goalAwaitStopped(t, requests, events, runtime)
		var live map[string]PendingElicitation
		relay.Read(func(observed *DurableRelay) {
			live = observed.operatorAway.liveQuestions()
		})
		if len(live) != 0 {
			t.Fatalf("live questions %v", live)
		}
		resumes, _ := os.ReadFile(filepath.Join(root, "resumes"))
		expected := 0
		if decision || (answer != nil && *answer) {
			expected = 1
		}
		if count := strings.Count(string(resumes), "\n"); count != expected {
			t.Fatalf("%+v: %d resumes, want %d", tc, count, expected)
		}
		if running && bytes != 80000 {
			t.Fatalf("%d bytes", bytes)
		}
	}
}

func TestGoalControlsWorkDuringPromptsAndPendingResumeWithLargeOutput(t *testing.T) {
	for _, harness := range []core.HarnessKind{core.HarnessKindCodex, core.HarnessKindClaude} {
		for _, foreground := range []bool{false, true} {
			root := t.TempDir()
			script := filepath.Join(root, "controls.py")
			if err := os.WriteFile(script, []byte(goalControlsScript), 0o644); err != nil {
				t.Fatal(err)
			}
			context := NewShared(core.GoalRecoveryContext{})
			spec := acpFeaturesSpec(core.TestPython(), []string{script}, map[string]string{
				"CODEX": strconv.FormatBool(harness == core.HarnessKindCodex),
			}, root)
			spec.GoalRecovery = context
			spec.Harness = harness
			requests := newCommandChannel(8)
			eventsQueue := newRuntimeEventQueue(2)
			events := eventsQueue.rx
			runtime := make(chan error, 1)
			go func() { runtime <- Run(spec, requests.rx, RuntimeEventSenderFrom(eventsQueue)) }()
			next := func() core.RuntimeEvent {
				event, ok := goalNext(t, events, 10*time.Second)
				if !ok {
					t.Fatal("runtime remains alive")
				}
				return event
			}
			for {
				if _, ok := next().(core.RuntimeEventSessionStarted); ok {
					break
				}
			}
			recovery, unlock := context.Lock()
			supportsClear := recovery.State.Supports(core.GoalControlActionClear)
			active := recovery.State.Active()
			unlock()
			if !supportsClear {
				t.Fatal("clear is not supported")
			}
			if !active {
				t.Fatal("both adapters' session-open AIR goal snapshot is ingested")
			}
			awaitText := func(text string) {
				for {
					if update, ok := next().(core.RuntimeEventSessionUpdate); ok && goalUpdateText(update.Update) == text {
						return
					}
				}
			}
			if foreground {
				sendTestCommand(requests, CommandRequestPrompt{
					RequestID: "work",
					Prompt:    []schema.ContentBlock{acpFeaturesText("work")},
				})
				awaitText("prompt-started")
			}
			if harness == core.HarnessKindCodex {
				sendTestCommand(requests, CommandRequestGoalControl{RequestID: "resume", Action: core.GoalControlActionResume})
				awaitText("resume-pending")
				sendTestCommand(requests, CommandRequestGoalControl{RequestID: "pause", Action: core.GoalControlActionPause})
			} else {
				sendTestCommand(requests, CommandRequestGoalControl{RequestID: "unsupported", Action: core.GoalControlActionPause})
			}
			bytes := 0
		controls:
			for {
				switch event := next().(type) {
				case core.RuntimeEventGoalControlApplied:
					if event.RequestID != "pause" {
						t.Fatalf("applied %s", event.RequestID)
					}
					break controls
				case core.RuntimeEventCommandRejected:
					if harness != core.HarnessKindClaude || event.RequestID != "unsupported" ||
						!strings.Contains(event.Message, "not supported") {
						t.Fatalf("rejected %+v", event)
					}
					break controls
				case core.RuntimeEventSessionUpdate:
					bytes += len(goalUpdateText(event.Update))
				default:
				}
			}
			sendTestCommand(requests, CommandRequestGoalControl{RequestID: "clear", Action: core.GoalControlActionClear})
			want := 1
			if harness == core.HarnessKindCodex {
				want = 2
			}
			for completed := 0; completed < want; {
				switch event := next().(type) {
				case core.RuntimeEventGoalControlApplied:
					if event.RequestID != "clear" && event.RequestID != "resume" {
						t.Fatalf("applied %s", event.RequestID)
					}
					completed++
				case core.RuntimeEventSessionUpdate:
					bytes += len(goalUpdateText(event.Update))
				case core.RuntimeEventCommandRejected:
					t.Fatal(event.Message)
				default:
				}
			}
			wantBytes := 100000
			if harness == core.HarnessKindCodex {
				wantBytes = 200000
			}
			if bytes != wantBytes {
				t.Fatalf("%d bytes, want %d", bytes, wantBytes)
			}
			recovery, unlock = context.Lock()
			snapshot := recovery.State.Snapshot
			unlock()
			if snapshot != nil {
				t.Fatal("late resume acknowledgement must not reactivate a cleared goal")
			}
			sendTestCommand(requests, CommandRequestGoalControl{RequestID: "denied", Action: core.GoalControlActionClear})
			for {
				if rejected, ok := next().(core.RuntimeEventCommandRejected); ok {
					if rejected.RequestID != "denied" || !strings.Contains(rejected.Message, "control denied by test adapter") {
						t.Fatalf("rejected %+v", rejected)
					}
					break
				}
			}
			if harness == core.HarnessKindCodex {
				sendTestCommand(requests, CommandRequestGoalControl{RequestID: "unfinished-resume", Action: core.GoalControlActionResume})
				awaitText("resume-pending")
				sendTestCommand(requests, CommandRequestCancel{RequestID: "cancel"})
				for {
					if _, ok := next().(core.RuntimeEventCancelApplied); ok {
						break
					}
				}
			}
			sendTestCommand(requests, CommandRequestClose{RequestID: "close"})
			for {
				if _, ok := next().(core.RuntimeEventCloseApplied); ok {
					break
				}
			}
			goalAwaitStopped(t, requests, events, runtime)
		}
	}
}

// The bridge sees execution updates before the relay journals them. Hold
// the relay on the first turn while a permission answer delays Stop.
func TestCodexInterruptChecksLiveExecutionAfterPermissionWrite(t *testing.T) {
	for _, origin := range []string{"autonomous", "prompt", "resume"} {
		transitions := []string{"same", "successor"}
		if origin != "resume" {
			transitions = append(transitions, "idle")
		}
		for _, next := range transitions {
			t.Run(origin+"/"+next, func(t *testing.T) {
				durable := rtMust(openRelay(t, t.TempDir(), session, "test"))
				durable.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
				if origin == "prompt" {
					submitRelay(durable, "goal-prompt", prompt("/goal finish"))
					rtMust(durable.ClaimPendingCommands(true))
				}
				relay := newTestRelayCell(t, durable)
				owner := weak.Make(relay)
				spec := acpDriveSpec("codex", core.HarnessKindCodex, core.ExecutionPolicyConfiguredApprovals, t.TempDir())
				spec.TerminalOwner = &owner
				queue := newRuntimeEventQueue(4)
				events := RuntimeEventSenderFrom(queue)
				pending := DefaultPendingElicitations()
				s := servedSession{spec: &spec, pending: &pending, terminals: rtMust(NewTerminalRegistry(events))}
				update := func(status, id string) {
					rtNoErr(publish(t.Context(), &spec, events, map[string]any{
						"execution": map[string]any{"version": 1, "status": status, "turnId": id},
					}))
				}
				if origin == "resume" {
					update("idle", "")
				} else {
					update("running", "first")
				}
				event, _ := goalNext(t, queue.rx, 5*time.Second)
				goalRecord(t, relay, map[string]core.RelayCommand{}, event)
				claimed := RelayWriteValue(relay, func(r *DurableRelay) []core.ClaimedRelayCommand {
					if origin == "resume" {
						submitRelay(r, "goal-resume-by-user", core.RelayCommandGoalControl{Action: core.GoalControlActionResume})
						rtMust(r.ClaimPendingCommands(true))
					}
					if origin == "prompt" {
						rtMust(r.RecordCommandCompleted("goal-prompt", rtPromptOutcome("end_turn")))
					}
					submitRelay(r, "interrupt", r.OperationalState().TurnControls.Interrupt)
					return rtMust(r.ClaimPendingCommands(true))
				})
				rtEqual(t, len(claimed), 1)
				request := acpCommand(&claimed[0]).(CommandRequestCancelUnpromptedTurn)
				turn := pending.approvalTurn()
				rtEqual(t, turn.commit(t.Context()), true)
				finish := sync.OnceFunc(turn.finishWrite)
				t.Cleanup(finish)
				releases := relay.Releases()
				started := make(chan bool, 1)
				go func() {
					stopped, _ := s.stopTurn(turnStop{commandID: request.RequestID, refuse: func(relay *DurableRelay, live *core.GoalRecoveryContext) error {
						if !s.ownsUnprompted(relay, &live.State, request.Target) {
							return core.TurnChanged{}
						}
						return nil
					}})
					started <- stopped != nil
				}()
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				rtNoErr(releases.Changed(ctx))
				switch next {
				case "idle":
					update("idle", "first")
				case "successor":
					update("running", "second")
				}
				finish()
				select {
				case got := <-started:
					rtEqual(t, got, next == "same")
				case <-ctx.Done():
					t.Fatal("stop did not resume after the permission write")
				}
				if next != "same" {
					rtEqual(t, turn.stopped, false)
				}
			})
		}
	}
}

// promptExecutionsScript is Codex with two executions inside one prompt: a
// goal's successor turn, or the implementation of an approved plan.
const promptExecutionsScript = `
import json, os, sys
plan = json.loads(os.environ['PLAN'])
successor = os.environ['SUCCESSOR'] == 'true'
def emit(x):
    try: print(json.dumps(x), flush=True)
    except OSError: os._exit(0) # the test ended the session; Windows reports EINVAL, not a broken pipe
def update(x): emit({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'native','update':x}})
def execution(status, turn): update({'sessionUpdate':'session_info_update','_meta':{'execution':{'version':1,'status':status,'turnId':turn}}})
prompt = None
for line in sys.stdin:
    r=json.loads(line); m=r.get('method'); i=r.get('id')
    if m=='initialize':
        emit({'jsonrpc':'2.0','id':i,'result':{'protocolVersion':1,'agentCapabilities':{},'_meta':{'execution':{'version':1}}}})
    elif m=='session/prompt':
        prompt=i
        execution('running','first')
        if successor: execution('running','second')
        ask = plan or {'toolCall':{'toolCallId':'call','title':'make deploy','kind':'execute','rawInput':{'command':'make deploy'}},
            'options':[{'optionId':'allow','name':'Allow','kind':'allow_once'},{'optionId':'reject','name':'Reject','kind':'reject_once'}]}
        emit({'jsonrpc':'2.0','id':'ask','method':'session/request_permission','params':dict(ask, sessionId='native')})
    elif i=='ask':
        answer=r['result']['outcome']['optionId']
        if plan:
            assert answer=='implement_plan', answer
            execution('idle','second' if successor else 'first'); execution('running','third')
            update({'sessionUpdate':'agent_message_chunk','content':{'type':'text','text':'implementing'}})
        else:
            assert answer=='allow', answer
            emit({'jsonrpc':'2.0','id':prompt,'result':{'stopReason':'end_turn'}}); prompt=None
    elif m=='session/cancel':
        assert plan or prompt is None, 'the interrupt of the first turn stopped the second'
        execution('idle','third' if plan else 'second')
        if prompt is not None: emit({'jsonrpc':'2.0','id':prompt,'result':{'stopReason':'cancelled'}}); prompt=None
    elif i is not None:
        emit({'jsonrpc':'2.0','id':i,'result':{'sessionId':'native','modes':{'currentModeId':'agent','availableModes':[{'id':'agent','name':'Guardian'},{'id':'auto','name':'Auto'}]}} if m=='session/new' else {}})
`

// An interrupt names the turn its prompt started. When Codex runs another
// turn before the prompt answers, the interrupt and Cancel on the open form
// are refused, change nothing and say what to do; an interrupt after the
// prompt answers stops the turn that runs. An approved plan is implemented in
// a second turn of the same prompt, which the prompt's interrupt does stop,
// unless the plan was the other turn's.
func TestAnInterruptOfAnOpenCodexPromptStopsOnlyWhatThePromptStarted(t *testing.T) {
	for _, test := range []struct{ plan, successor bool }{{successor: true}, {plan: true}, {plan: true, successor: true}} {
		plan := test.plan
		t.Run(fmt.Sprintf("%+v", test), func(t *testing.T) {
			root := t.TempDir()
			script := filepath.Join(root, "executions.py")
			rtNoErr(os.WriteFile(script, []byte(promptExecutionsScript), 0o644))
			request := []byte("null")
			if plan {
				params, _, _ := bridgePlanRequest(t, core.HarnessKindCodex)
				request = rtMust(json.Marshal(params))
			}
			spec := acpFeaturesSpec(core.TestPython(), []string{script}, map[string]string{
				"PLAN": string(request), "SUCCESSOR": strconv.FormatBool(test.successor)}, root)
			spec.Harness = core.HarnessKindCodex
			spec.ExecutionPolicy = core.ExecutionPolicyConfiguredApprovals
			spec.GoalRecovery = NewShared(core.GoalRecoveryContext{})
			spec.OperatorAway = &OperatorAway{}
			durable := rtMust(openRelay(t, t.TempDir(), session, "test"))
			durable.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
			relay := newTestRelayCell(t, durable)
			owner := weak.Make(relay)
			spec.TerminalOwner = &owner
			requests, queue := newCommandChannel(8), newRuntimeEventQueue(2)
			runtime := make(chan error, 1)
			go func() { runtime <- Run(spec, requests.rx, RuntimeEventSenderFrom(queue)) }()
			inFlight := map[string]core.RelayCommand{}
			await := func(wanted func(core.RuntimeEvent) bool) {
				t.Helper()
				for {
					event, ok := goalNext(t, queue.rx, 10*time.Second)
					if !ok {
						t.Fatal("the runtime ended")
					}
					goalRecord(t, relay, inFlight, event)
					if wanted(event) {
						return
					}
				}
			}
			submit := func(id string, command func(*DurableRelay) core.RelayCommand) {
				claimed := RelayWriteValue(relay, func(r *DurableRelay) []core.ClaimedRelayCommand {
					submitRelay(r, id, command(r))
					return rtMust(r.ClaimPendingCommands(true))
				})
				rtEqual(t, len(claimed), 1)
				inFlight[id] = claimed[0].Command
				sendTestCommand(requests, acpCommand(&claimed[0]))
			}
			interrupt := func(r *DurableRelay) core.RelayCommand { return r.OperationalState().TurnControls.Interrupt }
			var form core.ElicitationRequest
			resolve := func(response core.ElicitationResponse) error {
				resolved := make(chan error, 1)
				sendTestCommand(requests, CommandRequestResolveElicitation{ElicitationID: form.ID, Response: response, Resolved: resolved})
				return awaitApproval(t, "the form was not resolved", resolved)
			}
			applied := func(id string) func(core.RuntimeEvent) bool {
				return func(event core.RuntimeEvent) bool {
					cancel, ok := event.(core.RuntimeEventCancelApplied)
					return ok && cancel.RequestID == id
				}
			}

			await(func(event core.RuntimeEvent) bool { _, ok := event.(core.RuntimeEventSessionStarted); return ok })
			submit("codex-prompt", func(*DurableRelay) core.RelayCommand { return prompt("work") })
			await(func(event core.RuntimeEvent) bool {
				requested, ok := event.(core.RuntimeEventElicitationRequested)
				form = requested.Request
				return ok
			})
			refused := func(event core.RuntimeEvent) bool {
				rejected, ok := event.(core.RuntimeEventCommandRejected)
				if ok {
					rtEqual(t, rejected.RequestID, "early-interrupt")
					rtEqual(t, rejected.Reason, core.OutcomeReasonAdmissionRejected)
					rtEqual(t, rejected.Message, core.InterruptPromptTurnChanged)
				}
				return ok
			}
			finished := func(event core.RuntimeEvent) bool { _, ok := event.(core.RuntimeEventPromptFinished); return ok }
			if plan {
				rtNoErr(resolve(planImplement()))
				await(func(event core.RuntimeEvent) bool {
					update, ok := event.(core.RuntimeEventSessionUpdate)
					return ok && goalUpdateText(update.Update) == "implementing"
				})
				if test.successor {
					submit("early-interrupt", interrupt)
					await(refused)
				} else {
					submit("plan-interrupt", interrupt)
					await(applied("plan-interrupt"))
					await(finished)
				}
			} else {
				submit("early-interrupt", interrupt)
				await(refused)
				var changed core.TurnChanged
				if err := resolve(core.ElicitationResponse{Action: core.ElicitationResponseCancel}); !errors.As(err, &changed) || !changed.PromptOpen {
					t.Fatalf("Cancel on the form: %v", err)
				}
				rtNoErr(resolve(core.ElicitationResponse{Action: core.ElicitationResponseAccept,
					Content: map[string]core.ElicitationValue{"choice": core.ElicitationValueString("allow")}}))
				await(finished)
				submit("fresh-interrupt", interrupt)
				await(applied("fresh-interrupt"))
			}
			goalAwaitStopped(t, requests, queue.rx, runtime)
		})
	}
}

// goalRequireWorded checks that every sentence of the goal question that is
// ours reads in each language, and that the person's own objective, the
// option values and the English question stay as they are.
func goalRequireWorded(t *testing.T, request core.ElicitationRequest) {
	t.Helper()
	sentences := func(request core.ElicitationRequest) []string {
		field := request.Fields[0]
		options := field.Kind.(core.ElicitationFieldKindSingleSelect).Options
		if options[0].Value != "resume" || options[1].Value != "pause" {
			t.Fatalf("the options are %+v", options)
		}
		return []string{*request.Title, *request.Description, field.Title, options[0].Title, options[1].Title}
	}
	english := sentences(request.In(l10n.For(l10n.English)))
	for _, language := range []l10n.Language{"es", "fr", "pt-BR"} {
		worded := request.In(l10n.For(language))
		if worded.Message != request.Message {
			t.Errorf("%s: the objective reads %q, want %q", language, worded.Message, request.Message)
		}
		for i, sentence := range sentences(worded) {
			if sentence == english[i] {
				t.Errorf("%s: %q is in English", language, sentence)
			}
		}
	}
	if again := sentences(request); !slices.Equal(again, english) {
		t.Errorf("wording the question changed it to %q, want %q", again, english)
	}
}
