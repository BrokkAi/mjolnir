// Port of the `#[cfg(test)]` items of mj-server/src/server/viewer_types.rs.

package server

import "github.com/BrokkAi/mjolnir/go/internal/core"

// Rust's `ViewerSnapshot::from_config_state` has a `#[cfg(test)]` block that
// makes each fixture row live, transitioning or suspendable as its record
// says. The Go projection calls this hook, which only this package's tests set.
func init() {
	viewerSnapshotFixtureAdjust = func(snapshot *ViewerSnapshot, state *core.StateState) {
		for id, record := range state.Sessions.All() {
			session := snapshot.Sessions.Rows.GetMut(id)
			if session == nil {
				panic("fixture row")
			}
			session.Verdict.LiveDashboard = record.State.IsActive()
			session.Verdict.Transition = nil
			if kind, ok := record.State.TransitionKind(); ok {
				session.Verdict.Transition = &kind
			}
			session.Transitioning = session.Verdict.Transition != nil
			session.Capabilities.Suspend = session.Lifecycle.IsDashboardVisible()
			session.Capabilities.Resume = !session.Lifecycle.IsDashboardVisible() && session.HasResumeSource()
		}
	}
}
