// Tests of mj-daemon/src/server_runtime/tests.rs that compare a checked-in
// golden file: the viewer listener resolution (lines 279-336) and the phone new
// session preflight (lines 457-616). The phone session snapshot (lines
// 1170-1767) is in server_runtime_tests_golden_snapshot_test.go.

package daemon

import (
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

func TestGoldenViewerListenerResolution(t *testing.T) {
	certificate, key := "configured-cert.pem", "configured-key.pem"
	resolved, err := resolveServerArgs(t.Context(), ServerArgs{
		bind:            "0.0.0.0:4443",
		tailscaleDetect: true,
		tlsCert:         &certificate,
		tlsKey:          &key,
	}, t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if resolved.bind.String() != "0.0.0.0:4443" {
		t.Fatalf("bind = %s, want 0.0.0.0:4443", resolved.bind)
	}
	if resolved.viewerURL != "https://0.0.0.0:4443" {
		t.Fatalf("viewer URL = %q, want https://0.0.0.0:4443", resolved.viewerURL)
	}
	if resolved.tlsFiles == nil || resolved.tlsFiles.V0 != "configured-cert.pem" || resolved.tlsFiles.V1 != "configured-key.pem" {
		t.Fatalf("TLS files = %v, want the configured pair", resolved.tlsFiles)
	}
	if resolved.tailscale != nil {
		t.Fatal("Tailscale was used with explicit TLS files")
	}
	if resolved.fallbackReason != nil {
		t.Fatalf("fallback reason = %q, want none", *resolved.fallbackReason)
	}

	var out strings.Builder
	fmt.Fprintln(&out, "=== explicit TLS takes precedence (1 viewer endpoint) ===")
	fmt.Fprintf(&out, "viewer URL: %s\n", resolved.viewerURL)
	fmt.Fprintf(&out, "listener bind: %s\n", resolved.bind)
	fmt.Fprintf(&out, "TLS files: %s, %s\n", resolved.tlsFiles.V0, resolved.tlsFiles.V1)
	fmt.Fprintln(&out, "Tailscale detection: not used")
	fmt.Fprintln(&out, "fallback: none")

	bind := tailscaleBind(netip.MustParseAddrPort("127.0.0.1:4765"))
	if bind != netip.MustParseAddrPort("0.0.0.0:4765") {
		t.Fatalf("Tailscale bind = %s, want 0.0.0.0:4765", bind)
	}
	fmt.Fprintln(&out, "=== Tailscale listener bind (1 endpoint) ===")
	fmt.Fprintf(&out, "listener bind: %s\n", bind)
	fmt.Fprintln(&out, "configured port: 4765")

	core.AssertGolden(t, "testdata", "viewer-listener-resolution", out.String())
}

// Hard-won: 0c8dcd72: The web wizard must reject a raw project directory that fails the same validation the TUI already performs.
func TestNewPreflightRejectsABareProjectWithoutAGitHead(t *testing.T) {
	missing := "/definitely/not/a/project"
	_, err := runNewPreflight(bareProjectConfig(), "hel", "raw", &missing)
	if err == nil {
		t.Fatal("a missing project directory must fail preflight")
	}
	if !strings.Contains(err.Error(), "project directory does not exist or is not a directory") {
		t.Fatalf("error = %q, want one naming the missing project directory", err)
	}
	wrapped := fmt.Errorf("host diagnostic: %w", core.RefusalUnusable("cannot use /private/project on host").Wrap(err))
	if terminal, ok := newPreflightFailure(wrapped, true, true).(server.PreflightFailureTerminal); !ok || terminal.Err != wrapped {
		t.Fatalf("expected original project refusal, got %#v", terminal)
	}
	if failure := newPreflightFailure(wrapped, false, true); failure != (server.PreflightFailureValidation{}) {
		t.Fatalf("browser received private project details: %#v", failure)
	}
}

// failedProjectProbe answers every command with one result.
type failedProjectProbe struct {
	core.CommandExecutorDefaults
	output core.CommandOutput
	calls  *atomic.Int32
}

func (p failedProjectProbe) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	if p.calls != nil {
		p.calls.Add(1)
	}
	return p.output, nil
}
func (p failedProjectProbe) ExecuteWithoutDeadline(c *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(c)
}
func (p failedProjectProbe) ExecuteCleanup(c *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(c)
}
func (p failedProjectProbe) ExecuteCleanupWithTimeout(c *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return p.Execute(c)
}
func (p failedProjectProbe) ExecuteWithStdinWithoutDeadline(c *core.CommandSpec, r io.Reader) (core.CommandOutput, error) {
	return p.ExecuteWithStdin(c, r)
}
func (failedProjectProbe) CancellationRequestedWithoutDeadline() bool { return false }
func (failedProjectProbe) PauseDeadline() *core.DeadlinePause         { return core.DeadlinePauseNone() }

// A browser is told the project needs fixing only when the host said so: an
// SSH transport failure or a host without Git means the check could not run.
func TestABrowserPreflightThatCannotReachTheHostIsNotBlamedOnTheProject(t *testing.T) {
	config := core.DefaultConfig()
	config.Targets["build"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "build.example"}}
	directory := "/project"
	for _, tc := range []struct {
		status     int
		stderr     string
		validation bool
	}{
		{255, "ssh: connect to host build.example port 22: Connection refused", false},
		{127, "sh: git: not found", false},
		{44, "__mj_missing_dir__", true},
	} {
		probe := failedProjectProbe{output: core.CommandOutput{Status: tc.status, Stderr: []byte(tc.stderr)}}
		_, err := runNewPreflightWithExecutor(config, "", "build", &directory, probe)
		if err == nil {
			t.Fatalf("status %d: expected failure", tc.status)
		}
		failure := newPreflightFailure(err, false, true)
		_, controllerFailure := failure.(server.PreflightFailureController)
		if tc.validation && failure != (server.PreflightFailureValidation{}) || !tc.validation && !controllerFailure {
			t.Errorf("status %d: unexpected failure %T for %v", tc.status, failure, err)
		}
	}
}

// A missing attached directory is still the person's to fix, including a
// path that runs through a file (ENOTDIR on Unix).
func TestABrowserPreflightNamesAMissingAttachedDirectory(t *testing.T) {
	config := core.DefaultConfig()
	config.Targets["podman"] = core.TargetTemplateLocalPodman{}
	root := t.TempDir()
	file := filepath.Join(root, "README.md")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{filepath.Join(root, "missing"), filepath.Join(file, "subdir")} {
		err := validateNewMounts(&config, "podman", []core.AdditionalMount{{Source: source}}, nil)
		if err == nil {
			t.Fatalf("%s: expected missing mount to fail", source)
		}
		wrapped := &errorContext{message: (&invalidNewMount{}).Error(), cause: err, value: &invalidNewMount{}}
		if failure := newPreflightFailure(wrapped, false, false); failure != (server.PreflightFailureInvalidMount{}) {
			t.Errorf("%s: unexpected failure %T for %v", source, failure, err)
		}
	}
}

// A proposed repair can go stale between selecting the project and confirming the repair.
func TestABrowserPreflightRejectsInapplicableRemoteRepairs(t *testing.T) {
	config := bareProjectConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/home/dev/.codex")
	config.Targets["podman"] = core.TargetTemplateLocalPodman{}
	repo, _, _ := controller.CheckoutWithNetworkRemote(t)
	config.Bundles["hel"] = core.ProjectBundle{
		PrimaryRepo:  "hel",
		Repositories: []core.ProjectRepository{{ID: "hel", Local: &repo, Destination: "hel"}},
	}
	// A checkout moved away after the repair was proposed.
	removed := filepath.Join(t.TempDir(), "moved")
	config.Bundles["gone"] = core.ProjectBundle{
		PrimaryRepo:  "gone",
		Repositories: []core.ProjectRepository{{ID: "gone", Local: &removed, Destination: "gone"}},
	}
	for _, tc := range []struct {
		name, target, bundle, path string
		directory                  *string
	}{
		{"outside bundle", "podman", "hel", t.TempDir(), nil},
		{"already repaired", "podman", "hel", repo, nil},
		{"removed checkout", "podman", "gone", removed, nil},
		{"bare target", "raw", "", repo, &repo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := preflightNewRequest(config, client.NewSessionPreflightRequest{
				ProfileID: "codex", TargetID: tc.target, BundleID: tc.bundle, ProjectDirectory: tc.directory,
				RemoteRepairs: []core.LocalRemoteRepair{{Path: tc.path, Branch: "master", ReplacementRemote: "origin"}},
			}, core.NewCancellableProcessExecutor(new(atomic.Bool)))
			if _, ok := core.RefusalOf(err); !ok {
				t.Fatalf("expected repair refusal, got %v", err)
			}
			if !server.IsCallerFailure(err) {
				t.Fatalf("expected caller failure, got %v", err)
			}
			if _, failed := newPreflightFailure(err, false, false).(server.PreflightFailureController); failed {
				t.Errorf("unexpected controller failure for %v", err)
			}
		})
	}
}

func TestPreflightDistinguishesAnUnusableRemoteHEADFromAProbeFailure(t *testing.T) {
	config := core.DefaultConfig()
	config.Targets["podman"] = core.TargetTemplateLocalPodman{}
	github := "owner/repo"
	config.Bundles["hel"] = core.ProjectBundle{
		PrimaryRepo:  "hel",
		Repositories: []core.ProjectRepository{{ID: "hel", Github: &github, Destination: "hel"}},
	}
	const commit = "0123456789012345678901234567890123456789\tHEAD\n"
	for _, advertisement := range []string{"", commit, "ref: refs/heads/main\tHEAD\n", "ref: refs/heads/private..branch\tHEAD\n" + commit} {
		probe := failedProjectProbe{output: core.CommandOutput{Stdout: []byte(advertisement)}}
		_, err := runNewPreflightWithExecutor(config, "hel", "podman", nil, probe)
		if !server.IsCallerFailure(err) || newPreflightFailure(err, false, false) != (server.PreflightFailureInvalidRepository{}) {
			t.Errorf("advertisement %q: expected invalid repository, got %v", advertisement, err)
			continue
		}
		failure := server.ApiFailureFromError(t.Context(), err)
		if failure.Status != 409 || failure.Words.IsZero() {
			t.Fatalf("expected worded precondition, got %+v", failure)
		}
		for _, language := range []l10n.Language{"en", "es", "fr", "pt-BR"} {
			message := failure.Words.In(l10n.For(language))
			if !strings.Contains(message, `"hel"`) || strings.Contains(message, "owner/repo") || strings.Contains(message, "private") || language != "en" && message == failure.Words.English() {
				t.Errorf("%s: expected translated repository advice, got %q", language, message)
			}
		}
	}
	for _, output := range []core.CommandOutput{
		{Status: 128, Stderr: []byte("fatal: Could not resolve host: github.com")},
		{Stdout: []byte("ref: refs/heads/main\tHEAD\ninvalid\tHEAD\n")},
		{Stdout: []byte{0xff}},
	} {
		_, err := runNewPreflightWithExecutor(config, "hel", "podman", nil, failedProjectProbe{output: output})
		if err == nil || server.IsCallerFailure(err) {
			t.Fatalf("output %v: expected infrastructure failure, got %v", output, err)
		}
		if _, ok := newPreflightFailure(err, false, false).(server.PreflightFailureController); !ok {
			t.Errorf("status %d: expected controller failure for %v", output.Status, err)
		}
	}
}

func TestABrowserPreflightDistinguishesAMissingCheckoutFromAGitFailure(t *testing.T) {
	config := core.DefaultConfig()
	config.Targets["podman"] = core.TargetTemplateLocalPodman{}
	path := t.TempDir()
	config.Bundles["hel"] = core.ProjectBundle{PrimaryRepo: "hel", Repositories: []core.ProjectRepository{{ID: "hel", Local: &path, Destination: "hel"}}}
	_, err := runNewPreflightWithExecutor(config, "hel", "podman", nil, core.ProcessExecutor{})
	if !server.IsCallerFailure(err) || newPreflightFailure(err, false, false) != (server.PreflightFailureInvalidRepository{}) {
		t.Fatalf("expected invalid repository, got %v", err)
	}
	// A loopback client reads only the refusal's own sentence.
	want := `Project "hel" is not a Git repository. Restore the checkout or choose another directory.`
	if refusal, _ := core.RefusalOf(err); refusal.Message() != want {
		t.Errorf("refusal = %q, want %q", refusal.Message(), want)
	}
	probe := failedProjectProbe{output: core.CommandOutput{Status: 128, Stderr: []byte("fatal: failed to read config")}}
	_, err = runNewPreflightWithExecutor(config, "hel", "podman", nil, probe)
	if err == nil || server.IsCallerFailure(err) {
		t.Fatalf("expected infrastructure failure, got %v", err)
	}
	if _, ok := newPreflightFailure(err, false, false).(server.PreflightFailureController); !ok {
		t.Errorf("expected controller failure for %v", err)
	}
}

func TestGoldenPhoneNewSessionPreflight(t *testing.T) {
	var out strings.Builder

	// A fresh primary checkout: the source tree may itself be a linked
	// worktree, which changes the managed-worktree default.
	repository := controller.CommittedRepository(t)
	accepted, err := runNewPreflight(bareProjectConfig(), "hel", "raw", &repository)
	if err != nil {
		t.Fatalf("a committed repository has a valid Git HEAD: %v", err)
	}

	if len(accepted.DirtyRepositories) != 0 {
		t.Fatalf("dirty repositories = %v, want none", accepted.DirtyRepositories)
	}
	if accepted.ProjectDirectory == nil {
		t.Fatal("the accepted preflight has no project directory")
	}
	fmt.Fprintln(&out, "=== raw local project accepted (1 preflight review) ===")
	stableReview := accepted
	project := "<project>"
	stableReview.ProjectDirectory = &project
	fmt.Fprintln(&out, prettyJSON(t, stableReview))

	// Review is on, but the folder has no Git commits: the review step must
	// say the session will be created with review off.
	folder := t.TempDir()
	config := bareProjectConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/home/dev/.codex")
	config.Review.Reviewers = []core.SubagentChoice{{Model: "gpt-6-astra", Effort: nil}}
	plain, err := runNewPreflight(config, "hel", "raw", &folder)
	if err != nil {
		t.Fatalf("a folder without Git commits is a valid local project: %v", err)
	}
	folderLabel := "<folder>"
	plain.ProjectDirectory = &folderLabel
	fmt.Fprintln(&out, "=== folder without Git commits accepted with review off (1 preflight review) ===")
	fmt.Fprintln(&out, prettyJSON(t, plain))

	_, err = preflightNewRequest(config, client.NewSessionPreflightRequest{
		WorkspaceID:      "",
		ProfileID:        "codex",
		BundleID:         "",
		TargetID:         "raw",
		ProjectDirectory: &folder,
		RemoteRepairs:    []core.LocalRemoteRepair{},
		AdditionalMounts: []core.AdditionalMount{{
			Source:      folder,
			Destination: "/attached",
			Access:      core.MountAccessRo,
		}},
	}, core.NewCancellableProcessExecutor(new(atomic.Bool)))
	if err == nil {
		t.Fatal("shared preflight refuses mounts on bare targets")
	}
	fmt.Fprintln(&out, "=== shared HTTP/control launch validation ===")
	fmt.Fprintln(&out, "result: rejected")
	fmt.Fprintf(&out, "reason: %s\n", err)

	isolated := core.DefaultConfig()
	isolated.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			Image:            "test-image",
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}
	local := "/definitely/not/a/repository"
	isolated.Bundles["hel"] = core.ProjectBundle{
		PrimaryRepo: "hel",
		Repositories: []core.ProjectRepository{{
			ID:           "hel",
			Github:       nil,
			Local:        &local,
			Destination:  "hel",
			GitRef:       nil,
			MbxNamespace: nil,
		}},
	}
	_, err = runNewPreflight(isolated, "hel", "podman", nil)
	if err == nil {
		t.Fatal("an isolated bundle cannot use a local source")
	}
	detail := err.Error()
	if !strings.Contains(detail, "repository") {
		t.Fatalf("error = %q, want one naming the repository", detail)
	}
	fmt.Fprintln(&out, "=== isolated project rejected (1 preflight review) ===")
	fmt.Fprintln(&out, "result: rejected")
	fmt.Fprintf(&out, "reason: %s\n", strings.ReplaceAll(detail, "/definitely/not/a/repository", "<local repository>"))

	core.AssertGolden(t, "testdata", "phone-new-session-preflight", out.String())
}

// prettyJSON is `serde_json::to_string_pretty(&value)`.
func prettyJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := core.SerdeJSONPretty(value)
	if err != nil {
		t.Fatalf("could not serialise %T: %v", value, err)
	}
	return string(encoded)
}

func TestNewPreflightRejectsInvalidChoicesBeforeGitDiscovery(t *testing.T) {
	directory := t.TempDir()
	for _, tc := range []struct {
		name, profile, target, want string
	}{
		{"disabled target", "codex", "off", `runtime "off" is turned off; turn it on in Settings › Runtimes or choose another`},
		{"unknown target", "codex", "missing", "unknown target"},
		{"unknown profile", "missing", "podman", "unknown profile"},
		{"auto without enabled profiles", "", "podman", "no enabled profile is configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := core.DefaultConfig()
			profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
			profile.Enabled = tc.profile != ""
			config.Profiles["codex"] = profile
			config.Targets["podman"] = core.TargetTemplateLocalPodman{}
			config.Targets["off"] = core.TargetTemplateLocalPodman{}
			config.DisabledTargets = map[string]struct{}{"off": {}}
			var calls atomic.Int32
			probe := failedProjectProbe{output: core.CommandOutput{Status: 128}, calls: &calls}
			_, err := preflightNewRequest(config, client.NewSessionPreflightRequest{ProfileID: tc.profile, TargetID: tc.target, ProjectDirectory: &directory}, probe)
			if words, ok := server.CallerFailureWords(err); !ok || words.English() != tc.want {
				t.Errorf("got %v, want caller refusal %q", err, tc.want)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("ran %d discovery commands before refusing launch", n)
			}
		})
	}
}

func TestNewPreflightAcceptsNamedDisabledProfile(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	project, workspaceID, _ := restoreFixture(t, func(config *core.Config, _ string) {
		profile := config.Profiles["codex"]
		profile.Enabled = false
		config.Profiles["codex"] = profile
		config.Targets["bare"] = core.TargetTemplateLocalBare{}
	})
	cacheRestoreOrigin(project)
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"bare", "podman"} {
		t.Run(target, func(t *testing.T) {
			_, err := preflightNewRequest(config, client.NewSessionPreflightRequest{
				WorkspaceID: workspaceID, ProfileID: "codex", TargetID: target, ProjectDirectory: &project,
			}, preflightRemoteExecutor{})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
