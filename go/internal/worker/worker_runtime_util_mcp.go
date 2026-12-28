// Port of mj-worker/src/worker_runtime/util_mcp/mod.rs.
//
// Worker-owned utility service. Lifecycle wiring is added by the launch
// layer.

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// UtilMCPSocket is the worker socket the `mj-util` bridge forwards to.
const UtilMCPSocket = "util-mcp.sock"

var utilMCPIDs atomic.Uint64

func init() { utilMCPIDs.Store(1) }

// utilMCPID is a unique identifier: the epoch milliseconds and a counter.
func utilMCPID() string {
	return fmt.Sprintf("%d-%d", time.Now().UnixMilli(), utilMCPIDs.Add(1)-1)
}

// utilMCPGet is serde_json's `v[key]` on an object, nil (Null) otherwise.
func utilMCPGet(value any, key string) any {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil
	}
	member, _ := object.Get(key)
	return member
}

func utilMCPStr(value any, key string) (string, bool) {
	text, ok := utilMCPGet(value, key).(string)
	return text, ok
}

func utilMCPBool(value any, key string) (bool, bool) {
	flag, ok := utilMCPGet(value, key).(bool)
	return flag, ok
}

// utilMCPI64 is serde_json's `as_i64`.
func utilMCPI64(value any, key string) (int64, bool) {
	number, ok := utilMCPGet(value, key).(int64)
	return number, ok
}

// utilMCPU64 is serde_json's `as_u64`.
func utilMCPU64(value any, key string) (uint64, bool) {
	switch number := utilMCPGet(value, key).(type) {
	case int64:
		if number >= 0 {
			return uint64(number), true
		}
	case uint64:
		return number, true
	}
	return 0, false
}

// utilMCPRequired is a non-blank string argument.
func utilMCPRequired(value any, key string) (string, error) {
	text, ok := utilMCPStr(value, key)
	if !ok {
		return "", fmt.Errorf("missing %s", key)
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%s must not be empty", key)
	}
	return text, nil
}

// utilMCPTask is a spawned task that can be aborted (Rust's JoinHandle).
// generation tells a wakeup it is still the current one.
type utilMCPTask struct {
	generation uint64
	cancel     context.CancelFunc
	done       chan struct{}
}

func (t *utilMCPTask) finished() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

// utilMCPRuntimeCapabilities is what a launch offers the service: the
// harness, whether it offers gh_subscribe, and the sub-agent endpoint that
// carries a subscription to the daemon.
type utilMCPRuntimeCapabilities struct {
	harness         core.HarnessKind
	githubSubscribe bool
	subagents       *SubagentEndpoint
}

type utilMCPService struct {
	cwd string
	// runtimeMu guards environment and capabilities, which a committed
	// reload updates.
	runtimeMu    sync.Mutex
	environment  map[string]string
	capabilities utilMCPRuntimeCapabilities
	relay        *RelayCell
	dispatch     *dispatchWakeChannel
	ctx          context.Context
	cancel       context.CancelFunc

	monitorDiscoveryMu sync.Mutex
	monitorDiscovery   sync.WaitGroup
	monitorsMu         sync.Mutex
	monitors           map[string]*utilMCPMonitor
	// supervisors counts the monitor supervisors and timers still running.
	// Each is added under its own map's lock while ctx is live, so Shutdown,
	// which cancels ctx and then takes those locks, waits for every one
	// started (Rust kills the group when the runtime drops the task).
	supervisors sync.WaitGroup
	jobsMu      sync.Mutex
	jobs        map[string]*utilMCPJob
	wakeupMu    sync.Mutex
	wakeup      *utilMCPTask
	// fetchCache is the worker-scoped cache web_fetch pages from.
	fetchCache *utilMCPFetchCache
	// monitorBeforeSpawn stops the next monitor start after its registration
	// and before its process spawns, until the test releases it (Rust:
	// cfg(test)).
	monitorBeforeResolveMu sync.Mutex
	monitorBeforeResolve   *utilMCPMonitorGate
	monitorBeforeSpawnMu   sync.Mutex
	monitorBeforeSpawn     *utilMCPMonitorGate
	// monitorBeforeOutput holds the next output delivery after its
	// cancellation check and before its relay write (test only).
	monitorBeforeOutputMu sync.Mutex
	monitorBeforeOutput   *utilMCPMonitorGate
}

// utilMCPMonitorGate is the test gate in front of a monitor's spawn: reached
// is closed when the start arrives, and a value sent on release lets it go
// on (a closed release fails the start).
type utilMCPMonitorGate struct {
	reached chan struct{}
	release chan struct{}
}

func (s *utilMCPService) environmentSnapshot() map[string]string {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	return maps.Clone(s.environment)
}

// wakeFailureReason is what a repeated wake failure is compared by: a
// refusal's code and message, which unlike its text do not name the
// attempt's key, or else the error's text. A refusal such as a full mailbox
// or a quiesced relay clears by itself, so every failure is retried.
func wakeFailureReason(err error) string {
	var refused *mailboxEventRefusal
	if errors.As(err, &refused) {
		return string(refused.refusal.Code) + ": " + refused.refusal.Message
	}
	return err.Error()
}

// Each timer or cron job owns its retry state until delivery or cancellation.
type scheduledWakeRetry struct {
	interval time.Duration
	reason   string
	since    time.Time
}

func (r *scheduledWakeRetry) deliver(s *utilMCPService, key, text string) bool {
	err := RelayWriteValue(s.relay, func(guard *DurableRelay) error {
		return guard.DeliverAgentWake(core.UtilMCPServer, key, text)
	})
	if err != nil {
		var refused *mailboxEventRefusal
		// Local wakes wait through lifecycle changes even when the relay
		// does not mark the refusal retryable, as during Move.
		if errors.As(err, &refused) && refused.refusal.Code == core.RelayErrorCodeInvalidState {
			slog.Debug("utility wake waiting for relay", "key", key, "error", err)
		} else if reason := wakeFailureReason(err); reason == r.reason {
			slog.Debug("utility wake still not accepted", "key", key, "error", err)
		} else {
			if r.since.IsZero() {
				r.since = time.Now()
			}
			r.reason = reason
			slog.Warn("utility wake not accepted; retrying", "key", key, "retry_after", r.interval, "error", err)
		}
		return false
	}
	if !r.since.IsZero() {
		slog.Info("utility wake delivered after failures", "key", key, "elapsed", time.Since(r.since))
		r.reason = ""
		r.since = time.Time{}
	}
	_ = s.dispatch.trySend()
	return true
}

// admitScheduledWake counts one pending wakeup or cron job until release.
// The caller holds the lock of the timer it is about to start.
func (s *utilMCPService) admitScheduledWake() (release func(), err error) {
	if s.ctx.Err() != nil {
		return nil, errors.New("service is shutting down")
	}
	uncount, err := admitCounted(s.relay, func(owner *DurableRelay) *int { return &owner.scheduledWakes },
		"the session is being checkpointed or its worker replaced; schedule this again in a moment")
	if err != nil {
		return nil, err
	}
	s.supervisors.Add(1)
	return func() {
		uncount()
		s.supervisors.Done()
	}, nil
}

// call answers one tool request. ctx is the service's; connected also ends when
// the client stops waiting for the answer.
func (s *utilMCPService) call(ctx, connected context.Context, request core.UtilMcpRpcRequest) (any, error) {
	s.runtimeMu.Lock()
	capabilities := s.capabilities
	s.runtimeMu.Unlock()
	if !core.UtilMcpCapabilitiesForLaunch(capabilities.harness, capabilities.githubSubscribe).SupportsTool(request.Tool) {
		return nil, errors.New("tool is not enabled for this launch")
	}
	endpoint := capabilities.subagents
	var arguments any
	if len(request.Arguments) > 0 {
		parsed, err := jsonvalue.Parse(request.Arguments)
		if err != nil {
			return nil, err
		}
		arguments = parsed
	}
	switch request.Tool {
	case "gh_subscribe", "gh_unsubscribe", "gh_subscriptions":
		var action core.SubagentToolAction
		switch request.Tool {
		case "gh_subscribe":
			optional := func(key string) *string {
				text, ok := utilMCPStr(arguments, key)
				if !ok || strings.TrimSpace(text) == "" {
					return nil
				}
				return &text
			}
			target, query := optional("target"), optional("query")
			if (target != nil) == (query != nil) {
				return nil, errors.New("gh_subscribe needs exactly one of target or query")
			}
			follow, _ := utilMCPBool(arguments, "follow")
			action = core.SubagentToolActionSubscribeGithub{Target: target, Query: query, Follow: follow}
		case "gh_unsubscribe":
			subscriptionID, err := utilMCPRequired(arguments, "subscription_id")
			if err != nil {
				return nil, err
			}
			action = core.SubagentToolActionUnsubscribeGithub{SubscriptionID: subscriptionID}
		default:
			action = core.SubagentToolActionListGithubSubscriptions{}
		}
		if endpoint == nil {
			return nil, errors.New("GitHub subscription endpoint unavailable")
		}
		result, err := endpoint.execute(ctx, action)
		if err != nil {
			return nil, err
		}
		if result.IsError {
			return nil, errors.New(result.Message)
		}
		if parsed, err := jsonvalue.Parse([]byte(result.Message)); err == nil {
			return parsed, nil
		}
		return result.Message, nil
	case "web_fetch":
		return utilMCPWebFetch(ctx, s.fetchCache, arguments)
	case "monitor":
		return utilMCPMonitorStart(connected, s, arguments)
	case "monitor_stop":
		id, err := utilMCPRequired(arguments, "task_id")
		if err != nil {
			return nil, err
		}
		return utilMCPMonitorStop(connected, s, id)
	case "monitor_list":
		return utilMCPMonitorList(s), nil
	case "cron_create":
		return utilMCPCronCreate(s, arguments)
	case "cron_list":
		return utilMCPCronList(s), nil
	case "cron_delete":
		id, err := utilMCPRequired(arguments, "id")
		if err != nil {
			return nil, err
		}
		return utilMCPCronDelete(s, id)
	case "schedule_wakeup":
		return s.schedule(arguments, 60*time.Second)
	case core.ParkToolName:
		return s.park(arguments)
	}
	return nil, errors.New("unknown tool")
}

// park records whether the agent waits for anything that stopping its session's
// processes would end.
func (s *utilMCPService) park(arguments any) (any, error) {
	waitingFor := ""
	if waiting := utilMCPGet(arguments, "waiting_for"); waiting != nil {
		text, ok := waiting.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, errors.New("waiting_for must say what this session waits for; leave it out when nothing is pending")
		}
		waitingFor = strings.TrimSpace(text)
	}
	if err := RelayWriteValue(s.relay, func(guard *DurableRelay) error { return guard.recordParkAnswer(waitingFor) }); err != nil {
		return nil, err
	}
	if waitingFor != "" {
		return "Recorded. The session keeps running. Mjolnir asks again when it has been idle for another while.", nil
	}
	return "Recorded. The session may be stopped while it is idle and continues with the next message.", nil
}

// validateUtilityWake checks the serialized text before accepting work.
// Generated keys use unescaped ASCII, but their width and the timestamp
// can change by delivery time. An interrupt can turn true into false,
// which takes one more byte in JSON.
func validateUtilityWake(text string) error {
	return core.ValidateMailboxEventBudget(core.MailboxEvent{
		Key:         strings.Repeat("x", core.RelayMailboxKeyByteBudget),
		Source:      core.UtilMCPServer,
		Wake:        false,
		CreatedAtMs: math.MaxUint64,
		Body:        core.MailboxEventBodyPlainText{Text: text},
	}, "utility wake")
}

func scheduledWakeText(reason, prompt string) string {
	return fmt.Sprintf("[mj-util wakeup (%s)]\n%s", reason, prompt)
}

func (s *utilMCPService) schedule(arguments any, minimum time.Duration) (any, error) {
	stop, _ := utilMCPBool(arguments, "stop")
	var (
		delay int64
		text  string
	)
	if !stop {
		var ok bool
		if delay, ok = utilMCPI64(arguments, "delay_seconds"); !ok {
			return nil, errors.New("missing delay_seconds")
		}
		prompt, err := utilMCPRequired(arguments, "prompt")
		if err != nil {
			return nil, err
		}
		reason, err := utilMCPRequired(arguments, "reason")
		if err != nil {
			return nil, err
		}
		text = scheduledWakeText(reason, prompt)
		if err := validateUtilityWake(text); err != nil {
			return nil, fmt.Errorf("shorten the wakeup reason or prompt: %w", err)
		}
	}
	s.wakeupMu.Lock()
	defer s.wakeupMu.Unlock()
	var release func()
	if !stop {
		var err error
		if release, err = s.admitScheduledWake(); err != nil {
			return nil, err
		}
	}
	cancelled := 0
	if task := s.wakeup; task != nil {
		s.wakeup = nil
		if !task.finished() {
			cancelled = 1
		}
		task.cancel()
	}
	if stop {
		return jsonvalue.Object{{Key: "stopped", Value: true}, {Key: "cancelled_wakeups", Value: int64(cancelled)}}, nil
	}
	clamped := min(max(delay, 60), 3600)
	duration := time.Duration(clamped) * time.Second
	if clamped == 60 {
		duration = minimum
	}
	ctx, cancel := context.WithCancel(s.ctx)
	generation := utilMCPIDs.Add(1) - 1
	task := &utilMCPTask{generation: generation, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(task.done)
		defer release()
		defer cancel()
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			// Cancellation and replacement are decided under the same lock
			// as this delivery, so a replaced wakeup never fires. A full
			// mailbox keeps the wakeup pending and retries.
			retry := scheduledWakeRetry{interval: time.Second}
			for {
				delivered := func() bool {
					s.wakeupMu.Lock()
					defer s.wakeupMu.Unlock()
					if s.wakeup == nil || s.wakeup.generation != generation {
						return true
					}
					if retry.deliver(s, "wakeup-"+utilMCPID(), text) {
						s.wakeup = nil
						return true
					}
					return false
				}()
				if delivered {
					return
				}
				backoff := time.NewTimer(retry.interval)
				select {
				case <-s.ctx.Done():
					backoff.Stop()
					return
				case <-backoff.C:
				}
			}
		}
	}()
	s.wakeup = task
	noop, _ := utilMCPBool(arguments, "noop")
	return jsonvalue.Object{
		{Key: "scheduled_for", Value: core.FormatChronoRFC3339(time.Now().Add(duration))},
		{Key: "clamped_delay_seconds", Value: clamped},
		{Key: "was_clamped", Value: delay != clamped},
		{Key: "noop", Value: noop},
	}, nil
}

// UtilMCPController owns whether the utility service runs: a committed
// reload reconciles it with the new harness and session environment.
type UtilMCPController struct {
	root     string
	cwd      string
	relay    *RelayCell
	dispatch *dispatchWakeChannel
	mu       sync.Mutex
	service  *UtilMCPShutdownGuard
}

func newUtilMCPController(root, cwd string, relay *RelayCell, dispatch *dispatchWakeChannel) *UtilMCPController {
	return &UtilMCPController{root: root, cwd: cwd, relay: relay, dispatch: dispatch}
}

// reconcile starts the service, or updates it for harness.
func (c *UtilMCPController) reconcile(harness core.HarnessKind, environment map[string]string, githubSubscribe bool, subagents *SubagentEndpoint) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.service != nil {
		c.service.updateRuntime(harness, environment, githubSubscribe, subagents)
		return nil
	}
	service, err := utilMCPStartService(c.root, c.cwd, environment, harness, githubSubscribe, subagents, c.relay, c.dispatch)
	if err != nil {
		return err
	}
	c.service = service
	return nil
}

// stopMonitor stops one monitor through the service this controller
// currently runs, as monitor_stop does. The background-task stop handler
// calls it on its request goroutine, never through the ACP command loop.
func (c *UtilMCPController) stopMonitor(ctx context.Context, taskID string) error {
	c.mu.Lock()
	guard := c.service
	c.mu.Unlock()
	if guard == nil {
		return errors.New("unknown monitor")
	}
	_, err := utilMCPMonitorStop(ctx, guard.service, taskID)
	return err
}

// utilMCPControllerGuard stops the controller's service when shut down
// (Rust: Drop of UtilMcpControllerGuard).
type utilMCPControllerGuard struct {
	controller *UtilMCPController
}

// Shutdown stops the service the controller runs. A nil guard does nothing.
func (g *utilMCPControllerGuard) Shutdown() {
	if g == nil {
		return
	}
	g.controller.mu.Lock()
	service := g.controller.service
	g.controller.service = nil
	g.controller.mu.Unlock()
	service.Shutdown()
}

// UtilMCPShutdownGuard owns the utility service; Shutdown (Rust: Drop)
// stops it and removes its socket.
type UtilMCPShutdownGuard struct {
	service  *utilMCPService
	listener *core.LocalListener
	stopped  chan struct{}
	// socket removes the socket's filesystem entry when dropped.
	socket *core.SocketGuard
	once   sync.Once
}

func (g *UtilMCPShutdownGuard) updateRuntime(harness core.HarnessKind, environment map[string]string, githubSubscribe bool, subagents *SubagentEndpoint) {
	g.service.runtimeMu.Lock()
	defer g.service.runtimeMu.Unlock()
	g.service.environment = maps.Clone(environment)
	g.service.capabilities = utilMCPRuntimeCapabilities{harness: harness, githubSubscribe: githubSubscribe, subagents: subagents}
}

// Shutdown stops the service, its monitors' process groups, its timers and
// its listener, and unlinks the socket. A nil guard does nothing.
func (g *UtilMCPShutdownGuard) Shutdown() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		s := g.service
		s.cancel()
		g.listener.Close() //nolint:errcheck // listener: closing it cannot lose data
		s.monitorDiscoveryMu.Lock()
		s.monitorDiscoveryMu.Unlock() //nolint:staticcheck // wait for discovery registrations already in progress
		s.monitorDiscovery.Wait()
		s.wakeupMu.Lock()
		if task := s.wakeup; task != nil {
			s.wakeup = nil
			task.cancel()
		}
		s.wakeupMu.Unlock()
		s.jobsMu.Lock()
		for _, job := range s.jobs {
			job.task()
		}
		s.jobsMu.Unlock()
		// Join every timer and monitor output writer. The worker retains
		// any monitor still awaiting exit after its stop allowance.
		s.monitorsMu.Lock()
		s.monitorsMu.Unlock() //nolint:staticcheck // SA2001: waits for monitors still starting
		s.supervisors.Wait()
		g.socket.Drop()
		<-g.stopped
	})
}

// utilMCPStartService binds the worker's utility socket and serves it.
func utilMCPStartService(workerRoot, cwd string, environment map[string]string, harness core.HarnessKind, githubSubscribe bool, subagents *SubagentEndpoint, relay *RelayCell, dispatchWake *dispatchWakeChannel) (*UtilMCPShutdownGuard, error) {
	path := filepath.Join(workerRoot, UtilMCPSocket)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	listener, socket, err := core.BindOwnedLocalListener(path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	service := &utilMCPService{
		cwd:         cwd,
		environment: maps.Clone(environment),
		capabilities: utilMCPRuntimeCapabilities{
			harness: harness, githubSubscribe: githubSubscribe, subagents: subagents,
		},
		relay:      relay,
		dispatch:   dispatchWake,
		ctx:        ctx,
		cancel:     cancel,
		monitors:   map[string]*utilMCPMonitor{},
		jobs:       map[string]*utilMCPJob{},
		fetchCache: newUtilMCPFetchCache(),
	}
	guard := &UtilMCPShutdownGuard{service: service, listener: listener, stopped: make(chan struct{}), socket: socket}
	go func() {
		defer close(guard.stopped)
		var clients sync.WaitGroup
		defer clients.Wait()
		for {
			pending, err := listener.AcceptPending()
			if err != nil {
				if ctx.Err() == nil {
					slog.Error("utility accept failed", "error", err)
				}
				return
			}
			clients.Add(1)
			go func() {
				defer clients.Done()
				stream := finishMCPConnection(ctx, pending)
				if stream == nil {
					return
				}
				if err := serveUtilMCPClient(ctx, service, stream); err != nil {
					slog.Warn("utility RPC failed", "error", err)
				}
			}()
		}
	}()
	return guard, nil
}

// serveUtilMCPClient answers one JSON-line request. The service's
// cancellation drops the connection, as aborting Rust's client task does.
func serveUtilMCPClient(ctx context.Context, service *utilMCPService, stream net.Conn) error {
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	defer stop()
	reader := bufio.NewReader(stream)
	line, err := reader.ReadString('\n')
	if err != nil && line == "" {
		return err
	}
	// A client keeps its end open until it has the answer or gives up.
	connected, stopWatching := core.ContextUntilInputCloses(ctx, reader)
	defer stopWatching()
	var request core.UtilMcpRpcRequest
	if err := json.Unmarshal([]byte(line), &request); err != nil {
		return err
	}
	result, err := service.call(ctx, connected, request)
	response := jsonvalue.Object{{Key: "ok", Value: err == nil}}
	if err != nil {
		response = append(response, jsonvalue.Member{Key: "error", Value: err.Error()})
	} else {
		response = append(response, jsonvalue.Member{Key: "result", Value: result})
	}
	encoded, err := jsonvalue.Marshal(response)
	if err != nil {
		return err
	}
	_, err = stream.Write(append(encoded, '\n'))
	return err
}
