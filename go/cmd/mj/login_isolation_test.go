//go:build unix

// Port of mj-cli/tests/login_isolation.rs.
//
// `mj login` must target only the selected profile's home for every harness
// and never clobber the user's default harness home, including when ACP login
// falls back to terminal sign-in in a headless session.

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func isolatedLoginCommand(t testing.TB, root, configDir, dataDir, tools string, args ...string) *exec.Cmd {
	t.Helper()
	command := mjCommand(t, args...)
	setEnv(command, "MJ_DAEMON_OWNER_PID", fmt.Sprint(os.Getpid()))
	setEnv(command, "HOME", root)
	setEnv(command, "XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	setEnv(command, "XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	setEnv(command, "MJ_CONFIG_DIR", configDir)
	setEnv(command, "MJ_DATA_DIR", dataDir)
	setEnv(command, "MJ_DAEMON_CONTAINER", "login-isolation-test")
	setEnv(command, "PATH", tools+":/usr/bin:/bin")
	for _, name := range []string{
		"MJ_INSTANCE", "DISPLAY", "WAYLAND_DISPLAY", "XDG_CACHE_HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "KIMI_CODE_HOME", "GROK_HOME",
		"DSH_ACP_DATA_DIR", "MJ_ANTIGRAVITY_HOME",
	} {
		unsetEnv(command, name)
	}
	return command
}

func defaultHomeFor(root string, kind core.HarnessKind) string {
	if kind.NestedHome() {
		return filepath.Join(root, "xdg-config", kind.ProductLeaf())
	}
	return filepath.Join(root, kind.DefaultHomeLeaf())
}

func profileHomeFor(root string, kind core.HarnessKind) string {
	base := filepath.Join(root, "profiles", kind.ID())
	if kind.NestedHome() {
		return filepath.Join(base, kind.ProductLeaf())
	}
	return base
}

func installFakeManagedAntigravity(t testing.TB, root, script string) {
	t.Helper()
	kind := core.HarnessKindAntigravity
	selected := core.Pin(kind)
	cache, err := core.ManagedHarnessCacheRoot(map[string]string{"HOME": root, "LocalAppData": root})
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(cache, kind)
	agy := filepath.Join(install, selected.Entrypoint)
	mustMkdirAll(t, filepath.Dir(agy))
	mustWrite(t, agy, []byte(script), 0o755)
	// WriteFile applies the umask to a new file; Rust's set_permissions does not.
	if err := os.Chmod(agy, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(install, core.LeaseFile), nil, 0o666)
	manifest, err := json.Marshal(core.ManagedHarnessManifestForInstall(kind, selected.InstallID))
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(install, core.ManifestFile), manifest, 0o666)
}

// writeExecutable writes a regular executable file (not a symlink) at path.
func writeExecutable(t testing.TB, path, script string) {
	t.Helper()
	mustWrite(t, path, []byte(script), 0o755)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestCliLoginTargetsOnlyTheSelectedProfileHomeForEveryHarness(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "mj-config")
	dataDir := filepath.Join(root, "mj-data")
	tools := filepath.Join(root, "tools")
	mustMkdirAll(t, configDir, dataDir, tools)

	// Seed every harness's default home with a sentinel credential so any
	// write to the default home is detected immediately.
	configToml := "version = 23\n\n"
	for _, kind := range core.HarnessKindAll {
		defaultMarker := filepath.Join(defaultHomeFor(root, kind), kind.CredentialFileName())
		mustMkdirAll(t, filepath.Dir(defaultMarker))
		mustWrite(t, defaultMarker, []byte("default-account"), 0o666)

		profileHome := profileHomeFor(root, kind)
		mustMkdirAll(t, profileHome)
		kindToml, err := json.Marshal(kind)
		if err != nil {
			t.Fatal(err)
		}
		configToml += fmt.Sprintf("[profiles.p-%s]\nkind = %s\nhome = \"%s\"\n\n", kind.ID(), kindToml, profileHome)
	}
	mustWrite(t, filepath.Join(configDir, "config.toml"), []byte(configToml), 0o666)

	// Install fake harness executables that write a credential to whichever
	// home directory the harness's own mechanism selects.
	core.InstallFakeCommand(tools, "codex",
		"#!/bin/sh\ntarget=\"${CODEX_HOME:-$HOME/.codex}\"\nmkdir -p \"$target\"\nprintf profile-account > \"$target/auth.json\"\n")
	core.InstallFakeCommand(tools, "claude",
		"#!/bin/sh\ntarget=\"${CLAUDE_CONFIG_DIR:-$HOME/.claude}\"\nmkdir -p \"$target\"\nprintf profile-account > \"$target/.credentials.json\"\n")
	core.InstallFakeCommand(tools, "kimi",
		"#!/bin/sh\ntarget=\"${KIMI_CODE_HOME:-$HOME/.kimi-code}\"\nmkdir -p \"$target/credentials\"\nprintf profile-account > \"$target/credentials/kimi-code.json\"\n")
	core.InstallFakeCommand(tools, "grok",
		"#!/bin/sh\ntarget=\"${GROK_HOME:-$HOME/.grok}\"\nmkdir -p \"$target\"\nprintf profile-account > \"$target/auth.json\"\n")
	core.InstallFakeCommand(tools, "muse",
		"#!/bin/sh\ntarget=\"${XDG_CONFIG_HOME:-$HOME/.config}/muse\"\nmkdir -p \"$target\"\nprintf profile-account > \"$target/auth.json\"\n")
	core.InstallFakeCommand(tools, "opencode",
		"#!/bin/sh\nmkdir -p \"${XDG_CONFIG_HOME:-$HOME/.config}/opencode\"\nprintf '%s\\n' \"$XDG_CONFIG_HOME|$XDG_DATA_HOME\" > \"${XDG_CONFIG_HOME:-$HOME/.config}/opencode/recorded-env\"\n")
	// `locate_in_image` canonicalizes `agy`, which would follow a symlink to
	// `fake-command.sh`; write a regular executable file before spawning `mj`.
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"%s\"; exit 0; fi\ntarget=\"$HOME/.gemini\"\nwhile [ \"$#\" -gt 0 ]; do\n  case \"$1\" in --gemini-dir) shift; target=\"$1\" ;; esac\n  shift\ndone\nmkdir -p \"$target/antigravity-cli\"\nprintf profile-account > \"$target/antigravity-cli/antigravity-oauth-token\"\n", core.AntigravityVersion)
	installFakeManagedAntigravity(t, root, script)
	writeExecutable(t, filepath.Join(tools, "agy"), script)
	// The stand-in records that it ran, so a refusal that happened only after
	// login invoked the CLI cannot pass.
	dshInvoked := filepath.Join(root, "dsh-invoked")
	core.InstallFakeCommand(tools, "dsh",
		fmt.Sprintf("#!/bin/sh\n: > '%s'\necho \"dsh should never be invoked by login\" >&2\nexit 99\n", dshInvoked))
	// Copilot signs in only when its home keeps the login in plain text and
	// no token in the environment stands in for the login.
	core.InstallFakeCommand(tools, "copilot",
		"#!/bin/sh\ntarget=\"${COPILOT_HOME:-$HOME/.copilot}\"\nmkdir -p \"$target\"\n"+
			"if [ -n \"$COPILOT_GITHUB_TOKEN$GH_TOKEN$GITHUB_TOKEN\" ]; then echo 'a token reached copilot login' >&2; exit 3; fi\n"+
			"grep -Eq '\"storeTokenPlaintext\": *true' \"$target/settings.json\" || { echo 'storeTokenPlaintext is unset' >&2; exit 4; }\n"+
			"printf profile-account > \"$target/config.json\"\n")

	for _, kind := range core.HarnessKindAll {
		// A harness that keeps its login outside its home has no login per
		// home to isolate: on a Mac every Claude profile signs in to the one
		// Keychain item, with its home variable unset (#1491).
		if !kind.KeepsLoginInHome(core.HarnessHostCurrent()) {
			continue
		}
		profileID := "p-" + kind.ID()
		output, err := core.RunWithInput(isolatedLoginCommand(t, root, configDir, dataDir, tools,
			"--instance", "login-isolation", "login", "--profile", profileID, "--cli"), nil)
		if err != nil {
			t.Fatal(err)
		}

		if apiKey, ok := kind.APIKeyVariable(); ok {
			if output.Status.Success() {
				t.Fatal("API-key harness login should refuse without invoking its CLI")
			}
			// The refusal names the key the profile authenticates with.
			if !strings.Contains(string(output.Stderr), apiKey) {
				t.Fatalf("%s login refusal lacks %q: %s", kind.ID(), apiKey, output.Stderr)
			}
			if exists(dshInvoked) {
				t.Fatalf("%s login invoked the dsh CLI before refusing", kind.ID())
			}
			continue
		}

		if !output.Status.Success() {
			t.Fatalf("login --cli failed for %s: stdout=%s stderr=%s", kind.ID(), output.Stdout, output.Stderr)
		}

		profileHome := profileHomeFor(root, kind)
		if kind == core.HarnessKindOpenCode {
			recorded, err := os.ReadFile(filepath.Join(profileHome, "recorded-env"))
			if err != nil {
				t.Fatal(err)
			}
			expected := fmt.Sprintf("%s|%s\n", filepath.Dir(profileHome), filepath.Join(profileHome, ".data"))
			if string(recorded) != expected {
				t.Fatalf("recorded environment = %q, want %q", recorded, expected)
			}
		} else {
			marker := filepath.Join(profileHome, kind.CredentialFileName())
			contents, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(contents, []byte("profile-account")) {
				t.Fatalf("profile login did not write to %s for %s", marker, kind.ID())
			}
		}

		defaultMarker := filepath.Join(defaultHomeFor(root, kind), kind.CredentialFileName())
		contents, err := os.ReadFile(defaultMarker)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(contents, []byte("default-account")) {
			t.Fatalf("default home was clobbered for %s", kind.ID())
		}
	}
}

func TestHeadlessAntigravityAcpLoginFallsBackToProfileScopedTerminalLogin(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "mj-config")
	dataDir := filepath.Join(root, "mj-data")
	tools := filepath.Join(root, "tools")
	mustMkdirAll(t, configDir, dataDir, tools)

	defaultHome := defaultHomeFor(root, core.HarnessKindAntigravity)
	defaultMarker := filepath.Join(defaultHome, core.HarnessKindAntigravity.CredentialFileName())
	mustMkdirAll(t, filepath.Dir(defaultMarker))
	mustWrite(t, defaultMarker, []byte("default-account"), 0o666)

	profileHome := profileHomeFor(root, core.HarnessKindAntigravity)
	mustMkdirAll(t, profileHome)
	mustWrite(t, filepath.Join(configDir, "config.toml"),
		[]byte(fmt.Sprintf("version = 23\n\n[profiles.gemini2]\nkind = \"antigravity\"\nhome = \"%s\"\n", profileHome)), 0o666)

	// Fake `agy` (regular executable so `find_command` canonicalization keeps its path) that:
	// - prints the pinned version on `--version`
	// - in `acp --login`: writes the token to `--gemini-dir` (or `$HOME/.gemini`)
	// - in `acp` (no `--login`): rejects `authenticate` with agy's SSH no-browser error
	script := strings.Join([]string{
		`#!/bin/sh`,
		`if [ "$1" = "--version" ]; then`,
		`    echo "` + core.AntigravityVersion + `"`,
		`    exit 0`,
		`fi`,
		`login_mode=0`,
		`target="$HOME/.gemini"`,
		`while [ "$#" -gt 0 ]; do`,
		`    case "$1" in`,
		`        --login) login_mode=1 ;;`,
		`        --gemini-dir) shift; target="$1" ;;`,
		`    esac`,
		`    shift`,
		`done`,
		`if [ "$login_mode" -eq 1 ]; then`,
		`    mkdir -p "$target/antigravity-cli"`,
		`    printf profile-account > "$target/antigravity-cli/antigravity-oauth-token"`,
		`    exit 0`,
		`fi`,
		`while IFS= read -r line; do`,
		`    case "$line" in`,
		`        *'"method":"initialize"'*)`,
		`            printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"authMethods":[{"id":"google-oauth","name":"Sign in with Google"}]}}'`,
		`            ;;`,
		`        *'"method":"authenticate"'*)`,
		`            printf '%s\n' '{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"No browser is available here (this is a remote (SSH) session). Run ` + "`agy acp --login`" + ` in a terminal on this machine, then retry; or use a Gemini API key."}}'`,
		`            ;;`,
		`    esac`,
		`done`,
		``,
	}, "\n")
	installFakeManagedAntigravity(t, root, script)
	writeExecutable(t, filepath.Join(tools, "agy"), script)

	output, err := core.RunWithInput(isolatedLoginCommand(t, root, configDir, dataDir, tools,
		"--instance", "headless-agy", "login", "--profile", "gemini2"), nil)
	if err != nil {
		t.Fatal(err)
	}

	if !output.Status.Success() {
		t.Fatalf("headless antigravity login failed: stdout=%s stderr=%s", output.Stdout, output.Stderr)
	}
	token, err := os.ReadFile(filepath.Join(profileHome, core.HarnessKindAntigravity.CredentialFileName()))
	if err != nil {
		t.Fatalf("missing profile token (%v): stdout=%s stderr=%s", err, output.Stdout, output.Stderr)
	}
	if !bytes.Equal(token, []byte("profile-account")) {
		t.Fatalf("profile token = %q", token)
	}
	kept, err := os.ReadFile(defaultMarker)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(kept, []byte("default-account")) {
		t.Fatalf("default marker = %q", kept)
	}
}

// A failed harness login ends `mj` with the harness's status and output,
// and leaves no crash file: only a crash keeps one.
func TestCliFailedLoginExitsWithItsStatusAndNoCrashFile(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "mj-config")
	dataDir := filepath.Join(root, "mj-data")
	tools := filepath.Join(root, "tools")
	profileHome := profileHomeFor(root, core.HarnessKindCodex)
	mustMkdirAll(t, configDir, dataDir, tools, profileHome)
	mustWrite(t, filepath.Join(configDir, "config.toml"),
		[]byte(fmt.Sprintf("version = 23\n\n[profiles.codex-a]\nkind = \"codex\"\nhome = \"%s\"\n", profileHome)), 0o666)
	core.InstallFakeCommand(tools, "codex", "#!/bin/sh\necho harness-stdout\necho harness-stderr >&2\nexit 23\n")

	output, err := core.RunWithInput(isolatedLoginCommand(t, root, configDir, dataDir, tools,
		"--instance", "login-isolation", "login", "--profile", "codex-a", "--cli"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if code := output.Status.ExitCode(); code != 23 {
		t.Fatalf("exit %d, want 23: stdout=%s stderr=%s", code, output.Stdout, output.Stderr)
	}
	// mj adds no report of its own to the harness's error output.
	if !strings.Contains(string(output.Stdout), "\nharness-stdout\n") || string(output.Stderr) != "harness-stderr\n" {
		t.Fatalf("stdout=%q stderr=%q", output.Stdout, output.Stderr)
	}
	files, err := filepath.Glob(filepath.Join(core.DataLayoutAt(dataDir).LogsDir(), "*.crash"))
	if err != nil || len(files) != 0 {
		t.Fatalf("crash files %v %v", files, err)
	}
}
