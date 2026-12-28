// Port of mj-worker/src/worker_runtime/util_mcp/monitor.rs.

package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The supervisor closes overdue if the stop allowance elapses, exited
// after group cleanup and reaping, and done on final retirement.
type utilMCPMonitor struct {
	cancel  context.CancelFunc
	view    jsonvalue.Object
	events  *atomic.Uint64
	done    chan struct{}
	overdue chan struct{}
	exited  <-chan struct{}
}

// utilMCPTakeUTF8Chunk takes the batch's text, keeping back an incomplete
// UTF-8 tail unless flushAll; invalid spans are taken (and replaced) too.
// ok is false when there is nothing to take.
func utilMCPTakeUTF8Chunk(batch *[]byte, flushAll bool) (string, bool) {
	if len(*batch) == 0 {
		return "", false
	}
	if flushAll {
		out := core.LossyUTF8(*batch)
		*batch = nil
		return out, true
	}
	end := 0
	for end < len(*batch) {
		rest := (*batch)[end:]
		r, size := utf8.DecodeRune(rest)
		if r == utf8.RuneError && size == 1 && !utf8.FullRune(rest) {
			break
		}
		end += size
	}
	if end == 0 {
		return "", false
	}
	out := core.LossyUTF8((*batch)[:end])
	*batch = slices.Clone((*batch)[end:])
	return out, true
}

func utilMCPMonitorList(s *utilMCPService) any {
	s.monitorsMu.Lock()
	defer s.monitorsMu.Unlock()
	ids := make([]string, 0, len(s.monitors))
	for id := range s.monitors {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	views := []any{}
	for _, id := range ids {
		monitor := s.monitors[id]
		view := monitor.view.Clone()
		view.Set("events_emitted", monitor.events.Load())
		views = append(views, view)
	}
	return jsonvalue.Object{{Key: "monitors", Value: views}}
}

// utilMCPExitDebug is Rust's Debug of the `io::Result<ExitStatus>` a
// child's wait returned.
func utilMCPExitDebug(state *exec.ExitError, err error) string {
	if state != nil {
		if status, ok := utilMCPExitStatusDebug(state); ok {
			return "Ok(" + status + ")"
		}
	}
	if err != nil {
		return fmt.Sprintf("Err(%s)", err)
	}
	return "Ok(" + utilMCPSuccessStatusDebug + ")"
}

const (
	monitorReadSize       = 4096
	monitorFlushThreshold = 16384
)

func monitorOutputPrefix(taskID, description string) string {
	return fmt.Sprintf("[mj-util monitor %s: %s]\n", taskID, description)
}

// utilMCPMonitorStart starts a monitor and answers its description, which has
// the ID that stops it. starting ends with the service, and earlier when nobody
// waits for that answer any more. The start then ends too. A monitor that has
// started belongs to the service.
func utilMCPMonitorStart(starting context.Context, s *utilMCPService, arguments any) (any, error) {
	description, err := utilMCPRequired(arguments, "description")
	if err != nil {
		return nil, err
	}
	command, err := utilMCPRequired(arguments, "command")
	if err != nil {
		return nil, err
	}
	taskID := utilMCPID()
	prefix := monitorOutputPrefix(taskID, description)
	// One read can push a batch just below the threshold over it.
	// NUL expands to six JSON bytes, the most any input byte can cost.
	const maxBatch = monitorFlushThreshold - 1 + monitorReadSize
	if err := validateUtilityWake(prefix + strings.Repeat("\x00", maxBatch)); err != nil {
		return nil, fmt.Errorf("shorten the monitor description: %w", err)
	}
	var timeout uint64
	if persistent, _ := utilMCPBool(arguments, "persistent"); !persistent {
		var ok bool
		if timeout, ok = utilMCPU64(arguments, "timeout_ms"); !ok {
			timeout = 300_000
		}
	}
	// Track discovery independently so shutdown cancels and joins its subprocess.
	s.monitorDiscoveryMu.Lock()
	if s.ctx.Err() != nil {
		s.monitorDiscoveryMu.Unlock()
		return nil, errors.New("service is shutting down")
	}
	s.monitorDiscovery.Add(1)
	s.monitorDiscoveryMu.Unlock()
	defer s.monitorDiscovery.Done()
	// Resolve without holding the mutation admission or monitorsMu.
	s.monitorBeforeResolveMu.Lock()
	resolveGate := s.monitorBeforeResolve
	s.monitorBeforeResolve = nil
	s.monitorBeforeResolveMu.Unlock()
	if resolveGate != nil {
		close(resolveGate.reached)
		select {
		case _, open := <-resolveGate.release:
			if !open {
				return nil, errors.New("monitor resolution test gate closed")
			}
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	}
	child, err := utilMCPMonitorCommand(starting, s.environmentSnapshot(), command)
	if err != nil {
		return nil, err
	}
	child.Dir = s.cwd
	guard := s.relay.mutationGate.tryEnter()
	if guard == nil {
		return nil, errors.New("relay session is quiescing")
	}
	defer guard.release()
	s.monitorsMu.Lock()
	if s.ctx.Err() != nil {
		s.monitorsMu.Unlock()
		return nil, errors.New("service is shutting down")
	}
	registered, err := RelayWriteResult(s.relay, func(relay *DurableRelay) (bool, error) {
		return relay.registerMonitor(taskID, description)
	})
	if err != nil {
		s.monitorsMu.Unlock()
		return nil, err
	}
	if !registered {
		s.monitorsMu.Unlock()
		return nil, errors.New("checkpoint barrier is active")
	}
	// The relay offers to stop the monitor from here on, so what stops it is
	// there from here on too. Shutdown ends s.ctx, and then waits for it.
	ctx, cancel := context.WithCancel(s.ctx)
	events := &atomic.Uint64{}
	done := make(chan struct{})
	overdue := make(chan struct{})
	exited := make(chan struct{})
	view := jsonvalue.Object{
		{Key: "task_id", Value: taskID},
		{Key: "description", Value: description},
		{Key: "command", Value: command},
		{Key: "started_at_ms", Value: time.Now().UnixMilli()},
		{Key: "timeout_ms", Value: timeout},
		{Key: "persistent", Value: timeout == 0},
	}
	s.monitors[taskID] = &utilMCPMonitor{cancel: cancel, view: view.Clone(), events: events, done: done, overdue: overdue, exited: exited}
	s.supervisors.Add(1)
	// Starting can wait for the checkout's file system, and the other monitors
	// must not wait with it.
	s.monitorsMu.Unlock()
	releaseService := sync.OnceFunc(s.supervisors.Done)
	// retire is the end of every registered monitor, started or not.
	retire := func() {
		s.relay.Write(func(relay *DurableRelay) { relay.unregisterMonitor(taskID) })
		s.monitorsMu.Lock()
		delete(s.monitors, taskID)
		s.monitorsMu.Unlock()
		cancel()
		close(done)
		releaseService()
	}
	s.monitorBeforeSpawnMu.Lock()
	gate := s.monitorBeforeSpawn
	s.monitorBeforeSpawn = nil
	s.monitorBeforeSpawnMu.Unlock()
	if gate != nil {
		close(gate.reached)
		if _, open := <-gate.release; !open {
			retire()
			return nil, errors.New("monitor test gate closed")
		}
	}
	// Until the monitor has started, its caller can end it as well.
	keepFromCaller := context.AfterFunc(starting, cancel)
	if starting.Err() != nil {
		// AfterFunc does not wait for cancel, and nothing may start now.
		cancel()
	}
	stdout, stderr, group, err := startUserShell(ctx, child)
	if err != nil {
		keepFromCaller()
		retire()
		return nil, err
	}
	s.relay.Write(func(relay *DurableRelay) {
		if err := relay.spoilCheckpointCut(); err != nil {
			slog.Warn("could not invalidate checkpoint cut after starting monitor", "error", err)
		}
	})
	abandoned := !keepFromCaller() || ctx.Err() != nil
	if abandoned {
		// The supervisor below kills the command and reaps it.
		cancel()
	}
	s.relay.monitorReapers.Go(func() {
		defer retire()
		// closeReads ends both pipe readers, as dropping Rust's read
		// futures does.
		var closeOnce sync.Once
		closeReads := func() {
			closeOnce.Do(func() {
				stdout.Close() //nolint:errcheck // pipe end: closing it cannot lose data
				stderr.Close() //nolint:errcheck // pipe end: closing it cannot lose data
			})
		}
		defer closeReads()
		output := make(chan struct{})
		go func() {
			defer close(output)
			chunks := make(chan []byte)
			go func() {
				defer close(chunks)
				buffer := make([]byte, monitorReadSize)
				// Until the command exits, the reader waits for delivery, which
				// holds the command back. Afterwards it reads what the pipe
				// still holds without waiting, so the time allowed for that is
				// not spent on delivery. What the command left there is at most
				// the pipe's capacity.
				var rest []byte
				limit := math.MaxInt
				defer func() {
					for chunk := range slices.Chunk(rest, len(buffer)) {
						select {
						case chunks <- chunk:
						case <-ctx.Done():
							return
						}
					}
				}()
				for len(rest) < limit {
					n, err := stdout.Read(buffer)
					if n > 0 && len(rest) > 0 {
						rest = append(rest, buffer[:n]...)
					} else if n > 0 {
						select {
						case chunks <- slices.Clone(buffer[:n]):
						case <-ctx.Done():
							return
						case <-exited:
							rest = append(rest, buffer[:n]...)
							limit = n + monitorPipeCapacity(stdout)
						}
					}
					if err != nil {
						if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) && ctx.Err() == nil {
							slog.Warn("monitor stdout failed", "error", err)
						}
						return
					}
				}
			}()
			var batch []byte
			tick := time.NewTicker(200 * time.Millisecond)
			defer tick.Stop()
			for {
				flush, end := false, false
				select {
				case <-ctx.Done():
					return
				case chunk, ok := <-chunks:
					if ok {
						batch = append(batch, chunk...)
					} else {
						end = true
					}
				case <-tick.C:
					flush = true
				}
				if ctx.Err() != nil {
					return
				}
				if end || len(batch) >= monitorFlushThreshold || flush {
					if chunk, ok := utilMCPTakeUTF8Chunk(&batch, end); ok {
						text := prefix + chunk
						// The retry runs every second until the relay takes
						// the wake: report a failure when it is new and when
						// it clears, not on every attempt.
						failing := ""
						for {
							if ctx.Err() != nil {
								return
							}
							s.monitorBeforeOutputMu.Lock()
							gate := s.monitorBeforeOutput
							s.monitorBeforeOutput = nil
							s.monitorBeforeOutputMu.Unlock()
							if gate != nil {
								close(gate.reached)
								<-gate.release
							}
							wakeKey := fmt.Sprintf("%s-%s", taskID, utilMCPID())
							outcome, err := RelayWriteResult(s.relay, func(relay *DurableRelay) (MonitorFinishOutcome, error) {
								if ctx.Err() != nil {
									return MonitorFinishOutcomeCancelled, nil
								}
								return relay.deliverMonitorOutputWake(taskID, wakeKey, text)
							})
							if err == nil && outcome == MonitorFinishOutcomeDelivered {
								if failing != "" {
									slog.Info("monitor output wake delivered after failures", "task_id", taskID)
								}
								_ = s.dispatch.trySend()
								break
							}
							if err == nil && outcome == MonitorFinishOutcomeCancelled {
								return
							}
							if err != nil {
								if reason := wakeFailureReason(err); reason == failing {
									slog.Debug("monitor output wake still not accepted", "task_id", taskID, "error", err)
								} else {
									failing = reason
									slog.Warn("monitor output wake not accepted; retrying every second", "task_id", taskID, "error", err)
								}
							}
							backoff := time.NewTimer(time.Second)
							select {
							case <-ctx.Done():
								backoff.Stop()
								return
							case <-backoff.C:
							}
						}
						events.Add(1)
					}
				}
				if end {
					return
				}
			}
		}()
		tails := make(chan []byte, 1)
		go func() {
			var tail []byte
			buffer := make([]byte, 4096)
			for ctx.Err() == nil {
				n, err := stderr.Read(buffer)
				if n > 0 {
					tail = append(tail, buffer[:n]...)
					if len(tail) > 4096 {
						tail = slices.Clone(tail[len(tail)-4096:])
					}
				}
				if err != nil {
					if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) && ctx.Err() == nil {
						slog.Warn("monitor stderr failed", "error", err)
					}
					break
				}
			}
			tails <- tail
		}()
		wait, closeGroup := monitorProcess(child, group)
		waited := make(chan error, 1)
		go func() { waited <- wait() }()
		var deadline <-chan time.Time
		if timeout != 0 {
			timer := time.NewTimer(time.Duration(timeout) * time.Millisecond)
			defer timer.Stop()
			deadline = timer.C
		}
		// Shared group ownership also cleans up descendants when the shell
		// exits.
		var waitErr error
		var pending <-chan error
		stopped, timedOut := false, false
		select {
		case <-ctx.Done():
			stopped = true
		case <-deadline:
			timedOut = true
		case waitErr = <-waited:
		}
		closeGroup(stopped || timedOut)
		if stopped || timedOut {
			// Start the worker's post-stop allowance only after asking
			// the process group to stop. A deadline is not an exit.
			select {
			case waitErr = <-waited:
			case <-time.After(workerStopKillWait):
				close(overdue)
				slog.Warn("monitor exit still pending, worker will keep waiting", "task_id", taskID, "pid", child.Process.Pid)
				select {
				case waitErr = <-waited:
				case <-s.ctx.Done():
					pending = waited
				}
			}
		}
		if pending == nil {
			close(exited)
		}
		// Escaped descendants can retain pipes after the owned group
		// exits. Bound only the pipe reads; cancellation always remains
		// responsive.
		var tail []byte
		drained := func() bool {
			drain := time.NewTimer(time.Second)
			defer drain.Stop()
			drainC := drain.C
			for output != nil || tails != nil {
				select {
				case <-ctx.Done():
					return false
				case <-drainC:
					closeReads()
					drainC = nil
				case <-output:
					output = nil
				case tail = <-tails:
					tails = nil
				}
			}
			return true
		}()
		if !drained {
			closeReads()
			tail = nil
			// The output task writes to the relay. Shutdown waits for this
			// supervisor before the relay closes, so the task must end first;
			// it stops at the cancellation it observes.
			if output != nil {
				<-output
			}
		}
		// Service shutdown joins output delivery, but the worker keeps
		// the registration and joins the reaper before closing the relay
		// or issuing a quiet Suspend receipt.
		if pending != nil {
			s.relay.Write(func(relay *DurableRelay) { relay.cancelMonitor(taskID) })
			releaseService()
			err := <-pending
			close(exited)
			var exit *exec.ExitError
			if err != nil && !errors.As(err, &exit) {
				slog.Warn("waiting for monitor exit failed", "task_id", taskID, "error", err)
			}
			return
		}
		if !stopped && ctx.Err() == nil {
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				exitErr = nil
			}
			status := "timed out"
			if !timedOut {
				status = "exited: " + utilMCPExitDebug(exitErr, waitErr)
			}
			detail := ""
			if waitErr != nil {
				detail = "\n" + core.LossyUTF8(tail)
			}
			// A stop cancels delivery even while the mailbox is full.
			message := fmt.Sprintf("[mj-util monitor %s] %s%s", taskID, status, detail)
			// Reported as the output wakes are: when a failure is new and
			// when it clears.
			failing := ""
		delivery:
			for {
				if s.ctx.Err() != nil || ctx.Err() != nil {
					break
				}
				outcome, err := RelayWriteResult(s.relay, func(relay *DurableRelay) (MonitorFinishOutcome, error) {
					if s.ctx.Err() != nil || ctx.Err() != nil {
						relay.unregisterMonitor(taskID)
						return MonitorFinishOutcomeCancelled, nil
					}
					return relay.finishMonitorWithWake(taskID, message)
				})
				if err == nil && outcome == MonitorFinishOutcomeDelivered {
					if failing != "" {
						slog.Info("monitor completion wake delivered after failures", "task_id", taskID)
					}
					_ = s.dispatch.trySend()
					break
				}
				if err == nil && outcome == MonitorFinishOutcomeCancelled {
					break
				}
				if err != nil {
					if reason := wakeFailureReason(err); reason == failing {
						slog.Debug("monitor completion wake still not accepted", "task_id", taskID, "error", err)
					} else {
						failing = reason
						slog.Warn("monitor completion wake not accepted; retrying every second", "task_id", taskID, "error", err)
					}
				}
				backoff := time.NewTimer(time.Second)
				select {
				case <-s.ctx.Done():
					backoff.Stop()
					break delivery
				case <-ctx.Done():
					backoff.Stop()
					break delivery
				case <-backoff.C:
				}
			}
		}
	})
	if abandoned {
		return nil, context.Canceled
	}
	return view, nil
}

func utilMCPMonitorStop(ctx context.Context, s *utilMCPService, id string) (any, error) {
	s.monitorsMu.Lock()
	monitor, ok := s.monitors[id]
	s.monitorsMu.Unlock()
	if !ok {
		return nil, errors.New("unknown monitor")
	}
	cancelled := RelayWriteValue(s.relay, func(relay *DurableRelay) bool {
		return relay.cancelMonitor(id)
	})
	monitor.cancel()
	select {
	case <-monitor.done:
	case <-monitor.overdue:
		select {
		case <-monitor.exited:
		default:
			return nil, errors.New("monitor stop requested, but process exit is still unconfirmed")
		}
		// The process exited late. Still join delivery and retirement.
		select {
		case <-monitor.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if !cancelled {
		return nil, errors.New("monitor already finished")
	}
	return jsonvalue.Object{{Key: "task_id", Value: id}, {Key: "stopped", Value: true}}, nil
}
