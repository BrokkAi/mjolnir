// Port of mj-server/src/server/api/config.rs.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// profileLoginErrors is `GET /api/v1/profiles/login-errors`: the daemon's
// current profile login failures.
func profileLoginErrors(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/config.rs profile_login_errors")
}

// profileConfig is `GET /api/v1/profiles/{profile_id}/config`. Extractors:
// Path<String>, Query<ProfileConfigQuery>.
func profileConfig(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/config.rs profile_config")
}

// subagentOptions is `GET /api/v1/profiles/{profile_id}/subagent-options`.
// Extractors: Path<String>, Query<ProfileConfigQuery>.
func subagentOptions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/config.rs subagent_options")
}

// ValidateSelectors checks a model and effort against a profile's choices.
func ValidateSelectors(choices *core.ProfileConfig, model, effort *string) error {
	panic("unported: mj-server/src/server/api/config.rs validate_selectors")
}

// setConfig is `PATCH /api/v1/sessions/{session_id}/config`. Extractors:
// Path<String>, Json<SetConfigRequest> (deny_unknown_fields).
func setConfig(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/config.rs set_config")
}
