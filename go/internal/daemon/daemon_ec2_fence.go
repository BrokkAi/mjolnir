package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type ec2HostFenceSummary struct {
	FencedSessions, SkippedSessions, AutoResumeCandidates, DeadReviewers, DeadParents []string
}
type ec2FenceGroup struct {
	environment *store.EnvironmentRecord
	members     []core.SessionRecord
	workers     []store.EnvironmentWorker
	ids         []string
	owner       string
}

func ec2FenceMatches(session *core.SessionRecord, identity string) bool {
	if session.Target == nil || session.TargetRuntime == nil || identity == "" {
		return false
	}
	ssh, ok := session.TargetRuntime.Connection.(core.TargetConnectionSsh)
	return ok && ssh.SSH.IdentityFile != nil && filepath.Clean(*ssh.SSH.IdentityFile) == filepath.Clean(identity)
}

func ec2FenceGroups(identity string) ([]ec2FenceGroup, error) {
	state, err := store.LoadState()
	if err != nil {
		return nil, err
	}
	groups := make(map[string]*ec2FenceGroup)
	for session := range state.Sessions.Values() {
		if session.Target == nil || !core.LocatorNeedsConnection(session.Target) || (session.TargetRuntime != nil && !ec2FenceMatches(session, identity)) {
			continue
		}
		env, err := store.SessionEnvironment(session.ID)
		if err != nil {
			return nil, err
		}
		if env != nil && env.Phase == store.EnvironmentPhaseReclaimed {
			continue
		}
		if session.TargetRuntime == nil {
			legacy := *session
			legacy.TargetRuntime = store.Ec2FenceRuntime(session, env)
			if !ec2FenceMatches(&legacy, identity) {
				continue
			}
		}
		key := "orphan:" + session.ID
		if env != nil {
			key = "environment:" + env.ID
		}
		group := groups[key]
		if group == nil {
			group = &ec2FenceGroup{environment: env, owner: session.ID}
			if env != nil {
				group.owner = env.OwnerSessionID
				group.workers, err = store.EnvironmentWorkers(env.ID)
				if err != nil {
					return nil, err
				}
			}
			groups[key] = group
		}
		group.members = append(group.members, *session)
	}
	out := make([]ec2FenceGroup, 0, len(groups))
	for _, group := range groups {
		ids := map[string]struct{}{group.owner: {}}
		for _, session := range group.members {
			ids[session.ID] = struct{}{}
		}
		for _, worker := range group.workers {
			ids[worker.SessionID] = struct{}{}
		}
		for id := range ids {
			group.ids = append(group.ids, id)
		}
		depth := func(id string) int {
			n := 0
			seen := map[string]bool{}
			for id != group.owner && !seen[id] {
				seen[id] = true
				relation := state.Subagents.GetShared(id)
				if relation == nil {
					break
				}
				id = relation.ParentSessionID
				n++
			}
			return n
		}
		slices.SortFunc(group.ids, func(a, b string) int {
			if a == group.owner {
				if b == a {
					return 0
				}
				return -1
			}
			if b == group.owner {
				return 1
			}
			if n := depth(a) - depth(b); n != 0 {
				return n
			}
			return strings.Compare(a, b)
		})
		slices.SortFunc(group.members, func(a, b core.SessionRecord) int { return strings.Compare(a.ID, b.ID) })
		out = append(out, *group)
	}
	slices.SortFunc(out, func(a, b ec2FenceGroup) int {
		if n := strings.Compare(a.owner, b.owner); n != 0 {
			return n
		}
		aid, bid := "", ""
		if a.environment != nil {
			aid = a.environment.ID
		}
		if b.environment != nil {
			bid = b.environment.ID
		}
		if n := strings.Compare(aid, bid); n != 0 {
			return n
		}
		return strings.Compare(a.members[0].ID, b.members[0].ID)
	})
	return out, nil
}

func isDeadEc2HostDoomedLifecycle(kind lifecycleKind, borrowed bool) bool {
	switch kind {
	case lifecycleKindUnpark, lifecycleKindPark, lifecycleKindRestart:
		return true
	case lifecycleKindCreate, lifecycleKindStartupCleanup:
		return borrowed
	default:
		return false
	}
}

func (r *RuntimeState) cancelDeadEc2HostLifecycles(ctx context.Context, identity string, groups []ec2FenceGroup) (bool, error) {
	pending := withOwner(r, func(owner *runtimeStateOwner) []lifecycleWatch {
		var pending []lifecycleWatch
		// A queued operation may need this lifecycle to finish before it
		// can run. The fence itself still respects every queue and close.
		for _, group := range groups {
			for _, id := range group.ids {
				active := owner.lifecycle[id]
				if active == nil || !active.isRunning() || active.restartIntent != nil || !isDeadEc2HostDoomedLifecycle(active.kind, id != group.owner) {
					continue
				}
				// A move or resume may have replaced the placement since the
				// store snapshot. Check it alongside the active lifecycle.
				current := owner.controller().State.Sessions.GetShared(id)
				if current == nil || current.Target == nil {
					continue
				}
				if id != group.owner && current.TargetRuntime == nil {
					legacy := *current
					legacy.TargetRuntime = store.Ec2FenceRuntime(current, group.environment)
					current = &legacy
				}
				if current == nil || !ec2FenceMatches(current, identity) {
					continue
				}
				const cause = "EC2 Spot host was terminated"
				if !active.control.isCommitted() {
					active.requestCancel(id, cause)
				} else if active.kind == lifecycleKindPark || (active.kind == lifecycleKindStartupCleanup && id != group.owner) {
					active.interruptForDeadHost(id, cause)
				} else {
					continue
				}
				pending = append(pending, active.result.Clone())
			}
		}
		return pending
	})
	for _, watch := range pending {
		defer watch.Close()
	}
	for _, watch := range pending {
		_, _ = runtimeStateWaitLifecycleResult(ctx, watch)
		if err := ctx.Err(); err != nil {
			return false, err
		}
		r.removeCompletedLifecycle(watch)
	}
	return len(pending) > 0, nil
}

func (r *RuntimeState) fenceConfirmedDeadEc2Host(ctx context.Context, row core.Ec2HostReplacementRecord, oldIdentityPath string) (ec2HostFenceSummary, error) {
	var summary ec2HostFenceSummary
	groups, err := ec2FenceGroups(oldIdentityPath)
	if err != nil {
		return summary, err
	}
	// Cancelling a borrowed create can start a second lifecycle for startup cleanup.
	for range 2 {
		drained, err := r.cancelDeadEc2HostLifecycles(ctx, oldIdentityPath, groups)
		if err != nil {
			return summary, err
		}
		if !drained {
			break
		}
		groups, err = ec2FenceGroups(oldIdentityPath)
		if err != nil {
			return summary, err
		}
	}
	for _, group := range groups {
		outcome, skipped, err := r.fenceEc2Group(ctx, &row, oldIdentityPath, group)
		if err != nil {
			return summary, err
		}
		if skipped {
			ids := make([]string, 0, len(group.members))
			for _, member := range group.members {
				summary.SkippedSessions = append(summary.SkippedSessions, member.ID)
				ids = append(ids, member.ID)
			}
			for _, member := range group.members {
				r.pushNoticeMsg(member.ID, l10n.Msg("EC2 host fencing skipped because another operation owns these sessions: %s", strings.Join(ids, ", ")))
			}
			continue
		}
		if err := r.finishEc2FenceGroup(ctx, group, outcome, &summary); err != nil {
			return summary, err
		}
	}
	return summary, nil
}

func (r *RuntimeState) finishEc2FenceGroup(ctx context.Context, group ec2FenceGroup, outcome store.Ec2HostFenceGroupOutcome, summary *ec2HostFenceSummary) error {
	before := make(map[string]core.SessionRecord, len(group.members))
	for _, member := range group.members {
		before[member.ID] = member
	}
	// Cancellation uses the fenced IDs directly, before consulting a
	// possibly newer session snapshot or making any other store reads.
	for _, member := range outcome.Sessions {
		if err := r.ReviewHost().Resolve(ctx, member.ID, core.ResolutionCancelled); err != nil {
			slog.Debug("no cancellable review on fenced session", "session_id", member.ID, "error", err)
		}
	}
	for _, member := range outcome.Sessions {
		relation, err := store.LoadSubagent(member.ID)
		if err != nil {
			return err
		}
		old := before[member.ID]
		// Parked children needing manual recovery must report their error.
		// The mailbox gates delivery while an automatic resume is pending.
		if relation != nil && old.State != core.SessionStateLost && (old.State != core.SessionStateParked || member.State == core.SessionStateError) {
			r.wakeMailboxChildParent(member.ID)
		}
		if summary == nil {
			continue
		}
		summary.FencedSessions = append(summary.FencedSessions, member.ID)
		if relation != nil && relation.Kind == core.SubagentKindReviewer {
			summary.DeadReviewers = append(summary.DeadReviewers, member.ID)
		}
		if member.State == core.SessionStateError && core.Ec2AutoResumeEligible(&old) {
			summary.AutoResumeCandidates = append(summary.AutoResumeCandidates, member.ID)
		}
		children, err := store.ListSubagentIDs(member.ID)
		if err != nil {
			return err
		}
		if len(children) > 0 {
			summary.DeadParents = append(summary.DeadParents, member.ID)
		}
	}
	return r.ReloadController(ctx)
}

func (r *RuntimeState) fenceEc2Group(ctx context.Context, row *core.Ec2HostReplacementRecord, identity string, group ec2FenceGroup) (store.Ec2HostFenceGroupOutcome, bool, error) {
	// A foreground owner makes the group contested. Background leases are
	// retried after releasing every resource acquired for the group.
	for {
		result, skipped, busy, err := r.tryFenceEc2Group(ctx, row, identity, group)
		if err != nil || !busy {
			return result, skipped, err
		}
		if !sleepUnlessDone(ctx, 100*time.Millisecond) {
			return store.Ec2HostFenceGroupOutcome{}, false, ctx.Err()
		}
	}
}

func (r *RuntimeState) tryFenceEc2Group(ctx context.Context, row *core.Ec2HostReplacementRecord, identity string, group ec2FenceGroup) (store.Ec2HostFenceGroupOutcome, bool, bool, error) {
	var empty store.Ec2HostFenceGroupOutcome
	if err := ctx.Err(); err != nil {
		return empty, false, false, err
	}
	contested := withOwner(r, func(owner *runtimeStateOwner) bool {
		for _, id := range group.ids {
			active := owner.lifecycle[id]
			_, closing := owner.inProgressCloseKind(id)
			if closing || len(owner.lifecycleIntents[id]) > 0 || (active != nil && (active.isRunning() || active.restartIntent != nil)) {
				return true
			}
		}
		return false
	})
	if contested {
		return empty, true, false, nil
	}
	gates, release, ok := r.reserveFenceGroup(group.ids)
	if !ok {
		if core.UpgradeIsDraining() || r.sessionGate().IsClosed() {
			return empty, false, false, core.OperationCancelled("daemon is stopping")
		}
		return empty, false, true, nil
	}
	result, busy, err := r.fenceReservedEc2Group(ctx, row, identity, group, gates)
	release()
	if err != nil {
		return empty, false, false, err
	}
	if busy {
		return empty, false, true, nil
	}
	return result, result.Skipped, false, nil
}

// Both entry points take worker permits and memory guards in the same
// owner-first order. A nil row requires proof of termination and release.
func (r *RuntimeState) fenceReservedEc2Group(ctx context.Context, row *core.Ec2HostReplacementRecord, identity string, group ec2FenceGroup, gates map[string]*core.ForegroundAdmission) (store.Ec2HostFenceGroupOutcome, bool, error) {
	empty := store.Ec2HostFenceGroupOutcome{Skipped: true}
	memberIDs := make(map[string]struct{}, len(group.members))
	for _, member := range group.members {
		memberIDs[member.ID] = struct{}{}
	}
	var permits []*store.WorkerPermit
	defer func() {
		for i := len(permits) - 1; i >= 0; i-- {
			permits[i].Release()
		}
	}()
	var guards []*core.ProjectMemorySyncGuard
	defer func() {
		for i := len(guards) - 1; i >= 0; i-- {
			guards[i].Release()
		}
	}()
	for _, id := range group.ids {
		permit, err := store.WorkerPermitAcquire(ctx, id, gates[id])
		if err != nil {
			return empty, false, err
		}
		permits = append(permits, permit)
		guard, ok := r.sessionGate().ProjectMemorySyncSlot(id).TryExclusive()
		if !ok {
			return empty, true, nil
		}
		guards = append(guards, guard)
	}
	for _, id := range group.ids {
		// Active member states and durable operations are checked in
		// the transaction. Historical workers still need their gates.
		if _, member := memberIDs[id]; member {
			continue
		}
		move, err := store.LoadMoveOperation(id)
		if err != nil {
			return empty, false, err
		}
		if move != nil && !move.IsResolved() {
			return empty, false, nil
		}
		upgrade, err := store.ContainerUpgradeRecorded(id)
		if err != nil {
			return empty, false, err
		}
		if upgrade {
			return empty, false, nil
		}
		restart, err := store.LoadSessionRestart(id)
		if err != nil {
			return empty, false, err
		}
		if restart != nil {
			return empty, false, nil
		}
		session, err := store.ReadDurableSessionRecord(id)
		if err != nil {
			return empty, false, err
		}
		if session == nil {
			if id == group.owner {
				return empty, false, nil
			}
			continue
		}
		if session.Target != nil || !store.IsDetachedTerminalEc2FenceState(session.State) {
			return empty, false, nil
		}
	}
	envID := ""
	if group.environment != nil {
		envID = group.environment.ID
	}
	admission, err := core.UpgradeActivityUnlessDraining("ec2 spot host fencing")
	if err != nil {
		return empty, false, err
	}
	defer admission.Release()
	failureWords, mountSkipWords := ec2FenceWords()
	input := store.Ec2HostFenceGroupCommit{IdentityPath: identity, EnvironmentID: envID, Workers: group.workers, Members: group.members, FailureWords: failureWords, MountSkipWords: mountSkipWords}
	var outcome store.Ec2HostFenceGroupOutcome
	if row == nil {
		outcome, err = store.RetireGroupOnTerminatedEc2Host(input)
	} else {
		input.ExpectedPhase, input.TargetName, input.ReplacementID = row.Phase, row.TargetName, row.ReplacementID
		outcome, err = store.CommitEc2HostFenceGroup(input)
	}
	if err != nil {
		return empty, false, fmt.Errorf("fence EC2 environment %s: %w", envID, err)
	}
	if !outcome.Skipped {
		workerstaging.ForgetCatalogCacheForEnvironment(envID)
	}
	return outcome, false, nil
}

func ec2FenceWords() (l10n.Message, l10n.Message) {
	return l10n.Msg("The EC2 host was interrupted."), l10n.Msg("The EC2 host was interrupted. Automatic resume was skipped because host bind mounts do not carry over to a new EC2 VM. For manual Podman Resume, provide replacement mounts or clear the mounts.")
}
