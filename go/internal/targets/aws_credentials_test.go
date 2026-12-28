// Port of the tests in mj-targets/src/aws_credentials.rs.

package targets

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// awsCredentialsExecutor runs every command through execute.
type awsCredentialsExecutor struct {
	core.CommandExecutorDefaults
	executeInput func(*core.CommandSpec, io.Reader) (core.CommandOutput, error)
	execute      func(command *core.CommandSpec) (core.CommandOutput, error)
}

func (e awsCredentialsExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

func (e awsCredentialsExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e awsCredentialsExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e awsCredentialsExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e awsCredentialsExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e awsCredentialsExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e awsCredentialsExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if e.executeInput != nil {
		return e.executeInput(command, input)
	}
	return e.Execute(command)
}

func (e awsCredentialsExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.execute(command)
}

// isolatedAws runs the helper in a separate process with only the requested environment.
var isolatedAws = awsCredentialsExecutor{executeInput: func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	isolated := *command
	isolated.Args = []string{"-test.run=^TestAWSHelperProcess$"}
	isolated.ClearEnv = true
	isolated.Env = maps.Clone(command.Env)
	isolated.Env["PATH"] = os.Getenv("PATH")
	isolated.Env["MJ_AWS_HELPER_TEST"] = "1"
	return core.ProcessExecutor{}.ExecuteWithStdin(&isolated, input)
}}

func TestAWSHelperProcess(t *testing.T) {
	if os.Getenv("MJ_AWS_HELPER_TEST") == "1" {
		os.Exit(RunAWSHelper(os.Stdin, os.Stdout, os.Stderr))
	}
}

func awsTestRole() *core.AwsRoleConfig {
	return &core.AwsRoleConfig{RoleARN: "arn:aws:iam::123456789012:role/mj-bedrock"}
}

func awsTestContainer() *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalPodman, ContainerID: strings.Repeat("c", 64)}
}

func TestAnUnreadableLegacyCodexConfigurationFailsLaunchButKeepsWithdrawal(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, "config.toml")
	profile := core.NewHarnessProfile(core.HarnessKindCodex, home)
	profile.AWS = awsTestRole()
	container := awsTestContainer()
	none := map[string]string{}

	if err := os.WriteFile(config, []byte("model_provider = [unterminated"), 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := Source(&profile, container, none); err == nil {
		t.Fatal("launch resolved an unreadable configuration")
	}
	synced, err := SyncSource(&profile, container, none, core.WorkerAWS{})
	if err != nil {
		t.Fatal(err)
	}
	if synced == nil {
		t.Fatal("still managed")
	}
	if synced.Role == nil || synced.Mints {
		t.Fatalf("synced source = %v, mints %v", synced, synced.Mints)
	}

	if err := os.WriteFile(config, []byte("model_provider = \"amazon-bedrock-runtime\"\n[model_providers.amazon-bedrock-runtime.aws]\nprofile = \"team\"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	repaired, err := SyncSource(&profile, container, none, core.WorkerAWS{})
	if err != nil {
		t.Fatal(err)
	}
	if repaired == nil {
		t.Fatal("the repaired configuration is not managed")
	}
	if got := repaired.Environment["AWS_PROFILE"]; got != "team" {
		t.Fatalf("repaired sync AWS_PROFILE = %q", got)
	}
	selected, err := SelectedSource(&profile, core.SshHostOsPosix)
	if err != nil {
		t.Fatal(err)
	}
	if got := selected.Environment["AWS_PROFILE"]; got != "team" {
		t.Fatalf("selected AWS_PROFILE = %q", got)
	}

	for _, withRole := range []bool{true, false} {
		if !withRole {
			profile.AWS = nil
		}
		profile.Environment.Insert("AWS_PROFILE", "edited-env")
		for _, contents := range []string{
			"model_provider = \"amazon-bedrock-runtime\"\n[model_providers.amazon-bedrock-runtime.aws]\nprofile = \"edited-file\"",
			"model_provider = [unterminated",
		} {
			if err := os.WriteFile(config, []byte(contents), 0o666); err != nil {
				t.Fatal(err)
			}
			pinned := "original"
			launch, err := SourceForStagedProfile(&profile, container, none, &pinned)
			if err != nil {
				t.Fatal(err)
			}
			if launch == nil {
				t.Fatalf("no launch source (role %v, %q)", withRole, contents)
			}
			sync, err := SyncSource(&profile, container, none, core.WorkerAWS{StagedAwsProfile: &pinned})
			if err != nil {
				t.Fatal(err)
			}
			if sync == nil {
				t.Fatalf("no sync source (role %v, %q)", withRole, contents)
			}
			if !launch.Equal(sync) {
				t.Fatalf("launch %v differs from sync %v", launch, sync)
			}
			if got := launch.Environment["AWS_PROFILE"]; got != "original" {
				t.Fatalf("pinned AWS_PROFILE = %q", got)
			}
			if (launch.Role != nil) != withRole {
				t.Fatalf("launch role %v, want role %v", launch.Role, withRole)
			}
			if !launch.Mints {
				t.Fatal("a pinned source mints")
			}
		}
	}

	profile.AWS = synced.Role
	// A raw local session has no credentials of Mjolnir's to manage.
	raw := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: "/home/me/.local/share/hel/workers/s"}
	if source, err := SyncSource(&profile, raw, none, core.WorkerAWS{}); err != nil || source != nil {
		t.Fatalf("raw local sync source = %v, %v", source, err)
	}
	// Without a role it is the unscoped path, as before role scoping.
	profile.AWS = nil
	if err := os.WriteFile(config, []byte("model_provider = [unterminated"), 0o666); err != nil {
		t.Fatal(err)
	}
	if source, err := SyncSource(&profile, container, none, core.WorkerAWS{}); err != nil || source != nil {
		t.Fatalf("unscoped sync source = %v, %v", source, err)
	}
}

// A role configured for a profile that no longer authenticates with the AWS
// credential chain still manages its sessions, so the sync withdraws the
// credentials they hold; it only does not mint.
func TestARoleOnAProfileThatIsNotAWSManagesItsSessionsWithoutMinting(t *testing.T) {
	home := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
	profile.AWS = awsTestRole()
	container := awsTestContainer()
	none := map[string]string{}

	source, err := SyncSource(&profile, container, none, core.WorkerAWS{})
	if err != nil {
		t.Fatal(err)
	}
	if source == nil {
		t.Fatal("a configured role manages the profile's sessions")
	}
	if source.Mints {
		t.Fatal("nothing is minted for a profile not on Bedrock")
	}
	// Bedrock again: minted.
	profile.Environment.Insert("CLAUDE_CODE_USE_BEDROCK", "1")
	source, err = SyncSource(&profile, container, none, core.WorkerAWS{})
	if err != nil {
		t.Fatal(err)
	}
	if source == nil || !source.Mints {
		t.Fatal("a Bedrock profile's role mints")
	}
}

// Hard-won: #1385: copying profile selection left isolated Bedrock workers without credentials.
// Hard-won: #1390: background installation omitted the native process-provider configuration.
func TestAWSResolvesStagedCredentialsAndTheirRenewal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the staged AWS configuration is for a Unix worker: its credential_process is `cat` or `sh -c`, which cmd.exe cannot run")
	}
	root := t.TempDir()
	home := filepath.Join(root, "profile ' λ")
	if err := os.Mkdir(home, 0o777); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(root, "empty")
	if err := os.WriteFile(empty, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	sourceFile := filepath.Join(root, "selected.json")
	config := filepath.Join(root, "config")
	if err := os.WriteFile(config, []byte(fmt.Sprintf("[profile selected]\ncredential_process = cat %s\n", core.PosixQuote(sourceFile))), 0o666); err != nil {
		t.Fatal(err)
	}
	source := core.AwsCredentialSource{
		Environment: map[string]string{
			"AWS_PROFILE":                 "selected",
			"AWS_CONFIG_FILE":             config,
			"AWS_SHARED_CREDENTIALS_FILE": empty,
			"AWS_EC2_METADATA_DISABLED":   "true",
		},
		Mints: true,
	}
	for _, generation := range []string{"original", "renewed"} {
		fixture, err := json.Marshal(map[string]any{
			"Version": 1, "AccessKeyId": "key-" + generation,
			"SecretAccessKey": "secret-" + generation,
			"SessionToken":    "token-" + generation,
			"Expiration":      "2099-01-01T00:00:00Z",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sourceFile, fixture, 0o666); err != nil {
			t.Fatal(err)
		}
		exported, err := Export(&source, isolatedAws)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := exported.Install(home, home); err != nil {
			t.Fatal(err)
		}
		workerSource := cloneAwsCredentialSource(&source)
		workerSource.Environment["AWS_CONFIG_FILE"] = filepath.Join(home, "aws-config")
		awsAssertSameExport(t, &workerSource, exported)
		// SSH starts relative profile homes beneath HOME, while the
		// credential process may run from an unrelated working directory.
		configuration, err := exported.Configuration("profile ' λ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "aws-config"), configuration, 0o666); err != nil {
			t.Fatal(err)
		}
		workerSource.Environment["HOME"] = root
		awsAssertSameExport(t, &workerSource, exported)
	}
	// Missing credentials fail with an authentication explanation before
	// starting a harness, without falling through to instance metadata.
	source.Environment["AWS_PROFILE"] = "missing"
	_, err := Export(&source, isolatedAws)
	if err == nil {
		t.Fatal("a missing profile exported credentials")
	}
	if !strings.Contains(err.Error(), "Could not resolve AWS credentials") {
		t.Fatal(err)
	}
	if strings.Contains(err.Error(), "secret-renewed") {
		t.Fatal(err)
	}
}

func awsAssertSameExport(t *testing.T, source *core.AwsCredentialSource, expected core.AwsCredentials) {
	t.Helper()
	worker, err := Export(source, isolatedAws)
	if err != nil {
		t.Fatal(err)
	}
	got, err := worker.Encode()
	if err != nil {
		t.Fatal(err)
	}
	want, err := expected.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the worker resolved different credentials from the controller")
	}
}

// Hard-won: #1385: AWS helpers can return secrets in either output stream on failure.
func TestFailedAwsExportDiagnosticsNeverIncludeHelperOutput(t *testing.T) {
	failedExport := awsCredentialsExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: 1, Stdout: []byte("private-key"), Stderr: []byte("private-secret")}, nil
	}}
	source := core.AwsCredentialSource{Environment: map[string]string{}, Mints: true}
	_, err := Export(&source, failedExport)
	if err == nil {
		t.Fatal("a failed export succeeded")
	}
	if strings.Contains(err.Error(), "private-") {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	// The shared executor normally logs stderr on a disk-full failure. AWS
	// helper output must bypass that observer too.
	failedProcess := awsCredentialsExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		failing := *command
		failing.Program = "sh"
		failing.Args = []string{"-c", "echo 'No space left on device: private-secret' >&2; exit 1"}
		return core.ProcessExecutor{}.Execute(&failing)
	}}
	log := core.NewCapturedLog()
	previous := slog.Default()
	slog.SetDefault(slog.New(log))
	defer slog.SetDefault(previous)
	_, err = Export(&source, failedProcess)
	if err == nil {
		t.Fatal("a failed export succeeded")
	}
	if strings.Contains(err.Error(), "private-secret") {
		t.Fatal(err)
	}
	for _, event := range log.Events() {
		if strings.Contains(event.Text, "private-secret") {
			t.Fatalf("logged helper output: %s", event.Text)
		}
	}
}

func awsNoticeRole() *core.AwsRoleConfig { return awsTestRole() }

func awsNoticeBedrock(home string) core.HarnessProfile {
	profile := core.NewHarnessProfile(core.HarnessKindClaude, home)
	profile.Environment.Insert("CLAUDE_CODE_USE_BEDROCK", "1")
	profile.AWS = awsNoticeRole()
	return profile
}

func TestARoleThatCannotApplyIsANoticeThatNamesWhyNotARefusal(t *testing.T) {
	home := t.TempDir()
	none := map[string]string{}
	plain := core.NewHarnessProfile(core.HarnessKindClaude, home)
	if notice, ok := UnusedRoleNotice("work", &plain, SessionHostIsolated, core.SshHostOsPosix, none); ok {
		t.Fatalf("a profile without a role got a notice: %s", notice)
	}
	plain.AWS = awsNoticeRole()
	notice, ok := UnusedRoleNotice("work", &plain, SessionHostIsolated, core.SshHostOsPosix, none)
	if !ok {
		t.Fatal("a non-Bedrock profile's role got no notice")
	}
	if !strings.Contains(notice.English(), "[profiles.work.aws] has no effect") {
		t.Fatal(notice)
	}
	if !strings.Contains(notice.English(), "AWS credential chain") {
		t.Fatal(notice)
	}

	// A Bedrock profile: the reason depends on where the session runs.
	profile := awsNoticeBedrock(home)
	if notice, ok := UnusedRoleNotice("work", &profile, SessionHostIsolated, core.SshHostOsPosix, none); ok {
		t.Fatalf("an isolated Bedrock session got a notice: %s", notice)
	}
	reason := func(host SessionHost, environment map[string]string) string {
		t.Helper()
		notice, ok := UnusedRoleNotice("work", &profile, host, core.SshHostOsPosix, environment)
		if !ok {
			t.Fatal("no notice")
		}
		return notice.English()
	}
	if got := reason(SessionHostRawLocal, none); !strings.Contains(got, "raw local sessions read the host's own AWS files") {
		t.Fatal(got)
	}
	if got := reason(SessionHostEc2, none); !strings.Contains(got, "instance's own role") {
		t.Fatal(got)
	}
	ownProfile := map[string]string{"AWS_PROFILE": "team"}
	if got := reason(SessionHostIsolated, ownProfile); !strings.Contains(got, "target's environment sets its own AWS") {
		t.Fatal(got)
	}
	ownKeys := map[string]string{"AWS_ACCESS_KEY_ID": "AKIA"}
	if got := reason(SessionHostIsolated, ownKeys); !strings.Contains(got, "target's environment sets its own AWS") {
		t.Fatal(got)
	}
	// Keys in the profile's own environment take precedence too.
	withKeys := awsNoticeBedrock(home)
	withKeys.Environment.Insert("AWS_ACCESS_KEY_ID", "AKIA")
	notice, ok = UnusedRoleNotice("work", &withKeys, SessionHostIsolated, core.SshHostOsPosix, none)
	if !ok || !strings.Contains(notice.English(), "profile's environment sets its own AWS credentials") {
		t.Fatalf("notice = %q", notice)
	}
}

// cloneAwsCredentialSource is Rust's derived Clone: a source whose
// environment and role the copy owns.
func cloneAwsCredentialSource(source *core.AwsCredentialSource) core.AwsCredentialSource {
	clone := *source
	clone.Environment = maps.Clone(source.Environment)
	if clone.Environment == nil {
		clone.Environment = map[string]string{}
	}
	clone.Role = awsCloneRole(source.Role)
	return clone
}

// The session's host decides which AWS profile the table names, as it decides
// whether the session uses Bedrock. The controller's rules then make the
// helper read that name and no other: Windows reads two spellings as one
// variable and the last wins, so an Aws_Profile replaced the pinned
// AWS_PROFILE there.
func TestAwsProfileIsChosenByTheSessionsHostAndReadByTheControllersHelper(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	profile.Environment.Insert("Aws_Profile", "edited")
	profile.Environment.Insert("aws_default_profile", "fallback")
	t.Setenv("AWS_PROFILE", "ambient")
	const posix, windows = core.SshHostOsPosix, core.SshHostOsWindows
	for _, test := range []struct {
		controller, target core.SshHostOs
		selected           string
	}{
		{posix, posix, "ambient"},
		{posix, windows, "edited"},
		{windows, posix, "ambient"},
		{windows, windows, "edited"},
	} {
		source, err := selectedSource(&profile, test.target, test.controller, core.BedrockAWS())
		if err != nil {
			t.Fatal(err)
		}
		for name, got := range map[string]core.AwsCredentialSource{
			test.selected: source,
			"staged":      {Environment: awsHelperEnvironment(&profile, "staged", test.controller)},
		} {
			want := []string{"AWS_PROFILE=" + name}
			if test.controller == posix {
				want = append(want, "Aws_Profile=edited", "aws_default_profile=fallback")
			}
			helper := core.ChildEnvironmentForTarget([]string{"AWS_PROFILE=ambient"}, got.Environment, nil, test.controller)
			if !slices.Equal(helper, want) {
				t.Errorf("controller %q, session %q: helper environment = %q, want %q", test.controller, test.target, helper, want)
			}
		}
	}
}

// The harness on the session's host reads the credentials a target or profile
// names, so that host decides whether they are there.
func TestAwsCredentialsAreWithheldByTheSessionHostsNameRules(t *testing.T) {
	withheld := func(profile, target map[string]string, targetOS core.SshHostOs) string {
		harness := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
		harness.Environment = core.EnvironmentFromMap(profile)
		reason, ok := CredentialsWithheldFor(&harness, SessionHostIsolated, targetOS, target)
		if _, _, denied := awsSelection(&harness, SessionHostIsolated, targetOS, target, nil, core.WorkerAWS{StagedAwsProfile: new("pinned")}); ok && !denied {
			t.Errorf("a pinned source mints on %v although credentials are withheld: %v", targetOS, reason)
		}
		if !ok {
			return "receives"
		}
		return reason.WhyARoleCannotApply()
	}
	bedrock := map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}
	keys := map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "Aws_Access_Key_Id": "AKIA"}
	for _, test := range []struct {
		name            string
		profile, target map[string]string
		windows, posix  string
	}{
		{"profile keys", keys, nil, CredentialsWithheldProfileEnvironment.WhyARoleCannotApply(), "receives"},
		{"target profile", bedrock, map[string]string{"Aws_Profile": "team"}, CredentialsWithheldTargetEnvironment.WhyARoleCannotApply(), "receives"},
		{"target metadata", bedrock, map[string]string{"aws_ec2_metadata_disabled": "false"}, CredentialsWithheldTargetEnvironment.WhyARoleCannotApply(), "receives"},
		{"Bedrock switch", map[string]string{"Claude_Code_Use_Bedrock": "1"}, nil, "receives", CredentialsWithheldNotAWS.WhyARoleCannotApply()},
		// A target that only selects Bedrock is no request for credentials:
		// the profile decides, and the target's environment is not read for it
		// (#2649).
		{"target Bedrock switch", nil, bedrock, CredentialsWithheldNotAWS.WhyARoleCannotApply(), CredentialsWithheldNotAWS.WhyARoleCannotApply()},
	} {
		if got := withheld(test.profile, test.target, core.SshHostOsWindows); got != test.windows {
			t.Errorf("%s on Windows: %s, want %s", test.name, got, test.windows)
		}
		if got := withheld(test.profile, test.target, core.SshHostOsPosix); got != test.posix {
			t.Errorf("%s on POSIX: %s, want %s", test.name, got, test.posix)
		}
	}
}

func TestAWSForwardingAcrossStageRebuildAndRefresh(t *testing.T) {
	container := awsTestContainer()
	for _, tc := range []struct {
		name, provider  string
		profile, target map[string]string
		mint            bool
	}{
		{"dual switches", "MANTLE", map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}, nil, true},
		{"Bedrock", "BEDROCK", nil, nil, true},
		{"Mantle", "MANTLE", nil, nil, true},
		{"missing workspace", "ANTHROPIC_AWS", nil, nil, false},
		{"target workspace", "ANTHROPIC_AWS", nil, map[string]string{"ANTHROPIC_AWS_WORKSPACE_ID": "workspace"}, true},
		{"own key", "ANTHROPIC_AWS", map[string]string{"ANTHROPIC_AWS_WORKSPACE_ID": "workspace", "ANTHROPIC_AWS_API_KEY": "key"}, nil, false},
		{"target key", "ANTHROPIC_AWS", map[string]string{"ANTHROPIC_AWS_WORKSPACE_ID": "workspace"}, map[string]string{"ANTHROPIC_AWS_API_KEY": "key"}, false},
		{"target only", "", nil, map[string]string{"CLAUDE_CODE_USE_MANTLE": "1"}, false},
		{"platform skip", "ANTHROPIC_AWS", map[string]string{"ANTHROPIC_AWS_WORKSPACE_ID": "workspace", "CLAUDE_CODE_SKIP_ANTHROPIC_AWS_AUTH": "1"}, nil, false},
		{"Mantle key", "MANTLE", map[string]string{"AWS_BEARER_TOKEN_BEDROCK": "key"}, nil, false},
		{"gateway", "MANTLE", nil, map[string]string{"CLAUDE_CODE_USE_GATEWAY": "1", "ANTHROPIC_AUTH_TOKEN": "token", "ANTHROPIC_BASE_URL": "https://example.com"}, false},
		{"target provider", "MANTLE", nil, map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}, false},
		{"skip", "MANTLE", nil, map[string]string{"CLAUDE_CODE_SKIP_MANTLE_AUTH": "1"}, false},
		{"override skip", "MANTLE", map[string]string{"CLAUDE_CODE_SKIP_MANTLE_AUTH": "0"}, map[string]string{"CLAUDE_CODE_SKIP_MANTLE_AUTH": "1"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
			if tc.provider != "" {
				profile.Environment.Insert("CLAUDE_CODE_USE_"+tc.provider, "1")
			}
			for k, v := range tc.profile {
				profile.Environment.Insert(k, v)
			}
			scheme, aws := profile.AuthSchemeAt(nil, core.ProfileOnlySite(container.HostOS())).(core.AuthSchemeAws)
			for _, role := range []*core.AwsRoleConfig{nil, awsTestRole()} {
				profile.AWS = role
				for _, pin := range []*string{nil, new("pinned")} {
					launch, err := SourceForStagedProfile(&profile, container, tc.target, pin)
					if err != nil || (launch != nil) != tc.mint {
						t.Fatalf("launch = %v, %v", launch, err)
					}
					sync, err := SyncSource(&profile, container, tc.target, core.WorkerAWS{StagedAwsProfile: pin, LaunchedAwsProvider: new("")})
					managed := tc.mint || role != nil
					if err != nil || (sync != nil) != managed || sync != nil && sync.Mints != tc.mint {
						t.Fatalf("sync = %v, %v", sync, err)
					}
					if launch != nil && !launch.Equal(sync) {
						t.Fatal("launch and sync disagree")
					}
					if aws && role != nil {
						policy, ok := sync.Role.EffectiveSessionPolicy()
						if !ok || policy != scheme.DefaultPolicy || role.SessionPolicy != nil {
							t.Fatalf("wrong policy %s or changed configuration", policy)
						}
					}
				}
			}
		})
	}
}

func TestAWSProviderDefaultLeavesConfiguredPoliciesAlone(t *testing.T) {
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	profile.Environment.Insert("CLAUDE_CODE_USE_MANTLE", "1")
	for _, managed := range []bool{false, true} {
		profile.AWS = awsTestRole()
		if managed {
			profile.AWS.SessionPolicyARNs = []string{"arn:aws:iam::123456789012:policy/inference"}
		} else {
			profile.AWS.SessionPolicy = new(`{"Version":"2012-10-17","Statement":[]}`)
		}
		want := profile.AWS.SessionPolicyFingerprint()
		source, err := Source(&profile, awsTestContainer(), nil)
		if err != nil || source == nil || source.Role == nil || source.Role == profile.AWS || source.Role.SessionPolicyFingerprint() != want {
			t.Fatalf("changed user policy (managed=%t): %v, %v", managed, source, err)
		}
		synced, err := SyncSource(&profile, awsTestContainer(), nil, core.WorkerAWS{LaunchedAwsProvider: new("CLAUDE_CODE_USE_BEDROCK")})
		if err != nil || synced == nil || !source.Equal(synced) {
			t.Fatalf("sync changed user policy (managed=%t): %v, %v", managed, synced, err)
		}
	}
}

func TestAWSRefreshKeepsLaunchedDefaultUntilRelaunch(t *testing.T) {
	const bedrock, mantle = "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_MANTLE"
	container := awsTestContainer()
	profileFor := func(provider string) core.HarnessProfile {
		p := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
		p.AWS = awsTestRole()
		if provider != "" {
			p.Environment.Insert(provider, "1")
		}
		return p
	}
	for _, tc := range []struct {
		name, launched, live string
		key                  bool
	}{
		{"to Mantle", bedrock, mantle, false},
		{"to Bedrock", mantle, bedrock, false},
		{"removed", mantle, "", false},
		{"key added", mantle, bedrock, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, pin := range []*string{nil, new("pinned")} {
				initial := profileFor(tc.launched)
				launch, err := SourceForStagedProfile(&initial, container, nil, pin)
				if err != nil || launch == nil {
					t.Fatal(launch, err)
				}
				live := profileFor(tc.live)
				live.AWS.RoleARN += "-edited"
				live.Environment.Insert("AWS_PROFILE", "edited")
				if tc.key {
					live.Environment.Insert("AWS_BEARER_TOKEN_BEDROCK", "key")
				}
				mint := tc.live != "" && !tc.key
				sync, err := SyncSource(&live, container, nil, core.WorkerAWS{StagedAwsProfile: pin, LaunchedAwsProvider: &tc.launched})
				if err != nil || sync == nil || sync.Mints != mint || sync.Role.RoleARN != live.AWS.RoleARN || *sync.Role.SessionPolicy != *launch.Role.SessionPolicy {
					t.Fatalf("sync (pin %v) = %+v, %v", pin, sync, err)
				}
				if !mint {
					continue
				}
				wantProfile := "edited"
				if pin != nil {
					wantProfile = *pin
				}
				if sync.Environment["AWS_PROFILE"] != wantProfile {
					t.Fatalf("want AWS_PROFILE %q", wantProfile)
				}
				rebuilt, err := SourceForStagedProfile(&live, container, nil, pin)
				if err != nil || rebuilt == nil || *rebuilt.Role.SessionPolicy == *launch.Role.SessionPolicy {
					t.Fatalf("relaunch failed to change policy: %v, %v", rebuilt, err)
				}
			}
		})
	}
}

func TestAWSRefreshLegacyProvider(t *testing.T) {
	p := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	p.Environment.Insert("CLAUDE_CODE_USE_MANTLE", "1")
	p.AWS = awsTestRole()
	mantle, _ := core.ClaudeAWSProvider("CLAUDE_CODE_USE_MANTLE")
	for _, tc := range []struct {
		pin, provider *string
		want          string
	}{
		{new("pinned"), nil, core.DefaultBedrockSessionPolicy},
		{nil, nil, mantle.DefaultPolicy},
		{new("pinned"), new(""), mantle.DefaultPolicy},
	} {
		source, err := SyncSource(&p, awsTestContainer(), nil, core.WorkerAWS{StagedAwsProfile: tc.pin, LaunchedAwsProvider: tc.provider})
		if err != nil || source == nil || *source.Role.SessionPolicy != tc.want {
			t.Fatalf("sync = %v, %v, want %s", source, err, tc.want)
		}
	}
}
