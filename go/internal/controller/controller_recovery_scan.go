// Port of mj-controller/src/controller/recovery_scan.rs.

// Orphan-worker discovery, adoption, and destruction.

package controller

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

type AdoptionControl struct {
	Cancelled     context.Context
	Progress      *async.WatchSender[sessionruntime.AdoptionWait]
	Installed     *async.OneshotSender[AdoptionPublication]
	LifecycleGate *core.RecoveryGate
	// Chosen receives the adviceResource of the worker being adopted. It is
	// stored before Progress can report, so advice given during the wait names
	// that worker even when the request named none.
	Chosen *atomic.Pointer[string]
}

func (control *AdoptionControl) enterForeground(ctx context.Context, sessionID string, label l10n.Text, executor core.CommandExecutor) (*core.ForegroundAdmission, error) {
	return control.LifecycleGate.EnterForegroundWithProgress(ctx, sessionID, label, executor.CancellationRequested, func(blocker l10n.Message) {
		if control.Progress != nil {
			control.Progress.SendReplace(sessionruntime.AdoptionWait{Blockers: []l10n.Message{blocker}})
		}
	})
}

type AdoptionPublication struct {
	Admission    AdoptionInstall
	Acknowledged *async.OneshotSender[struct{}]
	// GuessedWorkspace is the saved record's AdoptedWorkspaceGuess, so a retry
	// of an unfinished adoption repeats it.
	GuessedWorkspace string
}

type AdoptionOutcome struct {
	Result async.Result[struct{}]
	// Bounded failure or connected-state publication owns the final reply.
	// Earlier installation transfers its holders with AdoptionPublication.
	Admission *AdoptionInstall
}

type AdoptionInstall struct {
	session *core.ForegroundAdmission
	handoff *core.UpgradeWork
}

// orphanScan is a scan as the controller works on it: the answer, and the
// bare SSH workers that settleBareWorkspaces left out because no usable
// workspace is known for them, which only the controller reads.
type orphanScan struct {
	core.OrphanScan
	unplaced []core.RecoveryCandidate
}

// Find managed resources which are not represented by the controller's
// current state. Labels/tags establish Hel ownership; the worker marker
// supplies profile and bundle metadata when it is available.
//
// Unless `all_instances` is set, only workers stamped with this
// instance's identity are listed: a QA instance sharing a host with a
// production instance must never see the production workers as its own.
func (c *Controller) ScanOrphanWorkers(executor core.CommandExecutor, allInstances bool) core.OrphanScan {
	scan := orphanScan{OrphanScan: core.OrphanScan{Candidates: []core.RecoveryCandidate{}}}
	identity, err := store.OwnershipIdentity()
	if err != nil {
		scan.Warnings = append(scan.Warnings, l10n.Msg("cannot resolve this daemon's ownership identity: %s", err))
		return scan.OrphanScan
	}
	scan.InstanceID = identity.String()
	var found []core.RecoveryCandidate
	for _, group := range recoveryScanGroups(&c.Config) {
		candidates, err := scanTargetWorkers(group, c.Config.Targets, executor, "")
		if err != nil {
			scan.Warnings = append(scan.Warnings, l10n.CountMsg(len(group), "target %[1]s: %[2]s", "targets %[1]s: %[2]s", strings.Join(group, ", "), err))
			continue
		}
		found = append(found, candidates...)
	}
	if err := c.filterOrphanCandidates(&scan.OrphanScan, found); err != nil {
		scan.Warnings = append(scan.Warnings, l10n.Msg("%s", err))
		return scan.OrphanScan
	}
	c.finishOrphanScan(&scan, allInstances)
	// Only the listing warns about every worker: a command for one worker
	// reports its own unread records when it chooses it, and noManagedOrphan
	// those of the left-out workers it was asked for.
	for _, candidate := range slices.Concat(scan.Candidates, scan.unplaced) {
		if warning, ok := unreadWarning(&candidate); ok {
			scan.Warnings = append(scan.Warnings, warning)
		}
	}
	return scan.OrphanScan
}

// unreadWarning is the warning that the scan could not read a worker's
// records, which its adoption needs. A row of a session that Mjolnir still
// tracks can only be destroyed, which needs no marker, so it gets none.
func unreadWarning(candidate *core.RecoveryCandidate) (l10n.Message, bool) {
	if candidate.Unread == nil || candidate.TrackedSession != nil {
		return l10n.Message{}, false
	}
	switch candidate.Unread.Record {
	case core.RecoveryRecordOwnership:
		return l10n.Msg("target %s: the ownership marker of %s (session %s) could not be read, so it cannot be adopted: %s",
			candidate.TargetTemplateID, recoveryWorkerName(candidate), candidate.SessionID, candidate.Unread.Cause), true
	case core.RecoveryRecordWorkspace:
		return l10n.Msg("target %s: the workspace of %s (session %s) could not be read, so it cannot be adopted: %s",
			candidate.TargetTemplateID, recoveryWorkerName(candidate), candidate.SessionID, candidate.Unread.Cause), true
	}
	panic(fmt.Sprintf("unknown recovery record %q", candidate.Unread.Record))
}

// recoveryScanGroups is the configured targets in sorted order, with the ones
// that share a scan together. A full scan reads each group once, so that one
// worker is one row and one count, instead of reading it through every target
// and choosing between the answers.
func recoveryScanGroups(config *core.Config) [][]string {
	var groups [][]string
	for _, targetID := range slices.Sorted(maps.Keys(config.Targets)) {
		index := slices.IndexFunc(groups, func(group []string) bool {
			return sharesRecoveryScan(config, group[0], targetID)
		})
		if index < 0 {
			groups = append(groups, []string{targetID})
		} else {
			groups[index] = append(groups[index], targetID)
		}
	}
	return groups
}

// sharesRecoveryScan reports whether a scan runs the same commands for both
// targets, so that either reads all there is to read for the other.
//
// The configured machine says which SSH targets share a host. Their host, user
// and port do not: SSH options can send one host name to different machines.
// An EC2 machine also names what it launches, which no scan asks about, so EC2
// targets compare the account access and the login the scan uses.
func sharesRecoveryScan(config *core.Config, left, right string) bool {
	leftEC2, leftIsEC2 := config.Targets[left].(core.TargetTemplateAwsEc2)
	rightEC2, rightIsEC2 := config.Targets[right].(core.TargetTemplateAwsEc2)
	if leftIsEC2 || rightIsEC2 {
		return leftIsEC2 && rightIsEC2 &&
			recoveryAWSProfile(leftEC2) == recoveryAWSProfile(rightEC2) && leftEC2.Region == rightEC2.Region &&
			leftEC2.AddressSource == rightEC2.AddressSource && leftEC2.SSHUser == rightEC2.SSHUser &&
			slices.Equal(core.SSHArgsWithIdentity(leftEC2.SSHArgs, leftEC2.IdentityFile), core.SSHArgsWithIdentity(rightEC2.SSHArgs, rightEC2.IdentityFile))
	}
	leftMachine, leftKnown := config.TemplateMachineID(left)
	rightMachine, rightKnown := config.TemplateMachineID(right)
	return leftKnown && rightKnown && leftMachine == rightMachine &&
		core.RuntimeKindName(config.Targets[left]) == core.RuntimeKindName(config.Targets[right])
}

func recoveryAWSProfile(template core.TargetTemplateAwsEc2) string {
	if template.AWSProfile != nil {
		return *template.AWSProfile
	}
	return "default"
}

// ScanOrphanWorkersOnTarget scans one configured target, returning its scan
// error rather than only a warning, for a caller that must prepare the host
// of a discovered orphan before admission.
func (c *Controller) ScanOrphanWorkersOnTarget(targetID string, executor core.CommandExecutor, allInstances bool) (core.OrphanScan, error) {
	scan, err := c.scanOrphanWorkersOnTarget(targetID, executor, allInstances)
	return scan.OrphanScan, err
}

// scanOrphanWorkersOnTarget is ScanOrphanWorkersOnTarget with the workers it
// left out, for an adoption or a destroy that names one of them.
func (c *Controller) scanOrphanWorkersOnTarget(targetID string, executor core.CommandExecutor, allInstances bool) (orphanScan, error) {
	scan := orphanScan{OrphanScan: core.OrphanScan{Candidates: []core.RecoveryCandidate{}}}
	if _, ok := c.Config.Targets[targetID]; !ok {
		return scan, core.RefusalUnusablef("target %s is not configured", targetID)
	}
	identity, err := store.OwnershipIdentity()
	if err != nil {
		return scan, l10n.NewError("cannot resolve this daemon's ownership identity: %s", err)
	}
	scan.InstanceID = identity.String()
	candidates, err := scanTargetWorkers([]string{targetID}, c.Config.Targets, executor, "")
	if err != nil {
		return scan, l10n.NewError("target %s: %s", targetID, err)
	}
	if err := c.filterOrphanCandidates(&scan.OrphanScan, candidates); err != nil {
		return scan, err
	}
	c.finishOrphanScan(&scan, allInstances)
	return scan, nil
}

// filterOrphanCandidates puts the workers that nothing owns into the scan. It is
// the one decision about that: a listing offers only what it keeps, and a
// destroy or an adoption scans again under the session's admission, which no
// Move of that session can hold at the same time.
//
// The Move ownership is read after the engines answered, so a Move that started
// during a slow scan already counts.
func (c *Controller) filterOrphanCandidates(scan *core.OrphanScan, candidates []core.RecoveryCandidate) error {
	moves, err := store.LoadMoveOperations()
	if err != nil {
		return l10n.NewError("cannot read Move resource ownership: %s", err)
	}
	held, err := store.MoveHeldEnvironments()
	if err != nil {
		return l10n.NewError("cannot read Move resource ownership: %s", err)
	}
	for _, candidate := range candidates {
		if ownsPreparedDestination(moves, &candidate) || c.stateRepresents(&candidate) {
			continue
		}
		if index := slices.IndexFunc(held, func(held store.MoveHeldEnvironment) bool {
			return c.placementNames(&candidate, held.SessionID, &held.Placement)
		}); index >= 0 {
			scan.Warnings = append(scan.Warnings, moveHeldNote(&candidate, &held[index]))
			continue
		}
		if record := c.State.Sessions.GetShared(candidate.SessionID); record != nil {
			state := record.State
			candidate.TrackedSession = &state
		}
		scan.Candidates = append(scan.Candidates, candidate)
	}
	return nil
}

// ownsPreparedDestination reports whether a Move launched this EC2 instance as
// its destination. The instance may not have a known ID yet, so no environment
// names it.
func ownsPreparedDestination(moves []core.MoveOperation, candidate *core.RecoveryCandidate) bool {
	ec2, isEC2 := candidate.Locator.(core.TargetLocatorAwsEc2)
	return isEC2 && slices.ContainsFunc(moves, func(operation core.MoveOperation) bool {
		destination := operation.PreparedDestination
		if operation.Selection.SessionID != candidate.SessionID || destination == nil || !destination.OwnsResource() {
			return false
		}
		owned, known := destination.InstanceID()
		return !known || owned == ec2.InstanceID
	})
}

// moveHeldNote says why a worker that no session names is not offered, and what
// ends the Move's hold on it.
func moveHeldNote(candidate *core.RecoveryCandidate, held *store.MoveHeldEnvironment) l10n.Message {
	worker := recoveryWorkerName(candidate)
	if held.Retained {
		return l10n.Msg("target %s: %s was left out, because an earlier Move of session %s kept it as its source. To delete it, see: %s",
			candidate.TargetTemplateID, worker, held.SessionID, core.MjCommand("move-sources --session "+held.SessionID))
	}
	return l10n.Msg("target %s: %s was left out, because an unfinished Move of session %s still needs it. Let the Move finish or retry it.",
		candidate.TargetTemplateID, worker, held.SessionID)
}

// recoveryWorkerName names a worker in a message: its container or EC2
// instance, or "the worker" on a bare machine, which has one for each session.
func recoveryWorkerName(candidate *core.RecoveryCandidate) any {
	if resource := candidate.Resource(); resource != "" {
		return resource
	}
	return l10n.Msg("the worker")
}

func (c *Controller) finishOrphanScan(scan *orphanScan, allInstances bool) {
	slices.SortStableFunc(scan.Candidates, func(left, right core.RecoveryCandidate) int {
		if order := strings.Compare(left.SessionID, right.SessionID); order != 0 {
			return order
		}
		return cmp.Or(strings.Compare(left.TargetTemplateID, right.TargetTemplateID), strings.Compare(left.Resource(), right.Resource()))
	})
	scan.Candidates = mergeRecoveryEC2(scan.Candidates, &c.Config)
	if !allInstances {
		restrictToInstance(&scan.OrphanScan)
	}
	dropMisnamedContainers(&scan.OrphanScan)
	c.settleBareWorkspaces(scan)
}

// dropMisnamedContainers leaves out containers that carry a session's labels
// but not one of its names, which no session record can name. A tracked
// session's container upgrade renames the container it replaces, and owns it,
// so only another one is reported.
func dropMisnamedContainers(scan *core.OrphanScan) {
	scan.Candidates = slices.DeleteFunc(scan.Candidates, func(candidate core.RecoveryCandidate) bool {
		_, _, container, isContainer := candidate.Locator.CpuContainerScope()
		if !isContainer {
			return false
		}
		if belongs, err := core.ResourceNameBelongsTo(container, candidate.SessionID); err == nil && belongs {
			return false
		}
		if candidate.TrackedSession == nil {
			scan.Warnings = append(scan.Warnings, l10n.Msg("target %s: container %q is labelled for session %s but does not have one of that session's names, so it was ignored",
				candidate.TargetTemplateID, container, candidate.SessionID))
		}
		return true
	})
}

// chooseOrphan is the one worker on targetID that an adoption or a destroy of
// the session acts on. resource names it when the caller did.
//
// A named target reaches every worker of its machine, also those of another
// instance and those a full scan lists under another target. Neither is what
// the caller means: the first need allInstances, and the second need their own
// target or resource, even when the target has no worker of its own. If more
// than one is left, only the caller can say which one is the session's work, so
// nothing is chosen.
//
// The choice is among the workers that exist now, which can differ from the
// ones the caller's scan listed: if it listed two and one has gone since, a
// command without resource finds the other. So removes, which says that the
// caller removes the worker, chooses a container or an EC2 instance only when
// resource names it (#2659). A bare machine has one worker for each session
// and no name for it. An adoption removes nothing, and acts on what it finds.
// Only an adoption asks whether a worker belongs elsewhere: a destroy gives
// every named worker's command through targetID whatever the answer, so it asks
// no other target.
func (c *Controller) chooseOrphan(scan *orphanScan, sessionID, targetID string, resource *string, allInstances, removes bool, executor core.CommandExecutor) (core.RecoveryCandidate, error) {
	var none core.RecoveryCandidate
	var refused error
	var found, elsewhere []core.RecoveryCandidate
	listings := map[string][]core.RecoveryCandidate{}
	for _, candidate := range scan.Candidates {
		if !requestedOrphan(&candidate, sessionID, resource) {
			continue
		}
		if err := requireInstanceAccess(&candidate, scan.InstanceID, allInstances); err != nil {
			refused = cmp.Or(refused, err)
			continue
		}
		if resource != nil || removes {
			found = append(found, candidate)
			continue
		}
		elsewhereToo, err := c.listedElsewhere(&candidate, targetID, listings, executor)
		if err != nil {
			return none, err
		}
		if elsewhereToo {
			elsewhere = append(elsewhere, candidate)
		} else {
			found = append(found, candidate)
		}
	}
	if resource == nil && !removes && len(found) == 1 && c.mayBelongElsewhere(&found[0], targetID) {
		found, elsewhere = nil, append(elsewhere, found[0])
	}
	// destroyCommands names each worker through targetID: its scan listed them
	// and read their markers, while the target that a marker names may not
	// reach them at all, as EC2 targets of one region with other accounts.
	destroyCommands := func(workers []core.RecoveryCandidate) string {
		commands := make([]string, len(workers))
		for index := range workers {
			commands[index] = RecoveryDestroyCommand(sessionID, targetID, adviceResource(workers[index].Locator), allInstances)
		}
		return strings.Join(commands, "\n")
	}
	switch {
	// A target's workers are all of one kind, so the first one says whether
	// they have names. A destroy offers every worker this target reaches,
	// also those that a full scan lists under another target.
	case removes && resource == nil && len(found) != 0 && found[0].Resource() != "":
		return none, core.RefusalPreconditionf(
			"`mj recover destroy` removes a container or an EC2 instance only when --resource names it. Nothing was changed. To destroy a worker of session %s on target %s, run its command:\n%s",
			sessionID, targetID, destroyCommands(found))
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1:
		names := make([]string, len(found))
		for index := range found {
			names[index] = found[index].Resource()
		}
		return none, core.RefusalPreconditionf(
			"Session %s has more than one worker on target %s: %s. Nothing was changed. Run the command again and add --resource with the one you mean.",
			sessionID, targetID, strings.Join(names, ", "))
	case len(elsewhere) != 0:
		var workers any
		for index := range elsewhere {
			worker := l10n.Msg("%s (target unknown)", elsewhere[index].Resource())
			if owner := elsewhere[index].Ownership; owner != nil {
				worker = l10n.Msg("%s (target %s)", elsewhere[index].Resource(), owner.TargetTemplateID)
			}
			if index == 0 {
				workers = worker
			} else {
				workers = l10n.Msg("%s, %s", workers, worker)
			}
		}
		return none, core.RefusalPreconditionf(
			"No worker of session %s is known to belong to target %s, which reaches: %s. Nothing was changed. Run the command again with the --target of the one you mean, or keep this target and add --resource with its name.",
			sessionID, targetID, workers)
	case refused != nil:
		return none, refused
	}
	return none, noManagedOrphan(scan, sessionID, targetID, resource)
}

// listedElsewhere reports whether a full scan lists the worker under another
// target than targetID, because its marker names that one. A target that shares
// targetID's scan lists the same workers. An EC2 target of the same region with
// another profile or login may not: it can use another account or lack access,
// and then a full scan lists the worker under targetID (#2863). So that target's
// own scan is asked, and it must list the instance with the marker read through
// it, which mergeRecoveryEC2 ranks first. A scan that fails lists nothing there,
// as in a full scan, unless the command was stopped, which the executor says.
// listings keeps each answer for the rest of the command.
// A bare machine has one worker for each session, which all its targets share.
func (c *Controller) listedElsewhere(candidate *core.RecoveryCandidate, targetID string, listings map[string][]core.RecoveryCandidate, executor core.CommandExecutor) (bool, error) {
	if candidate.Ownership == nil || candidate.Resource() == "" {
		return false, nil
	}
	other := candidate.Ownership.TargetTemplateID
	if !listsOtherTarget(&c.Config, targetID, other) {
		return false, nil
	}
	if sharesRecoveryScan(&c.Config, targetID, other) {
		return true, nil
	}
	rows, asked := listings[other]
	if !asked {
		var err error
		rows, err = scanTargetWorkers([]string{other}, c.Config.Targets, executor, candidate.SessionID)
		if stopped := scanStopped(executor); stopped != nil {
			return false, stopped
		}
		if err != nil {
			slog.Warn("recovery could not ask another target whether it lists a worker; the worker stays with the requested target",
				"session_id", candidate.SessionID, "target_id", targetID, "other_target_id", other, "error", err.Error())
		}
		listings[other] = rows
	}
	return slices.ContainsFunc(rows, func(row core.RecoveryCandidate) bool {
		return row.SessionID == candidate.SessionID && sameResource(row.Locator, candidate.Locator) && recoveryEC2Rank(row) == 0
	}), nil
}

// mayBelongElsewhere reports whether targetID could not read an EC2 worker's
// marker while another target lists the same instances. That one's login may read
// the marker, and a full scan then lists the worker there.
func (c *Controller) mayBelongElsewhere(candidate *core.RecoveryCandidate, targetID string) bool {
	if _, isEC2 := candidate.Locator.(core.TargetLocatorAwsEc2); !isEC2 || candidate.Ownership != nil {
		return false
	}
	for other := range c.Config.Targets {
		if listsOtherTarget(&c.Config, targetID, other) {
			return true
		}
	}
	return false
}

// listsOtherTarget reports whether other is a different configured target whose
// scan lists the workers that targetID's does.
func listsOtherTarget(config *core.Config, targetID, other string) bool {
	_, configured := config.Targets[other]
	return configured && other != targetID && listSamePlace(config, targetID, other)
}

// listSamePlace reports whether two targets can list the same workers, so that a
// full scan has one row for a worker they both see. EC2 targets of one region can
// do that with different profiles and logins, which do not share a scan. For
// other accounts, or a profile without access, it answers yes too, but then no
// instance is in both listings: it is not evidence that the other target sees one.
func listSamePlace(config *core.Config, left, right string) bool {
	leftEC2, leftIsEC2 := config.Targets[left].(core.TargetTemplateAwsEc2)
	rightEC2, rightIsEC2 := config.Targets[right].(core.TargetTemplateAwsEc2)
	if leftIsEC2 && rightIsEC2 {
		return leftEC2.Region == rightEC2.Region
	}
	return sharesRecoveryScan(config, left, right)
}

// Keep the best observation of each EC2 worker before counting hidden workers.
// Each profile and login has already run the same scan a named adoption would.
// Only equally successful scans can offer alternative targets.
func mergeRecoveryEC2(rows []core.RecoveryCandidate, config *core.Config) []core.RecoveryCandidate {
	var merged []core.RecoveryCandidate
	for _, row := range rows {
		_, isEC2 := row.Locator.(core.TargetLocatorAwsEc2)
		index := slices.IndexFunc(merged, func(kept core.RecoveryCandidate) bool {
			return isEC2 && kept.SessionID == row.SessionID && sameResource(kept.Locator, row.Locator) &&
				listSamePlace(config, kept.TargetTemplateID, row.TargetTemplateID)
		})
		if index < 0 {
			merged = append(merged, row)
			continue
		}
		kept := &merged[index]
		if recoveryEC2Rank(row) < recoveryEC2Rank(*kept) {
			merged = append(slices.Delete(merged, index, index+1), row)
			continue
		}
		if rank := recoveryEC2Rank(row); rank > 0 && rank == recoveryEC2Rank(*kept) {
			others := slices.Concat(kept.OtherTargets, []string{row.TargetTemplateID}, row.OtherTargets)
			slices.Sort(others)
			kept.OtherTargets = slices.DeleteFunc(slices.Compact(others), func(id string) bool { return id == kept.TargetTemplateID })
		}
	}
	return merged
}

func recoveryEC2Rank(row core.RecoveryCandidate) int {
	switch {
	case row.Ownership != nil && row.TargetTemplateID == row.Ownership.TargetTemplateID:
		return 0
	case row.Ownership != nil:
		return 1
	case row.Unread == nil && row.Locator.(core.TargetLocatorAwsEc2).Address != nil:
		// The login answered that the worker has no marker.
		return 2
	case row.Locator.(core.TargetLocatorAwsEc2).Address != nil:
		return 3
	default:
		return 4
	}
}

// settleBareWorkspaces reports what the scan could not learn about the
// workspaces of bare SSH workers. It runs last, so that no warning is about a
// worker a session still names or another instance's hidden worker.
//
// A worker without a usable workspace is left out, into scan.unplaced: no
// command can choose it and report its unread records itself, so the listing
// and noManagedOrphan report them beside the prefix's warning (#3113).
func (c *Controller) settleBareWorkspaces(scan *orphanScan) {
	type refusal struct {
		reason  error
		workers int
	}
	refused := map[string]refusal{}
	kept := scan.Candidates[:0]
	for _, candidate := range scan.Candidates {
		bare, isBare := candidate.Locator.(core.TargetLocatorSshBare)
		if candidate.IgnoredWorkspace != nil {
			scan.Warnings = append(scan.Warnings, l10n.Msg("target %s: worker %s records the unsafe workspace %q, which was ignored",
				candidate.TargetTemplateID, candidate.SessionID, *candidate.IgnoredWorkspace))
		}
		if template, ok := c.Config.Targets[candidate.TargetTemplateID].(core.TargetTemplateSshBare); ok && isBare && bare.Workspace == "" {
			target := refused[candidate.TargetTemplateID]
			_, target.reason = configuredBareWorkspace(template, candidate.SessionID)
			target.workers++
			refused[candidate.TargetTemplateID] = target
			scan.unplaced = append(scan.unplaced, candidate)
			continue
		}
		kept = append(kept, candidate)
	}
	scan.Candidates = kept
	for _, targetID := range slices.Sorted(maps.Keys(refused)) {
		target := refused[targetID]
		scan.Warnings = append(scan.Warnings, l10n.Msg("target %s: %s; workers found there without a usable recorded workspace (%d) cannot be recovered until it is corrected",
			targetID, target.reason, target.workers))
	}
}

// Whether the controller's own state still stands for this resource, so
// recovery must leave it alone.
//
// A session stands for a resource only while some session record holds
// the locator that names it; every record is checked, because a sub-agent
// child borrows its parent's container and keeps the owner alive. Sharing
// the session id is not enough: a failed provision and a failed move both
// clear the locator and leave the session in `error`, and such a record
// has no way of its own to reach the resource it left running.
//
// While the controller is provisioning or tearing a session down it is
// writing that locator, so a record in one of those states is taken as
// representing its resource whatever the locator says at this instant.
func (c *Controller) stateRepresents(candidate *core.RecoveryCandidate) bool {
	if record := c.State.Sessions.GetShared(candidate.SessionID); record != nil {
		if _, bare := record.Target.(core.TargetLocatorSshHostBare); bare || locatorInFlight(record.State) {
			return true
		}
	}
	for record := range c.State.Sessions.Values() {
		placement := store.EnvironmentPlacement{Target: record.Target, MachineID: record.MachineID, TargetTemplateID: record.TargetTemplateID, Runtime: record.TargetRuntime}
		if c.placementNames(candidate, record.ID, &placement) {
			return true
		}
	}
	return false
}

// placementNames reports whether a session's placement is where the candidate
// runs. Session records and Moves are both asked here.
//
// A bare SSH worker's root is named by the session id alone, so one login has
// one worker per session, and a Move between bare targets of one login keeps
// it. The placement's login therefore answers for it whatever the workspace
// paths say: for a worker whose files name no workspace, the scan derives the
// path from the prefix as configured now, and the placement keeps the one the
// session was created with. The placement's own settings say which login that
// is, because its target may have been changed or removed since.
//
// This says whose worker it is, not whose files: deleting a workspace still
// needs the exact path that the worker recorded (DestroyOrphanWorker).
func (c *Controller) placementNames(candidate *core.RecoveryCandidate, sessionID string, placement *store.EnvironmentPlacement) bool {
	if placement.Target == nil {
		return false
	}
	bare, isBare := placement.Target.(core.TargetLocatorSshBare)
	scanned, scannedBare := c.Config.Targets[candidate.TargetTemplateID].(core.TargetTemplateSshBare)
	if isBare && scannedBare && sessionID == candidate.SessionID {
		// Without settings the login is unknown, and the paths below decide.
		settings, err := core.TargetRuntimeSettingsFor(sessionID, placement.TargetTemplateID, placement.MachineID, placement.Target, placement.Runtime, &c.Config)
		if err == nil && core.MachineHostsPlacement(core.MachineSsh{SSH: scanned.SSH}, &bare.Host, settings) {
			return true
		}
	}
	return sameResource(placement.Target, candidate.Locator)
}

// adoptionStop is which of the two outside events, if any, ended a raced
// piece of an adoption.
type adoptionStop int

const (
	adoptionNotStopped adoptionStop = iota
	adoptionStopCancelled
	adoptionStopDraining
)

var (
	errAdoptionCancelled = errors.New("adoption cancelled")
	errAdoptionDraining  = errors.New("daemon handoff began")
)

// raceAdoptionStops is `tokio::select! { biased; control.cancelled; the
// handoff drain; work }`. A stop that has already happened wins before work
// starts; one that happens during work ends the context work runs under, and
// work's failure then reads as the stop.
func raceAdoptionStops[T any](ctx context.Context, control *AdoptionControl, work func(ctx context.Context) (T, error)) (T, adoptionStop, error) {
	var zero T
	cancelled := control.Cancelled
	if cancelled == nil {
		cancelled = context.Background()
	}
	if cancelled.Err() != nil {
		return zero, adoptionStopCancelled, nil
	}
	if core.UpgradeIsDraining() {
		return zero, adoptionStopDraining, nil
	}
	raced, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stopCancelled := context.AfterFunc(cancelled, func() { cancel(errAdoptionCancelled) })
	defer stopCancelled()
	watching, stopWatching := context.WithCancel(ctx)
	watcher := make(chan struct{})
	go func() {
		defer close(watcher)
		// The wait ends with the drain, which stops the work, or with the
		// context, which only tells the watcher to go.
		if core.UpgradeGate().WaitUntilDraining(watching) == nil {
			cancel(errAdoptionDraining)
		}
	}()
	value, err := work(raced)
	stopWatching()
	<-watcher
	if err != nil {
		switch context.Cause(raced) {
		case errAdoptionCancelled:
			return zero, adoptionStopCancelled, nil
		case errAdoptionDraining:
			return zero, adoptionStopDraining, nil
		}
		return zero, adoptionNotStopped, err
	}
	return value, adoptionNotStopped, nil
}

// adoptionRace is raceAdoptionStops for work whose failure is the failure of
// the adoption: each stop is an error that says why.
func adoptionRace[T any](ctx context.Context, control *AdoptionControl, cancelledMessage l10n.Text, drainingMessage l10n.Text, work func(ctx context.Context) (T, error)) (T, error) {
	value, stop, err := raceAdoptionStops(ctx, control, work)
	switch stop {
	case adoptionStopCancelled:
		var zero T
		return zero, l10n.NewError(cancelledMessage)
	case adoptionStopDraining:
		var zero T
		return zero, l10n.NewError(drainingMessage)
	case adoptionNotStopped:
	}
	return value, err
}

func (c *Controller) AdoptOrphanWorkerControlled(ctx context.Context, request *client.RecoveryAdoptionRequest, executor core.CommandExecutor, control AdoptionControl) AdoptionOutcome {
	sessionID := request.SessionID
	var admission *AdoptionInstall
	var failureOwner *core.SessionRecord
	result := c.adoptOrphanWorkerInner(ctx, request, executor, &control, &admission, &failureOwner)
	if settled, ok := errors.AsType[adoptionSettled](result); ok {
		// The answer scans the target, so it waits until nothing is held.
		admission.Release()
		return AdoptionOutcome{Result: async.Result[struct{}]{Err: c.refuseTrackedAdoption(&settled.record, request, executor)}}
	}
	stopped := control.Cancelled != nil && control.Cancelled.Err() != nil
	if result != nil && admission == nil && !stopped && !core.UpgradeIsDraining() && failureOwner != nil {
		expected := failureOwner
		owner, stop, enterErr := raceAdoptionStops(ctx, &control, func(ctx context.Context) (*core.ForegroundAdmission, error) {
			return control.enterForeground(ctx, sessionID, "adoption failure", executor)
		})
		if stop == adoptionNotStopped {
			var work *core.UpgradeWork
			if enterErr == nil {
				work, enterErr = core.UpgradeActivityUnlessDraining("adoption install")
				if enterErr != nil {
					owner.Release()
				}
			}
			if enterErr == nil {
				admission = &AdoptionInstall{session: owner, handoff: work}
				result = c.recordAdoptionFailure(expected, result)
			} else {
				result = l10n.NewError("could not retain adoption failure: %s: %s", enterErr, result)
			}
		}
	}
	return AdoptionOutcome{Result: async.Result[struct{}]{Err: result}, Admission: admission}
}

func (c *Controller) adoptOrphanWorkerInner(ctx context.Context, request *client.RecoveryAdoptionRequest, executor core.CommandExecutor, control *AdoptionControl, installAdmission **AdoptionInstall, failureOwner **core.SessionRecord) error {
	sessionID := request.SessionID
	targetID := request.TargetID
	profileOverride := request.Profile
	bundleOverride := request.Bundle
	allInstances := request.AllInstances
	if err := ValidateRecoveryResource(request.Resource); err != nil {
		return err
	}
	var record core.SessionRecord
	var newlyAdopted bool
	// lookupBundleID is the ID a new record's project was looked up by (an
	// alias or the canonical ID); empty for a tracked record.
	// configuredBundle is the config entry the project was built from when
	// the catalog had no row for it; nil when it came from the catalog.
	var lookupBundleID string
	var configuredBundle *core.ProjectBundle
	if existing, tracked := c.State.Sessions.Get(sessionID); tracked {
		// Adoption records its session before projection attachment, so a
		// failed attachment leaves a tracked session that never connected. That
		// record is the one to finish, not a reason to refuse the retry.
		unfinished, err := adoptionUnfinished(&existing, targetID)
		if err != nil {
			return err
		}
		if !unfinished {
			return c.refuseTrackedAdoption(&existing, request, executor)
		}
		for _, check := range []struct {
			flag      string
			requested *string
			adopted   string
		}{
			{"profile", profileOverride, existing.LastProfile},
			{"bundle", bundleOverride, existing.BundleID},
		} {
			if check.requested != nil && *check.requested != check.adopted {
				return core.RefusalPreconditionf("session %s was already adopted with %s %q; retry without --%s", sessionID, check.flag, check.adopted, check.flag)
			}
		}
		if adopted := core.RecoveryResource(existing.Target); request.Resource != nil && *request.Resource != adopted {
			if adopted == "" {
				return noManagedOrphan(&orphanScan{}, sessionID, targetID, request.Resource)
			}
			return core.RefusalPreconditionf(
				"Session %s is already being adopted with %s, so it cannot be adopted with %s too. Nothing was changed. To finish that adoption, run the command again with --resource %s. To delete %s and its files instead, run: %s",
				sessionID, adopted, *request.Resource, adopted, *request.Resource,
				RecoveryDestroyCommand(sessionID, targetID, request.Resource, allInstances))
		}
		// Only a request that passed the target/profile/bundle/resource checks
		// can publish a diagnostic on this provisional resource owner.
		owner := existing
		*failureOwner = &owner
		record, newlyAdopted = existing, false
	} else {
		scan, err := c.scanOrphanWorkersOnTarget(targetID, executor, true)
		if err != nil {
			return err
		}
		if err := unreadAdoptionRefusal(&scan.OrphanScan, sessionID, request.Resource, allInstances); err != nil {
			return err
		}
		candidate, err := c.chooseOrphan(&scan, sessionID, targetID, request.Resource, allInstances, false, executor)
		if err != nil {
			return err
		}
		// A worker chosen beside others whose records were read.
		if err := adoptionUnread(&candidate); err != nil {
			return err
		}
		var profileID string
		switch {
		case profileOverride != nil:
			profileID = *profileOverride
		case candidate.Ownership != nil:
			profileID = candidate.Ownership.ProfileID
		default:
			return core.RefusalPreconditionf("orphan has no ownership marker; pass --profile")
		}
		var bundleID string
		switch {
		case bundleOverride != nil:
			bundleID = *bundleOverride
		case candidate.Ownership != nil:
			bundleID = candidate.Ownership.BundleID
		default:
			return core.RefusalPreconditionf("orphan has no ownership marker; pass --bundle")
		}
		profile, ok := c.Config.Profiles[profileID]
		if !ok {
			return core.RefusalPreconditionf("unknown profile %q", profileID)
		}
		lookupBundleID = bundleID
		canonical, saved, found, err := store.SavedProject(bundleID)
		if err != nil {
			return err
		}
		var project core.ProjectBundleSnapshot
		if found {
			bundleID, project = canonical, saved
		} else {
			bundle, ok := c.Config.Bundles[bundleID]
			if !ok {
				return core.RefusalPreconditionf("unknown project %q", bundleID)
			}
			project, err = mjimport.Snapshot(&bundle, executor, false)
			if err != nil {
				return err
			}
			configuredBundle = &bundle
		}
		workspaceID := core.DefaultWorkspaceID
		if candidate.Ownership != nil {
			workspaceID = candidate.Ownership.WorkspaceID
		}
		template := c.Config.Targets[targetID]
		candidate.Locator, err = adoptedWorkspaceStorage(template, candidate.Locator, sessionID, targetID, executor)
		if err != nil {
			return err
		}
		backend, err := recoveryBackendLocator(template, candidate.Locator, sessionID)
		if err != nil {
			return err
		}
		containerWorkspace, err := adoptedContainerWorkspace(&backend, sessionID, executor)
		if err != nil {
			return err
		}
		noGithubCredentials := c.Config.Github.WithholdsCredentials(false)
		if candidate.Ownership != nil {
			noGithubCredentials = candidate.Ownership.NoGithubCredentials
		}
		record = adoptedSessionRecord(sessionID, targetID, profileID, profile.Kind, bundleID, workspaceID, candidate.Locator)
		settings, err := record.TargetRuntimeSettings(&c.Config)
		if err != nil {
			return err
		}
		runtime := *settings
		record.TargetRuntime = &runtime
		// The adoption template was validated against the locator,
		// so its machine is the placement's.
		record.MachineID = nil
		if machine, ok := c.Config.TemplateMachineID(targetID); ok {
			record.MachineID = &machine
		}
		record.NoGithubCredentials = noGithubCredentials
		record.ContainerWorkspace = containerWorkspace
		record.Project = &project
		record.AdoptedWorkspaceGuess = candidate.GuessedWorkspace
		newlyAdopted = true
	}
	// Capture the definition used to discover/build this record. A built-in
	// name can reappear with a different implicit definition after rename.
	targetDefinition, hasTargetDefinition := c.Config.Targets[record.TargetTemplateID]
	locator := record.Target
	if locator == nil {
		return l10n.NewError("adopted session has no target locator")
	}
	backend, err := targets.BackendLocator(locator, &record, &c.Config)
	if err != nil {
		return err
	}
	plan, err := targets.ReconnectPlan(&backend, sessionID)
	if err != nil {
		return err
	}
	if len(plan.Commands) == 0 {
		return l10n.NewError("reconnect plan is empty")
	}
	spec := plan.Commands[0]
	// Rust's `.await.context("read adoption projection generation")??` names
	// only a failed task. The read runs inline here, so its error passes
	// through as it is; the configuration and owner reads below do the same.
	generation, generationPresent, err := store.ReadProjectionGenerationIfPresent(sessionID)
	if err != nil {
		return err
	}
	var expectedProjectionGeneration *uint64
	if generationPresent {
		expectedProjectionGeneration = &generation
	}
	relay, err := adoptionRace(ctx, control, "adoption cancelled; the worker continues running; rerun recover adopt", "adoption cancelled for daemon handoff; rerun recover adopt",
		func(ctx context.Context) (*sessionruntime.RelayClient, error) {
			relay, err := sessionruntime.PrepareAdoption(ctx, &spec, sessionID)
			if err != nil {
				return nil, l10n.NewError("orphan relay could not attach: %s", err)
			}
			return relay, nil
		})
	if err != nil {
		return err
	}
	// The preparation connection is closed on every exit; the attachment
	// detaches it first when it gets that far.
	defer relay.Close()
	operational, err := adoptionRace(ctx, control, "adoption cancelled; the worker continues running", "adoption cancelled for daemon handoff",
		func(ctx context.Context) (core.RelayOperationalState, error) {
			return relay.Status(ctx)
		})
	if err != nil {
		return err
	}
	if err := ensureAdoptableWorker(&operational); err != nil {
		return err
	}
	control.Chosen.Store(adviceResource(locator))
	relay.SetAdoptionWaitProgress(control.Progress)
	needsCut, stop, cutErr := raceAdoptionStops(ctx, control, func(ctx context.Context) (bool, error) {
		return sessionruntime.AdoptionNeedsCut(ctx, relay, sessionID)
	})
	switch stop {
	case adoptionStopCancelled:
		return l10n.NewError("adoption cancelled; worker continues running")
	case adoptionStopDraining:
		return l10n.NewError("adoption cancelled for daemon handoff; rerun recover adopt")
	case adoptionNotStopped:
	}
	var baseline *core.LiveSessionBaseline
	if cutErr == nil {
		if needsCut {
			read, err := adoptionRace(ctx, control, "adoption cancelled while waiting; the worker continues running; rerun recover adopt", "adoption cancelled for daemon handoff while waiting; rerun recover adopt",
				func(ctx context.Context) (core.LiveSessionBaseline, error) {
					return relay.LiveSessionBaseline(ctx)
				})
			if err != nil {
				return err
			}
			baseline = &read
		}
	} else {
		var unsupported sessionruntime.LiveBaselineUnsupported
		if !errors.As(cutErr, &unsupported) {
			return cutErr
		}
		identity, err := store.OwnershipIdentity()
		if err != nil {
			return err
		}
		var created *string
		if _, ok := c.Config.Targets[targetID]; ok {
			if candidates, err := scanTargetWorkers([]string{targetID}, c.Config.Targets, executor, ""); err == nil {
				for _, candidate := range candidates {
					if sameResource(locator, candidate.Locator) {
						created = candidate.InstanceID
						break
					}
				}
			}
		}
		needsAllInstances := created == nil || *created != identity.String()
		unsupportedError := unsupportedOrphanAdoption(sessionID, targetID, adviceResource(locator), needsAllInstances)
		if !newlyAdopted {
			owner, err := adoptionRace(ctx, control, "adoption cancelled", "adoption cancelled for daemon handoff",
				func(ctx context.Context) (*core.ForegroundAdmission, error) {
					return control.enterForeground(ctx, sessionID, "adoption refusal", executor)
				})
			if err != nil {
				return err
			}
			handoff, err := core.UpgradeActivityUnlessDraining("adoption install")
			if err != nil {
				owner.Release()
				return err
			}
			*installAdmission = &AdoptionInstall{session: owner, handoff: handoff}
			if err := c.revalidateAdoptionResource(&record); err != nil {
				return err
			}
			current, err := store.RefuseAdoptionIfCurrent(&record, fmt.Sprintf("orphan adoption failed: %s", unsupportedError), now())
			if err != nil {
				return err
			}
			c.State.Sessions.Insert(sessionID, current)
		}
		return unsupportedError
	}
	var cut *store.AdoptionCut
	if baseline != nil {
		if _, err := adoptionRace(ctx, control, "adoption cancelled; cut discarded", "daemon handoff began; cut discarded; rerun recover adopt",
			func(ctx context.Context) (struct{}, error) {
				return struct{}{}, sessionruntime.CacheBaselineAttachments(ctx, relay, baseline)
			}); err != nil {
			return err
		}
		projection, err := transcript.MaterializedSessionFromLiveBaseline(baseline)
		if err != nil {
			return err
		}
		cut = &store.AdoptionCut{Projection: projection, Baseline: *baseline}
	}
	if core.TestHooksEnabled() {
		if err := core.ReachTestHook("adoption_cut_before_install"); err != nil {
			return err
		}
	}
	// The wait owns no handoff admission. The cut is discarded if a drain
	// or another lifecycle won before this single install decision.
	installOwner, err := adoptionRace(ctx, control, "adoption cancelled before install; cut discarded", "daemon handoff began before adoption install; cut discarded; rerun recover adopt",
		func(ctx context.Context) (*core.ForegroundAdmission, error) {
			return control.enterForeground(ctx, sessionID, "adoption install", executor)
		})
	if err != nil {
		return err
	}
	// The install owner and the configuration owner go with every exit that
	// has not handed them to the writer.
	var configOwner *core.ConfigReadGuard
	handedToWriter := false
	defer func() {
		if !handedToWriter {
			installOwner.Release()
			closeConfigReadGuard(configOwner)
		}
	}()
	if err := c.revalidateAdoptionResource(&record); err != nil {
		return err
	}
	operational, err = adoptionRace(ctx, control, "adoption cancelled before install; cut discarded", "daemon handoff began during the worker probe; cut discarded; rerun recover adopt",
		func(ctx context.Context) (core.RelayOperationalState, error) {
			state, err := relay.Status(ctx)
			if err != nil {
				return core.RelayOperationalState{}, l10n.NewError("worker disappeared before adoption install; cut discarded: %s", err)
			}
			return state, nil
		})
	if err != nil {
		return err
	}
	if err := ensureAdoptableWorker(&operational); err != nil {
		return err
	}
	// No remote work runs under this owner. A rename either sees this new
	// row in its migration, or completes first and invalidates this lookup.
	type lockedConfig struct {
		config core.Config
		owner  *core.ConfigReadGuard
	}
	locked, err := adoptionRace(ctx, control, "adoption cancelled before configuration validation", "daemon handoff began before configuration validation",
		func(ctx context.Context) (lockedConfig, error) {
			config, owner, err := core.ConfigLoadLocked()
			if err != nil {
				return lockedConfig{}, err
			}
			return lockedConfig{config: config, owner: owner}, nil
		})
	if err != nil {
		return err
	}
	configOwner = locked.owner
	durable, err := store.ReadDurableSessionRecord(sessionID)
	if err != nil {
		return err
	}
	alreadyInstalled := durable != nil
	// The lifecycle holder protects row ownership, and the config owner
	// serializes renames through installation. A tracked retry already has
	// its harness/access metadata and must not depend on deleted templates.
	if !alreadyInstalled {
		if _, ok := locked.config.Profiles[record.LastProfile]; !ok {
			return core.RefusalPreconditionf("profile %q is no longer configured; worker continues running; retry recover adopt with --profile selecting a configured profile", record.LastProfile)
		}
		currentTemplate, stillConfigured := locked.config.Targets[record.TargetTemplateID]
		if !hasTargetDefinition || !stillConfigured || !reflect.DeepEqual(currentTemplate, targetDefinition) {
			return core.RefusalPreconditionf("target template %q changed or is no longer configured; worker continues running; retry recover adopt selecting its current target template", record.TargetTemplateID)
		}
		// RemoveBundle hides the project's catalog row and reads the
		// sessions under this lock, so the adopted session is either refused
		// here or seen by a later removal.
		saved, err := adoptedProjectStillSaved(&locked.config, lookupBundleID, configuredBundle, &record)
		if err != nil {
			return err
		}
		if !saved {
			return core.RefusalPreconditionf("project %q changed or is no longer saved; worker continues running; retry recover adopt with --bundle selecting a saved project", record.BundleID)
		}
	}
	handoff, err := core.UpgradeActivityUnlessDraining("adoption install")
	if err != nil {
		return err
	}
	holders := adoptionInstallHolders{install: AdoptionInstall{session: installOwner, handoff: handoff}, config: configOwner}
	handedToWriter = true
	accepted, err := adoptionRace(ctx, control, "adoption cancelled before writer acceptance; cut discarded", "daemon handoff began before writer acceptance; cut discarded; rerun recover adopt",
		func(ctx context.Context) (*store.AcceptedDatabaseWrite[core.SessionRecord, adoptionInstallHolders], error) {
			return store.EnqueueAdoptedSession(ctx, record, cut, expectedProjectionGeneration, now(), holders)
		})
	if err != nil {
		holders.release()
		return err
	}
	// Acceptance owns the guard until the writer answers; a writer that
	// stops without answering leaves it with this frame.
	reply, err := accepted.Finish()
	if err != nil {
		holders.release()
		return err
	}
	closeConfigReadGuard(reply.Guard.config)
	if reply.Err != nil {
		install := reply.Guard.install
		*installAdmission = &install
		return reply.Err
	}
	current := reply.Value
	c.State.Sessions.Insert(sessionID, current)
	owner := current
	*failureOwner = &owner
	if newlyAdopted && current.AdoptedWorkspaceGuess != "" {
		slog.Warn("adopted a worker whose workspace is a guess; closing the session removes only the guessed place",
			"session_id", sessionID, "target_id", record.TargetTemplateID,
			"workspace", current.AdoptedWorkspaceGuess)
	}
	if err := c.finishAdoptionAttachment(ctx, struct {
		V0 *core.CommandSpec
		V1 *sessionruntime.RelayClient
	}{V0: &spec, V1: relay}, current, reply.Guard.install, executor, control, installAdmission); err != nil {
		return l10n.NewError("worker adopted; reattaching failed: %s", err)
	}
	return nil
}

// adoptedProjectStillSaved decides, under the config lock, whether a new
// adoption's project is still the one it was resolved as. The catalog is
// read once: a row must be visible, map to the same canonical project and
// describe the same accepted project (sameAcceptedProject). A removal and a
// save of another repository under the same ID retires the old row and shows
// the new one under the ID, so visibility alone is not enough. Without a row,
// the project must still come from the same config entry. A tracked record
// whose row vanished has no lookup to repeat and is refused.
func adoptedProjectStillSaved(config *core.Config, lookupBundleID string, configuredBundle *core.ProjectBundle, record *core.SessionRecord) (bool, error) {
	if lookupBundleID == "" || record.Project == nil {
		return false, nil
	}
	canonical, current, hidden, found, err := store.CatalogProject(lookupBundleID)
	if err != nil {
		return false, err
	}
	if found {
		return !hidden && canonical == record.BundleID && sameAcceptedProject(&current, record.Project), nil
	}
	if configuredBundle == nil {
		return false, nil
	}
	entry, ok := config.Bundles[lookupBundleID]
	return ok && entry.SameRepositoryDefinition(*configuredBundle), nil
}

// adoptionInstallHolders is what an accepted adoption write carries until the
// writer answers: the install admission and the configuration owner that
// serializes renames through installation.
type adoptionInstallHolders struct {
	install AdoptionInstall
	config  *core.ConfigReadGuard
}

func (h adoptionInstallHolders) release() {
	h.install.Release()
	closeConfigReadGuard(h.config)
}

// closeConfigReadGuard gives up a configuration owner, which Rust drops.
func closeConfigReadGuard(guard *core.ConfigReadGuard) {
	if guard == nil {
		return
	}
	if err := guard.Close(); err != nil {
		slog.Warn("could not release the configuration lock held by an adoption", "error", err.Error())
	}
}

// refuseTrackedAdoption is the refusal to adopt a session that Mjolnir already
// has. A leftover worker cannot be adopted while its session ID is taken: the ID
// would have to name two sessions. It can only be destroyed, and the refusal
// gives the command that destroys the worker that the same request chooses, or
// its reason for choosing none.
func (c *Controller) refuseTrackedAdoption(record *core.SessionRecord, request *client.RecoveryAdoptionRequest, executor core.CommandExecutor) error {
	unfinished, err := adoptionUnfinished(record, record.TargetTemplateID)
	if err != nil {
		return err
	}
	if unfinished {
		return core.RefusalPreconditionf(
			"Session %s is already being adopted on target %s. Nothing was changed. To finish that adoption, run the command again with --target %s.",
			record.ID, record.TargetTemplateID, record.TargetTemplateID)
	}
	words := l10n.Msg("Mjolnir already has session %s, in state %s. Nothing was changed.", record.ID, record.State.AsStr())
	scan, err := c.scanOrphanWorkersOnTarget(request.TargetID, executor, true)
	// The warnings are reported below for every outcome, not only where a missing
	// worker's error would carry them.
	warnings := scan.Warnings
	scan.Warnings = nil
	var leftover core.RecoveryCandidate
	if err == nil {
		leftover, err = c.chooseOrphan(&scan, record.ID, request.TargetID, request.Resource, request.AllInstances, false, executor)
	}
	var none noOrphanError
	switch {
	case err == nil:
		words = l10n.Msg("%s %s", words, l10n.Msg("The session left a worker behind on target %s. If you do not need that worker's files, destroy it with: %s",
			request.TargetID, RecoveryDestroyCommand(record.ID, request.TargetID, adviceResource(leftover.Locator), request.AllInstances)))
	case errors.As(err, &none) && (request.Resource == nil || recordNamesWorker(record, request.TargetID, request.Resource)):
		// Nothing was left behind, and the caller did not ask for another worker.
	default:
		words = l10n.Msg("%s %s", words, l10n.Msg("Mjolnir looked for a worker that the session left behind: %s", err))
	}
	for _, warning := range warnings {
		words = l10n.Msg("%s\n%s", words, l10n.Msg("warning: %s", warning))
	}
	// The guess is about the session only while its worker is still there.
	if bare, isBare := record.Target.(core.TargetLocatorSshBare); isBare && record.AdoptedWorkspaceGuess != "" && bare.Workspace == record.AdoptedWorkspaceGuess {
		words = l10n.Msg("%s\n%s", words, l10n.Msg("warning: %s", l10n.Msg("worker %s recorded no usable workspace. Mjolnir assumed %s, from the workspace_prefix that target %s had when the worker was adopted. If the session was created with another prefix, closing it leaves its real workspace behind.",
			record.ID, record.AdoptedWorkspaceGuess, record.TargetTemplateID)))
	}
	return core.RefusalPreconditionMsg(words)
}

func (c *Controller) finishAdoptionAttachment(ctx context.Context, prepared struct {
	V0 *core.CommandSpec
	V1 *sessionruntime.RelayClient
}, expected core.SessionRecord, guard AdoptionInstall, executor core.CommandExecutor, control *AdoptionControl, publicationAdmission **AdoptionInstall) error {
	spec, relay := prepared.V0, prepared.V1
	// The preparation connection is closed on every exit; detaching it below
	// closes it first.
	defer relay.Close()
	sessionID := expected.ID
	installed := control.Installed
	control.Installed = nil
	if installed != nil {
		acknowledged, notice := async.NewOneshot[struct{}]()
		if !installed.Send(AdoptionPublication{Admission: guard, Acknowledged: acknowledged, GuessedWorkspace: expected.AdoptedWorkspaceGuess}) {
			guard.Release()
			acknowledged.Drop()
			return l10n.NewError("worker adopted; reattaching interrupted before installed notice")
		}
		if _, err := notice.Recv(ctx); err != nil {
			return l10n.NewError("worker adopted; reattaching interrupted before installed notice: %s", err)
		}
	} else {
		guard.Release()
	}
	if err := relay.Detach(ctx); err != nil {
		return l10n.NewError("worker adopted; could not close preparation connection: %s", err)
	}
	connection, err := adoptionRace(ctx, control, "attachment interrupted", "attachment interrupted for daemon handoff",
		func(ctx context.Context) (*sessionruntime.StandaloneSession, error) {
			connection, err := sessionruntime.ConnectCommand(ctx, spec, sessionID)
			if err != nil {
				return nil, err
			}
			keep := false
			defer func() {
				if !keep {
					connection.Close()
				}
			}()
			if err := ensureAdoptableWorker(connection.OperationalState()); err != nil {
				return nil, err
			}
			// This shared wait retains the controller-owned startup deadline
			// for pre-66 workers; current workers decide their own expiry.
			if _, err := sessionruntime.WaitForNativeSession(ctx, connection, executor, expected.HarnessKind); err != nil {
				return nil, err
			}
			if err := ensureAdoptableWorker(connection.OperationalState()); err != nil {
				return nil, err
			}
			keep = true
			return connection, nil
		})
	if err != nil {
		return l10n.NewError("worker adopted; reattaching failed: %s", err)
	}
	native := connection.OperationalState().NativeSessionID
	if native != nil {
		copied := *native
		native = &copied
	}
	// Close this ordinary connection before another actor attaches.
	if err := connection.Detach(ctx); err != nil {
		return l10n.NewError("worker adopted; detaching attachment probe failed: %s", err)
	}
	owner, err := adoptionRace(ctx, control, "worker adopted; reattaching interrupted before publication", "worker adopted; reattaching interrupted for daemon handoff",
		func(ctx context.Context) (*core.ForegroundAdmission, error) {
			return control.enterForeground(ctx, sessionID, "adoption connected publication", executor)
		})
	if err != nil {
		return err
	}
	handoff, err := core.UpgradeActivityUnlessDraining("adoption connected publication")
	if err != nil {
		owner.Release()
		return err
	}
	publication := AdoptionInstall{session: owner, handoff: handoff}
	accepted, err := adoptionRace(ctx, control, "worker adopted; reattaching interrupted before publication", "worker adopted; reattaching interrupted for daemon handoff",
		func(ctx context.Context) (*store.AcceptedDatabaseWrite[core.SessionRecord, AdoptionInstall], error) {
			return store.EnqueueAdoptionConnected(ctx, expected, native, now(), publication)
		})
	if err != nil {
		publication.Release()
		return err
	}
	reply, err := accepted.Finish()
	if err != nil {
		publication.Release()
		return err
	}
	// Acceptance owns the definitive reply even when its writer rejects a
	// stale publication. Handoff cannot race a second admission attempt.
	held := reply.Guard
	*publicationAdmission = &held
	if reply.Err != nil {
		return reply.Err
	}
	c.State.Sessions.Insert(sessionID, reply.Value)
	// The short connected-publication holder spans runtime refresh and
	// the final reply; ordinary catch-up above owns no lifecycle holder.
	return nil
}

func (c *Controller) revalidateAdoptionResource(expected *core.SessionRecord) error {
	state, err := store.LoadState()
	if err != nil {
		return err
	}
	if expected.Target == nil {
		return l10n.NewError("adoption has no worker locator")
	}
	for current := range state.Sessions.Values() {
		if current.ID != expected.ID && current.Target != nil && sameResource(current.Target, expected.Target) {
			return l10n.NewError("worker is already named by session %s in state %s; adoption cut discarded", current.ID, current.State.AsStr())
		}
	}
	if current := state.Sessions.GetShared(expected.ID); current != nil {
		unfinished, err := adoptionUnfinished(current, expected.TargetTemplateID)
		if err != nil {
			return err
		}
		if !unfinished {
			c.State = state
			return adoptionSettled{record: *current}
		}
		if !(reflect.DeepEqual(current.Target, expected.Target) &&
			current.LastProfile == expected.LastProfile && current.BundleID == expected.BundleID) {
			return l10n.NewError("session %s changed before adoption; cut discarded", expected.ID)
		}
	}
	c.State = state
	return nil
}

// adoptionSettled is what revalidateAdoptionResource finds when its session is
// no longer an unfinished adoption, most often because an earlier run of the
// same adoption finished first. Nothing was written, and the adoption gives the
// answer for a session that Mjolnir already has once it holds no admission.
type adoptionSettled struct{ record core.SessionRecord }

func (e adoptionSettled) Error() string {
	return fmt.Sprintf("session %s is no longer an unfinished adoption", e.record.ID)
}

func (c *Controller) recordAdoptionFailure(expected *core.SessionRecord, errorArg error) error {
	current, err := store.RecordAdoptionFailureIfCurrent(expected, fmt.Sprintf("orphan adoption failed: %s", errorArg), now())
	switch {
	case err != nil:
		return l10n.NewError("could not record the adoption failure: %s: %s", err, errorArg)
	case current != nil:
		c.State.Sessions.Insert(expected.ID, *current)
	default:
		c.State.Sessions.Remove(expected.ID)
	}
	return errorArg
}

// ValidateRecoveryResource refuses a blank resource, which names nothing but
// would match a bare machine's worker, whose resource is empty.
func ValidateRecoveryResource(resource *string) error {
	if resource != nil && strings.TrimSpace(*resource) == "" {
		return core.RefusalPreconditionf("--resource is blank. Give it a container or EC2 instance that `%s` lists, or leave it out.", core.MjCommand("recover scan"))
	}
	return nil
}

// DestroyOrphanWorker takes the context carrying the session's worker permit
// (Rust: the caller's worker-lifecycle scope), which its blocking work runs under.
func (c *Controller) DestroyOrphanWorker(ctx context.Context, sessionID string, targetID string, resource *string, confirmation string, allInstances bool, executor core.CommandExecutor) (core.RecoveryDestroyOutcome, error) {
	if err := core.ValidateRecoveryDestroyConfirmation(sessionID, confirmation); err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	if err := ValidateRecoveryResource(resource); err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	scan, err := c.scanOrphanWorkersOnTarget(targetID, executor, true)
	if err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	candidate, err := c.chooseOrphan(&scan, sessionID, targetID, resource, allInstances, true, executor)
	if err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	template := c.Config.Targets[targetID]
	backend, err := recoveryBackendLocator(template, candidate.Locator, sessionID)
	if err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	return store.RunBlocking(ctx, sessionID, "destroy recovered environment", executor, func(ctx context.Context) (core.RecoveryDestroyOutcome, error) {
		environments, err := store.UnreclaimedWorkerEnvironments(sessionID)
		if err != nil {
			return core.RecoveryDestroyOutcome{}, err
		}
		// A reclaimed record is a tombstone: its retirement already removed
		// what it owned, so a live resource with the same name is not its own.
		// A guessed workspace is only a path: the worker never said it uses
		// it, so no environment there is taken as the worker's (#3162).
		var owned []store.EnvironmentRecord
		for _, environment := range environments {
			if candidate.GuessedWorkspace == "" && environment.OwnerSessionID == sessionID &&
				environment.Placement.Target != nil &&
				environment.Placement.Target.SameResource(candidate.Locator) {
				owned = append(owned, environment)
			}
		}
		if len(owned) == 0 {
			root, err := core.WorkerRoot(&backend, sessionID)
			if err != nil {
				return core.RecoveryDestroyOutcome{}, err
			}
			owner, err := store.Require(ctx, sessionID)
			if err != nil {
				return core.RecoveryDestroyOutcome{}, err
			}
			if err := workerstaging.StopWorker(owner, executor, &backend, root); err != nil {
				return core.RecoveryDestroyOutcome{}, err
			}
			kept := &core.RetainedRecoveryEnvironment{
				WorkerRoot: root, ContainerID: backend.ContainerID, InstanceID: backend.InstanceID,
			}
			if bare, ok := candidate.Locator.(core.TargetLocatorSshBare); ok && candidate.GuessedWorkspace == "" {
				kept.Workspace = bare.Workspace
			}
			kept.Storage = retainedStorage(template, &candidate, &backend, sessionID, executor)
			return core.RecoveryDestroyOutcome{Retained: kept}, nil
		}
		for _, environment := range owned {
			if _, _, err := retireOwnedEnvironment(ctx, environment, &c.Config, executor, BranchDispositionKeep, CheckoutDispositionRemove); err != nil {
				return core.RecoveryDestroyOutcome{}, err
			}
		}
		return core.RecoveryDestroyOutcome{}, nil
	})
}

// retainedStorage is the storage that destroying an unowned orphan leaves in
// place, for the report: the disks the scan read for an EC2 instance, else the
// container's mounts read now that its worker has stopped. A failed read is
// reported with the storage, because the stop already happened. Nil for an
// environment whose storage Mjolnir does not read. template's settings say
// which host directory a helper made for the workspace.
func retainedStorage(template core.TargetTemplate, candidate *core.RecoveryCandidate, backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) *core.RetainedRecoveryStorage {
	if _, ok := candidate.Locator.(core.TargetLocatorAwsEc2); ok {
		return &core.RetainedRecoveryStorage{Disks: slices.Clone(candidate.Disks)}
	}
	target, err := backendTarget(template, nil, containerOverrides{})
	if err != nil {
		return &core.RetainedRecoveryStorage{Unread: &core.RecoveryStorageUnread{Cause: err}}
	}
	mounts, read, err := targets.InspectRecoveryMounts(backend, sessionID, target.Container, executor)
	switch {
	case err != nil:
		return &core.RetainedRecoveryStorage{Unread: &core.RecoveryStorageUnread{Cause: err}}
	case !read:
		return nil
	default:
		return &core.RetainedRecoveryStorage{Mounts: mounts}
	}
}

func unsupportedOrphanAdoption(sessionID string, target string, resource *string, allInstances bool) error {
	return core.RefusalPreconditionf("the worker's history no longer reaches its start, and it predates live-cut recovery, so it cannot be adopted. The agent's work continues on the worker, and its harness session files remain on the target. When you are done, run: %s",
		RecoveryDestroyCommand(sessionID, target, resource, allInstances))
}

// AdoptionDestroyCommand is the command that destroys the worker being adopted,
// whose adviceResource is resource. It asks the current durable record, so a
// provisional retry destroys its session. A session that another adoption has
// since saved with another container does not own this one.
func AdoptionDestroyCommand(sessionID string, target string, resource *string, allInstances bool) (string, error) {
	record, err := store.ReadDurableSessionRecord(sessionID)
	if err != nil {
		return "", err
	}
	if record != nil && recordNamesWorker(record, target, resource) {
		return core.MjCommand("destroy --session " + core.PosixQuote(sessionID)), nil
	}
	return RecoveryDestroyCommand(sessionID, target, resource, allInstances), nil
}

// recordNamesWorker reports whether the worker on target whose adviceResource is
// resource is the one that the session's record names. A container name alone
// does not say that: it is local to one machine.
func recordNamesWorker(record *core.SessionRecord, target string, resource *string) bool {
	return record.Target != nil && record.TargetTemplateID == target &&
		optionalStringEqual(adviceResource(record.Target), resource)
}

// adviceResource is what a suggested command passes as --resource to reach the
// worker at locator and no other. A bare machine's worker has no such name.
func adviceResource(locator core.TargetLocator) *string {
	if resource := core.RecoveryResource(locator); resource != "" {
		return &resource
	}
	return nil
}

func RecoveryDestroyCommand(sessionID string, target string, resource *string, allInstances bool) string {
	id := core.PosixQuote(sessionID)
	quotedTarget := core.PosixQuote(target)
	scope := ""
	if resource != nil {
		scope = " --resource " + core.PosixQuote(*resource)
	}
	if allInstances {
		scope += " --all-instances"
	}
	return core.MjCommand(fmt.Sprintf("recover destroy --session %s --target %s --confirm %s%s", id, quotedTarget, id, scope))
}

// States in which the controller is itself writing the session's locator.
// The record cannot be read as settled evidence about its resource then.
func locatorInFlight(state core.SessionState) bool {
	switch state {
	case core.SessionStateProvisioning, core.SessionStateCheckpointing, core.SessionStateClosing, core.SessionStateDestroying:
		return true
	default:
		return false
	}
}

// Whether two locators name the same managed resource. Only the identity
// fields count: borrowing, workspace storage, and a discovered address say
// how a session reaches the resource, not which resource it is.
func sameResource(left core.TargetLocator, right core.TargetLocator) bool {
	return left.SameResource(right)
}

// Drop candidates another or an unknown instance created, counting them so
// the user learns that `--all-instances` would show more.
func restrictToInstance(scan *core.OrphanScan) {
	before := len(scan.Candidates)
	instance := scan.InstanceID
	scan.Candidates = slices.DeleteFunc(scan.Candidates, func(candidate core.RecoveryCandidate) bool {
		return candidate.InstanceID == nil || *candidate.InstanceID != instance
	})
	scan.HiddenOtherInstances = before - len(scan.Candidates)
}

// adoptionUnread is why a worker cannot be adopted because the scan could not
// read its records, nil when it read them. The ownership marker holds the
// workspace id and the GitHub credential policy, and a bare SSH worker's
// peer.json its workspace, which no flag replaces, so no flag helps either.
func adoptionUnread(candidate *core.RecoveryCandidate) error {
	if candidate.Unread == nil {
		return nil
	}
	switch candidate.Unread.Record {
	case core.RecoveryRecordOwnership:
		return l10n.NewError("cannot read the ownership marker of %s (session %s): %s. Nothing was changed. Run the command again once the marker can be read.",
			recoveryWorkerName(candidate), candidate.SessionID, candidate.Unread.Cause)
	case core.RecoveryRecordWorkspace:
		return l10n.NewError("cannot read the workspace of %s (session %s): %s. Nothing was changed. Run the command again once its peer.json can be read.",
			recoveryWorkerName(candidate), candidate.SessionID, candidate.Unread.Cause)
	}
	panic(fmt.Sprintf("unknown recovery record %q", candidate.Unread.Record))
}

// requestedOrphan reports whether candidate is a worker of sessionID that
// resource names, when the caller gave one.
func requestedOrphan(candidate *core.RecoveryCandidate, sessionID string, resource *string) bool {
	return candidate.SessionID == sessionID && (resource == nil || candidate.Resource() == *resource)
}

// unreadAdoptionRefusal is why an adoption cannot go on when no worker the
// request can mean has a marker that could be read, nil otherwise. It comes
// before chooseOrphan, whose advice (another flag, a resource, another target)
// cannot help such an adoption. When every one of them was created by another
// instance, it also says that the command needs --all-instances.
func unreadAdoptionRefusal(scan *core.OrphanScan, sessionID string, resource *string, allInstances bool) error {
	var unread []core.RecoveryCandidate
	for _, candidate := range scan.Candidates {
		if !requestedOrphan(&candidate, sessionID, resource) {
			continue
		}
		if adoptionUnread(&candidate) == nil {
			return nil
		}
		unread = append(unread, candidate)
	}
	if len(unread) == 0 {
		return nil
	}
	refusal := adoptionUnread(&unread[0])
	foreign := !slices.ContainsFunc(unread, func(candidate core.RecoveryCandidate) bool {
		return candidate.InstanceID == nil || *candidate.InstanceID == scan.InstanceID
	})
	if allInstances || !foreign {
		return refusal
	}
	return l10n.NewError("%s %s", refusal, l10n.Msg("%s was created by instance %q, not this one, so the command also needs --all-instances.",
		recoveryWorkerName(&unread[0]), *unread[0].InstanceID))
}

// Refuse to act on a worker that another instance created, or whose
// instance is unknown, unless the caller widened the scope explicitly.
func requireInstanceAccess(candidate *core.RecoveryCandidate, scanInstance string, allInstances bool) error {
	if allInstances {
		return nil
	}
	switch {
	case candidate.InstanceID != nil && *candidate.InstanceID == scanInstance:
		return nil
	case candidate.InstanceID != nil:
		return core.RefusalPreconditionf("worker %s belongs to instance %q, not this instance %q; pass --all-instances to act on it", candidate.SessionID, *candidate.InstanceID, scanInstance)
	case candidate.Unread != nil && candidate.Unread.Record == core.RecoveryRecordOwnership:
		return core.RefusalPreconditionf("the instance that created worker %s is not known, because its ownership marker could not be read: %s; pass --all-instances to act on it", candidate.SessionID, candidate.Unread.Cause)
	default:
		return core.RefusalPreconditionf("worker %s has no instance stamp (created by an older build); pass --all-instances to act on it", candidate.SessionID)
	}
}

func ensureAdoptableWorker(state *core.RelayOperationalState) error {
	if failed, ok := state.HarnessPreparation.(core.HarnessPreparationFailed); ok {
		return core.RefusalPreconditionf("worker has no runnable harness: preparation failed at %s: %s", failed.Step, failed.Error)
	}
	if state.CheckpointOnly || state.Execution == core.RelayExecutionStateClosing || state.Execution == core.RelayExecutionStateClosed {
		return core.RefusalPreconditionf("worker has no runnable harness (checkpoint-only or closed relay); recover its saved checkpoint or destroy the leftover worker")
	}
	// A preparing worker may acquire its native identity after attachment.
	return nil
}

// adoptedWorkspaceStorage is locator with the workspace storage its Podman
// container has. Closing the session removes the storage its record names, and
// nothing else finds it once the container is gone, so a worker whose storage
// is unknown is refused before a record is saved. Another locator is returned
// as it is: no other engine records a workspace storage.
func adoptedWorkspaceStorage(template core.TargetTemplate, locator core.TargetLocator, sessionID, targetID string, executor core.CommandExecutor) (core.TargetLocator, error) {
	inspect := func() (core.PodmanWorkspaceLocator, error) {
		backend, err := recoveryBackendLocator(template, locator, sessionID)
		if err != nil {
			return nil, err
		}
		target, err := backendTarget(template, nil, containerOverrides{})
		if err != nil {
			return nil, err
		}
		storage, err := targets.InspectPodmanWorkspaceStorage(&backend, sessionID, target.Container, executor)
		var unmanaged *targets.UnmanagedWorkspaceDirectoryError
		if errors.As(err, &unmanaged) {
			return nil, core.RefusalPreconditionf("worker %s keeps its workspace in %s, which the workspace_storage of target %q does not manage, so closing the adopted session would leave it behind; worker continues running; retry recover adopt with --resource %s and a --target whose workspace_storage is a host-helper with root %q",
				sessionID, unmanaged.Path, targetID, core.RecoveryResource(locator), unmanaged.Root)
		}
		if err != nil {
			return nil, l10n.NewError("could not read where worker %s keeps its workspace; worker continues running; retry recover adopt: %s", sessionID, err)
		}
		return core.PodmanWorkspaceLocatorFromTargetsPodmanWorkspaceLocator(storage), nil
	}
	var err error
	switch podman := locator.(type) {
	case core.TargetLocatorLocalPodman:
		podman.WorkspaceStorage, err = inspect()
		locator = podman
	case core.TargetLocatorSshPodman:
		podman.WorkspaceStorage, err = inspect()
		locator = podman
	default:
	}
	return locator, err
}

// The workspace a running container actually holds, nil for a container
// created before per-session workspaces, which has only the shared
// `/workspace`. A probe that does not answer is an error: guessing the legacy
// path would point the recovered harness at the wrong directory.
func adoptedContainerWorkspace(backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) (*string, error) {
	switch backend.Kind {
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorAppleContainer,
		core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshDocker, core.TargetsTargetLocatorSshAppleContainer,
		core.TargetsTargetLocatorSshNitro:
	default:
		return nil, nil
	}
	workspace, err := core.NewContainerWorkspace(sessionID)
	if err != nil {
		return nil, err
	}
	present, err := workerstaging.DirectoryAvailable(backend, workspace, executor)
	if err != nil {
		return nil, l10n.NewError("could not read where worker %s keeps its workspace; worker continues running; retry recover adopt: %s", sessionID, err)
	}
	if !present {
		return nil, nil
	}
	return &workspace, nil
}

// The session record adoption commits before it tries the relay handshake.
func adoptedSessionRecord(sessionID string, targetID string, profileID string, harnessKind core.HarnessKind, bundleID string, workspaceID string, locator core.TargetLocator) core.SessionRecord {
	timestamp := now()
	idPrefix := sessionID
	if len(idPrefix) > 8 {
		idPrefix = idPrefix[:8]
	}
	return core.SessionRecord{
		// The adopting caller probes the running container for this.
		ContainerWorkspace: nil,
		WorkspaceID:        workspaceID,
		ID:                 sessionID,
		Title:              "Recovered " + idPrefix,
		HarnessKind:        harnessKind,
		LastProfile:        profileID,
		BundleID:           bundleID,
		TargetTemplateID:   targetID,
		AdditionalMounts:   []core.AdditionalMount{},
		State:              core.SessionStateDisconnected,
		Target:             locator,
		CreatedAt:          timestamp,
		UpdatedAt:          timestamp,
	}
}

// Whether a tracked session is one an adoption committed and never finished:
// it names this target, carries the locator the scan found, and no harness
// session has ever been observed on it. Such a record is the retry, so
// adoption completes it instead of refusing it as already tracked.
func adoptionUnfinished(record *core.SessionRecord, targetID string) (bool, error) {
	if record.Archived || record.State != core.SessionStateDisconnected || record.NativeSessionID != nil ||
		record.TargetTemplateID != targetID || record.Target == nil {
		return false, nil
	}
	intent, err := store.HasSessionCreateIntent(record.ID)
	if err != nil {
		return false, err
	}
	return !intent, nil
}

// scanTargetWorkers lists the workers that group reaches, reading through its
// first target. The targets of a group share a scan (sharesRecoveryScan), or
// group is the one target the caller named. Each worker is listed under the
// target its marker names when that is in the group, else under the first.
// A sessionID that is not empty keeps only that session's workers, and reads
// only their markers.
func scanTargetWorkers(group []string, templates map[string]core.TargetTemplate, executor core.CommandExecutor, sessionID string) (_ []core.RecoveryCandidate, err error) {
	targetID := group[0]
	template := templates[targetID]
	var candidates []core.RecoveryCandidate
	managedFilter := "label=" + core.ManagedLabel + "=true"
	psArguments := func(engine ...string) []string {
		return append(slices.Clone(engine), "ps", "--all", "--filter", managedFilter, "--format", "json")
	}
	remoteScan := func(ssh *core.SshConnection, remote []string, operation l10n.Text) ([]core.RecoveryCandidate, error) {
		output, err := executeScan(executor, sshSpec(ssh, remote), operation)
		if err != nil {
			return nil, err
		}
		return candidatesFromContainerJSON(targetID, template, output.Stdout)
	}
	switch template := template.(type) {
	case core.TargetTemplateLocalBare:
		// Local bare sessions persist their locator in the controller database.
		// Do not infer an adoptable project from Hel's transient worker directory.
		candidates = nil
	case core.TargetTemplateLocalPodman:
		candidates, err = scanContainerEngine(targetID, template, "podman", psArguments(), executor)
	case core.TargetTemplateLocalDocker:
		candidates, err = scanContainerEngine(targetID, template, "docker", psArguments(), executor)
	case core.TargetTemplateAppleContainer:
		candidates, err = scanContainerEngine(targetID, template, "container", []string{"list", "--all", "--format", "json"}, executor)
	case core.TargetTemplateSshPodman:
		candidates, err = remoteScan(&template.SSH, append([]string{"podman"}, psArguments()...), "scan remote Podman workers")
	case core.TargetTemplateSshDocker:
		candidates, err = remoteScan(&template.SSH, append([]string{"docker"}, psArguments()...), "scan remote Docker workers")
	case core.TargetTemplateSshNitro:
		// The engine lists sandboxes as Podman lists containers: `ps`
		// with a label filter, a JSON array with a `Labels` object.
		remote := core.WithEngineArgv(append([]string{core.MicrovmEngine}, psArguments()...))
		candidates, err = remoteScan(&template.SSH, remote, "scan remote Nitro sandbox workers")
	case core.TargetTemplateSshAppleContainer:
		candidates, err = remoteScan(&template.SSH, []string{"container", "list", "--all", "--format", "json"}, "scan remote Apple container workers")
	case core.TargetTemplateAwsEc2:
		profile := recoveryAWSProfile(template)
		ctx, finish := core.CommandExecutorContext(context.Background(), executor, "EC2 recovery scan")
		defer finish(&err)
		cloud := NewEc2Cloud(&template.Region, &profile, executor).withContext(ctx)
		var instances []types.Instance
		instances, err = cloud.DescribeInstances(&ec2.DescribeInstancesInput{Filters: []types.Filter{
			{Name: aws.String("tag:" + core.ManagedTag), Values: []string{"true"}},
			{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped"}},
		}})
		if err == nil {
			candidates, err = candidatesFromAwsInstances(targetID, template.AddressSource, instances)
		}
	case core.TargetTemplateSshBare:
		if template.SSH.Os.IsWindows() {
			ssh := core.SshTargetFromSshConnection(&template.SSH)
			backend := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh}
			workersRoot := core.JoinForSSH(core.SshHostOsWindows, core.WindowsWorkerDataRoot(), "workers")
			markers, listErr := targets.OperationsFor(backend, workerstaging.ControlWorker{}).
				ListWindowsWorkerOwnershipMarkers(executor, workersRoot)
			if listErr != nil {
				err = listErr
			} else {
				return sshBareCandidates(group, template, []byte(strings.Join(markers, "\n")), executor, sessionID)
			}
		} else {
			var output core.CommandOutput
			output, err = executeScan(executor,
				sshSpec(&template.SSH, []string{"find", ".local/share/hel/workers", "-mindepth", "2", "-maxdepth", "2", "-name", "ownership.json", "-print"}),
				"scan bare SSH worker markers")
			if err == nil {
				return sshBareCandidates(group, template, output.Stdout, executor, sessionID)
			}
		}
	default:
		err = l10n.NewError("unsupported target template %T", template)
	}
	if err != nil {
		return nil, err
	}
	if sessionID != "" {
		candidates = slices.DeleteFunc(candidates, func(candidate core.RecoveryCandidate) bool { return candidate.SessionID != sessionID })
	}
	for index := range candidates {
		marker, marked, unread := readRecoveryOwnership(template, &candidates[index], executor)
		if err := scanStopped(executor); err != nil {
			return nil, err
		}
		applyRecoveryOwnership(&candidates[index], marker, marked, unread, group)
	}
	return candidates, nil
}

// scanStopped is the error for a scan whose executor was stopped, checked after
// each marker read: a read that the stop cut short is the scan's failure, not
// one worker's unread marker.
func scanStopped(executor core.CommandExecutor) error {
	switch {
	case !executor.CancellationRequested():
		return nil
	case executor.CancellationRequestedWithoutDeadline():
		return core.OperationCancelled("recovery scan cancelled")
	default:
		return l10n.NewError("recovery scan timed out: %s", context.DeadlineExceeded)
	}
}

// applyRecoveryOwnership takes a candidate's metadata from its worker's marker,
// when marked says it has one, or records why it could not be read, and lists the candidate under the target the
// marker names when that is in group. The marker comes from the worker's own
// root and names its session, so it is believed whichever target it names: that
// one may have been renamed or removed, and its name may now belong to a target
// elsewhere. The candidate then stays under the first target of group, and
// names the others, any of which may be the right one to adopt it through.
func applyRecoveryOwnership(candidate *core.RecoveryCandidate, marker core.WorkerOwnership, marked bool, unread error, group []string) {
	if unread != nil {
		candidate.Unread = &core.RecoveryUnread{Record: core.RecoveryRecordOwnership, Cause: unread}
	}
	if marked && slices.Contains(group, marker.TargetTemplateID) {
		candidate.TargetTemplateID = marker.TargetTemplateID
	} else {
		candidate.OtherTargets = group[1:]
	}
	if !marked {
		return
	}
	candidate.Ownership = &marker
	// The label is authoritative; the marker only fills in when the
	// resource carries no stamp (bare SSH workers have no labels at all).
	if candidate.InstanceID == nil && marker.InstanceID != nil {
		instance := *marker.InstanceID
		candidate.InstanceID = &instance
	}
}

// sshBareCandidates is the workers a bare SSH host's `ownership.json`
// markers name. A marker path that is not valid is skipped and logged. A
// filterSessionID that is not empty keeps only that session's worker.
//
// The workspace is the one the worker's files record, whatever the target's
// workspace_prefix is now and whichever target the marker names: it is the
// directory this worker uses. Only a worker without a usable record leaves it
// to be derived from the prefix as configured now, which is the machine's and
// so the same for every target of group. When that is refused too,
// the locator's workspace is empty until settleBareWorkspaces reports the
// worker.
func sshBareCandidates(group []string, template core.TargetTemplateSshBare, stdout []byte, executor core.CommandExecutor, filterSessionID string) ([]core.RecoveryCandidate, error) {
	var candidates []core.RecoveryCandidate
	ssh := core.SshTargetFromSshConnection(&template.SSH)
	host := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh}
	for _, line := range bytes.Split(stdout, []byte{'\n'}) {
		if !utf8.Valid(line) {
			slog.Debug("recovery scan skipped a non-UTF-8 worker marker path", "error", "invalid UTF-8")
			continue
		}
		path := strings.TrimSpace(string(line))
		sessionID, ok := recoveryMarkerSessionID(path)
		if !ok {
			slog.Debug("recovery scan skipped a malformed worker marker path", "path", path)
			continue
		}
		if _, err := core.ResourceName(sessionID); err != nil {
			slog.Debug("recovery scan skipped an invalid session id", "session_id", sessionID, "error", err.Error())
			continue
		}
		if filterSessionID != "" && sessionID != filterSessionID {
			continue
		}
		marker, recorded, marked, unread := readRecoveryMarker(&host, core.SshBareWorkerRoot(ssh.Os, sessionID), sessionID, executor)
		if err := scanStopped(executor); err != nil {
			return nil, err
		}
		var workspace string
		var ignored *string
		if recorded.path != nil {
			if core.VerifySessionWorkspaceFor(ssh.Os, *recorded.path, sessionID) == nil {
				workspace = *recorded.path
			} else {
				ignored = recorded.path
			}
		}
		guessed := ""
		if workspace == "" {
			if derived, err := configuredBareWorkspace(template, sessionID); err == nil {
				workspace, guessed = derived, derived
			}
		}
		candidate := core.RecoveryCandidate{
			SessionID:        sessionID,
			TargetTemplateID: group[0],
			Locator: core.TargetLocatorSshBare{
				Host:      template.SSH.Host,
				Workspace: workspace,
				// The scan reads the session id from the worker
				// directory name and `targets::worker_root` falls
				// back to it, so the root still resolves.
				WorkerID: nil,
			},
			IgnoredWorkspace: ignored,
			GuessedWorkspace: guessed,
		}
		if recorded.unread != nil {
			candidate.Unread = &core.RecoveryUnread{Record: core.RecoveryRecordWorkspace, Cause: recorded.unread}
		}
		applyRecoveryOwnership(&candidate, marker, marked, unread, group)
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// configuredBareWorkspace is the workspace a session created on this target
// now would own.
func configuredBareWorkspace(template core.TargetTemplateSshBare, sessionID string) (string, error) {
	backend, err := backendTarget(template, nil, containerOverrides{})
	if err != nil {
		return "", err
	}
	return core.WorkspaceFor(&backend, sessionID)
}

// recoveryMarkerSessionID is the name of the directory a marker path sits in,
// as `Path::new(path).parent().and_then(|parent| parent.file_name())` reads it.
// Windows paths use backslashes as their separator.
func recoveryMarkerSessionID(path string) (string, bool) {
	var components []string
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == "" || part == "." {
			continue
		}
		components = append(components, part)
	}
	if len(components) < 2 {
		return "", false
	}
	name := components[len(components)-2]
	if name == ".." || name == "." {
		return "", false
	}
	return name, true
}

func scanContainerEngine(targetID string, template core.TargetTemplate, engine string, args []string, executor core.CommandExecutor) ([]core.RecoveryCandidate, error) {
	output, err := executeScan(executor,
		core.NewCommandSpec(engine, args).WithPurpose("scan managed container workers"),
		"scan managed container workers")
	if err != nil {
		return nil, err
	}
	return candidatesFromContainerJSON(targetID, template, output.Stdout)
}

// candidatesFromContainerJSON is the managed workers in an engine's listing. A
// listing does not say where a Podman worker keeps its workspace; adoption
// reads that from the container (adoptedWorkspaceStorage).
func candidatesFromContainerJSON(targetID string, template core.TargetTemplate, stdout []byte) ([]core.RecoveryCandidate, error) {
	sessions, err := targets.ManagedSessionsFromContainerJSON(stdout)
	if err != nil {
		return nil, err
	}
	var candidates []core.RecoveryCandidate
	for _, managed := range sessions {
		sessionID := managed.SessionID
		if err := core.ValidateSessionID(sessionID); err != nil {
			slog.Debug("recovery scan skipped an invalid managed session id", "session_id", sessionID, "error", err.Error())
			continue
		}
		var locator core.TargetLocator
		switch template := template.(type) {
		case core.TargetTemplateLocalPodman:
			locator = core.TargetLocatorLocalPodman{ContainerID: managed.Container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		case core.TargetTemplateLocalDocker:
			locator = core.TargetLocatorLocalDocker{ContainerID: managed.Container}
		case core.TargetTemplateAppleContainer:
			locator = core.TargetLocatorAppleContainer{ContainerID: managed.Container}
		case core.TargetTemplateSshPodman:
			locator = core.TargetLocatorSshPodman{Host: template.SSH.Host, ContainerID: managed.Container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		case core.TargetTemplateSshDocker:
			locator = core.TargetLocatorSshDocker{Host: template.SSH.Host, ContainerID: managed.Container}
		case core.TargetTemplateSshAppleContainer:
			locator = core.TargetLocatorSshAppleContainer{Host: template.SSH.Host, ContainerID: managed.Container}
		case core.TargetTemplateSshNitro:
			locator = core.TargetLocatorSshNitro{Host: template.SSH.Host, ContainerID: managed.Container}
		default:
			continue
		}
		candidates = append(candidates, core.RecoveryCandidate{
			SessionID:        sessionID,
			TargetTemplateID: targetID,
			Locator:          locator,
			InstanceID:       managed.Instance,
		})
	}
	return candidates, nil
}

func candidatesFromAwsInstances(targetID string, addressSource core.AwsAddressSource, instances []types.Instance) ([]core.RecoveryCandidate, error) {
	var result []core.RecoveryCandidate
	for _, instance := range instances {
		tag := func(key string) (string, bool) {
			for _, candidate := range instance.Tags {
				if aws.ToString(candidate.Key) == key && candidate.Value != nil {
					return *candidate.Value, true
				}
			}
			return "", false
		}
		if managed, ok := tag(core.ManagedTag); !ok || managed != "true" {
			continue
		}
		sessionID, ok := tag(core.SessionTag)
		if !ok {
			continue
		}
		if _, err := core.ResourceName(sessionID); err != nil {
			return nil, err
		}
		if instance.InstanceId == nil {
			return nil, l10n.NewError("managed EC2 instance omitted InstanceId")
		}
		var address *string
		switch addressSource {
		case core.AwsAddressSourcePublicDNS:
			address = instance.PublicDnsName
		case core.AwsAddressSourcePublicIP:
			address = instance.PublicIpAddress
		case core.AwsAddressSourcePrivateDNS:
			address = instance.PrivateDnsName
		default:
			address = instance.PrivateIpAddress
		}
		if address != nil && *address == "" {
			address = nil
		}
		var createdBy *string
		if value, ok := tag(core.InstanceTag); ok {
			createdBy = &value
		}
		// Empty, not nil, when the instance has no EBS volume: the scan read it.
		disks := []core.RecoveryDisk{}
		for _, mapping := range instance.BlockDeviceMappings {
			if mapping.Ebs == nil {
				continue
			}
			disks = append(disks, core.RecoveryDisk{
				VolumeID: aws.ToString(mapping.Ebs.VolumeId), Device: aws.ToString(mapping.DeviceName),
				DeleteOnTermination: mapping.Ebs.DeleteOnTermination,
			})
		}
		result = append(result, core.RecoveryCandidate{SessionID: sessionID, TargetTemplateID: targetID, Locator: core.TargetLocatorAwsEc2{InstanceID: *instance.InstanceId, Address: address}, InstanceID: createdBy, Disks: disks})
	}
	return result, nil
}

func executeScan(executor core.CommandExecutor, command core.CommandSpec, operation l10n.Text) (core.CommandOutput, error) {
	output, err := executor.Execute(&command)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if output.Status != 0 {
		return core.CommandOutput{}, l10n.NewError("%s failed with status %d: %s", l10n.Msg(operation), output.Status, strings.TrimSpace(strings.ToValidUTF8(string(output.Stderr), "�")))
	}
	return output, nil
}

func sshSpec(ssh *core.SshConnection, remote []string) core.CommandSpec {
	target := core.SshTargetFromSshConnection(ssh)
	return core.SSHCommandOwned(core.SshTrafficClassControl, &target, remote)
}

// readRecoveryOwnership reads a scanned worker's ownership marker. present is
// false when the target answered that the worker has none; err is that it
// could not say.
func readRecoveryOwnership(template core.TargetTemplate, candidate *core.RecoveryCandidate, executor core.CommandExecutor) (marker core.WorkerOwnership, present bool, err error) {
	if ec2, isEC2 := candidate.Locator.(core.TargetLocatorAwsEc2); isEC2 && ec2.Address == nil {
		return core.WorkerOwnership{}, false, l10n.NewError("the instance has no address to reach it at")
	}
	backend, err := recoveryBackendLocator(template, candidate.Locator, candidate.SessionID)
	if err != nil {
		return core.WorkerOwnership{}, false, err
	}
	root, err := core.WorkerRoot(&backend, candidate.SessionID)
	if err != nil {
		return core.WorkerOwnership{}, false, err
	}
	marker, _, present, err = readRecoveryMarker(&backend, root, candidate.SessionID, executor)
	return marker, present, err
}

// readRecoveryMarker reads the ownership marker in a worker's root, and with it
// what the worker's peer metadata records of its workspace. One command reads
// both, since a scan does this for every worker. present is false only when
// the target answered that the root has no marker. A read that did not answer,
// or a marker that cannot be decoded or names another session, is an error:
// neither says the worker has no marker (#3052). A peer.json that is there but
// cannot be read or used never costs the marker; workspace says why, so that a
// bare SSH worker's workspace is not guessed (#3117). backend only has to
// reach the host: a bare SSH worker's workspace is not known yet.
func readRecoveryMarker(backend *core.TargetsTargetLocator, root, sessionID string, executor core.CommandExecutor) (marker core.WorkerOwnership, workspace recordedWorkspace, present bool, err error) {
	var data []byte
	if _, windows := targets.WindowsTargetOf(backend); windows {
		// The helper fails when the marker is missing, so it never answers
		// absent; a scan finds Windows workers by their markers.
		data, err = targets.OperationsFor(backend, workerstaging.ControlWorker{}).
			ReadWindowsWorkerOwnership(executor, root)
		if err != nil {
			return core.WorkerOwnership{}, recordedWorkspace{}, false, err
		}
	} else {
		command := workerstaging.WorkerRecoveryRecordsCommand(backend, root)
		output, err := executor.Execute(&command)
		if err != nil {
			return core.WorkerOwnership{}, recordedWorkspace{}, false, err
		}
		if output.Status != 0 {
			return core.WorkerOwnership{}, recordedWorkspace{}, false, l10n.NewError("the ownership marker read failed with status %d: %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
		answer, records, _ := bytes.Cut(output.Stdout, []byte{'\n'})
		switch {
		case string(answer) == "present":
			data = records
		case string(answer) == "absent" && len(records) == 0:
			return core.WorkerOwnership{}, recordedWorkspace{}, false, nil
		default:
			return core.WorkerOwnership{}, recordedWorkspace{}, false, l10n.NewError("unexpected ownership marker response %s", core.RustDebugString(core.LossyUTF8(output.Stdout)))
		}
	}
	records := json.NewDecoder(bytes.NewReader(data))
	if err := records.Decode(&marker); err != nil {
		return core.WorkerOwnership{}, recordedWorkspace{}, false, l10n.NewError("the ownership marker is not valid: %s", err)
	}
	if marker.Version < 1 || marker.Version > core.WorkerOwnershipVersion || marker.SessionID != sessionID {
		return core.WorkerOwnership{}, recordedWorkspace{}, false, l10n.NewError("the ownership marker names session %q at version %d", marker.SessionID, marker.Version)
	}
	var answer string
	if err := records.Decode(&answer); err == nil {
		if workspace, ok := peerWorkspace(records, answer, sessionID); ok {
			return marker, workspace, true, nil
		}
	}
	return core.WorkerOwnership{}, recordedWorkspace{}, false, l10n.NewError("unexpected ownership marker response %s", core.RustDebugString(core.LossyUTF8(data)))
}

// recordedWorkspace is what a worker's peer metadata records of its
// workspace: path is nil when it records none, and unread is why peer.json is
// there but could not be read or used.
type recordedWorkspace struct {
	path   *string
	unread error
}

// peerWorkspace reads what follows the answer about peer.json in a worker's
// records (see workerstaging.WorkerRecoveryRecordsCommand). ok is false when
// the records are not ones the probe prints.
func peerWorkspace(records *json.Decoder, answer, sessionID string) (workspace recordedWorkspace, ok bool) {
	unreadable := recordedWorkspace{unread: l10n.NewError("the worker's peer.json could not be read")}
	notValid := func(err error) recordedWorkspace {
		return recordedWorkspace{unread: l10n.NewError("the worker's peer.json is not valid: %s", err)}
	}
	switch answer {
	case "absent":
		return recordedWorkspace{}, recordsEnd(records)
	case "unreadable":
		return unreadable, recordsEnd(records)
	case "present":
	default:
		return recordedWorkspace{}, false
	}
	var peer json.RawMessage
	if err := records.Decode(&peer); err != nil {
		return notValid(err), true
	}
	// An empty peer.json, or a cat that failed before it printed anything,
	// leaves only the probe's last answer.
	if last := string(peer); (last == `"ok"` || last == `"unreadable"`) && recordsEnd(records) {
		if last == `"ok"` {
			return notValid(io.ErrUnexpectedEOF), true
		}
		return unreadable, true
	}
	var info core.WorkerPeerInfo
	if err := json.Unmarshal(peer, &info); err != nil {
		return notValid(err), true
	}
	var last string
	err := records.Decode(&last)
	switch {
	case err == nil && last == "unreadable" && recordsEnd(records):
		// cat failed part of the way through.
		return unreadable, true
	case err != nil || last != "ok" || !recordsEnd(records):
		return recordedWorkspace{unread: l10n.NewError("the worker's peer.json has trailing data")}, true
	case info.SessionID != sessionID:
		return recordedWorkspace{unread: l10n.NewError("the worker's peer.json names session %q", info.SessionID)}, true
	}
	return recordedWorkspace{path: info.Workspace}, true
}

// recordsEnd reports whether records holds nothing more.
func recordsEnd(records *json.Decoder) bool {
	return errors.Is(records.Decode(new(json.RawMessage)), io.EOF)
}

// noOrphanError is that a scan did not find the worker, as opposed to finding
// one that the request may not act on.
type noOrphanError struct{ core.Refusal }

func (e noOrphanError) Unwrap() error { return e.Refusal }

// noManagedOrphan says that a scan of one target did not find the worker, with
// the scan's warnings, which can be the reason. A requested worker that the
// scan left out for its workspace also gets its unread records named.
func noManagedOrphan(scan *orphanScan, sessionID, targetID string, resource *string) error {
	message := l10n.Msg("no managed orphan %s was found on target %q", sessionID, targetID)
	if resource != nil {
		message = l10n.Msg("no managed orphan %s with the resource %q was found on target %q", sessionID, *resource, targetID)
	}
	for _, candidate := range scan.unplaced {
		if warning, ok := unreadWarning(&candidate); ok && requestedOrphan(&candidate, sessionID, resource) {
			message = l10n.Msg("%s; %s", message, warning)
		}
	}
	for _, warning := range scan.Warnings {
		message = l10n.Msg("%s; %s", message, warning)
	}
	return noOrphanError{core.RefusalPreconditionMsg(message)}
}

// The backend locator recovery uses to destroy an orphan worker.
//
// This stays separate from `backend_locator` (and from the shared
// `TryFrom<StoredTarget>` conversion) because destroying an orphan has to
// succeed in two cases the shared conversion rejects or cannot answer:
//
//   - The AWS arm substitutes `unavailable.invalid` for a missing address on
//     purpose. AWS cleanup terminates the instance through the EC2 API
//     (`targets/cleanup.rs`), so an instance with no address must still be
//     destroyable, whereas the shared conversion errors on the missing address.
//   - `worker_id: None` for `SshBare` is correct here. The scan takes the
//     session id from the worker directory name and `targets::worker_root`
//     falls back to the session id, so the root resolves. A borrowed target's
//     shared parent workspace is not discoverable from a scan, and recomputing
//     the child's own (nonexistent) path is the safe direction for destroy.
func recoveryBackendLocator(template core.TargetTemplate, locator core.TargetLocator, sessionID string) (core.TargetsTargetLocator, error) {
	switch template := template.(type) {
	case core.TargetTemplateLocalBare:
		if locator, ok := locator.(core.TargetLocatorLocalBare); ok {
			return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: locator.WorkerRoot}, nil
		}
	case core.TargetTemplateLocalPodman:
		if locator, ok := locator.(core.TargetLocatorLocalPodman); ok {
			return core.TargetsTargetLocator{
				Kind:             core.TargetsTargetLocatorLocalPodman,
				ContainerID:      locator.ContainerID,
				WorkspaceStorage: core.TargetsPodmanWorkspaceLocatorFromPodmanWorkspaceLocator(locator.WorkspaceStorage),
			}, nil
		}
	case core.TargetTemplateLocalDocker:
		if locator, ok := locator.(core.TargetLocatorLocalDocker); ok {
			return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: locator.ContainerID}, nil
		}
	case core.TargetTemplateAppleContainer:
		if locator, ok := locator.(core.TargetLocatorAppleContainer); ok {
			return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorAppleContainer, ContainerID: locator.ContainerID}, nil
		}
	case core.TargetTemplateSshAppleContainer:
		if locator, ok := locator.(core.TargetLocatorSshAppleContainer); ok {
			if locator.Host != template.SSH.Host {
				return core.TargetsTargetLocator{}, l10n.NewError("recovery SSH Apple container host does not match target template")
			}
			ssh := core.SshTargetFromSshConnection(&template.SSH)
			return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshAppleContainer, SSH: &ssh, ContainerID: locator.ContainerID}, nil
		}
	case core.TargetTemplateSshNitro:
		if locator, ok := locator.(core.TargetLocatorSshNitro); ok {
			if locator.Host != template.SSH.Host {
				return core.TargetsTargetLocator{}, l10n.NewError("recovery SSH Nitro host does not match target template")
			}
			ssh := core.SshTargetFromSshConnection(&template.SSH)
			return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshNitro, SSH: &ssh, ContainerID: locator.ContainerID}, nil
		}
	case core.TargetTemplateSshPodman:
		if locator, ok := locator.(core.TargetLocatorSshPodman); ok {
			ssh := core.SshTargetFromSshConnection(&template.SSH)
			return core.TargetsTargetLocator{
				Kind:             core.TargetsTargetLocatorSshPodman,
				SSH:              &ssh,
				ContainerID:      locator.ContainerID,
				WorkspaceStorage: core.TargetsPodmanWorkspaceLocatorFromPodmanWorkspaceLocator(locator.WorkspaceStorage),
			}, nil
		}
	case core.TargetTemplateSshDocker:
		if locator, ok := locator.(core.TargetLocatorSshDocker); ok {
			if locator.Host != template.SSH.Host {
				return core.TargetsTargetLocator{}, l10n.NewError("recovery SSH Docker host does not match target template")
			}
			ssh := core.SshTargetFromSshConnection(&template.SSH)
			return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshDocker, SSH: &ssh, ContainerID: locator.ContainerID}, nil
		}
	case core.TargetTemplateSshBare:
		if locator, ok := locator.(core.TargetLocatorSshBare); ok {
			ssh := core.SshTargetFromSshConnection(&template.SSH)
			return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh, Workspace: locator.Workspace, WorkerID: nil}, nil
		}
	case core.TargetTemplateAwsEc2:
		if locator, ok := locator.(core.TargetLocatorAwsEc2); ok {
			address := "unavailable.invalid"
			if locator.Address != nil {
				address = *locator.Address
			}
			return core.TargetsTargetLocator{
				Kind:       core.TargetsTargetLocatorAwsEc2,
				Profile:    recoveryAWSProfile(template),
				Region:     template.Region,
				InstanceID: locator.InstanceID,
				SSH: &core.SshTarget{
					Destination: fmt.Sprintf("%s@%s", template.SSHUser, address),
					SSHArgs:     core.SSHArgsWithIdentity(template.SSHArgs, template.IdentityFile),
				},
				Workspace: ".local/share/hel/workspaces/" + sessionID,
			}, nil
		}
	}
	return core.TargetsTargetLocator{}, l10n.NewError("recovery target locator does not match target template")
}
