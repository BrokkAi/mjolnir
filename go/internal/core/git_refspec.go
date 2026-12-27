package core

import (
	"fmt"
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

// TrackedBranch is the branch of remote that destination, a full ref name,
// holds: destination is a remote-tracking ref, under `refs/remotes/`;
// remote's fetch refspecs (specs maps each remote to its
// `remote.<name>.fetch` values) write it from one source only,
// `refs/heads/<branch>`; and no other remote's refspecs write it. Git's
// fetch can write a ref that several mappings name from any of them, so such
// a ref holds no branch for certain. Git reads tracking refs through the
// refspecs too, and refuses to track a ref that several remotes map.
//
// Elsewhere a ref has other writers: a commit moves `refs/heads/<branch>`
// and `git tag -f` a tag, so a refspec that maps a ref there shows no more
// than that a fetch may write it.
func TrackedBranch(specs map[string][]string, remote string, destination string) (string, bool) {
	if !strings.HasPrefix(destination, "refs/remotes/") {
		return "", false
	}
	for name, others := range specs {
		if name != remote && len(FetchRefspecSources(others, destination)) > 0 {
			return "", false
		}
	}
	sources := FetchRefspecSources(specs[remote], destination)
	if len(sources) != 1 {
		return "", false
	}
	// An abbreviated source such as `main` is no proof: Git resolves it
	// against what the remote advertised, `refs/tags/<name>` before
	// `refs/heads/<name>`, and the checkout keeps no record of which (#2997).
	branch, ok := strings.CutPrefix(sources[0], "refs/heads/")
	return branch, ok && branch != ""
}

// FetchesBranch reports whether a fetch from remote brings branch,
// `refs/heads/<branch>`, into a ref that TrackedBranch takes as that
// branch. When it does not, fetching again cannot help a checkout that
// lacks such a ref (#2997).
func FetchesBranch(specs map[string][]string, remote string, branch string) bool {
	if branch == "" {
		return false
	}
	source := "refs/heads/" + branch
	for _, spec := range specs[remote] {
		if strings.HasPrefix(spec, "^") {
			continue
		}
		pattern, destination, ok := strings.Cut(strings.TrimLeft(spec, "+"), ":")
		if !ok {
			continue
		}
		suffix, ok := refspecSuffix(pattern, source)
		if !ok {
			continue
		}
		ref := strings.Replace(fetchDestination(destination), "*", suffix, 1)
		if tracked, ok := TrackedBranch(specs, remote, ref); ok && tracked == branch {
			return true
		}
	}
	return false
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
// `remote.<name>.fetch` values in Git's order, for ParseFetchRefspecs. They
// print every `remote.` key, and the parser keeps the fetch values: in a
// UTF-8 locale, Git's `.*` does not match a remote name that is not UTF-8,
// and such a remote's refspecs would be silently left out.
func FetchRefspecsArgs() []string {
	return []string{"config", "--null", "--get-regexp", `^remote\.`}
}

// ParseFetchRefspecs reads the output of Git run with FetchRefspecsArgs into
// each remote's fetch refspecs (ParseRemotes).
func ParseFetchRefspecs(output *CommandOutput) (map[string][]string, error) {
	_, specs, err := ParseRemotes(output)
	return specs, err
}

// ParseRemotes reads the output of Git run with FetchRefspecsArgs into the
// names of the remotes the configuration has any key for, sorted, and each
// remote's fetch refspecs. A remote name can hold dots, so the name is what
// lies between `remote.` and the key's last dot.
func ParseRemotes(output *CommandOutput) ([]string, map[string][]string, error) {
	specs := map[string][]string{}
	switch output.Status {
	case 0:
	case 1:
		return nil, specs, nil
	default:
		detail := strings.TrimSpace(fromUTF8Lossy(output.Stderr))
		if detail == "" {
			return nil, nil, fmt.Errorf("read Git fetch refspecs failed with status %d", output.Status)
		}
		return nil, nil, fmt.Errorf("read Git fetch refspecs failed: %s", detail)
	}
	// A refspec or a remote's name can be bytes that are not UTF-8, and
	// dropping one could leave a ref uncontested or a branch not negated, so
	// the bytes are kept as they are.
	text := string(output.Stdout)
	var names []string
	// Each entry is `key\nvalue\0`; a key set without a value has no
	// newline and no refspec.
	for _, entry := range strings.Split(strings.TrimSuffix(text, "\x00"), "\x00") {
		key, value, hasValue := strings.Cut(entry, "\n")
		section, found := strings.CutPrefix(key, "remote.")
		dot := strings.LastIndexByte(section, '.')
		if !found || dot < 0 {
			continue
		}
		remote := section[:dot]
		names = append(names, remote)
		if hasValue && section[dot+1:] == "fetch" {
			specs[remote] = append(specs[remote], value)
		}
	}
	slices.Sort(names)
	return slices.Compact(names), specs, nil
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
