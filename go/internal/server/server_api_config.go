// Port of mj-server/src/server/api/config.rs.

package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
)

// profileLoginErrors is `GET /api/v1/profiles/login-errors`: the daemon's
// current profile login failures.
func profileLoginErrors(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	errors, err := backend.ProfileLoginErrors()
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	return JSONResponse(http.StatusOK, wordedLoginErrors(ctx, errors)), nil
}

// wordedLoginErrors is the daemon's profile login failures in the language of
// the request's client.
func wordedLoginErrors(ctx context.Context, errors map[string]l10n.Message) map[string]string {
	localizer := requestLocalizer(ctx)
	worded := make(map[string]string, len(errors))
	for id, message := range errors {
		worded[id] = message.In(localizer)
	}
	return worded
}

// profileConfig is `GET /api/v1/profiles/{profile_id}/config`. Extractors:
// Path<String>, Query<ProfileConfigQuery>.
func profileConfig(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	profileID := r.PathValue("profile_id")
	query, err := ExtractQuery[profileConfigQuery](r, true)
	if err != nil {
		return nil, err
	}
	// The served profile list holds enabled profiles only; a disabled one is
	// still discoverable when the caller asks for it, through the same
	// catalogue, which refuses an id the configuration does not have.
	if !query.WithDisabled {
		view, err := currentViewerSnapshot(state)
		if err != nil {
			return nil, err
		}
		if _, err := requireProfile(view, profileID); err != nil {
			return nil, err
		}
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	var choices core.ProfileConfig
	if query.Unrestricted {
		choices, err = backend.UnrestrictedProfileConfig(ctx, profileID)
	} else {
		choices, err = backend.ProfileConfig(ctx, profileID, query.Model, false)
	}
	if err != nil {
		return nil, discoveryFailure(ctx, "profile discovery failed", err)
	}
	return JSONResponse(http.StatusOK, choices), nil
}

// discoveryFailure is the answer to a failed profile discovery. A refusal is a
// reason the person can act on, such as a profile file that is not valid YAML,
// so it keeps its own status and code; any other failure is the harness being
// unavailable, named by context.
func discoveryFailure(ctx context.Context, context string, err error) *ApiFailure {
	if _, ok := core.RefusalOf(err); ok {
		return ApiFailureFromError(ctx, err)
	}
	if worded, ok := err.(l10n.Worded); ok && !worded.Words().IsZero() {
		return NewApiFailureMsg(http.StatusServiceUnavailable, worded.Words())
	}
	detail := err.Error()
	if strings.HasPrefix(detail, context+": ") {
		return ApiFailureUnavailable(detail)
	}
	return ApiFailureUnavailable(context + ": " + detail)
}

// subagentOptions is `GET /api/v1/profiles/{profile_id}/subagent-options`.
// Extractors: Path<String>, Query<ProfileConfigQuery>.
func subagentOptions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	profileID := r.PathValue("profile_id")
	query, err := ExtractQuery[subagentOptionsQuery](r, true)
	if err != nil {
		return nil, err
	}
	selection := profilecatalog.ModelSelectionKey{}
	if query.Harness != nil {
		harness, err := core.ParseHarnessFlag(*query.Harness)
		if err != nil {
			return nil, ApiFailureBadRequest(err.Error())
		}
		selection.Harness = harness
	}
	if query.Model != nil {
		selection.Model = *query.Model
	}
	if profileID != "" {
		view, err := currentViewerSnapshot(state)
		if err != nil {
			return nil, err
		}
		if err := requireNamedProfile(view, profileID); err != nil {
			return nil, err
		}
	}
	config, err := core.ConfigLoad()
	if err != nil {
		return nil, ApiFailureUnavailable(err.Error())
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	options, err := profilecatalog.SubagentOptionsWith(ctx, &config, profileID, selection,
		func(ctx context.Context, id string, model *string) (core.ProfileConfig, error) {
			return backend.ProfileConfig(ctx, id, model, false)
		})
	if err != nil {
		return nil, discoveryFailure(ctx, "subagent discovery failed", err)
	}
	return JSONResponse(http.StatusOK, options), nil
}

// ValidateSelectors checks a model and effort against a profile's choices.
func ValidateSelectors(choices *core.ProfileConfig, model, effort *string) error {
	for _, selector := range []struct {
		key     string
		value   *string
		offered []core.SessionConfigChoice
	}{
		{"model", model, choices.Models},
		{"effort", effort, choices.Efforts},
	} {
		if selector.value == nil {
			continue
		}
		found := false
		for _, choice := range selector.offered {
			if choice.Value == *selector.value {
				found = true
				break
			}
		}
		if found {
			continue
		}
		values := make([]string, len(selector.offered))
		for i, choice := range selector.offered {
			values[i] = choice.Value
		}
		return ApiFailureBadRequestf("this profile does not offer %s as %s; choices: %s",
			core.RustDebugString(*selector.value), selector.key, strings.Join(values, ", "))
	}
	return nil
}

// setConfig is `PATCH /api/v1/sessions/{session_id}/config`. Extractors:
// Path<String>, Json<SetConfigRequest> (deny_unknown_fields).
func setConfig(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[SetConfigRequest](r, true)
	if err != nil {
		return nil, err
	}
	if err := validateActionLive(ctx, state, ControllerActionSetConfig{
		SessionID: sessionID,
		Key:       request.Key,
		Value:     request.Value,
	}); err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.SetConfig(ctx, sessionID, request.Key, request.Value); err != nil {
		return nil, ApiFailureConflictf("configuration failed: %v", err)
	}
	snapshot := state.snapshotRx.Borrow()
	_, record, err := sessionView(state, &snapshot, sessionID)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	session := ApiSessionFromViewer(record, requestLocalizer(ctx))
	// The snapshot has not caught up with the change that just succeeded, so
	// the answer reports what the session itself holds.
	harness, err := core.ParseHarnessKind(session.HarnessKind)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	if options, owned, ok := liveSessionConfigOptions(ctx, state, record, harness); ok {
		retained := options[:0:0]
		for _, option := range options {
			if !containsString(owned, option.Key) {
				retained = append(retained, option)
			}
		}
		session.ConfigOptions = retained
	}
	return JSONResponse(http.StatusOK, session), nil
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
