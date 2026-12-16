// Port of mj-import/src/handoff.rs.

// The shared decision that turns a session snapshot into a handoff message.
//
// Both the cross-harness resume and the native-continuity recovery need the
// same choice: resolve a utility model and summarize the transcript, or,
// when no model is available, hand the shared recent transcript view over.
// That decision lives here once so the two callers cannot drift apart.
//
// This file makes only the resolve/summarize/recent-context decision. The
// executor and cancellation-poll wrapper that keeps a cancelled operation
// from waiting out several network requests belongs to each caller.

package mjimport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// NativePriorSource is where a harness's native compaction evidence is read
// from. One of NativePriorSourceArchive, NativePriorSourceHome or
// NativePriorSourceFile.
//
//sumtype:decl
type NativePriorSource interface {
	harnessKind() core.HarnessKind
}

// NativePriorSourceArchive is a verified checkpoint's native transcript. The
// archive source owns its manifest.
type NativePriorSourceArchive struct {
	ArchivePath string
	Manifest    core.ArchiveManifest
}

// NativePriorSourceHome is the session's transcript under a harness home.
type NativePriorSourceHome struct {
	HarnessKind     core.HarnessKind
	HarnessHome     string
	NativeSessionID string
}

// NativePriorSourceFile is an open native transcript. NativePrior reads it
// to the end; the caller closes it.
type NativePriorSourceFile struct {
	HarnessKind core.HarnessKind
	File        *os.File
}

func (s NativePriorSourceArchive) harnessKind() core.HarnessKind {
	return s.Manifest.Session.HarnessKind
}
func (s NativePriorSourceHome) harnessKind() core.HarnessKind { return s.HarnessKind }
func (s NativePriorSourceFile) harnessKind() core.HarnessKind { return s.HarnessKind }

// NativePrior reads optional native compaction evidence for a canonical
// handoff. A missing or unusable native summary leaves the canonical
// handoff intact (nil, nil); only a cancellation (ctx) is an error once
// reading has started.
func NativePrior(ctx context.Context, sessionID string, source NativePriorSource, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	harnessKind := source.harnessKind()
	if harnessKind != core.HarnessKindClaude && harnessKind != core.HarnessKindAntigravity {
		return nil, nil
	}
	claude := harnessKind == core.HarnessKindClaude
	// Rust moves this blocking read onto a blocking thread. The calling
	// goroutine is already off any event loop, so it reads here.
	var prior *PriorCompaction
	var err error
	switch source := source.(type) {
	case NativePriorSourceArchive:
		if claude {
			prior, err = priorCompactionFromArchive(ctx, source.ArchivePath, &source.Manifest, snapshot)
		} else {
			prior, err = antigravityPriorCompactionFromArchive(ctx, source.ArchivePath, &source.Manifest, snapshot)
		}
	case NativePriorSourceHome:
		if claude {
			prior, err = priorCompactionFromHome(ctx, source.HarnessHome, source.NativeSessionID, snapshot)
		} else {
			prior, err = antigravityPriorCompactionFromHome(ctx, source.HarnessHome, source.NativeSessionID, snapshot)
		}
	case NativePriorSourceFile:
		if claude {
			prior, err = priorCompactionFromReader(ctx, source.File, snapshot)
		} else {
			prior, err = antigravityPriorCompactionFromReader(ctx, source.File, snapshot)
		}
	default:
		panic(fmt.Sprintf("unknown native prior source %T", source))
	}
	switch {
	case err == nil:
		return prior, nil
	case ctx.Err() != nil:
		return nil, err
	}
	slog.Warn("could not use native compaction; using canonical history",
		"session_id", sessionID, "harness", harnessKind.DisplayName(), "error", err.Error())
	return nil, nil
}

func checkCancel(ctx context.Context) error {
	if ctx.Err() != nil {
		return errors.New("native compaction preparation cancelled")
	}
	return nil
}

// lineScanner splits a streamed native transcript into non-blank lines. The
// caller's handler sees each line and its 1-based number; cancellation is
// checked on every chunk and line so a huge line cannot delay it.
type lineScanner struct {
	ctx        context.Context
	lineBuf    []byte
	lineNumber int
	onLine     func(line []byte, lineNumber int) error
}

func newLineScanner(ctx context.Context, onLine func(line []byte, lineNumber int) error) *lineScanner {
	return &lineScanner{ctx: ctx, onLine: onLine}
}

// finish handles an unterminated final line.
func (s *lineScanner) finish() error {
	if err := checkCancel(s.ctx); err != nil {
		return err
	}
	if len(s.lineBuf) != 0 {
		return s.endLine()
	}
	return nil
}

// isASCIIWhitespace is Rust's u8::is_ascii_whitespace.
func isASCIIWhitespace(character byte) bool {
	switch character {
	case ' ', '\t', '\n', '\x0C', '\r':
		return true
	}
	return false
}

func (s *lineScanner) endLine() error {
	if err := checkCancel(s.ctx); err != nil {
		return err
	}
	s.lineNumber++
	blank := true
	for _, character := range s.lineBuf {
		if !isASCIIWhitespace(character) {
			blank = false
			break
		}
	}
	if !blank {
		if err := s.onLine(s.lineBuf, s.lineNumber); err != nil {
			return err
		}
	}
	s.lineBuf = s.lineBuf[:0]
	return nil
}

// Write takes the next bytes of the transcript, handling every line they
// complete. It checks for cancellation before each write and each line.
func (s *lineScanner) Write(data []byte) (int, error) {
	if err := checkCancel(s.ctx); err != nil {
		return 0, err
	}
	rest := data
	for len(rest) > 0 {
		end := slices.Index(rest, '\n')
		if end < 0 {
			s.lineBuf = append(s.lineBuf, rest...)
			break
		}
		s.lineBuf = append(s.lineBuf, rest[:end]...)
		rest = rest[end+1:]
		if err := s.endLine(); err != nil {
			return 0, err
		}
	}
	return len(data), nil
}

// lineageStart is the last position that a native compaction must not reach
// back across: the current context start or a validated generic handoff,
// whichever is later.
func lineageStart(snapshot *core.CanonicalSessionSnapshot) uint64 {
	contextStart := snapshot.CurrentContextStart()
	if state, ok := transcript.ReusableHandoff(snapshot); ok {
		return max(contextStart, state.ThroughPosition)
	}
	return contextStart
}

// collectRetainedPositions is the canonical positions before anchorPosition
// that a native summary does not cover and the handoff must replay: tools it
// does not cover, agent text that changed at or after the anchor, and the
// latest plan.
func collectRetainedPositions(snapshot *core.CanonicalSessionSnapshot, lineageStart, anchorPosition uint64, isCoveredTool func(call []byte) bool) []uint64 {
	retainedPositions := []uint64{}
	var latestPlan *uint64
	for index := range snapshot.Transcript {
		item := &snapshot.Transcript[index]
		if !(lineageStart < item.Position && item.Position < anchorPosition) {
			continue
		}
		switch body := item.Body.(type) {
		case core.CanonicalTranscriptBodyTool:
			if !isCoveredTool(body.Call) {
				retainedPositions = append(retainedPositions, item.Position)
			}
		case core.CanonicalTranscriptBodyAgent:
			if item.LatestContentEventOrdinal == nil || *item.LatestContentEventOrdinal >= anchorPosition {
				retainedPositions = append(retainedPositions, item.Position)
			}
		case core.CanonicalTranscriptBodyPlan:
			if latestPlan == nil || item.Position > *latestPlan {
				position := item.Position
				latestPlan = &position
			}
		default:
		}
	}
	if latestPlan != nil {
		retainedPositions = append(retainedPositions, *latestPlan)
	}
	slices.Sort(retainedPositions)
	return retainedPositions
}

// isSinglePathComponent reports whether id is exactly one ordinary path
// component without control characters, so joining it to a directory cannot
// leave that directory. Components are counted as Rust's Path::components
// yields them: repeated separators and interior "." vanish, while a root, a
// Windows prefix, a leading "." and ".." are components of their own.
func isSinglePathComponent(id string) bool {
	if strings.ContainsFunc(id, unicode.IsControl) {
		return false
	}
	windows := runtime.GOOS == "windows"
	if windows && filepath.VolumeName(id) != "" {
		return false
	}
	isSeparator := func(character rune) bool { return character == '/' || windows && character == '\\' }
	if id == "" || isSeparator(rune(id[0])) {
		return false
	}
	parts := strings.FieldsFunc(id, isSeparator)
	if parts[0] == "." {
		return false
	}
	normal := 0
	for _, part := range parts {
		switch part {
		case ".":
		case "..":
			return false
		default:
			normal++
		}
	}
	return normal == 1
}

// nativeStructFields reads a value as serde reads a derived struct: an
// object, whose members are taken by name (unknown members ignored), or an
// array holding exactly one element per field in declaration order. A
// missing member reads as nil.
func nativeStructFields(value any, what string, names ...string) (map[string]any, error) {
	fields := make(map[string]any, len(names))
	switch value := value.(type) {
	case jsonvalue.Object:
		for _, name := range names {
			if member, ok := value.Get(name); ok {
				fields[name] = member
			}
		}
		return fields, nil
	case []any:
		if len(value) != len(names) {
			return nil, fmt.Errorf("invalid length %d, expected struct %s with %d elements", len(value), what, len(names))
		}
		for index, name := range names {
			fields[name] = value[index]
		}
		return fields, nil
	}
	return nil, fmt.Errorf("invalid type: %s, expected struct %s", nativeJSONKind(value), what)
}

// nativeOptionalString reads an `Option<String>` field: absent or null is
// nil, a string is itself, anything else fails as serde does.
func nativeOptionalString(fields map[string]any, name string) (*string, error) {
	switch value := fields[name].(type) {
	case nil:
		return nil, nil
	case string:
		return &value, nil
	default:
		return nil, fmt.Errorf("field `%s`: invalid type: %s, expected a string", name, nativeJSONKind(value))
	}
}

// nativeOptionalBool reads an `Option<bool>` field as serde does.
func nativeOptionalBool(fields map[string]any, name string) (*bool, error) {
	switch value := fields[name].(type) {
	case nil:
		return nil, nil
	case bool:
		return &value, nil
	default:
		return nil, fmt.Errorf("field `%s`: invalid type: %s, expected a boolean", name, nativeJSONKind(value))
	}
}

func nativeJSONKind(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "sequence"
	case jsonvalue.Object:
		return "map"
	}
	return "number"
}

// ProfileHandoffBytes is the handoff byte budget for a target profile: its
// configured context window, or core.DefaultContextBytes when it names none
// (or there is no profile). This is the target harness's budget for its
// first message, not the summarizer's page size.
func ProfileHandoffBytes(profile *core.HarnessProfile) int {
	if profile != nil && profile.ContextWindowBytes != nil {
		return *profile.ContextWindowBytes
	}
	return core.DefaultContextBytes
}

// BuildHandoffContext resolves a utility model and summarizes the snapshot
// into a handoff, falling back to a bounded recent-transcript handoff when
// no model is available.
//
// A cancelled discovery (ctx) is the caller's own doing and propagates as
// an error. Any other resolve failure means no utility model is configured,
// credentialed, or in quota; the handoff still has to happen, so it is
// logged and answered with the bounded recent handoff.
func BuildHandoffContext(ctx context.Context, sessionID string, config *core.Config, snapshot *core.CanonicalSessionSnapshot, contextBytes int) (string, error) {
	return BuildHandoffContextWithPrior(ctx, sessionID, config, snapshot, contextBytes, nil)
}

// BuildHandoffContextWithPrior is BuildHandoffContext continuing from an
// earlier compaction prior, when there is one.
func BuildHandoffContextWithPrior(ctx context.Context, sessionID string, config *core.Config, snapshot *core.CanonicalSessionSnapshot, contextBytes int, prior *PriorCompaction) (string, error) {
	candidates, err := UtilityLlmRuntimeShared().Resolve(ctx, config, core.InternalUseCompaction, sessionID)
	if err != nil {
		// A cancelled discovery is the caller's own doing; report it.
		if ctx.Err() != nil {
			return "", err
		}
		// No utility model is configured, credentialed, or in quota. A
		// Claude profile can still summarize through the Claude Code CLI;
		// failing that, the handoff still has to happen, so send the shared
		// recent transcript view instead of failing.
		slog.Warn("no utility model is available for the handoff; trying Claude Code print mode",
			"session_id", sessionID, "error", err.Error())
		backend, err := ResolveClaudePrintCompactionBackend(ctx, config, sessionID)
		switch {
		case err != nil && ctx.Err() != nil:
			return "", err
		case err != nil:
			slog.Warn("Claude Code print mode is unavailable for the handoff; handing over the shared recent transcript view",
				"session_id", sessionID, "error", err.Error())
			return RenderRecentSnapshot(snapshot, contextBytes), nil
		case backend == nil:
			slog.Warn("no Claude profile can summarize the handoff; handing over the shared recent transcript view",
				"session_id", sessionID)
			return RenderRecentSnapshot(snapshot, contextBytes), nil
		}
		defer backend.Close()
		return summarizeOrRecent(ctx, sessionID, snapshot, contextBytes, backend, backend.PageBytes(), prior)
	}
	backend := NewUtilityCompactionBackend(ctx, candidates)
	pageBytes := backend.PageBytes()
	return summarizeOrRecent(ctx, sessionID, snapshot, contextBytes, backend, pageBytes, prior)
}

// summarizeOrRecent summarizes the snapshot through an already-resolved
// backend, falling back to the bounded recent transcript when the
// summarizer fails. This is the seam the branch tests drive with a fake
// backend.
//
// A summarizer that resolved but then failed must not cost the whole
// handoff: the bounded recent context is the same floor used when no model
// was available, so a caller never loses the transcript to a summarizer
// error. The native-continuity path in particular installed bounded recent
// context before this code was shared, and must keep that floor. A
// cancellation (ctx) is the caller's own doing and propagates.
func summarizeOrRecent(ctx context.Context, sessionID string, snapshot *core.CanonicalSessionSnapshot, contextBytes int, backend CompactionBackend, pageBytes int, prior *PriorCompaction) (string, error) {
	// Pages are sized by what the summarizer can read; the handoff is sized
	// by what the target harness accepts. They are unrelated numbers, and
	// using the target's for both is what made one incident shard a
	// transcript into 33 pages.
	budget := CompactionBudget{PageBytes: pageBytes, HandoffBytes: contextBytes}
	handoff, err := CompactSnapshotSince(ctx, snapshot, budget, backend, prior)
	switch {
	case err == nil:
		return handoff, nil
	case ctx.Err() != nil:
		return "", err
	}
	slog.Warn("utility summarizer failed; handing over the shared recent transcript view",
		"session_id", sessionID, "error", err.Error())
	return RenderRecentSnapshot(snapshot, contextBytes), nil
}
