// Tests of mj-daemon/src/server_runtime/tests.rs (module path
// mj_daemon::server_runtime::tests) lines 3383-3827: the daemon's HTTP API
// against the daemon's own state (workspace drafts, projects and workspaces),
// and the resume preview a phone gets from a selected mirror.

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// serverRuntimeTestsModule is `module_path!()` of server_runtime/tests.rs.
const serverRuntimeTestsModule = "mj_daemon::server_runtime::tests"

// httpWait bounds each HTTP call of these tests. It is not a production
// timeout: it only keeps a broken test from hanging.
const httpWait = 120 * time.Second

// requireHTTPStatus is `err.downcast_ref::<HttpApiError>().unwrap().status()`
// compared with want.
func requireHTTPStatus(t *testing.T, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("the call succeeded, want HTTP status %d", want)
	}
	var apiError *client.HttpApiError
	if !errors.As(err, &apiError) {
		t.Fatalf("the error is not an HTTP API error: %v", err)
	}
	if apiError.Status != want {
		t.Fatalf("HTTP status = %d (%v), want %d", apiError.Status, err, want)
	}
}

func TestWorkspaceDraftHTTPListsPreviewsRecoversAndDiscards(t *testing.T) {
	if !isolatedTestStore(t, serverRuntimeTestsModule) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), httpWait)
	defer cancel()
	workspace, err := store.CreateWorkspace("Draft HTTP")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("draft-session", workspace.ID, core.SessionStateStopped)
	session.DraftInput = "inherited seed"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf(`mjolnir-chat-draft-v1:{"text":"some\n   readable %s"}`, strings.Repeat("界", 210))
	pid := uint32(os.Getpid())
	if err := store.SaveTerminalDraft(session.ID, "other terminal", pid, 7, core.DetachedSessionDraft{Text: text}); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestHTTPAPI(t, state)
	http := api.HTTP
	groups, err := http.ListWorkspaceDrafts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) == 0 || len(groups[0].Drafts) == 0 {
		t.Fatalf("workspace drafts = %+v, want one draft", groups)
	}
	draft := groups[0].Drafts[0]
	if draft.SessionTitle == nil || *draft.SessionTitle != session.ListedTitle() {
		t.Fatalf("draft session title = %v, want %q", draft.SessionTitle, session.ListedTitle())
	}
	if !strings.HasPrefix(draft.Preview, "some readable 界") {
		t.Fatalf("preview = %q, want it to start with %q", draft.Preview, "some readable 界")
	}
	if got := utf8.RuneCountInString(draft.Preview); got != 201 {
		t.Fatalf("preview has %d characters, want 201", got)
	}
	if !strings.HasSuffix(draft.Preview, "…") {
		t.Fatalf("preview = %q, want it to end with an ellipsis", draft.Preview)
	}

	seven := int64(7)
	recovered, err := http.RecoverDraft(ctx, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := (client.RecoveredDraft{SessionID: session.ID, Text: text, Revision: &seven}); !reflect.DeepEqual(recovered, want) {
		t.Fatalf("recovered = %+v, want %+v", recovered, want)
	}
	again, err := http.RecoverDraft(ctx, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again, recovered) {
		t.Fatalf("a second recovery = %+v, want %+v", again, recovered)
	}
	loaded, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Sessions.GetShared(session.ID).DraftInput; got != "inherited seed" {
		t.Fatalf("session draft input = %q, want %q", got, "inherited seed")
	}

	six := int64(6)
	if err := http.PersistTerminalDraft(ctx, "receiving terminal", session.ID, pid, 1, core.DetachedSessionDraft{
		Text:          text,
		RetiredDrafts: []core.RetiredDetachedDraft{{DraftID: draft.ID, Revision: &six}},
	}); err != nil {
		t.Fatal(err)
	}
	stillThere, err := http.RecoverDraft(ctx, draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stillThere, recovered) {
		t.Fatalf("a stale retirement removed the source: %+v, want %+v", stillThere, recovered)
	}
	if err := http.PersistTerminalDraft(ctx, "receiving terminal", session.ID, pid, 2, core.DetachedSessionDraft{
		Text:          text,
		RetiredDrafts: []core.RetiredDetachedDraft{{DraftID: draft.ID, Revision: recovered.Revision}},
	}); err != nil {
		t.Fatal(err)
	}
	_, err = http.RecoverDraft(ctx, draft.ID)
	requireHTTPStatus(t, err, 404)
	receipt, err := http.PersistReadReceipt(ctx, "receiving terminal", workspace.ID, session.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if receipt != 0 {
		t.Fatalf("read receipt = %d, want 0", receipt)
	}
	transferred, err := http.ListWorkspaceDrafts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(transferred) == 0 || len(transferred[0].Drafts) != 1 {
		t.Fatalf("transferred drafts = %+v, want one draft", transferred)
	}
	if got := transferred[0].Drafts[0].Source; got != "receiving terminal" {
		t.Fatalf("transferred source = %q, want %q", got, "receiving terminal")
	}
	if got := transferred[0].Drafts[0].Preview; got != draft.Preview {
		t.Fatalf("transferred preview = %q, want %q", got, draft.Preview)
	}
	transferredID := transferred[0].Drafts[0].ID
	discarded, err := http.DiscardDrafts(ctx, workspace.ID, &transferredID)
	if err != nil {
		t.Fatal(err)
	}
	if discarded != 1 {
		t.Fatalf("discarded %d drafts, want 1", discarded)
	}

	for _, legacy := range []string{"single discard", "bulk 1", "bulk 2"} {
		seedLegacyDetachedDraft(t, workspace.ID, nil, "legacy", nil, legacy)
	}
	drafts, err := store.ListDetachedDrafts(workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(drafts, func(draft core.DetachedDraft) bool { return draft.Text == "single discard" })
	if index < 0 {
		t.Fatalf("no seeded draft says %q: %+v", "single discard", drafts)
	}
	single := drafts[index].ID
	for _, discard := range []struct {
		draftID  *string
		expected uint64
	}{{&single, 1}, {nil, 2}} {
		got, err := http.DiscardDrafts(ctx, workspace.ID, discard.draftID)
		if err != nil {
			t.Fatal(err)
		}
		if got != discard.expected {
			t.Fatalf("discarded %d drafts, want %d", got, discard.expected)
		}
	}
	remaining, err := store.ListDetachedDrafts(workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("remaining drafts = %+v, want none", remaining)
	}
	api.Stop(t)
}

// barePreflightConfigS2 is `bare_preflight_config`.
func barePreflightConfigS2() core.Config {
	config := core.DefaultConfig()
	config.Targets["raw"] = core.TargetTemplateLocalBare{}
	return config
}

func TestProjectAndWorkspaceHTTPClientsUseTheDaemonsState(t *testing.T) {
	const child = "MJ_TEST_PROJECT_WORKSPACE_HTTP_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		root := t.TempDir()
		globalGit := filepath.Join(root, "gitconfig")
		if err := os.WriteFile(globalGit, nil, 0o666); err != nil {
			t.Fatal(err)
		}
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(serverRuntimeTestsModule, t.Name())).
			Env(child, "1").
			Env("GIT_CONFIG_GLOBAL", globalGit).
			Env("GIT_CONFIG_NOSYSTEM", "1").
			IsolatedStore(root))
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), httpWait)
	defer cancel()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o777); err != nil {
		t.Fatal(err)
	}
	configDir := core.CurrentConfigLayout().Root()
	if err := os.MkdirAll(configDir, 0o777); err != nil {
		t.Fatal(err)
	}
	config := barePreflightConfigS2()
	config.Review.Reviewers = []core.SubagentChoice{{Model: "gpt-6-astra"}}
	// A disabled profile can be named explicitly but cannot be auto-selected.
	profile := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "profile"))
	profile.Enabled = false
	config.Profiles["agent"] = profile
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestHTTPAPI(t, state)
	http := api.HTTP
	workspace, err := http.CreateWorkspace(ctx, "Before")
	if err != nil {
		t.Fatal(err)
	}
	if err := http.RenameWorkspace(ctx, workspace.ID, "After"); err != nil {
		t.Fatal(err)
	}
	if err := http.TouchWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	workspaces, err := http.ListWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(workspaces) == 0 || workspaces[0].Name != "After" {
		t.Fatalf("workspaces = %+v, want the renamed workspace first", workspaces)
	}
	if workspaces[0].LastOpenedAt < workspace.LastOpenedAt {
		t.Fatalf("last opened at %q went back from %q", workspaces[0].LastOpenedAt, workspace.LastOpenedAt)
	}

	completions, err := http.CompletePath(ctx, core.CompletionHostTarget{ID: "raw"}, filepath.Join(root, "pro"), core.CompletionKindDirectories)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(completions.Candidates, func(candidate string) bool { return strings.HasSuffix(candidate, "project/") }) {
		t.Fatalf("completions = %v, want one ending in project/", completions.Candidates)
	}
	preflight, err := http.PreflightNewSession(ctx, &client.NewSessionPreflightRequest{
		ProfileID:        "agent",
		WorkspaceID:      workspace.ID,
		BundleID:         "",
		TargetID:         "raw",
		ProjectDirectory: &project,
		AdditionalMounts: []core.AdditionalMount{},
		RemoteRepairs:    []core.LocalRemoteRepair{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if preflight.ProjectDirectory == nil || *preflight.ProjectDirectory != project {
		t.Fatalf("preflight project directory = %v, want %q", preflight.ProjectDirectory, project)
	}
	if preflight.PlainDirectory != core.PlainDirectoryNoRepository {
		t.Fatalf("preflight plain directory = %q, want %q", preflight.PlainDirectory, core.PlainDirectoryNoRepository)
	}
	t.Run("localized review notices", func(t *testing.T) {
		previous := l10n.Active()
		t.Cleanup(func() { l10n.Configure(string(previous)) })
		notice := core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository)
		for _, lang := range []l10n.Language{"en", "fr", "es", "pt-BR"} {
			want := notice.In(l10n.For(lang))
			if (want == notice.English()) != (lang == "en") {
				t.Fatalf("unexpected %s translation %q", lang, want)
			}
			l10n.Configure(string(lang))
			launch, err := http.PreflightNewSession(ctx, &client.NewSessionPreflightRequest{ProfileID: "agent", WorkspaceID: workspace.ID, TargetID: "raw", ProjectDirectory: &project})
			if err != nil {
				t.Fatal(err)
			}
			directory, err := http.ValidateProjectDirectory(ctx, "raw", project)
			if err != nil {
				t.Fatal(err)
			}
			for route, result := range map[string]client.PreflightNew{"preflight": launch, "validate": directory} {
				if result.ReviewNotice == nil {
					t.Errorf("%s %s missing review_notice", lang, route)
				} else if got := *result.ReviewNotice; got != want {
					t.Errorf("%s %s review_notice = %q, want %q", lang, route, got, want)
				}
			}
		}
	})
	t.Run("localized preflight failures", func(t *testing.T) {
		// The isolated HTTP client sends the active language as Accept-Language.
		language := l10n.Active()
		t.Cleanup(func() { l10n.Configure(string(language)) })
		l10n.Configure("fr")
		for _, test := range []struct{ profile, target, path, message string }{
			{"agent", "raw", "relative", "Saisissez un chemin absolu ou un chemin commençant par ~/."},
			{"agent", "raw", "/private/../project", "Le chemin ne doit pas contenir '..'."},
			{"", "raw", project, "aucun profil activé n’est configuré"},
			{"agent", "missing", project, "cible inconnue"},
		} {
			_, err := http.PreflightNewSession(ctx, &client.NewSessionPreflightRequest{
				ProfileID: test.profile, TargetID: test.target, ProjectDirectory: &test.path,
			})
			var failure *client.HttpApiError
			if !errors.As(err, &failure) || failure.Status != 400 || failure.Message != test.message {
				t.Errorf("expected HTTP 400 %q, got %v", test.message, err)
			}
		}
		const missing = "Ce répertoire n'existe plus. Choisissez un autre répertoire."
		_, err := http.DiscoverProjects(ctx, core.ProjectDiscoveryRequestDirectory{Path: filepath.Join(root, "missing")})
		var failure *client.HttpApiError
		if !errors.As(err, &failure) || failure.Status != 400 || failure.Message != missing {
			t.Errorf("expected HTTP 400 %q, got %v", missing, err)
		}
	})
	discovered, err := http.DiscoverProjects(ctx, core.ProjectDiscoveryRequestDirectory{Path: root, Filter: "project"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(discovered.Entries, func(entry core.ProjectEntry) bool { return entry.Name == "project" }) {
		t.Fatalf("discovered entries = %+v, want project", discovered.Entries)
	}
	catalog, err := http.ProjectCatalog(ctx, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 0 {
		t.Fatalf("catalog projects = %+v, want none", catalog.Projects)
	}
	if _, err := http.ProjectCatalog(ctx, true, true); err != nil {
		t.Fatal(err)
	}
	identity, err := http.SetGitIdentity(ctx, "HTTP Test", "http@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if identity.Name == nil || *identity.Name != "HTTP Test" {
		t.Fatalf("identity name = %v, want %q", identity.Name, "HTTP Test")
	}
	read, err := http.GitIdentity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(read.Email, identity.Email) {
		t.Fatalf("git identity email = %v, want %v", read.Email, identity.Email)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"commit", "-q", "--allow-empty", "-m", "initial"},
	} {
		command := exec.Command("git", args...)
		command.Dir = project
		output, err := core.RunWithInput(command, []byte{})
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		if !output.Status.Success() {
			t.Fatalf("git %v: %s", args, output.Stderr)
		}
	}
	created, _, err := http.CreateProject(ctx, []string{project})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(created.Project.Bundle.Repositories); got != 1 {
		t.Fatalf("created project has %d repositories, want 1", got)
	}
	if err := http.RemoveProject(ctx, created.BundleID); err != nil {
		t.Fatal(err)
	}
	var selection core.MoveSelection
	if err := json.Unmarshal([]byte(`{"session_id":"missing"}`), &selection); err != nil {
		t.Fatal(err)
	}
	_, err = http.PrepareMoveSession(ctx, selection)
	requireHTTPStatus(t, err, 400)
	if err := http.CloseWorkspace(ctx, workspace.ID); err != nil {
		t.Fatal(err)
	}
	remaining, err := http.ListWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 0 {
		t.Fatalf("workspaces after the close = %+v, want none", remaining)
	}
	api.Stop(t)
}

func TestPhoneResumePreviewUsesTheSelectedMirrorAfterCheckoutDisappears(t *testing.T) {
	const child = "MJ_TEST_PHONE_RAW_MIRROR_PREVIEW"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(serverRuntimeTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	checkout, remoteParent, _ := controller.CheckoutWithNetworkRemote(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command("git", "daemon",
		"--reuseaddr",
		"--export-all",
		"--listen=127.0.0.1",
		fmt.Sprintf("--port=%d", port),
		"--base-path="+remoteParent,
	)
	if err := daemon.Start(); err != nil {
		t.Fatalf("start git daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = daemon.Process.Kill()
		_ = daemon.Wait()
	})
	address := fmt.Sprintf("127.0.0.1:%d", port)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		connection, err := net.Dial("tcp", address)
		if err == nil {
			_ = connection.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("git daemon does not accept connections at %s: %v", address, err)
		}
	}
	config, state, id := phoneRawMirrorSession(t, checkout, fmt.Sprintf("git://127.0.0.1:%d/remote.git", port), false)
	result := runResumePreflight(t.Context(), config, state, id, nil, "podman", false, new(atomic.Bool))
	converting, ok := result.Value.(server.PreflightResumeConvertingRawCheckout)
	if !ok {
		t.Fatalf("expected mirror conversion preview: %#v", result)
	}
	preview := converting.Preview
	if preview.Branch == nil {
		t.Fatal("missing preview branch")
	}
	if *preview.Branch != "captured-branch" {
		t.Fatalf("preview branch = %q, want captured-branch", *preview.Branch)
	}
	if preview.CaptureDescription == nil {
		t.Fatal("the preview has no capture description")
	}
}

// phoneRawMirrorSession saves a raw session on a local bare target whose
// checkout records origin, with one published mirror generation. Unless
// keepCheckout, the checkout then disappears, so a resume on a container
// target previews its conversion from that mirror.
func phoneRawMirrorSession(t *testing.T, checkout string, origin string, keepCheckout bool) (core.Config, core.StateState, string) {
	t.Helper()
	store.TestGit(checkout, []string{"remote", "set-url", "origin", origin})
	store.TestGit(checkout, []string{"checkout", "-b", "captured-branch"})
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, checkout, filepath.Join(checkout, "pack"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	session := controller.RawSessionOn("local-bare", checkout)
	bundle := store.LocalBundle(checkout)
	projected, err := mjimport.Snapshot(&bundle, core.ProcessExecutor{}, false)
	if err != nil {
		t.Fatal(err)
	}
	session.Project = &projected
	id := session.ID
	config := controller.ResumeCompatibilityConfig()
	config.Bundles[session.BundleID] = bundle
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(id, id)
	state.Sessions.Insert(id, session)
	if err := store.SaveState(&state); err != nil {
		t.Fatal(err)
	}
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	files := controller.MirrorGitParts(id, []string{"project"})
	metadataIndex := slices.IndexFunc(files, func(file checkpoint.ManifestFile) bool { return strings.HasSuffix(file.Path, "metadata.json") })
	if metadataIndex < 0 {
		t.Fatal("no metadata.json part")
	}
	metadata := &files[metadataIndex]
	bytes, err := core.SerdeJSON(snapshot.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, metadata.Storage), bytes, 0o666); err != nil {
		t.Fatal(err)
	}
	metadata.Len = uint64(len(bytes))
	digest := sha256.Sum256(bytes)
	hash := core.LowerHex(digest[:])
	metadata.Sha256 = &hash
	zero := uint64(0)
	primary := "project"
	manifest := checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: []string{"project"},
		PrimaryRepository:   &primary,
		WorkerFieldsOrdinal: 0,
		Trigger:             "test",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinal:          &zero,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	encoded, err := core.SerdeJSON(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishTestGeneration(id, 1, 0, "one", string(encoded), false); err != nil {
		t.Fatal(err)
	}
	if keepCheckout {
		return config, state, id
	}
	if err := os.RemoveAll(checkout); err != nil {
		t.Fatal(err)
	}
	return config, state, id
}

func TestBundleCredentialNoticeHTTP(t *testing.T) {
	if !isolatedTestStore(t, serverRuntimeTestsModule) {
		return
	}
	var logs syncBuffer
	previous := slog.Default()
	defer slog.SetDefault(previous)
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	api := startTestHTTPAPI(t, testRuntimeStateLoadingTheStore(t))
	language := l10n.Active()
	defer l10n.Configure(string(language))
	l10n.Configure("fr")
	body, err := client.HttpPostJSON[json.RawMessage](t.Context(), api.HTTP, "/api/v1/bundles", map[string]any{
		"sources":         []string{"https://user:secret@github.com/org/repo.git", "https://u2:s2@github.com/org/other.git"},
		"include_project": true,
	})
	api.Stop(t)
	if err != nil {
		t.Fatal(err)
	}
	captured := logs.take()
	if !strings.Contains(captured, "Git URL credentials removed") {
		t.Fatal("missing credential removal warning")
	}
	for _, s := range []string{"secret", "s2", "user:", "u2:"} {
		if strings.Contains(string(body), s) || strings.Contains(captured, s) {
			t.Fatal("credentials in response or logs")
		}
	}
	var response map[string]any
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatal(err)
	}
	if _, ok := response["Notices"]; ok {
		t.Error("internal notices serialized")
	}
	// The web viewer shows the created bundle from this project alone.
	if project, ok := response["project"].(map[string]any); !ok || project["bundle_id"] != response["bundle_id"] {
		t.Errorf("project = %v, want the saved project of bundle %v", response["project"], response["bundle_id"])
	}
	if got, want := response["notice"], core.GitURLCredentialsRemoved().In(l10n.For("fr")); got != want {
		t.Errorf("notice = %v, want %q", got, want)
	}
}

func TestBundleHTTPMutationsImmediatelyUpdateOptions(t *testing.T) {
	const child = "MJ_TEST_BUNDLE_OPTIONS_CHILD"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(serverRuntimeTestsModule, t.Name())).Env(child, "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeStateLoadingTheStore(t)
	// Neither background consumer can capture the runtime on a revision.
	http := startTestHTTPAPIWithRevisions(t, state, newRuntimeRevisions(0)).HTTP
	ctx := t.Context()
	check := func(id string, want bool) {
		t.Helper()
		options, err := client.HttpGetJSON[server.LaunchOptions](ctx, http, "/api/v1/options")
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(options.Bundles, func(b server.LaunchBundle) bool { return b.ID == id }) != want {
			t.Errorf("options bundles = %v, want %q present = %t", options.Bundles, id, want)
		}
	}
	for _, body := range []map[string]any{{"source": "https://github.com/example/quick"}, {"sources": []string{"https://github.com/example/picked"}}} {
		created, err := client.HttpPostJSON[server.CreateBundleResponse](ctx, http, "/api/v1/bundles", body)
		if err != nil {
			t.Fatal(err)
		}
		check(created.BundleID, true)
		// Seed the removal check independently of the creation result.
		if _, err := state.browserViews(nil); err != nil {
			t.Fatal(err)
		}
		if err := http.RemoveProject(ctx, created.BundleID); err != nil {
			t.Fatal(err)
		}
		check(created.BundleID, false)
	}
}

func TestMoveSessionPrefixHTTP(t *testing.T) {
	if !isolatedTestStore(t, serverRuntimeTestsModule) {
		return
	}
	ctx := t.Context()
	workspace, err := store.CreateWorkspace("Move HTTP")
	if err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef0123456789abcdef"
	for _, key := range []string{id, "01234567aaaaaaaaaaaaaaaaaaaaaaaa"} {
		session := runtimeTestSession(key, workspace.ID, core.SessionStateStopped)
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	}
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestHTTPAPI(t, state)
	defer api.Stop(t)
	// The same daemon answers the terminal (loopback token) and a viewer or
	// public API caller (API token): both resolve a prefix once, up front.
	apiToken, err := state.APICredential(ctx)
	if err != nil {
		t.Fatal(err)
	}
	public, err := client.NewHttpDaemonClient(api.URL, apiToken)
	if err != nil {
		t.Fatal(err)
	}
	for name, http := range map[string]*client.HttpDaemonClient{"loopback": api.HTTP, "public": public} {
		t.Run(name, func(t *testing.T) {
			// A unique prefix resolves, passes validation and reaches the Move,
			// which refuses the stopped session (409), not "does not exist".
			_, err := http.PrepareMoveSession(ctx, core.MoveSelection{SessionID: id[:9], ClearResourceAllocation: true})
			requireHTTPStatus(t, err, 409)
			for _, tc := range []struct{ prefix, want string }{
				{id[:8], "is ambiguous"},
				{"ffffffff", "does not exist"},
			} {
				_, err := http.PrepareMoveSession(ctx, core.MoveSelection{SessionID: tc.prefix, ClearResourceAllocation: true})
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("prepare %s: %v, want %s", tc.prefix, err, tc.want)
				} else {
					requireHTTPStatus(t, err, 400)
				}
			}
		})
	}
	// Cancelling a Move is a terminal operation; it takes a prefix too.
	http := api.HTTP
	if err := http.CancelMove(ctx, id[:9], nil); err == nil || !strings.Contains(err.Error(), "awaiting recovery for session "+id) {
		t.Errorf("cancel prefix: %v", err)
	}
	err = http.CancelMove(ctx, "ffffffff", nil)
	requireHTTPStatus(t, err, 400)
	if !strings.Contains(err.Error(), "does not exist") {
		t.Fatal(err)
	}
	// A broken config.toml must not stop the cancel: the prefix still
	// resolves (case-insensitively) to the full id, or is refused as ambiguous.
	if err := os.MkdirAll(filepath.Dir(core.ConfigPath()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(core.ConfigPath(), []byte("not = [toml"), 0600); err != nil {
		t.Fatal(err)
	}
	err = http.CancelMove(ctx, strings.ToUpper(id[:11]), nil)
	if err == nil || !strings.Contains(err.Error(), "awaiting recovery for session "+id) {
		t.Errorf("cancel prefix with a broken config: %v", err)
	}
	err = http.CancelMove(ctx, id[:8], nil)
	if err == nil || !strings.Contains(err.Error(), "is ambiguous") {
		t.Fatalf("cancel ambiguous prefix with a broken config: %v", err)
	}
	requireHTTPStatus(t, err, 400)
}
