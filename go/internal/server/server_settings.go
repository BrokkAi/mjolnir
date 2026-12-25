// Port of mj-server/src/server/settings.rs.
//
// The viewer's Settings page under `/api/v1/settings`. These routes require a
// signed viewer cookie and can edit the user's configuration.
//
// The browser holds the draft and sends it back with every request, so the
// daemon keeps no per-browser state. Each page is rendered and each edit
// applied by the settings model the terminal uses (client/settings_*.go).
// Literal environment values never reach the browser; see the client's
// `hidden` settings helpers.
//
// Each request may name the browser's language (`language`, a tag such as
// `fr` or `pt-BR`), and the page, its notices and the refusals come back in
// it. The daemon's own language stays English: a page is drawn through a
// client.SettingsText for that one request, so no request's language reaches
// another's.
//
// A draft is a serde_json::Value. On the wire it is a json.RawMessage; inside
// the handlers it is the jsonvalue value the client's settings model edits
// (its object members keep their wire order, as serde_json's preserve_order
// does).

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// maxSettingsBodyBytes: a whole draft and its original travel with every
// save.
const maxSettingsBodyBytes = 1024 * 1024

// settingsDocument is a whole settings document: the stored original, the
// draft, and the rendered page.
type settingsDocument struct {
	Original json.RawMessage     `json:"original"`
	Draft    json.RawMessage     `json:"draft"`
	Page     client.SettingsPage `json:"page"`
	Warnings []string            `json:"warnings,omitempty"`
}

// settingsPageRequest is the body of the page render. Rust:
// deny_unknown_fields.
type settingsPageRequest struct {
	Draft json.RawMessage `json:"draft"`
	Path  []string        `json:"path"`
	// Language is the language the browser shows, which the page is drawn
	// in. A browser older than the member sends none, and a language
	// without a catalog draws in English.
	Language l10n.Language `json:"language,omitempty"`
}

func (r *settingsPageRequest) UnmarshalJSON(data []byte) error {
	members, err := settingsRequestMembers(data, "settingsPageRequest", []string{"draft", "path", "language"}, []string{"draft", "path"})
	if err != nil {
		return err
	}
	r.Draft = members["draft"]
	if r.Language, err = settingsLanguage(members["language"]); err != nil {
		return err
	}
	r.Path, err = settingsPath(members["path"])
	return err
}

// settingsPageResponse is a rendered page.
type settingsPageResponse struct {
	Page client.SettingsPage `json:"page"`
	// SubagentOptions is the draft's discovered sub-agent choices, which the
	// page refreshes while they are still being discovered.
	SubagentOptions json.RawMessage `json:"subagent_options"`
	ReviewerOptions json.RawMessage `json:"reviewer_options"`
}

// settingsEditRequest is the body of one edit. Edit is decoded through
// client.UnmarshalSettingsEditJSON. Rust: deny_unknown_fields.
type settingsEditRequest struct {
	Draft json.RawMessage `json:"draft"`
	// Page is the page the edit was made on.
	Page []string            `json:"page"`
	Edit client.SettingsEdit `json:"edit"`
	// Language is the language the browser shows (settingsPageRequest).
	Language l10n.Language `json:"language,omitempty"`
}

func (r *settingsEditRequest) UnmarshalJSON(data []byte) error {
	members, err := settingsRequestMembers(data, "settingsEditRequest", []string{"draft", "page", "edit", "language"}, []string{"draft", "page", "edit"})
	if err != nil {
		return err
	}
	r.Draft = members["draft"]
	if r.Language, err = settingsLanguage(members["language"]); err != nil {
		return err
	}
	if r.Page, err = settingsPath(members["page"]); err != nil {
		return err
	}
	r.Edit, err = client.UnmarshalSettingsEditJSON(members["edit"])
	return err
}

// settingsEditResponse: a refused edit is an answer, not a failure: the draft
// comes back unchanged with the reason, which the page shows beside the
// setting.
type settingsEditResponse struct {
	Draft   json.RawMessage     `json:"draft"`
	Page    client.SettingsPage `json:"page"`
	Notice  *string             `json:"notice,omitempty"`
	Warning *string             `json:"warning,omitempty"`
	Error   *string             `json:"error,omitempty"`
}

// settingsSaveRequest is the body of a save. Rust: deny_unknown_fields.
type settingsSaveRequest struct {
	Original json.RawMessage `json:"original"`
	Draft    json.RawMessage `json:"draft"`
	// Page is the page to show once saved, when it still exists.
	Page []string `json:"page" serde:"default"`
	// Language is the language the browser shows (settingsPageRequest).
	Language l10n.Language `json:"language,omitempty"`
}

// managedProfileRequest is the body of Set up managed: the settings draft it
// runs from, the harness, and the API key a key-only agent needs when the
// daemon's environment does not export one. Rust: deny_unknown_fields.
type managedProfileRequest struct {
	Original json.RawMessage `json:"original"`
	Draft    json.RawMessage `json:"draft"`
	Harness  string          `json:"harness"`
	Key      *string         `json:"key,omitempty"`
	// Language is the language the browser shows (settingsPageRequest).
	Language l10n.Language `json:"language,omitempty"`
}

func (r *managedProfileRequest) UnmarshalJSON(data []byte) error {
	members, err := settingsRequestMembers(data, "managedProfileRequest",
		[]string{"original", "draft", "harness", "key", "language"},
		[]string{"original", "draft", "harness"})
	if err != nil {
		return err
	}
	r.Original = members["original"]
	r.Draft = members["draft"]
	if err := json.Unmarshal(members["harness"], &r.Harness); err != nil {
		return fmt.Errorf("harness: %w", err)
	}
	if rawKey, ok := members["key"]; ok {
		if err := json.Unmarshal(rawKey, &r.Key); err != nil {
			return fmt.Errorf("key: %w", err)
		}
	}
	if r.Language, err = settingsLanguage(members["language"]); err != nil {
		return err
	}
	return nil
}

// managedProfileResponse is the saved settings document and the new profile
// the viewer should open (and sign in to when SignIn is set).
type managedProfileResponse struct {
	settingsDocument
	ProfileID string `json:"profile_id"`
	SignIn    bool   `json:"sign_in"`
}

func (r *settingsSaveRequest) UnmarshalJSON(data []byte) error {
	members, err := settingsRequestMembers(data, "settingsSaveRequest", []string{"original", "draft", "page", "language"}, []string{"original", "draft"})
	if err != nil {
		return err
	}
	r.Original = members["original"]
	r.Draft = members["draft"]
	if r.Language, err = settingsLanguage(members["language"]); err != nil {
		return err
	}
	r.Page = []string{}
	if page, ok := members["page"]; ok {
		r.Page, err = settingsPath(page)
	}
	return err
}

// settingsRequestMembers reads the members of a request object whose fields
// are `serde_json::Value`s or vectors: serde's derived Deserialize with
// deny_unknown_fields, refusing a missing required member, a repeated one and
// an unknown one. core.SerdeDecodeStruct refuses `null` for a Value, which
// serde accepts, so these requests read their members themselves.
func settingsRequestMembers(data []byte, name string, known, required []string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("invalid type: %s, expected struct %s", settingsTokenKind(token), name)
	}
	members := map[string]json.RawMessage{}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		field := key.(string)
		if !slices.Contains(known, field) {
			return nil, fmt.Errorf("unknown field `%s`, %s", field, serdejson.Expected(known))
		}
		if _, repeated := members[field]; repeated {
			return nil, fmt.Errorf("duplicate field `%s`", field)
		}
		members[field] = value
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	for _, field := range required {
		if _, ok := members[field]; !ok {
			return nil, fmt.Errorf("missing field `%s`", field)
		}
	}
	return members, nil
}

func settingsTokenKind(token json.Token) string {
	switch token.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Delim:
		return "sequence"
	}
	return "number"
}

// settingsPath reads a `Vec<String>`: a JSON array of strings (serde refuses
// `null`).
func settingsPath(raw json.RawMessage) ([]string, error) {
	var path []*string
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, errors.New("invalid type: null, expected a sequence")
	}
	if err := json.Unmarshal(raw, &path); err != nil {
		return nil, err
	}
	out := make([]string, len(path))
	for i, element := range path {
		if element == nil {
			return nil, errors.New("invalid type: null, expected a string")
		}
		out[i] = *element
	}
	return out, nil
}

// settingsLanguage reads the optional `language` member: a language's tag,
// or English when the member is absent or null.
func settingsLanguage(raw json.RawMessage) (l10n.Language, error) {
	if raw == nil {
		return l10n.English, nil
	}
	var tag *string
	if err := json.Unmarshal(raw, &tag); err != nil {
		return "", fmt.Errorf("language: %w", err)
	}
	if tag == nil {
		return l10n.English, nil
	}
	return l10n.Language(*tag), nil
}

// settingsIn is the settings model's words in a browser's language. A
// language without a catalog is English.
func settingsIn(language l10n.Language) client.SettingsText {
	return client.SettingsIn(l10n.For(language))
}

// settingsValue reads a draft's wire form as the jsonvalue the settings model
// edits.
func settingsValue(raw json.RawMessage) (any, error) {
	return jsonvalue.Parse(raw)
}

// settingsRaw is a draft as it travels: serde_json's compact text.
func settingsRaw(value any) (json.RawMessage, error) {
	return jsonvalue.Marshal(value)
}

// configValue is `serde_json::to_value(&config)`.
func configValue(config core.Config) (any, error) {
	encoded, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	return jsonvalue.Parse(encoded)
}

// storedConfigValue is `serde_json::to_value(Config::load().ok()?)`: the
// stored shape of the configuration as it is now.
func storedConfigValue() (any, bool) {
	config, err := core.ConfigLoad()
	if err != nil {
		return nil, false
	}
	value, err := configValue(config)
	return value, err == nil
}

// resolveDiscoveryDraft restores hidden sources and resolves credentials on the daemon.
// Only a draft holding hidden values reads the stored file, so a dashboard's
// draft, which carries its own sources, resolves even while config.toml is
// unreadable.
func resolveDiscoveryDraft(draft any) (any, core.Config, error) {
	real := cloneValue(draft)
	if client.HasHidden(real) {
		storedConfig, err := core.ConfigLoad()
		if err != nil {
			return nil, core.Config{}, err
		}
		stored, err := configValue(storedConfig)
		if err != nil {
			return nil, core.Config{}, err
		}
		if _, err := client.Restore(&real, stored); err != nil {
			return nil, core.Config{}, err
		}
	}
	config, err := client.ResolvedConfigFromDraft(real)
	return real, config, err
}

// valueMember is `value[key]` on a serde_json Value: the member of an object,
// null for anything else.
func valueMember(value any, key string) any {
	if object, ok := value.(jsonvalue.Object); ok {
		member, _ := object.Get(key)
		return member
	}
	return nil
}

// setValueMember is `value[key] = member` on an object draft.
func setValueMember(draft *any, key string, member any) {
	if object, ok := (*draft).(jsonvalue.Object); ok {
		object.Set(key, member)
		*draft = object
	}
}

func settingsDocumentOf(settings client.SettingsText, config *core.Config, page []string, capabilities *core.ProfileCapabilitiesSnapshot) (settingsDocument, error) {
	original, draft := client.DraftOpen(config)
	client.Hide(&original)
	client.Hide(&draft)
	// A saved configuration's selections are already hydrating.
	unreachable := discover(settings, &draft, capabilities, nil)
	rendered, err := renderSettingsDraft(settings, draft, page, unreachable)
	if err != nil {
		rendered, err = renderSettingsDraft(settings, draft, []string{}, nil)
	}
	if err != nil {
		return settingsDocument{}, fmt.Errorf("the first settings page always renders: %w", err)
	}
	originalRaw, err := settingsRaw(original)
	if err != nil {
		return settingsDocument{}, err
	}
	draftRaw, err := settingsRaw(draft)
	if err != nil {
		return settingsDocument{}, err
	}
	return settingsDocument{Original: originalRaw, Draft: draftRaw, Page: rendered}, nil
}

func unreadable(language l10n.Language, err error) *apiError {
	return newApiError(http.StatusServiceUnavailable, l10n.For(language).F("Settings could not read the configuration: %v", err))
}

// checkDraft: a draft is the stored shape of a configuration, an object.
func checkDraft(value any) error {
	if _, ok := value.(jsonvalue.Object); ok {
		return nil
	}
	return apiErrorBadRequestf("a settings draft must be an object")
}

func settingsRenderError(err error) error {
	var rendered *client.SettingsRenderError
	if errors.As(err, &rendered) && rendered.InvalidDraft {
		return apiErrorBadRequest(err.Error())
	}
	return apiErrorNotFound(err.Error())
}

// readSettings is `GET /api/v1/settings`. The query may name the browser's
// language (`?language=fr`), as the other settings requests' bodies do.
func readSettings(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	language := l10n.Language(r.URL.Query().Get("language"))
	capabilities := capabilities(state)
	config, err := core.ConfigLoad()
	if err != nil {
		return nil, unreadable(language, err)
	}
	document, err := settingsDocumentOf(settingsIn(language), &config, []string{}, &capabilities)
	if err != nil {
		return nil, unreadable(language, err)
	}
	return JSONResponse(http.StatusOK, document), nil
}

// discover fills in what the daemon has discovered for draft: the sub-agent
// model and effort choices. Their identity includes each profile's
// environment, which the browser's draft carries hidden, so they are computed
// on a copy with the stored values put back, and only the choices, which hold
// no secrets, are copied over. A selected model's efforts are discovered once
// it is selected, so warm is handed the draft. Returns what discovery could
// not reach.
func discover(settings client.SettingsText, draft *any, capabilities *core.ProfileCapabilitiesSnapshot, warm SubagentBackend) *string {
	loc := settings.Localizer()
	var (
		options         any
		reviewerOptions any
		actionReason    any = loc.T("Reviewer discovery is unavailable.")
		unreachable     *string
	)
	discovered := func() bool {
		real, config, err := resolveDiscoveryDraft(*draft)
		if err != nil {
			return false
		}
		current := capabilities
		if warm != nil {
			if latest := warm.ProfileCapabilitiesSnapshot(); latest != nil {
				current = latest
			}
			if !core.DaemonCapabilitiesView(current, &config).Covers() {
				warm.WarmProfileCapabilities(&config)
			}
		}
		reason := any(loc.T("Checking reviewer models…"))
		if offered := core.DaemonCapabilitiesView(current, &config).Options(nil, nil); offered != nil {
			offers := make([]core.AutoconfigureModelOffer, 0, len(offered.Models))
			for _, model := range offered.Models {
				offers = append(offers, core.AutoconfigureModelOffer{
					Harness:              model.Harness,
					Choice:               model.SessionConfigChoice,
					Identity:             core.ChoiceModelID(&model.SessionConfigChoice),
					Profiles:             1,
					SubscriptionProfiles: 1,
				})
			}
			_, configurable := core.Autoconfigure(offers, func(core.HarnessKind, string) ([]core.SessionConfigChoice, bool) {
				return nil, false
			})
			switch {
			case configurable:
				reason = nil
			case len(offered.Unavailable) != 0:
				reason = strings.Join(offered.Unavailable, "; ")
			default:
				reason = loc.T("Autoconfigure unavailable: no supported models")
			}
		}
		missed := settings.FillSubagentOptionsForConfig(&real, current, &config)
		client.FillReviewerOptionsForConfig(&real, current, &config)
		options = valueMember(real, "_subagent_options")
		reviewerOptions = valueMember(real, "_reviewer_options")
		actionReason = reason
		unreachable = missed
		return true
	}()
	if !discovered {
		options, reviewerOptions, actionReason, unreachable = nil, nil, loc.T("Reviewer discovery is unavailable."), nil
	}
	setValueMember(draft, "_subagent_options", options)
	setValueMember(draft, "_reviewer_options", reviewerOptions)
	setValueMember(draft, "_review_action_reason", actionReason)
	return unreachable
}

// cloneValue is `Value::clone`.
func cloneValue(value any) any {
	switch typed := value.(type) {
	case jsonvalue.Object:
		return typed.Clone()
	case []any:
		if typed == nil {
			return typed
		}
		out := make([]any, len(typed))
		for i, element := range typed {
			out[i] = cloneValue(element)
		}
		return out
	}
	return value
}

func restoredProfileChangeNotice(loc l10n.Localizer, before, after any, capabilities *core.ProfileCapabilitiesSnapshot) *string {
	stored, ok := storedConfigValue()
	if !ok {
		return nil
	}
	realBefore := cloneValue(before)
	realAfter := cloneValue(after)
	if _, err := client.Restore(&realBefore, stored); err != nil {
		return nil
	}
	if _, err := client.Restore(&realAfter, stored); err != nil {
		return nil
	}
	beforeConfig, err := client.ResolvedConfigFromDraft(realBefore)
	if err != nil {
		return nil
	}
	afterConfig, err := client.ResolvedConfigFromDraft(realAfter)
	if err != nil {
		return nil
	}
	return core.FormatOrphanedModelUsesNotice(loc, core.OrphanedModelUses(core.DaemonCapabilitiesView(capabilities, &beforeConfig), core.DaemonCapabilitiesView(capabilities, &afterConfig)))
}

// renderSettingsDraft renders path of a discovered draft, naming on the
// Sub-agents pages what discovery could not reach.
func renderSettingsDraft(settings client.SettingsText, draft any, path []string, unreachable *string) (client.SettingsPage, error) {
	page, err := settings.RenderPage(draft, path)
	if err != nil {
		return client.SettingsPage{}, err
	}
	if slices.Equal(path, []string{"profiles"}) {
		page.ManagedSetup = client.ManagedSetupOptions(settings.Localizer())
	}
	if len(path) == 2 && path[0] == "profiles" {
		if index := slices.IndexFunc(page.Actions, func(action client.SettingsAction) bool {
			return action.ID == client.ProfileLoginAction
		}); index >= 0 {
			page.Actions[index].DisabledReason = profileLoginDisabledReason(settings, draft, path[1])
		}
	}
	if slices.Equal(path, []string{"review"}) && len(page.Actions) != 0 {
		var reason *string
		if text, ok := valueMember(draft, "_review_action_reason").(string); ok {
			reason = &text
		}
		page.Actions[0].DisabledReason = reason
	}
	if unreachable != nil && len(path) != 0 && path[0] == "subagents" {
		page.Notices = append(page.Notices, *unreachable)
	}
	// A reviewer's model is chosen on its own page below `review`.
	if len(path) != 0 && path[0] == "review" {
		discovery := valueMember(valueMember(draft, "_reviewer_options"), client.ReviewerDiscovery)
		if pending, ok := valueMember(discovery, "pending").([]any); ok && len(pending) != 0 {
			profiles := make([]string, 0, len(pending))
			for _, profile := range pending {
				if text, ok := profile.(string); ok {
					profiles = append(profiles, text)
				}
			}
			page.Notices = append(page.Notices, settings.Localizer().F("Still loading models from: %s", strings.Join(profiles, ", ")))
		}
		failures := map[string]struct{}{}
		if options, ok := valueMember(draft, "_reviewer_options").(jsonvalue.Object); ok {
			for _, member := range options {
				failed, _ := valueMember(member.Value, "failed").([]any)
				for _, reason := range failed {
					if text, ok := reason.(string); ok {
						failures[text] = struct{}{}
					}
				}
			}
		}
		if len(failures) != 0 {
			reasons := make([]string, 0, len(failures))
			for reason := range failures {
				reasons = append(reasons, reason)
			}
			sort.Strings(reasons)
			page.Notices = append(page.Notices, settings.Localizer().F("Some models or efforts could not be loaded: %s", strings.Join(reasons, "; ")))
		}
	}
	return page, nil
}

// profileLoginDisabledReason says why Sign in is not offered for a saved
// profile, or nil when the profile on disk is enabled and matches the draft.
// Sign-in runs `mj login --profile <id>` against the saved file.
func profileLoginDisabledReason(settings client.SettingsText, draft any, profileID string) *string {
	loc := settings.Localizer()
	config, err := core.ConfigLoad()
	if err != nil {
		reason := loc.T("Could not read the saved configuration.")
		return &reason
	}
	profile, ok := config.Profiles[profileID]
	if !ok {
		reason := loc.T("Save the profile before signing in.")
		return &reason
	}
	if !profile.Enabled {
		reason := loc.T("Enable the profile before signing in.")
		return &reason
	}
	_, savedDraft := client.DraftOpen(&config)
	client.Hide(&savedDraft)
	draftProfile := valueMember(valueMember(draft, "profiles"), profileID)
	savedProfile := valueMember(valueMember(savedDraft, "profiles"), profileID)
	if !wiretypes.SettingsEqual(draftProfile, savedProfile) {
		reason := loc.T("Save changes to the profile before signing in.")
		return &reason
	}
	if client.ObviousNoInteractiveLogin(&profile, targets.SignInSites(config, profile.Kind)) {
		reason := loc.T("This profile needs no interactive sign-in.")
		return &reason
	}
	return nil
}

// openProfileLoginTerminal is the viewer's sign-in terminal route: the same
// daemon-owned login terminal the terminal dashboard opens, restricted to a
// saved and enabled profile and to the signed-in viewer cookie.
func openProfileLoginTerminal(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.LoginTerminalRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := validatePublicIDField("profile_id", request.ProfileID); err != nil {
		return nil, err
	}
	config, err := core.ConfigLoad()
	if err != nil {
		return nil, unreadable(requestLocalizer(ctx).Language(), err)
	}
	profile, ok := config.Profiles[request.ProfileID]
	if !ok || !profile.Enabled {
		return nil, apiErrorBadRequest(requestLocalizer(ctx).T("Save and enable the profile before signing in."))
	}
	return openLoginTerminalRequest(ctx, state, request)
}

func capabilities(state *serverState) core.ProfileCapabilitiesSnapshot {
	snapshot := state.snapshotRx.Borrow()
	return *snapshot.ProfileCapabilities.Get()
}

// renderSettingsPage is `POST /api/v1/settings/page`. Extractors:
// Json<SettingsPageRequest> (body limit maxSettingsBodyBytes).
func renderSettingsPage(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[settingsPageRequest](r, true)
	if err != nil {
		return nil, err
	}
	draft, err := settingsValue(request.Draft)
	if err != nil {
		return nil, JSONDataRejection(err)
	}
	if err := checkDraft(draft); err != nil {
		return nil, err
	}
	settings := settingsIn(request.Language)
	capabilities := capabilities(state)
	unreachable := discover(settings, &draft, &capabilities, state.subagent)
	page, err := renderSettingsDraft(settings, draft, request.Path, unreachable)
	if err != nil {
		return nil, settingsRenderError(err)
	}
	subagentOptions, err := settingsRaw(valueMember(draft, "_subagent_options"))
	if err != nil {
		return nil, newApiError(http.StatusInternalServerError, err.Error())
	}
	reviewerOptions, err := settingsRaw(valueMember(draft, "_reviewer_options"))
	if err != nil {
		return nil, newApiError(http.StatusInternalServerError, err.Error())
	}
	return JSONResponse(http.StatusOK, settingsPageResponse{Page: page, SubagentOptions: subagentOptions, ReviewerOptions: reviewerOptions}), nil
}

// editSettings is `POST /api/v1/settings/edit`. Extractors:
// Json<SettingsEditRequest>.
func editSettings(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[settingsEditRequest](r, true)
	if err != nil {
		return nil, err
	}
	incoming, err := settingsValue(request.Draft)
	if err != nil {
		return nil, JSONDataRejection(err)
	}
	if err := checkDraft(incoming); err != nil {
		return nil, err
	}
	settings := settingsIn(request.Language)
	capabilities := capabilities(state)
	if action, ok := request.Edit.(client.SettingsEditAction); ok {
		var response settingsEditResponse
		switch {
		case action.ID == "review.autoconfigure" && slices.Equal(request.Page, []string{"review"}):
			response, err = autoconfigureSettings(ctx, state, settings, incoming)
		case action.ID == client.MachineTestAction:
			response, err = testMachineSettings(ctx, state, settings, incoming, request.Page, &capabilities)
		case action.ID == client.DetectRuntimesAction && slices.Equal(request.Page, []string{"targets"}):
			response, err = detectRuntimesSettings(ctx, state, settings, incoming, &capabilities)
		case action.ID == client.DetectProfilesAction && slices.Equal(request.Page, []string{"profiles"}):
			response, err = detectProfilesSettings(ctx, state, settings, incoming, &capabilities)
		default:
			return nil, apiErrorBadRequest(settings.Localizer().T("This action is unavailable here."))
		}
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, response), nil
	}
	// Discovery reads the configuration file, and an edit may expand `~`
	// against this user's home directory.
	before := incoming
	unreachable := discover(settings, &before, &capabilities, nil)
	draft := cloneValue(before)
	result, refusal := settings.Apply(&draft, request.Page, request.Edit)
	if refusal == nil {
		notice := result.Notice
		if warning := restoredProfileChangeNotice(settings.Localizer(), before, draft, &capabilities); warning != nil {
			if notice != nil {
				combined := *notice + " " + *warning
				notice = &combined
			} else {
				notice = warning
			}
		}
		// A new model offers its own efforts.
		unreachable := discover(settings, &draft, &capabilities, state.subagent)
		page, err := renderSettingsDraft(settings, draft, result.Page, unreachable)
		if err != nil {
			page, err = renderSettingsDraft(settings, draft, request.Page, unreachable)
		}
		if err != nil {
			return nil, settingsRenderError(err)
		}
		draftRaw, err := settingsRaw(draft)
		if err != nil {
			return nil, newApiError(http.StatusInternalServerError, err.Error())
		}
		return JSONResponse(http.StatusOK, settingsEditResponse{Draft: draftRaw, Page: page, Notice: notice}), nil
	}
	page, err := renderSettingsDraft(settings, before, request.Page, unreachable)
	if err != nil {
		return nil, settingsRenderError(err)
	}
	draftRaw, err := settingsRaw(before)
	if err != nil {
		return nil, newApiError(http.StatusInternalServerError, err.Error())
	}
	text := settings.Localizer().Reason(refusal)
	return JSONResponse(http.StatusOK, settingsEditResponse{Draft: draftRaw, Page: page, Error: &text}), nil
}

// testMachineSettings asks the machine whose page is open what it can run,
// as the terminal's Test does, and adds what it found to the draft. The
// draft is the browser's, with its secrets hidden: only runtimes are added,
// and they hold none. What the machine answered comes back as the notice,
// or as the error when it did not answer or runs nothing, so the page shows
// it beside the machine's settings.
func testMachineSettings(ctx context.Context, state *serverState, settings client.SettingsText, incoming any, page []string, capabilities *core.ProfileCapabilitiesSnapshot) (settingsEditResponse, error) {
	machineID, machine, ok := client.MachineOfPage(incoming, page)
	if !ok {
		return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().T("Enter the machine's SSH host before testing it."))
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return settingsEditResponse{}, err
	}
	detection, err := untilShutdown(ctx, state, shutdownFailure(state), func(ctx context.Context) (client.SetupDetection, error) {
		return backend.MachineDiscoverSetup(ctx, client.DiscoverSetupRequest{
			Scope:    client.DetectScopeRuntimes,
			Machines: []wiretypes.DaemonPair[core.MachineID, core.Machine]{{First: machineID, Second: machine}},
		})
	})
	if err != nil {
		return settingsEditResponse{}, err
	}
	index := slices.IndexFunc(detection.Machines, func(probe wiretypes.MachineRuntimeProbe) bool {
		return probe.MachineID == machineID
	})
	if index < 0 {
		return settingsEditResponse{}, newApiError(http.StatusInternalServerError, "the machine check returned no answer for "+string(machineID))
	}
	probe := detection.Machines[index]
	draft := cloneValue(incoming)
	var added []string
	if _, answered := probe.Finding.(wiretypes.MachineFindingAnswered); answered {
		// The runtimes are decided against the whole configuration, whose
		// hidden values the stored file supplies.
		restored := cloneValue(incoming)
		if stored, ok := storedConfigValue(); ok {
			if _, err := settings.Restore(&restored, stored); err != nil {
				return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().Reason(err))
			}
		}
		current, err := client.ConfigFromDraft(restored)
		if err != nil {
			return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().Reason(err))
		}
		if added, err = client.AddProbedRuntimes(&draft, &current, &probe); err != nil {
			return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().Reason(err))
		}
	}
	answer := settings.DescribeMachineAnswer(
		settings.MachineLabel(string(machineID), machine),
		probe.Finding,
		client.MachineRuntimeIDs(draft, string(machineID)),
		len(added) > 0,
	)
	unreachable := discover(settings, &draft, capabilities, nil)
	rendered, err := renderSettingsDraft(settings, draft, page, unreachable)
	if err != nil {
		return settingsEditResponse{}, settingsRenderError(err)
	}
	draftRaw, err := settingsRaw(draft)
	if err != nil {
		return settingsEditResponse{}, newApiError(http.StatusInternalServerError, err.Error())
	}
	text := answer.Text()
	response := settingsEditResponse{Draft: draftRaw, Page: rendered}
	if answer.Warning {
		response.Error = &text
	} else {
		response.Notice = &text
	}
	return response, nil
}

// detectRuntimesSettings is the Runtimes page's Detect runtimes, as the
// terminal's: it asks this computer and every machine in the draft what they
// can run and adds what it found to the draft. The draft is the browser's,
// with its secrets hidden: only runtimes are added, and they hold none. The
// notice names what was added, then gives each runtime or machine left out a
// line with why and the fix, since the browser has no separate report.
func detectRuntimesSettings(ctx context.Context, state *serverState, settings client.SettingsText, incoming any, capabilities *core.ProfileCapabilitiesSnapshot) (settingsEditResponse, error) {
	// The machines and the runtimes already listed are read from the whole
	// configuration, whose hidden values the stored file supplies.
	restored := cloneValue(incoming)
	if stored, ok := storedConfigValue(); ok {
		if _, err := settings.Restore(&restored, stored); err != nil {
			return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().Reason(err))
		}
	}
	current, err := client.ConfigFromDraft(restored)
	if err != nil {
		return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().F("Review the settings draft before detecting runtimes: %s", settings.Localizer().Reason(err)))
	}
	machines := []wiretypes.DaemonPair[core.MachineID, core.Machine]{}
	for _, id := range slices.Sorted(maps.Keys(current.Machines)) {
		if _, local := current.Machines[id].(core.MachineLocal); !local {
			machines = append(machines, wiretypes.DaemonPair[core.MachineID, core.Machine]{First: id, Second: current.Machines[id]})
		}
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return settingsEditResponse{}, err
	}
	detection, err := untilShutdown(ctx, state, shutdownFailure(state), func(ctx context.Context) (client.SetupDetection, error) {
		return backend.MachineDiscoverSetup(ctx, client.DiscoverSetupRequest{Scope: client.DetectScopeRuntimes, Machines: machines})
	})
	if err != nil {
		return settingsEditResponse{}, err
	}
	draft := cloneValue(incoming)
	merge, err := settings.MergeDetection(&draft, current, detection, nil)
	if err != nil {
		return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().Reason(err))
	}
	text := settings.DetectionNotice(client.DetectScopeRuntimes, merge, nil, "")
	lines := settings.RejectedRuntimeLines(merge.Rejected)
	if len(lines) > 0 {
		text += settings.Localizer().F("\n\nLeft out:\n%s", strings.Join(lines, "\n"))
	}
	unreachable := discover(settings, &draft, capabilities, nil)
	rendered, err := renderSettingsDraft(settings, draft, []string{"targets"}, unreachable)
	if err != nil {
		return settingsEditResponse{}, settingsRenderError(err)
	}
	draftRaw, err := settingsRaw(draft)
	if err != nil {
		return settingsEditResponse{}, newApiError(http.StatusInternalServerError, err.Error())
	}
	response := settingsEditResponse{Draft: draftRaw, Page: rendered}
	// Nothing anywhere can run a session: that is the page's problem to
	// show, not a confirmation. A run that left runtimes out is only half
	// a success, so it warns instead of confirming: green would say the
	// left-out runtime is dealt with when it is not.
	switch {
	case !merge.FoundAny:
		response.Error = &text
	case len(lines) > 0:
		response.Warning = &text
	default:
		response.Notice = &text
	}
	return response, nil
}

// detectProfilesSettings is Agent Profiles' Detect profiles, as the terminal's:
// it asks this computer which coding agents are installed and adds their
// profiles to the draft without saving. The notice names what was added and
// each profile's missing setup from the daemon's readiness probe.
func detectProfilesSettings(ctx context.Context, state *serverState, settings client.SettingsText, incoming any, capabilities *core.ProfileCapabilitiesSnapshot) (settingsEditResponse, error) {
	restored := cloneValue(incoming)
	if stored, ok := storedConfigValue(); ok {
		if _, err := settings.Restore(&restored, stored); err != nil {
			return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().Reason(err))
		}
	}
	current, err := client.ConfigFromDraft(restored)
	if err != nil {
		return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().F("Review the settings draft before detecting profiles: %s", settings.Localizer().Reason(err)))
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return settingsEditResponse{}, err
	}
	detection, err := untilShutdown(ctx, state, shutdownFailure(state), func(ctx context.Context) (client.SetupDetection, error) {
		return backend.MachineDiscoverSetup(ctx, client.DiscoverSetupRequest{Scope: client.DetectScopeProfiles})
	})
	if err != nil {
		return settingsEditResponse{}, err
	}
	draft := cloneValue(incoming)
	merge, err := settings.MergeDetection(&draft, current, detection, nil)
	if err != nil {
		return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().Reason(err))
	}
	text := settings.DetectionNotice(client.DetectScopeProfiles, merge, detection.ProfileReadiness, "")
	unreachable := discover(settings, &draft, capabilities, nil)
	rendered, err := renderSettingsDraft(settings, draft, []string{"profiles"}, unreachable)
	if err != nil {
		return settingsEditResponse{}, settingsRenderError(err)
	}
	draftRaw, err := settingsRaw(draft)
	if err != nil {
		return settingsEditResponse{}, newApiError(http.StatusInternalServerError, err.Error())
	}
	return settingsEditResponse{Draft: draftRaw, Page: rendered, Notice: &text}, nil
}

func autoconfigureSettings(ctx context.Context, state *serverState, settings client.SettingsText, incomingDraft any) (settingsEditResponse, error) {
	loc := settings.Localizer()
	if _, ok := valueMember(incomingDraft, "review").(jsonvalue.Object); !ok {
		return settingsEditResponse{}, apiErrorBadRequestf("a settings draft is incomplete")
	}
	backend := state.subagent
	if backend == nil {
		return settingsEditResponse{}, apiErrorBadRequest(loc.T("Reviewer discovery is unavailable."))
	}
	draft := cloneValue(incomingDraft)
	incoming := incomingDraft
	stored, ok := storedConfigValue()
	if !ok {
		_, err := core.ConfigLoad()
		if err == nil {
			err = errors.New("the stored configuration does not serialize")
		}
		return settingsEditResponse{}, unreadable(loc.Language(), err)
	}
	if _, err := settings.Restore(&draft, stored); err != nil {
		return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().Reason(err))
	}
	config, err := client.ResolvedConfigFromDraft(draft)
	if err != nil {
		return settingsEditResponse{}, apiErrorBadRequest(settings.Localizer().Reason(err))
	}
	backend.WarmProfileCapabilities(&config)
	snapshot := backend.ProfileCapabilitiesSnapshot()
	if snapshot == nil {
		fallback := capabilities(state)
		snapshot = &fallback
	}
	var available []accounts.AvailableProfile
	profileKeys := map[string]string{}
	for id, profile := range config.EnabledProfiles() {
		key := profile.CapabilitiesKey(id)
		profileKeys[id] = key
		entry, ok := snapshot.Profiles[key]
		if !ok || entry.Choices.Kind != core.CapabilityStateReady {
			continue
		}
		choices := entry.Choices.Value
		available = append(available, accounts.AvailableProfile{ID: id, Harness: profile.Kind, Choices: core.ProfileConfig{
			Model:      choices.Model,
			Models:     choices.Models,
			Efforts:    choices.Efforts,
			ObservedAt: 0,
		}})
	}
	// Billing comes from the daemon's quota reports by profile id and from the
	// harness (OpenCode bills per use). A profile the daemon cannot report on,
	// such as one added in this draft, is classified by its harness alone.
	usagePriced := map[string]bool{}
	if candidates, err := backend.ReviewerReadyCandidates(ctx, "", nil); err == nil {
		usagePriced = accounts.UsagePricedProfiles(&candidates)
	}
	for id, profile := range config.EnabledProfiles() {
		if wiretypes.HarnessBilling(profile.Kind) == wiretypes.QuotaBillingUsage {
			usagePriced[id] = true
		}
	}
	configured, known := accounts.AutoconfigureWithEfforts(ctx, available, usagePriced,
		func(probeCtx context.Context, profile, model string) (core.ProfileConfig, error) {
			demand := config
			demand.Review.Reviewers = []core.SubagentChoice{{Model: model}}
			demand.Review.ClearLegacy()
			backend.WarmProfileCapabilities(&demand)
			key, ok := profileKeys[profile]
			if !ok {
				return core.ProfileConfig{}, fmt.Errorf("draft profile %s disappeared", core.RustDebugString(profile))
			}
			for {
				entry, found := core.ProfileCapabilities{}, false
				if latest := backend.ProfileCapabilitiesSnapshot(); latest != nil {
					entry, found = latest.Profiles[key]
				}
				if !found {
					entry, found = snapshot.Profiles[key]
				}
				if found {
					if efforts, ok := entry.Efforts[model]; ok {
						switch efforts.Kind {
						case core.CapabilityStateReady:
							if entry.Choices.Kind != core.CapabilityStateReady {
								return core.ProfileConfig{}, fmt.Errorf("draft profile %s discovery is unavailable", core.RustDebugString(profile))
							}
							choices := entry.Choices.Value
							choices.Efforts = efforts.Value
							return choices, nil
						case core.CapabilityStateFailed:
							return core.ProfileConfig{}, errors.New(efforts.Error)
						default:
						}
					}
				}
				select {
				case <-probeCtx.Done():
					return core.ProfileConfig{}, probeCtx.Err()
				case <-time.After(100 * time.Millisecond):
				}
			}
		})
	reviewers := configured.Reviewers
	if len(reviewers) == 0 {
		return settingsEditResponse{}, apiErrorBadRequest(loc.T("Autoconfigure unavailable: no supported models"))
	}
	var unknown []string
	unknownModels := map[accounts.ReviewModelKey]bool{}
	for key, isKnown := range known {
		if !isKnown {
			unknownModels[key] = true
			unknown = append(unknown, core.FormatHarnessModelLabel(key.Model, &key.Harness))
		}
	}
	sort.Strings(unknown)
	for i := range reviewers {
		key := accounts.ReviewModelKey{Harness: *reviewers[i].Harness, Model: reviewers[i].Model}
		if unknownModels[key] {
			reviewers[i].Effort = nil
		}
	}
	var notices []string
	if len(unknown) != 0 {
		notices = append(notices, loc.F("Could not confirm reviewer efforts for %s (discovery failed or timed out); using defaults.", strings.Join(unknown, ", ")))
	}
	if len(configured.Adjusted) != 0 {
		items := make([]string, len(configured.Adjusted))
		for i, item := range configured.Adjusted {
			used := loc.Tc("effort", "default")
			if item.Used != nil {
				used = *item.Used
			}
			items[i] = loc.F("%s: %s → %s", core.FormatHarnessModelLabel(item.Model, item.Harness), item.Requested, used)
		}
		notices = append(notices, loc.F("Adjusted reviewer efforts: %s", strings.Join(items, ", ")))
	}
	var notice *string
	if len(notices) != 0 {
		joined := strings.Join(notices, " ")
		notice = &joined
	}
	encoded, err := json.Marshal(reviewers)
	if err != nil {
		return settingsEditResponse{}, unreadable(loc.Language(), err)
	}
	reviewersValue, err := jsonvalue.Parse(encoded)
	if err != nil {
		return settingsEditResponse{}, unreadable(loc.Language(), err)
	}
	review, ok := valueMember(draft, "review").(jsonvalue.Object)
	if !ok {
		return settingsEditResponse{}, apiErrorBadRequestf("a settings draft is incomplete")
	}
	review.Set("reviewers", reviewersValue)
	for _, key := range []string{"count", "profile", "effort"} {
		review.SwapDelete(key)
	}
	setValueMember(&draft, "review", review)
	client.RehideRestored(&draft, incoming)
	discover(settings, &draft, ptr(capabilities(state)), backend)
	page, err := renderSettingsDraft(settings, draft, []string{"review"}, nil)
	if err != nil {
		return settingsEditResponse{}, settingsRenderError(err)
	}
	draftRaw, err := settingsRaw(draft)
	if err != nil {
		return settingsEditResponse{}, newApiError(http.StatusInternalServerError, err.Error())
	}
	return settingsEditResponse{Draft: draftRaw, Page: page, Notice: notice}, nil
}

func ptr[T any](value T) *T { return &value }

// saveSettings is `POST /api/v1/settings/save`. Extractors:
// Json<SettingsSaveRequest>.
func saveSettings(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[settingsSaveRequest](r, true)
	if err != nil {
		return nil, err
	}
	original, err := settingsValue(request.Original)
	if err != nil {
		return nil, JSONDataRejection(err)
	}
	draft, err := settingsValue(request.Draft)
	if err != nil {
		return nil, JSONDataRejection(err)
	}
	if err := checkDraft(original); err != nil {
		return nil, err
	}
	if err := checkDraft(draft); err != nil {
		return nil, err
	}
	// A save is short daemon-owned work. While an upgrade handoff waits it is
	// refused exactly as the closed gate refuses a request, before anything is
	// written, so the viewer keeps the draft and sends the same save to the
	// next daemon.
	admission, err := state.upgradeGate.EnterUnlessDraining("settings save")
	if err != nil {
		return upgradePendingResponse(), nil
	}
	defer admission.Release()
	settings := settingsIn(request.Language)
	document, err := saveDraftSettings(settings, original, draft, request.Page, ptr(capabilities(state)))
	if err != nil {
		return nil, err
	}
	reloadConfigAfterSettingsSave(ctx, state)
	return JSONResponse(http.StatusOK, document), nil
}

// settingsConfigReloader is implemented by a backend that can install an
// edited configuration file into its live runtime before the next request.
// Without it, the daemon's file poller would catch up later, and a sign-in
// started right after saving a new profile could not find it.
type settingsConfigReloader interface {
	ReloadConfig(context.Context) error
}

// managedProfilePreparer installs a managed profile's pinned harness on the
// daemon host before the profile is saved and its sign-in flow opens.
type managedProfilePreparer interface {
	PrepareManagedProfile(context.Context, core.HarnessProfile) error
}

func reloadConfigAfterSettingsSave(ctx context.Context, state *serverState) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return
	}
	reloader, ok := backend.(settingsConfigReloader)
	if !ok {
		return
	}
	if err := reloader.ReloadConfig(ctx); err != nil {
		slog.Warn("could not reload configuration after settings save", "error", err)
	}
}

func saveDraftSettings(settings client.SettingsText, original, draft any, page []string, capabilities *core.ProfileCapabilitiesSnapshot) (settingsDocument, error) {
	return saveDraftSettingsWithExtraSecrets(settings, original, draft, page, capabilities, nil)
}

// saveDraftSettingsWithExtraSecrets saves original to draft, writing
// extraSecrets to the secrets file before the configuration that references
// them is validated. Values in extraSecrets are also scrubbed from failures.
func saveDraftSettingsWithExtraSecrets(settings client.SettingsText, original, draft any, page []string, capabilities *core.ProfileCapabilitiesSnapshot, extraSecrets map[string]string) (settingsDocument, error) {
	loc := settings.Localizer()
	current, err := core.ConfigLoad()
	if err != nil {
		return settingsDocument{}, unreadable(loc.Language(), err)
	}
	stored, err := configValue(current)
	if err != nil {
		return settingsDocument{}, unreadable(loc.Language(), err)
	}
	secrets, err := settings.Restore(&original, stored)
	if err != nil {
		return settingsDocument{}, apiErrorBadRequest(loc.Reason(err))
	}
	draftSecrets, err := settings.Restore(&draft, stored)
	if err != nil {
		return settingsDocument{}, apiErrorBadRequest(loc.Reason(err))
	}
	secrets = append(secrets, draftSecrets...)
	for _, value := range extraSecrets {
		if value != "" {
			secrets = append(secrets, value)
		}
	}
	refused := func(err error) *apiError {
		status, message := http.StatusBadRequest, loc.Reason(err)
		var conflict *client.EditConflict
		if errors.As(err, &conflict) {
			status, message = http.StatusConflict, settings.Conflict(conflict)
		}
		return newApiError(status, settings.Scrub(message, secrets))
	}
	updatedConfig, err := client.ConfigFromDraft(draft)
	if err != nil {
		return settingsDocument{}, refused(err)
	}
	if len(extraSecrets) > 0 {
		if err := updatedConfig.Validate(); err != nil {
			return settingsDocument{}, refused(err)
		}
		if err := core.SaveSecrets(core.SecretsPathBeside(core.ConfigPath()), extraSecrets); err != nil {
			return settingsDocument{}, refused(err)
		}
	}
	updatedBytes, err := core.SerdeJSON(updatedConfig)
	if err != nil {
		return settingsDocument{}, refused(err)
	}
	sessions, err := store.LoadState()
	if err != nil {
		return settingsDocument{}, newApiError(http.StatusServiceUnavailable, loc.F("Settings could not read session state: %v", err))
	}
	originalBytes, err := jsonvalue.Marshal(original)
	if err != nil {
		return settingsDocument{}, refused(err)
	}
	saved, err := client.SaveAtWithCapabilities(core.ConfigPath(), string(originalBytes), string(updatedBytes), &sessions, capabilities)
	if err != nil {
		return settingsDocument{}, refused(err)
	}
	local := saved.WithLocalTargets()
	document, err := settingsDocumentOf(settings, &local, page, capabilities)
	if err != nil {
		return settingsDocument{}, unreadable(loc.Language(), err)
	}
	if saved.ReviewWithoutOracle() {
		document.Warnings = []string{loc.T(client.ReviewWithoutOracleWarning)}
	}
	return document, nil
}

// managedProfileSettings is Set up managed: add a managed profile to the
// browser's draft, store a key-only agent's API key in secrets.toml, save
// through the normal settings path, and tell the viewer which profile to sign
// in to when the harness needs an interactive login.
func managedProfileSettings(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[managedProfileRequest](r, true)
	if err != nil {
		return nil, err
	}
	original, err := settingsValue(request.Original)
	if err != nil {
		return nil, JSONDataRejection(err)
	}
	draftIn, err := settingsValue(request.Draft)
	if err != nil {
		return nil, JSONDataRejection(err)
	}
	if err := checkDraft(original); err != nil {
		return nil, err
	}
	if err := checkDraft(draftIn); err != nil {
		return nil, err
	}
	settings := settingsIn(request.Language)
	loc := settings.Localizer()
	var kind core.HarnessKind
	if err := kind.UnmarshalText([]byte(request.Harness)); err != nil || !client.IsManagedSetupHarness(kind) {
		return nil, apiErrorBadRequest(loc.T("That agent is not available for managed setup."))
	}
	draft := cloneValue(draftIn)
	result, err := client.AddManagedProfile(&draft, kind, request.Key)
	if err != nil {
		var keyRequired *client.ManagedKeyRequiredError
		if errors.As(err, &keyRequired) {
			return nil, apiErrorBadRequest(loc.F("Enter %s to save it.", keyRequired.Variable))
		}
		return nil, apiErrorBadRequest(loc.Reason(err))
	}
	// A draining daemon refuses the save below; do not spend a download first.
	if state.upgradeGate.IsDraining() {
		return upgradePendingResponse(), nil
	}
	// Install the exact pinned harness before saving the profile, so a failed
	// download leaves the draft untouched and setup cannot report success
	// without the agent that will run sessions. The install takes no upgrade
	// admission: daemon handoff cancels this request and does not wait for it.
	if backend, backendErr := dashboardBackend(state); backendErr == nil {
		if preparer, ok := backend.(managedProfilePreparer); ok {
			profile := core.NewHarnessProfile(kind, kind.ManagedProfileHome(result.ProfileID))
			if err := preparer.PrepareManagedProfile(ctx, profile); err != nil {
				return nil, newApiError(http.StatusBadGateway, loc.F("Could not install %s: %v", kind.DisplayName(), err))
			}
		}
	}
	admission, err := state.upgradeGate.EnterUnlessDraining("settings managed profile")
	if err != nil {
		return upgradePendingResponse(), nil
	}
	defer admission.Release()
	document, err := saveDraftSettingsWithExtraSecrets(
		settings, original, draft, []string{"profiles", result.ProfileID},
		ptr(capabilities(state)), result.Secrets,
	)
	if err != nil {
		return nil, err
	}
	reloadConfigAfterSettingsSave(ctx, state)
	return JSONResponse(http.StatusOK, managedProfileResponse{
		settingsDocument: document,
		ProfileID:        result.ProfileID,
		SignIn:           result.SignIn,
	}), nil
}

// pushKey is the VAPID public material only; the private key never leaves the
// data directory.
func pushKey(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	key, err := store.Blocking(ctx, func() (string, error) {
		vapid, err := store.VapidLoad()
		if err != nil {
			return "", err
		}
		return vapid.Public(), nil
	})
	if err != nil {
		return nil, unreadable(l10n.English, err)
	}
	return JSONResponse(http.StatusOK, struct {
		PublicKey string `json:"public_key"`
	}{PublicKey: key}), nil
}

// pushDeviceQuery is the query of the push device status.
type pushDeviceQuery struct {
	Endpoint string `json:"endpoint"`
}

// pushDeviceStatus is `GET /api/v1/push/status`. Extractors:
// Query<PushDeviceQuery>.
func pushDeviceStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[pushDeviceQuery](r, false)
	if err != nil {
		return nil, err
	}
	status, err := store.Blocking(ctx, func() (json.RawMessage, error) {
		return store.PushDeviceStatus(query.Endpoint)
	})
	if err != nil {
		return nil, unreadable(l10n.English, err)
	}
	return JSONResponse(http.StatusOK, status), nil
}
