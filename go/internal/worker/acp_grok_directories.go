// Grok Build 2.0 workspace directories.
//
// Grok Build 2.0 (`initialize._meta.grokShell == false`) takes
// `additionalDirectories` without advertising the capability, and it keeps the
// session's `workspacePaths` (the working directory first) in two places under
// its home: `agent-host/sessions/<id>/meta.json` and, once cached, the
// `agentHostDaemon:execConfig:<id>` row of `agent-host/data.sqlite`. The row
// wins over the file, and `session/resume` must send extras equal to
// `workspacePaths[1:]` in order. This file is the one owner of that fact:
// selectGrokWorkspaceDirectories decides the list, and prepareGrokBridge makes
// the stored state agree with it before the process starts.

package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// grokPreparedReopen is what finalizeSessionBridge decided for reopening one
// Grok Build session on this bridge.
type grokPreparedReopen struct {
	// isV2: the session already has its 2.0 store, so its stored workspace
	// paths now equal the working directory plus accepted.
	isV2 bool
	// accepted is what `session/resume` sends as `additionalDirectories`.
	accepted []string
	// notice names what was withheld or deferred.
	notice *l10n.Message
}

// grokPath is a path split for comparison: the volume (Windows only) and the
// normal components, both lower-cased on Windows.
type grokPath struct {
	volume string
	parts  []string
}

func grokComponents(path string, separators string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return strings.ContainsRune(separators, r) })
}

// grokPathOf splits a resolved path by the rules of one platform. Windows
// compares volumes and components without regard to case.
func grokPathOf(path string, windows bool) grokPath {
	if !windows {
		var parts []string
		for _, part := range grokComponents(path, "/") {
			if part != "." {
				parts = append(parts, part)
			}
		}
		return grokPath{parts: parts}
	}
	path = strings.ReplaceAll(path, "/", `\`)
	if len(path) >= 8 && strings.EqualFold(path[:8], `\\?\UNC\`) {
		path = `\\` + path[8:]
	} else {
		path = strings.TrimPrefix(path, `\\?\`)
	}
	volume, rest := "", path
	switch {
	case strings.HasPrefix(path, `\\`):
		segments := strings.Split(strings.TrimLeft(path, `\`), `\`)
		if len(segments) >= 2 {
			volume = `\\` + segments[0] + `\` + segments[1]
			rest = strings.Join(segments[2:], `\`)
		}
	case len(path) >= 2 && path[1] == ':':
		volume, rest = path[:2], path[2:]
	}
	var parts []string
	for _, part := range grokComponents(rest, `\`) {
		if part != "." {
			parts = append(parts, strings.ToLower(part))
		}
	}
	return grokPath{volume: strings.ToLower(volume), parts: parts}
}

// within: p is base or lies below it.
func (p grokPath) within(base grokPath) bool {
	return p.volume == base.volume && len(p.parts) >= len(base.parts) &&
		slices.Equal(p.parts[:len(base.parts)], base.parts)
}

// sharesParentWith: both sit directly inside the same directory.
func (p grokPath) sharesParentWith(other grokPath) bool {
	return p.volume == other.volume && len(p.parts) > 0 && len(p.parts) == len(other.parts) &&
		slices.Equal(p.parts[:len(p.parts)-1], other.parts[:len(other.parts)-1])
}

func grokIsAbsolute(path string, windows bool) bool {
	if !windows {
		return strings.HasPrefix(path, "/")
	}
	if strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//") {
		return true
	}
	return len(path) >= 3 && path[1] == ':' && (path[2] == '\\' || path[2] == '/')
}

// grokTrimSeparators drops trailing separators except on a root.
func grokTrimSeparators(path string, windows bool) string {
	separators := "/"
	if windows {
		separators = `\/`
	}
	trimmed := strings.TrimRight(path, separators)
	switch {
	case trimmed == "":
		return path[:min(1, len(path))]
	case windows && len(trimmed) == 2 && trimmed[1] == ':':
		return trimmed + `\`
	}
	return trimmed
}

func grokResolveHost(path string) (string, error) {
	absolute, err := core.AbsolutePath(path)
	if err != nil {
		return "", err
	}
	return core.EvalSymlinks(absolute)
}

// selectGrokWorkspaceDirectories chooses the directories a Grok Build 2.0
// session keeps: the canonical working directory and the canonical additional
// directories it takes, in launch order. Grok Build refuses a session whose
// directories overlap and one whose directories all sit directly inside one
// parent, so those are withheld here and named in the notice.
func selectGrokWorkspaceDirectories(spec *LaunchSpec) (string, []string, *l10n.Message, error) {
	return selectGrokWorkspaceDirectoriesOn(spec, runtime.GOOS == "windows", grokResolveHost)
}

func selectGrokWorkspaceDirectoriesOn(spec *LaunchSpec, windows bool, resolve func(string) (string, error)) (string, []string, *l10n.Message, error) {
	clean := func(path string) (string, error) {
		resolved, err := resolve(path)
		if err != nil {
			return "", err
		}
		return grokTrimSeparators(resolved, windows), nil
	}
	cwd, err := clean(spec.Cwd)
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolve the working directory %q of the %s session: %w", spec.Cwd, spec.Harness.DisplayName(), err)
	}
	cwdPath := grokPathOf(cwd, windows)
	type candidate struct {
		original, resolved string
		path               grokPath
	}
	var accepted []candidate
	var unresolved, overlapping, siblings []string
	for _, original := range spec.AdditionalDirectories {
		joined := original
		if !grokIsAbsolute(joined, windows) {
			joined = core.Join(spec.Cwd, joined)
		}
		resolved, err := clean(joined)
		if err != nil {
			unresolved = append(unresolved, original)
			continue
		}
		path := grokPathOf(resolved, windows)
		covering := func(other candidate) bool { return path.within(other.path) }
		switch {
		case path.within(cwdPath) || slices.ContainsFunc(accepted, covering):
			// The agent already reaches it through an earlier root, so
			// nothing is lost.
			continue
		case cwdPath.within(path) || slices.ContainsFunc(accepted, func(other candidate) bool { return other.path.within(path) }):
			overlapping = append(overlapping, original)
			continue
		}
		accepted = append(accepted, candidate{original: original, resolved: resolved, path: path})
	}
	if len(accepted) > 0 && len(cwdPath.parts) > 0 &&
		slices.IndexFunc(accepted, func(entry candidate) bool { return !entry.path.sharesParentWith(cwdPath) }) < 0 {
		for _, entry := range accepted {
			siblings = append(siblings, entry.original)
		}
		accepted = nil
	}
	var resolved []string
	for _, entry := range accepted {
		resolved = append(resolved, entry.resolved)
	}
	return cwd, resolved, grokWithheldNotice(spec, unresolved, overlapping, siblings), nil
}

// grokWithheldNotice words what the selection left out, by reason, or is nil
// when nothing was left out.
func grokWithheldNotice(spec *LaunchSpec, unresolved, overlapping, siblings []string) *l10n.Message {
	name := spec.Harness.DisplayName()
	var notice *l10n.Message
	add := func(message l10n.Message) {
		if notice == nil {
			notice = &message
			return
		}
		joined := l10n.Msg("%s %s", *notice, message)
		notice = &joined
	}
	if len(unresolved) > 0 {
		add(l10n.Msg("%s could not open these additional directories, so this session starts without them: %s. The agent may not be able to read or write these directories.",
			name, describeAdditionalDirectories(spec, unresolved)))
	}
	if len(overlapping) > 0 {
		add(l10n.Msg("%s does not accept additional directories that contain the working directory or another additional directory, so this session starts without them: %s. The agent may not be able to read or write these directories.",
			name, describeAdditionalDirectories(spec, overlapping)))
	}
	if len(siblings) > 0 {
		add(l10n.Msg("%s does not accept additional directories when every directory of the session sits directly inside the same parent directory, so this session starts without them: %s. The agent may not be able to read or write these directories.",
			name, describeAdditionalDirectories(spec, siblings)))
	}
	return notice
}

// grokLegacyReopenNotice words the additional directories a reopened 1.0
// session cannot take yet.
func grokLegacyReopenNotice(spec *LaunchSpec) l10n.Message {
	return l10n.Msg("%s first migrates this session from its older storage format, so it opens without these additional directories: %s. They apply the next time the session is reopened.",
		spec.Harness.DisplayName(), describeAdditionalDirectories(spec, spec.AdditionalDirectories))
}

// grokSessionDirectories is sessionDirectoriesNegotiate for Grok Build 2.0.
func grokSessionDirectories(spec *LaunchSpec) SessionDirectories {
	if spec.ResumeSession != nil {
		switch reopen := spec.grokReopen; {
		case reopen != nil && reopen.isV2:
			return SessionDirectories{Accepted: slices.Clone(reopen.accepted), Notice: reopen.notice}
		case reopen != nil:
			return SessionDirectories{Accepted: []string{}, Notice: reopen.notice}
		case len(spec.AdditionalDirectories) > 0:
			notice := grokLegacyReopenNotice(spec)
			return SessionDirectories{Accepted: []string{}, Notice: &notice}
		}
		return SessionDirectories{Accepted: []string{}}
	}
	if len(spec.AdditionalDirectories) == 0 {
		return SessionDirectories{Accepted: []string{}}
	}
	_, accepted, notice, err := selectGrokWorkspaceDirectories(spec)
	if err != nil {
		return SessionDirectories{Err: err}
	}
	return SessionDirectories{Accepted: accepted, Notice: notice}
}

// prepareGrokBridge makes a Grok Build session's stored workspace paths agree
// with this launch before the process starts, and records what
// `session/resume` must send. It writes only inside a home this session
// staged (root is its worker root) and fails the launch rather than reopen
// with stale roots. A session with no 2.0 store yet is a 1.0 session: Grok
// Build migrates it on this first resume, and the directories wait for the
// next one.
func prepareGrokBridge(launch *LaunchSpec, root string, environment map[string]string) (err error) {
	if launch.Harness != core.HarnessKindGrok || launch.ResumeSession == nil {
		return nil
	}
	nativeID := *launch.ResumeSession
	if err := core.ValidateID("Grok Build session", nativeID); err != nil {
		return err
	}
	home, _ := core.LookupEnvironment(environment, launch.Harness.HomeEnv())
	sessionID, _ := core.LookupEnvironment(environment, "MJ_SESSION_ID")
	if home == "" || !privateStagedHome(root, sessionID, home) {
		return fmt.Errorf("refusing to reopen Grok Build session %s: its home %q is not a profile this session staged, so its workspace directories cannot be reconciled safely", nativeID, home)
	}
	confinedHome, err := core.ConfinedDirOpenRoot(home)
	if err != nil {
		return fmt.Errorf("open the Grok Build home: %w", err)
	}
	if confinedHome == nil {
		launch.grokReopen = &grokPreparedReopen{}
		return nil
	}
	defer closeGrokDirectory(confinedHome, &err)
	sessionDir, err := confinedHome.OpenDir(core.Join("agent-host", core.Join("sessions", nativeID)))
	if err != nil {
		return fmt.Errorf("open the Grok Build session store: %w", err)
	}
	if sessionDir == nil {
		reopen := &grokPreparedReopen{}
		if len(launch.AdditionalDirectories) > 0 {
			notice := grokLegacyReopenNotice(launch)
			reopen.notice = &notice
		}
		launch.grokReopen = reopen
		return nil
	}
	defer closeGrokDirectory(sessionDir, &err)

	metaBytes, err := sessionDir.ReadBytes("meta.json")
	if err != nil {
		return fmt.Errorf("read the Grok Build session metadata: %w", err)
	}
	if metaBytes == nil {
		return fmt.Errorf("the Grok Build session store %s has no meta.json", sessionDir.Path())
	}
	database, err := sessionDir.ReadBytesLimit("session.sqlite", 1)
	if err != nil {
		return fmt.Errorf("read the Grok Build session database: %w", err)
	}
	if database == nil {
		return fmt.Errorf("the Grok Build session store %s has no session.sqlite", sessionDir.Path())
	}

	cwd, accepted, notice, err := selectGrokWorkspaceDirectories(launch)
	if err != nil {
		return err
	}
	desired := append([]string{cwd}, accepted...)

	parsed, err := jsonvalue.Parse(metaBytes)
	if err != nil {
		return fmt.Errorf("parse %s: %w", core.Join(sessionDir.Path(), "meta.json"), err)
	}
	meta, ok := parsed.(jsonvalue.Object)
	if !ok {
		return fmt.Errorf("%s is not a JSON object", core.Join(sessionDir.Path(), "meta.json"))
	}
	stored, _ := meta.Get("workspacePaths")
	if !grokWorkspacePathsEqual(stored, desired) {
		values := make([]any, len(desired))
		for i, path := range desired {
			values[i] = path
		}
		meta.Set("workspacePaths", values)
		encoded, err := jsonvalue.Marshal(meta)
		if err != nil {
			return fmt.Errorf("encode the Grok Build session metadata: %w", err)
		}
		if err := sessionDir.WriteAtomically("meta.json", encoded, core.PublishReplace); err != nil {
			return fmt.Errorf("update the Grok Build session metadata: %w", err)
		}
	}
	if err := grokReconcileExecConfig(confinedHome, nativeID, desired); err != nil {
		return err
	}
	launch.grokReopen = &grokPreparedReopen{isV2: true, accepted: accepted, notice: notice}
	return nil
}

func closeGrokDirectory(directory *core.ConfinedDir, err *error) {
	if closeErr := directory.Close(); closeErr != nil && *err == nil {
		*err = closeErr
	}
}

// grokWorkspacePathsEqual: value is a list of exactly these strings.
func grokWorkspacePathsEqual(value any, desired []string) bool {
	list, ok := value.([]any)
	if !ok || len(list) != len(desired) {
		return false
	}
	for i, item := range list {
		if text, ok := item.(string); !ok || text != desired[i] {
			return false
		}
	}
	return true
}

// grokExecConfigKey is the row of `agent-host/data.sqlite` that caches one
// session's execution configuration, including its workspace paths.
func grokExecConfigKey(nativeID string) string { return "agentHostDaemon:execConfig:" + nativeID }

// grokReconcileExecConfig deletes the cached execution configuration of the
// session when its workspace paths differ from desired (or cannot be read),
// so Grok Build rebuilds it from meta.json. It writes nothing when the row is
// absent or already agrees.
func grokReconcileExecConfig(home *core.ConfinedDir, nativeID string, desired []string) (err error) {
	agentHost, err := home.OpenDir("agent-host")
	if err != nil {
		return fmt.Errorf("open the Grok Build agent-host directory: %w", err)
	}
	if agentHost == nil {
		return nil
	}
	defer closeGrokDirectory(agentHost, &err)
	probe, err := agentHost.ReadBytesLimit("data.sqlite", 1)
	if err != nil {
		return fmt.Errorf("read the Grok Build agent-host database: %w", err)
	}
	if probe == nil {
		return nil
	}
	path := core.Join(agentHost.Path(), "data.sqlite")
	db, err := sql.Open("sqlite", core.SQLiteFileURI(path, "mode=rw&_pragma=busy_timeout(5000)"))
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", path, closeErr)
		}
	}()
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'ItemTable'`).Scan(&tables); err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	if tables == 0 {
		return nil
	}
	key := grokExecConfigKey(nativeID)
	var value []byte
	switch err := db.QueryRowContext(ctx, `SELECT value FROM ItemTable WHERE key = ?`, key).Scan(&value); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("read the cached Grok Build configuration in %s: %w", path, err)
	}
	if parsed, parseErr := jsonvalue.Parse(value); parseErr == nil {
		if config, ok := parsed.(jsonvalue.Object); ok {
			if stored, _ := config.Get("workspacePaths"); grokWorkspacePathsEqual(stored, desired) {
				return nil
			}
		}
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM ItemTable WHERE key = ?`, key); err != nil {
		return fmt.Errorf("clear the cached Grok Build configuration in %s: %w", path, err)
	}
	return nil
}
