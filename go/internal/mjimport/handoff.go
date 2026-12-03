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
	"fmt"
	"log/slog"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// NativePriorSource is where Claude's native compaction evidence is read
// from. One of NativePriorSourceArchive, NativePriorSourceClaudeHome or
// NativePriorSourceClaudeFile.
type NativePriorSource interface {
	isNativePriorSource()
}

// NativePriorSourceArchive is a verified checkpoint's primary native
// transcript. The archive source owns its manifest.
type NativePriorSourceArchive struct {
	ArchivePath string
	Manifest    core.ArchiveManifest
}

// NativePriorSourceClaudeHome is the session's transcript under a Claude
// harness home.
type NativePriorSourceClaudeHome struct {
	HarnessHome     string
	NativeSessionID string
}

// NativePriorSourceClaudeFile is an open Claude transcript. NativePrior
// reads it to the end; the caller closes it.
type NativePriorSourceClaudeFile struct {
	File *os.File
}

func (NativePriorSourceArchive) isNativePriorSource()    {}
func (NativePriorSourceClaudeHome) isNativePriorSource() {}
func (NativePriorSourceClaudeFile) isNativePriorSource() {}

// NativePrior reads optional Claude compaction evidence for a canonical
// handoff. A missing or unusable native summary leaves the canonical
// handoff intact (nil, nil); only a cancellation (ctx) is an error once
// reading has started.
func NativePrior(ctx context.Context, sessionID string, source NativePriorSource, snapshot *core.CanonicalSessionSnapshot) (*PriorCompaction, error) {
	if archive, ok := source.(NativePriorSourceArchive); ok && archive.Manifest.Session.HarnessKind != core.HarnessKindClaude {
		return nil, nil
	}
	// Rust moves this blocking read onto a blocking thread. The calling
	// goroutine is already off any event loop, so it reads here.
	var prior *PriorCompaction
	var err error
	switch source := source.(type) {
	case NativePriorSourceArchive:
		prior, err = priorCompactionFromArchive(ctx, source.ArchivePath, &source.Manifest, snapshot)
	case NativePriorSourceClaudeHome:
		prior, err = priorCompactionFromHome(ctx, source.HarnessHome, source.NativeSessionID, snapshot)
	case NativePriorSourceClaudeFile:
		prior, err = priorCompactionFromReader(ctx, source.File, snapshot)
	default:
		panic(fmt.Sprintf("unknown native prior source %T", source))
	}
	switch {
	case err == nil:
		return prior, nil
	case ctx.Err() != nil:
		return nil, err
	}
	slog.Warn("could not use Claude native compaction; using canonical history",
		"session_id", sessionID, "error", err.Error())
	return nil, nil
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
	candidates, err := UtilityLlmRuntimeShared().Resolve(ctx, config)
	if err != nil {
		// A cancelled discovery is the caller's own doing; report it.
		if ctx.Err() != nil {
			return "", err
		}
		// No utility model is configured, credentialed, or in quota. The
		// handoff still has to happen, so send the shared recent transcript
		// view instead of failing.
		slog.Warn("no utility model is available for the handoff; handing over the shared recent transcript view",
			"session_id", sessionID, "error", err.Error())
		return RenderRecentSnapshot(snapshot, contextBytes), nil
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
