package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func NormalizeCapture(capture, consent string) (string, string) {
	switch capture {
	case CaptureOff, CaptureLocal, CaptureUpload:
	default:
		capture = CaptureOff
	}
	if !ValidConsent(consent) {
		consent = ""
	}
	return capture, consent
}

// WorkerLogReport removes the runtime's generic type marker from the site.
func WorkerLogReport(e Event, capture, consent string) core.RelayWorkerLogReport {
	c := e.Contexts.Mj
	return core.RelayWorkerLogReport{
		Nonce: e.EventID, Capture: capture, Consent: consent,
		Version: strings.TrimPrefix(e.Release, "mjolnir@"), Revision: e.Tags.Revision, Channel: e.Environment,
		OS: e.Tags.OS, Arch: e.Tags.Arch, Timestamp: e.Timestamp,
		Function: strings.ReplaceAll(e.Message, "[...]", ""),
		File:     c.File, Line: c.Line, ErrorClasses: c.ErrorClasses, Fields: c.Fields,
	}
}

func ValidWorkerLogNonce(id string) bool { return eventIDPattern.MatchString(id) }

// WorkerLogEvent trusts the worker to resolve the site, but validates every
// field. An empty field with ok=false means collection was deliberately off.
func WorkerLogEvent(r core.RelayWorkerLogReport, current Decision) (Event, string, bool, string) {
	invalid := func(field string) (Event, string, bool, string) { return Event{}, "", false, field }
	h := CrashHeader{Schema: 1, OS: r.OS, Arch: r.Arch, Version: r.Version, Revision: r.Revision, Channel: r.Channel, Capture: r.Capture, Consent: r.Consent}
	if field := validHeaderFields(h); field != "" {
		return invalid(field)
	}
	if !ValidWorkerLogNonce(r.Nonce) {
		return invalid("nonce")
	}
	if t, err := time.Parse(time.RFC3339, r.Timestamp); err != nil || t.UTC().Format(time.RFC3339) != r.Timestamp {
		return invalid("timestamp")
	}
	m := clientFunction.FindStringSubmatch(r.Function)
	if m == nil {
		return invalid("function")
	}
	if !clientFilename.MatchString(r.File) {
		return invalid("file")
	}
	if r.Line <= 0 {
		return invalid("line")
	}
	for i, name := range r.ErrorClasses {
		if (i > 0 && name <= r.ErrorClasses[i-1]) || (name != otherClass && !slices.ContainsFunc(errorClasses, func(c errorClass) bool { return name == c.name })) {
			return invalid("error_classes")
		}
	}
	for key, value := range r.Fields {
		if !slices.Contains(fieldValues[key], value) {
			return invalid("fields")
		}
	}
	destination := crashDestination(r.Capture, r.Consent, current)
	if destination == "" {
		return invalid("")
	}
	if r.ErrorClasses == nil {
		r.ErrorClasses = []string{}
	}
	if r.Fields == nil {
		r.Fields = map[string]string{}
	}
	hash := sha256.Sum256([]byte("worker-log:" + r.Nonce))
	e := newLogEvent(Event{
		EventID: hex.EncodeToString(hash[:16]), Timestamp: r.Timestamp,
		Release: "mjolnir@" + r.Version, Environment: r.Channel,
		Tags: EventTags{Process: "worker", OS: r.OS, Arch: r.Arch, Revision: r.Revision},
	}, m[1], r.Function[len(m[1])+1:], LogContext{File: r.File, Line: r.Line, ErrorClasses: r.ErrorClasses, Fields: r.Fields})
	return e, destination, true, ""
}

var workerLogs atomic.Pointer[async.Unbounded[Event]]
var workerLogsStarted atomic.Bool

func QueueWorkerLog(e Event) {
	if q := workerLogs.Load(); q != nil {
		_ = q.Send(e) // queue is never closed
	}
}

// StartWorkerLogs starts the writer while this process owns root; the
// returned function stops it. Like StartSpool, stopping never waits for the
// writer, so a stalled `worker-errors` cannot hold the worker's stop,
// suspend or replacement. A write still in the kernel can only add one
// uniquely named report inside an existing root.
func StartWorkerLogs(root, capture, consent string) func() {
	capture, consent = NormalizeCapture(capture, consent)
	if !workerLogsStarted.CompareAndSwap(false, true) || capture == CaptureOff {
		return func() {}
	}
	q := async.NewUnbounded[Event]()
	ctx, cancel := context.WithCancel(context.Background())
	workerLogs.Store(q)
	go func() {
		defer func() {
			workerLogs.CompareAndSwap(q, nil)
			cancel()
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("worker telemetry writer panicked", slog.String("panic", p.Error()), slog.Any("stack", p.Stack), DoNotReport())
			}
		}()
		failures := map[spoolFailure]bool{}
		for {
			e, ok := q.Recv(ctx)
			if !ok || ctx.Err() != nil {
				return
			}
			if err := publishWorkerLog(root, WorkerLogReport(e, capture, consent)); err != nil {
				cause := classifySpoolFailure(err)
				if !failures[cause] {
					failures[cause] = true
					slog.Warn("could not save worker error report, will retry on the next error", "error", err)
				}
			} else {
				clear(failures)
			}
		}
	}()
	return func() { workerLogs.CompareAndSwap(q, nil); cancel() }
}

func publishWorkerLog(root string, r core.RelayWorkerLogReport) error {
	path := filepath.Join(root, "worker-errors")
	// One level only, so a write that outlives the root never recreates it.
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	dir, err := core.ConfinedDirOpenRoot(path)
	if err != nil {
		return err
	}
	if dir == nil {
		return errors.New("worker error directory missing")
	}
	defer dir.Close() //nolint:errcheck // directory handle
	data, err := core.SerdeJSON(r)
	if err != nil {
		return err
	}
	if hook := publishHook.Load(); hook != nil {
		if done := (*hook)(); done != nil {
			defer done()
		}
	}
	return dir.WriteAtomically(r.Nonce+".json", data, core.PublishCreateNew)
}
