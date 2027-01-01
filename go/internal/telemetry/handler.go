package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const modulePrefix = "github.com/BrokkAi/mjolnir/go/"

var fieldValues = map[string][]string{
	"operation":   {"create", "suspend", "resume", "move", "destroy_stopped", "force_destroy", "stop_subagent", "cleanup"},
	"harness":     {"codex", "claude", "kimi", "grok", "muse", "muse-native", "open-code", "dsh", "antigravity", "mcode", "copilot", "vibe", "river"},
	"target_kind": {"bare", "podman", "docker", "apple-container", "nitro"},
}

// Handler forwards records and emits classified error events. The sink is called
// synchronously and must not block; the spool's queue is unbounded.
type Handler struct {
	inner    slog.Handler
	sink     func(Event)
	identity core.BuildIdentity
	process  string
	attrs    []slog.Attr
}

func NewHandler(inner slog.Handler, sink func(Event), identity core.BuildIdentity, process string) *Handler {
	return &Handler{inner: inner, sink: sink, identity: identity, process: process}
}
func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	copyHandler := *h
	copyHandler.inner = h.inner.WithAttrs(attrs)
	copyHandler.attrs = append(slices.Clone(h.attrs), attrs...)
	return &copyHandler
}
func (h *Handler) WithGroup(name string) slog.Handler {
	copyHandler := *h
	copyHandler.inner = h.inner.WithGroup(name)
	return &copyHandler
}
func (h *Handler) Handle(ctx context.Context, record slog.Record) error {
	err := h.inner.Handle(ctx, record)
	if record.Level < slog.LevelError || record.PC == 0 {
		return err
	}
	frame, _ := runtime.CallersFrames([]uintptr{record.PC}).Next()
	if !strings.HasPrefix(frame.Function, modulePrefix) {
		return err
	}
	name := strings.TrimPrefix(frame.Function, modulePrefix)
	slash := strings.LastIndexByte(name, '/')
	dot := strings.IndexByte(name[slash+1:], '.')
	if dot < 0 {
		return err
	}
	dot += slash + 1
	pkg, fn := name[:dot], name[dot+1:]
	classes := map[string]bool{}
	fields := map[string]string{}
	skip := false
	var visit func(slog.Attr)
	visit = func(a slog.Attr) {
		v := a.Value.Resolve()
		if v.Kind() == slog.KindGroup {
			for _, child := range v.Group() {
				visit(child)
			}
			return
		}
		if a.Key == doNotReportKey && v.Kind() == slog.KindBool && v.Bool() {
			skip = true
		}
		if v.Kind() == slog.KindAny {
			if e, ok := v.Any().(error); ok && e != nil {
				// A caller can add a local reference to the panic. The
				// stack-bearing record already supplied the event.
				if async.IsReportedTaskPanic(e) {
					skip = true
					return
				}
				classifyError(e, classes)
			}
		}
		allowed, ok := fieldValues[a.Key]
		if !ok {
			return
		}
		var value string
		if v.Kind() == slog.KindString {
			value = v.String()
		} else if v.Kind() == slog.KindAny {
			if s, ok := v.Any().(fmt.Stringer); ok {
				value = s.String()
			} else if raw := reflect.ValueOf(v.Any()); raw.IsValid() && raw.Kind() == reflect.String {
				value = raw.String()
			}
		}
		if slices.Contains(allowed, value) {
			fields[a.Key] = value
		}
	}
	for _, a := range h.attrs {
		visit(a)
	}
	record.Attrs(func(a slog.Attr) bool { visit(a); return true })
	if skip {
		return err
	}
	var id [16]byte
	if _, e := rand.Read(id[:]); e != nil {
		return err
	}
	names := make([]string, 0, len(classes))
	for c := range classes {
		names = append(names, c)
	}
	slices.Sort(names)
	version, revision, _ := strings.Cut(h.identity.BuildID, "+")
	h.sink(newLogEvent(Event{
		EventID: hex.EncodeToString(id[:]), Timestamp: record.Time.UTC().Format(time.RFC3339),
		Release: "mjolnir@" + version, Environment: buildChannel(),
		Tags: EventTags{Process: h.process, OS: runtime.GOOS, Arch: runtime.GOARCH, Revision: revision},
	}, pkg, fn, LogContext{File: filepath.Base(frame.File), Line: frame.Line, ErrorClasses: names, Fields: fields}))
	return err
}

func newLogEvent(e Event, pkg, fn string, site LogContext) Event {
	e.Platform = "go"
	e.Level = "error"
	e.Tags.Schema = "1"
	e.Message = pkg + "." + fn
	e.Fingerprint = []string{"log", pkg, fn}
	e.Contexts = &EventContexts{Mj: site}
	return e
}

type errorClass struct {
	name   string
	causes []error
}

const otherClass = "other"

var errorClasses = []errorClass{
	{"cancelled", []error{context.Canceled, core.ErrOperationCancelled}},
	{"deadline", []error{context.DeadlineExceeded, os.ErrDeadlineExceeded}},
	{"not_exist", []error{fs.ErrNotExist}},
	{"exist", []error{fs.ErrExist}},
	{"permission", []error{fs.ErrPermission}},
	{"closed", []error{net.ErrClosed, os.ErrClosed}},
	{"eof", []error{io.EOF, io.ErrUnexpectedEOF}},
	{"ENOSPC", []error{syscall.ENOSPC}},
	{"EDQUOT", []error{syscall.EDQUOT}},
	{"EROFS", []error{syscall.EROFS}},
	{"EACCES", []error{syscall.EACCES}},
	{"EPERM", []error{syscall.EPERM}},
	{"ENOENT", []error{syscall.ENOENT}},
	{"EEXIST", []error{syscall.EEXIST}},
	{"EBUSY", []error{syscall.EBUSY}},
	{"EMFILE", []error{syscall.EMFILE}},
	{"ENFILE", []error{syscall.ENFILE}},
	{"EPIPE", []error{syscall.EPIPE}},
	{"ECONNREFUSED", []error{syscall.ECONNREFUSED}},
	{"ECONNRESET", []error{syscall.ECONNRESET}},
	{"ETIMEDOUT", []error{syscall.ETIMEDOUT}},
	{"EHOSTUNREACH", []error{syscall.EHOSTUNREACH}},
	{"ENETUNREACH", []error{syscall.ENETUNREACH}},
}

func classifyError(err error, classes map[string]bool) {
	matched := false
	for _, item := range errorClasses {
		var ne net.Error
		if slices.ContainsFunc(item.causes, func(cause error) bool { return errors.Is(err, cause) }) || (item.name == "deadline" && errors.As(err, &ne) && ne.Timeout()) {
			classes[item.name] = true
			matched = true
		}
	}
	if !matched {
		classes[otherClass] = true
	}
}
