package setup

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Configuration IDs may contain '.' (core.ValidateID), so no configured
// profile, target or bundle may give a check the ID of another check in the
// same run (#2818).
func TestDoctorCheckIDsStayDistinctWhenConfigurationIDsContainDots(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	defaults := core.DefaultConfig()
	disabled := func(id string) []DoctorCheck {
		profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
		profile.Enabled = false
		sites := defaults.SessionSites(profile.Kind)
		return harnessProfileChecks(id, &profile, sites, sites, alwaysFailingExecutor())
	}
	enabled := func(ids ...string) *core.Config {
		config := core.DefaultConfig()
		for _, id := range ids {
			config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
		}
		return &config
	}
	// A profile whose token only Windows reads gets a per-target warning for
	// its POSIX target (as in TestDoctorAcceptsAClaudeTokenWhereALaunchSuppliesIt).
	perTarget := func(id string) []DoctorCheck {
		profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
		profile.Environment = core.EnvironmentFromMap(map[string]string{"Claude_Code_OAuth_Token": "token"})
		config := core.DefaultConfig()
		config.Targets = map[string]core.TargetTemplate{
			"podman": core.TargetTemplateLocalPodman{},
			"winbox": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "winbox.test", Os: core.SshHostOsWindows}},
		}
		config.DisabledTargets = map[string]struct{}{"localhost": {}, "docker": {}, "apple-container": {}}
		sites := config.SessionSites(profile.Kind)
		return harnessProfileChecks(id, &profile, sites, sites, alwaysFailingExecutor())
	}
	bundles := func(entries ...[2]string) *core.Config {
		config := core.DefaultConfig()
		config.Images.Bundles = map[string]map[string]string{}
		platform := "linux/amd64"
		for _, entry := range entries {
			target, bundle := entry[0], entry[1]
			template := container("registry.example.test/base:1")
			template.Platform = &platform
			config.Targets[target] = core.TargetTemplateLocalPodman{ContainerTemplate: template}
			config.Bundles[bundle] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{}}
			config.Images.Bundles[bundle] = map[string]string{platform: "registry.example.test/" + bundle + ":1"}
		}
		return &config
	}
	ssh := core.SshTarget{Destination: "dev@example.test", SSHArgs: []string{}}
	for _, tc := range []struct {
		name   string
		checks func() []DoctorCheck
	}{
		{"a profile named like the global catalogue check", func() []DoctorCheck {
			return append(disabled("catalog"), CatalogChecks(enabled("claude"), CatalogsNotChecked{Value: "no daemon"})...)
		}},
		{"a profile named like the discovery check", func() []DoctorCheck {
			return append(disabled("discovery"), harnessDiscoveryCheckFrom(nil, true, "Ctrl-S"))
		}},
		{"a profile named like another profile's login check", func() []DoctorCheck {
			return append(disabled("a.login"), LoginChecks(map[string]string{"a": "expired"})...)
		}},
		{"a profile named like another profile's catalogue check", func() []DoctorCheck {
			return append(disabled("a.catalog"), CatalogChecks(enabled("a"), CatalogsRead{})...)
		}},
		{"a profile named like another profile's per-target check", func() []DoctorCheck {
			return append(disabled("claude.targets.podman"), perTarget("claude")...)
		}},
		{"an SSH target named like the container worker check", func() []DoctorCheck {
			config := core.DefaultConfig()
			config.Targets = map[string]core.TargetTemplate{
				"containers": core.TargetTemplateSshBare{SSH: sshConnection()},
			}
			status := configStatus{Value: &config}
			return append(workerBinaryChecks(status), sshBareWorkerChecks(status, newSSHReachability(alwaysFailingExecutor()), alwaysFailingExecutor())...)
		}},
		{"targets and bundles whose IDs join to the same text", func() []DoctorCheck {
			return workerBinaryChecks(configStatus{Value: bundles([2]string{"a", "b.c"}, [2]string{"a.b", "c"})})
		}},
		{"worker architectures differing by a space or hyphen", func() []DoctorCheck {
			t.Setenv("MJ_DATA_DIR", t.TempDir())
			config := core.DefaultConfig()
			for id, platform := range map[string]string{"a": "linux/foo bar", "b": "linux/foo-bar"} {
				config.Targets[id] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Platform: &platform}}
			}
			return workerFreshnessChecks(configStatus{Value: &config})
		}},
		{"an unresolved target named like the local build cache host", func() []DoctorCheck {
			config := core.DefaultConfig()
			identity := "~other/id"
			config.Targets = map[string]core.TargetTemplate{
				"local": core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "example.test", IdentityFile: &identity}},
				"box":   core.TargetTemplateLocalPodman{},
			}
			return buildCacheChecks(configStatus{Value: &config}, newSSHReachability(alwaysFailingExecutor()), alwaysFailingExecutor())
		}},
		{"an SSH Podman target named like another's host limits check", func() []DoctorCheck {
			runtime, _ := sshPodmanCheck("x.limits", &ssh, "ubuntu:24.04", newSSHReachability(alwaysFailingExecutor()), alwaysFailingExecutor(), false)
			return []DoctorCheck{runtime, sshPodmanLimitsCheck("x", &ssh, alwaysFailingExecutor())}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := map[string]bool{}
			for _, check := range tc.checks() {
				if seen[check.ID] {
					t.Errorf("two checks share the ID %q", check.ID)
				}
				seen[check.ID] = true
			}
		})
	}
}

func TestWelcomeErrorsKeepsProfileNamedDiscovery(t *testing.T) {
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	config := core.DefaultConfig()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	sites := config.SessionSites(profile.Kind)
	checks := harnessProfileChecks("discovery", &profile, sites, sites, alwaysFailingExecutor())
	checks = append(checks, DoctorCheckFixable("harness.discovery", "Discovery", "missing", "discover"))
	if got := WelcomeErrors(checks); len(got) != 1 || !strings.Contains(got[0], "discovery") {
		t.Fatalf("expected only the profile error, got %v from %+v", got, checks)
	}
}
