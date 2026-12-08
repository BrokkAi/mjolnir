// Port of brokk-sessionwiki 0.34.30 src/account_link.rs.
//
// Optional swapdex integration: attribute each session to the ACCOUNT profile
// that was active when it started, by reading swapdex's switch timeline
// (read-only). No swapdex on the machine -> no events -> no badges, silently.
//
// The join mirrors swapdex's own `sessions` attribution: a session belongs to
// the last activating event (`use`, `restore`, or `serve`) for its tool with
// ts <= session start, unless a later `serve-off` cleared that state. A
// session that predates every event stays unattributed (nil) - a missing
// badge, never a guess.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// switchEvent is one line of swapdex's timeline.
type switchEvent struct {
	ts      int64
	tool    string
	account string
	// action is what swapdex recorded: `use`/`restore` move where new
	// sessions start, `serve` hands turns to an account without moving them,
	// while `serve-off` explicitly clears that attribution until a later
	// activating event.
	action string
}

// timelinePath is swapdex's timeline location (same `dirs::data_dir`
// convention swapdex uses). `SESSIONWIKI_SWAPDEX_TIMELINE` overrides for
// tests.
func timelinePath() (string, bool) {
	if path, ok := os.LookupEnv("SESSIONWIKI_SWAPDEX_TIMELINE"); ok {
		return path, true
	}
	dir, ok := dataDir()
	if !ok {
		return "", false
	}
	return filepath.Join(dir, "swapdex", "timeline.jsonl"), true
}

// loadEvents parses the timeline defensively: it keeps activating events and
// the explicit `serve-off` boundary, and skips malformed lines.
//
// `serve` counts. It was dropped here as "not a switch", which was true of
// the event and false of the question: on a machine where switching goes
// through swapdex's proxy, `serve` is the ONLY record of which account was
// live, so every claude-code session on this one was badged with nothing
// while 190 serves named three accounts, and codex sessions carried a `use`
// from months before the account actually changed.
//
// The actions are listed rather than "anything swapdex writes": this reads
// another program's file, and an action it adds later need not mean an
// account went live.
func loadEvents() []switchEvent {
	path, ok := timelinePath()
	if !ok {
		return nil
	}
	// The bound was claimed and not taken: the whole file was read into
	// memory and only the PARSE was capped at 4000 lines. swapdex trims the
	// timeline to ~1000 events, but its size is another program's business,
	// and a hand-edited or runaway file would be read whole on every query. 1
	// MB is about eight thousand of these lines, so the cap is far above what
	// the producer writes and far below what would hurt.
	text, err := ReadTail(path, 1024*1024)
	if err != nil {
		return nil
	}
	return parseEvents(text)
}

// parseEvents is the parsing half, separated from the read so which lines
// survive it can be tested without a file or an environment variable.
func parseEvents(text string) []switchEvent {
	var out []switchEvent
	for _, line := range strLines(text) {
		v, ok := jsParse(line)
		if !ok {
			continue
		}
		// A line written before swapdex recorded actions carries no field,
		// and those were all switches. A present value of another JSON type
		// is malformed, not legacy.
		action := "use"
		if member, present := jsGet(v, "action"); present {
			text, isString := member.(string)
			if !isString {
				continue
			}
			action = text
		}
		if action != "use" && action != "restore" && action != "serve" && action != "serve-off" {
			continue
		}
		ts, okTS := jsI64(jsIndex(v, "ts"))
		tool, okTool := jsStr(jsIndex(v, "tool"))
		account, okAccount := jsStr(jsIndex(v, "account"))
		if !okTS || !okTool || !okAccount {
			continue
		}
		account = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, account)
		// Active-account events need a real badge. `serve-off` deliberately
		// carries an empty account in swapdex's cross-repo protocol; keep it
		// as a boundary rather than dropping or treating it as a badge.
		if action != "serve-off" && account == "" {
			continue
		}
		// Strip control chars at the source: every consumer (CLI badge, web,
		// JSON) then gets a terminal-safe name.
		out = append(out, switchEvent{ts: ts, tool: tool, action: action, account: account})
	}
	return out
}

// accountFor is the profile active when a session of tool started: the
// newest event for that tool at or before it, whatever kind. Equal
// timestamps use append order, matching the timeline's event-log semantics.
// `serve-off` returns nil and does not fall through to an older account. nil
// also covers no prior event or no swapdex timeline, so a missing badge is
// still never a guess.
func accountFor(events []switchEvent, tool string, startedRFC3339 *string) *string {
	if startedRFC3339 == nil {
		return nil
	}
	started, ok := parseRFC3339(*startedRFC3339)
	if !ok {
		return nil
	}
	startedTS := started.Unix()
	best := -1
	for order, event := range events {
		if event.tool != tool || event.ts > startedTS {
			continue
		}
		if best < 0 || event.ts >= events[best].ts {
			best = order
		}
	}
	if best < 0 {
		return nil
	}
	switch events[best].action {
	case "use", "restore", "serve":
		account := events[best].account
		return &account
	}
	return nil
}

// annotateAccounts fills `Account` on freshly queried rows, in place. One
// timeline read per query call; zero work when no swapdex timeline exists.
func annotateAccounts(rows []SessionRow) {
	events := loadEvents()
	if len(events) == 0 {
		return
	}
	for i := range rows {
		rows[i].Account = accountFor(events, rows[i].Tool, rows[i].Started)
	}
}

// annotateHitAccounts is annotateAccounts for the rows of search hits.
func annotateHitAccounts(hits []Hit) {
	events := loadEvents()
	if len(events) == 0 {
		return
	}
	for i := range hits {
		hits[i].Row.Account = accountFor(events, hits[i].Row.Tool, hits[i].Row.Started)
	}
}
