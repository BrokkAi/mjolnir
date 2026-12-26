package core

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// FetchRefspecSources are the source refs that a remote's fetch refspecs,
// specs as `remote.<name>.fetch` lists them, can write into destination, a
// full ref name. A source that a negative refspec excludes is left out, and
// so is one a wildcard cannot match: Git matches a wildcard against the full
// names the remote advertises, `HEAD` or under `refs/`. One eligible source
// is not proof of where a ref came from when another mapping can also write
// it.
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
		wildcard := strings.Contains(source, "*")
		source = strings.Replace(source, "*", suffix, 1)
		if wildcard && source != "HEAD" && !strings.HasPrefix(source, "refs/") {
			continue
		}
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

// TrackedBranch is the branch of remote that destination, a full ref name,
// holds: remote's fetch refspecs (specs maps each remote to its
// `remote.<name>.fetch` values) write it from one source only,
// `refs/heads/<branch>` or a name Git expands to it (`heads/<branch>` or a
// bare `<branch>`), and no other remote's refspecs write it. Git's
// fetch can write a ref that several mappings name from any of them, so such
// a ref holds no branch for certain. Git reads tracking refs through the
// refspecs too, and refuses to track a ref that several remotes map.
func TrackedBranch(specs map[string][]string, remote string, destination string) (string, bool) {
	for name, others := range specs {
		if name != remote && len(FetchRefspecSources(others, destination)) > 0 {
			return "", false
		}
	}
	sources := FetchRefspecSources(specs[remote], destination)
	if len(sources) != 1 {
		return "", false
	}
	source := sources[0]
	var branch string
	switch {
	case strings.HasPrefix(source, "refs/"):
		branch = strings.TrimPrefix(source, "refs/heads/")
		if branch == source {
			return "", false
		}
	case strings.HasPrefix(source, "heads/"):
		branch = strings.TrimPrefix(source, "heads/")
	case source == "HEAD" || strings.HasPrefix(source, "tags/") || strings.HasPrefix(source, "remotes/"):
		return "", false
	default:
		branch = source
	}
	return branch, branch != ""
}

// FetchRefspecDestinationPrefixes are the patterns, as `git for-each-ref`
// takes them, that cover every ref the fetch refspecs specs can write: a
// wildcard destination's directory, or an exact destination itself.
// Destinations outside `refs/` and negative refspecs are left out.
func FetchRefspecDestinationPrefixes(specs []string) []string {
	prefixes := map[string]bool{}
	for _, spec := range specs {
		if strings.HasPrefix(spec, "^") {
			continue
		}
		_, pattern, ok := strings.Cut(strings.TrimLeft(spec, "+"), ":")
		if !ok {
			continue
		}
		destination := fetchDestination(pattern)
		if !strings.HasPrefix(destination, "refs/") {
			continue
		}
		if before, _, wildcard := strings.Cut(destination, "*"); wildcard {
			destination = "refs"
			if slash := strings.LastIndex(before, "/"); slash > 0 {
				destination = before[:slash]
			}
		}
		prefixes[destination] = true
	}
	return slices.Sorted(maps.Keys(prefixes))
}

// CachedRemoteHead is the branch that target, the ref remote's cached HEAD
// (`refs/remotes/<remote>/HEAD`) names, shows. Git writes the symref once:
// git clone as the ref its fetch refspecs then wrote from the default
// branch, git remote set-head as refs/remotes/<remote>/<branch>. Neither the
// path nor today's refspecs alone show which branch the writer meant once
// the refspecs change or another remote's refspecs can write the same ref,
// as Git's `branch --track` reports for remotes origin and origin/fork. So
// the path and TrackedBranch must give the same branch.
func CachedRemoteHead(specs map[string][]string, remote string, target string) (string, bool) {
	cached, found := strings.CutPrefix(target, "refs/remotes/"+remote+"/")
	if !found {
		return "", false
	}
	if branch, ok := TrackedBranch(specs, remote, target); !ok || branch != cached {
		return "", false
	}
	return cached, true
}

// FetchRefspecsArgs are the Git arguments that print every remote's
// `remote.<name>.fetch` values in Git's order, for ParseFetchRefspecs.
func FetchRefspecsArgs() []string {
	return []string{"config", "--null", "--get-regexp", `^remote\..*\.fetch$`}
}

// ParseFetchRefspecs reads the output of Git run with FetchRefspecsArgs into
// each remote's fetch refspecs. A remote name can hold dots, so the name is
// what lies between `remote.` and `.fetch`.
func ParseFetchRefspecs(output *CommandOutput) (map[string][]string, error) {
	specs := map[string][]string{}
	switch output.Status {
	case 0:
	case 1:
		return specs, nil
	default:
		detail := strings.TrimSpace(fromUTF8Lossy(output.Stderr))
		if detail == "" {
			return nil, fmt.Errorf("read Git fetch refspecs failed with status %d", output.Status)
		}
		return nil, fmt.Errorf("read Git fetch refspecs failed: %s", detail)
	}
	text, err := decodeUTF8(output.Stdout, "decode Git fetch refspecs")
	if err != nil {
		return nil, err
	}
	// Each entry is `key\nvalue\0`; a key set without a value has no
	// newline and no refspec.
	for _, entry := range strings.Split(strings.TrimSuffix(text, "\x00"), "\x00") {
		key, value, ok := strings.Cut(entry, "\n")
		if !ok {
			continue
		}
		remote, prefixed := strings.CutPrefix(key, "remote.")
		remote, suffixed := strings.CutSuffix(remote, ".fetch")
		if prefixed && suffixed {
			specs[remote] = append(specs[remote], value)
		}
	}
	return specs, nil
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
