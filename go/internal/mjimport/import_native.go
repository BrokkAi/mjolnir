// Port of mj-import/src/import/native.rs.

package mjimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// cachedNativeMetadata is what one scanned native session file parsed into,
// keyed by the file itself. One of cachedNativeMetadataClaude,
// cachedNativeMetadataCodex, cachedNativeMetadataIndexEligible or
// cachedNativeMetadataMetadata.
//
//sumtype:decl
type cachedNativeMetadata interface {
	isCachedNativeMetadata()
}

// cachedNativeMetadataClaude is `claude_native_metadata`, including its
// "filtered out" verdict (a nil metadata).
type cachedNativeMetadataClaude struct {
	metadata *claudeListing
}

// cachedNativeMetadataCodex is `codex_session_metadata`, including its "not
// interactive" verdict (a nil metadata).
type cachedNativeMetadataCodex struct {
	metadata *codexSessionMetadata
}

type cachedNativeMetadataIndexEligible bool

// cachedNativeMetadataMetadata is NativeMetadata read from a file, including
// its "no session" verdict (a nil metadata).
type cachedNativeMetadataMetadata struct {
	metadata *NativeMetadata
}

func (cachedNativeMetadataClaude) isCachedNativeMetadata()        {}
func (cachedNativeMetadataCodex) isCachedNativeMetadata()         {}
func (cachedNativeMetadataIndexEligible) isCachedNativeMetadata() {}
func (cachedNativeMetadataMetadata) isCachedNativeMetadata()      {}

type cachedNativeEntry struct {
	modifiedAt time.Time
	sizeBytes  uint64
	metadata   cachedNativeMetadata
}

type nativeScanCacheInner struct {
	entries     map[string]cachedNativeEntry
	parsedFiles uint64
}

// NativeScanCache remembers what each native session file parsed into, keyed
// by its path, modified time and size. The parsers are pure functions of a
// file's content, so an unchanged file never has to be opened again. One
// cache lives for the process, so reopening the resume dialog reparses only
// what changed.
//
// Rust's cache is a cloneable handle to shared state; share a
// *NativeScanCache instead. The zero value is an empty cache. Rust's
// `lock` (which recovers a poisoned mutex) is mu.
type NativeScanCache struct {
	mu    sync.Mutex
	inner nativeScanCacheInner
}

func NewNativeScanCache() *NativeScanCache {
	return &NativeScanCache{}
}

var sharedNativeScanCache = NewNativeScanCache()

// NativeScanCacheShared is the cache shared by index discovery and
// Mjolnir's SessionWiki reads.
func NativeScanCacheShared() *NativeScanCache {
	return sharedNativeScanCache
}

// ParsedFiles is how many files this cache has actually parsed, for tests
// and diagnostics.
func (c *NativeScanCache) ParsedFiles() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inner.parsedFiles
}

// IndexEligible reports whether index discovery lists a session file. It
// excludes identified children, preserving parents even when their
// entrypoint or missing working directory prevents importing.
func (c *NativeScanCache) IndexEligible(kind core.HarnessKind, path string) (bool, error) {
	if kind == core.HarnessKindClaude {
		for _, component := range importPathComponents(path) {
			if component.text == "subagents" {
				return false, nil
			}
		}
	}
	metadata, err := os.Stat(path)
	if err != nil {
		return false, importIOError(err)
	}
	modifiedAt := metadata.ModTime()
	sizeBytes := uint64(metadata.Size())
	if cached, ok := c.cached(path, modifiedAt, sizeBytes); ok {
		if eligible, ok := cached.(cachedNativeMetadataIndexEligible); ok {
			return bool(eligible), nil
		}
	}
	var eligible bool
	switch kind {
	case core.HarnessKindCodex:
		summary, err := codexSessionSummaryFor(path)
		if err != nil {
			return false, err
		}
		eligible = !summary.Subagent
	case core.HarnessKindClaude:
		summary, err := claudeNativeSummaryFor(path)
		if err != nil {
			return false, err
		}
		eligible = !summary.Subagent
	default:
		return false, fmt.Errorf("%s has its own top-level source enumeration", importHarnessDebug(kind))
	}
	c.store(path, modifiedAt, sizeBytes, cachedNativeMetadataIndexEligible(eligible))
	return eligible, nil
}

func (c *NativeScanCache) cached(path string, modifiedAt time.Time, sizeBytes uint64) (cachedNativeMetadata, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.inner.entries[path]
	if !ok || !entry.modifiedAt.Equal(modifiedAt) || entry.sizeBytes != sizeBytes {
		return nil, false
	}
	return entry.metadata, true
}

func (c *NativeScanCache) store(path string, modifiedAt time.Time, sizeBytes uint64, metadata cachedNativeMetadata) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inner.parsedFiles < math.MaxUint64 {
		c.inner.parsedFiles++
	}
	if c.inner.entries == nil {
		c.inner.entries = map[string]cachedNativeEntry{}
	}
	c.inner.entries[path] = cachedNativeEntry{modifiedAt: modifiedAt, sizeBytes: sizeBytes, metadata: metadata}
}

// claudeMetadata is Claude metadata for one transcript, parsing only on a
// cache miss. Errors are returned to the caller and never cached.
func (c *NativeScanCache) claudeMetadata(
	path string,
	modifiedAt time.Time,
	sizeBytes uint64,
	parse func() (*claudeListing, error),
) (*claudeListing, error) {
	if cached, ok := c.cached(path, modifiedAt, sizeBytes); ok {
		if claude, ok := cached.(cachedNativeMetadataClaude); ok {
			return claude.metadata, nil
		}
	}
	metadata, err := parse()
	if err != nil {
		return nil, err
	}
	c.store(path, modifiedAt, sizeBytes, cachedNativeMetadataClaude{metadata: metadata})
	return metadata, nil
}

// nativeMetadata is the NativeMetadata of one file, parsing only on a
// cache miss.
func (c *NativeScanCache) nativeMetadata(path string, parse func() (*NativeMetadata, error)) (*NativeMetadata, error) {
	file, err := os.Stat(path)
	if err != nil {
		return nil, importIOError(err)
	}
	modifiedAt := file.ModTime()
	sizeBytes := uint64(file.Size())
	if cached, ok := c.cached(path, modifiedAt, sizeBytes); ok {
		if metadata, ok := cached.(cachedNativeMetadataMetadata); ok {
			return metadata.metadata.clone(), nil
		}
	}
	metadata, err := parse()
	if err != nil {
		return nil, err
	}
	c.store(path, modifiedAt, sizeBytes, cachedNativeMetadataMetadata{metadata: metadata.clone()})
	return metadata, nil
}

// codexMetadata is Codex metadata for one rollout, parsing only on a cache
// miss.
func (c *NativeScanCache) codexMetadata(
	path string,
	modifiedAt time.Time,
	sizeBytes uint64,
	parse func() (*codexSessionMetadata, error),
) (*codexSessionMetadata, error) {
	if cached, ok := c.cached(path, modifiedAt, sizeBytes); ok {
		if codex, ok := cached.(cachedNativeMetadataCodex); ok {
			return codex.metadata, nil
		}
	}
	metadata, err := parse()
	if err != nil {
		return nil, err
	}
	c.store(path, modifiedAt, sizeBytes, cachedNativeMetadataCodex{metadata: metadata})
	return metadata, nil
}

// LocatedNativeSession is one native session located on disk, normalized
// across harnesses: the id `session/load` takes and the file or directory
// its transcript is read from.
type LocatedNativeSession struct {
	NativeSessionID string
	SourcePath      string
	ModifiedAt      time.Time
}

// NativeSessionListing is one native session as a picker lists it,
// normalized across harnesses.
type NativeSessionListing struct {
	NativeSessionID string
	Title           string
	ModifiedAt      time.Time
	GitBranch       string
	SizeBytes       uint64
	Cwd             string
	// UnavailableReason is why this session cannot be imported, when it
	// cannot be; nil otherwise.
	UnavailableReason *string
	// NativelyArchived is archived inside the harness itself. Only Codex
	// reports this today.
	NativelyArchived bool
}

// LocateNativeSession locates one native session for any harness.
func LocateNativeSession(
	harness core.HarnessKind,
	home string,
	selection ClaudeSessionSelection,
) (LocatedNativeSession, error) {
	switch harness {
	case core.HarnessKindMcode:
		return LocatedNativeSession{}, errors.New("MiniMax Code native session import is unsupported")
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		root, err := checkpoint.MuseSessionsRoot(home)
		if err != nil {
			return LocatedNativeSession{}, err
		}
		return museLocate(root, selection)
	case core.HarnessKindCodex:
		located, err := LocateCodexSession(home, selection)
		if err != nil {
			return LocatedNativeSession{}, err
		}
		return LocatedNativeSession{NativeSessionID: located.NativeSessionID, SourcePath: located.JSONLPath, ModifiedAt: located.ModifiedAt}, nil
	case core.HarnessKindClaude:
		located, err := LocateClaudeSession(home, selection)
		if err != nil {
			return LocatedNativeSession{}, err
		}
		return LocatedNativeSession{NativeSessionID: located.NativeSessionID, SourcePath: located.JSONLPath, ModifiedAt: located.ModifiedAt}, nil
	case core.HarnessKindKimi:
		located, err := LocateKimiSession(home, selection)
		if err != nil {
			return LocatedNativeSession{}, err
		}
		return LocatedNativeSession{NativeSessionID: located.NativeSessionID, SourcePath: located.SessionPath, ModifiedAt: located.ModifiedAt}, nil
	case core.HarnessKindGrok:
		located, err := LocateGrokSession(home, selection)
		if err != nil {
			return LocatedNativeSession{}, err
		}
		return LocatedNativeSession{NativeSessionID: located.NativeSessionID, SourcePath: located.SessionPath, ModifiedAt: located.ModifiedAt}, nil
	case core.HarnessKindAntigravity, core.HarnessKindDsh, core.HarnessKindOpenCode:
		candidates, err := metadataCandidates(harness, home, NativeScanCacheShared())
		if err != nil {
			return LocatedNativeSession{}, err
		}
		for _, candidate := range candidates {
			var matches bool
			switch selection := selection.(type) {
			case ClaudeSessionSelectionLatest:
				matches = candidate.listing.UnavailableReason == nil
			case ClaudeSessionSelectionNativeSessionID:
				matches = candidate.listing.NativeSessionID == string(selection)
			}
			if !matches {
				continue
			}
			if reason := candidate.listing.UnavailableReason; reason != nil {
				return LocatedNativeSession{}, errors.New(*reason)
			}
			return LocatedNativeSession{
				NativeSessionID: candidate.listing.NativeSessionID,
				SourcePath:      candidate.sourcePath,
				ModifiedAt:      candidate.listing.ModifiedAt,
			}, nil
		}
		return LocatedNativeSession{}, fmt.Errorf("no matching %s session in %s", harness.DisplayName(), home)
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(harness)))
}

// NativeSessionIDFromPath is the id LocateNativeSession takes, read back
// from the path that locator produced. false when the path has no readable
// name.
//
// The inverse of the locators above, so every caller that has only a
// transcript path — the SessionWiki index stores one per row — names the
// session the same way `mj import` does. Each harness keeps its id in a
// different part of the path: Claude Code names the file after the session,
// Codex appends the thread UUID to a `rollout-` prefix, Kimi and Grok name
// the session's own directory, and Muse names the directory above
// `session.jsonl`.
func NativeSessionIDFromPath(harness core.HarnessKind, path string) (string, bool) {
	id, ok, _ := NativeSessionIDFromPathDefinitive(harness, path)
	return id, ok
}

// NativeSessionIDFromPathDefinitive distinguishes failed source reads from path fallbacks.
func NativeSessionIDFromPathDefinitive(harness core.HarnessKind, path string) (string, bool, bool) {
	if harness == core.HarnessKindCodex && strings.ContainsRune(path, '\u001f') {
		return "", false, true
	}
	if !utf8.ValidString(path) {
		return "", false, true
	}
	adapter := importAdapter(harness, nil)
	if adapter == nil {
		return "", false, true
	}
	if a, ok := adapter.(interface {
		NativeIDDefinitive(string) (string, bool, bool)
	}); ok {
		return a.NativeIDDefinitive(path)
	}
	id, ok := adapter.NativeID(path)
	return id, ok, true
}

// ReadNativeTranscript projects one native session into the canonical
// transcript, for any harness.
func ReadNativeTranscript(harness core.HarnessKind, sourcePath string) (ClaudeTranscript, error) {
	switch harness {
	case core.HarnessKindMcode:
		return ClaudeTranscript{}, errors.New("MiniMax Code native session import is unsupported")
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		return readMuseTranscript(sourcePath, sourcePath)
	case core.HarnessKindCodex:
		return ReadCodexTranscript(sourcePath)
	case core.HarnessKindClaude:
		return ReadClaudeTranscript(sourcePath)
	case core.HarnessKindKimi:
		return ReadKimiTranscript(sourcePath)
	case core.HarnessKindGrok:
		return ReadGrokTranscript(sourcePath)
	case core.HarnessKindAntigravity, core.HarnessKindDsh, core.HarnessKindOpenCode:
		return readProjection(harness, sourcePath, NativeSourceFile(harness, sourcePath))
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(harness)))
}

// NativeSourceFile is the physical artifact for a transcript key, used for
// filesystem metadata.
func NativeSourceFile(harness core.HarnessKind, path string) string {
	if harness == core.HarnessKindOpenCode {
		if database, _, ok := checkpoint.OpencodeDatabaseKey(path); ok {
			return database
		}
	}
	return path
}

// NativeSourceImportIssue is an import limitation recognizable from the
// indexed path alone; nil when there is none.
func NativeSourceImportIssue(harness core.HarnessKind, path string) *string {
	issue := func(reason string) *string { return &reason }
	switch harness {
	case core.HarnessKindCodex:
		if strings.ContainsRune(path, '\x1f') {
			return issue("Mjolnir can only import Codex sessions with a rollout log; this row is from the Codex history database")
		}
	case core.HarnessKindDsh:
		if !dshIsACPRecord(path) {
			return issue("the pinned DSH bridge loads flat ACP session records; this row is from the DSH CLI store")
		}
	case core.HarnessKindOpenCode:
		if _, _, ok := checkpoint.OpencodeDatabaseKey(path); !ok {
			return issue(opencodeLegacy)
		}
	case core.HarnessKindAntigravity:
		if !antigravityIsCLILog(path) {
			return issue("Mjolnir imports Antigravity CLI conversations; this row is from the Antigravity IDE")
		}
	default:
	}
	return nil
}

// SupportsNativeSessionImport reports whether the native importer can scan
// this harness's sessions.
func SupportsNativeSessionImport(harness core.HarnessKind) bool {
	return harness != core.HarnessKindMcode
}

// ScanNativeSessions scans a harness home newest first, reporting after
// every candidate.
func ScanNativeSessions(
	harness core.HarnessKind,
	home string,
	cache *NativeScanCache,
	report func(SessionScanProgress[NativeSessionListing]),
) error {
	if !SupportsNativeSessionImport(harness) {
		return nil
	}
	forward := func(scanned, total int, session *NativeSessionListing) {
		report(SessionScanProgress[NativeSessionListing]{Scanned: scanned, Total: total, Session: session})
	}
	// listing is a located session of a harness that reports no import issue
	// and no archive flag of its own.
	listing := func(id, title string, modifiedAt time.Time, gitBranch string, sizeBytes uint64, cwd string) *NativeSessionListing {
		return &NativeSessionListing{
			NativeSessionID: id,
			Title:           title,
			ModifiedAt:      modifiedAt,
			GitBranch:       gitBranch,
			SizeBytes:       sizeBytes,
			Cwd:             cwd,
		}
	}
	switch harness {
	case core.HarnessKindMcode:
		return nil
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		root, err := checkpoint.MuseSessionsRoot(home)
		if err != nil {
			return err
		}
		return museScan(root, func(progress SessionScanProgress[NativeSessionListing]) {
			forward(progress.Scanned, progress.Total, progress.Session)
		})
	case core.HarnessKindCodex:
		return ScanCodexSessions(home, cache, func(progress SessionScanProgress[LocatedCodexSession]) {
			var session *NativeSessionListing
			if located := progress.Session; located != nil {
				session = listing(located.NativeSessionID, located.Title, located.ModifiedAt, located.GitBranch, located.SizeBytes, located.Cwd)
				if issue, ok := located.HistoryMode.ImportIssue(); ok {
					session.UnavailableReason = &issue
				}
				session.NativelyArchived = located.NativelyArchived
			}
			forward(progress.Scanned, progress.Total, session)
		})
	case core.HarnessKindClaude:
		return ScanClaudeSessions(home, cache, func(progress SessionScanProgress[LocatedClaudeSession]) {
			var session *NativeSessionListing
			if located := progress.Session; located != nil {
				session = listing(located.NativeSessionID, located.Title, located.ModifiedAt, located.GitBranch, located.SizeBytes, located.Cwd)
			}
			forward(progress.Scanned, progress.Total, session)
		})
	case core.HarnessKindKimi:
		return ScanKimiSessions(home, func(progress SessionScanProgress[LocatedKimiSession]) {
			var session *NativeSessionListing
			if located := progress.Session; located != nil {
				session = listing(located.NativeSessionID, located.Title, located.ModifiedAt, located.GitBranch, located.SizeBytes, located.Cwd)
			}
			forward(progress.Scanned, progress.Total, session)
		})
	case core.HarnessKindGrok:
		return ScanGrokSessions(home, func(progress SessionScanProgress[LocatedGrokSession]) {
			var session *NativeSessionListing
			if located := progress.Session; located != nil {
				session = listing(located.NativeSessionID, located.Title, located.ModifiedAt, located.GitBranch, located.SizeBytes, located.Cwd)
			}
			forward(progress.Scanned, progress.Total, session)
		})
	case core.HarnessKindAntigravity, core.HarnessKindDsh, core.HarnessKindOpenCode:
		candidates, err := metadataCandidates(harness, home, cache)
		if err != nil {
			return err
		}
		total := len(candidates)
		forward(0, total, nil)
		for index := range candidates {
			forward(index+1, total, &candidates[index].listing)
		}
		return nil
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(harness)))
}

// NativeMetadata is what a listing reads of one native session record.
type NativeMetadata struct {
	Title *string
	Cwd   *string
	// UpdatedAt is nil when the record has no update time.
	UpdatedAt       *time.Time
	ParentSessionID *string
}

// clone copies metadata so a cached value shares nothing with its reader.
func (m *NativeMetadata) clone() *NativeMetadata {
	if m == nil {
		return nil
	}
	clone := *m
	return &clone
}

// UnmarshalJSON decodes the fields serde's derive reads, ignoring every
// other field of the record. Each is optional; a present updated_at is
// read as serde reads a chrono DateTime, through chrono's relaxed FromStr.
func (m *NativeMetadata) UnmarshalJSON(data []byte) error {
	var wire struct {
		Title           *string          `json:"title"`
		Cwd             *string          `json:"cwd"`
		UpdatedAt       *json.RawMessage `json:"updated_at"`
		ParentSessionID *string          `json:"parent_session_id"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*m = NativeMetadata{Title: wire.Title, Cwd: wire.Cwd, ParentSessionID: wire.ParentSessionID}
	if wire.UpdatedAt != nil && string(*wire.UpdatedAt) != "null" {
		var text string
		if err := json.Unmarshal(*wire.UpdatedAt, &text); err != nil {
			return fmt.Errorf("updated_at: %w", err)
		}
		updated, ok := core.ParseChronoDateTime(text)
		if !ok {
			return fmt.Errorf("updated_at: premature end of input or invalid time %q", text)
		}
		updated = updated.UTC()
		m.UpdatedAt = &updated
	}
	return nil
}

// absoluteNativeCwd is cwd when it is a non-blank absolute path.
func absoluteNativeCwd(cwd string) (string, bool) {
	if strings.TrimSpace(cwd) == "" || !core.IsAbsoluteOnHostOrTarget(cwd) {
		return "", false
	}
	return cwd, true
}

// nativeCandidate is one native session a metadata scan found.
type nativeCandidate struct {
	sourcePath string
	listing    NativeSessionListing
}

// nativeCandidateFromMetadata is the candidate a session record describes;
// nil for a sub-agent's session or a key without a native ID. file is the
// physical file whose metadata dates and sizes the session.
func nativeCandidateFromMetadata(adapter sessionwikiAdapter, sourcePath string, file string, metadata NativeMetadata, issue *string) (*nativeCandidate, error) {
	if metadata.ParentSessionID != nil && *metadata.ParentSessionID != "" {
		return nil, nil
	}
	if !utf8.ValidString(sourcePath) {
		return nil, nil
	}
	nativeSessionID, ok := adapter.NativeID(sourcePath)
	if !ok {
		return nil, nil
	}
	info, err := os.Stat(file)
	if err != nil {
		return nil, importIOError(err)
	}
	var cwd string
	hasCwd := false
	if metadata.Cwd != nil {
		cwd, hasCwd = absoluteNativeCwd(*metadata.Cwd)
	}
	unavailableReason := issue
	if unavailableReason == nil && !hasCwd {
		reason := "native session has no absolute recorded working directory"
		unavailableReason = &reason
	}
	title := nativeSessionID
	if metadata.Title != nil && strings.TrimSpace(*metadata.Title) != "" {
		title = brokksessionwiki.Truncate(brokksessionwiki.Redact(*metadata.Title), 80)
	}
	modifiedAt := info.ModTime()
	if metadata.UpdatedAt != nil {
		modifiedAt = *metadata.UpdatedAt
	}
	return &nativeCandidate{
		sourcePath: sourcePath,
		listing: NativeSessionListing{
			NativeSessionID:   nativeSessionID,
			Title:             title,
			ModifiedAt:        modifiedAt,
			SizeBytes:         uint64(info.Size()),
			Cwd:               cwd,
			UnavailableReason: unavailableReason,
		},
	}, nil
}

// metadataCandidates lists the sessions of a harness that is listed from
// session metadata, newest first.
func metadataCandidates(harness core.HarnessKind, home string, cache *NativeScanCache) ([]nativeCandidate, error) {
	adapter := importAdapter(harness, &home)
	if adapter == nil {
		return nil, errors.New("native import unsupported")
	}
	var candidates []nativeCandidate
	var err error
	switch harness {
	case core.HarnessKindAntigravity:
		candidates, err = antigravityCandidates(home, adapter, cache)
	case core.HarnessKindDsh:
		candidates, err = dshCandidates(home, adapter, cache)
	case core.HarnessKindOpenCode:
		candidates, err = opencodeCandidates(home, adapter, cache)
	default:
		panic("harness already has its own inventory")
	}
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(candidates, func(a, b nativeCandidate) int {
		if order := b.listing.ModifiedAt.Compare(a.listing.ModifiedAt); order != 0 {
			return order
		}
		return importComparePaths(a.sourcePath, b.sourcePath)
	})
	return candidates, nil
}

// optionalEntries is the entries of the directory at path; none when it
// does not exist.
func optionalEntries(path string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(path)
	if importDirectoryAbsent(path, err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, importIOError(err))
	}
	return entries, nil
}
