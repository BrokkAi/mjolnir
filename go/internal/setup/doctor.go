// Port of mj-setup/src/doctor.rs.

// Actionable host and configuration prerequisite checks.

package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Only the image for the Apple container smoke test when the config has no
// apple-container target. This intentionally stays a small stock image rather
// than setup::DEFAULT_IMAGE: the check just proves the runtime can start a
// container, and pulling a larger session image to do that would be
// a poor trade.
const smokeTestImage = "ubuntu:24.04"

// The official signed package Apple publishes for its container runtime.
const AppleContainerInstallURL = "https://github.com/apple/container#initial-install"

// How long a single prerequisite probe may take before doctor reports it as a
// fixable check instead of waiting for it.
//
// Every probe outside the opt-in smoke tests is a local or short network call,
// so this only ever fires for a wedged runtime socket, a blackholed network,
// or a credential helper waiting on something that will never arrive.
const ProbeTimeout time.Duration = 15 * time.Second

// The executor `mj doctor` and first-run setup run their prerequisite probes
// through: one deadline per probe, so a wedged runtime cannot hang the run.
func ProbeExecutor() core.BoundedProcessExecutor {
	return core.NewBoundedProcessExecutor(ProbeTimeout)
}

// alternate is Rust's `{error:#}`: the error's message followed by each cause,
// joined with ": ".
func alternate(err error) string {
	return strings.Join(core.ErrorChain(err), ": ")
}

// docRustLines is Rust's `str::lines`: split at `\n`, drop one `\r` before
// it, and no empty last line.
func docRustLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for index, line := range lines {
		lines[index] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// Rust: #[serde(rename_all = "lowercase")]
type CheckStatus string

const (
	CheckStatusReady       CheckStatus = "ready"
	CheckStatusWarning     CheckStatus = "warning"
	CheckStatusFixable     CheckStatus = "fixable"
	CheckStatusUnsupported CheckStatus = "unsupported"
)

// Label is the status as a person reads it in the human report; the JSON
// report carries the status itself.
func (c CheckStatus) Label() string {
	switch c {
	case CheckStatusReady:
		return l10n.Tc("check status", "ready")
	case CheckStatusWarning:
		return l10n.Tc("check status", "warning")
	case CheckStatusFixable:
		return l10n.Tc("check status", "fixable")
	case CheckStatusUnsupported:
		return l10n.Tc("check status", "unsupported")
	}
	panic("unknown check status " + string(c))
}

// Rust derives: Debug, Clone, PartialEq, Eq, Serialize
type DoctorCheck struct {
	ID          string      `json:"id"`
	Title       string      `json:"title"`
	Status      CheckStatus `json:"status"`
	Detail      string      `json:"detail"`
	Remediation *string     `json:"remediation"`
}

// doctorCheckID names a check about configured objects: kind, a fixed dotted
// name for the kind of check, then each subject after ':'. core.ValidateID
// keeps ':' out of every configuration ID, and each kind takes a fixed number
// of subjects, with any subject that is not a configuration ID (a host key,
// an image platform, an architecture) last, so distinct (kind, subjects)
// never give the same ID (#2818).
func doctorCheckID(kind string, subjects ...string) string {
	return kind + ":" + strings.Join(subjects, ":")
}

// Rust: `DoctorCheck::ready`.
func doctorCheckReady(id string, title string, detail string) DoctorCheck {
	return DoctorCheck{ID: id, Title: title, Status: CheckStatusReady, Detail: detail}
}

// Rust: `DoctorCheck::warning`.
func doctorCheckWarning(id string, title string, detail string, remediation string) DoctorCheck {
	return DoctorCheck{ID: id, Title: title, Status: CheckStatusWarning, Detail: detail, Remediation: &remediation}
}

func (d *DoctorCheck) withPreflightWarnings(warnings []targets.ContainerPreflightWarning) DoctorCheck {
	check := *d
	if len(warnings) > 0 {
		if check.Status == CheckStatusReady {
			check.Status = CheckStatusWarning
		}
		check.Detail += " " + preflightWarningDetails(warnings)
		remediation := ""
		if check.Remediation != nil {
			remediation = *check.Remediation
		}
		if remediation != "" {
			remediation += " "
		}
		remediation += preflightWarningRemediations(warnings)
		check.Remediation = &remediation
	}
	return check
}

// Rust: `DoctorCheck::fixable`.
func DoctorCheckFixable(id string, title string, detail string, remediation string) DoctorCheck {
	return DoctorCheck{ID: id, Title: title, Status: CheckStatusFixable, Detail: detail, Remediation: &remediation}
}

// Rust: `DoctorCheck::unsupported`.
func doctorCheckUnsupported(id string, title string, detail string) DoctorCheck {
	return DoctorCheck{ID: id, Title: title, Status: CheckStatusUnsupported, Detail: detail}
}

type DoctorOptions struct {
	Smoke bool
}

type InstructionsPlatform int

const (
	InstructionsPlatformLinux InstructionsPlatform = iota
	InstructionsPlatformMacos
)

func RunWith(executor core.CommandExecutor, applePlatform targets.ApplePlatform, options DoctorOptions) []DoctorCheck {
	return RunWithConfigPath(core.ConfigPath(), executor, applePlatform, options)
}

// The same checks as [`run_with`], against an explicit configuration file.
//
// First-run setup uses this to report on the configuration it just wrote, so a
// first run ends with exactly the summary and remediations `mj doctor`
// would print.
func RunWithConfigPath(configPath string, executor core.CommandExecutor, applePlatform targets.ApplePlatform, options DoctorOptions) []DoctorCheck {
	config, results := configurationChecks(configPath)
	runtimes := enabledRuntimes(config)
	// The access checks report whether each SSH connection reaches its host.
	// Every other check that would probe through a connection asks the same
	// owner first, wherever it runs, and probes nothing through one that
	// does not.
	reachability := newSSHReachability(executor)
	results = append(results, gitChecks(runtimes, reachability, executor)...)
	results = append(results, harnessDiscoveryCheck(config, executor))
	if check, ok := sessionEnvironmentCheck(); ok {
		results = append(results, check)
	}
	if check, ok := retiredHarnessSessionsCheck(); ok {
		results = append(results, check)
	}
	results = append(results, secretStagingChecks(executor)...)
	// The engines are checked before the profiles, which are judged by the
	// runtimes that can be used, and reported after them.
	podman := podmanChecks(runtimes, executor, options.Smoke, &applePlatform)
	docker := dockerChecks(runtimes, executor, options.Smoke)
	appleContainer := doctorAppleContainerCheck(config, runtimes, &applePlatform, executor, options.Smoke)
	offered, stored := configStatus{Err: config.Err}, configStatus{Err: config.Err}
	if config.Err == nil {
		targetsStored := targets.StoredTargets(runtimes.Value)
		stored.Value = &targetsStored
		engines := make([]*DoctorCheck, 0, len(podman)+len(docker)+1)
		for index := range podman {
			engines = append(engines, &podman[index])
		}
		for index := range docker {
			engines = append(engines, &docker[index])
		}
		engines = append(engines, &appleContainer)
		targetsOffered := offeredTargets(runtimes.Value, engines)
		offered.Value = &targetsOffered
	}
	results = append(results, harnessChecks(runtimes, offered.Value, executor)...)
	results = append(results, internalInferenceCheck(config)...)
	results = append(results, subagentPolicyChecks(config)...)
	results = append(results, secretChecks(config, runtimes, configPath)...)
	results = append(results, podman...)
	results = append(results, docker...)
	results = append(results, localBareGithubChecks(runtimes, executor)...)
	results = append(results, sshdChecks(runtimes, reachability, executor)...)
	results = append(results, sshBareChecks(runtimes, reachability, executor)...)
	results = append(results, sshPodmanChecks(runtimes, reachability, executor, options.Smoke)...)
	results = append(results, sshDockerChecks(runtimes, reachability, executor, options.Smoke)...)
	results = append(results, sshAppleContainerChecks(runtimes, reachability, executor, options.Smoke)...)
	results = append(results, sshNitroChecks(runtimes, reachability, executor, options.Smoke)...)
	results = append(results, remoteBuildCacheChecks(runtimes, reachability, executor)...)
	results = append(results, machineRuntimeChecks(config, executor)...)
	results = append(results, storageChecks(stored, reachability, executor)...)
	results = append(results, buildCacheChecks(offered, reachability, executor)...)
	results = append(results, toolCacheVolumeChecks(offered, executor)...)
	if check, ok := buildCacheReleaseCheck(buildcache.RecentReleaseFailures()); ok {
		results = append(results, check)
	}
	results = append(results, workerBinaryChecks(offered)...)
	results = append(results, sshBareWorkerChecks(runtimes, reachability, executor)...)
	results = append(results, daemonBuildCheck())
	results = append(results, workerFreshnessChecks(offered)...)
	results = append(results, reviewResidueChecks(config)...)
	// Reported last, where it has always been.
	results = append(results, appleContainer)
	return results
}

// enabledRuntimes is the configuration doctor judges readiness by: the
// runtimes available for new work (core.Config.EnabledTargets). Checks that
// must still see a switched-off runtime read the loaded configuration.
func enabledRuntimes(config configStatus) configStatus {
	raw, ok := readableConfig(config)
	if !ok {
		return config
	}
	cfg := *raw
	cfg.Targets = maps.Collect(raw.EnabledTargets())
	cfg.DefaultTargets = maps.Clone(raw.DefaultTargets)
	maps.DeleteFunc(cfg.DefaultTargets, func(id string, _ struct{}) bool { _, ok := cfg.Targets[id]; return !ok })
	// Every configured id the copy omits, switched off or refused at launch
	// (a legacy EC2 target), stays occupied and off: otherwise a later
	// WithLocalTargets would supply a standard runtime under that name.
	cfg.DisabledTargets = maps.Clone(raw.DisabledTargets)
	if cfg.DisabledTargets == nil {
		cfg.DisabledTargets = map[string]struct{}{}
	}
	for id := range raw.Targets {
		if _, kept := cfg.Targets[id]; !kept {
			cfg.DisabledTargets[id] = struct{}{}
		}
	}
	return configStatus{Value: &cfg}
}

// The local Apple container check. When every local Apple container runtime
// is switched off, `container` is not asked about; with none configured, the
// platform is still observed as before.
func doctorAppleContainerCheck(config, runtimes configStatus, platform *targets.ApplePlatform, executor core.CommandExecutor, smoke bool) DoctorCheck {
	if raw, ok := readableConfig(config); ok {
		configured, enabled := false, false
		local := raw.WithLocalTargets()
		for id, target := range local.Targets {
			if _, apple := target.(core.TargetTemplateAppleContainer); apple {
				_, on := local.EnabledTarget(id)
				configured, enabled = true, enabled || on
			}
		}
		if configured && !enabled {
			return doctorCheckUnsupported("runtime.apple-container", l10n.T("Apple container runtime"), l10n.T("All local Apple container runtimes are switched off."))
		}
	}
	return AppleContainerCheck(platform, executor, smoke, appleContainerImage(runtimes))
}

func gitChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor) []DoctorCheck {
	command := core.NewCommandSpec("git", []string{"--version"}).WithPurpose("check local Git version")
	results := []DoctorCheck{gitVersionCheck("git.local", l10n.T("this machine"), command, executor)}
	if config.Err == nil {
		for _, id := range slices.Sorted(maps.Keys(config.Value.Targets)) {
			bare, ok := config.Value.Targets[id].(core.TargetTemplateSshBare)
			if !ok {
				continue
			}
			ssh := core.SshTargetFromSshConnection(&bare.SSH)
			checkID := doctorCheckID("git.ssh-bare", id)
			if reachability.targetUnreachable(bare) {
				results = append(results, sshAccessFailedCheck(checkID, gitCheckTitle(ssh.Destination), sshAccessCheckID(id, bare)))
				continue
			}
			var command core.CommandSpec
			if ssh.Os.IsWindows() {
				// A probe already refuses an unknown host key.
				command = core.SSHWindowsDirectProbeCommand(&ssh, []string{"git", "--version"}, "check remote Git version")
			} else {
				command = strictSSHValidationCommand(&ssh, []string{"git", "--version"}, "check remote Git version")
			}
			results = append(results, gitVersionCheck(checkID, ssh.Destination, command, executor))
		}
	}
	return results
}

// [`ssh_validation_command`] that, like the connectivity probe, never accepts
// a new host key, even when the target normally uses accept-new.
func strictSSHValidationCommand(ssh *core.SshTarget, remoteArgs []string, purpose string) core.CommandSpec {
	command := core.SSHValidationCommand(ssh, remoteArgs, purpose)
	command.Args = append([]string{"-o", "StrictHostKeyChecking=yes"}, command.Args...)
	return command
}

func gitCheckTitle(location string) string { return l10n.F("Git on %s", location) }

func gitVersionCheck(id string, location string, command core.CommandSpec, executor core.CommandExecutor) DoctorCheck {
	title := gitCheckTitle(location)
	minimum := fmt.Sprintf("%d.%d.%d", core.MinimumGitVersion[0], core.MinimumGitVersion[1], core.MinimumGitVersion[2])
	remediation := l10n.F("Install or upgrade to Git %s or newer on %s, ensure it is the `git` found on PATH, then rerun `%s`.", minimum, location, core.MjCommand("doctor"))
	var detail string
	output, err := executor.Execute(&command)
	switch {
	case err == nil && output.Status == 0:
		version := strings.TrimSpace(core.LossyUTF8(output.Stdout))
		found, parsed := core.ParseGitVersion(version)
		switch {
		case parsed && slices.Compare(found[:], core.MinimumGitVersion[:]) >= 0:
			return doctorCheckReady(id, title, l10n.F("%s meets the minimum required version %s.", version, minimum))
		case parsed:
			detail = l10n.F("%s is older than %s, the oldest Git version Mjolnir supports. Before-push review cannot review merged work with it.", version, minimum)
		default:
			detail = l10n.F("Could not determine the Git version from %s; Git %s or newer is required.", core.RustDebugString(version), minimum)
		}
	case err == nil:
		detail = l10n.F("`git --version` failed (exit %d): %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	default:
		detail = l10n.F("Could not run `git --version`: %s", alternate(err))
	}
	return DoctorCheckFixable(id, title, detail, remediation)
}

func buildCacheChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor) []DoctorCheck {
	if config.Err != nil {
		return []DoctorCheck{}
	}
	results := []DoctorCheck{}
	for _, host := range buildcache.DoctorHostMbxChecks(config.Value, executor, reachability.targetUnreachable) {
		id := doctorCheckID("build-cache.host", host.Host)
		if host.Unresolved {
			id = doctorCheckID("build-cache.target", host.Host)
		}
		title := l10n.F("Build cache on %s", host.Host)
		hostTargets := strings.Join(host.Targets, ", ")
		switch status := host.Status.(type) {
		case buildcache.DoctorHostMbxStatusUnsupported:
			results = append(results, doctorCheckUnsupported(id, title, status.Value))
		case buildcache.DoctorHostMbxStatusAbsent:
			results = append(results, doctorCheckWarning(id, title,
				l10n.F("No native mbx is installed; targets %s run without the shared build cache.", hostTargets),
				l10n.F("Install mbx on %s from Settings › Setup › Machines to enable the shared build cache.", host.Host)))
		case buildcache.DoctorHostMbxStatusCompatible:
			results = append(results, doctorCheckReady(id, title,
				l10n.F("Host mbx %s is compatible with the shared build cache for targets %s.", status.Value, hostTargets)))
		case buildcache.DoctorHostMbxStatusUnknown:
			results = append(results, doctorCheckWarning(id, title,
				l10n.F("Could not check host mbx for targets %s: %s", hostTargets, status.Value),
				l10n.F("Check access to %s and install or upgrade mbx from Settings › Setup › Machines, then rerun `%s`.", host.Host, core.MjCommand("doctor"))))
		case buildcache.DoctorHostMbxStatusUnreachable:
			accessChecks := make([]string, 0, len(host.Targets))
			for _, target := range host.Targets {
				accessChecks = append(accessChecks, "`"+sshAccessCheckID(target, config.Value.Targets[target])+"`")
			}
			results = append(results, doctorCheckUnsupported(id, title,
				l10n.F("Not checked because the SSH access check failed for every target on this host: %s.", strings.Join(accessChecks, ", "))))
		default:
			panic(fmt.Sprintf("unknown host mbx status %T", host.Status))
		}
	}
	return results
}

// toolCacheVolumeChecks warns when this machine's native tool caches default
// to a filesystem other than the one mbx keeps its cache on, or when the two
// could not be compared, and says nothing otherwise.
func toolCacheVolumeChecks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	if config.Err != nil {
		return []DoctorCheck{}
	}
	volumes, err := buildcache.LocalToolCacheVolumes(config.Value, executor)
	if err != nil {
		return []DoctorCheck{doctorCheckWarning(
			doctorCheckID("build-cache.tools-volume", core.LocalMachineID),
			l10n.T("Native tool caches on this machine"),
			l10n.F("Could not compare native tool cache and mbx cache volumes: %s", alternate(err)),
			l10n.F("Check access to your home and mbx cache directories or set `[machines.local.build_cache].tools_directory`, then rerun `%s`.", core.MjCommand("doctor")),
		)}
	}
	if volumes == nil {
		return []DoctorCheck{}
	}
	return []DoctorCheck{toolCacheVolumeCheck(*volumes)}
}

func toolCacheVolumeCheck(volumes buildcache.ToolCacheVolumes) DoctorCheck {
	clean := "GOCACHE=" + core.PosixQuote(core.JoinForSSH(core.SshHostOsPosix, volumes.ToolsDirectory, "go")) + " go clean -cache"
	return doctorCheckWarning(
		doctorCheckID("build-cache.tools-volume", core.LocalMachineID),
		l10n.T("Native tool caches on this machine"),
		l10n.F("Go and other native tool caches default to %s (%s free), on a different filesystem from the mbx cache in %s (%s free). mbx's budget does not cover them.",
			volumes.ToolsDirectory, core.FormatResourceBytes(volumes.ToolsFree), volumes.MbxDirectory, core.FormatResourceBytes(volumes.MbxFree)),
		l10n.F("Set `[machines.local.build_cache].tools_directory` to a directory on the filesystem of %s. To free the space the Go cache uses now, run `%s` (or `go clean -cache` inside a session with Go).",
			volumes.MbxDirectory, clean),
	)
}

func remoteBuildCacheChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor) []DoctorCheck {
	if config.Err != nil {
		return []DoctorCheck{}
	}
	results := []DoctorCheck{}
	for _, id := range slices.Sorted(maps.Keys(config.Value.Targets)) {
		target := config.Value.Targets[id]
		container := target.Container()
		if container == nil || container.BuildCache == nil || container.BuildCache.Remote == nil {
			continue
		}
		cache := container.BuildCache
		remote := *cache.Remote
		checkID := doctorCheckID("build-cache.remote", id)
		title := l10n.F("Remote build cache for target %s", id)
		nitro, ok := target.(core.TargetTemplateSshNitro)
		if !ok {
			results = append(results, doctorCheckUnsupported(checkID, title,
				l10n.T("Remote build cache is used only on Nitro targets. This target uses its existing build cache settings.")))
			continue
		}
		// Bundles can use any target. Pick the first configured bundle
		// with a namespace, using its default just as provisioning does.
		namespace := ""
		found := false
		for _, bundleID := range slices.Sorted(maps.Keys(config.Value.Bundles)) {
			namespaces, err := config.Value.Bundles[bundleID].MbxNamespaces()
			if err == nil && len(namespaces) > 0 {
				namespace, found = namespaces[0], true
				break
			}
		}
		if !found {
			results = append(results, doctorCheckUnsupported(checkID, title, l10n.T("no repository namespace to check")))
			continue
		}
		if reachability.targetUnreachable(nitro) {
			results = append(results, sshAccessFailedCheck(checkID, title, sshAccessCheckID(id, nitro)))
			continue
		}
		ssh := core.SshTargetFromSshConnection(&nitro.SSH)
		ready, detail, err := nitroRemoteCacheProbe(&ssh, remote, cache.RemoteRegion, namespace, executor)
		switch {
		case err != nil:
			results = append(results, doctorCheckWarning(checkID, title,
				l10n.F("Could not check %s on %s: %s", remote, ssh.Destination, alternate(err)),
				l10n.T("Verify SSH access and use Test in the Targets pane to update the Nitro engine.")))
		case ready:
			results = append(results, doctorCheckReady(checkID, title, detail))
		default:
			results = append(results, doctorCheckWarning(checkID, title, detail,
				l10n.F("Verify the Nitro host's instance profile and its S3 read permissions, then rerun `%s`.", core.MjCommand("doctor"))))
		}
	}
	return results
}

func nitroRemoteCacheProbe(ssh *core.SshTarget, remote string, region *string, namespace string, executor core.CommandExecutor) (bool, string, error) {
	bucket, prefix, err := core.MbxS3Location(remote)
	if err != nil {
		return false, "", err
	}
	args := []string{"mbx-check", "--bucket=" + bucket, "--namespace=" + namespace}
	if prefix != "" {
		args = append(args, "--prefix="+prefix)
	}
	if region != nil {
		args = append(args, "--region="+*region)
	}
	command := core.SSHEngineCommand(core.SshTrafficClassControl, ssh, core.MicrovmEngine, args).
		WithPurpose("check Nitro remote build cache readability")
	output, err := executor.Execute(&command)
	if err != nil {
		return false, "", err
	}
	// What mbx-check prints is the remote tool's own wording, so it is
	// matched as written; the verdicts it can give are shown in the
	// reader's language.
	detail := strings.TrimSpace(core.LossyUTF8(output.Stdout))
	switch {
	case output.Status == 0 && detail == "remote cache readable":
		return true, l10n.T("remote cache readable"), nil
	case output.Status != 0 && detail == "no instance role attached":
		return false, l10n.T("no instance role attached"), nil
	case output.Status != 0 && strings.HasPrefix(detail, "role cannot read "):
		return false, detail, nil
	}
	stderr := core.LossyUTF8(output.Stderr)
	return false, "", l10n.Errorf("Nitro mbx-check exited with status %d: %s %s", output.Status, detail, strings.TrimSpace(stderr))
}

// Report removed workspaces whose mbx build output Mjolnir could not release.
// Nothing is reported when every recent release succeeded.
func buildCacheReleaseCheck(failures []buildcache.ReleaseFailure) (DoctorCheck, bool) {
	if len(failures) == 0 {
		return DoctorCheck{}, false
	}
	latest := failures[len(failures)-1]
	days := buildcache.FailureReportSecs / (24 * 60 * 60)
	count := len(failures)
	return doctorCheckWarning(
		"build-cache.release",
		l10n.T("Build output of removed sessions"),
		l10n.Count(count,
			"%d build cache release failed or could not be confirmed in the last %d days. Latest status, on %s: %s",
			"%d build cache releases failed or could not be confirmed in the last %d days. Latest status, on %s: %s",
			count, days, latest.Host, latest.Error),
		l10n.F("On %s, run: %s. mbx also removes this output once it reaches its target.max_age.",
			latest.Host, latest.Remediation),
	), true
}

func retiredHarnessSessionsCheck() (DoctorCheck, bool) {
	title := l10n.T(retiredHarnessSessionsCheckTitle)
	sessions, err := loadRetiredHarnessSessions()
	if err != nil {
		return doctorCheckWarning(
			retiredHarnessSessionsCheckID,
			title,
			l10n.F("Could not check the session store: %s", alternate(err)),
			l10n.F("Check access to the local session store, then rerun `%s`.", core.MjCommand("doctor")),
		), true
	}
	if len(sessions) == 0 {
		return DoctorCheck{}, false
	}
	detail := make([]string, 0, len(sessions))
	destroy := make([]string, 0, len(sessions))
	for _, session := range sessions {
		target, ownership := session.TargetTemplateID, l10n.T("no outstanding owned environment")
		if environment := session.OwnedEnvironment; environment != nil {
			switch environment.Phase {
			case store.EnvironmentPhaseActive:
				target, ownership = environment.Placement.TargetTemplateID, l10n.T("owns an active environment")
			case store.EnvironmentPhaseRetiring:
				target, ownership = environment.Placement.TargetTemplateID, l10n.T("owns a retiring environment")
			default:
			}
		}
		detail = append(detail, l10n.F("%s (%s, target %s, %s)", session.SessionID, session.HarnessKind, target, ownership))
		destroy = append(destroy, "`"+core.MjCommand("destroy --session "+session.SessionID)+"`")
	}
	return doctorCheckWarning(
		retiredHarnessSessionsCheckID,
		title,
		l10n.Count(len(sessions),
			"Found %d retired-harness session. %s", "Found %d retired-harness sessions. %s",
			len(sessions), strings.Join(detail, ", ")),
		l10n.F("Use %s to remove the selected session and its owned environment. To look for orphan workers, run `%s`.", strings.Join(destroy, ", "), core.MjCommand("recover scan")),
	), true
}

// loadRetiredHarnessSessions is the sessions of retired harnesses, or none
// when the session store does not exist yet. Rust: `try_exists`, then the
// load, whose failure becomes an `io::Error`.
func loadRetiredHarnessSessions() ([]store.RetiredHarnessSession, error) {
	if _, err := os.Stat(store.DatabasePath()); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return store.LoadRetiredHarnessSessions()
}

// Nested in `retired_harness_sessions_check` in Rust.
const retiredHarnessSessionsCheckID = "store.retired_harnesses"

// Nested in `retired_harness_sessions_check` in Rust.
const retiredHarnessSessionsCheckTitle l10n.Text = "Retired-harness sessions"

func secretStagingChecks(executor core.CommandExecutor) []DoctorCheck {
	staging, err := core.InspectSecretStaging()
	unused, _, processErr := workerlaunch.CheckStagingChildren(executor, staging.Dead)
	err = errors.Join(err, processErr)
	var checks []DoctorCheck
	for _, path := range append(unused, staging.Failed...) {
		checks = append(checks, doctorCheckWarning(
			doctorCheckID("staging.unused", path),
			l10n.T("Leftover private data"),
			path,
			l10n.T("This path may contain sensitive data. Remove it only after confirming that no process still uses it."),
		))
	}
	for _, path := range staging.Legacy {
		checks = append(checks, doctorCheckWarning(
			doctorCheckID("staging.legacy", path),
			l10n.T("Private files may still be in use"),
			path,
			l10n.F("An older daemon created this directory without recording its process ID. Run `%s` to restart the daemon and clean up unused directories.", core.MjCommand("daemon restart")),
		))
	}
	if err != nil {
		checks = append(checks, DoctorCheck{
			ID:     "staging.scan",
			Title:  l10n.T("Could not check temporary private data"),
			Status: CheckStatusWarning,
			Detail: err.Error(),
		})
	}
	return checks
}

// Report the environment a session worker on this machine starts from.
//
// Show the shell, how long its startup took, and the Node tools a session will
// find. A missing Node runtime is not fatal: the worker installs its pinned
// Node distribution with curl before a Node-based harness starts. Doctor only
// warns when neither a complete system runtime nor the downloader is present.
// Rust: #[cfg(unix)]
func sessionEnvironmentCheck() (DoctorCheck, bool) {
	// Rust also defines `session_environment_check` under #[cfg(not(unix))] as
	// `None`.
	if runtime.GOOS == "windows" {
		return DoctorCheck{}, false
	}
	started := time.Now()
	shell, err := harnessinstall.AccountShell()
	var environment map[string]string
	if err == nil {
		environment, err = harnessinstall.Discover(context.Background())
	}
	elapsed := time.Since(started)
	if err != nil {
		return DoctorCheckFixable(
			"session.environment",
			l10n.T("Session environment"),
			l10n.F("Sessions cannot start until the account's shell environment can be read: %s", core.ErrorChain(err)[0]),
			l10n.F("A startup file may be waiting for input, exiting early, or taking longer than the "+
				"probe allows. Fix that file, then rerun `%s`; an explicit "+
				"[profiles.<id>.environment] PATH cannot be used until the probe succeeds.", core.MjCommand("doctor")),
		), true
	}
	return sessionEnvironmentCheckFrom(shell, environment, elapsed), true
}

// Rust also defines `session_environment_check` under #[cfg(not(unix))]; one Go declaration covers both.

// Rust: #[cfg(unix)]
func sessionEnvironmentCheckFrom(shell string, environment map[string]string, elapsed time.Duration) DoctorCheck {
	path := environment["PATH"]
	// Rust's `split_paths` on Unix is `split(':')`, which yields one empty
	// entry for an empty PATH.
	entries := len(strings.Split(path, string(os.PathListSeparator)))
	title := l10n.T("Session environment")
	shellName := l10n.T("the account shell")
	if name, ok := docFileName(shell); ok && utf8.ValidString(name) {
		shellName = name
	}
	node, nodeFound := resolveOnPath(path, "node")
	npm, npmFound := resolveOnPath(path, "npm")
	npx, npxFound := resolveOnPath(path, "npx")
	_, curlFound := resolveOnPath(path, "curl")
	missing := []string{}
	for _, tool := range []struct {
		name  string
		found bool
	}{{"node", nodeFound}, {"npm", npmFound}, {"npx", npxFound}} {
		if !tool.found {
			missing = append(missing, tool.name)
		}
	}
	milliseconds := elapsed.Milliseconds()
	if len(missing) == 0 {
		return doctorCheckReady(
			"session.environment",
			title,
			l10n.F("Sessions start %s as an interactive login shell (%d ms) and "+
				"find node at %s, npm at %s, and npx at %s; their PATH has %d entries.",
				shellName, milliseconds, node, npm, npx, entries),
		)
	}
	if curlFound {
		return doctorCheckReady(
			"session.environment",
			title,
			l10n.F("Sessions start %s as an interactive login shell (%d ms); "+
				"their PATH (%d entries) has no %s. Mjolnir will install its pinned "+
				"Node.js, npm, and npx with curl before a Node-based harness starts.",
				shellName, milliseconds, entries, joinAnd(missing)),
		)
	}
	return doctorCheckWarning(
		"session.environment",
		title,
		l10n.F("Sessions start %s as an interactive login shell (%d ms), but "+
			"their PATH (%d entries) has no %s, and it has no curl for Mjolnir to install "+
			"its pinned Node.js.",
			shellName, milliseconds, entries, joinAnd(missing)),
		l10n.T("Install curl or Node.js 22 or newer with npm and npx where your shell startup files set "+
			"PATH (~/.zprofile or ~/.zshrc for zsh; ~/.bash_profile or ~/.bashrc for bash; "+
			"~/.tcshrc or ~/.cshrc and ~/.login for tcsh/csh), or set an explicit "+
			"[profiles.<id>.environment] PATH, then restart the worker or resume the session."),
	)
}

// docFileName is Rust's `Path::file_name`: the last component, or false for
// a path that ends in a root, `..`, or nothing.
func docFileName(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	cleaned := filepath.Clean(path)
	base := filepath.Base(cleaned)
	if cleaned == "." || base == ".." || base == string(filepath.Separator) {
		return "", false
	}
	return base, true
}

// Rust: #[cfg(unix)]
func resolveOnPath(path string, name string) (string, bool) {
	for _, directory := range strings.Split(path, string(os.PathListSeparator)) {
		candidate := filepath.Join(directory, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, true
		}
	}
	return "", false
}

// joinAnd lists items as a sentence does: `a`, `a and b`, `a, b and c`.
func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return l10n.F("%s and %s", strings.Join(items[:len(items)-1], ", "), items[len(items)-1])
}

// joinClauses lists clauses separated by semicolons, which some languages
// space differently from English.
func joinClauses(clauses []string) string {
	text := ""
	for index, clause := range clauses {
		if index == 0 {
			text = clause
			continue
		}
		text = l10n.F("%s; %s", text, clause)
	}
	return text
}

func harnessDiscoveryCheck(config configStatus, executor core.CommandExecutor) DoctorCheck {
	var home *string
	if value, ok := core.UserHome(); ok {
		home = &value
	}
	overrides := []HarnessHomeOverride{}
	for _, kind := range core.HarnessKindAll {
		if !kind.DiscoveredBySetup() {
			continue
		}
		if value, ok := kind.HostHomeEnvironment(); ok {
			overrides = append(overrides, HarnessHomeOverride{Kind: kind, Path: kind.HomeFromEnvironment(value)})
		}
	}
	discovered := DiscoverHarnessHomesWithExecutor(home, overrides, executor)
	var loaded *core.Config
	if config.Err == nil {
		loaded = config.Value
	}
	return harnessDiscoveryCheckFrom(discovered, loaded != nil && len(loaded.Profiles) > 0, settingsKey(loaded))
}

func harnessDiscoveryCheckFrom(discovered []DiscoveredHome, hasConfiguredProfiles bool, settingsKey string) DoctorCheck {
	title := l10n.T("Harness home discovery")
	if len(discovered) == 0 {
		if hasConfiguredProfiles {
			return doctorCheckReady(
				"harness.discovery",
				title,
				l10n.T("No default or environment-overridden harness homes were found; configured profile homes are checked below."),
			)
		}
		return DoctorCheckFixable(
			"harness.discovery",
			title,
			l10n.F("No %s home was found in the default or environment-overridden locations.", core.HarnessKindEveryDisplayNameOrIn(l10n.Current())),
			l10n.F("Add a profile in Settings → Agent Profiles and choose Sign in, or install and sign in to a supported harness and choose Detect profiles. Open Mjolnir, press %s for Settings.", settingsKey),
		)
	}
	homes := make([]string, 0, len(discovered))
	for _, home := range discovered {
		kind, path := home.Kind.DisplayName(), home.Path
		switch {
		case home.CodexProfile != nil && home.Authenticated:
			homes = append(homes, l10n.F("%s at %s with Codex profile %s (authenticated)", kind, path, *home.CodexProfile))
		case home.CodexProfile != nil:
			homes = append(homes, l10n.F("%s at %s with Codex profile %s (not authenticated)", kind, path, *home.CodexProfile))
		case home.Authenticated:
			homes = append(homes, l10n.F("%s at %s (authenticated)", kind, path))
		default:
			homes = append(homes, l10n.F("%s at %s (not authenticated)", kind, path))
		}
	}
	return doctorCheckReady(
		"harness.discovery",
		title,
		l10n.F("Discovered %s. Configured profile authentication is checked below.", joinClauses(homes)),
	)
}

// The key that opens Settings, as the help overlay labels it (`ctrl+b s`
// by default). Without a readable configuration the default bindings apply.
func settingsKey(config *core.Config) string {
	keybinds := core.DefaultKeybinds()
	if config != nil {
		keybinds = config.Keybinds()
	}
	if labels := keybinds.Labels(core.KeyActionOpenSettings); len(labels) > 0 {
		return labels[0]
	}
	return l10n.T("the Settings command in the command palette")
}

func AllReady(checks []DoctorCheck) bool {
	for _, check := range checks {
		if check.Status == CheckStatusFixable {
			return false
		}
	}
	return true
}

func RenderHuman(checks []DoctorCheck, output io.Writer) error {
	for _, check := range checks {
		if _, err := fmt.Fprintln(output, core.VisibleReport(l10n.F("%s %s: %s", check.Status.Label(), check.Title, check.Detail))); err != nil {
			return err
		}
		if check.Remediation != nil {
			if _, err := fmt.Fprintln(output, core.VisibleReport(l10n.F("  remediation: %s", *check.Remediation))); err != nil {
				return err
			}
		}
	}
	return nil
}

func doctorSmokeCommand() string {
	return core.MjCommand("doctor --json --smoke")
}

func SetupInstructions(platform InstructionsPlatform) string {
	mj := core.MjCommand("")
	doctor := core.MjCommand("doctor")
	doctorJSON := core.MjCommand("doctor --json")
	smoke := doctorSmokeCommand()
	githubRewrites := strings.Join(rewriteCommands(), "\n")
	// Rust's `\` at the end of a line in these string literals also drops the
	// next line's indentation, so the numbered steps' continuation lines start
	// at the left edge.
	switch platform {
	case InstructionsPlatformLinux:
		// The embedded guides use inline code and shell blocks for commands.
		commands := strings.NewReplacer("`mj ", "`"+mj+" ", "\nmj ", "\n"+mj+" ")
		return "# Mjolnir setup instructions for Linux\n" +
			"\n" +
			"This page is self-contained. Follow this exact loop as the user who will run `mj`:\n" +
			"\n" +
			"1. Run `" + doctorJSON + "`.\n" +
			"2. Follow every `fixable` remediation from its JSON output.\n" +
			"3. Run `" + doctorJSON + "` again. Repeat until no check is `fixable`.\n" +
			"4. Finish with `" + smoke + "` to verify every configured container\n" +
			"image end to end, and resolve anything it reports as `fixable`.\n" +
			"\n" +
			"For a coding-agent handoff, provide this entire instructions page together with\n" +
			"the latest `" + doctorJSON + "` output.\n" +
			"\n" +
			"## Local bare runtime\n" +
			"\n" +
			"A local bare runtime runs the agent directly on this machine. It needs the\n" +
			"native `mj-worker` installed beside `mj`; the release installer and the npm\n" +
			"package include it. The worker installs the pinned harness version itself.\n" +
			"Node-based harnesses reuse Node.js 22 or newer with npm and npx when present;\n" +
			"otherwise Mjolnir installs its own pinned Node.js and needs curl. Kimi and Grok\n" +
			"need curl and Bash. Mjolnir does not install those shell prerequisites.\n" +
			"\n" +
			"## GitHub access on bare targets\n" +
			"\n" +
			"A bare target (local or SSH) runs Git as that host's own account, so the host\n" +
			"needs its own way to reach GitHub without a person present. Either add a GitHub\n" +
			"SSH key to the host and trust GitHub's host key (check `ssh -T git@github.com`\n" +
			"there), or use HTTPS: run `gh auth login` and `gh auth setup-git` on the host,\n" +
			"then send SSH GitHub URLs over HTTPS:\n" +
			"\n" +
			"```console\n" +
			githubRewrites +
			"\n" +
			"```\n" +
			"\n" +
			"`" + doctor + "` reports `github.*` checks per bare target. A target that never uses\n" +
			"GitHub can ignore them.\n" +
			"\n" +
			"## Linux container-runtime postconditions\n" +
			"\n" +
			commands.Replace(targets.PodmanDocumentation+"\n\n"+targets.DockerDocumentation)
	case InstructionsPlatformMacos:
		return "# Mjolnir setup instructions for macOS\n" +
			"\n" +
			"Run these commands as the user who will run `mj`:\n" +
			"\n" +
			"1. Install and sign in to a supported coding agent, then run `" + mj + "`; or\n" +
			"add a profile in Settings → Agent Profiles and choose Sign in.\n" +
			"The first launch discovers agent homes and local runtimes, writes\n" +
			"`config.toml`, and shows prerequisite errors.\n" +
			"2. Run `" + doctorJSON + "` and follow every `fixable` remediation. Repeat until\n" +
			"no check is `fixable`. Review warnings for any target you intend to use;\n" +
			"`unsupported` runtimes are unavailable, not ready.\n" +
			"3. If you intend to use containers, start the runtime and run\n" +
			"`" + smoke + "`. Do this for Docker Desktop or Apple\n" +
			"container. Resolve failures for the target you intend to use.\n" +
			"4. Run `" + mj + "` and choose Create session (Ctrl-B then c by default).\n" +
			"If no profile was discovered, open Settings (Ctrl-B then s by default)\n" +
			"to add one first.\n" +
			"\n" +
			"Profiles and targets can also be configured in Settings.\n" +
			"For a named instance, use the same `--instance <name>` on every command above.\n" +
			"\n" +
			"For a coding-agent handoff, provide this entire instructions page together with\n" +
			"the latest `" + doctorJSON + "` output.\n" +
			"\n" +
			"## Local bare runtime\n" +
			"\n" +
			"A local bare runtime runs the agent directly on this machine. It needs the\n" +
			"native `mj-worker` installed beside `mj`; the release installer, npm package,\n" +
			"and Homebrew formula include it (Homebrew keeps both binaries in libexec).\n" +
			"The worker installs the pinned harness version itself. Node-based harnesses\n" +
			"reuse Node.js 22 or newer with npm and npx when present; otherwise Mjolnir\n" +
			"installs its own pinned Node.js and needs curl. Kimi and Grok need curl and\n" +
			"Bash. Mjolnir does not install those shell prerequisites.\n" +
			"\n" +
			"## GitHub access on bare targets\n" +
			"\n" +
			"A bare target (local or SSH) runs Git as that host's own account, so the host\n" +
			"needs its own way to reach GitHub without a person present. Either add a GitHub\n" +
			"SSH key to the host and trust GitHub's host key (check `ssh -T git@github.com`\n" +
			"there), or use HTTPS: run `gh auth login` and `gh auth setup-git` on the host,\n" +
			"then send SSH GitHub URLs over HTTPS:\n" +
			"\n" +
			"```console\n" +
			githubRewrites +
			"\n" +
			"```\n" +
			"\n" +
			"`" + doctor + "` reports `github.*` checks per bare target. A target that never uses\n" +
			"GitHub can ignore them.\n" +
			"\n" +
			"## Docker Desktop\n" +
			"\n" +
			"Start Docker Desktop and wait for its Linux daemon to be ready before setup\n" +
			"or the smoke test. `" + smoke + "` checks the container image and\n" +
			"a host directory attachment, including disposable container cleanup. Docker\n" +
			"Desktop's VM cannot overlay host directories, so attachments mount read-only\n" +
			"there. A connected daemon alone does not establish that these operations work.\n" +
			"\n" +
			"## Apple container runtime\n" +
			"\n" +
			"Mjolnir's Apple container target requires Apple silicon and macOS 26 or newer.\n" +
			"On an Intel Mac or an older macOS release, the target is unsupported; use the\n" +
			"local bare runtime, an SSH target, or an AWS target instead.\n" +
			"\n" +
			"On a supported Mac, if `container` is absent, install only the official signed package:\n" +
			"\n" +
			"<https://github.com/apple/container#initial-install>\n" +
			"\n" +
			"Mjolnir starts the service when launching a session and installs the default\n" +
			"kernel if needed.\n" +
			"\n" +
			"Finish with the opt-in disposable runtime test in JSON mode:\n" +
			"\n" +
			"```console\n" +
			smoke + "\n" +
			"```\n" +
			"\n" +
			"The smoke test creates a disposable container, executes `true` in it, and\n" +
			"removes it. Doctor uses the image configured by an `apple-container` target,\n" +
			"or `" +
			smokeTestImage +
			"` when no Apple container target is configured.\n" +
			"\n" +
			"## Shared Mjolnir prerequisites\n" +
			"\n" +
			"`" + doctorJSON + "` also checks the configuration, each configured harness home\n" +
			"and authentication marker, selected container worker binaries, and any relevant\n" +
			"Podman prerequisites. Resolve every `fixable` status before starting a session.\n"
	}
	panic("unknown instructions platform")
}

// Why `mj doctor` has no configuration for the checks that need one.
//
// The cases call for different advice, so every dependent check is told
// which one it is: a file this build cannot read because a newer Mjolnir
// wrote it is not broken, and telling the user to fix or replace it would
// destroy that build's settings; a file that does not exist yet has nothing
// to fix (R14-3).
//
// Each case is also an error, so a [configStatus] carries it as its Err.
//
//sumtype:decl
type configGap interface {
	error
	isConfigGap()
}

// A newer Mjolnir wrote the file; the value is the version it carries.
type configGapNewerVersion struct {
	value uint32
}

// There is no file yet. The first `mj` that adds an agent profile writes it.
type configGapMissing struct{}

// The file is not valid Mjolnir TOML.
type configGapUnreadable struct{}

func (configGapNewerVersion) isConfigGap() {}
func (configGapMissing) isConfigGap()      {}
func (configGapUnreadable) isConfigGap()   {}

func (g configGapNewerVersion) Error() string {
	return l10n.F("config.toml was written by a newer Mjolnir (config version %d)", g.value)
}
func (configGapMissing) Error() string    { return l10n.T("config.toml does not exist") }
func (configGapUnreadable) Error() string { return l10n.T("config.toml is not valid") }

// What a dependent check waits for, completing "cannot be checked
// until ...".
// Rust: `ConfigGap::awaited`.
func configGapAwaited(self configGap) string {
	switch self.(type) {
	case configGapNewerVersion:
		return l10n.T("this Mjolnir can read config.toml")
	case configGapMissing:
		return l10n.T("config.toml exists")
	case configGapUnreadable:
		return l10n.T("config.toml is valid")
	}
	panic(fmt.Sprintf("unknown config gap %T", self))
}

// The fix for a check that waits for a configuration it can read.
//
// It names plain `mj doctor`: the checks are the same in the human and
// the JSON report, and a person reading the human one has no use for
// `--json` (R14-3).
// Rust: `ConfigGap::remediation`.
func configGapRemediation(self configGap) string {
	switch self.(type) {
	case configGapNewerVersion:
		return l10n.F("Update Mjolnir to the build that wrote config.toml or newer, then rerun `%s`.", core.MjCommand("doctor"))
	case configGapMissing:
		return l10n.F("Run `%s` and add an agent profile; that writes config.toml. Then rerun `%s`.", core.MjCommand(""), core.MjCommand("doctor"))
	case configGapUnreadable:
		return l10n.F("Fix config.toml, then rerun `%s`.", core.MjCommand("doctor"))
	}
	panic(fmt.Sprintf("unknown config gap %T", self))
}

// What a dependent check works from: the loaded configuration (Value), or why
// there is none (Err, always a [configGap]).
type configStatus = async.Result[*core.Config]

// What a check reports when the configuration came from a newer Mjolnir.
//
// Nothing about the check can be evaluated, and nothing the user does to
// `config.toml` would help, so the check skips and names the one real fix.
func newerConfigSkip(id string, title string, version uint32) DoctorCheck {
	return doctorCheckUnsupported(id, title, l10n.F(
		"Skipped: config.toml was written by a newer Mjolnir (config version %d; this build supports %d). Update Mjolnir to that build or newer.",
		version, core.ConfigVersion))
}

func configurationChecks(path string) (configStatus, []DoctorCheck) {
	title := l10n.T("Mjolnir configuration")
	if _, err := os.Stat(path); err != nil {
		return configStatus{Err: configGapMissing{}}, []DoctorCheck{DoctorCheckFixable(
			"config",
			title,
			l10n.F("%s does not exist", path),
			l10n.F("Open Mjolnir and press %s for Settings to add an agent profile.", settingsKey(nil)),
		)}
	}
	// A config a newer build wrote is not broken TOML: replacing it
	// would discard that build's settings. Say what is actually
	// wrong before the load below reports it as invalid.
	if found, ok := core.NewerVersionOnDisk(path); ok {
		return configStatus{Err: configGapNewerVersion{value: found}}, []DoctorCheck{DoctorCheckFixable(
			"config",
			title,
			l10n.F("%s was written by a newer Mjolnir (config version %d; this build supports %d)", path, found, core.ConfigVersion),
			l10n.T("Update Mjolnir to that build or newer. Do not lower the version value by hand or replace the file."),
		)}
	}
	config, err := core.ConfigLoadFrom(path)
	if err != nil {
		return configStatus{Err: configGapUnreadable{}}, []DoctorCheck{DoctorCheckFixable(
			"config",
			title,
			l10n.F("%s is invalid: %s", path, alternate(err)),
			l10n.F("Fix the reported error in config.toml, then rerun `%s`.", core.MjCommand("doctor")),
		)}
	}
	results := []DoctorCheck{doctorCheckReady("config", title, l10n.F("%s is valid", path))}
	sessionTitle := l10n.T("Session configuration")
	// A bundle only names a set of repositories to start from; a
	// session can start from any project directory without one, so
	// only the missing profile keeps sessions from starting.
	hasEnabledProfile := false
	for range config.EnabledProfiles() {
		hasEnabledProfile = true
		break
	}
	switch {
	case !hasEnabledProfile:
		results = append(results, DoctorCheckFixable(
			"config.session-prerequisites",
			sessionTitle,
			l10n.T("No agent profile is enabled, so no session can start. Local targets are supplied automatically."),
			l10n.F("Open Mjolnir and press %s for Settings to add or enable an agent profile.", settingsKey(&config)),
		))
	case len(config.Bundles) == 0:
		results = append(results, doctorCheckReady(
			"config.session-prerequisites",
			sessionTitle,
			l10n.T("An agent profile is enabled. No project bundle is configured; sessions start from a project directory, and a bundle is only needed to start from a saved set of repositories."),
		))
	default:
		results = append(results, doctorCheckReady(
			"config.session-prerequisites",
			sessionTitle,
			l10n.T("At least one profile, bundle, and target are configured."),
		))
	}
	return configStatus{Value: &config}, results
}

// Whether the running daemon is this build.
//
// Two Mjolnir builds carry the same version string, so the version line in
// `mj daemon status` cannot answer it. A daemon left over from before a
// rebuild keeps serving the old code, and, when its executable was unlinked
// by the rebuild, also loses every portable worker source it would have
// pinned. Both are invisible without this check.
func daemonBuildCheck() DoctorCheck {
	title := l10n.T(daemonBuildCheckTitle)
	metadata, err := client.ReadMetadataAny()
	if err != nil {
		return doctorCheckReady(
			daemonBuildCheckID,
			title,
			l10n.T("No Mjolnir daemon is running; the next command starts one from this build."),
		)
	}
	pid := metadata.Pid
	runsThisBuild, err := client.ProcessRunsThisExecutable(pid)
	switch {
	case err != nil:
		return doctorCheckWarning(
			daemonBuildCheckID,
			title,
			l10n.F("Could not tell which build daemon %d runs: %s", pid, alternate(err)),
			l10n.F("Run `%s` from this build if rebuilt code is not taking effect.", core.MjCommand("daemon restart")),
		)
	case runsThisBuild == nil:
		return doctorCheckReady(
			daemonBuildCheckID,
			title,
			l10n.F("Daemon %d is recorded but not running; the next command starts one from this build.", pid),
		)
	case *runsThisBuild:
		return doctorCheckReady(
			daemonBuildCheckID,
			title,
			l10n.F("Daemon %d runs this build (version %s).", pid, client.ThisBuild().Describe()),
		)
	}
	return doctorCheckWarning(
		daemonBuildCheckID,
		title,
		l10n.F("%s. Two builds can report the same version, so the files are what tell them apart. Code rebuilt since that daemon started is not running.",
			client.DescribeRunningDaemonAndClientBuilds(pid, metadata.BuildVersion)),
		l10n.F("Run `%s` from this build. It now fails rather than reporting success if another client's build wins.", core.MjCommand("daemon restart")),
	)
}

// Nested in `daemon_build_check` in Rust.
const daemonBuildCheckID = "daemon.build"

// Nested in `daemon_build_check` in Rust.
const daemonBuildCheckTitle l10n.Text = "Daemon build"

// Whether a new session would run the worker binary as it is on disk now.
//
// The daemon copies each worker it can find into a content-addressed cache
// when it starts and serves that copy for the rest of its life, so rebuilding
// `mj-worker` does not reach a running daemon. Nothing else reports this, and
// the digests are what make it checkable at all: two worker builds differ by
// content, not by name or version.
func workerFreshnessChecks(config configStatus) []DoctorCheck {
	results := []DoctorCheck{}
	var daemon *client.DaemonMetadata
	if metadata, err := client.ReadMetadataAny(); err == nil && client.ProcessIsAlive(metadata.Pid) {
		daemon = &metadata
	}
	pinned := pinnedWorkerDigests()
	type source struct {
		id           string
		name         string
		availability workerstaging.WorkerBinaryAvailability
		err          error
	}
	sources := []source{}
	availability, err := workerstaging.NativeWorkerBinaryPrerequisite()
	sources = append(sources, source{"worker.freshness.this-host", l10n.T("this host"), availability, err})
	for _, arch := range containerWorkerArchitectures(config) {
		availability, err := workerstaging.WorkerBinaryPrerequisiteForArch(arch)
		sources = append(sources, source{doctorCheckID("worker.freshness.linux", arch), l10n.F("%s Linux targets", arch), availability, err})
	}
	for _, source := range sources {
		id := source.id
		title := l10n.F("Worker binary for %s", source.name)
		if source.err != nil {
			results = append(results, doctorCheckUnsupported(id, title,
				l10n.F("No worker binary resolves for %s: %s", source.name, alternate(source.err))))
			continue
		}
		var path string
		switch availability := source.availability.(type) {
		case workerstaging.WorkerBinaryAvailabilityLocal:
			path = availability.Path
		case workerstaging.WorkerBinaryAvailabilityRemote:
			// A remote worker is fetched by digest when a target is
			// provisioned, so it cannot go stale behind a running daemon.
			continue
		default:
			panic(fmt.Sprintf("unknown worker binary availability %T", source.availability))
		}
		digest, err := core.WorkerExecutableDigest(path)
		if err != nil {
			digest = l10n.F("unreadable (%s)", alternate(err))
		}
		var pinnedNote string
		switch {
		case len(pinned) == 0:
			pinnedNote = l10n.T("the daemon has pinned no worker")
		case slices.Contains(pinned, digest):
			pinnedNote = l10n.T("this content is in the daemon's pinned worker cache")
		default:
			pinnedNote = l10n.F("the pinned worker cache holds %s instead", strings.Join(pinned, ", "))
		}
		detail := l10n.F("%s has digest %s; %s.", path, digest, pinnedNote)
		if daemon == nil {
			results = append(results, doctorCheckReady(id, title,
				l10n.F("%s No daemon is running, so the next session uses this file.", detail)))
			continue
		}
		changed, err := workerChangedSinceDaemonStart(path, daemon.StartedAt)
		switch {
		case err != nil:
			results = append(results, doctorCheckWarning(id, title,
				l10n.F("%s Could not compare it with the daemon's start time: %s", detail, alternate(err)),
				l10n.F("Run `%s` if rebuilt worker code is not taking effect.", core.MjCommand("daemon restart"))))
		case changed:
			results = append(results, doctorCheckWarning(id, title,
				l10n.F("%s It was rebuilt after daemon %d started, which froze the copy it serves.", detail, daemon.Pid),
				l10n.F("Run `%s` so new sessions use the rebuilt worker. Sessions already running keep their worker until they are quiet enough to be upgraded.", core.MjCommand("daemon restart"))))
		default:
			results = append(results, doctorCheckReady(id, title, detail))
		}
	}
	return results
}

// rustConstsArch is Rust's `std::env::consts::ARCH` for this build.
func rustConstsArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "x86"
	case "ppc64le", "ppc64":
		return "powerpc64"
	case "loong64":
		return "loongarch64"
	}
	return runtime.GOARCH
}

// The architectures this configuration needs a portable Linux worker for.
func containerWorkerArchitectures(config configStatus) []string {
	if config.Err != nil {
		return []string{}
	}
	architectures := []string{}
	for _, id := range slices.Sorted(maps.Keys(config.Value.Targets)) {
		target := config.Value.Targets[id]
		container := target.Container()
		if container == nil {
			continue
		}
		defaultArch := rustConstsArch()
		switch target.(type) {
		case core.TargetTemplateAppleContainer, core.TargetTemplateSshAppleContainer:
			defaultArch = "aarch64"
		default:
		}
		arch := defaultArch
		if container.Platform != nil {
			platform := *container.Platform
			arch = normalizedWorkerArchitecture(platform[strings.LastIndex(platform, "/")+1:])
		}
		if !slices.Contains(architectures, arch) {
			architectures = append(architectures, arch)
		}
	}
	return architectures
}

// Container platforms name architectures the way Docker does; worker files
// are named the way Rust target triples do.
func normalizedWorkerArchitecture(platformArch string) string {
	if normalized, err := targets.NormalizeArchitecture(platformArch); err == nil {
		return normalized
	}
	return platformArch
}

// The digests the daemon's immutable worker cache holds.
//
// Each daemon start removes the pins its snapshot does not use, but a start
// that found the cache busy keeps older ones, so this is reported rather than
// judged.
func pinnedWorkerDigests() []string {
	root := core.CurrentDataLayout().PinnedWorkersDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return []string{}
	}
	digests := []string{}
	for _, entry := range entries {
		info, err := os.Stat(filepath.Join(root, entry.Name()))
		if err == nil && info.IsDir() && utf8.ValidString(entry.Name()) {
			digests = append(digests, entry.Name())
		}
	}
	sort.Strings(digests)
	return digests
}

// Whether a worker file was written after the daemon started.
//
// The daemon copies the file it finds at startup, so a later modification is
// exactly the case where the running daemon serves older content.
func workerChangedSinceDaemonStart(path string, startedAt string) (bool, error) {
	started, err := time.Parse(time.RFC3339Nano, startedAt)
	if err != nil {
		// chrono words its parse errors differently; an empty or truncated
		// input and anything else are the two causes that matter here.
		reason := l10n.T("input contains invalid characters")
		if startedAt == "" {
			reason = l10n.T("premature end of input")
		}
		return false, l10n.Errorf("parse daemon start time %s: %s", core.RustDebugString(startedAt), reason)
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return info.ModTime().After(started), nil
}

// The targets the profile, build-cache and worker-binary checks cover
// (core.Config.OfferedTargets): every enabled target the user configured, plus each
// standard local target whose engine check in `engine_checks` passed (the
// rule RuntimeProbe.Usable states). That is the set a new session can use.
// With no target blocks in config.toml, the built-in `podman` target on a
// host with working Podman still needs a worker (launch finding R5-2). A
// standard target whose engine is unavailable is shown as unavailable and
// needs none.
func offeredTargets(config *core.Config, engineChecks []*DoctorCheck) core.Config {
	ready := map[string]struct{}{}
	for _, check := range engineChecks {
		if (&RuntimeProbe{Status: check.Status}).Usable() {
			ready[check.ID] = struct{}{}
		}
	}
	engineReady := func(targetID string) bool {
		var engine string
		switch targetID {
		case "podman":
			engine = "runtime.podman"
		case "docker":
			engine = "runtime.docker"
		case "apple-container":
			engine = "runtime.apple-container"
		default:
			return true
		}
		_, ok := ready[engine]
		return ok
	}
	return config.OfferedTargets(func(id string) bool { return !engineReady(id) })
}

// workerContainer is one container target of `worker_binary_checks`:
// `remote_kind` names the kinds whose architecture is unknown until the host
// is asked; `known_arch` is an architecture the kind fixes itself.
type workerContainer struct {
	id         string
	container  *core.ContainerTemplate
	remoteKind *string
	knownArch  *string
}

func workerBinaryChecks(config configStatus) []DoctorCheck {
	if config.Err != nil {
		switch gap := config.Err.(type) {
		case configGapNewerVersion:
			return []DoctorCheck{newerConfigSkip("worker.containers", l10n.T("Container worker binary"), gap.value)}
		case configGap:
			return []DoctorCheck{DoctorCheckFixable(
				"worker.containers",
				l10n.T("Container worker binary"),
				l10n.F("Worker availability cannot be checked until %s.", configGapAwaited(gap)),
				configGapRemediation(gap),
			)}
		}
		panic(fmt.Sprintf("unknown config status error %T", config.Err))
	}
	loaded := config.Value
	remote := func(kind string) *string { return &kind }
	containers := []workerContainer{}
	for _, id := range slices.Sorted(maps.Keys(loaded.Targets)) {
		switch target := loaded.Targets[id].(type) {
		case core.TargetTemplateLocalPodman:
			containers = append(containers, workerContainer{id, &target.ContainerTemplate, nil, nil})
		case core.TargetTemplateLocalDocker:
			containers = append(containers, workerContainer{id, &target.ContainerTemplate, nil, nil})
		case core.TargetTemplateAppleContainer:
			containers = append(containers, workerContainer{id, &target.ContainerTemplate, nil, nil})
		case core.TargetTemplateSshPodman:
			containers = append(containers, workerContainer{id, &target.ContainerTemplate, remote("ssh-podman"), nil})
		case core.TargetTemplateSshDocker:
			containers = append(containers, workerContainer{id, &target.ContainerTemplate, remote("ssh-docker"), nil})
		case core.TargetTemplateSshNitro:
			containers = append(containers, workerContainer{id, &target.ContainerTemplate, remote("ssh-nitro"), nil})
		case core.TargetTemplateSshAppleContainer:
			// Apple container runs only native images, so this remote target
			// is Apple silicon whatever the controller's own machine is.
			aarch64 := "aarch64"
			containers = append(containers, workerContainer{id, &target.ContainerTemplate, nil, &aarch64})
		default:
		}
	}
	if len(containers) == 0 {
		return []DoctorCheck{doctorCheckUnsupported(
			"worker.containers",
			l10n.T("Container worker binary"),
			l10n.T("No container target is configured."),
		)}
	}
	results := []DoctorCheck{}
	for _, entry := range containers {
		if entry.remoteKind != nil && entry.container.Platform == nil {
			results = append(results, doctorCheckUnsupported(
				doctorCheckID("worker.target", entry.id),
				l10n.F("Container worker binary for target %s", entry.id),
				l10n.F("Set `platform` on this %s target to check its worker binary; the remote architecture is unknown until provisioning.", *entry.remoteKind),
			))
			continue
		}
		results = append(results, workerBinaryCheckOn(doctorCheckID("worker.target", entry.id), entry.id, entry.container, entry.knownArch))
		var architecture string
		if entry.knownArch != nil {
			architecture = *entry.knownArch
		} else {
			var err error
			architecture, err = containerArchitecture(entry.container.Platform)
			if err != nil {
				continue
			}
		}
		platform := core.CanonicalImagePlatform(architecture)
		for _, bundleID := range slices.Sorted(maps.Keys(loaded.Images.Bundles)) {
			images := loaded.Images.Bundles[bundleID]
			if _, known := loaded.Bundles[bundleID]; !known {
				continue
			}
			if _, has := images[platform]; !has {
				continue
			}
			effective := *entry.container
			image, ok := loaded.SessionImage(&bundleID, entry.id, platform)
			if !ok {
				panic("container target exists")
			}
			effective.Image = image
			effective.Platform = &platform
			results = append(results, workerBinaryCheckOn(doctorCheckID("worker.bundle", entry.id, bundleID, platform),
				fmt.Sprintf("%s.%s.%s", entry.id, bundleID, platform), &effective, entry.knownArch))
		}
	}
	return results
}

// One worker check per bare SSH target: the worker the host's own platform
// needs, which the daemon refuses a launch without (RVE-2). A macOS host
// needs a Darwin worker, not the Linux one a container check looks for.
func sshBareWorkerChecks(config configStatus, reachability *sshReachability, executor core.CommandExecutor) []DoctorCheck {
	if config.Err != nil {
		return []DoctorCheck{}
	}
	results := []DoctorCheck{}
	for _, id := range slices.Sorted(maps.Keys(config.Value.Targets)) {
		target := config.Value.Targets[id]
		if _, ok := target.(core.TargetTemplateSshBare); !ok {
			continue
		}
		checkID := doctorCheckID("worker.target", id)
		title := l10n.F("Worker binary for SSH target %s", id)
		if reachability.targetUnreachable(target) {
			results = append(results, sshAccessFailedCheck(checkID, title, sshAccessCheckID(id, target)))
			continue
		}
		prerequisite := workerstaging.SSHWorkerBinaryPrerequisite(target, executor)
		if prerequisite == nil {
			results = append(results, doctorCheckUnsupported(checkID, title, l10n.F(
				"The platform of this host could not be read over SSH, so its worker binary is not checked; see `%s`.", doctorCheckID("runtime.ssh-bare", id))))
			continue
		}
		results = append(results, workerSourceCheck(checkID, title, prerequisite.Triple,
			async.Result[workerstaging.WorkerBinaryAvailability]{Value: prerequisite.Availability, Err: prerequisite.Err}))
	}
	return results
}

// One worker-binary check. `known_arch` is the architecture the target kind
// itself fixes, such as Apple container's Apple-silicon-only images; `None`
// takes it from the container's `platform`, else this machine's.
func workerBinaryCheckOn(checkID, id string, container *core.ContainerTemplate, knownArch *string) DoctorCheck {
	title := l10n.F("Container worker binary for target %s", id)
	image := container.Image
	releaseImage := image == core.ReleaseContainerImage
	carriesWorker := core.ReleaseImageCarriesWorker()
	if releaseImage && carriesWorker {
		return doctorCheckReady(
			checkID,
			title,
			l10n.F("Sessions run the worker baked into %s, this release's own image, so no host worker is needed.", image),
		)
	}
	var arch string
	if knownArch != nil {
		arch = *knownArch
	} else {
		var err error
		arch, err = containerArchitecture(container.Platform)
		if err != nil {
			return doctorCheckUnsupported(checkID, title, err.Error())
		}
	}
	triple := arch + "-unknown-linux-musl"
	availability, err := workerstaging.WorkerBinaryPrerequisiteForArch(arch)
	check := workerSourceCheck(checkID, title, triple,
		async.Result[workerstaging.WorkerBinaryAvailability]{Value: availability, Err: err})
	build := core.WorkerBuildID()
	switch {
	case releaseImage:
		// The release image carries no worker, or this returned above.
		check.Detail = l10n.F("%s is the development image published from master: this build installs the host worker it was built with, and runs the image's worker only when it has none and the image's is build %s. %s", image, build, check.Detail)
	case carriesWorker:
		check.Detail = l10n.F("%s is a configured image: sessions run its worker when it is this Mjolnir's build (%s), and otherwise install the host worker. %s", image, build, check.Detail)
	default:
		check.Detail = l10n.F("%s is a configured image: this build installs the host worker it was built with, and runs the image's worker only when it has none and the image's is build %s. %s", image, build, check.Detail)
	}
	return check
}

func workerSourceCheck(checkID string, title string, triple string, source async.Result[workerstaging.WorkerBinaryAvailability]) DoctorCheck {
	if source.Err != nil {
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("No usable %s worker source: %s", triple, alternate(source.Err)),
			l10n.F("Build it with `cargo build --release --target %s -p brokk-mj-worker --bin mj-worker`, install `mj-worker-%s` beside `mj`, or set MJ_WORKER_BINARY, MJ_WORKER_DIR, or MJ_WORKER_URL with MJ_WORKER_SHA256.", triple, triple),
		)
	}
	switch availability := source.Value.(type) {
	case workerstaging.WorkerBinaryAvailabilityLocal:
		return doctorCheckReady(checkID, title,
			l10n.F("%s worker is available from %s: %s", triple, availability.Source, availability.Path))
	case workerstaging.WorkerBinaryAvailabilityRemote:
		return doctorCheckReady(checkID, title,
			l10n.F("%s worker will be verified and downloaded from %s when needed.", triple, availability.URL))
	}
	panic(fmt.Sprintf("unknown worker binary availability %T", source.Value))
}

func containerArchitecture(platform *string) (string, error) {
	candidate := rustConstsArch()
	if platform != nil {
		candidate = *platform
	}
	parts := strings.Split(candidate, "/")
	slices.Reverse(parts)
	if index := slices.IndexFunc(parts, func(part string) bool {
		return part == "x86_64" || part == "amd64" || part == "aarch64" || part == "arm64"
	}); index >= 0 {
		candidate = parts[index]
	}
	normalized, err := targets.NormalizeArchitecture(candidate)
	if err != nil {
		return "", l10n.Errorf("Container architecture %s is unsupported; Mjolnir supports x86_64 and aarch64 Linux workers.", core.RustDebugString(candidate))
	}
	return normalized, nil
}

// The image the local Apple container smoke test runs: the first local Apple
// container runtime's. An SSH Apple container runtime's image may exist only
// on its own host, where its own check runs it.
func appleContainerImage(config configStatus) string {
	if config.Err == nil {
		for _, id := range slices.Sorted(maps.Keys(config.Value.Targets)) {
			if target, ok := config.Value.Targets[id].(core.TargetTemplateAppleContainer); ok {
				return target.ContainerTemplate.Image
			}
		}
	}
	return smokeTestImage
}

// Platform support and daemon readiness shared by setup and doctor.
func AppleContainerRuntimeCheck(platform *targets.ApplePlatform, executor core.CommandExecutor) DoctorCheck {
	observation, err := targets.ObserveAppleContainer(platform, executor)
	return appleContainerObservationCheck(
		"runtime.apple-container",
		l10n.T("Apple container runtime"),
		async.Result[targets.AppleContainerObservation]{Value: observation, Err: err},
	)
}

func appleContainerObservationCheck(id string, title string, observation async.Result[targets.AppleContainerObservation]) DoctorCheck {
	if observation.Err != nil {
		return DoctorCheckFixable(
			id, title, l10n.F("Could not check Apple container: %s", alternate(observation.Err)),
			l10n.T("Verify that the host is reachable and that `container system status --format json` answers."),
		)
	}
	value := observation.Value
	switch value.Kind {
	case targets.AppleContainerObservationRunning:
		return doctorCheckReady(
			id, title, l10n.F("Apple container %s is available and its service is running.", value.Version),
		)
	case targets.AppleContainerObservationStopped:
		return DoctorCheck{
			ID:          id,
			Title:       title,
			Status:      CheckStatusWarning,
			Detail:      l10n.T("Apple container is installed, but its service is stopped. Mjolnir starts it automatically when launching a session."),
			Remediation: nil,
		}
	case targets.AppleContainerObservationNotInstalled:
		return DoctorCheckFixable(
			id, title, l10n.F("The `container` command is not installed: %s", value.Detail),
			l10n.F("Install the official signed package: %s", AppleContainerInstallURL),
		)
	case targets.AppleContainerObservationBroken:
		return DoctorCheckFixable(
			id, title, l10n.F("The Apple container check exited with status %d: %s", value.Status, value.Detail),
			l10n.F("Repair the installation or reinstall the official signed package: %s", AppleContainerInstallURL),
		)
	case targets.AppleContainerObservationUnsupportedPlatform:
		return doctorCheckUnsupported(id, title, value.Detail)
	}
	panic(fmt.Sprintf("unknown Apple container observation %d", value.Kind))
}

func AppleContainerCheck(platform *targets.ApplePlatform, executor core.CommandExecutor, smoke bool, image string) DoctorCheck {
	daemon := AppleContainerRuntimeCheck(platform, executor)
	if !smoke || (daemon.Status != CheckStatusReady && daemon.Status != CheckStatusWarning) {
		return daemon
	}

	target := core.TargetsTargetTemplate{
		Kind: core.TargetsTargetTemplateAppleContainer,
		Container: &core.TargetsContainerTemplate{
			Image:        image,
			PullPolicy:   core.ImagePullPolicyAuto,
			ExtraRunArgs: []string{},
		},
	}
	if err := appleContainerSmokeTest(nil, &target, executor); err != nil {
		return DoctorCheckFixable(
			"runtime.apple-container",
			l10n.T("Apple container runtime"),
			l10n.F("Disposable run/exec/remove smoke test failed: %s", alternate(err)),
			l10n.F("Fix the configured image or container runtime, then run `%s` again.", doctorSmokeCommand()),
		)
	}
	return doctorCheckReady(
		"runtime.apple-container",
		l10n.T("Apple container runtime"),
		l10n.T("Installed, daemon running, and disposable run/exec/remove smoke test passed."),
	)
}

func appleContainerSmokeTest(ssh *core.SshTarget, target *core.TargetsTargetTemplate, executor core.CommandExecutor) error {
	if _, err := targets.EnsureAppleContainerRuntime(ssh, executor); err != nil {
		return err
	}
	_, err := targets.RunSetupSmokeTest(target, doctorSmokeID(), executor)
	return err
}

// What one repository still holds from a Mjolnir review capture.
//
// Rust derives: Debug, Default, PartialEq, Eq
type ReviewResidue struct {
	// Durable `refs/mj/*` refs and legacy `refs/hel/*` refs in the repository.
	Refs []string
	// Review scratch index files found in the Git directory.
	ScratchIndexes []string
}

func (r *ReviewResidue) isEmpty() bool {
	return len(r.Refs) == 0 && len(r.ScratchIndexes) == 0
}

// Read what a repository still holds from Mjolnir's review captures.
//
// Releases before this one staged the whole working tree into the user's own
// object store and pinned it with two refs, and a capture that was killed
// partway left its scratch index behind. Linked worktrees pin their baselines
// under `refs/mj/worktrees/` (formerly `refs/hel/worktrees/`). This only
// reads. The managed base is retained state and must stay rooted for Git GC.
func DoctorReviewResidue(repository string) ReviewResidue {
	residue := ReviewResidue{Refs: []string{}, ScratchIndexes: []string{}}
	gitDir := filepath.Join(repository, ".git")
	if _, err := os.Stat(gitDir); err != nil {
		return residue
	}
	looseRefs(filepath.Join(gitDir, "refs/hel"), "refs/hel", &residue.Refs)
	looseRefs(filepath.Join(gitDir, "refs/mj"), "refs/mj", &residue.Refs)
	// A packed ref survives `git pack-refs`, which a `git gc` runs.
	if packed, err := os.ReadFile(filepath.Join(gitDir, "packed-refs")); err == nil && utf8.Valid(packed) {
		for _, line := range docRustLines(string(packed)) {
			_, reference, found := strings.Cut(line, " ")
			if found && (strings.HasPrefix(reference, "refs/hel/") || strings.HasPrefix(reference, "refs/mj/")) &&
				!slices.Contains(residue.Refs, reference) {
				residue.Refs = append(residue.Refs, reference)
			}
		}
	}
	if entries, err := os.ReadDir(gitDir); err == nil {
		for _, entry := range entries {
			if utf8.ValidString(entry.Name()) && strings.HasPrefix(entry.Name(), "hel-review-index-") {
				residue.ScratchIndexes = append(residue.ScratchIndexes, filepath.Join(gitDir, entry.Name()))
			}
		}
	}
	if slices.Contains(residue.Refs, core.HistoryCutoffBaseRef) {
		if base, err := checkpoint.RemoteWorkspaceBase(checkpoint.SystemGit{}, repository); err == nil && base != nil {
			residue.Refs = slices.DeleteFunc(residue.Refs, func(reference string) bool {
				return reference == core.HistoryCutoffBaseRef
			})
		}
	}
	sort.Strings(residue.Refs)
	sort.Strings(residue.ScratchIndexes)
	return residue
}

// Appends every loose ref stored under `directory`, named from `prefix`.
func looseRefs(directory string, prefix string, refs *[]string) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !utf8.ValidString(entry.Name()) {
			continue
		}
		reference := prefix + "/" + entry.Name()
		path := filepath.Join(directory, entry.Name())
		info, err := os.Stat(path)
		switch {
		case err != nil:
		case info.IsDir():
			looseRefs(path, reference, refs)
		case info.Mode().IsRegular():
			*refs = append(*refs, reference)
		}
	}
}

// The repositories a person works in by hand, where review leftovers are
// worth reporting.
//
// These are the configured bundle repositories and the directories sessions
// started with `--project-directory` use. A session's own managed checkout
// (`<repository>/.mj/clones/<id>` or `<repository>/.mj/worktrees/<id>`) is
// Mjolnir's working state, not a leftover, so it is never reported. Neither is
// a repository a live session is working in, because its refs are in use; a
// linked worktree shares its refs with the repository it came from, so a live
// worktree session keeps that repository out too.
func reviewResidueRepositoriesForState(configured []string, state *core.StateState) []string {
	sessionIDs := slices.Sorted(state.Sessions.Keys())
	managedRoots := []string{}
	for _, sessionID := range sessionIDs {
		checkout, err := state.Checkout(sessionID)
		if err != nil {
			continue
		}
		if worktree, ok := checkout.(core.CheckoutManagedWorktree); ok {
			managedRoots = append(managedRoots, worktree.Worktree.WorktreeRoot)
		}
	}
	inUse := []string{}
	for _, sessionID := range sessionIDs {
		session := state.Sessions.GetShared(sessionID)
		if !session.State.IsActive() {
			continue
		}
		checkout, err := state.Checkout(session.ID)
		if err != nil {
			continue
		}
		if directory, ok := checkout.ProjectDirectory(); ok {
			inUse = append(inUse, directory)
		}
		if worktree, ok := checkout.Effective().(core.CheckoutManagedWorktree); ok &&
			(worktree.Worktree.Kind == "" || worktree.Worktree.Kind == core.ManagedCheckoutKindWorktree) {
			inUse = append(inUse, worktree.Worktree.SourceRepository)
		}
	}
	candidates := append([]string{}, configured...)
	for _, sessionID := range sessionIDs {
		checkout, err := state.Checkout(sessionID)
		if err != nil {
			continue
		}
		if directory, ok := checkout.ProjectDirectory(); ok {
			candidates = append(candidates, directory)
		}
	}
	repositories := []string{}
	for _, repository := range candidates {
		if isInsideManagedCheckout(repository) {
			continue
		}
		if slices.ContainsFunc(managedRoots, func(root string) bool { return docPathStartsWith(repository, root) }) {
			continue
		}
		if slices.ContainsFunc(inUse, func(directory string) bool { return docPathsEqual(repository, directory) }) {
			continue
		}
		repositories = append(repositories, repository)
	}
	slices.SortStableFunc(repositories, docComparePaths)
	return slices.CompactFunc(repositories, docPathsEqual)
}

// docPathComponents is Rust's `Path::components`: a root marker for an
// absolute path, no empty or `.` parts after the first, `..` kept.
func docPathComponents(path string) []string {
	components := []string{}
	if strings.HasPrefix(path, "/") {
		components = append(components, "/")
	}
	for index, part := range strings.Split(path, "/") {
		if part == "" || (part == "." && (index > 0 || strings.HasPrefix(path, "/"))) {
			continue
		}
		components = append(components, part)
	}
	return components
}

// docPathStartsWith is Rust's `Path::starts_with`: the whole components of
// prefix lead path.
func docPathStartsWith(path string, prefix string) bool {
	have, want := docPathComponents(path), docPathComponents(prefix)
	return len(want) <= len(have) && slices.Equal(have[:len(want)], want)
}

func docPathsEqual(a string, b string) bool {
	return slices.Equal(docPathComponents(a), docPathComponents(b))
}

// docComparePaths orders paths as Rust's `Path::cmp` does: component by
// component, the root before the rest.
func docComparePaths(a string, b string) int {
	left, right := docPathComponents(a), docPathComponents(b)
	for index := 0; index < len(left) && index < len(right); index++ {
		if left[index] == right[index] {
			continue
		}
		if left[index] == "/" {
			return -1
		}
		if right[index] == "/" {
			return 1
		}
		return strings.Compare(left[index], right[index])
	}
	return len(left) - len(right)
}

// Whether `path` is at or under `<repository>/.mj/clones/<id>` or
// `<repository>/.mj/worktrees/<id>`.
func isInsideManagedCheckout(path string) bool {
	components := docPathComponents(path)
	for index := 0; index+3 <= len(components); index++ {
		if components[index] == ".mj" && (components[index+1] == "clones" || components[index+1] == "worktrees") {
			return true
		}
	}
	return false
}

// Report review state in the configured repositories. A Git repository can
// be shared by multiple instances, whose sessions are invisible here.
func reviewResidueChecks(config configStatus) []DoctorCheck {
	if config.Err != nil {
		return []DoctorCheck{}
	}
	configured := []string{}
	for _, bundleID := range slices.Sorted(maps.Keys(config.Value.Bundles)) {
		for _, repository := range config.Value.Bundles[bundleID].Repositories {
			if repository.Local != nil {
				configured = append(configured, *repository.Local)
			}
		}
	}
	// A daemon-less machine has no session database, which is not a reason to
	// skip the configured repositories.
	state, err := store.LoadState()
	if err != nil {
		state = core.StateState{}
	}
	repositories := reviewResidueRepositoriesForState(configured, &state)
	if len(repositories) == 0 {
		return []DoctorCheck{}
	}
	title := l10n.T("Review state in your repositories")
	details := []string{}
	hasRefs := false
	for _, repository := range repositories {
		residue := DoctorReviewResidue(repository)
		if residue.isEmpty() {
			continue
		}
		parts := []string{}
		if len(residue.Refs) > 0 {
			hasRefs = true
			counts := map[string]int{}
			for _, ref := range residue.Refs {
				segments := strings.SplitN(ref, "/", 4)
				counts[strings.Join(segments[:3], "/")]++
			}
			for _, family := range slices.Sorted(maps.Keys(counts)) {
				parts = append(parts, fmt.Sprintf("%s (%d)", family, counts[family]))
			}
		}
		if count := len(residue.ScratchIndexes); count > 0 {
			parts = append(parts, l10n.Count(count, "%d review scratch index file", "%d review scratch index files", count))
		}
		details = append(details, l10n.F("%s: %s", repository, joinClauses(parts)))
	}
	if len(details) == 0 {
		return []DoctorCheck{doctorCheckReady(
			"review.residue", title,
			l10n.T("No Mjolnir refs or scratch index files were found in the configured repositories."),
		)}
	}
	detail := strings.Join(details, "\n")
	if hasRefs {
		detail += "\n" + l10n.T("These refs may belong to sessions in this or other Mjolnir instances. Doctor cannot tell whether another instance still uses them. The refs keep Git objects alive and are otherwise harmless.")
	}
	return []DoctorCheck{doctorCheckReady("review.residue", title, detail)}
}
