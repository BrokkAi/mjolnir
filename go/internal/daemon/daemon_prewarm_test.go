// Port of the inline test module of mj-daemon/src/daemon/prewarm.rs.

package daemon

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func prewarmRunningSession(id string) core.SessionRecord {
	session := ownerTestSession(id, "workspace", core.SessionStateRunning)
	session.ID = id
	return session
}

func prewarmSSH(host string) core.SshTarget {
	return core.SshTarget{Destination: host, SSHArgs: []string{"-p", "22"}}
}

func prewarmSessionsOn(count int) core.SnapshotMap[string, core.SessionRecord] {
	sessions := core.NewSnapshotMap[string, core.SessionRecord]()
	for index := range count {
		id := fmt.Sprintf("s%d", index)
		sessions.Insert(id, prewarmRunningSession(id))
	}
	return sessions
}

func prewarmPlan(sessions *core.SnapshotMap[string, core.SessionRecord], known *ledger, fingerprint string, generation uint64, now time.Time) []hostPlan {
	return planHosts(
		sessions,
		map[string]struct{}{},
		known,
		fingerprint,
		now,
		func(*core.SshTarget) uint64 { return generation },
		func(session *core.SessionRecord) (core.SshTarget, bool) {
			if session.ID == "elsewhere" {
				return prewarmSSH("b"), true
			}
			return prewarmSSH("a"), true
		},
	)
}

// Ten sessions on one host prewarm it once, and sessions that join a warm
// host, or a host a reviewer runs on, do not plan it again. Only new
// facts do: a launch that uploaded objects (a later generation), a new
// profile, or a session on another host. A restarted daemon has no ledger
// and plans from the records.
func TestAWarmHostIsPlannedAgainOnlyByNewFacts(t *testing.T) {
	now := time.Now()
	sessions := prewarmSessionsOn(10)
	sessions.Insert("elsewhere", prewarmRunningSession("elsewhere"))
	known := newLedger()
	plans := prewarmPlan(&sessions, &known, "p", 0, now)
	if len(plans) != 2 {
		t.Fatalf("plans %d", len(plans))
	}
	hostAIndex := slices.IndexFunc(plans, func(plan hostPlan) bool { return plan.ssh.Destination == "a" })
	if hostAIndex < 0 {
		t.Fatal("host a is not planned")
	}
	// While it runs a host is not planned again.
	known.running[plans[hostAIndex].key] = struct{}{}
	if got := len(prewarmPlan(&sessions, &known, "p", 0, now)); got != 1 {
		t.Fatalf("plans while running %d", got)
	}
	for _, plan := range plans {
		known.running[plan.key] = struct{}{}
		known.finish(&plan, false, false, now)
	}
	if got := prewarmPlan(&sessions, &known, "p", 0, now); len(got) != 0 {
		t.Fatalf("a warm host was planned: %v", got)
	}
	sessions.Insert("late", prewarmRunningSession("late"))
	if got := prewarmPlan(&sessions, &known, "p", 0, now); len(got) != 0 {
		t.Fatalf("a session joining a warm host planned it: %v", got)
	}
	// A real launch that sent objects advanced the host's generation.
	if got := len(prewarmPlan(&sessions, &known, "p", 1, now)); got != 2 {
		t.Fatalf("after a launch %d", got)
	}
	// A newly enabled profile is new as well.
	if got := len(prewarmPlan(&sessions, &known, "p,q", 0, now)); got != 2 {
		t.Fatalf("with a new profile %d", got)
	}
	// An upload that happened while the prewarm ran is not covered by it:
	// the generation was read before the prewarm began.
	fresh := newLedger()
	started := prewarmPlan(&sessions, &fresh, "p", 0, now)
	racing := newLedger()
	for _, plan := range started {
		racing.running[plan.key] = struct{}{}
		racing.finish(&plan, false, false, now)
	}
	if got := len(prewarmPlan(&sessions, &racing, "p", 1, now)); got != 2 {
		t.Fatalf("after a racing upload %d", got)
	}
	// A restarted daemon plans every host again from the records.
	restarted := newLedger()
	if got := len(prewarmPlan(&sessions, &restarted, "p", 0, now)); got != 2 {
		t.Fatalf("after a restart %d", got)
	}
	// A session that moved to a host nothing has warmed makes it due.
	moved := func(session *core.SessionRecord) (core.SshTarget, bool) {
		if session.ID == "s0" {
			return prewarmSSH("c"), true
		}
		return prewarmSSH("a"), true
	}
	afterMove := planHosts(&sessions, map[string]struct{}{}, &known, "p", now, func(*core.SshTarget) uint64 { return 0 }, moved)
	var destinations []string
	for _, plan := range afterMove {
		destinations = append(destinations, plan.ssh.Destination)
	}
	if !slices.Equal(destinations, []string{"c"}) {
		t.Fatalf("after a move %v", destinations)
	}
	// A reviewer never makes a host due.
	reviewers := map[string]struct{}{"s0": {}}
	onlyReviewer := prewarmSessionsOn(1)
	empty := newLedger()
	only := planHosts(&onlyReviewer, reviewers, &empty, "p", now,
		func(*core.SshTarget) uint64 { return 0 },
		func(*core.SessionRecord) (core.SshTarget, bool) { return prewarmSSH("a"), true })
	if len(only) != 0 {
		t.Fatalf("a reviewer made a host due: %v", only)
	}
}

// A failed prewarm does not count as covering the host. Its host waits
// 30 s, then longer after each failure up to 15 min, no matter how many
// revisions arrive, until the wait ends or the fingerprint or generation
// changes; a success ends it.
func TestAFailedPrewarmBacksOffUntilTheWaitOrTheFactsChange(t *testing.T) {
	start := time.Now()
	sessions := prewarmSessionsOn(1)
	known := newLedger()
	now := start
	var waits []time.Duration
	for range 8 {
		plans := prewarmPlan(&sessions, &known, "p", 0, now)
		if len(plans) != 1 {
			t.Fatalf("due at the end of each wait: %d", len(plans))
		}
		known.running[plans[0].key] = struct{}{}
		// Revisions while it runs plan nothing.
		if got := prewarmPlan(&sessions, &known, "p", 0, now); len(got) != 0 {
			t.Fatalf("planned while running: %v", got)
		}
		known.finish(&plans[0], true, false, now)
		if _, covered := known.covered[plans[0].key]; covered {
			t.Fatal("a failed prewarm covered the host")
		}
		retry, ok := known.nextRetry(now)
		if !ok {
			t.Fatal("a failed host has no retry")
		}
		waits = append(waits, retry.Sub(now))
		// Not due a moment before the wait ends, whatever the revisions.
		if got := prewarmPlan(&sessions, &known, "p", 0, retry.Add(-time.Millisecond)); len(got) != 0 {
			t.Fatalf("due before the wait ended: %v", got)
		}
		if _, ok := known.nextRetry(retry); ok {
			t.Fatal("an ended wait is a reason to wake")
		}
		now = retry
	}
	var seconds []uint64
	for _, wait := range waits {
		seconds = append(seconds, uint64(wait/time.Second))
	}
	if !slices.Equal(seconds, []uint64{30, 60, 120, 240, 480, 900, 900, 900}) {
		t.Fatalf("waits %v", seconds)
	}
	// New facts end the wait early and start counting from the first.
	during := now
	plans := prewarmPlan(&sessions, &known, "p", 0, during)
	known.running[plans[0].key] = struct{}{}
	known.finish(&plans[0], true, false, during)
	if got := prewarmPlan(&sessions, &known, "p", 0, during); len(got) != 0 {
		t.Fatalf("due during the wait: %v", got)
	}
	if got := len(prewarmPlan(&sessions, &known, "p", 1, during)); got != 1 {
		t.Fatalf("a new generation did not end the wait: %d", got)
	}
	if got := len(prewarmPlan(&sessions, &known, "p,q", 0, during)); got != 1 {
		t.Fatalf("a new fingerprint did not end the wait: %d", got)
	}
	newFacts := prewarmPlan(&sessions, &known, "p,q", 0, during)[0]
	known.finish(&newFacts, true, false, during)
	next, ok := known.nextRetry(during)
	if !ok || next.Sub(during) != 30*time.Second {
		t.Fatalf("counting did not restart: %v, %v", next.Sub(during), ok)
	}
	// A success warms the host and clears the wait.
	known.finish(&newFacts, false, false, during)
	if len(known.backoff) != 0 {
		t.Fatalf("a success left a wait: %v", known.backoff)
	}
	if got := prewarmPlan(&sessions, &known, "p,q", 0, during); len(got) != 0 {
		t.Fatalf("a warm host was planned: %v", got)
	}
}

// A prewarm the daemon cancelled neither warmed the host nor failed it.
func TestACancelledPrewarmIsNeitherCoveredNorBackedOff(t *testing.T) {
	now := time.Now()
	sessions := prewarmSessionsOn(1)
	known := newLedger()
	plans := prewarmPlan(&sessions, &known, "p", 0, now)
	known.running[plans[0].key] = struct{}{}
	known.finish(&plans[0], true, true, now)
	if len(known.covered) != 0 || len(known.backoff) != 0 {
		t.Fatalf("a cancelled prewarm was recorded: %v, %v", known.covered, known.backoff)
	}
	if len(known.running) != 0 {
		t.Fatalf("a cancelled prewarm kept running: %v", known.running)
	}
	if got := len(prewarmPlan(&sessions, &known, "p", 0, now)); got != 1 {
		t.Fatalf("a cancelled host was not planned again: %d", got)
	}
}
