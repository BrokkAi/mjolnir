package core

import (
	"maps"
	"slices"
	"strings"
)

// FetchRefspecSources are the source refs that a remote's fetch refspecs,
// specs as `remote.<name>.fetch` lists them, can write into destination, a
// full ref name. A source that a negative refspec excludes is left out. One
// eligible source is not proof of where a ref came from when another
// mapping can also write it.
func FetchRefspecSources(specs []string, destination string) []string {
	sources := map[string]bool{}
	for _, spec := range specs {
		if strings.HasPrefix(spec, "^") {
			continue
		}
		source, pattern, ok := strings.Cut(strings.TrimLeft(spec, "+"), ":")
		if !ok {
			continue
		}
		suffix, ok := refspecSuffix(fetchDestination(pattern), destination)
		if !ok {
			continue
		}
		source = strings.Replace(source, "*", suffix, 1)
		negated := false
		for _, negative := range specs {
			if pattern, ok := strings.CutPrefix(negative, "^"); ok {
				if _, matches := refspecSuffix(pattern, source); matches {
					negated = true
					break
				}
			}
		}
		if !negated {
			sources[source] = true
		}
	}
	return slices.Sorted(maps.Keys(sources))
}

// FetchedBranch is the remote branch that a remote's fetch refspecs write
// into destination, when no other ref of that remote, such as a tag or a
// pull request, can be written there too. Git's clone points
// `refs/remotes/<remote>/HEAD` at the ref its refspecs write from the
// remote's default branch, so this reads that branch back.
func FetchedBranch(specs []string, destination string) (string, bool) {
	sources := FetchRefspecSources(specs, destination)
	if len(sources) != 1 {
		return "", false
	}
	branch, ok := strings.CutPrefix(sources[0], "refs/heads/")
	return branch, ok && branch != ""
}

func refspecSuffix(pattern string, reference string) (string, bool) {
	if prefix, suffix, ok := strings.Cut(pattern, "*"); ok {
		rest, ok := strings.CutPrefix(reference, prefix)
		if !ok {
			return "", false
		}
		return strings.CutSuffix(rest, suffix)
	}
	return "", pattern == reference
}

// fetchDestination is the ref a fetch refspec's destination names. Git
// expands one without a wildcard as `get_local_ref` in `remote.c` does:
// `heads/`, `tags/` and `remotes/` go under `refs/`, and any other name
// outside `refs/` is a branch. Git ignores a wildcard destination outside
// `refs/` as a "funny ref", so that one never matches a ref.
func fetchDestination(pattern string) string {
	if pattern == "" || strings.HasPrefix(pattern, "refs/") || strings.Contains(pattern, "*") {
		return pattern
	}
	if strings.HasPrefix(pattern, "heads/") || strings.HasPrefix(pattern, "tags/") || strings.HasPrefix(pattern, "remotes/") {
		return "refs/" + pattern
	}
	return "refs/heads/" + pattern
}
