// What one machine answered when it was asked what it can run, for the
// Settings page of that machine, in the terminal and the web viewer alike.
//
// A machine is only useful through its runtimes, so the first thing a person
// who has just typed its SSH destination wants to know is whether it answers
// and what it runs. The question is the probe Detect runtimes makes; these
// functions apply its answer to a settings draft and say what it means.

package client

import (
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// MachineTestAction is the settings action that asks the machine whose page
// is open what it can run.
const MachineTestAction = "machine.test"

// MachineOfPage is the SSH machine whose page path is, with its id, when the
// draft holds one with a host to connect to.
func MachineOfPage(draft any, path []string) (core.MachineID, core.MachineSsh, bool) {
	if len(path) != 2 || path[0] != "machines" || path[1] == core.LocalMachineID {
		return "", core.MachineSsh{}, false
	}
	id, err := core.NewMachineID(path[1])
	if err != nil {
		return "", core.MachineSsh{}, false
	}
	encoded, err := jsonvalue.Marshal(settingsPath(draft, "machines", path[1]))
	if err != nil {
		return "", core.MachineSsh{}, false
	}
	machine, err := core.UnmarshalMachineJSON(encoded)
	if err != nil {
		return "", core.MachineSsh{}, false
	}
	ssh, ok := machine.(core.MachineSsh)
	return id, ssh, ok && ssh.SSH.Host != ""
}

// MachineRuntimeIDs lists the draft's runtimes to report for this machine.
// A saved Bare entry may still be waiting for a usable workspace directory.
func MachineRuntimeIDs(draft any, machineID string) []string {
	id, ssh, ok := MachineOfPage(draft, []string{"machines", machineID})
	blockedBare := ok && ssh.WorkspacePrefixError(id) != nil
	var ids []string
	if targets, ok := settingsObject(settingsGet(draft, "targets")); ok {
		for _, member := range targets {
			if machine, _ := settingsString(settingsGet(member.Value, "machine")); machine == machineID {
				if blockedBare && settingsGet(member.Value, "kind") == "bare" {
					continue
				}
				ids = append(ids, member.Key)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// AddProbedRuntimes adds to draft the runtimes probe found on its machine
// that the machine does not run yet, and returns their ids. current is the
// draft as a configuration, and gains them too, so a next machine is decided
// against what this one added. A probe that did not answer, or that answered
// for a connection the draft no longer has, adds nothing.
//
// An answer is about the connection it was asked over. Settings that are not
// the connection (the workspace directory, the build cache) may change while
// the machine answers; the runtimes are stored as running on the machine and
// take those from it, so the answer still applies.
func AddProbedRuntimes(draft *any, current *core.Config, probe *wiretypes.MachineRuntimeProbe) ([]string, error) {
	projected, ok := settingsHere().probeForDraft(draft, current, probe)
	if !ok {
		return nil, nil
	}
	return addProjectedRuntimes(draft, current, projected)
}

// Keep the host answer reusable across edits. Only the copy for this draft
// knows whether Bare can use the current workspace directory.
func (s SettingsText) probeForDraft(draft *any, current *core.Config, original *wiretypes.MachineRuntimeProbe) (wiretypes.MachineRuntimeProbe, bool) {
	probe := *original
	asked, ssh := probe.Machine.(core.MachineSsh)
	if !ssh {
		return probe, true
	}
	now, ok := current.Machines[probe.MachineID].(core.MachineSsh)
	if !ok || !core.SSHConnectionEqual(now.SSH, asked.SSH) {
		return wiretypes.MachineRuntimeProbe{}, false
	}
	probe.Machine = now
	host, ok := probe.Finding.(wiretypes.MachineFindingAnswered)
	if !ok {
		return probe, true
	}
	answer := host
	answer.WindowsRecorded = false
	answer.Runtimes = nil
	answer.Rejected = slices.Clip(answer.Rejected)
	for _, candidate := range host.Runtimes {
		if bare, ok := candidate.Second.(core.TargetTemplateSshBare); ok {
			var err error
			promoting := bare.SSH.Os.IsWindows() && now.SSH.Os.IsPosix()
			if promoting {
				var changed bool
				*current, changed, err = current.WithDetectedWindows(probe.MachineID, asked.SSH)
				if changed {
					now = current.Machines[probe.MachineID].(core.MachineSsh)
					probe.Machine = now
					// Settings keeps the answer under the connection it just recorded.
					original.Machine = now
					answer.WindowsRecorded = true
					settingsIndexMut(draft, []any{"machines", probe.MachineID.String(), "os"}, func(v *any) { *v = "windows" })
				}
			} else {
				err = now.WorkspacePrefixError(probe.MachineID)
			}
			if err != nil {
				answer.Rejected = append(answer.Rejected, wiretypes.RejectedRuntime{
					Kind: "bare", Label: "Bare", Detail: s.loc.Reason(err), Blocks: promoting,
				})
				if promoting {
					original.Finding = answer
				}
				continue
			}
			bare.WorkspacePrefix = now.WorkspacePrefix
			candidate.Second = bare
		}
		answer.Runtimes = append(answer.Runtimes, candidate)
	}
	if host.WindowsRecorded != answer.WindowsRecorded {
		host.WindowsRecorded = answer.WindowsRecorded
		original.Finding = host
	}
	probe.Finding = answer
	return probe, true
}

func addProjectedRuntimes(draft *any, current *core.Config, probe wiretypes.MachineRuntimeProbe) ([]string, error) {
	answered, ok := probe.Finding.(wiretypes.MachineFindingAnswered)
	if !ok {
		return nil, nil
	}
	additions := current.MachineRuntimeAdditions(probe.MachineID, probe.Machine,
		func(yield func(string, core.TargetTemplate) bool) {
			for _, runtime := range answered.Runtimes {
				if !yield(runtime.First, runtime.Second) {
					return
				}
			}
		})
	if len(additions) == 0 {
		return nil, nil
	}
	if current.Targets == nil {
		current.Targets = map[string]core.TargetTemplate{}
	}
	maps.Copy(current.Targets, additions)
	// Stored against the draft's own machines, so each runtime names the
	// machine it was found on.
	stored := core.DefaultConfig()
	stored.Machines = maps.Clone(current.Machines)
	stored.Targets = additions
	value, err := wiretypes.SettingsToValue(stored)
	if err != nil {
		return nil, err
	}
	object, ok := (*draft).(jsonvalue.Object)
	if !ok {
		return nil, settingsError("a settings draft must be an object")
	}
	targets, _ := settingsObject(settingsGet(object, "targets"))
	if targets == nil {
		targets = jsonvalue.Object{}
	}
	var added []string
	if entries, ok := settingsObject(settingsGet(value, "targets")); ok {
		for _, member := range entries {
			targets.Set(member.Key, member.Value)
			added = append(added, member.Key)
		}
	}
	object.Set("targets", targets)
	*draft = object
	root := []string{}
	Expand(draft, &root)
	return added, nil
}

// MachineAnswer is what a machine's page says about what the machine
// answered: a headline, whether it reports a problem, and lines that follow.
type MachineAnswer struct {
	Headline string
	Warning  bool
	Details  []string
}

// Text is the answer as one paragraph.
func (a MachineAnswer) Text() string {
	return strings.Join(append([]string{a.Headline}, a.Details...), " ")
}

// DescribeMachineAnswer says what finding means for the machine called
// name. runtimes are the runtimes the draft now has on it, and added whether
// this answer added them.
func DescribeMachineAnswer(name string, finding wiretypes.MachineFinding, runtimes []string, added bool) MachineAnswer {
	return settingsHere().DescribeMachineAnswer(name, finding, runtimes, added)
}

// DescribeMachineAnswer is DescribeMachineAnswer in s's language.
func (s SettingsText) DescribeMachineAnswer(name string, finding wiretypes.MachineFinding, runtimes []string, added bool) MachineAnswer {
	switch finding := finding.(type) {
	case wiretypes.MachineFindingUnreachable:
		return MachineAnswer{Headline: s.UnreachableMachineSentence(name, finding), Warning: true}
	case wiretypes.MachineFindingAnswered:
		var answer MachineAnswer
		list := strings.Join(runtimes, ", ")
		switch {
		case list == "" && len(finding.Runtimes) != 0:
			answer = MachineAnswer{Headline: s.loc.F("%s answered. No usable runtime is configured. Check the settings and test again.", name), Warning: true}
		case list == "":
			answer = MachineAnswer{Headline: s.loc.F("%s answered, but nothing on it can run a session.", name), Warning: true}
		case added:
			answer.Headline = s.loc.F("%s answered. Added its runtimes: %s. Save to use them.", name, list)
		default:
			answer.Headline = s.loc.F("%s answered. Its runtimes: %s.", name, list)
		}
		answer.Details = s.rejectedRuntimeDetails(finding.Rejected, list != "")
		if finding.WindowsRecorded {
			answer.Details = append([]string{s.windowsRecordedNotice(name)}, answer.Details...)
		}
		if slices.ContainsFunc(finding.Rejected, func(runtime wiretypes.RejectedRuntime) bool { return runtime.Blocks }) {
			answer.Warning = true
		}
		return answer
	default:
		return MachineAnswer{Headline: s.loc.F("Asking %s what it can run…", name)}
	}
}

// rejectedRuntimeDetails is what a machine's page says about the runtimes it
// answered it cannot run. A machine with nothing to run gets each reason and
// fix, because one of them is what stands between it and a session. One that
// runs something gets the names of what it could not run, leaving out what
// its platform cannot run at all, such as Apple container on Linux: that is
// no fault, and a full preflight failure would bury the line that says what
// was found. Detect runtimes keeps every reason.
func (s SettingsText) rejectedRuntimeDetails(rejected []wiretypes.RejectedRuntime, runsSomething bool) []string {
	if runsSomething {
		var lines, labels []string
		for _, runtime := range rejected {
			switch {
			case runtime.Blocks:
				lines = append(lines, s.rejectedRuntimeLine(runtime))
			case !runtime.Unsupported:
				labels = append(labels, runtime.Label)
			}
		}
		if len(labels) != 0 {
			lines = append(lines, s.loc.F("Not available there: %s. Detect runtimes on the Runtimes page says why.", strings.Join(labels, ", ")))
		}
		return lines
	}
	var lines []string
	for _, runtime := range rejected {
		lines = append(lines, s.rejectedRuntimeLine(runtime))
	}
	return lines
}

// rejectedRuntimeLine is why the machine cannot run runtime, and the fix.
func (s SettingsText) rejectedRuntimeLine(runtime wiretypes.RejectedRuntime) string {
	remediation := ""
	if runtime.Remediation != nil {
		remediation = *runtime.Remediation
	}
	// A detail that names its runtime needs no label before it.
	detail := strings.TrimSpace(runtime.Detail)
	if !strings.HasPrefix(detail, runtime.Label) {
		detail = s.loc.F("%s: %s", runtime.Label, detail)
	}
	return settingsSentence(detail, remediation)
}

// UnreachableMachineSentence is why a machine called name did not answer
// and what to do about it.
func UnreachableMachineSentence(name string, finding wiretypes.MachineFindingUnreachable) string {
	return settingsHere().UnreachableMachineSentence(name, finding)
}

// UnreachableMachineSentence is UnreachableMachineSentence in s's language.
// What the machine reported is quoted as it came.
func (s SettingsText) UnreachableMachineSentence(name string, finding wiretypes.MachineFindingUnreachable) string {
	failure := s.loc.F("SSH to %s failed", name)
	if finding.AnsweredNothing {
		failure = s.loc.F("%s did not answer", name)
	}
	return settingsSentence(failure+". "+strings.TrimSpace(finding.Detail), finding.Remediation)
}

// MachineLabel is how Settings names a machine to the person: for an SSH
// machine the destination ssh is given, which is what they typed.
func MachineLabel(id string, machine core.Machine) string {
	return settingsHere().MachineLabel(id, machine)
}

// MachineLabel is MachineLabel in s's language.
func (s SettingsText) MachineLabel(id string, machine core.Machine) string {
	switch machine := machine.(type) {
	case core.MachineLocal:
		return s.loc.T("the local machine")
	case core.MachineSsh:
		if machine.SSH.User != nil {
			return *machine.SSH.User + "@" + machine.SSH.Host
		}
		return machine.SSH.Host
	default:
		return id
	}
}

// settingsSentence is text as a sentence, followed by then as another when
// there is one.
func settingsSentence(text string, then string) string {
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

func (s SettingsText) windowsRecordedNotice(name string) string {
	return s.loc.F("Detected Windows on %s and recorded it in the draft. Save to apply the change.", name)
}
