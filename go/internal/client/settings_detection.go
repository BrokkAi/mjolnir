// What a Detect profiles or Detect runtimes run adds to a settings draft,
// and what it says, in the terminal and the web viewer alike.

package client

import (
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// DetectRuntimesAction is the settings action on the Runtimes page that asks
// this computer and every machine in the draft what they can run.
const DetectRuntimesAction = "targets.detect"

// DetectionMerge is what one detection run did to a draft.
type DetectionMerge struct {
	// Added are the ids of the entries the run added, in the order added.
	Added []string
	// Rejected are the runtimes the run turned down, and each machine that
	// did not answer, with why.
	Rejected []wiretypes.RejectedRuntime
	// FoundAny is whether the run found anything for its section, whether
	// or not the draft already had it.
	FoundAny bool
	// WindowsRecorded lists machines whose OS changed to Windows in the draft.
	WindowsRecorded []string
}

// MergeDetection adds what detection found to draft. current is the draft's
// configuration with its hidden values restored. A run writes only its own
// section: a profiles run cannot add machines and a runtimes run cannot add
// projects. Entries the draft already has are kept as they are, including
// edits made while the run was out. answered, when set, is told what each
// machine probe added and receives the original answer for reuse after edits.
func MergeDetection(
	draft *any,
	current core.Config,
	detection SetupDetection,
	answered func(probe *wiretypes.MachineRuntimeProbe, added []string),
) (DetectionMerge, error) {
	return settingsHere().MergeDetection(draft, current, detection, answered)
}

// MergeDetection is MergeDetection with its labels in s's language.
func (s SettingsText) MergeDetection(
	draft *any,
	current core.Config,
	detection SetupDetection,
	answered func(probe *wiretypes.MachineRuntimeProbe, added []string),
) (DetectionMerge, error) {
	merge := DetectionMerge{Rejected: slices.Clone(detection.RejectedRuntimes)}
	additions := current.SetupAdditions(detection.Config)
	discovered, err := wiretypes.SettingsToValue(additions)
	if err != nil {
		return DetectionMerge{}, err
	}
	section := "profiles"
	if detection.Scope == DetectScopeRuntimes {
		section = "targets"
	}
	object, ok := (*draft).(jsonvalue.Object)
	if !ok {
		return DetectionMerge{}, settingsError("a settings draft must be an object")
	}
	entries, _ := settingsObject(settingsGet(object, section))
	if entries == nil {
		entries = jsonvalue.Object{}
	}
	if found, ok := settingsObject(settingsGet(discovered, section)); ok {
		for _, member := range found {
			if _, listed := entries.Get(member.Key); listed {
				continue
			}
			entries.Set(member.Key, member.Value)
			merge.Added = append(merge.Added, member.Key)
		}
	}
	if len(merge.Added) > 0 {
		object.Set(section, entries)
		*draft = object
	}
	merge.FoundAny = len(detection.Config.Profiles) > 0
	if detection.Scope == DetectScopeRuntimes {
		merge.FoundAny = len(detection.Config.Targets) > 0
		// Each machine's runtimes are decided against the draft as it is
		// now, the same way a probe at startup decides against the file: a
		// kind the machine already runs is not added twice, and a machine
		// whose connection changed while it was probed gets nothing.
		if current.Targets == nil {
			current.Targets = map[string]core.TargetTemplate{}
		}
		maps.Copy(current.Targets, additions.Targets)
		for index := range detection.Machines {
			probe := &detection.Machines[index]
			projected, ok := s.probeForDraft(draft, &current, probe)
			if !ok {
				continue
			}
			finding, isAnswered := projected.Finding.(wiretypes.MachineFindingAnswered)
			if !isAnswered {
				if answered != nil {
					answered(probe, nil)
				}
				// The machine's own reason and fix stay separate fields:
				// each surface shows them apart.
				if unreachable, ok := projected.Finding.(wiretypes.MachineFindingUnreachable); ok {
					remediation := unreachable.Remediation
					merge.Rejected = append(merge.Rejected, wiretypes.RejectedRuntime{
						Label:       probe.MachineID.String(),
						Detail:      unreachable.Detail,
						Remediation: &remediation,
					})
				}
				continue
			}
			if finding.WindowsRecorded {
				merge.WindowsRecorded = append(merge.WindowsRecorded, probe.MachineID.String())
			}
			merge.FoundAny = merge.FoundAny || len(finding.Runtimes) > 0
			for _, runtime := range finding.Rejected {
				runtime.Label = s.loc.F("%s on %s", runtime.Label, probe.MachineID)
				merge.Rejected = append(merge.Rejected, runtime)
			}
			added, err := addProjectedRuntimes(draft, &current, projected)
			if err != nil {
				return DetectionMerge{}, err
			}
			if answered != nil {
				answered(probe, added)
			}
			merge.Added = append(merge.Added, added...)
		}
	}
	root := []string{}
	Expand(draft, &root)
	return merge, nil
}

// DetectionNotice is what a detection run says about merge: what it added or
// why it added nothing, then leftOut, the surface's own sentence about what
// was turned down, then each profile's missing setup from readiness.
func DetectionNotice(scope DetectScope, merge DetectionMerge, readiness map[string]*string, leftOut string) string {
	return settingsHere().DetectionNotice(scope, merge, readiness, leftOut)
}

// DetectionNotice is DetectionNotice in s's language.
func (s SettingsText) DetectionNotice(scope DetectScope, merge DetectionMerge, readiness map[string]*string, leftOut string) string {
	var sentences []string
	for _, id := range merge.WindowsRecorded {
		sentences = append(sentences, s.windowsRecordedNotice(id))
	}
	switch {
	case len(merge.Added) > 0 && scope == DetectScopeProfiles:
		sentences = append(sentences, s.loc.F("Added agent profiles: %s.", strings.Join(merge.Added, ", ")))
	case len(merge.Added) > 0:
		sentences = append(sentences, s.loc.F("Added runtimes: %s.", strings.Join(merge.Added, ", ")))
	case scope == DetectScopeProfiles && !merge.FoundAny:
		sentences = append(sentences, s.loc.F(
			"No coding agent installation was found on this machine. Add a profile, choose "+
				"Sign in, or install %s, sign in to it once, and choose Detect profiles again.",
			core.HarnessKindEveryDisplayNameOr(),
		))
	case scope == DetectScopeProfiles:
		sentences = append(sentences, s.loc.T("Every coding agent found on this machine already has a profile."))
	case !merge.FoundAny:
		sentences = append(sentences, s.loc.T("No usable runtime was found."))
	case len(merge.WindowsRecorded) == 0:
		sentences = append(sentences, s.loc.T("Every usable runtime found is already listed."))
	}
	if leftOut != "" {
		sentences = append(sentences, leftOut)
	}
	if len(merge.Added) > 0 {
		sentences = append(sentences, s.loc.T("Review them, then Save."))
	}
	notice := strings.Join(sentences, " ")
	for _, id := range slices.Sorted(maps.Keys(readiness)) {
		if missing := readiness[id]; missing != nil {
			notice += s.loc.F(" %s: %s", id, *missing)
		}
	}
	return notice
}

// RejectedRuntimeLines are the runtimes a detection run turned down, one
// line each: what, why, and the fix when there is one. A runtime that kind of
// computer cannot run at all, such as Apple container on Linux, has no line:
// there is nothing to fix.
func RejectedRuntimeLines(rejected []wiretypes.RejectedRuntime) []string {
	return settingsHere().RejectedRuntimeLines(rejected)
}

// RejectedRuntimeLines is RejectedRuntimeLines in s's language. Why and the
// fix are quoted as the machine gave them.
func (s SettingsText) RejectedRuntimeLines(rejected []wiretypes.RejectedRuntime) []string {
	lines := make([]string, 0, len(rejected))
	for _, runtime := range rejected {
		if runtime.Unsupported {
			continue
		}
		line := s.loc.F("%s: %s", runtime.Label, strings.TrimSpace(runtime.Detail))
		if runtime.Remediation != nil {
			if fix := strings.TrimSpace(*runtime.Remediation); fix != "" {
				line += s.loc.F(" Fix: %s", fix)
			}
		}
		lines = append(lines, line)
	}
	return lines
}
