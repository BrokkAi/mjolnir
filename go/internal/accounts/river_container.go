package accounts

import (
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// riverContainerCommand uses the selected engine for discovery, login and
// probes. Only login receives a terminal. The rest need clean stdout.
// Never put the profile's environment (which can contain secrets) in argv.
func riverContainerCommand(profile *core.HarnessProfile, r core.RiverContainer, sites []core.SessionSite, model *string, args ...string) (core.CommandSpec, error) {
	host, image, err := r.Site(sites)
	if err != nil {
		return core.CommandSpec{}, err
	}
	engine := host.Engine()
	mounts, err := r.RunArgs(engine)
	if err != nil {
		return core.CommandSpec{}, err
	}
	env := configuredLoginEnvironment(profile)
	r.Environment(env)
	if model != nil {
		env["RIVER_ACP_MODEL"] = *model
	}
	cmd := []string{engine, "run", "--rm"}
	login := slices.Equal(args, []string{"login"})
	if login || len(args) == 0 {
		cmd = append(cmd, "-i")
	}
	if login {
		cmd = append(cmd, "-t")
	}
	cmd = append(cmd, "--user", "0:0")
	if image.Platform != nil {
		cmd = append(cmd, "--platform", *image.Platform)
	}
	policy := image.PullPolicy.AtLaunch(image.Image)
	if engine == "docker" && policy == core.ImagePullPolicyNewer {
		policy = core.ImagePullPolicyAlways
	}
	cmd = append(cmd, "--pull="+policy.PodmanValue())
	cmd = append(cmd, mounts...)
	for _, key := range []string{"RIVER_ACP_BINARY", "RIVER_PILOT_HOME", "RIVER_ACP_DAEMON_MODE", "RIVER_ACP_MODEL", "RIVER_ACP_TARGET", "RIVER_ACP_PROMOTION_ONLY"} {
		if value := env[key]; value != "" {
			cmd = append(cmd, "--env", key+"="+value)
		}
	}
	adapter := env["MJ_RIVER_ACP"]
	if adapter == "" {
		adapter = "river-acp"
	}
	cmd = append(cmd, "--entrypoint", adapter, image.Image)
	cmd = append(cmd, args...)
	spec := host.Command(cmd, "run river-acp on the profile's container target")
	if login && host.SSH != nil {
		spec.Args = append([]string{"-tt"}, spec.Args...)
	}
	spec.SensitiveOutput = true
	return spec, nil
}
