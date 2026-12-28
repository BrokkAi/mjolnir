// Port of mj-daemon/src/daemon/terminal_streams.rs.

package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Rust: `TerminalStreams::terminal_runtime_changes`.
func (r *RuntimeState) TerminalRuntimeChanges(ctx context.Context, request client.RuntimeChangesRequest) (wiretypes.RuntimeFrame, error) {
	parents := make(map[string]struct{}, len(request.SubagentParents))
	for _, parent := range request.SubagentParents {
		parents[parent] = struct{}{}
	}
	return r.runtimeChangesForSubagentParents(ctx, request.Cursor, request.Wait, parents)
}

// Rust: `TerminalStreams::terminal_adopt_recovery`.
func (r *RuntimeState) TerminalAdoptRecovery(request client.RecoveryAdoptionRequest, localizer l10n.Localizer, shutdown context.Context, upgradeGate *core.Gate) server.TerminalStream {
	token, cancelToken := context.WithCancel(shutdown)
	control := adoptionCancellation{token: token, cancelToken: cancelToken, processes: new(atomic.Bool)}
	tx, rx := async.NewMpsc[*ndjsonLineLine](1)
	workControl := control
	goLogged("recovery adoption", func() {
		// A drain or a cancelled stream stops the adoption's processes; the
		// work itself always runs to its end, so the controller settles what
		// it started. The waiter ends with the work, and cancels nothing then.
		finished, workDone := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			workControl.cancelWhenStopping(finished, upgradeGate)
		}()
		r.streamAdoption(context.Background(), request, localizer, tx, &workControl)
		workDone()
		<-stopped
	})
	return &adoptionStream{rx: rx, guard: adoptionStreamGuard{value: control}}
}

// adoptionStream is the NDJSON body of a recovery adoption: it reads what the
// adoption queued until the stream's own cancellation, and dropping it
// cancels the adoption (Rust's `stream::unfold` over the receiver and an
// `AdoptionStreamGuard`).
//
// Rust hands Hyper a `Bytes` that fires its acknowledgement when the last clone
// is dropped. A Go writer holds a chunk only between two calls to Next, so the
// line handed out last is released when the writer comes back for more or the
// stream is closed.
type adoptionStream struct {
	rx    *async.MpscReceiver[*ndjsonLineLine]
	guard adoptionStreamGuard
	mu    sync.Mutex
	// pending is the line handed out last.
	pending *ndjsonLineLine
}

func (s *adoptionStream) releasePending() {
	s.mu.Lock()
	pending := s.pending
	s.pending = nil
	s.mu.Unlock()
	if pending != nil {
		pending.acknowledged.Drop()
	}
}

func (s *adoptionStream) Next(ctx context.Context) (server.TerminalChunk, bool) {
	s.releasePending()
	token := s.guard.value.token
	if token.Err() != nil {
		return server.TerminalChunk{}, false
	}
	waitCtx, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	defer context.AfterFunc(token, stopWaiting)()
	line, ok := s.rx.Recv(waitCtx)
	if !ok {
		return server.TerminalChunk{}, false
	}
	s.mu.Lock()
	s.pending = line
	s.mu.Unlock()
	return server.TerminalChunk{Bytes: line.AsRef(), Err: line.err}, true
}

func (s *adoptionStream) Close() {
	s.guard.Drop()
	s.rx.Close()
	s.releasePending()
	// Dropping the receiver drops what it still holds, and each line's
	// acknowledgement with it.
	for {
		line, ok, _ := s.rx.TryRecv()
		if !ok {
			return
		}
		line.acknowledged.Drop()
	}
}

// Rust: `TerminalStreams::terminal_open_login`.
func (r *RuntimeState) TerminalOpenLogin(request client.LoginTerminalRequest, shutdown context.Context) (string, server.TerminalStream, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	profile, err := config.NamedProfile(request.ProfileID)
	if err != nil {
		return "", nil, err
	}
	executable, err := os.Executable()
	if err != nil {
		// The handler's caller makes the failure from this error, so it is
		// logged with the request's context.
		return "", nil, fmt.Errorf("locate daemon login executable: %w", err)
	}
	var arguments []string
	if instance, ok := core.InstanceName(); ok {
		arguments = append(arguments, "--instance", instance)
	}
	arguments = append(arguments, "login", "--daemon-local", "--profile", request.ProfileID)
	command := exec.Command(executable, arguments...)
	// The command starts from this process's environment, as portable_pty's
	// builder does.
	host := core.ThisMachineOS()
	overrides := core.LayerEnvironmentForTarget(nil, host, profile.Environment.Resolved(host), map[string]string{
		"MJ_LOGIN_TERMINAL": "1",
		"MJ_CONFIG_DIR":     core.CurrentConfigLayout().Root(),
		"MJ_DATA_DIR":       core.CurrentDataLayout().Root(),
	})
	command.Env = core.ChildEnvironmentForTarget(os.Environ(), overrides, nil, host)
	id, stream, err := r.openLoginStream(command, request.Cols, request.Rows, shutdown)
	if err != nil {
		return "", nil, err
	}
	return id, stream, nil
}

// Rust: `TerminalStreams::terminal_send_login_input`.
func (r *RuntimeState) TerminalSendLoginInput(ctx context.Context, id string, input client.TerminalInput) error {
	terminals := r.loginTerminals.Lock()
	entry, found := (*terminals)[id]
	r.loginTerminals.Unlock()
	if !found || entry.cancellation.Err() != nil {
		return server.ApiFailureNotFoundf("login terminal has closed")
	}
	select {
	case <-entry.cancellation.Done():
		return server.ApiFailureNotFoundf("login terminal has closed")
	case <-entry.closed:
		return server.ApiFailureNotFoundf("login terminal has closed")
	case entry.input <- input:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type loginInput struct {
	input chan<- client.TerminalInput
	// closed is closed once the runner has stopped reading input, which is
	// when Rust's receiver is dropped and a send fails.
	closed       <-chan struct{}
	cancellation context.Context
}

type loginRegistration struct {
	state        *RuntimeState
	id           string
	cancellation context.Context
	cancel       context.CancelFunc
}

func (l *loginRegistration) remove() {
	terminals := l.state.loginTerminals.Lock()
	delete(*terminals, l.id)
	l.state.loginTerminals.Unlock()
}

func (r *RuntimeState) openLoginStream(command *exec.Cmd, cols uint16, rows uint16, shutdown context.Context) (string, server.TerminalStream, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", nil, fmt.Errorf("generate login terminal ID: %v", err)
	}
	id := core.LowerHex(random)
	input := make(chan client.TerminalInput, 1)
	output := make(chan client.TerminalOutput, 1)
	inputClosed := make(chan struct{})
	outputClosed := make(chan struct{})
	cancellation, cancel := context.WithCancel(shutdown)
	terminals := r.loginTerminals.Lock()
	(*terminals)[id] = loginInput{input: input, closed: inputClosed, cancellation: cancellation}
	r.loginTerminals.Unlock()
	registration := &loginRegistration{state: r, id: id, cancellation: cancellation, cancel: cancel}
	goLogged("login terminal", func() {
		// Cancellation removes the entry at once, while the runner winds down.
		defer context.AfterFunc(cancellation, registration.remove)()
		err := accounts.LoginTerminalServeChannels(cancellation, input, output, outputClosed, command, cols, rows)
		close(inputClosed)
		registration.remove()
		if err != nil {
			slog.Warn("login terminal runner failed", "error", err)
			select {
			case output <- client.TerminalOutputFailed{Message: errorChainText(err)}:
			case <-outputClosed:
			}
		}
		// The runner held the last sender: the stream ends once what is
		// queued has been read.
		close(output)
	})
	// The body alone owns cancellation on disconnect. The runner also
	// removes the input entry on exit or shutdown even if output is stalled.
	return id, &loginStream{
		output:       output,
		outputClosed: outputClosed,
		guard:        loginStreamGuard{value: registration},
	}, nil
}

// loginStream is the NDJSON body of a login terminal (Rust's `stream::unfold`
// over the output receiver and a `LoginStreamGuard`).
type loginStream struct {
	output       <-chan client.TerminalOutput
	outputClosed chan struct{}
	closeOutput  sync.Once
	guard        loginStreamGuard
}

func (s *loginStream) Next(ctx context.Context) (server.TerminalChunk, bool) {
	cancellation := s.guard.value.cancellation
	if cancellation.Err() != nil {
		return server.TerminalChunk{}, false
	}
	select {
	case <-ctx.Done():
		return server.TerminalChunk{}, false
	case <-cancellation.Done():
		return server.TerminalChunk{}, false
	case frame, ok := <-s.output:
		if !ok {
			return server.TerminalChunk{}, false
		}
		line := ndjsonLine(frame, nil)
		return server.TerminalChunk{Bytes: line.AsRef(), Err: line.err}, true
	}
}

func (s *loginStream) Close() {
	s.guard.Drop()
	// The receiver is dropped: the runner stops forwarding output.
	s.closeOutput.Do(func() { close(s.outputClosed) })
}

func (r *RuntimeState) streamAdoption(ctx context.Context, request client.RecoveryAdoptionRequest, localizer l10n.Localizer, output async.MpscSender[*ndjsonLineLine], cancellation *adoptionCancellation) {
	progress, waiting := async.NewWatch[*[]l10n.Message](nil)
	defer waiting.Close()
	installed, installation := async.NewOneshot[controller.AdoptionPublication]()
	defer installation.Drop()
	var chosen atomic.Pointer[string]
	control := controller.AdoptionControl{
		Cancelled:     cancellation.token,
		Progress:      progress,
		Installed:     installed,
		LifecycleGate: r.sessionGate(),
		Chosen:        &chosen,
	}
	executor := core.NewCancellableProcessExecutor(cancellation.processes)
	workRequest := request
	work := spawnAdoptionOperation(func(ctx context.Context) (controller.AdoptionOutcome, error) {
		type loadedController struct {
			controller controller.Controller
			err        error
		}
		loaded, err := core.SpawnBlocking(func() loadedController {
			loaded, err := controller.ControllerLoad()
			return loadedController{controller: loaded, err: err}
		}).Join(ctx)
		if err != nil {
			return controller.AdoptionOutcome{}, l10n.NewError("load adoption controller task: %s", err)
		}
		if loaded.err != nil {
			return controller.AdoptionOutcome{}, loaded.err
		}
		outcome := loaded.controller.AdoptOrphanWorkerControlled(ctx, &workRequest, executor, control)
		refreshRuntimeController(ctx, r)
		return outcome, nil
	})

	// The installation and the waiting blockers arrive on their own
	// receivers; each is read by one goroutine that the loop joins.
	bridges, stopBridges := context.WithCancel(ctx)
	var bridging sync.WaitGroup
	type installEvent struct {
		publication controller.AdoptionPublication
		err         error
	}
	installEvents := make(chan installEvent, 1)
	bridging.Add(1)
	go func() {
		defer bridging.Done()
		publication, err := installation.Recv(bridges)
		installEvents <- installEvent{publication: publication, err: err}
	}()
	waitingContext, stopWaiting := context.WithCancel(bridges)
	defer stopWaiting()
	waitingEvents := make(chan error)
	bridging.Add(1)
	go func() {
		defer bridging.Done()
		for {
			err := waiting.Changed(waitingContext)
			select {
			case waitingEvents <- err:
			case <-waitingContext.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	installing := true
	waitingOpen := true
	var previousBlockers *[]l10n.Message
	for finished := false; !finished; {
		// Finished work comes first, as Rust's select is biased.
		select {
		case <-work.Done():
			finished = true
			continue
		default:
		}
		var installChannel <-chan installEvent
		if installing {
			installChannel = installEvents
		}
		var waitingChannel <-chan error
		if waitingOpen {
			waitingChannel = waitingEvents
		}
		select {
		case <-work.Done():
			finished = true
		case event := <-installChannel:
			installing = false
			waitingOpen = false
			stopWaiting()
			if event.err == nil {
				refreshRuntimeController(ctx, r)
				sendAdoptionResult(ctx, output, cancellation.token,
					client.AdoptionEventInstalled{SessionID: request.SessionID, GuessedWorkspace: event.publication.GuessedWorkspace},
					&event.publication.Admission, event.publication.Acknowledged)
			}
		case err := <-waitingChannel:
			if err != nil {
				waitingOpen = false
				stopWaiting()
				continue
			}
			blockers := waiting.BorrowAndUpdate()
			if blockersEqual(blockers, previousBlockers) || cancellation.token.Err() != nil {
				continue
			}
			previousBlockers = blockers
			if blockers == nil {
				continue
			}
			advice := request
			type destroyAdvice struct {
				command string
				err     error
			}
			prepared, err := core.SpawnBlocking(func() destroyAdvice {
				command, err := controller.AdoptionDestroyCommand(advice.SessionID, advice.TargetID, chosen.Load(), advice.AllInstances)
				return destroyAdvice{command: command, err: err}
			}).Join(ctx)
			var destroyCommand *string
			switch {
			case err != nil:
				slog.Warn("adoption destroy advice task failed", "error", err)
			case prepared.err != nil:
				slog.Warn("could not prepare adoption destroy advice", "error", prepared.err)
			default:
				destroyCommand = &prepared.command
			}
			texts := make([]string, len(*blockers))
			for i, message := range *blockers {
				texts[i] = message.In(localizer)
			}
			line := ndjsonLine(client.AdoptionEventWaiting{Blockers: texts, DestroyCommand: destroyCommand}, nil)
			sendCtx, stopSending := contextEndedBy(ctx, cancellation.token)
			if output.Send(sendCtx, line) != nil {
				line.acknowledged.Drop()
			}
			stopSending()
		}
	}
	stopBridges()
	bridging.Wait()
	// A publication the loop never took is dropped, which releases what it holds.
	releasePublication := func(publication *controller.AdoptionPublication) {
		publication.Admission.Release()
		publication.Acknowledged.Drop()
	}
	select {
	case event := <-installEvents:
		if event.err == nil {
			releasePublication(&event.publication)
		}
	default:
		if publication, pending, err := installation.TryRecv(); !pending && err == nil {
			releasePublication(&publication)
		}
	}
	outcome, joinErr := work.Join(ctx)
	var adopted controller.AdoptionOutcome
	adoptionErr := outcome.Err
	switch {
	case joinErr != nil:
		adoptionErr = l10n.NewError("adoption task failed: %s", joinErr)
	case outcome.Err == nil:
		adopted = outcome.Value
		adoptionErr = adopted.Result.Err
	}
	var event client.AdoptionEvent = client.AdoptionEventDone{}
	if adoptionErr != nil {
		// A refusal or a worded error is worded for the adopting client. An
		// error that only wraps one keeps its whole English chain, which says
		// what the inner words do not.
		text := errorChainText(adoptionErr)
		if worded, ok := adoptionErr.(l10n.Worded); ok && !worded.Words().IsZero() {
			text = worded.Words().In(localizer)
		}
		event = client.AdoptionEventFailed{Error: text}
	}
	sendAdoptionResult(ctx, output, cancellation.token, event, adopted.Admission, nil)
}

func blockersEqual(a, b *[]l10n.Message) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.EqualFunc(*a, *b, func(x, y l10n.Message) bool { return x.English() == y.English() })
}

// contextEndedBy is a context that ends with parent or with other.
func contextEndedBy(parent, other context.Context) (context.Context, context.CancelFunc) {
	merged, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(other, cancel)
	return merged, func() {
		stop()
		cancel()
	}
}

type loginStreamGuard struct {
	value *loginRegistration
}

// Rust: `Drop::drop`.
func (l *loginStreamGuard) Drop() {
	l.value.remove()
	l.value.cancel()
}

type adoptionCancellation struct {
	token context.Context
	// cancelToken cancels token.
	cancelToken context.CancelFunc
	processes   *atomic.Bool
}

func (a *adoptionCancellation) cancel() {
	a.processes.Store(true)
	a.cancelToken()
}

func (a *adoptionCancellation) cancelWhenStopping(ctx context.Context, upgradeGate *core.Gate) {
	waitCtx, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	defer context.AfterFunc(a.token, stopWaiting)()
	err := upgradeGate.WaitUntilDraining(waitCtx)
	if err != nil && ctx.Err() != nil {
		// The caller stopped waiting before either happened: nothing to stop.
		return
	}
	a.cancel()
}

type adoptionStreamGuard struct {
	value adoptionCancellation
}

// Rust: `Drop::drop`.
func (a *adoptionStreamGuard) Drop() {
	a.value.cancel()
}

// admissionHold is an adoption's admission: releasing it (Rust drops it)
// lets the accepted controller go on.
type admissionHold interface {
	Release()
}

// Hyper can stop polling the body while its socket is backpressured. The
// sender holds admission until the bytes leave Hyper's write queue or drain
// cancels the delivery, even when the body itself is no longer being polled.
func sendAdoptionResult[T admissionHold](ctx context.Context, output async.MpscSender[*ndjsonLineLine], cancellation context.Context, event client.AdoptionEvent, admission T, acknowledged *async.OneshotSender[struct{}]) {
	// However the delivery ends, the admission is released and then the
	// acknowledgement is sent, as Rust drops the pair.
	defer func() {
		admission.Release()
		delivered := acknowledge{value: acknowledged}
		delivered.Drop()
	}()
	onDrop, released := async.NewOneshot[struct{}]()
	line := ndjsonLine(event, onDrop)
	waitCtx, stopWaiting := contextEndedBy(ctx, cancellation)
	defer stopWaiting()
	if cancellation.Err() != nil || output.Send(waitCtx, line) != nil {
		// Never queued: the line is dropped here.
		line.acknowledged.Drop()
		return
	}
	// The wait ends when the line's bytes are released or the delivery is
	// cancelled; both end the delivery, so the outcome carries nothing more.
	_, _ = released.Recv(waitCtx)
}

type acknowledge struct {
	value *async.OneshotSender[struct{}]
	once  sync.Once
}

// Rust: `Drop::drop`.
func (a *acknowledge) Drop() {
	a.once.Do(func() {
		if a.value != nil {
			// The receiver may be gone; there is then nobody to tell.
			_ = a.value.Send(struct{}{})
		}
	})
}

// ndjsonLine encodes one event as a line. acknowledged, when set, is sent once
// the line's bytes have been released (Rust ties it to the last clone of the
// `Bytes`). A line that cannot be encoded carries the error.
func ndjsonLine(event any, acknowledged *async.OneshotSender[struct{}]) *ndjsonLineLine {
	line := &ndjsonLineLine{acknowledged: acknowledge{value: acknowledged}}
	bytes, err := core.SerdeJSON(event)
	if err != nil {
		// The acknowledgement drops with the failed line.
		line.acknowledged.Drop()
		line.err = err
		return line
	}
	line.bytes = append(bytes, '\n')
	return line
}

// Nested in `ndjson_line` in Rust.
type ndjsonLineLine struct {
	bytes        []byte
	err          error
	acknowledged acknowledge
}

// Rust: `impl AsRef<[u8]> for Line`, nested in `ndjson_line`.
func (l *ndjsonLineLine) AsRef() []byte {
	return l.bytes
}

// Worker quiescence is unbounded. Only the synchronous controller operations
// leave async workers; the wait must never occupy a blocking-pool thread.
func spawnAdoptionOperation[T any](operation func(ctx context.Context) (T, error)) *core.JoinHandle[async.Result[T]] {
	return core.Spawn(func() async.Result[T] {
		result := func() (result async.Result[T]) {
			defer func() {
				if p := async.CapturePanic(recover()); p != nil {
					slog.Error("adoption controller task panicked", "panic", p.Error(), "stack", p.Stack)
					result = async.Result[T]{Err: l10n.NewError("adoption controller task panicked; check session state before retrying")}
				}
			}()
			value, err := operation(context.Background())
			return async.Result[T]{Value: value, Err: err}
		}()
		if result.Err != nil {
			if errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, core.ErrOperationCancelled) || core.IsRuntimeShuttingDown(result.Err) {
				slog.Debug("adoption controller task failed", "error", errorChainText(result.Err))
			} else {
				slog.Error("adoption controller task failed", "error", errorChainText(result.Err))
			}
		}
		return result
	})
}
