// Port of mj-setup/src/doctor/tests.rs: the harness profile, secret and AWS
// scope check tests.

package setup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: 871a4d9b: one unresolved profile credential stopped the whole config and daemon upgrade instead of a per-profile readiness refusal.
func TestDoctorReportsAProfileOrTargetThatCannotStartWithTheFix(t *testing.T) {
	directory := t.TempDir()
	home := filepath.Join(directory, "deepseek")
	if err := os.Mkdir(home, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"model_provider = \"deepseek\"\n\n[model_providers.deepseek]\n"+
			"base_url = \"https://api.deepseek.com\"\nwire_api = \"responses\"\nenv_key = \"MJ_TEST_UNSET_PROVIDER_KEY\"\n",
	), 0o666); err != nil {
		t.Fatal(err)
	}
	dsh := filepath.Join(directory, "dsh")
	if err := os.Mkdir(dsh, 0o777); err != nil {
		t.Fatal(err)
	}
	limit := core.DshACPInstructionsLimit
	if err := os.WriteFile(filepath.Join(dsh, "AGENTS.md"), []byte(strings.Repeat("x", limit+1)), 0o666); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(directory, "config.toml")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf(
		"version = %d\n\n[profiles.deepseek]\nkind = \"codex\"\nhome = %s\n\n"+
			"[profiles.dsh]\nkind = \"dsh\"\nhome = %s\n\n"+
			"[profiles.dsh.environment]\nDEEPSEEK_API_KEY = \"sk-dummy\"\n\n"+
			"[targets.boxed]\nkind = \"podman\"\nimage = \"example\"\n\n"+
			"[targets.boxed.environment]\nTOKEN = { from_secret = \"TOKEN\" }\n",
		core.ConfigVersion, core.RustDebugString(home), core.RustDebugString(dsh),
	)), 0o666); err != nil {
		t.Fatal(err)
	}
	// The configuration loads even though neither can start.
	config, err := core.ConfigLoadFrom(configPath)
	if err != nil {
		t.Fatal(err)
	}

	profiles := harnessChecks(f2StatusOf(config), &config, alwaysFailingExecutor())
	profileIndex := slices.IndexFunc(profiles, func(check DoctorCheck) bool { return check.ID == "harness.profile:deepseek" })
	if profileIndex < 0 {
		t.Fatal("the profile is reported")
	}
	profile := profiles[profileIndex]
	if profile.Status != CheckStatusFixable {
		t.Fatalf("status %v", profile.Status)
	}
	if !strings.Contains(profile.Detail, "Export it and run `mj daemon restart`") || !strings.Contains(profile.Detail, "MJ_TEST_UNSET_PROVIDER_KEY") {
		t.Fatal(profile.Detail)
	}
	// Hard-won: DSH campaign 2026-10-23: doctor reported a DSH profile ready while its AGENTS.md could not be loaded
	dshIndex := slices.IndexFunc(profiles, func(check DoctorCheck) bool { return check.ID == "harness.profile:dsh" })
	if dshIndex < 0 {
		t.Fatal("the DSH profile is reported")
	}
	dshCheck := profiles[dshIndex]
	if dshCheck.Status != CheckStatusFixable {
		t.Fatalf("status %v", dshCheck.Status)
	}
	// The words name the file as DSH does; doctor also reads the cause, which
	// says where it is.
	wantDetail := fmt.Sprintf("AGENTS.md is %d bytes, but dsh-acp loads at most %d bytes", limit+1, limit)
	if !strings.Contains(dshCheck.Detail, wantDetail) || !strings.Contains(dshCheck.Detail, filepath.Join(dsh, "AGENTS.md")) {
		t.Fatal(dshCheck.Detail)
	}

	secrets := secretChecks(f2StatusOf(config), enabledRuntimes(f2StatusOf(config)), configPath)
	targetIndex := slices.IndexFunc(secrets, func(check DoctorCheck) bool { return check.ID == "targets.environment:boxed" })
	if targetIndex < 0 {
		t.Fatal("the target is reported")
	}
	target := secrets[targetIndex]
	if target.Status != CheckStatusFixable {
		t.Fatalf("status %v", target.Status)
	}
	if !strings.Contains(target.Detail, "TOKEN = { from_secret") {
		t.Fatal(target.Detail)
	}
}

func TestDoctorReportsAnInlineTokenProviderAsUsagePriced(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"model_provider = \"deepseek\"\n[model_providers.deepseek]\n"+
			"base_url = \"https://api.deepseek.com/v1\"\nwire_api = \"responses\"\n"+
			"experimental_bearer_token = \"inline-key\"\n",
	), 0o666); err != nil {
		t.Fatal(err)
	}
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	got := profileQuotaSource(&profile)
	want := "pay-per-use through api.deepseek.com, counted as 100% left when choosing a sub-agent's profile"
	if got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

func TestDoctorPointsPlainTextCredentialsAtTheSecretsFileAndChecksItsMode(t *testing.T) {
	directory := t.TempDir()
	configPath := filepath.Join(directory, "config.toml")
	secrets := filepath.Join(directory, core.SecretsFile)
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{}
	config.Targets = map[string]core.TargetTemplate{}
	var literal core.Environment
	literal.Insert("ZAI_API_KEY", "plain")
	literal.Insert("PATH", "/usr/bin")
	plain := core.NewHarnessProfile(core.HarnessKindCodex, "/profiles/plain")
	plain.Environment = literal
	config.Profiles["plain"] = plain
	referenced := core.WithSecretResolver(
		core.SecretResolverFixed(nil, map[string]string{"ZAI_API_KEY": "stored"}),
		func() core.Environment {
			return core.EnvironmentFromSources(map[string]core.EnvironmentValue{
				"ZAI_API_KEY": core.EnvironmentValueFromSecret{Value: "ZAI_API_KEY"},
			})
		},
	)
	referencing := core.NewHarnessProfile(core.HarnessKindCodex, "/profiles/referenced")
	referencing.Environment = referenced
	config.Profiles["referenced"] = referencing
	target := container("ghcr.io/example/agent:latest")
	target.Environment.Insert("GH_TOKEN", "plain")
	config.Targets["podman"] = core.TargetTemplateLocalPodman{ContainerTemplate: target}

	checks := secretChecks(f2StatusOf(config), enabledRuntimes(f2StatusOf(config)), configPath)
	ids := make([]string, 0, len(checks))
	for _, check := range checks {
		ids = append(ids, check.ID)
	}
	if want := []string{"profiles.secrets:plain", "targets.secrets:podman"}; !slices.Equal(ids, want) {
		t.Fatalf("%q, want %q: %+v", ids, want, checks)
	}
	for _, check := range checks {
		if check.Status != CheckStatusWarning {
			t.Fatalf("%+v", check)
		}
	}
	remediation := *checks[0].Remediation
	if !strings.Contains(remediation, "from_secret") || !strings.Contains(remediation, secrets) {
		t.Fatal(remediation)
	}
	if !strings.Contains(checks[0].Detail, "ZAI_API_KEY") || strings.Contains(checks[0].Detail, "PATH") {
		t.Fatal(checks[0].Detail)
	}

	if runtime.GOOS != "windows" {
		if err := os.WriteFile(secrets, []byte("ZAI_API_KEY = \"stored\"\n"), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(secrets, 0o644); err != nil {
			t.Fatal(err)
		}
		fileCheck := secretChecks(f2StatusOf(config), enabledRuntimes(f2StatusOf(config)), configPath)[0]
		if fileCheck.ID != "secrets.file" {
			t.Fatal(fileCheck.ID)
		}
		if fileCheck.Status != CheckStatusWarning {
			t.Fatalf("status %v", fileCheck.Status)
		}
		if !strings.Contains(*fileCheck.Remediation, "chmod 600") {
			t.Fatal(*fileCheck.Remediation)
		}
		if err := os.Chmod(secrets, 0o600); err != nil {
			t.Fatal(err)
		}
		fileCheck = secretChecks(f2StatusOf(config), enabledRuntimes(f2StatusOf(config)), configPath)[0]
		if fileCheck.Status != CheckStatusReady {
			t.Fatalf("%+v", fileCheck)
		}
	}
}

func TestGoldenDoctorReportsWhatAwsCredentialsBedrockSessionsReceive(t *testing.T) {
	home := t.TempDir()
	profile := func(role *core.AwsRoleConfig) *core.HarnessProfile {
		value := core.NewHarnessProfile(core.HarnessKindClaude, home)
		value.Environment = core.EnvironmentFromMap(map[string]string{
			"CLAUDE_CODE_USE_BEDROCK": "1",
			"AWS_PROFILE":             "work",
		})
		value.AWS = role
		return &value
	}
	newRole := func() *core.AwsRoleConfig {
		return &core.AwsRoleConfig{RoleARN: "arn:aws:iam::123456789012:role/mj-bedrock"}
	}
	containers := map[string]core.TargetTemplate{
		"podman": core.TargetTemplateLocalPodman{ContainerTemplate: container("ghcr.io/example/dev:1")},
	}
	localOnly := map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
	granted := func() string {
		decoder := json.NewDecoder(strings.NewReader(targets.TestFixturesAssumeRole))
		decoder.UseNumber()
		var document map[string]any
		if err := decoder.Decode(&document); err != nil {
			t.Fatal(err)
		}
		document["Credentials"].(map[string]any)["Expiration"] = "2099-01-01T00:00:00+00:00"
		var encoded bytes.Buffer
		encoder := json.NewEncoder(&encoded)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(document); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(encoded.String(), "\n")
	}()
	denied := "AWS refused request: AccessDenied"

	var checks []DoctorCheck
	// No role: sessions on the container target get the host's credentials.
	checks = append(checks, awsScopeCheck("bedrock", profile(nil), containers, alwaysFailingExecutor())...)
	// No role, but only raw local sessions, which read the host's files anyway.
	if got := awsScopeCheck("bedrock", profile(nil), localOnly, alwaysFailingExecutor()); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	// A role the host's login can assume.
	ok := newFakeExecutor(respond(output(granted)))
	checks = append(checks, awsScopeCheck("bedrock", profile(newRole()), containers, ok)...)
	probe := ok.seen()
	if len(probe) != 1 || !slices.Equal(probe[0].Args, []string{targets.AWSHelperArg}) || !probe[0].SensitiveOutput {
		t.Fatalf("unexpected helper command: %+v", probe)
	}
	var request struct {
		SessionName string              `json:"session_name"`
		Profile     string              `json:"profile"`
		Role        *core.AwsRoleConfig `json:"role"`
	}
	if err := json.Unmarshal(ok.inputs[0], &request); err != nil {
		t.Fatal(err)
	}
	if request.Profile != "work" || request.Role == nil || request.Role.RoleARN != newRole().RoleARN {
		t.Fatalf("request: %+v", request)
	}
	name := request.SessionName
	id, hasPrefix := strings.CutPrefix(name, "mj-")
	if !hasPrefix || len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		t.Fatal(name)
	}
	// A role the host's login cannot assume.
	refused := newFakeExecutor(respond(failed(denied)))
	checks = append(checks, awsScopeCheck("bedrock", profile(newRole()), containers, refused)...)
	// A role on a profile that only runs raw local sessions has no effect.
	checks = append(checks, awsScopeCheck("bedrock", profile(newRole()), localOnly, alwaysFailingExecutor())...)

	ownIdentity := container("ghcr.io/example/dev:1")
	ownIdentity.Environment = core.EnvironmentFromMap(map[string]string{"AWS_PROFILE": "team"})
	mixed := map[string]core.TargetTemplate{
		"podman":       core.TargetTemplateLocalPodman{ContainerTemplate: container("ghcr.io/example/dev:1")},
		"localhost":    core.TargetTemplateLocalBare{},
		"own-identity": core.TargetTemplateLocalDocker{ContainerTemplate: ownIdentity},
	}
	grantedAgain := newFakeExecutor(respond(output(granted)))
	checks = append(checks, awsScopeCheck("bedrock", profile(newRole()), mixed, grantedAgain)...)

	// A table on a profile that does not use the AWS chain has no effect;
	// sessions run, and doctor says so.
	notBedrock := core.NewHarnessProfile(core.HarnessKindClaude, home)
	notBedrock.AWS = newRole()
	checks = append(checks, awsScopeCheck("claude", &notBedrock, containers, alwaysFailingExecutor())...)

	// A role on a Codex profile whose provider configuration cannot be read:
	// unknown is not "not Bedrock", so doctor asks the same question launch and
	// the sync do, and reports the read error instead of dismissing the role.
	unreadable := t.TempDir()
	if err := os.WriteFile(filepath.Join(unreadable, "config.toml"), []byte("model_provider = [unterminated"), 0o666); err != nil {
		t.Fatal(err)
	}
	unreadableProfile := core.NewHarnessProfile(core.HarnessKindCodex, unreadable)
	unreadableProfile.AWS = newRole()
	checks = append(checks, awsScopeCheck("codex-bedrock", &unreadableProfile, containers, alwaysFailingExecutor())...)

	// Only a Windows target reads the switch and the AWS profile in another
	// case, so each target is judged, and its login probed, by its own rules.
	hosts := map[string]core.TargetTemplate{
		"podman": containers["podman"],
		"winbox": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox", Os: core.SshHostOsWindows}},
	}
	t.Setenv("AWS_PROFILE", "ambient")
	for _, environment := range []map[string]string{
		{"claude_code_use_bedrock": "1", "aws_profile": "mixed"},
		{"CLAUDE_CODE_USE_BEDROCK": "1", "aws_profile": "mixed"},
	} {
		mixedCase := profile(newRole())
		mixedCase.Environment = core.EnvironmentFromMap(environment)
		probes := newFakeExecutor(respond(failed(denied)), respond(failed(denied)))
		checks = append(checks, awsScopeCheck("mixed-case", mixedCase, hosts, probes)...)
	}

	// Same login but different default session policies require separate probes.
	for _, env := range []map[string]string{
		{"claude_code_use_bedrock": "1", "CLAUDE_CODE_USE_MANTLE": "1"},
		{"claude_code_use_bedrock": "1", "CLAUDE_CODE_USE_ANTHROPIC_AWS": "1", "ANTHROPIC_AWS_WORKSPACE_ID": "ws"},
	} {
		mixedProvider := profile(newRole())
		mixedProvider.Environment = core.EnvironmentFromMap(env)
		probes := newFakeExecutor(respond(output(granted)), respond(output(granted)))
		if got := awsScopeCheck("mixed", mixedProvider, hosts, probes); len(got) != 2 || got[0].Status != CheckStatusReady || got[1].Status != CheckStatusReady || len(probes.seen()) != 2 {
			t.Fatalf("role checks for %v: %+v", env, got)
		}
	}

	// A target's credentials may come from a reference. One that does not
	// resolve keeps sessions off the target, so nothing is said about them.
	referring := func(secrets map[string]string) core.TargetTemplate {
		template := container("ghcr.io/example/dev:1")
		template.Environment = core.WithSecretResolver(core.SecretResolverFixed(nil, secrets), func() core.Environment {
			return core.EnvironmentFromSources(map[string]core.EnvironmentValue{
				"AWS_ACCESS_KEY_ID": core.EnvironmentValueFromSecret{Value: "TEAM_KEY"},
			})
		})
		return core.TargetTemplateLocalDocker{ContainerTemplate: template}
	}
	references := map[string]core.TargetTemplate{
		"resolved":   referring(map[string]string{"TEAM_KEY": "key"}),
		"unresolved": referring(nil),
	}
	if got := awsScopeCheck("bedrock", profile(nil), references, alwaysFailingExecutor()); len(got) != 0 {
		t.Fatalf("a target with its own credentials receives the host's: %+v", got)
	}
	checks = append(checks, awsScopeCheck("bedrock", profile(newRole()), references, alwaysFailingExecutor())...)

	// Doctor names the targets that cannot use a profile another target can.
	// The other local runtimes are off, so the output is the same everywhere.
	t.Setenv("MINIMAX_API_KEY", "")
	mcode := core.NewHarnessProfile(core.HarnessKindMcode, home)
	mcode.Environment = core.EnvironmentFromMap(map[string]string{"Minimax_Api_Key": "key"})
	mixedHosts := core.DefaultConfig()
	mixedHosts.Targets = hosts
	mixedHosts.DisabledTargets = map[string]struct{}{"localhost": {}, "docker": {}, "apple-container": {}}
	checks = append(checks, harnessProfileChecks("mcode", &mcode, mixedHosts.SessionSites(mcode.Kind), mixedHosts.SessionSites(mcode.Kind), alwaysFailingExecutor())...)
	mcode.Enabled = false
	checks = append(checks, harnessProfileChecks("mcode-disabled", &mcode, mixedHosts.SessionSites(mcode.Kind), mixedHosts.SessionSites(mcode.Kind), alwaysFailingExecutor())...)
	// A runtime that cannot launch the harness at all is not one of them.
	dsh := core.NewHarnessProfile(core.HarnessKindDsh, home)
	dsh.Environment = core.EnvironmentFromMap(map[string]string{"DEEPSEEK_API_KEY": "key", "deepseek_api_key": " "})
	checks = append(checks, harnessProfileChecks("dsh", &dsh, mixedHosts.SessionSites(dsh.Kind), mixedHosts.SessionSites(dsh.Kind), alwaysFailingExecutor())...)
	// Claude Code uses Vertex AI or Foundry ahead of a Claude login, so doctor
	// neither asks for a login nor takes a leftover one as proof.
	vertex := core.NewHarnessProfile(core.HarnessKindClaude, home)
	vertex.Environment = core.EnvironmentFromMap(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1"})
	checks = append(checks, harnessProfileChecks("vertex", &vertex, mixedHosts.SessionSites(vertex.Kind), mixedHosts.SessionSites(vertex.Kind), alwaysFailingExecutor())...)
	if err := os.WriteFile(filepath.Join(home, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"leftover"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	foundry := core.NewHarnessProfile(core.HarnessKindClaude, home)
	foundry.Environment = core.EnvironmentFromMap(map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1"})
	checks = append(checks, harnessProfileChecks("foundry", &foundry, mixedHosts.SessionSites(foundry.Kind), mixedHosts.SessionSites(foundry.Kind), alwaysFailingExecutor())...)

	// The identity probe runs here and must still get the AWS profile that only
	// a Windows harness reads.
	mixedCase := profile(nil)
	mixedCase.Environment = core.EnvironmentFromMap(map[string]string{"claude_code_use_bedrock": "1", "aws_profile": "mixed"})
	identity := newFakeExecutor(respond(output(`{"Account":"123456789012"}`)))
	if check := harnessProfileCheck("mixed-case", mixedCase, core.SessionSite{LaunchSite: core.ProfileOnlySite(core.SshHostOsWindows)}, nil, identity, make(map[core.SshHostOs]error)); check.Status != CheckStatusReady {
		t.Fatalf("%+v", check)
	}
	if got := identity.seen()[0].Env["AWS_PROFILE"]; got != "mixed" {
		t.Fatalf("the identity probe used AWS profile %q", got)
	}

	var rendered strings.Builder
	if err := RenderHuman(checks, &rendered); err != nil {
		t.Fatalf("render doctor checks: %v", err)
	}
	core.AssertGolden(t, "testdata", "doctor-aws-scope-checks", strings.ReplaceAll(rendered.String(), home, "<home>"))
}

// A launch hands Claude Code a token from the profile's environment or the
// stored setup token, so a profile with one needs no login on that target
// (#2532).
func TestDoctorAcceptsAClaudeTokenWhereALaunchSuppliesIt(t *testing.T) {
	const windows, posix = "winbox", "podman"
	noLogin := alwaysFailingExecutor()
	awsWorks := newFakeExecutor(respond(output(`{"Account":"123456789012"}`)))
	for _, tc := range []struct {
		name        string
		environment map[string]string
		stored      string
		off         string
		executor    core.CommandExecutor
		want        []string
	}{
		{"one host and a token", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "token"}, "", windows, noLogin, []string{"ready harness.profile:claude"}},
		{"one host and an API key", map[string]string{"ANTHROPIC_API_KEY": "key"}, "", windows, noLogin, []string{"ready harness.profile:claude"}},
		{"one host and a stored token", nil, "token", windows, noLogin, []string{"ready harness.profile:claude"}},
		{"one host and an unusable stored token", nil, "not a token", windows, noLogin, []string{"fixable harness.profile:claude"}},
		{"a token, and Bedrock on Windows alone", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "token", "claude_code_use_bedrock": "1"}, "", "", awsWorks, []string{"ready harness.profile:claude"}},
		{"a token, and Bedrock without AWS on Windows alone", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "token", "claude_code_use_bedrock": "1"}, "", "", noLogin, []string{"ready harness.profile:claude", "warning harness.profile.target:claude:winbox"}},
		{"a token beside Vertex", map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_API_KEY": "key"}, "", windows, noLogin, []string{"warning harness.profile:claude"}},
		{"a stored token beside Foundry", map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1"}, "token", windows, noLogin, []string{"warning harness.profile:claude"}},
		{"no login beside Claude Platform on AWS", map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1"}, "", windows, noLogin, []string{"fixable harness.profile:claude"}},
		{"no login beside Claude Platform on Google Cloud", map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD": "1"}, "", windows, noLogin, []string{"warning harness.profile:claude"}},
		{"no login beside Mantle", map[string]string{"CLAUDE_CODE_USE_MANTLE": "1"}, "", windows, noLogin, []string{"fixable harness.profile:claude"}},
		{"a gateway beside Bedrock", map[string]string{"CLAUDE_CODE_USE_GATEWAY": "1", "ANTHROPIC_BASE_URL": "https://gateway.example", "ANTHROPIC_AUTH_TOKEN": "token", "CLAUDE_CODE_USE_BEDROCK": "1"}, "", windows, noLogin, []string{"ready harness.profile:claude"}},
		{"a gateway switch without its URL beside Bedrock", map[string]string{"CLAUDE_CODE_USE_GATEWAY": "1", "ANTHROPIC_AUTH_TOKEN": "token", "CLAUDE_CODE_USE_BEDROCK": "1"}, "", windows, noLogin, []string{"fixable harness.profile:claude"}},
		{"no login, and Vertex on Windows alone", map[string]string{"claude_code_use_vertex": "1"}, "", "", noLogin, []string{"fixable harness.profile:claude"}},
		{"a token, and Vertex on Windows alone", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "token", "claude_code_use_vertex": "1"}, "", "", noLogin, []string{"ready harness.profile:claude", "warning harness.profile.target:claude:winbox"}},
		{"a token, and Foundry on Windows alone", map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "token", "claude_code_use_foundry": "1"}, "", "", noLogin, []string{"ready harness.profile:claude", "warning harness.profile.target:claude:winbox"}},
		// POSIX sessions do not read the token, so they need the login (#2743).
		{"a token only Windows reads", map[string]string{"Claude_Code_OAuth_Token": "token"}, "", "", noLogin, []string{"ready harness.profile:claude", "warning harness.profile.target:claude:podman"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MJ_CONFIG_DIR", t.TempDir())
			if tc.stored != "" {
				path := core.ClaudeOauthTokenPath("claude")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tc.stored), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
			profile.Environment = core.EnvironmentFromMap(tc.environment)
			config := core.DefaultConfig()
			config.Targets = map[string]core.TargetTemplate{
				posix:   core.TargetTemplateLocalPodman{},
				windows: core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}},
			}
			config.DisabledTargets = map[string]struct{}{"localhost": {}, "docker": {}, "apple-container": {}, tc.off: {}}
			var got []string
			for _, check := range harnessProfileChecks("claude", &profile, config.SessionSites(profile.Kind), config.SessionSites(profile.Kind), tc.executor) {
				got = append(got, fmt.Sprintf("%s %s", check.Status, check.ID))
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// A launch gives the harness the target's environment with the profile's over
// it, so doctor asks about both: a target can supply what a profile needs,
// select a Claude cloud provider the profile does not, or hold AWS credentials
// of its own that Mjolnir neither forwards nor can check (#2649).
func TestDoctorReadsTheTargetEnvironmentAlongsideTheProfile(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"MINIMAX_API_KEY", "COPILOT_GITHUB_TOKEN", "DEEPSEEK_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		t.Setenv(name, "")
	}
	claude := func(environment map[string]string) core.HarnessProfile {
		profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
		profile.Environment = core.EnvironmentFromMap(environment)
		return profile
	}
	// A profile of kind, signed in when login is the harness's login file.
	signedIn := func(kind core.HarnessKind, login string) core.HarnessProfile {
		profile := core.NewHarnessProfile(kind, t.TempDir())
		if login != "" {
			if err := os.WriteFile(core.HarnessAuthenticationMarker(kind, profile.Home), []byte(login), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return profile
	}
	const copilotLogin = `{"authTokens":{"https://github.com:octocat":"gho_fixture"}}`
	// Claude Code's status on the CLI and in the macOS Keychain: either reads
	// it as a login.
	claudeStatus := func(stdout string) func() core.CommandExecutor {
		return func() core.CommandExecutor { return newFakeExecutor(respond(output(stdout))) }
	}
	// One answer only: the stored login is asked about once however many
	// sites use it.
	claudeSignedOut := func() core.CommandExecutor { return newFakeExecutor(respond(failed(""))) }
	const claudeLoggedIn = `{"loggedIn":true,"claudeAiOauth":{"accessToken":"fixture"}}`
	box := func(environment map[string]string) core.TargetTemplate {
		template := container("example.test/dev:1")
		template.Environment = core.EnvironmentFromMap(environment)
		return core.TargetTemplateLocalPodman{ContainerTemplate: template}
	}
	plain := core.TargetTemplateLocalPodman{ContainerTemplate: container("example.test/dev:1")}
	token := map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "fixture"}
	bedrock := map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}
	mantle := claude(map[string]string{"CLAUDE_CODE_USE_MANTLE": "1"})
	noProbe := func() core.CommandExecutor { return newFakeExecutor() }
	awsWorks := func() core.CommandExecutor {
		return newFakeExecutor(respond(output(`{"Account":"123456789012"}`)))
	}
	for _, tc := range []struct {
		name     string
		profile  core.HarnessProfile
		targets  map[string]core.TargetTemplate
		executor func() core.CommandExecutor
		want     []string
		detail   string
	}{
		{"workspace required even with a key", claude(map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1", "ANTHROPIC_AWS_API_KEY": "key"}), map[string]core.TargetTemplate{"box": plain}, noProbe,
			[]string{"fixable harness.profile:agent"}, "requires a workspace"},
		{"workspace required even with skip auth on target", claude(nil), map[string]core.TargetTemplate{"box": box(map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1", "CLAUDE_CODE_SKIP_ANTHROPIC_AWS_AUTH": "1"})}, noProbe,
			[]string{"fixable harness.profile:agent"}, "requires a workspace"},
		{"target supplies the workspace", claude(map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1", "ANTHROPIC_AWS_API_KEY": "key"}), map[string]core.TargetTemplate{"box": box(map[string]string{"ANTHROPIC_AWS_WORKSPACE_ID": "ws"})}, noProbe,
			[]string{"ready harness.profile:agent"}, "An API key for Claude Platform on AWS"},
		{"Mantle skips auth", claude(map[string]string{"CLAUDE_CODE_USE_MANTLE": "1", "CLAUDE_CODE_SKIP_MANTLE_AUTH": "1"}), map[string]core.TargetTemplate{"box": plain}, noProbe,
			[]string{"ready harness.profile:agent"}, "skips AWS authentication"},
		{"Claude Platform on AWS identity", claude(map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1", "ANTHROPIC_AWS_WORKSPACE_ID": "ws"}), map[string]core.TargetTemplate{"box": plain}, awsWorks,
			[]string{"ready harness.profile:agent"}, "AWS credential chain is available"},
		{"Mantle identity", mantle, map[string]core.TargetTemplate{"box": plain}, awsWorks,
			[]string{"ready harness.profile:agent"}, "AWS credential chain is available"},
		{"a target selects Bedrock", claude(token), map[string]core.TargetTemplate{"box": box(bedrock)}, alwaysFailingExecutor,
			[]string{"warning harness.profile:agent"}, "environment of target box selects Amazon Bedrock"},
		{"a target selects Bedrock with an API key", claude(token),
			map[string]core.TargetTemplate{"box": box(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_BEARER_TOKEN_BEDROCK": "key"})}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent"}, "an API key for it is available"},
		{"a target selects Bedrock over the profile's Vertex", claude(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1"}),
			map[string]core.TargetTemplate{"box": box(bedrock)}, awsWorks,
			[]string{"warning harness.profile:agent"}, "selects Amazon Bedrock"},
		{"another target does not", claude(token), map[string]core.TargetTemplate{"box": box(bedrock), "plain": plain}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:box"}, "environment of target box selects Amazon Bedrock"},
		{"a target selects Bedrock where another needs a login", claude(nil), map[string]core.TargetTemplate{"box": box(bedrock), "plain": plain}, alwaysFailingExecutor,
			[]string{"fixable harness.profile:agent", "warning harness.profile.target:agent:box"}, "environment of target box selects Amazon Bedrock"},
		{"a target supplies the key", core.NewHarnessProfile(core.HarnessKindMcode, t.TempDir()),
			map[string]core.TargetTemplate{"box": box(map[string]string{"MINIMAX_API_KEY": "key"})}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent"}, "authentication is available"},
		{"another target does not supply it", core.NewHarnessProfile(core.HarnessKindMcode, t.TempDir()),
			map[string]core.TargetTemplate{"box": box(map[string]string{"MINIMAX_API_KEY": "key"}), "plain": plain}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:plain"}, "Sessions on plain cannot use this profile"},
		{"a target that spells the key differently", core.NewHarnessProfile(core.HarnessKindMcode, t.TempDir()),
			map[string]core.TargetTemplate{"box": box(map[string]string{"MINIMAX_API_KEY": "key"}), "other": box(map[string]string{"Minimax_Api_Key": "key"})}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:other"}, "Sessions on other cannot use this profile"},
		// Each target's own warning has an ID of its own (#2772), even for a
		// target named like the old environment check.
		{"two targets do not supply it", core.NewHarnessProfile(core.HarnessKindMcode, t.TempDir()),
			map[string]core.TargetTemplate{"box": box(map[string]string{"MINIMAX_API_KEY": "key"}), "other": box(map[string]string{"Minimax_Api_Key": "key"}), "plain": plain}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:other", "warning harness.profile.target:agent:plain"}, "Sessions on plain cannot use this profile"},
		{"two targets select cloud providers", claude(token),
			map[string]core.TargetTemplate{"environment": box(bedrock), "plain": plain, "vertex": box(map[string]string{"CLAUDE_CODE_USE_VERTEX": "1"})}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:environment", "warning harness.profile.target:agent:vertex"}, "environment of target vertex selects"},
		// A target that supplies a credential does not vouch for targets whose
		// sessions use the stored login (#2743).
		{"a target supplies a Copilot token", signedIn(core.HarnessKindCopilot, ""),
			map[string]core.TargetTemplate{"box": box(map[string]string{"COPILOT_GITHUB_TOKEN": "token"}), "plain": plain, "plain2": plain}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:plain"}, "Sessions on plain, plain2 need the profile's stored login"},
		{"a target supplies a Copilot token beside a login", signedIn(core.HarnessKindCopilot, copilotLogin),
			map[string]core.TargetTemplate{"box": box(map[string]string{"COPILOT_GITHUB_TOKEN": "token"}), "plain": plain}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent"}, "authentication is available"},
		{"a target supplies a Claude token", claude(nil), map[string]core.TargetTemplate{"box": box(token), "plain": plain}, claudeSignedOut,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:plain"}, "Sessions on plain need the profile's stored login"},
		{"a target supplies an Anthropic API key", claude(nil), map[string]core.TargetTemplate{"box": box(map[string]string{"ANTHROPIC_API_KEY": "key"}), "plain": plain}, claudeSignedOut,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:plain"}, "Sessions on plain need the profile's stored login"},
		{"a target supplies an Anthropic API key beside a login", claude(nil), map[string]core.TargetTemplate{"box": box(map[string]string{"ANTHROPIC_API_KEY": "key"}), "plain": plain}, claudeStatus(claudeLoggedIn),
			[]string{"ready harness.profile:agent"}, "authentication is available"},
		{"a target selects Bedrock with an API key where another needs a login", claude(nil),
			map[string]core.TargetTemplate{"box": box(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_BEARER_TOKEN_BEDROCK": "key"}), "plain": plain}, claudeSignedOut,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:plain"}, "Sessions on plain need the profile's stored login"},
		{"sites around a token share one login check", claude(nil),
			map[string]core.TargetTemplate{"a-plain": plain, "b-token": box(token), "c-plain": box(map[string]string{"TZ": "UTC"})}, claudeSignedOut,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:a-plain", "warning harness.profile.target:agent:c-plain"}, "Sessions on c-plain need the profile's stored login"},
		{"sites after a token share one login check", claude(nil),
			map[string]core.TargetTemplate{"a-token": box(token), "b-plain": plain, "c-plain": box(map[string]string{"TZ": "UTC"})}, claudeSignedOut,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:b-plain", "warning harness.profile.target:agent:c-plain"}, "Sessions on b-plain need the profile's stored login"},
		{"a target supplies an OpenCode provider key", signedIn(core.HarnessKindOpenCode, ""),
			map[string]core.TargetTemplate{"box": box(map[string]string{"DEEPSEEK_API_KEY": "key"}), "plain": plain}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:plain"}, "Sessions on plain need the profile's stored login"},
		{"no runtime takes sessions", core.NewHarnessProfile(core.HarnessKindMcode, t.TempDir()), nil, alwaysFailingExecutor,
			[]string{"fixable harness.profile:agent"}, "MINIMAX_API_KEY"},
		{"a target supplies a bearer key for a Bedrock profile", claude(bedrock),
			map[string]core.TargetTemplate{"box": box(map[string]string{"AWS_ACCESS_KEY_ID": "id", "AWS_BEARER_TOKEN_BEDROCK": "key"})}, alwaysFailingExecutor,
			[]string{"ready harness.profile:agent"}, "An API key for Amazon Bedrock is available"},
		{"sites share one successful AWS probe", claude(bedrock),
			map[string]core.TargetTemplate{"a-plain": plain, "b-plain": box(map[string]string{"TZ": "UTC"})}, awsWorks,
			[]string{"ready harness.profile:agent"}, "AWS credential chain is available"},
		{"sites around a Bedrock API key share one failed AWS probe", claude(bedrock),
			map[string]core.TargetTemplate{"a-plain": plain, "b-key": box(map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "key"}), "c-plain": box(map[string]string{"TZ": "UTC"})},
			func() core.CommandExecutor { return newFakeExecutor(respond(core.CommandOutput{Status: 1})) },
			[]string{"ready harness.profile:agent", "warning harness.profile.target:agent:a-plain", "warning harness.profile.target:agent:c-plain"}, "AWS credential chain could not be verified"},
		{"a target holds its own AWS credentials", claude(bedrock),
			map[string]core.TargetTemplate{"box": box(map[string]string{"AWS_ACCESS_KEY_ID": "id"})}, awsWorks,
			[]string{"warning harness.profile:agent"}, "sets AWS variables, so Mjolnir forwards no AWS credentials there"},
		{"a target without them", claude(bedrock), map[string]core.TargetTemplate{"box": plain}, awsWorks,
			[]string{"ready harness.profile:agent"}, "AWS credential chain is available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := core.DefaultConfig()
			config.Profiles = map[string]core.HarnessProfile{"agent": tc.profile}
			config.DisabledTargets = map[string]struct{}{"localhost": {}, "docker": {}, "apple-container": {}}
			config.Targets = tc.targets
			var got, details []string
			ids := map[string]bool{}
			for _, check := range harnessProfileChecks("agent", &tc.profile, config.SessionSites(tc.profile.Kind), config.SessionSites(tc.profile.Kind), tc.executor()) {
				if ids[check.ID] {
					t.Errorf("check ID %s repeats", check.ID)
				}
				ids[check.ID] = true
				got = append(got, fmt.Sprintf("%s %s", check.Status, check.ID))
				details = append(details, check.Detail)
				// A refusal names both tables a launch reads, never one alone.
				if strings.Contains(check.Detail, "cannot use this profile") && (check.Remediation == nil || !strings.Contains(*check.Remediation, "in the profile's `environment` and, for a container target, in the target's")) {
					t.Fatalf("refusal remediation %v", check.Remediation)
				}
			}
			if !slices.Equal(got, tc.want) || !strings.Contains(strings.Join(details, "\n"), tc.detail) {
				t.Fatalf("got %q with details %q, want %q containing %q", got, details, tc.want, tc.detail)
			}
		})
	}
}

// A profile is judged by the runtimes a session can use, and a standard
// container runtime whose engine is not installed is not one (#2532).
func TestDoctorJudgesAProfileOnlyByRuntimesThatCanBeUsed(t *testing.T) {
	t.Setenv("MINIMAX_API_KEY", "")
	directory := t.TempDir()
	config := core.DefaultConfig()
	config.Targets = map[string]core.TargetTemplate{
		"winbox": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `C:\work`},
	}
	config.DisabledTargets = map[string]struct{}{"localhost": {}}
	config = config.WithLocalTargets()
	for id, environment := range map[string]map[string]string{
		"windows-reads": {"MiniMax_Api_Key": "key"},
		"posix-reads":   {"MINIMAX_API_KEY": "key", "minimax_api_key": " "},
	} {
		profile := core.NewHarnessProfile(core.HarnessKindMcode, t.TempDir())
		profile.Environment = core.EnvironmentFromMap(environment)
		config.Profiles[id] = profile
	}
	path := filepath.Join(directory, "config.toml")
	if err := config.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, check := range RunWithConfigPath(path, alwaysFailingExecutor(), targets.ApplePlatform{Kind: targets.ApplePlatformLinux}, DoctorOptions{}) {
		if strings.HasPrefix(check.ID, "harness.profile:windows-reads") || strings.HasPrefix(check.ID, "harness.profile:posix-reads") {
			got = append(got, fmt.Sprintf("%s %s", check.Status, check.ID))
		}
	}
	if want := []string{"fixable harness.profile:posix-reads", "ready harness.profile:windows-reads"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestDoctorAWSProfileMFAOffersActionableGuidance(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	profile.Environment = core.EnvironmentFromMap(map[string]string{
		"CLAUDE_CODE_USE_BEDROCK": "1",
		"AWS_PROFILE":             "work",
	})
	profile.AWS = &core.AwsRoleConfig{RoleARN: "arn:aws:iam::123456789012:role/mj-bedrock"}
	fixture := func() *fakeExecutor {
		return newFakeExecutor(respondErr(fmt.Errorf("helper: %w", targets.ErrAWSProfileMFA)))
	}
	checks := []DoctorCheck{awsHarnessAuthenticationCheck("bedrock", &profile, core.ProfileOnlySite(core.ThisMachineOS()), core.BedrockAWS(), fixture(), make(map[core.SshHostOs]error))}
	checks = append(checks, awsScopeCheck("bedrock", &profile, map[string]core.TargetTemplate{
		"podman": core.TargetTemplateLocalPodman{ContainerTemplate: container("ghcr.io/example/dev:1")},
	}, fixture())...)
	if len(checks) != 2 {
		t.Fatalf("checks: %+v", checks)
	}
	for _, check := range checks {
		if check.Status != CheckStatusFixable || check.Detail != "The AWS credential chain could not be verified." ||
			check.Remediation == nil || *check.Remediation != targets.ErrAWSProfileMFA.Error() {
			t.Errorf("MFA check: %+v", check)
		}
	}
}

func TestDoctorReportsSkillNameCollisionWithStagedWinner(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	profile := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "alternate"))
	cfg := core.DefaultConfig()
	cfg.Profiles = map[string]core.HarnessProfile{"work": profile}
	winner := filepath.Join(profile.Home, "skills", "Review")
	other := filepath.Join(profile.Home, "skills", "review")
	for _, path := range []string{winner, filepath.Join(root, ".codex", "skills", "review")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	checks := func() []DoctorCheck {
		var found []DoctorCheck
		for _, check := range harnessChecks(f2StatusOf(cfg), &cfg, alwaysFailingExecutor()) {
			if check.ID == "harness.skills:work" {
				found = append(found, check)
			}
		}
		return found
	}
	if got := checks(); len(got) != 0 {
		t.Fatalf("ordinary profile override reported as a collision: %v", got)
	}
	if err := os.Mkdir(other, 0o700); err != nil {
		if os.IsExist(err) {
			// A case-insensitive filesystem can only store one spelling.
			if got := checks(); len(got) != 0 {
				t.Fatalf("one directory produced a collision: %v", got)
			}
			return
		}
		t.Fatal(err)
	}
	got := checks()
	if len(got) != 1 || got[0].Status != CheckStatusWarning || !strings.Contains(got[0].Detail, winner+" takes precedence over "+other) {
		t.Fatalf("missing skill collision warning: %+v", got)
	}
	// The same collision in a shadowed default should be visible too.
	shadowed := filepath.Join(root, ".codex", "skills", "Review")
	if err := os.Mkdir(shadowed, 0o700); err != nil {
		t.Fatal(err)
	}
	got = checks()
	if len(got) != 1 || !strings.Contains(got[0].Detail, shadowed+" takes precedence over "+filepath.Join(root, ".codex", "skills", "review")) {
		t.Fatalf("missing shadowed collision warning: %+v", got)
	}
}

func TestDoctorReportsAlternateSpellingsOfReservedSkills(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	profile := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "alternate"))
	builtin := filepath.Join(root, ".codex", "skills", ".system")
	variant := filepath.Join(profile.Home, "skills", ".System")
	for _, path := range []string{builtin, variant} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	got := profileSkillChecks("work", profile)
	if len(got) != 1 || !strings.Contains(got[0].Detail, variant) || strings.Contains(got[0].Detail, builtin) {
		t.Fatalf("expected only a reserved name warning for %s: %+v", variant, got)
	}
}

// A sign-in runs on this machine and every session receives it, so Settings'
// status and Sign in, `mj login` and doctor's advice ask the same question of
// the same runtimes, those the saved configuration would give a session: does
// one of them use the harness's own login? Each reads the profile's variables
// by its own system's rules, whatever system this machine runs (#2647).
func TestSettingsMjLoginAndDoctorAgreeWhetherASignInHelps(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	// No container engine answers, so doctor checks only the runtimes the
	// configuration names; the sign-in question does not depend on that.
	t.Setenv("PATH", t.TempDir())
	windowsTarget := core.TargetTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}})
	posixTarget := core.TargetTemplate(core.TargetTemplateLocalBare{})
	if core.ThisMachineOS().IsWindows() {
		windowsTarget, posixTarget = core.TargetTemplateLocalBare{}, core.TargetTemplateLocalPodman{}
	}
	// A container runtime whose own environment selects Bedrock: a
	// configured runtime, so doctor keeps it when its engine check fails.
	bedrockBox := core.TargetTemplate(core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{
		Image: core.DefaultSessionImage, Environment: core.EnvironmentFromMap(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}),
	}})
	const windows, posix, box = "windows", "posix", "box"
	copilotWindowsOnly := map[string]string{"Copilot_GitHub_Token": "token"}
	bedrockWindowsOnly := map[string]string{"claude_code_use_bedrock": "1"}
	// Windows reads the greatest of the spellings it treats as one name.
	bedrockPosixOnly := map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "claude_code_use_bedrock": "0"}
	for _, tc := range []struct {
		name        string
		kind        core.HarnessKind
		environment map[string]string
		targets     []string
		// standard leaves the standard container runtimes turned on.
		standard bool
		helps    bool
		// doctorAdvises: doctor finds no login and recommends `mj login`.
		doctorAdvises bool
	}{
		{"a token only the Windows target reads", core.HarnessKindCopilot, copilotWindowsOnly, []string{windows}, false, false, false},
		{"a token the Windows target reads beside a POSIX one", core.HarnessKindCopilot, copilotWindowsOnly, []string{windows, posix}, false, true, false},
		{"a token only Windows reads on a POSIX target", core.HarnessKindCopilot, copilotWindowsOnly, []string{posix}, false, true, true},
		{"a token the Windows target reads beside the standard containers", core.HarnessKindCopilot, copilotWindowsOnly, []string{windows}, true, true, false},
		{"Bedrock only the Windows target reads", core.HarnessKindClaude, bedrockWindowsOnly, []string{windows}, false, false, false},
		{"Bedrock only Windows reads on a POSIX target", core.HarnessKindClaude, bedrockWindowsOnly, []string{posix}, false, true, true},
		// Both runtimes fail. SessionSites puts this machine's system first,
		// and doctor's main check reports the first failure: the missing
		// login where that system needs it, else the AWS chain. The mirrored
		// rows check both orders on every host.
		{"Bedrock the Windows target reads beside a POSIX one", core.HarnessKindClaude, bedrockWindowsOnly, []string{windows, posix}, false, true, !core.ThisMachineOS().IsWindows()},
		{"Bedrock the POSIX target reads beside a Windows one", core.HarnessKindClaude, bedrockPosixOnly, []string{windows, posix}, false, true, core.ThisMachineOS().IsWindows()},
		{"Bedrock only POSIX reads on a Windows target", core.HarnessKindClaude, bedrockPosixOnly, []string{windows}, false, true, true},
		{"Bedrock only the POSIX target reads", core.HarnessKindClaude, bedrockPosixOnly, []string{posix}, false, false, false},
		// Every runtime fails its check: the standard containers' engine is
		// stopped, and localhost is off (#2796).
		{"Bedrock only POSIX reads on the standard containers", core.HarnessKindClaude, bedrockPosixOnly, nil, true, false, false},
		{"a container runtime selects Bedrock", core.HarnessKindClaude, nil, []string{box}, false, false, false},
		{"Bedrock with no runtime at all", core.HarnessKindClaude, map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}, nil, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := core.NewHarnessProfile(tc.kind, t.TempDir())
			profile.Environment = core.EnvironmentFromMap(tc.environment)
			saved := core.DefaultConfig()
			saved.Profiles = map[string]core.HarnessProfile{"agent": profile}
			saved.Targets = map[string]core.TargetTemplate{}
			for _, id := range tc.targets {
				saved.Targets[id] = map[string]core.TargetTemplate{windows: windowsTarget, posix: posixTarget, box: bedrockBox}[id]
			}
			saved.DisabledTargets = map[string]struct{}{"localhost": {}}
			if !tc.standard {
				for _, id := range []string{"podman", "docker", "apple-container"} {
					saved.DisabledTargets[id] = struct{}{}
				}
			}
			// What core.ConfigLoad gives Settings and `mj login`.
			loaded := saved.WithLocalTargets()
			sites := loaded.SessionSites(tc.kind)

			status := accounts.ProfileLoginStatuses(&loaded, &atomic.Bool{})["agent"]
			if _, notRequired := status.(core.LoginStatusNotRequired); notRequired == tc.helps {
				t.Errorf("Settings status %#v", status)
			}
			if obvious := client.ObviousNoInteractiveLogin(&profile, sites); obvious && tc.helps {
				t.Errorf("Settings refuses Sign in")
			}
			if _, _, err := core.LoginCommand(&profile, sites); (err == nil) != tc.helps {
				t.Errorf("mj login: %v", err)
			}
			offered := offeredTargets(&saved, nil)
			var main *DoctorCheck
			for _, check := range harnessChecks(configStatus{Value: &saved}, &offered, alwaysFailingExecutor()) {
				if check.ID == "harness.profile:agent" {
					main = &check
				}
			}
			if main == nil {
				t.Fatal("doctor did not check the profile")
			}
			advises := main.Status == CheckStatusFixable && main.Remediation != nil && strings.Contains(*main.Remediation, "mj login --profile agent")
			if advises != tc.doctorAdvises {
				t.Errorf("doctor %s: %s; %v", main.Status, main.Detail, main.Remediation)
			}
			// Doctor finds a login missing only where a sign-in would help.
			if strings.Contains(main.Detail, "No usable authentication") && !tc.helps {
				t.Errorf("doctor reports a missing login that mj login refuses: %s; %v", main.Detail, main.Remediation)
			}
		})
	}
}

// With no runtime able to take a session, doctor judges the profile where
// sessions start once one can, as `mj login` does, not on this machine with
// no runtime environment (#2796). The runtime it cannot use runs another
// system than this machine, so the two places read the profile differently.
func TestDoctorJudgesAProfileWhereSessionsStartWhenNoRuntimeIsUsable(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	target := core.TargetTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}})
	// Only Windows reads this spelling as Bedrock.
	environment := map[string]string{"claude_code_use_bedrock": "1"}
	if core.ThisMachineOS().IsWindows() {
		target = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "posixbox.test", Os: core.SshHostOsPosix}}
		// Only POSIX reads this one as Bedrock: Windows reads the greatest
		// of the spellings it treats as one name.
		environment = map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "claude_code_use_bedrock": "0"}
	}
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	profile.Environment = core.EnvironmentFromMap(environment)
	saved := core.DefaultConfig()
	saved.Profiles = map[string]core.HarnessProfile{"agent": profile}
	saved.Targets = map[string]core.TargetTemplate{"box": target}
	saved.DisabledTargets = map[string]struct{}{"localhost": {}, "podman": {}, "docker": {}, "apple-container": {}}
	// The runtime failed its check, so none is offered.
	offered := saved.WithLocalTargets()
	delete(offered.Targets, "box")
	if _, _, err := core.LoginCommand(&profile, saved.WithLocalTargets().SessionSites(profile.Kind)); err == nil {
		t.Fatal("mj login would sign in; the profile should authenticate with the AWS credential chain on box")
	}
	checked := false
	for _, check := range harnessChecks(configStatus{Value: &saved}, &offered, alwaysFailingExecutor()) {
		if check.ID != "harness.profile:agent" {
			continue
		}
		checked = true
		if !strings.Contains(check.Detail, "AWS credential chain") {
			t.Fatalf("doctor %s: %s; %v", check.Status, check.Detail, check.Remediation)
		}
	}
	if !checked {
		t.Fatal("doctor did not check the profile")
	}
}

// A credential added to a profile or a target after `mj login --setup-token`
// keeps that target's sessions off the stored token; doctor names those
// sites, and every variable there that must go for sessions to use the
// stored token, not only the one that wins now (#2866). A stored token a
// launch cannot read or accept is named with the reason instead (#2885).
func TestGoldenDoctorNamesWhereAConfiguredCredentialKeepsSessionsOffTheStoredSetupToken(t *testing.T) {
	box := func(environment map[string]string) core.TargetTemplate {
		template := container("example.test/dev:1")
		template.Environment = core.EnvironmentFromMap(environment)
		return core.TargetTemplateLocalPodman{ContainerTemplate: template}
	}
	plain := box(nil)
	windows := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}}
	key := map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api03-configured"}
	var rendered bytes.Buffer
	for _, tc := range []struct {
		name     string
		profile  map[string]string
		disabled bool
		stored   string
		// directory puts a directory where the stored token belongs.
		directory bool
		targets   map[string]core.TargetTemplate
		off       []string
	}{
		{name: "no stored token", profile: key, targets: map[string]core.TargetTemplate{"plain": plain}},
		{name: "an unreadable stored token", profile: key, stored: "not a token", targets: map[string]core.TargetTemplate{"plain": plain}},
		{name: "a directory where the stored token belongs", directory: true, targets: map[string]core.TargetTemplate{"plain": plain}},
		{name: "nothing goes ahead", stored: "sk-ant-oat01-stored", targets: map[string]core.TargetTemplate{"plain": plain}},
		{name: "a disabled profile", profile: key, disabled: true, stored: "sk-ant-oat01-stored", targets: map[string]core.TargetTemplate{"plain": plain}},
		{name: "one target has a key", stored: "sk-ant-oat01-stored", targets: map[string]core.TargetTemplate{"keyed": box(key), "plain": plain}},
		{name: "a disabled target has a key", stored: "sk-ant-oat01-stored", targets: map[string]core.TargetTemplate{"keyed": box(key), "plain": plain}, off: []string{"keyed"}},
		{name: "a key and Bedrock on different targets", stored: "sk-ant-oat01-stored", targets: map[string]core.TargetTemplate{
			"keyed": box(key), "bedrock": box(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}), "plain": plain,
		}},
		// Gateway mode sends ANTHROPIC_AUTH_TOKEN alone, but removing it turns
		// gateway mode off and leaves the key ahead of the stored token.
		{name: "a gateway beside a key", profile: map[string]string{"CLAUDE_CODE_USE_GATEWAY": "1", "ANTHROPIC_BASE_URL": "https://gateway.example", "ANTHROPIC_API_KEY": "sk-ant-api03-configured"}, stored: "sk-ant-oat01-stored",
			targets: map[string]core.TargetTemplate{"gateway": box(map[string]string{"ANTHROPIC_AUTH_TOKEN": "sk-ant-oat01-target"})}},
		// Removing the provider switch alone leaves the key ahead of the
		// stored token, and removing one of two switches leaves the other.
		{name: "Bedrock beside a key", profile: map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "ANTHROPIC_API_KEY": "sk-ant-api03-configured"}, stored: "sk-ant-oat01-stored",
			targets: map[string]core.TargetTemplate{"plain": plain}},
		{name: "two cloud providers", stored: "sk-ant-oat01-stored",
			targets: map[string]core.TargetTemplate{"clouds": box(map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "CLAUDE_CODE_USE_VERTEX": "1"}), "plain": plain}},
		{name: "several tokens", profile: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-configured"}, stored: "sk-ant-oat01-stored",
			targets: map[string]core.TargetTemplate{"keyed": box(map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api03-target", "ANTHROPIC_AUTH_TOKEN": "sk-ant-oat01-target"})}},
		// Sites with different environments name one profile credential once.
		{name: "a profile key at every site", profile: key, stored: "sk-ant-oat01-stored", targets: map[string]core.TargetTemplate{"b-plain": plain, "a-zoned": box(map[string]string{"TZ": "UTC"})}},
		// Names ignore case on Windows only.
		{name: "a key only Windows reads", profile: map[string]string{"anthropic_api_key": "sk-ant-api03-configured"}, stored: "sk-ant-oat01-stored",
			targets: map[string]core.TargetTemplate{"linux": plain, "winbox": windows}},
		{name: "a profile key and no runtime", profile: key, stored: "sk-ant-oat01-stored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MJ_CONFIG_DIR", t.TempDir())
			path := core.ClaudeOauthTokenPath("claude")
			if tc.directory {
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.stored != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tc.stored), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
			profile.Environment = core.EnvironmentFromMap(tc.profile)
			profile.Enabled = !tc.disabled
			config := core.DefaultConfig()
			config.Profiles = map[string]core.HarnessProfile{"claude": profile}
			config.Targets = tc.targets
			config.DisabledTargets = map[string]struct{}{"localhost": {}, "podman": {}, "docker": {}, "apple-container": {}}
			for _, id := range tc.off {
				config.DisabledTargets[id] = struct{}{}
			}
			var found []DoctorCheck
			ids := map[string]bool{}
			for _, check := range harnessChecks(configStatus{Value: &config}, &config, alwaysFailingExecutor()) {
				if ids[check.ID] {
					t.Errorf("check ID %s repeats", check.ID)
				}
				ids[check.ID] = true
				if strings.HasPrefix(check.ID, "harness.setup-token:claude") {
					found = append(found, check)
				}
			}
			_, _ = fmt.Fprintf(&rendered, "## %s\n", tc.name)
			var out bytes.Buffer
			if err := RenderHuman(found, &out); err != nil {
				t.Fatal(err)
			}
			rendered.WriteString(strings.ReplaceAll(out.String(), core.ClaudeOauthTokenPath("claude"), "<stored token>"))
		})
	}
	core.AssertGolden(t, "testdata", "doctor-setup-token-outranked", rendered.String())
}
