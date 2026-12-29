// Port of mj-worker/src/worker_runtime/util_mcp/cron.rs.

package worker

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// utilMCPCronParse checks a strict five-field local-time cron expression
// (croner with seconds and years disallowed).
func utilMCPCronParse(expression string) (*cronPattern, error) {
	if len(strings.Fields(expression)) != 5 {
		return nil, errors.New("cron requires five fields")
	}
	return cronParse(expression)
}

// utilMCPCronNext is croner's `find_next_occurrence(&Local::now(), false)`
// with now = after.
func utilMCPCronNext(schedule *cronPattern, after time.Time) (time.Time, error) {
	return schedule.findNextOccurrence(after, false, time.Local)
}

// utilMCPFormatLocalRFC3339 is chrono's `DateTime<Local>::to_rfc3339`.
func utilMCPFormatLocalRFC3339(t time.Time) string {
	t = t.In(time.Local)
	nanos := t.Nanosecond()
	layout := "2006-01-02T15:04:05"
	switch {
	case nanos == 0:
	case nanos%1_000_000 == 0:
		layout += ".000"
	case nanos%1_000 == 0:
		layout += ".000000"
	default:
		layout += ".000000000"
	}
	return t.Format(layout + "-07:00")
}

func cronWakeText(j core.ScheduledWake) string {
	return fmt.Sprintf("[mj-util cron %s (%s)]\n%s", j.ID, j.Cron, j.Prompt)
}

func cronView(j core.ScheduledWake) any {
	var expires any
	if j.ExpiresAtMs != nil {
		expires = *j.ExpiresAtMs
	}
	return jsonvalue.Object{
		{Key: "id", Value: j.ID},
		{Key: "cron", Value: j.Cron},
		{Key: "prompt", Value: j.Prompt},
		{Key: "recurring", Value: j.Recurring},
		{Key: "next_fire_at_ms", Value: j.NextFireAtMs},
		{Key: "expires_at_ms", Value: expires},
		{Key: "next_fire_at_local", Value: utilMCPFormatLocalRFC3339(time.UnixMilli(j.NextFireAtMs))},
	}
}

func utilMCPCronCreate(s *utilMCPService, arguments any) (any, error) {
	cron, err := utilMCPRequired(arguments, "cron")
	if err != nil {
		return nil, err
	}
	prompt, err := utilMCPRequired(arguments, "prompt")
	if err != nil {
		return nil, err
	}
	schedule, err := utilMCPCronParse(cron)
	if err != nil {
		return nil, err
	}
	recurring, ok := utilMCPBool(arguments, "recurring")
	if !ok {
		recurring = true
	}
	now := time.Now()
	next, err := utilMCPCronNext(schedule, now)
	if err != nil {
		return nil, err
	}
	id, err := core.NewCommandID("cron")
	if err != nil {
		return nil, err
	}
	job := core.ScheduledWake{
		ID: id, Cron: cron, Prompt: prompt, Recurring: recurring,
		NextFireAtMs: next.UnixMilli(),
	}
	if err := validateUtilityWake(cronWakeText(job)); err != nil {
		return nil, fmt.Errorf("shorten the cron expression or prompt: %w", err)
	}
	if recurring {
		at := now.Add(7 * 24 * time.Hour).UnixMilli()
		job.ExpiresAtMs = &at
		if job.ExpiredAt(job.NextFireAtMs) {
			return nil, errors.New("recurring cron jobs expire after 7 days and the first match must be earlier. Use recurring=false for a one-shot wake or choose an earlier schedule")
		}
	}
	if _, err := s.changeSchedule(id, &job); err != nil {
		return nil, err
	}
	return cronView(job), nil
}

func utilMCPCronList(s *utilMCPService) any {
	jobs := RelayReadValue(s.relay, func(r *DurableRelay) []core.ScheduledWake { return slices.Clone(r.snapshot.ScheduledWakes) })
	slices.SortFunc(jobs, func(a, b core.ScheduledWake) int { return cmp.Compare(a.ID, b.ID) })
	views := []any{}
	for _, job := range jobs {
		if job.Cron != "" {
			views = append(views, cronView(job))
		}
	}
	return jsonvalue.Object{{Key: "jobs", Value: views}}
}

func utilMCPCronDelete(s *utilMCPService, id string) (any, error) {
	if _, err := s.changeSchedule(id, nil); err != nil {
		return nil, err
	}
	return jsonvalue.Object{{Key: "id", Value: id}, {Key: "deleted", Value: true}}, nil
}

// An empty id selects only the replaceable dynamic wake. The relay writer
// orders changes with timer delivery and freezes both at a checkpoint cut.
func (s *utilMCPService) changeSchedule(id string, replacement *core.ScheduledWake) (int64, error) {
	cancelled, err := RelayWriteResult(s.relay, func(r *DurableRelay) (int64, error) {
		if s.ctx.Err() != nil {
			return 0, errors.New("service is shutting down")
		}
		if r.workerReserved() {
			return 0, errors.New("the session is being checkpointed or its worker replaced; schedule this again in a moment")
		}
		index := slices.IndexFunc(r.snapshot.ScheduledWakes, func(job core.ScheduledWake) bool {
			if id == "" {
				return job.Cron == ""
			}
			return job.Cron != "" && job.ID == id
		})
		if index < 0 && replacement == nil {
			if id != "" {
				return 0, errors.New("unknown cron job")
			}
			return 0, nil
		}
		next := relayStagedSnapshot(&r.snapshot)
		var cancelled int64
		if index >= 0 {
			next.ScheduledWakes = slices.Delete(next.ScheduledWakes, index, index+1)
			cancelled = 1
		}
		if replacement != nil {
			next.ScheduledWakes = append(next.ScheduledWakes, *replacement)
			if err := core.EnsureSerializedBudget(next.OperationalState(), core.RelayStateByteBudget, "relay operational state"); err != nil {
				return 0, err
			}
		}
		return cancelled, r.commitSnapshot(next)
	})
	if err == nil {
		select {
		case s.scheduleChanged <- struct{}{}:
		default:
		}
	}
	return cancelled, err
}

func (s *utilMCPService) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// A zero deadline waits for the first schedule. Stop the timer even when
// the service shuts down or an edit moves the deadline.
func (s *utilMCPService) waitForSchedule(deadline time.Time) bool {
	var due <-chan time.Time
	if !deadline.IsZero() {
		if s.waitTimer != nil {
			var stop func()
			due, stop = s.waitTimer(deadline)
			defer stop()
		} else {
			timer := time.NewTimer(time.Until(deadline))
			defer timer.Stop()
			due = timer.C
		}
	}
	select {
	case <-s.ctx.Done():
		return false
	case <-s.scheduleChanged:
		return false
	case <-due:
		return true
	}
}

// One timer covers every job, including those already present on reopen.
// A change only asks us to read the owner again. Even if a stale timer wins
// the select, delivery checks the occurrence under the same writer as delete.
func (s *utilMCPService) runScheduledWakes() {
	retries := map[string]*scheduledWakeRetry{}
	for s.ctx.Err() == nil {
		jobs, err := RelayTryReadValue(s.relay, func(r *DurableRelay) []core.ScheduledWake { return slices.Clone(r.snapshot.ScheduledWakes) })
		if err != nil {
			return
		}
		// Carry failures forward only for jobs still in the relay.
		previous := retries
		retries = make(map[string]*scheduledWakeRetry, len(previous))
		dueAt := func(job core.ScheduledWake) time.Time {
			at := time.UnixMilli(job.NextFireAtMs)
			if retry := retries[job.ID]; retry != nil && retry.retryAt.After(at) {
				return retry.retryAt
			}
			return at
		}
		var next time.Time
		for _, job := range jobs {
			if retry := previous[job.ID]; retry != nil {
				retries[job.ID] = retry
			}
			at := dueAt(job)
			if next.IsZero() || at.Before(next) {
				next = at
			}
		}
		if !s.waitForSchedule(next) {
			continue
		}
		for _, job := range jobs {
			if s.ctx.Err() != nil {
				return
			}
			if dueAt(job).After(s.currentTime()) {
				continue
			}
			sent, err := RelayWriteResult(s.relay, func(r *DurableRelay) (bool, error) {
				return r.fireScheduledWake(job, s.currentTime())
			})
			retry := retries[job.ID]
			if retry == nil {
				retry = &scheduledWakeRetry{}
			}
			now := s.currentTime()
			if retry.result(job.ID, err, now) {
				delete(retries, job.ID)
			} else {
				retry.retryAt = now.Add(scheduledWakeRetryInterval)
				retries[job.ID] = retry
			}
			if sent {
				_ = s.dispatch.trySend()
			}
		}
	}
}

func (r *DurableRelay) fireScheduledWake(job core.ScheduledWake, now time.Time) (bool, error) {
	i := slices.IndexFunc(r.snapshot.ScheduledWakes, func(current core.ScheduledWake) bool {
		return current.ID == job.ID && current.NextFireAtMs == job.NextFireAtMs
	})
	if i < 0 {
		return false, nil
	}
	job = r.snapshot.ScheduledWakes[i]
	if now.UnixMilli() < job.NextFireAtMs {
		return false, nil
	}
	if r.workerReserved() {
		return false, &mailboxEventRefusal{key: job.ID, refusal: relayProtocolRefusal(core.RelayErrorCodeInvalidState, "worker reserved", true)}
	}
	if job.ExpiredAt(now.UnixMilli()) {
		next := relayStagedSnapshot(&r.snapshot)
		next.ScheduledWakes = slices.Delete(next.ScheduledWakes, i, i+1)
		return false, r.commitSnapshot(next)
	}
	key := job.DeliveryKey()
	var text string
	if job.Cron == "" {
		text = scheduledWakeText(job.Reason, job.Prompt)
	} else {
		text = cronWakeText(job)
	}
	// Coalesce missed ticks into one wake and start the next search at now.
	var next time.Time
	// The recurrence is lost only once the retirement is durable. A refused
	// delivery or a failed commit leaves the job due and this runs again, so
	// the failure is logged after the commit, not at each attempt.
	var nextErr error
	if job.Recurring {
		schedule, err := utilMCPCronParse(job.Cron)
		if err == nil {
			next, err = utilMCPCronNext(schedule, now)
		}
		nextErr = err
		if !next.IsZero() && job.ExpiredAt(next.UnixMilli()) {
			next = time.Time{}
		}
	}
	staged := false
	advance := func(snapshot *core.RelaySnapshot) {
		staged = true
		if next.IsZero() {
			snapshot.ScheduledWakes = slices.Delete(snapshot.ScheduledWakes, i, i+1)
		} else {
			snapshot.ScheduledWakes[i].NextFireAtMs = next.UnixMilli()
		}
	}
	logRetired := func() {
		if nextErr != nil {
			slog.Error("cron has no next occurrence; retiring after this wake", "id", job.ID, "error", nextErr)
		}
	}
	err := r.deliverAgentMailboxEvent(core.UtilMCPServer, key, text, true, advance)
	if err == nil && !staged {
		// The mailbox already owns this key. Duplicate acceptance skips the
		// command batch, so consume the due occurrence without sending again.
		snapshot := relayStagedSnapshot(&r.snapshot)
		advance(&snapshot)
		err = r.commitSnapshot(snapshot)
		if err == nil {
			logRetired()
		}
		return false, err
	}
	if err == nil {
		logRetired()
	}
	return err == nil, err
}
