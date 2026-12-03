// Port of the tests in mj-import/src/claude_compaction.rs.

package mjimport

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func claudeTestProfile(root string, id string) core.HarnessProfile {
	return core.NewHarnessProfile(core.HarnessKindClaude, core.Join(root, id))
}

func claudeTestQuota(id string, remaining *uint8, failure *string, api bool) client.ProfileQuota {
	report := client.ProfileQuota{
		ProfileID: id,
		Harness:   core.HarnessKindClaude,
		Windows:   []client.QuotaWindow{},
		Error:     failure,
	}
	if remaining != nil {
		report.Windows = []client.QuotaWindow{{Label: "Week", RemainingPercent: remaining}}
	}
	if api {
		label := client.APILabel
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
	quotas := map[string]client.ProfileQuota{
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
}

func TestAProfileCannotReplaceThePinnedCLIOrDropItsNodeFromPath(t *testing.T) {
	managed := map[string]string{
		"CLAUDE_CODE_EXECUTABLE": "/pinned/claude",
		"PATH":                   "/pinned/node/bin:/usr/bin",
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
	backend := newClaudePrintCompactionBackend(context.Background(), "/pinned/claude", map[string]string{}, managed, nil, nil)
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
