// Port of mj-daemon/src/daemon/delegation/dispatch.rs.

// Scheduling only: requests remain owned by the parent's durable worker queue.

package daemon

import (
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type identity = struct {
	V0 string
	V1 string
}

type phase interface{ isPhase() }

type phasePending struct {
	value time.Time
}

type phaseExecuting struct{}

type phaseRecovery struct {
	value time.Time
}

type phaseDelivery struct {
	v0 delegationResult
	v1 time.Time
}

type phaseDelivering struct {
	value delegationResult
}

type phaseFinished struct{}

func (phasePending) isPhase()    {}
func (phaseExecuting) isPhase()  {}
func (phaseRecovery) isPhase()   {}
func (phaseDelivery) isPhase()   {}
func (phaseDelivering) isPhase() {}
func (phaseFinished) isPhase()   {}

type entry struct {
	request core.SubagentToolRequest
	// The worker reported that a colocated target already accepted this
	// request, so execution must keep its mailbox route.
	peerAccepted bool
	phase        phase
	// Set by the running attempt while the session gate defers it. A
	// deferred attempt waits on its holder, so it does not occupy a slot
	// that other sessions' work needs.
	deferred    *atomic.Bool
	failures    uint32
	lastFailure *string
}

func (e *entry) occupiesSlot() bool {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs Entry::occupies_slot")
}

// Rust derives: Default
type subagentDispatch struct {
	entries   map[identity]entry
	available map[string]struct{}
}

type job interface{ isJob() }

type jobExecute struct {
	v0 core.SubagentToolRequest
	v1 bool
}

type jobDeliver struct {
	value delegationResult
}

func (jobExecute) isJob() {}
func (jobDeliver) isJob() {}

func (s *subagentDispatch) ObserveWithPeer(parent string, requests []core.SubagentToolRequest, peerAccepted map[string]struct{}) {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs SubagentDispatch::observe_with_peer")
}

func (s *subagentDispatch) Retire(parent string) {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs SubagentDispatch::retire")
}

func (s *subagentDispatch) Ready(now time.Time) []struct {
	V0 identity
	V1 job
} {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs SubagentDispatch::ready")
}

// The flag the running attempt of `id` raises while its session gate defers it.
func (s *subagentDispatch) Deferral(id identity) *atomic.Bool {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs SubagentDispatch::deferral")
}

func (s *subagentDispatch) Executed(id identity, result delegationResult) {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs SubagentDispatch::executed")
}

func (s *subagentDispatch) Unaccepted(id identity) {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs SubagentDispatch::unaccepted")
}

// Retire a request the worker no longer holds. It must never execute,
// and its dispatch slot is released at once.
func (s *subagentDispatch) Withdrawn(id identity) {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs SubagentDispatch::withdrawn")
}

func (s *subagentDispatch) Delivered(id identity, success bool, cause *string) bool {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs SubagentDispatch::delivered")
}

func (s *subagentDispatch) FailedTask(id identity, cause string) bool {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs SubagentDispatch::failed_task")
}

func executionLane(request *core.SubagentToolRequest) int {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs execution_lane")
}

func deliveryLane(request *core.SubagentToolRequest) int {
	panic("unported: mj-daemon/src/daemon/delegation/dispatch.rs delivery_lane")
}
