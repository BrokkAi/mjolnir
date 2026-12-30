// Port of mj-worker/src/acp/verdict_client.rs.

// Optional hosted GLiDE classification. Failures leave activity alone.

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// nextRequest numbers classifier requests, from 1 (Rust NEXT_REQUEST).
var nextRequest atomic.Uint64

// onceCell is a set-once value (Rust `OnceLock`).
type onceCell[T any] struct {
	mu    sync.Mutex
	value *T
}

// Set stores the value; false when it was already set.
func (c *onceCell[T]) Set(value T) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.value != nil {
		return false
	}
	c.value = &value
	return true
}

// Get is the value, when set.
func (c *onceCell[T]) Get() (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.value == nil {
		var zero T
		return zero, false
	}
	return *c.value, true
}

// fastinoKey is the Fastino key the worker entry point sets once; hosted
// Jev requests from the default source carry it.
var fastinoKey onceCell[string]

// jevProvider is the user's own provider, which the worker entry point sets
// once; the default source then asks it instead of the hosted proxy.
var jevProvider onceCell[core.JevProviderLaunch]

// verdictResponseBound is the hosted proxy's response bound, 64 KiB.
const verdictResponseBound = 64 * 1024

func isGlideSizeRefusal(status int, body []byte) bool {
	// 413 is the status for a body too large, whatever the body says: the
	// hosted proxy's `body_too_large`, or a provider or the server in front
	// of it called directly.
	if status == http.StatusRequestEntityTooLarge {
		return true
	}
	if status != http.StatusBadRequest {
		return false
	}
	value, err := jsonvalue.Parse(body)
	if err != nil {
		return false
	}
	failure, _ := acpFeaturesGet(value, "error")
	code, _ := acpFeaturesGet(failure, "code")
	// Verified against Fastino with synthetic oversized input, 2026-11-12.
	return code == "input_too_long" ||
		// OpenAI's code for input beyond the model's context window.
		code == "context_length_exceeded"
}

// glideRefusal is the proxy's refusal of a classification request, kept
// typed so callers can tell one that a retry cannot fix. It carries a summary
// of what was sent, never message text.
type glideRefusal struct {
	status       int
	code         string
	body         string
	messages     int
	userBytes    int
	requestBytes int
}

func newGlideRefusal(status int, payload []byte, history *core.ContextHistory, requestBytes int) *glideRefusal {
	code := "unknown"
	if value, err := jsonvalue.Parse(payload); err == nil {
		failure, _ := acpFeaturesGet(value, "error")
		if text, ok := failure.(string); ok {
			code = text
		} else if inner, _ := acpFeaturesGet(failure, "code"); inner != nil {
			if text, ok := inner.(string); ok {
				code = text
			}
		}
	}
	userBytes := 0
	for _, message := range history.Messages {
		if message.Role == "user" {
			userBytes += len(message.Text)
		}
	}
	return &glideRefusal{
		status:       status,
		code:         code,
		body:         fromUTF8Lossy(payload),
		messages:     len(history.Messages),
		userBytes:    userBytes,
		requestBytes: requestBytes,
	}
}

// isFinal: the proxy says this request itself is bad, so resending it cannot
// succeed: `invalid_evidence` or `invalid_json`, or a size refusal that
// reaches here once nothing smaller exists. Every other failure may clear
// later (a key fixed at the proxy, a provider error, a rate limit, a 5xx),
// so it retries with backoff.
func (r *glideRefusal) isFinal() bool {
	return (r.status == http.StatusBadRequest && (r.code == "invalid_evidence" || r.code == "invalid_json")) ||
		isGlideSizeRefusal(r.status, []byte(r.body))
}

func (r *glideRefusal) Error() string {
	return fmt.Sprintf("classifier HTTP %s: %s", verdictStatusDisplay(r.status), r.body)
}

// finalGlideRefusal is the refusal behind err when retrying the same
// evidence cannot help.
func finalGlideRefusal(err error) *glideRefusal {
	var refusal *glideRefusal
	if errors.As(err, &refusal) && refusal.isFinal() {
		return refusal
	}
	return nil
}

// hostedProxy is the hosted classifier proxy. It holds the provider keys, so
// every classifier request goes through it.
const hostedProxy = "https://mj-jev-proxy.eng-admin-a63.workers.dev"

// VerdictSource is where a launch's classifier requests go.
//
//sumtype:decl
type VerdictSource interface {
	isVerdictSource()
}

// VerdictSourceHosted is the proxy at Endpoint; routes are joined onto its
// origin.
type VerdictSourceHosted struct{ Endpoint string }

// VerdictSourceProvider is a provider of the user's own, called directly with
// the questions the hosted proxy would have added.
type VerdictSourceProvider struct{ Launch core.JevProviderLaunch }

// VerdictSourceDisabled: classification is off for this launch; used by
// isolated tests.
type VerdictSourceDisabled struct{}

func (VerdictSourceHosted) isVerdictSource()   {}
func (VerdictSourceProvider) isVerdictSource() {}
func (VerdictSourceDisabled) isVerdictSource() {}

// String names the provider and leaves out its key.
func (s VerdictSourceProvider) String() string {
	return fmt.Sprintf("Provider { provider: %s, endpoint: %s, model: %s, .. }", s.Launch.Provider,
		sessionConfigDebugString(s.Launch.Endpoint), sessionConfigDebugString(s.Launch.Model))
}

// String is the Rust Debug form, which leaves out everything but the
// endpoint.
func (s VerdictSourceHosted) String() string {
	return "Hosted { endpoint: " + sessionConfigDebugString(s.Endpoint) + ", .. }"
}

func (VerdictSourceDisabled) String() string { return "Disabled" }

// VerdictClient is a hosted classifier client. It is a value: copies share
// its HTTP client (Rust Clone).
type VerdictClient struct {
	endpoint string
	client   *http.Client
	// headers are sent with every request (reqwest's default headers): the
	// Fastino key for the default source, or the provider's bearer key.
	headers http.Header
	// provider is the user's own provider; nil for the hosted proxy.
	provider *core.JevProviderLaunch
	// log is the decision log classifications record into; nil for none.
	log *core.DecisionLog
}

// verdictClientTimeout is the client's default request timeout, for a
// request that sets none of its own.
const verdictClientTimeout = 10 * time.Second

// VerdictAttempt is one classifier request's diagnostics, kept alive
// through application so cancellation has a terminal log event too. Close
// it when its owner is done (Rust Drop).
type VerdictAttempt struct {
	diagnostic *core.Attempt
	decision   *core.Decision
	uncertain  bool
	id         uint64
	session    string
	generation uint64
	phase      core.TurnPhase
	started    time.Time
	finished   bool
	// logger is the logger current when the attempt started (Rust keeps the
	// tracing dispatcher).
	logger *slog.Logger
}

// recordAppliedRating records the per-question latch state and applied cutoff
// once the relay serializes a message rating verdict, so decision logs retain
// both the pre-latch cutoff and the final applied outcome.
func (a *VerdictAttempt) recordAppliedRating(result core.MessageRatingPolicyResult) {
	if a == nil || a.diagnostic == nil {
		return
	}
	technical, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "question_state", Value: result.QuestionState},
		{Key: "raw_answer_cutoff", Value: result.RawCutoff},
		{Key: "applied_answer_cutoff", Value: result.AppliedCutoff},
		{Key: "answer", Value: result.Answer},
	})
	if err == nil {
		a.diagnostic.Update(nil, technical)
	}
}

// finish records the attempt's outcome.
func (a *VerdictAttempt) finish(outcome, reason string) {
	logger := a.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("Jev decision outcome", "target", "mj_jev", "request_id", a.id, "session_id", a.session,
		"generation", a.generation, "phase", verdictDebugVariant(string(a.phase)),
		"elapsed_ms", uint64(time.Since(a.started).Milliseconds()), "outcome", outcome, "reason", reason)
	if a.diagnostic != nil {
		status, action := a.diagnosticOutcome(outcome, reason)
		var applied any
		switch {
		case outcome == "applied" && reason == "inferred_finished":
			applied = "InferredFinished"
		case outcome == "applied" && a.decision != nil:
			applied = verdictDebugVariant(string(*a.decision))
		}
		technical, err := jsonvalue.Marshal(jsonvalue.Object{
			{Key: "outcome", Value: outcome},
			{Key: "reason", Value: reason},
			{Key: "applied_decision", Value: applied},
		})
		if err == nil {
			a.diagnostic.Update(nil, technical)
		}
		a.diagnostic.Finish(status, action)
	}
	a.finished = true
}

// diagnosticOutcome is the decision log's status and action for an attempt
// that ended with outcome and reason.
func (a *VerdictAttempt) diagnosticOutcome(outcome, reason string) (string, string) {
	switch {
	case outcome == "bounced" && reason == "handback_unfinished":
		return "bounced", "Handback was not delivered; the child was asked to continue unfinished assigned work."
	case outcome == "delivered" && reason == "handback_accepted":
		return "delivered", "Handback check allowed delivery to the parent."
	case reason == "assessment_uncertain":
		return "uncertain", "Jev was uncertain; Mj retained the result until relevant evidence changes."
	case reason == "authorized_continuation_ready":
		return "deferred", "Authorized unfinished work remains; continuation awaits atomic worker admission."
	case reason == "quota_resolution_required":
		return "deferred", "Subscription quota reached; the controller will resolve the provider reset deadline."
	case reason == core.ReasonDecisionCardOpen:
		return "suppressed", "An open decision card already requests input for this turn."
	case reason == "automatic_action_suppressed":
		return "suppressed", "User input, pause, or a budget limit prevents automatic work."
	case reason == "rating_only":
		return "applied", "Mj rated an assistant message."
	case reason == "stale_turn":
		return "stale", "A newer turn or user action superseded this assessment."
	case reason == "request_failed":
		return "failed", "Jev request failed; mj kept the runtime status."
	case reason == "classifier_rejected":
		return "failed", "Jev refused this evidence for good; mj stopped retrying and kept the runtime status."
	case reason == "structured_request_open":
		return "suppressed", "The harness has a question open for the person; mj kept the turn waiting for the answer."
	case outcome == "discarded":
		return "stale", "New activity superseded this assessment; mj kept the runtime status."
	case outcome == "applied":
		switch {
		case reason == "inferred_finished":
			return "applied", "Mj marked the session ready."
		case reason == "server_retry_armed":
			return "applied", "Mj scheduled a retry for a transient provider failure."
		case a.decision != nil && *a.decision == core.DecisionInferIdle:
			return "applied", "Mj marked the session ready."
		case a.decision != nil && *a.decision == core.DecisionExpectContinuation:
			return "applied", "Mj is expecting the agent to follow up."
		}
		return "applied", "Mj marked the session as awaiting input."
	case outcome == "unchanged" && reason == "keep_current" && a.uncertain:
		return "uncertain", "The independent assessments did not meet the action thresholds; mj kept the runtime status."
	case outcome == "unchanged" && reason == "keep_current":
		return "unchanged", "This answer does not change the status in this phase."
	case outcome == "cancelled":
		return "cancelled", "Check cancelled before an assessment was applied."
	}
	return outcome, fmt.Sprintf("Mj kept the runtime status: %s.", strings.ReplaceAll(reason, "_", " "))
}

// Close finishes an unfinished attempt as cancelled (Rust Drop).
func (a *VerdictAttempt) Close() {
	if !a.finished {
		a.finish("cancelled", "request_or_owner_dropped")
	}
}

// verdictDebugVariant is a snake_case wire variant as Rust's derived Debug
// names it: `infer_idle` is `InferIdle`.
func verdictDebugVariant(value string) string {
	var name strings.Builder
	for _, word := range strings.Split(value, "_") {
		if word == "" {
			continue
		}
		name.WriteString(strings.ToUpper(word[:1]))
		name.WriteString(word[1:])
	}
	return name.String()
}

// verdictStatusDisplay is the Display of an http::StatusCode: the code and
// its canonical reason, which for a few codes is worded differently from
// net/http's.
func verdictStatusDisplay(status int) string {
	reason := http.StatusText(status)
	switch status {
	case http.StatusNonAuthoritativeInfo:
		reason = "Non Authoritative Information"
	case http.StatusRequestEntityTooLarge:
		reason = "Payload Too Large"
	case http.StatusRequestURITooLong:
		reason = "URI Too Long"
	case http.StatusRequestedRangeNotSatisfiable:
		reason = "Range Not Satisfiable"
	}
	if reason == "" {
		reason = "<unknown status code>"
	}
	return strconv.Itoa(status) + " " + reason
}

// hostedGlideURL is the proxy URL for a GLiDE route.
func (c VerdictClient) hostedGlideURL(route string) (*url.URL, error) {
	endpoint, err := url.Parse(c.endpoint)
	if err != nil {
		return nil, err
	}
	return endpoint.Parse(route)
}

// cancelOnClose ends a request's timeout once its body is closed, so the
// timeout covers reading the body as reqwest's does.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	defer c.cancel()
	return c.ReadCloser.Close()
}

// post sends the evidence body for route with the client's headers; timeout
// covers the whole exchange, the response body included, until the body is
// closed. A provider of the user's own receives the route's questions beside
// the evidence, and its answer comes back in the hosted proxy's shape.
func (c VerdictClient) post(ctx context.Context, route verdictRoute, timeout time.Duration, body []byte) (*http.Response, error) {
	if timeout <= 0 {
		timeout = verdictClientTimeout
	}
	endpoint, payload, err := c.outgoing(route, body)
	if err != nil {
		return nil, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		cancel()
		return nil, err
	}
	for name, values := range c.headers {
		request.Header[name] = values
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(request)
	if err != nil {
		cancel()
		return nil, err
	}
	response.Body = &cancelOnClose{ReadCloser: response.Body, cancel: cancel}
	if c.provider != nil {
		return c.providerAnswer(route, response)
	}
	return response, nil
}

// observe reports a hosted response to the rate-limit state behind the
// shared-proxy and Fastino notices, which say nothing true about a provider
// of the user's own.
func (c VerdictClient) observe(status int, retryAfter *string, refusal []byte) {
	if c.provider == nil {
		core.ObserveResponse(status, retryAfter, refusal)
	}
}

// verdictDropped reports whether err is the cancellation of ctx: the caller
// dropped the request before the service answered. Cancellation decides the
// record only when it interrupted the request. Once the service has answered,
// even with a refusal or a malformed body, that answer is the outcome, as when
// Rust's future completes before it is dropped; a cancellation arriving later
// must not turn it into a cancelled record.
func verdictDropped(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err())
}

// verdictRetryAfter is a response's Retry-After header, nil when absent.
func verdictRetryAfter(response *http.Response) *string {
	values, ok := response.Header["Retry-After"]
	if !ok || len(values) == 0 {
		return nil
	}
	return &values[0]
}

// verdictTechnical encodes a decision log's technical details.
func verdictTechnical(members jsonvalue.Object) json.RawMessage {
	encoded, err := jsonvalue.Marshal(members)
	if err != nil {
		panic("classifier diagnostics serialize: " + err.Error())
	}
	return encoded
}

func (c VerdictClient) sameAfkQuestion(ctx context.Context, session string, currentQuestion any, previousQuestions []any) (bool, error) {
	// The ordinary egress redactor collapses all long identifiers. Keep their
	// equality within this comparison without sending their contents.
	anonymizeSecretChoices := func(form any, labels map[string]int) {
		fieldsValue, _ := acpFeaturesGet(form, "fields")
		fields, ok := fieldsValue.([]any)
		if !ok {
			panic("normalized form fields")
		}
		for _, value := range fields {
			field, ok := value.(jsonvalue.Object)
			if !ok {
				continue
			}
			// questionEvidence has already resolved inherited secrecy.
			if secret, _ := field.Get("secret"); secret != true {
				continue
			}
			for index := range field {
				if field[index].Key == "options" {
					core.AnonymizeJSONStrings(&field[index].Value, labels)
				}
			}
		}
	}
	labels := map[string]int{}
	previous := make([]any, len(previousQuestions))
	copy(previous, previousQuestions)
	state := jsonvalue.Object{
		{Key: "current_question", Value: currentQuestion},
		{Key: "previous_questions", Value: previous},
	}.Clone()
	current, _ := state.Get("current_question")
	anonymizeSecretChoices(current, labels)
	forms, _ := state.Get("previous_questions")
	for _, form := range forms.([]any) {
		anonymizeSecretChoices(form, labels)
	}
	var redacted any = state
	core.RedactJSONStringsDistinct(&redacted, labels)
	body := core.RequestBody(redacted, nil)
	var diagnostic *core.Attempt
	if c.log != nil {
		attempt := c.log.Start(session, "activity",
			"Does this question repeat one already declined while away?",
			"The question the agent just asked and the earlier questions declined for the same agent.")
		diagnostic = &attempt
		defer attempt.Release()
		attempt.Update(nil, verdictTechnical(jsonvalue.Object{
			{Key: "request", Value: body},
			{Key: "contract", Value: "afk-question-glide-v1"},
			{Key: "model", Value: c.model()},
		}))
	}
	same, different, err := c.afkProbabilities(ctx, body)
	if verdictDropped(ctx, err) {
		// Dropped mid-request: the released attempt records its cancellation.
		return false, ctx.Err()
	}
	if diagnostic != nil {
		if err == nil {
			diagnostic.Update(nil, verdictTechnical(jsonvalue.Object{
				{Key: "probabilities", Value: jsonvalue.Object{{Key: "same", Value: same}, {Key: "different", Value: different}}},
			}))
			if different > same {
				diagnostic.Finish("declined_new",
					"Classified as a new decision; the worker declines it unless the state changed first.")
			} else {
				diagnostic.Finish("held_repeat", "Held the question for the person.")
			}
		} else {
			diagnostic.Update(nil, verdictTechnical(jsonvalue.Object{{Key: "error", Value: err.Error()}}))
			diagnostic.Finish("failed", "The check failed; the question is held for the person.")
		}
	}
	if err != nil {
		return false, err
	}
	// A tie does not establish a new decision: the frozen rule is `different`
	// only when its probability is strictly higher.
	return different <= same, nil
}

func (c VerdictClient) afkProbabilities(ctx context.Context, body json.RawMessage) (same float64, different float64, err error) {
	// Fastino: "set your client read timeout above 170 seconds"
	// https://docs.fastino.ai/troubleshooting/retries (supersedes older 300s
	// notes).
	response, err := c.post(ctx, afkQuestionRoute, 180*time.Second, body)
	if err != nil {
		return 0, 0, fmt.Errorf("classify AFK question: %w", err)
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status >= 200 && status < 300 {
		c.observe(status, nil, nil)
	}
	retryAfter := verdictRetryAfter(response)
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, 0, fmt.Errorf("read AFK question verdict: %w", err)
	}
	if status == http.StatusTooManyRequests {
		c.observe(status, retryAfter, payload)
	}
	if len(payload) > verdictResponseBound {
		return 0, 0, errors.New("AFK question verdict exceeds proxy response bound")
	}
	if status < 200 || status >= 300 {
		return 0, 0, fmt.Errorf("AFK question HTTP %s: %s", verdictStatusDisplay(status), fromUTF8Lossy(payload))
	}
	value, err := jsonvalue.Parse(payload)
	if err != nil {
		return 0, 0, err
	}
	scoresValue, _ := acpFeaturesGet(value, "probabilities")
	scores, ok := scoresValue.(jsonvalue.Object)
	if !ok {
		return 0, 0, errors.New("missing AFK question distribution")
	}
	if len(scores.Keys()) != 2 {
		return 0, 0, errors.New("invalid AFK question distribution")
	}
	probability := func(label string) (float64, error) {
		value, _ := scores.Get(label)
		p, ok := acpFeaturesAsF64(value)
		if !ok {
			return 0, fmt.Errorf("missing %s probability", label)
		}
		if p != p || p < 0 || p > 1 {
			return 0, errors.New("invalid AFK question probabilities")
		}
		return p, nil
	}
	if same, err = probability("same"); err != nil {
		return 0, 0, err
	}
	if different, err = probability("different"); err != nil {
		return 0, 0, err
	}
	if sum := same + different - 1; sum > 0.03 || sum < -0.03 {
		return 0, 0, errors.New("invalid AFK question probabilities")
	}
	return same, different, nil
}

func (c VerdictClient) logSingleQuestion(session string, request *core.Request, stableID string) {
	if c.log == nil {
		return
	}
	attempt := c.log.Start(session, "activity",
		"Which reply contains the open question?",
		"Only one assistant reply followed the latest user message.")
	defer attempt.Release()
	attempt.Update(nil, verdictTechnical(jsonvalue.Object{
		{Key: "state", Value: core.RequestBody(request.State, nil)},
		{Key: "selected_message", Value: stableID},
		{Key: "reason", Value: "single_reply"},
	}))
	attempt.Finish("applied", "Located the only assistant reply without a model request.")
}

func (c VerdictClient) locateQuestion(ctx context.Context, session string, request *core.Request) (index int, ok bool, err error) {
	count := len(request.State.Replies)
	body := core.RequestBody(request.State, nil)
	var diagnostic *core.Attempt
	if c.log != nil {
		attempt := c.log.Start(session, "activity",
			"Which reply contains the open question?",
			"Assistant replies since the latest user message.")
		diagnostic = &attempt
		defer attempt.Release()
		attempt.Update(nil, verdictTechnical(jsonvalue.Object{
			{Key: "request", Value: body},
			{Key: "contract", Value: "question-locator-glide-v1"},
			{Key: "model", Value: c.model()},
		}))
	}
	index, ok, err = func() (int, bool, error) {
		// Fastino: "set your client read timeout above 170 seconds"
		// https://docs.fastino.ai/troubleshooting/retries (supersedes older
		// 300s notes).
		response, err := c.post(ctx, questionLocatorRoute(count), 180*time.Second, body)
		if err != nil {
			return 0, false, fmt.Errorf("request question locator: %w", err)
		}
		defer response.Body.Close()
		status := response.StatusCode
		if status >= 200 && status < 300 {
			c.observe(status, nil, nil)
		}
		retryAfter := verdictRetryAfter(response)
		payload, err := io.ReadAll(response.Body)
		if err != nil {
			return 0, false, fmt.Errorf("read question locator: %w", err)
		}
		if status == http.StatusTooManyRequests {
			c.observe(status, retryAfter, payload)
		}
		if len(payload) > verdictResponseBound {
			return 0, false, errors.New("question locator response exceeds byte limit")
		}
		if status < 200 || status >= 300 {
			return 0, false, fmt.Errorf("question locator HTTP %s: %s", verdictStatusDisplay(status), fromUTF8Lossy(payload))
		}
		answer, err := jsonvalue.Parse(payload)
		if err != nil {
			return 0, false, fmt.Errorf("decode locator JSON: %w", err)
		}
		probabilities, _ := acpFeaturesGet(answer, "probabilities")
		index, ok, err := core.Parse(probabilities, count)
		if err != nil {
			return 0, false, err
		}
		if diagnostic != nil {
			var selected any
			if ok {
				selected = int64(index)
			}
			diagnostic.Update(nil, verdictTechnical(jsonvalue.Object{
				{Key: "answer", Value: answer},
				{Key: "selected_index", Value: selected},
			}))
		}
		return index, ok, nil
	}()
	if verdictDropped(ctx, err) {
		// Dropped mid-request: the released attempt records its cancellation.
		return 0, false, ctx.Err()
	}
	if diagnostic != nil {
		switch {
		case err == nil && ok:
			diagnostic.Finish("located", "GLiDE selected a reply for the current-assessment check.")
		case err == nil:
			diagnostic.Finish("unchanged", "No open request was located.")
		default:
			diagnostic.Update(nil, verdictTechnical(jsonvalue.Object{{Key: "error", Value: err.Error()}}))
			diagnostic.Finish("failed", "The question locator failed; no target was stored.")
		}
	}
	return index, ok, err
}

func verdictClientResolve(ctx context.Context, source VerdictSource) *VerdictClient {
	return verdictClientResolveBlocking(source)
}

func verdictClientResolveBlocking(source VerdictSource) *VerdictClient {
	if source == nil {
		if endpoint, ok := core.TestGlideEndpoint(); ok {
			source = VerdictSourceHosted{Endpoint: endpoint}
		}
	}
	return verdictClientResolveWith(source, core.DisabledByEnvironment())
}

func verdictClientResolveWith(source VerdictSource, jevDisabled bool) *VerdictClient {
	if source == nil && jevDisabled {
		slog.Info("Jev classifier disabled", "target", "mj_jev", "outcome", "disabled", "reason", "jev_switch_off")
		return nil
	}
	var key *string
	if source == nil {
		if provider, ok := jevProvider.Get(); ok {
			source = VerdictSourceProvider{Launch: provider}
		} else {
			if value, ok := fastinoKey.Get(); ok {
				key = &value
			}
			source = VerdictSourceHosted{Endpoint: hostedProxy}
		}
	}
	if _, disabled := source.(VerdictSourceDisabled); disabled {
		slog.Info("Jev classifier disabled", "target", "mj_jev", "outcome", "disabled", "reason", "explicit_disabled_source")
		return nil
	}
	client, err := verdictClientNewWithKey(source, key)
	if err != nil {
		slog.Warn("turn classifier unavailable", "target", "mj_jev", "error", err.Error())
		return nil
	}
	return client
}

func verdictClientNewWithKey(source VerdictSource, fastinoKey *string) (*VerdictClient, error) {
	client := &http.Client{
		// Each request sets its own timeout (see post). A redirect is
		// answered as it is, so no key follows it to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	headers := http.Header{}
	switch source := source.(type) {
	case VerdictSourceHosted:
		if fastinoKey != nil {
			value, err := core.FastinoHeader(*fastinoKey)
			if err != nil {
				return nil, err
			}
			headers.Set(core.FastinoKeyHeader, value)
		}
		return &VerdictClient{endpoint: source.Endpoint, client: client, headers: headers}, nil
	case VerdictSourceProvider:
		if source.Launch.APIKey != "" {
			headers.Set("Authorization", "Bearer "+source.Launch.APIKey)
		}
		provider := source.Launch
		return &VerdictClient{endpoint: provider.Endpoint, client: client, headers: headers, provider: &provider}, nil
	case VerdictSourceDisabled:
	}
	return nil, errors.New("classification is disabled for this source")
}

func (c VerdictClient) withLog(log *core.DecisionLog) VerdictClient {
	c.log = log
	return c
}

func (c VerdictClient) newAttempt(diagnostic *core.Attempt, session string, generation uint64, phase core.TurnPhase) *VerdictAttempt {
	return &VerdictAttempt{
		diagnostic: diagnostic,
		id:         nextRequest.Add(1),
		session:    session,
		generation: generation,
		phase:      phase,
		started:    time.Now(),
		logger:     slog.Default(),
	}
}

// verdictElapsedError is tokio's Elapsed: the handback check ran out of its
// time. Callers tell a timeout from other failures with errors.Is(err,
// context.DeadlineExceeded), as Rust looks for Elapsed in the error chain.
type verdictElapsedError struct{}

func (verdictElapsedError) Error() string { return "deadline has elapsed" }

func (verdictElapsedError) Is(target error) bool { return target == context.DeadlineExceeded }

func (c VerdictClient) askHandbackLogged(ctx context.Context, session string, generation uint64, evidence *core.TurnEvidence) (*VerdictAttempt, core.HandbackProbabilities, error) {
	var diagnostic *core.Attempt
	if c.log != nil {
		attempt := c.log.Start(session, "activity",
			"Does this handback leave assigned work unfinished?",
			"Parent assignment and final report.")
		diagnostic = &attempt
	}
	body := core.RequestBody(evidence, nil)
	if diagnostic != nil {
		diagnostic.Update(nil, verdictTechnical(jsonvalue.Object{
			{Key: "request", Value: body},
			{Key: "contract", Value: "handback-glide-v1"},
			{Key: "model", Value: c.model()},
			{Key: "handback", Value: true},
			{Key: "unfinished_share", Value: core.HandbackUnfinishedShare},
			{Key: "stop_probability_limit", Value: core.HandbackStopProbability},
		}))
	}
	attempt := c.newAttempt(diagnostic, session, generation, evidence.Phase)
	// User requires fail-open after a few seconds to save the parent's time.
	// Fresh 268-case GLiDE latency: p50 1.1s / p95 2.8s; 5s admits nearly all
	// normal calls.
	timeout := 5 * time.Second
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	probabilities, err := func() (core.HandbackProbabilities, error) {
		if evidence.Authorization == nil {
			return core.HandbackProbabilities{}, errors.New("missing handback authorization")
		}
		response, _, err := c.postGlide(deadline, handbackRoute, *evidence.Authorization, true, timeout,
			func(history *core.ContextHistory) (any, error) {
				projected := *evidence
				authorization := *history
				projected.Authorization = &authorization
				return core.RequestBody(projected, nil), nil
			})
		if err != nil {
			return core.HandbackProbabilities{}, err
		}
		defer response.Body.Close()
		payload, err := io.ReadAll(response.Body)
		if err != nil {
			return core.HandbackProbabilities{}, err
		}
		answer, err := jsonvalue.Parse(payload)
		if err != nil {
			return core.HandbackProbabilities{}, err
		}
		distribution, _ := acpFeaturesGet(answer, "probabilities")
		return core.HandbackProbabilitiesParse(distribution)
	}()
	if err != nil && errors.Is(deadline.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		err = verdictElapsedError{}
	}
	if diagnostic != nil {
		if err == nil {
			diagnostic.Update(nil, verdictTechnical(jsonvalue.Object{{Key: "probabilities", Value: probabilities}}))
		} else {
			answer := "No usable GLiDE answer; deliver unchecked."
			diagnostic.Update(&answer, verdictTechnical(jsonvalue.Object{{Key: "error", Value: err.Error()}}))
		}
	}
	return attempt, probabilities, err
}

func (c VerdictClient) askGlideLogged(
	ctx context.Context,
	session string,
	generation uint64,
	evidence *core.TurnEvidence,
	facts *core.ActivityFacts,
	native int,
) (*VerdictAttempt, core.Probabilities, error) {
	title, detail, contract := "Assess the completed turn", "Authorization and runtime observations.", "glide-turn-v1"
	if evidence.Phase == core.TurnPhaseMessage {
		title, detail, contract = "Rate the assistant message", "User question and recent replies.", "message-relevance-v2"
	}
	var diagnostic *core.Attempt
	if c.log != nil {
		attempt := c.log.Start(session, "activity", title, detail)
		diagnostic = &attempt
	}
	attempt := c.newAttempt(diagnostic, session, generation, evidence.Phase)
	slog.Info("GLiDE classification requested", "target", "mj_jev", "session_id", session,
		"generation", generation, "summary_bytes", len(evidence.TranscriptSummary))
	answer, err := func() (core.Probabilities, error) {
		if evidence.Authorization == nil {
			return core.Probabilities{}, errors.New("missing classifier history")
		}
		history := *evidence.Authorization
		body, err := projectForWire(evidence, history, facts, native)
		if err != nil {
			return core.Probabilities{}, err
		}
		if diagnostic != nil {
			diagnostic.Update(nil, verdictTechnical(jsonvalue.Object{
				{Key: "request", Value: body},
				{Key: "contract", Value: contract},
				{Key: "model", Value: c.model()},
			}))
		}
		answer, sent, err := c.askGlideTurnWithSent(ctx, evidence, history, facts, native)
		if err != nil {
			if diagnostic != nil && sent != nil {
				diagnostic.Update(nil, verdictTechnical(jsonvalue.Object{{Key: "request", Value: sent}}))
			}
			return core.Probabilities{}, err
		}
		if diagnostic != nil {
			value, err := acpFeaturesValue(answer)
			if err != nil {
				return core.Probabilities{}, err
			}
			details := jsonvalue.Object{
				{Key: "request", Value: sent},
				{Key: "probabilities", Value: value},
			}
			if evidence.Phase == core.TurnPhaseMessage {
				rating := answer.Relevance()
				details.Set("answer", rating.Answer)
				details.Set("importance", rating.Importance)
			} else {
				details.Set("action", string(core.Action(value)))
			}
			diagnostic.Update(nil, verdictTechnical(details))
		}
		return answer, nil
	}()
	if err == nil {
		slog.Info("GLiDE classification received", "target", "mj_jev", "session_id", session,
			"generation", generation, "probabilities", fmt.Sprintf("%+v", answer))
	} else {
		if refusal := finalGlideRefusal(err); refusal != nil {
			slog.Warn("GLiDE refused the request; a retry cannot fix it, so the assessment is final",
				"target", "mj_jev", "session_id", session, "generation", generation,
				"status", refusal.status, "code", refusal.code, "messages", refusal.messages,
				"user_bytes", refusal.userBytes, "request_bytes", refusal.requestBytes)
		} else {
			slog.Warn("GLiDE classification failed", "target", "mj_jev", "session_id", session,
				"generation", generation, "error", err.Error())
		}
	}
	return attempt, answer, err
}

func (c VerdictClient) postGlide(
	ctx context.Context,
	route verdictRoute,
	history core.ContextHistory,
	keepInstructions bool,
	timeout time.Duration,
	project func(history *core.ContextHistory) (any, error),
) (*http.Response, any, error) {
	sent, err := project(&history)
	if err != nil {
		return nil, nil, err
	}
	body, err := jsonvalue.Marshal(sent)
	if err != nil {
		return nil, nil, err
	}
	for {
		response, err := c.post(ctx, route, timeout, body)
		if err != nil {
			return nil, sent, fmt.Errorf("request classifier verdict: %w", err)
		}
		status := response.StatusCode
		if status >= 200 && status < 300 {
			c.observe(status, nil, nil)
			return response, sent, nil
		}
		retryAfter := verdictRetryAfter(response)
		payload, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, sent, fmt.Errorf("read classifier refusal: %w", err)
		}
		c.observe(status, retryAfter, payload)
		if isGlideSizeRefusal(status, payload) {
			var smaller []byte
			var smallerProjected any
			for shrink(&history) {
				if keepInstructions && !history.AuthorizationComplete {
					return nil, sent, fmt.Errorf("GLiDE refused the request size (%s); a smaller request would drop the parent's instructions",
						verdictStatusDisplay(status))
				}
				projected, err := project(&history)
				if err != nil {
					return nil, sent, err
				}
				candidate, err := jsonvalue.Marshal(projected)
				if err != nil {
					return nil, sent, err
				}
				if len(candidate) < len(body) {
					smaller = candidate
					smallerProjected = projected
					break
				}
			}
			if smaller != nil {
				body = smaller
				sent = smallerProjected
				continue
			}
		}
		return nil, sent, newGlideRefusal(status, payload, &history, len(body))
	}
}

func projectForWire(evidence *core.TurnEvidence, history core.ContextHistory, facts *core.ActivityFacts, nativeAgentCount int) (any, error) {
	body, err := project(evidence, history, facts, nativeAgentCount)
	if err != nil {
		return nil, err
	}
	if evidence.Phase == core.TurnPhaseMessage {
		return core.CompactMessageState(body)
	}
	return body, nil
}

func (c VerdictClient) askGlideTurn(
	ctx context.Context,
	evidence *core.TurnEvidence,
	authorization core.ContextHistory,
	facts *core.ActivityFacts,
	nativeAgentCount int,
) (core.Probabilities, error) {
	probs, _, err := c.askGlideTurnWithSent(ctx, evidence, authorization, facts, nativeAgentCount)
	return probs, err
}

func (c VerdictClient) askGlideTurnWithSent(
	ctx context.Context,
	evidence *core.TurnEvidence,
	authorization core.ContextHistory,
	facts *core.ActivityFacts,
	nativeAgentCount int,
) (core.Probabilities, any, error) {
	// Fastino: "set your client read timeout above 170 seconds"
	// https://docs.fastino.ai/troubleshooting/retries (supersedes older 300s
	// notes).
	route := turnVerdictRoute
	if evidence.Phase == core.TurnPhaseMessage {
		route = messageRoute
	}
	// A size refusal can shorten the request. Calibrate and log on the exact
	// compacted projection that actually succeeded, including its redactions.
	// CompactMessageState leaves latest_user_message, message, and
	// min(5, len(previous_replies)) unchanged, so AnswerCutoff matches the
	// uncompacted request bit-for-bit.
	response, sent, err := c.postGlide(ctx, route, authorization, false, 180*time.Second,
		func(history *core.ContextHistory) (any, error) {
			return projectForWire(evidence, *history, facts, nativeAgentCount)
		})
	if err != nil {
		return core.Probabilities{}, sent, err
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, verdictResponseBound+1))
	if err != nil {
		return core.Probabilities{}, sent, fmt.Errorf("read GLiDE verdict: %w", err)
	}
	if len(payload) > verdictResponseBound {
		return core.Probabilities{}, sent, errors.New("GLiDE response exceeds proxy response bound")
	}
	value, err := jsonvalue.Parse(payload)
	if err != nil {
		return core.Probabilities{}, sent, fmt.Errorf("decode GLiDE verdict: %w", err)
	}
	if evidence.Phase == core.TurnPhaseMessage {
		probs, err := core.ParseMessageProbabilities(value, sent)
		return probs, sent, err
	}
	probabilities, err := core.ProbabilitiesParse(value)
	if err != nil {
		return core.Probabilities{}, sent, err
	}
	if probabilities.Attention == nil {
		slog.Warn("the verdict proxy returned no attention answer; Important attention stays off until the proxy is updated",
			"operation", "glide_turn_verdict")
	}
	return probabilities, sent, nil
}
