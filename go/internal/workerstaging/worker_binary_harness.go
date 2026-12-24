// Port of mj-worker-staging/src/worker_binary/harness.rs.

package workerstaging

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// WorkspacePaths is the repository paths a worker opens: the primary
// repository's, then the others'. sessionID and containerWorkspace identify
// the session whose workspace is used, which for a sub-agent child is its
// parent; containerWorkspace is nil when the session recorded none.
func WorkspacePaths(locator *core.TargetsTargetLocator, bundle *core.ProjectBundle, sessionID string, containerWorkspace *string) (string, []string, error) {
	var root string
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorSshHostBare:
		return "", nil, errors.New("local bare projects use their selected directory")
	case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare:
		root = locator.Workspace
	default:
		root = core.ContainerWorkspaceRoot(containerWorkspace)
	}
	if locator.Kind == core.TargetsTargetLocatorAwsEc2 && root != ".local/share/hel/workspaces/"+sessionID {
		return "", nil, errors.New("AWS workspace does not match session")
	}
	primary := bundle.Primary()
	if primary == nil {
		return "", nil, errors.New("bundle primary is missing")
	}
	primaryPath := root + "/" + primary.Destination
	additional := []string{}
	for _, repository := range bundle.Repositories {
		if repository.ID != bundle.PrimaryRepo {
			additional = append(additional, root+"/"+repository.Destination)
		}
	}
	return primaryPath, additional, nil
}

// BridgeReadinessStage is the stage shown after the worker is reachable and
// while its ACP bridge becomes ready. Every remaining harness launches
// through a default launcher that can fetch it, so the stage names the
// harness being installed.
func BridgeReadinessStage(profile *core.HarnessProfile) core.ProvisionStage {
	return core.ProvisionStage{Kind: core.ProvisionStageInstalling, Harness: profile.Kind}
}

// BridgeLaunch is the target-provided launcher used before the worker
// decides whether to replace it with an exact managed installation.
func BridgeLaunch(harness core.HarnessKind, policy core.ExecutionPolicy) (string, []string) {
	return core.FallbackLaunch(harness, policy)
}

func PreflightHarness(template core.TargetTemplate, profile *core.HarnessProfile, executor core.CommandExecutor) error {
	if template.HostOS().IsWindows() {
		if refusal, refused := core.TargetLaunchRefusal(profile.Kind, template); refused {
			return errors.New(refusal)
		}
		command := core.NewCommandSpec("git", []string{"--version"})
		if sshBare, ok := template.(core.TargetTemplateSshBare); ok {
			ssh := core.SshTargetFromSshConnection(&sshBare.SSH)
			command = core.SSHWindowsDirectCommand(core.SshTrafficClassControl, &ssh, []string{"git", "--version"})
		}
		if _, err := targets.ExecuteChecked(executor, command.WithPurpose("preflight remote Git")); err != nil {
			return fmt.Errorf("Git is missing or unusable on the Windows target; install Git for Windows: %w", err)
		}
		return nil
	}
	if sshBare, ok := template.(core.TargetTemplateSshBare); ok {
		ssh := core.SshTargetFromSshConnection(&sshBare.SSH)
		if _, err := targets.ExecuteChecked(executor, targets.SSHLoginScript(&ssh,
			"git --version >/dev/null || { echo 'Git is missing or unusable; install Git and, on macOS, the Xcode Command Line Tools on the target' >&2; exit 1; }",
		).WithPurpose("preflight remote Git")); err != nil {
			return err
		}
	}
	// Only a managed installation downloads Node.js. A daemon container's
	// local sessions run the image's harnesses and never reach this check.
	if !core.HarnessUsesNodeRuntime(profile.Kind) || TemplateHarnessRuntimePolicy(template) != core.HarnessRuntimePolicyManaged {
		return nil
	}
	// Mjolnir installs its own pinned Node.js when the target has no
	// compatible runtime. The worker performs that download, so the
	// controller only needs to establish that one of the two paths exists
	// before provisioning creates target state.
	script := nodeOrDownloaderPreflightScript(profile.Kind)
	path, hasPath := profile.Environment.Get("PATH")
	args := []string{"-lc", script}
	if hasPath {
		args = []string{"-c", "export PATH=\"$1\"; " + script, "mj-node-preflight", path}
	}
	var command core.CommandSpec
	var destination string
	switch template := template.(type) {
	case core.TargetTemplateLocalBare:
		command, destination = core.NewCommandSpec("sh", args), "local host"
	case core.TargetTemplateSshBare:
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		if hasPath {
			command = core.SSHCommand(core.SshTrafficClassControl, &ssh, append([]string{"sh"}, args...))
		} else {
			command = targets.SSHLoginScript(&ssh, script)
		}
		destination = ssh.Destination
	case core.TargetTemplateAwsEc2:
		// The instance does not exist before provisioning creates it, and
		// its worker installs Node.js there itself.
		return nil
	case core.TargetTemplateAppleContainer, core.TargetTemplateLocalDocker,
		core.TargetTemplateLocalPodman, core.TargetTemplateSshAppleContainer, core.TargetTemplateSshDocker,
		core.TargetTemplateSshNitro, core.TargetTemplateSshPodman:
		panic("unreachable: a container's image provides its harness (TemplateHarnessRuntimePolicy)")
	}
	command = command.WithPurpose("preflight managed harness Node.js")
	output, err := executor.Execute(&command)
	if err != nil {
		return err
	}
	if output.Status == 0 {
		return nil
	}
	failure := targets.CommandErrorDetail(output.Stderr)
	if failure == "" {
		failure = fmt.Sprintf("%s failed with status %d", command.Purpose, output.Status)
	}
	return fmt.Errorf("%s launch preflight failed on %s; provide Node.js %s+ with npm and npx on the target PATH, or use a target where Mjolnir's managed runtime can run: %w",
		profile.Kind.DisplayName(), destination, core.HarnessNodeMinimumVersion(profile.Kind), errors.New(failure))
}

func nodeOrDownloaderPreflightScript(harness core.HarnessKind) string {
	minimum := core.HarnessNodeMinimumVersion(harness)
	installedNodeCheck := core.NodeVersionCheckScript(minimum)
	managedNodeCheck := core.NodeVersionCheckForScript("\"$managed/bin/node\"", minimum)
	return "if command -v node >/dev/null 2>&1 && " + installedNodeCheck + " && command -v npm >/dev/null 2>&1 && npm --version >/dev/null 2>&1 && command -v npx >/dev/null 2>&1 && npx --version >/dev/null 2>&1; then exit 0; fi; managed_target=''; loader=''; system=$(uname -s 2>/dev/null) || system=''; machine=$(uname -m 2>/dev/null) || machine=''; case \"$system:$machine\" in Linux:x86_64) managed_target=linux-x64; loader=/lib64/ld-linux-x86-64.so.2 ;; Linux:aarch64|Linux:arm64) managed_target=linux-arm64; loader=/lib/ld-linux-aarch64.so.1 ;; Darwin:x86_64) managed_target=darwin-x64 ;; Darwin:arm64) managed_target=darwin-arm64 ;; *) echo \"Mjolnir's managed Node.js has no artifact for $system $machine; install Node.js " + minimum + " or newer with npm and npx on the target PATH\" >&2; exit 127 ;; esac; managed=\"${XDG_CACHE_HOME:-$HOME/.cache}/mjolnir/node/node-v" +
		core.NodeVersion +
		"-$managed_target\"; if [ -x \"$managed/bin/node\" ] && " + managedNodeCheck + " && [ -x \"$managed/bin/npm\" ] && \"$managed/bin/npm\" --version >/dev/null 2>&1 && [ -x \"$managed/bin/npx\" ] && \"$managed/bin/npx\" --version >/dev/null 2>&1; then exit 0; fi; if [ -n \"$loader\" ] && [ ! -f \"$loader\" ]; then echo \"Mjolnir's pinned Node.js for this target is a glibc build, but the required program interpreter $loader is missing; install Node.js " + minimum + " or newer with npm and npx in the target environment\" >&2; exit 127; fi; exit 0"
}

// MJContainerEnvironment is Rust's MJ_CONTAINER_ENVIRONMENT.
const MJContainerEnvironment = "## Mjolnir disposable environment\n\nThis session runs in a disposable Mjolnir container. When the session closes, Mjolnir checkpoints everything in project workspace directories under `/workspace`, including committed work, staged and unstaged changes, and untracked files. Mjolnir then removes the container.\n\nOutside the project workspace directories and any external attachments described below, files (including installed packages, `$HOME`, and `/tmp`) are ephemeral and will be lost. Keep durable results in a project workspace directory, a read-write external attachment, or push them to a remote. External attachments follow their listed access modes and are not included in project workspace checkpoints.\n\nNew workspaces start on their own session branch from the default network fetch remote’s default branch. Local unpublished commits and uncommitted files are not copied. Use normal git push to publish the current branch to the configured network push destination. Closing saves a checkpoint; it does not publish commits or update the original local checkout. Resumed sessions restore their saved work.\n"

type profileEntryKind uint8

const (
	profileOnly profileEntryKind = iota
	inheritedDirectory
	personalInstructions
	layeredSkills
)

type profileConfigurationEntry struct {
	path string
	kind profileEntryKind
}

// stagedPath is where a staged home holds the entry; path is where the profile
// home does.
func (e profileConfigurationEntry) stagedPath(harness core.HarnessKind) string {
	if e.kind == personalInstructions || e.kind == layeredSkills {
		return harness.StagedUserPath(e.path)
	}
	return e.path
}

func profileConfigurationEntries(harness core.HarnessKind) []profileConfigurationEntry {
	// Only the files peculiar to a harness are listed per harness. The
	// instruction file and the synced skill directories are the same facts
	// the rest of Hel reads off HarnessKind, so they are appended from there
	// rather than repeated in every arm.
	var entries []profileConfigurationEntry
	switch harness {
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		entries = []profileConfigurationEntry{
			{"auth.json", profileOnly},
			{"settings.json", profileOnly},
			{"trust.json", profileOnly},
			{"rules", inheritedDirectory},
		}
	case core.HarnessKindCodex:
		entries = []profileConfigurationEntry{
			{"auth.json", profileOnly},
			{"config.toml", profileOnly},
			{"instructions.md", profileOnly},
			{"rules", inheritedDirectory},
		}
	case core.HarnessKindClaude:
		entries = []profileConfigurationEntry{
			{".claude.json", profileOnly},
			{".credentials.json", profileOnly},
			{"settings.json", profileOnly},
			{"plugins", inheritedDirectory},
		}
	case core.HarnessKindKimi:
		entries = []profileConfigurationEntry{
			{"credentials", profileOnly},
			{"config.toml", profileOnly},
			{"device_id", profileOnly},
			{"SYSTEM.md", profileOnly},
			{"mcp.json", profileOnly},
			{"agents", inheritedDirectory},
			{"plugins", inheritedDirectory},
		}
	case core.HarnessKindGrok:
		entries = []profileConfigurationEntry{
			{"auth.json", profileOnly},
			{"config.toml", profileOnly},
			{"agent_id", profileOnly},
			{"plugins", inheritedDirectory},
		}
	case core.HarnessKindOpenCode:
		// OpenCode's logins live in its database, not its configuration
		// directory; they are exported below.
		entries = []profileConfigurationEntry{
			{"opencode.json", profileOnly},
			{"opencode.jsonc", profileOnly},
		}
	case core.HarnessKindAntigravity:
		entries = []profileConfigurationEntry{
			{"antigravity-cli/antigravity-oauth-token", profileOnly},
			{"antigravity-cli/settings.json", profileOnly},
			{"config/projects/default-cli-project.json", profileOnly},
		}
	case core.HarnessKindDsh:
		// Stage only the SDK composition patch, never sessions or credentials.
		// Mjolnir owns the separate home-level patch for subagent policy.
		entries = []profileConfigurationEntry{{core.DshSdkProfilePatchPath, profileOnly}}
	case core.HarnessKindMcode:
	case core.HarnessKindVibe:
		entries = []profileConfigurationEntry{{"config.toml", profileOnly}}
	case core.HarnessKindCopilot:
		// `config.json` carries the stored login (and Copilot's own state,
		// such as its first launch); `mcp-config.json` the person's own MCP
		// servers; `agents` their custom agents.
		entries = []profileConfigurationEntry{
			{"config.json", profileOnly},
			{"settings.json", profileOnly},
			{"mcp-config.json", profileOnly},
			{"agents", inheritedDirectory},
		}
	}
	entries = append(entries, profileConfigurationEntry{harness.AgentInstructionsFile(), personalInstructions})
	for _, directory := range harness.SyncedSkillDirs() {
		entries = append(entries, profileConfigurationEntry{directory, layeredSkills})
	}
	return entries
}

// ProfileConfigurationPaths is the staged-home-relative paths that staging
// writes.
func ProfileConfigurationPaths(harness core.HarnessKind) []string {
	entries := profileConfigurationEntries(harness)
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.stagedPath(harness))
	}
	return paths
}

const museModelCatalog = ".data/muse/model-catalog"

// SharedProfilePaths is the profile kinds that may outlive a session in the
// receiver's store. Harness configuration, instructions, credentials and
// new kinds are private unless explicitly declared here or as a staged
// project-memory root.
func SharedProfilePaths(harness core.HarnessKind) []string {
	var paths []string
	for _, entry := range profileConfigurationEntries(harness) {
		if entry.kind == inheritedDirectory || entry.kind == layeredSkills {
			paths = append(paths, entry.stagedPath(harness))
		}
	}
	switch harness {
	case core.HarnessKindCodex:
		paths = append(paths, StagedCatalogFile)
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		paths = append(paths, museModelCatalog)
	default:
	}
	return paths
}

// OmitCodexPathGrants removes from a session's staged Codex config the grants
// that name this machine's paths, and returns the paths of every rule left out.
//
// A profile's path grants describe the machine it belongs to, so only a
// session on this machine itself keeps them: on any other target the same
// path is absent or names something else. The target's own setting is
// writable_paths. A denial only takes access away, so it stays wherever the
// target can express its path (Codex refuses a config it cannot), and is
// otherwise among the paths returned.
func OmitCodexPathGrants(home string, backend *core.TargetsTargetLocator) ([]string, error) {
	if backend.Kind == core.TargetsTargetLocatorLocalBare {
		return nil, nil
	}
	path := filepath.Join(home, "config.toml")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var config map[string]any
	if _, err := core.DecodeTOML(string(data), &config); err != nil {
		return nil, fmt.Errorf("parse staged Codex config: %w", err)
	}
	table := func(parent map[string]any, key string) map[string]any {
		value, _ := parent[key].(map[string]any)
		return value
	}
	hostOS := backend.HostOS()
	keep := func(path string, denial bool) bool {
		return denial && (path == "~" || strings.HasPrefix(path, "~/") || core.IsAbsoluteIncludingUNCForSSH(hostOS, path))
	}
	denies := func(value any) bool { return value == "deny" || value == "none" }
	var removed []string
	omitUnless := func(paths map[string]any, denies func(any) bool) {
		for path, access := range paths {
			if !keep(path, denies(access)) {
				removed = append(removed, path)
				delete(paths, path)
			}
		}
	}
	omitFilesystem := func(filesystem map[string]any) {
		for path, access := range filesystem {
			// A key such as `:workspace_roots` names a place Codex resolves
			// on the machine it runs on; glob_scan_max_depth is a number.
			if _, setting := access.(int64); setting || strings.HasPrefix(path, ":") {
				continue
			}
			denied := denies(access)
			if scopes, scoped := access.(map[string]any); scoped {
				// A path with rules for patterns below it keeps its denials.
				before := len(scopes)
				maps.DeleteFunc(scopes, func(_ string, access any) bool { return !denies(access) })
				if denied = len(scopes) != 0; denied && len(scopes) != before && keep(path, true) {
					removed = append(removed, path)
				}
			}
			if !keep(path, denied) {
				removed = append(removed, path)
				delete(filesystem, path)
			}
		}
	}
	permissions := table(config, "permissions")
	for name := range permissions {
		profile := table(permissions, name)
		omitFilesystem(table(profile, "filesystem"))
		omitUnless(table(profile, "workspace_roots"), func(value any) bool { return value == false })
		omitUnless(table(table(profile, "network"), "unix_sockets"), denies)
	}
	omitUnless(table(table(table(config, "features"), "network_proxy"), "unix_sockets"), denies)
	sandbox := table(config, "sandbox_workspace_write")
	if roots, _ := sandbox["writable_roots"].([]any); len(roots) != 0 {
		for _, root := range roots {
			removed = append(removed, fmt.Sprint(root))
		}
		delete(sandbox, "writable_roots")
	}
	if len(removed) == 0 {
		return nil, nil
	}
	slices.Sort(removed)
	removed = slices.Compact(removed)
	output, err := core.TOMLTableToString(config)
	if err != nil {
		return nil, fmt.Errorf("encode staged Codex config: %w", err)
	}
	if err := core.AtomicWrite(path, []byte(output)); err != nil {
		return nil, fmt.Errorf("write staged Codex config: %w", err)
	}
	return removed, nil
}

// StageProfile stages the selected profile with user instructions and skills.
// Use StageProfileWithCatalog when the harness needs its model catalog.
func StageProfile(profile *core.HarnessProfile, skillSources core.SkillSources, destination string) error {
	harness := profile.Kind
	source := profile.Home
	if err := os.MkdirAll(destination, 0o777); err != nil {
		return rustIOError(err)
	}
	allowlist := profileConfigurationEntries(harness)
	// Copy independent entries concurrently, especially large plugin trees.
	failures := make([]error, len(allowlist))
	var group sync.WaitGroup
	for index, entry := range allowlist {
		if entry.kind == layeredSkills {
			continue
		}
		group.Go(func() {
			name := entry.path
			from := pathJoin(source, name)
			if entry.kind == profileOnly {
				if _, err := os.Stat(from); err != nil {
					return
				}
			} else {
				var info os.FileInfo
				var err error
				from, info, err = harness.InheritedProfileEntry(source, name, skillSources.HarnessHome)
				if err != nil || info == nil {
					failures[index] = err
					return
				}
				if entry.kind == personalInstructions && !info.Mode().IsRegular() && !core.ModeIsLink(info.Mode()) {
					failures[index] = fmt.Errorf("profile instructions %s must be a regular file", from)
					return
				}
			}
			failures[index] = CopyProfileEntry(from, pathJoin(destination, entry.stagedPath(harness)))
		})
	}
	group.Wait()
	for _, err := range failures {
		if err != nil {
			return err
		}
	}
	if harness == core.HarnessKindMcode {
		if err := core.WriteMcodeHome(destination, core.McodeProviderConfig); err != nil {
			return rustIOError(err)
		}
	}
	if err := stageLayeredSkills(harness, skillSources.ForProfile(source), destination); err != nil {
		return err
	}
	if err := StripStagedRefreshToken(harness, destination); err != nil {
		return err
	}
	// `codex app-server` refuses `--profile`, so a Codex profile overlay
	// reaches the session already layered into the staged `config.toml`.
	if profile.CodexProfile != nil {
		config, err := profile.CodexConfig()
		if err != nil {
			return err
		}
		if config != nil {
			if err := os.WriteFile(pathJoin(destination, "config.toml"), []byte(*config), 0o666); err != nil {
				return fmt.Errorf("stage Codex configuration %s: %w", profile.DescribeCodexConfig(), rustIOError(err))
			}
		}
	}
	if harness == core.HarnessKindOpenCode {
		logins, err := accounts.ProfileLogins(profile)
		if err != nil {
			return err
		}
		if logins != nil {
			if err := core.AtomicWrite(pathJoin(destination, harness.CredentialFileName()), logins); err != nil {
				return fmt.Errorf("stage OpenCode logins: %w", err)
			}
		}
	}
	// `muse serve` never fetches its model list: it reads the list the
	// person's own `muse` last saved in its data directory, and without one
	// offers only its built-in model. A staged home starts with empty data,
	// so it gets that saved list.
	if harness.IsMuse() {
		data, ok := harness.NestedDataDir(source)
		if !ok {
			panic("Muse has an XDG home")
		}
		catalog := pathJoin(data, "model-catalog")
		if _, err := os.Stat(catalog); err == nil {
			if err := CopyProfileEntry(catalog, pathJoin(destination, museModelCatalog)); err != nil {
				return err
			}
		}
	}
	return nil
}

// stageLayeredSkills copies the selected skills while retaining file
// permissions and large assets.
func stageLayeredSkills(harness core.HarnessKind, sources core.SkillSources, destination string) error {
	for _, dir := range harness.SyncedSkillDirs() {
		layers, err := sources.Layers(harness, dir)
		if err != nil {
			return err
		}
		for _, layer := range layers {
			if len(layer.Entries) == 0 {
				continue
			}
			entered := map[string]struct{}{}
			resolved, err := core.Canonicalize(layer.Root)
			if err != nil {
				return fmt.Errorf("resolve skills directory %s: %w", layer.Root, rustIOError(err))
			}
			entered[resolved] = struct{}{}
			for _, child := range layer.Entries {
				name := child.Name()
				if err := CopyProfileEntryWithin(pathJoin(layer.Root, name), pathJoin(destination, harness.StagedUserPath(dir), name), entered); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// StripStagedRefreshToken: every staged copy of a login is made here
// (sessions, reviewers, sub-agents and capability probes), so this is where
// a harness copy loses the refresh token that only the daemon may spend
// (#1490).
func StripStagedRefreshToken(harness core.HarnessKind, destination string) error {
	if !harness.CopiesOmitRefreshToken() {
		return nil
	}
	path := pathJoin(destination, harness.CredentialFileName())
	fileKind, login, err := core.ReadRegularFile(path)
	if err != nil {
		return fmt.Errorf("read staged login %s: %w", path, rustIOError(err))
	}
	if fileKind == core.RegularFileAbsent {
		return nil
	}
	if fileKind == core.RegularFileNotRegular {
		return fmt.Errorf("staged login %s is not a regular file", path)
	}
	copied := core.CredentialCopyForHarness(harness, login)
	if !bytes.Equal(copied, login) {
		if err := core.WriteCredentialFile(harness, path, copied); err != nil {
			return fmt.Errorf("remove the refresh token from staged login %s: %w", path, err)
		}
	}
	return nil
}

// StageProfileWithCatalog stages profile into destination for one harness
// run, together with the model catalog of its Codex provider. Every staged
// copy outside this file goes through here, so a session, a reviewer and a
// capability probe all offer the same models: a reviewer staged without the
// catalog offered OpenAI's built-in model names on a DeepSeek profile
// (#1320).
func StageProfileWithCatalog(profileID string, profile *core.HarnessProfile, skillSources core.SkillSources, destination string, fetch CatalogFetch, cache CatalogCache) error {
	if err := StageProfile(profile, skillSources, destination); err != nil {
		return err
	}
	return StageCodexCatalog(profileID, profile, destination, fetch, cache)
}
