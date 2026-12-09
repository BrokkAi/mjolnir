package daemon

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// parkingTestExports is the stateful ParkingExports fixture shared by the
// API mailbox, wake and child-report tests.
type parkingTestExports struct {
	ExportRuntime
	mu             sync.Mutex
	records        map[string]core.SessionRecord
	checkins       []string
	closeRequests  [][3]string
	unparks        atomic.Int64
	unparkFailure  error
	deferUnpark    atomic.Bool
	awaitingReview atomic.Bool
	reviewUnknown  atomic.Bool
	protocol       uint32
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
func (e *parkingTestExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool) {
	r, ok := e.SessionRecord(id)
	return r, core.ChildLifeOf(r.State, false, false), ok
}
func (e *parkingTestExports) UnparkSubagent(_ context.Context, id string) error {
	e.unparks.Add(1)
	if e.deferUnpark.Swap(false) {
		return errors.New("a daemon upgrade handoff is waiting")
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
