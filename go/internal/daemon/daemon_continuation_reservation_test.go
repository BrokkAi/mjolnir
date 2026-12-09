package daemon

import (
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Gate the first candidate while DrawAndReserve holds the telemetry lock.
type gatedQuotaCandidate struct {
	candidate        *accounts.ScheduledCandidate
	once             *sync.Once
	entered, release chan struct{}
}

func (c gatedQuotaCandidate) AsScheduledCandidate() *accounts.ScheduledCandidate {
	c.once.Do(func() { close(c.entered); <-c.release })
	return c.candidate
}

func TestConcurrentQuotaDestinationReservationsSpillToPeerAndDropReleases(t *testing.T) {
	store := accounts.NewQuotaTelemetryStore()
	now := int64(1_700_000_000)
	category := "primary"
	candidate := func(id string, percent uint8) *accounts.ScheduledCandidate {
		reset, duration := now+86400, int64(604800)
		return &accounts.ScheduledCandidate{ProfileID: id, Harness: core.HarnessKindCodex, Model: "model", CacheIdentity: &id, Quota: accounts.CandidateQuota{Kind: accounts.CandidateQuotaSubscription, RefreshedAtEpochSeconds: uint64(now), Windows: []client.QuotaWindow{{Label: "weekly", RemainingPercent: &percent, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}}}}
	}
	type result struct {
		reservation *accounts.PlacementReservation
		pick        string
		err         error
	}
	firstReady := make(chan result, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	var gate sync.Once
	go func() {
		candidates := []gatedQuotaCandidate{{candidate: candidate("nearly-empty", 3), once: &gate, entered: entered, release: release}}
		reservation, err := accounts.DrawAndReserve(store, &candidates, accounts.PlacementTopLevel, &category, nil, accounts.PowerRankingSnapshotBaseline(), now)
		firstReady <- result{reservation: reservation, err: err}
	}()
	<-entered // The first draw is inside the store's critical section.
	secondReady := make(chan result, 1)
	secondStarted := make(chan struct{})
	go func() {
		candidates := []*accounts.ScheduledCandidate{candidate("nearly-empty", 3), candidate("peer", 80)}
		close(secondStarted)
		reservation, err := accounts.DrawAndReserve(store, &candidates, accounts.PlacementTopLevel, &category, nil, accounts.PowerRankingSnapshotBaseline(), now)
		var pick string
		if len(candidates) > 0 {
			pick = candidates[0].ProfileID
		}
		secondReady <- result{reservation: reservation, pick: pick, err: err}
	}()
	<-secondStarted
	select {
	case second := <-secondReady:
		t.Fatalf("second draw finished while first held the lock: %#v", second)
	default:
	}
	close(release)
	first := <-firstReady
	second := <-secondReady
	if first.err != nil || first.reservation == nil {
		if second.reservation != nil {
			second.reservation.Release()
		}
		t.Fatalf("first reservation: %v", first.err)
	}
	if second.err != nil || second.reservation == nil {
		first.reservation.Release()
		t.Fatalf("second reservation: %v", second.err)
	}
	if second.pick != "peer" {
		t.Errorf("second pick = %q, want peer", second.pick)
	}
	count := func() int {
		n := 0
		for _, placements := range store.Snapshot().RecentPlacements {
			n += len(placements)
		}
		return n
	}
	first.reservation.Release()
	if got := count(); got != 1 {
		t.Errorf("after first release: %d placements, want 1", got)
	}
	second.reservation.Release()
	if got := count(); got != 0 {
		t.Errorf("after second release: %d placements, want 0", got)
	}
}
