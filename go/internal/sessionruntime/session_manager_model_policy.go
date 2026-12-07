// Port of mj-session-runtime/src/session_manager/model_policy.rs.

package sessionruntime

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SessionModelPolicy is the model offer a session's profile allows.
type SessionModelPolicy struct {
	Profile string
	Offer   core.ModelOffer
}

// offered filters the state's config choices by the policy. Live sessions
// exempt their current model; catalog probes exempt the default.
func (p SessionModelPolicy) offered(state *core.RelayOperationalState) []core.SessionConfigChoice {
	panic("unported: mj-session-runtime/src/session_manager/model_policy.rs SessionModelPolicy::offered")
}

func (p SessionModelPolicy) Filter(state *core.RelayOperationalState) {
	panic("unported: mj-session-runtime/src/session_manager/model_policy.rs SessionModelPolicy::filter")
}

// Refusal is the reason command is refused under the policy, if it is.
func (p SessionModelPolicy) Refusal(command core.RelayCommand, state *core.RelayOperationalState) (string, bool) {
	panic("unported: mj-session-runtime/src/session_manager/model_policy.rs SessionModelPolicy::refusal")
}

func (c SessionManagerControl) UpdateModelPolicies(config *core.Config, state *core.State) {
	panic("unported: mj-session-runtime/src/session_manager/model_policy.rs SessionManagerControl::update_model_policies")
}
