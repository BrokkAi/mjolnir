package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// profileSettingsBackend answers the profile discovery, sign-in status and
// login-terminal operations the web Settings profile routes use.
type profileSettingsBackend struct {
	*profileBackend
	detection   client.SetupDetection
	asked       []client.DiscoverSetupRequest
	statuses    client.ProfileLoginStatuses
	loginID     string
	loginStream *scriptedStream
	loginAsked  *client.LoginTerminalRequest
	inputs      []client.TerminalInput
	reloads     int
	prepared    []core.HarnessProfile
	prepareErr  error
}

func (b *profileSettingsBackend) ReloadConfig(context.Context) error {
	b.reloads++
	return nil
}

func (b *profileSettingsBackend) PrepareManagedProfile(_ context.Context, profile core.HarnessProfile) error {
	b.prepared = append(b.prepared, profile)
	return b.prepareErr
}

func (b *profileSettingsBackend) MachineDiscoverSetup(_ context.Context, request client.DiscoverSetupRequest) (client.SetupDetection, error) {
	b.asked = append(b.asked, request)
	return b.detection, nil
}

func (b *profileSettingsBackend) MachineProfileLoginStatuses(context.Context) (client.ProfileLoginStatuses, error) {
	return b.statuses, nil
}

func (b *profileSettingsBackend) TerminalOpenLogin(request client.LoginTerminalRequest, shutdown context.Context) (string, TerminalStream, error) {
	b.loginAsked = &request
	id := b.loginID
	if id == "" {
		id = "login-1"
	}
	if b.loginStream == nil {
		b.loginStream = newScriptedStream()
	}
	return id, b.loginStream, nil
}

func (b *profileSettingsBackend) TerminalSendLoginInput(_ context.Context, id string, input client.TerminalInput) error {
	b.inputs = append(b.inputs, input)
	return nil
}

func profileSettingsApp(t *testing.T, backend DashboardBackend) http.Handler {
	t.Helper()
	server := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: backend}, nil, absentPreferencesPath(t), nil)
	return serve(server.options)
}

func settingsActions(page any) []any {
	actions, _ := valueMember(page, "actions").([]any)
	return actions
}

func TestTheWebSettingsProfilesPageOffersConnectionActionsAndExplainsDisabledSignIn(t *testing.T) {
	if !inIsolatedStore(t, "TestTheWebSettingsProfilesPageOffersConnectionActionsAndExplainsDisabledSignIn") {
		return
	}
	path := core.ConfigPath()
	directory := filepath.Dir(path)
	for _, name := range []string{"claude-home", "dsh-home", "off-home"} {
		if err := os.MkdirAll(filepath.Join(directory, name), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(t, path, `version = `+itoa(core.ConfigVersion)+`

[profiles.claude]
kind = "claude"
home = `+jsonString(filepath.Join(directory, "claude-home"))+`

[profiles.dsh]
kind = "dsh"
home = `+jsonString(filepath.Join(directory, "dsh-home"))+`

[profiles.dsh.environment]
DEEPSEEK_API_KEY = "sk-dsh-literal"

[profiles.vertex]
kind = "claude"
home = `+jsonString(filepath.Join(directory, "claude-home"))+`

[profiles.vertex.environment]
CLAUDE_CODE_USE_VERTEX = "1"

[profiles.off]
kind = "codex"
enabled = false
home = `+jsonString(filepath.Join(directory, "off-home"))+`
`)
	backend := &profileSettingsBackend{profileBackend: &profileBackend{}}
	app := profileSettingsApp(t, backend)
	cookie := loginCookie(t, app)

	for _, route := range []struct{ path, body string }{
		{"/api/v1/settings/profiles/login-statuses", ""},
		{"/api/v1/settings/profiles/login-terminal", `{"profile_id":"claude","cols":80,"rows":24}`},
		{"/api/v1/settings/profiles/login-terminal/abc/input", `{"Bytes":[97]}`},
		{"/api/v1/settings/profiles/managed", `{"original":{},"draft":{},"harness":"claude"}`},
	} {
		method := http.MethodPost
		response := request(app, method, route.path, map[string]string{"Authorization": "Bearer test-api-token", "Content-Type": "application/json"}, route.body)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("%s with an API token = %d, want 401", route.path, response.Code)
		}
	}

	status, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	if status != http.StatusOK {
		t.Fatalf("open settings: %d %s", status, body)
	}
	opened := mustParse(t, body)
	draft := valueMember(opened, "draft")

	page := func(pagePath ...any) any {
		t.Helper()
		request := jsonvalue.Object{{Key: "draft", Value: draft}, {Key: "path", Value: append([]any{}, pagePath...)}}
		status, body := settingsRequest(app, cookie, "/api/v1/settings/page", ptr(mustMarshal(t, request)))
		if status != http.StatusOK {
			t.Fatalf("page %v: %d %s", pagePath, status, body)
		}
		return mustParse(t, body)
	}
	edit := func(pagePath []string, change string) any {
		t.Helper()
		request := jsonvalue.Object{
			{Key: "draft", Value: draft},
			{Key: "page", Value: mustParse(t, mustMarshal(t, pagePath))},
			{Key: "edit", Value: mustParse(t, change)},
		}
		status, body := settingsRequest(app, cookie, "/api/v1/settings/edit", ptr(mustMarshal(t, request)))
		if status != http.StatusOK {
			t.Fatalf("edit %v %s: %d %s", pagePath, change, status, body)
		}
		response := mustParse(t, body)
		draft = valueMember(response, "draft")
		return response
	}
	action := func(page any, id string) any {
		actions, _ := valueMember(page, "actions").([]any)
		for _, candidate := range actions {
			if valueMember(candidate, "id") == id {
				return candidate
			}
		}
		return nil
	}

	profiles := valueMember(page("profiles"), "page")
	if action(profiles, client.DetectProfilesAction) == nil || action(profiles, client.ManagedSetupAction) == nil {
		t.Fatalf("Agent Profiles offers no detection or managed setup: %s", mustMarshal(t, profiles))
	}
	managed, _ := valueMember(profiles, "managed_setup").([]any)
	if len(managed) != len(client.ManagedSetupHarnesses) {
		t.Fatalf("managed setup has %d choices, want %d", len(managed), len(client.ManagedSetupHarnesses))
	}
	foundCodex := false
	for _, choice := range managed {
		if valueMember(choice, "kind") != string(core.HarnessKindCodex) {
			continue
		}
		foundCodex = valueMember(choice, "name") == core.HarnessKindCodex.DisplayName() &&
			valueMember(choice, "description") == "ChatGPT subscription or an OpenAI-compatible provider" &&
			valueMember(choice, "login") == true
	}
	if !foundCodex {
		t.Fatalf("Codex managed choice = %s", mustMarshal(t, profiles))
	}
	if !strings.Contains(mustMarshal(t, profiles), `"kind":"open-code"`) {
		t.Fatalf("managed choices lack the wire value for OpenCode: %s", mustMarshal(t, profiles))
	}

	claude := valueMember(page("profiles", "claude"), "page")
	if login := action(claude, client.ProfileLoginAction); login == nil || valueMember(login, "label") != "Sign in" || valueMember(login, "disabled_reason") != nil {
		t.Fatalf("saved claude Sign in = %s", mustMarshal(t, claude))
	}
	if notice := mustMarshal(t, valueMember(claude, "notices")); strings.Contains(notice, "terminal") || strings.Contains(notice, "mj login") {
		t.Fatalf("profile page still points at the terminal: %s", mustMarshal(t, claude))
	}

	changed := edit([]string{"profiles", "claude"}, `{"kind": "set", "path": ["profiles", "claude", "home"], "text": "/tmp/another-home"}`)
	if reason := valueMember(action(valueMember(changed, "page"), client.ProfileLoginAction), "disabled_reason"); reason != "Save changes to the profile before signing in." {
		t.Fatalf("changed profile Sign in reason = %v", reason)
	}

	added := edit([]string{"profiles"}, `{"kind": "add", "path": ["profiles"], "name": "fresh"}`)
	if reason := valueMember(action(valueMember(added, "page"), client.ProfileLoginAction), "disabled_reason"); reason != "Save the profile before signing in." {
		t.Fatalf("unsaved profile Sign in reason = %v", reason)
	}

	if reason := valueMember(action(valueMember(page("profiles", "off"), "page"), client.ProfileLoginAction), "disabled_reason"); reason != "Enable the profile before signing in." {
		t.Fatalf("disabled profile Sign in reason = %v", reason)
	}
	for _, id := range []string{"dsh", "vertex"} {
		if reason := valueMember(action(valueMember(page("profiles", id), "page"), client.ProfileLoginAction), "disabled_reason"); reason != "This profile needs no interactive sign-in." {
			t.Fatalf("%s profile Sign in reason = %v", id, reason)
		}
	}
}

func TestTheWebSettingsDetectProfilesAddsFoundAgentsToTheDraft(t *testing.T) {
	if !inIsolatedStore(t, "TestTheWebSettingsDetectProfilesAddsFoundAgentsToTheDraft") {
		return
	}
	path := core.ConfigPath()
	directory := filepath.Dir(path)
	home := filepath.Join(directory, "claude-home")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, `version = `+itoa(core.ConfigVersion)+`

[profiles.claude]
kind = "claude"
home = `+jsonString(home)+`
`)
	beforeFile := readText(t, path)
	detectedConfig := core.DefaultConfig()
	detectedConfig.Profiles = map[string]core.HarnessProfile{
		"codex-found": core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(directory, "codex-found")),
	}
	missing := "sign in to Codex"
	backend := &profileSettingsBackend{
		profileBackend: &profileBackend{},
		detection: client.SetupDetection{
			Scope:            client.DetectScopeProfiles,
			Config:           detectedConfig,
			ProfileReadiness: map[string]*string{"codex-found": &missing},
		},
	}
	app := profileSettingsApp(t, backend)
	cookie := loginCookie(t, app)
	status, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	if status != http.StatusOK {
		t.Fatalf("open settings: %d %s", status, body)
	}
	draft := valueMember(mustParse(t, body), "draft")
	requestBody := mustMarshal(t, jsonvalue.Object{
		{Key: "draft", Value: draft},
		{Key: "page", Value: mustParse(t, `["profiles"]`)},
		{Key: "edit", Value: mustParse(t, `{"kind": "action", "id": "profiles.detect"}`)},
	})
	status, body = settingsRequest(app, cookie, "/api/v1/settings/edit", &requestBody)
	if status != http.StatusOK {
		t.Fatalf("detect profiles: %d %s", status, body)
	}
	if len(backend.asked) != 1 || backend.asked[0].Scope != client.DetectScopeProfiles {
		t.Fatalf("asked %+v, want one profile detection", backend.asked)
	}
	response := mustParse(t, body)
	notice, _ := valueMember(response, "notice").(string)
	if !strings.Contains(notice, "Added agent profiles: codex-found.") || !strings.Contains(notice, "codex-found: sign in to Codex") {
		t.Fatalf("notice = %q", notice)
	}
	added := valueMember(valueMember(valueMember(response, "draft"), "profiles"), "codex-found")
	if added == nil || valueMember(added, "kind") != "codex" {
		t.Fatalf("detected profile was not added to the draft: %s", mustMarshal(t, response))
	}
	if after := readText(t, path); after != beforeFile {
		t.Fatalf("Detect profiles changed the configuration file:\n%s", after)
	}
}

func TestTheWebSettingsManagedProfileSavesAndOpensSignIn(t *testing.T) {
	if !inIsolatedStore(t, "TestTheWebSettingsManagedProfileSavesAndOpensSignIn") {
		return
	}
	t.Setenv("DEEPSEEK_API_KEY", "")
	path := core.ConfigPath()
	directory := filepath.Dir(path)
	home := filepath.Join(directory, "claude-home")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, `version = `+itoa(core.ConfigVersion)+`

[profiles.claude]
kind = "claude"
home = `+jsonString(home)+`
`)
	backend := &profileSettingsBackend{profileBackend: &profileBackend{}}
	app := profileSettingsApp(t, backend)
	cookie := loginCookie(t, app)
	status, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	if status != http.StatusOK {
		t.Fatalf("open settings: %d %s", status, body)
	}
	opened := mustParse(t, body)
	original := valueMember(opened, "original")
	draft := valueMember(opened, "draft")

	managed := func(harness string, key *string) (int, string, any) {
		t.Helper()
		body := jsonvalue.Object{
			{Key: "original", Value: original},
			{Key: "draft", Value: draft},
			{Key: "harness", Value: harness},
		}
		if key != nil {
			body.Set("key", *key)
		}
		encoded := mustMarshal(t, body)
		status, answer := settingsRequest(app, cookie, "/api/v1/settings/profiles/managed", &encoded)
		return status, answer, mustParse(t, answer)
	}

	status, answer, response := managed("claude", nil)
	if status != http.StatusOK {
		t.Fatalf("managed claude: %d %s", status, answer)
	}
	if valueMember(response, "profile_id") != "claude-2" || valueMember(response, "sign_in") != true || backend.reloads != 1 {
		t.Fatalf("managed claude response = %s (reloads %d)", answer, backend.reloads)
	}
	if len(backend.prepared) != 1 || backend.prepared[0].Kind != core.HarnessKindClaude ||
		filepath.Base(backend.prepared[0].Home) != "claude" {
		t.Fatalf("prepared profiles = %+v", backend.prepared)
	}
	page := valueMember(response, "page")
	if path := mustMarshal(t, valueMember(page, "path")); path != `["profiles","claude-2"]` {
		t.Fatalf("page path = %s", path)
	}
	if actions := settingsActions(page); len(actions) == 0 || valueMember(actions[0], "id") != client.ProfileLoginAction ||
		valueMember(actions[0], "disabled_reason") != nil {
		t.Fatalf("new profile's Sign in = %s", mustMarshal(t, page))
	}
	config, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	created := config.Profiles["claude-2"]
	if created.Kind != core.HarnessKindClaude || !strings.HasSuffix(filepath.ToSlash(created.Home), "/profiles/claude-2/claude") {
		t.Fatalf("saved claude-2 = %+v", created)
	}
	original = valueMember(response, "original")
	draft = valueMember(response, "draft")

	status, answer, _ = managed("dsh", nil)
	if status != http.StatusBadRequest || !strings.Contains(answer, "Enter DEEPSEEK_API_KEY to save it.") {
		t.Fatalf("managed dsh without key: %d %s", status, answer)
	}
	config, err = core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := config.Profiles["dsh"]; found {
		t.Fatal("a refused managed setup saved a profile")
	}

	const key = "sk-managed-secret-42"
	keyPtr := key
	status, answer, response = managed("dsh", &keyPtr)
	if status != http.StatusOK {
		t.Fatalf("managed dsh: %d %s", status, answer)
	}
	if valueMember(response, "profile_id") != "dsh" || valueMember(response, "sign_in") != false {
		t.Fatalf("managed dsh response = %s", answer)
	}
	if len(backend.prepared) != 2 || backend.prepared[1].Kind != core.HarnessKindDsh {
		t.Fatalf("prepared profiles = %+v", backend.prepared)
	}
	if strings.Contains(answer, key) {
		t.Fatalf("the managed API key reached the response: %s", answer)
	}
	if strings.Contains(readText(t, path), key) {
		t.Fatal("the managed API key was written into config.toml")
	}
	secrets := readText(t, core.SecretsPathBeside(path))
	if !strings.Contains(secrets, `DEEPSEEK_API_KEY = "`+key+`"`) {
		t.Fatalf("secrets.toml = %q", secrets)
	}
	if !strings.Contains(readText(t, path), `from_secret = "DEEPSEEK_API_KEY"`) {
		t.Fatalf("config.toml does not reference the saved secret:\n%s", readText(t, path))
	}
	config, err = core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	reference, ok := config.Profiles["dsh"].Environment.Get("DEEPSEEK_API_KEY", core.ThisMachineOS())
	if !ok || reference != key {
		t.Fatalf("DSH environment = %v (%v)", reference, ok)
	}
	if actions := settingsActions(valueMember(response, "page")); len(actions) == 0 ||
		valueMember(actions[0], "disabled_reason") != "This profile needs no interactive sign-in." {
		t.Fatalf("DSH Sign in = %s", mustMarshal(t, valueMember(response, "page")))
	}

	// A failed install leaves the draft unsaved and tells the viewer why.
	backend.prepareErr = errors.New("download refused")
	status, answer, _ = managed("dsh", &keyPtr)
	if status != http.StatusBadGateway || !strings.Contains(answer, "Could not install DSH: download refused") {
		t.Fatalf("managed setup with failed install: %d %s", status, answer)
	}
	config, err = core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := config.Profiles["dsh-2"]; found {
		t.Fatal("a failed install saved a profile")
	}
	backend.prepareErr = nil
	status, answer, response = managed("antigravity", nil)
	if status != http.StatusOK || valueMember(response, "profile_id") != "antigravity" || valueMember(response, "sign_in") != true {
		t.Fatalf("managed antigravity: %d %s", status, answer)
	}
	if len(backend.prepared) == 0 || backend.prepared[len(backend.prepared)-1].Kind != core.HarnessKindAntigravity {
		t.Fatalf("prepared profiles = %+v", backend.prepared)
	}
}

func TestTheWebSettingsProfileLoginTerminalStreamsAndTakesInput(t *testing.T) {
	if !inIsolatedStore(t, "TestTheWebSettingsProfileLoginTerminalStreamsAndTakesInput") {
		return
	}
	path := core.ConfigPath()
	directory := filepath.Dir(path)
	home := filepath.Join(directory, "claude-home")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, `version = `+itoa(core.ConfigVersion)+`

[profiles.claude]
kind = "claude"
home = `+jsonString(home)+`

[profiles.off]
kind = "codex"
enabled = false
home = `+jsonString(filepath.Join(directory, "off-home"))+`
`)
	backend := &profileSettingsBackend{
		profileBackend: &profileBackend{},
		statuses:       client.ProfileLoginStatuses{"claude": core.LoginStatusSignedOut{}},
		loginStream:    newScriptedStream(),
	}
	server := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: backend}, nil, absentPreferencesPath(t), nil)
	server.options.SetLoopbackToken("terminal-token")
	app := serve(server.options)
	cookie := loginCookie(t, app)

	status, body := settingsRequest(app, cookie, "/api/v1/settings/profiles/login-statuses", ptr(""))
	if status != http.StatusOK || !strings.Contains(body, `"claude":"SignedOut"`) {
		t.Fatalf("statuses = %d %s", status, body)
	}

	httpServer := httptest.NewServer(app)
	defer httpServer.Close()
	open := func(profileID string, headers map[string]string) *http.Response {
		t.Helper()
		httpRequest, err := http.NewRequest(http.MethodPost, httpServer.URL+"/api/v1/settings/profiles/login-terminal",
			strings.NewReader(`{"profile_id":`+jsonString(profileID)+`,"cols":80,"rows":24}`))
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range headers {
			httpRequest.Header.Set(name, value)
		}
		httpRequest.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(httpRequest)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}

	for _, refused := range []struct {
		profileID string
		headers   map[string]string
	}{
		{"claude", map[string]string{"Authorization": "Bearer test-api-token"}},
		{"claude", map[string]string{"Authorization": "Bearer terminal-token"}},
	} {
		response := open(refused.profileID, refused.headers)
		response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("login terminal with %v = %d, want 401", refused.headers, response.StatusCode)
		}
	}
	if backend.loginAsked != nil {
		t.Fatal("a refused login terminal request reached the backend")
	}
	for _, profileID := range []string{"missing", "off"} {
		response := open(profileID, map[string]string{"Cookie": cookie})
		answer, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(answer), "Save and enable the profile before signing in.") {
			t.Fatalf("login terminal for %s = %d %s", profileID, response.StatusCode, answer)
		}
	}

	response := open("claude", map[string]string{"Cookie": cookie})
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get(client.LoginTerminalIDHeader) != "login-1" ||
		response.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("open login terminal = %d %v", response.StatusCode, response.Header)
	}
	if backend.loginAsked == nil || *backend.loginAsked != (client.LoginTerminalRequest{ProfileID: "claude", Cols: 80, Rows: 24}) {
		t.Fatalf("login terminal request = %+v", backend.loginAsked)
	}
	chunk := []byte(`{"Bytes":[104,105]}` + "\n")
	backend.loginStream.chunks <- TerminalChunk{Bytes: chunk}
	line := make([]byte, len(chunk))
	if _, err := io.ReadFull(response.Body, line); err != nil {
		t.Fatal(err)
	}
	if string(line) != string(chunk) {
		t.Fatalf("output = %q, want %q", line, chunk)
	}

	inputRequest, err := http.NewRequest(http.MethodPost, httpServer.URL+"/api/v1/settings/profiles/login-terminal/login-1/input",
		strings.NewReader(`{"Bytes":[97,98]}`))
	if err != nil {
		t.Fatal(err)
	}
	inputRequest.Header.Set("Cookie", cookie)
	inputRequest.Header.Set("Content-Type", "application/json")
	inputResponse, err := http.DefaultClient.Do(inputRequest)
	if err != nil {
		t.Fatal(err)
	}
	inputResponse.Body.Close()
	if inputResponse.StatusCode != http.StatusNoContent {
		t.Fatalf("login terminal input = %d", inputResponse.StatusCode)
	}
	if len(backend.inputs) != 1 {
		t.Fatalf("inputs = %v", backend.inputs)
	}
	if typed, ok := backend.inputs[0].(client.TerminalInputBytes); !ok || string(typed.Bytes) != "ab" {
		t.Fatalf("input = %#v", backend.inputs[0])
	}
}

func itoa(value int) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func jsonString(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}
