// Port of mj-core/src/activity/eot_glide.rs.

// Frozen GLiDE completed-turn decision rule (2026-11-12 fresh evaluation).

package core

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// Questions is the frozen GLiDE turn question set.
//
//go:embed data/activity/eot_glide_questions.json
var Questions string

// FROZEN/rule.json, glide-eot-research-20261112-v4, fresh development fit,
// except the input cut, the demote ceiling and the attention question below.

// RequiredInput is the needs-input cut. The user's rules (2026-11-12): a 3%
// false-alert budget, and a redundant permission ask counts as needing the
// user (automatic continuation was removed, #1532). Fitted on the input
// study's tuning sessions for 2% false ? without agent-driven sessions
// (/mnt/optane/tmp/eot-input-study-v2-20261112). With the demote rule: needs
// input shown ? 92.1% (cross-fit 90.7%, held-out 96.9%), false ? 1.9%. It
// sits one float above a negative scoring 0.15844652713727192.
const RequiredInput = 0.15844652713727195

// DemoteRequiredCeiling: below this needs-input probability, a reply that is
// Important shows ! (and clears on viewing) instead of ?. At the cut above it
// moves 27 of 37 advice turns off a sticky ? and 8 of 414 real questions to
// !; .5 and .6 are indistinguishable on held-out sessions, and above .6 real
// questions demote.
const DemoteRequiredCeiling = 0.5

// ImportantAttention is the Important cut, fitted on the input study's
// corrected mask for about 3% false importants: 93.2% important recall,
// 2.98% false importants; session cross-fit 93.4% / 3.3%
// (/mnt/optane/tmp/important-calibration-20261112). A live check confirmed
// that adding the attention question changes no choices on the other
// questions.
const ImportantAttention = 0.488819272011068
const FailureFloor = 0.90
const FinishedCategorical = 0.9162209700222781
const WaitingWorkWinner = 0.40
const SafeInputNone = 0.85
const BackgroundFloor = 0.90

// Action applies the frozen rule to validated provider answers (a decoded
// JSON value). Missing probabilities abstain; callers must validate
// distributions at the provider boundary.
func Action(answers any) AssessmentAction {
	p := func(axis, name string) float64 {
		value, _ := agentJSONPointer(answers, axis, "probabilities", name)
		number, _ := agentJSONFloat(value)
		return number
	}
	if p("failure", "quota") >= FailureFloor {
		return AssessmentActionRecoverQuota
	}
	required := p("input", "required")
	// A reply that delivers requested advice with only a weak question signal
	// is Important (cleared on viewing), not needs input (cleared only by an
	// answer). A missing attention answer reads as 0 and never demotes.
	demoted := required < DemoteRequiredCeiling && p("attention", "important") >= ImportantAttention
	if required >= RequiredInput && !demoted {
		return AssessmentActionAwaitInput
	}
	if p("failure", "transient_provider") >= FailureFloor {
		return AssessmentActionRetryProvider
	}
	if p("failure", "other") >= FailureFloor {
		return AssessmentActionAwaitInput
	}
	safe := p("failure", "none") >= FailureFloor
	// The frozen rule once chose Continue here. Automatic continuation was
	// removed (#1532) and the branch with it: whenever its condition held,
	// `turn_state.continue` >= .90 left `finished` below FinishedCategorical
	// and `work.authorized_unfinished` >= .90 left `waiting` below
	// WaitingWorkWinner, so the rule already fell through to Uncertain.
	if safe && p("input", "none") >= SafeInputNone {
		if p("turn_state", "finished") >= FinishedCategorical {
			return AssessmentActionFinished
		}
		waiting := p("work", "waiting")
		if waiting >= WaitingWorkWinner &&
			waiting >= p("work", "authorized_unfinished") &&
			waiting >= p("work", "finished") &&
			waiting >= p("work", "unclear") {
			return AssessmentActionWait
		}
	}
	return AssessmentActionUncertain
}

// agentJSONFloat is serde_json's Value::as_f64: any JSON number, as a
// float64.
func agentJSONFloat(value any) (float64, bool) {
	switch value := value.(type) {
	case float64:
		return value, true
	case int64:
		return float64(value), true
	case uint64:
		return float64(value), true
	case int:
		return float64(value), true
	case json.Number:
		number, err := value.Float64()
		return number, err == nil
	}
	return 0, false
}

// BackgroundNeeded reads the background judgment out of validated provider
// answers; false when the session holds no background work.
func BackgroundNeeded(answers any, hasBackground bool) *bool {
	if !hasBackground {
		return nil
	}
	p := func(name string) float64 {
		value, _ := agentJSONPointer(answers, "background", "probabilities", name)
		number, _ := agentJSONFloat(value)
		return number
	}
	verdict := func(needed bool) *bool { return &needed }
	if p("needed") >= BackgroundFloor {
		return verdict(true)
	}
	if p("unneeded") >= BackgroundFloor {
		return verdict(false)
	}
	return nil
}

// MessageQuestions are shared with the hosted v2 message classifier
// (/v2/message-relevance). data/activity/message_relevance.json remains on
// disk for the hosted proxy's legacy /v1/message-relevance route.
//
//go:embed data/activity/message_relevance_v2.json
var MessageQuestions string

const fixedAnswerCutoff = 0.85

const (
	messageReplyMaxRunes  = 900
	messageReplyHeadRunes = 450
	messageReplyTailRunes = 420
)

func clipMessageReply(s string) string {
	if utf8.RuneCountInString(s) <= messageReplyMaxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:messageReplyHeadRunes]) + " ... " + string(runes[len(runes)-messageReplyTailRunes:])
}

// CompactMessageState trims raw previous_replies once and places
// latest_user_message immediately adjacent to message, matching the frozen
// GLiDE v2 evaluation wire format. Callers must pass uncompacted replies;
// assistant text is never inspected for synthetic markers. The wire key stays
// "message" even though the frozen v2 prompt prose refers to current_message:
// all 19,900 calibration and confirmation runs used that exact pair, so
// renaming either side invalidates the frozen calibration (#2198 tracks
// aligning them on the next model revision).
func CompactMessageState(request any) (jsonvalue.Object, error) {
	user, userOK := agentJSONString(request, "latest_user_message")
	message, messageOK := agentJSONString(request, "message")
	previous, _ := agentJSONGet(request, "previous_replies")
	replies, repliesOK := previous.([]any)
	if !userOK || !messageOK || !repliesOK {
		return nil, errors.New("missing GLiDE message evidence")
	}
	raw := make([]string, len(replies))
	for i, item := range replies {
		text, ok := item.(string)
		if !ok {
			return nil, errors.New("invalid GLiDE previous_replies entry")
		}
		raw[i] = text
	}
	var kept []string
	if len(raw) > 5 {
		kept = make([]string, 0, 6)
		kept = append(kept, raw[:2]...)
		kept = append(kept, fmt.Sprintf("[%d earlier replies omitted]", len(raw)-5))
		kept = append(kept, raw[len(raw)-3:]...)
	} else {
		kept = raw
	}
	compacted := make([]any, len(kept))
	for i, text := range kept {
		compacted[i] = clipMessageReply(text)
	}
	return jsonvalue.Object{
		{Key: "previous_replies", Value: compacted},
		{Key: "latest_user_message", Value: user},
		{Key: "message", Value: message},
	}, nil
}

// Frozen GLiDE v2 message-relevance calibration (GLIDE_V2_B5Q_PROD,
// 2026-12-18). The 10-feature L2 logistic score folds its out-of-fold
// threshold (-2.106488774442306) into the intercept and is inverted into an
// exact equivalent AnswerCutoff so Relevance() and older daemons replaying
// journals evaluate p(answer=yes) >= cutoff identically. A 0.30 floor prevents
// the calibration from promoting replies GLiDE rates strongly negative on
// post-question follow-ups (user decision 2026-12-19, latch_floor_030). Count
// Unicode code points in the redacted request used for classification.
const (
	messageV2PrevCap          = 5
	messageV2Intercept        = 1.3552105707400153
	messageV2WAnswerYes       = 2.2618797447645806
	messageV2WOperatorPin     = -0.006935373816028184
	messageV2WRolePos         = 0.13793575861181304
	messageV2WRoleFresh       = 0.610326358923397
	messageV2WIntentPos       = 2.459852070510012
	messageV2WImpGe3          = -0.3970413681245571
	messageV2WLogUser         = 0.22524992599035093
	messageV2WLogMessage      = 0.7879224630361052
	messageV2WLogPrev         = -1.2598251365784063
	messageV2WHasQ            = 0.2283572355005683
	messageV2AnswerFloor      = 1e-6
	messageV2CutoffFloor      = 0.30
	messageAnswerClosedCutoff = 1.01
)

func (p *Probabilities) rawMessageAnswerCutoff(user, message string, previous int) float64 {
	opPin := p.AnswerOperatorView.Probabilities.PinAsAnswer
	role := p.AnswerRole.Probabilities
	rolePos := role.DirectAnswer + role.ImplicitReviewOrCheckResult + role.PartialFindingOrCorrection
	roleNotStale := 1.0 - role.AlreadyAnsweredRecapOrFollowup
	intent := p.UserIntentInContext.Probabilities
	intentPos := intent.ExplicitQuestion + intent.ImplicitInfoReviewOrCheck + intent.TaskPlusInfoOrAudit
	imp := p.Importance.Probabilities
	impGe3 := imp.Three + imp.Four + imp.Five

	rest := messageV2Intercept +
		float64(messageV2WOperatorPin*math.Log(max(1e-6, opPin))) +
		float64(messageV2WRolePos*math.Log(max(0.01, rolePos))) +
		float64(messageV2WRoleFresh*math.Log(max(0.05, roleNotStale))) +
		float64(messageV2WIntentPos*math.Log(max(0.05, intentPos))) +
		float64(messageV2WImpGe3*math.Log(max(0.05, impGe3))) +
		float64(messageV2WLogUser*math.Log1p(float64(utf8.RuneCountInString(user)))) +
		float64(messageV2WLogMessage*math.Log1p(float64(utf8.RuneCountInString(message)))) +
		float64(messageV2WLogPrev*math.Log1p(float64(max(0, min(messageV2PrevCap, previous)))))
	if strings.Contains(user, "?") {
		rest += messageV2WHasQ
	}
	logFloor := math.Log(messageV2AnswerFloor)
	logCut := -rest / messageV2WAnswerYes
	switch {
	case logCut > 0:
		return messageAnswerClosedCutoff
	case logCut <= logFloor:
		if float64(messageV2WAnswerYes*logFloor)+rest >= 0 {
			return 0.0
		}
		return math.Nextafter(messageV2AnswerFloor, 1.0)
	default:
		return math.Exp(logCut)
	}
}

func (p *Probabilities) messageAnswerCutoff(user, message string, previous int) float64 {
	return max(p.rawMessageAnswerCutoff(user, message, previous), messageV2CutoffFloor)
}

// Relevance reads the two validated message distributions.
func (p *Probabilities) Relevance() *TurnRelevance {
	if p.Answer == nil || p.Importance == nil {
		return nil
	}
	v := p.Importance.Probabilities
	cutoff := fixedAnswerCutoff
	if p.AnswerCutoff != nil {
		cutoff = *p.AnswerCutoff
	}
	result := &TurnRelevance{Answer: p.Answer.Probabilities.Yes >= cutoff}

	// Use the highest level with at least 40% probability of reaching
	// it. On the turn-relevance development set this recovered three
	// more substantial results than the mode with no extra false alerts.
	scores := [...]float64{v.Zero, v.One, v.Two, v.Three, v.Four, v.Five}
	var cumulative float64
	for i := len(scores) - 1; i > 0; i-- {
		cumulative += scores[i]
		if cumulative >= 0.4 {
			result.Importance = i
			break
		}
	}
	return result
}
