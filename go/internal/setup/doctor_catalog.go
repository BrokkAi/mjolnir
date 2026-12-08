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

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
	Value map[string]sessionruntime.Result[core.ProfileConfig]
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
				"Profile model catalogues",
				"Not checked: "+catalogs.Value,
			)}
		}
		return []DoctorCheck{}
	case CatalogsRead:
		checks := []DoctorCheck{}
		for id, profile := range config.EnabledProfiles() {
			read, ok := catalogs.Value[id]
			switch {
			case !ok:
				checks = append(checks, notChecked(id, "the daemon did not report it"))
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
		"harness."+id+".catalog",
		"Model catalogue of profile "+id,
		"Not checked: "+reason+". Start Mjolnir and rerun `mj doctor` once its models are discovered.",
	)
}

func catalogCheck(id string, profile *core.HarnessProfile, advertised *core.ProfileConfig) DoctorCheck {
	checkID := "harness." + id + ".catalog"
	title := "Model catalogue of profile " + id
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
		verb := "they are not"
		if len(unknown) == 1 {
			verb = "it is not"
		}
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("`models` lists %s that the profile does not advertise, so %s offered.", strings.Join(unknown, ", "), verb),
			fmt.Sprintf("Correct or remove the entry in [profiles.%s] in config.toml. `mj models --profile %s --unrestricted` lists the exact values the profile advertises.", id, id),
		)
	}

	if advertised.Model != nil && len(profile.Models) > 0 && !slices.Contains(profile.Models, *advertised.Model) {
		current := core.RustDebugString(*advertised.Model)
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("The profile's current model %s is not in `models`. It stays offered so sessions never run a model their picker hides.", current),
			fmt.Sprintf("Add %s to `models` in [profiles.%s], or change the model the profile's harness starts with.", current, id),
		)
	}

	if len(profile.Models) == 0 && count > LargeCatalog {
		prefixed := 0
		for _, choice := range advertised.Models {
			if strings.HasPrefix(choice.Value, "openrouter/") {
				prefixed++
			}
		}
		suffix := ""
		if prefixed*2 >= count {
			suffix = ", which looks like an OpenRouter catalogue"
		}
		example := "provider/model"
		if advertised.Model != nil {
			example = *advertised.Model
		} else if len(advertised.Models) > 0 {
			example = advertised.Models[0].Value
		}
		return doctorCheckWarning(
			checkID,
			title,
			fmt.Sprintf("The profile advertises %d models%s and has no `models` allow-list, so all of them fill model pickers, sub-agent choices, review slots and Autoconfigure.", count, suffix),
			fmt.Sprintf("Add a line such as `models = [%s]` under [profiles.%s] in config.toml, listing the models you want. `mj models --profile %s --unrestricted` lists every value.", core.RustDebugString(example), id, id),
		)
	}

	offered := "all offered"
	if len(profile.Models) > 0 {
		offered = fmt.Sprintf("%d offered through `models`", len(profile.Models))
	}
	return doctorCheckReady(checkID, title, fmt.Sprintf("%d models advertised, %s.", count, offered))
}
