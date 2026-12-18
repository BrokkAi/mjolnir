// The classifier's question sets, and the two wire formats a provider of the
// user's own speaks: TypeSafe's System One and OpenAI's Decisions API.

package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// verdictRoute is one classifier question set: the hosted proxy's route,
// which adds the questions itself, and the same questions for a provider
// called directly.
type verdictRoute struct {
	turnReplyCount int
	path           string
	questions      func() (json.RawMessage, error)
	// answer names the one question whose distribution is the route's whole
	// answer, `{"probabilities": …}`; empty for `{"answers": …}`.
	answer string
}

func fixedQuestions(questions string) func() (json.RawMessage, error) {
	return func() (json.RawMessage, error) { return json.RawMessage(questions), nil }
}

var (
	handbackRoute    = verdictRoute{path: "/v1/handback-verdict", questions: fixedQuestions(core.HandbackQuestions), answer: "handback"}
	afkQuestionRoute = verdictRoute{path: "/v1/afk-question-glide", questions: fixedQuestions(core.AfkQuestions), answer: "same_question"}
)

func turnVerdictRoute(count int) verdictRoute {
	return verdictRoute{
		path:           "/v1/glide-turn-verdict",
		turnReplyCount: count,
		questions:      func() (json.RawMessage, error) { return core.TurnQuestions(count) },
	}
}

// questionLocatorRoute asks which of count replies holds the open request.
func questionLocatorRoute(count int) verdictRoute {
	return verdictRoute{
		path:      "/v1/question-locator-glide",
		questions: func() (json.RawMessage, error) { return core.QuestionLocatorQuestions(count), nil },
		answer:    "request_reply",
	}
}

// model names the model that answers, for the decision log.
func (c VerdictClient) model() string {
	if c.provider != nil {
		return c.provider.Model
	}
	return "fastino/GLiDE"
}

// outgoing is the URL and body that carry evidence for route.
func (c VerdictClient) outgoing(route verdictRoute, evidence []byte) (string, []byte, error) {
	if c.provider == nil {
		endpoint, err := c.hostedGlideURL(route.path)
		if err != nil {
			return "", nil, err
		}
		return endpoint.String(), evidence, nil
	}
	questions, err := route.questions()
	if err != nil {
		return "", nil, err
	}
	var body any
	switch c.provider.Provider {
	case core.JevProviderSystemOne:
		body = struct {
			Model     string          `json:"model"`
			State     json.RawMessage `json:"state"`
			Questions json.RawMessage `json:"questions"`
		}{c.provider.Model, evidence, questions}
	case core.JevProviderOpenAI:
		decisions, err := openAIDecisionQuestions(questions)
		if err != nil {
			return "", nil, err
		}
		// The evidence goes as JSON text: an `input_json` part has limits
		// of its own (256 KiB, 10,000 values) that a string does not.
		body = struct {
			Model     string `json:"model"`
			Input     string `json:"input"`
			Questions []any  `json:"questions"`
		}{c.provider.Model, string(evidence), decisions}
	case core.JevProviderHosted:
		return "", nil, errors.New("the hosted Jev provider has no direct wire format")
	default:
		return "", nil, fmt.Errorf("unknown Jev provider %q", c.provider.Provider)
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(body); err != nil {
		return "", nil, err
	}
	return c.endpoint, bytes.TrimRight(encoded.Bytes(), "\n"), nil
}

// openAIDecisionQuestions is a System One question map as the Decisions
// API's question list: each name, in order, with its choices.
func openAIDecisionQuestions(questions json.RawMessage) ([]any, error) {
	parsed, err := jsonvalue.Parse(questions)
	if err != nil {
		return nil, err
	}
	members, ok := parsed.(jsonvalue.Object)
	if !ok {
		return nil, errors.New("classifier questions are not an object")
	}
	decisions := make([]any, 0, len(members))
	for _, member := range members {
		question, ok := member.Value.(jsonvalue.Object)
		if !ok {
			return nil, fmt.Errorf("classifier question %s is not an object", member.Key)
		}
		if kind, _ := question.Get("type"); kind != "choice" {
			return nil, fmt.Errorf("classifier question %s is not a choice", member.Key)
		}
		criteriaValue, _ := question.Get("criteria")
		criteria, ok := criteriaValue.(jsonvalue.Object)
		if !ok {
			return nil, fmt.Errorf("classifier question %s has no criteria", member.Key)
		}
		choices := make([]any, 0, len(criteria))
		for _, criterion := range criteria {
			description, err := decisionText(criterion.Value)
			if err != nil {
				return nil, err
			}
			choices = append(choices, jsonvalue.Object{{Key: "value", Value: criterion.Key}, {Key: "description", Value: description}})
		}
		instructionsValue, _ := question.Get("instructions")
		instructions, err := decisionText(instructionsValue)
		if err != nil {
			return nil, err
		}
		decisions = append(decisions, jsonvalue.Object{
			{Key: "type", Value: "choice"},
			{Key: "name", Value: member.Key},
			{Key: "instructions", Value: instructions},
			{Key: "choices", Value: choices},
		})
	}
	return decisions, nil
}

// decisionText is a System One instruction or criterion as the plain text
// the Decisions API takes: a string as it is, structured guidance as JSON.
func decisionText(value any) (string, error) {
	if text, ok := value.(string); ok {
		return text, nil
	}
	encoded, err := jsonvalue.Marshal(value)
	return string(encoded), err
}

// providerAnswer reads a provider's response and gives it back in the
// hosted proxy's shape. A refusal keeps its status and headers, with the
// provider's key scrubbed from the body, which reaches the logs.
func (c VerdictClient) providerAnswer(route verdictRoute, response *http.Response) (*http.Response, error) {
	payload, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("read %s answer: %w", c.provider.Provider, err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if key := c.provider.APIKey; key != "" {
			payload = bytes.ReplaceAll(payload, []byte(key), []byte("[redacted]"))
		}
	} else {
		answers, err := providerAnswers(c.provider.Provider, payload)
		if err != nil {
			return nil, fmt.Errorf("decode %s answer: %w", c.provider.Provider, err)
		}
		var proxied jsonvalue.Object
		if route.answer == "" {
			proxied = jsonvalue.Object{{Key: "answers", Value: answers}}
		} else {
			distribution, _ := acpFeaturesPointer(answers, route.answer, "probabilities")
			if distribution == nil {
				return nil, fmt.Errorf("decode %s answer: no distribution for %s", c.provider.Provider, route.answer)
			}
			proxied = jsonvalue.Object{{Key: "probabilities", Value: distribution}}
		}
		if payload, err = jsonvalue.Marshal(proxied); err != nil {
			return nil, err
		}
	}
	response.Body = io.NopCloser(bytes.NewReader(payload))
	response.ContentLength = int64(len(payload))
	return response, nil
}

// providerAnswers is a provider's answers as System One's map from question
// name to answer.
func providerAnswers(provider core.JevProvider, payload []byte) (jsonvalue.Object, error) {
	parsed, err := jsonvalue.Parse(payload)
	if err != nil {
		return nil, err
	}
	switch provider {
	case core.JevProviderSystemOne:
		answers, _ := acpFeaturesGet(parsed, "answers")
		if answers == nil {
			// Cloudflare's REST API wraps every model's output in `result`
			// (https://developers.cloudflare.com/workers-ai/get-started/rest-api/).
			answers, _ = acpFeaturesPointer(parsed, "result", "answers")
		}
		members, ok := answers.(jsonvalue.Object)
		if !ok {
			return nil, errors.New("no answers")
		}
		return members, nil
	case core.JevProviderOpenAI:
		list, _ := acpFeaturesGet(parsed, "answers")
		items, ok := list.([]any)
		if !ok {
			return nil, errors.New("no answers")
		}
		answers := make(jsonvalue.Object, 0, len(items))
		for _, item := range items {
			name, _ := acpFeaturesGet(item, "name")
			label, ok := name.(string)
			if !ok {
				return nil, errors.New("an answer has no question name")
			}
			if kind, _ := acpFeaturesGet(item, "type"); kind == "refusal" {
				return nil, fmt.Errorf("the model refused to answer %s", label)
			}
			scores, _ := acpFeaturesGet(item, "probabilities")
			entries, ok := scores.([]any)
			if !ok {
				return nil, fmt.Errorf("no probabilities for %s", label)
			}
			probabilities := make(jsonvalue.Object, 0, len(entries))
			for _, entry := range entries {
				value, _ := acpFeaturesGet(entry, "value")
				choice, ok := value.(string)
				if !ok {
					return nil, fmt.Errorf("a choice of %s is not a string", label)
				}
				probability, _ := acpFeaturesGet(entry, "probability")
				probabilities = append(probabilities, jsonvalue.Member{Key: choice, Value: probability})
			}
			choice, _ := acpFeaturesGet(item, "choice")
			confidence, _ := acpFeaturesGet(item, "confidence")
			answers = append(answers, jsonvalue.Member{Key: label, Value: jsonvalue.Object{
				{Key: "type", Value: "choice"},
				{Key: "choice", Value: choice},
				{Key: "confidence", Value: confidence},
				{Key: "probabilities", Value: probabilities},
			}})
		}
		return answers, nil
	case core.JevProviderHosted:
	}
	return nil, fmt.Errorf("unknown Jev provider %q", provider)
}
