// Port of mj-worker/src/worker_runtime/claude_mcp/mod.rs.
//
// Worker-owned utility service. Lifecycle wiring is added by the launch
// layer.

//go:build unix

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

// ClaudeMCPSocket is the worker socket the `mj-claude` bridge forwards to.
const ClaudeMCPSocket = "claude-mcp.sock"

var claudeMCPIDs atomic.Uint64

func init() { claudeMCPIDs.Store(1) }

// claudeMCPID is a unique identifier: the epoch milliseconds and a counter.
func claudeMCPID() string {
	return fmt.Sprintf("%d-%d", time.Now().UnixMilli(), claudeMCPIDs.Add(1)-1)
}

// claudeMCPGet is serde_json's `v[key]` on an object, nil (Null) otherwise.
func claudeMCPGet(value any, key string) any {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return nil
	}
	member, _ := object.Get(key)
	return member
}

func claudeMCPStr(value any, key string) (string, bool) {
	text, ok := claudeMCPGet(value, key).(string)
	return text, ok
}

func claudeMCPBool(value any, key string) (bool, bool) {
	flag, ok := claudeMCPGet(value, key).(bool)
	return flag, ok
}

// claudeMCPI64 is serde_json's `as_i64`.
func claudeMCPI64(value any, key string) (int64, bool) {
	number, ok := claudeMCPGet(value, key).(int64)
	return number, ok
}

// claudeMCPU64 is serde_json's `as_u64`.
func claudeMCPU64(value any, key string) (uint64, bool) {
	switch number := claudeMCPGet(value, key).(type) {
	case int64:
		if number >= 0 {
			return uint64(number), true
		}
	case uint64:
		return number, true
	}
	return 0, false
}

// claudeMCPRequired is a non-blank string argument.
func claudeMCPRequired(value any, key string) (string, error) {
	text, ok := claudeMCPStr(value, key)
	if !ok {
		return "", fmt.Errorf("missing %s", key)
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%s must not be empty", key)
	}
	return text, nil
}

// claudeMCPTask is a spawned task that can be aborted (Rust's JoinHandle).
// generation tells a wakeup it is still the current one.
type claudeMCPTask struct {
	generation uint64
	cancel     context.CancelFunc
	done       chan struct{}
}

func (t *claudeMCPTask) finished() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

type claudeMCPService struct {
	cwd string
	// runtimeMu guards environment and harness, which a committed reload
	// updates.
	runtimeMu   sync.Mutex
	environment map[string]string
	harness     core.HarnessKind
	relay       *RelayCell
	dispatch    *dispatchWakeChannel
	ctx         context.Context
	cancel      context.CancelFunc

	monitorsMu sync.Mutex
	monitors   map[string]*claudeMCPMonitor
	// supervisors counts the monitor supervisors still running. A
	// supervisor is added under monitorsMu while ctx is live, so Shutdown,
	// which cancels ctx and then takes monitorsMu, waits for every one
	// started (Rust kills the group when the runtime drops the task).
	supervisors sync.WaitGroup
	jobsMu      sync.Mutex
	jobs        map[string]*claudeMCPJob
	wakeupMu    sync.Mutex
	wakeup      *claudeMCPTask
	// fetchCache is the worker-scoped cache web_fetch pages from.
	fetchCache *claudeMCPFetchCache
}

func (s *claudeMCPService) environmentSnapshot() map[string]string {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	return maps.Clone(s.environment)
}

func (s *claudeMCPService) currentHarness() core.HarnessKind {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	return s.harness
}

func (s *claudeMCPService) deliverWake(key, text string) bool {
	return s.deliverWakeWithKey(key+"-"+claudeMCPID(), text)
}

// deliverWakeWithKey reports whether the wake was delivered.
func (s *claudeMCPService) deliverWakeWithKey(key, text string) bool {
	guard := s.relay.Lock()
	err := guard.DeliverAgentWake(core.ClaudeMCPServer, key, text)
	guard.Unlock()
	if err != nil {
		slog.Error("utility wake delivery failed", "error", err)
		return false
	}
	_ = s.dispatch.trySend()
	return true
}

func (s *claudeMCPService) call(ctx context.Context, request core.ClaudeMcpRpcRequest) (any, error) {
	var arguments any
	if len(request.Arguments) > 0 {
		parsed, err := jsonvalue.Parse(request.Arguments)
		if err != nil {
			return nil, err
		}
		arguments = parsed
	}
	switch request.Tool {
	case "web_fetch":
		return claudeMCPWebFetch(ctx, s.fetchCache, arguments)
	case "monitor":
		return claudeMCPMonitorStart(s, arguments)
	case "monitor_stop":
		id, err := claudeMCPRequired(arguments, "task_id")
		if err != nil {
			return nil, err
		}
		return claudeMCPMonitorStop(ctx, s, id)
	case "monitor_list":
		return claudeMCPMonitorList(s), nil
	case "cron_create":
		return claudeMCPCronCreate(s, arguments)
	case "cron_list":
		return claudeMCPCronList(s), nil
	case "cron_delete":
		id, err := claudeMCPRequired(arguments, "id")
		if err != nil {
			return nil, err
		}
		return claudeMCPCronDelete(s, id)
	case "schedule_wakeup":
		return s.schedule(arguments, 60*time.Second)
	}
	return nil, errors.New("unknown tool")
}

func (s *claudeMCPService) schedule(arguments any, minimum time.Duration) (any, error) {
	stop, _ := claudeMCPBool(arguments, "stop")
	var (
		delay          int64
		prompt, reason string
	)
	if !stop {
		var ok bool
		if delay, ok = claudeMCPI64(arguments, "delay_seconds"); !ok {
			return nil, errors.New("missing delay_seconds")
		}
		var err error
		if prompt, err = claudeMCPRequired(arguments, "prompt"); err != nil {
			return nil, err
		}
		if reason, err = claudeMCPRequired(arguments, "reason"); err != nil {
			return nil, err
		}
	}
	s.wakeupMu.Lock()
	defer s.wakeupMu.Unlock()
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
	generation := claudeMCPIDs.Add(1) - 1
	task := &claudeMCPTask{generation: generation, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(task.done)
		timer := time.NewTimer(duration)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			// Cancellation and replacement are decided under the same lock
			// as this delivery, so a replaced wakeup never fires. A full
			// mailbox keeps the wakeup pending and retries.
			for {
				delivered := func() bool {
					s.wakeupMu.Lock()
					defer s.wakeupMu.Unlock()
					if s.wakeup == nil || s.wakeup.generation != generation {
						return true
					}
					if s.deliverWake("wakeup", fmt.Sprintf("[mj-claude wakeup (%s)]\n%s", reason, prompt)) {
						s.wakeup = nil
						return true
					}
					return false
				}()
				if delivered {
					return
				}
				backoff := time.NewTimer(time.Second)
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
	noop, _ := claudeMCPBool(arguments, "noop")
	return jsonvalue.Object{
		{Key: "scheduled_for", Value: core.FormatChronoRFC3339(time.Now().Add(duration))},
		{Key: "clamped_delay_seconds", Value: clamped},
		{Key: "was_clamped", Value: delay != clamped},
		{Key: "noop", Value: noop},
	}, nil
}

// ClaudeMCPController owns whether the utility service runs: a committed
// reload reconciles it with the new harness and session environment.
type ClaudeMCPController struct {
	root     string
	cwd      string
	relay    *RelayCell
	dispatch *dispatchWakeChannel
	mu       sync.Mutex
	service  *ClaudeMCPShutdownGuard
}

func newClaudeMCPController(root, cwd string, relay *RelayCell, dispatch *dispatchWakeChannel) *ClaudeMCPController {
	return &ClaudeMCPController{root: root, cwd: cwd, relay: relay, dispatch: dispatch}
}

// reconcile starts, updates or stops the service for harness; it reports
// whether the service runs.
func (c *ClaudeMCPController) reconcile(harness core.HarnessKind, environment map[string]string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if core.ClaudeMcpCapabilitiesForHarness(harness).IsEmpty() {
		c.service.Shutdown()
		c.service = nil
		return false, nil
	}
	if c.service != nil {
		c.service.updateRuntime(harness, environment)
		return true, nil
	}
	service, err := claudeMCPStartService(c.root, c.cwd, environment, harness, c.relay, c.dispatch)
	if err != nil {
		return false, err
	}
	c.service = service
	return true, nil
}

// claudeMCPControllerGuard stops the controller's service when shut down
// (Rust: Drop of ClaudeMcpControllerGuard).
type claudeMCPControllerGuard struct {
	controller *ClaudeMCPController
}

// Shutdown stops the service the controller runs. A nil guard does nothing.
func (g *claudeMCPControllerGuard) Shutdown() {
	if g == nil {
		return
	}
	g.controller.mu.Lock()
	service := g.controller.service
	g.controller.service = nil
	g.controller.mu.Unlock()
	service.Shutdown()
}

// ClaudeMCPShutdownGuard owns the utility service; Shutdown (Rust: Drop)
// stops it and removes its socket.
type ClaudeMCPShutdownGuard struct {
	service  *claudeMCPService
	listener *net.UnixListener
	stopped  chan struct{}
	path     string
	once     sync.Once
}

func (g *ClaudeMCPShutdownGuard) updateRuntime(harness core.HarnessKind, environment map[string]string) {
	g.service.runtimeMu.Lock()
	defer g.service.runtimeMu.Unlock()
	g.service.environment = maps.Clone(environment)
	g.service.harness = harness
}

// Shutdown stops the service, its monitors' process groups, its timers and
// its listener, and unlinks the socket. A nil guard does nothing.
func (g *ClaudeMCPShutdownGuard) Shutdown() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		s := g.service
		s.cancel()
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
		// Every monitor started before the cancellation kills and reaps its
		// process group before Shutdown returns; none starts after it.
		s.monitorsMu.Lock()
		s.monitorsMu.Unlock()
		s.supervisors.Wait()
		g.listener.Close()
		if err := os.Remove(g.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("unlink utility socket", "error", err)
		}
	})
}

// claudeMCPStartService binds the worker's utility socket and serves it.
func claudeMCPStartService(workerRoot, cwd string, environment map[string]string, harness core.HarnessKind, relay *RelayCell, dispatchWake *dispatchWakeChannel) (*ClaudeMCPShutdownGuard, error) {
	path := filepath.Join(workerRoot, ClaudeMCPSocket)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	listener, err := core.BindUnixListener(path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	service := &claudeMCPService{
		cwd:         cwd,
		environment: maps.Clone(environment),
		harness:     harness,
		relay:       relay,
		dispatch:    dispatchWake,
		ctx:         ctx,
		cancel:      cancel,
		monitors:    map[string]*claudeMCPMonitor{},
		jobs:        map[string]*claudeMCPJob{},
		fetchCache:  newClaudeMCPFetchCache(),
	}
	guard := &ClaudeMCPShutdownGuard{service: service, listener: listener, stopped: make(chan struct{}), path: path}
	go func() {
		defer close(guard.stopped)
		var clients sync.WaitGroup
		defer clients.Wait()
		for {
			stream, err := listener.AcceptUnix()
			if err != nil {
				if ctx.Err() == nil {
					slog.Error("utility accept failed", "error", err)
				}
				return
			}
			clients.Add(1)
			go func() {
				defer clients.Done()
				if err := serveClaudeMCPClient(ctx, service, stream); err != nil {
					slog.Warn("utility RPC failed", "error", err)
				}
			}()
		}
	}()
	return guard, nil
}

// serveClaudeMCPClient answers one JSON-line request. The service's
// cancellation drops the connection, as aborting Rust's client task does.
func serveClaudeMCPClient(ctx context.Context, service *claudeMCPService, stream *net.UnixConn) error {
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { stream.Close() })
	defer stop()
	line, err := bufio.NewReader(stream).ReadString('\n')
	if err != nil && line == "" {
		return err
	}
	var request core.ClaudeMcpRpcRequest
	if err := json.Unmarshal([]byte(line), &request); err != nil {
		return err
	}
	var result any
	if core.ClaudeMcpCapabilitiesForHarness(service.currentHarness()).SupportsTool(request.Tool) {
		result, err = service.call(ctx, request)
	} else {
		err = errors.New("tool is not enabled for this harness")
	}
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
