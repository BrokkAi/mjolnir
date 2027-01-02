package accounts

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// riverProbe uses a companion of the ACP process. Discovery must not create
// a durable thread, take ownership from a live worker, or inspect RP files.
func riverProbe(profile *core.HarnessProfile, operation string, model *string, executor core.CommandExecutor, sites []core.SessionSite) (core.CommandOutput, error) {
	if err := profile.ValidateRiverProfile(); err != nil {
		return core.CommandOutput{}, err
	}
	if r, bound, err := profile.RiverContainer(); err != nil {
		return core.CommandOutput{}, err
	} else if bound {
		host, _, err := r.Site(sites)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if err := r.CheckStorage(host, executor); err != nil {
			return core.CommandOutput{}, err
		}
		cmd, err := riverContainerCommand(profile, r, sites, model, operation, "--json")
		if err != nil {
			return core.CommandOutput{}, err
		}
		cmd = cmd.WithoutControllingTerminal()
		return executor.Execute(&cmd)
	}
	env := configuredLoginEnvironment(profile)
	path, err := harnessinstall.RiverAdapter(loginAmbientEnvironment(env))
	if err != nil {
		return core.CommandOutput{}, err
	}
	if model != nil {
		env["RIVER_ACP_MODEL"] = *model
	}
	cmd := core.NewCommandSpec(path, []string{operation, "--json"}).WithoutControllingTerminal()
	cmd.Env = env
	cmd.SensitiveOutput = true
	return executor.Execute(&cmd)
}

func riverLoginStatus(profile *core.HarnessProfile, executor core.CommandExecutor, sites []core.SessionSite) core.LoginStatus {
	result, err := riverProbe(profile, "status", nil, executor, sites)
	var report struct {
		Reachable  bool
		Configured *bool
		SignedIn   *bool
		Ready      *bool
	}
	if err == nil && json.Unmarshal(result.Stdout, &report) == nil && report.Reachable {
		if result.Status == 0 && report.SignedIn != nil && *report.SignedIn && report.Ready != nil && *report.Ready {
			return core.LoginStatusSignedIn{}
		}
		if result.Status == 1 && ((report.Configured != nil && !*report.Configured) || (report.Ready != nil && !*report.Ready)) {
			return core.LoginStatusSignedOut{}
		}
	}
	return core.LoginStatusUnknown{Detail: "River sign-in could not be verified. Check river-acp status --json with this profile."}
}

// RiverModels lists qualified routes and the effort choices for the selected model.
func RiverModels(profile *core.HarnessProfile, model *string, executor core.CommandExecutor, sites ...core.SessionSite) (core.ProfileConfig, error) {
	result, err := riverProbe(profile, "models", model, executor, sites)
	if err != nil {
		return core.ProfileConfig{}, err
	}
	var catalog struct {
		Model  string
		Models []struct {
			ID      string
			Efforts []string
		}
	}
	if result.Status != 0 || json.Unmarshal(result.Stdout, &catalog) != nil || catalog.Model == "" || (model != nil && *model != catalog.Model) {
		return core.ProfileConfig{}, errors.New("River Pilot model discovery failed. Check river-acp models --json with this profile, including sign-in and promotion eligibility")
	}
	choices := core.ProfileConfig{ObservedAt: time.Now().Unix()}
	for _, m := range catalog.Models {
		choices.Models = append(choices.Models, core.SessionConfigChoice{Value: m.ID, Name: m.ID})
		if m.ID == catalog.Model {
			choices.Model = &catalog.Model
			for _, effort := range m.Efforts {
				choices.Efforts = append(choices.Efforts, core.SessionConfigChoice{Value: effort, Name: effort})
			}
		}
	}
	if choices.Model == nil {
		return core.ProfileConfig{}, errors.New("River Pilot did not list the selected model")
	}
	return choices, nil
}
