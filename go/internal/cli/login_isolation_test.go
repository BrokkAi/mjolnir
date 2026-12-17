// Port of mj-cli/tests/login_isolation.rs: `mj login` must target only the
// selected profile's home for every harness and never clobber the user's
// default harness home, including when ACP login falls back to terminal
// sign-in in a headless session.
//
// Rust runs the built `mj` binary for every login; this runs the same command
// lines through the parser and the command, in a child process with its own
// environment (the fixture is written by the parent, so the child starts from
// exactly what the Rust test leaves for its `mj`).

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// loginIsolationRoot is the temporary directory the isolated child finds its
// fixture in.
const loginIsolationRoot = "MJ_TEST_LOGIN_ISOLATION_ROOT"

// isolatedLoginEnvironment is `isolated_login_command`'s environment for the
// child.
func isolatedLoginEnvironment(environment []string, root string) []string {
	removed := map[string]bool{
		"MJ_INSTANCE": true, "DISPLAY": true, "WAYLAND_DISPLAY": true, "CODEX_HOME": true,
		"CLAUDE_CONFIG_DIR": true, "KIMI_CODE_HOME": true, "GROK_HOME": true,
		"DSH_ACP_DATA_DIR": true, "MJ_ANTIGRAVITY_HOME": true,
		// The managed harness cache follows HOME, as the fixture expects.
		"XDG_CACHE_HOME": true,
	}
	set := map[string]string{
		"MJ_DAEMON_OWNER_PID": strconv.Itoa(os.Getpid()),
		"HOME":                root,
		"XDG_CONFIG_HOME":     filepath.Join(root, "xdg-config"),
		"XDG_DATA_HOME":       filepath.Join(root, "xdg-data"),
		"MJ_CONFIG_DIR":       filepath.Join(root, "mj-config"),
		"MJ_DATA_DIR":         filepath.Join(root, "mj-data"),
		"MJ_DAEMON_CONTAINER": "login-isolation-test",
		"PATH":                filepath.Join(root, "tools") + string(os.PathListSeparator) + loginIsolationSystemPath(),
		loginIsolationRoot:    root,
	}
	if runtime.GOOS == "windows" {
		// Windows finds a home in these, not in HOME.
		set["USERPROFILE"] = root
		set["LOCALAPPDATA"] = root
		set["APPDATA"] = root
	}
	var result []string
	for _, entry := range environment {
		name, _, _ := strings.Cut(entry, "=")
		if _, replaced := set[name]; replaced || removed[name] {
			continue
		}
		result = append(result, entry)
	}
	for name, value := range set {
		result = append(result, name+"="+value)
	}
	return result
}

// loginIsolationSystemPath is what follows the fake tools on the child's PATH:
// the system's own programs and nothing a host may have installed.
func loginIsolationSystemPath() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("SystemRoot"), "System32")
	}
	return "/usr/bin:/bin"
}

func loginIsolationDefaultHome(root string, kind core.HarnessKind) string {
	if kind.NestedHome() {
		return filepath.Join(root, "xdg-config", kind.ProductLeaf())
	}
	return filepath.Join(root, kind.DefaultHomeLeaf())
}

func loginIsolationProfileHome(root string, kind core.HarnessKind) string {
	base := filepath.Join(root, "profiles", kind.ID())
	if kind.NestedHome() {
		return filepath.Join(base, kind.ProductLeaf())
	}
	return base
}

func loginIsolationMkdirAll(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func loginIsolationWrite(t *testing.T, path string, contents []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, contents, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// loginIsolationInstallExecutable puts a fake program in directory. Unix
// gets a regular executable file: locate_in_image canonicalizes `agy`, which
// would follow a symlink to the fake command dispatcher. Windows starts only
// executables, so there it is the launcher InstallFakeCommand builds, a real
// file whose canonical path is its own.
func loginIsolationInstallExecutable(t *testing.T, directory string, program string, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		core.InstallFakeCommand(directory, program, script)
		return
	}
	loginIsolationWrite(t, filepath.Join(directory, program), []byte(script), 0o755)
}

// loginIsolationFakeManaged is `install_fake_managed_antigravity`, for any
// harness whose pinned CLI is one executable.
func loginIsolationFakeManaged(t *testing.T, root string, kind core.HarnessKind, script string) {
	t.Helper()
	selected := core.Pin(kind)
	cache, err := core.ManagedHarnessCacheRoot(map[string]string{"HOME": root, "LocalAppData": root})
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(cache, kind)
	entrypoint := filepath.Join(install, selected.Entrypoint)
	loginIsolationMkdirAll(t, filepath.Dir(entrypoint))
	loginIsolationInstallExecutable(t, filepath.Dir(entrypoint), filepath.Base(entrypoint), script)
	loginIsolationWrite(t, filepath.Join(install, core.LeaseFile), nil, 0o644)
	manifest, err := json.Marshal(core.ManagedHarnessManifestForInstall(kind, selected.InstallID))
	if err != nil {
		t.Fatal(err)
	}
	loginIsolationWrite(t, filepath.Join(install, core.ManifestFile), manifest, 0o644)
}

// loginIsolationRun is one `mj --instance NAME login ...` in the child, with
// standard input at /dev/null: whether the command succeeded, and what it
// wrote or said.
func loginIsolationRun(t *testing.T, arguments ...string) (string, error) {
	t.Helper()
	parsed, err := parseCommandLine(arguments)
	if err != nil {
		t.Fatalf("%q: %v", arguments, err)
	}
	if err := core.ApplyInstanceFlag(parsed.instance); err != nil {
		t.Fatalf("%q: %v", arguments, err)
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	savedStdin := os.Stdin
	os.Stdin = null
	defer func() { os.Stdin = savedStdin }()
	var runErr error
	stdout := captureStdout(t, func() error {
		runErr = runCommand(context.Background(), parsed.command, parsed.workspace, parsed.noSplash, nil, DaemonHooks{})
		return nil
	})
	return stdout, runErr
}

func TestCliLoginTargetsOnlyTheSelectedProfileHomeForEveryHarness(t *testing.T) {
	if rerunInIsolatedChildWith(t, "MJ_TEST_LOGIN_ISOLATION", func(command *exec.Cmd, root string) {
		command.Env = isolatedLoginEnvironment(command.Env, root)
		configDir := filepath.Join(root, "mj-config")
		dataDir := filepath.Join(root, "mj-data")
		tools := filepath.Join(root, "tools")
		loginIsolationMkdirAll(t, configDir, dataDir, tools)

		// Seed every harness's default home with a sentinel credential so
		// any write to the default home is detected immediately.
		configTOML := "version = 23\n\n"
		for _, kind := range core.HarnessKindAll {
			defaultMarker := filepath.Join(loginIsolationDefaultHome(root, kind), kind.CredentialFileName())
			loginIsolationMkdirAll(t, filepath.Dir(defaultMarker))
			loginIsolationWrite(t, defaultMarker, []byte("default-account"), 0o644)

			profileHome := loginIsolationProfileHome(root, kind)
			loginIsolationMkdirAll(t, profileHome)
			kindTOML, err := json.Marshal(kind)
			if err != nil {
				t.Fatal(err)
			}
			configTOML += fmt.Sprintf("[profiles.p-%s]\nkind = %s\nhome = %q\n\n", kind.ID(), kindTOML, profileHome)
		}
		loginIsolationWrite(t, filepath.Join(configDir, "config.toml"), []byte(configTOML), 0o644)

		// Install fake harness executables that write a credential to
		// whichever home directory the harness's own mechanism selects.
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
		// `locate_in_image` canonicalizes `agy`, which would follow a symlink
		// to the fake command dispatcher; write a regular executable file
		// before running `mj`.
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"%s\"; exit 0; fi\ntarget=\"$HOME/.gemini\"\nwhile [ \"$#\" -gt 0 ]; do\n  case \"$1\" in --gemini-dir) shift; target=\"$1\" ;; esac\n  shift\ndone\nmkdir -p \"$target/antigravity-cli\"\nprintf profile-account > \"$target/antigravity-cli/antigravity-oauth-token\"\n", core.AntigravityVersion)
		loginIsolationFakeManaged(t, root, core.HarnessKindAntigravity, script)
		loginIsolationInstallExecutable(t, tools, "agy", script)
		core.InstallFakeCommand(tools, "dsh",
			"#!/bin/sh\necho \"dsh should never be invoked by login\" >&2\nexit 99\n")
		// Copilot signs in only when its home keeps the login in plain text
		// and no token in the environment stands in for the login.
		command.Env = append(command.Env, "COPILOT_GITHUB_TOKEN=ambient-token", "GH_TOKEN=ambient-token")
		loginIsolationWrite(t, filepath.Join(loginIsolationProfileHome(root, core.HarnessKindCopilot), "settings.json"),
			[]byte("// the person's own setting\n{\"beep\": false}\n"), 0o644)
		copilot := func(account string) string {
			return "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'GitHub Copilot CLI " + core.CopilotVersion + ".'; exit 0; fi\n" +
				"target=\"${COPILOT_HOME:-$HOME/.copilot}\"\nmkdir -p \"$target\"\n" +
				"if [ -n \"$COPILOT_GITHUB_TOKEN$GH_TOKEN$GITHUB_TOKEN\" ]; then echo 'a token reached copilot login' >&2; exit 3; fi\n" +
				"grep -Eq '\"storeTokenPlaintext\": *true' \"$target/settings.json\" || { echo 'storeTokenPlaintext is unset' >&2; exit 4; }\n" +
				"printf " + account + " > \"$target/config.json\"\n"
		}
		// On Unix `mj login` signs in with the pinned Copilot CLI, never one
		// on PATH; Windows signs every harness in with the one on PATH.
		loginIsolationFakeManaged(t, root, core.HarnessKindCopilot, copilot("profile-account"))
		if runtime.GOOS == "windows" {
			core.InstallFakeCommand(tools, "copilot", copilot("profile-account"))
		} else {
			core.InstallFakeCommand(tools, "copilot", copilot("ambient-copilot"))
		}
	}) {
		return
	}
	root := os.Getenv(loginIsolationRoot)
	for _, kind := range core.HarnessKindAll {
		// A harness that keeps its login outside its home has no login per
		// home to isolate: on a Mac every Claude profile signs in to the one
		// Keychain item, with its home variable unset (#1491).
		if !kind.KeepsLoginInHome(core.HarnessHostCurrent()) {
			continue
		}
		profileID := "p-" + kind.ID()
		stdout, err := loginIsolationRun(t, "--instance", "login-isolation", "login", "--profile", profileID, "--cli")

		if kind == core.HarnessKindDsh || kind == core.HarnessKindMcode {
			if err == nil {
				t.Fatalf("API-key harness login should refuse without invoking its CLI (%s): stdout=%s", kind.ID(), stdout)
			}
			continue
		}

		if err != nil {
			t.Fatalf("login --cli failed for %s: %v\nstdout=%s", kind.ID(), err, stdout)
		}

		profileHome := loginIsolationProfileHome(root, kind)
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
			if string(contents) != "profile-account" {
				t.Fatalf("profile login did not write to %s for %s: %q", marker, kind.ID(), contents)
			}
		}

		if kind == core.HarnessKindCopilot {
			settings, err := os.ReadFile(filepath.Join(profileHome, "settings.json"))
			if err != nil || !strings.Contains(string(settings), "// the person's own setting") {
				t.Fatalf("Copilot settings lost the person's comment: %q %v", settings, err)
			}
		}

		defaultMarker := filepath.Join(loginIsolationDefaultHome(root, kind), kind.CredentialFileName())
		contents, err := os.ReadFile(defaultMarker)
		if err != nil {
			t.Fatal(err)
		}
		if string(contents) != "default-account" {
			t.Fatalf("default home was clobbered for %s: %q", kind.ID(), contents)
		}
	}
}

func TestHeadlessAntigravityAcpLoginFallsBackToProfileScopedTerminalLogin(t *testing.T) {
	if rerunInIsolatedChildWith(t, "MJ_TEST_LOGIN_ISOLATION_HEADLESS", func(command *exec.Cmd, root string) {
		command.Env = isolatedLoginEnvironment(command.Env, root)
		configDir := filepath.Join(root, "mj-config")
		dataDir := filepath.Join(root, "mj-data")
		tools := filepath.Join(root, "tools")
		loginIsolationMkdirAll(t, configDir, dataDir, tools)

		defaultMarker := filepath.Join(loginIsolationDefaultHome(root, core.HarnessKindAntigravity), core.HarnessKindAntigravity.CredentialFileName())
		loginIsolationMkdirAll(t, filepath.Dir(defaultMarker))
		loginIsolationWrite(t, defaultMarker, []byte("default-account"), 0o644)

		profileHome := loginIsolationProfileHome(root, core.HarnessKindAntigravity)
		loginIsolationMkdirAll(t, profileHome)
		loginIsolationWrite(t, filepath.Join(configDir, "config.toml"),
			[]byte(fmt.Sprintf("version = 23\n\n[profiles.gemini2]\nkind = \"antigravity\"\nhome = %q\n", profileHome)), 0o644)

		// Fake `agy` (regular executable so `find_command` canonicalization
		// keeps its path) that:
		// - prints the pinned version on `--version`
		// - in `acp --login`: writes the token to `--gemini-dir` (or `$HOME/.gemini`)
		// - in `acp` (no `--login`): rejects `authenticate` with agy's SSH no-browser error
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then
    echo "%s"
    exit 0
fi
login_mode=0
target="$HOME/.gemini"
while [ "$#" -gt 0 ]; do
    case "$1" in
        --login) login_mode=1 ;;
        --gemini-dir) shift; target="$1" ;;
    esac
    shift
done
if [ "$login_mode" -eq 1 ]; then
    mkdir -p "$target/antigravity-cli"
    printf profile-account > "$target/antigravity-cli/antigravity-oauth-token"
    exit 0
fi
while IFS= read -r line; do
    case "$line" in
        *'"method":"initialize"'*)
            printf '%%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"authMethods":[{"id":"google-oauth","name":"Sign in with Google"}]}}'
            ;;
        *'"method":"authenticate"'*)
            printf '%%s\n' '{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"No browser is available here (this is a remote (SSH) session). Run `+"`agy acp --login`"+` in a terminal on this machine, then retry; or use a Gemini API key."}}'
            ;;
    esac
done
`, core.AntigravityVersion)
		loginIsolationFakeManaged(t, root, core.HarnessKindAntigravity, script)
		loginIsolationInstallExecutable(t, tools, "agy", script)
	}) {
		return
	}
	root := os.Getenv(loginIsolationRoot)
	stdout, err := loginIsolationRun(t, "--instance", "headless-agy", "login", "--profile", "gemini2")
	if err != nil {
		t.Fatalf("headless antigravity login failed: %v\nstdout=%s", err, stdout)
	}
	profileHome := loginIsolationProfileHome(root, core.HarnessKindAntigravity)
	token, err := os.ReadFile(filepath.Join(profileHome, core.HarnessKindAntigravity.CredentialFileName()))
	if err != nil {
		t.Fatalf("missing profile token (%v): stdout=%s", err, stdout)
	}
	if string(token) != "profile-account" {
		t.Fatalf("profile token = %q", token)
	}
	defaultMarker := filepath.Join(loginIsolationDefaultHome(root, core.HarnessKindAntigravity), core.HarnessKindAntigravity.CredentialFileName())
	contents, err := os.ReadFile(defaultMarker)
	if err != nil {
		t.Fatal(err)
	}
	if string(contents) != "default-account" {
		t.Fatalf("default home was clobbered: %q", contents)
	}
}
