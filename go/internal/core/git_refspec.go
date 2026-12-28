package core

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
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

// TrackedBranch is the branch of a remote that destination, a full ref name,
// holds: destination is a remote-tracking ref, under `refs/remotes/`, and
// the remote's fetch refspecs (specs, its `remote.<name>.fetch` values)
// write it from one source only, `refs/heads/<branch>`. Git's fetch can
// write a ref that several mappings name from any of them, so such a ref
// holds no branch for certain. Destination must be a direct ref: a symref,
// such as the `refs/remotes/<remote>/HEAD` that Git's clone and newer
// Git's fetch write, names a branch instead of holding one, so callers skip
// symrefs.
//
// Elsewhere a ref has other writers: a commit moves `refs/heads/<branch>`
// and `git tag -f` a tag, so a refspec that maps a ref there shows no more
// than that a fetch may write it.
func TrackedBranch(specs []string, destination string) (string, bool) {
	if !strings.HasPrefix(destination, "refs/remotes/") {
		return "", false
	}
	sources := FetchRefspecSources(specs, destination)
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
func FetchesBranch(specs []string, branch string) bool {
	if branch == "" {
		return false
	}
	source := "refs/heads/" + branch
	for _, spec := range specs {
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
		if tracked, ok := TrackedBranch(specs, ref); ok && tracked == branch {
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
// the refspecs change, so the path and TrackedBranch must give the same
// branch.
func CachedRemoteHead(specs []string, remote string, target string) (string, bool) {
	cached, found := strings.CutPrefix(target, "refs/remotes/"+remote+"/")
	if !found {
		return "", false
	}
	if branch, ok := TrackedBranch(specs, target); !ok || branch != cached {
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
// each remote's fetch refspecs. A remote name can hold dots, so the name is
// what lies between `remote.` and the key's last dot.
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
	// A refspec or a remote's name can be bytes that are not UTF-8, and
	// dropping one could leave a branch not negated, so the bytes are kept
	// as they are. Each entry is `key\nvalue\0`; a key set without a value
	// has no newline and no refspec.
	for _, entry := range strings.Split(strings.TrimSuffix(string(output.Stdout), "\x00"), "\x00") {
		key, value, hasValue := strings.Cut(entry, "\n")
		section, found := strings.CutPrefix(key, "remote.")
		dot := strings.LastIndexByte(section, '.')
		if found && dot >= 0 && hasValue && section[dot+1:] == "fetch" {
			specs[section[:dot]] = append(specs[section[:dot]], value)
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

// BranchRef records a branch and the commit its ref held when listed.
type BranchRef struct {
	Ref, Branch, Commit string
}

// GitNamed reports whether the ref uses Git's conventional name for an origin branch.
func (r BranchRef) GitNamed() bool {
	return r.Ref == "refs/remotes/origin/"+r.Branch
}

// OriginBranches lists the checkout's direct refs holding branches from origin.
// ByBranch and Head point into Tracked, which retains Git's order.
type OriginBranches struct {
	Specs    []string
	Tracked  []BranchRef
	ByBranch map[string]*BranchRef
	Head     *BranchRef
}

// ReadOriginBranches follows origin's fetch refspecs, which may place its
// branches elsewhere under refs/remotes/ (#2894).
func ReadOriginBranches(run func(args []string, purpose string) (CommandOutput, error)) (OriginBranches, error) {
	output, err := run(FetchRefspecsArgs(), "read origin fetch refspecs")
	if err != nil {
		return OriginBranches{}, err
	}
	byRemote, err := ParseFetchRefspecs(&output)
	if err != nil {
		return OriginBranches{}, err
	}
	specs := byRemote["origin"]
	if len(specs) == 0 {
		return OriginBranches{Specs: specs}, nil
	}
	// A broken symref is left out, with a warning on standard error.
	listed, err := run(
		[]string{"for-each-ref", "--format=%(refname)%00%(symref)%00%(objecttype)%00%(objectname)", "--", "refs/remotes/"},
		"read cached origin branches")
	if err != nil {
		return OriginBranches{}, err
	}
	if listed.Status != 0 {
		return OriginBranches{}, fmt.Errorf("read cached origin branches failed with status %d: %s", listed.Status, strings.TrimSpace(fromUTF8Lossy(listed.Stderr)))
	}
	branches := OriginBranches{ByBranch: make(map[string]*BranchRef), Specs: specs}
	var headTarget string
	for line := range strings.SplitSeq(string(listed.Stdout), "\n") {
		fields := strings.Split(line, "\x00")
		if len(fields) != 4 {
			continue
		}
		name, symref, kind, commit := fields[0], fields[1], fields[2], fields[3]
		if name == "refs/remotes/origin/HEAD" && symref != "" {
			if head, ok := CachedRemoteHead(specs, "origin", symref); ok && utf8.ValidString(head) {
				headTarget = symref
			}
		}
		if symref != "" || kind != "commit" {
			continue
		}
		if branch, ok := TrackedBranch(specs, name); ok {
			branches.Tracked = append(branches.Tracked, BranchRef{Ref: name, Branch: branch, Commit: commit})
		}
	}
	// Prefer Git's conventional name when multiple refs hold a branch.
	// Otherwise keep the first by name. Only a listed direct target proves HEAD.
	for i := range branches.Tracked {
		r := &branches.Tracked[i]
		if branches.ByBranch[r.Branch] == nil || r.GitNamed() {
			branches.ByBranch[r.Branch] = r
		}
		if r.Ref == headTarget {
			branches.Head = r
		}
	}
	return branches, nil
}
