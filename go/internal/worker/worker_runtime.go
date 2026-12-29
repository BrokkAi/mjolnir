// Port of mj-worker/src/worker_runtime.rs.

// Target-side daemon and stdio proxy for the durable ACP relay protocol.
//
// The runtime itself (run_daemon, proxy, the supervisor) is
// worker_runtime_unix.go and its submodules, which build on every platform as
// Rust's do; Windows-specific launch and supervision live in their _windows files.

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// supportsToolCache is whether the worker points build tools at its shared
// caches (toolCachePrepare) and links the build cache configuration: Unix
// workers only, because both assume POSIX launchers and symlinks (#1293).
func supportsToolCache() bool {
	return runtime.GOOS != "windows"
}

// evidenceLaunchID is set once by worker run before startup preparation.
var evidenceLaunchID string

func SetEvidenceLaunchID(id string) { evidenceLaunchID = id }

// SetFencedLaunch selects the layout proved by an accepted launch.
func SetFencedLaunch(id string) {
	workerRootLayout = core.WorkerRootLayouts(true)
	evidenceLaunchID = id
}

var workerRootLayout = core.WorkerRootLayouts(false)

// SetWorkerRootLayout selects the layout from the root's persisted state.
func SetWorkerRootLayout(root string) error {
	layout, err := core.LocalWorkerRootLayout(root)
	if err != nil {
		return err
	}
	workerRootLayout = layout
	return nil
}
func startupEvidenceFile() string { return workerRootLayout.StartupEvidence }
func exitEvidenceFile() string    { return workerRootLayout.ExitEvidence }

// RecordStartupStep records which startup step this worker is on, in
// `worker-startup.json` in the worker root.
//
// A detached worker's only channel before it binds its control socket is its
// root directory, and its log stays empty until something logs at `warn`.
// Without this file a controller waiting for the socket cannot tell a worker
// that is still making progress from one that died without a word: both look
// like a directory with nothing in it. Every step is appended, so the record
// also says how long each step took, and the login-environment re-exec shows
// up as a second `start`.
//
// Best effort by design: a breadcrumb must never be the reason a worker fails
// to start.
func RecordStartupStep(root string, step string) {
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return
	}
	path := filepath.Join(root, startupEvidenceFile())
	at := time.Now().UTC().Format(startupRecordTimeFormat)
	var steps []any
	if body, err := os.ReadFile(path); err == nil {
		if record, err := jsonvalue.Parse(body); err == nil {
			if object, ok := record.(jsonvalue.Object); ok {
				if previous, ok := object.Get("steps"); ok {
					if array, ok := previous.([]any); ok {
						steps = array
					}
				}
			}
		}
	}
	// A worker that somehow restarted many times would otherwise grow this
	// file without end.
	if len(steps) >= 64 {
		steps = steps[len(steps)-63:]
	}
	steps = append(steps, jsonvalue.Object{{Key: "step", Value: step}, {Key: "at", Value: at}})
	startupProcessBirthOnce.Do(func() {
		identity, err := core.ProcessBirthIdentity(uint32(os.Getpid()))
		if err != nil {
			core.DiagnosticStderr("Mjolnir: could not record process identity: %v", err)
			return
		}
		startupProcessBirth = &identity
	})
	var processBirth any
	if startupProcessBirth != nil {
		processBirth = *startupProcessBirth
	}
	record := jsonvalue.Object{
		{Key: "step", Value: step},
		{Key: "at", Value: at},
		{Key: "pid", Value: uint32(os.Getpid())},
		{Key: "process_birth", Value: processBirth},
		{Key: "version", Value: core.PackageVersion},
		{Key: "steps", Value: steps},
	}
	if evidenceLaunchID != "" {
		record.Set("launch_id", evidenceLaunchID)
	}
	body, err := workerRuntimeMarshalPretty(record)
	if err != nil {
		core.DiagnosticStderr("Mjolnir: could not serialize startup step %s: %v", step, err)
		return
	}
	if err := core.AtomicWrite(path, body); err != nil {
		core.DiagnosticStderr("Mjolnir: could not record startup step %s: %v", step, err)
	}
}

// startupRecordTimeFormat is chrono's to_rfc3339_opts(Millis, true) for a
// UTC time.
const startupRecordTimeFormat = "2006-01-02T15:04:05.000Z07:00"

// startupProcessBirth is the process identity recorded with every step,
// computed once (Rust's OnceLock); nil when it could not be read.
var (
	startupProcessBirthOnce sync.Once
	startupProcessBirth     *string
)

// RecordStartupFailure records the preparation error alongside the last
// startup breadcrumb. The worker stays alive after this point, so its exit
// record cannot carry the failure that the daemon needs to explain a failed
// launch.
func RecordStartupFailure(root string, step string, errorText string) {
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return
	}
	path := filepath.Join(root, startupEvidenceFile())
	record := jsonvalue.Object{}
	if body, err := os.ReadFile(path); err == nil {
		if value, err := jsonvalue.Parse(body); err == nil {
			if object, ok := value.(jsonvalue.Object); ok {
				record = object
			}
		}
	}
	boundedError := errorText
	count := 0
	for index := range errorText {
		if count == 8_192 {
			boundedError = errorText[:index]
			break
		}
		count++
	}
	record.Set("failure", jsonvalue.Object{
		{Key: "step", Value: step},
		{Key: "error", Value: boundedError},
		{Key: "at", Value: time.Now().UTC().Format(startupRecordTimeFormat)},
	})
	if evidenceLaunchID != "" {
		record.Set("launch_id", evidenceLaunchID)
	}
	body, err := workerRuntimeMarshalPretty(record)
	if err != nil {
		core.DiagnosticStderr("Mjolnir: could not serialize startup failure at %s: %v", step, err)
		return
	}
	if err := core.AtomicWrite(path, body); err != nil {
		core.DiagnosticStderr("Mjolnir: could not record startup failure at %s: %v", step, err)
	}
}

const githubCLIBinEnv = "MJ_GITHUB_CLI_BIN"

// Highest precedence first; all launcher PATH consumers share this contract.
// Git wrappers precede MJ_MBX_BIN so resumed workers shadow any legacy `gh`/
// `slopcop` wrappers left in `<worker_root>/bin` before Git setup isolation.
var launcherBinEnvs = [...]string{"MJ_BUILD_TOOL_BIN", githubCLIBinEnv, core.SessionMbxBinEnv}

func launcherPathShell() string {
	var result strings.Builder
	result.WriteString("mj_prefix=\n")
	var conditions []string
	for _, name := range launcherBinEnvs {
		fmt.Fprintf(&result, `if [ -n "${%[1]s:-}" ]; then case "$mj_prefix:" in *:"${%[1]s}":*|"${%[1]s}":*) ;; *) mj_prefix=${mj_prefix:+$mj_prefix:}${%[1]s} ;; esac; fi
`, name)
		conditions = append(conditions, fmt.Sprintf(`{ [ -z "${%[1]s:-}" ] || [ "$mj_entry" != "${%[1]s}" ]; }`, name))
	}
	result.WriteString(strings.ReplaceAll(`if [ -n "$mj_prefix" ]; then
    case ":${PATH:-}:" in
        ":${mj_prefix}:"*) ;;
        *)
            mj_path=
            mj_path_set=
            if [ -n "${PATH:-}" ]; then
                mj_rest=${PATH}
                while :; do
                    case "$mj_rest" in
                        *:*) mj_entry=${mj_rest%%:*}; mj_rest=${mj_rest#*:}; mj_more=yes ;;
                        *) mj_entry=$mj_rest; mj_more= ;;
                    esac
                    if @FILTER@; then
                        if [ -n "$mj_path_set" ]; then mj_path=$mj_path:$mj_entry; else mj_path=$mj_entry; fi
                        mj_path_set=yes
                    fi
                    [ -n "$mj_more" ] || break
                done
            fi
            PATH=$mj_prefix${mj_path_set:+:$mj_path}
            export PATH
            ;;
    esac
fi
unset mj_prefix mj_path mj_path_set mj_rest mj_entry mj_more
`, "@FILTER@", strings.Join(conditions, " && ")))
	return result.String()
}

func githubCLILoginShellCommand(command string) string {
	return launcherPathShell() + "unset " + githubCLIBinEnv + " GH_TOKEN GITHUB_TOKEN; " + command
}

// homeFrom is the home directory lookup names: HOME on Unix. A Windows
// account's environment holds USERPROFILE and no HOME
// (harnessinstall.discoverWindowsAccount), and the harnesses read USERPROFILE
// first, as core.UserHome does, so there USERPROFILE leads and HOME, which
// Git for Windows also honours, follows.
func homeFrom(lookup func(name string) (string, bool)) (string, bool) {
	names := []string{"HOME"}
	if runtime.GOOS == "windows" {
		names = []string{"USERPROFILE", "HOME"}
	}
	for _, name := range names {
		if home, ok := lookup(name); ok {
			return core.LocalDirectory(home), true
		}
	}
	return "", false
}

// homeFromEnvironment is the home directory a session's environment map names.
func homeFromEnvironment(environment map[string]string) (string, bool) {
	return homeFrom(func(name string) (string, bool) { return core.LookupEnvironment(environment, name) })
}

// homeFromProcess is the home directory this worker process runs with.
func homeFromProcess() (string, bool) {
	return homeFrom(os.LookupEnv)
}

func restoreMbxLauncher(root string, home *string, environment map[string]string) error {
	if _, present := environment[core.SessionMbxBinEnv]; !present {
		if _, cached := environment["MBX_SHIMS_DIR"]; cached {
			// Paths join and become absolute as Rust's Path::join and
			// std::path::absolute do, keeping `..` components rather than
			// cleaning them away as filepath.Join and filepath.Abs would.
			bin := core.Join(root, "bin")
			if info, err := os.Stat(bin); err == nil && info.IsDir() {
				environment[core.SessionMbxBinEnv] = bin
			}
		}
	}
	if bin := environment[core.SessionMbxBinEnv]; bin != "" {
		if !filepath.IsAbs(bin) {
			if home != nil && filepath.IsAbs(*home) {
				bin = core.Join(*home, bin)
			} else {
				bin = core.Join(root, "bin")
			}
			absolute, err := core.AbsolutePath(bin)
			if err != nil {
				return fmt.Errorf("resolve mbx launcher directory: %w", err)
			}
			bin = absolute
			environment[core.SessionMbxBinEnv] = bin
		}
		// Entries compare as paths, as Rust's PathBuf equality does, so a
		// spelling with a trailing slash is the same directory; joining
		// refuses an entry holding the separator, as join_paths does.
		entries := []string{bin}
		inherited, _ := core.LookupEnvironment(environment, "PATH")
		for _, entry := range filepath.SplitList(inherited) {
			if !workerRuntimePathEqual(entry, bin) {
				entries = append(entries, entry)
			}
		}
		path, err := core.JoinPathListForTarget(entries, core.ThisMachineOS())
		if err != nil {
			return err
		}
		core.SetEnvironmentForTarget(environment, "PATH", path, core.ThisMachineOS())
	}
	return nil
}

// AcpSupervisorSpec is the launch description the ACP supervisor re-execs
// against (serde deny_unknown_fields).
type AcpSupervisorSpec struct {
	DecisionHarness core.HarnessKind  `json:"decision_harness,omitempty"`
	Command         string            `json:"command"`
	Args            []string          `json:"args"`
	Environment     map[string]string `json:"environment"`
	// ExcludedEnvironment names variables removed from the bridge's
	// environment after the login environment is merged in, as the launch
	// description names them.
	ExcludedEnvironment []string `json:"excluded_environment,omitempty"`
	Cwd                 string   `json:"cwd"`
	// HarnessLease is the shared advisory lock the supervisor holds for the
	// complete lifetime of a managed harness process tree.
	HarnessLease *string `json:"harness_lease,omitempty"`
	// NodeLease is the shared advisory lock the supervisor holds for the
	// managed Node.js runtime used by this ACP process tree.
	NodeLease *string `json:"node_lease,omitempty"`
}

// MarshalJSON writes the spec as serde does: an empty args list and
// environment are present as `[]` and `{}`.
func (s AcpSupervisorSpec) MarshalJSON() ([]byte, error) {
	type plain AcpSupervisorSpec
	value := plain(s)
	if value.Args == nil {
		value.Args = []string{}
	}
	if value.Environment == nil {
		value.Environment = map[string]string{}
	}
	return workerRuntimeMarshalJSON(value)
}

// UnmarshalJSON decodes the spec with serde's deny_unknown_fields and its
// required fields.
func (s *AcpSupervisorSpec) UnmarshalJSON(data []byte) error {
	type plain AcpSupervisorSpec
	var value plain
	if err := workerRuntimeDecodeStrict(data, &value, "command", "args", "environment", "cwd"); err != nil {
		return err
	}
	*s = AcpSupervisorSpec(value)
	return nil
}

// Project recipes and the harness must exclude the same inherited variables.
func launchExcludedEnvironment(config *core.WorkerLaunchConfig, inherited map[string]string) []string {
	excluded := slices.Clone(config.ExcludedEnvironment)
	excluded = append(excluded, core.FastinoKeyEnvironment, core.WorkerTelemetryCapture, core.WorkerTelemetryConsent, core.JevProviderEnvironment)
	excluded = gitConfigExclusions(excluded, inherited, config.Environment, config.TargetEnvironment)
	if config.NoGithubCredentials {
		excluded = credentialFreeExclusions(excluded)
	}
	return sessionGitConfigExclusions(excluded, config.Environment)
}

// AcpSupervisorSpecFrom is Rust's `From<&WorkerLaunchConfig>`.
func AcpSupervisorSpecFrom(config *core.WorkerLaunchConfig) AcpSupervisorSpec {
	inherited := map[string]string{}
	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok {
			inherited[name] = value
		}
	}
	environment := make(map[string]string, len(config.Environment))
	applyEnvOverrides(environment, config.Environment)
	return AcpSupervisorSpec{
		Command:             config.BridgeCommand,
		Args:                slices.Clone(config.BridgeArgs),
		Environment:         environment,
		ExcludedEnvironment: launchExcludedEnvironment(config, inherited),
		Cwd:                 config.Cwd,
	}
}

// AcpSupervisorSpecRead reads a spec written by writeSpec.
func AcpSupervisorSpecRead(path string) (AcpSupervisorSpec, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return AcpSupervisorSpec{}, fmt.Errorf("read ACP supervisor spec %s: %w", path, err)
	}
	var spec AcpSupervisorSpec
	if err := json.Unmarshal(body, &spec); err != nil {
		return AcpSupervisorSpec{}, fmt.Errorf("parse ACP supervisor spec %s: %w", path, err)
	}
	return spec, nil
}

func (s *AcpSupervisorSpec) writeSpec(path string) error {
	body, err := workerRuntimeMarshalPretty(s)
	if err != nil {
		return err
	}
	return core.AtomicWrite(path, body)
}

// excludeFromHarnessEnvironment removes the variables a launch excludes from
// the harness environment it is about to write into a bridge spec, and says
// once, at info, which of them the target had set. `environment` is the
// merged session environment, login environment included; `overrides` is
// what the spec carries.
func excludeFromHarnessEnvironment(harness core.HarnessKind, excluded []string, environment map[string]string, overrides map[string]string) {
	var present []string
	for _, name := range excluded {
		_, inEnvironment := core.LookupEnvironment(environment, name)
		_, inOverrides := core.LookupEnvironment(overrides, name)
		if inEnvironment || inOverrides {
			present = append(present, name)
		}
	}
	if len(present) > 0 {
		slog.Info("removed settings the launch excludes from the harness environment",
			"harness", harness.DisplayName(), "removed", strings.Join(present, ", "))
	}
	for _, name := range excluded {
		delete(overrides, name)
	}
}

// enforceExecutionPolicy applies a target's execution policy to the harness
// environment.
//
// This is worker behaviour, so it lives here rather than with the foundation
// type it edits.
func enforceExecutionPolicy(config *core.WorkerLaunchConfig) error {
	if config.Environment == nil {
		config.Environment = map[string]string{}
	}
	return config.Harness.ConfigureExecutionEnvironment(config.ExecutionPolicy, config.Environment)
}

// codexConfigEnv is the environment variable codex-acp reads as its startup
// configuration.
const codexConfigEnv = "CODEX_CONFIG"

// pinAcceptedBridgeSelectors pins the selectors a harness can only take
// before it opens a session into the bridge's environment.
//
// This is the one place that knows what a harness needs pre-start. Claude
// takes its model in the ACP `session/new` and `session/load` request, which
// the acp module builds from the same accepted configuration at every bridge
// launch; Codex has no such field and takes it here instead. Kimi, Grok and
// Muse need nothing before the handshake: the worker restores their accepted
// selectors on the live session once it is open.
//
// Codex derives a resumed thread's turn context from the launch request, not
// from what the thread recorded, and codex-acp sends the profile's provider
// but never a model. A resume therefore opens on the `model` in the profile's
// `config.toml` — and Codex reports that as a mismatch ("This session was
// recorded with X but is resuming with Y") before the worker can restore the
// accepted selector after the handshake. `CODEX_CONFIG` is the only pre-start
// channel codex-acp exposes for this; the model cannot travel in the ACP
// request, the way Claude's `claudeCode.options.model` does.
//
// Keys already in `CODEX_CONFIG` are kept, and only `model` is written: mode
// and permission keys set here would be discarded, because codex-acp merges
// this configuration ahead of the policy keys it derives from the target.
//
// The accepted reasoning effort is deliberately not pinned. Codex does not
// warn about it, and the worker restores it on the live session once the
// handshake completes, so pinning it here would only risk changing the
// effort the resumed thread starts on.
//
// `model` is LaunchSpec.startupModel: the accepted model, or for a new
// session the one it was created for, so a new thread also starts on its own
// model rather than the profile default (issue 1217).
func pinAcceptedBridgeSelectors(harness core.HarnessKind, environment map[string]string, model *string) error {
	if harness != core.HarnessKindCodex || model == nil {
		return nil
	}
	return updateCodexConfig(environment, func(config *jsonvalue.Object) error {
		config.Set("model", *model)
		return nil
	})
}

func updateCodexConfig(environment map[string]string, edit func(*jsonvalue.Object) error) error {
	config := jsonvalue.Object{}
	if existing, ok := core.LookupEnvironment(environment, codexConfigEnv); ok {
		value, err := jsonvalue.Parse([]byte(existing))
		object, isObject := value.(jsonvalue.Object)
		if err != nil || !isObject {
			return fmt.Errorf("%s must be a JSON object", codexConfigEnv)
		}
		config = object
	}
	if err := edit(&config); err != nil {
		return err
	}
	encoded, err := jsonvalue.Marshal(config)
	if err != nil {
		return err
	}
	applyEnvOverrides(environment, map[string]string{codexConfigEnv: string(encoded)})
	return nil
}

// CredentialEndpoint is where this relay's harness keeps its home, resolved
// solely from the launch config. Credential and skills requests carry no
// path, so a caller cannot steer a read or write outside the session's
// harness home.
type CredentialEndpoint struct {
	NoGithubCredentials bool
	Harness             core.HarnessKind
	// Home is the session's harness home; skills trees sync under it.
	Home   string
	Marker string
}

// credentialEndpoint is Rust's `Result<CredentialEndpoint, String>`: the
// error carries only the message.
func credentialEndpoint(config *core.WorkerLaunchConfig) (CredentialEndpoint, error) {
	home := config.HarnessHome
	if home == "" {
		// A config persisted before the home was stated outright. Those
		// releases always set the harness home variable.
		key := config.Harness.HomeEnv()
		value, ok := core.LookupEnvironment(config.Environment, key)
		if !ok {
			return CredentialEndpoint{}, fmt.Errorf("worker launch config has no harness home and no %s entry, so it cannot locate harness credentials", key)
		}
		home = config.Harness.HomeFromEnvironment(value)
	}
	marker := core.HarnessAuthenticationMarker(config.Harness, home)
	if config.AuthenticationMarker != nil {
		marker = filepath.Join(home, *config.AuthenticationMarker)
	}
	return CredentialEndpoint{
		NoGithubCredentials: config.NoGithubCredentials,
		Harness:             config.Harness,
		Home:                home,
		Marker:              marker,
	}, nil
}

func resolveRelativeHarnessHome(config *core.WorkerLaunchConfig, base string) {
	if config.Harness.NestedHome() {
		if key, value, ok := core.LookupEnvironmentKey(config.Environment, "XDG_DATA_HOME"); ok && !filepath.IsAbs(value) {
			applyEnvOverrides(config.Environment, map[string]string{key: filepath.Join(base, value)})
		}
	}
	key := config.Harness.HomeEnv()
	if actual, value, ok := core.LookupEnvironmentKey(config.Environment, key); ok && !filepath.IsAbs(value) {
		applyEnvOverrides(config.Environment, map[string]string{actual: filepath.Join(base, value)})
	}
	if !filepath.IsAbs(config.HarnessHome) && config.HarnessHome != "" {
		config.HarnessHome = filepath.Join(base, config.HarnessHome)
	}
	for _, key := range []string{"AWS_SHARED_CREDENTIALS_FILE", "AWS_CONFIG_FILE"} {
		if actual, value, ok := core.LookupEnvironmentKey(config.Environment, key); ok && !filepath.IsAbs(value) {
			applyEnvOverrides(config.Environment, map[string]string{actual: filepath.Join(base, value)})
		}
	}
	for index, directory := range config.WritableDirectories {
		if !filepath.IsAbs(directory) {
			config.WritableDirectories[index] = filepath.Join(base, directory)
		}
	}
	if memory := config.ProjectMemory; memory != nil {
		if memory.HistorySocket != nil && !filepath.IsAbs(*memory.HistorySocket) {
			socket := filepath.Join(base, *memory.HistorySocket)
			memory.HistorySocket = &socket
		}
		if !filepath.IsAbs(memory.Root) {
			relativeRoot := memory.Root
			memory.Root = filepath.Join(base, relativeRoot)
			for index, directory := range config.AdditionalDirectories {
				if directory == relativeRoot {
					config.AdditionalDirectories[index] = memory.Root
				}
			}
		}
		if memory.BaselineRoot == "" {
			parent := "."
			if memory.Root != string(filepath.Separator) {
				parent = filepath.Dir(memory.Root)
			}
			memory.BaselineRoot = filepath.Join(parent, ".hel-memory-baseline")
		}
		if !filepath.IsAbs(memory.BaselineRoot) {
			memory.BaselineRoot = filepath.Join(base, memory.BaselineRoot)
		}
	}
}

func reviewerWorkspaceDirectories(config *core.WorkerLaunchConfig) []string {
	var directories []string
	for _, directory := range config.AdditionalDirectories {
		if config.ProjectMemory == nil || directory != config.ProjectMemory.Root {
			directories = append(directories, directory)
		}
	}
	return directories
}

// directorySet is the one owner of "is this path a directory already in the
// set". Equal spellings (workerRuntimePathEqual) always match. With lookup set,
// two different spellings also match when both exist and pathIdentityOf gives
// them the same identity, so aliases of one directory (letter case on a
// case-insensitive folder, 8.3 names, junctions, symbolic links) collapse
// while case-distinct siblings in a case-sensitive folder stay apart. A path
// whose identity cannot be read matches by spelling only. Without lookup the
// set reads nothing from the file system.
type directorySet struct {
	lookup     bool
	paths      []string
	identities []pathIdentity
}

func (s *directorySet) match(path string) (found bool, id pathIdentity, known bool) {
	if slices.ContainsFunc(s.paths, func(member string) bool { return workerRuntimePathEqual(member, path) }) {
		return true, id, false
	}
	if s.lookup {
		id, known = pathIdentityOf(path)
	}
	return known && slices.Contains(s.identities, id), id, known
}

func (s *directorySet) contains(path string) bool {
	found, _, _ := s.match(path)
	return found
}

func (s *directorySet) add(path string) bool {
	found, id, known := s.match(path)
	if found {
		return false
	}
	s.paths = append(s.paths, path)
	if known {
		s.identities = append(s.identities, id)
	}
	return true
}

// windowsVolumeGUIDPrefix is the volume part, `\\?\Volume{GUID}\` in lower
// case, of a path GetFinalPathNameByHandle gives with VOLUME_NAME_GUID; false
// for any other form, so a path without it gets no identity.
func windowsVolumeGUIDPrefix(finalPath string) (string, bool) {
	const head, guidLength = `\\?\Volume{`, 36
	end := len(head) + guidLength
	if len(finalPath) < end+2 || !strings.EqualFold(finalPath[:len(head)], head) || finalPath[end:end+2] != `}\` {
		return "", false
	}
	for i, r := range finalPath[len(head):end] {
		dash := i == 8 || i == 13 || i == 18 || i == 23
		if dash != (r == '-') || (!dash && !strings.ContainsRune("0123456789abcdefABCDEF", r)) {
			return "", false
		}
	}
	return strings.ToLower(finalPath[:end+2]), true
}

// acpAdditionalDirectories is the directories one ACP session may write, as
// the bridge receives them: the launch's workspace roots, its
// WritableDirectories (absent for Muse, which takes a single root), and the project-memory replica.
func acpAdditionalDirectories(config *core.WorkerLaunchConfig, seen *directorySet) []string {
	if config.Cwd != "" {
		seen.add(config.Cwd)
	}
	directories := append([]string{}, config.AdditionalDirectories...)
	for _, path := range directories {
		seen.add(path)
	}
	if config.Harness != core.HarnessKindMuse {
		for _, directory := range config.WritableDirectories {
			if seen.add(directory) {
				directories = append(directories, directory)
			}
		}
	}
	if config.Harness != core.HarnessKindClaude && config.Harness != core.HarnessKindMuse &&
		config.ProjectMemory != nil && seen.add(config.ProjectMemory.Root) {
		directories = append(directories, config.ProjectMemory.Root)
	}
	return directories
}

// areDirectories is whether this machine has each path as a directory, in the
// order of paths. It fails, naming the paths, when some do not answer before
// budget ends.
func areDirectories(ctx context.Context, budget *preparationStepBudget, paths []string, stat func(string) (os.FileInfo, error)) ([]bool, error) {
	found, stuckAt, err := allAnswered(readDirectories(ctx, budget, paths, func(_ context.Context, path string, _ func(string)) (bool, error) {
		info, err := stat(path)
		return err == nil && info.IsDir(), nil
	}))
	if stuckAt != "" {
		return nil, fmt.Errorf("the writable directory %s did not respond: %w", stuckAt, err)
	}
	return found, err
}

func resolveRelativeWorkerRoot(root string, base string) string {
	if !filepath.IsAbs(root) {
		return filepath.Join(base, root)
	}
	return root
}

// workerRuntimeMarshalJSON encodes v as serde_json::to_vec does: without
// Go's HTML escaping and without a trailing newline.
func workerRuntimeMarshalJSON(v any) ([]byte, error) {
	return core.SerdeJSON(v)
}

// workerRuntimeMarshalPretty encodes v as serde_json::to_vec_pretty does:
// two-space indent, no HTML escaping, no trailing newline.
func workerRuntimeMarshalPretty(v any) ([]byte, error) {
	return core.SerdeJSONPretty(v)
}

// workerRuntimeDecodeStrict decodes data into v as serde does with
// deny_unknown_fields, and fails as serde does when a required field is
// absent.
func workerRuntimeDecodeStrict(data []byte, v any, required ...string) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if len(required) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range required {
		if _, ok := fields[name]; !ok {
			return errors.New("missing field `" + name + "`")
		}
	}
	return nil
}

// workerRuntimePathComponents follows native path component rules without resolving parents.
func workerRuntimePathComponents(path string) []string {
	if path == "" {
		return nil
	}
	volume := path[:len(filepath.VolumeName(path))]
	rest := path[len(volume):]
	var components []string
	if volume != "" {
		components = append(components, volume)
	}
	rooted := len(rest) > 0 && os.IsPathSeparator(rest[0])
	// Non-disk Windows prefixes (UNC, verbatim and device) imply a root.
	if runtime.GOOS == "windows" && volume != "" && !(len(volume) == 2 && volume[1] == ':') {
		rooted = true
	}
	if rooted {
		components = append(components, string(filepath.Separator))
	}
	start := 0
	for i := 0; i <= len(rest); i++ {
		if i < len(rest) && !os.IsPathSeparator(rest[i]) {
			continue
		}
		part := rest[start:i]
		if part != "" && (part != "." || (start == 0 && !rooted)) {
			components = append(components, part)
		}
		start = i + 1
	}
	return components
}

// workerRuntimePathText joins native components without introducing a separator
// between a drive-relative volume and its first component.
func workerRuntimePathText(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	var result string
	for _, part := range parts {
		if result == "" {
			result = part
			continue
		}
		if part == string(filepath.Separator) {
			result += part
			continue
		}
		if !os.IsPathSeparator(result[len(result)-1]) && !(runtime.GOOS == "windows" && len(filepath.VolumeName(result)) == len(result)) {
			result += string(filepath.Separator)
		}
		result += part
	}
	return result
}

func workerRuntimePathParent(path string) (string, bool) {
	parts := workerRuntimePathComponents(path)
	if len(parts) == 0 {
		return "", false
	}
	if len(parts) == 1 && (parts[0] == string(filepath.Separator) || (runtime.GOOS == "windows" && len(filepath.VolumeName(parts[0])) == len(parts[0]))) {
		return "", false
	}
	if len(parts) == 2 && runtime.GOOS == "windows" && len(filepath.VolumeName(parts[0])) == len(parts[0]) && parts[1] == string(filepath.Separator) {
		return "", false
	}
	return workerRuntimePathText(parts[:len(parts)-1]), true
}

func workerRuntimeFileName(path string) (string, bool) {
	parts := workerRuntimePathComponents(path)
	if len(parts) == 0 {
		return "", false
	}
	last := parts[len(parts)-1]
	if last == "." || last == ".." || last == string(filepath.Separator) || (runtime.GOOS == "windows" && len(parts) == 1 && len(filepath.VolumeName(last)) == len(last)) {
		return "", false
	}
	return last, true
}

// workerRuntimeComponentCompare folds only a Windows volume; ordinary
// components are exact so authorization cannot cross case-sensitive siblings.
func workerRuntimeComponentCompare(a, b string, index int) int {
	if runtime.GOOS == "windows" && index == 0 && len(a) > 0 && len(b) > 0 && len(filepath.VolumeName(a)) == len(a) && len(filepath.VolumeName(b)) == len(b) {
		fold := func(value string) string {
			return strings.Map(func(r rune) rune {
				minimum := r
				for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
					if next < minimum {
						minimum = next
					}
				}
				return minimum
			}, filepath.FromSlash(value))
		}
		a, b = fold(a), fold(b)
	}
	return strings.Compare(a, b)
}

func workerRuntimeStripPrefix(path, base string) (string, bool) {
	parts, prefix := workerRuntimePathComponents(path), workerRuntimePathComponents(base)
	if len(prefix) > len(parts) {
		return "", false
	}
	for i := range prefix {
		if workerRuntimeComponentCompare(parts[i], prefix[i], i) != 0 {
			return "", false
		}
	}
	return workerRuntimePathText(parts[len(prefix):]), true
}

func workerRuntimePathEqual(a, b string) bool {
	parts, other := workerRuntimePathComponents(a), workerRuntimePathComponents(b)
	if len(parts) != len(other) {
		return false
	}
	for i := range parts {
		if workerRuntimeComponentCompare(parts[i], other[i], i) != 0 {
			return false
		}
	}
	return true
}

// preparationGate admits one harness preparation at a time and names the
// one that holds it: its attempt, its current step and when that step began
// (Rust: unix::PreparationGate, re-exported here; Rust keeps it on Unix
// only). A held gate is a non-nil activity.
//
// The gate is also the owner the worker joins before it stops: a writer
// keeps it held until the blocking work it detached has exited, and close
// ends admission and waits for that release in one decision. Rust gets the
// same join from its process exit (dropping the Tokio runtime waits for every
// blocking thread); the Go daemon also runs in-process, so it must join the
// writers itself before its caller removes the files they write.
type preparationGate struct {
	mu       sync.Mutex
	activity *preparationActivity
	// drained is non-nil once the gate is closed, and is closed when no
	// writer holds it any more.
	drained chan struct{}
}

type preparationActivity struct {
	attempt   string
	step      string
	startedAt time.Time
}

// setStep records the step the gate's holder is in.
func (g *preparationGate) setStep(step string, startedAt time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activity == nil {
		panic("preparation writer owns the gate")
	}
	g.activity.step = step
	g.activity.startedAt = startedAt
}

func (g *preparationGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	held := g.activity != nil
	g.activity = nil
	if held && g.drained != nil {
		close(g.drained)
	}
}

// close admits no further preparation and returns a channel closed once the
// writer holding the gate, with every blocking step it detached, has
// released it. Closing again returns the same channel.
func (g *preparationGate) close() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.drained == nil {
		g.drained = make(chan struct{})
		if g.activity == nil {
			close(g.drained)
		}
	}
	return g.drained
}

// AppliedReloadRuntime is what the coordinator's application of a reload
// hands the next bridge: whether a staged candidate was committed, and the
// environment and sub-agent registration the profile configurators settled
// (Rust defines it in the Unix runtime, the only place reloads apply).
type AppliedReloadRuntime struct {
	committed         bool
	environment       map[string]string
	subagentMCPSocket *SubagentMcpSocket
	utilMCPSocket     *UtilMcpSocket
	managedSubagent   bool
}

// The coordinator answers every relay-backed restart in event order.
// Only a reload can also carry a new runtime or a failure resolution.
type reloadOutcome struct {
	restorePlan core.PlanRequirement
	runtime     *AppliedReloadRuntime
	failure     *ReloadResolution
}

// HarnessReload synchronizes a bridge restart with the coordinator.
// The transition is optional. Copies of the event share one acknowledgement.
type HarnessReload struct {
	harness    core.HarnessKind
	mu         sync.Mutex
	transition *HarnessReloadTransition
	applied    chan<- reloadOutcome
}

// newHarnessReload wraps transition with the channel its acknowledgement
// arrives on.
func newHarnessReload(harness core.HarnessKind, transition *HarnessReloadTransition) (*HarnessReload, <-chan reloadOutcome) {
	applied := make(chan reloadOutcome, 1)
	return &HarnessReload{harness: harness, transition: transition, applied: applied}, applied
}

// take hands out the transition and its acknowledgement once.
func (r *HarnessReload) take() (*HarnessReloadTransition, chan<- reloadOutcome, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.applied == nil {
		return nil, nil, false
	}
	transition, applied := r.transition, r.applied
	r.transition, r.applied = nil, nil
	return transition, applied, true
}

// awaitHarnessReloadApplied sends restarting and waits for the coordinator's
// restart decision. Once the reload is handed to the coordinator,
// retirement is owned by that decision, so the wait does not end with
// shutdown; reporting is the runtime's uncancelled reporting context. A
// coordinator that stops without answering drops the reload, as Rust drops
// the oneshot sender.
func awaitHarnessReloadApplied(reporting context.Context, events *RuntimeEventSender, restarting core.RuntimeEventHarnessRestarting, applied <-chan reloadOutcome) (reloadOutcome, error) {
	if err := emitRuntimeEvent(reporting, events, restarting); err != nil {
		return reloadOutcome{}, err
	}
	select {
	case outcome := <-applied:
		return outcome, nil
	case <-events.closed():
		// A coordinator that applied the reload before it stopped still
		// answered.
		select {
		case outcome := <-applied:
			return outcome, nil
		default:
		}
		return reloadOutcome{}, errors.New("coordinator stopped during harness restart: channel closed")
	}
}

const (
	bridgeStdinShutdownWait = time.Second
	bridgeGraceWait         = 2 * time.Second
	bridgeCleanupWait       = 2 * time.Second
	supervisorExitMargin    = time.Second
	// supervisorShutdownWait is what the caller must outwait: stdin
	// shutdown, bridge grace, and tree cleanup, plus a margin.
	supervisorShutdownWait = bridgeStdinShutdownWait + bridgeGraceWait + bridgeCleanupWait + supervisorExitMargin
)

// The wait must exceed the steps it covers (Rust asserts this at compile
// time; a negative constant does not convert).
const _ = uint64(supervisorShutdownWait - (bridgeStdinShutdownWait + bridgeGraceWait + bridgeCleanupWait) - 1)
