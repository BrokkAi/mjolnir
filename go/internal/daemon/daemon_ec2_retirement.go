package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func (s *ec2ReplacementService) trackReleasedFence(row *core.Ec2HostReplacementRecord) {
	if row != nil && row.FenceReleased() {
		s.trackDeadHostRetirement(filepath.Join(s.cfg.recordsRoot, row.OldOperation, "id_ed25519"))
	}
}

func (s *ec2ReplacementService) trackDeadHostRetirement(identity string) {
	s.mu.Lock()
	if _, ok := s.pendingDeadHosts[identity]; !ok {
		// Until discovery any lifecycle completion can matter.
		s.pendingDeadHosts[identity] = nil
	}
	s.mu.Unlock()
	s.deadHostRetirementWake.NotifyOne()
}

func (r *RuntimeState) hasEc2PreSwapAdmissions(identity string) bool {
	clean := filepath.Clean(identity)
	return withOwner(r, func(o *runtimeStateOwner) bool {
		return o.preSwapAdmissions[clean] > 0
	})
}

func (r *RuntimeState) wakeDeadHostRetirementForIdentity(identity string) {
	s := r.ec2Replacement.Load()
	if s == nil {
		return
	}
	clean := filepath.Clean(identity)
	s.mu.Lock()
	defer s.mu.Unlock()
	for pending := range s.pendingDeadHosts {
		if filepath.Clean(pending) == clean {
			s.deadHostRetirementWake.NotifyOne()
			return
		}
	}
}

func (r *RuntimeState) wakeDeadHostRetirementForSession(id string) {
	s := r.ec2Replacement.Load()
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ids := range s.pendingDeadHosts {
		if _, ok := ids[id]; ok || len(ids) == 0 {
			s.deadHostRetirementWake.NotifyOne()
			return
		}
	}
}

func (s *ec2ReplacementService) runDeadHostRetirement() {
	var lastFailure string
	s.runEc2Cleanup(s.deadHostRetirementWake, func(ctx context.Context) bool {
		s.mu.Lock()
		hosts := slices.Sorted(maps.Keys(s.pendingDeadHosts))
		s.mu.Unlock()
		var failures error
		retry := false
		for _, identity := range hosts {
			if ctx.Err() != nil {
				return true
			}
			pending, err := s.retireDeadHost(ctx, identity)
			if err != nil {
				failures = errors.Join(failures, fmt.Errorf("%s: %w", identity, err))
			}
			retry = retry || pending
		}
		if failures == nil {
			lastFailure = ""
		} else if ctx.Err() == nil && failures.Error() != lastFailure {
			lastFailure = failures.Error()
			slog.Warn("could not retire sessions on terminated EC2 hosts; retrying", "error", failures)
		}
		return retry || failures != nil
	})
}

// Each pass rediscovers the entire group. A lifecycle can change the
// placement or session version between discovery and reservation.
func (s *ec2ReplacementService) retireDeadHost(ctx context.Context, identity string) (bool, error) {
	op, ok := core.Ec2IdentityOperation(identity, core.Ec2RecordsDir())
	if !ok {
		s.mu.Lock()
		delete(s.pendingDeadHosts, identity)
		s.mu.Unlock()
		return false, nil
	}
	terminated, err := store.IsEc2OperationTerminated(op)
	if err != nil {
		return true, err
	}
	released, err := store.ListReleasedEc2ReplacementOldOperations()
	if err != nil {
		return true, err
	}
	if !terminated || !slices.Contains(released, op) {
		s.mu.Lock()
		delete(s.pendingDeadHosts, identity)
		s.mu.Unlock()
		return false, nil
	}
	// Check pre-swap admissions before discovery: once terminated is true,
	// no new admission can be acquired for this operation, so checking first
	// guarantees any in-flight publication will trigger a later pass.
	admissionsActive := s.state.hasEc2PreSwapAdmissions(identity)
	groups, err := ec2FenceGroups(identity)
	if err != nil {
		return true, err
	}
	ids := make(map[string]struct{})
	for _, group := range groups {
		for _, id := range group.ids {
			ids[id] = struct{}{}
		}
	}
	s.mu.Lock()
	s.pendingDeadHosts[identity] = ids
	s.mu.Unlock()
	var failures error
	pending := admissionsActive
	for _, group := range groups {
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		outcome, skipped, busy, err := s.state.tryFenceEc2Group(ctx, nil, identity, group)
		if err == nil && !skipped && !busy {
			err = s.state.finishEc2FenceGroup(ctx, group, outcome, nil)
		}
		pending = pending || skipped || busy
		failures = errors.Join(failures, err)
	}
	if pending || failures != nil {
		return true, failures
	}
	if len(groups) > 0 {
		remaining, err := ec2FenceGroups(identity)
		if err != nil || len(remaining) > 0 {
			return true, err
		}
	}
	s.mu.Lock()
	delete(s.pendingDeadHosts, identity)
	s.mu.Unlock()
	return false, nil
}
