// Port of mj-worker/src/acp/verdict_client/glide_turn.rs: its test-only
// items and tests.

package worker

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// testSamples are mj-core's recorded GLiDE answers (a JSON array), each
// given an attention answer: these recorded vectors predate attention.
// Exercise the new axis without altering the frozen action probabilities or
// their recorded provenance. The samples are read from
// ../core/testdata/activity_eot_glide/eot_glide_fresh_sample.json.
func testSamples() any {
	data, err := os.ReadFile("../core/testdata/activity_eot_glide/eot_glide_fresh_sample.json")
	if err != nil {
		panic(err)
	}
	parsed, err := jsonvalue.Parse(data)
	if err != nil {
		panic(err)
	}
	samples := parsed.([]any)
	for index, sample := range samples {
		object := sample.(jsonvalue.Object)
		answers, _ := object.Get("answers")
		answersObject := answers.(jsonvalue.Object)
		answersObject.Set("attention", jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
			{Key: "needs_input", Value: 0.0},
			{Key: "important", Value: 1.0},
			{Key: "redundant_request", Value: 0.0},
			{Key: "none", Value: 0.0},
			{Key: "unclear", Value: 0.0},
		}}})
		object.Set("answers", answersObject)
		samples[index] = object
	}
	return samples
}

// glideTurnEdit returns a deep copy of sample with edit applied to the
// object at path.
func glideTurnEdit(sample any, edit func(object *jsonvalue.Object), path ...string) any {
	copied := sample.(jsonvalue.Object).Clone()
	var walk func(object jsonvalue.Object, path []string) jsonvalue.Object
	walk = func(object jsonvalue.Object, path []string) jsonvalue.Object {
		if len(path) == 0 {
			edit(&object)
			return object
		}
		inner, _ := object.Get(path[0])
		object.Set(path[0], walk(inner.(jsonvalue.Object), path[1:]))
		return object
	}
	return walk(copied, path)
}

func TestGlideDistributionsValidateRealProviderVectorsAndRejectPartialScores(t *testing.T) {
	for _, sample := range testSamples().([]any) {
		if _, err := core.ProbabilitiesParse(sample); err != nil {
			t.Fatalf("recorded sample: %v", err)
		}
		partial := glideTurnEdit(sample, func(object *jsonvalue.Object) { object.SwapDelete("required") },
			"answers", "input", "probabilities")
		if _, err := core.ProbabilitiesParse(partial); err == nil {
			t.Fatal("a partial distribution parsed")
		}
		invalid := glideTurnEdit(sample, func(object *jsonvalue.Object) { object.Set("finished", 2.0) },
			"answers", "turn_state", "probabilities")
		if _, err := core.ProbabilitiesParse(invalid); err == nil {
			t.Fatal("an invalid probability parsed")
		}
		olderProxy := glideTurnEdit(sample, func(object *jsonvalue.Object) { object.SwapDelete("attention") }, "answers")
		// Hard-won: 4dbf5e62d: a proxy without the attention question failed every verdict.
		parsed, err := core.ProbabilitiesParse(olderProxy)
		if err != nil {
			t.Fatalf("older proxy: %v", err)
		}
		if parsed.Attention != nil {
			t.Fatal("an older proxy has an attention answer")
		}
		partialAttention := glideTurnEdit(sample, func(object *jsonvalue.Object) { object.SwapDelete("important") },
			"answers", "attention", "probabilities")
		if _, err := core.ProbabilitiesParse(partialAttention); err == nil {
			t.Fatal("a partial attention answer parsed")
		}
	}
}

func TestGlideRelevanceRequiresCompleteDistributions(t *testing.T) {
	request := jsonvalue.Object{
		{Key: "latest_user_message", Value: "Why did CI fail?"},
		{Key: "previous_replies", Value: []any{}},
		{Key: "message", Value: "A stale lock."},
	}
	sample := testSamples().([]any)[0]
	v1Only := glideTurnEdit(sample, func(o *jsonvalue.Object) {
		o.Set("answer", jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{{Key: "yes", Value: 0.25}, {Key: "no", Value: 0.75}}}})
		o.Set("importance", jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
			{Key: "zero", Value: 0.0}, {Key: "one", Value: 0.1}, {Key: "two", Value: 0.49}, {Key: "three", Value: 0.24}, {Key: "four", Value: 0.12}, {Key: "five", Value: 0.05},
		}}})
	}, "answers")
	if _, err := core.ParseMessageProbabilities(v1Only, request); err == nil {
		t.Fatal("accepted v1 two-axis response without v2 axes")
	}
	complete := glideTurnEdit(v1Only, func(o *jsonvalue.Object) {
		o.Set("answer_operator_view", jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
			{Key: "pin_as_answer", Value: 0.80}, {Key: "skip_not_answer", Value: 0.20},
		}}})
		o.Set("answer_role", jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
			{Key: "direct_answer", Value: 0.75},
			{Key: "implicit_review_or_check_result", Value: 0.10},
			{Key: "partial_finding_or_correction", Value: 0.05},
			{Key: "unsolicited_info_on_work_order", Value: 0.02},
			{Key: "already_answered_recap_or_followup", Value: 0.02},
			{Key: "plan_promise_or_unconfirmed_guess", Value: 0.02},
			{Key: "sidestep_or_question_back_only", Value: 0.02},
			{Key: "routine_action_or_progress", Value: 0.02},
		}}})
		o.Set("user_intent_in_context", jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
			{Key: "explicit_question", Value: 0.85},
			{Key: "implicit_info_review_or_check", Value: 0.05},
			{Key: "task_plus_info_or_audit", Value: 0.05},
			{Key: "pure_work_or_approval", Value: 0.05},
		}}})
	}, "answers")
	scores, err := core.ParseMessageProbabilities(complete, request)
	if err != nil {
		t.Fatal(err)
	}
	// The 0.30 cutoff floor rejects weak answer probabilities (0.25) while keeping importance.
	if got := scores.Relevance(); got == nil || got.Answer || got.Importance != 3 {
		t.Fatalf("below-floor relevance = %+v", got)
	}
	// At 0.35 on turn 0, the floored cutoff (0.30) accepts the answer.
	aboveFloor := glideTurnEdit(complete, func(o *jsonvalue.Object) {
		o.Set("answer", jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{{Key: "yes", Value: 0.35}, {Key: "no", Value: 0.65}}}})
	}, "answers")
	scores, err = core.ParseMessageProbabilities(aboveFloor, request)
	if err != nil {
		t.Fatal(err)
	}
	if got := scores.Relevance(); got == nil || !got.Answer || got.Importance != 3 {
		t.Fatalf("relevance = %+v", got)
	}
	// A replay from a worker predating calibration uses the old fixed cutoff (0.85).
	scores.AnswerCutoff = nil
	if got := scores.Relevance(); got == nil || got.Answer || got.Importance != 3 {
		t.Fatalf("legacy rating changed: %+v", got)
	}
	// More prior replies raise the answer cutoff above 0.35 without altering importance.
	request.Set("previous_replies", []any{"A stale lock.", "Testing.", "All clear.", "Rebuilding.", "Pushed."})
	request.Set("message", "Done.")
	scores, err = core.ParseMessageProbabilities(aboveFloor, request)
	if err != nil {
		t.Fatal(err)
	}
	if got := scores.Relevance(); got == nil || got.Answer || got.Importance != 3 {
		t.Fatalf("uncertain late-turn answer changed the importance judgment: %+v", got)
	}
	for _, axis := range []string{"answer_operator_view", "answer_role", "user_intent_in_context"} {
		missing := glideTurnEdit(complete, func(o *jsonvalue.Object) { o.SwapDelete(axis) }, "answers")
		if _, err := core.ParseMessageProbabilities(missing, request); err == nil {
			t.Fatalf("accepted message response missing %s", axis)
		}
	}
	partial := glideTurnEdit(complete, func(o *jsonvalue.Object) { o.SwapDelete("zero") }, "answers", "importance", "probabilities")
	if _, err := core.ParseMessageProbabilities(partial, request); err == nil {
		t.Fatal("accepted importance scores missing zero")
	}
	partialRole := glideTurnEdit(complete, func(o *jsonvalue.Object) { o.SwapDelete("direct_answer") }, "answers", "answer_role", "probabilities")
	if _, err := core.ParseMessageProbabilities(partialRole, request); err == nil {
		t.Fatal("accepted answer_role scores missing direct_answer")
	}
}

func TestAskGlideTurnMessageV2CompactsWireAndCalibratesCutoff(t *testing.T) {
	type capturedRequest struct {
		path string
		body []byte
	}
	captured := make(chan capturedRequest, 4)
	v2Answers := map[string]any{
		"answers": map[string]any{
			"answer":               map[string]any{"probabilities": map[string]float64{"yes": 0.60, "no": 0.40}},
			"answer_operator_view": map[string]any{"probabilities": map[string]float64{"pin_as_answer": 0.50, "skip_not_answer": 0.50}},
			"answer_role": map[string]any{"probabilities": map[string]float64{
				"direct_answer": 0.70, "implicit_review_or_check_result": 0, "partial_finding_or_correction": 0,
				"unsolicited_info_on_work_order": 0, "already_answered_recap_or_followup": 0.10,
				"plan_promise_or_unconfirmed_guess": 0, "sidestep_or_question_back_only": 0, "routine_action_or_progress": 0.20,
			}},
			"user_intent_in_context": map[string]any{"probabilities": map[string]float64{
				"explicit_question": 0.90, "implicit_info_review_or_check": 0, "task_plus_info_or_audit": 0, "pure_work_or_approval": 0.10,
			}},
			"importance": map[string]any{"probabilities": map[string]float64{
				"zero": 0, "one": 0.20, "two": 0.50, "three": 0.20, "four": 0.10, "five": 0,
			}},
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		captured <- capturedRequest{path: r.URL.Path, body: body}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(v2Answers); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	longPrior := strings.Repeat("head ", 90) + strings.Repeat("mid ", 30) + strings.Repeat("tail ", 84)
	messages := []core.EvidenceMessage{
		{Role: "user", Text: "Why did CI fail?"},
		{Role: "assistant", Text: longPrior},
		{Role: "assistant", Text: "r1"},
		{Role: "assistant", Text: "r2"},
		{Role: "assistant", Text: "r3"},
		{Role: "assistant", Text: "r4"},
		{Role: "assistant", Text: "r5"},
		{Role: "assistant", Text: "r6"},
		{Role: "assistant", Text: "r7"},
		{Role: "assistant", Text: "Found the root cause in the lock timeout."},
	}
	client := VerdictClient{endpoint: server.URL, client: server.Client()}
	probs, err := client.askGlideTurn(
		context.Background(),
		&core.TurnEvidence{Phase: core.TurnPhaseMessage},
		core.ContextHistory{Messages: messages},
		&core.ActivityFacts{},
		0,
	)
	if err != nil {
		t.Fatalf("askGlideTurn: %v", err)
	}
	hostedReq := <-captured
	if hostedReq.path != "/v2/message-relevance" {
		t.Fatalf("path = %q, want /v2/message-relevance", hostedReq.path)
	}
	parsedWire, err := jsonvalue.Parse(hostedReq.body)
	if err != nil {
		t.Fatalf("parse wire body: %v", err)
	}
	wireObj := parsedWire.(jsonvalue.Object)
	gotKeys := []string{wireObj[0].Key, wireObj[1].Key, wireObj[2].Key}
	wantKeys := []string{"previous_replies", "latest_user_message", "message"}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("wire keys = %v, want %v", gotKeys, wantKeys)
	}
	wirePrevs := wireObj[0].Value.([]any)
	wantPrevs := []any{strings.Repeat("head ", 90) + " ... " + strings.Repeat("tail ", 84), "r1", "[3 earlier replies omitted]", "r5", "r6", "r7"}
	if !reflect.DeepEqual(wirePrevs, wantPrevs) {
		t.Fatalf("wire previous_replies = %v, want %v", wirePrevs, wantPrevs)
	}
	// Raw v2 cutoff (0.263159326176521) is floored at 0.30.
	const wantCut = 0.30
	if probs.AnswerCutoff == nil || math.Abs(*probs.AnswerCutoff-wantCut) > 1e-12 {
		t.Fatalf("AnswerCutoff = %v, want %.15f", probs.AnswerCutoff, wantCut)
	}
	if rel := probs.Relevance(); rel == nil || !rel.Answer || rel.Importance != 2 {
		t.Fatalf("Relevance() = %+v, want {Answer:true Importance:2}", rel)
	}

	// Direct SystemOne provider sends the same compacted state plus all five v2 questions.
	byokClient := VerdictClient{
		endpoint: server.URL,
		client:   server.Client(),
		provider: &core.JevProviderLaunch{Provider: core.JevProviderSystemOne, Model: "fastino/GLiDE"},
	}
	byokProbs, err := byokClient.askGlideTurn(
		context.Background(),
		&core.TurnEvidence{Phase: core.TurnPhaseMessage},
		core.ContextHistory{Messages: messages},
		&core.ActivityFacts{},
		0,
	)
	if err != nil {
		t.Fatalf("askGlideTurn (BYOK): %v", err)
	}
	byokReq := <-captured
	parsedBYOK, err := jsonvalue.Parse(byokReq.body)
	if err != nil {
		t.Fatalf("parse BYOK body: %v", err)
	}
	byokStateVal, _ := parsedBYOK.(jsonvalue.Object).Get("state")
	if !reflect.DeepEqual(byokStateVal, parsedWire) {
		t.Fatalf("BYOK state differs from hosted wire state:\ngot:  %v\nwant: %v", byokStateVal, parsedWire)
	}
	byokQVal, _ := parsedBYOK.(jsonvalue.Object).Get("questions")
	byokQObj := byokQVal.(jsonvalue.Object)
	var gotQKeys []string
	for _, m := range byokQObj {
		gotQKeys = append(gotQKeys, m.Key)
	}
	wantQKeys := []string{"answer", "answer_operator_view", "answer_role", "user_intent_in_context", "importance"}
	if !reflect.DeepEqual(gotQKeys, wantQKeys) {
		t.Fatalf("BYOK question keys = %v, want %v", gotQKeys, wantQKeys)
	}
	if byokProbs.AnswerCutoff == nil || math.Abs(*byokProbs.AnswerCutoff-wantCut) > 1e-12 {
		t.Fatalf("BYOK AnswerCutoff = %v, want %.15f", byokProbs.AnswerCutoff, wantCut)
	}
}

func TestAskGlideLoggedMessageV2RecordsCompactedRequestAndAllFiveAxes(t *testing.T) {
	v2Answers := map[string]any{
		"answers": map[string]any{
			"answer":               map[string]any{"probabilities": map[string]float64{"yes": 0.45, "no": 0.55}},
			"answer_operator_view": map[string]any{"probabilities": map[string]float64{"pin_as_answer": 0.50, "skip_not_answer": 0.50}},
			"answer_role": map[string]any{"probabilities": map[string]float64{
				"direct_answer": 0.70, "implicit_review_or_check_result": 0, "partial_finding_or_correction": 0,
				"unsolicited_info_on_work_order": 0, "already_answered_recap_or_followup": 0.10,
				"plan_promise_or_unconfirmed_guess": 0, "sidestep_or_question_back_only": 0, "routine_action_or_progress": 0.20,
			}},
			"user_intent_in_context": map[string]any{"probabilities": map[string]float64{
				"explicit_question": 0.90, "implicit_info_review_or_check": 0, "task_plus_info_or_audit": 0, "pure_work_or_approval": 0.10,
			}},
			"importance": map[string]any{"probabilities": map[string]float64{
				"zero": 0, "one": 0.20, "two": 0.50, "three": 0.20, "four": 0.10, "five": 0,
			}},
		},
	}
	var attempts atomic.Int32
	acceptedCh := make(chan []byte, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":"body_too_large"}`))
			return
		}
		acceptedCh <- body
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(v2Answers); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	logDir := t.TempDir()
	log, err := core.DecisionLogOpen(logDir)
	if err != nil {
		t.Fatal(err)
	}
	longPrior := strings.Repeat("head ", 90) + strings.Repeat("mid ", 30) + strings.Repeat("tail ", 84)
	longMessage := strings.Repeat("finding detail ", 400)
	history := core.ContextHistory{Messages: []core.EvidenceMessage{
		{Role: "user", Text: "Why did CI fail?"},
		{Role: "assistant", Text: longPrior},
		{Role: "assistant", Text: "r1"},
		{Role: "assistant", Text: "r2"},
		{Role: "assistant", Text: "r3"},
		{Role: "assistant", Text: "r4"},
		{Role: "assistant", Text: "r5"},
		{Role: "assistant", Text: "r6"},
		{Role: "assistant", Text: longMessage},
	}}
	client := VerdictClient{endpoint: server.URL, client: server.Client(), log: &log}
	attempt, probs, err := client.askGlideLogged(
		context.Background(),
		"diag-session",
		1,
		&core.TurnEvidence{Phase: core.TurnPhaseMessage, Authorization: &history},
		&core.ActivityFacts{},
		0,
	)
	if attempt != nil {
		attempt.finish("applied", "rating_only")
	}
	log.Close()
	if err != nil {
		t.Fatalf("askGlideLogged: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2 (initial 413 + shrunk retry)", got)
	}
	acceptedBody := <-acceptedCh

	page, err := core.JevRead(logDir, "diag-session", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Decisions) != 1 {
		t.Fatalf("decisions = %d, want 1", len(page.Decisions))
	}
	id := page.Decisions[0].ID
	detail, err := core.JevRead(logDir, "diag-session", &id)
	if err != nil {
		t.Fatal(err)
	}
	tech, err := jsonvalue.Parse(detail.Decisions[0].Technical)
	if err != nil {
		t.Fatal(err)
	}
	loggedReq, ok := tech.(jsonvalue.Object).Get("request")
	if !ok {
		t.Fatal("missing logged request")
	}
	wantReq, err := jsonvalue.Parse(acceptedBody)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loggedReq, wantReq) {
		t.Fatalf("logged request does not match accepted shrunk compacted wire body:\ngot:  %v\nwant: %v", loggedReq, wantReq)
	}
	loggedProbs, ok := tech.(jsonvalue.Object).Get("probabilities")
	if !ok {
		t.Fatal("missing logged probabilities")
	}
	loggedProbsObj := loggedProbs.(jsonvalue.Object)
	for _, axis := range []string{"answer", "answer_operator_view", "answer_role", "user_intent_in_context", "importance", "answer_cutoff"} {
		if _, present := loggedProbsObj.Get(axis); !present {
			t.Fatalf("logged probabilities missing %s", axis)
		}
	}
	// Recomputing ParseMessageProbabilities from the decision log reproduces the exact cutoff and verdict.
	recomputed, err := core.ParseMessageProbabilities(jsonvalue.Object{{Key: "answers", Value: loggedProbsObj}}, loggedReq)
	if err != nil {
		t.Fatalf("recompute from decision log: %v", err)
	}
	if *recomputed.AnswerCutoff != *probs.AnswerCutoff {
		t.Fatalf("recomputed AnswerCutoff = %.15f, want %.15f", *recomputed.AnswerCutoff, *probs.AnswerCutoff)
	}
	if !reflect.DeepEqual(recomputed.Relevance(), probs.Relevance()) {
		t.Fatalf("recomputed Relevance() = %+v, want %+v", recomputed.Relevance(), probs.Relevance())
	}
}
