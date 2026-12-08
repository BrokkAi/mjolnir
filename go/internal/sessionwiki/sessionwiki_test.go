// Test-only items of mj-sessionwiki/src/sessionwiki.rs (#[cfg(test)] in
// Rust since 9f4783d38, when searches moved to the FTS5 matcher).

package sessionwiki

import (
	"fmt"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// conversationRoles is Rust's CONVERSATION_ROLES.
var conversationRoles = []brokksessionwiki.Role{brokksessionwiki.RoleUser, brokksessionwiki.RoleAssistant}

// hitTranscript is the matching passages of one loaded session, converted to
// the daemon response shape. Pure, so the conversion can be tested without an
// index.
//
// Tool output never anchors a passage: it is machine chatter the reader did
// not write, a hit buried in it would open the preview on a wall of command
// output, and the preview collapses tool runs anyway. Tool messages still
// appear as context around a real match.
func hitTranscript(session *brokksessionwiki.Session, query string, contextMessages int, perMessageChars int) client.WikiHitTranscript {
	found := grepSession(session, query, &grepOpts{
		contextMessages: contextMessages,
		chars:           perMessageChars,
		maxMatches:      nil,
		anchorRoles:     conversationRoles,
	})
	blocks := make([]client.WikiHitBlock, 0, len(found.hits))
	for _, hit := range found.hits {
		matches := hit.matches
		if matches == nil {
			matches = [][2]int{}
		}
		blocks = append(blocks, client.WikiHitBlock{
			Role:          roleName(hit.role),
			Text:          hit.text,
			Hits:          matches,
			OmittedBefore: hit.omittedBefore,
			Truncated:     hit.truncated,
		})
	}
	return client.WikiHitTranscript{Blocks: blocks, OmittedAfter: found.omittedAfter}
}

func roleName(role brokksessionwiki.Role) string {
	switch role {
	case brokksessionwiki.RoleUser:
		return "user"
	case brokksessionwiki.RoleAssistant:
		return "assistant"
	case brokksessionwiki.RoleTool:
		return "tool"
	}
	panic(fmt.Sprintf("unknown role %q", string(role)))
}

// archiveSpaceOverState sizes archives using a State view so borrowed
// owners remain visible (Rust's test-only archive_space_over_state).
func archiveSpaceOverState(sessionsRoot string, state *core.StateState, now time.Time, olderThanDays *uint32) (core.ArchiveSpacePreview, error) {
	return archiveSpaceOverStateWith(
		sessionsRoot,
		state,
		now,
		olderThanDays,
		func(state *core.StateState, now time.Time, days uint32) ([]string, error) {
			selection, err := SelectSessionsToArchiveFromState(state, now, days)
			if err != nil {
				return nil, err
			}
			return selection.Ready, nil
		},
	)
}

// archiveSpaceOver is the sizing itself, over given records and a sessions
// directory (Rust's test-only archive_space_over). Rust unwraps the result;
// here a failure fails t.
func archiveSpaceOver(t testing.TB, sessionsRoot string, sessions core.SnapshotMap[string, core.SessionRecord], subagents core.SnapshotMap[string, core.SubagentMetadata], now time.Time, olderThanDays *uint32) core.ArchiveSpacePreview {
	t.Helper()
	state := core.NewStateState()
	state.Sessions = sessions
	state.Subagents = subagents
	for id := range sessions.Keys() {
		owner := id
		state.EnvironmentOwners.Insert(id, owner)
	}
	preview, err := archiveSpaceOverStateWith(
		sessionsRoot,
		&state,
		now,
		olderThanDays,
		func(state *core.StateState, now time.Time, days uint32) ([]string, error) {
			candidates := SessionsReadyToArchiveFromState(state, now, days)
			selection, err := selectSessionsToArchiveWith(state, candidates, func(topLevel []string) (map[string]struct{}, error) {
				indexed := make(map[string]struct{}, len(topLevel))
				for _, id := range topLevel {
					indexed[id] = struct{}{}
				}
				return indexed, nil
			})
			if err != nil {
				return nil, err
			}
			return selection.Ready, nil
		},
	)
	if err != nil {
		t.Fatalf("size the archives: %v", err)
	}
	return preview
}
