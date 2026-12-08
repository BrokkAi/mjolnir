// Port of mj-cli/src/dashboard/auto_afk.rs.
//
// Coalesced reporting of operator input to the daemon.

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

const (
	minReportInterval = time.Second
	reportTimeout     = 30 * time.Second
)

type activitySignal struct {
	enabled    bool
	away       bool
	generation uint64
	// discardedThrough: input at or below this value happened before the
	// latest disabled/away transition and must never be replayed after a
	// later re-enable.
	discardedThrough uint64
}

// activityTransport reports one input generation to the daemon. ctx carries
// the report's deadline; when it ends the report is abandoned, as Rust drops
// the future.
type activityTransport interface {
	report(ctx context.Context, generation uint64) error
}

type daemonActivityTransport struct {
	client *client.HttpDaemonClient
}

// report: the client is taken out of the transport while the request is in
// flight and put back only once the daemon acknowledged it. If the deadline
// ends the report, the connection, which may be half consumed, is dropped
// with it.
func (t *daemonActivityTransport) report(ctx context.Context, generation uint64) error {
	api := t.client
	t.client = nil
	if api == nil {
		daemon, err := client.ConnectExisting(ctx)
		if err != nil {
			return err
		}
		defer daemon.Close()
		if api, err = daemon.HTTP(ctx); err != nil {
			return err
		}
	}
	if err := api.RecordOperatorActivity(ctx); err != nil {
		return fmt.Errorf("record operator activity: %w", err)
	}
	t.client = api
	return nil
}

// autoAfkReporter is one supervised sender for the dashboard lifetime. The
// watch keeps only the latest signal, so input during a slow request
// produces one trailing report rather than a queue of per-event tasks.
type autoAfkReporter struct {
	// signal is the watch sender; nil once shutdown dropped it.
	signal *sessionruntime.WatchSender[activitySignal]
	// errors is the receiving end of Rust's mpsc::channel(1).
	errors chan string
	task   *core.JoinHandle[struct{}]
	// abort ends the reporter's context (JoinHandle::abort).
	abort context.CancelFunc
	state activitySignal
}

func newAutoAfkReporter(enabled bool, away bool) *autoAfkReporter {
	state := activitySignal{enabled: enabled, away: away}
	signal, receiver := sessionruntime.NewWatch(state)
	errs := make(chan string, 1)
	ctx, abort := context.WithCancel(context.Background())
	task := core.Spawn(func() struct{} {
		defer abort()
		runReporter(ctx, receiver, errs, &daemonActivityTransport{}, minReportInterval, reportTimeout)
		return struct{}{}
	})
	return &autoAfkReporter{
		signal: signal,
		errors: errs,
		task:   task,
		abort:  abort,
		state:  state,
	}
}

func (r *autoAfkReporter) configure(enabled bool, away bool) {
	becameGated := (!enabled || away) && (r.state.enabled && !r.state.away)
	r.state.enabled = enabled
	r.state.away = away
	if becameGated {
		r.state.discardedThrough = r.state.generation
	}
	if r.signal != nil {
		r.signal.SendReplace(r.state)
	}
}

func (r *autoAfkReporter) setEnabled(enabled bool) {
	r.configure(enabled, r.state.away)
}

func (r *autoAfkReporter) input() {
	if !r.state.enabled || r.state.away {
		return
	}
	r.state.generation++
	if r.signal != nil {
		r.signal.SendReplace(r.state)
	}
}

// shutdown drops the sender, lets the reporter finish for up to two
// seconds, then aborts it.
func (r *autoAfkReporter) shutdown() {
	if r.signal != nil {
		// Dropping the sender is what lets the reporter return.
		r.signal.Close()
		r.signal = nil
	}
	task := r.task
	if task == nil {
		return
	}
	r.task = nil
	grace := time.NewTimer(2 * time.Second)
	defer grace.Stop()
	select {
	case <-task.Done():
		if _, err := task.Join(context.Background()); err != nil {
			slog.Warn("auto-AFK reporter task failed during shutdown", "error", err.Error())
		}
	case <-grace.C:
		r.abort()
	}
}

// drop is Rust's Drop: abort a reporter shutdown did not take.
func (r *autoAfkReporter) drop() {
	if r.task != nil {
		r.task = nil
		if r.abort != nil {
			r.abort()
		}
	}
}

// isOperatorInput is crossterm's Key, Mouse and Paste events: every key and
// mouse message, presses and releases alike.
func isOperatorInput(event tea.Msg) bool {
	switch event.(type) {
	case tea.KeyMsg, tea.MouseMsg, tea.PasteMsg:
		return true
	}
	return false
}

// runReporter reports each eligible generation the signal watch publishes,
// at most one per interval, each bounded by timeout. It returns once the
// sender is dropped with nothing unseen, or when ctx ends (abort). Reports
// that fail send one message per distinct error to failures, without
// waiting for room (Rust's try_send on a channel of one).
func runReporter(ctx context.Context, signal *sessionruntime.WatchReceiver[activitySignal], failures chan<- string, transport activityTransport, interval time.Duration, timeout time.Duration) {
	var reportedGeneration uint64
	var lastReport *time.Time
	var lastError *string
	for {
		if signal.Changed(ctx) != nil {
			return
		}
		current := signal.BorrowAndUpdate()
		if !eligibleGeneration(current, reportedGeneration) {
			continue
		}
		if lastReport != nil {
			if sleepContext(ctx, time.Until(lastReport.Add(interval))) != nil {
				return
			}
		}
		current = signal.BorrowAndUpdate()
		if !eligibleGeneration(current, reportedGeneration) {
			continue
		}
		// Mark the generation before sending. A newer signal arriving
		// during the request remains visible in the watch for one trailing
		// report once this request completes.
		reportedGeneration = current.generation
		now := time.Now()
		lastReport = &now
		reportCtx, cancel := context.WithTimeout(ctx, timeout)
		err := transport.report(reportCtx, current.generation)
		expired := errors.Is(reportCtx.Err(), context.DeadlineExceeded)
		cancel()
		if ctx.Err() != nil {
			// Aborted: the future is dropped before it reports anything.
			return
		}
		if err != nil && expired {
			// tokio::time::timeout's Elapsed, with the context the caller
			// adds, as anyhow's alternate format writes the chain.
			err = errors.New("daemon did not acknowledge operator activity before its deadline: deadline has elapsed")
		}
		if err == nil {
			lastError = nil
			continue
		}
		message := fmt.Sprintf("Could not report dashboard input: %v", err)
		if lastError == nil || *lastError != message {
			select {
			case failures <- message:
			default:
			}
			lastError = &message
		}
	}
}

func eligibleGeneration(current activitySignal, reported uint64) bool {
	return current.enabled &&
		!current.away &&
		current.generation > reported &&
		current.generation > current.discardedThrough
}
