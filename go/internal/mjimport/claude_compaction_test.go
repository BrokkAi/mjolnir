// Port of the tests in mj-import/src/claude_compaction.rs.

package mjimport

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func claudeTestProfile(root string, id string) core.HarnessProfile {
	return core.NewHarnessProfile(core.HarnessKindClaude, core.Join(root, id))
}

func claudeTestQuota(id string, remaining *uint8, failure *string, api bool) wiretypes.ProfileQuota {
	report := wiretypes.ProfileQuota{
		ProfileID: id,
		Harness:   core.HarnessKindClaude,
		Windows:   []wiretypes.QuotaWindow{},
		Error:     failure,
	}
	if remaining != nil {
		report.Windows = []wiretypes.QuotaWindow{{Label: "Week", RemainingPercent: remaining}}
	}
	if api {
		label := wiretypes.APILabel
		report.Extra = &label
	}
	return report
}

func TestProfilesRankByCachedQuotaAndExhaustedOnesAreDropped(t *testing.T) {
	root := "/profiles"
	var profiles []UtilityProfile
	add := func(id string, profile core.HarnessProfile) {
		profiles = append(profiles, UtilityProfile{ID: id, Profile: &profile})
	}
	for _, id := range []string{"api", "exhausted", "healthy-low", "healthy-high", "reserve"} {
		add(id, claudeTestProfile(root, id))
	}
	add("unknown-b", claudeTestProfile(root, "unknown-b"))
	add("unknown-a", claudeTestProfile(root, "unknown-a"))
	otherHarness := claudeTestProfile(root, "codex")
	otherHarness.Kind = core.HarnessKindCodex
	add("codex", otherHarness)
	percent := func(value uint8) *uint8 { return &value }
	probeFailed := "probe failed"
	quotas := map[string]wiretypes.ProfileQuota{
		"api":          claudeTestQuota("api", nil, nil, true),
		"exhausted":    claudeTestQuota("exhausted", percent(0), nil, false),
		"healthy-low":  claudeTestQuota("healthy-low", percent(40), nil, false),
		"healthy-high": claudeTestQuota("healthy-high", percent(90), nil, false),
		"reserve":      claudeTestQuota("reserve", percent(5), nil, false),
		"unknown-a":    claudeTestQuota("unknown-a", nil, &probeFailed, false),
	}

	ranked := claudeRankProfiles(profiles, quotas)

	// A profile with no fresh report ("unknown-b") is as unknown as one
	// whose probe failed; ties fall to the profile ID.
	var ids []string
	for _, entry := range ranked {
		ids = append(ids, entry.profileID)
	}
	want := []string{"healthy-high", "healthy-low", "reserve", "unknown-a", "unknown-b", "api"}
	if !slices.Equal(ids, want) {
		t.Fatalf("ranked %q, want %q", ids, want)
	}
}

func claudeTestLogin(t *testing.T, expiresAtMs int64) []byte {
	t.Helper()
	bytes, err := json.Marshal(map[string]any{
		"claudeAiOauth": map[string]any{
			"accessToken":      "sk-ant-oat01-access",
			"refreshToken":     "sk-ant-ort01-refresh",
			"expiresAt":        expiresAtMs,
			"scopes":           []string{"user:inference"},
			"subscriptionType": "max",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return bytes
}

func TestAStagedLoginHasNoRefreshTokenAndAnExpiredOneIsRefused(t *testing.T) {
	stripped, err := claudeStageableLogin(claudeTestLogin(t, claudeNowMs()+3_600_000), claudeNowMs())
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]map[string]any
	if err := json.Unmarshal(stripped, &document); err != nil {
		t.Fatal(err)
	}
	if document["claudeAiOauth"]["accessToken"] != "sk-ant-oat01-access" {
		t.Fatalf("access token %v", document["claudeAiOauth"]["accessToken"])
	}
	if _, ok := document["claudeAiOauth"]["refreshToken"]; ok {
		t.Fatal("the staged login keeps its refresh token")
	}

	_, err = claudeStageableLogin(claudeTestLogin(t, claudeNowMs()-1), claudeNowMs())
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired login: %v", err)
	}
	if _, err := claudeStageableLogin([]byte("{}"), claudeNowMs()); err == nil {
		t.Fatal("an empty document was staged")
	}
}

func TestBedrockKeepsItsAWSFilesOutOfTheEmptyHomeAndOtherAuthDoesNot(t *testing.T) {
	aws := t.TempDir()
	if err := os.Mkdir(filepath.Join(aws, ".aws"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aws, ".aws/credentials"), []byte("[default]\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	host := map[string]string{
		"HOME":              aws,
		"PATH":              "/bin",
		"ANTHROPIC_API_KEY": "daemon-key",
	}

	bedrock := claudeInheritedEnvironment(host, map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"})
	if got, ok := bedrock["AWS_SHARED_CREDENTIALS_FILE"]; !ok || got != core.Join(aws, ".aws/credentials") {
		t.Fatalf("AWS_SHARED_CREDENTIALS_FILE %q %v", got, ok)
	}
	if _, ok := bedrock["AWS_CONFIG_FILE"]; ok {
		t.Fatal("no config file exists")
	}
	if _, ok := bedrock["ANTHROPIC_API_KEY"]; ok {
		t.Fatal("the daemon's key leaked")
	}
	if _, ok := bedrock["HOME"]; ok {
		t.Fatal("the host HOME leaked")
	}

	token := claudeInheritedEnvironment(host, map[string]string{"ANTHROPIC_API_KEY": "key"})
	if want := map[string]string{"PATH": "/bin"}; !maps.Equal(token, want) {
		t.Fatalf("token profile inherits %v", token)
	}

	// Gateway mode wins over a Bedrock switch beside it: Claude Code sends
	// every request to the gateway, so the host's AWS files stay out (#2856).
	gateway := claudeInheritedEnvironment(host, map[string]string{
		"CLAUDE_CODE_USE_GATEWAY": "1",
		"ANTHROPIC_BASE_URL":      "https://gateway.example",
		"ANTHROPIC_AUTH_TOKEN":    "token",
		"CLAUDE_CODE_USE_BEDROCK": "1",
	})
	if want := map[string]string{"PATH": "/bin"}; !maps.Equal(gateway, want) {
		t.Fatalf("gateway profile beside Bedrock inherits %v", gateway)
	}
	// Without the token, the gateway switch changes nothing and Bedrock
	// stays selected.
	if _, ok := claudeInheritedEnvironment(host, map[string]string{
		"CLAUDE_CODE_USE_GATEWAY": "1",
		"ANTHROPIC_BASE_URL":      "https://gateway.example",
		"ANTHROPIC_AUTH_TOKEN":    " ",
		"CLAUDE_CODE_USE_BEDROCK": "1",
	})["AWS_SHARED_CREDENTIALS_FILE"]; !ok {
		t.Fatal("a gateway switch without a token took Bedrock's AWS files away")
	}
}

func claudeTestBedrock() map[string]string {
	return map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}
}

func TestBedrockTakesTheHostsAWSIdentityOnlyWhenTheProfileNamesNone(t *testing.T) {
	host := map[string]string{
		"AWS_PROFILE":           "host-sso",
		"AWS_DEFAULT_PROFILE":   "host-default",
		"AWS_ACCESS_KEY_ID":     "host-key",
		"AWS_SECRET_ACCESS_KEY": "host-secret",
		"AWS_REGION":            "us-west-2",
		"AWS_CA_BUNDLE":         "/host/ca.pem",
	}

	inherited := claudeInheritedEnvironment(host, claudeTestBedrock())
	for _, name := range []string{
		"AWS_PROFILE",
		"AWS_DEFAULT_PROFILE",
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_REGION",
		"AWS_CA_BUNDLE",
	} {
		if got, ok := inherited[name]; !ok || got != host[name] {
			t.Fatalf("%s = %q %v", name, got, ok)
		}
	}

	// A profile that picks its own named profile is not given the host's
	// profile, default profile, or static keys.
	named := claudeTestBedrock()
	named["AWS_DEFAULT_PROFILE"] = "profile-default"
	inherited = claudeInheritedEnvironment(host, named)
	for _, name := range []string{
		"AWS_PROFILE",
		"AWS_DEFAULT_PROFILE",
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
	} {
		if _, ok := inherited[name]; ok {
			t.Fatalf("%s was mixed in", name)
		}
	}
	if inherited["AWS_REGION"] != "us-west-2" {
		t.Fatalf("AWS_REGION %q", inherited["AWS_REGION"])
	}

	// Static keys in the profile outrank the host's profile as well.
	keyed := claudeTestBedrock()
	keyed["AWS_BEARER_TOKEN_BEDROCK"] = "profile-token"
	inherited = claudeInheritedEnvironment(host, keyed)
	if inherited["AWS_REGION"] != "us-west-2" {
		t.Fatal("keyed profile lost its region")
	}
	if _, ok := inherited["AWS_PROFILE"]; ok {
		t.Fatal("AWS_PROFILE was mixed into a keyed profile")
	}

	// A profile that does not use Bedrock gets no AWS variable at all.
	if inherited := claudeInheritedEnvironment(host, map[string]string{"ANTHROPIC_API_KEY": "key"}); len(inherited) != 0 {
		t.Fatalf("an API-key profile inherits %v", inherited)
	}
}

func TestVertexFindsTheHostsApplicationDefaultCredentialsAndAPIKeyProfilesGetNone(t *testing.T) {
	home := t.TempDir()
	gcloud := filepath.Join(home, ".config/gcloud")
	if err := os.MkdirAll(gcloud, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gcloud, "application_default_credentials.json"), []byte("{}"), 0o666); err != nil {
		t.Fatal(err)
	}
	host := map[string]string{
		"HOME":                 home,
		"CLOUD_ML_REGION":      "us-east5",
		"GOOGLE_CLOUD_PROJECT": "host-project",
		"AZURE_TENANT_ID":      "tenant",
	}
	vertex := map[string]string{
		"CLAUDE_CODE_USE_VERTEX": "1",
		"GOOGLE_CLOUD_PROJECT":   "profile-project",
	}

	inherited := claudeInheritedEnvironment(host, vertex)

	// Compared as paths, as Rust's Path equality compares components.
	if want := filepath.Join(gcloud, "application_default_credentials.json"); filepath.Clean(inherited["GOOGLE_APPLICATION_CREDENTIALS"]) != want {
		t.Fatalf("GOOGLE_APPLICATION_CREDENTIALS %q, want %q", inherited["GOOGLE_APPLICATION_CREDENTIALS"], want)
	}
	if inherited["CLOUD_ML_REGION"] != "us-east5" {
		t.Fatalf("CLOUD_ML_REGION %q", inherited["CLOUD_ML_REGION"])
	}
	if _, ok := inherited["GOOGLE_CLOUD_PROJECT"]; ok {
		t.Fatal("the profile's own project wins")
	}
	if _, ok := inherited["HOME"]; ok {
		t.Fatal("the host HOME leaked")
	}
	if _, ok := inherited["AZURE_TENANT_ID"]; ok {
		t.Fatal("a Vertex profile gets no Foundry variables")
	}

	// A profile with its own gcloud directory is not given the host's
	// application default credentials; gcloud reads its own.
	ownConfig := maps.Clone(vertex)
	ownConfig["CLOUDSDK_CONFIG"] = "/profile/gcloud"
	inherited = claudeInheritedEnvironment(host, ownConfig)
	if _, ok := inherited["GOOGLE_APPLICATION_CREDENTIALS"]; ok {
		t.Fatal("the host's credentials reached a profile with its own gcloud directory")
	}
	if _, ok := inherited["CLOUDSDK_CONFIG"]; ok {
		t.Fatal("the profile's own CLOUDSDK_CONFIG was overridden")
	}

	// A Claude Platform on Google Cloud profile reads the same application
	// default credentials, also beside a Vertex switch, which it wins over,
	// and gets none of Vertex's settings (#2705).
	for _, googleCloud := range []map[string]string{
		{"CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD": "1"},
		{"CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD": "1", "CLAUDE_CODE_USE_VERTEX": "1"},
	} {
		inherited = claudeInheritedEnvironment(host, googleCloud)
		if want := filepath.Join(gcloud, "application_default_credentials.json"); filepath.Clean(inherited["GOOGLE_APPLICATION_CREDENTIALS"]) != want {
			t.Fatalf("%v: GOOGLE_APPLICATION_CREDENTIALS %q, want %q", googleCloud, inherited["GOOGLE_APPLICATION_CREDENTIALS"], want)
		}
		for _, name := range []string{"CLOUD_ML_REGION", "GOOGLE_CLOUD_PROJECT", "AZURE_TENANT_ID"} {
			if _, ok := inherited[name]; ok {
				t.Fatalf("%v: a Claude Platform on Google Cloud profile got %s", googleCloud, name)
			}
		}
	}

	// Gateway mode wins over a Vertex switch beside it, so the host's Google
	// credentials stay out (#2856).
	gateway := map[string]string{
		"CLAUDE_CODE_USE_GATEWAY": "true",
		"ANTHROPIC_BASE_URL":      "https://gateway.example",
		"ANTHROPIC_AUTH_TOKEN":    "token",
		"CLAUDE_CODE_USE_VERTEX":  "1",
	}
	if inherited := claudeInheritedEnvironment(host, gateway); len(inherited) != 0 {
		t.Fatalf("a gateway profile beside Vertex inherits %v", inherited)
	}

	// A Foundry profile gets the Azure variables and none of Google's, also
	// beside a Vertex switch: Claude Code prefers Foundry (#2705).
	foundry := map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "true", "CLAUDE_CODE_USE_VERTEX": "1"}
	inherited = claudeInheritedEnvironment(host, foundry)
	if inherited["AZURE_TENANT_ID"] != "tenant" {
		t.Fatalf("AZURE_TENANT_ID %q", inherited["AZURE_TENANT_ID"])
	}
	if _, ok := inherited["GOOGLE_APPLICATION_CREDENTIALS"]; ok {
		t.Fatal("a Foundry profile got Google credentials")
	}
	if _, ok := inherited["CLOUD_ML_REGION"]; ok {
		t.Fatal("a Foundry profile got CLOUD_ML_REGION")
	}

	// An explicit variable on the host names the file, whatever exists.
	explicit := maps.Clone(host)
	explicit["GOOGLE_APPLICATION_CREDENTIALS"] = "/host/adc.json"
	// A file that does not exist is not forwarded.
	if _, ok := claudeInheritedEnvironment(explicit, vertex)["GOOGLE_APPLICATION_CREDENTIALS"]; ok {
		t.Fatal("a missing credentials file was forwarded")
	}

	if inherited := claudeInheritedEnvironment(host, map[string]string{"ANTHROPIC_API_KEY": "key"}); len(inherited) != 0 {
		t.Fatalf("an API-key profile inherits %v", inherited)
	}
}

func TestBedrockSSOTokensAreCopiedIntoTheSandboxAndTheHostsCacheIsLeftAlone(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".aws/sso/cache")
	if err := os.MkdirAll(cache, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "token.json"), []byte(`{"accessToken":"sso"}`), 0o666); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink("/etc/hostname", filepath.Join(cache, "link.json")); err != nil {
			t.Fatal(err)
		}
	}
	host := map[string]string{"HOME": home}

	source, ok := claudeSSOCacheSource(host, claudeTestBedrock())
	if !ok || source != core.Join(core.Join(core.Join(home, ".aws"), "sso"), "cache") {
		t.Fatalf("source %q %v", source, ok)
	}
	if _, ok := claudeSSOCacheSource(host, map[string]string{"ANTHROPIC_API_KEY": "key"}); ok {
		t.Fatal("an API-key profile gets the SSO cache")
	}

	sandbox, err := claudeStageSandbox(claudeAuthEnvironment, source)
	if err != nil {
		t.Fatal(err)
	}
	defer sandbox.remove()
	staged := filepath.Join(sandbox.directory("home"), ".aws/sso/cache")
	token, err := os.ReadFile(filepath.Join(staged, "token.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(token) != `{"accessToken":"sso"}` {
		t.Fatalf("token %q", token)
	}
	if _, err := os.Stat(filepath.Join(staged, "link.json")); err == nil {
		t.Fatal("symlinks are not followed")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(staged, "token.json"))
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("mode %o", mode)
		}
	}
	if _, err := os.Stat(filepath.Join(cache, "token.json")); err != nil {
		t.Fatal(err)
	}

	// A profile with credentials of its own does not sign in through the
	// cache.
	keyed := claudeTestBedrock()
	keyed["AWS_ACCESS_KEY_ID"] = "profile-key"
	if _, ok := claudeSSOCacheSource(host, keyed); ok {
		t.Fatal("a keyed profile gets the SSO cache")
	}
	named := claudeTestBedrock()
	named["AWS_PROFILE"] = "sso-profile"
	if got, ok := claudeSSOCacheSource(host, named); !ok || got != source {
		t.Fatalf("named profile source %q %v", got, ok)
	}

	// A cache that cannot be read does not stop the request.
	missing, err := claudeStageSandbox(claudeAuthEnvironment, filepath.Join(home, "missing-cache"))
	if err != nil {
		t.Fatal(err)
	}
	defer missing.remove()
	if info, err := os.Stat(missing.directory("cwd")); err != nil || !info.IsDir() {
		t.Fatalf("cwd: %v", err)
	}
}

func TestCloudCredentialPathsAreAbsoluteOnceTheCLIRunsInTheSandbox(t *testing.T) {
	absolute := filepath.Join(os.TempDir(), "already", "absolute.json")
	backend := newClaudePrintCompactionBackend(context.Background(), "/pinned/claude", map[string]string{}, map[string]string{}, nil, nil, "")
	candidate := claudeCandidate{
		profileID: "profile",
		environment: map[string]string{
			"CLAUDE_CODE_USE_BEDROCK":        "1",
			"AWS_SHARED_CREDENTIALS_FILE":    "relative/credentials",
			"CLOUDSDK_CONFIG":                "relative/gcloud",
			"GOOGLE_APPLICATION_CREDENTIALS": absolute,
		},
		auth:        claudeAuthEnvironment,
		chooseModel: true,
		pageBytes:   claudeDefaultPageBytes,
	}

	environment := backend.invocationEnvironment(&candidate, map[string]string{})

	for _, name := range []string{"AWS_SHARED_CREDENTIALS_FILE", "CLOUDSDK_CONFIG"} {
		if !filepath.IsAbs(environment[name]) {
			t.Fatalf("%s = %q", name, environment[name])
		}
	}
	if !strings.HasSuffix(environment["AWS_SHARED_CREDENTIALS_FILE"], string(filepath.Separator)+filepath.Join("relative", "credentials")) {
		t.Fatalf("AWS_SHARED_CREDENTIALS_FILE %q", environment["AWS_SHARED_CREDENTIALS_FILE"])
	}
	if environment["GOOGLE_APPLICATION_CREDENTIALS"] != absolute {
		t.Fatalf("GOOGLE_APPLICATION_CREDENTIALS %q", environment["GOOGLE_APPLICATION_CREDENTIALS"])
	}
}

func TestAProfileCannotReplaceThePinnedCLIOrDropItsNodeFromPath(t *testing.T) {
	managed := map[string]string{
		"CLAUDE_CODE_EXECUTABLE": "/pinned/claude",
		"PATH":                   strings.Join([]string{"/pinned/node/bin", "/usr/bin"}, string(os.PathListSeparator)),
	}
	candidate := claudeCandidate{
		profileID: "profile",
		environment: map[string]string{
			"CLAUDE_CODE_EXECUTABLE": "/elsewhere/claude",
			"PATH":                   "/profile/bin",
			"HOME":                   "/profile/home",
			"ANTHROPIC_API_KEY":      "profile-key",
		},
		auth:        claudeAuthEnvironment,
		chooseModel: true,
		pageBytes:   claudeDefaultPageBytes,
	}
	backend := newClaudePrintCompactionBackend(context.Background(), "/pinned/claude", map[string]string{}, managed, nil, nil, "")
	sandbox := map[string]string{"HOME": "/sandbox/home"}

	environment := backend.invocationEnvironment(&candidate, sandbox)

	if environment["CLAUDE_CODE_EXECUTABLE"] != "/pinned/claude" {
		t.Fatalf("CLAUDE_CODE_EXECUTABLE %q", environment["CLAUDE_CODE_EXECUTABLE"])
	}
	if want := strings.Join([]string{"/pinned/node/bin", "/usr/bin", "/profile/bin"}, string(os.PathListSeparator)); environment["PATH"] != want {
		t.Fatalf("PATH %q, want %q", environment["PATH"], want)
	}
	if environment["HOME"] != "/sandbox/home" {
		t.Fatalf("HOME %q", environment["HOME"])
	}
	if environment["ANTHROPIC_API_KEY"] != "profile-key" {
		t.Fatalf("ANTHROPIC_API_KEY %q", environment["ANTHROPIC_API_KEY"])
	}
}

func TestClaudeCompactionAWSForwarding(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".aws", "sso", "cache")
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, ".aws", "credentials")
	if err := os.WriteFile(file, []byte("[default]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const bedrock = "AWS_BEARER_TOKEN_BEDROCK"
	const platform = "ANTHROPIC_AWS_API_KEY"
	host := map[string]string{"HOME": home, bedrock: "bedrock", platform: "platform", "AWS_ACCESS_KEY_ID": "host"}
	backend := newClaudePrintCompactionBackend(context.Background(), "", host, nil, nil, nil, "")
	const credentials = "AWS_SHARED_CREDENTIALS_FILE"
	bedrockIdentity := map[string]string{credentials: file, bedrock: "bedrock", "AWS_ACCESS_KEY_ID": "host"}
	platformIdentity := map[string]string{credentials: file, platform: "platform", "AWS_ACCESS_KEY_ID": "host"}
	filesOnly := map[string]string{credentials: file}
	const usePlatform, workspace = "CLAUDE_CODE_USE_ANTHROPIC_AWS", "ANTHROPIC_AWS_WORKSPACE_ID"
	for _, tc := range []struct {
		name      string
		env, want map[string]string
		sso       bool
	}{
		{"Bedrock", map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1"}, bedrockIdentity, true},
		{"Mantle", map[string]string{"CLAUDE_CODE_USE_MANTLE": "1"}, bedrockIdentity, true},
		{"Mantle skip", map[string]string{"CLAUDE_CODE_USE_MANTLE": "1", "CLAUDE_CODE_SKIP_MANTLE_AUTH": "1"}, nil, false},
		{"Anthropic AWS", map[string]string{usePlatform: "1", workspace: "workspace"}, platformIdentity, true},
		{"missing workspace", map[string]string{usePlatform: "1"}, nil, false},
		{"platform key", map[string]string{usePlatform: "1", workspace: "workspace", platform: "key"}, filesOnly, false},
		{"partial credential", map[string]string{usePlatform: "1", workspace: "workspace", "AWS_ACCESS_KEY_ID": "id"}, filesOnly, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := claudeInheritedEnvironment(backend.host, tc.env); !maps.Equal(got, tc.want) {
				t.Errorf("inherited %v, want %v", got, tc.want)
			}
			if _, sso := claudeSSOCacheSource(backend.host, tc.env); sso != tc.sso {
				t.Errorf("SSO = %v, want %v", sso, tc.sso)
			}
		})
	}
}

func TestClaudeCompactionAWSRequiresWorkspace(t *testing.T) {
	for _, key := range []string{"ANTHROPIC_AWS_API_KEY", "CLAUDE_CODE_SKIP_ANTHROPIC_AWS_AUTH"} {
		env := map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1", key: "1"}
		if _, err := claudePrepareAuth(t.Context(), &core.HarnessProfile{}, env); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_AWS_WORKSPACE_ID") {
			t.Errorf("%s without workspace: %v", key, err)
		}
		env["ANTHROPIC_AWS_WORKSPACE_ID"] = "workspace"
		if _, err := claudePrepareAuth(t.Context(), &core.HarnessProfile{}, env); err != nil {
			t.Error(err)
		}
	}
}

func TestClaudeCompactionAWSOwnFilesKeepSSOCache(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".aws", "sso", "cache")
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	for file, contents := range map[string]string{
		"config":               "[default]\n",
		"custom-credentials":   "[team]\naws_access_key_id = team-id\naws_secret_access_key = team-secret\n",
		"sso/cache/token.json": "{}",
	} {
		if err := os.WriteFile(filepath.Join(home, ".aws", file), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const config, credentials = "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"
	host := map[string]string{
		"HOME": home, credentials: filepath.Join(home, ".aws", "custom-credentials"),
		"AWS_PROFILE": "host", "AWS_ACCESS_KEY_ID": "host", "AWS_SECRET_ACCESS_KEY": "secret",
		"AWS_BEARER_TOKEN_BEDROCK": "bearer", "ANTHROPIC_AWS_API_KEY": "key",
	}
	configPath := filepath.Join(home, ".aws", "config")
	bothFiles := map[string]string{config: configPath, credentials: host[credentials]}
	withIdentity := maps.Clone(bothFiles)
	for _, key := range []string{"AWS_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_BEARER_TOKEN_BEDROCK"} {
		withIdentity[key] = host[key]
	}
	const metadata, bedrock = "AWS_EC2_METADATA_DISABLED", "CLAUDE_CODE_USE_BEDROCK"
	for _, tc := range []struct {
		name      string
		env, want map[string]string
		sso       bool
	}{
		{"default", map[string]string{bedrock: "1"}, withIdentity, true},
		{"complete key pair", map[string]string{bedrock: "1", "AWS_ACCESS_KEY_ID": "id", "AWS_SECRET_ACCESS_KEY": "secret"}, bothFiles, false},
		{"config", map[string]string{"CLAUDE_CODE_USE_ANTHROPIC_AWS": "1", "ANTHROPIC_AWS_WORKSPACE_ID": "workspace", config: "custom"}, map[string]string{credentials: host[credentials]}, true},
		{"credentials", map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_PROFILE": "sso", credentials: "custom"}, map[string]string{config: configPath}, true},
		{"both", map[string]string{"CLAUDE_CODE_USE_MANTLE": "1", config: "custom", credentials: "custom-creds"}, nil, true},
		{"profile with cleared token", map[string]string{bedrock: "1", "AWS_PROFILE": "team", "AWS_SESSION_TOKEN": ""}, bothFiles, true},
		{"profile with session token", map[string]string{bedrock: "1", "AWS_PROFILE": "team", "AWS_SESSION_TOKEN": "token"}, bothFiles, false},
		{"cleared key", map[string]string{bedrock: "1", "AWS_BEARER_TOKEN_BEDROCK": ""}, bothFiles, true},
		{"blank access key", map[string]string{bedrock: "1", "AWS_ACCESS_KEY_ID": " \t"}, bothFiles, true},
		{"metadata only", map[string]string{bedrock: "1", metadata: "false"}, withIdentity, true},
		{"metadata and empty profile", map[string]string{bedrock: "1", metadata: "false", "AWS_PROFILE": ""}, bothFiles, true},
		{"metadata and role only", map[string]string{bedrock: "1", metadata: "false", "AWS_ROLE_ARN": "role"}, bothFiles, true},
		{"metadata and profile", map[string]string{bedrock: "1", metadata: "false", "AWS_PROFILE": "sso"}, bothFiles, true},
		{"metadata and default profile", map[string]string{bedrock: "1", metadata: "false", "AWS_DEFAULT_PROFILE": "sso"}, bothFiles, true},
		{"metadata and profile with key", map[string]string{bedrock: "1", metadata: "false", "AWS_PROFILE": "team", "AWS_BEARER_TOKEN_BEDROCK": "key"}, bothFiles, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := tc.env
			if got := claudeCloudEnvironment(host, env); !maps.Equal(got, tc.want) {
				t.Errorf("inherited %v, want %v", got, tc.want)
			}
			source, ok := claudeSSOCacheSource(host, env)
			if !tc.sso {
				if ok || source != "" {
					t.Fatalf("unexpected host SSO cache %q", source)
				}
				return
			}
			if !ok || source != cache {
				t.Fatalf("SSO source = %q, %v, want %q", source, ok, cache)
			}
			sandbox, err := claudeStageSandbox(claudeAuthEnvironment, source)
			if err != nil {
				t.Fatal(err)
			}
			defer sandbox.remove()
			if _, err := os.Stat(filepath.Join(sandbox.directory("home"), ".aws/sso/cache/token.json")); err != nil {
				t.Fatal(err)
			}
		})
	}
}
