package daemon

import (
	"context"
	"errors"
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
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func (e controllerAnswerExports) SetContainerSettings(context.Context, string, core.ContainerSettingsChange) (core.ContainerUpgradePreview, bool, error) {
	return core.ContainerUpgradePreview{}, false, e.err
}

func (e controllerAnswerExports) PurgeUntracked(context.Context, server.PurgeUntrackedRequest, *atomic.Bool) (server.PurgeUntrackedResponse, error) {
	return server.PurgeUntrackedResponse{}, e.err
}

func checkViewerActionFailure(t *testing.T, outcome server.ActionOutcome, want *core.Refusal) string {
	t.Helper()
	if want != nil {
		if refused, ok := outcome.(server.ActionOutcomeRefused); !ok || !refused.Refusal.Equal(*want) {
			t.Fatalf("outcome = %#v, want refusal %q", outcome, want.Message())
		}
		return ""
	}
	failed, ok := outcome.(server.ActionOutcomeFailed)
	if !ok || failed.Reference == "" {
		t.Fatalf("want failed action with reference, got %#v", outcome)
	}
	return failed.Reference
}

func TestViewerFailureLogAtErrorThreshold(t *testing.T) {
	shutdown := core.NewShutdownState()
	shutdown.ShutdownWith(core.NewRuntime(), core.BlockingWorkAbandon{}, 0)
	_, stopped := core.BlockOnWith(shutdown, func(context.Context) int { return 0 })
	cancelled := core.RefusalPrecondition("operation cancelled")
	busy := core.RefusalPrecondition("busy")
	handoff, _ := core.RefusalOf(core.UpgradeHandoffWaitingRefusal())
	apiHandoff := server.ApiFailureHandoff()
	expected := []struct {
		err  error
		want core.Refusal
	}{
		{context.Canceled, cancelled}, {core.ErrOperationCancelled, cancelled},
		{stopped, cancelled}, {async.ErrAborted, cancelled},
		{core.PreparationCancelled{}, cancelled},
		{core.RetryScheduled(fs.ErrPermission), core.RefusalPrecondition("Cleanup after the failed launch did not finish. Mjolnir will retry it automatically.")},
		{busy.Wrap(fs.ErrPermission), busy}, {handoff, handoff},
		{server.ApiFailureBadRequest("invalid"), core.RefusalUnusable("invalid")},
		{apiHandoff, core.RefusalPrecondition(apiHandoff.Message).WithCode(server.DaemonHandoffCode)},
	}
	for _, site := range []struct {
		name string
		run  func(*testing.T, error, *core.Refusal) string
	}{
		{"phoneActionFailure", func(t *testing.T, err error, want *core.Refusal) string {
			failure := phoneActionFailureOf(err)
			failure.log(71, nil)
			ref := checkViewerActionFailure(t, failure.outcome(actionReference(71)), want)
			detail := "see daemon log reference " + ref
			if want != nil {
				detail = want.Message()
			}
			if got := failure.conversationNotice(phoneNoticeAnswer, 71).English(); got != "Answer failed: "+detail {
				t.Fatalf("notice = %q, want detail %q", got, detail)
			}
			return ref
		}},
		{"bundleFailure", func(t *testing.T, err error, want *core.Refusal) string {
			got := bundleFailure(err)
			if want != nil {
				if refused, ok := got.(server.BundleFailureRefused); !ok || !refused.Refusal.Equal(*want) {
					t.Fatalf("bundle failure = %#v, want refusal %q", got, want.Message())
				}
			} else if _, ok := got.(server.BundleFailureController); !ok {
				t.Fatalf("want controller failure, got %#v", got)
			}
			return ""
		}},
		{"answerCreateProject", func(t *testing.T, err error, want *core.Refusal) string {
			got := answerCreateProject(core.CreatedProject{}, err)
			if !got.Failed || (want != nil && !got.Err.Equal(*want)) || (want == nil && !strings.Contains(got.Err.Message(), "daemon log")) {
				t.Fatalf("project answer for %v = %#v", err, got)
			}
			return ""
		}},
		{"newPreflightFailure", func(_ *testing.T, err error, _ *core.Refusal) string {
			newPreflightFailure(err, false, false)
			return ""
		}},
		{"resumePreflightFailure", func(_ *testing.T, err error, _ *core.Refusal) string {
			resumePreflightFailure("session", err)
			return ""
		}},
		{"joinViewerTask", func(_ *testing.T, err error, _ *core.Refusal) string {
			_, _ = joinViewerTask(async.Result[int]{Err: err})
			return ""
		}},
		{"controllerAnswer", func(t *testing.T, err error, _ *core.Refusal) string {
			_, _ = controllerAnswer(t.Context(), 0, err, false, "project catalog", "")
			return ""
		}},
		{"SetContainerSettings", func(t *testing.T, err error, want *core.Refusal) string {
			backend := ApiBackend{exports: controllerAnswerExports{err: err}}
			got, outer := backend.SetContainerSettings(t.Context(), "session", nil, nil)
			if outer != nil || !got.Failed {
				t.Fatalf("settings answer = %#v, %v", got, outer)
			}
			return checkViewerActionFailure(t, got.Err, want)
		}},
		{"PurgeUntracked", func(t *testing.T, err error, _ *core.Refusal) string {
			backend := ApiBackend{exports: controllerAnswerExports{err: err}}
			_, _ = backend.PurgeUntracked(t.Context(), server.PurgeUntrackedRequest{All: true})
			return ""
		}},
	} {
		t.Run(site.name, func(t *testing.T) {
			logs, captured := captureFailureEvents(t)

			for _, tc := range expected {
				site.run(t, fmt.Errorf("expected: %w", tc.err), &tc.want)
				events := captured()
				if logs.String() != "" || len(events) != 0 {
					t.Fatalf("%v reached the error log or telemetry: %s %+v", tc.err, logs.String(), events)
				}
			}
			cause := fmt.Errorf("open private checkout: %w", fs.ErrPermission)
			ref := site.run(t, cause, nil)
			events := captured()
			log := logs.String()
			if strings.Count(log, "level=ERROR") != 1 || strings.Count(log, cause.Error()) != 1 || len(events) != 1 {
				t.Fatalf("want one cause at ERROR and one telemetry event, got log %q and %d events", log, len(events))
			}
			if ref != "" && !strings.Contains(log, "reference="+ref) {
				t.Errorf("missing returned reference %q in %q", ref, log)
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
	return captureFailureEventsAt(t, slog.LevelError)
}

// captureFailureEventsAt also records the lines below ERROR that level lets
// through, for tests that show an expected failure was not an ERROR.
func captureFailureEventsAt(t *testing.T, level slog.Level) (*lifecycleLogBuffer, func() []telemetry.Event) {
	t.Helper()
	var logs lifecycleLogBuffer
	var mu sync.Mutex
	var events []telemetry.Event
	previous := slog.Default()
	inner := slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(telemetry.NewHandler(inner, func(e telemetry.Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}, core.BuildIdentity{}, "daemon")))
	t.Cleanup(func() { slog.SetDefault(previous) })

	return &logs, func() []telemetry.Event { mu.Lock(); defer mu.Unlock(); return slices.Clone(events) }
}

func checkViewerPanicLog(t *testing.T, log string, events []telemetry.Event, frame, ref string) {
	t.Helper()
	want := 1
	if ref != "" {
		want++
		if !strings.Contains(log, "reference="+ref) {
			t.Errorf("missing failure reference %q in %s", ref, log)
		}
	}
	if strings.Count(log, "level=ERROR") != want || strings.Count(log, "stack=") != 1 ||
		!strings.Contains(log, frame) || len(events) != 1 {
		t.Fatalf("want one panic stack and event, got %s and %d events", log, len(events))
	}
	if key := events[0].Fingerprint; len(key) != 3 || key[0] != "log" || key[1] != "internal/daemon" || !strings.Contains(key[2], frame) {
		t.Errorf("want panic fingerprint naming %s, got %q", frame, key)
	}
}

func TestJoinViewerTaskPanic(t *testing.T) {
	logs, events := captureFailureEvents(t)
	_, err := core.SpawnBlocking(func() int { panic("viewer failure") }).Join(t.Context())
	wrapped := fmt.Errorf("viewer: %w", err)
	if _, outer := joinViewerTask(async.Result[int]{Err: wrapped}); outer == nil {
		t.Fatal("panicked task succeeded")
	}
	checkViewerPanicLog(t, logs.String(), events(), "TestJoinViewerTaskPanic", "")

	// The "task panicked: " prefix alone does not mean the error was logged.
	if _, outer := joinViewerTask(async.Result[int]{Err: errors.New(err.Error())}); outer == nil ||
		!strings.Contains(logs.String(), "viewer request task failed") || len(events()) != 2 {
		t.Fatalf("ordinary failure: %v, log %s, events %d", outer, logs.String(), len(events()))
	}
}

type panicResumeExports struct{ listingExports }

func (panicResumeExports) ResumeWithoutRestore(string, *string, string, *wiretypes.RuntimeProjection) (*core.SessionRecord, error) {
	panic("resume failure")
}

func TestPreflightResumePanic(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	backend := ApiBackend{exports: panicResumeExports{}, preflightSlots: async.NewSemaphore(1)}
	logs, events := captureFailureEvents(t)
	got, err := backend.PreflightResume(t.Context(), "session", nil, "local-bare")
	failure, ok := got.Err.(server.PreflightFailureController)
	if err != nil || !got.Failed || !ok || !strings.Contains(failure.Message, "resume failure") || strings.Contains(failure.Message, "goroutine") {
		t.Fatalf("resume preflight: %#v, %v", got, err)
	}
	checkViewerPanicLog(t, logs.String(), events(), "ResumeWithoutRestore", "")
}

func TestSetContainerSettingsPanic(t *testing.T) {
	logs, events := captureFailureEvents(t)
	_, err := core.SpawnBlocking(func() int { panic("settings failure") }).Join(t.Context())
	backend := ApiBackend{exports: controllerAnswerExports{err: err}}
	got, outer := backend.SetContainerSettings(t.Context(), "session", nil, nil)
	if outer != nil || !got.Failed {
		t.Fatalf("settings answer = %#v, %v", got, outer)
	}
	ref := checkViewerActionFailure(t, got.Err, nil)
	checkViewerPanicLog(t, logs.String(), events(), "TestSetContainerSettingsPanic", ref)
}

func TestSpawnPhoneActionPanic(t *testing.T) {
	logs, events := captureFailureEvents(t)
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	defer answer.Drop()
	done := async.NewUnbounded[phoneActionDone]()
	action := server.ControllerActionResume{SessionID: "session"}
	control := phoneActionControlForAction(action)
	control.lifecycle = nil // trigger runPhoneAction's lifecycle invariant
	spawnPhoneAction(t.Context(), phoneActionSpawn{
		action: action, control: control, actionID: 71, sessionID: &action.SessionID,
		admissionReply: reply, done: done,
	})
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	if _, err := answer.Recv(ctx); !errors.Is(err, async.ErrChannelClosed) {
		t.Fatalf("expected dropped admission reply, got %v", err)
	}
	result, ok := done.Recv(ctx)
	if !ok || result.failure == nil {
		t.Fatalf("missing failed completion: %#v", result)
	}
	result.failure.log(result.actionID, result.sessionID)
	ref := checkViewerActionFailure(t, result.failure.outcome(actionReference(result.actionID)), nil)
	if got := result.failure.conversationNotice(phoneNoticeAnswer, result.actionID).English(); got != "Answer failed: see daemon log reference "+ref {
		t.Fatalf("notice = %q", got)
	}
	checkViewerPanicLog(t, logs.String(), events(), "runPhoneAction", ref)
	if !strings.Contains(logs.String(), "session_id=session") || !strings.Contains(logs.String(), "phone action task failed") {
		t.Fatalf("missing phone action context: %s", logs.String())
	}
}
