package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestHandlerPrivacy(t *testing.T) {
	var output bytes.Buffer
	var events []Event
	inner := slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})
	h := NewHandler(inner, func(e Event) { events = append(events, e) }, core.BuildIdentity{BuildID: "3.4.0+1234567"}, "daemon")
	logger := slog.New(h).With("secret", "canary-with", "operation", "create").WithGroup("outer")
	logger.Error("canary-message", "error", fmt.Errorf("/home/canary-path canary-host canary-token: %w", syscall.ENOSPC), "n", 8493973, "nested", slog.GroupValue(slog.String("hidden", "canary-nested"), slog.String("harness", "codex")), "operation", "canary-operation")
	if len(events) != 1 {
		t.Fatalf("events: %d", len(events))
	}
	e := events[0]
	if !strings.Contains(e.Message, "internal/telemetry.TestHandlerPrivacy") || !slices.Equal(e.Contexts.Mj.ErrorClasses, []string{"ENOSPC"}) || !reflect.DeepEqual(e.Contexts.Mj.Fields, map[string]string{"operation": "create", "harness": "codex"}) {
		t.Fatalf("unexpected event: %+v %+v", e, e.Contexts.Mj)
	}
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"canary", "8493973", "/home/"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatalf("leaked %q: %s", secret, data)
		}
	}
	pc, _, _, _ := runtime.Caller(0)
	record := slog.NewRecord(time.Now(), slog.LevelError, "canary-manual", pc)
	record.AddAttrs(slog.Any("error", errors.New("canary-error")))
	if err := h.Handle(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	data, _ = json.Marshal(events[1])
	if bytes.Contains(data, []byte("canary")) || !slices.Equal(events[1].Contexts.Mj.ErrorClasses, []string{"other"}) {
		t.Fatalf("manual event: %s", data)
	}
	zero := slog.NewRecord(time.Now(), slog.LevelError, "zero", 0)
	_ = h.Handle(context.Background(), zero)
	foreign := slog.NewRecord(time.Now(), slog.LevelError, "foreign", reflect.ValueOf(time.Now).Pointer())
	_ = h.Handle(context.Background(), foreign)
	marked := slog.NewRecord(time.Now(), slog.LevelError, "marked", pc)
	marked.AddAttrs(slog.Group("g", DoNotReport()))
	_ = h.Handle(context.Background(), marked)
	_ = h.WithAttrs([]slog.Attr{DoNotReport()}).Handle(context.Background(), record)
	if len(events) != 2 {
		t.Fatalf("unexpected events: %d", len(events))
	}
	if got := bytes.Count(output.Bytes(), []byte("\n")); got != 6 {
		t.Fatalf("inner received %d records: %s", got, output.String())
	}
	for _, message := range []string{"canary-message", "canary-manual", "zero", "foreign", "marked"} {
		if !strings.Contains(output.String(), message) {
			t.Fatalf("inner lost %s", message)
		}
	}
}

//go:noinline
func panicSiteAlpha(line *int) string {
	_, _, *line, _ = runtime.Caller(0)
	panic("alpha")
}

//go:noinline
func panicSiteBeta(line *int) string {
	_, _, *line, _ = runtime.Caller(0)
	return strings.Repeat("x", -1)
}

func TestHandlerReportsOriginalTaskPanicSites(t *testing.T) {
	var events []Event
	h := NewHandler(slog.NewTextHandler(&bytes.Buffer{}, nil), func(e Event) {
		events = append(events, e)
	}, core.BuildIdentity{}, "daemon")
	previous := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(previous) })

	check := func(fn string, line int, err error) {
		t.Helper()
		if err == nil || len(events) != 1 {
			t.Fatalf("%s: join error %v, events %+v", fn, err, events)
		}
		e := events[0]
		const pkg = "internal/telemetry"
		if e.Message != pkg+"."+fn || !slices.Equal(e.Fingerprint, []string{"log", pkg, fn}) {
			t.Errorf("%s: message %q, fingerprint %v", fn, e.Message, e.Fingerprint)
		}
		if site := e.Contexts.Mj; site.File != "handler_test.go" || site.Line != line {
			t.Errorf("%s: got %s:%d, want handler_test.go:%d", fn, site.File, site.Line, line)
		}
		events = nil
		slog.Error("action failed", "error", fmt.Errorf("action failed: %w", err))
		if len(events) != 0 {
			t.Fatalf("%s: duplicate events %+v", fn, events)
		}
	}

	var line int
	_, err := core.SpawnBlocking(func() string { return panicSiteAlpha(&line) }).Join(t.Context())
	check("panicSiteAlpha", line+1, err)
	_, err = core.SpawnOffAsyncWorkers(func(context.Context) string { return panicSiteBeta(&line) }).Join(t.Context())
	check("panicSiteBeta", line+1, err)
}

func TestHandlerReportsTaskPanicOnlyAtRecovery(t *testing.T) {
	var output bytes.Buffer
	var events []Event
	h := NewHandler(slog.NewTextHandler(&output, nil), func(e Event) {
		events = append(events, e)
	}, core.BuildIdentity{}, "daemon")
	previous := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(previous) })

	reported := async.PanicAsError("task failed")
	if len(events) != 1 || !strings.Contains(events[0].Message, "async.PanicAsError") {
		t.Fatalf("want one event at recovery, got %+v", events)
	}
	wrapped := fmt.Errorf("action failed: %w", reported)
	slog.Error("action failed", "reference", "action-7", "error", wrapped)
	if len(events) != 1 || !strings.Contains(output.String(), "reference=action-7") {
		t.Fatalf("want local action reference without another event, got %d events and %s", len(events), output.String())
	}
	slog.Error("cleanup failed", "error", errors.Join(wrapped, syscall.ENOSPC))
	if len(events) != 2 || !slices.Contains(events[1].Contexts.Mj.ErrorClasses, "ENOSPC") {
		t.Fatalf("missing independent cleanup failure: %+v", events)
	}
}

func TestFieldEnumerations(t *testing.T) {
	var harnesses []string
	for _, k := range core.HarnessKindAll {
		harnesses = append(harnesses, string(k))
	}
	operations := []string{string(wiretypes.RuntimeLifecycleKindCreate), string(wiretypes.RuntimeLifecycleKindSuspend), string(wiretypes.RuntimeLifecycleKindResume), string(wiretypes.RuntimeLifecycleKindMove), string(wiretypes.RuntimeLifecycleKindDestroyStopped), string(wiretypes.RuntimeLifecycleKindForceDestroy), string(wiretypes.RuntimeLifecycleKindStopSubagent), string(wiretypes.RuntimeLifecycleKindCleanup)}
	targets := []core.StoredTarget{core.StoredTargetBare{}, core.StoredTargetPodman{}, core.StoredTargetDocker{}, core.StoredTargetAppleContainer{}, core.StoredTargetNitro{}}
	var kinds []string
	for _, target := range targets {
		b, err := json.Marshal(target)
		if err != nil {
			t.Fatal(err)
		}
		var v struct {
			Kind string `json:"kind"`
		}
		if err = json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, v.Kind)
	}
	for key, want := range map[string][]string{"harness": harnesses, "operation": operations, "target_kind": kinds} {
		got := slices.Clone(fieldValues[key])
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v != %v", key, got, want)
		}
	}
}

func TestErrorClasses(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want []string
	}{
		{context.Canceled, []string{"cancelled"}},
		{core.ErrOperationCancelled, []string{"cancelled"}},
		{context.DeadlineExceeded, []string{"deadline"}},
		{syscall.ENOENT, []string{"ENOENT", "not_exist"}},
		{syscall.EACCES, []string{"EACCES", "permission"}},
		{errors.Join(context.Canceled, errors.New("private")), []string{"cancelled"}},
	} {
		got := map[string]bool{}
		classifyError(fmt.Errorf("wrapped: %w", tc.err), got)
		var names []string
		for name := range got {
			names = append(names, name)
		}
		slices.Sort(names)
		if !slices.Equal(names, tc.want) {
			t.Errorf("%v: %v, want %v", tc.err, names, tc.want)
		}
	}
}
