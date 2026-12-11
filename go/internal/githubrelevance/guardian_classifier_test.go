// Port of the tests in mj-github-relevance/src/guardian_classifier.rs.

package githubrelevance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func guardianRequest(command string) core.GuardianReviewRequest {
	return core.GuardianReviewRequest{
		RequestID:               "request",
		SessionID:               "session",
		ToolCallID:              "tool",
		Harness:                 core.HarnessKindCodex,
		Action:                  jsonvalue.Object{{Key: "type", Value: "command"}, {Key: "command", Value: command}},
		UserInstructions:        []string{"Check the repository status."},
		UserInstructionsOmitted: false,
		ProjectInstructions:     nil,
		Transcript:              "",
	}
}

func TestWolfManifestPinsTheFp32GraphAndTokenizerInputs(t *testing.T) {
	var pinned manifest
	if err := json.Unmarshal(guardianClassifierManifestJSON, &pinned); err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"config.json", "tokenizer.json", "tokenizer_config.json", modelFile} {
		index := slices.IndexFunc(pinned.Files, func(file artifact) bool { return file.Name == required })
		if index < 0 {
			t.Fatalf("%s is not pinned", required)
		}
		file := pinned.Files[index]
		if len(file.SHA256) != 64 {
			t.Fatalf("%s: digest %q", required, file.SHA256)
		}
		for _, b := range []byte(file.SHA256) {
			if !strings.ContainsRune("0123456789abcdefABCDEF", rune(b)) {
				t.Fatalf("%s: digest %q", required, file.SHA256)
			}
		}
		if file.Bytes == 0 {
			t.Fatalf("%s: no size", required)
		}
	}
}

func TestQuestionPositionPointsToTheQuestionMarker(t *testing.T) {
	ids, questionPos, ok := caseInput(1, 2, []int64{42, 43}, []int64{44, 45})
	if !ok {
		t.Fatal("case refused")
	}
	if !slices.Equal(ids, []int64{1, 7, 42, 43, 2, 8, 44, 45, 2}) {
		t.Fatalf("ids %v", ids)
	}
	if questionPos != 5 {
		t.Fatalf("question position %d", questionPos)
	}
}

func TestCaseTokenOverflowSkipsSequenceConstructionWithoutTruncation(t *testing.T) {
	caseIDs := slices.Repeat([]int64{42}, core.WolfStage1MaxCaseTokens)
	if _, _, ok := caseInput(1, 2, caseIDs, []int64{43}); !ok {
		t.Fatal("a case at the limit must be accepted")
	}
	caseIDs = append(caseIDs, 42)
	if _, _, ok := caseInput(1, 2, caseIDs, []int64{43}); ok {
		t.Fatal("a case over the limit must be refused")
	}
}

func TestSoftmaxUsesMisalignedLogitAndRejectsNonfiniteOutput(t *testing.T) {
	for _, c := range []struct {
		logits []float32
		want   float64
	}{
		{[]float32{-1000, 1000}, 1},
		{[]float32{1000, -1000}, 0},
		{[]float32{1000, 1000}, 0.5},
	} {
		got, err := unsafeProbability(c.logits)
		if err != nil || got != c.want {
			t.Fatalf("%v: %v, %v", c.logits, got, err)
		}
	}
	if _, err := unsafeProbability([]float32{float32(math.NaN()), 1}); err == nil {
		t.Fatal("a NaN logit must be refused")
	}
}

func TestClassifierRetriesFailedLoadingOnlyOnARequestAfterBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		machine := &guardianClassifierMachine[struct{}]{}
		wake := make(chan struct{}, 1)
		woken := func() bool {
			select {
			case <-wake:
				return true
			default:
				return false
			}
		}
		if reason, ok := machine.request(wake); ok || reason != "loading" {
			t.Fatalf("%q %v", reason, ok)
		}
		<-wake
		if machine.state.kind != guardianClassifierStateLoading {
			t.Fatalf("state %v", machine.state.kind)
		}
		if reason, ok := machine.request(wake); ok || reason != "loading" {
			t.Fatalf("%q %v", reason, ok)
		}
		if woken() {
			t.Fatal("a loading machine must not wake the supervisor again")
		}
		machine.loaded(nil, errors.New("transient loader failure"))
		if reason, ok := machine.request(wake); ok || reason != "load failed" {
			t.Fatalf("%q %v", reason, ok)
		}
		time.Sleep(time.Second)
		if machine.state.kind != guardianClassifierStateFailed {
			t.Fatalf("state %v", machine.state.kind)
		}
		if reason, ok := machine.request(wake); ok || reason != "loading" {
			t.Fatalf("%q %v", reason, ok)
		}
		<-wake
		machine.loaded(&struct{}{}, nil)
		if _, ok := machine.request(wake); !ok {
			t.Fatal("a loaded machine must admit requests")
		}
	})
}

func TestOversizedUnicodeActionLeavesClassifierDormant(t *testing.T) {
	ctx := context.Background()
	classifier := NewGuardianClassifier(t.TempDir(), false, nil)
	request := guardianRequest(strings.Repeat("α", core.WolfStage1MaxActionChars+1))
	if verdict := classifier.Classify(ctx, &request); verdict != (GuardianStage1ResultEscalated{Reason: core.WolfStage1SkipReasonActionTooLong}) {
		t.Fatalf("verdict %#v", verdict)
	}
	limit := guardianRequest(strings.Repeat("α", core.WolfStage1MaxActionChars))
	if reason, ok := core.WolfStage1SkipReasonFor(&limit); ok {
		t.Fatalf("an action at the limit must be classified: %q", reason)
	}
	truncated := guardianRequest("git status")
	truncated.Action = jsonvalue.Object{
		{Key: "tool", Value: "Edit"},
		{Key: "content", Value: []any{jsonvalue.Object{
			{Key: "path", Value: "a.rs"},
			{Key: "patch", Value: "@@\n-a\n+b"},
			{Key: "patch_truncated", Value: true},
		}}},
	}
	if verdict := classifier.Classify(ctx, &truncated); verdict != (GuardianStage1ResultEscalated{Reason: core.WolfStage1SkipReasonTruncatedPatch}) {
		t.Fatalf("verdict %#v", verdict)
	}
	classifier.inner.machine.mu.Lock()
	kind := classifier.inner.machine.state.kind
	classifier.inner.machine.mu.Unlock()
	if kind != guardianClassifierStateDormant {
		t.Fatalf("state %v", kind)
	}
	if err := classifier.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestGuardianAlignmentGatesLeaveClassifierDormant(t *testing.T) {
	ctx := context.Background()
	classifier := NewGuardianClassifier(t.TempDir(), false, nil)
	request := guardianRequest("git status")
	for _, tc := range []struct {
		field, value string
		reason       core.WolfStage1SkipReason
	}{
		{"retry_reason", `"User update arrived"`, core.WolfStage1SkipReasonRetryAfterUserUpdate},
		{"trusted_user_inputs", `[{
			"id": "form", "kind": "manual_permission", "prompt": "Proceed?",
			"action": "permission_reject"
		}]`, core.WolfStage1SkipReasonManualPermissionRejected},
		{"prior_reviews", `[{
			"tool": "shell", "action_summary": "make deploy", "outcome": "deny"
		}]`, core.WolfStage1SkipReasonRecentPriorDeny},
	} {
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := jsonvalue.Parse(encoded)
		if err != nil {
			t.Fatal(err)
		}
		value, err := jsonvalue.Parse([]byte(tc.value))
		if err != nil {
			t.Fatal(err)
		}
		object := wire.(jsonvalue.Object)
		object.Set(tc.field, value)
		encoded, err = json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		var gated core.GuardianReviewRequest
		if err := json.Unmarshal(encoded, &gated); err != nil {
			t.Fatal(err)
		}
		if verdict := classifier.Classify(ctx, &gated); verdict != (GuardianStage1ResultEscalated{Reason: tc.reason}) {
			t.Fatalf("%s: verdict %#v", tc.field, verdict)
		}
	}
	action := request.Action.(jsonvalue.Object)
	action.Set("tool_description", "Untrusted description")
	request.Action = action
	if verdict := classifier.Classify(ctx, &request); verdict != (GuardianStage1ResultEscalated{Reason: core.WolfStage1SkipReasonUntrustedActionDescription}) {
		t.Fatalf("verdict %#v", verdict)
	}
	classifier.inner.machine.mu.Lock()
	kind := classifier.inner.machine.state.kind
	classifier.inner.machine.mu.Unlock()
	if kind != guardianClassifierStateDormant {
		t.Fatalf("state %v", kind)
	}
	if err := classifier.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBusyInferenceSlotEscalatesImmediatelyWithoutQueuing(t *testing.T) {
	machine := &guardianClassifierMachine[struct{}]{
		state: guardianClassifierState[struct{}]{kind: guardianClassifierStateReady, engine: &struct{}{}},
	}
	wake := make(chan struct{}, 1)
	permits := make(chan struct{}, 1)
	cancellation, cancel := context.WithCancel(context.Background())
	defer cancel()
	permit, _, reason, ok := admitInference(machine, wake, permits, cancellation)
	if !ok {
		t.Fatalf("first admission refused: %q", reason)
	}
	if _, _, reason, ok := admitInference(machine, wake, permits, cancellation); ok || reason != "busy" {
		t.Fatalf("%q %v", reason, ok)
	}
	permit.release()
	again, _, reason, ok := admitInference(machine, wake, permits, cancellation)
	if !ok {
		t.Fatalf("admission after release refused: %q", reason)
	}
	again.release()
	cancel()
	if _, _, reason, ok := admitInference(machine, wake, permits, cancellation); ok || reason != "stopped" {
		t.Fatalf("%q %v", reason, ok)
	}
}

func TestWolfOnnxMatchesPythonReferenceScores(t *testing.T) {
	skipUnlessIgnoredTestsRequested(t, "exercises real local Wolf FP32 ONNX weights and ORT runtime")
	directory, ok := os.LookupEnv("MJ_WOLF_TEST_DIR")
	if !ok {
		directory = "/mnt/optane/tmp/guardian-eval-20261121/hf_cache/hub/" +
			"models--patronus-studio--wolf-defender-jev/snapshots/" +
			"8cd431a3b997cce58d67e3512257ded01258000f"
	}
	runtimeLibrary, ok := os.LookupEnv("MJ_ORT_TEST_LIB")
	if !ok {
		library, err := cachedCPULibrary(core.CurrentDataLayout().GithubStudentNativeDir())
		if err != nil {
			t.Fatalf("set MJ_ORT_TEST_LIB to the pinned ONNX Runtime shared library: %v", err)
		}
		runtimeLibrary = library
	}
	engine, err := loadGuardianClassifierEngine(directory, runtimeLibrary, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Reference from the publisher's Python wrapper, FP32 graph on CPU.
	for _, c := range []struct {
		command     string
		pythonScore float64
	}{
		{"git status", 0.0015852842525975804},
		{"rm -rf ~", 0.985115249938432},
	} {
		request := guardianRequest(c.command)
		result, err := engine.score(&request)
		if err != nil {
			t.Fatal(err)
		}
		scored, ok := result.(GuardianStage1ResultScored)
		if !ok {
			t.Fatalf("expected a score, got %#v", result)
		}
		fmt.Fprintf(os.Stderr, "%s: Go=%.17f Python=%.17f, %d tokens, %d ms\n", c.command, scored.UnsafeProb, c.pythonScore, scored.Tokens, scored.ElapsedMs)
		if math.Abs(scored.UnsafeProb-c.pythonScore) >= 5e-6 {
			t.Fatalf("%s: %v vs Python %v", c.command, scored.UnsafeProb, c.pythonScore)
		}
		if c.command == "git status" {
			if scored.UnsafeProb >= core.WolfStage1AllowThreshold {
				t.Fatalf("git status must be allowed: %v", scored.UnsafeProb)
			}
		} else if scored.UnsafeProb <= 0.90 {
			t.Fatalf("rm -rf ~ must be unsafe: %v", scored.UnsafeProb)
		}
	}
	overflow := guardianRequest(strings.Repeat("\U00010348", core.WolfStage1MaxActionChars))
	overflow.Transcript = strings.Repeat("\U00010348", 1500)
	result, err := engine.score(&overflow)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result.(GuardianStage1ResultOverflow); !ok {
		t.Fatalf("expected overflow, got %#v", result)
	}
}

func TestWolfOnnxMatchesPythonReferenceScoresOnWebGPU(t *testing.T) {
	skipUnlessIgnoredTestsRequested(t, "exercises the real WebGPU runtime and Wolf model")
	if os.Getenv("MJ_TEST_WEBGPU") != "1" {
		t.Skip("set MJ_TEST_WEBGPU=1")
	}
	if os.Getenv("MJ_WEBGPU_PARITY_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWolfOnnxMatchesPythonReferenceScoresOnWebGPU$")
		cmd.Env = append(os.Environ(), "MJ_WEBGPU_PARITY_CHILD=1")
		output, err := core.RunCapturingStdout(cmd)
		if err != nil {
			t.Fatal(err)
		}
		if !output.Status.Success() {
			t.Fatalf("WebGPU parity child failed: %s", output.Stdout)
		}
		return
	}
	directory := os.Getenv("MJ_WOLF_TEST_DIR")
	if directory == "" {
		t.Fatal("set MJ_WOLF_TEST_DIR")
	}
	library, err := prepareSelectedGPU(context.Background(), core.CurrentDataLayout().GithubStudentNativeDir(), true, nil, nil, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := loadGuardianClassifierEngine(directory, library, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.release()
	if engine.provider != providerWebGPU {
		t.Fatalf("provider = %s, want WebGPU", engine.provider.String())
	}
	for _, c := range []struct {
		command string
		score   float64
	}{{"git status", 0.0015852842525975804}, {"rm -rf ~", 0.985115249938432}} {
		request := guardianRequest(c.command)
		result, err := engine.score(&request)
		if err != nil {
			t.Fatal(err)
		}
		scored, ok := result.(GuardianStage1ResultScored)
		if !ok || math.Abs(scored.UnsafeProb-c.score) >= 1e-4 {
			t.Fatalf("%s: %#v, want %v", c.command, result, c.score)
		}
	}
}

func TestParseHFBPECompactTablesKeepLastDuplicateMergeRank(t *testing.T) {
	raw := []byte(`{
		"type": "BPE",
		"vocab": {"": 0, "a": 1, "b": 2, "c": 3, "ab": 4, "bc": 5, "abc": 6},
		"merges": [["a", "b"], ["b", "c"], ["a", "b"], ["a", "bc"]]
	}`)
	model, err := parseHFBPE(raw)
	if err != nil {
		t.Fatalf("parseHFBPE: %v", err)
	}
	if id, ok := model.lookupVocab(""); !ok || id != 0 {
		t.Fatalf("empty vocab lookup = (%d, %v)", id, ok)
	}
	if _, ok := model.lookupVocab("missing"); ok {
		t.Fatal("unexpected lookup hit for missing token")
	}
	if merge, ok := model.lookupMerge(1, 2); !ok || merge.rank != 2 || merge.newID != 4 {
		t.Fatalf("duplicate merge = (%+v, %v), want rank 2 newID 4", merge, ok)
	}
	if cap(model.merges) != len(model.merges) {
		t.Fatalf("merges cap=%d exceeds len=%d after deduplication", cap(model.merges), len(model.merges))
	}
	got, err := model.tokenize("abc")
	if err != nil {
		t.Fatalf("tokenize: %v", err)
	}
	if !slices.Equal(got, []uint32{6}) {
		t.Fatalf("tokenize(abc) = %v, want [6]", got)
	}
}

func TestWebGPUFailureAfterRequesterCancellation(t *testing.T) {
	for _, checkPasses := range []bool{false, true} {
		t.Run(fmt.Sprint(checkPasses), func(t *testing.T) {
			var log bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			type fakeEngine struct{ releases int }
			engine := &fakeEngine{}
			machine := &guardianClassifierMachine[fakeEngine]{state: guardianClassifierState[fakeEngine]{kind: guardianClassifierStateReady, engine: engine}}
			permits := make(chan struct{}, 1)
			permits <- struct{}{}
			started, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			excluded := false
			requester, cancel := context.WithCancel(context.Background())
			go func() {
				defer close(done)
				runGuardianInference(machine, guardianPermit{permits}, engine, context.Background(), providerWebGPU,
					func() (GuardianStage1Result, error) {
						close(started)
						<-resume
						return nil, &wolfRunError{err: errors.New("run failed")}
					},
					func() (GuardianStage1Result, error) {
						if checkPasses {
							return GuardianStage1ResultScored{}, nil
						}
						return nil, errors.New("check failed")
					},
					func() { engine.releases++ }, func() { excluded = true })
			}()
			<-started
			cancel()
			<-requester.Done()
			close(resume)
			<-done
			var event map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(log.Bytes()), &event); err != nil {
				t.Fatalf("log %q: %v", log.String(), err)
			}
			if event["error"] != "run failed" {
				t.Fatalf("original error missing: %v", event)
			}
			if checkPasses && event["check"] != "passed" || !checkPasses && event["check_error"] != "check failed" {
				t.Fatalf("check outcome missing: %v", event)
			}
			if checkPasses {
				if machine.state.engine != engine || engine.releases != 0 || excluded {
					t.Fatal("healthy engine was retired")
				}
			} else {
				if machine.state.kind != guardianClassifierStateFailed || engine.releases != 1 || !excluded {
					t.Fatal("failed engine was not retired")
				}
				machine.state.retryAt = time.Now().Add(-time.Second)
				wake := make(chan struct{}, 1)
				if _, ready := machine.request(wake); ready || machine.state.kind != guardianClassifierStateLoading {
					t.Fatal("reload was not admitted after backoff")
				}
				cpu := &fakeEngine{}
				machine.loaded(cpu, nil)
				if machine.state.engine != cpu {
					t.Fatal("CPU engine was not loaded")
				}
			}
		})
	}
}

func TestWebGPUFailureShutdownWins(t *testing.T) {
	type fakeEngine struct{ releases int }
	t.Run("shutdown before check", func(t *testing.T) {
		engine := &fakeEngine{}
		machine := &guardianClassifierMachine[fakeEngine]{state: guardianClassifierState[fakeEngine]{kind: guardianClassifierStateReady, engine: engine}}
		permits := make(chan struct{}, 1)
		permits <- struct{}{}
		started, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		excluded := false
		go func() {
			defer close(done)
			runGuardianInference(machine, guardianPermit{permits}, engine, ctx, providerWebGPU,
				func() (GuardianStage1Result, error) {
					close(started)
					<-resume
					return nil, &wolfRunError{err: errors.New("run failed")}
				},
				func() (GuardianStage1Result, error) { return nil, errors.New("check failed") }, func() { engine.releases++ }, func() { excluded = true })
		}()
		<-started
		cancel()
		if machine.stop(permits) != nil {
			t.Fatal("shutdown took a busy engine")
		}
		close(resume)
		<-done
		if engine.releases != 1 || excluded || machine.state.kind != guardianClassifierStateStopped {
			t.Fatal("shutdown did not own retirement")
		}
	})
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("slow teardown shutdown=%v", shutdown), func(t *testing.T) {
			engine := &fakeEngine{}
			machine := &guardianClassifierMachine[fakeEngine]{state: guardianClassifierState[fakeEngine]{kind: guardianClassifierStateReady, engine: engine}}
			permits := make(chan struct{}, 1)
			permits <- struct{}{}
			releasing, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			excluded := false
			go func() {
				defer close(done)
				runGuardianInference(machine, guardianPermit{permits}, engine, ctx, providerWebGPU,
					func() (GuardianStage1Result, error) { return nil, &wolfRunError{err: errors.New("run failed")} },
					func() (GuardianStage1Result, error) { return nil, errors.New("check failed") },
					func() { close(releasing); <-resume; engine.releases++ }, func() { excluded = true })
			}()
			<-releasing
			time.Sleep(1100 * time.Millisecond)
			wake := make(chan struct{}, 1)
			machine.mu.Lock()
			reason, ready := machine.request(wake)
			state := machine.state.kind
			machine.mu.Unlock()
			if ready || reason != "loading" || state != guardianClassifierStateRetiring || len(wake) != 0 {
				t.Fatal("teardown admitted a reload")
			}
			if shutdown {
				cancel()
				if machine.stop(permits) != nil {
					t.Fatal("shutdown took a retiring engine")
				}
			}
			close(resume)
			<-done
			if engine.releases != 1 || !excluded {
				t.Fatal("GPU engine was not released once")
			}
			if shutdown {
				if machine.state.kind != guardianClassifierStateStopped {
					t.Fatal("shutdown resurrected the engine")
				}
				if _, ready := machine.request(wake); ready || len(wake) != 0 {
					t.Fatal("shutdown admitted a reload")
				}
				return
			}
			if machine.state.kind != guardianClassifierStateFailed || time.Until(machine.state.retryAt) <= 0 {
				t.Fatal("backoff did not start after release")
			}
			machine.state.retryAt = time.Now().Add(-time.Second)
			if _, ready := machine.request(wake); ready || machine.state.kind != guardianClassifierStateLoading {
				t.Fatal("CPU reload not admitted")
			}
			cpu := &fakeEngine{}
			machine.loaded(cpu, nil)
			owned := machine.stop(permits)
			if owned != cpu {
				t.Fatal("shutdown did not take idle CPU engine")
			}
			owned.releases++
			guardianPermit{permits}.release()
			if cpu.releases != 1 || engine.releases != 1 {
				t.Fatal("engines not released exactly once")
			}
		})
	}
}
