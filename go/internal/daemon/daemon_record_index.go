// Port of mj-daemon/src/daemon/record_index.rs.

// Membership derived once at bootstrap, then only from committed differences.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type members = core.SnapshotMap[string, struct{}]

type groups = core.SnapshotMap[string, members]

// Rust derives: Clone, Default
type recordIndexes struct {
	pollable      members
	active        members
	running       members
	workspaces    groups
	profiles      groups
	targets       groups
	bundles       groups
	children      groups
	reportParents groups
}

// Rust: `RecordIndexes::bootstrap`.
func recordIndexesBootstrap(state *core.StateState) recordIndexes {
	panic("unported: mj-daemon/src/daemon/record_index.rs RecordIndexes::bootstrap")
}

func (r *recordIndexes) apply(before *core.StateState, after *core.StateState) {
	panic("unported: mj-daemon/src/daemon/record_index.rs RecordIndexes::apply")
}

func (r *recordIndexes) recordChanged(id string, before *core.SessionRecord, after *core.SessionRecord) {
	panic("unported: mj-daemon/src/daemon/record_index.rs RecordIndexes::record_changed")
}

// Parent reconciliation cannot produce another report for a cleanly closed
// child. Keep failed resumes eligible and restore membership on resume.
func reportParent(state *core.StateState, id string) (string, bool) {
	panic("unported: mj-daemon/src/daemon/record_index.rs report_parent")
}

func changeMember(members *members, id string, before bool, after bool) {
	panic("unported: mj-daemon/src/daemon/record_index.rs change_member")
}

func changeGroup(groups *groups, id string, before *string, after *string) {
	panic("unported: mj-daemon/src/daemon/record_index.rs change_group")
}
