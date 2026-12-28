// Port of the cfg(test) arms of mj-worker/src/login_environment.rs: the one
// fixed login environment every worker test sees.

package worker

import (
	"context"
	"maps"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

var (
	fixedLoginEnvironment     harnessinstall.LoginEnvironmentEnvironment
	fixedLoginEnvironmentOnce sync.Once
)

func init() {
	loginEnvironmentResolve = func(context.Context) (harnessinstall.LoginEnvironmentEnvironment, error) {
		fixedLoginEnvironmentOnce.Do(func() {
			fixedLoginEnvironment = harnessinstall.LoginEnvironmentEnvironment{}
			for _, name := range []string{
				"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TERM",
				// What Windows calls HOME and TMPDIR.
				"USERPROFILE", "TEMP", "TMP",
			} {
				if value, ok := os.LookupEnv(name); ok {
					fixedLoginEnvironment[name] = value
				}
			}
		})
		return maps.Clone(fixedLoginEnvironment), nil
	}
	loginEnvironmentWithOverrides = func(ctx context.Context, overrides harnessinstall.LoginEnvironmentEnvironment) (harnessinstall.LoginEnvironmentEnvironment, error) {
		environment, err := loginEnvironmentResolve(ctx)
		if err != nil {
			return nil, err
		}
		maps.Copy(environment, overrides)
		return environment, nil
	}
}

// liveTestEnvironment is the account's real login environment, discovered the
// way the worker binary does it: a login shell started from a cleared
// environment. It carries the profile's settings, such as `CODEX_HOME`, and
// nothing the test runner exported, such as `GIT_DIR` or `MJ_*` variables.
func liveTestEnvironment(t *testing.T) harnessinstall.LoginEnvironmentEnvironment {
	t.Helper()
	environment, err := harnessinstall.Discover(context.Background())
	if err != nil {
		t.Fatalf("live tests need the account's login environment: %v", err)
	}
	return environment
}

// Hard-won: #2253: a Windows target's XDG_CONFIG_HOME and XDG_DATA_HOME were lost under OpenCode's and Muse's staged homes.
//
// The Windows rules run on every system here;
// TestWindowsHarnessReadsTheAccountsMiseDirectories runs the real worker.
func TestWindowsRulesFindTheAccountsMiseDirectories(t *testing.T) {
	const windows = core.SshHostOsWindows
	for _, test := range []struct {
		name   string
		target map[string]string
		// config and data are the variables a harness with a staged home gets
		// from the account; "" is a variable that is not set.
		config, data string
	}{
		{name: "account", config: `C:\Users\me\.config\mise`, data: `C:\Users\me\AppData\Local\mise`},
		{name: "target directories", target: map[string]string{"Xdg_Config_Home": `D:\cfg`, "xdg_data_home": `D:/data`},
			config: `D:\cfg\mise`, data: `D:/data\mise`},
		// mise expands "~" itself in the data directory.
		{name: "target directories under ~", target: map[string]string{"XDG_CONFIG_HOME": "~/cfg", "XDG_DATA_HOME": "~/data"},
			config: `C:\Users\me\cfg\mise`, data: `~/data\mise`},
		{name: "share", target: map[string]string{"XDG_CONFIG_HOME": `\\host\share\cfg`},
			config: `\\host\share\cfg\mise`, data: `C:\Users\me\AppData\Local\mise`},
		// mise asks Windows for the profile directory, not this variable.
		{name: "target profile", target: map[string]string{"USERPROFILE": `D:\other`},
			config: `C:\Users\me\.config\mise`, data: `C:\Users\me\AppData\Local\mise`},
		{name: "relative directory", target: map[string]string{"XDG_CONFIG_HOME": "cfg"},
			data: `C:\Users\me\AppData\Local\mise`},
		{name: "explicit directories", target: map[string]string{"Mise_Config_Dir": `E:\cfg`, "Mise_Data_Dir": `E:\data`},
			config: `E:\cfg`, data: `E:\data`},
		{name: "explicit file", target: map[string]string{"mise_global_config_file": `E:\mise.toml`},
			data: `C:\Users\me\AppData\Local\mise`},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := map[string]string{"UserProfile": `C:\Users\me`, "LocalAppData": `C:\Users\me\AppData\Local`}
			harnessinstall.ApplyTargetSettings(windows, account, test.target, "")
			environment := maps.Clone(account)
			core.ApplyEnvironmentForTarget(environment, map[string]string{
				"XDG_CONFIG_HOME": `C:\staged`, "XDG_DATA_HOME": `C:\staged\opencode\.data`,
			}, windows)
			core.ApplyEnvironmentForTarget(environment,
				accountMiseData(windows, core.HarnessKindOpenCode, account, environment, ""), windows)
			for name, want := range map[string]string{"MISE_CONFIG_DIR": test.config, "MISE_DATA_DIR": test.data} {
				spellings := 0
				for key := range environment {
					if strings.EqualFold(key, name) {
						spellings++
					}
				}
				got, _ := core.LookupEnvironmentForTarget(environment, name, windows)
				if got != want || spellings > 1 {
					t.Errorf("%s = %q in %d spellings, want %q", name, got, spellings, want)
				}
			}
		})
	}
}

// Hard-won: #2325: replaying an empty target setting hid the chosen mise directory.
func TestMiseConfigDirectoryLayers(t *testing.T) {
	const key = "MISE_CONFIG_DIR"
	const absent = "<absent>"
	const fallback = "/login/.config/mise"
	layer := func(value string) map[string]string {
		if value == absent {
			return nil
		}
		return map[string]string{key: value}
	}
	for _, tc := range []struct {
		account, target, inherited string
	}{
		{absent, absent, fallback},
		{absent, "", fallback},
		{absent, "/target", "/target"},
		{"", absent, fallback},
		{"", "", fallback},
		{"", "/target", "/target"},
		{"/account", absent, "/account"},
		{"/account", "", fallback},
		{"/account", "/target", "/target"},
	} {
		for _, profile := range []string{absent, "", "/profile"} {
			account := map[string]string{"HOME": "/login"}
			maps.Copy(account, layer(tc.account))
			config := core.WorkerLaunchConfig{TargetEnvironment: layer(tc.target), Environment: layer(profile)}
			harnessinstall.ApplyTargetSettings(core.SshHostOsPosix, account, config.TargetEnvironment, "")
			applyEnvOverrides(account, launchOverrides(&config))
			want := profile
			if profile == absent {
				want = tc.inherited
			}
			if got, ok := account[key]; !ok || got != want {
				t.Errorf("account %q, target %q, profile %q gave %q (present %t), want %q", tc.account, tc.target, profile, got, ok, want)
			}
		}
	}
}
