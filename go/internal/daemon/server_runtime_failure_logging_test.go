package daemon

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

func (e controllerAnswerExports) SetContainerSettings(context.Context, string, core.ContainerSettingsChange) (core.ContainerUpgradePreview, bool, error) {
	return core.ContainerUpgradePreview{}, false, e.err
}

func (e controllerAnswerExports) PurgeUntracked(context.Context, server.PurgeUntrackedRequest, *atomic.Bool) (server.PurgeUntrackedResponse, error) {
	return server.PurgeUntrackedResponse{}, e.err
}

func TestViewerFailureLogAtErrorThreshold(t *testing.T) {
	shutdown := core.NewShutdownState()
	shutdown.ShutdownWith(core.NewRuntime(), core.BlockingWorkAbandon{}, 0)
	_, stopped := core.BlockOnWith(shutdown, func(context.Context) int { return 0 })
	for _, site := range []struct {
		name string
		run  func(error)
	}{
		{"phoneActionFailure", func(err error) {
			failure := phoneActionFailureOf(err)
			failure.log(71, nil)
		}},
		{"bundleFailure", func(err error) { bundleFailure(err) }},
		{"newPreflightFailure", func(err error) { newPreflightFailure(err, false, false) }},
		{"resumePreflightFailure", func(err error) { resumePreflightFailure("session", err) }},
		{"joinViewerTask", func(err error) { _, _ = joinViewerTask(async.Result[int]{Err: err}) }},
		{"controllerAnswer", func(err error) { _, _ = controllerAnswer(t.Context(), 0, err, false, "project catalog", "") }},
		{"SetContainerSettings", func(err error) {
			backend := ApiBackend{exports: controllerAnswerExports{err: err}}
			_, _ = backend.SetContainerSettings(t.Context(), "session", nil, nil)
		}},
		{"PurgeUntracked", func(err error) {
			backend := ApiBackend{exports: controllerAnswerExports{err: err}}
			_, _ = backend.PurgeUntracked(t.Context(), server.PurgeUntrackedRequest{All: true})
		}},
	} {
		t.Run(site.name, func(t *testing.T) {
			logs, captured := captureFailureEvents(t)

			for _, expected := range []error{
				context.Canceled, core.ErrOperationCancelled, stopped, async.ErrAborted,
				core.PreparationCancelled{}, core.RetryScheduled(fs.ErrPermission),
				core.RefusalPrecondition("busy").Wrap(fs.ErrPermission), core.UpgradeHandoffWaitingRefusal(),
				server.ApiFailureBadRequest("invalid"), server.ApiFailureHandoff(),
			} {
				site.run(fmt.Errorf("expected: %w", expected))
				events := captured()
				if logs.String() != "" || len(events) != 0 {
					t.Fatalf("%v reached the error log or telemetry: %s %+v", expected, logs.String(), events)
				}
			}
			site.run(fmt.Errorf("open private checkout: %w", fs.ErrPermission))
			events := captured()
			if strings.Count(logs.String(), "open private checkout") != 1 || len(events) != 1 {
				t.Fatalf("want one cause at ERROR and one telemetry event, got log %q and %d events", logs.String(), len(events))
			}
			event := events[0]
			if !strings.Contains(event.Message, site.name) || !slices.Contains(event.Contexts.Mj.ErrorClasses, "permission") {
				t.Errorf("lost failure site or error class: %+v", event)
			}
		})
	}
}

func captureFailureEvents(t *testing.T) (*lifecycleLogBuffer, func() []telemetry.Event) {
	t.Helper()
	var logs lifecycleLogBuffer
	var mu sync.Mutex
	var events []telemetry.Event
	previous := slog.Default()
	inner := slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})
	slog.SetDefault(slog.New(telemetry.NewHandler(inner, func(e telemetry.Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}, core.BuildIdentity{}, "daemon")))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return &logs, func() []telemetry.Event { mu.Lock(); defer mu.Unlock(); return slices.Clone(events) }
}
