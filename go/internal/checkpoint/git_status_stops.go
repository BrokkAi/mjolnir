package checkpoint

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// GitStatusStops names the repositories Git cannot read that stopped a
// failed status, at every level, relative to the checkout root: the
// submodules and the repositories in place of a file that the status of the
// checkout stops at, as statusDirty names them (repositoryStops). An
// uncertain diagnosis names none. err is a command that could not run.
func GitStatusStops(runner GitCommandRunner, repository string) ([]string, error) {
	out, err := runner.Run(repository, &GitCommand{Arguments: []string{"rev-parse", "--show-toplevel"}, ReadOnly: true})
	if err != nil || out.Status != 0 {
		return nil, err
	}
	top, err := submoduleTopLevel(out.Stdout)
	if err != nil {
		return nil, nil
	}
	stops := repositoryStops{runner: runner, action: "find where git status stopped", nested: submoduleStatusCommand(core.StatusArgs[:]), readOnly: true}
	found, err := stops.at(top, nil, core.StatusArgs[:])
	if err != nil || found == nil {
		return nil, err
	}
	if found, err = found.from(top); err != nil {
		return nil, nil
	}
	return found.Folders, nil
}
