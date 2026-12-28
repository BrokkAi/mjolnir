// Port of mj-worker/src/worker_runtime/util_mcp/cron.rs.

package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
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

// utilMCPJob is one session-scoped cron job; task stops its timer.
type utilMCPJob struct {
	ID           string
	Cron         string
	Prompt       string
	Recurring    bool
	NextFireAtMs int64
	ExpiresAtMs  *int64
	task         context.CancelFunc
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

func (j *utilMCPJob) wakeText() string {
	return fmt.Sprintf("[mj-util cron %s (%s)]\n%s", j.ID, j.Cron, j.Prompt)
}

func (j *utilMCPJob) view() any {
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

// utilMCPSortedJobs is the jobs in id order (Rust's BTreeMap values).
func utilMCPSortedJobs(jobs map[string]*utilMCPJob) []*utilMCPJob {
	ids := make([]string, 0, len(jobs))
	for id := range jobs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	sorted := make([]*utilMCPJob, 0, len(ids))
	for _, id := range ids {
		sorted = append(sorted, jobs[id])
	}
	return sorted
}

// utilMCPCronArm starts the timer of job id and returns what stops it.
func utilMCPCronArm(s *utilMCPService, id string) (context.CancelFunc, error) {
	release, err := s.admitScheduledWake()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	go func() {
		defer release()
		defer cancel()
		delivery := scheduledWakeRetry{interval: 5 * time.Second}
		for {
			s.jobsMu.Lock()
			job, ok := s.jobs[id]
			var until int64
			if ok {
				until = job.NextFireAtMs
				if job.ExpiresAtMs != nil {
					until = min(*job.ExpiresAtMs, job.NextFireAtMs)
				}
			}
			s.jobsMu.Unlock()
			if !ok {
				return
			}
			timer := time.NewTimer(time.Duration(max(until-time.Now().UnixMilli(), 0)) * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			now := time.Now().UnixMilli()
			if now < until {
				continue
			}
			stop, retry := func() (bool, bool) {
				s.jobsMu.Lock()
				defer s.jobsMu.Unlock()
				job, ok := s.jobs[id]
				if !ok {
					return true, false
				}
				expired := job.ExpiresAtMs != nil && now >= *job.ExpiresAtMs
				if !expired && !delivery.deliver(s, fmt.Sprintf("claude-cron-%s-%d", job.ID, job.NextFireAtMs),
					job.wakeText()) {
					return false, true
				}
				if !expired && job.Recurring {
					if schedule, err := utilMCPCronParse(job.Cron); err == nil {
						if next, err := utilMCPCronNext(schedule, time.Now()); err == nil {
							job.NextFireAtMs = next.UnixMilli()
							return false, false
						}
					}
				}
				delete(s.jobs, id)
				return true, false
			}()
			if stop {
				return
			}
			if retry {
				backoff := time.NewTimer(delivery.interval)
				select {
				case <-ctx.Done():
					backoff.Stop()
					return
				case <-backoff.C:
				}
			}
		}
	}()
	return cancel, nil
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
	next, err := utilMCPCronNext(schedule, time.Now())
	if err != nil {
		return nil, err
	}
	id := utilMCPID()
	job := &utilMCPJob{
		ID: id, Cron: cron, Prompt: prompt, Recurring: recurring,
		NextFireAtMs: next.UnixMilli(),
	}
	if err := validateUtilityWake(job.wakeText()); err != nil {
		return nil, fmt.Errorf("shorten the cron expression or prompt: %w", err)
	}
	// The map lock publishes the job and its task together before the task
	// can read it.
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if recurring {
		at := time.Now().UnixMilli() + 7*86_400_000
		job.ExpiresAtMs = &at
	}
	task, err := utilMCPCronArm(s, id)
	if err != nil {
		return nil, err
	}
	job.task = task
	s.jobs[id] = job
	return job.view(), nil
}

func utilMCPCronList(s *utilMCPService) any {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	views := []any{}
	for _, job := range utilMCPSortedJobs(s.jobs) {
		views = append(views, job.view())
	}
	return jsonvalue.Object{{Key: "jobs", Value: views}}
}

func utilMCPCronDelete(s *utilMCPService, id string) (any, error) {
	s.jobsMu.Lock()
	job, ok := s.jobs[id]
	delete(s.jobs, id)
	s.jobsMu.Unlock()
	if !ok {
		return nil, errors.New("unknown cron job")
	}
	job.task()
	return jsonvalue.Object{{Key: "id", Value: id}, {Key: "deleted", Value: true}}, nil
}
