// Port of mj-daemon/src/daemon/session_lifecycle.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func (r *RuntimeState) joinLifecycle(sessionID string, kind lifecycleKind, key string) (startedLifecycle, bool, error) {
	joined, err := withOwner2(r, func(owner *runtimeStateOwner) (*startedLifecycle, error) {
		if err := owner.ensureAvailable(); err != nil {
			return nil, err
		}
		active, ok := owner.lifecycle[sessionID]
		if !ok || !active.isJoinable() || active.checkRequest(sessionID, kind, &key, nil, false, false) != nil {
			return nil, nil
		}
		var destroyAdmission *core.UpgradeWork
		if kind == lifecycleKindForceDestroy {
			slot := active.upgradeWork.Lock()
			if *slot != nil {
				destroyAdmission = (*slot).Clone()
			}
			active.upgradeWork.Unlock()
		}
		return &startedLifecycle{
			receipt:          client.LifecycleReceipt{SessionID: sessionID, OperationID: active.operationID},
			result:           active.result.Clone(),
			acceptance:       active.acceptance.Clone(),
			destroyAdmission: destroyAdmission,
		}, nil
	})
	if err != nil || joined == nil {
		return startedLifecycle{}, false, err
	}
	return *joined, true, nil
}

func (r *RuntimeState) startSessionLifecycle(ctx context.Context, request client.SessionLifecycleRequest) (client.LifecycleReceipt, error) {
	started, err := r.admitSessionLifecycle(ctx, request)
	if err != nil {
		return client.LifecycleReceipt{}, err
	}
	return started.accepted(ctx)
}

func (r *RuntimeState) admitSessionLifecycle(ctx context.Context, request client.SessionLifecycleRequest) (startedLifecycle, error) {
	switch request := request.(type) {
	case client.SessionLifecycleRequestSuspend:
		return r.startSuspendSession(ctx, request.SessionID, core.SuspendConsent{
			Interrupt:           request.Interrupt,
			DiscardUntracked:    request.DiscardUntracked,
			AbortOperations:     request.AbortOperations,
			WithoutCheckpoint:   request.WithoutCheckpoint,
			ConfirmNoCheckpoint: request.ConfirmNoCheckpoint,
			HistoryOnly:         request.HistoryOnly,
		})
	case client.SessionLifecycleRequestRestart:
		return r.startRestartSession(ctx, request.SessionID, request.AcknowledgeContainerRecreation, nil)
	case client.SessionLifecycleRequestResume:
		return r.startResumeSession(ctx, request.Request, NewLifecycleControl())
	case client.SessionLifecycleRequestMove:
		return r.startMoveSession(ctx, request.Request, NewLifecycleControl())
	case client.SessionLifecycleRequestDestroyStopped:
		return r.startDestroySession(ctx, request.SessionID, controller.BranchDispositionKeep, lifecycleKindForceDestroy, destroyRequestAwaitingReceipt)
	case client.SessionLifecycleRequestForceDestroy:
		return r.startDestroySession(ctx, request.SessionID, controller.BranchDispositionKeep, lifecycleKindForceDestroy, destroyRequestAwaitingReceipt)
	}
	return startedLifecycle{}, fmt.Errorf("unknown session lifecycle request %T", request)
}

func (r *RuntimeState) waitSessionLifecycle(ctx context.Context, receipt client.LifecycleReceipt) (client.LifecycleCompletion, error) {
	type observed struct {
		result lifecycleWatch
		kind   lifecycleKind
	}
	found, err := withOwner2(r, func(owner *runtimeStateOwner) (*observed, error) {
		if err := owner.ensureAvailable(); err != nil {
			return nil, err
		}
		active, ok := owner.lifecycle[receipt.SessionID]
		if ok && active.operationID == receipt.OperationID {
			return &observed{result: active.result.Clone(), kind: active.kind}, nil
		}
		for _, completed := range owner.completed {
			if completed.receipt == receipt {
				return &observed{result: completed.result.Clone(), kind: completed.kind}, nil
			}
		}
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return client.LifecycleCompletionLifecycleObservationUnavailable{Receipt: receipt}, nil
	}
	defer found.result.Close()
	result, err := runtimeStateWaitLifecycleResult(ctx, found.result)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		failure := lifecycleFailureOf(err)
		completion := client.LifecycleCompletionLifecycleFailed{Detail: failure.publicMessage(found.kind.failurePrefix(), receipt.OperationID)}
		if failure.refusal != nil {
			completion.Code, _ = failure.refusal.Code()
		}
		return completion, nil
	}
	switch result := result.(type) {
	case daemonLifecycleResultDone, daemonLifecycleResultDeferredCleanup:
		return client.LifecycleCompletionDone{}, nil
	case daemonLifecycleResultMove:
		return client.LifecycleCompletionMoveOutcome{Outcome: result.value}, nil
	case daemonLifecycleResultPark:
		return nil, errors.New("this operation is not a session lifecycle request")
	default:
		panic(fmt.Sprintf("unclassified lifecycle result %T", result))
	}
}

// dropDestroyAdmission gives back the destroy hold a consumed started
// lifecycle carries. Rust's `wait(self)` and `accepted(self)` take the value,
// which drops that hold when they return; a caller that keeps the hold
// through its acknowledgement takes `destroyAdmission` out first.
func (s *startedLifecycle) dropDestroyAdmission() {
	s.destroyAdmission.Release()
	s.destroyAdmission = nil
}

func (s *startedLifecycle) waitResult(ctx context.Context) (daemonLifecycleResult, error) {
	defer s.dropDestroyAdmission()
	return runtimeStateWaitLifecycleResult(ctx, s.result)
}

func (s *startedLifecycle) wait(ctx context.Context) (client.LifecycleCompletion, error) {
	result, err := s.waitResult(ctx)
	if err != nil {
		return nil, err
	}
	switch result := result.(type) {
	case daemonLifecycleResultDone, daemonLifecycleResultDeferredCleanup:
		return client.LifecycleCompletionDone{}, nil
	case daemonLifecycleResultMove:
		return client.LifecycleCompletionMoveOutcome{Outcome: result.value}, nil
	case daemonLifecycleResultPark:
		return nil, errors.New("not a session lifecycle operation")
	default:
		panic(fmt.Sprintf("unclassified lifecycle result %T", result))
	}
}

func (s *startedLifecycle) accepted(ctx context.Context) (client.LifecycleReceipt, error) {
	defer s.dropDestroyAdmission()
	return s.confirmAcceptance(ctx)
}

func (s *startedLifecycle) confirmAcceptance(ctx context.Context) (client.LifecycleReceipt, error) {
	for {
		if acceptance := s.acceptance.BorrowAndUpdate(); acceptance != nil {
			if acceptance.Err != nil {
				return client.LifecycleReceipt{}, lifecycleResultError(acceptance.Err)
			}
			return s.receipt, nil
		}
		if result := s.result.BorrowAndUpdate(); result != nil {
			// Preparation can publish acceptance and finish between the
			// two reads. Its receipt remains valid even on fast failure.
			if acceptance := s.acceptance.BorrowAndUpdate(); acceptance != nil {
				if acceptance.Err != nil {
					return client.LifecycleReceipt{}, lifecycleResultError(acceptance.Err)
				}
				return s.receipt, nil
			}
			if result.Err != nil {
				return client.LifecycleReceipt{}, lifecycleResultError(result.Err)
			}
			return client.LifecycleReceipt{}, errors.New("lifecycle operation completed without confirming acceptance")
		}
		select {
		case <-s.acceptance.ChangedReady():
			if err := s.acceptance.Changed(ctx); err != nil {
				if ctx.Err() != nil {
					return client.LifecycleReceipt{}, ctx.Err()
				}
				// A callback that fails before acceptance publishes its
				// failure through the existing supervised result watch.
				waiter := s.result.Clone()
				_, waitErr := runtimeStateWaitLifecycleResult(ctx, waiter)
				waiter.Close()
				if acceptance := s.acceptance.BorrowAndUpdate(); acceptance != nil {
					if acceptance.Err != nil {
						return client.LifecycleReceipt{}, lifecycleResultError(acceptance.Err)
					}
					return s.receipt, nil
				}
				if waitErr != nil {
					return client.LifecycleReceipt{}, waitErr
				}
				return client.LifecycleReceipt{}, errors.New("lifecycle admission stopped without acceptance")
			}
		case <-s.result.ChangedReady():
			if err := s.result.Changed(ctx); err != nil {
				if ctx.Err() != nil {
					return client.LifecycleReceipt{}, ctx.Err()
				}
				return client.LifecycleReceipt{}, fmt.Errorf("lifecycle admission lost its result: %w", err)
			}
		case <-ctx.Done():
			return client.LifecycleReceipt{}, ctx.Err()
		}
	}
}
