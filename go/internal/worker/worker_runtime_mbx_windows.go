package worker

import (
	"os"
	"path/filepath"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// File.Stat captures the identity now. With os.Stat, SameFile can reopen
// the original path later and report a failed long-path lookup as unequal.
func mbxPathInfo(path string) (os.FileInfo, error) {
	file, err := core.OpenWindowsFile(path, 0, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return file.Stat()
}

// Windows normalizes parent steps before looking up any junction. Each
// followed link and the final name depend on their entire parent chain.
func resolveMbxPathWithLookups(raw string, requireDir bool) hostMbxRootCandidate {
	candidate := hostMbxRootCandidate{raw: raw}
	var links []string
	canonical, err := core.ResolveWindowsLinks(raw, func(link string) {
		links = append(links, link)
	})
	if err != nil {
		return candidate
	}
	info, err := mbxPathInfo(canonical)
	if err != nil || requireDir && !info.IsDir() {
		return candidate
	}
	for i, path := range append(links, canonical) {
		for {
			parent := filepath.Dir(path)
			if parent == path {
				break
			}
			dir, err := mbxPathInfo(parent)
			if err != nil {
				return candidate
			}
			if !sameFileIn(candidate.consulted, dir) {
				candidate.consulted = append(candidate.consulted, dir)
			}
			if i == len(links) {
				candidate.resolvedInfos = append(candidate.resolvedInfos, dir)
			}
			path = parent
		}
	}
	slices.Reverse(candidate.resolvedInfos)
	candidate.resolvedInfos = append(candidate.resolvedInfos, info)
	candidate.canonical = canonical
	candidate.info = info
	candidate.ok = true
	return candidate
}

// Windows removes .. as text before traversing a path. Compare volumes by
// Windows rules and leave directory aliases to the filesystem identity check.
func rawLexicallyEnters(parentRaw, childRaw string) bool {
	rest, ok := workerRuntimeStripPrefix(filepath.Clean(childRaw), filepath.Clean(parentRaw))
	return ok && rest != ""
}
