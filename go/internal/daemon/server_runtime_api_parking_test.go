package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// parkingTestExports is the stateful ParkingExports fixture shared by the
// API mailbox, wake and child-report tests.
type parkingTestExports struct {
	ExportRuntime
	config            core.Config
	mu                sync.Mutex
	records           map[string]core.SessionRecord
	checkins          []string
	closeRequests     [][3]string
	unparks           atomic.Int64
	holds             map[string]int
	unparkWithoutHold atomic.Bool
	unparkFailure     error
	deferUnpark       atomic.Bool
	awaitingReview    atomic.Bool
	reviewUnknown     atomic.Bool
	reviewCalls       atomic.Int64
	protocol          uint32
}

func newParkingTestExports(state core.SessionState, failure error, modern bool) *parkingTestExports {
	child := apiParentRecord("child-1", "helper")
	child.State = state
	protocol := core.RelayLegacyMailboxProtocol
	if modern {
		protocol = core.RelayProtocolVersion
	}
	return &parkingTestExports{records: map[string]core.SessionRecord{"parent-1": apiParentRecord("parent-1", "parent"), "child-1": child}, unparkFailure: failure, protocol: protocol}
}
func (e *parkingTestExports) CandidatePlacement(host server.CandidateHost) (CandidatePlacing, error) {
	record, found := e.SessionRecord(host.SessionID)
	return CandidatePlacing{Config: e.config, Session: record, Found: found}, nil
}

func (e *parkingTestExports) SessionRecord(id string) (core.SessionRecord, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.records[id]
	return r, ok
}
func (e *parkingTestExports) setChildState(state core.SessionState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.records["child-1"]
	r.State = state
	e.records["child-1"] = r
}
func (e *parkingTestExports) RecordSupervisorCheckin(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.checkins = append(e.checkins, id)
}
func (e *parkingTestExports) StartupStatus(ctx context.Context, id string) (sessionruntime.StartStatus, error) {
	return loadStartupStatus(ctx, id)
}
func (e *parkingTestExports) StartupContext(ctx context.Context, id string) (*string, sessionruntime.StartStatus, error) {
	return loadStartupContext(ctx, id)
}
func (e *parkingTestExports) CloseIsRequested(string) bool                      { return false }
func (e *parkingTestExports) InProgressCloseKind(string) (core.CloseKind, bool) { return "", false }
func (e *parkingTestExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	r, ok := e.SessionRecord(id)
	return r, core.ChildLifeOf(r.State, false, false), false, ok
}
func (e *parkingTestExports) HoldSessionInput(id string) func() {
	e.mu.Lock()
	if e.holds == nil {
		e.holds = make(map[string]int)
	}
	e.holds[id]++
	e.mu.Unlock()
	return func() { e.mu.Lock(); defer e.mu.Unlock(); e.holds[id]-- }
}
func (e *parkingTestExports) EnsureSessionAwakeForInput(ctx context.Context, id string) (func(), error) {
	release := e.HoldSessionInput(id)
	if err := e.UnparkSession(ctx, id); err != nil {
		release()
		return nil, err
	}
	return release, nil
}
func (e *parkingTestExports) UnparkSession(_ context.Context, id string) error {
	e.mu.Lock()
	if e.holds[id] == 0 {
		e.unparkWithoutHold.Store(true)
	}
	e.mu.Unlock()
	e.unparks.Add(1)
	if e.deferUnpark.Swap(false) {
		return core.RefusalPrecondition("a daemon upgrade handoff is waiting").WithCode(core.HandoffRefusalCode)
	}
	if e.unparkFailure != nil {
		return e.unparkFailure
	}
	r, ok := e.SessionRecord(id)
	if ok && r.State == core.SessionStateParked {
		e.setChildState(core.SessionStateRunning)
	}
	return nil
}
func (e *parkingTestExports) CloseSubagentRequest(_ context.Context, id, parent, request string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closeRequests = append(e.closeRequests, [3]string{id, parent, request})
	return nil
}

func parkingTestBackend(exports *parkingTestExports) *ApiBackend {
	backend := NewApiBackend(client.NewSessionControl(apiControl{sessionID: "no-actor"}), noSessionStates, exports)
	return &backend
}

func (e *parkingTestExports) ChildReview(context.Context, string) childReview {
	e.reviewCalls.Add(1)
	if e.reviewUnknown.Load() {
		return childReviewUnknown
	}
	if e.awaitingReview.Load() {
		return childReviewOpen
	}
	return childReviewClosed
}
func (e *parkingTestExports) RuntimeProjection() (wiretypes.RuntimeProjection, bool, error) {
	return wiretypes.RuntimeProjection{}, false, nil
}

type parkingViewSession struct {
	client.SessionHandleBackend
	id   string
	view client.ManagedSessionView
}

func (s *parkingViewSession) SessionID() string                     { return s.id }
func (s *parkingViewSession) View() client.ManagedSessionView       { return s.view }
func (s *parkingViewSession) CloneBox() client.SessionHandleBackend { copy := *s; return &copy }
func (s *parkingViewSession) IsStopped() bool                       { return false }

type parkingViewControl struct {
	id   string
	view client.ManagedSessionView
}

func (c parkingViewControl) Session(_ context.Context, id string) (client.SessionHandle, error) {
	if id != c.id {
		return client.SessionHandle{}, errors.New("unknown session")
	}
	return client.NewSessionHandle(&parkingViewSession{id: id, view: c.view}), nil
}

func (e *parkingTestExports) QueueStartupSessionMessage(_ context.Context, id string, message queuedSessionMessage) error {
	commandID, step := sessionMessageStartupStep(&message)
	encoded, err := json.Marshal(step)
	if err != nil {
		return err
	}
	_, err = store.EnqueueStartupDeliveries([]store.StartupDelivery{{SessionID: id, CommandID: commandID, StepJSON: string(encoded), Phase: "pending"}})
	return err
}

type parkingSubmission struct {
	commandID string
	command   core.RelayCommand
}
type parkingScript struct {
	mu               sync.Mutex
	failures         []bool
	onFailure        func()
	onHandbackSubmit func()
	reservedSyncs    atomic.Int64
	syncCalls        atomic.Int64
	preSubmitSyncs   atomic.Int64
	connectedAfter   time.Time
	refusal          error
	submitted        *async.Unbounded[parkingSubmission]
}
type parkingScriptedSession struct {
	parkingViewSession
	script  *parkingScript
	ordinal uint64
}

func (s *parkingScriptedSession) CloneBox() client.SessionHandleBackend { copy := *s; return &copy }
func (s *parkingScriptedSession) View() client.ManagedSessionView {
	view := s.view
	if !s.script.connectedAfter.IsZero() && time.Now().Before(s.script.connectedAfter) {
		view.Connected = false
	}
	return view
}
func (s *parkingScriptedSession) HasChanged() (bool, error) { return false, nil }
func (s *parkingScriptedSession) Changed(ctx context.Context) (client.ManagedSessionView, error) {
	<-ctx.Done()
	return client.ManagedSessionView{}, ctx.Err()
}
func (s *parkingScriptedSession) EnqueueSubmit(_ context.Context, id string, command core.RelayCommand) (client.PendingRelaySubmit, error) {
	s.script.mu.Lock()
	var failure *bool
	if len(s.script.failures) > 0 {
		v := s.script.failures[0]
		failure = &v
		s.script.failures = s.script.failures[1:]
	}
	refusal := s.script.refusal
	s.script.refusal = nil
	s.script.mu.Unlock()
	if refusal != nil {
		return client.PendingRelaySubmit{}, refusal
	}
	if failure != nil {
		if s.script.onFailure != nil {
			s.script.onFailure()
		}
		return client.NewPendingRelaySubmit(func(context.Context) (uint64, error) {
			err := errors.New("session target is changing")
			if *failure {
				return 0, errors.Join(client.DeliveryUnconfirmed{}, err)
			}
			return 0, err
		}), nil
	}
	if handback, ok := command.(core.RelayCommandRecordLocalHandback); ok {
		s.script.preSubmitSyncs.Store(s.script.syncCalls.Load())
		if s.script.onHandbackSubmit != nil {
			s.script.onHandbackSubmit()
		}
		s.script.mu.Lock()
		op := s.view.Snapshot.Operational.Mut()
		journal := core.RelaySnapshot{RecordedHandbacks: core.DeepClone(op.RecordedHandbacks)}
		if core.RecordLocalHandback(&journal, &handback.Handback, false).Admission == core.HandbackAdmissionRecord {
			op.RecordedHandbacks = append(op.RecordedHandbacks, handback.Handback)
		}
		s.script.mu.Unlock()
	}
	if err := s.script.submitted.Send(parkingSubmission{commandID: id, command: command}); err != nil {
		return client.PendingRelaySubmit{}, err
	}
	return client.NewPendingRelaySubmit(func(context.Context) (uint64, error) { return s.ordinal, nil }), nil
}
func (s *parkingScriptedSession) EnqueueSync(context.Context) (client.PendingRelaySync, error) {
	s.script.syncCalls.Add(1)
	refused := false
	for {
		n := s.script.reservedSyncs.Load()
		if n == 0 {
			break
		}
		if s.script.reservedSyncs.CompareAndSwap(n, n-1) {
			refused = true
			break
		}
	}
	return client.NewPendingRelaySync(func(context.Context) error {
		if refused {
			return errors.New("session is reserved for a lifecycle operation")
		}
		return nil
	}), nil
}
func (s *parkingScriptedSession) RespondElicitation(context.Context, string, core.ElicitationResponse) error {
	return nil
}
func (s *parkingScriptedSession) StopBackgroundTask(context.Context, string, *core.StopBackgroundTaskIfIdle) error {
	return nil
}
func (s *parkingScriptedSession) Reviewer(context.Context, *string, client.ReviewerAction) (client.ReviewerOutcome, error) {
	return nil, errors.New("no reviewer in this fake")
}

type parkingScriptedControl struct{ session *parkingScriptedSession }

func (c parkingScriptedControl) Session(_ context.Context, id string) (client.SessionHandle, error) {
	if c.session.id != id {
		return client.SessionHandle{}, errors.New("unknown session")
	}
	return client.NewSessionHandle(c.session), nil
}
func (e *parkingTestExports) DismissStartupStatus(context.Context, string, *string) error { return nil }
func (s *parkingScriptedSession) ConfigResult(context.Context, string) (*l10n.Message, bool, error) {
	return nil, true, nil
}

type parkingMultiControl struct {
	mu    sync.Mutex
	views map[string]client.ManagedSessionView
}

func (c *parkingMultiControl) Session(_ context.Context, id string) (client.SessionHandle, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	view, ok := c.views[id]
	if !ok {
		return client.SessionHandle{}, errors.New("unknown session")
	}
	return client.NewSessionHandle(&parkingViewSession{id: id, view: core.DeepClone(view)}), nil
}

func (e *parkingTestExports) CancelOrWaitIdleAutoSuspend(context.Context, string) {}

func (e *parkingTestExports) HoldChildSettlement(ctx context.Context, id string) (childReview, func()) {
	return e.ChildReview(ctx, id), func() {}
}
