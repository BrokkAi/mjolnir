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
		if source, ok := fetchRefspecSource(spec, destination); ok && !negatesSource(specs, source) {
			sources[source] = true
		}
	}
	return slices.Sorted(maps.Keys(sources))
}

// fetchRefspecSource is the source ref that spec, one fetch refspec, writes
// into destination, a full ref name. A negative refspec writes nothing.
func fetchRefspecSource(spec string, destination string) (string, bool) {
	if strings.HasPrefix(spec, "^") {
		return "", false
	}
	source, pattern, ok := strings.Cut(strings.TrimLeft(spec, "+"), ":")
	if !ok {
		return "", false
	}
	suffix, ok := refspecSuffix(fetchDestination(pattern), destination)
	if !ok {
		return "", false
	}
	return strings.Replace(source, "*", suffix, 1), true
}

// negatesSource reports whether one of specs' negative refspecs excludes
// source.
func negatesSource(specs []string, source string) bool {
	return slices.ContainsFunc(specs, func(spec string) bool { return negatesRef(spec, source) })
}

func negatesRef(spec string, source string) bool {
	pattern, ok := strings.CutPrefix(spec, "^")
	if !ok {
		return false
	}
	_, matches := refspecSuffix(pattern, source)
	return matches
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

// RemoteRefspec is one `remote.<Remote>.fetch` value.
type RemoteRefspec struct {
	Remote, Spec string
}

// BlockingFetchRefspecs are the fetch refspecs that would still keep
// TrackedBranch from reading `refs/remotes/<remote>/<branch>` as branch once
// remote also has Git's own refspec for it,
// `+refs/heads/<branch>:refs/remotes/<remote>/<branch>`, which
// `git remote set-branches --add` writes: remote's negative refspecs that
// exclude the branch, remote's refspecs that write the ref from another
// source (such as the shorthand `main`), and other remotes' refspecs that
// write it, each once. Without them that refspec gives remote's fetch the
// branch.
func BlockingFetchRefspecs(specs map[string][]string, remote string, branch string) []RemoteRefspec {
	source := "refs/heads/" + branch
	destination := "refs/remotes/" + remote + "/" + branch
	var blocking []RemoteRefspec
	for _, name := range slices.Sorted(maps.Keys(specs)) {
		for _, spec := range specs[name] {
			written, writes := fetchRefspecSource(spec, destination)
			blocks := writes && !negatesSource(specs[name], written) && (name != remote || written != source)
			entry := RemoteRefspec{Remote: name, Spec: spec}
			if (blocks || (name == remote && negatesRef(spec, source))) && !slices.Contains(blocking, entry) {
				blocking = append(blocking, entry)
			}
		}
	}
	return blocking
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
	// A refspec can name a ref that is not UTF-8, and dropping one could
	// leave a ref uncontested or a branch not negated, so the bytes are
	// kept as they are.
	text := string(output.Stdout)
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
