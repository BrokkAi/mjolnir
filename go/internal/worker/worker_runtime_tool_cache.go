// Port of mj-worker/src/worker_runtime/tool_cache.rs.

// Configure the build tools already used by a checkout. All generated files
// belong to this worker; shared directories contain only tool-owned caches.

package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// sharedToolCacheRoots are the directories selected during provisioning,
// each with the variables that serve only it: the private cache
// home and project identity exist for the shared cache alone.
var sharedToolCacheRoots = [...]struct {
	variable   string
	dependents []string
}{
	{"MJ_TOOL_CACHE_DIR", []string{"MJ_TOOL_CACHE_HOME", "MJ_TOOL_CACHE_PROJECT"}},
	{"MJ_NX_HOME_DIR", nil},
}

// restoreToolCacheRoots creates the shared cache directories on Windows
// and recreates any removed after provisioning on other hosts. One that
// cannot be created (a symlink to a volume that is not mounted, say) is taken
// out of environment with its dependents, so this launch neither grants,
// offers nor configures a directory that is not there, and the session starts
// without it. A missing directory offered as an ACP additional directory
// makes a strict adapter refuse the session (#1939). The returned notices say
// what the session runs without.
func restoreToolCacheRoots(environment launcherEnvironment) []l10n.Message {
	return restoreToolCacheRootsWith(environment, core.CheckToolCacheFilesystem)
}

func restoreToolCacheRootsWith(environment launcherEnvironment, checkFilesystem func(string) error) []l10n.Message {
	var notices []l10n.Message
	for _, root := range sharedToolCacheRoots {
		path, ok := environment.get(root.variable)
		if !ok || !filepath.IsAbs(path) {
			continue
		}
		err := restoreToolCacheRoot(path)
		if err == nil {
			err = checkFilesystem(path)
		}
		if err == nil {
			continue
		}
		slog.Warn("build tool cache directory is unavailable; launching without it", "variable", root.variable, "path", path, "error", err)
		environment.unset(root.variable)
		environment.unset(root.dependents...)
		notices = append(notices, l10n.Msg("The build tool cache %s could not be created again (%s), so this session runs without it.", path, err.Error()))
	}
	return notices
}

// restoreToolCacheRoot is provisioning's `mkdir -p -m 700`: missing parents
// take the umask's mode and only the directory itself is owner-only.
func restoreToolCacheRoot(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return err
	}
	err := os.Mkdir(path, 0o700)
	if errors.Is(err, fs.ErrExist) {
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			return nil
		}
	}
	return err
}

func (launch *PreparedHarnessLaunch) toolCachePrepare(cwd string, environment launcherEnvironment) error {
	// Nx uses ~/.nx independently of the general cache. Native Windows has
	// no bind mount, so never grant the login profile's cache to another home.
	home, hasHome := homeFromEnvironment(environment)
	mounted, hasNx := environment.get("MJ_NX_HOME_DIR")
	nxMismatch := hasNx && (!hasHome || !launcherSamePath(core.Join(home, ".nx"), mounted))
	rootNx := nxMismatch && toolCacheIsFile(core.Join(cwd, "nx.json"))
	if runtime.GOOS == "windows" && nxMismatch {
		environment.unset("MJ_NX_HOME_DIR")
		if rootNx {
			slog.Warn("Nx cache does not match USERPROFILE; continuing with Nx's default cache location", "home", home, "cache", mounted)
		}
	}
	shared, ok := environment.get("MJ_TOOL_CACHE_DIR")
	if !ok {
		return nil
	}
	if !filepath.IsAbs(shared) {
		return errors.New("native build cache must be absolute")
	}
	if !hasHome {
		return errors.New("build caches need a home directory")
	}
	if runtime.GOOS != "windows" && rootNx {
		return errors.New("Nx cache mount does not match HOME; set the container HOME in its target environment")
	}
	private, ok := environment.get("MJ_TOOL_CACHE_HOME")
	if !ok {
		return errors.New("native cache placement needs a private directory")
	}
	if !filepath.IsAbs(private) {
		// A relative worker root is staged from the login directory. The
		// session's HOME or USERPROFILE may be on another volume.
		var err error
		private, err = core.AbsolutePath(private)
		if err != nil {
			return fmt.Errorf("resolve private build cache: %w", err)
		}
	}
	environment.set("MJ_TOOL_CACHE_HOME", private)
	cwdDigest := sha256.Sum256([]byte(cwd))
	private = core.Join(private, hex.EncodeToString(cwdDigest[:]))
	project, ok := environment.get("MJ_TOOL_CACHE_PROJECT")
	if !ok {
		return errors.New("native cache placement needs a project identity")
	}
	projectDigest := sha256.Sum256([]byte(project))
	projectCache := core.Join(core.Join(shared, "projects"), hex.EncodeToString(projectDigest[:]))
	bin := core.Join(private, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return fmt.Errorf("create private build tool launchers: %w", err)
	}
	inheritedPath, _ := environment.get("PATH")
	previousBin, hasPreviousBin := environment.get("MJ_BUILD_TOOL_BIN")
	var kept []string
	for _, entry := range core.SplitPathListForTarget(inheritedPath, core.ThisMachineOS()) {
		if launcherSamePath(entry, bin) || (hasPreviousBin && launcherSamePath(entry, previousBin)) {
			continue
		}
		kept = append(kept, entry)
	}
	path, err := core.JoinPathListForTarget(kept, core.ThisMachineOS())
	if err != nil {
		return err
	}
	environment.set("PATH", path)

	roots, err := toolCacheSearchRoots(cwd)
	if err != nil {
		return err
	}
	// Every checkout shares GOCACHE, since a build script may run Go without
	// a manifest Mjolnir can see. -trimpath changes what Go builds, so it is
	// added only to checkouts that are Go projects.
	goProject := toolCacheHasAny(roots, []string{"go.mod", "go.work"})
	if !preserveGoSettings(environment, goProject) {
		toolCacheSetGoDefault(environment, "GOCACHE", core.Join(shared, "go"))
		if goProject {
			// Go otherwise hashes the absolute package directory, preventing
			// reuse between worktrees. An explicit -trimpath=false remains
			// authoritative.
			flags, _ := environment.get("GOFLAGS")
			if !slices.ContainsFunc(strings.Fields(flags), func(flag string) bool {
				return flag == "-trimpath" || strings.HasPrefix(flag, "-trimpath=")
			}) {
				if flags != "" {
					flags += " "
				}
				flags += "-trimpath"
			}
			environment.set("GOFLAGS", flags)
		}
	}
	if toolCacheHasAny(roots, []string{"turbo.json", "turbo.jsonc"}) {
		toolCacheSetDefault(environment, "TURBO_CACHE_DIR", core.Join(projectCache, "turbo"))
	}
	// Keep Gradle root-only: a single generated GRADLE_USER_HOME/gradle.properties
	// cannot carry independent org.gradle.caching defaults for multiple builds.
	if toolCacheHasAny([]string{cwd}, []string{"settings.gradle", "settings.gradle.kts", "build.gradle", "build.gradle.kts"}) {
		notice, err := prepareGradle(cwd, home, private, projectCache, environment)
		if err != nil {
			return err
		}
		if notice != nil {
			launch.notices = append(launch.notices, *notice)
		}
	}
	if nxMismatch && !rootNx && toolCacheHasAny(roots[1:], []string{"nx.json"}) {
		slog.Warn("nested Nx cache mount does not match HOME; continuing with Nx's default cache location", "home", home, "mounted", mounted)
	}

	bazel := toolCacheHasAny(roots, []string{"MODULE.bazel", "WORKSPACE", "WORKSPACE.bazel", ".bazelversion"})
	if bazel {
		rc := core.Join(private, "bazelrc")
		cache := core.Join(projectCache, "bazel")
		cache = strings.ReplaceAll(strings.ReplaceAll(cache, `\`, `\\`), `"`, `\"`)
		if err := core.AtomicWriteExisting(rc, []byte(fmt.Sprintf("build --disk_cache=\"%s\"\n", cache))); err != nil {
			return err
		}
	}
	if err := installBuildTools(bin, environment, bazelTools, "", bazel); err != nil {
		return err
	}
	var mbx string
	var supported bool
	if toolCacheHasAny(roots, []string{"CMakeLists.txt", "Makefile", "makefile", "GNUmakefile"}) {
		var found bool
		mbx, found, err = findBuildTool("mbx", environment)
		if err != nil {
			return err
		}
		if found {
			supported, err = supportsMbxExec(mbx, environment)
			if err != nil {
				return err
			}
		}
	}
	if err := installBuildTools(bin, environment, mbxTools, mbx, supported); err != nil {
		return err
	}
	path, err = core.JoinPathListForTarget(append([]string{bin}, core.SplitPathListForTarget(path, core.ThisMachineOS())...), core.ThisMachineOS())
	if err != nil {
		return err
	}
	environment.set("PATH", path)
	// The existing Git shell hook restores this after bash login files reset
	// PATH. Keep a single BASH_ENV owner, including its user-supplied hook.
	environment.set("MJ_BUILD_TOOL_BIN", bin)
	if sessionLaunchersArePrograms {
		return nil
	}
	return shellEnvironmentConfigureIfNeeded(core.Join(private, "shell-env"), environment)
}

type resolvedSessionDirectories struct {
	additional []string
	toolCache  []string
}

// resolveSessionDirectories captures a launch's ACP additional directories and
// its tool-cache subset once so sandbox profile generation, ACP session setup,
// and withhold notices all see the same snapshot.
func resolveSessionDirectories(config *core.WorkerLaunchConfig, environment map[string]string) resolvedSessionDirectories {
	return resolveSessionDirectoriesWithHostMbx(config, environment, true)
}

func resolveSessionDirectoriesWithHostMbx(config *core.WorkerLaunchConfig, environment map[string]string, includeHostMbx bool) resolvedSessionDirectories {
	// The synchronous fallback after a stalled lookup must do no filesystem I/O.
	seen := directorySet{lookup: includeHostMbx}
	additional := acpAdditionalDirectories(config, &seen)
	if config.Harness == core.HarnessKindMuse || config.Harness == core.HarnessKindRiver {
		return resolvedSessionDirectories{
			additional: additional,
			toolCache:  []string{},
		}
	}
	var toolCache []string
	if includeHostMbx {
		existingWritable := make([]string, 0, 1+len(additional))
		if config.Cwd != "" {
			existingWritable = append(existingWritable, config.Cwd)
		}
		existingWritable = append(existingWritable, additional...)
		toolCache = toolCacheWritableDirectories(environment, existingWritable, true)
	} else {
		toolCache = envToolCacheDirectories(environment)
	}
	for _, path := range toolCache {
		if seen.add(path) {
			additional = append(additional, path)
		}
	}
	return resolvedSessionDirectories{
		additional: additional,
		toolCache:  toolCache,
	}
}

func envToolCacheDirectories(environment launcherEnvironment) []string {
	directories := []string{}
	for _, name := range toolCacheDirectoryVariables {
		if path, ok := environment.get(name); ok && filepath.IsAbs(path) {
			directories = append(directories, path)
		}
	}
	return directories
}

func toolCacheWritableDirectories(environment map[string]string, existingWritable []string, warn bool) []string {
	directories := envToolCacheDirectories(environment)
	writableParents := slices.Concat(existingWritable, directories)
	return append(directories, hostMbxWritableDirectories(environment, writableParents, warn)...)
}

type hostMbxRootCandidate struct {
	raw           string
	canonical     string
	info          os.FileInfo
	consulted     []os.FileInfo
	resolvedInfos []os.FileInfo
	ok            bool
}

func sameFileIn(list []os.FileInfo, target os.FileInfo) bool {
	return slices.ContainsFunc(list, func(entry os.FileInfo) bool {
		return os.SameFile(entry, target)
	})
}

func mbxRootNestedUnder(parent, child hostMbxRootCandidate) bool {
	if rawLexicallyEnters(parent.raw, child.raw) {
		return true
	}
	// Never let a path lexically beneath parent invert the relationship by
	// symlinking to an ancestor of parent.
	if rawLexicallyEnters(child.raw, parent.raw) || !parent.ok {
		return false
	}
	return sameFileIn(child.consulted, parent.info)
}

type existingWritableRoot struct {
	raw  string
	info os.FileInfo
}

// checkConfig binds the traced lookup chain to the file supplying the bytes.
func (candidate hostMbxRootCandidate) checkConfig(opened os.FileInfo, writableRoots []existingWritableRoot) error {
	if !candidate.ok || !os.SameFile(opened, candidate.info) {
		return errors.New("could not verify the opened mbx configuration")
	}
	for _, root := range writableRoots {
		if os.SameFile(root.info, candidate.info) || sameFileIn(candidate.consulted, root.info) {
			return fmt.Errorf("mbx configuration inside a writable root %s", root.raw)
		}
	}
	return nil
}

// hostMbxWritableDirectories returns existing canonical storage directories
// configured for a host-installed mbx when Mjolnir has not staged a build
// cache (which supplies MJ_MBX_BIN or MJ_MBX_CONFIG_DIR). Reading trusted host
// environment and configuration avoids widening the sandbox from
// repository-controlled target symlinks; omitting missing directories avoids
// creating uninitialized host paths or failing ACP adapters that reject
// nonexistent additionalDirectories; skipping any root whose resolution looks
// up an entry inside an existing writable root or another mbx root (matched by
// filesystem identity via os.SameFile) keeps a symlink planted inside any
// writable directory from gaining its own grant outside it.
func hostMbxWritableDirectories(environment map[string]string, existingWritable []string, warn bool) []string {
	bin, _ := core.LookupEnvironment(environment, core.SessionMbxBinEnv)
	configDir, _ := core.LookupEnvironment(environment, "MJ_MBX_CONFIG_DIR")
	if bin != "" || configDir != "" {
		return nil
	}
	writableRoots := make([]existingWritableRoot, 0, len(existingWritable))
	for _, root := range existingWritable {
		if !filepath.IsAbs(root) {
			continue
		}
		info, err := mbxPathInfo(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			if warn {
				slog.Warn("could not identify writable directory; continuing without extra mbx sandbox roots", "path", root, "error", err)
			}
			return nil
		}
		if info.IsDir() {
			writableRoots = append(writableRoots, existingWritableRoot{raw: root, info: info})
		}
	}
	var mbxOnPath bool
	if path, _ := core.LookupEnvironment(environment, "PATH"); path != "" {
		var findErr error
		_, mbxOnPath, findErr = findBuildTool("mbx", environment)
		if findErr != nil && warn {
			slog.Warn("could not search PATH for mbx; checking explicit mbx storage configuration only", "error", findErr)
		}
	}
	var configCandidate hostMbxRootCandidate
	checkConfig := func(path string, opened os.FileInfo) error {
		configCandidate = resolveMbxPathWithLookups(path, false)
		return configCandidate.checkConfig(opened, writableRoots)
	}
	paths, err := buildcache.LocalStoragePathsForEnv(environment, mbxOnPath, checkConfig)
	if err != nil {
		if warn {
			slog.Warn("host mbx configuration is unreadable; continuing without extra mbx sandbox roots", "error", err)
		}
		return nil
	}
	candidates := make([]hostMbxRootCandidate, 0, len(paths))
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			continue
		}
		candidates = append(candidates, resolveMbxPathWithLookups(path, true))
	}
	if configCandidate.ok {
		for _, candidate := range candidates {
			if candidate.ok && (os.SameFile(candidate.info, configCandidate.info) || sameFileIn(configCandidate.consulted, candidate.info)) {
				if warn {
					slog.Warn("skipping host mbx configuration inside a configured mbx root",
						"configuration", configCandidate.raw, "parent", candidate.raw)
				}
				return nil
			}
		}
	}
	var directories []string
	var grantedInfos []os.FileInfo
	for i, candidate := range candidates {
		if !candidate.ok {
			continue
		}
		skip := false
		for _, root := range writableRoots {
			if os.SameFile(root.info, candidate.info) {
				skip = true
				break
			}
			if sameFileIn(candidate.consulted, root.info) {
				if warn && !sameFileIn(candidate.resolvedInfos, root.info) {
					slog.Warn("skipping mbx storage directory whose resolved target leaves a writable root",
						"path", candidate.raw, "parent", root.raw)
				}
				skip = true
				break
			}
		}
		for j, other := range candidates {
			if skip || i == j {
				continue
			}
			if mbxRootNestedUnder(other, candidate) {
				if warn && (!other.ok || !sameFileIn(candidate.resolvedInfos, other.info)) {
					slog.Warn("skipping mbx storage directory whose resolved target leaves its parent root",
						"path", candidate.raw, "parent", other.raw)
				}
				skip = true
				break
			}
		}
		if skip || sameFileIn(grantedInfos, candidate.info) || slices.ContainsFunc(directories, func(existing string) bool {
			return workerRuntimePathEqual(existing, candidate.canonical)
		}) {
			continue
		}
		directories = append(directories, candidate.canonical)
		grantedInfos = append(grantedInfos, candidate.info)
	}
	return directories
}

// toolCacheSearchRoots returns root followed by its immediate non-hidden,
// non-symlink subdirectories so polyglot checkouts (such as go/go.mod) enable
// shared caches without scanning dot-directories or symlinked directories
// outside the checkout.
func toolCacheSearchRoots(root string) ([]string, error) {
	roots := []string{root}
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return roots, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", root, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !entry.IsDir() {
			continue
		}
		roots = append(roots, core.Join(root, name))
	}
	return roots, nil
}

func toolCacheHasAny(roots []string, names []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		return slices.ContainsFunc(names, func(name string) bool {
			return toolCacheIsFile(core.Join(root, name))
		})
	})
}

// toolCacheIsFile is Rust's Path::is_file: it follows symbolic links.
func toolCacheIsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// bazelPath: Bazel hashes PATH into action keys. Remove only Mjolnir's
// private launcher directories; all user toolchain entries, including empty
// entries, survive.
const bazelPath = `mj_path=
mj_path_set=
mj_rest=${PATH:-}
while :; do
    case "$mj_rest" in
        *:*) mj_entry=${mj_rest%%:*}; mj_rest=${mj_rest#*:}; mj_more=yes ;;
        *) mj_entry=$mj_rest; mj_more= ;;
    esac
    if @LAUNCHER_FILTER@; then
        if [ -n "$mj_path_set" ]; then mj_path=$mj_path:$mj_entry; else mj_path=$mj_entry; fi
        mj_path_set=yes
    fi
    [ -n "$mj_more" ] || break
done
PATH=$mj_path
export PATH
unset mj_path mj_path_set mj_rest mj_entry mj_more
`

// preserveGoSettings copies the GOCACHE and GOFLAGS that `go env -w` saved
// into environment where the launch did not set them, so the defaults added
// afterwards do not override them. It reads Go's settings file directly:
// running go here could enter the checkout or download a toolchain. It
// reports true when that file's path is relative, which Go resolves in each
// command's working directory; the caller then sets neither variable.
func preserveGoSettings(environment launcherEnvironment, goProject bool) (relativeGoEnv bool) {
	path := buildcache.GoEnvFile(environment)
	if path != "" && !filepath.IsAbs(path) {
		return true
	}
	cache, _ := environment.get("GOCACHE")
	flags, _ := environment.get("GOFLAGS")
	if cache != "" && (!goProject || flags != "") {
		return false
	}
	if path == "" {
		return false
	}
	text, err := toolCacheReadOptional(path)
	if err != nil {
		slog.Warn("could not read Go settings; using environment defaults", "error", err)
		return false
	}
	// As in Go, the last line for a name wins, and an empty value clears it.
	var savedCache, savedFlags string
	for _, line := range toolCacheLines(text) {
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch name {
		case "GOCACHE":
			savedCache = value
		case "GOFLAGS":
			savedFlags = value
		}
	}
	if savedCache != "" {
		toolCacheSetGoDefault(environment, "GOCACHE", savedCache)
	}
	if goProject && savedFlags != "" {
		toolCacheSetGoDefault(environment, "GOFLAGS", savedFlags)
	}
	return false
}

// toolCacheLines is Rust's str::lines: split on `\n`, each line without its
// `\n` or `\r\n`, and no final empty line.
func toolCacheLines(text string) []string {
	var lines []string
	for line := range strings.Lines(text) {
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		lines = append(lines, line)
	}
	return lines
}

// supportsMbxExec asks mbx for its help, which does not depend on a directory.
// It must not run in the checkout: if that is on a file system that does not
// answer, the forked child would stop every later command of the worker.
func supportsMbxExec(mbx string, environment map[string]string) (bool, error) {
	command := exec.Command(mbx, "exec", "--help")
	command.Dir = filepath.VolumeName(mbx) + string(filepath.Separator)
	command.Env = workerRuntimeEnvironmentList(environment)
	output, err := core.RunCapturingStdout(command)
	if err != nil {
		return false, err
	}
	if !output.Status.Success() {
		slog.Warn("C/C++ cache launchers need mbx with standalone exec support; upgrade the host mbx installation")
	}
	return output.Status.Success(), nil
}

// toolCacheSetDefault sets name unless the launch set it, even to "".
func toolCacheSetDefault(environment launcherEnvironment, name string, path string) {
	if _, ok := environment.get(name); !ok {
		environment.set(name, path)
	}
}

// toolCacheSetGoDefault sets a Go variable unless the launch gave it a
// value. Go treats an empty value as unset, so it is replaced.
func toolCacheSetGoDefault(environment launcherEnvironment, name string, path string) {
	if value, _ := environment.get(name); value == "" {
		environment.set(name, path)
	}
}

var (
	bazelTools = []string{"bazel", "bazelisk"}
	mbxTools   = []string{"cmake", "make", "gmake", "ninja"}
)

// BuildToolLauncher reports whether a launcher belongs to a checkout's
// private build directory. Only the Git launchers use the Git setup bootstrap.
func BuildToolLauncher(name string) bool {
	return slices.Contains(bazelTools, name) || slices.Contains(mbxTools, name)
}

type buildToolSettings struct {
	Real string
	Mbx  string
}

// The bin directory persists across launches. A tool that disappeared or
// no longer needs wrapping must stop shadowing commands later on PATH.
func installBuildTools(bin string, environment launcherEnvironment, tools []string, mbx string, enabled bool) error {
	setup := filepath.Dir(bin)
	for _, tool := range tools {
		var real string
		var found bool
		if enabled {
			var err error
			real, found, err = findBuildTool(tool, environment)
			if err != nil {
				return err
			}
		}
		if !found {
			if err := removeLauncherLink(launcherPath(bin, tool)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if sessionLaunchersArePrograms {
				if err := os.Remove(filepath.Join(setup, tool+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			continue
		}
		if sessionLaunchersArePrograms {
			if err := writeLauncherSettings(setup, tool+".json", buildToolSettings{Real: real, Mbx: mbx}); err != nil {
				return err
			}
			if err := installLaunchers(bin, tool); err != nil {
				return err
			}
			continue
		}
		var body string
		if mbx == "" {
			rc := core.Join(setup, "bazelrc")
			body = fmt.Sprintf("%s\nif [ \"$#\" = 1 ] && [ \"$1\" = --version ]; then exec %s \"$@\"; fi\nexec %s --bazelrc=%s \"$@\"\n",
				bazelPathScript(), core.PosixQuote(real), core.PosixQuote(real), core.PosixQuote(rc))
		} else {
			body = fmt.Sprintf("if [ -n \"${MJ_MBX_EXEC_ACTIVE:-}\" ]; then exec %s \"$@\"; fi\nexport MJ_MBX_EXEC_ACTIVE=1\nexec %s exec %s \"$@\"\n",
				core.PosixQuote(real), core.PosixQuote(mbx), core.PosixQuote(real))
		}
		if err := writeLauncher(core.Join(bin, tool), body); err != nil {
			return err
		}
	}
	return nil
}

// Native launchers and probes pass argv directly. A batch file selected
// ahead of a native program needs a command interpreter, so leave it alone.
func findBuildTool(tool string, environment launcherEnvironment) (string, bool, error) {
	if !sessionLaunchersArePrograms {
		return harnessinstall.FindCommand(tool, environment)
	}
	search := launcher{env: environment}
	real, err := search.lookPath(tool)
	if err != nil {
		return "", false, nil
	}
	switch strings.ToLower(filepath.Ext(real)) {
	case ".exe", ".com":
		// Probes and launchers can run from a different working directory.
		real, err = core.AbsolutePath(real)
		if err != nil {
			return "", false, err
		}
		return real, true, nil
	default:
		slog.Warn("build tool requires a command interpreter; leaving the tool unwrapped", "tool", real)
		return "", false, nil
	}
}

func (l *launcher) runBuildTool(args []string) int {
	var settings buildToolSettings
	if err := readLauncherSettings(l.setup(), l.name+".json", &settings); err != nil {
		return l.fail(err)
	}
	if settings.Mbx != "" {
		if active, _ := l.env.get("MJ_MBX_EXEC_ACTIVE"); active == "" {
			l.env.set("MJ_MBX_EXEC_ACTIVE", "1")
			return l.exec(settings.Mbx, append([]string{"exec", settings.Real}, args...))
		}
	} else {
		path, _ := l.env.get("PATH")
		entries := filepath.SplitList(path)
		for _, name := range launcherBinEnvs {
			if bin, _ := l.env.get(name); bin != "" {
				entries = slices.DeleteFunc(entries, func(entry string) bool { return launcherSamePath(entry, bin) })
			}
		}
		if err := l.setPath(entries); err != nil {
			return l.fail(err)
		}
		if len(args) != 1 || args[0] != "--version" {
			args = append([]string{"--bazelrc=" + filepath.Join(l.setup(), "bazelrc")}, args...)
		}
	}
	return l.exec(settings.Real, args)
}

func writeLauncher(path string, body string) error {
	return writeExecutable(path, "#!/bin/sh\nset -eu\n"+body)
}

func prepareGradle(cwd, home, private, shared string, environment launcherEnvironment) (*l10n.Message, error) {
	// Only task outputs are shared. Dependency locks and daemons in one user
	// home cannot coordinate across separate container network namespaces.
	destination := core.Join(private, "gradle")
	source, reloading := environment.get("MJ_ORIGINAL_GRADLE_USER_HOME")
	if !reloading {
		var ok bool
		source, ok = environment.get("GRADLE_USER_HOME")
		if !ok {
			source = core.Join(home, ".gradle")
		}
	}
	if !filepath.IsAbs(source) {
		source = core.Join(cwd, source)
	}
	if workerRuntimePathEqual(source, destination) {
		return nil, errors.New("Gradle cache preparation lost its original user home")
	}
	if err := stageGradleHome(cwd, source, destination, shared); err != nil {
		// A partially staged home can omit initialization or credentials.
		// Use the complete original home instead, including on reload.
		if reloading {
			environment.set("GRADLE_USER_HOME", source)
			environment.unset("MJ_ORIGINAL_GRADLE_USER_HOME")
		}
		slog.Warn("shared Gradle build cache skipped; could not stage Gradle home", "source", source, "error", err)
		notice := l10n.Msg("Shared Gradle build caching was skipped because the user Gradle home could not be staged; this session uses its original Gradle home.")
		return &notice, nil
	}
	environment.set("MJ_ORIGINAL_GRADLE_USER_HOME", source)
	environment.set("GRADLE_USER_HOME", destination)
	return nil, nil
}

func stageGradleHome(cwd, source, destination, shared string) error {
	init := core.Join(destination, "init.d")
	if err := os.MkdirAll(init, 0o777); err != nil {
		return err
	}
	userProperties, err := toolCacheReadOptional(core.Join(source, "gradle.properties"))
	if err != nil {
		return err
	}
	projectProperties, err := toolCacheReadOptional(core.Join(cwd, "gradle.properties"))
	if err != nil {
		return err
	}
	properties := userProperties
	if !hasGradleCacheProperty(userProperties) && !hasGradleCacheProperty(projectProperties) {
		properties += "\norg.gradle.caching=true\n"
	}
	if err := core.AtomicWriteExisting(core.Join(destination, "gradle.properties"), []byte(properties)); err != nil {
		return err
	}
	// Preserve user initialization, including credentials and repositories,
	// without copying mutable dependency caches or daemon registries.
	for _, name := range []string{"init.gradle", "init.gradle.kts"} {
		if err := syncGradleInit(core.Join(source, name), core.Join(destination, name)); err != nil {
			return err
		}
	}
	sourceInit := core.Join(source, "init.d")
	info, err := os.Stat(sourceInit)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	hasSourceInit := err == nil && info.IsDir()
	const generated = "zz-mjolnir-build-cache.gradle"
	// Include old names so a removed or renamed user script stops running
	// even on Windows, where files are copies rather than symlinks.
	names := make(map[string]bool)
	for _, dir := range []string{sourceInit, init} {
		if dir == sourceInit && !hasSourceInit {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for _, entry := range entries {
			if launcherSamePath(entry.Name(), generated) {
				if dir == sourceInit {
					return errors.New("user Gradle initialization uses Mjolnir's reserved init filename")
				}
				continue
			}
			names[entry.Name()] = true
		}
	}
	for name := range names {
		entry := core.Join(init, name)
		if !hasSourceInit {
			// Looking up a child of an ordinary file would fail with ENOTDIR.
			if err := removeGradleInit(entry); err != nil {
				return err
			}
		} else if err := syncGradleInit(core.Join(sourceInit, name), entry); err != nil {
			return err
		}
	}
	// Settings scripts run first: a repository's explicitly chosen local
	// directory takes precedence over the automatically shared default.
	encoded, err := workerRuntimeMarshalJSON(core.Join(shared, "gradle"))
	if err != nil {
		return err
	}
	cachePath := strings.ReplaceAll(string(encoded), "$", `\$`)
	script := fmt.Sprintf("gradle.settingsEvaluated { settings ->\n    if (settings.buildCache.local.directory == null) {\n        settings.buildCache.local.directory = new File(%s)\n    }\n}\n", cachePath)
	return core.AtomicWriteExisting(core.Join(init, generated), []byte(script))
}

func removeGradleInit(path string) error {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

var installGradleDirLink = core.InstallDirectoryLink

func syncGradleInit(source, destination string) error {
	info, err := os.Stat(source)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return removeGradleInit(destination)
	case err != nil:
		return err
	case runtime.GOOS != "windows":
		if info.IsDir() {
			return linkConfiguration(source, destination, installGradleDirLink)
		}
		return linkConfiguration(source, destination, os.Symlink)
	case !info.IsDir():
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		// Windows cannot rename a file over a previous directory junction.
		existing, err := os.Lstat(destination)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if existing != nil && (existing.IsDir() || core.ModeIsLink(existing.Mode())) {
			if err := removeGradleInit(destination); err != nil {
				return err
			}
		}
		return core.AtomicWriteExisting(destination, data)
	}
	// Only the worker's private Gradle home contains directory links.
	if target, err := os.Readlink(destination); err == nil && launcherSamePath(target, source) {
		return nil
	}
	if err := removeGradleInit(destination); err != nil {
		return err
	}
	return installGradleDirLink(source, destination)
}

func toolCacheReadOptional(path string) (string, error) {
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	if !utf8.Valid(text) {
		return "", fmt.Errorf("read %s: stream did not contain valid UTF-8", path)
	}
	return string(text), nil
}

func hasGradleCacheProperty(text string) bool {
	for _, line := range toolCacheLines(text) {
		if strings.HasPrefix(strings.TrimLeftFunc(line, unicode.IsSpace), "org.gradle.caching") {
			return true
		}
	}
	return false
}

func linkConfiguration(source, destination string, install func(string, string) error) error {
	if target, err := os.Readlink(destination); err == nil && workerRuntimePathEqual(target, source) {
		return nil
	}
	parent := filepath.Dir(destination)
	if parent == "" {
		return errors.New("configuration has no parent")
	}
	staging, err := os.MkdirTemp(parent, ".tmp")
	if err != nil {
		return err
	}
	defer core.RemoveAllLeftover(staging, core.LeftoverScratch)
	link := filepath.Join(staging, "config")
	if err := install(source, link); err != nil {
		return err
	}
	return os.Rename(link, destination)
}

func bazelPathScript() string {
	var conditions []string
	for _, name := range launcherBinEnvs {
		conditions = append(conditions, fmt.Sprintf(`{ [ -z "${%[1]s:-}" ] || [ "$mj_entry" != "${%[1]s}" ]; }`, name))
	}
	return strings.ReplaceAll(bazelPath, "@LAUNCHER_FILTER@", strings.Join(conditions, " && "))
}
