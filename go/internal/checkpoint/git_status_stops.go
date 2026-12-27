package checkpoint

import (
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// GitStatusStops names the unreadable submodules responsible for a failed
// status, relative to the checkout root. An uncertain diagnosis names none.
func GitStatusStops(runner GitCommandRunner, repository string) ([]string, error) {
	out, err := runner.Run(repository, &GitCommand{Arguments: []string{"rev-parse", "--show-toplevel"}, ReadOnly: true})
	if err != nil || out.Status != 0 {
		return nil, err
	}
	top, err := submoduleTopLevel(out.Stdout)
	if err != nil {
		return nil, nil
	}
	probe := submoduleProbe{runner: runner, top: top, visited: map[string]bool{}}
	stopped, _, err := probe.level(nil)
	return stopped, err
}

type submoduleProbe struct {
	runner  GitCommandRunner
	top     string
	visited map[string]bool
}

// level asks the repository at the path within, from top (top itself when
// within is empty), where its status stops. stopped names, by path from
// that repository, the submodules where it does: a gitlink stops the
// status when the status limited to it stops, and the deepest submodule
// below it that stops is named, or the gitlink itself when Git cannot read
// that submodule. Git can also stop at a tracked file, in an order of its
// own, so the submodules are named only when the status of everything
// except them finishes (#3170). unreadable is whether Git cannot read the
// repository itself: its Git directory, its index, or what the status of
// no entry reads, such as HEAD. Any other answer, including a repository
// already asked, names none, and the stop is left to Git's message. err is
// a command that could not run.
func (p *submoduleProbe) level(within []string) (stopped []string, unreadable bool, err error) {
	var at []string
	for _, link := range within {
		at = append(at, "-C", link)
	}
	run := func(args ...string) (int, []byte, error) {
		output, err := p.runner.Run(p.top, &GitCommand{Arguments: slices.Concat(at, args), ReadOnly: true})
		return output.Status, output.Stdout, err
	}
	status, key, err := run("rev-parse", "--absolute-git-dir")
	if err != nil || status != 0 {
		return nil, status == 128, err
	}
	// The whole output is an opaque key, including the terminator.
	if p.visited[string(key)] {
		return nil, false, nil
	}
	p.visited[string(key)] = true
	status, listed, err := run("ls-files", "-v", "--stage", "-z")
	if err != nil || status != 0 {
		return nil, status == 128, err
	}
	gitlinks, err := comparedGitlinks(listed, "find where git status stopped")
	if err != nil {
		return nil, false, nil
	}
	compare := func(pathspecs ...string) (int, error) {
		status, _, err := run(slices.Concat(core.StatusArgs[:], []string{"--"}, pathspecs)...)
		return status, err
	}
	if status, err := compare(":(literal).git"); err != nil || status != 0 {
		return nil, err == nil && status == 128, err
	}
	others := []string{":/"}
	for _, raw := range gitlinks {
		link := string(raw)
		status, err := compare(":(literal)" + link)
		if err != nil || status != 0 && status != 128 {
			return nil, false, err
		}
		if status == 0 {
			continue
		}
		below, inner, err := p.level(append(slices.Clip(within), link))
		switch {
		case err != nil:
			return nil, false, err
		case inner:
			stopped = append(stopped, link)
		case len(below) == 0:
			return nil, false, nil
		}
		for _, name := range below {
			stopped = append(stopped, link+"/"+name)
		}
		others = append(others, ":(exclude,literal)"+link)
	}
	if len(stopped) == 0 {
		return nil, false, nil
	}
	if status, err := compare(others...); err != nil || status != 0 {
		return nil, false, err
	}
	return stopped, false, nil
}
