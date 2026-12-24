// Port of mj-harness-install/src/login_environment.rs.

// Target-account shell exports, isolated from the process that launched
// Mjolnir.
//
// Discovery starts the account's shell as an interactive login shell, the way
// a terminal starts it, so the version managers people actually install (nvm,
// pyenv, asdf, mise, volta, sdkman, Homebrew on Linux) put their tools on
// `PATH`. The shell still starts from a cleared, seeded environment, so
// nothing the launcher exported can leak into a session.

package harnessinstall

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// LoginEnvironmentEnvironment is Rust's `login_environment::Environment`
// (prefixed: `Environment` is config/secrets' name).
type LoginEnvironmentEnvironment = map[string]string

// loginEnvironmentCache is Rust's static `ENVIRONMENT`: successful discovery,
// shared by session launches in this process. mu is held across discovery,
// as OnceCell::get_or_try_init makes concurrent callers wait for one
// initialization.
var loginEnvironmentCache struct {
	mu    sync.Mutex
	value LoginEnvironmentEnvironment
	set   bool
	// containerHome is the HOME the session's container was created with, or
	// "" outside a container (ContainerHomeEnvironment).
	containerHome string
}

// ContainerHomeEnvironment carries the HOME a container was created with
// across the worker's re-exec, which replaces HOME with the login account's.
// InitializeFromParent takes it out of the environment, so no process the
// worker starts sees it.
const ContainerHomeEnvironment = "MJ_CONTAINER_HOME"

// ContainerHome is the HOME the session's container was created with, or ""
// outside a container.
func ContainerHome() string {
	loginEnvironmentCache.mu.Lock()
	defer loginEnvironmentCache.mu.Unlock()
	return loginEnvironmentCache.containerHome
}

// InitializeFromParent: the worker's internal re-exec passes a resolved
// environment explicitly. Seed the cache before starting its runtime, without
// another shell startup. Only that re-exec may call this: a process
// environment is not a login environment, so tests resolve through Resolve
// like every other launch.
func InitializeFromParent() error {
	environment := LoginEnvironmentEnvironment{}
	for _, entry := range os.Environ() {
		// As Rust's vars_os, a leading '=' (a Windows drive directory entry)
		// belongs to the name.
		index := strings.IndexByte(entry[min(1, len(entry)):], '=')
		name, value := entry, ""
		if index >= 0 {
			index += min(1, len(entry))
			name, value = entry[:index], entry[index+1:]
		}
		if !utf8.ValidString(name) {
			return errors.New("login environment name is not UTF-8")
		}
		if !utf8.ValidString(value) {
			return errors.New("login environment value is not UTF-8")
		}
		environment[name] = value
	}
	containerHome := environment[ContainerHomeEnvironment]
	delete(environment, ContainerHomeEnvironment)
	if err := os.Unsetenv(ContainerHomeEnvironment); err != nil {
		return fmt.Errorf("remove %s from the worker's environment: %w", ContainerHomeEnvironment, err)
	}
	if err := Initialize(environment); err != nil {
		return err
	}
	loginEnvironmentCache.mu.Lock()
	defer loginEnvironmentCache.mu.Unlock()
	loginEnvironmentCache.containerHome = containerHome
	return nil
}

// Initialize makes environment the one Resolve returns in this process.
func Initialize(environment LoginEnvironmentEnvironment) error {
	loginEnvironmentCache.mu.Lock()
	defer loginEnvironmentCache.mu.Unlock()
	if loginEnvironmentCache.set {
		return errors.New("login environment already initialized")
	}
	loginEnvironmentCache.value = environment
	loginEnvironmentCache.set = true
	return nil
}

// Resolve: successful discovery is shared by session launches in this
// process. Failed startup is reported and may be retried; it never authorizes
// ambient inheritance. The returned map is shared; callers must not modify
// it.
func Resolve(ctx context.Context) (LoginEnvironmentEnvironment, error) {
	loginEnvironmentCache.mu.Lock()
	defer loginEnvironmentCache.mu.Unlock()
	if loginEnvironmentCache.set {
		return loginEnvironmentCache.value, nil
	}
	type discovered struct {
		environment LoginEnvironmentEnvironment
		err         error
	}
	cancellation := core.PreparationCancellation(ctx)
	result, err := core.SpawnBlockingIn(ctx, func() discovered {
		environment, err := Discover(cancellation)
		return discovered{environment, err}
	}).Join(ctx)
	if err != nil {
		return nil, fmt.Errorf("target login environment task failed: %w", err)
	}
	if result.err != nil {
		return nil, result.err
	}
	loginEnvironmentCache.value = result.environment
	loginEnvironmentCache.set = true
	return result.environment, nil
}

func WithOverrides(ctx context.Context, overrides LoginEnvironmentEnvironment) (LoginEnvironmentEnvironment, error) {
	resolved, err := Resolve(ctx)
	if err != nil {
		return nil, err
	}
	environment := make(LoginEnvironmentEnvironment, len(resolved)+len(overrides))
	for name, value := range resolved {
		environment[name] = value
	}
	for name, value := range overrides {
		environment[name] = value
	}
	return environment, nil
}

// OverlayImageEnvironment restores the container image's declared
// environment onto a discovered login environment.
//
// A login shell started with a minimal seed reproduces only what a profile
// script exports. An image that declares variables with `ENV` (for example
// `RUSTUP_HOME` or `PLAYWRIGHT_BROWSERS_PATH`) rather than through
// `/etc/profile.d` therefore loses them, and processes the worker launches
// resolve their toolchains against the wrong locations. In a fresh container
// the worker's own process environment is exactly the image's `ENV` plus the
// values the controller passed at `run`, with no host pollution, because the
// container is a clean namespace. This carries the keys discovered lacks from
// that ambient environment: keys the login shell already produced (such as
// `HOME`) are left untouched, launcher and shell internals are never carried,
// and credentials are left to the controller's own token mechanism. `PATH` is
// the one key both sides contribute to: the login shell always has one, so the
// image's entries follow it (appendImagePath). The caller applies its
// deliberate `target_environment` on top, so those still win.
//
// This must only run for container targets, where the ambient environment is
// the image's. On a bare or localhost target the ambient environment is the
// user's shell, and carrying it would defeat the isolation Discover exists to
// provide.
func OverlayImageEnvironment(discovered LoginEnvironmentEnvironment, ambient iter.Seq2[string, string]) {
	for name, value := range ambient {
		if name == "PATH" {
			if path := appendImagePath(discovered[name], value); path != "" {
				discovered[name] = path
			}
			continue
		}
		if _, ok := discovered[name]; ok || !carriesImageVariable(name) {
			continue
		}
		discovered[name] = value
	}
}

// appendImagePath is login, unchanged, followed by the entries of the image's
// PATH that login lacks (#2321). Coming last, they never change which program
// a command that login already finds runs.
//
// Only absolute entries are carried. An empty or relative one names a place in
// whatever directory a program runs in, which for a session is the checkout.
func appendImagePath(login, image string) string {
	entries := filepath.SplitList(login)
	path := login
	for _, entry := range filepath.SplitList(image) {
		if !filepath.IsAbs(entry) || slices.ContainsFunc(entries, func(existing string) bool { return core.PathEqual(existing, entry) }) {
			continue
		}
		entries = append(entries, entry)
		if path != "" {
			path += string(os.PathListSeparator)
		}
		path += entry
	}
	return path
}

// carriesImageVariable reports whether an ambient variable is part of the
// image's contract rather than launcher noise or a credential handled
// elsewhere.
func carriesImageVariable(name string) bool {
	switch name {
	case "",
		// Shell bookkeeping the login shell already re-derives for itself.
		"_", "SHLVL", "PWD", "OLDPWD",
		// Tokens flow through the session's token file, not the image
		// contract: the worker keeps the container's token there before its
		// re-exec, and the controller's credential sync updates it.
		"GH_TOKEN", "GITHUB_TOKEN":
		return false
	}
	// The worker's own launcher and re-exec internals.
	return !strings.HasPrefix(name, "MJ_")
}

// ApplyTargetSettings puts a launch's target settings on top of the account's
// environment, then pins the global mise configuration
// (pinMiseConfigDirectory). A harness's staged home is not in either, so what
// the result says about XDG_CONFIG_HOME and XDG_DATA_HOME is the account's.
//
// host is the system the worker runs on. containerHome is the HOME the
// container was created with, or "" outside a container.
func ApplyTargetSettings(host core.SshHostOs, environment, settings LoginEnvironmentEnvironment, containerHome string) {
	// mise takes its home from HOME on Unix. On Windows it asks the system
	// for the account's profile directory, so a USERPROFILE among the target
	// settings does not move it.
	home, _ := core.LookupEnvironmentForTarget(environment, "USERPROFILE", host)
	core.ApplyEnvironmentForTarget(environment, settings, host)
	if !host.IsWindows() {
		home = environment["HOME"]
	}
	pinMiseConfigDirectory(host, environment, home, containerHome)
}

// pinMiseConfigDirectory exports MISE_CONFIG_DIR, so that every program a
// session starts reads and writes the same global mise configuration. mise
// otherwise finds it through XDG_CONFIG_HOME and HOME, and both vary inside a
// session: some harnesses get a staged XDG_CONFIG_HOME, and a container's own
// HOME can differ from the login account's (Podman sessions run as root with
// HOME=/home/hel). Tools pinned only in the directory mise misses are then
// reported as having no version (#1907).
//
// environment is the login environment with the target settings applied, and
// home is the directory mise takes as the account's home. The directory is
// the login account's, unless that is missing or empty and the container's is
// not. An explicit choice is kept.
//
// A leading "~" is expanded here as mise expands it, because this function
// reads the directory. The rest of the path is not cleaned: ".." after a
// symbolic link would name another directory. A path mise would read relative
// to its working directory, such as "~user", is not exported.
//
// Any entry in the login account's directory keeps it, whether or not mise
// would read it. Which files mise reads depends on its version, MISE_ENV and
// the project, and a rule here that missed one would take a working session's
// pins away. Counting one too many leaves the session as it was before the
// container's directory was considered, and the log names both.
func pinMiseConfigDirectory(host core.SshHostOs, environment LoginEnvironmentEnvironment, home, containerHome string) {
	for _, name := range []string{"MISE_CONFIG_DIR", "MISE_GLOBAL_CONFIG_FILE"} {
		if value, _ := core.LookupEnvironmentForTarget(environment, name, host); value != "" {
			return
		}
	}
	configHome, _ := core.LookupEnvironmentForTarget(environment, "XDG_CONFIG_HOME", host)
	if configHome == "" {
		configHome = core.PathPushForSSH(host, home, ".config")
	}
	configHome, err := core.ExpandHome(configHome, &home)
	if err != nil || !core.IsAbsoluteIncludingUNCForSSH(host, configHome) {
		return
	}
	directory := core.PathPushForSSH(host, configHome, "mise")
	container := filepath.Join(containerHome, ".config", "mise")
	if filepath.IsAbs(container) && container != directory {
		if entries, _ := os.ReadDir(container); len(entries) > 0 {
			entries, err := os.ReadDir(directory)
			if len(entries) == 0 && (err == nil || errors.Is(err, fs.ErrNotExist)) {
				directory = container
			} else {
				slog.Info("using the login account's mise configuration instead of the container's",
					"login_config", directory, "container_config", container)
			}
		}
	}
	core.SetEnvironmentForTarget(environment, "MISE_CONFIG_DIR", directory, host)
}

// MiseDataDirectory is the MISE_DATA_DIR that makes mise keep an account's
// installed tools and shims where it does when the variable is unset. account
// is an environment whose XDG_DATA_HOME is still the account's, not a staged
// harness home's, on a machine that runs host. "" when the environment names
// no home.
//
// The account's part of the path is never judged or cleaned: only mise knows
// what it means. mise expands a leading "~" itself, so cleaning
// "~/../shared" would name another directory.
func MiseDataDirectory(host core.SshHostOs, account LoginEnvironmentEnvironment) string {
	names, homeName, leaf := []string{"XDG_DATA_HOME"}, "HOME", ".local/share"
	if host.IsWindows() {
		names, homeName, leaf = append(names, "LOCALAPPDATA"), "USERPROFILE", `AppData\Local`
	}
	dataHome := ""
	for _, name := range names {
		if dataHome == "" {
			dataHome, _ = core.LookupEnvironmentForTarget(account, name, host)
		}
	}
	if dataHome == "" {
		home, _ := core.LookupEnvironmentForTarget(account, homeName, host)
		if home == "" {
			return ""
		}
		dataHome = core.PathPushForSSH(host, home, leaf)
	}
	return core.PathPushForSSH(host, dataHome, "mise")
}

// ContainerMiseInstalls is the directory of the tools mise installed under
// containerHome, for MISE_SHARED_INSTALL_DIRS. An image that ran
// `mise use --global` as the container's user has its tools there, while mise
// looks under the login account's home (#2254). "" when there are none, or
// when account's own data directory is the same one.
//
// mise only reads a shared directory, after its own, so tools a session
// installed under the login account's home stay in use and later installs
// still go there. Moving MISE_DATA_DIR instead would hide those tools. mise
// older than 2026.3.9 ignores the variable.
func ContainerMiseInstalls(account LoginEnvironmentEnvironment, containerHome string) string {
	if !filepath.IsAbs(containerHome) {
		return ""
	}
	data := filepath.Join(containerHome, ".local", "share", "mise")
	installs := filepath.Join(data, "installs")
	entries, err := os.ReadDir(installs)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("could not read the container's mise tools; the session does not use them",
			"path", installs, "error", err)
	}
	// mise keeps an index beside the tools, in a file whose name starts with
	// a dot.
	if !slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return !strings.HasPrefix(entry.Name(), ".") }) {
		return ""
	}
	home := account["HOME"]
	own, err := core.ExpandHome(MiseDataDirectory(core.SshHostOsPosix, account), &home)
	if err == nil {
		ownInfo, ownErr := os.Stat(own)
		dataInfo, dataErr := os.Stat(data)
		if ownErr == nil && dataErr == nil && os.SameFile(ownInfo, dataInfo) {
			return ""
		}
	}
	return installs
}

// Bootstrap is the minimal account identity for recovery that must not
// depend on shell startup. It requires a Unix account.
func Bootstrap() (LoginEnvironmentEnvironment, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("target login environment requires a Unix account")
	}
	account, err := accountCurrent(context.Background())
	if err != nil {
		return nil, err
	}
	return account.environment()
}

// LoginEnvironmentProbeTimeout is how long the login-shell probe may run. The
// probe reproduces everything a terminal session pays at shell startup —
// version managers, profile scripts, prompt setup — so on a loaded host it
// can take far longer than a profile read, and any fixed budget smaller than
// the worker-startup budget fails spawns that the controller's own wait would
// have outlasted.
//
// This budget is the controller's worker-startup ceiling
// (`WORKER_STARTUP_CONNECT_CEILING`, 300s) minus 60s the launch itself can
// spend reaching the probe on a loaded machine, so the probe deadline always
// fires before the startup wait would give up on a living worker. While the
// probe runs, the worker records the WorkerStartupStepLoginEnvironment
// startup step, and the startup wait defers to this deadline for exactly
// that step; the test
// `login_probe_deadline_fits_inside_the_worker_startup_ceiling` pins the
// ordering so the two cannot silently disagree. The probe records its own
// exit when the deadline passes, so the worker's own sentence, not the wait
// giving up, is what a too-slow startup reports. The 240s comes from that
// measured ceiling; it is not an independent guess at how long a shell may
// take.
const LoginEnvironmentProbeTimeout = 240 * time.Second

// Discover reproduces the account's terminal environment: on Unix through
// its login shell, on Windows through the account's registry-backed
// environment block (CreateEnvironmentBlock with bInherit = FALSE).
// Cancelling ctx stops the account lookup and the login shell; the environment
// block needs no probe, so Windows does not use ctx.
func Discover(ctx context.Context) (LoginEnvironmentEnvironment, error) {
	if runtime.GOOS == "windows" {
		return discoverWindowsAccount()
	}
	started := time.Now()
	account, err := accountCurrent(ctx)
	if err != nil {
		return nil, err
	}
	shell := account.shell
	environment, err := discoverAccount(account, LoginEnvironmentProbeTimeout, ctx)
	if err != nil {
		return nil, err
	}
	pathEntries := 0
	if path, ok := environment["PATH"]; ok {
		pathEntries = len(filepath.SplitList(path))
	}
	slog.Info("resolved the account's shell environment",
		"shell", shell,
		"elapsed_ms", uint64(time.Since(started).Milliseconds()),
		"path_entries", pathEntries)
	return environment, nil
}

// AccountShell is the shell the probe starts, for diagnostics that explain
// where a session's environment came from.
func AccountShell() (string, error) {
	if runtime.GOOS == "windows" {
		return "", errors.New("target shell environment requires a Unix account")
	}
	account, err := accountCurrent(context.Background())
	if err != nil {
		return "", err
	}
	return account.shell, nil
}

// AccountName is the effective user's account name from the account
// database, as Node's `os.userInfo().username` reports it.
func AccountName() (string, error) {
	if runtime.GOOS == "windows" {
		return "", errors.New("account names come from the Unix account database")
	}
	account, err := accountCurrent(context.Background())
	if err != nil {
		return "", err
	}
	return account.user, nil
}

// Account is Unix-only in Rust.
type Account struct {
	user  string
	home  string
	shell string
}

func (a Account) environment() (LoginEnvironmentEnvironment, error) {
	if !utf8.ValidString(a.shell) {
		return nil, errors.New("target shell path is not UTF-8")
	}
	if !utf8.ValidString(a.home) {
		return nil, errors.New("target home path is not UTF-8")
	}
	return LoginEnvironmentEnvironment{
		"HOME":    a.home,
		"USER":    a.user,
		"LOGNAME": a.user,
		"SHELL":   a.shell,
		"PATH":    accountSystemPath,
	}, nil
}

// accountSystemPath is the account's bootstrap PATH, and where the
// account-database tools are found.
const accountSystemPath = "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

// accountTool is the account-database tool name in accountSystemPath. Rust
// reads the account through getpwuid_r, which the caller's PATH cannot
// change; a worker started from a launcher with a foreign PATH must still
// find its own account.
func accountTool(name string) (string, error) {
	for _, directory := range filepath.SplitList(accountSystemPath) {
		candidate := filepath.Join(directory, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("read target account: %s is not installed in %s", name, accountSystemPath)
}

// accountCurrent reads the effective user's entry from the account
// database. With the test-hooks build, `MJ_TEST_ACCOUNT_SHELL` lets a
// subprocess fixture substitute a deliberately slow shell.
//
// Rust calls getpwuid_r, which consults every name service the system is
// configured with. Go has no such call without cgo, so the entry comes from
// the system's own account-database tool: `getent passwd` (NSS) or, on
// macOS, Directory Services through `dscl`.
func accountCurrent(ctx context.Context) (Account, error) {
	var account Account
	var err error
	if runtime.GOOS == "darwin" {
		account, err = accountFromDirectoryServices(ctx)
	} else {
		account, err = accountFromNameService(ctx)
	}
	if err != nil {
		return Account{}, err
	}
	if account.shell == "" {
		account.shell = "/bin/sh"
	}
	// Let a subprocess fixture substitute a deliberately slow shell.
	if core.TestHooksEnabled() {
		if shell, ok := os.LookupEnv("MJ_TEST_ACCOUNT_SHELL"); ok {
			account.shell = shell
		}
	}
	return account, nil
}

// accountFromNameService reads `getent passwd <euid>`:
// name:password:uid:gid:gecos:home:shell.
func accountFromNameService(ctx context.Context) (Account, error) {
	getent, err := accountTool("getent")
	if err != nil {
		return Account{}, err
	}
	output, err := core.Capture(ctx, exec.Command(getent, "passwd", strconv.Itoa(os.Geteuid())))
	if err != nil {
		return Account{}, fmt.Errorf("read target account: %w", err)
	}
	// getent exits 2 when the key is absent from the database.
	if output.Status != nil && output.Status.ExitCode() == 2 {
		return Account{}, errors.New("target account is absent from the account database")
	}
	if output.Status == nil || !output.Status.Success() {
		return Account{}, fmt.Errorf("read target account: getent exited with %v", output.Status)
	}
	line, _, _ := strings.Cut(string(output.Stdout), "\n")
	fields := strings.Split(line, ":")
	if len(fields) != 7 {
		return Account{}, errors.New("read target account: malformed account database entry")
	}
	if !utf8.ValidString(line) {
		return Account{}, errors.New("read target account: entry is not UTF-8")
	}
	return Account{user: fields[0], home: fields[5], shell: fields[6]}, nil
}

// accountFromDirectoryServices reads the account's name and home through the
// system library (os/user uses getpwuid_r on macOS) and its shell from
// Directory Services.
func accountFromDirectoryServices(ctx context.Context) (Account, error) {
	current, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil {
		var unknown user.UnknownUserIdError
		if errors.As(err, &unknown) {
			return Account{}, errors.New("target account is absent from the account database")
		}
		return Account{}, fmt.Errorf("read target account: %w", err)
	}
	output, err := core.Capture(ctx, exec.Command("/usr/bin/dscl", ".", "-read", "/Users/"+current.Username, "UserShell"))
	if err != nil {
		return Account{}, fmt.Errorf("read target account: %w", err)
	}
	if output.Status == nil || !output.Status.Success() {
		return Account{}, fmt.Errorf("read target account: dscl exited with %v", output.Status)
	}
	shell := ""
	for _, line := range strings.Split(string(output.Stdout), "\n") {
		if value, ok := strings.CutPrefix(line, "UserShell:"); ok {
			shell = strings.TrimSpace(value)
		}
	}
	return Account{user: current.Username, home: current.HomeDir, shell: shell}, nil
}

// discoverAccount reproduces the environment a terminal gives this account.
//
// POSIX shells use `-l` to read login startup files (`/etc/profile`,
// `~/.zprofile`). C shells instead identify a login shell by a leading dash
// in `argv[0]` (`-tcsh` or `-csh`) and reject `-l`. In both families, `-i`
// reads the interactive startup files (`~/.zshrc`, `~/.bashrc`,
// `~/.tcshrc`) where version managers install themselves. A terminal starts
// a single shell that is both, so the probe starts the account's shell the
// same way.
func discoverAccount(account Account, timeout time.Duration, cancellation context.Context) (LoginEnvironmentEnvironment, error) {
	// Every caller starts an interactive shell in an owned process group.
	// Its terminal policy must be the same with or without cancellation.
	executor := core.CancellableProcessExecutorWithTimeout(timeout).WithForegroundTerminal().WithCancellation(cancellation)
	var nonceBytes [16]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return nil, fmt.Errorf("create login capture marker: %v", err)
	}
	nonce := hex.EncodeToString(nonceBytes[:])
	marker := "\x00MJ_LOGIN_" + nonce + "\x00"
	// Absolute env prevents a profile alias or PATH change from replacing the
	// exporter. exec avoids logout hooks being appended to the captured records.
	script := "printf '\\000MJ_LOGIN_" + nonce + "\\000'; exec /usr/bin/env -0"
	probe, err := loginShellCommand(account.shell, script)
	if err != nil {
		return nil, err
	}
	probe.command.ClearEnv = true
	home := account.home
	probe.command.Cwd = &home
	if probe.command.Env, err = account.environment(); err != nil {
		return nil, err
	}
	var output core.CommandOutput
	if probe.scriptOnStdin {
		output, err = executor.ExecuteWithStdin(&probe.command, strings.NewReader(script))
	} else {
		output, err = executor.Execute(&probe.command)
	}
	if err != nil {
		return nil, err
	}
	// Startup output can contain secrets. Never include it in errors or logs.
	if output.Status != 0 {
		return nil, fmt.Errorf("target login shell exited with status %d", output.Status)
	}
	return loginEnvironmentParse(output.Stdout, []byte(marker))
}

type LoginShellProbe struct {
	command       core.CommandSpec
	scriptOnStdin bool
}

func loginShellCommand(shell, script string) (LoginShellProbe, error) {
	if !utf8.ValidString(shell) {
		return LoginShellProbe{}, errors.New("target shell path is not UTF-8")
	}
	var command core.CommandSpec
	scriptOnStdin := false
	if arg0, ok := cshLoginArgv0(shell); ok {
		// `-c` leaves `$?prompt` unset while startup files run, even with
		// `-i`. C-shell files commonly guard terminal setup with that flag.
		command = core.NewCommandSpec(shell, []string{"-i", "-s"}).Arg0(arg0)
		scriptOnStdin = true
	} else {
		command = core.NewCommandSpec(shell, []string{"-l", "-i", "-c", script})
	}
	return LoginShellProbe{
		command:       command.WithPurpose("initialize target shell environment"),
		scriptOnStdin: scriptOnStdin,
	}, nil
}

func cshLoginArgv0(shell string) (string, bool) {
	switch filepath.Base(shell) {
	case "tcsh":
		return "-tcsh", true
	case "csh":
		return "-csh", true
	}
	return "", false
}

// loginEnvironmentParse is Rust's private `parse` (prefixed: the name is
// activity/question_locator's).
func loginEnvironmentParse(output, marker []byte) (LoginEnvironmentEnvironment, error) {
	position := bytes.Index(output, marker)
	if position < 0 {
		return nil, errors.New("target login shell did not produce an environment frame")
	}
	records := output[position+len(marker):]
	if !bytes.HasSuffix(records, []byte{0}) {
		return nil, errors.New("target login environment was truncated")
	}
	environment := LoginEnvironmentEnvironment{}
	for _, record := range bytes.Split(records[:len(records)-1], []byte{0}) {
		if !utf8.Valid(record) {
			return nil, errors.New("target login environment is not UTF-8")
		}
		name, value, ok := strings.Cut(string(record), "=")
		if !ok {
			return nil, errors.New("invalid target login environment record")
		}
		if name == "" {
			return nil, errors.New("empty target login environment name")
		}
		environment[name] = value
	}
	if environment["PATH"] == "" {
		return nil, errors.New("target login environment has no PATH")
	}
	return environment, nil
}
