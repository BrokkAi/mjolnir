// Port of brokk-sessionwiki 0.34.30 src/adapters/harness.rs.
//
// Detect which "oh-my-*" harness drove a session - from the filesystem only.
//
// oh-my-claudecode (OMC) and oh-my-openagent (OmO) leave an
// orchestration-state directory (`.omc` / `.omo`) in the project they run in.
// That directory is a fact about the cwd, so it cannot be confused with a
// session that merely *discusses* the tool.
//
// We deliberately do NOT scan transcript text. A session that researches
// these tools quotes the exact strings they inject (their source/doc
// literals), so any text marker mislabels research and notes as a real run -
// measured at 0/7 precision on a real archive, and unfixable in principle
// (you cannot text-distinguish "the harness injected this" from "a human
// wrote about it"). The adapters also drop the injected-context messages
// where a marker would live (Claude Code discards `isMeta`; Codex strips
// `user_instructions`). oh-my-codex (OmX) leaves no directory and is
// intentionally not detectable.

package brokksessionwiki

import (
	"os"
	"path/filepath"
)

// DetectHarness is the harness tag for a session (`"oh-my-claudecode"` /
// `"oh-my-openagent"`), or false, from the project's orchestration directory.
// Transcript text is intentionally not consulted - see the file comment.
func DetectHarness(project string) (string, bool) {
	if project == "" {
		return "", false
	}
	if isDir(filepath.Join(project, ".omc")) {
		return "oh-my-claudecode", true
	}
	if isDir(filepath.Join(project, ".omo")) {
		return "oh-my-openagent", true
	}
	return "", false
}

// isDir is Path::is_dir: it follows symlinks.
func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
