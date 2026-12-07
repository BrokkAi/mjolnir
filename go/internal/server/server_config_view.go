// Port of mj-server/src/server/config_view.rs.

package server

import (
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ViewerConfigOptions is the harness settings a viewer offers, from the ACP
// options and the session's facts.
func ViewerConfigOptions(configOptions []acpschema.SessionConfigOption, facts *core.AcpSessionFacts) []ViewerConfigOption {
	panic("unported: mj-server/src/server/config_view.rs viewer_config_options")
}

// SessionConfigView is the viewer's settings for a relay's operational state.
func SessionConfigView(harness core.HarnessKind, state *core.RelayOperationalState) []ViewerConfigOption {
	panic("unported: mj-server/src/server/config_view.rs session_config_view")
}

// FilterPolicyConfigOptions removes execution-policy selectors only at the
// user projection boundary. Worker and plan control retain the complete ACP
// catalogue. It returns the keys it removed.
func FilterPolicyConfigOptions(options *[]ViewerConfigOption, enforcement *core.ExecutionEnforcement, raw []acpschema.SessionConfigOption) []string {
	panic("unported: mj-server/src/server/config_view.rs filter_policy_config_options")
}
