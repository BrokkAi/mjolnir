// Port of mj-setup/src/doctor.rs (the harness, secret, sub-agent policy, Podman and Docker checks).

package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// harnessChecks checks every profile. offered is the configuration with the
// targets a new session can use (offeredTargets); it is read only when config
// holds one.
func harnessChecks(config configStatus, offered *core.Config, executor core.CommandExecutor) []DoctorCheck {
	cfg, gap := harnessStatusConfig(config)
	title := l10n.T("Harness profiles")
	if gap != nil {
		if newer, ok := gap.(configGapNewerVersion); ok {
			return []DoctorCheck{newerConfigSkip("harness.profiles", title, newer.value)}
		}
		return []DoctorCheck{DoctorCheckFixable(
			"harness.profiles",
			title,
			l10n.F("Harness homes cannot be checked until %s.", configGapAwaited(gap)),
			configGapRemediation(gap),
		)}
	}
	if len(cfg.Profiles) == 0 {
		return []DoctorCheck{DoctorCheckFixable(
			"harness.profiles",
			title,
			l10n.T("No harness profiles are configured."),
			l10n.F(
				"Open Mjolnir, press %s for Settings, and choose Agent Profiles to detect accounts or add a profile.",
				settingsKey(cfg),
			),
		)}
	}
	var checks []DoctorCheck
	for _, id := range slices.Sorted(maps.Keys(cfg.Profiles)) {
		profile := cfg.Profiles[id]
		// Advice to sign in asks what `mj login` asks: every runtime the saved
		// configuration would give a session, not only those offered here.
		loginSites := cfg.WithLocalTargets().SessionSites(profile.Kind)
		sites := cfg.ProfileSites(profile.Kind, *offered)
		// A dedicated River profile is only intended for its selected
		// placement. Don't warn about every other engine on this host.
		if profile.Kind == core.HarnessKindRiver {
			eligible := slices.DeleteFunc(slices.Clone(sites), func(site core.SessionSite) bool {
				return profile.CheckRiverPlacement(site.TargetID, site.RiverContainerSite) != nil
			})
			if len(eligible) > 0 {
				sites = eligible
			}
		}
		checks = append(checks, harnessProfileChecks(id, &profile, sites, loginSites, executor)...)
		checks = append(checks, awsScopeCheck(id, &profile, cfg.Targets, executor)...)
		if profile.Enabled {
			checks = append(checks, profileSkillChecks(id, profile)...)
			checks = append(checks, setupTokenChecks(id, &profile, sites)...)
		}
	}
	return checks
}

// harnessProfileChecks checks one profile at each of sites, the launch sites
// its sessions can have: a system and a target environment. One
// that passes at any of them is ready. Otherwise a site it fails at comes
// before one whose credentials nothing here can check. The targets whose launch
// would refuse the profile, whose environment changes how it authenticates, or
// whose credentials are missing or unchecked, are then named in
// warnings of their own.
func harnessProfileChecks(id string, profile *core.HarnessProfile, sites, loginSites []core.SessionSite, executor core.CommandExecutor) []DoctorCheck {
	// Each site is checked once at most, so a probe the search ran is not
	// run again below.
	awsProbes := make(map[core.SshHostOs]error)
	checked := make([]*DoctorCheck, len(sites))
	checkAt := func(index int) DoctorCheck {
		if checked[index] == nil {
			check := harnessProfileCheck(id, profile, sites[index], loginSites, executor, awsProbes)
			checked[index] = &check
		}
		return *checked[index]
	}
	main, mainIndex := checkAt(0), 0
	for index := 1; index < len(sites) && main.Status != CheckStatusReady; index++ {
		check := checkAt(index)
		if check.Status == CheckStatusReady || check.Status == CheckStatusFixable && main.Status == CheckStatusWarning {
			main, mainIndex = check, index
		}
	}
	main.Detail = profileSummary(profile) + " " + main.Detail
	checks := []DoctorCheck{main}
	if !profile.Enabled {
		return checks
	}
	// A failure comes first (#2656), but it must not hide a target whose own
	// environment lets its sessions start some other way.
	failed := main.Status == CheckStatusFixable
	// The stored login is the same at every site that uses it
	// (accounts.UsesStoredLogin), so the check at one of them answers for
	// all: the main site's when it uses it, else the first one below (#2743).
	loginAt := -1
	if accounts.UsesStoredLogin(id, profile, sites[mainIndex].LaunchSite) {
		loginAt = mainIndex
	}
	for index, site := range sites {
		// The main check covers its own site, refused or not. Every other site
		// has a target.
		if index == mainIndex {
			continue
		}
		names := strings.Join(site.TargetIDs, ", ")
		// A site gets one check at most, and a target is at one site, so its
		// first target names the check (#2772).
		checkID := doctorCheckID("harness.profile.target", id, site.TargetIDs[0])
		if err := profile.EnsureReadyAt(id, site.LaunchSite); err != nil {
			if failed {
				// The main check already reports why sessions are refused.
				continue
			}
			// The main site passed. A launch reads the profile's environment over
			// the target's, by its system's name rules.
			checks = append(checks, doctorCheckWarning(
				checkID,
				l10n.F("Harness profile %s on target %s", id, names),
				l10n.F("Sessions on %s cannot use this profile, although other targets can: %s", names, strings.Join(core.ErrorChain(err), ": ")),
				l10n.T("Check the variable named above in the profile's `environment` and, for a container target, in the target's; the profile's entry wins. Only Windows ignores the case of a variable's name, so write each name exactly as the harness does, and only once."),
			))
			continue
		}
		scheme := profile.AuthSchemeAt(nil, site.LaunchSite)
		if check, ok := environmentAuthCheck(
			checkID,
			l10n.F("Harness profile %s on target %s", id, names),
			profile, site, scheme); ok {
			checks = append(checks, check)
			continue
		}
		// A ready or target-overridden main site may hide another site that
		// needs AWS or selects a different unchecked cloud provider (#2825).
		if !failed {
			_, chain := scheme.(core.AuthSchemeAws)
			cloud, isCloud := scheme.(core.AuthSchemeCloudProvider)
			if chain || (isCloud && !mainCoversProfileCloudProvider(profile, sites[mainIndex], main.Status, cloud.Provider)) {
				check := checkAt(index)
				if check.Status != CheckStatusReady {
					check.ID = checkID
					check.Title = l10n.F("Harness profile %s on target %s", id, names)
					check.Status = CheckStatusWarning
					checks = append(checks, check)
				}
				continue
			}
		}
		if failed || !accounts.UsesStoredLogin(id, profile, site.LaunchSite) {
			continue
		}
		if loginAt < 0 {
			loginAt = index
		}
		if login := checkAt(loginAt); login.Status != CheckStatusReady {
			remediation := ""
			if login.Remediation != nil {
				remediation = *login.Remediation
			}
			checks = append(checks, doctorCheckWarning(
				checkID,
				l10n.F("Harness profile %s on target %s", id, names),
				l10n.F("Sessions on %s need the profile's stored login, although other targets can start without it: %s", names, login.Detail),
				remediation,
			))
		}
	}
	return checks
}

// setupTokenChecks warns when a Claude profile has a stored setup token
// (`mj login --setup-token`) and the launch environment at some of sites has
// a credential that keeps sessions off it
// (core.ClaudeCredentialsBlockingSetupToken). `mj login` names those it finds
// when it stores the token; this check names those added later (#2866). One check covers the profile and names each
// credential with the targets whose sessions have it set.
//
// When the stored token cannot be read or accepted, the check reports that
// instead: a launch starts without the token (workerstaging.ApplyClaudeSetupToken),
// on the rotating login it was stored to avoid (#2885).
func setupTokenChecks(id string, profile *core.HarnessProfile, sites []core.SessionSite) []DoctorCheck {
	if profile.Kind != core.HarnessKindClaude {
		return nil
	}
	checkID := doctorCheckID("harness.setup-token", id)
	title := l10n.F("Claude setup token for profile %s", id)
	path := core.ClaudeOauthTokenPath(id)
	_, stored, err := core.ReadClaudeOauthToken(path)
	if err != nil {
		return []DoctorCheck{doctorCheckWarning(
			checkID,
			title,
			l10n.F("The setup token stored at %s cannot be used: %s. Sessions of this profile start without it.", path, alternate(err)),
			l10n.F("To store a new token, run `%s`; if %s is a directory or a symbolic link, remove it first. If no session of this profile should use a stored token, remove it instead of storing a new one.", core.MjCommand("login --profile "+id+" --setup-token"), path),
		)}
	}
	if !stored {
		return nil
	}
	var credentials []string
	where := map[string][]string{}
	for _, site := range sites {
		for _, credential := range core.ClaudeCredentialsBlockingSetupToken(profile.EnvironmentAt(site.LaunchSite), site.OS) {
			if _, seen := where[credential]; !seen {
				credentials = append(credentials, credential)
			}
			where[credential] = append(where[credential], site.TargetIDs...)
		}
	}
	if len(credentials) == 0 {
		return nil
	}
	details := make([]string, 0, len(credentials))
	for _, credential := range credentials {
		// Only the site that stands for this machine when no runtime takes a
		// session names no target, and it is then the only site.
		names := where[credential]
		if len(names) == 0 {
			details = append(details, l10n.F("Sessions of this profile have %s set, which keeps them from using the stored setup token.", credential))
			continue
		}
		slices.Sort(names)
		details = append(details, l10n.F("Sessions on %s have %s set, which keeps them from using the stored setup token.", strings.Join(names, ", "), credential))
	}
	return []DoctorCheck{doctorCheckWarning(
		checkID,
		title,
		strings.Join(details, " "),
		l10n.F("For those sessions to use the stored token, remove each variable named above from the profile's `environment` and, for a container target, from the target's. The stored token at %s is for every session of this profile; remove it only if none of them should use it.", path),
	)}
}

// mainCoversProfileCloudProvider reports whether the main warning already
// named provider as the profile's own unchecked cloud provider (rather than
// being ready or warning only about the main target's own environment).
func mainCoversProfileCloudProvider(profile *core.HarnessProfile, mainSite core.SessionSite, mainStatus CheckStatus, provider string) bool {
	if mainStatus != CheckStatusWarning {
		return false
	}
	scheme := profile.AuthSchemeAt(nil, mainSite.LaunchSite)
	if _, targetOverride := environmentAuthCheck("", "", profile, mainSite, scheme); targetOverride {
		return false
	}
	cloud, ok := scheme.(core.AuthSchemeCloudProvider)
	return ok && cloud.Provider == provider
}

// environmentAuthCheck reports AWS prerequisites and overrides before any
// host login probe. A target may select its own provider or credentials.
func environmentAuthCheck(checkID, title string, profile *core.HarnessProfile, site core.SessionSite, auth core.AuthScheme) (DoctorCheck, bool) {
	scheme, chain := auth.(core.AuthSchemeAws)
	// Claude requires the workspace even with a key or when a gateway handles authentication.
	if chain {
		env := profile.EnvironmentAt(site.LaunchSite)
		if scheme.MissingWorkspace(env, site.OS) {
			return DoctorCheckFixable(checkID, title, l10n.F("%s requires a workspace.", scheme.Provider),
				l10n.F("Set %s in the profile or target environment.", scheme.Workspace)), true
		}
		if scheme.SkipsAuth(env, site.OS) {
			return doctorCheckReady(checkID, title, l10n.F("%s skips AWS authentication.", scheme.Provider)), true
		}
	}
	if len(site.Environment) == 0 {
		return DoctorCheck{}, false
	}
	names := strings.Join(site.TargetIDs, ", ")
	if selected, ok := profile.TargetSelectedClaudeProvider(site.LaunchSite); ok {
		provider := selected.Provider
		if selected.Kind == core.ClaudeEnvironmentAuthAWS {
			provider = selected.AWS.Provider
			if profile.SuppliesAPIKey(selected.AWS.APIKey, site.LaunchSite) {
				return doctorCheckReady(checkID, title, l10n.F(
					"The environment of target %s selects %s, and an API key for it is available. A Claude login is not used.", names, provider)), true
			}
		}
		return doctorCheckWarning(checkID, title,
			l10n.F("The environment of target %s selects %s. A Claude login is not used, and Mjolnir neither forwards nor checks credentials for it.", names, provider),
			l10n.F("Make sure the %s credentials work where sessions on %s run.", provider, names),
		), true
	}
	if chain && !profile.SuppliesAPIKey(scheme.APIKey, site.LaunchSite) && targets.TargetEnvironmentOverridesAWS(site.Environment, site.OS, scheme) {
		return doctorCheckWarning(checkID, title,
			l10n.F("This profile uses the AWS credential chain, and the environment of target %s sets AWS variables, so Mjolnir forwards no AWS credentials there. Checking this machine's AWS login cannot vouch for the credentials those sessions use.", names),
			l10n.F("Make sure the AWS credentials that the profile's and the target's environments give sessions on %s work where they run.", names),
		), true
	}
	return DoctorCheck{}, false
}

// Use the launch selection so the diagnostic names the actual winner.
func profileSkillChecks(id string, profile core.HarnessProfile) []DoctorCheck {
	sources := core.CanonicalSkillSources(profile.Kind).ForProfile(profile.Home)
	var details []string
	for _, dir := range profile.Kind.SyncedSkillDirs() {
		layers, err := sources.Layers(profile.Kind, dir)
		if err != nil {
			details = append(details, l10n.F("Could not check skills: %s", err))
			continue
		}
		for _, layer := range layers {
			for _, conflict := range layer.Conflicts {
				details = append(details, l10n.F("Skill names differ only by case. In this directory, %s takes precedence over %s.", conflict.Selected, conflict.Ignored))
			}
			for _, path := range layer.Reserved {
				details = append(details, l10n.F("Mjolnir skips %s because its skill name is reserved regardless of case.", path))
			}
			for _, path := range layer.BrokenLinks {
				details = append(details, l10n.F("Mjolnir skips the unusable skill link %s.", path))
			}
		}
	}
	if len(details) == 0 {
		return nil
	}
	return []DoctorCheck{doctorCheckWarning(doctorCheckID("harness.skills", id),
		l10n.F("Skills for profile %s", id), strings.Join(details, " "),
		l10n.T("Give skills distinct names even when ignoring case and check that their paths are accessible."))}
}

// What AWS credentials a profile forwards to sessions. Without a
// `[profiles.<id>.aws]` role they receive the controller host's own
// credentials; with one, credentials limited to the role, which is tested
// here with a real `AssumeRole` call so a broken trust policy or policy
// shows up before a session fails to start. A target the role cannot apply
// to (raw local, EC2, or one that sets its own AWS credentials) is reported
// by itself with the reason, whether or not another target is scoped.
func awsScopeCheck(id string, profile *core.HarnessProfile, targetsArg map[string]core.TargetTemplate, executor core.CommandExecutor) []DoctorCheck {
	if !profile.Enabled {
		return nil
	}
	checkID := doctorCheckID("harness.aws-scope", id)
	title := l10n.F("AWS credentials for profile %s", id)
	role := profile.AWS
	// Sessions run, without scoping; they are not refused.
	notAWSCheck := func(checkID, title string) DoctorCheck {
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F(
				"[profiles.%s.aws] names %s, but %s, so it has no effect. Sessions run without role-scoped credentials.",
				id, role.RoleARN, targets.CredentialsWithheldNotAWS.WhyARoleCannotApply(),
			),
			l10n.F(
				"Remove `[profiles.%s.aws]`, or configure the AWS credential chain for this profile.",
				id,
			),
		)
	}
	// The same question launch and the sync ask, per configured target. The
	// target's system decides which of the profile's variables count, so one
	// profile can use AWS on one target and not on another.
	usesAWS := len(targetsArg) == 0 && targets.UsesAWS(profile)
	var receiving []string
	type withheldTarget struct {
		id     string
		reason targets.CredentialsWithheld
	}
	var withheld []withheldTarget
	for _, targetID := range slices.Sorted(maps.Keys(targetsArg)) {
		template := targetsArg[targetID]
		// References resolved as the configuration was read, as a launch
		// resolves them.
		reason, refused := targets.CredentialsWithheldFor(profile, targets.SessionHostFromTargetTemplate(template), template.HostOS(), core.TargetTemplateEnvironment(template))
		usesAWS = usesAWS || !refused || reason != targets.CredentialsWithheldNotAWS
		if template.EnsureReady(targetID) != nil {
			// No session starts here until the reference that did not resolve
			// does, and it may name credentials. The target's own check reports it.
			continue
		}
		if !refused {
			receiving = append(receiving, targetID)
		} else {
			withheld = append(withheld, withheldTarget{targetID, reason})
		}
	}
	if !usesAWS {
		if role == nil {
			return nil
		}
		return []DoctorCheck{notAWSCheck(checkID, title)}
	}
	if role == nil {
		if len(receiving) == 0 {
			return nil
		}
		return []DoctorCheck{doctorCheckWarning(
			checkID,
			title,
			l10n.F(
				"Sessions on %s receive the controller host's own AWS credentials, unscoped: anything running in a session can use everything those credentials allow.",
				strings.Join(receiving, ", "),
			),
			l10n.F(
				"Create an IAM role for sessions that the host's AWS login may assume, and set `[profiles.%s.aws] role_arn = \"arn:aws:iam::<account>:role/<name>\"`. Sessions then receive short-lived credentials limited to that role.",
				id,
			),
		)}
	}
	var checks []DoctorCheck
	targetCheckID := func(targetID string) string { return doctorCheckID("harness.aws-scope.target", id, targetID) }
	targetTitle := func(targetIDs string) string {
		return l10n.F("AWS credentials for profile %s on target %s", id, targetIDs)
	}
	for _, entry := range withheld {
		if entry.reason == targets.CredentialsWithheldNotAWS {
			checks = append(checks, notAWSCheck(targetCheckID(entry.id), targetTitle(entry.id)))
			continue
		}
		checks = append(checks, doctorCheckWarning(
			targetCheckID(entry.id),
			targetTitle(entry.id),
			l10n.F(
				"[profiles.%s.aws] names %s, but it has no effect on sessions on target %s: %s.",
				id, role.RoleARN, entry.id, entry.reason.WhyARoleCannotApply(),
			),
			l10n.F("Check the AWS settings for profile %s and target %s.", id, entry.id),
		))
	}
	// Targets with the same login and role policy share one probe.
	type loginGroup struct {
		source  core.AwsCredentialSource
		targets []string
	}
	var logins []*loginGroup
	for _, targetID := range receiving {
		source, err := targets.SelectedSource(profile, targetsArg[targetID].HostOS())
		if err != nil {
			// The profile's Codex configuration, which every target shares.
			return append(checks, DoctorCheckFixable(
				checkID,
				title,
				l10n.F("The profile's AWS identity could not be selected: %s", strings.Join(core.ErrorChain(err), ": ")),
				l10n.T("Fix the profile's Codex configuration or AWS_PROFILE setting."),
			))
		}
		index := slices.IndexFunc(logins, func(login *loginGroup) bool {
			return login.source.Equal(&source)
		})
		if index < 0 {
			logins = append(logins, &loginGroup{source: source})
			index = len(logins) - 1
		}
		logins[index].targets = append(logins[index].targets, targetID)
	}
	for _, login := range logins {
		loginCheckID, loginTitle := checkID, title
		if len(logins) > 1 {
			loginCheckID, loginTitle = targetCheckID(login.targets[0]), targetTitle(strings.Join(login.targets, ", "))
		}
		checks = append(checks, awsRoleCheck(loginCheckID, loginTitle, role, &login.source, login.targets, executor))
	}
	return checks
}

// awsRoleCheck is whether the controller's AWS login in source can assume role
// for the sessions on receiving.
func awsRoleCheck(checkID, title string, role *core.AwsRoleConfig, source *core.AwsCredentialSource, receiving []string, executor core.CommandExecutor) DoctorCheck {
	credentials, err := targets.Probe(source, executor)
	if err == nil {
		detail := l10n.F(
			"The host's AWS login assumed %s for a probe session that exists only for this check, named like a real session (mj-<32 hex digits>); sessions on %s receive credentials limited to it.",
			role.RoleARN, strings.Join(receiving, ", "),
		)
		if millis, ok := credentials.ExpiresAtEpochMillis(); ok {
			if at, ok := harnessChronoMillisDisplay(millis); ok {
				detail = l10n.F("%s Those credentials last until %s.", detail, at)
			}
		}
		return doctorCheckReady(checkID, title, detail)
	}
	if errors.Is(err, targets.ErrAWSProfileMFA) {
		return awsProfileMFACheck(checkID, title)
	}
	awsProfile, ok := source.Environment["AWS_PROFILE"]
	if !ok {
		awsProfile = "default"
	}
	remediation := l10n.F(
		"Make the controller's AWS login (profile %s) able to assume the role: allow sts:AssumeRole on it, and name the login in the role's trust policy. Sessions on this profile are refused until then.",
		awsProfile,
	)
	if role.SourceIdentity {
		remediation = l10n.F(
			"Make the controller's AWS login (profile %s) able to assume the role: allow sts:AssumeRole on it, and name the login in the role's trust policy with sts:SetSourceIdentity allowed (source_identity is on). Sessions on this profile are refused until then.",
			awsProfile,
		)
	}
	return DoctorCheckFixable(
		checkID,
		title,
		strings.Join(core.ErrorChain(err), ": "),
		remediation,
	)
}

// harnessChronoMillisDisplay is chrono's `DateTime::<Utc>::from_timestamp_millis`
// followed by its Display: `2099-01-01 00:00:00 UTC`, with the fraction when
// the time has one. False when chrono's range (years -262143 to 262142)
// does not hold the instant.
func harnessChronoMillisDisplay(millis int64) (string, bool) {
	if millis < -8334601228800000 || millis > 8210266876799999 {
		return "", false
	}
	at := time.UnixMilli(millis).UTC()
	text := core.FormatChronoYear(at.Year()) + at.Format("-01-02 15:04:05")
	if nanos := at.Nanosecond(); nanos != 0 {
		text += fmt.Sprintf(".%03d", nanos/1_000_000)
	}
	return text + " UTC", true
}

// Login failures observed by the running daemon, even when a local file
// still exists and claims hours of lifetime.
func LoginChecks(failures map[string]string) []DoctorCheck {
	var checks []DoctorCheck
	for _, id := range slices.Sorted(maps.Keys(failures)) {
		checks = append(checks, DoctorCheckFixable(
			doctorCheckID("harness.login", id),
			l10n.F("Harness profile %s login", id),
			failures[id],
			l10n.F("Run `%s`. Interrupted authentication-failed work continues when the new login reaches its worker.", core.MjCommand("login --profile "+id)),
		))
	}
	return checks
}

// The readiness of one profile for sessions at site: its home, and whether it
// can authenticate.
// loginSites are the sites `mj login` judges a sign-in by (Config.SessionSites
// of the saved configuration).
func harnessProfileCheck(id string, profile *core.HarnessProfile, site core.SessionSite, loginSites []core.SessionSite, executor core.CommandExecutor, awsProbes map[core.SshHostOs]error) DoctorCheck {
	title := l10n.F("Harness profile %s", id)
	checkID := doctorCheckID("harness.profile", id)
	if !profile.Enabled {
		return doctorCheckReady(
			checkID,
			title,
			l10n.T("Profile is disabled; home and authentication checks were skipped."),
		)
	}
	// Rust's `Path::is_dir`: false for anything that cannot be inspected.
	if info, err := os.Stat(profile.Home); err != nil || !info.IsDir() {
		// A harness without a login never creates its home itself.
		var remediation string
		if profile.Kind == core.HarnessKindVibe {
			remediation = harnessLoginRemediation(id, profile, loginSites)
		} else if _, ok := profile.Kind.APIKeyVariable(); ok {
			remediation = l10n.F(
				"Create %s. It needs no login; it holds the profile's optional %s and, when DSH runs there, the key DSH saves.",
				profile.Home, profile.Kind.AgentInstructionsFile(),
			)
		} else {
			remediation = l10n.F(
				"%s If this profile should use an existing installation, select its home in Setup.",
				harnessLoginRemediation(id, profile, loginSites),
			)
		}
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("%s does not exist", profile.Home),
			remediation,
		)
	}
	if err := profile.EnsureReadyAt(id, site.LaunchSite); err != nil {
		return DoctorCheckFixable(
			checkID,
			title,
			strings.Join(core.ErrorChain(err), ": "),
			l10n.T("Make the change named above. Sessions on this profile are refused until then; the rest of Mjolnir keeps working."),
		)
	}
	// What the target's own environment selects is not the profile's to check.
	scheme := profile.AuthSchemeAt(nil, site.LaunchSite)
	if _, daemon := scheme.(core.AuthSchemeDaemon); daemon {
		if _, err := accounts.RiverModels(profile, nil, executor, loginSites...); err != nil {
			return DoctorCheckFixable(checkID, title, err.Error(), l10n.F("Check the profile and the River Pilot installation on the target. For a River account, run %s.", core.MjCommand("login --profile "+id)))
		}
		return doctorCheckReady(checkID, title, l10n.T("River Pilot lists the selected model. River Pilot checks provider access when running it."))
	}
	if check, ok := environmentAuthCheck(checkID, title, profile, site, scheme); ok {
		return check
	}
	if aws, chain := scheme.(core.AuthSchemeAws); chain {
		return awsHarnessAuthenticationCheck(id, profile, site.LaunchSite, aws, executor, awsProbes)
	}
	if cloud, ok := scheme.(core.AuthSchemeCloudProvider); ok {
		return doctorCheckWarning(
			checkID,
			title,
			l10n.F("%s is present. The profile's environment selects %s, and Mjolnir does not check its credentials.", profile.Home, cloud.Provider),
			l10n.F("Make sure the %s credentials work where this profile's sessions run. A Claude login is not used.", cloud.Provider),
		)
	}
	// OpenCode keeps its logins in its own database; a database it cannot
	// read is reported as itself, not as a missing login.
	if _, store := scheme.(core.AuthSchemeNativeLoginStore); store {
		if _, err := accounts.ProfileLogins(profile); err != nil {
			return DoctorCheckFixable(
				checkID,
				title,
				strings.Join(core.ErrorChain(err), ": "),
				l10n.T("Check that the OpenCode database is readable by this user. Sessions on this profile fail to start until it is."),
			)
		}
	}
	if !accounts.ClaudeTokenSupplied(id, profile, site.LaunchSite) && !accounts.HarnessIsAuthenticatedWithExecutor(profile, site.LaunchSite, executor) {
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("No usable authentication was detected for %s", profile.Home),
			harnessLoginRemediation(id, profile, loginSites),
		)
	}
	environmentLogins := profile.OpencodeEnvironmentLogins(site.LaunchSite)
	if len(environmentLogins) != 0 {
		return doctorCheckReady(
			checkID,
			title,
			l10n.F("%s is present and authentication is available; provider keys from the environment: %s", profile.Home, strings.Join(environmentLogins, ", ")),
		)
	}
	return doctorCheckReady(
		checkID,
		title,
		l10n.F("%s is present and authentication is available", profile.Home),
	)
}

func awsHarnessAuthenticationCheck(id string, profile *core.HarnessProfile, site core.LaunchSite, scheme core.AuthSchemeAws, executor core.CommandExecutor, awsProbes map[core.SshHostOs]error) DoctorCheck {
	checkID := doctorCheckID("harness.profile", id)
	title := l10n.F("Harness profile %s", id)
	if profile.SuppliesAPIKey(scheme.APIKey, site) {
		return doctorCheckReady(checkID, title, l10n.F("An API key for %s is available.", scheme.Provider))
	}
	// Only the system changes how the probe reads this profile's environment.
	err, probed := awsProbes[site.OS]
	if !probed {
		err = targets.ProbeAWSIdentity(profile, site.OS, executor)
		awsProbes[site.OS] = err
	}
	if err != nil {
		if errors.Is(err, targets.ErrAWSProfileMFA) {
			return awsProfileMFACheck(checkID, title)
		}
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.T("The AWS credential chain could not be verified."),
			l10n.T("Configure AWS credentials for this profile's AWS_PROFILE, renew its SSO login with `aws sso login --profile <AWS_PROFILE>`, or supply an authorized AWS role. Native harness login is not required."),
		)
	}
	return doctorCheckReady(
		checkID,
		title,
		l10n.T("The AWS credential chain is available; model access is checked by the harness."),
	)
}

func awsProfileMFACheck(checkID, title string) DoctorCheck {
	return DoctorCheckFixable(checkID, title,
		l10n.T("The AWS credential chain could not be verified."),
		l10n.Current().Reason(targets.ErrAWSProfileMFA),
	)
}

// One sentence saying what a profile is: its harness, where its quota comes
// from, and whether sub-agents may use it. Quota ranking and
// delegation both depend on these, and none of them shows in the profile's
// own table in config.toml.
func profileSummary(profile *core.HarnessProfile) string {
	if profile.Kind == core.HarnessKindRiver {
		return l10n.T("River Pilot uses its own login and does not report quota.")
	}
	delegation := l10n.T("disabled, so sub-agents do not use it")
	if profile.Enabled {
		delegation = l10n.T("sub-agents may use it")
	}
	return l10n.F("%s; %s; %s.", profile.Kind.DisplayName(), profileQuotaSource(profile), delegation)
}

// Where a profile's quota report comes from, in the terms the quota refresh
// uses: a Codex profile reads ChatGPT's quota only through Codex's own
// OpenAI login.
func profileQuotaSource(profile *core.HarnessProfile) string {
	switch scheme := profile.AuthScheme().(type) {
	case core.AuthSchemeAws:
		return l10n.F("%s usage billing", scheme.Provider)
	case core.AuthSchemeCloudProvider:
		return l10n.F("%s usage billing", scheme.Provider)
	default:
	}
	switch profile.Kind {
	case core.HarnessKindClaude:
		return l10n.T("Claude subscription quota")
	case core.HarnessKindVibe:
		return l10n.T("Mistral API key")
	case core.HarnessKindMcode:
		return l10n.T("M Plan usage API")
	case core.HarnessKindCodex:
		switch source := core.CodexQuotaSourceOfProfile(*profile).(type) {
		case core.CodexQuotaSourceChatGptLogin:
			return l10n.T("ChatGPT subscription quota")
		case core.CodexQuotaSourceProvider:
			if accounts.ServesQuota(source.Value.Host) {
				return l10n.F("quota from %s", source.Value.Host)
			}
			return l10n.F(
				"pay-per-use through %s, counted as 100%% left when choosing a sub-agent's profile",
				source.Value.Host,
			)
		case core.CodexQuotaSourceUsagePriced:
			return l10n.F(
				"no quota for provider %s, counted as 100%% left when choosing a sub-agent's profile",
				core.RustDebugString(source.Provider),
			)
		case core.CodexQuotaSourceUnreadable:
			return l10n.F("its Codex config.toml could not be read (%s)", source.Value)
		}
		panic("unclassified Codex quota source")
	default:
		return l10n.F("quota as %s reports it", profile.Kind.DisplayName())
	}
}

// The secrets file's permissions, and credentials written into `config.toml`
// as plain text that belong in it instead.
//
// `config.toml` is copied into isolated instances, pasted into bug reports,
// and read by agents diagnosing a setup, so a credential in it travels with
// it. `secrets.toml` beside it is read only when a reference names one of
// its entries and is never copied with the configuration.
func secretChecks(config, runtimes configStatus, configPath string) []DoctorCheck {
	var checks []DoctorCheck
	secrets := core.SecretsPathBeside(configPath)
	// Rust's `Path::exists`: false for anything that cannot be inspected.
	if _, err := os.Stat(secrets); err == nil {
		title := l10n.T("Secrets file")
		problem, found, err := core.SecretsPermissionProblem(secrets)
		switch {
		case err != nil:
			checks = append(checks, doctorCheckWarning(
				"secrets.file",
				title,
				strings.Join(core.ErrorChain(err), ": "),
				l10n.T("Make the file readable by the user running Mjolnir."),
			))
		case found:
			fix := l10n.F("Run `chmod 600 %s`.", secrets)
			if runtime.GOOS == "windows" {
				fix = l10n.F("In Advanced Security Settings for %s, make your account the owner, disable inheritance and grant access only to your account.", secrets)
			}
			checks = append(checks, doctorCheckWarning("secrets.file", title, problem, fix))
		default:
			checks = append(checks, doctorCheckReady(
				"secrets.file",
				title,
				l10n.F("%s is readable only by its owner", secrets),
			))
		}
	}
	cfg, gap := harnessStatusConfig(config)
	if gap != nil {
		return checks
	}
	// A profile's own references are reported with the rest of its
	// readiness, in its harness check.
	for _, id := range sortedTargetIDs(runtimes.Value) {
		if err := runtimes.Value.Targets[id].EnsureReady(id); err != nil {
			checks = append(checks, DoctorCheckFixable(
				doctorCheckID("targets.environment", id),
				l10n.F("Target %s environment", id),
				strings.Join(core.ErrorChain(err), ": "),
				l10n.T("Make the change named above. Sessions on this target are refused until then."),
			))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(cfg.Profiles)) {
		profile := cfg.Profiles[id]
		if check, ok := plainTextCredentialCheck(doctorCheckID("profiles.secrets", id), fmt.Sprintf("profiles.%s", id), &profile.Environment, secrets); ok {
			checks = append(checks, check)
		}
	}
	// Plaintext credentials remain on disk even for switched-off runtimes.
	for _, id := range sortedTargetIDs(cfg) {
		container := cfg.Targets[id].Container()
		if container == nil {
			continue
		}
		if check, ok := plainTextCredentialCheck(doctorCheckID("targets.secrets", id), fmt.Sprintf("targets.%s", id), &container.Environment, secrets); ok {
			checks = append(checks, check)
		}
	}
	return checks
}

// A warning naming each literal environment value under `owner` whose
// variable name suggests a credential.
func plainTextCredentialCheck(checkID, owner string, environment *core.Environment, secrets string) (DoctorCheck, bool) {
	sources := environment.Sources()
	var names []string
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		if !sources[name].IsReference() && core.LooksLikeCredential(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return DoctorCheck{}, false
	}
	example := names[0]
	return doctorCheckWarning(
		checkID,
		l10n.T("Credentials in config.toml"),
		l10n.F(
			"[%s.environment] holds %s as plain text; config.toml is copied into isolated instances and read as ordinary configuration",
			owner, strings.Join(names, ", "),
		),
		l10n.F(
			"Move each value into %s as `%s = \"...\"` (mode 600) and refer to it as `%s = { from_secret = \"%s\" }`, or use `{ from_env = \"%s\" }` to read the daemon's environment.",
			secrets, example, example, example, example,
		),
	), true
}

// Report the shared sub-agent limit and enabled-profile behavior.
func subagentPolicyChecks(config configStatus) []DoctorCheck {
	cfg, gap := harnessStatusConfig(config)
	if gap != nil {
		return nil
	}
	return []DoctorCheck{subagentPolicyCheck(cfg)}
}

// How many sub-agents a session may start, and on which profiles. Whether a
// given session uses Mjolnir sub-agents at all is a per-session choice, not
// a global policy, so this check only describes the shared limits.
func subagentPolicyCheck(config *core.Config) DoctorCheck {
	detail := l10n.F(
		"Claude, Codex, DSH, and OpenCode sessions may opt in, up to %d sub-agents at once per session. Sub-agents may use any enabled profile that offers the configured model and effort.",
		config.Subagents.MaxConcurrent,
	)
	return doctorCheckReady("subagents.policy", l10n.T("Sub-agent policy"), detail)
}

// Point an unauthenticated profile at `mj login`, which already knows how to
// sign each harness in.
//
// The program and arguments below are named only for the reader's benefit;
// the actual `mj login` path prefers ACP and uses this CLI command as its
// fallback, so this text should mention both rather than claim only one.
//
// It asks LoginCommand about loginSites, the sites `mj login` asks about, so
// it recommends a sign-in exactly when `mj login` would run one.
func harnessLoginRemediation(id string, profile *core.HarnessProfile, loginSites []core.SessionSite) string {
	if profile.Kind == core.HarnessKindVibe {
		return l10n.F("Run `%s` to sign in to Mistral and save a key in the profile home.", core.MjCommand("login --profile "+id))
	}
	program, arguments, err := core.LoginCommand(profile, loginSites)
	if err != nil {
		// An API-key profile has no login to recommend; say what is missing
		// instead. The authentication gate normally passes such a profile, so
		// this text appears only when its configuration file is absent.
		return l10n.F("%s Check %s.", core.ErrorChain(err)[0], profile.Home)
	}
	login := l10n.F(
		"Run `%s`; it signs in through the harness's ACP flow or its CLI (`%s %s` against %s).",
		core.MjCommand("login --profile "+id), program, strings.Join(arguments, " "), profile.Home,
	)
	if profile.Kind == core.HarnessKindOpenCode {
		return l10n.F(
			"%s Or export a provider key OpenCode reads, such as DEEPSEEK_API_KEY, and run `%s`.",
			login, core.MjCommand("daemon restart"),
		)
	}
	return login
}

// Host Podman prerequisites, then one image check per `local-podman` target.
//
// The image checks run only after the host preflight passes, because a broken
// Podman installation already reports its own actionable check.
func podmanChecks(config configStatus, executor core.CommandExecutor, smoke bool, platform *targets.ApplePlatform) []DoctorCheck {
	cfg, gap := harnessStatusConfig(config)
	var effective configStatus
	var local core.Config
	explicit := false
	if gap != nil {
		effective = harnessStatusOf(nil, gap)
	} else {
		local = cfg.WithLocalTargets()
		effective = harnessStatusOf(&local, nil)
		for _, entry := range localPodmanTargets(&local) {
			if !local.IsDefaultTarget(entry.V0) {
				explicit = true
				break
			}
		}
	}
	preflight := builtinTargetAvailability(
		podmanCheck(effective, executor, platform),
		explicit,
		"Podman",
		"podman",
	)
	preflightPassed := preflight.Status == CheckStatusReady
	checks := []DoctorCheck{preflight}
	if preflightPassed {
		for _, entry := range podmanImageChecks(effective, executor, smoke) {
			checks = append(checks, builtinImageCheck(local.IsDefaultTarget(entry.V0), entry.V0, entry.V1, smoke))
		}
	}
	return checks
}

// An image check for a standard local target the user never configured.
// The dashboard downloads that image itself when it starts, so a missing
// image is a warning rather than a fault.
func builtinImageCheck(builtin bool, targetID string, check DoctorCheck, smoke bool) DoctorCheck {
	// A requested smoke test that fails is a runtime fault, not a missing
	// image the dashboard would download (#1152).
	if smoke || !builtin || check.Status != CheckStatusFixable {
		return check
	}
	remediation := ""
	if check.Remediation != nil {
		remediation = *check.Remediation
	}
	return doctorCheckWarning(
		check.ID,
		check.Title,
		l10n.F(
			"%s (built-in `%s` target; the dashboard downloads its image when it starts)",
			check.Detail, targetID,
		),
		remediation,
	)
}

// Doctor checks the same target set the dashboard lists: the configured
// targets plus the standard local ones [`Config::with_local_targets`]
// supplies whether or not their engine is installed. A standard target whose
// engine is missing or not running is reported as unavailable, as the
// dashboard's Targets pane marks it, rather than as a fault to fix: nobody
// asked for it. A target the user configured keeps the fixable result; a
// block that only repeats a standard target does not count as configured
// (core.Config.IsDefaultTarget).
func builtinTargetAvailability(check DoctorCheck, explicit bool, engine string, targetID string) DoctorCheck {
	if explicit || check.Status != CheckStatusFixable {
		return check
	}
	return doctorCheckUnsupported(
		check.ID,
		check.Title,
		l10n.F(
			"%s is not available and no configured target uses it, so the built-in `%s` target is marked unavailable, which does not fail the check: %s",
			engine, targetID, check.Detail,
		),
	)
}

func podmanCheck(config configStatus, executor core.CommandExecutor, platform *targets.ApplePlatform) DoctorCheck {
	cfg, gap := harnessStatusConfig(config)
	title := l10n.T("Rootless Podman")
	if gap != nil {
		if newer, ok := gap.(configGapNewerVersion); ok {
			return newerConfigSkip("runtime.podman", title, newer.value)
		}
		return doctorCheckUnsupported(
			"runtime.podman",
			title,
			l10n.F("Podman prerequisites cannot be evaluated until %s.", configGapAwaited(gap)),
		)
	}
	if platform.Kind != targets.ApplePlatformMacos && len(localPodmanTargets(cfg)) == 0 {
		return doctorCheckUnsupported(
			"runtime.podman",
			title,
			l10n.T("No local-podman target is configured."),
		)
	}
	return LocalPodmanRuntimeCheck(executor, platform)
}

// Probe the local rootless Podman prerequisites and phrase the result as a
// doctor check.
//
// This is the single source of truth for Podman availability wording and
// remediation. Settings runtime discovery calls it directly so its runtime
// list reports the same detail and fix that `mj doctor` would.
func LocalPodmanRuntimeCheck(executor core.CommandExecutor, platform *targets.ApplePlatform) DoctorCheck {
	if platform.Kind == targets.ApplePlatformMacos {
		return doctorCheckUnsupported(
			"runtime.podman",
			l10n.T("Podman"),
			l10n.T(targets.PodmanUnsupportedOnMacosMessage),
		)
	}
	title := l10n.T("Rootless Podman")
	windows := platform.Kind == targets.ApplePlatformOther && platform.Other == "windows"
	if platform.Kind != targets.ApplePlatformLinux && !windows {
		return doctorCheckUnsupported(
			"runtime.podman",
			title,
			l10n.T("Mjolnir's local Podman target requires Linux or WSL2."),
		)
	}
	preflight, err := targets.VerifyLocalPodman(executor)
	switch {
	case err != nil:
		return DoctorCheckFixable(
			"runtime.podman",
			title,
			podmanFailureDetail(err),
			podmanRemediation(err),
		)
	case len(preflight.Warnings) != 0:
		return doctorCheckWarning(
			"runtime.podman",
			title,
			l10n.F(
				"Podman %s has a valid rootless UID map. %s",
				preflight.Version, preflightWarningDetails(preflight.Warnings),
			),
			preflightWarningRemediations(preflight.Warnings),
		)
	default:
		return doctorCheckReady(
			"runtime.podman",
			title,
			l10n.F("Podman %s has a valid rootless UID map.", preflight.Version),
		)
	}
}

// The `local-podman` runtimes a session can use, in id order. One the user
// switched off is left out: it neither makes Podman a configured engine nor
// needs its image (#2901).
func localPodmanTargets(config *core.Config) []struct {
	V0 string
	V1 *core.ContainerTemplate
} {
	var found []struct {
		V0 string
		V1 *core.ContainerTemplate
	}
	for id, target := range config.EnabledTargets() {
		if template, ok := target.(core.TargetTemplateLocalPodman); ok {
			container := template.ContainerTemplate
			found = append(found, struct {
				V0 string
				V1 *core.ContainerTemplate
			}{id, &container})
		}
	}
	return found
}

func podmanImageChecks(config configStatus, executor core.CommandExecutor, smoke bool) []struct {
	V0 string
	V1 DoctorCheck
} {
	cfg, gap := harnessStatusConfig(config)
	if gap != nil {
		return nil
	}
	var checks []struct {
		V0 string
		V1 DoctorCheck
	}
	for _, entry := range localPodmanTargets(cfg) {
		checks = append(checks, struct {
			V0 string
			V1 DoctorCheck
		}{entry.V0, podmanImageCheck(entry.V0, entry.V1.Image, executor, smoke)})
	}
	return checks
}

func podmanImageCheck(id string, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	checkID := doctorCheckID("runtime.podman.image", id)
	title := l10n.F("Podman image for target %s", id)
	if smoke {
		target := core.TargetsTargetTemplate{
			Kind: core.TargetsTargetTemplateLocalPodman,
			Container: &core.TargetsContainerTemplate{
				Image:        image,
				PullPolicy:   core.ImagePullPolicyAuto,
				ExtraRunArgs: []string{},
			},
		}
		if _, err := targets.RunSetupSmokeTest(&target, doctorSmokeID(), executor); err != nil {
			return DoctorCheckFixable(
				checkID,
				title,
				l10n.F(
					"Disposable run/exec/remove smoke test failed for image %s: %s",
					image, strings.Join(core.ErrorChain(err), ": "),
				),
				l10n.F("Fix the configured image or Podman runtime, then run `%s` again.", doctorSmokeCommand()),
			)
		}
		return doctorCheckReady(
			checkID,
			title,
			l10n.F("Disposable run/exec/remove smoke test passed for image %s.", image),
		)
	}

	command := core.NewCommandSpec("podman", []string{"image", "inspect", image}).
		WithPurpose("check Podman image presence")
	output, err := executor.Execute(&command)
	switch {
	case err != nil:
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F(
				"Could not check whether image %s is present in local Podman storage: %s",
				image, core.ErrorChain(err)[0],
			),
			missingImageRemediation(image),
		)
	case output.Status == 0:
		return doctorCheckReady(
			checkID,
			title,
			withSentence(
				l10n.F("Image %s is present in local Podman storage.", image),
				imageWorkerSummary(output.Stdout),
			),
		)
	default:
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("Image %s is not present in local Podman storage.", image),
			missingImageRemediation(image),
		)
	}
}

// withSentence is first followed by second, or first alone when there is no
// second.
func withSentence(first string, second string) string {
	if second == "" {
		return first
	}
	return first + " " + second
}

// What an image's inspection says about the worker baked into it, as a
// sentence to append, or nothing when the inspection cannot be read.
// Sessions decide by asking the worker itself; this reads the label the
// image build verified against it.
func imageWorkerSummary(inspection []byte) string {
	// `serde_json::from_slice::<Vec<Value>>` fails for anything but an array.
	images, ok := harnessJSONArray(inspection)
	if !ok || len(images) == 0 {
		return ""
	}
	build, found := workerstaging.ImageWorkerLabel(inspection)
	switch {
	case !found:
		return l10n.T("It carries no Mjolnir worker, so sessions install the host worker.")
	case build == core.WorkerBuildID() && core.ReleaseImageCarriesWorker():
		return l10n.F(
			"It carries this Mjolnir's worker (build %s), which sessions run directly.",
			build,
		)
	case build == core.WorkerBuildID():
		// A development build's identity covers committed inputs only, so it
		// prefers the worker it was built with (see `WorkerInstall::for_target`).
		return l10n.F(
			"It carries worker build %s, which this development build runs only when it has no worker of its own.",
			build,
		)
	default:
		return l10n.F(
			"It carries worker build %s, not this Mjolnir's %s, so sessions install the host worker.",
			build, core.WorkerBuildID(),
		)
	}
}

func missingImageRemediation(image string) string {
	return l10n.F(
		"Pull it with `podman pull %s` or run `%s` to verify the full pull-and-run path.",
		image, doctorSmokeCommand(),
	)
}

// Host Docker prerequisites, then one image check per `local-docker` target.
func dockerChecks(config configStatus, executor core.CommandExecutor, smoke bool) []DoctorCheck {
	cfg, gap := harnessStatusConfig(config)
	if gap != nil {
		if newer, ok := gap.(configGapNewerVersion); ok {
			return []DoctorCheck{newerConfigSkip("runtime.docker", l10n.T("Docker"), newer.value)}
		}
		return []DoctorCheck{doctorCheckUnsupported(
			"runtime.docker",
			l10n.T("Docker"),
			l10n.F("Docker prerequisites cannot be evaluated until %s.", configGapAwaited(gap)),
		)}
	}
	effective := cfg.WithLocalTargets()
	dockerTargets := localDockerTargets(&effective)
	explicit := false
	for _, entry := range dockerTargets {
		if !effective.IsDefaultTarget(entry.V0) {
			explicit = true
			break
		}
	}
	if len(dockerTargets) == 0 {
		return []DoctorCheck{doctorCheckUnsupported(
			"runtime.docker",
			l10n.T("Docker"),
			l10n.T("No local-docker target is configured."),
		)}
	}
	preflight := builtinTargetAvailability(
		LocalDockerRuntimeCheck(executor),
		explicit,
		"Docker",
		"docker",
	)
	if preflight.Status != CheckStatusReady && preflight.Status != CheckStatusWarning {
		return []DoctorCheck{preflight}
	}
	checks := []DoctorCheck{preflight}
	for _, entry := range dockerTargets {
		checks = append(checks, builtinImageCheck(
			effective.IsDefaultTarget(entry.V0),
			entry.V0,
			dockerImageCheck(entry.V0, entry.V1.Image, executor, smoke),
			smoke,
		))
	}
	return checks
}

func LocalDockerRuntimeCheck(executor core.CommandExecutor) DoctorCheck {
	preflight, err := targets.VerifyLocalDocker(executor)
	if err != nil {
		var problem targets.DockerUnavailable
		if errors.As(err, &problem) {
			return DoctorCheckFixable(
				"runtime.docker",
				l10n.T("Docker"),
				problem.Error(),
				problem.Remediation(),
			)
		}
		return DoctorCheckFixable(
			"runtime.docker",
			l10n.T("Docker"),
			strings.Join(core.ErrorChain(err), ": "),
			l10n.T("Install and start Docker, then make sure `docker info` succeeds as the user running mj."),
		)
	}
	check := doctorCheckReady(
		"runtime.docker",
		l10n.T("Docker"),
		l10n.F("Docker %s is connected to a Linux daemon.", preflight.Version),
	)
	return check.withPreflightWarnings(preflight.Warnings)
}

// The `local-docker` runtimes a session can use, in id order, as
// localPodmanTargets.
func localDockerTargets(config *core.Config) []struct {
	V0 string
	V1 *core.ContainerTemplate
} {
	var found []struct {
		V0 string
		V1 *core.ContainerTemplate
	}
	for id, target := range config.EnabledTargets() {
		if template, ok := target.(core.TargetTemplateLocalDocker); ok {
			container := template.ContainerTemplate
			found = append(found, struct {
				V0 string
				V1 *core.ContainerTemplate
			}{id, &container})
		}
	}
	return found
}

func dockerImageCheck(id string, image string, executor core.CommandExecutor, smoke bool) DoctorCheck {
	checkID := doctorCheckID("runtime.docker.image", id)
	title := l10n.F("Docker image for target %s", id)
	if smoke {
		target := core.TargetsTargetTemplate{
			Kind: core.TargetsTargetTemplateLocalDocker,
			Container: &core.TargetsContainerTemplate{
				Image:        image,
				PullPolicy:   core.ImagePullPolicyAuto,
				ExtraRunArgs: []string{},
			},
		}
		mode, err := targets.RunSetupSmokeTest(&target, doctorSmokeID(), executor)
		if err != nil {
			return DoctorCheckFixable(
				checkID,
				title,
				l10n.F(
					"Disposable run/exec/remove smoke test failed for image %s: %s",
					image, strings.Join(core.ErrorChain(err), ": "),
				),
				l10n.F("Fix the configured image or Docker runtime, then run `%s` again.", doctorSmokeCommand()),
			)
		}
		if mode != nil && mode.ReadOnly {
			return doctorCheckReady(
				checkID,
				title,
				l10n.F(
					"Disposable run/exec/remove and read-only attachment smoke test passed for image %s. %s.",
					image, mode.Reason,
				),
			)
		}
		return doctorCheckReady(
			checkID,
			title,
			l10n.F(
				"Disposable run/exec/remove and OverlayFS attachment smoke test passed for image %s.",
				image,
			),
		)
	}
	command := core.NewCommandSpec("docker", []string{"image", "inspect", image}).
		WithPurpose("check Docker image presence")
	output, err := executor.Execute(&command)
	switch {
	case err != nil:
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("Could not inspect Docker image %s: %s", image, core.ErrorChain(err)[0]),
			l10n.F("Make sure `docker info` succeeds, then run `docker pull %s`.", image),
		)
	case output.Status == 0:
		return doctorCheckReady(
			checkID,
			title,
			withSentence(l10n.F("Image %s is present in Docker storage.", image), imageWorkerSummary(output.Stdout)),
		)
	default:
		return DoctorCheckFixable(
			checkID,
			title,
			l10n.F("Image %s is not present in Docker storage.", image),
			l10n.F("Pull it with `docker pull %s`, or run `%s`.", image, doctorSmokeCommand()),
		)
	}
}

// harnessStatusConfig splits a configStatus into the configuration, or the
// gap that explains why there is none (a configStatus's Err is always a
// [configGap]). Exactly one is non-nil.
func harnessStatusConfig(status configStatus) (*core.Config, configGap) {
	if status.Err != nil {
		gap, ok := status.Err.(configGap)
		if !ok {
			panic(fmt.Sprintf("a configStatus error must be a configGap: %T", status.Err))
		}
		return nil, gap
	}
	return status.Value, nil
}

// harnessStatusOf is the configStatus holding config, or gap when gap is
// not nil.
func harnessStatusOf(config *core.Config, gap configGap) configStatus {
	if gap != nil {
		return configStatus{Err: gap}
	}
	return configStatus{Value: config}
}

// harnessJSONArray reports whether inspection is a JSON array, as
// `serde_json::from_slice::<Vec<Value>>` accepts it, with its elements.
func harnessJSONArray(inspection []byte) ([]json.RawMessage, bool) {
	var images []json.RawMessage
	if err := json.Unmarshal(inspection, &images); err != nil {
		return nil, false
	}
	return images, true
}
