// Port of mj-daemon/src/pollers/types.rs.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Rust derives: Debug, Clone, Default
type QuotaRefreshBatch struct {
	Generation uint64
	// The sequence of the last refresh of every profile a person asked for.
	// A new one probes every profile that is not on hold, fresh or not;
	// otherwise only profiles whose report is stale (or missing) are probed.
	// Like ForcedProbes, it persists across batches and the poller remembers
	// the sequence it answered, so a later batch never replaces a request.
	RefreshSequence uint64
	Profiles        []accounts.QuotaRefreshRequest
	// Claude profiles that are not probed (disabled) but still have live
	// session copies. Those hold no refresh token, so the poller keeps their
	// grant renewed too (#1490). The source scan builds these requests with
	// Profiles and Extra, and the policy lists those whose sessions are live,
	// so an entry never overlaps Profiles and equals any Extra entry for its
	// profile.
	Grants []accounts.QuotaRefreshRequest
	// Disabled profiles asked about directly (`mj quota --with-disabled`):
	// each is probed once when the source scan admits it and once more when
	// its identity changes, never on the batch's schedule. The scan builds
	// these requests too, so an entry never overlaps Profiles and leaves
	// when its profile is enabled or deleted.
	Extra []accounts.QuotaRefreshRequest
	// Profiles the person asked to refresh by name, each with its request's
	// sequence: probed once per sequence, off the profile's schedule, even
	// with a fresh report. The set persists across batches, so a channel
	// that coalesces rapid publishes can only drop a superseded map, never a
	// request; the poller remembers the sequences it answered.
	ForcedProbes map[string]uint64
	// Access tokens refused by failed turns; a change wakes renewal.
	RejectedLogins map[string]map[string]struct{}
}

//sumtype:decl
type QuotaUpdate interface{ isQuotaUpdate() }

// One source scan checks all logins. The watcher waits for that scan to
// apply before reporting another change, even if the batch stays the same.
type QuotaUpdateLocalLoginChanged struct {
	ProfileID     string
	CacheIdentity string
	reconciled    chan struct{}
}

type QuotaUpdateGrant struct {
	Request        accounts.QuotaRefreshRequest
	Check          accounts.GrantCheck
	LoginChanged   bool
	RejectedLogins map[string]struct{}
}

type QuotaUpdateRefreshing struct {
	ProfileIDs []string
}

type QuotaUpdateReport struct {
	Value accounts.QuotaRefreshOutcome
}

type QuotaUpdateFinished struct {
	Generation uint64
}

func (QuotaUpdateLocalLoginChanged) isQuotaUpdate() {}
func (QuotaUpdateGrant) isQuotaUpdate()             {}
func (QuotaUpdateRefreshing) isQuotaUpdate()        {}
func (QuotaUpdateReport) isQuotaUpdate()            {}
func (QuotaUpdateFinished) isQuotaUpdate()          {}

type WorkerPollTarget = sessiontypes.RelaySessionTarget

type capacityPollUpdate struct {
	target core.DeploymentCapacityTarget
	// Result is the reading of the whole target. It is nil when only some
	// instances of a fleet were probed, for their storage: that says nothing
	// about the fleet's totals.
	Result                *async.Result[*core.DeploymentCapacityUsage]
	SampledAtEpochSeconds uint64
	// Storage is the free space of every machine that answered, also when
	// Result is a failure because another instance of the fleet did not.
	Storage []core.HostStorageSample
	// StorageSampledAtEpochSeconds is when the probe began. An instance can
	// answer long before the probe ends, so the end would make a reading from
	// before a failed write look like one from after it.
	StorageSampledAtEpochSeconds uint64
	// The newest refresh request taken before the probe that produced
	// `result` started. The probe measured the host after that request, so
	// the result answers it; a request taken later is not answered.
	RefreshGeneration uint64
}

// projectedQueuedPrompts reads the sessions' materialized queues.
func projectedQueuedPrompts(sessions core.SnapshotMap[string, core.SessionRecord]) (map[string][]core.QueuedPrompt, error) {
	queues, err := store.LoadMaterializedQueuedPrompts()
	if err != nil {
		return nil, err
	}
	projected := map[string][]core.QueuedPrompt{}
	for sessionID := range sessions.Keys() {
		if queue, found := queues[sessionID]; found {
			projected[sessionID] = queuedPromptEntries(queue)
		}
	}
	return projected, nil
}
