// Port of mj-core/src/profile_capabilities.rs.

// Read-only publications from the daemon's single capability cache.

package core

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// CapabilityStateKind is the variant of a CapabilityState. The zero value is
// Pending, the default.
type CapabilityStateKind int

const (
	CapabilityStatePending CapabilityStateKind = iota
	CapabilityStateReady
	CapabilityStateFailed
)

// CapabilityState is Rust's `CapabilityState<T>`, adjacently tagged as
// {"status": "pending"|"ready"|"failed", "value": ...}. Value is set only
// for Ready and Error only for Failed.
type CapabilityState[T any] struct {
	Kind  CapabilityStateKind
	Value T
	Error string
}

func (s CapabilityState[T]) MarshalJSON() ([]byte, error) {
	switch s.Kind {
	case CapabilityStatePending:
		return []byte(`{"status":"pending"}`), nil
	case CapabilityStateReady:
		return json.Marshal(struct {
			Status string `json:"status"`
			Value  T      `json:"value"`
		}{"ready", s.Value})
	case CapabilityStateFailed:
		return json.Marshal(struct {
			Status string `json:"status"`
			Value  string `json:"value"`
		}{"failed", s.Error})
	}
	return nil, fmt.Errorf("invalid capability state %d", int(s.Kind))
}

func (s *CapabilityState[T]) UnmarshalJSON(data []byte) error {
	var wire struct {
		Status *string         `json:"status"`
		Value  json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Status == nil {
		return fmt.Errorf("missing field `status`")
	}
	switch *wire.Status {
	case "pending":
		*s = CapabilityState[T]{Kind: CapabilityStatePending}
	case "ready":
		if wire.Value == nil {
			return fmt.Errorf("missing field `value`")
		}
		var value T
		if err := json.Unmarshal(wire.Value, &value); err != nil {
			return err
		}
		*s = CapabilityState[T]{Kind: CapabilityStateReady, Value: value}
	case "failed":
		if wire.Value == nil {
			return fmt.Errorf("missing field `value`")
		}
		var message string
		if err := json.Unmarshal(wire.Value, &message); err != nil {
			return err
		}
		*s = CapabilityState[T]{Kind: CapabilityStateFailed, Error: message}
	default:
		return fmt.Errorf("unknown variant `%s`, expected one of `pending`, `ready`, `failed`", *wire.Status)
	}
	return nil
}

type ProfileCapabilities struct {
	Choices CapabilityState[ProfileConfig]                    `json:"choices"`
	Efforts map[string]CapabilityState[[]SessionConfigChoice] `json:"efforts"`
}

func (c ProfileCapabilities) MarshalJSON() ([]byte, error) {
	type plain ProfileCapabilities
	value := plain(c)
	value.Efforts = workerLaunchNonNilMap(value.Efforts)
	return json.Marshal(value)
}

// ProfileCapabilitiesSnapshot: entries are keyed by opaque
// configured-installation identities. This also lets unsaved drafts share
// entries without changing the live profile list.
type ProfileCapabilitiesSnapshot struct {
	Profiles map[string]ProfileCapabilities `json:"profiles"`
}

func (s ProfileCapabilitiesSnapshot) MarshalJSON() ([]byte, error) {
	type plain ProfileCapabilitiesSnapshot
	value := plain(s)
	value.Profiles = workerLaunchNonNilMap(value.Profiles)
	return json.Marshal(value)
}

// ProfileCapabilitiesView binds a snapshot to the keys of the config it describes.
type ProfileCapabilitiesView struct {
	Snapshot *ProfileCapabilitiesSnapshot
	Config   *Config
	Keys     map[string]string
}

// Entry resolves a profile only through an explicitly bound key.
func (v ProfileCapabilitiesView) Entry(id string) (ProfileCapabilities, bool) {
	key, ok := v.Keys[id]
	if !ok || key == "" || v.Snapshot == nil {
		return ProfileCapabilities{}, false
	}
	entry, ok := v.Snapshot.Profiles[key]
	return entry, ok
}

// DaemonCapabilityKeys mints profile keys from a daemon-resolved config.
func DaemonCapabilityKeys(config *Config) map[string]string {
	keys := make(map[string]string)
	for id, profile := range config.EnabledProfiles() {
		keys[id] = profile.CapabilitiesKey(id)
	}
	return keys
}

// CarryCapabilityKeys retains keys whose saved discovery inputs still match.
// Inherited names belong to the daemon's environment, not the draft.
func CarryCapabilityKeys(from *Config, keys map[string]string, to *Config) map[string]string {
	carried := make(map[string]string)
	if from == nil || to == nil {
		return carried
	}
	for id, next := range to.EnabledProfiles() {
		previous, ok := from.EnabledProfile(id)
		key := keys[id]
		if !ok || key == "" {
			continue
		}
		oldInputs, newInputs := previous.DiscoveryInputs(), next.DiscoveryInputs()
		oldInputs.InheritedEnvironment = nil
		newInputs.InheritedEnvironment = nil
		if reflect.DeepEqual(oldInputs, newInputs) {
			carried[id] = key
		}
	}
	return carried
}

// DaemonCapabilitiesView binds a daemon-resolved configuration to its keys.
func DaemonCapabilitiesView(snapshot *ProfileCapabilitiesSnapshot, config *Config) ProfileCapabilitiesView {
	return ProfileCapabilitiesView{Snapshot: snapshot, Config: config, Keys: DaemonCapabilityKeys(config)}
}

// ProfileChangeKind is the profile edit that withdrew a configured model or
// effort.
type ProfileChangeKind int

const (
	ProfileChangeKindDisabled ProfileChangeKind = iota
	ProfileChangeKindRemoved
	ProfileChangeKindRestricted
)

// ProfileChange is one profile an orphaning edit touched, and how.
type ProfileChange struct {
	ID   string
	Kind ProfileChangeKind
}

type OrphanedModelUse struct {
	Profiles []ProfileChange
	// Section is the Settings page that still selects the model.
	Section l10n.Message
	Harness *HarnessKind
	Model   string
	Effort  *string
}

func (u *OrphanedModelUse) selection() l10n.Message {
	model := FormatHarnessModelLabel(u.Model, u.Harness)
	if u.Effort != nil {
		return l10n.Msg("\"%s\" (effort \"%s\")", model, *u.Effort)
	}
	return l10n.Msg("\"%s\"", model)
}

// OrphanedModelUsesRefusal explains which profile edits must be accompanied
// by model selection edits. orphaned must not be empty.
func OrphanedModelUsesRefusal(orphaned []OrphanedModelUse) Refusal {
	profiles := map[string]ProfileChangeKind{}
	for _, use := range orphaned {
		for _, change := range use.Profiles {
			profiles[change.ID] = change.Kind
		}
	}
	var changes []any
	for _, id := range sortedKeys(profiles) {
		var change l10n.Message
		switch profiles[id] {
		case ProfileChangeKindDisabled:
			change = l10n.Msg("disable profile \"%s\"", id)
		case ProfileChangeKindRemoved:
			change = l10n.Msg("remove profile \"%s\"", id)
		case ProfileChangeKindRestricted:
			change = l10n.Msg("restrict models on profile \"%s\"", id)
		default:
			panic(fmt.Sprintf("unclassified profile change kind %v", profiles[id]))
		}
		changes = append(changes, change)
	}
	uses := make([]any, 0, len(orphaned))
	for index := range orphaned {
		use := &orphaned[index]
		if use.Effort != nil {
			uses = append(uses, l10n.Msg("model %s is still used by %s and no other enabled profile offers that effort",
				use.selection(), use.Section))
			continue
		}
		uses = append(uses, l10n.Msg("model %s is still used by %s and no other enabled profile offers it",
			use.selection(), use.Section))
	}
	remedy := l10n.Msg("Update these selections or keep profiles offering them enabled.")
	if len(orphaned) == 1 && orphaned[0].Effort == nil {
		remedy = l10n.Msg("Remove it there or keep a profile offering it enabled.")
	}
	return RefusalPreconditionf("Cannot %s: %s. %s",
		listWords("%s and %s", changes), listWords("%s; %s", uses), remedy)
}

// FormatOrphanedModelUsesNotice is a short, actionable warning while a
// Settings draft is still being edited.
func FormatOrphanedModelUsesNotice(loc l10n.Localizer, orphaned []OrphanedModelUse) *string {
	if len(orphaned) == 0 {
		return nil
	}
	uses := make([]any, 0, len(orphaned))
	for index := range orphaned {
		uses = append(uses, l10n.Msg("%s from %s", orphaned[index].selection(), orphaned[index].Section))
	}
	notice := l10n.Msg("Remove %s before saving.", listWords("%s; %s", uses)).In(loc)
	return &notice
}

// offerBroadened is whether after offers a model before withheld: a wider
// or cleared allow-list, or a narrower set of excluded scopes.
func offerBroadened(before, after *ModelOffer) bool {
	return (len(before.Models) != 0 &&
		(len(after.Models) == 0 || slices.ContainsFunc(after.Models, func(model string) bool {
			return !slices.Contains(before.Models, model)
		}))) ||
		slices.ContainsFunc(before.ExcludedScopes, func(scope string) bool {
			return !slices.Contains(after.ExcludedScopes, scope)
		})
}

func modelOffersEqual(left, right ModelOffer) bool {
	return slices.Equal(left.Models, right.Models) && slices.Equal(left.ExcludedScopes, right.ExcludedScopes)
}

// OrphanedModelUses proves a profile edit withdraws a configured selection.
// Unknown discovery never proves absence.
func OrphanedModelUses(beforeView, afterView ProfileCapabilitiesView) []OrphanedModelUse {
	before, after := beforeView.Config, afterView.Config
	type changedProfile struct {
		id      string
		profile HarnessProfile
		kind    ProfileChangeKind
	}
	var changed []changedProfile
	for id, profile := range before.EnabledProfiles() {
		next, ok := after.Profiles[id]
		var kind ProfileChangeKind
		switch {
		case !ok:
			kind = ProfileChangeKindRemoved
		case !next.Enabled:
			kind = ProfileChangeKindDisabled
		case next.Kind != profile.Kind:
			kind = ProfileChangeKindRemoved
		case !modelOffersEqual(next.ModelOffer(), profile.ModelOffer()):
			kind = ProfileChangeKindRestricted
		default:
			continue
		}
		changed = append(changed, changedProfile{id: id, profile: profile, kind: kind})
	}
	if len(changed) == 0 {
		return []OrphanedModelUse{}
	}
	type remainingEntry struct {
		harness HarnessKind
		entry   *ProfileCapabilities
	}
	// EnabledProfiles walks in id order already (Rust sorts here). Offers can
	// change without changing the discovery key, so apply the draft's offer to
	// ready entries while retaining efforts by launch value.
	var remaining []remainingEntry
	for id, profile := range after.EnabledProfiles() {
		if previous, found := before.EnabledProfile(id); found && previous.Kind == profile.Kind {
			previousOffer, offer := previous.ModelOffer(), profile.ModelOffer()
			if offerBroadened(&previousOffer, &offer) {
				remaining = append(remaining, remainingEntry{harness: profile.Kind})
				continue
			}
		}
		entry, ok := afterView.Entry(id)
		if !ok {
			remaining = append(remaining, remainingEntry{harness: profile.Kind})
			continue
		}
		if entry.Choices.Kind == CapabilityStateReady {
			offer := profile.ModelOffer()
			entry.Choices.Value = entry.Choices.Value.RestrictedTo(&offer)
		}
		remaining = append(remaining, remainingEntry{harness: profile.Kind, entry: &entry})
	}
	type readyEntry struct {
		harness HarnessKind
		choices ProfileConfig
		efforts map[string]CapabilityState[[]SessionConfigChoice]
	}
	var ready []readyEntry
	var afterCatalogs []HarnessCatalog
	for _, remaining := range remaining {
		if remaining.entry != nil && remaining.entry.Choices.Kind == CapabilityStateReady {
			entry := readyEntry{harness: remaining.harness, choices: remaining.entry.Choices.Value, efforts: remaining.entry.Efforts}
			ready = append(ready, entry)
			afterCatalogs = append(afterCatalogs, HarnessCatalog{Harness: entry.harness, Models: entry.choices.Models})
		}
	}
	var beforeCatalogs []HarnessCatalog
	for id, profile := range before.EnabledProfiles() {
		entry, ok := beforeView.Entry(id)
		if !ok || entry.Choices.Kind != CapabilityStateReady {
			continue
		}
		offer := profile.ModelOffer()
		beforeCatalogs = append(beforeCatalogs, HarnessCatalog{
			Harness: profile.Kind,
			Models:  entry.Choices.Value.RestrictedTo(&offer).Models,
		})
	}
	type selectionUse struct {
		section l10n.Message
		choice  SubagentChoice
	}
	// The pages as the Settings screen names them.
	page := func(parent, name l10n.Text) l10n.Message {
		return l10n.Msg("%s › %s", l10n.Msg(parent), l10n.Msg(name))
	}
	var uses []selectionUse
	for _, section := range []struct {
		name    l10n.Message
		choices []SubagentChoice
	}{
		{page("Sub-agents", "Primary"), after.Subagents.Primary},
		{page("Sub-agents", "Straightforward"), after.Subagents.Straightforward},
		{page("Sub-agents", "Subtle"), after.Subagents.Subtle},
		{page("Sub-agents", "Oracle"), after.Subagents.Oracle},
		{page("Code Review", "Reviewers"), after.Review.Reviewers},
	} {
		for _, choice := range section.choices {
			uses = append(uses, selectionUse{section.name, choice})
		}
	}
	if after.Review.BriefWriter != nil {
		if choice := after.Review.BriefWriter.Choice(); choice != nil {
			uses = append(uses, selectionUse{page("Code Review", "Brief writer"), *choice})
		}
	}
	orphaned := []OrphanedModelUse{}
	for _, use := range uses {
		choice := use.choice
		if strings.TrimSpace(choice.Model) == "" {
			continue
		}
		afterIdentity := ResolveHarnessModelID(afterCatalogs, choice.Harness, choice.Model)
		type matchingOffer struct {
			offer   ModelCatalogModelOffer
			efforts map[string]CapabilityState[[]SessionConfigChoice]
		}
		var matching []matchingOffer
		for _, entry := range ready {
			if choice.Harness != nil && entry.harness != *choice.Harness {
				continue
			}
			if offer, ok := Offer(entry.choices.Models, afterIdentity, choice.Model); ok {
				matching = append(matching, matchingOffer{offer, entry.efforts})
			}
		}
		var effort *string
		if len(matching) != 0 {
			if choice.Effort == nil || *choice.Effort == "adaptive" {
				continue
			}
			requested := *choice.Effort
			if slices.ContainsFunc(matching, func(match matchingOffer) bool {
				values, ok := match.efforts[match.offer.Value]
				return !(ok && values.Kind == CapabilityStateReady && !slices.ContainsFunc(values.Value, func(value SessionConfigChoice) bool {
					return value.Value == requested
				}))
			}) {
				continue
			}
			effort = &requested
		}
		pending := slices.ContainsFunc(remaining, func(remaining remainingEntry) bool {
			return (choice.Harness == nil || remaining.harness == *choice.Harness) &&
				(remaining.entry == nil || remaining.entry.Choices.Kind == CapabilityStatePending)
		})
		if pending {
			continue
		}
		beforeIdentity := ResolveHarnessModelID(beforeCatalogs, choice.Harness, choice.Model)
		var profiles []ProfileChange
		for _, change := range changed {
			if choice.Harness != nil && change.profile.Kind != *choice.Harness {
				continue
			}
			entry, ok := beforeView.Entry(change.id)
			if !ok || entry.Choices.Kind != CapabilityStateReady {
				continue
			}
			beforeOffer := change.profile.ModelOffer()
			beforeChoices := entry.Choices.Value.RestrictedTo(&beforeOffer)
			offer, ok := Offer(beforeChoices.Models, beforeIdentity, choice.Model)
			if !ok {
				continue
			}
			if effort != nil {
				values, ok := entry.Efforts[offer.Value]
				if !(ok && values.Kind == CapabilityStateReady && slices.ContainsFunc(values.Value, func(value SessionConfigChoice) bool {
					return value.Value == *effort
				})) {
					continue
				}
			}
			if change.kind == ProfileChangeKindRestricted {
				afterOffer := after.Profiles[change.id].ModelOffer()
				restricted := entry.Choices.Value.RestrictedTo(&afterOffer)
				// Allow-lists remove models, not individual efforts.
				if _, ok := Offer(restricted.Models, afterIdentity, choice.Model); ok {
					continue
				}
			}
			profiles = append(profiles, ProfileChange{ID: change.id, Kind: change.kind})
		}
		if len(profiles) == 0 {
			continue
		}
		orphan := OrphanedModelUse{
			Profiles: profiles,
			Section:  use.section,
			Harness:  CloneHarness(choice.Harness),
			Model:    choice.Model,
			Effort:   effort,
		}
		if !slices.ContainsFunc(orphaned, func(previous OrphanedModelUse) bool {
			return previous.Section.English() == orphan.Section.English() && HarnessEqual(previous.Harness, orphan.Harness) &&
				previous.Model == orphan.Model && ((previous.Effort == nil) == (orphan.Effort == nil)) &&
				(previous.Effort == nil || *previous.Effort == *orphan.Effort)
		}) {
			orphaned = append(orphaned, orphan)
		}
	}
	return orphaned
}

// DiscoveryBlockerKind is why a profile cannot yet say what it offers.
type DiscoveryBlockerKind int

const (
	// DiscoveryBlockerPending: discovery of the profile's models has not finished.
	DiscoveryBlockerPending DiscoveryBlockerKind = iota
	// DiscoveryBlockerEffortPending: the profile offers the model but discovery
	// of that model's efforts has not finished.
	DiscoveryBlockerEffortPending
	// DiscoveryBlockerFailed: discovery failed with DiscoveryBlocker.Error.
	DiscoveryBlockerFailed
)

// DiscoveryBlocker is one profile whose choices are not fully known. Readers
// decide by Kind; String is the English sentence shown to a person and kept on
// the wire for readers that predate the typed lists.
type DiscoveryBlocker struct {
	Profile string
	Kind    DiscoveryBlockerKind
	// Error is why discovery failed (Kind DiscoveryBlockerFailed).
	Error string
}

// Pending is whether discovery has not finished, as opposed to having failed.
func (b DiscoveryBlocker) Pending() bool { return b.Kind != DiscoveryBlockerFailed }

func (b DiscoveryBlocker) String() string { //l10n:ignore English reason for logs and the API's unavailable list; a surface words a pending discovery from Kind
	switch b.Kind {
	case DiscoveryBlockerPending:
		return b.Profile + ": discovery pending"
	case DiscoveryBlockerEffortPending:
		return b.Profile + ": effort discovery pending"
	default:
		return b.Profile + ": " + b.Error
	}
}

// TakeEffortsFrom makes o describe the model efforts and the discovery state
// that for describes. The two always travel together: a reader of Pending or
// Failed is told about the efforts' discovery, not the models'.
func (o *SubagentOptions) TakeEffortsFrom(from *SubagentOptions) {
	o.Efforts = from.Efforts
	o.Unavailable = from.Unavailable
	o.Pending = from.Pending
	o.Failed = from.Failed
}

// Note records b in options: its sentence in Unavailable, and under Pending or
// Failed so no reader has to look for words in the sentence.
func (o *SubagentOptions) Note(b DiscoveryBlocker) {
	o.Unavailable = append(o.Unavailable, b.String())
	if b.Pending() {
		o.Pending = append(o.Pending, b.Profile)
	} else {
		o.Failed = append(o.Failed, b.String())
	}
}

// Catalogs returns ready catalogs from enabled profiles matching harness.
func (v ProfileCapabilitiesView) Catalogs(harness *HarnessKind) []HarnessCatalog {
	var catalogs []HarnessCatalog
	for id, profile := range v.Config.EnabledProfiles() {
		if harness != nil && profile.Kind != *harness {
			continue
		}
		entry, ok := v.Entry(id)
		if ok && entry.Choices.Kind == CapabilityStateReady {
			catalogs = append(catalogs, HarnessCatalog{Harness: profile.Kind, Models: entry.Choices.Value.Models})
		}
	}
	return catalogs
}

// Options reports choices for enabled profiles matching harness. No matching
// profile is known-empty; matching profiles with no completed discovery stay pending.
func (v ProfileCapabilitiesView) Options(harness *HarnessKind, model *string) *SubagentOptions {
	options := SubagentOptions{Models: []ModelOption{}, Efforts: []SessionConfigChoice{}, Unavailable: []string{}}
	type readyEntry struct {
		id      string
		choices ProfileConfig
		efforts map[string]CapabilityState[[]SessionConfigChoice]
	}
	var ready []readyEntry
	var catalogs []HarnessCatalog
	matched, completed := false, false
	for id, profile := range v.Config.EnabledProfiles() {
		if harness != nil && profile.Kind != *harness {
			continue
		}
		matched = true
		entry, ok := v.Entry(id)
		if !ok {
			options.Note(DiscoveryBlocker{Profile: id, Kind: DiscoveryBlockerPending})
			continue
		}
		switch entry.Choices.Kind {
		case CapabilityStatePending:
			options.Note(DiscoveryBlocker{Profile: id, Kind: DiscoveryBlockerPending})
		case CapabilityStateFailed:
			completed = true
			options.Note(DiscoveryBlocker{Profile: id, Kind: DiscoveryBlockerFailed, Error: entry.Choices.Error})
		case CapabilityStateReady:
			completed = true
			ready = append(ready, readyEntry{id: id, choices: entry.Choices.Value, efforts: entry.Efforts})
			catalogs = append(catalogs, HarnessCatalog{Harness: profile.Kind, Models: entry.Choices.Value.Models})
		}
	}
	options.Models = MergeHarnessChoices(catalogs)
	if matched && !completed {
		return nil
	}
	if model == nil {
		return &options
	}
	identity := ResolveHarnessModelID(catalogs, harness, *model)
	for _, entry := range ready {
		offer, ok := Offer(entry.choices.Models, identity, *model)
		if !ok {
			continue
		}
		efforts, ok := entry.efforts[offer.Value]
		switch {
		case !ok || efforts.Kind == CapabilityStatePending:
			options.Note(DiscoveryBlocker{Profile: entry.id, Kind: DiscoveryBlockerEffortPending})
		case efforts.Kind == CapabilityStateReady:
			mergeEfforts(&options.Efforts, efforts.Value)
		case efforts.Kind == CapabilityStateFailed:
			options.Note(DiscoveryBlocker{Profile: entry.id, Kind: DiscoveryBlockerFailed, Error: efforts.Error})
		}
	}
	return &options
}

// ModelOffers is the models completed enabled profiles offer, one offer per
// value, with usagePriced saying which profiles are billed per use.
func (v ProfileCapabilitiesView) ModelOffers(usagePriced func(string) bool) []AutoconfigureModelOffer {
	ready := []AutoconfigureProfileModels{}
	for id, profile := range v.Config.EnabledProfiles() {
		entry, ok := v.Entry(id)
		if !ok || entry.Choices.Kind != CapabilityStateReady {
			continue
		}
		ready = append(ready, AutoconfigureProfileModels{Harness: profile.Kind, Models: entry.Choices.Value.Models, UsagePriced: usagePriced(id)})
	}
	return ModelOffers(ready)
}

// EffortBlockers is why model's efforts are not fully known: a profile that
// has not finished discovery (it may offer the model), or one that offers the
// model whose effort discovery is pending or failed. A profile whose own
// discovery failed is not listed: nothing shows that it offers the model.
func (v ProfileCapabilitiesView) EffortBlockers(harness *HarnessKind, model string) []DiscoveryBlocker {
	identity := v.ModelID(harness, model)
	blockers := []DiscoveryBlocker{}
	for id, profile := range v.Config.EnabledProfiles() {
		if harness != nil && profile.Kind != *harness {
			continue
		}
		entry, ok := v.Entry(id)
		if !ok {
			blockers = append(blockers, DiscoveryBlocker{Profile: id, Kind: DiscoveryBlockerPending})
			continue
		}
		switch entry.Choices.Kind {
		case CapabilityStatePending:
			blockers = append(blockers, DiscoveryBlocker{Profile: id, Kind: DiscoveryBlockerPending})
		case CapabilityStateFailed:
		case CapabilityStateReady:
			offer, ok := Offer(entry.Choices.Value.Models, identity, model)
			if !ok {
				continue
			}
			efforts, ok := entry.Efforts[offer.Value]
			switch {
			case !ok || efforts.Kind == CapabilityStatePending:
				blockers = append(blockers, DiscoveryBlocker{Profile: id, Kind: DiscoveryBlockerEffortPending})
			case efforts.Kind == CapabilityStateFailed:
				blockers = append(blockers, DiscoveryBlocker{Profile: id, Kind: DiscoveryBlockerFailed, Error: efforts.Error})
			}
		}
	}
	return blockers
}

// ModelID resolves once over matching ready enabled profiles in this publication.
func (v ProfileCapabilitiesView) ModelID(harness *HarnessKind, wanted string) string {
	return ResolveHarnessModelID(v.Catalogs(harness), harness, wanted)
}

// ForConfig limits a public projection to saved enabled profiles. Draft
// identities are controller-private; environment sources are never
// published.
func (v ProfileCapabilitiesView) ForConfig() ProfileCapabilitiesSnapshot {
	profiles := map[string]ProfileCapabilities{}
	for id := range v.Config.EnabledProfiles() {
		key := v.Keys[id]
		if entry, ok := v.Entry(id); ok {
			profiles[key] = entry
		}
	}
	return ProfileCapabilitiesSnapshot{Profiles: profiles}
}

// Covers reports whether every enabled profile in config has ready model
// choices and every model config selects on it has ready effort choices.
func (v ProfileCapabilitiesView) Covers() bool {
	for id := range v.Config.EnabledProfiles() {
		entry, ok := v.Entry(id)
		if !ok || entry.Choices.Kind != CapabilityStateReady {
			return false
		}
		for _, wanted := range v.Config.SelectedModels(id) {
			offer, ok := ModelCatalogResolve(entry.Choices.Value.Models, wanted)
			if !ok {
				continue
			}
			if efforts, ok := entry.Efforts[offer.Value]; !ok || efforts.Kind != CapabilityStateReady {
				return false
			}
		}
	}
	return true
}

func mergeEfforts(into *[]SessionConfigChoice, choices []SessionConfigChoice) {
	for _, choice := range choices {
		present := false
		for _, existing := range *into {
			if existing.Value == choice.Value {
				present = true
				break
			}
		}
		if !present {
			*into = append(*into, choice)
		}
	}
}
