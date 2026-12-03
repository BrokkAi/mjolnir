// Port of mj-worker/src/worker_runtime/claude_mcp/monitor.rs.

//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// claudeMCPMonitor is one running monitor: the cancellation that stops it,
// and done, closed once it has stopped. Only its supervisor signals its
// process group.
type claudeMCPMonitor struct {
	cancel context.CancelFunc
	view   jsonvalue.Object
	events *atomic.Uint64
	done   chan struct{}
}

// claudeMCPKill signals a monitor's process group; a group that is already
// gone is not an error.
func claudeMCPKill(pgid int, signal syscall.Signal) {
	if err := syscall.Kill(-pgid, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
		slog.Warn("signal monitor group failed", "error", err, "pgid", pgid)
	}
}

// claudeMCPTakeUTF8Chunk takes the batch's text, keeping back an incomplete
// UTF-8 tail unless flushAll; invalid spans are taken (and replaced) too.
// ok is false when there is nothing to take.
func claudeMCPTakeUTF8Chunk(batch *[]byte, flushAll bool) (string, bool) {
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

func claudeMCPMonitorList(s *claudeMCPService) any {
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

// claudeMCPExitDebug is Rust's Debug of the `io::Result<ExitStatus>` a
// child's wait returned.
func claudeMCPExitDebug(state *exec.ExitError, err error) string {
	if state != nil {
		if status, ok := state.Sys().(syscall.WaitStatus); ok {
			return fmt.Sprintf("Ok(ExitStatus(unix_wait_status(%d)))", int(status))
		}
	}
	if err != nil {
		return fmt.Sprintf("Err(%s)", err)
	}
	return "Ok(ExitStatus(unix_wait_status(0)))"
}

func claudeMCPMonitorStart(s *claudeMCPService, arguments any) (any, error) {
	description, err := claudeMCPRequired(arguments, "description")
	if err != nil {
		return nil, err
	}
	command, err := claudeMCPRequired(arguments, "command")
	if err != nil {
		return nil, err
	}
	var timeout uint64
	if persistent, _ := claudeMCPBool(arguments, "persistent"); !persistent {
		var ok bool
		if timeout, ok = claudeMCPU64(arguments, "timeout_ms"); !ok {
			timeout = 300_000
		}
	}
	taskID := claudeMCPID()
	s.monitorsMu.Lock()
	if s.ctx.Err() != nil {
		s.monitorsMu.Unlock()
		return nil, errors.New("service is shutting down")
	}
	child := exec.Command("sh", "-c", command)
	child.Dir = s.cwd
	child.Env = []string{}
	for key, value := range s.environmentSnapshot() {
		child.Env = append(child.Env, key+"="+value)
	}
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Pipes the worker owns: exec's own pipes close when the shell is
	// reaped, which would drop what its descendants still write.
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		s.monitorsMu.Unlock()
		return nil, err
	}
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		stdout.Close()
		stdoutWriter.Close()
		s.monitorsMu.Unlock()
		return nil, err
	}
	child.Stdout, child.Stderr = stdoutWriter, stderrWriter
	err = child.Start()
	stdoutWriter.Close()
	stderrWriter.Close()
	if err != nil {
		stdout.Close()
		stderr.Close()
		s.monitorsMu.Unlock()
		return nil, err
	}
	pgid := child.Process.Pid
	ctx, cancel := context.WithCancel(s.ctx)
	events := &atomic.Uint64{}
	done := make(chan struct{})
	view := jsonvalue.Object{
		{Key: "task_id", Value: taskID},
		{Key: "description", Value: description},
		{Key: "command", Value: command},
		{Key: "started_at_ms", Value: time.Now().UnixMilli()},
		{Key: "timeout_ms", Value: timeout},
		{Key: "persistent", Value: timeout == 0},
	}
	s.monitors[taskID] = &claudeMCPMonitor{cancel: cancel, view: view.Clone(), events: events, done: done}
	s.monitorsMu.Unlock()
	go func() {
		defer close(done)
		// abort ends both readers at once, as aborting Rust's tasks drops
		// the pipes they read.
		var abortOnce sync.Once
		abort := func() {
			abortOnce.Do(func() {
				stdout.Close()
				stderr.Close()
			})
		}
		defer abort()
		output := make(chan struct{})
		go func() {
			defer close(output)
			chunks := make(chan []byte)
			go func() {
				defer close(chunks)
				buffer := make([]byte, 4096)
				for {
					n, err := stdout.Read(buffer)
					if n > 0 {
						select {
						case chunks <- slices.Clone(buffer[:n]):
						case <-ctx.Done():
							return
						}
					}
					if err != nil {
						if !errors.Is(err, io.EOF) && ctx.Err() == nil {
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
				if end || len(batch) >= 16384 || flush {
					if chunk, ok := claudeMCPTakeUTF8Chunk(&batch, end); ok {
						s.deliverWake(taskID, fmt.Sprintf("[mj-claude monitor %s: %s]\n%s", taskID, description, chunk))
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
					if !errors.Is(err, io.EOF) && ctx.Err() == nil {
						slog.Warn("monitor stderr failed", "error", err)
					}
					break
				}
			}
			tails <- tail
		}()
		// The leader is observed without being reaped, so its group id
		// stays reserved while this supervisor signals it.
		exited := make(chan error, 1)
		go func() { exited <- core.WaitForExitWithoutReaping(pgid) }()
		forget := func() {
			s.monitorsMu.Lock()
			delete(s.monitors, taskID)
			s.monitorsMu.Unlock()
		}
		reap := func(observed error) error {
			if observed != nil {
				slog.Warn("observe monitor exit failed", "error", observed)
			}
			return child.Wait()
		}
		var deadline <-chan time.Time
		if timeout != 0 {
			timer := time.NewTimer(time.Duration(timeout) * time.Millisecond)
			defer timer.Stop()
			deadline = timer.C
		}
		// Only this supervisor signals the group, and only before reaping.
		var waitErr error
		stopped, timedOut := false, false
		select {
		case <-ctx.Done():
			forget()
			claudeMCPKill(pgid, syscall.SIGTERM)
			claudeMCPKill(pgid, syscall.SIGKILL)
			waitErr = reap(<-exited)
			stopped = true
		case <-deadline:
			forget()
			claudeMCPKill(pgid, syscall.SIGTERM)
			claudeMCPKill(pgid, syscall.SIGKILL)
			waitErr = reap(<-exited)
			timedOut = true
		case observed := <-exited:
			forget()
			waitErr = reap(observed)
		}
		// Escaped descendants can retain pipes after the owned group
		// exits. Bound only this final drain; cancellation always remains
		// responsive.
		var tail []byte
		drained := func() bool {
			drain := time.NewTimer(time.Second)
			defer drain.Stop()
			for output != nil || tails != nil {
				select {
				case <-ctx.Done():
					return false
				case <-drain.C:
					return false
				case <-output:
					output = nil
				case tail = <-tails:
					tails = nil
				}
			}
			return true
		}()
		if !drained {
			abort()
			tail = nil
		}
		if !stopped && ctx.Err() == nil {
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				exitErr = nil
			}
			status := "timed out"
			if !timedOut {
				status = "exited: " + claudeMCPExitDebug(exitErr, waitErr)
			}
			detail := ""
			if waitErr != nil {
				detail = "\n" + core.LossyUTF8(tail)
			}
			s.deliverWake(taskID, fmt.Sprintf("[mj-claude monitor %s] %s%s", taskID, status, detail))
		}
	}()
	return view, nil
}

func claudeMCPMonitorStop(ctx context.Context, s *claudeMCPService, id string) (any, error) {
	s.monitorsMu.Lock()
	monitor, ok := s.monitors[id]
	if !ok {
		s.monitorsMu.Unlock()
		return nil, errors.New("unknown monitor")
	}
	delete(s.monitors, id)
	monitor.cancel()
	s.monitorsMu.Unlock()
	select {
	case <-monitor.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return jsonvalue.Object{{Key: "task_id", Value: id}, {Key: "stopped", Value: true}}, nil
}
