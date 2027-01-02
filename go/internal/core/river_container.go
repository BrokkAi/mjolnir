package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
)

// A container profile names one engine and one persistent volume. Neither
// the controller's profile nor a worker checkpoint owns the volume.
type RiverContainer struct {
	Target, Volume  string
	Adapter, Daemon string
}

func (h HarnessProfile) RiverContainer() (RiverContainer, bool, error) {
	if h.Kind != HarnessKindRiver {
		return RiverContainer{}, false, nil
	}
	if h.Environment.Sources()["MJ_RIVER_TARGET"] == nil && h.Environment.Sources()["MJ_RIVER_VOLUME"] == nil {
		return RiverContainer{}, false, nil
	}
	get := func(k string) string { v, _ := h.Environment.Sources()[k].(EnvironmentValueLiteral); return v.Value }
	r := RiverContainer{Target: get("MJ_RIVER_TARGET"), Volume: get("MJ_RIVER_VOLUME"), Adapter: get("MJ_RIVER_ACP"), Daemon: get("RIVER_ACP_BINARY")}
	for _, key := range []string{"MJ_RIVER_TARGET", "MJ_RIVER_VOLUME", "MJ_RIVER_ACP", "RIVER_ACP_BINARY", "RIVER_ACP_MODEL", "RIVER_ACP_TARGET", "RIVER_ACP_PROMOTION_ONLY"} {
		if v := h.Environment.Sources()[key]; v != nil {
			if _, ok := v.(EnvironmentValueLiteral); !ok {
				return r, true, fmt.Errorf("%s must be a non-secret literal for a River container", key)
			}
		}
	}
	if r.Target == "" || r.Volume == "" {
		return r, true, errors.New("set both MJ_RIVER_TARGET and MJ_RIVER_VOLUME in the River profile")
	}
	if h.Environment.Sources()["RIVER_PILOT_HOME"] != nil {
		return r, true, errors.New("omit RIVER_PILOT_HOME for a container profile, the private home lives on MJ_RIVER_VOLUME")
	}
	const prefix = "mj-river-"
	if !strings.HasPrefix(r.Volume, prefix) || len(r.Volume) > 52 || len(r.Volume) == len(prefix) || strings.Trim(r.Volume, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
		return r, true, errors.New("MJ_RIVER_VOLUME must start with mj-river- and contain only letters, digits, underscores and hyphens (52 characters maximum)")
	}
	for _, source := range []string{r.Adapter, r.Daemon} {
		if source == "" {
			continue
		}
		if !path.IsAbs(source) || path.Clean(source) != source || source == "/" {
			return r, true, errors.New("River binary overrides must be absolute executable paths on the container host")
		}
		if err := validateMountPathText(source, ""); err != nil {
			return r, true, err
		}
	}
	return r, true, nil
}

func (r RiverContainer) Root() string { return "/mnt/" + r.Volume }
func (r RiverContainer) Environment(env map[string]string) {
	delete(env, "MJ_RIVER_TARGET")
	delete(env, "MJ_RIVER_VOLUME")
	delete(env, "MJ_RIVER_ACP")
	delete(env, "RIVER_ACP_BINARY")
	env["RIVER_ACP_DAEMON_MODE"] = "private"
	env["RIVER_PILOT_HOME"] = r.Root() + "/home"
	if r.Adapter != "" {
		env["MJ_RIVER_ACP"] = r.Root() + "-acp"
	}
	if r.Daemon != "" {
		env["RIVER_ACP_BINARY"] = r.Root() + "-daemon"
	}
}

// RunArgs is shared by the session container and short-lived companions.
// Separate read-only file binds keep binaries out of writable profile state.
func (r RiverContainer) RunArgs(engine string) ([]string, error) {
	root := r.Root()
	var args []string
	switch engine {
	case "podman", "docker":
		args = []string{"--volume", r.Volume + ":" + root + ":rw"}
	default:
		return nil, errors.New(RiverTargetError)
	}
	for _, bind := range []struct{ src, dst string }{{r.Adapter, root + "-acp"}, {r.Daemon, root + "-daemon"}} {
		if bind.src != "" {
			args = append(args, "--mount", "type=bind,source="+bind.src+",target="+bind.dst+",readonly")
		}
	}
	return args, nil
}

func (r RiverContainer) Site(sites []SessionSite) (ImageHost, *ContainerTemplate, error) {
	for _, site := range sites {
		if site.TargetID == r.Target && site.RiverTemplate != nil {
			host, settings, ok := TargetTemplateImageHost(site.RiverTemplate)
			if ok && (host.Engine() == "podman" || host.Engine() == "docker") {
				return host, settings, nil
			}
		}
	}
	return ImageHost{}, nil, fmt.Errorf("River container target %q is missing, disabled or unsupported", r.Target)
}

func (h HarnessProfile) CheckRiverPlacement(targetID string, container bool) error {
	r, bound, err := h.RiverContainer()
	if err != nil {
		return err
	}
	if h.Kind == HarnessKindRiver && (bound != container || bound && r.Target != targetID) {
		if bound {
			return fmt.Errorf("this River profile belongs to container target %q", r.Target)
		}
		return errors.New("configure MJ_RIVER_TARGET and MJ_RIVER_VOLUME on a separate River profile for this container")
	}
	return nil
}

func riverContainerSite(kind string) bool {
	switch kind {
	case TargetTemplateLocalPodman{}.KindName(), TargetTemplateLocalDocker{}.KindName(), TargetTemplateSshPodman{}.KindName(), TargetTemplateSshDocker{}.KindName():
		return true
	}
	return false
}

// CheckStorage fails closed before engine run can silently allocate an empty
// replacement or attach an unrelated volume. Neither removable session labels
// nor a bind of the controller's credentials belong on this volume.
func (r RiverContainer) CheckStorage(host ImageHost, executor CommandExecutor) error {
	// A mistaken directory bind would expose a tree of host files to
	// the guest. Check on the engine host, including over SSH.
	if r.Adapter != "" || r.Daemon != "" {
		files := host.Command([]string{"sh", "-c", `for file do
            if [ -n "$file" ]; then
                [ -f "$file" ] && [ -x "$file" ] || exit 1
            fi
        done`, "mj-river-files", r.Adapter, r.Daemon}, "verify River executables")
		files.SensitiveOutput = true
		result, err := executor.Execute(&files)
		if err != nil {
			return err
		}
		if result.Status != 0 {
			return errors.New("MJ_RIVER_ACP and RIVER_ACP_BINARY must name executable files on the container host. Omit them for an image with both programs installed")
		}
	}
	cmd := host.Command([]string{host.Engine(), "volume", "inspect", r.Volume}, "verify dedicated River storage")
	cmd.SensitiveOutput = true
	result, err := executor.Execute(&cmd)
	if err != nil {
		return err
	}
	var volumes []struct {
		Name, Driver    string
		Labels, Options map[string]string
	}
	if result.Status != 0 || json.Unmarshal(result.Stdout, &volumes) != nil || len(volumes) != 1 {
		return fmt.Errorf("cannot inspect River volume %q on %q. For a fresh profile create a local volume with label dev.mj.river=%s", r.Volume, r.Target, r.Target)
	}
	v := volumes[0]
	if v.Name != r.Volume || v.Driver != "local" || len(v.Options) != 0 || v.Labels["dev.mj.river"] != r.Target || v.Labels["dev.mj.managed"] != "" {
		return fmt.Errorf("River volume %q must be dedicated local storage labelled dev.mj.river=%s", r.Volume, r.Target)
	}
	return nil
}
