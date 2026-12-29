// Asking one machine what it can run, from its own Settings page.
//
// A machine is only useful through its runtimes, so the first thing a
// person who has just typed its SSH destination wants to know is whether it
// answers and what it runs. The check is the probe Detect runtimes makes,
// for one machine: an answer adds that machine's runtimes to the draft, and
// a failure says why and what to do about it, on the machine's page.

package tui

import (
	"slices"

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
	return check, ok && core.SSHConnectionEqual(machine.SSH, check.ssh)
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
		notice := l10n.F("Could not check %s: %s", machineID, client.FailureText(err))
		d.notice = &notice
		return
	}
	// The connection was edited while it was asked: the answer is for a
	// host this draft no longer names.
	machine, ok := d.sshMachine(machineID)
	if !asked || !ok || !core.SSHConnectionEqual(machine.SSH, check.ssh) {
		return
	}
	index := slices.IndexFunc(detection.Machines, func(probe wiretypes.MachineRuntimeProbe) bool {
		return probe.MachineID.String() == machineID
	})
	if index < 0 {
		return
	}
	probe := detection.Machines[index]
	var added []string
	if _, answered := probe.Finding.(wiretypes.MachineFindingAnswered); answered {
		current, currentErr := client.ConfigFromDraft(d.draft)
		if currentErr != nil {
			notice := l10n.F("Review the settings draft before checking a machine: %s", currentErr.Error())
			d.notice = &notice
			return
		}
		probe, added, err = client.AddProbedRuntimes(&d.draft, &current, probe)
		if err != nil {
			notice := l10n.F("Could not add the runtimes of %s: %s", machineID, err.Error())
			d.notice = &notice
			return
		}
	}
	d.noteMachineAnswer(probe, added)
}

// noteMachineAnswer keeps what probe's machine answered, and the runtimes
// the answer added, for that machine's page. Detect runtimes asks every
// machine and a machine's own check asks one; both answers are recorded
// here, so the page shows whichever came last. An answer is about a
// connection, so one for a machine whose connection the draft has since
// changed, or that the draft has dropped, is not kept.
func (d *SetupDialog) noteMachineAnswer(probe wiretypes.MachineRuntimeProbe, added []string) {
	machineID := probe.MachineID.String()
	machine, ok := d.sshMachine(machineID)
	asked, isSSH := probe.Machine.(core.MachineSsh)
	if !ok || !isSSH || !core.SSHConnectionEqual(asked.SSH, machine.SSH) {
		return
	}
	if d.machineChecks == nil {
		d.machineChecks = map[string]machineCheck{}
	}
	d.machineChecks[machineID] = machineCheck{ssh: machine.SSH, finding: probe.Finding, added: added}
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
	answer := client.DescribeMachineAnswer(
		client.MachineLabel(machineID, machine),
		check.finding,
		client.MachineRuntimeIDs(d.draft, machineID),
		len(check.added) > 0,
	)
	headline := chat.RawLine(answer.Headline)
	switch {
	case answer.Warning:
		headline = chat.StyledLine(answer.Headline, setupWarning())
	case check.finding == nil:
		headline = chat.StyledLine(answer.Headline, chat.Muted())
	}
	lines := []chat.Line{headline}
	for _, detail := range answer.Details {
		lines = append(lines, chat.StyledLine(detail, chat.Muted()))
	}
	return chat.WrapLines(lines, width)
}
