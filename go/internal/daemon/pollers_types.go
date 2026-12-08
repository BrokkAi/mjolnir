// Port of mj-daemon/src/pollers/types.rs.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Rust derives: Debug, Clone, Default
type QuotaRefreshBatch struct {
	Generation uint64
	// The person asked for a refresh: probe every profile that is not on
	// hold, fresh or not. Without it, only profiles whose report is stale
	// (or missing) are probed.
	Refresh  bool
	Profiles []accounts.QuotaRefreshRequest
	// Claude profiles that are not probed (disabled) but still have live
	// session copies. Those hold no refresh token, so the poller keeps their
	// grant renewed too (#1490). Never overlaps `profiles`.
	Grants []accounts.QuotaRefreshRequest
	// Profiles outside the batch asked about directly (`mj quota
	// --with-disabled`): each is probed once when it arrives, never on the
	// batch's schedule.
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

type QuotaUpdateClaudeGrant struct {
	Request        accounts.QuotaRefreshRequest
	Check          accounts.ClaudeGrantCheck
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

func (QuotaUpdateClaudeGrant) isQuotaUpdate() {}
func (QuotaUpdateRefreshing) isQuotaUpdate()  {}
func (QuotaUpdateReport) isQuotaUpdate()      {}
func (QuotaUpdateFinished) isQuotaUpdate()    {}

type WorkerPollTarget = sessiontypes.RelaySessionTarget

type capacityPollUpdate struct {
	target                core.DeploymentCapacityTarget
	Result                sessionruntime.Result[*core.DeploymentCapacityUsage]
	SampledAtEpochSeconds uint64
	// The newest refresh request taken before the probe that produced
	// `result` started. The probe measured the host after that request, so
	// the result answers it; a request taken later is not answered.
	RefreshGeneration uint64
}

// ProjectedQueuedPrompts is the queued prompts of every session the
// controller holds, from the store's materialized projection.
func ProjectedQueuedPrompts(controllerArg *controller.Controller) (map[string][]core.QueuedPrompt, error) {
	queues, err := store.LoadMaterializedQueuedPrompts()
	if err != nil {
		return nil, err
	}
	projected := map[string][]core.QueuedPrompt{}
	for sessionID := range controllerArg.State.Sessions.Keys() {
		if queue, found := queues[sessionID]; found {
			projected[sessionID] = queuedPromptEntries(queue)
		}
	}
	return projected, nil
}
