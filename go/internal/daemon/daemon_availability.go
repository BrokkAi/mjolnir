// Port of mj-daemon/src/daemon/availability.rs.

// Demand-driven launch availability, shared by all surfaces.

package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Rust derives: Default
type availability struct {
	run     checkRun
	report  *setup.AvailabilityReport
	failure *string
}

// checkRun is where the one availability runner stands. The zero value, a nil
// interface, is Idle (Rust's `#[default]`).
//
//sumtype:decl
type checkRun interface{ isCheckRun() }

type checkRunIdle struct{}

type checkRunQueued struct{}

type checkRunChecking struct {
	rerun bool
}

func (checkRunIdle) isCheckRun()     {}
func (checkRunQueued) isCheckRun()   {}
func (checkRunChecking) isCheckRun() {}

// Returns whether to wake the sole runner.
func (a *availability) request() bool {
	switch run := a.run.(type) {
	case nil, checkRunIdle:
		a.run = checkRunQueued{}
		return true
	case checkRunQueued:
		return false
	case checkRunChecking:
		a.run = checkRunChecking{rerun: true}
		return false
	default:
		panic(fmt.Sprintf("unknown availability run %T", run))
	}
}

func (a *availability) start() bool {
	if _, queued := a.run.(checkRunQueued); !queued {
		return false
	}
	a.run = checkRunChecking{rerun: false}
	return true
}

func (a *availability) complete() {
	checking, ok := a.run.(checkRunChecking)
	if !ok {
		panic("the runner completes its own check")
	}
	if checking.rerun {
		a.run = checkRunQueued{}
	} else {
		a.run = checkRunIdle{}
	}
}

func (r *RuntimeState) requestAvailabilityCheck() error {
	work, err := core.UpgradeActivityUnlessDraining("availability check request")
	if err != nil {
		return err
	}
	defer work.Release()
	wake := false
	r.availabilityField.With(func(held *availability) { wake = held.request() })
	if wake {
		r.availabilityRequested.NotifyOne()
	}
	return nil
}

func run(ctx context.Context, state *RuntimeState, cancellation context.Context) error {
	requested := notifySignals(cancellation, state.availabilityRequested)
	gained := notifySignals(cancellation, state.machineGained)
	for {
		select {
		case <-cancellation.Done():
			return nil
		case <-requested:
		case <-gained:
			// The configuration gained a machine (installConfig): ask it what
			// it runs, as a picker opening would.
			if err := state.requestAvailabilityCheck(); err != nil {
				slog.Debug("a new machine waits for the next availability check", "error", err)
			}
		}
		for cancellation.Err() == nil && state.startAvailabilityCheck() {
			cancelled := new(atomic.Bool)
			type checked struct {
				report setup.AvailabilityReport
				err    error
			}
			check := core.SpawnBlockingIn(ctx, func() checked {
				executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(60 * time.Second)
				report, err := setup.CheckAvailability(core.ConfigPath(), &executor, cancelled.Load)
				return checked{report: report, err: err}
			})
			select {
			case <-cancellation.Done():
			case <-check.Done():
			}
			// Cancellation wins over a finished check, as in Rust's biased select.
			if cancellation.Err() != nil {
				cancelled.Store(true)
				if _, err := check.Join(context.WithoutCancel(ctx)); err != nil {
					slog.Warn("availability check task failed during shutdown", "error", err)
				}
				return nil
			}
			var outcome checked
			if joined, err := check.Join(ctx); err != nil {
				outcome.err = fmt.Errorf("availability check task failed: %w", err)
			} else {
				outcome = joined
			}
			if outcome.err == nil && (len(outcome.report.AddedProfiles) != 0 || len(outcome.report.AddedRuntimes) != 0 || len(outcome.report.RecordedWindows) != 0) {
				// Publish the newly written configuration without waiting for
				// the periodic config watcher to notice it.
				refreshRuntimeController(ctx, state)
			}
			var notice, failureNotice *l10n.Message
			state.availabilityField.With(func(held *availability) {
				if outcome.err == nil {
					report := outcome.report
					if text, found := discoveries(&report); found {
						notice = &text
					}
					held.report = &report
					held.failure = nil
				} else {
					// A parse error chain can quote lines from the config.
					text := errorChainText(outcome.err)
					if held.failure == nil || *held.failure != text {
						message := l10n.Msg("Could not check what is available: %s", text)
						summary, _, _ := strings.Cut(message.English(), "\n")
						slog.Warn("availability check failed", "summary", summary)
						held.failure = &text
						failureNotice = &message
					}
				}
				held.complete()
			})
			switch {
			case failureNotice != nil:
				state.pushNoticeWithPublicTextf(*failureNotice, l10n.Msg("Could not check what is available. Check the daemon configuration and try again."))
			case notice != nil:
				state.pushSurfaceNoticeWords("", *notice, notice)
			default:
				state.publishRevision()
			}
		}
	}
}

// startAvailabilityCheck is `self.availability().start()`.
func (r *RuntimeState) startAvailabilityCheck() bool {
	started := false
	r.availabilityField.With(func(held *availability) { started = held.start() })
	return started
}

func discoveries(report *setup.AvailabilityReport) (l10n.Message, bool) {
	var sentences []l10n.Message
	if len(report.AddedProfiles) != 0 {
		sentences = append(sentences, l10n.Msg("Added agent profiles: %s.", strings.Join(report.AddedProfiles, ", ")))
	}
	// Rust walks a `BTreeMap`: by machine id.
	for _, machine := range slices.Sorted(maps.Keys(report.AddedRuntimes)) {
		sentences = append(sentences, l10n.Msg("Added runtimes for %s: %s.", string(machine), strings.Join(report.AddedRuntimes[machine], ", ")))
	}
	// The configuration changed under the user, so say what changed.
	for _, machine := range report.RecordedWindows {
		sentences = append(sentences, recordedWindows(machine))
	}
	if len(sentences) == 0 {
		return l10n.Message{}, false
	}
	return joinNotices(sentences), true
}

func recordedWindows(id core.MachineID) l10n.Message {
	return l10n.Msg("Recorded that machine %s runs Windows.", string(id))
}

// Whether a local engine command is on PATH. Keep the existing PATH cache
// cadence, independent of client-triggered launch probes.
//
// Rust derives: Default
type installedEngines struct {
	checkedAt     *time.Time
	path          *string
	missing       map[string]bool
	checkedReport *setup.AvailabilityReport
}

func currentEnvPath() *string {
	pathValue, pathSet := os.LookupEnv("PATH")
	if !pathSet {
		return nil
	}
	return &pathValue
}

func (i *installedEngines) isFresh(report *setup.AvailabilityReport, path *string) bool {
	if report != nil && i.checkedReport != report {
		return false
	}
	if i.checkedAt == nil {
		return true
	}
	return optionalStringEqual(i.path, path) && time.Since(*i.checkedAt) < CapacityPollInterval
}

func (i *installedEngines) observeCheck(report *setup.AvailabilityReport) {
	if report != nil && i.checkedReport != report {
		i.checkedReport = report
		i.checkedAt = nil
	}
}

func (i *installedEngines) runtimeMissing(template core.TargetTemplate, path *string) bool {
	engine, found := targets.LocalEngineCommand(template)
	if !found {
		return false
	}
	if !optionalStringEqual(i.path, path) || i.checkedAt == nil || time.Since(*i.checkedAt) >= CapacityPollInterval {
		i.missing = map[string]bool{}
		i.path = nil
		if path != nil {
			held := *path
			i.path = &held
		}
		now := time.Now()
		i.checkedAt = &now
	}
	if missing, known := i.missing[engine]; known {
		return missing
	}
	pathValue := ""
	if i.path != nil {
		pathValue = *i.path
	}
	missing := targets.RuntimeMissingOnHost(template, pathValue, i.path != nil)
	if i.missing == nil {
		i.missing = map[string]bool{}
	}
	i.missing[engine] = missing
	return missing
}

// localEngineName is how a local container target names its engine to a
// person, or nil for any other target.
func localEngineName(target core.TargetTemplate) *string {
	var name string
	switch target.(type) {
	case core.TargetTemplateLocalDocker, *core.TargetTemplateLocalDocker:
		name = "Docker"
	case core.TargetTemplateLocalPodman, *core.TargetTemplateLocalPodman:
		name = "Podman"
	case core.TargetTemplateAppleContainer, *core.TargetTemplateAppleContainer:
		name = "Apple container"
	default:
		return nil
	}
	return &name
}

func isLocalBare(target core.TargetTemplate) bool {
	switch target.(type) {
	case core.TargetTemplateLocalBare, *core.TargetTemplateLocalBare:
		return true
	default:
		return false
	}
}

//sumtype:decl
type targetFinding interface{ isTargetFinding() }

type targetFindingVerdict struct {
	value         wiretypes.AvailabilityVerdict
	browserReason string
}

type targetFindingUnreachable struct {
	machine         string
	detail          string
	remediation     string
	answeredNothing bool
}

func (targetFindingVerdict) isTargetFinding()     {}
func (targetFindingUnreachable) isTargetFinding() {}

// Rust: `TargetFinding::reason`.
func targetFindingReason(reason string) targetFindingVerdict {
	return targetFindingVerdict{value: wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: reason}}
}

// Rust: `TargetFinding::verdict`.
func availabilityTargetFindingVerdict(self targetFinding) wiretypes.AvailabilityVerdict {
	switch finding := self.(type) {
	case targetFindingVerdict:
		return finding.value
	case targetFindingUnreachable:
		return wiretypes.AvailabilityVerdict{
			Kind: wiretypes.AvailabilityVerdictMissing,
			Reason: sentence(
				fmt.Sprintf("%s. %s", sshFailure(&finding.machine, finding.answeredNothing), strings.TrimSpace(finding.detail)),
				finding.remediation,
			),
		}
	default:
		panic(fmt.Sprintf("unknown target finding %T", self))
	}
}

// unreachableMachine is the targets one unreachable machine keeps out of the
// list, with the machine's first failure.
type unreachableMachine struct {
	ids             []string
	detail          string
	remediation     string
	answeredNothing bool
}

func project(report *setup.AvailabilityReport, config *core.Config, engines *installedEngines) wiretypes.RuntimeAvailability {
	projection := wiretypes.RuntimeAvailability{
		Profiles:               map[string]wiretypes.AvailabilityVerdict{},
		Targets:                map[string]wiretypes.AvailabilityVerdict{},
		TargetNotes:            []wiretypes.AvailabilityNote{},
		MachinesWithoutRuntime: map[string]string{},
		UninstalledEngines:     map[string]struct{}{},
	}
	// The browser's wording stays empty (nil) until a verdict needs it, as a
	// value that crossed the wire without it is: Rust's empty maps are equal,
	// and the in-process browser reasons are compared by their JSON.
	browserReason := func(reasons *map[string]string, id string, reason string) {
		if *reasons == nil {
			*reasons = map[string]string{}
		}
		(*reasons)[id] = reason
	}
	machines := map[string]*setup.MachineProbe{}
	if report != nil {
		for index := range report.Machines {
			probe := &report.Machines[index]
			if current, found := config.Machines[probe.MachineID]; found && (reflect.DeepEqual(current, probe.Machine) || reflect.DeepEqual(current, probe.EffectiveMachine())) {
				machines[string(probe.MachineID)] = probe
			}
		}
	}
	unreachable := map[string]*unreachableMachine{}
	path := currentEnvPath()
	hasLocalEngine := false
	// Whether a local container engine is installed, decided over every
	// local container runtime below: none of them, and at least one.
	localContainers, localEngineInstalled := 0, false
	for _, id := range slices.Sorted(maps.Keys(config.Targets)) {
		target := config.Targets[id]
		engine := localEngineName(target)
		if _, found := targets.LocalEngineCommand(target); found {
			hasLocalEngine = true
		}
		installedMissing := engines.runtimeMissing(target, path)
		if installedMissing {
			projection.UninstalledEngines[id] = struct{}{}
		}
		if engine != nil {
			localContainers++
			localEngineInstalled = localEngineInstalled || !installedMissing
		}
		var finding targetFinding
		if refusal, refused := target.LaunchRefusal(); refused {
			finding = targetFindingReason(refusal.English())
		} else if _, disabled := config.DisabledTargets[id]; disabled {
			finding = targetFindingReason(fmt.Sprintf(
				"runtime %s is turned off; turn it on in Settings › Runtimes or choose another",
				core.RustDebugString(id),
			))
		} else if installedMissing {
			if engine == nil {
				panic("only local engine commands are checked")
			}
			finding = targetFindingReason(targets.EngineNotInstalled(*engine))
		} else {
			finding = availabilityTargetFinding(config, id, target, report, machines)
		}
		verdict := availabilityTargetFindingVerdict(finding)
		var browserText *string
		if reason, missing := verdict.MissingReason(); missing {
			var text string
			_, enabled := config.EnabledTarget(id)
			switch finding := finding.(type) {
			case targetFindingUnreachable:
				text = fmt.Sprintf("%s. Check the connection in Settings › Runtimes.", sshFailure(&finding.machine, finding.answeredNothing))
			case targetFindingVerdict:
				switch {
				case finding.browserReason != "":
					text = finding.browserReason
				case installedMissing && enabled:
					text = reason
				case engine != nil:
					text = fmt.Sprintf("%s failed its availability check. Make sure %s is running and the daemon can reach it.", *engine, *engine)
				default:
					text = "This runtime failed its availability check. Verify it in Settings › Runtimes."
				}
			}
			browserText = &text
		}
		if browserText != nil {
			browserReason(&projection.Browser.Targets, id, *browserText)
		}
		if _, enabled := config.EnabledTarget(id); enabled && !(installedMissing && config.IsDefaultTarget(id)) {
			switch finding := finding.(type) {
			case targetFindingUnreachable:
				group, known := unreachable[finding.machine]
				if !known {
					group = &unreachableMachine{detail: finding.detail, remediation: finding.remediation, answeredNothing: finding.answeredNothing}
					unreachable[finding.machine] = group
				}
				group.ids = append(group.ids, id)
			case targetFindingVerdict:
				if reason, missing := verdict.MissingReason(); missing && browserText != nil {
					text := fmt.Sprintf("%s: %s", id, reason)
					noteText := fmt.Sprintf("%s: %s", id, *browserText)
					projection.Browser.TargetNotes = append(projection.Browser.TargetNotes, wiretypes.AvailabilityNote{Full: noteText, Text: noteText, Routine: false})
					projection.TargetNotes = append(projection.TargetNotes, wiretypes.AvailabilityNote{Full: text, Text: text, Routine: false})
				}
			}
		}
		projection.Targets[id] = verdict
	}
	projection.NoContainerEngine = localContainers > 0 && !localEngineInstalled
	// A profile is judged by the runtimes as they are now, not as they were
	// when it was checked, and by the same rule doctor uses.
	offered := config.OfferedTargets(func(id string) bool {
		_, missing := projection.Targets[id].MissingReason()
		return missing
	})
	for id, current := range config.EnabledProfiles() {
		verdict := wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictUnknown}
		if report != nil {
			if checked, ok := report.Profiles[id]; ok && checked.Profile.Equal(current) {
				// Unknown, as for a profile changed since its check, when the
				// check did not cover the runtimes as they are now.
				if failure, known := checked.MissingOn(config.ProfileSites(current.Kind, offered)); known {
					verdict = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictAvailable}
					if failure != nil {
						browserReason(&projection.Browser.Profiles, id, failure.BrowserReason)
						verdict = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: failure.Detail}
					}
				}
			}
		}
		projection.Profiles[id] = verdict
	}
	for _, machine := range slices.Sorted(maps.Keys(unreachable)) {
		group := unreachable[machine]
		brief := fmt.Sprintf("%s; not listing %s.", sshFailure(&machine, group.answeredNothing), strings.Join(group.ids, ", "))
		projection.Browser.TargetNotes = append(projection.Browser.TargetNotes, wiretypes.AvailabilityNote{
			Full:    brief + " Check the connection in Settings › Runtimes.",
			Text:    brief,
			Routine: group.answeredNothing,
		})
		full := sentence(brief+" "+strings.TrimSpace(group.detail), group.remediation)
		text := full
		if group.answeredNothing {
			text = brief
		}
		projection.TargetNotes = append(projection.TargetNotes, wiretypes.AvailabilityNote{Text: text, Full: full, Routine: group.answeredNothing})
	}
	for id := range config.MachinesWithoutRuntimes() {
		name := string(id)
		probe, found := machines[name]
		if !found {
			continue
		}
		reason, browser := machineFinding(*probe)
		var note wiretypes.AvailabilityNote
		if browser.Routine {
			note = wiretypes.AvailabilityNote{
				Text:    name + " did not answer.",
				Full:    fmt.Sprintf("%s: %s", name, reason),
				Routine: true,
			}
		} else {
			text := fmt.Sprintf("Machine %s has no runtime: %s", name, reason)
			note = wiretypes.AvailabilityNote{Full: text, Text: text, Routine: false}
		}
		projection.Browser.TargetNotes = append(projection.Browser.TargetNotes, browser)
		projection.MachinesWithoutRuntime[name] = reason
		projection.TargetNotes = append(projection.TargetNotes, note)
	}
	if !hasLocalEngine {
		engines.checkedAt = nil
		engines.path = nil
		engines.missing = nil
	}
	return projection
}

func availabilityTargetFinding(config *core.Config, id string, target core.TargetTemplate, report *setup.AvailabilityReport, machines map[string]*setup.MachineProbe) targetFinding {
	unknown := targetFindingVerdict{value: wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictUnknown}}
	available := targetFindingVerdict{value: wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictAvailable}}
	// The configured directory decides this even before a probe completes.
	machineID, configured := core.TargetMachineID(target, config.Machines)
	if bare, ok := target.(core.TargetTemplateSshBare); ok {
		machine, found := config.Machines[machineID].(core.MachineSsh)
		if !configured || !found {
			machine = core.MachineSsh{SSH: bare.SSH, WorkspacePrefix: bare.WorkspacePrefix}
			machineID = core.MachineID(id)
		}
		if err := machine.WorkspacePrefixError(machineID); err != nil {
			finding := targetFindingReason(l10n.Current().Reason(err))
			finding.browserReason = browserWorkspaceReason()
			return finding
		}
	}
	if report == nil {
		return unknown
	}
	if probed, found := report.Targets[id]; !found || !reflect.DeepEqual(probed, target) {
		return unknown
	}
	kind := core.RuntimeKindName(target)
	_, localEngine := targets.LocalEngineCommand(target)
	switch {
	case isLocalBare(target):
		return available
	case localEngine:
		for index := range report.Local {
			runtimeProbe := &report.Local[index]
			if runtimeProbe.Kind.Name() != kind {
				continue
			}
			if runtimeProbe.Usable() {
				return available
			}
			if runtimeProbe.Remediation != nil {
				return targetFindingReason(fmt.Sprintf("%s %s", strings.TrimSpace(runtimeProbe.Detail), *runtimeProbe.Remediation))
			}
			return targetFindingReason(runtimeProbe.Detail)
		}
		return unknown
	default:
		if !configured {
			return unknown
		}
		probe, found := machines[string(machineID)]
		if !found {
			return unknown
		}
		switch outcome := probe.Outcome.(type) {
		case setup.MachineProbeOutcomeUnreachable:
			return targetFindingUnreachable{
				machine:         string(probe.MachineID),
				detail:          outcome.Detail,
				remediation:     outcome.Remediation,
				answeredNothing: outcome.AnsweredNothing,
			}
		case setup.MachineProbeOutcomeAnswered:
			for index := range outcome.Value {
				runtimeProbe := &outcome.Value[index]
				if runtimeProbe.Kind.Name() != kind {
					continue
				}
				if runtimeProbe.Usable() {
					return available
				}
				remediation := ""
				if runtimeProbe.Remediation != nil {
					remediation = *runtimeProbe.Remediation
				}
				return targetFindingReason(sentence(runtimeProbe.Detail, remediation))
			}
			return unknown
		default:
			panic(fmt.Sprintf("unknown machine probe outcome %T", outcome))
		}
	}
}

func sshFailure(machine *string, answeredNothing bool) string {
	switch {
	case machine != nil && answeredNothing:
		return *machine + " did not answer"
	case machine != nil:
		return "SSH to " + *machine + " failed"
	case answeredNothing:
		return "it did not answer"
	default:
		return "its SSH check failed"
	}
}

// Keep the configured path out of the browser's availability feed.
func browserWorkspaceReason() string {
	return l10n.T("This workspace directory cannot be used. Change it in Settings › Machines.")
}

// Explain why a machine has no runtime, keeping probe details private.
func machineFinding(probe setup.MachineProbe) (string, wiretypes.AvailabilityNote) {
	name := string(probe.MachineID)
	runtimeNote := func(text string) wiretypes.AvailabilityNote {
		return wiretypes.AvailabilityNote{Text: text, Full: text + " Verify it in Settings › Runtimes."}
	}
	probe, workspaceBlocked := probe.WithMachineSettings()
	switch outcome := probe.Outcome.(type) {
	case setup.MachineProbeOutcomeUnreachable:
		note := runtimeNote(sshFailure(&name, outcome.AnsweredNothing) + ".")
		note.Routine = outcome.AnsweredNothing
		return sentence(
			fmt.Sprintf("%s. %s", sshFailure(nil, outcome.AnsweredNothing), strings.TrimSpace(outcome.Detail)),
			outcome.Remediation,
		), note
	case setup.MachineProbeOutcomeAnswered:
		note := runtimeNote(fmt.Sprintf("Machine %s has no configured runtime.", name))
		if runtimes := probe.Runtimes(); len(runtimes) != 0 {
			ids := make([]string, len(runtimes))
			for index, runtimeEntry := range runtimes {
				ids[index] = runtimeEntry.ID
			}
			return fmt.Sprintf("it can run %s; choose Detect runtimes in Settings › Runtimes to add them.", strings.Join(ids, ", ")), note
		}
		if workspaceBlocked {
			text := name + ": " + browserWorkspaceReason()
			note = wiretypes.AvailabilityNote{Text: text, Full: text}
		}
		reason := "it can run none."
		for rejected := range probe.Rejected() {
			remediation := ""
			if rejected.Remediation != nil {
				remediation = *rejected.Remediation
			}
			reason += " " + sentence(fmt.Sprintf("%s: %s", rejected.Kind.Label(), strings.TrimSpace(rejected.Detail)), remediation)
		}
		return reason, note
	default:
		panic(fmt.Sprintf("unknown machine probe outcome %T", outcome))
	}
}

// `text` as a sentence, followed by `then` as another.
func sentence(text string, then string) string {
	result := strings.TrimSpace(text)
	if !strings.HasSuffix(result, ".") {
		result += "."
	}
	then = strings.TrimSpace(then)
	if then != "" {
		result += " " + then
		if !strings.HasSuffix(result, ".") {
			result += "."
		}
	}
	return result
}
