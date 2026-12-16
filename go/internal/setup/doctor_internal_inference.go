package setup

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// internalInferenceCheck is the doctor's summary of which profiles Mjolnir
// may spend on its own work (Guardian reviews, handoff summaries, utility
// calls). It is informational, never a failure.
func internalInferenceCheck(config configStatus) []DoctorCheck {
	if config.Err != nil || config.Value == nil {
		return nil
	}
	cfg := config.Value
	parts := make([]string, 0, len(core.InternalUsePurposes))
	anyAllowed := false
	for _, purpose := range core.InternalUsePurposes {
		var profiles []string
		for _, id := range slices.Sorted(maps.Keys(cfg.Profiles)) {
			profile := cfg.Profiles[id]
			if !profile.Enabled || !profile.AllowsInternalUse(purpose) {
				continue
			}
			label := id
			if profile.UtilityModel != nil {
				label = fmt.Sprintf("%s (%s)", id, *profile.UtilityModel)
			}
			profiles = append(profiles, label)
		}
		if len(profiles) == 0 {
			parts = append(parts, l10n.F("%s: none", purpose.Label()))
			continue
		}
		anyAllowed = true
		parts = append(parts, l10n.F("%s: %s", purpose.Label(), strings.Join(profiles, ", ")))
	}
	detail := l10n.F("Profiles allowed to serve Mjolnir's own work: %s.", strings.Join(parts, "; "))
	if !anyAllowed {
		detail = l10n.T("No profile allows Mjolnir to use it for its own work; the Guardian falls back to the session's own reviewer when available, otherwise asks you.")
	}
	return []DoctorCheck{doctorCheckReady("harness.internal-inference", l10n.T("Internal inference"), detail)}
}
