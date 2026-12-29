// Port of mj-cli/src/acp.rs: the adapter `mj acp` serves, from `serve` to the
// exit policy. The arguments, and the notes on how the protocol runtime
// differs from Rust's, are in acp.go.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	acp "github.com/BrokkAi/acp-go"
	"github.com/BrokkAi/acp-go/agent"
	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// name is the policy as `--on-exit` spells it.
func (policy exitPolicy) name() string { return string(policy) }

// acpExitTiming is how long the exit policy waits for the daemon.
//
// Suspension and destruction are answered when the daemon admits them, not
// when they finish, so the adapter watches the session to learn how each one
// ended. These bound that watch; they never cancel the daemon's work.
type acpExitTiming struct {
	// poll is how often the session is looked at.
	poll time.Duration
	// settle is how long an interrupted turn may take to stop before
	// destruction is refused. Destroying a session with a turn still running
	// would throw away work nobody has seen.
	settle time.Duration
	// finish is how long a suspension or destruction may take. A suspension
	// checkpoints the workspace, which on a large checkout over SSH takes
	// minutes.
	finish time.Duration
	// repeat is how long after a signal first arrived the same signal counts
	// as asked for again. The npm launcher (npm/launcher/mj.js) forwards the
	// signals it gets to its child, which shares its process group, so one
	// Ctrl-C reaches this process twice. The two were measured less than a
	// millisecond apart; a second leaves room for a busy machine and is
	// still short for a person who wants to stop waiting.
	repeat time.Duration
}

func defaultAcpExitTiming() acpExitTiming {
	return acpExitTiming{poll: time.Second, settle: 60 * time.Second, finish: 300 * time.Second, repeat: time.Second}
}

// acpAdapter is what the adapter needs beyond one request.
type acpAdapter struct {
	args acpArgs
	// workspace is the workspace named with `--workspace`, resolved to its
	// id when a session is created.
	workspace *string
	// supplied is the client every request goes through, when one was
	// supplied. The real adapter connects to the daemon on demand instead,
	// so that `initialize` works before the daemon has started.
	supplied *apiClient
	timing   acpExitTiming
	// termination names the signals that ask the process to stop
	// (acpTermination; a test supplies its own).
	termination func() <-chan string
	// process is the context of the adapter's own work: the creations it
	// tracks and the exit policy. It outlives the consumer.
	process context.Context
	// consumer ends when the consumer's side of the pipe does, or the
	// process is asked to stop. What a request does on the consumer's behalf
	// waits on it, because nobody is left to answer.
	consumer context.Context
	// creating tracks the session creations in flight. Each runs on its own
	// goroutine so a creation the daemon accepted is recorded even when the
	// consumer leaves before the answer arrives, and the exit policy waits
	// for them, so it never misses a session because its creation had not
	// answered yet.
	creating sync.WaitGroup

	// mu guards the three sets and refused, which are one fact each: what
	// this process has created, what it is running, what it was asked to
	// cancel, and what it refused.
	mu sync.Mutex
	// sessions are the sessions this process created. A prompt may only
	// name one of these, so an adapter instance cannot be used to drive
	// unrelated sessions that happen to live in the same daemon.
	sessions map[string]struct{}
	// active are the sessions with a turn in flight, so closing the pipe can
	// stop them.
	active map[string]struct{}
	// cancelling are the sessions the consumer asked to cancel, kept until
	// the turn that is answering them has read the request.
	cancelling map[string]struct{}
	// refused is the first refused `session/new`. An adapter that ends
	// without having created a session reports it, so a misconfigured
	// `mj acp` does not exit 0 in silence (launch finding R5-9).
	refused *string
}

func newAcpAdapter(process context.Context, args acpArgs, workspace *string, supplied *apiClient) *acpAdapter {
	return &acpAdapter{
		args:        args,
		workspace:   workspace,
		supplied:    supplied,
		timing:      defaultAcpExitTiming(),
		termination: acpTermination,
		process:     process,
		consumer:    process,
		sessions:    map[string]struct{}{},
		active:      map[string]struct{}{},
		cancelling:  map[string]struct{}{},
	}
}

// acpServe serves the Agent Client Protocol on standard input and output.
//
// Returns when the consumer closes its side of the pipe, the connection
// fails, or, under a policy other than `keep`, the process is asked to stop;
// in each case once the exit policy has been applied. The same signal sent
// again ends the wait for the policy.
func acpServe(ctx context.Context, args acpArgs, workspace *string) error {
	// The reader of this process is an editor, not a person at a terminal:
	// every error below travels in the protocol's error message and ends in
	// the editor's log, so the adapter words all of it in English, and its
	// error constructions are marked //l10n:ignore.
	speakEnglish()
	// The pipe is the protocol: a consumer that is gone must not take the
	// process down before its exit policy has run, as a write to a broken
	// standard output otherwise does. Rust's runtime ignores SIGPIPE.
	acpIgnoreBrokenPipe()
	return acpServeOn(ctx, newAcpAdapter(ctx, args, workspace, nil), acpStandardInput(), os.Stdout)
}

// acpStandardInput is standard input as a pipe the connection can close.
//
// A process's standard input is a blocking descriptor, so closing the file
// does not end a read blocked in it, and the connection waits for its reads
// when it stops: after a signal the adapter would never leave. The copy
// below is what stays blocked instead, until the process exits.
func acpStandardInput() io.ReadCloser {
	reader, writer := io.Pipe()
	go func() {
		_, err := io.Copy(writer, os.Stdin)
		_ = writer.CloseWithError(err)
	}()
	return reader
}

// acpServeOn serves the protocol over any transport.
//
// A prompt runs in the handler the runtime gives it, beside the reads of the
// connection, so the consumer's `session/cancel` reaches the adapter while
// the turn runs and the adapter notices the consumer has gone away. The
// runtime cancels a prompt's own context on `session/cancel`; the turn does
// not use it, because a cancelled turn still has to read the daemon's answer.
func acpServeOn(ctx context.Context, adapter *acpAdapter, in io.ReadCloser, out io.WriteCloser) error {
	consumer, consumerGone := context.WithCancel(ctx)
	defer consumerGone()
	adapter.consumer = consumer
	// serving ends only for a signal: input ending is how a connection
	// normally ends, and the runtime then returns nil once its handlers have.
	serving, stopServing := context.WithCancel(ctx)
	defer stopServing()
	var signals <-chan string
	if adapter.args.onExit != exitPolicyKeep {
		signals = adapter.termination()
	}
	// received is when each signal first arrived.
	received := map[string]time.Time{}
	served := make(chan error, 1)
	go func() {
		served <- agent.New(adapter).Serve(serving,
			&acpWatchedInput{ReadCloser: in, ended: consumerGone},
			&acpConsumerOutput{WriteCloser: out, gone: consumer.Done()})
	}()
	var serveErr error
	select {
	case serveErr = <-served:
	// A consumer that stops its agent with a signal instead of closing the
	// pipe gets the policy it asked for all the same. With the policy
	// `keep` there is no channel, and a signal ends the process where it
	// stands.
	case signal := <-signals:
		slog.Info("stopping on a signal", "signal", signal)
		received[signal] = time.Now()
		stopServing()
		consumerGone()
	}
	// The consumer is gone, so nothing it started can be watched or steered
	// any more: stop the turns it can no longer see. What happens to the
	// sessions themselves is the exit policy's decision.
	leaving, abandon := context.WithCancel(ctx)
	defer abandon()
	signalled := len(received) > 0
	retiring := core.Spawn(func() error {
		if signalled {
			<-served //nolint:errcheck // Serve only reports the stop above
		}
		adapter.stopActiveTurns(leaving)
		return adapter.applyExitPolicy(leaving)
	})
	for waiting := true; waiting; {
		select {
		case <-retiring.Done():
			waiting = false
		case signal := <-signals:
			// Only the same signal again, after a pause, means "stop
			// waiting". One stop can deliver several signals, and it must
			// still get its policy. Ctrl-C in a terminal interrupts the
			// consumer and this process together, and the consumer then
			// terminates its agent. Under the npm launcher the same signal
			// arrives twice (see acpExitTiming.repeat).
			first, repeated := received[signal]
			if repeated && time.Since(first) >= adapter.timing.repeat {
				if serveErr != nil {
					slog.Warn("the connection had failed before the adapter was told to exit", "error", serveErr)
				}
				return adapter.abandonedPolicy(signal)
			}
			slog.Info("still applying the exit policy after a signal", "signal", signal)
			if !repeated {
				received[signal] = time.Now()
			}
		}
	}
	retired, err := retiring.Join(ctx)
	if err != nil {
		retired = fmt.Errorf("applying the --on-exit %s policy: %w", adapter.args.onExit.name(), err) //l10n:ignore error text for the editor (see acpServe)
	}
	if serveErr != nil {
		serveErr = fmt.Errorf("serving the Agent Client Protocol on standard input and output: %w", serveErr) //l10n:ignore error text for the editor (see acpServe)
	}
	switch {
	case serveErr == nil && retired == nil:
		if refused := adapter.unansweredRefusal(); refused != nil {
			return errors.New(*refused)
		}
		return nil
	case serveErr == nil:
		return retired
	case retired == nil:
		return serveErr
	}
	// anyhow's `error.context(retired)`: the retirement is the outer text.
	return fmt.Errorf("%s: %w", retired.Error(), serveErr)
}

// acpWatchedInput is the consumer's side of the pipe. Its end, a clean one or
// not, is what tells the adapter the consumer is gone.
type acpWatchedInput struct {
	io.ReadCloser
	ended func()
}

func (input *acpWatchedInput) Read(p []byte) (int, error) {
	n, err := input.ReadCloser.Read(p)
	if err != nil {
		input.ended()
	}
	return n, err
}

// acpConsumerOutput is the adapter's side of the pipe. Rust drops the tasks
// a closed pipe leaves behind, so they never answer; here they answer with
// the refusal their abandoned wait ends in, and a consumer that has also
// stopped reading must not turn that answer into a failure of the adapter,
// which owes it nothing. A write that fails before the consumer is gone is
// still the adapter's failure.
type acpConsumerOutput struct {
	io.WriteCloser
	gone <-chan struct{}
}

func (output *acpConsumerOutput) Write(p []byte) (int, error) {
	n, err := output.WriteCloser.Write(p)
	if err == nil {
		return n, nil
	}
	select {
	case <-output.gone:
		return n, io.ErrClosedPipe
	default:
		return n, err
	}
}

// acpRefusal is the JSON-RPC error for a refused request. Its `message`
// carries the refusal itself: clients show `message`, and "Internal error"
// with the reason only in `data` told them nothing (launch finding R5-9).
func acpRefusal(err error) *acp.RPCError {
	return &acp.RPCError{Code: -32603, Message: err.Error()}
}

// Initialize answers `initialize`.
//
// This adapter speaks ACP v1 and claims no optional capability. The
// workspace, the shell, and the files belong to the session's own worker on
// its target, so there is nothing for the consumer to provide and nothing to
// advertise: a capability promised here would invite a consumer to hand over
// work this process has no business accepting.
func (a *acpAdapter) Initialize(context.Context, agent.Client, schema.InitializeRequest) (schema.InitializeResponse, error) {
	return schema.InitializeResponse{ProtocolVersion: acp.Version, AgentCapabilities: &schema.AgentCapabilities{}}, nil
}

// NewSession answers `session/new`. Provisioning can take minutes, and the
// runtime keeps reading the pipe meanwhile, so other requests and consumer
// disconnects are observed.
func (a *acpAdapter) NewSession(_ context.Context, _ agent.Client, request schema.NewSessionRequest) (schema.NewSessionResponse, error) {
	sessionID, err := a.newSession(a.consumer, request.Cwd)
	if err != nil {
		if a.consumer.Err() != nil && errors.Is(err, a.consumer.Err()) {
			// The consumer left while it waited: there is nobody to refuse.
			return schema.NewSessionResponse{}, err
		}
		a.noteRefusal(err)
		return schema.NewSessionResponse{}, acpRefusal(err)
	}
	return schema.NewSessionResponse{SessionID: schema.SessionId(sessionID)}, nil
}

// Prompt answers `session/prompt`.
func (a *acpAdapter) Prompt(_ context.Context, _ agent.Client, request schema.PromptRequest, updates agent.SessionUpdater) (schema.PromptResponse, error) {
	sessionID := string(request.SessionID)
	prompt, err := acpPromptText(request.Prompt)
	if err != nil {
		return schema.PromptResponse{}, acpRefusal(err)
	}
	notify := func(_ string, message string) error {
		err := updates.Update(schema.SessionUpdate{
			Kind: schema.SessionUpdateKindAgentMessageChunk,
			AgentMessageChunk: &schema.ContentChunk{Content: schema.ContentBlock{
				Kind: schema.ContentBlockKindText,
				Text: &schema.TextContent{Text: message},
			}},
		})
		if err != nil {
			return fmt.Errorf("send a session update: %w", err) //l10n:ignore error text for the editor (see acpServe)
		}
		return nil
	}
	stopReason, err := a.turn(a.consumer, sessionID, prompt, notify)
	if err != nil {
		return schema.PromptResponse{}, acpRefusal(err)
	}
	return schema.PromptResponse{StopReason: stopReason}, nil
}

// CancelSession handles `session/cancel`.
func (a *acpAdapter) CancelSession(_ context.Context, notification schema.CancelNotification) error {
	a.cancel(a.consumer, string(notification.SessionID))
	return nil
}

// noteRefusal remembers the first refused `session/new`.
func (a *acpAdapter) noteRefusal(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refused == nil {
		message := err.Error()
		a.refused = &message
	}
}

// unansweredRefusal is the refusal to exit with: set when a `session/new` was
// refused and no session was ever created.
func (a *acpAdapter) unansweredRefusal() *string {
	if len(a.ownedSessions()) != 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refused
}

// reachDaemon is the client for one request: the supplied one, or a
// connection to the daemon, started if need be.
func (a *acpAdapter) reachDaemon(ctx context.Context) (*apiClient, error) {
	if a.supplied != nil {
		return a.supplied, nil
	}
	client, err := apiClientConnect(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect to the Mjolnir daemon: %w", err) //l10n:ignore error text for the editor (see acpServe)
	}
	return client, nil
}

// newSession creates the Mjolnir session that one ACP session will run in.
//
// The ACP session id is the Mjolnir session id. Keeping them the same means
// a consumer's logs, `mj sessions`, and the daemon's own records all name one
// thing, which is the difference between a debuggable integration and a
// search for a mapping table.
func (a *acpAdapter) newSession(ctx context.Context, cwd string) (string, error) {
	type created struct {
		sessionID string
		client    *apiClient
		err       error
	}
	answered := make(chan created, 1)
	a.creating.Add(1)
	go func() {
		defer a.creating.Done()
		defer func() {
			if recovered := async.CapturePanic(recover()); recovered != nil {
				slog.Error("session creation task panicked", "panic", recovered.Error(), "stack", recovered.Stack)
				answered <- created{err: fmt.Errorf("the session creation task failed: %s", core.PanicMessage(recovered))} //l10n:ignore error text for the editor (see acpServe)
			}
		}()
		sessionID, client, err := a.createSession(a.process, cwd)
		answered <- created{sessionID: sessionID, client: client, err: err}
	}()
	var result created
	select {
	case result = <-answered:
	case <-ctx.Done():
		// The creation keeps running and records its session.
		return "", ctx.Err()
	}
	if result.err != nil {
		return "", result.err
	}
	// HTTP creation acknowledges admission, whereas ACP consumers prompt as
	// soon as session/new answers. Wait outside the tracked creation:
	// disconnect may drop this read-only wait, but cannot lose the id the
	// exit policy needs, even while provisioning is still in flight.
	if err := acpWaitForSessionStart(ctx, result.client, result.sessionID, 600*time.Second, 250*time.Millisecond); err != nil {
		return "", err
	}
	return result.sessionID, nil
}

// createSession is the tracked half of newSession: it asks the daemon for the
// session and records it as this adapter's.
func (a *acpAdapter) createSession(ctx context.Context, cwd string) (string, *apiClient, error) {
	client, err := a.reachDaemon(ctx)
	if err != nil {
		return "", nil, err
	}
	// The same rule `mj new` follows: a named workspace is looked up, and
	// without one the daemon picks, which it can only do when there is
	// exactly one.
	var workspaceID *string
	if a.workspace != nil {
		id, err := acpResolveWorkspace(ctx, client, *a.workspace)
		if err != nil {
			return "", nil, err
		}
		workspaceID = &id
	}
	start := acpStartRequest(&a.args, workspaceID, cwd)
	started, err := client.start(ctx, &start)
	if err != nil {
		return "", nil, fmt.Errorf("create the session: %w", nameLaunchFlags(err)) //l10n:ignore error text for the editor (see acpServe)
	}
	a.mu.Lock()
	a.sessions[started.SessionID] = struct{}{}
	a.mu.Unlock()
	if started.Notice != nil {
		if err := writeStartNotice(os.Stderr, *started.Notice); err != nil {
			slog.Warn("could not write session launch notice to stderr",
				"error", err, "session_id", started.SessionID, "notice", *started.Notice)
		}
	}
	return started.SessionID, client, nil
}

func (a *acpAdapter) owns(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, owned := a.sessions[sessionID]
	return owned
}

func (a *acpAdapter) isCancelling(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, cancelling := a.cancelling[sessionID]
	return cancelling
}

// turn runs one turn in a session this adapter created.
//
// A turn the consumer's end of the pipe abandons keeps its session in the
// active set, as Rust's dropped task does, and stopActiveTurns stops it.
func (a *acpAdapter) turn(ctx context.Context, sessionID, prompt string, notify func(sessionID, message string) error) (schema.StopReason, error) {
	if !a.owns(sessionID) {
		return "", fmt.Errorf("this adapter did not create session %s", sessionID) //l10n:ignore error text for the editor (see acpServe)
	}
	client, err := a.reachDaemon(ctx)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.active[sessionID] = struct{}{}
	a.mu.Unlock()
	stopReason, err := acpRunTurn(ctx, client, sessionID, prompt, notify, func() bool { return a.isCancelling(sessionID) })
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	a.mu.Lock()
	delete(a.active, sessionID)
	_, cancelRequested := a.cancelling[sessionID]
	delete(a.cancelling, sessionID)
	a.mu.Unlock()
	switch {
	// A turn that finished before the cancel could stop it delivered its
	// reply. Calling it cancelled would tell the consumer to discard work
	// that was done (R2-1).
	case err == nil && stopReason == schema.StopReasonEndTurn:
		return schema.StopReasonEndTurn, nil
	// The specification requires `Cancelled` for a cancelled turn even when
	// the work underneath fails while it stops. The failure is still worth
	// recording.
	case cancelRequested:
		if err != nil {
			slog.Debug("a cancelled turn also failed", "error", err, "session_id", sessionID)
		}
		return schema.StopReasonCancelled, nil
	}
	return stopReason, err
}

// cancel remembers that the consumer asked to cancel, then asks the daemon to
// stop.
func (a *acpAdapter) cancel(ctx context.Context, sessionID string) {
	// Marked first: a daemon this process cannot reach must not turn a
	// cancel into an end of turn, because the consumer asked for this.
	a.mu.Lock()
	a.cancelling[sessionID] = struct{}{}
	a.mu.Unlock()
	client, err := a.reachDaemon(ctx)
	if err != nil {
		slog.Warn("could not reach the daemon to cancel a turn", "error", err, "session_id", sessionID)
		return
	}
	acpInterrupt(ctx, client, sessionID)
}

// stopActiveTurns stops the turns the consumer can no longer see.
func (a *acpAdapter) stopActiveTurns(ctx context.Context) {
	a.mu.Lock()
	active := make([]string, 0, len(a.active))
	for sessionID := range a.active {
		active = append(active, sessionID)
	}
	a.mu.Unlock()
	if len(active) == 0 {
		return
	}
	slices.Sort(active)
	client, err := a.reachDaemon(ctx)
	if err != nil {
		slog.Warn("could not reach the daemon to stop active turns", "error", err)
		return
	}
	for _, sessionID := range active {
		acpInterrupt(ctx, client, sessionID)
	}
}

// applyExitPolicy applies the exit policy to every session this adapter
// created.
//
// The daemon is only reached when there is something to retire.
//
// Sessions are retired concurrently and independently, so one that fails does
// not keep the others alive. Every failure is reported, naming the session
// and the state it was left in.
func (a *acpAdapter) applyExitPolicy(ctx context.Context) error {
	policy := a.args.onExit
	if policy == exitPolicyKeep {
		return nil
	}
	a.creating.Wait()
	sessions := a.ownedSessions()
	if len(sessions) == 0 {
		return nil
	}
	client, err := a.reachDaemon(ctx)
	if err != nil {
		return fmt.Errorf("reach the Mjolnir daemon to %s sessions %s; they were left as they were: %w", //l10n:ignore error text for the editor (see acpServe)
			policy.name(), strings.Join(sessions, ", "), err)
	}
	outcomes := make([]error, len(sessions))
	var retiring sync.WaitGroup
	for i, sessionID := range sessions {
		retiring.Add(1)
		go func() {
			defer retiring.Done()
			defer func() {
				if recovered := async.CapturePanic(recover()); recovered != nil {
					slog.Error("session retirement task panicked", "panic", recovered.Error(), "stack", recovered.Stack)
					outcomes[i] = fmt.Errorf("a retirement task failed: %s", core.PanicMessage(recovered)) //l10n:ignore error text for the editor (see acpServe)
				}
			}()
			switch policy {
			case exitPolicyKeep:
			case exitPolicySuspend:
				outcomes[i] = acpSuspendSession(ctx, client, sessionID, a.timing)
			case exitPolicyDestroy:
				outcomes[i] = acpDestroySession(ctx, client, sessionID, a.timing)
			}
		}()
	}
	retiring.Wait()
	var failures []string
	for _, outcome := range outcomes {
		if outcome != nil {
			failures = append(failures, outcome.Error())
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("the --on-exit %s policy did not complete: %s", policy.name(), strings.Join(failures, "; ")) //l10n:ignore error text for the editor (see acpServe)
}

// abandonedPolicy is how the adapter ends when signal was repeated before the
// exit policy had been applied.
func (a *acpAdapter) abandonedPolicy(signal string) error {
	left := "a session that was still being created may be left running"
	if sessions := a.ownedSessions(); len(sessions) > 0 {
		left = "these sessions may still be running: " + strings.Join(sessions, ", ")
	}
	slog.Warn("exiting before the exit policy completed", "signal", signal, "policy", a.args.onExit.name())
	return &forcedExit{message: fmt.Sprintf("a repeated %s signal ended the adapter before the --on-exit %s policy completed; %s",
		signal, a.args.onExit.name(), left)}
}

// ownedSessions is the sessions this adapter created, in order.
func (a *acpAdapter) ownedSessions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	sessions := make([]string, 0, len(a.sessions))
	for sessionID := range a.sessions {
		sessions = append(sessions, sessionID)
	}
	slices.Sort(sessions)
	return sessions
}

// acpResolveWorkspace is the id of the workspace a name selects, read the way
// `mj new --workspace` reads it: a name is unique regardless of case.
func acpResolveWorkspace(ctx context.Context, client *apiClient, name string) (string, error) {
	wanted := strings.ToLower(strings.TrimSpace(name))
	listed, err := client.workspaces(ctx)
	if err != nil {
		return "", fmt.Errorf("list the workspaces: %w", err) //l10n:ignore error text for the editor (see acpServe)
	}
	for _, workspace := range listed.Workspaces {
		if strings.ToLower(workspace.Name) == wanted {
			return workspace.ID, nil
		}
	}
	return "", unknownWorkspace(name, listed.Workspaces)
}

// acpInterrupt asks the daemon to stop one session's turn.
//
// An interruption that fails is logged rather than raised: the consumer has
// already been told its turn was cancelled, and a failure here changes what
// the daemon is doing, not what the consumer was promised.
func acpInterrupt(ctx context.Context, client *apiClient, sessionID string) {
	if err := client.interruptTurn(ctx, sessionID); err != nil {
		slog.Warn("could not interrupt a turn", "error", err, "session_id", sessionID)
	}
}

// acpSuspendSession suspends one session and waits until the daemon says how
// that ended.
//
// A session that is already suspended is left alone. A suspension that fails
// leaves the session live, and the daemon records why on it; that reason is
// what the consumer is told.
func acpSuspendSession(ctx context.Context, client *apiClient, sessionID string, timing acpExitTiming) error {
	session, err := acpLook(ctx, client, sessionID)
	if err != nil {
		return err
	}
	if session == nil {
		return fmt.Errorf("session %s no longer exists, so it could not be suspended", sessionID) //l10n:ignore error text for the editor (see acpServe)
	}
	if session.Lifecycle == sessionruntime.ViewerLifecycleCategorySuspended {
		return nil
	}
	// Untracked files and in-progress operations are never discarded on a
	// person's behalf: the daemon refuses, and the session stays live for a
	// person to handle.
	accepted, err := client.suspend(ctx, sessionID, &core.SuspendConsent{})
	if err != nil {
		return fmt.Errorf("suspend session %s; it was left %s, and `%s` retries: %w", //l10n:ignore error text for the editor (see acpServe)
			sessionID, session.State, core.MjCommand("suspend --session "+sessionID), err)
	}
	if accepted.Warning != nil {
		slog.Warn("suspending a session that has sub-agents at work", "session_id", sessionID, "warning", *accepted.Warning)
	}
	progress := acpProgressSince(session)
	return acpWatch(ctx, client, sessionID, timing, timing.finish, "suspend", func(session *server.ApiSession) acpVerdict {
		if session == nil {
			return acpVerdictFailed("it no longer exists")
		}
		if progress.notTakenUp(session) {
			return acpVerdictPending
		}
		switch session.Lifecycle {
		case sessionruntime.ViewerLifecycleCategorySuspended:
			return acpVerdictDone
		case sessionruntime.ViewerLifecycleCategoryFailed:
			return acpVerdictFailed(fmt.Sprintf("it ended %s%s", session.State, acpReason(session)))
		case sessionruntime.ViewerLifecycleCategorySuspending:
			return acpVerdictPending
		case sessionruntime.ViewerLifecycleCategoryLive, sessionruntime.ViewerLifecycleCategoryStarting:
			if failure := acpLifecycleFailure(session); failure != nil {
				return acpVerdictFailed(fmt.Sprintf("%s; it is still %s, and `%s` retries",
					*failure, session.State, core.MjCommand("suspend --session "+sessionID)))
			}
			// The daemon has not taken the suspension up yet.
			return acpVerdictPending
		}
		return acpVerdictFailed(fmt.Sprintf("it is in the unknown lifecycle %q", session.Lifecycle))
	})
}

// acpDestroySession destroys one session once its turn has stopped, and waits
// until it is gone.
//
// Destruction is refused, not forced, when an interrupted turn does not stop
// in time: the session is then left live for a person to inspect, rather than
// removed with work nobody has seen.
func acpDestroySession(ctx context.Context, client *apiClient, sessionID string, timing acpExitTiming) error {
	settled := acpWatch(ctx, client, sessionID, timing, timing.settle, "stop the turn of", func(session *server.ApiSession) acpVerdict {
		if session == nil {
			return acpVerdictDone
		}
		switch session.Lifecycle {
		case sessionruntime.ViewerLifecycleCategoryLive:
			if session.ChatPhase == server.ViewerChatPhaseRunning {
				return acpVerdictPending
			}
			return acpVerdictDone
		// A close someone else started owns the session until it ends.
		case sessionruntime.ViewerLifecycleCategorySuspending:
			return acpVerdictPending
		// Provisioning is cancelled by the destruction itself, and nothing
		// runs in a suspended or failed session.
		case sessionruntime.ViewerLifecycleCategoryStarting,
			sessionruntime.ViewerLifecycleCategorySuspended,
			sessionruntime.ViewerLifecycleCategoryFailed:
			return acpVerdictDone
		}
		return acpVerdictFailed(fmt.Sprintf("it is in the unknown lifecycle %q", session.Lifecycle))
	})
	if settled != nil {
		return fmt.Errorf("%s; it was not destroyed, and `%s` removes it", settled.Error(), core.MjCommand("destroy --session "+sessionID)) //l10n:ignore error text for the editor (see acpServe)
	}
	before, err := acpLook(ctx, client, sessionID)
	if err != nil {
		return err
	}
	if before == nil {
		return nil
	}
	if err := client.destroy(ctx, sessionID); err != nil {
		return fmt.Errorf("destroy session %s; it was left as it was, and `%s` retries: %w", //l10n:ignore error text for the editor (see acpServe)
			sessionID, core.MjCommand("destroy --session "+sessionID), err)
	}
	progress := acpProgressSince(before)
	return acpWatch(ctx, client, sessionID, timing, timing.finish, "destroy", func(session *server.ApiSession) acpVerdict {
		if session == nil {
			return acpVerdictDone
		}
		if progress.notTakenUp(session) {
			return acpVerdictPending
		}
		switch session.Lifecycle {
		case sessionruntime.ViewerLifecycleCategoryFailed:
			return acpVerdictFailed(fmt.Sprintf("it ended %s%s", session.State, acpReason(session)))
		case sessionruntime.ViewerLifecycleCategorySuspending:
			return acpVerdictPending
		case sessionruntime.ViewerLifecycleCategoryLive,
			sessionruntime.ViewerLifecycleCategoryStarting,
			sessionruntime.ViewerLifecycleCategorySuspended:
			if failure := acpLifecycleFailure(session); failure != nil {
				return acpVerdictFailed(fmt.Sprintf("%s; it is still %s, and `%s` retries",
					*failure, session.State, core.MjCommand("destroy --session "+sessionID)))
			}
			// The daemon has not taken the destruction up yet.
			return acpVerdictPending
		}
		return acpVerdictFailed(fmt.Sprintf("it is in the unknown lifecycle %q", session.Lifecycle))
	})
}

// acpProgress is whether the daemon has taken up a suspension or destruction
// it admitted.
//
// The daemon answers before the operation changes the session, so the first
// looks after can still show the state it was asked about, including a failed
// state or a failure an earlier operation recorded. Until the session moves
// on from that, neither is this operation's outcome.
type acpProgress struct {
	before  *server.ApiSession
	takenUp bool
}

func acpProgressSince(before *server.ApiSession) *acpProgress {
	return &acpProgress{before: before}
}

func (p *acpProgress) notTakenUp(session *server.ApiSession) bool {
	if p.takenUp {
		return false
	}
	if session.Lifecycle == p.before.Lifecycle && acpSameError(session.Error, p.before.Error) {
		return true
	}
	p.takenUp = true
	return false
}

func acpSameError(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// acpVerdict is what one look at a session says about the operation being
// watched.
type acpVerdict struct {
	kind acpVerdictKind
	// why is what failed, for acpVerdictFailed.
	why string
}

type acpVerdictKind int

const (
	acpVerdictKindPending acpVerdictKind = iota
	acpVerdictKindDone
	acpVerdictKindFailed
)

var (
	acpVerdictPending = acpVerdict{kind: acpVerdictKindPending}
	acpVerdictDone    = acpVerdict{kind: acpVerdictKindDone}
)

func acpVerdictFailed(why string) acpVerdict {
	return acpVerdict{kind: acpVerdictKindFailed, why: why}
}

// acpWatch looks at a session until judge says the operation ended, or
// `within` passes. Running out of time is a failure: the daemon may still
// finish, but the adapter cannot say that it did.
func acpWatch(
	ctx context.Context,
	client *apiClient,
	sessionID string,
	timing acpExitTiming,
	within time.Duration,
	operation string,
	judge func(*server.ApiSession) acpVerdict,
) error {
	deadline := time.Now().Add(within)
	for {
		session, err := acpLook(ctx, client, sessionID)
		if err != nil {
			return err
		}
		switch verdict := judge(session); verdict.kind {
		case acpVerdictKindDone:
			return nil
		case acpVerdictKindFailed:
			return fmt.Errorf("could not %s session %s: %s", operation, sessionID, verdict.why) //l10n:ignore error text for the editor (see acpServe)
		case acpVerdictKindPending:
		}
		if !time.Now().Before(deadline) {
			last := "gone"
			if session != nil {
				last = session.State + acpReason(session)
			}
			return fmt.Errorf("could not %s session %s within %ds; it was last %s, and `%s` shows whether the daemon finished", //l10n:ignore error text for the editor (see acpServe)
				operation, sessionID, int64(within/time.Second), last, core.MjCommand("sessions --session "+sessionID))
		}
		if err := sleepContext(ctx, timing.poll); err != nil {
			return err
		}
	}
}

func acpLook(ctx context.Context, client *apiClient, sessionID string) (*server.ApiSession, error) {
	session, err := client.sessionIfKnown(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("look up session %s: %w", sessionID, err) //l10n:ignore error text for the editor (see acpServe)
	}
	return session, nil
}

// errAcpDeadlineElapsed is Rust's `tokio::time::error::Elapsed`.
var errAcpDeadlineElapsed = errors.New("deadline has elapsed") //l10n:ignore error text for the editor (see acpServe)

// acpWaitForSessionStart finishes ACP session/new only when the worker has
// attached and the daemon's creation operation has finished. A durable
// running record alone is not readiness; IsIdle also requires a live worker
// and no lifecycle operation.
func acpWaitForSessionStart(ctx context.Context, client *apiClient, sessionID string, timeout, poll time.Duration) error {
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := func() error {
		for {
			session, err := acpLook(bounded, client, sessionID)
			if err != nil {
				return err
			}
			if session == nil {
				return fmt.Errorf("session %s disappeared while starting", sessionID) //l10n:ignore error text for the editor (see acpServe)
			}
			switch session.Lifecycle {
			case sessionruntime.ViewerLifecycleCategoryFailed,
				sessionruntime.ViewerLifecycleCategorySuspending,
				sessionruntime.ViewerLifecycleCategorySuspended:
				return fmt.Errorf("session %s did not start: %s%s", sessionID, session.State, acpReason(session)) //l10n:ignore error text for the editor (see acpServe)
			case sessionruntime.ViewerLifecycleCategoryLive:
				if session.IsIdle {
					return nil
				}
			case sessionruntime.ViewerLifecycleCategoryStarting:
			default:
				return fmt.Errorf("session %s did not start: it is in the unknown lifecycle %q", sessionID, session.Lifecycle) //l10n:ignore error text for the editor (see acpServe)
			}
			if err := sleepContext(bounded, poll); err != nil {
				return err
			}
		}
	}()
	if err != nil && ctx.Err() != nil {
		// The waiter was dropped, not out of time: say nothing more.
		return ctx.Err()
	}
	if err != nil && bounded.Err() != nil {
		// Time ran out, whichever step it ran out in.
		return fmt.Errorf("session %s did not become ready within %d seconds; inspect it with `%s`: %w", //l10n:ignore error text for the editor (see acpServe)
			sessionID, int64(timeout/time.Second), core.MjCommand("sessions --session "+sessionID), errAcpDeadlineElapsed)
	}
	return err
}

// acpLifecycleFailure is the sentence a failed suspension or destruction
// recorded on the session.
func acpLifecycleFailure(session *server.ApiSession) *string {
	if session.Error != nil && session.ErrorKind.Public() {
		return session.Error
	}
	return nil
}

func acpReason(session *server.ApiSession) string {
	if session.Error == nil {
		return ""
	}
	return " (" + *session.Error + ")"
}

// acpRunTurn runs one turn and reports how it ended.
//
// The final message is emitted through notify before this returns, so a
// consumer that reads only updates still sees the answer, and the stop reason
// never claims success for a turn that failed.
func acpRunTurn(
	ctx context.Context,
	client *apiClient,
	sessionID, prompt string,
	notify func(sessionID, message string) error,
	cancelled func() bool,
) (schema.StopReason, error) {
	accepted, err := client.prompt(ctx, sessionID, prompt)
	if err != nil {
		return "", fmt.Errorf("submit the prompt: %w", err) //l10n:ignore error text for the editor (see acpServe)
	}
	waitRequest := sessionruntime.WaitRequest{
		// Ask to be told about a structured input request rather than
		// waiting for an answer that will never come: the consumer is a
		// program, and this adapter has no one to ask.
		ReturnOnInput: true,
		TurnID:        &accepted.TurnID,
		TimeoutSecs:   nil,
	}
	waited, err := acpInterruptOnceCancelled(ctx, client, sessionID, func(ctx context.Context) (server.WaitResponse, error) {
		return client.wait(ctx, sessionID, &waitRequest)
	}, cancelled)
	if err != nil {
		return "", fmt.Errorf("wait for the turn: %w", err) //l10n:ignore error text for the editor (see acpServe)
	}
	if pending := acpPendingInput(&waited); pending != nil {
		// End the turn instead of leaving the session waiting for a person.
		// The reason travels as an error rather than a stop reason because
		// the protocol gives a refusal nowhere to carry its explanation, and
		// a consumer that cannot see why its turn stopped has gained
		// nothing.
		acpInterrupt(ctx, client, sessionID)
		return "", fmt.Errorf("this session is waiting for input a program cannot provide: %s", *pending) //l10n:ignore error text for the editor (see acpServe)
	}
	if waited.FinalMessage != nil && strings.TrimSpace(*waited.FinalMessage) != "" {
		if err := notify(sessionID, *waited.FinalMessage); err != nil {
			return "", err
		}
	}
	// A turn that ended for any reason other than success is a refusal,
	// never an end of turn: a consumer that treats `EndTurn` as success would
	// otherwise accept a failed or quota-limited run as a finished one.
	switch waited.Outcome {
	case sessionruntime.WaitOutcomeFinished:
		return schema.StopReasonEndTurn, nil
	case sessionruntime.WaitOutcomeCancelled:
		return schema.StopReasonCancelled, nil
	// Input required is normally answered above, with the request named. Kept
	// so the mapping stays total if a wait ever reports input without a
	// pending request.
	case sessionruntime.WaitOutcomeInputRequired,
		sessionruntime.WaitOutcomeError,
		sessionruntime.WaitOutcomeQuotaLimit,
		sessionruntime.WaitOutcomeTimeout,
		sessionruntime.WaitOutcomeStopped:
		return schema.StopReasonRefusal, nil
	}
	panic(fmt.Sprintf("unclassified WaitOutcome %v", waited.Outcome))
}

// acpInterruptRetryInterval is how often a cancelled turn's interrupt is sent
// again while the daemon refuses it.
const acpInterruptRetryInterval = 250 * time.Millisecond

// acpInterruptOnceCancelled waits for a turn, stopping it once the consumer
// has cancelled it.
//
// A cancel can reach the daemon before there is a turn to stop: while the
// daemon still holds the prompt for a session that is starting, or before the
// turn the prompt became is visible. The daemon refuses that interrupt, so it
// is sent again until the daemon takes one or the turn ends on its own
// (R2-1).
func acpInterruptOnceCancelled[T any](
	ctx context.Context,
	client *apiClient,
	sessionID string,
	wait func(context.Context) (T, error),
	cancelled func() bool,
) (T, error) {
	type result struct {
		value T
		err   error
	}
	// A cancel that arrived while the prompt was being submitted is sent
	// before the wait starts.
	taken := cancelled() && acpInterruptTaken(ctx, client, sessionID)
	waitCtx, abandon := context.WithCancel(ctx)
	defer abandon()
	done := make(chan result, 1)
	go func() {
		value, err := wait(waitCtx)
		done <- result{value, err}
	}()
	// The next attempt comes a full interval after the last one ended, so a
	// slow interrupt never makes up the ticks it missed.
	retry := time.NewTimer(acpInterruptRetryInterval)
	defer retry.Stop()
	for {
		var retryTick <-chan time.Time
		if !taken {
			retryTick = retry.C
		}
		select {
		case finished := <-done:
			return finished.value, finished.err
		case <-retryTick:
			taken = cancelled() && acpInterruptTaken(ctx, client, sessionID)
			retry.Reset(acpInterruptRetryInterval)
		}
	}
}

// acpInterruptTaken asks the daemon to stop a turn, answering whether it took
// the request.
func acpInterruptTaken(ctx context.Context, client *apiClient, sessionID string) bool {
	if err := client.interruptTurn(ctx, sessionID); err != nil {
		slog.Debug("the daemon did not take the interrupt; asking again", "error", err, "session_id", sessionID)
		return false
	}
	return true
}

// acpPendingInput is what a turn is waiting to be asked, when it is waiting
// for input.
func acpPendingInput(waited *server.WaitResponse) *string {
	if waited.Outcome != sessionruntime.WaitOutcomeInputRequired {
		return nil
	}
	message := "the session is waiting for input"
	if len(waited.PendingElicitations) != 0 {
		message = waited.PendingElicitations[0].Message
	}
	return &message
}

// acpPromptText is the text of an ACP prompt.
//
// Attachments and resource links are dropped rather than refused. A resource
// link names something in the workspace the session already runs in, so the
// agent can read it directly, and a consumer that sends one beside a text
// prompt should not have its turn rejected for it.
func acpPromptText(blocks []schema.ContentBlock) (string, error) {
	var texts []string
	for _, block := range blocks {
		if block.Kind == schema.ContentBlockKindText && block.Text != nil {
			texts = append(texts, block.Text.Text)
		}
	}
	text := strings.Join(texts, "\n")
	if strings.TrimSpace(text) == "" {
		return "", errors.New("the prompt carried no text, and this adapter forwards text prompts") //l10n:ignore error text for the editor (see acpServe)
	}
	return text, nil
}

// acpStartRequest is the session request one ACP session creation turns
// into.
func acpStartRequest(args *acpArgs, workspaceID *string, cwd string) server.StartSessionRequest {
	request := server.StartSessionRequest{
		WorkspaceID:    workspaceID,
		ProfileID:      args.profile,
		TargetID:       args.target,
		BundleID:       args.bundle,
		At:             args.at,
		Branch:         args.branch,
		Base:           args.base,
		NoLaterHistory: false,
	}
	// A managed target provisions its own workspace from the bundle. A local
	// one works in the directory the consumer is already in, which is what
	// its working directory means.
	if args.bundle == nil {
		request.ProjectDirectory = &cwd
	}
	return request
}
