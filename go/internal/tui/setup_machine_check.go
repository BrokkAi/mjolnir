// Asking one machine what it can run, from its own Settings page.
//
// A machine is only useful through its runtimes, so the first thing a
// person who has just typed its SSH destination wants to know is whether it
// answers and what it runs. The check is the probe Detect runtimes makes,
// for one machine: an answer adds that machine's runtimes to the draft, and
// a failure says why and what to do about it, on the machine's page.

package tui

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// machineCheck is what one machine answered when this Settings last asked
// it what it runs.
type machineCheck struct {
	// ssh is the connection that was asked. An answer says nothing about a
	// connection edited since, so it is shown only while the draft still
	// has this one.
	ssh core.SshConnection
	// finding is the answer, nil while the check is in flight.
	finding MachineFinding
	// added are the runtimes the answer added to the draft.
	added []string
}

// sshMachine is machineID's SSH connection, when the draft holds an SSH
// machine of that id with a host to connect to.
func (d *SetupDialog) sshMachine(machineID string) (core.MachineSsh, bool) {
	machine, ok := d.machine(machineID)
	if !ok {
		return core.MachineSsh{}, false
	}
	ssh, ok := machine.(core.MachineSsh)
	return ssh, ok && ssh.SSH.Host != ""
}

// machinePage is the machine whose own page is open.
func (d *SetupDialog) machinePage() (string, bool) {
	if len(d.path) != 2 || d.path[0] != "machines" {
		return "", false
	}
	return d.path[1], true
}

// currentMachineCheck is the last check of machineID, when it is for the
// connection the draft has now.
func (d *SetupDialog) currentMachineCheck(machineID string) (machineCheck, bool) {
	check, ok := d.machineChecks[machineID]
	if !ok {
		return machineCheck{}, false
	}
	machine, ok := d.sshMachine(machineID)
	return check, ok && reflect.DeepEqual(machine.SSH, check.ssh)
}

// machineUnreachable is the failure of machineID's last check, when it is
// for the connection the draft has now.
func (d *SetupDialog) machineUnreachable(machineID string) (wiretypes.MachineFindingUnreachable, bool) {
	check, ok := d.currentMachineCheck(machineID)
	if !ok {
		return wiretypes.MachineFindingUnreachable{}, false
	}
	unreachable, ok := check.finding.(wiretypes.MachineFindingUnreachable)
	return unreachable, ok
}

// beginMachineCheck asks machineID what it can run. One detection runs at a
// time, so it starts nothing while another is in flight or a save is.
func (d *SetupDialog) beginMachineCheck(machineID string) DashboardAction {
	machine, ok := d.sshMachine(machineID)
	id, err := core.NewMachineID(machineID)
	if !ok || err != nil || d.discovering || d.saving {
		return DashboardActionNone{}
	}
	d.discovering = true
	d.checkingMachine = &machineID
	if d.machineChecks == nil {
		d.machineChecks = map[string]machineCheck{}
	}
	d.machineChecks[machineID] = machineCheck{ssh: machine.SSH}
	return DashboardActionDiscoverSetup{
		Generation: d.generation,
		Scope:      DetectScopeRuntimes,
		Machines:   []wiretypes.DaemonPair[core.MachineID, core.Machine]{{First: id, Second: machine}},
	}
}

// machineChecked applies the answer to machineID's check: its runtimes are
// added to the draft, and what it said is kept for its page. Only that
// machine's runtimes are written; what the same run found on this computer
// belongs to Detect runtimes.
func (d *SetupDialog) machineChecked(machineID string, detection SetupDetection, err error) {
	check, asked := d.machineChecks[machineID]
	delete(d.machineChecks, machineID)
	if err != nil {
		notice := l10n.F("Could not check %s: %s", machineID, err.Error())
		d.notice = &notice
		return
	}
	// The connection was edited while it was asked: the answer is for a
	// host this draft no longer names.
	machine, ok := d.sshMachine(machineID)
	if !asked || !ok || !reflect.DeepEqual(machine.SSH, check.ssh) {
		return
	}
	index := slices.IndexFunc(detection.Machines, func(probe wiretypes.MachineRuntimeProbe) bool {
		return probe.MachineID.String() == machineID
	})
	if index < 0 {
		return
	}
	probe := &detection.Machines[index]
	var added []string
	if _, answered := probe.Finding.(wiretypes.MachineFindingAnswered); answered {
		current, currentErr := client.ConfigFromDraft(d.draft)
		if currentErr != nil {
			notice := l10n.F("Review the settings draft before checking a machine: %s", currentErr.Error())
			d.notice = &notice
			return
		}
		added = d.addProbedRuntimes(&current, probe)
		root := []string{}
		client.Expand(&d.draft, &root)
	}
	d.noteMachineAnswer(probe, added)
}

// noteMachineAnswer keeps what probe's machine answered, and the runtimes
// the answer added, for that machine's page. Detect runtimes asks every
// machine and a machine's own check asks one; both answers are recorded
// here, so the page shows whichever came last. An answer for a machine the
// draft has since changed or dropped is not kept.
func (d *SetupDialog) noteMachineAnswer(probe *wiretypes.MachineRuntimeProbe, added []string) {
	machineID := probe.MachineID.String()
	machine, ok := d.sshMachine(machineID)
	if !ok || !setupMachineEqual(probe.Machine, machine) {
		return
	}
	if d.machineChecks == nil {
		d.machineChecks = map[string]machineCheck{}
	}
	d.machineChecks[machineID] = machineCheck{ssh: machine.SSH, finding: probe.Finding, added: added}
}

// machineRuntimeIDs is the runtimes the draft has on machineID, in id order.
func (d *SetupDialog) machineRuntimeIDs(machineID string) []string {
	var ids []string
	if targets, ok := setupValueObject(setupValueGet(d.draft, "targets")); ok {
		for _, member := range targets {
			if setupValueEqual(setupValueGet(member.Value, "machine"), machineID) {
				ids = append(ids, member.Key)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// unreachableSentence is why a machine's check failed and what to do about
// it, as sentences that follow its name.
func unreachableSentence(name string, finding wiretypes.MachineFindingUnreachable) string {
	failure := l10n.F("SSH to %s failed", name)
	if finding.AnsweredNothing {
		failure = l10n.F("%s did not answer", name)
	}
	return setupSentence(fmt.Sprintf("%s. %s", failure, strings.TrimSpace(finding.Detail)), finding.Remediation)
}

// setupSentence is text as a sentence, followed by then as another when
// there is one.
func setupSentence(text string, then string) string {
	result := strings.TrimSpace(text)
	if !strings.HasSuffix(result, ".") {
		result += "."
	}
	if then = strings.TrimSpace(then); then != "" {
		result += " " + then
		if !strings.HasSuffix(result, ".") {
			result += "."
		}
	}
	return result
}

// rejectedRuntimeLines is what a machine's page says about the runtimes it
// answered it cannot run. A machine with nothing to run gets each reason and
// fix, because one of them is what stands between it and a session. One
// that runs something gets their names only: an engine that is simply not
// installed there is no fault, and its full preflight failure would bury the
// line that says what was found. Detect runtimes keeps every reason.
func rejectedRuntimeLines(rejected []wiretypes.RejectedRuntime, runsSomething bool) []chat.Line {
	if len(rejected) == 0 {
		return nil
	}
	if runsSomething {
		labels := make([]string, 0, len(rejected))
		for _, runtime := range rejected {
			labels = append(labels, runtime.Label)
		}
		return []chat.Line{chat.StyledLine(
			l10n.F("Not usable there: %s. Detect runtimes on the Runtimes page says why.", strings.Join(labels, ", ")),
			chat.Muted(),
		)}
	}
	var lines []chat.Line
	for _, runtime := range rejected {
		remediation := ""
		if runtime.Remediation != nil {
			remediation = *runtime.Remediation
		}
		// A detail that names its runtime needs no label before it.
		detail := strings.TrimSpace(runtime.Detail)
		if !strings.HasPrefix(detail, runtime.Label) {
			detail = l10n.F("%s: %s", runtime.Label, detail)
		}
		lines = append(lines, chat.StyledLine(setupSentence(detail, remediation), chat.Muted()))
	}
	return lines
}

// machineCheckLines is what the open machine page says about its last
// check: that it is being asked, what it runs, or why it did not answer.
// It is drawn on the page, under the settings, and not as the dialog's
// notice: it is about this machine for as long as its connection stays the
// same, and the notice is free for whatever is said next.
func (d *SetupDialog) machineCheckLines(width int) []chat.Line {
	machineID, ok := d.machinePage()
	if !ok {
		return nil
	}
	check, ok := d.currentMachineCheck(machineID)
	if !ok {
		return nil
	}
	machine, _ := d.machine(machineID)
	name := machineHostLabel(machineID, machine)
	var lines []chat.Line
	switch finding := check.finding.(type) {
	case nil:
		lines = append(lines, chat.StyledLine(l10n.F("Asking %s what it can run…", name), chat.Muted()))
	case wiretypes.MachineFindingUnreachable:
		lines = append(lines, chat.StyledLine(unreachableSentence(name, finding), setupWarning()))
	case wiretypes.MachineFindingAnswered:
		runtimes := strings.Join(d.machineRuntimeIDs(machineID), ", ")
		switch {
		case runtimes == "":
			lines = append(lines, chat.StyledLine(l10n.F("%s answered, but nothing on it can run a session.", name), setupWarning()))
		case len(check.added) > 0:
			lines = append(lines, chat.RawLine(l10n.F("%s answered. Added its runtimes: %s. Save to use them.", name, runtimes)))
		default:
			lines = append(lines, chat.RawLine(l10n.F("%s answered. Its runtimes: %s.", name, runtimes)))
		}
		lines = append(lines, rejectedRuntimeLines(finding.Rejected, runtimes != "")...)
	}
	return chat.WrapLines(lines, width)
}
