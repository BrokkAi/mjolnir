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

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const modulePrefix = "github.com/BrokkAi/mjolnir/go/"

var fieldValues = map[string][]string{
	"operation":   {"create", "suspend", "resume", "move", "destroy_stopped", "force_destroy", "stop_subagent", "cleanup"},
	"harness":     {"codex", "claude", "kimi", "grok", "muse", "muse-native", "open-code", "dsh", "antigravity", "mcode", "copilot", "vibe"},
	"target_kind": {"bare", "podman", "docker", "apple-container", "nitro"},
}

// Handler forwards records and emits classified error events. The sink is called
// synchronously and must not block; the spool's queue is unbounded.
type Handler struct {
	inner    slog.Handler
	sink     func(Event)
	identity core.BuildIdentity
	attrs    []slog.Attr
}

func NewHandler(inner slog.Handler, sink func(Event), identity core.BuildIdentity) *Handler {
	return &Handler{inner: inner, sink: sink, identity: identity}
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
	h.sink(Event{EventID: hex.EncodeToString(id[:]), Timestamp: record.Time.UTC().Format(time.RFC3339), Platform: "go", Level: "error", Release: "mjolnir@" + version, Environment: buildChannel(), Message: pkg + "." + fn, Fingerprint: []string{"log", pkg, fn}, Tags: EventTags{Schema: "1", Process: "daemon", OS: runtime.GOOS, Arch: runtime.GOARCH, Revision: revision}, Contexts: &EventContexts{Mj: LogContext{File: filepath.Base(frame.File), Line: frame.Line, ErrorClasses: names, Fields: fields}}})
	return err
}

func classifyError(err error, classes map[string]bool) {
	matched := false
	add := func(name string, yes bool) {
		if yes {
			classes[name] = true
			matched = true
		}
	}
	add("cancelled", errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled))
	var ne net.Error
	add("deadline", errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()))
	add("not_exist", errors.Is(err, fs.ErrNotExist))
	add("exist", errors.Is(err, fs.ErrExist))
	add("permission", errors.Is(err, fs.ErrPermission))
	add("closed", errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrClosed))
	add("eof", errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF))
	for _, item := range errnoClasses {
		add(item.name, errors.Is(err, item.err))
	}
	if !matched {
		classes["other"] = true
	}
}

type errnoClass struct {
	name string
	err  syscall.Errno
}

var errnoClasses = []errnoClass{
	{"ENOSPC", syscall.ENOSPC}, {"EDQUOT", syscall.EDQUOT}, {"EROFS", syscall.EROFS}, {"EACCES", syscall.EACCES}, {"EPERM", syscall.EPERM}, {"ENOENT", syscall.ENOENT}, {"EEXIST", syscall.EEXIST}, {"EBUSY", syscall.EBUSY}, {"EMFILE", syscall.EMFILE}, {"ENFILE", syscall.ENFILE}, {"EPIPE", syscall.EPIPE}, {"ECONNREFUSED", syscall.ECONNREFUSED}, {"ECONNRESET", syscall.ECONNRESET}, {"ETIMEDOUT", syscall.ETIMEDOUT}, {"EHOSTUNREACH", syscall.EHOSTUNREACH}, {"ENETUNREACH", syscall.ENETUNREACH},
}
