//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The recorded Vibe dialogue verifies both requests and mimics how the
// bridge writes its credential before replying to authenticate/complete.
const vibeLoginBridge = `#!/bin/sh
set -eu
[ -z "${MISTRAL_API_KEY+x}${VIBE_AUTH_MECHANISM+x}" ]
[ "$VIBE_CLI_OIDC_ENABLED" = 0 ]
[ "$VIBE_TEST_DISABLE_KEYRING" = 1 ]
[ "$VIBE_HOME" != "$MJ_TEST_VIBE_PROFILE" ]
[ ! -e "$VIBE_HOME/.env" ]
printf '%s' "$VIBE_HOME" > "$MJ_TEST_VIBE_RECORD"
mkdir "$VIBE_HOME/bundled-plugin"
touch "$VIBE_HOME/bundled-plugin/file"
chmod 500 "$VIBE_HOME/bundled-plugin"

rpc_id() {
    printf '%s\n' "$1" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p'
}
IFS= read -r request
case "$request" in *'"method":"initialize"'*) ;; *) exit 10 ;; esac
case "$request" in *'"browser-auth-delegated":true'*) ;; *) exit 11 ;; esac
id=$(rpc_id "$request")
printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"authMethods":[{"id":"browser-auth-delegated","name":"Sign in with Mistral"}]}}\n' "$id"

IFS= read -r request
case "$request" in *'"method":"authenticate"'*) ;; *) exit 12 ;; esac
case "$request" in *'"methodId":"browser-auth-delegated"'*) ;; *) exit 13 ;; esac
case "$request" in *'"_meta":{"action":"start"}'*) ;; *) exit 14 ;; esac
id=$(rpc_id "$request")
printf '{"jsonrpc":"2.0","id":%s,"result":{"_meta":{"browser-auth-delegated":{"attemptId":"recorded-attempt","expiresAt":"%s","signInUrl":"https://console.mistral.ai/vibe-login-test"}}}}\n' "$id" "$MJ_TEST_VIBE_EXPIRY"

IFS= read -r request
case "$request" in *'"method":"authenticate"'*) ;; *) exit 15 ;; esac
case "$request" in *'"methodId":"browser-auth-delegated"'*) ;; *) exit 16 ;; esac
case "$request" in *'"_meta":{"action":"complete","attemptId":"recorded-attempt"}'*) ;; *) exit 17 ;; esac
if [ "$MJ_TEST_VIBE_SCENARIO" = cancel ]; then
    kill -INT "$PPID"
    IFS= read -r request || :
    exit 0
fi
if [ "$MJ_TEST_VIBE_SCENARIO" = refused ]; then
    id=$(rpc_id "$request")
    printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"Your current workspace can'\''t be used for Mistral Vibe. Sign in again and select another workspace in the browser, or contact your administrator."}}\n' "$id"
    exit 0
fi
if [ "$MJ_TEST_VIBE_SCENARIO" = changed ]; then
    sed 's/{ from_secret = "MISTRAL_API_KEY" }/"fixture-edited-key"/' "$MJ_TEST_VIBE_CONFIG" > "$MJ_TEST_VIBE_CONFIG.new"
    mv "$MJ_TEST_VIBE_CONFIG.new" "$MJ_TEST_VIBE_CONFIG"
fi
if [ "$MJ_TEST_VIBE_SCENARIO" = rekeyed ]; then
    printf 'MISTRAL_API_KEY=fixture-other-sign-in' > "$MJ_TEST_VIBE_PROFILE/.env"
fi
printf 'MISTRAL_API_KEY=fixture-issued-key\nBRIDGE_ONLY=yes\n' > "$VIBE_HOME/.env"
printf '{}\n' > "$VIBE_HOME/auth_mechanism.json"
id=$(rpc_id "$request")
printf '{"jsonrpc":"2.0","id":%s,"result":{"_meta":{"browser-auth-delegated":{"attemptId":"recorded-attempt","status":"completed"}}}}\n' "$id"
`

func TestVibeLoginSavesOnlyTheKeyOrCancelsWithoutChanges(t *testing.T) {
	for _, scenario := range []string{"complete", "cancel", "refused", "changed", "rekeyed"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			config, data, programs := filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "tools")
			home, scratch := filepath.Join(root, "profile"), filepath.Join(root, "scratch")
			mustMkdirAll(t, config, data, programs, home, scratch)
			mustWrite(t, filepath.Join(config, "config.toml"), []byte(`version = 23
[profiles.mistral]
kind = "vibe"
home = "~/profile"

[profiles.mistral.environment]
MISTRAL_API_KEY = { from_secret = "MISTRAL_API_KEY" }
OTHER = "kept"
`), 0o600)
			const secrets = "MISTRAL_API_KEY = \"fixture-pasted-key\"\n"
			mustWrite(t, filepath.Join(config, "secrets.toml"), []byte(secrets), 0o600)
			dotenv := filepath.Join(home, ".env")
			const original = "# existing file\r\nOTHER='first\r\nMISTRAL_API_KEY=inside a value\r\nlast'\r\nexport MISTRAL_API_KEY=fixture-old-key\r\nKEEP=unchanged"
			mustWrite(t, dotenv, []byte(original), 0o644)
			defaultHome := defaultHomeFor(root, core.HarnessKindVibe)
			mustMkdirAll(t, defaultHome)
			sentinel := filepath.Join(defaultHome, ".env")
			mustWrite(t, sentinel, []byte("default-vibe-env"), 0o600)

			kind := core.HarnessKindVibe
			cache, err := core.ManagedHarnessCacheRoot(map[string]string{"HOME": root})
			if err != nil {
				t.Fatal(err)
			}
			install := core.ManagedHarnessInstallDir(cache, kind)
			mustMkdirAll(t, install)
			writeExecutable(t, filepath.Join(install, core.Pin(kind).Entrypoint), vibeLoginBridge)
			mustWrite(t, filepath.Join(install, core.LeaseFile), nil, 0o600)
			manifest, err := json.Marshal(core.ManagedHarnessManifestForInstall(kind, core.Pin(kind).InstallID))
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(install, core.ManifestFile), manifest, 0o600)

			command := isolatedLoginCommand(t, root, config, data, programs,
				"--instance", "vibe-login-test", "login", "--profile", "mistral")
			record := filepath.Join(root, "bridge-home")
			setEnv(command, "TMPDIR", scratch)
			setEnv(command, "VIBE_HOME", defaultHome)
			setEnv(command, "VIBE_AUTH_MECHANISM", "oidc")
			setEnv(command, "MISTRAL_API_KEY", "fixture-process-key")
			// These names are not Vibe configuration; the bridge uses them to
			// write evidence outside the temporary profile.
			setEnv(command, "MJ_TEST_VIBE_PROFILE", home)
			setEnv(command, "MJ_TEST_VIBE_RECORD", record)
			setEnv(command, "MJ_TEST_VIBE_EXPIRY", time.Now().Add(time.Minute).UTC().Format(time.RFC3339))
			setEnv(command, "MJ_TEST_VIBE_SCENARIO", scenario)
			setEnv(command, "MJ_TEST_VIBE_CONFIG", filepath.Join(config, "config.toml"))
			output, err := core.RunBounded(context.Background(), command, 64*1024, 30*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr := string(output.Stdout), string(output.Stderr)
			if strings.Contains(stdout+stderr, "fixture-issued-key") {
				t.Fatal("sign-in output exposed the fixture API key")
			}
			notice := strings.Index(stdout, "already has MISTRAL_API_KEY")
			link := strings.Index(stdout, "https://console.mistral.ai/vibe-login-test")
			if notice < 0 || link <= notice {
				t.Fatalf("expected replacement notice before the browser link, stdout=%q stderr=%q", stdout, stderr)
			}

			expected := original
			if scenario == "complete" {
				if !output.Status.Success() {
					t.Fatalf("sign-in failed: stdout=%q stderr=%q", stdout, stderr)
				}
				expected = strings.Replace(original, "export MISTRAL_API_KEY=fixture-old-key", "MISTRAL_API_KEY='fixture-issued-key'", 1)
				info, err := os.Stat(dotenv)
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("credential permissions: %v, %v", info, err)
				}
			} else {
				expectedError := "sign-in cancelled"
				if scenario == "rekeyed" {
					expected = "MISTRAL_API_KEY=fixture-other-sign-in"
				}
				if scenario == "changed" || scenario == "rekeyed" {
					expectedError = "changed while you were signing in"
				}
				if scenario == "refused" {
					expectedError = "Your current workspace can't be used for Mistral Vibe. Sign in again and select another workspace in the browser, or contact your administrator."
				}
				if output.Status.Success() || !strings.Contains(stderr, expectedError) {
					t.Fatalf("expected %q: stdout=%q stderr=%q", expectedError, stdout, stderr)
				}
			}
			if body, err := os.ReadFile(dotenv); err != nil || string(body) != expected {
				t.Fatalf("profile dotenv did not retain the expected assignments: %v", err)
			}
			// The entry would win over the saved key, so a completed sign-in
			// removes it; any other outcome leaves the profile as it was, or
			// as someone edited it during the sign-in.
			want := "from_secret"
			switch scenario {
			case "complete":
				want = ""
			case "changed":
				want = "fixture-edited-key"
			}
			settings, err := os.ReadFile(filepath.Join(config, "config.toml"))
			if err != nil || !strings.Contains(string(settings), want) || (scenario == "complete" && strings.Contains(string(settings), "MISTRAL_API_KEY")) || !strings.Contains(string(settings), "OTHER") {
				t.Fatalf("profile environment after %s: %v\n%s", scenario, err, settings)
			}
			if body, err := os.ReadFile(filepath.Join(config, "secrets.toml")); err != nil || string(body) != secrets {
				t.Fatalf("secrets.toml was changed: %v", err)
			}
			if body, err := os.ReadFile(sentinel); err != nil || string(body) != "default-vibe-env" {
				t.Fatalf("Vibe's own home was changed: %v", err)
			}
			if entries, err := os.ReadDir(home); err != nil || len(entries) != 1 {
				t.Fatalf("extra files were copied into the profile: %v, %v", entries, err)
			}
			usedHome, err := os.ReadFile(record)
			if err != nil || filepath.Dir(string(usedHome)) != scratch {
				t.Fatalf("bridge did not use an isolated home: %q, %v", usedHome, err)
			}
			if _, err := os.Lstat(string(usedHome)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("temporary Vibe home still exists: %v", err)
			}
		})
	}
}
