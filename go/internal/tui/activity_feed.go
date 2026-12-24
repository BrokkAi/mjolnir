package tui

import "github.com/BrokkAi/mjolnir/go/internal/core"

func (d *DashboardState) priorityIncarnation() string {
	if d.activity.decisions != nil && d.activity.decisions.Incarnation != "" {
		return d.activity.decisions.Incarnation
	}
	if d.activity.activity != nil && d.activity.activity.Incarnation != "" {
		return d.activity.activity.Incarnation
	}
	return ""
}

// SetPriority installs the daemon's immutable Priority projections and returns
// whether Activity's incarnation or sequence space reset.
func (d *DashboardState) SetPriority(decisions *core.PriorityNotifications, activity *core.PriorityActivity) bool {
	q := &d.activity
	activityReset := q.activity != nil && (activity == nil || activity.Incarnation != q.activity.Incarnation || activity.HighWaterSeq < q.activity.HighWaterSeq)
	oldInc := d.priorityIncarnation()
	newInc := ""
	if decisions != nil && decisions.Incarnation != "" {
		newInc = decisions.Incarnation
	} else if activity != nil && activity.Incarnation != "" {
		newInc = activity.Incarnation
	}
	incarnationReset := activityReset || (oldInc != "" && newInc != oldInc) || (decisions == nil && activity == nil)
	if activityReset {
		q.optimistic, q.drawn = 0, 0
	}
	q.decisions = decisions
	q.activity = activity
	if incarnationReset {
		d.notifications.skipped = nil
		clear(d.notifications.priorityActionFlights)
		clear(d.notifications.priorityActionErrors)
	}
	d.reconcilePriorityActionFlights()
	d.pruneNotificationReplies()
	var decisionItems, activityItems []core.PriorityItem
	if decisions != nil {
		decisionItems = decisions.Items
	}
	if activity != nil {
		activityItems = activity.Items
	}
	d.notifications.priority.tabs[PriorityTabNotifications].keepLayouts(decisionItems)
	d.notifications.priority.tabs[PriorityTabActivity].keepLayouts(activityItems)
	return activityReset
}

func (d *DashboardState) ActivityIncarnation() string {
	if d.activity.activity == nil {
		return ""
	}
	return d.activity.activity.Incarnation
}

func (d *DashboardState) TakeDrawnActivity() uint64 {
	q := &d.activity
	through := q.drawn
	q.drawn = 0
	if q.activity == nil || through <= max(q.activity.ReadThroughSeq, q.optimistic) {
		return 0
	}
	if q.activity.HighWaterSeq > 0 && through > q.activity.HighWaterSeq {
		through = q.activity.HighWaterSeq
	}
	return through
}

func (d *DashboardState) SetActivityReadPending(through uint64) {
	d.activity.optimistic = through
}
