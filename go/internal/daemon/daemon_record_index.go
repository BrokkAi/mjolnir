// Port of mj-daemon/src/daemon/record_index.rs.

// Membership derived once at bootstrap, then only from committed differences.

package daemon

import (
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type members = core.SnapshotMap[string, struct{}]

type groups = core.SnapshotMap[string, members]

// activeRecords captures the index and records together while the owner is held.
func (r *runtimeStateOwner) activeRecords() iter.Seq[*core.SessionRecord] {
	snapshot := indexedRecords{state: r.controller().State, indexes: r.indexes}
	return snapshot.records(snapshot.indexes.active)
}

type indexedRecords struct {
	state     core.StateState
	indexes   recordIndexes
	committed *store.CommittedState
}

func (s indexedRecords) records(selected members) iter.Seq[*core.SessionRecord] {
	return func(yield func(*core.SessionRecord) bool) {
		for id := range selected.Keys() {
			if !yield(s.state.Sessions.Index(id)) {
				return
			}
		}
	}
}

// indexedState captures the records and indexes from one owner view.
func (r *RuntimeState) indexedState() (indexedRecords, error) {
	return withOwner2(r, func(owner *runtimeStateOwner) (indexedRecords, error) {
		if err := owner.ensureAvailable(); err != nil {
			return indexedRecords{}, err
		}
		return indexedRecords{state: owner.controller().State, indexes: owner.indexes, committed: owner.committed()}, nil
	})
}

// Rust derives: Clone, Default
type recordIndexes struct {
	pollable        members
	active          members
	running         members
	closing         members
	startupCleanup  members
	retainedCleanup members
	workspaces      groups
	profiles        groups
	targets         groups
	bundles         groups
	children        groups
	reportParents   groups
}

// Rust: `RecordIndexes::bootstrap`.
func recordIndexesBootstrap(state *core.StateState) recordIndexes {
	var indexes recordIndexes
	for id, record := range state.Sessions.All() {
		indexes.recordChanged(id, nil, record)
	}
	for id, relation := range state.Subagents.All() {
		parent, ok := reportParent(state, id)
		changeGroup(&indexes.reportParents, id, nil, optionalString(parent, ok))
		changeGroup(&indexes.children, id, nil, &relation.ParentSessionID)
	}
	return indexes
}

// optionalString is `Option<&str>` for a value and whether there is one.
func optionalString(value string, ok bool) *string {
	if !ok {
		return nil
	}
	return &value
}

func (r *recordIndexes) apply(before *core.StateState, after *core.StateState) {
	for id, record := range before.Sessions.Changes(after.Sessions, deepEqualValues[core.SessionRecord]) {
		r.recordChanged(id, before.Sessions.GetShared(id), record)
		beforeParent, beforeOK := reportParent(before, id)
		afterParent, afterOK := reportParent(after, id)
		changeGroup(&r.reportParents, id, optionalString(beforeParent, beforeOK), optionalString(afterParent, afterOK))
	}
	for id, relation := range before.Subagents.Changes(after.Subagents, deepEqualValues[core.SubagentMetadata]) {
		beforeParent, beforeOK := reportParent(before, id)
		afterParent, afterOK := reportParent(after, id)
		changeGroup(&r.reportParents, id, optionalString(beforeParent, beforeOK), optionalString(afterParent, afterOK))
		var previousRelation, currentRelation *string
		if previous := before.Subagents.GetShared(id); previous != nil {
			previousRelation = &previous.ParentSessionID
		}
		if relation != nil {
			currentRelation = &relation.ParentSessionID
		}
		changeGroup(&r.children, id, previousRelation, currentRelation)
	}
	for id := range before.CloseKinds.Changes(after.CloseKinds, deepEqualValues[core.CloseKind]) {
		beforeParent, beforeOK := reportParent(before, id)
		afterParent, afterOK := reportParent(after, id)
		changeGroup(&r.reportParents, id, optionalString(beforeParent, beforeOK), optionalString(afterParent, afterOK))
	}
}

func (r *recordIndexes) recordChanged(id string, before *core.SessionRecord, after *core.SessionRecord) {
	changeMember(
		&r.pollable,
		id,
		before != nil && sessionruntime.SessionTargetIsPollable(before),
		after != nil && sessionruntime.SessionTargetIsPollable(after),
	)
	changeMember(&r.active, id, before != nil && before.State.IsActive(), after != nil && after.State.IsActive())
	changeMember(&r.startupCleanup, id, before != nil && before.State == core.SessionStateStartupCleanup, after != nil && after.State == core.SessionStateStartupCleanup)
	changeMember(&r.retainedCleanup, id, before != nil && before.State == core.SessionStateStopped && before.Target != nil, after != nil && after.State == core.SessionStateStopped && after.Target != nil)
	changeMember(
		&r.running,
		id,
		before != nil && before.State == core.SessionStateRunning,
		after != nil && after.State == core.SessionStateRunning,
	)
	changeMember(
		&r.closing,
		id,
		before != nil && (before.State == core.SessionStateClosing || before.State == core.SessionStateDestroying),
		after != nil && (after.State == core.SessionStateClosing || after.State == core.SessionStateDestroying),
	)
	changeGroup(&r.workspaces, id, optionalField(before, func(record *core.SessionRecord) string { return record.WorkspaceID }),
		optionalField(after, func(record *core.SessionRecord) string { return record.WorkspaceID }))
	changeGroup(&r.profiles, id, optionalField(before, func(record *core.SessionRecord) string { return record.LastProfile }),
		optionalField(after, func(record *core.SessionRecord) string { return record.LastProfile }))
	changeGroup(&r.targets, id, optionalField(before, func(record *core.SessionRecord) string { return record.TargetTemplateID }),
		optionalField(after, func(record *core.SessionRecord) string { return record.TargetTemplateID }))
	changeGroup(&r.bundles, id, optionalField(before, func(record *core.SessionRecord) string { return record.BundleID }),
		optionalField(after, func(record *core.SessionRecord) string { return record.BundleID }))
}

// optionalField is `record.map(|record| record.field.as_str())`.
func optionalField(record *core.SessionRecord, field func(*core.SessionRecord) string) *string {
	if record == nil {
		return nil
	}
	value := field(record)
	return &value
}

// Parent reconciliation cannot produce another report for a cleanly closed
// child. Keep failed resumes and transparently auto-suspended children
// eligible, and restore membership on resume.
func reportParent(state *core.StateState, id string) (string, bool) {
	record := state.Sessions.GetShared(id)
	if record == nil {
		return "", false
	}
	relation := state.Subagents.GetShared(id)
	if relation == nil {
		return "", false
	}
	if record.IsCleanlyStopped() {
		var closeKind *core.CloseKind
		if kind, ok := state.CloseKinds.Get(id); ok {
			closeKind = &kind
		}
		if !core.IsAutoSuspendedChild(record, closeKind, relation.AutoSuspended) {
			return "", false
		}
	}
	return relation.ParentSessionID, true
}

func changeMember(members *members, id string, before bool, after bool) {
	if before == after {
		return
	}
	if after {
		members.Insert(id, struct{}{})
	} else {
		members.Remove(id)
	}
}

func changeGroup(groups *groups, id string, before *string, after *string) {
	if (before == nil) == (after == nil) && (before == nil || *before == *after) {
		return
	}
	if before != nil {
		if members := groups.GetMut(*before); members != nil {
			members.Remove(id)
			if members.IsEmpty() {
				groups.Remove(*before)
			}
		}
	}
	if after != nil {
		groups.Entry(*after).OrInsertWith(core.NewSnapshotMap[string, struct{}]).Insert(id, struct{}{})
	}
}
