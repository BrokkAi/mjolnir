// Port of mj-worker/src/acp/verdict_client.rs: its test-only items and
// tests.

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// newVerdictClient is the test-only VerdictClient::new: a client for source
// without a Fastino key.
func newVerdictClient(source VerdictSource) (*VerdictClient, error) {
	return verdictClientNewWithKey(source, nil)
}

// verdictPipeTransport points client at an in-memory net.Pipe server: each
// dial delivers the server end on accept. The caller closes release when the
// test ends so pending and accepted connections cannot keep the bubble alive.
func verdictPipeTransport(t *testing.T, client *VerdictClient, accept chan<- net.Conn, release <-chan struct{}) *http.Transport {
	t.Helper()
	httpClient := *client.client
	base, ok := httpClient.Transport.(*http.Transport)
	if httpClient.Transport == nil {
		base, ok = http.DefaultTransport.(*http.Transport)
	}
	if !ok {
		t.Fatalf("verdict client transport = %T, want *http.Transport", httpClient.Transport)
	}
	transport := base.Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		clientEnd, serverEnd := net.Pipe()
		select {
		case accept <- serverEnd:
		case <-release:
			clientEnd.Close()
			serverEnd.Close()
			return nil, context.Canceled
		case <-ctx.Done():
			clientEnd.Close()
			serverEnd.Close()
			return nil, ctx.Err()
		}
		return clientEnd, nil
	}
	httpClient.Transport = transport
	client.client = &httpClient
	return transport
}

// verdictRequest is one HTTP request a test server read.
type verdictRequest struct {
	path    string
	headers string
	body    []byte
}

// verdictReadRequest reads one HTTP/1.1 request: its request line, headers
// and Content-Length body.
func verdictReadRequest(t *testing.T, reader *bufio.Reader) verdictRequest {
	t.Helper()
	requestLine, err := reader.ReadString('\n')
	if err != nil {
		t.Errorf("read request line: %v", err)
		return verdictRequest{}
	}
	fields := strings.Fields(requestLine)
	request := verdictRequest{headers: requestLine}
	if len(fields) > 1 {
		request.path = fields[1]
	}
	length := 0
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Errorf("client disconnected before headers: %v", err)
			return request
		}
		if line == "\r\n" {
			break
		}
		if value, ok := strings.CutPrefix(strings.ToLower(line), "content-length:"); ok {
			length, _ = strconv.Atoi(strings.TrimSpace(value))
		}
		request.headers += line
	}
	request.body = make([]byte, length)
	if _, err := io.ReadFull(reader, request.body); err != nil {
		t.Errorf("read request body: %v", err)
	}
	return request
}

// verdictHostedServer is a hosted-source server for one request; it yields
// the request path and body.
func verdictHostedServer(t *testing.T, body string) (*VerdictClient, <-chan verdictRequest) {
	return verdictHostedServerWithStatus(t, "200 OK", body)
}

func verdictHostedServerWithStatus(t *testing.T, status, body string) (*VerdictClient, <-chan verdictRequest) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	endpoint := fmt.Sprintf("http://%s/", listener.Addr())
	served := make(chan verdictRequest, 1)
	go func() {
		socket, err := listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			close(served)
			return
		}
		defer socket.Close()
		request := verdictReadRequest(t, bufio.NewReader(socket))
		if _, err := fmt.Fprintf(socket, "HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", status, len(body), body); err != nil {
			t.Errorf("write response: %v", err)
		}
		served <- request
	}()
	client, err := newVerdictClient(VerdictSourceHosted{Endpoint: endpoint})
	if err != nil {
		t.Fatal(err)
	}
	return client, served
}

func verdictEvidence() core.TurnEvidence {
	context := &transcript.TurnContext{}
	context.Reset(nil, "Implement the requested feature")
	facts := core.DefaultActivityFacts()
	return context.Evidence(core.HarnessKindClaude, core.TurnPhaseRunning, &facts, 0)
}

func verdictHistory(messages ...core.EvidenceMessage) *core.ContextHistory {
	history := core.DefaultContextHistory()
	history.Messages = messages
	return &history
}

// Hard-won: dc4c34617: a client-side byte cap made long turns permanently unclassifiable
func TestGlideHandbackLargeRequestsShrinkOnlyAfterSizeRefusal(t *testing.T) {
	for _, handback := range []bool{false, true} {
		for _, refusal := range []bool{false, true} {
			t.Run(fmt.Sprintf("handback=%v/refusal=%v", handback, refusal), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					listener := make(chan net.Conn, 1)
					release := make(chan struct{})
					defer close(release)
					served := make(chan []int, 1)
					go func() {
						var sizes []int
						for {
							var socket net.Conn
							select {
							case socket = <-listener:
							case <-release:
								return
							}
							request := verdictReadRequest(t, bufio.NewReader(socket))
							sizes = append(sizes, len(request.body))
							reject := refusal && len(sizes) <= 3
							var status, answer string
							switch {
							case reject && len(sizes) == 1:
								status, answer = "413 Payload Too Large", `{"error":"body_too_large"}`
							case reject:
								status, answer = "400 Bad Request",
									`{"error":{"code":"input_too_long","message":"prompt exceeds the maximum context length"}}`
							case handback:
								status, answer = "200 OK",
									`{"probabilities":{"unfinished":0.0,"needs_parent_input":0.0,"blocked":0.0,"permitted_stop":0.0,"finished":1.0,"unclear":0.0}}`
							default:
								samples := testSamples().([]any)
								encoded, err := jsonvalue.Marshal(samples[0])
								if err != nil {
									t.Errorf("encode sample: %v", err)
								}
								status, answer = "200 OK", string(encoded)
							}
							// Hard-won: 8ad2f6a1d: GLiDE inherited Jev's ten-second timeout.
							if !handback && !refusal {
								timer := time.NewTimer(15 * time.Second)
								select {
								case <-timer.C:
								case <-release:
									timer.Stop()
									socket.Close()
									return
								}
							}
							if _, err := fmt.Fprintf(socket, "HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", status, len(answer), answer); err != nil {
								t.Errorf("write response: %v", err)
							}
							socket.Close()
							if !reject {
								served <- sizes
								return
							}
						}
					}()
					client, err := newVerdictClient(VerdictSourceHosted{Endpoint: "http://127.0.0.1/"})
					if err != nil {
						t.Fatal(err)
					}
					transport := verdictPipeTransport(t, client, listener, release)
					defer transport.CloseIdleConnections()
					completed := verdictEvidence()
					completed.Phase = core.TurnPhaseReplied
					completed.Authorization = verdictHistory(
						core.EvidenceMessage{ID: "u", Role: "user", Text: "Complete task"},
						core.EvidenceMessage{ID: "a", Role: "assistant", Text: strings.Repeat("synthetic reply ", 14000)},
					)
					if handback {
						attempt, _, err := client.askHandbackLogged(context.Background(), "isolated", 1, &completed)
						attempt.Close()
						if err != nil {
							t.Fatalf("handback: %v", err)
						}
					} else {
						facts := core.DefaultActivityFacts()
						if _, err := client.askGlideTurn(context.Background(), &completed, *completed.Authorization, &facts, 0); err != nil {
							t.Fatalf("glide turn: %v", err)
						}
					}
					sizes := <-served
					if sizes[0] <= 200*1024 {
						t.Fatalf("first request %d bytes", sizes[0])
					}
					want := 1
					if refusal {
						want = 4
					}
					if len(sizes) != want {
						t.Fatalf("handback %v refusal %v: %d requests", handback, refusal, len(sizes))
					}
					for index := 1; index < len(sizes); index++ {
						if sizes[index] >= sizes[index-1] {
							t.Fatalf("requests did not shrink: %v", sizes)
						}
					}
				})
			})
		}
	}
}

func TestHandbackSizeRefusalNeverShrinksAwayInstructions(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	endpoint := fmt.Sprintf("http://%s/", listener.Addr())
	served := make(chan int, 1)
	go func() {
		requests := 0
		for {
			if tcp, ok := listener.(*net.TCPListener); ok {
				if err := tcp.SetDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
					t.Errorf("set accept deadline: %v", err)
					served <- requests
					return
				}
			}
			socket, err := listener.Accept()
			if err != nil {
				served <- requests
				return
			}
			verdictReadRequest(t, bufio.NewReader(socket))
			requests++
			answer := `{"error":"body_too_large"}`
			if _, err := fmt.Fprintf(socket, "HTTP/1.1 413 Payload Too Large\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(answer), answer); err != nil {
				t.Errorf("write response: %v", err)
			}
			socket.Close()
		}
	}()
	client, err := newVerdictClient(VerdictSourceHosted{Endpoint: endpoint})
	if err != nil {
		t.Fatal(err)
	}
	completed := verdictEvidence()
	completed.Phase = core.TurnPhaseReplied
	// The oldest message is the parent's instruction: the next smaller
	// request would have to drop it.
	completed.Authorization = verdictHistory(
		core.EvidenceMessage{ID: "user:first", Role: "user", Text: "First instruction"},
		core.EvidenceMessage{ID: "agent:progress", Role: "assistant", Text: "Progress"},
		core.EvidenceMessage{ID: "user:second", Role: "user", Text: "Second instruction"},
		core.EvidenceMessage{ID: "agent:report", Role: "assistant", Text: "Report"},
	)
	attempt, _, err := client.askHandbackLogged(context.Background(), "isolated", 1, &completed)
	attempt.Close()
	if err == nil || !strings.Contains(err.Error(), "drop the parent's instructions") {
		t.Fatalf("error %v", err)
	}
	if requests := <-served; requests != 1 {
		t.Fatalf("%d requests", requests)
	}
}

func TestLocatorSendsRedactedStateAloneToTheHostedGlideRoute(t *testing.T) {
	const token = "ghp_aBcDeFgHiJkLmNoPqRsTuVwXyZ0123456789"
	client, served := verdictHostedServer(t, `{"probabilities":{"r0":0.2,"r1":0.7,"none":0.1}}`)
	history := verdictHistory(
		core.EvidenceMessage{ID: "user:task", Role: "user", Text: "Task"},
		core.EvidenceMessage{ID: "agent:one", Role: "assistant", Text: "Pushed with GH_TOKEN=" + token},
		core.EvidenceMessage{ID: "agent:two", Role: "assistant", Text: "Choose?"},
	)
	request := core.Build(history)
	index, ok, err := client.locateQuestion(context.Background(), "session", &request)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || index != 1 {
		t.Fatalf("located %d %v", index, ok)
	}
	received := <-served
	if received.path != "/v1/question-locator-glide" {
		t.Fatalf("path %s", received.path)
	}
	if strings.Contains(string(received.body), token) {
		t.Fatalf("token sent: %s", received.body)
	}
	sent := acpFeaturesJSON(t, string(received.body))
	if text, _ := acpFeaturesPointer(sent, "replies"); text == nil {
		t.Fatalf("no replies: %s", received.body)
	}
	replies, _ := acpFeaturesGet(sent, "replies")
	first, _ := acpFeaturesGet(replies.([]any)[0], "text")
	if first != "Pushed with GH_TOKEN=[redacted]" {
		t.Fatalf("first reply %v", first)
	}
	want, err := acpFeaturesValue(request.State.Replies[1])
	if err != nil {
		t.Fatal(err)
	}
	if !acpFeaturesJSONEqual(replies.([]any)[1], want) {
		t.Fatalf("second reply %v, want %v", replies.([]any)[1], want)
	}
	// The hosted proxy owns the question; the request is the state alone.
	if keys := sent.(jsonvalue.Object).Keys(); len(keys) != 2 {
		t.Fatalf("request %s", received.body)
	}
}

func TestLocatorSizeRefusalIsAFailureWithoutARetry(t *testing.T) {
	client, served := verdictHostedServerWithStatus(t, "413 Payload Too Large", `{"error":"body_too_large"}`)
	var messages []core.EvidenceMessage
	for _, id := range []string{"a", "b"} {
		messages = append(messages, core.EvidenceMessage{ID: "agent:" + id, Role: "assistant", Text: "Choose?"})
	}
	history := core.DefaultContextHistory()
	history.Messages = messages
	request := core.Build(&history)
	_, _, err := client.locateQuestion(context.Background(), "session", &request)
	// The server accepts one connection; a retry would fail to connect
	// instead.
	if err == nil || !strings.Contains(err.Error(), "413") {
		t.Fatalf("error %v", err)
	}
	<-served
}

// ownProviderAnswer is one response from a provider of the user's own.
type ownProviderAnswer struct {
	status int
	body   string
}

// ownProviderServer stands in for a provider of the user's own: it records
// each request, with its Authorization header as headers, and gives the next
// of answers.
func ownProviderServer(t *testing.T, provider core.JevProvider, key string, answers ...ownProviderAnswer) (*VerdictClient, <-chan verdictRequest) {
	t.Helper()
	served := make(chan verdictRequest, len(answers))
	var next atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		index := int(next.Add(1)) - 1
		if index >= len(answers) {
			t.Errorf("unexpected request %d", index+1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		served <- verdictRequest{path: r.URL.Path, headers: r.Header.Get("Authorization"), body: body}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(answers[index].status)
		if _, err := io.WriteString(w, answers[index].body); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	client, err := verdictClientNewWithKey(VerdictSourceProvider{Launch: core.JevProviderLaunch{
		Provider: provider,
		Endpoint: server.URL + "/v1/decide",
		Model:    "test-model",
		APIKey:   key,
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return client, served
}

// openAIDecisionAnswers is System One's answers as a Decisions API response.
func openAIDecisionAnswers(t *testing.T, answers any) string {
	t.Helper()
	items := []any{}
	for _, answer := range answers.(jsonvalue.Object) {
		distribution, _ := acpFeaturesGet(answer.Value, "probabilities")
		probabilities := []any{}
		for _, probability := range distribution.(jsonvalue.Object) {
			probabilities = append(probabilities, jsonvalue.Object{
				{Key: "value", Value: probability.Key},
				{Key: "probability", Value: probability.Value},
			})
		}
		choice, _ := acpFeaturesGet(answer.Value, "choice")
		confidence, _ := acpFeaturesGet(answer.Value, "confidence")
		items = append(items, jsonvalue.Object{
			{Key: "type", Value: "choice"},
			{Key: "name", Value: answer.Key},
			{Key: "choice", Value: choice},
			{Key: "confidence", Value: confidence},
			{Key: "probabilities", Value: probabilities},
		})
	}
	encoded, err := jsonvalue.Marshal(jsonvalue.Object{{Key: "model", Value: "test-model"}, {Key: "answers", Value: items}})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// ownProviderState checks that body asks provider's wire format for the
// questions and gives back the state it carries.
func ownProviderState(t *testing.T, provider core.JevProvider, body []byte, questions json.RawMessage) any {
	t.Helper()
	sent := acpFeaturesJSON(t, string(body))
	if model, _ := acpFeaturesGet(sent, "model"); model != "test-model" {
		t.Fatalf("model %v: %s", model, body)
	}
	want := acpFeaturesJSON(t, string(questions))
	asked, _ := acpFeaturesGet(sent, "questions")
	switch provider {
	case core.JevProviderSystemOne:
		if !acpFeaturesJSONEqual(asked, want) {
			t.Fatalf("questions %v, want %v", asked, want)
		}
		state, _ := acpFeaturesGet(sent, "state")
		return state
	case core.JevProviderOpenAI:
		// The Decisions API takes a list of named questions, each with its
		// choices, and the state as text.
		list, _ := asked.([]any)
		members := want.(jsonvalue.Object)
		if len(list) != len(members) {
			t.Fatalf("%d questions, want %d: %s", len(list), len(members), body)
		}
		for index, member := range members {
			if name, _ := acpFeaturesGet(list[index], "name"); name != member.Key {
				t.Fatalf("question %d is %v, want %s", index, name, member.Key)
			}
			criteria, _ := acpFeaturesGet(member.Value, "criteria")
			choicesValue, _ := acpFeaturesGet(list[index], "choices")
			choices, _ := choicesValue.([]any)
			if len(choices) != len(criteria.(jsonvalue.Object)) {
				t.Fatalf("question %s has %d choices: %s", member.Key, len(choices), body)
			}
			for position, criterion := range criteria.(jsonvalue.Object) {
				if value, _ := acpFeaturesGet(choices[position], "value"); value != criterion.Key {
					t.Fatalf("question %s choice %d is %v, want %s", member.Key, position, value, criterion.Key)
				}
			}
		}
		input, _ := acpFeaturesGet(sent, "input")
		text, ok := input.(string)
		if !ok {
			t.Fatalf("input %v", input)
		}
		return acpFeaturesJSON(t, text)
	case core.JevProviderHosted:
	}
	t.Fatalf("no wire format for %s", provider)
	return nil
}

func TestOwnProvidersAreAskedAndAnswerInTheirOwnWireFormat(t *testing.T) {
	sample := testSamples().([]any)[0]
	turnAnswers, _ := acpFeaturesGet(sample, "answers")
	want, err := core.ProbabilitiesParse(sample)
	if err != nil {
		t.Fatal(err)
	}
	locatorAnswers := acpFeaturesJSON(t, `{"request_reply":{"type":"choice","choice":"r1","confidence":0.7,"probabilities":{"r0":0.2,"r1":0.7,"none":0.1}}}`)
	systemOne := func(answers any) string {
		encoded, err := jsonvalue.Marshal(jsonvalue.Object{
			{Key: "model", Value: "test-model"},
			{Key: "answers", Value: answers},
			{Key: "usage", Value: jsonvalue.Object{{Key: "input_tokens", Value: int64(10)}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	// Cloudflare's REST API wraps a model's output in `result`.
	cloudflare := func(answers any) string {
		return `{"result":` + systemOne(answers) + `,"success":true,"errors":[],"messages":[]}`
	}
	for _, test := range []struct {
		name     string
		provider core.JevProvider
		answer   func(answers any) string
	}{
		{"System One", core.JevProviderSystemOne, systemOne},
		{"System One through Cloudflare's REST API", core.JevProviderSystemOne, cloudflare},
		{"OpenAI Decisions API", core.JevProviderOpenAI, func(answers any) string { return openAIDecisionAnswers(t, answers) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			const key = "test-provider-key"
			client, served := ownProviderServer(t, test.provider, key,
				ownProviderAnswer{http.StatusOK, test.answer(turnAnswers)},
				ownProviderAnswer{http.StatusOK, test.answer(locatorAnswers)})

			evidence := verdictEvidence()
			evidence.Phase = core.TurnPhaseReplied
			evidence.Authorization = verdictHistory(
				core.EvidenceMessage{ID: "user:task", Role: "user", Text: "Implement the requested feature"},
				core.EvidenceMessage{ID: "agent:report", Role: "assistant", Text: "Done; the tests pass."},
			)
			facts := core.DefaultActivityFacts()
			got, err := client.askGlideTurn(context.Background(), &evidence, *evidence.Authorization, &facts, 0)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("probabilities %+v, want %+v", got, want)
			}
			request := <-served
			// The endpoint is the whole URL; no hosted route is added to it.
			if request.path != "/v1/decide" || request.headers != "Bearer "+key {
				t.Fatalf("path %s, authorization %q", request.path, request.headers)
			}
			projected, err := project(&evidence, *evidence.Authorization, &facts, 0)
			if err != nil {
				t.Fatal(err)
			}
			wantState, err := acpFeaturesValue(projected)
			if err != nil {
				t.Fatal(err)
			}
			if state := ownProviderState(t, test.provider, request.body, json.RawMessage(core.Questions)); !acpFeaturesJSONEqual(state, wantState) {
				t.Fatalf("state %v, want %v", state, wantState)
			}

			locate := core.Build(verdictHistory(
				core.EvidenceMessage{ID: "user:task", Role: "user", Text: "Task"},
				core.EvidenceMessage{ID: "agent:one", Role: "assistant", Text: "Pushed the branch."},
				core.EvidenceMessage{ID: "agent:two", Role: "assistant", Text: "Choose?"},
			))
			index, ok, err := client.locateQuestion(context.Background(), "session", &locate)
			if err != nil {
				t.Fatal(err)
			}
			if !ok || index != 1 {
				t.Fatalf("located %d %v", index, ok)
			}
			request = <-served
			state := ownProviderState(t, test.provider, request.body, core.QuestionLocatorQuestions(2))
			if replies, _ := acpFeaturesGet(state, "replies"); len(replies.([]any)) != 2 {
				t.Fatalf("state %v", state)
			}
		})
	}
}

func TestOwnProviderShrinksAfterAContextRefusalAndKeepsItsKeyOutOfTheError(t *testing.T) {
	const key = "test-provider-key-0123456789"
	client, served := ownProviderServer(t, core.JevProviderOpenAI, key,
		ownProviderAnswer{http.StatusBadRequest, `{"error":{"message":"Input exceeds the context window.","type":"invalid_request_error","param":"input","code":"context_length_exceeded"}}`},
		ownProviderAnswer{http.StatusUnauthorized, `{"error":{"message":"Incorrect API key provided: ` + key + `.","type":"invalid_request_error","code":"invalid_api_key"}}`})
	evidence := verdictEvidence()
	evidence.Phase = core.TurnPhaseReplied
	evidence.Authorization = verdictHistory(
		core.EvidenceMessage{ID: "user:first", Role: "user", Text: "First instruction"},
		core.EvidenceMessage{ID: "agent:progress", Role: "assistant", Text: strings.Repeat("Progress. ", 2000)},
		core.EvidenceMessage{ID: "user:second", Role: "user", Text: "Second instruction"},
		core.EvidenceMessage{ID: "agent:report", Role: "assistant", Text: "Report"},
	)
	facts := core.DefaultActivityFacts()
	_, err := client.askGlideTurn(context.Background(), &evidence, *evidence.Authorization, &facts, 0)
	if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), key) {
		t.Fatalf("error %v", err)
	}
	first, second := <-served, <-served
	if len(second.body) >= len(first.body) {
		t.Fatalf("retry of %d bytes after %d", len(second.body), len(first.body))
	}
}

func TestHostedTurnKeepsLegacyBodyAndAcceptsEarlierProxyVerdict(t *testing.T) {
	sample := testSamples().([]any)[0]
	body, err := jsonvalue.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	client, served := verdictHostedServer(t, string(body))
	evidence := verdictEvidence()
	evidence.Phase = core.TurnPhaseReplied
	evidence.TurnReplyCount = new(2)
	history := verdictHistory(
		core.EvidenceMessage{ID: "user:task", Role: "user", Text: "What changed?"},
		core.EvidenceMessage{ID: "agent:one", Role: "assistant", Text: "The queue drained."},
		core.EvidenceMessage{ID: "agent:two", Role: "assistant", Text: "Do you want the timings?"},
	)
	facts := core.DefaultActivityFacts()
	got, err := client.askGlideTurn(t.Context(), &evidence, *history, &facts, 0)
	if err != nil {
		t.Fatal(err)
	}
	want, err := core.ProbabilitiesParse(sample)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy verdict = %+v, want %+v, %v", got, want, err)
	}
	request := <-served
	if !strings.Contains(strings.ToLower(request.headers), "\r\nx-mj-turn-reply-count: 2\r\n") {
		t.Fatalf("missing reply count in headers: %s", request.headers)
	}
	evidence.TurnReplyCount = nil
	legacy, err := project(&evidence, *history, &facts, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !acpFeaturesJSONEqual(acpFeaturesJSON(t, string(request.body)), legacy) {
		t.Fatalf("changed hosted body: %s", request.body)
	}
}

func TestGlideResolvedRequestIsNeverUsedForControl(t *testing.T) {
	control := glideAnswer("finished", nil)
	rating := glideAnswer("await_input", nil)
	rating.Answer = &core.Distribution[core.AnswerScores]{Probabilities: core.AnswerScores{Yes: 1}}
	rating.Importance = &core.Distribution[core.ImportanceScores]{Probabilities: core.ImportanceScores{Two: 1}}
	rating.Delivery = &core.Distribution[map[string]float64]{Probabilities: map[string]float64{"r0": 1, "r1": 0}}
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var state struct {
			Authorization core.ContextHistory `json:"authorization"`
			Replies       []string            `json:"current_assistant_replies"`
			Tail          string              `json:"assistant_text_tail"`
		}
		if err := json.NewDecoder(r.Body).Decode(&state); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		result := control
		want := []string{"I will proceed."}
		header := ""
		if count.Add(1) == 2 {
			result = rating
			want = []string{"Only Windows failed. Fix it first?", "I will proceed."}
			header = "2"
		}
		_, visible := state.Authorization.LatestExchange()
		if !reflect.DeepEqual(state.Replies, want) || state.Tail != "I will proceed." || len(visible) != len(want) || r.Header.Get("X-MJ-Turn-Reply-Count") != header {
			t.Errorf("unexpected request %+v, want %v", state, want)
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"answers": result}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	client, err := newVerdictClient(VerdictSourceHosted{Endpoint: server.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	e := verdictEvidence()
	e.Phase = core.TurnPhaseReplied
	e.Authorization = verdictHistory(core.EvidenceMessage{Role: "user", ID: "user:test", Text: "What failed?"}, core.EvidenceMessage{Role: "assistant", ID: "after", Text: "I will proceed."})
	e.TurnReplyCount = new(2)
	e.BeforeInput = []core.EvidenceMessage{{Role: "assistant", ID: "before", Text: "Only Windows failed. Fix it first?"}}
	e.AssistantTextTail = "I will proceed."
	facts := core.DefaultActivityFacts()
	got, err := client.askGlideTurn(t.Context(), &e, *e.Authorization, &facts, 0)
	if err != nil {
		t.Fatal(err)
	}
	control.Answer, control.Importance, control.Delivery = rating.Answer, rating.Importance, rating.Delivery
	if !reflect.DeepEqual(got, control) || count.Load() != 2 || len(e.Authorization.Messages) != 2 {
		t.Fatalf("unfiltered control or lost rating: %+v", got)
	}
}

func TestGlideShrinkKeepsDeliveryChoicesAligned(t *testing.T) {
	history := verdictHistory(
		core.EvidenceMessage{Role: "user", ID: "old", Text: "Old topic"},
		core.EvidenceMessage{Role: "assistant", ID: "earlier", Text: "Earlier"},
		core.EvidenceMessage{Role: "user", ID: "new", Text: "What failed?"},
		core.EvidenceMessage{Role: "assistant", ID: "report", Text: strings.Repeat("Résumé", 12000)},
		core.EvidenceMessage{Role: "assistant", ID: "offer", Text: "Would you like a fix?"},
	)
	for shrink(history) {
		_, replies := history.LatestExchange()
		if len(replies) != 2 || replies[0].ID != "report" || replies[1].ID != "offer" {
			t.Fatalf("retry changed the delivery choices: %+v", replies)
		}
	}
}
