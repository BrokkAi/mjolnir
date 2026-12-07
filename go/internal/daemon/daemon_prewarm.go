// Port of mj-daemon/src/daemon/prewarm.rs.

// Reviewer prewarm: stage the shareable content of every profile a reviewer
// may use on each remote host that runs a session, ahead of the review that
// needs it, so a later `request_review` waits for its private bundle only.
//
// The daemon derives what to warm from durable session records, so a new
// daemon starts from the same facts as the one it replaced and holds no
// admission while it works: handoff cancels it, and the next daemon plans
// again from the records. The receiver owns deduplication of overlapping
// content across sessions, aliases and accounts; this only decides when a
// host is offered the content again.
//
// A host is warm for one profile fingerprint and one launch-upload
// generation. Sessions on the host do not matter: the store is the host's.
// A real launch that had to send shared objects advances the generation (its
// host lacked content a prewarm believed present), which makes the host due
// once more. Only a prewarm that finished without failure counts, and a
// failed one waits out a growing delay before the same facts plan it again.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A host as the receiver sees it: account and connection options, as given.
//
// Rust's key is the tuple (destination, ssh_args); a Go struct holding a
// slice is not comparable, so the key is the tuple's length-prefixed string
// encoding (destination, then each argument).
type hostKey = string

func prewarmHostKey(ssh *core.SshTarget) hostKey {
	panic("unported: mj-daemon/src/daemon/prewarm.rs host_key")
}

func hostLabel(ssh *core.SshTarget) string {
	panic("unported: mj-daemon/src/daemon/prewarm.rs host_label")
}

// Delays after the first, second, ... consecutive failure of one host; the
// last repeats. This only keeps unrelated revisions from re-running a
// prewarm that keeps failing.
var retryDelays = [6]time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 240 * time.Second, 480 * time.Second, 900 * time.Second}

// What a finished prewarm answered for: the profile set it offered and the
// host's launch-upload generation when it began.
type coverage struct {
	fingerprint string
	generation  uint64
}

type backoff struct {
	fingerprint string
	generation  uint64
	attempts    int
	retryAt     time.Time
}

// Which hosts are warm, failing, or being warmed. Every decision about a host
// is made here.
//
// Rust derives: Default
type ledger struct {
	covered map[hostKey]coverage
	backoff map[hostKey]backoff
	running map[hostKey]struct{}
}

func (l *ledger) isDue(key hostKey, fingerprint string, generation uint64, now time.Time) bool {
	panic("unported: mj-daemon/src/daemon/prewarm.rs Ledger::is_due")
}

// Record how a prewarm ended. A cancelled one says nothing about the
// host.
func (l *ledger) finish(plan *hostPlan, failed bool, cancelled bool, now time.Time) {
	panic("unported: mj-daemon/src/daemon/prewarm.rs Ledger::finish")
}

// The soonest moment a waiting host may be tried again. A wait that has
// already ended is the planner's to act on, not a reason to wake.
func (l *ledger) nextRetry(now time.Time) (time.Time, bool) {
	panic("unported: mj-daemon/src/daemon/prewarm.rs Ledger::next_retry")
}

// One host's turn: the session whose record the transfer is staged from, and
// the facts that made the host due.
type hostPlan struct {
	key   hostKey
	label string
	ssh   core.SshTarget
	// A session on the host whose record the transfer is staged from.
	representative string
	fingerprint    string
	// The host's launch-upload generation, read before the prewarm begins so
	// that an upload during it is never taken as covered.
	generation uint64
}

// The hosts that run a running, non-reviewer session and are not warm for
// this fingerprint and generation, or waiting after a failure.
func planHosts(sessions *core.SnapshotMap[string, core.SessionRecord], reviewers map[string]struct{}, ledger *ledger, fingerprint string, now time.Time, generation func(*core.SshTarget) uint64, locate func(*core.SessionRecord) (core.SshTarget, bool)) []hostPlan {
	panic("unported: mj-daemon/src/daemon/prewarm.rs plan_hosts")
}

type hostResult struct {
	plan     hostPlan
	failures []struct {
		V0 string
		V1 string
	}
	// The daemon stopped the prewarm; it neither warmed nor failed the host.
	cancelled bool
}

// One host's prewarm: every profile in turn, off the runtime. The process
// executor stops on a flag, which the daemon's token sets; the flag's watcher
// ends with the transfer.
func prewarmHost(ctx context.Context, plan hostPlan, session core.SessionRecord, config core.Config, profiles []string, token context.Context) hostResult {
	panic("unported: mj-daemon/src/daemon/prewarm.rs prewarm_host")
}

func prewarmSpawn(state *RuntimeState, cancellation context.Context) *core.JoinHandle[struct{}] {
	panic("unported: mj-daemon/src/daemon/prewarm.rs spawn")
}
