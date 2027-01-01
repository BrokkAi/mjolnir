// Port of mj-accounts/src/antigravity_usage.rs.

// Antigravity's own structured `/usage` command, with an isolated login
// copy.

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// antigravityRuntimeEnvironment is the environment the quota CLI is
// resolved and run under: the daemon's (ambient), then the profile's, with the
// Antigravity home settings applied. The prewarm resolves the managed
// runtime from this same environment. host is the system the daemon runs on.
func antigravityRuntimeEnvironment(ambient []string, host core.SshHostOs, home string, environment map[string]string) map[string]string {
	// Resolve the runtime from the daemon's environment before HOME is
	// replaced for the disposable login. Profile overrides retain their
	// usual precedence.
	inherited := core.LayerEnvironmentForTarget(ambient, host, environment)
	core.HarnessKindAntigravity.ConfigureHomeEnvironmentForTarget(home, host, inherited)
	return inherited
}

// antigravityManagedRuntime is the pinned `agy` a quota check runs. Unlike
// the other quota harnesses it has no host-CLI step: the host is always
// served the managed installation. Unix only in Rust.
func antigravityManagedRuntime(ctx context.Context, environment map[string]string) (harnessinstall.Located, error) {
	policy := core.ExecutionPolicyConfiguredApprovals
	command, args := core.FallbackLaunch(core.HarnessKindAntigravity, policy)
	located, err := harnessinstall.Locate(ctx, core.LocalHarnessRuntime(), core.HarnessKindAntigravity, policy, command, args, environment)
	if err != nil {
		return harnessinstall.Located{}, fmt.Errorf("prepare Antigravity quota CLI: %w", err)
	}
	return located, nil
}

// AntigravityUsageQuery runs `agy -p /usage` against a disposable copy of
// the profile's login and returns its quota windows.
func AntigravityUsageQuery(ctx context.Context, home string, environment map[string]string) ([]wiretypes.QuotaWindow, error) {
	login, err := readQuotaMarker(core.HarnessAuthenticationMarker(core.HarnessKindAntigravity, home))
	if err != nil {
		return nil, err
	}
	return antigravityUsageQuery(ctx, home, environment, login)
}

// Stage the same login the probe identified, even if the profile changes
// while the managed CLI is being prepared.
func antigravityUsageQuery(ctx context.Context, home string, environment map[string]string, login []byte) ([]wiretypes.QuotaWindow, error) {
	if len(login) == 0 {
		return nil, errors.New("Antigravity is not signed in")
	}
	// Only the managed runtime, which is Unix's, adds to the environment.
	host := core.ThisMachineOS()
	runEnvironment := antigravityRuntimeEnvironment(os.Environ(), host, home, environment)
	var program string
	if runtime.GOOS != "windows" {
		located, err := antigravityManagedRuntime(ctx, runEnvironment)
		if err != nil {
			return nil, err
		}
		// Retain Located until capture completes: its lease protects the
		// running CLI.
		defer located.Release()
		core.ApplyEnvironmentForTarget(runEnvironment, located.Environment, host)
		if located.CLIEntrypoint == nil {
			return nil, errors.New("Antigravity quota CLI was not resolved")
		}
		program = *located.CLIEntrypoint
	} else {
		found, ok, err := harnessinstall.FindAntigravityProgram(ctx, runEnvironment)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("Antigravity requires agy installed on this target")
		}
		program = found
	}
	privateStage, err := core.CreateSecretStaging()
	if err != nil {
		return nil, fmt.Errorf("stage Antigravity quota login: %w", err)
	}
	defer privateStage.Drop()
	staged := privateStage.Path
	if err := core.WriteCredentialFile(
		core.HarnessKindAntigravity,
		core.HarnessAuthenticationMarker(core.HarnessKindAntigravity, filepath.Join(staged, ".gemini")),
		login,
	); err != nil {
		return nil, err
	}
	// --gemini-dir belongs to `agy acp`, not the top-level print command. A
	// temporary HOME selects the copied account on every supported host.
	command := exec.Command(program, "-p", "/usage", "--output-format", "json")
	core.ApplyEnvironmentForTarget(runEnvironment, map[string]string{
		"HOME":            staged,
		"USERPROFILE":     staged,
		"XDG_CONFIG_HOME": filepath.Join(staged, "config"),
		"XDG_CACHE_HOME":  filepath.Join(staged, "cache"),
		"XDG_DATA_HOME":   filepath.Join(staged, "data"),
	}, host)
	// The profile's saved login is measured, so neither this process's
	// environment nor the profile's may replace it, switch agy to a gateway
	// or send the quota request elsewhere (#2843).
	for _, name := range core.AntigravityLoginEnvironment {
		core.RemoveEnvironmentForTarget(runEnvironment, name, host)
	}
	command.Env = loginEnvironmentList(runEnvironment)
	command.Dir = staged
	// agy does not notice that the daemon died (#2272). Its updater runs in a
	// session of its own, which this would not end; ConfigureHomeEnvironment
	// has turned the updater off.
	output, err := core.CaptureUntilOwnerExits(ctx, command, math.MaxInt)
	if err != nil {
		return nil, fmt.Errorf("run agy /usage: %w", err)
	}
	return antigravityUsageRead(&output)
}

// antigravityUsageRead reads what `agy /usage` printed. Only a successful
// exit can give a reading. agy exits nonzero with a refusal and puts the
// reason in its JSON result; a failure before that leaves it on stderr.
func antigravityUsageRead(output *core.ProcessOutput) ([]wiretypes.QuotaWindow, error) {
	windows, err := antigravityUsageParse(output.Stdout)
	if output.Status != nil && output.Status.Success() {
		return windows, err
	}
	if err != nil && json.Valid(output.Stdout) {
		return nil, err
	}
	reason := strings.TrimSpace(strings.ToValidUTF8(string(output.Stderr), "�"))
	if reason == "" {
		reason = output.Status.String()
	}
	return nil, fmt.Errorf("agy /usage failed: %s", reason)
}

// antigravityVerificationURL is the Google page where the account's owner
// verifies it, when agy's refusal asks for that. agy has no field for this
// state: it ends the refusal's text with the link Google sent. The link's
// place and host decide, never the wording, which varies. Only Google's
// sign-in host counts, so no other text or link can pass for the page.
// tests/e2e/antigravity_account_verification.py checks this against the
// pinned agy.
func antigravityVerificationURL(refusal string) (string, bool) {
	link := refusal[strings.LastIndexByte(refusal, '\n')+1:]
	if strings.ContainsFunc(link, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", false
	}
	page, err := url.Parse(link)
	if err != nil || page.Scheme != "https" || page.Host != "accounts.google.com" || page.User != nil {
		return "", false
	}
	return link, true
}

// antigravityBucket is one allowance agy reported.
type antigravityBucket struct {
	id              string
	pool            core.AntigravityQuotaPool
	label           string
	durationSeconds int64
	percent         uint8
	reset           *int64
}

// antigravityPoolDebug is the pool as Rust's derived Debug prints it.
func antigravityPoolDebug(pool core.AntigravityQuotaPool) string {
	switch pool {
	case core.AntigravityQuotaPoolGemini:
		return "Gemini"
	case core.AntigravityQuotaPoolClaude:
		return "Claude"
	case core.AntigravityQuotaPoolArgon:
		return "Argon"
	}
	panic(fmt.Sprintf("unclassified Antigravity quota pool %d", pool))
}

func antigravityUsageParse(bytes []byte) ([]wiretypes.QuotaWindow, error) {
	response, err := jsonvalue.Parse(bytes)
	if err != nil {
		return nil, fmt.Errorf("decode agy /usage JSON: %w", err)
	}
	if status, ok := jvStr(jvGet(response, "status")); !ok || status != "SUCCESS" {
		reason, ok := jvStr(jvGet(response, "error"))
		if !ok {
			reason = "no successful result"
		}
		if page, ok := antigravityVerificationURL(reason); ok {
			return nil, &AccountVerificationRequired{URL: page}
		}
		return nil, fmt.Errorf("agy /usage refused the request: %s", reason)
	}
	name, nameOK := jvStr(jvPointer(response, "command", "name"))
	turns, turnsOK := jvU64(jvGet(response, "num_turns"))
	if !nameOK || name != "usage" || !turnsOK || turns != 0 {
		return nil, errors.New("agy did not return the built-in quota command")
	}
	groupsValue, _ := jvPointer(response, "command", "data", "groups")
	groups, ok := groupsValue.([]any)
	if !ok {
		return nil, errors.New("agy /usage reported no quota groups")
	}
	buckets := []antigravityBucket{}
	for _, group := range groups {
		bucketsValue, _ := jvGet(group, "buckets")
		groupBuckets, ok := bucketsValue.([]any)
		if !ok {
			return nil, errors.New("agy quota group has no buckets")
		}
		for _, bucket := range groupBuckets {
			id, ok := jvStr(jvGet(bucket, "id"))
			if !ok {
				return nil, errors.New("agy quota bucket has no id")
			}
			var (
				pool  core.AntigravityQuotaPool
				found bool
			)
			for _, candidate := range core.AntigravityQuotaPoolAll {
				if !strings.HasPrefix(id, candidate.BucketPrefix()) {
					continue
				}
				// max_by_key keeps the last of equal keys.
				if !found || len(candidate.BucketPrefix()) >= len(pool.BucketPrefix()) {
					pool, found = candidate, true
				}
			}
			if !found {
				return nil, fmt.Errorf("agy reported an unknown quota bucket: %s", id)
			}
			// Google's /usage documentation defines a weekly and a
			// five-hour allowance for each group:
			// https://antigravity.google/docs/cli/commands/usage/
			// Argon's group reports only the weekly one.
			var (
				label           string
				durationSeconds int64
			)
			window, windowOK := jvStr(jvGet(bucket, "window"))
			switch {
			case windowOK && window == "weekly":
				label, durationSeconds = "Week", 7*24*60*60
			case windowOK && window == "5h":
				label, durationSeconds = "5H", 5*60*60
			default:
				shown := "None"
				if windowOK {
					shown = fmt.Sprintf("Some(%q)", window)
				}
				return nil, fmt.Errorf("agy reported an unknown quota window %s for %s", shown, id)
			}
			remaining, ok := jvF64(jvGet(bucket, "remaining_fraction"))
			if !ok {
				return nil, errors.New("agy quota bucket has no remaining fraction")
			}
			if math.IsNaN(remaining) || math.IsInf(remaining, 0) || remaining < 0 || remaining > 1 {
				return nil, fmt.Errorf("invalid agy quota fraction for %s", id)
			}
			// A pool nobody has used yet reports the Unix epoch: no window is
			// open, so there is no reset to wait for.
			var reset *int64
			if text, ok := jvStr(jvGet(bucket, "reset_time")); ok {
				at, ok := core.ParseChronoRFC3339(text)
				if !ok {
					// chrono's ParseError for a malformed timestamp.
					return nil, errors.New("decode agy quota reset time: input contains invalid characters")
				}
				if seconds := at.Unix(); seconds > 0 {
					reset = &seconds
				}
			}
			// Only a provider-reported zero means the pool is exhausted.
			var percent uint8
			if remaining != 0 {
				percent = saturatingU8(math.Max(math.Round(float64(remaining*100)), 1))
			}
			for _, earlier := range buckets {
				if earlier.pool == pool && earlier.label == label {
					return nil, fmt.Errorf("agy reported two %s allowances for its %s pool: %s and %s",
						label, antigravityPoolDebug(pool), earlier.id, id)
				}
			}
			buckets = append(buckets, antigravityBucket{
				id:              id,
				pool:            pool,
				label:           label,
				durationSeconds: durationSeconds,
				percent:         percent,
				reset:           reset,
			})
		}
	}
	if len(buckets) == 0 {
		return nil, errors.New("agy /usage reported no quota windows")
	}
	separateArgon := false
	for _, bucket := range buckets {
		if bucket.pool == core.AntigravityQuotaPoolArgon {
			separateArgon = true
		}
	}
	windows := make([]wiretypes.QuotaWindow, 0, len(buckets))
	for _, bucket := range buckets {
		percent := bucket.percent
		duration := bucket.durationSeconds
		scope := bucket.pool.ReportedScope(separateArgon)
		var resets *string
		if bucket.reset != nil {
			resets = FormatResetLocalSeconds(*bucket.reset)
		}
		windows = append(windows, wiretypes.QuotaWindow{
			Label:                bucket.label,
			RemainingPercent:     &percent,
			DurationSeconds:      &duration,
			ModelScope:           &scope,
			Resets:               resets,
			ResetsAtEpochSeconds: bucket.reset,
		})
	}
	return windows, nil
}
