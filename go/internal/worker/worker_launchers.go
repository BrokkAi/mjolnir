package worker

// Session launchers: the `gh`, `git`, `git-ssh` and `slopcop` programs a
// session's agent finds first on PATH.
//
// On Linux and macOS they are `sh` scripts (worker_runtime_unix_git_env.go).
// A Windows worker cannot use scripts: PowerShell resolves an extensionless
// file before it considers `git.exe`, cannot run it, and cmd.exe skips it and
// runs the real `git.exe`, so the credential-free rules (#1994) would hold in
// neither shell. A Windows session's launchers are therefore programs: hard
// links of the worker executable named `gh.exe`, `git.exe`, `git-ssh.exe` and
// `slopcop.exe`. The worker starts as a launcher when the name it was started
// under is one of theirs (LauncherName), applies the same rules as the
// script, and runs the real program.
//
// The rules live here in Go only for those links; the Unix scripts are not
// replaced. The tests run the launchers on every platform against a real Git,
// so a rule that drifts from the script's shows as a difference.

import (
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

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const (
	launcherGh      = "gh"
	launcherGit     = "git"
	launcherGitSSH  = "git-ssh"
	launcherSlopcop = "slopcop"

	// ghLauncherSettingsFile and slopcopLauncherSettingsFile sit beside the
	// launcher directory, in the setup the launchers belong to.
	ghLauncherSettingsFile      = "gh-launcher.json"
	slopcopLauncherSettingsFile = "slopcop-launcher.json"

	// gitProbeEnv marks the Git configuration probe, so a `git` on PATH that
	// is this launcher again stops instead of forking without end (ac7ada0c).
	gitProbeEnv = "MJ_GIT_WRAPPER_PROBE"

	// shellEnvironmentMarker is the file a setup keeps beside its launcher
	// directory; a PATH entry whose parent holds it is another session's
	// launcher directory (shellEnvironmentScript, wrapperPreamble).
	shellEnvironmentMarker = "github-shell-env"
)

// sessionLaunchersArePrograms is whether this worker's launchers are links of
// its own executable rather than shell scripts.
const sessionLaunchersArePrograms = runtime.GOOS == "windows"

// launcherExtension is what a launcher's file name ends with.
func launcherExtension() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// launcherPath is the file the launcher called name has in the launcher
// directory bin.
func launcherPath(bin, name string) string {
	return filepath.Join(bin, name+launcherExtension())
}

// githubHosts are the hosts whose credentials a credential-free session
// refuses: Git settings scoped to them are cleared, and SSH to them runs
// without keys, passwords or agent.
var (
	githubCredentialHosts = []string{"github.com", "gist.github.com"}
	githubSSHHosts        = []string{"github.com", "gist.github.com", "ssh.github.com"}
)

// ghLauncherSettings is what the `gh` launcher cannot compute for itself. A
// launcher with a TokenFile follows core.BranchPushGithubCredentialEnv when a
// branch push sets it; a credential-free one ignores it.
type ghLauncherSettings struct {
	// CredentialFree runs gh with no token and a new, empty configuration
	// directory for each call. Otherwise gh gets the session's latest token from TokenFile.
	CredentialFree bool   `json:"credential_free"`
	TokenFile      string `json:"token_file,omitempty"`
}

// slopcopLauncherSettings is what the `slopcop` launcher cannot compute.
type slopcopLauncherSettings struct {
	// Login is the file whose first two lines are the slopcop token and
	// service.
	Login string `json:"login"`
	// RestoreConfigHome gives slopcop the person's own XDG_CONFIG_HOME
	// (PersonConfigHome), or none when that is nil.
	RestoreConfigHome bool    `json:"restore_config_home,omitempty"`
	PersonConfigHome  *string `json:"person_config_home,omitempty"`
}

// writeLauncherSettings stores settings for a launcher of the setup.
func writeLauncherSettings(setup, file string, settings any) error {
	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	path := filepath.Join(setup, file)
	if gitEnvIsSymlink(path) {
		return fmt.Errorf("launcher settings %s is a symbolic link", path)
	}
	return core.AtomicWriteExisting(path, data)
}

func readLauncherSettings(setup, file string, settings any) error {
	data, err := os.ReadFile(filepath.Join(setup, file))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, settings)
}

// installLaunchers links the running executable into the launcher directory
// bin as each of names. A hard link, not a copy: the worker is large, and a
// link keeps this generation's launchers working after a worker upgrade
// replaces the executable. A link that cannot be made is an error; the
// session's setup then fails with its reason.
func installLaunchers(bin string, names ...string) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find the worker executable to link as a session launcher: %w", err)
	}
	for _, name := range names {
		if err := linkLauncher(self, launcherPath(bin, name)); err != nil {
			return err
		}
	}
	return nil
}

func linkLauncher(self, target string) error {
	if info, err := os.Lstat(target); err == nil {
		if core.ModeIsLink(info.Mode()) {
			return fmt.Errorf("session launcher %s is a symbolic link", target)
		}
		if executable, err := os.Stat(self); err == nil && os.SameFile(info, executable) {
			return nil
		}
		// A setup directory written again by a newer worker.
		if err := os.Remove(target); err != nil {
			return fmt.Errorf("replace session launcher %s: %w", target, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspect session launcher %s: %w", target, err)
	}
	if err := os.Link(self, target); err != nil {
		return fmt.Errorf("link the worker executable %s as the session launcher %s (the session's worker directory and the worker's own store must be on one volume): %w", self, target, err)
	}
	return nil
}

// LauncherName is which launcher a process started as program is, if any.
// Windows compares the name without case or `.exe`.
func LauncherName(program string) (string, bool) {
	name := filepath.Base(program)
	if runtime.GOOS == "windows" {
		name = strings.ToLower(strings.TrimSuffix(strings.ToLower(name), ".exe"))
	}
	switch name {
	case launcherGh, launcherGit, launcherGitSSH, launcherSlopcop:
		return name, true
	}
	return "", false
}

// RunLauncher runs the launcher called name with args and returns the exit
// status the process should leave with. It is the whole process: it edits its
// own copy of the environment and passes its standard streams to the real
// program.
func RunLauncher(name string, args []string) int {
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "mj: %s: cannot find its own executable: %v\n", name, err) //l10n:ignore agent-facing
		return 1
	}
	return RunLauncherAt(name, self, args)
}

// RunLauncherAt runs the current worker's policy for a launcher in a setup.
// The stable Windows bootstrap passes the original launcher's path when it
// delegates to the worker executable installed at the session root.
func RunLauncherAt(name, executable string, args []string) int {
	l := &launcher{name: name, self: executable, bin: filepath.Dir(executable), env: core.LayerEnvironmentForTarget(os.Environ(), core.ThisMachineOS()), stderr: os.Stderr}
	return l.run(args)
}

type launcher struct {
	name   string
	self   string // the launcher's own file
	bin    string // the directory it is in
	env    launcherEnvironment
	stderr io.Writer
}

// setup is the directory holding the launcher directory, the generated Git
// configuration and the launcher settings.
func (l *launcher) setup() string { return filepath.Dir(l.bin) }

func (l *launcher) run(args []string) int {
	switch l.name {
	case launcherGh:
		return l.runGh(args)
	case launcherGit:
		return l.runGit(args)
	case launcherGitSSH:
		return l.runGitSSH(args)
	case launcherSlopcop:
		return l.runSlopcop(args)
	}
	return l.fail(errors.New("is not a session launcher"))
}

// say writes a line for the agent to read; a launcher that cannot write to
// its own stderr has nowhere left to report that.
func (l *launcher) say(format string, args ...any) {
	_, _ = fmt.Fprintf(l.stderr, format, args...) //l10n:ignore agent-facing
}

func (l *launcher) fail(err error) int {
	l.say("mj: %s: %v\n", l.name, err)
	return 1
}

// runGh is the `gh` launcher.
func (l *launcher) runGh(args []string) int {
	var settings ghLauncherSettings
	if err := readLauncherSettings(l.setup(), ghLauncherSettingsFile, &settings); err != nil {
		return l.fail(fmt.Errorf("read its settings: %w", err))
	}
	marker, _ := l.env.get(core.BranchPushGithubCredentialEnv)
	credential := core.BranchPushGithubCredential(marker)
	if settings.CredentialFree || credential == core.BranchPushGithubNone {
		if ghCommandReadsStoredLogin(args) {
			l.say("mj: gh %s %s is not available: this session has no GitHub credentials\n", args[0], args[1])
			return 1
		}
		l.env.unset("GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN")
		// A configuration directory of this call's own, so a login an earlier
		// call wrote does not reach it (#3216). Windows has no directory that
		// refuses writes even to an administrator, as the script launchers use
		// (ghConfigWithoutCredentials). This launcher waits for gh and removes
		// the directory when gh exits; a forced end of the launcher skips
		// that, and the directory, which no later call reads, stays with the
		// setup. A setup of a session with credentials written before #3200
		// has no parent.
		parent := filepath.Join(l.setup(), "gh-without-credentials")
		if err := core.CreateOwnerOnlyDirectory(parent); err != nil {
			return l.fail(err)
		}
		config, err := os.MkdirTemp(parent, "gh.")
		if err != nil {
			return l.fail(fmt.Errorf("create its configuration directory: %w", err))
		}
		defer func() {
			if err := os.RemoveAll(config); err != nil {
				l.say("mj: gh: could not remove its configuration directory: %v\n", err)
			}
		}()
		l.env.set("GH_CONFIG_DIR", config)
		l.env.set("GH_PROMPT_DISABLED", "1")
	} else if credential == core.BranchPushGithubToken {
		l.env.unset("GITHUB_TOKEN")
	} else if credential == core.BranchPushGithubTargetLogin {
		l.env.unset("GH_TOKEN", "GITHUB_TOKEN")
	} else if token, ok := launcherFirstLines(settings.TokenFile, 1); ok && token[0] != "" {
		// The session's latest token, read on every call so a login that
		// credential sync replaces reaches the running session.
		l.env.set("GH_TOKEN", token[0])
		l.env.unset("GITHUB_TOKEN")
	} else {
		l.env.unset("GH_TOKEN", "GITHUB_TOKEN")
	}
	real, err := l.lookPath("gh")
	if err != nil {
		return l.notFound("gh")
	}
	if err := l.setPath(l.cleanPath()); err != nil {
		return l.fail(err)
	}
	return l.exec(real, args)
}

// ghCommandReadsStoredLogin is whether args run a gh command that prints the
// login stored in the operating system's keyring even when gh's configuration
// directory is empty: `gh auth token` and `gh auth git-credential`. Every
// other command asks the configuration which hosts are logged in first, and
// an empty one answers none. githubCLICredentialFreeWrapper states the same
// rule for the Unix script.
func ghCommandReadsStoredLogin(args []string) bool {
	return len(args) >= 2 && args[0] == "auth" && (args[1] == "token" || args[1] == "git-credential")
}

// runSlopcop is the `slopcop` launcher.
func (l *launcher) runSlopcop(args []string) int {
	var settings slopcopLauncherSettings
	if err := readLauncherSettings(l.setup(), slopcopLauncherSettingsFile, &settings); err != nil {
		return l.fail(fmt.Errorf("read its settings: %w", err))
	}
	if settings.RestoreConfigHome {
		if settings.PersonConfigHome != nil {
			l.env.set("XDG_CONFIG_HOME", *settings.PersonConfigHome)
		} else {
			l.env.unset("XDG_CONFIG_HOME")
		}
	}
	if lines, ok := launcherFirstLines(settings.Login, 2); ok {
		l.env.set("SLOPCOP_TOKEN", lines[0])
		if lines[1] != "" {
			l.env.set("SLOPCOP_SERVICE", lines[1])
		} else {
			l.env.unset("SLOPCOP_SERVICE")
		}
	}
	real, err := l.lookPath("slopcop")
	if err != nil {
		l.say("slopcop is not installed where this session runs\n")
		return 127
	}
	if err := l.setPath(l.cleanPath()); err != nil {
		return l.fail(err)
	}
	return l.exec(real, args)
}

// runGitSSH is the `git-ssh` launcher, Git's `core.sshCommand` in a
// credential-free session. OpenSSH owns alias and Include interpretation, so
// it is asked for the effective destination before the policy applies,
// including for a reused connection.
func (l *launcher) runGitSSH(args []string) int {
	ssh, err := l.lookPath("ssh")
	if err != nil {
		return l.notFound("ssh")
	}
	probe := exec.Command(ssh, append([]string{"-G"}, args...)...)
	probe.Env = l.env.list()
	output, err := core.RunWithInput(probe, nil)
	if err != nil {
		return l.fail(fmt.Errorf("ask ssh for the destination: %w", err))
	}
	hostname := ""
	for _, line := range strings.Split(string(output.Stdout), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "hostname" {
			hostname = fields[1]
			break
		}
	}
	hostname = strings.TrimSuffix(strings.ToLower(hostname), ".")
	if slices.Contains(githubSSHHosts, hostname) {
		args = append([]string{
			"-o", "PubkeyAuthentication=no", "-o", "PasswordAuthentication=no",
			"-o", "KbdInteractiveAuthentication=no", "-o", "BatchMode=yes",
			"-o", "ControlMaster=no", "-o", "ControlPath=none", "-o", "IdentityAgent=none",
		}, args...)
	}
	if err := l.setPath(l.cleanPath()); err != nil {
		return l.fail(err)
	}
	return l.exec(ssh, args)
}

// sshCommandFor is Git's `core.sshCommand` for the launcher directory bin: a
// shell word, and Git runs it through its own shell, so a Windows path is
// written with forward slashes.
func sshCommandFor(bin string) string {
	return core.PosixQuote(filepath.ToSlash(launcherPath(bin, launcherGitSSH)))
}

// runGit is the credential-free `git` launcher. It runs the real Git with
// every setting that could carry a GitHub credential cleared: the session's
// own, and those of the repository the command runs in, which outrank the
// generated global configuration (a4c6fe269: URL-specific repository
// authentication outranked a host-level reset).
func (l *launcher) runGit(args []string) int {
	if value, _ := l.env.get(gitProbeEnv); value != "" {
		l.say("mj: the git found on PATH runs the session git wrapper again; stopping\n")
		return 2
	}
	l.env.unset("GIT_CONFIG_COUNT", "GIT_SSH", "GIT_SSH_COMMAND")
	l.env.set("GIT_CONFIG_GLOBAL", filepath.Join(l.setup(), "gitconfig"))
	l.env.set("GIT_CONFIG_NOSYSTEM", "1")
	l.env.set("GIT_TERMINAL_PROMPT", "0")
	l.env.set("GIT_ASKPASS", "/bin/false")
	real, err := l.lookPath("git")
	if err != nil {
		return l.notFound("git")
	}
	clean := l.cleanPath()
	if err := l.setPath(clean); err != nil {
		return l.fail(err)
	}
	keys, status, ok := l.repositoryAuthenticationKeys(real, args)
	if !ok {
		return status
	}
	overrides := []string{"-c", "core.sshCommand=" + sshCommandFor(l.bin)}
	for _, host := range githubCredentialHosts {
		overrides = append(overrides, "-c", "credential.https://"+host+".helper=", "-c", "http.https://"+host+".extraheader=")
	}
	for _, key := range keys {
		if slices.Contains(githubCredentialHosts, gitConfigKeyHost(key)) {
			overrides = append(overrides, "-c", key+"=")
		}
	}
	// Hooks and aliases must route their own Git calls through this policy too.
	if err := l.setPath(append([]string{l.bin}, clean...)); err != nil {
		return l.fail(err)
	}
	return l.exec(real, append(overrides, args...))
}

// gitConfigKeyHost is the lowercase host of the URL a `credential.<url>.helper`
// or `http.<url>.extraheader` key is scoped to, or "" for a key with no URL.
func gitConfigKeyHost(key string) string {
	_, url, found := strings.Cut(key, ".")
	if !found {
		return ""
	}
	if index := strings.LastIndex(url, "."); index >= 0 {
		url = url[:index]
	}
	if _, rest, found := strings.Cut(url, "://"); found {
		url = rest
	}
	host, _, _ := strings.Cut(url, "/")
	if index := strings.LastIndex(host, "@"); index >= 0 {
		host = host[index+1:]
	}
	host, _, _ = strings.Cut(host, ":")
	return strings.ToLower(host)
}

// repositoryAuthenticationKeys lists the credential helper and extra header
// settings of the repository the Git command in args runs in, whatever URL
// they are scoped to: Git's URL matcher can prefer a path-specific local
// setting over a host-wide command override. It reads the global options the
// way Git does, to look where the command will. A false result carries the
// status to leave with.
//
// The probe carries gitProbeEnv; its status 2, not 1, because 1 means "no
// keys" and the caller would go on.
func (l *launcher) repositoryAuthenticationKeys(realGit string, args []string) (keys []string, status int, ok bool) {
	environment := launcherEnvironment(maps.Clone(l.env))
	environment.set(gitProbeEnv, "1")
	directory := ""
options:
	for index := 0; index < len(args); {
		argument := args[index]
		hasValue := len(args)-index >= 2
		switch {
		case argument == "-C":
			if !hasValue {
				break options
			}
			if value := args[index+1]; value != "" {
				if filepath.IsAbs(value) {
					directory = value
				} else {
					directory = filepath.Join(directory, value)
				}
			}
			index += 2
		case argument == "--git-dir" || argument == "--work-tree":
			if !hasValue {
				break options
			}
			variable := "GIT_DIR"
			if argument == "--work-tree" {
				variable = "GIT_WORK_TREE"
			}
			environment.set(variable, args[index+1])
			index += 2
		case strings.HasPrefix(argument, "--git-dir="):
			environment.set("GIT_DIR", strings.TrimPrefix(argument, "--git-dir="))
			index++
		case strings.HasPrefix(argument, "--work-tree="):
			environment.set("GIT_WORK_TREE", strings.TrimPrefix(argument, "--work-tree="))
			index++
		case argument == "--bare":
			environment.set("GIT_DIR", ".")
			index++
		case argument == "-c" || argument == "--config-env" || argument == "--namespace" || argument == "--super-prefix":
			if !hasValue {
				break options
			}
			index += 2
		case strings.HasPrefix(argument, "-"):
			index++
		default:
			break options
		}
	}
	if directory != "" {
		if info, err := os.Stat(directory); err != nil || !info.IsDir() {
			// The command itself will say that the directory is wrong.
			return nil, 0, true
		}
	}
	probe := exec.Command(realGit, "config", "--name-only", "--get-regexp", `^(http|credential)\..*\.(extraheader|helper)$`)
	probe.Dir = directory
	probe.Env = environment.list()
	output, err := core.RunWithInput(probe, nil)
	if err != nil {
		return nil, l.fail(fmt.Errorf("read the repository's Git settings: %w", err)), false
	}
	switch {
	case output.Status.Success():
	case output.Status.ExitCode() == 1:
		return nil, 0, true
	default:
		_, _ = l.stderr.Write(output.Stderr)
		return nil, output.Status.ExitCode(), false
	}
	for _, line := range strings.Split(string(output.Stdout), "\n") {
		if key := strings.TrimRight(line, "\r"); key != "" {
			keys = append(keys, key)
		}
	}
	return keys, 0, true
}

func (l *launcher) notFound(program string) int {
	l.say("mj: %s: %s is not installed where this session runs\n", l.name, program)
	return 127
}

// exec runs program with the launcher's environment and standard streams and
// returns its exit status.
func (l *launcher) exec(program string, args []string) int {
	command := exec.Command(program, args...)
	command.Env = l.env.list()
	state, err := core.RunInteractive(command)
	if err != nil {
		return l.fail(fmt.Errorf("run %s: %w", program, err))
	}
	return state.ExitCode()
}

// cleanPath is PATH without this launcher's directory and without any other
// session's launcher directory, so that an inherited parent's launcher cannot
// restore its authentication when this launcher runs the target's own program.
func (l *launcher) cleanPath() []string {
	value, _ := l.env.get("PATH")
	var clean []string
	for _, entry := range filepath.SplitList(value) {
		if entry == "" || launcherSamePath(entry, l.bin) {
			continue
		}
		if info, err := os.Stat(filepath.Join(entry, "..", shellEnvironmentMarker)); err == nil && info.Mode().IsRegular() {
			continue
		}
		clean = append(clean, entry)
	}
	return clean
}

func launcherSamePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// setPath makes entries the PATH of what this launcher runs.
func (l *launcher) setPath(entries []string) error {
	path, err := core.JoinPathListForTarget(entries, core.ThisMachineOS())
	if err != nil {
		return fmt.Errorf("set PATH: %w", err)
	}
	l.env.set("PATH", path)
	return nil
}

// lookPath finds program on cleanPath. A file that is this launcher itself, or
// another link of the same executable, is never the real program.
func (l *launcher) lookPath(program string) (string, error) {
	self, _ := os.Stat(l.self)
	extensions := []string{""}
	if runtime.GOOS == "windows" {
		pathext, ok := l.env.get("PATHEXT")
		if !ok || pathext == "" {
			pathext = ".COM;.EXE;.BAT;.CMD"
		}
		extensions = nil
		if filepath.Ext(program) != "" {
			extensions = append(extensions, "")
		}
		for _, extension := range strings.Split(pathext, ";") {
			if extension != "" {
				extensions = append(extensions, strings.ToLower(extension))
			}
		}
	}
	for _, directory := range l.cleanPath() {
		for _, extension := range extensions {
			candidate := filepath.Join(directory, program+extension)
			info, err := os.Stat(candidate)
			if err != nil || info.IsDir() {
				continue
			}
			if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
				continue
			}
			if self != nil && os.SameFile(info, self) {
				continue
			}
			return candidate, nil
		}
	}
	return "", exec.ErrNotFound
}

// launcherFirstLines reads the first count lines of path, without their line
// ends; a missing line is empty. It is false when the file cannot be read.
// It shares deletion, so on Windows a read does not make a concurrent removal
// or replacement of the file fail.
func launcherFirstLines(path string, count int) ([]string, bool) {
	if path == "" {
		return nil, false
	}
	data, err := core.ReadSharedFile(path)
	if err != nil {
		return nil, false
	}
	lines := make([]string, count)
	for index, line := range strings.SplitN(string(data), "\n", count+1) {
		if index == count {
			break
		}
		lines[index] = strings.TrimSuffix(line, "\r")
	}
	return lines, true
}

// launcherEnvironment is a launcher's environment. Windows names are
// case-insensitive: setting `PATH` replaces `Path`.
type launcherEnvironment map[string]string

func (e launcherEnvironment) get(name string) (string, bool) {
	return core.LookupEnvironment(e, name)
}

func (e launcherEnvironment) unset(names ...string) {
	for _, name := range names {
		core.RemoveEnvironmentForTarget(e, name, core.ThisMachineOS())
	}
}

func (e launcherEnvironment) set(name, value string) {
	core.SetEnvironmentForTarget(e, name, value, core.ThisMachineOS())
}

func (e launcherEnvironment) list() []string {
	return workerRuntimeEnvironmentList(e)
}
