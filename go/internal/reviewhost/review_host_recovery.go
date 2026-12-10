// Port of mj-review-host/src/review_host/recovery.rs.

package reviewhost

import (
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
)

// RestoreGroup reattaches durable reviewer work without waiting for a worker
// turn. The error is the reason the stored group cannot be restored.
func (s *HostState) RestoreGroup(sessionID string, open core.OpenReview) error {
	group := open.ActiveGroup
	if group == nil {
		return fmt.Errorf("%s: missing active review group", sessionID)
	}
	snapshot := group.Driver
	if len(group.Reviewers) != len(snapshot.Roles) {
		return fmt.Errorf("%s: stored review group has inconsistent reviewer slots", sessionID)
	}
	roles := map[string]struct{}{}
	for _, slot := range snapshot.Roles {
		roles[slot.Role] = struct{}{}
	}
	// The brief writer is registered beside the reviewers, never as one.
	writer := core.BriefWriterRole
	hasWriter := slices.ContainsFunc(group.Registrations, func(item core.ReviewerRegistration) bool { return item.Role == writer })
	if (group.BriefWriter != nil) != hasWriter {
		return fmt.Errorf("%s: stored review group has inconsistent brief writer registration", sessionID)
	}
	registrations := map[string]struct{}{}
	keys := map[string]struct{}{}
	var children []string
	uniqueChildren := map[string]struct{}{}
	emptyKey, emptyChild := false, false
	for _, item := range group.Registrations {
		if item.Role != writer {
			registrations[item.Role] = struct{}{}
		}
		keys[item.RequestKey] = struct{}{}
		if item.RequestKey == "" {
			emptyKey = true
		}
		if item.ChildSessionID != nil {
			children = append(children, *item.ChildSessionID)
			uniqueChildren[*item.ChildSessionID] = struct{}{}
			if *item.ChildSessionID == "" {
				emptyChild = true
			}
		}
	}
	if len(roles) != len(snapshot.Roles) ||
		!maps.Equal(registrations, roles) ||
		len(keys) != len(group.Registrations) ||
		emptyKey ||
		len(uniqueChildren) != len(children) ||
		emptyChild {
		return fmt.Errorf("%s: stored review group has inconsistent registrations", sessionID)
	}
	driver, err := review.TurnReviewDriverRestore(snapshot)
	if err != nil {
		return fmt.Errorf("%s: invalid stored review group: %w", sessionID, err)
	}
	key := ReviewKey{SessionID: sessionID, ReviewID: snapshot.ReviewID}
	if _, restored := s.Reviews[key]; restored {
		return fmt.Errorf("%s: review already restored", sessionID)
	}
	// Reviews of one session cover disjoint roots. A stored row that says
	// otherwise was not written by this build.
	if overlap, isReview := s.FirstOverlap(sessionID, open.Roots()).(OverlapReview); isReview {
		return fmt.Errorf("%s: two stored reviews both cover %s", sessionID, overlap.Root)
	}
	requests := driver.RecoveryRequests()
	if s.NextEpoch < math.MaxUint64 {
		s.NextEpoch++
	}
	s.Reviews[key] = &ReviewSlot{
		Epoch:     s.NextEpoch,
		Driver:    driver,
		Reviewers: slices.Clone(group.Reviewers),
		Open:      cloneOpenReview(open),
		// The worker has not reconnected, so its protocol is not known;
		// delivery reads the latest view's.
		Protocol:   core.RelayProtocolVersion,
		Delivery:   &Delivery{},
		RetryDelay: s.initialRetryDelay(),
	}
	s.Run(key, requests)
	return nil
}
