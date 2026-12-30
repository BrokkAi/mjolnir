package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

type profileMoveRow struct {
	ID          string `json:"session_id"`
	Title       string `json:"title"`
	Status      string `json:"status"`
	Reason      string `json:"reason"`
	OperationID string `json:"operation_id"`
	preparation *core.MovePreparation
}

type profileMoveReport struct {
	From     string           `json:"from_profile"`
	To       string           `json:"to_profile"`
	DryRun   bool             `json:"dry_run"`
	Sessions []profileMoveRow `json:"sessions"`
	Totals   map[string]int   `json:"totals"`
	Error    string           `json:"error,omitempty"`
}

// count totals the rows: planned is every session the preview selected,
// whatever became of it; the others count each row's current status.
func (r *profileMoveReport) count() {
	r.Totals = map[string]int{"planned": 0, "moved": 0, "skipped": 0, "failed": 0, "ambiguous": 0, "not_started": 0}
	for _, row := range r.Sessions {
		if row.preparation != nil {
			r.Totals["planned"]++
		}
		if row.Status != "planned" {
			r.Totals[strings.ReplaceAll(row.Status, "-", "_")]++
		}
	}
}

func (r *profileMoveReport) table(out io.Writer) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, l10n.T("SESSION\tTITLE\tSTATUS\tREASON")); err != nil {
		return err
	}
	labels := map[string]string{
		"planned":     l10n.T("planned"),
		"moved":       l10n.T("moved"),
		"skipped":     l10n.T("skipped"),
		"failed":      l10n.T("failed"),
		"ambiguous":   l10n.T("ambiguous"),
		"not-started": l10n.T("not started"),
	}
	for _, row := range r.Sessions {
		// The last column ends the line, so an empty reason must not leave
		// tabwriter's padding behind.
		reason := "-"
		if row.Reason != "" {
			reason = core.VisibleText(row.Reason)
		}
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", core.VisibleText(row.ID), core.VisibleText(row.Title), labels[row.Status], reason); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	t := r.Totals
	_, err := fmt.Fprintln(out, core.SanitizeTerminalText(l10n.F("%s → %s  planned %d  moved %d  skipped %d  failed %d  ambiguous %d  not started %d", core.VisibleText(r.From), core.VisibleText(r.To), t["planned"], t["moved"], t["skipped"], t["failed"], t["ambiguous"], t["not_started"])))
	return err
}

func moveProfileSessions(ctx context.Context, args moveArgs) error {
	r := profileMoveReport{From: *args.fromProfile, To: valueOr(args.toProfile, ""), DryRun: args.dryRun, Sessions: []profileMoveRow{}}
	err := r.run(ctx, args)
	if !r.DryRun {
		// Whatever stopped the batch (a refused confirmation, Ctrl-C) left
		// these sessions untouched.
		for i := range r.Sessions {
			if r.Sessions[i].Status == "planned" {
				r.Sessions[i].Status = "not-started"
			}
		}
	}
	r.count()
	if err == nil && r.Totals["failed"]+r.Totals["ambiguous"] > 0 {
		err = l10n.Errorf("Some moves failed or could not be confirmed")
	}
	if args.json {
		if err != nil {
			r.Error = err.Error()
		}
		if writeErr := json.NewEncoder(os.Stdout).Encode(r); writeErr != nil {
			return writeErr
		}
	} else if err == nil || len(r.Sessions) > 0 {
		if writeErr := r.table(os.Stdout); writeErr != nil {
			return writeErr
		}
	}
	return err
}

func (r *profileMoveReport) run(ctx context.Context, args moveArgs) error {
	if r.From == "" || r.To == "" {
		return l10n.Errorf("--from-profile and --to-profile need a profile name")
	}
	if r.From == r.To {
		return l10n.Errorf("--from-profile and --to-profile name the same profile")
	}
	// The first Ctrl-C stops the batch: no further preparation or Move
	// starts, and a Move in flight is waited for so its real outcome is
	// reported. The second stops waiting for it.
	batch, stopBatch := context.WithCancel(ctx)
	defer stopBatch()
	waiting, stopWaiting := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWaiting()
	signals := make(chan os.Signal, 2)
	defer profileMoveInterrupts(signals)()
	done := make(chan struct{})
	defer close(done)
	go func() {
		for stage := 0; stage < 2; stage++ {
			select {
			case <-signals:
			case <-done:
				return
			}
			if stage == 0 {
				stopBatch()
				fmt.Fprintln(os.Stderr, l10n.T("Stopping: no further Move starts. Press Ctrl-C again to stop waiting for a Move in progress."))
			} else {
				stopWaiting()
			}
		}
	}()
	ctx = batch
	daemon, err := ConnectOrStart(ctx)
	if err != nil {
		return l10n.Errorf("connect to move daemon: %w", err)
	}
	defer daemon.Close()
	api, err := daemon.HTTP(ctx)
	if err != nil {
		return err
	}
	options, err := client.HttpGetJSON[server.LaunchOptions](ctx, api, "/api/v1/options")
	if err != nil {
		return err
	}
	enabled := func(id string) bool {
		return slices.ContainsFunc(options.Profiles, func(p server.LaunchProfile) bool { return p.ID == id })
	}
	if !enabled(r.To) {
		return l10n.Errorf("--to-profile %s is not an enabled profile", r.To)
	}
	list, err := client.HttpGetJSONQuery[server.SessionListResponse](ctx, api, "/api/v1/sessions", [][2]string{{"all", "true"}})
	if err != nil {
		return err
	}
	// Sessions may still use a profile that was disabled or removed; moving
	// them off it is what the command is for.
	if !enabled(r.From) && !slices.ContainsFunc(list.Sessions, func(s server.ApiSession) bool { return s.ProfileID == r.From }) {
		return l10n.Errorf("--from-profile %s is not an enabled profile and no session uses it", r.From)
	}
	slices.SortFunc(list.Sessions, func(a, b server.ApiSession) int { return strings.Compare(a.ID, b.ID) })
	for _, s := range list.Sessions {
		if s.ProfileID != r.From {
			continue
		}
		row := profileMoveRow{ID: s.ID, Title: s.Title, Status: "skipped"}
		switch {
		case s.Lifecycle != sessionruntime.ViewerLifecycleCategoryLive || (s.State != string(core.SessionStateRunning) && s.State != string(core.SessionStateParked)):
			row.Reason = l10n.F("Session state is %s", s.State)
		// A failed turn (HasError) does not disqualify a session: a login that
		// expired is the reason to move it. The list never carries Operation;
		// the daemon's prepare and Move admission own lifecycle conflicts.
		case ctx.Err() != nil:
			row.Status = "not-started"
		default:
			p, err := api.PrepareMoveSession(ctx, core.MoveSelection{SessionID: s.ID, ProfileID: &r.To})
			if err != nil {
				row.Reason = client.FailureText(err)
				switch answer := answerOf(err); {
				case answer == answerRefused:
				case answer == answerNone && ctx.Err() != nil:
					row.Status, row.Reason = "not-started", ""
				default:
					// Nothing decided whether the session could move.
					row.Status = "failed"
				}
			} else if reason, ok := r.eligible(s.ID, &p); !ok {
				row.Reason = reason
			} else {
				row.Status = "planned"
				row.preparation = &p
			}
		}
		r.Sessions = append(r.Sessions, row)
	}
	if r.DryRun || !slices.ContainsFunc(r.Sessions, func(row profileMoveRow) bool { return row.Status == "planned" }) {
		return cancelled(ctx)
	}
	if !args.yes && ctx.Err() == nil {
		// Only a batch with something to move needs a person to confirm it.
		if !stdinAndStdoutAreTerminals() {
			return l10n.Errorf("non-interactive moves require --yes")
		}
		// The preview goes to stderr, as the single-session confirmation's
		// does: stdout stays one JSON object, or the one final table.
		r.count()
		if err := r.table(os.Stderr); err != nil {
			return err
		}
		confirmed, err := confirmMovePrompt(ctx)
		if err != nil {
			return err
		}
		if !confirmed {
			return l10n.Errorf("Move cancelled")
		}
	}
	for i := range r.Sessions {
		row := &r.Sessions[i]
		if row.Status != "planned" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		// A second Ctrl-C ends the wait; the Move is then ambiguous and is
		// never sent again. After the first, a Move a daemon handoff refused
		// is not sent to the next daemon.
		outcome, err := api.MoveSessionUntil(waiting, ctx, core.MoveSessionRequest{Preparation: *row.preparation})
		if err != nil {
			var refusal *client.HttpApiError
			if errors.As(err, &refusal) && refusal.IsHandoff() && ctx.Err() != nil {
				row.Status, row.Reason = "not-started", ""
				break
			}
			switch answerOf(err) {
			case answerRefused:
				row.Status, row.Reason = "skipped", client.FailureText(err)
			case answerFailed:
				row.Status, row.Reason = "failed", client.FailureText(err)
			case answerNone:
				row.Status = "ambiguous"
				row.Reason = l10n.F("Move may still be running. Check the session before retrying. %s", err.Error())
			}
			continue
		}
		row.OperationID = outcome.OperationID
		switch outcome.Outcome {
		case "completed":
			row.Status = "moved"
		case "unchanged":
			row.Status = "skipped"
			row.Reason = l10n.T("Session unchanged")
		case "interrupted":
			// Accepted; the next daemon finishes it.
			row.Status = "ambiguous"
			row.Reason = outcome.Outcome
		default:
			row.Status = "failed"
			row.Reason = outcome.Outcome
		}
		if outcome.Error != nil {
			row.Reason = *outcome.Error
		} else if outcome.Recovery != nil {
			row.Reason = *outcome.Recovery
		}
	}
	return cancelled(ctx)
}

// moveAnswer is what a failed prepare or Move request says about the
// session.
type moveAnswer int

const (
	// answerRefused: the daemon decided the session cannot move now; it is
	// left as it was.
	answerRefused moveAnswer = iota
	// answerFailed: the daemon answered, so it did not accept the request
	// (the Move route answers an accepted Move with its outcome, never an
	// error: RuntimeState.MoveSession, daemon_session_move.go), but nothing
	// decided whether the session could move.
	answerFailed
	// answerNone: no answer, or one whose delivery the daemon itself could
	// not confirm. A Move may then have started.
	answerNone
)

func answerOf(err error) moveAnswer {
	var response *client.HttpApiError
	answered := errors.As(err, &response)
	switch {
	case answered && response.Code != nil && *response.Code == client.DeliveryUnconfirmedCode:
		return answerNone
	// A rejected credential is no decision about the session.
	case answered && (response.Status == http.StatusUnauthorized || response.Status == http.StatusForbidden):
		return answerFailed
	}
	if _, refused := client.RefusalText(err); refused {
		return answerRefused
	}
	if answered {
		return answerFailed
	}
	return answerNone
}

// profileMoveInterrupts delivers Ctrl-C to signals until the returned stop
// is called. Tests replace it to interrupt deterministically.
var profileMoveInterrupts = func(signals chan<- os.Signal) (stop func()) {
	signal.Notify(signals, os.Interrupt)
	return func() { signal.Stop(signals) }
}

func cancelled(ctx context.Context) error {
	if ctx.Err() != nil {
		return l10n.Errorf("Move cancelled")
	}
	return nil
}

func (r *profileMoveReport) eligible(id string, p *core.MovePreparation) (string, bool) {
	switch {
	case p.Selection.SessionID != id || p.SourceProfileID != r.From || p.Selection.ProfileID == nil || *p.Selection.ProfileID != r.To:
		return l10n.T("Session or profile changed"), false
	case !p.InPlace || p.CrossHarness:
		return l10n.T("Requires a target or harness change"), false
	// The daemon words what a fresh Move onto this profile drops. It also
	// sets the selection's mounts, size clearing and destination-default
	// sizing for that drop, so those are no sign of anything else.
	case p.DroppedSettings != "":
		return p.DroppedSettings, false
	case p.SourceRecovery != nil || p.SourceUnavailable:
		return l10n.T("Requires recovery"), false
	// Choices a plain profile change does not make. An unfinished Move to
	// the same profile can carry them; without them it is resumed under
	// the same admission guards, as a single-session Move would.
	case p.LockedQueue != nil || p.Selection.Consent != (core.SuspendConsent{}) || len(p.Selection.SkipKeepPaths) > 0 ||
		p.Selection.Subagents != nil || p.Selection.OracleChoice != nil || p.Selection.InheritWorkerChoices ||
		(p.Selection.TargetTemplateID != nil && *p.Selection.TargetTemplateID != p.SourceTargetTemplateID):
		return l10n.T("Requires choices beyond a profile change"), false
	case p.StopsSubagents:
		return l10n.T("Would stop sub-agents"), false
	case p.Active:
		return l10n.T("Active turn"), false
	case len(p.QueuedCommands) != 0:
		return l10n.T("Queued commands"), false
	case p.ContainerResize || p.ContainerUpgrade != nil || p.Conversion != nil || p.RoutePreview != nil ||
		p.SuspendPreflightFailure != nil || (p.SuspendPreflight != nil && p.SuspendPreflight.RequiresConfirmation()) ||
		len(p.SkipKeepSizes) > 0 || p.DestinationChecks == core.DestinationChecksAfterProvisioning:
		return l10n.T("Requires container or workspace changes"), false
	}
	return "", true
}
