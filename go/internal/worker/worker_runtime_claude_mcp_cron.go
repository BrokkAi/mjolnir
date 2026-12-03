// Port of mj-worker/src/worker_runtime/claude_mcp/cron.rs.

//go:build unix

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// claudeMCPSchedule is a parsed five-field cron expression.
type claudeMCPSchedule struct {
	fields [][]int
	domAny bool
	dowAny bool
}

// claudeMCPParseU32 is Rust's `str::parse::<u32>`: an optional `+` and
// decimal digits that fit.
func claudeMCPParseU32(text string) (int, error) {
	digits := strings.TrimPrefix(text, "+")
	if digits == "" || strings.HasPrefix(digits, "+") || strings.HasPrefix(digits, "-") {
		return 0, errors.New("invalid digit found in string")
	}
	value, err := strconv.ParseUint(digits, 10, 32)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return 0, errors.New("number too large to fit in target type")
		}
		return 0, errors.New("invalid digit found in string")
	}
	return int(value), nil
}

func claudeMCPParseSchedule(text string) (*claudeMCPSchedule, error) {
	parts := strings.Fields(text)
	if len(parts) != 5 {
		return nil, errors.New("cron requires five fields")
	}
	bounds := [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	fields := make([][]int, 0, 5)
	for i, bound := range bounds {
		lo, hi := bound[0], bound[1]
		values := []int{}
		for _, part := range strings.Split(parts[i], ",") {
			rangeText, step := part, 1
			if r, n, ok := strings.Cut(part, "/"); ok {
				parsed, err := claudeMCPParseU32(n)
				if err != nil {
					return nil, err
				}
				rangeText, step = r, parsed
			}
			if step <= 0 {
				return nil, errors.New("cron step must be positive")
			}
			var a, b int
			if rangeText == "*" {
				a, b = lo, hi
			} else if first, last, ok := strings.Cut(rangeText, "-"); ok {
				var err error
				if a, err = claudeMCPParseU32(first); err != nil {
					return nil, err
				}
				if b, err = claudeMCPParseU32(last); err != nil {
					return nil, err
				}
			} else {
				var err error
				if a, err = claudeMCPParseU32(rangeText); err != nil {
					return nil, err
				}
				b = a
			}
			if a < lo || b > hi || a > b {
				return nil, errors.New("cron value out of range")
			}
			for v := a; v <= b; v += step {
				if i == 4 {
					v := v % 7
					values = append(values, v)
					continue
				}
				values = append(values, v)
			}
		}
		fields = append(fields, values)
	}
	return &claudeMCPSchedule{fields: fields, domAny: strings.HasPrefix(parts[2], "*"), dowAny: strings.HasPrefix(parts[4], "*")}, nil
}

// claudeMCPLocalInstants is chrono's `Local.from_local_datetime`: the
// instants showing this wall-clock minute in the local zone, earliest first:
// none in a DST gap, two when the clock falls back.
func claudeMCPLocalInstants(year int, month time.Month, day, hour, minute int) []time.Time {
	t := time.Date(year, month, day, hour, minute, 0, 0, time.Local)
	same := func(c time.Time) bool {
		return c.Year() == year && c.Month() == month && c.Day() == day && c.Hour() == hour && c.Minute() == minute
	}
	if !same(t) {
		return nil
	}
	_, before := t.Add(-3 * time.Hour).Zone()
	_, after := t.Add(3 * time.Hour).Zone()
	if before != after {
		shift := time.Duration(before-after) * time.Second
		if shift < 0 {
			shift = -shift
		}
		if earlier := t.Add(-shift); same(earlier) {
			return []time.Time{earlier, t}
		}
		if later := t.Add(shift); same(later) {
			return []time.Time{t, later}
		}
	}
	return []time.Time{t}
}

func (s *claudeMCPSchedule) nextFireAfter(after time.Time) (time.Time, bool) {
	after = after.In(time.Local)
	date := time.Date(after.Year(), after.Month(), after.Day(), 12, 0, 0, 0, time.UTC)
	end := date.Year() + 400
	for date.Year() <= end {
		dom := slices.Contains(s.fields[2], date.Day())
		dow := slices.Contains(s.fields[4], int(date.Weekday()))
		var day bool
		if s.domAny || s.dowAny {
			day = dom && dow
		} else {
			day = dom || dow
		}
		if slices.Contains(s.fields[3], int(date.Month())) && day {
			// On a fall-back day a later wall-clock minute can be the
			// earlier instant, so the day's earliest instant wins.
			var best time.Time
			found := false
			for hour := 0; hour < 24; hour++ {
				if !slices.Contains(s.fields[1], hour) {
					continue
				}
				for minute := 0; minute < 60; minute++ {
					if !slices.Contains(s.fields[0], minute) {
						continue
					}
					// An ambiguous fall-back time checks both instants.
					for _, t := range claudeMCPLocalInstants(date.Year(), date.Month(), date.Day(), hour, minute) {
						if t.After(after) {
							if !found || t.Before(best) {
								best, found = t, true
							}
							break
						}
					}
				}
			}
			if found {
				return best, true
			}
		}
		date = date.AddDate(0, 0, 1)
	}
	return time.Time{}, false
}

// claudeMCPJob is one cron job; its JSON is what the durable file holds.
type claudeMCPJob struct {
	ID            string `json:"id"`
	Cron          string `json:"cron"`
	Prompt        string `json:"prompt"`
	Recurring     bool   `json:"recurring"`
	Durable       bool   `json:"durable"`
	NextFireAtMs  int64  `json:"next_fire_at_ms"`
	ExpiresAtMs   *int64 `json:"expires_at_ms"`
	cancel        context.CancelFunc
	cancelContext context.Context
}

func (j *claudeMCPJob) clone() *claudeMCPJob {
	clone := *j
	return &clone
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
		{Key: "durable", Value: j.Durable},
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

// claudeMCPCronPersist writes the durable jobs. The caller holds jobsMu.
func claudeMCPCronPersist(s *claudeMCPService, jobs map[string]*claudeMCPJob) error {
	durable := []*claudeMCPJob{}
	for _, job := range claudeMCPSortedJobs(jobs) {
		if job.Durable {
			durable = append(durable, job)
		}
	}
	s.cronIO.Lock()
	defer s.cronIO.Unlock()
	if s.ctx.Err() != nil {
		return nil
	}
	bytes, err := json.Marshal(durable)
	if err != nil {
		return err
	}
	return core.AtomicWrite(filepath.Join(s.root, "claude-cron.json"), bytes)
}

func claudeMCPCronArm(s *claudeMCPService, job *claudeMCPJob) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.cronMu.Lock()
	s.cronTasks = append(s.cronTasks, cancel)
	s.cronMu.Unlock()
	go func() {
		defer cancel()
		job := job.clone()
		for {
			until := job.NextFireAtMs
			if job.ExpiresAtMs != nil {
				until = min(*job.ExpiresAtMs, job.NextFireAtMs)
			}
			timer := time.NewTimer(time.Duration(max(until-time.Now().UnixMilli(), 0)) * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-job.cancelContext.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			stop, retry := func() (bool, bool) {
				s.jobsMu.Lock()
				defer s.jobsMu.Unlock()
				if _, ok := s.jobs[job.ID]; !ok {
					return true, false
				}
				now := time.Now().UnixMilli()
				expired := job.ExpiresAtMs != nil && now >= *job.ExpiresAtMs
				if !expired && !s.deliverWakeWithKey(fmt.Sprintf("claude-cron-%s-%d", job.ID, job.NextFireAtMs),
					fmt.Sprintf("[mj-claude cron %s (%s)]\n%s", job.ID, job.Cron, job.Prompt)) {
					return false, true
				}
				var next time.Time
				hasNext := false
				if schedule, err := claudeMCPParseSchedule(job.Cron); err == nil {
					next, hasNext = schedule.nextFireAfter(time.Now())
				}
				if hasNext && !expired && job.Recurring {
					job.NextFireAtMs = next.UnixMilli()
					s.jobs[job.ID] = job.clone()
				} else {
					delete(s.jobs, job.ID)
				}
				if job.Durable {
					if err := claudeMCPCronPersist(s, s.jobs); err != nil {
						slog.Error("persist cron firing failed", "error", err)
					}
				}
				_, kept := s.jobs[job.ID]
				return !kept, false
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
				case <-job.cancelContext.Done():
					backoff.Stop()
					return
				case <-backoff.C:
				}
			}
		}
	}()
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
	schedule, err := claudeMCPParseSchedule(cron)
	if err != nil {
		return nil, err
	}
	recurring, ok := claudeMCPBool(arguments, "recurring")
	if !ok {
		recurring = true
	}
	durable, _ := claudeMCPBool(arguments, "durable")
	next, ok := schedule.nextFireAfter(time.Now())
	if !ok {
		return nil, errors.New("cron has no matching date")
	}
	var expires *int64
	if !durable && recurring {
		at := time.Now().UnixMilli() + 7*86_400_000
		expires = &at
	}
	cancelContext, cancel := context.WithCancel(context.Background())
	job := &claudeMCPJob{
		ID: claudeMCPID(), Cron: cron, Prompt: prompt, Recurring: recurring, Durable: durable,
		NextFireAtMs: next.UnixMilli(), ExpiresAtMs: expires, cancel: cancel, cancelContext: cancelContext,
	}
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	s.jobs[job.ID] = job.clone()
	if job.Durable {
		if err := claudeMCPCronPersist(s, s.jobs); err != nil {
			delete(s.jobs, job.ID)
			return nil, err
		}
	}
	claudeMCPCronArm(s, job.clone())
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
	defer s.jobsMu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return nil, errors.New("unknown cron job")
	}
	delete(s.jobs, id)
	if job.Durable {
		if err := claudeMCPCronPersist(s, s.jobs); err != nil {
			s.jobs[id] = job
			return nil, err
		}
	}
	job.cancel()
	return jsonvalue.Object{{Key: "id", Value: id}, {Key: "deleted", Value: true}}, nil
}

func claudeMCPCronReload(s *claudeMCPService) error {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	s.cronIO.Lock()
	defer s.cronIO.Unlock()
	bytes, err := os.ReadFile(filepath.Join(s.root, "claude-cron.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var loaded []*claudeMCPJob
	if err := json.Unmarshal(bytes, &loaded); err != nil {
		return err
	}
	if loaded == nil && strings.TrimSpace(string(bytes)) == "null" {
		return errors.New("invalid type: null, expected a sequence")
	}
	for _, job := range loaded {
		if _, err := claudeMCPParseSchedule(job.Cron); err != nil {
			return err
		}
		job.cancelContext, job.cancel = context.WithCancel(context.Background())
		s.jobs[job.ID] = job.clone()
		claudeMCPCronArm(s, job)
	}
	return nil
}
