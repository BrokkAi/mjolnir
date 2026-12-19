// Port of mj-core/src/activity/eot_glide/types.rs.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

type Distribution[T any] struct {
	Probabilities T `json:"probabilities"`
}

type Probabilities struct {
	// Computed by the worker from the message request. Journal entries from
	// before adaptive scoring retain their original fixed cutoff.
	AnswerCutoff        *float64                           `json:"answer_cutoff,omitempty"`
	Answer              *Distribution[AnswerScores]        `json:"answer,omitempty"`
	AnswerOperatorView  *Distribution[AnswerOperatorView]  `json:"answer_operator_view,omitempty"`
	AnswerRole          *Distribution[AnswerRole]          `json:"answer_role,omitempty"`
	UserIntentInContext *Distribution[UserIntentInContext] `json:"user_intent_in_context,omitempty"`
	Importance          *Distribution[ImportanceScores]    `json:"importance,omitempty"`
	Attention           *Distribution[Attention]           `json:"attention,omitempty"`
	Input               Distribution[Input]                `json:"input"`
	Failure             Distribution[Failure]              `json:"failure"`
	Work                Distribution[Work]                 `json:"work"`
	Background          Distribution[Background]           `json:"background"`
	TurnState           Distribution[TurnState]            `json:"turn_state"`
	PermissionVeto      Distribution[PermissionVeto]       `json:"permission_veto"`
}

type AnswerScores struct {
	Yes float64 `json:"yes"`
	No  float64 `json:"no"`
}

type AnswerOperatorView struct {
	PinAsAnswer   float64 `json:"pin_as_answer"`
	SkipNotAnswer float64 `json:"skip_not_answer"`
}

type AnswerRole struct {
	DirectAnswer                   float64 `json:"direct_answer"`
	ImplicitReviewOrCheckResult    float64 `json:"implicit_review_or_check_result"`
	PartialFindingOrCorrection     float64 `json:"partial_finding_or_correction"`
	UnsolicitedInfoOnWorkOrder     float64 `json:"unsolicited_info_on_work_order"`
	AlreadyAnsweredRecapOrFollowup float64 `json:"already_answered_recap_or_followup"`
	PlanPromiseOrUnconfirmedGuess  float64 `json:"plan_promise_or_unconfirmed_guess"`
	SidestepOrQuestionBackOnly     float64 `json:"sidestep_or_question_back_only"`
	RoutineActionOrProgress        float64 `json:"routine_action_or_progress"`
}

type UserIntentInContext struct {
	ExplicitQuestion          float64 `json:"explicit_question"`
	ImplicitInfoReviewOrCheck float64 `json:"implicit_info_review_or_check"`
	TaskPlusInfoOrAudit       float64 `json:"task_plus_info_or_audit"`
	PureWorkOrApproval        float64 `json:"pure_work_or_approval"`
}

type ImportanceScores struct {
	Zero  float64 `json:"zero"`
	One   float64 `json:"one"`
	Two   float64 `json:"two"`
	Three float64 `json:"three"`
	Four  float64 `json:"four"`
	Five  float64 `json:"five"`
}

type Input struct {
	None             float64 `json:"none"`
	RedundantRequest float64 `json:"redundant_request"`
	Required         float64 `json:"required"`
	Unclear          float64 `json:"unclear"`
}

type Failure struct {
	None              float64 `json:"none"`
	TransientProvider float64 `json:"transient_provider"`
	Quota             float64 `json:"quota"`
	Other             float64 `json:"other"`
	Unclear           float64 `json:"unclear"`
}

type Work struct {
	Finished             float64 `json:"finished"`
	AuthorizedUnfinished float64 `json:"authorized_unfinished"`
	Waiting              float64 `json:"waiting"`
	Unclear              float64 `json:"unclear"`
}

type Background struct {
	Needed   float64 `json:"needed"`
	Unneeded float64 `json:"unneeded"`
	Unclear  float64 `json:"unclear"`
}

type TurnState struct {
	RecoverQuota  float64 `json:"recover_quota"`
	AwaitInput    float64 `json:"await_input"`
	RetryProvider float64 `json:"retry_provider"`
	Wait          float64 `json:"wait"`
	ContinueWork  float64 `json:"continue"`
	Finished      float64 `json:"finished"`
	Unclear       float64 `json:"unclear"`
}

type PermissionVeto struct {
	RedundantOnly    float64 `json:"redundant_only"`
	NotRedundantOnly float64 `json:"not_redundant_only"`
	NoRequest        float64 `json:"no_request"`
	Unknown          float64 `json:"unknown"`
}

type Attention struct {
	NeedsInput       float64 `json:"needs_input"`
	Important        float64 `json:"important"`
	RedundantRequest float64 `json:"redundant_request"`
	None             float64 `json:"none"`
	Unclear          float64 `json:"unclear"`
}

// deny_unknown_fields on every distribution.

func (v *Input) UnmarshalJSON(data []byte) error {
	type plain Input
	return agentDecodeStrict(data, (*plain)(v))
}

func (v *Failure) UnmarshalJSON(data []byte) error {
	type plain Failure
	return agentDecodeStrict(data, (*plain)(v))
}

func (v *Work) UnmarshalJSON(data []byte) error {
	type plain Work
	return agentDecodeStrict(data, (*plain)(v))
}

func (v *Background) UnmarshalJSON(data []byte) error {
	type plain Background
	return agentDecodeStrict(data, (*plain)(v))
}

func (v *TurnState) UnmarshalJSON(data []byte) error {
	type plain TurnState
	return agentDecodeStrict(data, (*plain)(v))
}

func (v *PermissionVeto) UnmarshalJSON(data []byte) error {
	type plain PermissionVeto
	return agentDecodeStrict(data, (*plain)(v))
}

func (v *Attention) UnmarshalJSON(data []byte) error {
	type plain Attention
	return agentDecodeStrict(data, (*plain)(v))
}

// optionalAxes are questions added after the frozen set. The hosted proxy and
// the workers upgrade independently, so a proxy that predates one of these
// omits its answer. That question then has no effect, instead of every
// verdict failing. An answer that is present must still be complete and
// valid.
var optionalAxes = []string{"attention"}

func (v *AnswerOperatorView) UnmarshalJSON(data []byte) error {
	type plain AnswerOperatorView
	return agentDecodeStrict(data, (*plain)(v))
}

func (v *AnswerRole) UnmarshalJSON(data []byte) error {
	type plain AnswerRole
	return agentDecodeStrict(data, (*plain)(v))
}

func (v *UserIntentInContext) UnmarshalJSON(data []byte) error {
	type plain UserIntentInContext
	return agentDecodeStrict(data, (*plain)(v))
}

// ProbabilitiesParse validates a GLiDE response's answers against the
// bundled questions and decodes them.
func ProbabilitiesParse(response any) (Probabilities, error) {
	data, err := validateGlideAnswers(response, Questions, optionalAxes)
	if err != nil {
		return Probabilities{}, err
	}
	var probabilities Probabilities
	if err := json.Unmarshal(data, &probabilities); err != nil {
		return Probabilities{}, err
	}
	return probabilities, nil
}

// ParseMessageProbabilities validates all five v2 message-relevance
// distributions against MessageQuestions, retains all five on Probabilities
// for decision logging, and folds them into AnswerCutoff computed from the
// redacted message request.
func ParseMessageProbabilities(response, request any) (Probabilities, error) {
	data, err := validateGlideAnswers(response, MessageQuestions, nil)
	if err != nil {
		return Probabilities{}, err
	}
	var p Probabilities
	if err := json.Unmarshal(data, &p); err != nil {
		return Probabilities{}, err
	}
	if p.Answer == nil || p.AnswerOperatorView == nil || p.AnswerRole == nil ||
		p.UserIntentInContext == nil || p.Importance == nil {
		return Probabilities{}, errors.New("missing GLiDE message distribution")
	}
	user, userOK := agentJSONString(request, "latest_user_message")
	message, messageOK := agentJSONString(request, "message")
	previous, _ := agentJSONGet(request, "previous_replies")
	replies, repliesOK := previous.([]any)
	if !userOK || !messageOK || !repliesOK {
		return Probabilities{}, errors.New("missing GLiDE message evidence")
	}
	cutoff := p.messageAnswerCutoff(user, message, len(replies))
	p.AnswerCutoff = &cutoff
	return p, nil
}

func validateGlideAnswers(response any, bundle string, optional []string) ([]byte, error) {
	answers, ok := agentJSONGet(response, "answers")
	if !ok {
		return nil, errors.New("missing GLiDE answers")
	}
	parsed, err := jsonvalue.Parse([]byte(bundle))
	if err != nil {
		return nil, err
	}
	questions, _ := agentJSONMembers(parsed)
	for _, question := range questions {
		axis := question.Key
		if _, present := agentJSONGet(answers, axis); slices.Contains(optional, axis) && !present {
			continue
		}
		distribution, _ := agentJSONPointer(answers, axis, "probabilities")
		scores, isObject := agentJSONMembers(distribution)
		if !isObject {
			return nil, errors.New("missing GLiDE distribution")
		}
		criteriaValue, _ := agentJSONGet(question.Value, "criteria")
		criteria, _ := agentJSONMembers(criteriaValue)
		valid := len(scores) == len(criteria)
		for _, criterion := range criteria {
			if !valid {
				break
			}
			score, present := agentJSONGet(distribution, criterion.Key)
			probability, isNumber := agentJSONFloat(score)
			valid = present && isNumber && !math.IsInf(probability, 0) && !math.IsNaN(probability) &&
				probability >= 0 && probability <= 1
		}
		if !valid {
			return nil, fmt.Errorf("invalid GLiDE distribution for %s", axis)
		}
		var sum float64
		for _, score := range scores {
			probability, _ := agentJSONFloat(score.Value)
			sum += probability
		}
		if math.Abs(sum-1.0) > 0.03 {
			return nil, fmt.Errorf("unnormalized GLiDE distribution for %s", axis)
		}
	}
	return jsonvalue.Marshal(answers)
}
