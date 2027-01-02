// Port of mj-checkpoint/src/checkpoint/native_scan.rs.

package checkpoint

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// codexProbeFloorSlackMs is the clock-skew slack subtracted from a Codex
// session's own creation time before it is used as an mtime floor for
// content probes.
const codexProbeFloorSlackMs int64 = 48 * 3600 * 1000

const codexScanCacheFile = "codex-scan-cache.json"

// NoSessionArtifacts is how a checkpoint export fails when the harness saved
// nothing for a native session that received a prompt. The controller
// recognizes it in the export's stderr to tell the caller what happened.
const NoSessionArtifacts = "no session artifacts found"

// codexScanCache records rollouts whose `session_meta` header named a
// different resumable thread. Codex writes that header once, when it creates
// the file, so a negative verdict never turns positive and is safe to
// remember across exports.
//
// NotOurs is a set (Rust BTreeSet<PathBuf>); it serializes as a list in
// Rust path order.
type codexScanCache struct {
	SessionID string
	NotOurs   map[string]struct{}
}

type codexScanCacheWire struct {
	SessionID string   `json:"session_id"`
	NotOurs   []string `json:"not_ours"`
}

// MarshalJSON writes NotOurs as a list sorted as Rust orders paths.
func (c codexScanCache) MarshalJSON() ([]byte, error) {
	notOurs := make([]string, 0, len(c.NotOurs))
	for path := range c.NotOurs {
		notOurs = append(notOurs, path)
	}
	sort.Slice(notOurs, func(i, j int) bool { return checkpointPathCompare(notOurs[i], notOurs[j]) < 0 })
	return checkpointMarshal(codexScanCacheWire{SessionID: c.SessionID, NotOurs: notOurs})
}

// UnmarshalJSON refuses unknown fields (serde deny_unknown_fields).
func (c *codexScanCache) UnmarshalJSON(data []byte) error {
	var wire codexScanCacheWire
	if err := checkpointStrictDecode(data, &wire, true); err != nil {
		return err
	}
	*c = codexScanCacheEmpty(wire.SessionID)
	// Keys are compared as Rust compares paths, by component.
	for _, path := range wire.NotOurs {
		c.NotOurs[checkpointNormalize(path)] = struct{}{}
	}
	return nil
}

func codexScanCacheEmpty(sessionID string) codexScanCache {
	return codexScanCache{SessionID: sessionID, NotOurs: map[string]struct{}{}}
}

// codexProbeContext is everything that lets the Codex walk skip a content
// probe.
type codexProbeContext struct {
	// floorMs: rollouts modified before this unix-ms instant cannot belong
	// to the session, so they are never opened. nil disables the gate.
	floorMs *int64
	cache   *codexScanCache
}

// loadCodexScanCache: a missing, unreadable, corrupt, or foreign-session
// cache is not an error: the cache only ever saves work, so falling back to
// an empty one is correct.
func loadCodexScanCache(relayRoot string, sessionID string) codexScanCache {
	body, err := os.ReadFile(core.Join(relayRoot, codexScanCacheFile))
	if err == nil {
		var cache codexScanCache
		if json.Unmarshal(body, &cache) == nil && cache.SessionID == sessionID {
			return cache
		}
	}
	return codexScanCacheEmpty(sessionID)
}

func saveCodexScanCache(relayRoot string, cache *codexScanCache) error {
	body, err := checkpointMarshal(cache)
	if err != nil {
		return err
	}
	if err := writePrivateFile(relayRoot, codexScanCacheFile, body, 0o600); err != nil {
		return fmt.Errorf("write Codex scan cache %s: %w", core.Join(relayRoot, codexScanCacheFile), err)
	}
	return nil
}

// uuidV7TimestampMs: Codex native session IDs are UUIDv7, whose leading 48
// bits hold the session's creation time in unix milliseconds.
func uuidV7TimestampMs(id string) (int64, bool) {
	groups := strings.Split(id, "-")
	widths := []int{8, 4, 4, 4, 12}
	if len(groups) != len(widths) {
		return 0, false
	}
	for i, group := range groups {
		if len(group) != widths[i] || strings.TrimLeft(group, "0123456789abcdef") != "" {
			return 0, false
		}
	}
	if !strings.HasPrefix(groups[2], "7") {
		return 0, false
	}
	millis, err := strconv.ParseInt(groups[0]+groups[1], 16, 64)
	return millis, err == nil
}

// unixMillis is a time as signed unix milliseconds, truncated toward zero
// as Rust's Duration::as_millis is on either side of the epoch.
func unixMillis(t time.Time) (int64, bool) {
	seconds, nanos := t.Unix(), int64(t.Nanosecond())
	if seconds < 0 && nanos > 0 {
		seconds++
		nanos -= int64(time.Second)
	}
	if seconds > math.MaxInt64/1000 || seconds < math.MinInt64/1000 {
		return 0, false
	}
	return seconds*1000 + nanos/int64(time.Millisecond), true
}

func CollectNativeArtifacts(harness core.HarnessKind, home string, sessionID string, allowEmpty bool) ([]core.NativeArtifact, error) {
	return collectNativeArtifactsCached(harness, home, sessionID, allowEmpty, nil)
}

// NativeSyncArtifact is a selected artifact and its transfer strategy.
// Transformed databases and generated bytes are derived; other files are live
// sources.
type NativeSyncArtifact struct {
	Artifact core.NativeArtifact
	SyncType core.SyncType
	Derived  bool
}

// CollectNativeSyncArtifacts selects the native artifacts of a live sync and
// how each is transferred. A SQLite database is snapshotted into staging
// rather than into memory.
func CollectNativeSyncArtifacts(ctx context.Context, harness core.HarnessKind, home string, sessionID string, allowEmpty bool, staging string) ([]NativeSyncArtifact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	artifacts, err := collectNativeArtifactsImpl(ctx, harness, home, sessionID, allowEmpty, nil, &staging)
	if err != nil {
		return nil, err
	}
	synced := make([]NativeSyncArtifact, 0, len(artifacts))
	for _, artifact := range artifacts {
		if err := core.LiveSyncProgress(ctx); err != nil {
			return nil, err
		}
		path := artifact.RelativePath
		name, _ := checkpointFileName(path)
		if !utf8.ValidString(name) {
			name = ""
		}
		database := isSqliteNativeDatabase(harness, path)
		_, isBytes := artifact.Data.(core.NativeArtifactDataBytes)
		derived := (database && harness == core.HarnessKindOpenCode) || isBytes
		var syncType core.SyncType
		switch {
		case database:
			syncType = core.SyncTypeSqlitePages
		case derived:
			syncType = core.SyncTypeWholeFile
		case harness == core.HarnessKindDsh && strings.HasSuffix(name, ".jsonl.zstd"):
			syncType = core.SyncTypeCompressedAppendLog
		case (harness == core.HarnessKindClaude || harness == core.HarnessKindCodex ||
			harness == core.HarnessKindMuse || harness == core.HarnessKindMuseNative ||
			harness == core.HarnessKindAntigravity) &&
			strings.HasSuffix(name, ".jsonl") && !isProjectMemoryArtifact(path):
			syncType = core.SyncTypeAppendLog
		default:
			syncType = core.SyncTypeWholeFile
		}
		synced = append(synced, NativeSyncArtifact{Artifact: artifact, SyncType: syncType, Derived: derived})
	}
	return synced, ctx.Err()
}

func collectNativeArtifactsCached(harness core.HarnessKind, home string, sessionID string, allowEmpty bool, cache *codexScanCache) ([]core.NativeArtifact, error) {
	return collectNativeArtifactsImpl(context.Background(), harness, home, sessionID, allowEmpty, cache, nil)
}

func collectNativeArtifactsImpl(ctx context.Context, harness core.HarnessKind, home string, sessionID string, allowEmpty bool, cache *codexScanCache, staging *string) ([]core.NativeArtifact, error) {
	if err := ValidateComponent(sessionID, "native session ID"); err != nil {
		return nil, err
	}
	roots := harness.NativeSessionDirs()
	var probe codexProbeContext
	if harness == core.HarnessKindCodex {
		if createdMs, ok := uuidV7TimestampMs(sessionID); ok {
			floor := createdMs - codexProbeFloorSlackMs
			probe.floorMs = &floor
		}
		probe.cache = cache
	}
	output := []core.NativeArtifact{}
	if harness == core.HarnessKindGrok {
		agentHostDir, exists, err := inspectGrokAgentHostDir(home, sessionID)
		if err != nil {
			return nil, err
		}
		if exists {
			if err := collectNativeTree(ctx, harness, home, agentHostDir, sessionID, true, &probe, &output, staging); err != nil {
				return nil, err
			}
			if !grokHasAgentHostPairFor(nativeArtifactPaths(output), sessionID) {
				return nil, fmt.Errorf("Grok Build 2.0 session %s is incomplete (missing meta.json or session.sqlite); refusing to archive a partial store or fall back to legacy history", sessionID)
			}
		} else {
			legacyRoot := core.Join(home, "sessions")
			if checkpointIsDir(legacyRoot) {
				if err := collectNativeTree(ctx, harness, home, legacyRoot, sessionID, false, &probe, &output, staging); err != nil {
					return nil, err
				}
			}
		}
	} else {
		for _, relative := range roots {
			root := core.Join(home, relative)
			if checkpointIsDir(root) {
				if err := collectNativeTree(ctx, harness, home, root, sessionID, false, &probe, &output, staging); err != nil {
					return nil, err
				}
			}
		}
	}
	if harness == core.HarnessKindKimi && len(output) > 0 {
		if err := collectKimiRegistryArtifacts(ctx, home, sessionID, &output); err != nil {
			return nil, err
		}
	}
	if harness == core.HarnessKindClaude {
		if err := collectClaudeMemoryArtifacts(ctx, home, sessionID, &output); err != nil {
			return nil, err
		}
	}
	checkpointSortArtifacts(output)
	if !allowEmpty && !NativeArtifactsHoldConversation(harness, nativeArtifactPaths(output)) {
		return nil, errors.New(NoSessionArtifacts)
	}
	return output, nil
}

// nativeArtifactPaths are the artifacts' relative paths, in order.
func nativeArtifactPaths(artifacts []core.NativeArtifact) []string {
	paths := make([]string, len(artifacts))
	for i := range artifacts {
		paths[i] = artifacts[i].RelativePath
	}
	return paths
}

// GrokAgentHostSessionsRoot checks `<home>/agent-host/sessions` without
// following symlinks below home (preserving configured home aliases). It
// returns (path, true, nil) when the 2.0 sessions directory exists, ("", false,
// nil) only when a path segment is absent, and an error on inspection failure,
// symlink traversal, or a non-directory entry. Both checkpoint capture and
// native import discovery share this single decision.
func GrokAgentHostSessionsRoot(home string) (string, bool, error) {
	return inspectGrokPathSegments(home, "agent-host", "sessions")
}

// inspectGrokAgentHostDir checks `<home>/agent-host/sessions/<sessionID>`
// using the same no-follow directory rules as GrokAgentHostSessionsRoot.
func inspectGrokAgentHostDir(home string, sessionID string) (string, bool, error) {
	return inspectGrokPathSegments(home, "agent-host", "sessions", sessionID)
}

func inspectGrokPathSegments(home string, segments ...string) (string, bool, error) {
	current := home
	for _, segment := range segments {
		current = core.Join(current, segment)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("inspect Grok Build 2.0 session path %s: %w", current, err)
		}
		if checkpointIsSymlink(info) {
			return "", false, fmt.Errorf("Grok Build 2.0 session path %s traverses a symlink", current)
		}
		if !info.IsDir() {
			return "", false, fmt.Errorf("Grok Build 2.0 session path %s is not a directory", current)
		}
	}
	return current, true, nil
}

func grokHasAnyAgentHostArtifact(paths []string) bool {
	return slices.ContainsFunc(paths, func(path string) bool {
		_, ok := grokAgentHostComponents(path)
		return ok
	})
}

func grokHasAgentHostPair(paths []string) bool {
	return grokHasAgentHostPairFor(paths, "")
}

func grokHasAgentHostPairFor(paths []string, sessionID string) bool {
	meta := make(map[string]bool)
	for _, path := range paths {
		if c, ok := grokAgentHostComponents(path); ok && c.file == "meta.json" && (sessionID == "" || c.session == sessionID) {
			meta[c.session] = true
		}
	}
	for _, path := range paths {
		if c, ok := grokAgentHostComponents(path); ok && c.file == "session.sqlite" && meta[c.session] {
			return true
		}
	}
	return false
}

// NativeArtifactsHoldConversation is whether native artifacts, named by
// their paths in the harness home, hold a conversation the harness can load.
// The one rule for both sides: a capture refuses a prompted session without
// one, and a restore asks the harness to load the archived session only when
// its archive has one.
//
// Only the harness's own session files count. A checkpoint also carries
// Mjolnir's attachments, goals and sub-agent reports, and project memory,
// none of which is a conversation.
func NativeArtifactsHoldConversation(harness core.HarnessKind, relativePaths []string) bool {
	roots := harness.NativeSessionDirs()
	var sessionFiles []string
	for _, path := range relativePaths {
		if isProjectMemoryArtifact(path) || !slices.ContainsFunc(roots, func(root string) bool { return checkpointPathStartsWith(path, root) }) {
			continue
		}
		sessionFiles = append(sessionFiles, path)
	}
	switch harness {
	case core.HarnessKindGrok:
		if grokHasAnyAgentHostArtifact(sessionFiles) {
			return grokHasAgentHostPair(sessionFiles)
		}
		return slices.ContainsFunc(sessionFiles, func(path string) bool {
			legacy, ok := grokSessionComponents(path)
			return ok && (legacy.file == "chat_history.jsonl" || legacy.file == "updates.jsonl" || legacy.file == "history.jsonl")
		})
	case core.HarnessKindAntigravity:
		// agy's `brain` files only support the conversation, which lives in
		// its database; agy loads a conversation without one and fails at
		// the next prompt, so the files alone are no history.
		return slices.ContainsFunc(sessionFiles, func(path string) bool {
			return isSqliteNativeDatabase(harness, path) || isAntigravityLegacyConversation(path)
		})
	case core.HarnessKindMcode:
		// mcode creates its database when it starts, so the database alone
		// is no conversation. The messages are in the session's directory,
		// which the session's record in the database names.
		database, messages := false, false
		for _, path := range sessionFiles {
			database = isSqliteNativeDatabase(harness, path) || database
			name, hasName := checkpointFileName(path)
			messages = (checkpointPathStartsWith(path, "v2/sessions") && hasName && name == "messages.jsonl") || messages
		}
		return database && messages
	case core.HarnessKindVibe:
		return slices.ContainsFunc(sessionFiles, func(path string) bool {
			parts := checkpointComponents(path)
			return len(parts) >= 6 &&
				(checkpointNormalNamed(parts[4], "journal") || checkpointNormalNamed(parts[4], "generations")) &&
				isVibeNativeArtifact(path, parts[3].text)
		})
	case core.HarnessKindCopilot:
		// Copilot writes `workspace.yaml` at `session/new` and its
		// conversation, `events.jsonl`, at the first prompt.
		return slices.ContainsFunc(sessionFiles, func(path string) bool {
			name, ok := checkpointFileName(path)
			return ok && name == "events.jsonl"
		})
	default:
	}
	return len(sessionFiles) > 0
}

// ArchiveHoldsNativeConversation is whether the archive holds the
// conversation of the native session it names. A session that never
// received a prompt can have none: Codex writes a thread's rollout only at
// its first turn, so its archive names a thread that no harness can load.
func ArchiveHoldsNativeConversation(manifest *core.ArchiveManifest) bool {
	var paths []string
	for i := range manifest.Payloads {
		if role := &manifest.Payloads[i].Role; role.Kind == core.PayloadRoleNativeArtifact {
			paths = append(paths, role.RelativePath)
		}
	}
	return NativeArtifactsHoldConversation(manifest.Session.HarnessKind, paths)
}

// isProjectMemoryArtifact: `projects/<slug>/memory/...`: Claude's project
// memory, and Mjolnir's project-memory replica in every harness home, both
// live there. Claude keeps its transcripts under `projects` too, so the
// memory has to be told apart from them.
func isProjectMemoryArtifact(relativePath string) bool {
	components := checkpointComponents(relativePath)
	return len(components) >= 3 &&
		components[0] == checkpointComponent{checkpointComponentNormal, "projects"} &&
		components[2] == checkpointComponent{checkpointComponentNormal, "memory"}
}

// CollectImportNativeArtifacts collects native artifacts for an import whose
// locator already resolved the exact source artifact. Codex rollouts are
// standalone JSONL files, so this avoids probing every historical rollout
// (and any unrelated corrupt one).
func CollectImportNativeArtifacts(harness core.HarnessKind, home string, sessionID string, sourcePath string) ([]core.NativeArtifact, error) {
	if harness == core.HarnessKindOpenCode {
		database, id, ok := OpencodeDatabaseKey(sourcePath)
		if !ok {
			return nil, errors.New("OpenCode import requires a migrated SQLite session")
		}
		if id != sessionID {
			return nil, errors.New("OpenCode native ID does not match its source")
		}
		metadata, err := os.Lstat(database)
		if err != nil {
			return nil, err
		}
		if !metadata.Mode().IsRegular() {
			return nil, errors.New("OpenCode database is not a regular file")
		}
		data, err := sqliteSnapshot(database, "OpenCode", func(copy *sql.Conn) error {
			return opencodeRetainSession(copy, id)
		})
		if err != nil {
			return nil, err
		}
		return []core.NativeArtifact{{
			RelativePath: OpencodeDatabase,
			Data:         core.NativeArtifactDataBytes(data),
			Mode:         0o600,
		}}, nil
	}
	if harness.IsMuse() {
		return collectMuseImportArtifacts(home, sessionID, sourcePath)
	}
	if harness == core.HarnessKindGrok {
		return collectGrokImportArtifacts(home, sessionID, sourcePath)
	}
	if harness != core.HarnessKindCodex {
		return CollectNativeArtifacts(harness, home, sessionID, false)
	}
	if err := ValidateComponent(sessionID, "native session ID"); err != nil {
		return nil, err
	}
	relative, ok := checkpointStripPrefix(sourcePath, home)
	if !ok {
		return nil, fmt.Errorf("Codex rollout %s is outside %s: %w", sourcePath, home, errCheckpointPrefixNotFound)
	}
	if err := validateRelativePath(relative); err != nil {
		return nil, err
	}
	components := checkpointComponents(relative)
	if len(components) == 0 || components[0].kind != checkpointComponentNormal ||
		(components[0].text != "sessions" && components[0].text != "archived_sessions") {
		return nil, fmt.Errorf("Codex rollout '%s' is outside a session root", sourcePath)
	}
	name, ok := checkpointFileName(sourcePath)
	if !ok || !utf8.ValidString(name) {
		name = ""
	}
	if !strings.HasSuffix(name, ".jsonl") && !strings.HasSuffix(name, ".jsonl.zst") {
		return nil, fmt.Errorf("Codex rollout '%s' is not a JSONL artifact", sourcePath)
	}
	info, err := os.Lstat(sourcePath)
	if err != nil {
		return nil, fmt.Errorf("stat Codex rollout %s: %w", sourcePath, err)
	}
	if checkpointIsSymlink(info) || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Codex rollout '%s' is not a regular file", sourcePath)
	}
	return []core.NativeArtifact{{
		RelativePath: relative,
		Data:         core.NativeArtifactDataFile(sourcePath),
		Mode:         fileMode(info),
	}}, nil
}

// collectMuseImportArtifacts: external Muse storage has a separate XDG
// root. Normalize the selected subtree into the same private layout used by
// ordinary worker checkpoints.
func collectMuseImportArtifacts(home string, sessionID string, sourcePath string) ([]core.NativeArtifact, error) {
	if err := ValidateComponent(sessionID, "Muse native session ID"); err != nil {
		return nil, err
	}
	sessionsRoot, err := MuseSessionsRoot(home)
	if err != nil {
		return nil, err
	}
	relative, ok := checkpointStripPrefix(sourcePath, sessionsRoot)
	if !ok {
		return nil, fmt.Errorf("Muse session log is outside its native session root: %w", errCheckpointPrefixNotFound)
	}
	if err := validateRelativePath(relative); err != nil {
		return nil, err
	}
	if err := ensureNoSymlinkAncestors(sessionsRoot, relative); err != nil {
		return nil, err
	}
	directory, ok := checkpointParent(sourcePath)
	if !ok {
		return nil, errors.New("Muse session has no directory")
	}
	name, hasName := checkpointFileName(sourcePath)
	directoryName, hasDirectoryName := checkpointFileName(directory)
	if !hasName || name != "session.jsonl" || !hasDirectoryName || directoryName != sessionID {
		return nil, errors.New("Muse native session ID does not match its source path")
	}
	output := []core.NativeArtifact{}
	if err := collectNativeTree(context.Background(), core.HarnessKindMuse, sessionsRoot, directory, sessionID, false, &codexProbeContext{}, &output, nil); err != nil {
		return nil, err
	}
	if len(output) == 0 {
		return nil, errors.New("Muse native session contains no durable artifacts")
	}
	for i := range output {
		output[i].RelativePath = core.Join(".data/muse/sessions", output[i].RelativePath)
	}
	checkpointSortArtifacts(output)
	return output, nil
}

// collectGrokImportArtifacts captures only the exact Grok Build session
// directory chosen for import. If a legacy 1.0 directory was selected but a
// 2.0 directory exists for the same ID, refuse so preview and archive never
// disagree.
func collectGrokImportArtifacts(home string, sessionID string, sourcePath string) ([]core.NativeArtifact, error) {
	if err := ValidateComponent(sessionID, "Grok Build native session ID"); err != nil {
		return nil, err
	}
	relative, ok := checkpointStripPrefix(sourcePath, home)
	if !ok {
		return nil, fmt.Errorf("Grok Build session %s is outside %s: %w", sourcePath, home, errCheckpointPrefixNotFound)
	}
	if err := validateRelativePath(relative); err != nil {
		return nil, err
	}
	if err := ensureNoSymlinkAncestors(home, relative); err != nil {
		return nil, err
	}
	target := core.Join(home, relative)
	info, err := os.Lstat(target)
	if err != nil {
		return nil, fmt.Errorf("inspect Grok Build session %s: %w", sourcePath, err)
	}
	if checkpointIsSymlink(info) || !info.IsDir() {
		return nil, fmt.Errorf("Grok Build session %s is not a regular directory", sourcePath)
	}
	components := checkpointComponents(relative)
	if len(components) != 3 || !validGrokComponents(components) || components[2].text != sessionID {
		return nil, fmt.Errorf("Grok Build session %s is outside its native session root", sourcePath)
	}
	isAgentHost := components[0].text == "agent-host" && components[1].text == "sessions"
	isLegacy := components[0].text == "sessions"
	if !isAgentHost && !isLegacy {
		return nil, fmt.Errorf("Grok Build session %s is outside its native session root", sourcePath)
	}
	if isLegacy {
		_, hasAgentHost, err := inspectGrokAgentHostDir(home, sessionID)
		if err != nil {
			return nil, err
		}
		if hasAgentHost {
			return nil, fmt.Errorf("Grok Build session %s has migrated to agent-host/sessions/%s; select it again", sessionID, sessionID)
		}
	}
	output := []core.NativeArtifact{}
	if err := collectNativeTree(context.Background(), core.HarnessKindGrok, home, target, sessionID, true, &codexProbeContext{}, &output, nil); err != nil {
		return nil, err
	}
	checkpointSortArtifacts(output)
	paths := nativeArtifactPaths(output)
	if isAgentHost {
		if !grokHasAgentHostPairFor(paths, sessionID) {
			return nil, fmt.Errorf("Grok Build 2.0 session %s is incomplete (missing meta.json or session.sqlite); refusing to archive a partial store", sessionID)
		}
	} else if !NativeArtifactsHoldConversation(core.HarnessKindGrok, paths) {
		return nil, errors.New(NoSessionArtifacts)
	}
	return output, nil
}

func collectKimiRegistryArtifacts(ctx context.Context, home string, sessionID string, output *[]core.NativeArtifact) error {
	sourceWorkspace, found := "", false
	for i := range *output {
		if err := core.LiveSyncProgress(ctx); err != nil {
			return err
		}
		if workspace, ok := kimiSourceWorkspace((*output)[i].RelativePath, sessionID); ok {
			sourceWorkspace, found = workspace, true
			break
		}
	}
	if !found {
		return errors.New("Kimi native session state artifact is missing")
	}
	// Kimi ACP sessions run without a workspace registry; a missing one is
	// not part of the session (#1622).
	workspacesPath := core.Join(home, "workspaces.json")
	info, err := os.Lstat(workspacesPath)
	switch {
	case err == nil:
		if err := collectKimiWorkspaceRegistry(ctx, workspacesPath, info, sourceWorkspace, output); err != nil {
			return err
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("read Kimi workspace registry %s: %w", workspacesPath, err)
	}

	indexPath := core.Join(home, "session_index.jsonl")
	info, err = os.Lstat(indexPath)
	switch {
	case err == nil:
		return collectKimiSessionIndex(ctx, indexPath, info, sessionID, output)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("read Kimi session index %s: %w", indexPath, err)
	}
}

// collectKimiWorkspaceRegistry selects the session's source workspace from
// Kimi's workspace registry.
func collectKimiWorkspaceRegistry(ctx context.Context, workspacesPath string, info fs.FileInfo, sourceWorkspace string, output *[]core.NativeArtifact) error {
	if checkpointIsSymlink(info) || !info.Mode().IsRegular() {
		return errors.New("Kimi workspace registry is not a regular file")
	}
	file, err := os.Open(workspacesPath)
	if err != nil {
		return err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	body, err := io.ReadAll(core.LiveSyncReader(ctx, file))
	if err != nil {
		return err
	}
	workspaces, err := jsonvalue.Parse(body)
	if err != nil {
		return fmt.Errorf("parse Kimi workspace registry: %w", err)
	}
	if err := core.LiveSyncProgress(ctx); err != nil {
		return err
	}
	registry, _ := workspaces.(jsonvalue.Object)
	entries, _ := registry.Get("workspaces")
	entriesObject, _ := entries.(jsonvalue.Object)
	workspace, ok := entriesObject.Get(sourceWorkspace)
	if !ok {
		return fmt.Errorf("Kimi workspace %s is missing from registry", checkpointDebugString(sourceWorkspace))
	}
	version, _ := registry.Get("version")
	selected, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "version", Value: version},
		{Key: "deleted_workspace_ids", Value: []any{}},
		{Key: "workspaces", Value: jsonvalue.Object{{Key: sourceWorkspace, Value: checkpointCloneJSON(workspace)}}},
	})
	if err != nil {
		return err
	}
	*output = append(*output, core.NativeArtifact{
		RelativePath: "workspaces.json",
		Data:         core.NativeArtifactDataBytes(selected),
		Mode:         fileMode(info),
	})
	return nil
}

// collectKimiSessionIndex selects the session's entries from Kimi's session
// index.
func collectKimiSessionIndex(ctx context.Context, indexPath string, info fs.FileInfo, sessionID string, output *[]core.NativeArtifact) error {
	if checkpointIsSymlink(info) || !info.Mode().IsRegular() {
		return errors.New("Kimi session index is not a regular file")
	}
	index, err := os.Open(indexPath)
	if err != nil {
		return err
	}
	defer index.Close() //nolint:errcheck // read-only handle
	var entries []byte
	reader := bufio.NewReader(core.LiveSyncReader(ctx, index))
	for lineNumber := 0; ; lineNumber++ {
		line, more, err := checkpointReadLine(reader)
		if err != nil {
			return err
		}
		if !more {
			break
		}
		if err := core.LiveSyncProgress(ctx); err != nil {
			return err
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		entry, err := jsonvalue.Parse([]byte(line))
		if err != nil {
			return fmt.Errorf("parse Kimi session index line %d: %w", lineNumber+1, err)
		}
		object, _ := entry.(jsonvalue.Object)
		if id, _ := object.Get("sessionId"); id == any(sessionID) {
			if entries, err = jsonvalue.Append(entries, entry); err != nil {
				return err
			}
			entries = append(entries, '\n')
		}
	}
	if len(entries) == 0 {
		return fmt.Errorf("Kimi session index does not contain native session %s", checkpointDebugString(sessionID))
	}
	*output = append(*output, core.NativeArtifact{
		RelativePath: "session_index.jsonl",
		Data:         core.NativeArtifactDataBytes(entries),
		Mode:         fileMode(info),
	})
	return nil
}

// checkpointReadLine is one step of Rust's BufRead::lines: the next line
// without its "\n" or "\r\n", false at the end of the input, and an error for
// a line that is not UTF-8.
func checkpointReadLine(reader *bufio.Reader) (string, bool, error) {
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", false, err
	}
	if line == "" && err != nil {
		return "", false, nil
	}
	if !utf8.ValidString(line) {
		return "", false, errors.New("stream did not contain valid UTF-8")
	}
	if strings.HasSuffix(line, "\n") {
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	}
	return line, true, nil
}

// checkpointCloneJSON is Value::clone for a decoded JSON value.
func checkpointCloneJSON(value any) any {
	switch value := value.(type) {
	case jsonvalue.Object:
		return value.Clone()
	case []any:
		cloned := make([]any, len(value))
		for i := range value {
			cloned[i] = checkpointCloneJSON(value[i])
		}
		return cloned
	}
	return value
}

func kimiSourceWorkspace(relativePath string, sessionID string) (string, bool) {
	components := checkpointComponents(relativePath)
	if len(components) != 4 || components[0] != (checkpointComponent{checkpointComponentNormal, "sessions"}) {
		return "", false
	}
	workspace, session, file := components[1].text, components[2].text, components[3].text
	if !utf8.ValidString(workspace) || !utf8.ValidString(session) || !utf8.ValidString(file) {
		return "", false
	}
	if file == "state.json" && (session == sessionID || session == "session_"+sessionID) {
		return workspace, true
	}
	return "", false
}

// collectClaudeMemoryArtifacts: Claude keeps per-project memory next to the
// transcripts, outside the session-id subtree the main pass walks, so
// capture it in a post-pass.
//
// The memory directory is scoped to the slug that owns this session's
// transcript. On a LocalBare target the harness home is the user's real
// `~/.claude`, which holds memory for every unrelated project; only the
// session's own project memory may leave the machine.
func collectClaudeMemoryArtifacts(ctx context.Context, home string, sessionID string, output *[]core.NativeArtifact) error {
	var slugs []string
	for i := range *output {
		if err := core.LiveSyncProgress(ctx); err != nil {
			return err
		}
		if slug, ok := claudeSessionProjectSlug((*output)[i].RelativePath, sessionID); ok {
			slugs = append(slugs, slug)
		}
	}
	sort.Strings(slugs)
	// An unprompted session exported with `allow_empty` has no transcript,
	// so there is no project to scope memory to.
	for _, slug := range slices.Compact(slugs) {
		root := core.Join(core.Join(core.Join(home, "projects"), slug), "memory")
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			if err := collectClaudeMemoryTree(ctx, home, root, output); err != nil {
				return err
			}
		}
	}
	return nil
}

// claudeSessionProjectSlug returns the project slug when relativePath is
// this session's transcript (`projects/<slug>/<session_id>.jsonl`) or lives
// in its session subtree (`projects/<slug>/<session_id>/...`).
func claudeSessionProjectSlug(relativePath string, sessionID string) (string, bool) {
	components := checkpointComponents(relativePath)
	if len(components) < 3 || components[0] != (checkpointComponent{checkpointComponentNormal, "projects"}) ||
		!utf8.ValidString(components[1].text) || !utf8.ValidString(components[2].text) {
		return "", false
	}
	entry := components[2].text
	isTranscript := entry == sessionID+".jsonl" && len(components) == 3
	if isTranscript || entry == sessionID {
		return components[1].text, true
	}
	return "", false
}

func collectClaudeMemoryTree(ctx context.Context, home string, path string, output *[]core.NativeArtifact) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err := core.LiveSyncProgress(ctx); err != nil {
		return err
	}
	if checkpointIsSymlink(info) {
		return nil
	}
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := collectClaudeMemoryTree(ctx, home, core.Join(path, entry.Name()), output); err != nil {
				return err
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	relative, ok := checkpointStripPrefix(path, home)
	if !ok {
		return errCheckpointPrefixNotFound
	}
	if err := validateRelativePath(relative); err != nil {
		return err
	}
	*output = append(*output, core.NativeArtifact{
		RelativePath: relative,
		Data:         core.NativeArtifactDataFile(path),
		Mode:         fileMode(info),
	})
	return nil
}

func collectNativeTree(ctx context.Context, harness core.HarnessKind, home string, path string, sessionID string, insideSession bool, probe *codexProbeContext, output *[]core.NativeArtifact, staging *string) error {
	if harness == core.HarnessKindVibe {
		relative, ok := checkpointStripPrefix(path, home)
		if !ok || !isVibeNativeArtifact(relative, sessionID) {
			return core.LiveSyncProgress(ctx)
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err := core.LiveSyncProgress(ctx); err != nil {
		return err
	}
	if checkpointIsSymlink(info) {
		return nil
	}
	fileName, hasName := checkpointFileName(path)
	inside := insideSession || (hasName && (fileName == sessionID ||
		(harness == core.HarnessKindKimi && fileName == "session_"+sessionID)))
	if info.IsDir() {
		if harness == core.HarnessKindGrok {
			if relative, ok := checkpointStripPrefix(path, home); ok && !shouldDescendGrokDir(relative, sessionID) {
				return nil
			}
		}
		if harness == core.HarnessKindAntigravity {
			if relative, ok := checkpointStripPrefix(path, home); ok &&
				!shouldDescendAntigravityDir(relative, sessionID) {
				return nil
			}
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := collectNativeTree(ctx, harness, home, core.Join(path, entry.Name()), sessionID, inside, probe, output, staging); err != nil {
				return err
			}
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return errors.New("native artifact is not a regular file")
	}
	name := fileName
	if !utf8.ValidString(name) {
		name = ""
	}
	relative, ok := checkpointStripPrefix(path, home)
	if !ok {
		return errCheckpointPrefixNotFound
	}
	var selected bool
	switch harness {
	case core.HarnessKindCodex:
		selected = (strings.Contains(name, sessionID) &&
			(strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst"))) ||
			(strings.HasSuffix(name, ".jsonl") && codexProbeSelects(ctx, probe, path, relative, info, sessionID))
	case core.HarnessKindClaude:
		selected = inside || name == sessionID+".jsonl"
	case core.HarnessKindKimi:
		selected = inside && kimiSessionArtifact(relative, sessionID)
	case core.HarnessKindGrok:
		selected = inside && grokSessionArtifact(relative, sessionID)
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		selected = inside && name == "session.jsonl"
	case core.HarnessKindOpenCode:
		selected = isOpencodeNativeArtifact(relative)
	case core.HarnessKindAntigravity:
		selected = isAntigravityNativeArtifact(relative, sessionID)
	case core.HarnessKindMcode:
		selected = isMcodeNativeArtifact(relative, sessionID)
	case core.HarnessKindVibe:
		selected = true // The Vibe path was checked before opening it.
	case core.HarnessKindCopilot:
		selected = isCopilotNativeArtifact(relative, sessionID)
	case core.HarnessKindDsh:
		selected = isDshSessionRecord(relative, sessionID) || isDshNativeLog(relative, sessionID)
	default:
		return fmt.Errorf("unknown harness kind %q", string(harness))
	}
	if !selected {
		return ctx.Err()
	}
	if err := validateRelativePath(relative); err != nil {
		return err
	}
	// SQLite snapshots use the backup API; their database representation
	// stays in memory, unless a live sync stages it on disk. A live sync
	// reads the databases it does not transform (every harness but OpenCode,
	// which drops its logins) directly from their source.
	var data core.NativeArtifactData
	if isSqliteNativeDatabase(harness, relative) && !(staging != nil && harness != core.HarnessKindOpenCode) {
		if staging != nil {
			staged := core.Join(*staging, relative)
			if parent, ok := checkpointParent(staged); ok {
				if err := os.MkdirAll(parent, 0o777); err != nil {
					return err
				}
			}
			snapshot, err := sqliteNativeDatabaseSnapshotFile(ctx, harness, path, staging)
			if err != nil {
				return err
			}
			// Rust's NamedTempFile::persist: the snapshot is renamed into
			// place and kept.
			if err := snapshot.Close(); err != nil {
				core.RemoveLeftover(snapshot.Name(), core.LeftoverScratch)
				return err
			}
			if err := os.Rename(snapshot.Name(), staged); err != nil {
				core.RemoveLeftover(snapshot.Name(), core.LeftoverScratch)
				return err
			}
			data = core.NativeArtifactDataFile(staged)
		} else {
			snapshot, err := sqliteNativeDatabaseSnapshot(harness, path)
			if err != nil {
				return err
			}
			data = core.NativeArtifactDataBytes(snapshot)
		}
	} else {
		data = core.NativeArtifactDataFile(path)
	}
	*output = append(*output, core.NativeArtifact{
		RelativePath: relative,
		Data:         data,
		Mode:         fileMode(info),
	})
	return nil
}

// isDshSessionRecord: dsh-acp writes each session to `sessions/<id>.json`
// by renaming a `.<id>.<suffix>.tmp` file over it, so the record itself is
// complete and an interrupted write's temporary file is never captured.
func isDshSessionRecord(relativePath string, sessionID string) bool {
	return checkpointPathEqual(relativePath, core.Join("sessions", sessionID+".json"))
}

// isDshNativeLog: a DSH native session log lives at
// `dsh-home/sessions/<project-key>/<session-id>/session.v4.jsonl.zstd`.
func isDshNativeLog(relativePath string, sessionID string) bool {
	session, ok := dshNativeLogParts(relativePath)
	return ok && session == sessionID
}

func isDshNativeLogPath(relativePath string) bool {
	_, ok := dshNativeLogParts(relativePath)
	return ok
}

// dshNativeLogParts is the session id a DSH native log path names.
func dshNativeLogParts(relativePath string) (string, bool) {
	components := checkpointComponents(relativePath)
	if len(components) != 5 ||
		components[0] != (checkpointComponent{checkpointComponentNormal, "dsh-home"}) ||
		components[1] != (checkpointComponent{checkpointComponentNormal, "sessions"}) ||
		components[4].text != "session.v4.jsonl.zstd" {
		return "", false
	}
	// Rust takes the session component's text whatever its kind; only a
	// component that is not UTF-8 fails.
	session := components[3].text
	if !utf8.ValidString(session) {
		return "", false
	}
	return session, true
}

// OpencodeDatabase, OpenCode's database within a session home, is in
// native_opencode.go (Rust re-exports it here as OPENCODE_DATABASE).

// isOpencodeNativeArtifact: OpenCode keeps every session of a data directory
// in one SQLite database, OpencodeDatabase. A session home has exactly one
// data directory, so the database is the session's native state.
func isOpencodeNativeArtifact(relativePath string) bool {
	return checkpointPathEqual(relativePath, OpencodeDatabase)
}

// mcodeDatabase is MiniMax Code's database of session records and message
// rows. A session's record names the directory under `v2/sessions` that holds
// its conversation. Every session of a data directory shares the database,
// and a session home has one data directory.
const mcodeDatabase = "v2/sqlite/runtime-state.sqlite"

// isCopilotNativeArtifact is whether relativePath is one of the files of
// isVibeNativeArtifact admits ancestors of the selected session so the walk
// can reach it, then admits only files and directories that Vibe can restore.
// The plugin store is addressed by content and serves the home's one session,
// so all of it is admitted.
func isVibeNativeArtifact(relativePath, sessionID string) bool {
	components := checkpointComponents(relativePath)
	roots := core.HarnessKindVibe.NativeSessionDirs()
	if slices.ContainsFunc(roots[1:], func(store string) bool { return checkpointPathStartsWith(relativePath, store) }) {
		return true
	}
	root := checkpointComponents(roots[0])
	root = append(root, checkpointComponent{checkpointComponentNormal, sessionID})
	for index, component := range components {
		switch {
		case index < len(root):
			if component != root[index] {
				return false
			}
		case component.kind != checkpointComponentNormal,
			strings.HasSuffix(component.text, ".lock"),
			index == len(root)+1 && checkpointNormalNamed(components[index-1], "generations") && strings.HasPrefix(component.text, ".staging-"):
			return false
		}
	}
	return true
}

// Copilot CLI session sessionID: everything under `session-state/<ID>/`
// (`workspace.yaml`, `events.jsonl`, its files, checkpoints and rewind
// snapshots) except Copilot's own locks: the dot files such as
// `.workspace-fork.lock` and the `inuse.<pid>.*` files a running process
// holds. The per-session locks in `session-state/.session-operation-locks/`
// are outside the session's directory.
func isCopilotNativeArtifact(relativePath string, sessionID string) bool {
	components := checkpointComponents(relativePath)
	if len(components) < 3 ||
		components[0] != (checkpointComponent{checkpointComponentNormal, "session-state"}) ||
		components[1] != (checkpointComponent{checkpointComponentNormal, sessionID}) {
		return false
	}
	for _, component := range components[2:] {
		if component.kind != checkpointComponentNormal || strings.HasPrefix(component.text, ".") {
			return false
		}
	}
	return !strings.HasPrefix(components[len(components)-1].text, "inuse.")
}

// isMcodeNativeArtifact: a native session's own MiniMax Code files: its
// database, mcodeDatabase; everything in its conversation directory,
// `v2/sessions/<YYYY>/<MM>/<DD>/<time>-session_<encoded ID>/`, which holds
// `messages.jsonl`; and its directory `sessions/<session ID>/`. Never the
// database's backups or another session's directories. mcode 0.8 encodes the
// session ID as unpadded base64url and keeps the first 180 characters.
func isMcodeNativeArtifact(relativePath string, sessionID string) bool {
	if checkpointPathEqual(relativePath, mcodeDatabase) {
		return true
	}
	components := checkpointComponents(relativePath)
	if len(components) == 0 || components[0].kind != checkpointComponentNormal {
		return false
	}
	switch components[0].text {
	case "sessions":
		return len(components) > 2 &&
			components[1] == checkpointComponent{checkpointComponentNormal, sessionID}
	case "v2":
		if len(components) < 2 || components[1] != (checkpointComponent{checkpointComponentNormal, "sessions"}) {
			return false
		}
		encoded := base64.RawURLEncoding.EncodeToString([]byte(sessionID))
		if len(encoded) > 180 {
			encoded = encoded[:180]
		}
		suffix := "-session_" + encoded
		// The last component is the file; only a directory above it names the
		// session. The remaining path has a parent only when it is not empty.
		remaining := components[2:]
		if len(remaining) == 0 {
			return false
		}
		return slices.ContainsFunc(remaining[:len(remaining)-1], func(component checkpointComponent) bool {
			return utf8.ValidString(component.text) && strings.HasSuffix(component.text, suffix)
		})
	}
	return false
}

// antigravityConversations is where agy keeps one SQLite database per
// conversation, named by the ACP session ID, and the directory per
// conversation beside it.
const antigravityConversations = "antigravity-cli/conversations"

// checkpointNormalNamed is whether component is the normal component name.
func checkpointNormalNamed(component checkpointComponent, name string) bool {
	return component.kind == checkpointComponentNormal && component.text == name
}

// checkpointAnyNormalNamed is whether any of components is the normal
// component name.
func checkpointAnyNormalNamed(components []checkpointComponent, name string) bool {
	for _, component := range components {
		if checkpointNormalNamed(component, name) {
			return true
		}
	}
	return false
}

// isAntigravityNativeArtifact: a native session's own agy files: its
// conversation database, user-facing artifacts directly under its `brain`
// directory, and the two top-level transcript logs under
// `.system_generated/logs/` that Mjolnir reads for handoff and indexing.
// Never the login, shared indexes, another conversation's files, the
// conversation's `scratch` directory, or agy's unbounded `.system_generated/`
// runtime clutter (`steps/`, `logs/chunks/`, `tasks/`, `messages/`,
// `subagents/`, or nested task `.system_generated/`). The database's `-wal`
// and `-shm` files are not selected: the snapshot taken of the database
// already holds their pages.
func isAntigravityNativeArtifact(relativePath string, sessionID string) bool {
	components := checkpointComponents(relativePath)
	if len(components) < 2 || !checkpointNormalNamed(components[0], "antigravity-cli") {
		return false
	}
	switch {
	case checkpointNormalNamed(components[1], "conversations"):
		rest := components[2:]
		if len(rest) != 1 || rest[0].kind != checkpointComponentNormal {
			return false
		}
		return rest[0].text == sessionID+".db" || rest[0].text == sessionID+".pb"
	case checkpointNormalNamed(components[1], "brain"):
		rest := components[2:]
		if len(rest) == 0 || rest[0].kind != checkpointComponentNormal {
			return false
		}
		return rest[0].text == sessionID && antigravityBrainFileSelected(rest[1:])
	}
	return false
}

// shouldDescendAntigravityDir is whether collectNativeTree should descend
// into a directory under an Antigravity harness home. Mirrors
// isAntigravityNativeArtifact so the walk skips unrelated conversations,
// `scratch/` (where agents can stash throwaway project copies), and agy's
// unbounded `.system_generated/` subtrees (such as `steps/`, which holds one
// `output.txt` per tool call and can push the checkpoint manifest past its
// 8 MiB cap) without even calling ReadDir on them.
func shouldDescendAntigravityDir(relative string, sessionID string) bool {
	components := checkpointComponents(relative)
	if len(components) < 2 || !checkpointNormalNamed(components[0], "antigravity-cli") {
		return false
	}
	switch {
	case checkpointNormalNamed(components[1], "conversations"):
		return len(components) == 2
	case checkpointNormalNamed(components[1], "brain"):
		rest := components[2:]
		if len(rest) == 0 {
			return true
		}
		if checkpointNormalNamed(rest[0], sessionID) {
			return antigravityBrainDirSelected(rest[1:])
		}
		return false
	}
	return false
}

func antigravityBrainDirSelected(sub []checkpointComponent) bool {
	if len(sub) == 0 {
		return true
	}
	switch {
	case checkpointNormalNamed(sub[0], "scratch"):
		return false
	case checkpointNormalNamed(sub[0], ".system_generated"):
		switch {
		case len(sub) == 1:
			return true
		case checkpointNormalNamed(sub[1], "logs"):
			return len(sub) == 2
		}
		return false
	}
	return !checkpointAnyNormalNamed(sub, ".system_generated")
}

func antigravityBrainFileSelected(sub []checkpointComponent) bool {
	if len(sub) == 0 {
		return false
	}
	switch {
	case checkpointNormalNamed(sub[0], "scratch"):
		return false
	case checkpointNormalNamed(sub[0], ".system_generated"):
		return len(sub) == 3 && checkpointNormalNamed(sub[1], "logs") &&
			(checkpointNormalNamed(sub[2], "transcript.jsonl") || checkpointNormalNamed(sub[2], "transcript_full.jsonl"))
	}
	return !checkpointAnyNormalNamed(sub, ".system_generated")
}

func isAntigravityLegacyConversation(path string) bool {
	parent, hasParent := checkpointParent(path)
	extension, hasExtension := checkpointExtension(path)
	return hasParent && checkpointPathEqual(parent, antigravityConversations) && hasExtension && extension == "pb"
}

// isSqliteNativeDatabase is whether relativePath is a SQLite database a
// checkpoint carries as a snapshot, which is also the one rule for what a
// restore must not leave beside the database it replaces (sqliteSidecars).
func isSqliteNativeDatabase(harness core.HarnessKind, relativePath string) bool {
	switch harness {
	case core.HarnessKindGrok:
		return isGrokAgentHostSessionDB(relativePath)
	case core.HarnessKindOpenCode:
		return isOpencodeNativeArtifact(relativePath)
	case core.HarnessKindAntigravity:
		parent, hasParent := checkpointParent(relativePath)
		extension, hasExtension := checkpointExtension(relativePath)
		return hasParent && checkpointPathEqual(parent, antigravityConversations) && hasExtension && extension == "db"
	case core.HarnessKindMcode:
		return checkpointPathEqual(relativePath, mcodeDatabase)
	default:
	}
	return false
}

// sqliteSidecars are the files SQLite keeps beside a database while it is
// open: the write-ahead log, whose pages SQLite replays over the database
// when it next opens it, and the shared-memory index of that log. A
// snapshot already holds the log's pages, so a restore removes any it finds
// beside the database it writes; an old log replayed over the restored pages
// would corrupt them.
func sqliteSidecars(database string) [2]string {
	return [2]string{database + "-wal", database + "-shm"}
}

// opencodeLoginTables are the tables in which OpenCode keeps logins:
// provider and connector credentials, and the tokens of OpenCode's own
// accounts.
var opencodeLoginTables = [3]string{"credential", "account", "control_account"}

// sqliteNativeDatabaseSnapshot is a database as a checkpoint carries it.
// OpenCode 2 keeps its logins in the same file as its sessions, and every
// launch imports the profile's logins into the staged home afresh, so a
// checkpoint needs none of them and must not carry their secrets. agy's
// logins are in another file, so its conversation database needs nothing
// removed.
func sqliteNativeDatabaseSnapshot(harness core.HarnessKind, path string) ([]byte, error) {
	snapshot, err := sqliteNativeDatabaseSnapshotFile(context.Background(), harness, path, nil)
	if err != nil {
		return nil, err
	}
	defer removeSqliteSnapshotFile(snapshot)
	return os.ReadFile(snapshot.Name())
}

// sqliteNativeDatabaseSnapshotFile is that snapshot left in a private
// temporary file, in staging when it is given. The caller closes and removes
// it.
func sqliteNativeDatabaseSnapshotFile(ctx context.Context, harness core.HarnessKind, path string, staging *string) (*os.File, error) {
	if harness == core.HarnessKindOpenCode {
		return sqliteSnapshotFileIn(ctx, path, "OpenCode", staging, func(copy *sql.Conn) error {
			for _, table := range opencodeLoginTables {
				var exists bool
				if err := copy.QueryRowContext(ctx,
					"SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?1)",
					table).Scan(&exists); err != nil {
					return err
				}
				if exists {
					if _, err := copy.ExecContext(ctx, fmt.Sprintf(`DELETE FROM "%s"`, table)); err != nil {
						return err
					}
				}
			}
			// VACUUM rebuilds the file so no freed page keeps a deleted login.
			// The driver owns SQLite's progress handler for cancellation.
			// Report the completed edits and rebuild separately.
			if err := core.LiveSyncProgress(ctx); err != nil {
				return err
			}
			if _, err := copy.ExecContext(ctx, "VACUUM;"); err != nil {
				return err
			}
			return core.LiveSyncProgress(ctx)
		})
	}
	return sqliteSnapshotFileIn(ctx, path, harness.DisplayName(), staging, func(*sql.Conn) error { return nil })
}

// sqliteSnapshot is a consistent copy of a database a harness may be
// writing, write-ahead log included, with edit applied to the copy. SQLite's
// backup API reads every page in one transaction, so the copy holds exactly
// what a reader of the live database sees; copying the file alone would
// leave out whatever is still in the log.
func sqliteSnapshot(path string, label string, edit func(*sql.Conn) error) ([]byte, error) {
	snapshot, err := sqliteSnapshotFile(path, label, edit)
	if err != nil {
		return nil, err
	}
	defer removeSqliteSnapshotFile(snapshot)
	data, err := os.ReadFile(snapshot.Name())
	if err != nil {
		return nil, fmt.Errorf("read %s database snapshot %s: %w", label, snapshot.Name(), err)
	}
	return data, nil
}

// sqliteSnapshotFile is the same consistent copy, left in a private
// temporary file. The caller closes and removes it (Rust NamedTempFile
// removes it on drop), for example with removeSqliteSnapshotFile.
func sqliteSnapshotFile(path string, label string, edit func(*sql.Conn) error) (*os.File, error) {
	return sqliteSnapshotFileIn(context.Background(), path, label, nil, edit)
}

// sqliteSnapshotFileIn is sqliteSnapshotFile with the temporary file made
// in staging, when it is given.
func sqliteSnapshotFileIn(ctx context.Context, path string, label string, staging *string, edit func(*sql.Conn) error) (*os.File, error) {
	directory := ""
	if staging != nil {
		directory = *staging
	}
	scratch, err := os.CreateTemp(directory, "snapshot*")
	if err != nil {
		return nil, fmt.Errorf("create %s snapshot file: %w", label, err)
	}
	if err := sqliteCopyInto(ctx, path, scratch.Name(), label, edit); err != nil {
		removeSqliteSnapshotFile(scratch)
		return nil, fmt.Errorf("snapshot %s database %s: %w", label, path, err)
	}
	return scratch, nil
}

// removeSqliteSnapshotFile closes and removes a sqliteSnapshotFile copy.
func removeSqliteSnapshotFile(snapshot *os.File) {
	snapshot.Close() //nolint:errcheck // nothing is written through this handle
	core.RemoveLeftover(snapshot.Name(), core.LeftoverScratch)
}

// sqliteBusy and sqliteLocked are SQLite's primary result codes for a
// database another connection holds.
const (
	sqliteBusy   = 5
	sqliteLocked = 6
)

// sqliteCopyInto copies every page of the database at source into the
// database file at destination in one read transaction, then applies edit to the
// copy and moves any log the copy keeps into its file.
func sqliteCopyInto(ctx context.Context, source string, destination string, label string, edit func(*sql.Conn) error) error {
	sourceDB, err := sql.Open("sqlite", core.SQLiteFileURI(source, "mode=ro"))
	if err != nil {
		return err
	}
	defer sourceDB.Close()
	sourceConn, err := sourceDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer sourceConn.Close()
	// The running harness may hold a brief write lock.
	if _, err := sourceConn.ExecContext(ctx, "PRAGMA busy_timeout = 5000"); err != nil {
		return err
	}
	// Hold a single snapshot across backup steps. Without an open read
	// transaction a concurrent commit could restart every step.
	if _, err := sourceConn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	var version int
	if err := sourceConn.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&version); err != nil {
		return err
	}
	err = sourceConn.Raw(func(driverConn any) (result error) {
		backuper, ok := driverConn.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("the SQLite driver cannot back up a database")
		}
		backup, err := backuper.NewBackup(core.SQLiteFileURI(destination, ""))
		if err != nil {
			return err
		}
		defer func() {
			if err := backup.Finish(); result == nil {
				result = err
			}
		}()
		var deadline time.Time
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			// Yield between batches to observe cancellation on large databases.
			more, err := backup.Step(128)
			if err == nil {
				if err := core.LiveSyncProgress(ctx); err != nil {
					return err
				}
				if !more {
					return nil
				}
				deadline = time.Time{}
				continue
			}
			var failure *sqlite.Error
			if !errors.As(err, &failure) {
				return err
			}
			var state string
			switch failure.Code() & 0xff {
			case sqliteBusy:
				state = "Busy"
			case sqliteLocked:
				state = "Locked"
			default:
				return err
			}
			if deadline.IsZero() {
				deadline = time.Now().Add(5 * time.Second)
			}
			if !time.Now().Before(deadline) {
				return fmt.Errorf("%s's database stayed busy (%s)", label, state)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
	})
	if err != nil {
		return err
	}
	sourceConn.Close()
	sourceDB.Close()

	// Rust's bundled SQLite enforces foreign keys on every connection; an
	// edit that must not (OpenCode's retain_session) turns them off itself.
	copyDB, err := sql.Open("sqlite", core.SQLiteFileURI(destination, "_pragma=foreign_keys(1)"))
	if err != nil {
		return err
	}
	defer copyDB.Close()
	copyConn, err := copyDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer copyConn.Close()
	if err := edit(copyConn); err != nil {
		return err
	}
	// A copy in WAL mode keeps its pages in a log until a checkpoint moves
	// them into the file itself, which is all the checkpoint carries.
	if _, err := copyConn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		return err
	}
	if err := copyConn.Close(); err != nil {
		return err
	}
	return copyDB.Close()
}

func kimiSessionArtifact(relative string, sessionID string) bool {
	var components []string
	for _, component := range checkpointComponents(relative) {
		if component.kind == checkpointComponentNormal && utf8.ValidString(component.text) {
			components = append(components, component.text)
		}
	}
	index := slices.IndexFunc(components, func(component string) bool {
		return component == sessionID || component == "session_"+sessionID
	})
	if index < 0 {
		return false
	}
	tail := components[index+1:]
	return (len(tail) == 1 && tail[0] == "state.json") ||
		(len(tail) == 3 && tail[0] == "agents" && tail[2] == "wire.jsonl")
}

// codexProbeSelects is the content-probe fallback for a root rollout whose
// filename no longer carries its resumable thread ID, for example after
// Codex archives or renames it. Opening every rollout costs gigabytes of
// reads on a busy `~/.codex`, so two gates come first.
//
// The mtime floor is filesystem truth: rollout filenames encode ambiguous
// local time, historical rollouts are never rewritten, and hel's own restore
// rewrites the files it installs with a fresh mtime. A rollout last modified
// before the session was created cannot mention that session.
func codexProbeSelects(ctx context.Context, probe *codexProbeContext, path string, relative string, info fs.FileInfo, sessionID string) bool {
	// An unreadable mtime or a non-UUIDv7 session ID fails open into the
	// probe.
	if probe.floorMs != nil {
		if modifiedMs, ok := unixMillis(info.ModTime()); ok && modifiedMs < *probe.floorMs {
			return false
		}
	}
	key := checkpointNormalize(relative)
	if probe.cache != nil {
		if _, ok := probe.cache.NotOurs[key]; ok {
			return false
		}
	}
	if codexRolloutHasThreadID(ctx, path, sessionID) {
		return true
	}
	if probe.cache != nil {
		probe.cache.NotOurs[key] = struct{}{}
	}
	return false
}

func codexRolloutHasThreadID(ctx context.Context, path string, threadID string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close() //nolint:errcheck // read-only handle
	reader := bufio.NewReader(core.LiveSyncReader(ctx, file))
	for range 8 {
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return false
		}
		if !utf8.ValidString(line) {
			return false
		}
		if line == "" {
			break
		}
		value, parseErr := jsonvalue.Parse([]byte(line))
		if parseErr != nil {
			return false
		}
		record, _ := value.(jsonvalue.Object)
		// A rollout carries exactly one `session_meta` header, so the first
		// one settles the question without parsing the rest of the file.
		if kind, _ := record.Get("type"); kind == any("session_meta") {
			payloadValue, ok := record.Get("payload")
			if !ok {
				return false
			}
			payload, _ := payloadValue.(jsonvalue.Object)
			// Modern Codex stores the resumable thread ID in `id` and a
			// shared session-tree ID in `session_id`. Child agents therefore
			// have the same `session_id` as the root but must not be
			// archived as roots. Only old records with no `id` field use the
			// legacy fallback.
			if id, ok := payload.Get("id"); ok {
				return id == any(threadID)
			}
			sessionID, _ := payload.Get("session_id")
			return sessionID == any(threadID)
		}
		if err != nil {
			break
		}
	}
	return false
}
