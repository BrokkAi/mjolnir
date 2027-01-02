// Port of mj-import/src/import/grok.rs.

package mjimport

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// grokCwdDirectory is how a refusal names the directory a Grok Build
// session sits in. Grok Build names that directory after the working
// directory the session ran in, and the listing and the by-id lookup both
// refuse it in these words.
const grokCwdDirectory = "working directory"

// LocateGrokSession locates a Grok Build session directory. Its name is the
// session UUID, which is the native identifier `session/load` takes.
func LocateGrokSession(home string, selection GrokSessionSelection) (LocatedGrokSession, error) {
	candidates, err := ListGrokSessions(home)
	if err != nil {
		return LocatedGrokSession{}, err
	}
	switch selection := selection.(type) {
	case ClaudeSessionSelectionNativeSessionID:
		for _, candidate := range candidates {
			if candidate.NativeSessionID == string(selection) {
				return candidate, nil
			}
		}
		return locateNamedGrokSession(home, string(selection))
	case ClaudeSessionSelectionLatest:
		if len(candidates) == 0 {
			return LocatedGrokSession{}, errors.New("no Grok Build session directories were found")
		}
		return candidates[0], nil
	}
	panic(fmt.Sprintf("unknown session selection %T", selection))
}

// locateNamedGrokSession finds the session directory a named id points at,
// for the ids the listing leaves out. The listing skips whatever it cannot
// make a row from, including a session whose working directory it cannot
// recover. Naming a session must say why it was skipped rather than report
// it as missing.
//
// A directory reached through a symlink is still refused, because the
// archive step stores only files that sit directly inside the harness home.
func locateNamedGrokSession(home string, nativeSessionID string) (LocatedGrokSession, error) {
	if err := core.ValidateID("Grok Build session", nativeSessionID); err != nil {
		return LocatedGrokSession{}, err
	}
	// A 2.0 directory owns its id. Grok Build 2.0 migrates a 1.0 session in
	// place and keeps its UUID, so a legacy copy beside a 2.0 directory is
	// stale, and the archive step refuses it.
	if located, found, err := locateNamedGrokAgentHostSession(home, nativeSessionID); found || err != nil {
		return located, err
	}
	sessions := filepath.Join(home, "sessions")
	rejected := []string{}
	matches := []LocatedGrokSession{}
	entries, err := os.ReadDir(sessions)
	if err != nil {
		if importDirectoryAbsent(sessions, err) {
			return LocatedGrokSession{}, fmt.Errorf("Grok Build session %s was not found under %s",
				core.RustDebugString(nativeSessionID), home)
		}
		return LocatedGrokSession{}, fmt.Errorf("read Grok Build sessions directory %s: %w", sessions, importIOError(err))
	}
	for _, entry := range entries {
		cwdDirectory := filepath.Join(sessions, entry.Name())
		sessionPath := filepath.Join(cwdDirectory, nativeSessionID)
		switch container := grokStore.Container(cwdDirectory, grokCwdDirectory).(type) {
		case namedEntryAbsent:
			continue
		case namedEntryRejected:
			// A working directory that cannot be archived is worth reporting
			// only when the named session is inside it; an unrelated symlink
			// in the sessions root says nothing about it.
			if importExists(sessionPath) {
				rejected = append(rejected, string(container))
			}
			continue
		case namedEntryImportable:
		}
		var metadata fs.FileInfo
		switch session := grokStore.Directory(sessionPath).(type) {
		case namedEntryAbsent:
			continue
		case namedEntryRejected:
			rejected = append(rejected, string(session))
			continue
		case namedEntryImportable:
			metadata = session.metadata
		}
		title, summaryCwd := grokListingMetadata(sessionPath)
		// Grok Build records the working directory in the session summary
		// and again in the name of the directory holding it. The archive is
		// collected relative to that directory, so neither may be missing.
		cwd := summaryCwd
		if cwd == nil {
			if decoded, ok := grokDecodeCwdDirname(cwdDirectory); ok {
				cwd = &decoded
			}
		}
		if cwd == nil {
			rejected = append(rejected, grokStore.NoCwd(sessionPath))
			continue
		}
		listedTitle := nativeSessionID
		if title != nil {
			listedTitle = *title
		}
		sizeBytes, err := DirectorySize(sessionPath)
		if err != nil {
			return LocatedGrokSession{}, err
		}
		matches = append(matches, LocatedGrokSession{
			Title:           listedTitle,
			NativeSessionID: nativeSessionID,
			ModifiedAt:      grokSessionModifiedAt(sessionPath, metadata),
			GitBranch:       gitBranchOrHead(*cwd),
			SizeBytes:       sizeBytes,
			Cwd:             *cwd,
			SessionPath:     sessionPath,
		})
	}
	switch {
	case len(matches) == 0 && len(rejected) > 0:
		return LocatedGrokSession{}, grokStore.CannotImport(nativeSessionID, rejected)
	case len(matches) == 0:
		return LocatedGrokSession{}, fmt.Errorf("Grok Build session %s was not found under %s",
			core.RustDebugString(nativeSessionID), sessions)
	case len(matches) == 1:
		return matches[0], nil
	}
	return LocatedGrokSession{}, fmt.Errorf("Grok Build session %s occurs in multiple working directories",
		core.RustDebugString(nativeSessionID))
}

// ListGrokSessions lists native Grok Build sessions newest first.
func ListGrokSessions(home string) ([]LocatedGrokSession, error) {
	sessions := []LocatedGrokSession{}
	err := ScanGrokSessions(home, func(progress SessionScanProgress[LocatedGrokSession]) {
		if progress.Session != nil {
			sessions = append(sessions, *progress.Session)
		}
	})
	if err != nil {
		return nil, err
	}
	return sessions, nil
}

// ScanGrokSessions scans native Grok Build sessions newest first, reporting
// after every candidate directory.
func ScanGrokSessions(home string, report func(SessionScanProgress[LocatedGrokSession])) error {
	sessions := filepath.Join(home, "sessions")
	if !importIsDir(filepath.Join(home, "agent-host", "sessions")) && !importIsDir(sessions) {
		return fmt.Errorf("Grok Build sessions directory is missing: %s", sessions)
	}
	candidates, err := grokAllCandidates(home)
	if err != nil {
		return err
	}
	sortKimiCandidatesNewestFirst(candidates)
	total := len(candidates)
	report(SessionScanProgress[LocatedGrokSession]{Scanned: 0, Total: total})
	for index, candidate := range candidates {
		sizeBytes, err := DirectorySize(candidate.sessionPath)
		if err != nil {
			return err
		}
		report(SessionScanProgress[LocatedGrokSession]{
			Scanned: index + 1,
			Total:   total,
			Session: &LocatedGrokSession{
				Title:           candidate.title,
				NativeSessionID: candidate.nativeSessionID,
				SessionPath:     candidate.sessionPath,
				ModifiedAt:      candidate.modifiedAt,
				GitBranch:       gitBranchOrHead(candidate.cwd),
				SizeBytes:       sizeBytes,
				Cwd:             candidate.cwd,
			},
		})
	}
	return nil
}

// grokAgentHostDirectory names the directories Grok Build 2.0 keeps a
// session's parent in, for a refusal.
const grokAgentHostDirectory = "agent-host directory"

// grokAgentHostMeta and grokAgentHostDatabase are the two files that make a
// Grok Build 2.0 session directory importable.
const (
	grokAgentHostMeta     = "meta.json"
	grokAgentHostDatabase = "session.sqlite"
)

// grokAllCandidates lists the importable sessions of both stores: Grok Build
// 2.0's `agent-host/sessions/<uuid>` first, then 1.0's
// `sessions/<encoded-cwd>/<uuid>`. 2.0 migrates a session in place and keeps
// its UUID, so a 1.0 directory whose id has a 2.0 directory, even an
// unreadable one, is a stale copy. The archive step refuses it, so the listing
// leaves it out and the by-id lookup says why the 2.0 directory was refused.
func grokAllCandidates(home string) ([]kimiScanCandidate, error) {
	if _, _, reason := grokAgentHostRoot(home); reason != "" {
		// Capture inspects agent-host/sessions without following links before
		// accepting any legacy session, so an unusable 2.0 root makes every
		// session under home unimportable.
		slog.Debug("skipped Grok Build sessions due to unusable 2.0 root", "reason", reason)
		return []kimiScanCandidate{}, nil
	}
	candidates, err := grokAgentHostCandidates(home)
	if err != nil {
		return nil, err
	}
	legacy, err := grokCandidates(filepath.Join(home, "sessions"))
	if err != nil {
		return nil, err
	}
	for _, candidate := range legacy {
		if _, err := os.Lstat(filepath.Join(home, "agent-host", "sessions", candidate.nativeSessionID)); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// grokAgentHostRoot is `agent-host/sessions` when it can be archived: each of
// the two directories must be a real directory, not a symlink. ok is false
// when there is nothing to list, and reason says why a present directory is
// refused.
func grokAgentHostRoot(home string) (sessions string, ok bool, reason string) {
	for _, directory := range []string{filepath.Join(home, "agent-host"), filepath.Join(home, "agent-host", "sessions")} {
		switch container := grokStore.Container(directory, grokAgentHostDirectory).(type) {
		case namedEntryAbsent:
			return "", false, ""
		case namedEntryRejected:
			return "", false, string(container)
		case namedEntryImportable:
		}
	}
	return filepath.Join(home, "agent-host", "sessions"), true, ""
}

// grokAgentHostCandidates walks `agent-host/sessions/<session-uuid>`. A
// directory that is not importable is left out, so the listing offers only
// sessions that can be imported and the by-id lookup reports why one is
// missing.
func grokAgentHostCandidates(home string) ([]kimiScanCandidate, error) {
	candidates := []kimiScanCandidate{}
	sessions, ok, reason := grokAgentHostRoot(home)
	if !ok {
		if reason != "" {
			slog.Debug("skipped the Grok Build 2.0 session store", "reason", reason)
		}
		return candidates, nil
	}
	entries, err := os.ReadDir(sessions)
	if err != nil {
		if importDirectoryAbsent(sessions, err) {
			return candidates, nil
		}
		return nil, importIOError(err)
	}
	for _, entry := range entries {
		nativeSessionID := entry.Name()
		if !utf8.ValidString(nativeSessionID) || core.ValidateID("Grok Build session", nativeSessionID) != nil {
			continue
		}
		sessionPath := filepath.Join(sessions, nativeSessionID)
		metadata, err := os.Lstat(sessionPath)
		if err != nil {
			return nil, importIOError(err)
		}
		if core.ModeIsLink(metadata.Mode()) || !metadata.IsDir() {
			continue
		}
		candidate, reason := grokAgentHostSession(sessionPath, nativeSessionID, metadata)
		if reason != "" {
			slog.Debug("skipped a Grok Build 2.0 session", "reason", reason)
			continue
		}
		candidates = append(candidates, candidate)
	}
	return candidates, nil
}

// locateNamedGrokAgentHostSession finds the 2.0 directory a named id points
// at. found is false only when the id has no 2.0 directory, and then the
// legacy store is searched. An existing 2.0 directory is never passed over:
// it is returned, or refused with the reason.
func locateNamedGrokAgentHostSession(home string, nativeSessionID string) (located LocatedGrokSession, found bool, err error) {
	sessions, ok, reason := grokAgentHostRoot(home)
	if !ok {
		// Capture rejects any Grok session under home when agent-host or
		// agent-host/sessions is a symlink or non-directory, even if the named
		// ID is absent from the link target.
		if reason != "" {
			return LocatedGrokSession{}, true, grokStore.CannotImport(nativeSessionID, []string{reason})
		}
		return LocatedGrokSession{}, false, nil
	}
	sessionPath := filepath.Join(sessions, nativeSessionID)
	var metadata fs.FileInfo
	switch session := grokStore.Directory(sessionPath).(type) {
	case namedEntryAbsent:
		return LocatedGrokSession{}, false, nil
	case namedEntryRejected:
		return LocatedGrokSession{}, true, grokStore.CannotImport(nativeSessionID, []string{string(session)})
	case namedEntryImportable:
		metadata = session.metadata
	}
	candidate, reason := grokAgentHostSession(sessionPath, nativeSessionID, metadata)
	if reason != "" {
		return LocatedGrokSession{}, true, grokStore.CannotImport(nativeSessionID, []string{reason})
	}
	sizeBytes, err := DirectorySize(sessionPath)
	if err != nil {
		return LocatedGrokSession{}, true, err
	}
	return LocatedGrokSession{
		Title:           candidate.title,
		NativeSessionID: nativeSessionID,
		ModifiedAt:      candidate.modifiedAt,
		GitBranch:       gitBranchOrHead(candidate.cwd),
		SizeBytes:       sizeBytes,
		Cwd:             candidate.cwd,
		SessionPath:     sessionPath,
	}, true, nil
}

// grokAgentHostSession reads one 2.0 session directory. reason is empty when
// it is importable and otherwise says why it is not. The directory must hold
// a regular `meta.json` and `session.sqlite` (a symlink is no file to
// archive), and the meta must record an absolute first workspace path: the
// archive is collected relative to that directory.
func grokAgentHostSession(sessionPath string, nativeSessionID string, metadata fs.FileInfo) (kimiScanCandidate, string) {
	files := map[string]fs.FileInfo{}
	for _, name := range []string{grokAgentHostMeta, grokAgentHostDatabase} {
		path := filepath.Join(sessionPath, name)
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return kimiScanCandidate{}, fmt.Sprintf("Grok Build 2.0 session %s is incomplete: %s is missing", sessionPath, name)
		case err != nil:
			return kimiScanCandidate{}, cannotRead(path, err)
		case !info.Mode().IsRegular():
			return kimiScanCandidate{}, fmt.Sprintf("%s is not a regular file; %s", path, grokStore.onlyStoredDirectly())
		}
		files[name] = info
	}
	data, err := os.ReadFile(filepath.Join(sessionPath, grokAgentHostMeta))
	if err != nil {
		return kimiScanCandidate{}, cannotRead(filepath.Join(sessionPath, grokAgentHostMeta), err)
	}
	meta, err := jsonvalue.Parse(data)
	if err != nil {
		return kimiScanCandidate{}, fmt.Sprintf("%s is not valid JSON", filepath.Join(sessionPath, grokAgentHostMeta))
	}
	var cwd string
	if paths, ok := importJSONArray(importJSONGet(meta, "workspacePaths")); ok && len(paths) > 0 {
		if text, ok := paths[0].(string); ok && core.IsAbsoluteOnHostOrTarget(text) {
			cwd = text
		}
	}
	if cwd == "" {
		return kimiScanCandidate{}, grokStore.NoCwd(sessionPath)
	}
	title := nativeSessionID
	if text, ok := importJSONStr(importJSONGet(meta, "title")); ok {
		if normalized, ok := normalizeNativeTitle(text); ok {
			title = normalized
		}
	}
	// A write-ahead-log commit is newer than the database file, so a live
	// session sorts by it.
	modifiedAt := metadata.ModTime()
	for _, info := range files {
		if info.ModTime().After(modifiedAt) {
			modifiedAt = info.ModTime()
		}
	}
	if info, err := os.Stat(filepath.Join(sessionPath, grokAgentHostDatabase+"-wal")); err == nil && info.ModTime().After(modifiedAt) {
		modifiedAt = info.ModTime()
	}
	switch updated := importJSONIndex(meta, "updatedAtMs").(type) {
	case int64:
		if at := time.UnixMilli(updated); updated > 0 && at.After(modifiedAt) {
			modifiedAt = at
		}
	case uint64:
		if updated > 0 && updated <= math.MaxInt64 {
			if at := time.UnixMilli(int64(updated)); at.After(modifiedAt) {
				modifiedAt = at
			}
		}
	}
	return kimiScanCandidate{
		nativeSessionID: nativeSessionID,
		sessionPath:     sessionPath,
		modifiedAt:      modifiedAt,
		title:           title,
		cwd:             cwd,
	}, ""
}

// grokCandidates walks `sessions/<encoded-cwd>/<session-uuid>`. The sessions
// root also holds the shared search index and lock files, which are not
// sessions.
//
// A working directory the import could not archive is left out, so the
// listing offers only sessions that can actually be imported and the by-id
// lookup is left to report why one is missing from it.
func grokCandidates(sessions string) ([]kimiScanCandidate, error) {
	candidates := []kimiScanCandidate{}
	// Profiles used only by workers may never have created a local history.
	entries, err := os.ReadDir(sessions)
	if err != nil {
		if importDirectoryAbsent(sessions, err) {
			return candidates, nil
		}
		return nil, importIOError(err)
	}
	for _, cwdEntry := range entries {
		cwdDirectory := filepath.Join(sessions, cwdEntry.Name())
		switch container := grokStore.Container(cwdDirectory, grokCwdDirectory).(type) {
		case namedEntryAbsent:
			continue
		case namedEntryRejected:
			slog.Debug("skipped a Grok Build working directory", "reason", string(container))
			continue
		case namedEntryImportable:
		}
		decodedCwd, hasDecodedCwd := grokDecodeCwdDirname(cwdDirectory)
		sessionEntries, err := os.ReadDir(cwdDirectory)
		if err != nil {
			return nil, importIOError(err)
		}
		for _, sessionEntry := range sessionEntries {
			sessionPath := filepath.Join(cwdDirectory, sessionEntry.Name())
			metadata, err := os.Lstat(sessionPath)
			if err != nil {
				return nil, importIOError(err)
			}
			if core.ModeIsLink(metadata.Mode()) || !metadata.IsDir() {
				continue
			}
			nativeSessionID := sessionEntry.Name()
			if !utf8.ValidString(nativeSessionID) || core.ValidateID("Grok Build session", nativeSessionID) != nil {
				continue
			}
			title, summaryCwd := grokListingMetadata(sessionPath)
			var cwd string
			switch {
			case summaryCwd != nil:
				cwd = *summaryCwd
			case hasDecodedCwd:
				cwd = decodedCwd
			default:
				continue
			}
			listedTitle := nativeSessionID
			if title != nil {
				listedTitle = *title
			}
			candidates = append(candidates, kimiScanCandidate{
				nativeSessionID: nativeSessionID,
				modifiedAt:      grokSessionModifiedAt(sessionPath, metadata),
				title:           listedTitle,
				cwd:             cwd,
				sessionPath:     sessionPath,
			})
		}
	}
	return candidates, nil
}

// grokDecodeCwdDirname decodes Grok Build's session-directory name: the
// URL-encoded working directory, or a `{slug}-{hash}` form for a long path
// that keeps the real value in a `.cwd` file. Mirrors
// `decode_cwd_from_dirname` in grok-build.
func grokDecodeCwdDirname(directory string) (string, bool) {
	name, ok := importPathFileName(directory)
	if !ok || !utf8.ValidString(name) {
		return "", false
	}
	if decoded, ok := urlDecode(name); ok && strings.HasPrefix(decoded, "/") {
		return decoded, true
	}
	recorded, err := os.ReadFile(filepath.Join(directory, ".cwd"))
	if err != nil || !utf8.Valid(recorded) {
		return "", false
	}
	trimmed := strings.TrimSpace(string(recorded))
	if !strings.HasPrefix(trimmed, "/") {
		return "", false
	}
	return trimmed, true
}

// urlDecode is percent-decoding for the session-directory name. false when
// the text is not valid percent-encoded UTF-8, which means it is not a cwd
// key.
func urlDecode(value string) (string, bool) {
	decoded := make([]byte, 0, len(value))
	for index := 0; index < len(value); {
		if value[index] != '%' {
			decoded = append(decoded, value[index])
			index++
			continue
		}
		if index+3 > len(value) {
			return "", false
		}
		hex := value[index+1 : index+3]
		// Rust's `u8::from_str_radix` accepts a leading `+`.
		digits := strings.TrimPrefix(hex, "+")
		if digits == "" || strings.HasPrefix(digits, "+") || strings.HasPrefix(digits, "-") {
			return "", false
		}
		parsed, err := strconv.ParseUint(digits, 16, 8)
		if err != nil {
			return "", false
		}
		decoded = append(decoded, byte(parsed))
		index += 3
	}
	if !utf8.Valid(decoded) {
		return "", false
	}
	return string(decoded), true
}

// grokListingMetadata is the listing title and cwd from `summary.json`, each
// nil when absent. Never fails the whole scan: an unreadable session is
// listed with what could be recovered.
func grokListingMetadata(sessionPath string) (title *string, cwd *string) {
	var summary any
	if data, err := os.ReadFile(filepath.Join(sessionPath, "summary.json")); err == nil {
		if parsed, err := jsonvalue.Parse(data); err == nil {
			summary = parsed
		}
	}
	if text, ok := importJSONStr(importJSONGet(summary, "session_summary")); ok {
		if normalized, ok := normalizeNativeTitle(text); ok {
			title = &normalized
		}
	}
	if text, ok := importJSONStr(importJSONPointer(summary, "info", "cwd")); ok && core.IsAbsoluteOnHostOrTarget(text) {
		cwd = &text
	}
	return title, cwd
}

func grokSessionModifiedAt(sessionPath string, metadata fs.FileInfo) time.Time {
	modifiedAt := metadata.ModTime()
	for _, name := range []string{chatHistory, "events.jsonl", "summary.json"} {
		if info, err := os.Stat(filepath.Join(sessionPath, name)); err == nil && info.ModTime().After(modifiedAt) {
			modifiedAt = info.ModTime()
		}
	}
	return modifiedAt
}
