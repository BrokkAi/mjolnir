// Port of the settings tests of mj-server/src/server/tests.rs. Each runs in an
// isolated store of its own (inIsolatedStore), because the routes read and
// write the configuration file.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// settingsRequest is `settings_request`: a GET without a body, a POST with one,
// both with the cookie and a JSON content type.
func settingsRequest(app http.Handler, cookie, uri string, body *string) (int, string) {
	method, text := http.MethodGet, ""
	if body != nil {
		method, text = http.MethodPost, *body
	}
	response := request(app, method, uri, map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, text)
	return response.Code, response.Body.String()
}

func mustParse(t *testing.T, text string) any {
	t.Helper()
	value, err := jsonvalue.Parse([]byte(text))
	if err != nil {
		t.Fatalf("%q is not JSON: %v", text, err)
	}
	return value
}

func mustMarshal(t *testing.T, value any) string {
	t.Helper()
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// capabilitiesFor is the `serde_json::from_value(json!({"profiles": {identity:
// ...}}))` the tests publish: what the daemon has discovered for one profile.
func capabilitiesFor(t *testing.T, identity, profile string) core.ProfileCapabilitiesSnapshot {
	t.Helper()
	var capabilities core.ProfileCapabilitiesSnapshot
	if err := json.Unmarshal([]byte(`{"profiles": {`+strconv.Quote(identity)+`: `+profile+`}}`), &capabilities); err != nil {
		t.Fatal(err)
	}
	return capabilities
}

func writeConfig(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o666); err != nil {
		t.Fatal(err)
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The settings routes over a configuration file in an isolated store: what the
// viewer is sent for a draft holding literal secrets, a page, an accepted and a
// refused edit, and the save. The recorded exchange is also the fixture the
// browser test replays, so both sides agree on its shape.
// Hard-won: isolated children inherited MJ_INSTANCE from the test process, which moved the default viewer port in the golden.
func TestSettingsRoutesHideLiteralSecretsAndSaveThroughTheSharedModel(t *testing.T) {
	if !inIsolatedStore(t, "TestSettingsRoutesHideLiteralSecretsAndSaveThroughTheSharedModel") {
		return
	}
	const secret = "sk-literal-secret-6c1f2a"
	const runtimeSecret = "runtime-literal-secret-91d0"
	const mcpSecret = "mcp-literal-secret-4e7b"
	path := core.ConfigPath()
	directory := filepath.Dir(path)
	home := filepath.Join(directory, "claude-home")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, fmt.Sprintf(
		"version = %d\n\n"+
			"[profiles.claude]\nkind = \"claude\"\nhome = %s\n\n"+
			"[profiles.claude.environment]\nANTHROPIC_API_KEY = \"%s\"\n"+
			"PROXY_TOKEN = { from_secret = \"PROXY_TOKEN\" }\n\n"+
			"[targets.lab]\nkind = \"podman\"\nimage = \"example.test/lab:1\"\n\n"+
			"[targets.lab.environment]\nLAB_TOKEN = \"%s\"\n\n"+
			"[targets.podman]\nkind = \"podman\"\nimage = \"%s\"\n\n"+
			"[targets.docker]\nkind = \"docker\"\nimage = \"%s\"\n\n"+
			"[targets.apple-container]\nkind = \"apple-container\"\nimage = \"example.test/apple:1\"\n\n"+
			"[targets.localhost]\nkind = \"bare\"\n\n"+
			"[mcp.servers.docs]\ncommand = \"npx\"\nargs = [\"-y\", \"docs-mcp\"]\n\n"+
			"[mcp.servers.docs.env]\nDOCS_KEY = \"%s\"\n"+
			"DOCS_TOKEN = { from_secret = \"DOCS_TOKEN\" }\n",
		core.ConfigVersion, strconv.Quote(home), secret, runtimeSecret, core.DefaultSessionImage, core.DefaultSessionImage, mcpSecret))
	// The daemon has discovered what the profile offers, keyed by its
	// configured installation, which includes the environment the browser never
	// sees.
	loaded, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	identity := loaded.Profiles["claude"].CapabilitiesKey("claude")
	capabilities := capabilitiesFor(t, identity, `{
		"choices": {"status": "ready", "value": {"model": null, "observed_at": 0, "efforts": [],
			"models": [
				{"value": "opus", "name": "Opus", "description": null},
				{"value": "sonnet", "name": "Sonnet", "description": null}
			]}},
		"efforts": {"opus": {"status": "ready", "value": [
			{"value": "high", "name": "High", "description": null},
			{"value": "max", "name": "Max", "description": null}
		]}}
	}`)
	snapshot := anySnapshot()
	snapshot.ProfileCapabilities = core.NewSharedSnapshot(capabilities)
	app := serve(newTestServer(t, snapshot).options)
	cookie := loginCookie(t, app)

	for _, target := range []struct{ method, uri string }{
		{http.MethodGet, "/api/v1/settings"},
		{http.MethodPost, "/api/v1/settings/page"},
		{http.MethodPost, "/api/v1/settings/edit"},
		{http.MethodPost, "/api/v1/settings/save"},
	} {
		response := request(app, target.method, target.uri,
			map[string]string{"Authorization": "Bearer test-api-token", "Content-Type": "application/json"}, "{}")
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s = %d, want 401", target.method, target.uri, response.Code)
		}
		if got := response.Header().Get(APIVersionHeader); got != "1" {
			t.Fatalf("%s = %q, want 1", APIVersionHeader, got)
		}
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("cache-control = %q, want no-store", got)
		}
	}

	environments := func(value any) any {
		return jsonvalue.Object{
			{Key: "profiles.claude", Value: valueMember(valueMember(valueMember(value, "profiles"), "claude"), "environment")},
			{Key: "targets.lab", Value: valueMember(valueMember(valueMember(value, "targets"), "lab"), "environment")},
			{Key: "mcp.servers.docs", Value: valueMember(valueMember(valueMember(valueMember(value, "mcp"), "servers"), "docs"), "env")},
		}
	}
	var exchange []any
	var bodies []string
	record := func(uri string, sent any, status int, body string) any {
		bodies = append(bodies, body)
		response := mustParse(t, body)
		summary := jsonvalue.Object{}
		for _, field := range []string{"original", "draft"} {
			if value, ok := response.(jsonvalue.Object).Get(field); ok {
				summary.Set(field+"_environments", environments(value))
			}
		}
		for _, field := range []string{"page", "subagent_options", "notice", "error"} {
			if value, ok := response.(jsonvalue.Object).Get(field); ok {
				summary.Set(field, value)
			}
		}
		exchange = append(exchange, jsonvalue.Object{
			{Key: "uri", Value: uri},
			{Key: "request", Value: sent},
			{Key: "status", Value: status},
			{Key: "response", Value: summary},
		})
		return response
	}

	status, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	opened := record("/api/v1/settings", nil, status, body)
	original := valueMember(opened, "original")
	draft := valueMember(opened, "draft")
	originalFile := readText(t, path)

	// The requests a browser makes, in its order: open a page, then edit on it,
	// and save from the page it is on. Each sends the draft the previous answer
	// returned.
	const pageURI = "/api/v1/settings/page"
	const editURI = "/api/v1/settings/edit"
	const saveURI = "/api/v1/settings/save"
	root := [2]string{pageURI, `{"path": []}`}
	steps := [][2]string{
		{pageURI, `{"path": ["profiles", "claude"]}`},
		root,
		{pageURI, `{"path": ["phone"]}`},
		{editURI, `{"page": ["phone"], "edit": {"kind": "toggle", "path": ["phone", "enabled"]}}`},
		root,
		{pageURI, `{"path": ["subagents"]}`},
		{editURI, `{"page": ["subagents"], "edit": {"kind": "set", "path": ["subagents", "max_concurrent"], "text": "99"}}`},
		// Subtle is a list of pairs. Adding one and choosing a model, with
		// straightforward still empty, is the save the configuration refuses.
		{pageURI, `{"path": ["subagents", "subtle"]}`},
		{editURI, `{"page": ["subagents", "subtle"], "edit": {"kind": "add", "path": ["subagents", "subtle"]}}`},
		{editURI, `{"page": ["subagents", "subtle", "0"], "edit": {"kind": "set", "path": ["subagents", "subtle", "0", "model"], "choice": {"harness": "claude", "model": "opus"}}}`},
		{saveURI, `{"page": ["subagents", "subtle", "0"]}`},
		{pageURI, `{"path": ["subagents"]}`},
		{pageURI, `{"path": ["subagents", "straightforward"]}`},
		{editURI, `{"page": ["subagents", "straightforward"], "edit": {"kind": "add", "path": ["subagents", "straightforward"]}}`},
		{editURI, `{"page": ["subagents", "straightforward", "0"], "edit": {"kind": "set", "path": ["subagents", "straightforward", "0", "model"], "choice": {"harness": "claude", "model": "opus"}}}`},
		{editURI, `{"page": ["subagents", "straightforward", "0"], "edit": {"kind": "set", "path": ["subagents", "straightforward", "0", "effort"], "choice": "high"}}`},
		// A second Straightforward pair on the same provider is refused, then
		// removed so the draft can save.
		{pageURI, `{"path": ["subagents", "straightforward"]}`},
		{editURI, `{"page": ["subagents", "straightforward"], "edit": {"kind": "add", "path": ["subagents", "straightforward"]}}`},
		{editURI, `{"page": ["subagents", "straightforward", "1"], "edit": {"kind": "set", "path": ["subagents", "straightforward", "1", "model"], "choice": {"harness": "claude", "model": "sonnet"}}}`},
		{saveURI, `{"page": ["subagents", "straightforward", "1"]}`},
		{editURI, `{"page": ["subagents", "straightforward", "1"], "edit": {"kind": "remove", "path": ["subagents", "straightforward", "1"]}}`},
		// Machines asks for an SSH destination where other collections ask
		// for a name: the page says so, and the destination names the
		// machine after its host and fills in the host and the user.
		{pageURI, `{"path": ["machines"]}`},
		{editURI, `{"page": ["machines"], "edit": {"kind": "add", "path": ["machines"], "name": "ops@builder.example.test"}}`},
		{saveURI, `{"page": ["subagents", "straightforward"]}`},
		// A browser in French: the page and the refusal come back in its
		// language.
		{pageURI, `{"path": [], "language": "fr"}`},
		{editURI, `{"page": ["subagents"], "edit": {"kind": "set", "path": ["subagents", "max_concurrent"], "text": "99"}, "language": "fr"}`},
	}
	saves := 0
	for _, step := range steps {
		uri := step[0]
		sent := mustParse(t, step[1])
		request := mustParse(t, step[1]).(jsonvalue.Object)
		request.Set("draft", draft)
		if uri == saveURI {
			request.Set("original", original)
		}
		encoded := mustMarshal(t, request)
		status, body := settingsRequest(app, cookie, uri, &encoded)
		if uri == saveURI {
			saves++
			switch saves {
			case 1:
				if status != http.StatusBadRequest {
					t.Fatalf("%d %s", status, body)
				}
				if !strings.Contains(body, "[subagents.subtle] requires [subagents.straightforward]") {
					t.Fatal(body)
				}
				if readText(t, path) != originalFile {
					t.Fatal("a refused save wrote the file")
				}
			case 2:
				if status != http.StatusBadRequest {
					t.Fatalf("%d %s", status, body)
				}
				if !strings.Contains(body, "at most one model per provider") || !strings.Contains(body, "Claude Code") {
					t.Fatal(body)
				}
				if readText(t, path) != originalFile {
					t.Fatal("a refused save wrote the file")
				}
			default:
				if status != http.StatusOK {
					t.Fatalf("%d %s", status, body)
				}
				if strings.Contains(body, `"warnings"`) {
					t.Fatalf("unexpected warning when review is off: %s", body)
				}
			}
		} else if status != http.StatusOK {
			t.Fatalf("%s: %d %s", uri, status, body)
		}
		answer := record(uri, sent, status, body)
		if next, ok := answer.(jsonvalue.Object).Get("draft"); ok {
			draft = next
		}
	}
	if saves != 3 {
		t.Fatalf("saves = %d, want 3: subtle refusal, same-provider refusal, then a clean save", saves)
	}

	// Saving with push review enabled and no oracle returns a non-blocking warning.
	openedAgainStatus, openedAgainBody := settingsRequest(app, cookie, "/api/v1/settings", nil)
	if openedAgainStatus != http.StatusOK {
		t.Fatal(openedAgainBody)
	}
	openedAgain := mustParse(t, openedAgainBody)
	pushDraft := valueMember(openedAgain, "draft").(jsonvalue.Object)
	pushDraft.Set("review", jsonvalue.Object{
		{Key: "reviewers", Value: []any{jsonvalue.Object{{Key: "model", Value: "claude-sonnet-4-6"}}}},
	})
	pushRequest := jsonvalue.Object{
		{Key: "original", Value: valueMember(openedAgain, "original")},
		{Key: "draft", Value: pushDraft},
		{Key: "page", Value: []any{}},
	}
	pushEncoded := mustMarshal(t, pushRequest)
	pushStatus, pushBody := settingsRequest(app, cookie, saveURI, &pushEncoded)
	if pushStatus != http.StatusOK || !strings.Contains(pushBody, "Before-push review is enabled by default") {
		t.Fatalf("review on without oracle: %d %s", pushStatus, pushBody)
	}

	for _, body := range bodies {
		if strings.Contains(body, secret) {
			t.Fatalf("a literal secret reached the browser: %s", body)
		}
		if strings.Contains(body, runtimeSecret) {
			t.Fatalf("a literal secret reached the browser: %s", body)
		}
		if strings.Contains(body, mcpSecret) {
			t.Fatalf("a literal secret reached the browser: %s", body)
		}
	}
	savedText := readText(t, path)
	if !strings.Contains(savedText, secret) || !strings.Contains(savedText, runtimeSecret) ||
		!strings.Contains(savedText, mcpSecret) {
		t.Fatal(savedText)
	}
	saved, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Phone.Enabled {
		t.Fatal("the phone toggle was not saved")
	}
	encoded, err := json.Marshal(saved.Subagents)
	if err != nil {
		t.Fatal(err)
	}
	subagents := mustParse(t, string(encoded))
	list := func(task string) []any {
		entries, _ := valueMember(subagents, task).([]any)
		return entries
	}
	if len(list("straightforward")) != 1 {
		t.Fatal(string(encoded))
	}
	if valueMember(list("straightforward")[0], "model") != "opus" || valueMember(list("straightforward")[0], "effort") != "high" {
		t.Fatal(string(encoded))
	}
	if len(list("subtle")) != 1 || valueMember(list("subtle")[0], "model") != "opus" {
		t.Fatal(string(encoded))
	}
	for _, task := range []string{"primary", "oracle"} {
		if len(list(task)) != 0 {
			t.Fatalf("%s = %v", task, list(task))
		}
	}

	renderedHome, err := json.Marshal(home)
	if err != nil {
		t.Fatal(err)
	}
	text, err := core.SerdeJSONPretty(exchange)
	if err != nil {
		t.Fatal(err)
	}
	core.AssertGolden(t, "testdata", "viewer-settings-exchange",
		strings.ReplaceAll(string(text), strings.Trim(string(renderedHome), `"`), "<home>"))
}

// A viewer's draft goes stale when another client saves first. A field both
// changed is a conflict, and a hidden value the file no longer holds cannot be
// put back; either way the save is refused and the file is untouched.
func TestSettingsSaveRefusesAStaleDraftWithoutWriting(t *testing.T) {
	if !inIsolatedStore(t, "TestSettingsSaveRefusesAStaleDraftWithoutWriting") {
		return
	}
	path := core.ConfigPath()
	writeConfig(t, path, fmt.Sprintf(
		"version = %d\n\n[targets.lab]\nkind = \"podman\"\nimage = \"example.test/lab:1\"\n\n"+
			"[targets.lab.environment]\nLAB_TOKEN = \"first-literal\"\n", core.ConfigVersion))
	app := serve(newTestServer(t, anySnapshot()).options)
	cookie := loginCookie(t, app)
	_, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	opened := mustParse(t, body)
	edit := jsonvalue.Object{
		{Key: "draft", Value: valueMember(opened, "draft")},
		{Key: "page", Value: []any{"phone"}},
		{Key: "edit", Value: mustParse(t, `{"kind": "set", "path": ["phone", "bind"], "text": "127.0.0.1:4000"}`)},
	}
	encoded := mustMarshal(t, edit)
	_, body = settingsRequest(app, cookie, "/api/v1/settings/edit", &encoded)
	edited := mustParse(t, body)
	save := mustMarshal(t, jsonvalue.Object{
		{Key: "original", Value: valueMember(opened, "original")},
		{Key: "draft", Value: valueMember(edited, "draft")},
	})

	if _, _, err := core.ConfigUpdateTo(path, func(config *core.Config) (struct{}, error) {
		config.Phone.Bind = "127.0.0.1:5000"
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	before := readText(t, path)
	status, body := settingsRequest(app, cookie, "/api/v1/settings/save", &save)
	if status != http.StatusConflict {
		t.Fatalf("%d %s", status, body)
	}
	if !strings.Contains(body, "changed in another client") {
		t.Fatal(body)
	}
	if readText(t, path) != before {
		t.Fatal("a conflicting save wrote the file")
	}

	text := strings.ReplaceAll(readText(t, path), "LAB_TOKEN = \"first-literal\"\n", "")
	writeConfig(t, path, text)
	before = readText(t, path)
	unrelated := mustMarshal(t, jsonvalue.Object{
		{Key: "original", Value: valueMember(opened, "original")},
		{Key: "draft", Value: valueMember(opened, "draft")},
	})
	status, body = settingsRequest(app, cookie, "/api/v1/settings/save", &unrelated)
	if status != http.StatusBadRequest {
		t.Fatalf("%d %s", status, body)
	}
	if !strings.Contains(body, "hidden value of LAB_TOKEN") {
		t.Fatal(body)
	}
	if readText(t, path) != before {
		t.Fatal("a save of a lost hidden value wrote the file")
	}
}

// Hard-won: #2095: a refused save was answered in English whatever language
// the browser asked for.
func TestSettingsSaveRefusalsAreInTheBrowsersLanguage(t *testing.T) {
	if !inIsolatedStore(t, "TestSettingsSaveRefusalsAreInTheBrowsersLanguage") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	path := core.ConfigPath()
	home := filepath.Join(filepath.Dir(path), "codex-home")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	// The machine "old" holds a prefix no session can use, which does not stand
	// in the way of the other settings.
	writeConfig(t, path, fmt.Sprintf("version = %d\n\n[profiles.codex]\nkind = \"codex\"\nhome = %s\n\n"+
		"[machines.old]\nkind = \"ssh\"\nhost = \"old.test\"\nworkspace_prefix = \"./\"\n\n"+
		"[machines.box]\nkind = \"ssh\"\nhost = \"box.test\"\nworkspace_prefix = \"~/work\"\n",
		core.ConfigVersion, strconv.Quote(home)))
	session := store.TestSession("session-1", "project")
	session.State = core.SessionStateRunning
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	app := serve(newTestServer(t, anySnapshot()).options)
	cookie := loginCookie(t, app)
	_, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	opened := mustParse(t, body)
	before := readText(t, path)

	for _, tc := range []struct {
		change func(draft *any)
		want   string
	}{
		// A check the draft fails on its own.
		{func(draft *any) {
			subagents := valueMember(*draft, "subagents").(jsonvalue.Object)
			subagents.Set("max_concurrent", mustParse(t, "99"))
			setValueMember(draft, "subagents", subagents)
		}, "[subagents] `max_concurrent` doit être compris entre 1 et 64"},
		// A change a live session forbids; the profile and session stay as
		// written.
		{func(draft *any) { setValueMember(draft, "profiles", jsonvalue.Object{}) },
			"La configuration modifierait le profil d'agent \"codex\", qu'une session active utilise encore. " +
				"Arrêtez d'abord ces sessions, ou enregistrez les nouveaux paramètres sous un nouveau nom. " +
				"Sessions qui l'utilisent : \"Agent title\"."},
		// A workspace directory that no session could use (#2303).
		{func(draft *any) {
			machines := valueMember(*draft, "machines").(jsonvalue.Object)
			box := valueMember(machines, "box").(jsonvalue.Object)
			box.Set("workspace_prefix", "~/.")
			machines.Set("box", box)
			setValueMember(draft, "machines", machines)
		}, "machine \"box\" : workspace_prefix \"~/.\" doit nommer un répertoire sous le répertoire personnel du compte, " +
			"comme ~/workspaces, ou un chemin absolu sous la racine, comme /srv/workspaces, sans .."},
	} {
		draft := cloneValue(valueMember(opened, "draft"))
		tc.change(&draft)
		save := mustMarshal(t, jsonvalue.Object{
			{Key: "original", Value: valueMember(opened, "original")},
			{Key: "draft", Value: draft},
			{Key: "page", Value: []any{}},
			{Key: "language", Value: "fr"},
		})
		status, body := settingsRequest(app, cookie, "/api/v1/settings/save", &save)
		if status != http.StatusBadRequest {
			t.Fatalf("%d %s", status, body)
		}
		if got := valueMember(mustParse(t, body), "error"); got != tc.want {
			t.Errorf("error = %q, want %q", got, tc.want)
		}
		if readText(t, path) != before {
			t.Fatal("a refused save wrote the file")
		}
	}

	draft := cloneValue(valueMember(opened, "draft"))
	setValueMember(&draft, "spinner", "wave")
	save := mustMarshal(t, jsonvalue.Object{{Key: "original", Value: valueMember(opened, "original")}, {Key: "draft", Value: draft}})
	if status, body := settingsRequest(app, cookie, "/api/v1/settings/save", &save); status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	saved, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if old, ok := saved.Machines["old"].(core.MachineSsh); saved.Spinner != core.SpinnerStyleWave || !ok || old.WorkspacePrefix != "./" {
		t.Fatalf("saved %v %+v", saved.Spinner, saved.Machines)
	}
}

func TestSettingsReviewAutoconfigureReturnsPresetDraftWithoutSaving(t *testing.T) {
	if !inIsolatedStore(t, "TestSettingsReviewAutoconfigureReturnsPresetDraftWithoutSaving") {
		return
	}
	path := core.ConfigPath()
	writeConfig(t, path, fmt.Sprintf(
		"version = %d\n[profiles.claude]\nkind = \"claude\"\nhome = \"/tmp/test-claude\"\n[review]\ntrigger = \"push\"\n",
		core.ConfigVersion))
	stored := readText(t, path)
	loaded, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	identity := loaded.Profiles["claude"].CapabilitiesKey("claude")
	capabilities := capabilitiesFor(t, identity, `{
		"choices": {"status": "ready", "value": {"model": "claude-sonnet-4.5", "observed_at": 0, "efforts": [{"value": "high", "name": "High", "description": null}],
			"models": [{"value": "claude-sonnet-4.5", "name": "Sonnet 4.5", "description": null}]}},
		"efforts": {"claude-sonnet-4.5": {"status": "ready", "value": [{"value": "high", "name": "High", "description": null}]}}
	}`)
	snapshot := anySnapshot()
	snapshot.ProfileCapabilities = core.NewSharedSnapshot(capabilities)
	server := newTestServer(t, snapshot)
	server.options.SetSubagentBackend(&viewerTestBackend{settingsReview: true})
	app := serve(server.options)
	cookie := loginCookie(t, app)
	status, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	opened := mustParse(t, body)
	autoconfigure := mustMarshal(t, jsonvalue.Object{
		{Key: "draft", Value: valueMember(opened, "draft")},
		{Key: "page", Value: []any{"review"}},
		{Key: "edit", Value: mustParse(t, `{"kind": "action", "id": "review.autoconfigure"}`)},
	})
	status, body = settingsRequest(app, cookie, "/api/v1/settings/edit", &autoconfigure)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	reply := mustParse(t, body)
	review := valueMember(valueMember(reply, "draft"), "review")
	want := `[{"harness":"claude","model":"claude-sonnet-4.5","effort":"high"},{"harness":"claude","model":"claude-sonnet-4.5","effort":"high"}]`
	if got := mustMarshal(t, valueMember(review, "reviewers")); got != want {
		t.Fatalf("reviewers = %s, want %s", got, want)
	}
	if object, ok := review.(jsonvalue.Object); !ok {
		t.Fatalf("review = %v", review)
	} else if _, present := object.Get("profile"); present {
		t.Fatal("the draft keeps the legacy review profile")
	}
	if readText(t, path) != stored {
		t.Fatal("autoconfigure wrote the file")
	}
}

func TestSettingsGuardianPageClearsGpuDevice(t *testing.T) {
	if !inIsolatedStore(t, "TestSettingsGuardianPageClearsGpuDevice") {
		return
	}
	server := newTestServer(t, anySnapshot())
	server.options.SetSubagentBackend(&viewerTestBackend{})
	app := serve(server.options)
	cookie := loginCookie(t, app)
	configuration := &core.Config{}
	index := uint32(7)
	configuration.Guardian.GpuDevice = &index
	_, draft := client.DraftOpen(configuration)
	page := mustMarshal(t, jsonvalue.Object{
		{Key: "path", Value: []any{"guardian"}},
		{Key: "draft", Value: draft},
	})
	status, body := settingsRequest(app, cookie, "/api/v1/settings/page", &page)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	response := mustParse(t, body)
	groups, _ := valueMember(valueMember(response, "page"), "groups").([]any)
	var gpu any
	for _, group := range groups {
		rows, _ := valueMember(group, "rows").([]any)
		for _, row := range rows {
			if mustMarshal(t, valueMember(row, "path")) == `["guardian","gpu_device"]` {
				gpu = row
			}
		}
	}
	if gpu == nil {
		t.Fatalf("the guardian page has no gpu_device row: %s", body)
	}
	if valueMember(gpu, "control") != "choice" {
		t.Fatalf("control = %v, want choice", valueMember(gpu, "control"))
	}
	choices, _ := valueMember(gpu, "choices").([]any)
	labels := map[string]bool{}
	for _, choice := range choices {
		if label, ok := valueMember(choice, "label").(string); ok {
			labels[label] = true
		}
	}
	if len(choices) != 2 || !labels["Automatic"] || !labels["GPU 7 (configured)"] {
		t.Fatalf("unexpected choices: %s", body)
	}
	edit := mustMarshal(t, jsonvalue.Object{
		{Key: "draft", Value: draft}, {Key: "page", Value: []any{"guardian"}},
		{Key: "edit", Value: mustParse(t, `{"kind":"set","path":["guardian","gpu_device"],"choice":null}`)},
	})
	status, body = settingsRequest(app, cookie, "/api/v1/settings/edit", &edit)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	if got := valueMember(valueMember(valueMember(mustParse(t, body), "draft"), "guardian"), "gpu_device"); got != nil {
		t.Fatalf("gpu_device = %v", got)
	}
}

// Hard-won: malformed viewer drafts previously panicked during settings rendering.
func TestSettingsRejectsIncompleteDrafts(t *testing.T) {
	if !inIsolatedStore(t, "TestSettingsRejectsIncompleteDrafts") {
		return
	}
	app := serve(newTestServer(t, anySnapshot()).options)
	cookie := loginCookie(t, app)
	for _, tc := range []struct {
		uri, body string
		status    int
	}{
		{"/api/v1/settings/page", `{"draft":{},"path":[]}`, 400},
		{"/api/v1/settings/page", `{"draft":{"profiles":{}},"path":[]}`, 400},
		{"/api/v1/settings/page", `{"draft":{},"path":["interface"]}`, 400},
		{"/api/v1/settings/page", `{"draft":{"subagents":{}},"path":["subagents"]}`, 400},
		{"/api/v1/settings/page", `{"draft":{"advanced":{},"profiles":123},"path":[]}`, 400},
		{"/api/v1/settings/page", `{"draft":{"subagents":1},"path":[]}`, 400},
		{"/api/v1/settings/edit", `{"draft":{"subagents":"bad"},"page":[],"edit":{"kind":"toggle","path":["x"]}}`, 400},
		{"/api/v1/settings/page", `{"draft":{"subagents":null},"path":["subagents"]}`, 400},
		{"/api/v1/settings/page", `{"draft":{},"path":["profiles"]}`, 404},
		{"/api/v1/settings/edit", `{"draft":{},"page":[],"edit":{"kind":"toggle","path":["x"]}}`, 400},
		{"/api/v1/settings/edit", `{"draft":{},"page":["review"],"edit":{"kind":"action","id":"review.autoconfigure"}}`, 400},
		{"/api/v1/settings/edit", `{"draft":{"review":1},"page":["review"],"edit":{"kind":"action","id":"review.autoconfigure"}}`, 400},
		{"/api/v1/settings/edit", `{"draft":{},"page":[],"edit":{"kind":"action","id":"unknown"}}`, 400},
		{"/api/v1/settings/save", `{"original":{},"draft":{},"page":[]}`, 400},
	} {
		status, body := settingsRequest(app, cookie, tc.uri, &tc.body)
		if status != tc.status {
			t.Errorf("%s %s: got %d %s, want %d", tc.uri, tc.body, status, body, tc.status)
		}
		if !strings.Contains(body, `"error"`) {
			t.Errorf("expected JSON error: %s", body)
		}
	}
	unknown := `{"draft":{},"page":[],"edit":{"kind":"action","id":"unknown"}}`
	status, body := settingsRequest(app, cookie, "/api/v1/settings/edit", &unknown)
	if status != 400 || !strings.Contains(body, "This action is unavailable here.") {
		t.Fatalf("unknown action: %d %s", status, body)
	}
	_, body = settingsRequest(app, cookie, "/api/v1/settings", nil)
	opened := mustParse(t, body)
	for _, bad := range []any{float64(1), "bad", []any{}} {
		draft := cloneValue(valueMember(opened, "draft"))
		setValueMember(&draft, "subagents", bad)
		for _, tc := range []struct {
			path   []any
			status int
		}{
			{[]any{}, 400}, {[]any{"subagents"}, 400}, {[]any{"advanced"}, 200}, {[]any{"profiles"}, 200},
		} {
			request := mustMarshal(t, jsonvalue.Object{{Key: "draft", Value: draft}, {Key: "path", Value: tc.path}})
			status, body := settingsRequest(app, cookie, "/api/v1/settings/page", &request)
			if status != tc.status {
				t.Errorf("page %s: got %d %s, want %d", request, status, body, tc.status)
			}
		}
		for _, tc := range []struct {
			page   []any
			status int
		}{
			{[]any{}, 400}, {[]any{"advanced"}, 200}, {[]any{"profiles"}, 200},
		} {
			request := mustMarshal(t, jsonvalue.Object{{Key: "draft", Value: draft}, {Key: "page", Value: tc.page}, {Key: "edit", Value: mustParse(t, `{"kind":"toggle","path":["x"]}`)}})
			status, body := settingsRequest(app, cookie, "/api/v1/settings/edit", &request)
			if status != tc.status {
				t.Errorf("edit %s: got %d %s, want %d", request, status, body, tc.status)
			}
		}
	}
	malformed := mustMarshal(t, jsonvalue.Object{{Key: "original", Value: mustParse(t, `{"profiles":123}`)}, {Key: "draft", Value: valueMember(opened, "draft")}, {Key: "page", Value: []any{}}})
	status, body = settingsRequest(app, cookie, "/api/v1/settings/save", &malformed)
	if status != 400 {
		t.Errorf("malformed original: got %d %s", status, body)
	}
}

func TestSettingsSaveAcceptsOmittedDefaultedSection(t *testing.T) {
	if !inIsolatedStore(t, "TestSettingsSaveAcceptsOmittedDefaultedSection") {
		return
	}
	path := core.ConfigPath()
	writeConfig(t, path, fmt.Sprintf("version = %d\n", core.ConfigVersion))
	app := serve(newTestServer(t, anySnapshot()).options)
	cookie := loginCookie(t, app)
	_, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	opened := mustParse(t, body)
	draft := cloneValue(valueMember(opened, "draft"))
	root := draft.(jsonvalue.Object)
	root.SwapDelete("advanced")
	phone := valueMember(root, "phone").(jsonvalue.Object)
	phone.Set("enabled", false)
	root.Set("phone", phone)
	request := mustMarshal(t, jsonvalue.Object{{Key: "original", Value: valueMember(opened, "original")}, {Key: "draft", Value: root}, {Key: "page", Value: []any{}}})
	status, body := settingsRequest(app, cookie, "/api/v1/settings/save", &request)
	if status != 200 {
		t.Fatalf("save: %d %s", status, body)
	}
	config, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if config.Phone.Enabled {
		t.Fatal("phone.enabled was not saved")
	}
}

// machineProbeBackend answers a machine check from the web Settings page the
// way the daemon's probe would, and records what it was asked.
type machineProbeBackend struct {
	*profileBackend
	findings map[core.MachineID]wiretypes.MachineFinding
	asked    []client.DiscoverSetupRequest
}

func (b *machineProbeBackend) MachineDiscoverSetup(_ context.Context, request client.DiscoverSetupRequest) (client.SetupDetection, error) {
	b.asked = append(b.asked, request)
	detection := client.SetupDetection{ProfileReadiness: map[string]*string{}, Scope: request.Scope, Config: core.DefaultConfig()}
	for _, machine := range request.Machines {
		detection.Machines = append(detection.Machines, wiretypes.MachineRuntimeProbe{
			MachineID: machine.First,
			Machine:   machine.Second,
			Finding:   b.findings[machine.First],
		})
	}
	return detection, nil
}

// The web Settings page asks machines what they run through the settings
// edit route, as the terminal's Settings asks through the machine route. The
// two sides change independently: the browser holds a draft whose secrets are
// hidden, sends it with a machine's Test or the Runtimes page's Detect
// runtimes, and must get back the same draft with the runtimes found added,
// the answer to show, and no secret.
func TestTheWebSettingsMachineActionsAddWhatMachinesRunAndSayWhyOneDidNot(t *testing.T) {
	if !inIsolatedStore(t, "TestTheWebSettingsMachineActionsAddWhatMachinesRunAndSayWhyOneDidNot") {
		return
	}
	const secret = "sk-literal-secret-0d93e1"
	path := core.ConfigPath()
	home := filepath.Join(filepath.Dir(path), "claude-home")
	if err := os.MkdirAll(home, 0o777); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, path, fmt.Sprintf(
		"version = %d\n\n[profiles.claude]\nkind = \"claude\"\nhome = %s\n\n[profiles.claude.environment]\nANTHROPIC_API_KEY = \"%s\"\n",
		core.ConfigVersion, strconv.Quote(home), secret,
	))
	user := "dev"
	builder := core.SshConnection{Host: "builder.example.test", User: &user, ExtraArgs: []string{}}
	backend := &machineProbeBackend{
		profileBackend: &profileBackend{},
		findings: map[core.MachineID]wiretypes.MachineFinding{
			"builder": wiretypes.MachineFindingAnswered{
				Runtimes: []wiretypes.DaemonPair[string, core.TargetTemplate]{
					{First: "builder", Second: core.TargetTemplateSshBare{SSH: builder, Permissions: core.PermissionModeGuardian, WorkspacePrefix: core.DefaultWorkspacePrefix}},
					{First: "builder-docker", Second: core.TargetTemplateSshDocker{SSH: builder, ContainerTemplate: core.ContainerTemplate{
						Image: client.DefaultImage, PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
					}}},
				},
				Rejected: []wiretypes.RejectedRuntime{
					{Kind: "podman", Label: "Podman", Detail: "Podman is not installed."},
					{Kind: "apple-container", Label: "Apple container", Detail: "Apple container runs on macOS only.", Unsupported: true},
				},
			},
			"refuser": wiretypes.MachineFindingUnreachable{
				Detail:      "`ssh refuser true` failed: Permission denied (publickey).",
				Remediation: "Install your public key on the host with `ssh-copy-id refuser`.",
			},
		},
	}
	server := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: backend}, nil, absentPreferencesPath(t), nil)
	app := serve(server.options)
	cookie := loginCookie(t, app)

	status, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	draft := valueMember(mustParse(t, body), "draft")
	edit := func(page []string, change string) any {
		t.Helper()
		request := jsonvalue.Object{{Key: "draft", Value: draft}, {Key: "page", Value: mustParse(t, mustMarshal(t, page))}, {Key: "edit", Value: mustParse(t, change)}}
		text := mustMarshal(t, request)
		status, body := settingsRequest(app, cookie, "/api/v1/settings/edit", &text)
		if status != http.StatusOK {
			t.Fatalf("%v %s: %d %s", page, change, status, body)
		}
		if strings.Contains(body, secret) {
			t.Fatalf("a literal secret reached the browser: %s", body)
		}
		response := mustParse(t, body)
		draft = valueMember(response, "draft")
		return response
	}
	answer := func(response any, field string) string {
		text, _ := valueMember(response, field).(string)
		return text
	}

	added := edit([]string{"machines"}, `{"kind": "add", "path": ["machines"], "name": "dev@builder.example.test"}`)
	if !strings.Contains(mustMarshal(t, valueMember(valueMember(added, "page"), "actions")), `"machine.test"`) {
		t.Fatalf("the new machine's page offers no Test: %s", mustMarshal(t, valueMember(added, "page")))
	}
	tested := edit([]string{"machines", "builder"}, `{"kind": "action", "id": "machine.test"}`)
	if len(backend.asked) != 1 || len(backend.asked[0].Machines) != 1 || backend.asked[0].Machines[0].First != "builder" {
		t.Fatalf("asked %+v, want builder alone", backend.asked)
	}
	if asked, ok := backend.asked[0].Machines[0].Second.(core.MachineSsh); !ok || asked.SSH.Host != "builder.example.test" || asked.SSH.User == nil || *asked.SSH.User != "dev" {
		t.Fatalf("asked %+v, want the draft's connection", backend.asked[0].Machines[0].Second)
	}
	const want = "dev@builder.example.test answered. Added its runtimes: builder, builder-docker. Save to use them. " +
		"Not available there: Podman. Detect runtimes on the Runtimes page says why."
	if got := answer(tested, "notice"); got != want {
		t.Fatalf("notice = %q\nwant      %q", got, want)
	}
	for _, runtime := range []string{"builder", "builder-docker"} {
		if machine := valueMember(valueMember(valueMember(draft, "targets"), runtime), "machine"); machine != "builder" {
			t.Fatalf("%s runs on %v, want builder", runtime, machine)
		}
	}

	edit([]string{"machines"}, `{"kind": "add", "path": ["machines"], "name": "refuser"}`)
	refused := edit([]string{"machines", "refuser"}, `{"kind": "action", "id": "machine.test"}`)
	if got := answer(refused, "error"); !strings.Contains(got, "SSH to refuser failed.") || !strings.Contains(got, "ssh-copy-id refuser") {
		t.Fatalf("error = %q", got)
	}
	if runtime := valueMember(valueMember(draft, "targets"), "refuser"); runtime != nil {
		t.Fatalf("a machine that did not answer gained a runtime: %v", runtime)
	}

	// Detect runtimes on the Runtimes page asks every machine in the draft
	// at once and says, a line each, what it left out and why.
	backend.asked = nil
	detected := edit([]string{"targets"}, `{"kind": "action", "id": "targets.detect"}`)
	if len(backend.asked) != 1 || backend.asked[0].Scope != client.DetectScopeRuntimes ||
		len(backend.asked[0].Machines) != 2 || backend.asked[0].Machines[0].First != "builder" || backend.asked[0].Machines[1].First != "refuser" {
		t.Fatalf("asked %+v, want builder and refuser for runtimes", backend.asked)
	}
	const detectedWant = "Every usable runtime found is already listed.\n\nLeft out:\n" +
		"Podman on builder: Podman is not installed.\n" +
		"refuser: `ssh refuser true` failed: Permission denied (publickey). Fix: Install your public key on the host with `ssh-copy-id refuser`."
	// A run that left runtimes out warns; confirming it green would say
	// the left-out runtimes are dealt with when they are not.
	if got := answer(detected, "warning"); got != detectedWant {
		t.Fatalf("warning = %q\nwant      %q", got, detectedWant)
	}
	if got := answer(detected, "notice"); got != "" {
		t.Fatalf("notice = %q, want none", got)
	}
	win := core.SshConnection{Host: "win", Os: core.SshHostOsWindows, ExtraArgs: []string{}}
	backend.findings["win"] = wiretypes.MachineFindingAnswered{Runtimes: []wiretypes.DaemonPair[string, core.TargetTemplate]{
		{First: "win", Second: core.TargetTemplateSshBare{SSH: win, WorkspacePrefix: core.DefaultWorkspacePrefix, Permissions: core.PermissionModeGuardian}},
	}}
	edit([]string{"machines"}, `{"kind":"add","path":["machines"],"name":"win"}`)
	promoted := edit([]string{"machines", "win"}, `{"kind":"action","id":"machine.test"}`)
	if got := answer(promoted, "notice"); !strings.Contains(got, "Detected Windows on win") || valueMember(valueMember(valueMember(draft, "machines"), "win"), "os") != "windows" {
		t.Fatalf("promotion notice = %q", got)
	}

}

// The daemon draws each browser's settings in that browser's language while
// its own stays English. French and English requests made at the same time
// each get exactly the page they would get alone, so no request's language
// reaches another's text.
func TestSettingsPagesAreDrawnInTheLanguageOfEachRequest(t *testing.T) {
	if !inIsolatedStore(t, "TestSettingsPagesAreDrawnInTheLanguageOfEachRequest") {
		return
	}
	writeConfig(t, core.ConfigPath(), fmt.Sprintf("version = %d\n", core.ConfigVersion))
	app := serve(newTestServer(t, anySnapshot()).options)
	cookie := loginCookie(t, app)
	status, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	draft := valueMember(mustParse(t, body), "draft")

	type call struct{ uri, body string }
	pageAt := func(language any, path ...any) call {
		request := jsonvalue.Object{{Key: "draft", Value: draft}, {Key: "path", Value: append([]any{}, path...)}}
		if language != nil {
			request.Set("language", language)
		}
		return call{"/api/v1/settings/page", mustMarshal(t, request)}
	}
	page := func(language any) call { return pageAt(language) }
	// A refused edit answers with a reason, which is the model's own text.
	edit := func(language any) call {
		request := jsonvalue.Object{
			{Key: "draft", Value: draft},
			{Key: "page", Value: []any{"subagents"}},
			{Key: "edit", Value: mustParse(t, `{"kind": "set", "path": ["subagents", "max_concurrent"], "text": "99"}`)},
		}
		if language != nil {
			request.Set("language", language)
		}
		return call{"/api/v1/settings/edit", mustMarshal(t, request)}
	}
	answer := func(c call) string {
		status, body := settingsRequest(app, cookie, c.uri, &c.body)
		if status != http.StatusOK {
			t.Errorf("%s: %d %s", c.uri, status, body)
		}
		return body
	}
	// What each request answers when it is the only one.
	// The Interface page words the theme from core's labels, which take the
	// request's language like the rest of the page.
	calls := []call{page("fr"), page(nil), page("xx"), page(nil), edit("fr"), edit(nil), pageAt("fr", "interface"), pageAt(nil, "interface")}
	alone := make([]string, len(calls))
	for i, c := range calls {
		alone[i] = answer(c)
	}
	if !strings.Contains(alone[0], `"breadcrumb":["Paramètres"]`) || !strings.Contains(alone[4], `"error":"Saisissez un nombre entier de 1 à 64."`) {
		t.Fatalf("the French requests were not answered in French:\n%s\n%s", alone[0], alone[4])
	}
	if !strings.Contains(alone[1], `"breadcrumb":["Settings"]`) || !strings.Contains(alone[5], `"error":"Enter a whole number from 1 to 64."`) {
		t.Fatalf("the requests without a language were not answered in English:\n%s\n%s", alone[1], alone[5])
	}
	if !strings.Contains(alone[6], "Minuit") || !strings.Contains(alone[7], "Midnight") || strings.Contains(alone[7], "Minuit") {
		t.Fatalf("the Interface page did not word the theme in each request's language:\n%s\n%s", alone[6], alone[7])
	}
	if alone[2] != alone[1] {
		t.Fatalf("a language without a catalog was not answered in English:\n%s", alone[2])
	}
	status, body = settingsRequest(app, cookie, "/api/v1/settings?language=fr", nil)
	if status != http.StatusOK || !strings.Contains(body, `"breadcrumb":["Paramètres"]`) {
		t.Fatalf("opening Settings in French: %d %s", status, body)
	}

	var wait sync.WaitGroup
	for round := range 8 {
		for i, c := range calls {
			wait.Add(1)
			go func() {
				defer wait.Done()
				if got := answer(c); got != alone[i] {
					t.Errorf("round %d: %s %s answered\n%s\nwhen alone it answers\n%s", round, c.uri, c.body, got, alone[i])
				}
			}()
		}
	}
	wait.Wait()
	if got := l10n.Active(); got != l10n.English {
		t.Fatalf("the daemon's own language became %s", got)
	}
}

type captureWarmBackend struct {
	FakeBackend
	mu        sync.Mutex
	config    *core.Config
	snapshot  core.ProfileCapabilitiesSnapshot
	warmCalls int
	auto      bool
}

func (b *captureWarmBackend) WarmProfileCapabilities(c *core.Config) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.config = c
	b.warmCalls++
	profile := c.Profiles["opencode"]
	model := "claude-sonnet-4.5"
	entry := core.ProfileCapabilities{
		Choices: core.CapabilityState[core.ProfileConfig]{Kind: core.CapabilityStateReady, Value: core.ProfileConfig{Models: []core.SessionConfigChoice{{Value: model, Name: "Sonnet"}}}},
		Efforts: map[string]core.CapabilityState[[]core.SessionConfigChoice]{},
	}
	if !b.auto || b.warmCalls >= 2 {
		entry.Efforts[model] = core.CapabilityState[[]core.SessionConfigChoice]{Kind: core.CapabilityStateReady, Value: []core.SessionConfigChoice{{Value: "high", Name: "High"}}}
	}
	b.snapshot = core.ProfileCapabilitiesSnapshot{Profiles: map[string]core.ProfileCapabilities{profile.CapabilitiesKey("opencode"): entry}}
}

func (b *captureWarmBackend) ProfileCapabilitiesSnapshot() *core.ProfileCapabilitiesSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	snapshot := b.snapshot
	return &snapshot
}

// Hard-won: f048e3025e: the reviewer picker showed Fable 5.2 as a bare "fable"
// beside "claude-fable-5-1", and hid why another harness's models were missing
// once a row selected Claude.
func TestReviewerPageNamesAliasedModelsAndEveryProfileItCouldNotLoad(t *testing.T) {
	if !inIsolatedStore(t, "TestReviewerPageNamesAliasedModelsAndEveryProfileItCouldNotLoad") {
		return
	}
	writeConfig(t, core.ConfigPath(), fmt.Sprintf(`version = %d
[profiles.claude]
kind = "claude"
home = "/tmp/test-claude"
[profiles.grok]
kind = "grok"
home = "/tmp/test-grok"
[profiles.kimi]
kind = "kimi"
home = "/tmp/test-kimi"
[[review.reviewers]]
harness = "claude"
model = "claude-fable-5-1"
`, core.ConfigVersion))
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]string{
		// As claude-agent-acp 0.117.1 with Claude Code 2.1.347 advertises them.
		"claude": `{"choices": {"status": "ready", "value": {"model": "default", "observed_at": 0, "efforts": [], "models": [
			{"value": "default", "name": "Default (recommended)", "description": "Opus 5.5"},
			{"value": "fable", "name": "Fable 5.2", "description": null},
			{"value": "claude-fable-5-1", "name": "Fable 5.1", "description": null}]}},
			"efforts": {"claude-fable-5-1": {"status": "ready", "value": []}}}`,
		"grok": `{"choices": {"status": "failed", "value": "not signed in"}, "efforts": {}}`,
		"kimi": `{"choices": {"status": "pending"}, "efforts": {}}`,
	}
	capabilities := core.ProfileCapabilitiesSnapshot{Profiles: map[string]core.ProfileCapabilities{}}
	for id, entry := range entries {
		identity := config.Profiles[id].CapabilitiesKey(id)
		capabilities.Profiles[identity] = capabilitiesFor(t, identity, entry).Profiles[identity]
	}
	_, draft := client.DraftOpen(&config)
	settings := settingsIn(l10n.Language("en"))
	unreachable := discover(settings, &draft, &capabilities, nil)
	page, err := renderSettingsDraft(settings, draft, []string{"review", "reviewers", "0"}, unreachable)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := core.SerdeJSONPretty(page)
	if err != nil {
		t.Fatal(err)
	}
	core.AssertGolden(t, "testdata", "reviewer-page-discovery", string(encoded))
}

func TestDiscoverWarmsWithResolvedEnvironment(t *testing.T) {
	if !inIsolatedStore(t, "TestDiscoverWarmsWithResolvedEnvironment") {
		return
	}
	t.Setenv("MJ_TEST_GATEWAY_KEY", "secret")
	home := filepath.Join(t.TempDir(), "opencode")
	writeConfig(t, filepath.Join(home, "opencode.json"), `{"provider":{"gateway":{"env":["MJ_TEST_GATEWAY_KEY"]}}}`)
	writeConfig(t, core.ConfigPath(), fmt.Sprintf("version = %d\n[profiles.opencode]\nkind = \"open-code\"\nhome = %s\n", core.ConfigVersion, strconv.Quote(home)))
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	const model = "claude-sonnet-4.5"
	config.Subagents.Straightforward = []core.SubagentChoice{{Model: model}}
	config.Review.Reviewers = []core.SubagentChoice{{Model: model}}
	config.Review.ClearLegacy()
	_, draft := client.DraftOpen(&config)
	backend := &captureWarmBackend{}
	settings := settingsIn(l10n.Language("en"))
	discover(settings, &draft, &core.ProfileCapabilitiesSnapshot{}, backend)
	if backend.config == nil {
		t.Fatal("warm was not called")
	}
	if got := backend.config.Profiles["opencode"].Environment.Resolved(core.ThisMachineOS())["MJ_TEST_GATEWAY_KEY"]; got != "secret" {
		t.Fatalf("warm received key %q", got)
	}
	discover(settings, &draft, &core.ProfileCapabilitiesSnapshot{}, backend)
	if backend.warmCalls != 1 {
		t.Fatalf("covered resolved draft warmed %d times", backend.warmCalls)
	}
	if reason := valueMember(draft, "_review_action_reason"); reason != nil {
		t.Fatalf("resolved reviewer models are unavailable: %v", reason)
	}
	for _, name := range []string{"_subagent_options", "_reviewer_options"} {
		if got := mustMarshal(t, valueMember(draft, name)); !strings.Contains(got, `"high"`) || !strings.Contains(got, model) {
			t.Fatalf("%s did not find model and effort: %s", name, got)
		}
	}
	backend.auto = true
	backend.warmCalls = 0
	_, snapshotRx := async.NewWatch(anySnapshot())
	state := &serverState{subagent: backend, snapshotRx: snapshotRx}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	response, err := autoconfigureSettings(ctx, state, settings, draft)
	if err != nil {
		t.Fatalf("autoconfigure: %v", err)
	}
	if backend.warmCalls < 2 {
		t.Fatalf("autoconfigure did not request model efforts: %d warms", backend.warmCalls)
	}
	if !strings.Contains(string(response.Draft), `"high"`) {
		t.Fatalf("autoconfigure missed warmed efforts: %s", response.Draft)
	}
}

func TestSettingsMachineShowsUnusableWorkspacePrefixOnOpen(t *testing.T) {
	if !inIsolatedStore(t, "TestSettingsMachineShowsUnusableWorkspacePrefixOnOpen") {
		return
	}
	writeConfig(t, core.ConfigPath(), fmt.Sprintf(`version = %d
[machines.old]
kind = "ssh"
host = "old.test"
workspace_prefix = "./"
[machines.box]
kind = "ssh"
host = "box.test"
workspace_prefix = "~/work"
`, core.ConfigVersion))
	app := serve(newTestServer(t, anySnapshot()).options)
	cookie := loginCookie(t, app)
	status, body := settingsRequest(app, cookie, "/api/v1/settings", nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	draft := valueMember(mustParse(t, body), "draft")
	for _, machine := range []string{"old", "box"} {
		request := mustMarshal(t, jsonvalue.Object{
			{Key: "path", Value: []any{"machines", machine}},
			{Key: "draft", Value: draft},
			{Key: "language", Value: "fr"},
		})
		status, body := settingsRequest(app, cookie, "/api/v1/settings/page", &request)
		if status != http.StatusOK {
			t.Fatalf("%d %s", status, body)
		}
		help, _ := valueMember(valueMember(mustParse(t, body), "page"), "help").(string)
		if machine == "old" {
			if !strings.Contains(help, `workspace_prefix "./" doit nommer un répertoire`) || !strings.Contains(help, "~/workspaces") {
				t.Errorf("missing localized explanation and replacement for the saved prefix in %q", help)
			}
		} else if strings.Contains(help, "doit nommer un répertoire") {
			t.Errorf("unexpected warning for a usable prefix in %q", help)
		}
	}
}
