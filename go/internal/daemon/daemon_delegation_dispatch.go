// Port of mj-daemon/src/daemon/delegation/dispatch.rs.

// Scheduling only: requests remain owned by the parent's durable worker queue.

package daemon

import (
	"log/slog"
	"sort"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type identity = struct {
	V0 string
	V1 string
}

//sumtype:decl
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
	return !e.deferred.Load()
}

// Rust derives: Default
type subagentDispatch struct {
	entries   map[identity]entry
	available map[string]struct{}
}

//sumtype:decl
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

// phaseKeepsEntry is whether an entry in `phase` outlives the worker's queue
// forgetting its request: an accepted execution and an undelivered result are
// owned by the daemon from then on.
func phaseKeepsEntry(phase phase) bool {
	switch phase.(type) {
	case phaseExecuting, phaseRecovery, phaseDelivery, phaseDelivering:
		return true
	default:
		return false
	}
}

// readyJob is one `(Identity, Job)` pair of `SubagentDispatch::ready`.
type readyJob = struct {
	V0 identity
	V1 job
}

func (s *subagentDispatch) ObserveWithPeer(parent string, requests []core.SubagentToolRequest, peerAccepted map[string]struct{}) {
	if s.available == nil {
		s.available = map[string]struct{}{}
	}
	if s.entries == nil {
		s.entries = map[identity]entry{}
	}
	s.available[parent] = struct{}{}
	for key, held := range s.entries {
		if key.V0 != parent || phaseKeepsEntry(held.phase) {
			continue
		}
		listed := false
		for _, request := range requests {
			if request.RequestID == key.V1 {
				listed = true
				break
			}
		}
		if !listed {
			delete(s.entries, key)
		}
	}
	for _, request := range requests {
		key := identity{parent, request.RequestID}
		held, found := s.entries[key]
		if !found {
			slog.Debug("delegation request observed",
				"parent_session_id", parent, "request_id", request.RequestID,
				"age_ms", saturatingSubInt64(core.EpochMillis(), request.CreatedAtMs))
			held = entry{request: request, peerAccepted: false, phase: phasePending{time.Now()}, deferred: new(atomic.Bool)}
		}
		// A worker publishes this until the daemon completes the request,
		// so follow the newest observation even for an existing entry.
		_, held.peerAccepted = peerAccepted[request.RequestID]
		s.entries[key] = held
	}
}

func (s *subagentDispatch) Retire(parent string) {
	delete(s.available, parent)
	// Losing the observer does not mean the durable queue was emptied.
	// Keep accepted executions and undelivered results across replacement.
	for key, held := range s.entries {
		if key.V0 == parent && !phaseKeepsEntry(held.phase) {
			delete(s.entries, key)
		}
	}
}

func (s *subagentDispatch) Ready(now time.Time) []struct {
	V0 identity
	V1 job
} {
	type orderedEntry struct {
		createdAtMs int64
		id          identity
	}
	ordered := make([]orderedEntry, 0, len(s.entries))
	for id, held := range s.entries {
		if _, available := s.available[id.V0]; available {
			ordered = append(ordered, orderedEntry{held.request.CreatedAtMs, id})
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.createdAtMs != b.createdAtMs {
			return a.createdAtMs < b.createdAtMs
		}
		if a.id.V0 != b.id.V0 {
			return a.id.V0 < b.id.V0
		}
		return a.id.V1 < b.id.V1
	})
	// Child startup and teardown cannot occupy the listing lanes.
	var executing [3]int
	var delivering [2]int
	for _, held := range s.entries {
		if !held.occupiesSlot() {
			continue
		}
		switch held.phase.(type) {
		case phaseExecuting:
			executing[executionLane(&held.request)]++
		case phaseDelivering:
			delivering[deliveryLane(&held.request)]++
		default:
		}
	}
	children := map[identity]struct{}{}
	var ready []readyJob
	for _, item := range ordered {
		id := item.id
		held, found := s.entries[id]
		if !found {
			panic("pending entry")
		}
		if _, finished := held.phase.(phaseFinished); finished {
			continue
		}
		var orderedChild *string
		switch action := held.request.Action.(type) {
		case core.SubagentToolActionSendInput:
			orderedChild = &action.ChildSessionID
		case core.SubagentToolActionSendMessage:
			orderedChild = &action.ChildSessionID
		case core.SubagentToolActionHandback:
			orderedChild = &id.V0
		default:
		}
		if orderedChild != nil {
			slot := identity{id.V0, *orderedChild}
			if _, taken := children[slot]; taken {
				continue
			}
			children[slot] = struct{}{}
		}
		switch phase := held.phase.(type) {
		case phasePending, phaseRecovery:
			var at time.Time
			if pending, ok := phase.(phasePending); ok {
				at = pending.value
			} else {
				at = phase.(phaseRecovery).value
			}
			if !at.After(now) && executing[executionLane(&held.request)] < 32 {
				executing[executionLane(&held.request)]++
				held.deferred.Store(false)
				held.phase = phaseExecuting{}
				s.entries[id] = held
				ready = append(ready, readyJob{id, jobExecute{held.request, held.peerAccepted}})
			}
		case phaseDelivery:
			if !phase.v1.After(now) && delivering[deliveryLane(&held.request)] < 32 {
				delivering[deliveryLane(&held.request)]++
				held.deferred.Store(false)
				held.phase = phaseDelivering{phase.v0}
				s.entries[id] = held
				ready = append(ready, readyJob{id, jobDeliver{phase.v0}})
			}
		default:
		}
	}
	return ready
}

// The flag the running attempt of `id` raises while its session gate defers it.
func (s *subagentDispatch) Deferral(id identity) *atomic.Bool {
	if held, found := s.entries[id]; found {
		return held.deferred
	}
	return new(atomic.Bool)
}

func (s *subagentDispatch) Executed(id identity, result delegationResult) {
	if held, found := s.entries[id]; found {
		held.failures = 0
		held.lastFailure = nil
		held.phase = phaseDelivery{result, time.Now()}
		s.entries[id] = held
	}
}

func (s *subagentDispatch) Unaccepted(id identity) {
	if held, found := s.entries[id]; found {
		held.phase = phasePending{time.Now().Add(1 * time.Second)}
		s.entries[id] = held
	}
}

// Retire a request the worker no longer holds. It must never execute,
// and its dispatch slot is released at once.
func (s *subagentDispatch) Withdrawn(id identity) {
	if held, found := s.entries[id]; found {
		held.phase = phaseFinished{}
		s.entries[id] = held
	}
}

func (s *subagentDispatch) Delivered(id identity, success bool, cause *string) bool {
	held, found := s.entries[id]
	if !found {
		return false
	}
	if success {
		held.failures = 0
		held.lastFailure = nil
		held.phase = phaseFinished{}
		s.entries[id] = held
		return false
	}
	var result delegationResult
	switch phase := held.phase.(type) {
	case phaseDelivering:
		result = phase.value
	case phaseDelivery:
		result = phase.v0
	default:
		return false
	}
	text := "delivery failed"
	if cause != nil {
		text = *cause
	}
	report := held.lastFailure == nil || *held.lastFailure != text
	held.failures = saturatingAddUint32(held.failures, 1)
	held.lastFailure = &text
	delay := core.BackoffDelay(completionRetryBase, completionFailureCap, held.failures)
	held.phase = phaseDelivery{result, time.Now().Add(delay)}
	s.entries[id] = held
	return report
}

// saturatingAddUint32 is `u32::saturating_add`.
func saturatingAddUint32(a, b uint32) uint32 {
	if sum := a + b; sum >= a {
		return sum
	}
	return ^uint32(0)
}

func (s *subagentDispatch) FailedTask(id identity, cause string) bool {
	held, found := s.entries[id]
	if !found {
		return false
	}
	if _, delivering := held.phase.(phaseDelivering); delivering {
		return s.Delivered(id, false, &cause)
	}
	// A task failure is not an effect result. Recover its durable phase on
	// retry; never fabricate an answer after uncertain IO.
	report := held.lastFailure == nil || *held.lastFailure != cause
	held.failures = saturatingAddUint32(held.failures, 1)
	held.lastFailure = &cause
	delay := core.BackoffDelay(completionRetryBase, completionFailureCap, held.failures)
	held.phase = phaseRecovery{time.Now().Add(delay)}
	s.entries[id] = held
	return report
}

func executionLane(request *core.SubagentToolRequest) int {
	switch request.Action.(type) {
	case core.SubagentToolActionCloseAgent:
		return 1
	case core.SubagentToolActionListAgents:
		return 2
	default:
		return 0
	}
}

func deliveryLane(request *core.SubagentToolRequest) int {
	if _, listing := request.Action.(core.SubagentToolActionListAgents); listing {
		return 1
	}
	return 0
}
