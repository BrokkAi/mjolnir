// Port of mj-setup/src/doctor/catalog.rs.

// Whether each profile's advertised models suit how Mjolnir offers them.
//
// The advertised catalogue lives in the running daemon, which discovers it
// once per profile. `mj doctor` itself only reads configuration, so the
// caller supplies what the daemon reported and this module judges it.

package setup

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// A catalogue longer than this, without a `models` allow-list, floods model
// pickers, sub-agent choices and review slots.
const LargeCatalog int = 50

// What the daemon reported for each enabled profile, or why nothing could be
// read.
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
	panic("unported: mj-setup/src/doctor/catalog.rs catalog_profile_ids")
}

func CatalogChecks(config *core.Config, catalogs Catalogs) []DoctorCheck {
	panic("unported: mj-setup/src/doctor/catalog.rs catalog_checks")
}

func notChecked(id string, reason string) DoctorCheck {
	panic("unported: mj-setup/src/doctor/catalog.rs not_checked")
}

func catalogCheck(id string, profile *core.HarnessProfile, advertised *core.ProfileConfig) DoctorCheck {
	panic("unported: mj-setup/src/doctor/catalog.rs catalog_check")
}
