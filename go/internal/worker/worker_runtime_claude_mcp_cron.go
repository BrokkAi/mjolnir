// Port of mj-worker/src/worker_runtime/claude_mcp/cron.rs.

//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/adhocore/gronx"
)

// claudeMCPCronParse checks a strict five-field local-time cron expression
// (croner with seconds and years disallowed).
func claudeMCPCronParse(expression string) error {
	if len(strings.Fields(expression)) != 5 {
		return errors.New("cron requires five fields")
	}
	if !gronx.New().IsValid(expression) {
		return fmt.Errorf("invalid cron pattern: %s", expression)
	}
	return nil
}

// claudeMCPCronNext is croner's `find_next_occurrence(&Local::now(), false)`:
// the first matching local minute strictly after now.
func claudeMCPCronNext(expression string, after time.Time) (time.Time, error) {
	if err := claudeMCPCronParse(expression); err != nil {
		return time.Time{}, err
	}
	return gronx.NextTickAfter(expression, after.In(time.Local), false)
}

// claudeMCPJob is one session-scoped cron job; task stops its timer.
type claudeMCPJob struct {
	ID           string
	Cron         string
	Prompt       string
	Recurring    bool
	NextFireAtMs int64
	ExpiresAtMs  *int64
	task         context.CancelFunc
}

// claudeMCPFormatLocalRFC3339 is chrono's `DateTime<Local>::to_rfc3339`.
func claudeMCPFormatLocalRFC3339(t time.Time) string {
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

func (j *claudeMCPJob) view() any {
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
		{Key: "next_fire_at_local", Value: claudeMCPFormatLocalRFC3339(time.UnixMilli(j.NextFireAtMs))},
	}
}

// claudeMCPSortedJobs is the jobs in id order (Rust's BTreeMap values).
func claudeMCPSortedJobs(jobs map[string]*claudeMCPJob) []*claudeMCPJob {
	ids := make([]string, 0, len(jobs))
	for id := range jobs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	sorted := make([]*claudeMCPJob, 0, len(ids))
	for _, id := range ids {
		sorted = append(sorted, jobs[id])
	}
	return sorted
}

// claudeMCPCronArm starts the timer of job id and returns what stops it.
func claudeMCPCronArm(s *claudeMCPService, id string) context.CancelFunc {
	ctx, cancel := context.WithCancel(s.ctx)
	go func() {
		defer cancel()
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
				if !expired && !s.deliverWakeWithKey(fmt.Sprintf("claude-cron-%s-%d", job.ID, job.NextFireAtMs),
					fmt.Sprintf("[mj-claude cron %s (%s)]\n%s", job.ID, job.Cron, job.Prompt)) {
					return false, true
				}
				if !expired && job.Recurring {
					if next, err := claudeMCPCronNext(job.Cron, time.Now()); err == nil {
						job.NextFireAtMs = next.UnixMilli()
						return false, false
					}
				}
				delete(s.jobs, id)
				return true, false
			}()
			if stop {
				return
			}
			if retry {
				backoff := time.NewTimer(5 * time.Second)
				select {
				case <-ctx.Done():
					backoff.Stop()
					return
				case <-backoff.C:
				}
			}
		}
	}()
	return cancel
}

func claudeMCPCronCreate(s *claudeMCPService, arguments any) (any, error) {
	cron, err := claudeMCPRequired(arguments, "cron")
	if err != nil {
		return nil, err
	}
	prompt, err := claudeMCPRequired(arguments, "prompt")
	if err != nil {
		return nil, err
	}
	if err := claudeMCPCronParse(cron); err != nil {
		return nil, err
	}
	recurring, ok := claudeMCPBool(arguments, "recurring")
	if !ok {
		recurring = true
	}
	next, err := claudeMCPCronNext(cron, time.Now())
	if err != nil {
		return nil, err
	}
	id := claudeMCPID()
	// The map lock publishes the job and its task together before the task
	// can read it.
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	var expires *int64
	if recurring {
		at := time.Now().UnixMilli() + 7*86_400_000
		expires = &at
	}
	job := &claudeMCPJob{
		ID: id, Cron: cron, Prompt: prompt, Recurring: recurring,
		NextFireAtMs: next.UnixMilli(), ExpiresAtMs: expires,
		task: claudeMCPCronArm(s, id),
	}
	s.jobs[id] = job
	return job.view(), nil
}

func claudeMCPCronList(s *claudeMCPService) any {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	views := []any{}
	for _, job := range claudeMCPSortedJobs(s.jobs) {
		views = append(views, job.view())
	}
	return jsonvalue.Object{{Key: "jobs", Value: views}}
}

func claudeMCPCronDelete(s *claudeMCPService, id string) (any, error) {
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
