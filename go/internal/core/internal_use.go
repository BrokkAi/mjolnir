// Explicit consent for Mjolnir's own model inference.
//
// Mjolnir makes some model calls for itself rather than for the session's
// coding agent: the Guardian permission reviewer, handoff and compaction
// summaries, and project-memory merges. A profile must opt in for each
// purpose before its account can be spent on that work.

package core

import "github.com/BrokkAi/mjolnir/go/internal/l10n"

// InternalUsePurpose is one kind of work Mjolnir does with a model account on
// its own behalf.
type InternalUsePurpose string

const (
	InternalUseGuardian   InternalUsePurpose = "guardian"
	InternalUseCompaction InternalUsePurpose = "compaction"
	InternalUseUtility    InternalUsePurpose = "utility"
)

// InternalUsePurposes is every purpose, in display order.
var InternalUsePurposes = [3]InternalUsePurpose{
	InternalUseGuardian, InternalUseCompaction, InternalUseUtility,
}

// Label is the purpose's heading in a sentence, in the interface's language.
func (p InternalUsePurpose) Label() string {
	switch p {
	case InternalUseGuardian:
		return l10n.T("Permission Guardian")
	case InternalUseCompaction:
		return l10n.T("Handoff summaries")
	case InternalUseUtility:
		return l10n.T("Other utility work")
	}
	panic("unclassified internal use purpose " + string(p))
}

// SupportsInternalUse reports whether this harness kind can serve this kind
// of internal inference at all. Claude has no direct utility client; its
// print-mode CLI can summarize a handoff (compaction), so it supports only
// that purpose. OpenCode, Antigravity and mcode cannot serve any internal
// inference.
func (k HarnessKind) SupportsInternalUse(purpose InternalUsePurpose) bool {
	switch purpose {
	case InternalUseGuardian, InternalUseUtility:
		switch k {
		case HarnessKindCodex, HarnessKindKimi, HarnessKindGrok,
			HarnessKindMuse, HarnessKindMuseNative, HarnessKindDsh:
			return true
		case HarnessKindClaude, HarnessKindOpenCode, HarnessKindAntigravity, HarnessKindMcode, HarnessKindCopilot, HarnessKindVibe, HarnessKindRiver:
			return false
		}
		return false
	case InternalUseCompaction:
		switch k {
		case HarnessKindCodex, HarnessKindClaude, HarnessKindKimi, HarnessKindGrok,
			HarnessKindMuse, HarnessKindMuseNative, HarnessKindDsh:
			return true
		case HarnessKindOpenCode, HarnessKindAntigravity, HarnessKindMcode, HarnessKindCopilot, HarnessKindVibe, HarnessKindRiver:
			return false
		}
		return false
	}
	return false
}

// SupportsUtilityModel reports whether a profile's utility_model setting can
// select the model for Mjolnir's own direct inference. Claude's print-mode
// fallback chooses its model from the CLI environment instead.
func (k HarnessKind) SupportsUtilityModel() bool {
	return k.SupportsInternalUse(InternalUseGuardian)
}

// AllowsInternalUse reports whether the profile opts in to Mjolnir spending
// its account on this purpose. All purposes default off.
func (h HarnessProfile) AllowsInternalUse(purpose InternalUsePurpose) bool {
	switch purpose {
	case InternalUseGuardian:
		return h.AllowInternalGuardian
	case InternalUseCompaction:
		return h.AllowInternalCompaction
	case InternalUseUtility:
		return h.AllowInternalUtility
	}
	return false
}

// InternalInferenceUsage is one successful model call Mjolnir made for its
// own work, as the store keeps it for attribution.
type InternalInferenceUsage struct {
	CreatedAtMs       int64
	Purpose           InternalUsePurpose
	ProfileID         string
	Model             string
	SessionID         *string
	InputTokens       uint64
	OutputTokens      uint64
	ThoughtTokens     uint64
	CachedReadTokens  uint64
	CachedWriteTokens uint64
	ElapsedMs         uint64
}
