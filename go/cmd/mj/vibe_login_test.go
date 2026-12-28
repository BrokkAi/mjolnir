//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
    # The bridge is a child of the subprocess guard. Interrupt the CLI.
    owner=$(ps -p "$PPID" -o ppid= | tr -d " ")
    [ "$owner" -gt 1 ]
    kill -INT "$owner"
    IFS= read -r request || :
    exit 0
fi
if [ "$MJ_TEST_VIBE_SCENARIO" = refused ]; then
    id=$(rpc_id "$request")
    printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"Your current workspace can'\''t be used for Mistral Vibe. Sign in again and select another workspace in the browser, or contact your administrator."}}\n' "$id"
    exit 0
fi
printf 'MISTRAL_API_KEY=fixture-issued-key\nBRIDGE_ONLY=yes\n' > "$VIBE_HOME/.env"
printf '{}\n' > "$VIBE_HOME/auth_mechanism.json"
id=$(rpc_id "$request")
printf '{"jsonrpc":"2.0","id":%s,"result":{"_meta":{"browser-auth-delegated":{"attemptId":"recorded-attempt","status":"completed"}}}}\n' "$id"
`

func TestVibeLoginSavesOnlyTheKeyOrCancelsWithoutChanges(t *testing.T) {
	for _, scenario := range []string{"complete", "cancel", "refused", "dev-default"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			config, data, programs := filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "tools")
			home, scratch := filepath.Join(root, "profile"), filepath.Join(root, "scratch")
			mustMkdirAll(t, config, data, programs, home, scratch)
			const settings = `version = 23
[profiles.mistral]
kind = "vibe"
home = "~/profile"

[profiles.mistral.environment]
MISTRAL_API_KEY = { from_secret = "MISTRAL_API_KEY" }
OTHER = "kept"
`
			mustWrite(t, filepath.Join(config, "config.toml"), []byte(settings), 0o600)
			const secrets = "MISTRAL_API_KEY = \"fixture-pasted-key\"\n"
			mustWrite(t, filepath.Join(config, "secrets.toml"), []byte(secrets), 0o600)
			dotenv := filepath.Join(home, ".env")
			const original = "MISTRAL_API_KEY=fixture-old-key\nKEEP=unchanged\n"
			mustWrite(t, dotenv, []byte(original), 0o600)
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

			args := []string{"login", "--profile", "mistral"}
			if scenario != "dev-default" {
				args = append([]string{"--instance", "vibe-login-test"}, args...)
			}
			command := isolatedLoginCommand(t, root, config, data, programs, args...)
			staging := core.DataLayoutAt(data).StagingDir()
			if scenario == "dev-default" {
				// buildMJ marks the executable as a development build. Mirror
				// the child's home so core resolves the platform's default store.
				unsetEnv(command, "MJ_DATA_DIR")
				t.Setenv("HOME", root)
				t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
				for _, name := range []string{"MJ_DATA_DIR", core.InstanceEnv} {
					t.Setenv(name, "")
					if err := os.Unsetenv(name); err != nil {
						t.Fatal(err)
					}
				}
				staging = core.CurrentDataLayout().Root() + "-dev-staging"
			}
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
			output, err := core.RunBounded(context.Background(), command, 64*1024, 30*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr := string(output.Stdout), string(output.Stderr)
			if strings.Contains(stdout+stderr, "fixture-issued-key") {
				t.Fatal("sign-in output exposed the fixture API key")
			}
			if !strings.Contains(stdout, "https://console.mistral.ai/vibe-login-test") {
				t.Fatalf("no browser link: stdout=%q stderr=%q", stdout, stderr)
			}

			keyFile := core.VibeSignInKeyPath(home)
			files := []string{".env"}
			if scenario == "complete" || scenario == "dev-default" {
				files = append(files, filepath.Base(keyFile))
				if !output.Status.Success() || !strings.Contains(stdout, keyFile) {
					t.Fatalf("sign-in failed: stdout=%q stderr=%q", stdout, stderr)
				}
				if body, err := os.ReadFile(keyFile); err != nil || string(body) != "fixture-issued-key\n" {
					t.Fatalf("the issued key was not saved: %v", err)
				}
				if info, err := os.Stat(keyFile); err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("credential permissions: %v, %v", info, err)
				}
			} else {
				expectedError := "sign-in cancelled"
				if scenario == "refused" {
					expectedError = "Your current workspace can't be used for Mistral Vibe. Sign in again and select another workspace in the browser, or contact your administrator."
				}
				if output.Status.Success() || !strings.Contains(stderr, expectedError) {
					t.Fatalf("expected %q: stdout=%q stderr=%q", expectedError, stdout, stderr)
				}
			}
			// Whatever the outcome, no file a person keeps a key in changes.
			for path, expected := range map[string]string{
				dotenv:                                original,
				filepath.Join(config, "config.toml"):  settings,
				filepath.Join(config, "secrets.toml"): secrets,
				sentinel:                              "default-vibe-env",
			} {
				if body, err := os.ReadFile(path); err != nil || string(body) != expected {
					t.Fatalf("%s was changed: %v", path, err)
				}
			}
			entries, err := os.ReadDir(home)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			if !slices.Equal(names, files) {
				t.Fatalf("profile home holds %v, expected %v", names, files)
			}
			usedHome, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			stage := filepath.Dir(string(usedHome))
			if filepath.Dir(stage) != staging || !strings.HasPrefix(filepath.Base(stage), "p") || filepath.Base(string(usedHome)) != "data" {
				t.Fatalf("bridge used %q, expected %s/p.../data", usedHome, staging)
			}
			if _, err := os.Lstat(string(usedHome)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("temporary Vibe home still exists: %v", err)
			}
			if scenario == "dev-default" {
				// The CLI writes its own diagnostic log before dispatching login.
				if _, err := os.Lstat(core.CurrentDataLayout().StagingDir()); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("expected no staging in the default store, got %v", err)
				}
			}
		})
	}
}
