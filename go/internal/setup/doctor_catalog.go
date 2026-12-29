// Port of mj-setup/src/doctor/catalog.rs.

// Whether each profile's advertised models suit how Mjolnir offers them.
//
// The advertised catalogue lives in the running daemon, which discovers it
// once per profile. `mj doctor` itself only reads configuration, so the
// caller supplies what the daemon reported and this module judges it.

package setup

import (
	"fmt"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// A catalogue longer than this, without a `models` allow-list, floods model
// pickers, sub-agent choices and review slots.
const LargeCatalog int = 50

// What the daemon reported for each enabled profile, or why nothing could be
// read.
//
//sumtype:decl
type Catalogs interface{ isCatalogs() }

// No catalogue was read, for a reason that applies to every profile, such
// as no running daemon.
type CatalogsNotChecked struct {
	Value string
}

// Per profile id: the advertised catalogue, or why this profile's could
// not be read.
type CatalogsRead struct {
	Value map[string]async.Result[core.ProfileConfig]
}

func (CatalogsNotChecked) isCatalogs() {}
func (CatalogsRead) isCatalogs()       {}

// The ids of the profiles whose catalogues the checks need.
func CatalogProfileIDs(config *core.Config) []string {
	ids := []string{}
	for id := range config.EnabledProfiles() {
		ids = append(ids, id)
	}
	return ids
}

func CatalogChecks(config *core.Config, catalogs Catalogs) []DoctorCheck {
	switch catalogs := catalogs.(type) {
	case CatalogsNotChecked:
		for range config.EnabledProfiles() {
			return []DoctorCheck{doctorCheckReady(
				"harness.catalog",
				l10n.T("Profile model catalogues"),
				l10n.F("Not checked: %s", catalogs.Value),
			)}
		}
		return []DoctorCheck{}
	case CatalogsRead:
		checks := []DoctorCheck{}
		for id, profile := range config.EnabledProfiles() {
			read, ok := catalogs.Value[id]
			switch {
			case !ok:
				checks = append(checks, notChecked(id, l10n.T("the daemon did not report it")))
			case read.Err != nil:
				checks = append(checks, notChecked(id, read.Err.Error()))
			default:
				checks = append(checks, catalogCheck(id, &profile, &read.Value))
			}
		}
		return checks
	}
	panic(fmt.Sprintf("unknown catalogs %T", catalogs))
}

func notChecked(id string, reason string) DoctorCheck {
	return doctorCheckReady(
		doctorCheckID("harness.catalog", id),
		l10n.F("Model catalogue of profile %s", id),
		l10n.F("Not checked: %s. Start Mjolnir and rerun `%s` once its models are discovered.", reason, core.MjCommand("doctor")),
	)
}

func catalogModelsCommand(id string) string {
	profile := "--profile " + id
	if strings.HasPrefix(id, "-") {
		profile = "--profile=" + id
	}
	return core.MjCommand("models " + profile + " --unrestricted")
}

func catalogCheck(id string, profile *core.HarnessProfile, advertised *core.ProfileConfig) DoctorCheck {
	checkID := doctorCheckID("harness.catalog", id)
	title := l10n.F("Model catalogue of profile %s", id)
	count := len(advertised.Models)
	advertises := func(value string) bool {
		return slices.ContainsFunc(advertised.Models, func(choice core.SessionConfigChoice) bool { return choice.Value == value })
	}

	unknown := []string{}
	for _, value := range profile.Models {
		if !advertises(value) {
			unknown = append(unknown, core.RustDebugString(value))
		}
	}
	if len(unknown) > 0 {
		return doctorCheckWarning(
			checkID,
			title,
			l10n.Count(len(unknown),
				"`models` lists %s that the profile does not advertise, so it is not offered.",
				"`models` lists %s that the profile does not advertise, so they are not offered.",
				strings.Join(unknown, ", ")),
			l10n.F("Correct or remove the entry in [profiles.%s] in config.toml. `%s` lists the exact values the profile advertises.", id, catalogModelsCommand(id)),
		)
	}

	if advertised.Model != nil && len(profile.Models) > 0 && !slices.Contains(profile.Models, *advertised.Model) {
		current := core.RustDebugString(*advertised.Model)
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("The profile's current model %s is not in `models`. It stays offered so sessions never run a model their picker hides.", current),
			l10n.F("Add %s to `models` in [profiles.%s], or change the model the profile's harness starts with.", current, id),
		)
	}

	if len(profile.Models) == 0 && count > LargeCatalog {
		prefixed := 0
		for _, choice := range advertised.Models {
			if strings.HasPrefix(choice.Value, "openrouter/") {
				prefixed++
			}
		}
		example := "provider/model"
		if advertised.Model != nil {
			example = *advertised.Model
		} else if len(advertised.Models) > 0 {
			example = advertised.Models[0].Value
		}
		detail := l10n.F("The profile advertises %d models and has no `models` allow-list, so all of them fill model pickers, sub-agent choices, review slots and Autoconfigure.", count)
		if prefixed*2 >= count {
			detail = l10n.F("The profile advertises %d models, which looks like an OpenRouter catalogue and has no `models` allow-list, so all of them fill model pickers, sub-agent choices, review slots and Autoconfigure.", count)
		}
		return doctorCheckWarning(
			checkID,
			title,
			detail,
			l10n.F("Add a line such as `models = [%s]` under [profiles.%s] in config.toml, listing the models you want. `%s` lists every value.", core.RustDebugString(example), id, catalogModelsCommand(id)),
		)
	}

	if len(profile.Models) > 0 {
		return doctorCheckReady(checkID, title, l10n.Count(count,
			"%d model advertised, %d offered through `models`.",
			"%d models advertised, %d offered through `models`.",
			count, len(profile.Models)))
	}
	return doctorCheckReady(checkID, title, l10n.Count(count, "%d model advertised, all offered.", "%d models advertised, all offered.", count))
}
