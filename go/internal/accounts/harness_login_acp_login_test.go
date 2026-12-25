//go:build unix

// Port of the tests in mj-accounts/src/harness_login/acp_login.rs.

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// acpLoginTestLock serializes the sign-in tests that share the process-wide
// SIGINT handling.
var acpLoginTestLock sync.Mutex

func acpWriteScript(directory, name, body string) string {
	core.InstallFakeCommand(directory, name, body)
	return filepath.Join(directory, name)
}

func acpHome(directory string) map[string]string {
	return map[string]string{
		"HOME":            directory,
		"XDG_CONFIG_HOME": filepath.Join(directory, ".config"),
		"XDG_DATA_HOME":   filepath.Join(directory, ".local", "share"),
		"PATH":            os.Getenv("PATH"),
		"DISPLAY":         ":0",
	}
}

// acpWriteTools installs `node`, `npm` and `npx` stand-ins that report the
// versions the managed installation expects.
func acpWriteTools(tools string) {
	for _, name := range []string{"node", "npm", "npx"} {
		body := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 11.6.2; fi\n"
		if name == "node" {
			body = "#!/bin/sh\nprintf '%s\\n' " + core.PosixQuote(fmt.Sprintf(`{"version":"v%s","execPath":%q}`, core.NodeVersion, filepath.Join(tools, "node"))) + "\n"
		}
		acpWriteScript(tools, name, body)
	}
}

func acpWriteManifest(t *testing.T, install string, kind core.HarnessKind) {
	t.Helper()
	manifest, err := json.MarshalIndent(core.ManagedHarnessManifestForHarness(kind), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWrite(filepath.Join(install, core.ManifestFile), manifest); err != nil {
		t.Fatal(err)
	}
}

func TestPinnedCLIComesFromTheSameManagedInstallAsTheBridge(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	root := t.TempDir()
	tools := filepath.Join(root, "tools")
	if err := os.MkdirAll(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	acpWriteTools(tools)
	xdgCache := filepath.Join(root, "cache")
	cacheRoot, err := core.ManagedHarnessCacheRoot(map[string]string{"XDG_CACHE_HOME": xdgCache, "HOME": root, "LocalAppData": xdgCache})
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(cacheRoot, core.HarnessKindClaude)
	bin := filepath.Join(install, "node_modules", ".bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	bridge := acpWriteScript(bin, "claude-agent-acp", "#!/bin/sh\nexit 0\n")
	cli := acpWriteScript(bin, "claude", "#!/bin/sh\necho pinned-claude\n")
	acpWriteManifest(t, install, core.HarnessKindClaude)
	environment := acpHome(root)
	environment["PATH"] = tools + ":/usr/bin:/bin"
	environment["XDG_CACHE_HOME"] = xdgCache
	profile := core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(root, "claude-profile"))
	profile.Environment = core.EnvironmentFromMap(environment)
	if err := os.MkdirAll(profile.Home, 0o777); err != nil {
		t.Fatal(err)
	}

	pinned, err := locatePinnedCLI(t.Context(), &profile)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.release()

	if pinned.Command != cli {
		t.Fatalf("command = %q", pinned.Command)
	}
	if !slices.Contains(strings.Split(pinned.Environment["PATH"], ":"), tools) {
		t.Fatalf("PATH = %q", pinned.Environment["PATH"])
	}
	if _, err := os.Lstat(bridge); err != nil {
		t.Fatal(err)
	}
}

// `mj login --setup-token` confirms the minted token with `claude auth
// status`. Claude Code 2.1.354 sends ANTHROPIC_API_KEY, its file descriptor
// or ANTHROPIC_AUTH_TOKEN instead of CLAUDE_CODE_OAUTH_TOKEN, and reports
// ANTHROPIC_AUTH_TOKEN as "oauth_token", so the check must run with the
// minted token as the only credential, whatever this process exports
// (#2844). A status that names no method confirms nothing.
func TestTheSetupTokenCheckSeesOnlyTheMintedToken(t *testing.T) {
	const minted = "sk-ant-oat01-minted"
	for _, exported := range core.ClaudeEnvironmentLoginVariables {
		t.Run(exported, func(t *testing.T) {
			profile, used := setupTokenFixture(t, minted, `{"loggedIn":true,"authMethod":"%s"}`)
			t.Setenv(exported, "sk-ant-oat01-exported")

			if err := storeClaudeSetupToken(t.Context(), io.Discard, "claude", profile, nil); err != nil {
				t.Fatal(err)
			}
			if sent, err := os.ReadFile(used); err != nil || strings.TrimSpace(string(sent)) != minted {
				t.Fatalf("the check authenticated with %q (%v)", sent, err)
			}
		})
	}
	// A credential the profile sets reaches its sessions beside the stored
	// token and goes ahead of it. The token is still stored and checked, and
	// the login names the credential instead of saying sessions use the token.
	for _, configured := range core.ClaudeTokenVariables {
		t.Run("profile sets "+configured, func(t *testing.T) {
			profile, used := setupTokenFixture(t, minted, `{"loggedIn":true,"authMethod":"%s"}`)
			setProfileVariable(profile, configured, "sk-ant-oat01-configured")
			var out strings.Builder

			if err := storeClaudeSetupToken(t.Context(), &out, "claude", profile, nil); err != nil {
				t.Fatal(err)
			}
			if sent, err := os.ReadFile(used); err != nil || strings.TrimSpace(string(sent)) != minted {
				t.Fatalf("the check authenticated with %q (%v)", sent, err)
			}
			if stored, ok, err := core.ReadClaudeOauthToken(core.ClaudeOauthTokenPath("claude")); err != nil || !ok || stored != minted {
				t.Fatalf("stored %q, %t, %v", stored, ok, err)
			}
			notice := "Sessions of this profile have " + configured + " set, which goes ahead of the stored token; this login left it unchanged."
			if !strings.Contains(out.String(), notice) || strings.Contains(out.String(), "New and resumed sessions") {
				t.Fatalf("the login said:\n%s", out.String())
			}
		})
	}
	// A blank profile entry clears the variable, so this process's value
	// does not reach the check either.
	t.Run("profile clears ANTHROPIC_API_KEY", func(t *testing.T) {
		profile, used := setupTokenFixture(t, minted, `{"loggedIn":true,"authMethod":"%s"}`)
		setProfileVariable(profile, "ANTHROPIC_API_KEY", "")
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api03-exported")

		if err := storeClaudeSetupToken(t.Context(), io.Discard, "claude", profile, nil); err != nil {
			t.Fatal(err)
		}
		if sent, err := os.ReadFile(used); err != nil || strings.TrimSpace(string(sent)) != minted {
			t.Fatalf("the check authenticated with %q (%v)", sent, err)
		}
	})
	t.Run("no method reported", func(t *testing.T) {
		profile, _ := setupTokenFixture(t, minted, `{"loggedIn":true}`)

		err := storeClaudeSetupToken(t.Context(), io.Discard, "claude", profile, nil)

		if err == nil || !strings.Contains(err.Error(), "did not say which credential it used") {
			t.Fatalf("a status without a method was accepted: %v", err)
		}
	})
}

// `mj login --setup-token` checks that the token can be stored before it
// starts the interactive sign-in, so a path the write would refuse does not
// cost the user a sign-in and a thrown-away token (#2892). A file already
// there, readable or not, is replaced.
func TestTheSetupTokenLoginChecksTheTokenPathBeforeSignIn(t *testing.T) {
	const minted = "sk-ant-oat01-minted"
	blocked := []struct {
		name  string
		block func(t *testing.T, path string)
		cause string
		// at is the path the refusal names.
		at func(path string) string
	}{
		{"directory", func(t *testing.T, path string) {
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}, "is a directory", filepath.Clean},
		{"symbolic link", func(t *testing.T, path string) {
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.WriteFile(elsewhere, []byte("keep\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			symlinkAt(t, elsewhere, path)
		}, "is a symbolic link", filepath.Clean},
		{"dangling symbolic link", func(t *testing.T, path string) {
			symlinkAt(t, filepath.Join(t.TempDir(), "missing"), path)
		}, "is a symbolic link", filepath.Clean},
		{"file in place of the profile directory", func(t *testing.T, path string) {
			if err := os.MkdirAll(filepath.Dir(filepath.Dir(path)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Dir(path), []byte("not a directory\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "not a directory", filepath.Dir},
	}
	for _, test := range blocked {
		t.Run(test.name, func(t *testing.T) {
			profile, used := setupTokenFixture(t, minted, `{"loggedIn":true,"authMethod":"%s"}`)
			path := core.ClaudeOauthTokenPath("claude")
			test.block(t, path)

			err := storeClaudeSetupToken(t.Context(), io.Discard, "claude", profile, nil)

			if ran, err := os.ReadFile(filepath.Join(filepath.Dir(used), "ran")); err == nil || !os.IsNotExist(err) {
				t.Errorf("claude ran %q before the path was checked (%v)", ran, err)
			}
			if blocker := test.at(path); err == nil || !strings.Contains(err.Error(), blocker) || !strings.Contains(err.Error(), test.cause) {
				t.Errorf("the login said %v, not that %s %s", err, blocker, test.cause)
			}
		})
	}
	replaceable := []struct {
		name  string
		place func(t *testing.T, path string)
	}{
		{"absent", func(*testing.T, string) {}},
		{"file with no valid token", func(t *testing.T, path string) {
			writeTokenFixture(t, path, "not a token\n", 0o600)
		}},
		{"unreadable file", func(t *testing.T, path string) {
			writeTokenFixture(t, path, "sk-ant-oat01-old\n", 0o000)
		}},
	}
	for _, test := range replaceable {
		t.Run(test.name, func(t *testing.T) {
			profile, _ := setupTokenFixture(t, minted, `{"loggedIn":true,"authMethod":"%s"}`)
			path := core.ClaudeOauthTokenPath("claude")
			test.place(t, path)

			if err := storeClaudeSetupToken(t.Context(), io.Discard, "claude", profile, nil); err != nil {
				t.Fatal(err)
			}
			if stored, ok, err := core.ReadClaudeOauthToken(path); err != nil || !ok || stored != minted {
				t.Fatalf("stored %q, %t, %v", stored, ok, err)
			}
		})
	}
}

// A profile directory that refuses new files fails the write's first step,
// so the login stops before sign-in there too. Root creates files anyway, so
// as root the test runs again as nobody.
func TestTheSetupTokenLoginChecksTheTokenDirectoryAcceptsFilesBeforeSignIn(t *testing.T) {
	if os.Geteuid() == 0 && os.Getenv("MJ_TEST_UNPRIVILEGED") == "" {
		rerunAsNobody(t)
		return
	}
	profile, used := setupTokenFixture(t, "sk-ant-oat01-minted", `{"loggedIn":true,"authMethod":"%s"}`)
	path := core.ClaudeOauthTokenPath("claude")
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) })

	err := storeClaudeSetupToken(t.Context(), io.Discard, "claude", profile, nil)

	if ran, err := os.ReadFile(filepath.Join(filepath.Dir(used), "ran")); err == nil || !os.IsNotExist(err) {
		t.Errorf("claude ran %q before the directory was checked (%v)", ran, err)
	}
	if err == nil || !strings.Contains(err.Error(), directory+" does not accept new files") || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("the login said %v, not that %s does not accept new files", err, directory)
	}
	if entries, err := os.ReadDir(directory); err != nil || len(entries) != 0 {
		t.Errorf("the directory holds %v (%v)", entries, err)
	}
}

// rerunAsNobody runs the calling test in a copy of this test binary as user
// 65534, with a home and a temporary directory that user can write. That user
// must be able to read the checkout.
func rerunAsNobody(t *testing.T) {
	t.Helper()
	directory, err := os.MkdirTemp("", "accounts-nobody-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(directory, "test")
	if err := os.WriteFile(binary, body, 0o755); err != nil {
		t.Fatal(err)
	}
	// The process umask may strip the modes WriteFile was given.
	if err := os.Chmod(binary, 0o755); err != nil {
		t.Fatal(err)
	}
	home, temporary := filepath.Join(directory, "home"), filepath.Join(directory, "tmp")
	for _, path := range []string{home, temporary} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(path, 65534, 65534); err != nil {
			t.Fatal(err)
		}
	}
	// The fake commands find their checked-in dispatcher from the working
	// directory, so nobody has to be able to read this checkout.
	checkout, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, "-test.run=^"+t.Name()+"$", "-test.v", "-test.count=1")
	command.Dir = checkout
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	command.Env = append(os.Environ(), "MJ_TEST_UNPRIVILEGED=1", "HOME="+home, "TMPDIR="+temporary)
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s%s", output.Stdout, output.Stderr)
	if !output.Status.Success() || !strings.Contains(string(output.Stdout), "--- PASS: "+t.Name()) {
		t.Fatalf("as nobody: %v", output.Status)
	}
}

func symlinkAt(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func writeTokenFixture(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func setProfileVariable(profile *core.HarnessProfile, name, value string) {
	environment := maps.Clone(profile.Environment.Resolved(core.ThisMachineOS()))
	environment[name] = value
	profile.Environment = core.EnvironmentFromMap(environment)
}

// setupTokenFixture is a Claude profile whose managed Claude Code mints
// minted, then answers `auth status` with report (a format for the method)
// and writes the credential it would send to the returned file. Each run
// appends its subcommand to `ran` beside that file. It follows
// the precedence Claude Code 2.1.354 showed when its requests went to a
// local listener.
func setupTokenFixture(t *testing.T, minted, report string) (*core.HarnessProfile, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("MJ_CONFIG_DIR", filepath.Join(root, "config"))
	tools := filepath.Join(root, "tools")
	if err := os.MkdirAll(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	acpWriteTools(tools)
	xdgCache := filepath.Join(root, "cache")
	cacheRoot, err := core.ManagedHarnessCacheRoot(map[string]string{"XDG_CACHE_HOME": xdgCache, "HOME": root, "LocalAppData": xdgCache})
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(cacheRoot, core.HarnessKindClaude)
	bin := filepath.Join(install, "node_modules", ".bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		t.Fatal(err)
	}
	acpWriteScript(bin, "claude-agent-acp", "#!/bin/sh\nexit 0\n")
	used := filepath.Join(root, "used")
	acpWriteScript(bin, "claude", fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$1" >> %s
case "$1" in
setup-token) printf 'Store this token:\n%%s\n' %s ;;
auth)
	if [ -n "$ANTHROPIC_API_KEY" ]; then sent="x-api-key $ANTHROPIC_API_KEY"; method=api_key
	elif [ -n "$CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR" ]; then sent="x-api-key from a descriptor"; method=api_key
	elif [ -n "$ANTHROPIC_AUTH_TOKEN" ]; then sent="$ANTHROPIC_AUTH_TOKEN"; method=oauth_token
	elif [ -n "$CLAUDE_CODE_OAUTH_TOKEN" ]; then sent="$CLAUDE_CODE_OAUTH_TOKEN"; method=oauth_token
	elif [ -n "$CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR" ]; then sent="a token from a descriptor"; method=oauth_token
	else printf '{"loggedIn":false,"authMethod":"none"}'; exit 1
	fi
	printf '%%s\n' "$sent" > %s
	printf '%s' "$method" ;;
esac
`, core.PosixQuote(filepath.Join(root, "ran")), core.PosixQuote(minted), core.PosixQuote(used), report))
	acpWriteManifest(t, install, core.HarnessKindClaude)
	environment := acpHome(root)
	environment["PATH"] = tools + ":/usr/bin:/bin"
	environment["XDG_CACHE_HOME"] = xdgCache
	profile := core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join(root, "claude-profile"))
	profile.Environment = core.EnvironmentFromMap(environment)
	return &profile, used
}

// Hard-won: #1452: interactive sign-in started the account login-shell
// probe, so a slow shell spent its startup budget before every login.
func TestSignInUsesTheTerminalEnvironmentWithoutStartingTheAccountShell(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	directory := t.TempDir()
	slowShell := acpWriteScript(directory, "slow-login-shell", "#!/bin/sh\nsleep 30\n")
	ambientHome := filepath.Join(directory, "ambient-home")
	if err := os.Mkdir(ambientHome, 0o777); err != nil {
		t.Fatal(err)
	}
	// DSH is managed too: provide its install and Node tools so this
	// shell-startup regression never waits for downloads or npm installs.
	tools := filepath.Join(directory, "tools")
	if err := os.Mkdir(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	acpWriteTools(tools)
	cache := filepath.Join(directory, "cache")
	cacheRoot, err := core.ManagedHarnessCacheRoot(map[string]string{"XDG_CACHE_HOME": cache, "HOME": ambientHome, "LocalAppData": cache})
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(cacheRoot, core.HarnessKindDsh)
	selected := core.Pin(core.HarnessKindDsh)
	bridge := filepath.Join(install, selected.Entrypoint)
	if err := os.MkdirAll(filepath.Dir(bridge), 0o777); err != nil {
		t.Fatal(err)
	}
	acpWriteScript(filepath.Dir(bridge), filepath.Base(bridge), "#!/bin/sh\nexit 0\n")
	manifest, err := core.SerdeJSONPretty(core.ManagedHarnessManifestForHarness(core.HarnessKindDsh))
	if err != nil {
		t.Fatal(err)
	}
	if err := core.AtomicWrite(filepath.Join(install, core.ManifestFile), manifest); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestSignInEnvironmentChild$", "-test.v")
	command.Env = append(os.Environ(),
		targets.IncludeIgnoredEnv+"=1",
		"MJ_TEST_SIGNIN_ROOT="+directory,
		"MJ_TEST_ACCOUNT_SHELL="+slowShell,
		"MJ_TEST_AMBIENT_VALUE=kept",
		"PATH="+tools+":/usr/bin:/bin",
		"XDG_CACHE_HOME="+cache,
		"HOME="+ambientHome,
	)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	output, err := core.RunCapturingStdoutCancellable(ctx, command)
	if ctx.Err() != nil {
		t.Fatal("interactive sign-in must not wait for the account login shell")
	}
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stdout)
	}
}

// TestSignInEnvironmentChild is the subprocess fixture for interactive
// sign-in environment handling (Rust: an #[ignore] test run with
// --ignored).
func TestSignInEnvironmentChild(t *testing.T) {
	if os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip("subprocess fixture for interactive sign-in environment handling")
	}
	core.EnableTestHooks()
	root := os.Getenv("MJ_TEST_SIGNIN_ROOT")
	profile := core.NewHarnessProfile(core.HarnessKindDsh, filepath.Join(root, "profile"))
	located, environment, err := locatedLogin(t.Context(), &profile)
	if err != nil {
		t.Fatal(err)
	}
	if located.Managed != nil {
		defer located.Managed.Release()
	}
	if got, ok := environment["MJ_TEST_AMBIENT_VALUE"]; !ok || got != "kept" {
		t.Fatalf("MJ_TEST_AMBIENT_VALUE = %q, %t", got, ok)
	}
}

// Hard-won: d42fd3cbe: headless daemon login refused Codex ChatGPT sign-in with no recovery
func TestHeadlessDaemonLoginStreamsCodexDeviceAuth(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	root := t.TempDir()
	tools := filepath.Join(root, "tools")
	if err := os.MkdirAll(tools, 0o777); err != nil {
		t.Fatal(err)
	}
	acpWriteTools(tools)
	cache := filepath.Join(root, "cache")
	cacheRoot, err := core.ManagedHarnessCacheRoot(map[string]string{"XDG_CACHE_HOME": cache, "HOME": root, "LocalAppData": cache})
	if err != nil {
		t.Fatal(err)
	}
	install := core.ManagedHarnessInstallDir(cacheRoot, core.HarnessKindCodex)
	selected := core.Pin(core.HarnessKindCodex)
	bridgePath := filepath.Join(install, filepath.FromSlash(selected.Entrypoint))
	cliPath := filepath.Join(install, filepath.FromSlash(selected.CLIEntrypoint))
	for _, path := range []string{bridgePath, cliPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	acpWriteScript(filepath.Dir(bridgePath), filepath.Base(bridgePath), acpBridgeScript(t, root, `[{"id":"chat-gpt","name":"ChatGPT"}]`))
	acpWriteScript(filepath.Dir(cliPath), filepath.Base(cliPath),
		"#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$HOME/argv\"\necho 'https://auth.openai.com/codex/device CODE-1234'\n")
	acpWriteManifest(t, install, core.HarnessKindCodex)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestDaemonLoginChild$", "-test.v")
	command.Env = append(os.Environ(),
		targets.IncludeIgnoredEnv+"=1",
		"MJ_DEVICE_LOGIN_TEST_ROOT="+root,
		"MJ_DATA_DIR="+filepath.Join(root, "data"),
	)
	output, err := core.RunCapturingStdoutCancellable(t.Context(), command)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("%s", output.Stdout)
	}
	argv, err := os.ReadFile(filepath.Join(root, "argv"))
	if err != nil || string(argv) != "login\n--device-auth\n" {
		t.Fatalf("argv = %q, %v", argv, err)
	}
	text := string(output.Stdout)
	if !strings.Contains(text, "https://auth.openai.com/codex/device CODE-1234") {
		t.Fatalf("%s", text)
	}
	if !strings.Contains(text, "no desktop browser") {
		t.Fatalf("%s", text)
	}
}

// TestDaemonLoginChild is the subprocess fixture for the daemon terminal
// login driver (Rust: an #[ignore] test run with --ignored).
func TestDaemonLoginChild(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv(targets.IncludeIgnoredEnv) != "1" {
		t.Skip("subprocess fixture for the daemon terminal login driver")
	}
	root := os.Getenv("MJ_DEVICE_LOGIN_TEST_ROOT")
	environment := acpHome(root)
	for _, name := range []string{"DISPLAY", "WAYLAND_DISPLAY", "CODEX_API_KEY", "OPENAI_API_KEY"} {
		environment[name] = ""
	}
	environment["XDG_CACHE_HOME"] = filepath.Join(root, "cache")
	environment["PATH"] = filepath.Join(root, "tools") + ":/usr/bin:/bin"
	profile := core.NewHarnessProfile(core.HarnessKindCodex, root)
	profile.Environment = core.EnvironmentFromMap(environment)
	code, err := Login(t.Context(), "device-test", &profile, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}, LoginOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
}

// acpBridge is a bridge that answers initialize with methods and records
// every later request in `requests`.
func acpBridge(t *testing.T, directory, methods string) string {
	return acpWriteScript(directory, "bridge.sh", acpBridgeScript(t, directory, methods))
}

func acpBridgeScript(t *testing.T, directory, methods string) string {
	t.Helper()
	authMethods, err := jsonvalue.Parse([]byte(methods))
	if err != nil {
		t.Fatal(err)
	}
	response, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "jsonrpc", Value: "2.0"},
		{Key: "id", Value: int64(1)},
		{Key: "result", Value: jsonvalue.Object{
			{Key: "protocolVersion", Value: int64(1)},
			{Key: "authMethods", Value: authMethods},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("#!/bin/sh\n"+
		"read -r line\n"+
		"printf '%%s\\n' '%s'\n"+
		"while read -r line; do\n"+
		"  printf '%%s\\n' \"$line\" >> %s\n"+
		"  case \"$line\" in\n"+
		"    *'\"id\":2'*) printf '%%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{}}' ;;\n"+
		"  esac\n"+
		"done\n", response, filepath.Join(directory, "requests"))
}

func TestAnAPIKeyProfileReportsNoInteractiveLogin(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	directory := t.TempDir()
	profile := core.NewHarnessProfile(core.HarnessKindDsh, directory)
	profile.Environment.Insert("DEEPSEEK_API_KEY", "secret")
	if _, err := Login(t.Context(), "keyed", &profile, []core.SessionSite{{LaunchSite: core.ProfileOnlySite(core.ThisMachineOS())}}, LoginOptions{}); err == nil || !strings.Contains(err.Error(), "DEEPSEEK_API_KEY") {
		t.Fatal(err)
	}
}

func TestATerminalMethodRunsTheAdvertisedCommandWithTheProfileEnvironment(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	directory := t.TempDir()
	marker := filepath.Join(directory, "terminal-ran")
	login := acpWriteScript(directory, "login.sh",
		fmt.Sprintf("#!/bin/sh\nprintf '%%s' \"$HOME:$MJ_LOGIN_ENV\" > %s\n", marker))
	methods, err := jsonvalue.Marshal([]any{jsonvalue.Object{
		{Key: "id", Value: "muse-login"},
		{Key: "name", Value: "Log in with Muse"},
		{Key: "type", Value: "terminal"},
		{Key: "args", Value: []any{"login"}},
		{Key: "env", Value: jsonvalue.Object{{Key: "MJ_LOGIN_ENV", Value: "from-bridge"}}},
		{Key: "_meta", Value: jsonvalue.Object{{Key: "terminal-auth", Value: jsonvalue.Object{
			{Key: "command", Value: login},
			{Key: "args", Value: []any{}},
		}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	bridge := acpBridge(t, directory, string(methods))
	outcome, err := signIn(t.Context(), core.HarnessKindMuse, directory, bridge, nil, bridge, acpHome(directory), nil)
	if err != nil {
		t.Fatal(err)
	}
	if signedIn, ok := outcome.(acpLoginOutcomeSignedIn); !ok || signedIn.Method != "muse-login" {
		t.Fatalf("%#v", outcome)
	}
	ran, err := os.ReadFile(marker)
	if err != nil || string(ran) != directory+":from-bridge" {
		t.Fatalf("marker = %q, %v", ran, err)
	}
}

func TestAnAgentMethodSendsAuthenticate(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	directory := t.TempDir()
	bridge := acpBridge(t, directory, `[{"id":"chat-gpt","name":"ChatGPT"}]`)
	outcome, err := signIn(t.Context(), core.HarnessKindCodex, directory, bridge, nil, bridge, acpHome(directory), nil)
	if err != nil {
		t.Fatal(err)
	}
	if signedIn, ok := outcome.(acpLoginOutcomeSignedIn); !ok || signedIn.Method != "chat-gpt" {
		t.Fatalf("%#v", outcome)
	}
	requests, err := os.ReadFile(filepath.Join(directory, "requests"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(requests), `"method":"authenticate"`) || !strings.Contains(string(requests), "chat-gpt") {
		t.Fatalf("%s", requests)
	}
}

func TestAnUnknownRequestedMethodListsTheAvailableIDs(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	directory := t.TempDir()
	bridge := acpBridge(t, directory, `[{"id":"first","name":"First"},{"id":"second","name":"Second"}]`)
	missing := "missing"
	_, err := signIn(t.Context(), core.HarnessKindCodex, directory, bridge, nil, bridge, acpHome(directory), &missing)
	if err == nil {
		t.Fatal("an unknown method is refused")
	}
	if message := err.Error(); !strings.Contains(message, "missing") || !strings.Contains(message, "first, second") {
		t.Fatalf("%q", message)
	}
}

func TestABridgeWithoutMethodsIsUnavailable(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	directory := t.TempDir()
	bridge := acpBridge(t, directory, "[]")
	outcome, err := signIn(t.Context(), core.HarnessKindCodex, directory, bridge, nil, bridge, acpHome(directory), nil)
	if err != nil {
		t.Fatal(err)
	}
	if unavailable, ok := outcome.(acpLoginOutcomeUnavailable); !ok || !strings.Contains(unavailable.Value, "no login methods") {
		t.Fatalf("%#v", outcome)
	}
}

func TestAServerRequestSharingTheResponseIDIsNotMistakenForALogin(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	directory := t.TempDir()
	response, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "jsonrpc", Value: "2.0"},
		{Key: "id", Value: int64(1)},
		{Key: "result", Value: jsonvalue.Object{
			{Key: "protocolVersion", Value: int64(1)},
			{Key: "authMethods", Value: []any{jsonvalue.Object{{Key: "id", Value: "chat-gpt"}, {Key: "name", Value: "ChatGPT"}}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	bridge := acpWriteScript(directory, "bridge.sh", fmt.Sprintf("#!/bin/sh\n"+
		"read -r line\n"+
		"printf '%%s\\n' '%s'\n"+
		"read -r line\n"+
		"printf '%%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"elicitation/create\",\"params\":{}}'\n"+
		"sleep 5\n", response))
	_, err = signIn(t.Context(), core.HarnessKindCodex, directory, bridge, nil, bridge, acpHome(directory), nil)
	if err == nil || !strings.Contains(err.Error(), "elicitation/create") {
		t.Fatalf("%v", err)
	}
}

// An empty list is what makes login fall back to the harness CLI; this pins
// the wording callers rely on.
func TestEmptyMethodSelectionNamesTheReason(t *testing.T) {
	_, err := selectAuthMethod(nil, nil)
	if err == nil || !strings.Contains(err.Error(), "no login methods") {
		t.Fatalf("%v", err)
	}
}

func TestOpencodeTerminalFallbackUsesThePinnedEntrypoint(t *testing.T) {
	description := "Run `opencode auth login` in the terminal"
	method := authMethod{
		id:          "opencode-login",
		name:        "Login with opencode",
		description: &description,
	}
	command, err := method.terminalCommand(core.HarnessKindOpenCode, "/home/opencode", "/pinned/opencode", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if command == nil || command.command != "/pinned/opencode" || !slices.Equal(command.args, []string{"auth", "login", "--standalone"}) {
		t.Fatalf("%#v", command)
	}
}
