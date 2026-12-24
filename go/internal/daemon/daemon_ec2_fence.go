package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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
				if active == nil || !active.isRunning() || active.restartIntent != nil || active.control.isCommitted() || !isDeadEc2HostDoomedLifecycle(active.kind, id != group.owner) {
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
				active.requestCancel(id, "EC2 Spot host was terminated")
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
		outcome, skipped, err := r.fenceEc2Group(ctx, row, oldIdentityPath, group)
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
		if relation != nil && (old.State != core.SessionStateParked || member.State == core.SessionStateError) {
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

func (r *RuntimeState) fenceEc2Group(ctx context.Context, row core.Ec2HostReplacementRecord, identity string, group ec2FenceGroup) (store.Ec2HostFenceGroupOutcome, bool, error) {
	var empty store.Ec2HostFenceGroupOutcome
	// A foreground owner makes the group contested. Background leases are
	// retried after releasing every resource acquired for the group.
	for {
		if err := ctx.Err(); err != nil {
			return empty, false, err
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
			return empty, true, nil
		}
		gates, release, ok := r.reserveFenceGroup(group.ids)
		if !ok {
			if core.UpgradeIsDraining() || r.sessionGate().IsClosed() {
				return empty, false, core.OperationCancelled("daemon is stopping")
			}
			if !sleepUnlessDone(ctx, 100*time.Millisecond) {
				return empty, false, ctx.Err()
			}
			continue
		}
		result, busy, err := r.fenceReservedEc2Group(ctx, &row, identity, group, gates)
		release()
		if err != nil {
			return empty, false, err
		}
		if !busy {
			return result, result.Skipped, nil
		}
		if !sleepUnlessDone(ctx, 100*time.Millisecond) {
			return empty, false, ctx.Err()
		}
	}
}

// Both entry points take worker permits and memory guards in the same
// owner-first order. A nil row means the durable termination is authoritative.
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
		upgrade, err := store.ContainerUpgradeOwnsTarget(id)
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
	return outcome, false, nil
}

func ec2FenceWords() (l10n.Message, l10n.Message) {
	return l10n.Msg("The EC2 host was interrupted."), l10n.Msg("The EC2 host was interrupted. Automatic resume was skipped because host bind mounts do not carry over to a new EC2 VM. For manual Podman Resume, provide replacement mounts or clear the mounts.")
}

func (r *RuntimeState) retirePostLifecycleOnTerminatedEc2Host(ctx context.Context, id string, hold *core.ForegroundAdmission) (string, error) {
	old, err := store.ReadDurableSessionRecord(id)
	if err != nil || old == nil || old.Target == nil {
		return "", err
	}
	runtime, err := controller.EffectiveSessionTargetRuntime(old)
	if err != nil || runtime == nil {
		return "", err
	}
	ssh, ok := runtime.Connection.(core.TargetConnectionSsh)
	if !ok {
		return "", nil
	}
	op, ok := core.Ec2OperationOf(ssh.SSH)
	if !ok {
		return "", nil
	}
	terminated, err := store.IsEc2OperationTerminated(op)
	if err != nil || !terminated {
		return "", err
	}
	contested := withOwner(r, func(owner *runtimeStateOwner) bool {
		active := owner.lifecycle[id]
		if active == nil || active.restartIntent != nil {
			return true
		}
		// Permanent Close keeps its own hold through result publication.
		// The transaction also excludes closing and destroying states.
		if active.closeHold != nil {
			return active.closeHold.HasOtherHolders()
		}
		_, closing := owner.inProgressCloseKind(id)
		return closing
	})
	if contested {
		return "", nil
	}
	// Cancellation before admission or between passes leaves no hold.
	if hold == nil {
		var refusal *core.RecoveryRefusal
		hold, refusal = r.sessionGate().TryEnterForeground(id, "EC2 host fencing", core.LifecycleOriginAutomatic)
		if refusal != nil {
			return "", nil
		}
		defer hold.Release()
	}
	identity := *ssh.SSH.IdentityFile
	retry, err := r.retireTerminatedEc2HostGroups(ctx, identity, id, hold)
	if retry {
		return identity, err
	}
	return "", err
}

// An empty member ID revisits all groups skipped at swap. Only the first
// lifecycle pass supplies a hold. Later passes reserve the entire group.
func (r *RuntimeState) retireTerminatedEc2HostGroups(ctx context.Context, identity, memberID string, hold *core.ForegroundAdmission) (bool, error) {
	op, ok := core.Ec2IdentityOperation(identity, core.Ec2RecordsDir())
	if !ok {
		return false, nil
	}
	// Never reserve gates on a retry while the swap still owns fencing.
	// Otherwise its post-CAS pass could see our reservation just after
	// our transaction deferred to the old phase, and both would skip.
	pending, err := store.Ec2ReplacementOwnsFence(op)
	if err != nil || pending {
		return pending, err
	}
	groups, err := ec2FenceGroups(identity)
	if err != nil {
		return false, err
	}
	var failures error
	for _, group := range groups {
		if memberID != "" && !slices.ContainsFunc(group.members, func(member core.SessionRecord) bool {
			return member.ID == memberID
		}) {
			continue
		}
		ids := group.ids
		if hold != nil {
			ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == memberID })
		}
		gates, release, ok := r.reserveFenceGroup(ids)
		if !ok {
			if hold != nil {
				return true, nil
			}
			continue
		}
		if hold != nil {
			// Release only the reservation's own gates. The lifecycle
			// keeps its hold through result publication.
			gates = maps.Clone(gates)
			gates[memberID] = hold
		}
		outcome, busy, err := r.fenceReservedEc2Group(ctx, nil, identity, group, gates)
		release()
		if busy && hold != nil {
			return true, nil
		}
		if err == nil && !outcome.Skipped {
			err = r.finishEc2FenceGroup(ctx, group, outcome, nil)
		}
		failures = errors.Join(failures, err)
	}
	return false, failures
}
