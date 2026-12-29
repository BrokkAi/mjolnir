//go:build !windows

package worker

import (
	"os"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// pathIdentity is the canonical path (links resolved) in this mount namespace,
// not the device and inode: two bind mounts of one directory share those but
// can expose different submounts beneath them.
type pathIdentity = string

func pathIdentityOf(path string) (pathIdentity, bool) {
	id, err := core.Canonicalize(path)
	return id, err == nil
}

func mbxPathInfo(path string) (os.FileInfo, error) {
	return os.Stat(path)
}

func unixRawPathParts(path string) (string, []string) {
	root := "/"
	var rest string
	if strings.HasPrefix(path, "//") && !strings.HasPrefix(path, "///") {
		root = "//"
		rest = path[2:]
	} else {
		rest = strings.TrimLeft(path, "/")
	}
	var segments []string
	for part := range strings.SplitSeq(rest, "/") {
		if part != "" && part != "." {
			segments = append(segments, part)
		}
	}
	return root, segments
}

func unixRawPathPrefix(root string, segments []string) string {
	if len(segments) == 0 {
		return root
	}
	return root + strings.Join(segments, "/")
}

// resolveMbxPathWithLookups resolves an absolute Unix path left to right via
// os.Lstat and os.Readlink so symlink expansion and `..` match POSIX semantics
// without pre-cleaning. When requireDir is true, the final target must be a
// directory. It records filesystem identities (compared via os.SameFile so
// case-insensitive volumes and bind mounts match reliably) for every directory
// whose child entry name (other than `.` or `..`) was consulted and for every
// entry along the final resolved path.
func resolveMbxPathWithLookups(raw string, requireDir bool) hostMbxRootCandidate {
	// Matches Linux's MAXSYMLINKS traversal limit (40).
	const maxSymlinks = 40
	candidate := hostMbxRootCandidate{raw: raw}
	resolvedRoot, pending := unixRawPathParts(raw)
	rootInfo, err := os.Stat(resolvedRoot)
	if err != nil || !rootInfo.IsDir() {
		return candidate
	}
	slices.Reverse(pending)
	var resolved []string
	resolvedInfos := []os.FileInfo{rootInfo}
	links := 0
	for len(pending) > 0 {
		segment := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if segment == ".." {
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
				resolvedInfos = resolvedInfos[:len(resolvedInfos)-1]
			}
			continue
		}
		parentInfo := resolvedInfos[len(resolvedInfos)-1]
		if !sameFileIn(candidate.consulted, parentInfo) {
			candidate.consulted = append(candidate.consulted, parentInfo)
		}
		next := unixRawPathPrefix(resolvedRoot, append(slices.Clone(resolved), segment))
		info, err := os.Lstat(next)
		if err != nil {
			return candidate
		}
		if info.Mode()&os.ModeSymlink != 0 {
			links++
			if links > maxSymlinks {
				return candidate
			}
			target, err := os.Readlink(next)
			if err != nil || target == "" {
				return candidate
			}
			targetRoot, targetSegs := unixRawPathParts(target)
			if strings.HasPrefix(target, "/") {
				nextRootInfo, err := os.Stat(targetRoot)
				if err != nil || !nextRootInfo.IsDir() {
					return candidate
				}
				resolvedRoot = targetRoot
				resolved = nil
				resolvedInfos = []os.FileInfo{nextRootInfo}
			}
			slices.Reverse(targetSegs)
			pending = append(pending, targetSegs...)
			continue
		}
		if len(pending) > 0 && !info.IsDir() {
			return candidate
		}
		resolved = append(resolved, segment)
		resolvedInfos = append(resolvedInfos, info)
	}
	finalInfo := resolvedInfos[len(resolvedInfos)-1]
	if requireDir && !finalInfo.IsDir() {
		return candidate
	}
	candidate.canonical = unixRawPathPrefix(resolvedRoot, resolved)
	candidate.info = finalInfo
	candidate.resolvedInfos = resolvedInfos
	candidate.ok = true
	return candidate
}

// rawLexicallyEnters reports whether traversing childRaw steps into a child
// entry beneath parentRaw without collapsing `..` across symlinks. Stepping
// straight out via `<parent>/..` does not look up an entry inside parentRaw.
func rawLexicallyEnters(parentRaw, childRaw string) bool {
	pRoot, pSegs := unixRawPathParts(parentRaw)
	cRoot, cSegs := unixRawPathParts(childRaw)
	return pRoot == cRoot && len(cSegs) > len(pSegs) && slices.Equal(cSegs[:len(pSegs)], pSegs) && cSegs[len(pSegs)] != ".."
}
