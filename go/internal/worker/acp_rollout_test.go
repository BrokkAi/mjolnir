package worker

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type blockedRollout struct {
	collect bool
	started chan context.Context
	release chan struct{}
}

func (r blockedRollout) wait(ctx context.Context) rolloutRead {
	r.started <- ctx
	select {
	case <-r.release:
	case <-ctx.Done():
	}
	return rolloutRead{next: r, err: ctx.Err()}
}

func (r blockedRollout) begin(ctx context.Context, _, _ string) rolloutRead {
	if r.collect {
		return rolloutRead{next: r}
	}
	return r.wait(ctx)
}

func (r blockedRollout) results(ctx context.Context) rolloutRead { return r.wait(ctx) }

func TestCodexRolloutCommands(t *testing.T) {
	for _, phase := range []string{"begin", "results"} {
		for _, action := range []string{"interrupt", "cancel", "close", "shutdown"} {
			t.Run(phase+"/"+action, func(t *testing.T) {
				stdin, output := io.Pipe()
				peer := startApprovalPeer(t, approvalKind{harness: core.HarnessKindCodex, policy: core.ExecutionPolicyConfiguredApprovals}, output, nil)
				frames := readApprovalFrames(t, stdin)
				reply := func(method string, result any) {
					t.Helper()
					var frame struct {
						ID     int
						Method string
					}
					rtNoErr(json.Unmarshal([]byte(frames.next()), &frame))
					rtEqual(t, frame.Method, method)
					peer.send(map[string]any{"id": frame.ID, "result": result})
				}
				requests, received := async.NewMpsc[CommandRequest](4)
				s := peer.s
				turnCtx, shutdown := context.WithCancel(t.Context())
				defer shutdown()
				s.ctx = turnCtx
				s.requests, s.opened, s.mcodeStaleTurnRestarted = received, NewShared[*OpenedSession](nil), new(bool)
				s.spec.Environment["CODEX_HOME"] = t.TempDir()
				reader := blockedRollout{phase == "results", make(chan context.Context, 1), make(chan struct{})}
				s.rollout = reader
				done := make(chan error, 1)
				go func() {
					_, _, err := s.prompt("turn", []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "work"}}})
					done <- err
				}()
				if reader.collect {
					reply("session/prompt", map[string]any{"stopReason": "max_tokens"})
				}
				ctx := awaitApproval(t, "read never started", reader.started)
				next := func() core.RuntimeEvent {
					t.Helper()
					awaitApproval(t, "command not handled during read", peer.queue.rx.Ready())
					event, _, _ := peer.queue.rx.TryRecv()
					return event
				}
				if action == "shutdown" {
					shutdown()
					if err := awaitApproval(t, "shutdown blocked", done); err != context.Canceled {
						t.Fatalf("shutdown returned %v", err)
					}
					awaitApproval(t, "read not cancelled", ctx.Done())
					return
				}
				if action == "close" {
					rtNoErr(requests.Send(t.Context(), CommandRequestClose{RequestID: "close"}))
					reply("session/close", map[string]any{})
					rtNoErr(awaitApproval(t, "close blocked", done))
					awaitApproval(t, "read not cancelled", ctx.Done())
					return
				}
				var command CommandRequest = CommandRequestCancelTurnFor{RequestID: "stop", ActivePromptID: "turn"}
				if action == "cancel" {
					command = CommandRequestCancel{RequestID: "stop"}
				}
				rtNoErr(requests.Send(t.Context(), command))
				event := next()
				want := "Cancelled"
				if reader.collect {
					if rejected, ok := event.(core.RuntimeEventCommandRejected); !ok || rejected.RequestID != "stop" {
						t.Fatalf("expected stale cancel rejection, got %#v", event)
					}
					close(reader.release)
					want = "MaxTokens"
				} else {
					if applied, ok := event.(core.RuntimeEventCancelApplied); !ok || applied.RequestID != "stop" {
						t.Fatalf("expected local cancel, got %#v", event)
					}
					awaitApproval(t, "read not cancelled", ctx.Done())
				}
				rtNoErr(awaitApproval(t, "prompt blocked", done))
				if finished, ok := next().(core.RuntimeEventPromptFinished); !ok || finished.StopReason != want {
					t.Fatalf("finished %#v, want %s", finished, want)
				}
				rtEqual(t, peer.queue.rx.Len(), 0)
				rtNoErr(output.Close())
				if frame := awaitApproval(t, "frame reader did not stop", frames.lines); frame != "" {
					t.Fatalf("unexpected ACP frame %s", frame)
				}
			})
		}
	}
}
