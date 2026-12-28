// Port of mj-worker/src/worker_runtime/unix/git_env.rs.
//
// The session-owned GitHub CLI and slopcop wrappers and the worker-owned Git
// configuration the harness process tree reads.

package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// GithubCliPaths are the session's wrapper directory, its `gh` wrapper, and
// its Git configuration file.
type GithubCliPaths struct {
	bin       string
	wrapper   string
	gitConfig string
}

func newGithubCliPaths(root string) GithubCliPaths {
	bin := filepath.Join(root, "bin")
	return GithubCliPaths{
		wrapper:   launcherPath(bin, launcherGh),
		bin:       bin,
		gitConfig: filepath.Join(root, "gitconfig"),
	}
}

// gitConfigEntry is one `section.subsection.key` setting and its value.
// implicit is Git's valueless form (`git -c key`), which a boolean reads as
// true and differs from an empty value.
type gitConfigEntry struct {
	key      string
	value    string
	implicit bool
}

// prependGithubCLIPath puts bin first on the environment's PATH, removing
// any other occurrence of it. host is the system the worker runs on.
func prependGithubCLIPath(bin string, environment map[string]string, host core.SshHostOs) error {
	key, inherited, ok := core.LookupEnvironmentKeyForTarget(environment, "PATH", host)
	if !ok {
		key = "PATH"
	}
	entries := []string{bin}
	if inherited != "" {
		for _, entry := range core.SplitPathListForTarget(inherited, host) {
			if entry != bin {
				entries = append(entries, entry)
			}
		}
	}
	path, err := core.JoinPathListForTarget(entries, host)
	if err != nil {
		return fmt.Errorf("prepend session GitHub CLI to PATH: %w", err)
	}
	core.SetEnvironmentForTarget(environment, key, path, host)
	return nil
}

const (
	gitSetupPrefix  = "harness-git-"
	currentGitSetup = "current-git-setup"
)

// gitSetup is one generation of a launch's Git configuration, shell hooks
// and launchers: a new directory under the worker root (Rust: a
// tempfile::TempDir). Its holder removes it, unless publishGitSetup keeps it.
type gitSetup struct {
	path    string
	cleanup func()
}

func newGitSetup(root string) (*gitSetup, error) {
	path, err := os.MkdirTemp(root, gitSetupPrefix)
	if err != nil {
		return nil, fmt.Errorf("create harness Git setup: %w", err)
	}
	return &gitSetup{path: path}, nil
}

// remove deletes a setup no launch accepted, as dropping a TempDir does.
func (s *gitSetup) remove() {
	if s.cleanup != nil {
		s.cleanup()
	}
	if err := os.RemoveAll(s.path); err != nil {
		slog.Warn("could not remove an unused harness Git setup", "path", s.path, "error", err)
	}
}

// publishGitSetup records setup as the accepted one. An accepted bridge and
// any existing shells have its path in their environment, so its files are
// kept for the lifetime of the worker root.
func publishGitSetup(root string, setup *gitSetup) error {
	name := filepath.Base(setup.path)
	if !utf8.ValidString(name) || name == "" || name == "." || name == string(filepath.Separator) {
		return errors.New("resolve accepted harness Git setup name")
	}
	return publishGitSetupName(root, name)
}

// publishGitSetupName records the setup directory name under root as the
// accepted one.
func publishGitSetupName(root, name string) error {
	if err := core.ValidateCandidateID(name); err != nil {
		return err
	}
	if err := core.AtomicWrite(filepath.Join(root, currentGitSetup), []byte(name)); err != nil {
		return fmt.Errorf("publish accepted harness Git setup: %w", err)
	}
	return nil
}

// reloadPublishGitSetupName publishes a committed reload's Git setup
// (Rust: `#[cfg(unix)] publish_git_setup_name`).
func reloadPublishGitSetupName(root, name string) error {
	return publishGitSetupName(root, name)
}

// currentGitSetupPath is the accepted setup of the worker at root.
func currentGitSetupPath(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, currentGitSetup))
	if errors.Is(err, fs.ErrNotExist) {
		// Workers from before generation directories laid out Git setup
		// at the worker root. Branch export also works with those workers.
		return root, nil
	}
	if err != nil {
		return "", fmt.Errorf("read accepted harness Git setup: %w", err)
	}
	if !utf8.Valid(data) {
		return "", errors.New("read accepted harness Git setup: stream did not contain valid UTF-8")
	}
	name := string(data)
	if !strings.HasPrefix(name, gitSetupPrefix) || strings.ContainsRune(name, '/') || name == "." || name == ".." {
		return "", errors.New("invalid harness Git setup name")
	}
	setup := filepath.Join(root, name)
	info, err := os.Lstat(setup)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("accepted harness Git setup is not a directory")
	}
	return setup, nil
}

// SessionSetupGuidance is what a person can do about a broken or missing
// session Git setup. Every producer of that failure appends this, and the
// branch-export test matches on it, so the guidance and the tests cannot
// drift apart.
const SessionSetupGuidance = "resume the session to restore its setup"

// A missing file in a published generation or legacy setup is a setup
// error, not a checkpoint-only worker without session settings.
func gitSetupAbsent(root string) bool {
	paths := newGithubCliPaths(root)
	for _, path := range []string{filepath.Join(root, currentGitSetup), paths.wrapper, paths.gitConfig} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

// AttachSessionGitEnvironment attaches an export to existing session
// authentication without rewriting it, and returns the Git setup it attached.
// The wrapper reads the latest token only when Git invokes its helper.
func AttachSessionGitEnvironment(root string, environment map[string]string, noGithubCredentials bool) (string, error) {
	root, err := core.AbsolutePath(root)
	if err != nil {
		return "", fmt.Errorf("resolve session worker root: %w", err)
	}
	var setup string
	var paths GithubCliPaths
	validate := func() error {
		var err error
		if setup, err = currentGitSetupPath(root); err != nil {
			return err
		}
		paths = newGithubCliPaths(setup)
		info, err := os.Lstat(paths.bin)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("GitHub wrapper directory is not a directory")
		}
		for _, path := range []string{paths.wrapper, paths.gitConfig} {
			info, err := os.Lstat(path)
			if err != nil {
				return fmt.Errorf("inspect %s: %w", path, err)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%s is not a regular file", path)
			}
			file, err := os.Open(path)
			if err != nil {
				return fmt.Errorf("read %s: %w", path, err)
			}
			_ = file.Close()
		}
		return nil
	}
	if err := validate(); err != nil {
		return "", fmt.Errorf("load session Git authentication from %s; %s: %w", root, SessionSetupGuidance, err)
	}
	if err := prependGithubCLIPath(paths.bin, environment, core.ThisMachineOS()); err != nil {
		return "", err
	}
	// Startup already migrated these entries into the setup's files.
	// Reapplying them would outrank its absolute credential helper.
	for name := range environment {
		if isInheritedGitConfigName(name) {
			removeEnvKey(environment, name)
		}
	}
	core.RemoveHarnessWithheldEnvironment(environment)
	if noGithubCredentials {
		credentialFreeEnvironment(setup, environment)
	}
	applyGitConfigEnvironment(setup, environment)
	return setup, nil
}

// Older workers published a gh helper without the Git launcher. Their
// setup remains usable for branch export and authenticated live sync.
func setupHasCredentialFreeLaunchers(setup string) bool {
	bin := newGithubCliPaths(setup).bin
	for _, name := range []string{launcherGit, launcherGitSSH} {
		path := launcherPath(bin, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || (!sessionLaunchersArePrograms && info.Mode().Perm()&0100 == 0) {
			return false
		}
		file, err := os.Open(path)
		if err != nil {
			return false
		}
		_ = file.Close()
	}
	return true
}

// ApplyBranchPushGithubCredential makes credential the only GitHub credential
// of a branch push whose environment AttachSessionGitEnvironment prepared for
// a session with GitHub credentials. That setup's helper and its `gh` read
// the session's stored token, which a failed removal or replacement leaves
// behind after the daemon resolved another (#3156). Git applies
// GIT_CONFIG_PARAMETERS after every configuration file and the session's own
// entry, so the helpers appended here replace the session's. PATH stays as the
// setup made it, and core.BranchPushGithubCredentialEnv makes the session's
// `gh` launcher, which the push's hooks reach, use credential too. setup is
// the Git setup AttachSessionGitEnvironment returned. token is used only with
// core.BranchPushGithubToken.
func ApplyBranchPushGithubCredential(environment map[string]string, setup string, credential core.BranchPushGithubCredential, token string) error {
	var helper string
	switch credential {
	case core.BranchPushGithubToken:
		helper = core.GithubTokenCredentialHelper
		applyEnvOverrides(environment, map[string]string{"GH_TOKEN": token})
	case core.BranchPushGithubTargetLogin:
		helper = targetLoginCredentialHelper(environment, setup)
	case core.BranchPushGithubNone:
		helper = quitCredentialHelper
	default:
		return fmt.Errorf("unknown branch push GitHub credential %q", credential)
	}
	host := core.ThisMachineOS()
	key, parameters, ok := core.LookupEnvironmentKeyForTarget(environment, "GIT_CONFIG_PARAMETERS", host)
	if !ok {
		key = "GIT_CONFIG_PARAMETERS"
	}
	for _, entry := range core.GithubCredentialHelperConfig(helper) {
		if parameters != "" {
			parameters += " "
		}
		parameters += core.PosixQuote(entry[0] + "=" + entry[1])
	}
	core.SetEnvironmentForTarget(environment, key, parameters, host)
	core.SetEnvironmentForTarget(environment, core.BranchPushGithubCredentialEnv, string(credential), host)
	return nil
}

// quitCredentialHelper answers a credential request with quit, which stops Git
// from asking anything else, such as an askpass program.
const quitCredentialHelper = `!f() { if [ "$1" = get ]; then echo quit=1; fi; }; f`

// targetLoginCredentialHelper is the helper that asks the target's own `gh`,
// found as the session's `gh` launcher in setup finds it, by its absolute
// path: Git runs the helper in the repository, and a `gh` found on PATH there
// would be the session's launcher, which reads the stored token. Without a
// `gh` of the target's, GitHub gets no credential.
func targetLoginCredentialHelper(environment map[string]string, setup string) string {
	paths := newGithubCliPaths(setup)
	finder := launcher{bin: paths.bin, self: paths.wrapper, env: launcherEnvironment(environment)}
	program, err := finder.lookPath("gh")
	if err == nil {
		program, err = filepath.Abs(program)
	}
	if err != nil {
		return quitCredentialHelper
	}
	return "!" + core.PosixQuote(filepath.ToSlash(program)) + " auth git-credential"
}

// wrapperPreamble is the start of every wrapper in the session's `bin`
// directory: drop session launcher directories so an inherited parent's
// wrapper cannot restore its authentication when this wrapper runs the
// target's own command.
const wrapperPreamble = `#!/bin/sh
set -eu
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
clean_path=
old_ifs=$IFS
IFS=:
for entry in $PATH; do
    if [ "$entry" != "$script_dir" ] && [ ! -f "$entry/../github-shell-env" ]; then
        if [ -z "$clean_path" ]; then clean_path=$entry; else clean_path=$clean_path:$entry; fi
    fi
done
IFS=$old_ifs
PATH=$clean_path
export PATH
`

// ConfigureSlopcopCLI installs the session's `slopcop` wrapper beside the
// GitHub wrapper, after ConfigureGithubCLI has put their directory first on
// PATH.
//
// When login exists, the wrapper exports the controller's slopcop login from
// it on every invocation, so a login that credential sync replaces reaches
// the running session; otherwise the session's own environment and slopcop
// configuration apply, as on the localhost target.
//
// When restoreConfigHome is set, the harness moved XDG_CONFIG_HOME into its
// staged home, where slopcop would look for its stored login on Linux. The
// wrapper then runs slopcop with the person's own XDG_CONFIG_HOME
// (personConfigHome, or none), so a session that reads the host's login
// finds it (#1401, #1402).
func ConfigureSlopcopCLI(root, login string, restoreConfigHome bool, personConfigHome *string) error {
	return configureSlopcopCLI(root, login, restoreConfigHome, personConfigHome, installLaunchers)
}

func configureSlopcopCLI(root, login string, restoreConfigHome bool, personConfigHome *string, install launcherInstaller) error {
	bin := newGithubCliPaths(root).bin
	wrapper := launcherPath(bin, launcherSlopcop)
	if gitEnvIsSymlink(wrapper) {
		return fmt.Errorf("slopcop wrapper %s is a symbolic link", wrapper)
	}
	if sessionLaunchersArePrograms {
		settings := slopcopLauncherSettings{Login: login, RestoreConfigHome: restoreConfigHome, PersonConfigHome: personConfigHome}
		if err := writeLauncherSettings(root, slopcopLauncherSettingsFile, settings); err != nil {
			return err
		}
		return install(bin, launcherSlopcop)
	}
	configHome := ""
	switch {
	case !restoreConfigHome:
	case personConfigHome != nil:
		configHome = "XDG_CONFIG_HOME=" + core.PosixQuote(*personConfigHome) + "\nexport XDG_CONFIG_HOME\n"
	default:
		configHome = "unset XDG_CONFIG_HOME\n"
	}
	body := configHome + "login_file=" + core.PosixQuote(login) + `
if [ -f "$login_file" ]; then
    SLOPCOP_TOKEN=
    SLOPCOP_SERVICE=
    { IFS= read -r SLOPCOP_TOKEN || :; IFS= read -r SLOPCOP_SERVICE || :; } < "$login_file"
    export SLOPCOP_TOKEN
    if [ -n "$SLOPCOP_SERVICE" ]; then export SLOPCOP_SERVICE; else unset SLOPCOP_SERVICE; fi
fi
if ! command -v slopcop >/dev/null 2>&1; then
    echo "slopcop is not installed where this session runs" >&2
    exit 127
fi
exec slopcop "$@"
`
	return writeExecutable(wrapper, wrapperPreamble+body)
}

// Git and gh must agree on whether the target's own credentials apply.
// A branch push selects its credential independently of the live token file.
func githubCredentialSource(tokenFile string) string {
	return "token_file=" + core.PosixQuote(tokenFile) + "\n" + `credential=${` + core.BranchPushGithubCredentialEnv + `-}
case "$credential" in
    none|token|target-login) ;;
    *) if [ -f "$token_file" ]; then credential=session; else credential=target-login; fi ;;
esac
`
}

const githubCLITokenWrapper = `case "$credential" in
    none) ` + githubCLICredentialFreeWrapper + `    ;;
    token) unset GITHUB_TOKEN ;;
    target-login) unset GH_TOKEN GITHUB_TOKEN ;;
    session)
        IFS= read -r GH_TOKEN < "$token_file"
        export GH_TOKEN
        unset GITHUB_TOKEN
        ;;
esac
# Find the real gh before restoring this session's launchers for its children.
real_gh=$(command -v gh) || {
    echo "mj: gh is not installed where this session runs" >&2
    exit 127
}
PATH=$script_dir:$PATH
export PATH
exec "$real_gh" "$@"
`

// githubCLICredentialFreeWrapper is the `gh` wrapper body of a session
// without GitHub credentials: it refuses every command and does not run gh.
//
// gh reaches the operating system's keyring (Windows Credential Manager, the
// macOS Keychain, the Secret Service) whatever its configuration directory
// holds and whichever token variables are unset: `gh auth token` and `gh auth
// git-credential` print the host's login (#1994), `gh auth login` replaces it
// before it writes its configuration (#3235), GH_HOST makes every command
// fall back to it, and newer commands such as `gh release download` read it
// without checking for a login. gh finds its command after skipping flags,
// so no test of the arguments can tell these apart either. runGh is the same
// rule for the Windows launcher.
const githubCLICredentialFreeWrapper = `echo "` + ghWithoutCredentialsRefusal + `" >&2
exit 1
`

// ghWithoutCredentialsRefusal is what a credential-free `gh` says instead of
// running gh.
const ghWithoutCredentialsRefusal = "mj: gh is not available: this session has no GitHub credentials"

// ghConfigWithoutCredentials is a name that is not a number in the kernel's
// directory of the calling process's open file descriptors. Looking it up
// fails with ENOENT, which gh reads as an empty configuration, and the
// directory refuses to create anything in it, even for root (Linux
// fs/proc/fd.c, XNU devfs), so a gh that a credential-free session runs
// without the launcher cannot store a login or any setting (#3216).
var ghConfigWithoutCredentials = func() string {
	directory := "/dev/fd"
	if runtime.GOOS == "linux" {
		directory = "/proc/self/fd"
	}
	return directory + "/mj-gh-without-credentials"
}()

// ghSharedConfigWithoutCredentials is the GH_CONFIG_DIR a credential-free
// session's environment names for a gh it runs without the launcher. setup
// is the launch's Git setup.
func ghSharedConfigWithoutCredentials(setup string) string {
	if sessionLaunchersArePrograms {
		return filepath.Join(setup, "gh-without-credentials")
	}
	return ghConfigWithoutCredentials
}

// ConfigureGithubCLI installs the session-owned GitHub wrapper and Git
// configuration at startup. savedHome and extraGlobalInclude are nil when
// absent.
func ConfigureGithubCLI(root string, environment map[string]string, savedHome, extraGlobalInclude *string, noGithubCredentials bool) error {
	token := filepath.Join(root, "github-token")
	if err := configureGitSetup(root, token, environment, savedHome, extraGlobalInclude, noGithubCredentials); err != nil {
		return err
	}
	if noGithubCredentials {
		return core.RemoveGithubToken(token)
	}
	return nil
}

// ConfigureGitSetupGeneration writes and publishes a new generation of the
// Git setup of the worker at root, which reads the session token in root, as
// a worker's launch does. savedHome and extraGlobalInclude are nil when
// absent.
func ConfigureGitSetupGeneration(root string, environment map[string]string, savedHome, extraGlobalInclude *string, noGithubCredentials bool) error {
	setup, err := newGitSetup(root)
	if err != nil {
		return err
	}
	token := filepath.Join(root, "github-token")
	if err := configureGitSetup(setup.path, token, environment, savedHome, extraGlobalInclude, noGithubCredentials); err != nil {
		setup.remove()
		return err
	}
	if err := publishGitSetup(root, setup); err != nil {
		setup.remove()
		return err
	}
	if noGithubCredentials {
		return core.RemoveGithubToken(token)
	}
	return nil
}

// configureGitSetup writes a launch's Git setup at root without mutating
// the separate session token at tokenPath.
type launcherInstaller func(bin string, names ...string) error

func configureGitSetup(root, tokenPath string, environment map[string]string, savedHome, extraGlobalInclude *string, noGithubCredentials bool) error {
	return configureGitSetupWithInstaller(context.Background(), root, tokenPath, environment, savedHome, extraGlobalInclude, noGithubCredentials, installLaunchers)
}

func configureGitSetupWithInstaller(ctx context.Context, root, tokenPath string, environment map[string]string, savedHome, extraGlobalInclude *string, noGithubCredentials bool, install launcherInstaller) error {
	paths := newGithubCliPaths(root)
	bin := paths.bin
	if gitEnvIsSymlink(bin) {
		return fmt.Errorf("GitHub CLI wrapper directory %s is a symbolic link", bin)
	}
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return fmt.Errorf("create GitHub CLI wrapper directory %s: %w", bin, err)
	}
	if err := os.Chmod(bin, 0o700); err != nil {
		return err
	}

	wrapper := paths.wrapper
	if gitEnvIsSymlink(wrapper) {
		return fmt.Errorf("GitHub CLI wrapper %s is a symbolic link", wrapper)
	}
	var body string
	var settings ghLauncherSettings
	if sessionLaunchersArePrograms {
		if err := core.CreateOwnerOnlyDirectory(ghSharedConfigWithoutCredentials(root)); err != nil {
			return err
		}
	}
	if noGithubCredentials {
		core.RemoveGithubAuthenticationEnvironment(environment)
		body = githubCLICredentialFreeWrapper
		settings = ghLauncherSettings{CredentialFree: true}
	} else {
		absolute, err := core.AbsolutePath(tokenPath)
		if err != nil {
			return fmt.Errorf("resolve session GitHub token path: %w", err)
		}
		body = githubCredentialSource(absolute) + githubCLITokenWrapper
		settings = ghLauncherSettings{TokenFile: absolute}
	}
	if sessionLaunchersArePrograms {
		if err := writeLauncherSettings(root, ghLauncherSettingsFile, settings); err != nil {
			return err
		}
		if err := install(bin, launcherGh, launcherGit); err != nil {
			return err
		}
	} else {
		if err := writeExecutable(wrapper, wrapperPreamble+body); err != nil {
			return err
		}
		if err := writeExecutable(filepath.Join(bin, launcherGit), gitWrapper(bin, settings)); err != nil {
			return err
		}
	}

	if noGithubCredentials {
		if err := configureGitWithoutCredentials(ctx, root, environment, &paths, savedHome, extraGlobalInclude, install); err != nil {
			return err
		}
	} else if err := configureGitConfigFile(root, environment, &paths, savedHome, extraGlobalInclude); err != nil {
		return err
	}
	if err := prependGithubCLIPath(bin, environment, core.ThisMachineOS()); err != nil {
		return err
	}
	applyEnvOverrides(environment, map[string]string{githubCLIBinEnv: bin})
	return shellEnvironmentConfigure(filepath.Join(root, "github-shell-env"), environment)
}

const gitIdentityPattern = `^user\.(name|email)$`

// RemovePrivateLaunchSettings removes the settings the worker consumes from its
// launch config. They never enter the environment its subprocesses inherit.
func RemovePrivateLaunchSettings(environment map[string]string) {
	for _, name := range append([]string{core.WorkerTelemetryCapture, core.WorkerTelemetryConsent, core.SessionGitConfigIncludePath, core.SessionNitroMbxEnv},
		core.JevPrivateEnvironment...) {
		core.RemoveEnvironmentForTarget(environment, name, core.ThisMachineOS())
	}
}

// Ask Git to resolve includes. Read global and inherited settings separately
// so an include carrying identity never grants access to its other settings.
func readGitSettings(ctx context.Context, root string, environment map[string]string, savedHome, extraGlobalInclude *string, inherited []gitConfigEntry) ([]gitConfigEntry, error) {
	// The session owns Git lookup. Exclude this setup and parent launchers
	// just as the session's Git wrapper does.
	probeEnv := launcherEnvironment(core.LayerEnvironmentForTarget(os.Environ(), core.ThisMachineOS()))
	for name := range probeEnv {
		if isInheritedGitConfigName(name) || envKeyMatches(name, "GIT_CONFIG_GLOBAL") {
			delete(probeEnv, name)
		}
	}
	applyEnvOverrides(probeEnv, environment)
	RemovePrivateLaunchSettings(probeEnv)
	// GIT_CONFIG redirects only git config, not fetch or push.
	probeEnv.unset("GIT_CONFIG")
	if savedHome != nil {
		probeEnv.set("HOME", *savedHome)
	}
	finder := launcher{bin: newGithubCliPaths(root).bin, env: probeEnv}
	git, err := finder.lookPath("git")
	if err != nil {
		return nil, fmt.Errorf("find git on the session PATH: %w", err)
	}

	var arguments []string
	if extraGlobalInclude != nil {
		arguments = append(arguments, "-c", "include.path="+*extraGlobalInclude)
	}
	arguments = append(arguments, "config", "--null")
	if inherited != nil {
		rendered, err := renderGitConfig(inherited)
		if err != nil {
			return nil, err
		}
		// Git resolves relative include.path against the containing file.
		// Use the same directory as gitconfig-inherited, even for the
		// credential-free probe that keeps only author identity.
		probe, err := os.CreateTemp(root, "gitconfig-probe-*")
		if err != nil {
			return nil, fmt.Errorf("create Git config probe: %w", err)
		}
		defer func() {
			if err := os.Remove(probe.Name()); err != nil {
				slog.Warn("could not remove temporary Git configuration", "error", err)
			}
		}()
		_, writeErr := probe.WriteString(rendered)
		if err := errors.Join(writeErr, probe.Close()); err != nil {
			return nil, fmt.Errorf("write Git config probe: %w", err)
		}
		arguments = append(arguments, "--file", probe.Name(), "--includes")
	}
	arguments = append(arguments, "--get-regexp", gitIdentityPattern)
	command := childCommand(git, arguments, probeEnv)
	command.Dir = root
	output, err := core.Capture(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("read session Git settings in %s: %w", root, err)
	}
	if output.Status.ExitCode() == 1 {
		return nil, nil
	}
	if !output.Status.Success() {
		return nil, fmt.Errorf("could not read session Git settings in %s (%s): %s", root, workFactsExitStatus(output.Status), strings.TrimSpace(string(output.Stderr)))
	}
	if !utf8.Valid(output.Stdout) {
		return nil, errors.New("decode session Git settings: invalid utf-8 sequence")
	}
	var entries []gitConfigEntry
	for _, entry := range strings.Split(string(output.Stdout), "\x00") {
		if key, value, found := strings.Cut(entry, "\n"); found {
			entries = append(entries, gitConfigEntry{key: key, value: value})
		}
	}
	return entries, nil
}

// gitSSHWrapper is the `git-ssh` wrapper body of a session without GitHub
// credentials. OpenSSH owns alias and Include interpretation; ask it for the
// effective destination before applying the policy, including for a reused
// socket.
const gitSSHWrapper = `configuration=$(ssh -G "$@")
hostname=$(printf '%s\n' "$configuration" | awk '$1 == "hostname" { print $2; exit }' | tr '[:upper:]' '[:lower:]')
hostname=${hostname%.}
case "$hostname" in
    github.com|gist.github.com|ssh.github.com)
        exec ssh -o PubkeyAuthentication=no -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no -o BatchMode=yes -o ControlMaster=no -o ControlPath=none -o IdentityAgent=none "$@" ;;
    *) exec ssh "$@" ;;
esac
`

// gitWrapper resets scoped headers at use time. The active includes depend
// on the repository, branch and remotes of this particular Git invocation.
//
// The `git config` probe carries MJ_GIT_WRAPPER_PROBE so that a `git` on
// PATH that runs this wrapper again fails at once instead of forking without
// end. Status 2, not 1: the probe reads 1 as "no keys" and would go on. The
// marker covers only the probe, because hooks and aliases rightly run the
// wrapper again under the final exec.
func gitWrapper(bin string, settings ghLauncherSettings) string {
	pattern := gitHeaderPattern
	var environment, overrides string
	for _, entry := range githubAuthenticationResets(settings.CredentialFree) {
		overrides += " -c " + entry.key + "="
	}
	if settings.CredentialFree {
		pattern = gitAuthenticationPattern
		environment = `unset GIT_CONFIG_COUNT GIT_SSH GIT_SSH_COMMAND
GIT_CONFIG_GLOBAL=$script_dir/../gitconfig
GIT_CONFIG_NOSYSTEM=1
GIT_TERMINAL_PROMPT=0
GIT_ASKPASS=/bin/false
export GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM GIT_TERMINAL_PROMPT GIT_ASKPASS
`
		overrides += " -c core.sshCommand=" + core.PosixQuote(sshCommandFor(bin))
	} else {
		environment = githubCredentialSource(settings.TokenFile) + `if [ "$credential" = target-login ]; then run_git "$@"; fi
`
	}
	return wrapperPreamble + `if [ -n "${MJ_GIT_WRAPPER_PROBE-}" ]; then
    echo "mj: the git found on PATH runs the session git wrapper again; stopping" >&2
    exit 2
fi
real_git=$(command -v git)
run_git() {
    # Hooks and aliases must route their own Git calls through this policy too.
    PATH=$script_dir:$PATH
    export PATH
    exec "$real_git" "$@"
}
` + environment + `repository_authentication_keys() (
    while [ "$#" -gt 0 ]; do
        case "$1" in
            -C) [ "$#" -ge 2 ] || break; if [ -n "$2" ]; then cd -- "$2" 2>/dev/null || exit 1; fi; shift 2 ;;
            --git-dir|--work-tree) [ "$#" -ge 2 ] || break
                if [ "$1" = --git-dir ]; then GIT_DIR=$2; export GIT_DIR; else GIT_WORK_TREE=$2; export GIT_WORK_TREE; fi
                shift 2 ;;
            --git-dir=*) GIT_DIR=${1#*=}; export GIT_DIR; shift ;;
            --work-tree=*) GIT_WORK_TREE=${1#*=}; export GIT_WORK_TREE; shift ;;
            --bare) GIT_DIR=.; export GIT_DIR; shift ;;
            -c|--config-env|--namespace|--super-prefix) [ "$#" -ge 2 ] || break; shift 2 ;;
            -*) shift ;;
            *) break ;;
        esac
    done
    unset GIT_CONFIG
    MJ_GIT_WRAPPER_PROBE=1 "$real_git" config --name-only --get-regexp ` + core.PosixQuote(pattern) + `
)
if keys=$(repository_authentication_keys "$@"); then :; else
    status=$?
    [ "$status" -eq 1 ] || exit "$status"
fi
while IFS= read -r key; do
    url=${key#*.}; url=${url%.*}
    host=${url#*://}; host=${host%%/*}; host=${host##*@}; host=${host%%:*}
    host=$(printf '%s' "$host" | tr '[:upper:]' '[:lower:]')
    case "$host" in ` + strings.Join(githubCredentialHosts, "|") + `) set -- -c "$key=" "$@" ;; esac
done <<EOF
$keys
EOF
run_git` + overrides + ` "$@"
`
}

func configureGitWithoutCredentials(ctx context.Context, root string, environment map[string]string, paths *GithubCliPaths, savedHome, extraGlobalInclude *string, install launcherInstaller) error {
	inherited := takeEnvironmentGitConfig(environment)
	global, err := readGitSettings(ctx, root, environment, savedHome, extraGlobalInclude, nil)
	if err != nil {
		return err
	}
	var command []gitConfigEntry
	if len(inherited) != 0 {
		command, err = readGitSettings(ctx, root, environment, savedHome, nil, inherited)
		if err != nil {
			return err
		}
	}
	removeEnvKey(environment, originalGitConfigGlobal)
	if sessionLaunchersArePrograms {
		if err := install(paths.bin, launcherGitSSH); err != nil {
			return err
		}
	} else if err := writeExecutable(filepath.Join(paths.bin, launcherGitSSH), wrapperPreamble+gitSSHWrapper); err != nil {
		return err
	}
	// Git Bash and hooks can find Git ahead of the session launcher. Keep
	// the same policy at command scope so it wins over repository settings.
	policy := append(githubAuthenticationResets(true), gitConfigEntry{key: "core.sshCommand", value: sshCommandFor(paths.bin)})
	if err := writeSessionGitConfig(root, environment, append(global, policy...), append(command, policy...)); err != nil {
		return err
	}
	credentialFreeEnvironment(root, environment)
	return nil
}

// credentialFreeExclusions names every inherited variable the
// credential-free Git setup removes, beside the Git configuration variables
// gitConfigExclusions names, so launch composition cannot restore it.
func credentialFreeExclusions(excluded []string) []string {
	excluded = addExclusions(excluded, core.GithubAuthenticationEnvironment[:]...)
	return addExclusions(excluded, "GIT_SSH", "GIT_SSH_COMMAND", originalGitConfigGlobal)
}

// gitConfigExclusions names the inherited Git configuration variables the
// harness must not get back from its account environment. Every launch's Git
// setup moves them into its own files, before the session's credential
// helpers; left in the environment, Git would apply them after those files,
// so they would outrank the session's own GitHub authentication.
// sessionGitConfigExclusions then lets a launch's own GIT_CONFIG_PARAMETERS
// through.
func gitConfigExclusions(excluded []string, environments ...map[string]string) []string {
	excluded = addExclusions(excluded, "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS")
	for _, environment := range environments {
		for name := range environment {
			if isInheritedGitConfigName(name) {
				excluded = addExclusions(excluded, name)
			}
		}
	}
	return excluded
}

// Allow only the setup's own command include through the login exclusions.
func sessionGitConfigExclusions(excluded []string, environment map[string]string) []string {
	global, ok := core.LookupEnvironment(environment, "GIT_CONFIG_GLOBAL")
	parameters, _ := core.LookupEnvironment(environment, "GIT_CONFIG_PARAMETERS")
	if !ok || parameters != sessionGitConfigParameters(filepath.Dir(global)) {
		return excluded
	}
	return slices.DeleteFunc(slices.Clone(excluded), func(name string) bool { return envKeyMatches(name, "GIT_CONFIG_PARAMETERS") })
}

func addExclusions(excluded []string, names ...string) []string {
	for _, name := range names {
		if !slices.ContainsFunc(excluded, func(existing string) bool { return envKeyMatches(existing, name) }) {
			excluded = append(excluded, name)
		}
	}
	return excluded
}

func credentialFreeEnvironment(root string, environment map[string]string) {
	core.RemoveGithubAuthenticationEnvironment(environment)
	for _, name := range []string{"GIT_SSH", "GIT_SSH_COMMAND"} {
		removeEnvKey(environment, name)
	}
	askpass := ""
	if !sessionLaunchersArePrograms {
		askpass = "/bin/false"
	}
	for name, value := range map[string]string{
		"GH_CONFIG_DIR":         ghSharedConfigWithoutCredentials(root),
		"MJ_GITHUB_CREDENTIALS": "disabled",
		"GIT_CONFIG_NOSYSTEM":   "1",
		"GIT_TERMINAL_PROMPT":   "0",
		"GIT_ASKPASS":           askpass,
	} {
		applyEnvOverrides(environment, map[string]string{name: value})
	}
}

// SeedContainerGithubToken keeps the GitHub token that the controller put in
// a container's environment as the session's token, so the first turn has
// it.
//
// The worker re-executes itself with a cleared environment before it sets up
// the session, so this must run before that re-exec, while the launcher's
// environment is still the container's. The container's value is fixed when
// the container is created. The controller's credential sync owns every
// later change, so a token that is already there is left alone.
func SeedContainerGithubToken(root string, launcherEnvironment map[string]string) error {
	path := filepath.Join(root, "github-token")
	if _, err := os.Lstat(path); err == nil {
		return nil
	}
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if token := launcherEnvironment[name]; token != "" {
			if _, err := core.WriteGithubToken(path, []byte(token)); err != nil {
				return fmt.Errorf("keep the container's GitHub token for the session: %w", err)
			}
			return nil
		}
	}
	return nil
}

// originalGitConfigGlobal remembers the caller's own GIT_CONFIG_GLOBAL once
// the session's file has replaced it.
const originalGitConfigGlobal = "MJ_ORIGINAL_GIT_CONFIG_GLOBAL"

// configureGitConfigFile gives the harness process tree its Git settings
// through a worker-owned global configuration file named by
// GIT_CONFIG_GLOBAL, and inherited Git settings through a file that
// GIT_CONFIG_PARAMETERS includes.
//
// The environment form those settings used to take cannot survive a harness
// that drops credential-shaped variable names. A harness that spawns every
// tool with a parent environment scrubbed of names matching
// `KEY|PASSWORD|SECRET|TOKEN` removes `GIT_CONFIG_KEY_*` while keeping
// `GIT_CONFIG_COUNT`, so each git command in the session fails with
// "missing config key GIT_CONFIG_KEY_0". One path variable carries no
// credential-shaped name, and a file cannot be partly delivered.
func configureGitConfigFile(root string, environment map[string]string, paths *GithubCliPaths, savedHome, extraGlobalInclude *string) error {
	// This file replaces the global configuration Git would otherwise read,
	// so it includes what it replaces. Remember a caller's own choice
	// separately: after the first call GIT_CONFIG_GLOBAL names this file, and
	// the original would otherwise be lost on the next call.
	var originalGlobal *string
	configured, globalPresent := core.LookupEnvironment(environment, "GIT_CONFIG_GLOBAL")
	if globalPresent && configured != paths.gitConfig {
		originalGlobal = &configured
	} else if original, ok := core.LookupEnvironment(environment, originalGitConfigGlobal); ok {
		originalGlobal = &original
	}
	var entries []gitConfigEntry
	if originalGlobal != nil {
		applyEnvOverrides(environment, map[string]string{originalGitConfigGlobal: *originalGlobal})
		entries = []gitConfigEntry{{key: "include.path", value: *originalGlobal}}
	} else {
		removeEnvKey(environment, originalGitConfigGlobal)
		// Git expands `~` in include paths when each command runs. Pin the
		// config paths now, using the worker's saved HOME, so a harness login
		// shell that changes HOME cannot redirect these includes.
		var home string
		if savedHome != nil {
			home = *savedHome
		} else if value, ok := homeFromEnvironment(environment); ok {
			home = value
		} else if value, ok := homeFromProcess(); ok {
			home = value
		} else {
			return errors.New("resolve the home directory for session Git configuration")
		}
		home, err := core.AbsolutePath(home)
		if err != nil {
			return fmt.Errorf("make session HOME absolute: %w", err)
		}
		home = core.ResolveParentSteps(home)
		xdgHome := filepath.Join(home, ".config")
		if configHome, _ := core.LookupEnvironment(environment, "XDG_CONFIG_HOME"); configHome != "" {
			if xdgHome, err = core.AbsolutePath(configHome); err != nil {
				return fmt.Errorf("make XDG_CONFIG_HOME absolute: %w", err)
			}
			xdgHome = core.ResolveParentSteps(xdgHome)
		}
		entries = []gitConfigEntry{
			{key: "include.path", value: filepath.Join(xdgHome, "git/config")},
			{key: "include.path", value: filepath.Join(home, ".gitconfig")},
		}
	}
	if extraGlobalInclude != nil {
		include, err := core.AbsolutePath(*extraGlobalInclude)
		if err != nil {
			return fmt.Errorf("make extra session Git config include absolute: %w", err)
		}
		present := false
		for _, entry := range entries {
			if entry.key == "include.path" && entry.value == include {
				present = true
				break
			}
		}
		if !present {
			entries = append(entries, gitConfigEntry{key: "include.path", value: include})
		}
	}
	// Inherited entries get their own file. Folding them into a file written
	// again later would lose them, because by then they are gone from the
	// environment. A missing include is ignored, so the include is
	// unconditional.
	inheritedPath := filepath.Join(root, "gitconfig-inherited")
	if gitEnvIsSymlink(inheritedPath) {
		return fmt.Errorf("Git configuration %s is a symbolic link", inheritedPath)
	}
	// A second call sees this setup's own include, not inherited settings.
	if parameters, _ := core.LookupEnvironment(environment, "GIT_CONFIG_PARAMETERS"); parameters == sessionGitConfigParameters(root) {
		removeEnvKey(environment, "GIT_CONFIG_PARAMETERS")
	}
	if inherited := takeEnvironmentGitConfig(environment); len(inherited) > 0 {
		if err := writeGitConfig(inheritedPath, inherited); err != nil {
			return err
		}
	}

	// The empty value clears image, user and inherited helpers before the
	// absolute Hel helper is added. Settings later in a file win, so these
	// outrank every file it includes.
	// Git runs the helper through its own shell, which takes a Windows path
	// with forward slashes.
	helper := "!" + core.PosixQuote(filepath.ToSlash(paths.wrapper)) + " auth git-credential"
	var helpers []gitConfigEntry
	for _, entry := range core.GithubCredentialHelperConfig(helper) {
		helpers = append(helpers, gitConfigEntry{key: entry[0], value: entry[1]})
	}

	// Git applies GIT_CONFIG_PARAMETERS after every configuration file, so
	// inherited entries keep the command scope they had, above the
	// repository's own settings, and the helpers after them still win. The
	// global file keeps the helpers too, for a process that loses
	// GIT_CONFIG_PARAMETERS: a whole variable, which a harness can drop but
	// not deliver in part.
	commandEntries := append([]gitConfigEntry{{key: "include.path", value: inheritedPath}}, helpers...)
	return writeSessionGitConfig(root, environment, append(entries, helpers...), commandEntries)
}

// Host resets cover generic http.extraheader. The launchers also reset
// more specific URL keys active in the repository at invocation time.
func githubAuthenticationResets(credentialFree bool) []gitConfigEntry {
	var entries []gitConfigEntry
	for _, host := range githubCredentialHosts {
		entries = append(entries, gitConfigEntry{key: "http.https://" + host + ".extraheader"})
		if credentialFree {
			entries = append(entries, gitConfigEntry{key: "credential.https://" + host + ".helper"})
		}
	}
	return entries
}

func writeSessionGitConfig(root string, environment map[string]string, global, command []gitConfigEntry) error {
	if err := writeGitConfig(filepath.Join(root, gitConfigCommandFile), command); err != nil {
		return err
	}
	if err := writeGitConfig(newGithubCliPaths(root).gitConfig, global); err != nil {
		return err
	}
	applyGitConfigEnvironment(root, environment)
	return nil
}

func applyGitConfigEnvironment(root string, environment map[string]string) {
	applyEnvOverrides(environment, map[string]string{
		"GIT_CONFIG_GLOBAL":     newGithubCliPaths(root).gitConfig,
		"GIT_CONFIG_PARAMETERS": sessionGitConfigParameters(root),
	})
}

func writeGitConfig(path string, entries []gitConfigEntry) error {
	if gitEnvIsSymlink(path) {
		return fmt.Errorf("Git configuration %s is a symbolic link", path)
	}
	rendered, err := renderGitConfig(entries)
	if err != nil {
		return err
	}
	if err := core.AtomicWriteExisting(path, []byte(rendered)); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// gitConfigCommandFile is the setup's file that GIT_CONFIG_PARAMETERS
// includes at command scope.
const gitConfigCommandFile = "gitconfig-command"

// sessionGitConfigParameters is the GIT_CONFIG_PARAMETERS of a session
// whose Git setup is at setup. It uses the `'key=value'`
// form, which every Git that reads the variable accepts, and a missing file
// is ignored, so a setup written before this file existed works as before.
func sessionGitConfigParameters(setup string) string {
	return core.PosixQuote("include.path=" + filepath.ToSlash(filepath.Join(setup, gitConfigCommandFile)))
}

// takeEnvironmentGitConfig moves inherited GIT_CONFIG_COUNT and
// GIT_CONFIG_PARAMETERS entries out of the environment and into
// configuration entries, in the order Git applies them. They must not stay
// behind: Git applies them after the session's configuration files, so they
// would outrank its credential helpers, and a harness that drops only some of
// the GIT_CONFIG_COUNT variables would leave Git a count it cannot satisfy,
// which fails every git command rather than only losing a setting.
func takeEnvironmentGitConfig(environment map[string]string) []gitConfigEntry {
	count := 0
	if key, text, ok := core.LookupEnvironmentKey(environment, "GIT_CONFIG_COUNT"); ok {
		removeEnvKey(environment, key)
		parsed, err := strconv.ParseUint(text, 10, strconv.IntSize)
		if err != nil {
			slog.Warn("ignoring inherited Git configuration with an unparsable count",
				"count", text, "error", gitEnvParseIntError(text, err))
		} else {
			count = int(parsed)
		}
	}
	entries := make([]gitConfigEntry, 0, min(count, len(environment)))
	for index := range count {
		keyName := fmt.Sprintf("GIT_CONFIG_KEY_%d", index)
		valueName := fmt.Sprintf("GIT_CONFIG_VALUE_%d", index)
		actualKey, key, hasKey := core.LookupEnvironmentKey(environment, keyName)
		removeEnvKey(environment, actualKey)
		actualValue, value, hasValue := core.LookupEnvironmentKey(environment, valueName)
		removeEnvKey(environment, actualValue)
		if hasKey && hasValue {
			entries = append(entries, gitConfigEntry{key: key, value: value})
			continue
		}
		// An incomplete pair cannot be recovered, and the session is more
		// useful without it than refusing to start.
		slog.Warn("ignoring an incomplete inherited Git configuration entry",
			"key_name", keyName, "value_name", valueName)
	}
	if key, text, ok := core.LookupEnvironmentKey(environment, "GIT_CONFIG_PARAMETERS"); ok {
		removeEnvKey(environment, key)
		parameters, err := parseGitConfigParameters(text)
		if err != nil {
			// Git refuses the whole variable, so every git command failed with
			// it; the session is more useful without it than refusing to start.
			slog.Warn("ignoring inherited Git configuration parameters Git cannot parse", "error", err)
		}
		entries = append(entries, parameters...)
	}
	for name := range environment {
		if isInheritedGitConfigName(name) {
			removeEnvKey(environment, name)
		}
	}
	// Git takes some settings that a configuration file cannot hold, such as
	// a value with a carriage return. Dropping one costs only that setting.
	return slices.DeleteFunc(entries, func(entry gitConfigEntry) bool {
		if _, err := renderGitConfig([]gitConfigEntry{entry}); err != nil {
			slog.Warn("ignoring an inherited Git configuration entry a configuration file cannot hold", "key", entry.key)
			return true
		}
		return false
	})
}

// isInheritedGitConfigName is whether name, as written in an environment of
// this machine, is one of the variables through which Git takes configuration
// from its environment: GIT_CONFIG_COUNT with its GIT_CONFIG_KEY_<n> and
// GIT_CONFIG_VALUE_<n>, or GIT_CONFIG_PARAMETERS.
func isInheritedGitConfigName(name string) bool {
	if runtime.GOOS == "windows" {
		name = strings.ToUpper(name)
	}
	return name == "GIT_CONFIG_COUNT" || name == "GIT_CONFIG_PARAMETERS" ||
		isIndexedGitConfigName(name, "KEY") || isIndexedGitConfigName(name, "VALUE")
}

// parseGitConfigParameters reads GIT_CONFIG_PARAMETERS as Git's
// parse_config_env_list does: single-quoted words separated by whitespace,
// each either `'key=value'` (the form Git wrote before 2.31) or `'key'='value'`,
// where `'key'` alone or `'key'=` is a setting without a value. It returns
// nothing when Git would refuse the text, since Git then applies none of it.
func parseGitConfigParameters(text string) ([]gitConfigEntry, error) {
	var entries []gitConfigEntry
	bogus := errors.New("bogus format in GIT_CONFIG_PARAMETERS")
	for rest := text; rest != ""; rest = strings.TrimLeft(rest, gitSpace) {
		word, after, ok := gitDequoteStep(rest)
		if !ok {
			return nil, bogus
		}
		rest = after
		var entry gitConfigEntry
		switch {
		case rest == "" || strings.ContainsRune(gitSpace, rune(rest[0])):
			// `'key=value'`: Git splits at the first `=` and trims the key.
			key, value, found := strings.Cut(word, "=")
			entry = gitConfigEntry{key: strings.Trim(key, gitSpace), value: value, implicit: !found}
		case rest[0] == '=':
			rest = rest[1:]
			switch {
			case rest == "" || strings.ContainsRune(gitSpace, rune(rest[0])):
				entry = gitConfigEntry{key: word, implicit: true}
			case rest[0] == '\'':
				value, after, ok := gitDequoteStep(rest)
				if !ok || after != "" && !strings.ContainsRune(gitSpace, rune(after[0])) {
					return nil, bogus
				}
				entry, rest = gitConfigEntry{key: word, value: value}, after
			default:
				return nil, bogus
			}
		default:
			return nil, bogus
		}
		if entry.key == "" {
			return nil, errors.New("empty key in GIT_CONFIG_PARAMETERS")
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// gitSpace is what Git's own isspace accepts.
const gitSpace = " \t\n\r"

// gitDequoteStep reads the single-quoted word at the start of text as Git's
// sq_dequote_step does: outside the quotes, only `\'` and `\!` followed by a
// new opening quote continue the word. It returns the word and the text after
// it.
func gitDequoteStep(text string) (word, rest string, ok bool) {
	if !strings.HasPrefix(text, "'") {
		return "", "", false
	}
	var dequoted strings.Builder
	text = text[1:]
	for {
		end := strings.IndexByte(text, '\'')
		if end < 0 {
			return "", "", false
		}
		dequoted.WriteString(text[:end])
		text = text[end+1:]
		if len(text) >= 3 && text[0] == '\\' && (text[1] == '\'' || text[1] == '!') && text[2] == '\'' {
			dequoted.WriteByte(text[1])
			text = text[3:]
			continue
		}
		return dequoted.String(), text, true
	}
}

// isIndexedGitConfigName is whether name is GIT_CONFIG_<kind>_<digits>.
func isIndexedGitConfigName(name, kind string) bool {
	rest, ok := strings.CutPrefix(name, "GIT_CONFIG_")
	if !ok {
		return false
	}
	if rest, ok = strings.CutPrefix(rest, kind); !ok {
		return false
	}
	index, ok := strings.CutPrefix(rest, "_")
	if !ok || index == "" {
		return false
	}
	for _, digit := range index {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

// renderGitConfig renders entries as a Git configuration file. Keys arrive
// in the `section.subsection.key` form `GIT_CONFIG_KEY_*` and `git -c`
// accept.
func renderGitConfig(entries []gitConfigEntry) (string, error) {
	var text strings.Builder
	text.WriteString("# Written by Mjolnir for this session; edits are overwritten.\n")
	openSection, open := "", false
	for _, entry := range entries {
		section, name, err := splitGitConfigKey(entry.key)
		if err != nil {
			return "", err
		}
		if !open || openSection != section {
			text.WriteString(section + "\n")
			openSection, open = section, true
		}
		if entry.implicit {
			text.WriteString("\t" + name + "\n")
			continue
		}
		quoted, err := quoteGitConfigValue(entry.value)
		if err != nil {
			return "", err
		}
		text.WriteString("\t" + name + " = " + quoted + "\n")
	}
	return text.String(), nil
}

// splitGitConfigKey splits a configuration key into its rendered section
// header and its name.
func splitGitConfigKey(key string) (header, name string, err error) {
	section, rest, found := strings.Cut(key, ".")
	if !found {
		return "", "", fmt.Errorf("Git configuration key %s names no section", sessionConfigDebugString(key))
	}
	var subsection *string
	name = rest
	if index := strings.LastIndex(rest, "."); index >= 0 {
		value := rest[:index]
		subsection, name = &value, rest[index+1:]
	}
	for _, part := range [...]struct{ text, label string }{{section, "section"}, {name, "name"}} {
		usable := part.text != ""
		for _, character := range part.text {
			if !gitEnvIsASCIIAlphanumeric(character) && character != '-' {
				usable = false
				break
			}
		}
		if !usable {
			return "", "", fmt.Errorf("Git configuration key %s has an unusable %s", sessionConfigDebugString(key), part.label)
		}
	}
	if subsection == nil {
		return "[" + section + "]", name, nil
	}
	// A subsection name keeps its own quoting rules: only a backslash and a
	// double quote are escapes, so no other character may be encoded.
	for _, character := range *subsection {
		if gitEnvIsControl(character) {
			return "", "", fmt.Errorf("Git configuration key %s has a control character %s in its subsection",
				sessionConfigDebugString(key), gitEnvDebugChar(character))
		}
	}
	return "[" + section + " \"" + escapeGitConfigText(*subsection) + "\"]", name, nil
}

func quoteGitConfigValue(value string) (string, error) {
	var quoted strings.Builder
	quoted.Grow(len(value) + 2)
	quoted.WriteByte('"')
	for _, character := range value {
		switch {
		case character == '\\':
			quoted.WriteString(`\\`)
		case character == '"':
			quoted.WriteString(`\"`)
		case character == '\n':
			quoted.WriteString(`\n`)
		case character == '\t':
			quoted.WriteString(`\t`)
		case character == '\b':
			quoted.WriteString(`\b`)
		case gitEnvIsControl(character):
			// Git has no escape for any other control character.
			return "", fmt.Errorf("Git configuration value %s has a control character %s",
				sessionConfigDebugString(value), gitEnvDebugChar(character))
		default:
			quoted.WriteRune(character)
		}
	}
	quoted.WriteByte('"')
	return quoted.String(), nil
}

func escapeGitConfigText(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, `\`, `\\`), `"`, `\"`)
}

// gitEnvIsSymlink is whether path itself is a symbolic link (Rust:
// symlink_metadata(path).is_ok_and(|m| m.file_type().is_symlink())).
func gitEnvIsSymlink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

func gitEnvIsASCIIAlphanumeric(character rune) bool {
	return character >= '0' && character <= '9' ||
		character >= 'a' && character <= 'z' ||
		character >= 'A' && character <= 'Z'
}

// gitEnvIsControl is Rust's char::is_control: the Unicode Cc category.
func gitEnvIsControl(character rune) bool {
	return unicode.Is(unicode.Cc, character)
}

// gitEnvDebugChar formats a character as Rust's `{:?}` does for a char.
func gitEnvDebugChar(character rune) string {
	switch character {
	case '\t':
		return `'\t'`
	case '\r':
		return `'\r'`
	case '\n':
		return `'\n'`
	case '\\':
		return `'\\'`
	case '\'':
		return `'\''`
	case 0:
		return `'\0'`
	}
	if !unicode.IsGraphic(character) || unicode.In(character, unicode.Mn, unicode.Me) {
		return fmt.Sprintf(`'\u{%x}'`, character)
	}
	return "'" + string(character) + "'"
}

// gitEnvParseIntError is the Display of Rust's ParseIntError for text that
// failed to parse as an unsigned integer.
func gitEnvParseIntError(text string, err error) string {
	if text == "" {
		return "cannot parse integer from empty string"
	}
	var numeric *strconv.NumError
	if errors.As(err, &numeric) && errors.Is(numeric.Err, strconv.ErrRange) {
		return "number too large to fit in target type"
	}
	return "invalid digit found in string"
}
