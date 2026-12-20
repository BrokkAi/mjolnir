// Port of the tests in mj-core/src/activity/eot_glide.rs.

package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

func eotGlideFreshSample(t *testing.T) []any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "activity_eot_glide", "eot_glide_fresh_sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	cases, err := jsonvalue.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return cases.([]any)
}

func TestFrozenFreshTestProbabilitiesMatchResearch(t *testing.T) {
	for _, item := range eotGlideFreshSample(t) {
		testCase := item.(jsonvalue.Object)
		expectedValue, _ := testCase.Get("expected")
		expected, _ := expectedValue.(string)
		answers, _ := testCase.Get("answers")
		index, _ := testCase.Get("index")
		if got := Action(answers); got != AssessmentAction(expected) {
			t.Fatalf("%v: action = %q, want %q", index, got, expected)
		}
		hasBackgroundValue, _ := testCase.Get("has_background")
		hasBackground := hasBackgroundValue.(bool)
		wantValue, _ := testCase.Get("background_needed")
		var want *bool
		if wantValue != nil {
			needed := wantValue.(bool)
			want = &needed
		}
		if got := BackgroundNeeded(answers, hasBackground); !reflect.DeepEqual(got, want) {
			t.Fatalf("%v: background needed = %v, want %v", index, got, want)
		}
	}
}

func TestWeakQuestionsOnRequestedAdviceDemoteOnlyWithAnAttentionAnswer(t *testing.T) {
	// E0028 is a recorded needs-input turn; move its question signal between
	// the cut and the demote ceiling.
	var answers map[string]any
	for _, item := range eotGlideFreshSample(t) {
		testCase := item.(jsonvalue.Object)
		if index, _ := testCase.Get("index"); index == "E0028" {
			value, _ := testCase.Get("answers")
			encoded, err := jsonvalue.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(encoded, &answers); err != nil {
				t.Fatal(err)
			}
		}
	}
	if answers == nil {
		t.Fatal("E0028 is missing")
	}
	setRequired := func(value float64) {
		answers["input"].(map[string]any)["probabilities"].(map[string]any)["required"] = value
	}
	setRequired(0.3)
	// A proxy that predates the attention question must not demote.
	if got := Action(answers); got != AssessmentActionAwaitInput {
		t.Fatalf("action = %q", got)
	}
	answers["attention"] = map[string]any{"probabilities": map[string]any{
		"needs_input": 0.1, "important": 0.8, "redundant_request": 0.0,
		"none": 0.1, "unclear": 0.0,
	}}
	if got := Action(answers); got == AssessmentActionAwaitInput {
		t.Fatalf("action = %q", got)
	}
	setRequired(0.6)
	if got := Action(answers); got != AssessmentActionAwaitInput {
		t.Fatalf("action = %q", got)
	}
}

func makeMessageV2Response(ansYes, opPin, roleDirect, roleImplicit, rolePartial, roleStale, intentExplicit, intentImplicit, intentTask float64, imp [6]float64) any {
	roleRest := max(0.0, 1.0-(roleDirect+roleImplicit+rolePartial+roleStale))
	intentRest := max(0.0, 1.0-(intentExplicit+intentImplicit+intentTask))
	return jsonvalue.Object{
		{Key: "answers", Value: jsonvalue.Object{
			{Key: "answer", Value: jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
				{Key: "yes", Value: ansYes}, {Key: "no", Value: 1.0 - ansYes},
			}}}},
			{Key: "answer_operator_view", Value: jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
				{Key: "pin_as_answer", Value: opPin}, {Key: "skip_not_answer", Value: 1.0 - opPin},
			}}}},
			{Key: "answer_role", Value: jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
				{Key: "direct_answer", Value: roleDirect},
				{Key: "implicit_review_or_check_result", Value: roleImplicit},
				{Key: "partial_finding_or_correction", Value: rolePartial},
				{Key: "unsolicited_info_on_work_order", Value: 0.0},
				{Key: "already_answered_recap_or_followup", Value: roleStale},
				{Key: "plan_promise_or_unconfirmed_guess", Value: 0.0},
				{Key: "sidestep_or_question_back_only", Value: 0.0},
				{Key: "routine_action_or_progress", Value: roleRest},
			}}}},
			{Key: "user_intent_in_context", Value: jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
				{Key: "explicit_question", Value: intentExplicit},
				{Key: "implicit_info_review_or_check", Value: intentImplicit},
				{Key: "task_plus_info_or_audit", Value: intentTask},
				{Key: "pure_work_or_approval", Value: intentRest},
			}}}},
			{Key: "importance", Value: jsonvalue.Object{{Key: "probabilities", Value: jsonvalue.Object{
				{Key: "zero", Value: imp[0]},
				{Key: "one", Value: imp[1]},
				{Key: "two", Value: imp[2]},
				{Key: "three", Value: imp[3]},
				{Key: "four", Value: imp[4]},
				{Key: "five", Value: imp[5]},
			}}}},
		}},
	}
}

func TestMessageQuestionsV2MatchesFrozenSHA256AndOrder(t *testing.T) {
	// Pin exact raw file bytes and canonical parsed object against the frozen
	// GLIDE_V2_B5Q_PROD artifact (2026-12-18).
	rawSum := sha256.Sum256([]byte(MessageQuestions))
	const wantRawSHA = "e89edc5c2196ac08587ecee8e11b373999c70946ceafb54d119e9bd38153d43a"
	if got := hex.EncodeToString(rawSum[:]); got != wantRawSHA {
		t.Fatalf("raw sha256 = %s, want %s", got, wantRawSHA)
	}
	parsed, err := jsonvalue.Parse([]byte(MessageQuestions))
	if err != nil {
		t.Fatal(err)
	}
	members, ok := parsed.(jsonvalue.Object)
	if !ok {
		t.Fatalf("expected JSON object, got %T", parsed)
	}
	var gotKeys []string
	for _, m := range members {
		gotKeys = append(gotKeys, m.Key)
	}
	wantKeys := []string{"answer", "answer_operator_view", "answer_role", "user_intent_in_context", "importance"}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("question key order = %v, want %v", gotKeys, wantKeys)
	}
}

func TestMessageProbabilitiesV2MatchesFrozenCalibration(t *testing.T) {
	cases := []struct {
		name       string
		user       string
		msg        string
		nPrev      int
		ansYes     float64
		opPin      float64
		rolePos    float64
		stale      float64
		intent     float64
		imp        [6]float64
		wantRawCut float64
		wantCut    float64
		wantAns    bool
		wantImp    int
	}{
		{
			name: "clear_pos_q", user: "Why did CI fail?", msg: "A stale lock file blocked the runner.",
			nPrev: 0, ansYes: 0.90, opPin: 0.90, rolePos: 0.85, stale: 0.02, intent: 0.95,
			imp:        [6]float64{0.0, 0.10, 0.49, 0.24, 0.12, 0.05},
			wantRawCut: 0.096801654670959, wantCut: 0.30, wantAns: true, wantImp: 3,
		},
		{
			name: "clear_pos_q_below_floor", user: "Why did CI fail?", msg: "A stale lock file blocked the runner.",
			nPrev: 0, ansYes: 0.25, opPin: 0.90, rolePos: 0.85, stale: 0.02, intent: 0.95,
			imp:        [6]float64{0.0, 0.10, 0.49, 0.24, 0.12, 0.05},
			wantRawCut: 0.096801654670959, wantCut: 0.30, wantAns: false, wantImp: 3,
		},
		{
			name: "work_order_neg", user: "Fix the flaky test and push.", msg: "Updated the test fixture and pushed.",
			nPrev: 0, ansYes: 0.25, opPin: 0.10, rolePos: 0.05, stale: 0.05, intent: 0.02,
			imp:        [6]float64{0.0, 0.45, 0.40, 0.10, 0.05, 0.0},
			wantRawCut: 1.01, wantCut: 1.01, wantAns: false, wantImp: 2,
		},
		{
			name: "late_turn_5", user: "Why did CI fail?", msg: "Found the root cause in the lock timeout.",
			nPrev: 5, ansYes: 0.60, opPin: 0.50, rolePos: 0.70, stale: 0.10, intent: 0.90,
			imp:        [6]float64{0.0, 0.20, 0.50, 0.20, 0.10, 0.0},
			wantRawCut: 0.263159326176521, wantCut: 0.30, wantAns: true, wantImp: 2,
		},
		{
			name: "late_turn_12_capped", user: "Why did CI fail?", msg: "Found the root cause in the lock timeout.",
			nPrev: 12, ansYes: 0.60, opPin: 0.50, rolePos: 0.70, stale: 0.10, intent: 0.90,
			imp:        [6]float64{0.0, 0.20, 0.50, 0.20, 0.10, 0.0},
			wantRawCut: 0.263159326176521, wantCut: 0.30, wantAns: true, wantImp: 2,
		},
		{
			name: "above_floor_cutoff_preserved", user: "Why did CI fail?", msg: "Done.",
			nPrev: 5, ansYes: 0.60, opPin: 0.50, rolePos: 0.70, stale: 0.10, intent: 0.90,
			imp:        [6]float64{0.0, 0.20, 0.50, 0.20, 0.10, 0.0},
			wantRawCut: 0.518331279468884, wantCut: 0.518331279468884, wantAns: true, wantImp: 2,
		},
		{
			name: "always_false_gt1", user: "Push it.", msg: "ok",
			nPrev: 5, ansYes: 1.0, opPin: 0.0, rolePos: 0.0, stale: 0.99, intent: 0.0,
			imp:        [6]float64{0.0, 0.01, 0.0, 0.50, 0.49, 0.0},
			wantRawCut: 1.01, wantCut: 1.01, wantAns: false, wantImp: 4,
		},
		{
			name: "unicode_runes", user: "Почему упал тест? 🚀", msg: "Старый lock-файл 锁.",
			nPrev: 1, ansYes: 0.35, opPin: 0.40, rolePos: 0.60, stale: 0.05, intent: 0.85,
			imp:        [6]float64{0.0, 0.30, 0.50, 0.15, 0.05, 0.0},
			wantRawCut: 0.179152256111453, wantCut: 0.30, wantAns: true, wantImp: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prevs := make([]any, tc.nPrev)
			for i := range prevs {
				prevs[i] = "prior update"
			}
			req := jsonvalue.Object{
				{Key: "latest_user_message", Value: tc.user},
				{Key: "previous_replies", Value: prevs},
				{Key: "message", Value: tc.msg},
			}
			resp := makeMessageV2Response(tc.ansYes, tc.opPin, tc.rolePos, 0.0, 0.0, tc.stale, tc.intent, 0.0, 0.0, tc.imp)
			probs, err := ParseMessageProbabilities(resp, req)
			if err != nil {
				t.Fatalf("ParseMessageProbabilities: %v", err)
			}
			if probs.AnswerCutoff == nil {
				t.Fatal("AnswerCutoff is nil")
			}
			if probs.AnswerOperatorView == nil || probs.AnswerRole == nil || probs.UserIntentInContext == nil {
				t.Fatal("expected all five v2 distributions retained on Probabilities")
			}
			if rawCut := probs.rawMessageAnswerCutoff(tc.user, tc.msg, tc.nPrev); math.Abs(rawCut-tc.wantRawCut) > 1e-12 {
				t.Fatalf("rawMessageAnswerCutoff = %.15f, want %.15f", rawCut, tc.wantRawCut)
			}
			if math.Abs(*probs.AnswerCutoff-tc.wantCut) > 1e-12 {
				t.Fatalf("AnswerCutoff = %.15f, want %.15f", *probs.AnswerCutoff, tc.wantCut)
			}
			// Compacting the request must yield bit-for-bit identical AnswerCutoff.
			compacted, err := CompactMessageState(req)
			if err != nil {
				t.Fatalf("CompactMessageState: %v", err)
			}
			probsComp, err := ParseMessageProbabilities(resp, compacted)
			if err != nil {
				t.Fatalf("ParseMessageProbabilities(compacted): %v", err)
			}
			if *probsComp.AnswerCutoff != *probs.AnswerCutoff {
				t.Fatalf("compacted AnswerCutoff = %.15f, want %.15f", *probsComp.AnswerCutoff, *probs.AnswerCutoff)
			}
			// Older daemon schema lacking the three v2 auxiliary axes still replays Answer, Importance, AnswerCutoff.
			rawJSON, err := json.Marshal(probs)
			if err != nil {
				t.Fatal(err)
			}
			var legacy struct {
				AnswerCutoff *float64                        `json:"answer_cutoff,omitempty"`
				Answer       *Distribution[AnswerScores]     `json:"answer,omitempty"`
				Importance   *Distribution[ImportanceScores] `json:"importance,omitempty"`
			}
			if err := json.Unmarshal(rawJSON, &legacy); err != nil {
				t.Fatalf("legacy replay decode: %v", err)
			}
			legacyProbs := Probabilities{AnswerCutoff: legacy.AnswerCutoff, Answer: legacy.Answer, Importance: legacy.Importance}
			if !reflect.DeepEqual(legacyProbs.Relevance(), probs.Relevance()) {
				t.Fatalf("legacy replay Relevance() = %+v, want %+v", legacyProbs.Relevance(), probs.Relevance())
			}
			rel := probs.Relevance()
			if rel == nil || rel.Answer != tc.wantAns || rel.Importance != tc.wantImp {
				t.Fatalf("Relevance() = %+v, want {Answer:%v Importance:%d}", rel, tc.wantAns, tc.wantImp)
			}
		})
	}
}

func TestCompactMessageStateOrderClippingAndLiteralMarkerText(t *testing.T) {
	longReply := strings.Repeat("🚀", 450) + strings.Repeat("middle", 40) + strings.Repeat("锁", 420)
	prevs := make([]any, 10)
	for i := range prevs {
		prevs[i] = "reply-" + string(rune('0'+i))
	}
	prevs[0] = longReply
	req := jsonvalue.Object{
		{Key: "latest_user_message", Value: "Why did it fail?"},
		{Key: "previous_replies", Value: prevs},
		{Key: "message", Value: "Stale lock."},
	}
	compacted, err := CompactMessageState(req)
	if err != nil {
		t.Fatal(err)
	}
	gotKeys := []string{compacted[0].Key, compacted[1].Key, compacted[2].Key}
	wantKeys := []string{"previous_replies", "latest_user_message", "message"}
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("wire key order = %v, want %v", gotKeys, wantKeys)
	}
	gotPrevs := compacted[0].Value.([]any)
	if len(gotPrevs) != 6 {
		t.Fatalf("len(previous_replies) = %d, want 6", len(gotPrevs))
	}
	wantClipped := strings.Repeat("🚀", 450) + " ... " + strings.Repeat("锁", 420)
	if gotPrevs[0].(string) != wantClipped {
		t.Fatalf("clipped reply rune len = %d, want %d", utf8.RuneCountInString(gotPrevs[0].(string)), utf8.RuneCountInString(wantClipped))
	}
	if gotPrevs[1] != "reply-1" || gotPrevs[2] != "[5 earlier replies omitted]" ||
		gotPrevs[3] != "reply-7" || gotPrevs[4] != "reply-8" || gotPrevs[5] != "reply-9" {
		t.Fatalf("compacted replies = %v", gotPrevs)
	}
	// A genuine six-reply exchange whose third reply looks like an omission marker
	// must still be compacted unconditionally (replacing the third reply with
	// "[1 earlier replies omitted]").
	sixWithLiteralMarker := jsonvalue.Object{
		{Key: "latest_user_message", Value: "Why did it fail?"},
		{Key: "previous_replies", Value: []any{"r0", "r1", "[5 earlier replies omitted]", "r3", "r4", "r5"}},
		{Key: "message", Value: "Stale lock."},
	}
	compactedSix, err := CompactMessageState(sixWithLiteralMarker)
	if err != nil {
		t.Fatal(err)
	}
	wantSix := []any{"r0", "r1", "[1 earlier replies omitted]", "r3", "r4", "r5"}
	if !reflect.DeepEqual(compactedSix[0].Value, wantSix) {
		t.Fatalf("six-reply literal marker = %v, want %v", compactedSix[0].Value, wantSix)
	}
}
